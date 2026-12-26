# 03 Redis 缓存与热点查询

每次公开座位图要读取布局、库存、占用及订单状态，重复热点查询会放大读成本。SeatFlow 在近似实时的公开读上复用短时快照，订单查询和实际写入访问 MySQL。

| 对象 | Key 与期限 | 限制 |
| --- | --- | --- |
| 演出首屏 | `sf:v1:catalog:events:first:<limit>`，30 秒基础 TTL | 仅无游标且 limit 为 3 或 20 |
| 演出场次 | `sf:v2:catalog:event:<id>:showtimes`，至多 30 秒 | 可见场次与售卖状态，临近开售或停售时缩短有效期 |
| 公开座位图 | `sf:v1:seatmap:<id>`，1 秒 | 按售卖开闭时间裁剪，保留库时快照 |
| 确认不存在 | 沿用原业务 Key，TTL 2 秒 | 仅缓存确定的不存在，瞬时错误不填充 |
| 场次详情和显式刷新 | 直接读，仍经准入 | 座位图处理器识别 `Cache-Control: no-cache` |

普通 TTL 减去至多五分之一抖动。缓存信封保存 `Value` 或 `Absent` 及应用截止时间 `Deadline`，接受命中前再检查年龄。回源耗时从预算中扣除。序列化后超过 256 KiB 的对象跳过写缓存。交易完成后座位图可在窗口内短暂滞后。

## Cache Aside 的调用过程

`SeatQuery.Seats` → `cachedQuery` → `readCache`。正命中返回快照，负命中统一映射资源不存在。未命中或旁路时进入该对象的 `queryGroup[T]`。它有 mutex 和 `map[string]*queryFlight[T]`，暂存按 Key 的正在执行任务。任务包含结果、错误、截止时间和关闭式 `done` channel。

首个回源者在 map 锁内获取读准入，登记任务后启动 goroutine。不同 Key 无额度时快速失败。同 Key 等待者订阅同一个任务，无需再占一个 SQL 槽。goroutine 会再次查 Redis，缩小刚有另一轮回填时的重复 SQL，再按共享任务 Context 回源、填充缓存并广播。等待者用自己的 Context 等待，离开不取消他人的查询。共享任务独立使用服务控制的 Context 和 3 秒上限，关闭应用时 `StopQueryCache` 取消并等待。收到已过期的合并或二次命中结果时会再经准入直读。

Redis 单次预算 30 ms。错误打开约 1 秒旁路窗口，缺 Key 与错误计数分别处理。旁路期间仍可合并及限并发。无 Redis 客户端或明确直读走 `directQuery`。空对象短 TTL 缓冲重复不存在 ID，抖动缓解成批过期，合并仅进程内，任意新 Key 洪峰仍由准入及请求限流吸收。

## 推演与验证

A、B 两个等待者同查一场，A 超时退出，B 仍可收到任务结果。另一个 Key 同时进入时可能因读额度耗尽返回 503。部署两个实例时同场可各有一个回源任务。读取 20,000 座的大图即使合并也很难命中 Redis，串行请求仍会触发 SQL。3.7 的 16 路热点读三轮中位数 1,064 → 3,287 QPS，缓存组每轮回源 11–13 次，结果随 Key、大小和占用分布变化。

**源码与证据**　[缓存](../../internal/service/seat_query_cache.go) · [对象与窗口](../../internal/service/seat_query.go) · [取消、过期与 Redis 停机测试](../../tests/integration/seat_query_cache_test.go) · [实验](../milestones/03.7-capacity-and-recovery.md)
