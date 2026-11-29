package repository

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"strings"

	"github.com/Zhang02xin/SeatFlow/internal/model"
	"gorm.io/gorm"
)

//go:embed schema_constraints.sql
var schemaConstraints string

// InitializeSchema 在空库中创建表结构，调用方须确保只有一个初始化实例。
func InitializeSchema(ctx context.Context, db *gorm.DB) error {
	return db.WithContext(ctx).Connection(func(conn *gorm.DB) error {
		// 每条操作使用新的 GORM Statement，同时保留同一个 MySQL 会话。
		conn = conn.Session(&gorm.Session{NewDB: true})
		var database sql.NullString
		var foreignKeys, strictMode bool
		err := conn.Raw(`SELECT DATABASE(), @@SESSION.foreign_key_checks,
			FIND_IN_SET('STRICT_TRANS_TABLES', @@SESSION.sql_mode) > 0
			OR FIND_IN_SET('STRICT_ALL_TABLES', @@SESSION.sql_mode) > 0`).
			Row().Scan(&database, &foreignKeys, &strictMode)
		if err != nil {
			return fmt.Errorf("检查 MySQL 初始化环境: %w", err)
		}
		if !database.Valid || database.String == "" {
			return errors.New("MYSQL_DSN 必须指定用于初始化的数据库")
		}
		if !foreignKeys || !strictMode {
			return errors.New("初始化要求启用 MySQL 外键检查和严格模式")
		}

		var tableCount int
		err = conn.Raw("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = ?", database.String).
			Row().Scan(&tableCount)
		if err != nil {
			return fmt.Errorf("检查数据库 %q 是否为空: %w", database.String, err)
		}
		if tableCount != 0 {
			return fmt.Errorf("数据库 %q 已有表或视图，只允许初始化空库", database.String)
		}

		err = conn.Set("gorm:table_options", "ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci").
			AutoMigrate(&model.Event{}, &model.Venue{}, &model.VenueSeat{}, &model.Showtime{},
				&model.ShowSeat{}, &model.Order{}, &model.OrderItem{}, &model.SeatAllocation{})
		if err != nil {
			return fmt.Errorf("初始化数据库 %q 的表结构: %w", database.String, err)
		}

		for index, statement := range strings.Split(strings.TrimSpace(schemaConstraints), ";") {
			if strings.TrimSpace(statement) == "" {
				continue
			}
			if err := conn.Exec(statement).Error; err != nil {
				return fmt.Errorf("初始化数据库 %q 的外键（第 %d 条）: %w", database.String, index+1, err)
			}
		}
		return nil
	})
}
