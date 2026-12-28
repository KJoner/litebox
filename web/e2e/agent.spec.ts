import { test, expect, adminOnly, CAPTURED_AT } from './support/mock'

test.beforeEach(({ api }) => { adminOnly(api) })

test('详情订阅，离开、进入历史和重新激活', async ({ api, page }) => {
  const last = () => api.requests('POST', '/api/agent/live').at(-1)?.body
  await page.goto('/nodes/1/overview')
  await expect.poll(last).toMatchObject({ period: 1, ids: [1], renew: true })
  await page.evaluate(() => window.dispatchEvent(new Event('pagehide')))
  await expect.poll(last).toMatchObject({ ids: [] })
  await page.evaluate(() => window.dispatchEvent(new Event('pageshow')))
  await expect.poll(last).toMatchObject({ period: 1, ids: [1], renew: true })
  await page.getByRole('tab', { name: '资源' }).click()
  await expect.poll(last).toMatchObject({ ids: [] })
  await page.getByText('查看实时 Agent').click()
  await expect.poll(last).toMatchObject({ ids: [1] })
  await page.getByText('24h', { exact: true }).first().click()
  await expect.poll(last).toMatchObject({ ids: [] })
})

test('列表只订阅可见行', async ({ api, page }) => {
  await page.goto('/nodes')
  const last = () => api.requests('POST', '/api/agent/live').at(-1)?.body
  await expect.poll(last).toMatchObject({ period: 3, renew: true })
  const visible = await page.locator('[data-agent]').evaluateAll((rows) =>
    rows.filter(el => el.getBoundingClientRect().top < innerHeight && el.getBoundingClientRect().bottom > 0)
      .map(el => Number(el.getAttribute('data-agent'))))
  expect(visible.length).toBeGreaterThan(0)
  await expect.poll(() => (last() as { ids: number[] }).ids.slice().sort()).toEqual(visible.sort())
})


test('已连接的 Agent 展示实时快照与容器配额说明', async ({ api, page }) => {
  api.on('GET', '/api/nodes/1/agent', { json: {
    installed: true, status: { state: 'ACTIVE', version: 'test', rss_kb: 4608, last_seen_at: CAPTURED_AT },
    metrics_writer: 'AGENT', min_memory_mb: 96,
  } })
  api.on('POST', '/api/agent/live', { json: { items: [{
    node_id: 1, seen: CAPTURED_AT, sample: { cpu_percent: 42.75, collected_at: CAPTURED_AT,
      mem_used_kb: 16384, mem_total_kb: 131072, net_rx_bps: 1024, net_tx_bps: 256 },
    frame: { p: 1, r: 4608, tcp: 10, udp: 4, x: 1024, y: 512, ms: 1000, err: 16 },
    info: { virtual: 'LXC', network: 'eth0@2', cores: 0.5, os: 'Alpine', cpu: '示例' },
  }] } })
  await page.goto('/nodes/1/overview')
  await expect(page.locator('.ag')).toContainText('42.75%')
  await expect(page.locator('.ag')).toContainText('LXC · 0.5 核')
  await expect(page.locator('.ag')).toContainText('容器配额未核实')
})

test('系统设置读取并保存 Agent 周期和动态模式', async ({ api, page }) => {
  api.patch('GET /api/settings', (s) => { s.agent_monitor = { interval: 10, dynamic: true } })
  api.on('PUT', '/api/settings', { json: api.fixture('GET /api/settings') })
  await page.goto('/settings#agent')
  const section = page.locator('#set-agent')
  await expect(section.getByRole('spinbutton')).toHaveValue('10')
  await section.getByRole('switch').click()
  await section.getByText('保存监控设置').click()
  await expect.poll(() => api.requests('PUT', '/api/settings').at(-1)?.body)
    .toEqual({ agent_monitor: { interval: 10, dynamic: false } })
})
