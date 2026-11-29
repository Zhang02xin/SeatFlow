//go:build integration

package integration

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/repository"
	mysqldriver "github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func startMySQL(t *testing.T) (*mysqldriver.Config, string) {
	t.Helper()
	name := "seatflow-test-" + strings.ToLower(rand.Text())
	password := rand.Text()
	cmd := exec.CommandContext(t.Context(), "docker", "run", "--detach", "--rm", "--name", name,
		"--publish", "127.0.0.1::3306", "--env", "MYSQL_ROOT_PASSWORD", "--env", "MYSQL_ROOT_HOST=%", "mysql:8.4")
	cmd.Env = append(os.Environ(), "MYSQL_ROOT_PASSWORD="+password)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("启动临时 MySQL: %v\n%s", err, output)
	}
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	container := lines[len(lines)-1]
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		output, err := exec.CommandContext(ctx, "docker", "stop", container).CombinedOutput()
		if err != nil {
			t.Errorf("清理临时 MySQL: %v\n%s", err, output)
		}
	})
	output, err = exec.CommandContext(t.Context(), "docker", "port", container, "3306/tcp").CombinedOutput()
	if err != nil {
		t.Fatalf("读取临时 MySQL 端口: %v\n%s", err, output)
	}
	addr := strings.TrimSpace(string(output))
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" {
		t.Fatalf("临时 MySQL 回环地址无效: %q", addr)
	}
	cfg := mysqldriver.NewConfig()
	cfg.User, cfg.Passwd, cfg.Net, cfg.Addr = "root", password, "tcp", addr
	cfg.Timeout, cfg.ReadTimeout, cfg.WriteTimeout = time.Second, 5*time.Second, 5*time.Second
	probeConfig := cfg.Clone()
	probeConfig.Logger = log.New(io.Discard, "", 0)
	connector, err := mysqldriver.NewConnector(probeConfig)
	if err != nil {
		t.Fatal(err)
	}
	pool := sql.OpenDB(connector)
	defer pool.Close()
	deadline, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	for deadline.Err() == nil {
		var version string
		err = pool.QueryRowContext(deadline, "SELECT VERSION()").Scan(&version)
		if err == nil {
			if !strings.HasPrefix(version, "8.4.") {
				t.Fatalf("需要 MySQL 8.4，实际版本 %s", version)
			}
			t.Logf("隔离 MySQL %s 已可查询", version)
			return cfg, container
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("临时 MySQL 就绪超时: %v", err)
	return nil, ""
}

func openMySQL(t *testing.T, cfg *mysqldriver.Config) *gorm.DB {
	t.Helper()
	db, err := repository.OpenMySQL(cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Error(err)
		}
	})
	return db.Session(&gorm.Session{Context: t.Context(), Logger: logger.Default.LogMode(logger.Silent)})
}

func createSchema(t *testing.T, admin *gorm.DB, cfg *mysqldriver.Config, name string) (*gorm.DB, *mysqldriver.Config) {
	t.Helper()
	requireOK(t, admin.Exec("CREATE DATABASE "+name).Error)
	cfg = cfg.Clone()
	cfg.DBName = name
	return openMySQL(t, cfg), cfg
}

func buildServer(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "seatflow")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./cmd/server")
	cmd.Dir = "../.."
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("构建服务: %v\n%s", err, output)
	}
	return binary
}

func serverEnv(dsn, flag, address string) []string {
	return append(os.Environ(), "MYSQL_DSN="+dsn, "MYSQL_INIT_SCHEMA="+flag, "HTTP_ADDR="+address, "GIN_MODE=release")
}

func checkStartup(t *testing.T, binary, dsn, flag string) {
	t.Helper()
	withServer(t, binary, dsn, flag, nil)
}

func withServer(t *testing.T, binary, dsn, flag string, ready func(string)) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	requireOK(t, err)
	address := listener.Addr().String()
	requireOK(t, listener.Close())

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary)
	cmd.Env = serverEnv(dsn, flag, address)
	log, err := os.Create(filepath.Join(t.TempDir(), "server.log"))
	requireOK(t, err)
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	requireOK(t, cmd.Start())
	defer func() {
		cancel()
		_ = cmd.Wait()
	}()

	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	for ctx.Err() == nil {
		response, err := client.Get("http://" + address + "/healthz")
		if err != nil {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		body, readErr := io.ReadAll(response.Body)
		closeErr := response.Body.Close()
		requireOK(t, errors.Join(readErr, closeErr))
		if response.StatusCode != http.StatusOK || string(body) != `{"status":"ok"}` {
			t.Fatalf("健康检查: HTTP %d %s", response.StatusCode, body)
		}
		if ready != nil {
			ready("http://" + address)
		}
		return
	}
	output, err := os.ReadFile(log.Name())
	requireOK(t, err)
	t.Fatalf("服务未响应健康检查:\n%s", output)
}

func checkStartupFailure(t *testing.T, binary, dsn, message string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary)
	cmd.Env = serverEnv(dsn, "true", "127.0.0.1:0")
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(output), message) ||
		strings.Contains(string(output), "启动 HTTP 服务") {
		t.Fatalf("服务应在开始监听前失败: %v\n%s", err, output)
	}
}

func requireOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func checkMySQLError(t *testing.T, err error, number uint16) {
	t.Helper()
	if number == 0 {
		requireOK(t, err)
		return
	}
	var mysqlErr *mysqldriver.MySQLError
	if !errors.As(err, &mysqlErr) || mysqlErr.Number != number {
		t.Errorf("期望 MySQL 错误 %d，实际 %v", number, err)
	}
}

func TestPersistence(t *testing.T) {
	cfg, _ := startMySQL(t)
	admin := openMySQL(t, cfg)
	binary := buildServer(t)
	db, app := createSchema(t, admin, cfg, "seatflow_test_main")
	other, _ := createSchema(t, admin, cfg, "seatflow_test_compare")

	t.Run("启动边界与结构", func(t *testing.T) {
		checkStartup(t, binary, "", "")
		checkStartup(t, binary, app.FormatDSN(), "")
		checkStartup(t, binary, app.FormatDSN(), "1")
		checkTableCount(t, db, 0)
		checkStartupFailure(t, binary, "", "要求配置 MYSQL_DSN")
		checkStartupFailure(t, binary, cfg.FormatDSN(), "必须指定用于初始化的数据库")
		for _, params := range []map[string]string{{"foreign_key_checks": "0"}, {"sql_mode": "''"}} {
			unsafeConfig := app.Clone()
			unsafeConfig.Params = params
			checkStartupFailure(t, binary, unsafeConfig.FormatDSN(), "要求启用 MySQL 外键检查和严格模式")
		}
		checkTableCount(t, db, 0)
		checkStartup(t, binary, app.FormatDSN(), "true")
		requireOK(t, repository.InitializeSchema(t.Context(), other))
		checkTableCount(t, db, 8)
		checkTableCount(t, other, 8)
		checkEmptyTables(t, db)
		checkEmptyTables(t, other)
		before := schemaDDL(t, db)
		assertEqual(t, "两个空库产生的结构", before, schemaDDL(t, other))
		checkMetadata(t, db)
		checkStartupFailure(t, binary, app.FormatDSN(), "只允许初始化空库")
		checkStartup(t, binary, app.FormatDSN(), "")
		assertEqual(t, "普通启动及拒绝重复初始化后的结构", before, schemaDDL(t, db))
	})

	t.Run("连接池配置与启动校验", func(t *testing.T) {
		t.Setenv("MYSQL_MAX_OPEN_CONNS", "32")
		t.Setenv("MYSQL_MAX_IDLE_CONNS", "33")
		checkStartupFailure(t, binary, app.FormatDSN(), "MYSQL_MAX_IDLE_CONNS 不得大于 MYSQL_MAX_OPEN_CONNS")

		t.Setenv("MYSQL_MAX_IDLE_CONNS", "0")
		t.Setenv("SEATFLOW_DEV_RESERVATION", "true")
		t.Setenv("SEATFLOW_LOAD_METRICS", "true")
		checkPool := func(maxOpen int, wantIdle *int) {
			withServer(t, binary, app.FormatDSN(), "", func(base string) {
				request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/internal/load/pool", nil)
				requireOK(t, err)
				response, err := (&http.Client{Timeout: time.Second}).Do(request)
				requireOK(t, err)
				defer response.Body.Close()
				assertEqual(t, "连接池统计 HTTP 状态", http.StatusOK, response.StatusCode)
				var stats sql.DBStats
				requireOK(t, json.NewDecoder(response.Body).Decode(&stats))
				assertEqual(t, "生效的最大连接数", maxOpen, stats.MaxOpenConnections)
				if wantIdle != nil {
					assertEqual(t, "实际池空闲连接数", *wantIdle, stats.Idle)
				}
				t.Logf("实际连接池 MaxOpenConnections=%d，Idle=%d", stats.MaxOpenConnections, stats.Idle)
			})
		}
		zeroIdle := 0
		checkPool(32, &zeroIdle)
		requireOK(t, os.Unsetenv("MYSQL_MAX_OPEN_CONNS"))
		requireOK(t, os.Unsetenv("MYSQL_MAX_IDLE_CONNS"))
		checkPool(100, nil)
	})

	t.Run("保留已有库和失败现场", func(t *testing.T) {
		guard, guardConfig := createSchema(t, admin, cfg, "seatflow_test_existing")
		requireOK(t, guard.Exec("CREATE TABLE sentinel (id int PRIMARY KEY)").Error)
		requireOK(t, guard.Exec("INSERT INTO sentinel (id) VALUES (1)").Error)
		checkStartupFailure(t, binary, guardConfig.FormatDSN(), "只允许初始化空库")
		checkTableCount(t, guard, 1)
		var marker int
		requireOK(t, guard.Raw("SELECT id FROM sentinel").Scan(&marker).Error)
		assertEqual(t, "已有数据", 1, marker)

		failed, restricted := createSchema(t, admin, cfg, "seatflow_test_failure")
		restricted.User, restricted.Passwd = "bootstrap", rand.Text()
		requireOK(t, admin.Exec(fmt.Sprintf("CREATE USER 'bootstrap'@'%%' IDENTIFIED BY '%s'", restricted.Passwd)).Error)
		requireOK(t, admin.Exec("GRANT CREATE, SELECT ON seatflow_test_failure.* TO 'bootstrap'@'%'").Error)
		checkStartupFailure(t, binary, restricted.FormatDSN(), "的外键（第 1 条）")
		checkTableCount(t, failed, 8)
		var foreignKeys int
		requireOK(t, failed.Raw(`SELECT COUNT(*) FROM information_schema.REFERENTIAL_CONSTRAINTS
			WHERE CONSTRAINT_SCHEMA=DATABASE()`).Scan(&foreignKeys).Error)
		assertEqual(t, "失败后未建外键", 0, foreignKeys)
	})

	t.Run("数据库约束与模型读写", func(t *testing.T) {
		checkConstraintsAndModels(t, db)
	})
}
