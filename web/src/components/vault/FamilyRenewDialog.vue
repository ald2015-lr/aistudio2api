<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, shallowRef, watch } from 'vue'
import { ApiError, api } from '@/api'
import { renewOptions, renewRebase, type RenewOption } from '@/familyTier'
import { useI18n, type TranslationKey } from '@/i18n'
import { vOverlayClose } from '@/overlay'
import type { FamilyGroup } from '@/types'
import {
  famClass,
  familyShortDay,
  familyToday,
  groupById,
  groupTitle,
  refreshVault,
  vaultData,
  vaultErrorText,
  vaultNotice,
  vaultWrite,
} from '@/vault'
import UiIcon from '../UiIcon.vue'

// FamilyRenewDialog 为“已续费”弹框（卡片菜单与卡片上的到期徽标打开）：每个选项直接写出新日期（原日期 +1 个月 / +1 年；日期已过或
// 没填时另有从今天起 +1 个月 / +1 年；月底取当月最后一天，见 familyTier.ts 的 renewOptions），点一下就带 rev 保存、只带 expires_on，
// 在途时全部禁用。选项与保存带的 rev 都按打开时记下的样子（base）算：弹框开着时资料页轮询、窗口回到前台的刷新换进来别处刚做的
// 改动，到期日变了就换上新样子并写明“刚在别处改过，请再选一次”，不会悄悄换掉用户正要点的那一项；409（别处刚改过这个组）时
// 刷新数据，同样换上并写明。两种情况都不会顺延两次。保存后核对返回的到期日：旧版服务端会忽略这个字段、照样回成功，这时报错而
// 不是提示成功。“自己选日期”打开编辑框
const props = defineProps<{ group: FamilyGroup }>()
const emit = defineEmits<{ close: []; pick: [group: FamilyGroup] }>()

const { t, tf } = useI18n()
const saving = ref(false)
const error = ref('')
const note = ref('')

// base 为选项与保存按的样子（打开时的组，之后只经 rebase 更换）；latest 为数据里这个组的最新样子，组在别处被解散时为 undefined
const base = shallowRef<FamilyGroup>(props.group)
const latest = computed(() => groupById.value.get(props.group.id))
const gone = computed(() => vaultData.value !== null && latest.value === undefined)
const options = computed(() => renewOptions(base.value.expires_on, familyToday.value))

// conflictNote 为“家庭组刚在别处改过，日期已刷新为 MM-DD，请再选一次”
function conflictNote(): string {
  const date = base.value.expires_on
  return date
    ? tf('family.renewConflict', { date: familyShortDay(date) })
    : t('family.renewConflictNone')
}

// rebase 换上数据里的最新样子（rev 变了才换）：conflict 为 409，一定提示再选一次；刷新带来的只在到期日也变了时提示。
// 组在别处被解散时不换，只显示“家庭组不存在”（gone）
function rebase(conflict: boolean): void {
  if (latest.value === undefined) return
  const next = renewRebase(base.value, latest.value)
  base.value = next.base
  if (conflict || next.dateChanged) note.value = conflictNote()
}

// 弹框开着时数据刷新了：保存在途时不换（自己这次写入也会换 rev，结果出来后在 choose 里处理）
watch(latest, () => {
  if (!saving.value) rebase(false)
})

const OPTION_KEYS: Record<`${RenewOption['from']}${RenewOption['months']}`, TranslationKey> = {
  date1: 'family.renewFromDate1',
  date12: 'family.renewFromDate12',
  today1: 'family.renewFromToday1',
  today12: 'family.renewFromToday12',
}

function optionText(option: RenewOption): string {
  return tf(OPTION_KEYS[`${option.from}${option.months}`], {
    date: familyShortDay(option.value),
  })
}

async function choose(option: RenewOption): Promise<void> {
  if (saving.value || gone.value) return
  saving.value = true
  error.value = ''
  note.value = ''
  const target = base.value
  try {
    const result = await vaultWrite(
      api.updateFamily(target.id, { dry_run: false, rev: target.rev, expires_on: option.value }),
    )
    // 自己这次写入换了 rev：基准跟上，不算别处改过
    if (latest.value !== undefined) base.value = latest.value
    if ((result.group?.expires_on ?? '') !== option.value) {
      error.value = t('family.expiryNotSaved')
      return
    }
    vaultNotice(tf('family.renewDone', { date: option.value }))
    emit('close')
  } catch (reason) {
    if (reason instanceof ApiError && reason.code === 'vault_conflict') {
      await refreshVault()
      rebase(true)
    } else {
      error.value = vaultErrorText(reason)
    }
  } finally {
    saving.value = false
  }
  // 在途期间刷新带来的别处改动（上面没有换上的）现在补上
  rebase(false)
}

function onKeydown(event: KeyboardEvent): void {
  if (event.key === 'Escape') emit('close')
}
onMounted(() => document.addEventListener('keydown', onKeydown))
onBeforeUnmount(() => document.removeEventListener('keydown', onKeydown))
</script>

<template>
  <Teleport to="body">
    <div v-overlay-close="() => emit('close')" class="modal-overlay" data-testid="family-renew">
      <div
        class="mx-4 w-full max-w-sm rounded-lg border border-line bg-panel p-5 shadow-xl"
        :class="famClass(base.color)"
        :style="{ borderTopColor: 'var(--fam)', borderTopWidth: '3px' }"
        role="dialog"
        aria-modal="true"
        :aria-label="t('family.renewTitle')"
      >
        <div class="mb-3 flex items-center justify-between gap-3">
          <h3 class="text-base font-bold text-white">{{ t('family.renewTitle') }}</h3>
          <button
            class="rounded p-1 text-gray-500 hover:bg-raised hover:text-white"
            type="button"
            :aria-label="t('common.close')"
            @click="emit('close')"
          >
            <UiIcon name="close" :size="16" />
          </button>
        </div>
        <p class="cell-truncate mb-1 text-xs text-gray-300">{{ groupTitle(base) }}</p>
        <p class="mb-3 text-xs text-gray-400" data-testid="family-renew-current">
          {{
            base.expires_on
              ? tf('family.renewCurrent', { date: base.expires_on })
              : t('family.renewNoDate')
          }}
        </p>
        <div class="flex flex-col gap-1.5">
          <button
            v-for="option in options"
            :key="`${option.from}${option.months}`"
            class="btn justify-start"
            type="button"
            :disabled="saving || gone"
            :data-option="`${option.from}${option.months}`"
            :data-value="option.value"
            @click="choose(option)"
          >
            {{ optionText(option) }}
          </button>
          <button
            class="btn btn-ghost justify-start"
            type="button"
            :disabled="saving || gone"
            data-option="pick"
            @click="emit('pick', latest ?? base)"
          >
            {{ t('family.renewPick') }}
          </button>
        </div>
        <p class="mt-3 text-[11px] leading-4 text-gray-500">{{ t('family.renewHint') }}</p>
        <p
          v-if="note"
          class="mt-2 rounded border border-amber-500/40 bg-amber-500/10 px-2 py-1.5 text-xs text-amber-200"
          role="status"
          data-testid="family-renew-note"
        >
          {{ note }}
        </p>
        <p
          v-if="error || gone"
          class="mt-2 rounded border border-red-500/40 bg-red-500/10 px-2 py-1.5 text-xs text-red-300"
          role="alert"
        >
          {{ gone ? t('vault.err.vault_family_not_found') : error }}
        </p>
      </div>
    </div>
  </Teleport>
</template>
