//go:build integration

package integration

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/messaging"
	"github.com/Zhang02xin/SeatFlow/internal/traffic"
)

// 只在随机项目执行真实停机。计时拆分容器操作、应用可用和异步追平。
func TestRecoveryTimeline(t *testing.T) {
	if os.Getenv("SEATFLOW_RECOVERY_TEST") != "true" {
		t.Skip("显式启用恢复计时")
	}
	l := newLab37(t)
	l.start(t)
	l.scale(t, 2)
	l.wait(t, "seatflow_ready == 1", 2)
	ctx := t.Context()
	timings := map[string]int64{}
	defer report37(t, "recoveryMS", timings)
	mark := func(name string, at time.Time) { timings[name] = time.Since(at).Milliseconds() }
	get := func() composeResponse { return l.request(ctx, "GET", "/api/v1/showtimes/2012/seats", "", "", "", nil) }
	cycle := func(key string) {
		r := composeReservation(t, l.request(ctx, "POST", "/api/v1/orders", "501", key, composeSeats(2012, 1011), nil), 201)
		checkCompose(t, l.request(ctx, "POST", orderPath(r.ID)+"/cancel", "501", "", "", nil), 200)
	}
	checkCompose(t, get(), 200)
	l.run(t, "exec", "-T", "redis", "redis-cli", "CLIENT", "PAUSE", "2000", "ALL")
	start := time.Now()
	checkCompose(t, get(), 200)
	mark("redisTimeoutRead", start)
	cycle("timeout")
	mark("redisTimeoutTrade", start)
	var fallback uint64
	for _, s := range l.sides {
		var sample struct{ Limiter traffic.Snapshot }
		l.metrics(t, "seatflow-"+s, "traffic", &sample)
		fallback += sample.Limiter.Routes["create"].Fallback
	}
	if fallback == 0 {
		t.Fatal("建单未观测到限流降级")
	}
	l.run(t, "stop", "redis")
	start = time.Now()
	for range 4 {
		checkCompose(t, get(), 200)
	}
	cycle("redis-down")
	mark("redisDownReadAndTrade", start)
	stats := l.gates(t)
	start = time.Now()
	l.run(t, "up", "-d", "--wait", "redis")
	mark("redisHealthy", start)
	waitForMessage(t, 10*time.Second, func() bool {
		for range 4 {
			checkCompose(t, get(), 200)
		}
		after := l.gates(t)
		for s, b := range stats {
			if b.Seats.Bypasses == 0 || after[s].Seats.Hits <= b.Seats.Hits {
				return false
			}
		}
		return true
	})
	mark("redisBothHit", start)
	l.audit(t, l.cutoff)
	l.run(t, "stop", "kafka")
	start = time.Now()
	for i := range 30 {
		cycle(fmt.Sprintf("broker-%d", i))
	}
	mark("kafkaDown30Cycles", start)
	assertEqual(t, "Broker 停机持久化积压", 30, l.outboxPending(t))
	start = time.Now()
	l.run(t, "up", "-d", "--wait", "kafka")
	mark("kafkaHealthy", start)
	l.audit(t, l.cutoff)
	mark("kafkaNotified", start)
	waitForMessage(t, 30*time.Second, func() bool {
		lag, err := messaging.GroupLag(ctx, l.clientKafka, l.producerSettings())
		return err == nil && len(lag) == 3 && lag[0]+lag[1]+lag[2] == 0 && len(composeGroupPartitions(ctx, l.clientKafka, l.producerSettings())) == 2
	})
	mark("kafkaStableAndCommitted", start)
	// 保留容器 DNS，模拟一台上游停止响应，以实际重试指标验证读取切换。
	l.run(t, "pause", "seatflow-a")
	func() {
		defer l.run(t, "unpause", "seatflow-a")
		start = time.Now()
		for range 2 {
			r := get()
			checkCompose(t, r, 200)
			assertEqual(t, "读取切换到 B", "b", r.instance)
		}
		mark("nginxTwoReads", start)
	}()
	l.wait(t, "seatflow_gateway_upstream_retries_total > 0", 1)
	start = time.Now()
	l.run(t, "stop", "seatflow-a")
	mark("gracefulStop", start)
	checkCompose(t, get(), 200)
	mark("survivingRead", start)
	l.run(t, "up", "--no-build", "-d", "--wait", "seatflow-a")
	waitForMessage(t, 25*time.Second, func() bool { return len(composeGroupPartitions(ctx, l.clientKafka, l.producerSettings())) == 2 })
	mark("gracefulRestartGroup", start)
	prefix := l.seedDueBatch(t, "recover-due-")
	start = time.Now()
	l.run(t, "kill", "-s", "SIGKILL", "seatflow-a")
	waitForMessage(t, 12*time.Second, func() bool {
		var count int
		requireOK(t, l.db.Raw("SELECT COUNT(*) FROM orders WHERE request_key LIKE ? AND status='EXPIRED'", prefix+"%").Row().Scan(&count))
		return count == 60
	})
	mark("killTo60Expired", start)
	l.forceNewTerminal(t, 501, 2022, 1001, "after-kill")
	l.audit(t, l.cutoff)
	mark("killToNotifications", start)
	l.run(t, "up", "--no-build", "-d", "--wait", "seatflow-a")
	l.run(t, "stop", "mysql")
	start = time.Now()
	checkCompose(t, l.request(ctx, "POST", "/api/v1/orders", "501", "mysql-down", composeSeats(2012, 1011), nil), 503)
	mark("mysqlDownCreate", start)
	l.wait(t, "seatflow_ready == 0", 2)
	mark("mysqlUnreadyBoth", start)
	start = time.Now()
	l.run(t, "up", "-d", "--wait", "mysql")
	mark("mysqlHealthy", start)
	l.wait(t, "seatflow_ready == 1", 2)
	mark("mysqlReadyBoth", start)
	l.assertKeyAbsent(t, "mysql-down")
	cycle("mysql-down")
	l.audit(t, l.cutoff)
	mark("mysqlRetriedAndNotified", start)
}

// 在隔离网关锁定普通目录读，验证一次准入拒绝不会连带摘除可承接写入的实例。
func TestGatewayAdmission(t *testing.T) {
	if os.Getenv("SEATFLOW_RECOVERY_TEST") != "true" {
		t.Skip("显式启用网关压力测试")
	}
	l := newLab37(t)
	l.scale(t, 2)
	ctx := t.Context()
	db, err := l.db.DB()
	requireOK(t, err)
	holder, err := db.Conn(ctx)
	requireOK(t, err)
	defer holder.Close()
	read := func() composeResponse { return l.request(ctx, "GET", "/api/v1/events?limit=1", "", "", "", nil) }
	for round := range 3 {
		key := fmt.Sprintf("gateway-%d", round)
		order := composeReservation(t, l.request(ctx, "POST", "/api/v1/orders", "501", key, composeSeats(2012, 1012), nil), 201)
		gates := l.gates(t)
		limit := 0
		for _, g := range gates {
			limit += g.Database["read"].Limit
		}
		_, err = holder.ExecContext(ctx, "LOCK TABLES events WRITE")
		requireOK(t, err)
		result := make(chan composeResponse, limit)
		for range limit {
			go func() { result <- read() }()
		}
		var count int
		deadline := time.Now().Add(1500 * time.Millisecond)
		for time.Now().Before(deadline) {
			requireOK(t, l.db.Raw("SELECT COUNT(*) FROM performance_schema.metadata_locks WHERE OBJECT_SCHEMA=DATABASE() AND OBJECT_NAME='events' AND LOCK_STATUS='PENDING'").Row().Scan(&count))
			if count == limit {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		refused := read()
		cancel := l.request(ctx, "POST", orderPath(order.ID)+"/cancel", "501", "", "", nil)
		_, err = holder.ExecContext(ctx, "UNLOCK TABLES")
		requireOK(t, err)
		for range limit {
			checkCompose(t, <-result, 200)
		}
		total := uint64(0)
		for s, g := range l.gates(t) {
			total += g.Database["read"].Rejected - gates[s].Database["read"].Rejected
		}
		t.Logf("轮 %d 持有读额度 %d/%d，溢出请求 %d，后端拒绝 %d 次，立即取消 %d", round+1, count, limit, refused.status, total, cancel.status)
		assertEqual(t, "读额度已耗尽", limit, count)
		checkCompose(t, refused, 503)
		if cancel.status != 200 {
			time.Sleep(2300 * time.Millisecond)
			checkCompose(t, l.request(ctx, "POST", orderPath(order.ID)+"/cancel", "501", "", "", nil), 200)
		}
		if total != 1 || cancel.status != 200 {
			t.Error("503 重试放大或健康实例被摘除")
		}
	}
	l.audit(t, l.cutoff)
}
