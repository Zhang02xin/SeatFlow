//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/model"
	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"github.com/Zhang02xin/SeatFlow/internal/service"
)

func TestComposeMultiInstance(t *testing.T) {
	if os.Getenv("SEATFLOW_COMPOSE_TEST") != "true" {
		t.Skip("需要 3.4 Docker 镜像，设置 SEATFLOW_COMPOSE_TEST=true")
	}
	f := startComposeFixture(t)
	ctx := t.Context()
	cutoff := reservationDBTime(t, f.db)

	t.Run("跨实例可选快照", func(t *testing.T) {
		for _, suffix := range []string{"", "?include=layout"} {
			path := "/api/v1/showtimes/2012/seat-availability" + suffix
			first := f.direct(ctx, "a", http.MethodGet, path, "", "", "", true)
			second := f.direct(ctx, "b", http.MethodGet, path, "", "", "", true)
			checkCompose(t, first, 200)
			checkCompose(t, second, 200)
			assertEqual(t, "跨实例读取同形态可选快照", string(first.body), string(second.body))
		}
	})

	t.Run("统一入口和共享额度", func(t *testing.T) {
		hits := map[string]int{}
		for range 12 {
			response := f.request(ctx, http.MethodGet, "/api/v1/events", "", "", "", http.Header{"X-SeatFlow-Proxy-Key": {"forged"}})
			checkCompose(t, response, 200)
			hits[response.instance]++
		}
		if hits["a"] == 0 || hits["b"] == 0 {
			t.Fatalf("两实例均应接收请求: %v", hits)
		}
		t.Logf("轮询分配: %+v", hits)
		checkCompose(t, f.request(ctx, http.MethodGet, "/", "", "", "", http.Header{"Host": {"outside.invalid"}}), 421)
		checkCompose(t, f.request(ctx, http.MethodGet, "/internal/load/pool", "", "", "", nil), 404)
		checkCompose(t, f.direct(ctx, "a", http.MethodGet, "/internal/load/pool", "", "", "", true), 404)
		checkCompose(t, f.direct(ctx, "a", http.MethodGet, "/api/v1/events", "", "", "", false), 403)

		var snapshots [2]service.SeatMap
		for i, side := range []string{"a", "b"} {
			result := f.direct(ctx, side, http.MethodGet, "/api/v1/showtimes/2012/seats", "", "", "", true)
			checkCompose(t, result, 200)
			requireOK(t, json.Unmarshal(result.body, &snapshots[i]))
		}
		assertEqual(t, "跨实例读取同一个 Redis 座位快照", snapshots[0].SnapshotAt, snapshots[1].SnapshotAt)
		body := composeSeats(2012, 1016)
		first := composeReservation(t, f.direct(ctx, "a", http.MethodPost, "/api/v1/orders", "501", "cross-key", body, true), 201)
		replay := composeReservation(t, f.direct(ctx, "b", http.MethodPost, "/api/v1/orders", "501", "cross-key", body, true), 200)
		assertEqual(t, "跨实例重放使用同一订单", first.ID, replay.ID)
		checkCompose(t, f.direct(ctx, "b", http.MethodPost, "/api/v1/orders", "502", "shared-reject", composeSeats(2012, 1017), true), 429)
		f.assertKeyAbsent(t, "shared-reject")

		f.run(t, "stop", "redis")
		checkCompose(t, f.request(ctx, http.MethodGet, "/readyz", "", "", "", nil), 200)
		// 每实例回退突发只能通过一笔，数据库继续裁决。
		fallbackA := composeReservation(t, f.direct(ctx, "a", http.MethodPost, "/api/v1/orders", "501", "fallback-a", composeSeats(2041, 1016), true), 201)
		checkCompose(t, f.direct(ctx, "a", http.MethodPost, "/api/v1/orders", "501", "fallback-reject", composeSeats(2041, 1017), true), 429)
		fallbackB := composeReservation(t, f.direct(ctx, "b", http.MethodPost, "/api/v1/orders", "502", "fallback-b", composeSeats(2041, 1018), true), 201)
		f.assertKeyAbsent(t, "fallback-reject")
		f.run(t, "up", "-d", "--wait", "redis")
		for i, order := range []service.Reservation{first, fallbackA, fallbackB} {
			buyer := "501"
			if i == 2 {
				buyer = "502"
			}
			checkCompose(t, f.request(ctx, http.MethodPost, orderPath(order.ID)+"/cancel", buyer, "", "", nil), 200)
		}
	})

	f.setEnv("SEATFLOW_RATE_CREATE_SHOW", "900:120")
	f.run(t, "up", "--no-build", "-d", "--wait", "--force-recreate", "seatflow-a", "seatflow-b")
	waitForMessage(t, 8*time.Second, func() bool { return f.request(ctx, http.MethodGet, "/readyz", "", "", "", nil).status == 200 })
	t.Run("就绪只依赖 MySQL", func(t *testing.T) {
		f.run(t, "stop", "kafka")
		checkCompose(t, f.request(ctx, http.MethodGet, "/readyz", "", "", "", nil), 200)
		order := composeReservation(t, f.request(ctx, http.MethodPost, "/api/v1/orders", "501", "kafka-offline", composeSeats(2021, 1024), nil), 201)
		checkCompose(t, f.request(ctx, http.MethodPost, orderPath(order.ID)+"/cancel", "501", "", "", nil), 200)
		f.run(t, "up", "--no-build", "-d", "--wait", "kafka")
		f.run(t, "stop", "mysql")
		checkCompose(t, f.direct(ctx, "a", http.MethodGet, "/healthz", "", "", "", false), 200)
		checkCompose(t, f.request(ctx, http.MethodGet, "/readyz", "", "", "", nil), 503)
		f.run(t, "up", "--no-build", "-d", "--wait", "mysql")
		waitForMessage(t, 8*time.Second, func() bool { return f.request(ctx, http.MethodGet, "/readyz", "", "", "", nil).status == 200 })
	})
	if os.Getenv("SEATFLOW_COMPOSE_BROWSER") == "true" {
		cmd := exec.CommandContext(ctx, "npm", "run", "test:e2e", "--", "deployment.spec.ts")
		cmd.Dir = "../../../SeatFlow-Web"
		cmd.Env = append(os.Environ(), "SEATFLOW_WEB_ORIGIN="+f.base, "SEATFLOW_COMPOSE_BROWSER=true")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("统一入口浏览器验收: %v %s", err, out)
		}
		t.Log(string(out))
	}
	t.Run("并发交易和跳锁回收", func(t *testing.T) {
		results := make(chan composeResponse, 2)
		for _, side := range []string{"a", "b"} {
			go func() {
				results <- f.direct(ctx, side, http.MethodPost, "/api/v1/orders", "50"+map[string]string{"a": "1", "b": "2"}[side], "hot-"+side, composeSeats(2012, 1016), true)
			}()
		}
		var winner service.Reservation
		winnerBuyer := ""
		for range 2 {
			r := <-results
			if r.status == 201 {
				if winner.ID != 0 {
					t.Fatal("同一座位出现两次建单成功")
				}
				winner = composeReservation(t, r, 201)
				winnerBuyer = map[string]string{"a": "501", "b": "502"}[r.instance]
			} else {
				checkCompose(t, r, 409)
			}
		}
		if winner.ID == 0 {
			t.Fatal("没有同座胜者")
		}
		for side, action := range map[string]string{"a": "pay", "b": "cancel"} {
			go func() {
				results <- f.direct(ctx, side, http.MethodPost, orderPath(winner.ID)+"/"+action, winnerBuyer, "", "", true)
			}()
		}
		a, b := <-results, <-results
		if !((a.status == 200 && b.status == 409) || (a.status == 409 && b.status == 200)) {
			t.Fatalf("支付取消竞争: %+v %+v", a, b)
		}
		first := composeReservation(t, f.direct(ctx, "a", http.MethodPost, "/api/v1/orders", "501", "locked-expiry", composeSeats(2012, 1021), true), 201)
		second := composeReservation(t, f.direct(ctx, "b", http.MethodPost, "/api/v1/orders", "501", "ordinary-expiry", composeSeats(2012, 1022), true), 201)
		requireOK(t, f.db.Exec("UPDATE orders SET created_at=UTC_TIMESTAMP(6)-INTERVAL 5 MINUTE,expires_at=UTC_TIMESTAMP(6)+INTERVAL 1 SECOND WHERE id IN (?,?)", first.ID, second.ID).Error)
		holder := openReservationTransaction(t, f.db)
		lockLifecycleOrder(t, holder, first.ID)
		waitForMessage(t, 8*time.Second, func() bool { return f.orderStatus(t, second.ID) == "EXPIRED" })
		assertLifecycleState(t, f.db, first.ID, "PENDING_PAYMENT", 1)
		requireOK(t, holder.Commit().Error)
		// 解锁后到期 Worker、迟到的支付与主动取消可同时发起，终态只能出现一次。
		go func() {
			results <- f.direct(ctx, "a", http.MethodPost, orderPath(first.ID)+"/pay", "501", "", "", true)
		}()
		go func() {
			results <- f.direct(ctx, "b", http.MethodPost, orderPath(first.ID)+"/cancel", "501", "", "", true)
		}()
		for range 2 {
			r := <-results
			if r.instance == "a" {
				checkCompose(t, r, 409)
			} else if r.status != 200 {
				checkCompose(t, r, 409)
			}
		}
		waitForMessage(t, 8*time.Second, func() bool { return f.orderStatus(t, first.ID) != "PENDING_PAYMENT" })
		assertLifecycleState(t, f.db, first.ID, f.orderStatus(t, first.ID), 0)
	})
	t.Run("实例强杀回滚且入口续流", func(t *testing.T) { f.killUncommitted(t) })
	t.Run("Kafka 确认和 Offset 故障窗口", func(t *testing.T) { f.kafkaWindows(t, cutoff) })
	t.Run("同总预算单双实例", func(t *testing.T) { f.compare(t, cutoff) })
	f.audit(t, cutoff)
}

func (f *composeFixture) orderStatus(t *testing.T, id uint64) string {
	t.Helper()
	var status string
	requireOK(t, f.db.Raw("SELECT status FROM orders WHERE id=?", id).Row().Scan(&status))
	return status
}

func (f *composeFixture) assertKeyAbsent(t *testing.T, key string) {
	t.Helper()
	var count int
	requireOK(t, f.db.Raw("SELECT COUNT(*) FROM orders WHERE request_key=?", key).Row().Scan(&count))
	assertEqual(t, "订单请求无残留", 0, count)
}

func (f *composeFixture) killUncommitted(t *testing.T) {
	ctx := t.Context()
	holder := openReservationTransaction(t, f.db)
	var seat uint64
	requireOK(t, holder.Raw("SELECT seat_id FROM show_seats WHERE showtime_id=2012 AND seat_id=1018 FOR UPDATE").Row().Scan(&seat))
	owners := map[string]string{}
	for _, side := range []string{"a", "b"} {
		id := f.run(t, "ps", "-q", "seatflow-"+side)
		format := fmt.Sprintf(`{{with index .NetworkSettings.Networks "%s_default"}}{{.IPAddress}}{{end}}`, f.name)
		cmd := exec.CommandContext(ctx, "docker", "inspect", "--format", format, id)
		out, err := cmd.CombinedOutput()
		requireOK(t, err)
		owners[strings.TrimSpace(string(out))] = side
		owners[f.name+"-seatflow-"+side+"-1"] = side
	}
	inflight := make(chan composeResponse, 1)
	go func() {
		inflight <- f.request(ctx, http.MethodPost, "/api/v1/orders", "501", "killed-tx", composeSeats(2012, 1018), nil)
	}()
	var owner string
	waitReservationCondition(t, "等待真实旧事务进入库存行锁", func(ctx context.Context) bool {
		err := f.db.WithContext(ctx).Raw(`SELECT SUBSTRING_INDEX(t.PROCESSLIST_HOST,':',1)
			FROM performance_schema.data_lock_waits w JOIN performance_schema.data_locks l
			 ON l.ENGINE_LOCK_ID=w.REQUESTING_ENGINE_LOCK_ID
			JOIN performance_schema.threads t ON t.THREAD_ID=w.REQUESTING_THREAD_ID
			WHERE l.OBJECT_SCHEMA=DATABASE() AND l.OBJECT_NAME='show_seats' LIMIT 1`).Row().Scan(&owner)
		owner = strings.SplitN(owner, "."+f.name+"_default", 2)[0]
		return err == nil && owners[owner] != ""
	})
	side := owners[owner]
	f.run(t, "kill", "-s", "SIGKILL", "seatflow-"+side)
	checkCompose(t, <-inflight, 502)
	f.assertKeyAbsent(t, "killed-tx")
	requireOK(t, holder.Rollback().Error)
	var survivor string
	waitForMessage(t, 8*time.Second, func() bool {
		r := f.request(ctx, http.MethodGet, "/api/v1/events", "", "", "", nil)
		survivor = r.instance
		return r.status == 200 && survivor != side && survivor != ""
	})
	retried := composeReservation(t, f.direct(ctx, survivor, http.MethodPost, "/api/v1/orders", "501", "killed-tx", composeSeats(2012, 1018), true), 201)
	checkCompose(t, f.direct(ctx, survivor, http.MethodPost, orderPath(retried.ID)+"/cancel", "501", "", "", true), 200)
	f.run(t, "up", "--no-build", "-d", "--wait", "seatflow-"+side)
	t.Logf("强杀 %s 后未提交建单回滚，Nginx 读流量转至 %s，显式同键重试成功", side, survivor)
}

func (f *composeFixture) audit(t *testing.T, cutoff time.Time) {
	t.Helper()
	db, err := f.db.DB()
	requireOK(t, err)
	waitForMessage(t, 50*time.Second, func() bool {
		a, err := repository.AuditNotifications(t.Context(), db, cutoff)
		return err == nil && a.Terminal > 0 && a.Unnotified == 0 && a.MissingDurable+a.OutboxMismatch+a.NotificationMismatch == 0 && f.outboxPending(t) == 0
	})
	tx, err := db.BeginTx(t.Context(), nil)
	requireOK(t, err)
	defer tx.Rollback()
	a, err := repository.AuditInventory(t.Context(), tx)
	requireOK(t, err)
	assertEqual(t, "库存与订单不变量", 0, a.DuplicateSeats+a.DuplicateKeys+a.InvalidOwner+a.WrongHolds+a.WrongItems+a.WrongTotal+a.WrongTime)
	n, err := repository.AuditNotifications(t.Context(), tx, cutoff)
	requireOK(t, err)
	assertEqual(t, "通知审计", int64(0), n.MissingDurable+n.Unnotified+n.OutboxMismatch+n.NotificationMismatch)
	t.Logf("一致性审计 orders=%d inventory=%+v notifications=%+v", a.OrderCount, a, n)
}

func (f *composeFixture) outboxPending(t *testing.T) int {
	t.Helper()
	var count int
	requireOK(t, f.db.Raw("SELECT COUNT(*) FROM order_outbox WHERE state<>'SENT'").Row().Scan(&count))
	return count
}

func (f *composeFixture) forceNewTerminal(t *testing.T, buyer, show, seat uint64, key string) model.Order {
	t.Helper()
	s := service.NewOrderReservation(repository.NewOrderReservation(f.db))
	s.EnableTerminalEvents()
	order, _, err := s.Create(t.Context(), service.ReservationRequest{BuyerID: buyer, ShowtimeID: show, SeatIDs: []uint64{seat}, RequestKey: key})
	requireOK(t, err)
	_, err = s.Cancel(t.Context(), buyer, order.ID)
	requireOK(t, err)
	var result model.Order
	requireOK(t, f.db.First(&result, order.ID).Error)
	return result
}

func requireLeaseFenced(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, repository.ErrLeaseLost) {
		t.Fatalf("旧租约写回应被拒绝: %v", err)
	}
}

func poolLimits(t *testing.T, f *composeFixture, sides ...string) int {
	t.Helper()
	var total int
	for _, side := range sides {
		var s struct{ MaxOpenConnections int }
		f.metrics(t, "seatflow-"+side, "pool", &s)
		total += s.MaxOpenConnections
	}
	return total
}

func requestCountsString(counts map[string]int) string {
	data, _ := json.Marshal(counts)
	return fmt.Sprintf("%s", data)
}
