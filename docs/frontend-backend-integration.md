# SeatFlow 与 SeatFlow-Web 联调指南

调试页面时选本地 Go + Vite，用浏览器打开 **http://127.0.0.1:5173**。验证双实例时选 Compose，打开 **http://127.0.0.1:8080**。两种模式默认都占用 8080，切换前先停自己的服务或调整端口。已有页面但没有影片时，直接看[分层检查](#分层检查)。

## 环境与数据

将 [SeatFlow](https://github.com/Zhang02xin/SeatFlow) 和 [SeatFlow-Web](https://github.com/Zhang02xin/SeatFlow-Web) 放在同一父目录，保留目录名。以下后端命令从 SeatFlow 根目录执行。Compose V2 需支持 `additional_contexts` 和 `--wait`。本地开发另需 Go 1.26+、Node.js 22.18+ 和 npm。

```sh
docker compose version
docker ps
lsof -nP -iTCP -sTCP:LISTEN
```

Linux 也可用 `ss -ltnp`。检查本地 3307、5173、8080 或 9090，Compose 默认 3306、6379、19092、8080。遇到已有服务，给自己的实例换端口。9090 也可能由 Prometheus 占用。

- 本文使用 [frontend-demo.sql](../scripts/frontend-demo.sql)。专用库名为 `seatflow_frontend_demo`，也允许追加下划线和小写字母数字后缀。首次迁移后脚本检查八张业务表为空，导入 201–204 四部影片、八个场次和历史订单。201 对应《星海来信》，2011 有 144 座。售票时间相对导入时刻生成。
- [基础查询示例](../README.md#加载演示数据并查看座位)使用另一套 `seed-demo.sql`，对应演出 1、场次 101。两套数据分库使用。已有数据时先核对库名和 ID，勿清库、重复灌入或强制忽略 SQL 错误。

## 本地开发

```text
浏览器 127.0.0.1:5173
  └─ Vite ─┬─ / 及前端资源 → Vue 页面
           └─ /api/v1/... → 127.0.0.1:8080 或 :9090 → Gin → MySQL 127.0.0.1:3307
```

1. 终端 A 按 [建立并启动演示库](../README.md#建立并启动演示库) 创建独立 MySQL 8.4 容器、等待可连接、导出 `MYSQL_DSN`、运行 `go run ./cmd/migrate -init-base` 并导入夹具。执行到导入完成即可。若改宿主端口，同时改发布端口和 DSN。普通启动不会建表。保持此终端，Go 读取进程环境，换终端需重新导出 DSN。
2. 在 A 启动 Go。开发订单模式要求显式回环监听，公开查询无需身份。此配置不启动 Kafka 通知链路。
3. 在终端 B 启动 Vite。首次或锁文件变化后运行 `npm ci`。

```sh
# A
HTTP_ADDR=127.0.0.1:8080 SEATFLOW_DEV_RESERVATION=true go run ./cmd/server

# B
cd ../SeatFlow-Web
npm ci
unset SEATFLOW_API_PORT
npm run dev
```

**改用 9090** 时在 A、B 分别按 Ctrl+C，保留数据库和 A 中的 DSN，在各自原目录重新启动。

```sh
# A
HTTP_ADDR=127.0.0.1:9090 SEATFLOW_DEV_RESERVATION=true go run ./cmd/server
# B
SEATFLOW_API_PORT=9090 npm run dev
```

浏览器仍访问 5173。前端 `vite.config.ts` 启动时从 `process.env` 读取目标端口，只接受 1–65535 的十进制数字，无前导零、协议、主机或路径。5173 启用严格端口检查，占用时启动失败。修改变量后重启对应进程，刷新页面无法重载代理配置。恢复默认时停止两端，重复默认启动命令即可。结束后先停两端，再按 README 处理本次创建的 `--rm` 临时容器，停止该容器会丢失临时数据。

## Compose 双实例

```text
浏览器 → 127.0.0.1:8080（SEATFLOW_WEB_PORT）→ Nginx:80
  ├─ / → 打包后的前端静态文件
  ├─ /healthz → 网关自身
  └─ /api/... 或 /readyz → seatflow-a:8080 或 seatflow-b:8080
                            ├─ mysql:3306（订单和座位归属）
                            ├─ redis:6379（缓存与共享限流）
                            └─ kafka:9092（异步通知）
```

在独立副本、全新项目名和空卷上操作。按 [README](../README.md#双实例-compose-演示) 从 `.env.example` 新建本地 `.env`，保留已有文件。为 `MYSQL_ROOT_PASSWORD`、`MYSQL_PASSWORD`、`SEATFLOW_PROXY_SECRET` 分别用 `openssl rand -hex 24` 生成独立值，设置 `MYSQL_DATABASE=seatflow_frontend_demo`。端口冲突时改 `MYSQL_PORT`、`REDIS_PORT`、`KAFKA_PORT` 和 `SEATFLOW_WEB_PORT`。用干净终端避免同名环境变量覆盖配置。凭据留在本地。

```sh
dc() {
  docker compose -p seatflow-integration --env-file .env -f deployments/compose.yaml \
    --profile demo --profile cache --profile events "$@"
}
dc build seatflow-a nginx
dc up -d --wait mysql redis kafka
# 仅首次空库执行以下迁移和导入
dc run --rm migrate -init-base
dc exec -T mysql sh -c 'MYSQL_PWD="$MYSQL_PASSWORD" exec mysql --default-character-set=utf8mb4 -u"$MYSQL_USER" "$MYSQL_DATABASE"' < scripts/frontend-demo.sql
dc up -d --wait seatflow-a seatflow-b nginx
dc ps
```

逐步确认成功再继续。已有基础表时仅用 `dc run --rm migrate` 补迁移，已有夹具跳过导入。网关构建从 [Compose 文件](../deployments/compose.yaml) 所在目录解析 `../../SeatFlow-Web`。此模式无需 Vite，`SEATFLOW_API_PORT` 不生效。前端更新后重建 nginx，后端更新后重建 seatflow-a（两实例共用镜像），再执行上述应用启动命令。环境变量变更也需重新执行 `up` 使容器按配置重建。网关向应用注入 `X-SeatFlow-Proxy-Key`，浏览器无需持有密钥。停机用 `dc down` 保留卷。详见[双实例运维](milestones/03.4-multi-instance.md)。

## 分层检查

先选一组地址。下列命令用 `-i` 保留错误响应，便于区分代理文本和业务 JSON。

```sh
api=http://127.0.0.1:8080   # 本地自定义时改为 9090
web=http://127.0.0.1:5173
# Compose 时把以下两行取消注释，并按实际网关端口修改
# api=http://127.0.0.1:8080
# web=$api

curl -i "$api/healthz"
curl -i "$api/readyz"
curl -i "$api/api/v1/events?limit=3"
curl -i "$web/"
curl -i "$web/api/v1/events?limit=3"
curl -i "$web/api/v1/events/201/showtimes"
curl -i "$web/api/v1/showtimes/2011"
curl -i "$web/api/v1/showtimes/2011/seats"
curl -i "$web/api/v1/orders"
curl -i -H 'X-Dev-Buyer-ID: 501' "$web/api/v1/orders?limit=6"
```

| 检查点 | 预期与判断 |
| --- | --- |
| 存活 | Go 返回 200 和 `{"status":"ok"}`，Nginx 返回 200 纯文本 `ok`。Vite 只代理 `/api/v1`，不要用 5173 的探针路径判断 Go。 |
| 就绪 | 200 和 `{"status":"ready"}` 表示命中的应用可连接 MySQL，仍需查业务数据。Compose 可用 `dc ps` 核对两个实例健康，多次查 API 观察 `X-SeatFlow-Instance` 的 a、b。 |
| 入口 | 本地 Go 根路径无需提供页面。Web 根路径应为 200 HTML，两次影片查询均应返回 200 JSON，首屏 `items` 有 201、202、203，`next_after_id` 为字符串 `"203"`。 |
| 详情 | 201 场次列表含 2011 和 2012，详情、座位图均为 200，座位图含 `showtime_id`、`sale_open`、`seats`。 |
| 身份 | 开启订单后，缺身份返回 400 `INVALID_ARGUMENT`，带 501 返回 200 和该用户历史订单。 |

## 浏览器与交易请求

打开开发者工具的 Network，保留日志，筛选 Fetch/XHR，刷新首页、进入《星海来信》、选择场次、查看我的订单。逐条核对 Request URL、方法、状态、请求头、Payload、Response 和 Timing。页面从前端 `src/api.ts` 发出相对路径 `/api/v1/...`，Network 看到的是页面同源地址，Go 目标端口需从 Vite 终端或网关日志确认。切换 501、502、503 后核对订单请求的身份头，身份按标签页保存，仅供开发演示。分享截图前遮盖凭据和个人数据。

在全新隔离夹具中可验证建单。先确认 2011 的 1049 可售，以下请求会实际锁座。只生成一次键。

```sh
key=$(openssl rand -hex 16)
reserve_demo() {
  curl -i "$web/api/v1/orders" -H 'Content-Type: application/json' \
    -H 'X-Dev-Buyer-ID: 501' -H "Idempotency-Key: $key" \
    -d '{"showtime_id":"2011","seat_ids":["1049"]}'
}
reserve_demo
reserve_demo
```

- 首次成功 201，重放 200，核对相同订单 `id`。ID 和金额用十进制字符串，时间为 UTC RFC 3339。单次提交 1–8 个不同座位。推荐确认时还需原样带回 `X-SeatFlow-Quote`，价格变化后重新推荐。见[建单协议](milestones/02.4-seat-reservation.md)和[智能选座](milestones/03.6-smart-seating.md)。
- 业务失败读取 HTTP 状态和 `{"error":{"code":"...","message":"..."}}`。同一买家同键改内容返回 409 `IDEMPOTENCY_CONFLICT`，`SEAT_UNAVAILABLE` 时刷新座位图。新购票意图才生成新键。
- 前端请求超时为 8 秒。网络中断、超时、429、5xx 或 `ORDER_RESULT_UNKNOWN` 时，先查询我的订单，必要时稍后用原身份、原键、原请求体及原报价重试。超时后服务可能已提交。网关连接超时 500 ms、读取间隔超时 7 秒，写请求禁止自动切换上游。
- 在订单详情取消测试订单并刷新座位图。支付和取消分别使用带身份头的 `POST /api/v1/orders/{id}/pay`、`POST /api/v1/orders/{id}/cancel`。结果不明时先 GET 同一订单核实状态。见[订单生命周期](milestones/02.5-order-lifecycle.md)。

## 连接排查与恢复

| 现象 | 定位和修复 | 恢复验证 |
| --- | --- | --- |
| 连接拒绝、端口占用 | 对照监听列表、启动日志和 URL。确认使用 HTTP 和 127.0.0.1，避开其他进程，纠正监听地址或端口。 | 直连 Go 探针，Web 根路径返回 HTML。 |
| Go 正常，5173 API 返回 500 | 查 Vite 终端的 `ECONNREFUSED` 目标。Go 已停则恢复 Go，端口不符则用正确的 `SEATFLOW_API_PORT` 重启 Vite。 | 对比两端影片 JSON，页面点重试。 |
| CORS 或预检失败 | 检查是否硬编码跨端口 URL、混用 localhost 和 127.0.0.1 或直接打开静态文件。恢复同源相对路径和代理。 | Network 中请求与页面协议、主机、端口一致，带身份查询成功。 |
| 404 | 核对方法、前缀、ID 和响应体。纯文本路由缺失时检查订单开关，业务 JSON 则从列表重新取 ID。 | 重启 Go 后复查 2011 和 501 订单。 |
| 网关 502 | 用 `dc ps -a` 和 `dc logs --tail=80 nginx seatflow-a seatflow-b` 检查应用退出、网络和上游地址，修复后重新启动应用和网关。 | 网关就绪、影片查询均 200，核对两个实例。 |
| 503 | `not_ready` 或 `DATABASE_UNAVAILABLE` 时核对 DSN、端口、MySQL 健康和迁移。若为 `DATABASE_OVERLOADED`，先降低并发。 | 恢复依赖，按需重启 Go，复查就绪与业务 JSON。 |
| 504 或页面超时 | 对照 Timing、网关和应用日志，检查慢查询、锁等待及依赖可用性。浏览器可能先于网关超时。 | 先确认原订单，再复测读请求耗时和结果。 |
| 非 JSON | 查 Content-Type 和正文。200 HTML 常为页面回退，检查前缀和代理。前端解析失败时成功响应报 `INVALID_RESPONSE`，非成功响应报 `HTTP_ERROR`。 | API 返回 application/json，首页显示影片。 |
| 200 但列表空 | 去掉游标和过滤条件，核实 DSN 与导入库一致，检查导入结果和售票时间。需要重建时另用空演示库。 | 从第一页查到 201，2011 座位图可读。 |
| 身份错误或看不到订单 | 查 `X-Dev-Buyer-ID` 是否缺失、重复或与建单时不同。切回原身份，核对当前标签页。 | 501 能看到自己的订单，其他身份无法读取该订单详情。 |

## 验收清单

- [ ] 核对端口、专用库和迁移结果，确认夹具与页面 ID 相符。
- [ ] 本地 8080 和 9090 两次启动均通过直连查询、代理查询和浏览器首页检查。
- [ ] 仅在隔离环境停止 Go，观察代理错误。将 Go 改为 9090 而保留旧代理，确认直连成功、代理失败。重启 Vite 后页面恢复。
- [ ] 检查场次、座位、身份切换、建单重放与取消后的状态。
- [ ] Compose 两实例健康，网关能同时提供页面和 API，能观察到两个实例响应。
- [ ] 停止本次进程和隔离项目，保留已有数据卷。完整购票回归另见[浏览器验收](milestones/02.7-frontend-demo.md)。
