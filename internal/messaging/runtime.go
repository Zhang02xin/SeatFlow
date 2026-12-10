package messaging

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/admission"
	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"github.com/twmb/franz-go/pkg/kgo"
)

type Runtime struct {
	settings Settings
	repo     *repository.Notifications
	stats    metrics
}

func New(settings Settings, repo *repository.Notifications) *Runtime {
	return &Runtime{settings: settings, repo: repo, stats: metrics{lag: make(map[int32]int64)}}
}

func (r *Runtime) Run(ctx context.Context) {
	producer, err := NewProducer(r.settings)
	if err != nil {
		slog.Error("Kafka 生产者配置无效", "error", err)
		return
	}
	defer producer.Close()
	for ctx.Err() == nil {
		initCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := EnsureTopics(initCtx, producer, r.settings)
		cancel()
		if err == nil {
			break
		}
		r.stats.brokerErrors.Add(1)
		if !pause(ctx, time.Second) {
			return
		}
	}
	var tasks sync.WaitGroup
	tasks.Go(func() { r.dispatch(ctx, producer) })
	tasks.Go(func() { r.consume(ctx, producer) })
	tasks.Wait()
}

func (r *Runtime) dispatch(ctx context.Context, client *kgo.Client) {
	for ctx.Err() == nil {
		// Broker 整体不可达时不领取事件，避免停机消耗每条事件的尝试次数。
		probe, cancel := context.WithTimeout(ctx, time.Second)
		err := client.Ping(probe)
		cancel()
		if err != nil {
			r.stats.brokerErrors.Add(1)
			pause(ctx, time.Second)
			continue
		}

		dbCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		batch, err := r.repo.Claim(dbCtx, 4, 20*time.Second)
		cancel()
		if err != nil {
			r.stats.dispatchDBErrors.Add(1)
			pause(ctx, 500*time.Millisecond)
			continue
		}
		for _, row := range batch {
			if ctx.Err() != nil {
				return // 余下租约在恢复后重新领取。
			}
			start := time.Now()
			err := Publish(ctx, client, r.settings.Events(), row.TerminalEvent)
			r.stats.observePublish(time.Since(start))
			reason := ""
			if err != nil {
				r.stats.publishErrors.Add(1)
				reason = "kafka_publish"
			} else {
				r.stats.published.Add(1)
			}
			finishCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			err = r.finish(finishCtx, row, reason)
			cancel()
			if err != nil {
				r.stats.dispatchDBErrors.Add(1)
				if !errors.Is(err, repository.ErrLeaseLost) && ctx.Err() == nil {
					slog.Warn("Outbox 投递状态写回失败", "event_id", row.EventID, "error", err)
				}
			}
		}
		if len(batch) < 4 {
			pause(ctx, 350*time.Millisecond)
		}
	}
}

func (r *Runtime) finish(ctx context.Context, row repository.Delivery, reason string) error {
	delay := time.Second << min(row.Attempts-1, 5)
	for attempt := 0; ; attempt++ {
		err := r.repo.Finish(ctx, row, reason, delay)
		// 准入拒绝未执行 SQL。其他错误可能已有写入，交给原租约恢复。
		if !errors.Is(err, admission.ErrBusy) || attempt == 4 || !pause(ctx, 25*time.Millisecond<<attempt) {
			return err
		}
	}
}

func pause(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
