# SeatFlow 总体架构

SeatFlow 采用[模块化单体](decisions/0001-modular-monolith.md)。应用由一个 Go 进程提供 HTTP 服务，MySQL 独立运行并保存持久化数据。

## 目录与职责

| 路径 | 职责 |
| --- | --- |
| `cmd/server` | 装配配置、数据库连接和 HTTP 路由，启动服务 |
| `internal/config` | 从进程环境读取 HTTP 监听地址和可选的 MySQL 连接配置 |
| `internal/handler` | 处理 HTTP 请求并生成响应，提供健康检查、场次座位和订单接口 |
| `internal/service` | 协调建单、订单状态迁移与跨表事务 |
| `internal/repository` | 初始化数据库连接、建表并执行持久化查询 |
| `internal/model` | 定义业务实体和数据结构 |
| `internal/repository/schema_constraints.sql` | 空库初始化使用的外键补充 SQL |
| `internal/worker` | 分页扫描到期候选，逐单调用服务层完成回收 |
| `tests` | 存放真实 MySQL 集成测试与压测审计工具 |
| `deployments` | 存放本地 MySQL 的 Compose 配置 |
| `docs/decisions`、`docs/milestones` | 记录架构决策和阶段交付范围 |

处理器调用服务层，服务层协调仓储操作并定义事务边界。到期 Worker 与 HTTP 请求共用订单状态迁移逻辑。

## 运行边界

`GET /healthz` 返回 HTTP 200 和 `{"status":"ok"}`，表示 HTTP 服务可响应。设置 `MYSQL_DSN` 后，应用会在监听前通过 GORM 初始化 MySQL 连接，连接失败时退出。MySQL 容器使用应用账号查询 `SELECT 1` 来检查数据库健康状态。

`/api/v1` 提供演出、场次与座位图查询。开发模式下提供建单、订单历史、模拟支付和取消接口。服务内 Worker 按订单截止时间回收占用。 [场次与座位查询](milestones/02.3-seat-query.md) · [影院演示与运行配置](milestones/02.7-frontend-demo.md)

## 数据库结构初始化

设置 `MYSQL_INIT_SCHEMA=true` 时，现有服务在监听 HTTP 前使用 GORM AutoMigrate 建立空库表结构，再执行补充 SQL，保留已评审的数据库约束。普通启动沿用连接检查，测试通过同一初始化流程建立独立 MySQL 测试库。版本化迁移作为后续工程化优化。 [数据库初始化与持久化基础](milestones/02.2-database-migration.md)

## 数据一致性原则

- MySQL 是座位归属与订单状态的最终事实来源。关键不变量由数据库唯一约束、条件更新及受影响行数检查共同维护。
- 同一场次的同一座位最多由一个有效订单占用。多座位预订在同一事务内全部成功或全部回滚。
- 涉及多个座位的事务使用稳定的加锁顺序。实现须说明事务隔离级别和锁行为，并处理死锁及锁等待超时。
- 有副作用的重试依赖幂等机制和明确的重试上限。过期释放须校验当前占用归属与状态。
- 数据库结构、约束、事务、行锁及并发竞争的验收使用真实 MySQL。

## 订单生命周期锁

建单在 `READ COMMITTED` 中共享锁定场次及库存配置，以座位 ID 升序写入占用。占用复合主键协调同座新建与释放，写入后用数据库时间复核售卖窗口。支付、取消和回收按订单 ID 排他锁定订单，核对明细与占用。取消和回收在同一事务删除原订单占用并关闭订单，后续建单等待删除提交后才能取得该主键。 [2.8 设计与验收](milestones/02.8-order-lock-granularity.md)
