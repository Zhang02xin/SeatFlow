package handler

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/admission"
	"github.com/Zhang02xin/SeatFlow/internal/traffic"
	"github.com/gin-gonic/gin"
)

type rateRejected struct{ wait time.Duration }

func (rateRejected) Error() string { return "请求过于频繁，请稍后重试" }

func routeLimiter(limiters []*traffic.Limiter) *traffic.Limiter {
	if len(limiters) > 0 {
		return limiters[0]
	}
	return nil
}

func checkTraffic(ctx context.Context, limiter *traffic.Limiter, route traffic.Route, showtime uint64) error {
	wait, err := limiter.Check(ctx, route, showtime)
	if err != nil {
		return err
	}
	if wait > 0 {
		return rateRejected{wait}
	}
	return nil
}

func writePressure(c *gin.Context, err error) bool {
	var quota rateRejected
	switch {
	case errors.As(err, &quota):
		seconds := max(1, int((quota.wait+time.Second-1)/time.Second))
		c.Header("Retry-After", strconv.Itoa(seconds))
		writeError(c, http.StatusTooManyRequests, "RATE_LIMITED", quota.Error())
	case errors.Is(err, admission.ErrBusy):
		c.Header("Retry-After", "1")
		writeError(c, http.StatusServiceUnavailable, "DATABASE_OVERLOADED", admission.ErrBusy.Error())
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		writeError(c, http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "请求已超时或取消")
	default:
		return false
	}
	return true
}
