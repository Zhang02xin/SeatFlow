package config

import (
	"os"
	"strings"
	"testing"

	"github.com/Zhang02xin/SeatFlow/internal/traffic"
)

func TestMySQLPoolConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name       string
		env        map[string]string
		open, idle int
		errorText  string
	}{
		{name: "默认值", open: defaultMySQLMaxOpenConns, idle: defaultMySQLMaxIdleConns},
		{name: "只指定较小上限", env: map[string]string{"MYSQL_MAX_OPEN_CONNS": "1"}, open: 1, idle: 1},
		{name: "自定义", env: map[string]string{"MYSQL_MAX_OPEN_CONNS": "32", "MYSQL_MAX_IDLE_CONNS": "16"}, open: 32, idle: 16},
		{name: "原始基线", env: map[string]string{"MYSQL_MAX_OPEN_CONNS": "0", "MYSQL_MAX_IDLE_CONNS": "2"}, idle: 2},
		{name: "关闭空闲保留", env: map[string]string{"MYSQL_MAX_OPEN_CONNS": "8", "MYSQL_MAX_IDLE_CONNS": "0"}, open: 8},
		{name: "空字符串", env: map[string]string{"MYSQL_MAX_OPEN_CONNS": ""}, errorText: "MYSQL_MAX_OPEN_CONNS"},
		{name: "负数", env: map[string]string{"MYSQL_MAX_IDLE_CONNS": "-1"}, errorText: "MYSQL_MAX_IDLE_CONNS"},
		{name: "非整数", env: map[string]string{"MYSQL_MAX_OPEN_CONNS": "1.5"}, errorText: "MYSQL_MAX_OPEN_CONNS"},
		{name: "溢出", env: map[string]string{"MYSQL_MAX_OPEN_CONNS": "18446744073709551616"}, errorText: "MYSQL_MAX_OPEN_CONNS"},
		{name: "空闲超过最大连接数", env: map[string]string{"MYSQL_MAX_OPEN_CONNS": "4", "MYSQL_MAX_IDLE_CONNS": "5"}, errorText: "不得大于"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, key := range []string{"MYSQL_MAX_OPEN_CONNS", "MYSQL_MAX_IDLE_CONNS"} {
				t.Setenv(key, "")
				if value, ok := tc.env[key]; ok {
					t.Setenv(key, value)
				} else if err := os.Unsetenv(key); err != nil {
					t.Fatal(err)
				}
			}
			cfg, err := Load()
			if tc.errorText != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errorText) {
					t.Fatalf("预期错误包含 %q，实际 %v", tc.errorText, err)
				}
				return
			}
			if err != nil || cfg.MySQLMaxOpenConns != tc.open || cfg.MySQLMaxIdleConns != tc.idle {
				t.Fatalf("预期连接池 %d/%d，实际 %d/%d，错误 %v", tc.open, tc.idle, cfg.MySQLMaxOpenConns, cfg.MySQLMaxIdleConns, err)
			}
		})
	}
}

func TestTrafficConfiguration(t *testing.T) {
	t.Setenv("SEATFLOW_RATE_MODE", "redis")
	t.Setenv("SEATFLOW_RATE_NAMESPACE", "seat-test_1")
	t.Setenv("SEATFLOW_RATE_INSTANCES", "3")
	t.Setenv("SEATFLOW_RATE_CREATE_SHOW", "25:80")
	cfg, err := trafficConfig(true)
	if err != nil || cfg.CreateShow != (traffic.Rule{Rate: 25, Burst: 80}) || cfg.Instances != 3 || cfg.Namespace != "seat-test_1" {
		t.Fatalf("限流配置错误: %+v %v", cfg, err)
	}
	if _, err := trafficConfig(false); err == nil {
		t.Fatal("Redis 模式缺少地址时应拒绝启动")
	}
	t.Setenv("SEATFLOW_RATE_CREATE_SHOW", "1:61")
	if _, err := trafficConfig(true); err == nil {
		t.Fatal("应拒绝补满时间超过 60 秒的规则")
	}
}

func TestDeploymentPool(t *testing.T) {
	t.Setenv("SEATFLOW_DB_TOTAL", "101")
	t.Setenv("SEATFLOW_DB_RESERVED", "20")
	t.Setenv("SEATFLOW_DB_REPLICAS", "2")
	total, perInstance, err := deploymentPool()
	if err != nil || total != 101 || perInstance != 40 {
		t.Fatalf("预期总预算 101，每实例 40: %d/%d %v", total, perInstance, err)
	}
	t.Setenv("SEATFLOW_DB_REPLICAS", "20")
	if _, _, err := deploymentPool(); err == nil {
		t.Fatal("应拒绝无法保留后台槽的配置")
	}
}

func TestNotificationLimits(t *testing.T) {
	for _, k := range []string{"KAFKA_COMMIT_BATCH", "SEATFLOW_NOTIFICATION_SLOTS"} {
		t.Run(k, func(t *testing.T) {
			for _, v := range []string{"0", "17", "bad"} {
				t.Setenv(k, v)
				if _, err := Load(); err == nil || !strings.Contains(err.Error(), k) {
					t.Fatal("未拒绝", k, v, err)
				}
			}
		})
	}
}
