package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/handler"
	"github.com/gin-gonic/gin"
)

func TestSystemStatus(t *testing.T) {
	const path = "/api/v1/system/status"
	started := time.Now().Add(-3 * time.Second)
	router := gin.New()
	router.Use(protectIngress("test-key", "a"))
	router.GET(path, handler.SystemStatus(started))

	req := httptest.NewRequest(http.MethodGet, path, nil)
	denied := httptest.NewRecorder()
	router.ServeHTTP(denied, req)
	if denied.Code != http.StatusForbidden {
		t.Fatalf("未通过入口保护的请求返回 %d", denied.Code)
	}

	req.Header.Set(proxyKey, "test-key")
	w := httptest.NewRecorder()
	before := time.Now()
	router.ServeHTTP(w, req)
	after := time.Now()
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("响应异常 %d %v", w.Code, w.Header())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body) != 4 || body["service_name"] != "SeatFlow" || body["started_at"] != started.UTC().Format(time.RFC3339) {
		t.Fatalf("实例信息异常 %v", body)
	}
	stamp, _ := body["server_time"].(string)
	now, err := time.Parse("2006-01-02T15:04:05Z", stamp)
	if err != nil || now.Before(before.Truncate(time.Second)) || now.After(after) {
		t.Fatalf("服务器时间异常 %q", stamp)
	}
	uptime, ok := body["uptime_seconds"].(float64)
	if !ok || uptime != float64(int64(uptime)) || uptime < 3 || uptime > float64(after.Sub(started)/time.Second) {
		t.Fatalf("运行时长异常 %v", body)
	}
}
