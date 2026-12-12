<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from 'vue'
import { ArrowLeft, ArrowRight, Clock3, MapPin, Minus, Plus, RefreshCw, Ticket, X } from 'lucide-vue-next'
import { useRoute, useRouter } from 'vue-router'
import { api, canRetryReservation, errorText } from '../api'
import { clearIntent, dateTime, layoutSeats, money, readIntent, saveIntent, seatLabel, seatStatus, type PendingReservation } from '../domain'
import { buyer } from '../identity'
import SeatAdvisor from './SeatAdvisor.vue'
import type { Choice, ID, Seat, SeatMap, SeatStatus, ShowtimeDetail } from '../types'

const route = useRoute()
const router = useRouter()
const id = String(route.params.id)
const owner = buyer.value
const controller = new AbortController()
const show = ref<ShowtimeDetail>()
const title = ref('')
const map = ref<SeatMap>()
const refreshing = ref(false)
const busy = ref(false)
const issue = ref('')
const bookingIssue = ref('')
const changeNotice = ref('')
const pending = ref<PendingReservation | null>(readIntent(sessionStorage, owner, id))
const selection = ref<ID[]>(pending.value?.seats.slice() ?? [])
const recommendation = ref<Choice>()
const searching = ref(false)
const section = ref('')
const zoom = ref(1)
const states: (SeatStatus | 'SELECTED')[] = ['AVAILABLE', 'HELD', 'SOLD', 'DISABLED', 'SELECTED']
const groups = computed(() => layoutSeats(map.value?.seats ?? []))
const activeGroup = computed(() => groups.value.find(group => group.code === section.value))
const availableCount = computed(() => map.value?.seats.filter(seat => seat.selectable).length ?? 0)
const byId = computed(() => new Map(map.value?.seats.map(seat => [seat.seat_id, seat])))
const subtotal = computed(() => selection.value.reduce((sum, seat) => sum + BigInt(byId.value.get(seat)?.price_minor ?? '0'), 0n))
const currency = computed(() => map.value?.currency ?? show.value?.currency ?? 'CNY')
const priceBands = computed(() => groups.value.map(group => {
  const prices = group.rows.flatMap(row => row.segments.flatMap(segment => segment.seats.map(seat => BigInt(seat.price_minor))))
  const min = prices.reduce((a, b) => a < b ? a : b)
  const max = prices.reduce((a, b) => a > b ? a : b)
  return { code: group.code, price: min === max ? money(min.toString(), currency.value) : money(min.toString(), currency.value) + ' 起' }
}))
const checkedAt = computed(() => map.value && new Intl.DateTimeFormat('zh-CN', {
  hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23',
  timeZone: show.value?.venue.time_zone,
}).format(new Date(map.value.snapshot_at)))

let queuedRefresh = false
async function refresh(freshRead = false) {
  if (controller.signal.aborted) return
  if (refreshing.value) {
    queuedRefresh ||= freshRead
    return
  }
  refreshing.value = true
  try {
    const fresh = await api.seats(id, controller.signal, freshRead)
    if (controller.signal.aborted) return
    const currencyChanged = map.value && map.value.currency !== fresh.currency
    map.value = fresh
    if (!groups.value.some(group => group.code === section.value)) section.value = groups.value[0]?.code ?? ''
    if (!pending.value) {
      if (recommendation.value && (currencyChanged || !matchesMap(recommendation.value))) {
        recommendation.value = undefined
        selection.value = []
        changeNotice.value = '推荐座位的状态或价格已变化，请重新推荐。'
      }
      const clean = selection.value.filter(seat => byId.value.get(seat)?.selectable)
      if (clean.length < selection.value.length) changeNotice.value = '座位状态有变化，已移除不可选的座位。'
      selection.value = clean
    }
    issue.value = ''
  } catch (failure) {
    if (!controller.signal.aborted) issue.value = errorText(failure)
  } finally {
    refreshing.value = false
    if (queuedRefresh) {
      queuedRefresh = false
      void refresh(true)
    }
  }
}
async function loadShow() {
  try {
    const value = await api.showtime(id, controller.signal)
    if (controller.signal.aborted) return
    show.value = value
    if (value.event_id) {
      const event = await api.eventById(value.event_id, controller.signal)
      if (!controller.signal.aborted) title.value = event?.title ?? ''
    }
  } catch { /* 座位查询独立呈现可恢复错误。 */ }
}
function matchesMap(choice: Choice) {
  return choice.seats.every(seat => {
    const current = byId.value.get(seat.seat_id)
    return current?.selectable && current.price_minor === seat.price_minor
  })
}
function applyChoice(choice?: Choice) {
  if (busy.value || pending.value) return
  recommendation.value = undefined
  changeNotice.value = ''
  bookingIssue.value = ''
  selection.value = []
  if (!choice) return
  if (!matchesMap(choice)) {
    changeNotice.value = '座位图和推荐快照不一致，正在刷新，请重新推荐。'
    void refresh(true)
    return
  }
  section.value = choice.seats[0].section_code
  recommendation.value = choice
  selection.value = choice.seats.map(seat => seat.seat_id)
}
function choose(seat: Seat) {
  if (pending.value || busy.value || searching.value || !seat.selectable) return
  recommendation.value = undefined
  changeNotice.value = ''
  bookingIssue.value = ''
  if (selection.value.includes(seat.seat_id)) remove(seat.seat_id)
  else if (selection.value.length === 8) changeNotice.value = '每笔订单最多选择 8 个座位。'
  else selection.value = [...selection.value, seat.seat_id]
}
function remove(seat: ID) {
  if (pending.value || busy.value || searching.value) return
  recommendation.value = undefined
  selection.value = selection.value.filter(value => value !== seat)
}
async function submit() {
  if (searching.value || busy.value || refreshing.value || (!pending.value && (!selection.value.length || !map.value?.sale_open))) return
  bookingIssue.value = ''
  let intent = pending.value
  if (!intent) {
    intent = { buyer: owner, showtime: id, seats: selection.value.slice(), key: crypto.randomUUID(),
      quote: recommendation.value ? currency.value + ':' + recommendation.value.total_minor : undefined }
    try { saveIntent(sessionStorage, intent) } catch {
      bookingIssue.value = '浏览器无法保存重试信息，请检查站点存储权限后重新提交。'
      return
    }
    pending.value = intent
  }
  busy.value = true
  try {
    const order = await api.reserve(intent.buyer, intent.showtime, intent.seats, intent.key, intent.quote)
    clearIntent(sessionStorage, intent)
    pending.value = null
    if (!controller.signal.aborted) await router.push('/orders/' + order.id)
  } catch (failure) {
    if (!canRetryReservation(failure)) {
      clearIntent(sessionStorage, intent)
      pending.value = null
    }
    if (!controller.signal.aborted) {
      bookingIssue.value = errorText(failure)
      if (!pending.value) {
        if (recommendation.value) {
          recommendation.value = undefined
          selection.value = []
          changeNotice.value = '请重新推荐或手动选择其他座位。'
        }
        void refresh(true)
      }
    }
  } finally { busy.value = false }
}
let poll: ReturnType<typeof setInterval>
onMounted(() => {
  void refresh()
  void loadShow()
  poll = setInterval(() => { if (!document.hidden) void refresh() }, 7000)
})
onUnmounted(() => { clearInterval(poll); controller.abort() })
</script>

<template>
  <main class="shell inner-page seat-page">
    <RouterLink class="back-link" to="/"><ArrowLeft :size="16" /> 返回影片</RouterLink>
    <div class="page-heading">
      <div><p class="eyebrow">在线选座</p><h1>{{ title || '场次选座' }}</h1>
        <div v-if="show" class="heading-meta"><span><MapPin :size="16" />{{ show.venue.name }}</span><span><Clock3 :size="16" />{{ dateTime(show.starts_at, show.venue.time_zone) }}</span></div>
      </div>
      <span v-if="map" class="chip" :class="{ live: map.sale_open }"><span class="live-dot"></span>{{ map.sale_open ? '售票中' : '当前不可售' }}</span>
    </div>
    <div class="booking-grid">
      <section class="panel map-panel" aria-labelledby="map-heading">
        <div class="panel-heading">
          <div><h2 id="map-heading">影厅座位图</h2><p v-if="map">{{ availableCount }} 个可选座位<span v-if="checkedAt"> · 更新于 {{ checkedAt }}</span></p></div>
          <button class="button outline compact" :disabled="refreshing" @click="refresh(true)"><RefreshCw :size="15" /> {{ refreshing ? '刷新中' : '刷新座位' }}</button>
        </div>
        <div v-if="issue" class="notice error" role="alert">{{ issue }}</div>
        <p v-if="!map && refreshing" class="notice" role="status">正在加载座位图…</p>
        <p v-else-if="map && !groups.length" class="notice">该场次暂无座位库存。</p>
        <template v-if="map && groups.length">
          <SeatAdvisor v-if="map.sale_open" :key="map.currency" :map="map" :sections="groups.map(group => group.code)" :active="recommendation"
            :disabled="!!pending || busy || refreshing" :signal="controller.signal" @select="applyChoice" @searching="searching = $event" />
          <div class="map-tools">
            <div class="zones" aria-label="影厅区域">
              <button v-for="band in priceBands" :key="band.code" :aria-pressed="section === band.code" class="zone" @click="section = band.code">{{ band.code }} 区 <span>{{ band.price }}</span></button>
            </div>
            <div class="zoom" aria-label="座位图缩放">
              <button aria-label="缩小座位图" :disabled="zoom <= 0.8" @click="zoom = Math.max(0.8, +(zoom - 0.1).toFixed(1))"><Minus :size="16" /></button>
              <span>{{ Math.round(zoom * 100) }}%</span>
              <button aria-label="放大座位图" :disabled="zoom >= 1.4" @click="zoom = Math.min(1.4, +(zoom + 0.1).toFixed(1))"><Plus :size="16" /></button>
            </div>
          </div>
          <div class="map-scroll" tabindex="0" aria-label="可滚动座位图">
            <div class="map-floor" :style="{ '--seat-size': 34 * zoom + 'px' }">
              <div class="stage">银幕方向</div>
              <div v-if="activeGroup" class="seat-block">
                <div v-for="row in activeGroup.rows" :key="row.code" class="seat-row">
                  <span class="row-label">{{ row.code }} 排</span>
                  <div v-for="segment in row.segments" :key="segment.number" class="seat-segment"
                    :style="{ gridTemplateColumns: 'repeat(' + segment.width + ', var(--seat-size))' }">
                    <button v-for="seat in segment.seats" :key="seat.seat_id" class="seat"
                      :class="selection.includes(seat.seat_id) ? 'SELECTED' : seat.status"
                      :style="{ gridColumn: seat.position_in_segment }" :data-seat-id="seat.seat_id" :data-status="seat.status"
                      :aria-label="seatLabel(seat) + '，' + seatStatus[seat.status]"
                      :title="seatLabel(seat) + ' · ' + money(seat.price_minor, currency)"
                      :aria-pressed="selection.includes(seat.seat_id)"
                      :disabled="!seat.selectable || busy || searching || !!pending" @click="choose(seat)">{{ seat.seat_label }}</button>
                  </div>
                </div>
              </div>
            </div>
          </div>
          <div class="legend"><span v-for="state in states" :key="state"><i :class="state"></i>{{ state === 'SELECTED' ? '已选择' : seatStatus[state] }}</span></div>
        </template>
      </section>
      <aside class="panel summary-panel" aria-labelledby="selection-heading">
        <div class="summary-heading"><div class="soft-icon"><Ticket :size="21" /></div><h2 id="selection-heading">我的选座</h2><span class="chip">{{ selection.length }} / 8</span></div>
        <div v-if="!selection.length" class="empty-selection"><Ticket :size="27" /><p>还没有选择座位</p><span>点击座位图中的可选座位</span></div>
        <ul v-else class="selection-list">
          <li v-for="seat in selection" :key="seat">
            <span>{{ byId.get(seat) ? seatLabel(byId.get(seat)!) : '座位 ' + seat }}</span>
            <strong v-if="byId.has(seat)">{{ money(byId.get(seat)!.price_minor, currency) }}</strong>
            <button v-if="!pending" class="icon-button" :disabled="busy" :aria-label="'移除 ' + (byId.has(seat) ? seatLabel(byId.get(seat)!) : seat)" @click="remove(seat)"><X :size="15" /></button>
          </li>
        </ul>
        <p v-if="changeNotice" class="notice" role="status">{{ changeNotice }}</p>
        <p v-if="bookingIssue" class="notice error" role="alert" data-test="booking-error">{{ bookingIssue }}</p>
        <p v-if="pending && !busy" class="notice" data-test="pending-intent">原购票请求已保留。重试时会提交同一组座位及同一请求键。</p>
        <div class="summary-total"><span>预估合计</span><strong>{{ map ? money(subtotal.toString(), currency) : '—' }}</strong></div>
        <button class="button primary wide" :disabled="busy || refreshing || searching || (!pending && (!selection.length || !map?.sale_open))" @click="submit">
          {{ busy ? '正在确认…' : pending ? '重试原请求' : '确认选座' }} <ArrowRight :size="18" />
        </button>
        <p class="fine-print">座位图展示实时查询结果，成功建单后才会预留座位。</p>
      </aside>
    </div>
  </main>
</template>
