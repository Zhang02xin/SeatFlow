package model

import (
	"errors"
	"regexp"
	"time"
)

var eventIDPattern = regexp.MustCompile("^[A-Z2-7]{26}$")

type TerminalEvent struct {
	EventID    string    `json:"event_id"`
	Version    uint16    `json:"version"`
	OrderID    uint64    `json:"order_id,string"`
	BuyerID    uint64    `json:"buyer_id,string"`
	ShowtimeID uint64    `json:"showtime_id,string"`
	Status     string    `json:"status"`
	OccurredAt time.Time `json:"occurred_at"`
}

func (e TerminalEvent) Validate() error {
	if !eventIDPattern.MatchString(e.EventID) || e.Version != 1 || e.OrderID == 0 ||
		e.BuyerID == 0 || e.ShowtimeID == 0 || e.OccurredAt.IsZero() {
		return errors.New("订单事件版本或标识无效")
	}
	switch e.Status {
	case "PAID", "CANCELLED", "EXPIRED":
		return nil
	default:
		return errors.New("非订单终态事件")
	}
}

type Notification struct {
	ID         uint64    `json:"id,string"`
	EventID    string    `json:"event_id"`
	OrderID    uint64    `json:"order_id,string"`
	Status     string    `json:"status"`
	OccurredAt time.Time `json:"occurred_at"`
}
