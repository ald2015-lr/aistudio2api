<script setup lang="ts">
import { useI18n } from '@/i18n'
import UiIcon from './UiIcon.vue'

// ClusterBanner 是页面顶上的一行说明（C3 提交 9）：nodePage 为真时是节点自己的管理页（node 为节点 ID，身份缺失时为空，D43），
// 否则是主控上正在查看节点（node 为节点名称），带“回到本机”
defineProps<{ nodePage: boolean; node: string; busy: boolean }>()
const emit = defineEmits<{ back: [] }>()

const { t, tf } = useI18n()
</script>

<template>
  <div
    class="flex flex-wrap items-center gap-2 border-b px-4 py-2 text-sm"
    :class="
      nodePage
        ? 'border-sky-700/60 bg-sky-900/30 text-sky-200'
        : 'border-amber-700/60 bg-amber-900/30 text-amber-200'
    "
    role="status"
    data-testid="cluster-banner"
  >
    <UiIcon :name="nodePage ? 'info' : 'eye'" :size="14" />
    <span class="min-w-0 break-words">
      <template v-if="nodePage">
        {{ node === '' ? t('nodeView.nodeModeNoID') : tf('nodeView.nodeMode', { id: node }) }}
      </template>
      <template v-else>{{ tf('nodeView.banner', { name: node }) }}</template>
    </span>
    <button
      v-if="!nodePage"
      class="btn btn-sm"
      type="button"
      :disabled="busy"
      data-testid="cluster-banner-back"
      @click="emit('back')"
    >
      {{ t('nodeView.back') }}
    </button>
  </div>
</template>
