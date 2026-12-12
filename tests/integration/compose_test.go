//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/messaging"
	"github.com/Zhang02xin/SeatFlow/internal/service"
	mysqldriver "github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
)

type composeFixture struct {
	args              []string
	env               []string
	base, kafka, name string
	db                *gorm.DB
	client            *http.Client
}

func composePort(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	requireOK(t, err)
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	requireOK(t, listener.Close())
	return port
}

func startComposeFixture(t *testing.T) *composeFixture {
	t.Helper()
	name := "seatflow34-" + strings.ToLower(rand.Text())
	database := "seatflow_frontend_demo_" + strings.ToLower(rand.Text())
	password, root, secret := rand.Text(), rand.Text(), rand.Text()+rand.Text()
	web, kafka, mysql := composePort(t), composePort(t), composePort(t)
	f := &composeFixture{
		args: []string{"compose", "--env-file", "/dev/null", "-p", name, "-f", "deployments/compose.yaml",
			"--profile", "demo", "--profile", "migration", "--profile", "cache", "--profile", "events"},
		env: append(os.Environ(), "MYSQL_DATABASE="+database, "MYSQL_USER=seatflow",
			"MYSQL_PASSWORD="+password, "MYSQL_ROOT_PASSWORD="+root, "MYSQL_PORT="+mysql, "REDIS_PORT=0",
			"KAFKA_PORT="+kafka, "SEATFLOW_WEB_PORT="+web, "SEATFLOW_PROXY_SECRET="+secret,
			"SEATFLOW_DB_TOTAL=48", "SEATFLOW_DB_RESERVED=8", "SEATFLOW_DB_REPLICAS=2",
			"SEATFLOW_RATE_CREATE=2200:300", "SEATFLOW_RATE_CREATE_SHOW=1:2", "SEATFLOW_RATE_PAY=1600:200", "SEATFLOW_RATE_NAMESPACE="+name,
			"SEATFLOW_METRICS_ADDR=", "SEATFLOW_METRICS_TOKEN=", "SEATFLOW_GATEWAY_METRICS=false", "KAFKA_TOPIC_PREFIX=seatflow"),
		base: "http://127.0.0.1:" + web, kafka: "127.0.0.1:" + kafka, name: name,
		client: &http.Client{Timeout: 8 * time.Second},
	}
	t.Cleanup(func() { f.run(t, "down", "--volumes") })
	f.run(t, "up", "--no-build", "-d", "--wait", "mysql", "redis", "kafka")
	f.run(t, "run", "--no-deps", "--rm", "migrate", "-init-base")
	sql, err := os.ReadFile("../../scripts/frontend-demo.sql")
	requireOK(t, err)
	cmd := f.command(t.Context(), "exec", "-T", "mysql", "sh", "-c",
		`MYSQL_PWD="$MYSQL_PASSWORD" exec mysql --user="$MYSQL_USER" --database="$MYSQL_DATABASE"`)
	cmd.Stdin = bytes.NewReader(sql)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("导入 Compose 演示夹具: %v %s", err, out)
	}
	f.rootSQL(t, "GRANT PROCESS ON *.* TO 'seatflow'@'%'; GRANT SELECT ON performance_schema.* TO 'seatflow'@'%';")
	// 复用隔离压测库的应用账号，从本机查询已提交结果。管理操作在同一测试库内。
	cfg := mysqldriver.NewConfig()
	cfg.User, cfg.Passwd, cfg.Net, cfg.Addr, cfg.DBName = "seatflow", password, "tcp", f.run(t, "port", "mysql", "3306"), database
	cfg.Timeout, cfg.ReadTimeout, cfg.WriteTimeout = 2*time.Second, 6*time.Second, 6*time.Second
	f.db = openMySQL(t, cfg)
	pool, err := f.db.DB()
	requireOK(t, err)
	pool.SetMaxOpenConns(4)
	pool.SetMaxIdleConns(2)
	f.run(t, "up", "--no-build", "-d", "--wait", "seatflow-a", "seatflow-b", "nginx")
	return f
}

func (f *composeFixture) rootSQL(t *testing.T, statement string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := f.command(ctx, "exec", "-T", "mysql", "sh", "-c", `MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysql --user=root --database="$MYSQL_DATABASE"`)
	cmd.Stdin = strings.NewReader(statement)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("执行隔离库管理 SQL: %v %s", err, out)
	}
}

func (f *composeFixture) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "docker", append(append([]string(nil), f.args...), args...)...)
	cmd.Dir = "../.."
	cmd.Env = f.env
	return cmd
}

func (f *composeFixture) run(t *testing.T, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	out, err := f.command(ctx, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("隔离 Compose %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *composeFixture) setEnv(name, value string) {
	f.env = append(f.env, name+"="+value)
}

type composeResponse struct {
	status          int
	instance, after string
	body            []byte
	err             error
}

func (f *composeFixture) request(ctx context.Context, method, path, buyer, key, body string, extra http.Header) composeResponse {
	req, err := http.NewRequestWithContext(ctx, method, f.base+path, strings.NewReader(body))
	if err != nil {
		return composeResponse{err: err}
	}
	for name, values := range extra {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	if host := extra.Get("Host"); host != "" {
		req.Host = host
	}
	addComposeHeaders(req.Header, buyer, key)
	resp, err := f.client.Do(req)
	if err != nil {
		return composeResponse{err: err}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return composeResponse{resp.StatusCode, resp.Header.Get("X-SeatFlow-Instance"), resp.Header.Get("Retry-After"), data, err}
}

func addComposeHeaders(headers http.Header, buyer, key string) {
	if buyer != "" {
		headers.Set("X-Dev-Buyer-ID", buyer)
	}
	if key != "" {
		headers.Set("Idempotency-Key", key)
		headers.Set("Content-Type", "application/json")
	}
}

var wgetStatus = regexp.MustCompile(`HTTP/1\.[01] ([0-9]{3})`)

// 从入口容器定位一个实际应用实例，仅在隔离验收中使用。
func (f *composeFixture) direct(ctx context.Context, instance, method, path, buyer, key, body string, auth bool) composeResponse {
	script := `if [ "$1" = auth ]; then shift; exec wget --header "X-SeatFlow-Proxy-Key:$SEATFLOW_PROXY_SECRET" "$@"; fi; shift; exec wget "$@"`
	mode := "noauth"
	if auth {
		mode = "auth"
	}
	args := []string{"exec", "-T", "nginx", "sh", "-c", script, "_", mode, "-S", "-T", "8", "-O", "-"}
	headers := make(http.Header)
	addComposeHeaders(headers, buyer, key)
	for name, values := range headers {
		for _, value := range values {
			args = append(args, "--header", name+": "+value)
		}
	}
	if method == http.MethodPost {
		args = append(args, "--post-data", body)
	}
	args = append(args, "http://seatflow-"+instance+":8080"+path)
	var stderr bytes.Buffer
	cmd := f.command(ctx, args...)
	cmd.Stderr = &stderr
	data, err := cmd.Output()
	status := wgetStatus.FindStringSubmatch(stderr.String())
	if len(status) == 0 {
		return composeResponse{err: fmt.Errorf("实例 %s: %v %s", instance, err, stderr.String())}
	}
	code, _ := strconv.Atoi(status[1])
	return composeResponse{status: code, instance: instance, body: data}
}

func (f *composeFixture) metrics(t *testing.T, service, name string, target any) {
	t.Helper()
	out := f.run(t, "exec", "-T", service, "wget", "-q", "-O", "-", "http://127.0.0.1:8080/internal/load/"+name)
	requireOK(t, json.Unmarshal([]byte(out), target))
}

func checkCompose(t *testing.T, got composeResponse, want int) {
	t.Helper()
	requireOK(t, got.err)
	if got.status != want {
		t.Fatalf("期望 HTTP %d，实际 %d（%s）: %s", want, got.status, got.instance, got.body)
	}
}

func composeReservation(t *testing.T, got composeResponse, want int) service.Reservation {
	t.Helper()
	checkCompose(t, got, want)
	var order service.Reservation
	requireOK(t, json.Unmarshal(got.body, &order))
	return order
}

func composeSeats(show, seat uint64) string {
	return fmt.Sprintf(`{"showtime_id":"%d","seat_ids":["%d"]}`, show, seat)
}

func (f *composeFixture) producerSettings() messaging.Settings {
	return messaging.Settings{Brokers: []string{f.kafka}, Prefix: "seatflow"}
}

func runDocker(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("docker %s: %w (%s)", args[0], err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}
