import { defineConfig } from '@playwright/test'
const baseURL = process.env.SEATFLOW_WEB_ORIGIN ?? 'http://127.0.0.1:5173'
if (!/^http:\/\/127\.0\.0\.1:[0-9]+$/.test(baseURL)) throw new Error('浏览器演示测试仅支持回环 HTTP 地址')
export default defineConfig({
  testDir: './tests/browser',
  timeout: 35_000,
  expect: { timeout: 8000 },
  workers: 2,
  use: { baseURL, testIdAttribute: 'data-test', channel: 'chrome', viewport: { width: 1440, height: 1000 }, trace: 'retain-on-failure' },
  reporter: 'list',
})
