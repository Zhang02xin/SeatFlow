//go:build integration

package integration

import (
	"reflect"
	"strings"
	"testing"

	"gorm.io/gorm"
)

var tables = []string{"events", "venues", "venue_seats", "showtimes", "show_seats", "orders", "order_items", "seat_allocations"}

func assertEqual[T any](t *testing.T, label string, expected, actual T) {
	t.Helper()
	if !reflect.DeepEqual(expected, actual) {
		t.Errorf("%s\n期望: %v\n实际: %v", label, expected, actual)
	}
}

func checkTableCount(t *testing.T, db *gorm.DB, expected int) {
	t.Helper()
	var count int
	requireOK(t, db.Raw("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE()").Scan(&count).Error)
	assertEqual(t, "表数量", expected, count)
}

func checkEmptyTables(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, table := range tables {
		var count int64
		requireOK(t, db.Table(table).Count(&count).Error)
		assertEqual(t, table+" 的初始行数", int64(0), count)
	}
}

func schemaDDL(t *testing.T, db *gorm.DB) map[string]string {
	t.Helper()
	schema := make(map[string]string)
	for _, table := range tables {
		var name, ddl string
		requireOK(t, db.Raw("SHOW CREATE TABLE "+table).Row().Scan(&name, &ddl))
		schema[name] = ddl
	}
	return schema
}

func checkMetadata(t *testing.T, db *gorm.DB) {
	t.Helper()
	var settings string
	requireOK(t, db.Raw(`SELECT CONCAT(@@SESSION.foreign_key_checks, ':', @@SESSION.time_zone, ':',
		FIND_IN_SET('STRICT_TRANS_TABLES', @@SESSION.sql_mode) > 0
		OR FIND_IN_SET('STRICT_ALL_TABLES', @@SESSION.sql_mode) > 0)`).Scan(&settings).Error)
	assertEqual(t, "外键检查、UTC 会话时区和严格模式", "1:+00:00:1", settings)

	var engines int
	requireOK(t, db.Raw(`SELECT COUNT(*) FROM information_schema.tables
		WHERE table_schema=DATABASE() AND engine='InnoDB' AND table_collation='utf8mb4_0900_ai_ci'`).Scan(&engines).Error)
	assertEqual(t, "InnoDB 与表排序规则", 8, engines)
	checkColumnMetadata(t, db)

	var indexes []string
	requireOK(t, db.Raw(`SELECT CONCAT(table_name, ':', IF(index_name='PRIMARY','pk',IF(non_unique=0,'uq','idx')), ':',
		GROUP_CONCAT(column_name ORDER BY seq_in_index SEPARATOR ','))
		FROM information_schema.statistics WHERE table_schema=DATABASE()
		GROUP BY table_name, index_name, non_unique`).Scan(&indexes).Error)
	assertSet(t, "全部主键、唯一键和普通索引", `
		events:pk:id
		venues:pk:id
		venue_seats:pk:id venue_seats:uq:venue_id,id venue_seats:uq:venue_id,section_code,row_code,seat_label
		venue_seats:uq:venue_id,section_code,row_code,segment_no,position_in_segment
		showtimes:pk:id showtimes:uq:id,venue_id showtimes:idx:event_id,starts_at,id showtimes:idx:venue_id,starts_at,id
		show_seats:pk:showtime_id,seat_id show_seats:idx:showtime_id,venue_id show_seats:idx:venue_id,seat_id
		orders:pk:id orders:uq:showtime_id,id orders:uq:buyer_id,request_key orders:idx:status,expires_at,id orders:idx:buyer_id,created_at,id
		order_items:pk:order_id,seat_id order_items:uq:order_id,showtime_id,seat_id order_items:idx:showtime_id,order_id
		order_items:idx:showtime_id,seat_id,order_id
		seat_allocations:pk:showtime_id,seat_id seat_allocations:idx:order_id,showtime_id,seat_id
	`, indexes)

	var foreignKeys []string
	requireOK(t, db.Raw(`SELECT CONCAT(k.table_name, ':',
		GROUP_CONCAT(k.column_name ORDER BY k.ordinal_position SEPARATOR ','), '->', k.referenced_table_name, ':',
		GROUP_CONCAT(k.referenced_column_name ORDER BY k.ordinal_position SEPARATOR ','))
		FROM information_schema.key_column_usage k JOIN information_schema.referential_constraints r
		  ON r.constraint_schema=k.constraint_schema AND r.constraint_name=k.constraint_name
		WHERE k.table_schema=DATABASE() AND k.referenced_table_schema=DATABASE()
		  AND r.update_rule IN ('RESTRICT','NO ACTION') AND r.delete_rule IN ('RESTRICT','NO ACTION')
		GROUP BY k.table_name, k.constraint_name, k.referenced_table_name`).Scan(&foreignKeys).Error)
	assertSet(t, "全部外键及引用列顺序", `
		venue_seats:venue_id->venues:id
		showtimes:event_id->events:id showtimes:venue_id->venues:id
		show_seats:showtime_id,venue_id->showtimes:id,venue_id show_seats:venue_id,seat_id->venue_seats:venue_id,id
		orders:showtime_id->showtimes:id
		order_items:showtime_id,order_id->orders:showtime_id,id order_items:showtime_id,seat_id->show_seats:showtime_id,seat_id
		seat_allocations:order_id,showtime_id,seat_id->order_items:order_id,showtime_id,seat_id
	`, foreignKeys)

	var checks []string
	requireOK(t, db.Raw(`SELECT constraint_name FROM information_schema.table_constraints
		WHERE constraint_schema=DATABASE() AND constraint_type='CHECK' AND enforced='YES'`).Scan(&checks).Error)
	assertSet(t, "全部启用的 CHECK", `
		ck_venue_seats_segment ck_venue_seats_position ck_showtimes_status ck_showtimes_schedule ck_show_seats_sale_enabled
		ck_orders_status ck_orders_expiration ck_orders_seat_count ck_orders_request_key_length ck_orders_paid_at ck_orders_closed_at
	`, checks)
}

func checkColumnMetadata(t *testing.T, db *gorm.DB) {
	t.Helper()
	var columns []struct {
		TableName     string
		ColumnName    string
		ColumnType    string
		IsNullable    string
		ColumnDefault *string
		CollationName *string
		Extra         string
	}
	requireOK(t, db.Raw(`SELECT table_name, column_name, column_type, is_nullable, column_default, collation_name, extra
		FROM information_schema.columns WHERE table_schema=DATABASE() ORDER BY table_name, ordinal_position`).Scan(&columns).Error)
	colTypes := map[string]string{
		"id": "bigint unsigned", "event_id": "bigint unsigned", "venue_id": "bigint unsigned", "showtime_id": "bigint unsigned",
		"seat_id": "bigint unsigned", "order_id": "bigint unsigned", "buyer_id": "bigint unsigned", "title": "varchar(200)",
		"name": "varchar(200)", "time_zone": "varchar(64)", "section_code": "varchar(32)", "row_code": "varchar(32)", "seat_label": "varchar(32)",
		"section_code_snapshot": "varchar(32)", "row_code_snapshot": "varchar(32)", "seat_label_snapshot": "varchar(32)",
		"segment_no": "int unsigned", "position_in_segment": "int unsigned", "seat_count": "int unsigned",
		"status": "varchar(20)", "sale_enabled": "tinyint(1)", "price_minor": "bigint unsigned", "total_minor": "bigint unsigned",
		"unit_price_minor": "bigint unsigned", "currency": "char(3)", "request_key": "varbinary(64)", "request_hash": "binary(32)",
		"created_at": "datetime(6)", "updated_at": "datetime(6)", "starts_at": "datetime(6)", "ends_at": "datetime(6)",
		"sales_open_at": "datetime(6)", "sales_close_at": "datetime(6)", "expires_at": "datetime(6)", "paid_at": "datetime(6)", "closed_at": "datetime(6)",
	}
	actual := make(map[string]string)
	for _, col := range columns {
		key := col.TableName + "." + col.ColumnName
		actual[col.TableName] = strings.TrimSpace(actual[col.TableName] + " " + col.ColumnName)
		assertEqual(t, key+" 类型", colTypes[col.ColumnName], col.ColumnType)
		nullable := "NO"
		if col.ColumnName == "paid_at" || col.ColumnName == "closed_at" {
			nullable = "YES"
		}
		assertEqual(t, key+" 可空性", nullable, col.IsNullable)
		assertEqual(t, key+" 默认值", (*string)(nil), col.ColumnDefault)
		extra := ""
		if col.ColumnName == "id" {
			extra = "auto_increment"
		}
		assertEqual(t, key+" 生成策略", extra, col.Extra)
		var collation *string
		if strings.HasPrefix(col.ColumnType, "char(") || strings.HasPrefix(col.ColumnType, "varchar(") {
			rule := "utf8mb4_0900_bin"
			if col.ColumnName == "title" || col.ColumnName == "name" {
				rule = "utf8mb4_0900_ai_ci"
			}
			collation = &rule
		}
		assertEqual(t, key+" 排序规则", collation, col.CollationName)
	}
	assertEqual(t, "列总数", 59, len(columns))
	assertEqual(t, "逐表列名和顺序", map[string]string{
		"events":           "id title created_at updated_at",
		"venues":           "id name time_zone created_at updated_at",
		"venue_seats":      "id venue_id section_code row_code seat_label segment_no position_in_segment created_at",
		"showtimes":        "id event_id venue_id status starts_at ends_at sales_open_at sales_close_at currency created_at updated_at",
		"show_seats":       "showtime_id seat_id venue_id sale_enabled price_minor created_at updated_at",
		"orders":           "id showtime_id buyer_id request_key request_hash status seat_count total_minor currency created_at updated_at expires_at paid_at closed_at",
		"order_items":      "order_id showtime_id seat_id section_code_snapshot row_code_snapshot seat_label_snapshot unit_price_minor",
		"seat_allocations": "showtime_id seat_id order_id",
	}, actual)
}

func assertSet(t *testing.T, label, expected string, values []string) {
	t.Helper()
	want := strings.Fields(expected)
	assertEqual(t, label+"的数量", len(want), len(values))
	actual := make(map[string]bool)
	for _, value := range values {
		actual[value] = true
	}
	for _, value := range want {
		if !actual[value] {
			t.Errorf("%s缺少 %s，实际 %v", label, value, values)
		}
	}
}
