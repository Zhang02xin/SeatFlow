# SeatFlow 学习与面试路线

## 源码基线

- 当前核查日期为 2026-12-06。分支为 `main`，跟踪 `origin/main`。HEAD 为 `f1927fe9d3e41cc39c6e0cefa9ff9cb91713565e`（补充 SeatFlow 原子锁座与建单笔记）。相对原基线 `e3f040de19615ce81efb5174d327c3eb2b559b2a`，提交差异仅涉及学习文档，业务源码和测试仍对应原基线。
- 2026-11-30 的初始核查位于原基线，当时工作区有 8 项影厅布局相关修改，涉及演示 SQL、前端布局和样式、浏览器用例、两张截图及 2.7 验收文档。当前快照无这些差异，前端引用已按当前文件重新定位。
- 源码、测试代码和历史验收报告各有适用范围。恢复文档时未运行服务、测试或压测。学习具体专题前复核对应调用链、测试断言与证据版本。 [源码索引](source-index.md)

## 当前交付范围

| 阶段 | 源码能力 | 设计与历史验收 |
| --- | --- | --- |
| 1 | 模块化 Go 单体、Gin、HTTP 健康检查、可选 MySQL 连接、本地 Compose | [工程基础](../milestones/01-foundation.md) |
| 2.1–2.2 | 八张 InnoDB 表，空库初始化以 GORM Model 和补充 SQL 建立约束 | [模型设计](../milestones/02.1-database-design.md) · [初始化及验收](../milestones/02.2-database-migration.md) |
| 2.3 | 演出游标分页、场次列表与详情、座位图及可选性推导 | [查询设计](../milestones/02.3-seat-query.md) · [验收及 EXPLAIN](../milestones/02.3-acceptance.md) |
| 2.4 | 指定 1～8 座原子建单、幂等重放、有限重试及提交结果核对 | [建单设计](../milestones/02.4-seat-reservation.md) · [建单验收](../milestones/02.4-acceptance.md) |
| 2.5 | 订单查询、模拟支付、取消、到期 Worker、事务收尾 | [生命周期设计](../milestones/02.5-order-lifecycle.md) · [验收及 EXPLAIN](../milestones/02.5-acceptance.md) |
| 2.6 | 独立 Go 发压、HTTP 与 MySQL 指标、数据库一致性审计、默认连接池 100/100 | [原始基线](../milestones/02.6-performance-baseline.md) · [连接池对照](../milestones/02.6-connection-pool-optimization.md) |
| 2.7 | Vue 影院演示调用真实 API，覆盖浏览、选座、建单、支付、取消和历史 | [前端与浏览器验收](../milestones/02.7-frontend-demo.md) |

订单演示使用 `X-Dev-Buyer-ID`。订单接口依赖 `SEATFLOW_DEV_RESERVATION=true` 和显式回环监听，Worker 还要求已连接 MySQL。生产鉴权、真实支付与退款、智能连座、候补与自动递补、Redis、MQ、Agent 和版本化迁移尚未交付。根 README 开头与总体架构文档主要记录工程基础和查询阶段，当前运行边界以启动装配和对应代码为准。 [总体架构](../architecture.md) · [启动装配](../../cmd/server/main.go#L31)

## 模块与业务链路

```mermaid
flowchart LR
    Browser[Vue 影院演示] --> Proxy[Vite 开发代理]
    Proxy --> HTTP
    subgraph App[同一个 Go 服务进程]
        HTTP[net/http 与 Gin] --> Handler
        Handler --> Service
        Service --> Repo[Repository]
        Worker[到期 Worker] -->|扫描候选| Repo
        Worker -->|逐笔到期处理| Service
    end
    Repo --> Client[GORM / database/sql / MySQL 驱动]
    Client --> MySQL[(MySQL 8.4)]
```

浏览演出、查询场次和座位属于只读链路。指定座位成功建单后，待支付订单可进入已支付、已取消或已过期状态。支付保留占用，取消和到期释放原占用。各环节的入口、模块和数据库读写见 [完整购票业务地图](01-architecture.md#完整购票业务地图)。

## 学习路线与进度

学习中发现的设计问题与优化机会统一记入[设计待办](design-backlog.md)。第一轮学习按原有路线推进，到专题十一「系统设计评审」集中验证并决定是否实施。

| 专题 | 知识依赖 | 面试重点 | 状态 | 正文文件 |
| --- | --- | --- | --- | --- |
| 01 整体架构与请求执行链路 | 起点 | 进程边界、层职责、购票链路、HTTP 与 Worker 生命周期 | 基本掌握 | [01-architecture.md](01-architecture.md) |
| 02 数据库设计 | 01 | 八表分工、库存与历史、复合外键及跨表不变量 | 基本掌握 | [02-database-design.md](02-database-design.md) |
| 03 原子锁座与建单 | 01、02 | 场次共享锁、库存排他锁、加锁顺序、锁后校验与回滚 | 基本掌握 | [03-seat-reservation.md](03-seat-reservation.md) |
| 04 请求幂等 | 02、03 | 摘要、唯一键、同键并发、写入顺序及终态重放 | 基本掌握 | [04-idempotency.md](04-idempotency.md) |
| 05 事务可靠性 | 03、04 | 1213、1205、事务重试、请求预算、提交结果未知 | 基本掌握 | [05-transaction-reliability.md](05-transaction-reliability.md) |
| 06 订单生命周期 | 02、03、05 | 支付、取消、过期竞态、时间边界与占用归属 | 基本掌握 | [06-order-lifecycle.md](06-order-lifecycle.md) |
| 07 到期释放 Worker | 05、06 | 扫描节奏、复合索引、游标、重复处理、异常恢复和重启 | 初步理解 | [07-expiration-worker.md](07-expiration-worker.md) |
| 08 SQL 与查询性能 | 02、06、07 | JOIN、状态推导、复合游标、批量明细、真实执行计划 | 未学习 | `08-sql-optimization.md` |
| 09 Go 工程与并发 | 01、05、07 | context、连接池、事务、goroutine 和退出收尾 | 未学习 | `09-go-concurrency.md` |
| 10 压测与性能优化 | 07、08、09 | QPS、TPS、P95/P99、一致性审计、1040 与池配置 | 未学习 | `10-performance.md` |
| 11 系统设计评审 | 02–10 | 不变量、机制的必要性、竞争成本及替代方案 | 未学习 | `11-design-review.md` |
| 12 综合项目面试 | 01–11 | 项目介绍、证据支持的简历要点、连续追问和独立设计 | 未学习 | `12-interview-qa.md` |

### 掌握标准

| 等级 | 判定依据 |
| --- | --- |
| 未学习 | 尚未进入该知识点 |
| 初步理解 | 能在提示下说明基本原理和业务问题 |
| 基本掌握 | 能独立说明原理、SeatFlow 实现和设计原因，并推导一个代表性的变化场景 |
| 熟练掌握 | 能应对多个异常或并发变式，指出不变量、边界和取舍 |
| 面试掌握 | 能独立、简洁地复述，并在连续追问下用源码或验证证据支撑结论 |

核心机制按原理、项目实现、设计原因和变化场景检查。每次讲一个核心知识点，结合思考题、针对性纠错和面试复述推进。约每完成三个知识点，安排一次闭卷串联，讲清请求入口、各层职责、数据库读写和关键机制，纠错聚焦遗漏。专题结束后检查执行链路、SQL、事务、锁、异常分支、并发时序、设计取舍与面试问题，并复核源码引用和测试证据。

### 当前学习位置

| 专题 01 知识点 | 等级 | 已有证据或待验证内容 |
| --- | --- | --- |
| 座位图查询链路 | 基本掌握 | 能解释空库存的接口语义、可选性的分层归属，并独立推导 `INNER JOIN` 变式 |
| 模块化单体的运行边界 | 基本掌握 | 能从两次独立提交推导进程故障后的部分结果，并解释共同事务的作用 |
| HTTP 与数据库访问栈的分工 | 基本掌握 | 能区分连接池、借出的连接和服务端连接预算，并判断两个查询可并行借用连接 |
| HTTP 与 Worker 的生命周期 | 基本掌握 | 能区分请求取消和进程退出，并判断在途请求与后台工作提前收尾时无需等待 10 秒。已核对 `defer grace.Stop()` |
| 完整购票业务链路 | 基本掌握 | 能复述浏览到订单终态、三张建单写入表与同事务原因，并推导重启前后的座位状态。已纠正幂等的层级归属及先查询后停机的因果关系，后续结合专项场景复核 |

**专题 01–06 已完成场景串联与正文复核。** 专题 06 的闭卷变式已验证，取消回执丢失且回查失败时首次返回结果未知，随后重复取消读到已取消状态时返回原关闭时间。当前进入专题 07，已讲 Worker 的启动与轮次间隔，待验证耗时较长时的扫描时序。
