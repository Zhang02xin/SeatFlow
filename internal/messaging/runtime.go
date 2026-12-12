package messaging

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/admission"
	"github.com/Zhang02xin/SeatFlow/internal/observability"
	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"github.com/twmb/franz-go/pkg/kgo"
)

type Runtime struct {
	settings Settings
	repo     *repository.Notifications
	stats    metrics
	observe  *observability.App
}

func New(settings Settings, repo *repository.Notifications) *Runtime {
	return &Runtime{settings: settings, repo: repo, stats: metrics{lag: make(map[int32]int64)}}
}

func (r *Runtime) Observe(metrics *observability.App) { r.observe = metrics }

func (r *Runtime) Run(ctx context.Context) {
	r.RunDraining(ctx, ctx)
}

func (r *Runtime) RunDraining(ctx, drain context.Context) {
	producer, err := NewProducer(r.settings)
	if err != nil {
		slog.Error("Kafka 生产者配置无效", "error", err)
		return
	}
	defer producer.Close()
	for drain.Err() == nil {
		initCtx, cancel := context.WithTimeout(drain, 3*time.Second)
		err := EnsureTopics(initCtx, producer, r.settings)
		cancel()
		if err == nil {
			break
		}
		r.stats.brokerErrors.Add(1)
		if !pause(drain, time.Second) {
			return
		}
	}
	var tasks sync.WaitGroup
	tasks.Go(func() { r.dispatch(ctx, drain, producer) })
	tasks.Go(func() { r.consume(ctx, drain, producer) })
	tasks.Wait()
}

func (r *Runtime) dispatch(ctx, drain context.Context, client *kgo.Client) {
	for ctx.Err() == nil && drain.Err() == nil {
		// Broker 整体不可达时不领取事件，避免停机消耗每条事件的尝试次数。
		probe, cancel := context.WithTimeout(drain, time.Second)
		err := client.Ping(probe)
		cancel()
		if err != nil {
			r.stats.brokerErrors.Add(1)
			pause(drain, time.Second)
			continue
		}

		dbCtx, cancel := context.WithTimeout(drain, 2*time.Second)
		claimStart := time.Now()
		batch, err := r.repo.Claim(dbCtx, 4, 20*time.Second)
		cancel()
		r.observe.Background("outbox_claim", time.Since(claimStart))
		if err != nil {
			r.stats.dispatchDBErrors.Add(1)
			pause(drain, 500*time.Millisecond)
			continue
		}
		for _, row := range batch {
			if ctx.Err() != nil || drain.Err() != nil {
				return // 余下租约在恢复后重新领取。
			}
			if row.Attempts > 1 {
				r.stats.retries.Add(1)
			}
			if row.Takeover {
				r.stats.takeovers.Add(1)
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
				if errors.Is(err, repository.ErrLeaseLost) {
					r.stats.leaseLost.Add(1)
				}
				r.stats.dispatchDBErrors.Add(1)
				if !errors.Is(err, repository.ErrLeaseLost) && ctx.Err() == nil {
					slog.Warn("Outbox 投递状态写回失败", "event_id", row.EventID, "error", err)
				}
			}
		}
		if len(batch) < 4 {
			pause(drain, 350*time.Millisecond)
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
