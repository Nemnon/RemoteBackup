<template>
  <div class="app">
    <header class="topbar">
      <div class="brand">
        <span class="brand__mark" aria-hidden="true"><span></span></span>
        <div>
          <div class="brand__title">Remote Backup</div>
          <div class="brand__sub">Архивы RBACKUP3 · .rbz</div>
        </div>
      </div>

      <div class="toolbar">
        <button class="tb" type="button" :disabled="busy" title="Открыть выбранный архив или выбрать файл архива" @click="openSelected">
          <svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z" /><path d="M3 10h18" /></svg>
          <span>Открыть</span>
        </button>
        <button class="tb" type="button" :disabled="mode !== 'archive' || busy" title="Извлечь выбранный объект или весь архив в папку" @click="extractDialog(false)">
          <svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M4 14v4a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2v-4" /><path d="M12 4v11" /><path d="M8 11l4 4 4-4" /></svg>
          <span>Извлечь</span>
        </button>
        <button class="tb" type="button" :disabled="mode !== 'archive' || busy" title="Извлечь всё содержимое архива" @click="extractDialog(true)">
          <svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M4 14v4a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2v-4" /><path d="M8 8l4-4 4 4" /><path d="M12 4v11" /><path d="M7 14h10" /></svg>
          <span>Извлечь всё</span>
        </button>
        <span class="tb-sep"></span>
        <button class="tb" type="button" :disabled="busy" title="Создать новый архив из папки" @click="openCreateDialog">
          <svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><rect x="3" y="6" width="18" height="15" rx="2" /><path d="M3 10h18" /><path d="M12 12v6" /><path d="M9 15h6" /></svg>
          <span>Создать</span>
        </button>
        <span class="tb-sep"></span>
        <button class="tb" type="button" :disabled="!canGoUp || busy" title="На уровень вверх" @click="goUp">
          <svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M12 19V5" /><path d="M5 12l7-7 7 7" /></svg>
          <span>Вверх</span>
        </button>
        <button class="tb" type="button" :disabled="busy" title="Обновить список" @click="reload">
          <svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M20 12a8 8 0 1 1-2.3-5.6" /><path d="M20 4v5h-5" /></svg>
          <span>Обновить</span>
        </button>
      </div>
    </header>

    <div class="addressbar">
      <span class="ab-label">{{ mode === 'archive' ? 'Архив' : 'Папка' }}</span>
      <div class="ab-path">
        <template v-if="mode === 'archive'">
          <span class="ab-root" :title="archivePath" @click="exitArchive">{{ archivePath }}</span>
          <template v-for="(seg, i) in currentPath" :key="'a' + i">
            <span class="ab-sep">›</span>
            <span class="ab-seg" @click="goTo(currentPath.slice(0, i + 1))">{{ seg }}</span>
          </template>
        </template>
        <template v-else>
          <span class="ab-seg" :class="{ 'is-current': fsCrumbs.length === 0 }" @click="loadFs('')">Компьютер</span>
          <template v-for="(c, i) in fsCrumbs" :key="'f' + i">
            <span class="ab-sep">›</span>
            <span class="ab-seg" :class="{ 'is-current': i === fsCrumbs.length - 1 }" :title="c.path" @click="loadFs(c.path)">{{ c.label }}</span>
          </template>
        </template>
      </div>
    </div>

    <div class="list-panel">
      <table class="filelist">
        <thead>
          <tr>
            <th class="col-name">Имя</th>
            <th class="col-size">Размер</th>
            <th v-if="mode === 'archive'" class="col-packed">Сжатый</th>
            <th class="col-type">Тип</th>
            <th class="col-date">Изменён</th>
          </tr>
        </thead>
        <tbody>
          <tr v-if="loading">
            <td :colspan="colspan" class="placeholder">Чтение…</td>
          </tr>
          <template v-else>
            <tr v-if="rows.length === 0">
              <td :colspan="colspan" class="placeholder">{{ mode === 'archive' ? 'В этой папке архива нет файлов.' : 'Папка пуста.' }}</td>
            </tr>
            <tr
              v-for="row in rows"
              :key="row.key"
              class="row"
              :class="{ selected: selectedKey === row.key, up: row.isUp }"
              @click="selectedKey = row.key"
              @dblclick="activate(row)"
            >
              <td class="col-name">
                <span class="icon" :class="rowIconClass(row)">
                  <svg v-if="row.isUp" viewBox="0 0 24 24" width="17" height="17" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round"><path d="M12 19V5" /><path d="M5 12l7-7 7 7" /></svg>
                  <svg v-else-if="row.isDir" viewBox="0 0 24 24" width="17" height="17" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linejoin="round"><path d="M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z" /></svg>
                  <svg v-else-if="row.isArchive" viewBox="0 0 24 24" width="17" height="17" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linejoin="round"><rect x="3" y="5" width="18" height="15" rx="2" /><path d="M3 9h18" /><path d="M10 12h4" /><path d="M10 15h4" /></svg>
                  <svg v-else viewBox="0 0 24 24" width="17" height="17" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linejoin="round"><path d="M6 3h8l4 4v14H6z" /><path d="M14 3v4h4" /></svg>
                </span>
                <span class="fname">{{ row.name }}</span>
              </td>
              <td class="num">{{ row.isUp || row.isDir ? '' : fmtSize(row.size) }}</td>
              <td v-if="mode === 'archive'" class="num">{{ row.isUp || row.isDir ? '' : fmtSize(row.compressed) }}</td>
              <td>{{ rowType(row) }}</td>
              <td>{{ row.isUp ? '' : fmtDate(row.mtime_ns) }}</td>
            </tr>
          </template>
        </tbody>
      </table>
    </div>

    <div v-if="busy" class="progress-panel">
      <div class="progress-head">
        <span class="progress-title">{{ progressTitle }}</span>
        <span class="progress-percent">{{ percent }}%</span>
      </div>
      <div class="progress-track">
        <div class="progress-fill is-active" :style="{ width: percent + '%' }"></div>
      </div>
      <div class="progress-text">{{ progressText }}</div>
    </div>

    <div v-if="errorMsg" class="msg-bar msg-bar--error">
      <span>{{ errorMsg }}</span>
      <button type="button" class="link" @click="errorMsg = ''">Закрыть</button>
    </div>

    <div v-if="notice" class="msg-bar msg-bar--notice">
      <span>{{ notice }}</span>
      <button type="button" class="link" @click="notice = ''">Закрыть</button>
    </div>

    <div class="statusbar">
      <template v-if="mode === 'archive' && view">
        <span>
          Файлов в архиве: {{ view.entry_count }}
          <template v-if="selectedRow"> · Выбрано: {{ selectedRow.name }}</template>
          · Размер: {{ fmtSize(view.total_size) }}
          · Сжато: {{ fmtSize(view.total_compressed) }}
          · Архив: {{ fmtSize(view.archive_size) }}
        </span>
      </template>
      <template v-else>
        <span>
          {{ fsPath || 'Компьютер' }}
          <template v-if="selectedRow"> · Выбрано: {{ selectedRow.name }}</template>
          · Элементов: {{ fsEntries.length }}
        </span>
      </template>
      <span class="statusbar__hint">Двойной щелчок или Enter открывает папку или архив · Backspace — на уровень вверх</span>
    </div>

    <div v-if="createOpen" class="modal-backdrop" @click.self="closeCreateDialog">
      <div class="modal">
        <div class="modal-head">
          <span class="modal-title">Новый архив</span>
          <button type="button" class="modal-close" aria-label="Закрыть" :disabled="creating" @click="closeCreateDialog">
            <svg viewBox="0 0 24 24" width="14" height="14" stroke="currentColor" stroke-width="2" fill="none"><path d="M6 6l12 12M18 6L6 18" /></svg>
          </button>
        </div>
        <div class="modal-body">
          <label class="field">
            <span class="field-label">Папка для архивации</span>
            <div class="field-row">
              <input class="nz-input" type="text" :value="createForm.sourceDir" readonly placeholder="Выберите папку…" />
              <button type="button" class="btn" :disabled="creating" @click="chooseSourceDir">Обзор…</button>
            </div>
          </label>
          <label class="field">
            <span class="field-label">Файл архива</span>
            <div class="field-row">
              <input class="nz-input" type="text" :value="createForm.destPath" readonly placeholder="Выберите, куда сохранить .rbz…" />
              <button type="button" class="btn" :disabled="creating" @click="chooseDestPath">Сохранить как…</button>
            </div>
          </label>
          <label class="field">
            <span class="field-label">Сжатие</span>
            <div class="select-wrap">
              <select v-model="createForm.preset" :disabled="creating">
                <option value="fast">Быстрое</option>
                <option value="balanced">Обычное</option>
                <option value="max">Максимальное</option>
              </select>
            </div>
          </label>
          <div v-if="creating" class="create-progress">
            <div class="progress-head">
              <span class="progress-title">Архивация</span>
              <span class="progress-percent">{{ createPercent }}%</span>
            </div>
            <div class="progress-track">
              <div class="progress-fill is-active" :style="{ width: createPercent + '%' }"></div>
            </div>
            <div class="progress-text">Затрачено: {{ fmtElapsed(createProgress.elapsed) }}</div>
          </div>
          <div v-if="createError" class="msg-bar msg-bar--error">{{ createError }}</div>
        </div>
        <div class="modal-actions">
          <button type="button" class="btn" :disabled="creating" @click="closeCreateDialog">Отмена</button>
          <button type="button" class="btn primary" :disabled="creating || !canCreate" @click="doCreate">Создать</button>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup>
import { computed, onBeforeUnmount, onMounted, reactive, ref } from 'vue'
import { Events } from '@wailsio/runtime'
import { App } from '../bindings/remotebackup/cmd/desktop/index.js'

const mode = ref('fs') // fs | archive

// Обозреватель файловой системы компьютера
const fsPath = ref('')
const fsParent = ref('')
const fsEntries = ref([])

// Открытый архив
const archivePath = ref('')
const view = ref(null)
const entries = ref([])
const currentPath = ref([])
const archiveReturnDir = ref('')

const selectedKey = ref(null)
const loading = ref(false)
const busy = ref(false)
const errorMsg = ref('')
const notice = ref('')

const progress = reactive({ title: '', text: '', done: 0, total: 0, elapsed: 0 })

const createOpen = ref(false)
const creating = ref(false)
const createError = ref('')
const createForm = reactive({ sourceDir: '', destPath: '', preset: 'balanced' })
const createProgress = reactive({ done: 0, total: 0, written: 0, elapsed: 0 })

let offExtract = null
let offCreate = null
let elapsedTimer = null

// Запускает счётчик затраченного времени для текущей операции; возвращает метку старта.
function beginElapsed() {
  const t0 = Date.now()
  if (elapsedTimer) clearInterval(elapsedTimer)
  elapsedTimer = setInterval(() => {
    const ms = Date.now() - t0
    progress.elapsed = ms
    createProgress.elapsed = ms
  }, 100)
  return t0
}

function endElapsed(t0) {
  if (elapsedTimer) clearInterval(elapsedTimer)
  elapsedTimer = null
  return Date.now() - t0
}

function onKeydown(ev) {
  if (ev.defaultPrevented || ev.altKey || ev.ctrlKey || ev.metaKey) return
  const t = ev.target
  const tag = t && t.tagName ? t.tagName.toUpperCase() : ''
  if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || (t && t.isContentEditable)) return
  if (createOpen.value || busy.value || loading.value) return
  if (ev.key === 'Backspace') {
    ev.preventDefault()
    if (canGoUp.value) goUp()
    return
  }
  if (ev.key === 'Enter') {
    const row = selectedRow.value
    if (!row) return
    ev.preventDefault()
    activate(row)
  }
}

onMounted(async () => {
  window.addEventListener('keydown', onKeydown)
  offExtract = Events.On('extract-progress', (ev) => {
    const d = ev.data || {}
    progress.done = d.done || 0
    progress.total = d.total || 0
    progress.text = d.file ? 'Файл: ' + d.file : ''
  })
  offCreate = Events.On('create-progress', (ev) => {
    const d = ev.data || {}
    createProgress.done = d.done || 0
    createProgress.total = d.total || 0
    createProgress.written = d.written || 0
  })
  let start = ''
  try {
    start = await App.HomeDir()
  } catch (e) {
    start = ''
  }
  await loadFs(start)
})

onBeforeUnmount(() => {
  window.removeEventListener('keydown', onKeydown)
  if (elapsedTimer) clearInterval(elapsedTimer)
  if (offExtract) offExtract()
  if (offCreate) offCreate()
})

const colspan = computed(() => (mode.value === 'archive' ? 5 : 4))

const fsCrumbs = computed(() => splitFsPath(fsPath.value))

function splitFsPath(p) {
  if (!p) return []
  if (p.includes('\\')) {
    const parts = p.split('\\').filter(Boolean)
    const out = []
    let acc = ''
    for (let i = 0; i < parts.length; i++) {
      if (i === 0) {
        acc = parts[0] + '\\'
        out.push({ label: parts[0] + '\\', path: acc })
      } else {
        acc = acc.replace(/\\$/, '') + '\\' + parts[i]
        out.push({ label: parts[i], path: acc })
      }
    }
    return out
  }
  const out = [{ label: '/', path: '/' }]
  let acc = ''
  for (const part of p.split('/').filter(Boolean)) {
    acc += '/' + part
    out.push({ label: part, path: acc })
  }
  return out
}

// Папки и файлы текущего уровня внутри архива.
const children = computed(() => {
  if (mode.value !== 'archive') return []
  const prefix = currentPath.value.length ? currentPath.value.join('/') + '/' : ''
  const dirs = new Map()
  const files = []
  for (const e of entries.value) {
    if (!e.entry.startsWith(prefix)) continue
    const rest = e.entry.slice(prefix.length)
    if (!rest) continue
    const idx = rest.indexOf('/')
    if (idx >= 0) {
      const name = rest.slice(0, idx)
      let d = dirs.get(name)
      if (!d) {
        d = { key: 'd:' + prefix + name, name, isDir: true, dirPrefix: prefix + name + '/', size: 0, compressed: 0, mtime_ns: 0 }
        dirs.set(name, d)
      }
      d.size += e.size
      d.compressed += e.compressed
      if (e.mtime_ns > d.mtime_ns) d.mtime_ns = e.mtime_ns
    } else {
      files.push({
        key: 'f:' + e.entry,
        name: rest,
        isDir: false,
        entry: e.entry,
        size: e.size,
        compressed: e.compressed,
        mtime_ns: e.mtime_ns,
      })
    }
  }
  const cmp = (a, b) => a.name.localeCompare(b.name, 'ru', { sensitivity: 'base', numeric: true })
  return [...dirs.values()].sort(cmp).concat(files.sort(cmp))
})

const rows = computed(() => {
  const out = []
  if (mode.value === 'archive') {
    out.push({ key: 'up', name: '..', isUp: true })
  } else if (fsPath.value) {
    out.push({ key: 'up', name: '..', isUp: true })
  }
  if (mode.value === 'archive') {
    out.push(...children.value)
  } else {
    for (const e of fsEntries.value) {
      out.push({
        key: 'fs:' + e.path,
        name: e.name,
        path: e.path,
        isDir: e.is_dir,
        isArchive: e.is_archive,
        size: e.size,
        mtime_ns: e.mtime_ns,
      })
    }
  }
  return out
})

const selectedRow = computed(() => rows.value.find((r) => r.key === selectedKey.value) || null)

const canGoUp = computed(() => {
  if (mode.value === 'archive') return true
  return !!fsPath.value
})

const percent = computed(() => {
  if (!progress.total) return busy.value ? 0 : 100
  return Math.min(100, Math.round((progress.done * 100) / progress.total))
})

const progressTitle = computed(() => progress.title || 'Выполнение…')
const progressText = computed(() => {
  const base = fmtSize(progress.done) + ' из ' + fmtSize(progress.total)
  return (progress.text ? base + ' · ' + progress.text : base) + ' · Затрачено: ' + fmtElapsed(progress.elapsed)
})

const createPercent = computed(() => {
  if (!createProgress.total) return 0
  return Math.min(100, Math.round((createProgress.done * 100) / createProgress.total))
})

const canCreate = computed(() => !!createForm.sourceDir && !!createForm.destPath)

function rowIconClass(row) {
  if (row.isUp) return 'up'
  if (row.isDir) return 'dir'
  if (mode.value === 'archive' ? row.isDir : row.isArchive) return 'archive'
  return 'file'
}

function rowType(row) {
  if (row.isUp) return ''
  if (row.isDir) return mode.value === 'fs' && /^[A-Za-z]:\\$/.test(row.name) ? 'Диск' : 'Папка'
  if (mode.value === 'fs') return row.isArchive ? 'Архив RBACKUP3' : fileType(row.name)
  return fileType(row.name)
}

async function loadFs(path) {
  loading.value = true
  errorMsg.value = ''
  try {
    const listing = await App.ListDir(path || '')
    mode.value = 'fs'
    fsPath.value = listing.path || ''
    fsParent.value = listing.parent || ''
    fsEntries.value = listing.entries || []
    selectedKey.value = null
    archivePath.value = ''
    view.value = null
    entries.value = []
    currentPath.value = []
    document.title = 'Remote Backup — ' + (fsPath.value || 'Компьютер')
  } catch (e) {
    errorMsg.value = 'Не удалось открыть папку: ' + errText(e)
  } finally {
    loading.value = false
  }
}

async function openArchiveDialog() {
  try {
    const path = await App.ChooseArchive()
    if (!path) return
    await openArchive(path, fsPath.value)
  } catch (e) {
    errorMsg.value = 'Не удалось выбрать архив: ' + errText(e)
  }
}

async function openArchive(path, returnDir) {
  loading.value = true
  errorMsg.value = ''
  try {
    const v = await App.OpenArchive(path)
    mode.value = 'archive'
    view.value = v
    entries.value = v.entries || []
    archivePath.value = v.path
    currentPath.value = []
    selectedKey.value = null
    archiveReturnDir.value = returnDir || ''
    document.title = 'Remote Backup — ' + v.path
  } catch (e) {
    errorMsg.value = 'Не удалось открыть архив: ' + errText(e)
  } finally {
    loading.value = false
  }
}

async function exitArchive() {
  await loadFs(archiveReturnDir.value)
}

async function openSelected() {
  if (busy.value) return
  const row = selectedRow.value
  if (mode.value === 'fs' && row && !row.isUp) {
    if (row.isDir) {
      await loadFs(row.path)
      return
    }
    if (row.isArchive) {
      await openArchive(row.path, fsPath.value)
      return
    }
  }
  await openArchiveDialog()
}

async function reload() {
  if (mode.value === 'archive' && archivePath.value) {
    await openArchive(archivePath.value, archiveReturnDir.value)
  } else {
    await loadFs(fsPath.value)
  }
}

function goTo(path) {
  currentPath.value = path
  selectedKey.value = null
}

async function goUp() {
  if (mode.value === 'archive') {
    if (currentPath.value.length > 0) {
      goTo(currentPath.value.slice(0, -1))
    } else {
      await exitArchive()
    }
    return
  }
  if (fsPath.value) {
    await loadFs(fsParent.value || '')
  }
}

async function activate(row) {
  selectedKey.value = row.key
  if (row.isUp) {
    await goUp()
    return
  }
  if (mode.value === 'archive') {
    if (row.isDir) {
      goTo([...currentPath.value, row.name])
    } else {
      await extractDialog(false)
    }
    return
  }
  if (row.isDir) {
    await loadFs(row.path)
    return
  }
  if (row.isArchive) {
    await openArchive(row.path, fsPath.value)
    return
  }
  notice.value = 'Файл не является архивом Remote Backup: откройте папку или архив .rbz'
}

function selectedEntries() {
  const row = selectedRow.value
  if (!row || row.isUp || mode.value !== 'archive') return []
  if (row.isDir) {
    return entries.value.filter((e) => e.entry.startsWith(row.dirPrefix)).map((e) => e.entry)
  }
  return [row.entry]
}

async function extractDialog(all) {
  if (!view.value || mode.value !== 'archive' || busy.value) return
  const selected = all ? [] : selectedEntries()
  try {
    const dir = await App.ChooseExtractDir()
    if (!dir) return
    busy.value = true
    errorMsg.value = ''
    notice.value = ''
    progress.title = 'Извлечение архива'
    progress.text = ''
    progress.done = 0
    progress.elapsed = 0
    progress.total = all || selected.length === 0
      ? view.value.total_size
      : entries.value.filter((e) => selected.includes(e.entry)).reduce((s, e) => s + e.size, 0)
    const t0 = beginElapsed()
    const res = await App.Extract({
      archive_path: archivePath.value,
      dest_dir: dir,
      entries: selected,
    })
    const ms = endElapsed(t0)
    progress.elapsed = ms
    notice.value = 'Извлечено файлов: ' + res.files + ' в папку ' + res.dir + ' за ' + fmtElapsed(ms)
  } catch (e) {
    endElapsed(0)
    errorMsg.value = 'Ошибка извлечения: ' + errText(e)
  } finally {
    busy.value = false
  }
}

async function openCreateDialog() {
  createForm.sourceDir = ''
  createForm.destPath = ''
  createForm.preset = 'balanced'
  createError.value = ''
  createProgress.done = 0
  createProgress.total = 0
  createProgress.written = 0
  createProgress.elapsed = 0
  const row = selectedRow.value
  if (mode.value === 'fs' && row && row.isDir && !row.isUp) {
    // Выбрана папка: источник — эта папка, архив — рядом с ней с именем папки.
    const dir = row.path
    let name = await App.DefaultArchiveName(dir)
    if (!name || /[\\/:]/.test(name)) name = 'archive.rbz'
    const parent = fsPath.value || dir
    const sep = parent.includes('\\') ? '\\' : '/'
    const dest = parent.endsWith(sep) ? parent + name : parent + sep + name
    createForm.sourceDir = dir
    createForm.destPath = dest
  }
  createOpen.value = true
}

function closeCreateDialog() {
  if (creating.value) return
  createOpen.value = false
}

async function chooseSourceDir() {
  try {
    const dir = await App.ChooseSourceDir()
    if (!dir) return
    createForm.sourceDir = dir
    createError.value = ''
  } catch (e) {
    createError.value = 'Не удалось выбрать папку: ' + errText(e)
  }
}

async function chooseDestPath() {
  try {
    let defaultName = 'archive.rbz'
    if (createForm.sourceDir) {
      defaultName = await App.DefaultArchiveName(createForm.sourceDir)
    }
    const path = await App.ChooseSavePath(defaultName)
    if (!path) return
    createForm.destPath = path
    createError.value = ''
  } catch (e) {
    createError.value = 'Не удалось выбрать файл: ' + errText(e)
  }
}

async function doCreate() {
  if (!canCreate.value || creating.value) return
  creating.value = true
  createError.value = ''
  createProgress.done = 0
  createProgress.total = 0
  createProgress.written = 0
  createProgress.elapsed = 0
  const t0 = beginElapsed()
  try {
    const res = await App.Create({
      source_dir: createForm.sourceDir,
      dest_path: createForm.destPath,
      preset: createForm.preset,
    })
    const ms = endElapsed(t0)
    createProgress.elapsed = ms
    creating.value = false
    createOpen.value = false
    notice.value = 'Архив создан: ' + res.path + ' (файлов: ' + res.files + ', ' + fmtElapsed(ms) + ')'
    await openArchive(res.path, fsPath.value)
  } catch (e) {
    endElapsed(t0)
    creating.value = false
    createError.value = 'Ошибка создания архива: ' + errText(e)
  }
}

function errText(e) {
  if (!e) return 'неизвестная ошибка'
  if (typeof e === 'string') return e
  return e.message || String(e)
}

function fmtSize(n) {
  if (n === null || n === undefined) return ''
  if (n < 1024) return n + ' байт'
  const units = ['КБ', 'МБ', 'ГБ', 'ТБ']
  let v = n / 1024
  let i = 0
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024
    i++
  }
  return v.toLocaleString('ru-RU', { maximumFractionDigits: 1 }) + ' ' + units[i]
}

function fmtElapsed(ms) {
  const s = Math.max(0, ms || 0) / 1000
  return s.toLocaleString('ru-RU', { minimumFractionDigits: 1, maximumFractionDigits: 1 }) + ' с'
}

function fmtDate(ns) {
  if (!ns) return ''
  const d = new Date(ns / 1e6)
  if (Number.isNaN(d.getTime())) return ''
  return d.toLocaleString('ru-RU')
}

function fileType(name) {
  const i = name.lastIndexOf('.')
  if (i <= 0) return 'Файл'
  return name.slice(i + 1).toUpperCase() + ' файл'
}
</script>
