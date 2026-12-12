<script setup lang="ts">
import { computed } from 'vue'

/**
 * 入口流量倍率。v-model 是百分比整数(100 = 1×,10 = 0.1×),与后端 traffic_rate_pct 同一个单位 ——
 * 不经浮点存取,输入框里的倍数只是显示形式。范围 0× ~ 100×,最小单位 0.01×。
 */
const props = defineProps<{ value: number; disabled?: boolean }>()
const emit = defineEmits<{ 'update:value': [number] }>()

const presets = [10, 50, 100, 200, 300, 500, 1000]

function label(pct: number) {
  return `${pct / 100}×`
}

const multiple = computed(() => props.value / 100)

function onInput(v: number | string | null) {
  const n = typeof v === 'string' ? Number(v) : v
  if (n === null || !Number.isFinite(n)) return
  emit('update:value', Math.min(10000, Math.max(0, Math.round(n * 100))))
}
</script>

<template>
  <div class="tri">
    <div class="tri__presets" role="group" aria-label="常用倍率">
      <button
        v-for="p in presets"
        :key="p"
        type="button"
        class="tri__chip"
        :class="{ 'tri__chip--on': value === p }"
        :disabled="disabled"
        :aria-pressed="value === p"
        @click="emit('update:value', p)"
      >
        {{ label(p) }}
      </button>
    </div>
    <a-input-number
      :value="multiple"
      :min="0"
      :max="100"
      :step="0.1"
      :precision="2"
      :disabled="disabled"
      class="tri__input"
      addon-after="×"
      aria-label="流量倍率"
      @update:value="onInput"
    />
  </div>
</template>

<style scoped>
.tri {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--sp-2);
}
.tri__presets {
  display: flex;
  flex-wrap: wrap;
  gap: var(--sp-1);
}
.tri__chip {
  min-width: 44px;
  padding: 2px var(--sp-2);
  border: 1px solid var(--sep);
  border-radius: var(--r-sm);
  background: var(--surface);
  color: var(--text2);
  font-size: var(--fs-sm);
  font-variant-numeric: tabular-nums;
  cursor: pointer;
}
.tri__chip:hover:not(:disabled) {
  border-color: var(--brand);
  color: var(--text);
}
.tri__chip--on {
  border-color: var(--brand-border);
  background: var(--brand-bg);
  color: var(--brand);
}
.tri__chip:disabled {
  cursor: not-allowed;
  opacity: 0.5;
}
.tri__input {
  width: 128px;
}
</style>
