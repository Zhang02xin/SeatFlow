ALTER TABLE venue_seats ADD CONSTRAINT fk_venue_seats_venue
    FOREIGN KEY (venue_id) REFERENCES venues (id);

ALTER TABLE showtimes ADD CONSTRAINT fk_showtimes_event
    FOREIGN KEY (event_id) REFERENCES events (id);

ALTER TABLE showtimes ADD CONSTRAINT fk_showtimes_venue
    FOREIGN KEY (venue_id) REFERENCES venues (id);

ALTER TABLE show_seats ADD CONSTRAINT fk_show_seats_showtime
    FOREIGN KEY (showtime_id, venue_id) REFERENCES showtimes (id, venue_id);

ALTER TABLE show_seats ADD CONSTRAINT fk_show_seats_venue_seat
    FOREIGN KEY (venue_id, seat_id) REFERENCES venue_seats (venue_id, id);

ALTER TABLE orders ADD CONSTRAINT fk_orders_showtime
    FOREIGN KEY (showtime_id) REFERENCES showtimes (id);

ALTER TABLE order_items ADD CONSTRAINT fk_order_items_order
    FOREIGN KEY (showtime_id, order_id) REFERENCES orders (showtime_id, id);

ALTER TABLE order_items ADD CONSTRAINT fk_order_items_show_seat
    FOREIGN KEY (showtime_id, seat_id) REFERENCES show_seats (showtime_id, seat_id);

ALTER TABLE seat_allocations ADD CONSTRAINT fk_seat_allocations_order_item
    FOREIGN KEY (order_id, showtime_id, seat_id) REFERENCES order_items (order_id, showtime_id, seat_id);
