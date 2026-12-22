<script setup lang="ts">
import { computed } from 'vue'
import type { FamilyStatus } from '@/familyTier'
import { familyExpiryView, type FamilyExpiryView } from '@/vault'

// FamilyExpiryBadge 为家庭组的到期徽标（卡片头部、账户页分组标题行、家庭组下拉“按组选择”里要处理的组共用），样子按
// familyTier.ts 的 groupAlert：红 = 用新鲜数据确认已掉档；黄 = 要核对（快到期、过了到期日）；灰 = 正常；淡灰 = 付费组未填到期日。
// 悬停写完整说明。renewable 时是按钮，点一下打开“已续费”弹框（卡片上）；否则只是标签，Tab 能到、读屏读出说明。
// compact 用在下拉“按组选择”的组项里（组项本身是按钮）：标签不单独获得焦点
const props = defineProps<{
  status: FamilyStatus
  expiresOn?: string | undefined
  renewable?: boolean
  compact?: boolean
}>()
const emit = defineEmits<{ renew: [] }>()

const view = computed(() => familyExpiryView(props.status, props.expiresOn))
const TONE_CLASS: Record<FamilyExpiryView['tone'], string> = {
  red: 'tag-expiry-red',
  yellow: 'tag-expiry-yellow',
  gray: 'tag-expiry-gray',
  faint: 'tag-expiry-faint',
}
</script>

<template>
  <button
    v-if="view && renewable"
    v-tooltip="view.help"
    type="button"
    class="tag shrink-0 cursor-pointer transition hover:brightness-125"
    :class="TONE_CLASS[view.tone]"
    :aria-label="`${view.text} ${view.help}`"
    data-testid="family-expiry"
    :data-tone="view.tone"
    :data-kind="status.alert.kind"
    @click="emit('renew')"
  >
    {{ view.text }}
  </button>
  <span
    v-else-if="view"
    v-tooltip="view.help"
    class="tag shrink-0"
    :class="TONE_CLASS[view.tone]"
    :tabindex="compact ? undefined : 0"
    :aria-label="compact ? undefined : `${view.text} ${view.help}`"
    data-testid="family-expiry"
    :data-tone="view.tone"
    :data-kind="status.alert.kind"
    >{{ view.text }}</span
  >
</template>
