package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/config"
	"github.com/Zhang02xin/SeatFlow/internal/observability"
	_ "github.com/go-sql-driver/mysql"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"github.com/twmb/franz-go/pkg/kgo"
)

const sampleEvery = 10 * time.Second

type probe struct {
	name string
	read func(context.Context) (reading, error)
}

type reading struct {
	values map[string]float64
	lag    map[int32]int64
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("监控采样器退出", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	token := os.Getenv("SEATFLOW_METRICS_TOKEN")
	if !observability.ValidToken(token) {
		return errors.New("需要有效的 SEATFLOW_METRICS_TOKEN")
	}
	pool, err := sql.Open("mysql", os.Getenv("MYSQL_DSN"))
	if err != nil {
		return err
	}
	defer pool.Close()
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(1)
	cache := redis.NewClient(&redis.Options{Addr: os.Getenv("REDIS_ADDR"), Password: os.Getenv("REDIS_PASSWORD"),
		PoolSize: 1, MaxActiveConns: 1, MaxRetries: -1, DialTimeout: time.Second, ContextTimeoutEnabled: true})
	defer cache.Close()
	brokers, prefix, err := config.KafkaConfig()
	if err != nil {
		return err
	}
	kafka, err := kgo.NewClient(kgo.SeedBrokers(brokers...),
		kgo.DialTimeout(time.Second), kgo.RequestRetries(1), kgo.RequestTimeoutOverhead(time.Second))
	if err != nil {
		return err
	}
	defer kafka.Close()

	proxy := newGateway()
	if err := proxy.listen(); err != nil {
		return err
	}
	defer proxy.close()
	probes := []probe{
		{"mysql", func(ctx context.Context) (reading, error) { return mysqlStatus(ctx, pool) }},
		{"database_work", func(ctx context.Context) (reading, error) { return databaseWork(ctx, pool) }},
		{"redis", func(ctx context.Context) (reading, error) { return redisStatus(ctx, cache) }},
		{"kafka", func(ctx context.Context) (reading, error) { return reading{}, kafka.Ping(ctx) }},
		{"kafka_group", func(ctx context.Context) (reading, error) { return groupLag(ctx, kafka, prefix) }},
		{"nginx", proxy.health},
	}
	type result struct {
		data reading
		ok   bool
	}
	results := make(map[string]result, len(probes))
	var mu sync.RWMutex
	registry := prometheus.NewRegistry()
	registry.MustRegister(observability.Snapshot(func(e observability.Emitter) {
		mu.RLock()
		defer mu.RUnlock()
		for _, p := range probes {
			r := results[p.name]
			var up float64
			if r.ok {
				up = 1
			}
			e.GroupGauge("dependency_up", "最近一次独立后台采样成功", "dependency", p.name, up)
			for name, value := range r.data.values {
				e.Gauge(name, gaugeHelp[name], value)
			}
			for partition, lag := range r.data.lag {
				emitLag(e, prefix, partition, lag)
			}
		}
		proxy.collect(e)
	}))
	background, cancel := context.WithCancel(ctx)
	var sampling sync.WaitGroup
	for _, p := range probes {
		sampling.Go(func() {
			tick := time.NewTicker(sampleEvery)
			defer tick.Stop()
			for background.Err() == nil {
				sample, cancel := context.WithTimeout(background, 2*time.Second)
				value, err := p.read(sample)
				cancel()
				mu.Lock()
				previous := results[p.name]
				results[p.name] = result{ok: err == nil}
				if err == nil {
					results[p.name] = result{value, true}
				}
				mu.Unlock()
				if previous.ok && err != nil {
					slog.Warn("监控采样失败", "dependency", p.name, "error", err)
				}
				select {
				case <-background.Done():
					return
				case <-tick.C:
				}
			}
		})
	}
	server := &http.Server{Addr: ":9092", Handler: observability.Handler(registry, token), ReadHeaderTimeout: 2 * time.Second, WriteTimeout: 3 * time.Second}
	stop := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer stop()
	err = server.ListenAndServe()
	cancel()
	sampling.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
