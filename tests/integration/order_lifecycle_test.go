//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/handler"
	"github.com/Zhang02xin/SeatFlow/internal/model"
	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"github.com/Zhang02xin/SeatFlow/internal/service"
	"github.com/Zhang02xin/SeatFlow/internal/worker"
	"github.com/gin-gonic/gin"
	mysqldriver "github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
)

func TestOrderLifecycle(t *testing.T) {
	cfg, _ := startMySQL(t)
	admin := openMySQL(t, cfg)
	for _, scenario := range []struct {
		name string
		run  func(*testing.T, *gorm.DB, *mysqldriver.Config)
	}{
		{"http_and_history", lifecycleHTTP},
		{"payment_boundary", lifecycleBoundary},
		{"pay_wins_cancel", func(t *testing.T, db *gorm.DB, cfg *mysqldriver.Config) {
			lifecycleCompetition(t, db, cfg, "pay", "cancel")
		}},
		{"cancel_wins_pay", func(t *testing.T, db *gorm.DB, cfg *mysqldriver.Config) {
			lifecycleCompetition(t, db, cfg, "cancel", "pay")
		}},
		{"pay_wins_expire", lifecyclePayBeforeDeadline},
		{"expire_wins_pay", func(t *testing.T, db *gorm.DB, cfg *mysqldriver.Config) {
			lifecycleCompetition(t, db, cfg, "expire", "pay")
		}},
		{"cross_deadline_waiting_for_order", lifecycleCrossDeadline},
		{"cancel_concurrent_rebook", func(t *testing.T, db *gorm.DB, cfg *mysqldriver.Config) {
			lifecycleRebookDuringRelease(t, db, cfg, "cancel")
		}},
		{"expire_concurrent_rebook", func(t *testing.T, db *gorm.DB, cfg *mysqldriver.Config) {
			lifecycleRebookDuringRelease(t, db, cfg, "expire")
		}},
		{"rollback_and_rebook", lifecycleRollback},
		{"real_deadlock", lifecycleDeadlock},
		{"real_lock_timeout", lifecycleLockTimeout},
		{"commit_recovery", lifecycleCommitRecovery},
		{"duplicate_workers", lifecycleDuplicateWorkers},
		{"worker_error_and_cursor", lifecycleWorkerCursor},
		{"restart_and_shutdown", lifecycleRestart},
		{"explain", lifecycleExplain},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			db, isolated := createSchema(t, admin, cfg, "lifecycle_"+scenario.name)
			requireOK(t, repository.InitializeSchema(t.Context(), db))
			createReservationFixture(t, db)
			scenario.run(t, db, isolated)
		})
	}
}

func newLifecycleService(db *gorm.DB) *service.OrderReservation {
	return service.NewOrderReservation(repository.NewOrderReservation(db))
}

func lifecycleServer(t *testing.T, db *gorm.DB) string {
	t.Helper()
	orders := newLifecycleService(db)
	router := gin.New()
	handler.RegisterOrderReservation(router, orders)
	handler.RegisterOrderLifecycle(router, orders)
	handler.RegisterSeatQueries(router, service.NewSeatQuery(repository.NewSeatQuery(db)))
	server := httptest.NewServer(router)
	t.Cleanup(func() { server.Close(); orders.WaitForTransactions() })
	return server.URL
}

func lifecycleRequest(ctx context.Context, base, method, path, buyer string) reservationHTTPResult {
	req, err := http.NewRequestWithContext(ctx, method, base+path, nil)
	if err != nil {
		return reservationHTTPResult{err: err}
	}
	req.Header.Set("X-Dev-Buyer-ID", buyer)
	response, err := (&http.Client{Timeout: 8 * time.Second, Transport: lifecycleHTTPTransport}).Do(req)
	if err != nil {
		return reservationHTTPResult{err: err}
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	return reservationHTTPResult{status: response.StatusCode, body: body, err: err}
}

var lifecycleHTTPTransport = &http.Transport{DisableKeepAlives: true}

func lifecycleAssert(t *testing.T, actual reservationHTTPResult, status int, code string, dest any) {
	t.Helper()
	requireOK(t, actual.err)
	if actual.status != status {
		t.Fatalf("预期 HTTP %d %s，实际 %d %s", status, code, actual.status, actual.body)
	}
	if code != "" {
		checkQueryError(t, actual.body, code)
	}
	if dest != nil {
		requireOK(t, json.Unmarshal(actual.body, dest))
	}
}

func orderPath(id uint64) string { return fmt.Sprintf("/api/v1/orders/%d", id) }

func seedLifecycleOrder(t *testing.T, db *gorm.DB, order, show, seat uint64, expires time.Time) {
	t.Helper()
	addAllocation(t, db, order, show, seat, "PENDING_PAYMENT", expires.Add(time.Minute))
}

func assertLifecycleState(t *testing.T, db *gorm.DB, id uint64, status string, allocations int64) model.Order {
	t.Helper()
	var order model.Order
	requireOK(t, db.First(&order, id).Error)
	assertEqual(t, "持久化状态", status, order.Status)
	assertEqual(t, "支付时间", status == "PAID", order.PaidAt != nil)
	assertEqual(t, "关闭时间", status == "CANCELLED" || status == "EXPIRED", order.ClosedAt != nil)
	var itemCount, allocCount int64
	requireOK(t, db.Model(&model.OrderItem{}).Where("order_id = ?", id).Count(&itemCount).Error)
	requireOK(t, db.Model(&model.SeatAllocation{}).Where("order_id = ?", id).Count(&allocCount).Error)
	assertEqual(t, "历史明细保持完整", int64(order.SeatCount), itemCount)
	assertEqual(t, "当前占用", allocations, allocCount)
	return order
}

func lifecycleHTTP(t *testing.T, db *gorm.DB, cfg *mysqldriver.Config) {
	now := reservationDBTime(t, db)
	seedLifecycleOrder(t, db, 801, 101, 701, now.Add(time.Minute))
	seedLifecycleOrder(t, db, 802, 101, 702, now.Add(time.Minute))
	seedLifecycleOrder(t, db, 803, 102, 701, now.Add(time.Minute))
	requireOK(t, db.Exec("UPDATE orders SET buyer_id=502 WHERE id=803").Error)
	requireOK(t, db.Exec("UPDATE events SET title='星海交响夜·改名' WHERE id=1").Error)
	requireOK(t, db.Exec("UPDATE show_seats SET price_minor=19000 WHERE showtime_id=101 AND seat_id=701").Error)

	t.Setenv("SEATFLOW_DEV_RESERVATION", "true")
	withServer(t, buildServer(t), cfg.FormatDSN(), "false", func(base string) {
		request := func(method, path, buyer string) reservationHTTPResult {
			return lifecycleRequest(t.Context(), base, method, path, buyer)
		}
		var page struct {
			Items      []service.OrderView
			NextCursor *string `json:"next_cursor"`
		}
		first := request("GET", "/api/v1/orders?limit=1", "501")
		lifecycleAssert(t, first, 200, "", &page)
		t.Logf("GET %s/api/v1/orders?limit=1 HTTP %d %s", base, first.status, first.body)
		if page.NextCursor == nil || len(page.Items) != 1 || page.Items[0].ID != 802 {
			t.Fatalf("相同创建时间应按订单 ID 倒序: %+v", page)
		}
		lifecycleAssert(t, request("GET", "/api/v1/orders?limit=1&cursor="+url.QueryEscape(*page.NextCursor), "501"), 200, "", &page)
		if page.NextCursor != nil || len(page.Items) != 1 || page.Items[0].ID != 801 {
			t.Fatalf("第二页不应重复或串购票人: %+v", page)
		}
		empty := request("GET", "/api/v1/orders", "999")
		lifecycleAssert(t, empty, 200, "", nil)
		assertEqual(t, "空列表", `{"items":[],"next_cursor":null}`, string(empty.body))
		for _, route := range []struct{ method, suffix string }{{"GET", ""}, {"POST", "/pay"}, {"POST", "/cancel"}} {
			lifecycleAssert(t, request(route.method, orderPath(801)+route.suffix, "502"), 404, "NOT_FOUND", nil)
		}
		var detail service.OrderView
		actual := request("GET", orderPath(801), "501")
		lifecycleAssert(t, actual, 200, "", &detail)
		t.Logf("GET %s%s HTTP %d %s", base, orderPath(801), actual.status, actual.body)
		assertEqual(t, "当前演出名", "星海交响夜·改名", detail.Event.Title)
		assertEqual(t, "原价快照", uint64(18000), detail.Items[0].UnitPriceMinor)
		assertEqual(t, "场地时区", "Asia/Shanghai", detail.Venue.TimeZone)
		assertEqual(t, "场次 ID", uint64(101), detail.Showtime.ID)

		paid := request("POST", orderPath(801)+"/pay", "501")
		lifecycleAssert(t, paid, 200, "", nil)
		t.Logf("POST %s%s/pay HTTP %d %s", base, orderPath(801), paid.status, paid.body)
		persisted := assertLifecycleState(t, db, 801, "PAID", 1)
		assertEqual(t, "重复支付返回相同时间", string(paid.body), string(request("POST", orderPath(801)+"/pay", "501").body))
		assertEqual(t, "重复支付保持更新时间", persisted.UpdatedAt, assertLifecycleState(t, db, 801, "PAID", 1).UpdatedAt)
		lifecycleAssert(t, request("POST", orderPath(801)+"/cancel", "501"), 409, "ORDER_STATE_CONFLICT", nil)
		var seatMap service.SeatMap
		getQuery(t, base, "/api/v1/showtimes/101/seats", 200, "", &seatMap, false)
		assertEqual(t, "已支付座位为 SOLD", "SOLD", seatMap.Seats[0].Status)

		cancelled := request("POST", orderPath(802)+"/cancel", "501")
		lifecycleAssert(t, cancelled, 200, "", nil)
		t.Logf("POST %s%s/cancel HTTP %d %s", base, orderPath(802), cancelled.status, cancelled.body)
		persisted = assertLifecycleState(t, db, 802, "CANCELLED", 0)
		assertEqual(t, "重复取消返回相同时间", string(cancelled.body), string(request("POST", orderPath(802)+"/cancel", "501").body))
		assertEqual(t, "重复取消保持更新时间", persisted.UpdatedAt, assertLifecycleState(t, db, 802, "CANCELLED", 0).UpdatedAt)
		lifecycleAssert(t, request("POST", orderPath(802)+"/pay", "501"), 409, "ORDER_STATE_CONFLICT", nil)
	})
}

func lifecycleBoundary(t *testing.T, db *gorm.DB, cfg *mysqldriver.Config) {
	deadline := reservationDBTime(t, db).Truncate(time.Second)
	for i, delta := range []time.Duration{-time.Microsecond, 0, time.Microsecond} {
		id, seat := uint64(801+i), uint64(701+i)
		seedLifecycleOrder(t, db, id, 101, seat, deadline)
		at := deadline.Add(delta)
		frozen := cfg.Clone()
		frozen.Params = map[string]string{"timestamp": fmt.Sprintf("%d.%06d", at.Unix(), at.Nanosecond()/1000)}
		session := openMySQL(t, frozen)
		assertEqual(t, "隔离库 UTC 时间", at, reservationDBTime(t, session))
		base := lifecycleServer(t, session)
		res := lifecycleRequest(t.Context(), base, "POST", orderPath(id)+"/pay", "501")
		t.Logf("支付时间相对截止 %v，HTTP %d %s", delta, res.status, res.body)
		if delta < 0 {
			var state service.OrderState
			lifecycleAssert(t, res, 200, "", &state)
			assertEqual(t, "使用数据库时间写入", at, *state.PaidAt)
			assertLifecycleState(t, db, id, "PAID", 1)
		} else {
			lifecycleAssert(t, res, 409, "ORDER_EXPIRED", nil)
			assertLifecycleState(t, db, id, "PENDING_PAYMENT", 1)
			if delta == 0 {
				changed, err := newLifecycleService(session).Expire(t.Context(), id)
				requireOK(t, err)
				assertEqual(t, "恰好到期可释放", true, changed)
				assertEqual(t, "关闭时间", at, *assertLifecycleState(t, db, id, "EXPIRED", 0).ClosedAt)
				lifecycleAssert(t, lifecycleRequest(t.Context(), base, "POST", orderPath(id)+"/cancel", "501"), 409, "ORDER_EXPIRED", nil)
			} else {
				lifecycleAssert(t, lifecycleRequest(t.Context(), base, "POST", orderPath(id)+"/cancel", "501"), 200, "", nil)
				assertLifecycleState(t, db, id, "CANCELLED", 0)
			}
		}
	}
}

func lifecycleCompetition(t *testing.T, db *gorm.DB, cfg *mysqldriver.Config, first, second string) {
	deadline := reservationDBTime(t, db).Add(time.Minute)
	if first == "expire" {
		deadline = deadline.Add(-2 * time.Minute)
	}
	seedLifecycleOrder(t, db, 801, 101, 701, deadline)
	gated, waiting, release := pauseLifecycleCommit(t, cfg)
	holder := openReservationTransaction(t, db)
	// 库存被独立事务排他锁定期间，第一笔迁移仍必须完成写入。
	lockReservationSeat(t, holder, 701)
	start := func(db *gorm.DB, action string) <-chan reservationHTTPResult {
		base := lifecycleServer(t, db)
		done := make(chan reservationHTTPResult, 1)
		go func() {
			if action == "expire" {
				changed, err := newLifecycleService(db).Expire(t.Context(), 801)
				done <- reservationHTTPResult{status: map[bool]int{true: 201, false: 200}[changed], err: err}
				return
			}
			done <- lifecycleRequest(t.Context(), base, "POST", orderPath(801)+"/"+action, "501")
		}()
		return done
	}
	a := start(gated, first)
	awaitLifecycleCommit(t, waiting)
	b := start(db, second)
	var loser reservationHTTPResult
	if second == "expire" {
		select {
		case loser = <-b:
		case <-time.After(time.Second):
			t.Fatal("到期任务未跳过已锁定的订单")
		}
	} else {
		waitForReservationLock(t, db, "orders", "PRIMARY", 1)
	}
	release()
	winner := awaitReservation(t, a)
	if second != "expire" {
		loser = awaitReservation(t, b)
	}
	requireOK(t, holder.Commit().Error)
	requireOK(t, winner.err)
	requireOK(t, loser.err)
	if first == "expire" {
		assertEqual(t, "到期事务完成释放", 201, winner.status)
		lifecycleAssert(t, loser, 409, "ORDER_EXPIRED", nil)
		assertLifecycleState(t, db, 801, "EXPIRED", 0)
	} else {
		lifecycleAssert(t, winner, 200, "", nil)
		if second == "expire" {
			assertEqual(t, "到期任务看到终态而跳过", 200, loser.status)
		} else {
			lifecycleAssert(t, loser, 409, "ORDER_STATE_CONFLICT", nil)
		}
		if first == "pay" {
			assertLifecycleState(t, db, 801, "PAID", 1)
		} else {
			assertLifecycleState(t, db, 801, "CANCELLED", 0)
		}
	}
	t.Logf("库存排他锁未阻塞迁移，观察到第二操作等待订单锁。%s 结果 %d，%s 结果 %d", first, winner.status, second, loser.status)
}

func lockLifecycleOrder(t *testing.T, tx *gorm.DB, orderID uint64) {
	t.Helper()
	var id uint64
	requireOK(t, tx.Raw("SELECT id FROM orders WHERE id=? FOR UPDATE", orderID).Row().Scan(&id))
}

func lockLifecycleAllocation(t *testing.T, tx *gorm.DB) {
	t.Helper()
	var id uint64
	requireOK(t, tx.Raw("SELECT order_id FROM seat_allocations WHERE showtime_id=101 AND seat_id=701 FOR UPDATE").Row().Scan(&id))
}

func lifecycleCrossDeadline(t *testing.T, db *gorm.DB, _ *mysqldriver.Config) {
	deadline := reservationDBTime(t, db).Add(1400 * time.Millisecond)
	seedLifecycleOrder(t, db, 801, 101, 701, deadline)
	holder := openReservationTransaction(t, db)
	lockLifecycleOrder(t, holder, 801)
	base := lifecycleServer(t, db)
	done := make(chan reservationHTTPResult, 1)
	go func() { done <- lifecycleRequest(t.Context(), base, "POST", orderPath(801)+"/pay", "501") }()
	waitForReservationLock(t, db, "orders", "PRIMARY", 1)
	if !reservationDBTime(t, db).Before(deadline) {
		t.Fatal("支付未在截止前阻塞")
	}
	waitReservationCondition(t, "等待数据库 UTC 到达截止时间", func(ctx context.Context) bool {
		return !reservationDBTime(t, db.WithContext(ctx)).Before(deadline)
	})
	requireOK(t, holder.Commit().Error)
	lifecycleAssert(t, awaitReservation(t, done), 409, "ORDER_EXPIRED", nil)
	assertLifecycleState(t, db, 801, "PENDING_PAYMENT", 1)
	changed, err := newLifecycleService(db).Expire(t.Context(), 801)
	requireOK(t, err)
	assertEqual(t, "到期释放成功", true, changed)
	assertLifecycleState(t, db, 801, "EXPIRED", 0)
}

func lifecycleRebookDuringRelease(t *testing.T, db *gorm.DB, cfg *mysqldriver.Config, action string) {
	base := reservationTestServer(t, db)
	old := expectReservation(t, submitReservation(t.Context(), base, "501", "old-order", reservationPair), 201, "")
	if action == "expire" {
		requireOK(t, db.Exec("UPDATE orders SET created_at = ?, expires_at = ? WHERE id = ?",
			old.CreatedAt.Add(-time.Hour), old.CreatedAt.Add(-time.Minute), old.ID).Error)
	}
	gated, waiting, release := pauseLifecycleCommit(t, cfg)
	closing := newLifecycleService(gated)
	closed := make(chan error, 1)
	go func() {
		if action == "expire" {
			_, err := closing.Expire(t.Context(), old.ID)
			closed <- err
			return
		}
		_, err := closing.Cancel(t.Context(), 501, old.ID)
		closed <- err
	}()
	awaitLifecycleCommit(t, waiting)
	fresh := asyncReservation(t, base, "502", "replacement-order", reservationPair)
	waitForReservationLock(t, db, "seat_allocations", "PRIMARY", 1)
	assertLifecycleState(t, db, old.ID, "PENDING_PAYMENT", 2)
	release()
	requireOK(t, <-closed)
	replacement := expectReservation(t, awaitReservation(t, fresh), 201, "")
	status := "CANCELLED"
	if action == "expire" {
		status = "EXPIRED"
	}
	changed, err := newLifecycleService(db).Expire(t.Context(), old.ID)
	requireOK(t, err)
	assertEqual(t, "旧任务跳过", false, changed)
	assertLifecycleState(t, db, old.ID, status, 0)
	assertLifecycleState(t, db, replacement.ID, "PENDING_PAYMENT", 2)
}

func lifecycleRollback(t *testing.T, db *gorm.DB, _ *mysqldriver.Config) {
	base := lifecycleServer(t, db)
	first := expectReservation(t, submitReservation(t.Context(), base, "501", "lifecycle-replay", reservationPair), 201, "")
	initial := assertLifecycleState(t, db, first.ID, "PENDING_PAYMENT", 2)
	// 触发器在 UPDATE 时验证 DELETE 已执行，再故意拒绝更新。
	requireOK(t, db.Exec(`CREATE TRIGGER fail_close AFTER UPDATE ON orders FOR EACH ROW
		BEGIN IF NEW.status='CANCELLED' THEN
		  IF EXISTS (SELECT 1 FROM seat_allocations WHERE order_id=NEW.id) THEN
		    SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='仍有占用';
		  ELSE SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='测试删除之后失败';
		  END IF;
		END IF; END`).Error)
	_, err := newLifecycleService(db).Cancel(t.Context(), 501, first.ID)
	if err == nil || !strings.Contains(err.Error(), "测试删除之后失败") {
		t.Fatalf("预期删除占用后的真实 MySQL 故障，实际 %v", err)
	}
	assertEqual(t, "回滚保持更新时间", initial.UpdatedAt, assertLifecycleState(t, db, first.ID, "PENDING_PAYMENT", 2).UpdatedAt)
	requireOK(t, db.Exec("DROP TRIGGER fail_close").Error)
	requireOK(t, db.Exec("UPDATE orders SET created_at = ?, expires_at = ? WHERE id = ?", initial.CreatedAt.Add(-time.Hour), initial.CreatedAt.Add(-time.Minute), first.ID).Error)
	serviceLayer := newLifecycleService(db)
	changed, err := serviceLayer.Expire(t.Context(), first.ID)
	requireOK(t, err)
	assertEqual(t, "首次到期", true, changed)
	old := assertLifecycleState(t, db, first.ID, "EXPIRED", 0)
	other := expectReservation(t, submitReservation(t.Context(), base, "502", "lifecycle-new", reservationPair), 201, "")
	changed, err = serviceLayer.Expire(t.Context(), first.ID)
	requireOK(t, err)
	assertEqual(t, "旧任务跳过", false, changed)
	assertEqual(t, "原关闭时间不变", *old.ClosedAt, *assertLifecycleState(t, db, first.ID, "EXPIRED", 0).ClosedAt)
	assertLifecycleState(t, db, other.ID, "PENDING_PAYMENT", 2)
	var ownerCount int
	requireOK(t, db.Raw("SELECT COUNT(*) FROM seat_allocations WHERE showtime_id=101 AND seat_id IN (701,702) AND order_id=?", other.ID).Row().Scan(&ownerCount))
	assertEqual(t, "两座只归新订单", 2, ownerCount)
	replay := expectReservation(t, submitReservation(t.Context(), base, "501", "lifecycle-replay", reservationPair), 200, "")
	assertEqual(t, "建单重放返回当前终态", "EXPIRED", replay.Status)
	assertEqual(t, "建单重放返回原 ID", first.ID, replay.ID)
	assertEqual(t, "建单重放返回历史原价", first.TotalMinor, replay.TotalMinor)
}

func lifecycleDeadlock(t *testing.T, db *gorm.DB, _ *mysqldriver.Config) {
	seedLifecycleOrder(t, db, 801, 101, 701, reservationDBTime(t, db).Add(time.Minute))
	base := lifecycleServer(t, db)
	before := reservationEngineErrors(t, db, 1213)
	holder := openReservationTransaction(t, db)
	lockLifecycleAllocation(t, holder)
	requireOK(t, holder.Exec("INSERT INTO events (title, created_at, updated_at) SELECT CONCAT('锁权重-', id), UTC_TIMESTAMP(6), UTC_TIMESTAMP(6) FROM venue_seats").Error)
	done := make(chan reservationHTTPResult, 1)
	go func() { done <- lifecycleRequest(t.Context(), base, "POST", orderPath(801)+"/cancel", "501") }()
	waitForReservationLock(t, db, "seat_allocations", "PRIMARY", 1)
	lockLifecycleOrder(t, holder, 801)
	requireOK(t, holder.Commit().Error)
	lifecycleAssert(t, awaitReservation(t, done), 200, "", nil)
	assertEqual(t, "真实 MySQL 1213", before+1, reservationEngineErrors(t, db, 1213))
	assertLifecycleState(t, db, 801, "CANCELLED", 0)
}

func lifecycleLockTimeout(t *testing.T, db *gorm.DB, cfg *mysqldriver.Config) {
	seedLifecycleOrder(t, db, 801, 101, 701, reservationDBTime(t, db).Add(time.Minute))
	short := cfg.Clone()
	short.Params = map[string]string{"innodb_lock_wait_timeout": "1"}
	base := lifecycleServer(t, openMySQL(t, short))
	before := reservationEngineErrors(t, db, 1205)
	holder := openReservationTransaction(t, db)
	lockLifecycleAllocation(t, holder)
	done := make(chan reservationHTTPResult, 1)
	go func() { done <- lifecycleRequest(t.Context(), base, "POST", orderPath(801)+"/cancel", "501") }()
	waitForReservationLock(t, db, "seat_allocations", "PRIMARY", 1)
	lifecycleAssert(t, awaitReservation(t, done), 503, "ORDER_TRANSITION_RETRY", nil)
	assertEqual(t, "真实 MySQL 1205 恰好三次", before+3, reservationEngineErrors(t, db, 1205))
	assertLifecycleState(t, db, 801, "PENDING_PAYMENT", 1)
	requireOK(t, holder.Commit().Error)
	lifecycleAssert(t, lifecycleRequest(t.Context(), base, "POST", orderPath(801)+"/cancel", "501"), 200, "", nil)
	assertLifecycleState(t, db, 801, "CANCELLED", 0)
}

func newLifecycleWorker(db *gorm.DB) *worker.OrderExpiration {
	repo := repository.NewOrderReservation(db)
	return worker.NewOrderExpiration(repo, service.NewOrderReservation(repo))
}
