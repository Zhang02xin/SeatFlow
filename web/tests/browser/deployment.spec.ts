import { expect, test } from '@playwright/test'
import { book, firstShow, useBuyer } from './helpers'

test('统一入口完成购票、支付和站内通知', async ({ page }) => {
  test.skip(process.env.SEATFLOW_COMPOSE_BROWSER !== 'true', '需要隔离 Compose 演示库')
  await page.goto(firstShow)
  await book(page, '1015')
  const orderURL = new URL(page.url()).pathname
  await page.getByRole('button', { name: '模拟支付' }).click()
  await expect(page.getByTestId('order-status')).toHaveText('已支付')
  await page.getByRole('link', { name: '通知' }).click()
  await expect.poll(async () => {
    await page.getByRole('button', { name: '刷新' }).click()
    return await page.locator('a[href="' + orderURL + '"]').count()
  }).toBe(1)
  await page.locator('a[href="' + orderURL + '"]').click()
  await expect(page.getByTestId('order-status')).toHaveText('已支付')
  await useBuyer(page, '502')
  await expect(page.getByRole('alert')).toContainText('404')
})

test('智能选座按预算筛选、切换方案并确认支付', async ({ page }) => {
  test.skip(process.env.SEATFLOW_COMPOSE_BROWSER !== 'true', '需要隔离 Compose 演示库')
  await page.goto('/showtimes/2031/seats')
  await page.getByText('智能选座', { exact: true }).click()
  await page.getByLabel('购票人数').selectOption({ label: '3 人' })
  await page.getByLabel('选座区域').selectOption('C')
  await page.getByLabel('位置偏好').selectOption('center')
  await page.getByLabel('总预算').fill('293.99')
  await page.getByRole('button', { name: '获取推荐' }).click()
  await expect(page.getByRole('status').filter({ hasText: '没有符合条件' })).toBeVisible()
  await page.getByLabel('总预算').fill('294')
  await page.getByRole('button', { name: '获取推荐' }).click()
  await expect(page.locator('.choice')).toHaveCount(3)
  const option = page.getByRole('button', { name: /方案 2/ })
  await option.click()
  await expect(option).toHaveAttribute('aria-pressed', 'true')
  await expect(page.locator('.seat.SELECTED')).toHaveCount(3)
  const chosen = await page.locator('.seat.SELECTED').evaluateAll(nodes => nodes.map(node => node.getAttribute('data-seat-id')))
  const submission = page.waitForRequest(req => req.method() === 'POST' && req.url().endsWith('/api/v1/orders'))
  await page.getByRole('button', { name: '确认选座' }).click()
  const request = await submission
  expect(request.headers()['x-seatflow-quote']).toBe('CNY:29400')
  expect(request.postDataJSON().seat_ids).toEqual(chosen)
  await expect(page.getByTestId('order-status')).toHaveText('待支付')
  await page.getByRole('button', { name: '模拟支付' }).click()
  await expect(page.getByTestId('order-status')).toHaveText('已支付')
})

test('推荐座位被抢后重新推荐，使用新请求键建单', async ({ page, request }) => {
  test.skip(process.env.SEATFLOW_COMPOSE_BROWSER !== 'true', '需要隔离 Compose 演示库')
  await page.goto('/showtimes/2021/seats')
  await page.getByText('智能选座', { exact: true }).click()
  await page.getByRole('button', { name: '获取推荐' }).click()
  const selected = page.locator('.seat.SELECTED')
  await expect(selected).toHaveCount(2)
  const taken = await selected.first().getAttribute('data-seat-id')
  const competitor = await request.post('/api/v1/orders', {
    headers: { 'X-Dev-Buyer-ID': '502', 'Idempotency-Key': 'browser-competitor' },
    data: { showtime_id: '2021', seat_ids: [taken] },
  })
  expect(competitor.status()).toBe(201)
  const submit = async () => {
    const sent = page.waitForRequest(req => req.method() === 'POST' && req.url().endsWith('/api/v1/orders'))
    await page.getByRole('button', { name: '确认选座' }).click()
    return sent
  }
  const first = await submit()
  await expect(page.getByTestId('booking-error')).toContainText('SEAT_UNAVAILABLE')
  await expect(selected).toHaveCount(0)
  // 公开快照有短 TTL，等待新的推荐排除已被其他买家占用的座位。
  await expect(async () => {
    await page.getByRole('button', { name: '重新推荐' }).click()
    await expect(selected).toHaveCount(2, { timeout: 500 })
  }).toPass({ timeout: 5000 })
  const next = await submit()
  expect(next.headers()['idempotency-key']).not.toEqual(first.headers()['idempotency-key'])
  expect(next.postDataJSON().seat_ids).not.toContain(taken)
  await expect(page.getByTestId('order-status')).toHaveText('待支付')
})
