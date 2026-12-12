package messaging

import (
	"sync"
	"sync/atomic"
	"time"
)

var publishBoundsMS = [...]uint64{1, 5, 10, 25, 50, 100, 250, 500, 1000, 2000}

type metrics struct {
	commits, commitMicros                                                   atomic.Uint64
	published, publishErrors, publishMicros, brokerErrors, dispatchDBErrors atomic.Uint64
	consumed, consumeErrors, duplicates, rebalances, offsetErrors           atomic.Uint64
	retries, takeovers, leaseLost                                           atomic.Uint64
	dead, deadErrors                                                        atomic.Uint64
	publishLatency                                                          [len(publishBoundsMS) + 1]atomic.Uint64
	mu                                                                      sync.Mutex
	lag                                                                     map[int32]int64
}

type Stats struct {
	Commits, CommitMicros                                                   uint64
	Published, PublishErrors, PublishMicros, BrokerErrors, DispatchDBErrors uint64
	Consumed, ConsumeErrors, Duplicates, Rebalances, OffsetErrors           uint64
	Dead, DeadErrors                                                        uint64
	PublishBoundsMS                                                         [len(publishBoundsMS)]uint64
	PublishLatency                                                          [len(publishBoundsMS) + 1]uint64
	Retries, Takeovers, LeaseLost                                           uint64
	ConsumerLag                                                             int64
	LagSampledPartitions                                                    int
}

func (r *Runtime) Stats() Stats {
	m := &r.stats
	stats := Stats{
		Commits: m.commits.Load(), CommitMicros: m.commitMicros.Load(),
		Published: m.published.Load(), PublishErrors: m.publishErrors.Load(), PublishMicros: m.publishMicros.Load(),
		BrokerErrors: m.brokerErrors.Load(), DispatchDBErrors: m.dispatchDBErrors.Load(), Consumed: m.consumed.Load(),
		ConsumeErrors: m.consumeErrors.Load(), Duplicates: m.duplicates.Load(), Rebalances: m.rebalances.Load(),
		OffsetErrors: m.offsetErrors.Load(), Dead: m.dead.Load(), DeadErrors: m.deadErrors.Load(), PublishBoundsMS: publishBoundsMS,
		Retries: m.retries.Load(), Takeovers: m.takeovers.Load(), LeaseLost: m.leaseLost.Load(),
	}
	for i := range stats.PublishLatency {
		stats.PublishLatency[i] = m.publishLatency[i].Load()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	stats.LagSampledPartitions = len(m.lag)
	for _, n := range m.lag {
		stats.ConsumerLag += n
	}
	return stats
}

func (m *metrics) observePublish(elapsed time.Duration) {
	m.publishMicros.Add(uint64(elapsed.Microseconds()))
	bucket := len(publishBoundsMS)
	for i, bound := range publishBoundsMS {
		if elapsed <= time.Duration(bound)*time.Millisecond {
			bucket = i
			break
		}
	}
	m.publishLatency[bucket].Add(1)
}

func (m *metrics) setLag(partition int32, value int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lag[partition] = max(0, value)
}

func (m *metrics) delivered(partition int32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lag[partition] > 0 {
		m.lag[partition]--
	}
}

func (m *metrics) forget(partitions []int32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, partition := range partitions {
		delete(m.lag, partition)
	}
}
