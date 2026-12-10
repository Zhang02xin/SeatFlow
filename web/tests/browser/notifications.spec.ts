import { expect, test } from '@playwright/test'

test('通知按购票人分页并链接订单', async ({ page }) => {
  await page.route('**/api/v1/notifications?*', async route => {
    const { searchParams } = new URL(route.request().url())
    const item = (id: string, status: string) => ({
      id, order_id: id, event_id: 'event-' + id, status, occurred_at: '2026-12-10T10:00:00Z',
    })
    const owner = route.request().headers()['x-dev-buyer-id']
    const body = owner !== '501' ? { items: [], next_before_id: null }
      : searchParams.get('before_id') === '2' ? { items: [item('1', 'CANCELLED')], next_before_id: null }
      : { items: [item('2', 'PAID')], next_before_id: '2' }
    await route.fulfill({ json: body })
  })
  await page.goto('/notifications')
  await expect(page.getByText('支付成功')).toBeVisible()
  await expect(page.getByRole('link', { name: '查看订单' })).toHaveAttribute('href', '/orders/2')
  await page.getByRole('button', { name: '加载更多' }).click()
  await expect(page.getByText('订单已取消')).toBeVisible()
  await expect(page.getByRole('button', { name: '加载更多' })).toHaveCount(0)
  await page.getByRole('combobox', { name: '开发演示身份' }).selectOption('502')
  await expect(page.getByText('暂无订单通知。')).toBeVisible()
  await expect(page.getByText('支付成功')).toHaveCount(0)
})
