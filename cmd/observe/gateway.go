package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/Zhang02xin/SeatFlow/internal/observability"
)

const gatewaySocket = observability.ObserverSocket

type gateway struct {
	socket                *net.UnixConn
	requests              [6]atomic.Uint64
	retried               atomic.Uint64
	replayOK, replayError atomic.Uint64
}

func newGateway() *gateway { return &gateway{} }

func (g *gateway) listen() error {
	// 同一个 Compose 采样器重启时移除遗留的 socket。
	if err := os.Remove(gatewaySocket); err != nil && !os.IsNotExist(err) {
		return err
	}
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: gatewaySocket, Net: "unixgram"})
	if err != nil {
		return err
	}
	if err := os.Chmod(gatewaySocket, 0666); err != nil {
		_ = conn.Close()
		return err
	}
	g.socket = conn
	go g.receive()
	return nil
}

func (g *gateway) close() { _ = g.socket.Close(); _ = os.Remove(gatewaySocket) }

func (g *gateway) receive() {
	data := make([]byte, 1024)
	for {
		size, _, err := g.socket.ReadFromUnix(data)
		if err != nil {
			return
		}
		message := string(data[:size])
		switch message {
		case "replay: success":
			g.replayOK.Add(1)
			continue
		case "replay: error":
			g.replayError.Add(1)
			continue
		}
		_, msg, ok := strings.Cut(message, "seatflow_gateway: ")
		fields := strings.Split(strings.TrimSpace(msg), "|")
		if !ok || len(fields) != 2 {
			continue
		}
		status, err := strconv.Atoi(fields[0])
		if err != nil || status < 100 || status >= 600 {
			continue
		}
		g.requests[status/100].Add(1)
		if strings.ContainsAny(fields[1], ",:") {
			g.retried.Add(1)
		}
	}
}

func (g *gateway) collect(e observability.Emitter) {
	counts := make(map[string]uint64, 5)
	for class := 1; class <= 5; class++ {
		counts[fmt.Sprintf("%dxx", class)] = g.requests[class].Load()
	}
	e.Counts("gateway_requests_total", "Nginx 上送的 API 响应计数", "status_class", "all", counts)
	e.Counts("kafka_replay_total", "观察到的死信回放结果", "", "", map[string]uint64{"success": g.replayOK.Load(), "error": g.replayError.Load()})
	e.Counter("gateway_upstream_retries_total", "经历多次上游尝试的代理请求数", float64(g.retried.Load()))
}

func (g *gateway) health(ctx context.Context) (reading, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://nginx/healthz", nil)
	if err != nil {
		return reading{}, err
	}
	req.Host = "localhost"
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return reading{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return reading{}, fmt.Errorf("Nginx 健康状态 %d", res.StatusCode)
	}
	return reading{}, nil
}
