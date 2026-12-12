package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/admission"
	"github.com/Zhang02xin/SeatFlow/internal/traffic"
	"github.com/redis/go-redis/v9"
)

type protectionMetrics struct {
	Limiter  traffic.Snapshot
	Database map[string]admission.Stats
}

func (h *harness) protectionStats(ctx context.Context) (protectionMetrics, error) {
	var stats protectionMetrics
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.base+"/internal/load/traffic", nil)
	if err != nil {
		return stats, err
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return stats, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return stats, fmt.Errorf("读取流量保护指标: HTTP %d", resp.StatusCode)
	}
	err = json.NewDecoder(resp.Body).Decode(&stats)
	return stats, err
}

func (end *protectionMetrics) subtract(start protectionMetrics) {
	for route, value := range end.Limiter.Routes {
		before := start.Limiter.Routes[route]
		value.Allowed -= before.Allowed
		value.Rejected -= before.Rejected
		value.Fallback -= before.Fallback
		value.RedisErrors -= before.RedisErrors
		value.RedisElapsedUS -= before.RedisElapsedUS
		for i := range value.RedisLatency {
			value.RedisLatency[i] -= before.RedisLatency[i]
		}
		end.Limiter.Routes[route] = value
	}
	for lane, value := range end.Database {
		value.Rejected -= start.Database[lane].Rejected
		end.Database[lane] = value
	}
}

func (h *harness) runProtection(ctx context.Context, cfg options, report *suiteReport) error {
	users := cfg.VUs[0]
	if cfg.Warmup > 0 {
		if err := h.sustainedRead(ctx, new(workload), min(10, users), cfg.Warmup); err != nil {
			return err
		}
	}
	phases := []string{"normal", "burst"}
	if cfg.RateMode == "redis" {
		phases = append(phases, "redis_timeout")
	}
	for i, name := range phases {
		before, err := h.protectionStats(ctx)
		if err != nil {
			return err
		}
		show := uint64(catalogShows + 1 + i*(fixedShowsPerWave+cfg.PayShows))
		prefix := "protect-" + name + "-"
		if name == "redis_timeout" {
			client := redis.NewClient(&redis.Options{Addr: "redis:6379"})
			err := client.Do(ctx, "CLIENT", "PAUSE", cfg.Duration.Milliseconds()+500, "ALL").Err()
			_ = client.Close()
			if err != nil {
				return err
			}
		}
		p, err := h.measurement(ctx, name, 1, users, prefix, func(w *workload) error {
			if name == "normal" {
				return h.mixed(ctx, w, min(4, users), cfg.Duration, show, prefix, cfg.PayShows, 6*time.Millisecond)
			}
			return h.protectionBurst(ctx, w, cfg, users, show, prefix)
		})
		if err != nil {
			return err
		}
		end, err := h.protectionStats(ctx)
		if err != nil {
			return err
		}
		end.subtract(before)
		p.Protection = &end
		report.Phases = append(report.Phases, p)
		log.Printf("%s 发压 %.1f QPS 成功 %.1f QPS，支付 %d 取消 %d，429 %d，准入503 %d，异常 %d",
			name, p.QPS, p.SuccessQPS, p.Audit.Paid, p.Audit.Cancelled, p.RateRejected, p.DBRejected, p.SystemErrors)
		if p.Audit.Paid == 0 || p.Audit.Cancelled == 0 || p.SystemErrors != 0 || (name != "normal" && cfg.RateMode != "off" && p.RateRejected == 0) {
			return fmt.Errorf("%s 未达到交易与保护验收条件", name)
		}
		if name == "normal" && (p.RateRejected != 0 || p.DBRejected != 0) {
			return fmt.Errorf("正常负载超过默认限额或连接预算")
		}
		if name == "redis_timeout" && end.Limiter.Routes["create"].Fallback == 0 {
			return fmt.Errorf("Redis 超时期间没有建单降级记录")
		}
	}
	var err error
	report.Final, err = h.audit(ctx, "", new(workload))
	return err
}

func (h *harness) protectionBurst(ctx context.Context, w *workload, cfg options, users int, show uint64, prefix string) error {
	start := time.Now()
	deadline := start.Add(cfg.Duration)
	normal := make(chan error, 1)
	go func() {
		normal <- h.mixed(ctx, w, min(12, users), cfg.Duration, show, prefix+"regular-", cfg.PayShows, 0)
	}()
	hotShow := show + 4 + uint64(cfg.PayShows)
	launch(users, func(i int) {
		for n := 0; ctx.Err() == nil && time.Now().Before(deadline); n++ {
			// 固定到达节拍。单客户端最多一个在途，落后时跳过错过的节拍，不集中补发。
			if cfg.BurstQPS > 0 {
				elapsedSlots := int64(time.Since(start)) * int64(cfg.BurstQPS) / int64(time.Second)
				n = max(n, int((elapsedSlots-int64(i))/int64(users)))
				due := start.Add(time.Duration(n*users+i) * time.Second / time.Duration(cfg.BurstQPS))
				if !due.Before(deadline) {
					return
				}
				time.Sleep(time.Until(due))
			}
			if i%4 != 0 {
				h.send(ctx, w, "burst_read", http.MethodGet, "/api/v1/showtimes/1", 0, "", "")
				continue
			}
			key := prefix + "hot-" + strconv.Itoa(i) + "-" + strconv.Itoa(n)
			buyer := uint64(30001 + i)
			seats := []uint64{1}
			out := h.book(ctx, w, "hot_create", buyer, hotShow, key, seats)
			row := creation{key: key, buyer: buyer, show: hotShow, id: out.id, seats: seats, status: out.status, code: out.code}
			if out.status == 201 {
				row.terminal = "PENDING_PAYMENT"
			}
			w.created(row)
		}
	})
	return <-normal
}
