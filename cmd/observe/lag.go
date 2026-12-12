package main

import (
	"context"
	"strconv"

	"github.com/Zhang02xin/SeatFlow/internal/messaging"
	"github.com/Zhang02xin/SeatFlow/internal/observability"

	"github.com/twmb/franz-go/pkg/kgo"
)

func groupLag(ctx context.Context, client *kgo.Client, prefix string) (reading, error) {
	lag, err := messaging.GroupLag(ctx, client, messaging.Settings{Prefix: prefix})
	if err != nil {
		return reading{}, err
	}
	out := reading{lag: lag, values: make(map[string]float64)}
	var total int64
	for _, n := range lag {
		total += n
	}
	out.values["kafka_group_partitions"] = float64(len(lag))
	out.values["kafka_group_lag_total_records"] = float64(total)
	return out, nil
}

func emitLag(e observability.Emitter, prefix string, partition int32, lag int64) {
	e.LabeledGauge("kafka_group_partition_lag", "消费组逐分区积压（高水位减提交位置）",
		[]string{"group", "partition"}, []string{messaging.Settings{Prefix: prefix}.Group(), strconv.Itoa(int(partition))}, float64(lag))
}
