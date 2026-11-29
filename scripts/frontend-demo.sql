-- 使用遇错即停的 mysql 客户端，仅向全新的前端演示库写入。
CREATE TEMPORARY TABLE frontend_demo_guard (safe INT NOT NULL CHECK (safe = 1));
INSERT INTO frontend_demo_guard
SELECT DATABASE() REGEXP '^seatflow_frontend_demo(_[a-z0-9]+)?$'
   AND NOT EXISTS (SELECT 1 FROM events)
   AND NOT EXISTS (SELECT 1 FROM venues)
   AND NOT EXISTS (SELECT 1 FROM venue_seats)
   AND NOT EXISTS (SELECT 1 FROM showtimes)
   AND NOT EXISTS (SELECT 1 FROM show_seats)
   AND NOT EXISTS (SELECT 1 FROM orders)
   AND NOT EXISTS (SELECT 1 FROM order_items)
   AND NOT EXISTS (SELECT 1 FROM seat_allocations);
DROP TEMPORARY TABLE frontend_demo_guard;

START TRANSACTION;
SET @demo_now = UTC_TIMESTAMP(6);

INSERT INTO events (id, title, created_at, updated_at)
VALUES (201, '星海来信', @demo_now, @demo_now),
       (202, '午夜列车', @demo_now, @demo_now),
       (203, '深蓝之下', @demo_now, @demo_now),
       (204, '霓虹漫游', @demo_now, @demo_now);

INSERT INTO venues (id, name, time_zone, created_at, updated_at)
VALUES (20, '海岸影城 · 1 号厅', 'Asia/Shanghai', @demo_now, @demo_now);

INSERT INTO venue_seats (id, venue_id, section_code, row_code, seat_label, segment_no, position_in_segment, created_at)
WITH RECURSIVE positions(n) AS (SELECT 0 UNION ALL SELECT n + 1 FROM positions WHERE n < 143)
SELECT 1001 + n, 20, ELT(FLOOR(n / 48) + 1, 'A', 'B', 'C'), LPAD(FLOOR(MOD(n, 48) / 12) + 1, 2, '0'),
       LPAD(MOD(n, 12) + 1, 2, '0'), FLOOR(MOD(n, 12) / 6) + 1, MOD(n, 6) + 1, @demo_now
FROM positions;

INSERT INTO showtimes (id, event_id, venue_id, status, starts_at, ends_at, sales_open_at, sales_close_at, currency, created_at, updated_at)
WITH offsets AS (
  SELECT 2011 id, 201 event_id, 2 day_no UNION ALL SELECT 2012,201,3
  UNION ALL SELECT 2021,202,4 UNION ALL SELECT 2022,202,5
  UNION ALL SELECT 2031,203,6 UNION ALL SELECT 2032,203,7
  UNION ALL SELECT 2041,204,8 UNION ALL SELECT 2042,204,9
)
SELECT id,event_id,20, IF(id=2042,'CLOSED','ON_SALE'),
       TIMESTAMPADD(DAY,day_no,@demo_now), TIMESTAMPADD(HOUR,2,TIMESTAMPADD(DAY,day_no,@demo_now)),
       IF(id=2032,@demo_now + INTERVAL 1 DAY,@demo_now - INTERVAL 1 HOUR),
       TIMESTAMPADD(HOUR,-1,TIMESTAMPADD(DAY,day_no,@demo_now)), 'CNY',@demo_now,@demo_now
FROM offsets;

INSERT INTO show_seats (showtime_id, seat_id, venue_id, sale_enabled, price_minor, created_at, updated_at)
SELECT s.id,p.id,p.venue_id, MOD(p.id-1001,31)<>3,
       CASE p.section_code WHEN 'A' THEN 28000 WHEN 'B' THEN 18000 ELSE 9800 END,
       @demo_now,@demo_now
FROM showtimes s JOIN venue_seats p ON p.venue_id=s.venue_id;

INSERT INTO orders (id, showtime_id, buyer_id, request_key, request_hash, status, seat_count, total_minor,
                    currency, created_at, updated_at, expires_at, paid_at, closed_at)
VALUES (90001,2011,503,'demo-paid',UNHEX(SHA2('demo-paid',256)),'PAID',2,56000,'CNY',
        @demo_now-INTERVAL 2 MINUTE,@demo_now-INTERVAL 1 MINUTE,@demo_now+INTERVAL 3 MINUTE,@demo_now-INTERVAL 1 MINUTE,NULL),
       (90002,2011,502,'demo-held',UNHEX(SHA2('demo-held',256)),'PENDING_PAYMENT',1,28000,'CNY',
        @demo_now,@demo_now,@demo_now+INTERVAL 30 MINUTE,NULL,NULL);

INSERT INTO order_items (order_id,showtime_id,seat_id,section_code_snapshot,row_code_snapshot,seat_label_snapshot,unit_price_minor)
SELECT IF(id=1003,90002,90001),2011,id,section_code,row_code,seat_label,28000
FROM venue_seats WHERE id IN (1001,1002,1003);

INSERT INTO seat_allocations (showtime_id,seat_id,order_id)
SELECT showtime_id,seat_id,order_id FROM order_items WHERE order_id IN (90001,90002);
-- 预置 501 的终态记录，便于演示订单游标分页。历史明细可指向同一物理座位。
INSERT INTO orders (id,showtime_id,buyer_id,request_key,request_hash,status,seat_count,total_minor,
                    currency,created_at,updated_at,expires_at,paid_at,closed_at)
WITH RECURSIVE archive(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM archive WHERE n < 8)
SELECT 90010+n,2012,501,CONCAT('demo-history-',n),UNHEX(SHA2(CONCAT('demo-history-',n),256)),
       IF(MOD(n,2)=0,'EXPIRED','CANCELLED'),1,18000,'CNY',
       TIMESTAMPADD(DAY,-n,@demo_now), TIMESTAMPADD(MINUTE,5,TIMESTAMPADD(DAY,-n,@demo_now)),
       TIMESTAMPADD(MINUTE,5,TIMESTAMPADD(DAY,-n,@demo_now)),NULL,
       TIMESTAMPADD(MINUTE,5,TIMESTAMPADD(DAY,-n,@demo_now))
FROM archive;

INSERT INTO order_items (order_id,showtime_id,seat_id,section_code_snapshot,row_code_snapshot,seat_label_snapshot,unit_price_minor)
SELECT o.id,o.showtime_id,v.id,v.section_code,v.row_code,v.seat_label,18000
FROM orders o CROSS JOIN venue_seats v WHERE o.id BETWEEN 90011 AND 90018 AND v.id=1049;
COMMIT;
