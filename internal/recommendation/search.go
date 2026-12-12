// Package recommendation 只处理只读座位快照，不依赖缓存、数据库或 HTTP。
package recommendation

import (
	"cmp"
	"context"
	"errors"
	"math/bits"
	"slices"
	"strconv"
)

type Seat struct {
	ID                uint64 `json:"seat_id,string"`
	SectionCode       string `json:"section_code"`
	RowCode           string `json:"row_code"`
	Label             string `json:"seat_label"`
	SegmentNo         uint32 `json:"segment_no"`
	PositionInSegment uint32 `json:"position_in_segment"`
	PriceMinor        uint64 `json:"price_minor,string"`
	Status            string `json:"status"`
	Selectable        bool   `json:"selectable"`
}

const (
	MaxSeats = 20000
	MaxParty = 8
	TopK     = 3
)

var ErrInput = errors.New("推荐条件无效")
var ErrSize = errors.New("该场次超过智能选座规模上限")

type Options struct {
	Count               int
	Together            bool
	Budget              uint64
	Section, Preference string
}

func (o Options) Valid() bool {
	if o.Count < 1 || o.Count > MaxParty {
		return false
	}
	switch o.Preference {
	case "balanced", "front", "center", "price":
		return true
	}
	return false
}

type Choice struct {
	Seats    []Seat `json:"seats"`
	Total    uint64 `json:"total_minor,string"`
	Reason   string `json:"reason"`
	Together bool   `json:"together"`
}

type position struct {
	seat          *Seat
	rowNumber     uint64
	numeric       bool
	front, center int
}

func physical(a, b position) int {
	x, y := a.seat, b.seat
	if x.SectionCode != y.SectionCode {
		return cmp.Compare(x.SectionCode, y.SectionCode)
	}
	if a.numeric != b.numeric {
		if a.numeric {
			return -1
		}
		return 1
	}
	return cmp.Or(cmp.Compare(a.rowNumber, b.rowNumber), cmp.Compare(x.RowCode, y.RowCode),
		cmp.Compare(x.SegmentNo, y.SegmentNo), cmp.Compare(x.PositionInSegment, y.PositionInSegment), cmp.Compare(x.ID, y.ID))
}

func sameRow(a, b *Seat) bool { return a.SectionCode == b.SectionCode && a.RowCode == b.RowCode }

func adjacent(a, b *Seat) bool {
	return sameRow(a, b) && a.SegmentNo == b.SegmentNo && b.PositionInSegment > a.PositionInSegment && b.PositionInSegment-a.PositionInSegment == 1
}

// 位置基于全排布局，售出或停用不会改变其他座位的相对中心。
func layout(ctx context.Context, seats []Seat, section string) ([]position, uint64, error) {
	positions := make([]position, 0, len(seats))
	var highest uint64
	for i := range seats {
		s := &seats[i]
		if section != "" && section != s.SectionCode {
			continue
		}
		row, err := strconv.ParseUint(s.RowCode, 10, 64)
		positions = append(positions, position{seat: s, rowNumber: row, numeric: err == nil})
		highest = max(highest, s.PriceMinor)
	}
	if !slices.IsSortedFunc(positions, physical) {
		slices.SortFunc(positions, physical)
	}
	for start := 0; start < len(positions); {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		end, rows := start+1, 1
		for end < len(positions) && positions[end].seat.SectionCode == positions[start].seat.SectionCode {
			if !sameRow(positions[end-1].seat, positions[end].seat) {
				rows++
			}
			end++
		}
		for row := 0; start < end; row++ {
			stop := start + 1
			for stop < end && sameRow(positions[start].seat, positions[stop].seat) {
				stop++
			}
			for i := start; i < stop; i++ {
				p := &positions[i]
				p.front = 1000 * row / max(1, rows-1)
				offset := 2*(i-start) - (stop - start - 1)
				p.center = 1000 * max(offset, -offset) / max(1, stop-start-1)
			}
			start = stop
		}
	}
	return positions, highest, nil
}

type candidate struct {
	indexes [MaxParty]int
	total   uint64
	penalty int
}

// 用 128 位中间乘积把 uint64 金额归一化，避免乘法溢出和浮点舍入。
func priceCost(price, highest uint64) int {
	hi, lo := bits.Mul64(price, 1000)
	ratio, _ := bits.Div64(hi, lo, max(1, highest))
	return int(ratio)
}

func cost(p position, highest uint64, preference string) int {
	switch preference {
	case "front":
		return p.front
	case "center":
		return p.center
	case "price":
		return p.center + p.front
	default:
		return 2*p.front + 5*p.center + 3*priceCost(p.seat.PriceMinor, highest)
	}
}

func Search(ctx context.Context, seats []Seat, o Options) ([]Choice, error) {
	if !o.Valid() {
		return nil, ErrInput
	}
	if len(seats) > MaxSeats {
		return nil, ErrSize
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	positions, highest, err := layout(ctx, seats, o.Section)
	if err != nil {
		return nil, err
	}
	ranked := make([]candidate, 0, TopK+1)
	compare := func(a, b candidate) int {
		if o.Preference == "price" && a.total != b.total {
			return cmp.Compare(a.total, b.total)
		}
		return cmp.Or(cmp.Compare(a.penalty, b.penalty), cmp.Compare(a.total, b.total), slices.Compare(a.indexes[:], b.indexes[:]))
	}
	consider := func(window []int) {
		var c candidate
		copy(c.indexes[:], window)
		slices.Sort(c.indexes[:o.Count])
		for _, i := range window {
			p := positions[i]
			if p.seat.PriceMinor > o.Budget-c.total {
				return
			}
			c.total += p.seat.PriceMinor
			c.penalty += cost(p, highest, o.Preference)
		}
		at, duplicate := slices.BinarySearchFunc(ranked, c, compare)
		if duplicate || at >= TopK {
			return
		}
		ranked = slices.Insert(ranked, at, c)
		ranked = ranked[:min(len(ranked), TopK)]
	}
	var window [MaxParty]int
	run := 0
	var available []int
	if !o.Together {
		available = make([]int, 0, len(positions))
	}
	for i, p := range positions {
		if i%128 == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !p.seat.Selectable || p.seat.Status != "AVAILABLE" {
			run = 0
			continue
		}
		if !o.Together {
			available = append(available, i)
		}
		if run > 0 && !adjacent(positions[i-1].seat, p.seat) {
			run = 0
		}
		window[run%o.Count] = i
		run++
		if run >= o.Count {
			consider(window[:o.Count])
		}
	}
	together := len(ranked) > 0
	if !together && !o.Together && len(available) >= o.Count {
		// 最便宜的一组保证可行性，再从位置偏好序列选取有限窗口。
		for _, priceFirst := range []bool{true, false} {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			slices.SortFunc(available, func(a, b int) int {
				x, y := positions[a], positions[b]
				if priceFirst && x.seat.PriceMinor != y.seat.PriceMinor {
					return cmp.Compare(x.seat.PriceMinor, y.seat.PriceMinor)
				}
				return cmp.Or(cmp.Compare(cost(x, highest, o.Preference), cost(y, highest, o.Preference)), cmp.Compare(a, b))
			})
			for start := 0; start < min(32, len(available)-o.Count+1); start++ {
				consider(available[start : start+o.Count])
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reason := map[string]string{"balanced": "综合排位、居中度与票价", "price": "总价优先", "front": "优先靠前排", "center": "优先靠近排中央"}[o.Preference]
	if !together {
		reason = "分散就座 · " + reason
	} else if o.Count > 1 {
		reason = "同排连座 · " + reason
	}
	choices := make([]Choice, 0, len(ranked))
	for _, c := range ranked {
		choice := Choice{Total: c.total, Together: together, Reason: reason, Seats: make([]Seat, 0, o.Count)}
		for _, i := range c.indexes[:o.Count] {
			choice.Seats = append(choice.Seats, *positions[i].seat)
		}
		choices = append(choices, choice)
	}
	return choices, nil
}
