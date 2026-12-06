# SQL 与查询性能

## 座位图的索引访问与排序

座位图按场次 ID 找到 `showtimes`，再关联该场的 `show_seats`。场馆布局、当前占用和占用对应的订单状态由后续 JOIN 取得。最终结果按布局字段和座位 ID 排序。 [座位图 SQL](../../internal/repository/seat_query.go#L35)

仓库已有的 MySQL 执行计划里，场次表别名 `s` 是 `const / PRIMARY`，库存表别名 `ss` 是 `ref / PRIMARY`，三个后续关联是 `eq_ref / PRIMARY`。其中 `ss` 通过 `show_seats` 主键的首列 `showtime_id` 匹配该场的多条库存。计划还显示 `Using temporary; Using filesort`，说明本次计划使用临时表和额外排序。索引访问负责取到目标行，查询的布局顺序涉及 `venue_seats` 的字段，因此这份计划既使用索引，又对结果排序。单看这份计划无法判断排序是否落盘。 [座位图实测计划](../milestones/02.3-acceptance.md#L132) · [库存索引说明](../milestones/02.3-seat-query.md#L101)

### 面试复述

> 我会先看 `type` 和 `key`，确认各表怎么取数据，再看 `Extra` 判断有没有额外排序。SeatFlow 的座位图能按库存主键找到本场座位，布局顺序仍需要额外排序。
