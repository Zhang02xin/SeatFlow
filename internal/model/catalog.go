package model

import "time"

type Event struct {
	ID        uint64    `gorm:"column:id;type:bigint unsigned;primaryKey;autoIncrement"`
	Title     string    `gorm:"column:title;type:varchar(200);not null"`
	CreatedAt time.Time `gorm:"column:created_at;type:datetime(6);not null;autoCreateTime:false"`
	UpdatedAt time.Time `gorm:"column:updated_at;type:datetime(6);not null;autoUpdateTime:false"`
}

func (Event) TableName() string { return "events" }

type Venue struct {
	ID        uint64    `gorm:"column:id;type:bigint unsigned;primaryKey;autoIncrement"`
	Name      string    `gorm:"column:name;type:varchar(200);not null"`
	TimeZone  string    `gorm:"column:time_zone;type:varchar(64) COLLATE utf8mb4_0900_bin;not null"`
	CreatedAt time.Time `gorm:"column:created_at;type:datetime(6);not null;autoCreateTime:false"`
	UpdatedAt time.Time `gorm:"column:updated_at;type:datetime(6);not null;autoUpdateTime:false"`
}

func (Venue) TableName() string { return "venues" }

type VenueSeat struct {
	ID                uint64    `gorm:"column:id;type:bigint unsigned;primaryKey;autoIncrement;uniqueIndex:uq_venue_seats_venue_id,priority:2"`
	VenueID           uint64    `gorm:"column:venue_id;type:bigint unsigned;not null;uniqueIndex:uq_venue_seats_venue_id,priority:1;uniqueIndex:uq_venue_seats_label,priority:1;uniqueIndex:uq_venue_seats_position,priority:1"`
	SectionCode       string    `gorm:"column:section_code;type:varchar(32) COLLATE utf8mb4_0900_bin;not null;uniqueIndex:uq_venue_seats_label,priority:2;uniqueIndex:uq_venue_seats_position,priority:2"`
	RowCode           string    `gorm:"column:row_code;type:varchar(32) COLLATE utf8mb4_0900_bin;not null;uniqueIndex:uq_venue_seats_label,priority:3;uniqueIndex:uq_venue_seats_position,priority:3"`
	SeatLabel         string    `gorm:"column:seat_label;type:varchar(32) COLLATE utf8mb4_0900_bin;not null;uniqueIndex:uq_venue_seats_label,priority:4"`
	SegmentNo         uint32    `gorm:"column:segment_no;type:int unsigned;not null;uniqueIndex:uq_venue_seats_position,priority:4;check:ck_venue_seats_segment,segment_no > 0"`
	PositionInSegment uint32    `gorm:"column:position_in_segment;type:int unsigned;not null;uniqueIndex:uq_venue_seats_position,priority:5;check:ck_venue_seats_position,position_in_segment > 0"`
	CreatedAt         time.Time `gorm:"column:created_at;type:datetime(6);not null;autoCreateTime:false"`
}

func (VenueSeat) TableName() string { return "venue_seats" }

type Showtime struct {
	ID           uint64    `gorm:"column:id;type:bigint unsigned;primaryKey;autoIncrement;uniqueIndex:uq_showtimes_id_venue,priority:1;index:idx_showtimes_event_starts,priority:3;index:idx_showtimes_venue_starts,priority:3"`
	EventID      uint64    `gorm:"column:event_id;type:bigint unsigned;not null;index:idx_showtimes_event_starts,priority:1"`
	VenueID      uint64    `gorm:"column:venue_id;type:bigint unsigned;not null;uniqueIndex:uq_showtimes_id_venue,priority:2;index:idx_showtimes_venue_starts,priority:1"`
	Status       string    `gorm:"column:status;type:varchar(20) COLLATE utf8mb4_0900_bin;not null;check:ck_showtimes_status,status IN ('DRAFT', 'ON_SALE', 'CLOSED')"`
	StartsAt     time.Time `gorm:"column:starts_at;type:datetime(6);not null;index:idx_showtimes_event_starts,priority:2;index:idx_showtimes_venue_starts,priority:2"`
	EndsAt       time.Time `gorm:"column:ends_at;type:datetime(6);not null"`
	SalesOpenAt  time.Time `gorm:"column:sales_open_at;type:datetime(6);not null;check:ck_showtimes_schedule,sales_open_at < sales_close_at AND sales_close_at <= starts_at AND starts_at < ends_at"`
	SalesCloseAt time.Time `gorm:"column:sales_close_at;type:datetime(6);not null"`
	Currency     string    `gorm:"column:currency;type:char(3) COLLATE utf8mb4_0900_bin;not null"`
	CreatedAt    time.Time `gorm:"column:created_at;type:datetime(6);not null;autoCreateTime:false"`
	UpdatedAt    time.Time `gorm:"column:updated_at;type:datetime(6);not null;autoUpdateTime:false"`
}

func (Showtime) TableName() string { return "showtimes" }

type ShowSeat struct {
	ShowtimeID  uint64    `gorm:"column:showtime_id;type:bigint unsigned;primaryKey;autoIncrement:false;index:idx_show_seats_showtime_venue,priority:1"`
	SeatID      uint64    `gorm:"column:seat_id;type:bigint unsigned;primaryKey;autoIncrement:false;index:idx_show_seats_venue_seat,priority:2"`
	VenueID     uint64    `gorm:"column:venue_id;type:bigint unsigned;not null;index:idx_show_seats_showtime_venue,priority:2;index:idx_show_seats_venue_seat,priority:1"`
	SaleEnabled bool      `gorm:"column:sale_enabled;type:boolean;not null;check:ck_show_seats_sale_enabled,sale_enabled IN (0, 1)"`
	PriceMinor  uint64    `gorm:"column:price_minor;type:bigint unsigned;not null"`
	CreatedAt   time.Time `gorm:"column:created_at;type:datetime(6);not null;autoCreateTime:false"`
	UpdatedAt   time.Time `gorm:"column:updated_at;type:datetime(6);not null;autoUpdateTime:false"`
}

func (ShowSeat) TableName() string { return "show_seats" }
