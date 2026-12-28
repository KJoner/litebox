import { computed, onBeforeUnmount, onMounted, ref, shallowRef, watch, type ObjectDirective } from 'vue'
import { api, type AgentLive } from '@/api/client'

// 一页一份租约。可见性变化立即同步，正常读取仅每十秒续约一次。
export function useAgentLive(ids: () => number[], period: 1 | 3) {
  const live = shallowRef<Record<number, AgentLive>>({})
  const visible = ref(false)
  const viewer = Array.from(crypto.getRandomValues(new Uint32Array(4))).join('-')
  let timer: ReturnType<typeof setTimeout> | undefined
  let generation = 0
  let active = false
  function stop() {
    generation++
    clearTimeout(timer)
    live.value = {}
    if (active) void api.agentLive(viewer, [], period, true).catch(() => {})
    active = false
  }
  const selection = computed(() => visible.value ? ids().slice(0, 200).join(',') : '')
  watch(selection, (key) => {
    if (!key) return stop()
    const selected = key.split(',').map(Number)
    const current = ++generation
    clearTimeout(timer)
    let renewAt = 0
    async function poll() {
      const start = Date.now()
      const renew = start >= renewAt
      active = true
      try {
        const { items } = await api.agentLive(viewer, selected, period, renew)
        if (current !== generation) return
        if (renew) renewAt = start + 10000
        live.value = Object.fromEntries(items.map((v) => [v.node_id, v]))
      } catch {
        if (current !== generation) return
        live.value = {}
      }
      const delay = Object.keys(live.value).length ? period * 1000 : 10000
      timer = setTimeout(poll, Math.max(100, Math.min(delay, renewAt > start ? renewAt - start : delay) - (Date.now() - start)))
    }
    timer = setTimeout(poll, 80)
  })
  function sync() { visible.value = !document.hidden }
  function hide() { visible.value = false }
  onMounted(() => {
    sync()
    document.addEventListener('visibilitychange', sync)
    window.addEventListener('pagehide', hide)
    window.addEventListener('pageshow', sync)
  })
  onBeforeUnmount(() => {
    stop()
    document.removeEventListener('visibilitychange', sync)
    window.removeEventListener('pagehide', hide)
    window.removeEventListener('pageshow', sync)
  })
  return live
}

export function useVisibleAgents() {
  const ids = ref(new Set<number>())
  const observer = typeof IntersectionObserver === 'undefined' ? null : new IntersectionObserver((entries) => {
    for (const entry of entries) {
      const id = Number((entry.target as HTMLElement).dataset.agent)
      if (entry.isIntersecting && entry.target.isConnected) ids.value.add(id)
      else ids.value.delete(id)
    }
  })
  const vAgent: ObjectDirective<HTMLElement, number> = {
    mounted(el, { value }) {
      el.dataset.agent = String(value)
      if (observer) observer.observe(el)
      else ids.value.add(value)
    },
    unmounted(el, { value }) {
      observer?.unobserve(el)
      ids.value.delete(value)
    },
  }
  onBeforeUnmount(() => observer?.disconnect())
  return { vAgent, live: useAgentLive(() => [...ids.value], 3) }
}
