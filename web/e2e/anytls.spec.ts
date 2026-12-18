import { test, expect, adminOnly } from './support/mock'
import { mockCanvas } from './support/topologyData'

/**
 * v24 AnyTLS 入口:TLS 有三种模式,REALITY 只是其中一种。数据全部是手写的虚构值(RFC 5737、example.com),
 * 写操作一律由这里显式模拟。
 */

const ANYTLS_OPTION = {
  value: 'ANYTLS', label: 'AnyTLS', multi_egress: true, chain_landable: true, reality: false, credential: 'UUID',
}

type NodeFixture = { available_protocols?: unknown[]; inbounds: Record<string, unknown>[] }

function withAnyTLS(api: Parameters<typeof adminOnly>[0]) {
  api.patch('GET /api/nodes/1', (n: NodeFixture) => {
    n.available_protocols = [...(n.available_protocols ?? []), ANYTLS_OPTION]
  })
}

test('新增 AnyTLS 入口:默认自签证书、不出现握手目标;证书留空提交,由面板生成', async ({ page, api }) => {
  adminOnly(api)
  mockCanvas(api)
  withAnyTLS(api)
  api.on('GET', '/api/nodes/1/addresses', { json: { items: [] } })
  api.on('POST', '/api/nodes/1/inbounds', (req) => ({
    json: { inbound: { ...(req.body as object), id: 9, node_id: 1 }, needs_deploy: true },
  }))
  api.on('PUT', '/api/inbound-endpoints/SINGBOX/9', { json: { items: [] } })
  await page.goto('/nodes/1/entries')
  await page.locator('.ant-dropdown-button').first().getByRole('button').first().click()
  const dialog = page.getByRole('dialog').filter({ hasText: '新增 sing-box 入口' })
  await dialog.getByPlaceholder('例如:洛杉矶 01-SS').fill('东京 AnyTLS')
  await dialog.getByRole('spinbutton').first().fill('32000')
  await dialog.getByText('AnyTLS', { exact: true }).click()

  await expect(dialog.getByText('TLS 模式')).toBeVisible()
  await expect(dialog.locator('.ant-radio-button-wrapper-checked').filter({ hasText: '自签证书' })).toBeVisible()
  await expect(dialog.getByText('REALITY 握手目标')).toHaveCount(0)
  await expect(dialog.getByText(/要求客户端 sing-box ≥ 1\.13/)).toBeVisible()
  await expect(dialog.getByText(/不跳过证书校验/)).toBeVisible()

  await dialog.getByRole('button', { name: '保存', exact: true }).click()
  await expect.poll(() => api.requests('POST', '/api/nodes/1/inbounds').length).toBe(1)
  expect(api.requests('POST', '/api/nodes/1/inbounds')[0].body).toMatchObject({
    protocol: 'ANYTLS',
    tls_mode: 'SELF_SIGNED',
    tls_cert_pem: '',
    tls_key_pem: '',
  })
})

test('AnyTLS 正式证书:没填 SNI 与证书时不提交并说明;切到 REALITY 才出现握手目标', async ({ page, api }) => {
  adminOnly(api)
  mockCanvas(api)
  withAnyTLS(api)
  api.on('GET', '/api/nodes/1/addresses', { json: { items: [] } })
  await page.goto('/nodes/1/entries')
  await page.locator('.ant-dropdown-button').first().getByRole('button').first().click()
  const dialog = page.getByRole('dialog').filter({ hasText: '新增 sing-box 入口' })
  await dialog.getByPlaceholder('例如:洛杉矶 01-SS').fill('东京 AnyTLS')
  await dialog.getByRole('spinbutton').first().fill('32000')
  await dialog.getByText('AnyTLS', { exact: true }).click()

  await dialog.getByText('正式证书', { exact: true }).click()
  await expect(dialog.getByText('SNI 域名(证书上的域名)')).toBeVisible()
  await dialog.getByRole('button', { name: '保存', exact: true }).click()
  await expect(page.getByText('正式证书要填 SNI 域名(证书上的那个域名)')).toBeVisible()
  await dialog.getByPlaceholder('例如:cdn.example.com').fill('cdn.example.com')
  await dialog.getByRole('button', { name: '保存', exact: true }).click()
  await expect(page.getByText('正式证书要上传证书链与私钥')).toBeVisible()
  expect(api.mutations()).toHaveLength(0)

  await dialog.getByText('REALITY', { exact: true }).click()
  await expect(dialog.getByText('REALITY 握手目标')).toBeVisible()
  await expect(dialog.getByText(/Clash \/ mihomo 用不了/)).toBeVisible()
  await expect(dialog.getByText('SNI 域名(证书上的域名)')).toHaveCount(0)
})

test('编辑自签证书的 AnyTLS 入口:显示当前指纹,证书留空表示保持,tls_mode 原样回填', async ({ page, api }) => {
  adminOnly(api)
  mockCanvas(api)
  withAnyTLS(api)
  api.patch('GET /api/nodes/1', (n: NodeFixture) => {
    Object.assign(n.inbounds[0], {
      protocol: 'ANYTLS', deployed_protocol: 'ANYTLS', tls_mode: 'SELF_SIGNED', deployed_tls_mode: 'SELF_SIGNED',
      tls_server_name: 'cdn.example.com', reality_dest: '',
      tls_cert_fingerprint: 'ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12',
      tls_cert_not_after: '2036-12-18T00:00:00Z',
    })
  })
  api.on('GET', '/api/nodes/1/addresses', { json: { items: [] } })
  api.on('GET', '/api/inbound-endpoints/SINGBOX/1', { json: { items: [] } })
  api.on('PUT', '/api/inbounds/1', (req) => ({ json: { inbound: { ...(req.body as object), id: 1 }, needs_deploy: false } }))
  api.on('PUT', '/api/inbound-endpoints/SINGBOX/1', { json: { items: [] } })
  await page.goto('/nodes/1/entries')
  await page.getByRole('button', { name: '编辑', exact: true }).first().click()
  const dialog = page.getByRole('dialog').filter({ hasText: '编辑入口' })
  await expect(dialog.getByText('ab12cd34ef56ab12…')).toBeVisible()
  await expect(dialog.getByText(/到期 2036-12-18/)).toBeVisible()
  await expect(dialog.getByText('REALITY 握手目标')).toHaveCount(0)
  await dialog.getByRole('button', { name: '保存', exact: true }).click()
  await expect.poll(() => api.requests('PUT', '/api/inbounds/1').length).toBe(1)
  expect(api.requests('PUT', '/api/inbounds/1')[0].body).toMatchObject({
    protocol: 'ANYTLS',
    tls_mode: 'SELF_SIGNED',
    tls_server_name: 'cdn.example.com',
    tls_cert_pem: '',
    tls_key_pem: '',
    tls_regenerate: false,
  })
})

test('自签证书勾「重新生成」:之前填进证书栏又被藏起来的内容不跟着发出去', async ({ page, api }) => {
  adminOnly(api)
  mockCanvas(api)
  withAnyTLS(api)
  api.patch('GET /api/nodes/1', (n: NodeFixture) => {
    Object.assign(n.inbounds[0], {
      protocol: 'ANYTLS', deployed_protocol: 'ANYTLS', tls_mode: 'SELF_SIGNED', deployed_tls_mode: 'SELF_SIGNED',
      tls_server_name: 'cdn.example.com', reality_dest: '',
      tls_cert_fingerprint: 'ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12',
      tls_cert_not_after: '2036-12-18T00:00:00Z',
    })
  })
  api.on('GET', '/api/nodes/1/addresses', { json: { items: [] } })
  api.on('GET', '/api/inbound-endpoints/SINGBOX/1', { json: { items: [] } })
  api.on('PUT', '/api/inbounds/1', (req) => ({ json: { inbound: { ...(req.body as object), id: 1 }, needs_deploy: true } }))
  api.on('PUT', '/api/inbound-endpoints/SINGBOX/1', { json: { items: [] } })
  await page.goto('/nodes/1/entries')
  await page.getByRole('button', { name: '编辑', exact: true }).first().click()
  const dialog = page.getByRole('dialog').filter({ hasText: '编辑入口' })
  await dialog.locator('textarea').first().fill('-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----')
  await dialog.getByText(/重新生成/).first().click()
  await dialog.getByRole('button', { name: '保存', exact: true }).click()
  await expect.poll(() => api.requests('PUT', '/api/inbounds/1').length).toBe(1)
  expect(api.requests('PUT', '/api/inbounds/1')[0].body).toMatchObject({
    tls_regenerate: true,
    tls_cert_pem: '',
    tls_key_pem: '',
  })
})
