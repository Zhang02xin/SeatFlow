package service

import (
	"testing"
	"time"
)

func TestSaleOpen(t *testing.T) {
	openAt := time.Date(2026, 12, 4, 10, 30, 0, 0, time.UTC)
	closeAt := openAt.Add(time.Hour)
	for _, tc := range []struct {
		name, status string
		observedAt   time.Time
		want         bool
	}{
		{"开售前", "ON_SALE", openAt.Add(-time.Microsecond), false},
		{"开售时刻", "ON_SALE", openAt, true},
		{"停售前", "ON_SALE", closeAt.Add(-time.Microsecond), true},
		{"停售时刻", "ON_SALE", closeAt, false},
		{"停售后", "ON_SALE", closeAt.Add(time.Microsecond), false},
		{"已关闭", "CLOSED", openAt, false},
		{"草稿", "DRAFT", openAt, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := saleOpen(tc.status, openAt, closeAt, tc.observedAt); got != tc.want {
				t.Errorf("售卖窗口判断为 %t，期望 %t", got, tc.want)
			}
		})
	}
}

func TestSeatStatus(t *testing.T) {
	paid, pending, cancelled, expired := "PAID", "PENDING_PAYMENT", "CANCELLED", "EXPIRED"
	for _, tc := range []struct {
		name       string
		enabled    bool
		allocation bool
		order      *string
		want       string
		wantErr    bool
	}{
		{"空闲", true, false, nil, "AVAILABLE", false},
		{"停用", false, false, nil, "DISABLED", false},
		{"待支付占用", true, true, &pending, "HELD", false},
		{"已售", true, true, &paid, "SOLD", false},
		{"占用优先于库存开关", false, true, &paid, "SOLD", false},
		{"缺失订单", true, true, nil, "", true},
		{"已取消订单仍占用", true, true, &cancelled, "", true},
		{"已过期订单仍占用", true, true, &expired, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := seatStatus(tc.enabled, tc.allocation, tc.order)
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Errorf("座位状态 %q、错误 %v，期望状态 %q、有错误 %t", got, err, tc.want, tc.wantErr)
			}
		})
	}
}
