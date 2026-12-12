//go:build integration

package integration

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/admission"
	"github.com/Zhang02xin/SeatFlow/internal/messaging"
	"github.com/Zhang02xin/SeatFlow/internal/model"
	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"github.com/Zhang02xin/SeatFlow/internal/service"
	"github.com/Zhang02xin/SeatFlow/internal/worker"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

func TestNotificationMigrationCommands(t *testing.T) {
	cfg, _ := startMySQL(t)
	admin := openMySQL(t, cfg)
	for _, existing := range []bool{false, true} {
		db, fixture := createSchema(t, admin, cfg, fmt.Sprintf("notify_migration_%t", existing))
		var args []string
		if existing {
			requireOK(t, repository.InitializeSchema(t.Context(), db))
			createReservationFixture(t, db)
			orders := service.NewOrderReservation(repository.NewOrderReservation(db))
			_, _, err := orders.Create(t.Context(), service.ReservationRequest{BuyerID: 501, ShowtimeID: 101, SeatIDs: []uint64{701}, RequestKey: "migration-keep"})
			requireOK(t, err)
		} else {
			args = []string{"-init-base"}
		}
		cmd := exec.CommandContext(t.Context(), "go", append([]string{"run", "./cmd/migrate"}, args...)...)
		cmd.Dir = "../.."
		cmd.Env = append(os.Environ(), "MYSQL_DSN="+fixture.FormatDSN())
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("迁移命令: %v\n%s", err, out)
		}
		requireOK(t, repository.CheckNotificationSchema(t.Context(), db))
		if existing {
			assertReservationTables(t, db, 1, 1, 1)
		}
	}
}

func TestKafkaNotifications(t *testing.T) {
	ctx := t.Context()
	cfg, _ := startMySQL(t)
	admin := openMySQL(t, cfg)
	db, fixture := createSchema(t, admin, cfg, "seatflow_notifications")
	requireOK(t, repository.InitializeSchema(ctx, db))
	createReservationFixture(t, db)
	if repository.CheckNotificationSchema(ctx, db) == nil {
		t.Fatal("旧库必须先显式迁移")
	}
	requireOK(t, repository.MigrateNotifications(ctx, db))
	requireOK(t, repository.MigrateNotifications(ctx, db))
	assertReservationTables(t, db, 0, 0, 0)
	fresh, _ := createSchema(t, admin, cfg, "seatflow_notifications_fresh")
	requireOK(t, repository.InitializeSchema(ctx, fresh))
	requireOK(t, repository.MigrateNotifications(ctx, fresh))

	cutoff := reservationDBTime(t, db)
	budget, jobs := admission.PartitionNotifications(8, 2, 2)
	orderRepo := repository.NewOrderReservation(db)
	orders := service.NewProtectedOrderReservation(orderRepo, budget)
	orders.EnableTerminalEvents()
	notifications := repository.NewNotifications(db, budget.Read, jobs)

	cancelOrder, _, err := orders.Create(ctx, service.ReservationRequest{BuyerID: 501, ShowtimeID: 101, SeatIDs: []uint64{701}, RequestKey: "notify-cancel"})
	requireOK(t, err)
	requireOK(t, db.Exec(`CREATE TRIGGER prevent_notification BEFORE INSERT ON order_outbox
		FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='injected rollback'`).Error)
	if _, err := orders.Cancel(ctx, 501, cancelOrder.ID); err == nil {
		t.Fatal("Outbox 写入失败时取消未回滚")
	}
	assertLifecycleState(t, db, cancelOrder.ID, "PENDING_PAYMENT", 1)
	assertNotificationRows(t, notifications, 0)
	requireOK(t, db.Exec("DROP TRIGGER prevent_notification").Error)

	brokers, compose := startTestKafka(t)
	redisAddr, _ := startQueryRedis(t)
	settings := messaging.Settings{Brokers: []string{brokers}, Prefix: "seatflow-integration"}
	t.Setenv("SEATFLOW_DEV_RESERVATION", "true")
	t.Setenv("SEATFLOW_NOTIFICATIONS", "true")
	t.Setenv("SEATFLOW_LOAD_METRICS", "true")
	t.Setenv("REDIS_ADDR", redisAddr)
	t.Setenv("SEATFLOW_RATE_MODE", "redis")
	t.Setenv("KAFKA_BROKERS", brokers)
	t.Setenv("KAFKA_TOPIC_PREFIX", settings.Prefix)
	binary := buildServer(t)

	compose(t, "stop", "kafka")
	withServer(t, binary, fixture.FormatDSN(), "", func(base string) {
		for range 2 {
			lifecycleAssert(t, lifecycleRequest(ctx, base, http.MethodPost, orderPath(cancelOrder.ID)+"/cancel", "501"), 200, "", nil)
		}
		order := expectReservation(t, submitReservation(ctx, base, "501", "notify-pay", trafficOtherShow), 201, "")
		lifecycleAssert(t, lifecycleRequest(ctx, base, http.MethodPost, orderPath(order.ID)+"/pay", "501"), 200, "", nil)
		var page struct{ Items []model.Notification }
		lifecycleAssert(t, lifecycleRequest(ctx, base, http.MethodGet, "/api/v1/notifications", "501"), 200, "", &page)
		assertEqual(t, "Kafka 停机时站内通知尚未生成", 0, len(page.Items))
		lifecycleAssert(t, lifecycleRequest(ctx, base, http.MethodGet, orderPath(order.ID), "501"), 200, "", nil)
	})
	assertLifecycleState(t, db, cancelOrder.ID, "CANCELLED", 0)
	addAllocation(t, db, 900, 102, 703, "PENDING_PAYMENT", reservationDBTime(t, db))
	requireOK(t, worker.NewProtectedOrderExpiration(orderRepo, orders, budget.Worker).ScanOnce(ctx))
	assertLifecycleState(t, db, 900, "EXPIRED", 0)
	assertNotificationRows(t, notifications, 3)

	compose(t, "up", "-d", "--wait", "kafka")
	producer, err := messaging.NewProducer(settings)
	requireOK(t, err)
	t.Cleanup(producer.Close)
	initCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	requireOK(t, messaging.EnsureTopics(initCtx, producer, settings))
	cancel()

	batch, err := notifications.Claim(ctx, 1, 250*time.Millisecond)
	requireOK(t, err)
	assertEqual(t, "领取一条事件", 1, len(batch))
	first := batch[0]
	if err := first.TerminalEvent.Validate(); err != nil {
		t.Fatalf("领取事件字段无效: %+v (%v)", first, err)
	}
	requireOK(t, messaging.Publish(ctx, producer, settings.Events(), first.TerminalEvent))
	// Broker 已确认后，投递器在状态写回前中断。原租约过期后允许另一领取者重试。
	time.Sleep(300 * time.Millisecond)
	claimed, err := notifications.Claim(ctx, 1, time.Second)
	requireOK(t, err)
	assertEqual(t, "过期事件再次领取", first.EventID, claimed[0].EventID)
	if claimed[0].LeaseToken == first.LeaseToken {
		t.Fatal("租约令牌未更新")
	}
	assertEqual(t, "旧令牌写回被拒", true, errors.Is(notifications.Finish(ctx, first, "", 0), repository.ErrLeaseLost))

	// 真实 Consumer Group 消费并提交 MySQL，随后退出且不提交 Offset。
	crashed, err := kgo.NewClient(kgo.SeedBrokers(brokers), kgo.ConsumerGroup(settings.Group()), kgo.ConsumeTopics(settings.Events()),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()), kgo.DisableAutoCommit())
	requireOK(t, err)
	t.Cleanup(crashed.Close)
	poll, stopPoll := context.WithTimeout(ctx, 8*time.Second)
	fetched := crashed.PollRecords(poll, 1)
	stopPoll()
	requireOK(t, fetched.Err())
	assertEqual(t, "模拟中断前取到一条", 1, fetched.NumRecords())
	var seen model.TerminalEvent
	requireOK(t, json.Unmarshal(fetched.Records()[0].Value, &seen))
	if err := seen.Validate(); err != nil {
		t.Fatalf("Kafka 事件字段无效: %+v (%v)", seen, err)
	}
	assertEqual(t, "事件 Key 与订单 ID 匹配", strconv.FormatUint(seen.OrderID, 10), string(fetched.Records()[0].Key))
	assertEqual(t, "选中的事件已到达 Kafka", first.EventID, seen.EventID)
	inserted, err := notifications.Store(ctx, seen)
	requireOK(t, err)
	assertEqual(t, "中断前通知落库", true, inserted)
	crashed.Close()
	assertEqual(t, "MySQL 已提交但组 Offset 未推进", 0, fetchCommittedOffsets(t, settings))

	// 同一 Key 的毒消息在前一条无法核对 MySQL 时不能被提交。
	bad, err := producer.ProduceSync(ctx, &kgo.Record{Topic: settings.Events(), Key: fetched.Records()[0].Key, Value: []byte("{bad")}).First()
	requireOK(t, err)
	assertEqual(t, "毒消息同分区且在原消息之后", fetched.Records()[0].Partition, bad.Partition)
	pool, err := db.DB()
	requireOK(t, err)
	lockConn, err := pool.Conn(ctx)
	requireOK(t, err)
	defer lockConn.Close()
	_, err = lockConn.ExecContext(ctx, "LOCK TABLES order_notifications WRITE")
	requireOK(t, err)
	defer lockConn.ExecContext(context.Background(), "UNLOCK TABLES")
	blocked, releaseBlocked := context.WithTimeout(ctx, 200*time.Millisecond)
	_, blockedErr := notifications.Store(blocked, seen)
	releaseBlocked()
	if blockedErr == nil {
		t.Fatal("锁定通知表后仍成功读取")
	}

	runtime := messaging.New(settings, notifications)
	stop := startMessagingTest(t, runtime)
	waitForMessage(t, 10*time.Second, func() bool { return runtime.Stats().ConsumeErrors > 0 })
	assertEqual(t, "数据库不可读时 Offset 不越过第一条", 0, fetchCommittedOffsets(t, settings))
	assertEqual(t, "后续同分区毒消息未抢先进入死信", uint64(0), runtime.Stats().Dead)
	_, err = lockConn.ExecContext(ctx, "UNLOCK TABLES")
	requireOK(t, err)
	waitForMessage(t, 15*time.Second, func() bool {
		stats := runtime.Stats()
		if stats.Dead > 1 {
			t.Fatalf("出现意外的死信: %+v", stats)
		}
		return stats.Consumed >= 2 && stats.Duplicates > 0 && stats.Dead == 1
	})

	peer := messaging.New(settings, notifications)
	stopPeer := startMessagingTest(t, peer)
	waitForMessage(t, 10*time.Second, func() bool { return peer.Stats().Rebalances > 0 && runtime.Stats().Rebalances > 1 })
	stopPeer()

	// 人工回放使用实际死信位置，重复发布同一 ID 后仍是一条通知。
	payload, err := json.Marshal(messaging.DeadLetter{
		SourceTopic: settings.Events(), Partition: bad.Partition, Offset: bad.Offset,
		Key: fetched.Records()[0].Key, Payload: fetched.Records()[0].Value, Reason: "manual-recovery-fixture",
	})
	requireOK(t, err)
	dead, err := producer.ProduceSync(ctx, &kgo.Record{Topic: settings.Dead(), Key: fetched.Records()[0].Key, Value: payload}).First()
	requireOK(t, err)
	beforeReplay := runtime.Stats().Duplicates
	replayCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	requireOK(t, messaging.Replay(replayCtx, producer, settings, dead.Partition, dead.Offset))
	cancel()
	waitForMessage(t, 10*time.Second, func() bool { return runtime.Stats().Duplicates > beforeReplay })
	// 表锁期间的确认写回可能遇到临时准入失败，给原租约留出恢复窗口。
	waitForMessage(t, 30*time.Second, func() bool {
		stats, err := notifications.Stats(ctx)
		return err == nil && stats.Pending == 0 && stats.Failed == 0
	})
	if fetchCommittedOffsets(t, settings) == 0 {
		t.Fatal("成功消费后没有已提交 Offset")
	}
	// 同一运行实例跨 Broker 重启续发，确认无需重启应用。
	compose(t, "stop", "kafka")
	offline, _, err := orders.Create(ctx, service.ReservationRequest{
		BuyerID: 503, ShowtimeID: 101, SeatIDs: []uint64{702}, RequestKey: "notify-offline-again",
	})
	requireOK(t, err)
	_, err = orders.Cancel(ctx, 503, offline.ID)
	requireOK(t, err)
	waitForMessage(t, 3*time.Second, func() bool {
		stats, err := notifications.Stats(ctx)
		return err == nil && stats.Pending == 1
	})
	compose(t, "up", "-d", "--wait", "kafka")
	waitForMessage(t, 20*time.Second, func() bool {
		audit, err := repository.AuditNotifications(ctx, pool, cutoff)
		stats, statsErr := notifications.Stats(ctx)
		return err == nil && statsErr == nil && audit.Terminal == 4 && audit.Unnotified == 0 && stats.Pending == 0
	})
	stop()

	// 发完后验证失败事件操作与清理窗口均保持原 ID。
	requireOK(t, db.Exec("UPDATE order_outbox SET state='FAILED', attempts=8, last_error='fixture' WHERE event_id=?", first.EventID).Error)
	failed, err := notifications.Failed(ctx)
	requireOK(t, err)
	assertEqual(t, "人工查询失败事件", first.EventID, failed[0].EventID)
	ok, err := notifications.Retry(ctx, first.EventID)
	requireOK(t, err)
	assertEqual(t, "人工恢复失败事件", true, ok)
	batch, err = notifications.Claim(ctx, 1, time.Second)
	requireOK(t, err)
	assertEqual(t, "人工恢复不更换 ID", first.EventID, batch[0].EventID)
	requireOK(t, notifications.Finish(ctx, batch[0], "", 0))
	requireOK(t, db.Exec("UPDATE order_outbox SET sent_at=UTC_TIMESTAMP(6)-INTERVAL 31 DAY WHERE event_id=?", first.EventID).Error)
	deleted, err := notifications.Prune(ctx)
	requireOK(t, err)
	assertEqual(t, "只清理已交付过保留期记录", int64(1), deleted)
	inserted, err = notifications.Store(ctx, seen)
	requireOK(t, err)
	assertEqual(t, "清理后重放仍去重", false, inserted)

	audit, err := repository.AuditNotifications(ctx, pool, cutoff)
	requireOK(t, err)
	assertEqual(t, "终态、Outbox 和通知对账", repository.NotificationAudit{Terminal: 4}, audit)
	withServer(t, binary, fixture.FormatDSN(), "", func(base string) {
		var page struct {
			Items        []model.Notification
			NextBeforeID *uint64 `json:"next_before_id,string"`
		}
		lifecycleAssert(t, lifecycleRequest(ctx, base, http.MethodGet, "/api/v1/notifications?limit=1", "501"), 200, "", &page)
		assertEqual(t, "通知分页数量", 1, len(page.Items))
		if page.NextBeforeID == nil {
			t.Fatal("通知缺少下一页游标")
		}
		firstID := page.Items[0].ID
		lifecycleAssert(t, lifecycleRequest(ctx, base, http.MethodGet, fmt.Sprintf("/api/v1/notifications?before_id=%d", *page.NextBeforeID), "501"), 200, "", &page)
		assertEqual(t, "后续页使用稳定游标", true, len(page.Items) == 2 && page.Items[0].ID < firstID)
		lifecycleAssert(t, lifecycleRequest(ctx, base, http.MethodGet, "/api/v1/notifications", "502"), 200, "", &page)
		assertEqual(t, "购票人隔离", 0, len(page.Items))
	})
}

func assertNotificationRows(t *testing.T, repo *repository.Notifications, pending int64) {
	t.Helper()
	stats, err := repo.Stats(t.Context())
	requireOK(t, err)
	assertEqual(t, "Outbox 待发送数", pending, stats.Pending)
}

func startMessagingTest(t *testing.T, runtime *messaging.Runtime) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); runtime.Run(ctx) }()
	stop := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("Kafka 运行任务关闭超时")
		}
	}
	t.Cleanup(stop)
	return stop
}

func waitForMessage(t *testing.T, timeout time.Duration, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatal("等待 Kafka 通知条件超时")
}

func startTestKafka(t *testing.T) (string, func(*testing.T, ...string)) {
	t.Helper()
	name := "seatflow-kafka-test-" + strings.ToLower(rand.Text())
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	requireOK(t, err)
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	requireOK(t, listener.Close())
	compose := func(t *testing.T, args ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "docker", append([]string{"compose", "-p", name, "-f", "../../deployments/compose.yaml", "--profile", "events"}, args...)...)
		cmd.Env = append(os.Environ(), "MYSQL_ROOT_PASSWORD=unused", "MYSQL_PASSWORD=unused", "KAFKA_PORT="+port)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("隔离 Kafka Compose: %v\n%s", err, out)
		}
	}
	t.Cleanup(func() { compose(t, "down", "--volumes") })
	compose(t, "up", "-d", "--wait", "kafka")
	return "127.0.0.1:" + port, compose
}

func fetchCommittedOffsets(t *testing.T, settings messaging.Settings) int {
	t.Helper()
	cli, err := kgo.NewClient(kgo.SeedBrokers(settings.Brokers...))
	requireOK(t, err)
	defer cli.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	request := kmsg.NewPtrOffsetFetchRequest()
	request.Group = settings.Group()
	request.Topics = []kmsg.OffsetFetchRequestTopic{{Topic: settings.Events(), Partitions: []int32{0, 1, 2}}}
	response, err := request.RequestWith(ctx, cli)
	requireOK(t, err)
	var found int
	for _, topic := range response.Topics {
		for _, part := range topic.Partitions {
			if part.Offset >= 0 {
				found++
			}
		}
	}
	for _, group := range response.Groups {
		for _, topic := range group.Topics {
			for _, part := range topic.Partitions {
				if part.Offset >= 0 {
					found++
				}
			}
		}
	}
	return found
}
