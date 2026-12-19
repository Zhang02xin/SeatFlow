package handler

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

func SystemStatus(startedAt time.Time) gin.HandlerFunc {
	return func(c *gin.Context) {
		now := time.Now()
		// 在转换时区前计算时长，保留进程内单调时钟读数。
		uptime := max(0, now.Sub(startedAt)/time.Second)
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, gin.H{
			"service_name":   "SeatFlow",
			"server_time":    now.UTC().Format(time.RFC3339),
			"started_at":     startedAt.UTC().Format(time.RFC3339),
			"uptime_seconds": int64(uptime),
		})
	}
}
