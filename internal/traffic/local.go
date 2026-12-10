package traffic

import (
	"sync"
	"time"
)

const maxLocalBucketsPerLane = 4096

type bucket struct {
	at     time.Time
	tokens float64
	fullAt time.Time
}

type localLane struct {
	mu         sync.Mutex
	buckets    map[string]bucket
	lastPruned time.Time
}

func (l *localLane) allow(now time.Time, quotas []quota, divisor int) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = make(map[string]bucket)
	}
	// 只在容量压力下回收已补满的场次桶。活动桶不可驱逐。
	if len(l.buckets)+len(quotas) > maxLocalBucketsPerLane && now.Sub(l.lastPruned) >= time.Second {
		l.lastPruned = now
		for key, state := range l.buckets {
			if !now.Before(state.fullAt) {
				delete(l.buckets, key)
			}
		}
	}

	var updated [3]bucket
	var denied time.Duration
	var missing int
	for i, q := range quotas {
		rate := float64(q.rule.Rate) / float64(divisor)
		burst := float64(max(1, q.rule.Burst/divisor))
		old, exists := l.buckets[q.key]
		at := now
		tokens := burst
		if exists {
			if old.at.After(at) {
				at = old.at
			}
			tokens = min(burst, old.tokens+at.Sub(old.at).Seconds()*rate)
		} else {
			missing++
		}
		if tokens < 1 {
			denied = max(denied, time.Duration((1-tokens)/rate*float64(time.Second))+time.Nanosecond)
		}
		left := tokens - 1
		updated[i] = bucket{at: at, tokens: left,
			fullAt: at.Add(time.Duration((burst-left)/rate*float64(time.Second)) + time.Nanosecond)}
	}
	if denied > 0 {
		return denied
	}
	if len(l.buckets)+missing > maxLocalBucketsPerLane {
		return time.Second
	}
	for i, q := range quotas {
		l.buckets[q.key] = updated[i]
	}
	return 0
}
