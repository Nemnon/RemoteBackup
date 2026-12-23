import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'
import { fileURLToPath, URL } from 'node:url'

// Сборка интерфейса идёт сразу в Go-каталог встроенных ресурсов.
export default defineConfig({
  plugins: [vue()],
  base: '/',
  build: {
    outDir: fileURLToPath(new URL('../../cmd/desktop/assets', import.meta.url)),
    emptyOutDir: true,
    chunkSizeWarningLimit: 800,
  },
})
