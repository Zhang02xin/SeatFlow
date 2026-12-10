# 原子锁座与订单创建

## 用稳定存在的库存行作为加锁点

在同一场次争抢同一座位时，空闲座位通常还没有 `seat_allocations` 记录。SeatFlow 在 `READ COMMITTED` 事务中对稳定存在的 `show_seats` 行执行按主键定位的排他锁定读。Repository 通过同一事务连接执行 SQL。 [事务入口](../../internal/repository/order_reservation.go#L46) · [锁库存](../../internal/repository/order_reservation.go#L92)

```sql
SELECT seat_id, venue_id, sale_enabled, price_minor
FROM show_seats
WHERE showtime_id = ? AND seat_id = ?
FOR UPDATE;
```

假设甲先锁定同场同座，乙需要等它释放。甲若提交占用，乙取到库存锁后才执行占用查询，在当前隔离级别能看到已经提交的占用，建单返回 `409 SEAT_UNAVAILABLE`。甲若回滚，乙不会读到甲未提交的占用，但仍要执行自己的业务校验。占用表主键独立保证同场同座只能有一条占用。 [占用读](../../internal/repository/order_reservation.go#L101) · [占用主键](../../internal/model/order.go#L36) · [建单校验](../../internal/service/order_reservation.go#L209)

场次先以共享锁读取。库存逐行查询结束后，Service 再从 MySQL 取得 `UTC_TIMESTAMP(6)`，以此检查售卖窗口，再核对库存是否齐全、可售与有无占用。即使前一事务回滚，等待期间也可能跨过停售时间。这时返回 `409 SALE_NOT_OPEN` 并回滚本次写入。集成用例断言同座竞争只有一个成功，并覆盖等待跨越停售时间。回滚后的乙事务是源码时序推演，本轮未重跑测试。 [锁与数据库时间](../../internal/repository/order_reservation.go#L72) · [同座竞争](../../tests/integration/order_reservation_test.go#L264) · [窗口边界](../../tests/integration/order_reservation_test.go#L338)

### 面试复述

> 空闲座位没有当前占用行，但场次库存行已经存在。建单先锁库存，再用锁后时间检查售卖窗口和当前占用。同座竞争会在这条库存记录上串行，最后占用表的主键还会拒绝重复占用。

## 多座位按同一顺序加锁

Service 复制请求中的座位 ID 后按数值升序排序。进入建单事务后，Repository 按这个顺序逐座执行主键等值的 `FOR UPDATE`。如果两个请求分别按 `701 → 702` 和 `702 → 701` 加锁，它们可能各持一行并等待另一行。统一排序消除这种因库存取锁次序相反而形成的循环，其他资源上的死锁仍需处理。 [规范化](../../internal/service/order_reservation.go#L78) · [逐座加锁](../../internal/service/order_reservation.go#L209)

甲请求 `[701,703]`，乙请求 `[703,702]`，排序后分别锁 `701 → 703` 和 `702 → 703`。若甲先锁住 703 并提交，乙取到锁后在写明细、写占用之前查到现有占用，返回 `SEAT_UNAVAILABLE`。回滚已插入的临时订单并释放库存锁。乙对 702 的排他锁只是事务期间的访问控制，702 没有生成乙的占用记录。 [占用复核](../../internal/service/order_reservation.go#L235) · [回滚](../../internal/service/order_reservation.go#L140) · [占用写入](../../internal/service/order_reservation.go#L278)

集成用例检查部分重叠请求仅一人成功、失败请求独有的座位仍无占用，以及无重叠请求可以完成。这里的 701/702/703 时序为依据源码的推演，本轮仅核对测试断言。 [重叠及无重叠场景](../../tests/integration/order_reservation_test.go#L289)

## 场次共享锁与库存排他锁

建单先用 `FOR SHARE` 按主键锁 `showtimes`，保护读到的场次状态和售卖时间配置。多个建单可以同时持有这条场次行的共享锁。运营更新该行时需要排他锁，要等共享锁释放。按场次和座位主键锁定的库存行使用 `FOR UPDATE`，负责同场同座的竞争。 [场次锁](../../internal/repository/order_reservation.go#L72) · [库存锁](../../internal/repository/order_reservation.go#L92)

只看甲已持有的场次 101 共享锁和库存 `(101, 701)` 排他锁，乙可以取得场次 101 共享锁及库存 `(101, 702)` 排他锁。运营更新 `CLOSED` 在场次 101 行等待。若统一把场次读改成排他锁，买不同座位的事务也会在同场行串行。共享锁保护配置值的并发变更，售卖时间仍可能在等待中跨越边界，所以库存加锁后还要重新读数据库当前时间。 [锁后时间与校验](../../internal/service/order_reservation.go#L209) · [停售竞争断言](../../tests/integration/order_reservation_test.go#L317)

## 串联：先读到占用与插入时撞主键

甲、乙同时争抢 703 时，乙持有场次共享锁，插入临时订单，再按序锁 702、703。甲先成功提交。乙取到 703 的锁后，如果售卖条件仍满足，会在 `HasAllocation` 查询中看到甲的占用。这一步在写入明细、占用之前执行。乙回滚临时订单并释放锁，正常返回 `409 SEAT_UNAVAILABLE`。运营需要等待场次共享锁全部释放。 [临时订单写入](../../internal/service/order_reservation.go#L176) · [占用查询](../../internal/repository/order_reservation.go#L101) · [回滚](../../internal/service/order_reservation.go#L140)

若实际执行占用插入并遇到 MySQL 1062，Service 才会走写入冲突分支。前置读发现占用与插入被主键拒绝返回同一业务错误，但事务推进到的步骤不同。 [写入冲突分支](../../internal/service/order_reservation.go#L278) · [HTTP 映射](../../internal/handler/order_reservation.go#L57)

反事实推演中，假设只省略占用查询，保留库存锁、占用主键和事务。乙会继续写订单及明细，随后在插入 703 的占用时遭遇 1062。Service 回滚整笔事务，乙的订单、明细和占用均不会留下，甲已提交的占用保留。现有集成用例通过注入第二条占用写入失败来检验跨表回滚；它覆盖回滚结果，注入的错误类型与本推演不同。 [占用写入](../../internal/service/order_reservation.go#L278) · [跨表回滚用例](../../tests/integration/order_reservation_test.go#L389)

## 停售、开演与订单截止时间

两处时间采样各有用途。场次共享锁取得后，Service 先读数据库 UTC 时间构造临时订单。逐座锁库存后再次取数据库时间，判断该场次是否为 `ON_SALE` 且时间处于 `[sales_open_at, sales_close_at)`。成功建单时，第二次采样成为最终的 `created_at`，`expires_at = min(created_at + 5 分钟, starts_at)`。已有待支付订单的模拟支付依据它自己的截止时间。 [临时订单](../../internal/service/order_reservation.go#L176) · [锁后采样](../../internal/service/order_reservation.go#L209) · [到期计算](../../internal/service/order_reservation.go#L263) · [支付截止](../../internal/service/order_lifecycle.go#L150)

例如 19:28 停售、19:30 开演，19:27:30 通过锁后校验并成功建单，五分钟上限原为 19:32:30，截断后 19:30 到期。19:29 已过新订单的售卖窗口，存量待支付订单仍有支付资格。集成用例断言等待跨越停售时间会失败、订单期限按开演截断。该组合场景是依据实现的推演，本轮未运行测试。 [等待跨停售](../../tests/integration/order_reservation_test.go#L338) · [开演截断](../../tests/integration/order_reservation_test.go#L389)

## 锁定读、快照读与隔离级别

当前事务显式使用 `READ COMMITTED`。库存上的 `SELECT ... FOR UPDATE` 是锁定读，决定同座竞争何时能继续。锁后执行的 `HasAllocation` 是普通 `SELECT`，使用本条语句自己的读视图，因此可以看到等待期间已经提交的占用。事务开启前的幂等查询不属于这次写事务。 [隔离级别和查询](../../internal/repository/order_reservation.go#L64) · [锁后占用读](../../internal/repository/order_reservation.go#L92) · [事务前幂等预读](../../internal/service/order_reservation.go#L91)

假设乙在同一事务内多做一次普通占用查询，当时甲尚未提交。甲随后提交，乙取得库存锁，再查占用。`READ COMMITTED` 的第二次查询会读到甲；`REPEATABLE READ` 的第二次普通查询会沿用首次一致性读建立的快照，看不到这条后来提交的占用。获得库存锁不会刷新已经建立的普通读快照。此处的 RR 对照是基于 InnoDB 语义的反事实推演。仓库中的同座竞争用例沿用当前 RC，本轮未执行。 [MySQL 隔离级别](https://dev.mysql.com/doc/refman/8.4/en/innodb-transaction-isolation-levels.html) · [同座竞争断言](../../tests/integration/order_reservation_test.go#L264)

如果此前没有建立读视图，且乙在甲提交后才执行事务内第一次普通一致性读，RR 同样能看到甲的占用。决定结果的是该事务首个一致性读建立快照的时点。 [MySQL 一致性读](https://dev.mysql.com/doc/refman/8.4/en/innodb-consistent-read.html)

## 单次建单读写与锁定清单

| 环节 | 实际行为 |
| --- | --- |
| 入口与校验 | `POST /api/v1/orders`，Handler 校验开发身份、幂等键、JSON 媒体类型和 4 KiB 请求体，场次及座位 ID 为正整数十进制字符串，每单 1 至 8 个互异座位。 [Handler](../../internal/handler/order_reservation.go#L24) |
| 事务外 | Service 数值排序座位 ID，生成请求摘要。按 `buyer_id + request_key` 普通读 `orders`，命中时核对摘要并按订单 ID 读 `order_items` 返回原订单或报冲突。未命中才开始写事务。 [预读](../../internal/service/order_reservation.go#L78) · [重放](../../internal/service/order_reservation.go#L292) |
| 开启事务 | 从 `database/sql` 连接池借出一条连接，显式开启 `READ COMMITTED`，以下业务读写共享一个 `tx`。 [事务入口](../../internal/repository/order_reservation.go#L46) |
| 场次锁及临时写入 | `SELECT … FROM showtimes WHERE id = ? FOR SHARE`。查不到场次则结束。读取 MySQL UTC 时间后 `INSERT INTO orders` 写待支付临时订单，核对一行并处理幂等唯一键冲突，随后检查场次状态。 [场次 SQL](../../internal/repository/order_reservation.go#L72) · [临时订单](../../internal/service/order_reservation.go#L176) |
| 库存锁及校验 | 对每个座位按数字升序执行 `SELECT … FROM show_seats WHERE showtime_id = ? AND seat_id = ? FOR UPDATE`。全部查询结束后执行 `SELECT UTC_TIMESTAMP(6)`，检查售卖窗口、库存存在与开关，再用 `SELECT seat_id FROM seat_allocations WHERE showtime_id = ? AND seat_id IN (…) LIMIT 1` 检查当前占用。 [仓储 SQL](../../internal/repository/order_reservation.go#L81) · [锁后校验](../../internal/service/order_reservation.go#L209) |
| 计算快照 | 按场馆和座位集合读 `venue_seats` 的票面信息，结合锁内读到的 `show_seats.price_minor` 生成明细，累加金额并检查溢出，计算最终创建与到期时间。 [快照查询](../../internal/repository/order_reservation.go#L107) · [快照构造](../../internal/service/order_reservation.go#L243) |
| 持久化与约束 | 若最终值变化，按订单 ID 且 `status = 'PENDING_PAYMENT'` 更新 `orders`，核对一行。然后批量插入 `order_items` 与 `seat_allocations`，各核对 N 行。占用外键引用明细，所以明细必须先写。主键保证同场同座唯一占用。建单没有删除操作。 [写入代码](../../internal/service/order_reservation.go#L272) · [约束](../../internal/repository/schema_constraints.sql#L19) |
| 提交、回滚与异常恢复 | 事务体和取消检查均通过才发出提交。业务失败回滚整笔事务。同键并发冲突先回滚再查原订单。1213 或 1205 在确认回滚后才尝试重跑，最多三次且受请求预算约束。提交结果未知时在剩余预算内按原键核对，未能确认则返回 `ORDER_RESULT_UNKNOWN`。 [事务结束及重试](../../internal/service/order_reservation.go#L113) |
| 响应与后续 | 确认新建提交后返回 `201`，重放原单返回 `200`。建单直接提交 MySQL 状态，由服务内 Worker 后续独立扫描到期订单。 [HTTP 结果](../../internal/handler/order_reservation.go#L47) · [Worker 扫描](../../internal/worker/order_expiration.go#L44) |

涉及 `showtimes`、`show_seats`、`venue_seats`、`orders`、`order_items`、`seat_allocations` 六张表。核心不变量是一笔成功订单的张数、金额、明细与占用一致，并且同场同座只能有一个当前归属。仓库中的场次锁、库存竞争、部分重叠、金额、跨表失败、1213、1205 和提交回执用例覆盖各自的边界。RR 反事实与本轮教学变式属于推演；本轮未运行测试。 [建单集成测试目录](../../tests/integration/order_reservation_test.go#L29) · [提交回执用例](../../tests/integration/order_commit_test.go#L19)

明细及占用须按外键依赖的顺序写。在 InnoDB 中，先插入占用会在这条语句上因缺少对应明细而报错。把后续明细插入放在同一事务中也无法通过先执行的语句。Service 收到错误后负责整笔回滚。 [MySQL 外键规则](https://dev.mysql.com/doc/refman/8.4/en/create-table-foreign-keys.html) · [占用外键](../../internal/repository/schema_constraints.sql#L25) · [建单回滚](../../internal/service/order_reservation.go#L140)

## 综合场景：写入占用时遇到普通 SQL 错误

先锁场次并插入临时订单，再按 `701 → 702` 取库存排他锁。最终售卖、库存和占用校验通过后，先确定金额与截止时间，再写两条明细及占用。若第二条占用写入遇到普通 SQL 执行错误，且未发出提交、回滚正常，Service 回滚整笔事务。此次请求在订单、明细与占用三表中均无新增记录，Handler 返回 `500 INTERNAL_ERROR`。占用写入成功的对照分支在确认事务提交后返回 `201`。集成用例分别断言注入第二条占用失败时的 500 与三表计数。本轮仅核对这些断言。 [核心写入](../../internal/service/order_reservation.go#L263) · [回滚与错误分类](../../internal/service/order_reservation.go#L140) · [HTTP 映射](../../internal/handler/order_reservation.go#L47) · [失败断言](../../tests/integration/order_reservation_test.go#L403)

### 面试复述

> Handler 校验请求，Service 规范化参数并做幂等预查。首次建单开启 READ COMMITTED 事务，先共享锁定场次、写临时订单，再按座位 ID 排他锁定库存。锁后复核售卖时间、库存和占用，按最终价格写订单、明细与占用。三者共同提交后才返回 201，失败则按原因回滚或进入对应的错误处理。

## 专题完整性复核

- 已核对从 HTTP 参数到六张数据库表的完整执行链路、事务边界、关键 SQL、锁对象与顺序、约束和受影响行数。成功并发时序、部分重叠回滚、停售边界和 RR 反事实均标明了适用条件。 [HTTP 入口](../../internal/handler/order_reservation.go#L24) · [仓储 SQL](../../internal/repository/order_reservation.go#L28)
- 已覆盖普通写入失败、锁等待、售卖窗口、占用冲突及提交结果未知的分流，记录了范围、取舍与面试复述。幂等竞争细节和具体重试时序由专题 04、05 继续展开。 [事务错误分流](../../internal/service/order_reservation.go#L113) · [建单验收报告](../milestones/02.4-acceptance.md)

## 闭卷复测记录

- **独立答对**：普通 SQL 写入失败与应用整单回滚的区别、复合外键的约束方向、`REPEATABLE READ` 下普通读复用读视图、占用表复合主键兜底。
- **提示后答通**：为什么锁库存行而非占用行；为什么同座竞争通常在拿锁后的占用查询中就发现冲突，而非等到插入时报错。
- **换场景复测**：独立说出乙在锁后查询发现甲的占用，跳过占用插入并回滚。能定位同一场次的库存行，锁点的理由还需补全：库存行在座位空闲时已经存在，空闲时尚无占用行可供两笔事务锁定。

## 面试问答：多座建单的原子性

**问题：** 用户选了两个座位，建单时其中一个已被别人抢先占用，怎样避免只占到一个座位却留下待支付订单？

**标准回答：**

> 多座建单是在一笔 MySQL 事务里完成的。系统先按顺序锁定这次请求涉及的库存行，再在锁后检查整组座位是否已有占用；只要发现一个冲突，就让这笔事务回滚。因此临时写入的订单不会提交，也不会留下部分明细或部分座位占用。全部校验通过后，订单、明细和占用才一起提交。座位占用表的复合主键则作为最后一道约束，保证同一场次同一座位不会出现两条归属。

**补充说明：** 用户最初提到的“查询已有归属”是实际机制的一部分，但查询发生在库存行排他锁之后。比如甲、乙都要 701 和 702，甲先锁定并占用 702；乙等拿到 702 的库存锁后，才检查整组占用，因此能看到甲已提交的 702 并回滚。建单事务会先插入一个尚未提交的待支付订单，所以冲突时回滚也会撤销这条临时订单。普通预查询本身不能解决并发竞争，因为两个请求可能都先读到“空闲”。 [事务与锁后校验](../../internal/service/order_reservation.go#L176) · [库存锁和占用查询](../../internal/repository/order_reservation.go#L92) · [回滚路径](../../internal/service/order_reservation.go#L140)

**验证证据：** 真实 MySQL 集成用例覆盖部分重叠请求，并断言失败请求独有的座位没有留下占用；另有注入第二条占用写入失败、检查订单、明细和占用均回滚的用例。该场景的并发时序以对应测试断言和源码为依据，本轮未重新运行测试。 [部分重叠用例](../../tests/integration/order_reservation_test.go#L289) · [写入失败回滚用例](../../tests/integration/order_reservation_test.go#L389)

## 面试问答：库存锁与占用唯一约束

**问题：** 为什么锁库存行，而不是锁占用表？多个座位如何降低死锁风险？复合主键在哪一步发挥作用？

**标准回答：**

> 我们锁场次库存行，因为座位空闲时占用表里还没有对应记录，不能把它作为稳定的锁点；库存行始终存在，可以按座位锁定。多座位请求会按座位 ID 升序加锁，避免请求顺序不同导致这些库存行形成循环等待。最后，`seat_allocations` 上场次 ID 和座位 ID 的复合主键会在插入时兜底，保证同一场次的同一座位只有一条当前占用记录。

**补充说明：** 固定顺序降低的是由这些库存行加锁顺序相反引起的死锁风险，不代表系统不会因其他资源或事务路径产生死锁。 [库存行锁](../../internal/repository/order_reservation.go#L92) · [座位排序与逐行加锁](../../internal/service/order_reservation.go#L78) · [占用表主键](../../internal/model/order.go#L36)

**训练记录：** 用户能独立说明反向加锁造成的循环等待。口述时可用“甲锁 701 等 702，乙锁 702 等 701”作简短例子；准确边界是固定座位锁顺序消除这一类锁序死锁，并不承诺系统绝无其他死锁。

## 面试追问：唯一约束与并发查询

**问题：** 如果两个请求同时查询占用，都读到座位空闲，怎样避免两笔订单都成功？

**标准回答：**

> 数据库唯一约束是最后一道防线：同一场次和座位只能插入一条占用。如果两个事务最终都尝试插入，后提交的一方会遇到唯一键冲突，整笔建单事务回滚。SeatFlow 正常流程还会先按固定顺序锁定场次库存行，所以同座请求会在锁后检查占用时串行，不会都基于同一个空闲结果继续写入。

**补充说明：** 实际代码先对 `show_seats` 执行 `FOR UPDATE`，之后才调用 `HasAllocation`；占用插入返回 MySQL 1062 时也映射为座位不可用。两层保障职责不同：库存行锁协调正常并发流程，`seat_allocations` 的 `(showtime_id, seat_id)` 主键保护最终数据不变量。 [库存锁与占用查询](../../internal/repository/order_reservation.go#L92) · [冲突映射](../../internal/service/order_reservation.go#L278) · [复合主键](../../internal/model/order.go#L36)

**验证证据：** 真实 MySQL 集成测试包含同座竞争、部分重叠竞争和占用写入失败回滚场景；本轮只核对已有源码和测试，没有重新执行。 [集成场景](../../tests/integration/order_reservation_test.go#L29)
