package handler

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/Zhang02xin/SeatFlow/internal/recommendation"
	"github.com/Zhang02xin/SeatFlow/internal/service"
	"github.com/Zhang02xin/SeatFlow/internal/traffic"
	"github.com/gin-gonic/gin"
)

func recommendationOptions(raw string) (recommendation.Options, error) {
	var o recommendation.Options
	if len(raw) > 512 {
		return o, recommendation.ErrInput
	}
	params, err := url.ParseQuery(raw)
	if err != nil {
		return o, recommendation.ErrInput
	}
	o.Together = true
	o.Budget = math.MaxUint64
	o.Preference = "balanced"
	for name, values := range params {
		if len(values) != 1 || values[0] == "" {
			return o, recommendation.ErrInput
		}
		v := values[0]
		switch name {
		case "count":
			o.Count, err = strconv.Atoi(v)
		case "together":
			if v != "true" && v != "false" {
				return o, recommendation.ErrInput
			}
			o.Together = v == "true"
		case "budget_minor":
			o.Budget, err = strconv.ParseUint(v, 10, 64)
		case "section":
			if !utf8.ValidString(v) || utf8.RuneCountInString(v) > 32 {
				return o, recommendation.ErrInput
			}
			o.Section = v
		case "preference":
			o.Preference = v
		default:
			return o, recommendation.ErrInput
		}
		if err != nil {
			return o, recommendation.ErrInput
		}
	}
	if !o.Valid() {
		return o, recommendation.ErrInput
	}
	return o, nil
}

func RegisterRecommendations(router *gin.Engine, queries *service.SeatQuery, limits *traffic.Limiter, slots int) {
	permits := make(chan struct{}, slots)
	router.GET("/api/v1/showtimes/:id/recommendations", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		id, ok := pathID(c)
		if !ok {
			return
		}
		options, err := recommendationOptions(c.Request.URL.RawQuery)
		if err != nil {
			writeError(c, 400, "INVALID_ARGUMENT", err.Error())
			return
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), time.Second)
		defer cancel()
		if writePressure(c, checkTraffic(ctx, limits, traffic.Recommend, id)) {
			return
		}
		// 在快照反序列化之前准入，同时限制大图回源时的内存占用。
		select {
		case permits <- struct{}{}:
			defer func() { <-permits }()
		default:
			c.Header("Retry-After", "1")
			writeError(c, 503, "RECOMMENDATION_BUSY", "智能选座繁忙，请稍后重试")
			return
		}
		snapshot, err := queries.Seats(ctx, id)
		if err != nil {
			writeResult(c, nil, err)
			return
		}
		if !snapshot.SaleOpen {
			writeError(c, 409, "SALE_NOT_OPEN", service.ErrSaleNotOpen.Error())
			return
		}
		compute, stop := context.WithTimeout(ctx, 75*time.Millisecond)
		defer stop()
		start := time.Now()
		items, err := recommendation.Search(compute, snapshot.Seats, options)
		c.Set("recommend_duration", time.Since(start))
		if errors.Is(err, recommendation.ErrSize) {
			writeError(c, 422, "MAP_TOO_LARGE", err.Error())
			return
		}
		if err != nil {
			writeError(c, 503, "RECOMMENDATION_TIMEOUT", "推荐超时，请重试")
			return
		}
		c.Set("recommend_count", len(items))
		c.JSON(http.StatusOK, gin.H{"showtime_id": strconv.FormatUint(id, 10), "snapshot_at": snapshot.SnapshotAt, "currency": snapshot.Currency, "items": items})
	})
}
