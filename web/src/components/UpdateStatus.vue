<template>
  <div v-if="client && client.update_state" class="update-status" :class="client.update_state">
    <div class="row wrap" style="gap: 6px">
      <span class="badge" :class="tone">{{ label }}</span>
      <span v-if="client.update_version" class="small soft">до версии v{{ client.update_version }}</span>
      <div class="spacer"></div>
      <span v-if="percent !== null && client.update_state === 'updating'" class="small muted">{{ percent }}%</span>
    </div>
    <template v-if="client.update_state === 'updating'">
      <div v-if="fullBar" class="progress"><div style="width: 100%"></div></div>
      <div v-else-if="percent !== null" class="progress"><div :style="{ width: percent + '%' }"></div></div>
      <div v-else class="progress indeterminate"><div></div></div>
      <div v-if="client.update_total > 0" class="small muted">{{ bytes }}</div>
    </template>
    <div v-if="client.update_error" class="ov-error" :title="client.update_error">{{ client.update_error }}</div>
  </div>
</template>

<script setup>
import { computed } from 'vue'
import { fmtBytes, UPDATE_PHASE, UPDATE_STATE, updatePercent } from '../api'

const props = defineProps({
  client: { type: Object, default: null },
})

const tone = computed(() => UPDATE_STATE[props.client?.update_state]?.tone || 'muted')
const percent = computed(() => updatePercent(props.client))
const fullBar = computed(() => ['verifying', 'restarting'].includes(props.client?.update_phase))

const label = computed(() => {
  const c = props.client
  if (!c) return ''
  if (c.update_state === 'updating') return UPDATE_PHASE[c.update_phase] || 'Обновление'
  return UPDATE_STATE[c.update_state]?.label || c.update_state
})

const bytes = computed(() => `${fmtBytes(props.client?.update_progress || 0)} из ${fmtBytes(props.client?.update_total || 0)}`)
</script>
