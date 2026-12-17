# 01 整体架构

## 请求、状态与后台处理

```mermaid
flowchart LR
  U[浏览器] --> N[Nginx]
  N --> A[SeatFlow A]
  N --> B[SeatFlow B]
  A & B --> M[(MySQL 交易和 Outbox)]
  A & B --> R[(Redis 快照与配额)]
  A & B <--> K[Kafka 终态事件与死信]
  P[Prometheus] --> A & B & O[Observer]
  O --> M & R & K
  N -. 日志 .-> O
  G[Grafana] --> P
```

每个 Go 进程都装配 HTTP、到期 Worker、可选 Outbox 投递与通知消费。双实例是同一程序重复部署。MySQL 持有订单事实与异步交接记录，Redis 提供可丢弃的公开快照和共享令牌，Kafka 搬运已提交终态事件。Nginx 提供前端文件、入口校验及分流。监控在独立网络读取应用 Registry 和 Observer。

| 代码层 | 职责 |
| --- | --- |
| `cmd/server`、`internal/config` | 配置、约束检查、资源创建、路由装配和进程退出 |
| `internal/handler`、`internal/traffic` | HTTP 契约、参数、身份和请求速率 |
| `internal/service`、`internal/recommendation` | 交易编排、查询缓存和纯算法 |
| `internal/repository`、`internal/model` | SQL、事务连接、模型、迁移和审计 |
| `internal/worker`、`internal/messaging` | 到期扫描、投递、消费和回放 |
| `../SeatFlow-Web`、`deployments`、`cmd/observe` | 门面、实例拓扑和运行观测 |

## 启动到退出

`cmd/server/main.go` 的 `run` 从环境装配，验证启用开发订单功能时的回环或容器代理边界。打开数据库、配置一个池并核对总预算，启用通知时验证迁移后的表。随后分别构建缓存和限流 Redis 客户端、业务准入和 Repository，注册 Gin 处理器，启用专用指标入口，最后在 `serve` 中监听并启动后台工作。空库和已有库的部署入口为 `cmd/migrate`。独立开发初始化开关仅接受空库。

浏览器请求进入 Nginx 后，代理覆盖凭据并按 DNS 上游转发。应用外层 `servingState.track` 登记在途请求，Gin 指标中间件、Recovery 与入口校验先于具体处理器。以建单为例，Handler 读取买家身份、请求键和座位数组并限流，Service 预查幂等记录及借用事务额度，Repository 访问 MySQL。提交结果经 Handler 转换为 201、200 或有业务码的错误，指标记录规范化路由、状态和延迟。终态写入的通知走后台，不参与当前 HTTP 返回条件。

停机时先设置 draining、停止扫描与取新消息。给活动请求与后台收尾留 8 秒，超过后取消活动上下文，总等待上限 19 秒。连接池最后关闭。Compose 给容器 22 秒。对比 `/healthz` 的进程可响应和 `/readyz` 的 MySQL 短探测，Redis、Kafka 故障可通过旁路或积压维持交易。演示身份、单节点依赖与本地容量是部署边界。

**源码与证据**　[启动](../../cmd/server/main.go) · [入口](../../cmd/server/ingress.go) · [Compose](../../deployments/compose.yaml) · [封版](../milestones/03.8-final-release.md)
