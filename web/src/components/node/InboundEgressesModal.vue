<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { message, Modal } from 'ant-design-vue'
import {
  api,
  ApiError,
  EXTERNAL_PROTOCOL_LABEL,
  type EgressInput,
  type EgressKind,
  type EgressMode,
  type ExternalProxy,
  type InboundEgressesView,
  type NextHopPreview,
  type NodeInbound,
} from '@/api/client'
import ProxyJsonImportModal from '@/components/external/ProxyJsonImportModal.vue'
import NextHopPicker, { type NextHopValue } from '@/components/topology/NextHopPicker.vue'

/**
 * 一个 sing-box 入口的出口模式与出口列表(v23.5 共享入站多出口)。
 *
 * 多出口模式下同一个端口按凭据分到不同出口:每个出口给每个用户派生一份独立凭据,
 * 节点上按 auth_user 分流,认不出的连接直接拒绝(不回落到直连)。订阅里每个出口一条节点。
 *
 * 保存只写库、不下发:下发会重启 sing-box,踢掉这台机器上全部入口的在线连接,由管理员挑时机。
 * 订阅只给【已生效】的出口出节点 —— 刚加的出口要下发之后才出现在用户的订阅里。
 */
const props = defineProps<{
  open: boolean
  inbound: NodeInbound | null
}>()

const emit = defineEmits<{
  'update:open': [boolean]
  saved: [needsDeploy: boolean]
}>()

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

const loading = ref(false)
const saving = ref(false)
const view = ref<InboundEgressesView | null>(null)
const mode = ref<EgressMode>('FIXED')
const rows = ref<Row[]>([])
const selected = ref<string[]>([])
const search = ref('')
const proxies = ref<ExternalProxy[]>([])
const adding = ref<number[]>([])
const dirty = ref(false)
const importOpen = ref(false)
const chainOpen = ref(false)
const chainHop = ref<NextHopValue | null>(null)
const chainPreview = ref<NextHopPreview | null>(null)
let seq = 0

watch(
  () => [props.open, props.inbound?.id],
  () => {
    if (props.open && props.inbound) void load()
  },
  { immediate: true },
)

async function load() {
  const inb = props.inbound
  if (!inb) return
  loading.value = true
  try {
    const [v, px] = await Promise.all([api.inboundEgresses(inb.id), api.externalProxies()])
    view.value = v
    mode.value = v.mode
    rows.value = v.items.map((e) => ({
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
    dirty.value = false
  } catch (e) {
    message.error(e instanceof ApiError ? e.message : '读取出口失败')
    emit('update:open', false)
  } finally {
    loading.value = false
  }
}

const nodeId = computed(() => props.inbound?.node_id ?? 0)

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
  dirty.value = true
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
 * 候选与校验与入口的「出口」是同一个(成环、协议、同机都由后端判);落地是多出口入口时还要选它的哪个出口。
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

const enabledCount = computed(() => rows.value.filter((r) => r.enabled).length)

const blocked = computed(() => {
  const v = view.value
  if (!v) return '正在读取'
  if (mode.value === 'MULTI') {
    if (!v.multi_supported) return '这个协议不支持多出口(只有 VLESS + REALITY 与 Shadowsocks)'
    if (v.has_fixed_chain) return '这个入口还设着固定出口(链式),先在「出口」里改回本机直连'
    if (!enabledCount.value) return '多出口模式至少要有一个启用的出口'
  }
  if (rows.value.length > v.max_egresses) return `一个入口最多 ${v.max_egresses} 个出口`
  return ''
})

async function save() {
  const inb = props.inbound
  if (!inb || blocked.value) return
  const egresses: EgressInput[] = rows.value.map((r, i) => ({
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
  saving.value = true
  try {
    const r = await api.saveInboundEgresses(inb.id, { mode: mode.value, egresses })
    if (r.needs_deploy) {
      message.success('已保存。下发这台机器的 sing-box 之后生效,订阅里的节点随之变化')
    } else {
      message.success('已保存')
    }
    emit('saved', !!r.needs_deploy)
    emit('update:open', false)
  } catch (e) {
    message.error(e instanceof ApiError ? e.message : '保存失败')
  } finally {
    saving.value = false
  }
}

function close() {
  if (!dirty.value) {
    emit('update:open', false)
    return
  }
  Modal.confirm({
    title: '放弃没保存的改动?',
    okText: '放弃',
    cancelText: '继续编辑',
    onOk: () => emit('update:open', false),
  })
}

function onImported() {
  void load()
  emit('saved', true)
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
</script>

<template>
  <a-modal
    :open="open"
    :title="`入口「${inbound?.display_name ?? ''}」的出口`"
    width="820px"
    :confirm-loading="saving"
    ok-text="保存"
    :mask-closable="false"
    :ok-button-props="{ disabled: !!blocked || loading }"
    @cancel="close"
    @ok="save"
  >
    <a-spin :spinning="loading">
      <div class="iem__mode">
        <a-radio-group v-model:value="mode" button-style="solid" @change="touch">
          <a-radio-button value="FIXED">固定出口</a-radio-button>
          <a-radio-button value="MULTI" :disabled="view ? !view.multi_supported : true">多出口</a-radio-button>
        </a-radio-group>
        <span v-if="view && view.deployed_mode !== view.mode" class="iem__pending">
          节点上仍是{{ view.deployed_mode === 'MULTI' ? '多出口' : '固定出口' }},下发后切换
        </span>
      </div>
      <p class="iem__hint">
        <template v-if="mode === 'MULTI'">
          同一个端口按凭据分到不同出口,不加端口。每个出口给每个用户一份独立凭据,订阅里每个出口一条节点;
          认不出的连接直接拒绝,不会回落到直连。改外部代理的地址或认证不会换掉用户手上的凭据。
          不计流量的入口照样按凭据区分出口;流量按真实用户合计,不按出口分开计费。
        </template>
        <template v-else>
          固定出口:这个入口只有一个去向,在「出口」里设置。下面的列表保留着,切回多出口时直接可用。
        </template>
        <template v-if="view && !view.multi_supported">
          这个协议不支持多出口,只有 VLESS + REALITY 与 Shadowsocks(2022 与传统 AEAD)可以。
        </template>
      </p>

      <div class="iem__bar">
        <a-input-search v-model:value="search" size="small" placeholder="搜索出口" allow-clear class="iem__search" />
        <a-button size="small" :disabled="hasDirect" @click="addDirect">加直连</a-button>
        <a-select
          v-model:value="adding"
          mode="multiple"
          size="small"
          class="iem__pick"
          :options="candidates"
          :max-tag-count="2"
          placeholder="选外部代理"
          option-filter-prop="label"
        />
        <a-button size="small" :disabled="!adding.length" @click="addExternal">添加</a-button>
        <a-button size="small" data-testid="egress-add-chain" @click="openChain">加链式出口</a-button>
        <a-button
          size="small"
          :disabled="dirty"
          :title="dirty ? '先保存当前改动' : '粘贴 sing-box 出站 JSON,导入后直接加进这个入口'"
          @click="importOpen = true"
        >
          导入 JSON
        </a-button>
      </div>
      <div v-if="selected.length" class="iem__batch">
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
        :scroll="{ y: 340 }"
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
            <span v-if="record.target_protocol" class="iem__sub">{{ record.target_protocol }}</span>
            <span v-if="record.id && !record.deployed" class="iem__sub">未生效</span>
            <span v-if="!record.id" class="iem__sub">新增</span>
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
      <p v-if="blocked && !loading" class="iem__warn">{{ blocked }}</p>
    </a-spin>

    <a-modal
      v-model:open="chainOpen"
      title="加链式出口"
      width="720px"
      ok-text="加入列表"
      :ok-button-props="{ disabled: !chainHop || chainHop.kind === 'ADDRESS' }"
      destroy-on-close
      @ok="addChain"
    >
      <p class="iem__hint">
        这个出口的流量经本机 sing-box 链到下面选的入口,在那里认证、从那里出网。链路凭据是这个入口自己的,
        保存之后要先下发落地、再下发这台机器(入口的「下发」会按顺序检查)。
      </p>
      <NextHopPicker
        v-if="chainOpen && inbound"
        v-model="chainHop"
        :from="`SINGBOX:${inbound.id}`"
        @preview="(p) => (chainPreview = p)"
      />
    </a-modal>

    <ProxyJsonImportModal
      v-model:open="importOpen"
      :attach-inbound-id="inbound?.id ?? 0"
      :attach-label="inbound?.display_name ?? ''"
      :node-id="nodeId"
      @done="onImported"
    />
  </a-modal>
</template>

<style scoped>
.iem__mode {
  display: flex;
  align-items: center;
  gap: var(--sp-3);
  margin-bottom: 10px;
}
.iem__pending {
  font-size: var(--fs-xs);
  color: var(--warn);
}
.iem__hint {
  margin: 0 0 12px;
  font-size: var(--fs-xs);
  line-height: 1.6;
  color: var(--text3);
}
.iem__bar {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: var(--sp-2);
  margin-bottom: 8px;
}
.iem__search {
  width: 180px;
}
.iem__pick {
  min-width: 220px;
  flex: 1;
}
.iem__batch {
  margin-bottom: 6px;
  font-size: var(--fs-xs);
  color: var(--text2);
}
.iem__sub {
  margin-left: 6px;
  font-size: var(--fs-xs);
  color: var(--text3);
}
.iem__warn {
  margin: 8px 0 0;
  font-size: var(--fs-xs);
  color: var(--bad);
}
</style>
