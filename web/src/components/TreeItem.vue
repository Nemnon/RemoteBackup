<template>
  <div>
    <div
      class="tree-node"
      :class="{ file: !node.is_dir, selected: ctx.selectedKey === node.key }"
      :title="node.path"
      @click="onClick"
    >
      <span class="twisty" :class="{ open: expanded }">{{ node.is_dir ? '▶' : '' }}</span>
      <span class="icn">
        <svg v-if="node.is_dir" width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
          <path d="M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V7Z" />
        </svg>
        <svg v-else width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
          <path d="M14 3H7a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2V8l-5-5Z" />
          <path d="M14 3v5h5" />
        </svg>
      </span>
      <span class="nm">{{ node.name }}</span>
      <span v-if="!node.is_dir && node.versions > 1" class="badge muted" style="margin-left: 6px">{{ node.versions }} версий</span>
    </div>
    <div v-if="node.is_dir && expanded" class="tree-children">
      <div v-if="ctx.loading[node.key]" class="tree-loading">Загрузка…</div>
      <template v-else>
        <TreeItem
          v-for="child in ctx.children[node.key] || []"
          :key="child.key"
          :node="child"
          :ctx="ctx"
          @select="$emit('select', $event)"
        />
        <div v-if="ctx.children[node.key] && !ctx.children[node.key].length" class="tree-loading">Папка пуста</div>
      </template>
    </div>
  </div>
</template>

<script setup>
import { computed } from 'vue'

defineOptions({ name: 'TreeItem' })

const props = defineProps({
  node: { type: Object, required: true },
  ctx: { type: Object, required: true },
})
const emit = defineEmits(['select'])

const expanded = computed(() => !!props.ctx.expanded[props.node.key])

async function onClick() {
  emit('select', props.node)
  if (!props.node.is_dir) {
    return
  }
  const k = props.node.key
  if (props.ctx.expanded[k]) {
    props.ctx.expanded[k] = false
    return
  }
  props.ctx.expanded[k] = true
  if (!props.ctx.children[k]) {
    await props.ctx.loadChildren(k)
  }
}
</script>
