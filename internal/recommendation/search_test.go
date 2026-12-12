package recommendation

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"testing"
)

func layoutFixture(n, occupied int) []Seat {
	seats := make([]Seat, n)
	for i := range seats {
		seats[i] = Seat{ID: uint64(i + 1), SectionCode: "A", RowCode: strconv.Itoa(i/20 + 1), SegmentNo: uint32(i%20/10 + 1), PositionInSegment: uint32(i%10 + 1), Label: strconv.Itoa(i + 100), PriceMinor: 100, Status: "AVAILABLE", Selectable: true}
		if i*37%100 < occupied {
			seats[i].Status = "HELD"
			seats[i].Selectable = false
		}
	}
	return seats
}

func TestPhysicalBoundaries(t *testing.T) {
	opts := Options{Count: 2, Together: true, Budget: 200, Preference: "center"}
	for name, alter := range map[string]func(*Seat){
		"过道": func(s *Seat) { s.SegmentNo++ }, "跨区": func(s *Seat) { s.SectionCode = "B" },
		"跨排": func(s *Seat) { s.RowCode = "2" }, "位置缺口": func(s *Seat) { s.PositionInSegment++ },
		"已售": func(s *Seat) { s.Status = "SOLD" }, "停用": func(s *Seat) { s.Selectable = false },
		"超预算": func(s *Seat) { s.PriceMinor++ }, "金额溢出": func(s *Seat) { s.PriceMinor = math.MaxUint64 },
	} {
		t.Run(name, func(t *testing.T) {
			seats := layoutFixture(2, 0)
			alter(&seats[1])
			result, err := Search(t.Context(), seats, opts)
			if err != nil || len(result) != 0 {
				t.Fatalf("%v %v", result, err)
			}
		})
	}
	seats := layoutFixture(3, 0)
	seats[0].Label = "88"
	seats[2].Status = "HELD"
	result, err := Search(t.Context(), seats, opts)
	if err != nil || len(result) != 1 || result[0].Total != 200 || result[0].Seats[0].ID != 1 {
		t.Fatal(result, err)
	}
	seats[1].Selectable = false
	seats[2].Status = "AVAILABLE"
	opts.Together = false
	result, err = Search(t.Context(), seats, opts)
	if err != nil || len(result) != 1 || result[0].Together || result[0].Seats[1].ID != 3 {
		t.Fatal(result, err)
	}
	opts.Budget = 199
	if items, _ := Search(t.Context(), seats, opts); len(items) != 0 {
		t.Fatal("分散组合超预算")
	}
}

func TestRanking(t *testing.T) {
	seats := layoutFixture(40, 0)
	seats[22].PriceMinor = 1
	for pref, id := range map[string]uint64{"front": 1, "center": 10, "price": 23, "balanced": 10} {
		opts := Options{Count: 1, Budget: 100, Preference: pref}
		result, err := Search(t.Context(), seats, opts)
		if err != nil || len(result) != TopK || result[0].Seats[0].ID != id {
			t.Fatalf("%s: %v %v", pref, result, err)
		}
		reversed := slices.Clone(seats)
		slices.Reverse(reversed)
		again, err := Search(t.Context(), reversed, opts)
		if err != nil || !reflect.DeepEqual(result, again) {
			t.Fatal("输入顺序改变结果")
		}
	}
	seats[0].SectionCode = "B"
	opts := Options{Count: 1, Preference: "balanced", Section: "B", Budget: 100}
	result, err := Search(t.Context(), seats, opts)
	if err != nil || len(result) != 1 || result[0].Seats[0].ID != 1 {
		t.Fatal(result, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Search(ctx, seats, opts); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := Search(t.Context(), make([]Seat, MaxSeats+1), opts); !errors.Is(err, ErrSize) {
		t.Fatal(err)
	}
}

func BenchmarkSearch(b *testing.B) {
	for _, size := range []int{144, 2000, 20000} {
		for _, occupied := range []int{0, 60, 90} {
			b.Run(fmt.Sprintf("%d占用%d", size, occupied), func(b *testing.B) {
				seats := layoutFixture(size, occupied)
				opts := Options{Count: 3, Budget: 300, Preference: "balanced"}
				b.ReportAllocs()
				for b.Loop() {
					if items, err := Search(b.Context(), seats, opts); err != nil || len(items) == 0 {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
