package main

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
)

const proxyKey = "X-SeatFlow-Proxy-Key"

func protectIngress(secret, instance string) gin.HandlerFunc {
	return func(c *gin.Context) {
		path := c.Request.URL.Path
		if path == "/internal" || strings.HasPrefix(path, "/internal/") {
			host, _, err := net.SplitHostPort(c.Request.RemoteAddr)
			if err != nil || !net.ParseIP(host).IsLoopback() {
				c.AbortWithStatus(http.StatusNotFound)
				return
			}
		}
		if secret != "" && strings.HasPrefix(path, "/api/") {
			values := c.Request.Header.Values(proxyKey)
			if len(values) != 1 || subtle.ConstantTimeCompare([]byte(secret), []byte(values[0])) != 1 {
				c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": gin.H{"code": "PROXY_REQUIRED", "message": "请通过本地演示入口访问"}})
				return
			}
			c.Request.Header.Del(proxyKey)
			c.Header("X-SeatFlow-Instance", instance)
		}
		c.Next()
	}
}

type servingState struct {
	mu          sync.Mutex
	draining    bool
	active      sync.WaitGroup
	latestReady atomic.Bool
}

func (s *servingState) drain() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.draining = true
}

func (s *servingState) isDraining() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.draining
}

func (s *servingState) ready(c *gin.Context, db *sql.DB) {
	if !s.isDraining() && db != nil {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 250*time.Millisecond)
		defer cancel()
		if db.PingContext(ctx) == nil {
			s.latestReady.Store(true)
			c.JSON(http.StatusOK, gin.H{"status": "ready"})
			return
		}
	}
	s.latestReady.Store(false)
	c.JSON(http.StatusServiceUnavailable, gin.H{"status": "not_ready"})
}

func (s *servingState) track(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		s.mu.Lock()
		if s.draining {
			s.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"DRAINING","message":"实例正在停止"}}`))
			return
		}
		s.active.Add(1)
		s.mu.Unlock()
		defer s.active.Done()
		next.ServeHTTP(w, req)
	})
}
