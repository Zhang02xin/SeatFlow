package service

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"
)

func TestReservationHash(t *testing.T) {
	want := sha256.Sum256([]byte("v1\nshowtime_id=101\nseat_ids=701,702"))
	if got := reservationHash(101, []uint64{701, 702}); got != want {
		t.Fatalf("规范串摘要错误: %x", got)
	}
	if got := reservationHash(102, []uint64{701, 702}); got == want {
		t.Fatal("摘要应区分不同场次")
	}
}

func TestReservationSaleWindowBoundaries(t *testing.T) {
	open := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	closeAt := open.Add(time.Hour)
	for _, test := range []struct {
		status string
		at     time.Time
		want   bool
	}{
		{"ON_SALE", open.Add(-time.Microsecond), false},
		{"ON_SALE", open, true},
		{"ON_SALE", closeAt.Add(-time.Microsecond), true},
		{"ON_SALE", closeAt, false},
		{"CLOSED", open, false},
		{"DRAFT", open, false},
	} {
		if got := saleOpen(test.status, open, closeAt, test.at); got != test.want {
			t.Fatalf("%s %s: got %t want %t", test.status, test.at, got, test.want)
		}
	}
}

func TestReservationRetryStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if waitReservationRetry(ctx) {
		t.Fatal("取消后不应开始下次事务")
	}
}
