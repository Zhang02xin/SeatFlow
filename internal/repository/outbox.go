package repository

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/admission"
	"github.com/Zhang02xin/SeatFlow/internal/model"
	"gorm.io/gorm"
)

const MaxDeliveryAttempts = 8

var ErrEventMismatch = errors.New("事件与 MySQL 订单终态记录不匹配")
var ErrLeaseLost = errors.New("Outbox 租约已失效")

const eventFields = "event_id, order_id, buyer_id, showtime_id, status, version, occurred_at"
const recoverableDelivery = `(state='FAILED' OR (state='SENT' AND sent_at < UTC_TIMESTAMP(6)-INTERVAL 5 MINUTE
	AND NOT EXISTS (SELECT 1 FROM order_notifications n WHERE n.event_id=order_outbox.event_id)))`

type Notifications struct {
	repo       *OrderReservation
	read, jobs *admission.Gate
}

func NewNotifications(db *gorm.DB, read, jobs *admission.Gate) *Notifications {
	return &Notifications{repo: NewOrderReservation(db), read: read, jobs: jobs}
}

func AppendTerminalEvent(tx *gorm.DB, order model.Order, status string, at time.Time) error {
	event := model.TerminalEvent{EventID: newEventToken(), OrderID: order.ID, BuyerID: order.BuyerID,
		ShowtimeID: order.ShowtimeID, Status: status, Version: 1, OccurredAt: at}
	if err := event.Validate(); err != nil {
		return err
	}
	return tx.Exec(`INSERT INTO order_outbox (`+eventFields+`, available_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, event.EventID, event.OrderID, event.BuyerID, event.ShowtimeID,
		event.Status, event.Version, event.OccurredAt, event.OccurredAt).Error
}

func newEventToken() string {
	var data [16]byte
	_, _ = rand.Read(data[:]) // Go 1.26 的 crypto/rand.Read 无错误返回路径。
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(data[:])
}

type Delivery struct {
	model.TerminalEvent `gorm:"embedded"`
	Attempts            uint16
	Takeover            bool
	LeaseToken          string
}

func (r *Notifications) Claim(ctx context.Context, size int, lease time.Duration) ([]Delivery, error) {
	tx, release, err := r.repo.Begin(ctx, r.jobs)
	if err != nil {
		return nil, err
	}
	defer release()
	defer tx.Rollback()
	rows, err := scanOrderRows[Delivery](tx.Raw(`SELECT `+eventFields+`, attempts, state='LEASED' AS takeover FROM order_outbox
		WHERE state IN ('PENDING','LEASED') AND available_at <= UTC_TIMESTAMP(6)
		ORDER BY state, available_at, event_id LIMIT ? FOR UPDATE SKIP LOCKED`, size))
	if err != nil {
		return nil, err
	}
	var ready []Delivery
	for _, row := range rows {
		if row.Attempts >= MaxDeliveryAttempts {
			err := tx.Exec(`UPDATE order_outbox SET state='FAILED', lease_token=NULL,
				last_error='lease_exhausted' WHERE event_id=?`, row.EventID).Error
			if err != nil {
				return nil, err
			}
			continue
		}
		row.LeaseToken = newEventToken()
		row.Attempts++
		err := tx.Exec(`UPDATE order_outbox SET state='LEASED', lease_token=?, attempts=?,
			available_at=TIMESTAMPADD(MICROSECOND, ?, UTC_TIMESTAMP(6)) WHERE event_id=?`,
			row.LeaseToken, row.Attempts, lease.Microseconds(), row.EventID).Error
		if err != nil {
			return nil, err
		}
		ready = append(ready, row)
	}
	if err := tx.Commit().Error; err != nil {
		return nil, err
	}
	return ready, nil
}

func (r *Notifications) Finish(ctx context.Context, row Delivery, reason string, delay time.Duration) error {
	release, err := r.jobs.Acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	state := "PENDING"
	if reason == "" {
		state = "SENT"
	} else if row.Attempts >= MaxDeliveryAttempts {
		state = "FAILED"
	}
	result := r.repo.db.WithContext(ctx).Exec(`UPDATE order_outbox SET state=?, lease_token=NULL,
		sent_at=IF(?='SENT',UTC_TIMESTAMP(6),NULL), available_at=TIMESTAMPADD(MICROSECOND, ?, UTC_TIMESTAMP(6)),
		last_error=NULLIF(?, '') WHERE event_id=? AND state='LEASED' AND lease_token=? AND available_at>UTC_TIMESTAMP(6)`,
		state, state, delay.Microseconds(), reason, row.EventID, row.LeaseToken)
	if result.Error == nil && result.RowsAffected != 1 {
		return ErrLeaseLost
	}
	return result.Error
}

type OutboxStats struct {
	Pending, Failed  int64
	OldestAgeSeconds int64
}

func (r *Notifications) Stats(ctx context.Context) (OutboxStats, error) {
	var stats OutboxStats
	release, err := r.jobs.Acquire(ctx)
	if err != nil {
		return stats, err
	}
	defer release()
	err = r.repo.db.WithContext(ctx).Raw(`SELECT COALESCE(SUM(state IN ('PENDING','LEASED')),0),
		COALESCE(SUM(state='FAILED'),0),
		COALESCE(TIMESTAMPDIFF(SECOND,MIN(IF(state IN ('PENDING','LEASED'),occurred_at,NULL)),UTC_TIMESTAMP(6)),0)
		FROM order_outbox WHERE state IN ('PENDING','LEASED','FAILED')`).Row().Scan(&stats.Pending, &stats.Failed, &stats.OldestAgeSeconds)
	return stats, err
}

type FailedEvent struct {
	model.TerminalEvent `gorm:"embedded"`
	Attempts            uint16
	LastError           string
}

func (r *Notifications) Failed(ctx context.Context) ([]FailedEvent, error) {
	return scanOrderRows[FailedEvent](r.repo.db.WithContext(ctx).Raw(`SELECT ` + eventFields + `, attempts,
		COALESCE(last_error,'notification_missing') AS last_error FROM order_outbox WHERE ` + recoverableDelivery + `
		ORDER BY available_at,event_id LIMIT 100`))
}

func (r *Notifications) Retry(ctx context.Context, id string) (bool, error) {
	result := r.repo.db.WithContext(ctx).Exec(`UPDATE order_outbox SET state='PENDING', attempts=0,
		available_at=UTC_TIMESTAMP(6), sent_at=NULL, last_error=NULL WHERE event_id=? AND `+recoverableDelivery, id)
	return result.RowsAffected == 1, result.Error
}

// Prune 只清理由通知核对、发送超过保留窗口的记录。通知保留原事件 ID。
func (r *Notifications) Prune(ctx context.Context) (int64, error) {
	result := r.repo.db.WithContext(ctx).Exec(`DELETE FROM order_outbox
		WHERE state='SENT' AND sent_at < UTC_TIMESTAMP(6) - INTERVAL 30 DAY
		AND EXISTS (SELECT 1 FROM order_notifications n WHERE n.event_id=order_outbox.event_id AND n.order_id=order_outbox.order_id)
		ORDER BY sent_at LIMIT 1000`)
	return result.RowsAffected, result.Error
}
