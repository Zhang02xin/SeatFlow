# 原子锁座与订单创建

## 建单顺序

1. 校验座位 ID 并按数值升序排序，生成请求摘要。事务外按购票人和幂等键查已提交订单，命中即按摘要重放或报冲突。
2. 开启 `READ COMMITTED` 事务，按主键共享锁定 `showtimes`。用数据库 UTC 时间构造临时订单并插入，通过联合唯一约束先裁决同键竞争，然后检查场次状态。
3. 按同一场次的座位 ID 升序，对 `show_seats` 逐行执行主键等值的 `FOR SHARE`。检查数据库售卖时间、库存齐全和可售开关。库存共享锁稳定价格及可售开关，同座建单可以同时持有。
4. 普通读 `venue_seats` 获取固定布局下的票面字段，计算金额并检查溢出，按升序批量写入 `order_items` 和 `seat_allocations`。占用的复合外键要求先有对应明细，主键 `(showtime_id, seat_id)` 在插入时裁决同座竞争。
5. 占用写入后重新取库时复核售卖窗口。使用这一时点作为最终 `created_at`，以 `min(created_at + 5 分钟, starts_at)` 为截止，更新订单金额及时间并提交。提交确认后返回 201，重放返回 200。

[Handler](../../internal/handler/order_reservation.go) · [事务与锁定读](../../internal/repository/order_reservation.go) · [建单流程](../../internal/service/order_reservation.go) · [外键](../../internal/repository/schema_constraints.sql)

## 多座竞争与回滚

甲请求 701、703，乙请求 702、703。两笔订单都可以读取 703 的配置。若甲先插入 703 并提交，乙在占用插入阶段得到 1062，整笔事务回滚，乙的临时订单、明细及独有座位 702 均无已提交写入。按座位 ID 升序插入缩小了因同组资源反向写入形成循环等待的可能。唯一键检查、外键及其他索引仍可能参与死锁，1213/1205 在确认回滚后最多尝试三次，受请求预算约束。提交结果未知时按原幂等键核对。 [建单回滚、重试与提交核对](../../internal/service/order_reservation.go) · [同座、部分重叠和写入失败用例](../../tests/integration/order_reservation_test.go)

空闲座位可能没有占用行。两个普通读即便都看到空闲，唯一键检查仍能防止重复插入。释放已经删除但尚未提交时，新建单在占用主键等待，释放提交后可取得该键。临近停售，等待结束后的数据库时间若到达 `sales_close_at`，返回 `SALE_NOT_OPEN` 并回滚。售卖窗口结束前插入冲突返回 `SEAT_UNAVAILABLE`。 [2.8 设计与验收](../milestones/02.8-order-lock-granularity.md)

## 锁定读与读视图

场次及库存的共享锁保护配置到事务结束，运营更新对应行需要等共享锁释放。库存还承担明细外键的父记录角色，InnoDB 校验外键时也会锁父记录。普通读在 `READ COMMITTED` 下逐语句取新的读视图，在 `REPEATABLE READ` 下沿用首次一致性读的快照。占用归属由写入时的唯一性检查决定。 [MySQL 隔离级别](https://dev.mysql.com/doc/refman/8.4/en/innodb-transaction-isolation-levels.html) · [InnoDB SQL 加锁行为](https://dev.mysql.com/doc/refman/8.4/en/innodb-locks-set.html)

## 训练记录

第一轮训练已覆盖多座原子性、复合外键、读视图及按序加锁。2.8 复习时，以配置共享锁、占用主键裁决、占用等待后的时间复核为准。 [幂等与回执](04-idempotency.md) · [事务重试](05-transaction-reliability.md)
