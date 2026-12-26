package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/recommendation"
	"github.com/Zhang02xin/SeatFlow/internal/repository"
)

var (
	ErrEventNotFound    = errors.New("演出不存在")
	ErrShowtimeNotFound = errors.New("场次不存在")
)

type Event struct {
	ID    uint64 `json:"id,string"`
	Title string `json:"title"`
}

type EventPage struct {
	Items       []Event `json:"items"`
	NextAfterID *uint64 `json:"next_after_id,string"`
}

type Venue struct {
	ID       uint64 `json:"id,string"`
	Name     string `json:"name"`
	TimeZone string `json:"time_zone"`
}

type ShowtimeSummary struct {
	ID          uint64    `json:"id,string"`
	StartsAt    time.Time `json:"starts_at"`
	Status      string    `json:"status"`
	Venue       Venue     `json:"venue"`
	SalesOpenAt time.Time `json:"sales_open_at"`
	SaleOpen    bool      `json:"sale_open"`
	SaleState   string    `json:"sale_state"`
}

type ShowtimeList struct {
	Items []ShowtimeSummary `json:"items"`
}

type ShowtimeDetail struct {
	ID           uint64    `json:"id,string"`
	EventID      uint64    `json:"event_id,string"`
	Venue        Venue     `json:"venue"`
	StartsAt     time.Time `json:"starts_at"`
	EndsAt       time.Time `json:"ends_at"`
	SalesOpenAt  time.Time `json:"sales_open_at"`
	SalesCloseAt time.Time `json:"sales_close_at"`
	Status       string    `json:"status"`
	SaleOpen     bool      `json:"sale_open"`
	Currency     string    `json:"currency"`
}

type Seat = recommendation.Seat

type SeatMap struct {
	ShowtimeID uint64    `json:"showtime_id,string"`
	SnapshotAt time.Time `json:"snapshot_at"`
	SaleOpen   bool      `json:"sale_open"`
	Currency   string    `json:"currency"`
	Seats      []Seat    `json:"seats"`
}

type SeatQuery struct {
	repo  *repository.SeatQuery
	cache *queryCache
}

func NewSeatQuery(repo *repository.SeatQuery) *SeatQuery {
	return &SeatQuery{repo: repo}
}

func (s *SeatQuery) Events(ctx context.Context, afterID uint64, limit int) (EventPage, error) {
	load := func(ctx context.Context) (EventPage, time.Duration, error) {
		value, err := s.loadEvents(ctx, afterID, limit)
		return value, ttlWithJitter(catalogTTL), err
	}
	if s.cache == nil || afterID != 0 || (limit != 20 && limit != 3) {
		return directQuery(ctx, s.cache, eventCache, load)
	}
	return cachedQuery(ctx, s.cache, &s.cache.events, eventCache, fmt.Sprintf("sf:v1:catalog:events:first:%d", limit), load)
}

func (s *SeatQuery) loadEvents(ctx context.Context, afterID uint64, limit int) (EventPage, error) {
	rows, err := s.repo.Events(ctx, afterID, limit+1)
	if err != nil {
		return EventPage{}, err
	}
	page := EventPage{}
	if len(rows) > limit {
		page.NextAfterID = &rows[limit-1].ID
		rows = rows[:limit]
	}
	page.Items = make([]Event, 0, len(rows))
	for _, row := range rows {
		page.Items = append(page.Items, Event(row))
	}
	return page, nil
}

func (s *SeatQuery) Showtimes(ctx context.Context, eventID uint64) (ShowtimeList, error) {
	load := func(ctx context.Context) (ShowtimeList, time.Duration, error) {
		return s.loadShowtimes(ctx, eventID)
	}
	if s.cache == nil {
		return directQuery(ctx, nil, showtimeListCache, load)
	}
	return cachedQuery(ctx, s.cache, &s.cache.showtimes, showtimeListCache,
		fmt.Sprintf("sf:v2:catalog:event:%d:showtimes", eventID), load)
}

func (s *SeatQuery) loadShowtimes(ctx context.Context, eventID uint64) (ShowtimeList, time.Duration, error) {
	rows, err := s.repo.Showtimes(ctx, eventID)
	if err != nil {
		return ShowtimeList{}, 0, err
	}
	if len(rows) == 0 {
		return ShowtimeList{}, 0, ErrEventNotFound
	}
	list := ShowtimeList{Items: make([]ShowtimeSummary, 0, len(rows))}
	ttl := ttlWithJitter(catalogTTL)
	for _, row := range rows {
		if row.ID == nil {
			continue
		}
		if row.StartsAt == nil || row.Status == nil || row.VenueID == nil || row.VenueName == nil ||
			row.TimeZone == nil || row.SalesOpenAt == nil || row.SalesCloseAt == nil {
			return ShowtimeList{}, 0, fmt.Errorf("场次 %d 的公开信息不完整", *row.ID)
		}
		status, openAt, closeAt := *row.Status, *row.SalesOpenAt, *row.SalesCloseAt
		ttl = saleWindowTTL(ttl, status, openAt, closeAt, row.ObservedAt)
		open := saleOpen(status, openAt, closeAt, row.ObservedAt)
		state := "CLOSED"
		switch {
		case open:
			state = "ON_SALE"
		case status == "ON_SALE" && row.ObservedAt.Before(openAt):
			state = "UPCOMING"
		}
		list.Items = append(list.Items, ShowtimeSummary{
			ID: *row.ID, StartsAt: *row.StartsAt, Status: status,
			Venue:       Venue{ID: *row.VenueID, Name: *row.VenueName, TimeZone: *row.TimeZone},
			SalesOpenAt: openAt, SaleOpen: open, SaleState: state,
		})
	}
	return list, ttl, nil
}

func (s *SeatQuery) Showtime(ctx context.Context, showtimeID uint64) (ShowtimeDetail, error) {
	return directQuery(ctx, s.cache, showtimeDetailQuery, func(ctx context.Context) (ShowtimeDetail, time.Duration, error) {
		value, err := s.loadShowtime(ctx, showtimeID)
		return value, 0, err
	})
}

func (s *SeatQuery) loadShowtime(ctx context.Context, showtimeID uint64) (ShowtimeDetail, error) {
	row, err := s.repo.Showtime(ctx, showtimeID)
	if err != nil {
		return ShowtimeDetail{}, err
	}
	if row == nil {
		return ShowtimeDetail{}, ErrShowtimeNotFound
	}
	return ShowtimeDetail{
		ID: row.ID, EventID: row.EventID, Status: row.Status, Currency: row.Currency,
		Venue:    Venue{ID: row.VenueID, Name: row.VenueName, TimeZone: row.TimeZone},
		StartsAt: row.StartsAt, EndsAt: row.EndsAt, SalesOpenAt: row.SalesOpenAt, SalesCloseAt: row.SalesCloseAt,
		SaleOpen: saleOpen(row.Status, row.SalesOpenAt, row.SalesCloseAt, row.ObservedAt),
	}, nil
}

func (s *SeatQuery) Seats(ctx context.Context, showtimeID uint64) (SeatMap, error) {
	if s.cache == nil {
		return s.FreshSeats(ctx, showtimeID)
	}
	return cachedQuery(ctx, s.cache, &s.cache.seats, seatMapCache, fmt.Sprintf("sf:v1:seatmap:%d", showtimeID),
		func(ctx context.Context) (SeatMap, time.Duration, error) { return s.loadSeats(ctx, showtimeID) })
}

func (s *SeatQuery) FreshSeats(ctx context.Context, showtimeID uint64) (SeatMap, error) {
	return directQuery(ctx, s.cache, seatMapCache,
		func(ctx context.Context) (SeatMap, time.Duration, error) { return s.loadSeats(ctx, showtimeID) })
}

func (s *SeatQuery) loadSeats(ctx context.Context, showtimeID uint64) (SeatMap, time.Duration, error) {
	rows, err := s.repo.Seats(ctx, showtimeID)
	if err != nil {
		return SeatMap{}, 0, err
	}
	if len(rows) == 0 {
		return SeatMap{}, 0, ErrShowtimeNotFound
	}
	first := rows[0]
	result := SeatMap{
		ShowtimeID: first.ShowtimeID, SnapshotAt: first.ObservedAt, Currency: first.Currency,
		SaleOpen: saleOpen(first.ShowtimeStatus, first.SalesOpenAt, first.SalesCloseAt, first.ObservedAt),
		Seats:    make([]Seat, 0, len(rows)),
	}
	for _, row := range rows {
		if row.SeatID == nil {
			continue
		}
		if row.SaleEnabled == nil || row.PriceMinor == nil || row.SectionCode == nil || row.RowCode == nil ||
			row.SeatLabel == nil || row.SegmentNo == nil || row.PositionInSegment == nil {
			return SeatMap{}, 0, fmt.Errorf("场次 %d 座位 %d 的库存或布局不完整", showtimeID, *row.SeatID)
		}
		status, err := seatStatus(*row.SaleEnabled, row.HasAllocation, row.OrderStatus)
		if err != nil {
			return SeatMap{}, 0, fmt.Errorf("场次 %d 座位 %d: %w", showtimeID, *row.SeatID, err)
		}
		result.Seats = append(result.Seats, Seat{
			ID: *row.SeatID, SectionCode: *row.SectionCode, RowCode: *row.RowCode, Label: *row.SeatLabel,
			SegmentNo: *row.SegmentNo, PositionInSegment: *row.PositionInSegment, PriceMinor: *row.PriceMinor,
			Status: status, Selectable: status == "AVAILABLE" && result.SaleOpen,
		})
	}
	ttl := saleWindowTTL(ttlWithJitter(seatMapTTL), first.ShowtimeStatus, first.SalesOpenAt, first.SalesCloseAt, first.ObservedAt)
	return result, ttl, nil
}

func saleWindowTTL(ttl time.Duration, status string, opens, closes, observed time.Time) time.Duration {
	if status == "ON_SALE" {
		if observed.Before(opens) {
			return min(ttl, opens.Sub(observed))
		}
		if observed.Before(closes) {
			return min(ttl, closes.Sub(observed))
		}
	}
	return ttl
}

func saleOpen(status string, openAt, closeAt, observedAt time.Time) bool {
	return status == "ON_SALE" && !observedAt.Before(openAt) && observedAt.Before(closeAt)
}

func seatStatus(enabled, hasAllocation bool, orderStatus *string) (string, error) {
	if hasAllocation {
		if orderStatus == nil {
			return "", errors.New("当前占用缺少关联订单")
		}
		switch *orderStatus {
		case "PAID":
			return "SOLD", nil
		case "PENDING_PAYMENT":
			// 释放事务提交前，占用仍有效。
			return "HELD", nil
		default:
			return "", fmt.Errorf("当前占用关联了状态为 %q 的订单", *orderStatus)
		}
	}
	if !enabled {
		return "DISABLED", nil
	}
	return "AVAILABLE", nil
}
