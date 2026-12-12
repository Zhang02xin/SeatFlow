package main

import (
	"testing"
	"time"
)

func TestPhaseMetrics(t *testing.T) {
	p := phase{Seconds: 2}
	w := &workload{requests: []requestEntry{
		{op: "create", status: 201, duration: 2 * time.Millisecond},
		{op: "create", status: 409, code: "SEAT_UNAVAILABLE", duration: time.Millisecond},
		{op: "read", status: 503, code: "DATABASE_UNAVAILABLE", duration: 10 * time.Millisecond},
		{op: "replay", status: 200, duration: 3 * time.Millisecond},
		{op: "create", status: 500, code: "INTERNAL_ERROR", duration: 4 * time.Millisecond},
	}}
	p.summarize(w)
	if p.QPS != 2.5 || p.SuccessQPS != 1 || p.CreateTPS != 0.5 || p.ConflictRate != 0.2 || p.SystemErrorRate != 0.4 {
		t.Fatalf("速率或错误分类计算错误: %+v", p)
	}
	if p.LatencyMS != (latency{Mean: 4, P50: 3, P95: 10, P99: 10}) {
		t.Fatalf("延迟统计错误: %+v", p.LatencyMS)
	}
	if p.SuccessMS.P95 != 3 || p.SuccessByOpMS["create"].P99 != 2 {
		t.Fatal("成功延迟混入冲突或错误")
	}
	if p.OperationsMS["create"].P50 != 2 {
		t.Fatalf("建单 P50 错误: %+v", p.OperationsMS)
	}
}

func TestRetryAdmission(t *testing.T) {
	for _, code := range []string{"DATABASE_OVERLOADED", "ORDER_RESULT_UNKNOWN", "SALE_NOT_OPEN", "RATE_LIMITED"} {
		n := 0
		r := retryAdmission(t.Context(), func() outcome {
			n++
			if n == 1 {
				return outcome{status: 503, code: code}
			}
			return outcome{status: 201}
		})
		if code == "DATABASE_OVERLOADED" {
			if n != 2 || r.status != 201 {
				t.Fatal("准入拒绝未重试")
			}
		} else if n != 1 || r.code != code {
			t.Fatal("不应重试", code)
		}
	}
}
