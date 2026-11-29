import { ref } from 'vue'
import { buyerOptions } from './domain'

const key = 'seatflow:buyer'
const initial = sessionStorage.getItem(key)
export const buyer = ref(buyerOptions.find(id => id === initial) ?? '501')
export function changeBuyer(value: string) {
  const id = buyerOptions.find(item => item === value)
  if (!id) return
  buyer.value = id
  sessionStorage.setItem(key, id)
}
