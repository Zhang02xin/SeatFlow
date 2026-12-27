//go:build integration

package integration

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/handler"
	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"github.com/Zhang02xin/SeatFlow/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

const testSeatKey = "sf:v1:seatmap:101"

func TestRedisSeatQuery(t *testing.T) {
	cfg, _ := startMySQL(t)
	admin := openMySQL(t, cfg)
	db, fixture := createSchema(t, admin, cfg, "seatflow_test_cache")
	requireOK(t, repository.InitializeSchema(t.Context(), db))
	checkQueryFixture(t, db)

	addr, compose := startQueryRedis(t)
	client := redis.NewClient(&redis.Options{
		Addr: addr, ReadTimeout: 30 * time.Millisecond, WriteTimeout: 30 * time.Millisecond, MaxRetries: -1,
		DialTimeout: 30 * time.Millisecond, DialerRetries: 1, ContextTimeoutEnabled: true,
	})
	t.Cleanup(func() { requireOK(t, client.Close()) })

	t.Run("实际HTTP配置与计数", func(t *testing.T) {
		t.Setenv("REDIS_ADDR", addr)
		t.Setenv("SEATFLOW_LOAD_METRICS", "true")
		t.Setenv("SEATFLOW_DEV_RESERVATION", "false")
		withServer(t, buildServer(t), fixture.FormatDSN(), "", func(base string) {
			for range 2 {
				getQuery(t, base, "/api/v1/events?limit=3", 200, "", nil, false)
			}
			var stats map[string]service.QueryStats
			getQuery(t, base, "/internal/load/query-cache", 200, "", &stats, false)
			assertEqual(t, "实际 HTTP 演出命中", uint64(1), stats["events"].Hits)
			assertEqual(t, "实际 HTTP 演出回源", uint64(1), stats["events"].OriginQueries)
		})
	})

	t.Run("正负缓存、分页与损坏数据", func(t *testing.T) {
		ctx := t.Context()
		queries := newTestQueries(t, db, client, 8)
		requireOK(t, client.Del(ctx, "sf:v1:catalog:events:first:20", "sf:v2:catalog:event:999:showtimes").Err())
		for range 2 {
			_, err := queries.Events(ctx, 0, 20)
			requireOK(t, err)
			_, err = queries.Events(ctx, 1, 20)
			requireOK(t, err)
		}
		stats := queries.QueryStats()["events"]
		assertEqual(t, "首屏命中", uint64(1), stats.Hits)
		assertEqual(t, "首屏及游标回源", uint64(3), stats.OriginQueries)

		for range 2 {
			_, err := queries.Showtimes(ctx, 999)
			assertEqual(t, "不存在演出", true, errors.Is(err, service.ErrEventNotFound))
		}
		stats = queries.QueryStats()["showtimes"]
		assertEqual(t, "负缓存命中", uint64(1), stats.NegativeHits)
		assertEqual(t, "负缓存回源", uint64(1), stats.OriginQueries)
		requireOK(t, db.Exec("INSERT INTO events (id,title,created_at,updated_at) VALUES (999,'空场次',UTC_TIMESTAMP(6),UTC_TIMESTAMP(6))").Error)
		_, err := queries.Showtimes(ctx, 999)
		assertEqual(t, "负缓存窗口内维持原快照", true, errors.Is(err, service.ErrEventNotFound))
		waitForCacheCondition(t, 3*time.Second, func() bool {
			list, err := queries.Showtimes(ctx, 999)
			return err == nil && list.Items != nil && len(list.Items) == 0
		})

		requireOK(t, client.Set(ctx, "sf:v1:catalog:events:first:20", "{bad", time.Minute).Err())
		_, err = queries.Events(ctx, 0, 20)
		requireOK(t, err)
		assertEqual(t, "损坏条目读取及复查", uint64(2), queries.QueryStats()["events"].RedisErrors)
		_, err = queries.Seats(ctx, 999)
		assertEqual(t, "不存在座位图", true, errors.Is(err, service.ErrShowtimeNotFound))
		count, err := client.Exists(ctx, "sf:v1:seatmap:999").Result()
		requireOK(t, err)
		assertEqual(t, "座位图未写负缓存", int64(0), count)
	})

	t.Run("可选快照按形态合并并保留原快照", func(t *testing.T) {
		ctx := t.Context()
		queries := newTestQueries(t, db, client, 2)
		started, unblock := blockSeatQuery(t, db, "AS selectable")
		type result struct {
			value service.SeatAvailability
			err   error
		}
		results := make(chan result, 2)
		read := func() {
			value, err := queries.Availability(ctx, 101, false, false)
			results <- result{value, err}
		}
		go read()
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("未捕获可选快照回源")
		}
		go read()
		waitForCacheCondition(t, time.Second, func() bool {
			return queries.QueryStats()["seatmap"].Coalesced == 1
		})
		unblock()
		first, second := <-results, <-results
		requireOK(t, first.err)
		requireOK(t, second.err)
		assertEqual(t, "合并请求共享快照", first.value.SnapshotAt, second.value.SnapshotAt)
		assertEqual(t, "轻量回源次数", uint64(1), queries.QueryStats()["seatmap"].OriginQueries)
		cached, err := queries.Availability(ctx, 101, false, false)
		requireOK(t, err)
		assertEqual(t, "缓存保持快照", first.value.SnapshotAt, cached.SnapshotAt)
		layout, err := queries.Availability(ctx, 101, true, false)
		requireOK(t, err)
		if len(layout.Seats) == 0 || layout.Seats[0].AvailabilityLayout == nil || cached.Seats[0].AvailabilityLayout != nil {
			t.Fatal("带布局与轻量形态未正确隔离")
		}
		fresh, err := queries.Availability(ctx, 101, true, true)
		requireOK(t, err)
		if !fresh.SnapshotAt.After(layout.SnapshotAt) {
			t.Fatalf("强制刷新未回源: cached=%s fresh=%s", layout.SnapshotAt, fresh.SnapshotAt)
		}
		assertEqual(t, "两形态及强制刷新回源次数", uint64(3), queries.QueryStats()["seatmap"].OriginQueries)
	})

	t.Run("快照回填交错、归属核对与回源旁路", func(t *testing.T) {
		ctx := t.Context()
		queries := newTestQueries(t, db, client, 8)
		orders := service.NewOrderReservation(repository.NewOrderReservation(db))
		requireOK(t, client.Del(ctx, testSeatKey).Err())
		started, unblock := blockSeatMapQuery(t, db)
		done := make(chan service.SeatMap, 1)
		queryErr := make(chan error, 1)
		go func() {
			mapBefore, err := queries.Seats(ctx, 101)
			queryErr <- err
			done <- mapBefore
		}()
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("未捕获真实座位图读取")
		}
		req := service.ReservationRequest{BuyerID: 501, ShowtimeID: 101, SeatIDs: []uint64{701}, RequestKey: "cache-first"}
		first, created, err := orders.Create(ctx, req)
		requireOK(t, err)
		assertEqual(t, "建单成功", true, created)
		unblock()
		requireOK(t, <-queryErr)
		mapBefore := <-done
		assertEqual(t, "更新前快照", "AVAILABLE", mapBefore.Seats[0].Status)

		cached, err := queries.Seats(ctx, 101)
		requireOK(t, err)
		assertEqual(t, "仍读原快照", mapBefore.SnapshotAt, cached.SnapshotAt)
		assertEqual(t, "仍读可选座位", "AVAILABLE", cached.Seats[0].Status)

		router := gin.New()
		handler.RegisterSeatQueries(router, queries)
		request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/showtimes/101/seats", nil)
		request.Header.Set("Cache-Control", "max-age=0, NO-CACHE")
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, request)
		assertEqual(t, "强制刷新 HTTP", http.StatusOK, resp.Code)
		var fresh service.SeatMap
		requireOK(t, json.NewDecoder(resp.Body).Decode(&fresh))
		assertEqual(t, "强制刷新读取原可选座位的占用", "HELD", fresh.Seats[0].Status)
		cached, err = queries.Seats(ctx, 101)
		requireOK(t, err)
		assertEqual(t, "强制刷新未回填", mapBefore.SnapshotAt, cached.SnapshotAt)

		req.BuyerID, req.RequestKey = 502, "cache-second"
		_, _, err = orders.Create(ctx, req)
		assertEqual(t, "旧座位图不会使同座二次建单成功", true, errors.Is(err, service.ErrSeatUnavailable))
		_, err = orders.Pay(ctx, 501, first.ID)
		requireOK(t, err)
		waitForCacheCondition(t, time.Second, func() bool {
			value, err := queries.Seats(ctx, 101)
			return err == nil && value.Seats[0].Status == "SOLD"
		})

		releaseReq := service.ReservationRequest{BuyerID: 503, ShowtimeID: 102, SeatIDs: []uint64{702}, RequestKey: "cache-release"}
		releasing, _, err := orders.Create(ctx, releaseReq)
		requireOK(t, err)
		_, err = orders.Cancel(ctx, releaseReq.BuyerID, releasing.ID)
		requireOK(t, err)
		releaseReq.BuyerID, releaseReq.RequestKey = 504, "cache-rebook"
		_, created, err = orders.Create(ctx, releaseReq)
		requireOK(t, err)
		assertEqual(t, "释放后重新建单", true, created)
	})

	t.Run("售卖开关裁剪缓存年龄", func(t *testing.T) {
		ctx := t.Context()
		queries := newTestQueries(t, db, client, 8)
		key := "sf:v1:seatmap:105"
		requireOK(t, db.Exec(`UPDATE showtimes SET
			sales_open_at = DATE_ADD(UTC_TIMESTAMP(6), INTERVAL 450000 MICROSECOND),
			sales_close_at = DATE_ADD(UTC_TIMESTAMP(6), INTERVAL 950000 MICROSECOND)
			WHERE id = 105`).Error)
		value, err := queries.Seats(ctx, 105)
		requireOK(t, err)
		assertEqual(t, "开售前", false, value.SaleOpen)
		ttl, err := client.PTTL(ctx, key).Result()
		requireOK(t, err)
		if ttl <= 0 || ttl > 450*time.Millisecond {
			t.Fatalf("开售前 TTL 未按边界截断: %s", ttl)
		}
		waitForCacheCondition(t, 850*time.Millisecond, func() bool {
			value, err := queries.Seats(ctx, 105)
			return err == nil && value.SaleOpen
		})
		ttl, err = client.PTTL(ctx, key).Result()
		requireOK(t, err)
		if ttl <= 0 || ttl > 500*time.Millisecond {
			t.Fatalf("停售前 TTL 未按边界截断: %s", ttl)
		}
		waitForCacheCondition(t, 850*time.Millisecond, func() bool {
			value, err := queries.Seats(ctx, 105)
			return err == nil && !value.SaleOpen
		})
	})

	t.Run("同一场次列表缓存跨开售和停售边界", func(t *testing.T) {
		ctx := t.Context()
		queries := newTestQueries(t, db, client, 8)
		const key = "sf:v2:catalog:event:1:showtimes"
		requireOK(t, db.Exec(`UPDATE showtimes SET
			sales_open_at = DATE_ADD(UTC_TIMESTAMP(6), INTERVAL 2 SECOND),
			sales_close_at = DATE_ADD(UTC_TIMESTAMP(6), INTERVAL 4 SECOND)
			WHERE id = 102`).Error)
		var openAt, closeAt time.Time
		requireOK(t, db.Raw("SELECT sales_open_at, sales_close_at FROM showtimes WHERE id = 102").Row().Scan(&openAt, &closeAt))

		read := func(wantState string, wantOrigins uint64) {
			t.Helper()
			list, err := queries.Showtimes(ctx, 1)
			requireOK(t, err)
			assertEqual(t, "公开场次条数", 4, len(list.Items))
			show := list.Items[2]
			assertEqual(t, "目标场次 ID", uint64(102), show.ID)
			assertEqual(t, "业务状态", "ON_SALE", show.Status)
			assertEqual(t, "售卖状态", wantState, show.SaleState)
			assertEqual(t, "是否可购", wantState == "ON_SALE", show.SaleOpen)
			assertEqual(t, "列表回源次数", wantOrigins, queries.QueryStats()["showtimes"].OriginQueries)
		}
		waitUntil := func(boundary time.Time) {
			t.Helper()
			waitForCacheCondition(t, 3*time.Second, func() bool {
				var reached bool
				requireOK(t, db.Raw("SELECT UTC_TIMESTAMP(6) >= ?", boundary).Row().Scan(&reached))
				return reached
			})
		}
		assertTTL := func(upper time.Duration) {
			t.Helper()
			ttl, err := client.PTTL(ctx, key).Result()
			requireOK(t, err)
			if ttl <= 0 || ttl > upper {
				t.Fatalf("列表 TTL = %s，期望在 (0, %s] 内", ttl, upper)
			}
		}

		read("UPCOMING", 1)
		assertTTL(2 * time.Second)
		read("UPCOMING", 1)
		waitUntil(openAt)
		read("ON_SALE", 2)
		assertTTL(2 * time.Second)
		read("ON_SALE", 2)
		waitUntil(closeAt)
		read("CLOSED", 3)
		assertTTL(30 * time.Second)
		read("CLOSED", 3)
		assertEqual(t, "同键命中次数", uint64(3), queries.QueryStats()["showtimes"].Hits)
	})

	t.Run("Redis故障、同键合并、异键快速拒绝和恢复", func(t *testing.T) {
		ctx := t.Context()
		queries := newTestQueries(t, db, client, 1)
		compose(t, "stop", "redis")
		started, unblock := blockSeatMapQuery(t, db)
		first, cancel := context.WithCancel(ctx)
		defer cancel()
		leader := make(chan error, 1)
		go func() {
			_, err := queries.Seats(first, 101)
			leader <- err
		}()
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("Redis 断开后未开始回源")
		}
		follower := make(chan error, 1)
		go func() {
			_, err := queries.Seats(ctx, 101)
			follower <- err
		}()
		waitForCacheCondition(t, time.Second, func() bool {
			return queries.QueryStats()["seatmap"].Coalesced == 1
		})
		cancel()
		assertEqual(t, "等待者取消", true, errors.Is(<-leader, context.Canceled))
		router := gin.New()
		handler.RegisterSeatQueries(router, queries)
		handler.RegisterRecommendations(router, queries, nil, 1)
		refused := httptest.NewRecorder()
		router.ServeHTTP(refused, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/showtimes/102/seats", nil))
		assertEqual(t, "异键回源超限 HTTP", http.StatusServiceUnavailable, refused.Code)
		checkQueryError(t, refused.Body.Bytes(), "DATABASE_OVERLOADED")
		// 推荐与普通座位图共用回源许可。另一个场次无法绕过读准入。
		read := func(show string) *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/showtimes/"+show+"/recommendations?count=1", nil))
			return w
		}
		rejected := read("102")
		assertEqual(t, "推荐回源超限", 503, rejected.Code)
		checkQueryError(t, rejected.Body.Bytes(), "DATABASE_OVERLOADED")
		joined := make(chan *httptest.ResponseRecorder, 1)
		go func() { joined <- read("101") }()
		waitForCacheCondition(t, time.Second, func() bool {
			return queries.QueryStats()["seatmap"].Coalesced == 2
		})
		busy := read("101")
		assertEqual(t, "计算许可耗尽", 503, busy.Code)
		checkQueryError(t, busy.Body.Bytes(), "RECOMMENDATION_BUSY")
		assertEqual(t, "计算繁忙重试时间", "1", busy.Header().Get("Retry-After"))
		unblock()
		requireOK(t, <-follower)
		assertEqual(t, "合并推荐完成", 200, (<-joined).Code)
		stats := queries.QueryStats()["seatmap"]
		assertEqual(t, "合并回源次数", uint64(1), stats.OriginQueries)
		assertEqual(t, "拒绝次数", uint64(2), stats.Rejected)
		if stats.RedisErrors == 0 || stats.Bypasses == 0 {
			t.Fatalf("Redis 错误或旁路未计数: %+v", stats)
		}
		compose(t, "up", "-d", "--wait", "redis")
		waitForCacheCondition(t, 2*time.Second, func() bool {
			_, err := queries.Seats(ctx, 101)
			return err == nil && queries.QueryStats()["seatmap"].Hits > 0
		})
	})
}

func newTestQueries(t *testing.T, db *gorm.DB, client *redis.Client, permits int) *service.SeatQuery {
	t.Helper()
	queries := service.NewProtectedSeatQuery(repository.NewSeatQuery(db), client, permits)
	t.Cleanup(queries.StopQueryCache)
	return queries
}

func blockSeatMapQuery(t *testing.T, db *gorm.DB) (<-chan struct{}, func()) {
	t.Helper()
	return blockSeatQuery(t, db, "a.order_id IS NOT NULL AS has_allocation")
}

func blockSeatQuery(t *testing.T, db *gorm.DB, sqlFragment string) (<-chan struct{}, func()) {
	t.Helper()
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	block := sync.OnceFunc(func() {
		close(started)
		select {
		case <-release:
		case <-t.Context().Done():
		}
	})
	const callback = "test:block-seat-map"
	requireOK(t, db.Callback().Row().After("gorm:row").Register(callback, func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), sqlFragment) {
			block()
		}
	}))
	t.Cleanup(func() {
		unblock()
		requireOK(t, db.Callback().Row().Remove(callback))
	})
	return started, unblock
}

func waitForCacheCondition(t *testing.T, budget time.Duration, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("等待缓存条件超时")
}

func startQueryRedis(t *testing.T) (string, func(*testing.T, ...string) string) {
	t.Helper()
	name := "seatflow-redis-test-" + strings.ToLower(rand.Text())
	// 随机选定并固定宿主端口，容器重启时应用仍可沿用原连接地址。
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	requireOK(t, err)
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	requireOK(t, listener.Close())
	compose := func(t *testing.T, args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "docker", append([]string{"compose", "-p", name, "-f", "../../deployments/compose.yaml", "--profile", "cache"}, args...)...)
		cmd.Env = append(os.Environ(), "MYSQL_ROOT_PASSWORD=unused", "MYSQL_PASSWORD=unused", "REDIS_PORT="+port)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("临时 Redis Compose %s: %v\n%s", args[0], err, output)
		}
		return strings.TrimSpace(string(output))
	}
	t.Cleanup(func() { compose(t, "down") })
	compose(t, "up", "-d", "--wait", "redis")
	return compose(t, "port", "redis", "6379"), compose
}
