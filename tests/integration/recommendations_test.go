//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/recommendation"
)

type recommendedSeats struct {
	Items    []recommendation.Choice `json:"items"`
	Snapshot time.Time               `json:"snapshot_at"`
	Currency string                  `json:"currency"`
}

func recommendations(t *testing.T, response composeResponse) recommendedSeats {
	t.Helper()
	checkCompose(t, response, 200)
	var result recommendedSeats
	requireOK(t, json.Unmarshal(response.body, &result))
	if result.Snapshot.IsZero() || result.Currency != "CNY" || len(result.Items) != 3 {
		t.Fatalf("推荐快照异常 %+v", result)
	}
	return result
}

func recommendedIntent(show uint64, choice recommendation.Choice) (string, http.Header) {
	ids := make([]string, len(choice.Seats))
	for i, seat := range choice.Seats {
		ids[i] = strconv.FormatUint(seat.ID, 10)
	}
	return fmt.Sprintf(`{"showtime_id":"%d","seat_ids":["%s"]}`, show, strings.Join(ids, `","`)), http.Header{"X-SeatFlow-Quote": {fmt.Sprintf("CNY:%d", choice.Total)}}
}

func TestComposeRecommendations(t *testing.T) {
	if os.Getenv("SEATFLOW_RECOMMEND_TEST") != "true" {
		t.Skip("设置 SEATFLOW_RECOMMEND_TEST=true 运行智能选座验收")
	}
	f := &monitoringFixture{composeFixture: startComposeFixture(t)}
	f.setEnv("SEATFLOW_RATE_RECOMMEND_SHOW", "1:2")
	f.start(t)
	f.checkGrafana(t)
	ctx := t.Context()
	cutoff := reservationDBTime(t, f.db)
	const path = "/api/v1/showtimes/2012/recommendations?count=3&section=B&budget_minor=54000"
	first := recommendations(t, f.direct(ctx, "a", "GET", path, "", "", "", true))
	second := recommendations(t, f.direct(ctx, "b", "GET", path, "", "", "", true))
	assertEqual(t, "跨实例公开快照", first.Snapshot, second.Snapshot)
	assertEqual(t, "连续组合稳定", first.Items, second.Items)
	checkCompose(t, f.direct(ctx, "b", "GET", path, "", "", "", true), 429)
	f.wait(t, `sum(seatflow_recommendations_total{result="RATE_LIMITED"}) == 1`, 1)
	assertEqual(t, "推荐不创建订单", 0, f.outboxPending(t))
	body, headers := recommendedIntent(2012, first.Items[0])
	type attempt struct {
		buyer    string
		response composeResponse
	}
	attempts := make(chan attempt, 2)
	for _, buyer := range []string{"501", "502"} {
		go func() {
			attempts <- attempt{buyer, f.request(ctx, "POST", "/api/v1/orders", buyer, "choice-"+buyer, body, headers)}
		}()
	}
	winner, loser := <-attempts, <-attempts
	if winner.response.status != 201 {
		winner, loser = loser, winner
	}
	order := composeReservation(t, winner.response, 201)
	assertEqual(t, "订单与推荐总价", first.Items[0].Total, order.TotalMinor)
	checkCompose(t, loser.response, 409)
	if !strings.Contains(string(loser.response.body), "SEAT_UNAVAILABLE") {
		t.Fatal(string(loser.response.body))
	}
	f.assertKeyAbsent(t, "choice-"+loser.buyer)
	replay := composeReservation(t, f.request(ctx, "POST", "/api/v1/orders", winner.buyer, "choice-"+winner.buyer, body, headers), 200)
	assertEqual(t, "重放订单", order.ID, replay.ID)
	other, otherHeaders := recommendedIntent(2012, first.Items[1])
	checkCompose(t, f.request(ctx, "POST", "/api/v1/orders", winner.buyer, "choice-"+winner.buyer, other, otherHeaders), 409)
	checkCompose(t, f.request(ctx, "POST", "/api/v1/orders", winner.buyer, "choice-"+winner.buyer, body, http.Header{"X-SeatFlow-Quote": {"CNY:1"}}), 409)
	// 直接回查原交易的每个座位、明细金额与占用归属，避免只校验总数。
	for _, s := range first.Items[0].Seats {
		var n int
		requireOK(t, f.db.Raw(`SELECT COUNT(*) FROM order_items i JOIN seat_allocations a USING(order_id,seat_id,showtime_id)
   WHERE i.order_id=? AND i.showtime_id=2012 AND i.seat_id=? AND i.unit_price_minor=?`, order.ID, s.ID, s.PriceMinor).Row().Scan(&n))
		assertEqual(t, "推荐预订明细及归属", 1, n)
	}
	f.wait(t, `sum(seatflow_recommended_orders_total{result="SEAT_UNAVAILABLE"}) == 1`, 1)
	f.wait(t, `sum(seatflow_recommended_orders_total{result="success"}) == 1`, 1)
	newer := recommendations(t, f.request(ctx, "GET", path, "", "", "", nil))
	for _, item := range newer.Items {
		for _, s := range item.Seats {
			for _, old := range first.Items[0].Seats {
				if old.ID == s.ID {
					t.Fatal("新快照包含已占用座位")
				}
			}
		}
	}
	checkCompose(t, f.request(ctx, "POST", orderPath(order.ID)+"/cancel", winner.buyer, "", "", nil), 200)
	const pricePath = "/api/v1/showtimes/2022/recommendations?count=2&preference=price"
	proposal := recommendations(t, f.request(ctx, "GET", pricePath, "", "", "", nil)).Items[0]
	body, headers = recommendedIntent(2022, proposal)
	requireOK(t, f.db.Exec("UPDATE show_seats SET price_minor=price_minor+1 WHERE showtime_id=2022 AND seat_id=?", proposal.Seats[0].ID).Error)
	changed := f.request(ctx, "POST", "/api/v1/orders", "501", "price-changed", body, headers)
	checkCompose(t, changed, 409)
	if !strings.Contains(string(changed.body), "PRICE_CHANGED") {
		t.Fatal(string(changed.body))
	}
	f.assertKeyAbsent(t, "price-changed")
	requireOK(t, f.db.Exec("UPDATE showtimes SET status='CLOSED' WHERE id=2022").Error)
	closed := f.request(ctx, "POST", "/api/v1/orders", "501", "sale-closed", body, headers)
	checkCompose(t, closed, 409)
	if !strings.Contains(string(closed.body), "SALE_NOT_OPEN") {
		t.Fatal(string(closed.body))
	}
	f.assertKeyAbsent(t, "sale-closed")
	f.run(t, "stop", "redis")
	recommendations(t, f.request(ctx, "GET", "/api/v1/showtimes/2011/recommendations?count=2", "", "", "", nil))
	f.wait(t, `sum(seatflow_limiter_total{group="recommend",event="fallback"}) > 0`, 1)
	f.wait(t, `sum(seatflow_cache_total{event="bypass"}) > 0`, 1)
	f.run(t, "up", "-d", "--wait", "redis")
	f.setEnv("SEATFLOW_RATE_RECOMMEND_SHOW", "80:12")
	f.setEnv("SEATFLOW_RATE_PAY", "1600:200")
	f.run(t, "up", "--no-build", "-d", "--wait", "seatflow-a", "seatflow-b")
	f.wait(t, `seatflow_ready == 1`, 2)
	cmd := exec.CommandContext(ctx, "npm", "run", "test:e2e", "--", "deployment.spec.ts")
	cmd.Dir = "../../../SeatFlow-Web"
	cmd.Env = append(os.Environ(), "SEATFLOW_WEB_ORIGIN="+f.base, "SEATFLOW_COMPOSE_BROWSER=true")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("浏览器验收 %s: %v", out, err)
	}
	t.Log(string(out))
	f.wait(t, `sum(seatflow_recommendations_total{result="empty"}) >= 1`, 1)
	f.wait(t, `sum(seatflow_recommendation_choices_count) >= 2`, 1)
	f.wait(t, `sum(seatflow_recommendation_compute_seconds_count) >= 2`, 1)
	f.recommendationLoad(t)
	f.audit(t, cutoff)
}

func (f *monitoringFixture) recommendationLoad(t *testing.T) {
	ctx := t.Context()
	const path = "/api/v1/showtimes/2041/recommendations?count=4"
	const clients = 10
	var workers sync.WaitGroup
	defer workers.Wait()
	var results [clients][]time.Duration
	var limited, busy [clients]int
	start := time.Now()
	for i := range clients {
		workers.Go(func() {
			for range 100 {
				before := time.Now()
				reply := f.request(ctx, "GET", path, "", "", "", nil)
				switch reply.status {
				case 200:
					results[i] = append(results[i], time.Since(before))
				case 429:
					limited[i]++
				case 503:
					if !strings.Contains(string(reply.body), "RECOMMENDATION_BUSY") {
						t.Errorf("异常拒绝 %s", reply.body)
					}
					busy[i]++
				default:
					t.Errorf("推荐请求异常 %d %v", reply.status, reply.err)
					return
				}
				time.Sleep(15 * time.Millisecond)
			}
		})
	}
	for i := range 30 {
		order := composeReservation(t, f.request(ctx, "POST", "/api/v1/orders", "503", fmt.Sprintf("mixed-%d", i), composeSeats(2041, 1021), nil), 201)
		checkCompose(t, f.request(ctx, "POST", orderPath(order.ID)+"/cancel", "503", "", "", nil), 200)
		time.Sleep(35 * time.Millisecond)
	}
	workers.Wait()
	elapsed := time.Since(start)
	var samples []time.Duration
	var quota, pressure int
	for i := range clients {
		samples = append(samples, results[i]...)
		quota += limited[i]
		pressure += busy[i]
	}
	if len(samples) == 0 || quota == 0 || len(samples)+quota+pressure != 1000 {
		t.Fatal("混合负载缺少成功、限流请求或样本数异常")
	}
	if pressure > 0 {
		f.wait(t, `sum(seatflow_recommendations_total{result="RECOMMENDATION_BUSY"}) > 0`, 1)
	}
	slices.Sort(samples)
	t.Logf("混合负载 %s，推荐 HTTP 200 %d，429 %d，计算繁忙 %d，P50 %s P95 %s P99 %s，建单取消 30 对", elapsed, len(samples), quota, pressure, samples[len(samples)/2], samples[len(samples)*95/100], samples[len(samples)*99/100])
}
