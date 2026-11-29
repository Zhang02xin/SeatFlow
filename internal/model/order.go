package model

import "time"

type Order struct {
	ID          uint64     `gorm:"column:id;type:bigint unsigned;primaryKey;autoIncrement;uniqueIndex:uq_orders_showtime_id,priority:2;index:idx_orders_status_expires,priority:3;index:idx_orders_buyer_created,priority:3"`
	ShowtimeID  uint64     `gorm:"column:showtime_id;type:bigint unsigned;not null;uniqueIndex:uq_orders_showtime_id,priority:1"`
	BuyerID     uint64     `gorm:"column:buyer_id;type:bigint unsigned;not null;uniqueIndex:uq_orders_buyer_request_key,priority:1;index:idx_orders_buyer_created,priority:1"`
	RequestKey  []byte     `gorm:"column:request_key;type:varbinary(64);not null;uniqueIndex:uq_orders_buyer_request_key,priority:2;check:ck_orders_request_key_length,OCTET_LENGTH(request_key) > 0"`
	RequestHash []byte     `gorm:"column:request_hash;type:binary(32);not null"`
	Status      string     `gorm:"column:status;type:varchar(20) COLLATE utf8mb4_0900_bin;not null;index:idx_orders_status_expires,priority:1;check:ck_orders_status,status IN ('PENDING_PAYMENT', 'PAID', 'CANCELLED', 'EXPIRED')"`
	SeatCount   uint32     `gorm:"column:seat_count;type:int unsigned;not null;check:ck_orders_seat_count,seat_count > 0"`
	TotalMinor  uint64     `gorm:"column:total_minor;type:bigint unsigned;not null"`
	Currency    string     `gorm:"column:currency;type:char(3) COLLATE utf8mb4_0900_bin;not null"`
	CreatedAt   time.Time  `gorm:"column:created_at;type:datetime(6);not null;autoCreateTime:false;index:idx_orders_buyer_created,priority:2"`
	UpdatedAt   time.Time  `gorm:"column:updated_at;type:datetime(6);not null;autoUpdateTime:false"`
	ExpiresAt   time.Time  `gorm:"column:expires_at;type:datetime(6);not null;index:idx_orders_status_expires,priority:2;check:ck_orders_expiration,created_at < expires_at"`
	PaidAt      *time.Time `gorm:"column:paid_at;type:datetime(6);default:NULL;check:ck_orders_paid_at,(status = 'PAID' AND paid_at IS NOT NULL) OR (status <> 'PAID' AND paid_at IS NULL)"`
	ClosedAt    *time.Time `gorm:"column:closed_at;type:datetime(6);default:NULL;check:ck_orders_closed_at,(status IN ('CANCELLED', 'EXPIRED') AND closed_at IS NOT NULL) OR (status NOT IN ('CANCELLED', 'EXPIRED') AND closed_at IS NULL)"`
}

func (Order) TableName() string { return "orders" }

type OrderItem struct {
	OrderID             uint64 `gorm:"column:order_id;type:bigint unsigned;primaryKey;autoIncrement:false;uniqueIndex:uq_order_items_order_showtime_seat,priority:1;index:idx_order_items_showtime_order,priority:2;index:idx_order_items_showtime_seat_order,priority:3"`
	ShowtimeID          uint64 `gorm:"column:showtime_id;type:bigint unsigned;not null;uniqueIndex:uq_order_items_order_showtime_seat,priority:2;index:idx_order_items_showtime_order,priority:1;index:idx_order_items_showtime_seat_order,priority:1"`
	SeatID              uint64 `gorm:"column:seat_id;type:bigint unsigned;primaryKey;autoIncrement:false;uniqueIndex:uq_order_items_order_showtime_seat,priority:3;index:idx_order_items_showtime_seat_order,priority:2"`
	SectionCodeSnapshot string `gorm:"column:section_code_snapshot;type:varchar(32) COLLATE utf8mb4_0900_bin;not null"`
	RowCodeSnapshot     string `gorm:"column:row_code_snapshot;type:varchar(32) COLLATE utf8mb4_0900_bin;not null"`
	SeatLabelSnapshot   string `gorm:"column:seat_label_snapshot;type:varchar(32) COLLATE utf8mb4_0900_bin;not null"`
	UnitPriceMinor      uint64 `gorm:"column:unit_price_minor;type:bigint unsigned;not null"`
}

func (OrderItem) TableName() string { return "order_items" }

type SeatAllocation struct {
	ShowtimeID uint64 `gorm:"column:showtime_id;type:bigint unsigned;primaryKey;autoIncrement:false;index:idx_seat_allocations_order_showtime_seat,priority:2"`
	SeatID     uint64 `gorm:"column:seat_id;type:bigint unsigned;primaryKey;autoIncrement:false;index:idx_seat_allocations_order_showtime_seat,priority:3"`
	OrderID    uint64 `gorm:"column:order_id;type:bigint unsigned;not null;index:idx_seat_allocations_order_showtime_seat,priority:1"`
}

func (SeatAllocation) TableName() string { return "seat_allocations" }
