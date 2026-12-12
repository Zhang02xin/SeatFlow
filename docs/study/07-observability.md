# 07 可观测性与故障定位

## 两类采样路径

应用通过 `observability.New` 构建自有 Registry，注册 Go、进程和业务指标。`Middleware` 使用 Gin 路由模板记录 HTTP 和交易，不将订单、买家或场次 ID 用作标签。业务快照收集器转换缓存、连接池、准入及后台计数。应用指标监听独立端口，以 Bearer 令牌控制，网关不转发。

独立 Observer 约每 10 秒以每探针 2 秒预算采样 MySQL、Redis、Kafka。MySQL 只用一个物理连接，数据库查询由后台采样触发。Nginx 请求状态和重试经共享卷上的 Unix datagram socket 汇总。Prometheus 默认每 5 秒抓取，Grafana 通过预置数据源和看板查询，不从业务 API 读统计。

| 类型 | 实例 | 解读方式 |
| --- | --- | --- |
| Counter | `seatflow_http_requests_total`、`seatflow_db_admission_total` | 看按时间变化的 rate 或 increase，实例重启会清零 |
| Gauge | `seatflow_db_pool_connections`、`seatflow_kafka_group_lag_total_records` | 读取即时用量或最近一次采样，结合采样状态 |
| Histogram | `seatflow_http_request_duration_seconds_bucket`、推荐算法耗时 | 汇总相同 bucket 后估计分位数，观察窗口和路由要一致 |

```promql
sum by (instance, code) (rate(seatflow_http_requests_total{route=~"/api/.*"}[1m]))
histogram_quantile(0.95, sum by (le) (rate(seatflow_http_request_duration_seconds_bucket{route=~"/api/.*"}[1m])))
sum by (group) (rate(seatflow_db_admission_total{event="rejected"}[1m]))
sum by (object, event) (rate(seatflow_cache_total{event=~"hit|origin|coalesced|bypass"}[1m]))
seatflow_kafka_group_lag_total_records
```

第二条把跨实例 bucket 合并后算 P95。P99 改用 0.99。混入快速拒绝会影响整体 HTTP 分位数，交易性能优先读成功交易耗时直方图 `seatflow_trade_success_duration_seconds_bucket`。缓存命中率的分母要说明是实际请求、还是按 hit / miss / bypass 汇总。缓存和限流 Redis 错误分开统计。推荐报价头出现只说明请求携带该头，无法用它推导算法转化因果。

## 完整消费 Lag 和复盘路径

`messaging.GroupLag` 获取事件 Topic 完整分区，查询各分区已提交组位点及日志末端。没有已提交位点时以日志起点计量。每分区取差值并截断至非负，Observer 保留完整结果或暴露探针失败。应用侧 `Stats.ConsumerLag` 仅覆盖近期取得消息的分区，不能合并成完整组 Lag。采集不是跨 Kafka 请求的原子快照，读数有间隔和近似误差。

排查时先看请求量、状态码与成功耗时，再看分业务准入、池等待、Redis 降级及 CPU。池连接不满但取消拒绝上升时，检查动作槽和实例分布。发现 Outbox 待发年龄增长但发布速率低时检查 Broker 与投递槽，Lag 上升而发布正常时检查消费、通知事务及位点提交。实例不可用、持续 5xx、Redis 降级、Lag 增长和到期延迟均有窗口告警，基于持续阈值过滤短毛刺。监控无外部通知体系。3.7 双实例监控组 vs 关闭组的周转差落在样本波动附近，应和资源采样一起理解。

**源码与证据**　[应用指标](../../internal/observability/http.go) · [注册和采集](../../cmd/server/metrics.go) · [Observer](../../cmd/observe/main.go) · [完整 Lag](../../internal/messaging/lag.go) · [Prometheus](../../deployments/monitoring/prometheus.yaml) · [告警](../../deployments/monitoring/alerts.yaml)
