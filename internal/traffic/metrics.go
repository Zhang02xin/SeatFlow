package traffic

import (
	"sync/atomic"
	"time"
)

var latencyBounds = [...]uint64{250, 500, 1000, 2000, 5000, 10000, 20000, 30000, 50000}

type counters struct {
	allowed, rejected, fallback, redisErrors atomic.Uint64
	redisElapsedUS                           atomic.Uint64
	redisLatency                             [len(latencyBounds) + 1]atomic.Uint64
}

func (c *counters) observe(elapsed time.Duration) {
	us := uint64(elapsed.Microseconds())
	c.redisElapsedUS.Add(us)
	for i, ceiling := range latencyBounds {
		if us <= ceiling {
			c.redisLatency[i].Add(1)
			return
		}
	}
	c.redisLatency[len(latencyBounds)].Add(1)
}

type RouteStats struct {
	Allowed, Rejected, Fallback, RedisErrors, RedisElapsedUS uint64
	RedisLatency                                             [len(latencyBounds) + 1]uint64
}

type Snapshot struct {
	RedisLatencyBoundsUS [len(latencyBounds)]uint64
	Routes               map[string]RouteStats
}

func (l *Limiter) Stats() Snapshot {
	out := Snapshot{RedisLatencyBoundsUS: latencyBounds, Routes: make(map[string]RouteStats, len(routeNames))}
	if l == nil {
		return out
	}
	for i, name := range routeNames {
		c := &l.counters[i]
		row := RouteStats{
			Allowed: c.allowed.Load(), Rejected: c.rejected.Load(), Fallback: c.fallback.Load(),
			RedisErrors: c.redisErrors.Load(), RedisElapsedUS: c.redisElapsedUS.Load(),
		}
		for index := range row.RedisLatency {
			row.RedisLatency[index] = c.redisLatency[index].Load()
		}
		out.Routes[name] = row
	}
	return out
}
