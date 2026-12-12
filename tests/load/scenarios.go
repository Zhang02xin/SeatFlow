package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/service"
)

type outcome struct {
	status int
	code   string
	id     uint64
	state  string
}

func (h *harness) send(ctx context.Context, w *workload, op, method, path string, buyer uint64, key, body string) outcome {
	start := time.Now()
	var out outcome
	defer func() {
		w.record(requestEntry{op: op, status: out.status, code: out.code, duration: time.Since(start)})
	}()
	req, err := http.NewRequestWithContext(ctx, method, h.base+path, strings.NewReader(body))
	if err != nil {
		out.code = "REQUEST_ERROR"
		return out
	}
	if buyer != 0 {
		req.Header.Set("X-Dev-Buyer-ID", strconv.FormatUint(buyer, 10))
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.client.Do(req)
	if err != nil {
		out.code = "TRANSPORT_ERROR"
		return out
	}
	defer resp.Body.Close()
	out.status = resp.StatusCode
	needsJSON := out.status >= 400 || key != "" || op == "pay" || op == "cancel"
	if !needsJSON {
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			out.status = 0
			out.code = "TRANSPORT_ERROR"
		}
		return out
	}
	var data struct {
		ID     uint64 `json:"id,string"`
		Status string `json:"status"`
		Error  struct{ Code string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		out.status = 0
		out.code = "INVALID_RESPONSE"
		return out
	}
	out.code, out.id, out.state = data.Error.Code, data.ID, data.Status
	return out
}

func (h *harness) book(ctx context.Context, w *workload, op string, buyer, show uint64, key string, seats []uint64) outcome {
	ids := make([]string, len(seats))
	for i, seat := range seats {
		ids[i] = strconv.FormatUint(seat, 10)
	}
	body, _ := json.Marshal(struct {
		Show  string   `json:"showtime_id"`
		Seats []string `json:"seat_ids"`
	}{strconv.FormatUint(show, 10), ids})
	return h.send(ctx, w, op, "POST", "/api/v1/orders", buyer, key, string(body))
}

func launch(count int, fn func(int)) {
	gate := make(chan struct{})
	var ready, done sync.WaitGroup
	ready.Add(count)
	done.Add(count)
	for i := range count {
		go func() {
			defer done.Done()
			ready.Done()
			<-gate
			fn(i)
		}()
	}
	ready.Wait()
	close(gate)
	done.Wait()
}

func (h *harness) read(ctx context.Context, w *workload, index uint64, buyer uint64) {
	var path, op string
	switch index % 6 {
	case 0:
		op, path = "events", "/api/v1/events?limit=20"
	case 1:
		op, path = "showtimes", fmt.Sprintf("/api/v1/events/%d/showtimes", 1+index/6%4)
	case 2:
		op, path = "showtime", fmt.Sprintf("/api/v1/showtimes/%d", 1+index/6%6)
	case 3, 4:
		op, path = "seatmap", fmt.Sprintf("/api/v1/showtimes/%d/seats", 1+index/6%6)
	default:
		op, path = "orders", "/api/v1/orders?limit=10"
	}
	h.send(ctx, w, op, "GET", path, buyer, "", "")
}

func (h *harness) sustainedRead(ctx context.Context, w *workload, users int, duration time.Duration) error {
	deadline := time.Now().Add(duration)
	var sequence atomic.Uint64
	launch(users, func(_ int) {
		for ctx.Err() == nil && time.Now().Before(deadline) {
			n := sequence.Add(1)
			h.read(ctx, w, n, n%1200+1)
		}
	})
	return ctx.Err()
}

func (h *harness) hotRead(ctx context.Context, w *workload, users int, duration time.Duration) error {
	deadline := time.Now().Add(duration)
	var sequence atomic.Uint64
	launch(users, func(_ int) {
		for ctx.Err() == nil && time.Now().Before(deadline) {
			op, path := "seatmap", "/api/v1/showtimes/1/seats"
			switch sequence.Add(1) % 10 {
			case 0:
				op, path = "events", "/api/v1/events?limit=3"
			case 1:
				op, path = "showtimes", "/api/v1/events/1/showtimes"
			}
			h.send(ctx, w, op, http.MethodGet, path, 0, "", "")
		}
	})
	return ctx.Err()
}

func (h *harness) queryStats(ctx context.Context) (map[string]service.QueryStats, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.base+"/internal/load/query-cache", nil)
	if err != nil {
		return nil, err
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("读取查询指标: HTTP %d", resp.StatusCode)
	}
	var stats map[string]service.QueryStats
	err = json.NewDecoder(resp.Body).Decode(&stats)
	return stats, err
}

func (h *harness) mixed(ctx context.Context, w *workload, users int, duration time.Duration, show uint64, prefix string, payShows int, pace time.Duration) error {
	deadline := time.Now().Add(duration)
	var sequence, paySlot, spare atomic.Uint64
	spare.Store(uint64(users))
	launch(users, func(i int) {
		recycleSlot := uint64(i)
		buyer := uint64(10001 + i)
		var lastID uint64
		var turn <-chan time.Time
		if pace > 0 {
			ticker := time.NewTicker(pace)
			defer ticker.Stop()
			turn = ticker.C
		}
		for ctx.Err() == nil && time.Now().Before(deadline) {
			if turn != nil {
				select {
				case <-ctx.Done():
					return
				case <-turn:
				}
				if !time.Now().Before(deadline) {
					return
				}
			}
			n := sequence.Add(1)
			if n%6 == 5 && lastID != 0 {
				h.send(ctx, w, "order_detail", "GET", fmt.Sprintf("/api/v1/orders/%d", lastID), buyer, "", "")
			} else {
				h.read(ctx, w, n, buyer)
			}
			action, target := "cancel", "CANCELLED"
			targetShow, seat := show+recycleSlot/sellableSeats, 1+recycleSlot%sellableSeats
			if n%8 == 0 {
				slot := paySlot.Add(1) - 1
				if slot >= uint64(payShows*sellableSeats) {
					w.issue("支付库存耗尽，轮次无法按既定比例持续成交")
					return
				}
				action, target = "pay", "PAID"
				targetShow, seat = show+4+slot/sellableSeats, 1+slot%sellableSeats
			}
			key := prefix + strconv.FormatUint(n, 10)
			seats := []uint64{seat}
			booked := h.book(ctx, w, "create", buyer, targetShow, key, seats)
			record := creation{key: key, buyer: buyer, show: targetShow, id: booked.id, seats: seats, status: booked.status, code: booked.code}
			if booked.status == 201 {
				lastID = booked.id
				path := fmt.Sprintf("/api/v1/orders/%d/%s", booked.id, action)
				updated := h.send(ctx, w, action, "POST", path, buyer, "", "")
				if updated.status == 200 && updated.id == booked.id && updated.state == target {
					record.terminal = target
					if n%7 == 0 {
						replay := h.book(ctx, w, "replay", buyer, targetShow, key, seats)
						if replay.status == 200 && (replay.id != booked.id || replay.state != target) || replay.status == 201 {
							w.issue("幂等重放不符合原订单或其当前状态：%s", key)
						}
					}
				} else if updated.status == 200 {
					w.issue("状态操作返回异常：%s %s", key, updated.state)
				}
			}
			w.created(record)
			if action == "cancel" && record.terminal == "" && (booked.status == 201 || booked.status == 409 || booked.code == "ORDER_RESULT_UNKNOWN" || booked.status == 0) {
				recycleSlot = spare.Add(1) - 1
				if recycleSlot >= 4*sellableSeats {
					w.issue("取消周转池剩余库存耗尽")
					return
				}
			}
		}
	})
	return ctx.Err()
}

type suiteReport struct {
	Environment map[string]string
	Config      options
	Fixture     fixture
	Phases      []phase
	Expiry      expiryReport
	Final       auditResult
}

func (h *harness) runSuite(ctx context.Context, cfg options, f fixture) (*suiteReport, error) {
	env, err := h.environment(ctx)
	if err != nil {
		return nil, err
	}
	env["app_max_open_connections"] = strconv.Itoa(cfg.MaxOpen)
	env["app_max_idle_connections"] = strconv.Itoa(cfg.MaxIdle)
	report := &suiteReport{Environment: env, Config: cfg, Fixture: f}
	if cfg.HotRead {
		return report, h.runHotRead(ctx, cfg, report)
	}
	if cfg.Protection {
		return report, h.runProtection(ctx, cfg, report)
	}
	if cfg.Warmup > 0 {
		log.Printf("预热 %s", cfg.Warmup)
		if err := h.sustainedRead(ctx, new(workload), min(10, cfg.VUs[0]), cfg.Warmup); err != nil {
			return report, err
		}
	}
	names := []string{"read", "hot", "distinct", "soldout", "overlap", "mixed"}
	if cfg.MixedOnly {
		names = []string{"mixed"}
	}
	wave := 0
	for round := 1; round <= cfg.Rounds; round++ {
		for _, users := range cfg.VUs {
			baseShow := uint64(catalogShows + 1 + wave*(fixedShowsPerWave+cfg.PayShows))
			rng := rand.New(rand.NewSource(cfg.Seed + int64(wave)))
			overlaps := make([][]uint64, users)
			for i := range users {
				start := uint64(rng.Intn(29) + 1)
				if i < 2 {
					start = 9
				}
				overlaps[i] = []uint64{start + 2, start, start + 1}
			}
			claimed := make([]bool, users)
			for _, name := range names {
				prefix := fmt.Sprintf("load-%d-%s-", wave, name)
				work := func(w *workload) error {
					switch name {
					case "read":
						return h.sustainedRead(ctx, w, users, cfg.Duration)
					case "mixed":
						return h.mixed(ctx, w, users, cfg.Duration, baseShow+3, prefix, cfg.PayShows, 0)
					}
					launch(users, func(i int) {
						if name == "soldout" && !claimed[i] {
							return
						}
						show, seats := baseShow, []uint64{1}
						switch name {
						case "distinct", "soldout":
							show, seats = baseShow+1, []uint64{uint64(i + 1)}
						case "overlap":
							show, seats = baseShow+2, overlaps[i]
						}
						buyer, key := uint64(20001+i), prefix+strconv.Itoa(i)
						out := h.book(ctx, w, "create", buyer, show, key, seats)
						if name == "distinct" {
							claimed[i] = out.status == 201
						}
						record := creation{key: key, buyer: buyer, show: show, id: out.id, seats: seats, status: out.status, code: out.code}
						if out.status == 201 {
							record.terminal = "PENDING_PAYMENT"
						}
						w.created(record)
					})
					return ctx.Err()
				}
				p, err := h.measurement(ctx, name, round, users, prefix, work)
				report.Phases = append(report.Phases, p)
				log.Printf("轮 %d 并发 %d %-8s qps %.1f 201 %d 409 %d 系统异常 %d", round, users, name, p.QPS, p.HTTP[201], p.HTTP[409], p.SystemErrors)
				if err != nil {
					return report, err
				}
				if (name == "hot" && p.HTTP[201] != 1) ||
					(name == "soldout" && p.HTTP[201] != 0) ||
					(name == "overlap" && (p.HTTP[201] == 0 || (users > 1 && p.HTTP[409] == 0))) ||
					(name == "distinct" && (p.HTTP[201] == 0 || p.HTTP[409] != 0)) ||
					(name == "mixed" && (p.HTTP[201] == 0 || p.Audit.Paid == 0 || p.Audit.Cancelled == 0)) {
					return report, fmt.Errorf("轮 %d 并发 %d，%s 未达到场景业务断言", round, users, name)
				}
			}
			wave++
		}
	}
	if cfg.Expire > 0 {
		p, expiry, err := h.expire(ctx, uint64(f.Shows), cfg.Expire)
		report.Phases = append(report.Phases, p)
		report.Expiry = expiry
		if err != nil {
			return report, err
		}
	}
	report.Final, err = h.audit(ctx, "", new(workload))
	return report, err
}

func (h *harness) runHotRead(ctx context.Context, cfg options, report *suiteReport) error {
	if cfg.Warmup > 0 {
		if err := h.hotRead(ctx, new(workload), cfg.VUs[0], cfg.Warmup); err != nil {
			return err
		}
	}
	for round := 1; round <= cfg.Rounds; round++ {
		for _, users := range cfg.VUs {
			before, err := h.queryStats(ctx)
			if err != nil {
				return err
			}
			p, err := h.measurement(ctx, "hot_read", round, users, "", func(w *workload) error {
				return h.hotRead(ctx, w, users, cfg.Duration)
			})
			if err != nil {
				return err
			}
			after, err := h.queryStats(ctx)
			if err != nil {
				return err
			}
			p.QueryCache = make(map[string]service.QueryStats, len(after))
			var hits, origins uint64
			for name, end := range after {
				start := before[name]
				delta := service.QueryStats{
					Hits: end.Hits - start.Hits, Misses: end.Misses - start.Misses,
					NegativeHits: end.NegativeHits - start.NegativeHits, RedisErrors: end.RedisErrors - start.RedisErrors,
					Bypasses: end.Bypasses - start.Bypasses, Coalesced: end.Coalesced - start.Coalesced,
					OriginQueries: end.OriginQueries - start.OriginQueries, Rejected: end.Rejected - start.Rejected,
				}
				p.QueryCache[name] = delta
				hits += delta.Hits
				origins += delta.OriginQueries
			}
			report.Phases = append(report.Phases, p)
			log.Printf("热点读 第 %d 轮并发 %d，成功 %d，缓存命中 %d，回源 %d，系统异常 %d", round, users, p.HTTP[200], hits, origins, p.SystemErrors)
			if p.HTTP[200] == 0 || p.SystemErrors != 0 || (cfg.Redis && (hits == 0 || origins >= uint64(p.HTTP[200]))) ||
				(!cfg.Redis && (hits != 0 || origins != uint64(p.HTTP[200]))) {
				return fmt.Errorf("热点读未达到命中、回源及 HTTP 验收条件")
			}
		}
	}
	var err error
	report.Final, err = h.audit(ctx, "", new(workload))
	return err
}

type backlogPoint struct {
	Seconds        float64
	Due, Remaining int
}

type expiryReport struct {
	Expected, Released, PeakDue int
	Seconds, Rate               float64
	LatencyMS                   latency
	Backlog                     []backlogPoint
}

// 到期验收要求最终建单成功，首轮突发可以触发读写分组的无排队准入。
// 每次调用仍由 send 独立统计，只在确定未执行时用原键重试。
func retryAdmission(ctx context.Context, send func() outcome) outcome {
	out := send()
	for i := 0; i < 4 && out.status == 503 && out.code == "DATABASE_OVERLOADED"; i++ {
		select {
		case <-ctx.Done():
			return out
		case <-time.After(25 * time.Millisecond << i):
			out = send()
		}
	}
	return out
}

func (h *harness) expire(ctx context.Context, show uint64, count int) (phase, expiryReport, error) {
	orders, deadline, err := h.expirationFixture(ctx, show, count)
	if err != nil {
		return phase{}, expiryReport{}, err
	}
	result := expiryReport{Expected: count}
	p, err := h.measurement(ctx, "expiry-rebook", 1, min(20, count), "load-expiry-", func(w *workload) error {
		var rebook <-chan struct{}
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		defer func() {
			if rebook != nil {
				<-rebook
			}
		}()
		for {
			var remaining, due int
			var at time.Time
			err := h.db.QueryRowContext(ctx, `SELECT COUNT(*),
				COALESCE(SUM(expires_at <= UTC_TIMESTAMP(6)),0),UTC_TIMESTAMP(6)
				FROM orders WHERE showtime_id=? AND status='PENDING_PAYMENT' AND request_key LIKE 'seed-expire-%'`, show).Scan(&remaining, &due, &at)
			if err != nil {
				return err
			}
			seconds := at.Sub(deadline).Seconds()
			if len(result.Backlog) == 0 || due != result.Backlog[len(result.Backlog)-1].Due || remaining != result.Backlog[len(result.Backlog)-1].Remaining {
				result.Backlog = append(result.Backlog, backlogPoint{seconds, due, remaining})
			}
			result.PeakDue = max(result.PeakDue, due)
			if rebook == nil && remaining <= max(0, count-50) {
				done := make(chan struct{})
				rebook = done
				go func() {
					defer close(done)
					launch(min(20, count), func(i int) {
						buyer, key, seat := uint64(4500+i), "load-expiry-"+strconv.Itoa(i), uint64(i+1)
						out := retryAdmission(ctx, func() outcome { return h.book(ctx, w, "create", buyer, show, key, []uint64{seat}) })
						record := creation{key: key, buyer: buyer, show: show, id: out.id, seats: []uint64{seat}, status: out.status, code: out.code}
						if out.status == 201 {
							record.terminal = "PENDING_PAYMENT"
						}
						w.created(record)
						if out.status != 201 {
							w.issue("到期后重新预订失败：座位 %d HTTP %d", seat, out.status)
						}
						path := fmt.Sprintf("/api/v1/orders/%d/cancel", orders[i].ID)
						stale := retryAdmission(ctx, func() outcome { return h.send(ctx, w, "stale_cancel", "POST", path, orders[i].BuyerID, "", "") })
						if stale.status != 409 || stale.code != "ORDER_EXPIRED" {
							w.issue("旧单取消未返回到期冲突：%d", orders[i].ID)
						}
					})
				}()
			}
			if remaining == 0 {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
			}
		}
	})
	if err != nil {
		return p, result, err
	}
	rows, err := h.longDB.QueryContext(ctx, "SELECT created_at,expires_at,closed_at,status FROM orders WHERE showtime_id=? AND request_key LIKE 'seed-expire-%'", show)
	if err != nil {
		return p, result, err
	}
	defer rows.Close()
	var values []time.Duration
	for rows.Next() {
		var created, expires time.Time
		var closed *time.Time
		var status string
		if err := rows.Scan(&created, &expires, &closed, &status); err != nil {
			return p, result, err
		}
		if closed == nil || status != "EXPIRED" || closed.Before(expires) {
			return p, result, errors.New("集中到期存在非法关闭状态或时间")
		}
		delay := closed.Sub(expires)
		values = append(values, delay)
		result.Seconds = max(result.Seconds, delay.Seconds())
	}
	if err := rows.Err(); err != nil {
		return p, result, err
	}
	result.Released = len(values)
	if result.Released != count {
		return p, result, fmt.Errorf("集中到期释放 %d/%d", result.Released, count)
	}
	result.LatencyMS = latencyMS(values)
	if result.Seconds > 0 {
		result.Rate = float64(count) / result.Seconds
	}
	return p, result, nil
}
