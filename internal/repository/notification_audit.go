package repository

import (
	"context"
	"database/sql"
	"time"
)

type NotificationAudit struct {
	Terminal, MissingDurable, Unnotified, OutboxMismatch, NotificationMismatch int64
}

type auditQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// AuditNotifications 以启用通知的库时为起点，早于起点的终态不要求补发。
func AuditNotifications(ctx context.Context, db auditQuery, since time.Time) (NotificationAudit, error) {
	var a NotificationAudit
	err := db.QueryRowContext(ctx, `SELECT COUNT(*),
		COALESCE(SUM(e.event_id IS NULL AND n.event_id IS NULL),0),
		COALESCE(SUM(n.event_id IS NULL),0),
		COALESCE(SUM(e.event_id IS NOT NULL AND (e.buyer_id<>o.buyer_id OR e.showtime_id<>o.showtime_id
			OR e.status<>o.status OR e.occurred_at<>COALESCE(o.paid_at,o.closed_at))),0),
		COALESCE(SUM(n.event_id IS NOT NULL AND (n.buyer_id<>o.buyer_id OR n.status<>o.status
			OR n.occurred_at<>COALESCE(o.paid_at,o.closed_at) OR (e.event_id IS NOT NULL AND n.event_id<>e.event_id))),0)
		FROM orders o LEFT JOIN order_outbox e ON e.order_id=o.id
		LEFT JOIN order_notifications n ON n.order_id=o.id
		WHERE o.status IN ('PAID','CANCELLED','EXPIRED') AND COALESCE(o.paid_at,o.closed_at)>=?`, since.UTC()).
		Scan(&a.Terminal, &a.MissingDurable, &a.Unnotified, &a.OutboxMismatch, &a.NotificationMismatch)
	return a, err
}
