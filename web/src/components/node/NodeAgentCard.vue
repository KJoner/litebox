<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import { message } from 'ant-design-vue'
import { api, ApiError, type Node, type AgentLive } from '@/api/client'
import { lbDangerConfirm } from '@/components/lb'
import { formatUTCTime, formatBytes } from '@/utils/format'

/**
 * 可选节点 Agent(VNext AGENT01–06)。这一版只做状态采集:节点主动 HTTPS 推给主控,
 * 握手之后资源采样由它写,SSH 那一路对这台机器让路;它不碰代理配置,不执行任何命令。
 * 默认不装;可见内存不足 96 MiB 的机器上不装。卸载只移除 Agent 本身,回到 SSH。
 */
const props = defineProps<{ node: Node; live?: AgentLive }>()

type AgentInfo = Awaited<ReturnType<typeof api.nodeAgent>>
const info = ref<AgentInfo | null>(null)
const loadError = ref('')
const busy = ref('')
const lastSteps = ref<string[]>([])
const lastNote = ref('')

const memory = computed(() => {
  const total = props.node.mem_total_mb ?? 0
  return Math.min(total, props.node.mem_limit_mb || total)
})
const tooSmall = computed(() => memory.value > 0 && memory.value < (info.value?.min_memory_mb ?? 96))
watch(() => !!props.live, () => void load())
const installed = computed(() => !!info.value?.installed)

async function load() {
  loadError.value = ''
  try {
    info.value = await api.nodeAgent(props.node.id)
  } catch (e) {
    loadError.value = e instanceof ApiError ? e.message : '读不到 Agent 状态'
  }
}
onMounted(load)
watch(() => props.node.id, load)

function install() {
  lbDangerConfirm({
    title: `在 ${props.node.name} 上启用 Agent?`,
    okText: '安装并启用',
    okType: 'primary',
    impacts: [
      '上传一个约 6 MB 的静态二进制,装成服务(systemd 带 48 MB 内存上限 / OpenRC 由 supervise-daemon 看着)',
      '它只做状态采集,由节点主动连主控的「订阅站点根」地址上报;不监听端口,不碰 sing-box 与它的配置',
      '收到第一次上报之后,这台机器的资源采样改由它写;上报超时,SSH 自动接手',
      '不重启任何代理服务、不断开任何连接;随时可以卸载回 SSH',
    ],
    onOk: () => {
      void run('正在安装 Agent', async () => {
        const r = await api.installNodeAgent(props.node.id)
        lastSteps.value = r.result?.steps ?? []
        lastNote.value = r.result?.note ?? ''
        if (r.error) message.error(r.error)
        else message.success(r.result.state === 'ACTIVE' ? 'Agent 已启用,资源采集改由它写' : 'Agent 已装上,还没收到它的上报')
      })
    },
  })
}

function uninstall() {
  lbDangerConfirm({
    title: `卸载 ${props.node.name} 上的 Agent?`,
    okText: '卸载',
    impacts: ['令牌先作废,资源采集立刻回到 SSH', '只删除 Agent 本身(服务定义、二进制、配置、本地队列),不动 sing-box 与它的配置'],
    onOk: () => {
      void run('正在卸载 Agent', async () => {
        const r = await api.uninstallNodeAgent(props.node.id)
        lastSteps.value = r.steps ?? []
        lastNote.value = ''
        if (r.error) message.error(r.error)
        else message.success('已卸载,资源采集回到 SSH')
      })
    },
  })
}

async function run(label: string, fn: () => Promise<void>) {
  busy.value = label
  try {
    await fn()
  } catch (e) {
    message.error(e instanceof ApiError ? e.message : '操作失败')
  } finally {
    busy.value = ''
    await load()
  }
}
</script>

<template>
  <!-- 只渲染卡片正文:卡片的外框与标题在 NodeDetailView 里(那里的 scoped 样式管不到子组件内部)。 -->
  <div class="ag">
    <div v-if="loadError" class="ag__note">{{ loadError }}</div>
    <template v-else-if="info">
      <div class="ag__note">资源采集现在由 <b>{{ info.metrics_writer === 'AGENT' ? 'Agent' : 'SSH' }}</b> 写</div>
      <div v-if="installed" class="ag__facts">
        <div><span>状态</span><b>{{ live || info.metrics_writer === 'AGENT' ? '在上报' : info.status.state === 'ACTIVE' ? '上报超时' : '等待上报' }}</b></div>
        <div><span>版本</span><b class="lb-mono">{{ info.status.version || '—' }}</b></div>
        <div><span>最后上报</span><b>{{ live ? formatUTCTime(live.seen) : info.status.last_seen_at ? formatUTCTime(info.status.last_seen_at) : '—' }}</b></div>
        <div><span>Agent 常驻内存</span><b class="lb-mono">{{ (live?.frame.r ?? info.status.rss_kb) ? `${((live?.frame.r ?? info.status.rss_kb) / 1024).toFixed(1)} MiB` : '—' }}</b></div>
        <template v-if="live">
          <div><span>动态上报</span><b>每 {{ live.frame.p }} 秒</b></div>
          <div><span>运行环境</span><b>{{ live.info.virtual }} · {{ live.info.cores }} 核</b></div>
          <div><span>系统</span><b>{{ live.info.os || '未知' }}</b></div>
          <div><span>处理器</span><b>{{ live.info.cpu }}</b></div>
          <div v-if="live.observed_ip"><span>主控看到的来源地址</span><b>{{ live.observed_ip }}</b></div>
          <div><span>CPU</span><b>{{ live.sample.cpu_percent }}%</b></div>
          <div><span>内存</span><b>{{ formatBytes(live.sample.mem_used_kb * 1024) }} / {{ formatBytes(live.sample.mem_total_kb * 1024) }}</b></div>
          <div><span>Swap 已用</span><b>{{ formatBytes((live.frame.z ?? 0) * 1024) }}</b></div>
          <div><span>TCP / UDP 套接字</span><b>{{ live.frame.tcp }} / {{ live.frame.udp }}</b></div>
          <div><span>下行 / 上行</span><b>{{ formatBytes(live.sample.net_rx_bps) }}/s · {{ formatBytes(live.sample.net_tx_bps) }}/s</b></div>
          <div><span>区间峰值 ↓ / ↑</span><b>{{ formatBytes(live.frame.h ?? 0) }}/s · {{ formatBytes(live.frame.j ?? 0) }}/s</b></div>
          <div><span>{{ live.info.network }} 累计 ↓ / ↑</span><b>{{ formatBytes(live.frame.x) }} / {{ formatBytes(live.frame.y) }}</b></div>
        </template>
        <div v-if="info.status.dropped_total"><span>丢弃 / 不可信样本</span><b>{{ info.status.dropped_total }}</b></div>
      </div>
      <div v-else class="ag__note">
        没有启用。<template v-if="tooSmall">这台机器可见内存 {{ memory }} MiB，低于 {{ info.min_memory_mb }} MiB,不装 Agent。</template>
      </div>
      <div v-if="(live?.frame.err ?? 0) & 16" class="ag__note">磁盘显示挂载点容量，容器配额未核实。</div>
      <div v-if="(live?.frame.err ?? 0) & ~16" class="ag__warn">部分指标不可用或已降级（标记 {{ live?.frame.err }}）</div>
      <div v-if="info.status.last_error && installed" class="ag__warn">{{ info.status.last_error }}</div>
      <div v-if="lastNote && !live && info.status.state === 'PENDING'" class="ag__warn">{{ lastNote }}</div>
      <ul v-if="lastSteps.length" class="ag__steps">
        <li v-for="s in lastSteps" :key="s">{{ s }}</li>
      </ul>
      <div class="ag__ops">
        <a-button v-if="!installed" size="small" :disabled="tooSmall || !!busy" :loading="!!busy" @click="install">启用 Agent</a-button>
        <a-button v-else size="small" :disabled="!!busy" :loading="!!busy" @click="uninstall">卸载 Agent</a-button>
        <span v-if="busy" class="ag__note">{{ busy }}…</span>
      </div>
    </template>
  </div>
</template>

<style scoped>
.ag__note {
  font-size: var(--fs-xs);
  color: var(--text2);
}
.ag__facts {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(160px, 1fr));
  gap: var(--sp-2);
  font-size: var(--fs-xs);
  overflow-wrap: anywhere;
}
.ag__facts span {
  display: block;
  color: var(--text2);
}
.ag__warn {
  margin-top: var(--sp-2);
  color: var(--warn);
  font-size: var(--fs-xs);
}
.ag__steps {
  margin: var(--sp-2) 0 0;
  padding-left: 18px;
  font-size: var(--fs-xs);
  color: var(--text2);
}
.ag__ops {
  margin-top: var(--sp-2);
  display: flex;
  gap: var(--sp-2);
  align-items: center;
}
</style>
