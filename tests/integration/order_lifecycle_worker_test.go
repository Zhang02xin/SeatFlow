//go:build integration

package integration

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/model"
	"github.com/Zhang02xin/SeatFlow/internal/repository"
	mysqldriver "github.com/go-sql-driver/mysql"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func lifecyclePayBeforeDeadline(t *testing.T, db *gorm.DB, cfg *mysqldriver.Config) {
	deadline := reservationDBTime(t, db).Add(1500 * time.Millisecond)
	seedLifecycleOrder(t, db, 801, 101, 701, deadline)
	gated, waiting, release := pauseLifecycleCommit(t, cfg)
	base := lifecycleServer(t, gated)
	pay := make(chan reservationHTTPResult, 1)
	go func() { pay <- lifecycleRequest(t.Context(), base, "POST", orderPath(801)+"/pay", "501") }()
	awaitLifecycleCommit(t, waiting)
	waitReservationCondition(t, "到达数据库截止时间", func(ctx context.Context) bool {
		return !reservationDBTime(t, db.WithContext(ctx)).Before(deadline)
	})
	scanner := newLifecycleWorker(db)
	done := make(chan error, 1)
	go func() { done <- scanner.ScanOnce(t.Context()) }()
	waitForReservationLock(t, db, "orders", "PRIMARY", 1)
	release()
	lifecycleAssert(t, awaitReservation(t, pay), 200, "", nil)
	requireOK(t, <-done)
	order := assertLifecycleState(t, db, 801, "PAID", 1)
	if !order.PaidAt.Before(deadline) {
		t.Fatalf("确认时间应早于截止: %v >= %v", order.PaidAt, deadline)
	}
	t.Log("截止前完成支付判定并暂停真实 COMMIT，截止后 Worker 实际扫描到候选并等待订单锁；支付提交后 Worker 跳过")
}

func pauseLifecycleCommit(t *testing.T, cfg *mysqldriver.Config) (*gorm.DB, <-chan struct{}, func()) {
	t.Helper()
	raw := cfg.Clone()
	raw.ParseTime, raw.Loc = true, time.UTC
	connector, err := mysqldriver.NewConnector(raw)
	requireOK(t, err)
	waiting, release := make(chan struct{}), make(chan struct{})
	gate := &lostAckConnector{Connector: connector, beforeCommit: waiting, allowCommit: release}
	pool := sql.OpenDB(gate)
	t.Cleanup(func() { requireOK(t, pool.Close()) })
	gated, err := gorm.Open(gormmysql.New(gormmysql.Config{Conn: pool}), &gorm.Config{})
	requireOK(t, err)
	resume := func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}
	t.Cleanup(resume)
	return gated, waiting, resume
}

func awaitLifecycleCommit(t *testing.T, waiting <-chan struct{}) {
	t.Helper()
	select {
	case <-waiting:
	case <-time.After(4 * time.Second):
		t.Fatal("未进入提交")
	}
}

func lifecycleCommitRecovery(t *testing.T, db *gorm.DB, cfg *mysqldriver.Config) {
	for i, name := range []string{"committed", "pending", "competing_terminal"} {
		t.Run(name, func(t *testing.T) {
			id, seat := uint64(801+i), uint64(701+i)
			seedLifecycleOrder(t, db, id, 101, seat, reservationDBTime(t, db).Add(time.Minute))
			raw := cfg.Clone()
			raw.ParseTime, raw.Loc = true, time.UTC
			conn, err := mysqldriver.NewConnector(raw)
			requireOK(t, err)
			fault := &lostAckConnector{Connector: conn, committed: name == "committed"}
			pool := sql.OpenDB(fault)
			t.Cleanup(func() { requireOK(t, pool.Close()) })
			faultDB, err := gorm.Open(gormmysql.New(gormmysql.Config{Conn: pool}), &gorm.Config{})
			requireOK(t, err)
			base := lifecycleServer(t, faultDB)
			if name == "competing_terminal" {
				// 使用可关闭的本地信号，避免在断言失败时留下等待中的故障连接。
				rolledBack, released := make(chan struct{}), make(chan struct{})
				fault.committedSignal, fault.releaseAck = rolledBack, released
				t.Cleanup(func() {
					select {
					case <-released:
					default:
						close(released)
					}
				})
				done := make(chan reservationHTTPResult, 1)
				go func() { done <- lifecycleRequest(t.Context(), base, "POST", orderPath(id)+"/pay", "501") }()
				select {
				case <-rolledBack:
				case <-time.After(4 * time.Second):
					t.Fatal("未收到真实回滚信号")
				}
				_, err := newLifecycleService(db).Cancel(t.Context(), 501, id)
				requireOK(t, err)
				close(released)
				lifecycleAssert(t, awaitReservation(t, done), 409, "ORDER_STATE_CONFLICT", nil)
				assertLifecycleState(t, db, id, "CANCELLED", 0)
			} else {
				result := lifecycleRequest(t.Context(), base, "POST", orderPath(id)+"/pay", "501")
				if name == "committed" {
					lifecycleAssert(t, result, 200, "", nil)
					assertLifecycleState(t, db, id, "PAID", 1)
					retry := lifecycleRequest(t.Context(), base, "POST", orderPath(id)+"/pay", "501")
					assertEqual(t, "原支付时间不变", string(result.body), string(retry.body))
				} else {
					lifecycleAssert(t, result, 503, "ORDER_RESULT_UNKNOWN", nil)
					assertLifecycleState(t, db, id, "PENDING_PAYMENT", 1)
					assertEqual(t, "未知时未自动重跑", int32(1), fault.attempts.Load())
					lifecycleAssert(t, lifecycleRequest(t.Context(), base, "POST", orderPath(id)+"/pay", "501"), 200, "", nil)
					assertLifecycleState(t, db, id, "PAID", 1)
				}
			}
			if fault.connections.Load() < 2 {
				t.Fatal("故障后应通过新连接核对提交结果")
			}
		})
	}
}

func lifecycleDuplicateWorkers(t *testing.T, db *gorm.DB, _ *mysqldriver.Config) {
	seedLifecycleOrder(t, db, 801, 101, 701, reservationDBTime(t, db).Add(-time.Minute))
	holder := openReservationTransaction(t, db)
	lockLifecycleOrder(t, holder, 801)
	left, right := newLifecycleWorker(db), newLifecycleWorker(db)
	a, b := make(chan error, 1), make(chan error, 1)
	go func() { a <- left.ScanOnce(t.Context()) }()
	waitForReservationLock(t, db, "orders", "PRIMARY", 1)
	go func() { b <- right.ScanOnce(t.Context()) }()
	waitForReservationLock(t, db, "orders", "PRIMARY", 2)
	requireOK(t, holder.Commit().Error)
	requireOK(t, <-a)
	requireOK(t, <-b)
	old := assertLifecycleState(t, db, 801, "EXPIRED", 0)
	changed, err := newLifecycleService(db).Expire(t.Context(), 801)
	requireOK(t, err)
	assertEqual(t, "重复任务跳过", false, changed)
	final := assertLifecycleState(t, db, 801, "EXPIRED", 0)
	assertEqual(t, "保持初次关闭时间", *old.ClosedAt, *final.ClosedAt)
	assertEqual(t, "保持初次更新时间", old.UpdatedAt, final.UpdatedAt)
	t.Log("两个 Worker 取到同一候选，观察到第二个等待订单主键，提交后仅一次释放")
}

func lifecycleWorkerCursor(t *testing.T, db *gorm.DB, cfg *mysqldriver.Config) {
	now := reservationDBTime(t, db)
	seedLifecycleOrder(t, db, 801, 101, 701, now.Add(-5*time.Minute))
	seedLifecycleOrder(t, db, 802, 101, 702, now.Add(-4*time.Minute))
	requireOK(t, db.Exec("DELETE FROM seat_allocations WHERE order_id=801").Error)
	longRead := cfg.Clone()
	longRead.ReadTimeout = 8 * time.Second
	scanner := newLifecycleWorker(openMySQL(t, longRead))
	requireOK(t, scanner.ScanOnce(t.Context()))
	assertLifecycleState(t, db, 801, "PENDING_PAYMENT", 0)
	assertLifecycleState(t, db, 802, "EXPIRED", 0)

	seedLifecycleOrder(t, db, 803, 101, 703, now.Add(-3*time.Minute))
	seedLifecycleOrder(t, db, 804, 101, 704, now.Add(-2*time.Minute))
	seedLifecycleOrder(t, db, 805, 101, 707, now.Add(-time.Minute))
	holder := openReservationTransaction(t, db)
	lockLifecycleOrder(t, holder, 803)
	started := time.Now()
	done := make(chan error, 1)
	go func() { done <- scanner.ScanOnce(t.Context()) }()
	waitForReservationLock(t, db, "orders", "PRIMARY", 1)
	requireOK(t, <-done)
	elapsed := time.Since(started)
	if elapsed < 5*time.Second || elapsed > 6500*time.Millisecond {
		t.Fatalf("扫描应耗尽默认 5 秒预算，实际 %v", elapsed)
	}
	t.Logf("持锁候选实际耗尽轮次预算，用时 %v", elapsed)
	for id := uint64(803); id <= 805; id++ {
		assertLifecycleState(t, db, id, "PENDING_PAYMENT", 1)
	}
	requireOK(t, holder.Commit().Error)
	requireOK(t, scanner.ScanOnce(t.Context()))
	assertLifecycleState(t, db, 803, "PENDING_PAYMENT", 1)
	assertLifecycleState(t, db, 804, "EXPIRED", 0)
	assertLifecycleState(t, db, 805, "EXPIRED", 0)
	requireOK(t, db.Create(&model.SeatAllocation{OrderID: 801, ShowtimeID: 101, SeatID: 701}).Error)
	requireOK(t, scanner.ScanOnce(t.Context()))
	assertLifecycleState(t, db, 801, "EXPIRED", 0)
	assertLifecycleState(t, db, 803, "EXPIRED", 0)
	t.Log("缺失占用的 801 未阻塞 802；803 耗尽预算时 804/805 仍待支付，下一轮两单释放，下一趟回收修复后的 801 与 803")
}

type lifecycleProcess struct {
	cmd           *exec.Cmd
	done          <-chan error
	base, logFile string
}

func startLifecycleProcess(t *testing.T, binary string, cfg *mysqldriver.Config) lifecycleProcess {
	t.Helper()
	socket, err := net.Listen("tcp", "127.0.0.1:0")
	requireOK(t, err)
	address := socket.Addr().String()
	requireOK(t, socket.Close())
	file, err := os.Create(filepath.Join(t.TempDir(), "lifecycle.log"))
	requireOK(t, err)
	cmd := exec.CommandContext(t.Context(), binary)
	cmd.Env = append(serverEnv(cfg.FormatDSN(), "false", address), "SEATFLOW_DEV_RESERVATION=true")
	cmd.Stdout, cmd.Stderr = file, file
	startErr := cmd.Start()
	requireOK(t, file.Close())
	requireOK(t, startErr)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait(); close(done) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
	base := "http://" + address
	waitReservationCondition(t, "轮询实际服务就绪", func(ctx context.Context) bool {
		result := lifecycleRequest(ctx, base, "GET", "/healthz", "501")
		return result.err == nil && result.status == 200
	})
	return lifecycleProcess{cmd: cmd, done: done, base: base, logFile: file.Name()}
}

func stopLifecycleProcess(t *testing.T, p lifecycleProcess) {
	t.Helper()
	requireOK(t, p.cmd.Process.Signal(syscall.SIGTERM))
	awaitLifecycleExit(t, p)
}

func awaitLifecycleExit(t *testing.T, p lifecycleProcess) {
	t.Helper()
	select {
	case err := <-p.done:
		requireOK(t, err)
	case <-time.After(12 * time.Second):
		t.Fatal("服务未完成优雅退出")
	}
	data, err := os.ReadFile(p.logFile)
	requireOK(t, err)
	if !strings.Contains(string(data), "HTTP 服务与到期 Worker 已停止") {
		t.Fatalf("缺少优雅退出记录: %s", data)
	}
}

func lifecycleRestart(t *testing.T, db *gorm.DB, cfg *mysqldriver.Config) {
	now := reservationDBTime(t, db)
	seedLifecycleOrder(t, db, 801, 101, 701, now.Add(time.Minute))
	seedLifecycleOrder(t, db, 802, 101, 702, now.Add(-2*time.Minute))
	seedLifecycleOrder(t, db, 803, 101, 703, now.Add(-time.Minute))
	httpHolder, workerHolder := openReservationTransaction(t, db), openReservationTransaction(t, db)
	lockLifecycleOrder(t, httpHolder, 801)
	lockLifecycleOrder(t, workerHolder, 802)
	binary := buildServer(t)
	first := startLifecycleProcess(t, binary, cfg)
	waitForReservationLock(t, db, "orders", "PRIMARY", 1)
	done := make(chan reservationHTTPResult, 1)
	go func() { done <- lifecycleRequest(t.Context(), first.base, "POST", orderPath(801)+"/pay", "501") }()
	waitForReservationLock(t, db, "orders", "PRIMARY", 2)
	requireOK(t, first.cmd.Process.Signal(syscall.SIGTERM))
	waitReservationCondition(t, "退出时停止接收新请求", func(ctx context.Context) bool {
		return lifecycleRequest(ctx, first.base, "GET", "/healthz", "501").err != nil
	})
	requireOK(t, httpHolder.Commit().Error)
	lifecycleAssert(t, awaitReservation(t, done), 200, "", nil)
	awaitLifecycleExit(t, first)
	assertLifecycleState(t, db, 801, "PAID", 1)
	assertLifecycleState(t, db, 802, "PENDING_PAYMENT", 1)
	assertLifecycleState(t, db, 803, "PENDING_PAYMENT", 1)
	requireOK(t, workerHolder.Commit().Error)

	restarted := startLifecycleProcess(t, binary, cfg)
	waitReservationCondition(t, "重启后重新释放两笔到期订单", func(ctx context.Context) bool {
		var count int
		requireOK(t, db.WithContext(ctx).Raw("SELECT COUNT(*) FROM orders WHERE id IN (802,803) AND status='EXPIRED'").Row().Scan(&count))
		return count == 2
	})
	stopLifecycleProcess(t, restarted)
	assertLifecycleState(t, db, 802, "EXPIRED", 0)
	assertLifecycleState(t, db, 803, "EXPIRED", 0)
	t.Log("SIGTERM 后新连接被拒绝，已开始的 HTTP 支付正常响应，Worker 当轮中止且未领取下一笔；重启后两笔到期订单均释放")
}

func lifecycleExplain(t *testing.T, db *gorm.DB, _ *mysqldriver.Config) {
	now := reservationDBTime(t, db)
	// 执行计划专用订单头，详情和占用场景使用其他独立库。
	rows := make([]model.Order, 0, 600)
	for i := range 600 {
		created := now.Add(-24 * time.Hour).Add(time.Duration(i) * time.Minute)
		row := model.Order{BuyerID: 501, ShowtimeID: 101, Status: "CANCELLED", RequestKey: []byte(fmt.Sprintf("plan-%d", i)),
			RequestHash: make([]byte, 32), SeatCount: 1, Currency: "CNY", CreatedAt: created, UpdatedAt: now,
			ExpiresAt: now.Add(-time.Hour), ClosedAt: &now}
		if i%6 != 1 {
			row.BuyerID = uint64(502 + i%41)
		}
		if i >= 400 {
			row.Status, row.ClosedAt = "PENDING_PAYMENT", nil
			row.ExpiresAt = now.Add(time.Hour)
			if i >= 590 {
				row.ExpiresAt = now.Add(-time.Minute)
			}
		}
		rows = append(rows, row)
	}
	requireOK(t, db.CreateInBatches(&rows, 100).Error)
	// 直接捕获仓储发出的 SQL 和参数，避免测试手写查询与实现发生漂移。
	type capturedSQL struct {
		text string
		args []any
	}
	var captured []capturedSQL
	requireOK(t, db.Callback().Row().After("gorm:row").Register("lifecycle_explain", func(tx *gorm.DB) {
		query := strings.TrimSpace(tx.Statement.SQL.String())
		if strings.HasPrefix(query, "SELECT") {
			captured = append(captured, capturedSQL{query, append([]any(nil), tx.Statement.Vars...)})
		}
	}))
	repo := repository.NewOrderReservation(db)
	_, err := repo.OrderList(t.Context(), 501, repository.OrderPosition{}, 21)
	requireOK(t, err)
	_, err = repo.OrderList(t.Context(), 501, repository.OrderPosition{ID: rows[499].ID, CreatedAt: rows[499].CreatedAt}, 21)
	requireOK(t, err)
	_, err = repo.ExpirationCandidates(t.Context(), now, repository.ExpirationCandidate{}, 50)
	requireOK(t, err)
	_, err = repo.ExpirationCandidates(t.Context(), now, repository.ExpirationCandidate{ID: rows[590].ID, ExpiresAt: rows[590].ExpiresAt}, 50)
	requireOK(t, err)
	assertEqual(t, "捕获四条实际 SQL", 4, len(captured))
	for i, statement := range captured {
		var plan []struct {
			Table, Type, PossibleKeys, Key, Extra *string
			Rows                                  *int
		}
		requireOK(t, db.Raw("EXPLAIN "+statement.text, statement.args...).Scan(&plan).Error)
		t.Logf("EXPLAIN %d fixture=400 cancelled/190 future/10 overdue, buyer 501=100", i+1)
		for _, row := range plan {
			str := func(v *string) string {
				if v == nil {
					return "NULL"
				}
				return *v
			}
			count := 0
			if row.Rows != nil {
				count = *row.Rows
			}
			t.Logf("table=%s type=%s possible_keys=%s key=%s rows=%d extra=%s", str(row.Table), str(row.Type), str(row.PossibleKeys), str(row.Key), count, str(row.Extra))
		}
		wantKey := "idx_orders_buyer_created"
		if i > 1 {
			wantKey = "idx_orders_status_expires"
		}
		found := false
		for _, row := range plan {
			found = found || (row.Table != nil && *row.Table == "orders" && row.Key != nil && *row.Key == wantKey && row.Type != nil && *row.Type != "ALL")
		}
		if !found {
			t.Fatalf("订单访问应使用 %s", wantKey)
		}
	}
}
