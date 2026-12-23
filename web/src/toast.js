import { reactive } from 'vue'

export const toasts = reactive([])
let seq = 0

export function toast(message, kind = 'info', ms = 4500) {
  const id = ++seq
  toasts.push({ id, message, kind })
  if (ms > 0) {
    setTimeout(() => dismissToast(id), ms)
  }
  return id
}

export function dismissToast(id) {
  const i = toasts.findIndex((t) => t.id === id)
  if (i >= 0) toasts.splice(i, 1)
}
