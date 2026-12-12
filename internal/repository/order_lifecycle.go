package repository

import (
	"context"
	"errors"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/model"
	"gorm.io/gorm"
)

type OrderRow struct {
	model.Order
	StartsAt, EndsAt                time.Time
	EventID, VenueID                uint64
	EventTitle, VenueName, TimeZone string
}

type OrderPosition struct {
	ID        uint64
	CreatedAt time.Time
}

type ExpirationCandidate struct {
	ID        uint64
	ExpiresAt time.Time
}

const orderColumns = "id, showtime_id, status, seat_count, total_minor, currency, created_at, expires_at, paid_at, closed_at"

const orderDisplaySQL = `
	SELECT p.*, s.starts_at, s.ends_at, e.id AS event_id, e.title AS event_title,
	       v.id AS venue_id, v.name AS venue_name, v.time_zone
	FROM (`

const orderDisplayJoins = `) AS p
	JOIN showtimes s ON s.id = p.showtime_id
	JOIN events e ON e.id = s.event_id
	JOIN venues v ON v.id = s.venue_id`

func (r *OrderReservation) OrderList(ctx context.Context, buyer uint64, cursor OrderPosition, limit int) ([]OrderRow, error) {
	if r.db == nil {
		return nil, ErrDatabaseUnavailable
	}
	query := orderDisplaySQL + "SELECT " + orderColumns + " FROM orders WHERE buyer_id = ?"
	args := []any{buyer}
	if cursor.ID != 0 {
		query += " AND (created_at < ? OR (created_at = ? AND id < ?))"
		args = append(args, cursor.CreatedAt, cursor.CreatedAt, cursor.ID)
	}
	query += " ORDER BY created_at DESC, id DESC LIMIT ?" + orderDisplayJoins + " ORDER BY p.created_at DESC, p.id DESC"
	return scanOrderRows[OrderRow](r.db.WithContext(ctx).Raw(query, append(args, limit)...))
}

func (r *OrderReservation) OrderDetail(ctx context.Context, buyer, id uint64) (OrderRow, error) {
	if r.db == nil {
		return OrderRow{}, ErrDatabaseUnavailable
	}
	query := orderDisplaySQL + "SELECT " + orderColumns + " FROM orders WHERE id = ? AND buyer_id = ?" + orderDisplayJoins
	return scanOrderRow[OrderRow](r.db.WithContext(ctx).Raw(query, id, buyer))
}

func (r *OrderReservation) OrderItems(ctx context.Context, ids []uint64) ([]model.OrderItem, error) {
	return scanOrderRows[model.OrderItem](r.db.WithContext(ctx).Raw(`
		SELECT order_id, seat_id, section_code_snapshot, row_code_snapshot, seat_label_snapshot, unit_price_minor
		FROM order_items WHERE order_id IN ? ORDER BY order_id, seat_id`, ids))
}

func (r *OrderReservation) LifecycleOrder(db *gorm.DB, id, buyer uint64, lock bool) (model.Order, error) {
	query := "SELECT buyer_id, " + orderColumns + " FROM orders WHERE id = ?"
	args := []any{id}
	if buyer != 0 {
		query += " AND buyer_id = ?"
		args = append(args, buyer)
	}
	if lock {
		query += " FOR UPDATE"
	}
	return scanOrderRow[model.Order](db.Raw(query, args...))
}

func (r *OrderReservation) CommittedOrder(ctx context.Context, id, buyer uint64) (model.Order, error) {
	return r.LifecycleOrder(r.db.WithContext(ctx), id, buyer, false)
}

func (r *OrderReservation) LockExpirationCandidate(tx *gorm.DB, id uint64) (model.Order, error) {
	return scanOrderRow[model.Order](tx.Raw("SELECT buyer_id, "+orderColumns+" FROM orders WHERE id = ? FOR UPDATE SKIP LOCKED", id))
}

type OrderSeat struct {
	ShowtimeID uint64
	SeatID     uint64
}

func (r *OrderReservation) OrderSeats(tx *gorm.DB, id uint64) ([]OrderSeat, error) {
	return scanOrderRows[OrderSeat](tx.Raw("SELECT showtime_id, seat_id FROM order_items WHERE order_id = ? ORDER BY seat_id", id))
}

func (r *OrderReservation) OrderAllocations(tx *gorm.DB, id uint64) ([]OrderSeat, error) {
	return scanOrderRows[OrderSeat](tx.Raw("SELECT showtime_id, seat_id FROM seat_allocations WHERE order_id = ? ORDER BY showtime_id, seat_id", id))
}

func (r *OrderReservation) DeleteOrderAllocations(tx *gorm.DB, order model.Order, ids []uint64) (int64, error) {
	result := tx.Exec("DELETE FROM seat_allocations WHERE showtime_id = ? AND seat_id IN ? AND order_id = ?", order.ShowtimeID, ids, order.ID)
	return result.RowsAffected, result.Error
}

func (r *OrderReservation) SetOrderStatus(tx *gorm.DB, id uint64, status string, now time.Time) (int64, error) {
	var result *gorm.DB
	switch status {
	case "PAID":
		result = tx.Exec(`UPDATE orders SET status = 'PAID', paid_at = ?, updated_at = ?
			WHERE id = ? AND status = 'PENDING_PAYMENT' AND expires_at > ?`, now, now, id, now)
	case "EXPIRED":
		result = tx.Exec(`UPDATE orders SET status = 'EXPIRED', closed_at = ?, updated_at = ?
			WHERE id = ? AND status = 'PENDING_PAYMENT' AND expires_at <= ?`, now, now, id, now)
	case "CANCELLED":
		result = tx.Exec(`UPDATE orders SET status = 'CANCELLED', closed_at = ?, updated_at = ?
			WHERE id = ? AND status = 'PENDING_PAYMENT'`, now, now, id)
	default:
		return 0, errors.New("无效的订单目标状态")
	}
	return result.RowsAffected, result.Error
}

func (r *OrderReservation) ScanTime(ctx context.Context) (time.Time, error) {
	if r.db == nil {
		return time.Time{}, ErrDatabaseUnavailable
	}
	return r.Now(r.db.WithContext(ctx))
}

func (r *OrderReservation) ExpirationCandidates(ctx context.Context, cutoff time.Time, after ExpirationCandidate, limit int) ([]ExpirationCandidate, error) {
	query := "SELECT id, expires_at FROM orders WHERE status = 'PENDING_PAYMENT' AND expires_at <= ?"
	args := []any{cutoff}
	if after.ID != 0 {
		query += " AND (expires_at > ? OR (expires_at = ? AND id > ?))"
		args = append(args, after.ExpiresAt, after.ExpiresAt, after.ID)
	}
	query += " ORDER BY expires_at, id LIMIT ?"
	return scanOrderRows[ExpirationCandidate](r.db.WithContext(ctx).Raw(query, append(args, limit)...))
}

func scanOrderRows[T any](query *gorm.DB) ([]T, error) {
	var rows []T
	err := query.Scan(&rows).Error
	return rows, err
}

func scanOrderRow[T any](query *gorm.DB) (T, error) {
	var row T
	result := query.Scan(&row)
	if result.Error == nil && result.RowsAffected == 0 {
		return row, gorm.ErrRecordNotFound
	}
	return row, result.Error
}
