<script setup lang="ts">
import SnellPSKFields from './SnellPSKFields.vue'
import type { SnellPSKOptions } from '../../api/client'
import TrafficRateInput from './TrafficRateInput.vue'
import { computed, ref, watch } from 'vue'
import { message } from 'ant-design-vue'
import {
  api,
  ApiError,
  FALLBACK_PROTOCOLS,
  SNELL_OBFS_LABEL,
  SNELL_V6_MODE_LABEL,
  SNELL_VERSION_LABEL,
  SS_METHOD_LABEL,
  isLegacySSMethod,
  type AccessTier,
  type DestCheckResult,
  type Node,
  type NodeInbound,
  type NodeProtocol,
  type NodeSSMethod,
  type SnellObfsMode,
  type SnellV6Mode,
  type NodeAddress,
  type InboundEndpointInput,
  type ChainApplyResult,
  type LinearChainPlan,
  usesRealityWith,
  TLS_MODE_LABEL,
  type TLSMode,
} from '@/api/client'
import EndpointsEditor from './EndpointsEditor.vue'
import InboundExitPanel from './InboundExitPanel.vue'
import { LbStatusTag, lbDangerConfirm } from '@/components/lb'

/**
 * 新增 / 编辑一个 sing-box 入口。
 *
 * 独立成组件是因为现在有两个地方要打开它:节点详情的「入口」Tab,
 * 以及跨节点的「入口管理」页。两处各写一份表单的话,加一个字段时
 * 漏掉一处的表现是「在这个页面填得进去、在那个页面填不进去」——
 * 而两处改的是同一行数据。
 *
 * 新增与编辑共用一个表单,与后端 InboundParams 的约定一致:
 * 两边各写一份校验,某天加了一项只改到一处,就会出现同样的怪事。
 *
 * 出口(单出口 / 多出口 / 多跳链式)是同一个弹窗的第二个 Tab(InboundExitPanel)。
 * 新增时出口跟入口在同一个请求里写进库(不先建成直连再改,CHAIN05);编辑时先存入口、再按出口模式各自的规矩保存
 * (单出口与多跳要按顺序下发,之前确认一次;多出口只写库)。没打开过「出口设置」就不碰出口。
 */
const props = defineProps<{
  open: boolean
  /** null 表示新增 */
  inbound: NodeInbound | null
  /** 入口所属的机器。新增时必填 —— 它决定往哪台机器上加。 */
  node: Node
  tiers: AccessTier[]
  /** 这台机器已有的入口数,新增时用来给排序一个不重复的默认值。 */
  existingCount: number
  /** 打开时落在哪个 Tab:行上的「出口」按钮直接打开出口设置 */
  initialTab?: 'entry' | 'exit'
}>()

const emit = defineEmits<{
  'update:open': [boolean]
  /** 保存成功。调用方据此重新拉数据 —— 组件自己不知道该刷新谁。 */
  saved: []
  /** 有请求在跑时抬起,容器据此屏蔽遮罩点击与 ESC。 */
  busy: [label: string]
  /** 出口改了并按顺序下发过(或下发失败):两台机器各自的结果,调用方据此显示停在哪一步 */
  chainApplied: [ChainApplyResult | null]
}>()

const running = ref('')

// ---------------------------------------------------------------- 两个 Tab
//
// 出口面板第一次切过去才挂上(之后切回入口设置也留着它的状态):没看过出口就保存时,一个出口相关的请求都不发,
// 也不为一次只改名字的编辑去读出口列表与候选。每次打开换一个 key,上一次没保存的出口选择不会带进来。
const tab = ref<'entry' | 'exit'>('entry')
const exitVisited = ref(false)
const panelKey = ref(0)
const exitPanel = ref<InstanceType<typeof InboundExitPanel> | null>(null)

watch(tab, (t) => {
  if (t === 'exit') exitVisited.value = true
})

// V16:订阅地址条目。addresses 是这台机器的地址池(host 之外),
// endpoints 是这个入口下发哪几条地址。
const addresses = ref<NodeAddress[]>([])
const endpoints = ref<InboundEndpointInput[]>([])

async function loadAddrsEndpoints() {
  try {
    addresses.value = (await api.nodeAddresses(props.node.id)).items
  } catch {
    addresses.value = []
  }
  if (props.inbound) {
    try {
      endpoints.value = (await api.inboundEndpoints('SINGBOX', props.inbound.id)).items.map((e) => ({
        // 带上稳定 id(v23.3):链路按 id 选目的地址,不带的话保存会把被选中的条目当成新的。
        id: e.id,
        address_id: e.address_id,
        public_port: e.public_port,
        public_port_end: e.public_port_end,
        display_name: e.display_name,
      }))
    } catch {
      endpoints.value = []
    }
  } else {
    endpoints.value = []
  }
}

const form = ref({
  display_name: '',
  protocol: 'VLESS_REALITY' as NodeProtocol,
  ss_method: '' as NodeSSMethod | '',
  // Snell 四项。version 留 0 会被后端当成"保持原值",所以表单一律填实值。
  snell_version: 6,
  snell_obfs_mode: 'none' as SnellObfsMode,
  snell_obfs_host: '',
  snell_v6_mode: 'default' as SnellV6Mode,
  snell_shared_psk: false,
  listen_port: 0,
  public_port: 0,
  ipv6_public_port: 0,
  ipv6_enabled: true,
  ipv6_display_name: '',
  tcp_fast_open: false,
  unmetered: false,
  traffic_rate_pct: 100,
  // 只在新增时随表单一起提交。**编辑已有入口时它是只读的** ——
  // 写入必须经 ApplyHandshakeDest 实测通过,而那是一个独立的动作。
  reality_dest: '',
  // AnyTLS 的 TLS(v24)。证书与私钥**留空表示保持原来的那一张**(私钥从不回显),所以编辑时这两栏永远是空的。
  tls_mode: 'REALITY' as TLSMode,
  tls_server_name: '',
  tls_cert_pem: '',
  tls_key_pem: '',
  tls_regenerate: false,
  // WireGuard 四项(v25)。服务端密钥对由面板生成;wg_mtu 为 0 = 自动。
  wg_psk: true,
  wg_mtu: 0,
  wg_dns: '',
  wg_ipv6: false,
  access_tier_id: 0,
  sort_order: 0,
  subscription_enabled: true,
  enabled: true,
  public_remark: '',
})

/** 倍率不适用的原因;空串表示适用。 */
const rateNotApplicable = computed(() => {
  if (form.value.unmetered) return '不计流量的入口没有计数器,倍率不起作用。'
  if (form.value.protocol === 'SNELL' && form.value.snell_shared_psk) {
    return '共享凭据的 Snell 入口没有逐用户计数器,用户额度对它不生效,倍率也不起作用。'
  }
  return ''
})

// 握手目标的扫描结果(用法见下面「握手目标」那一段)。**必须声明在下面那个 immediate 的 watch 之前**:
// 入口管理页是在打开的同一刻才挂上这个弹窗的,immediate 回调在 setup 里当场执行,
// 那时还没声明的 const 会抛 TDZ 错误(Vue 只记一行日志),表单就停在空白 —— 端口 0、名字为空。
const dests = ref<DestCheckResult[]>([])
const destError = ref('')
const psk = ref<SnellPSKOptions>({ snell_psk_profile: 'ascii' })
const choosePSK = computed(() => props.open && !props.inbound && form.value.protocol === 'SNELL'
  && form.value.snell_version === 6 && form.value.snell_v6_mode === 'default')
watch(choosePSK, () => { psk.value = { snell_psk_profile: 'ascii' } })

// 每次打开都按当前 inbound 重置。留着上一次的值会让"新增"带上刚编辑过的
// 那个入口的端口,而端口冲突是保存时才报的 —— 管理员会以为是自己填错了。
watch(
  () => props.open,
  (open) => {
    if (!open) return
    tab.value = props.initialTab ?? 'entry'
    exitVisited.value = tab.value === 'exit'
    panelKey.value++
    dests.value = []
    destError.value = ''
    void loadAddrsEndpoints()
    const i = props.inbound
    form.value = i
      ? {
          display_name: i.display_name,
          protocol: i.protocol,
          ss_method: i.ss_method,
          // **必须回填,而且 0 要换成默认值** —— 一个 VLESS 入口上
          // snell_version 是 0,直接填回表单会让下拉框空着,
          // 而管理员一旦把协议切成 Snell 就会提交一个 0 上去。
          snell_version: i.snell_version || 6,
          snell_obfs_mode: i.snell_obfs_mode || 'none',
          snell_obfs_host: i.snell_obfs_host,
          snell_v6_mode: i.snell_v6_mode || 'default',
          snell_shared_psk: i.snell_shared_psk,
          listen_port: i.listen_port,
          public_port: i.public_port,
          ipv6_public_port: i.ipv6_public_port,
          ipv6_enabled: i.ipv6_enabled,
          // 回填【原始值】而不是 ipv6_entry_name:后者是回落之后的结果,
          // 把它填回输入框等于把「跟随」固化成一个具体名字,而管理员
          // 只是打开看了一眼、连改都没改。
          ipv6_display_name: i.ipv6_display_name,
          tcp_fast_open: i.tcp_fast_open,
          unmetered: i.unmetered,
          traffic_rate_pct: i.traffic_rate_pct ?? 100,
          reality_dest: i.reality_dest,
          // tls_mode 必须回填:留空时后端保持原值,但表单上显示的与提交的就对不上了。
          tls_mode: (i.tls_mode || 'REALITY') as TLSMode,
          tls_server_name: i.tls_server_name ?? '',
          tls_cert_pem: '',
          tls_key_pem: '',
          tls_regenerate: false,
          wg_psk: i.wg_psk ?? true,
          wg_mtu: i.wg_mtu ?? 0,
          wg_dns: i.wg_dns ?? '',
          wg_ipv6: i.wg_ipv6 ?? false,
          access_tier_id: i.access_tier_id,
          sort_order: i.sort_order,
          subscription_enabled: i.subscription_enabled,
          enabled: i.enabled,
          public_remark: i.public_remark,
        }
      : {
          display_name: '',
          protocol: 'VLESS_REALITY',
          ss_method: '',
          snell_version: 6,
          snell_obfs_mode: 'none',
          snell_obfs_host: '',
          snell_v6_mode: 'default',
          snell_shared_psk: false,
          reality_dest: '',
          // 新建 AnyTLS 默认自签证书:不需要握手目标实测,也不需要域名,面板生成证书、客户端固定指纹。
          tls_mode: 'SELF_SIGNED',
          tls_server_name: '',
          tls_cert_pem: '',
          tls_key_pem: '',
          tls_regenerate: false,
          wg_psk: true,
          wg_mtu: 0,
          wg_dns: '',
          wg_ipv6: false,
          listen_port: 0,
          public_port: 0,
          ipv6_public_port: 0,
          // 机器有 IPv6 就默认给它一条 —— 与后端默认一致(迁移 0022)。
          ipv6_enabled: true,
          ipv6_display_name: '',
          tcp_fast_open: false,
          unmetered: false,
          traffic_rate_pct: 100,
          // 默认普通组。不从别处继承 —— 机器已经没有等级了(迁移 0020),
          // 而"跟着上一个入口走"会让新入口悄悄带上一个限制。
          access_tier_id: props.tiers[0]?.id ?? 1,
          sort_order: props.existingCount,
          subscription_enabled: true,
          enabled: true,
          public_remark: '',
        }
  },
  { immediate: true },
)

// ---------------------------------------------------------------- 握手目标
//
// **它放在这里而不是节点的只读检查里。** 握手目标是**入口级**的:同机两个
// REALITY 入站完全可以指向不同的目标,而 8192 字节的记录上限是那个域名的
// 属性、不是这台机器的属性。放在节点那一层的话,扫完之后还要再挑一次
// "写到哪个入口上" —— 而那一步正是这类操作最容易出错的地方
// (悄悄挑一个写进去)。放进入口表单之后,"给谁用"从一开始就是确定的。
//
// 两条路差别很大,界面上必须说清楚:
//
//	新增   选中的域名只是填进表单,跟着「新增」一起提交,没有实测;
//	编辑   写入必须经 ApplyHandshakeDest **实测通过**才算数,
//	       所以点一下就立刻写库了 —— 与这个表单的保存按钮无关。
//
// 后者是硬约束:切协议要求 handshake_checked_at 不为 NULL,
// 而那一列只有 ApplyHandshakeDest 会写。

/** 扫描是只读的:它只是从节点出口去看那几个域名长什么样。 */
async function scanDests() {
  running.value = '正在从节点出口实测候选域名'
  emit('busy', running.value)
  destError.value = ''
  try {
    dests.value = (await api.scanNodeDests(props.node.id)).items
    if (!dests.value.length) {
      destError.value = '一个候选都没测出来 —— 这台机器的出口可能连不上外网'
    }
  } catch (e) {
    destError.value = e instanceof ApiError ? e.message : '实测失败'
  } finally {
    running.value = ''
    emit('busy', '')
  }
}

/**
 * 这个候选为什么不能选。返回空串表示可以。
 *
 * 判据与后端一致:TLS 1.3 + X25519 + 每个记录 <= 8192 字节。
 * 超限时握手会**静默**失败 —— 客户端连不上,而节点上一切正常,
 * 所以这里宁可拦住也不能让它被选中。
 */
function destBlocked(d: DestCheckResult): string {
  if (!d.usable) return '这个目标不满足 REALITY 的要求,选了会让客户端连不上'
  return ''
}

async function pickDest(server: string) {
  if (!props.inbound) {
    // 新增:只是填进表单。没有 id,也就没有可以写入的对象。
    form.value.reality_dest = server
    return
  }
  running.value = '正在写入握手目标'
  emit('busy', running.value)
  try {
    const r = await api.applyInboundDest(props.inbound.id, server)
    if (r.error) {
      destError.value = r.error
      return
    }
    form.value.reality_dest = server
    destError.value = ''
    message.success('已实测通过并写入这个入口。要部署之后才在节点上生效')
    // **立刻通知外面重新拉数据。** handshake_checked_at 变了,
    // 而"能不能切到 VLESS"正是按它判的 —— 不刷新的话,管理员刚测完
    // 就点保存,还会看到那句"还没实测过握手目标"。
    emit('saved')
  } catch (e) {
    destError.value = e instanceof ApiError ? e.message : '写入失败'
  } finally {
    running.value = ''
    emit('busy', '')
  }
}

/**
 * 这台机器上能选哪几种协议。
 *
 * **渲染后端给的列表,不自己拿 singbox_version 比。** 判据只能有一处实现,
 * 各写一遍的话,某天多一种要求更新版本的协议,这个下拉框会漏掉它,
 * 而后端明明支持 —— 与「周期重置日只渲染后端给的 next_reset_at」同一条规矩。
 *
 * 后端没带这个字段时(比如从别的接口拿到的 Node)回落到两种通用协议:
 * 少一个选项是能被发现的,多一个不能选的选项会让人白填一遍表单。
 */
const protocolChoices = computed(
  () =>
    props.node.available_protocols ?? FALLBACK_PROTOCOLS,
)

/**
 * 打开共享凭据时把版本按到 5。
 *
 * 后端是**拒绝**而不是悄悄改(悄悄改的话管理员选了 v6、保存成功、
 * 详情里显示 v5,他会以为面板坏了)。表单这一侧则在他按下开关的那一刻
 * 就把版本改过去并说明原因 —— 让他在**保存之前**看到这件事,
 * 而不是保存时收到一句红字。
 */
watch(
  () => form.value.snell_shared_psk,
  (shared) => {
    if (shared) form.value.snell_version = 5
  },
)

/**
 * 这台机器上的 sing-box 还是 1.14 之前的版本(面板升级后还没重新安装),
 * 所以 Snell 选不了。
 *
 * **不把 Snell 摆出来再置灰** —— 置灰的选项要配一句解释,而那句解释在
 * 单选按钮里没有地方放;管理员看到一个灰的 Snell,只会去猜是不是自己
 * 权限不够。真正需要说的是"怎么才能用上它",那句话放在这里。
 */
const snellUnavailable = computed(
  () => !protocolChoices.value.some((p) => p.value === 'SNELL'),
)

/**
 * 这台机器现在建不了的协议与原因(后端给,目前只有 WireGuard)。置灰的选项配着这一行原因一起出现:
 * 内存低于门槛是这台机器永远做不到的事,不写出来管理员会以为面板没有这个功能。
 * 已经是这种协议的入口照样能打开、能停用、能改名 —— 置灰只拦「换成它」。
 */
const blockedChoices = computed(() => protocolChoices.value.filter((p) => p.blocked && p.value !== props.inbound?.protocol))
const isWG = computed(() => form.value.protocol === 'WIREGUARD')
/**
 * 刚过门槛的小内存机器:能开,但容量有限。数字来自压测(1 核、128 MiB,下行约 110 Mbps;同时跑满 100 条连接时内存用尽)。
 * 限制的是「同时跑满的连接数」而不是用户数,所以面板不限 peer 个数,只在这里说清楚。
 */
const wgTightMemory = computed(() => isWG.value && !!props.node.mem_limit_mb && props.node.mem_limit_mb < 256)

/** 换服务端密钥:收回凭据的动作,立刻排队下发,不等保存。 */
function rotateWGKey() {
  const cur = props.inbound
  if (!cur) return
  lbDangerConfirm({
    title: `更换「${cur.display_name}」的服务端密钥?`,
    okText: '更换并下发',
    impacts: [
      '这台机器会立刻排队下发一次,重启 sing-box,断开它上面【全部入口】的在线连接',
      '下发之后所有人手上的旧配置全部作废:要重新拉一次订阅,用 .conf 的要重新下载导入',
      '用户各自的密钥不变;只想收回某一个人,用「停用用户」或「重置 UUID」,不用换这把',
    ],
    onOk: () => {
      void doRotateWGKey(cur.id)
    },
  })
}

async function doRotateWGKey(id: number) {
  setBusy('正在更换服务端密钥')
  try {
    await api.rotateInboundWGKey(id)
    emit('saved')
    emit('update:open', false)
    message.success('已更换,正在排队下发。下发完成后通知用户重新拉一次配置')
  } catch (e) {
    message.error(e instanceof ApiError ? e.message : '更换失败')
  } finally {
    setBusy('')
  }
}

/**
 * 切到 VLESS 之前必须先实测过握手目标。
 *
 * 在这里就说出来,而不是等后端拒绝 —— 后端那句话出现在保存失败的红字里,
 * 而管理员此刻正盯着的是协议那个下拉框。
 */
const protocolSwitchBlocked = computed(() => {
  const cur = props.inbound
  if (!cur || !usesRealityWith(form.value.protocol, form.value.tls_mode)) return ''
  if (usesRealityWith(cur.protocol, cur.tls_mode)) return ''
  if (!cur.handshake_checked_at) {
    return '这个入口还没有实测过握手目标。REALITY 要求目标返回的每个 TLS 记录不超过 8192 字节,超限时握手会静默失败:客户端连不上,而节点上一切正常。请先跑一次「实测握手目标」。'
  }
  return ''
})

/**
 * 这次保存会不会改掉 IPv6 条目在用户客户端里的名字。
 *
 * 两种情况都算:直接改了那一栏,或者那一栏留着空(跟随)而 IPv4 名字变了。
 * 判断只比较原始值,**不在这里拼一次 -IPV6 后缀** —— 回落规则只有
 * subscription.IPv6EntryName 一处实现,前端拼一遍就是第二处。
 */
const ipv6NameWillChange = computed(() => {
  const cur = props.inbound
  if (!cur || !props.node.ipv6_address) return false
  // 本来就没在下发、或者这次要关掉的,谈不上改名。
  if (!cur.ipv6_enabled || !form.value.ipv6_enabled) return false
  const before = cur.ipv6_display_name.trim()
  const after = form.value.ipv6_display_name.trim()
  if (before !== after) return true
  return after === '' && form.value.display_name.trim() !== cur.display_name
})

function entryProblem(): string {
  if (!form.value.display_name.trim()) return '请填写入口名称'
  if (!form.value.listen_port) return '请填写主机监听端口'
  if (form.value.protocol === 'ANYTLS' && form.value.tls_mode === 'CERT') {
    if (!form.value.tls_server_name.trim()) return '正式证书要填 SNI 域名(证书上的那个域名)'
    const hasCert = !!props.inbound?.tls_cert_fingerprint && props.inbound?.tls_mode === 'CERT'
    if (!hasCert && (!form.value.tls_cert_pem.trim() || !form.value.tls_key_pem.trim())) {
      return '正式证书要上传证书链与私钥'
    }
  }
  if (isWG.value && form.value.wg_mtu && (form.value.wg_mtu < 1280 || form.value.wg_mtu > 1440)) {
    return 'MTU 填 0(自动)或 1280~1440'
  }
  return ''
}

/** 当前这个 AnyTLS 入口已有的证书(模式没变时才算数 —— 换了模式,原来那张证书不再适用)。 */
const currentCert = computed(() => {
  const cur = props.inbound
  if (!cur || cur.protocol !== 'ANYTLS' || cur.tls_mode !== form.value.tls_mode || !cur.tls_cert_fingerprint) return null
  return { fingerprint: cur.tls_cert_fingerprint, notAfter: cur.tls_cert_not_after ?? '' }
})

function setBusy(label: string) {
  running.value = label
  emit('busy', label)
}

async function submit() {
  const bad = entryProblem()
  if (bad) {
    tab.value = 'entry'
    message.warning(bad)
    return
  }
  const plan = exitPanel.value?.plan()
  if (plan?.changed && plan.blocked) {
    tab.value = 'exit'
    message.warning(`出口设置还不能保存:${plan.blocked}`)
    return
  }
  // 两种后果合在一个确认框里说:改 IPv6 条目名是【改不回来】的那一类(把名字改回去也删不掉用户客户端里那份旧节点),
  // 改出口去向会按顺序下发、重启 sing-box。各弹一次的话,第二个框出现时第一件事已经做完了。
  const impacts: string[] = []
  if (ipv6NameWillChange.value) {
    impacts.push(
      'IPv6 条目改名:已经导入过订阅的用户,客户端里会多出一份新的 IPv6 节点;旧的那一份不会自己消失,要用户手工删掉 —— 把名字改回去也删不掉它。两份都连得上同一台机器,不会有人因此断线。',
    )
  }
  const deploys = plan?.changed && !plan.blocked ? plan.deployImpacts : []
  impacts.push(...deploys)
  if (!impacts.length) {
    await doSave()
    return
  }
  lbDangerConfirm({
    title: deploys.length ? `保存入口,并${plan?.summary ?? '改出口'}?` : '确认修改 IPv6 条目的名称?',
    okType: deploys.length ? 'danger' : 'primary',
    okText: deploys.length ? '保存并下发' : '确认保存',
    impacts,
    footer: deploys.length
      ? '先保存入口,再写入出口并按顺序下发。多台机器分阶段下发,不是一个能原子回滚的事务:失败时已下发的那台保持新配置,这台机器自动回滚。'
      : '还没导入订阅、或者之后会重新拉一次订阅的人不受影响。',
    onOk: () => {
      void doSave()
    },
  })
}

async function doSave() {
  if (props.inbound) await saveExisting(props.inbound.id)
  else await saveNew()
}

/** 新增:入口与出口一个请求写进库;出口要按顺序下发的,建好之后再问一次。 */
async function saveNew() {
  setBusy('正在新增入口')
  const panel = exitPanel.value
  let entryID = 0
  try {
    const exit = panel?.createExit()
    const res = await api.createInbound(props.node.id, { ...form.value, ...(choosePSK.value ? psk.value : {}), ...(exit ? { exit } : {}) })
    entryID = res.inbound.id
    // 订阅地址条目单独保存(V16)。空列表表示按「管理 IP + 跟随」下发一条。
    await api.saveInboundEndpoints('SINGBOX', entryID, endpoints.value)
  } catch (e) {
    setBusy('')
    if (e instanceof ApiError && e.status === 409 && e.payload && typeof e.payload === 'object' && 'plan' in e.payload) {
      panel?.showLinearPlan((e.payload as { plan: LinearChainPlan }).plan)
      tab.value = 'exit'
      message.warning('多跳路径通不过,入口没有建。逐段原因见「出口设置」')
      return
    }
    if (entryID) {
      // 入口与出口已经建好,只是地址条目没存进去:关掉弹窗让列表刷新,再说清楚哪一步没做成。
      emit('update:open', false)
      emit('saved')
      message.error(`入口已建好,但订阅地址没存进去:${e instanceof ApiError ? e.message : '保存失败'}`)
      return
    }
    message.error(e instanceof ApiError ? e.message : '保存失败')
    return
  }
  setBusy('')
  emit('update:open', false)
  emit('saved')
  if (!panel?.createdNeedsOrderedDeploy()) {
    // 说「下次部署后生效」而不是「已保存」:自动部署会重启 sing-box,
    // 把这台机器上全部入口的在线连接一起踢掉,而他动的只是其中一个。
    message.success('已保存。入口的变更要重新部署这台机器才会生效')
    return
  }
  lbDangerConfirm({
    title: '入口与出口已保存,现在按顺序下发?',
    okText: '现在下发',
    cancelText: '稍后再下发',
    impacts: [
      '先下发出口那一头(写入这条链路的凭据),再下发这台机器;多跳时从落地往入口逐台下发',
      `每台都会重启 sing-box,断开它上面【全部入口】的在线连接 —— 包括 ${props.node.display_name || props.node.name}`,
      '分阶段下发,不是一个能原子回滚的事务:失败时已下发的那台保持新配置,这台机器自动回滚',
    ],
    footer: '选「稍后再下发」的话,入口与出口都已经写进库,之后在入口列表里点「下发」。这台机器的下发会先检查出口那一头有没有同步。',
    onOk: () => {
      void deployNew(entryID)
    },
  })
}

async function deployNew(entryID: number) {
  const panel = exitPanel.value
  if (!panel) return
  emit('busy', '正在按顺序下发')
  try {
    const r = await panel.deployCreated(entryID)
    if (r.error) message.error(`入口已保存,但下发没完成:${r.error}`)
    else message.success(r.message || '链路已生效')
    emit('chainApplied', r.chain ?? null)
  } catch (e) {
    message.error(`入口已保存,但下发没完成:${e instanceof ApiError ? e.message : '下发失败'}`)
    emit('chainApplied', null)
  } finally {
    emit('busy', '')
  }
}

/** 编辑:先存入口,再存出口(改了才存)。出口那一步失败时入口已经存了,弹窗留在出口设置上说清楚。 */
async function saveExisting(entryID: number) {
  const panel = exitPanel.value
  const plan = panel?.plan()
  setBusy('正在保存入口')
  try {
    // 勾了「重新生成」时证书那两栏是藏起来的:之前填过的内容不能跟着发出去,否则后端用它、不重新生成。
    const body = form.value.tls_regenerate ? { ...form.value, tls_cert_pem: '', tls_key_pem: '' } : { ...form.value }
    await api.updateInbound(entryID, body)
    await api.saveInboundEndpoints('SINGBOX', entryID, endpoints.value)
  } catch (e) {
    setBusy('')
    message.error(e instanceof ApiError ? e.message : '保存失败')
    return
  }
  if (!panel || !plan?.changed) {
    setBusy('')
    emit('update:open', false)
    emit('saved')
    message.success('已保存。入口的变更要重新部署这台机器才会生效')
    return
  }
  setBusy(plan.deployImpacts.length ? '正在写入出口并按顺序下发' : '正在保存出口')
  try {
    const r = await panel.commitEdit()
    emit('saved')
    if (r.error) {
      if (r.chain !== undefined) {
        // 出口已写进库,只是下发没走完:与原来的出口弹窗一样关掉,把两台机器各自的结果交给调用方。
        emit('update:open', false)
        emit('chainApplied', r.chain ?? null)
        message.error(`入口已保存,出口已写入,但下发没完成:${r.error}`)
        return
      }
      tab.value = 'exit'
      message.warning(`入口已保存;出口:${r.error}`)
      return
    }
    emit('update:open', false)
    if (r.chain !== undefined) emit('chainApplied', r.chain ?? null)
    message.success(r.message ? `入口已保存。${r.message}` : '已保存。入口的变更要重新部署这台机器才会生效')
  } catch (e) {
    emit('saved')
    tab.value = 'exit'
    message.error(`入口已保存,但出口没保存成:${e instanceof ApiError ? e.message : '保存失败'}`)
  } finally {
    setBusy('')
  }
}
</script>

<template>
  <a-modal
    :open="open"
    :title="inbound ? `编辑入口「${inbound.display_name}」` : '新增 sing-box 入口'"
    width="880px"
    :mask-closable="!running"
    :closable="!running"
    :keyboard="!running"
    @update:open="(v: boolean) => emit('update:open', v)"
  >
    <!-- 跨节点的入口管理页里,同名入口可以有好几个 —— 不写清楚是哪台机器,
         管理员会改到另一台上去,而那一下要重启的是别人的连接。 -->
    <p class="ifm__where">
      所属机器 <b>{{ node.display_name || node.name }}</b>
      <span class="ifm__dim"> · {{ node.host }}</span>
    </p>
    <a-tabs v-model:active-key="tab" size="small" class="ifm__tabs">
      <a-tab-pane key="entry" tab="入口设置" />
      <a-tab-pane key="exit" tab="出口设置" />
    </a-tabs>
    <div v-if="exitVisited" v-show="tab === 'exit'" class="ifm__exit">
      <InboundExitPanel
        :key="panelKey"
        ref="exitPanel"
        :inbound="inbound"
        :node="node"
        :protocol="form.protocol"
        :snell-shared="form.protocol === 'SNELL' && form.snell_shared_psk"
        @imported="emit('saved')"
      />
    </div>
    <a-form v-show="tab === 'entry'" layout="vertical" size="small" class="ifm__form">
      <a-form-item label="入口名称(会发给用户)">
        <a-input v-model:value="form.display_name" placeholder="例如:洛杉矶 01-SS" />
      </a-form-item>
      <a-form-item label="落地协议">
        <a-radio-group v-model:value="form.protocol" size="small" button-style="solid">
          <a-radio-button
            v-for="p in protocolChoices"
            :key="p.value"
            :value="p.value"
            :disabled="!!p.blocked && p.value !== inbound?.protocol"
            :title="p.blocked || undefined"
          >
            {{ p.label }}
          </a-radio-button>
        </a-radio-group>
        <div v-for="p in blockedChoices" :key="p.value" class="ifm__hint" :data-testid="`protocol-blocked-${p.value}`">
          <b>{{ p.label }} 在这台机器上选不了:</b>{{ p.blocked }}
        </div>
        <div v-if="inbound?.blocked_reason" class="ifm__warn" data-testid="inbound-blocked">
          这个入口现在不会下发到节点上:{{ inbound.blocked_reason }}
        </div>
        <div v-if="snellUnavailable" class="ifm__hint">
          这台机器上的 sing-box 是 <b class="lb-mono">{{ node.singbox_version }}</b>,没有 Snell ——
          那个入站要 sing-box 1.14 及以上。要用它:在「入口」Tab 的 sing-box 卡片上
          重新安装(在「重启」或「启动」旁的下拉里),然后下发一次配置(会重启 sing-box,
          这台机器上<b>全部入口</b>的在线连接都会断开一次)。
        </div>
        <div v-if="protocolSwitchBlocked" class="ifm__warn">{{ protocolSwitchBlocked }}</div>
      </a-form-item>
      <!-- 握手目标只在 VLESS 下出现:Shadowsocks 根本不用 REALITY,
           摆一个用不上的输入框会让人以为它有意义。 -->
      <!-- AnyTLS 的 TLS 层有三种模式,REALITY 只是其中一种。 -->
      <template v-if="form.protocol === 'ANYTLS'">
        <a-form-item label="TLS 模式">
          <a-radio-group v-model:value="form.tls_mode" size="small" button-style="solid">
            <a-radio-button v-for="(label, m) in TLS_MODE_LABEL" :key="m" :value="m">{{ label.split(' —— ')[0] }}</a-radio-button>
          </a-radio-group>
          <div class="ifm__hint">{{ TLS_MODE_LABEL[form.tls_mode] }}。</div>
          <div class="ifm__hint">
            <template v-if="form.tls_mode === 'REALITY'">
              <b>Clash / mihomo 用不了</b>:mihomo 的 anytls 没有 REALITY 选项,这一条不进 Clash 订阅;也没有通用的分享链接。
              sing-box 客户端可用。
            </template>
            <template v-else-if="form.tls_mode === 'SELF_SIGNED'">
              不跳过证书校验:sing-box 订阅里固定证书公钥(<b>要求客户端 sing-box ≥ 1.13</b>,旧版遇到这个字段整份配置解析失败),
              Clash / mihomo 订阅里固定整张证书的指纹。没有通用的分享链接写法。换证书之后所有人要重新拉一次订阅。
            </template>
            <template v-else>
              客户端按系统根证书校验、SNI 是下面填的域名;sing-box、Clash / mihomo 与 anytls:// 分享链接都可用。
              保存时会校验证书链、域名与有效期,自签证书请选「自签证书」。证书到期前要回来换一张。
            </template>
            Surge / Loon / Quantumult X / Stash 这一版都没有 AnyTLS 的写法。
          </div>
        </a-form-item>
        <template v-if="form.tls_mode !== 'REALITY'">
          <a-form-item :label="form.tls_mode === 'CERT' ? 'SNI 域名(证书上的域名)' : 'SNI(可留空)'">
            <a-input v-model:value="form.tls_server_name" placeholder="例如:cdn.example.com" />
          </a-form-item>
          <a-form-item label="证书">
            <div v-if="currentCert" class="ifm__hint">
              当前证书指纹 <span class="lb-mono">{{ currentCert.fingerprint.slice(0, 16) }}…</span>
              <template v-if="currentCert.notAfter">,到期 {{ currentCert.notAfter.slice(0, 10) }}</template>。
              下面两栏留空表示保持这一张。
            </div>
            <a-checkbox v-if="form.tls_mode === 'SELF_SIGNED' && currentCert" v-model:checked="form.tls_regenerate">
              重新生成自签证书(所有人要重新拉一次订阅,旧订阅里固定的指纹会对不上)
            </a-checkbox>
            <template v-if="!form.tls_regenerate">
              <a-textarea
                v-model:value="form.tls_cert_pem"
                :auto-size="{ minRows: 2, maxRows: 6 }"
                class="lb-mono"
                :placeholder="form.tls_mode === 'SELF_SIGNED' ? '留空由面板生成一张自签证书;也可以贴自己的证书(PEM)' : '证书链(PEM):叶子证书在前,中间证书在后'"
              />
              <a-textarea
                v-model:value="form.tls_key_pem"
                :auto-size="{ minRows: 2, maxRows: 6 }"
                class="lb-mono"
                style="margin-top: var(--sp-2)"
                placeholder="私钥(PEM)。只存主密钥加密后的密文,从不回显"
              />
            </template>
          </a-form-item>
        </template>
      </template>
      <!-- WireGuard(v25)。只摆真正起作用的几项:服务端密钥与隧道地址由面板算,用户各自的密钥由他的凭据派生。 -->
      <template v-if="isWG">
        <a-form-item label="哪些客户端用得上">
          <div class="ifm__hint">
            <b>官方 WireGuard 客户端(标准 .conf)、sing-box 1.11+ 与 Clash / mihomo。</b>
            .conf 在门户「我的订阅」里一条线路一份;base64 / URI 那两种订阅里没有它。<br />
            <span class="ifm__warn-text">
              一条线路同一时间<b>只能在一台设备上用</b>:WireGuard 按密钥认设备,两台设备用同一份配置会互相顶掉。
              内置的 sing-box / Clash 配置因此只把它放进手动选择,不进自动测速。
            </span>
            <br />
            它走 <b>UDP</b>:防火墙与 NAT 映射要放行的是 UDP 端口;能被 realm 转发,不能经 nginx。
            流量特征明显、没有伪装,跨境线路上容易被识别或限速。
          </div>
          <div v-if="wgTightMemory" class="ifm__hint ifm__warn-text" data-testid="wg-tight-memory">
            这台机器有效内存 {{ node.mem_limit_mb }} MiB,适合少数几个人日常用:加解密都在 CPU 上做,单核下行合计约 100 Mbps;
            同时跑满的连接接近 100 条时内存会用尽,sing-box 可能重启,同机别的入口会跟着断一下。
            人多、常有多线程下载的,放到 256 MiB 以上的机器上。
          </div>
        </a-form-item>
        <a-form-item label="预共享密钥">
          <a-checkbox v-model:checked="form.wg_psk">每个用户另加一把预共享密钥</a-checkbox>
          <div class="ifm__hint">默认开。多一层对称密钥,客户端配置里自动带上,用户不用做任何事。改这一项要重新部署,所有人要重新拉一次配置。</div>
        </a-form-item>
        <a-form-item label="MTU(0 = 自动,1408)">
          <a-input-number v-model:value="form.wg_mtu" :min="0" :max="1440" style="width: 140px" />
          <div class="ifm__hint">一般不用动。能连上但大网页打不开、下载卡住时,改成 1380 或 1280 试试。填 0 或 1280~1440。</div>
        </a-form-item>
        <a-form-item label="客户端 DNS">
          <a-input v-model:value="form.wg_dns" placeholder="留空用 1.1.1.1, 8.8.8.8" />
          <div class="ifm__hint">
            写进用户的 .conf 与 Clash 配置,<b>查询走隧道</b>、从这个入口的出口出去。出口不转发 UDP 的话
            (不少 SOCKS5 出口就是)域名解析不了 —— 表现是连上了但什么网页都打不开。
          </div>
        </a-form-item>
        <a-form-item label="隧道内的 IPv6">
          <a-checkbox v-model:checked="form.wg_ipv6">给客户端分配 IPv6 隧道地址,并接管它的 IPv6 流量</a-checkbox>
          <div class="ifm__hint">
            关着时客户端配置只接管 IPv4:<b>用户自己网络的 IPv6 流量不经过隧道</b>,直接从本地出去。
            打开之前确认这个入口的出口有 IPv6,否则那部分流量会连不通。这一项只影响客户端配置,不用部署。
          </div>
        </a-form-item>
        <a-form-item v-if="inbound?.wg_public_key" label="服务端公钥">
          <div class="ifm__dest-cur">
            <span class="lb-mono ifm__key">{{ inbound.wg_public_key }}</span>
            <a-button size="small" danger :disabled="!!running" @click="rotateWGKey">更换密钥</a-button>
          </div>
        </a-form-item>
      </template>
      <a-form-item v-if="usesRealityWith(form.protocol, form.tls_mode)" label="REALITY 握手目标">
        <div class="ifm__dest-cur">
          <span v-if="form.reality_dest" class="lb-mono">{{ form.reality_dest }}</span>
          <span v-else class="ifm__dim">尚未选择</span>
          <LbStatusTag
            v-if="inbound?.handshake_checked_at && form.reality_dest === inbound.reality_dest"
            :meta="{ text: '已实测', shape: 'check', fg: 'var(--ok)', bg: 'var(--ok-bg)' }"
          />
          <a-button size="small" :loading="!!running" @click="scanDests">扫描握手目标</a-button>
        </div>
        <div class="ifm__hint">
          从<b>这台机器的出口</b>实测 —— CDN 按地域下发不同证书链,在别处测出来的
          结果对这台机器不成立。
          <template v-if="inbound">
            <br />
            <b>这一栏点一下就立刻写库</b>,与下面的「保存」无关:写入必须先实测通过,
            那是一个独立的动作。写完仍然要部署这台机器才在节点上生效。
          </template>
          <template v-else>
            <br />
            新增时选中的域名只是填进表单、跟着「新增」一起提交,<b>没有实测</b>。
            要切协议或想确认它合格,建好之后再回到这里扫一次。
          </template>
        </div>
        <div v-if="destError" class="ifm__warn">{{ destError }}</div>
        <div v-if="dests.length" class="ifm__dests">
          <div class="ifm__dest ifm__dest--head">
            <span>目标</span><span>握手</span><span>TLS 记录</span><span />
          </div>
          <div v-for="d in dests" :key="d.server" class="ifm__dest">
            <span class="lb-mono lb-ellipsis">{{ d.server }}:{{ d.port }}</span>
            <span class="lb-mono">{{ d.usable ? 'OK' : '不合格' }}</span>
            <span class="lb-mono">{{ d.max_record_size || '—' }}</span>
            <span>
              <span v-if="d.server === form.reality_dest" class="ifm__dim">当前</span>
              <a-tooltip v-else-if="destBlocked(d)" :title="destBlocked(d)">
                <a-button size="small" disabled>选它</a-button>
              </a-tooltip>
              <a-button v-else size="small" @click="pickDest(d.server)">选它</a-button>
            </span>
          </div>
        </div>
      </a-form-item>
      <!-- Snell 的参数。版本决定下面出现哪一组 —— 两组在协议里是互斥的,
           同时摆出来会让人以为可以一起配,而写错版本的那一项 sing-box
           会直接拒绝启动。 -->
      <template v-if="form.protocol === 'SNELL'">
        <a-form-item label="Snell 版本">
          <a-radio-group v-model:value="form.snell_version" size="small" button-style="solid">
            <a-radio-button :value="6" :disabled="form.snell_shared_psk">
              {{ SNELL_VERSION_LABEL[6] }}
            </a-radio-button>
            <a-radio-button :value="5">{{ SNELL_VERSION_LABEL[5] }}</a-radio-button>
          </a-radio-group>
          <div class="ifm__hint">
            v6 用流量整形取代了 v5 的混淆,是这个协议现在的形态。改版本要重新部署这台机器。
            <template v-if="form.snell_shared_psk">
              <br />
              <b>共享凭据下只能用 v5</b> —— 共享凭据是给发不出 userkey 的旧版 Clash / mihomo 用的,
              而它们对 v6 是<b>整份配置拒绝</b>。认得 v6 的 mihomo(≥ 1.19.35)直接用逐用户凭据就行。
            </template>
          </div>
        </a-form-item>
        <!-- 凭据模式排在版本后面、混淆前面:它决定下面那段"谁能用"的全部内容,
             而混淆是更细的一档参数。 -->
        <a-form-item label="凭据模式">
          <a-radio-group v-model:value="form.snell_shared_psk" size="small" button-style="solid">
            <a-radio-button :value="false">逐用户凭据</a-radio-button>
            <a-radio-button :value="true">共享凭据</a-radio-button>
          </a-radio-group>
          <div v-if="form.snell_shared_psk" class="ifm__warn">
            所有人共用这个入口的一把 psk。换来的是<b>各版本的 Clash / mihomo 都能用它</b>
            (包括 1.19.35 之前、没有 userkey 那一栏的),代价有三条:<br />
            · <b>没有分用户流量</b> —— 这个入口的流量只记在机器头上,
            分不到任何一个人;用户额度对它不生效。<br />
            · <b>撤销一个人 = 换掉这个入口的 psk = 所有人一起断</b>。
            逐用户凭据下把人从列表里去掉就行,这里做不到。<br />
            · 停用、过期、超额的用户<b>照样连得上</b>这个入口 ——
            服务端认的是 psk,它不知道谁是谁。
          </div>
          <div v-else class="ifm__hint">
            每人一把 userkey:分用户计流量、能单独撤销、额度照常生效。
            <template v-if="form.snell_version === 6">
              Clash / mihomo 要 <b>1.19.35 及以上</b>才能用 —— 从那一版起它的 snell 配置里才有 userkey 那一栏。
            </template>
            <template v-else>
              代价是 <b>Clash / mihomo 用不了</b> —— 它只在 v6 上有 userkey 那一栏。
            </template>
          </div>
        </a-form-item>
        <a-form-item v-if="form.snell_version === 5" label="混淆">
          <a-select
            v-model:value="form.snell_obfs_mode"
            style="width: 180px"
            :options="Object.entries(SNELL_OBFS_LABEL).map(([v, l]) => ({ value: v, label: l }))"
          />
          <a-input
            v-if="form.snell_obfs_mode !== 'none'"
            v-model:value="form.snell_obfs_host"
            class="ifm__obfs-host"
            placeholder="伪装 Host,例如 www.bing.com"
          />
          <div v-if="form.snell_obfs_mode !== 'none'" class="ifm__hint">
            伪装 Host <b>只写进用户的客户端配置</b> —— 服务端不校验它,
            所以改这一栏不用重新部署,下一次生成的订阅就带上了。
          </div>
        </a-form-item>
        <a-form-item v-else label="流量整形">
          <a-select
            v-model:value="form.snell_v6_mode"
            style="width: 260px"
            :options="
              Object.entries(SNELL_V6_MODE_LABEL).map(([v, l]) => ({ value: v, label: l }))
            "
          />
        </a-form-item>
        <a-form-item v-if="choosePSK" label="PSK 策略">
          <SnellPSKFields v-model="psk" />
        </a-form-item>
        <a-form-item label="哪些客户端用得上">
          <div class="ifm__hint">
            <template v-if="form.snell_shared_psk">
              <b>sing-box 1.14+、Surge,以及各版本的 Clash / mihomo。</b>
            </template>
            <template v-else-if="form.snell_version === 6">
              <b>sing-box 1.14+、Surge,以及 mihomo 1.19.35+。</b>
              Clash 订阅里这一条写成 version 6 + userkey。<br />
              <span class="ifm__warn-text">
                1.19.35 之前的 mihomo 用不了这一条,其中 1.19.34 之前的版本遇到 v6 会<b>拒绝整份 Clash 订阅</b> ——
                那个用户的全部节点一起消失,不只是这一条。上线前先让用 Clash 订阅的人升级客户端;
                小火箭(走的也是 Clash 订阅)认不认 v6 没有验证过。
              </span>
            </template>
            <template v-else>
              <b>只有 sing-box 1.14+ 与 Surge。</b>
              用 Clash / mihomo 的用户<b>看不到这个入口</b>,而没有任何一层报错 ——
              他们只会发现自己的节点数比别人少。要让他们也能用,把版本改成 v6
              (要求 mihomo 1.19.35+),或把凭据模式改成「共享凭据」。
            </template>
            <br />
            两种模式下它都<b>不会出现</b>在 base64 / URI 两种订阅里 ——
            Snell 没有通用的分享链接,而造一个没人认识的出来,
            只会让用户导入到一条永远连不上的节点。
          </div>
        </a-form-item>
      </template>
      <a-form-item v-if="form.protocol === 'SHADOWSOCKS'" label="加密方法">
        <a-select
          v-model:value="form.ss_method"
          placeholder="SS2022 · AES-128-GCM(默认)"
          :options="Object.entries(SS_METHOD_LABEL).map(([v, l]) => ({ value: v, label: l }))"
        />
        <!-- 两类方法的代价方向相反,选哪一种都要把自己那一侧的代价摆出来:
             2022 怕时钟、传统 AEAD 怕重放。只写一句「多一个选项」的话,
             管理员不会知道为什么默认值不是那个"不用校时"的。 -->
        <div v-if="isLegacySSMethod(form.ss_method)" class="ifm__hint">
          <b>传统 AEAD 不看时钟</b>,给校不了时的机器(LXC / OpenVZ 容器常见)用。代价:
          没有 replay 防护,重放探测能确认这是一个 Shadowsocks 服务;
          多用户要逐个试解密(十个人以内感觉不到)。机器能校时的话仍建议选 SS2022。
          <br />
          用户密码就是他已有的那把 Shadowsocks 密钥,不新签发;客户端里的方法名要与这里一致。
        </div>
        <div v-else class="ifm__hint">
          <b>SS2022 要求节点时间准确</b>:与真实时间相差超过约 30 秒时全部用户都连不上,
          而服务状态、端口监听与拨测仍然全绿。部署前面板会实测一次,超限直接中止。
          机器上校不了时就选下面的「传统」那三种。
        </div>
        <div class="ifm__hint">
          <b>改加密方法会改掉所有人的密码</b>(长度或形状),需要重新部署,用户需要重新拉订阅。
        </div>
      </a-form-item>
      <a-form-item label="主机监听端口(sing-box 真正 bind 的号码)">
        <a-input-number v-model:value="form.listen_port" :min="1" :max="65535" />
      </a-form-item>
      <a-form-item label="订阅地址(用户连哪几个地址、各自的公网端口与名字)">
        <EndpointsEditor
          v-model="endpoints"
          :addresses="addresses"
          :host="node.host"
          :is-mieru="false"
          :name-hint="form.display_name"
        />
        <div class="ifm__hint">
          这个入口在订阅里下发的每一条地址。可选管理 IP、机器的额外 IPv4 或 IPv6
          (在节点表单里配)。端口留空表示跟随上面的监听端口;NAT 主机上两者不同 ——
          公网 443 映射到主机 20443 时,监听端口填 20443、这里填 443。名字留空表示跟随入口名
          (IPv6 条目自动加 -IPV6 后缀,且不能与入口名相同 —— 客户端靠名字区分)。
          <br />
          IPv6 条目<b>不是第二个入口</b>:与 IPv4 是同一个 sing-box 入站的两个地址,
          协议、监听端口、用户凭据与流量统计全部共用。
        </div>
      </a-form-item>
      <a-form-item v-if="!isWG">
        <a-checkbox v-model:checked="form.tcp_fast_open">
          TCP Fast Open(同时管两端:入站与订阅里下发的出站)
        </a-checkbox>
        <div class="ifm__hint">
          默认关。成败取决于用户到这台机器这一段路径上的中间设备,而那条路面板看不到。
        </div>
      </a-form-item>
      <!-- 不计流量:三种协议都适用,所以放在协议专属那几块之后、等级之前。
           它的代价不止"不扣额度"一条,每一条都要摆出来 —— 尤其是最后那条:
           透传到它的线路没有任何一台机器在计量。 -->
      <a-form-item label="流量计量">
        <a-radio-group v-model:value="form.unmetered" size="small" button-style="solid">
          <a-radio-button :value="false">按用户计量</a-radio-button>
          <a-radio-button :value="true">不计流量</a-radio-button>
        </a-radio-group>
        <div v-if="form.unmetered" class="ifm__warn">
          用户凭据照旧下发(仍然是每人一份,能单独撤销),只是<template v-if="isWG">统计白名单里不再有他们。</template
          ><template v-else>配置里不再写 name —— sing-box 没有 name 就不建计数器。</template>后果有四条:<br />
          · 这个入口的流量<b>不计入任何用户的额度</b>,停用、过期、超额的判断也就不受它影响
          —— 这是它存在的理由(福利入口、或者让计量发生在前面的中转上)。<br />
          · <b>也不计入这台机器的周期用量与全站合计</b>。机器视角的真相看「流量」Tab 里的主机流量(vnStat)。<br />
          · 「某个用户在这个入口用了多少」永远答不了,配置比对里也看不到这个入口上的凭据变化。<br />
          · <b>经 nginx / realm 透传到这个入口的线路,没有任何一台机器在计量</b>;
          经 sing-box 链式出口过来的,由入口机按用户计。
        </div>
        <div v-else class="ifm__hint">
          按 user_code 建计数器:扣用户额度、进机器周期用量。改这一项要重新部署这台机器。
        </div>
      </a-form-item>
      <!-- 流量倍率:只改「计多少」,不改「用了多少」。不计流量、共享凭据的入口没有逐用户计数器,倍率无从谈起。 -->
      <a-form-item label="流量倍率">
        <TrafficRateInput v-model:value="form.traffic_rate_pct" :disabled="rateNotApplicable !== ''" />
        <div v-if="rateNotApplicable" class="ifm__hint">{{ rateNotApplicable }}</div>
        <div v-else class="ifm__hint">
          这个入口上的用户流量按这个倍数计入用户额度(2× 用 1 GiB 扣 2 GiB,0.1× 扣 0.1 GiB,0× 不扣)。
          流量记录、机器周期用量仍是实际字节。
          <template v-if="isWG">WireGuard 入口本来就逐入口单独计数,改倍率不用部署,从下一次流量同步起生效。</template>
          <template v-else>
            不是 1× 时,节点配置里这个入口的用户名会带上入口编号、单独计数 ——
            所以<b>在 1× 与别的倍率之间切换要重新部署这台机器</b>才生效;已经不是 1× 的入口改数值不用部署,
            从下一次流量同步起按新倍率算。
          </template>
          经 nginx / realm 转发到这里的线路跟着这个倍率走。
        </div>
      </a-form-item>
      <a-form-item label="访问等级">
        <a-select
          v-model:value="form.access_tier_id"
          :options="tiers.map((t) => ({ value: t.id, label: t.name }))"
        />
        <div class="ifm__hint">
          等级不高于它的用户会自动拿到这个入口。<b>等级挂在入口上,不在机器上</b> ——
          同一台机器可以有一个对所有人开放的入口和一个只给 VIP 的入口。
          <br />
          管理员在用户详情里对整台机器的「额外授权」<b>穿透这一档</b>:
          那句话的意思就是「这台机器给他用」。
        </div>
      </a-form-item>
      <a-form-item label="排序">
        <a-input-number v-model:value="form.sort_order" />
      </a-form-item>
      <a-form-item label="对用户公开的备注">
        <a-input v-model:value="form.public_remark" />
      </a-form-item>
      <a-form-item>
        <a-checkbox v-model:checked="form.enabled">
          启用(关掉后下次部署时从节点上撤掉)
        </a-checkbox>
        <a-checkbox v-model:checked="form.subscription_enabled">下发到订阅</a-checkbox>
      </a-form-item>
    </a-form>
    <template #footer>
      <span v-if="running" class="ifm__running">{{ running }}…</span>
      <a-button :disabled="!!running" @click="emit('update:open', false)">取消</a-button>
      <a-button v-if="tab === 'entry'" :disabled="!!running" data-testid="inbound-next-exit" @click="tab = 'exit'">
        下一步:设置出口
      </a-button>
      <a-button v-else :disabled="!!running" @click="tab = 'entry'">上一步:入口设置</a-button>
      <a-button
        type="primary"
        :loading="!!running"
        :disabled="!!protocolSwitchBlocked"
        :title="protocolSwitchBlocked"
        @click="submit"
      >
        保存
      </a-button>
    </template>
  </a-modal>
</template>

<style scoped>
/* 颜色只允许用 tokens.ts 里已有的那几个值 —— 这里是 text1 / text3 / danger。 */
.ifm__where {
  margin: 0 0 12px;
  font-size: var(--fs-sm);
  color: var(--text);
}
.ifm__dim {
  color: var(--text3);
}
.ifm__tabs :deep(.ant-tabs-nav) {
  margin-bottom: 12px;
}
/* 两栏排开:弹窗宽了之后单列表单的每一栏都被拉得很长,读起来要横跨整个屏幕。 */
.ifm__form {
  column-count: 2;
  column-gap: 28px;
}
.ifm__form :deep(.ant-form-item) {
  break-inside: avoid;
}
@media (max-width: 767px) {
  .ifm__form {
    column-count: 1;
  }
}
.ifm__running {
  margin-right: auto;
  float: left;
  line-height: 32px;
  font-size: var(--fs-xs);
  color: var(--text3);
}
.ifm__hint {
  margin-top: 4px;
  font-size: var(--fs-xs);
  line-height: 1.6;
  color: var(--text3);
}
.ifm__warn {
  margin-top: 6px;
  font-size: var(--fs-xs);
  line-height: 1.6;
  color: var(--bad);
}
.ifm__warn-text {
  color: var(--warn);
}

.ifm__key {
  font-size: var(--fs-xs);
  word-break: break-all;
}

/* 混淆 Host 跟在下拉框后面同一行。 */
.ifm__obfs-host {
  width: 240px;
  margin-left: 8px;
}

/* 颜色只用 tokens.ts 里已有的:text3 / border / danger。 */
.ifm__dest-cur {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}
.ifm__dests {
  margin-top: 8px;
  border: 1px solid var(--sep);
  border-radius: var(--r-group);
  overflow: hidden;
}
.ifm__dest {
  display: grid;
  grid-template-columns: 1fr 60px 76px 64px;
  gap: 8px;
  align-items: center;
  padding: 5px 8px;
  font-size: var(--fs-xs);
  border-top: 1px solid var(--sep);
}
.ifm__dest:first-child {
  border-top: none;
}
.ifm__dest--head {
  color: var(--text3);
  background: var(--surface2);
}
</style>
