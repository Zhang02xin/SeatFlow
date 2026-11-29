import { mkdir } from 'node:fs/promises'
import { join } from 'node:path'
import { expect, type Page } from '@playwright/test'

export const firstShow = '/showtimes/2011/seats'
export function seat(page: Page, id: string) { return page.locator('[data-seat-id="' + id + '"]') }
export async function useBuyer(page: Page, id: string) { await page.getByLabel('开发演示身份').selectOption(id) }
export async function available(page: Page, id: string) {
  await expect(seat(page,id)).toHaveAttribute('data-status','AVAILABLE')
  await expect(seat(page,id)).toBeEnabled()
}
export async function book(page: Page, ...ids: string[]) {
  for (const id of ids) { await available(page,id); await seat(page,id).click() }
  await page.getByRole('button',{name:'确认选座'}).click()
  await expect(page).toHaveURL(/\/orders\/[0-9]+$/)
  await expect(page.getByTestId('order-status')).toHaveText('待支付')
}
export async function capture(page: Page, name: string) {
  const directory = process.env.SEATFLOW_SCREENSHOTS
  if (!directory) return
  await mkdir(directory,{recursive:true})
  await page.screenshot({path:join(directory,name+'.png'),fullPage:true, animations:'disabled'})
}
