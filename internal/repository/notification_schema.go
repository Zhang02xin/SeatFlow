package repository

import (
	"context"
	_ "embed"
	"fmt"
	"strings"

	"gorm.io/gorm"
)

//go:embed notification_schema.sql
var notificationDDL string

// MigrateNotifications 只由显式迁移命令调用，可安全重跑已完成的新增表。
func MigrateNotifications(ctx context.Context, db *gorm.DB) error {
	for _, statement := range strings.Split(notificationDDL, ";") {
		if strings.TrimSpace(statement) != "" {
			if err := db.WithContext(ctx).Exec(statement).Error; err != nil {
				return fmt.Errorf("迁移订单通知: %w", err)
			}
		}
	}
	return CheckNotificationSchema(ctx, db)
}

func CheckNotificationSchema(ctx context.Context, db *gorm.DB) error {
	var count int
	err := db.WithContext(ctx).Raw(`
		SELECT COUNT(*) FROM information_schema.statistics
		WHERE table_schema = DATABASE() AND non_unique = 0
		AND ((table_name = 'order_outbox' AND index_name = 'uq_order_outbox_terminal' AND column_name = 'order_id')
		  OR (table_name = 'order_notifications' AND index_name = 'uq_order_notifications_event' AND column_name = 'event_id')
		  OR (table_name = 'order_notifications' AND index_name = 'uq_order_notifications_terminal' AND column_name = 'order_id'))`).
		Row().Scan(&count)
	if err != nil {
		return fmt.Errorf("检查订单通知结构: %w", err)
	}
	if count != 3 {
		return fmt.Errorf("订单通知表缺少唯一约束，请执行 go run ./cmd/migrate")
	}
	return nil
}
