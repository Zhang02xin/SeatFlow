-- 仅在已初始化的本地演示库中手动执行。使用遇错即停的 MySQL 客户端。
START TRANSACTION;
SET @seed_now = UTC_TIMESTAMP(6);

INSERT INTO events (id, title, created_at, updated_at)
VALUES (1, '海边音乐会', @seed_now, @seed_now);

INSERT INTO venues (id, name, time_zone, created_at, updated_at)
VALUES (10, '海岸剧场', 'Asia/Shanghai', @seed_now, @seed_now);

INSERT INTO venue_seats (id, venue_id, section_code, row_code, seat_label, segment_no, position_in_segment, created_at)
VALUES (701, 10, 'A', '3', '7', 1, 7, @seed_now),
       (702, 10, 'A', '3', '8', 1, 8, @seed_now),
       (703, 10, 'A', '3', '9', 2, 1, @seed_now);

INSERT INTO showtimes (id, event_id, venue_id, status, starts_at, ends_at, sales_open_at, sales_close_at, currency, created_at, updated_at)
VALUES (101, 1, 10, 'ON_SALE', @seed_now + INTERVAL 1 DAY, @seed_now + INTERVAL 26 HOUR,
        @seed_now - INTERVAL 1 HOUR, @seed_now + INTERVAL 23 HOUR, 'CNY', @seed_now, @seed_now),
       (102, 1, 10, 'ON_SALE', @seed_now + INTERVAL 2 DAY, @seed_now + INTERVAL 50 HOUR,
        @seed_now + INTERVAL 1 HOUR, @seed_now + INTERVAL 47 HOUR, 'CNY', @seed_now, @seed_now);

INSERT INTO show_seats (showtime_id, seat_id, venue_id, sale_enabled, price_minor, created_at, updated_at)
VALUES (101, 701, 10, 1, 18000, @seed_now, @seed_now),
       (101, 702, 10, 1, 18000, @seed_now, @seed_now),
       (101, 703, 10, 0, 18000, @seed_now, @seed_now),
       (102, 701, 10, 1, 22000, @seed_now, @seed_now),
       (102, 702, 10, 1, 22000, @seed_now, @seed_now),
       (102, 703, 10, 1, 22000, @seed_now, @seed_now);

COMMIT;
