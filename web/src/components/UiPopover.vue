<script setup lang="ts">
import { nextTick, onBeforeUnmount, ref, watch } from 'vue'

// UiPopover 是点击触发器展开的浮层：挂到 body 下按触发器位置显示，点击外部、Esc、滚动或缩放窗口时关闭
const props = withDefaults(
  defineProps<{
    align?: 'start' | 'end'
    triggerClass?: string
    contentClass?: string
    label?: string
  }>(),
  { align: 'start', triggerClass: '', contentClass: '', label: '' },
)
const open = defineModel<boolean>('open', { default: false })

const trigger = ref<HTMLButtonElement>()
const content = ref<HTMLDivElement>()
const position = ref({ top: 0, left: 0 })
// maxHeight 为上下都放不下时按所放一边的空间限的高度（内容在浮层里滚动）；放得下时为 null，不限高
const maxHeight = ref<number | null>(null)
const contentId = `ui-popover-${Math.random().toString(36).slice(2)}`
// MIN_HEIGHT 为限高时的下限（触发器几乎贴着窗口边时也留出能滚动的一小块）
const MIN_HEIGHT = 96

// place 按触发器位置计算浮层，下方空间不足时向上展开，左右不超出窗口；上下都放不下时放在空间大的一边，
// 高度限制在那一边的空间内（浮层内可滚动，滚动不会关掉浮层，见 onViewportChange）
function place(): void {
  const rect = trigger.value?.getBoundingClientRect()
  if (!rect) return
  const element = content.value
  const width = element?.offsetWidth ?? 0
  // 量不限高时的高度：已限高时 offsetHeight 是限过的，按内容高度（scrollHeight）加边框算
  const height = element ? element.scrollHeight + element.offsetHeight - element.clientHeight : 0
  const preferred = props.align === 'end' ? rect.right - width : rect.left
  const left = Math.max(8, Math.min(preferred, window.innerWidth - width - 8))
  const below = rect.bottom + 6
  const spaceBelow = window.innerHeight - 8 - below
  const spaceAbove = rect.top - 6 - 8
  if (height <= spaceBelow) {
    maxHeight.value = null
    position.value = { top: below, left }
  } else if (height < spaceAbove) {
    maxHeight.value = null
    position.value = { top: rect.top - height - 6, left }
  } else if (spaceBelow >= spaceAbove) {
    maxHeight.value = Math.max(spaceBelow, MIN_HEIGHT)
    position.value = { top: below, left }
  } else {
    maxHeight.value = Math.max(spaceAbove, MIN_HEIGHT)
    position.value = { top: rect.top - 6 - maxHeight.value, left }
  }
}

function close(): void {
  open.value = false
}

function onOutside(event: PointerEvent): void {
  const target = event.target as Node
  if (!trigger.value?.contains(target) && !content.value?.contains(target)) close()
}

function onViewportChange(event: Event): void {
  if (event.type === 'scroll' && content.value?.contains(event.target as Node)) return
  close()
}

function onKeydown(event: KeyboardEvent): void {
  if (event.key !== 'Escape') return
  event.preventDefault()
  close()
  trigger.value?.focus()
}

function listen(active: boolean): void {
  if (active) {
    document.addEventListener('pointerdown', onOutside, true)
    document.addEventListener('keydown', onKeydown)
    window.addEventListener('scroll', onViewportChange, true)
    window.addEventListener('resize', onViewportChange)
    return
  }
  document.removeEventListener('pointerdown', onOutside, true)
  document.removeEventListener('keydown', onKeydown)
  window.removeEventListener('scroll', onViewportChange, true)
  window.removeEventListener('resize', onViewportChange)
}

watch(open, async (value) => {
  listen(value)
  if (!value) return
  place()
  await nextTick()
  place()
})

onBeforeUnmount(() => listen(false))
</script>

<template>
  <button
    ref="trigger"
    type="button"
    :class="triggerClass"
    :aria-expanded="open"
    :aria-controls="contentId"
    :aria-label="label || undefined"
    aria-haspopup="dialog"
    :data-state="open ? 'open' : 'closed'"
    @click="open = !open"
  >
    <slot name="trigger" :open="open" />
  </button>
  <Teleport to="body">
    <div
      v-if="open"
      :id="contentId"
      ref="content"
      role="dialog"
      :aria-label="label || undefined"
      class="ui-popover fixed z-[60] rounded-lg border border-line bg-panel shadow-xl shadow-black/40"
      :class="contentClass"
      :style="{
        top: `${position.top}px`,
        left: `${position.left}px`,
        ...(maxHeight === null ? {} : { maxHeight: `${maxHeight}px`, overflowY: 'auto' }),
      }"
    >
      <slot :close="close" />
    </div>
  </Teleport>
</template>
