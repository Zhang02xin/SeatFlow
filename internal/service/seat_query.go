package service

import (
	"context"
	"errors"
	"fmt"
	"time"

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
	ID       uint64    `json:"id,string"`
	StartsAt time.Time `json:"starts_at"`
	Status   string    `json:"status"`
	Venue    Venue     `json:"venue"`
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

type Seat struct {
	ID                uint64 `json:"seat_id,string"`
	SectionCode       string `json:"section_code"`
	RowCode           string `json:"row_code"`
	Label             string `json:"seat_label"`
	SegmentNo         uint32 `json:"segment_no"`
	PositionInSegment uint32 `json:"position_in_segment"`
	PriceMinor        uint64 `json:"price_minor,string"`
	Status            string `json:"status"`
	Selectable        bool   `json:"selectable"`
}

type SeatMap struct {
	ShowtimeID uint64    `json:"showtime_id,string"`
	SnapshotAt time.Time `json:"snapshot_at"`
	SaleOpen   bool      `json:"sale_open"`
	Currency   string    `json:"currency"`
	Seats      []Seat    `json:"seats"`
}

type SeatQuery struct {
	repo *repository.SeatQuery
}

func NewSeatQuery(repo *repository.SeatQuery) *SeatQuery {
	return &SeatQuery{repo: repo}
}

func (s *SeatQuery) Events(ctx context.Context, afterID uint64, limit int) (EventPage, error) {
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
	rows, err := s.repo.Showtimes(ctx, eventID)
	if err != nil {
		return ShowtimeList{}, err
	}
	if len(rows) == 0 {
		return ShowtimeList{}, ErrEventNotFound
	}
	list := ShowtimeList{Items: make([]ShowtimeSummary, 0, len(rows))}
	for _, row := range rows {
		if row.ID == nil {
			continue
		}
		if row.StartsAt == nil || row.Status == nil || row.VenueID == nil || row.VenueName == nil || row.TimeZone == nil {
			return ShowtimeList{}, fmt.Errorf("场次 %d 的公开信息不完整", *row.ID)
		}
		list.Items = append(list.Items, ShowtimeSummary{
			ID: *row.ID, StartsAt: *row.StartsAt, Status: *row.Status,
			Venue: Venue{ID: *row.VenueID, Name: *row.VenueName, TimeZone: *row.TimeZone},
		})
	}
	return list, nil
}

func (s *SeatQuery) Showtime(ctx context.Context, showtimeID uint64) (ShowtimeDetail, error) {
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
	rows, err := s.repo.Seats(ctx, showtimeID)
	if err != nil {
		return SeatMap{}, err
	}
	if len(rows) == 0 {
		return SeatMap{}, ErrShowtimeNotFound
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
			return SeatMap{}, fmt.Errorf("场次 %d 座位 %d 的库存或布局不完整", showtimeID, *row.SeatID)
		}
		status, err := seatStatus(*row.SaleEnabled, row.HasAllocation, row.OrderStatus)
		if err != nil {
			return SeatMap{}, fmt.Errorf("场次 %d 座位 %d: %w", showtimeID, *row.SeatID, err)
		}
		result.Seats = append(result.Seats, Seat{
			ID: *row.SeatID, SectionCode: *row.SectionCode, RowCode: *row.RowCode, Label: *row.SeatLabel,
			SegmentNo: *row.SegmentNo, PositionInSegment: *row.PositionInSegment, PriceMinor: *row.PriceMinor,
			Status: status, Selectable: status == "AVAILABLE" && result.SaleOpen,
		})
	}
	return result, nil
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
