<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { message } from 'ant-design-vue'
import TrafficRateInput from './TrafficRateInput.vue'
import {
  api,
  ApiError,
  type AccessTier,
  type MieruInbound,
  type MieruMultiplexing,
  type MieruTransport,
  type Node,
  type NodeAddress,
  type InboundEndpointInput,
} from '@/api/client'
import { lbDangerConfirm } from '@/components/lb/lbDangerConfirm'
import EndpointsEditor from './EndpointsEditor.vue'
import MieruExitPanel from './MieruExitPanel.vue'

/**
 * 新增 / 编辑一个 Mieru 入口。
 *
 * 与 InboundFormModal 分成两个组件而不是加一个协议分支:两者的字段几乎
 * 不重叠(那边是 REALITY 握手目标、加密方法、TFO;这边是端口段、传输层、
 * 多路复用),合成一个表单会让一半的输入框在任何时刻都是灰的,
 * 而管理员分不出哪些是"这个协议没有"、哪些是"还没填"。
 *
 * **端口在这里是一段而不是一个数** —— 多端口跳跃是 mieru 的主要抗封锁特性。
 *
 * 出口是第二个 Tab(MieruExitPanel,原来是单独的「出口」弹窗),只在编辑时可用:
 * 出口的候选与路径预览要以这个入口为起点,而新建时它还不存在。保存出口只写库,与原来一样。
 */
const props = defineProps<{
  open: boolean
  /** null 表示新增 */
  inbound: MieruInbound | null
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
  saved: []
  busy: [label: string]
}>()

const running = ref('')

const tab = ref<'entry' | 'exit'>('entry')
const exitVisited = ref(false)
const panelKey = ref(0)
const exitPanel = ref<InstanceType<typeof MieruExitPanel> | null>(null)
watch(tab, (t) => {
  if (t === 'exit') exitVisited.value = true
})

const MULTIPLEXING_LABEL: Record<MieruMultiplexing, string> = {
  MULTIPLEXING_OFF: '关闭',
  MULTIPLEXING_LOW: '低(默认)',
  MULTIPLEXING_MIDDLE: '中',
  MULTIPLEXING_HIGH: '高',
}

function blank() {
  return {
    display_name: '',
    listen_port_start: 0,
    listen_port_end: 0,
    public_port_start: 0,
    public_port_end: 0,
    ipv6_public_port_start: 0,
    ipv6_public_port_end: 0,
    ipv6_enabled: true,
    ipv6_display_name: '',
    transport: 'TCP' as MieruTransport,
    multiplexing: 'MULTIPLEXING_LOW' as MieruMultiplexing,
    mtu: 0,
    traffic_rate_pct: 100,
    access_tier_id: props.tiers[0]?.id ?? 1,
    sort_order: props.existingCount,
    subscription_enabled: true,
    enabled: true,
    public_remark: '',
  }
}

const form = ref(blank())

// V16:订阅地址条目(Mieru 的端口是段)。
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
      endpoints.value = (await api.inboundEndpoints('MIERU', props.inbound.id)).items.map((e) => ({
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

// 每次打开都按当前入口重置。留着上一次的值会让"新增"带上刚编辑过的那一段端口,
// 而端口冲突是保存时才报的 —— 管理员会以为是自己填错了。
watch(
  () => props.open,
  (open) => {
    if (!open) return
    tab.value = props.inbound ? (props.initialTab ?? 'entry') : 'entry'
    exitVisited.value = tab.value === 'exit'
    panelKey.value++
    void loadAddrsEndpoints()
    const i = props.inbound
    form.value = i
      ? {
          display_name: i.display_name,
          listen_port_start: i.listen_port_start,
          listen_port_end: i.listen_port_end,
          public_port_start: i.public_port_start,
          public_port_end: i.public_port_end,
          ipv6_public_port_start: i.ipv6_public_port_start,
          ipv6_public_port_end: i.ipv6_public_port_end,
          ipv6_enabled: i.ipv6_enabled,
          // 回填【原始值】而不是 ipv6_entry_name:后者是回落之后的结果,
          // 把它填回输入框等于把「跟随」固化成一个具体名字,
          // 而管理员只是打开看了一眼、连改都没改。
          ipv6_display_name: i.ipv6_display_name,
          transport: i.transport,
          multiplexing: i.multiplexing,
          mtu: i.mtu,
          traffic_rate_pct: i.traffic_rate_pct ?? 100,
          access_tier_id: i.access_tier_id,
          sort_order: i.sort_order,
          subscription_enabled: i.subscription_enabled,
          enabled: i.enabled,
          public_remark: i.public_remark,
        }
      : blank()
  },
  { immediate: true },
)

/** 监听段包含几个端口。0 表示还没填完。 */
const listenCount = computed(() => {
  const { listen_port_start: a, listen_port_end: b } = form.value
  return a > 0 && b >= a ? b - a + 1 : 0
})

/**
 * 这次保存会不会改掉 IPv6 条目在用户客户端里的名字。
 *
 * 判断只比较原始值,**不在这里拼 -IPV6 后缀** —— 回落规则只有
 * subscription.IPv6EntryName 一处实现,前端拼一遍就是第二处。
 */
const ipv6NameWillChange = computed(() => {
  const cur = props.inbound
  if (!cur || !props.node.ipv6_address) return false
  if (!cur.ipv6_enabled || !form.value.ipv6_enabled) return false
  const before = cur.ipv6_display_name.trim()
  const after = form.value.ipv6_display_name.trim()
  if (before !== after) return true
  return after === '' && form.value.display_name.trim() !== cur.display_name
})

function entryProblem(): string {
  if (!form.value.display_name.trim()) return '请填写入口名称'
  if (!form.value.listen_port_start || !form.value.listen_port_end) return '请填写监听端口段的起止端口'
  // 倒过来的区间在 mita 那边是一个空集合:服务照常起来、一个端口都不听,
  // 而面板显示"已下发"。这种失败完全静默,所以在这里就拦住。
  if (form.value.listen_port_end < form.value.listen_port_start) return '监听端口段的结束端口不能小于起始端口'
  return ''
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
  const impacts: string[] = []
  if (ipv6NameWillChange.value) {
    impacts.push(
      'IPv6 条目改名:已经导入过订阅的用户,客户端里会多出一份新的 IPv6 节点;旧的那一份不会自己消失,要用户手工删掉 —— 把名字改回去也删不掉它。两份都连得上同一台机器,不会有人因此断线。',
    )
  }
  if (plan?.changed) impacts.push(...(exitPanel.value?.impacts() ?? []))
  if (!impacts.length) {
    await doSave()
    return
  }
  lbDangerConfirm({
    title: plan?.changed ? `保存「${form.value.display_name.trim()}」的入口与出口设置?` : '确认修改 IPv6 条目的名称?',
    okType: 'primary',
    okText: '确认保存',
    impacts,
    footer: plan?.changed
      ? 'mita 的出口代理只认 SOCKS5,拨不出 VLESS 或 Shadowsocks —— 中间借道本机 sing-box 那一跳是协议限制,不是面板绕的路。'
      : '还没导入订阅、或者之后会重新拉一次订阅的人不受影响。',
    onOk: () => {
      void doSave()
    },
  })
}

async function doSave() {
  running.value = props.inbound ? '正在保存 Mieru 入口' : '正在新增 Mieru 入口'
  emit('busy', running.value)
  try {
    let entryID: number
    if (props.inbound) {
      await api.updateMieruInbound(props.inbound.id, { ...form.value })
      entryID = props.inbound.id
    } else {
      entryID = (await api.createMieruInbound(props.node.id, { ...form.value })).inbound.id
    }
    await api.saveInboundEndpoints('MIERU', entryID, endpoints.value)
    let exitNote = ''
    const panel = exitPanel.value
    if (props.inbound && panel?.plan().changed) {
      running.value = '正在保存出口设置'
      emit('busy', running.value)
      try {
        exitNote = await panel.commit()
      } catch (e) {
        emit('saved')
        tab.value = 'exit'
        if (e instanceof ApiError && e.code === 'STALE_PREVIEW') {
          panel.reload()
          message.warning('入口已保存;预览之后链路数据变过了,请重新确认出口')
        } else {
          message.error(`入口已保存,但出口没保存成:${e instanceof ApiError ? e.message : '保存失败'}`)
        }
        return
      }
    }
    emit('update:open', false)
    emit('saved')
    // 说「下次下发后生效」而不是「已保存」:自动下发会重启 mita,
    // 把这台机器上全部 Mieru 连接一起踢掉,而他动的只是其中一个入口。
    message.success(exitNote ? `入口已保存。${exitNote}` : '已保存。Mieru 入口的变更要重新下发这台机器才会生效')
  } catch (e) {
    message.error(e instanceof ApiError ? e.message : '保存失败')
  } finally {
    running.value = ''
    emit('busy', '')
  }
}
</script>

<template>
  <a-modal
    :open="open"
    :title="inbound ? `编辑 Mieru 入口「${inbound.display_name}」` : '新增 Mieru 入口'"
    width="760px"
    :mask-closable="!running"
    :closable="!running"
    :keyboard="!running"
    @update:open="(v: boolean) => emit('update:open', v)"
  >
    <p class="mfm__where">
      所属机器 <b>{{ node.display_name || node.name }}</b>
      <span class="mfm__dim"> · {{ node.host }}</span>
    </p>
    <a-tabs v-model:active-key="tab" size="small" class="mfm__tabs">
      <a-tab-pane key="entry" tab="入口设置" />
      <a-tab-pane key="exit" :disabled="!inbound">
        <template #tab>
          <span :title="inbound ? '' : 'Mieru 入口建好之后才能设出口:出口的候选与路径预览要以这个入口为起点'">出口设置</span>
        </template>
      </a-tab-pane>
    </a-tabs>
    <div v-if="inbound && exitVisited" v-show="tab === 'exit'">
      <MieruExitPanel :key="panelKey" ref="exitPanel" :inbound="inbound" :node="node" />
    </div>
    <div v-show="tab === 'entry'">

    <a-alert type="info" show-icon banner class="mfm__intro">
      <template #message>Mieru 跑在独立的 mita 服务上,不是 sing-box 入站</template>
      <template #description>
        它的凭据、下发方式与流量采集都与 sing-box 那几个入口互不相干,
        所以下发它不会影响同机的 sing-box 入口,反过来也一样。
        <b>sing-box 客户端不支持 Mieru</b> —— 用户要用 Clash / mihomo
        或者 mieru 自己的客户端。
      </template>
    </a-alert>

    <a-form layout="vertical" size="small">
      <a-form-item label="入口名称(会发给用户)">
        <a-input v-model:value="form.display_name" placeholder="例如:东京 Mieru" />
      </a-form-item>

      <a-form-item label="主机监听端口段(mita 真正 bind 的那一批)">
        <a-space>
          <a-input-number v-model:value="form.listen_port_start" :min="1" :max="65535" />
          <span>—</span>
          <a-input-number v-model:value="form.listen_port_end" :min="1" :max="65535" />
        </a-space>
        <div class="mfm__hint">
          <b>多端口跳跃是 Mieru 的主要抗封锁特性</b>:客户端会在这一段里换着端口连。
          只要一个端口的话,起止填同一个号码。
          <template v-if="listenCount"> 当前共 {{ listenCount }} 个端口。</template>
          <br />
          这一段不能与这台机器上任何 sing-box 入口、nginx 转发规则或别的 Mieru 入口重叠 ——
          撞上了保存时就会拒绝,不会等到下发失败。
        </div>
      </a-form-item>

      <a-form-item label="订阅地址(用户连哪几个地址、各自的公网端口段与名字)">
        <EndpointsEditor
          v-model="endpoints"
          :addresses="addresses"
          :host="node.host"
          :is-mieru="true"
          :name-hint="form.display_name"
        />
        <div class="mfm__hint">
          这个入口在订阅里下发的每一条地址(管理 IP / 额外 IPv4 / IPv6)。端口段只写进订阅、
          不进 mita 配置:两端都留空表示跟随监听段,NAT 主机上服务商映射的外部段与监听段
          可以是两个不相干的号码段。名字留空表示跟随入口名(IPv6 条目加 -IPV6)。
          <br />
          公网段与监听段的端口数量不一致时,客户端会在一部分端口上连不通,
          表现像是「这条线路时好时坏」—— 确认服务商的映射确实如此再保存。
        </div>
      </a-form-item>

      <a-form-item label="传输层">
        <a-radio-group v-model:value="form.transport" size="small" button-style="solid">
          <a-radio-button value="TCP">TCP</a-radio-button>
          <a-radio-button value="UDP">UDP</a-radio-button>
        </a-radio-group>
        <div class="mfm__hint">改它要重新下发这台机器的 mita 配置。</div>
      </a-form-item>

      <a-form-item label="多路复用">
        <a-select
          v-model:value="form.multiplexing"
          :options="
            Object.entries(MULTIPLEXING_LABEL).map(([v, l]) => ({ value: v, label: l }))
          "
        />
        <div class="mfm__hint">
          档位越高越省握手,但也越容易在流量特征上聚成一团 —— 而那与这个协议
          存在的理由正好相反。拿不准就留默认。
        </div>
      </a-form-item>

      <a-form-item label="MTU(留 0 表示用 Mieru 的默认值)">
        <a-input-number v-model:value="form.mtu" :min="0" :max="1500" />
        <div class="mfm__hint">只对 UDP 传输有意义。填 0 之外的值时范围是 1280–1500。</div>
      </a-form-item>

      <a-form-item label="流量倍率">
        <TrafficRateInput v-model:value="form.traffic_rate_pct" />
        <div class="mfm__hint">
          这个入口上的用户流量按这个倍数计入用户额度(2× 用 1 GiB 扣 2 GiB,0.1× 扣 0.1 GiB,0× 不扣)。
          流量记录与机器用量仍是实际字节。Mieru 每个入口本来就单独计数,改倍率<b>不用重新下发</b>,
          从下一次流量同步起按新倍率算。
        </div>
      </a-form-item>


      <a-form-item label="访问等级">
        <a-select
          v-model:value="form.access_tier_id"
          :options="tiers.map((t) => ({ value: t.id, label: t.name }))"
        />
        <div class="mfm__hint">
          改等级会<b>立刻标脏并重新下发</b>这台机器 —— 那是安全问题:
          等级调高后,被移出的用户凭据还留在 mita 的用户列表里,拖多久就多能用多久。
        </div>
      </a-form-item>

      <a-form-item label="排序">
        <a-input-number v-model:value="form.sort_order" :min="0" />
      </a-form-item>

      <a-form-item label="下发到订阅">
        <a-switch v-model:checked="form.subscription_enabled" size="small" />
        <span class="mfm__inline">关掉后不再进新生成的订阅,已拿到订阅的人照常能连</span>
      </a-form-item>

      <a-form-item label="启用">
        <a-switch v-model:checked="form.enabled" size="small" />
        <span class="mfm__inline">关掉后下次下发时从 mita 配置里移除</span>
      </a-form-item>

      <a-form-item label="公开备注">
        <a-input v-model:value="form.public_remark" :maxlength="128" placeholder="用户可见" />
      </a-form-item>
    </a-form>
    </div>
    <template #footer>
      <span v-if="running" class="mfm__running">{{ running }}…</span>
      <a-button :disabled="!!running" @click="emit('update:open', false)">取消</a-button>
      <template v-if="inbound">
        <a-button v-if="tab === 'entry'" :disabled="!!running" @click="tab = 'exit'">下一步:设置出口</a-button>
        <a-button v-else :disabled="!!running" @click="tab = 'entry'">上一步:入口设置</a-button>
      </template>
      <a-button type="primary" :loading="!!running" @click="submit">保存</a-button>
    </template>
  </a-modal>
</template>

<style scoped>
/* 颜色只允许用 tokens.ts 里已有的那几个值 —— 这里是 text1 / text3 / warning。 */
.mfm__where {
  margin: 0 0 12px;
  font-size: var(--fs-sm);
  color: var(--text);
}
.mfm__dim {
  color: var(--text3);
}
.mfm__intro {
  margin-bottom: 12px;
}
.mfm__hint {
  margin-top: 4px;
  font-size: var(--fs-xs);
  line-height: 1.6;
  color: var(--text3);
}
.mfm__hint--block {
  margin: -4px 0 12px;
}
/* 端口数不一致是「值得看一眼」而不是「错了」,所以用 warning 不用 danger。 */
.mfm__warn {
  margin-top: 6px;
  font-size: var(--fs-xs);
  line-height: 1.6;
  color: var(--warn);
}
.mfm__tabs :deep(.ant-tabs-nav) {
  margin-bottom: 12px;
}
.mfm__running {
  float: left;
  line-height: 32px;
  font-size: var(--fs-xs);
  color: var(--text3);
}
.mfm__inline {
  margin-left: 8px;
  font-size: var(--fs-xs);
  color: var(--text3);
}
</style>
