package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/service"
)

type latency struct{ Mean, P50, P95, P99 float64 }

type phase struct {
	StartedAt, EndedAt                                         time.Time
	Name                                                       string
	Round, VUs                                                 int
	Seconds, QPS, SuccessQPS, CreateTPS                        float64
	HTTP                                                       map[int]int
	Errors                                                     map[string]int
	Operations                                                 map[string]int
	OperationHTTP                                              map[string]map[int]int
	LatencyMS, SuccessMS                                       latency
	SuccessByOpMS                                              map[string]latency
	OperationsMS                                               map[string]latency
	BusinessConflicts, SystemErrors                            int
	ConflictRate, SystemErrorRate                              float64
	MySQLConnections, MySQLThreadsRunning, MySQLLockWaiters    uint64
	MySQLConnectAttempts, MySQLConnectionCapDrops              uint64
	PoolIdleClosed                                             int64
	MySQLLockWaits, MySQLLockMS, MySQLDeadlocks                uint64
	PoolOpen, PoolInUse, PoolIdle, PoolMaxOpen                 int
	PoolWaits, AppDeadlockLogs, AppLockTimeoutLogs, AppRetries int64
	PoolWaitMS                                                 float64
	PoolSamples, MySQLSamples, CPUSamples                      int
	MySQLCPUMean, MySQLCPUPeak                                 float64
	Audit                                                      auditResult
	QueryCache                                                 map[string]service.QueryStats `json:",omitempty"`
	Protection                                                 *protectionMetrics            `json:",omitempty"`
	RateRejected, DBRejected                                   int
}

type requestEntry struct {
	op       string
	status   int
	code     string
	duration time.Duration
}

type creation struct {
	key             string
	buyer, show, id uint64
	seats           []uint64
	status          int
	code            string
	terminal        string
}

type workload struct {
	mu       sync.Mutex
	requests []requestEntry
	creates  []creation
	issues   []string
}

func (w *workload) record(e requestEntry) {
	w.mu.Lock()
	w.requests = append(w.requests, e)
	w.mu.Unlock()
}

func (w *workload) created(entry creation) {
	w.mu.Lock()
	w.creates = append(w.creates, entry)
	w.mu.Unlock()
}

func (w *workload) issue(format string, args ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.issues) < 10 {
		w.issues = append(w.issues, fmt.Sprintf(format, args...))
	}
}

func latencyMS(values []time.Duration) latency {
	if len(values) == 0 {
		return latency{}
	}
	slices.Sort(values)
	var total float64
	for _, d := range values {
		total += float64(d) / float64(time.Millisecond)
	}
	at := func(q float64) float64 {
		return float64(values[int(math.Ceil(q*float64(len(values))))-1]) / float64(time.Millisecond)
	}
	return latency{total / float64(len(values)), at(.5), at(.95), at(.99)}
}

func (p *phase) summarize(w *workload) {
	p.HTTP = make(map[int]int)
	p.Errors = make(map[string]int)
	p.Operations = make(map[string]int)
	p.OperationHTTP = make(map[string]map[int]int)
	p.OperationsMS = make(map[string]latency)
	var all, okTimes []time.Duration
	okOps := make(map[string][]time.Duration)
	times := make(map[string][]time.Duration)
	var created, successful int
	for _, e := range w.requests {
		p.HTTP[e.status]++
		p.Operations[e.op]++
		if p.OperationHTTP[e.op] == nil {
			p.OperationHTTP[e.op] = make(map[int]int)
		}
		p.OperationHTTP[e.op][e.status]++
		all = append(all, e.duration)
		times[e.op] = append(times[e.op], e.duration)
		if e.status >= 200 && e.status < 300 {
			successful++
			okTimes = append(okTimes, e.duration)
			okOps[e.op] = append(okOps[e.op], e.duration)
		}
		if e.status == 201 && e.op == "create" {
			created++
		}
		if e.code != "" {
			p.Errors[e.code]++
		}
		switch {
		case e.status == 429 && e.code == "RATE_LIMITED":
			p.RateRejected++
		case e.status == 503 && e.code == "DATABASE_OVERLOADED":
			p.DBRejected++
		case e.status == 409 && (e.code == "SEAT_UNAVAILABLE" || e.code == "ORDER_EXPIRED" || e.code == "ORDER_STATE_CONFLICT"):
			p.BusinessConflicts++
		case e.status < 200 || e.status >= 300:
			p.SystemErrors++
		}
	}
	if len(all) > 0 {
		p.ConflictRate = float64(p.BusinessConflicts) / float64(len(all))
		p.SystemErrorRate = float64(p.SystemErrors) / float64(len(all))
		p.QPS = float64(len(all)) / p.Seconds
		p.SuccessQPS = float64(successful) / p.Seconds
		p.CreateTPS = float64(created) / p.Seconds
	}
	p.LatencyMS = latencyMS(all)
	p.SuccessMS = latencyMS(okTimes)
	p.SuccessByOpMS = make(map[string]latency)
	for op, v := range okOps {
		p.SuccessByOpMS[op] = latencyMS(v)
	}
	for k, v := range times {
		p.OperationsMS[k] = latencyMS(v)
	}
}

type cpuPoint struct {
	at    time.Time
	value float64
}

type containerCPU struct {
	cancel context.CancelFunc
	done   chan struct{}
	mu     sync.Mutex
	points []cpuPoint
}

func watchCPU(ctx context.Context, id string) *containerCPU {
	ctx, cancel := context.WithCancel(ctx)
	c := &containerCPU{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(c.done)
		cmd := exec.CommandContext(ctx, "docker", "stats", "--format", "{{.CPUPerc}}", id)
		stdout, err := cmd.StdoutPipe()
		if err != nil || cmd.Start() != nil {
			return
		}
		scanner := bufio.NewScanner(stdout)
		strip := strings.NewReplacer("\x1b[H", "", "\x1b[J", "", "\x1b[K", "")
		var previous time.Time
		for scanner.Scan() {
			value, err := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(strip.Replace(scanner.Text())), "%"), 64)
			at := time.Now()
			if err == nil && at.Sub(previous) >= 850*time.Millisecond {
				previous = at
				c.mu.Lock()
				c.points = append(c.points, cpuPoint{at, value})
				c.mu.Unlock()
			}
		}
		_ = cmd.Wait()
	}()
	return c
}

func (c *containerCPU) stop() { c.cancel(); <-c.done }

func (c *containerCPU) collect(p *phase, start, end time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, sample := range c.points {
		if !sample.at.Before(start) && !sample.at.After(end) {
			p.CPUSamples++
			p.MySQLCPUMean += sample.value
			p.MySQLCPUPeak = max(p.MySQLCPUPeak, sample.value)
		}
	}
	if p.CPUSamples > 0 {
		p.MySQLCPUMean /= float64(p.CPUSamples)
	}
}

type dbStatus struct{ connected, running, activeLocks, waits, lockTime, deadlocks, connects, capDrops uint64 }

func (h *harness) mysqlStatus(ctx context.Context) (dbStatus, error) {
	rows, err := h.db.QueryContext(ctx, "SHOW GLOBAL STATUS WHERE Variable_name IN ('Threads_connected','Threads_running','Innodb_row_lock_current_waits','Innodb_row_lock_waits','Innodb_row_lock_time','Connections','Connection_errors_max_connections')")
	if err != nil {
		return dbStatus{}, err
	}
	defer rows.Close()
	status := map[string]uint64{}
	for rows.Next() {
		var name string
		var value uint64
		if err := rows.Scan(&name, &value); err != nil {
			return dbStatus{}, err
		}
		status[name] = value
	}
	if err := rows.Err(); err != nil {
		return dbStatus{}, err
	}
	if len(status) != 7 {
		return dbStatus{}, fmt.Errorf("只读取到 %d 项 MySQL 指标", len(status))
	}
	var deadlocks uint64
	err = h.db.QueryRowContext(ctx, "SELECT SUM_ERROR_RAISED FROM performance_schema.events_errors_summary_global_by_error WHERE ERROR_NUMBER=1213").Scan(&deadlocks)
	return dbStatus{status["Threads_connected"], status["Threads_running"], status["Innodb_row_lock_current_waits"], status["Innodb_row_lock_waits"], status["Innodb_row_lock_time"], deadlocks, status["Connections"], status["Connection_errors_max_connections"]}, err
}

func (h *harness) poolStatus(ctx context.Context) (sql.DBStats, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", h.base+"/internal/load/pool", nil)
	if err != nil {
		return sql.DBStats{}, err
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return sql.DBStats{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return sql.DBStats{}, fmt.Errorf("采集 Go 连接池: HTTP %d", resp.StatusCode)
	}
	var pool sql.DBStats
	err = json.NewDecoder(resp.Body).Decode(&pool)
	return pool, err
}

func (p *phase) sample(mysql dbStatus, pool sql.DBStats, mysqlOK, poolOK bool) {
	if mysqlOK {
		p.MySQLSamples++
		p.MySQLConnections = max(p.MySQLConnections, mysql.connected)
		p.MySQLThreadsRunning = max(p.MySQLThreadsRunning, mysql.running)
		p.MySQLLockWaiters = max(p.MySQLLockWaiters, mysql.activeLocks)
	}
	if poolOK {
		p.PoolSamples++
		p.PoolMaxOpen = pool.MaxOpenConnections
		p.PoolOpen = max(p.PoolOpen, pool.OpenConnections)
		p.PoolInUse = max(p.PoolInUse, pool.InUse)
		p.PoolIdle = max(p.PoolIdle, pool.Idle)
	}
}

func (h *harness) measurement(ctx context.Context, name string, round, vus int, prefix string, work func(*workload) error) (phase, error) {
	p := phase{Name: name, Round: round, VUs: vus}
	before, err := h.mysqlStatus(ctx)
	if err != nil {
		return p, err
	}
	poolBefore, err := h.poolStatus(ctx)
	if err != nil {
		return p, err
	}
	info, err := os.Stat(h.logfile)
	if err != nil {
		return p, err
	}
	p.sample(before, poolBefore, true, true)
	w := new(workload)
	start := time.Now()
	sampling, cancel := context.WithCancel(ctx)
	samplesDone := make(chan struct{})
	go func() {
		defer close(samplesDone)
		interval := 500 * time.Millisecond
		if name == "hot" || name == "overlap" || name == "distinct" || name == "soldout" {
			interval = 50 * time.Millisecond
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-sampling.Done():
				return
			case <-ticker.C:
				pt, err1 := h.poolStatus(sampling)
				st, err2 := h.mysqlStatus(sampling)
				p.sample(st, pt, err2 == nil, err1 == nil)
			}
		}
	}()
	workErr := work(w)
	end := time.Now()
	cancel()
	<-samplesDone
	p.Seconds = end.Sub(start).Seconds()
	p.summarize(w)
	p.StartedAt, p.EndedAt = start, end
	after, err := h.mysqlStatus(ctx)
	if err != nil {
		return p, err
	}
	poolAfter, err := h.poolStatus(ctx)
	if err != nil {
		return p, err
	}
	p.sample(after, poolAfter, true, true)
	p.MySQLDeadlocks = after.deadlocks - before.deadlocks
	p.MySQLLockWaits = after.waits - before.waits
	p.MySQLLockMS = after.lockTime - before.lockTime
	p.MySQLConnectAttempts = after.connects - before.connects
	p.MySQLConnectionCapDrops = after.capDrops - before.capDrops
	p.PoolIdleClosed = poolAfter.MaxIdleClosed - poolBefore.MaxIdleClosed
	p.PoolWaits = poolAfter.WaitCount - poolBefore.WaitCount
	p.PoolWaitMS = float64(poolAfter.WaitDuration-poolBefore.WaitDuration) / float64(time.Millisecond)
	if err := readRetries(&p, h.logfile, info.Size()); err != nil {
		return p, err
	}
	p.Audit, err = h.audit(ctx, prefix, w)
	if err != nil {
		return p, err
	}
	if workErr != nil {
		return p, workErr
	}
	if len(w.issues) > 0 {
		return p, fmt.Errorf("%s 业务验收失败: %s", name, strings.Join(w.issues, "；"))
	}
	return p, nil
}

func readRetries(p *phase, path string, offset int64) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err := file.Seek(offset, 0); err != nil {
		return err
	}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.Contains(line, "事务重试") {
			p.AppRetries++
		}
		if !strings.Contains(line, "事务已回滚") {
			continue
		}
		if strings.Contains(line, "mysql_error=1213") {
			p.AppDeadlockLogs++
		}
		if strings.Contains(line, "mysql_error=1205") {
			p.AppLockTimeoutLogs++
		}
	}
	// 已回滚错误次数不等于真实重试次数，重试计数由单独的日志记录给出。
	return scanner.Err()
}
