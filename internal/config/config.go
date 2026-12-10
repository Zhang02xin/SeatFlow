package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/Zhang02xin/SeatFlow/internal/traffic"
)

const (
	defaultMySQLMaxOpenConns = 100
	defaultMySQLMaxIdleConns = 100
)

type Config struct {
	HTTPAddr          string
	MySQLDSN          string
	MySQLInitSchema   bool
	MySQLMaxOpenConns int
	MySQLMaxIdleConns int
	DevReservation    bool
	LoadMetrics       bool
	RedisAddr         string
	RedisPassword     string
	QueryMaxInFlight  int
	Traffic           traffic.Config
	Notifications     bool
	KafkaBrokers      []string
	KafkaPrefix       string
}

func Load() (Config, error) {
	addr := os.Getenv("HTTP_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8080"
	}

	maxOpen, err := connectionLimit("MYSQL_MAX_OPEN_CONNS", defaultMySQLMaxOpenConns)
	if err != nil {
		return Config{}, err
	}
	idleDefault := defaultMySQLMaxIdleConns
	if maxOpen > 0 {
		idleDefault = min(idleDefault, maxOpen)
	}
	maxIdle, err := connectionLimit("MYSQL_MAX_IDLE_CONNS", idleDefault)
	if err != nil {
		return Config{}, err
	}
	if maxOpen > 0 && maxIdle > maxOpen {
		return Config{}, fmt.Errorf("MYSQL_MAX_IDLE_CONNS 不得大于 MYSQL_MAX_OPEN_CONNS")
	}
	queryDefault := 32
	if maxOpen > 0 {
		queryDefault = min(queryDefault, max(1, maxOpen/2))
	}
	queryMax, err := connectionLimit("SEATFLOW_QUERY_MAX_INFLIGHT", queryDefault)
	if err != nil {
		return Config{}, err
	}
	if queryMax == 0 || (maxOpen > 0 && queryMax > maxOpen) {
		return Config{}, fmt.Errorf("SEATFLOW_QUERY_MAX_INFLIGHT 必须为正整数且不得超过 MySQL 连接上限")
	}
	redisAddr := os.Getenv("REDIS_ADDR")
	limits, err := trafficConfig(redisAddr != "")
	if err != nil {
		return Config{}, err
	}
	brokers, prefix, err := KafkaConfig()
	if err != nil {
		return Config{}, err
	}

	return Config{
		HTTPAddr:          addr,
		MySQLDSN:          os.Getenv("MYSQL_DSN"),
		MySQLMaxOpenConns: maxOpen,
		MySQLMaxIdleConns: maxIdle,
		MySQLInitSchema:   os.Getenv("MYSQL_INIT_SCHEMA") == "true",
		DevReservation:    os.Getenv("SEATFLOW_DEV_RESERVATION") == "true",
		LoadMetrics:       os.Getenv("SEATFLOW_LOAD_METRICS") == "true",
		RedisAddr:         redisAddr,
		RedisPassword:     os.Getenv("REDIS_PASSWORD"),
		QueryMaxInFlight:  queryMax,
		Traffic:           limits,
		Notifications:     os.Getenv("SEATFLOW_NOTIFICATIONS") == "true",
		KafkaBrokers:      brokers,
		KafkaPrefix:       prefix,
	}, nil
}

func KafkaConfig() ([]string, string, error) {
	prefix := os.Getenv("KAFKA_TOPIC_PREFIX")
	if prefix == "" {
		prefix = "seatflow"
	}
	if len(prefix) > 60 || strings.Trim(prefix, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_") != "" {
		return nil, "", fmt.Errorf("KAFKA_TOPIC_PREFIX 必须为 1 到 60 位字母、数字、连字符或下划线")
	}
	var brokers []string
	for value := range strings.SplitSeq(os.Getenv("KAFKA_BROKERS"), ",") {
		if address := strings.TrimSpace(value); address != "" {
			brokers = append(brokers, address)
		}
	}
	return brokers, prefix, nil
}

func trafficConfig(hasRedis bool) (traffic.Config, error) {
	cfg := traffic.DefaultConfig()
	if value, exists := os.LookupEnv("SEATFLOW_RATE_MODE"); exists {
		cfg.Mode = value
	}
	switch cfg.Mode {
	case "off", "local":
	case "redis":
		if !hasRedis {
			return cfg, fmt.Errorf("SEATFLOW_RATE_MODE=redis 要求配置 REDIS_ADDR")
		}
	default:
		return cfg, fmt.Errorf("SEATFLOW_RATE_MODE 必须为 off、local 或 redis")
	}
	if raw, exists := os.LookupEnv("SEATFLOW_RATE_NAMESPACE"); exists {
		const allowed = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz_-"
		if len(raw) < 1 || len(raw) > 40 || strings.Trim(raw, allowed) != "" {
			return cfg, fmt.Errorf("SEATFLOW_RATE_NAMESPACE 必须为 1 到 40 位字母、数字、下划线或连字符")
		}
		cfg.Namespace = raw
	}
	instances, err := connectionLimit("SEATFLOW_RATE_INSTANCES", cfg.Instances)
	if err != nil || instances < 1 || instances > 64 {
		return cfg, fmt.Errorf("SEATFLOW_RATE_INSTANCES 必须为 1 到 64 的整数")
	}
	cfg.Instances = instances
	for name, rule := range cfg.Rules() {
		key := "SEATFLOW_RATE_" + name
		if raw, exists := os.LookupEnv(key); exists {
			left, right, _ := strings.Cut(raw, ":")
			rate, rateErr := strconv.Atoi(left)
			burst, burstErr := strconv.Atoi(right)
			if rateErr != nil || burstErr != nil || rate < 1 || rate > 100000 || burst < 1 || burst > 100000 || burst > rate*60 {
				return cfg, fmt.Errorf("%s 必须为 每秒额度:突发量，两项范围 1 至 100000，补满时间最多 60 秒", key)
			}
			*rule = traffic.Rule{Rate: rate, Burst: burst}
		}
	}
	return cfg, nil
}

func connectionLimit(name string, fallback int) (int, error) {
	raw, set := os.LookupEnv(name)
	if !set {
		return fallback, nil
	}
	value, err := strconv.ParseUint(raw, 10, strconv.IntSize-1)
	if err != nil {
		return 0, fmt.Errorf("%s 必须是非负十进制整数", name)
	}
	return int(value), nil
}
