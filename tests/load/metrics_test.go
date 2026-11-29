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
	if p.OperationsMS["create"].P50 != 2 {
		t.Fatalf("建单 P50 错误: %+v", p.OperationsMS)
	}
}
