<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, shallowRef, watch } from 'vue'
import { api, ApiError } from '@/api'
import { useI18n, type TranslationKey } from '@/i18n'
import {
  quotaOverviewCarried,
  quotaOverviewShares,
  quotaOverviewState,
  quotaRecoverSeconds,
} from '@/quotaOverview'
import { serverTime } from '@/serverClock'
import type { QuotaOverview, QuotaOverviewModel, WorkerPartition } from '@/types'
import { useUsageFormat } from './format'

// 号池额度一览（GET /api/quota/overview）：按账户所在号池与模型显示候选账号此刻的可用、冷却、用尽与 403/验证。
// 号池是账户所在号池（分区），不是请求入口，不随用量页的号池筛选变化（ULTRA_EXCLUSIVE=false 时默认地址的请求也用 Ultra 号池的账号）。
// 读取时机：挂载时、refreshKey 变化时（页面的刷新按钮；页面的自动刷新不改它），autoRefresh 大于 0 且页面可见时另按 max(autoRefresh, 30) 秒
// 自己定时读取（服务端约 30 秒统计一次；不依赖用量账本是否读到）。管理端不支持时（404）整个卡片隐藏
const props = defineProps<{ refreshKey: number; autoRefresh: number }>()

const { t, tf } = useI18n()
const { integer, clock, dateTime } = useUsageFormat()
const overview = shallowRef<QuotaOverview | null>(null)
const hidden = ref(false)
const failed = ref('')
const now = ref(Date.now())
let controller: AbortController | undefined
let timer: number | undefined
let attemptedAt = 0

// load 读取一览，新的请求取消尚未完成的旧请求
async function load(): Promise<void> {
  controller?.abort()
  const current = new AbortController()
  controller = current
  attemptedAt = Date.now()
  try {
    overview.value = await api.quotaOverview(current.signal)
    failed.value = ''
    now.value = Date.now()
  } catch (reason) {
    if (current.signal.aborted) return
    if (reason instanceof ApiError && reason.status === 404) {
      hidden.value = true
      return
    }
    failed.value = reason instanceof Error ? reason.message : String(reason)
  }
}

// tick 每秒更新时钟；开启自动刷新、页面可见且满 max(autoRefresh, 30) 秒时读取一次
function tick(): void {
  now.value = Date.now()
  if (
    props.autoRefresh > 0 &&
    document.visibilityState === 'visible' &&
    now.value - attemptedAt >= Math.max(props.autoRefresh, 30) * 1000
  )
    void load()
}

watch(
  () => props.refreshKey,
  () => void load(),
)

onMounted(() => {
  void load()
  timer = window.setInterval(tick, 1000)
})
onUnmounted(() => {
  controller?.abort()
  window.clearInterval(timer)
})

const state = computed(() => (overview.value === null ? null : quotaOverviewState(overview.value)))
const pools = computed(() => overview.value?.pools ?? [])

const poolKeys: Record<WorkerPartition, TranslationKey> = {
  normal: 'usage.quota.pool.normal',
  pro: 'usage.quota.pool.pro',
  ultra: 'usage.quota.pool.ultra',
}

// span 把秒数写成“N s”“M min”或“H h M min”
function span(seconds: number): string {
  if (seconds < 60) return `${seconds} s`
  const minutes = Math.ceil(seconds / 60)
  if (minutes < 60) return `${minutes} min`
  return `${Math.floor(minutes / 60)} h ${minutes % 60} min`
}

// recoverText 返回最早恢复一列：剩余时间与本地时刻；已到时刻为“即将恢复”；没有冷却中的候选时为破折号
function recoverText(model: QuotaOverviewModel): string {
  const seconds = quotaRecoverSeconds(model, now.value, serverTime)
  if (seconds === null || model.recover_at === undefined) return '—'
  if (seconds === 0) return t('usage.quota.recovering')
  return tf('usage.quota.recoverIn', { span: span(seconds), time: clock(model.recover_at) })
}

// detail 返回一类账户的说明（悬停提示），时刻按本地时间
function detail(key: TranslationKey, count: number, at?: string): string {
  return tf(key, { count: integer(count), time: at === undefined ? '—' : clock(at) })
}

// barTitle 为堆叠条的悬停提示：五类的个数；有其他原因的短暂冷却时（表格没有单独一列）另附说明
function barTitle(model: QuotaOverviewModel): string {
  const counts = [
    `${t('usage.quota.col.available')} ${integer(model.available)}`,
    `${t('usage.quota.col.cooling')} ${integer(model.cooling)}`,
    `${t('usage.quota.col.exhausted')} ${integer(model.exhausted)}`,
    `${t('usage.quota.col.forbidden')} ${integer(model.forbidden)}`,
    `${t('usage.quota.col.other')} ${integer(model.other)}`,
  ].join(' · ')
  return model.other > 0 ? `${counts}. ${detail('usage.quota.otherDetail', model.other)}` : counts
}

const segments = [
  { part: 'available', color: 'bg-green-500' },
  { part: 'cooling', color: 'bg-amber-500' },
  { part: 'exhausted', color: 'bg-red-500' },
  { part: 'forbidden', color: 'bg-gray-500' },
  { part: 'other', color: 'bg-slate-600' },
] as const
</script>

<template>
  <section v-if="!hidden" class="panel min-w-0" data-testid="usage-quota-overview">
    <header class="flex flex-wrap items-center gap-x-4 gap-y-1 border-b border-line px-4 py-3">
      <h3 class="mr-auto text-sm font-medium text-gray-200">
        <span
          v-tooltip="t('usage.quota.help')"
          tabindex="0"
          class="cursor-help underline decoration-gray-700 decoration-dotted underline-offset-4"
          >{{ t('usage.quota.title') }}</span
        >
      </h3>
      <span v-if="overview?.generated_at" class="text-xs text-gray-500 tabular-nums">{{
        tf('usage.quota.asOf', { time: clock(overview.generated_at) })
      }}</span>
      <span v-if="overview?.daily_reset" class="text-xs text-gray-500 tabular-nums">{{
        tf('usage.quota.dailyReset', { time: dateTime(overview.daily_reset) })
      }}</span>
    </header>
    <p v-if="failed" class="px-4 py-3 text-xs text-red-300" role="alert">{{ failed }}</p>
    <p v-else-if="state === null" class="px-4 py-3 text-xs text-gray-500" role="status">
      {{ t('common.loading') }}
    </p>
    <p v-else-if="state === 'notRunning'" class="px-4 py-3 text-xs text-gray-500">
      {{ t('usage.quota.notRunning') }}
    </p>
    <p v-else-if="state === 'pending'" class="px-4 py-3 text-xs text-gray-500">
      {{ t('usage.quota.pending') }}
    </p>
    <p v-else-if="pools.length === 0" class="px-4 py-3 text-xs text-gray-500">
      {{ t('usage.quota.empty') }}
    </p>
    <div v-else class="overflow-x-auto">
      <table class="w-full min-w-[48rem] text-left text-xs tabular-nums">
        <template v-for="pool in pools" :key="pool.pool">
          <thead class="text-gray-500">
            <tr>
              <th scope="colgroup" colspan="7" class="px-4 pt-3 pb-1 font-medium text-gray-300">
                {{ t(poolKeys[pool.pool]) }}
              </th>
            </tr>
            <tr>
              <th scope="col" class="px-4 py-1.5 font-normal">{{ t('usage.quota.col.model') }}</th>
              <th scope="col" class="px-2 py-1.5 text-right font-normal">
                {{ t('usage.quota.col.available') }}/{{ t('usage.quota.col.total') }}
              </th>
              <th scope="col" class="w-48 px-2 py-1.5 font-normal">
                <span class="sr-only">{{ t('usage.quota.col.total') }}</span>
              </th>
              <th scope="col" class="px-2 py-1.5 text-right font-normal">
                {{ t('usage.quota.col.cooling') }}
              </th>
              <th scope="col" class="px-2 py-1.5 text-right font-normal">
                {{ t('usage.quota.col.exhausted') }}
              </th>
              <th scope="col" class="px-2 py-1.5 text-right font-normal">
                {{ t('usage.quota.col.forbidden') }}
              </th>
              <th scope="col" class="px-4 py-1.5 text-right font-normal">
                {{ t('usage.quota.col.recover') }}
              </th>
            </tr>
          </thead>
          <tbody>
            <tr
              v-for="model in pool.models"
              :key="`${pool.pool}:${model.model}`"
              class="border-t border-line/60"
              :class="[
                model.available === 0 ? 'text-yellow-400' : 'text-gray-300',
                quotaOverviewCarried(model) ? 'opacity-60' : '',
              ]"
            >
              <th scope="row" class="max-w-72 px-4 py-2 font-normal">
                <span
                  class="block truncate"
                  :class="model.available === 0 ? '' : 'text-gray-200'"
                  >{{ model.model }}</span
                >
                <span
                  v-if="model.as_of !== undefined"
                  class="block truncate text-[11px] text-gray-500"
                  >{{ tf('usage.quota.carried', { time: clock(model.as_of) }) }}</span
                >
              </th>
              <td class="px-2 py-2 text-right whitespace-nowrap">
                {{ integer(model.available) }}/{{ integer(model.total) }}
              </td>
              <td class="px-2 py-2">
                <div
                  v-tooltip="barTitle(model)"
                  class="flex h-2 w-44 overflow-hidden rounded-full bg-raised"
                  role="img"
                  :aria-label="barTitle(model)"
                >
                  <div
                    v-for="segment in segments"
                    :key="segment.part"
                    :class="segment.color"
                    :style="{ width: `${quotaOverviewShares(model)[segment.part]}%` }"
                  ></div>
                </div>
              </td>
              <td class="px-2 py-2 text-right">
                <span
                  v-if="model.cooling > 0"
                  v-tooltip="
                    detail('usage.quota.coolingDetail', model.cooling, model.cooling_until)
                  "
                  class="cursor-help"
                  >{{ integer(model.cooling) }}</span
                >
                <span v-else class="text-gray-600">0</span>
              </td>
              <td class="px-2 py-2 text-right">
                <span
                  v-if="model.exhausted > 0"
                  v-tooltip="
                    detail('usage.quota.exhaustedDetail', model.exhausted, model.exhausted_until)
                  "
                  class="cursor-help"
                  >{{ integer(model.exhausted) }}</span
                >
                <span v-else class="text-gray-600">0</span>
              </td>
              <td class="px-2 py-2 text-right">
                <span
                  v-if="model.forbidden > 0"
                  v-tooltip="detail('usage.quota.forbiddenDetail', model.forbidden)"
                  class="cursor-help"
                  >{{ integer(model.forbidden) }}</span
                >
                <span v-else class="text-gray-600">0</span>
              </td>
              <td class="px-4 py-2 text-right whitespace-nowrap">{{ recoverText(model) }}</td>
            </tr>
          </tbody>
        </template>
      </table>
    </div>
  </section>
</template>
