package handler

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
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

const orderCursorTime = "2006-01-02T15:04:05.000000Z"

type orderPage struct {
	Items      []service.OrderView `json:"items"`
	NextCursor *string             `json:"next_cursor"`
}

// pageLimit 校验分页上限和接口游标参数。
func pageLimit(rawQuery, cursorName string) (url.Values, int, error) {
	query, err := url.ParseQuery(rawQuery)
	if err != nil || len(query["limit"]) > 1 || len(query[cursorName]) > 1 {
		return nil, 0, service.ErrInvalidReservation
	}
	limit := uint64(20)
	if query.Has("limit") {
		limit, err = reservationID(query.Get("limit"))
		if err != nil || limit > 50 {
			return nil, 0, service.ErrInvalidReservation
		}
	}
	return query, int(limit), nil
}

func RegisterOrderLifecycle(router *gin.Engine, orders *service.OrderReservation, limiters ...*traffic.Limiter) {
	limiter := routeLimiter(limiters)
	api := router.Group("/api/v1/orders")
	api.GET("", orderHandler(func(ctx context.Context, c *gin.Context, buyer uint64) (any, error) {
		query, limit, err := pageLimit(c.Request.URL.RawQuery, "cursor")
		if err != nil {
			return nil, err
		}
		var position repository.OrderPosition
		if query.Has("cursor") {
			position, err = decodeOrderCursor(query.Get("cursor"))
			if err != nil {
				return nil, err
			}
		}
		if err := checkTraffic(ctx, limiter, traffic.ReadOrder, 0); err != nil {
			return nil, err
		}
		items, more, err := orders.ListOrders(ctx, buyer, position, limit)
		page := orderPage{Items: items}
		if err == nil && more {
			last := items[len(items)-1]
			cursor := encodeOrderCursor(last.CreatedAt, last.ID)
			page.NextCursor = &cursor
		}
		return page, err
	}))
	api.GET("/:order_id", orderHandler(func(ctx context.Context, c *gin.Context, buyer uint64) (any, error) {
		id, err := reservationID(c.Param("order_id"))
		if err != nil {
			return nil, err
		}
		if err := checkTraffic(ctx, limiter, traffic.ReadOrder, 0); err != nil {
			return nil, err
		}
		return orders.GetOrder(ctx, buyer, id)
	}))
	api.POST("/:order_id/pay", orderAction(orders.Pay, limiter, traffic.Pay))
	api.POST("/:order_id/cancel", orderAction(orders.Cancel, limiter, traffic.Cancel))
}

func orderAction(action func(context.Context, uint64, uint64) (service.OrderState, error), limiter *traffic.Limiter, route traffic.Route) gin.HandlerFunc {
	return orderHandler(func(ctx context.Context, c *gin.Context, buyer uint64) (any, error) {
		id, err := reservationID(c.Param("order_id"))
		if err != nil || c.Request.ContentLength > 0 {
			return nil, service.ErrInvalidReservation
		}
		if c.Request.ContentLength < 0 {
			controller := http.NewResponseController(c.Writer)
			deadline, _ := ctx.Deadline()
			err := controller.SetReadDeadline(deadline)
			if err == nil {
				defer func() { _ = controller.SetReadDeadline(time.Time{}) }()
			} else if !errors.Is(err, http.ErrNotSupported) {
				return nil, service.ErrOrderTransitionRetry
			}
			if _, err := io.ReadFull(c.Request.Body, make([]byte, 1)); err != io.EOF {
				return nil, service.ErrInvalidReservation
			}
		}
		if err := checkTraffic(ctx, limiter, route, 0); err != nil {
			return nil, err
		}
		return action(ctx, buyer, id)
	})
}

func orderHandler(run func(context.Context, *gin.Context, uint64) (any, error)) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), service.ReservationBudget)
		defer cancel()
		buyer, err := devBuyerID(c.Request)
		if err != nil {
			writeError(c, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
			return
		}
		result, err := run(ctx, c, buyer)
		if writePressure(c, err) {
			return
		}
		switch {
		case err == nil:
			c.JSON(http.StatusOK, result)
		case errors.Is(err, service.ErrInvalidReservation):
			writeError(c, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		case errors.Is(err, service.ErrOrderNotFound):
			writeError(c, http.StatusNotFound, "NOT_FOUND", err.Error())
		case errors.Is(err, service.ErrOrderExpired):
			writeError(c, http.StatusConflict, "ORDER_EXPIRED", err.Error())
		case errors.Is(err, service.ErrOrderStateConflict):
			writeError(c, http.StatusConflict, "ORDER_STATE_CONFLICT", err.Error())
		case errors.Is(err, repository.ErrDatabaseUnavailable):
			writeError(c, http.StatusServiceUnavailable, "DATABASE_UNAVAILABLE", "数据库暂不可用")
		case errors.Is(err, service.ErrOrderTransitionRetry):
			writeError(c, http.StatusServiceUnavailable, "ORDER_TRANSITION_RETRY", err.Error())
		case errors.Is(err, service.ErrOrderResultUnknown):
			writeError(c, http.StatusServiceUnavailable, "ORDER_RESULT_UNKNOWN", "订单提交结果未知，请查询订单或重试同一操作")
		default:
			slog.ErrorContext(ctx, "订单请求失败", "route", c.FullPath(), "order_id", c.Param("order_id"), "error", err)
			writeError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "服务内部错误")
		}
	}
}

func encodeOrderCursor(at time.Time, id uint64) string {
	payload := at.UTC().Format(orderCursorTime) + "|" + strconv.FormatUint(id, 10)
	return base64.RawURLEncoding.EncodeToString([]byte(payload))
}

func decodeOrderCursor(value string) (repository.OrderPosition, error) {
	invalid := service.ErrInvalidReservation
	if len(value) == 0 || len(value) > 128 {
		return repository.OrderPosition{}, invalid
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil {
		return repository.OrderPosition{}, invalid
	}
	date, number, found := strings.Cut(string(raw), "|")
	at, err := time.Parse(orderCursorTime, date)
	if !found || err != nil || at.Year() < 1000 {
		return repository.OrderPosition{}, invalid
	}
	id, err := reservationID(number)
	if err != nil || encodeOrderCursor(at, id) != value {
		return repository.OrderPosition{}, invalid
	}
	return repository.OrderPosition{ID: id, CreatedAt: at}, nil
}
