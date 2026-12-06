# 事务可靠性

## 死锁与锁等待超时的回滚范围

| 错误 | 触发条件 | InnoDB 行为 |
| --- | --- | --- |
| `1213` | 检测到事务间循环等待 | 回滚被选中的整个事务 |
| `1205` | 一条语句等待锁超过配置时限，可没有循环等待 | 默认回滚超时的语句，旧事务仍存在 |

在建单中，若事务已插入临时订单、锁住 701，随后等待 702 时收到默认行为下的 `1205`，超时语句结束，已插入的订单仍是未提交数据，701 的排他锁仍由旧事务持有。SeatFlow 调用整笔 `Rollback()`，撤销订单行并释放事务锁，再归还连接。确认旧事务结束后才有资格发起下一次尝试。遇到 `1213` 时，InnoDB 已撤销被选中的事务，SeatFlow 也会走事务结束路径。 [MySQL 错误处理](https://dev.mysql.com/doc/refman/8.4/en/innodb-error-handling.html) · [建单回滚](../../internal/service/order_reservation.go#L140) · [归还连接](../../internal/service/order_reservation.go#L399)

已有集成测试分别断言实际出现 `1213` 后新事务建单成功，以及三次 `1205` 后三张建单表没有残留。只读核对断言，本轮未运行测试。 [死锁与超时用例](../../tests/integration/order_reservation_test.go#L440)

## 重试次数、随机退避与请求预算

建单 Handler 进入时建立最多 5 秒的请求预算，随后解析请求。Service 派生的子上下文沿用更早的父截止时间。预查、连接获取、SQL、事务结束的等待及退避都使用这段预算。最多三次尝试包含第一次。收到 1213 或 1205 且确认前一事务结束后，Service 在事务外等待随机的 30–100 毫秒，降低并发请求同时重试的概率。 [Handler 截止时间](../../internal/handler/order_reservation.go#L24) · [Service 预算](../../internal/service/order_reservation.go#L78) · [循环上限](../../internal/service/order_reservation.go#L100)

如果第二次失败并回滚时只剩 40 毫秒，而本次退避抽到 80 毫秒，请求上下文先到期。`waitReservationRetry` 返回 false，第三笔事务不会启动，Handler 返回 `503 RESERVATION_RETRY`。这个数值场景是源码推演。已有单测检查取消后不开始下一次事务，集成用例检查有足够预算时三次尝试仍为上限。本轮未运行测试。 [退避函数](../../internal/service/order_reservation.go#L366) · [取消单测](../../internal/service/order_reservation_test.go#L41) · [上限用例](../../tests/integration/order_reservation_test.go#L457)

## 提交结果未知与主库核对

事务体已成功但提交回执不明确时，Service 在剩余预算内用事务外的查询按 `buyer_id + request_key` 读主库。读到订单后核对摘要和明细，匹配则返回原单与 `200`。若查询未命中、查询失败或请求已耗尽预算，返回 `503 ORDER_RESULT_UNKNOWN`，本次请求不重新执行写事务。 [提交分支](../../internal/service/order_reservation.go#L113) · [核对查询](../../internal/repository/order_reservation.go#L28) · [HTTP 错误映射](../../internal/handler/order_reservation.go#L63)

一次未命中只说明在该次查询的读视图内没有看到已提交订单。原事务可能已回滚，也可能尚未提交，随后才提交成功。即使查询主库，这两个时序也能产生相同的未命中结果。已有用例在驱动边界模拟回执丢失，断言已提交可回查、未提交时返回结果未知，以及服务端不自动重跑写事务。本轮核对测试代码，未执行测试。 [建单设计](../milestones/02.4-seat-reservation.md#幂等异常与有限重试) · [回执用例](../../tests/integration/order_commit_test.go#L19)

客户端同键同内容重试时，若预查仍未命中，写事务会尝试插入临时订单。原事务仍持有同一个键时，插入在 `(buyer_id, request_key)` 的联合唯一索引上等待。原事务提交后，重试的插入遇到唯一键冲突。SeatFlow 回滚重试事务，重新读取原订单，摘要匹配时返回 `200`。这是基于并发唯一键与回查实现的推演。 [联合唯一键](../../internal/model/order.go#L5) · [回滚与回查](../../internal/service/order_reservation.go#L140)

## 串联：两个 503 有不同的事实基础

| 场景 | HTTP 结果 | 能确认的事实 |
| --- | --- | --- |
| 事务体收到 1205，未发出提交，已确认整笔回滚，预算耗尽 | `503 RESERVATION_RETRY` | 本次尝试没有提交订单，服务因预算用尽停止重试 |
| 已发出提交，未收到明确回执，主库核对未命中 | `503 ORDER_RESULT_UNKNOWN` | 仅知道本次查询没有读到订单，原事务最终是否提交仍无法确定 |

第一种情况陈述已确认的回滚结果。第二种情况需要继续保留原键和原参数，后续通过已提交订单或唯一键竞争确认。 [Service 分支](../../internal/service/order_reservation.go#L113) · [Handler 业务错误码](../../internal/handler/order_reservation.go#L63)

## 请求结束与连接归还是两个时点

建单从池里借出一条 `*sql.Conn`，事务在这条连接上执行。Service 用 goroutine 执行事务结束操作，请求在结果通道与 `ctx.Done()` 之间等待。请求因截止时间而先退出时，已经进入驱动的提交或回滚仍由该 goroutine 收尾。在 `endOrderTx` 中，`Commit()` 或 `Rollback()` 返回后才执行延迟调用的 `release()`，由 `conn.Close()` 结束借用。连接是否还能复用由连接池和驱动判定。 [借用连接](../../internal/repository/order_reservation.go#L46) · [等待与释放](../../internal/service/order_reservation.go#L384)

开启订单演示时，启动代码为驱动的套接字读、写超时分别设置最多 5 秒。进程停机在 HTTP 与 Worker 收尾后，还会等待后台事务结束操作，再从启动函数返回并关闭连接池。现有测试断言数据库已提交但驱动仍等待回执时，HTTP 可先返回结果未知，同键请求随后能查见原单。本轮未执行测试。 [超时配置](../../cmd/server/main.go#L46) · [驱动配置](../../internal/repository/mysql.go#L19) · [停机等待](../../cmd/server/main.go#L143) · [回执预算用例](../../tests/integration/order_commit_test.go#L61)

## 提交前后的故障分流

事务体遇到 1213 或 1205，只有确认旧事务已结束且还有预算，才允许请求内自动重试。如果 1205 后调用回滚却失去回执，本次未发出提交，应用仍不能确认旧事务何时结束。即使还剩两秒，也直接返回 `503 RESERVATION_RETRY`。 [回滚回执分支](../../internal/service/order_reservation.go#L140)

提交前的取消会先走回滚。事务体的一般业务冲突按业务类型返回，普通 SQL 错误回滚后返回 500，识别为数据库不可用的错误返回 `RESERVATION_RETRY`。一旦提交已经发出且结果不能确认，则进入同键核对分支；无法确认时返回 `ORDER_RESULT_UNKNOWN`。这时即使还有尝试次数，也不会重跑建单。 [提交前取消与提交回查](../../internal/service/order_reservation.go#L113) · [错误映射](../../internal/handler/order_reservation.go#L53)

## 综合场景与专题复核

MySQL 已成功提交两座订单，驱动却仍在等回执。原请求预算耗尽后返回 `503 ORDER_RESULT_UNKNOWN`。由于 `Commit()` 还未返回，原连接仍处于借出状态；结束操作返回后执行 `release()`，成功、失败都走该步骤。新请求有其他可用连接及足够预算，用原买家和键查到已提交的订单，核对摘要并读取明细，返回 `200` 和原订单。一条订单、两条明细和两条占用仍归原单。该两座示例是源码推演；真实 MySQL 集成用例用单座断言相同的回执分支和唯一归属。 [释放操作](../../internal/service/order_reservation.go#L384) · [回执预算用例](../../tests/integration/order_commit_test.go#L61)

已核对启动和请求超时、建单事务的 SQL 与锁对象、回滚和提交分流、真实 1213/1205 用例、回执异常注入，以及连接释放与停机顺序。完整事务表和 SQL 见 [建单读写与锁定清单](03-seat-reservation.md#单次建单读写与锁定清单)。当前实现的核对依赖同一 MySQL 写入端上已提交的幂等订单，单次查询未命中仍留有不确定性。现有回执用例覆盖驱动边界注入，本轮未运行测试。

### 面试复述

> 1213 会回滚被选中的事务，1205 默认只回滚等锁的语句。SeatFlow 先确认整笔事务结束，再在共同预算内退避并重试。如果提交已经发出但回执未知，本次请求只核对原键。核对不到就返回结果未知，让客户端保留原请求重试。驱动收尾结束后才释放那次借用的连接。
