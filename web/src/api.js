// Тонкая обёртка над fetch для REST API сервера.
// Сессия администратора хранится в HttpOnly-cookie; изменяющие запросы должны
// нести заголовок X-Requested-With, который ожидает сервер.

export class ApiError extends Error {
  constructor(message, status) {
    super(message)
    this.name = 'ApiError'
    this.status = status
  }
}

export async function api(method, path, body) {
  const opts = {
    method,
    credentials: 'same-origin',
    headers: {},
  }
  if (method !== 'GET' && method !== 'HEAD') {
    opts.headers['X-Requested-With'] = 'remotebackup'
    if (body !== undefined) {
      opts.headers['Content-Type'] = 'application/json'
      opts.body = JSON.stringify(body)
    }
  }
  let res
  try {
    res = await fetch(path, opts)
  } catch (e) {
    throw new ApiError('Сервер недоступен', 0)
  }
  const text = await res.text()
  let data = null
  if (text) {
    try {
      data = JSON.parse(text)
    } catch (e) {
      data = { error: text }
    }
  }
  if (!res.ok) {
    if (res.status === 401) {
      window.dispatchEvent(new CustomEvent('rb-unauthorized'))
    }
    throw new ApiError((data && data.error) || `Запрос не выполнен (${res.status})`, res.status)
  }
  return data
}

export function fmtBytes(n) {
  if (n === null || n === undefined) return '—'
  n = Number(n)
  if (!isFinite(n)) return '—'
  if (n < 1024) return `${n} Б`
  const units = ['КиБ', 'МиБ', 'ГиБ', 'ТиБ', 'ПиБ']
  let v = n
  let i = -1
  do {
    v /= 1024
    i++
  } while (v >= 1024 && i < units.length - 1)
  return `${v >= 100 ? v.toFixed(0) : v >= 10 ? v.toFixed(1) : v.toFixed(2)} ${units[i]}`
}

export function fmtTime(ms) {
  if (!ms) return '—'
  try {
    return new Date(Number(ms)).toLocaleString('ru-RU')
  } catch (e) {
    return '—'
  }
}

// Время с точностью до минуты — для меток, которые обновляются вместе с
// опросом клиента и не должны «мельтешить» каждую секунду.
export function fmtTimeMin(ms) {
  if (!ms) return '—'
  try {
    return new Date(Number(ms)).toLocaleString('ru-RU', {
      year: 'numeric',
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
    })
  } catch (e) {
    return '—'
  }
}

export function fmtClock(ms) {
  if (!ms) return '—'
  try {
    return new Date(Number(ms)).toLocaleTimeString('ru-RU', { hour: '2-digit', minute: '2-digit', second: '2-digit' })
  } catch (e) {
    return '—'
  }
}

export function fmtRel(ms) {
  if (!ms) return 'никогда'
  const diff = Number(ms) - Date.now()
  const abs = Math.abs(diff)
  // Секунды намеренно не показываем: метки обновляются при каждом опросе и
  // иначе мигали бы между «только что» и «1 с назад».
  if (abs < 60000) return diff < 0 ? 'только что' : 'через минуту'
  const units = [
    ['д', 86400000],
    ['ч', 3600000],
    ['м', 60000],
  ]
  let text = 'только что'
  for (const [u, size] of units) {
    if (abs >= size) {
      const v = Math.round(abs / size)
      text = diff < 0 ? `${v} ${u} назад` : `через ${v} ${u}`
      break
    }
  }
  return text
}

export function fmtDuration(ms) {
  if (!ms || ms < 0) return '0 с'
  const s = Math.round(ms / 1000)
  if (s < 60) return `${s} с`
  const m = Math.floor(s / 60)
  if (m < 60) return `${m} мин ${s % 60} с`
  const h = Math.floor(m / 60)
  return `${h} ч ${m % 60} мин`
}

// Единый порядок клиентов на вкладках «Обзор» и «Клиенты»: по имени
// (русская сортировка), при совпадении имён — по ID.
export function sortClientsByName(list) {
  return [...(list || [])].sort((a, b) => {
    const d = String(a.name || '').localeCompare(String(b.name || ''), 'ru')
    if (d !== 0) return d
    return String(a.id || '').localeCompare(String(b.id || ''))
  })
}

export const RUN_STATUS = {
  queued: { label: 'В очереди', tone: 'muted' },
  dispatched: { label: 'Отправлен клиенту', tone: 'info' },
  running: { label: 'Выполняется', tone: 'info' },
  upload_pending: { label: 'Ожидает загрузки', tone: 'warn' },
  verifying: { label: 'Проверка', tone: 'info' },
  published: { label: 'Опубликован', tone: 'ok' },
  failed: { label: 'Ошибка', tone: 'bad' },
  empty: { label: 'Нет изменений', tone: 'muted' },
}

export const PHASE = {
  scanning: 'Сканирование файлов',
  archiving: 'Создание архива',
  archive_ready: 'Архив готов, ожидает команды загрузки',
  uploading: 'Загрузка архива',
  uploaded: 'Загрузка завершена, проверка',
  empty: 'Нечего архивировать',
  error: 'Ошибка',
}

export const UPDATE_PHASE = {
  downloading: 'Загрузка обновления',
  verifying: 'Проверка обновления',
  restarting: 'Перезапуск клиента',
  error: 'Ошибка обновления',
}

export const UPDATE_STATE = {
  updating: { label: 'Обновление', tone: 'info' },
  error: { label: 'Ошибка обновления', tone: 'bad' },
  unsupported: { label: 'Требуется обновить вручную', tone: 'warn' },
}

export function updatePercent(c) {
  if (!c || !c.update_total || c.update_total <= 0) return null
  const p = Number(c.update_progress) || 0
  return Math.max(0, Math.min(100, Math.round((p / Number(c.update_total)) * 100)))
}

export function progressPercent(p) {
  if (!p) return null
  if (p.upload_total > 0) return Math.min(100, Math.round((p.upload_bytes / p.upload_total) * 100))
  if (p.bytes_scanned > 0 && p.bytes_archived > 0) return Math.min(100, Math.round((p.bytes_archived / p.bytes_scanned) * 100))
  if (p.files_total > 0) return Math.min(100, Math.round((p.files_scanned / p.files_total) * 100))
  return null
}

export async function copyText(text) {
  try {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text)
      return true
    }
  } catch (e) {
    // переходим к устаревшему способу
  }
  try {
    const ta = document.createElement('textarea')
    ta.value = text
    ta.style.position = 'fixed'
    ta.style.opacity = '0'
    document.body.appendChild(ta)
    ta.select()
    const ok = document.execCommand('copy')
    document.body.removeChild(ta)
    return ok
  } catch (e) {
    return false
  }
}
