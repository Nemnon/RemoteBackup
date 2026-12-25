<template>
  <div class="client-detail">
    <div class="client-header">
      <div class="col" style="gap: 6px; flex: 1 1 260px">
        <div class="title">
          <span class="dot-ind" :class="client.online ? 'on' : 'off'" style="width: 10px; height: 10px"></span>
          <h2>{{ client.name }}</h2>
          <span v-if="!client.enabled" class="badge bad">Отключён</span>
          <span v-else-if="client.online" class="badge ok">В сети</span>
          <span v-else class="badge muted">Не в сети</span>
          <span v-if="client.active_run" class="badge accent">
            {{ RUN_STATUS[client.active_run.status]?.label || client.active_run.status }}
          </span>
        </div>
        <div class="soft small">
          <code>{{ client.id }}</code>
          <span v-if="client.hostname"> · {{ client.hostname }}</span>
          <span v-if="client.ip" :title="'IPv4-адрес клиента'"> · {{ client.ip }}</span>
          <span v-if="client.os"> · {{ client.os }}/{{ client.arch }}</span>
          <span v-if="client.version"> · v{{ client.version }}</span>
        </div>
      </div>
      <div class="row wrap">
        <button class="btn sm" type="button" @click="$emit('edit')">Изменить</button>
        <button class="btn sm danger" type="button" @click="$emit('delete')">Удалить</button>
      </div>
    </div>

    <div class="kv-grid">
      <div class="kv">
        <div class="k">Последняя активность</div>
        <div class="v" :title="fmtTime(client.last_seen_at)">{{ fmtTimeMin(client.last_seen_at) }} <span class="muted small">({{ fmtRel(client.last_seen_at) }})</span></div>
      </div>
      <div class="kv">
        <div class="k">Последний опрос</div>
        <div class="v" :title="fmtTime(client.last_poll_at)">{{ fmtTimeMin(client.last_poll_at) }} <span class="muted small">({{ fmtRel(client.last_poll_at) }})</span></div>
      </div>
      <div class="kv">
        <div class="k">Разрешённые корни</div>
        <div class="v">
          <span v-if="!client.roots || !client.roots.length" class="muted">ещё не сообщены</span>
          <span v-for="r in client.roots || []" :key="r.path" class="chip" style="margin: 0 4px 4px 0" :title="r.label">{{ r.path }}</span>
        </div>
      </div>
      <div class="kv">
        <div class="k">Временная папка архивов</div>
        <div class="v">
          <code v-if="client.temp_dir">{{ client.temp_dir }}</code>
          <span v-else class="muted">автопоиск</span>
        </div>
      </div>
      <div class="kv">
        <div class="k">Задания / архивы</div>
        <div class="v">{{ jobs.length }} {{ pluralJobs(jobs.length) }}</div>
      </div>
    </div>

    <div v-if="client.update_state" style="padding: 0 18px 14px">
      <UpdateStatus :client="client" />
    </div>

    <div v-if="client.last_error" style="padding: 0 18px 14px">
      <div class="form-error">Ошибка клиента: {{ client.last_error }}</div>
    </div>

    <!-- активный запуск клиента -->
    <div v-if="client.active_run" style="padding: 0 18px 16px">
      <div class="run-banner" :class="{ failed: client.active_run.status === 'failed' }">
        <div class="row wrap">
          <strong>Активный запуск</strong>
          <span class="badge info">{{ RUN_STATUS[client.active_run.status]?.label || client.active_run.status }}</span>
          <span class="badge" :class="client.active_run.type">{{ typeLabel(client.active_run.type) }}</span>
          <span class="soft small">{{ jobName(client.active_run.job_id) }} · {{ phaseLabel(client.active_run) }}</span>
          <div class="spacer"></div>
          <span class="muted small">{{ elapsed(client.active_run) }}</span>
          <button
            class="btn sm danger"
            type="button"
            :disabled="cancellingId === client.active_run.id"
            @click="cancelRun(client.active_run)"
          >
            <span v-if="cancellingId === client.active_run.id" class="spinner" style="width: 12px; height: 12px"></span>
            Отменить запуск
          </button>
        </div>
        <RunProgress :run="client.active_run" />
        <div v-if="client.active_run.error" class="form-error">{{ client.active_run.error }}</div>
      </div>
    </div>

    <!-- задания -->
    <div class="jobs-section">
      <div class="section-title">
        <h3>Задания</h3>
        <span class="count">{{ jobs.length }}</span>
        <div class="spacer"></div>
        <button class="btn primary sm" type="button" @click="jobEditorOpen = true">+ Добавить задание</button>
      </div>

      <div class="jobs-scroll">
        <div v-if="!jobs.length" class="empty-state card" style="padding: 28px">
          <h3>Задания не настроены</h3>
          <div>Создайте задание, чтобы архивировать папки этого клиента по расписанию.</div>
          <button class="btn primary sm" type="button" @click="jobEditorOpen = true">+ Добавить задание</button>
        </div>

        <div class="jobs-list">
          <article v-for="job in jobs" :key="job.id" class="job-card" :class="{ expanded: isJobExpanded(job) }">
            <div class="job-head">
              <button
                class="job-toggle"
                type="button"
                :aria-expanded="isJobExpanded(job)"
                :title="isJobExpanded(job) ? 'Свернуть задание' : 'Развернуть задание'"
                @click="toggleJob(job)"
              >
                {{ isJobExpanded(job) ? '▾' : '▸' }}
              </button>
              <div class="job-summary" @click="toggleJob(job)">
                <div class="job-title">
                  <h4>{{ job.name }}</h4>
                  <span v-if="!job.enabled" class="badge bad">Отключено</span>
                  <span v-if="job.force_full" class="badge warn">Ожидается полный архив</span>
                  <span v-if="job.active_run" class="badge accent">{{ RUN_STATUS[job.active_run.status]?.label || job.active_run.status }}</span>
                  <span
                    v-else-if="lastRun(job)"
                    class="badge"
                    :class="RUN_STATUS[lastRun(job).status]?.tone || 'muted'"
                    :title="'Последний запуск: ' + fmtTime(lastRun(job).started_at || lastRun(job).created_at)"
                  >{{ RUN_STATUS[lastRun(job).status]?.label || lastRun(job).status }}</span>
                </div>
                <div class="soft small">
                  <code>{{ job.schedule }}</code>
                  · следующий запуск {{ fmtTime(job.next_run_at) }} <span class="muted">({{ fmtRel(job.next_run_at) }})</span>
                  · полных: {{ job.archives_full || 0 }}, диф: {{ job.archives_diff || 0 }}
                </div>
              </div>
              <div class="row wrap job-actions">
                <button class="btn sm primary" type="button" :disabled="!!job.active_run || busyId === job.id" @click="runNow(job)" :title="job.active_run ? 'У задания уже есть активный запуск' : 'Поставить запуск задания в очередь'">
                  Запустить
                </button>
                <button class="btn sm" type="button" :disabled="busyId === job.id" @click="toggleForceFull(job)">
                  {{ job.force_full ? 'Снять полный' : 'Полный архив' }}
                </button>
                <button class="btn sm" type="button" @click="editJob(job)">Изменить</button>
                <button class="btn sm danger" type="button" :disabled="busyId === job.id" @click="deleteJob(job)">Удалить</button>
              </div>
            </div>

            <!-- свёрнутый режим: компактный статус активного запуска -->
            <div v-if="!isJobExpanded(job) && job.active_run" class="job-mini-run">
              <div class="row wrap" style="gap: 6px">
                <span class="badge" :class="job.active_run.type">{{ typeLabel(job.active_run.type) }}</span>
                <span class="soft small">{{ phaseLabel(job.active_run) }} · {{ triggerLabel(job.active_run.trigger) }}</span>
                <div class="spacer"></div>
                <span class="muted small">{{ elapsed(job.active_run) }}</span>
                <button
                  class="btn sm danger"
                  type="button"
                  :disabled="cancellingId === job.active_run.id"
                  @click="cancelRun(job.active_run)"
                >
                  Отменить
                </button>
              </div>
              <RunProgress :run="job.active_run" />
              <div v-if="job.active_run.error" class="form-error">{{ job.active_run.error }}</div>
            </div>

            <div v-if="isJobExpanded(job)" class="job-body">
              <div v-if="detail(job).active_run" class="run-banner" :class="{ failed: detail(job).active_run.status === 'failed' }">
                <div class="row wrap">
                  <span class="badge info">{{ RUN_STATUS[detail(job).active_run.status]?.label || detail(job).active_run.status }}</span>
                  <span class="badge" :class="detail(job).active_run.type">{{ typeLabel(detail(job).active_run.type) }}</span>
                  <span class="soft small">{{ phaseLabel(detail(job).active_run) }} · {{ triggerLabel(detail(job).active_run.trigger) }}</span>
                  <div class="spacer"></div>
                  <span class="muted small">{{ elapsed(detail(job).active_run) }}</span>
                  <button
                    class="btn sm danger"
                    type="button"
                    :disabled="cancellingId === detail(job).active_run.id"
                    @click="cancelRun(detail(job).active_run)"
                  >
                    <span v-if="cancellingId === detail(job).active_run.id" class="spinner" style="width: 12px; height: 12px"></span>
                    Отменить запуск
                  </button>
                </div>
                <RunProgress :run="detail(job).active_run" />
                <div v-if="detail(job).active_run.error" class="form-error">{{ detail(job).active_run.error }}</div>
              </div>

              <div class="job-props">
                <div class="job-prop">
                  <div class="k">Исходные папки</div>
                  <div class="v">
                    <span v-for="f in job.folders || []" :key="f" class="chip" style="margin: 0 4px 4px 0">{{ f }}</span>
                    <span v-if="!(job.folders || []).length" class="muted">нет</span>
                  </div>
                </div>
                <div class="job-prop">
                  <div class="k">Хранение</div>
                  <div class="v">
                    Полных архивов: {{ job.max_full }} · Diff на полный: {{ job.max_diff }}
                    <span v-if="job.max_diff === 0" class="muted">(только полные)</span>
                  </div>
                </div>
                <div class="job-prop">
                  <div class="k">Сжатие</div>
                  <div class="v">
                    {{ presetLabel(job.preset) }}
                    <span v-if="job.deep_verify_every"> · глубокая проверка каждые {{ job.deep_verify_every }}</span>
                  </div>
                </div>
                <div class="job-prop">
                  <div class="k">Маски исключений</div>
                  <div class="v">
                    <ChipList :items="job.exclude_masks || []" />
                  </div>
                </div>
                <div class="job-prop">
                  <div class="k">Исключить полные пути</div>
                  <div class="v">
                    <ChipList :items="job.exclude_paths || []" />
                  </div>
                </div>
              </div>

              <div v-if="(detail(job).archives || []).length">
                <div class="k" style="font-size: 11px; text-transform: uppercase; letter-spacing: 0.05em; color: var(--text-dim); font-weight: 600; margin-bottom: 4px">
                  Хранимая цепочка архивов ({{ detail(job).archives.length }})
                </div>
                <table class="archive-table">
                  <thead>
                    <tr>
                      <th>Тип</th>
                      <th>Создан</th>
                      <th>Размер</th>
                      <th>Файлов</th>
                      <th>Основа</th>
                      <th>SHA-256</th>
                    </tr>
                  </thead>
                  <tbody>
                    <tr v-for="a in detail(job).archives" :key="a.id">
                      <td><span class="badge" :class="a.type">{{ a.type === 'full' ? 'Полный' : 'Diff' }}</span></td>
                      <td class="nowrap">{{ fmtTime(a.published_at || a.created_at) }}</td>
                      <td class="nowrap">{{ fmtBytes(a.size) }}</td>
                      <td>{{ a.file_count }}</td>
                      <td><code v-if="a.base_archive_id" :title="a.base_archive_id">{{ a.base_archive_id }}</code><span v-else class="muted">—</span></td>
                      <td><code :title="a.sha256">{{ (a.sha256 || '').slice(0, 12) }}…</code></td>
                    </tr>
                  </tbody>
                </table>
              </div>
              <div v-else class="form-hint">Опубликованных архивов пока нет.</div>
            </div>
          </article>
        </div>
      </div>
    </div>

    <!-- история запусков -->
    <div class="history-section">
      <div class="section-title">
        <button
          class="job-toggle"
          type="button"
          :aria-expanded="historyOpen"
          :title="historyOpen ? 'Свернуть историю запусков' : 'Развернуть историю запусков'"
          @click="historyOpen = !historyOpen"
        >
          {{ historyOpen ? '▾' : '▸' }}
        </button>
        <h3 style="cursor: pointer; user-select: none" @click="historyOpen = !historyOpen">История запусков</h3>
        <span class="count">{{ runs.length }}</span>
      </div>
      <template v-if="historyOpen">
      <div v-if="!runs.length" class="form-hint">Запусков ещё не было.</div>
      <div v-else class="runs-scroll">
        <table class="runs-table">
          <thead>
            <tr>
              <th>Начат</th>
              <th>Задание</th>
              <th>Причина</th>
              <th>Тип</th>
              <th>Статус</th>
              <th>Результат</th>
              <th>Ошибка</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="r in visibleRuns" :key="r.id">
              <td class="nowrap" :title="fmtTime(r.started_at || r.created_at)">{{ fmtTime(r.started_at || r.created_at) }}</td>
              <td>{{ jobName(r.job_id) }}</td>
              <td>{{ triggerLabel(r.trigger) }}</td>
              <td><span class="badge" :class="r.type">{{ typeLabel(r.type) || '—' }}</span></td>
              <td><span class="badge" :class="RUN_STATUS[r.status]?.tone || 'muted'">{{ RUN_STATUS[r.status]?.label || r.status }}</span></td>
              <td class="nowrap">
                <template v-if="r.status === 'published'">{{ fmtDuration((r.finished_at || r.created_at) - (r.started_at || r.created_at)) }}</template>
                <template v-else-if="r.phase">{{ phaseLabel(r) }}</template>
                <template v-else>—</template>
              </td>
              <td class="err">
                <div v-if="r.error || r.warnings_count" class="row wrap" style="gap: 4px">
                  <button
                    v-if="r.error"
                    type="button"
                    class="badge bad badge-btn"
                    title="Показать подробности ошибки"
                    @click="openRunDetails(r)"
                  >
                    Ошибки
                  </button>
                  <button
                    v-if="r.warnings_count"
                    type="button"
                    class="badge warn badge-btn"
                    :title="'Показать предупреждения (' + r.warnings_count + ')'"
                    @click="openRunDetails(r)"
                  >
                    Предупреждения ({{ r.warnings_count }})
                  </button>
                </div>
              </td>
            </tr>
          </tbody>
        </table>
        <button v-if="runs.length > runLimit" class="btn ghost sm" type="button" style="margin-top: 6px" @click="runLimit += 30">
          Показать ещё (осталось {{ runs.length - runLimit }})
        </button>
      </div>
      </template>
    </div>

    <JobEditor
      v-if="jobEditorOpen"
      :client="client"
      :job="editingJob"
      @close="closeJobEditor"
      @saved="onJobSaved"
    />

    <Modal v-if="runModal" :title="runModalTitle" size="xwide" @close="closeRunDetails">
      <div v-if="runLoading" class="row" style="gap: 8px">
        <span class="spinner"></span> Загрузка подробностей…
      </div>
      <div v-else-if="runLoadErr" class="form-error">{{ runLoadErr }}</div>
      <div v-else-if="runFull" class="col" style="gap: 12px">
        <div class="row wrap small muted" style="gap: 8px">
          <span class="badge" :class="RUN_STATUS[runFull.status]?.tone || 'muted'">
            {{ RUN_STATUS[runFull.status]?.label || runFull.status }}
          </span>
          <span v-if="runFull.type" class="badge" :class="runFull.type">{{ typeLabel(runFull.type) }}</span>
          <span>{{ triggerLabel(runFull.trigger) }}</span>
          <span>· начат {{ fmtTime(runFull.started_at || runFull.created_at) }}</span>
          <span v-if="runFull.finished_at">· завершён {{ fmtTime(runFull.finished_at) }}</span>
        </div>
        <div v-if="runFull.error">
          <div class="run-details-title">Ошибка</div>
          <pre class="run-details-text error">{{ runFull.error }}</pre>
        </div>
        <div v-if="(runFull.warnings || []).length">
          <div class="run-details-title">Предупреждения ({{ runFull.warnings.length }})</div>
          <pre class="run-details-text">{{ runFull.warnings.join('\n') }}</pre>
        </div>
        <div v-if="!runFull.error && !(runFull.warnings || []).length" class="form-hint">
          Ошибок и предупреждений у запуска нет.
        </div>
      </div>
    </Modal>
  </div>
</template>

<script setup>
import { ref, computed, watch, onBeforeUnmount } from 'vue'
import { api, fmtBytes, fmtTime, fmtTimeMin, fmtRel, fmtDuration, RUN_STATUS, PHASE } from '../api'
import { toast } from '../toast'
import JobEditor from './JobEditor.vue'
import Modal from './Modal.vue'
import RunProgress from './RunProgress.vue'
import ChipList from './ChipList.vue'
import UpdateStatus from './UpdateStatus.vue'

const props = defineProps({
  client: { type: Object, required: true },
  runs: { type: Array, default: () => [] },
  tick: { type: Number, default: 0 },
  refresh: { type: Function, required: true },
})
defineEmits(['edit', 'delete'])

const jobs = computed(() => props.client.jobs || [])
const runLimit = ref(30)
const visibleRuns = computed(() => props.runs.slice(0, runLimit.value))
// Свёрнутые/развёрнутые задания: по умолчанию все свёрнуты.
const expandedJobs = ref({})
// История запусков по умолчанию свёрнута.
const historyOpen = ref(false)
// Карточка задания (архивы и активный запуск) загружается только для
// развёрнутых заданий через GET /api/jobs/{id}.
const jobDetails = ref({})
let detailSeq = {}
async function loadJobDetail(id) {
  const seq = (detailSeq[id] || 0) + 1
  detailSeq[id] = seq
  try {
    const data = await api('GET', `/api/jobs/${encodeURIComponent(id)}`)
    if (detailSeq[id] !== seq || !data?.job) return
    jobDetails.value = { ...jobDetails.value, [id]: data.job }
  } catch (e) {
    // оставляем краткие данные задания
  }
}
function detail(job) {
  return jobDetails.value[job.id] || job
}
function isJobExpanded(job) {
  return !!expandedJobs.value[job.id]
}
function toggleJob(job) {
  const next = { ...expandedJobs.value }
  if (next[job.id]) delete next[job.id]
  else {
    next[job.id] = true
    loadJobDetail(job.id)
  }
  expandedJobs.value = next
}
watch(
  () => props.tick,
  () => {
    for (const id of Object.keys(expandedJobs.value)) loadJobDetail(id)
  },
)
function lastRun(job) {
  return job.last_run || null
}

// Подробности запуска (полный текст ошибки и предупреждений) загружаются
// только по клику на значок в истории запусков.
const runModal = ref(null)
const runFull = ref(null)
const runLoading = ref(false)
const runLoadErr = ref('')
let runSeq = 0
const runModalTitle = computed(() => {
  const r = runModal.value
  if (!r) return ''
  return `Запуск задания «${jobName(r.job_id)}» от ${fmtTime(r.created_at)}`
})
async function openRunDetails(r) {
  const seq = ++runSeq
  runModal.value = r
  runFull.value = null
  runLoadErr.value = ''
  runLoading.value = true
  try {
    const data = await api('GET', `/api/runs/${encodeURIComponent(r.id)}`)
    if (seq !== runSeq) return
    runFull.value = data.run
  } catch (e) {
    if (seq !== runSeq) return
    runLoadErr.value = e.message
  } finally {
    if (seq === runSeq) runLoading.value = false
  }
}
function closeRunDetails() {
  runSeq++
  runModal.value = null
  runFull.value = null
  runLoadErr.value = ''
  runLoading.value = false
}
watch(
  () => props.client.id,
  () => {
    runLimit.value = 30
    expandedJobs.value = {}
    historyOpen.value = false
    jobDetails.value = {}
    detailSeq = {}
  },
)

function jobName(id) {
  const j = jobs.value.find((x) => x.id === id)
  return j ? j.name : id
}
function typeLabel(t) {
  if (!t) return ''
  return t === 'full' ? 'полный' : t === 'diff' ? 'дифференциальный' : t
}
function triggerLabel(t) {
  if (!t) return ''
  const map = {
    schedule: 'по расписанию',
    manual: 'вручную',
    missed: 'пропущенный',
    catchup: 'догоняющий',
    retry: 'повтор',
  }
  return map[t] || t
}
function statusLabel(s) {
  return RUN_STATUS[s]?.label || s
}
function phaseLabel(run) {
  if (!run) return ''
  return PHASE[run.phase] || run.phase || 'запуск'
}
function presetLabel(p) {
  return { fast: 'Быстрый', balanced: 'Сбалансированный', max: 'Максимальный' }[p] || p || 'Сбалансированный'
}
function pluralJobs(n) {
  const m10 = n % 10
  const m100 = n % 100
  if (m10 === 1 && m100 !== 11) return 'задание'
  if (m10 >= 2 && m10 <= 4 && (m100 < 12 || m100 > 14)) return 'задания'
  return 'заданий'
}
function elapsed(run) {
  if (!run) return ''
  const start = run.started_at || run.dispatched_at || run.created_at
  if (!start) return ''
  const end = run.finished_at || Date.now()
  // Пересчитываем на каждом тике, чтобы таймер примерно соответствовал
  // реальному времени (обзор сервера обновляется примерно раз за опрос).
  void props.client.last_poll_at
  return fmtDuration(Math.max(0, end - start))
}

// ---------- действия с заданиями ----------
const busyId = ref(null)
const cancellingId = ref(null)
async function cancelRun(run) {
  if (!run || cancellingId.value) return
  const ok = window.confirm(
    `Отменить запуск задания «${jobName(run.job_id)}» на клиенте «${props.client.name}»?\n\nНезавершённый архив будет отброшен, запуск завершится с ошибкой «отменено администратором».`,
  )
  if (!ok) return
  cancellingId.value = run.id
  try {
    await api('POST', `/api/runs/${encodeURIComponent(run.id)}/cancel`)
    toast('Запуск отменён', 'ok', 2500)
    await props.refresh()
  } catch (e) {
    toast(e.message, 'bad', 4000)
  } finally {
    cancellingId.value = null
  }
}
async function runNow(job) {
  busyId.value = job.id
  try {
    const res = await api('POST', `/api/jobs/${encodeURIComponent(job.id)}/run`)
    toast(`Запуск задания «${job.name}» поставлен в очередь (${typeLabel(res.run?.type) || 'запуск'})`, 'ok', 3000)
    await props.refresh()
  } catch (e) {
    toast(e.message, 'bad')
  } finally {
    busyId.value = null
  }
}
async function toggleForceFull(job) {
  busyId.value = job.id
  try {
    await api('POST', `/api/jobs/${encodeURIComponent(job.id)}/force-full`, { force: !job.force_full })
    toast(job.force_full ? 'Принудительный полный архив снят' : 'Следующий запуск будет полным архивом', 'ok', 3000)
    await props.refresh()
  } catch (e) {
    toast(e.message, 'bad')
  } finally {
    busyId.value = null
  }
}
async function deleteJob(job) {
  if (!window.confirm(`Удалить задание «${job.name}» вместе со всеми его архивами и записями индекса? Это действие нельзя отменить.`)) return
  busyId.value = job.id
  try {
    await api('DELETE', `/api/jobs/${encodeURIComponent(job.id)}`)
    toast(`Задание «${job.name}» удалено`, 'ok', 3000)
    await props.refresh()
  } catch (e) {
    toast(e.message, 'bad')
  } finally {
    busyId.value = null
  }
}

// ---------- редактор задания ----------
const jobEditorOpen = ref(false)
const editingJob = ref(null)
function editJob(job) {
  editingJob.value = job
  jobEditorOpen.value = true
}
function closeJobEditor() {
  jobEditorOpen.value = false
  editingJob.value = null
}
async function onJobSaved(job, created) {
  closeJobEditor()
  toast(created ? `Задание «${job.name}» создано` : `Задание «${job.name}» сохранено`, 'ok', 3000)
  await props.refresh()
}
onBeforeUnmount(() => {})
</script>
