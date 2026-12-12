# 04 限流与过载保护

令牌桶约束请求到达速率，Gate 约束某类在途数据库操作，`sql.DB` 池约束物理连接。即使每秒请求符合限额，长事务仍能塞满 Gate。即使连接池有空位，某类业务也可能因自己的额度满而被拒。

## 限流链路

`checkTraffic` 调用 `Limiter.Check`。公开读共用全局桶，支付取消共用动作桶，各路由有独立桶，建单、座位图、推荐再按场次限额。以建单的 `SEATFLOW_RATE_CREATE_SHOW=900:120` 为例，表示每秒补充 900、最多 120。Redis key 以 `sf:v1:limit:<namespace>:` 组织，多个实例采用相同命名空间与配置。

- **本地**　按业务组加 mutex，map 保存令牌、计算基准时间和补满时刻。先计算所有涉及的桶，再一起写入。每组容量上限 4096，有压力时只回收已经补满的桶。
- **共享**　先过实例内双倍额度的粗筛，再在 20 ms 预算内执行 `bucket.lua`。Lua 用 Redis TIME 的毫秒数按每令牌 1000 单位补充，用 `max(now, previous)` 保护时间回退。逐桶读与计算，任一不足返回最大等待时间，全部通过才扣减和设过期。TTL 至少 1 秒且不短于从空补满的时间。拒绝不创建新桶或延长 TTL。
- **降级**　Redis 错误启用约 1 秒冷却，之后允许单个探测者尝试恢复。期间按计划实例数缩小本地速率和突发。各实例本地状态不同，成功与超时的分界也会造成短窗口误差。共享配额适用于单 Redis 实例。

## 连接和事务收尾

`PartitionNotifications` 将应用连接上限分为读、建单、动作、到期、通知。默认部署每实例 40 个连接，槽分为 19 / 12 / 6 / 1 / 2。极小连接池会共享槽。读包含目录回源、订单读和通知列表，Gate 由 buffered channel 和拒绝计数表示。Gate 满时无排队。

事务取到名额后 `OrderReservation.Begin` 以至多 100 ms 的取连接预算借用 `sql.Conn`，随后在请求 Context 下开启 RC 事务。若 Commit 或 Rollback 在请求预算结束时仍未确认，服务可先返回，后台收尾直到 `conn.Close` 后归还额度。这也覆盖 `database/sql` 自动回滚发生的连接关闭等待。没有为每组单建物理池。

| 信号 | 含义 |
| --- | --- |
| 429 `RATE_LIMITED` | 令牌不足，未进入业务，`Retry-After` 为至少 1 秒的向上取整值 |
| 503 `DATABASE_OVERLOADED` | Gate 满或连接借用预算耗尽 |
| 503 `ORDER_RESULT_UNKNOWN` | 事务完成情况不确定，重试须保留原意图 |
| 409 | 库存、状态、报价、售卖或幂等语义冲突，具体按错误码 |

双实例时 `floor((总预算 - 预留) / 计划实例数)` 得到单池上限。分组额度不能跨实例借用。3.7 在相同总 CPU 与连接预算下，单实例动作桶为 6 个连接额度，双实例变为各 3 个，取消拒绝中位数 109 → 233，即使 MySQL 总连接仍低于预算。真实固定目标速率的测试证实启用令牌桶能保住更多支付与取消吞吐。 [3.7 对照](../milestones/03.7-capacity-and-recovery.md)

**源码与证据**　[令牌桶](../../internal/traffic/limiter.go) · [Lua](../../internal/traffic/bucket.lua) · [准入](../../internal/admission/admission.go) · [真实 Redis 与小池测试](../../tests/integration/traffic_test.go)
