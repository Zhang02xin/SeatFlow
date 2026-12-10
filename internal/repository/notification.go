package repository

import (
	"context"

	"github.com/Zhang02xin/SeatFlow/internal/model"
)

func (r *Notifications) Store(ctx context.Context, event model.TerminalEvent) (bool, error) {
	tx, release, err := r.repo.Begin(ctx, r.jobs)
	if err != nil {
		return false, err
	}
	defer release()
	defer tx.Rollback()
	var exists bool
	args := []any{event.EventID, event.OrderID, event.BuyerID, event.Status, event.OccurredAt.UTC()}
	err = tx.Raw(`SELECT EXISTS(SELECT 1 FROM order_notifications
		WHERE event_id=? AND order_id=? AND buyer_id=? AND status=? AND occurred_at=?)`, args...).Row().Scan(&exists)
	if err != nil || exists {
		return false, err
	}
	var matches bool
	err = tx.Raw(`SELECT EXISTS(SELECT 1 FROM order_outbox
		WHERE event_id=? AND order_id=? AND buyer_id=? AND status=? AND occurred_at=? AND showtime_id=? AND version=?)`,
		append(args, event.ShowtimeID, event.Version)...).Row().Scan(&matches)
	if err != nil {
		return false, err
	}
	if !matches {
		return false, ErrEventMismatch
	}
	err = tx.Exec(`INSERT INTO order_notifications (event_id, order_id, buyer_id, status, occurred_at)
		VALUES (?,?,?,?,?)`, args...).Error
	if err != nil {
		if ReservationMySQLNumber(err) == 1062 {
			// READ COMMITTED 下复核并发提交的同一事件，其他唯一键冲突进入死信。
			err = tx.Raw(`SELECT EXISTS(SELECT 1 FROM order_notifications
				WHERE event_id=? AND order_id=? AND buyer_id=? AND status=? AND occurred_at=?)`, args...).Row().Scan(&exists)
			if err == nil && !exists {
				err = ErrEventMismatch
			}
		}
		return false, err
	}
	if err := tx.Commit().Error; err != nil {
		return false, err
	}
	return true, nil
}

func (r *Notifications) List(ctx context.Context, buyer, before uint64, limit int) ([]model.Notification, error) {
	release, err := r.read.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	sql := `SELECT id,event_id,order_id,status,occurred_at FROM order_notifications WHERE buyer_id=?`
	args := []any{buyer}
	if before != 0 {
		sql += " AND id < ?"
		args = append(args, before)
	}
	return scanOrderRows[model.Notification](r.repo.db.WithContext(ctx).Raw(sql+" ORDER BY id DESC LIMIT ?", append(args, limit)...))
}
