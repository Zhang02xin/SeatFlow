# SeatFlow 总体架构

SeatFlow 采用[模块化单体](decisions/0001-modular-monolith.md)。每个 Go 实例同时运行 HTTP 与后台任务，MySQL 独立保存持久化数据。支持本地单进程启动和 Nginx 统一入口的双实例 Compose 部署。

本文描述 `v3.8.0` 封版的运行架构。 [3.8 验收记录](milestones/03.8-final-release.md)3.1 加入可选的 Redis 公开查询缓存，3.2 加入请求限流和数据库准入，3.3 加入 Kafka 订单终态通知，3.4 加入双实例部署与后台任务协调。其余目标拓扑、交易边界及验收顺序见 [3.0 总体架构演进](milestones/03.0-architecture-evolution.md)。

## 目录与职责

| 路径 | 职责 |
| --- | --- |
| `cmd/server` | 装配配置、数据库连接和 HTTP 路由，启动服务 |
| `internal/config` | 从进程环境读取 HTTP、MySQL、可选 Redis 和查询回源并发配置 |
| `internal/handler` | 处理 HTTP 请求并生成响应，提供健康检查、场次座位和订单接口 |
| `internal/service` | 协调建单、订单状态迁移、跨表事务和公开查询缓存 |
| `internal/traffic` | 执行本地与 Redis 请求限流，统计拒绝、降级和 Redis 延迟 |
| `internal/messaging` | 领取 Outbox、发布 Kafka、消费终态事件并提交 Offset |
| `internal/recommendation` | 在公开快照上选择符合约束的 Top-3 座位组合 |
| `internal/admission` | 给公开读与订单读、建单、支付取消和后台任务分配无排队连接预算 |
| `internal/repository` | 初始化数据库连接、建表并执行持久化查询 |
| `internal/model` | 定义业务实体和数据结构 |
| `internal/repository/schema_constraints.sql` | 空库初始化使用的外键补充 SQL |
| `internal/observability`、`cmd/observe` | 应用指标入口与依赖低频采样 |
| `internal/worker` | 分页扫描到期候选，逐单调用服务层完成回收 |
| `tests` | 存放真实 MySQL 集成测试与压测审计工具 |
| `deployments` | 存放 MySQL 及可选的 Redis、Kafka、Nginx、Prometheus、Grafana 配置 |
| `docs/decisions`、`docs/milestones` | 记录架构决策和阶段交付范围 |

处理器调用服务层，服务层协调仓储操作并定义事务边界。到期 Worker 与 HTTP 请求共用订单状态迁移逻辑。

## 运行边界

[Go 服务入口](../cmd/server/main.go)在监听前初始化已配置的 MySQL 连接，失败即退出。默认模式省略 `MYSQL_DSN` 时跳过连接，仍注册两个探针。MySQL 容器另用应用账号执行 `SELECT 1`，不能据此判断每个 Go 实例的连接池是否可用。

- [`GET /healthz`](../internal/handler/health.go) 直接返回 200 和 `{"status":"ok"}`，只验证 HTTP 处理器可响应。
- [`GET /readyz`](../cmd/server/ingress.go) 仅在实例未进入排空状态且连接池存在时，才从请求上下文派生超时为 250 ms 的上下文并调用 `sql.DB.PingContext`，预算包含等待连接的时间。Ping 成功时返回 200 和 `{"status":"ready"}`。已进入处理器但检查时发现排空、无池或 Ping 出错时返回 503 和 `{"status":"not_ready"}`。探针不校验业务表、Redis 或 Kafka，也不保证业务请求能取得准入名额。
- 排空标记生效后，外层 `track` 在路由前拦截新请求，包括两个探针，返回 503 和 `{"error":{"code":"DRAINING","message":"实例正在停止"}}`。随后 `Shutdown` 关闭监听，新连接可能直接失败，不能依靠持续收到 503 判断停机完成。

`/api/v1` 提供演出、场次与座位图查询。开发模式下提供建单、订单历史、模拟支付和取消接口。服务内 Worker 按订单截止时间回收占用。 [场次与座位查询](milestones/02.3-seat-query.md) · [影院演示与运行配置](milestones/02.7-frontend-demo.md)

查询服务按配置使用 Redis 缓存演出首屏、场次列表和短时座位图。座位图保留原 MySQL 快照时间，交易和订单查询继续直接访问 MySQL。缓存故障时，公开查询按实例合并同键回源，并限制并发 SQL。 [3.1 缓存与验收](milestones/03.1-redis-query-cache.md)

请求先经过按业务分组的令牌桶。Redis 模式通过 Lua 共享配额，故障时切换到按实例数缩减的本地配额。订单读取与查询回源共用读预算，建单、支付取消和到期回收分开准入。事务名额持有到连接归还，HTTP 超时也不会提前释放。 [3.2 限流与过载验收](milestones/03.2-traffic-admission.md)

## 智能选座

`GET /api/v1/showtimes/:id/recommendations` 经全局公开读、推荐接口及场次配额进入实例内有界计算。复用座位图缓存、请求合并和读准入。现有场馆表的连续段和段内位置已经表达过道、缺位。前端选定组合后以报价和新请求键调用建单，报价进入摘要，在同一事务里复核币种、总价、销售状态和座位归属。 [3.6 智能选座](milestones/03.6-smart-seating.md)

## 双实例运行

```mermaid
flowchart LR
    Browser["本地浏览器"] --> Gateway["Nginx 前端静态文件与 API"]
    Gateway --> A["SeatFlow A"]
    Gateway --> B["SeatFlow B"]
    A & B --> DB["MySQL 事务、Outbox、站内通知"]
    A & B --> Redis["Redis 缓存与共享限流"]
    A & B <--> Kafka["Kafka 终态事件与通知消费组"]
    Prom["Prometheus"] -->|专用 Bearer 采集| A & B
    Prom --> Observer["共享依赖采样器"]
    Observer --> DB & Redis & Kafka
    Gateway -->|状态与重试| Observer
    Grafana["Grafana"] --> Prom
```

两个实例无粘滞会话。Nginx 只在宿主回环发布入口，并覆盖内部代理凭据。应用拒绝通过私网直连的未授权 API，请求诊断端点仅允许实例内回环访问。MySQL 是就绪必需依赖，Redis 和 Kafka 可降级。普通 API 的 503 经网关透传，读连接错误、超时、502、504 允许切换上游。到期候选按订单主键跳锁，Outbox 由 MySQL 租约和令牌协调，Kafka 消费组负责分区接管。 [3.4 部署与验收](milestones/03.4-multi-instance.md)

## 可观测性

应用在独立监听器暴露规范化路由、业务结果和直方图。Prometheus 经专用网络采集两个应用及共享采样器。采样器每 10 秒读取一次共享依赖，最多使用一个 MySQL 连接。Kafka 完整组 Lag 由 Broker 的分区末端位点与组位点计算，应用侧采样单独展示。Grafana 按整体和实例下钻，公开网关不转发监控接口。 [3.5 指标及验收](milestones/03.5-observability.md)

## 数据库结构初始化

部署通过 `cmd/migrate` 执行通知表迁移。空库加 `-init-base` 用 GORM 和补充约束 SQL 建立基础表，已有 2.8 基础表只迁移通知表。普通启动检查连接，启用通知时校验所需结构。旧开发开关 `MYSQL_INIT_SCHEMA=true` 仍仅允许初始化空库。 [数据库初始化与持久化基础](milestones/02.2-database-migration.md)

## 数据一致性原则

- MySQL 是座位归属与订单状态的最终事实来源。关键不变量由数据库唯一约束、条件更新及受影响行数检查共同维护。
- 同一场次的同一座位最多由一个有效订单占用。多座位预订在同一事务内全部成功或全部回滚。
- 涉及多个座位的事务使用稳定的加锁顺序。实现须说明事务隔离级别和锁行为，并处理死锁及锁等待超时。
- 有副作用的重试依赖幂等机制和明确的重试上限。过期释放须校验当前占用归属与状态。
- 数据库结构、约束、事务、行锁及并发竞争的验收使用真实 MySQL。

## 订单生命周期锁

建单在 `READ COMMITTED` 中共享锁定场次及库存配置，以座位 ID 升序写入占用。占用复合主键协调同座新建与释放，写入后用数据库时间复核售卖窗口。支付、取消和回收按订单 ID 排他锁定订单，核对明细与占用。取消和回收在同一事务删除原订单占用并关闭订单，后续建单等待删除提交后才能取得该主键。 [2.8 设计与验收](milestones/02.8-order-lock-granularity.md)

## 订单终态通知

终态变更与 Outbox 同一事务提交。后台投递器在事务外向 Kafka 发送，确认后按租约令牌写回。消费组以 MySQL 的事件唯一键去重，串行落库后批量提交已完成记录的 Offset。投递器与消费者共享最多两个应用层通知准入槽，所有业务共用实例的 MySQL 连接池。站内通知按购票人分页，订单详情仍直接读取 MySQL。 [3.3 设计与验收](milestones/03.3-kafka-outbox.md) · [3.7 批量提交及容量对照](milestones/03.7-capacity-and-recovery.md)
