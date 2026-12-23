<template>
  <div ref="row" class="chip-row" :title="items.length ? items.join('\n') : null">
    <span v-for="(item, i) in shown" :key="i + ':' + item" class="chip">{{ item }}</span>
    <span v-if="hidden > 0" class="chip chip-more">+{{ hidden }}</span>
    <span v-if="!items.length" class="muted">{{ emptyText }}</span>
    <div ref="measure" class="chip-measure" aria-hidden="true">
      <span v-for="(item, i) in items" :key="'m' + i" class="chip">{{ item }}</span>
      <span class="chip">+{{ items.length }}</span>
    </div>
  </div>
</template>

<script setup>
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'

const props = defineProps({
  items: { type: Array, default: () => [] },
  emptyText: { type: String, default: 'нет' },
})

const row = ref(null)
const measure = ref(null)
const fitCount = ref(props.items.length)
let observer = null
let raf = 0

const shown = computed(() => props.items.slice(0, fitCount.value))
const hidden = computed(() => Math.max(0, props.items.length - fitCount.value))

function recalc() {
  const container = row.value
  const box = measure.value
  if (!container || !box) return
  if (!props.items.length) {
    fitCount.value = 0
    return
  }
  const chips = Array.from(box.children)
  const widths = chips.slice(0, props.items.length).map((el) => el.getBoundingClientRect().width)
  const moreWidth = chips[chips.length - 1]?.getBoundingClientRect().width || 0
  const available = container.clientWidth
  const gap = 4

  let fit = 0
  let used = 0
  for (let i = 0; i < widths.length; i++) {
    const add = widths[i] + (i > 0 ? gap : 0)
    if (used + add > available + 0.5) break
    used += add
    fit++
  }
  if (fit < widths.length) {
    // Резервируем место под «+N», чтобы он не вылезал за пределы строки.
    while (fit > 0) {
      let sum = 0
      for (let i = 0; i < fit; i++) sum += widths[i] + (i > 0 ? gap : 0)
      if (sum + gap + moreWidth <= available + 0.5) break
      fit--
    }
  }
  fitCount.value = fit
}

function schedule() {
  cancelAnimationFrame(raf)
  raf = requestAnimationFrame(recalc)
}

onMounted(() => {
  recalc()
  if (window.ResizeObserver && row.value) {
    observer = new ResizeObserver(schedule)
    observer.observe(row.value)
  }
})
onBeforeUnmount(() => {
  cancelAnimationFrame(raf)
  observer?.disconnect()
})
watch(
  () => props.items,
  () => schedule(),
  { deep: true, flush: 'post' },
)
</script>
