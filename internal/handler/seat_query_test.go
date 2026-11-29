package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"github.com/Zhang02xin/SeatFlow/internal/service"
	"github.com/gin-gonic/gin"
)

func TestSeatQueryParametersAndUnavailable(t *testing.T) {
	router := gin.New()
	router.GET("/healthz", Healthz)
	RegisterSeatQueries(router, service.NewSeatQuery(repository.NewSeatQuery(nil)))
	for _, tc := range []struct {
		path string
		http int
		code string
	}{
		{"/healthz", 200, ""},
		{"/api/v1/events", 503, "DATABASE_UNAVAILABLE"},
		{"/api/v1/events?limit=100&after_id=0", 503, "DATABASE_UNAVAILABLE"},
		{"/api/v1/events?limit=0", 400, "INVALID_ARGUMENT"},
		{"/api/v1/events?limit=101", 400, "INVALID_ARGUMENT"},
		{"/api/v1/events?limit=", 400, "INVALID_ARGUMENT"},
		{"/api/v1/events?limit=1&limit=1", 400, "INVALID_ARGUMENT"},
		{"/api/v1/events?limit=1&limit=abc", 400, "INVALID_ARGUMENT"},
		{"/api/v1/events?after_id=0&after_id=0", 400, "INVALID_ARGUMENT"},
		{"/api/v1/events?after_id=0&after_id=-1", 400, "INVALID_ARGUMENT"},
		{"/api/v1/events?after_id=-1", 400, "INVALID_ARGUMENT"},
		{"/api/v1/events?after_id=18446744073709551616", 400, "INVALID_ARGUMENT"},
		{"/api/v1/events?after_id=%ZZ", 400, "INVALID_ARGUMENT"},
		{"/api/v1/events/0/showtimes", 400, "INVALID_ARGUMENT"},
		{"/api/v1/events/1/showtimes", 503, "DATABASE_UNAVAILABLE"},
		{"/api/v1/showtimes/abc", 400, "INVALID_ARGUMENT"},
		{"/api/v1/showtimes/1", 503, "DATABASE_UNAVAILABLE"},
		{"/api/v1/showtimes/-1/seats", 400, "INVALID_ARGUMENT"},
		{"/api/v1/showtimes/1/seats", 503, "DATABASE_UNAVAILABLE"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
			if rec.Code != tc.http {
				t.Fatalf("HTTP %d，期望 %d，响应 %s", rec.Code, tc.http, rec.Body)
			}
			if tc.code != "" {
				var body struct {
					Error struct{ Code string }
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Error.Code != tc.code {
					t.Fatalf("期望错误码 %s，响应 %s，解析错误 %v", tc.code, rec.Body, err)
				}
			}
		})
	}
}
