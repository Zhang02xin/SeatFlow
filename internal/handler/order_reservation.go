package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"github.com/Zhang02xin/SeatFlow/internal/service"
	"github.com/Zhang02xin/SeatFlow/internal/traffic"
	"github.com/gin-gonic/gin"
)

const maxReservationBody = 4 * 1024

var reservationKey = regexp.MustCompile("^[A-Za-z0-9_-]{1,64}$")

func RegisterOrderReservation(router *gin.Engine, reservation *service.OrderReservation, limiters ...*traffic.Limiter) {
	limiter := routeLimiter(limiters)
	router.POST("/api/v1/orders", func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), service.ReservationBudget)
		defer cancel()
		deadline, _ := ctx.Deadline()
		controller := http.NewResponseController(c.Writer)
		if err := controller.SetReadDeadline(deadline); err == nil {
			defer func() {
				if err := controller.SetReadDeadline(time.Time{}); err != nil {
					slog.Debug("清除建单请求读取期限失败")
				}
			}()
		} else if !errors.Is(err, http.ErrNotSupported) {
			writeError(c, http.StatusServiceUnavailable, "RESERVATION_RETRY", service.ErrReservationRetry.Error())
			return
		}

		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxReservationBody)
		req, err := readReservationRequest(c.Request)
		if err != nil {
			writeError(c, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
			return
		}
		if writePressure(c, checkTraffic(ctx, limiter, traffic.Create, req.ShowtimeID)) {
			return
		}
		order, created, err := reservation.Create(ctx, req)
		if writePressure(c, err) {
			return
		}
		switch {
		case err == nil && created:
			c.JSON(http.StatusCreated, order)
		case err == nil:
			c.JSON(http.StatusOK, order)
		case errors.Is(err, service.ErrInvalidReservation):
			writeError(c, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		case errors.Is(err, service.ErrReservationNotFound):
			writeError(c, http.StatusNotFound, "NOT_FOUND", err.Error())
		case errors.Is(err, service.ErrSaleNotOpen):
			writeError(c, http.StatusConflict, "SALE_NOT_OPEN", err.Error())
		case errors.Is(err, service.ErrPriceChanged):
			writeError(c, http.StatusConflict, "PRICE_CHANGED", err.Error())
		case errors.Is(err, service.ErrSeatUnavailable):
			writeError(c, http.StatusConflict, "SEAT_UNAVAILABLE", err.Error())
		case errors.Is(err, service.ErrIdempotencyConflict):
			writeError(c, http.StatusConflict, "IDEMPOTENCY_CONFLICT", err.Error())
		case errors.Is(err, service.ErrReservationRetry):
			writeError(c, http.StatusServiceUnavailable, "RESERVATION_RETRY", err.Error())
		case errors.Is(err, service.ErrOrderResultUnknown):
			writeError(c, http.StatusServiceUnavailable, "ORDER_RESULT_UNKNOWN", err.Error())
		default:
			slog.ErrorContext(ctx, "建单失败", "showtime_id", req.ShowtimeID, "mysql_error", repository.ReservationMySQLNumber(err))
			writeError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "服务内部错误")
		}
	})
}

func readReservationRequest(req *http.Request) (service.ReservationRequest, error) {
	var result service.ReservationRequest
	contentTypes := req.Header.Values("Content-Type")
	if len(contentTypes) != 1 {
		return result, errors.New("需要一个值为 application/json 的 Content-Type")
	}
	mediaType, _, err := mime.ParseMediaType(contentTypes[0])
	if err != nil || mediaType != "application/json" {
		return result, errors.New("需要一个值为 application/json 的 Content-Type")
	}
	buyer, err := devBuyerID(req)
	if err != nil {
		return result, err
	}
	keys := req.Header.Values("Idempotency-Key")
	if len(keys) != 1 || !reservationKey.MatchString(keys[0]) {
		return result, errors.New("需要一个有效的 Idempotency-Key")
	}
	if req.ContentLength > maxReservationBody {
		return result, errors.New("请求体超过 4 KiB")
	}

	decoder := json.NewDecoder(req.Body)
	show, seats, err := decodeReservationBody(decoder)
	if err != nil {
		var oversized *http.MaxBytesError
		if errors.As(err, &oversized) {
			return result, errors.New("请求体超过 4 KiB")
		}
		return result, errors.New("请求体必须是仅包含 showtime_id 和 seat_ids 的 JSON 对象")
	}
	showtimeID, err := reservationID(show)
	if err != nil {
		return result, errors.New("showtime_id 必须是正整数形式的十进制字符串")
	}
	if len(seats) < 1 || len(seats) > service.MaxReservationSeats {
		return result, errors.New("每单须选择 1 至 8 个座位")
	}
	seatIDs := make([]uint64, 0, len(seats))
	seen := make(map[uint64]bool, len(seats))
	for _, seat := range seats {
		id, err := reservationID(seat)
		if err != nil || seen[id] {
			return result, errors.New("seat_ids 必须由互不重复的正整数十进制字符串组成")
		}
		seen[id] = true
		seatIDs = append(seatIDs, id)
	}
	result = service.ReservationRequest{BuyerID: buyer, RequestKey: keys[0], ShowtimeID: showtimeID, SeatIDs: seatIDs}
	if values := req.Header.Values("X-SeatFlow-Quote"); len(values) > 0 {
		currency, amount, ok := strings.Cut(values[0], ":")
		total, err := strconv.ParseUint(amount, 10, 64)
		if len(values) != 1 || !ok || len(currency) != 3 || strings.Trim(currency, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" || err != nil {
			return service.ReservationRequest{}, errors.New("推荐报价须为币种及整数总价")
		}
		result.Quote = &service.Quote{Currency: currency, Total: total}
	}
	return result, nil
}

func decodeReservationBody(decoder *json.Decoder) (string, []string, error) {
	invalid := errors.New("无效的建单 JSON")
	token, err := decoder.Token()
	if err != nil {
		return "", nil, err
	}
	if token != json.Delim('{') {
		return "", nil, invalid
	}
	var show *string
	var seats []string
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return "", nil, err
		}
		switch {
		case key == "showtime_id" && show == nil:
			err = decoder.Decode(&show)
			if err == nil && show == nil {
				err = invalid
			}
		case key == "seat_ids" && seats == nil:
			err = decoder.Decode(&seats)
			if err == nil && seats == nil {
				err = invalid
			}
		default:
			err = invalid
		}
		if err != nil {
			return "", nil, err
		}
	}
	if _, err := decoder.Token(); err != nil {
		return "", nil, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		if err == nil {
			err = invalid
		}
		return "", nil, err
	}
	if show == nil || seats == nil {
		return "", nil, invalid
	}
	return *show, seats, nil
}

func reservationID(value string) (uint64, error) {
	if len(value) == 0 || len(value) > 20 {
		return 0, service.ErrInvalidReservation
	}
	for _, digit := range value {
		if digit < '0' || digit > '9' {
			return 0, service.ErrInvalidReservation
		}
	}
	id, err := strconv.ParseUint(value, 10, 64)
	if err != nil || id == 0 {
		return 0, service.ErrInvalidReservation
	}
	return id, nil
}

func devBuyerID(req *http.Request) (uint64, error) {
	values := req.Header.Values("X-Dev-Buyer-ID")
	if len(values) == 1 {
		if buyer, err := reservationID(values[0]); err == nil {
			return buyer, nil
		}
	}
	return 0, errors.New("需要一个有效的 X-Dev-Buyer-ID")
}
