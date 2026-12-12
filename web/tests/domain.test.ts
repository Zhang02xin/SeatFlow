import test from 'node:test'
import assert from 'node:assert/strict'
import { clearIntent, countdown, layoutSeats, money, readIntent, saveIntent } from '../src/domain.ts'
import { ApiError, canRetryReservation, errorText } from '../src/api.ts'
import type { Seat } from '../src/types.ts'

test('无符号大金额精确显示，金额无浮点换算', () => {
  assert.match(money('18446744073709551615', 'CNY'), /184,467,440,737,095,516\.15$/)
  assert.match(money('101', 'CNY'), /1\.01$/)
  assert.match(money('101', 'JPY'), /101$/)
})

test('区、排内连续段用最大物理位置对齐并保留缺位', () => {
  const seat = (seat_id: string, row_code: string, segment_no: number, position_in_segment: number): Seat => ({
    seat_id, section_code: 'A', row_code, segment_no, position_in_segment, seat_label: seat_id,
    price_minor: '28000', status: 'AVAILABLE', selectable: true,
  })
  const [group] = layoutSeats([
    seat('5', '01', 2, 3), seat('1', '01', 1, 1), seat('2', '02', 1, 2),
  ])
  assert.deepEqual(group.rows.map(row => row.segments.map(s => [s.number, s.width, s.seats.map(x => x.position_in_segment)])), [
    [[1, 2, [1]], [2, 3, [3]]], [[1, 2, [2]], [2, 3, []]],
  ])
})

test('原请求按购票人和场次隔离，新请求不会被旧回执清理', () => {
  const values = new Map<string, string>()
  const storage = {getItem: (key: string) => values.get(key) ?? null,
    setItem: (key: string, value: string) => { values.set(key, value) },
    removeItem: (key: string) => { values.delete(key) }}
  const original = {buyer:'501',showtime:'18446744073709551615',seats:['18446744073709551614','5'],key:'request-1'}
  saveIntent(storage, original)
  assert.deepEqual(readIntent(storage, original.buyer, original.showtime), original)
  assert.equal(readIntent(storage, '502', original.showtime), null)
  assert.equal(readIntent(storage, '501', '2011'), null)
  saveIntent(storage, {...original, key:'request-2'})
  clearIntent(storage, original)
  assert.equal(readIntent(storage, original.buyer, original.showtime)?.key, 'request-2')
  assert.equal(canRetryReservation(new ApiError(0, 'TIMEOUT', '')), true)
  assert.equal(canRetryReservation(new ApiError(503, 'ORDER_RESULT_UNKNOWN', '')), true)
  assert.equal(canRetryReservation(new ApiError(429, 'RATE_LIMITED', '')), true)
  assert.match(errorText(new ApiError(503, 'ORDER_RESULT_UNKNOWN', '')), /503 · ORDER_RESULT_UNKNOWN/)
  assert.equal(canRetryReservation(new ApiError(409, 'SEAT_UNAVAILABLE', '')), false)
})

test('倒计时在截止时归零', () => {
  const deadline='2026-11-30T12:00:00Z'
  assert.deepEqual(countdown(deadline, Date.parse(deadline)-61_000), {seconds:61,label:'01:01'})
  assert.deepEqual(countdown(deadline, Date.parse(deadline)+1), {seconds:0,label:'00:00'})
})

test('推荐报价随同一建单意图保存，重试仍受价格保护', () => {
  const values = new Map<string, string>()
  const storage = { getItem: (key: string) => values.get(key) ?? null,
    setItem: (key: string, value: string) => { values.set(key, value) },
    removeItem: (key: string) => { values.delete(key) } }
  const intent = { buyer: '501', showtime: '2011', seats: ['11', '12'], key: 'quoted', quote: 'CNY:56000' }
  saveIntent(storage, intent)
  assert.deepEqual(readIntent(storage, intent.buyer, intent.showtime), intent)
  assert.equal(canRetryReservation(new ApiError(409, 'PRICE_CHANGED', '')), false)
})
