package main

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/admission"
	"github.com/Zhang02xin/SeatFlow/internal/messaging"
	"github.com/Zhang02xin/SeatFlow/internal/observability"
	"github.com/Zhang02xin/SeatFlow/internal/service"
	"github.com/Zhang02xin/SeatFlow/internal/traffic"
	"github.com/Zhang02xin/SeatFlow/internal/worker"
)

type metricsEndpoint struct {
	*observability.App
	addr, token string
}

func newMetrics() (*metricsEndpoint, error) {
	addr := os.Getenv("SEATFLOW_METRICS_ADDR")
	if addr == "" {
		return nil, nil
	}
	token := os.Getenv("SEATFLOW_METRICS_TOKEN")
	if !observability.ValidToken(token) || token == os.Getenv("SEATFLOW_PROXY_SECRET") {
		return nil, errors.New("采集入口需要独立的 32 至 128 位 SEATFLOW_METRICS_TOKEN，仅允许字母、数字、下划线及连字符")
	}
	return &metricsEndpoint{App: observability.New(), addr: addr, token: token}, nil
}

func (m *metricsEndpoint) serve(ctx context.Context, run func(context.Context) error) error {
	if m == nil {
		return run(ctx)
	}
	listener, err := net.Listen("tcp", m.addr)
	if err != nil {
		return err
	}
	server := &http.Server{Handler: observability.Handler(m.Registry, m.token), ReadHeaderTimeout: 2 * time.Second, WriteTimeout: 3 * time.Second}
	// 业务停机完成前继续暴露最终状态。
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	err = run(ctx)
	closeErr := server.Close()
	serveErr := <-done
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	return errors.Join(err, closeErr, serveErr)
}

func (m *metricsEndpoint) register(pool *sql.DB, budget admission.Budget, jobs *admission.Gate,
	queries *service.SeatQuery, limits *traffic.Limiter, messages *messaging.Runtime,
	expiration *worker.OrderExpiration, state *servingState) {
	m.Registry.MustRegister(observability.Snapshot(func(e observability.Emitter) {
		e.Gauge("ready", "最近就绪探测通过且实例未停机", flag(state.latestReady.Load() && !state.isDraining()))
		e.Gauge("accepting_requests", "实例是否接收新业务请求", flag(!state.isDraining()))
		if pool != nil {
			s := pool.Stats()
			e.Gauges("db_pool_connections", "实例连接池状态", "state", map[string]float64{
				"limit": float64(s.MaxOpenConnections), "open": float64(s.OpenConnections), "in_use": float64(s.InUse), "idle": float64(s.Idle),
			})
			e.Counts("db_pool_wait_total", "等待数据库连接次数", "", "", map[string]uint64{"connection": uint64(s.WaitCount)})
			e.Counter("db_pool_wait_seconds_total", "等待连接累计秒数", s.WaitDuration.Seconds())
		}
		gates := budget.Stats()
		if jobs != nil {
			gates["notification"] = jobs.Stats()
		}
		for name, g := range gates {
			e.GroupGauge("db_admission_limit", "数据库准入上限", "group", name, float64(g.Limit))
			e.GroupGauge("db_admission_in_use", "数据库准入使用量", "group", name, float64(g.InUse))
			e.Counts("db_admission_total", "准入拒绝次数", "group", name, map[string]uint64{"rejected": g.Rejected})
		}
		for kind, s := range queries.QueryStats() {
			e.Counts("cache_total", "公开查询缓存事件", "object", kind, map[string]uint64{
				"hit": s.Hits, "miss": s.Misses, "negative_hit": s.NegativeHits, "redis_error": s.RedisErrors,
				"bypass": s.Bypasses, "coalesced": s.Coalesced, "origin": s.OriginQueries, "rejected": s.Rejected,
			})
		}
		stats := limits.Stats()
		for route, s := range stats.Routes {
			e.Counts("limiter_total", "限流决策", "group", route, map[string]uint64{
				"allowed": s.Allowed, "rejected": s.Rejected, "fallback": s.Fallback, "redis_error": s.RedisErrors,
			})
			e.Histogram("limiter_redis_duration_seconds", "Redis 限流执行耗时",
				stats.RedisLatencyBoundsUS[:], s.RedisLatency[:], float64(s.RedisElapsedUS)/1e6, 1e6, []string{"group"}, []string{route})
		}
		if expiration != nil {
			s := expiration.Stats()
			e.Counts("expiry_total", "到期任务处理结果", "", "", map[string]uint64{
				"scanned": s.Scanned, "released": s.Released, "skipped": s.Skipped, "failed": s.Failed, "scan_error": s.ScanErrors,
			})
		}
		if messages != nil {
			collectKafka(e, messages.Stats())
		}
	}))
}

func collectKafka(e observability.Emitter, s messaging.Stats) {
	e.Counts("kafka_app_total", "Kafka 应用侧事件", "", "", map[string]uint64{
		"offset_commit": s.Commits, "published": s.Published, "publish_error": s.PublishErrors, "broker_error": s.BrokerErrors,
		"dispatch_db_error": s.DispatchDBErrors, "consumed": s.Consumed, "consume_error": s.ConsumeErrors,
		"duplicate": s.Duplicates, "rebalance": s.Rebalances, "offset_error": s.OffsetErrors, "dead": s.Dead,
		"dead_error": s.DeadErrors, "outbox_retry": s.Retries, "lease_takeover": s.Takeovers, "lease_lost": s.LeaseLost,
	})
	e.Counter("kafka_offset_commit_seconds_total", "提交组位点累计耗时", float64(s.CommitMicros)/1e6)
	e.Histogram("kafka_publish_duration_seconds", "Kafka 发布确认或错误耗时",
		s.PublishBoundsMS[:], s.PublishLatency[:], float64(s.PublishMicros)/1e6, 1e3, nil, nil)
	if s.LagSampledPartitions > 0 {
		e.Gauge("kafka_sampled_lag", "实例最近采样的分区 Lag；不代表完整组", float64(s.ConsumerLag))
	}
	e.Gauge("kafka_sampled_partitions", "实例已采样分区数", float64(s.LagSampledPartitions))
}

func flag(value bool) float64 {
	if value {
		return 1
	}
	return 0
}

func (m *metricsEndpoint) cacheHook() redisMetricHook {
	return newRedisMetricHook(m.Registry)
}
