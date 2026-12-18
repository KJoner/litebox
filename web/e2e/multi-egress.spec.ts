import { test, expect, adminOnly } from './support/mock'
import { CANDS, mockCanvas, mockEntryForm, PREVIEW } from './support/topologyData'

/**
 * v23.5 共享入站多出口:入口的出口列表、sing-box 出站 JSON 导入、链到多出口入口时选出口。
 *
 * 数据全部是手写的虚构值(文档地址段 RFC 5737、example.com),不对应任何真实机器;
 * 写操作一律由这里显式模拟,没模拟到的会被拦截层判失败。
 */

const EMPTY_VIEW = {
  inbound_id: 1,
  mode: 'FIXED',
  deployed_mode: 'FIXED',
  protocol: 'VLESS_REALITY',
  multi_supported: true,
  has_fixed_chain: false,
  max_egresses: 64,
  items: [],
}

test('出口列表:切到多出口、加直连与外部代理,保存发出整组且按列表顺序编号', async ({ page, api }) => {
  adminOnly(api)
  api.on('GET', '/api/inbounds/1/egresses', { json: EMPTY_VIEW })
  api.on('PUT', '/api/inbounds/1/egresses', (req) => ({
    json: { ...EMPTY_VIEW, mode: 'MULTI', needs_deploy: true, changes: [], echo: req.body },
  }))
  mockEntryForm(api)
  await page.goto('/inbounds')
  const row = page.getByRole('row').filter({ hasText: '上海-alpha' }).first()
  await row.getByRole('button', { name: '更多操作' }).click()
  await page.getByRole('menuitem', { name: '出口设置' }).click()
  // 出口设置是入口表单的第二个 Tab:「出口设置」直接落在它上面。
  const dialog = page.getByRole('dialog').filter({ hasText: '编辑入口「上海-alpha」' })
  await expect(dialog).toBeVisible()
  await expect(dialog.getByRole('tab', { name: '出口设置' })).toHaveAttribute('aria-selected', 'true')

  // 多出口模式下一个启用的出口都没有时不能保存,并写明原因;入口与出口一个请求都不发。
  await dialog.getByText('多出口', { exact: true }).click()
  await expect(dialog.getByText('多出口模式至少要有一个启用的出口')).toBeVisible()
  await dialog.getByRole('button', { name: '保存', exact: true }).click()
  await expect(page.getByText('出口设置还不能保存:多出口模式至少要有一个启用的出口')).toBeVisible()
  expect(api.mutations()).toHaveLength(0)

  await dialog.getByRole('button', { name: '加直连' }).click()
  await expect(dialog.getByRole('button', { name: '加直连' })).toBeDisabled()
  await dialog.locator('.iex__pick').click()
  await page.getByText('机场 HK01(Shadowsocks)').click()
  await page.keyboard.press('Escape')
  await dialog.getByRole('button', { name: '添加', exact: true }).click()
  await expect(dialog.getByText('机场 HK01')).toBeVisible()

  await dialog.getByRole('button', { name: '保存', exact: true }).click()
  await expect.poll(() => api.requests('PUT', '/api/inbounds/1/egresses').length).toBe(1)
  // 先存入口,再存出口。
  expect(api.requests('PUT', '/api/inbounds/1')).toHaveLength(1)
  expect(api.requests('PUT', '/api/inbounds/1/egresses')[0].body).toMatchObject({
    mode: 'MULTI',
    replace_chain: false,
    egresses: [
      { id: 0, kind: 'DIRECT', sort_order: 1, enabled: true },
      { id: 0, kind: 'EXTERNAL', target_external_id: 1, sort_order: 2, enabled: true },
    ],
  })
  await expect(page.getByText(/下发这台机器的 sing-box 之后生效/)).toBeVisible()
})

test('出口设置:共享凭据的 Snell 入口禁用「多出口」并说明原因', async ({ page, api }) => {
  adminOnly(api)
  mockEntryForm(api)
  api.patch('GET /api/nodes/1', (n: { inbounds: { protocol: string; snell_shared_psk?: boolean; snell_version?: number }[] }) => {
    n.inbounds[0].protocol = 'SNELL'
    n.inbounds[0].snell_shared_psk = true
    n.inbounds[0].snell_version = 5
  })
  await page.goto('/nodes/1/entries')
  await page.getByRole('button', { name: '出口', exact: true }).first().click()
  const dialog = page.getByRole('dialog').filter({ hasText: '编辑入口「上海-alpha」' })
  await expect(dialog.getByText(/多出口不可用:共享凭据的 Snell 入口没有逐用户身份/)).toBeVisible()
  await expect(dialog.locator('input[value="MULTI"]')).toBeDisabled()
  expect(api.mutations()).toHaveLength(0)
})

test('JSON 导入:预览按行列出处理方式,默认只勾会产生变化的;提交带勾选与可用范围', async ({ page, api }) => {
  adminOnly(api)
  const rows = [
    { index: 0, tag: '出口 1', type: 'socks', protocol: 'SOCKS', server: '192.0.2.10', port: 1080, action: 'CREATE', changes: [] },
    {
      index: 1, tag: '出口 2', type: 'socks', protocol: 'SOCKS', server: '192.0.2.11', port: 1080, action: 'UPDATE',
      match_id: 7, match_name: '出口 2', match_by: 'name', changes: ['认证'],
    },
    { index: 2, tag: 'direct', type: 'direct', protocol: '', server: '', port: 0, action: 'DIRECT', changes: [] },
    { index: 3, tag: 'bad', type: 'socks', protocol: 'SOCKS', server: '', port: 0, action: 'INVALID', reason: '缺少 server', changes: [] },
  ]
  api.on('POST', '/api/external-proxies/import-json', (req) => {
    const b = req.body as { commit?: boolean }
    if (!b.commit) return { json: { rows } }
    return { json: { results: [], created: 1, updated: 1, failed: 0 } }
  })
  await page.goto('/external-proxies')
  await page.getByRole('button', { name: '导入 JSON' }).click()
  const dialog = page.getByRole('dialog').filter({ hasText: '从 sing-box 出站 JSON 导入' })
  await dialog.locator('textarea').fill('{"outbounds":[{"type":"socks","tag":"出口 1","server":"192.0.2.10","server_port":1080}]}')
  await dialog.getByRole('button', { name: '预览' }).click()
  await expect(dialog.getByText('缺少 server')).toBeVisible()
  // 没关联入口时,直连那一行不能勾(它不建任何记录)。
  const checks = dialog.locator('.ant-table-tbody .ant-checkbox-input')
  await expect(checks.nth(0)).toBeChecked()
  await expect(checks.nth(1)).toBeChecked()
  await expect(checks.nth(2)).toBeDisabled()
  await expect(checks.nth(3)).toBeDisabled()

  await dialog.getByRole('button', { name: '导入' }).click()
  await expect.poll(() => api.requests('POST', '/api/external-proxies/import-json').length).toBe(2)
  expect(api.requests('POST', '/api/external-proxies/import-json')[1].body).toMatchObject({
    commit: true,
    select: [0, 1],
    node_scope: null,
    attach_inbound_id: 0,
  })
})

test('下一跳是多出口入口:必须选它的一个出口,预览与提交都带上那个出口', async ({ page, api }) => {
  mockCanvas(api)
  const cands = structuredClone(CANDS) as typeof CANDS & {
    groups: { candidates: Record<string, unknown>[] }[]
  }
  cands.groups[0].candidates[0] = {
    ...cands.groups[0].candidates[0],
    egress: 'MULTI',
    egresses: [
      { id: 41, kind: 'DIRECT', name: '直连', enabled: true, deployed: true },
      { id: 42, kind: 'EXTERNAL', name: '家宽 1', target: 'EXTERNAL:9', enabled: true, deployed: true },
      { id: 43, kind: 'EXTERNAL', name: '家宽 2', target: 'EXTERNAL:10', enabled: false, deployed: true },
    ],
  }
  api.on('GET', /^\/api\/topology\/targets/, { json: cands })
  api.on('POST', '/api/topology/preview', { json: PREVIEW })
  api.on('POST', '/api/inbounds/1/chain', { json: { result: { target_deploy: null, host_deploy: null, stage: '完成', steps: [] } } })
  mockEntryForm(api)
  await page.goto('/nodes/1/entries')
  await page.getByRole('button', { name: '出口', exact: true }).first().click()
  const dialog = page.getByRole('dialog').filter({ hasText: '编辑入口「上海-alpha」' })
  await dialog.getByText('链到下一跳').click()
  await dialog.getByTestId('cand-SINGBOX:2').click()
  await dialog.getByTestId('ep-22').click()
  await expect(dialog.getByText('这是多出口入口,请选一个出口')).toBeVisible()
  await dialog.getByRole('button', { name: '保存', exact: true }).click()
  await expect(page.getByText(/出口设置还不能保存/)).toBeVisible()
  expect(api.mutations()).toHaveLength(0)
  await expect(dialog.getByTestId('eg-43').locator('input')).toBeDisabled()
  await dialog.getByTestId('eg-42').click()
  await expect(dialog.getByTestId('nexthop-preview')).toBeVisible()
  expect(api.requests('POST', '/api/topology/preview').at(-1)?.body).toMatchObject({
    target_id: 2,
    target_endpoint_id: 22,
    target_egress_id: 42,
  })
  await dialog.getByRole('button', { name: '保存', exact: true }).click()
  await page.getByRole('button', { name: '保存并下发' }).click()
  await expect.poll(() => api.requests('POST', '/api/inbounds/1/chain').length).toBe(1)
  expect(api.requests('POST', '/api/inbounds/1/chain')[0].body).toMatchObject({
    target_inbound_id: 2,
    target_endpoint_id: 22,
    target_egress_id: 42,
  })
})

test('出口列表:加链式出口用同一个下一跳选择器,保存带目标入口、地址条目与出口', async ({ page, api }) => {
  adminOnly(api)
  mockCanvas(api)
  api.on('GET', '/api/inbounds/1/egresses', { json: { ...EMPTY_VIEW, mode: 'MULTI', deployed_mode: 'MULTI' } })
  api.on('GET', /^\/api\/topology\/targets/, { json: CANDS })
  api.on('POST', '/api/topology/preview', { json: PREVIEW })
  api.on('PUT', '/api/inbounds/1/egresses', { json: { ...EMPTY_VIEW, mode: 'MULTI', needs_deploy: true, changes: [] } })
  mockEntryForm(api)
  await page.goto('/inbounds')
  const row = page.getByRole('row').filter({ hasText: '上海-alpha' }).first()
  await row.getByRole('button', { name: '更多操作' }).click()
  await page.getByRole('menuitem', { name: '出口设置' }).click()
  const dialog = page.getByRole('dialog').filter({ hasText: '编辑入口「上海-alpha」' })
  await dialog.getByText('多出口', { exact: true }).click()
  await dialog.getByTestId('egress-add-chain').click()
  const picker = page.getByRole('dialog').filter({ hasText: '加链式出口' })
  await picker.getByTestId('cand-SINGBOX:2').click()
  await expect(picker.getByRole('button', { name: '加入列表' })).toBeDisabled()
  await picker.getByTestId('ep-21').click()
  await expect(picker.getByTestId('nexthop-preview')).toBeVisible()
  await picker.getByRole('button', { name: '加入列表' }).click()
  await expect(dialog.getByText('新加坡落地 / 新加坡落地B')).toBeVisible()
  await dialog.getByRole('button', { name: '保存', exact: true }).click()
  await expect.poll(() => api.requests('PUT', '/api/inbounds/1/egresses').length).toBe(1)
  expect(api.requests('PUT', '/api/inbounds/1/egresses')[0].body).toMatchObject({
    mode: 'MULTI',
    egresses: [{ id: 0, kind: 'INBOUND', target_inbound_id: 2, target_endpoint_id: 21, target_egress_id: 0, sort_order: 1 }],
  })
})

test('新增入口:出口跟入口一个请求写进库(不先建成直连),之后问要不要现在按顺序下发', async ({ page, api }) => {
  adminOnly(api)
  mockCanvas(api)
  api.on('GET', '/api/nodes/1/addresses', { json: { items: [] } })
  api.on('GET', /^\/api\/topology\/targets/, { json: CANDS })
  api.on('POST', '/api/nodes/1/inbounds', (req) => ({
    json: { inbound: { ...(req.body as object), id: 9, node_id: 1 }, needs_deploy: true },
  }))
  api.on('PUT', '/api/inbound-endpoints/SINGBOX/9', { json: { items: [] } })
  await page.goto('/nodes/1/entries')
  await page.locator('.ant-dropdown-button').first().getByRole('button').first().click()
  const dialog = page.getByRole('dialog').filter({ hasText: '新增 sing-box 入口' })
  await dialog.getByPlaceholder('例如:洛杉矶 01-SS').fill('经新加坡出')
  await dialog.getByRole('spinbutton').first().fill('31000')
  await dialog.getByRole('button', { name: '下一步:设置出口' }).click()
  await dialog.getByText('链到下一跳').click()
  // 新建的入口还不存在:候选按「在这台机器上新建」去问后端,没有起点也就没有路径预览。
  await dialog.getByTestId('cand-SINGBOX:2').click()
  await dialog.getByTestId('ep-22').click()
  expect(api.requests('GET', /^\/api\/topology\/targets/).at(-1)?.query.get('new')).toBe('SINGBOX')
  await dialog.getByRole('button', { name: '保存', exact: true }).click()
  await expect.poll(() => api.requests('POST', '/api/nodes/1/inbounds').length).toBe(1)
  expect(api.requests('POST', '/api/nodes/1/inbounds')[0].body).toMatchObject({
    display_name: '经新加坡出',
    listen_port: 31000,
    exit: { mode: 'NEXT_HOP', next_hop: { target_kind: 'INBOUND', target_id: 2, target_endpoint_id: 22 } },
  })
  // 「稍后再下发」:入口与出口都已写进库,一个下发请求都不发。
  await page.getByRole('button', { name: '稍后再下发' }).click()
  expect(api.requests('POST', /\/chain$/)).toHaveLength(0)
})

test('多出口入口切回单出口:只换模式,出口列表原样带上(不发空列表把出口删光)', async ({ page, api }) => {
  adminOnly(api)
  mockEntryForm(api)
  api.patch('GET /api/nodes/1', (n: { inbounds: Record<string, unknown>[] }) => {
    Object.assign(n.inbounds[0], { egress_mode: 'MULTI', deployed_egress_mode: 'MULTI', egress_count: 1 })
  })
  const item = {
    id: 5, inbound_id: 1, kind: 'DIRECT', target_inbound_id: 0, target_external_id: 0, target_relay_id: 0, target_addr: null,
    target_egress_id: 0, display_name: '', sort_order: 1, enabled: true, deployed: true, target_name: '直连', target_protocol: '',
    created_at: '', updated_at: '',
  }
  api.on('GET', '/api/inbounds/1/egresses', { json: { ...EMPTY_VIEW, mode: 'MULTI', deployed_mode: 'MULTI', items: [item] } })
  api.on('PUT', '/api/inbounds/1/egresses', { json: { ...EMPTY_VIEW, needs_deploy: true, changes: [] } })
  await page.goto('/nodes/1/entries')
  await page.getByRole('button', { name: '出口', exact: true }).first().click()
  const dialog = page.getByRole('dialog').filter({ hasText: '编辑入口「上海-alpha」' })
  await expect(dialog.getByText('直连', { exact: true }).first()).toBeVisible()
  await dialog.getByText('单出口', { exact: true }).click()
  await dialog.getByRole('button', { name: '保存', exact: true }).click()
  await expect.poll(() => api.requests('PUT', '/api/inbounds/1/egresses').length).toBe(1)
  expect(api.requests('PUT', '/api/inbounds/1/egresses')[0].body).toMatchObject({
    mode: 'FIXED',
    egresses: [{ id: 5, kind: 'DIRECT', enabled: true }],
  })
  expect(api.requests('POST', '/api/inbounds/1/chain')).toHaveLength(0)
  await expect(page.getByText(/已切回单出口/)).toBeVisible()
})
