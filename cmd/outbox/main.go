package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net"
	"os"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/config"
	"github.com/Zhang02xin/SeatFlow/internal/messaging"
	"github.com/Zhang02xin/SeatFlow/internal/observability"
	"github.com/Zhang02xin/SeatFlow/internal/repository"
)

func main() {
	event := flag.String("event", "", "人工恢复的 event_id")
	partition := flag.Int("partition", -1, "死信分区")
	offset := flag.Int64("offset", -1, "死信 Offset")
	since := flag.String("since", "", "通知启用的 UTC 时间，RFC3339")
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	action := flag.Arg(0)
	err := run(ctx, action, *event, *partition, *offset, *since)
	if action == "replay" && os.Getenv("SEATFLOW_METRICS_ADDR") != "" {
		reportReplay(err)
	}
	if err != nil {
		log.Fatal(err)
	}
}

// 采样器中断不改变回放结果，原有命令日志仍记录操作结果。
func reportReplay(replayErr error) {
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: observability.ObserverSocket, Net: "unixgram"})
	if err != nil {
		slog.Warn("无法上报回放指标", "error", err)
		return
	}
	defer conn.Close()
	result := "replay: success"
	if replayErr != nil {
		result = "replay: error"
	}
	if err := conn.SetWriteDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		slog.Warn("无法设置回放指标上报时限", "error", err)
		return
	}
	if _, err := conn.Write([]byte(result)); err != nil {
		slog.Warn("无法上报回放指标", "error", err)
	}
}

func run(ctx context.Context, action, event string, partition int, offset int64, since string) error {
	if action == "replay" {
		brokers, prefix, err := config.KafkaConfig()
		if err != nil {
			return err
		}
		if len(brokers) == 0 || partition < 0 || partition > 2147483647 || offset < 0 {
			return errors.New("回放要求 KAFKA_BROKERS、-partition 和 -offset")
		}
		settings := messaging.Settings{Brokers: brokers, Prefix: prefix}
		client, err := messaging.NewProducer(settings)
		if err != nil {
			return err
		}
		defer client.Close()
		err = messaging.Replay(ctx, client, settings, int32(partition), offset)
		log.Printf("死信回放 partition=%d offset=%d success=%v", partition, offset, err == nil)
		return err
	}
	dsn := os.Getenv("MYSQL_DSN")
	if dsn == "" {
		return errors.New("要求 MYSQL_DSN")
	}
	db, err := repository.OpenMySQL(dsn)
	if err != nil {
		return err
	}
	pool, err := db.DB()
	if err != nil {
		return err
	}
	defer pool.Close()
	repo := repository.NewNotifications(db, nil, nil)
	out := json.NewEncoder(os.Stdout)
	switch action {
	case "failed":
		rows, err := repo.Failed(ctx)
		if err != nil {
			return err
		}
		return out.Encode(rows)
	case "retry":
		if event == "" {
			return errors.New("要求 -event")
		}
		ok, err := repo.Retry(ctx, event)
		if err == nil && !ok {
			err = errors.New("事件不存在或当前无需人工重投")
		}
		return err
	case "prune":
		count, err := repo.Prune(ctx)
		if err != nil {
			return err
		}
		log.Printf("已清理确认生成通知的旧 Outbox 记录 %d 条", count)
		return nil
	case "audit":
		cutoff, err := time.Parse(time.RFC3339, since)
		if err != nil {
			return fmt.Errorf("需要 -since RFC3339: %w", err)
		}
		result, err := repository.AuditNotifications(ctx, pool, cutoff)
		if err != nil {
			return err
		}
		if err := out.Encode(result); err != nil {
			return err
		}
		if result.MissingDurable+result.OutboxMismatch+result.NotificationMismatch != 0 {
			return errors.New("发现终态事件对账异常")
		}
		return nil
	default:
		return errors.New("子命令须为 failed、retry、prune、audit 或 replay，选项置于子命令前")
	}
}
