<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { message } from 'ant-design-vue'
import {
  api,
  ApiError,
  EXTERNAL_PROTOCOL_LABEL,
  type ImportAction,
  type JsonImportCommit,
  type JsonImportRow,
  type Node,
} from '@/api/client'

/**
 * 从 sing-box 出站 JSON 批量导入外部代理(v23.5)。
 *
 * 收一个 outbounds 数组,或一个带 outbounds 字段的对象(整份客户端配置也行)。
 * 预览与提交都由后端重新解析 —— 前端只回传勾选了哪几行,不回传任何解析结果。
 * 凭据只在粘贴框里出现,不进预览表格、不进任何回显。
 *
 * direct 出站不建外部代理:它对应入口的「直连」出口,只在关联到某个入口时才有意义。
 */
const props = defineProps<{
  open: boolean
  /** 非 0 时导入完把这些线路加进这个入口的出口列表 */
  attachInboundId?: number
  attachLabel?: string
  /** 入口所在的机器:作为可用范围的默认建议 */
  nodeId?: number
  /**
   * 为一个还没保存的新入口收集出口:与关联入口时一样可以勾直连与无变化的行,但服务端不关联任何入口,
   * 由调用方把结果加进它自己的出口列表,跟着入口一起保存。
   */
  collect?: boolean
}>()

const pickingForEntry = computed(() => !!props.attachInboundId || !!props.collect)

const emit = defineEmits<{
  'update:open': [boolean]
  done: [JsonImportCommit]
}>()

const content = ref('')
const rows = ref<JsonImportRow[]>([])
const selected = ref<number[]>([])
const previewing = ref(false)
const committing = ref(false)
const error = ref('')
const nodes = ref<Node[]>([])
const scopeMode = ref<'keep' | 'any' | 'only'>('keep')
const scopeNodes = ref<number[]>([])
const fileInput = ref<HTMLInputElement | null>(null)

watch(
  () => props.open,
  (open) => {
    if (!open) return
    content.value = ''
    rows.value = []
    selected.value = []
    error.value = ''
    scopeMode.value = 'keep'
    scopeNodes.value = props.nodeId ? [props.nodeId] : []
    void api
      .nodes()
      .then((r) => (nodes.value = r.items))
      .catch(() => (nodes.value = []))
  },
)

const ACTION_LABEL: Record<ImportAction, string> = {
  CREATE: '新增',
  UPDATE: '更新',
  UNCHANGED: '无变化',
  DIRECT: '直连',
  INVALID: '无效',
  SKIPPED: '不支持',
  DUPLICATE: '重复',
}

/** 默认勾选:会产生变化的,以及关联入口时的直连。 */
function defaultChecked(r: JsonImportRow): boolean {
  if (r.action === 'CREATE' || r.action === 'UPDATE') return true
  if (r.action === 'DIRECT') return pickingForEntry.value
  if (r.action === 'UNCHANGED') return pickingForEntry.value
  return false
}

function selectable(r: JsonImportRow): boolean {
  if (r.action === 'INVALID' || r.action === 'SKIPPED' || r.action === 'DUPLICATE') return false
  if (r.action === 'DIRECT') return pickingForEntry.value
  return true
}

const counts = computed(() => {
  const c: Partial<Record<ImportAction, number>> = {}
  for (const r of rows.value) c[r.action] = (c[r.action] ?? 0) + 1
  return c
})

async function onFile(e: Event) {
  const f = (e.target as HTMLInputElement).files?.[0]
  if (!f) return
  if (f.size > 2 * 1024 * 1024) {
    message.error('文件超过 2 MiB')
    return
  }
  content.value = await f.text()
  ;(e.target as HTMLInputElement).value = ''
  await preview()
}

async function preview() {
  if (!content.value.trim()) {
    error.value = '先粘贴或上传 JSON'
    return
  }
  previewing.value = true
  error.value = ''
  try {
    const r = await api.previewProxiesJSON(content.value)
    rows.value = r.rows
    selected.value = r.rows.filter((x) => selectable(x) && defaultChecked(x)).map((x) => x.index)
  } catch (e) {
    rows.value = []
    error.value = e instanceof ApiError ? e.message : '解析失败'
  } finally {
    previewing.value = false
  }
}

async function commit() {
  if (!selected.value.length) {
    message.warning('没有勾选任何一行')
    return
  }
  if (scopeMode.value === 'only' && !scopeNodes.value.length) {
    message.warning('「仅限这些机器」至少选一台')
    return
  }
  committing.value = true
  error.value = ''
  try {
    const r = await api.commitProxiesJSON({
      content: content.value,
      select: selected.value,
      node_scope: scopeMode.value === 'keep' ? null : scopeMode.value === 'any' ? [] : scopeNodes.value,
      attach_inbound_id: props.attachInboundId || 0,
    })
    const parts = [`新增 ${r.created}`, `更新 ${r.updated}`]
    if (r.failed) parts.push(`失败 ${r.failed}`)
    if (r.attached) parts.push(`加进入口 ${r.attached} 个出口`)
    if (r.failed || r.attach_error) message.warning(parts.join(',') + (r.attach_error ? `;关联入口失败:${r.attach_error}` : ''))
    else message.success(parts.join(','))
    emit('done', r)
    emit('update:open', false)
  } catch (e) {
    error.value = e instanceof ApiError ? e.message : '导入失败'
  } finally {
    committing.value = false
  }
}

const columns = [
  { title: '#', dataIndex: 'index', key: 'index', width: 48 },
  { title: '标签', dataIndex: 'tag', key: 'tag', width: 160, ellipsis: true },
  { title: '协议', key: 'protocol', width: 100 },
  { title: '地址', key: 'addr', ellipsis: true },
  { title: '处理', key: 'action', width: 220 },
]

const rowSelection = computed(() => ({
  selectedRowKeys: selected.value,
  onChange: (keys: (string | number)[]) => (selected.value = keys as number[]),
  getCheckboxProps: (r: JsonImportRow) => ({ disabled: !selectable(r) }),
}))

const nodeOptions = computed(() =>
  nodes.value.map((n) => ({ value: n.id, label: n.display_name ? `${n.display_name}(${n.name})` : n.name })),
)
</script>

<template>
  <a-modal
    :open="open"
    :title="attachInboundId ? `导入出口到「${attachLabel ?? ''}」` : '从 sing-box 出站 JSON 导入'"
    width="860px"
    :confirm-loading="committing"
    ok-text="导入"
    :ok-button-props="{ disabled: !rows.length || !selected.length }"
    @update:open="(v: boolean) => emit('update:open', v)"
    @ok="commit"
  >
    <p class="pji__hint">
      粘贴一个 outbounds 数组,或带 outbounds 字段的整份配置。支持 shadowsocks / vmess / vless / trojan / hysteria2 / tuic / anytls / socks(v5) / wireguard(outbounds 与 endpoints 两种写法)。
      direct 不建外部代理,只在关联入口时变成一个直连出口。按「协议 + 地址 + 端口」或同名匹配已有的手工条目:
      匹配到就原地更新地址与认证(id 不变,已经发给用户的多出口节点凭据不变)。
      从 JSON 导入的非 Shadowsocks 线路没有分享链接,只能当出口,默认不进订阅。
    </p>
    <a-textarea
      v-model:value="content"
      :rows="8"
      class="lb-mono pji__text"
      placeholder='{"outbounds":[{"type":"socks","tag":"出口 1","server":"192.0.2.10","server_port":1080,"username":"…","password":"…"}]}'
      spellcheck="false"
    />
    <div class="pji__bar">
      <a-button :loading="previewing" @click="preview">预览</a-button>
      <a-button @click="fileInput?.click()">上传文件</a-button>
      <input ref="fileInput" type="file" accept=".json,application/json" hidden @change="onFile" />
      <span v-if="rows.length" class="pji__counts">
        <span v-for="(n, a) in counts" :key="a">{{ ACTION_LABEL[a as ImportAction] }} {{ n }}</span>
      </span>
    </div>
    <p v-if="error" class="pji__err">{{ error }}</p>

    <template v-if="rows.length">
      <a-table
        size="small"
        :columns="columns"
        :data-source="rows"
        row-key="index"
        :pagination="false"
        :scroll="{ y: 280 }"
        :row-selection="rowSelection"
      >
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'protocol'">
            {{ record.protocol ? EXTERNAL_PROTOCOL_LABEL[record.protocol as keyof typeof EXTERNAL_PROTOCOL_LABEL] : record.type }}
          </template>
          <template v-else-if="column.key === 'addr'">
            <span v-if="record.server" class="lb-mono">{{ record.server }}:{{ record.port }}</span>
            <span v-else>—</span>
          </template>
          <template v-else-if="column.key === 'action'">
            <span :class="['pji__act', `pji__act--${record.action.toLowerCase()}`]">{{ ACTION_LABEL[record.action as ImportAction] }}</span>
            <span v-if="record.match_name" class="pji__sub">
              → {{ record.match_name }}{{ record.match_by === 'name' ? '(同名)' : '' }}
            </span>
            <div v-if="record.changes.length" class="pji__sub">改动:{{ record.changes.join('、') }}</div>
            <div v-if="record.reason" class="pji__sub">{{ record.reason }}</div>
          </template>
        </template>
      </a-table>

      <div class="pji__scope">
        <span class="pji__label">可用范围</span>
        <a-radio-group v-model:value="scopeMode" size="small">
          <a-radio-button value="keep">不改</a-radio-button>
          <a-radio-button value="any">不限</a-radio-button>
          <a-radio-button value="only">仅限这些机器</a-radio-button>
        </a-radio-group>
        <a-select
          v-if="scopeMode === 'only'"
          v-model:value="scopeNodes"
          mode="multiple"
          size="small"
          class="pji__nodes"
          :options="nodeOptions"
          placeholder="选择机器"
          option-filter-prop="label"
        />
      </div>
      <p class="pji__hint">
        只在某台主机内网才连得上的 SOCKS5 要设范围:别的机器拨不到它,选它当出口会被拒绝。「不改」:新增的不限,更新的保持原范围。
      </p>
    </template>
  </a-modal>
</template>

<style scoped>
.pji__hint {
  margin: 0 0 10px;
  font-size: var(--fs-xs);
  line-height: 1.6;
  color: var(--text3);
}
.pji__text {
  font-size: var(--fs-xs);
}
.pji__bar {
  display: flex;
  align-items: center;
  gap: var(--sp-2);
  margin: 10px 0;
}
.pji__counts {
  display: flex;
  gap: var(--sp-3);
  font-size: var(--fs-xs);
  color: var(--text2);
}
.pji__err {
  margin: 0 0 10px;
  font-size: var(--fs-xs);
  color: var(--bad);
}
.pji__act {
  font-weight: 500;
}
.pji__act--create {
  color: var(--ok);
}
.pji__act--update {
  color: var(--warn);
}
.pji__act--invalid,
.pji__act--skipped,
.pji__act--duplicate {
  color: var(--text3);
}
.pji__sub {
  font-size: var(--fs-xs);
  color: var(--text3);
}
.pji__scope {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: var(--sp-2);
  margin-top: 12px;
}
.pji__label {
  font-size: var(--fs-sm);
  color: var(--text2);
}
.pji__nodes {
  min-width: 260px;
  flex: 1;
}
</style>
