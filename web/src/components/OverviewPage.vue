<template>
  <div class="overview-page">
    <div class="overview-top">
      <div class="section-title" style="margin-bottom: 0">
        <h2>Обзор</h2>
        <span class="count">{{ clients.length }}</span>
      </div>
      <div class="overview-stats">
        <span class="stat-pill">
          <span class="dot-ind on" style="width: 7px; height: 7px"></span>
          В сети <strong>{{ stats.online }}</strong> из {{ clients.length }}
        </span>
        <span class="stat-pill" :class="{ active: stats.active > 0 }">Активных запусков <strong>{{ stats.active }}</strong></span>
        <span class="stat-pill" :class="{ bad: stats.problems > 0 }">С ошибками <strong>{{ stats.problems }}</strong></span>
      </div>
    </div>

    <div class="overview-scroll">
      <div v-if="!clients.length" class="panel">
        <div class="empty-state">
          <h3>Клиентов пока нет</h3>
          <div>Запустите клиент с параметром <code>-server</code> — он автоматически зарегистрируется и появится здесь.</div>
        </div>
      </div>

      <div v-else class="overview-grid">
        <article
          v-for="c in sortedClients"
          :key="c.id"
          class="overview-card"
          :class="{ busy: !!activeRun(c), problem: hasProblem(c), disabled: !c.enabled }"
          role="button"
          tabindex="0"
          @click="$emit('open-client', c.id)"
          @keydown.enter.prevent="$emit('open-client', c.id)"
          @keydown.space.prevent="$emit('open-client', c.id)"
        >
          <header class="ov-head">
            <span class="dot-ind" :class="c.online ? 'on' : 'off'"></span>
            <span class="ov-name" :title="c.name">{{ c.name }}</span>
            <span v-if="!c.enabled" class="badge bad">Отключён</span>
            <span v-else-if="c.online" class="badge ok">В сети</span>
            <span v-else class="badge muted">Не в сети</span>
          </header>

          <div class="ov-meta">
            <span>{{ c.hostname || 'хост неизвестен' }}</span>
            <span v-if="c.os">· {{ c.os }}/{{ c.arch }}</span>
            <span v-if="c.version">· v{{ c.version }}</span>
          </div>

          <div v-if="activeRun(c)" class="ov-run">
            <div class="row wrap" style="gap: 6px">
              <span class="ov-job" :title="jobName(c, activeRun(c).job_id)">{{ jobName(c, activeRun(c).job_id) }}</span>
              <span v-if="activeRun(c).type" class="badge" :class="activeRun(c).type">{{ typeLabel(activeRun(c).type) }}</span>
              <span class="badge accent">{{ statusLabel(activeRun(c).status) }}</span>
            </div>
            <RunProgress :run="activeRun(c)" />
            <div class="row wrap small muted" style="gap: 6px">
              <span v-if="phaseLabel(activeRun(c))">{{ phaseLabel(activeRun(c)) }}</span>
              <span v-if="activeRun(c).trigger">· {{ triggerLabel(activeRun(c).trigger) }}</span>
              <div class="spacer"></div>
              <span>{{ elapsed(activeRun(c)) }}</span>
            </div>
            <div v-if="activeRun(c).error" class="ov-error" :title="activeRun(c).error">{{ shortText(activeRun(c).error) }}</div>
            <div v-if="activeRun(c).warnings_count > 0" class="ov-warn" title="Полный список предупреждений — в истории запусков клиента">
              Предупреждения: {{ activeRun(c).warnings_count }}
            </div>
            <div class="row wrap" style="margin-top: 2px">
              <button
                class="btn sm danger"
                type="button"
                :disabled="cancellingId === activeRun(c).id"
                @click.stop="cancelRun(c, activeRun(c))"
              >
                <span v-if="cancellingId === activeRun(c).id" class="spinner" style="width: 12px; height: 12px"></span>
                Отменить запуск
              </button>
              <div class="spacer"></div>
              <span class="small muted">начат {{ rel(activeRun(c).started_at || activeRun(c).created_at) }}</span>
            </div>
          </div>

          <div v-else-if="lastRun(c)" class="ov-last">
            <div class="row wrap" style="gap: 6px">
              <span class="badge" :class="RUN_STATUS[lastRun(c).status]?.tone || 'muted'">{{ statusLabel(lastRun(c).status) }}</span>
              <span class="small soft">{{ jobName(c, lastRun(c).job_id) }}</span>
              <div class="spacer"></div>
              <span class="small muted" :title="fmtTime(lastRun(c).finished_at || lastRun(c).started_at || lastRun(c).created_at)">
                {{ rel(lastRun(c).finished_at || lastRun(c).started_at || lastRun(c).created_at) }}
              </span>
            </div>
            <div v-if="lastRun(c).status === 'failed' && lastRun(c).error" class="ov-error" :title="lastRun(c).error">{{ shortText(lastRun(c).error) }}</div>
            <div v-else-if="lastRun(c).phase && lastRun(c).status !== 'published'" class="small muted">{{ phaseLabel(lastRun(c)) }}</div>
          </div>

          <div v-else class="ov-last">
            <span class="small muted">Запусков ещё не было</span>
          </div>

          <UpdateStatus :client="c" />

          <div v-if="c.last_error && !(activeRun(c) && activeRun(c).error)" class="ov-error" :title="c.last_error">Ошибка клиента: {{ shortText(c.last_error) }}</div>

          <footer class="ov-foot">
            <span>{{ c.job_count || 0 }} {{ pluralJobs(c.job_count || 0) }}</span>
            <span>· активность {{ rel(c.last_seen_at) }}</span>
            <div class="spacer"></div>
            <span class="ov-open">Открыть →</span>
          </footer>
        </article>
      </div>
    </div>
  </div>
</template>

<script setup>
import { computed, ref } from 'vue'
import { api, fmtRel, fmtTime, fmtDuration, RUN_STATUS, PHASE, sortClientsByName } from '../api'
import { toast } from '../toast'
import RunProgress from './RunProgress.vue'
import UpdateStatus from './UpdateStatus.vue'

const props = defineProps({
  overview: { type: Object, default: null },
  tick: { type: Number, default: 0 },
  refresh: { type: Function, required: true },
})
defineEmits(['open-client'])

const clients = computed(() => props.overview?.clients || [])

// Текущий запуск клиента: сервер отдаёт выполняющийся запуск в active_run,
// а поставленные в очередь — только в active_run задания; показываем и его.
function activeRun(c) {
  if (c.active_run) return c.active_run
  for (const j of c.jobs || []) {
    if (j.active_run) return j.active_run
  }
  return null
}

function lastRun(c) {
  let best = null
  for (const j of c.jobs || []) {
    const r = j.last_run
    if (r && (!best || (r.created_at || 0) > (best.created_at || 0))) best = r
  }
  return best
}

function hasProblem(c) {
  if (c.last_error) return true
  if (c.update_state === 'error') return true
  const ar = activeRun(c)
  if (ar && ar.error) return true
  const r = lastRun(c)
  return !!(r && r.status === 'failed' && r.error)
}

const sortedClients = computed(() => sortClientsByName(clients.value))

// Длинные ошибки и предупреждения на карточке обзора не должны раздувать
// плашку: показываем ограниченный текст, полный — в подсказке по наведению.
const CARD_TEXT_MAX = 240
function shortText(s) {
  s = String(s || '')
  return s.length > CARD_TEXT_MAX ? s.slice(0, CARD_TEXT_MAX).trimEnd() + '…' : s
}

const stats = computed(() => ({
  online: clients.value.filter((c) => c.online).length,
  active: clients.value.filter((c) => !!activeRun(c)).length,
  problems: clients.value.filter(hasProblem).length,
}))

function jobName(c, id) {
  const j = (c.jobs || []).find((x) => x.id === id)
  return j ? j.name : id || 'задание'
}
function statusLabel(s) {
  return RUN_STATUS[s]?.label || s
}
function typeLabel(t) {
  if (!t) return ''
  return t === 'full' ? 'полный' : t === 'diff' ? 'дифференциальный' : t
}
function phaseLabel(run) {
  if (!run || !run.phase) return ''
  return PHASE[run.phase] || run.phase
}
function triggerLabel(t) {
  const map = {
    schedule: 'по расписанию',
    manual: 'вручную',
    missed: 'пропущенный',
    catchup: 'догоняющий',
    retry: 'повтор',
  }
  return map[t] || t || ''
}
function pluralJobs(n) {
  const m10 = n % 10
  const m100 = n % 100
  if (m10 === 1 && m100 !== 11) return 'задание'
  if (m10 >= 2 && m10 <= 4 && (m100 < 12 || m100 > 14)) return 'задания'
  return 'заданий'
}
function rel(ms) {
  void props.tick
  return fmtRel(ms)
}
function elapsed(run) {
  if (!run) return ''
  void props.tick
  const start = run.started_at || run.dispatched_at || run.created_at
  if (!start) return ''
  const end = run.finished_at || Date.now()
  return fmtDuration(Math.max(0, end - start))
}

const cancellingId = ref(null)
async function cancelRun(c, run) {
  if (!run || cancellingId.value) return
  const ok = window.confirm(
    `Отменить запуск задания «${jobName(c, run.job_id)}» на клиенте «${c.name}»?\n\nНезавершённый архив будет отброшен, запуск завершится с ошибкой «отменено администратором».`,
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
</script>
