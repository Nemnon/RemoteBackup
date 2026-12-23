<template>
  <Modal :title="job ? 'Изменить задание' : 'Добавить задание'" size="wide" @close="$emit('close')">
    <div class="col" style="gap: 14px">
      <div class="form-grid">
        <label class="field span2">
          Имя задания
          <input v-model="form.name" type="text" placeholder="например, Документы" />
        </label>

        <div class="field span2">
          <span>Исходные папки</span>
          <div class="row wrap" style="gap: 6px">
            <span v-for="(f, i) in form.folders" :key="f" class="chip">
              {{ f }}
              <button class="x" type="button" title="Убрать" @click="form.folders.splice(i, 1)">×</button>
            </span>
            <span v-if="!form.folders.length" class="muted small">Папки ещё не выбраны.</span>
          </div>
          <div class="row wrap" style="margin-top: 4px">
            <input v-model="folderInput" type="text" style="flex: 1 1 220px" placeholder="Введите путь (например, C:/Data/Docs) и нажмите «Добавить»" @keydown.enter.prevent="addTypedFolder" />
            <button class="btn sm" type="button" :disabled="!folderInput.trim()" @click="addTypedFolder">Добавить</button>
            <button class="btn sm" type="button" :disabled="client.online === false" :title="client.online === false ? 'Клиент не в сети: для просмотра нужно активное соединение' : 'Просмотреть папки на клиенте'" @click="pickerOpen = true">
              Обзор на клиенте…
            </button>
          </div>
          <span class="hint">Папки архивируются относительно их канонического пути (например, <code>C:/Data/Docs</code> → <code>C_/Data/Docs</code>).</span>
        </div>

        <label class="field">
          Сжатие
          <select v-model="form.preset">
            <option value="fast">Быстрый (высокая скорость, чуть больше размер)</option>
            <option value="balanced">Сбалансированный (рекомендуется)</option>
            <option value="max">Максимальный (лучшее сжатие, медленнее)</option>
          </select>
        </label>
        <div class="field">
          <span>Параметры</span>
          <div class="col" style="gap: 8px; padding-top: 4px">
            <label class="check"><input v-model="form.enabled" type="checkbox" /> Задание включено (запускается по расписанию)</label>
            <label class="check" :class="{ muted: !weekendAvailable }">
              <input v-model="form.fullOnWeekend" type="checkbox" :disabled="!weekendAvailable" />
              Полные архивы только в выходные (пятница 18:00 — воскресенье)
            </label>
            <span class="hint">
              <template v-if="!weekendAvailable">Доступно при MaxDiff не меньше 5.</template>
              <template v-else>
                Если полный архив требуется в будни, он откладывается до ближайшего запуска в выходные, а диффы продолжают создаваться.
                Первый и принудительный полный архивы создаются сразу. Нужно, чтобы расписание срабатывало в пятницу после 18:00 или на выходных.
              </template>
            </span>
          </div>
        </div>

        <label class="field span2">
          Расписание (cron: минута час день-месяца месяц день-недели)
          <input v-model="form.schedule" type="text" class="mono" placeholder="0 2 * * *" />
          <span class="hint">
            <button v-for="p in presets" :key="p.expr" class="btn ghost sm" type="button" style="padding: 1px 6px; margin: 2px 2px 0 0" :title="p.expr" @click="form.schedule = p.expr">{{ p.label }}</button>
          </span>
          <span v-if="validation.checking" class="hint">Проверка расписания…</span>
          <span v-else-if="scheduleEmpty" class="hint">Расписание обязательно.</span>
          <span v-else-if="validation.valid === false" class="form-error" style="padding: 5px 8px">{{ validation.error }}</span>
          <span v-else-if="validation.valid" class="form-ok">
            Ближайшие запуски: {{ (validation.next_runs || []).slice(0, 3).map(fmtTime).join(' · ') }}
            <span v-if="validation.timezone" class="muted"> · время сервера ({{ validation.timezone }})</span>
          </span>
        </label>

        <label class="field">
          Максимум хранимых полных архивов (MaxFull)
          <input v-model.number="form.maxFull" type="number" min="1" step="1" />
          <span class="hint">Когда публикуется новый полный архив и число групп превышает этот предел, самая старая группа целиком (полный архив и его diff) удаляется с диска и из индекса.</span>
        </label>
        <label class="field">
          Максимум diff на один полный (MaxDiff)
          <input v-model.number="form.maxDiff" type="number" min="0" step="1" />
          <span class="hint">После стольких diff создаётся новый полный архив. 0 — только полные архивы, без diff.</span>
        </label>

        <div class="field span2">
          <span>Маски исключений</span>
          <div class="row wrap" style="gap: 6px; margin: 2px 0 4px">
            <span class="muted small" style="align-self: center">Шаблоны:</span>
            <button
              v-for="t in ignoreTemplates"
              :key="t.key"
              class="btn ghost sm"
              type="button"
              :class="{ applied: templateApplied(t) }"
              :title="t.masks.join(', ')"
              @click="applyTemplate(t)"
            >
              {{ templateApplied(t) ? '✓ ' : '+ ' }}{{ t.label }}
            </button>
          </div>
          <textarea v-model="form.excludeMasksText" class="mono" placeholder="По одной маске на строку, например:&#10;*.tmp&#10;~$*&#10;**/node_modules/**&#10;*.log"></textarea>
          <span class="hint">
            Шаблоны добавляют маски в список выше; уже добавленные маски не дублируются.
            Маска без <code>/</code> сравнивается с именем файла или папки (папка исключается целиком вместе с содержимым).
            Маска с <code>/</code> сравнивается с полным каноническим путём, поэтому для поиска в любой папке начинайте её с <code>**/</code> (например, <code>**/node_modules/**</code>).
            <code>*</code> и <code>?</code> не пересекают <code>/</code>; <code>**</code> пересекает; поддерживаются классы <code>[abc]</code>, <code>[!abc]</code>. В Windows без учёта регистра, в Linux — с учётом.
          </span>
        </div>
        <div class="field span2">
          <span>Исключить полные пути</span>
          <textarea v-model="form.excludePathsText" class="mono" placeholder="По одному полному пути (или префиксу) на строку, например:&#10;C:/Data/Docs/Cache&#10;/var/log/archive"></textarea>
          <span class="hint">Полный путь исключает сам путь и всё, что ниже него. В Windows без учёта регистра, в Linux — с учётом.</span>
        </div>

        <label class="field">
          Глубокая проверка каждые N запусков
          <input v-model.number="form.deepVerifyEvery" type="number" min="0" step="1" />
          <span class="hint">0 отключает периодическую глубокую проверку (перечитывание и хеширование всех файлов для обнаружения изменений с тем же размером и временем изменения).</span>
        </label>
        <div v-if="isEdit" class="field">
          <span>Следующий запуск по расписанию&nbsp;</span>
          <span class="soft" style="padding-top: 8px">{{ job.next_run_at ? fmtTime(job.next_run_at) + ' (' + fmtRel(job.next_run_at) + ')' : '—' }}</span>
        </div>
      </div>

      <div v-if="err" class="form-error">{{ err }}</div>

      <FolderPicker
        v-if="pickerOpen"
        :client-id="client.id"
        :client-name="client.name"
        :roots="client.roots || []"
        :initial-path="pickerInitial"
        @close="pickerOpen = false"
        @pick="onPick"
      />
    </div>
    <template #footer>
      <button class="btn" type="button" @click="$emit('close')">Отмена</button>
      <button class="btn primary" type="button" :disabled="busy" @click="submit">
        <span v-if="busy" class="spinner"></span> {{ job ? 'Сохранить изменения' : 'Создать задание' }}
      </button>
    </template>
  </Modal>
</template>

<script setup>
import { reactive, ref, computed, watch, onMounted, onBeforeUnmount } from 'vue'
import { api, fmtTime, fmtRel } from '../api'
import Modal from './Modal.vue'
import FolderPicker from './FolderPicker.vue'

const props = defineProps({
  client: { type: Object, required: true },
  job: { type: Object, default: null },
})
const emit = defineEmits(['close', 'saved'])

const isEdit = computed(() => !!props.job)

const form = reactive({
  name: props.job?.name || 'документы',
  folders: [...(props.job?.folders || [])],
  excludeMasksText: (props.job?.exclude_masks || []).join('\n'),
  excludePathsText: (props.job?.exclude_paths || []).join('\n'),
  preset: props.job?.preset || 'balanced',
  enabled: props.job ? !!props.job.enabled : true,
  deepVerifyEvery: props.job ? props.job.deep_verify_every || 0 : 0,
  schedule: props.job?.schedule || '0 13 * * *',
  maxFull: props.job ? props.job.max_full : 2,
  maxDiff: props.job ? props.job.max_diff : 10,
  fullOnWeekend: props.job ? !!props.job.full_on_weekend : false,
})

const weekendAvailable = computed(() => Number(form.maxDiff) >= 5)
watch(weekendAvailable, (ok) => {
  if (!ok) form.fullOnWeekend = false
})

const presets = [
  { label: 'Каждые 15 мин', expr: '*/15 * * * *' },
  { label: 'Каждый час', expr: '0 * * * *' },
  { label: 'Ежедневно в 02:00', expr: '0 2 * * *' },
  { label: 'Еженедельно, вс 03:00', expr: '0 3 * * 0' },
  { label: 'Ежемесячно 1-го в 04:00', expr: '0 4 1 * *' },
]

// папки
const folderInput = ref('')
const pickerOpen = ref(false)
const pickerInitial = computed(() => form.folders[form.folders.length - 1] || '')
function addFolder(p) {
  const v = String(p || '').trim()
  if (!v) return
  if (!form.folders.includes(v)) form.folders.push(v)
}
function addTypedFolder() {
  addFolder(folderInput.value)
  folderInput.value = ''
}
function onPick(p) {
  addFolder(p)
  pickerOpen.value = false
}

// проверка расписания (используется локальное время сервера)
const validation = reactive({ checking: false, valid: null, error: '', next_runs: [], timezone: '' })
const scheduleEmpty = computed(() => !form.schedule.trim())
let valTimer = null
let valSeq = 0
async function validateSchedule() {
  const seq = ++valSeq
  if (scheduleEmpty.value) {
    validation.checking = false
    validation.valid = null
    validation.error = ''
    validation.next_runs = []
    return
  }
  validation.checking = true
  try {
    const res = await api('GET', `/api/schedule/validate?schedule=${encodeURIComponent(form.schedule.trim())}`)
    if (seq !== valSeq) return
    validation.valid = !!res.valid
    validation.error = res.error || ''
    validation.next_runs = res.next_runs || []
    validation.timezone = res.timezone || ''
  } catch (e) {
    if (seq !== valSeq) return
    validation.valid = false
    validation.error = e.message
    validation.next_runs = []
  } finally {
    if (seq === valSeq) validation.checking = false
  }
}
watch(
  () => form.schedule,
  () => {
    clearTimeout(valTimer)
    validation.checking = true
    valTimer = setTimeout(validateSchedule, 350)
  },
)
onMounted(validateSchedule)
onBeforeUnmount(() => clearTimeout(valTimer))

// шаблоны игнорирования
const ignoreTemplates = [
  {
    key: 'temp',
    label: 'Временные файлы',
    masks: [
      '*.tmp', '*.temp', '*.bak', '*.old', '*.orig', '*.swp', '*.swo', '*~',
      '~$*', '*.part', '*.crdownload', 'Thumbs.db', 'desktop.ini',
    ],
  },
  {
    key: 'video',
    label: 'Видео',
    masks: [
      '*.mp4', '*.mkv', '*.avi', '*.mov', '*.wmv', '*.flv', '*.webm',
      '*.m4v', '*.mpg', '*.mpeg', '*.m2ts', '*.3gp', '*.vob',
    ],
  },
  {
    key: 'audio',
    label: 'Аудио',
    masks: [
      '*.mp3', '*.wav', '*.flac', '*.aac', '*.ogg', '*.wma', '*.m4a',
      '*.opus', '*.ape', '*.aiff', '*.midi',
    ],
  },
  {
    key: 'media',
    label: 'Мультимедиа (видео и аудио)',
    masks: [
      '*.mp4', '*.mkv', '*.avi', '*.mov', '*.wmv', '*.flv', '*.webm',
      '*.m4v', '*.mpg', '*.mpeg', '*.m2ts', '*.3gp', '*.vob',
      '*.mp3', '*.wav', '*.flac', '*.aac', '*.ogg', '*.wma', '*.m4a',
      '*.opus', '*.ape', '*.aiff', '*.midi',
    ],
  },
]
function currentMasks() {
  return lines(form.excludeMasksText)
}
function templateApplied(t) {
  const cur = new Set(currentMasks())
  return t.masks.every((m) => cur.has(m))
}
function applyTemplate(t) {
  const existing = currentMasks()
  const seen = new Set(existing)
  for (const m of t.masks) {
    if (!seen.has(m)) {
      existing.push(m)
      seen.add(m)
    }
  }
  form.excludeMasksText = existing.join('\n')
}

// сохранение
const busy = ref(false)
const err = ref('')
function lines(text) {
  return String(text || '')
    .split(/\r?\n/)
    .map((s) => s.trim())
    .filter(Boolean)
}

async function submit() {
  if (busy.value) return
  err.value = ''
  if (!form.name.trim()) {
    err.value = 'Укажите имя задания.'
    return
  }
  if (!form.folders.length) {
    err.value = 'Добавьте хотя бы одну исходную папку.'
    return
  }
  if (!form.schedule.trim()) {
    err.value = 'Укажите расписание.'
    return
  }
  if (!(form.maxFull >= 1)) {
    err.value = 'MaxFull должен быть не меньше 1.'
    return
  }
  if (!(form.maxDiff >= 0)) {
    err.value = 'MaxDiff должен быть не меньше 0.'
    return
  }
  if (!(form.deepVerifyEvery >= 0)) {
    err.value = 'Глубокая проверка должна быть не меньше 0.'
    return
  }
  const payload = {
    name: form.name.trim(),
    folders: form.folders.map((s) => s.trim()).filter(Boolean),
    exclude_masks: lines(form.excludeMasksText),
    exclude_paths: lines(form.excludePathsText),
    preset: form.preset,
    deep_verify_every: Number(form.deepVerifyEvery) || 0,
    schedule: form.schedule.trim(),
    max_full: Number(form.maxFull),
    max_diff: Number(form.maxDiff),
    full_on_weekend: !!form.fullOnWeekend,
    enabled: !!form.enabled,
  }
  busy.value = true
  try {
    let res
    if (props.job) {
      res = await api('PUT', `/api/jobs/${encodeURIComponent(props.job.id)}`, payload)
    } else {
      res = await api('POST', `/api/clients/${encodeURIComponent(props.client.id)}/jobs`, payload)
    }
    emit('saved', res.job, !props.job)
  } catch (e) {
    err.value = e.message
  } finally {
    busy.value = false
  }
}
</script>
