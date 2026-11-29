package handler

import (
	"encoding/base64"
	"math"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"github.com/Zhang02xin/SeatFlow/internal/service"
	"github.com/gin-gonic/gin"
)

func TestLifecycleHTTPValidation(t *testing.T) {
	router := gin.New()
	RegisterOrderLifecycle(router, service.NewOrderReservation(repository.NewOrderReservation(nil)))
	for _, tc := range []struct {
		method, path, body string
		buyers             []string
		status             int
		code               string
	}{
		{"GET", "/api/v1/orders", "", nil, 400, "INVALID_ARGUMENT"},
		{"GET", "/api/v1/orders", "", []string{"501", "502"}, 400, "INVALID_ARGUMENT"},
		{"GET", "/api/v1/orders", "", []string{"0"}, 400, "INVALID_ARGUMENT"},
		{"GET", "/api/v1/orders?limit=1&limit=1", "", []string{"501"}, 400, "INVALID_ARGUMENT"},
		{"GET", "/api/v1/orders?limit=51", "", []string{"501"}, 400, "INVALID_ARGUMENT"},
		{"GET", "/api/v1/orders?cursor=", "", []string{"501"}, 400, "INVALID_ARGUMENT"},
		{"GET", "/api/v1/orders?cursor=a&cursor=b", "", []string{"501"}, 400, "INVALID_ARGUMENT"},
		{"GET", "/api/v1/orders?cursor=%25", "", []string{"501"}, 400, "INVALID_ARGUMENT"},
		{"GET", "/api/v1/orders/0", "", []string{"501"}, 400, "INVALID_ARGUMENT"},
		{"GET", "/api/v1/orders/18446744073709551616", "", []string{"501"}, 400, "INVALID_ARGUMENT"},
		{"POST", "/api/v1/orders/1/pay", "{}", []string{"501"}, 400, "INVALID_ARGUMENT"},
		{"POST", "/api/v1/orders/1/cancel", " ", []string{"501"}, 400, "INVALID_ARGUMENT"},
		{"GET", "/api/v1/orders?limit=50", "", []string{"501"}, 503, "DATABASE_UNAVAILABLE"},
		{"GET", "/api/v1/orders/1", "", []string{"501"}, 503, "DATABASE_UNAVAILABLE"},
		{"POST", "/api/v1/orders/1/pay", "", []string{"501"}, 503, "ORDER_TRANSITION_RETRY"},
		{"POST", "/api/v1/orders/1/cancel", "", []string{"501"}, 503, "ORDER_TRANSITION_RETRY"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		for _, buyer := range tc.buyers {
			req.Header.Add("X-Dev-Buyer-ID", buyer)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.code) {
			t.Errorf("%s %s: 预期 %d %s，实际 %d %s", tc.method, tc.path, tc.status, tc.code, w.Code, w.Body)
		}
	}
}

func TestLifecycleCursor(t *testing.T) {
	at := time.Date(2026, 12, 4, 11, 22, 0, 123456000, time.UTC)
	cursor := encodeOrderCursor(at, math.MaxUint64)
	got, err := decodeOrderCursor(cursor)
	if err != nil || got.ID != math.MaxUint64 || !got.CreatedAt.Equal(at) {
		t.Fatalf("游标往返: %+v %v", got, err)
	}
	for _, payload := range []string{
		"2026-12-04T11:22:00.123456Z|0", "2026-12-04T11:22:00.123456Z|001",
		"2026-12-04T11:22:00Z|1", "0999-12-04T11:22:00.123456Z|1",
		"2026-02-30T11:22:00.123456Z|1", "2026-12-04T11:22:00.123456+00:00|1",
	} {
		if _, err := decodeOrderCursor(base64.RawURLEncoding.EncodeToString([]byte(payload))); err == nil {
			t.Errorf("拒绝无效游标 %q", payload)
		}
	}
}
