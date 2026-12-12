package worker

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/admission"
	"github.com/Zhang02xin/SeatFlow/internal/observability"
	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"github.com/Zhang02xin/SeatFlow/internal/service"
)

const (
	expirationInterval = 2 * time.Second
	expirationBudget   = 5 * time.Second
	expirationBatch    = 50
)

type OrderExpiration struct {
	repo                               *repository.OrderReservation
	orders                             *service.OrderReservation
	cutoff                             time.Time
	after                              repository.ExpirationCandidate
	gate                               *admission.Gate
	metrics                            *observability.App
	scanned, released, skipped, failed atomic.Uint64
	scanErrors                         atomic.Uint64
}

type ExpirationStats struct{ Scanned, Released, Skipped, Failed, ScanErrors uint64 }

func (w *OrderExpiration) Stats() ExpirationStats {
	return ExpirationStats{w.scanned.Load(), w.released.Load(), w.skipped.Load(), w.failed.Load(), w.scanErrors.Load()}
}

func (w *OrderExpiration) Observe(metrics *observability.App) { w.metrics = metrics }

func NewOrderExpiration(repo *repository.OrderReservation, orders *service.OrderReservation) *OrderExpiration {
	return NewProtectedOrderExpiration(repo, orders, nil)
}

func NewProtectedOrderExpiration(repo *repository.OrderReservation, orders *service.OrderReservation, gate *admission.Gate) *OrderExpiration {
	return &OrderExpiration{repo: repo, orders: orders, gate: gate}
}

func (w *OrderExpiration) candidates(ctx context.Context) ([]repository.ExpirationCandidate, error) {
	release, err := w.gate.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if w.cutoff.IsZero() {
		cutoff, err := w.repo.ScanTime(ctx)
		if err != nil {
			return nil, err
		}
		w.cutoff = cutoff
	}
	return w.repo.ExpirationCandidates(ctx, w.cutoff, w.after, expirationBatch)
}

func (w *OrderExpiration) Run(ctx context.Context) {
	w.RunDraining(ctx, ctx)
}

func (w *OrderExpiration) RunDraining(ctx, drain context.Context) {
	for ctx.Err() == nil && drain.Err() == nil {
		if err := w.scanOnce(ctx, drain); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "扫描到期订单失败", "error", err)
		}
		timer := time.NewTimer(expirationInterval + rand.N(350*time.Millisecond))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-drain.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// ScanOnce 串行处理一页，同一 Worker 实例只由一个循环调用。
func (w *OrderExpiration) ScanOnce(ctx context.Context) error {
	return w.scanOnce(ctx, ctx)
}

func (w *OrderExpiration) scanOnce(ctx, drain context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, expirationBudget)
	defer cancel()
	if w.metrics != nil {
		start := time.Now()
		defer func() { w.metrics.Background("expiry_scan", time.Since(start)) }()
	}
	batch, err := w.candidates(ctx)
	if err != nil {
		w.scanErrors.Add(1)
		return err
	}
	var released, skipped, failed int
	w.scanned.Add(uint64(len(batch)))
	for _, candidate := range batch {
		if ctx.Err() != nil || drain.Err() != nil {
			break
		}
		changed, err := w.orders.Expire(ctx, candidate.ID)
		// 只移动到本轮实际尝试过的候选，未尝试项由下一轮重新查询。
		w.after = candidate
		switch {
		case err != nil:
			failed++
			slog.WarnContext(ctx, "到期订单释放失败", "order_id", candidate.ID, "error", err,
				"mysql_error", repository.ReservationMySQLNumber(err))
		case changed:
			released++
			w.metrics.BackgroundDelay("expiry", time.Since(candidate.ExpiresAt))
		default:
			skipped++
		}
	}
	w.released.Add(uint64(released))
	w.skipped.Add(uint64(skipped))
	w.failed.Add(uint64(failed))
	if len(batch) > 0 {
		slog.InfoContext(ctx, "到期订单扫描完成", "candidates", len(batch), "released", released,
			"skipped", skipped, "failed", failed, "expiration_lag", w.cutoff.Sub(batch[0].ExpiresAt))
	}
	if len(batch) < expirationBatch && len(batch) == released+skipped+failed {
		w.cutoff = time.Time{}
		w.after = repository.ExpirationCandidate{}
	}
	return nil
}
