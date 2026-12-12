package admission

import (
	"context"
	"errors"
	"sync/atomic"
)

var ErrBusy = errors.New("数据库繁忙，请稍后重试")

// Gate 是连接使用前的无排队准入。多个业务共享同一预算时使用同一实例。
type Gate struct {
	slots    chan struct{}
	rejected atomic.Uint64
}

type Stats struct {
	Limit, InUse int
	Rejected     uint64
}

func New(limit int) *Gate {
	return &Gate{slots: make(chan struct{}, limit)}
}

func (g *Gate) Acquire(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if g == nil {
		return func() {}, nil
	}
	select {
	case g.slots <- struct{}{}:
		return func() { <-g.slots }, nil
	default:
		g.rejected.Add(1)
		return nil, ErrBusy
	}
}

func (g *Gate) Stats() Stats {
	return Stats{Limit: cap(g.slots), InUse: len(g.slots), Rejected: g.rejected.Load()}
}

type Budget struct {
	Read, Create, Action, Worker *Gate
}

func Partition(maxOpen, maxRead int) Budget {
	if maxOpen == 0 {
		// MySQL 池可显式使用不限连接配置，应用仍保留有限的准入。
		maxOpen = 100
	}
	switch maxOpen {
	case 1:
		shared := New(1)
		return Budget{shared, shared, shared, shared}
	case 2:
		core := New(1)
		return Budget{New(1), core, core, core}
	case 3:
		critical := New(1)
		return Budget{New(1), New(1), critical, critical}
	default:
		read := min(maxRead, maxOpen-3)
		core := maxOpen - read - 1
		create := max(1, core*2/3)
		return Budget{New(read), New(create), New(core - create), New(1)}
	}
}

// PartitionNotifications 在极小池沿用后台回收槽。
func PartitionNotifications(maxOpen, maxRead, slots int) (Budget, *Gate) {
	if maxOpen == 0 {
		maxOpen = 100
	}
	if maxOpen < 5 {
		budget := Partition(maxOpen, maxRead)
		return budget, budget.Worker
	}
	b := Partition(maxOpen-1, maxRead)
	// 投递器与串行消费者各至多占一条连接。只从读预算划拨，保留核心交易和回收额度。
	if slots == 2 && b.Read.Stats().Limit >= 2 {
		b.Read = New(b.Read.Stats().Limit - 1)
		return b, New(2)
	}
	return b, New(1)
}

func (b Budget) Stats() map[string]Stats {
	return map[string]Stats{
		"read": b.Read.Stats(), "create": b.Create.Stats(),
		"action": b.Action.Stats(), "worker": b.Worker.Stats(),
	}
}
