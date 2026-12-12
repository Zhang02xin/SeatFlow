package observability

import (
	"crypto/subtle"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var latency = []float64{.00025, .0005, .001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10}
var delay = []float64{.1, .25, .5, 1, 2, 3, 5, 10, 20, 30, 60, 120, 300}

type App struct {
	Registry             *prometheus.Registry
	recommendations      *prometheus.CounterVec
	recommendationOrders *prometheus.CounterVec
	compute              prometheus.Histogram
	choices              prometheus.Histogram
	requests             *prometheus.CounterVec
	httpTime             *prometheus.HistogramVec
	inFlight             *prometheus.GaugeVec
	trades               *prometheus.CounterVec
	tradeTime            *prometheus.HistogramVec
	tx                   *prometheus.HistogramVec
	txEvents             *prometheus.CounterVec
	background           *prometheus.HistogramVec
	backgroundDelay      *prometheus.HistogramVec
}

func New() *App {
	a := &App{
		Registry:             prometheus.NewRegistry(),
		recommendations:      counter("recommendations_total", "推荐接口结果", "result"),
		recommendationOrders: counter("recommended_orders_total", "带推荐报价的建单请求结果", "result"),
		compute:              prometheus.NewHistogram(prometheus.HistogramOpts{Name: "seatflow_recommendation_compute_seconds", Help: "推荐算法耗时", Buckets: []float64{.00001, .000025, .00005, .0001, .00025, .0005, .001, .0025, .005, .01, .025, .05, .075, .1}}),
		choices:              prometheus.NewHistogram(prometheus.HistogramOpts{Name: "seatflow_recommendation_choices", Help: "返回的推荐组合数", Buckets: []float64{0, 1, 2, 3}}),
		requests:             counter("http_requests_total", "已完成 HTTP 请求数", "method", "route", "code"),
		httpTime:             histogram("http_request_duration_seconds", "HTTP 请求耗时", latency, "method", "route"),
		inFlight:             prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "seatflow_http_in_flight", Help: "在途 HTTP 请求数"}, []string{"route"}),
		trades:               counter("trade_total", "交易 HTTP 结果", "action", "result"),
		tradeTime:            histogram("trade_success_duration_seconds", "实际建单及成功状态操作耗时", latency, "action"),
		tx:                   histogram("order_transaction_duration_seconds", "取得事务至连接归还的耗时", latency, "action"),
		txEvents:             counter("order_transaction_events_total", "订单事务冲突及重试", "action", "event"),
		background:           histogram("background_duration_seconds", "后台工作耗时", latency, "task"),
		backgroundDelay:      histogram("background_delay_seconds", "到期或终态至处理完成延迟", delay, "task"),
	}
	a.Registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		a.recommendations, a.recommendationOrders, a.compute, a.choices, a.requests, a.httpTime, a.inFlight, a.trades, a.tradeTime, a.tx, a.txEvents, a.background, a.backgroundDelay)
	for _, action := range []string{"create", "pay", "cancel"} {
		a.tradeTime.WithLabelValues(action)
	}
	return a
}

func counter(name, help string, labels ...string) *prometheus.CounterVec {
	return prometheus.NewCounterVec(prometheus.CounterOpts{Name: "seatflow_" + name, Help: help}, labels)
}

func histogram(name, help string, buckets []float64, labels ...string) *prometheus.HistogramVec {
	return prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "seatflow_" + name, Help: help, Buckets: buckets}, labels)
}

func (a *App) Middleware(c *gin.Context) {
	route := c.FullPath()
	if route == "" {
		route = "unmatched"
	}
	method := c.Request.Method
	switch method {
	case "GET", "HEAD", "POST", "OPTIONS":
	default:
		method = "OTHER"
	}
	gauge := a.inFlight.WithLabelValues(route)
	gauge.Inc()
	defer gauge.Dec()
	start := time.Now()
	c.Next()
	elapsed := time.Since(start).Seconds()
	status := c.Writer.Status()
	a.requests.WithLabelValues(method, route, strconv.Itoa(status)).Inc()
	a.httpTime.WithLabelValues(method, route).Observe(elapsed)
	if route == "/api/v1/showtimes/:id/recommendations" {
		result := c.GetString("seatflow_http_error")
		if duration, ok := c.Get("recommend_duration"); ok {
			a.compute.Observe(duration.(time.Duration).Seconds())
		}
		if status == 200 {
			count := c.GetInt("recommend_count")
			a.choices.Observe(float64(count))
			result = "success"
			if count == 0 {
				result = "empty"
			}
		} else if result == "" {
			result = "OTHER"
		}
		a.recommendations.WithLabelValues(result).Inc()
	}
	if method != http.MethodPost {
		return
	}
	var action string
	switch route {
	case "/api/v1/orders":
		action = "create"
	case "/api/v1/orders/:order_id/pay":
		action = "pay"
	case "/api/v1/orders/:order_id/cancel":
		action = "cancel"
	default:
		return
	}
	result, _ := c.Get("seatflow_http_error")
	label, _ := result.(string)
	switch {
	case action == "create" && status == http.StatusOK:
		label = "idempotent"
	case status >= 200 && status < 300:
		label = "success"
		a.tradeTime.WithLabelValues(action).Observe(elapsed)
	case label != "":
	case status >= 500:
		label = "INTERNAL_ERROR"
	case status >= 400:
		label = "HTTP_REJECTED"
	default:
		label = "OTHER"
	}
	a.trades.WithLabelValues(action, label).Inc()
	if action == "create" && c.Request.Header.Get("X-SeatFlow-Quote") != "" {
		a.recommendationOrders.WithLabelValues(label).Inc()
	}
}

func (a *App) TxDuration(action string, seconds float64) {
	if a != nil {
		a.tx.WithLabelValues(action).Observe(seconds)
	}
}

func (a *App) TxEvent(action, event string) {
	if a != nil {
		a.txEvents.WithLabelValues(action, event).Inc()
	}
}

func (a *App) Background(task string, elapsed time.Duration) {
	if a != nil {
		a.background.WithLabelValues(task).Observe(elapsed.Seconds())
	}
}

func (a *App) BackgroundDelay(task string, elapsed time.Duration) {
	if a != nil {
		a.backgroundDelay.WithLabelValues(task).Observe(max(0, elapsed.Seconds()))
	}
}

// Handler 单独监听，所有来源均须提交同一采集令牌。
func Handler(registry *prometheus.Registry, token string) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{MaxRequestsInFlight: 2, Timeout: 2 * time.Second}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Values("Authorization")
		if token == "" || len(auth) != 1 || !strings.HasPrefix(auth[0], "Bearer ") ||
			subtle.ConstantTimeCompare([]byte(token), []byte(strings.TrimPrefix(auth[0], "Bearer "))) != 1 {
			http.NotFound(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func ValidToken(token string) bool {
	const safe = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-"
	return len(token) >= 32 && len(token) <= 128 && strings.Trim(token, safe) == ""
}
