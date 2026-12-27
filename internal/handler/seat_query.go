package handler

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"github.com/Zhang02xin/SeatFlow/internal/service"
	"github.com/Zhang02xin/SeatFlow/internal/traffic"
	"github.com/gin-gonic/gin"
)

type seatQueryHandler struct {
	queries *service.SeatQuery
	limiter *traffic.Limiter
}

func RegisterSeatQueries(router *gin.Engine, queries *service.SeatQuery, limiters ...*traffic.Limiter) {
	h := seatQueryHandler{queries: queries, limiter: routeLimiter(limiters)}
	api := router.Group("/api/v1")
	api.Use(func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
		defer cancel()
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	})
	api.GET("/events", h.events)
	api.GET("/events/:id/showtimes", h.showtimes)
	api.GET("/showtimes/:id", h.showtime)
	api.GET("/showtimes/:id/seats", h.seats)
	api.GET("/showtimes/:id/seat-availability", h.availability)
}

func (h seatQueryHandler) events(c *gin.Context) {
	query, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil {
		writeError(c, http.StatusBadRequest, "INVALID_ARGUMENT", "查询参数无效")
		return
	}
	for _, name := range []string{"limit", "after_id"} {
		if len(query[name]) > 1 {
			writeError(c, http.StatusBadRequest, "INVALID_ARGUMENT", name+" 只能出现一次")
			return
		}
	}
	limit := uint64(20)
	if query.Has("limit") {
		limit, err = strconv.ParseUint(query.Get("limit"), 10, 64)
		if err != nil || limit < 1 || limit > 100 {
			writeError(c, http.StatusBadRequest, "INVALID_ARGUMENT", "limit 必须为 1 到 100 的整数")
			return
		}
	}
	var afterID uint64
	if query.Has("after_id") {
		afterID, err = strconv.ParseUint(query.Get("after_id"), 10, 64)
		if err != nil {
			writeError(c, http.StatusBadRequest, "INVALID_ARGUMENT", "after_id 必须为有效的非负整数")
			return
		}
	}
	if writePressure(c, checkTraffic(c.Request.Context(), h.limiter, traffic.Catalog, 0)) {
		return
	}
	result, err := h.queries.Events(c.Request.Context(), afterID, int(limit))
	writeResult(c, result, err)
}

func (h seatQueryHandler) showtimes(c *gin.Context) {
	id, ok := pathID(c)
	if ok {
		c.Header("Cache-Control", "no-store")
		if writePressure(c, checkTraffic(c.Request.Context(), h.limiter, traffic.Catalog, 0)) {
			return
		}
		result, err := h.queries.Showtimes(c.Request.Context(), id)
		writeResult(c, result, err)
	}
}

func (h seatQueryHandler) showtime(c *gin.Context) {
	id, ok := pathID(c)
	if ok {
		if writePressure(c, checkTraffic(c.Request.Context(), h.limiter, traffic.Catalog, 0)) {
			return
		}
		result, err := h.queries.Showtime(c.Request.Context(), id)
		writeResult(c, result, err)
	}
}

func (h seatQueryHandler) seats(c *gin.Context) {
	id, ok := pathID(c)
	if ok {
		c.Header("Cache-Control", "no-store")
		if writePressure(c, checkTraffic(c.Request.Context(), h.limiter, traffic.SeatMap, id)) {
			return
		}
		if freshSeatRead(c.Request) {
			result, err := h.queries.FreshSeats(c.Request.Context(), id)
			writeResult(c, result, err)
			return
		}
		result, err := h.queries.Seats(c.Request.Context(), id)
		writeResult(c, result, err)
	}
}

func (h seatQueryHandler) availability(c *gin.Context) {
	id, ok := pathID(c)
	if !ok {
		return
	}
	query, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil || (query.Has("include") && (len(query["include"]) != 1 || query.Get("include") != "layout")) {
		writeError(c, http.StatusBadRequest, "INVALID_ARGUMENT", "include 只能指定一次 layout")
		return
	}
	c.Header("Cache-Control", "no-store")
	if writePressure(c, checkTraffic(c.Request.Context(), h.limiter, traffic.SeatMap, id)) {
		return
	}
	result, err := h.queries.Availability(c.Request.Context(), id, query.Has("include"), freshSeatRead(c.Request))
	writeResult(c, result, err)
}

func freshSeatRead(request *http.Request) bool {
	for _, value := range request.Header.Values("Cache-Control") {
		for directive := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(directive), "no-cache") {
				return true
			}
		}
	}
	return false
}

func pathID(c *gin.Context) (uint64, bool) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil || id == 0 {
		writeError(c, http.StatusBadRequest, "INVALID_ARGUMENT", "资源 ID 必须为有效的正整数")
		return 0, false
	}
	return id, true
}

func writeResult(c *gin.Context, result any, err error) {
	if writePressure(c, err) {
		return
	}
	switch {
	case err == nil:
		c.JSON(http.StatusOK, result)
	case errors.Is(err, service.ErrEventNotFound), errors.Is(err, service.ErrShowtimeNotFound):
		writeError(c, http.StatusNotFound, "NOT_FOUND", err.Error())
	case errors.Is(err, repository.ErrDatabaseUnavailable):
		writeError(c, http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "数据库暂不可用")
	default:
		slog.ErrorContext(c.Request.Context(), "场次与座位查询失败", "route", c.FullPath(), "id", c.Param("id"), "error", err)
		writeError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "服务内部错误")
	}
}

func writeError(c *gin.Context, status int, code, message string) {
	c.Set("seatflow_http_error", code)
	c.JSON(status, gin.H{"error": gin.H{"code": code, "message": message}})
}
