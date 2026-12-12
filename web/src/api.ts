import type { Event, ID, NotificationPage, Order, OrderState, Reservation, Recommendations, SeatMap, Showtime, ShowtimeDetail } from './types'

export class ApiError extends Error {
  readonly status: number
  readonly code: string

  constructor(status: number, code: string, message: string) {
    super(message)
    this.status = status
    this.code = code
  }
}

const hints: Record<string, string> = {
  PRICE_CHANGED: '票价已变化，请重新推荐或手动选座。',
  SEAT_UNAVAILABLE: '部分座位已被占用或停用，已请求刷新座位图。请重新选座。',
  SALE_NOT_OPEN: '当前场次暂不可售，请查看其它场次。',
  ORDER_EXPIRED: '订单已达到支付截止时间，已请求刷新订单状态。',
  ORDER_STATE_CONFLICT: '订单状态已变化，已请求刷新订单。',
  ORDER_RESULT_UNKNOWN: '服务暂时无法确认结果，请重试原请求或刷新订单。',
  RESERVATION_RETRY: '服务暂时繁忙，请重试原请求。',
  ORDER_TRANSITION_RETRY: '服务暂时繁忙，请稍后重试同一操作。',
  RATE_LIMITED: '请求过于频繁，请稍后重试同一操作。',
  DATABASE_OVERLOADED: '服务暂时繁忙，请稍后重试同一操作。',
  DATABASE_UNAVAILABLE: '数据库暂时不可用，请稍后刷新。',
  IDEMPOTENCY_CONFLICT: '请求键与之前的订单内容冲突，请确认选座后重新提交。',
}

export function errorText(error: unknown) {
  if (error instanceof ApiError) {
    return (hints[error.code] ?? error.message) + (error.status ? '（' + error.status + ' · ' + error.code + '）' : '')
  }
  return '操作未完成，请重试。'
}

export function canRetryReservation(error: unknown) {
  return !(error instanceof ApiError) || error.status === 0 || error.status === 429 || error.status >= 500
}

type Request = { buyer?: ID; method?: 'POST'; body?: object; key?: string; quote?: string; signal?: AbortSignal; fresh?: boolean }
async function request<T>(path: string, options: Request = {}): Promise<T> {
  const timer = AbortSignal.timeout(8000)
  const signal = options.signal ? AbortSignal.any([options.signal, timer]) : timer
  let response: Response
  try {
    response = await fetch('/api/v1' + path, {
      method: options.method ?? 'GET', cache: 'no-store', signal,
      headers: {
        ...(options.buyer && { 'X-Dev-Buyer-ID': options.buyer }),
        ...(options.quote && { 'X-SeatFlow-Quote': options.quote }),
        ...(options.key && { 'Idempotency-Key': options.key }),
        ...(options.body && { 'Content-Type': 'application/json' }),
        ...(options.fresh !== undefined && { 'Cache-Control': options.fresh ? 'no-cache' : 'no-store' }),
      },
      body: options.body ? JSON.stringify(options.body) : undefined,
    })
  } catch (error) {
    if (options.signal?.aborted) throw error
    throw new ApiError(0, timer.aborted ? 'TIMEOUT' : 'NETWORK_ERROR',
      timer.aborted ? '等待响应超时，服务可能已经处理了请求。' : '网络连接中断，请稍后重试。')
  }
  let data
  try {
    data = await response.json()
  } catch {
    if (response.ok) throw new ApiError(0, 'INVALID_RESPONSE', '未能确认服务响应，请重试。')
    throw new ApiError(response.status, 'HTTP_ERROR', '服务暂时无法响应。')
  }
  if (!response.ok) throw new ApiError(response.status, data?.error?.code ?? 'HTTP_ERROR', data?.error?.message ?? '请求失败。')
  return data as T
}

function segment(id: ID) { return encodeURIComponent(id) }

export const api = {
  notifications: (buyer: ID, before: ID | null, signal: AbortSignal) =>
    request<NotificationPage>('/notifications?' + new URLSearchParams(before ? { before_id: before } : {}), { buyer, signal }),
  events: (after: ID | null = null) => request<{ items: Event[]; next_after_id: ID | null }>(
    '/events?' + new URLSearchParams(after ? { limit: '3', after_id: after } : { limit: '3' })),
  eventById: async (id: ID, signal?: AbortSignal) => {
    // 既有演出接口支持游标。用精确整数定位前一 ID，在刷新直达页时取回真实演出标题。
    const after = (BigInt(id) - 1n).toString()
    const page = await request<{ items: Event[] }>('/events?' + new URLSearchParams({ limit: '1', after_id: after }), { signal })
    return page.items.find(event => event.id === id)
  },
  showtimes: (id: ID) => request<{ items: Showtime[] }>('/events/' + segment(id) + '/showtimes'),
  showtime: (id: ID, signal?: AbortSignal) => request<ShowtimeDetail>('/showtimes/' + segment(id), { signal }),
  seats: (id: ID, signal?: AbortSignal, fresh = false) => request<SeatMap>('/showtimes/' + segment(id) + '/seats', { signal, fresh }),
  recommend: (id: ID, params: URLSearchParams, signal: AbortSignal) =>
    request<Recommendations>('/showtimes/' + segment(id) + '/recommendations?' + params, { signal }),
  reserve: (buyer: ID, showtime: ID, seats: ID[], key: string, quote?: string) =>
    request<Reservation>('/orders', { buyer, method: 'POST', key, quote, body: { showtime_id: showtime, seat_ids: seats } }),
  orders: (buyer: ID, cursor: string | null = null, signal?: AbortSignal) =>
    request<{ items: Order[]; next_cursor: string | null }>(
      '/orders?' + new URLSearchParams(cursor ? { limit: '6', cursor } : { limit: '6' }), { buyer, signal }),
  order: (buyer: ID, id: ID, signal?: AbortSignal) => request<Order>('/orders/' + segment(id), { buyer, signal }),
  orderAction: (buyer: ID, id: ID, action: 'pay' | 'cancel') =>
    request<OrderState>('/orders/' + segment(id) + '/' + action, { buyer, method: 'POST' }),
}
