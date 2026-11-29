package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"github.com/Zhang02xin/SeatFlow/internal/service"
	"github.com/gin-gonic/gin"
)

func TestOrderReservationRequest(t *testing.T) {
	router := gin.New()
	RegisterOrderReservation(router, service.NewOrderReservation(repository.NewOrderReservation(nil)))
	valid := `{"showtime_id":"101","seat_ids":["702","0701"]}`
	tests := []struct {
		name, body string
		header     string
		values     []string
		chunked    bool
		wantStatus int
	}{
		{name: "正常输入进入 Service", body: valid, wantStatus: 503},
		{name: "最多八座", body: `{"showtime_id":"101","seat_ids":["1","2","3","4","5","6","7","8"]}`, wantStatus: 503},
		{name: "uint64 上界", body: `{"showtime_id":"18446744073709551615","seat_ids":["18446744073709551615"]}`, wantStatus: 503},
		{name: "重复 Content-Type", body: valid, header: "Content-Type", values: []string{"application/json", "application/json"}},
		{name: "无 Content-Type", body: valid, header: "Content-Type"},
		{name: "非 JSON", body: valid, header: "Content-Type", values: []string{"text/plain"}},
		{name: "缺少请求键", body: valid, header: "Idempotency-Key"},
		{name: "重复请求键", body: valid, header: "Idempotency-Key", values: []string{"same", "same"}},
		{name: "合并的请求键", body: valid, header: "Idempotency-Key", values: []string{"a,b"}},
		{name: "请求键太长", body: valid, header: "Idempotency-Key", values: []string{strings.Repeat("a", 65)}},
		{name: "请求键包含空格", body: valid, header: "Idempotency-Key", values: []string{"a b"}},
		{name: "请求键非 ASCII", body: valid, header: "Idempotency-Key", values: []string{"购票"}},
		{name: "缺少购票人", body: valid, header: "X-Dev-Buyer-ID"},
		{name: "重复购票人", body: valid, header: "X-Dev-Buyer-ID", values: []string{"501", "501"}},
		{name: "购票人含符号", body: valid, header: "X-Dev-Buyer-ID", values: []string{"+501"}},
		{name: "购票人溢出", body: valid, header: "X-Dev-Buyer-ID", values: []string{"18446744073709551616"}},
		{name: "购票人为零", body: valid, header: "X-Dev-Buyer-ID", values: []string{"0"}},
		{name: "超过请求体上限", body: valid + strings.Repeat(" ", 4096)},
		{name: "流式请求超过上限", body: valid + strings.Repeat(" ", 4096), chunked: true},
		{name: "多余 JSON", body: valid + "{}"},
		{name: "重复字段", body: `{"showtime_id":"101","showtime_id":"101","seat_ids":["701"]}`},
		{name: "重复座位字段", body: `{"showtime_id":"101","seat_ids":[],"seat_ids":["701"]}`},
		{name: "未知字段", body: `{"showtime_id":"101","seat_ids":["701"],"price":"1"}`},
		{name: "错误字段大小写", body: `{"Showtime_ID":"101","seat_ids":["701"]}`},
		{name: "对象缺少字段", body: `{"showtime_id":"101"}`},
		{name: "非对象", body: "[]"},
		{name: "JSON 截断", body: valid[:len(valid)-1]},
		{name: "场次为空", body: `{"showtime_id":null,"seat_ids":["701"]}`},
		{name: "数字类型场次", body: `{"showtime_id":101,"seat_ids":["701"]}`},
		{name: "场次溢出", body: `{"showtime_id":"18446744073709551616","seat_ids":["701"]}`},
		{name: "座位为空数组", body: `{"showtime_id":"101","seat_ids":[]}`},
		{name: "座位列表为 NULL", body: `{"showtime_id":"101","seat_ids":null}`},
		{name: "座位元素为 NULL", body: `{"showtime_id":"101","seat_ids":[null]}`},
		{name: "座位为零", body: `{"showtime_id":"101","seat_ids":["0"]}`},
		{name: "数字类型座位", body: `{"showtime_id":"101","seat_ids":[701]}`},
		{name: "超出八座", body: `{"showtime_id":"101","seat_ids":["1","2","3","4","5","6","7","8","9"]}`},
		{name: "数值归一后座位重复", body: `{"showtime_id":"101","seat_ids":["701","0701"]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/orders", strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Dev-Buyer-ID", "501")
			req.Header.Set("Idempotency-Key", "Reserve_1")
			if tt.header != "" {
				req.Header.Del(tt.header)
				for _, value := range tt.values {
					req.Header.Add(tt.header, value)
				}
			}
			if tt.chunked {
				req.ContentLength = -1
			}
			wantStatus, wantCode := http.StatusBadRequest, "INVALID_ARGUMENT"
			if tt.wantStatus != 0 {
				wantStatus, wantCode = tt.wantStatus, "RESERVATION_RETRY"
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != wantStatus || !strings.Contains(w.Body.String(), `"code":"`+wantCode+`"`) {
				t.Fatalf("预期 HTTP %d %s，实际 %d %s", wantStatus, wantCode, w.Code, w.Body)
			}
		})
	}
}
