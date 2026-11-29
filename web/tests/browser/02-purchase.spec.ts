import { expect, test } from '@playwright/test'
import { available, book, capture, firstShow, seat, useBuyer } from './helpers'

test('影片分页、切换场次、两座建单、支付、历史及移动端',async ({page,browser})=>{
  await page.goto('/')
  await expect(page.getByRole('heading',{name:'正在热映'})).toBeVisible()
  await expect(page.locator('.event-card')).toHaveCount(3)
  await expect(page.locator('.event-actions')).toHaveCount(3)
  await capture(page,'01-events')
  await page.getByRole('button',{name:'加载更多影片'}).click()
  await expect(page.locator('.event-card')).toHaveCount(4)
  const event=page.getByRole('article').filter({hasText:'星海来信'})
  await event.getByLabel('星海来信场次').selectOption('2012')
  await event.getByRole('link',{name:'查看座位'}).click()
  await expect(page).toHaveURL(/\/showtimes\/2012\/seats$/)
  await available(page,'1005')
  await page.goto(firstShow)
  await expect(seat(page,'1001')).toHaveAttribute('data-status','SOLD')
  await expect(seat(page,'1003')).toHaveAttribute('data-status','HELD')
  await expect(seat(page,'1004')).toHaveAttribute('data-status','DISABLED')
  await page.getByRole('button',{name:/^B 区/}).click()
  await available(page,'1049')
  await page.getByRole('button',{name:/^A 区/}).click()
  await seat(page,'1005').click()
  await seat(page,'1006').click()
  await expect(page.locator('.summary-total strong')).toContainText('560.00')
  await capture(page,'02-seats')
  await page.getByRole('button',{name:'确认选座'}).click()
  await expect(page.getByTestId('order-status')).toHaveText('待支付')
  await expect(page.locator('.ticket-items li')).toHaveCount(2)
  await expect(page.getByTestId('countdown')).toHaveText(/^0[45]:[0-5][0-9]$/)
  await page.getByRole('button',{name:'模拟支付'}).click()
  await expect(page.getByTestId('order-status')).toHaveText('已支付')
  await capture(page,'03-paid')
  const orderURL=page.url()
  const id=new URL(orderURL).pathname.split('/').at(-1)!
  await page.getByRole('link',{name:'返回我的订单'}).click()
  await expect(page.locator('[data-order-id="'+id+'"]')).toContainText('已支付')
  const before = await page.locator('[data-order-id]').count()
  await page.getByRole('button',{name:'加载更多订单'}).click()
  await expect.poll(() => page.locator('[data-order-id]').count()).toBeGreaterThan(before)
  await capture(page,'05-orders')
  await page.goto(orderURL)
  await useBuyer(page,'502')
  await expect(page.getByRole('alert')).toContainText('404')
  await page.goto('/orders')
  await expect(page.locator('[data-order-id="'+id+'"]')).toHaveCount(0)
  await page.goto(firstShow)
  await expect(seat(page,'1005')).toHaveAttribute('data-status','SOLD')
  const phone=await browser.newContext({viewport:{width:390,height:844},isMobile:true,hasTouch:true})
  try {
    const mobile=await phone.newPage()
    await mobile.goto(firstShow)
    await expect(mobile.getByRole('heading',{name:'影厅座位图'})).toBeVisible()
    await expect(seat(mobile,'1005')).toHaveAttribute('data-status','SOLD')
    expect(await mobile.evaluate(()=>document.documentElement.scrollWidth)).toBeLessThanOrEqual(390)
    await capture(mobile,'06-mobile')
  } finally { await phone.close() }
})

test('取消后释放库存，另一购票人可以重订', async ({page})=>{
  await page.goto(firstShow)
  await book(page,'1007')
  await page.getByRole('button',{name:'取消订单'}).click()
  await expect(page.getByTestId('order-status')).toHaveText('已取消')
  await page.goto(firstShow)
  await available(page,'1007')
  await useBuyer(page,'502')
  await book(page,'1007')
  await page.getByRole('button',{name:'取消订单'}).click()
  await expect(page.getByTestId('order-status')).toHaveText('已取消')
})

test('两个隔离窗口真实争抢，各有一个 201 和一个 409',async ({page,browser})=>{
  const context=await browser.newContext()
  try {
    const other=await context.newPage()
    await Promise.all([page.goto(firstShow),other.goto(firstShow)])
    await useBuyer(other,'502')
    for (const client of [page,other]) {
      await available(client,'1008')
      await seat(client,'1008').click()
    }
    const wait=(client:typeof page)=>client.waitForResponse(response=>response.url().endsWith('/api/v1/orders')&&response.request().method()==='POST')
    const [a,b]=await Promise.all([
      wait(page),wait(other),
      page.getByRole('button',{name:'确认选座'}).click(),other.getByRole('button',{name:'确认选座'}).click(),
    ])
    expect([a.status(),b.status()].sort()).toEqual([201,409])
    const winner=a.status()===201?page:other
    const loser=winner===page?other:page
    await expect(winner.getByTestId('order-status')).toHaveText('待支付')
    await expect(loser.getByTestId('booking-error')).toContainText('409 · SEAT_UNAVAILABLE')
    await expect(seat(loser,'1008')).toHaveAttribute('data-status','HELD')
    console.log('浏览器争抢状态',a.status(),b.status())
  } finally { await context.close() }
})

test('多座位订单冲突时整单失败', async ({page,browser})=>{
  const context=await browser.newContext()
  try {
    const other=await context.newPage()
    await page.goto(firstShow)
    for (const id of ['1009','1010']) { await available(page,id); await seat(page,id).click() }
    await other.goto(firstShow)
    await useBuyer(other,'503')
    await book(other,'1010')
    await page.getByRole('button',{name:'确认选座'}).click()
    await expect(page.getByTestId('booking-error')).toContainText('SEAT_UNAVAILABLE')
    await available(page,'1009')
    await expect(seat(page,'1010')).toHaveAttribute('data-status','HELD')
  } finally { await context.close() }
})

test('真实提交后等待响应超时，刷新后用同键同请求重放', async ({page})=>{
  let firstKey='', originalBody='', originalOrder=''
  let release: (()=>void)|undefined
  const gate=new Promise<void>(resolve=>{release=resolve})
  try {
    await page.route('**/api/v1/orders', async route=>{
      if (route.request().method()!=='POST') return route.continue()
      firstKey=route.request().headers()['idempotency-key']
      originalBody=route.request().postData()!
      const upstream=await route.fetch()
      expect(upstream.status()).toBe(201)
      originalOrder=(await upstream.json()).id
      // 已进入真实后端且数据库已提交。只阻断浏览器接收回执。
      await gate
      await route.abort().catch(()=>{})
    })
    await page.goto(firstShow)
    await available(page,'1011')
    await seat(page,'1011').click()
    await page.getByRole('button',{name:'确认选座'}).click()
    await expect(page.getByRole('button',{name:'正在确认…'})).toBeDisabled()
    await expect(page.getByTestId('booking-error')).toContainText('等待响应超时',{timeout:12000})
    expect(originalOrder).toMatch(/^[0-9]+$/)
    release?.()
    await page.unroute('**/api/v1/orders')
    await page.reload()
    await expect(page.getByTestId('pending-intent')).toBeVisible()
    const reply=page.waitForResponse(response=>response.url().endsWith('/api/v1/orders')&&response.request().method()==='POST')
    await page.getByRole('button',{name:'重试原请求'}).click()
    const response=await reply
    expect(response.status()).toBe(200)
    expect(response.request().headers()['idempotency-key']).toBe(firstKey)
    expect(response.request().postData()).toBe(originalBody)
    await expect(page).toHaveURL(new RegExp('/orders/'+originalOrder+'$'))
    const result=await page.request.get('/api/v1/orders?limit=20',{headers:{'X-Dev-Buyer-ID':'501'}})
    const orders=(await result.json()).items
    expect(orders.filter((order:{items:{seat_id:string}[]})=>order.items.some(item=>item.seat_id==='1011'))).toHaveLength(1)
    console.log('真实提交 201，浏览器超时后原键重放 200，订单',originalOrder)
  } finally { release?.() }
})

test('真实无效 ID 和缺失场次错误',async ({page})=>{
  await page.goto('/showtimes/invalid/seats')
  await expect(page.getByRole('alert')).toContainText('400 · INVALID_ARGUMENT')
  await page.goto('/showtimes/99999/seats')
  await expect(page.getByRole('alert')).toContainText('404 · NOT_FOUND')
})


test('已选八座后拒绝第九座，用户仍可移除和替换', async ({page})=>{
  await page.goto('/showtimes/2012/seats')
  const ids=['1005','1006','1007','1008','1009','1010','1011','1012','1013']
  for (const id of ids) {
    await available(page,id)
    await seat(page,id).click()
  }
  await expect(page.getByRole('status')).toContainText('最多选择 8 个座位')
  await expect(page.locator('.selection-list li')).toHaveCount(8)
  await expect(seat(page,'1013')).toHaveAttribute('aria-pressed','false')
  await seat(page,'1005').click()
  await seat(page,'1013').click()
  await expect(seat(page,'1013')).toHaveAttribute('aria-pressed','true')
  await expect(page.locator('.selection-list li')).toHaveCount(8)
})
