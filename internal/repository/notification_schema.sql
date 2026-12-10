CREATE TABLE IF NOT EXISTS order_outbox (
    event_id CHAR(26) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    order_id BIGINT UNSIGNED NOT NULL,
    buyer_id BIGINT UNSIGNED NOT NULL,
    showtime_id BIGINT UNSIGNED NOT NULL,
    status VARCHAR(20) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    version SMALLINT UNSIGNED NOT NULL,
    occurred_at DATETIME(6) NOT NULL,
    state VARCHAR(8) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'PENDING',
    available_at DATETIME(6) NOT NULL,
    attempts SMALLINT UNSIGNED NOT NULL DEFAULT 0,
    lease_token CHAR(26) CHARACTER SET ascii COLLATE ascii_bin NULL,
    sent_at DATETIME(6) NULL,
    last_error VARCHAR(100) NULL,
    PRIMARY KEY (event_id),
    UNIQUE KEY uq_order_outbox_terminal (order_id),
    KEY idx_order_outbox_due (state, available_at, event_id),
    KEY idx_order_outbox_sent (state, sent_at),
    CONSTRAINT ck_order_outbox_terminal CHECK (status IN ('PAID','CANCELLED','EXPIRED')),
    CONSTRAINT ck_order_outbox_state CHECK (state IN ('PENDING','LEASED','SENT','FAILED')),
    CONSTRAINT ck_order_outbox_lease CHECK ((state = 'LEASED') = (lease_token IS NOT NULL)),
    CONSTRAINT fk_order_outbox_order FOREIGN KEY (order_id) REFERENCES orders(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE IF NOT EXISTS order_notifications (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    event_id CHAR(26) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    order_id BIGINT UNSIGNED NOT NULL,
    buyer_id BIGINT UNSIGNED NOT NULL,
    status VARCHAR(20) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    occurred_at DATETIME(6) NOT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_order_notifications_event (event_id),
    UNIQUE KEY uq_order_notifications_terminal (order_id),
    KEY idx_order_notifications_buyer (buyer_id, id),
    CONSTRAINT ck_order_notifications_terminal CHECK (status IN ('PAID','CANCELLED','EXPIRED')),
    CONSTRAINT fk_order_notifications_order FOREIGN KEY (order_id) REFERENCES orders(id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;
