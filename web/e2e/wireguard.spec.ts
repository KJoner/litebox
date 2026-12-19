import { test, expect, adminOnly, portalOnly } from './support/mock'
import { mockCanvas } from './support/topologyData'

/**
 * v25 WireGuard 入口与外部 WireGuard。数据全部是手写的虚构值(RFC 5737、example.com,密钥是固定的占位串),
 * 写操作一律由这里显式模拟。
 */

const KEY = 'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA='
const WG_OPTION = {
  value: 'WIREGUARD', label: 'WireGuard', multi_egress: true, chain_landable: true, reality: false, credential: 'UUID',
}
const LOW_MEMORY = '这台机器的有效内存是 64 MiB,低于 WireGuard 入站要求的 128 MiB(不含 Swap,容器按它的内存限制算)。'

type NodeFixture = { available_protocols?: unknown[]; inbounds: Record<string, unknown>[]; [k: string]: unknown }
type Api = Parameters<typeof adminOnly>[0]

function withWG(api: Api, blocked = '') {
  adminOnly(api)
  mockCanvas(api)
  api.patch('GET /api/nodes/1', (n: NodeFixture) => {
    n.available_protocols = [...(n.available_protocols ?? []), blocked ? { ...WG_OPTION, blocked } : WG_OPTION]
  })
  api.on('GET', '/api/nodes/1/addresses', { json: { items: [] } })
}

function wgInbound(extra: Record<string, unknown> = {}) {
  return {
    protocol: 'WIREGUARD', deployed_protocol: 'WIREGUARD', reality_dest: '', tcp_fast_open: false,
    wg_public_key: KEY, deployed_wg_public_key: KEY, wg_psk: true, wg_mtu: 1380, wg_dns: '9.9.9.9', wg_ipv6: true, ...extra,
  }
}

test('内存低于门槛:WireGuard 置灰并写明具体数字,别的协议照样能选', async ({ page, api }) => {
  withWG(api, LOW_MEMORY)
  await page.goto('/nodes/1/entries')
  await page.locator('.ant-dropdown-button').first().getByRole('button').first().click()
  const dialog = page.getByRole('dialog').filter({ hasText: '新增 sing-box 入口' })
  await expect(dialog.getByRole('radio', { name: 'WireGuard' })).toBeDisabled()
  await expect(dialog.getByTestId('protocol-blocked-WIREGUARD')).toContainText('64 MiB')
  await expect(dialog.getByTestId('protocol-blocked-WIREGUARD')).toContainText('128 MiB')
  await expect(dialog.getByRole('radio', { name: 'VLESS + REALITY' })).toBeEnabled()
})

test('新增 WireGuard 入口:只出现起作用的选项,单设备限制写在表单上,请求体带四项参数', async ({ page, api }) => {
  withWG(api)
  api.on('POST', '/api/nodes/1/inbounds', (req) => ({
    json: { inbound: { ...(req.body as object), id: 9, node_id: 1 }, needs_deploy: true },
  }))
  api.on('PUT', '/api/inbound-endpoints/SINGBOX/9', { json: { items: [] } })
  await page.goto('/nodes/1/entries')
  await page.locator('.ant-dropdown-button').first().getByRole('button').first().click()
  const dialog = page.getByRole('dialog').filter({ hasText: '新增 sing-box 入口' })
  await dialog.getByPlaceholder('例如:洛杉矶 01-SS').fill('东京 WG')
  await dialog.getByText('WireGuard', { exact: true }).click()

  await expect(dialog.getByText('REALITY 握手目标')).toHaveCount(0)
  await expect(dialog.getByText(/TCP Fast Open/)).toHaveCount(0)
  await expect(dialog.getByText(/只能在一台设备上用/)).toBeVisible()
  // 服务端公钥要建好之后才有,新增时不摆一个空的。
  await expect(dialog.getByText('服务端公钥')).toHaveCount(0)

  const mtu = dialog.locator('.ant-form-item').filter({ hasText: 'MTU(0 = 自动' }).getByRole('spinbutton')
  await mtu.fill('900')
  await dialog.locator('.ant-form-item').filter({ hasText: '主机监听端口' }).getByRole('spinbutton').fill('51820')
  await dialog.getByRole('button', { name: '保存', exact: true }).click()
  await expect(page.getByText('MTU 填 0(自动)或 1280~1440')).toBeVisible()
  expect(api.mutations()).toHaveLength(0)

  await mtu.fill('1380')
  await dialog.getByPlaceholder('留空用 1.1.1.1, 8.8.8.8').fill('9.9.9.9')
  await dialog.getByText(/给客户端分配 IPv6 隧道地址/).click()
  await dialog.getByRole('button', { name: '保存', exact: true }).click()
  await expect.poll(() => api.requests('POST', '/api/nodes/1/inbounds').length).toBe(1)
  expect(api.requests('POST', '/api/nodes/1/inbounds')[0].body).toMatchObject({
    protocol: 'WIREGUARD', listen_port: 51820, wg_psk: true, wg_mtu: 1380, wg_dns: '9.9.9.9', wg_ipv6: true,
  })
})

test('刚过门槛的小内存机器:表单写明容量;大内存机器不出现这一段', async ({ page, api }) => {
  withWG(api)
  for (const [mb, shown] of [[128, true], [1024, false]] as const) {
    api.patch('GET /api/nodes/1', (n: NodeFixture) => { n.mem_limit_mb = mb })
    await page.goto('/nodes/1/entries')
    await page.locator('.ant-dropdown-button').first().getByRole('button').first().click()
    const dialog = page.getByRole('dialog').filter({ hasText: '新增 sing-box 入口' })
    await dialog.getByText('WireGuard', { exact: true }).click()
    await expect(dialog.getByText(/只能在一台设备上用/)).toBeVisible()
    const hint = dialog.getByTestId('wg-tight-memory')
    if (shown) await expect(hint).toContainText('有效内存 128 MiB')
    else await expect(hint).toHaveCount(0)
  }
})

test('编辑 WireGuard 入口:参数原样回填;换密钥先确认、取消不发请求', async ({ page, api }) => {
  withWG(api)
  api.patch('GET /api/nodes/1', (n: NodeFixture) => { Object.assign(n.inbounds[0], wgInbound()) })
  api.on('GET', '/api/inbound-endpoints/SINGBOX/1', { json: { items: [] } })
  api.on('PUT', '/api/inbounds/1', (req) => ({ json: { inbound: { ...(req.body as object), id: 1 }, needs_deploy: false } }))
  api.on('PUT', '/api/inbound-endpoints/SINGBOX/1', { json: { items: [] } })
  api.on('POST', '/api/inbounds/1/rotate-wg-key', { json: { inbound: { id: 1 }, auto_deploy: true } })
  await page.goto('/nodes/1/entries')
  await page.getByRole('button', { name: '编辑', exact: true }).first().click()
  const dialog = page.getByRole('dialog').filter({ hasText: '编辑入口' })
  await expect(dialog.getByText(KEY)).toBeVisible()

  await dialog.getByRole('button', { name: '更换密钥' }).click()
  const confirm = page.getByRole('dialog').filter({ hasText: '的服务端密钥?' })
  await expect(confirm.getByText(/旧配置全部作废/)).toBeVisible()
  await confirm.getByRole('button', { name: '取消' }).click()
  expect(api.mutations()).toHaveLength(0)

  await dialog.getByRole('button', { name: '保存', exact: true }).click()
  await expect.poll(() => api.requests('PUT', '/api/inbounds/1').length).toBe(1)
  expect(api.requests('PUT', '/api/inbounds/1')[0].body).toMatchObject({
    protocol: 'WIREGUARD', wg_psk: true, wg_mtu: 1380, wg_dns: '9.9.9.9', wg_ipv6: true,
  })

  await page.getByRole('button', { name: '编辑', exact: true }).first().click()
  await dialog.getByRole('button', { name: '更换密钥' }).click()
  await confirm.getByRole('button', { name: '更换并下发' }).click()
  await expect.poll(() => api.requests('POST', '/api/inbounds/1/rotate-wg-key').length).toBe(1)
})

test('降配之后的 WireGuard 入口:列表写明不会下发,仍能打开编辑', async ({ page, api }) => {
  withWG(api, LOW_MEMORY)
  api.patch('GET /api/nodes/1', (n: NodeFixture) => {
    Object.assign(n.inbounds[0], wgInbound({ blocked_reason: LOW_MEMORY, deployed_protocol: '', deployed_wg_public_key: '' }))
  })
  api.on('GET', '/api/inbound-endpoints/SINGBOX/1', { json: { items: [] } })
  await page.goto('/nodes/1/entries')
  await expect(page.getByText('内存不足,不会下发').first()).toBeVisible()
  await page.getByRole('button', { name: '编辑', exact: true }).first().click()
  const dialog = page.getByRole('dialog').filter({ hasText: '编辑入口' })
  await expect(dialog.getByTestId('inbound-blocked')).toContainText('64 MiB')
  await expect(dialog.getByRole('radio', { name: 'WireGuard' })).toBeEnabled()
  await expect(dialog.getByTestId('protocol-blocked-WIREGUARD')).toHaveCount(0)
})

test('外部 WireGuard:多行 .conf 原样发给解析,只能当出口、订阅开关关着', async ({ page, api }) => {
  adminOnly(api)
  const conf = `[Interface]\nPrivateKey = ${KEY}\nAddress = 10.8.0.2/32\n\n[Peer]\nPublicKey = ${KEY}\nAllowedIPs = 0.0.0.0/0\nEndpoint = 203.0.113.9:51820`
  api.on('POST', '/api/external-proxies/parse', {
    json: {
      protocol: 'WIREGUARD', protocol_label: 'WireGuard', transport: '', tls: false, dialable_by_node: true, dialable_reason: '',
      relayable: false, subscribable: false, display_name: '', server: '203.0.113.9', port: 51820, method: '', plugin: '', plugin_opts: '', has_password: false,
    },
  })
  api.on('POST', '/api/external-proxies', { json: { id: 77 } })
  await page.goto('/external-proxies?create=1')
  const dialog = page.getByRole('dialog').filter({ hasText: '添加外部代理' })
  await dialog.getByPlaceholder(/WireGuard \.conf/).fill(conf)
  await dialog.getByRole('button', { name: /解\s*析/ }).click()
  await expect.poll(() => api.requests('POST', '/api/external-proxies/parse').length).toBe(1)
  expect(api.requests('POST', '/api/external-proxies/parse')[0].body).toEqual({ uri: conf })
  await expect(dialog.getByText(/按密钥认设备/)).toBeVisible()
  await dialog.getByPlaceholder('只在管理后台出现').first().fill('家宽 WG')
  await dialog.getByRole('button', { name: /添\s*加/ }).click()
  await expect.poll(() => api.requests('POST', '/api/external-proxies').length).toBe(1)
  expect(api.requests('POST', '/api/external-proxies')[0].body).toMatchObject({
    protocol: 'WIREGUARD', uri: conf, subscription_enabled: false,
  })
})

test('门户:每条 WireGuard 线路一个下载地址,写明只能一台设备用;没有时整块不出现', async ({ page, api }) => {
  portalOnly(api)
  await page.goto('/user/subscription')
  await expect(page.getByText('节点订阅').first()).toBeVisible()
  await expect(page.getByTestId('portal-wireguard')).toHaveCount(0)

  api.patch('GET /api/portal/subscription', (d: Record<string, unknown>) => {
    d.wireguard = [{ name: '东京 WG', filename: 'lb-s1a1e0.conf', url: 'https://panel.example.com/sub/demo-token/wireguard/s1a1e0' }]
  })
  await page.reload()
  const card = page.getByTestId('portal-wireguard')
  await expect(card.getByText('东京 WG')).toBeVisible()
  await expect(card.getByText(/同一时间只能在一台设备上用/)).toBeVisible()
  await expect(card.getByRole('link', { name: /下\s*载/ })).toHaveAttribute('href', /\/wireguard\/s1a1e0$/)
})
