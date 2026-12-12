//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/messaging"
	"github.com/Zhang02xin/SeatFlow/internal/model"
)

type promSample struct {
	Metric map[string]string
	Value  []json.RawMessage
}

type monitoringFixture struct {
	*composeFixture
	prom, graf, password, token string
}

func TestComposeMonitoring(t *testing.T) {
	if os.Getenv("SEATFLOW_MONITOR_TEST") != "true" {
		t.Skip("需要监控镜像及 Docker，设置 SEATFLOW_MONITOR_TEST=true")
	}
	f := &monitoringFixture{composeFixture: startComposeFixture(t)}
	f.measure(t, "关闭")
	f.start(t)
	f.measure(t, "开启")
	ctx := t.Context()
	cutoff := reservationDBTime(t, f.db)
	f.checkGrafana(t)
	f.wait(t, `up{job="seatflow"} == 1`, 2)
	f.wait(t, `seatflow_ready{job="seatflow"} == 1`, 2)
	f.wait(t, `seatflow_dependency_up{dependency=~"mysql|database_work|redis|kafka|kafka_group|nginx"} == 1`, 6)
	f.wait(t, `seatflow_kafka_group_partition_lag`, 3)
	f.wait(t, `seatflow_mysql_connections > 0`, 1)
	f.wait(t, `seatflow_redis_memory_bytes > 0`, 1)
	checkCompose(t, f.request(ctx, "GET", "/metrics", "", "", "", http.Header{"Authorization": {"Bearer " + f.token}}), 404)
	checkCompose(t, f.request(ctx, "GET", "/internal/load/pool", "", "", "", nil), 404)
	// 独立监听器也拒绝通过其他私网来源提交的无凭据请求。
	f.run(t, "exec", "-T", "nginx", "sh", "-ec",
		`wget -S -O /dev/null http://seatflow-a:9091/metrics 2>&1 | grep "404 Not Found"`)
	t.Run("交易和准入指标", func(t *testing.T) {
		body := composeSeats(2012, 1016)
		order := composeReservation(t, f.direct(ctx, "a", "POST", "/api/v1/orders", "501", "monitor-paid", body, true), 201)
		composeReservation(t, f.direct(ctx, "b", "POST", "/api/v1/orders", "501", "monitor-paid", body, true), 200)
		checkCompose(t, f.request(ctx, "POST", orderPath(order.ID)+"/pay", "501", "", "", nil), 200)
		checkCompose(t, f.request(ctx, "POST", orderPath(order.ID)+"/pay", "501", "", "", nil), 429)
		assertEqual(t, "限流重放保留原终态", "PAID", f.orderStatus(t, order.ID))
		checkCompose(t, f.request(ctx, "POST", orderPath(order.ID)+"/cancel", "501", "", "", nil), 409)
		checkCompose(t, f.request(ctx, "GET", "/api/v1/notifications", "501", "", "", nil), 200)
		f.verifyAdmission(t)
		expiry := composeReservation(t, f.request(ctx, "POST", "/api/v1/orders", "501", "monitor-expired", composeSeats(2021, 1024), nil), 201)
		requireOK(t, f.db.Exec("UPDATE orders SET created_at=UTC_TIMESTAMP(6)-INTERVAL 5 MINUTE,expires_at=UTC_TIMESTAMP(6) WHERE id=?", expiry.ID).Error)
		f.wait(t, `seatflow_background_delay_seconds_count{task="expiry"} > 0`, 1)
		f.wait(t, `sum(seatflow_trade_total{action="create",result="idempotent"}) == 1`, 1)
		f.wait(t, `sum(seatflow_trade_total{action="pay",result="RATE_LIMITED"}) == 1`, 1)
		f.wait(t, `sum(seatflow_trade_total{action="cancel",result="ORDER_STATE_CONFLICT"}) == 1`, 1)
		f.wait(t, `sum(seatflow_cache_total{event="hit"}) > 0`, 1)
		f.wait(t, `sum(seatflow_cache_total{event="origin"}) > 0`, 1)
		f.wait(t, `sum(seatflow_gateway_requests_total{event="2xx"}) > 0`, 1)
		f.wait(t, `sum(seatflow_kafka_app_total{event="consumed"}) >= 3`, 1)
		f.wait(t, `sum(seatflow_trade_success_duration_seconds_count{action="pay"}) == 1`, 1)
		f.wait(t, `sum(seatflow_order_transaction_duration_seconds_count{action="pay"}) == 1`, 1)
	})
	t.Run("Redis 故障触发告警后恢复", func(t *testing.T) {
		f.run(t, "stop", "redis")
		checkCompose(t, f.request(ctx, "GET", "/api/v1/events", "", "", "", nil), 200)
		f.wait(t, `sum(seatflow_limiter_total{event="fallback"}) > 0`, 1)
		f.wait(t, `seatflow_dependency_up{dependency="redis"} == 0`, 1)
		f.wait(t, `ALERTS{alertname="SeatFlowRedisDegraded",alertstate="firing",dependency="redis"}`, 1)
		f.run(t, "up", "-d", "--wait", "redis")
		f.wait(t, `seatflow_dependency_up{dependency="redis"} == 1`, 1)
		f.wait(t, `ALERTS{alertname="SeatFlowRedisDegraded",alertstate="firing",dependency="redis"}`, 0)
	})
	t.Run("Kafka 停机 Outbox 增长后排空", func(t *testing.T) {
		f.run(t, "stop", "kafka")
		order := composeReservation(t, f.request(ctx, "POST", "/api/v1/orders", "501", "monitor-kafka", composeSeats(2041, 1016), nil), 201)
		checkCompose(t, f.request(ctx, "POST", orderPath(order.ID)+"/cancel", "501", "", "", nil), 200)
		f.wait(t, `seatflow_outbox_pending >= 1`, 1)
		f.wait(t, `seatflow_dependency_up{dependency="kafka"} == 0`, 1)
		f.wait(t, `seatflow_kafka_group_partition_lag`, 0)
		f.run(t, "stop", "seatflow-a", "seatflow-b")
		f.run(t, "up", "-d", "--wait", "kafka")
		var event model.TerminalEvent
		requireOK(t, f.db.Raw("SELECT event_id,order_id,buyer_id,showtime_id,status,version,occurred_at FROM order_outbox WHERE order_id=?", order.ID).Scan(&event).Error)
		settings := f.producerSettings()
		producer, err := messaging.NewProducer(settings)
		requireOK(t, err)
		defer producer.Close()
		requireOK(t, messaging.Publish(t.Context(), producer, settings.Events(), event))
		f.wait(t, `seatflow_kafka_group_partition_lag`, 3)
		f.wait(t, `seatflow_kafka_group_lag_total_records == 1`, 1)
		f.run(t, "up", "--no-build", "-d", "--wait", "seatflow-a", "seatflow-b")
		f.wait(t, `seatflow_outbox_pending == 0`, 1)
		f.wait(t, `seatflow_kafka_group_lag_total_records == 0`, 1)
	})
	t.Run("实例停止和 MySQL 异常", func(t *testing.T) {
		f.run(t, "stop", "seatflow-a")
		f.wait(t, `up{job="seatflow",instance="a"} == 0`, 1)
		consecutive := 0
		waitForMessage(t, 15*time.Second, func() bool {
			reply := f.request(ctx, "GET", "/api/v1/events", "", "", "", nil)
			if reply.status == 200 && reply.instance == "b" {
				consecutive++
			} else {
				consecutive = 0
			}
			return consecutive == 4
		})
		f.wait(t, `increase(seatflow_http_requests_total{instance="b",route="/api/v1/events",code="200"}[40s]) > 0`, 1)
		f.run(t, "stop", "mysql")
		checkCompose(t, f.direct(ctx, "b", "POST", "/api/v1/orders", "501", "monitor-mysql", composeSeats(2041, 1017), true), 503)
		f.wait(t, `seatflow_dependency_up{dependency="mysql"} == 0`, 1)
		f.wait(t, `seatflow_ready{instance="b"} == 0`, 1)
		f.wait(t, `sum(seatflow_trade_total{result=~"RESERVATION_RETRY|DATABASE_UNAVAILABLE",instance="b"}) > 0`, 1)
		f.run(t, "up", "--no-build", "-d", "--wait", "mysql", "seatflow-a")
		f.wait(t, `seatflow_ready{job="seatflow"} == 1`, 2)
		f.wait(t, `seatflow_dependency_up{dependency="mysql"} == 1`, 1)
		f.assertKeyAbsent(t, "monitor-mysql")
	})
	f.audit(t, cutoff)
}

func (f *monitoringFixture) start(t *testing.T) {
	t.Helper()
	f.args = append(f.args, "--profile", "monitor")
	prom, graf := composePort(t), composePort(t)
	f.prom, f.graf = "http://127.0.0.1:"+prom, "http://127.0.0.1:"+graf
	f.password, f.token = "grafana-monitor-test", "metric-token-for-isolated-test-0123456789"
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		out, err := f.command(ctx, "logs", "--tail", "12", "observer", "prometheus", "nginx").CombinedOutput()
		if err == nil {
			t.Log(string(out))
		}
	})
	for key, value := range map[string]string{
		"SEATFLOW_METRICS_ADDR": ":9091", "SEATFLOW_METRICS_TOKEN": f.token, "SEATFLOW_GATEWAY_METRICS": "true",
		"PROMETHEUS_PORT": prom, "GRAFANA_PORT": graf, "GRAFANA_ADMIN_PASSWORD": f.password,
		"SEATFLOW_RATE_CREATE_SHOW": "900:120", "SEATFLOW_RATE_PAY": "1:1",
	} {
		f.setEnv(key, value)
	}
	f.run(t, "up", "--no-build", "-d", "--wait", "observer", "prometheus", "grafana")
	f.run(t, "up", "--no-build", "-d", "--wait", "seatflow-a", "seatflow-b", "nginx")
}

func (f *monitoringFixture) query(t *testing.T, base, expr string) ([]promSample, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), "GET", base+"/api/v1/query?query="+url.QueryEscape(expr), nil)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(base, f.graf) {
		req.SetBasicAuth("admin", f.password)
	}
	res, err := f.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		data, _ := io.ReadAll(res.Body)
		return nil, fmt.Errorf("查询 %s HTTP %d: %s", expr, res.StatusCode, data)
	}
	var payload struct {
		Status string
		Data   struct{ Result []promSample }
	}
	err = json.NewDecoder(res.Body).Decode(&payload)
	if err == nil && payload.Status != "success" {
		err = fmt.Errorf("查询 %s 返回 %s", expr, payload.Status)
	}
	return payload.Data.Result, err
}

func (f *monitoringFixture) wait(t *testing.T, expr string, want int) {
	t.Helper()
	deadline := time.Now().Add(65 * time.Second)
	var data []promSample
	var err error
	for time.Now().Before(deadline) {
		data, err = f.query(t, f.prom, expr)
		if err == nil && len(data) == want {
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatalf("PromQL %s 应返回 %d 个序列，实际 %d: %v (%+v)", expr, want, len(data), err, data)
}

func (f *monitoringFixture) checkGrafana(t *testing.T) {
	t.Helper()
	get := func(path string, result any) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), "GET", f.graf+path, nil)
		requireOK(t, err)
		req.SetBasicAuth("admin", f.password)
		res, err := f.client.Do(req)
		requireOK(t, err)
		defer res.Body.Close()
		assertEqual(t, path, 200, res.StatusCode)
		requireOK(t, json.NewDecoder(res.Body).Decode(result))
	}
	var ds struct{ UID, URL string }
	get("/api/datasources/uid/seatflow-prometheus", &ds)
	assertEqual(t, "预配置数据源", "http://prometheus:9090", ds.URL)
	var dash struct {
		Dashboard struct {
			Panels []struct {
				Type    string
				Targets []struct{ Expr string }
			}
		}
	}
	get("/api/dashboards/uid/seatflow-35", &dash)
	rows, expressions := 0, 0
	for _, panel := range dash.Dashboard.Panels {
		if panel.Type == "row" {
			rows++
		}
		for _, target := range panel.Targets {
			expr := strings.NewReplacer("$instance", ".*", "$__rate_interval", "20s").Replace(target.Expr)
			_, err := f.query(t, f.graf+"/api/datasources/proxy/uid/seatflow-prometheus", expr)
			requireOK(t, err)
			expressions++
		}
	}
	assertEqual(t, "预配置看板分区", 6, rows)
	t.Logf("Grafana 数据源已预配置，6 个区块，%d 条 PromQL 通过实际代理", expressions)
}

func (f *monitoringFixture) verifyAdmission(t *testing.T) {
	t.Helper()
	holder := openReservationTransaction(t, f.db)
	var seat uint64
	requireOK(t, holder.Raw("SELECT seat_id FROM show_seats WHERE showtime_id=2021 AND seat_id=1016 FOR UPDATE").Row().Scan(&seat))
	results := make(chan composeResponse, 5)
	for i := range 5 {
		go func() {
			results <- f.direct(t.Context(), "a", "POST", "/api/v1/orders", "501", "monitor-held-"+strconv.Itoa(i), composeSeats(2021, 1016), true)
		}()
	}
	waitReservationCondition(t, "五个建单准入均等待库存行", func(ctx context.Context) bool {
		var active int
		err := f.db.WithContext(ctx).Raw(`SELECT COUNT(DISTINCT w.REQUESTING_THREAD_ID)
		 FROM performance_schema.data_lock_waits w JOIN performance_schema.data_locks l
		 ON l.ENGINE_LOCK_ID=w.REQUESTING_ENGINE_LOCK_ID
		 WHERE l.OBJECT_SCHEMA=DATABASE() AND l.OBJECT_NAME='show_seats'`).Row().Scan(&active)
		return err == nil && active == 5
	})
	checkCompose(t, f.direct(t.Context(), "a", "POST", "/api/v1/orders", "501", "monitor-db-reject", composeSeats(2041, 1017), true), 503)
	requireOK(t, holder.Rollback().Error)
	for range 5 {
		result := <-results
		switch result.status {
		case 201:
			order := composeReservation(t, result, 201)
			checkCompose(t, f.request(t.Context(), "POST", orderPath(order.ID)+"/cancel", "501", "", "", nil), 200)
		case 409:
		default:
			t.Fatalf("建单竞争响应: %+v", result)
		}
	}
	f.assertKeyAbsent(t, "monitor-db-reject")
	f.wait(t, `seatflow_db_admission_total{instance="a",group="create",event="rejected"} == 1`, 1)
	f.wait(t, `seatflow_trade_total{result="DATABASE_OVERLOADED"} == 1`, 1)
}

func (f *monitoringFixture) measure(t *testing.T, label string) {
	t.Helper()
	// 同一夹具及双应用连接预算，先热身，再由四个读取客户端稳定发压十秒。
	for range 12 {
		checkCompose(t, f.request(t.Context(), "GET", "/api/v1/events", "", "", "", nil), 200)
	}
	start := time.Now()
	end := start.Add(10 * time.Second)
	var clients sync.WaitGroup
	var samples [4][]time.Duration
	var failures [4]int
	for i := range samples {
		clients.Go(func() {
			for time.Now().Before(end) {
				requestStart := time.Now()
				res := f.request(t.Context(), "GET", "/api/v1/events", "", "", "", nil)
				if res.status == 200 {
					samples[i] = append(samples[i], time.Since(requestStart))
				} else {
					failures[i]++
				}
				time.Sleep(3 * time.Millisecond)
			}
		})
	}
	clients.Wait()
	var elapsed []time.Duration
	for _, part := range samples {
		elapsed = append(elapsed, part...)
	}
	if len(elapsed) == 0 {
		t.Fatal("没有完成 HTTP 样本")
	}
	slices.Sort(elapsed)
	t.Logf("监控%s：成功 %d，错误 %v，QPS %.1f，P50 %s，P95 %s，P99 %s", label, len(elapsed), failures,
		float64(len(elapsed))/time.Since(start).Seconds(), elapsed[len(elapsed)*50/100], elapsed[len(elapsed)*95/100], elapsed[len(elapsed)*99/100])
}
