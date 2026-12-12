# 05 Kafka 与 Transactional Outbox

## 数据库与消息之间的交接

支付、取消或到期时，`applyOrderTransition` 调用 `AppendTerminalEvent`。订单、释放库存及 `order_outbox` 事件同事务提交。事件包括原事件 ID、版本、订单、买家、场次、状态和库时。一单一个事件由唯一键约束。这样即使数据库提交后进程退出，Outbox 仍保留待交付事实。交易成功依赖本地事务，Kafka 续发发生在后台。

```mermaid
sequenceDiagram
  participant T as 订单事务
  participant M as MySQL
  participant P as 投递器
  participant K as Kafka
  participant C as 消费者
  T->>M: 更新终态并写 Outbox 后提交
  P->>M: 短事务 SKIP LOCKED 领取并提交令牌
  P->>K: 按 order_id 发布并等 Broker 确认
  P->>M: 校验租约令牌并标 SENT
  C->>K: Poll 批次
  C->>M: 逐条校验并提交幂等通知
  C->>K: 提交各分区已处理前缀的下一位点
```

## 投递和恢复

`Runtime.dispatch` 探测 Broker。不可达时延迟重试，避免每条事件消耗尝试次数。正常时 `Claim` 在短事务中一次至多领取 4 条可用记录，使用 `FOR UPDATE SKIP LOCKED`，写状态 LEASED、独立令牌、尝试次数及库时确定的 20 秒租约。已过期租约和待发记录可被再次领取。提交后离开事务发送，Broker 确认后用 `Finish` 按事件 ID、现有状态、令牌及未过期条件写 SENT。失败退避回到 PENDING，耗尽最多 8 次进入 FAILED。旧实例迟到回写会被拒绝。CLI `cmd/outbox` 提供查询、重置、清理及回放等管理入口。

`Settings.Events` 和 `Settings.Dead` 生成事件和死信 Topic，当前各三个分区、一副本。生产者用 `order_id` 作事件 Key，显式 `acks=all`、franz-go 幂等生产及有界发送时间。单 Broker 的 ack 只代表该部署的确认。一条已确认消息若未写 SENT，租约到期后会以原事件 ID 再发。事务外发送避免持连接等待 Broker。

## 消费与批量提交

`Runtime.consume` 用 Consumer Group，关闭自动提交，开启 `BlockRebalanceOnPoll`。`poll` 默认至多取 16 条，按分区内顺序逐条调用 `handle`。`Notifications.Store` 校验已有记录与事件内容，或核对持久化 Outbox 后插入通知。通知对事件和订单均唯一，并发唯一键冲突在 RC 下重查相同事件。

下面是最终代码行为的简化伪代码。

```text
pollBatch()
for record in batch:
    if draining or handle(record) failed: break
    done.append(record)
if done is nonempty:
    CommitRecords(done...)   // 每个分区取已处理记录的下一位点
AllowRebalance()
if any error: close session and resume using committed offsets
```

若同分区 12 入库、13 失败、14 未处理，只能提交下一位点 13。其他分区可提交已经完成的前缀。提交出错或进程在提交前退出，消息可能重读。无效消息或与业务事件不匹配的消息写死信，只有死信发布确认才算处理完成。暂时性数据库错误退避后仍失败会重建会话。可按死信分区、Offset 回放有效原事件并保留事件 ID，坏内容需先解决。通知已入库而位点未确认时，重读由唯一键吸收。

3.7 从逐条位点提交演进至批量前缀提交，MySQL 通知写入仍逐条串行。批量提交减少 Broker 往返，增大失败时可能重读的前缀。系统提供至少一次投递和业务效果去重，MySQL 通知事务与 Kafka 位点有独立提交点，故障演练分别验证两个中断窗口。900 条固定积压的双实例排空中位数 6.09 → 1.26 秒，优化包含第二个通知槽。 [消息实验](../milestones/03.7-capacity-and-recovery.md)

**源码与证据**　[Outbox](../../internal/repository/outbox.go) · [DDL](../../internal/repository/notification_schema.sql) · [消费](../../internal/messaging/consumer.go) · [通知事务](../../internal/repository/notification.go) · [真实 Kafka 回归](../../tests/integration/notifications_test.go) · [故障窗口用例](../../tests/integration/multi_instance_messaging_test.go)
