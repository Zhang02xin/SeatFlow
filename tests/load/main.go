package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/repository"
	mysql "github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
)

type options struct {
	VUs              []int
	Rounds           int
	Duration         time.Duration
	Warmup           time.Duration
	Seed             int64
	History          int
	Expire           int
	MaxOpen, MaxIdle int
	PayShows         int
	MixedOnly        bool
	HotRead          bool
	Redis            bool
	Protection       bool
	BurstQPS         int
	RateMode         string
	Notifications    bool
}

func main() {
	log.SetFlags(0)
	var cfg options
	concurrency := flag.String("concurrency", "10", "并发数列表，正式基线建议每次只测一档")
	flag.IntVar(&cfg.Rounds, "rounds", 1, "每个并发等级的重复轮次")
	flag.DurationVar(&cfg.Duration, "duration", 3*time.Second, "只读和混合场景最短测量时长")
	flag.DurationVar(&cfg.Warmup, "warmup", 2*time.Second, "只读预热时长")
	flag.Int64Var(&cfg.Seed, "seed", 26, "相邻座位选择的随机种子")
	flag.IntVar(&cfg.History, "history", 12000, "预生成历史订单数")
	flag.IntVar(&cfg.Expire, "expire", 300, "同一批次到期订单数，0 跳过该场景")
	flag.IntVar(&cfg.MaxOpen, "max-open", 0, "服务最大数据库连接数，0 为原始基线无限制")
	flag.IntVar(&cfg.MaxIdle, "max-idle", 2, "服务最大空闲数据库连接数")
	flag.IntVar(&cfg.PayShows, "pay-shows", 8, "每个混合场景的支付库存场次数，长测按需增大")
	flag.BoolVar(&cfg.MixedOnly, "mixed-only", false, "仅测持续混合流量")
	flag.BoolVar(&cfg.HotRead, "hot-read", false, "仅测热点公开读，复用 SQL 审计")
	flag.BoolVar(&cfg.Redis, "redis", false, "启动隔离 Redis 并启用查询缓存")
	flag.BoolVar(&cfg.Protection, "protection", false, "测量正常混合、突发抢座及 Redis 超时降级")
	flag.StringVar(&cfg.RateMode, "rate-mode", "off", "业务限流 off、local 或 redis")
	flag.BoolVar(&cfg.Notifications, "notifications", false, "启用真实 Kafka 并审计订单终态通知")
	flag.IntVar(&cfg.BurstQPS, "burst-qps", 0, "保护实验的外加突发目标 QPS，0 为闭环")
	flag.Parse()
	if cfg.BurstQPS < 0 || cfg.BurstQPS > 100000 || (cfg.BurstQPS > 0 && !cfg.Protection) {
		log.Fatal("burst-qps 仅适用于保护实验，范围 0 到 100000")
	}
	for _, value := range strings.Split(*concurrency, ",") {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 400 {
			log.Fatal("并发数须为 1 至 400")
		}
		cfg.VUs = append(cfg.VUs, n)
	}
	if (cfg.HotRead && cfg.MixedOnly) || cfg.Rounds < 1 || cfg.Rounds*len(cfg.VUs) > 20 || cfg.Duration <= 0 || cfg.Warmup < 0 || cfg.History < 0 || cfg.Expire < 0 || cfg.Expire > 600 ||
		cfg.MaxOpen < 0 || cfg.MaxIdle < 0 || (cfg.MaxOpen > 0 && cfg.MaxIdle > cfg.MaxOpen) || cfg.PayShows < 1 || cfg.PayShows > 100 {
		log.Fatal("参数超出范围，参见 -h")
	}
	if (cfg.Protection && (cfg.MixedOnly || cfg.HotRead || cfg.Rounds != 1 || len(cfg.VUs) != 1)) ||
		(cfg.RateMode != "off" && cfg.RateMode != "local" && (cfg.RateMode != "redis" || !cfg.Redis)) {
		log.Fatal("限流模式或保护场景参数无效，参见 -h")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	var err error
	if os.Getenv("SEATFLOW_LOAD_CHILD") == "1" {
		err = runInside(ctx, cfg)
	} else {
		err = run(ctx, cfg)
	}
	stop()
	if err != nil {
		log.Fatal(err)
	}
}

type harness struct {
	client             *http.Client
	db                 *sql.DB
	longDB             *sql.DB
	seed               *gorm.DB
	base               string
	logfile            string
	notificationsSince time.Time
}

func runInside(ctx context.Context, cfg options) (runErr error) {
	adminPassword, appPassword := os.Getenv("MYSQL_ROOT_PASSWORD"), os.Getenv("MYSQL_PASSWORD")
	if adminPassword == "" || appPassword == "" {
		return errors.New("压测容器临时口令未配置")
	}
	temp, err := os.MkdirTemp("", "seatflow-load-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	root := mysql.NewConfig()
	root.Net, root.Addr, root.User, root.Passwd, root.DBName = "tcp", "mysql:3306", "root", adminPassword, "seatflow_load"
	root.ParseTime, root.Loc = true, time.UTC
	root.Timeout, root.ReadTimeout, root.WriteTimeout = 2*time.Second, 5*time.Second, 5*time.Second
	root.Params = map[string]string{"time_zone": "'+00:00'"}
	root.Logger = log.New(io.Discard, "", 0)
	connector, err := mysql.NewConnector(root)
	if err != nil {
		return err
	}
	monitor := sql.OpenDB(connector)
	defer monitor.Close()
	monitor.SetMaxOpenConns(2)
	audits := sql.OpenDB(connector)
	defer audits.Close()
	// 指标与审计使用独立的窄连接池。
	if err := until(ctx, 90*time.Second, func(c context.Context) (bool, error) { return monitor.PingContext(c) == nil, nil }); err != nil {
		return fmt.Errorf("临时 MySQL 未就绪: %w", err)
	}
	db, err := repository.OpenMySQL(root.FormatDSN())
	if err != nil {
		return err
	}
	seedAdmin, err := db.DB()
	if err != nil {
		return err
	}
	defer seedAdmin.Close()
	if err := repository.InitializeSchema(ctx, db); err != nil {
		return err
	}
	layout, err := seedCatalog(ctx, db, cfg)
	if err != nil {
		return err
	}
	var notificationSince time.Time
	if cfg.Notifications {
		if err := repository.MigrateNotifications(ctx, db); err != nil {
			return err
		}
		if err := seedAdmin.QueryRowContext(ctx, "SELECT UTC_TIMESTAMP(6)").Scan(&notificationSince); err != nil {
			return err
		}
	}

	app := root.Clone()
	app.User, app.Passwd = "seatflow_load", appPassword
	// 端口由内核选定。服务启动后从日志读取实际监听地址。
	serverLog := filepath.Join(temp, "server.log")
	file, err := os.Create(serverLog)
	if err != nil {
		return err
	}
	defer file.Close()
	server := exec.Command("/server")
	redisAddr := ""
	if cfg.Redis {
		redisAddr = "redis:6379"
	}
	server.Env = append(os.Environ(), "HTTP_ADDR=127.0.0.1:0", "GIN_MODE=release", "MYSQL_DSN="+app.FormatDSN(),
		"SEATFLOW_DEV_RESERVATION=true", "MYSQL_INIT_SCHEMA=false", "SEATFLOW_LOAD_METRICS=true",
		"MYSQL_MAX_OPEN_CONNS="+strconv.Itoa(cfg.MaxOpen), "MYSQL_MAX_IDLE_CONNS="+strconv.Itoa(cfg.MaxIdle), "REDIS_ADDR="+redisAddr,
		"SEATFLOW_RATE_MODE="+cfg.RateMode, "SEATFLOW_NOTIFICATIONS="+strconv.FormatBool(cfg.Notifications))
	if cfg.Notifications {
		server.Env = append(server.Env, "KAFKA_BROKERS=kafka:9092", "KAFKA_TOPIC_PREFIX=seatflow-load")
	}
	server.Stdout, server.Stderr = file, file
	if err := server.Start(); err != nil {
		return err
	}
	defer func() {
		_ = server.Process.Signal(syscall.SIGTERM)
		result := make(chan error, 1)
		go func() { result <- server.Wait() }()
		select {
		case err := <-result:
			runErr = errors.Join(runErr, err)
		case <-time.After(22 * time.Second):
			_ = server.Process.Kill()
			<-result
			runErr = errors.Join(runErr, errors.New("压测服务优雅退出等待超时"))
		}
		if runErr != nil {
			data, _ := os.ReadFile(serverLog)
			if len(data) > 5000 {
				data = data[len(data)-5000:]
			}
			log.Printf("服务日志尾部：\n%s", data)
		}
	}()
	transport := &http.Transport{MaxIdleConns: 500, MaxIdleConnsPerHost: 500, IdleConnTimeout: 45 * time.Second}
	defer transport.CloseIdleConnections()
	h := &harness{db: monitor, longDB: audits, seed: db, client: &http.Client{Transport: transport, Timeout: 8 * time.Second}, logfile: serverLog,
		notificationsSince: notificationSince}
	if err := until(ctx, 10*time.Second, func(c context.Context) (bool, error) {
		data, err := os.ReadFile(serverLog)
		if err != nil {
			return false, err
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			marker := "启动 HTTP 服务 addr="
			if i := strings.Index(line, marker); i >= 0 {
				h.base = "http://" + strings.TrimSpace(line[i+len(marker):])
			}
		}
		if h.base == "" {
			return false, nil
		}
		req, _ := http.NewRequestWithContext(c, "GET", h.base+"/healthz", nil)
		resp, err := h.client.Do(req)
		if err != nil {
			return false, nil
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode == 200, nil
	}); err != nil {
		return err
	}
	pool, err := h.poolStatus(ctx)
	if err != nil {
		return err
	}
	if pool.MaxOpenConnections != cfg.MaxOpen {
		return fmt.Errorf("服务连接池上限未生效: 实际 %d，期望 %d", pool.MaxOpenConnections, cfg.MaxOpen)
	}
	report, err := h.runSuite(ctx, cfg, layout)
	if err == nil && cfg.Notifications {
		err = until(ctx, 60*time.Second, func(c context.Context) (bool, error) {
			audit, err := repository.AuditNotifications(c, h.longDB, h.notificationsSince)
			return audit.Terminal > 0 && audit.Unnotified == 0, err
		})
		if err == nil {
			report.Final, err = h.audit(ctx, "", new(workload))
		}
	}
	if report != nil {
		err = errors.Join(err, writeReport(report))
	}
	return err
}

func writeReport(report *suiteReport) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(report)
}

func command(ctx context.Context, env []string, executable string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w (%s)", executable, args[0], err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

func until(ctx context.Context, budget time.Duration, check func(context.Context) (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		ok, err := check(ctx)
		if ok || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (h *harness) environment(ctx context.Context) (map[string]string, error) {
	out := map[string]string{"go": runtime.Version(), "os": runtime.GOOS, "arch": runtime.GOARCH, "go_client_cpus": strconv.Itoa(runtime.NumCPU())}
	var version, logFlush, binlog, perf string
	var maxConnections, bufferBytes, lockSeconds uint64
	err := h.db.QueryRowContext(ctx, "SELECT VERSION(), @@max_connections, @@innodb_buffer_pool_size, @@innodb_lock_wait_timeout, @@innodb_flush_log_at_trx_commit, @@sync_binlog, @@performance_schema").
		Scan(&version, &maxConnections, &bufferBytes, &lockSeconds, &logFlush, &binlog, &perf)
	out["mysql"] = version
	out["max_connections"] = strconv.FormatUint(maxConnections, 10)
	out["buffer_pool_bytes"] = strconv.FormatUint(bufferBytes, 10)
	out["innodb_lock_wait_timeout_s"] = strconv.FormatUint(lockSeconds, 10)
	out["innodb_flush_log_at_trx_commit"] = logFlush
	out["sync_binlog"] = binlog
	out["performance_schema"] = perf
	out["app_conn_max_lifetime"] = "0"
	out["app_conn_max_idle_time"] = "0"
	out["app_dial_and_socket_timeouts_s"] = "2/5/5"
	return out, err
}
