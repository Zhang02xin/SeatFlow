//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/admission"
	"github.com/Zhang02xin/SeatFlow/internal/messaging"
	"github.com/twmb/franz-go/pkg/kgo"
)

type lab37 struct {
	*monitoringFixture
	clientKafka *kgo.Client
	cutoff      time.Time
	sides       []string
}

func newLab37(t *testing.T) *lab37 {
	f := startComposeFixture(t)
	k, err := messaging.NewProducer(f.producerSettings())
	requireOK(t, err)
	t.Cleanup(k.Close)
	return &lab37{&monitoringFixture{composeFixture: f}, k, reservationDBTime(t, f.db), nil}
}

func (l *lab37) scale(t *testing.T, n int) {
	services := []string{"seatflow-a"}
	l.sides = []string{"a"}
	l.setEnv("SEATFLOW_DB_REPLICAS", strconv.Itoa(n))
	l.setEnv("SEATFLOW_RATE_CREATE_SHOW", "900:120")
	l.setEnv("SEATFLOW_RATE_PAY", "1600:200")
	if n == 1 {
		l.run(t, "stop", "seatflow-b")
	} else {
		services = append(services, "seatflow-b")
		l.sides = append(l.sides, "b")
	}
	l.run(t, append([]string{"up", "--no-build", "-d", "--wait"}, services...)...)
	if n == 1 {
		id := l.run(t, "ps", "-q", "seatflow-a")
		if id == "" {
			t.Fatal("实例 A 不存在")
		}
		_, err := runDocker(t.Context(), "update", "--cpus", "2", "--memory", "512m", "--memory-swap", "1g", id)
		requireOK(t, err)
	}
	waitForMessage(t, 30*time.Second, func() bool { return len(composeGroupPartitions(t.Context(), l.clientKafka, l.producerSettings())) == n })
	assertEqual(t, "应用池总预算", 40, int(poolLimits(t, l.composeFixture, l.sides...)))
}

func report37(t *testing.T, label string, v any) {
	data, err := json.Marshal(v)
	requireOK(t, err)
	t.Logf("REPORT %s %s", label, data)
}

type job37 struct {
	Duplicates, Commits, CommitUS, Published, PublishedUS, Stored, Rejected, DispatchErrors, ConsumeErrors, OffsetErrors uint64
}

func (l *lab37) jobs(t *testing.T) job37 {
	var a job37
	for _, s := range l.sides {
		var m struct {
			Kafka messaging.Stats
			Jobs  admission.Stats
		}
		l.metrics(t, "seatflow-"+s, "notifications", &m)
		a.Duplicates += m.Kafka.Duplicates
		a.Commits += m.Kafka.Commits
		a.CommitUS += m.Kafka.CommitMicros
		a.Published += m.Kafka.Published
		a.PublishedUS += m.Kafka.PublishMicros
		a.Stored += m.Kafka.Consumed
		a.Rejected += m.Jobs.Rejected
		a.DispatchErrors += m.Kafka.DispatchDBErrors
		a.ConsumeErrors += m.Kafka.ConsumeErrors
		a.OffsetErrors += m.Kafka.OffsetErrors
	}
	return a
}

type backlog37 struct {
	ClaimMS, SentMS, DrainMS, OldestMS int64
	P50MS, P95MS, P99MS                int64
	PeakLag                            int64
	Samples                            [][7]int64
	Before, After                      job37
}

// 用一笔夹具事务生成等量的终态和待发事件，避免用两次不同吞吐的压测尾部比较追赶速度。
func (l *lab37) backlog(t *testing.T, label string) {
	const size = 900
	var b backlog37
	b.Before = l.jobs(t)
	prefix := "burst-" + label + "-"
	tx := openReservationTransaction(t, l.db)
	requireOK(t, tx.Exec(`INSERT INTO orders(showtime_id,buyer_id,request_key,request_hash,status,seat_count,total_minor,currency,created_at,updated_at,expires_at,closed_at)
 WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<?)
 SELECT 2012,501,CONCAT(?,i),UNHEX(SHA2(CONCAT(?,i),256)),'CANCELLED',1,28000,'CNY',UTC_TIMESTAMP(6)-INTERVAL 1 SECOND,UTC_TIMESTAMP(6),UTC_TIMESTAMP(6)+INTERVAL 2 MINUTE,UTC_TIMESTAMP(6) FROM seq`, size, prefix, prefix).Error)
	requireOK(t, tx.Exec(`INSERT INTO order_items(order_id,showtime_id,seat_id,section_code_snapshot,row_code_snapshot,seat_label_snapshot,unit_price_minor)
 SELECT id,showtime_id,1001,'A','01','01',total_minor FROM orders WHERE request_key LIKE ?`, prefix+"%").Error)
	r := tx.Exec(`INSERT INTO order_outbox(event_id,order_id,buyer_id,showtime_id,status,version,occurred_at,available_at)
 SELECT LEFT(REPLACE(REPLACE(REPLACE(REPLACE(UPPER(SHA2(request_key,256)),'0','G'),'1','H'),'8','I'),'9','J'),26),id,buyer_id,showtime_id,status,1,closed_at,closed_at FROM orders WHERE request_key LIKE ?`, prefix+"%")
	requireOK(t, r.Error)
	assertEqual(t, "固定积压", int64(size), r.RowsAffected)
	requireOK(t, tx.Commit().Error)
	start := time.Now()
	for time.Since(start) < 90*time.Second {
		var claimed, sent, stored, age int64
		requireOK(t, l.db.Raw(`SELECT SUM(e.attempts>0),SUM(e.state='SENT'),COUNT(n.id),COALESCE(MAX(IF(e.state<>'SENT',TIMESTAMPDIFF(MICROSECOND,e.occurred_at,UTC_TIMESTAMP(6)) DIV 1000,0)),0)
 FROM orders o JOIN order_outbox e ON e.order_id=o.id LEFT JOIN order_notifications n ON n.order_id=o.id WHERE o.request_key LIKE ?`, prefix+"%").Row().Scan(&claimed, &sent, &stored, &age))
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		lag, err := messaging.GroupLag(ctx, l.clientKafka, l.producerSettings())
		cancel()
		requireOK(t, err)
		assertEqual(t, "完整分区", 3, len(lag))
		total := lag[0] + lag[1] + lag[2]
		ms := time.Since(start).Milliseconds()
		b.Samples = append(b.Samples, [7]int64{ms, claimed, sent, stored, lag[0], lag[1], lag[2]})
		b.OldestMS = max(b.OldestMS, age)
		b.PeakLag = max(b.PeakLag, total)
		if claimed == size && b.ClaimMS == 0 {
			b.ClaimMS = ms
		}
		if sent == size && b.SentMS == 0 {
			b.SentMS = ms
		}
		if stored >= size/2 && b.P50MS == 0 {
			b.P50MS = ms
		}
		if stored >= size*95/100 && b.P95MS == 0 {
			b.P95MS = ms
		}
		if stored >= size*99/100 && b.P99MS == 0 {
			b.P99MS = ms
		}
		if sent == size && stored == size && total == 0 {
			b.DrainMS = ms
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	b.After = l.jobs(t)
	report37(t, label, b)
	if b.DrainMS == 0 || b.After.Stored-b.Before.Stored != size || b.After.Published-b.Before.Published != size+b.After.Duplicates-b.Before.Duplicates || b.After.OffsetErrors != b.Before.OffsetErrors {
		t.Fatal("消息排空或确认异常")
	}
	l.audit(t, l.cutoff)
}

func TestCapacityBacklog(t *testing.T) {
	if os.Getenv("SEATFLOW_BACKLOG_TEST") != "true" {
		t.Skip("显式启用等量消息实验")
	}
	l := newLab37(t)
	// 分别识别批量提交和第二个通知槽的影响。每组固定三个终态批次。
	for _, n := range []int{1, 2} {
		for _, cfg := range [][2]int{{1, 1}, {1, 2}, {16, 2}} {
			l.setEnv("KAFKA_COMMIT_BATCH", strconv.Itoa(cfg[0]))
			l.setEnv("SEATFLOW_NOTIFICATION_SLOTS", strconv.Itoa(cfg[1]))
			l.scale(t, n)
			for i := 1; i <= 3; i++ {
				l.backlog(t, fmt.Sprintf("jobs-%d-%d-%d-%d", n, cfg[0], cfg[1], i))
			}
		}
	}
}
