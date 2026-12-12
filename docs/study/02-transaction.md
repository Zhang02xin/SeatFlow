# 02 核心交易与并发控制

## 数据模型及不变量

| 结构 | 约束与用途 |
| --- | --- |
| `events`、`venues`、`venue_seats`、`showtimes` | 演出、布局及售卖窗口，物理段表达过道 |
| `show_seats` | 按场次和座位保存当前单价与可售开关 |
| `orders` | 买家和请求键唯一，摘要绑定建单内容，记录状态与截止时间 |
| `order_items` | 订单明细及购买时单价和座位标签快照 |
| `seat_allocations` | 主键为场次和座位，归属于具体订单及明细 |
| `order_outbox` | 启用通知时由同一个终态事务插入，一单一个事件 |

```mermaid
stateDiagram-v2
  [*] --> PENDING_PAYMENT: 建单并占座
  PENDING_PAYMENT --> PAID: 截止前支付，保留占用
  PENDING_PAYMENT --> CANCELLED: 取消，释放
  PENDING_PAYMENT --> EXPIRED: 到期回收，释放
```

支付在取到订单锁后用库时判断截止，等到截止后即使请求发得早也会失败。待支付订单在截止后仍允许取消，因此主动取消和到期竞争以先拿锁并完成的终态裁决。支付在截止前完成锁内判定和更新后，即使随后才收到提交回执，也可以成功。相同终态重放返回现有结果，其他终态冲突。已支付占用保留，无退款分支。

## 建单调用链与实际顺序

`RegisterOrderReservation` → `OrderReservation.Create` → `Begin` → `writeReservation`。将座位 ID 排序、拒绝重复、计算摘要。先用买家及请求键查已提交订单，同摘要返回原结果，异摘要报冲突。插入订单仍使用唯一键仲裁两个都预查不到的请求。带推荐报价时，摘要还绑定币种和期望总价。

事务使用 READ COMMITTED。按共享锁读取场次，取库时并插入带请求键的订单。接着检查场次状态，以升序共享锁读取库存配置，复核售卖、可售开关和报价，写明细后按排序插入占用。占用写入或等待重复键结束后再次核对售卖窗口、调整创建与到期时间，最后提交。任一失败整笔回滚。保留通常为 5 分钟，截止不会越过场次开始时间。

同座 A 与 B 可以同时取得配置共享锁。两者在占用主键处竞争。A 提交成功后 B 的插入报重复并回滚，A 回滚时 B 有机会取得该键。若 A 是取消事务，B 可能直到 A 删除占用并提交后才获座。多个座位部分重叠时，同一顺序降低交叉等待，回滚保证已写的部分明细与占用一起撤销。普通快照读只反映已观察到的数据，唯一键裁决写入。

## 支付、取消与回收

`RegisterOrderLifecycle` → `Pay` 或 `Cancel` → `transitionOrder` → `applyOrderTransition`。Worker 由 `ExpirationCandidates` 扫描候选，`Expire` 复用同一迁移函数。支付和取消排他锁定匹配买家的订单，回收按主键跳锁。随后核对状态、明细、库时和原占用。取消及到期按订单归属删除占用并核对行数，再条件更新订单。付款只更新状态及付款时间。订单终态和可选事件一同提交。

2.8 前建单已共享锁定场次，但逐座使用库存排他锁，状态迁移也显式取库存排他锁。库存排他锁让同座建单、释放及支付彼此等待，影响热点场次的交易周转。当前用订单排他锁串行化同单迁移，用场次和库存共享锁稳定配置，用占用唯一键处理同座竞争。隐式写锁依然存在，INSERT、DELETE、UPDATE、外键和重复键检查会触发相应记录或索引锁。RC 降低普通查询范围的间隙锁使用，外键和重复检查仍保留必要锁。

## 异常与证据

1213 和 1205 只在事务体确认回滚后作有界重试，建单最多三次。应用超时可能早于 COMMIT 回执，`finishReservationTx` 和 `endOrderTx` 继续处理连接归还。回执不明确时用原键及摘要或订单终态回查，缺少可信结果时返回未知，客户端重试须保留原意图。201 表示新建，200 可表示已建意图重放，409 表示业务冲突，503 可表示准入或未知结果，需查错误码。

**验证入口**　[建单服务](../../internal/service/order_reservation.go) · [状态迁移](../../internal/service/order_lifecycle.go) · [真实 MySQL 并发用例](../../tests/integration/order_reservation_test.go) · [死锁、支付截止与跳锁用例](../../tests/integration/order_lifecycle_worker_test.go) · [2.8 实测](../milestones/02.8-order-lock-granularity.md)
