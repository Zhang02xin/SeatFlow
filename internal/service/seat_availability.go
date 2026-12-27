package service

import (
	"context"
	"fmt"
	"time"
)

type SeatAvailability struct {
	ShowtimeID uint64             `json:"showtime_id,string"`
	SnapshotAt time.Time          `json:"snapshot_at"`
	SaleOpen   bool               `json:"sale_open"`
	Currency   string             `json:"currency"`
	Seats      []AvailabilitySeat `json:"seats"`
}

type AvailabilitySeat struct {
	SeatID     uint64 `json:"seat_id,string"`
	Selectable bool   `json:"selectable"`
	PriceMinor uint64 `json:"price_minor,string"`
	*AvailabilityLayout
}

type AvailabilityLayout struct {
	SectionCode       string `json:"section_code"`
	RowCode           string `json:"row_code"`
	SeatLabel         string `json:"seat_label"`
	SegmentNo         uint32 `json:"segment_no"`
	PositionInSegment uint32 `json:"position_in_segment"`
}

func (s *SeatQuery) Availability(ctx context.Context, showtimeID uint64, layout, fresh bool) (SeatAvailability, error) {
	load := func(ctx context.Context) (SeatAvailability, time.Duration, error) {
		return s.loadAvailability(ctx, showtimeID, layout)
	}
	if fresh || s.cache == nil {
		return directQuery(ctx, s.cache, seatMapCache, load)
	}
	return cachedQuery(ctx, s.cache, &s.cache.availability, seatMapCache,
		fmt.Sprintf("sf:v1:seat-availability:%d:%t", showtimeID, layout), load)
}

func (s *SeatQuery) loadAvailability(ctx context.Context, showtimeID uint64, layout bool) (SeatAvailability, time.Duration, error) {
	rows, err := s.repo.Availability(ctx, showtimeID, layout)
	if err != nil {
		return SeatAvailability{}, 0, err
	}
	if len(rows) == 0 {
		return SeatAvailability{}, 0, ErrShowtimeNotFound
	}
	first := rows[0]
	result := SeatAvailability{
		ShowtimeID: first.ShowtimeID, SnapshotAt: first.ObservedAt, Currency: first.Currency, SaleOpen: first.SaleOpen,
		Seats: make([]AvailabilitySeat, 0, len(rows)),
	}
	for _, row := range rows {
		if row.SeatID == nil {
			continue
		}
		if row.PriceMinor == nil || row.Selectable == nil {
			return SeatAvailability{}, 0, fmt.Errorf("场次 %d 座位 %d 的库存不完整", showtimeID, *row.SeatID)
		}
		seat := AvailabilitySeat{SeatID: *row.SeatID, PriceMinor: *row.PriceMinor, Selectable: *row.Selectable}
		if layout {
			if row.SectionCode == nil || row.RowCode == nil || row.SeatLabel == nil || row.SegmentNo == nil || row.PositionInSegment == nil {
				return SeatAvailability{}, 0, fmt.Errorf("场次 %d 座位 %d 的布局不完整", showtimeID, *row.SeatID)
			}
			seat.AvailabilityLayout = &AvailabilityLayout{
				SectionCode: *row.SectionCode, RowCode: *row.RowCode, SeatLabel: *row.SeatLabel,
				SegmentNo: *row.SegmentNo, PositionInSegment: *row.PositionInSegment,
			}
		}
		result.Seats = append(result.Seats, seat)
	}
	ttl := saleWindowTTL(ttlWithJitter(seatMapTTL), first.ShowtimeStatus, first.SalesOpenAt, first.SalesCloseAt, first.ObservedAt)
	return result, ttl, nil
}
