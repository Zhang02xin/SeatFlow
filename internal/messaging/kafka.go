package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/Zhang02xin/SeatFlow/internal/model"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

const sendBudget = 2 * time.Second

type Settings struct {
	Brokers     []string
	Prefix      string
	CommitBatch int
}

func (s Settings) commitBatch() int {
	if s.CommitBatch < 1 {
		return 16
	}
	return min(s.CommitBatch, 16)
}

func (s Settings) Events() string { return s.Prefix + ".orders.terminal.v1" }
func (s Settings) Dead() string   { return s.Prefix + ".orders.dead.v1" }
func (s Settings) Group() string  { return s.Prefix + ".notifications.v1" }

func NewProducer(settings Settings) (*kgo.Client, error) {
	return kgo.NewClient(kgo.SeedBrokers(settings.Brokers...),
		kgo.RequiredAcks(kgo.AllISRAcks()), kgo.RecordRetries(2),
		kgo.DialTimeout(time.Second), kgo.RequestTimeoutOverhead(time.Second),
		kgo.ProduceRequestTimeout(time.Second), kgo.RecordDeliveryTimeout(sendBudget),
		kgo.MaxBufferedRecords(16))
}

// EnsureTopics 显式创建应用的两个 Topic，Broker 禁用隐式创建。
func EnsureTopics(ctx context.Context, client *kgo.Client, settings Settings) error {
	req := kmsg.NewPtrCreateTopicsRequest()
	for _, name := range []string{settings.Events(), settings.Dead()} {
		topic := kmsg.NewCreateTopicsRequestTopic()
		topic.Topic, topic.NumPartitions, topic.ReplicationFactor = name, 3, 1
		retention, maxBytes := "604800000", "65536"
		if name == settings.Dead() {
			retention, maxBytes = "2592000000", "131072"
		}
		for key, value := range map[string]string{"retention.ms": retention, "max.message.bytes": maxBytes, "min.insync.replicas": "1"} {
			value := value
			topic.Configs = append(topic.Configs, kmsg.CreateTopicsRequestTopicConfig{Name: key, Value: &value})
		}
		req.Topics = append(req.Topics, topic)
	}
	req.TimeoutMillis = 1500
	response, err := req.RequestWith(ctx, client)
	if err != nil {
		return err
	}
	if len(response.Topics) != len(req.Topics) {
		return errors.New("Kafka Topic 初始化响应不完整")
	}
	for _, topic := range response.Topics {
		err := kerr.ErrorForCode(topic.ErrorCode)
		if err != nil && !errors.Is(err, kerr.TopicAlreadyExists) {
			return fmt.Errorf("初始化 Kafka Topic %s: %w", topic.Topic, err)
		}
	}
	return nil
}

func Publish(ctx context.Context, client *kgo.Client, topic string, event model.TerminalEvent) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return err
	}
	return send(ctx, client, &kgo.Record{Topic: topic, Key: []byte(strconv.FormatUint(event.OrderID, 10)), Value: payload})
}

func send(ctx context.Context, client *kgo.Client, record *kgo.Record) error {
	ctx, cancel := context.WithTimeout(ctx, sendBudget)
	defer cancel()
	return client.ProduceSync(ctx, record).FirstErr()
}

type DeadLetter struct {
	SourceTopic string `json:"source_topic"`
	Partition   int32  `json:"partition"`
	Offset      int64  `json:"offset"`
	Key         []byte `json:"key"`
	Payload     []byte `json:"payload"`
	Reason      string `json:"reason"`
}

// Replay 读取指定死信位置，保留原事件 ID 与 Key。重复回放依赖 MySQL 幂等。
func Replay(ctx context.Context, client *kgo.Client, settings Settings, partition int32, offset int64) error {
	reader, err := kgo.NewClient(kgo.SeedBrokers(settings.Brokers...), kgo.ConsumePartitions(
		map[string]map[int32]kgo.Offset{settings.Dead(): {partition: kgo.NewOffset().At(offset)}}))
	if err != nil {
		return err
	}
	defer reader.Close()
	fetches := reader.PollRecords(ctx, 1)
	if err := fetches.Err(); err != nil {
		return err
	}
	records := fetches.Records()
	if len(records) != 1 || records[0].Offset != offset || records[0].Partition != partition {
		return errors.New("指定死信位置不可读")
	}
	var dead DeadLetter
	if err := json.Unmarshal(records[0].Value, &dead); err != nil {
		return err
	}
	if dead.SourceTopic != settings.Events() {
		return errors.New("死信来源不是当前订单事件 Topic")
	}
	if _, err := decodeEvent(dead.Key, dead.Payload); err != nil {
		return fmt.Errorf("死信内容需人工修复: %w", err)
	}
	return send(ctx, client, &kgo.Record{Topic: settings.Events(), Key: dead.Key, Value: dead.Payload})
}
