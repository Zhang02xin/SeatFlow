package observability

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestAuthorizedMetricsAndBoundedTradeLabels(t *testing.T) {
	app := New()
	router := gin.New()
	router.Use(app.Middleware)
	router.POST("/api/v1/orders/:order_id/pay", func(c *gin.Context) {
		if c.Param("order_id") == "1" {
			c.Status(200)
			return
		}
		c.Set("seatflow_http_error", "DATABASE_OVERLOADED")
		c.Status(503)
	})
	for _, path := range []string{"/api/v1/orders/1/pay", "/api/v1/orders/6789123/pay", "/unknown-6789123"} {
		router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, path, nil))
	}

	const token = "observability_test_token_0123456789"
	handler := Handler(app.Registry, token)
	for _, header := range [][]string{nil, {"Bearer wrong"}, {"Bearer " + token, "Bearer " + token}} {
		res := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/metrics", nil)
		req.Header["Authorization"] = header
		handler.ServeHTTP(res, req)
		if res.Code != 404 {
			t.Fatalf("非授权采集返回 %d", res.Code)
		}
	}
	req := httptest.NewRequest("GET", "/metrics", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	data := res.Body.String()
	if res.Code != 200 || strings.Contains(data, "6789123") {
		t.Fatalf("异常状态、完整路径或业务 ID 出现在指标中: %d", res.Code)
	}
	for _, series := range []string{
		`seatflow_http_requests_total{code="503",method="POST",route="/api/v1/orders/:order_id/pay"} 1`,
		`seatflow_trade_total{action="pay",result="DATABASE_OVERLOADED"} 1`,
		`seatflow_trade_success_duration_seconds_count{action="pay"} 1`,
	} {
		if !strings.Contains(data, series) {
			t.Errorf("缺少 %s", series)
		}
	}
}
