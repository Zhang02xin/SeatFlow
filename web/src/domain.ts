import type { ID, OrderStatus, Seat, SeatStatus } from './types.ts'

export const seatStatus: Record<SeatStatus, string> = {
  AVAILABLE: '可选', HELD: '已预留', SOLD: '已售', DISABLED: '停用',
}
export const orderStatus: Record<OrderStatus, string> = {
  PENDING_PAYMENT: '待支付', PAID: '已支付', CANCELLED: '已取消', EXPIRED: '已过期',
}
export const buyerOptions = ['501', '502', '503'] as const

export function money(minor: string, currency: string) {
  const formatter = new Intl.NumberFormat('zh-CN', { style: 'currency', currency })
  const decimals = formatter.resolvedOptions().maximumFractionDigits ?? 2
  const factor = 10n ** BigInt(decimals)
  const amount = BigInt(minor)
  const fraction = (amount % factor).toString().padStart(decimals, '0')
  return formatter.formatToParts(amount / factor).map(part => part.type === 'fraction' ? fraction : part.value).join('')
}
export function dateTime(value: string, zone: string) {
  return new Intl.DateTimeFormat('zh-CN', {
    timeZone: zone, year: 'numeric', month: 'short', day: 'numeric', weekday: 'short', hour: '2-digit', minute: '2-digit',
    hourCycle: 'h23',
  }).format(new Date(value))
}
export function seatLabel(seat: { section_code: string; row_code: string; seat_label: string }) {
  return seat.section_code + ' 区 ' + seat.row_code + ' 排 ' + seat.seat_label + ' 座'
}
export type PendingReservation = { buyer: ID; showtime: ID; seats: ID[]; key: string; quote?: string }
function intentKey(buyer: ID, showtime: ID) { return 'seatflow:reservation:' + buyer + ':' + showtime }
type IntentStorage = Pick<Storage, 'getItem' | 'setItem' | 'removeItem'>
export function readIntent(storage: IntentStorage, buyer: ID, showtime: ID): PendingReservation | null {
  const raw = storage.getItem(intentKey(buyer, showtime))
  if (!raw) return null
  try {
    const data = JSON.parse(raw) as PendingReservation
    if (data?.buyer === buyer && data.showtime === showtime && /^[A-Za-z0-9_-]{1,64}$/.test(data.key) &&
      (data.quote === undefined || (typeof data.quote === 'string' && /^[A-Z]{3}:[0-9]{1,20}$/.test(data.quote))) &&
      Array.isArray(data.seats) && data.seats.length >= 1 && data.seats.length <= 8 &&
      new Set(data.seats).size === data.seats.length &&
      data.seats.every(id => typeof id === 'string' && /^[1-9][0-9]{0,19}$/.test(id))) return data
  } catch { /* 不完整的旧缓存不能用于重发。 */ }
  storage.removeItem(intentKey(buyer, showtime))
  return null
}
export function saveIntent(storage: IntentStorage, pending: PendingReservation) {
  storage.setItem(intentKey(pending.buyer, pending.showtime), JSON.stringify(pending))
}
export function clearIntent(storage: IntentStorage, pending: PendingReservation) {
  if (readIntent(storage, pending.buyer, pending.showtime)?.key === pending.key) {
    storage.removeItem(intentKey(pending.buyer, pending.showtime))
  }
}
export function countdown(expiresAt: string, now: number) {
  const seconds = Math.max(0, Math.ceil((Date.parse(expiresAt) - now) / 1000))
  return { seconds, label: String(Math.floor(seconds / 60)).padStart(2, '0') + ':' + String(seconds % 60).padStart(2, '0') }
}

export function layoutSeats(seats: Seat[]) {
  const groups = new Map<string, { rows: Map<string, Map<number, Seat[]>>; widths: Map<number, number> }>()
  for (const seat of seats) {
    if (!groups.has(seat.section_code)) groups.set(seat.section_code, { rows: new Map(), widths: new Map() })
    const group = groups.get(seat.section_code)!
    if (!group.rows.has(seat.row_code)) group.rows.set(seat.row_code, new Map())
    const row = group.rows.get(seat.row_code)!
    if (!row.has(seat.segment_no)) row.set(seat.segment_no, [])
    row.get(seat.segment_no)!.push(seat)
    group.widths.set(seat.segment_no, Math.max(group.widths.get(seat.segment_no) ?? 0, seat.position_in_segment))
  }
  return Array.from(groups, ([code, group]) => {
    const segments = [...group.widths.entries()].sort(([a], [b]) => a - b)
    return {
      code, rows: Array.from(group.rows, ([code, row]) => ({
        code, segments: segments.map(([number, width]) => ({
          number, width, seats: (row.get(number) ?? []).sort((a, b) => a.position_in_segment - b.position_in_segment),
        })),
      })),
    }
  })
}
