package main

import (
	"context"
	"errors"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
)

type redisMetricHook struct{ duration *prometheus.HistogramVec }

func newRedisMetricHook(registry *prometheus.Registry) redisMetricHook {
	h := redisMetricHook{prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "seatflow_cache_redis_duration_seconds", Help: "缓存 Redis 调用耗时与结果", Buckets: []float64{.00025, .0005, .001, .0025, .005, .01, .02, .03, .05, .1},
	}, []string{"result"})}
	registry.MustRegister(h.duration)
	return h
}

func (h redisMetricHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h redisMetricHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		start := time.Now()
		err := next(ctx, cmd)
		h.observe(start, err)
		return err
	}
}
func (h redisMetricHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		start := time.Now()
		err := next(ctx, cmds)
		h.observe(start, err)
		return err
	}
}
func (h redisMetricHook) observe(start time.Time, err error) {
	result := "ok"
	if errors.Is(err, redis.Nil) {
		result = "miss"
	} else if err != nil {
		result = "error"
	}
	h.duration.WithLabelValues(result).Observe(time.Since(start).Seconds())
}
