<template>
  <Modal :title="'Папки на клиенте ' + (clientName || '')" size="picker" @close="$emit('close')">
    <div class="col">
      <div class="row wrap">
        <button class="btn sm" type="button" :disabled="!path || loading" @click="go(parentOf(path))">↑ Вверх</button>
        <div class="picker-path">{{ path || 'Разрешённые корни' }}</div>
        <button class="btn sm" type="button" :disabled="loading" @click="load(path)">Обновить</button>
      </div>
      <div v-if="roots && roots.length && path" class="row wrap">
        <span class="small muted">Корни:</span>
        <button v-for="r in roots" :key="r.path" class="btn ghost sm" type="button" :title="r.path" @click="go(r.path)">{{ r.label || r.path }}</button>
      </div>
      <div v-if="err" class="form-error">{{ err }}</div>
      <div class="picker-list">
        <div v-if="loading" class="picker-empty"><span class="spinner"></span> Загрузка…</div>
        <template v-else>
          <div v-if="!entries.length && !err" class="picker-empty">Папка пуста.</div>
          <div v-for="e in entries" :key="e.path" class="picker-item" :style="e.is_dir ? '' : 'cursor: default'" @click="e.is_dir && go(e.path)">
            <span class="icn">{{ e.is_dir ? '📁' : '📄' }}</span>
            <span style="flex: 1 1 auto; overflow: hidden; text-overflow: ellipsis; white-space: nowrap" :title="e.path">{{ e.name }}</span>
            <span v-if="!e.is_dir" class="muted small nowrap">{{ fmtBytes(e.size) }}</span>
          </div>
        </template>
      </div>
      <div class="form-hint">
        Просмотр выполняется на клиенте по живому запросу сервера <code>fs_list</code> и ограничен разрешёнными корнями клиента.
      </div>
    </div>
    <template #footer>
      <button class="btn" type="button" @click="$emit('close')">Отмена</button>
      <button class="btn primary" type="button" :disabled="!path || loading" @click="$emit('pick', path)">Выбрать эту папку</button>
    </template>
  </Modal>
</template>

<script setup>
import { ref, onMounted } from 'vue'
import { api, fmtBytes } from '../api'
import Modal from './Modal.vue'

const props = defineProps({
  clientId: { type: String, required: true },
  clientName: { type: String, default: '' },
  roots: { type: Array, default: () => [] },
  initialPath: { type: String, default: '' },
})
const emit = defineEmits(['close', 'pick'])

const path = ref('')
const entries = ref([])
const loading = ref(false)
const err = ref('')

function parentOf(p) {
  if (!p) return ''
  if (p === '/') return ''
  if (/^[A-Za-z]:\/$/.test(p)) return ''
  if (p.startsWith('//')) {
    const parts = p.slice(2).split('/').filter(Boolean)
    if (parts.length <= 2) return ''
    return '//' + parts.slice(0, -1).join('/')
  }
  const i = p.lastIndexOf('/')
  if (i < 0) return ''
  if (i === 0) return '/'
  if (i === 2 && p[1] === ':') return p.slice(0, 3)
  return p.slice(0, i)
}

async function load(p) {
  loading.value = true
  err.value = ''
  try {
    if (!p) {
      path.value = ''
      entries.value = (props.roots || []).map((r) => ({
        name: r.label && r.label !== r.path ? `${r.label} (${r.path})` : r.path,
        path: r.path,
        is_dir: true,
      }))
    } else {
      const res = await api('GET', `/api/clients/${encodeURIComponent(props.clientId)}/fs?path=${encodeURIComponent(p)}`)
      path.value = res.path || p
      entries.value = (res.entries || []).slice().sort((a, b) => {
        if (a.is_dir !== b.is_dir) return a.is_dir ? -1 : 1
        return a.name.localeCompare(b.name, undefined, { sensitivity: 'base' })
      })
    }
  } catch (e) {
    err.value = e.message
    entries.value = []
  } finally {
    loading.value = false
  }
}

function go(p) {
  load(p)
}

onMounted(() => load(props.initialPath || ''))
</script>
