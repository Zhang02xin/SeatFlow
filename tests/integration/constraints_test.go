//go:build integration

package integration

import (
	"bytes"
	"crypto/sha256"
	"math"
	"testing"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/model"
	"gorm.io/gorm"
)

func createAndRead[T any](t *testing.T, db *gorm.DB, row *T, keys string, primaryKey func() []any) {
	t.Helper()
	requireOK(t, db.Create(row).Error)
	var actual T
	requireOK(t, db.Where(keys, primaryKey()...).Take(&actual).Error)
	assertEqual(t, "模型读写往返", *row, actual)
}

func checkConstraintsAndModels(t *testing.T, db *gorm.DB) {
	t.Helper()
	now := time.Date(2026, 11, 29, 10, 0, 0, 123456000, time.UTC)
	event := model.Event{Title: "海边音乐会", CreatedAt: now, UpdatedAt: now}
	createAndRead(t, db, &event, "id = ?", func() []any { return []any{event.ID} })
	if event.ID == 0 {
		t.Fatal("数据库未生成演出 ID")
	}
	venue := model.Venue{Name: "海岸剧场", TimeZone: "Asia/Shanghai", CreatedAt: now, UpdatedAt: now}
	createAndRead(t, db, &venue, "id = ?", func() []any { return []any{venue.ID} })
	otherVenue := model.Venue{Name: "另一场地", TimeZone: "Asia/Shanghai", CreatedAt: now, UpdatedAt: now}
	requireOK(t, db.Create(&otherVenue).Error)

	seat := model.VenueSeat{VenueID: venue.ID, SectionCode: "A", RowCode: "3", SeatLabel: "7A",
		SegmentNo: 1, PositionInSegment: 7, CreatedAt: now}
	createAndRead(t, db, &seat, "id = ?", func() []any { return []any{seat.ID} })
	otherSeat := seat
	otherSeat.ID, otherSeat.VenueID = 0, otherVenue.ID
	requireOK(t, db.Create(&otherSeat).Error)

	show := model.Showtime{EventID: event.ID, VenueID: venue.ID, Status: "ON_SALE",
		StartsAt: now.Add(time.Hour), EndsAt: now.Add(2 * time.Hour), SalesOpenAt: now, SalesCloseAt: now.Add(time.Hour),
		Currency: "CNY", CreatedAt: now, UpdatedAt: now}
	createAndRead(t, db, &show, "id = ?", func() []any { return []any{show.ID} })
	otherShow := show
	otherShow.ID = 0
	requireOK(t, db.Create(&otherShow).Error)

	stock := model.ShowSeat{ShowtimeID: show.ID, SeatID: seat.ID, VenueID: venue.ID, SaleEnabled: true,
		PriceMinor: 18000, CreatedAt: now, UpdatedAt: now}
	createAndRead(t, db, &stock, "showtime_id = ? AND seat_id = ?", func() []any { return []any{show.ID, seat.ID} })
	otherStock := stock
	otherStock.ShowtimeID = otherShow.ID
	requireOK(t, db.Create(&otherStock).Error)
	patch := db.Model(&stock).Select("sale_enabled", "price_minor").Updates(model.ShowSeat{SaleEnabled: false, PriceMinor: 0})
	requireOK(t, patch.Error)
	assertEqual(t, "复合主键更新行数", int64(1), patch.RowsAffected)
	var readStock, readOther model.ShowSeat
	requireOK(t, db.Where("showtime_id = ? AND seat_id = ?", show.ID, seat.ID).Take(&readStock).Error)
	requireOK(t, db.Where("showtime_id = ? AND seat_id = ?", otherShow.ID, seat.ID).Take(&readOther).Error)
	assertEqual(t, "可售零值", false, readStock.SaleEnabled)
	assertEqual(t, "零价", uint64(0), readStock.PriceMinor)
	assertEqual(t, "同座位其他场次不变", otherStock, readOther)

	digest := sha256.Sum256([]byte("fixture"))
	order := model.Order{ShowtimeID: show.ID, BuyerID: math.MaxUint64, RequestKey: []byte{0, 1, 0xFF}, RequestHash: digest[:],
		Status: "PENDING_PAYMENT", SeatCount: 1, TotalMinor: 18000, Currency: "CNY", CreatedAt: now, UpdatedAt: now,
		ExpiresAt: now.Add(5 * time.Minute)}
	createAndRead(t, db, &order, "id = ?", func() []any { return []any{order.ID} })
	item := model.OrderItem{OrderID: order.ID, ShowtimeID: show.ID, SeatID: seat.ID,
		SectionCodeSnapshot: seat.SectionCode, RowCodeSnapshot: seat.RowCode, SeatLabelSnapshot: seat.SeatLabel, UnitPriceMinor: 18000}
	createAndRead(t, db, &item, "order_id = ? AND seat_id = ?", func() []any { return []any{order.ID, seat.ID} })
	allocation := model.SeatAllocation{ShowtimeID: show.ID, SeatID: seat.ID, OrderID: order.ID}
	createAndRead(t, db, &allocation, "showtime_id = ? AND seat_id = ?", func() []any { return []any{show.ID, seat.ID} })
	requireOK(t, db.Model(&stock).Update("price_minor", uint64(math.MaxUint64)).Error)
	requireOK(t, db.Where("showtime_id = ? AND seat_id = ?", show.ID, seat.ID).Take(&readStock).Error)
	assertEqual(t, "无符号金额", uint64(math.MaxUint64), readStock.PriceMinor)
	var historical model.OrderItem
	requireOK(t, db.Where("order_id = ? AND seat_id = ?", order.ID, seat.ID).Take(&historical).Error)
	assertEqual(t, "调价后历史快照", item, historical)

	t.Run("座位编码、排期和外键", func(t *testing.T) {
		variant := seat
		variant.ID, variant.SeatLabel, variant.PositionInSegment = 0, "7a", 8
		requireOK(t, db.Create(&variant).Error)
		variant.ID, variant.SeatLabel, variant.PositionInSegment = 0, "7A ", 9
		requireOK(t, db.Create(&variant).Error)
		for _, tc := range []struct {
			label    string
			venue    uint64
			segment  uint32
			position uint32
			error    uint16
		}{
			{"7A", venue.ID, 1, 10, 1062},
			{"8", venue.ID, 1, 7, 1062},
			{"8", venue.ID, 0, 10, 3819},
			{"8", venue.ID, 1, 0, 3819},
			{"8", 99999, 1, 10, 1452},
		} {
			row := seat
			row.ID, row.SeatLabel, row.VenueID = 0, tc.label, tc.venue
			row.SegmentNo, row.PositionInSegment = tc.segment, tc.position
			checkMySQLError(t, db.Create(&row).Error, tc.error)
		}
		for _, status := range []string{"on_sale", "ON_SALE "} {
			row := show
			row.ID, row.Status = 0, status
			checkMySQLError(t, db.Create(&row).Error, 3819)
		}
		for _, schedule := range [][3]time.Time{
			{show.SalesOpenAt, show.StartsAt, show.EndsAt},
			{show.EndsAt, show.StartsAt, show.EndsAt},
			{show.SalesCloseAt, show.StartsAt, show.StartsAt},
		} {
			row := show
			row.ID, row.SalesCloseAt, row.StartsAt, row.EndsAt = 0, schedule[0], schedule[1], schedule[2]
			checkMySQLError(t, db.Create(&row).Error, 3819)
		}
		for _, ids := range [][2]uint64{{99999, venue.ID}, {event.ID, 99999}} {
			row := show
			row.ID, row.EventID, row.VenueID = 0, ids[0], ids[1]
			checkMySQLError(t, db.Create(&row).Error, 1452)
		}
		checkMySQLError(t, db.Create(&stock).Error, 1062)
		for _, venueID := range []uint64{venue.ID, otherVenue.ID} {
			row := stock
			row.SeatID, row.VenueID = otherSeat.ID, venueID
			checkMySQLError(t, db.Create(&row).Error, 1452)
		}
		checkMySQLError(t, db.Exec("UPDATE show_seats SET sale_enabled=? WHERE showtime_id=? AND seat_id=?",
			2, show.ID, seat.ID).Error, 3819)
	})

	t.Run("幂等键、时间与订单状态", func(t *testing.T) {
		row := order
		row.ID = 0
		checkMySQLError(t, db.Create(&row).Error, 1062)
		for _, key := range [][]byte{[]byte("A"), []byte("a"), []byte("A "), bytes.Repeat([]byte{0x81}, 64)} {
			row = order
			row.ID, row.RequestKey = 0, key
			requireOK(t, db.Create(&row).Error)
		}
		for _, tc := range []struct {
			key   []byte
			error uint16
		}{{nil, 1048}, {[]byte{}, 3819}, {bytes.Repeat([]byte{0x81}, 65), 1406}} {
			row = order
			row.ID, row.RequestKey = 0, tc.key
			checkMySQLError(t, db.Create(&row).Error, tc.error)
		}
		row = order
		row.ID, row.RequestKey, row.ShowtimeID = 0, []byte("orphan"), 99999
		checkMySQLError(t, db.Create(&row).Error, 1452)
		row.ShowtimeID, row.SeatCount = show.ID, 0
		checkMySQLError(t, db.Create(&row).Error, 3819)
		row.SeatCount, row.ExpiresAt = 1, now
		checkMySQLError(t, db.Create(&row).Error, 3819)

		for statusIndex, status := range []string{"PENDING_PAYMENT", "PAID", "CANCELLED", "EXPIRED", "paid", "PAID "} {
			for index := range 4 {
				row = order
				row.ID, row.RequestKey, row.Status = 0, []byte{'S', byte(statusIndex), byte(index)}, status
				if index&1 != 0 {
					row.PaidAt = &now
				}
				if index&2 != 0 {
					row.ClosedAt = &now
				}
				valid := (status == "PENDING_PAYMENT" && index == 0) ||
					(status == "PAID" && index == 1) ||
					((status == "CANCELLED" || status == "EXPIRED") && index == 2)
				if valid {
					createAndRead(t, db, &row, "id = ?", func() []any { return []any{row.ID} })
				} else {
					checkMySQLError(t, db.Create(&row).Error, 3819)
				}
			}
		}
	})

	t.Run("历史明细和当前占用", func(t *testing.T) {
		unreserved := seat
		unreserved.ID, unreserved.SeatLabel, unreserved.PositionInSegment = 0, "11", 11
		requireOK(t, db.Create(&unreserved).Error)
		for _, showtimeID := range []uint64{show.ID, otherShow.ID} {
			row := stock
			row.ShowtimeID, row.SeatID = showtimeID, unreserved.ID
			requireOK(t, db.Create(&row).Error)
		}
		row := item
		row.ShowtimeID, row.SeatID = otherShow.ID, unreserved.ID
		checkMySQLError(t, db.Create(&row).Error, 1452)
		row.ShowtimeID, row.SeatID = show.ID, otherSeat.ID
		checkMySQLError(t, db.Create(&row).Error, 1452)
		checkMySQLError(t, db.Create(&item).Error, 1062)

		next := order
		next.ID, next.RequestKey = 0, []byte("next")
		requireOK(t, db.Create(&next).Error)
		current := allocation
		current.OrderID, current.SeatID = next.ID, unreserved.ID
		checkMySQLError(t, db.Create(&current).Error, 1452)
		row = item
		row.OrderID = next.ID
		requireOK(t, db.Create(&row).Error)
		current.SeatID = seat.ID
		checkMySQLError(t, db.Create(&current).Error, 1062)
		checkMySQLError(t, db.Delete(&item).Error, 1451)
	})
}
