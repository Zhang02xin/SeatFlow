# SeatFlow

SeatFlow 是一个基于 Go 的高并发票务与智能座位分配系统。当前已具备模块化单体工程、本地 MySQL 环境、HTTP 健康检查和票务表结构初始化。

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

另开一个终端请求健康检查接口。

```sh
curl -fsS http://127.0.0.1:8080/healthz
```

预期返回 HTTP 200 和 JSON 响应 `{"status":"ok"}`。可通过进程环境变量 `HTTP_ADDR` 调整监听地址。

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

如需在服务启动时验证数据库连接，可设置 `MYSQL_DSN`。将示例中的占位符换成刚设置的应用用户密码，端口与 `MYSQL_PORT` 保持一致。

```sh
MYSQL_DSN='seatflow:替换为本地应用用户密码@tcp(127.0.0.1:3306)/seatflow?parseTime=true&timeout=5s&readTimeout=5s&writeTimeout=5s' go run ./cmd/server
```

Go 服务默认最多打开和保留 100 条 MySQL 连接。可在进程环境设置 `MYSQL_MAX_OPEN_CONNS` 和 `MYSQL_MAX_IDLE_CONNS`。两者接受非负十进制整数。正的最大连接数不得小于显式设置的空闲上限。连接池按服务实例配置，多个实例共用一个 MySQL 时需按总连接预算分配。 [选型实测](docs/milestones/02.6-connection-pool-optimization.md)

### 首次初始化票务表

确认 `MYSQL_DSN` 指向已创建的空数据库后，首次启动时同时设置 `MYSQL_INIT_SCHEMA=true`。下面的密码占位符需要换成本地应用用户密码。

```sh
MYSQL_INIT_SCHEMA=true MYSQL_DSN='seatflow:替换为本地应用用户密码@tcp(127.0.0.1:3306)/seatflow?timeout=5s&readTimeout=5s&writeTimeout=5s' go run ./cmd/server
```

日志出现 `MySQL 表结构初始化完成` 后，后续启动省略初始化开关。目标库已有表或视图时，启用开关会报错退出。MySQL 的 DDL 会隐式提交，初始化失败后可能留下部分表或约束。保留失败现场，检查错误后使用空库重新验证。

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

停止容器时执行以下命令。MySQL 数据保存在命名卷中。

```sh
docker compose --env-file .env -f deployments/compose.yaml down
```

## 工程文档

- [开发规范](AGENTS.md)
- [总体架构](docs/architecture.md)
- [第一阶段里程碑](docs/milestones/01-foundation.md)
- [第二阶段数据库初始化方案](docs/milestones/02.2-database-migration.md)
- [第二阶段场次与座位查询](docs/milestones/02.3-seat-query.md)
