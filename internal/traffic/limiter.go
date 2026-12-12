package traffic

import (
	"context"
	_ "embed"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

//go:embed bucket.lua
var bucketLua string

type Limiter struct {
	config Config
	redis  *redis.Client
	script *redis.Script
	prefix string

	normal    [laneCount]localLane
	fallback  [laneCount]localLane
	coolUntil atomic.Int64
	probing   atomic.Bool
	counters  [routeCount]counters
}

func New(cfg Config, client *redis.Client) *Limiter {
	if cfg.Mode == "off" {
		return nil
	}
	return &Limiter{config: cfg, redis: client, script: redis.NewScript(bucketLua), prefix: "sf:v1:limit:" + cfg.Namespace + ":"}
}

// Check 返回建议等待。等待大于零表示拒绝，此次不进入业务或数据库。
func (l *Limiter) Check(ctx context.Context, route Route, showtime uint64) (time.Duration, error) {
	if l == nil {
		return 0, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	now := time.Now()
	group := routeLanes[route]
	c := &l.counters[route]
	var keys [3]quota
	quotas := keys[:0]
	if group == public || group == action {
		quotas = append(quotas, quota{l.prefix + "global:" + laneNames[group], l.config.Lanes[group]})
	}
	quotas = append(quotas, quota{l.prefix + "route:" + routeNames[route], l.config.Routes[route]})
	if route == Create || route == SeatMap || route == Recommend {
		rule := l.config.CreateShow
		if route == Recommend {
			rule = l.config.RecommendShow
		}
		if route == SeatMap {
			rule = l.config.SeatmapShow
		}
		quotas = append(quotas, quota{l.prefix + "show:" + routeNames[route] + ":" + strconv.FormatUint(showtime, 10), rule})
	}
	var wait time.Duration
	switch l.config.Mode {
	case "local":
		wait = l.normal[group].allow(now, quotas, 1)
	case "redis":
		// 粗限额在调用 Redis 前隔离单场突发，留出余量让 Redis 裁决共享额度。
		var ingress [3]quota
		for i, q := range quotas {
			ingress[i] = quota{q.key, Rule{q.rule.Rate * 2, q.rule.Burst * 2}}
		}
		wait = l.normal[group].allow(now, ingress[:len(quotas)], 1)
		if wait == 0 {
			var decided bool
			wait, decided = l.shared(ctx, now, c, quotas)
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			if !decided {
				c.fallback.Add(1)
				wait = l.fallback[group].allow(time.Now(), quotas, l.config.Instances)
			}
		}
	}
	if wait > 0 {
		c.rejected.Add(1)
	} else {
		c.allowed.Add(1)
	}
	return wait, nil
}

func (l *Limiter) shared(ctx context.Context, start time.Time, stats *counters, quotas []quota) (time.Duration, bool) {
	until := l.coolUntil.Load()
	if until != 0 {
		if start.UnixNano() < until || !l.probing.CompareAndSwap(false, true) {
			return 0, false
		}
		defer l.probing.Store(false)
		if until != l.coolUntil.Load() {
			return 0, false
		}
	}
	var keyBuffer [3]string
	var argBuffer [9]any
	keys := keyBuffer[:0]
	args := argBuffer[:0]
	for _, q := range quotas {
		keys = append(keys, q.key)
		args = append(args, q.rule.Rate, q.rule.Burst, q.rule.ttlMS())
	}
	op, cancel := context.WithTimeout(ctx, redisTimeout)
	defer cancel()
	started := time.Now()
	ms, err := l.script.Run(op, l.redis, keys, args...).Int64()
	stats.observe(time.Since(started))
	if err != nil {
		if ctx.Err() == nil {
			stats.redisErrors.Add(1)
			l.coolUntil.Store(time.Now().Add(cooldown).UnixNano())
		}
		return 0, false
	}
	if until != 0 {
		l.coolUntil.CompareAndSwap(until, 0)
	}
	return time.Duration(ms) * time.Millisecond, true
}
