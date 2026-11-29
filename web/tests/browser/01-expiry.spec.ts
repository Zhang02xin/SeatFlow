import { expect, test } from '@playwright/test'
import { available, book, capture, firstShow, seat } from './helpers'

test('真实五分钟到期由 Worker 关闭并释放占用', async ({ page, browser }) => {
  test.setTimeout(370_000)
  await page.goto(firstShow)
  await book(page,'1023')
  const orderId = new URL(page.url()).pathname.split('/').at(-1)!
  const inspect = await page.request.get('/api/v1/orders/'+orderId,{headers:{'X-Dev-Buyer-ID':'501'}})
  expect(inspect.status()).toBe(200)
  const { expires_at, created_at } = await inspect.json()
  expect(Date.parse(expires_at)-Date.parse(created_at)).toBe(300_000)
  const viewer = await browser.newContext()
  try {
    const other = await viewer.newPage()
    await other.goto(firstShow)
    await expect(seat(other,'1023')).toHaveAttribute('data-status','HELD')
    await expect(seat(other,'1023')).toBeDisabled()
    await page.bringToFront()
    await expect(page.getByTestId('order-status')).toHaveText('已过期',{timeout:325_000})
    await other.getByRole('button',{name:'刷新座位'}).click()
    await available(other,'1023')
    await capture(page,'04-expired')
    const terminal = await page.request.get('/api/v1/orders/'+orderId,{headers:{'X-Dev-Buyer-ID':'501'}})
    const stored = await terminal.json()
    expect(stored.status).toBe('EXPIRED')
    expect(Date.parse(stored.closed_at)).toBeGreaterThanOrEqual(Date.parse(expires_at))
    console.log('真实过期订单',orderId,'截止',expires_at,'关闭',stored.closed_at)
  } finally { await viewer.close() }
})
