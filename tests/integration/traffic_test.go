//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/admission"
	"github.com/Zhang02xin/SeatFlow/internal/handler"
	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"github.com/Zhang02xin/SeatFlow/internal/service"
	"github.com/Zhang02xin/SeatFlow/internal/traffic"
	"github.com/Zhang02xin/SeatFlow/internal/worker"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

const trafficOtherShow = `{"showtime_id":"102","seat_ids":["701"]}`

func TestTrafficProtection(t *testing.T) {
	cfg, _ := startMySQL(t)
	admin := openMySQL(t, cfg)
	t.Run("本地令牌桶突发及RetryAfter", func(t *testing.T) {
		db, _ := createSchema(t, admin, cfg, "traffic_local")
		requireOK(t, repository.InitializeSchema(t.Context(), db))
		createReservationFixture(t, db)
		policy := traffic.DefaultConfig()
		policy.Routes[traffic.Catalog] = traffic.Rule{Rate: 1, Burst: 1}
		server, _ := protectedTrafficServer(t, db, admission.Partition(4, 1), traffic.New(policy, nil))
		getQuery(t, server.URL, "/api/v1/events", 200, "", nil, false)
		getPressure(t, server.URL, "/api/v1/events", "", 429, "RATE_LIMITED")
		expectReservation(t, submitReservation(t.Context(), server.URL, "501", "local-order", reservationOne), 201, "")
	})
	t.Run("双实例共享Lua额度和场次隔离", func(t *testing.T) {
		db, fixture := createSchema(t, admin, cfg, "traffic_redis")
		requireOK(t, repository.InitializeSchema(t.Context(), db))
		createReservationFixture(t, db)
		addr, compose := startQueryRedis(t)
		t.Setenv("REDIS_ADDR", addr)
		t.Setenv("SEATFLOW_RATE_MODE", "redis")
		t.Setenv("SEATFLOW_RATE_NAMESPACE", "traffic-test")
		t.Setenv("SEATFLOW_RATE_CREATE", "1:4")
		t.Setenv("SEATFLOW_RATE_CREATE_SHOW", "1:2")
		t.Setenv("SEATFLOW_DEV_RESERVATION", "true")
		t.Setenv("SEATFLOW_LOAD_METRICS", "true")
		client := redis.NewClient(&redis.Options{Addr: addr})
		t.Cleanup(func() { requireOK(t, client.Close()) })
		binary := buildServer(t)
		withServer(t, binary, fixture.FormatDSN(), "", func(a string) {
			withServer(t, binary, fixture.FormatDSN(), "", func(b string) {
				bases := []string{a, b}
				for _, base := range bases {
					getQuery(t, base, "/api/v1/events?limit=3", 200, "", nil, false)
				}
				for i, body := range []string{reservationOne, trafficOtherShow} {
					var requests sync.WaitGroup
					results := make(chan reservationHTTPResult, 24)
					start := make(chan struct{})
					for n := range cap(results) {
						requests.Go(func() {
							<-start
							results <- submitReservation(t.Context(), bases[n%2], "501", fmt.Sprintf("shared-%d-%d", i, n), body)
						})
					}
					close(start)
					requests.Wait()
					close(results)
					var ok, conflicts, rejected int
					for resp := range results {
						switch resp.status {
						case 201:
							expectReservation(t, resp, 201, "")
							ok++
						case 409:
							expectReservation(t, resp, 409, "SEAT_UNAVAILABLE")
							conflicts++
						default:
							expectReservation(t, resp, 429, "RATE_LIMITED")
							rejected++
						}
					}
					assertEqual(t, "每场真实创建一次", 1, ok)
					assertEqual(t, "每场另一次进入 MySQL 竞争", 1, conflicts)
					assertEqual(t, "每场独立配额", 22, rejected)
				}
				deniedShow := `{"showtime_id":"9001","seat_ids":["701"]}`
				expectReservation(t, submitReservation(t.Context(), a, "501", "reject-new-show", deniedShow), 429, "RATE_LIMITED")
				createdKey, err := client.Exists(t.Context(), "sf:v1:limit:traffic-test:show:create:9001").Result()
				requireOK(t, err)
				assertEqual(t, "被拒请求不创建新场次桶", int64(0), createdKey)
				assertReservationTables(t, db, 2, 2, 2)

				ctx := t.Context()
				ttl, err := client.PTTL(ctx, "sf:v1:limit:traffic-test:show:create:101").Result()
				requireOK(t, err)
				if ttl <= 0 || ttl > 2*time.Second {
					t.Fatalf("Redis 场次桶 TTL 无效: %v", ttl)
				}
				var first, second struct{ Limiter traffic.Snapshot }
				getQuery(t, a, "/internal/load/traffic", 200, "", &first, false)
				getQuery(t, b, "/internal/load/traffic", 200, "", &second, false)
				assertEqual(t, "Lua 接受总量", uint64(4), first.Limiter.Routes["create"].Allowed+second.Limiter.Routes["create"].Allowed)
				assertEqual(t, "没有旁路共享额度", uint64(0), first.Limiter.Routes["create"].Fallback+second.Limiter.Routes["create"].Fallback)

				// Redis 暂停应触发超时降级，MySQL 查询仍可用。
				requireOK(t, client.Do(ctx, "CLIENT", "PAUSE", 250, "ALL").Err())
				getQuery(t, a, "/api/v1/showtimes/101", 200, "", nil, false)
				getQuery(t, a, "/internal/load/traffic", 200, "", &first, false)
				if first.Limiter.Routes["catalog"].RedisErrors == 0 || first.Limiter.Routes["catalog"].Fallback == 0 {
					t.Fatalf("Redis 慢请求未触发降级: %+v", first)
				}

				compose(t, "stop", "redis")
				pay := firstShowOrderID(t, db, 101)
				cancel := firstShowOrderID(t, db, 102)
				lifecycleAssert(t, lifecycleRequest(ctx, a, http.MethodPost, orderPath(pay)+"/pay", "501"), 200, "", nil)
				lifecycleAssert(t, lifecycleRequest(ctx, b, http.MethodPost, orderPath(cancel)+"/cancel", "501"), 200, "", nil)
				body := `{"showtime_id":"102","seat_ids":["702"]}`
				var created service.Reservation
				waitForCacheCondition(t, 2*time.Second, func() bool {
					resp := submitReservation(ctx, a, "502", "fallback-key", body)
					if resp.status == 201 {
						created = expectReservation(t, resp, 201, "")
						return true
					}
					expectReservation(t, resp, 429, "RATE_LIMITED")
					return false
				})
				expectReservation(t, submitReservation(ctx, a, "502", "fallback-key", body), 429, "RATE_LIMITED")
				assertLifecycleState(t, db, pay, "PAID", 1)
				assertLifecycleState(t, db, cancel, "CANCELLED", 0)
				compose(t, "up", "-d", "--wait", "redis")
				deadline := time.Now().Add(3 * time.Second)
				var restored bool
				for time.Now().Before(deadline) {
					resp := submitReservation(ctx, a, "502", "fallback-key", body)
					if resp.status == 200 {
						order := expectReservation(t, resp, 200, "")
						assertEqual(t, "跨故障重放原订单", created.ID, order.ID)
						restored = true
						break
					}
					expectReservation(t, resp, 429, "RATE_LIMITED")
					time.Sleep(80 * time.Millisecond)
				}
				if !restored {
					t.Fatal("Redis 恢复后未成功完成幂等重放")
				}
				exists, err := client.Exists(ctx, "sf:v1:limit:traffic-test:show:create:102").Result()
				requireOK(t, err)
				assertEqual(t, "恢复后重新使用共享场次桶", int64(1), exists)
				getQuery(t, a, "/internal/load/traffic", 200, "", &first, false)
				var redisAttempts uint64
				for _, count := range first.Limiter.Routes["create"].RedisLatency {
					redisAttempts += count
				}
				if redisAttempts == 0 {
					t.Fatal("缺少 Redis 执行时延")
				}
				var createdRows int64
				requireOK(t, db.Table("orders").Where("buyer_id = ?", 502).Count(&createdRows).Error)
				assertEqual(t, "限流和重放只产生一单", int64(1), createdRows)
			})
		})
	})

	t.Run("小池压满时支付取消继续且取消不残留", func(t *testing.T) {
		db, fixture := createSchema(t, admin, cfg, "traffic_admission")
		requireOK(t, repository.InitializeSchema(t.Context(), db))
		createReservationFixture(t, db)
		frontend := openMySQL(t, fixture)
		pool, err := frontend.DB()
		requireOK(t, err)
		pool.SetMaxOpenConns(4)
		budget := admission.Partition(4, 1)
		server, orders := protectedTrafficServer(t, frontend, budget, nil)
		pay := expectReservation(t, submitReservation(t.Context(), server.URL, "501", "pay-ready", reservationOne), 201, "")
		cancel := expectReservation(t, submitReservation(t.Context(), server.URL, "501", "cancel-ready", trafficOtherShow), 201, "")
		addAllocation(t, db, 900, 102, 703, "PENDING_PAYMENT", reservationDBTime(t, db))

		started, unblock := blockSeatMapQuery(t, frontend)
		readDone := make(chan reservationHTTPResult, 1)
		go func() {
			readDone <- lifecycleRequest(t.Context(), server.URL, http.MethodGet, "/api/v1/showtimes/101/seats", "")
		}()
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("查询未占用连接")
		}
		defer unblock()
		holder := openReservationTransaction(t, db)
		lockReservationSeat(t, holder, 702)
		ctx, cancelRequest := context.WithCancel(t.Context())
		defer cancelRequest()
		pending := make(chan reservationHTTPResult, 1)
		body := `{"showtime_id":"101","seat_ids":["702"]}`
		go func() { pending <- submitReservation(ctx, server.URL, "502", "cancel-inflight", body) }()
		waitForReservationLock(t, db, "show_seats", "PRIMARY", 1)

		workerPermit, err := budget.Worker.Acquire(t.Context())
		requireOK(t, err)
		releaseWorker := sync.OnceFunc(workerPermit)
		defer releaseWorker()
		workerConn, err := pool.Conn(t.Context())
		requireOK(t, err)
		defer workerConn.Close()
		var one int
		requireOK(t, workerConn.QueryRowContext(t.Context(), "SELECT 1").Scan(&one))
		assertEqual(t, "真实池仅余一个连接", 3, pool.Stats().InUse)

		getPressure(t, server.URL, "/api/v1/events", "", 503, "DATABASE_OVERLOADED")
		getPressure(t, server.URL, "/api/v1/orders", "501", 503, "DATABASE_OVERLOADED")
		expectReservation(t, submitReservation(t.Context(), server.URL, "502", "gate-rejected", body), 503, "DATABASE_OVERLOADED")
		lifecycleAssert(t, lifecycleRequest(t.Context(), server.URL, http.MethodPost, orderPath(pay.ID)+"/pay", "501"), 200, "", nil)
		lifecycleAssert(t, lifecycleRequest(t.Context(), server.URL, http.MethodPost, orderPath(cancel.ID)+"/cancel", "501"), 200, "", nil)
		requireOK(t, workerConn.Close())
		releaseWorker()
		expiration := worker.NewProtectedOrderExpiration(repository.NewOrderReservation(frontend), orders, budget.Worker)
		requireOK(t, expiration.ScanOnce(t.Context()))
		assertLifecycleState(t, db, 900, "EXPIRED", 0)
		cancelRequest()
		assertEqual(t, "客户端取消等待", true, errors.Is((<-pending).err, context.Canceled))
		requireOK(t, holder.Rollback().Error)
		waitForCacheCondition(t, 2*time.Second, func() bool { return budget.Create.Stats().InUse == 0 })
		unblock()
		lifecycleAssert(t, <-readDone, 200, "", nil)
		assertLifecycleState(t, db, pay.ID, "PAID", 1)
		assertLifecycleState(t, db, cancel.ID, "CANCELLED", 0)
		var rejectedRows int64
		requireOK(t, db.Table("orders").Where("buyer_id = ?", 502).Count(&rejectedRows).Error)
		assertEqual(t, "取消和拒绝没有残留订单", int64(0), rejectedRows)
		assertEqual(t, "小池无连接排队", int64(0), pool.Stats().WaitCount)
	})
}

func firstShowOrderID(t *testing.T, db *gorm.DB, show uint64) uint64 {
	t.Helper()
	var id uint64
	requireOK(t, db.Table("orders").Select("id").Where("showtime_id = ?", show).Row().Scan(&id))
	return id
}

func getPressure(t *testing.T, base, path, buyer string, status int, code string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+path, nil)
	requireOK(t, err)
	if buyer != "" {
		req.Header.Set("X-Dev-Buyer-ID", buyer)
	}
	resp, err := http.DefaultClient.Do(req)
	requireOK(t, err)
	defer resp.Body.Close()
	assertEqual(t, "过载 HTTP 状态", status, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	requireOK(t, err)
	checkQueryError(t, body, code)
	retry, err := strconv.Atoi(resp.Header.Get("Retry-After"))
	requireOK(t, err)
	if retry < 1 {
		t.Fatal("缺少有效 Retry-After")
	}
}

func protectedTrafficServer(t *testing.T, db *gorm.DB, budget admission.Budget, limiter *traffic.Limiter) (*httptest.Server, *service.OrderReservation) {
	t.Helper()
	orders := service.NewProtectedOrderReservation(repository.NewOrderReservation(db), budget)
	queries := service.NewBudgetedSeatQuery(repository.NewSeatQuery(db), nil, budget.Read)
	router := gin.New()
	handler.RegisterSeatQueries(router, queries, limiter)
	handler.RegisterOrderReservation(router, orders, limiter)
	handler.RegisterOrderLifecycle(router, orders, limiter)
	server := httptest.NewServer(router)
	t.Cleanup(func() {
		server.Close()
		queries.StopQueryCache()
		orders.WaitForTransactions()
	})
	return server, orders
}
