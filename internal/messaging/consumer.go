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

func (r *Runtime) consume(ctx context.Context, producer *kgo.Client) {
	for ctx.Err() == nil {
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
		err = r.poll(ctx, client, producer)
		// 任一步未确认都结束此会话，由已提交 Offset 决定下一次读取位置。
		client.AllowRebalance()
		leave, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		leaveErr := client.LeaveGroupContext(leave)
		cancel()
		client.Close()
		if ctx.Err() == nil {
			slog.Warn("Kafka 消费会话将重试", "error", errors.Join(err, leaveErr))
			pause(ctx, time.Second)
		}
	}
}

func (r *Runtime) poll(ctx context.Context, client, producer *kgo.Client) error {
	for ctx.Err() == nil {
		fetches := client.PollRecords(ctx, 1)
		err := fetches.Err()
		record := fetches.Records()
		if err == nil && len(record) != 0 {
			item := record[0]
			fetches.EachPartition(func(part kgo.FetchTopicPartition) {
				if part.Topic == item.Topic && part.Partition == item.Partition {
					r.stats.setLag(item.Partition, part.HighWatermark-item.Offset)
				}
			})
			err = r.handle(ctx, producer, item)
			if err == nil {
				commit, cancel := context.WithTimeout(ctx, 2*time.Second)
				err = client.CommitRecords(commit, item)
				cancel()
				if err != nil {
					r.stats.offsetErrors.Add(1)
				} else {
					r.stats.delivered(item.Partition)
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
		created, err := r.repo.Store(dbCtx, event)
		cancel()
		if err == nil {
			if created {
				r.stats.consumed.Add(1)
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
