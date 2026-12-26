package repository

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
)

var ErrDatabaseUnavailable = errors.New("查询数据库暂不可用")

const eventsSQL = `SELECT id, title FROM events WHERE id > ? ORDER BY id LIMIT ?`

const showtimesSQL = `
SELECT s.id, s.starts_at, s.status, s.sales_open_at, s.sales_close_at,
       v.id AS venue_id, v.name AS venue_name, v.time_zone, UTC_TIMESTAMP(6) AS observed_at
FROM events e
LEFT JOIN showtimes s ON s.event_id = e.id AND s.status IN ('ON_SALE', 'CLOSED')
LEFT JOIN venues v ON v.id = s.venue_id
WHERE e.id = ?
ORDER BY s.starts_at, s.id`

const showtimeSQL = `
SELECT s.id, s.event_id, s.starts_at, s.ends_at, s.sales_open_at, s.sales_close_at,
       s.status, s.currency, v.id AS venue_id, v.name AS venue_name, v.time_zone,
       UTC_TIMESTAMP(6) AS observed_at
FROM showtimes s JOIN venues v ON v.id = s.venue_id
WHERE s.id = ? AND s.status IN ('ON_SALE', 'CLOSED')`

const seatMapSQL = `
SELECT s.id AS showtime_id, s.status AS showtime_status, s.sales_open_at, s.sales_close_at,
       s.currency, UTC_TIMESTAMP(6) AS observed_at, ss.seat_id, ss.sale_enabled, ss.price_minor,
       vs.section_code, vs.row_code, vs.seat_label, vs.segment_no, vs.position_in_segment,
       a.order_id IS NOT NULL AS has_allocation, o.status AS order_status
FROM showtimes s
LEFT JOIN show_seats ss ON ss.showtime_id = s.id
LEFT JOIN venue_seats vs ON vs.id = ss.seat_id AND vs.venue_id = ss.venue_id
LEFT JOIN seat_allocations a ON a.showtime_id = ss.showtime_id AND a.seat_id = ss.seat_id
LEFT JOIN orders o ON o.id = a.order_id AND o.showtime_id = a.showtime_id
WHERE s.id = ? AND s.status IN ('ON_SALE', 'CLOSED')
ORDER BY vs.section_code, vs.row_code, vs.segment_no, vs.position_in_segment, ss.seat_id`

type EventRow struct {
	ID    uint64
	Title string
}

type ShowtimeRow struct {
	ID           *uint64
	StartsAt     *time.Time
	Status       *string
	SalesOpenAt  *time.Time
	SalesCloseAt *time.Time
	VenueID      *uint64
	VenueName    *string
	TimeZone     *string
	ObservedAt   time.Time
}

type ShowtimeDetailRow struct {
	ID           uint64
	EventID      uint64
	VenueID      uint64
	VenueName    string
	TimeZone     string
	StartsAt     time.Time
	EndsAt       time.Time
	SalesOpenAt  time.Time
	SalesCloseAt time.Time
	Status       string
	Currency     string
	ObservedAt   time.Time
}

type SeatMapRow struct {
	ShowtimeID        uint64
	ShowtimeStatus    string
	SalesOpenAt       time.Time
	SalesCloseAt      time.Time
	Currency          string
	ObservedAt        time.Time
	SeatID            *uint64
	SaleEnabled       *bool
	PriceMinor        *uint64
	SectionCode       *string
	RowCode           *string
	SeatLabel         *string
	SegmentNo         *uint32
	PositionInSegment *uint32
	HasAllocation     bool
	OrderStatus       *string
}

type SeatQuery struct {
	db *gorm.DB
}

func NewSeatQuery(db *gorm.DB) *SeatQuery {
	return &SeatQuery{db: db}
}

func (r *SeatQuery) Events(ctx context.Context, afterID uint64, count int) ([]EventRow, error) {
	var rows []EventRow
	_, err := r.scan(ctx, &rows, eventsSQL, afterID, count)
	return rows, err
}

func (r *SeatQuery) Showtimes(ctx context.Context, eventID uint64) ([]ShowtimeRow, error) {
	var rows []ShowtimeRow
	_, err := r.scan(ctx, &rows, showtimesSQL, eventID)
	return rows, err
}

func (r *SeatQuery) Showtime(ctx context.Context, showtimeID uint64) (*ShowtimeDetailRow, error) {
	var row ShowtimeDetailRow
	count, err := r.scan(ctx, &row, showtimeSQL, showtimeID)
	if err != nil || count == 0 {
		return nil, err
	}
	return &row, nil
}

func (r *SeatQuery) Seats(ctx context.Context, showtimeID uint64) ([]SeatMapRow, error) {
	var rows []SeatMapRow
	_, err := r.scan(ctx, &rows, seatMapSQL, showtimeID)
	return rows, err
}

func (r *SeatQuery) scan(ctx context.Context, dest any, query string, args ...any) (int64, error) {
	if r.db == nil {
		return 0, ErrDatabaseUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	result := r.db.WithContext(ctx).Raw(query, args...).Scan(dest)
	if result.Error != nil && databaseUnavailable(result.Error) {
		return 0, fmt.Errorf("%w: %w", ErrDatabaseUnavailable, result.Error)
	}
	return result.RowsAffected, result.Error
}

func databaseUnavailable(err error) bool {
	var networkError net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, driver.ErrBadConn) ||
		errors.Is(err, sql.ErrConnDone) || errors.Is(err, mysqldriver.ErrInvalidConn) || errors.As(err, &networkError) {
		return true
	}
	var mysqlError *mysqldriver.MySQLError
	if errors.As(err, &mysqlError) {
		switch mysqlError.Number {
		case 1040, 1053, 1203, 3024: // 连接过载、关闭或查询超时
			return true
		}
	}
	return false
}
