//go:build integration

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/handler"
	"github.com/Zhang02xin/SeatFlow/internal/model"
	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"github.com/Zhang02xin/SeatFlow/internal/service"
	"github.com/Zhang02xin/SeatFlow/internal/traffic"
	"github.com/gin-gonic/gin"
	mysqldriver "github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
)

func TestOrderReservation(t *testing.T) {
	cfg, _ := startMySQL(t)
	admin := openMySQL(t, cfg)
	scenarios := []struct {
		name string
		run  func(*testing.T, *gorm.DB, *mysqldriver.Config)
	}{
		{"actual_server", verifyOrderActualServer},
		{"same_seat", verifySameSeat},
		{"overlap_disjoint_and_lock_order", verifyOrderOverlap},
		{"showtime_shared_lock", verifyShowtimeLock},
		{"window_crossed_during_wait", verifyWindowDuringWait},
		{"concurrent_idempotency", verifyOrderIdempotency},
		{"rollback_and_amount", verifyOrderRollbackAndAmount},
		{"actual_deadlock_1213", verifyOrderDeadlock},
		{"actual_lock_timeout_1205", verifyOrderLockTimeout},
		{"lost_commit_ack", verifyOrderCommitAck},
		{"commit_budget", verifyOrderCommitBudget},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			db, isolated := createSchema(t, admin, cfg, "reservation_"+scenario.name)
			requireOK(t, repository.InitializeSchema(t.Context(), db))
			createReservationFixture(t, db)
			scenario.run(t, db, isolated)
		})
	}
}

func createReservationFixture(t *testing.T, db *gorm.DB) {
	t.Helper()
	now := reservationDBTime(t, db)
	requireOK(t, db.Create(&model.Event{ID: 1, Title: "星海交响夜", CreatedAt: now, UpdatedAt: now}).Error)
	requireOK(t, db.Create(&model.Venue{ID: 10, Name: "海岸剧场", TimeZone: "Asia/Shanghai", CreatedAt: now, UpdatedAt: now}).Error)
	for seat := uint64(701); seat <= 708; seat++ {
		requireOK(t, db.Create(&model.VenueSeat{ID: seat, VenueID: 10, SectionCode: "A", RowCode: "3",
			SeatLabel: fmt.Sprint(seat - 694), SegmentNo: 1, PositionInSegment: uint32(seat - 694), CreatedAt: now}).Error)
	}
	for id := uint64(101); id <= 104; id++ {
		start := now.Add(time.Hour)
		status := "ON_SALE"
		if id == 103 {
			status = "DRAFT"
		}
		if id == 104 {
			status = "CLOSED"
		}
		requireOK(t, db.Create(&model.Showtime{ID: id, EventID: 1, VenueID: 10, Status: status,
			StartsAt: start, EndsAt: start.Add(time.Hour), SalesOpenAt: now.Add(-time.Hour), SalesCloseAt: start,
			Currency: "CNY", CreatedAt: now, UpdatedAt: now}).Error)
	}
	for show := uint64(101); show <= 102; show++ {
		for seat := uint64(701); seat <= 707; seat++ {
			if show == 101 && seat == 706 {
				continue
			}
			requireOK(t, db.Create(&model.ShowSeat{ShowtimeID: show, SeatID: seat, VenueID: 10,
				SaleEnabled: seat != 705, PriceMinor: 18000, CreatedAt: now, UpdatedAt: now}).Error)
		}
	}
}

func reservationDBTime(t *testing.T, db *gorm.DB) time.Time {
	t.Helper()
	var now time.Time
	requireOK(t, db.Raw("SELECT UTC_TIMESTAMP(6)").Row().Scan(&now))
	return now.UTC()
}

func reservationTestServer(t *testing.T, db *gorm.DB, limiters ...*traffic.Limiter) string {
	t.Helper()
	router := gin.New()
	handler.RegisterOrderReservation(router, service.NewOrderReservation(repository.NewOrderReservation(db)), limiters...)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return server.URL
}

type reservationHTTPResult struct {
	status int
	body   []byte
	err    error
}

func submitReservation(ctx context.Context, base, buyer, key, body string) reservationHTTPResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/v1/orders", strings.NewReader(body))
	if err != nil {
		return reservationHTTPResult{err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Dev-Buyer-ID", buyer)
	req.Header.Set("Idempotency-Key", key)
	response, err := (&http.Client{Timeout: 8 * time.Second}).Do(req)
	if err != nil {
		return reservationHTTPResult{err: err}
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	return reservationHTTPResult{status: response.StatusCode, body: data, err: err}
}

func expectReservation(t *testing.T, actual reservationHTTPResult, status int, code string) service.Reservation {
	t.Helper()
	requireOK(t, actual.err)
	if actual.status != status {
		t.Fatalf("建单预期 HTTP %d，实际 %d %s", status, actual.status, actual.body)
	}
	var order service.Reservation
	if status == 200 || status == 201 {
		requireOK(t, json.Unmarshal(actual.body, &order))
		return order
	}
	var envelope struct {
		Error struct {
			Code    string
			Message string
		}
	}
	requireOK(t, json.Unmarshal(actual.body, &envelope))
	if envelope.Error.Code != code || envelope.Error.Message == "" {
		t.Fatalf("预期错误 %s 和非空消息，实际 %s", code, actual.body)
	}
	return order
}

func asyncReservation(t *testing.T, base, buyer, key, body string) <-chan reservationHTTPResult {
	t.Helper()
	done := make(chan reservationHTTPResult, 1)
	go func() { done <- submitReservation(t.Context(), base, buyer, key, body) }()
	return done
}

func awaitReservation(t *testing.T, done <-chan reservationHTTPResult) reservationHTTPResult {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-time.After(8 * time.Second):
		t.Fatal("等待建单响应超时")
		return reservationHTTPResult{}
	}
}

const reservationPair = `{"showtime_id":"101","seat_ids":["702","701"]}`
const reservationOne = `{"showtime_id":"101","seat_ids":["701"]}`

func verifyOrderActualServer(t *testing.T, db *gorm.DB, cfg *mysqldriver.Config) {
	binary := buildServer(t)
	t.Setenv("SEATFLOW_DEV_RESERVATION", "")
	withServer(t, binary, cfg.FormatDSN(), "false", func(base string) {
		actual := submitReservation(t.Context(), base, "501", "sample-24", reservationPair)
		requireOK(t, actual.err)
		assertEqual(t, "缺省未注册订单路由", 404, actual.status)
	})
	t.Setenv("SEATFLOW_DEV_RESERVATION", "true")
	cmd := exec.CommandContext(t.Context(), binary)
	cmd.Env = append(serverEnv(cfg.FormatDSN(), "false", "0.0.0.0:0"), "SEATFLOW_DEV_RESERVATION="+os.Getenv("SEATFLOW_DEV_RESERVATION"))
	data, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(data), "要求 HTTP_ADDR 显式使用") {
		t.Fatalf("非回环启用命令应失败: %v %s", err, data)
	}
	withServer(t, binary, cfg.FormatDSN(), "false", func(base string) {
		actual := submitReservation(t.Context(), base, "501", "sample-24", reservationPair)
		order := expectReservation(t, actual, 201, "")
		assertEqual(t, "实际汇总金额", uint64(36000), order.TotalMinor)
		assertEqual(t, "排序后的首座", uint64(701), order.Items[0].SeatID)
		assertEqual(t, "占座期限", 5*time.Minute, order.ExpiresAt.Sub(order.CreatedAt))
		assertEqual(t, "UTC", time.UTC, order.CreatedAt.Location())
		t.Logf("POST %s/api/v1/orders HTTP %d %s", base, actual.status, actual.body)

		requireOK(t, db.Exec("UPDATE show_seats SET price_minor=19000, sale_enabled=0 WHERE showtime_id=101 AND seat_id=701").Error)
		requireOK(t, db.Exec("UPDATE showtimes SET status='CLOSED' WHERE id=101").Error)
		replay := submitReservation(t.Context(), base, "0501", "sample-24", `{"showtime_id":"0101","seat_ids":["0701","702"]}`)
		expectReservation(t, replay, 200, "")
		assertEqual(t, "重放响应保留快照", string(actual.body), string(replay.body))
		t.Logf("重放 HTTP %d %s", replay.status, replay.body)

		closed := submitReservation(t.Context(), base, "501", "sample-closed", reservationOne)
		expectReservation(t, closed, 409, "SALE_NOT_OPEN")
		t.Logf("关闭场次 HTTP %d %s", closed.status, closed.body)
		expectReservation(t, submitReservation(t.Context(), base, "501", "sample-24", reservationOne), 409, "IDEMPOTENCY_CONFLICT")
		expectReservation(t, submitReservation(t.Context(), base, "501", "draft", `{"showtime_id":"103","seat_ids":["701"]}`), 404, "NOT_FOUND")
		expectReservation(t, submitReservation(t.Context(), base, "501", "missing", `{"showtime_id":"999","seat_ids":["701"]}`), 404, "NOT_FOUND")
		assertReservationTables(t, db, 1, 2, 2)
	})
}

func openReservationTransaction(t *testing.T, db *gorm.DB) *gorm.DB {
	t.Helper()
	tx := db.Begin(&sql.TxOptions{Isolation: sql.LevelReadCommitted})
	requireOK(t, tx.Error)
	t.Cleanup(func() { _ = tx.Rollback().Error })
	return tx
}

func lockReservationSeat(t *testing.T, tx *gorm.DB, seatID uint64) {
	t.Helper()
	var seat uint64
	requireOK(t, tx.Raw("SELECT seat_id FROM show_seats WHERE showtime_id=101 AND seat_id=? FOR UPDATE", seatID).Row().Scan(&seat))
	assertEqual(t, "库存锁定座位", seatID, seat)
}

func waitForReservationLock(t *testing.T, db *gorm.DB, table, index string, atLeast int) {
	t.Helper()
	waitReservationCondition(t, "观察 InnoDB "+table+"."+index+" 锁等待", func(ctx context.Context) bool {
		var count int
		err := db.WithContext(ctx).Raw(`
			SELECT COUNT(*) FROM performance_schema.data_lock_waits AS w
			JOIN performance_schema.data_locks AS l
			  ON l.ENGINE_LOCK_ID = w.REQUESTING_ENGINE_LOCK_ID
			WHERE l.OBJECT_SCHEMA=DATABASE() AND l.OBJECT_NAME=? AND l.INDEX_NAME=?
		`, table, index).Row().Scan(&count)
		requireOK(t, err)
		return count >= atLeast
	})
}

func waitReservationCondition(t *testing.T, label string, condition func(context.Context) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if condition(ctx) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s: %v", label, ctx.Err())
		case <-ticker.C:
		}
	}
}

func verifySameSeat(t *testing.T, db *gorm.DB, cfg *mysqldriver.Config) {
	base := reservationTestServer(t, db)
	gated, waiting, release := pauseLifecycleCommit(t, cfg)
	first := asyncReservation(t, reservationTestServer(t, gated), "501", "same-seat-a", reservationOne)
	awaitLifecycleCommit(t, waiting)
	results := []<-chan reservationHTTPResult{
		asyncReservation(t, base, "502", "same-seat-b", reservationOne),
		asyncReservation(t, base, "503", "same-seat-c", reservationOne),
	}
	waitForReservationLock(t, db, "seat_allocations", "PRIMARY", len(results))
	release()
	expectReservation(t, awaitReservation(t, first), 201, "")
	for _, done := range results {
		expectReservation(t, awaitReservation(t, done), 409, "SEAT_UNAVAILABLE")
	}
	assertReservationTables(t, db, 1, 1, 1)
}

func verifyOrderOverlap(t *testing.T, db *gorm.DB, _ *mysqldriver.Config) {
	base := reservationTestServer(t, db)
	holder := openReservationTransaction(t, db)
	lockReservationSeat(t, holder, 702)
	first := asyncReservation(t, base, "501", "overlap-a", reservationPair)
	waitForReservationLock(t, db, "show_seats", "PRIMARY", 1)
	second := asyncReservation(t, base, "502", "overlap-b", `{"showtime_id":"101","seat_ids":["703","702"]}`)
	waitForReservationLock(t, db, "show_seats", "PRIMARY", 2)
	var earlyLocks int
	requireOK(t, db.Raw(`SELECT COUNT(*) FROM performance_schema.data_locks
		WHERE OBJECT_SCHEMA=DATABASE() AND OBJECT_NAME='show_seats' AND INDEX_NAME='PRIMARY'
		AND LOCK_STATUS='GRANTED' AND LOCK_MODE='S,REC_NOT_GAP' AND LOCK_DATA='101, 701'`).Row().Scan(&earlyLocks))
	assertEqual(t, "反序提交已先持有 701 共享锁", 1, earlyLocks)
	expectReservation(t, submitReservation(t.Context(), base, "503", "disjoint", `{"showtime_id":"101","seat_ids":["704"]}`), 201, "")
	requireOK(t, holder.Commit().Error)
	a, b := awaitReservation(t, first), awaitReservation(t, second)
	winner, loser, free := a, b, uint64(703)
	if b.status == 201 {
		winner, loser, free = b, a, 701
	}
	expectReservation(t, winner, 201, "")
	expectReservation(t, loser, 409, "SEAT_UNAVAILABLE")
	var occupied int
	requireOK(t, db.Raw("SELECT COUNT(*) FROM seat_allocations WHERE showtime_id=101 AND seat_id=?", free).Row().Scan(&occupied))
	assertEqual(t, "失败请求独有席位仍可用", 0, occupied)
	assertReservationTables(t, db, 2, 3, 3)
}

func verifyShowtimeLock(t *testing.T, db *gorm.DB, _ *mysqldriver.Config) {
	base := reservationTestServer(t, db)
	holder := openReservationTransaction(t, db)
	lockReservationSeat(t, holder, 701)
	first := asyncReservation(t, base, "501", "share", reservationOne)
	waitForReservationLock(t, db, "show_seats", "PRIMARY", 1)
	closed := make(chan error, 1)
	go func() { closed <- db.Exec("UPDATE showtimes SET status='CLOSED' WHERE id=101").Error }()
	waitForReservationLock(t, db, "showtimes", "PRIMARY", 1)
	requireOK(t, holder.Commit().Error)
	expectReservation(t, awaitReservation(t, first), 201, "")
	select {
	case err := <-closed:
		requireOK(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("场次更新未在共享锁释放后完成")
	}
	expectReservation(t, submitReservation(t.Context(), base, "502", "share-close", reservationOne), 409, "SALE_NOT_OPEN")
	assertReservationTables(t, db, 1, 1, 1)
}

func verifyWindowDuringWait(t *testing.T, db *gorm.DB, cfg *mysqldriver.Config) {
	base := reservationTestServer(t, db)
	seedLifecycleOrder(t, db, 801, 101, 701, reservationDBTime(t, db).Add(time.Minute))
	gated, waiting, release := pauseLifecycleCommit(t, cfg)
	closeAt := reservationDBTime(t, db).Add(2 * time.Second)
	requireOK(t, db.Exec("UPDATE showtimes SET sales_close_at=? WHERE id=101", closeAt).Error)
	closed := make(chan error, 1)
	go func() {
		_, err := newLifecycleService(gated).Cancel(t.Context(), 501, 801)
		closed <- err
	}()
	awaitLifecycleCommit(t, waiting)
	pending := asyncReservation(t, base, "502", "window", reservationOne)
	waitForReservationLock(t, db, "seat_allocations", "PRIMARY", 1)
	if !reservationDBTime(t, db).Before(closeAt) {
		t.Fatal("在停售前未观察到锁等待")
	}
	waitReservationCondition(t, "数据库时钟到达停售时间", func(ctx context.Context) bool {
		return !reservationDBTime(t, db.WithContext(ctx)).Before(closeAt)
	})
	release()
	requireOK(t, <-closed)
	expectReservation(t, awaitReservation(t, pending), 409, "SALE_NOT_OPEN")
	assertLifecycleState(t, db, 801, "CANCELLED", 0)
	var orders, items, allocations int
	requireOK(t, db.Raw(`SELECT (SELECT COUNT(*) FROM orders), (SELECT COUNT(*) FROM order_items),
		(SELECT COUNT(*) FROM seat_allocations)`).Row().Scan(&orders, &items, &allocations))
	assertEqual(t, "仅保留原订单", 1, orders)
	assertEqual(t, "仅保留原历史明细", 1, items)
	assertEqual(t, "无占用残留", 0, allocations)
}

func verifyOrderIdempotency(t *testing.T, db *gorm.DB, _ *mysqldriver.Config) {
	base := reservationTestServer(t, db)
	holder := openReservationTransaction(t, db)
	lockReservationSeat(t, holder, 701)
	first := asyncReservation(t, base, "501", "same-key", reservationPair)
	waitForReservationLock(t, db, "show_seats", "PRIMARY", 1)
	second := asyncReservation(t, base, "501", "same-key", `{"showtime_id":"101","seat_ids":["701","702"]}`)
	waitForReservationLock(t, db, "orders", "uq_orders_buyer_request_key", 1)
	requireOK(t, holder.Commit().Error)
	original := expectReservation(t, awaitReservation(t, first), 201, "")
	replay := expectReservation(t, awaitReservation(t, second), 200, "")
	if !reflect.DeepEqual(original, replay) {
		t.Fatalf("并发重放与原订单不同: %+v %+v", original, replay)
	}
	assertReservationTables(t, db, 1, 2, 2)
	expectReservation(t, submitReservation(t.Context(), base, "501", "same-key", `{"showtime_id":"102","seat_ids":["701"]}`), 409, "IDEMPOTENCY_CONFLICT")
	expectReservation(t, submitReservation(t.Context(), base, "502", "same-key", `{"showtime_id":"102","seat_ids":["701"]}`), 201, "")
	expectReservation(t, submitReservation(t.Context(), base, "501", "Same-key", `{"showtime_id":"102","seat_ids":["702"]}`), 201, "")
	assertReservationTables(t, db, 3, 4, 4)

	holder = openReservationTransaction(t, db)
	lockReservationSeat(t, holder, 703)
	first = asyncReservation(t, base, "501", "race-different", `{"showtime_id":"101","seat_ids":["703"]}`)
	waitForReservationLock(t, db, "show_seats", "PRIMARY", 1)
	second = asyncReservation(t, base, "501", "race-different", `{"showtime_id":"102","seat_ids":["704"]}`)
	waitForReservationLock(t, db, "orders", "uq_orders_buyer_request_key", 1)
	requireOK(t, holder.Commit().Error)
	expectReservation(t, awaitReservation(t, first), 201, "")
	expectReservation(t, awaitReservation(t, second), 409, "IDEMPOTENCY_CONFLICT")
	assertReservationTables(t, db, 4, 5, 5)
}

func verifyOrderRollbackAndAmount(t *testing.T, db *gorm.DB, _ *mysqldriver.Config) {
	base := reservationTestServer(t, db)
	for key, seats := range map[string]string{"disabled": "705", "another-show": "706", "missing": "708"} {
		expectReservation(t, submitReservation(t.Context(), base, "501", key,
			fmt.Sprintf(`{"showtime_id":"101","seat_ids":["701","%s"]}`, seats)), 409, "SEAT_UNAVAILABLE")
	}
	now := reservationDBTime(t, db)
	requireOK(t, db.Exec("UPDATE showtimes SET sales_open_at=? WHERE id=102", now.Add(10*time.Minute)).Error)
	expectReservation(t, submitReservation(t.Context(), base, "501", "not-open", `{"showtime_id":"102","seat_ids":["701"]}`), 409, "SALE_NOT_OPEN")
	requireOK(t, db.Exec("UPDATE show_seats SET price_minor=18446744073709551615 WHERE showtime_id=101 AND seat_id=701").Error)
	expectReservation(t, submitReservation(t.Context(), base, "501", "overflow", reservationPair), 500, "INTERNAL_ERROR")
	requireOK(t, db.Exec("UPDATE show_seats SET price_minor=18000 WHERE showtime_id=101 AND seat_id=701").Error)
	assertReservationTables(t, db, 0, 0, 0)

	requireOK(t, db.Exec(`CREATE TRIGGER fail_second_allocation BEFORE INSERT ON seat_allocations FOR EACH ROW
		BEGIN IF NEW.seat_id=702 THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='测试第二条占用写入失败'; END IF; END`).Error)
	expectReservation(t, submitReservation(t.Context(), base, "501", "rollback", reservationPair), 500, "INTERNAL_ERROR")
	assertReservationTables(t, db, 0, 0, 0)
	requireOK(t, db.Exec("DROP TRIGGER fail_second_allocation").Error)

	start := now.Add(4 * time.Minute)
	requireOK(t, db.Exec("UPDATE showtimes SET sales_close_at=?, starts_at=? WHERE id=101", start, start).Error)
	requireOK(t, db.Exec("UPDATE show_seats SET price_minor=0 WHERE showtime_id=101 AND seat_id IN (701,702)").Error)
	order := expectReservation(t, submitReservation(t.Context(), base, "501", "rollback", reservationPair), 201, "")
	assertEqual(t, "锁座期限按开演时间截断", start, order.ExpiresAt)
	assertEqual(t, "零价订单金额", uint64(0), order.TotalMinor)

	// 在验收库中将订单移到过去，保留当前占用并验证仍不能出售。
	requireOK(t, db.Exec("UPDATE orders SET created_at=?, expires_at=?, updated_at=? WHERE id=?",
		now.Add(-6*time.Minute), now.Add(-time.Minute), now, order.ID).Error)
	expectReservation(t, submitReservation(t.Context(), base, "502", "held-expired", reservationOne), 409, "SEAT_UNAVAILABLE")
	assertReservationTables(t, db, 1, 2, 2)
}

func assertReservationTables(t *testing.T, db *gorm.DB, orders, items, allocations int) {
	t.Helper()
	var orderCount, itemCount, allocCount, inconsistent int
	requireOK(t, db.Raw(`
		SELECT (SELECT COUNT(*) FROM orders), (SELECT COUNT(*) FROM order_items),
		       (SELECT COUNT(*) FROM seat_allocations),
		       (SELECT COUNT(*) FROM orders o
		        WHERE o.seat_count <> (SELECT COUNT(*) FROM order_items i WHERE i.order_id=o.id)
		           OR o.seat_count <> (SELECT COUNT(*) FROM seat_allocations a WHERE a.order_id=o.id)
		           OR o.total_minor <> (SELECT COALESCE(SUM(i.unit_price_minor), 0) FROM order_items i WHERE i.order_id=o.id))
	`).Row().Scan(&orderCount, &itemCount, &allocCount, &inconsistent))
	assertEqual(t, "orders 行数", orders, orderCount)
	assertEqual(t, "order_items 行数", items, itemCount)
	assertEqual(t, "seat_allocations 行数", allocations, allocCount)
	assertEqual(t, "三表座位数及明细金额汇总一致", 0, inconsistent)
}

func verifyOrderDeadlock(t *testing.T, db *gorm.DB, _ *mysqldriver.Config) {
	policy := traffic.DefaultConfig()
	policy.Routes[traffic.Create] = traffic.Rule{Rate: 1, Burst: 1}
	limiter := traffic.New(policy, nil)
	base := reservationTestServer(t, db, limiter)
	before := reservationEngineErrors(t, db, 1213)
	holder := openReservationTransaction(t, db)
	lockReservationSeat(t, holder, 702)
	// 增大持锁事务的修改量，让只插入一笔临时订单的建单事务成为死锁牺牲者。
	requireOK(t, holder.Exec("INSERT INTO events (title, created_at, updated_at) SELECT CONCAT('锁权重-', id), UTC_TIMESTAMP(6), UTC_TIMESTAMP(6) FROM venue_seats").Error)
	pending := asyncReservation(t, base, "501", "deadlock", reservationPair)
	waitForReservationLock(t, db, "show_seats", "PRIMARY", 1)
	lockReservationSeat(t, holder, 701)
	requireOK(t, holder.Commit().Error)
	order := expectReservation(t, awaitReservation(t, pending), 201, "")
	assertEqual(t, "MySQL 实际发生一次 1213", before+1, reservationEngineErrors(t, db, 1213))
	assertEqual(t, "第一次临时订单 ID 已消耗", uint64(2), order.ID)
	assertEqual(t, "内部重试只扣一次 HTTP 额度", uint64(1), limiter.Stats().Routes["create"].Allowed)
	assertReservationTables(t, db, 1, 2, 2)
}

func verifyOrderLockTimeout(t *testing.T, db *gorm.DB, cfg *mysqldriver.Config) {
	short := cfg.Clone()
	short.Params = map[string]string{"innodb_lock_wait_timeout": "1"}
	base := reservationTestServer(t, openMySQL(t, short))
	before := reservationEngineErrors(t, db, 1205)
	holder := openReservationTransaction(t, db)
	lockReservationSeat(t, holder, 702)
	pending := asyncReservation(t, base, "501", "timeout", reservationPair)
	waitForReservationLock(t, db, "show_seats", "PRIMARY", 1)
	expectReservation(t, awaitReservation(t, pending), 503, "RESERVATION_RETRY")
	assertEqual(t, "实际 1205 次数等于重试上限", before+3, reservationEngineErrors(t, db, 1205))
	assertReservationTables(t, db, 0, 0, 0)
	requireOK(t, holder.Commit().Error)
	order := expectReservation(t, submitReservation(t.Context(), base, "501", "timeout", reservationPair), 201, "")
	assertEqual(t, "前三次临时行回滚", uint64(4), order.ID)
	assertReservationTables(t, db, 1, 2, 2)
}

func reservationEngineErrors(t *testing.T, db *gorm.DB, number int) int64 {
	t.Helper()
	var count int64
	requireOK(t, db.Raw("SELECT SUM_ERROR_RAISED FROM performance_schema.events_errors_summary_global_by_error WHERE ERROR_NUMBER=?", number).Row().Scan(&count))
	return count
}
