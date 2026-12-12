//go:build integration

package integration

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/admission"
	"github.com/Zhang02xin/SeatFlow/internal/service"
)

type reading37 struct {
	At                     time.Time
	Container, CPU, Memory string
}

// 流式读取本项目容器的采样，避免反复启动 docker stats 干扰计时。
func (l *lab37) resources(t *testing.T) func() []reading37 {
	ids := strings.Fields(l.run(t, "ps", "-q"))
	if len(ids) == 0 {
		t.Fatal("找不到实验容器")
	}
	ctx, stop := context.WithCancel(t.Context())
	cmd := exec.CommandContext(ctx, "docker", append([]string{"stats", "--format", "{{.Name}} {{.CPUPerc}} {{.MemUsage}}"}, ids...)...)
	out, err := cmd.StdoutPipe()
	requireOK(t, err)
	requireOK(t, cmd.Start())
	done := make(chan []reading37, 1)
	go func() {
		var samples []reading37
		scan := bufio.NewScanner(out)
		for scan.Scan() {
			values := strings.Fields(scan.Text())
			if len(values) < 3 {
				continue
			}
			_, name, ok := strings.Cut(values[0], l.name+"-")
			if ok {
				samples = append(samples, reading37{time.Now(), strings.TrimSuffix(name, "-1"), values[1], values[2]})
			}
		}
		_ = cmd.Wait()
		done <- samples
	}()
	t.Cleanup(stop)
	return func() []reading37 { stop(); return <-done }
}

type http37 struct {
	DeferredCancellations   int
	Start, End              time.Time
	Seconds                 float64
	Responses, Distribution map[string]int
	AllMS, SuccessMS        map[string][3]float64
	PeakConnections         int
	Resources               []reading37
	Before, After           map[string]gate37
	ExpiryMS, DrainMS       int64
}
type gate37 struct {
	Database map[string]admission.Stats
	Seats    service.QueryStats
}

func (l *lab37) gates(t *testing.T) map[string]gate37 {
	out := map[string]gate37{}
	for _, s := range l.sides {
		var g gate37
		var q map[string]service.QueryStats
		l.metrics(t, "seatflow-"+s, "traffic", &g)
		l.metrics(t, "seatflow-"+s, "query-cache", &q)
		g.Seats = q["seatmap"]
		out[s] = g
	}
	return out
}

func percentiles37(d []time.Duration) [3]float64 {
	slices.Sort(d)
	var p [3]float64
	for i, q := range []float64{.5, .95, .99} {
		p[i] = float64(d[int(math.Ceil(q*float64(len(d))))-1]) / 1e6
	}
	return p
}

// 沿用 3.4 的独立座位周转、6ms 节拍和原订单取消重试。逐请求保留首发和重试的不同统计。
func (l *lab37) wave(t *testing.T, prefix string, duration time.Duration, large bool) http37 {
	h := http37{Responses: map[string]int{}, Distribution: map[string]int{}, AllMS: map[string][3]float64{}, SuccessMS: map[string][3]float64{}}
	all, success := map[string][]time.Duration{}, map[string][]time.Duration{}
	expected := map[string]uint64{}
	deferred := map[uint64]string{}
	var mu sync.Mutex
	call := func(op, method, path, buyer, key, body string) composeResponse {
		at := time.Now()
		r := l.request(t.Context(), method, path, buyer, key, body, nil)
		elapsed := time.Since(at)
		code := strconv.Itoa(r.status)
		if r.status >= 400 {
			var issue struct{ Error struct{ Code string } }
			if err := json.Unmarshal(r.body, &issue); err == nil {
				code += "_" + issue.Error.Code
			}
		}
		mu.Lock()
		defer mu.Unlock()
		h.Responses[op+"_"+code]++
		h.Distribution[r.instance]++
		all[op] = append(all[op], elapsed)
		if r.status == 200 || r.status == 201 {
			success[op] = append(success[op], elapsed)
		} else if code != "503_DATABASE_OVERLOADED" && code != "429_RATE_LIMITED" && code != "503_RECOMMENDATION_BUSY" {
			t.Errorf("请求异常 %s %s %v", op, code, r.err)
		}
		return r
	}
	var wg sync.WaitGroup
	h.Start = time.Now()
	end := h.Start.Add(duration)
	for i := range 8 {
		wg.Go(func() {
			buyer := strconv.Itoa(501 + i)
			tick := time.NewTicker(6 * time.Millisecond)
			defer tick.Stop()
			for n := 0; time.Now().Before(end); n++ {
				<-tick.C
				if time.Now().After(end) {
					break
				}
				key := fmt.Sprintf("%s%d-%d", prefix, i, n)
				r := call("create", "POST", "/api/v1/orders", buyer, key, composeSeats(2031, uint64(1010+i)))
				if r.status != 201 {
					continue
				}
				var order struct {
					ID uint64 `json:"id,string"`
				}
				if err := json.Unmarshal(r.body, &order); err != nil || order.ID == 0 {
					t.Error("订单响应异常")
					return
				}
				mu.Lock()
				expected[key] = order.ID
				mu.Unlock()
				op := "cancel"
				for attempt := 0; ; attempt++ {
					if call(op, "POST", orderPath(order.ID)+"/cancel", buyer, "", "").status == 200 {
						break
					}
					if attempt >= 5 {
						mu.Lock()
						deferred[order.ID] = buyer
						mu.Unlock()
						return
					}
					op = "retry"
					time.Sleep((30 * time.Millisecond << attempt) + time.Duration(i)*3*time.Millisecond)
				}
			}
		})
	}
	if large {
		for range 10 {
			wg.Go(func() {
				for time.Now().Before(end) {
					call("recommend", "GET", "/api/v1/showtimes/3001/recommendations?count=4&together=false", "", "", "")
					time.Sleep(20 * time.Millisecond)
				}
			})
		}
	}
	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-finished:
			h.End = time.Now()
			h.Seconds = h.End.Sub(h.Start).Seconds()
			h.DeferredCancellations = len(deferred)
			for id, buyer := range deferred {
				checkCompose(t, l.request(t.Context(), "POST", orderPath(id)+"/cancel", buyer, "", "", nil), 200)
			}
			for k, v := range all {
				h.AllMS[k] = percentiles37(v)
			}
			for k, v := range success {
				h.SuccessMS[k] = percentiles37(v)
			}
			rows, err := l.db.Raw("SELECT request_key,id,status FROM orders WHERE request_key LIKE ?", prefix+"%").Rows()
			requireOK(t, err)
			defer rows.Close()
			for rows.Next() {
				var key, status string
				var id uint64
				requireOK(t, rows.Scan(&key, &id, &status))
				if status != "CANCELLED" || expected[key] != id {
					t.Fatalf("请求回查不符 %s %d %s", key, id, status)
				}
				delete(expected, key)
			}
			requireOK(t, rows.Err())
			assertEqual(t, "遗漏订单", 0, len(expected))
			if h.Responses["create_201"] == 0 {
				t.Fatal("没有成功交易")
			}
			return h
		case <-tick.C:
			var k string
			var n int
			requireOK(t, l.db.Raw("SHOW GLOBAL STATUS LIKE 'Threads_connected'").Row().Scan(&k, &n))
			h.PeakConnections = max(h.PeakConnections, n)
		}
	}
}

func (l *lab37) sample(t *testing.T, label string, large bool) {
	before := l.gates(t)
	stop := l.resources(t)
	h := l.wave(t, "http-"+label+"-", 12*time.Second, large)
	for _, s := range stop() {
		if s.At.After(h.Start) && s.At.Before(h.End) {
			h.Resources = append(h.Resources, s)
		}
	}
	if len(h.Resources) == 0 {
		t.Fatal("资源采集为空")
	}
	h.Before, h.After = before, l.gates(t)
	if (!large && h.DeferredCancellations != 0) || (large && (h.Responses["recommend_200"] == 0 || h.Responses["recommend_503_RECOMMENDATION_BUSY"] == 0)) {
		t.Fatalf("大图样本不足 %v", h.Responses)
	}
	cohort := l.seedDueBatch(t, "expire-"+label+"-")
	waitForMessage(t, 12*time.Second, func() bool {
		var n int
		requireOK(t, l.db.Raw("SELECT COUNT(*),COALESCE(MAX(TIMESTAMPDIFF(MICROSECOND,expires_at,closed_at)) DIV 1000,0) FROM orders WHERE request_key LIKE ? AND status='EXPIRED'", cohort+"%").Row().Scan(&n, &h.ExpiryMS))
		return n == 60
	})
	l.forceNewTerminal(t, 501, 2022, 1001, "rebook-"+label)
	l.audit(t, l.cutoff)
	h.DrainMS = time.Since(h.End).Milliseconds()
	report37(t, label, h)
}

func TestCapacityHTTP(t *testing.T) {
	if os.Getenv("SEATFLOW_HTTP_TEST") != "true" {
		t.Skip("显式启用双实例压力对照")
	}
	for _, label := range []string{"single", "double", "doubleOff", "large"} {
		t.Run(label, func(t *testing.T) {
			l := newLab37(t)
			l.client.Transport = &http.Transport{MaxIdleConnsPerHost: 40}
			t.Cleanup(l.client.CloseIdleConnections)
			n := 2
			if label == "single" {
				n = 1
			}
			if label != "doubleOff" {
				l.start(t)
			}
			l.scale(t, n)
			if label != "doubleOff" {
				l.wait(t, "seatflow_ready == 1", n)
			}
			if label == "large" {
				l.largeShow(t)
			}
			l.wave(t, "warm-"+label+"-", 3*time.Second, label == "large")
			l.audit(t, l.cutoff)
			for i := 1; i <= 3; i++ {
				l.sample(t, label+strconv.Itoa(i), label == "large")
			}
		})
	}
}

// 使用独立场馆。每排两个物理段，60% 座位按固定模式停售，使搜索走分散回退路径。
func (l *lab37) largeShow(t *testing.T) {
	for _, q := range []string{
		"INSERT INTO venues(id,name,time_zone,created_at,updated_at) VALUES(30,'大场馆','Asia/Shanghai',UTC_TIMESTAMP(6),UTC_TIMESTAMP(6))",
		`INSERT INTO venue_seats(id,venue_id,section_code,row_code,seat_label,segment_no,position_in_segment,created_at)
 WITH RECURSIVE r(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM r WHERE i<999),
 c(j) AS (SELECT 0 UNION ALL SELECT j+1 FROM c WHERE j<19)
 SELECT 100000+20*i+j,30,'A',LPAD(i+1,4,'0'),j+1,j DIV 10+1,j%10+1,UTC_TIMESTAMP(6) FROM r CROSS JOIN c`,
		`INSERT INTO showtimes(id,event_id,venue_id,status,starts_at,ends_at,sales_open_at,sales_close_at,currency,created_at,updated_at)
 SELECT 3001,event_id,30,status,starts_at,ends_at,sales_open_at,sales_close_at,currency,created_at,updated_at FROM showtimes WHERE id=2031`,
		`INSERT INTO show_seats(showtime_id,seat_id,venue_id,sale_enabled,price_minor,created_at,updated_at)
 SELECT 3001,id,30,(id*37)%100>=60,10000,UTC_TIMESTAMP(6),UTC_TIMESTAMP(6) FROM venue_seats WHERE venue_id=30`,
	} {
		requireOK(t, l.db.Exec(q).Error)
	}
	var count int
	requireOK(t, l.db.Raw("SELECT COUNT(*) FROM show_seats WHERE showtime_id=3001").Row().Scan(&count))
	assertEqual(t, "大图座位", 20000, count)
	// 用实际座位图的投影和连接条件测量 MySQL 端耗时，不包含客户端传输。
	var plan string
	requireOK(t, l.db.Raw(`EXPLAIN ANALYZE SELECT s.id,s.status,s.sales_open_at,s.sales_close_at,s.currency,UTC_TIMESTAMP(6),ss.seat_id,ss.sale_enabled,ss.price_minor,
 vs.section_code,vs.row_code,vs.seat_label,vs.segment_no,vs.position_in_segment,a.order_id IS NOT NULL,o.status
 FROM showtimes s LEFT JOIN show_seats ss ON ss.showtime_id=s.id
 LEFT JOIN venue_seats vs ON vs.id=ss.seat_id AND vs.venue_id=ss.venue_id
 LEFT JOIN seat_allocations a ON a.showtime_id=ss.showtime_id AND a.seat_id=ss.seat_id
 LEFT JOIN orders o ON o.id=a.order_id AND o.showtime_id=a.showtime_id
 WHERE s.id=? AND s.status IN ('ON_SALE','CLOSED')
 ORDER BY vs.section_code,vs.row_code,vs.segment_no,vs.position_in_segment,ss.seat_id`, 3001).Row().Scan(&plan))
	report37(t, "plan", plan)
	r := recommendations(t, l.request(t.Context(), "GET", "/api/v1/showtimes/3001/recommendations?count=4&together=false", "", "", "", nil))
	if r.Items[0].Together {
		t.Fatal("碎片场次不应出现四连座")
	}
}
