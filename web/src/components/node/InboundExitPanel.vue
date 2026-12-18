<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { message } from 'ant-design-vue'
import {
  api,
  ApiError,
  EXTERNAL_PROTOCOL_LABEL,
  FALLBACK_PROTOCOLS,
  chainLandable,
  multiEgressBlock,
  type ChainApplyResult,
  type EgressInput,
  type EgressKind,
  type ExternalProxy,
  type InboundEgressesView,
  type JsonImportCommit,
  type LinearChainInput,
  type LinearChainPlan,
  type NextHopPreview,
  type Node,
  type NodeInbound,
  type NodeProtocol,
  type TopoEndpoint,
} from '@/api/client'
import ProxyJsonImportModal from '@/components/external/ProxyJsonImportModal.vue'
import NextHopPicker, { type NextHopValue } from '@/components/topology/NextHopPicker.vue'
import { endpointText, familyText } from '@/components/topology/topoText'

/**
 * 一个 sing-box 入口的「出口设置」:单出口、多出口、多跳链式三种,嵌在入口表单的第二个 Tab 里。
 *
 * 原来是三个弹窗(出口 / 多出口 / 多跳),而三者回答的是同一个问题 ——「这个入口的流量从哪里出去」,
 * 分开放的话管理员要先猜该点哪一个,而且一个入口同一时刻只能处在其中一种。合在一起之后模式就是那个选择本身。
 *
 * 三种模式保存时做的事不一样,这一点不能因为合并而抹平(每种模式的说明里写清):
 *   单出口   改下一跳 / 改回直连 = 写入并按顺序下发(先落地后这台机器;改回直连时先这台机器后原来的落地)。
 *   多出口   只写库,下发这台机器之后生效(下发会重启 sing-box,由管理员挑时机)。
 *   多跳     写入整条路径,并从落地往入口逐台下发(不是跨机器的事务,逐台写出结果)。
 * 新建入口时三种都只写库:出口在建入口的同一步写进去(后端 exit),不先建成直连再改 —— 中间那一刻碰上
 * 一次顺带的下发,入口会按直连推上节点(CHAIN05)。建好之后再问要不要现在按顺序下发。
 *
 * 候选、禁用原因与完整路径都来自后端(NextHopPicker、多跳预览),与保存时的校验是同一个函数。
 */
export type ExitMode = 'SINGLE' | 'MULTI' | 'LINEAR'

export interface ExitPlan {
  /** 出口设置有没有改动 */
  changed: boolean
  /** 为什么现在不能保存;空串 = 可以 */
  blocked: string
  /** 编辑时保存会按顺序下发的话,确认框里要逐条列出的后果;空 = 只写库 */
  deployImpacts: string[]
  /** 确认框标题里用的一句话 */
  summary: string
}

export interface ExitCommitResult {
  /** 给提示用的一句话 */
  message: string
  /** 下发没完成(写库已经做了) */
  error?: string
  chain?: ChainApplyResult | null
  /** 只写库、还要下发这台机器才生效 */
  needsDeploy?: boolean
}

const props = defineProps<{
  /** null 表示新建 */
  inbound: NodeInbound | null
  node: Node
  /** 表单里当前选的协议(新建时决定能不能开多出口) */
  protocol: NodeProtocol
  /** 共享凭据的 Snell(没有逐用户身份,不能开多出口) */
  snellShared?: boolean
}>()

const emit = defineEmits<{
  /** 导入 JSON 时已经关联进这个入口(服务端已保存),调用方要刷新 */
  imported: []
}>()

const nodeLabel = computed(() => props.node.display_name || props.node.name)
const isNew = computed(() => !props.inbound)
// 能不能开多出口问后端下发的协议能力表(available_protocols),不按协议名自己判。
const multiReason = computed(() =>
  multiEgressBlock(props.protocol, !!props.snellShared, props.node.available_protocols ?? FALLBACK_PROTOCOLS),
)
const multiSupported = computed(() => multiReason.value === '')

// ---------------------------------------------------------------- 模式

const initialMode: ExitMode = props.inbound?.egress_mode === 'MULTI' ? 'MULTI' : 'SINGLE'
const mode = ref<ExitMode>(initialMode)

const multiDisabled = computed(() => {
  if (multiSupported.value || props.inbound?.egress_mode === 'MULTI') return ''
  return multiReason.value
})
const linearDisabled = computed(() => {
  if (props.inbound?.egress_mode === 'MULTI') {
    return '这个入口现在是多出口:先切到「单出口」保存一次,再来编排多跳'
  }
  return ''
})

const pendingText = computed(() => {
  const i = props.inbound
  if (!i || i.egress_mode === i.deployed_egress_mode) return ''
  return `节点上仍是${i.deployed_egress_mode === 'MULTI' ? '多出口' : '单出口'},下发后切换`
})

// ---------------------------------------------------------------- 单出口

function hopOfInbound(i: NodeInbound | null): NextHopValue | null {
  if (!i?.chain_target_kind) return null
  if (i.chain_target_kind === 'EXTERNAL') return { kind: 'EXTERNAL', id: i.chain_target_external_id, endpoint_id: 0 }
  return {
    kind: i.chain_target_kind === 'RELAY' ? 'RELAY' : 'INBOUND',
    id: i.chain_target_kind === 'RELAY' ? i.chain_target_relay_id : i.chain_target_inbound_id,
    endpoint_id: i.chain_target_addr?.endpoint_id ?? 0,
    egress_id: i.chain_target_egress_id ?? 0,
  }
}
function hopKey(v: NextHopValue | null): string {
  return v ? `${v.kind}:${v.id}:${v.endpoint_id}:${v.egress_id ?? 0}` : ''
}

const initialHop = hopOfInbound(props.inbound)
const singleKind = ref<'DIRECT' | 'HOP'>(initialHop ? 'HOP' : 'DIRECT')
const hop = ref<NextHopValue | null>(initialHop)
const hopPreview = ref<NextHopPreview | null>(null)
const picker = ref<InstanceType<typeof NextHopPicker> | null>(null)
const fromKey = computed(() => (props.inbound ? `SINGBOX:${props.inbound.id}` : ''))

const singleTarget = computed(() => (singleKind.value === 'HOP' ? hop.value : null))
// 选了「链到下一跳」却还没选完(选择器在没选完时给的是 null)也算改动 —— 否则保存会当成没动出口、悄悄跳过,
// 而管理员以为刚才那一跳已经设上了。
const singleChanged = computed(
  () => singleKind.value !== (initialHop ? 'HOP' : 'DIRECT') || hopKey(singleTarget.value) !== hopKey(initialHop),
)

const singleBlocked = computed(() => {
  if (singleKind.value === 'DIRECT') return ''
  if (!hop.value) return '请选择下一跳与连接地址(多出口入口还要选它的哪个出口)'
  // 新建时这个入口还不存在,选择器没有起点、给不出路径预览;保存时后端按同一个校验函数整体判,通不过就不建入口。
  if (isNew.value) return ''
  if (!hopPreview.value) return '正在预览完整路径'
  if (hopPreview.value.problems.length) return hopPreview.value.problems[0]
  return ''
})

// ---------------------------------------------------------------- 多出口

interface Row {
  key: string
  id: number
  kind: EgressKind
  target_external_id: number
  target_inbound_id: number
  target_relay_id: number
  target_endpoint_id: number
  target_egress_id: number
  display_name: string
  enabled: boolean
  deployed: boolean
  target_name: string
  target_protocol: string
}

const view = ref<InboundEgressesView | null>(null)
const rows = ref<Row[]>([])
const multiLoaded = ref(false)
const multiLoading = ref(false)
const multiDirty = ref(false)
const proxies = ref<ExternalProxy[]>([])
const adding = ref<number[]>([])
const selected = ref<string[]>([])
const search = ref('')
const importOpen = ref(false)
const chainOpen = ref(false)
const chainHop = ref<NextHopValue | null>(null)
const chainPreview = ref<NextHopPreview | null>(null)
let seq = 0

let multiLoad: Promise<void> | null = null
function loadMulti(force = false): Promise<void> {
  if (multiLoaded.value && !force) return Promise.resolve()
  // 正在读的时候再调一次,等同一次读完,不另起一次、也不提前返回(提前返回的话调用方拿到的是一张空列表)。
  if (multiLoad) return multiLoad
  multiLoad = doLoadMulti().finally(() => (multiLoad = null))
  return multiLoad
}

async function doLoadMulti() {
  multiLoading.value = true
  try {
    const inb = props.inbound
    const [v, px] = await Promise.all([inb ? api.inboundEgresses(inb.id) : Promise.resolve(null), api.externalProxies()])
    view.value = v
    rows.value = (v?.items ?? []).map((e) => ({
      key: `e${e.id}`,
      id: e.id,
      kind: e.kind,
      target_external_id: e.target_external_id,
      target_inbound_id: e.target_inbound_id,
      target_relay_id: e.target_relay_id,
      target_endpoint_id: e.target_addr?.endpoint_id ?? 0,
      target_egress_id: e.target_egress_id,
      display_name: e.display_name,
      enabled: e.enabled,
      deployed: e.deployed,
      target_name: e.target_name,
      target_protocol: e.target_protocol,
    }))
    proxies.value = px.items
    selected.value = []
    adding.value = []
    multiDirty.value = false
    multiLoaded.value = true
  } catch (e) {
    message.error(e instanceof ApiError ? e.message : '读取出口失败')
  } finally {
    multiLoading.value = false
  }
}

const maxEgresses = computed(() => view.value?.max_egresses ?? 64)
const nodeId = computed(() => props.node.id)

/** 能当这台机器出口的外部代理:节点拨得动、启用着、可用范围包含这台机器、还不在列表里。 */
const candidates = computed(() => {
  const used = new Set(rows.value.filter((r) => r.kind === 'EXTERNAL').map((r) => r.target_external_id))
  return proxies.value
    .filter((p) => p.status === 'ACTIVE' && p.dialable_by_node && !used.has(p.id))
    .filter((p) => !p.node_scope?.length || p.node_scope.includes(nodeId.value))
    .map((p) => ({
      value: p.id,
      label: `${p.final_display_name}(${EXTERNAL_PROTOCOL_LABEL[p.protocol] ?? p.protocol})`,
    }))
})

const hasDirect = computed(() => rows.value.some((r) => r.kind === 'DIRECT'))
const filtered = computed(() => {
  const q = search.value.trim().toLowerCase()
  if (!q) return rows.value
  return rows.value.filter((r) =>
    [r.display_name, r.target_name, r.target_protocol].some((s) => s.toLowerCase().includes(q)),
  )
})

function touch() {
  multiDirty.value = true
}

function newRow(kind: EgressKind, extID: number, name: string, proto: string): Row {
  seq++
  return {
    key: `n${seq}`,
    id: 0,
    kind,
    target_external_id: extID,
    target_inbound_id: 0,
    target_relay_id: 0,
    target_endpoint_id: 0,
    target_egress_id: 0,
    display_name: '',
    enabled: true,
    deployed: false,
    target_name: name,
    target_protocol: proto,
  }
}

function addDirect() {
  rows.value.push(newRow('DIRECT', 0, '直连', ''))
  touch()
}

function addExternal() {
  for (const id of adding.value) {
    const p = proxies.value.find((x) => x.id === id)
    if (!p) continue
    rows.value.push(newRow('EXTERNAL', id, p.final_display_name, EXTERNAL_PROTOCOL_LABEL[p.protocol] ?? p.protocol))
  }
  adding.value = []
  touch()
}

/**
 * 链式出口:这个出口的流量经本机 sing-box 链到另一个入口(或经转发链过去),在那里认证、从那里出网。
 * 候选与校验与单出口的下一跳是同一个(成环、协议、同机都由后端判);落地是多出口入口时还要选它的哪个出口。
 */
function openChain() {
  chainHop.value = null
  chainPreview.value = null
  chainOpen.value = true
}

function addChain() {
  const v = chainHop.value
  if (!v || v.kind === 'ADDRESS') return
  const name = chainPreview.value?.auth || (v.kind === 'RELAY' ? `转发 #${v.id}` : `入口 #${v.id}`)
  let row: Row
  if (v.kind === 'EXTERNAL') {
    const p = proxies.value.find((x) => x.id === v.id)
    row = newRow('EXTERNAL', v.id, p?.final_display_name ?? name, p ? EXTERNAL_PROTOCOL_LABEL[p.protocol] ?? p.protocol : '')
  } else {
    row = newRow(v.kind, 0, name, '')
    if (v.kind === 'INBOUND') row.target_inbound_id = v.id
    else row.target_relay_id = v.id
    row.target_endpoint_id = v.endpoint_id
    row.target_egress_id = v.egress_id ?? 0
  }
  rows.value.push(row)
  chainOpen.value = false
  touch()
}

function move(r: Row, d: -1 | 1) {
  const i = rows.value.indexOf(r)
  const j = i + d
  if (i < 0 || j < 0 || j >= rows.value.length) return
  const arr = rows.value.slice()
  ;[arr[i], arr[j]] = [arr[j], arr[i]]
  rows.value = arr
  touch()
}

function setEnabled(keys: string[], on: boolean) {
  for (const r of rows.value) if (keys.includes(r.key)) r.enabled = on
  touch()
}

function remove(keys: string[]) {
  rows.value = rows.value.filter((r) => !keys.includes(r.key))
  selected.value = selected.value.filter((k) => !keys.includes(k))
  touch()
}

function egressInputs(): EgressInput[] {
  return rows.value.map((r, i) => ({
    id: r.id,
    kind: r.kind,
    target_external_id: r.target_external_id,
    target_inbound_id: r.target_inbound_id,
    target_relay_id: r.target_relay_id,
    target_endpoint_id: r.target_endpoint_id,
    target_egress_id: r.target_egress_id,
    display_name: r.display_name.trim(),
    sort_order: i + 1,
    enabled: r.enabled,
  }))
}

const enabledCount = computed(() => rows.value.filter((r) => r.enabled).length)

const multiBlocked = computed(() => {
  if (!multiLoaded.value) return '正在读取出口列表'
  if (!multiSupported.value) return multiReason.value
  if (!enabledCount.value) return '多出口模式至少要有一个启用的出口'
  if (rows.value.length > maxEgresses.value) return `一个入口最多 ${maxEgresses.value} 个出口`
  return ''
})

/**
 * 导入 sing-box 出站 JSON。编辑已有入口时直接关联进它(服务端当场保存出口列表),所以有没保存的改动时不让导;
 * 新建入口时只登记外部代理,导入的那几条(以及 direct)加进这里的列表,跟着「保存」一起写进库。
 */
function onImported(r: JsonImportCommit) {
  if (props.inbound) {
    void loadMulti(true)
    emit('imported')
    return
  }
  void api.externalProxies().then((px) => {
    proxies.value = px.items
    const used = new Set(rows.value.filter((x) => x.kind === 'EXTERNAL').map((x) => x.target_external_id))
    for (const res of r.results) {
      if (res.error) continue
      if (res.action === 'DIRECT' && !hasDirect.value) rows.value.push(newRow('DIRECT', 0, '直连', ''))
      else if (res.id > 0 && !used.has(res.id)) {
        const p = proxies.value.find((x) => x.id === res.id)
        rows.value.push(newRow('EXTERNAL', res.id, p?.final_display_name ?? res.name, p ? EXTERNAL_PROTOCOL_LABEL[p.protocol] ?? p.protocol : ''))
        used.add(res.id)
      }
    }
    touch()
  })
}

const kindLabel: Record<EgressKind, string> = {
  DIRECT: '直连',
  EXTERNAL: '外部代理',
  INBOUND: '入口',
  RELAY: '转发',
}

const columns = [
  { title: '顺序', key: 'order', width: 72 },
  { title: '去向', key: 'target' },
  { title: '订阅名称', key: 'name', width: 220 },
  { title: '启用', key: 'enabled', width: 64 },
  { title: '', key: 'ops', width: 60 },
]

const rowSelection = computed(() => ({
  selectedRowKeys: selected.value,
  onChange: (keys: (string | number)[]) => (selected.value = keys as string[]),
}))

// ---------------------------------------------------------------- 多跳

/**
 * 一张卡片一跳,方向从上到下:用户连第一张(这个入口),每一跳的出口是下一张,最后一跳的出口是「落地」。
 * 最多四台机器(含落地)。这是**拓扑**:与入口列表上调订阅先后的排序是两件事。
 */
const MAX_MACHINES = 4
interface Option {
  value: number
  label: string
  nodeId: number
}
const linearNodes = ref<Node[]>([])
const linearExternals = ref<ExternalProxy[]>([])
const linearLoaded = ref(false)
const middle = ref<number[]>([])
const landingKind = ref<'INBOUND' | 'EXTERNAL'>('INBOUND')
const landingId = ref<number | null>(null)
const linearPlan = ref<LinearChainPlan | null>(null)
const previewing = ref(false)
const dragFrom = ref<number | null>(null)
const endpointsOf = ref<Record<number, TopoEndpoint[]>>({})
const epPick = ref<Record<string, number>>({})

async function loadLinear() {
  if (linearLoaded.value) return
  try {
    const [ns, ps, snap] = await Promise.all([api.nodes(), api.externalProxies(), api.topology().catch(() => null)])
    linearNodes.value = (ns.items ?? []).filter((n) => n.role !== 'RELAY' && n.id !== props.node.id)
    linearExternals.value = ps.items ?? []
    const m: Record<number, TopoEndpoint[]> = {}
    for (const e of snap?.entries ?? []) {
      if (e.kind === 'SINGBOX') m[e.id] = e.endpoints.filter((x) => !x.default)
    }
    endpointsOf.value = m
    linearLoaded.value = true
  } catch (e) {
    message.error(e instanceof ApiError ? e.message : '读取候选失败')
  }
}

/** 能当中间跳 / 落地的 sing-box 入口:另一台机器上、部署过、协议能当链式出口。 */
const inboundOptions = computed<Option[]>(() =>
  linearNodes.value.flatMap((n) =>
    (n.inbounds ?? [])
      .filter((i) => chainLandable(i.deployed_protocol, n.available_protocols))
      .map((i) => ({ value: i.id, label: `${n.display_name || n.name} / ${i.display_name}`, nodeId: n.id })),
  ),
)
const externalOptions = computed(() =>
  linearExternals.value.filter((p) => p.dialable_by_node).map((p) => ({ value: p.id, label: p.display_name })),
)

function epOptions(inboundID: number | null) {
  return (inboundID ? endpointsOf.value[inboundID] ?? [] : []).map((ep) => ({
    value: ep.id,
    label: `${endpointText(ep)} · ${familyText(ep.family)}${ep.label ? ' · ' + ep.label : ''}`,
  }))
}
const missingEndpoint = computed(() => {
  const out: string[] = []
  middle.value.forEach((id, i) => {
    if (epOptions(id).length > 1 && !epPick.value[String(i + 2)]) out.push(`第 ${i + 2} 跳`)
  })
  if (landingKind.value === 'INBOUND' && epOptions(landingId.value).length > 1 && !epPick.value.landing) out.push('落地')
  return out
})

watch([middle, landingKind, landingId, epPick], () => (linearPlan.value = null), { deep: true })

const machineCount = computed(() => 1 + middle.value.length + (landingKind.value === 'INBOUND' && landingId.value ? 1 : 0))
const canAddHop = computed(() => machineCount.value < MAX_MACHINES - (landingKind.value === 'INBOUND' && !landingId.value ? 1 : 0))

function insertAfter(i: number) {
  if (!canAddHop.value) return
  const first = inboundOptions.value[0]?.value
  if (first === undefined) return
  middle.value.splice(i + 1, 0, first)
}
function moveHop(i: number, d: -1 | 1) {
  const j = i + d
  if (j < 0 || j >= middle.value.length) return
  const arr = middle.value
  ;[arr[i], arr[j]] = [arr[j], arr[i]]
}
function removeHop(i: number) {
  middle.value.splice(i, 1)
}
function onDrop(i: number) {
  const from = dragFrom.value
  dragFrom.value = null
  if (from === null || from === i) return
  const [x] = middle.value.splice(from, 1)
  middle.value.splice(i, 0, x)
}

/** 多跳的请求体。hops[0] 是这个入口;新建时留 0,后端换成刚建出来的那个。 */
function linearBody(entryID: number): LinearChainInput | null {
  if (!landingId.value || missingEndpoint.value.length) return null
  return {
    entry_kind: 'SINGBOX',
    hops: [entryID, ...middle.value],
    landing_kind: landingKind.value,
    landing_id: landingId.value,
    hop_endpoints: [0, ...middle.value.map((_, i) => epPick.value[String(i + 2)] ?? 0)],
    landing_endpoint_id: landingKind.value === 'INBOUND' ? (epPick.value.landing ?? 0) : 0,
  }
}

async function previewLinear() {
  const b = props.inbound ? linearBody(props.inbound.id) : null
  if (!b) return
  previewing.value = true
  try {
    linearPlan.value = await api.linearChainPreview(b)
  } catch (e) {
    message.error(e instanceof ApiError ? e.message : '预览失败')
  } finally {
    previewing.value = false
  }
}

const linearBlocked = computed(() => {
  if (linearDisabled.value) return linearDisabled.value
  if (missingEndpoint.value.length) return `${missingEndpoint.value.join('、')}有多条地址,请选连哪一条`
  if (!landingId.value) return '请选择最后一跳的出口(落地)'
  // 新建时入口还不存在,没法先预览:保存时整条路径一起校验,通不过就不建入口并把原因列在这里。
  if (isNew.value) return ''
  if (!linearPlan.value) return '先「预览」多跳路径,通过之后才能保存'
  if (!linearPlan.value.ok) return linearPlan.value.problems[0] ?? '这条多跳路径通不过'
  return ''
})

const stateText: Record<string, string> = { DEPLOYED: '已下发', FAILED: '失败', NOT_RUN: '没有下发' }
/** 应用之后(逐台下发停在中途时)每一台的状态。 */
const linearApplied = ref<LinearChainPlan | null>(null)

// ---------------------------------------------------------------- 加载

watch(
  mode,
  (m) => {
    if (m === 'MULTI') void loadMulti()
    if (m === 'LINEAR') void loadLinear()
  },
  { immediate: true },
)

// ---------------------------------------------------------------- 对外:计划与执行

const changed = computed(() => {
  if (mode.value === 'LINEAR') return true
  if (mode.value !== initialMode) return true
  if (mode.value === 'MULTI') return multiDirty.value
  return singleChanged.value
})

const blocked = computed(() => {
  if (mode.value === 'SINGLE') return singleBlocked.value
  if (mode.value === 'MULTI') return multiBlocked.value
  return linearBlocked.value
})

function chainImpacts(pv: NextHopPreview): string[] {
  return [
    `实际连接 ${pv.dial},在「${pv.auth}」认证` + (pv.transparent.length ? `(经过透明转发:${pv.transparent.join(' → ')})` : ''),
    ...pv.deploys.map((d, i) => `第 ${i + 1} 步:下发 ${d.node_name} 的 ${d.component} —— ${d.why}`),
    ...pv.warnings,
    `${nodeLabel.value} 上的 sing-box 会重启,这台机器上【全部入口】的在线连接都会断开`,
    '订阅内容不变 —— 用户不会察觉这个入口后面多了一跳',
    '拨测只验证 TCP 链路可用,不验证 UDP,也不验证出口真的落在那台机器上',
  ]
}

function plan(): ExitPlan {
  const out: ExitPlan = { changed: changed.value, blocked: blocked.value, deployImpacts: [], summary: '' }
  if (!out.changed || out.blocked || isNew.value) return out
  const inb = props.inbound!
  if (mode.value === 'SINGLE') {
    const t = singleTarget.value
    if (t && hopPreview.value && (singleChanged.value || inb.egress_mode === 'MULTI')) {
      out.summary = `把出口改成 ${hopPreview.value.dial || '所选下一跳'}`
      out.deployImpacts = chainImpacts(hopPreview.value)
    } else if (!t && inb.chain_target_kind) {
      out.summary = '把出口改回本机直连'
      out.deployImpacts = [
        `${nodeLabel.value} 上的 sing-box 会重启,全部入口的在线连接都会断开`,
        '原来的认证终点那台也会重新部署一次,以撤掉这条链路的凭据',
        '之后这个入口的流量从这台机器自己的 IP 出去',
      ]
    }
  } else if (mode.value === 'LINEAR' && linearPlan.value?.ok) {
    const p = linearPlan.value
    out.summary = '应用多跳路径'
    out.deployImpacts = [
      `**按这个顺序逐台下发,每一台都会重启 sing-box、断开它上面全部入口的在线连接**:${p.deploy_order.map((s) => s.node_name).join(' → ')}`,
      '某一台下发失败就停下:它之前的机器已经换上新配置,它与之后的还没有。这不是跨机器的事务 —— 中间跳先换了出口的话,还没下发的入口的旧路径出口也跟着变了',
      ...(p.warnings ?? []),
      p.note,
    ]
  }
  return out
}

/** 新建入口时随请求一起发的出口;直连时不带。 */
function createExit(): Record<string, unknown> | undefined {
  if (mode.value === 'MULTI') return { mode: 'MULTI', egresses: egressInputs() }
  if (mode.value === 'LINEAR') return { mode: 'LINEAR', linear: linearBody(0) }
  const t = singleTarget.value
  if (!t || t.kind === 'ADDRESS') return undefined
  return {
    mode: 'NEXT_HOP',
    next_hop: { target_kind: t.kind, target_id: t.id, target_endpoint_id: t.endpoint_id, target_egress_id: t.egress_id ?? 0 },
  }
}

/** 新建成功之后,要不要提示「现在按顺序下发」:单出口链到下一跳与多跳才有顺序可言。 */
function createdNeedsOrderedDeploy(): boolean {
  return (mode.value === 'SINGLE' && !!singleTarget.value) || mode.value === 'LINEAR'
}

/** 新建成功之后按顺序下发(先落地、后入口机)。 */
async function deployCreated(inboundID: number): Promise<ExitCommitResult> {
  if (mode.value === 'LINEAR') {
    const b = linearBody(inboundID)
    if (!b) return { message: '', error: '多跳路径不完整' }
    return runLinear(b)
  }
  const t = singleTarget.value
  if (!t) return { message: '' }
  return runChain(inboundID, t, '')
}

async function runChain(inboundID: number, t: NextHopValue, revision: string): Promise<ExitCommitResult> {
  const r = await api.applyChain(inboundID, {
    target_kind: t.kind,
    target_inbound_id: t.kind === 'INBOUND' ? t.id : 0,
    target_external_id: t.kind === 'EXTERNAL' ? t.id : 0,
    target_relay_id: t.kind === 'RELAY' ? t.id : 0,
    target_endpoint_id: t.endpoint_id,
    target_egress_id: t.egress_id ?? 0,
    revision,
  })
  return { message: '出口已切换', error: r.error, chain: r.result ?? null }
}

async function runLinear(b: LinearChainInput): Promise<ExitCommitResult> {
  try {
    await api.linearChainApply(b)
    return { message: '多跳路径已写入并逐台下发' }
  } catch (e) {
    if (e instanceof ApiError && e.status === 409 && e.payload && typeof e.payload === 'object') {
      linearPlan.value = e.payload as LinearChainPlan
      return { message: '', error: '路径通不过,一段都没有写入' }
    }
    if (e instanceof ApiError && e.status === 502 && e.payload && typeof e.payload === 'object' && 'plan' in e.payload) {
      // 路径已经写进库,逐台下发停在中途:把每一台的状态摆出来,修好之后再应用一次同一条路径。
      linearApplied.value = (e.payload as { plan: LinearChainPlan }).plan
      return { message: '', error: '逐台下发停在中途,每台机器的状态见「出口设置」' }
    }
    throw e
  }
}

/**
 * 编辑已有入口时保存出口。离开多出口要先切回单出口(只写库),再按新模式做;
 * 那一步改了拓扑,随后的下发不再拿预览时的修订号去比(比了一定对不上)。
 */
async function commitEdit(): Promise<ExitCommitResult> {
  const inb = props.inbound
  if (!inb || !changed.value) return { message: '' }
  if (mode.value === 'MULTI') {
    const r = await api.saveInboundEgresses(inb.id, {
      mode: 'MULTI',
      egresses: egressInputs(),
      replace_chain: !!inb.chain_target_kind,
    })
    multiDirty.value = false
    return {
      message: r.needs_deploy ? '出口已保存。下发这台机器的 sing-box 之后生效,订阅里的节点随之变化' : '出口已保存',
      needsDeploy: !!r.needs_deploy,
    }
  }
  let revision = ''
  if (inb.egress_mode === 'MULTI') {
    // 切回单出口时出口列表原样留着(只换模式)。**列表没读到就不能发**:发一张空列表等于把这个入口的出口全删了。
    await loadMulti()
    if (!multiLoaded.value) return { message: '', error: '读不到原来的出口列表,出口没有改' }
    await api.saveInboundEgresses(inb.id, { mode: 'FIXED', egresses: egressInputs() })
  } else if (mode.value === 'SINGLE') {
    revision = hopPreview.value?.revision ?? ''
  }
  if (mode.value === 'LINEAR') {
    const b = linearBody(inb.id)
    if (!b) return { message: '', error: '多跳路径不完整' }
    return runLinear(b)
  }
  const t = singleTarget.value
  if (t && (singleChanged.value || inb.egress_mode === 'MULTI')) {
    try {
      return await runChain(inb.id, t, revision)
    } catch (e) {
      if (e instanceof ApiError && e.code === 'STALE_PREVIEW') {
        void picker.value?.reload()
        return { message: '', error: '预览之后链路数据变过了,请在「出口设置」里重新确认' }
      }
      throw e
    }
  }
  if (!t && inb.chain_target_kind) {
    const r = await api.clearChain(inb.id)
    return { message: '已改回本机直连', error: r.error, chain: r.result ?? null }
  }
  return { message: '已切回单出口(本机直连)。下发这台机器之后生效', needsDeploy: true }
}

/** 新建时多跳路径通不过(409):把后端的逐段结论摆出来。 */
function showLinearPlan(p: LinearChainPlan) {
  mode.value = 'LINEAR'
  linearPlan.value = p
}

defineExpose({ plan, createExit, createdNeedsOrderedDeploy, deployCreated, commitEdit, showLinearPlan })

const modeHint = computed(() => {
  if (mode.value === 'SINGLE') {
    return isNew.value
      ? '这个入口只有一个去向:本机直连,或者链到另一台机器的入口、一条透明转发规则、一条外部代理。新建时出口跟入口一起写进库,保存之后会问要不要现在按顺序下发(先落地,后这台机器)。'
      : '这个入口只有一个去向:本机直连,或者链到另一台机器的入口、一条透明转发规则、一条外部代理。改了去向,保存时写入并按顺序下发(先落地,后这台机器;改回直连时先这台机器,后原来的落地),之前会再确认一次。订阅内容不变。'
  }
  if (mode.value === 'MULTI') {
    return '同一个端口按凭据分到不同出口,不加端口。每个出口给每个用户一份独立凭据,订阅里每个出口一条节点;认不出的连接直接拒绝,不会回落到直连。改外部代理的地址或认证不会换掉用户手上的凭据。保存只写库,下发这台机器之后生效(会重启 sing-box,自己挑时机)。'
  }
  return isNew.value
    ? '按顺序编排 这个入口 → 中间跳 → 落地(最多四台机器)。新建时入口还不存在,没法先预览:保存时整条路径一起校验,通不过就不建入口并在这里列出原因;建好之后会问要不要现在逐台下发。'
    : '按顺序编排 这个入口 → 中间跳 → 落地(最多四台机器)。先「预览」逐段校验,通过之后保存:写入整条路径,并从落地往入口逐台下发(每台都会重启 sing-box)。'
})
</script>

<template>
  <div class="iex">
    <div class="iex__mode">
      <a-radio-group v-model:value="mode" button-style="solid" size="small" data-testid="exit-mode">
        <a-radio-button value="SINGLE">单出口</a-radio-button>
        <a-radio-button value="MULTI" :disabled="!!multiDisabled" :title="multiDisabled">多出口</a-radio-button>
        <a-radio-button value="LINEAR" :disabled="!!linearDisabled" :title="linearDisabled">多跳链式</a-radio-button>
      </a-radio-group>
      <span v-if="pendingText" class="iex__pending">{{ pendingText }}</span>
    </div>
    <p class="iex__hint">{{ modeHint }}</p>
    <p v-if="multiDisabled" class="iex__hint">多出口不可用:{{ multiDisabled }}</p>

    <!-- ---------------- 单出口 ---------------- -->
    <template v-if="mode === 'SINGLE'">
      <a-radio-group v-model:value="singleKind" class="iex__single">
        <a-radio value="DIRECT">本机直连(从 {{ nodeLabel }} 自己的 IP 出去)</a-radio>
        <a-radio value="HOP">链到下一跳</a-radio>
      </a-radio-group>
      <template v-if="singleKind === 'HOP'">
        <NextHopPicker
          v-if="inbound"
          ref="picker"
          v-model="hop"
          :from="fromKey"
          @preview="(p) => (hopPreview = p)"
        />
        <NextHopPicker
          v-else
          ref="picker"
          v-model="hop"
          new-kind="SINGBOX"
          :new-node="node.id"
          @preview="(p) => (hopPreview = p)"
        />
        <p v-if="singleBlocked && hop" class="iex__warn">{{ singleBlocked }}</p>
      </template>
      <div v-if="inbound?.chain_target_kind" class="iex__now">
        当前链路凭据 <span class="lb-mono">{{ inbound.chain_code || '—' }}</span>
      </div>
    </template>

    <!-- ---------------- 多出口 ---------------- -->
    <a-spin v-else-if="mode === 'MULTI'" :spinning="multiLoading">
      <p v-if="inbound?.chain_target_kind" class="iex__hint">
        这个入口现在链着一个固定出口:保存为多出口时一并解除它(同一步写库),原来的落地上那份链路凭据保留到这台机器下发成功为止。
      </p>
      <div class="iex__bar">
        <a-input-search v-model:value="search" size="small" placeholder="搜索出口" allow-clear class="iex__search" />
        <a-button size="small" :disabled="hasDirect" @click="addDirect">加直连</a-button>
        <a-select
          v-model:value="adding"
          mode="multiple"
          size="small"
          class="iex__pick"
          :options="candidates"
          :max-tag-count="2"
          placeholder="选外部代理"
          option-filter-prop="label"
        />
        <a-button size="small" :disabled="!adding.length" @click="addExternal">添加</a-button>
        <a-button size="small" data-testid="egress-add-chain" @click="openChain">加链式出口</a-button>
        <a-button
          size="small"
          :disabled="!!inbound && multiDirty"
          :title="inbound && multiDirty ? '先保存当前改动' : '粘贴 sing-box 出站 JSON,导入后直接加进这个入口'"
          @click="importOpen = true"
        >
          导入 JSON
        </a-button>
      </div>
      <div v-if="selected.length" class="iex__batch">
        已选 {{ selected.length }} 个
        <a-button size="small" type="link" @click="setEnabled(selected, true)">启用</a-button>
        <a-button size="small" type="link" @click="setEnabled(selected, false)">停用</a-button>
        <a-button size="small" type="link" danger @click="remove(selected)">移除</a-button>
      </div>
      <a-table
        size="small"
        :columns="columns"
        :data-source="filtered"
        row-key="key"
        :pagination="false"
        :scroll="{ y: 300 }"
        :row-selection="rowSelection"
      >
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'order'">
            <a-button size="small" type="text" :disabled="!!search" aria-label="上移" @click="move(record as Row, -1)">↑</a-button>
            <a-button size="small" type="text" :disabled="!!search" aria-label="下移" @click="move(record as Row, 1)">↓</a-button>
          </template>
          <template v-else-if="column.key === 'target'">
            <span class="lb-chip">{{ kindLabel[record.kind as EgressKind] }}</span>
            {{ record.target_name }}
            <span v-if="record.target_protocol" class="iex__sub">{{ record.target_protocol }}</span>
            <span v-if="record.id && !record.deployed" class="iex__sub">未生效</span>
            <span v-if="!record.id" class="iex__sub">新增</span>
          </template>
          <template v-else-if="column.key === 'name'">
            <a-input
              v-model:value="record.display_name"
              size="small"
              :maxlength="64"
              placeholder="留空:地址条目名-去向名"
              @change="touch"
            />
          </template>
          <template v-else-if="column.key === 'enabled'">
            <a-switch v-model:checked="record.enabled" size="small" @change="touch" />
          </template>
          <template v-else-if="column.key === 'ops'">
            <a-button size="small" type="link" danger @click="remove([record.key])">移除</a-button>
          </template>
        </template>
      </a-table>
      <p v-if="multiBlocked && multiLoaded" class="iex__warn">{{ multiBlocked }}</p>
    </a-spin>

    <!-- ---------------- 多跳 ---------------- -->
    <div v-else class="lc">
      <p v-if="linearDisabled" class="iex__warn">{{ linearDisabled }}</p>
      <div class="lc__hint">
        从上到下依次经过:用户连第一张卡片,每一跳的出口是下一张。最多 {{ MAX_MACHINES }} 台机器(含落地),现在 {{ machineCount }} 台。
      </div>
      <ol class="lc__list">
        <li class="lc__card lc__card--fixed">
          <span class="lc__no">1</span>
          <span class="lc__name">{{ nodeLabel }} / {{ inbound?.display_name || '这个新入口' }}</span>
          <span class="lc__tag">入口</span>
          <a-button size="small" :disabled="!canAddHop" @click="insertAfter(-1)">后面插一跳</a-button>
        </li>
        <li
          v-for="(id, i) in middle"
          :key="i + '-' + id"
          class="lc__card"
          draggable="true"
          @dragstart="dragFrom = i"
          @dragover.prevent
          @drop="onDrop(i)"
        >
          <span class="lc__no" aria-hidden="true">⠿ {{ i + 2 }}</span>
          <a-select
            v-model:value="middle[i]"
            :options="inboundOptions"
            size="small"
            show-search
            option-filter-prop="label"
            class="lc__select"
            :aria-label="`第 ${i + 2} 跳`"
          />
          <a-select
            v-if="epOptions(id).length > 1"
            v-model:value="epPick[String(i + 2)]"
            :options="epOptions(id)"
            size="small"
            placeholder="连它的哪一条地址"
            class="lc__select"
            :aria-label="`第 ${i + 2} 跳的连接地址`"
          />
          <a-button size="small" :disabled="i === 0" :aria-label="`第 ${i + 2} 跳上移`" @click="moveHop(i, -1)">↑</a-button>
          <a-button size="small" :disabled="i === middle.length - 1" :aria-label="`第 ${i + 2} 跳下移`" @click="moveHop(i, 1)">↓</a-button>
          <a-button size="small" :disabled="!canAddHop" @click="insertAfter(i)">后面插一跳</a-button>
          <a-button size="small" danger @click="removeHop(i)">删掉</a-button>
        </li>
        <li class="lc__card lc__card--landing">
          <span class="lc__no">落地</span>
          <a-radio-group v-model:value="landingKind" size="small" @change="landingId = null">
            <a-radio-button value="INBOUND">另一台机器的入口</a-radio-button>
            <a-radio-button value="EXTERNAL">外部代理</a-radio-button>
          </a-radio-group>
          <a-select
            v-model:value="landingId"
            :options="landingKind === 'INBOUND' ? inboundOptions : externalOptions"
            size="small"
            show-search
            option-filter-prop="label"
            placeholder="选择最后一跳的出口"
            class="lc__select"
            aria-label="落地"
          />
          <a-select
            v-if="landingKind === 'INBOUND' && epOptions(landingId).length > 1"
            v-model:value="epPick.landing"
            :options="epOptions(landingId)"
            size="small"
            placeholder="连它的哪一条地址"
            class="lc__select"
            aria-label="落地的连接地址"
          />
        </li>
      </ol>

      <div v-if="inbound" class="lc__foot">
        <a-button size="small" :disabled="!!missingEndpoint.length || !landingId || !!linearDisabled" :loading="previewing" @click="previewLinear">
          预览
        </a-button>
        <span v-if="linearBlocked && !linearPlan" class="lc__hint">{{ linearBlocked }}</span>
      </div>

      <template v-if="linearPlan">
        <ul class="lc__segs">
          <li v-for="(s, i) in linearPlan.segments" :key="i" :class="{ lc__bad: s.error }">
            第 {{ i + 1 }} 段:{{ s.from_node }} / {{ s.from_name }} → {{ s.to_name }}
            <span v-if="s.error">—— {{ s.error }}</span>
          </li>
        </ul>
        <div
          v-for="p in linearPlan.problems.filter((x) => !linearPlan!.segments.some((s) => s.error && x.includes(s.error)))"
          :key="p"
          class="lc__bad"
        >
          {{ p }}
        </div>
        <div v-for="w in linearPlan.warnings ?? []" :key="w" class="lc__warn">{{ w }}</div>
        <div v-if="linearPlan.ok" class="lc__ok">
          可以保存。下发顺序(从落地到入口):{{ linearPlan.deploy_order.map((s) => s.node_name).join(' → ') }}。{{ linearPlan.note }}
        </div>
      </template>
      <template v-if="linearApplied">
        <div class="lc__hint">路径已经写入。逐台下发的结果(从落地到入口):</div>
        <ul class="lc__segs">
          <li v-for="s in linearApplied.deploy_order" :key="s.node_id" :class="{ lc__bad: s.state === 'FAILED' }">
            {{ s.node_name }}:{{ stateText[s.state ?? ''] ?? '未知' }}<span v-if="s.error">({{ s.error }})</span>
          </li>
        </ul>
        <div class="lc__warn">
          已下发的机器上是新配置;没下发的入口仍把流量送往它原来的下一跳 —— 那一跳要是已经下发,旧路径的出口也变了。
          修好之后再保存一次同一条路径。
        </div>
      </template>
    </div>

    <a-modal
      v-model:open="chainOpen"
      title="加链式出口"
      width="720px"
      ok-text="加入列表"
      :ok-button-props="{ disabled: !chainHop || chainHop.kind === 'ADDRESS' }"
      destroy-on-close
      @ok="addChain"
    >
      <p class="iex__hint">
        这个出口的流量经本机 sing-box 链到下面选的入口,在那里认证、从那里出网。链路凭据是这个入口自己的,
        保存之后要先下发落地、再下发这台机器(入口的「下发」会按顺序检查)。
      </p>
      <template v-if="chainOpen">
        <NextHopPicker v-if="inbound" v-model="chainHop" :from="`SINGBOX:${inbound.id}`" @preview="(p) => (chainPreview = p)" />
        <NextHopPicker v-else v-model="chainHop" new-kind="SINGBOX" :new-node="node.id" @preview="(p) => (chainPreview = p)" />
      </template>
    </a-modal>

    <ProxyJsonImportModal
      v-model:open="importOpen"
      :attach-inbound-id="inbound?.id ?? 0"
      :attach-label="inbound?.display_name ?? ''"
      :collect="!inbound"
      :node-id="nodeId"
      @done="onImported"
    />
  </div>
</template>

<style scoped>
.iex__mode {
  display: flex;
  align-items: center;
  gap: var(--sp-3);
  margin-bottom: 8px;
}
.iex__pending {
  font-size: var(--fs-xs);
  color: var(--warn);
}
.iex__hint {
  margin: 0 0 12px;
  font-size: var(--fs-xs);
  line-height: 1.6;
  color: var(--text3);
}
.iex__warn {
  margin: 8px 0 0;
  font-size: var(--fs-xs);
  line-height: 1.6;
  color: var(--bad);
}
.iex__single {
  display: flex;
  flex-direction: column;
  gap: 6px;
  margin-bottom: 12px;
}
.iex__now {
  margin-top: 12px;
  font-size: var(--fs-xs);
  color: var(--text3);
}
.iex__bar {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: var(--sp-2);
  margin-bottom: 8px;
}
.iex__search {
  width: 180px;
}
.iex__pick {
  min-width: 220px;
  flex: 1;
}
.iex__batch {
  margin-bottom: 6px;
  font-size: var(--fs-xs);
  color: var(--text2);
}
.iex__sub {
  margin-left: 6px;
  font-size: var(--fs-xs);
  color: var(--text3);
}

.lc {
  display: flex;
  flex-direction: column;
  gap: var(--sp-3);
}
.lc__list {
  list-style: none;
  margin: 0;
  padding: 0;
  display: flex;
  flex-direction: column;
  gap: var(--sp-2);
}
.lc__card {
  display: flex;
  align-items: center;
  gap: var(--sp-2);
  flex-wrap: wrap;
  padding: var(--sp-2) var(--sp-3);
  border: 1px solid var(--border);
  border-radius: var(--r-md);
  background: var(--surface);
}
.lc__card--fixed,
.lc__card--landing {
  background: var(--surface2);
}
.lc__no {
  min-width: 36px;
  font-size: var(--fs-xs);
  color: var(--text2);
  cursor: grab;
}
.lc__name {
  flex: 1;
  min-width: 0;
}
.lc__tag {
  font-size: var(--fs-xs);
  color: var(--text2);
}
.lc__select {
  flex: 1;
  min-width: 200px;
}
.lc__hint {
  font-size: var(--fs-xs);
  color: var(--text2);
}
.lc__foot {
  display: flex;
  align-items: center;
  gap: var(--sp-3);
}
.lc__segs {
  margin: 0;
  padding-left: var(--sp-4);
  font-size: var(--fs-sm);
}
.lc__bad {
  color: var(--bad);
  font-size: var(--fs-sm);
}
.lc__ok {
  color: var(--ok);
  font-size: var(--fs-sm);
}
.lc__warn {
  color: var(--warn);
  font-size: var(--fs-sm);
}
</style>
