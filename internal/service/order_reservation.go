package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/admission"
	"github.com/Zhang02xin/SeatFlow/internal/model"
	"github.com/Zhang02xin/SeatFlow/internal/observability"
	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"gorm.io/gorm"
)

const (
	MaxReservationSeats = 8
	ReservationBudget   = 5 * time.Second
	reservationAttempts = 3
	reservationHold     = 5 * time.Minute
	pendingPayment      = "PENDING_PAYMENT"
)

var (
	ErrInvalidReservation  = errors.New("请求参数无效")
	ErrReservationNotFound = errors.New("场次不存在")
	ErrSaleNotOpen         = errors.New("场次不在售卖窗口")
	ErrPriceChanged        = errors.New("票价或币种已变化，请重新选座")
	ErrSeatUnavailable     = errors.New("所选座位不可用")
	ErrIdempotencyConflict = errors.New("幂等键已用于不同的请求")
	ErrReservationRetry    = errors.New("暂时无法创建订单，请使用原幂等键重试")
	ErrOrderResultUnknown  = errors.New("订单提交结果未知，请使用原幂等键重试")
	errRequestKeyTaken     = errors.New("请求键被并发事务占用")
)

type Quote struct {
	Currency string
	Total    uint64
}

type ReservationRequest struct {
	Quote      *Quote
	BuyerID    uint64
	RequestKey string
	ShowtimeID uint64
	SeatIDs    []uint64
}

type Reservation struct {
	ID         uint64            `json:"id,string"`
	ShowtimeID uint64            `json:"showtime_id,string"`
	Status     string            `json:"status"`
	SeatCount  uint32            `json:"seat_count"`
	TotalMinor uint64            `json:"total_minor,string"`
	Currency   string            `json:"currency"`
	CreatedAt  time.Time         `json:"created_at"`
	ExpiresAt  time.Time         `json:"expires_at"`
	Items      []ReservationItem `json:"items"`
}

type ReservationItem struct {
	SeatID         uint64 `json:"seat_id,string"`
	SectionCode    string `json:"section_code"`
	RowCode        string `json:"row_code"`
	SeatLabel      string `json:"seat_label"`
	UnitPriceMinor uint64 `json:"unit_price_minor,string"`
}

type OrderReservation struct {
	repo           *repository.OrderReservation
	budget         admission.Budget
	finishing      sync.WaitGroup
	terminalEvents bool
	metrics        *observability.App
}

func NewOrderReservation(repo *repository.OrderReservation) *OrderReservation {
	return NewProtectedOrderReservation(repo, admission.Budget{})
}

func NewProtectedOrderReservation(repo *repository.OrderReservation, budget admission.Budget) *OrderReservation {
	return &OrderReservation{repo: repo, budget: budget}
}

func (s *OrderReservation) Observe(metrics *observability.App) { s.metrics = metrics }

func (s *OrderReservation) observeConnection(action string, release func()) func() {
	if s.metrics == nil {
		return release
	}
	start := time.Now()
	return func() { release(); s.metrics.TxDuration(action, time.Since(start).Seconds()) }
}

func (s *OrderReservation) observeLockError(action string, number uint16) {
	switch number {
	case 1213:
		s.metrics.TxEvent(action, "deadlock")
	case 1205:
		s.metrics.TxEvent(action, "lock_timeout")
	}
}

// EnableTerminalEvents 只在初始化时调用，要求订单通知迁移已完成。
func (s *OrderReservation) EnableTerminalEvents() {
	s.terminalEvents = true
}

func (s *OrderReservation) Create(ctx context.Context, req ReservationRequest) (Reservation, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, ReservationBudget)
	defer cancel()
	if req.BuyerID == 0 || req.ShowtimeID == 0 || len(req.SeatIDs) == 0 || len(req.SeatIDs) > MaxReservationSeats {
		return Reservation{}, false, ErrInvalidReservation
	}
	req.SeatIDs = slices.Clone(req.SeatIDs)
	slices.Sort(req.SeatIDs)
	for i, seatID := range req.SeatIDs {
		if seatID == 0 || (i > 0 && req.SeatIDs[i-1] == seatID) {
			return Reservation{}, false, ErrInvalidReservation
		}
	}
	key := []byte(req.RequestKey)
	hash := reservationHash(req.ShowtimeID, req.SeatIDs)
	if req.Quote != nil {
		// 旧请求仍用 v1 摘要，报价随推荐建单意图持久化。
		hash = sha256.Sum256(fmt.Appendf(hash[:], "\nquote=%s:%d", req.Quote.Currency, req.Quote.Total))
	}
	if existing, err := s.replay(ctx, req.BuyerID, key, hash[:]); existing != nil || err != nil {
		if repository.ReservationUnavailable(err) {
			err = ErrReservationRetry
		}
		return replayResult(existing, err)
	}

	for attempt := 1; attempt <= reservationAttempts; attempt++ {
		tx, release, err := s.repo.Begin(ctx, s.budget.Create)
		if err != nil {
			return Reservation{}, false, reservationFailure(err)
		}

		release = s.observeConnection("create", release)
		startedFinish := false
		defer func() {
			if !startedFinish {
				// 在事务体意外退出时也要回滚和归还连接。
				_ = endOrderTx(tx, release, false)
			}
		}()
		order, items, bodyErr := s.writeReservation(tx, req, key, hash[:])
		// 在发出 COMMIT 前检查取消。此分支的数据库没有收到提交请求。
		if bodyErr == nil {
			bodyErr = ctx.Err()
		}
		if bodyErr == nil {
			startedFinish = true
			commitErr, acknowledged := s.finishReservationTx(ctx, func() error { return endOrderTx(tx, release, true) })
			if acknowledged && commitErr == nil {
				return reservationResult(order, items), true, nil
			}
			// 本事务唯一的提交调用若返回 ErrTxDone，只可能是上下文先触发自动回滚。
			if acknowledged && errors.Is(commitErr, sql.ErrTxDone) {
				return Reservation{}, false, ErrReservationRetry
			}
			slog.Warn("订单提交回执异常", "showtime_id", req.ShowtimeID, "order_id", order.ID,
				"attempt", attempt, "mysql_error", repository.ReservationMySQLNumber(commitErr))
			if ctx.Err() != nil {
				return Reservation{}, false, ErrOrderResultUnknown
			}
			existing, err := s.replay(ctx, req.BuyerID, key, hash[:])
			if existing != nil || errors.Is(err, ErrIdempotencyConflict) {
				return replayResult(existing, err)
			}
			return Reservation{}, false, ErrOrderResultUnknown
		}

		startedFinish = true
		rollbackErr, acknowledged := s.finishReservationTx(ctx, func() error { return endOrderTx(tx, release, false) })
		if !acknowledged || (rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone)) {
			slog.Warn("建单事务回滚回执异常", "showtime_id", req.ShowtimeID, "order_id", order.ID,
				"attempt", attempt, "mysql_error", repository.ReservationMySQLNumber(rollbackErr))
			// 从未发出 COMMIT。回滚回执异常时，本次不启动新的写事务。
			return Reservation{}, false, ErrReservationRetry
		}

		if errors.Is(bodyErr, errRequestKeyTaken) {
			existing, err := s.replay(ctx, req.BuyerID, key, hash[:])
			if existing == nil && (err == nil || repository.ReservationUnavailable(err)) {
				err = ErrReservationRetry
			}
			return replayResult(existing, err)
		}

		number := repository.ReservationMySQLNumber(bodyErr)
		s.observeLockError("create", number)
		if number != 1213 && number != 1205 {
			if !errors.Is(bodyErr, ErrReservationNotFound) && !errors.Is(bodyErr, ErrSaleNotOpen) &&
				!errors.Is(bodyErr, ErrSeatUnavailable) && !errors.Is(bodyErr, ErrPriceChanged) && !repository.ReservationUnavailable(bodyErr) {
				slog.Error("建单事务体异常", "showtime_id", req.ShowtimeID, "order_id", order.ID,
					"attempt", attempt, "mysql_error", number)
			}
			return Reservation{}, false, reservationFailure(bodyErr)
		}
		slog.Info("建单事务已回滚", "showtime_id", req.ShowtimeID, "order_id", order.ID,
			"attempt", attempt, "mysql_error", number)
		if attempt == reservationAttempts || !waitReservationRetry(ctx) {
			return Reservation{}, false, ErrReservationRetry
		}
		s.metrics.TxEvent("create", "retry")
		slog.InfoContext(ctx, "建单事务重试", "showtime_id", req.ShowtimeID, "next_attempt", attempt+1)
	}
	return Reservation{}, false, ErrReservationRetry
}

func (s *OrderReservation) writeReservation(tx *gorm.DB, req ReservationRequest, key, hash []byte) (model.Order, []model.OrderItem, error) {
	show, err := s.repo.LockShowtime(tx, req.ShowtimeID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = ErrReservationNotFound
	}
	if err != nil {
		return model.Order{}, nil, err
	}
	now, err := s.repo.Now(tx)
	if err != nil {
		return model.Order{}, nil, err
	}
	order := model.Order{
		ShowtimeID: req.ShowtimeID, BuyerID: req.BuyerID, RequestKey: key, RequestHash: hash,
		Status: pendingPayment, SeatCount: uint32(len(req.SeatIDs)), Currency: show.Currency,
		CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(reservationHold),
	}
	rows, err := s.repo.InsertOrder(tx, &order)
	if repository.IsRequestKeyConflict(err) {
		return order, nil, errRequestKeyTaken
	}
	if err := checkReservationWrite(rows, 1, err); err != nil {
		return order, nil, err
	}

	// 必须先参与幂等键竞争，再拒绝当前已经关闭或变成草稿的场次。
	if show.Status == "DRAFT" {
		return order, nil, ErrReservationNotFound
	}
	if show.Status != "ON_SALE" {
		return order, nil, ErrSaleNotOpen
	}

	seats := make([]model.ShowSeat, 0, len(req.SeatIDs))
	for _, seatID := range req.SeatIDs {
		// 共享锁稳定可售开关和价格，同座归属由占用主键裁决。
		seat, err := s.repo.LockSeatForShare(tx, show.ID, seatID)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		}
		if err != nil {
			return order, nil, err
		}
		seats = append(seats, seat)
	}
	observed, err := s.repo.Now(tx)
	if err != nil {
		return order, nil, err
	}
	if !saleOpen(show.Status, show.SalesOpenAt, show.SalesCloseAt, observed) {
		return order, nil, ErrSaleNotOpen
	}
	if len(seats) != len(req.SeatIDs) {
		return order, nil, ErrSeatUnavailable
	}
	for _, seat := range seats {
		if !seat.SaleEnabled {
			return order, nil, ErrSeatUnavailable
		}
	}
	labels, err := s.repo.SeatLabels(tx, seats[0].VenueID, req.SeatIDs)
	if err != nil {
		return order, nil, err
	}
	items := make([]model.OrderItem, 0, len(seats))
	allocations := make([]model.SeatAllocation, 0, len(seats))
	for _, seat := range seats {
		if math.MaxUint64-order.TotalMinor < seat.PriceMinor {
			return order, nil, errors.New("订单金额溢出")
		}
		label, found := labels[seat.SeatID]
		if !found {
			return order, nil, errors.New("场次库存缺少物理座位快照来源")
		}
		order.TotalMinor += seat.PriceMinor
		items = append(items, model.OrderItem{OrderID: order.ID, ShowtimeID: show.ID, SeatID: seat.SeatID,
			SectionCodeSnapshot: label.SectionCode, RowCodeSnapshot: label.RowCode,
			SeatLabelSnapshot: label.SeatLabel, UnitPriceMinor: seat.PriceMinor})
		allocations = append(allocations, model.SeatAllocation{ShowtimeID: show.ID, SeatID: seat.SeatID, OrderID: order.ID})
	}
	if req.Quote != nil && (req.Quote.Currency != order.Currency || req.Quote.Total != order.TotalMinor) {
		return order, nil, ErrPriceChanged
	}
	rows, err = s.repo.InsertItems(tx, items)
	if err := checkReservationWrite(rows, len(items), err); err != nil {
		return order, nil, err
	}
	// 按座位升序插入。唯一键检查可能等待其他建单提交或旧占用删除，不能用快照预读代替。
	rows, err = s.repo.InsertAllocations(tx, allocations)
	seatConflict := repository.ReservationMySQLNumber(err) == 1062
	if !seatConflict {
		if err := checkReservationWrite(rows, len(allocations), err); err != nil {
			return order, nil, err
		}
	}
	observed, err = s.repo.Now(tx)
	if err != nil {
		return order, nil, err
	}
	if !saleOpen(show.Status, show.SalesOpenAt, show.SalesCloseAt, observed) {
		return order, nil, ErrSaleNotOpen
	}
	if seatConflict {
		return order, nil, ErrSeatUnavailable
	}
	provisionalExpiry := order.ExpiresAt
	order.CreatedAt, order.UpdatedAt = observed, observed
	order.ExpiresAt = observed.Add(reservationHold)
	if order.ExpiresAt.After(show.StartsAt) {
		order.ExpiresAt = show.StartsAt.UTC()
	}
	if !order.ExpiresAt.After(observed) {
		return order, nil, errors.New("订单到期时间早于或等于创建时间")
	}
	if order.TotalMinor != 0 || !now.Equal(observed) || !provisionalExpiry.Equal(order.ExpiresAt) {
		rows, err = s.repo.UpdateOrder(tx, order)
		if err := checkReservationWrite(rows, 1, err); err != nil {
			return order, nil, err
		}
	}
	return order, items, nil
}

func (s *OrderReservation) replay(ctx context.Context, buyerID uint64, key, hash []byte) (*Reservation, error) {
	release, err := s.budget.Create.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	order, err := s.repo.Find(ctx, buyerID, key)
	if order == nil || err != nil {
		return nil, err
	}
	if !bytes.Equal(order.RequestHash, hash) {
		return nil, ErrIdempotencyConflict
	}
	items, err := s.repo.Items(ctx, order.ID)
	if err != nil {
		return nil, err
	}
	if len(items) != int(order.SeatCount) {
		return nil, errors.New("重放订单的明细数量与座位数量不一致")
	}
	result := reservationResult(*order, items)
	return &result, nil
}

func replayResult(result *Reservation, err error) (Reservation, bool, error) {
	if result == nil {
		return Reservation{}, false, err
	}
	return *result, false, err
}

func reservationResult(order model.Order, items []model.OrderItem) Reservation {
	result := Reservation{
		ID: order.ID, ShowtimeID: order.ShowtimeID, Status: order.Status, SeatCount: order.SeatCount,
		TotalMinor: order.TotalMinor, Currency: order.Currency, CreatedAt: order.CreatedAt.UTC(),
		ExpiresAt: order.ExpiresAt.UTC(), Items: make([]ReservationItem, 0, len(items)),
	}
	for _, item := range items {
		result.Items = append(result.Items, reservationItem(item))
	}
	return result
}

func reservationItem(item model.OrderItem) ReservationItem {
	return ReservationItem{
		SeatID: item.SeatID, SectionCode: item.SectionCodeSnapshot, RowCode: item.RowCodeSnapshot,
		SeatLabel: item.SeatLabelSnapshot, UnitPriceMinor: item.UnitPriceMinor,
	}
}

func reservationHash(showtimeID uint64, seats []uint64) [32]byte {
	canonical := strconv.AppendUint([]byte("v1\nshowtime_id="), showtimeID, 10)
	canonical = append(canonical, "\nseat_ids="...)
	for i, seat := range seats {
		if i > 0 {
			canonical = append(canonical, ',')
		}
		canonical = strconv.AppendUint(canonical, seat, 10)
	}
	return sha256.Sum256(canonical)
}

func checkReservationWrite(rows int64, expected int, err error) error {
	if err != nil {
		return err
	}
	if rows != int64(expected) {
		return fmt.Errorf("建单写入影响 %d 行，预期 %d 行", rows, expected)
	}
	return nil
}

func reservationFailure(err error) error {
	if repository.ReservationUnavailable(err) {
		return ErrReservationRetry
	}
	return err
}

func waitReservationRetry(ctx context.Context) bool {
	timer := time.NewTimer(time.Duration(30+rand.IntN(71)) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}

// 驱动的 Commit 和 Rollback 没有上下文参数。请求停止等待后，
// 仅让已经开始的结束操作收尾，且由连接的读写超时兜底。
// WaitForTransactions 在所有订单请求停止后等待驱动完成事务结束操作。
func (s *OrderReservation) WaitForTransactions() {
	s.finishing.Wait()
}

func (s *OrderReservation) finishReservationTx(ctx context.Context, finish func() error) (error, bool) {
	done := make(chan error, 1)
	s.finishing.Add(1)
	go func() {
		defer s.finishing.Done()
		done <- finish()
	}()
	select {
	case err := <-done:
		return err, true
	case <-ctx.Done():
		return ctx.Err(), false
	}
}

func endOrderTx(tx *gorm.DB, release func(), commit bool) error {
	defer release()
	if commit {
		return tx.Commit().Error
	}
	return tx.Rollback().Error
}
