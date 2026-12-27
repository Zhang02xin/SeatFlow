package service

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/admission"
	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"github.com/redis/go-redis/v9"
)

const (
	catalogTTL    = 30 * time.Second
	negativeTTL   = 2 * time.Second
	seatMapTTL    = time.Second
	redisBudget   = 30 * time.Millisecond
	redisCooldown = time.Second
	queryBudget   = 3 * time.Second
	maxCacheBytes = 256 * 1024
)

type cacheObject uint8

const (
	eventCache cacheObject = iota
	showtimeListCache
	seatMapCache
	showtimeDetailQuery
	queryObjectCount
)

// QueryStats 记录查询服务的应用侧计数。每次回源对应一条公开查询 SQL。
type QueryStats struct {
	Hits, Misses, NegativeHits, RedisErrors, Bypasses, Coalesced, OriginQueries, Rejected uint64
}

type queryCounters struct {
	hits, misses, negativeHits, redisErrors, bypasses, coalesced, originQueries, rejected atomic.Uint64
}

type queryCache struct {
	client      *redis.Client
	bypassUntil atomic.Int64
	gate        *admission.Gate
	ctx         context.Context
	cancel      context.CancelFunc
	workers     sync.WaitGroup

	events       queryGroup[EventPage]
	showtimes    queryGroup[ShowtimeList]
	seats        queryGroup[SeatMap]
	availability queryGroup[SeatAvailability]
	counters     [queryObjectCount]queryCounters
}

type queryGroup[T any] struct {
	mu      sync.Mutex
	flights map[string]*queryFlight[T]
}

type queryFlight[T any] struct {
	done      chan struct{}
	value     T
	err       error
	deadline  time.Time
	fromCache bool
}

type cacheEntry[T any] struct {
	Value    *T        `json:"value,omitempty"`
	Absent   bool      `json:"absent,omitempty"`
	Deadline time.Time `json:"deadline"`
}

// NewProtectedSeatQuery 为公开查询限制并发回源，client 为空时直读数据库。
func NewProtectedSeatQuery(repo *repository.SeatQuery, client *redis.Client, maxInFlight int) *SeatQuery {
	return NewBudgetedSeatQuery(repo, client, admission.New(maxInFlight))
}

func NewBudgetedSeatQuery(repo *repository.SeatQuery, client *redis.Client, gate *admission.Gate) *SeatQuery {
	ctx, cancel := context.WithCancel(context.Background())
	return &SeatQuery{repo: repo, cache: &queryCache{
		client: client, gate: gate, ctx: ctx, cancel: cancel,
	}}
}

// StopQueryCache 在 HTTP 请求退出后调用，等待独立的合并回源退出。
func (s *SeatQuery) StopQueryCache() {
	s.cache.cancel()
	s.cache.workers.Wait()
}

func (s *SeatQuery) QueryStats() map[string]QueryStats {
	names := [...]string{"events", "showtimes", "seatmap", "showtime_detail"}
	stats := make(map[string]QueryStats, len(names))
	for i, name := range names {
		m := &s.cache.counters[i]
		stats[name] = QueryStats{
			Hits: m.hits.Load(), Misses: m.misses.Load(), NegativeHits: m.negativeHits.Load(),
			RedisErrors: m.redisErrors.Load(), Bypasses: m.bypasses.Load(),
			Coalesced: m.coalesced.Load(), OriginQueries: m.originQueries.Load(), Rejected: m.rejected.Load(),
		}
	}
	return stats
}

type queryLoader[T any] func(context.Context) (T, time.Duration, error)

func directQuery[T any](ctx context.Context, cache *queryCache, object cacheObject, load queryLoader[T]) (T, error) {
	if cache == nil {
		value, _, err := load(ctx)
		return value, err
	}
	var zero T
	counters := &cache.counters[object]
	counters.bypasses.Add(1)
	release, err := cache.admit(ctx, counters)
	if err != nil {
		return zero, err
	}
	defer release()
	counters.originQueries.Add(1)
	value, _, err := load(ctx)
	return value, err
}

func (c *queryCache) admit(ctx context.Context, counters *queryCounters) (func(), error) {
	release, err := c.gate.Acquire(ctx)
	if errors.Is(err, admission.ErrBusy) {
		counters.rejected.Add(1)
		return nil, errors.Join(repository.ErrDatabaseUnavailable, err)
	}
	if err != nil {
		return nil, errors.Join(repository.ErrDatabaseUnavailable, err)
	}
	return release, nil
}

func cachedQuery[T any](ctx context.Context, cache *queryCache, group *queryGroup[T], object cacheObject, key string, load queryLoader[T]) (T, error) {
	if cache.client == nil || key == "" {
		return directQuery(ctx, cache, object, load)
	}
	var zero T
	counters := &cache.counters[object]
	entry, found, bypass := readCache[T](ctx, cache, counters, key)
	switch {
	case found && entry.Absent:
		counters.hits.Add(1)
		counters.negativeHits.Add(1)
		return zero, ErrEventNotFound
	case found:
		counters.hits.Add(1)
		return *entry.Value, nil
	case bypass:
		counters.bypasses.Add(1)
	default:
		counters.misses.Add(1)
	}

	if err := ctx.Err(); err != nil {
		return zero, errors.Join(repository.ErrDatabaseUnavailable, err)
	}
	group.mu.Lock()
	flight := group.flights[key]
	joined := flight != nil
	if joined {
		counters.coalesced.Add(1)
	} else {
		release, err := cache.admit(ctx, counters)
		if err != nil {
			group.mu.Unlock()
			return zero, err
		}
		if group.flights == nil {
			group.flights = make(map[string]*queryFlight[T])
		}
		flight = &queryFlight[T]{done: make(chan struct{})}
		group.flights[key] = flight
		cache.workers.Go(func() {
			runQueryFlight(cache, group, counters, key, flight, load, release)
		})
	}
	group.mu.Unlock()
	select {
	case <-ctx.Done():
		return zero, errors.Join(repository.ErrDatabaseUnavailable, ctx.Err())
	case <-flight.done:
		if (joined || flight.fromCache) && !flight.deadline.IsZero() && !time.Now().Before(flight.deadline) {
			return directQuery(ctx, cache, object, load)
		}
		return flight.value, flight.err
	}
}

func runQueryFlight[T any](cache *queryCache, group *queryGroup[T], counters *queryCounters, key string, flight *queryFlight[T], load queryLoader[T], release func()) {
	defer func() {
		group.mu.Lock()
		delete(group.flights, key)
		release()
		close(flight.done)
		group.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(cache.ctx, queryBudget)
	defer cancel()

	// 两次 GET 之间若已完成另一轮回填，直接复用缓存。
	if entry, found, _ := readCache[T](ctx, cache, counters, key); found {
		flight.deadline = entry.Deadline
		flight.fromCache = true
		if entry.Absent {
			flight.err = ErrEventNotFound
		} else {
			flight.value = *entry.Value
		}
		return
	}

	started := time.Now()
	counters.originQueries.Add(1)
	value, ttl, err := load(ctx)
	flight.value, flight.err = value, err
	entry := cacheEntry[T]{Value: &value}
	if errors.Is(err, ErrEventNotFound) {
		entry.Value, entry.Absent, ttl = nil, true, negativeTTL
	} else if err != nil {
		return
	}
	flight.deadline = started.Add(ttl)
	entry.Deadline = flight.deadline
	writeCache(ctx, cache, counters, key, entry)
}

func readCache[T any](ctx context.Context, cache *queryCache, counters *queryCounters, key string) (cacheEntry[T], bool, bool) {
	var entry cacheEntry[T]
	if time.Now().UnixNano() < cache.bypassUntil.Load() {
		return entry, false, true
	}
	op, cancel := context.WithTimeout(ctx, redisBudget)
	defer cancel()
	raw, err := cache.client.Get(op, key).Bytes()
	switch {
	case errors.Is(err, redis.Nil):
		return entry, false, false
	case err != nil:
		cache.recordRedisError(ctx, counters)
		return entry, false, true
	case len(raw) > maxCacheBytes || json.Unmarshal(raw, &entry) != nil ||
		entry.Deadline.IsZero() || entry.Absent == (entry.Value != nil):
		counters.redisErrors.Add(1)
		return entry, false, false
	default:
		return entry, time.Now().Before(entry.Deadline), false
	}
}

func writeCache[T any](ctx context.Context, cache *queryCache, counters *queryCounters, key string, entry cacheEntry[T]) {
	if time.Now().UnixNano() < cache.bypassUntil.Load() || time.Until(entry.Deadline) < time.Millisecond {
		return
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		counters.redisErrors.Add(1)
		return
	}
	ttl := time.Until(entry.Deadline).Truncate(time.Millisecond)
	if len(raw) > maxCacheBytes || ttl < time.Millisecond {
		return
	}
	op, cancel := context.WithTimeout(ctx, redisBudget)
	defer cancel()
	if err := cache.client.Set(op, key, raw, ttl).Err(); err != nil {
		cache.recordRedisError(ctx, counters)
	}
}

func (c *queryCache) recordRedisError(ctx context.Context, counters *queryCounters) {
	if ctx.Err() == nil {
		counters.redisErrors.Add(1)
		c.bypassUntil.Store(time.Now().Add(redisCooldown).UnixNano())
	}
}

func ttlWithJitter(ttl time.Duration) time.Duration {
	return ttl - rand.N(ttl/5)
}
