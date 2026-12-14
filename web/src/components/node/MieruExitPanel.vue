<script setup lang="ts">
import { computed, ref } from 'vue'
import { api, type MieruInbound, type NextHopPreview, type Node } from '@/api/client'
import NextHopPicker, { type NextHopValue } from '@/components/topology/NextHopPicker.vue'

/**
 * 一个 Mieru 入口的出口,嵌在 Mieru 入口表单的「出口设置」Tab 里(原来是单独的「出口」弹窗)。
 *
 * **链路是三跳,中间那一跳是上游定死的:**
 *
 *   用户 ──mieru──► mita 实例 ──socks5──► 本机 sing-box 的一个 socks 入站
 *                                          └─(按入站分流)──► 落地
 *
 * mita 的出口代理只认 SOCKS5(上游枚举里只有这一个值),拨不出 VLESS 或
 * Shadowsocks —— 所以必须借道本机的 sing-box。这不是面板的设计选择,
 * 而是协议限制,界面上要说出来:不然管理员会问"为什么还要重启 sing-box"。
 *
 * **保存只写库,下发要三样、顺序不能反**:落地(写链路凭据)→ 入口机的 sing-box(回环 socks 入站与链式出站)
 * → 这个 Mieru 入口(让 mita 的出口指过去)。落地是外部代理时第一步不需要。
 * Mieru 只有单出口:多出口靠 sing-box 按认证凭据分流,mita 做不到;它也不能当多跳的起点。
 */
const props = defineProps<{
  inbound: MieruInbound
  node: Node
}>()

function hopOf(cur: MieruInbound): NextHopValue | null {
  if (!cur.chain_target_kind) return null
  if (cur.chain_target_kind === 'EXTERNAL') return { kind: 'EXTERNAL', id: cur.chain_target_external_id, endpoint_id: 0 }
  return {
    kind: cur.chain_target_kind === 'RELAY' ? 'RELAY' : 'INBOUND',
    id: cur.chain_target_kind === 'RELAY' ? cur.chain_target_relay_id : cur.chain_target_inbound_id,
    endpoint_id: cur.chain_target_addr?.endpoint_id ?? 0,
    egress_id: cur.chain_target_egress_id ?? 0,
  }
}
function hopKey(v: NextHopValue | null): string {
  return v ? `${v.kind}:${v.id}:${v.endpoint_id}:${v.egress_id ?? 0}` : ''
}

const initialHop = hopOf(props.inbound)
// 已经配过就沿用原来那个端口:换一个只会让这次下发多断一次连接。
const initialPort = props.inbound.egress_socks_port || 11081
const kind = ref<'DIRECT' | 'HOP'>(initialHop ? 'HOP' : 'DIRECT')
const choice = ref<NextHopValue | null>(initialHop)
const socksPort = ref(initialPort)
const preview = ref<NextHopPreview | null>(null)
const picker = ref<InstanceType<typeof NextHopPicker> | null>(null)

const target = computed(() => (kind.value === 'HOP' ? choice.value : null))
const changed = computed(() => {
  if (hopKey(target.value) !== hopKey(initialHop)) return true
  return !!target.value && socksPort.value !== initialPort
})

const blocked = computed(() => {
  if (kind.value === 'DIRECT') return ''
  if (!choice.value) return '请选择出口与连接地址'
  if (!preview.value) return '正在预览完整路径'
  if (preview.value.problems.length) return preview.value.problems[0]
  if (!socksPort.value) return '请填写回环端口'
  return ''
})

/** 保存之前确认框里逐条列的后果。只写库,所以写的是「之后要按什么顺序下发」。 */
function impacts(): string[] {
  if (!target.value) {
    return [
      '出口改回直连:**现在只写数据库。** 生效要下发这个 Mieru 入口(只断这一个入口的连接)。',
      '之后这个入口的流量从**这台机器自己的 IP** 出去 —— 用户看到的出口会变。',
      '落地上那份链路凭据要等落地重新下发才会真的消失。',
    ]
  }
  const pv = preview.value!
  return [
    '出口:**现在只写数据库,节点上一个字节都不动。** 生效要按下面的顺序下发:',
    `实际连接 ${pv.dial},在「${pv.auth}」认证` + (pv.transparent.length ? `(经过透明转发:${pv.transparent.join(' → ')})` : ''),
    ...pv.deploys.map((d, i) => `${i + 1}. 下发 ${d.node_name} 的 ${d.component} —— ${d.why}`),
    `${pv.deploys.length + 1}. 最后下发**这个 Mieru 入口** —— 让 mita 的出口指过去(只断这一个入口的连接)。`,
    ...pv.warnings,
  ]
}

/** 只写库。改回直连走 clear;STALE_PREVIEW 由调用方提示并让选择器重新预览。 */
async function commit(): Promise<string> {
  const t = target.value
  if (!t) {
    await api.clearMieruChain(props.inbound.id)
    return '出口已改回直连。下发这个入口之后生效'
  }
  await api.setMieruChain(props.inbound.id, {
    kind: t.kind,
    target_id: t.id,
    target_endpoint_id: t.endpoint_id,
    target_egress_id: t.egress_id ?? 0,
    socks_port: socksPort.value,
    revision: preview.value?.revision ?? '',
  })
  return '出口已保存。按顺序下发(落地 → 本机 sing-box → 这个入口)之后才会生效'
}

function reload() {
  void picker.value?.reload()
}

defineExpose({
  plan: () => ({ changed: changed.value, blocked: blocked.value }),
  impacts,
  commit,
  reload,
})
</script>

<template>
  <div class="mex">
    <a-alert type="info" show-icon banner class="mex__intro">
      <template #message>出口要经本机 sing-box 转一跳</template>
      <template #description>
        mita 的出口代理<b>只认 SOCKS5</b>,拨不出 VLESS 或 Shadowsocks。
        所以流量是:mita → 本机 sing-box 的一个回环 socks 入站 → 落地。
        这是协议限制,不是面板绕的路 —— 也因此改出口要连带下发一次 sing-box。
        Mieru 只有单出口:多出口与多跳链式要靠 sing-box 入口。
      </template>
    </a-alert>
    <a-radio-group v-model:value="kind" class="mex__kind">
      <a-radio value="DIRECT">本机直连(从 {{ node.display_name || node.name }} 自己的 IP 出去)</a-radio>
      <a-radio value="HOP">链到下一跳</a-radio>
    </a-radio-group>
    <a-form v-if="kind === 'HOP'" layout="vertical" size="small">
      <a-form-item label="出口(下一跳与连接地址)">
        <NextHopPicker ref="picker" v-model="choice" :from="`MIERU:${inbound.id}`" @preview="(p) => (preview = p)" />
        <p v-if="blocked && choice" class="mex__warn">{{ blocked }}</p>
      </a-form-item>
      <a-form-item label="回环端口(mita 与 sing-box 之间那一跳)">
        <a-input-number v-model:value="socksPort" :min="1" :max="65535" />
        <div class="mex__hint">
          它只监听 127.0.0.1,不对外。要避开这台机器上已有的端口 ——
          撞上了保存时就会拒绝,不会等到下发失败。
          <template v-if="inbound.egress_socks_port">
            <br />
            这个入口原来用的是 {{ inbound.egress_socks_port }},没有理由就别改 ——
            换一个只会让下发多断一次连接。
          </template>
        </div>
      </a-form-item>
    </a-form>
  </div>
</template>

<style scoped>
.mex__intro {
  margin-bottom: 12px;
}
.mex__kind {
  display: flex;
  flex-direction: column;
  gap: 6px;
  margin-bottom: 12px;
}
.mex__hint {
  margin-top: 4px;
  font-size: var(--fs-xs);
  line-height: 1.6;
  color: var(--text3);
}
.mex__warn {
  margin: 8px 0 0;
  font-size: var(--fs-xs);
  line-height: 1.6;
  color: var(--bad);
}
</style>
