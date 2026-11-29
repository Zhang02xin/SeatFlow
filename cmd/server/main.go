package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/config"
	"github.com/Zhang02xin/SeatFlow/internal/handler"
	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"github.com/Zhang02xin/SeatFlow/internal/service"
	"github.com/Zhang02xin/SeatFlow/internal/worker"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func main() {
	if err := run(); err != nil {
		slog.Error("服务退出", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if cfg.DevReservation {
		host, _, err := net.SplitHostPort(cfg.HTTPAddr)
		if err != nil || (host != "127.0.0.1" && host != "::1") {
			return errors.New("SEATFLOW_DEV_RESERVATION=true 要求 HTTP_ADDR 显式使用 127.0.0.1 或 ::1")
		}
	}
	if cfg.MySQLInitSchema && cfg.MySQLDSN == "" {
		return errors.New("MYSQL_INIT_SCHEMA=true 要求配置 MYSQL_DSN")
	}
	var db *gorm.DB
	if cfg.MySQLDSN != "" {
		var ioLimit time.Duration
		if cfg.DevReservation {
			ioLimit = service.ReservationBudget
		}
		db, err = repository.OpenMySQLWithIOTimeout(cfg.MySQLDSN, ioLimit)
		if err != nil {
			return err
		}
		pool, err := db.DB()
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
	router.Use(gin.Recovery())
	router.GET("/healthz", handler.Healthz)
	handler.RegisterSeatQueries(router, service.NewSeatQuery(repository.NewSeatQuery(db)))

	var orders *service.OrderReservation
	var expiration *worker.OrderExpiration
	if cfg.DevReservation {
		repo := repository.NewOrderReservation(db)
		orders = service.NewOrderReservation(repo)
		handler.RegisterOrderReservation(router, orders)
		handler.RegisterOrderLifecycle(router, orders)
		if db != nil {
			expiration = worker.NewOrderExpiration(repo, orders)
			if cfg.LoadMetrics {
				pool, err := db.DB()
				if err != nil {
					return fmt.Errorf("获取压测连接池统计: %w", err)
				}
				router.GET("/internal/load/pool", func(c *gin.Context) { c.JSON(http.StatusOK, pool.Stats()) })
			}
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serve(ctx, cfg.HTTPAddr, router, expiration, orders)
}

func serve(ctx context.Context, address string, router http.Handler, expiration *worker.OrderExpiration, orders *service.OrderReservation) error {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("运行 HTTP 服务: %w", err)
	}
	requests, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	server := &http.Server{
		Handler:           router,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      15 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return requests },
	}
	workerCtx, stopWorker := context.WithCancel(ctx)
	defer stopWorker()
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		if expiration != nil {
			expiration.Run(workerCtx)
		}
	}()

	slog.Info("启动 HTTP 服务", "addr", listener.Addr().String())
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()

	select {
	case <-ctx.Done():
	case err = <-serverDone:
	}
	stopWorker()
	// 先停止监听并让活动请求完成，宽限期后取消仍未结束的请求。
	grace := time.AfterFunc(10*time.Second, cancelRequests)
	defer grace.Stop()
	if shutdownErr := server.Shutdown(context.Background()); shutdownErr != nil {
		err = errors.Join(err, shutdownErr)
	}
	<-workerDone
	if orders != nil {
		orders.WaitForTransactions()
	}
	slog.Info("HTTP 服务与到期 Worker 已停止")
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("运行 HTTP 服务: %w", err)
	}
	return nil
}
