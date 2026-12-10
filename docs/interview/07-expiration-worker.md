# 到期释放 Worker

## 启动与扫描间隔

启用开发预订功能并已建立数据库连接时，服务创建到期 Worker。服务启动阶段在 goroutine 中调用 `Run`，首次进入循环立即执行 `ScanOnce`。一轮返回后才创建 2 秒定时器，收到定时信号后继续下一轮。等待时若收到取消信号，停止定时器并退出。 [创建 Worker](../../cmd/server/main.go#L85) · [启动 goroutine](../../cmd/server/main.go#L121) · [扫描循环](../../internal/worker/order_expiration.go#L29)

一次 `ScanOnce` 串行处理一页候选。单个 Worker 的两轮扫描不会重叠，轮次起点的间隔包含前一轮耗时和轮间等待。2 秒只约束轮间等待，到期释放时延还取决于候选何时被扫到及后续处理时间。 [单轮处理](../../internal/worker/order_expiration.go#L44)

### 面试复述

> 服务启动后先扫一轮，上一轮返回后才等 2 秒再扫。单实例的扫描轮次串行，释放时延还受扫描和处理进度影响。

闭卷复测答对。第一轮在 `t=0` 开始、`t=3s` 返回，下一轮最早在 `t=5s` 开始。在 `t=1s` 到期且未被第一轮选中的订单，无法在到期后 2 秒内由该 Worker 释放。已验证轮次时序，后续串联时再检查启动条件及到期延迟的解释。

## 候选条件与扫描截止时间

Worker 从 MySQL 读取 UTC 时间作为本趟扫描的 `cutoff`。一趟扫描可能跨多个 `ScanOnce`，后续页复用这个时间上界。首页查询的形状如下，当前每页最多 50 条。 [截止时间与批量上限](../../internal/worker/order_expiration.go#L12) · [采样与查询入口](../../internal/worker/order_expiration.go#L44) · [候选 SQL](../../internal/repository/order_lifecycle.go#L122)

```sql
SELECT id, expires_at
FROM orders
WHERE status = 'PENDING_PAYMENT' AND expires_at <= ?
ORDER BY expires_at, id
LIMIT ?
```

`status` 筛出待支付订单，`expires_at <= cutoff` 包含恰好在截止时间到期的订单。固定上界让同一趟的时间范围保持稳定，新到期的订单在后续重新取样时纳入筛选。候选 SQL 是普通读，实际释放由 Service 逐笔开启事务，拿锁后重查状态与到期资格。 [候选读取及逐笔处理](../../internal/worker/order_expiration.go#L48) · [持锁复核](../../internal/service/order_lifecycle.go#L118)

### 面试复述

> Worker 用数据库时间圈定本趟候选，只查截止时已到期且仍待支付的订单。跨页复用同一个截止时间，真正释放时再逐单加锁校验。

闭卷验证通过。即使第二页在 19:30:04 才查，仍使用本趟的 19:30:00 截止时间。恰好在 19:30:00 到期的甲满足条件，19:30:01 到期的乙留待后续取样。

## 按到期时间和订单 ID 翻页

候选按 `expires_at, id` 升序排列。同一到期时间可能对应多笔订单，订单 ID 给这些并列记录确定次序。Worker 记录最后一笔实际尝试处理的候选，下一页只取排序位置严格在该候选之后的记录，同时保留原有的状态和截止时间条件。 [游标更新](../../internal/worker/order_expiration.go#L55) · [查询条件](../../internal/repository/order_lifecycle.go#L129)

```sql
AND (expires_at > ? OR (expires_at = ? AND id > ?))
ORDER BY expires_at, id
LIMIT ?
```

两个时间参数都是游标的 `expires_at`，ID 参数是游标的 `id`。只用 `expires_at > ?` 会漏掉到期时间相同但排在后面的订单。复合索引 `idx_orders_status_expires(status, expires_at, id)` 的列顺序对应状态等值过滤、到期时间范围及同时间内的 ID 排序。 [索引声明](../../internal/model/order.go#L5) · [已有执行计划](../milestones/02.5-acceptance.md#L98)

### 面试复述

> Worker 用最后尝试处理的 `(expires_at, id)` 作为游标。下一页取时间更晚的记录，或者时间相同且 ID 更大的记录。这样同一时刻到期的订单跨页时仍可继续扫描。

闭卷验证通过。游标为 `(19:30:00, 850)`、本趟截止为 `19:30:02` 时，`(19:30:00, 851)` 和 `(19:30:01, 849)` 均满足条件，并按此顺序返回。同一时间比较 ID，跨时间优先比较到期时间。

## 阶段串联与复测

已独立讲对立即首扫、首轮结束后等 2 秒、候选排序以及逐单加锁、释放行数校验、状态更新和历史明细保留。串联时把第二轮误当成新一趟，导致对候选范围和最终状态判断错误。

首页查满 50 笔时，第二轮继续同一趟。即使第二轮在 19:30:05 开始，上界仍是首轮采样的 19:30:00，同一趟的翻页起点由最后尝试的 `(expires_at, id)` 决定。游标 `(19:30:00, 850)` 之后，`(19:30:00, 851)` 可进入候选，成功释放后订单变为 `EXPIRED`，保留明细并删除占用。`(19:30:01, 852)` 超过本趟上界，到第二轮结束仍为 `PENDING_PAYMENT`，明细和占用保留。 [跨页状态](../../internal/worker/order_expiration.go#L44) · [候选谓词](../../internal/repository/order_lifecycle.go#L129)

变式复测中，答对了下一页仍用 `20:00:00` 作为截止时间，也判断 `(19:59:55, 899)` 符合条件，口述的合取条件已纠正。再次复测时，正确选出同一时刻且 ID 为 901 的记录。补充理由是到期时间较早的记录排在游标之前，ID 再大也不改变次序。

## 单轮预算与未尝试候选

每次 `ScanOnce` 创建一个 5 秒的上下文。读取扫描时间、查候选和逐单调用 `Expire` 都共用这一轮的上下文。每次进入下一笔之前检查上下文，预算已耗尽就结束循环。下一轮重新取得自己的 5 秒预算。 [预算常量](../../internal/worker/order_expiration.go#L12) · [上下文和候选循环](../../internal/worker/order_expiration.go#L44)

每次调用 `Expire` 返回后，Worker 把游标推进到这一笔。若一页中还有候选没尝试，游标会停在此前实际尝试的最后一笔，且保留本趟 `cutoff`。下一轮执行候选查询时，仍符合条件的未尝试订单可以重新查到。 [游标更新时间](../../internal/worker/order_expiration.go#L60) · [重置条件](../../internal/worker/order_expiration.go#L82)

### 面试复述

> 5 秒是一轮共享的预算，每笔开始前检查剩余时间。游标随实际处理尝试推进，所以下一轮可以接着查本轮来不及尝试的订单。

闭卷复测答对下一轮仍保留 `cutoff`，并能继续查到丙。精确表述是游标停在已尝试的乙，SQL 从乙之后查，丙是下一笔候选。即使本页不足 50 笔，也要等整页都尝试过才重置扫描状态。

## 尝试失败与下一趟重扫

如果已经调用 `Expire`，但它返回错误，Worker 仍把游标推进到该订单，计入失败并记录日志。有剩余预算时继续处理后续候选。这样同一笔异常订单不会挡住本趟排在它后面的订单。 [失败分支](../../internal/worker/order_expiration.go#L60)

一页少于 50 笔且全部已尝试时，Worker 清空游标和 `cutoff`。失败也计入已尝试。下一轮从 MySQL 取新的截止时间，从头筛选。先前失败的订单如果仍待支付且已到期，就能在新一趟再次进入候选。已有集成用例分别断言同趟继续处理未尝试订单、下一趟重新捞取失败订单。本次核对了断言，未运行测试。 [重置条件](../../internal/worker/order_expiration.go#L82) · [集成用例](../../tests/integration/order_lifecycle_worker_test.go#L153)

### 面试复述

> 游标按处理尝试推进。单笔失败后同一趟继续往后扫，这笔订单如果仍满足候选条件，会在新一趟重新参与扫描。

闭卷复测中，答对了回滚后的乙仍待支付且已到期，可以再被查到，但把下一轮误判为沿用旧截止时间。三笔候选均已尝试，计数是成功 2 笔、失败 1 笔、跳过 0 笔，满足短页且全部尝试的重置条件。下一轮取新的 `cutoff` 并清除原游标的限制，才会重新扫到排在丙之前的乙。

满页变式中，答对了第二轮沿用旧 `cutoff`。首页 50 笔全部尝试完，其中第 10 笔失败，游标停在第 50 笔。第 10 笔虽仍待支付且已到期，却排在游标之前，所以同一趟的下一页查不到。补测答对空页后的结果。第二轮若查到空页，页大小和已尝试数都是零，符合重置条件。此时清空截止时间和游标，第三轮重新取时间并从头查，能重新选中第 10 笔。 [候选谓词](../../internal/repository/order_lifecycle.go#L129) · [重置条件](../../internal/worker/order_expiration.go#L82)

## 多个 Worker 扫到同一订单

每个 Worker 独立通过普通读查候选，因此两个实例可以同时选中同一个待支付订单。真正释放由 `Expire` 逐单开启事务，按订单 ID 执行 `SELECT … FOR UPDATE`，取得锁后才判断状态。 [候选查询](../../internal/repository/order_lifecycle.go#L129) · [逐单事务](../../internal/service/order_lifecycle.go#L56) · [订单行锁](../../internal/repository/order_lifecycle.go#L69)

先持锁的事务完成释放并提交后，后到的事务拿锁读到 `EXPIRED`，在读取明细和锁库存之前返回 `changed=false, err=nil`。Worker 将它计为跳过，原关闭时间与占用释放结果保持不变。已有集成用例观察到第二个 Worker 等待订单行锁，并断言重复执行保持初次关闭时间。此次仅核对源码和断言。 [状态复核](../../internal/service/order_lifecycle.go#L118) · [竞争用例](../../tests/integration/order_lifecycle_worker_test.go#L130)

### 面试复述

> 两个 Worker 可以扫到同一候选。订单行锁让同一订单的状态迁移串行，后拿锁的一方按当时读到的状态决定是否释放。

闭卷变式中，先拿锁的 Worker 在删除占用后遇到不可重试的状态更新错误，正常回滚了整笔事务。答对后拿锁的一方会读到 `PENDING_PAYMENT`，并在成功处理后删除占用。终态需纠正为 `EXPIRED`，因为 Worker 调用的是 `Expire`，主动取消走的是 `Cancel`。后拿锁的一方按正常到期迁移重新校验、写入并提交。 [到期入口](../../internal/service/order_lifecycle.go#L56) · [条件校验与写入](../../internal/service/order_lifecycle.go#L150)

## 异常续扫与重复执行串联

Worker A 释放 801 成功，尝试 802 后因预算耗尽返回错误，事务已回滚，803 尚未尝试。串联时需要纠正游标位置和提交后的状态。A 已实际调用 802 的 `Expire`，因此游标停在 802，下一轮沿用原 `cutoff`，只查排序位置在 802 之后且仍符合状态和时间条件的订单。 [游标推进与重置](../../internal/worker/order_expiration.go#L55) · [候选 SQL](../../internal/repository/order_lifecycle.go#L129)

Worker B 刚取得 802 的订单锁时，802 和 803 均为 `PENDING_PAYMENT`，占用仍在。B 成功提交 802 后，802 变为 `EXPIRED`，原占用已删除。A 下一轮查询开始前，803 仍待支付且占用保留，因此仍能进入 A 的候选。

变式中，A 在调用 802 的 `Expire` 前耗尽预算。答对下一轮只查到 803，802 已被 B 释放。准确的游标是 801，下一轮查询覆盖 801 之后的位置，802 因已成终态被状态条件过滤。

## 重启后从数据库恢复

`cutoff` 和 `after` 是 `OrderExpiration` 对象中的内存字段。进程重启时创建新的 Worker，这两项回到零值。首次扫描从 MySQL 读取新的截止时间，从头查询仍待支付且已到期的订单。已经提交的终态和占用结果留在数据库中，终态订单会被状态条件筛掉。 [Worker 字段和构造](../../internal/worker/order_expiration.go#L18) · [候选 SQL](../../internal/repository/order_lifecycle.go#L129)

已有进程级集成用例让旧 Worker 在释放一笔订单时收到 SIGTERM，检查未完成的订单仍待支付且保留占用，再启动新进程，检查两笔到期订单均更新为 `EXPIRED` 并删除占用。本次核对了源码和断言，未运行集成测试。 [进程重启用例](../../tests/integration/order_lifecycle_worker_test.go#L247)

### 面试复述

> 游标只负责进程运行期间的翻页。重启后 Worker 用数据库中的订单状态和新的截止时间重建候选，已经提交的释放保留，仍待支付且已到期的订单继续处理。

闭卷复测通过。重启后首次扫描选中回滚后仍待支付的 802，以及停机期间到期的 803。答对旧游标随进程退出丢失。补充结论是新扫描重新取 MySQL 时间，已成功释放的 801 因状态为 `EXPIRED` 不进入候选。

## 专题完整性复核

- 执行链路与 SQL 已覆盖进程启动、首扫及轮间等待、候选普通读、固定 `cutoff`、复合索引和游标，以及逐单调用 `Expire`。索引访问依据已有夹具的执行计划。 [执行计划](../milestones/02.5-acceptance.md#L90)
- 事务与并发已覆盖订单行锁、库存锁及锁后复核，释放只删除原订单占用，保存历史明细，删除与关闭同事务提交。多个 Worker 选中同一候选时，后拿锁的一方按当时状态处理。 [到期事务](../../internal/service/order_lifecycle.go#L118) · [并发断言](../../tests/integration/order_lifecycle_worker_test.go#L130)
- 异常与恢复已覆盖共享预算、候选查询失败保留扫描位置、单笔失败继续推进、短页重置、进程退出及重启。扫描失败会记录日志，除非外层上下文已取消，否则循环在轮间等待后再扫描。 [扫描循环](../../internal/worker/order_expiration.go#L29) · [候选循环和日志](../../internal/worker/order_expiration.go#L55)
- 设计取舍和面试复述已覆盖扫描范围固定、内存游标、失败项后续重扫和数据库终态兜底，并已用并发与重启场景复测。专题记为基本掌握。本轮核对的是仓库源码、已有测试断言及验收记录，未重新运行集成测试。

## 面试问答：候选扫描为什么不批量锁单

**标准回答：**

> 候选扫描只是找出可能到期的订单，所以用普通查询取一页 ID。Worker 每次只处理一笔，在该订单事务里加订单锁并重新检查状态和截止时间。这样不需要长时间占住整页订单的锁，也让支付或主动取消可以和逐笔释放按订单竞争，最终由锁后的状态决定谁完成迁移。

**补充说明：** 单个 Worker 会串行处理一页；多个 Worker 也可能扫到同一候选，订单行锁和锁后状态复核负责正确处理重复候选。 [候选循环](../../internal/worker/order_expiration.go#L44) · [逐单事务和锁后校验](../../internal/service/order_lifecycle.go#L118)

## 面试问答：SIGTERM 时 Worker 的事务收尾

**问题：** 服务收到 SIGTERM 时，Worker 正在释放订单，会怎样退出并保持事务完整？

**标准回答：**

> 服务会先取消 Worker 的上下文，让它停止继续扫描。当前释放如果还没提交，会因取消而走整笔回滚；如果提交操作已经开始，服务会等驱动的事务结束操作返回。Worker 退出后服务还会等待在途事务收尾，再关闭连接池，因此不会强行中断一半的释放。

**补充说明：** 生命周期迁移对 `Expire` 使用同步的事务结束操作；服务退出先停止 Worker，再完成 HTTP Shutdown，等待 Worker 退出并调用 `WaitForTransactions`。 [Worker 与 Shutdown 顺序](../../cmd/server/main.go#L121) · [Expire 事务结束策略](../../internal/service/order_lifecycle.go#L56) · [事务回滚与提交](../../internal/service/order_lifecycle.go#L80)

**追问：** 为什么按“停止 Worker、HTTP Shutdown、等待 Worker 与事务”的顺序退出？

> Worker 停止后不再领取新的到期候选；未处理订单仍保存在 MySQL，重启后可以重新扫描。HTTP Shutdown 停止接受新连接，并给在途请求机会完成。随后等待 Worker 和已经启动的事务结束，最后才关闭进程资源。HTTP 有 10 秒宽限期，超时后会取消仍未结束的请求。

**边界追问：** 10 秒宽限期到期时，服务会立刻退出吗？

> 不会。10 秒后只是取消仍在处理的 HTTP 请求上下文。尚未发出提交的事务会按取消路径回滚；已经开始的提交或回滚会继续收尾。服务还要等 HTTP Shutdown、Worker 退出和事务结束操作完成后才返回退出流程。

**追问：** HTTP 请求先返回、但事务结束操作仍在后台收尾时，连接何时归还？

> 事务绑定的 `*sql.Conn` 会在 `Commit()` 或 `Rollback()` 返回后才执行 `Close()` 归还连接池。服务等待已启动的事务结束操作完成后，才关闭连接池，因此不会在驱动仍使用连接时提前关闭池。 [连接归还](../../internal/service/order_reservation.go#L384) · [退出等待](../../cmd/server/main.go#L146)

## 面试问答：游标未推进时进程重启

**问题：** Worker 处理订单时进程崩溃，重启后怎样决定是否再次处理？

**标准回答：**

> 游标只保存在内存，重启后 Worker 会按 MySQL 中的订单状态重新扫描。释放已提交的订单是 `EXPIRED`，不会再次入选；事务回滚的订单仍是待支付且保留占用，到期后会重新进入候选。

**补充说明：** 释放占用和更新订单状态共用一笔事务；Worker 重启恢复依赖 MySQL 中已提交的状态，而不是持久化扫描游标。 [新一趟候选查询](../../internal/repository/order_lifecycle.go#L122) · [逐单释放事务](../../internal/service/order_lifecycle.go#L118) · [重启集成用例](../../tests/integration/order_lifecycle_worker_test.go#L247)
