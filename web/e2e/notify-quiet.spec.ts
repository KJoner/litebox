import { test, expect, adminOnly } from './support/mock'

/**
 * 推送的免打扰、重复提醒与恢复确认(v23.8)。
 *
 * 守住的几条:免打扰可以填多段、原样发给后端由它校验;此刻在免打扰里时说清楚压下了几条;
 * 重复提醒与恢复确认随「保存」一起发出;网络探测那一节不再有自己的免打扰、也不再发 probe_quiet_hours。
 */

test.beforeEach(({ api }) => {
  adminOnly(api)
})

test('监控与推送:免打扰多段、重复提醒、恢复确认随保存发出;后端的标准写法回填', async ({ page, api }) => {
  api.patch('GET /api/settings/notify', (o) => {
    o.quiet_hours = '22:00-08:00'
    o.quiet_active = true
    o.quiet_held = 3
  })
  api.on('PUT', '/api/settings/notify', (req) => ({
    json: {
      ...api.fixture<Record<string, unknown>>('GET /api/settings/notify'),
      ...(req.body as object),
      // 后端按开始时间排好、存标准写法。
      quiet_hours: '12:00-14:00,22:00-08:00',
      quiet_active: false,
      quiet_held: 0,
    },
  }))
  await page.goto('/settings#set-notify')
  const box = page.locator('#set-notify')
  const quiet = page.getByTestId('notify-quiet')
  await expect(quiet).toHaveValue('22:00-08:00')
  await expect(box).toContainText('免打扰中,已压下 3 条等结束后汇总')
  await expect(page.getByTestId('notify-repeat')).toContainText('每 6 小时(默认)')
  await expect(page.getByTestId('notify-confirm')).toContainText('稳定 30 分钟(默认)')

  await quiet.fill('22:00-08:00, 12:00-14:00')
  await page.getByTestId('notify-repeat').click()
  await page.keyboard.press('ArrowDown')
  await page.locator('.ant-select-dropdown:visible .ant-select-item-option', { hasText: '不重复' }).click()
  await page.getByTestId('notify-confirm').click()
  await page.keyboard.press('ArrowDown')
  await page.locator('.ant-select-dropdown:visible .ant-select-item-option', { hasText: '稳定 10 分钟' }).click()
  await box.getByRole('button', { name: '保存', exact: true }).click()

  await expect.poll(() => api.requests('PUT', '/api/settings/notify').length).toBe(1)
  const body = api.requests('PUT', '/api/settings/notify')[0]!.body as Record<string, unknown>
  expect(body.quiet_hours).toBe('22:00-08:00, 12:00-14:00')
  expect(body.repeat_minutes).toBe(0)
  expect(body.recover_confirm_minutes).toBe(10)
  // 凭据没动:不发(null 表示保持原值)。
  expect(body.bark_url).toBeNull()
  await expect(quiet).toHaveValue('12:00-14:00, 22:00-08:00')
  await expect(box).not.toContainText('免打扰中')
})

test('网络探测:免打扰挪进了监控与推送,保存探测设置不再发 probe_quiet_hours', async ({ page, api }) => {
  api.on('PUT', '/api/settings', (req) => ({ json: { ...api.fixture<Record<string, unknown>>('GET /api/settings'), ...(req.body as object) } }))
  await page.goto('/settings#set-tcpprobe')
  const box = page.locator('#set-tcpprobe')
  await expect(box).not.toContainText('免打扰时段')
  await box.getByPlaceholder(/留空用默认:3/).fill('5')
  await box.getByRole('button', { name: '保存网络探测' }).click()
  await expect.poll(() => api.requests('PUT', '/api/settings').length).toBe(1)
  const body = api.requests('PUT', '/api/settings')[0]!.body as Record<string, unknown>
  expect(body.probe_alert_after).toBe('5')
  expect('probe_quiet_hours' in body).toBe(false)
})
