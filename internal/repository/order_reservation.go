package repository

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/admission"
	"github.com/Zhang02xin/SeatFlow/internal/model"
	mysqldriver "github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type OrderReservation struct {
	db *gorm.DB
}

func NewOrderReservation(db *gorm.DB) *OrderReservation {
	if db != nil {
		// 唯一键错误及插入语句可能包含请求键，统一由服务层记录安全字段。
		db = db.Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent), SkipDefaultTransaction: true})
	}
	return &OrderReservation{db: db}
}

func (r *OrderReservation) Find(ctx context.Context, buyerID uint64, key []byte) (*model.Order, error) {
	if r.db == nil {
		return nil, ErrDatabaseUnavailable
	}
	var order model.Order
	result := r.db.WithContext(ctx).Select("id", "showtime_id", "request_hash", "status", "seat_count", "total_minor", "currency", "created_at", "expires_at").Where("buyer_id = ? AND request_key = ?", buyerID, key).Take(&order)
	if errors.Is(result.Error, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &order, result.Error
}

func (r *OrderReservation) Items(ctx context.Context, orderID uint64) ([]model.OrderItem, error) {
	var items []model.OrderItem
	err := r.db.WithContext(ctx).Select("seat_id", "section_code_snapshot", "row_code_snapshot", "seat_label_snapshot", "unit_price_minor").Where("order_id = ?", orderID).Order("seat_id ASC").Find(&items).Error
	return items, err
}

func (r *OrderReservation) Begin(ctx context.Context, gate *admission.Gate) (*gorm.DB, func(), error) {
	if r.db == nil {
		return nil, nil, ErrDatabaseUnavailable
	}
	pool, err := r.db.DB()
	if err != nil {
		return nil, nil, err
	}
	permit, err := gate.Acquire(ctx)
	if err != nil {
		return nil, nil, err
	}
	borrow := ctx
	if gate != nil {
		var cancel context.CancelFunc
		borrow, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
	}
	conn, err := pool.Conn(borrow)
	if err != nil {
		permit()
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return nil, nil, admission.ErrBusy
		}
		return nil, nil, err
	}
	release := func() {
		// Close 等待该连接上的事务结束，包括 database/sql 发起的自动回滚。
		_ = conn.Close()
		permit()
	}
	db := r.db.WithContext(ctx)
	db.Statement.ConnPool = conn
	tx := db.Begin(&sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if tx.Error != nil {
		release()
		return nil, nil, tx.Error
	}
	return tx, release, nil
}

func (r *OrderReservation) LockShowtime(tx *gorm.DB, id uint64) (model.Showtime, error) {
	var show model.Showtime
	result := tx.Raw("SELECT id, status, starts_at, sales_open_at, sales_close_at, currency FROM showtimes WHERE id = ? FOR SHARE", id).Scan(&show)
	if result.Error == nil && result.RowsAffected == 0 {
		return show, gorm.ErrRecordNotFound
	}
	return show, result.Error
}

func (r *OrderReservation) Now(tx *gorm.DB) (time.Time, error) {
	var now time.Time
	err := tx.Raw("SELECT UTC_TIMESTAMP(6)").Row().Scan(&now)
	return now.UTC(), err
}

func (r *OrderReservation) InsertOrder(tx *gorm.DB, order *model.Order) (int64, error) {
	result := tx.Create(order)
	return result.RowsAffected, result.Error
}

func (r *OrderReservation) LockSeatForShare(tx *gorm.DB, showtimeID, seatID uint64) (model.ShowSeat, error) {
	var seat model.ShowSeat
	result := tx.Raw("SELECT seat_id, venue_id, sale_enabled, price_minor FROM show_seats WHERE showtime_id = ? AND seat_id = ? FOR SHARE", showtimeID, seatID).Scan(&seat)
	if result.Error == nil && result.RowsAffected == 0 {
		return seat, gorm.ErrRecordNotFound
	}
	return seat, result.Error
}

func (r *OrderReservation) SeatLabels(tx *gorm.DB, venueID uint64, seatIDs []uint64) (map[uint64]model.VenueSeat, error) {
	var seats []model.VenueSeat
	err := tx.Select("id", "section_code", "row_code", "seat_label").
		Where("venue_id = ? AND id IN ?", venueID, seatIDs).Find(&seats).Error
	labels := make(map[uint64]model.VenueSeat, len(seats))
	for _, seat := range seats {
		labels[seat.ID] = seat
	}
	return labels, err
}

func (r *OrderReservation) UpdateOrder(tx *gorm.DB, order model.Order) (int64, error) {
	result := tx.Exec("UPDATE orders SET total_minor = ?, created_at = ?, updated_at = ?, expires_at = ? WHERE id = ? AND status = 'PENDING_PAYMENT'",
		order.TotalMinor, order.CreatedAt, order.UpdatedAt, order.ExpiresAt, order.ID)
	return result.RowsAffected, result.Error
}

func (r *OrderReservation) InsertItems(tx *gorm.DB, items []model.OrderItem) (int64, error) {
	result := tx.Create(&items)
	return result.RowsAffected, result.Error
}

func (r *OrderReservation) InsertAllocations(tx *gorm.DB, allocations []model.SeatAllocation) (int64, error) {
	result := tx.Create(&allocations)
	return result.RowsAffected, result.Error
}

func ReservationMySQLNumber(err error) uint16 {
	var serverError *mysqldriver.MySQLError
	if errors.As(err, &serverError) {
		return serverError.Number
	}
	return 0
}

func IsRequestKeyConflict(err error) bool {
	var serverError *mysqldriver.MySQLError
	if !errors.As(err, &serverError) || serverError.Number != 1062 {
		return false
	}
	// MySQL 8.4 可在索引名之前加表名。只检查错误末尾的索引名。
	return strings.HasSuffix(serverError.Message, "'uq_orders_buyer_request_key'") ||
		strings.HasSuffix(serverError.Message, ".uq_orders_buyer_request_key'")
}

func ReservationUnavailable(err error) bool {
	return errors.Is(err, ErrDatabaseUnavailable) || errors.Is(err, context.Canceled) || databaseUnavailable(err)
}
