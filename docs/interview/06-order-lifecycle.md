# 订单生命周期

## 支付截止与订单终态

模拟支付和主动取消分别进入 `POST /api/v1/orders/{order_id}/pay`、`POST /api/v1/orders/{order_id}/cancel`。后台到期由 Worker 逐笔调用 `Expire`。三条路径进入同一个订单状态迁移入口。若订单仍待支付，Service 锁定库存后单独读 MySQL UTC 时间，用于支付或到期资格判断。 [HTTP 入口](../../internal/handler/order_lifecycle.go#L64) · [Service 入口](../../internal/service/order_lifecycle.go#L38) · [时点判断](../../internal/service/order_lifecycle.go#L150)

| 操作 | 对仍待支付的订单如何判断 | 成功后的数据变化 |
| --- | --- | --- |
| 模拟支付 | 取锁后的数据库时间严格早于 `expires_at` | `orders` 更新为 `PAID`，写入支付时间，保留占用 |
| 主动取消 | 仍待支付即可继续校验，可以超过 `expires_at` | `orders` 更新为 `CANCELLED`，删除原占用 |
| Worker 到期 | 数据库时间达到或超过 `expires_at` | `orders` 更新为 `EXPIRED`，删除原占用 |

给定支付检查时间恰好等于截止时刻，支付返回 `409 ORDER_EXPIRED`，此次事务不会将订单转为 `EXPIRED`，也不会释放占用。订单仍为 `PENDING_PAYMENT`。若随后本人取消且 Worker 仍未处理，取消可以成功。关闭订单与删除占用在同一事务里提交，历史明细保留。 [迁移逻辑](../../internal/service/order_lifecycle.go#L154) · [HTTP 映射](../../internal/handler/order_lifecycle.go#L108) · [边界用例](../../tests/integration/order_lifecycle_test.go#L192)

### 面试复述

> 截止时间控制支付资格，订单状态由事务更新。到点后支付会被拒绝，但订单可能仍待支付，座位仍被占用。等取消或到期释放事务提交，订单和占用才一起变化。

## 订单行锁与支付、到期竞争

支付、取消和到期都先通过 `SELECT … FROM orders WHERE id = ? FOR UPDATE` 锁定订单；用户操作还带购票人条件。同一订单的后到事务取得锁后，重新读取当时的订单状态。若已为终态，Worker 直接跳过。仍待支付时，Service 读明细、按座位 ID 升序锁库存，再采样数据库时间。订单锁负责同单状态迁移的串行，库存锁负责本场座位与建单及释放的协调。 [订单行锁](../../internal/repository/order_lifecycle.go#L69) · [库存及时间检查](../../internal/service/order_lifecycle.go#L118)

支付于 19:29:59 锁订单，但直到 19:30:01 才锁完库存。若截止时间为 19:30:00，该支付一定不通过时间校验，返回 `409 ORDER_EXPIRED`，此时订单和原占用保持不变。Worker 若已在订单行等待，会在支付事务结束后读取仍待支付的订单。取库存锁后再次采样时间，确认已到期，才删除原占用并提交 `EXPIRED`。若支付在截止前已经通过时间检查并成功更新，随后稍晚提交，等待中的 Worker 会看到 `PAID` 并跳过。 [等待跨截止用例](../../tests/integration/order_lifecycle_test.go#L277) · [截止前判定、截止后提交用例](../../tests/integration/order_lifecycle_worker_test.go#L46)

这里的时间点对照依据源码和已有用例，其中「等待跨截止」的用例在支付失败后发起释放。本轮未运行测试。

闭卷场景中，支付在 19:29:59 锁齐后采样、通过时间检查并已执行条件更新，19:30:01 才提交。Worker 在截止时扫描到候选，等待同一订单行的排他锁。支付更新以锁后采样时间作为参数，提交时不另取时间重新校验。提交成功后 Worker 取得锁，读到 `PAID`，直接跳过，原订单的全部占用保留。 [支付条件更新](../../internal/repository/order_lifecycle.go#L104) · [并发断言](../../tests/integration/order_lifecycle_worker_test.go#L53)

## 占用归属校验与释放

验证订单仍待支付后，Service 通过 `order_id` 读取原明细和当前占用，比较两组 `(showtime_id, seat_id)`。释放 SQL 同时匹配场次、订单座位集合及原订单 ID。删除影响行数必须等于座位数，更新订单必须影响一行。两步在同一事务中完成；即使删除已执行，订单更新失败也会整笔回滚。 [归属与行数校验](../../internal/service/order_lifecycle.go#L161) · [删除条件](../../internal/repository/order_lifecycle.go#L99) · [删除后更新失败的用例](../../tests/integration/order_lifecycle_test.go#L301)

甲释放后乙重订同场同座，正常旧任务在订单行锁下见到甲已为终态，直接跳过。单独比较 SQL 条件时，使用甲的 `order_id` 匹配零行；只看场次与座位则会匹配乙的占用，行数恰好为一也无法证明归属正确。删除对象是占用记录。集成用例验证旧任务跳过后，新订单仍持有座位。省略订单 ID 的对照属于推演，本轮未运行测试。 [终态跳过](../../internal/service/order_lifecycle.go#L118) · [旧任务重跑断言](../../tests/integration/order_lifecycle_test.go#L320)

## 重复操作与终态处理

在订单行持锁读取后，重复支付已支付订单或重复取消已取消订单，正常返回 `200` 和原有状态、时间。Service 在终态分支直接返回，后续不读明细、不锁库存、不更新时间，也不重复释放。已支付再取消、已取消再支付返回 `409 ORDER_STATE_CONFLICT`。支付或取消若遇到 `EXPIRED`，返回 `409 ORDER_EXPIRED`。Worker 遇到任意终态则跳过。无写入的成功分支用回滚结束事务并释放锁。 [终态分流](../../internal/service/order_lifecycle.go#L203) · [锁后早返回](../../internal/service/order_lifecycle.go#L118) · [无写入事务结束](../../internal/service/order_lifecycle.go#L79) · [HTTP 幂等断言](../../tests/integration/order_lifecycle_test.go#L171)

## 状态迁移读写与锁定清单

| 环节 | 实际行为 |
| --- | --- |
| 入口与事务外 | 支付与取消的 Handler 校验开发身份、订单 ID 和空请求体，给请求设置预算。到期由 Worker 用数据库时间筛选候选，逐笔传入订单 ID。 [HTTP 入口](../../internal/handler/order_lifecycle.go#L64) · [候选扫描](../../internal/worker/order_expiration.go#L45) |
| 事务与订单锁 | 开启 `READ COMMITTED`，按订单 ID 对 `orders` 执行 `SELECT … FOR UPDATE`。用户操作还按 `buyer_id` 过滤。缺失或已是终态在此处理。 [事务入口](../../internal/repository/order_reservation.go#L46) · [订单 SQL](../../internal/repository/order_lifecycle.go#L69) |
| 库存锁及条件 | 读 `order_items`，核对明细数量、场次、排序。在 `show_seats` 上按座位 ID 升序以主键逐行 `FOR UPDATE`。取 `UTC_TIMESTAMP(6)` 判定支付和到期资格。 [库存与时间](../../internal/service/order_lifecycle.go#L133) |
| 占用校验与删除 | 按订单 ID 读 `seat_allocations`，确认 `(showtime_id, seat_id)` 与明细集合一致。取消或到期执行 `DELETE … WHERE showtime_id = ? AND seat_id IN (…) AND order_id = ?`，校验删除行数等于订单座位数。支付保留占用。 [占用 SQL](../../internal/repository/order_lifecycle.go#L91) · [行数检查](../../internal/service/order_lifecycle.go#L161) |
| 状态更新 | `UPDATE orders … WHERE id = ? AND status = 'PENDING_PAYMENT'`，支付和到期还附带对应截止条件。要求影响一行。保留 `order_items`，三种状态迁移均无新增行。 [更新 SQL](../../internal/repository/order_lifecycle.go#L104) |
| 提交与错误 | 有状态变化且校验及写入成功才提交。异常或无写入时回滚。仅在确认旧事务结束并仍有预算时按 1213/1205 重新开始事务。提交结果未知时按订单 ID 及适用的购票人条件回查终态，仍无法确认则给出结果未知。 [事务结束](../../internal/service/order_lifecycle.go#L61) · [提交回查](../../internal/service/order_lifecycle.go#L193) |
| 响应与后续 | 支付、取消成功及重复同一终态返回状态与时间。到期任务返回是否释放，Worker 按结果记录。座位图后续读取提交后的归属与订单状态。 [HTTP 映射](../../internal/handler/order_lifecycle.go#L100) · [Worker 结果](../../internal/worker/order_expiration.go#L60) · [座位图推导](../../internal/service/seat_query.go#L181) |

服务事务涉及 `orders`、`order_items`、`show_seats`、`seat_allocations` 四张表。订单行锁保护同单终态，库存行锁协调与其他占用写路径。主键和外键保护唯一性与引用关系，删除与关闭订单在同一事务保持跨表一致。已有集成用例覆盖真实锁竞争、时间戳不变、删除后更新失败回滚、提交回执注入和旧任务跳过。本轮仅核对源码和断言。 [订单与占用 Model](../../internal/model/order.go#L5) · [生命周期用例](../../tests/integration/order_lifecycle_test.go#L27)

即使删除占用已影响两行，若条件更新返回零行且没有 SQL 错误，Service 仍把它当成状态迁移失败。整笔回滚后，订单仍为 `PENDING_PAYMENT`，两条原占用恢复。零行是对行数检查分支的推演；现有集成用例在删除后注入订单更新报错，断言了相同的回滚结果。 [行数检查](../../internal/service/order_lifecycle.go#L168) · [删除后失败用例](../../tests/integration/order_lifecycle_test.go#L301)

## 通过已提交终态核对结果

支付或取消的提交回执不明确时，Service 在剩余预算内用订单 ID 和购票人条件，从事务外普通读主库。查到目标终态则返回已有结果，查到另一终态按实际状态分流。对于支付，查到 `EXPIRED` 返回 `409 ORDER_EXPIRED`，查到 `CANCELLED` 返回 `409 ORDER_STATE_CONFLICT`。查到 `PENDING_PAYMENT` 只能说明回查暂未读到终态；查询失败、仍待支付或无时间核对时返回 `503 ORDER_RESULT_UNKNOWN`，本次调用不自动重跑变更。 [回查 SQL](../../internal/repository/order_lifecycle.go#L69) · [已提交状态分流](../../internal/service/order_lifecycle.go#L193) · [HTTP 错误映射](../../internal/handler/order_lifecycle.go#L108)

现有用例在驱动层注入故障，断言支付回查读到 `PAID` 时返回 200、读到待支付时返回结果未知，以及另一笔取消先提交时返回状态冲突。本轮未执行测试。 [回执故障用例](../../tests/integration/order_lifecycle_worker_test.go#L70)

## 综合场景：取消先提交但回执丢失

取消先锁订单、按顺序锁库存，核对原订单的明细与占用集合，删除对应占用并检查行数，更新一行订单为 `CANCELLED` 后提交。支付在同一条订单行等待。取消若未收到提交回执，且还有预算，Service 会执行一次事务外回查。该查询成功读到 `CANCELLED` 时，取消响应为 `200`，返回持久化的关闭时间。只有未能确认结果时才返回 `503 ORDER_RESULT_UNKNOWN`。支付拿到订单锁后读到 `CANCELLED`，返回 `409 ORDER_STATE_CONFLICT`。最终订单为 `CANCELLED`、历史明细保留、占用已删除。该组合是依据回查与竞争分支的推演。 [占用核对与写入](../../internal/service/order_lifecycle.go#L161) · [取消回查与支付终态分流](../../internal/service/order_lifecycle.go#L193) · [HTTP 映射](../../internal/handler/order_lifecycle.go#L100)

闭卷复测独立答对。取消实际已提交，但提交回执丢失，事务外回查也因连接错误失败，第一次返回 `503 ORDER_RESULT_UNKNOWN`。随后同一购票人再次取消，Service 在订单行锁下读到 `CANCELLED`，返回 `200` 和原有 `closed_at`，直接结束无写入的事务。占用只在第一次提交时删除，关闭时间保持第一次持久化的值。 [锁后终态分支](../../internal/service/order_lifecycle.go#L118) · [重复取消断言](../../tests/integration/order_lifecycle_test.go#L182)

## 面试问答：支付与超时释放竞争

**问题：** 用户支付和超时 Worker 同时处理同一笔待支付订单，怎样避免订单同时变成已支付和已过期？

**标准回答：**

> 支付和超时释放都会在事务里先对订单行加排他锁，同一订单的状态迁移因此串行。拿到锁后，服务重新读取订单状态和数据库当前时间，再按支付截止条件决定结果。若支付先提交，Worker 随后看到订单已支付，就不会释放座位；若到期释放先提交，支付随后看到订单已过期，就会失败。释放占用和更新订单状态也在同一事务里完成。

**补充说明：** 锁后的时间检查和条件更新共同限制状态迁移：支付要求仍为 `PENDING_PAYMENT` 且当前时间早于 `expires_at`；过期要求当前时间达到截止时间。只有过期迁移会删除并核对原订单占用，支付保留占用。真实 MySQL 集成测试覆盖支付先赢和过期先赢两种竞争；本轮只核对源码和测试，没有重新运行。 [订单行锁和迁移](../../internal/repository/order_lifecycle.go#L69) · [锁后校验及事务写入](../../internal/service/order_lifecycle.go#L118) · [竞争测试](../../tests/integration/order_lifecycle_test.go#L38)

**追问：** 支付请求在截止前到达，但拿锁时已过期，还能支付吗？

> 不能。支付先锁订单，再读取订单明细并锁定相关库存，之后才读取 MySQL UTC 时间做截止判断。只要这次锁后采样时间已到 `expires_at`，支付就会失败；使用数据库时间也避免多实例各自的应用时钟偏差影响判断。

**边界追问：** 如果锁后采样仍早于截止时间，但提交发生在截止时间之后呢？

> 支付可以提交成功，因为资格按锁后采样的数据库时间判断。超时 Worker 即使已把这笔订单扫入候选，也必须等订单锁；支付提交后，Worker 拿锁会看到状态为 `PAID`，不会释放占用。

## 专题完整性复核

- 执行链路、SQL 与事务已覆盖三种状态迁移、四张涉及的表、订单行与库存行的加锁顺序、条件更新和影响行数校验。
- 异常和并发时序已覆盖截止边界、支付与到期竞争、旧任务与新占用、删除后更新失败、回执丢失以及成功或失败的回查。
- 设计取舍和面试复述已核对同单状态串行、占用归属保护、原子释放和重复操作的终态返回。支付路径的库存锁保留为待评审项。 [OPT-001](design-backlog.md#opt-001-支付路径可能存在冗余库存锁)
- 综合复述后的变式复测通过，专题记为基本掌握。本次核对源码及已有测试断言，未运行集成测试。

## 面试问答：按订单归属释放座位

**问题：** 过期释放时，如何避免删除其他订单后来取得的座位占用？

**标准回答：**

> 释放前先核对当前占用和订单明细一致；删除时再用原订单 ID 限定范围并检查影响行数。任何不匹配都会回滚，让占用释放和订单状态更新保持在同一笔事务里，避免误删或只释放一部分。

**补充说明：** 订单行锁串行化状态迁移；占用集合核对与带 `order_id` 的条件删除保护座位归属；删除占用和更新订单状态处于同一事务。 [状态迁移与归属校验](../../internal/service/order_lifecycle.go#L118) · [限定订单 ID 的删除](../../internal/repository/order_lifecycle.go#L99)

**追问：** 删除影响行数少于订单明细数，如何处理？

> 立即让事务失败并回滚。这样已经删除的占用会恢复，订单状态也不会更新，避免只释放部分座位却把订单标记为 `EXPIRED` 或 `CANCELLED`。 [删除行数检查](../../internal/service/order_lifecycle.go#L169) · [同事务状态更新](../../internal/service/order_lifecycle.go#L179)
