package handler

import (
	"context"

	"github.com/Zhang02xin/SeatFlow/internal/model"
	"github.com/Zhang02xin/SeatFlow/internal/repository"
	"github.com/Zhang02xin/SeatFlow/internal/service"
	"github.com/Zhang02xin/SeatFlow/internal/traffic"
	"github.com/gin-gonic/gin"
)

type notificationPage struct {
	Items        []model.Notification `json:"items"`
	NextBeforeID *uint64              `json:"next_before_id,string"`
}

func RegisterNotifications(router *gin.Engine, repo *repository.Notifications, limiter *traffic.Limiter) {
	router.GET("/api/v1/notifications", orderHandler(func(ctx context.Context, c *gin.Context, buyer uint64) (any, error) {
		query, limit, err := pageLimit(c.Request.URL.RawQuery, "before_id")
		if err != nil {
			return nil, err
		}
		var before uint64
		if query.Has("before_id") {
			before, err = reservationID(query.Get("before_id"))
			if err != nil {
				return nil, service.ErrInvalidReservation
			}
		}
		if err := checkTraffic(ctx, limiter, traffic.ReadOrder, 0); err != nil {
			return nil, err
		}
		rows, err := repo.List(ctx, buyer, before, limit+1)
		if err != nil {
			if repository.ReservationUnavailable(err) {
				return nil, repository.ErrDatabaseUnavailable
			}
			return nil, err
		}
		page := notificationPage{Items: rows}
		if page.Items == nil {
			page.Items = []model.Notification{}
		}
		if len(rows) > limit {
			page.Items = rows[:limit]
			page.NextBeforeID = &rows[limit-1].ID
		}
		return page, nil
	}))
}
