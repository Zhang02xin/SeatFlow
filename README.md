# SeatFlow

SeatFlow 是一个基于 Go 的高并发票务与智能座位分配系统。当前已完成场次与座位查询、多座原子建单、模拟支付、取消、到期回收和影院购票演示。2.8 完成订单全生命周期锁粒度优化。 [2.8 设计与验收](docs/milestones/02.8-order-lock-granularity.md)

## 开发路线

3.8 以 Git 标签 `v3.8.0` 冻结最终业务版本。部署命令、已知限制及验收证据见 [3.8 封版记录](docs/milestones/03.8-final-release.md)。 [第三阶段路线](docs/milestones/03.0-architecture-evolution.md) · [3.7 性能与恢复](docs/milestones/03.7-capacity-and-recovery.md)

## 技术栈

- Go 1.26 或以上
- Gin 1.12.0
- GORM 1.31.2，配合 GORM MySQL 适配器 1.6.0 和 Go MySQL 驱动 1.10.2
- MySQL 8.4 LTS，通过 Docker Compose V2 启动

## 启动 HTTP 服务

在仓库根目录执行以下命令。仅验证 HTTP 服务时，可以直接启动 Go 进程。

```sh
go run ./cmd/server
```

### 直连 Go 服务检查存活和就绪

另开终端执行以下命令。默认监听 `127.0.0.1:8080`，若启动时设置了 `HTTP_ADDR`，请替换为对应的可访问地址。保留 `-i` 可以同时看到状态行、响应头和错误正文。

```sh
curl -i http://127.0.0.1:8080/healthz
curl -i http://127.0.0.1:8080/readyz
```

| 请求 | 条件 | HTTP 状态码 | 完整响应体 |
| --- | --- | --- | --- |
| `GET /healthz` | Go 服务能处理请求，无需访问数据库 | 200 | `{"status":"ok"}` |
| `GET /readyz` | MySQL 连接池在 250 ms 预算内 Ping 成功 | 200 | `{"status":"ready"}` |
| `GET /readyz` | 无连接池、Ping 失败或超时 | 503 | `{"status":"not_ready"}` |

默认配置下不设 `MYSQL_DSN`，上面两条命令应依次得到 **200、503**。配置 DSN 后重启，若首次连接失败，进程会在监听前退出，两个接口都无法访问。若运行中 MySQL 中断，存活仍为 200，就绪变为 503，恢复后再次 Ping 成功即返回 200。Redis 和 Kafka 不参与就绪判断。停机排空时两条请求都可能被拦截，详见[运行边界](docs/architecture.md#运行边界)。

## 启动本地 MySQL

安装 Docker 和 Compose V2 后，在仓库根目录复制配置模板。

```sh
cp .env.example .env
```

填写 `.env` 中的 `MYSQL_ROOT_PASSWORD` 和 `MYSQL_PASSWORD`，再执行以下命令。`.env` 供 Compose 读取，Go 服务从进程环境读取配置。

```sh
docker compose --env-file .env -f deployments/compose.yaml up -d --wait
docker compose --env-file .env -f deployments/compose.yaml ps
```

MySQL 默认监听宿主机的 `127.0.0.1:3306`，使用名为 `seatflow` 的数据库和应用用户。可通过 `MYSQL_PORT` 调整宿主机端口。初始化账号和密码仅在数据卷首次初始化时生效。

默认启动 MySQL。公开查询缓存通过同一 Compose 文件按需启用，宿主机无需安装 Redis。 [分阶段部署与验收](docs/milestones/03.0-architecture-evolution.md#compose-分阶段部署)

如需在服务启动时验证数据库连接，可设置 `MYSQL_DSN`。将示例中的占位符换成刚设置的应用用户密码，端口与 `MYSQL_PORT` 保持一致。

```sh
MYSQL_DSN='seatflow:替换为本地应用用户密码@tcp(127.0.0.1:3306)/seatflow?parseTime=true&timeout=5s&readTimeout=5s&writeTimeout=5s' go run ./cmd/server
```

Go 服务默认最多打开和保留 100 条 MySQL 连接。可在进程环境设置 `MYSQL_MAX_OPEN_CONNS` 和 `MYSQL_MAX_IDLE_CONNS`。两者接受非负十进制整数。正的最大连接数不得小于显式设置的空闲上限。连接池按服务实例配置，多个实例共用一个 MySQL 时需按总连接预算分配。 [选型实测](docs/milestones/02.6-connection-pool-optimization.md)

### 首次初始化票务表

确认 `MYSQL_DSN` 指向已创建的空数据库后，运行显式迁移。下面的密码占位符需要换成本地应用用户密码。已有 2.8 基础表时省略 `-init-base`。

```sh
MYSQL_DSN='seatflow:替换为本地应用用户密码@tcp(127.0.0.1:3306)/seatflow?timeout=5s&readTimeout=5s&writeTimeout=5s' go run ./cmd/migrate -init-base
```

日志出现 `3.3 订单通知结构已就绪` 后，可以正常启动应用。目标库已有表或视图时，`-init-base` 会报错退出。MySQL 的 DDL 会隐式提交，初始化失败后可能留下部分表或约束。保留失败现场，检查错误后使用空库重新验证。

在 Docker 可用时运行数据库集成测试。测试会自动创建并清理临时 MySQL 容器及其数据库。

```sh
go test -tags=integration -count=1 ./tests/integration/...
```

### 加载演示数据并查看座位

确认 `.env` 中的 `MYSQL_DATABASE` 指向已建表的本地演示库，再执行以下命令。脚本使用固定 ID；如有冲突，会报错并回滚本次导入。

```sh
docker compose --env-file .env -f deployments/compose.yaml exec -T mysql \
  sh -c 'MYSQL_PWD="$MYSQL_PASSWORD" exec mysql --no-defaults --default-character-set=utf8mb4 --protocol=TCP --host=127.0.0.1 --user="$MYSQL_USER" --database="$MYSQL_DATABASE"' \
  < scripts/seed-demo.sql
```

使用 `MYSQL_DSN` 正常启动服务后，可调用以下查询接口。

```sh
curl -fsS 'http://127.0.0.1:8080/api/v1/events?limit=20'
curl -fsS 'http://127.0.0.1:8080/api/v1/events/1/showtimes'
curl -fsS 'http://127.0.0.1:8080/api/v1/showtimes/101'
curl -fsS 'http://127.0.0.1:8080/api/v1/showtimes/101/seats'
```

停止容器时执行以下命令。MySQL 数据保存在命名卷 `mysql_data` 中。保留现有卷，停机命令使用 `down`，省略 `-v`。

```sh
docker compose --env-file .env -f deployments/compose.yaml down
```

## 可选启用 Redis 查询缓存

准备好 MySQL 和演示数据后，只拉取并启动 Redis。Redis 默认通过 `127.0.0.1:6379` 访问，端口可在 `.env` 中通过 `REDIS_PORT` 调整。

```sh
docker compose --env-file .env -f deployments/compose.yaml pull redis
docker compose --env-file .env -f deployments/compose.yaml up -d --wait redis
docker compose --env-file .env -f deployments/compose.yaml exec -T redis redis-cli ping
```

沿用 MySQL 启动环境并在运行 Go 服务前设置 `REDIS_ADDR=127.0.0.1:6379`。启动后对演出首屏或同一座位图连续请求两次。回环监听且设置 `SEATFLOW_LOAD_METRICS=true` 时，通过 `GET /internal/load/query-cache` 查看各类查询的命中、回源和拒绝。只停 Redis 可执行 `docker compose --env-file .env -f deployments/compose.yaml stop redis`，应用继续有界回源到 MySQL。整体停机时加 `--profile cache`，以便一并停止可选服务。 [配置与验收](docs/milestones/03.1-redis-query-cache.md)

## 请求限流与数据库准入

服务默认使用实例内限流。共用 Redis 额度时，为各实例设置相同的 `REDIS_ADDR`、`SEATFLOW_RATE_MODE=redis`、`SEATFLOW_RATE_NAMESPACE` 和限流参数，并按最大计划实例数设置 `SEATFLOW_RATE_INSTANCES`。例如 `SEATFLOW_RATE_CREATE_SHOW=900:120` 表示单场建单每秒补充 900 个令牌，突发容量为 120。设置 `SEATFLOW_RATE_MODE=off` 可用于压测对照，数据库准入仍然生效。

Redis 继续复用 `cache` profile。共享限流超时或故障时按计划实例数降级为本地配额。回环监听且开启 `SEATFLOW_LOAD_METRICS=true` 时，可用 `GET /internal/load/traffic` 查看限流、Redis 延迟分桶及数据库名额。 [完整参数与实测](docs/milestones/03.2-traffic-admission.md)

## 可选启用订单通知

Kafka 通过现有 Compose 的 `events` profile 启用。应用使用已经初始化的 MySQL 库，先执行显式迁移。打开通知功能时继续沿用开发订单模式和回环监听。

```sh
go run ./cmd/migrate
docker compose --env-file .env -f deployments/compose.yaml up -d --wait kafka
SEATFLOW_DEV_RESERVATION=true SEATFLOW_NOTIFICATIONS=true KAFKA_BROKERS=127.0.0.1:19092 go run ./cmd/server
```

在演示页面的「通知」入口查看支付成功、取消或超时关闭结果。迁移前的历史终态沿用原订单历史。 [配置及恢复命令](docs/milestones/03.3-kafka-outbox.md)

## 双实例 Compose 演示

前端已独立为 [SeatFlow-Web](https://github.com/Zhang02xin/SeatFlow-Web) 仓库。构建网关、运行前端或浏览器集成测试时，请将两个仓库放在同一父目录下。网关通过 Compose 的 `additional_contexts` 读取 `../SeatFlow-Web`，单独开发 Go 服务无需前端仓库。

在 `.env` 中填写 `SEATFLOW_PROXY_SECRET`，可用 `openssl rand -hex 24` 生成。普通 MySQL、Redis 和 Kafka 的启动方式继续可用。双实例镜像同时构建 Go 应用和前端，宿主机只需 Docker 与 Compose。

```sh
docker compose --env-file .env -f deployments/compose.yaml --profile demo build seatflow-a nginx
docker compose --env-file .env -f deployments/compose.yaml up -d --wait mysql redis kafka
docker compose --env-file .env -f deployments/compose.yaml run --rm migrate
docker compose --env-file .env -f deployments/compose.yaml --profile demo up -d --wait seatflow-a seatflow-b nginx
gateway="http://$(docker compose --env-file .env -f deployments/compose.yaml --profile demo port nginx 80)"
curl -i "$gateway/healthz"
curl -i "$gateway/readyz"
```

网关默认也使用宿主机 `127.0.0.1:8080`，与单进程同时运行时先在 `.env` 设置其他空闲的 `SEATFLOW_WEB_PORT`。这里的 `/healthz` 由 Nginx 直接返回 200 和文本 `ok`（末尾有换行）。`/readyz` 返回 200 只说明至少一个实例就绪，见[逐实例检查与排查](docs/milestones/03.4-multi-instance.md#逐实例检查与排查)。

已有基础表时使用上面的迁移命令。全新空演示库使用 `run --rm migrate -init-base`，再导入演示夹具。浏览器与 API 统一通过宿主回环入口访问，端口由 `SEATFLOW_WEB_PORT` 配置。默认总预算 100，预留 20，两个实例各 40。启动、停机及卷保护见详细说明。 [双实例运维](docs/milestones/03.4-multi-instance.md)

## 智能选座

在售场次座位图展开「智能选座」，填写人数、总预算、区域和位置偏好，切换候选后点击「确认选座」。默认必须连座。座位变化时可重新推荐。已有数据库沿用当前结构，更新镜像后通过原 Compose 演示入口访问。 [推荐接口、限流与验收](docs/milestones/03.6-smart-seating.md)

## 双实例监控

`monitor` profile 启动 Prometheus、Grafana 和独立依赖采样器。按 3.5 文档配置独立采集令牌及 Grafana 密码，再运行以下命令。在双实例 Compose 入口下开启采集时，需要重建应用和网关容器以加载开关。

```sh
docker compose --env-file .env -f deployments/compose.yaml --profile monitor up -d --wait observer prometheus grafana
```

Grafana 默认监听宿主回环 3000，Prometheus 为 9090。 [配置、运行和实际验收](docs/milestones/03.5-observability.md)

## 本地电影院购票演示

准备 Go、Docker、Node.js 22.18 及以上版本和 npm。以下流程使用独立容器和专用库 `seatflow_frontend_demo`，与 Compose 的开发库隔离。运行命令前确认宿主端口 3307、8080 和 5173 空闲。

### 建立并启动演示库

在仓库根目录执行。示例为一次性容器生成独立凭据。

```sh
export MYSQL_ROOT_PASSWORD="$(openssl rand -hex 24)"
export MYSQL_PASSWORD="$(openssl rand -hex 24)"
docker run --detach --rm --name seatflow-frontend-demo \
  --publish 127.0.0.1:3307:3306 \
  --env MYSQL_ROOT_PASSWORD --env MYSQL_PASSWORD \
  --env MYSQL_DATABASE=seatflow_frontend_demo --env MYSQL_USER=seatflow_demo mysql:8.4

until docker exec seatflow-frontend-demo sh -c \
  'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" mysql --protocol=tcp -h127.0.0.1 -uroot -N -e "SELECT 1"' >/dev/null 2>&1
do
  sleep 1
done

export MYSQL_DSN="seatflow_demo:${MYSQL_PASSWORD}@tcp(127.0.0.1:3307)/seatflow_frontend_demo?timeout=2s&readTimeout=5s&writeTimeout=5s"
go run ./cmd/migrate -init-base
```

首次建表完成后，在仓库根目录加载演示数据。客户端使用默认的遇错即停模式。脚本要求专用库名和八张空表。再次执行时会拒绝写入已有数据。

```sh
docker exec -i seatflow-frontend-demo sh -c \
  'MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysql --default-character-set=utf8mb4 -uroot seatflow_frontend_demo' \
  < scripts/frontend-demo.sql
```

导入后，在刚设置 `MYSQL_DSN` 的终端启动服务。

```sh
HTTP_ADDR=127.0.0.1:8080 SEATFLOW_DEV_RESERVATION=true go run ./cmd/server
```

`SEATFLOW_DEV_RESERVATION=true` 只允许显式回环监听。结束时先停止 Go 和 Vite，再按需要执行 `docker stop seatflow-frontend-demo` 结束这次临时演示。

### 启动页面及验证

```sh
cd ../SeatFlow-Web
npm ci
npm run dev
```

浏览器打开 `http://127.0.0.1:5173`。开发代理默认转发到同机 `127.0.0.1:8080`。需要其它后端端口时，设置 `SEATFLOW_API_PORT` 再启动 Vite。页面右上角可切换 501、502、503，身份随当前标签页保存。演示抢座时，在两个独立浏览器窗口选不同身份并刷新同一放映场次。订单详情的倒计时依据服务端到期时间，座位以 Worker 完成释放后的最新库存为准。

```sh
npm run typecheck
npm test
npm run build
npm run test:e2e
```

端到端测试需要本机 Google Chrome、上述两项服务及一套刚加载的专用夹具。测试会建单、支付及取消，并等待一次完整的五分钟到期。 [前端与联调验收](docs/milestones/02.7-frontend-demo.md)

## 工程文档

- [开发规范](AGENTS.md)
- [总体架构](docs/architecture.md)
- [第一阶段里程碑](docs/milestones/01-foundation.md)
- [第二阶段数据库初始化方案](docs/milestones/02.2-database-migration.md)
- [第二阶段场次与座位查询](docs/milestones/02.3-seat-query.md)
- [2.7 前端演示与验收](docs/milestones/02.7-frontend-demo.md)
- [2.8 订单全生命周期锁粒度优化](docs/milestones/02.8-order-lock-granularity.md)
- [3.0 总体架构演进与开发路线](docs/milestones/03.0-architecture-evolution.md)
- [3.0 基础设施与异步边界决策](docs/decisions/0003-optional-infrastructure-and-async-boundary.md)
- [3.1 Redis 缓存与热点查询验收](docs/milestones/03.1-redis-query-cache.md)
- [3.2 限流与数据库过载保护](docs/milestones/03.2-traffic-admission.md)

- [3.3 Kafka 与 Transactional Outbox 验收](docs/milestones/03.3-kafka-outbox.md)
- [3.4 双实例部署与后台任务协调验收](docs/milestones/03.4-multi-instance.md)
- [3.5 Prometheus 与 Grafana 可观测性验收](docs/milestones/03.5-observability.md)
- [3.6 智能选座与推荐预订](docs/milestones/03.6-smart-seating.md)
- [3.7 综合压测、瓶颈定位与故障恢复](docs/milestones/03.7-capacity-and-recovery.md)
- [3.8 最终验收与封版](docs/milestones/03.8-final-release.md)
