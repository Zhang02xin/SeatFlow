# 06 多实例部署与任务协调

## 入口和资源预算

Compose 以 `seatflow-a`、`seatflow-b` 部署同一 Go 镜像，默认应用 CPU 各 1 核、内存各 256 MiB。Nginx 在私有入口网络按 DNS 解析上游并轮询，宿主只发布回环入口。两个实例共享 MySQL、Redis 和 Kafka，实例之间通过数据库、缓存和 Broker 协作，进程内锁和配额仅在本实例生效。Prometheus 用专用网络和凭据抓取，诊断接口仅实例内回环访问。

Nginx 覆盖客户端同名代理头，Go 中 `protectIngress` 比较凭据，并对未授权直连返回 403。购票人身份仍是本地演示头，查询订单与通知时核对对应买家。读连接错误、超时、502、504 可切换另一个实例，同一请求最多 2 次上游。通用 API 503 保持原样，`/readyz` 可因 503 改走另一节点。写请求的命名 Location 保留方法及请求体，关闭上游重试。客户端未知回执时按原键重发建单。

总预算默认 100、预留 20、实例数 2，数据库每池上限 40，启动核对 MySQL max_connections。调整实例数时同时调整每实例预算及 Redis 降级分母。Redis 模式共享正常配额，故障后按计划实例数分摊，Cache Singleflight 与计算槽均为本地作用域。

## 三种协调机制

| 工作 | 竞争与恢复 |
| --- | --- |
| 到期 Worker | 以库时固定一个扫描上界，按截止及 ID 分页，每页最多 50，常态约 2 秒一轮。逐单在 RC 事务中按主键跳锁，核对状态、截止和归属。事务内释放与写终态。游标回绕再检查跳过或失败的记录。 |
| Outbox | 领取跨网络发送的权利持久化为租约和令牌。另一实例在期限后接管，旧写回受令牌及库时约束。 |
| Kafka | Broker 按 Consumer Group 分配分区。实例退出后重新分配，消费者从提交位置继续，重复通知由数据库唯一键吸收。 |

回收在同一个短事务内完成，所以数据库行锁随会话释放即允许另一实例推进。Outbox 领取和外网发送跨多个步骤，需要数据库记录临时所有权。两者都可凭持久状态在进程终止后继续。

## 停机、切换和边界

`servingState.track` 在登记请求前检查 draining，`ready` 用至多 250 ms 的 MySQL Ping 检查就绪。SIGTERM 先阻止新请求与后台领新工作，8 秒宽限后取消操作，总收尾 19 秒，Compose 停机窗口 22 秒。强杀时 MySQL 回滚未完成事务，剩余节点继续收单。已经提交的事务要依靠原键或终态回查。Outbox 等租约，Kafka 等分配与位点恢复。

3.8 的实测强杀后约 5.72 秒释放 60 笔到期订单，通知审计完成约 11.20 秒。节点切换能力属于应用层，MySQL、单节点 Kafka、Redis 和 Nginx 的单点依然决定系统可用性。等连接与等 CPU 的 3.7 对照中，双实例的主要收益出现在任务恢复和异步追赶。 [3.8 验收](../milestones/03.8-final-release.md)

**源码与证据**　[Compose](../../deployments/compose.yaml) · [网关](../../deployments/nginx/default.conf.template) · [到期 Worker](../../internal/worker/order_expiration.go) · [恢复计时](../../tests/integration/recovery_test.go)
