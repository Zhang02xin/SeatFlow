export type ID = string
export type Minor = string
export type SeatStatus = 'AVAILABLE' | 'HELD' | 'SOLD' | 'DISABLED'
export type OrderStatus = 'PENDING_PAYMENT' | 'PAID' | 'CANCELLED' | 'EXPIRED'
export type Event = { id: ID; title: string }
export type Venue = { id: ID; name: string; time_zone: string }
export type Showtime = { id: ID; starts_at: string; status: 'ON_SALE' | 'CLOSED'; venue: Venue }
export type ShowtimeDetail = Showtime & {
  event_id: ID; ends_at: string; sales_open_at: string; sales_close_at: string
  sale_open: boolean; currency: string
}
export type Seat = {
  seat_id: ID; section_code: string; row_code: string; seat_label: string
  segment_no: number; position_in_segment: number; price_minor: Minor; status: SeatStatus; selectable: boolean
}
export type SeatMap = {
  showtime_id: ID; snapshot_at: string; sale_open: boolean; currency: string; seats: Seat[]
}
export type OrderState = { id: ID; status: OrderStatus; expires_at: string; paid_at: string | null; closed_at: string | null }
export type Item = { seat_id: ID; section_code: string; row_code: string; seat_label: string; unit_price_minor: Minor }
export type Order = OrderState & {
  seat_count: number; total_minor: Minor; currency: string; event: Event; venue: Venue; created_at: string
  showtime: { id: ID; starts_at: string; ends_at: string }; items: Item[]
}
export type Reservation = {
  id: ID; showtime_id: ID; status: OrderStatus; seat_count: number; total_minor: Minor
  currency: string; created_at: string; expires_at: string; items: Item[]
}

export interface NotificationPage {
  items: {
    id: ID
    event_id: string
    order_id: ID
    status: 'PAID' | 'CANCELLED' | 'EXPIRED'
    occurred_at: string
  }[]
  next_before_id: ID | null
}

export type Choice = { seats: Seat[]; total_minor: Minor; reason: string; together: boolean }
export type Recommendations = { showtime_id: ID; snapshot_at: string; currency: string; items: Choice[] }
