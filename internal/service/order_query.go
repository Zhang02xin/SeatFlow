package service

import (
	"context"
	"errors"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"gorm.io/gorm"
)

type OrderEvent struct {
	ID    uint64 `json:"id,string"`
	Title string `json:"title"`
}

type OrderShowtime struct {
	ID       uint64    `json:"id,string"`
	StartsAt time.Time `json:"starts_at"`
	EndsAt   time.Time `json:"ends_at"`
}

type OrderView struct {
	OrderState
	SeatCount  uint32            `json:"seat_count"`
	TotalMinor uint64            `json:"total_minor,string"`
	Currency   string            `json:"currency"`
	Event      OrderEvent        `json:"event"`
	Showtime   OrderShowtime     `json:"showtime"`
	Venue      Venue             `json:"venue"`
	CreatedAt  time.Time         `json:"created_at"`
	Items      []ReservationItem `json:"items"`
}

func (s *OrderReservation) ListOrders(ctx context.Context, buyer uint64, after repository.OrderPosition, limit int) ([]OrderView, bool, error) {
	if buyer == 0 || limit < 1 || limit > 50 {
		return nil, false, ErrInvalidReservation
	}
	release, err := s.budget.Read.Acquire(ctx)
	if err != nil {
		return nil, false, orderReadError(err)
	}
	defer release()
	rows, err := s.repo.OrderList(ctx, buyer, after, limit+1)
	if err != nil {
		return nil, false, orderReadError(err)
	}
	more := len(rows) > limit
	if more {
		rows = rows[:limit]
	}
	views, err := s.orderViews(ctx, rows)
	return views, more, orderReadError(err)
}

func (s *OrderReservation) GetOrder(ctx context.Context, buyer, id uint64) (OrderView, error) {
	if buyer == 0 || id == 0 {
		return OrderView{}, ErrInvalidReservation
	}
	release, err := s.budget.Read.Acquire(ctx)
	if err != nil {
		return OrderView{}, orderReadError(err)
	}
	defer release()
	row, err := s.repo.OrderDetail(ctx, buyer, id)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return OrderView{}, ErrOrderNotFound
	}
	if err != nil {
		return OrderView{}, orderReadError(err)
	}
	views, err := s.orderViews(ctx, []repository.OrderRow{row})
	if err != nil {
		return OrderView{}, orderReadError(err)
	}
	return views[0], nil
}

func (s *OrderReservation) orderViews(ctx context.Context, rows []repository.OrderRow) ([]OrderView, error) {
	views := make([]OrderView, 0, len(rows))
	if len(rows) == 0 {
		return views, nil
	}
	ids := make([]uint64, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	items, err := s.repo.OrderItems(ctx, ids)
	if err != nil {
		return nil, err
	}
	byOrder := make(map[uint64][]ReservationItem, len(rows))
	for _, item := range items {
		byOrder[item.OrderID] = append(byOrder[item.OrderID], reservationItem(item))
	}
	for _, row := range rows {
		if len(byOrder[row.ID]) == 0 || len(byOrder[row.ID]) != int(row.SeatCount) {
			return nil, errors.New("订单明细数与座位数不匹配")
		}
		views = append(views, OrderView{
			OrderState: orderState(row.Order), SeatCount: row.SeatCount, TotalMinor: row.TotalMinor,
			Currency: row.Currency, Event: OrderEvent{row.EventID, row.EventTitle},
			Showtime:  OrderShowtime{row.ShowtimeID, row.StartsAt.UTC(), row.EndsAt.UTC()},
			Venue:     Venue{ID: row.VenueID, Name: row.VenueName, TimeZone: row.TimeZone},
			CreatedAt: row.CreatedAt.UTC(), Items: byOrder[row.ID],
		})
	}
	return views, nil
}

func orderReadError(err error) error {
	if repository.ReservationUnavailable(err) {
		return repository.ErrDatabaseUnavailable
	}
	return err
}
