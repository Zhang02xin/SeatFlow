//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/handler"
	"github.com/Zhang02xin/SeatFlow/internal/model"
	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"github.com/Zhang02xin/SeatFlow/internal/service"
	"github.com/gin-gonic/gin"
	mysqldriver "github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestSeatQuery(t *testing.T) {
	cfg, container := startMySQL(t)
	admin := openMySQL(t, cfg)
	binary := buildServer(t)

	t.Run("演示导入和实际HTTP调用", func(t *testing.T) {
		db, demo := createSchema(t, admin, cfg, "seatflow_test_demo")
		requireOK(t, repository.InitializeSchema(t.Context(), db))
		script, err := os.ReadFile("../../scripts/seed-demo.sql")
		requireOK(t, err)
		importDemo(t, container, demo, script, false)
		assertDemoCounts(t, db)
		importDemo(t, container, demo, script, true)
		assertDemoCounts(t, db)
		conflict, conflictConfig := createSchema(t, admin, cfg, "seatflow_test_seed_conflict")
		requireOK(t, repository.InitializeSchema(t.Context(), conflict))
		requireOK(t, conflict.Exec("INSERT INTO venues (id,name,time_zone,created_at,updated_at) VALUES (10,'保留','Asia/Shanghai',UTC_TIMESTAMP(6),UTC_TIMESTAMP(6))").Error)
		importDemo(t, container, conflictConfig, script, true)
		var count int64
		requireOK(t, conflict.Table("events").Count(&count).Error)
		assertEqual(t, "中途冲突后演出已回滚", int64(0), count)
		withServer(t, binary, demo.FormatDSN(), "", func(base string) {
			var events service.EventPage
			getQuery(t, base, "/api/v1/events?limit=20", 200, "", &events, true)
			assertEqual(t, "演示演出", []service.Event{{ID: 1, Title: "海边音乐会"}}, events.Items)
			var showtimes service.ShowtimeList
			getQuery(t, base, "/api/v1/events/1/showtimes", 200, "", &showtimes, true)
			assertEqual(t, "演示场次条数", 2, len(showtimes.Items))
			var detail service.ShowtimeDetail
			getQuery(t, base, "/api/v1/showtimes/101", 200, "", &detail, true)
			assertEqual(t, "演示场次开售", true, detail.SaleOpen)
			var seats service.SeatMap
			getQuery(t, base, "/api/v1/showtimes/101/seats", 200, "", &seats, true)
			checkSeats(t, seats, []string{"AVAILABLE", "AVAILABLE", "DISABLED"}, []bool{true, true, false})
			getQuery(t, base, "/api/v1/showtimes/102/seats", 200, "", &seats, false)
			checkSeats(t, seats, []string{"AVAILABLE", "AVAILABLE", "AVAILABLE"}, []bool{false, false, false})
			assertEqual(t, "第二场同座位价格", uint64(22000), seats.Seats[0].PriceMinor)
		})
	})

	t.Run("查询边界状态和执行计划", func(t *testing.T) {
		db, fixture := createSchema(t, admin, cfg, "seatflow_test_query")
		requireOK(t, repository.InitializeSchema(t.Context(), db))
		checkQueryFixture(t, db)
		explainSeatQueries(t, db)
		withServer(t, binary, fixture.FormatDSN(), "", func(base string) {
			checkQueryHTTP(t, base, db)
		})

		router := gin.New()
		handler.RegisterSeatQueries(router, service.NewSeatQuery(repository.NewSeatQuery(db)))
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/events", nil))
		assertEqual(t, "查询超时 HTTP", 503, response.Code)
		checkQueryError(t, response.Body.Bytes(), "DATABASE_UNAVAILABLE")
	})
}

func importDemo(t *testing.T, container string, cfg *mysqldriver.Config, script []byte, duplicate bool) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "docker", "exec", "-i", "--env", "MYSQL_PWD", container,
		"mysql", "--default-character-set=utf8mb4", "--user", cfg.User, "--database", cfg.DBName)
	cmd.Env = append(os.Environ(), "MYSQL_PWD="+cfg.Passwd)
	cmd.Stdin = bytes.NewReader(script)
	output, err := cmd.CombinedOutput()
	if duplicate {
		if err == nil || !strings.Contains(string(output), "ERROR 1062") {
			t.Fatalf("期望导入遇到主键冲突，结果 %v\n%s", err, output)
		}
		return
	}
	if err != nil {
		t.Fatalf("演示导入失败: %v\n%s", err, output)
	}
}

func assertDemoCounts(t *testing.T, db *gorm.DB) {
	t.Helper()
	for table, want := range map[string]int64{
		"events": 1, "venues": 1, "venue_seats": 3, "showtimes": 2, "show_seats": 6,
		"orders": 0, "order_items": 0, "seat_allocations": 0,
	} {
		var got int64
		requireOK(t, db.Table(table).Count(&got).Error)
		assertEqual(t, table+" 的演示行数", want, got)
	}
}

func getQuery(t *testing.T, base, path string, status int, code string, result any, record bool) {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+path, nil)
	requireOK(t, err)
	response, err := client.Do(req)
	requireOK(t, err)
	body, readErr := io.ReadAll(response.Body)
	closeErr := response.Body.Close()
	requireOK(t, readErr)
	requireOK(t, closeErr)
	if response.StatusCode != status {
		t.Fatalf("%s: HTTP %d，期望 %d，响应 %s", path, response.StatusCode, status, body)
	}
	if record {
		t.Logf("GET %s → HTTP %d %s", path, response.StatusCode, body)
	}
	if result != nil {
		requireOK(t, json.Unmarshal(body, result))
	}
	if code != "" {
		checkQueryError(t, body, code)
	}
}

func checkQueryError(t *testing.T, body []byte, code string) {
	t.Helper()
	var payload struct {
		Error struct{ Code, Message string }
	}
	requireOK(t, json.Unmarshal(body, &payload))
	assertEqual(t, "错误码", code, payload.Error.Code)
	if payload.Error.Message == "" {
		t.Error("响应缺少错误提示")
	}
}

func checkQueryFixture(t *testing.T, db *gorm.DB) {
	t.Helper()
	var now time.Time
	requireOK(t, db.Raw("SELECT UTC_TIMESTAMP(6)").Row().Scan(&now))
	for id := uint64(1); id <= 22; id++ {
		requireOK(t, db.Create(&model.Event{ID: id, Title: "测试演出", CreatedAt: now, UpdatedAt: now}).Error)
	}
	requireOK(t, db.Create(&model.Venue{ID: 10, Name: "海岸剧场", TimeZone: "Asia/Shanghai", CreatedAt: now, UpdatedAt: now}).Error)
	for seat := uint64(701); seat <= 705; seat++ {
		requireOK(t, db.Create(&model.VenueSeat{ID: seat, VenueID: 10, SectionCode: "A", RowCode: "3",
			SeatLabel: fmt.Sprint(seat - 694), SegmentNo: 1, PositionInSegment: uint32(seat - 694), CreatedAt: now}).Error)
	}
	for _, row := range []struct {
		id, event uint64
		status    string
		hour      time.Duration
	}{
		{101, 1, "ON_SALE", 4}, {102, 1, "ON_SALE", 4}, {103, 1, "CLOSED", 5},
		{104, 1, "DRAFT", 6}, {105, 1, "ON_SALE", 3}, {106, 2, "DRAFT", 6},
	} {
		starts := now.Add(row.hour * time.Hour)
		requireOK(t, db.Create(&model.Showtime{ID: row.id, EventID: row.event, VenueID: 10, Status: row.status,
			StartsAt: starts, EndsAt: starts.Add(time.Hour), SalesOpenAt: now.Add(-time.Hour), SalesCloseAt: starts,
			Currency: "CNY", CreatedAt: now, UpdatedAt: now}).Error)
	}
	for _, showtime := range []uint64{101, 102, 103} {
		for seat := uint64(701); seat <= 704; seat++ {
			price := uint64(18000)
			if showtime == 102 {
				price = 22000
			}
			requireOK(t, db.Create(&model.ShowSeat{ShowtimeID: showtime, SeatID: seat, VenueID: 10,
				SaleEnabled: seat != 703, PriceMinor: price, CreatedAt: now, UpdatedAt: now}).Error)
		}
	}
	addAllocation(t, db, 9001, 101, 702, "PENDING_PAYMENT", now)
	addAllocation(t, db, 9002, 101, 704, "PAID", now)
	addAllocation(t, db, 9003, 102, 701, "PENDING_PAYMENT", now)
}

func addAllocation(t *testing.T, db *gorm.DB, orderID, showtime, seat uint64, status string, now time.Time) {
	t.Helper()
	key := []byte(fmt.Sprint(orderID))
	hash := sha256.Sum256(key)
	order := model.Order{ID: orderID, ShowtimeID: showtime, BuyerID: 501, RequestKey: key, RequestHash: hash[:],
		Status: status, SeatCount: 1, TotalMinor: 18000, Currency: "CNY",
		CreatedAt: now.Add(-time.Hour), UpdatedAt: now, ExpiresAt: now.Add(-time.Minute)}
	if status == "PAID" {
		paid := now.Add(-2 * time.Minute)
		order.PaidAt = &paid
	}
	requireOK(t, db.Create(&order).Error)
	requireOK(t, db.Create(&model.OrderItem{OrderID: orderID, ShowtimeID: showtime, SeatID: seat,
		SectionCodeSnapshot: "A", RowCodeSnapshot: "3", SeatLabelSnapshot: fmt.Sprint(seat - 694), UnitPriceMinor: 18000}).Error)
	requireOK(t, db.Create(&model.SeatAllocation{OrderID: orderID, ShowtimeID: showtime, SeatID: seat}).Error)
}

func checkQueryHTTP(t *testing.T, base string, db *gorm.DB) {
	t.Helper()
	var page service.EventPage
	getQuery(t, base, "/api/v1/events", 200, "", &page, false)
	assertEqual(t, "默认页大小", 20, len(page.Items))
	if page.NextAfterID == nil {
		t.Fatal("第一页缺少游标")
	}
	assertEqual(t, "默认页下一游标", uint64(20), *page.NextAfterID)
	getQuery(t, base, "/api/v1/events?limit=2&after_id=20", 200, "", &page, false)
	assertEqual(t, "游标后演出", []service.Event{{ID: 21, Title: "测试演出"}, {ID: 22, Title: "测试演出"}}, page.Items)
	assertEqual(t, "最后一页没有下一游标", (*uint64)(nil), page.NextAfterID)
	getQuery(t, base, "/api/v1/events?after_id=18446744073709551615", 200, "", &page, false)
	assertEqual(t, "空分页", []service.Event{}, page.Items)
	getQuery(t, base, "/api/v1/events?limit=1&limit=abc", 400, "INVALID_ARGUMENT", nil, false)
	getQuery(t, base, "/api/v1/events?after_id=0&after_id=0", 400, "INVALID_ARGUMENT", nil, false)

	var showtimes service.ShowtimeList
	requireOK(t, db.Exec("UPDATE showtimes SET sales_open_at = UTC_TIMESTAMP(6) + INTERVAL 1 HOUR WHERE id = 105").Error)
	getQuery(t, base, "/api/v1/events/1/showtimes", 200, "", &showtimes, false)
	ids := make([]uint64, 0, len(showtimes.Items))
	saleStates := make([]string, 0, len(showtimes.Items))
	for _, showtime := range showtimes.Items {
		ids = append(ids, showtime.ID)
		saleStates = append(saleStates, showtime.SaleState)
	}
	assertEqual(t, "公开场次按时间和 ID 排序", []uint64{105, 101, 102, 103}, ids)
	assertEqual(t, "预售、在售及关售状态", []string{"UPCOMING", "ON_SALE", "ON_SALE", "CLOSED"}, saleStates)
	var detail service.ShowtimeDetail
	getQuery(t, base, "/api/v1/showtimes/105", 200, "", &detail, false)
	assertEqual(t, "列表与详情的开售时间一致", detail.SalesOpenAt, showtimes.Items[0].SalesOpenAt)
	assertEqual(t, "列表与详情的场地信息一致", detail.Venue, showtimes.Items[0].Venue)
	for _, path := range []string{"/api/v1/events/2/showtimes", "/api/v1/events/3/showtimes"} {
		getQuery(t, base, path, 200, "", &showtimes, false)
		assertEqual(t, "已有演出的空场次列表", []service.ShowtimeSummary{}, showtimes.Items)
	}
	for _, path := range []string{
		"/api/v1/events/999/showtimes", "/api/v1/showtimes/999", "/api/v1/showtimes/104",
		"/api/v1/showtimes/999/seats", "/api/v1/showtimes/104/seats",
	} {
		getQuery(t, base, path, 404, "NOT_FOUND", nil, false)
	}

	getQuery(t, base, "/api/v1/showtimes/103", 200, "", &detail, false)
	assertEqual(t, "关售场次详情", false, detail.SaleOpen)
	assertEqual(t, "场地时区", "Asia/Shanghai", detail.Venue.TimeZone)
	var seats service.SeatMap
	getQuery(t, base, "/api/v1/showtimes/105/seats", 200, "", &seats, false)
	assertEqual(t, "存在场次的空座位图", []service.Seat{}, seats.Seats)
	getQuery(t, base, "/api/v1/showtimes/103/seats", 200, "", &seats, false)
	checkSeats(t, seats, []string{"AVAILABLE", "AVAILABLE", "DISABLED", "AVAILABLE"}, []bool{false, false, false, false})
	getQuery(t, base, "/api/v1/showtimes/101/seats", 200, "", &seats, false)
	checkSeats(t, seats, []string{"AVAILABLE", "HELD", "DISABLED", "SOLD"}, []bool{true, false, false, false})
	getQuery(t, base, "/api/v1/showtimes/102/seats", 200, "", &seats, false)
	checkSeats(t, seats, []string{"HELD", "AVAILABLE", "DISABLED", "AVAILABLE"}, []bool{false, true, false, true})
	assertEqual(t, "其他场次独立标价", uint64(22000), seats.Seats[0].PriceMinor)

	// 测试直接提交夹具变更，模拟后续释放事务完成。
	requireOK(t, db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("DELETE FROM seat_allocations WHERE showtime_id=? AND seat_id=?", 101, 702).Error; err != nil {
			return err
		}
		return tx.Exec("UPDATE orders SET status=?, closed_at=UTC_TIMESTAMP(6) WHERE id=?", "EXPIRED", 9001).Error
	}))
	getQuery(t, base, "/api/v1/showtimes/101/seats", 200, "", &seats, false)
	checkSeats(t, seats, []string{"AVAILABLE", "AVAILABLE", "DISABLED", "SOLD"}, []bool{true, true, false, false})
	requireOK(t, db.Exec("UPDATE orders SET status=?, closed_at=UTC_TIMESTAMP(6) WHERE id=?", "CANCELLED", 9003).Error)
	getQuery(t, base, "/api/v1/showtimes/102/seats", 500, "INTERNAL_ERROR", nil, false)
}

func checkSeats(t *testing.T, got service.SeatMap, statuses []string, selectable []bool) {
	t.Helper()
	if len(got.Seats) != len(statuses) || got.SnapshotAt.IsZero() {
		t.Fatalf("座位图数量或快照时间异常: %+v", got)
	}
	for i, seat := range got.Seats {
		assertEqual(t, "布局顺序", uint64(701+i), seat.ID)
		assertEqual(t, "座位状态", statuses[i], seat.Status)
		assertEqual(t, "可选性", selectable[i], seat.Selectable)
	}
}

type queryTrace struct {
	logger.Interface
	sql []string
}

func (trace *queryTrace) Trace(_ context.Context, _ time.Time, sql func() (string, int64), _ error) {
	statement, _ := sql()
	trace.sql = append(trace.sql, statement)
}

func explainSeatQueries(t *testing.T, db *gorm.DB) {
	t.Helper()
	trace := &queryTrace{Interface: logger.Default}
	repo := repository.NewSeatQuery(db.Session(&gorm.Session{Logger: trace}))
	_, err := repo.Events(t.Context(), 0, 21)
	requireOK(t, err)
	_, err = repo.Showtimes(t.Context(), 1)
	requireOK(t, err)
	_, err = repo.Showtime(t.Context(), 101)
	requireOK(t, err)
	_, err = repo.Seats(t.Context(), 101)
	requireOK(t, err)
	if len(trace.sql) != 4 {
		t.Fatalf("期望四条 SQL，实际 %d 条", len(trace.sql))
	}
	for i, sql := range trace.sql {
		var plan []struct {
			Table string
			Type  string
			Key   *string
			Rows  int
			Extra string
		}
		requireOK(t, db.Raw("EXPLAIN FORMAT=TRADITIONAL "+sql).Scan(&plan).Error)
		if len(plan) == 0 {
			t.Fatal("EXPLAIN 返回空计划")
		}
		t.Logf("EXPLAIN %d %s", i+1, strings.Join(strings.Fields(sql), " "))
		for _, row := range plan {
			key := "NULL"
			if row.Key != nil {
				key = *row.Key
			}
			t.Logf("  %s type=%s key=%s rows=%d extra=%s", row.Table, row.Type, key, row.Rows, row.Extra)
		}
	}
}
