<script setup lang="ts">
import { useAgentLive } from '@/composables/useAgentLive'
import NodeQuotaSourcePanel from '@/components/node/NodeQuotaSourcePanel.vue'
import NodeAgentCard from '@/components/node/NodeAgentCard.vue'
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { message, Modal } from 'ant-design-vue'
import {
  api,
  ApiError,
  MEM_LIMIT_SOURCE_LABEL,
  PROTOCOL_LABEL,
  type AccessTier,
  type ConfigDiff,
  type DailyPoint,
  type DeployResult,
  type MieruInbound,
  type DeploymentRecord,
  type Node,
  type NodeCycleUsage,
  type NodeTrafficSeries,
  type NodeHealth,
  type NodeMetrics,
  type ProbeResult,
  type TuneReport,
} from '@/api/client'
import { formatBytes, formatDuration, formatUTCTime, shortHash } from '@/utils/format'
import DeployStepList from '@/components/DeployStepList.vue'
import MetricsChart from '@/components/MetricsChart.vue'
import NodeTuningPanel from '@/components/node/NodeTuningPanel.vue'
import NodeEntriesPanel from '@/components/node/NodeEntriesPanel.vue'
import NodeFormModal from '@/components/node/NodeFormModal.vue'
import ExpiryModal from '@/components/expiry/ExpiryModal.vue'
import NodeNetworkPanel from '@/components/node/NodeNetworkPanel.vue'
import NodeOpProgressModal from '@/components/node/NodeOpProgressModal.vue'
import { useNodeRecheck } from '@/components/node/useNodeRecheck'
import CloudInstanceCard from '@/components/cloud/CloudInstanceCard.vue'
import {
  LbEmptyState,
  LbIcon,
  LbInfoTip,
  LbNameConfirm,
  LbQuotaBar,
  LbSparkline,
  LbStatusTag,
  LbTimeText,
  configStatusMeta,
  lbDangerConfirm,
  type LbPoint,
  type LbStatusMeta,
} from '@/components/lb'
import { configState, isPreChange, needsDeploy, nodeBadges } from '@/components/lb/derive'
import { expiryStatusMeta, expiryText } from '@/components/expiry/expiryMeta'
import { confirmDeployNode } from '@/components/node/nodeOps'
import { inboundProtocolMeta } from '@/components/node/inboundOps'
import { bootstrapNotes } from '@/components/node/bootstrapNotes'
import { useNarrow } from '@/composables/useNarrow'
import { color, threshold, usageColor } from '@/theme/tokens'

/**
 * 节点详情页。
 *
 * 原来是一个 720 宽的抽屉,现在铺满整页 —— 抽屉里塞不下一个可增删改的入口列表,
 * 而「这台机器对外提供哪些入口」正是节点详情要回答的第一个问题。
 * 整页还带来一件抽屉给不了的东西:地址可以分享,`/nodes/3/entries`
 * 直接打开那台机器的入口列表。
 *
 * 按钮仍然分三层,层次比抽屉时期更要紧 —— 页面宽了之后按钮更容易挨在一起:
 *   只读检查(6 个)  常驻工具条,结果一律弹窗呈现。点错了最坏结果是白等几秒。
 *   部署            唯一的主按钮 —— 它是这个页面存在的理由。
 *   会改变节点的     全部进「⋯」,不可逆的四项在分隔线之下。
 *
 * **只读检查的结果全部走弹窗**,不再在工具条下方占一块。那一块会把 Tab 整个
 * 推下去,而检查结果是看完就走的东西 —— 让它挤占常驻内容的位置,
 * 等于每做一次检查都要重新找一遍自己刚才在看哪个 Tab。
 */
const route = useRoute()
const router = useRouter()

const tiers = ref<AccessTier[]>([])
/** 路由参数是字符串;非法值按「没有这个节点」处理,由 loadError 呈现。 */
const nodeId = computed(() => {
  const raw = Number(route.params.id)
  return Number.isFinite(raw) && raw > 0 ? raw : null
})

/**
 * 抽屉宽度。窄屏必须占满,不能固定 720 ——
 * 390 宽的屏幕上,固定宽度会让内容左半边整个滑出可视区,
 * 而抽屉里横向滚动条并不明显,看起来就是"字被切掉了一半"。
 */
const narrow = useNarrow()

const node = ref<Node | null>(null)
const loading = ref(false)
const loadError = ref<{ message: string; status?: number; at: string } | null>(null)
/**
 * 当前 Tab 与地址栏同步。
 *
 * 整页之后地址是可以分享的,而「打开某台机器的入口列表」正是最常被转述的
 * 一件事 —— 只记住 /nodes/3 的话,对方点开落在概览上,还得再找一次。
 * 非法的 tab 名回落到概览,不显示一个空白页。
 */
const TABS = ['overview', 'metrics', 'network', 'deploys', 'traffic', 'entries'] as const
const tab = ref<string>(
  TABS.includes(String(route.params.tab) as (typeof TABS)[number])
    ? String(route.params.tab)
    : 'overview',
)

// 概览与实时流量自动订阅。资源页的历史区间保持低频，按需开启当前值。
const resourceLive = ref(false)
const livePaused = ref(false)
const pageVisible = ref(!document.hidden)
function syncVisibility() { pageVisible.value = !document.hidden }
onMounted(() => document.addEventListener('visibilitychange', syncVisibility))
onBeforeUnmount(() => document.removeEventListener('visibilitychange', syncVisibility))
const agentLive = useAgentLive(() => {
  const watching = tab.value === 'overview' || (tab.value === 'traffic' && !livePaused.value) ||
    (tab.value === 'metrics' && resourceLive.value)
  return nodeId.value && watching ? [nodeId.value] : []
}, 1)
const activeAgent = computed(() => nodeId.value ? agentLive.value[nodeId.value] : undefined)

function syncTabToRoute(key: unknown) {
  // replace 而不是 push:切 Tab 不该在浏览器历史里堆一层,
  // 否则连点五个 Tab 之后要按五次后退才回得到列表。
  router.replace({ name: 'node-detail', params: { id: String(nodeId.value), tab: String(key) } })
}

/** 页面内部跳 Tab 也要同步地址:v-model 只在用户点 Tab 时触发 @change。 */
function goTab(key: (typeof TABS)[number]) {
  tab.value = key
  syncTabToRoute(key)
}

/** 编辑表单由本页托管 —— 抽屉时期它挂在列表页上,而现在列表页不再知道谁被打开了。 */
const editOpen = ref(false)
/** 「续费 / 修改到期时间」弹窗(V20)。 */
const expiryOpen = ref(false)
/** 管理地址变更后的全面重检(V20)。 */
const recheck = useNodeRecheck(() => reload())
const tierLoadError = ref(false)

const deployments = ref<DeploymentRecord[]>([])
/**
 * 部署记录读失败。原来失败时清成空列表,页面写着「还没有部署记录」,概览上那条
 * 「最近一次部署失败」的横幅也跟着消失 —— 读不到被说成了没有。失败时保留上一次的结果。
 */
const deploymentsError = ref(false)
const daily = ref<DailyPoint[]>([])
const cycle = ref<NodeCycleUsage | null>(null)
const trafficError = ref(false)
/**
 * 这台机器是否被面板计流量。中转主机为 false。
 *
 * 与 trafficError 分开:一个是「读不到」,一个是「本来就不计」——
 * 前者要重试,后者重试一万次也不会有数字。混成一种的表现是
 * 中转机的详情页上永远挂着一个红叉和一个没用的重试按钮。
 */
const metered = ref(true)
const notMeteredReason = ref('')

// ---------- 流量 Tab:粒度切换 + 主机流量 + 实时曲线(V15) ----------

type Granularity = 'hour' | 'day' | 'month'
const granularity = ref<Granularity>('day')
const series = ref<NodeTrafficSeries | null>(null)
const seriesError = ref(false)

async function loadSeries(id: number) {
  seriesError.value = false
  try {
    series.value = await api.nodeTrafficSeries(id, granularity.value)
  } catch {
    series.value = null
    seriesError.value = true
  }
}
watch(granularity, () => {
  if (nodeId.value !== null) void loadSeries(nodeId.value)
})

/** 桶的窗口:小时 48 个、日 30 个、月 12 个,与后端默认 limit 一致。缺的桶传 null。 */
const bucketCount: Record<Granularity, number> = { hour: 48, day: 30, month: 12 }
const isoNoMs = (d: Date) => d.toISOString().replace(/\.\d{3}Z$/, 'Z')
function bucketKeys(g: Granularity): string[] {
  const now = new Date()
  const out: string[] = []
  for (let i = bucketCount[g] - 1; i >= 0; i--) {
    let d: Date
    if (g === 'hour') {
      d = new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate(), now.getUTCHours() - i))
    } else if (g === 'day') {
      d = new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate() - i))
    } else {
      d = new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth() - i, 1))
    }
    out.push(isoNoMs(d))
  }
  return out
}
/**
 * 主机流量的桶按节点本机时区切(vnstat 的日桶是本地午夜),而这里的键是 UTC 边界。
 * 取最近的边界对齐:UTC+8 的午夜是前一天 16:00Z,四舍五入到下一个 UTC 午夜,
 * 正好是同一个日历日。不对齐的话,时区不是 UTC 的机器整列都是空心柱。
 */
function normalizeAt(at: string, g: Granularity): string {
  const t = new Date(at).getTime()
  if (g === 'hour') return isoNoMs(new Date(Math.round(t / 3600000) * 3600000))
  if (g === 'day') return isoNoMs(new Date(Math.round(t / 86400000) * 86400000))
  const d = new Date(t + 12 * 3600000)
  return isoNoMs(new Date(Date.UTC(d.getUTCFullYear(), d.getUTCMonth(), 1)))
}
const proxyPoints = computed<LbPoint[]>(() => {
  const byKey = new Map((series.value?.proxy ?? []).map((p) => [p.at, p.total]))
  return bucketKeys(granularity.value).map((k) => ({
    at: k,
    value: byKey.has(k) ? (byKey.get(k) as number) : null,
  }))
})
const hostPoints = computed<LbPoint[]>(() => {
  const g = granularity.value
  const byKey = new Map((series.value?.host ?? []).map((p) => [normalizeAt(p.at, g), p.total]))
  return bucketKeys(g).map((k) => ({ at: k, value: byKey.has(k) ? (byKey.get(k) as number) : null }))
})
function bucketLabel(at: string): string {
  const d = new Date(at)
  const mm = String(d.getUTCMonth() + 1).padStart(2, '0')
  const dd = String(d.getUTCDate()).padStart(2, '0')
  const hh = String(d.getUTCHours()).padStart(2, '0')
  if (granularity.value === 'hour') return `${mm}-${dd} ${hh}:00 UTC`
  if (granularity.value === 'day') return `${d.getUTCFullYear()}-${mm}-${dd}`
  return `${d.getUTCFullYear()}-${mm}`
}
const granularityNote = computed(
  () =>
    ({
      hour: '近 48 小时 · 按 UTC 小时聚合',
      day: '近 30 天 · 按 UTC 日聚合',
      month: '近 12 个月 · 按 UTC 月聚合',
    })[granularity.value],
)

/**
 * 实时曲线。**只在流量 Tab 打开时读,2 分钟没有页面操作就停。**
 *
 * 优先读取 Agent 的共享计数器，未安装、过期或网卡采集异常时才回退 SSH。
 * 切换来源、网卡或节点就重建基线，防止跨网卡产生流量尖峰。
 */
const liveSamples = ref<{ at: number; rx: number; tx: number }[]>([])

const liveError = ref('')
const liveIface = ref('')
let liveTimer: ReturnType<typeof setTimeout> | null = null
let liveInFlight = false
let lastActivity = Date.now()
const LIVE_INTERVAL_MS = 2000
const LIVE_IDLE_MS = 120000
const LIVE_WINDOW = 60
const activityEvents = ['mousemove', 'keydown', 'click', 'scroll', 'touchstart'] as const
function noteActivity() {
  lastActivity = Date.now()
}
async function livePoll() {
  liveTimer = null
  if (tab.value !== 'traffic' || nodeId.value === null || !pageVisible.value) return
  if (Date.now() - lastActivity > LIVE_IDLE_MS) {
    livePaused.value = true
    return
  }
  if (!liveInFlight) {
    liveInFlight = true
    try {
      const id = nodeId.value
      const a = activeAgent.value
      const s = a && !((a.frame.err ?? 0) & 4)
        ? { at: new Date(a.frame.t).toISOString(), iface: a.info.network, rx_bytes: a.frame.x, tx_bytes: a.frame.y }
        : await api.nodeHostTrafficLive(id)
      if (nodeId.value !== id || tab.value !== 'traffic' || !pageVisible.value) return
      if (liveIface.value !== s.iface || a?.frame.reset) liveSamples.value = []
      liveIface.value = s.iface
      liveError.value = ''
      if (liveSamples.value.at(-1)?.at !== new Date(s.at).getTime()) liveSamples.value = [
        ...liveSamples.value,
        { at: new Date(s.at).getTime(), rx: s.rx_bytes, tx: s.tx_bytes },
      ].slice(-(LIVE_WINDOW + 1))
    } catch (e) {
      liveError.value = e instanceof ApiError ? e.message : '读取失败'
    } finally {
      liveInFlight = false
    }
  }
  liveTimer = setTimeout(livePoll, activeAgent.value ? 1000 : LIVE_INTERVAL_MS)
}
function startLive() {
  if (liveTimer) return
  livePaused.value = false
  lastActivity = Date.now()
  // 先给首个共享快照一次返回机会，避免打开页面立刻占用 SSH。
  liveTimer = setTimeout(livePoll, 400)
}
function stopLive() {
  if (liveTimer) {
    clearTimeout(liveTimer)
    liveTimer = null
  }
}
function resumeLive() {
  liveSamples.value = []
  startLive()
}
// 只在流量 Tab 打开时读;切走就停。换节点时把上一台的读数清掉 ——
// 两台机器的累计值相减会算出一个荒唐的速率。
watch(
  [tab, nodeId, pageVisible],
  ([t, id, shown], old) => {
    if (t !== 'metrics') resourceLive.value = false
    if (old && id !== old[1]) liveSamples.value = []
    if (t === 'traffic' && id !== null && shown) startLive()
    else stopLive()
  },
  { immediate: true },
)
onMounted(() => {
  activityEvents.forEach((e) => document.addEventListener(e, noteActivity, { passive: true }))
})
onBeforeUnmount(() => {
  stopLive()
  activityEvents.forEach((e) => document.removeEventListener(e, noteActivity))
})

const liveLabels = computed(() => liveSamples.value.slice(1).map((s) => new Date(s.at).toISOString()))
const liveSeries = computed(() => {
  const rates = (pick: 'rx' | 'tx') =>
    liveSamples.value.slice(1).map((s, i) => {
      const prev = liveSamples.value[i]
      const dt = (s.at - prev.at) / 1000
      const delta = s[pick] - prev[pick]
      // 计数器归零(网卡重置、机器重启)时给 0 而不是一个巨大的负数。
      return dt > 0 && delta >= 0 ? delta / dt : 0
    })
  return [
    { name: '下行(收)', color: color.brand, values: rates('rx') },
    { name: '上行(发)', color: color.warning, values: rates('tx') },
  ]
})
const liveNow = computed(() => {
  const n = liveSeries.value[0].values.length
  return n ? { rx: liveSeries.value[0].values[n - 1], tx: liveSeries.value[1].values[n - 1] } : null
})

/** 工具条上正在跑的动作名。同一时刻只允许一个。 */
const running = ref('')

/**
 * 节点地址填的是域名而不是 IP 字面量。
 *
 * 判据与后端一致:能被解析成 IP 的就是字面量,否则就是域名。域名节点的
 * "现在指到哪儿"只有在刚连过之后才知道 —— 所以解析结果只出现在
 * 「测试 SSH」与「探测」的结果里,不放进常驻的信息卡片:
 * 那会让每次打开详情页都去连一次节点。
 */
const hostIsDomain = computed(() => {
  const host = node.value?.host ?? ''
  if (!host) return false
  // IPv4 字面量:四段数字。IPv6 字面量:含冒号。其余按域名看待。
  return !/^\d{1,3}(\.\d{1,3}){3}$/.test(host) && !host.includes(':')
})

/** 这台机器上的入口。中转角色恒为空数组。 */
const inbounds = computed(() => node.value?.inbounds ?? [])

/** Mieru 入口。它们是另一个进程(mita),与上面那些不是一回事。 */
const mierus = computed(() => node.value?.mieru_inbounds ?? [])

/**
 * 这台机器上有没有 sing-box。
 *
 * 判据与后端的 ConfigStatus 一致:**有入口、或者下发过**。
 * 只看入口的话,一台入口被删光但服务还在跑的机器会被当成"没有 sing-box",
 * 而那时恰恰**需要**下发一次去撤掉它们。
 */
const hasSingBox = computed(
  () => inbounds.value.length > 0 || !!node.value?.deployed_config_sha256,
)

/** 端口段的可读形式。起止相同表示只有一个端口。 */
function portRangeText(start: number, end: number) {
  if (!start) return '—'
  return start === end ? String(start) : `${start}-${end}`
}

/** 这个 Mieru 入口的端口段与节点上生效的那份不一致。 */
function mieruPending(m: MieruInbound) {
  if (!m.deployed_transport) return true
  return (
    m.deployed_listen_port_start !== m.listen_port_start ||
    m.deployed_listen_port_end !== m.listen_port_end
  )
}

/**
 * Mieru 入口子卡片头上的标签,与 sing-box 入口的 inboundProtocolMeta 同构:
 * 显示【已经生效】的传输层,与期望值不同时明写「A → B 待下发」。
 */
function mieruTransportMeta(m: MieruInbound): LbStatusMeta {
  if (!m.deployed_transport) {
    return { text: '未下发', shape: 'ring', fg: color.neutral, bg: color.neutralBg }
  }
  const pending = m.deployed_transport !== m.transport || mieruPending(m)
  return {
    text: pending ? `${m.deployed_transport} 待下发` : m.deployed_transport,
    shape: pending ? 'triangle' : 'check',
    fg: pending ? color.warning : color.success,
    bg: pending ? color.warningBg : color.successBg,
  }
}

/**
 * 中转角色:这台机器上不跑 sing-box。
 *
 * 它的协议、三个端口、REALITY 参数在库里都保持着建表时的默认值 ——
 * 渲染出来就是一份从来没有生效过的配置,而那看起来像是配好了。
 */
const isRelay = computed(() => node.value?.role === 'RELAY')

/**
 * 期望协议与节点上生效的协议不一致 —— 也就是「改了协议还没部署」。
 *
 * 从未部署过(deployed_protocol 为空)不算不一致:那台机器上还什么都没有,
 * 报「不一致」会让管理员以为是自己改坏了什么。
 */
const protocolMismatch = computed(() =>
  inbounds.value.some((i) => !!i.deployed_protocol && i.deployed_protocol !== i.protocol),
)

async function load(id: number) {
  // 已经在看这台机器时就地刷新,不切回骨架。探测、调优这类检查跑完会顺手 reload(),
  // 而切回骨架会把整屏 —— 连同刚弹出来的结果弹窗 —— 卸载再挂上:弹窗闪一下、
  // 滚动位置丢掉,那一瞬间按 ESC 也落空。只有第一次进来或换了一台机器才显示骨架。
  if (node.value?.id !== id) loading.value = true
  loadError.value = null
  try {
    node.value = await api.node(id)
  } catch (err) {
    loadError.value = {
      message: err instanceof ApiError ? err.message : '加载节点详情失败',
      status: err instanceof ApiError ? err.status : undefined,
      at: new Date().toLocaleTimeString(),
    }
    node.value = null
    loading.value = false
    return
  }
  loading.value = false

  void loadDeployments(id)
  trafficError.value = false
  metered.value = true
  notMeteredReason.value = ''
  api
    .nodeTraffic(id, 30)
    .then((r) => {
      daily.value = r.daily
      cycle.value = r.cycle
      metered.value = r.metered !== false
      notMeteredReason.value = r.reason ?? ''
    })
    .catch(() => {
      daily.value = []
      cycle.value = null
      trafficError.value = true
    })
  loadMetrics(id)
  void loadSeries(id)
}

function reload() {
  if (nodeId.value !== null) load(nodeId.value)
}

async function loadDeployments(id: number) {
  deploymentsError.value = false
  try {
    deployments.value = (await api.nodeDeployments(id, 50)).items
  } catch {
    deploymentsError.value = true
  }
}


// ---------- 服务巡检 ----------

/**
 * 这台机器上 sing-box / nginx 还在不在跑。
 *
 * 与「节点状态」是两回事:那个说的是"上次探测能不能连上、上次部署成不成功",
 * 而这个说的是"此刻还能不能服务用户"。一台 ONLINE 的机器完全可能
 * 跑着一个已经死掉的 sing-box。
 */
const health = ref<NodeHealth | null>(null)

async function loadHealth() {
  try {
    const r = await api.nodeHealth()
    health.value = r.items.find((h) => h.node_id === nodeId.value) ?? null
  } catch {
    // 巡检读不到不该影响这一页的其余部分 —— 列级失败不升级成整页失败。
    health.value = null
  }
}

// ---------- 配置不落盘 ----------

const configRAMBusy = ref(false)

/**
 * 打开/关闭「配置不落盘」。
 *
 * 归到打字确认那一档不合适(它可撤回),但影响面大到必须逐条列清楚:
 * 它会重装服务定义、跑一次完整部署(重启 sing-box,踢掉这台机器上
 * 全部入口的在线连接),还会删掉旧位置的配置与备份。
 */
function toggleConfigRAM(next: boolean) {
  const n = node.value
  if (!n) return
  lbDangerConfirm({
    title: next
      ? `把「${n.display_name}」的配置改成不落盘?`
      : `把「${n.display_name}」的配置改回写在磁盘上?`,
    impacts: next
      ? [
          '面板会先实测 /run 真的是内存文件系统 —— 不是就直接拒绝,不会假装开好了',
          '服务定义会被重写(-c 指向新路径),然后完整部署一次',
          '这台机器上的 sing-box 会重启,全部入口的在线连接都会断开',
          '部署成功后,磁盘上的配置与全部历史备份会被删除',
          '**这台机器重启后 sing-box 起不来** —— 内存里的配置随重启消失,' +
            '要等巡检把它重新下发回去(默认最长几分钟)',
          '所以请确认「服务巡检自动恢复」是开着的,否则重启后要手工部署',
        ]
      : [
          '服务定义会被重写,然后完整部署一次,sing-box 会重启',
          '配置与备份会重新写回磁盘 —— 那份文件里有全部用户的凭据',
          '内存里那份会被清掉',
        ],
    okText: next ? '改成不落盘' : '改回磁盘',
    onOk: () => {
      void applyConfigRAM(next)
    },
  })
}

async function applyConfigRAM(next: boolean) {
  const id = nodeId.value
  if (id === null) return
  configRAMBusy.value = true
  running.value = '切换配置存放位置'
  try {
    const r = await api.setConfigInRAM(id, next)
    if (r.error) {
      message.error(`${r.result.stage}:${r.error}`)
    } else {
      const cleaned = r.result.cleaned.length ? `,已清理 ${r.result.cleaned.length} 处旧文件` : ''
      message.success(next ? `配置已改为不落盘${cleaned}` : `配置已改回磁盘${cleaned}`)
    }
    await reload()
    await loadHealth()
  } catch (e) {
    message.error(e instanceof ApiError ? e.message : '切换失败')
  } finally {
    configRAMBusy.value = false
    running.value = ''
  }
}

// ---------- 只读检查 ----------
//
// 结果贴在工具条下方的面板里,不用吐司:探测会写回架构、版本、构建标签,
// 用一条三秒吐司交付「已更新 3 项」等于让管理员自己去 descriptions 里找哪里变了。

const sshResult = ref<{ ok: boolean; text: string; ip?: string } | null>(null)
const probe = ref<ProbeResult | null>(null)
const diff = ref<ConfigDiff | null>(null)
const tuning = ref<TuneReport | null>(null)
/**
 * 当前弹窗里显示哪一种结果。同一时刻只可能有一种 ——
 * 分成四个开关只是把同一份状态抄四遍,而四份状态迟早会有一份忘了清。
 */
const panel = ref<'' | 'ssh' | 'probe' | 'diff' | 'tune'>('')

/** 弹窗标题跟着内容走。缺省值只是为了让关闭动画期间标题不闪成空。 */
const panelTitle = computed(() => {
  switch (panel.value) {
    case 'ssh':
      return 'SSH 连通性'
    case 'probe':
      return '节点探测'
    case 'diff':
      return '配置比对'
    case 'tune':
      return 'TCP 调优'
    default:
      return '检查结果'
  }
})

async function readonlyAction(
  label: string,
  key: typeof panel.value,
  fn: () => Promise<void>,
) {
  running.value = label
  panel.value = key
  try {
    await fn()
  } catch (err) {
    if (key === 'ssh') {
      sshResult.value = { ok: false, text: err instanceof ApiError ? err.message : `${label}失败` }
    } else {
      panel.value = ''
      message.error(err instanceof ApiError ? err.message : `${label}失败`)
    }
  } finally {
    running.value = ''
  }
}

const doTestSSH = () =>
  readonlyAction('测试 SSH', 'ssh', async () => {
    const r = await api.testNodeSSH(nodeId.value!)
    sshResult.value = { ok: true, text: r.uname, ip: r.resolved_ip }
  })

const doProbe = () =>
  readonlyAction('探测', 'probe', async () => {
    probe.value = await api.probeNode(nodeId.value!)
    reload()
    // 探测会写回节点档案,重新读一次让上面的字段跟着变。
    node.value = await api.node(nodeId.value!)
  })

const doDiff = () =>
  readonlyAction('比对配置', 'diff', async () => {
    diff.value = await api.nodeConfigDiff(nodeId.value!)
  })

/**
 * TCP 调优。按钮本身是只读的:它只采集这台机器的事实、算出方案、逐项与
 * 当前值对比。要不要写下去在面板里另有一个带影响范围的确认 ——
 * 一个直接下发的「一键优化」在 128MB 小鸡与 4GB 机器上写的是完全不同的值,
 * 而两次点击看起来一模一样。
 */
const doTuning = () =>
  readonlyAction('TCP 调优检查', 'tune', async () => {
    tuning.value = await api.tuningPreview(nodeId.value!)
  })

const doSyncTraffic = () =>
  readonlyAction('同步流量', '', async () => {
    const r = await api.syncNodeTraffic(nodeId.value!)
    // 这个只更新数字,结果就在页面上 —— 吐司 + 就地刷新即可,不用开面板。
    // 主机流量那一路顺带装了东西时要说出来:在别人机器上装包不该静默。
    const host = r.host
      ? ` · 主机流量(vnStat,${r.host.iface})已同步` +
        (r.host.install_steps.length ? `,${r.host.install_steps.join(';')}` : '')
      : ''
    message.success(`流量已同步 · 新增 ${formatBytes(r.bytes_added)}${host}`, 6)
    panel.value = ''
    reload()
  })

const doInstallHostTraffic = () =>
  readonlyAction('安装 vnStat', '', async () => {
    const r = await api.installHostTraffic(nodeId.value!)
    if (r.error) {
      message.error(r.error, 8)
      return
    }
    message.success(r.summary ?? 'vnStat 已就绪', 6)
    if (nodeId.value !== null) void loadSeries(nodeId.value)
  })

const doCollectMetrics = () =>
  readonlyAction('采集资源', '', async () => {
    const m = await api.collectNodeMetrics(nodeId.value!)
    message.success(`已采集 · 内存 ${memPercent(m).toFixed(0)}%`)
    panel.value = ''
    await loadMetrics(nodeId.value!)
  })

/**
 * SSH 通道能力。unknown 与 no 不能混:前者是没测出来(比如 sshd 只监听在
 * 别的地址上),后者是明确被拒。把 unknown 显示成"未允许"会让管理员去改一个
 * 其实没问题的配置。
 */
function forwardingText(state: string): string {
  if (state === 'yes') return '已允许'
  if (state === 'no') return '被禁止 —— 流量统计与握手实测不可用'
  return '未能确认'
}
function forwardingTone(state: string): string {
  if (state === 'yes') return color.success
  if (state === 'no') return color.danger
  return color.warning
}

// ---------- 部署 ----------

const deployOpen = ref(false)
const deployRunning = ref(false)
const deployResult = ref<DeployResult | null>(null)

function confirmDeploy() {
  const n = node.value
  if (!n) return
  // 影响清单在 nodeOps.ts 里 —— 入口管理页也要开同一个确认框,
  // 两处各写一份的话,某天在一处补了一条,另一处仍是旧的。
  confirmDeployNode(n, ({ skipDial }) => {
    void doDeploy(skipDial)
  })
}

async function doDeploy(skipDial: boolean) {
  deployResult.value = null
  deployOpen.value = true
  deployRunning.value = true
  running.value = '部署'
  try {
    deployResult.value = await api.deployNode(nodeId.value!, { skipDial })
  } catch (err) {
    message.error(err instanceof ApiError ? err.message : '部署失败')
    deployOpen.value = false
  } finally {
    deployRunning.value = false
    running.value = ''
    reload()
  }
}

/** 把部署结果拼成 DeployStepList 认的形状,复用同一个时间线。 */
const deployAsRecord = computed<DeploymentRecord | null>(() =>
  deployResult.value
    ? {
        id: 0,
        node_id: deployResult.value.node_id,
        revision: deployResult.value.revision,
        config_sha256: deployResult.value.config_sha256,
        status: deployResult.value.status,
        started_at: deployResult.value.started_at,
        finished_at: deployResult.value.finished_at,
        error_message: deployResult.value.error_message ?? '',
        rollback_result: deployResult.value.rollback_result ?? '',
        steps: deployResult.value.steps,
      }
    : null,
)

// 三个不可逆的动作各自一个输入名称确认。要求输入的是**内部名称** ——
// 内部名称唯一,展示名称可以重复。
type NameConfirmKind = 'resetKey' | 'delete'
const nameConfirm = ref<NameConfirmKind | null>(null)
const nameConfirmLoading = ref(false)

const nameConfirmMeta = computed(() => {
  const n = node.value
  if (!n || !nameConfirm.value) return null
  return {
    resetKey: {
      title: `重置 ${n.display_name || n.name} 的主机密钥`,
      okText: '重置',
      impacts: [
        '节点的 SSH 主机指纹会变,面板下次连接需重新信任',
        '若你还用其他工具 SSH 这台机器,它们会全部报「主机密钥已变更」',
        '无法撤销',
      ],
    },
    delete: {
      title: `删除节点 ${n.display_name || n.name}`,
      okText: '删除',
      impacts: [
        '面板将不再管理该节点',
        '节点上的 sing-box 与配置不会被自动清除,需手动处理',
        '它会从所有用户的订阅里消失',
        '历史流量记录保留,节点记录无法恢复',
      ],
    },
  }[nameConfirm.value]
})

async function doNameConfirm() {
  const kind = nameConfirm.value
  const id = nodeId.value
  if (!kind || id === null) return
  nameConfirmLoading.value = true
  try {
    if (kind === 'resetKey') {
      await api.resetNodeHostKey(id)
      message.success('主机密钥已重置,下次连接会重新固定')
    } else {
      await api.deleteNode(id)
      message.success('节点已删除')
    }
    nameConfirm.value = null
    // 节点删掉之后这个页面已经没有对应的东西了,回列表 ——
    // 留在原地会让下一次 reload 取回 404,页面显示「节点不存在」,
    // 而那看起来像出了错,其实是刚刚那一下的正常结果。
    if (kind === 'delete') router.push({ name: 'nodes' })
    else reload()
  } catch (err) {
    message.error(err instanceof ApiError ? err.message : '操作失败')
  } finally {
    nameConfirmLoading.value = false
  }
}

// ---------- 重新引导 ----------

const bootstrapOpen = ref(false)
const bootstrapPassword = ref('')
// 与新建节点表单里的同名开关一个意思。默认勾:「重新引导」最常见的动机之一
// 正是"机器早就接好了,只是口令登录还关着"。
const bootstrapEnablePassword = ref(true)

async function doBootstrap() {
  const id = nodeId.value!
  const password = bootstrapPassword.value
  const enablePassword = bootstrapEnablePassword.value
  bootstrapOpen.value = false
  // 口令用完立刻抹掉,不留在组件状态里,也不进日志与审计详情。
  bootstrapPassword.value = ''

  running.value = '重新引导'
  try {
    const r = await api.bootstrapNode(id, password, enablePassword)
    const notes = bootstrapNotes(r)
    if (notes.length) {
      // 用 Modal 而不是 message:面板改了这台机器的 sshd_config,
      // 那不是一句一闪而过的成功提示能承载的 —— 管理员需要知道机器上
      // 多了一份配置,以后自己去看那个文件时才不会以为被人动过手脚。
      const open = r.password_auth_error ? Modal.warning : Modal.info
      open({
        title: r.already_present ? '节点上已有面板公钥,连接正常' : '面板公钥已装入并验证通过',
        width: 600,
        content: notes.join('\n\n'),
        okText: '知道了',
      })
    } else {
      message.success(r.already_present ? '节点上已有面板公钥,连接正常' : '面板公钥已装入并验证通过')
    }
    reload()
  } catch (err) {
    Modal.error({
      title: '引导失败',
      width: 560,
      content: err instanceof ApiError ? err.message : '引导失败',
      okText: '知道了',
    })
  } finally {
    running.value = ''
  }
}

// ---------- 资源 ----------

const metricsHistory = ref<NodeMetrics[]>([])
const metricsHours = ref(6)
const latest = computed(() => {
  const a = activeAgent.value
  if (a) return { ...a.sample, node_id: a.node_id }
  return metricsHistory.value.at(-1) ?? null
})
// 采用两个都在查询窗口内的端点。断线期间计数器仍连续的区间可以保留。
const agentBytes = computed(() => {
  let rx = 0, tx = 0, count = 0
  let baseline = false
  for (const m of metricsHistory.value) {
    if ((m.rx_delta ?? -1) >= 0 && (m.tx_delta ?? -1) >= 0 && baseline) {
      rx += m.rx_delta!
      tx += m.tx_delta!
      count++
    }
    if (m.agent_gap || (m.rx_delta ?? -1) >= 0) baseline = true
  }
  return count ? { rx, tx } : null
})
const metricGaps = computed(() => metricsHistory.value.map(m => !!m.agent_gap))

async function loadMetrics(id: number) {
  try {
    metricsHistory.value = (await api.nodeMetricsHistory(id, metricsHours.value)).items
  } catch {
    // 采集是可选能力,配置里能关掉。取不到就当没有,不打扰其他信息。
    metricsHistory.value = []
  }
}

watch(metricsHours, () => {
  resourceLive.value = false
  if (nodeId.value !== null) loadMetrics(nodeId.value)
})

function memPercent(m: NodeMetrics): number {
  return m.mem_total_kb > 0 ? (m.mem_used_kb / m.mem_total_kb) * 100 : 0
}
function diskPercent(m: NodeMetrics): number {
  return m.disk_total_kb > 0 ? (m.disk_used_kb / m.disk_total_kb) * 100 : 0
}

const metricLabels = computed(() => metricsHistory.value.map((m) => m.collected_at))
const cpuSeries = computed(() => [
  { name: 'CPU', color: color.brand, values: metricsHistory.value.map((m) => m.cpu_percent) },
])
const memSeries = computed(() => [
  { name: '内存', color: color.maintenance, values: metricsHistory.value.map(memPercent) },
])
// 上下行画在同一张图上:分成两张就看不出「下行涨的时候上行有没有跟着涨」,
// 而那正是判断链路是否正常的第一眼依据。
const netSeries = computed(() => [
  { name: '下行', color: color.brand, values: metricsHistory.value.map((m) => m.net_rx_bps) },
  { name: '上行', color: color.warning, values: metricsHistory.value.map((m) => m.net_tx_bps) },
])
const formatPercent = (v: number) => `${v.toFixed(0)}%`
const formatRate = (v: number) => `${formatBytes(v)}/s`

function formatUptime(seconds: number): string {
  if (!seconds || seconds < 0) return '—'
  const d = Math.floor(seconds / 86400)
  const h = Math.floor((seconds % 86400) / 3600)
  if (d > 0) return `${d} 天 ${h} 小时`
  const m = Math.floor((seconds % 3600) / 60)
  return h > 0 ? `${h} 小时 ${m} 分` : `${m} 分钟`
}

/**
 * 「当前资源」四格(Beszel 式):CPU / 内存 / 磁盘 / 网络。前三格带使用率条,
 * 颜色按 threshold 三档;网络没有分母,不画条(画了只能是一个编出来的比例)。
 */
const resCells = computed(() => {
  const m = latest.value
  if (!m) return []
  return [
    { label: 'CPU', icon: 'cpu' as const, pct: m.cpu_percent, value: `${m.cpu_percent.toFixed(0)}%`, sub: `负载 ${m.load1.toFixed(2)}` },
    {
      label: '内存',
      icon: 'memory-stick' as const,
      pct: memPercent(m),
      value: `${memPercent(m).toFixed(0)}%`,
      sub: `${formatBytes(m.mem_used_kb * 1024)} / ${formatBytes(m.mem_total_kb * 1024)}`,
    },
    {
      label: '磁盘',
      icon: 'hard-drive' as const,
      pct: diskPercent(m),
      value: `${diskPercent(m).toFixed(0)}%`,
      sub: `${formatBytes(m.disk_used_kb * 1024)} / ${formatBytes(m.disk_total_kb * 1024)}`,
    },
    {
      label: '网络',
      icon: 'network' as const,
      pct: null,
      value: `↓ ${formatRate(m.net_rx_bps)}`,
      sub: `↑ ${formatRate(m.net_tx_bps)} · 已运行 ${formatUptime(m.uptime_seconds)}`,
    },
  ]
})

// ---------- 派生展示 ----------

const runMeta = computed(() => (node.value ? nodeBadges(node.value, latest.value?.collected_at) : []))

/** 到期提醒的最近一次结果,一句话。阶段码按「提前几天 / 已到期」翻译,渠道原样。 */
const lastNoticeText = computed(() => {
  const n = node.value?.expiry?.last_notice
  if (!n) return '还没发过'
  const stage = n.stage === 'OVERDUE' ? '已到期' : /^D\d+$/.test(n.stage) ? `提前 ${n.stage.slice(1)} 天` : n.stage
  const via = n.channel ? ` · ${n.channel}` : ''
  switch (n.status) {
    case 'SENT':
      return `${stage}${via} · ${formatUTCTime(n.sent_at)}`
    case 'FAILED':
      return `${stage}${via} · 发送失败${n.last_error ? `:${n.last_error}` : ''}`
    case 'PENDING':
      return `${stage}${via} · 排队中`
    default:
      return `${stage}${via} · 已取消`
  }
})

/** 最近一次部署失败时的顶部横幅。失败原因要提到第一屏,不能埋在 Tab 里。 */
/** 持久化下发队列里卡住的下发(R05):重试中与停下了的。 */
const stuckApplies = computed(() => (node.value?.pending_applies ?? []).filter((a) => a.state !== 'PENDING'))
const applyKindLabel: Record<string, string> = {
  SINGBOX: 'sing-box 配置',
  RELAYS: 'nginx 转发',
  REALM: 'realm 转发',
  MIERU: 'Mieru 用户',
}
const failureBanner = computed(() => {
  const d = deployments.value[0]
  if (!d || (d.status !== 'FAILED' && d.status !== 'ROLLED_BACK')) return null
  const failed = d.steps?.find((s) => s.status === 'FAILED')
  const idx = d.steps?.findIndex((s) => s.status === 'FAILED') ?? -1
  return {
    title:
      idx >= 0
        ? `部署 rev ${d.revision} 失败于步骤 ${idx + 1}「${failed?.name}」`
        : `部署 rev ${d.revision} 失败`,
    body: d.error_message || failed?.detail || '',
    rollback: d.rollback_result,
  }
})

const deployColumns = [
  { title: 'rev', key: 'rev', width: 60 },
  { title: '结果', key: 'status', width: 120 },
  { title: '时间', key: 'time', width: 140 },
  { title: '耗时', key: 'cost', width: 80 },
]

function durationOf(d: DeploymentRecord): string {
  if (!d.finished_at) return '—'
  const ms = new Date(d.finished_at).getTime() - new Date(d.started_at).getTime()
  return ms >= 0 ? formatDuration(ms) : '—'
}

/**
 * 换节点时重置全部面板状态。
 *
 * 这个 watch 必须放在**所有 ref 声明之后** —— immediate 的 watcher 在 setup
 * 期间就会跑一次,而 `const` 声明的 ref 在执行到那一行之前处于暂时性死区,
 * 提前引用会直接抛 ReferenceError,抽屉第一次挂载就初始化失败。
 */
watch(
  () => nodeId.value,
  (id) => {
    probe.value = null
    diff.value = null
    tuning.value = null
    sshResult.value = null
    panel.value = ''
    metricsHistory.value = []
    deployments.value = []
    deploymentsError.value = false
    cycle.value = null
    // **不重置 tab** —— 换的是节点,而地址里带着的 tab 是访问者的意图。
    // 直接打开 /nodes/3/entries 却落在概览上,等于把分享出去的地址废掉一半。
    health.value = null
    if (id !== null) {
      load(id)
      void loadHealth()
    } else {
      node.value = null
    }
  },
  { immediate: true },
)

/**
 * 等级清单只有编辑表单要用,进页面时拉一次。
 *
 * 拉不到不挡住整页 —— 那时看详情、做检查、管入口全都不受影响,
 * 只有编辑表单打不开。把它做成整页的加载条件,会让一个次要接口
 * 的抖动变成「节点详情打不开」。
 */
api
  .accessTiers()
  .then((r) => (tiers.value = r.items ?? []))
  .catch(() => {
    tiers.value = []
    tierLoadError.value = true
  })

/**
 * 端口摘要:每个入口一段「公网 → 主机」。
 *
 * 写的是【公网端口】—— 那是用户实际要连的号码。NAT 机器上两者不同,
 * 而那正是排查「连不上」时第一个要看的东西。
 *
 * **Mieru 的端口段也要在里面。** 漏掉的话,一台只有 Mieru 入口的机器
 * 在标题行上写着「端口 无(一个入口都没有)」,而用户正连着它的 31000-31004。
 */
const portSummary = computed(() =>
  [
    ...inbounds.value.map((i) => {
      const pub = i.public_port || i.listen_port
      // 相同时只写一个号码。写成「公网 443 → 主机 443」是把同一个数字说两遍,
      // 而那正好会让人以为这台机器上配了端口转发。
      return pub === i.listen_port ? `${pub}` : `${pub}→${i.listen_port}`
    }),
    ...mierus.value.map((m) =>
      portRangeText(m.public_port_start || m.listen_port_start,
        m.public_port_start ? m.public_port_end : m.listen_port_end),
    ),
  ].join(' '),
)

/** 有没有入口的公网端口与主机监听端口不同 —— 那需要一条自建的端口转发。 */
const needsPortForward = computed(() =>
  inbounds.value.some((i) => i.public_port && i.public_port !== i.listen_port),
)
</script>

<template>
  <div class="lb-page nd">
        <!-- 顶部只放四样:内部名称、编号、状态标签、主操作(V20)。
         地址、端口、订阅名称这些都在概览的「身份与地址」里 —— 标题下面
         原来那一行把六样东西用「·」串起来,排查时要先在里面数到第几段。 -->
    <div class="nd__bar">
      <div class="nd__head">
        <div class="nd__title">
          <!-- 返回按钮不是装饰:整页之后浏览器的后退键会离开整个面板,
               而管理员多半只是想回到列表。顶栏面包屑里也能点回去,这里是离手最近的那个。 -->
          <RouterLink class="nd__back" :to="{ name: 'nodes' }" aria-label="返回自建节点" title="返回自建节点">
            <LbIcon name="arrow-left" :size="16" />
          </RouterLink>
          <h1 class="nd__name">{{ node?.name || '节点详情' }}</h1>
          <template v-if="node">
            <span class="nd__sort lb-tabular" title="编号 = 排序号,决定订阅与门户里的先后;在列表里点击可改">
              #{{ node.sort_order }}
            </span>
            <span v-if="node.role === 'RELAY'" class="lb-chip">中转</span>
            <LbStatusTag kind="node" :status="node.status" />
            <!-- rev 只在这台机器确实有 sing-box 配置时才有意义。
                 「不适用 rev 0」读起来像"版本号是 0",而真相是
                 这台机器上根本没有那份配置。 -->
            <LbStatusTag
              :meta="configStatusMeta[configState(node)]"
              :suffix="configState(node) === 'NOT_APPLICABLE' ? '' : `rev ${node.config_revision}`"
            />
            <LbStatusTag v-for="(b, i) in runMeta" :key="i" :meta="b" />
            <span v-if="node.maintenance_message" class="nd__maint">{{ node.maintenance_message }}</span>
            <!-- 等级在「入口」里按条设置(迁移 0020),机器上没有这一栏。
                 在标题旁边显示一个机器级的等级,会让人以为它管着整台机器。 -->
          </template>
        </div>
      </div>

      <div v-if="node" class="nd__actions">
        <!-- 正在跑什么必须写出来。只有按钮上一个小转圈的话,管理员会以为没点上
             而反复点,也不明白为什么这时候点别处关不掉弹窗。放在顶栏:
             只读检查分散在三个 Tab 里,而这一句要在哪个 Tab 都看得见。 -->
        <span v-if="running" class="nd__tools-running">{{ running }}中…&nbsp;结果会弹窗显示</span>
        <!-- 「部署」与「安装 sing-box」在【入口与转发】Tab 里 —— 部署下发的正是那一屏
             上列着的东西,而按钮离它要改的对象越远,就越难判断这一下会影响谁。
             这里只留一个跳过去的入口,并把「该部署了」这件事说出来。
             库里的配置已经在节点上生效时不做成主按钮:那一下点下去只会白白
             重启一次 sing-box、断掉全部在线连接,换回一模一样的配置。 -->
        <a-button :type="needsDeploy(node) ? 'primary' : 'default'" @click="goTab('entries')">
          {{ needsDeploy(node) ? '待部署 · 去入口' : '入口与转发' }}
        </a-button>
        <a-dropdown placement="bottomRight">
          <a-button class="lb-btn-circle nd__more" :aria-label="`${node.name} 的更多操作`" title="更多操作">
            <LbIcon name="more" :size="16" />
          </a-button>
          <!-- **这里只放和「这台机器」有关的操作。**
               装/卸/下发是**服务**的事,而一台机器上有三类服务
               (sing-box、每个 Mieru 入口一个 mita、nginx),它们的
               影响面差得很远 —— 放在这个顶栏里只能写一句放之四海而皆准的
               确认文案,而管理员恰恰要靠那句话判断这一下要不要挑时机。
               它们都在「入口与转发」Tab 里,离它们要改的东西最近。 -->
          <template #overlay>
            <a-menu>
              <a-menu-item-group title="这台机器">
                <a-menu-item @click="editOpen = true">编辑节点</a-menu-item>
                <a-menu-item @click="expiryOpen = true">续费 / 修改到期时间</a-menu-item>
                <a-menu-item @click="node && recheck.start(node)">全面重检</a-menu-item>
                <a-menu-item
                  @click="
                    () => {
                      bootstrapPassword = ''
                      bootstrapEnablePassword = true
                      bootstrapOpen = true
                    }
                  "
                >
                  重新引导(装公钥)
                </a-menu-item>
              </a-menu-item-group>
              <a-menu-divider />
              <a-menu-item-group title="危险操作">
                <a-menu-item danger @click="nameConfirm = 'resetKey'">重置主机密钥</a-menu-item>
                <a-menu-item danger @click="nameConfirm = 'delete'">删除节点</a-menu-item>
              </a-menu-item-group>
            </a-menu>
          </template>
        </a-dropdown>
      </div>
    </div>

    <LbEmptyState
      v-if="loadError"
      variant="error"
      :title="loadError.status === 404 ? '节点不存在或已被删除' : loadError.message"
      description="它可能刚被删掉,或者这个地址是从别处复制来的。"
      :http-status="loadError.status"
      :occurred-at="loadError.at"
      @retry="reload"
    />

    <div v-else-if="loading || !node" class="nd__skel">
      <a-skeleton active :paragraph="{ rows: 3 }" />
      <a-skeleton active :paragraph="{ rows: 4 }" />
    </div>

    <template v-else>
      <!-- 失败原因提到第一屏。埋在某个 Tab 里等于没有。 -->
      <div v-if="failureBanner" class="lb-notice nd__fail">
        <span class="lb-notice__icon lb-notice__icon--bad"><LbIcon name="alert-triangle" :size="18" /></span>
        <div class="lb-notice__body">
          <div class="nd__fail-title">{{ failureBanner.title }}</div>
          <div v-if="failureBanner.body" class="nd__fail-body lb-mono">{{ failureBanner.body }}</div>
          <div v-if="failureBanner.rollback" class="nd__fail-rb">
            {{ failureBanner.rollback }} —— 节点当前运行的是回滚后的配置,用户未受影响。
          </div>
          <div class="nd__fail-acts">
            <a-button size="small" class="lb-btn-ghost" @click="goTab('deploys')">查看完整步骤</a-button>
            <a-button size="small" class="lb-btn-ghost" @click="doDiff">配置比对</a-button>
          </div>
        </div>
      </div>

      <!-- 持久化下发队列(R05):这台机器有欠着的下发时说出来 —— 撤权、停用、超额要等它清空才算落到节点上。
           排队中(PENDING)几秒后就会自己消失,不占一行;只说重试中与停下了的。 -->
      <div v-for="a in stuckApplies" :key="a.kind" class="lb-notice nd__fail">
        <span class="lb-notice__icon" :class="a.state === 'BLOCKED' ? 'lb-notice__icon--bad' : 'lb-notice__icon--warn'">
          <LbIcon name="alert-triangle" :size="18" />
        </span>
        <div class="lb-notice__body">
          <div class="nd__fail-title">
            {{ applyKindLabel[a.kind] }}的自动下发{{ a.state === 'BLOCKED' ? '停下了,要手动处理' : `没成功,会自动重试(已失败 ${a.attempts} 次)` }}
          </div>
          <div v-if="a.last_error" class="nd__fail-body lb-mono">{{ a.last_error }}</div>
          <div class="nd__fail-rb">
            在它成功之前,被停用 / 过期 / 超额 / 撤权的用户凭据仍在这台机器上。{{
              a.state === 'RETRY' && a.next_attempt_at ? `下次重试 ${formatUTCTime(a.next_attempt_at)}。` : ''
            }}
          </div>
        </div>
      </div>

      <!-- 只读动作的结果一律弹窗呈现。
           探测会写回三四个字段,一条吐司交付不了;而铺在卡片下方会把 Tab
           整个推下去 —— 结果是看完就走的东西,不该占常驻内容的位置。
           一个弹窗装全部四种:同一时刻只可能有一种结果,分成四个弹窗
           只是把同一份开关状态抄四遍。
           检查还在跑时不接受遮罩点击与 ESC:那几秒里随手一点就关掉了,
           而结果几秒后才回来,看起来就是「点了探测,页面什么也没发生」。
           右上角的 × 照常可用 —— 那是明确的关闭意图,不是误触。 -->
      <a-modal
        :open="panel !== ''"
        :title="panelTitle"
        :width="narrow ? '100%' : 780"
        :footer="null"
        :mask-closable="running === ''"
        :keyboard="running === ''"
        @cancel="panel = ''"
      >
      <section v-if="panel === 'ssh' && sshResult" class="nd__panel">
        <div class="nd__panel-head">
          <LbStatusTag
            :meta="
              sshResult.ok
                ? { text: 'SSH 连接正常', shape: 'check', fg: 'var(--ok)', bg: 'var(--ok-bg)' }
                : { text: 'SSH 连接失败', shape: 'cross', fg: 'var(--bad)', bg: 'var(--bad-bg)' }
            "
          />
        </div>
        <pre class="nd__pre lb-mono">{{ sshResult.text }}</pre>
        <!-- 域名节点上这一行是关键信息:面板每次操作前重新解析,
             而"连上了"与"连的是哪台机器"是两个问题。 -->
        <div v-if="sshResult.ip && hostIsDomain" class="nd__panel-note">
          <code class="lb-mono">{{ node.host }}</code> 当前解析到
          <code class="lb-mono">{{ sshResult.ip }}</code> —— 这次就是连的它。
        </div>
        <div v-if="!sshResult.ok" class="nd__panel-note">
          部署按钮此时仍然可点 —— 由后端拒绝并给出同样的原因,前端不自作主张禁用。
        </div>
      </section>

      <section v-else-if="panel === 'probe' && probe" class="nd__panel">
        <div class="nd__panel-head">
          <span class="nd__panel-title">探测完成 · 节点档案已更新</span>
        </div>
        <div class="nd__kv">
          <div v-if="hostIsDomain">
            <span>域名解析到</span>
            <b class="lb-mono">{{ probe.resolved_ip || '—' }}</b>
          </div>
          <div><span>架构</span><b class="lb-mono">{{ probe.arch }}</b></div>
          <div><span>系统</span><b class="lb-mono">{{ probe.os_name }}</b></div>
          <div><span>内存</span><b class="lb-mono">{{ probe.mem_total_mb }} MB</b></div>
          <div>
            <span>服务管理</span>
            <b class="lb-mono">{{ probe.init_system || '未检测到' }} {{ probe.init_version }}</b>
          </div>
          <div>
            <span>sing-box</span>
            <b class="lb-mono">{{ probe.singbox_version || '未安装' }}</b>
          </div>
          <!-- **只在这台机器该有 sing-box 时才把"缺 with_v2ray_api"标红。**
               一台只有 Mieru 入口的机器上根本没装 sing-box,那一行标红
               会让管理员去查一个不存在的问题 —— 它的流量走的是 mita 的
               管理 gRPC,与 v2ray_api 毫无关系。 -->
          <div v-if="probe.singbox_version">
            <span>sing-box 统计接口</span>
            <b :style="{ color: probe.has_v2ray_api ? color.success : color.danger }">
              {{ probe.has_v2ray_api ? 'with_v2ray_api 已启用' : '缺少 with_v2ray_api —— 流量统计不可用' }}
            </b>
          </div>
          <!-- Mieru 那两项只在这台机器有 Mieru 入口时问,所以也只在那时显示。 -->
          <template v-if="mierus.length">
            <div>
              <span>mita</span>
              <b class="lb-mono" :style="{ color: probe.mita_version ? undefined : color.warning }">
                {{ probe.mita_version || '未安装 —— 去「入口与转发」Tab 点「安装」' }}
              </b>
            </div>
            <div>
              <span>多实例隔离(unshare)</span>
              <b :style="{ color: probe.has_unshare ? color.success : color.danger }">
                {{
                  probe.has_unshare
                    ? '可用'
                    : '缺少 util-linux —— 多个 mita 实例会共用同一份流量计数'
                }}
              </b>
            </div>
          </template>
          <!-- 单列一行:它关着的时候,流量同步、握手目标实测、部署健康检查
               三样一起失败,而 sshd 只回一句 administratively prohibited。 -->
          <div>
            <span>SSH 通道(TCP 转发)</span>
            <b :style="{ color: forwardingTone(probe.tcp_forwarding) }">
              {{ forwardingText(probe.tcp_forwarding) }}
            </b>
          </div>
          <!-- 这些数组一律经 ?? [] 兜一层。后端已经保证不会再发 null(见
               ProbeResult 的初始化),但一个 null 数组的代价太不成比例:
               它在渲染期抛错,抽屉内容整个消失、遮罩却留在屏幕上,
               管理员只能对着一片灰色乱点。兜底之后最坏也只是少显示一行。 -->
          <div class="nd__kv-wide">
            <span>构建标签</span>
            <b class="lb-mono lb-ellipsis" :title="(probe.build_tags ?? []).join(',')">
              {{ (probe.build_tags ?? []).join(',') || '—' }}
            </b>
          </div>
        </div>
        <!-- problems 与 warnings 分开:前者是「这台机器跑不了 sing-box」,
             会把节点判成离线;后者是「能跑,但面板某些功能用不了」。
             混在一起会让管理员在代理完全正常时以为节点挂了。 -->
        <div v-if="probe.problems?.length" class="nd__panel-warn">
          <div v-for="(p, i) in probe.problems" :key="i">· {{ p }}</div>
        </div>
        <div v-if="probe.warnings?.length" class="nd__panel-warn">
          <div v-for="(w, i) in probe.warnings" :key="i">· {{ w }}</div>
        </div>
      </section>

      <section v-else-if="panel === 'diff' && diff" class="nd__panel">
        <div class="nd__panel-head">
          <span class="nd__panel-title">
            配置比对 · 节点上的
            <code class="lb-mono">{{ shortHash(diff.remote_sha256) || '(读不到)' }}</code>
            ↔ 库中 rev {{ diff.revision }}
          </span>
        </div>
        <!-- sing-box 那一段:只有这台机器确实有 sing-box 入口时才有意义。
             一台只有 Mieru 入口的机器上那份 config.json 本来就不该存在,
             说「尚无配置」会被读成"部署丢了"。 -->
        <div v-if="!diff.has_singbox" class="nd__panel-ok">
          这台机器上没有 sing-box 入口,不需要 sing-box 配置。
        </div>
        <div v-else-if="diff.in_sync" class="nd__panel-ok">
          节点上跑的配置与库里当前应有的完全一致,没有需要下发的改动。
        </div>
        <template v-else>
          <div class="nd__diff-sum">{{ diff.diff.summary }}</div>
          <div class="nd__diff">
            <div v-for="(u, i) in diff.diff.users.added ?? []" :key="'a' + i" class="nd__diff-add">
              + 新增用户 {{ u }}
            </div>
            <div v-for="(u, i) in diff.diff.users.removed ?? []" :key="'r' + i" class="nd__diff-del">
              − 移除用户 {{ u }}
            </div>
            <div v-for="(u, i) in diff.diff.users.uuid_reset ?? []" :key="'u' + i" class="nd__diff-add">
              ± 重置 UUID {{ u }}
            </div>
            <div v-for="(a, i) in diff.diff.node_attr ?? []" :key="'n' + i" class="nd__diff-add">
              ± 节点属性 {{ a }}
            </div>
          </div>
          <a-button type="primary" size="small" @click="confirmDeploy">
            部署 rev {{ node.config_revision + 1 }}
          </a-button>
        </template>

        <!-- **Mieru 单独一段,不并进上面。** 它们是另一个进程、另一份配置,
             逐入口各自下发 —— sing-box 一字未改而某个实例少了一个用户
             是完全可能的,而那正是最需要看见的。 -->
        <template v-if="(diff.mieru ?? []).length">
          <div class="nd__diff-sum nd__diff-mieru-head">Mieru 入口(每个入口一个 mita 实例)</div>
          <div v-for="m in diff.mieru ?? []" :key="m.inbound_id" class="nd__diff">
            <div class="nd__diff-name">
              {{ m.display_name }}
              <span v-if="!m.deployed" class="nd__dim">· 还没下发过</span>
              <span v-else-if="!m.changed" class="nd__dim">· 无差异</span>
            </div>
            <div v-if="m.error" class="nd__diff-del">! {{ m.error }}</div>
            <div v-for="(a, i) in m.attrs ?? []" :key="'ma' + i" class="nd__diff-add">± {{ a }}</div>
            <div v-for="(u, i) in m.users_added ?? []" :key="'mu' + i" class="nd__diff-add">
              + 新增用户 {{ u }}
            </div>
            <div v-for="(u, i) in m.users_removed ?? []" :key="'md' + i" class="nd__diff-del">
              − 移除用户 {{ u }}
            </div>
          </div>
          <div class="nd__panel-note">
            Mieru 的下发在「入口与转发」Tab 的每一行上,各下各的 —— 重启一个实例
            不影响同机的其他入口,也不影响 sing-box。
          </div>
        </template>
      </section>

      <NodeTuningPanel
        v-else-if="panel === 'tune' && tuning"
        :node-id="node.id"
        :node-name="node.display_name || node.name"
        :report="tuning"
        @update:report="(r) => (tuning = r)"
        @busy="(label) => (running = label)"
        @close="panel = ''"
      />
      </a-modal>

      <!-- 五个 Tab 按职责分(V20):概览回答「这是哪台机器、还正不正常、什么时候续费」,
           入口与转发回答「对外开了哪些口子」,流量与资源各管一类数字,
           部署与记录回答「配置是不是已经在节点上生效、历史上发生过什么」。
           原来的「只读检查」工具条拆开跟着各自的数据走:同步流量在流量 Tab、
           采集资源在资源 Tab、比对配置在部署 Tab —— 按钮离它要影响的数字越近,
           越不用先想"我要找的那个按钮在哪一排"。 -->
      <a-tabs v-model:activeKey="tab" size="small" @change="syncTabToRoute">
        <a-tab-pane key="overview" tab="概览">
          <div class="nd__grid">
            <section class="nd__card">
              <div class="nd__card-head">
                <span class="nd__card-head-title">身份与地址</span>
                <button type="button" class="lb-linkbtn nd__card-link" @click="editOpen = true">编辑节点 ›</button>
              </div>
              <div class="nd__card-body">
                <div class="nd__kv">
                  <div><span>内部名称</span><b>{{ node.name }}</b></div>
                  <div><span>订阅名称</span><b>{{ node.display_name || '—' }}</b></div>
                  <div><span>编号(排序号)</span><b class="lb-tabular">#{{ node.sort_order }}</b></div>
                  <div><span>角色</span><b>{{ isRelay ? '中转主机(不跑 sing-box)' : '落地节点' }}</b></div>
                  <!-- 管理通道是面板连的地址,订阅地址是用户连的 —— 两者长得一样合理,
                       而排查"用户连不上"时照着管理地址去 telnet 会得到一个与故障无关的结论。
                       所以三行挨在一起、各自标明是谁用的。 -->
                  <div class="nd__kv-wide">
                    <span>管理通道{{ hostIsDomain ? '(域名,每次操作前重新解析)' : '' }}</span>
                    <b class="lb-mono">{{ node.ssh_user }}@{{ node.host }}:{{ node.ssh_port }}</b>
                  </div>
                  <div>
                    <span>订阅 IPv4</span>
                    <b>
                      <span class="lb-mono">{{ node.subscription_host }}</span>
                      <span v-if="!node.sub_ipv4_address" class="nd__dim"> · 跟随管理地址</span>
                    </b>
                  </div>
                  <div>
                    <span>IPv6</span>
                    <b>
                      <span v-if="node.ipv6_address" class="lb-mono">[{{ node.ipv6_address }}]</span>
                      <span v-else class="nd__dim">未配置(订阅中只有 IPv4 条目)</span>
                    </b>
                  </div>
                  <div><span>架构</span><b class="lb-mono">{{ node.arch || '未探测' }}</b></div>
                  <div>
                    <span>内存</span>
                    <b class="lb-tabular">
                      {{ node.mem_total_mb ? node.mem_total_mb + ' MB' : '未探测' }}
                      <!-- 两个数不一样是正常的:前者是 MemTotal(已扣掉内核占的),后者才是 WireGuard 入站门槛看的那个。 -->
                      <span
                        v-if="node.mem_limit_mb && node.mem_limit_mb !== node.mem_total_mb"
                        class="nd__dim"
                        title="有效的物理内存上限:物理内存与各级 cgroup / 容器限制里最小的那个,不含 Swap。WireGuard 入站的门槛按它判"
                      > · 有效上限 {{ node.mem_limit_mb }} MiB({{ MEM_LIMIT_SOURCE_LABEL[node.mem_limit_source ?? ''] ?? '未知来源' }})</span>
                    </b>
                  </div>
                  <template v-if="!isRelay">
                    <div>
                      <span>sing-box</span>
                      <b class="lb-mono">{{ node.singbox_version || '未安装' }}</b>
                    </div>
                    <!-- 内存与它推出来的 UDP 超时挨在一起。分开的话,一台机器
                         探测完突然变成「待部署」而管理员看不出是什么改了。
                         超时值取后端给的,不在前端按内存自己推。 -->
                    <div>
                      <span>UDP 会话超时</span>
                      <b>
                        <span class="lb-mono">{{ node.udp_timeout || '5m' }}</span>
                        <span class="nd__dim">{{ node.udp_timeout ? ' · 按内存压短' : ' · sing-box 默认' }}</span>
                      </b>
                    </div>
                    <div class="nd__kv-wide">
                      <span>构建标签</span>
                      <b class="lb-mono lb-ellipsis" :title="node.singbox_build_tags">
                        {{ node.singbox_build_tags || '—' }}
                      </b>
                    </div>
                  </template>
                  <!-- 改过管理地址的机器要把那一刻写出来:它之前的巡检结果与资源采样
                       说的都是旧机器,而曲线上看不出哪里是分界。 -->
                  <div v-if="node.host_changed_at" class="nd__kv-wide">
                    <span>管理地址变更</span>
                    <b>
                      {{ formatUTCTime(node.host_changed_at) }}
                      —— 在此之前的巡检与采样说的是旧机器
                      <template v-if="node.ssh_verify_state === 'PENDING'">;新地址还没验证过,点「全面重检」</template>
                    </b>
                  </div>
                </div>
              </div>
              <div v-if="node.public_remark" class="nd__card-foot">对用户显示的备注:{{ node.public_remark }}</div>
            </section>

            <section class="nd__card">
              <div class="nd__card-head">
                <span class="nd__card-head-title">
                  到期 / 续费
                  <LbInfoTip
                    :width="320"
                    text="商家账单的到期时间,与「流量」里的周期重置时间是两回事。面板只提醒、不代为扣款;「自动续费」登记的是商家那边已经开着的状态,到期前照样提醒,好确认它真的续上了。"
                  />
                </span>
                <button type="button" class="lb-linkbtn nd__card-link" @click="expiryOpen = true">续费 / 修改 ›</button>
              </div>
              <div class="nd__card-body">
                <div v-if="!node.expiry || node.expiry.state === 'UNSET'" class="nd__card-note nd__expiry-empty">
                  <span>还没登记商家到期时间 —— 登记后到期前会按系统设置的提前天数推送提醒。</span>
                  <a-button size="small" @click="expiryOpen = true">登记到期时间</a-button>
                </div>
                <div v-else class="nd__kv">
                  <div><span>状态</span><b><LbStatusTag :meta="expiryStatusMeta(node.expiry)" /></b></div>
                  <div><span>到期时间</span><b class="lb-tabular">{{ expiryText(node.expiry) }}</b></div>
                  <div>
                    <span>商家</span>
                    <b>
                      <a v-if="node.expiry.vendor_url" :href="node.expiry.vendor_url" target="_blank" rel="noopener">
                        {{ node.expiry.vendor_name || node.expiry.vendor_url }}
                      </a>
                      <template v-else>{{ node.expiry.vendor_name || '—' }}</template>
                    </b>
                  </div>
                  <div>
                    <span>商家自动续费</span>
                    <b>{{ node.expiry.auto_renew ? '已开启(到期仍会提醒确认)' : '未开启' }}</b>
                  </div>
                  <div>
                    <span>到期提醒</span>
                    <b>
                      {{
                        !node.expiry.reminder_enabled
                          ? '已关闭'
                          : node.expiry.lead_days.length
                            ? `提前 ${node.expiry.lead_days.join(' / ')} 天`
                            : '按系统设置的提前天数'
                      }}
                    </b>
                  </div>
                  <div><span>上次提醒</span><b>{{ lastNoticeText }}</b></div>
                  <div v-if="node.expiry.note" class="nd__kv-wide"><span>备注</span><b>{{ node.expiry.note }}</b></div>
                </div>
              </div>
            </section>

            <!-- 服务巡检与上面标题旁那排状态是两回事:那些说的是"上次探测能不能连上、
                 上次部署成不成功",这一张说的是"此刻还能不能服务用户"。
                 一台 ONLINE 的机器完全可能跑着一个已经死掉的 sing-box。
                 只读检查里与"这台机器通不通、是什么"有关的三个放在这里,
                 其余跟着各自的数据走(同步流量在流量 Tab,采集资源在资源 Tab,
                 比对配置在部署 Tab)。 -->
            <section class="nd__card nd__card--span">
              <div class="nd__card-head">
                <span class="nd__card-head-title">
                  服务现状
                  <LbInfoTip
                    :width="320"
                    text="「连不上」= SSH 都不通,服务是死是活并不知道,可能只是机器在重启;「没在跑」= 服务定义在、进程确实没跑,巡检(开着自动恢复时)会去拉起它。每个 Mieru 入口一个实例,逐个列出。"
                  />
                </span>
                <span class="nd__card-head-side">
                  <span v-if="health" class="nd__card-note">
                    巡检于 {{ formatUTCTime(health.checked_at) }}
                    <template v-if="isPreChange(node, health.checked_at)">
                      · 那时管理地址还没改,结果说的是旧机器
                    </template>
                  </span>
                  <button type="button" class="lb-linkbtn nd__card-link" @click="goTab('entries')">服务卡片与启停 ›</button>
                </span>
              </div>
              <div class="nd__card-body">
                <div v-if="!health" class="nd__card-note">
                  巡检还没跑到这台机器,或者服务巡检未启用。服务此刻在不在跑,去「入口与转发」的服务卡片上点「检查」。
                </div>
                <div v-else class="nd__health">
                  <span v-if="node.role !== 'RELAY'" class="nd__health-item" :title="health.singbox_detail">
                    sing-box
                    <LbStatusTag kind="service" :status="health.singbox" />
                  </span>
                  <span class="nd__health-item" :title="health.nginx_detail">
                    nginx 转发
                    <LbStatusTag kind="service" :status="health.nginx" />
                  </span>
                  <span
                    v-if="health.realm && health.realm !== 'NOT_APPLICABLE'"
                    class="nd__health-item"
                    :title="health.realm_detail"
                  >
                    realm 转发
                    <LbStatusTag kind="service" :status="health.realm" />
                  </span>
                  <!-- **每个 Mieru 入口一行,点名。** 一个入口一个 mita 实例,
                       它们各自独立地跑与崩 —— 合成一个状态的话,挂了哪一个看不出来,
                       而要去救的也只是其中一个。 -->
                  <span
                    v-for="m in health.mieru ?? []"
                    :key="m.inbound_id"
                    class="nd__health-item"
                    :title="m.detail"
                  >
                    {{ m.display_name }}
                    <LbStatusTag kind="service" :status="m.state" />
                  </span>
                  <span v-if="health.recovered" class="nd__health-note nd__health-note--ok">
                    面板刚刚自动把它拉起来了
                  </span>
                  <span v-else-if="health.recover_error" class="nd__health-note nd__health-note--bad">
                    自动恢复失败:{{ health.recover_error }}
                  </span>
                </div>

                <!-- 这一排都不改动节点状态,结果一律弹窗呈现。点错了最坏结果是白等几秒。 -->
                <div class="nd__toolrow">
                  <span class="nd__tools-label">只读检查</span>
                  <a-button size="small" class="lb-btn-ghost lb-btn-ghost--text" :loading="running === '测试 SSH'" :disabled="!!running && running !== '测试 SSH'" @click="doTestSSH">测试 SSH</a-button>
                  <a-button size="small" class="lb-btn-ghost lb-btn-ghost--text" :loading="running === '探测'" :disabled="!!running && running !== '探测'" @click="doProbe">探测</a-button>
                  <!-- 这一下只是算方案并与当前值对比,不写节点。要不要应用在面板里另点。 -->
                  <a-button
                    size="small"
                    class="lb-btn-ghost lb-btn-ghost--text"
                    :loading="running === 'TCP 调优检查'"
                    :disabled="!!running && running !== 'TCP 调优检查'"
                    title="按这台机器的内存现算一份内核参数方案,先看后应用"
                    @click="doTuning"
                  >
                    TCP 调优
                  </a-button>
                  <!-- 全面重检会改动面板里的记录(探测写档案、采集写样本),但不动节点,
                       所以放在这一排的末尾而不是「⋯」里。 -->
                  <a-button size="small" class="lb-btn-ghost lb-btn-ghost--text" :disabled="!!running" @click="node && recheck.start(node)">
                    全面重检
                  </a-button>
                </div>
              </div>
            </section>

            <!-- 可选节点 Agent(VNext AGENT01–06):默认不装,只做状态采集。 -->
            <section class="nd__card nd__card--span">
              <div class="nd__card-head">
                <span class="nd__card-head-title">
                  Agent(可选)
                  <LbInfoTip
                    :width="320"
                    text="默认不装:节点上跑的只有上游软件,面板一行代码都不常驻。启用之后只做状态采集(CPU、内存、磁盘、网卡速率),节点主动连主控上报;配置下发、启停与探测仍走 SSH。可见内存不足 96 MiB 的机器上不装。"
                  />
                </span>
              </div>
              <div class="nd__card-body">
                <NodeAgentCard :node="node" :live="activeAgent" />
              </div>
            </section>

            <!-- 云实例(V17):只对绑了阿里云实例的机器显示。用量是账号级的,卡片里写明。 -->
            <CloudInstanceCard v-if="node.cloud" class="nd__card--span" :node="node" @changed="reload" />
          </div>
        </a-tab-pane>

        <a-tab-pane key="entries" tab="入口与转发">
          <NodeEntriesPanel
            :key="node.id"
            :node="node"
            :tiers="tiers"
            @busy="(label) => (running = label)"
            @changed="reload"
          />

          <!-- 落地协议、握手目标、TFO 全是【入口】的属性,一台机器上
               可以有好几组。中转机上一个入口都没有,这一块整个不出现 ——
               渲染一份从来没有生效过的配置看起来像是配好了。

               放在入口列表下面:它回答的是「每个入口节点上生效的是什么」,
               与上面那张可增删改的列表是同一批对象的两个视角。
               每个入口一块自己的子卡片,块与块之间靠底色与间距分开,
               而不是几十行键值排成一列。 -->
          <section v-if="!isRelay" class="nd__card nd__card--wide">
            <div class="nd__card-head">
              <span class="nd__card-head-title">入口与配置版本</span>
              <span class="nd__card-head-side">
                <!-- sing-box 的配置版本是整台机器的属性,放在头部。没有 sing-box 时
                     不出现 —— 显示「rev 0 / 从未部署」会催着管理员去部署一份空配置。
                     判空要看原值,不能靠 shortHash 的返回值:它对空串返回的是「—」,
                     而「—」在本项目里的含义是「读取失败」,与「还没部署过」是两回事。 -->
                <span v-if="hasSingBox" class="nd__card-note lb-mono" :title="node.deployed_config_sha256">
                  rev {{ node.config_revision }} ·
                  {{ node.deployed_config_sha256 ? `已部署 ${shortHash(node.deployed_config_sha256)}` : '从未部署' }}
                  <!-- API 端口是 sing-box 的统计接口,只回环;这台机器上没有
                       sing-box 时它指向一个谁都没在听的号码 —— 显示出来会让排查的人
                       以为该去查为什么连不上。 -->
                  · API {{ node.api_port }} 仅回环
                </span>
                <!-- 写的是【公网端口】—— 那是用户实际要连的号码。NAT 机器上两者不同,
                     而那正是排查「连不上」时第一个要看的东西。Mieru 的端口段也在里面。 -->
                <span class="nd__card-note lb-mono">端口 {{ portSummary || '无' }}</span>
              </span>
            </div>
            <div class="nd__card-body">
                <!-- 判据要把 Mieru 一起算上:只有 Mieru 入口的机器上用户是连得上的,
                     而「谁都连不上」在那种机器上是错的 —— 一句错误的告警
                     会让管理员去修一台本来就好好的机器。 -->
              <div v-if="!inbounds.length && !mierus.length" class="nd__card-note">
                这台机器上一个入口都没有 —— 服务会正常运行,但谁都连不上。
              </div>
              <div v-else-if="!inbounds.length" class="nd__card-note">
                这台机器上只有 Mieru 入口,没有 sing-box 入口。
              </div>
              <div class="nd__ibs">
              <div v-for="i in inbounds" :key="i.id" class="nd__ib">
                <div class="nd__ib-head">
                  <span class="nd__ib-name">{{ i.display_name }}</span>
                  <span class="nd__ib-tag lb-mono">{{ i.tag }}</span>
                  <!-- 标签显示的是【已经生效】的协议,与入口列表同一个函数:
                       改协议到部署成功之间的窗口里,用户实际连的还是旧的。 -->
                  <LbStatusTag :meta="inboundProtocolMeta(i)" />
                </div>
                <div class="nd__kv nd__ib-kv">
                  <!-- 公网端口与监听端口相同时只写一个号码。写成「公网 443 → 主机 443」
                       是把同一个数字说两遍,而那正好会让人以为这台机器上配了端口转发。 -->
                  <div class="nd__kv-wide">
                    <span>端口</span>
                    <b class="lb-mono">
                      <template v-if="(i.public_port || i.listen_port) === i.listen_port">{{ i.listen_port }}</template>
                      <template v-else>公网 {{ i.public_port }} → 主机 {{ i.listen_port }}</template>
                    </b>
                  </div>
                  <!-- 「期望」与「节点上生效」分两行,不合成一行。
                       合起来只能显示其中一个:显示期望值会让管理员以为切换已经
                       完成(而节点上还是旧协议),显示生效值又看不出他刚才改过。 -->
                  <div><span>期望协议</span><b>{{ PROTOCOL_LABEL[i.protocol] }}</b></div>
                  <div>
                    <span>节点上生效</span>
                    <b
                      :style="{
                        color:
                          i.deployed_protocol && i.deployed_protocol !== i.protocol
                            ? color.warning
                            : undefined,
                      }"
                    >
                      {{ i.deployed_protocol ? PROTOCOL_LABEL[i.deployed_protocol] : '从未部署' }}
                    </b>
                  </div>
                  <!-- 不计流量要在这里说出来:这个入口的流量既不进用户额度,
                       也不进「流量」Tab 的代理流量 —— 不写的话,那张图上
                       少的那一截没有任何解释。 -->
                  <div v-if="i.unmetered || i.deployed_unmetered" class="nd__kv-wide">
                    <span>流量计量</span>
                    <b :style="{ color: color.warning }">
                      {{
                        i.unmetered && i.deployed_unmetered
                          ? '不计流量 —— 不计入任何用户额度,也不计入这台机器的周期用量'
                          : i.unmetered
                            ? '不计流量(待部署,节点上仍在计量)'
                            : '按用户计量(待部署,节点上仍是不计流量)'
                      }}
                    </b>
                  </div>
                  <template v-if="i.protocol === 'SHADOWSOCKS'">
                    <div class="nd__kv-wide">
                      <span>加密方法</span>
                      <b class="lb-mono">{{ i.ss_method || '—' }}</b>
                    </div>
                  </template>
                  <!-- Snell 不用 REALITY,那几行一律不渲染 ——
                       显示一个"握手目标:未设置"会让人以为还有一步没做,
                       而这个协议里根本没有那一步。 -->
                  <template v-else-if="i.protocol === 'SNELL'">
                    <div>
                      <span>Snell 版本</span>
                      <b class="lb-mono">v{{ i.snell_version || '—' }}</b>
                    </div>
                    <div>
                      <span>{{ i.snell_version === 5 ? '混淆' : '流量整形' }}</span>
                      <b class="lb-mono">
                        {{
                          i.snell_version === 5
                            ? i.snell_obfs_mode || 'none'
                            : i.snell_v6_mode || 'default'
                        }}
                      </b>
                    </div>
                    <div v-if="i.snell_version === 5 && i.snell_obfs_mode !== 'none'">
                      <span>伪装 Host</span>
                      <b class="lb-mono">{{ i.snell_obfs_host || '—' }}</b>
                    </div>
                    <div class="nd__kv-wide">
                      <span>凭据模式</span>
                      <b :style="{ color: i.snell_shared_psk ? color.warning : undefined }">
                        {{
                          i.snell_shared_psk
                            ? '共享 psk —— 无分用户流量,撤销要换 psk'
                            : '逐用户 userkey'
                        }}
                      </b>
                    </div>
                    <div class="nd__kv-wide">
                      <span>可用客户端</span>
                      <b>
                        {{
                          i.snell_shared_psk
                            ? 'sing-box 1.14+ / Surge / Clash · mihomo'
                            : i.snell_version === 6
                              ? 'sing-box 1.14+ / Surge / mihomo 1.19.35+'
                              : 'sing-box 1.14+ / Surge'
                        }}
                        —— 两种模式都不进 URI 订阅
                      </b>
                    </div>
                  </template>
                  <template v-else-if="i.protocol === 'WIREGUARD'">
                    <div v-if="i.blocked_reason" class="nd__kv-wide">
                      <span>不会下发</span>
                      <b :style="{ color: color.danger }">{{ i.blocked_reason }}</b>
                    </div>
                    <div class="nd__kv-wide">
                      <span>服务端公钥</span>
                      <b class="lb-mono" :style="{ color: i.deployed_wg_public_key && i.deployed_wg_public_key !== i.wg_public_key ? color.warning : undefined }">
                        {{ i.wg_public_key || '—' }}{{ i.deployed_wg_public_key && i.deployed_wg_public_key !== i.wg_public_key ? '(待部署,节点上仍是旧的那把)' : '' }}
                      </b>
                    </div>
                    <div><span>预共享密钥</span><b>{{ i.wg_psk ? '每个用户一把' : '未启用' }}</b></div>
                    <div><span>MTU</span><b class="lb-mono">{{ i.wg_mtu || '自动(1408)' }}</b></div>
                    <div><span>客户端 DNS</span><b class="lb-mono">{{ i.wg_dns || '默认' }}</b></div>
                    <div><span>隧道内 IPv6</span><b>{{ i.wg_ipv6 ? '下发' : '不下发' }}</b></div>
                    <div class="nd__kv-wide">
                      <span>可用客户端</span>
                      <b>标准 .conf / sing-box / mihomo —— 不进 URI 订阅,一条线路同时只能一台设备用</b>
                    </div>
                  </template>
                  <template v-else-if="i.protocol === 'ANYTLS' && i.tls_mode && i.tls_mode !== 'REALITY'">
                    <div>
                      <span>TLS 模式</span>
                      <b>{{ i.tls_mode === 'CERT' ? '正式证书(按 CA 校验)' : '自签证书(客户端固定指纹)' }}</b>
                    </div>
                    <div>
                      <span>SNI</span>
                      <b class="lb-mono">{{ i.tls_server_name || '未填' }}</b>
                    </div>
                    <div class="nd__kv-wide">
                      <span>证书指纹</span>
                      <b class="lb-mono">{{ i.tls_cert_fingerprint ? i.tls_cert_fingerprint.slice(0, 32) + '…' : '—' }}</b>
                    </div>
                    <div class="nd__kv-wide">
                      <span>证书到期</span>
                      <b><LbTimeText :value="i.tls_cert_not_after || null" empty="—" /></b>
                    </div>
                  </template>
                  <template v-else>
                    <div>
                      <span>握手目标</span>
                      <b class="lb-mono">
                        {{ i.reality_dest || '未设置'
                        }}<template v-if="i.reality_dest">:{{ i.reality_dest_port }}</template>
                      </b>
                    </div>
                    <div>
                      <span>最大 TLS 记录</span>
                      <b
                        class="lb-mono"
                        :style="{
                          color: i.handshake_max_record_size > 8192 ? color.danger : undefined,
                        }"
                      >
                        {{ i.handshake_max_record_size || '未实测' }} / 8192
                      </b>
                    </div>
                    <div class="nd__kv-wide">
                      <span>上次实测</span>
                      <b><LbTimeText :value="i.handshake_checked_at" empty="从未实测" /></b>
                    </div>
                  </template>
                  <!-- 与协议一样分两行。TFO 必须两端一致才有意义,而"改了没部署"
                       的那段时间里订阅下发的是旧值 —— 只显示一个的话,
                       管理员看到「已开启」会以为客户端那边也已经在用了。 -->
                  <div v-if="i.protocol !== 'WIREGUARD'"><span>TCP Fast Open</span><b>{{ i.tcp_fast_open ? '已开启' : '未开启' }}</b></div>
                  <div>
                    <span>节点上生效</span>
                    <b
                      :style="{
                        color:
                          i.tcp_fast_open !== i.deployed_tcp_fast_open ? color.warning : undefined,
                      }"
                    >
                      {{ i.deployed_tcp_fast_open ? '已开启' : '未开启' }}
                    </b>
                  </div>
                </div>
              </div>
              <!-- Mieru 入口同样一块一个。它们不是 sing-box 的入站:服务端是 mita,
                   另一个进程、另一套服务定义、逐入口各自下发 ——
                   头上的「Mieru」种类标记就是为了不让人以为 rev N 也管着它们。 -->
              <div v-for="m in mierus" :key="`m${m.id}`" class="nd__ib">
                <div class="nd__ib-head">
                  <span class="nd__ib-kind">Mieru</span>
                  <span class="nd__ib-name">{{ m.display_name }}</span>
                  <LbStatusTag :meta="mieruTransportMeta(m)" />
                </div>
                <div class="nd__kv nd__ib-kv">
                  <!-- Mieru 的端口是一**段**,客户端会在整段里跳,那是这个协议的
                       主要抗封锁特性;公网段与监听段可以是两个不相干的号码段。 -->
                  <div>
                    <span>期望端口段</span>
                    <b class="lb-mono">
                      {{ portRangeText(m.listen_port_start, m.listen_port_end) }}
                      <template v-if="m.public_port_start">
                        → 公网 {{ portRangeText(m.public_port_start, m.public_port_end) }}
                      </template>
                    </b>
                  </div>
                  <div>
                    <span>节点上生效</span>
                    <b
                      class="lb-mono"
                      :style="{ color: mieruPending(m) ? color.warning : undefined }"
                    >
                      {{
                        m.deployed_transport
                          ? portRangeText(m.deployed_listen_port_start, m.deployed_listen_port_end)
                          : '从未下发'
                      }}
                    </b>
                  </div>
                  <div><span>期望传输层</span><b class="lb-mono">{{ m.transport }}</b></div>
                  <div>
                    <span>节点上生效</span>
                    <b
                      class="lb-mono"
                      :style="{
                        color:
                          m.deployed_transport && m.deployed_transport !== m.transport
                            ? color.warning
                            : undefined,
                      }"
                    >
                      {{ m.deployed_transport || '从未下发' }}
                    </b>
                  </div>
                  <div class="nd__kv-wide">
                    <span>出口</span>
                    <b>{{ m.chain_target_kind ? '经本机 sing-box 转一跳到落地' : '本机直连' }}</b>
                  </div>
                </div>
              </div>
              </div>
            </div>
            <div v-if="protocolMismatch" class="nd__card-foot">
              有入口改了协议但还没部署。<strong>节点上仍在运行旧协议,订阅里下发的也是它</strong>
              —— 现在的用户不会断线。部署之后才切换,届时那个入口的用户都要重新拉一次订阅。
            </div>
            <div v-else-if="needsPortForward" class="nd__card-foot">
              有入口的公网端口与主机端口不同 —— 需自行配置端口转发,
              面板只让 sing-box 监听主机端口。
            </div>
          </section>
        </a-tab-pane>

        <a-tab-pane key="traffic" tab="流量">
          <!-- 同步流量跟着它要影响的数字走:点完之后变的正是下面这几张。 -->
          <div v-if="!isRelay" class="nd__range">
            <a-button
              size="small"
              :loading="running === '同步流量'"
              :disabled="!!running && running !== '同步流量'"
              @click="doSyncTraffic"
            >
              同步流量
            </a-button>
            <span class="nd__card-note">
              立刻读一次 sing-box 与每个 Mieru 实例的计数器并入账,顺带拉一次 vnStat;定时同步照常进行。
            </span>
          </div>

          <section class="nd__card nd__card--block">
            <div class="nd__card-head">
              <span class="nd__card-head-title">
                本周期流量
                <LbInfoTip
                  v-if="cycle"
                  :width="320"
                  :text="
                    '额度只做统计与预警,不会停止 sing-box、不禁用节点,也不改订阅开关。' +
                    (cycle.billing_factor > 1
                      ? '这台机器按进出合计计费:一次用户下载在网卡上要走两趟(从源站收一份、再发给客户端一份),所以主机口径约是代理转发量的两倍。额度填的就是 VPS 商给的数字。'
                      : '这台机器按出站计费,与 sing-box 的计数 1:1。若你的 VPS 是进出合计计费,到编辑里把「计费口径」改成双向。') +
                    '换算不含 TCP/IP 头、重传,以及系统更新、SSH 这些不走代理的流量,实际账单通常还要再高几个百分点。'
                  "
                />
              </span>
              <span v-if="cycle" class="nd__card-note">
                {{
                  cycle.reset_cycle === 'MONTHLY'
                    ? `每月 ${cycle.reset_day} 日 00:00 UTC 重置`
                    : '不重置,统计创建以来的累计流量'
                }}
              </span>
            </div>
            <div class="nd__card-body">
              <!-- 「不计」与「读不到」必须分开。后者带重试按钮,
                   而前者重试一万次也不会有数字。 -->
              <div v-if="!metered" class="nd__card-note">
                {{ notMeteredReason || '中转主机,面板不计流量' }}
              </div>
              <LbEmptyState
                v-else-if="trafficError"
                variant="error"
                title="流量数据暂时读不到"
                @retry="reload"
              />
              <template v-else-if="cycle">
                <LbQuotaBar
                  :used-bytes="cycle.used_bytes"
                  :quota-bytes="cycle.quota_bytes"
                  :warning-level="cycle.warning_level"
                  size="md"
                />
                <div class="nd__kv nd__kv--4">
                  <!-- 两个口径都摆出来。只给折算值的话,管理员对不上 sing-box 的
                       数字;只给原值的话,又对不上 VPS 商的账单。 -->
                  <div>
                    <span>代理转发(sing-box 计数)</span>
                    <b class="lb-mono">{{ formatBytes(cycle.proxy_bytes) }}</b>
                  </div>
                  <div>
                    <span>{{ cycle.quota_source === 'HOST_NIC' ? '主机口径(代理折算段 + 网卡实测段)' : `主机口径·代理折算${cycle.billing_factor > 1 ? `(双向 ×${cycle.billing_factor})` : '(出站 ×1)'}` }}</span>
                    <b class="lb-mono">{{ formatBytes(cycle.used_bytes) }}</b>
                  </div>
                  <div><span>上行</span><b class="lb-mono">{{ formatBytes(cycle.uplink_bytes) }}</b></div>
                  <div><span>下行</span><b class="lb-mono">{{ formatBytes(cycle.downlink_bytes) }}</b></div>
                  <div>
                    <span>剩余</span>
                    <!-- 不限量时后端给 null,不能当 0 用 —— 那会画成「剩余 0」。 -->
                    <b class="lb-mono">
                      {{ cycle.remaining_bytes === null ? '不限量' : formatBytes(cycle.remaining_bytes) }}
                    </b>
                  </div>
                  <div>
                    <span>周期起点</span>
                    <b><LbTimeText :value="cycle.period_start" mode="cycle" /></b>
                  </div>
                  <div class="nd__kv-wide">
                    <span>下次重置</span>
                    <b>
                      <LbTimeText v-if="cycle.next_reset_at" :value="cycle.next_reset_at" mode="cycle" />
                      <template v-else>不重置</template>
                    </b>
                  </div>
                </div>
                <NodeQuotaSourcePanel v-if="node" :node-id="node.id" :cycle="cycle" @changed="reload" />
              </template>
            </div>
          </section>

          <!-- 实时曲线。只在这个 Tab 打开时读,2 分钟没操作就停 ——
               一个忘了关的标签页不该每 2 秒占一次节点锁。 -->
          <div class="nd__chart">
            <div class="nd__chart-title">
              实时网卡速率<template v-if="liveIface">({{ liveIface }})</template>
              <span v-if="liveNow && !livePaused" class="nd__card-note">
                · 下行 {{ formatRate(liveNow.rx) }} · 上行 {{ formatRate(liveNow.tx) }}
              </span>
            </div>
            <div v-if="livePaused" class="nd__live-paused">
              实时流量获取已暂停 —— 2 分钟没有页面操作,已停止读取,不再占用这台机器的连接。
              <a-button size="small" type="primary" @click="resumeLive">刷新</a-button>
            </div>
            <template v-else>
              <div v-if="liveError" class="nd__card-note">读不到网卡计数:{{ liveError }}</div>
              <LbEmptyState
                v-else-if="liveLabels.length < 2"
                variant="empty"
                title="正在读第一组数据…"
                description="每 2 秒经 SSH 读一次 /proc/net/dev,速率按两次读数之差算。"
              />
              <MetricsChart
                v-else
                :labels="liveLabels"
                :series="liveSeries"
                :format="formatRate"
                :height="160"
              />
            </template>
            <div class="nd__card-note">
              每 2 秒经 SSH 读一次网卡累计字节(不用 iftop:它是给人排查用的交互式工具),只在这个
              Tab 打开时读;2 分钟没有操作自动停。
            </div>
          </div>

          <!-- 粒度切换在图的左上角,两张柱状图共用。 -->
          <div class="nd__range">
            <a-segmented
              v-model:value="granularity"
              :options="[
                { label: '小时流量', value: 'hour' },
                { label: '日流量', value: 'day' },
                { label: '月流量', value: 'month' },
              ]"
              size="small"
            />
            <span class="nd__card-note">
              {{ granularityNote }} · 悬停查看用量 · 空心柱表示没有记录(不补 0、不插值)
            </span>
          </div>
          <LbEmptyState
            v-if="seriesError || trafficError"
            variant="error"
            title="流量数据暂时读不到"
            @retry="reload"
          />
          <template v-else>
            <div class="nd__chart">
              <div class="nd__chart-title">代理流量(面板按用户计量:sing-box + Mieru)</div>
              <template v-if="metered">
                <LbSparkline
                  :points="proxyPoints"
                  type="bar"
                  :height="140"
                  :label-format="bucketLabel"
                />
              </template>
              <div v-else class="nd__card-note">
                {{ notMeteredReason || '中转主机,面板不计代理流量' }}
              </div>
            </div>
            <div class="nd__chart">
              <div class="nd__chart-title">主机流量(vnStat,网卡视角)</div>
              <template v-if="series?.host_state?.installed">
                <LbSparkline
                  :points="hostPoints"
                  type="bar"
                  :height="140"
                  :label-format="bucketLabel"
                />
                <div class="nd__card-note">
                  vnStat {{ series.host_state.vnstat_version }} · 网卡
                  {{ series.host_state.iface }} · 上次同步
                  {{ series.host_state.synced_at ? formatUTCTime(series.host_state.synced_at) : '—' }}
                  <template v-if="series.host_state.last_error">
                    · 上次出错:{{ series.host_state.last_error }}
                  </template>
                  <br />
                  机器视角与用户视角对不上是正常的:这里还包括 SSH、系统更新、面板自己的同步,
                  以及「不计流量」入口的流量。桶按节点本机时区切,标签按 UTC;vnstat 自己每 5
                  分钟落一次库,面板每 5 分钟拉一次,「同步流量」会立刻拉。
                </div>
              </template>
              <div v-else class="nd__card-note">
                这台机器上还没有 vnStat(或者面板还没确认过)。装上之后从那一刻开始记;
                「同步流量」也会顺带装。
                <a-button
                  size="small"
                  :loading="running === '安装 vnStat'"
                  :disabled="!!running"
                  @click="doInstallHostTraffic"
                >
                  安装 vnStat
                </a-button>
              </div>
            </div>
          </template>
        </a-tab-pane>

        <a-tab-pane key="metrics" tab="资源">
          <section class="nd__card nd__card--block">
            <div class="nd__card-head">
              <span class="nd__card-head-title">
                当前资源
                <LbInfoTip
                  :width="280"
                  :text="`阈值 ${threshold.usageWarn}% 转黄、${threshold.usageDanger}% 转红。128MB 的机器内存曲线本来就贴着高位走,阈值定低了会天天报警。Agent 历史按分钟聚合。`"
                />
              </span>
              <span class="nd__card-head-side">
                <span v-if="latest" class="nd__card-note">
                  采样 <LbTimeText :value="latest.collected_at" /><template v-if="activeAgent"> · {{ activeAgent.frame.p }} 秒上报</template>
                </span>
                <a-button size="small" @click="resourceLive = !resourceLive">
                  {{ resourceLive ? '停止实时查看' : '查看实时 Agent' }}
                </a-button>
                <!-- 采集跟着它要刷新的数字走。打开页面不主动采:那是一条 SSH 会话,
                     128MB 的小鸡上这笔开销比它提供的"实时"更值得在意。 -->
                <a-button
                  size="small"
                  :loading="running === '采集资源'"
                  :disabled="!!running && running !== '采集资源'"
                  @click="doCollectMetrics"
                >
                  采集资源
                </a-button>
              </span>
            </div>
            <div class="nd__card-body">
              <!-- 这是空态不是错误态:采集是可选能力,配置里能关掉。 -->
              <LbEmptyState
                v-if="!latest"
                variant="empty"
                title="还没有采样"
                description="采集按固定间隔在后台进行,也可以点右上角的「采集资源」立刻取一次。"
              />
              <div v-else class="nd__res">
                <div v-for="u in resCells" :key="u.label" class="nd__res-cell">
                  <div class="nd__res-head">
                    <LbIcon :name="u.icon" :size="15" />
                    <span>{{ u.label }}</span>
                  </div>
                  <div class="nd__res-value lb-tabular" :style="{ color: u.pct !== null && u.pct >= threshold.usageWarn ? usageColor(u.pct) : undefined }">
                    {{ u.value }}
                  </div>
                  <span v-if="u.pct !== null" class="nd__usage-track">
                    <span
                      class="nd__usage-fill"
                      :style="{ width: Math.min(u.pct, 100) + '%', background: usageColor(u.pct) }"
                    />
                  </span>
                  <span v-else class="nd__usage-track nd__usage-track--none" />
                  <div class="nd__res-sub lb-tabular">{{ u.sub }}</div>
                </div>
              </div>
            </div>
          </section>

          <div class="nd__range">
            <a-segmented
              v-model:value="metricsHours"
              :options="[
                { label: '6h', value: 6 },
                { label: '24h', value: 24 },
                { label: '72h', value: 72 },
                { label: '168h', value: 168 },
              ]"
              size="small"
            />
            <span v-if="agentBytes" class="nd__card-note" title="仅统计区间内有连续计数器的 Agent 样本。跨重启或网卡重置的部分不计入，也不参与计费。">
              Agent 可核对流量 ↓ {{ formatBytes(agentBytes.rx) }} · ↑ {{ formatBytes(agentBytes.tx) }}
            </span>
            <span class="nd__card-note">只读库中已有采样,不主动触发 SSH 采集 · 横轴按时间等距,采样中断处留空不连线</span>
          </div>
          <LbEmptyState
            v-if="metricsHistory.length === 0"
            variant="empty"
            title="这段时间没有采样"
            description="资源记录默认保留 7 天。也可以点上面的「采集资源」立刻取一次。"
          />
          <template v-else>
            <!-- CPU 与内存并排:两者都是百分比、同一条横轴,并排才看得出
                 「内存涨的时候 CPU 有没有跟着涨」。网速单位不同、曲线两条,独占一行。
                 百分比类固定纵轴上限 100:不固定的话 3% 的曲线会被拉满整张图,
                 看起来像 CPU 打满了。 -->
            <div class="nd__charts-2">
              <div class="nd__chart">
                <div class="nd__chart-title">CPU</div>
                <MetricsChart
                  :labels="metricLabels" :gaps="metricGaps"
                  :series="cpuSeries"
                  :format="formatPercent"
                  :max-override="100"
                />
              </div>
              <div class="nd__chart">
                <div class="nd__chart-title">内存</div>
                <MetricsChart
                  :labels="metricLabels" :gaps="metricGaps"
                  :series="memSeries"
                  :format="formatPercent"
                  :max-override="100"
                />
              </div>
            </div>
            <div class="nd__chart">
              <div class="nd__chart-title">网速</div>
              <MetricsChart :labels="metricLabels" :gaps="metricGaps" :series="netSeries" :format="formatRate" />
            </div>
          </template>
        </a-tab-pane>

        <!-- 网络监测(资产卡片 P0-C / P1):主控对这台机器的 TCP 探测目标与 1h / 24h / 7d 历史。
             只读库,打开这个 Tab 不触发任何探测;中转机同样可以监测(它的转发端口也是对外服务)。 -->
        <a-tab-pane key="network" tab="网络监测">
          <NodeNetworkPanel v-if="tab === 'network' && nodeId !== null" :node-id="nodeId" />
        </a-tab-pane>

        <a-tab-pane key="deploys" tab="部署与记录">
          <div class="nd__range">
            <!-- 比对配置、扫描握手目标、同步流量在中转机上都没有对应的东西:
                 它上面没有 sing-box 配置、不用 REALITY、也没有计数器。
                 留着只会让人点一下换回一句报错。 -->
            <a-button
              v-if="!isRelay"
              size="small"
              :loading="running === '比对配置'"
              :disabled="!!running && running !== '比对配置'"
              @click="doDiff"
            >
              比对配置
            </a-button>
            <a-button v-if="!isRelay" size="small" :type="needsDeploy(node) ? 'primary' : 'default'" @click="goTab('entries')">
              {{ needsDeploy(node) ? '待部署 · 去入口下发' : '去入口下发' }}
            </a-button>
            <span class="nd__card-note">
              比对只读节点上的配置、不改动它;下发在「入口与转发」里,按服务各下各的。
            </span>
          </div>

          <!-- 配置存放位置放在这里:它决定的是"部署把配置写到哪里"。 -->
          <section v-if="!isRelay" class="nd__card nd__card--block">
            <div class="nd__card-head">
              <span class="nd__card-head-title">配置存放</span>
              <span class="nd__card-note">
                当前:{{ node.config_in_ram ? '内存(/run/litebox,磁盘不留)' : '磁盘(/opt/litebox)' }}
              </span>
            </div>
            <div class="nd__card-body">
              <div class="nd__ram">
                <a-switch
                  :checked="node.config_in_ram"
                  :loading="configRAMBusy"
                  :disabled="!!running"
                  @change="(v: unknown) => toggleConfigRAM(v === true)"
                />
                <span class="nd__ram-text">
                  <span class="nd__ram-title">
                    配置不落盘
                    <LbInfoTip
                      :width="320"
                      :text="
                        node.config_in_ram
                          ? '磁盘上没有配置与备份 —— 快照、镜像、商家手里的旧硬盘上都拿不到。代价:机器重启后 sing-box 起不来,要等巡检重新下发。'
                          : '配置里有这台机器全部入口的用户凭据,以及它链出去的落地账号。改成不落盘可以让磁盘上一个字节都不留;代价是机器重启后 sing-box 起不来,要等巡检重新下发。'
                      "
                    />
                  </span>
                  <span class="nd__ram-state">
                    切换会重装服务定义并重新部署一次(重启 sing-box);失败自动退回原位置并清掉新位置的配置。
                  </span>
                </span>
              </div>
            </div>
          </section>

          <section class="nd__card">
          <div class="nd__card-head">
            <span class="nd__card-head-title">部署记录</span>
            <span v-if="deployments.length" class="nd__card-note">点一行展开每一步的结果</span>
          </div>
          <LbEmptyState
            v-if="deploymentsError && deployments.length === 0"
            variant="error"
            title="无法加载部署记录"
            description="不显示「还没有部署记录」—— 读不到不等于没有。"
            @retry="nodeId !== null && loadDeployments(nodeId)"
          />
          <LbEmptyState
            v-else-if="deployments.length === 0"
            variant="empty"
            title="还没有部署记录"
            description="执行第一次部署后,这里会记录每一步的结果。"
          />
          <div v-else-if="deploymentsError" class="nd__card-warn">
            部署记录本次刷新读取失败,下面是上一次读到的结果。
          </div>
          <a-table
            v-else
            :columns="deployColumns"
            :data-source="deployments"
            row-key="id"
            size="small"
            :pagination="{ pageSize: 10, size: 'small', hideOnSinglePage: true, showSizeChanger: false }"
            :expand-row-by-click="true"
          >
            <template #bodyCell="{ column, record }">
              <template v-if="column.key === 'rev'">
                <span class="lb-mono">{{ record.revision }}</span>
              </template>
              <template v-else-if="column.key === 'status'">
                <LbStatusTag kind="deploy" :status="record.status" />
              </template>
              <template v-else-if="column.key === 'time'">
                <LbTimeText :value="record.started_at" mode="both" />
              </template>
              <template v-else-if="column.key === 'cost'">
                <span class="lb-mono">{{ durationOf(record) }}</span>
              </template>
            </template>
            <template #expandedRowRender="{ record }">
              <DeployStepList :record="record" />
            </template>
          </a-table>
          </section>
        </a-tab-pane>
      </a-tabs>
    </template>
  </div>

  <!-- 部署一旦发出就在节点上跑,关掉弹窗不会取消它 —— 所以执行中干脆不让关。
       z-index 高于 Modal.confirm 的默认 1000:确认框收起有一段淡出动画,
       同层的话进度弹窗会在那两百毫秒里被盖住半截。 -->
  <a-modal
    v-model:open="deployOpen"
    :title="deployRunning ? '正在部署' : '部署结果'"
    :width="620"
    :z-index="1100"
    :closable="!deployRunning"
    :mask-closable="false"
    :keyboard="!deployRunning"
    :footer="null"
  >
    <div v-if="deployRunning" class="nd__deploying">
      <span class="nd__spinner" aria-hidden="true" />
      <div>
        <div class="nd__deploying-title">正在部署到 {{ node?.display_name || node?.name }}</div>
        <div class="nd__deploying-note">
          七个步骤在节点上顺序执行,通常 15~25 秒。步骤明细会在完成后一次给出 ——
          部署接口是同步的,中途没有可上报的进度。
        </div>
      </div>
    </div>
    <template v-else-if="deployAsRecord">
      <div
        class="nd__deploy-verdict"
        :class="deployAsRecord.status === 'SUCCESS' ? 'nd__deploy-verdict--ok' : 'nd__deploy-verdict--bad'"
      >
        <LbStatusTag kind="deploy" :status="deployAsRecord.status" />
        <span>
          {{
            deployAsRecord.status === 'SUCCESS'
              ? `rev ${deployAsRecord.revision} 已生效,sing-box 已重启,计数器基线已重置`
              : '节点当前运行的是回滚后的配置,用户未受影响'
          }}
        </span>
      </div>
      <DeployStepList :record="deployAsRecord" />
      <div class="nd__deploy-foot">
        <a-button type="primary" @click="deployOpen = false">完成</a-button>
      </div>
    </template>
  </a-modal>

  <!-- 唯一一个需要管理员再次提供口令的动作,所以必须是弹窗而不是工具条上的一键按钮。 -->
  <a-modal
    v-model:open="bootstrapOpen"
    title="重新引导节点"
    :width="460"
    ok-text="引导"
    cancel-text="取消"
    :mask-closable="false"
    @ok="doBootstrap"
  >
    <p class="nd__boot-note">
      用节点口令登录一次,把面板公钥重新装进 <code class="lb-mono">authorized_keys</code>。
      已有的 sing-box 与配置不受影响。留空则改用主控本机的私钥;面板密钥本来就能登录时不重新装。
    </p>
    <a-form layout="vertical">
      <a-form-item label="节点登录密码">
        <a-input-password v-model:value="bootstrapPassword" autocomplete="new-password" />
        <div class="nd__boot-help">用完即弃:不保存、不写日志、不进审计详情。</div>
      </a-form-item>
      <a-form-item>
        <a-checkbox v-model:checked="bootstrapEnablePassword">顺带打开节点的 SSH 口令登录</a-checkbox>
        <div class="nd__boot-help">
          节点的 sshd 不接受口令登录时(PasswordAuthentication no,或 root 的 PermitRootLogin 是
          prohibit-password),写一份排在最前面的配置把它打开并 reload sshd,原有的行一行不删。
          本次就是用口令登录的话什么都不改;没开成不影响接入。
        </div>
      </a-form-item>
    </a-form>
  </a-modal>

  <LbNameConfirm
    v-if="nameConfirmMeta && node"
    :open="nameConfirm !== null"
    :title="nameConfirmMeta.title"
    :name="node.name"
    :ok-text="nameConfirmMeta.okText"
    :impacts="nameConfirmMeta.impacts"
    :loading="nameConfirmLoading"
    prompt="输入内部名称以确认"
    @update:open="(v) => (nameConfirm = v ? nameConfirm : null)"
    @confirm="doNameConfirm"
  />

  <!-- 编辑表单由本页托管。抽屉时期它挂在列表页上,而整页之后列表页
       不再知道谁被打开了 —— 让它继续留在那边,就要把"当前正在编辑哪个节点"
       这件事在两个页面之间同步一遍,而那是一个必然会不同步的状态。 -->
  <NodeFormModal
    v-if="node"
    :open="editOpen"
    :node="node"
    :tiers="tiers"
    @update:open="(v) => (editOpen = v)"
    @saved="reload"
    @recheck="(_id, saved) => recheck.afterSave(node, saved)"
  />
  <NodeOpProgressModal
    :open="recheck.open.value"
    :title="recheck.title.value"
    :running="recheck.running.value"
    :deploy="recheck.result.value"
    :error="recheck.error.value"
    :note="recheck.note.value"
    @update:open="recheck.close"
  />
  <ExpiryModal
    v-if="node"
    :open="expiryOpen"
    kind="NODE"
    :object-id="node.id"
    :name="node.display_name || node.name"
    @update:open="(v) => (expiryOpen = v)"
    @changed="reload"
  />
</template>

<style scoped>
/* 整页容器。间距比列表页紧一档:标题下面紧跟着的是横幅与 Tab。 */
.nd {
  gap: var(--sp-4);
}

/* 返回:32px 方形图标按钮,与标题同一行。 */
.nd__back {
  flex: none;
  width: 32px;
  height: 32px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  border: 1px solid var(--sep);
  border-radius: var(--r-btn);
  background: var(--surface);
  box-shadow: var(--shadow-xs);
  color: var(--text2);
  transition: background var(--dur-fast), color var(--dur-fast);
}
.nd__back:hover {
  background: var(--surface2);
  color: var(--text);
}

/* 标题与操作按钮同一行。窄屏换行 —— 桌面的紧凑排布可以缩间距,
   但不能把主按钮挤出可视区。 */
.nd__bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
}

.nd__head {
  display: flex;
  flex-direction: column;
  gap: 8px;
  min-width: 0;
}

.nd__title {
  display: flex;
  align-items: center;
  gap: var(--sp-2);
  flex-wrap: wrap;
}

.nd__name {
  margin: 0 2px 0 4px;
  font-size: var(--fs-2xl);
  font-weight: 600;
  letter-spacing: -0.02em;
  line-height: 1.25;
}

.nd__actions {
  display: flex;
  align-items: center;
  gap: 8px;
  flex: none;
}
.nd__more.ant-btn {
  width: 36px;
  height: 36px;
  min-width: 36px;
  color: var(--text2);
}

.nd__skel {
  display: flex;
  flex-direction: column;
  gap: 20px;
  padding-top: 8px;
}

.nd__fail {
  align-items: flex-start;
  padding: var(--sp-4) var(--sp-5);
  border-color: var(--bad-border);
}

.nd__fail-title {
  font-size: var(--fs-md);
  font-weight: 600;
}

.nd__fail-body {
  margin-top: 4px;
  font-size: var(--fs-sm);
  line-height: 1.6;
  color: var(--text2);
  white-space: pre-wrap;
}

.nd__fail-rb {
  margin-top: 6px;
  font-size: var(--fs-sm);
  color: var(--text2);
}

.nd__fail-acts {
  display: flex;
  gap: 8px;
  margin-top: 12px;
}

.nd__strip {
  gap: 16px;
}

.nd__health {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 12px;
  font-size: var(--fs-sm);
}
.nd__health-label,
.nd__tools-label {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  color: var(--text3);
  font-weight: 500;
  white-space: nowrap;
}
.nd__health-item {
  display: inline-flex;
  align-items: center;
  gap: 6px;
}
.nd__health-note--ok {
  color: var(--ok);
  font-size: var(--fs-sm);
}
.nd__health-note--bad {
  color: var(--bad);
  font-size: var(--fs-sm);
}
.nd__health-time {
  margin-left: auto;
  color: var(--text3);
  font-size: var(--fs-xs);
  font-variant-numeric: tabular-nums;
}

.nd__sort {
  padding: 1px 7px;
  border-radius: var(--r-sm);
  background: var(--fill);
  font-size: var(--fs-xs);
  font-weight: 600;
  color: var(--text2);
}

/* 概览网格里横跨整行的卡片(服务现状)。 */
.nd__card--span {
  grid-column: 1 / -1;
}

/* Tab 里单独成块的卡片:与下面的图表 / 表格之间留一档。 */
.nd__card--block {
  margin-bottom: 16px;
}

.nd__toolrow {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
  margin-top: 14px;
  padding-top: 12px;
  border-top: 1px solid var(--sep2);
}

.nd__expiry-empty {
  display: flex;
  align-items: center;
  gap: 12px;
  flex-wrap: wrap;
}

/* CPU 与内存并排,窄屏折成一列。 */
.nd__charts-2 {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 16px;
}
.nd__charts-2 .nd__chart {
  margin-bottom: 16px;
  min-width: 0;
}

.nd__maint {
  font-size: var(--fs-sm);
  color: var(--purple);
}

.nd__tools {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
  padding: 12px 20px;
}
.nd__tools-label {
  margin-right: 4px;
  font-size: var(--fs-sm);
}

.nd__tools-running {
  margin-left: auto;
  font-size: var(--fs-xs);
  color: var(--brand);
}

.nd__panel {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.nd__panel-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  font-size: var(--fs-sm);
}

.nd__panel-title {
  font-weight: 600;
  font-size: var(--fs-base);
}

.nd__panel-note {
  font-size: var(--fs-sm);
  line-height: 1.7;
  color: var(--text3);
}

.nd__panel-ok {
  font-size: var(--fs-sm);
  color: var(--ok);
}

.nd__card-warn {
  margin: var(--sp-3) var(--sp-5) 0;
  padding: 8px 12px;
  border-radius: var(--r-btn);
  background: var(--warn-bg);
  color: var(--warn);
  font-size: var(--fs-xs);
}
.nd__panel-warn {
  padding: 10px 14px;
  background: var(--warn-bg);
  border: 1px solid var(--warn-border);
  border-radius: var(--r-group);
  font-size: var(--fs-sm);
  line-height: 1.7;
  color: var(--text);
}

.nd__pre {
  margin: 0;
  padding: 12px 14px;
  background: var(--surface2);
  border: 1px solid var(--sep2);
  border-radius: var(--r-input);
  font-size: var(--fs-xs);
  line-height: 1.7;
  color: var(--text2);
  white-space: pre-wrap;
  overflow-x: auto;
}

.nd__kv {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 14px 20px;
}

.nd__kv > div {
  display: flex;
  flex-direction: column;
  gap: 3px;
  min-width: 0;
}

.nd__kv-wide {
  grid-column: 1 / -1;
}
.nd__kv--4 {
  grid-template-columns: repeat(4, minmax(0, 1fr));
}
.nd__kv--4 .nd__kv-wide {
  grid-column: auto;
}

.nd__kv span {
  font-size: var(--fs-xs);
  color: var(--text3);
}

.nd__kv b {
  font-size: var(--fs-base);
  font-weight: 500;
  font-variant-numeric: tabular-nums;
  overflow-wrap: anywhere;
}

/* 「配置不落盘」开关行:卡片内的 --surface2 圆角 12 块。 */
.nd__ram {
  display: flex;
  flex-direction: row !important;
  align-items: center;
  gap: 12px !important;
  padding: 12px 14px;
  background: var(--surface2);
  border: 1px solid var(--sep2);
  border-radius: var(--r-group);
}
.nd__ram-text {
  flex: 1;
  min-width: 0;
  display: flex;
  flex-direction: column;
  gap: 1px;
}
.nd__ram-title {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  font-size: var(--fs-base) !important;
  font-weight: 500;
  color: var(--text) !important;
}
.nd__ram-state {
  font-size: var(--fs-xs) !important;
  color: var(--text3) !important;
}

.nd__diff-sum {
  font-size: var(--fs-sm);
  color: var(--text2);
}

.nd__diff {
  padding: 12px 14px;
  background: var(--surface2);
  border: 1px solid var(--sep2);
  border-radius: var(--r-group);
  font-family: var(--mono);
  font-size: var(--fs-xs);
  line-height: 1.9;
}

.nd__diff-add {
  color: var(--ok);
}

.nd__diff-del {
  color: var(--bad);
}

/* 概览固定两列:身份与地址 | 到期与续费,服务现状与云实例各占一整行。
   auto-fit 在 1150 宽里会排出三列,两张卡片右边空出一整列。 */
.nd__grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: var(--sp-4);
}

.nd__card--wide {
  margin-top: 16px;
}

.nd__card-head-side {
  display: inline-flex;
  align-items: center;
  gap: 12px;
  min-width: 0;
}

/* 入口子卡片:一个入口一块,--surface2 底、圆角 14,三块一行。
   块与块之间靠底色与间距分开 —— 原来几十行键值排成一列,
   第二个入口从哪里开始要靠数行。 */
.nd__ibs {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(320px, 1fr));
  gap: 12px;
}

.nd__ib {
  display: flex;
  flex-direction: column;
  gap: 12px;
  min-width: 0;
  padding: 12px 14px 14px;
  background: var(--surface2);
  border: 1px solid var(--sep2);
  border-radius: var(--r-group);
}

.nd__ib-head {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}

.nd__ib-name {
  font-size: var(--fs-base);
  font-weight: 600;
}

.nd__ib-tag {
  font-size: var(--fs-2xs);
  color: var(--text3);
}

/* 种类标记,中性色:它说的是"这是哪一类入口",不是状态。 */
.nd__ib-kind {
  padding: 0 6px;
  border-radius: var(--r-sm);
  background: var(--surface);
  box-shadow: inset 0 0 0 1px var(--sep);
  color: var(--text2);
  font-size: var(--fs-2xs);
  font-weight: 500;
  line-height: 18px;
}

.nd__ib-kv {
  gap: 10px 16px;
}

.nd__card {
  background: var(--surface);
  border: 1px solid var(--sep);
  border-radius: var(--r-card);
  box-shadow: var(--shadow);
  overflow: hidden;
  min-width: 0;
}

/* 卡头:标题 16/600 + 右侧链接或说明,下边一条细线把它与内容分开。 */
.nd__card-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
  min-height: 52px;
  padding: 10px var(--sp-5);
  border-bottom: 1px solid var(--sep2);
  font-size: var(--fs-lg);
  font-weight: 600;
}
.nd__card-head-title {
  display: inline-flex;
  align-items: center;
  gap: 4px;
}
.nd__card-link {
  font-size: var(--fs-sm);
  font-weight: 500;
  white-space: nowrap;
}

.nd__card-note {
  font-size: var(--fs-xs);
  font-weight: 400;
  color: var(--text3);
}

.nd__card-body {
  display: flex;
  flex-direction: column;
  gap: var(--sp-4);
  padding: var(--sp-4) var(--sp-5) var(--sp-5);
}

.nd__card-foot {
  padding: 12px var(--sp-5);
  border-top: 1px solid var(--sep2);
  background: var(--surface2);
  font-size: var(--fs-sm);
  line-height: 1.7;
  color: var(--text3);
}

.nd__usage {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.nd__usage-row {
  display: grid;
  grid-template-columns: 48px 1fr 52px;
  align-items: center;
  gap: 12px;
  font-size: var(--fs-sm);
}

.nd__usage-label {
  color: var(--text2);
  font-weight: 500;
}

.nd__usage-mid {
  min-width: 0;
}

.nd__usage-track {
  display: block;
  height: 6px;
  background: var(--track);
  border-radius: var(--r-pill);
  overflow: hidden;
}
.nd__usage-track--none {
  background: transparent;
  border-top: 1px dashed var(--sep);
  border-radius: 0;
  height: 0;
  margin: 3px 0;
}

.nd__usage-fill {
  display: block;
  height: 6px;
  border-radius: var(--r-pill);
  transform-origin: left;
  animation: lb-grow 0.8s var(--ease);
}

/* 「当前资源」四格:Beszel 式的小指标块,竖线分隔。 */
.nd__res {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  margin: calc(-1 * var(--sp-4)) calc(-1 * var(--sp-5)) calc(-1 * var(--sp-5));
}
.nd__res-cell {
  display: flex;
  flex-direction: column;
  gap: 8px;
  min-width: 0;
  padding: var(--sp-4) var(--sp-5) var(--sp-5);
}
.nd__res-cell + .nd__res-cell {
  border-left: 1px solid var(--sep2);
}
.nd__res-head {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: var(--fs-sm);
  font-weight: 500;
  color: var(--text3);
}
.nd__res-value {
  font-size: 22px;
  font-weight: 600;
  letter-spacing: -0.02em;
  line-height: 1.2;
  color: var(--text);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.nd__res-sub {
  font-size: var(--fs-xs);
  color: var(--text3);
  overflow-wrap: anywhere;
}

.nd__usage-pct {
  text-align: right;
  font-weight: 600;
}

.nd__usage-sub {
  display: block;
  margin-top: 4px;
  font-size: var(--fs-xs);
  color: var(--text3);
}

.nd__chart {
  margin-bottom: var(--sp-4);
  padding: var(--sp-4) var(--sp-5) var(--sp-5);
  background: var(--surface);
  border: 1px solid var(--sep);
  border-radius: var(--r-card);
  box-shadow: var(--shadow);
  min-width: 0;
}

.nd__chart-title {
  margin-bottom: 10px;
  font-size: var(--fs-lg);
  font-weight: 600;
}
.nd__chart-title .nd__card-note {
  font-weight: 400;
  margin-left: 6px;
}

.nd__range {
  display: flex;
  align-items: center;
  gap: 12px;
  flex-wrap: wrap;
  margin-bottom: 16px;
}
/* 实时曲线暂停时的占位。 */
.nd__live-paused {
  display: flex;
  align-items: center;
  gap: 12px;
  flex-wrap: wrap;
  padding: 16px;
  background: var(--surface2);
  border: 1px dashed var(--sep);
  border-radius: var(--r-group);
  color: var(--text2);
  font-size: var(--fs-sm);
}

.nd__deploying {
  display: flex;
  align-items: center;
  gap: 16px;
  padding: 8px 0 4px;
}

/* 34px 圆环 spinner:3px --fill2 底、--brand 顶。 */
.nd__spinner {
  flex: none;
  width: 34px;
  height: 34px;
  border-radius: 50%;
  border: 3px solid var(--fill2);
  border-top-color: var(--brand);
  animation: lb-spin 0.9s linear infinite;
}

.nd__deploying-title {
  font-size: var(--fs-md);
  font-weight: 600;
}

.nd__deploying-note {
  margin-top: 3px;
  font-size: var(--fs-sm);
  line-height: 1.55;
  color: var(--text2);
}

.nd__deploy-verdict {
  display: flex;
  align-items: center;
  gap: 14px;
  margin-bottom: 14px;
  padding: 14px 16px;
  border-radius: var(--r-group);
  font-size: var(--fs-base);
}

.nd__deploy-verdict--ok {
  background: var(--ok-bg);
  border: 1px solid var(--ok-border);
}

.nd__deploy-verdict--bad {
  background: var(--bad-bg);
  border: 1px solid var(--bad-border);
}

.nd__deploy-foot {
  display: flex;
  justify-content: flex-end;
  margin-top: 16px;
}

.nd__boot-note {
  margin: 0 0 14px;
  font-size: var(--fs-sm);
  line-height: 1.7;
  color: var(--text2);
}

.nd__boot-note code,
.nd__panel-title code,
.nd__panel-note code {
  padding: 1px 5px;
  background: var(--fill);
  border-radius: var(--r-sm);
  font-size: var(--fs-xs);
}

.nd__boot-help {
  margin-top: 4px;
  font-size: var(--fs-xs);
  color: var(--text3);
}

/* Mieru 差异那一段的两个小样式。 */
.nd__diff-mieru-head {
  margin-top: 12px;
}

.nd__diff-name {
  font-size: var(--fs-sm);
  font-weight: 600;
  color: var(--text2);
}

.nd__dim {
  font-weight: 400;
  color: var(--text3);
}

@media (max-width: 1100px) {
  .nd__res {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
  .nd__res-cell:nth-child(3) {
    border-left: none;
  }
  .nd__res-cell:nth-child(n + 3) {
    border-top: 1px solid var(--sep2);
  }
}

@media (max-width: 767px) {
  .nd__name {
    font-size: 20px;
  }
  .nd__res-cell {
    padding: var(--sp-3) var(--sp-4) var(--sp-4);
  }
  .nd__res {
    margin: -14px -16px -16px;
  }
  .nd__kv {
    grid-template-columns: 1fr;
  }
  .nd__kv--4 {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
  .nd__grid {
    grid-template-columns: 1fr;
  }
  .nd__charts-2 {
    grid-template-columns: 1fr;
  }
  .nd__card-head {
    padding: 10px 16px;
  }
  .nd__card-body {
    padding: 14px 16px 16px;
  }
  .nd__chart {
    padding: 14px 16px 16px;
  }
}
</style>
