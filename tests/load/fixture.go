package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strconv"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/model"
	"gorm.io/gorm"
)

const (
	physicalSeats     = 720
	sellableSeats     = 680
	catalogShows      = 8
	fixedShowsPerWave = 7 // 三个突发场次和四个周转场次
)

type fixture struct {
	Shows               int
	Seats               int
	StockRows           int
	Events              int
	Buyers              int
	HistoricalCancelled int
	HistoricalExpired   int
	HistoricalPaid      int
	InitialPending      int
	DisabledStock       int
}

func seedCatalog(ctx context.Context, db *gorm.DB, cfg options) (fixture, error) {
	db = db.WithContext(ctx)
	var now time.Time
	if err := db.Raw("SELECT UTC_TIMESTAMP(6)").Row().Scan(&now); err != nil {
		return fixture{}, err
	}
	waves := len(cfg.VUs) * cfg.Rounds
	if cfg.Protection {
		waves = 3
	}
	n := catalogShows + (fixedShowsPerWave+cfg.PayShows)*waves + 1
	if err := db.Transaction(func(tx *gorm.DB) error {
		events := []model.Event{}
		for i, title := range []string{"星海交响夜", "城市爵士节", "剧场双幕", "山谷音乐会"} {
			events = append(events, model.Event{ID: uint64(i + 1), Title: title, CreatedAt: now, UpdatedAt: now})
		}
		if err := tx.Create(&events).Error; err != nil {
			return err
		}
		if err := tx.Create(&model.Venue{ID: 1, Name: "基线剧场", TimeZone: "Asia/Shanghai", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
			return err
		}
		seats := make([]model.VenueSeat, 0, physicalSeats)
		for i := range physicalSeats {
			seats = append(seats, model.VenueSeat{ID: uint64(i + 1), VenueID: 1, SectionCode: string(rune('A' + i/240)),
				RowCode: fmt.Sprintf("%02d", i%240/20+1), SeatLabel: fmt.Sprintf("%02d", i%20+1),
				SegmentNo: uint32(i%20/10 + 1), PositionInSegment: uint32(i%10 + 1), CreatedAt: now})
		}
		if err := tx.CreateInBatches(&seats, 500).Error; err != nil {
			return err
		}
		shows := make([]model.Showtime, 0, n)
		var stock []model.ShowSeat
		for i := range n {
			start := now.Add(time.Duration(48+i) * time.Hour)
			status := "ON_SALE"
			if i == 6 {
				status = "CLOSED"
			}
			if i == 7 {
				status = "DRAFT"
			}
			shows = append(shows, model.Showtime{ID: uint64(i + 1), EventID: uint64(i/2%4 + 1), VenueID: 1,
				Status: status, StartsAt: start, EndsAt: start.Add(2 * time.Hour), SalesOpenAt: now.Add(-time.Hour),
				SalesCloseAt: start.Add(-time.Hour), Currency: "CNY", CreatedAt: now, UpdatedAt: now})
			for _, seat := range seats {
				stock = append(stock, model.ShowSeat{ShowtimeID: uint64(i + 1), SeatID: seat.ID, VenueID: 1,
					SaleEnabled: seat.ID <= sellableSeats, PriceMinor: ticketPrice(seat.ID), CreatedAt: now, UpdatedAt: now})
			}
		}
		if err := tx.CreateInBatches(&shows, 100).Error; err != nil {
			return err
		}
		if err := tx.CreateInBatches(&stock, 500).Error; err != nil {
			return err
		}

		old := make([]model.Order, 0, cfg.History+72)
		for i := range cfg.History {
			created := now.Add(-time.Duration(i%45+1) * 24 * time.Hour)
			status := "CANCELLED"
			if i%5 >= 3 {
				status = "EXPIRED"
			}
			o := seedOrder(0, uint64(i%6+1), uint64(i%1200+1), "seed-history-"+strconv.Itoa(i), status, created, created.Add(5*time.Minute), uint32(1+i%3))
			old = append(old, o)
		}
		for i := range 72 {
			state := "PAID"
			if i >= 36 {
				state = "PENDING_PAYMENT"
			}
			old = append(old, seedOrder(0, 1, uint64(i+1), "seed-live-"+strconv.Itoa(i), state, now.Add(-time.Minute), now.Add(30*time.Minute), 1))
		}
		for i := range old {
			first := uint64(100 + i%500)
			if i >= cfg.History {
				first = uint64(i - cfg.History + 1)
			}
			for j := range old[i].SeatCount {
				old[i].TotalMinor += ticketPrice(first + uint64(j))
			}
		}
		if err := tx.CreateInBatches(&old, 300).Error; err != nil {
			return err
		}
		items := make([]model.OrderItem, 0, cfg.History*2+72)
		var holds []model.SeatAllocation
		for i, o := range old {
			first := uint64(100 + i%500)
			if i >= cfg.History {
				first = uint64(i - cfg.History + 1)
			}
			for j := range o.SeatCount {
				id := first + uint64(j)
				items = append(items, seedItem(o, id))
				if i >= cfg.History {
					holds = append(holds, model.SeatAllocation{OrderID: o.ID, ShowtimeID: o.ShowtimeID, SeatID: id})
				}
			}
		}
		if err := tx.CreateInBatches(&items, 500).Error; err != nil {
			return err
		}
		return tx.CreateInBatches(&holds, 500).Error
	}); err != nil {
		return fixture{}, fmt.Errorf("生成夹具: %w", err)
	}
	cancelled := cfg.History/5*3 + min(cfg.History%5, 3)
	return fixture{Shows: n, Seats: physicalSeats, StockRows: n * physicalSeats, Events: 4, Buyers: min(cfg.History, 1200), HistoricalCancelled: cancelled,
		HistoricalExpired: cfg.History - cancelled, HistoricalPaid: 36, InitialPending: 36, DisabledStock: n * (physicalSeats - sellableSeats)}, nil
}

func ticketPrice(seat uint64) uint64 {
	return []uint64{28000, 18000, 9800}[(seat-1)/240]
}

func seedOrder(id, show, buyer uint64, key, status string, created, expires time.Time, seats uint32) model.Order {
	hash := sha256.Sum256([]byte(key))
	o := model.Order{ID: id, ShowtimeID: show, BuyerID: buyer, RequestKey: []byte(key), RequestHash: hash[:], Status: status,
		CreatedAt: created, UpdatedAt: created, ExpiresAt: expires, SeatCount: seats, Currency: "CNY"}
	switch status {
	case "PAID":
		o.PaidAt = &created
	case "EXPIRED":
		o.ClosedAt = &expires
		o.UpdatedAt = expires
	case "CANCELLED":
		o.ClosedAt = &created
	}
	return o
}

func seedItem(order model.Order, seat uint64) model.OrderItem {
	i := seat - 1
	return model.OrderItem{OrderID: order.ID, ShowtimeID: order.ShowtimeID, SeatID: seat, SectionCodeSnapshot: string(rune('A' + i/240)),
		RowCodeSnapshot: fmt.Sprintf("%02d", i%240/20+1), SeatLabelSnapshot: fmt.Sprintf("%02d", i%20+1), UnitPriceMinor: ticketPrice(seat)}
}

func (h *harness) expirationFixture(ctx context.Context, show uint64, count int) ([]model.Order, time.Time, error) {
	var now time.Time
	if err := h.db.QueryRowContext(ctx, "SELECT UTC_TIMESTAMP(6)").Scan(&now); err != nil {
		return nil, now, err
	}
	deadline := now.Add(3 * time.Second)
	orders := make([]model.Order, count)
	err := h.seed.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for i := range orders {
			orders[i] = seedOrder(0, show, uint64(4000+i), "seed-expire-"+strconv.Itoa(i), "PENDING_PAYMENT", now, deadline, 1)
			orders[i].TotalMinor = ticketPrice(uint64(i + 1))
		}
		if err := tx.CreateInBatches(&orders, 300).Error; err != nil {
			return err
		}
		items := make([]model.OrderItem, count)
		holds := make([]model.SeatAllocation, count)
		for i, o := range orders {
			items[i] = seedItem(o, uint64(i+1))
			holds[i] = model.SeatAllocation{OrderID: o.ID, ShowtimeID: show, SeatID: uint64(i + 1)}
		}
		if err := tx.CreateInBatches(&items, 300).Error; err != nil {
			return err
		}
		return tx.CreateInBatches(&holds, 300).Error
	})
	return orders, deadline, err
}
