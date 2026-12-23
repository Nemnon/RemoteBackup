<template>
  <div v-if="authed === null" class="login-wrap">
    <div class="spinner" style="width: 28px; height: 28px"></div>
  </div>

  <Login v-else-if="!authed" @success="onLogin" />

  <div v-else class="app-shell">
    <header class="topbar">
      <div class="brand">
        <span class="brand-logo">
          <svg width="17" height="17" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round">
            <path d="M7 18a5 5 0 0 1-.8-9.9A6 6 0 0 1 17.7 9 4.5 4.5 0 0 1 17 18H7Z" />
            <path d="M12 12v5m0 0-2-2m2 2 2-2" />
          </svg>
        </span>
        <span class="brand-text">Remote Backup</span>
      </div>
      <nav class="nav">
        <button type="button" :class="{ active: tab === 'overview' }" @click="tab = 'overview'">
          <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect x="3" y="3" width="7" height="7" rx="1.5"/><rect x="14" y="3" width="7" height="7" rx="1.5"/><rect x="3" y="14" width="7" height="7" rx="1.5"/><rect x="14" y="14" width="7" height="7" rx="1.5"/></svg>
          Обзор
        </button>
        <button type="button" :class="{ active: tab === 'clients' }" @click="tab = 'clients'">
          <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect x="3" y="4" width="18" height="12" rx="2"/><path d="M8 20h8M12 16v4"/></svg>
          Клиенты
        </button>
        <button type="button" :class="{ active: tab === 'restore' }" @click="tab = 'restore'">
          <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V7Z"/></svg>
          Восстановление
        </button>
      </nav>
      <div class="topbar-right">
        <span class="live-pill hide-sm" :title="'Общий размер сохранённых архивов на сервере: ' + fmtBytes(overview?.archives_size || 0)">
          Архивы: <strong>{{ fmtBytes(overview?.archives_size || 0) }}</strong>
        </span>
        <span class="live-pill hide-sm" :class="{ on: live }" :title="live ? 'Обновления от сервера поступают в реальном времени' : 'Переподключение к потоку событий'">
          <span class="dot"></span>{{ live ? 'Онлайн' : 'Нет связи' }}
        </span>
        <button class="btn ghost sm" type="button" :title="'Тема: ' + themeLabel + ' (нажмите, чтобы сменить)'" @click="cycleTheme">
          {{ themeIcon }}
        </button>
        <button class="btn sm" type="button" @click="logout">Выйти</button>
      </div>
    </header>

    <main class="page">
      <OverviewPage
        v-if="tab === 'overview'"
        :overview="overview"
        :tick="tick"
        :refresh="refreshNow"
        @open-client="openClient"
      />
      <ClientsPage
        v-else-if="tab === 'clients'"
        v-model:selected-client-id="selectedClientId"
        :overview="overview"
        :tick="tick"
        :refresh="refreshNow"
      />
      <RestorePage v-else v-model:selected-client-id="selectedClientId" :overview="overview" />
    </main>

    <div class="toasts">
      <div v-for="t in toasts" :key="t.id" class="toast" :class="t.kind">
        <span style="flex: 1 1 auto">{{ t.message }}</span>
        <button class="x" type="button" aria-label="Закрыть" @click="dismissToast(t.id)">✕</button>
      </div>
    </div>
  </div>
</template>

<script setup>
import { ref, computed, onMounted, onBeforeUnmount, watch } from 'vue'
import { api, fmtBytes } from './api'
import { toasts, dismissToast } from './toast'
import Login from './components/Login.vue'
import OverviewPage from './components/OverviewPage.vue'
import ClientsPage from './components/ClientsPage.vue'
import RestorePage from './components/RestorePage.vue'

const authed = ref(null)
const tab = ref('overview')
const overview = ref(null)
const tick = ref(0)
const live = ref(false)
// Выбранный клиент общий для вкладок «Обзор», «Клиенты» и «Восстановление».
const selectedClientId = ref(null)

// Клик по карточке на обзоре открывает клиента на вкладке «Клиенты».
function openClient(id) {
  if (!id) return
  selectedClientId.value = id
  tab.value = 'clients'
}

let es = null
let refreshTimer = null
let refreshInFlight = false
let refreshAgain = false
let sseRetry = null
let pollTimer = null
let lastRefreshAt = 0
const REFRESH_MIN_MS = 3000
const PERIODIC_REFRESH_MS = 5000

// ---------- тема ----------
const theme = ref('auto')
try {
  const saved = localStorage.getItem('rb_theme')
  if (saved === 'light' || saved === 'dark' || saved === 'auto') theme.value = saved
} catch (e) {}

const themeLabel = computed(() => ({ auto: 'как в системе', dark: 'тёмная', light: 'светлая' })[theme.value])
const themeIcon = computed(() => ({ auto: '◐ Авто', dark: '☾ Тёмная', light: '☀ Светлая' })[theme.value])

function applyTheme() {
  const root = document.documentElement
  if (theme.value === 'auto') delete root.dataset.theme
  else root.dataset.theme = theme.value
  try {
    localStorage.setItem('rb_theme', theme.value)
  } catch (e) {}
}
function cycleTheme() {
  theme.value = theme.value === 'auto' ? 'dark' : theme.value === 'dark' ? 'light' : 'auto'
  applyTheme()
}
applyTheme()

// ---------- обзор / SSE ----------
async function loadOverview() {
  if (refreshInFlight) {
    refreshAgain = true
    return
  }
  refreshInFlight = true
  try {
    const data = await api('GET', '/api/overview')
    overview.value = data
    if (selectedClientId.value && !(data.clients || []).some((c) => c.id === selectedClientId.value)) {
      selectedClientId.value = null
    }
    refreshAgain = false
  } catch (e) {
    if (e.status === 401) {
      authed.value = false
    } else if (e.status !== 0) {
      // оставляем прежние данные; временные ошибки игнорируем
    }
  } finally {
    refreshInFlight = false
    if (refreshAgain) {
      refreshAgain = false
      scheduleRefresh(50)
    }
  }
}

// Автоматические обновления по событиям SSE (и страховочный опрос) объединяются
// и выполняются не чаще раза в REFRESH_MIN_MS, чтобы не нагружать сервер.
function scheduleRefresh(delay = 0) {
  if (refreshTimer) return
  const wait = Math.max(delay, REFRESH_MIN_MS - (Date.now() - lastRefreshAt))
  refreshTimer = setTimeout(async () => {
    refreshTimer = null
    await loadOverview()
    tick.value++
    lastRefreshAt = Date.now()
  }, wait)
}

async function refreshNow() {
  clearTimeout(refreshTimer)
  refreshTimer = null
  await loadOverview()
  tick.value++
  lastRefreshAt = Date.now()
}

function stopPolling() {
  if (pollTimer) {
    clearInterval(pollTimer)
    pollTimer = null
  }
}

// Периодическое обновление нужно и при живом SSE: события приходят только при
// изменениях на сервере, а относительное время и «последний опрос» на карточках
// должны обновляться и в простое; заодно это страховка при зависшем SSE.
function startPolling() {
  stopPolling()
  pollTimer = setInterval(() => {
    if (authed.value) scheduleRefresh(0)
  }, PERIODIC_REFRESH_MS)
}

function closeEvents() {
  if (es) {
    es.close()
    es = null
  }
  clearTimeout(sseRetry)
  stopPolling()
  live.value = false
}

function connectEvents() {
  closeEvents()
  startPolling()
  try {
    es = new EventSource('/api/events')
  } catch (e) {
    return
  }
  es.addEventListener('hello', () => {
    live.value = true
    scheduleRefresh(100)
  })
  es.addEventListener('update', () => {
    scheduleRefresh()
  })
  es.onerror = () => {
    live.value = false
    // EventSource переподключается сам; если соединение закрыто навсегда
    // (например, 401), создаём его заново с небольшой задержкой, пока
    // пользователь не вышел из системы.
    if (es && es.readyState === EventSource.CLOSED) {
      sseRetry = setTimeout(() => {
        if (authed.value) connectEvents()
      }, 3000)
    }
  }
}

async function onLogin() {
  authed.value = true
  await refreshNow()
  connectEvents()
}

async function logout() {
  try {
    await api('POST', '/api/logout')
  } catch (e) {
    // игнорируем
  }
  closeEvents()
  authed.value = false
  overview.value = null
  selectedClientId.value = null
}

function onUnauthorized() {
  if (authed.value) {
    closeEvents()
    authed.value = false
  }
}

watch(authed, (v) => {
  if (v === true && !es) {
    refreshNow()
    connectEvents()
  }
})

onMounted(async () => {
  window.addEventListener('rb-unauthorized', onUnauthorized)
  try {
    const me = await api('GET', '/api/me')
    authed.value = !!me.authenticated
    if (authed.value) {
      await refreshNow()
      connectEvents()
    }
  } catch (e) {
    authed.value = false
  }
})

onBeforeUnmount(() => {
  window.removeEventListener('rb-unauthorized', onUnauthorized)
  closeEvents()
  clearTimeout(refreshTimer)
})
</script>
