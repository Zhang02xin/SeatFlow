# 数据库设计

## 八张核心表与两条读取路径

| 表 | 每一行表示什么 |
| --- | --- |
| `events` | 一项演出或影片，供多个场次引用 |
| `venues` | 一个场馆，保存名称和时区 |
| `venue_seats` | 场馆的一张物理座位，保存票面编号和几何位置 |
| `showtimes` | 演出在具体场馆与时间的一场安排，保存售卖条件和币种 |
| `show_seats` | 一张物理座位加入某场后的库存，保存当前标价与可售开关 |
| `orders` | 一笔订单，保存购票人、状态、金额、时间和幂等信息 |
| `order_items` | 一张订单座位的标签和单价快照，保留历史 |
| `seat_allocations` | 某场某座当前归属的订单 |

座位图以场次和库存为入口，连读物理布局、占用与订单状态，取 `show_seats.price_minor` 作为当前标价。订单详情按购票人和订单 ID 读取订单，再关联场次、演出、场馆并读取 `order_items.unit_price_minor` 作为历史单价。例如甲以 98 元建单后取消，随后该库存调到 180 元，甲的订单详情仍显示 98 元。乙的座位图显示 180 元；当库存启用、无占用且场次处于售卖窗口时，乙可以选择。 [座位图 SQL](../../internal/repository/seat_query.go#L35) · [订单详情及明细 SQL](../../internal/repository/order_lifecycle.go#L55) · [改价后的历史快照断言](../../tests/integration/constraints_test.go#L83)

## 物理座位与场次库存

`venue_seats` 的一行代表场地内的一张实体座位，保存票面编号和布局。`show_seats` 的一行代表某场可以独立管理的库存座位，使用 `(showtime_id, seat_id)` 作为主键，保存场次内的价格 `price_minor` 和售卖开关 `sale_enabled`。不同场次可以复用同一个物理座位 ID，并拥有各自的库存行。 [物理座位 Model](../../internal/model/catalog.go#L24) · [场次库存 Model](../../internal/model/catalog.go#L53)

只停用晚场的一张座位时，数据模型将这个变化表达在晚场对应的 `show_seats.sale_enabled`。若在共用的物理座位上设置统一的停用开关，并由各场共同读取，下午场也会受影响。拆表可以复用布局和独立定价，座位图通过关联查询组装这些字段。 [数据库设计](../milestones/02.1-database-design.md#show_seats-场次库存) · [座位图 SQL](../../internal/repository/seat_query.go#L35)

当前占用也按 `(showtime_id, seat_id)` 查找。同一个物理座位 ID 在不同场次可以有独立的占用记录。真实 MySQL 集成用例检查多个场次的独立价格与座位状态。本轮阅读用例，未执行测试。 [占用主键](../../internal/model/order.go#L36) · [查询断言](../../tests/integration/seat_query_test.go#L258)

下午场已售的占用只匹配下午场库存。查询晚场时，座位图先以晚场 ID 取库存，再用库存的场次与座位共同匹配占用。晚场在无占用、库存启用且售卖窗口内时返回 `AVAILABLE` 和 `selectable: true`。 [占用连接条件](../../internal/repository/seat_query.go#L40) · [状态和可选性](../../internal/service/seat_query.go#L164)

### 面试复述

> 同一张椅子只有一份物理布局，但可以作为多个场次的库存。SeatFlow 用物理座位 ID 表示椅子，用场次 ID 加座位 ID 表示某场的库存。这让多个场次复用布局，并分别设置价格、售卖开关和座位归属。

## 订单历史与当前占用

`order_items` 以 `(order_id, seat_id)` 为主键，保存建单时的座位标签和价格快照。`seat_allocations` 以 `(showtime_id, seat_id)` 为主键，用 `order_id` 表示现有归属。复合外键要求这条占用指向同订单、同场次、同座位的真实明细。 [Model](../../internal/model/order.go#L24) · [外键](../../internal/repository/schema_constraints.sql#L25)

甲取消后，历史里仍保留甲的明细，当前占用已删除。乙重新预订时，可以写入新订单明细，并让相同场次座位的当前占用改为指向乙。若在历史明细上添加无条件的 `UNIQUE(showtime_id, seat_id)`，甲的明细仍会占用唯一键，乙写入会冲突。这个唯一键限制的是历史记录总数。当前设计将同一时刻的唯一性约束放在占用表。 [释放 SQL](../../internal/repository/order_lifecycle.go#L99) · [分表 ADR](../decisions/0002-seat-allocation-and-history.md)

独立占用表增加建单写入与释放删除，状态变更与占用应保持同一事务。集成用例对照验证同一场次座位能够拥有两份不同订单的历史明细，但第二条当前占用会被拒绝。本轮核对测试代码，未执行测试。 [约束断言](../../tests/integration/constraints_test.go#L185)

### 面试复述

> 历史允许同一场次座位多次被预订，当前归属同时只能有一份。SeatFlow 把历史快照放在订单明细里，把占用的唯一性放在以场次和座位为主键的占用表上。取消时删占用、留明细，所以既能重新卖，也能追溯旧订单。

## 用复合外键约束库存的场地归属

`show_seats` 保存一份 `venue_id`，供两条复合外键共同校验。第一条 `(showtime_id, venue_id) → showtimes(id, venue_id)` 要求库存场地等于场次场地。第二条 `(venue_id, seat_id) → venue_seats(venue_id, id)` 要求库存场地也等于物理座位场地。这两个父键均在 Model 中显式声明为唯一键。库存主键 `(showtime_id, seat_id)` 约束的是一场一座一条库存。 [外键 SQL](../../internal/repository/schema_constraints.sql#L10) · [Model 唯一键](../../internal/model/catalog.go#L24)

若场次 101 属于场馆 10，物理座位 701 属于场馆 20，填场馆 10 时座位侧的复合外键失败，填场馆 20 时场次侧的复合外键失败。分别验证两个 ID 存在，只能确认引用目标各自存在。共享的 `venue_id` 让数据库能验证它们彼此相容。集成测试分别构造了两种跨场地写入，代码断言 MySQL 拒绝。本轮未重跑。 [约束测试](../../tests/integration/constraints_test.go#L128)

### 面试复述

> 库存同时引用场次和物理座位，它们必须属于同一场馆。SeatFlow 把同一份场馆 ID 放进两条复合外键，分别对照场次和座位的归属。跨馆时没有一个场馆 ID 能同时满足两条外键。

## 串联：取消后重新预订

库存通过两条复合外键确认座位和场次属于同一场地。座位图 Repository 从场次库存关联物理布局、当前占用及对应订单。Service 判断可选性时，除了占用和关联订单，还要看库存的 `sale_enabled` 与场次售卖窗口。 [查询 SQL](../../internal/repository/seat_query.go#L35) · [可选性规则](../../internal/service/seat_query.go#L164)

甲建单时产生订单、明细及占用，取消后订单成为 `CANCELLED`，占用移除。若场次仍可售且库存启用，乙可以重新预订。乙成功建单后，两个订单和各自的历史明细均保留，座位的唯一当前占用指向乙。两次建单分别原子写入三表，中间的取消原子更新订单并删除占用。 [建单写入](../../internal/service/order_reservation.go#L272) · [取消写入](../../internal/repository/order_lifecycle.go#L99)

## 占用必须关联到确切的订单明细

`seat_allocations` 的复合外键 `(order_id, showtime_id, seat_id)` 要求三列共同匹配 `order_items` 的同一行，引用的父键由 Model 上的联合唯一索引定义。例如订单 9001 在场次 101 只订了 701。即使 702 确实在本场库存、当前也无占用，数据库仍会拒绝把 702 指给 9001，因为缺少 `(9001, 101, 702)` 的明细。 [复合外键](../../internal/repository/schema_constraints.sql#L25) · [父表唯一键](../../internal/model/order.go#L24)

占用主键负责同一场次座位当前至多一条占用。复合外键负责这条占用指向正确的订单座位明细。现有约束集成用例分别断言缺少明细返回 MySQL 1452，已有明细但当前占用重复返回 1062。本轮复核断言，未执行测试。 [约束用例](../../tests/integration/constraints_test.go#L201)

## 数据库约束与业务事务各保证什么

外键验证已有占用能找到对应明细，反方向的完整性由业务事务维护。待支付订单的全部座位都应有相应占用。建单校验两批写入行数，状态迁移复核订单明细数量及其与当前占用的集合相等性。取消和到期核对删除行数与状态更新行数，再一起提交。 [建单写入](../../internal/service/order_reservation.go#L278) · [状态迁移](../../internal/service/order_lifecycle.go#L133)

若绕过 Service 把订单改为 `CANCELLED` 并填写关闭时间，却留下原占用与明细，订单行内的 `CHECK` 和占用到明细的外键仍可满足。此时 Service 的座位图状态推导进入有占用分支。该分支接受 `PAID` 或 `PENDING_PAYMENT`，遇到 `CANCELLED` 返回数据异常，整个请求映射为 `500 INTERNAL_ERROR`。现有 MySQL 集成用例直接构造了这种数据并断言响应，本轮仅复核断言。 [状态和关闭时间约束](../../internal/model/order.go#L11) · [状态推导](../../internal/service/seat_query.go#L181) · [HTTP 错误映射](../../internal/handler/seat_query.go#L93) · [集成用例](../../tests/integration/seat_query_test.go#L273)

反过来，若待支付订单的一条占用被移除，座位图从库存左连接占用，再经占用关联订单。查询路径没有读取 `order_items`。只要座位启用且场次开售，缺少占用的座位就会被显示为可选。该反向场景是源码推演。状态迁移则会主动对比该订单的明细和占用集合，发现缺失会报错。 [座位图查询](../../internal/repository/seat_query.go#L35) · [可选性](../../internal/service/seat_query.go#L164) · [集合核对](../../internal/service/order_lifecycle.go#L161)

### 面试复述

> 数据库主键保证占用唯一，外键保证每条占用有合法明细。订单状态、明细数量和全部座位的占用要在业务事务里共同维护。如果取消后错误地残留占用，座位图会把它视为数据异常并返回 500。

## 专题完整性复核

- 已核对八表职责、座位图与订单详情的数据来源、主键和联合唯一键的用途、场地与订单关系的复合外键，以及为何分别保存库存、历史和当前占用。 [目录 Model](../../internal/model/catalog.go#L5) · [订单 Model](../../internal/model/order.go#L5) · [完整外键](../../internal/repository/schema_constraints.sql#L1)
- 已用取消后重订、改价、跨场馆、占用缺明细和两种状态错配做推演，覆盖事务的跨表责任、异常响应和可直接复述的设计取舍。建单与转态的行锁、并发等待和失败回滚由相应事务专题展开。 [建单锁与事务](../../internal/repository/order_reservation.go#L46) · [转态事务](../../internal/service/order_lifecycle.go#L118)
- SQL、引用和测试断言已核对。当前记录属于源码和测试覆盖分析，本轮未运行测试。
