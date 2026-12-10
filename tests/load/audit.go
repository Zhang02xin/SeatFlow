package main

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/repository"
)

type auditResult struct {
	OrderCount, ItemCount, AllocationCount                                          int
	DuplicateSeats, DuplicateKeys, WrongHolds, WrongItems, WrongTotal, InvalidOwner int
	KeysChecked, Confirmed, Paid, Cancelled, Unknown, UnknownPersisted, Mismatches  int
	Notifications                                                                   *repository.NotificationAudit `json:",omitempty"`
}

func (h *harness) audit(ctx context.Context, prefix string, w *workload) (auditResult, error) {
	var result auditResult
	// 在同一已提交快照检查前，等待 HTTP 和 Worker 持有的连接归还。
	if err := until(ctx, 12*time.Second, func(c context.Context) (bool, error) {
		stats, err := h.poolStatus(c)
		return stats.InUse == 0, err
	}); err != nil {
		return result, err
	}
	tx, err := h.longDB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, `
		SELECT COUNT(*),
			COALESCE(SUM(COALESCE(i.n,0) <> o.seat_count),0),
			COALESCE(SUM(COALESCE(i.total,0) <> o.total_minor),0),
			COALESCE(SUM(COALESCE(a.n,0) <> CASE
				WHEN o.status IN ('PENDING_PAYMENT','PAID') THEN o.seat_count ELSE 0 END),0)
		FROM orders o
		LEFT JOIN (SELECT order_id,COUNT(*) n,SUM(unit_price_minor) total FROM order_items GROUP BY order_id) i ON i.order_id=o.id
		LEFT JOIN (SELECT order_id,COUNT(*) n FROM seat_allocations GROUP BY order_id) a ON a.order_id=o.id`).
		Scan(&result.OrderCount, &result.WrongItems, &result.WrongTotal, &result.WrongHolds)
	if err != nil {
		return result, err
	}
	err = tx.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM order_items),
		(SELECT COUNT(*) FROM seat_allocations),
		(SELECT COUNT(*) FROM (SELECT 1 FROM seat_allocations GROUP BY showtime_id,seat_id HAVING COUNT(*)>1) d),
		(SELECT COUNT(*) FROM (SELECT 1 FROM orders GROUP BY buyer_id,request_key HAVING COUNT(*)>1) d),
		(SELECT COUNT(*) FROM seat_allocations a LEFT JOIN order_items i
			ON i.order_id=a.order_id AND i.showtime_id=a.showtime_id AND i.seat_id=a.seat_id WHERE i.order_id IS NULL)`).
		Scan(&result.ItemCount, &result.AllocationCount, &result.DuplicateSeats, &result.DuplicateKeys, &result.InvalidOwner)
	if err != nil {
		return result, err
	}

	if len(w.creates) > 0 {
		if err := auditRequests(ctx, tx, prefix, w, &result); err != nil {
			return result, err
		}
	}
	if !h.notificationsSince.IsZero() {
		notifications, err := repository.AuditNotifications(ctx, tx, h.notificationsSince)
		result.Notifications = &notifications
		if err != nil {
			return result, err
		}
		if notifications.MissingDurable+notifications.OutboxMismatch+notifications.NotificationMismatch != 0 {
			return result, fmt.Errorf("通知一致性检查失败: %+v", notifications)
		}
	}
	if result.DuplicateSeats+result.DuplicateKeys+result.WrongHolds+result.WrongItems+result.WrongTotal+result.InvalidOwner+result.Mismatches != 0 {
		return result, fmt.Errorf("一致性检查失败: %+v", result)
	}
	return result, tx.Commit()
}

func auditRequests(ctx context.Context, tx *sql.Tx, prefix string, w *workload, result *auditResult) error {
	type stored struct {
		buyer, show, id uint64
		state           string
		seats           []uint64
	}
	found := map[string]stored{}
	rows, err := tx.QueryContext(ctx, `SELECT o.request_key,o.buyer_id,o.showtime_id,o.id,o.status,i.seat_id
		FROM orders o LEFT JOIN order_items i ON i.order_id=o.id
		WHERE o.request_key LIKE ? ORDER BY o.request_key,i.seat_id`, prefix+"%")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var row stored
		var seat sql.NullInt64
		if err := rows.Scan(&key, &row.buyer, &row.show, &row.id, &row.state, &seat); err != nil {
			return err
		}
		value := found[key]
		if value.id != 0 && value.id != row.id {
			result.Mismatches++
		}
		row.seats = value.seats
		if seat.Valid {
			row.seats = append(row.seats, uint64(seat.Int64))
		}
		found[key] = row
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, request := range w.creates {
		result.KeysChecked++
		row, exists := found[request.key]
		delete(found, request.key)
		uncertain := request.code == "ORDER_RESULT_UNKNOWN" || request.status == 0
		if uncertain {
			result.Unknown++
			if exists {
				result.UnknownPersisted++
			}
		}
		if request.status == 201 {
			result.Confirmed++
		}
		shouldExist := request.status == 201
		if !uncertain && shouldExist != exists {
			result.Mismatches++
		}
		if !exists {
			continue
		}
		ids := slices.Clone(request.seats)
		slices.Sort(ids)
		if row.buyer != request.buyer || row.show != request.show || !slices.Equal(row.seats, ids) ||
			(shouldExist && request.id != row.id) || (request.terminal != "" && request.terminal != row.state) {
			result.Mismatches++
		}
		switch row.state {
		case "PAID":
			result.Paid++
		case "CANCELLED":
			result.Cancelled++
		}
	}
	result.Mismatches += len(found)
	return nil
}
