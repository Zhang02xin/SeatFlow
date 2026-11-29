package repository

import (
	"errors"
	"fmt"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func OpenMySQL(dsn string) (*gorm.DB, error) {
	return OpenMySQLWithIOTimeout(dsn, 0)
}

// OpenMySQLWithIOTimeout 为启用本地建单的连接限制套接字等待，
// 使已经进入驱动的 COMMIT 或 ROLLBACK 在请求结束后也能收尾。
func OpenMySQLWithIOTimeout(dsn string, limit time.Duration) (*gorm.DB, error) {
	cfg, err := mysqldriver.ParseDSN(dsn)
	if err != nil {
		return nil, errors.New("MYSQL_DSN 格式无效")
	}

	if limit > 0 {
		if cfg.ReadTimeout == 0 || cfg.ReadTimeout > limit {
			cfg.ReadTimeout = limit
		}
		if cfg.WriteTimeout == 0 || cfg.WriteTimeout > limit {
			cfg.WriteTimeout = limit
		}
	}
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	if cfg.Params == nil {
		cfg.Params = make(map[string]string)
	}
	cfg.Params["time_zone"] = "'+00:00'"

	db, err := gorm.Open(mysql.New(mysql.Config{DSNConfig: cfg}), &gorm.Config{
		DisableForeignKeyConstraintWhenMigrating: true,
	})
	if err != nil {
		return nil, fmt.Errorf("连接 MySQL: %w", err)
	}
	return db, nil
}
