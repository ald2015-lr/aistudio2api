<script setup lang="ts">
import { computed } from 'vue'
import type { ClusterNodeRow } from '@/cluster'
import { nodeViewable } from '@/clusterView'
import { useI18n } from '@/i18n'
import UiIcon from './UiIcon.vue'
import UiSelect from './UiSelect.vue'

// NodeSelector 是主控管理页顶栏的“查看：本机 / 节点”（C3 提交 9）：只列出现在连着的节点；正在查看的那台断开之后仍留在选项里，免得
// 选中项变成空白。切换由 App.vue 的 switchNodeView 做，没有切成时选中项照旧（受控）
const props = defineProps<{ nodes: ClusterNodeRow[]; current: string; busy: boolean }>()
const emit = defineEmits<{ switch: [id: string] }>()

const { t } = useI18n()
const options = computed(() =>
  props.nodes.filter((node) => nodeViewable(node) || node.id === props.current),
)
</script>

<template>
  <div
    class="flex flex-wrap items-center gap-2 border-b border-line bg-panel px-4 py-1.5 text-xs text-gray-400"
    data-testid="node-selector"
  >
    <span id="node-selector-label">{{ t('nodeView.selector') }}</span>
    <UiSelect
      class="input h-7 w-auto max-w-64 min-w-32 text-xs"
      aria-labelledby="node-selector-label"
      :model-value="current"
      :disabled="busy"
      @update:model-value="emit('switch', String($event))"
    >
      <option value="">{{ t('nodeView.local') }}</option>
      <option v-for="node in options" :key="node.id" :value="node.id">{{ node.name }}</option>
    </UiSelect>
    <span v-if="busy" class="flex items-center gap-1" role="status">
      <UiIcon name="spinner" :size="12" />{{ t('nodeView.switching') }}
    </span>
  </div>
</template>
