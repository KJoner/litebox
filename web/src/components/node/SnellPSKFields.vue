<script setup lang="ts">
import { InputPassword, Select } from 'ant-design-vue'
import type { SnellPSKOptions } from '../../api/client'

defineProps<{ modelValue: SnellPSKOptions }>()
const emit = defineEmits<{ 'update:modelValue': [options: SnellPSKOptions] }>()
const choices = [
  { value: 'ascii', label: 'Lucky PSK · ASCII（默认）' },
  { value: 'popcount', label: 'Lucky PSK · Popcount' },
  { value: 'random', label: '普通随机' },
  { value: 'custom', label: '手动输入' },
]
</script>

<template>
  <div class="snell-psk">
    <Select
      aria-label="PSK 策略"
      :value="modelValue.snell_psk_profile"
      :options="choices"
      @change="v => emit('update:modelValue', { snell_psk_profile: v as SnellPSKOptions['snell_psk_profile'] })"
    />
    <template v-if="modelValue.snell_psk_profile === 'custom'">
      <InputPassword
        aria-label="手动输入 PSK"
        autocomplete="new-password"
        :value="modelValue.snell_psk"
        placeholder="12 至 255 位字母、数字、下划线或短横线"
        @update:value="v => emit('update:modelValue', { snell_psk_profile: 'custom', snell_psk: v })"
      />
      <span>所有获授权的用户都能在订阅中看到 PSK。请勿复用其他密码。</span>
    </template>
    <span v-else-if="modelValue.snell_psk_profile === 'random'">直接生成 43 位随机 PSK。</span>
    <span v-else>主控筛选 48 位随机 PSK，仅影响入口整形，用户凭据保持不变。</span>
  </div>
</template>

<style scoped>
.snell-psk {
  display: grid;
  gap: 6px;
  max-width: 400px;
  color: var(--text2);
  font-size: var(--fs-xs);
  line-height: 1.6;
}
</style>
