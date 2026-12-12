package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/admission"
	"github.com/Zhang02xin/SeatFlow/internal/model"
	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"gorm.io/gorm"
)

const (
	paid      = "PAID"
	cancelled = "CANCELLED"
	expired   = "EXPIRED"
)

var (
	ErrOrderNotFound        = errors.New("订单不存在")
	ErrOrderExpired         = errors.New("订单已到期")
	ErrOrderStateConflict   = errors.New("当前订单状态不允许此操作")
	ErrOrderTransitionRetry = errors.New("暂时无法更新订单，请重试同一操作")
)

type OrderState struct {
	ID        uint64     `json:"id,string"`
	Status    string     `json:"status"`
	ExpiresAt time.Time  `json:"expires_at"`
	PaidAt    *time.Time `json:"paid_at"`
	ClosedAt  *time.Time `json:"closed_at"`
}

func (s *OrderReservation) Pay(ctx context.Context, buyer, id uint64) (OrderState, error) {
	return s.changeOrder(ctx, buyer, id, paid)
}

func (s *OrderReservation) Cancel(ctx context.Context, buyer, id uint64) (OrderState, error) {
	return s.changeOrder(ctx, buyer, id, cancelled)
}

func (s *OrderReservation) changeOrder(ctx context.Context, buyer, id uint64, target string) (OrderState, error) {
	if buyer == 0 || id == 0 {
		return OrderState{}, ErrInvalidReservation
	}
	ctx, cancel := context.WithTimeout(ctx, ReservationBudget)
	defer cancel()
	order, changed, err := s.transitionOrder(ctx, buyer, id, target)
	if err == nil && !changed {
		s.metrics.TxEvent(lifecycleAction(target), "idempotent")
	}
	return orderState(order), err
}

func (s *OrderReservation) Expire(ctx context.Context, id uint64) (bool, error) {
	_, changed, err := s.transitionOrder(ctx, 0, id, expired)
	return changed, err
}

func lifecycleAction(target string) string {
	switch target {
	case paid:
		return "pay"
	case cancelled:
		return "cancel"
	default:
		return "expire"
	}
}

func (s *OrderReservation) transitionOrder(ctx context.Context, buyer, id uint64, target string) (model.Order, bool, error) {
	finish := s.finishReservationTx
	gate := s.budget.Action
	if target == expired {
		gate = s.budget.Worker
		// 等待驱动结束事务，确保 Worker 退出前没有剩余写操作。
		finish = func(_ context.Context, end func() error) (error, bool) { return end(), true }
	}
	for attempt := 1; attempt <= reservationAttempts; attempt++ {
		tx, release, err := s.repo.Begin(ctx, gate)
		if err != nil {
			return model.Order{}, false, orderTransitionError(err)
		}
		release = s.observeConnection(lifecycleAction(target), release)
		startedFinish := false
		defer func() {
			if !startedFinish {
				// 在事务体意外退出时也要回滚和归还连接。
				_ = endOrderTx(tx, release, false)
			}
		}()
		order, changed, bodyErr := s.applyOrderTransition(tx, buyer, id, target)
		if bodyErr == nil {
			bodyErr = ctx.Err()
		}
		if bodyErr == nil && changed {
			startedFinish = true
			err, acknowledged := finish(ctx, func() error { return endOrderTx(tx, release, true) })
			if acknowledged && err == nil {
				return order, true, nil
			}
			if acknowledged && errors.Is(err, sql.ErrTxDone) {
				return model.Order{}, false, ErrOrderTransitionRetry
			}
			slog.WarnContext(ctx, "订单状态提交回执异常", "order_id", id, "target", target,
				"attempt", attempt, "mysql_error", repository.ReservationMySQLNumber(err))
			return s.resolveOrderTransition(ctx, buyer, id, target, gate)
		}

		startedFinish = true
		err, acknowledged := finish(ctx, func() error { return endOrderTx(tx, release, false) })
		if !acknowledged || (err != nil && !errors.Is(err, sql.ErrTxDone)) {
			slog.WarnContext(ctx, "订单状态事务回滚回执异常", "order_id", id, "target", target,
				"attempt", attempt, "mysql_error", repository.ReservationMySQLNumber(err))
			return model.Order{}, false, ErrOrderTransitionRetry
		}
		number := repository.ReservationMySQLNumber(bodyErr)
		s.observeLockError(lifecycleAction(target), number)
		if number != 1213 && number != 1205 {
			return order, false, orderTransitionError(bodyErr)
		}
		slog.InfoContext(ctx, "订单状态事务已回滚", "order_id", id, "target", target,
			"attempt", attempt, "mysql_error", number)
		if attempt == reservationAttempts || !waitReservationRetry(ctx) {
			break
		}
		s.metrics.TxEvent(lifecycleAction(target), "retry")
		slog.InfoContext(ctx, "订单状态事务重试", "order_id", id, "next_attempt", attempt+1)
	}
	return model.Order{}, false, ErrOrderTransitionRetry
}

func (s *OrderReservation) applyOrderTransition(tx *gorm.DB, buyer, id uint64, target string) (model.Order, bool, error) {
	var order model.Order
	var err error
	if target == expired {
		order, err = s.repo.LockExpirationCandidate(tx, id)
	} else {
		order, err = s.repo.LifecycleOrder(tx, id, buyer, true)
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if target == expired {
			s.metrics.TxEvent("expire", "skip_locked_or_missing")
			return order, false, nil
		}
		err = ErrOrderNotFound
	}
	if err != nil {
		return order, false, err
	}
	if order.Status != pendingPayment {
		return order, false, terminalOrderResult(order.Status, target)
	}

	seats, err := s.repo.OrderSeats(tx, id)
	if err != nil {
		return order, false, err
	}
	if len(seats) == 0 || len(seats) != int(order.SeatCount) {
		return order, false, errors.New("订单明细数与座位数不匹配")
	}
	ids := make([]uint64, 0, len(seats))
	for i, seat := range seats {
		if seat.ShowtimeID != order.ShowtimeID || (i > 0 && seats[i-1].SeatID >= seat.SeatID) {
			return order, false, errors.New("订单明细场次或座位不一致")
		}
		ids = append(ids, seat.SeatID)
	}
	// 同单的占用修改必须先取得订单锁；其他建单只能插入未被占用的主键。
	now, err := s.repo.Now(tx)
	if err != nil {
		return order, false, err
	}
	if target == paid && !now.Before(order.ExpiresAt) {
		return order, false, ErrOrderExpired
	}
	if target == expired && now.Before(order.ExpiresAt) {
		return order, false, nil
	}

	held, err := s.repo.OrderAllocations(tx, id)
	if err != nil {
		return order, false, err
	}
	if !slices.Equal(seats, held) {
		return order, false, errors.New("当前占用归属或数量与订单明细不一致")
	}
	if target != paid {
		deleted, err := s.repo.DeleteOrderAllocations(tx, order, ids)
		if err != nil {
			return order, false, err
		}
		if deleted != int64(len(seats)) {
			return order, false, fmt.Errorf("释放占用影响 %d 行，预期 %d 行", deleted, len(seats))
		}
	}
	updated, err := s.repo.SetOrderStatus(tx, id, target, now)
	if err != nil {
		return order, false, err
	}
	if updated != 1 {
		return order, false, fmt.Errorf("订单状态更新影响 %d 行，预期 1 行", updated)
	}
	if s.terminalEvents {
		if err := repository.AppendTerminalEvent(tx, order, target, now); err != nil {
			return order, false, err
		}
	}
	order.Status = target
	if target == paid {
		order.PaidAt = &now
	} else {
		order.ClosedAt = &now
	}
	return order, true, nil
}

func (s *OrderReservation) resolveOrderTransition(ctx context.Context, buyer, id uint64, target string, gate *admission.Gate) (model.Order, bool, error) {
	if release, err := gate.Acquire(ctx); err == nil {
		defer release()
		order, err := s.repo.CommittedOrder(ctx, id, buyer)
		if err == nil && order.Status != pendingPayment {
			return order, order.Status == target, terminalOrderResult(order.Status, target)
		}
	}
	return model.Order{}, false, ErrOrderResultUnknown
}

func terminalOrderResult(status, target string) error {
	switch status {
	case paid, cancelled, expired:
		switch {
		case status == target || target == expired:
			return nil
		case status == expired:
			return ErrOrderExpired
		default:
			return ErrOrderStateConflict
		}
	default:
		return errors.New("订单状态无效")
	}
}

func orderTransitionError(err error) error {
	if repository.ReservationUnavailable(err) {
		return ErrOrderTransitionRetry
	}
	return err
}

func orderState(order model.Order) OrderState {
	return OrderState{ID: order.ID, Status: order.Status, ExpiresAt: order.ExpiresAt.UTC(),
		PaidAt: utcTimePointer(order.PaidAt), ClosedAt: utcTimePointer(order.ClosedAt)}
}

func utcTimePointer(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	utc := value.UTC()
	return &utc
}
