package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/admission"
	"github.com/Zhang02xin/SeatFlow/internal/config"
	"github.com/Zhang02xin/SeatFlow/internal/handler"
	"github.com/Zhang02xin/SeatFlow/internal/messaging"
	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"github.com/Zhang02xin/SeatFlow/internal/service"
	"github.com/Zhang02xin/SeatFlow/internal/traffic"
	"github.com/Zhang02xin/SeatFlow/internal/worker"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

func main() {
	if err := run(); err != nil {
		slog.Error("服务退出", "error", err)
		os.Exit(1)
	}
}

func run() error {
	startedAt := time.Now()
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if cfg.ProxyDemo && (!cfg.DevReservation || cfg.MySQLDSN == "" || cfg.MySQLInitSchema) {
		return errors.New("容器代理演示要求开发订单模式和已初始化的 MySQL 库")
	}
	if cfg.DevReservation && !cfg.ProxyDemo {
		host, _, err := net.SplitHostPort(cfg.HTTPAddr)
		if err != nil || (host != "127.0.0.1" && host != "::1") {
			return errors.New("SEATFLOW_DEV_RESERVATION=true 要求 HTTP_ADDR 显式使用 127.0.0.1 或 ::1")
		}
	}
	if cfg.MySQLInitSchema && cfg.MySQLDSN == "" {
		return errors.New("MYSQL_INIT_SCHEMA=true 要求配置 MYSQL_DSN")
	}
	if cfg.Notifications && (!cfg.DevReservation || cfg.MySQLDSN == "" || cfg.MySQLInitSchema) {
		return errors.New("SEATFLOW_NOTIFICATIONS=true 要求已迁移的 MySQL 库和开发订单模式，请执行 go run ./cmd/migrate")
	}
	var db *gorm.DB
	var pool *sql.DB
	if cfg.MySQLDSN != "" {
		var ioLimit time.Duration
		if cfg.DevReservation {
			ioLimit = service.ReservationBudget
		}
		db, err = repository.OpenMySQLWithIOTimeout(cfg.MySQLDSN, ioLimit)
		if err != nil {
			return err
		}
		pool, err = db.DB()
		if err != nil {
			return fmt.Errorf("获取 MySQL 连接池: %w", err)
		}
		defer func() {
			if err := pool.Close(); err != nil {
				slog.Error("关闭 MySQL 连接池失败", "error", err)
			}
		}()
		pool.SetMaxOpenConns(cfg.MySQLMaxOpenConns)
		pool.SetMaxIdleConns(cfg.MySQLMaxIdleConns)
		if cfg.ProxyDemo {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			var mysqlMax int
			err := pool.QueryRowContext(ctx, "SELECT @@GLOBAL.max_connections").Scan(&mysqlMax)
			cancel()
			if err != nil {
				return fmt.Errorf("检查 MySQL 总连接预算: %w", err)
			}
			if cfg.DBTotal > mysqlMax {
				return fmt.Errorf("SEATFLOW_DB_TOTAL=%d 超过 MySQL max_connections=%d", cfg.DBTotal, mysqlMax)
			}
		}
		slog.Info("MySQL 连接已建立", "max_open_conns", cfg.MySQLMaxOpenConns, "max_idle_conns", cfg.MySQLMaxIdleConns)
		if cfg.MySQLInitSchema {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			err := repository.InitializeSchema(ctx, db)
			cancel()
			if err != nil {
				return err
			}
			slog.Info("MySQL 表结构初始化完成")
		}
	} else {
		slog.Info("未配置 MYSQL_DSN，跳过 MySQL 连接")
	}

	router := gin.New()
	metrics, err := newMetrics()
	if err != nil {
		return err
	}
	if metrics != nil {
		router.Use(metrics.Middleware)
	}
	router.Use(gin.Recovery())
	secret := ""
	if cfg.ProxyDemo {
		secret = cfg.ProxySecret
	}
	router.Use(protectIngress(secret, cfg.Instance))
	state := &servingState{}
	router.GET("/healthz", handler.Healthz)
	router.GET("/api/v1/system/status", handler.SystemStatus(startedAt))
	router.GET("/readyz", func(c *gin.Context) { state.ready(c, pool) })
	var cacheClient *redis.Client
	if cfg.RedisAddr != "" {
		host, port, splitErr := net.SplitHostPort(cfg.RedisAddr)
		if splitErr != nil || host == "" || port == "" {
			return errors.New("REDIS_ADDR 必须使用 host:port 格式")
		}
		cacheClient = newRedisClient(cfg, 30*time.Millisecond)
		defer closeRedis(cacheClient)
		if metrics != nil {
			cacheClient.AddHook(metrics.cacheHook())
		}
	}
	var rateClient *redis.Client
	if cfg.Traffic.Mode == "redis" {
		rateClient = newRedisClient(cfg, 20*time.Millisecond)
		defer closeRedis(rateClient)
	}
	limits := traffic.New(cfg.Traffic, rateClient)
	budget := admission.Partition(cfg.MySQLMaxOpenConns, cfg.QueryMaxInFlight)
	var notifications *repository.Notifications
	var messages *messaging.Runtime
	var jobs *admission.Gate
	if cfg.Notifications {
		check, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := repository.CheckNotificationSchema(check, db)
		cancel()
		if err != nil {
			return err
		}
		budget, jobs = admission.PartitionNotifications(cfg.MySQLMaxOpenConns, cfg.QueryMaxInFlight, cfg.NotificationSlots)
		notifications = repository.NewNotifications(db, budget.Read, jobs)
		handler.RegisterNotifications(router, notifications, limits)
		if len(cfg.KafkaBrokers) > 0 {
			messages = messaging.New(messaging.Settings{Brokers: cfg.KafkaBrokers, Prefix: cfg.KafkaPrefix, CommitBatch: cfg.CommitBatch}, notifications)
			if metrics != nil {
				messages.Observe(metrics.App)
			}
		}
		if cfg.LoadMetrics {
			router.GET("/internal/load/notifications", func(c *gin.Context) {
				ctx, cancel := context.WithTimeout(c.Request.Context(), time.Second)
				defer cancel()
				var kafka messaging.Stats
				if messages != nil {
					kafka = messages.Stats()
				}
				outbox, err := notifications.Stats(ctx)
				body := gin.H{"kafka": kafka, "jobs": jobs.Stats(), "outbox_available": err == nil}
				if err == nil {
					body["outbox"] = outbox
				}
				c.JSON(http.StatusOK, body)
			})
		}
	}
	queries := service.NewBudgetedSeatQuery(repository.NewSeatQuery(db), cacheClient, budget.Read)
	defer queries.StopQueryCache()
	handler.RegisterSeatQueries(router, queries, limits)
	handler.RegisterRecommendations(router, queries, limits, cfg.RecommendationSlots)
	if cfg.LoadMetrics {
		router.GET("/internal/load/query-cache", func(c *gin.Context) { c.JSON(http.StatusOK, queries.QueryStats()) })
		router.GET("/internal/load/traffic", func(c *gin.Context) {
			c.JSON(http.StatusOK, gin.H{"limiter": limits.Stats(), "database": budget.Stats()})
		})
	}

	var orders *service.OrderReservation
	var expiration *worker.OrderExpiration
	if cfg.DevReservation {
		repo := repository.NewOrderReservation(db)
		orders = service.NewProtectedOrderReservation(repo, budget)
		if metrics != nil {
			orders.Observe(metrics.App)
		}
		if notifications != nil {
			orders.EnableTerminalEvents()
		}
		handler.RegisterOrderReservation(router, orders, limits)
		handler.RegisterOrderLifecycle(router, orders, limits)
		if db != nil {
			expiration = worker.NewProtectedOrderExpiration(repo, orders, budget.Worker)
			if metrics != nil {
				expiration.Observe(metrics.App)
			}
			if cfg.LoadMetrics {
				router.GET("/internal/load/pool", func(c *gin.Context) { c.JSON(http.StatusOK, pool.Stats()) })
				router.GET("/internal/load/expiration", func(c *gin.Context) { c.JSON(http.StatusOK, expiration.Stats()) })
			}
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if metrics != nil {
		metrics.register(pool, budget, jobs, queries, limits, messages, expiration, state)
	}
	return metrics.serve(ctx, func(ctx context.Context) error {
		return serve(ctx, cfg.HTTPAddr, router, state, expiration, orders, messages)
	})
}

func newRedisClient(cfg config.Config, timeout time.Duration) *redis.Client {
	return redis.NewClient(&redis.Options{
		Addr: cfg.RedisAddr, Password: cfg.RedisPassword, Protocol: 2,
		MaxRetries: -1, DialerRetries: 1, DialTimeout: timeout,
		ReadTimeout: timeout, WriteTimeout: timeout,
		PoolSize: 32, MaxActiveConns: 64, PoolTimeout: timeout,
		ContextTimeoutEnabled: true, DisableIdentity: true,
	})
}

func closeRedis(client *redis.Client) {
	if err := client.Close(); err != nil {
		slog.Error("关闭 Redis 客户端失败", "error", err)
	}
}

func serve(ctx context.Context, address string, router http.Handler, state *servingState, expiration *worker.OrderExpiration, orders *service.OrderReservation, messages *messaging.Runtime) error {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("运行 HTTP 服务: %w", err)
	}
	requests, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	server := &http.Server{
		Handler:           state.track(router),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      15 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return requests },
	}
	drain, stopWorker := context.WithCancel(context.Background())
	defer stopWorker()
	var tasks sync.WaitGroup
	if expiration != nil {
		tasks.Go(func() { expiration.RunDraining(requests, drain) })
	}
	if messages != nil {
		tasks.Go(func() { messages.RunDraining(requests, drain) })
	}

	slog.Info("启动 HTTP 服务", "addr", listener.Addr().String())
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()

	select {
	case <-ctx.Done():
	case err = <-serverDone:
	}
	state.drain()
	stopWorker()
	// 前八秒允许活动请求和单条后台操作收尾，之后取消其上下文。
	grace, cancelGrace := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancelGrace()
	stopForce := context.AfterFunc(grace, cancelRequests)
	defer stopForce()
	deadline, cancelDeadline := context.WithTimeout(context.Background(), 19*time.Second)
	defer cancelDeadline()
	if shutdownErr := server.Shutdown(grace); shutdownErr != nil {
		cancelRequests()
		err = errors.Join(err, shutdownErr, server.Close())
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		state.active.Wait()
		tasks.Wait()
		if orders != nil {
			orders.WaitForTransactions()
		}
	}()
	select {
	case <-done:
	case <-deadline.Done():
		return errors.Join(err, errors.New("等待 HTTP、数据库事务或后台任务退出超过 19 秒"))
	}
	slog.Info("HTTP 服务与到期 Worker 已停止")
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("运行 HTTP 服务: %w", err)
	}
	return nil
}
