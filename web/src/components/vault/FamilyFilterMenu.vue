<script setup lang="ts">
import { computed, nextTick, ref, watch } from 'vue'
import {
  FAMILY_EXPIRY_CATEGORIES,
  FAMILY_TIER_CATEGORIES,
  categoryTier,
  isFamilyCategory,
  isTierCategory,
  needsAttention,
  type CategoryCount,
  type FamilyCategory,
  type FamilyStatus,
} from '@/familyTier'
import { useI18n, type TranslationKey } from '@/i18n'
import type { FamilyGroup } from '@/types'
import {
  famClass,
  familiesBySeq,
  familyFilterGroup,
  familyTierClass,
  familyTierName,
  groupById,
  groupSize,
  vaultData,
  type FamilyFilter,
} from '@/vault'
import FamilyExpiryBadge from './FamilyExpiryBadge.vue'
import FamilyTierTag from './FamilyTierTag.vue'
import UiIcon from '../UiIcon.vue'
import UiPopover from '../UiPopover.vue'

// FamilyFilterMenu 为家庭组下拉（账户页筛选栏、资料列表共用）：触发按钮与 select.input 同高同边框；弹层里是固定选项（带计数）与
// “按组选择”（搜索主邮箱或名称，色点 + 名称 · 主邮箱 + 计数 + 人数，最多渲染 100 项）。原生 select 与 UiSelect 画不了色点，
// 几百个组也要能搜索，所以自绘。键盘：↑↓ 移动、Enter 选中、Esc 关闭。
// 传了 categories（账户页）时，固定选项之后多一行“按权益”小块与一行“按到期”小块（要处理、付费未填日期；组数，0 的不显示）：
// 它们是普通按钮，Tab 能到、aria-pressed 表示选中，不进上下键的列表（items 与组项序号不变）；传了 statuses 时“按组选择”的每一项
// 加权益标签，要处理的组再加到期徽标（平时不占位置；资料页只传 statuses，不出小块）
type Mode = 'all' | 'grouped' | 'in' | 'primary' | 'member' | 'none'

const props = withDefaults(
  defineProps<{
    // counts 为各固定选项的计数（与权益、号池下拉同口径：对全部行计，不受其他筛选影响）；groupCounts 为每个组的行数
    counts: Record<Exclude<Mode, 'grouped'>, number>
    groupCounts: ReadonlyMap<string, number>
    // grouped 为有“按家庭组显示”这一项（账户页）；kind 决定“仅家庭组账户/邮箱”的说法
    grouped?: boolean
    kind?: 'accounts' | 'profiles'
    // unavailable 为家庭组文件出错或拉取失败时的说明（下拉里灰字显示，计数为空）
    unavailable?: string
    triggerClass?: string
    // statuses 为各组的权益分类（useFamilyStatus），categories 为“按权益”小块的计数（categoryCounts，只有账户页传）
    statuses?: ReadonlyMap<string, FamilyStatus> | undefined
    categories?: ReadonlyMap<FamilyCategory, CategoryCount> | undefined
  }>(),
  {
    grouped: false,
    kind: 'accounts',
    unavailable: '',
    triggerClass: 'input input-trigger',
    statuses: undefined,
    categories: undefined,
  },
)
const model = defineModel<FamilyFilter>({ required: true })

const GROUP_LIMIT = 100
const { t, tf } = useI18n()
const open = ref(false)
const term = ref('')
const active = ref(0)
const search = ref<HTMLInputElement | null>(null)

const modeLabels = computed<Record<Mode, TranslationKey>>(() => ({
  all: 'accounts.familyFilterAll',
  grouped: 'accounts.familyGrouped',
  in: props.kind === 'accounts' ? 'accounts.familyInFamily' : 'vault.familyInFamily',
  primary: 'accounts.familyPrimary',
  member: 'accounts.familyMember',
  none: 'accounts.familyNone',
}))

const modes = computed<Mode[]>(() =>
  props.grouped
    ? ['all', 'grouped', 'in', 'primary', 'member', 'none']
    : ['all', 'in', 'primary', 'member', 'none'],
)

function modeCount(mode: Mode): number {
  return mode === 'grouped' ? props.counts.all : props.counts[mode]
}

const matchedGroups = computed(() => {
  const query = term.value.trim().toLowerCase()
  const list =
    query === ''
      ? familiesBySeq.value
      : familiesBySeq.value.filter(
          (group) =>
            group.primary.includes(query) || (group.name ?? '').toLowerCase().includes(query),
        )
  return { total: list.length, shown: list.slice(0, GROUP_LIMIT) }
})

type Item = { kind: 'mode'; mode: Mode } | { kind: 'group'; group: FamilyGroup }
const items = computed<Item[]>(() => [
  ...modes.value.map((mode) => ({ kind: 'mode' as const, mode })),
  ...matchedGroups.value.shown.map((group) => ({ kind: 'group' as const, group })),
])

// currentMode 为当前选中的固定选项（选中某个组或某一类权益时不用）
const currentMode = computed<Mode>(() =>
  (modes.value as string[]).includes(model.value) ? (model.value as Mode) : 'all',
)

// currentCategory 为选中的“按权益”小块（没选时为 null）：按钮显示“仅 Ultra 家庭组 (账户行数)”，不能落到“全部”
const currentCategory = computed<FamilyCategory | null>(() =>
  isFamilyCategory(model.value) ? model.value : null,
)

function categoryLabel(category: FamilyCategory): string {
  if (category === 'expiry:attention') return t('family.onlyAttention')
  if (category === 'expiry:unset') return t('family.onlyUnset')
  const tier = categoryTier(category)
  return tier === 'unknown' ? t('family.tierOnlyUnknown') : tf('family.tierOnly', { tier })
}

// chipHelp 为小块的悬停：“N 组 · M 个账户”（按到期的小块前面先写含义），有组没有账户行时写明到卡片看
function chipHelp(category: FamilyCategory, count: CategoryCount): string {
  const sep = t('common.clauseSep')
  const parts = [tf('family.tierChipHelp', { groups: count.groups, rows: count.rows })]
  if (category === 'expiry:attention') parts.unshift(t('family.attentionHelp'))
  if (category === 'expiry:unset') parts.unshift(t('family.unsetHelp'))
  if (count.empty > 0) parts.push(tf('family.tierChipEmpty', { count: count.empty }))
  return parts.join(sep)
}

// chipsOf 为一行小块：组数为 0 的不显示（正选着的除外）
function chipsOf(categories: readonly FamilyCategory[]) {
  const counts = props.categories
  if (counts === undefined) return []
  return categories.flatMap((category) => {
    const count = counts.get(category) ?? { groups: 0, rows: 0, empty: 0 }
    if (count.groups === 0 && model.value !== category) return []
    const tier = isTierCategory(category) ? categoryTier(category) : null
    return [
      {
        category,
        className:
          tier !== null
            ? familyTierClass(tier)
            : category === 'expiry:attention'
              ? 'tag-expiry-yellow'
              : 'tag-expiry-faint',
        name:
          tier !== null
            ? familyTierName(tier)
            : t(category === 'expiry:attention' ? 'family.filterAttention' : 'family.filterUnset'),
        groups: count.groups,
        help: chipHelp(category, count),
      },
    ]
  })
}

// tierChips、expiryChips 为“按权益”“按到期”两行小块
const tierChips = computed(() => chipsOf(FAMILY_TIER_CATEGORIES))
const expiryChips = computed(() => chipsOf(FAMILY_EXPIRY_CATEGORIES))
const chipRows = computed(() => [
  {
    key: 'tier',
    title: 'family.tierPick' as const,
    testid: 'family-tier-chips',
    chips: tierChips.value,
  },
  {
    key: 'expiry',
    title: 'family.expiryPick' as const,
    testid: 'family-expiry-chips',
    chips: expiryChips.value,
  },
])

function toggleCategory(category: FamilyCategory): void {
  model.value = model.value === category ? 'all' : category
  open.value = false
}

const selectedGroup = computed(() => {
  const id = familyFilterGroup(model.value)
  return id === '' ? undefined : groupById.value.get(id)
})

// 选中的组在别处被解散（或在别的页签、别的进程里删掉）后：家庭组数据已载入时把筛选置回“全部”，
// 免得下拉显示“全部”、列表却按一个不存在的组筛成空的。家庭组文件出错时组也查不到，同样回到“全部”（下拉里有灰字说明）
watch(
  [model, groupById],
  () => {
    const id = familyFilterGroup(model.value)
    if (id !== '' && vaultData.value !== null && !groupById.value.has(id)) model.value = 'all'
  },
  { immediate: true },
)

function select(item: Item | undefined): void {
  if (item === undefined) return
  model.value = item.kind === 'mode' ? item.mode : `group:${item.group.id}`
  open.value = false
}

function isSelected(item: Item): boolean {
  return item.kind === 'mode' ? model.value === item.mode : model.value === `group:${item.group.id}`
}

// onKeydown 上下键移动选中项、回车选择；输入法组字中的按键（选候选词、回车上屏）交给输入法，不移动、不选择。
// Safari 先结束组字再派发上屏的回车，这时 isComposing 为假，只能靠 keyCode 229（输入法处理的按键）认出来
function onKeydown(event: KeyboardEvent): void {
  if (event.isComposing || event.keyCode === 229) return
  // “按权益”小块不在上下键的列表里：焦点在小块上时回车交给按钮本身
  if (event.target instanceof Element && event.target.closest('[data-family-chip]') !== null) return
  const count = items.value.length
  if (count === 0) return
  if (event.key === 'ArrowDown') {
    event.preventDefault()
    active.value = (active.value + 1) % count
  } else if (event.key === 'ArrowUp') {
    event.preventDefault()
    active.value = (active.value - 1 + count) % count
  } else if (event.key === 'Enter') {
    event.preventDefault()
    select(items.value[active.value])
  } else {
    return
  }
  void nextTick(() => {
    document
      .querySelector(`[data-family-option="${active.value}"]`)
      ?.scrollIntoView({ block: 'nearest' })
  })
}

watch(open, async (value) => {
  if (!value) return
  term.value = ''
  const index = items.value.findIndex(isSelected)
  active.value = index < 0 ? 0 : index
  await nextTick()
  search.value?.focus()
})

watch(term, () => {
  active.value = modes.value.length
})
</script>

<template>
  <UiPopover
    v-model:open="open"
    :label="t('accounts.familyFilter')"
    :trigger-class="triggerClass"
    content-class="w-96 max-w-[calc(100vw-16px)] p-1.5"
  >
    <template #trigger>
      <span class="flex min-w-0 flex-1 items-center gap-1.5" data-testid="family-filter-trigger">
        <template v-if="selectedGroup">
          <span class="fam-dot" :class="famClass(selectedGroup.color)"></span>
          <span class="cell-truncate">{{ selectedGroup.name || selectedGroup.primary }}</span>
          <span class="shrink-0 text-gray-400">({{ groupCounts.get(selectedGroup.id) ?? 0 }})</span>
        </template>
        <span v-else-if="currentCategory" class="cell-truncate"
          >{{ categoryLabel(currentCategory) }}
          <span v-if="unavailable === ''" class="text-gray-400"
            >({{ categories?.get(currentCategory)?.rows ?? 0 }})</span
          ></span
        >
        <span v-else class="cell-truncate"
          >{{ t(modeLabels[currentMode]) }}
          <span v-if="unavailable === ''" class="text-gray-400"
            >({{ modeCount(currentMode) }})</span
          ></span
        >
      </span>
      <UiIcon name="chevronDownSm" :size="12" class="ml-auto" />
    </template>
    <div data-testid="family-filter-menu" class="text-xs" @keydown="onKeydown">
      <p v-if="unavailable" class="px-2 py-1.5 text-gray-500">{{ unavailable }}</p>
      <div role="listbox" :aria-label="t('accounts.familyFilter')">
        <button
          v-for="(mode, index) in modes"
          :key="mode"
          type="button"
          role="option"
          class="flex w-full items-center gap-2 rounded px-2 py-1.5 text-left transition"
          :class="[
            index === active ? 'bg-raised text-white' : 'text-gray-300 hover:bg-raised',
            isSelected({ kind: 'mode', mode }) ? 'font-semibold text-blue-300' : '',
          ]"
          :aria-selected="isSelected({ kind: 'mode', mode })"
          :data-family-option="index"
          :data-mode="mode"
          @mouseenter="active = index"
          @click="select({ kind: 'mode', mode })"
        >
          <UiIcon v-if="mode === 'grouped'" name="users" :size="12" class="text-gray-400" />
          <span class="flex-1">{{ t(modeLabels[mode]) }}</span>
          <span v-if="unavailable === ''" class="font-mono text-gray-500">{{
            modeCount(mode)
          }}</span>
        </button>
      </div>
      <template v-for="row in chipRows" :key="row.key">
        <template v-if="unavailable === '' && row.chips.length > 0">
          <div class="mx-1 my-1.5 flex items-center gap-2 text-[11px] text-gray-500">
            <span class="h-px flex-1 bg-line"></span>
            {{ t(row.title) }}
            <span class="h-px flex-1 bg-line"></span>
          </div>
          <div class="flex flex-wrap gap-1.5 px-1 pb-0.5" :data-testid="row.testid">
            <button
              v-for="chip in row.chips"
              :key="chip.category"
              v-tooltip="chip.help"
              type="button"
              class="tag h-6 cursor-pointer gap-1.5 px-2 transition hover:brightness-125"
              :class="[chip.className, model === chip.category ? 'ring-1 ring-blue-400' : '']"
              :aria-pressed="model === chip.category"
              :aria-label="`${categoryLabel(chip.category)} ${chip.help}`"
              data-family-chip
              :data-category="chip.category"
              @click="toggleCategory(chip.category)"
            >
              {{ chip.name }}<span class="font-mono opacity-80">{{ chip.groups }}</span>
            </button>
          </div>
        </template>
      </template>
      <template v-if="unavailable === '' && familiesBySeq.length > 0">
        <div class="mx-1 my-1.5 flex items-center gap-2 text-[11px] text-gray-500">
          <span class="h-px flex-1 bg-line"></span>
          {{ t('accounts.familyPick') }}
          <span class="h-px flex-1 bg-line"></span>
        </div>
        <input
          ref="search"
          v-model="term"
          class="input mb-1 h-7 w-full text-xs"
          type="search"
          :placeholder="t('accounts.familySearch')"
          :aria-label="t('accounts.familySearch')"
          autocomplete="off"
          spellcheck="false"
        />
        <div class="max-h-64 overflow-y-auto" role="listbox" :aria-label="t('accounts.familyPick')">
          <button
            v-for="(group, offset) in matchedGroups.shown"
            :key="group.id"
            type="button"
            role="option"
            class="flex w-full items-center gap-2 rounded px-2 py-1.5 text-left transition"
            :class="[
              offset + modes.length === active
                ? 'bg-raised text-white'
                : 'text-gray-300 hover:bg-raised',
              famClass(group.color),
            ]"
            :aria-selected="isSelected({ kind: 'group', group })"
            :data-family-option="offset + modes.length"
            :data-group="group.id"
            @mouseenter="active = offset + modes.length"
            @click="select({ kind: 'group', group })"
          >
            <span class="fam-dot"></span>
            <span class="cell-truncate min-w-0 flex-1">
              <span v-if="group.name" class="text-gray-100">{{ group.name }} · </span>
              <span class="font-mono">{{ group.primary }}</span>
            </span>
            <FamilyTierTag
              v-if="statuses?.get(group.id)"
              :status="statuses.get(group.id)!"
              compact
              class="shrink-0"
            />
            <FamilyExpiryBadge
              v-if="statuses?.get(group.id) && needsAttention(statuses.get(group.id)!.alert)"
              :status="statuses.get(group.id)!"
              :expires-on="group.expires_on"
              compact
            />
            <span class="font-mono text-gray-500">({{ groupCounts.get(group.id) ?? 0 }})</span>
            <span
              class="shrink-0 text-[11px]"
              :class="groupSize(group) > 6 ? 'text-amber-300' : 'text-gray-500'"
              >{{ tf('family.people', { count: groupSize(group) }) }}</span
            >
          </button>
          <p v-if="matchedGroups.total === 0" class="px-2 py-1.5 text-gray-500">
            {{ t('accounts.familyNoMatch') }}
          </p>
          <p v-else-if="matchedGroups.total > GROUP_LIMIT" class="px-2 py-1.5 text-gray-500">
            {{ tf('accounts.familyMore', { count: matchedGroups.total }) }}
          </p>
        </div>
      </template>
    </div>
  </UiPopover>
</template>
