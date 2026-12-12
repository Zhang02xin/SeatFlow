package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/model"
	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"github.com/twmb/franz-go/pkg/kgo"
)

func (r *Runtime) consume(ctx, drain context.Context, producer *kgo.Client) {
	for ctx.Err() == nil && drain.Err() == nil {
		client, err := kgo.NewClient(kgo.SeedBrokers(r.settings.Brokers...),
			kgo.ConsumeTopics(r.settings.Events()), kgo.ConsumerGroup(r.settings.Group()),
			kgo.DialTimeout(time.Second), kgo.RequestTimeoutOverhead(2*time.Second), kgo.SessionTimeout(10*time.Second),
			kgo.DisableAutoCommit(), kgo.BlockRebalanceOnPoll(),
			kgo.ConsumeStartOffset(kgo.NewOffset().AtStart()), kgo.ConsumeResetOffset(kgo.NoResetOffset()),
			kgo.FetchMaxBytes(1<<20), kgo.FetchMaxPartitionBytes(128<<10),
			kgo.OnPartitionsAssigned(func(context.Context, *kgo.Client, map[string][]int32) {
				r.stats.rebalances.Add(1)
			}),
			kgo.OnPartitionsRevoked(func(_ context.Context, _ *kgo.Client, partitions map[string][]int32) {
				r.stats.forget(partitions[r.settings.Events()])
			}),
			kgo.OnPartitionsLost(func(_ context.Context, _ *kgo.Client, partitions map[string][]int32) {
				r.stats.forget(partitions[r.settings.Events()])
			}))
		if err != nil {
			slog.Error("Kafka 消费者配置无效", "error", err)
			return
		}
		err = r.poll(ctx, drain, client, producer)
		// 任一步未确认都结束此会话，由已提交 Offset 决定下一次读取位置。
		client.AllowRebalance()
		leave, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		leaveErr := client.LeaveGroupContext(leave)
		cancel()
		client.Close()
		if ctx.Err() == nil && drain.Err() == nil {
			slog.Warn("Kafka 消费会话将重试", "error", errors.Join(err, leaveErr))
			pause(drain, time.Second)
		}
	}
}

func (r *Runtime) poll(ctx, drain context.Context, client, producer *kgo.Client) error {
	for ctx.Err() == nil && drain.Err() == nil {
		fetches := client.PollRecords(drain, r.settings.commitBatch())
		err := fetches.Err()
		if err == nil && drain.Err() == nil {
			fetches.EachPartition(func(part kgo.FetchTopicPartition) {
				if len(part.Records) > 0 {
					r.stats.setLag(part.Partition, part.HighWatermark-part.Records[0].Offset)
				}
			})
			// 保持分区内顺序。遇到首个失败即停止，提交的前缀只包含已落库或已确认死信的记录。
			var done []*kgo.Record
			for _, item := range fetches.Records() {
				if drain.Err() != nil || ctx.Err() != nil {
					break
				}
				if err = r.handle(ctx, producer, item); err != nil {
					break
				}
				done = append(done, item)
			}
			if len(done) > 0 {
				commit, cancel := context.WithTimeout(ctx, 2*time.Second)
				start := time.Now()
				commitErr := client.CommitRecords(commit, done...)
				cancel()
				r.stats.commits.Add(1)
				r.stats.commitMicros.Add(uint64(time.Since(start).Microseconds()))
				if commitErr != nil {
					r.stats.offsetErrors.Add(1)
					err = errors.Join(err, commitErr)
				} else {
					for _, item := range done {
						r.stats.delivered(item.Partition)
					}
				}
			}
		}
		client.AllowRebalance()
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (r *Runtime) handle(ctx context.Context, producer *kgo.Client, record *kgo.Record) error {
	event, err := decodeEvent(record.Key, record.Value)
	if err != nil {
		r.stats.consumeErrors.Add(1)
		return r.deadLetter(ctx, producer, record, "invalid_event")
	}
	for attempt := 0; ; attempt++ {
		dbCtx, cancel := context.WithTimeout(ctx, time.Second)
		start := time.Now()
		created, err := r.repo.Store(dbCtx, event)
		cancel()
		r.observe.Background("notification_store", time.Since(start))
		if err == nil {
			if created {
				r.stats.consumed.Add(1)
				r.observe.BackgroundDelay("notification", time.Since(event.OccurredAt))
			} else {
				r.stats.duplicates.Add(1)
			}
			return nil
		}
		r.stats.consumeErrors.Add(1)
		if errors.Is(err, repository.ErrEventMismatch) {
			return r.deadLetter(ctx, producer, record, "event_mismatch")
		}
		if attempt == 2 || !pause(ctx, 100*time.Millisecond<<attempt) {
			return err
		}
	}
}

func decodeEvent(key, payload []byte) (model.TerminalEvent, error) {
	var event model.TerminalEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return event, err
	}
	if err := event.Validate(); err != nil {
		return event, err
	}
	if string(key) != strconv.FormatUint(event.OrderID, 10) {
		return event, fmt.Errorf("Kafka Key 与订单 ID 不匹配")
	}
	return event, nil
}

func (r *Runtime) deadLetter(ctx context.Context, producer *kgo.Client, record *kgo.Record, reason string) error {
	payload, err := json.Marshal(DeadLetter{record.Topic, record.Partition, record.Offset, record.Key, record.Value, reason})
	if err != nil {
		return err
	}
	err = send(ctx, producer, &kgo.Record{Topic: r.settings.Dead(), Key: record.Key, Value: payload})
	if err == nil {
		r.stats.dead.Add(1)
		slog.Warn("Kafka 订单事件进入死信", "topic", record.Topic, "partition", record.Partition, "offset", record.Offset, "reason", reason)
	} else {
		r.stats.deadErrors.Add(1)
	}
	return err
}
