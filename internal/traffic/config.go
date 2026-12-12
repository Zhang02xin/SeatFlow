package traffic

import "time"

type Route uint8

const (
	Catalog Route = iota
	SeatMap
	Create
	ReadOrder
	Pay
	Cancel
	Recommend
	routeCount
)

var routeNames = [routeCount]string{"catalog", "seatmap", "create", "order_read", "pay", "cancel", "recommend"}

type lane uint8

const (
	public lane = iota
	create
	readOrder
	action
	laneCount
)

var laneNames = [laneCount]string{"public", "create", "order_read", "action"}
var routeLanes = [routeCount]lane{public, public, create, readOrder, action, action, public}

type Rule struct {
	Rate, Burst int
}

type Config struct {
	Mode, Namespace string
	Instances       int
	Lanes           [laneCount]Rule
	Routes          [routeCount]Rule
	SeatmapShow     Rule
	CreateShow      Rule
	RecommendShow   Rule
}

func DefaultConfig() Config {
	return Config{
		Mode: "local", Namespace: "seatflow", Instances: 2,
		Lanes:       [laneCount]Rule{public: {6000, 800}, action: {3200, 400}},
		Routes:      [routeCount]Rule{{2500, 350}, {4200, 600}, {2200, 300}, {1200, 200}, {1600, 200}, {2300, 300}, {240, 32}},
		SeatmapShow: Rule{3000, 450}, CreateShow: Rule{900, 120}, RecommendShow: Rule{80, 12},
	}
}

// Rules 暴露固定名称供配置层覆盖，不接受运行时业务 ID。
func (c *Config) Rules() map[string]*Rule {
	return map[string]*Rule{
		"PUBLIC": &c.Lanes[public], "ACTIONS": &c.Lanes[action],
		"CATALOG": &c.Routes[Catalog], "SEATMAP": &c.Routes[SeatMap], "CREATE": &c.Routes[Create],
		"ORDER_READ": &c.Routes[ReadOrder], "PAY": &c.Routes[Pay], "CANCEL": &c.Routes[Cancel],
		"RECOMMEND": &c.Routes[Recommend], "RECOMMEND_SHOW": &c.RecommendShow,
		"SEATMAP_SHOW": &c.SeatmapShow, "CREATE_SHOW": &c.CreateShow,
	}
}

func (r Rule) ttlMS() int64 {
	return max(1000, int64((1000*r.Burst+r.Rate-1)/r.Rate))
}

type quota struct {
	key  string
	rule Rule
}

const (
	redisTimeout = 20 * time.Millisecond
	cooldown     = time.Second
)
