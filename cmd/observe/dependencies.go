package main

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"github.com/redis/go-redis/v9"
)

var gaugeHelp = map[string]string{
	"mysql_connections":             "MySQL Threads_connected（含采样连接）",
	"mysql_threads_running":         "MySQL Threads_running（含采样查询）",
	"mysql_connection_limit":        "MySQL max_connections",
	"redis_memory_bytes":            "Redis used_memory",
	"redis_memory_limit_bytes":      "Redis maxmemory",
	"expiry_pending":                "到期未释放订单数，样本上限 10000",
	"expiry_oldest_seconds":         "最早待释放订单已超过截止的秒数",
	"outbox_pending":                "待发送与租约中事件数，样本上限 10000",
	"outbox_retries_pending":        "待发送与租约中已进入重试的事件，样本上限 10000",
	"outbox_failed":                 "失败事件数，样本上限 10000",
	"outbox_expired_leases":         "已到期未接管的租约数，样本上限 10000",
	"outbox_oldest_seconds":         "样本内最老待发送或租约中事件年龄",
	"notification_missing_recent":   "最近两分钟已确认发送但未生成通知的事件，样本上限 10000",
	"database_work_capped":          "一个或多个工作队列达到采样行数上限",
	"kafka_group_partitions":        "本次完整消费组覆盖的分区数",
	"kafka_group_lag_total_records": "所有分区的消费组积压之和（Gauge）",
}

func mysqlStatus(ctx context.Context, pool *sql.DB) (reading, error) {
	out := reading{values: make(map[string]float64)}
	var maximum float64
	if err := pool.QueryRowContext(ctx, "SELECT @@GLOBAL.max_connections").Scan(&maximum); err != nil {
		return reading{}, err
	}
	out.values["mysql_connection_limit"] = maximum
	rows, err := pool.QueryContext(ctx, "SHOW GLOBAL STATUS WHERE Variable_name IN ('Threads_connected','Threads_running')")
	if err != nil {
		return reading{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var value float64
		if err := rows.Scan(&name, &value); err != nil {
			return reading{}, err
		}
		if name == "Threads_connected" {
			out.values["mysql_connections"] = value
		}
		if name == "Threads_running" {
			out.values["mysql_threads_running"] = value
		}
	}
	return out, rows.Err()
}

func databaseWork(ctx context.Context, pool *sql.DB) (reading, error) {
	var pending, retries, failed, leases, oldest, due, late, missing, sent int64
	// 现有 state/available_at、state/sent_at、status/expires_at 索引将扫描限定在活动范围。
	err := pool.QueryRowContext(ctx, `
		SELECT
		  COUNT(*),
		  COALESCE(SUM(attempts > 1 OR (attempts = 1 AND state = 'PENDING')),0),
		  (SELECT COUNT(*) FROM (SELECT event_id FROM order_outbox
		    WHERE state='FAILED' LIMIT 10000) failed),
		  COALESCE(SUM(state = 'LEASED' AND available_at <= UTC_TIMESTAMP(6)),0),
		  COALESCE(TIMESTAMPDIFF(SECOND, MIN(occurred_at), UTC_TIMESTAMP(6)),0)
		FROM (SELECT state, attempts, available_at, occurred_at FROM order_outbox FORCE INDEX (idx_order_outbox_due)
		      WHERE state IN ('PENDING','LEASED') ORDER BY state,available_at,event_id LIMIT 10000) recent
	`).Scan(&pending, &retries, &failed, &leases, &oldest)
	if err != nil {
		return reading{}, err
	}
	err = pool.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(TIMESTAMPDIFF(SECOND,MIN(expires_at),UTC_TIMESTAMP(6)),0)
		FROM (SELECT expires_at FROM orders WHERE status='PENDING_PAYMENT' AND expires_at <= UTC_TIMESTAMP(6)
		ORDER BY expires_at,id LIMIT 10000) due
	`).Scan(&due, &late)
	if err != nil {
		return reading{}, err
	}
	err = pool.QueryRowContext(ctx, `
		SELECT COUNT(*), COUNT(*)-COUNT(n.id)
		FROM (SELECT event_id FROM order_outbox WHERE state='SENT'
		 AND sent_at >= UTC_TIMESTAMP(6)-INTERVAL 2 MINUTE ORDER BY sent_at DESC LIMIT 10000) sent
		LEFT JOIN order_notifications n ON n.event_id=sent.event_id
	`).Scan(&sent, &missing)
	if err != nil {
		return reading{}, err
	}
	var capped float64
	if pending == 10000 || failed == 10000 || due == 10000 || sent == 10000 {
		capped = 1
	}
	return reading{values: map[string]float64{
		"outbox_pending": float64(pending), "outbox_retries_pending": float64(retries),
		"outbox_failed": float64(failed), "outbox_expired_leases": float64(leases),
		"outbox_oldest_seconds": float64(max(0, oldest)), "expiry_pending": float64(due),
		"expiry_oldest_seconds": float64(max(0, late)), "notification_missing_recent": float64(missing),
		"database_work_capped": capped,
	}}, nil
}

func redisStatus(ctx context.Context, cache *redis.Client) (reading, error) {
	info, err := cache.Info(ctx, "memory").Result()
	if err != nil {
		return reading{}, err
	}
	out := reading{values: make(map[string]float64)}
	for line := range strings.SplitSeq(info, "\r\n") {
		name, value, _ := strings.Cut(line, ":")
		var metric string
		switch name {
		case "used_memory":
			metric = "redis_memory_bytes"
		case "maxmemory":
			metric = "redis_memory_limit_bytes"
		default:
			continue
		}
		bytes, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			return reading{}, err
		}
		out.values[metric] = float64(bytes)
	}
	if len(out.values) != 2 {
		return reading{}, fmt.Errorf("Redis INFO memory 响应缺少内存字段")
	}
	return out, nil
}
