<template>
  <div class="restore-page">
    <div class="restore-toolbar">
      <label class="field" style="min-width: 220px">
        Клиент
        <select v-model="clientId">
          <option v-if="!clients.length" :value="null">Нет клиентов</option>
          <option v-for="c in clients" :key="c.id" :value="c.id">{{ c.name }}{{ c.online ? '' : ' (не в сети)' }}</option>
        </select>
      </label>
      <form class="search-box" style="align-self: flex-end" @submit.prevent="doSearch">
        <input v-model="searchQuery" type="search" placeholder="Поиск по имени файла или пути (включая удалённые файлы, сохранённые в архивах)…" />
        <button class="btn primary" type="submit" :disabled="searching || !clientId || !searchQuery.trim()">
          <span v-if="searching" class="spinner"></span> Найти
        </button>
        <button v-if="searchDone || searchQuery" class="btn ghost" type="button" @click="clearSearch">Сбросить</button>
      </form>
    </div>

    <div class="restore-layout">
      <!-- слева: дерево и результаты поиска -->
      <section class="panel">
        <div class="panel-head">
          <h3>Дерево архивов</h3>
          <span class="count">{{ totalRoots }}</span>
          <div class="spacer"></div>
          <span v-if="selectedClient" class="muted small">{{ selectedClient.name }} · единое дерево по всем заданиям и сохранённым архивам</span>
          <button
            class="btn ghost sm"
            type="button"
            :disabled="!clientId || rootLoading || refreshing"
            :title="refreshing ? 'Обновление…' : 'Обновить дерево, раскрытые папки и версии'"
            @click="refreshAll"
          >
            <span v-if="refreshing" class="spinner"></span>
            <template v-else>⟳</template>
          </button>
        </div>

        <div v-if="searchDone" class="panel-body" style="padding-bottom: 8px">
          <div class="row" style="margin-bottom: 6px">
            <strong class="small">Результаты поиска</strong>
            <span class="count">{{ searchResults.length }}</span>
            <span class="muted small">{{ searchTruncated ? '(не более 200)' : '' }}</span>
          </div>
          <div v-if="!searchResults.length" class="form-hint">По запросу «{{ lastSearch }}» ничего не найдено.</div>
          <div v-else class="search-results">
            <button v-for="r in searchResults" :key="r.key" type="button" class="search-item" @click="openSearchResult(r)">
              <div class="row wrap">
                <strong>{{ r.name }}</strong>
                <span class="badge" :class="r.versions > 1 ? 'accent' : 'muted'">{{ r.versions }} {{ pluralVersions(r.versions) }}</span>
                <span v-for="j in r.jobs" :key="j" class="badge muted">{{ j }}</span>
                <span class="muted small" style="margin-left: auto">последняя {{ fmtTime(r.latest_at) }}</span>
              </div>
              <div class="p">{{ r.path }}</div>
            </button>
          </div>
        </div>

        <div class="tree">
          <div v-if="!clients.length" class="tree-empty">Клиенты не зарегистрированы. Добавьте клиента и опубликуйте первую резервную копию, чтобы просматривать дерево восстановления.</div>
          <div v-else-if="rootLoading && !rootNodes.length" class="tree-empty"><span class="spinner"></span> Загрузка дерева…</div>
          <div v-else-if="rootError" class="tree-empty">
            <div class="form-error" style="display:inline-block">{{ rootError }}</div>
            <div style="margin-top: 8px"><button class="btn sm" type="button" @click="reloadTree">Повторить</button></div>
          </div>
          <div v-else-if="!rootNodes.length" class="tree-empty">
            Для этого клиента ещё нет проиндексированных копий. Дерево показывает файлы из опубликованных архивов (включая файлы, удалённые из
            источника, но всё ещё сохранённые в хранимой цепочке полный/diff).
          </div>
          <template v-else>
            <TreeItem v-for="n in rootNodes" :key="n.key" :node="n" :ctx="ctx" @select="selectFile" />
          </template>
        </div>
      </section>

      <!-- справа: версии -->
      <section class="panel restore-versions-panel">
        <div class="panel-head">
          <h3>{{ selectedDir ? 'Папка' : selectedFile ? 'Версии файла' : 'Версии и скачивание' }}</h3>
          <div class="spacer"></div>
          <span v-if="selectedFile" class="badge muted">{{ versions.length }} {{ pluralVersions(versions.length) }}</span>
        </div>
        <div class="panel-body">
          <div v-if="!selectedFile && !selectedDir" class="empty-state" style="padding: 30px 12px">
            <h3>Выберите файл или папку</h3>
            <div>Раскройте папки в дереве и нажмите на файл — или воспользуйтесь поиском, — чтобы увидеть все сохранённые версии с датой резервной копии, заданием и архивом, скачать их или восстановить на клиент. Нажмите на папку, чтобы восстановить всё её содержимое.</div>
          </div>
          <div v-else-if="selectedDir" class="versions-panel">
            <div>
              <div class="mono" style="word-break: break-all; font-size: 13px">{{ selectedDir.path }}</div>
              <div class="muted small">{{ selectedDir.key }}</div>
            </div>
            <div class="col" style="gap: 10px">
              <div class="form-hint">
                Восстановление папки вернёт на компьютер клиента последние сохранённые версии всех файлов этой папки и вложенных папок.
                Рядом с исходной папкой будет создана новая папка с датой в начале имени (при совпадении имени добавляется числовой суффикс);
                если исходной родительской папки больше нет, восстановление не выполняется.
              </div>
              <div class="row">
                <button class="btn primary" type="button" :disabled="isFolderRestoring" @click="startRestoreFolder">
                  <span v-if="isFolderRestoring" class="spinner"></span>
                  {{ isFolderRestoring ? 'Восстановление…' : 'Восстановить папку' }}
                </button>
              </div>
            </div>
          </div>
          <div v-else class="versions-panel">
            <div>
              <div class="mono" style="word-break: break-all; font-size: 13px">{{ versionsPath || selectedFile.path }}</div>
              <div class="muted small">{{ selectedFile.key }}</div>
            </div>

            <div v-if="versionsLoading" class="muted"><span class="spinner"></span> Загрузка версий…</div>
            <div v-else-if="versionsError" class="form-error">{{ versionsError }}</div>
            <div v-else-if="!versions.length" class="form-hint">Сохранённых версий для этого файла нет. Возможно, они были удалены при ротации архивов.</div>
            <div v-else class="col" style="gap: 10px">
              <div v-for="v in versions" :key="v.version_id" class="version-item">
                <div class="v-top">
                  <span class="badge" :class="v.archive_type === 'full' ? 'full' : 'diff'">{{ v.archive_type === 'full' ? 'Полный архив' : 'Дифференциальный архив' }}</span>
                  <span class="v-date">{{ fmtTime(v.archive_at) }}</span>
                  <span class="muted small">{{ fmtRel(v.archive_at) }}</span>
                  <span class="badge accent" title="Задание, создавшее эту версию">{{ v.job_name }}</span>
                  <div class="spacer"></div>
                  <button
                    class="btn sm"
                    type="button"
                    :disabled="isRestoring(v) || isDownloading(v)"
                    :title="restoreTitle(v)"
                    @click="startRestore(v)"
                  >
                    <span v-if="isRestoring(v)" class="spinner"></span>
                    {{ restoreLabel(v) }}
                  </button>
                  <button
                    class="btn sm primary"
                    type="button"
                    :disabled="isDownloading(v)"
                    :title="downloadTitle(v)"
                    @click="startDownload(v)"
                  >
                    <span v-if="isDownloading(v)" class="spinner"></span>
                    {{ downloadLabel(v) }}
                  </button>
                </div>
                <div class="v-meta">
                  <span>Размер файла: {{ fmtBytes(v.size) }}</span>
                  <span>Изменён: {{ fmtTime(Math.round(v.mtime_ns / 1e6)) }}</span>
                  <span>Архив: {{ fmtBytes(v.archive_size) }}</span>
                  <span v-if="v.archive_type === 'diff'">Базовый полный: <code :title="v.base_archive_id">{{ (v.base_archive_id || '').slice(0, 16) }}</code></span>
                  <span>Версия №{{ v.version_id }}</span>
                </div>
                <div class="v-meta">
                  <span>Задание: {{ v.job_name }} <span class="muted">({{ v.job_id }})</span></span>
                  <span>Архив: <code>{{ v.archive_id }}</code></span>
                  <span title="SHA-256 содержимого файла">SHA-256: <code>{{ v.sha256 }}</code></span>
                </div>
              </div>
              <div class="form-hint">
                Файлы скачиваются потоково из сохранённого на сервере архива по записи индекса (путь из браузера никогда не принимается).
                Кнопка «Восстановить» возвращает выбранную версию на компьютер клиента в исходную папку под именем с датой файла
                (отсутствующая папка создаётся, файлу возвращаются сохранённые дата и время).
              </div>
            </div>
          </div>
        </div>
      </section>
    </div>
  </div>
</template>

<script setup>
import { ref, reactive, computed, watch, onMounted, onBeforeUnmount } from 'vue'
import { api, fmtBytes, fmtTime, fmtRel } from '../api'
import { toast } from '../toast'
import TreeItem from './TreeItem.vue'

const props = defineProps({
  overview: { type: Object, default: null },
  selectedClientId: { type: String, default: null },
})
const emit = defineEmits(['update:selectedClientId'])

const clients = computed(() => props.overview?.clients || [])
const clientId = ref(props.selectedClientId || null)
const selectedClient = computed(() => clients.value.find((c) => c.id === clientId.value) || null)

function pluralVersions(n) {
  const m10 = n % 10
  const m100 = n % 100
  if (m10 === 1 && m100 !== 11) return 'версия'
  if (m10 >= 2 && m10 <= 4 && (m100 < 12 || m100 > 14)) return 'версии'
  return 'версий'
}

const rootNodes = ref([])
const rootLoading = ref(false)
const rootError = ref('')
const refreshing = ref(false)
const totalRoots = computed(() => rootNodes.value.length)

const ctx = reactive({
  children: {},
  expanded: {},
  loading: {},
  selectedKey: '',
  loadChildren: async () => {},
})

const selectedFile = ref(null)
const selectedDir = ref(null)
const versions = ref([])
const versionsPath = ref('')
const versionsLoading = ref(false)
const versionsError = ref('')
let versionsSeq = 0

// поиск
const searchQuery = ref('')
const lastSearch = ref('')
const searchResults = ref([])
const searchDone = ref(false)
const searchTruncated = ref(false)
const searching = ref(false)
let searchSeq = 0

// поддерживаем корректный выбор клиента: если клиент уже выбран на вкладке
// «Клиенты», используем его; иначе выбираем первого доступного.
watch(
  clients,
  (list) => {
    const has = (id) => !!id && list.some((c) => c.id === id)
    if (!has(clientId.value)) {
      const next = has(props.selectedClientId) ? props.selectedClientId : list[0]?.id || null
      if (next !== clientId.value) {
        clientId.value = next
        if (next !== props.selectedClientId) emit('update:selectedClientId', next)
      }
    }
  },
  { immediate: true },
)
watch(
  () => props.selectedClientId,
  (id) => {
    if (id && id !== clientId.value && clients.value.some((c) => c.id === id)) {
      clientId.value = id
    }
  },
)

function resetState() {
  rootNodes.value = []
  rootError.value = ''
  ctx.children = {}
  ctx.expanded = {}
  ctx.loading = {}
  ctx.selectedKey = ''
  selectedFile.value = null
  selectedDir.value = null
  versions.value = []
  versionsPath.value = ''
  versionsError.value = ''
  searchDone.value = false
  searchResults.value = []
  lastSearch.value = ''
  versionsSeq++
  searchSeq++
}

async function loadChildren(key) {
  if (!clientId.value) return
  ctx.loading[key] = true
  try {
    const res = await api('GET', `/api/clients/${encodeURIComponent(clientId.value)}/tree?parent=${encodeURIComponent(key)}`)
    ctx.children[key] = res.nodes || []
  } catch (e) {
    ctx.children[key] = []
  } finally {
    ctx.loading[key] = false
  }
}
ctx.loadChildren = loadChildren

async function reloadTree() {
  if (!clientId.value) {
    rootNodes.value = []
    return
  }
  const cid = clientId.value
  rootLoading.value = !rootNodes.value.length
  try {
    const res = await api('GET', `/api/clients/${encodeURIComponent(cid)}/tree`)
    if (cid !== clientId.value) return
    rootNodes.value = res.nodes || []
    rootError.value = ''
  } catch (e) {
    if (cid !== clientId.value) return
    if (!rootNodes.value.length) rootError.value = e.message
  } finally {
    if (cid === clientId.value) rootLoading.value = false
  }
}

function parentPath(p) {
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

async function selectFile(node, silent = false) {
  if (!clientId.value || !node) return
  ctx.selectedKey = node.key
  if (node.is_dir) {
    selectedDir.value = node
    selectedFile.value = null
    versions.value = []
    versionsPath.value = node.path
    versionsError.value = ''
    versionsLoading.value = false
    versionsSeq++
    return
  }
  selectedDir.value = null
  selectedFile.value = node
  const cid = clientId.value
  const seq = ++versionsSeq
  if (!silent) {
    versionsLoading.value = true
    versionsError.value = ''
    versions.value = []
  }
  versionsPath.value = node.path
  try {
    const res = await api(
      'GET',
      `/api/clients/${encodeURIComponent(cid)}/versions?path_key=${encodeURIComponent(node.key)}`,
    )
    if (seq !== versionsSeq || cid !== clientId.value) return
    versions.value = res.versions || []
    if (res.path) versionsPath.value = res.path
  } catch (e) {
    if (seq !== versionsSeq) return
    if (!silent) versionsError.value = e.message
  } finally {
    if (seq === versionsSeq) versionsLoading.value = false
  }
}

function openSearchResult(r) {
  selectFile({ key: r.key, path: r.path, name: r.name, is_dir: false, versions: r.versions })
}

async function doSearch() {
  const q = searchQuery.value.trim()
  if (!clientId.value || !q) {
    clearSearch()
    return
  }
  const cid = clientId.value
  const seq = ++searchSeq
  searching.value = true
  try {
    const res = await api('GET', `/api/clients/${encodeURIComponent(cid)}/search?q=${encodeURIComponent(q)}&limit=200`)
    if (seq !== searchSeq || cid !== clientId.value) return
    searchResults.value = res.results || []
    searchDone.value = true
    lastSearch.value = q
    searchTruncated.value = (res.results || []).length >= 200
  } catch (e) {
    if (seq !== searchSeq) return
    searchResults.value = []
    searchDone.value = true
    lastSearch.value = q
    searchTruncated.value = false
  } finally {
    if (seq === searchSeq) searching.value = false
  }
}

function clearSearch() {
  searchSeq++
  searching.value = false
  searchQuery.value = ''
  searchDone.value = false
  searchResults.value = []
}

function downloadUrl(v, cid = clientId.value) {
  return `/api/clients/${encodeURIComponent(cid)}/versions/${v.version_id}/download`
}
function fileName(p) {
  if (!p) return 'download'
  const s = String(p).replace(/\\/g, '/').replace(/\/+$/, '')
  const i = s.lastIndexOf('/')
  return i >= 0 ? s.slice(i + 1) : s
}

// Состояние скачиваний по ключу «клиент:версия». Сервер извлекает файл из
// архива и передаёт его потоком, поэтому кнопка блокируется до завершения и
// показывает этап/процент передачи.
const downloads = reactive({})
const downloadTimers = new Map()
const downloadFrames = new Map()

function downloadKey(cid, v) {
  return `${cid}:${v.version_id}`
}
function isDownloading(v) {
  return !!downloads[downloadKey(clientId.value, v)]
}
function downloadLabel(v) {
  const d = downloads[downloadKey(clientId.value, v)]
  if (!d) return 'Скачать'
  if (d.phase === 'streaming') {
    return d.percent != null ? `Скачивание… ${d.percent}%` : 'Скачивание…'
  }
  if (d.phase === 'extracting') return 'Извлечение…'
  return 'Подготовка…'
}
function downloadTitle(v) {
  const d = downloads[downloadKey(clientId.value, v)]
  if (d) {
    if (d.phase === 'extracting') return 'Файл извлекается из архива на сервере, дождитесь начала передачи…'
    if (d.phase === 'streaming') {
      return d.written ? `Передано ${fmtBytes(d.written)} из ${fmtBytes(d.size)}` : 'Передача файла…'
    }
    return 'Подготовка скачивания…'
  }
  return (
    'Скачать ' +
    fileName(versionsPath.value || selectedFile.value?.path) +
    ' из архива (' +
    (v.archive_type === 'full' ? 'полный' : 'дифференциальный') +
    ') задания ' +
    v.job_name
  )
}

function cleanupDownload(key, removeFrameNow = false) {
  const t = downloadTimers.get(key)
  if (t) {
    clearTimeout(t)
    downloadTimers.delete(key)
  }
  const frame = downloadFrames.get(key)
  if (frame) {
    downloadFrames.delete(key)
    if (removeFrameNow) {
      frame.remove()
    } else {
      // Даём браузеру время дописать последние байты ответа перед удалением iframe.
      setTimeout(() => frame.remove(), 3000)
    }
  }
  delete downloads[key]
}

function failDownload(key, msg) {
  cleanupDownload(key)
  toast(msg || 'Не удалось скачать файл', 'bad', 5000)
}

function startDownload(v) {
  const cid = clientId.value
  if (!cid) return
  const key = downloadKey(cid, v)
  if (downloads[key]) return
  const token = `${Date.now()}-${Math.random().toString(36).slice(2)}`
  downloads[key] = {
    phase: 'starting',
    written: 0,
    size: Number(v.size) || 0,
    percent: null,
    startedAt: Date.now(),
    sawActive: false,
  }
  // Скачивание запускаем через скрытый iframe: при успехе сервер отдаёт
  // Content-Disposition attachment и браузер сохраняет файл под нужным именем,
  // а JSON-ошибка (если извлечение не удалось) не сохраняется как файл.
  const frame = document.createElement('iframe')
  frame.style.display = 'none'
  frame.tabIndex = -1
  frame.setAttribute('aria-hidden', 'true')
  frame.src = `${downloadUrl(v, cid)}?dl=${encodeURIComponent(token)}`
  document.body.appendChild(frame)
  downloadFrames.set(key, frame)

  const statusUrl =
    `/api/clients/${encodeURIComponent(cid)}/versions/${v.version_id}/download/status` +
    `?dl=${encodeURIComponent(token)}`
  const schedule = (ms) => {
    const t = setTimeout(poll, ms)
    downloadTimers.set(key, t)
  }
  const poll = async () => {
    const d = downloads[key]
    if (!d) return
    try {
      const st = await api('GET', statusUrl)
      if (!downloads[key]) return
      if (st.active) {
        d.sawActive = true
        if (Number(st.size) > 0) d.size = Number(st.size)
        d.written = Number(st.written) || 0
        if (st.phase === 'streaming') {
          d.phase = 'streaming'
          d.percent = d.size > 0 ? Math.min(100, Math.round((d.written / d.size) * 100)) : null
        } else {
          d.phase = 'extracting'
          d.percent = null
        }
        schedule(400)
        return
      }
      if (st.error) {
        failDownload(key, st.error)
        return
      }
      if (d.sawActive) {
        cleanupDownload(key)
        return
      }
      // Запрос скачивания мог ещё не дойти до сервера.
      if (Date.now() - d.startedAt > 10000) {
        failDownload(key, 'Сервер не начал скачивание файла')
        return
      }
      schedule(300)
    } catch (e) {
      if (!downloads[key]) return
      if (e.status === 401) {
        cleanupDownload(key, true)
        return
      }
      if (Date.now() - d.startedAt > 30000) {
        failDownload(key, e.message || 'Не удалось получить состояние скачивания')
        return
      }
      schedule(700)
    }
  }
  schedule(250)
}

// Восстановление версии на клиент: сервер отправляет команде restore_file по
// управляющему соединению и ждёт результата; клиент создаёт отсутствующую
// исходную папку и скачивает файл по HTTP.
const restoring = reactive({})
function restoreKey(cid, v) {
  return `${cid}:${v.version_id}`
}
function isRestoring(v) {
  return !!restoring[restoreKey(clientId.value, v)]
}
function restoreLabel(v) {
  return isRestoring(v) ? 'Восстановление…' : 'Восстановить'
}
function restoreTitle(v) {
  if (isRestoring(v)) return 'Файл восстанавливается на клиенте…'
  return (
    'Восстановить ' +
    fileName(versionsPath.value || selectedFile.value?.path) +
    ' на клиент в исходную папку под именем с датой файла' +
    ' (' +
    (v.archive_type === 'full' ? 'полный' : 'дифференциальный') +
    ' архив задания ' +
    v.job_name +
    ')'
  )
}
async function startRestore(v) {
  const cid = clientId.value
  if (!cid || isRestoring(v)) return
  const key = restoreKey(cid, v)
  restoring[key] = true
  try {
    const res = await api(
      'POST',
      `/api/clients/${encodeURIComponent(cid)}/versions/${v.version_id}/restore`,
      {},
    )
    if (res.restored) {
      toast(`Файл восстановлен на клиенте: ${res.path}`, 'ok', 6500)
    } else if (res.warning) {
      toast(res.warning, 'warn', 7000)
    } else {
      toast('Файл не восстановлен', 'bad', 5000)
    }
  } catch (e) {
    toast(e.message || 'Не удалось восстановить файл', 'bad', 6500)
  } finally {
    delete restoring[key]
  }
}

// Восстановление папки: сервер отправляет команду restore_folder с последними
// версиями всех файлов поддерева; клиент создаёт новую папку с датой в имени
// и скачивает туда файлы.
const folderRestoring = ref(false)
const isFolderRestoring = computed(() => folderRestoring.value)
async function startRestoreFolder() {
  const cid = clientId.value
  const dir = selectedDir.value
  if (!cid || !dir || folderRestoring.value) return
  folderRestoring.value = true
  try {
    const res = await api(
      'POST',
      `/api/clients/${encodeURIComponent(cid)}/folders/restore`,
      { path_key: dir.key },
    )
    if (res.restored) {
      toast(`Папка восстановлена на клиенте: ${res.path} (файлов: ${res.files})`, 'ok', 6500)
    } else if (res.warning) {
      toast(res.warning, 'warn', 7000)
    } else {
      toast('Папка не восстановлена', 'bad', 5000)
    }
  } catch (e) {
    toast(e.message || 'Не удалось восстановить папку', 'bad', 6500)
  } finally {
    folderRestoring.value = false
  }
}

// При уходе со страницы останавливаем опрос статусов, но не обрываем уже
// начатые браузером скачивания: скрытые iframe доживают свой срок сами.
function detachDownloads() {
  for (const t of downloadTimers.values()) clearTimeout(t)
  downloadTimers.clear()
  for (const key of Object.keys(downloads)) delete downloads[key]
  for (const frame of downloadFrames.values()) {
    setTimeout(() => frame.remove(), 30 * 60 * 1000)
  }
  downloadFrames.clear()
}

watch(clientId, (id) => {
  if ((id || null) !== (props.selectedClientId || null)) {
    emit('update:selectedClientId', id || null)
  }
  resetState()
  reloadTree()
})

// Явное обновление по кнопке «⟳»: перезагружаем корень, раскрытые ветки,
// версии выбранного файла и результаты активного поиска. Само по себе дерево
// и версии не опрашиваются — только по действию пользователя.
async function refreshAll() {
  if (!clientId.value || refreshing.value) return
  refreshing.value = true
  const cid = clientId.value
  try {
    try {
      const res = await api('GET', `/api/clients/${encodeURIComponent(cid)}/tree`)
      if (cid !== clientId.value) return
      rootNodes.value = res.nodes || []
      rootError.value = ''
    } catch (e) {
      if (cid !== clientId.value) return
      if (!rootNodes.value.length) rootError.value = e.message
    }
    for (const key of Object.keys(ctx.expanded)) {
      if (!ctx.expanded[key]) continue
      try {
        const res = await api(
          'GET',
          `/api/clients/${encodeURIComponent(cid)}/tree?parent=${encodeURIComponent(key)}`,
        )
        if (cid !== clientId.value) return
        ctx.children[key] = res.nodes || []
      } catch (e) {
        // при временной ошибке оставляем ранее загруженную ветку
      }
    }
    if (cid !== clientId.value) return
    if (selectedFile.value) {
      await selectFile(selectedFile.value, true)
      if (cid !== clientId.value) return
    }
    if (searchDone.value && lastSearch.value) {
      const q = lastSearch.value
      const seq = ++searchSeq
      try {
        const res = await api(
          'GET',
          `/api/clients/${encodeURIComponent(cid)}/search?q=${encodeURIComponent(q)}&limit=200`,
        )
        if (seq === searchSeq && cid === clientId.value) {
          searchResults.value = res.results || []
          searchTruncated.value = (res.results || []).length >= 200
        }
      } catch (e) {
        // оставляем прежние результаты поиска
      }
    }
  } finally {
    refreshing.value = false
  }
}

onMounted(() => {
  if (clientId.value) reloadTree()
})
onBeforeUnmount(() => {
  detachDownloads()
})
</script>
