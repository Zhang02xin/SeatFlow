package config

import (
	"fmt"
	"os"
	"strconv"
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

	return Config{
		HTTPAddr:          addr,
		MySQLDSN:          os.Getenv("MYSQL_DSN"),
		MySQLMaxOpenConns: maxOpen,
		MySQLMaxIdleConns: maxIdle,
		MySQLInitSchema:   os.Getenv("MYSQL_INIT_SCHEMA") == "true",
		DevReservation:    os.Getenv("SEATFLOW_DEV_RESERVATION") == "true",
		LoadMetrics:       os.Getenv("SEATFLOW_LOAD_METRICS") == "true",
	}, nil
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
