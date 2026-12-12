//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/worker"
)

type composeLoadResult struct {
	PoolLimit, ConnectionsPeak                uint64
	Cycles, OtherResponses                    uint64
	Distribution, Responses                   map[string]int
	Seconds                                   float64
	ExpiryMS, DrainMS                         int64
	BacklogPeak                               int
	Released, Published, Consumed, Duplicates uint64
	KafkaLagPeak                              int64
}

func (f *composeFixture) compare(t *testing.T, cutoff time.Time) {
	f.setEnv("SEATFLOW_DB_REPLICAS", "1")
	f.run(t, "stop", "seatflow-b")
	f.run(t, "up", "--no-build", "-d", "--wait", "seatflow-a")
	first := f.loadSample(t, "single", []string{"a"})
	f.setEnv("SEATFLOW_DB_REPLICAS", "2")
	f.run(t, "up", "--no-build", "-d", "--wait", "seatflow-a", "seatflow-b")
	second := f.loadSample(t, "double", []string{"a", "b"})
	assertEqual(t, "同等数据库应用总预算", first.PoolLimit, second.PoolLimit)
	if second.Distribution["a"] == 0 || second.Distribution["b"] == 0 {
		t.Fatalf("双实例没有共同处理样本: %+v", second)
	}
	t.Logf("单实例  %+v，成功建单取消 %.1f 对/秒", first, float64(first.Cycles)/first.Seconds)
	t.Logf("双实例  %+v，成功建单取消 %.1f 对/秒", second, float64(second.Cycles)/second.Seconds)
	f.audit(t, cutoff)
}

func (f *composeFixture) loadSample(t *testing.T, label string, sides []string) composeLoadResult {
	t.Helper()
	ctx := t.Context()
	// 等待入口的动态 DNS 更新后再计量。
	seen := map[string]bool{}
	waitForMessage(t, 8*time.Second, func() bool {
		r := f.request(ctx, http.MethodGet, "/api/v1/events", "", "", "", nil)
		if r.status == 200 && r.instance != "" {
			seen[r.instance] = true
		}
		return len(seen) == len(sides)
	})
	total := uint64(poolLimits(t, f, sides...))
	assertEqual(t, "应用总池上限", uint64(40), total)

	var result composeLoadResult
	result.PoolLimit = total
	result.Distribution = make(map[string]int)
	sampleMetrics := func() (work worker.ExpirationStats, kafka composeMessages) {
		for _, side := range sides {
			var w worker.ExpirationStats
			f.metrics(t, "seatflow-"+side, "expiration", &w)
			work.Released += w.Released
			var m composeMessages
			f.metrics(t, "seatflow-"+side, "notifications", &m)
			kafka.Kafka.Published += m.Kafka.Published
			kafka.Kafka.Consumed += m.Kafka.Consumed
			kafka.Kafka.Duplicates += m.Kafka.Duplicates
			kafka.Kafka.ConsumerLag += m.Kafka.ConsumerLag
		}
		return
	}
	beforeWork, beforeKafka := sampleMetrics()
	result.Responses = make(map[string]int)
	var peak atomic.Uint64
	sampleCtx, stop := context.WithCancel(ctx)
	monitored := make(chan struct{})
	go func() {
		defer close(monitored)
		ticker := time.NewTicker(70 * time.Millisecond)
		defer ticker.Stop()
		for {
			var key string
			var count uint64
			if err := f.db.WithContext(sampleCtx).Raw("SHOW GLOBAL STATUS LIKE 'Threads_connected'").Row().Scan(&key, &count); err == nil && count > peak.Load() {
				peak.Store(count)
			}
			select {
			case <-sampleCtx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	defer func() { stop(); <-monitored }()

	const concurrency = 8
	var clients sync.WaitGroup
	tally := make(chan map[string]int, concurrency)
	start := time.Now()
	deadline := start.Add(3 * time.Second)
	for i := range concurrency {
		clients.Go(func() {
			count := map[string]int{}
			buyer := strconv.Itoa(501 + i)
			pace := time.NewTicker(6 * time.Millisecond)
			defer pace.Stop()
			for n := 0; time.Now().Before(deadline); n++ {
				<-pace.C
				if time.Now().After(deadline) {
					break
				}
				// 每客户端复用自己的座位，其他客户端没有库存交叉。
				key := fmt.Sprintf("compare-%s-%d-%d", label, i, n)
				r := f.request(ctx, http.MethodPost, "/api/v1/orders", buyer, key, composeSeats(2031, uint64(1010+i)), nil)
				if r.status != 201 {
					count["create_"+strconv.Itoa(r.status)]++
					count["errors"]++
					continue
				}
				var order struct {
					ID uint64 `json:"id,string"`
				}
				if err := json.Unmarshal(r.body, &order); err != nil {
					count["errors"]++
					continue
				}
				count[r.instance]++
				cancelled := false
				for attempt := range 4 {
					c := f.request(ctx, http.MethodPost, orderPath(order.ID)+"/cancel", buyer, "", "", nil)
					if c.status == 200 {
						count[c.instance]++
						count["cycles"]++
						cancelled = true
						break
					}
					count["errors"]++
					count["cancel_"+strconv.Itoa(c.status)]++
					if attempt < 3 {
						// 按原订单重试受限的取消，避免继续争抢尚未释放的座位。
						time.Sleep(30 * time.Millisecond << attempt)
					}
				}
				if !cancelled {
					break
				}
			}
			tally <- count
		})
	}
	clients.Wait()
	result.Seconds = time.Since(start).Seconds()
	close(tally)
	for count := range tally {
		result.Cycles += uint64(count["cycles"])
		result.OtherResponses += uint64(count["errors"])
		for _, side := range sides {
			result.Distribution[side] += count[side]
		}
		for key, n := range count {
			if strings.HasPrefix(key, "create_") || strings.HasPrefix(key, "cancel_") {
				result.Responses[key] += n
			}
		}
	}

	cohort := f.seedDueBatch(t, "expiry-"+label+"-")
	measureStart := time.Now()
	var expired int64
	waitForMessage(t, 55*time.Second, func() bool {
		var n int
		requireOK(t, f.db.Raw("SELECT COUNT(*),COALESCE(TIMESTAMPDIFF(MICROSECOND,MIN(expires_at),MAX(closed_at)) DIV 1000,0) FROM orders WHERE request_key LIKE ? AND status='EXPIRED'", cohort+"%").Row().Scan(&n, &expired))
		result.BacklogPeak = max(result.BacklogPeak, f.outboxPending(t))
		return n == 60
	})
	result.ExpiryMS = expired
	_, during := sampleMetrics()
	result.KafkaLagPeak = max(result.KafkaLagPeak, during.Kafka.ConsumerLag)
	waitForMessage(t, 55*time.Second, func() bool {
		var outstanding int
		err := f.db.Raw(`SELECT COUNT(*) FROM orders o LEFT JOIN order_notifications n ON n.order_id=o.id
			WHERE (o.request_key LIKE ? OR o.request_key LIKE ?) AND o.status<>'PENDING_PAYMENT' AND n.id IS NULL`, "compare-"+label+"-%", cohort+"%").Row().Scan(&outstanding)
		return err == nil && outstanding == 0 && f.outboxPending(t) == 0
	})
	result.DrainMS = time.Since(measureStart).Milliseconds()
	work, kafka := sampleMetrics()
	result.Released = work.Released - beforeWork.Released
	result.Published = kafka.Kafka.Published - beforeKafka.Kafka.Published
	result.Consumed = kafka.Kafka.Consumed - beforeKafka.Kafka.Consumed
	result.Duplicates = kafka.Kafka.Duplicates - beforeKafka.Kafka.Duplicates
	result.KafkaLagPeak = max(result.KafkaLagPeak, kafka.Kafka.ConsumerLag)
	result.ConnectionsPeak = peak.Load()
	if result.Cycles == 0 || result.Released != 60 {
		t.Fatalf("负载样本不完整: %+v", result)
	}
	return result
}

func (f *composeFixture) seedDueBatch(t *testing.T, prefix string) string {
	t.Helper()
	tx := openReservationTransaction(t, f.db)
	// 两种样本复用相同场次和座位，前一组已经原子释放。
	requireOK(t, tx.Exec(`INSERT INTO orders (showtime_id,buyer_id,request_key,request_hash,status,seat_count,total_minor,currency,created_at,updated_at,expires_at)
		SELECT ss.showtime_id,501,CONCAT(?,ss.seat_id),UNHEX(SHA2(CONCAT(?,ss.seat_id),256)),
		 'PENDING_PAYMENT',1,ss.price_minor,'CNY',UTC_TIMESTAMP(6)-INTERVAL 2 MINUTE,UTC_TIMESTAMP(6),UTC_TIMESTAMP(6)+INTERVAL 1 SECOND
		FROM show_seats ss WHERE ss.showtime_id=2022 AND ss.sale_enabled=1 ORDER BY ss.seat_id LIMIT 60`, prefix, prefix).Error)
	requireOK(t, tx.Exec(`INSERT INTO order_items (order_id,showtime_id,seat_id,section_code_snapshot,row_code_snapshot,seat_label_snapshot,unit_price_minor)
		SELECT o.id,o.showtime_id,s.id,s.section_code,s.row_code,s.seat_label,o.total_minor
		FROM orders o JOIN venue_seats s ON o.request_key=CONCAT(?,s.id) WHERE o.request_key LIKE ?`, prefix, prefix+"%").Error)
	requireOK(t, tx.Exec(`INSERT INTO seat_allocations (showtime_id,seat_id,order_id)
		SELECT i.showtime_id,i.seat_id,i.order_id FROM order_items i JOIN orders o ON i.order_id=o.id WHERE o.request_key LIKE ?`, prefix+"%").Error)
	requireOK(t, tx.Commit().Error)
	return prefix
}
