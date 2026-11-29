package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/config"
	"github.com/Zhang02xin/SeatFlow/internal/handler"
	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"github.com/Zhang02xin/SeatFlow/internal/service"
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
	cfg := config.Load()
	if cfg.MySQLInitSchema && cfg.MySQLDSN == "" {
		return errors.New("MYSQL_INIT_SCHEMA=true 要求配置 MYSQL_DSN")
	}
	var db *gorm.DB
	if cfg.MySQLDSN != "" {
		var err error
		db, err = repository.OpenMySQL(cfg.MySQLDSN)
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
		slog.Info("MySQL 连接已建立")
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

	server := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           router,
		ReadHeaderTimeout: 5 * time.Second,
	}

	slog.Info("启动 HTTP 服务", "addr", cfg.HTTPAddr)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("运行 HTTP 服务: %w", err)
	}
	return nil
}
