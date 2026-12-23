<template>
  <div class="login-wrap">
    <form class="login-card" @submit.prevent="submit">
      <div class="brand">
        <span class="brand-logo">
          <svg width="17" height="17" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round">
            <path d="M7 18a5 5 0 0 1-.8-9.9A6 6 0 0 1 17.7 9 4.5 4.5 0 0 1 17 18H7Z" />
            <path d="M12 12v5m0 0-2-2m2 2 2-2" />
          </svg>
        </span>
        <span>Remote Backup</span>
      </div>
      <div class="soft small">Вход в консоль администратора.</div>
      <label class="field">
        Пароль
        <input v-model="password" type="password" autocomplete="current-password" autofocus placeholder="Пароль администратора" />
      </label>
      <div v-if="error" class="form-error">{{ error }}</div>
      <button class="btn primary" type="submit" :disabled="busy || !password">
        <span v-if="busy" class="spinner"></span>
        {{ busy ? 'Вход…' : 'Войти' }}
      </button>
      <div class="form-hint">
        Начальный пароль выводится при первом запуске и сохраняется в файле
        <code>data/ADMIN_PASSWORD.txt</code> на сервере.
      </div>
    </form>
  </div>
</template>

<script setup>
import { ref } from 'vue'
import { api } from '../api'

const emit = defineEmits(['success'])
const password = ref('')
const busy = ref(false)
const error = ref('')

async function submit() {
  error.value = ''
  busy.value = true
  try {
    await api('POST', '/api/login', { password: password.value })
    emit('success')
  } catch (e) {
    error.value = e.message || 'Не удалось войти'
  } finally {
    busy.value = false
  }
}
</script>
