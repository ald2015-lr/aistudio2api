<script setup lang="ts">
import { computed } from 'vue'
import type { FamilyStatus } from '@/familyTier'
import { useI18n } from '@/i18n'
import { familyTierClass, familyTierHelp, familyTierName, familyTierNotes } from '@/vault'
import UiIcon from '../UiIcon.vue'

// FamilyTierTag 为家庭组的权益标签（账户页分组标题行、资料页家庭组卡片头部、家庭组下拉“按组选择”的每一项共用）：
// users 小图标 + 档位（和账户行里同色的“Ultra 号池”标记区分；只按主邮箱定档），主邮箱只有旧值时旁边灰色小字“权益可能过时”，
// 黄色“疑似刚掉档”；悬停写依据与和整组不同的邮箱。compact 用在下拉的组项里：不出灰色小字（悬停里有），“疑似刚掉档”写短一些，
// 标签不单独获得焦点
const props = defineProps<{
  status: FamilyStatus
  compact?: boolean
}>()

const { t } = useI18n()
const info = computed(() => props.status.info)
const notes = computed(() => familyTierNotes(info.value))
const help = computed(() => familyTierHelp(info.value))
</script>

<template>
  <span
    class="inline-flex min-w-0 items-center gap-1.5"
    data-testid="family-tier"
    :data-tier="info.tier"
  >
    <span
      v-tooltip="help"
      class="tag shrink-0 gap-1"
      :class="familyTierClass(info.tier)"
      :tabindex="compact ? undefined : 0"
      :aria-label="compact ? undefined : `${familyTierName(info.tier)} ${help}`"
      ><UiIcon name="users" :size="11" />{{ familyTierName(info.tier) }}</span
    >
    <span
      v-if="!compact && notes.length > 0"
      class="cell-truncate min-w-0 text-[11px] text-gray-500"
      >{{ notes.join(' · ') }}</span
    >
    <span
      v-if="info.suspectDrop !== null"
      class="shrink-0 text-[11px] text-amber-300"
      data-testid="family-suspect-drop"
      >{{ compact ? t('family.suspectDropShort') : t('family.suspectDrop') }}</span
    >
  </span>
</template>
