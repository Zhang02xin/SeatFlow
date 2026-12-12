package messaging

import (
	"context"
	"fmt"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

// GroupLag 只返回完整分区集合。新组缺失提交位置时以日志起点为准。
func GroupLag(ctx context.Context, client *kgo.Client, s Settings) (map[int32]int64, error) {
	topic := s.Events()
	metadata := kmsg.NewPtrMetadataRequest()
	metadata.Topics = []kmsg.MetadataRequestTopic{{Topic: &topic}}
	meta, err := metadata.RequestWith(ctx, client)
	if err != nil {
		return nil, err
	}
	if len(meta.Topics) != 1 || len(meta.Topics[0].Partitions) == 0 {
		return nil, fmt.Errorf("无法获得完整 Kafka 分区列表")
	}
	if err := kerr.ErrorForCode(meta.Topics[0].ErrorCode); err != nil {
		return nil, err
	}
	partitions := make([]int32, 0, len(meta.Topics[0].Partitions))
	for _, p := range meta.Topics[0].Partitions {
		if err := kerr.ErrorForCode(p.ErrorCode); err != nil {
			return nil, err
		}
		partitions = append(partitions, p.Partition)
	}
	committed, err := committedOffsets(ctx, client, s, partitions)
	if err != nil {
		return nil, err
	}
	high, err := offsets(ctx, client, topic, partitions, -1)
	if err != nil {
		return nil, err
	}
	var uncommitted []int32
	for _, p := range partitions {
		if committed[p] < 0 {
			uncommitted = append(uncommitted, p)
		}
	}
	if len(uncommitted) > 0 {
		start, err := offsets(ctx, client, topic, uncommitted, -2)
		if err != nil {
			return nil, err
		}
		for partition, offset := range start {
			committed[partition] = offset
		}
	}
	out := make(map[int32]int64, len(partitions))
	for _, p := range partitions {
		out[p] = max(0, high[p]-committed[p])
	}
	return out, nil
}

func offsets(ctx context.Context, client *kgo.Client, topic string, partitions []int32, timestamp int64) (map[int32]int64, error) {
	req := kmsg.NewPtrListOffsetsRequest()
	part := kmsg.ListOffsetsRequestTopic{Topic: topic}
	for _, id := range partitions {
		p := kmsg.NewListOffsetsRequestTopicPartition()
		p.Partition, p.Timestamp = id, timestamp
		part.Partitions = append(part.Partitions, p)
	}
	req.Topics = []kmsg.ListOffsetsRequestTopic{part}
	out := make(map[int32]int64, len(partitions))
	for _, shard := range client.RequestSharded(ctx, req) {
		if shard.Err != nil {
			return nil, shard.Err
		}
		for _, t := range shard.Resp.(*kmsg.ListOffsetsResponse).Topics {
			for _, p := range t.Partitions {
				if err := kerr.ErrorForCode(p.ErrorCode); err != nil {
					return nil, err
				}
				out[p.Partition] = p.Offset
			}
		}
	}
	if len(out) != len(partitions) {
		return nil, fmt.Errorf("Kafka ListOffsets 返回部分分区")
	}
	return out, nil
}

func committedOffsets(ctx context.Context, client *kgo.Client, s Settings, partitions []int32) (map[int32]int64, error) {
	req := kmsg.NewPtrOffsetFetchRequest()
	req.Group = s.Group()
	req.Topics = []kmsg.OffsetFetchRequestTopic{{Topic: s.Events(), Partitions: partitions}}
	response, err := req.RequestWith(ctx, client)
	if err != nil {
		return nil, err
	}
	out := make(map[int32]int64, len(partitions))
	set := func(id int32, offset int64, code int16) error {
		if err := kerr.ErrorForCode(code); err != nil {
			return err
		}
		out[id] = offset
		return nil
	}
	if err := kerr.ErrorForCode(response.ErrorCode); err != nil {
		return nil, err
	}
	for _, topic := range response.Topics {
		for _, p := range topic.Partitions {
			if err := set(p.Partition, p.Offset, p.ErrorCode); err != nil {
				return nil, err
			}
		}
	}
	for _, group := range response.Groups {
		if err := kerr.ErrorForCode(group.ErrorCode); err != nil {
			return nil, err
		}
		for _, topic := range group.Topics {
			for _, p := range topic.Partitions {
				if err := set(p.Partition, p.Offset, p.ErrorCode); err != nil {
					return nil, err
				}
			}
		}
	}
	if len(out) != len(partitions) {
		return nil, fmt.Errorf("Kafka OffsetFetch 返回部分分区")
	}
	return out, nil
}
