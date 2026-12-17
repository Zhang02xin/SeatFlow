# 请求幂等

## 幂等键的作用域与请求摘要

`orders` 的联合唯一索引 `uq_orders_buyer_request_key` 约束 `(buyer_id, request_key)`。Repository 也按这两列查询原订单。这使同一个购票人的同一个键跨场次仍指向原订单，不同购票人可以各自使用相同的键。 [订单 Model](../../internal/model/order.go#L5) · [查询原订单](../../internal/repository/order_reservation.go#L28)

定位原订单后，Service 比较当前请求计算出的摘要与 `orders.request_hash`。两者相等则读取原订单明细、返回原单，HTTP 为 `200`。两者不同则返回 `409 IDEMPOTENCY_CONFLICT`。事务外预查未命中时，才进入首次建单的写事务。 [幂等预查](../../internal/service/order_reservation.go#L78) · [摘要比对](../../internal/service/order_reservation.go#L292) · [响应分支](../../internal/handler/order_reservation.go#L47)

例如甲用 `k1` 成功预订场次 101。甲又用 `k1` 预订场次 102，会命中原订单，但场次不同会让摘要不同。乙用 `k1` 预订场次 102 时，自己的 `buyer_id` 不会命中甲的订单，仍须通过自己的库存和售卖校验。已有集成用例断言同一购票人跨场复用原键返回 409，以及另一购票人使用同键仍可建单。本轮核对了断言，未运行测试。 [幂等范围断言](../../tests/integration/order_reservation_test.go#L372)

### 面试复述

> SeatFlow 用购票人 ID 和幂等键定位原订单，用请求摘要核对这次请求的场次和座位是否相同。相同就重放，有变化就报幂等冲突。

## 请求规范化与摘要计算

Handler 将场次和座位字符串解析为正整数。Service 按数值对座位 ID 升序排序，然后把 `v1`、场次和逗号分隔的有序座位 ID 写成三行规范串，末尾无换行，计算 SHA-256。调用方身份和幂等键另用于查找原订单。 [ID 解析](../../internal/handler/order_reservation.go#L174) · [排序](../../internal/service/order_reservation.go#L78) · [摘要计算](../../internal/service/order_reservation.go#L337)

同一购票人、同一个键下，场次 `"0101"` 和座位 `["0702","0701"]` 会规范化为场次 101、座位 701 和 702。因此与原请求 `"101"`、`["701","702"]` 计算出相同摘要。查到已提交的原订单后走 `200` 重放。座位顺序和前导零只是输入表示方式。现有用例分别覆盖规范串、带前导零的重放以及不同座位顺序的并发重放。本轮只核对用例。 [摘要单测](../../internal/service/order_reservation_test.go#L10) · [前导零重放](../../tests/integration/order_reservation_test.go#L201) · [并发重放](../../tests/integration/order_reservation_test.go#L357)

## 同键并发与联合唯一索引

事务外预查可以让已提交的重复订单直接重放。两个并发请求如果都在原订单提交前查询，会同时查不到原单。写事务先锁场次，再尝试插入临时订单。若两个请求的 `(buyer_id, request_key)` 相同，后插入的一方会在联合唯一索引上等待先插入的事务结束。 [预查入口](../../internal/service/order_reservation.go#L78) · [临时订单插入](../../internal/service/order_reservation.go#L176)

先插入的一方提交后，等待方的插入触发幂等唯一键冲突。等待方先结束自己的事务，再查询并对比已提交订单的摘要。同摘要重放原单，返回 `200`；不同摘要返回 `409 IDEMPOTENCY_CONFLICT`。如果先插入的一方回滚，且没有其他请求取得该键，等待方的插入有机会继续。通过后续校验和提交后，它可以成为该键的首次成功建单，返回 `201`。 [冲突识别](../../internal/repository/order_reservation.go#L142) · [冲突后回查](../../internal/service/order_reservation.go#L140) · [MySQL 并发断言](../../tests/integration/order_reservation_test.go#L357)

并发用例断言先提交方成功、等待方随后重放或报冲突。另一个用例在失败事务完成回滚后重新使用原键成功建单；本轮等待方在先插入方回滚后继续的具体时序属于推演。 [回滚后重新建单用例](../../tests/integration/order_reservation_test.go#L403)

闭卷串联中，两笔请求的买家和键相同，前导零与乱序座位规范化后摘要相同。B 已发出订单插入语句，等待发生在这条语句内部。A 提交后，同一条插入返回联合唯一索引冲突。B 先整笔回滚，再从事务外查询原单并核对摘要。摘要相等返回 `200`；将一张座位换成其他座位从比对这一步开始分流，返回 `409 IDEMPOTENCY_CONFLICT`。`orders` 的主键是订单 ID，幂等冲突来自另一条联合唯一索引。 [订单键定义](../../internal/model/order.go#L5) · [回滚后回查](../../internal/service/order_reservation.go#L140)

## 为什么要在锁座前插入临时订单

事务外预查可能错过并发提交。对找到的场次，Service 先取得场次共享锁，插入临时订单并处理幂等键，再检查场次状态、共享锁定库存配置、写入占用并复核售卖窗口。这使同键请求能先重放已提交订单，同时节省重复请求的库存加锁和校验。未提交的临时记录仍随失败事务回滚。 [事务内顺序](../../internal/service/order_reservation.go#L176) · [锁后业务校验](../../internal/service/order_reservation.go#L209)

假设同键同内容的 B 在 A 提交前预查未命中，A 却已于停售前通过校验并最终提交。B 继续处理时已到停售点。现有顺序让 B 从唯一键冲突分支回查并以 `200` 重放。如果把临时订单插入移到售卖窗口校验之后，且保留原错误分支，B 会先返回 `409 SALE_NOT_OPEN`。这个对照属于源码推演。现有集成测试另验证已提交订单在场次关闭后的预查重放。本轮未运行测试。 [窗口校验](../../internal/service/order_reservation.go#L224) · [关闭后重放断言](../../tests/integration/order_reservation_test.go#L199)

## 订单终态与幂等重放

订单取消或过期时，Service 关闭订单并释放占用，原订单、幂等键和历史明细继续保留。重放读取订单的当前状态，按历史明细返回当时的价格及座位标签。用同键原样重试不会再次竞争库存或续期。 [状态更新](../../internal/repository/order_lifecycle.go#L99) · [重放结果构造](../../internal/service/order_reservation.go#L292)

甲以 98 元建单后主动取消，座位释放并调价至 180 元。同键同内容重试返回 `200`、原订单 ID、`CANCELLED` 与 98 元，座位归属不变。改用全新的键，且场次仍可售、库存可用，建单成功后返回 `201`、新订单 ID、`PENDING_PAYMENT` 与 180 元，并写入新的占用。这里的取消调价是源码推演。现有集成用例断言原订单过期后，同键重放仍返回原 ID、`EXPIRED` 与历史原价。 [原订单过期重放断言](../../tests/integration/order_lifecycle_test.go#L324)

## 前端保留原请求以便重试

选座页在首次发送前，把买家、场次、原座位列表和生成的幂等键保存到标签页的 `sessionStorage`。超时、网络异常及 `5xx` 保留待确认请求。刷新会恢复这份请求，座位图刷新只有在不存在待确认请求时才从当前选择剔除不可选座位。收到成功响应或明确的 `4xx` 失败后，页面清掉待确认记录。 [选座初始化](https://github.com/Zhang02xin/SeatFlow-Web/blob/main/src/pages/Seats.vue#L20) · [座位图刷新](https://github.com/Zhang02xin/SeatFlow-Web/blob/main/src/pages/Seats.vue#L46) · [提交流程](https://github.com/Zhang02xin/SeatFlow-Web/blob/main/src/pages/Seats.vue#L96) · [重试判定](https://github.com/Zhang02xin/SeatFlow-Web/blob/main/src/api.ts#L33)

原样重试 `[701, 702]` 时，若原订单已提交，服务查到原单、摘要匹配，返回 `200`。如果沿用旧键却删掉 702，仍查得到原单，但摘要改变，返回 `409 IDEMPOTENCY_CONFLICT`。浏览器用例断言原单已提交、前端超时并刷新后原键和请求体原样重放，最终只有一个订单。本轮只核对断言。 [摘要比对](../../internal/service/order_reservation.go#L292) · [浏览器用例](https://github.com/Zhang02xin/SeatFlow-Web/blob/main/tests/browser/02-purchase.spec.ts#L115)

## 综合场景与专题复核

浏览器超时，原单随后过期，另一买家重新预订了旧单曾占用的座位。原浏览器重发原键和完整座位列表，后端按购票人与请求键查到旧单，确认摘要后返回 `200` 和原订单的 `EXPIRED` 状态。整条重放路径只读订单和明细，另一买家的占用不变。若用原键换成另一张空闲座位，命中原单后在摘要比对阶段返回 `409 IDEMPOTENCY_CONFLICT`。 [原单和明细查询](../../internal/repository/order_reservation.go#L28) · [过期后重放用例](../../tests/integration/order_lifecycle_test.go#L324)

已核对 Handler 入口、规范化、两列查询、临时订单的联合唯一索引、同键等待、冲突后回滚再查、不同摘要分流及终态重放。正常读路径不锁库存；同键并发的写路径使用 [建单顺序](03-seat-reservation.md#建单顺序)，在场次共享锁之后、库存共享锁之前通过订单插入裁决键归属。重试预算、提交结果未知和连接收尾在专题 05 展开。测试证据与推演分别标明，本轮未执行测试。

## 面试问答：同一幂等键修改座位

**问题：** 用户复用原幂等键，但把请求中的座位改了，系统怎么处理？

**标准回答：**

> 后端会用买家和幂等键找到原订单，再比较这次请求的摘要。座位明细变了，摘要就不匹配，系统返回 `409 IDEMPOTENCY_CONFLICT`，不会把它当成原请求重放，也不会创建第二笔订单。幂等重试要沿用原来的请求内容。

**补充说明：** 摘要基于版本、场次 ID 和排序后的座位 ID 计算；单纯调整座位列表顺序会规范化成同一摘要，换座位或换场次才会冲突。 [摘要算法](../../internal/service/order_reservation.go#L337) · [摘要比较](../../internal/service/order_reservation.go#L292) · [HTTP 错误映射](../../internal/handler/order_reservation.go#L47)

**追问：** 只调整同一组座位的输入顺序，摘要会变化吗？

> 不会。Service 会先按座位 ID 升序排列，再计算摘要，所以相同场次和相同座位集合会得到相同摘要，重试时可以命中原订单。

## 面试问答：幂等键的作用范围

**问题：** 不同买家能否使用相同的幂等键？

**标准回答：**

> 可以。SeatFlow 的幂等键按买家隔离，数据库用 `(buyer_id, request_key)` 联合唯一索引约束。同一个键被不同买家使用时，各自对应自己的请求和订单，不会互相冲突。

**补充说明：** 对同一买家而言，键的作用范围不按场次区分。同一买家把同一个键用于另一个场次会命中已有订单，但场次进入请求摘要，因此内容不同会返回幂等冲突。 [唯一索引](../../internal/model/order.go#L5) · [订单查询条件](../../internal/repository/order_reservation.go#L28) · [摘要计算](../../internal/service/order_reservation.go#L337)

**追问：** 同一买家先用该键请求场次 101，之后改为场次 102 呢？

> 系统会找到这个买家和幂等键对应的原订单，再比较摘要。场次 ID 不同，摘要不匹配，系统返回 `409 IDEMPOTENCY_CONFLICT`，不会把同一个键指向另一笔不同内容的订单。

## 面试问答：不同内容的同键并发请求

**问题：** 同一买家并发提交两个相同幂等键、不同座位内容的请求，且两次预查询都未命中，结果是什么？

**标准回答：**

> 两个事务会在 `(buyer_id, request_key)` 联合唯一键处竞争。先到请求提交后，等待方回滚并核对原单；摘要不同就返回幂等冲突。先到请求回滚后，等待方可以继续建单，但仍要通过自己的库存和业务校验才能提交。

**补充说明：** 竞争点是订单表联合唯一索引，不是订单行锁。先插入事务之后才锁库存，因此若它提交，等待方不会继续锁座。现有真实 MySQL 集成用例覆盖不同摘要并发竞争，断言先到方创建、等待方冲突；测试通过占用外部库存锁构造先到方等待的时序。本轮只核对已有断言，没有重新运行测试。 [事务写入顺序](../../internal/service/order_reservation.go#L176) · [幂等并发测试](../../tests/integration/order_reservation_test.go#L382)

## 面试追问：过期订单使用原键重试

**标准回答：**

> 会重放原订单，返回它当前的 `EXPIRED` 状态和原订单信息，不会因为过期就用同一个键重新抢座。用户要重新购买，需要生成新的幂等键；新请求再按当前售卖状态和座位库存正常校验。

**补充说明：** 订单终态和幂等键记录都会保留，重放读取历史订单及明细，不恢复占用，也不续期。 [重放结果](../../internal/service/order_reservation.go#L292) · [过期后重放用例](../../tests/integration/order_lifecycle_test.go#L324)

**追问：** 座位已被另一买家重新订走，原买家用原键和原座位重试会怎样？

> 不会影响新买家的占用。请求按原买家的 ID 和幂等键找到旧订单，摘要匹配后直接重放，返回 `200` 和旧订单当前的 `EXPIRED` 状态；这条路径只读取旧订单及明细，不会重新锁座或修改占用。买家 ID 是幂等键作用域的一部分，用来定位订单，不是数据库锁。

### 面试复述

> 提交前，浏览器保存原请求和幂等键。后端按购票人与键查原订单，再核对规范化摘要。并发预查都未命中时，用数据库唯一索引限制同键订单数。同键同内容返回原单的当前状态和原价格快照，换了场次或座位就报冲突。原单过期或取消后，重放也不会重新占座。
