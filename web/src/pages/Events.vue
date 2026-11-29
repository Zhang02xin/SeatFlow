<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { ArrowDown, ArrowRight, CalendarDays, MapPin } from 'lucide-vue-next'
import { api, errorText } from '../api'
import { dateTime } from '../domain'
import type { Event, ID, Showtime, ShowtimeDetail } from '../types'

type Card = Event & { shows: Showtime[]; chosen: ID; error?: string }
const cards = ref<Card[]>([])
const details = ref<Record<string, ShowtimeDetail>>({})
const cursor = ref<ID | null>(null)
const loading = ref(false)
const error = ref('')
const featured = computed(() => cards.value[0])
const featuredShow = computed(() => featured.value?.shows.find(show => details.value[show.id]?.sale_open) ?? featured.value?.shows[0])
const art: Record<string, string> = { '201': 'violet', '202': 'gold', '203': 'cyan', '204': 'violet' }
function poster(id: ID) { return 'poster-' + (art[id] ?? 'violet') }

async function loadCard(card: Card) {
  card.error = ''
  try {
    card.shows = (await api.showtimes(card.id)).items
    await Promise.allSettled(card.shows.map(async show => { details.value[show.id] = await api.showtime(show.id) }))
    if (!card.shows.some(show => show.id === card.chosen)) {
      card.chosen = card.shows.find(show => details.value[show.id]?.sale_open)?.id ?? card.shows[0]?.id ?? ''
    }
  } catch (failure) { card.error = errorText(failure) }
}
async function load(next = false) {
  if (loading.value) return
  loading.value = true
  error.value = ''
  try {
    const page = await api.events(next ? cursor.value : null)
    const start = next ? cards.value.length : 0
    const added = page.items.map(event => ({ ...event, shows: [], chosen: '' }))
    cards.value = next ? [...cards.value, ...added] : added
    cursor.value = page.next_after_id
    await Promise.allSettled(cards.value.slice(start).map(loadCard))
  } catch (failure) {
    error.value = errorText(failure)
  } finally { loading.value = false }
}
function activeShow(card: Card) { return card.shows.find(show => show.id === card.chosen) }
function sale(show: Showtime) {
  const info = details.value[show.id]
  if (show.status === 'CLOSED') return '已停售'
  if (!info) return '售卖状态待确认'
  if (info.sale_open) return '售票中'
  return Date.now() < Date.parse(info.sales_open_at) ? '尚未开售' : '已停售'
}
onMounted(() => { void load() })
</script>

<template>
  <main class="shell home">
    <section class="hero">
      <div class="hero-art poster-violet" aria-hidden="true"></div>
      <div class="hero-copy">
        <p class="eyebrow hero-kicker"><span class="live-dot"></span> 影院购票</p>
        <h1>下一场，<br />银幕见<span>。</span></h1>
        <p class="hero-intro">挑一部想看的电影，选好视野正中的座位。<br class="desktop" />大银幕见。</p>
        <div class="hero-actions">
          <RouterLink v-if="featuredShow" class="button primary" :to="'/showtimes/' + featuredShow.id + '/seats'">立即选座 <ArrowRight :size="18" /></RouterLink>
          <a class="button hero-link" href="#events">浏览影片 <ArrowDown :size="17" /></a>
        </div>
      </div>
      <div v-if="featured" class="hero-caption"><span>本期放映</span><strong>{{ featured.title }}</strong></div>
    </section>
    <section id="events" class="events-section" aria-labelledby="events-heading">
      <div class="section-heading"><div><h2 id="events-heading">正在热映</h2><p>查看放映场次，挑选喜欢的座位。</p></div></div>
      <div v-if="error" class="notice error" role="alert">{{ error }} <button class="text-button" @click="load(cards.length > 0)">重试</button></div>
      <p v-if="loading && !cards.length" class="notice" role="status">正在加载影片…</p>
      <p v-else-if="!cards.length && !error" class="notice">暂无影片。</p>
      <div class="event-grid">
        <article v-for="card in cards" :key="card.id" class="event-card">
          <div class="event-poster" :class="poster(card.id)" aria-hidden="true"></div>
          <div class="event-card-body">
            <div class="event-title"><h3>{{ card.title }}</h3><span v-if="activeShow(card)" class="chip" :class="{ live: sale(activeShow(card)!) === '售票中' }">{{ sale(activeShow(card)!) }}</span></div>
            <div v-if="activeShow(card)" class="event-meta">
              <div><CalendarDays :size="16" />{{ dateTime(activeShow(card)!.starts_at, activeShow(card)!.venue.time_zone) }}</div>
              <div><MapPin :size="16" />{{ activeShow(card)!.venue.name }}</div>
            </div>
            <div v-else class="event-meta">
              <span v-if="card.error">{{ card.error }} <button class="text-button" @click="loadCard(card)">刷新场次</button></span>
              <span v-else-if="loading">正在加载场次…</span><span v-else>暂无公开放映场次</span>
            </div>
            <div v-if="card.shows.length" class="event-actions">
              <label class="showtime-select"><span class="sr-only">{{ card.title }}场次</span><select v-model="card.chosen">
                <option v-for="show in card.shows" :key="show.id" :value="show.id">{{ dateTime(show.starts_at, show.venue.time_zone) }}</option>
              </select></label>
              <RouterLink class="button outline" :to="'/showtimes/' + card.chosen + '/seats'">查看座位 <ArrowRight :size="16" /></RouterLink>
            </div>
          </div>
        </article>
      </div>
      <div v-if="cursor" class="more-row"><button class="button outline" :disabled="loading" @click="load(true)">{{ loading ? '加载中…' : '加载更多影片' }} <ArrowDown :size="16" /></button></div>
    </section>
  </main>
</template>
