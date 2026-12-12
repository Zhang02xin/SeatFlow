//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/messaging"
	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

type composeMessages struct {
	Kafka messaging.Stats
}

func (f *composeFixture) kafkaWindows(t *testing.T, cutoff time.Time) {
	ctx := t.Context()
	f.audit(t, cutoff)
	repo := repository.NewNotifications(f.db, nil, nil)
	// Broker 已返回确认后，数据库故障拒绝 SENT 写回，留下真实租约。
	f.rootSQL(t, `DELIMITER $$
	CREATE TRIGGER fail_outbox_finish BEFORE UPDATE ON order_outbox FOR EACH ROW
	BEGIN
	  IF NEW.state='SENT' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='3.4 test blocks SENT writeback'; END IF;
	END$$
	DELIMITER ;`)
	t.Cleanup(func() { f.rootSQL(t, "DROP TRIGGER IF EXISTS fail_outbox_finish") })
	before := map[string]composeMessages{}
	for _, side := range []string{"a", "b"} {
		var stats composeMessages
		f.metrics(t, "seatflow-"+side, "notifications", &stats)
		before[side] = stats
	}
	order := f.forceNewTerminal(t, 503, 2021, 1019, "kafka-ack-gap")
	var old repository.Delivery
	waitForMessage(t, 12*time.Second, func() bool {
		var count int
		err := f.db.Raw("SELECT COUNT(*) FROM order_notifications WHERE order_id=?", order.ID).Row().Scan(&count)
		return err == nil && count == 1
	})
	requireOK(t, f.db.Table("order_outbox").Where("order_id = ? AND state='LEASED'", order.ID).Take(&old).Error)
	publisher := ""
	for _, side := range []string{"a", "b"} {
		var stats composeMessages
		f.metrics(t, "seatflow-"+side, "notifications", &stats)
		if stats.Kafka.Published > before[side].Kafka.Published {
			publisher = side
		}
	}
	if publisher == "" {
		t.Fatal("未找到获得 Broker 确认的实例")
	}
	f.run(t, "kill", "-s", "SIGKILL", "seatflow-"+publisher)
	f.rootSQL(t, "DROP TRIGGER fail_outbox_finish")
	waitForMessage(t, 30*time.Second, func() bool {
		var n int
		err := f.db.Raw("SELECT COUNT(*) FROM order_outbox WHERE event_id=? AND state='SENT' AND attempts>=2", old.EventID).Row().Scan(&n)
		return err == nil && n == 1
	})
	requireLeaseFenced(t, repo.Finish(ctx, old, "", 0))
	t.Logf("Kafka 已确认但 SENT 被阻止后强杀 %s，另一实例按原 ID 接管租约，迟到令牌被拒", publisher)
	f.run(t, "up", "--no-build", "-d", "--wait", "seatflow-"+publisher)

	settings := f.producerSettings()
	kafka, err := messaging.NewProducer(settings)
	requireOK(t, err)
	defer kafka.Close()
	waitForMessage(t, 12*time.Second, func() bool { return len(composeGroupPartitions(ctx, kafka, settings)) == 2 })
	f.audit(t, cutoff)

	// 两实例优雅退出后注入提交窗口的持久状态：MySQL 已有通知，但消费组仍未确认该条。
	f.run(t, "stop", "seatflow-a", "seatflow-b")
	for _, side := range []string{"a", "b"} {
		id := f.run(t, "ps", "-a", "-q", "seatflow-"+side)
		result, err := runDocker(ctx, "inspect", "--format", "{{.State.ExitCode}}", id)
		requireOK(t, err)
		assertEqual(t, "实例优雅退出", "0", result)
	}
	order = f.forceNewTerminal(t, 503, 2021, 1020, "kafka-offset-gap")
	rows, err := repo.Claim(ctx, 1, 15*time.Second)
	requireOK(t, err)
	assertEqual(t, "只领取本轮事件", 1, len(rows))
	event := rows[0]
	assertEqual(t, "通知窗口订单", order.ID, event.OrderID)
	key := []byte(strconv.FormatUint(event.OrderID, 10))
	value, err := json.Marshal(event.TerminalEvent)
	requireOK(t, err)
	record, err := kafka.ProduceSync(ctx, &kgo.Record{Topic: settings.Events(), Key: key, Value: value}).First()
	requireOK(t, err)
	requireOK(t, repo.Finish(ctx, event, "", 0))
	created, err := repo.Store(ctx, event.TerminalEvent)
	requireOK(t, err)
	assertEqual(t, "模拟中断前通知提交", true, created)
	original := groupOffset(t, kafka, settings, record.Partition)
	if original >= record.Offset+1 {
		t.Fatal("Offset 已先于恢复提交")
	}
	f.run(t, "up", "--no-build", "-d", "--wait", "seatflow-a", "seatflow-b")
	waitForMessage(t, 15*time.Second, func() bool {
		return groupOffset(t, kafka, settings, record.Partition) >= record.Offset+1
	})
	var assignment []int
	waitForMessage(t, 15*time.Second, func() bool {
		assignment = composeGroupPartitions(ctx, kafka, settings)
		return len(assignment) == 2
	})
	var duplicate uint64
	for _, side := range []string{"a", "b"} {
		var stats composeMessages
		f.metrics(t, "seatflow-"+side, "notifications", &stats)
		duplicate += stats.Kafka.Duplicates
	}
	if duplicate == 0 {
		t.Fatal("通知未见恢复重投去重")
	}
	checkCompose(t, f.request(ctx, http.MethodGet, "/readyz", "", "", "", nil), 200)
	t.Logf("通知落库、Offset 未提交的故障状态恢复：分区=%d，Offset=%d→%d，两成员分区数=%v，重复=%d", record.Partition, original, record.Offset+1, assignment, duplicate)
}

func composeGroupPartitions(ctx context.Context, kafka *kgo.Client, settings messaging.Settings) []int {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req := kmsg.NewPtrDescribeGroupsRequest()
	req.Groups = []string{settings.Group()}
	resp, err := req.RequestWith(ctx, kafka)
	if err != nil || len(resp.Groups) != 1 || resp.Groups[0].ErrorCode != 0 || resp.Groups[0].State != "Stable" {
		return nil
	}
	var members []int
	seen := make(map[int32]bool)
	for _, member := range resp.Groups[0].Members {
		var assignment kmsg.ConsumerMemberAssignment
		if err := assignment.ReadFrom(member.MemberAssignment); err != nil {
			return nil
		}
		count := 0
		for _, topic := range assignment.Topics {
			if topic.Topic != settings.Events() {
				continue
			}
			for _, partition := range topic.Partitions {
				if seen[partition] {
					return nil
				}
				seen[partition] = true
				count++
			}
		}
		if count > 0 {
			members = append(members, count)
		}
	}
	if len(seen) != 3 {
		return nil
	}
	return members
}

func groupOffset(t *testing.T, kafka *kgo.Client, s messaging.Settings, partition int32) int64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	req := kmsg.NewPtrOffsetFetchRequest()
	req.Group = s.Group()
	req.Topics = []kmsg.OffsetFetchRequestTopic{{Topic: s.Events(), Partitions: []int32{partition}}}
	resp, err := req.RequestWith(ctx, kafka)
	if err != nil {
		return -1
	}
	for _, group := range resp.Groups {
		for _, topic := range group.Topics {
			for _, p := range topic.Partitions {
				if p.Partition == partition && p.ErrorCode == 0 {
					return p.Offset
				}
			}
		}
	}
	for _, topic := range resp.Topics {
		for _, p := range topic.Partitions {
			if p.Partition == partition && p.ErrorCode == 0 {
				return p.Offset
			}
		}
	}
	return -1
}
