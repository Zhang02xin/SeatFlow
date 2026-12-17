# 整体架构与请求执行链路

## 完整购票业务地图

用户从演出进入场次，查看座位图并选择座位，提交后得到待支付订单。待支付订单可以模拟支付、主动取消，或者由 Worker 到期释放。订单详情与列表用于查看结果。

| 环节 | 入口与核心模块 | MySQL 读写及结果 |
| --- | --- | --- |
| 浏览演出 | `GET /api/v1/events` → 查询 Handler → `SeatQuery.Events` → Repository | 按 ID 游标读 `events`，返回演出列表和下一页游标。 [入口](../../internal/handler/seat_query.go#L19) · [SQL](../../internal/repository/seat_query.go#L18) |
| 查询场次 | `GET /api/v1/events/{id}/showtimes`、`GET /api/v1/showtimes/{id}` → `SeatQuery` | 列表联读 `events`、`showtimes`、`venues`；详情读场次和场地，由 Service 按数据库观测时间判断售卖窗口。 [SQL](../../internal/repository/seat_query.go#L20) · [详情规则](../../internal/service/seat_query.go#L126) |
| 查询与选择座位 | `GET /api/v1/showtimes/{id}/seats` → `SeatQuery.Seats` | 读 `showtimes`、`show_seats`、`venue_seats`、`seat_allocations`、`orders`，返回布局、价格、状态和可选性。点击座位记录浏览器选择。 [座位图 SQL](../../internal/repository/seat_query.go#L35) · [页面选座](https://github.com/Zhang02xin/SeatFlow-Web/blob/main/src/pages/Seats.vue#L85) |
| 创建订单 | `POST /api/v1/orders` → `OrderReservation.Create` → 订单 Repository | 先按购票人和请求键查已提交订单。首次建单在事务内校验场次与指定库存，写入 `orders`、`order_items` 和 `seat_allocations`。提交后订单为 `PENDING_PAYMENT`，新查询看到座位为 `HELD`。 [建单入口](../../internal/handler/order_reservation.go#L24) · [事务体](../../internal/service/order_reservation.go#L176) |
| 查看订单 | `GET /api/v1/orders` 或 `GET /api/v1/orders/{order_id}` → 订单查询 Service | 按购票人读 `orders`，关联 `showtimes`、`events`、`venues`，再读 `order_items` 取得座位和价格快照。 [查询入口](../../internal/handler/order_lifecycle.go#L27) · [查询 SQL](../../internal/repository/order_lifecycle.go#L31) |
| 模拟支付 | `POST /api/v1/orders/{order_id}/pay` → `Pay` → 状态迁移 | 验证待支付状态、截止时间和座位归属后，更新 `orders` 为 `PAID` 并写入支付时间，保留占用。座位图据此显示 `SOLD`。 [状态迁移](../../internal/service/order_lifecycle.go#L118) · [更新 SQL](../../internal/repository/order_lifecycle.go#L104) |
| 主动取消 | `POST /api/v1/orders/{order_id}/cancel` → `Cancel` → 状态迁移 | 对仍待支付的本人订单，在同一事务删除原订单的 `seat_allocations`，更新 `orders` 为 `CANCELLED`。保留原订单与明细。 [路由](../../internal/handler/order_lifecycle.go#L57) · [写入 SQL](../../internal/repository/order_lifecycle.go#L99) |
| 超时释放 | 到期 Worker → 扫描候选 → 逐笔调用 `Expire` | 按数据库 UTC 时间扫描 `orders` 的到期候选，逐笔用事务重新校验待支付与到期条件，删除原占用并将订单更新为 `EXPIRED`。保留历史明细。 [扫描循环](../../internal/worker/order_expiration.go#L29) · [候选 SQL](../../internal/repository/order_lifecycle.go#L122) · [状态迁移](../../internal/service/order_lifecycle.go#L118) |

`venue_seats` 保存物理布局，`show_seats` 保存场次库存，`order_items` 保存订单当时的座位与成交价格，`seat_allocations` 表示当前归属。订单达到截止时间后，释放提交前仍可显示 `HELD`。释放后是否可选由库存开关与场次窗口决定。支付、取消与过期三个终态互斥。 [状态推导](../../internal/service/seat_query.go#L164) · [终态处理](../../internal/service/order_lifecycle.go#L203)

真实 MySQL 测试代码覆盖目录查询、并发建单与幂等、订单状态竞争与 Worker 重启。 [查询测试](../../tests/integration/seat_query_test.go#L30) · [建单测试](../../tests/integration/order_reservation_test.go#L29) · [生命周期测试](../../tests/integration/order_lifecycle_test.go#L27)

### 建单入口的职责分工

Handler 解析请求并校验身份、幂等键格式及请求体。通过校验的请求都进入 Service。Service 按购票人和请求键通过 Repository 查已提交订单，并核对摘要，决定重放、报冲突或尝试新建。Handler 根据返回结果映射 `200`、`201` 或业务错误。并发同键竞争及提交异常留到相应专题展开。 [Handler](../../internal/handler/order_reservation.go#L41) · [Service 幂等入口](../../internal/service/order_reservation.go#L78)

首次成功预订两座时，Repository 使用同一个事务写入一条订单、两条明细和两条占用。三者共同提交才能保证待支付订单对应两张已归属于它的座位。如果订单与明细先提交而占用写入失败，就会留下可见的待支付订单，座位却可能被其他人预订。 [建单事务入口](../../internal/service/order_reservation.go#L100) · [明细与占用写入](../../internal/service/order_reservation.go#L278)

## 一次座位图查询怎样穿过各层

Handler 解析正整数场次 ID，传递请求上下文并映射 HTTP 响应。Repository 执行一条参数化查询，继承请求上下文并增加 3 秒超时。Service 解释结果并计算座位状态及可选性。 [Handler](../../internal/handler/seat_query.go#L76) · [Repository](../../internal/repository/seat_query.go#L125) · [Service](../../internal/service/seat_query.go#L142)

以下投影只保留解释空库存所需的字段。实际 SQL 还关联物理座位、当前占用和订单。 [完整 SQL](../../internal/repository/seat_query.go#L35)

```sql
SELECT s.id, ss.seat_id
FROM showtimes s
LEFT JOIN show_seats ss ON ss.showtime_id = s.id
WHERE s.id = ? AND s.status IN ('ON_SALE', 'CLOSED');
```

| 条件 | SQL 返回 | HTTP 响应 |
| --- | --- | --- |
| 场次不存在，或被公开查询过滤 | 零行 | Service 返回场次未找到，Handler 映射为 `404` |
| 公开场次无库存 | 一行，右表的 `seat_id` 补为 `NULL` | Service 保留场次信息，跳过空座位，返回 `200` 和 `seats: []` |
| 公开场次有库存 | 每个库存座位一行 | Service 逐座计算状态与可选性，Handler 返回列表 |

若将库存连接改成 `INNER JOIN`，公开场次没有库存时同样返回零行，现有实现会返回 `404`。这个变式用于检验连接方式如何影响接口语义。 [Service 空行分支](../../internal/service/seat_query.go#L142) · [HTTP 映射](../../internal/handler/seat_query.go#L93)

Service 根据库存售卖开关、是否存在当前占用及对应订单状态计算座位状态。场次可售要求状态为 `ON_SALE`，数据库观测时间处于 `[sales_open_at, sales_close_at)`。两项条件同时满足，即座位为 `AVAILABLE` 且场次可售，才有 `selectable: true`。已关闭场次仍可有 `AVAILABLE` 座位，但均不可选。集成用例覆盖零行、空库存和关闭场次，单测覆盖售卖窗口边界与状态推导。 [判定逻辑](../../internal/service/seat_query.go#L164) · [集成断言](../../tests/integration/seat_query_test.go#L242) · [规则单测](../../internal/service/seat_query_test.go#L8)

### 面试复述

> Handler 校验场次 ID 并负责 HTTP 响应。Repository 从场次表左连接库存，所以公开场次即使没有库存也会保留一行，只是座位 ID 为空。Service 把零行解释为场次未找到，把空座位 ID 解释为空列表，再根据座位状态和场次是否可售判断能否选择。

## 模块化单体的运行边界

启动入口把 Gin、Handler、Service、Repository 和到期 Worker 装配到一个 Go 进程。HTTP 和 Worker 直接调用订单 Service，共用该进程的数据库连接池。MySQL 独立运行。这样的部署使相关业务写入能够通过一个 Service 协调并共享 MySQL 事务。 [启动装配](../../cmd/server/main.go#L80) · [模块化单体 ADR](../decisions/0001-modular-monolith.md)

| 默认启动，无 MySQL DSN，订单开关关闭 | 响应及原因 |
| --- | --- |
| `GET /healthz` | `200`，Handler 直接响应 |
| `GET /api/v1/showtimes/101/seats` | `503 DATABASE_UNAVAILABLE`，路由已注册，Repository 发现数据库未配置 |
| `POST /api/v1/orders` | `404`，订单路由未注册 |

现有测试确认无数据库座位图的 HTTP 映射，以及关闭开发开关时的建单路由行为。 [健康检查](../../internal/handler/health.go#L9) · [无数据库用例](../../internal/handler/seat_query_test.go#L41) · [路由开关用例](../../tests/integration/order_reservation_test.go#L175)

进程边界和事务边界由不同机制决定。当前 Worker 调用 `Expire`，Service 开启一笔事务，删除 `seat_allocations` 和更新 `orders` 都用同一个 `tx`。假设 Worker 独立部署，它仍可从自己的池取连接，在同一笔 MySQL 事务里完成这两步。部署、生命周期、故障域和连接预算随进程拆分而变化。若第一笔事务已提交 `EXPIRED`，Worker 在第二笔删除前崩溃，数据库会同时保留过期状态和原占用。 [Worker 调用](../../internal/worker/order_expiration.go#L64) · [事务入口](../../internal/service/order_lifecycle.go#L56) · [两条写入](../../internal/service/order_lifecycle.go#L169)

### 面试复述

> HTTP 和 Worker 目前在同一个 Go 进程复用订单 Service。到期释放的原子性来自 MySQL，删除占用和更新订单共用一笔事务。即使独立部署 Worker，只要它仍在自己开启的同一笔事务里完成两步，原子性就能保留。

## HTTP 与数据库访问栈的分工

`net/http` 接收请求，Gin 匹配路由并调用 Handler。座位图 Repository 通过 GORM 的 `Raw(query, args...).Scan(dest)` 提交手写 SQL 和参数，GORM 再映射结果。底层 `database/sql` 管理连接池，MySQL 驱动负责通信，MySQL 服务端执行查询。 [HTTP 装配](../../cmd/server/main.go#L108) · [查询执行](../../internal/repository/seat_query.go#L131) · [驱动装配](../../internal/repository/mysql.go#L19)

`*gorm.DB` 提供 ORM 操作，`*sql.DB` 是连接池句柄，`*sql.Conn` 是从池中独占借出的一条连接。启动时通过 `gormDB.DB()` 获取池句柄。订单事务入口调用 `pool.Conn(ctx)`，事务结束后调用 `conn.Close()` 归还。借用方可在归还前用这条连接执行多个操作。两个查询调用同一池句柄时，可以各获一条连接并行执行。若改为同一池的 `QueryContext`，连接池仍可复用，Repository 接手 `Rows.Scan`、可空列、迭代错误和结果集关闭。 [连接池装配](../../cmd/server/main.go#L55) · [事务连接](../../internal/repository/order_reservation.go#L46)

`SetMaxOpenConns` 约束单个 Go 池的打开连接数，包括忙碌和空闲连接。MySQL 的 `max_connections` 约束该实例接纳的总连接量，多个应用和其他客户端共同占用。集成用例读取 `sql.DBStats` 校验配置。 [连接池设置](../../cmd/server/main.go#L64) · [配置校验用例](../../tests/integration/mysql_test.go#L245) · [历史压测环境](../milestones/02.6-connection-pool-optimization.md)

### 面试复述

> 座位图使用 GORM 执行手写 SQL 并映射结果，底层连接由 `database/sql` 管理。直接用同一个 `*sql.DB` 查询仍能复用原池，结果映射由 Repository 完成。`*sql.DB` 是池句柄，`*sql.Conn` 是从池里借出的一条连接。

## HTTP 与 Worker 的生命周期

HTTP 请求从独立的 `BaseContext` 派生，Handler 把请求的 context 传给数据库调用。Worker 从服务信号上下文派生，客户端断开只会影响对应请求。假设 HTTP 也直接继承信号上下文，收到 `SIGTERM` 时，在途请求的 context 会立即取消，正在等锁的数据库调用会感知取消并进入错误处理。Handler 返回和事务收尾仍需要时间。 [上下文装配](../../cmd/server/main.go#L103) · [查询 context](../../internal/repository/seat_query.go#L131)

收到退出信号后，服务取消 Worker，并调用 `Shutdown` 停止监听、等待活动请求结束。10 秒定时器到点调用 `cancelRequests`，把取消信号传给仍在运行的请求。随后退出流程还要等待 Worker 和已经开始的事务收尾，最后关闭连接池。定时器控制何时发出取消信号，进程何时退出由实际收尾决定。 [退出顺序](../../cmd/server/main.go#L135) · [事务收尾](../../internal/service/order_reservation.go#L380) · [关闭连接池](../../cmd/server/main.go#L55)

若活动请求和后台任务提前结束，`serve` 直接返回，延迟执行的 `grace.Stop()` 会停止尚未触发的定时器。提前返回以退出流程中各项等待完成为条件。单个请求的 context 已取消时，它的 Handler 或数据库操作仍可能正在收尾。 [退出顺序](../../cmd/server/main.go#L139)

重启集成用例在 HTTP 支付和 Worker 都等锁时发送 `SIGTERM`，断言服务停止接收新连接，及时放行的支付仍返回 `200`，重启后 Worker 继续处理未释放订单。本轮核对代码和断言，未执行测试。 [重启用例](../../tests/integration/order_lifecycle_worker_test.go#L247)

### 面试复述

> SeatFlow 收到退出信号后先让 Worker 停止，HTTP 停止接收新连接。已经在处理的请求有机会完成。10 秒到点后，服务取消仍活跃的请求上下文，再等待 Worker 与事务收尾，最后关闭连接池。

## 综合场景：未释放占用与服务重启

| 时点 | 执行链路与可见结果 |
| --- | --- |
| 支付截止后、释放提交前 | 座位图 Repository 按场次和座位联查当前占用与订单。此时仍读到原占用和 `PENDING_PAYMENT`，Service 返回 `HELD`、`selectable: false`。HTTP 直接返回这次读到的结果。 |
| 收到 `SIGTERM` | Worker 的上下文取消。场景假设退出前没有完成这笔释放，因此原订单与占用留在 MySQL。 |
| 重启并释放成功 | Worker 从 `orders` 查询 `PENDING_PAYMENT` 且 `expires_at <= cutoff` 的候选，逐笔复核，在同一事务删除原占用并写入 `EXPIRED`。 |
| 再次刷新 | 新查询看不到当前占用。座位启用时返回 `AVAILABLE`，场次仍可售时 `selectable` 为真。原订单及明细保留。 |

第一次查询的直接依据是数据库里仍存在的占用与待支付状态。退出信号影响的是随后能否完成释放。 [查询 SQL](../../internal/repository/seat_query.go#L35) · [候选及写入 SQL](../../internal/repository/order_lifecycle.go#L99) · [状态推导](../../internal/service/seat_query.go#L164) · [重启验证代码](../../tests/integration/order_lifecycle_worker_test.go#L247)

## 专题完整性复核

- 已核对浏览、建单、订单查询、支付、取消和到期的入口、分层职责、涉及表及结果。查询 SQL 保留关键左连接和 HTTP 异常映射。建单与释放以共同事务提交为边界。 [查询 SQL](../../internal/repository/seat_query.go#L35) · [建单事务](../../internal/service/order_reservation.go#L100) · [状态迁移](../../internal/service/order_lifecycle.go#L118)
- 锁与并发在架构层核对到实际入口。建单使用 `READ COMMITTED`、场次与库存配置 `FOR SHARE`，写入占用时由主键裁决竞争。状态迁移显式锁定订单行。锁顺序、读视图、同键竞争、1205/1213 和提交回执等完整时序由专题 03–07 展开，按 [源码索引](source-index.md) 追踪。 [建单隔离级别与锁](../../internal/repository/order_reservation.go#L46) · [订单锁](../../internal/repository/order_lifecycle.go#L69)
- 已覆盖模块化单体的部署与事务取舍、数据库连接池分工、请求取消和后台收尾、重启前后的业务观察，以及对应的面试复述。本轮复核源码和现有测试断言，未运行测试。

## 面试项目介绍：一分钟版本

> SeatFlow 是一个基于 Go、Gin 和 MySQL 的演出选座与订单系统，重点解决多人同时抢座时的座位归属和订单一致性。用户可以浏览演出、选择场次和座位并提交订单；建单成功后，订单、订单明细和座位占用会在同一笔事务里提交。并发建单时，系统先锁定场次库存，再按固定顺序锁定座位并复核占用，同时用数据库唯一约束兜底，避免重复占座。待支付订单之后可以支付、取消或超时释放。我重点关注的是并发下如何保证多座建单和订单状态流转的正确性。

### 补充说明：证据与适用边界

- 建单事务统一写入订单、明细和当前占用；占用表复合主键是数据库唯一性约束。 [建单事务](../../internal/service/order_reservation.go#L176) · [占用 Model](../../internal/model/order.go#L36)
- 座位库存按请求中的座位 ID 排序后逐行加锁，随后复核占用；重复占用插入冲突映射为座位不可用。 [锁与写入](../../internal/repository/order_reservation.go#L72) · [并发集成用例](../../tests/integration/order_reservation_test.go#L264)
- 若面试官询问测试或性能数据，可说明仓库已有真实 MySQL 集成测试和单机压测报告，并结合报告中的环境与负载解释适用范围。 [连接池与压测验收](../milestones/02.6-connection-pool-optimization.md)
- 若面试官询问支付实现，可明确当前是模拟支付流程。
