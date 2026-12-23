<template>
  <div class="clients-layout">
    <!-- слева: список клиентов -->
    <section class="panel">
      <div class="panel-head">
        <h3>Клиенты</h3>
        <span class="count">{{ clients.length }}</span>
        <div class="spacer"></div>
        <button class="btn primary sm" type="button" @click="openAdd">+ Добавить клиента</button>
      </div>

      <div class="enroll-panel">
        <div class="row">
          <strong class="small">Автоматическая регистрация</strong>
          <div class="spacer"></div>
          <button class="btn ghost sm" type="button" @click="gpoOpen = true">Развёртывание…</button>
        </div>
      </div>

      <div class="client-list">
        <div v-if="!clients.length" class="empty-state">
          <h3>Клиентов пока нет</h3>
          <div>Запустите клиент с параметром <code>-server</code> или добавьте клиента вручную.</div>
        </div>
        <button
          v-for="c in clients"
          :key="c.id"
          type="button"
          class="client-item"
          :class="{ active: c.id === selectedId }"
          @click="selectedId = c.id"
        >
          <div class="row">
            <span class="dot-ind" :class="c.online ? 'on' : 'off'"></span>
            <span class="name" :title="c.name">{{ c.name }}</span>
            <span v-if="!c.enabled" class="badge bad">Отключён</span>
            <span v-else-if="c.online" class="badge ok">В сети</span>
            <span v-else class="badge muted">Не в сети</span>
          </div>
          <div class="meta">
            <span>{{ c.hostname || 'хост неизвестен' }}</span>
            <span v-if="c.os">· {{ c.os }}/{{ c.arch }}</span>
          </div>
          <div class="meta">
            <span>{{ c.job_count || 0 }} {{ pluralJobs(c.job_count || 0) }}</span>
            <span>· активность {{ fmtRel(c.last_seen_at) }}</span>
          </div>
          <div v-if="c.active_run" class="small" style="color: var(--info)">
            {{ statusLabel(c.active_run.status) }} · {{ typeLabel(c.active_run.type) }} · {{ phaseLabel(c.active_run) }}
          </div>
          <div v-else-if="c.last_error" class="small" style="color: var(--bad); word-break: break-word">{{ c.last_error }}</div>
        </button>
      </div>
    </section>

    <!-- справа: выбранный клиент -->
    <section v-if="selectedClient" class="panel">
      <ClientDetail
        :client="selectedClient"
        :runs="clientRuns"
        :tick="tick"
        :refresh="refresh"
        @edit="openEdit(selectedClient)"
        @delete="askDelete(selectedClient)"
      />
    </section>
    <section v-else class="panel">
      <div class="empty-state" style="padding: 70px 20px">
        <h3>Выберите клиента</h3>
        <div>Выберите клиента слева, чтобы увидеть его задания, запуски и архивы.</div>
      </div>
    </section>

    <!-- добавление клиента -->
    <Modal v-if="addOpen" title="Добавить клиента" size="narrow" @close="addOpen = false">
      <form class="col" @submit.prevent="submitAdd">
        <label class="field">
          Имя клиента
          <input v-model="addName" type="text" placeholder="например, Бухгалтерия" autofocus />
        </label>
        <div class="form-hint">
          Создаётся запись клиента. Клиент на машине запускается только с параметром <code>-server</code>; при подключении
          сервер назначит ему идентификатор, и клиент сохранит его в <code>config.json</code>. Автоматически созданную запись
          можно переименовать или отключить.
        </div>
        <div v-if="addErr" class="form-error">{{ addErr }}</div>
      </form>
      <template #footer>
        <button class="btn" type="button" @click="addOpen = false">Отмена</button>
        <button class="btn primary" type="button" :disabled="addBusy || !addName.trim()" @click="submitAdd">
          <span v-if="addBusy" class="spinner"></span> Создать
        </button>
      </template>
    </Modal>

    <!-- редактирование клиента -->
    <Modal v-if="editOpen" title="Изменить клиента" size="narrow" @close="closeEdit">
      <div class="col">
        <label class="field">
          Имя клиента
          <input v-model="editName" type="text" />
        </label>
        <label class="field">
          Временная папка для архивов
          <input
            v-model="editTempDir"
            type="text"
            placeholder="Автоматически (несъёмный диск с наибольшим свободным местом)"
          />
          <span class="hint">
            Если не указано — клиент автоматически выбирает несъёмный диск с наибольшим свободным местом. Если путь не
            существует или папку не удаётся создать, также выполняется автопоиск.
          </span>
        </label>
        <label class="check">
          <input v-model="editEnabled" type="checkbox" />
          Включён (отключённый клиент разрывает соединение и не может подключаться и загружать архивы)
        </label>
        <div class="form-hint">ID клиента: <code>{{ editClient.id }}</code></div>
        <div v-if="editErr" class="form-error">{{ editErr }}</div>
      </div>
      <template #footer>
        <button class="btn" type="button" @click="closeEdit">Отмена</button>
        <button class="btn primary" type="button" :disabled="editBusy || !editName.trim()" @click="submitEdit">
          <span v-if="editBusy" class="spinner"></span> Сохранить
        </button>
      </template>
    </Modal>

    <!-- подтверждение удаления -->
    <Modal v-if="deleteClient" title="Удалить клиента" size="narrow" @close="deleteClient = null">
      <div class="col">
        <div>
          Удалить клиента <strong>{{ deleteClient.name }}</strong> вместе со всеми его заданиями, запусками, архивами и индексом
          восстановления?
        </div>
        <div class="form-error">Файлы архивов на сервере будут удалены. Это действие нельзя отменить.</div>
        <div v-if="deleteErr" class="form-error">{{ deleteErr }}</div>
      </div>
      <template #footer>
        <button class="btn" type="button" @click="deleteClient = null">Отмена</button>
        <button class="btn danger" type="button" :disabled="deleteBusy" @click="submitDelete">
          <span v-if="deleteBusy" class="spinner"></span> Удалить клиента
        </button>
      </template>
    </Modal>

    <!-- развёртывание через групповые политики -->
    <Modal v-if="gpoOpen" title="Развёртывание клиентов через групповые политики" size="wide" @close="gpoOpen = false">
      <div class="col" style="gap: 14px">
        <div class="form-hint">
          Клиентам не нужна индивидуальная настройка: достаточно адреса сервера. При первом подключении сервер сам регистрирует
          машину и назначает клиенту ID, а клиент сохраняет его в локальном <code>config.json</code>. Ненужных клиентов можно
          отключить в списке клиентов.
        </div>
        <label class="field">
          Адрес сервера, доступный с клиентских машин (хост:порт шлюза агентов)
          <input v-model="advertisedAddr" type="text" placeholder="192.168.1.10:9443" @change="saveAdvertised" />
          <span class="hint">По умолчанию используется хост этой страницы и порт шлюза агентов сервера ({{ overview?.agent_port || '9443' }}). Измените адрес, если страница открыта через localhost.</span>
        </label>
        <div>
          <div class="form-hint" style="margin-bottom: 5px">Запуск при старте компьютера (сценарий запуска GPO или планировщик заданий):</div>
          <div class="cmd-box">remote-backup-client.exe -server {{ effectiveAddr }}</div>
          <div class="row" style="margin-top: 6px">
            <button class="btn sm" type="button" @click="copy(gpoCommand, 'Команда развёртывания скопирована')">Копировать команду</button>
            <button class="btn sm" type="button" @click="copy(gpoScript, 'Сценарий запуска скопирован')">Копировать сценарий запуска</button>
          </div>
        </div>
        <div>
          <div class="form-hint" style="margin-bottom: 5px">Пример сценария запуска GPO (<code>deploy-client.cmd</code>):</div>
          <div class="cmd-box">{{ gpoScript }}</div>
        </div>
        <div class="form-hint">
          Рабочий каталог по умолчанию: <code>%ProgramData%\RemoteBackup\Client</code> в Windows,
          <code>/var/lib/remote-backup-client</code> в Linux (переопределяется параметром <code>-workdir</code> или переменной
          <code>RB_CLIENT_WORKDIR</code>). Временную папку для архивов можно указать в настройках клиента («Изменить»);
          если она не задана или недоступна, клиент автоматически создаёт архивы в папке <code>RemoteBackupTemp</code> на
          несъёмном диске с наибольшим свободным местом (в Linux — на самом свободном локальном разделе; локальное
          переопределение — параметр <code>-tempdir</code> или переменная <code>RB_CLIENT_TEMPDIR</code>). Разрешённые для
          просмотра корни по умолчанию — все диски / <code>/</code>; их можно ограничить параметром <code>-roots</code> или
          переменной <code>RB_CLIENT_ROOTS</code>.
        </div>
      </div>
      <template #footer>
        <button class="btn primary" type="button" @click="gpoOpen = false">Закрыть</button>
      </template>
    </Modal>
  </div>
</template>

<script setup>
import { ref, computed, watch, onMounted } from 'vue'
import { api, fmtRel, RUN_STATUS, PHASE, copyText, sortClientsByName } from '../api'
import { toast } from '../toast'
import Modal from './Modal.vue'
import ClientDetail from './ClientDetail.vue'

const props = defineProps({
  overview: { type: Object, default: null },
  tick: { type: Number, default: 0 },
  refresh: { type: Function, required: true },
  selectedClientId: { type: String, default: null },
})
const emit = defineEmits(['update:selectedClientId'])

const selectedId = computed({
  get: () => props.selectedClientId,
  set: (v) => emit('update:selectedClientId', v),
})
const clientRuns = ref([])

const clients = computed(() => sortClientsByName(props.overview?.clients || []))
const selectedClient = computed(() => clients.value.find((c) => c.id === selectedId.value) || null)

watch(
  clients,
  (list) => {
    if (selectedId.value && !list.some((c) => c.id === selectedId.value)) {
      selectedId.value = null
    }
    if (!selectedId.value && list.length) {
      selectedId.value = list[0].id
    }
  },
  { immediate: true },
)

// Загружаем полную историю запусков выбранного клиента; обновляется по событиям SSE.
let runsTimer = null
let runsSeq = 0
async function loadRuns() {
  const id = selectedId.value
  if (!id) {
    clientRuns.value = []
    return
  }
  const seq = ++runsSeq
  try {
    const data = await api('GET', `/api/clients/${encodeURIComponent(id)}`)
    if (seq === runsSeq && selectedId.value === id) {
      clientRuns.value = data.runs || []
    }
  } catch (e) {
    // не критично
  }
}
function scheduleRuns(delay = 200) {
  clearTimeout(runsTimer)
  runsTimer = setTimeout(loadRuns, delay)
}
watch(selectedId, () => {
  clientRuns.value = []
  scheduleRuns(0)
})
watch(
  () => props.tick,
  () => scheduleRuns(350),
)
onMounted(() => scheduleRuns(0))

function statusLabel(s) {
  return RUN_STATUS[s]?.label || s
}
function typeLabel(t) {
  if (!t) return 'запуск'
  return t === 'full' ? 'полный' : t === 'diff' ? 'дифференциальный' : t
}
function phaseLabel(run) {
  if (!run) return ''
  return PHASE[run.phase] || run.phase || 'запуск'
}
function pluralJobs(n) {
  const m10 = n % 10
  const m100 = n % 100
  if (m10 === 1 && m100 !== 11) return 'задание'
  if (m10 >= 2 && m10 <= 4 && (m100 < 12 || m100 > 14)) return 'задания'
  return 'заданий'
}

async function copy(text, msg) {
  if (!text) return
  const ok = await copyText(text)
  toast(ok ? msg : 'Не удалось скопировать в буфер обмена', ok ? 'ok' : 'bad', 2500)
}

// ---------- добавление / изменение / удаление ----------
const addOpen = ref(false)
const addName = ref('')
const addBusy = ref(false)
const addErr = ref('')

function openAdd() {
  addName.value = ''
  addErr.value = ''
  addOpen.value = true
}
async function submitAdd() {
  if (addBusy.value || !addName.value.trim()) return
  addBusy.value = true
  addErr.value = ''
  try {
    const res = await api('POST', '/api/clients', { name: addName.value.trim() })
    addOpen.value = false
    selectedId.value = res.client.id
    toast(`Клиент «${res.client.name}» создан`, 'ok', 2500)
    await props.refresh()
    scheduleRuns(50)
  } catch (e) {
    addErr.value = e.message
  } finally {
    addBusy.value = false
  }
}

const editOpen = ref(false)
const editClient = ref(null)
const editName = ref('')
const editTempDir = ref('')
const editEnabled = ref(true)
const editBusy = ref(false)
const editErr = ref('')
// Номер сессии редактирования: запоздавший ответ сохранения от уже закрытого
// или переоткрытого окна не должен менять его состояние.
let editSession = 0

function openEdit(c) {
  if (!c) return
  editSession++
  editClient.value = c
  editName.value = c.name
  editTempDir.value = c.temp_dir || ''
  editEnabled.value = c.enabled
  editErr.value = ''
  editBusy.value = false
  editOpen.value = true
}
function closeEdit() {
  editSession++
  editOpen.value = false
  editClient.value = null
  editErr.value = ''
  editBusy.value = false
}
async function submitEdit() {
  if (editBusy.value || !editClient.value || !editName.value.trim()) return
  const session = editSession
  const id = editClient.value.id
  editBusy.value = true
  editErr.value = ''
  try {
    await api('PUT', `/api/clients/${encodeURIComponent(id)}`, {
      name: editName.value.trim(),
      enabled: editEnabled.value,
      temp_dir: editTempDir.value.trim(),
    })
    if (session !== editSession) return
    closeEdit()
    toast('Клиент обновлён', 'ok', 2500)
    await props.refresh()
  } catch (e) {
    if (session === editSession) editErr.value = e.message
  } finally {
    if (session === editSession) editBusy.value = false
  }
}

const deleteClient = ref(null)
const deleteBusy = ref(false)
const deleteErr = ref('')
function askDelete(c) {
  if (!c) return
  deleteClient.value = c
  deleteErr.value = ''
}
async function submitDelete() {
  if (deleteBusy.value) return
  deleteBusy.value = true
  deleteErr.value = ''
  try {
    const id = deleteClient.value.id
    await api('DELETE', `/api/clients/${encodeURIComponent(id)}`)
    deleteClient.value = null
    if (selectedId.value === id) selectedId.value = null
    toast('Клиент удалён', 'ok', 2500)
    await props.refresh()
  } catch (e) {
    deleteErr.value = e.message
  } finally {
    deleteBusy.value = false
  }
}

// ---------- развёртывание / GPO ----------
const gpoOpen = ref(false)
const advertisedAddr = ref('')
const effectiveAddr = computed(() => {
  if (advertisedAddr.value.trim()) return advertisedAddr.value.trim()
  const host = window.location.hostname || 'server'
  const port = props.overview?.agent_port || '9443'
  return `${host}:${port}`
})
function loadAdvertised() {
  try {
    advertisedAddr.value = localStorage.getItem('rb_advertised_addr') || ''
  } catch (e) {}
}
function saveAdvertised() {
  try {
    localStorage.setItem('rb_advertised_addr', advertisedAddr.value.trim())
  } catch (e) {}
}
loadAdvertised()
const gpoCommand = computed(() => `remote-backup-client.exe -server ${effectiveAddr.value}`)
const gpoScript = computed(
  () =>
    `@echo off\r\nrem Сценарий запуска клиента Remote Backup (развёртывание через GPO)\r\n` +
    `start "" /b "C:\\Program Files\\RemoteBackup\\remote-backup-client.exe" -server ${effectiveAddr.value}\r\n`,
)
</script>
