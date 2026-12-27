package repository

import (
	"context"
	"time"
)

const availabilitySaleOpen = `(s.status = 'ON_SALE' AND s.sales_open_at <= UTC_TIMESTAMP(6)
         AND UTC_TIMESTAMP(6) < s.sales_close_at)`

const availabilityColumns = `
SELECT s.id AS showtime_id, s.status AS showtime_status, s.sales_open_at, s.sales_close_at,
       s.currency, UTC_TIMESTAMP(6) AS observed_at, ss.seat_id, ss.price_minor,
       ` + availabilitySaleOpen + ` AS sale_open,
       (` + availabilitySaleOpen + ` AND ss.sale_enabled AND a.seat_id IS NULL) AS selectable`

const availabilityInventory = `
FROM showtimes s
LEFT JOIN show_seats ss ON ss.showtime_id = s.id
LEFT JOIN seat_allocations a ON a.showtime_id = ss.showtime_id AND a.seat_id = ss.seat_id`

const availabilityVisible = `
WHERE s.id = ? AND s.status IN ('ON_SALE', 'CLOSED')`

const seatAvailabilitySQL = availabilityColumns + availabilityInventory + availabilityVisible

const seatAvailabilityLayoutSQL = availabilityColumns + `,
       vs.section_code, vs.row_code, vs.seat_label, vs.segment_no, vs.position_in_segment` +
	availabilityInventory + `
LEFT JOIN venue_seats vs ON vs.id = ss.seat_id AND vs.venue_id = ss.venue_id` +
	availabilityVisible + `
ORDER BY vs.section_code, vs.row_code, vs.segment_no, vs.position_in_segment, ss.seat_id`

type SeatAvailabilityRow struct {
	ShowtimeID        uint64
	ShowtimeStatus    string
	SalesOpenAt       time.Time
	SalesCloseAt      time.Time
	Currency          string
	ObservedAt        time.Time
	SaleOpen          bool
	SeatID            *uint64
	PriceMinor        *uint64
	Selectable        *bool
	SectionCode       *string
	RowCode           *string
	SeatLabel         *string
	SegmentNo         *uint32
	PositionInSegment *uint32
}

func (r *SeatQuery) Availability(ctx context.Context, showtimeID uint64, layout bool) ([]SeatAvailabilityRow, error) {
	query := seatAvailabilitySQL
	if layout {
		query = seatAvailabilityLayoutSQL
	}
	var rows []SeatAvailabilityRow
	_, err := r.scan(ctx, &rows, query, showtimeID)
	return rows, err
}
