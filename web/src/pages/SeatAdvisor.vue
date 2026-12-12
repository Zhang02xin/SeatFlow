<script setup lang="ts">
import { ref, watch } from 'vue'
import { Sparkles } from 'lucide-vue-next'
import { api, errorText } from '../api'
import { money, seatLabel } from '../domain'
import type { Choice, Recommendations, SeatMap } from '../types'

const props = defineProps<{ map: SeatMap; sections: string[]; disabled: boolean; active?: Choice; signal: AbortSignal }>()
const emit = defineEmits<{ select: [choice?: Choice]; searching: [busy: boolean] }>()
const count = ref(2)
const budget = ref('')
const area = ref('')
const preference = ref('balanced')
const together = ref(true)
const busy = ref(false)
const error = ref('')
const result = ref<Recommendations>()
watch([count, budget, area, preference, together], () => {
  result.value = undefined
  error.value = ''
  if (props.active) emit('select')
})

async function recommend() {
  if (busy.value || props.disabled) return
  const params = new URLSearchParams({ count: String(count.value), together: String(together.value), preference: preference.value })
  if (area.value) params.set('section', area.value)
  error.value = ''
  result.value = undefined
  if (props.active) emit('select')
  if (budget.value) {
    const decimals = new Intl.NumberFormat('zh-CN', { style: 'currency', currency: props.map.currency }).resolvedOptions().maximumFractionDigits ?? 2
    const [whole, fraction = ''] = budget.value.split('.')
    if (!/^[0-9]{1,20}(\.[0-9]+)?$/.test(budget.value) || fraction.length > decimals) {
      error.value = '预算请输入有效金额，最多 ' + decimals + ' 位小数。'
      return
    }
    params.set('budget_minor', BigInt(whole + fraction.padEnd(decimals, '0')).toString())
  }
  busy.value = true
  emit('searching', true)
  try {
    const data = await api.recommend(props.map.showtime_id, params, props.signal)
    if (props.signal.aborted) return
    if (data.currency !== props.map.currency) { error.value = '币种已变化，请刷新座位图后再试。'; return }
    result.value = data
    if (data.items.length) emit('select', data.items[0])
  } catch (failure) {
    if (!props.signal.aborted) error.value = errorText(failure)
  } finally {
    busy.value = false
    emit('searching', false)
  }
}
</script>

<template>
  <details class="advisor">
    <summary><Sparkles :size="16" /> 智能选座</summary>
    <form @submit.prevent="recommend">
      <fieldset :disabled="disabled || busy">
        <label>购票人数<select v-model="count"><option v-for="n in 8" :key="n" :value="n">{{ n }} 人</option></select></label>
        <label>总预算（{{ map.currency }}）<input v-model.trim="budget" inputmode="decimal" maxlength="24" placeholder="不限" /></label>
        <label>选座区域<select v-model="area"><option value="">全部区域</option><option v-for="code in sections" :key="code" :value="code">{{ code }} 区</option></select></label>
        <label>位置偏好<select v-model="preference"><option value="balanced">综合推荐</option><option value="center">靠中央</option><option value="front">靠前排</option><option value="price">价格优先</option></select></label>
        <label class="together"><input v-model="together" type="checkbox" />必须连座</label>
        <button class="button primary compact">{{ busy ? '查找中…' : result ? '重新推荐' : '获取推荐' }}</button>
      </fieldset>
    </form>
    <p v-if="error" role="alert" class="notice error">{{ error }}</p>
    <template v-if="result">
      <p v-if="!result.items.length" class="notice" role="status">没有符合条件的组合，请调整预算、区域或连座要求。</p>
      <template v-else>
        <p class="fine-print">{{ result.items[0].reason }} · {{ new Date(result.snapshot_at).toLocaleTimeString('zh-CN') }} 库存快照，确认前可能变化</p>
        <div class="choices">
          <button v-for="(item, index) in result.items" :key="index" type="button" class="choice"
            :aria-pressed="active === item" :disabled="disabled || busy" @click="emit('select', item)">
            <strong>方案 {{ index + 1 }} · {{ money(item.total_minor, result.currency) }}</strong>
            <span>{{ item.seats.map(seatLabel).join('、') }}</span>
          </button>
        </div>
      </template>
    </template>
  </details>
</template>

<style scoped>
.advisor { border-block: 1px solid var(--line); margin-bottom: 14px; padding: 12px 0; }
summary { color: var(--purple-dark); font-weight: 700; cursor: pointer; font-size: 14px; }
fieldset { display: grid; grid-template-columns: repeat(4, minmax(0,1fr)); gap: 10px; padding: 12px 0 0; border: 0; margin: 0; }
label { color: var(--muted); font-size: 12px; }
select, input:not([type=checkbox]) { width: 100%; border: 1px solid #dcd6eb; background: white; border-radius: 9px; padding: 8px; color: var(--ink); font: inherit; display: block; margin-top: 4px; }
.together { display: flex; align-items: center; gap: 4px; grid-column: span 2; accent-color: var(--purple); }
fieldset button { grid-column: span 2; }
.choices { display: grid; grid-template-columns: repeat(auto-fit,minmax(158px,1fr)); gap: 8px; margin-top: 10px; }
.choice { border: 1px solid var(--line); background: white; color: var(--ink); border-radius: 12px; text-align: left; padding: 10px; font-size: 13px; cursor: pointer; }
.choice span { display: block; margin-top: 4px; font-size: 12px; color: var(--muted); }
.choice[aria-pressed=true] { background: var(--lavender); border-color: var(--purple); color: var(--purple-dark); }
@media (max-width: 850px) { fieldset { grid-template-columns: repeat(2,minmax(0,1fr)); } .together, fieldset button { grid-column: span 1; } }
</style>
