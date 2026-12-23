<template>
  <div class="col" style="gap: 5px">
    <div class="progress" :class="{ indeterminate }">
      <div :style="pct !== null ? { width: pct + '%' } : {}"></div>
    </div>
    <div class="row wrap small muted">
      <span>{{ text }}</span>
      <span v-if="pct !== null" style="margin-left: auto">{{ pct }}%</span>
      <code v-if="run.upload_id" :style="pct === null ? 'margin-left:auto' : ''">загрузка {{ run.upload_id }}</code>
    </div>
  </div>
</template>

<script setup>
import { computed } from 'vue'
import { fmtBytes, progressPercent } from '../api'

const props = defineProps({
  run: { type: Object, required: true },
})

const pr = computed(() => props.run.progress || {})
const pct = computed(() => {
  const p = pr.value
  if (props.run.phase === 'archiving') {
    if ((p.archive_percent || 0) >= 100) {
      return Math.min(100, p.archive_hash_percent || 0)
    }
    return p.archive_percent > 0 ? Math.min(100, p.archive_percent) : null
  }
  if (props.run.phase === 'archive_ready' || props.run.phase === 'uploaded') return 100
  return progressPercent(p)
})
const terminal = computed(() => props.run.status === 'published' || props.run.status === 'failed' || props.run.status === 'empty')
const indeterminate = computed(() => !terminal.value && pct.value === null)

const text = computed(() => {
  const p = pr.value
  const run = props.run
  switch (run.phase) {
    case 'scanning':
      return (p.files_total ? `${p.files_scanned || 0} / ${p.files_total} файлов` : `${p.files_scanned || 0} файлов`) + (p.bytes_scanned ? ` · ${fmtBytes(p.bytes_scanned)}` : '')
    case 'archiving': {
      if ((p.archive_percent || 0) >= 100) {
        return `Проверка архива (SHA-256): ${p.archive_hash_percent || 0}%`
      }
      const parts = []
      if (p.bytes_archived) parts.push(`Архив: ${fmtBytes(p.bytes_archived)}`)
      if (p.archive_percent) parts.push(`${p.archive_percent}%`)
      return parts.join(' · ') || 'Архивирование файлов'
    }
    case 'archive_ready':
      return 'Архив готов, ожидает команды сервера на загрузку или её продолжение'
    case 'uploading':
      return `${fmtBytes(p.upload_bytes || 0)} / ${fmtBytes(p.upload_total || 0)}`
    case 'uploaded':
      return 'Архив получен, сервер проверяет целостность'
    case 'empty':
      return 'Изменённых файлов нет'
    case 'error':
      return run.error || 'Клиент сообщил об ошибке'
    default:
      if (run.status === 'queued') return 'В очереди, ожидает отправки клиенту'
      if (run.status === 'dispatched') return 'Отправлен, ожидает ответа клиента'
      if (run.status === 'verifying') return 'Проверка архива и публикация'
      if (run.status === 'published') return 'Опубликован'
      return 'Выполняется…'
  }
})
</script>
