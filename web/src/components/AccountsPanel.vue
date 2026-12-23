<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { ApiError, api } from '@/api'
import { trackPendingWrite, useUnsavedGuard } from '@/assetRecovery'
import {
  emptyBulkState,
  runBulk,
  runChunkedBulk,
  type BulkAction,
  type BulkChunkResult,
  type BulkFailure,
  type BulkState,
  type BulkTarget,
  type BulkTaskResult,
} from '@/bulk'
import { stateDotClass, stateKeys, stateTextClass } from '@/accountState'
import { copyText } from '@/clipboard'
import { isCurrentView, requireCurrentView, viewEpoch } from '@/clusterView'
import { confirmAction } from '@/confirm'
import { channelLabelKey, useI18n, type TranslationKey } from '@/i18n'
import { vOverlayClose } from '@/overlay'
import { usePaging } from '@/paging'
import type {
  Account,
  AccountPool,
  AccountDraft,
  AccountRestriction,
  AccountState,
  AuthRecord,
  AuthRecordBasis,
  AuthRecordKind,
  AuthRecordsClearInput,
  AuthRecordsStatus,
  ChromeImportProfile,
  Cooldown,
  FamilyGroup,
  OrgDisabledAccount,
  PermissionDeniedAccount,
  PermissionDeniedModel,
  ProxyPoolAssignment,
  ProxyPoolStatus,
  PartitionWorkerCounters,
  ExtraPoolStatus,
  ProfileExport,
  TrialPlanStatus,
  VaultProfile,
  WorkerCounters,
  WorkerState,
} from '@/types'
import { maskProxy, proxyHasAuth } from '@/proxy'
import {
  ACCOUNT_LEVEL_DENIED,
  accountPlanClass,
  accountTier,
  classifyPermissionDenied,
  clearPlanLimitsInChunks,
  deleteSkippedText,
  deniedAllStale,
  deniedPlanOnly,
  deniedProblem,
  planClearTargets,
  planDeniedAccounts,
  planDeniedMessage,
  planRecordIndex,
  planRecordTag,
  planTagTooltip,
  planTrialTag,
  tierFilterCounts,
  tierFilterMatches,
  tierFilterValues,
  trialCounts,
  type PermissionDeniedView,
  type PlanClearProgress,
  type PlanTier,
  type TierFilter,
} from '@/planClass'
import { serverNow } from '@/serverClock'
import { proxyPoolActive, proxyPoolFixedStatic, slotLabel } from '@/proxyPool'
import {
  DEFAULT_LIMITS,
  famClass,
  familiesBySeq,
  familyByEmail,
  familyFilterGroup,
  familyFilterMatches,
  groupEmails,
  groupSize,
  groupTitle,
  matchFamilyIds,
  openManualCopy,
  openProfileEditor,
  openVaultView,
  profileByEmail,
  useAccountIndex,
  useFamilyStatus,
  useVaultData,
  vaultData,
  vaultErrorText,
  vaultNav,
  vaultStatus,
  type FamilyFilter,
  type FamilyMembership,
} from '@/vault'
import {
  attentionSummary,
  categoryCounts,
  expirySortKey,
  familyRowCounts,
  isExpiryCategory,
  isFamilyCategory,
} from '@/familyTier'
import OnboardingPanel from './OnboardingPanel.vue'
import StudioKeysPanel from './StudioKeysPanel.vue'
import ProxyInput from './ProxyInput.vue'
import UiIcon from './UiIcon.vue'
import UiPager from './UiPager.vue'
import UiSelect from './UiSelect.vue'
import FamilyBadge from './vault/FamilyBadge.vue'
import FamilyExpiryBadge from './vault/FamilyExpiryBadge.vue'
import FamilyFilterMenu from './vault/FamilyFilterMenu.vue'
import FamilyTierTag from './vault/FamilyTierTag.vue'
import SecretMenu from './vault/SecretMenu.vue'

const props = defineProps<{
  accounts: Account[]
  loading: boolean
  error: string
  // extra 为计入补充池的 Worker 的账户（状态接口的 extra_ids；旧版服务端或补充池没有 Worker 时为空）
  workerSets: { warm: Set<string>; starting: Set<string>; extra?: Set<string> }
  workerCounts: WorkerCounters | null
  ultraWorkerCounts: PartitionWorkerCounters | null
  // proWorkerCounts 为 Pro 分区的 Worker 计数（旧版服务端不返回时为 null）
  proWorkerCounts?: PartitionWorkerCounters | null
  // extraPool 为状态接口的补充池概况（补充池关闭且没有补充池 Worker、或旧版服务端时为 null）
  extraPool?: ExtraPoolStatus | null
  // proxyPool 为状态接口的 IP 池实时状态（每 3 秒更新）：assignments 给出每个账户当前用的端口或会话；没有开启时为 null
  proxyPool: ProxyPoolStatus | null
  cooldowns: Cooldown[]
  // authRecords 为状态接口的需要登录记录与后台浏览器复核（没有记录、旧版服务端时为 null）
  authRecords?: AuthRecordsStatus | null
  // trialPlan 为状态接口的试用档计数（没有账户有试用档记录、旧版服务端时为 null）：这里只用它的 off（TRIAL_PLAN_MODE=off，分类照显示、
  // 标“未生效”）；页头计数、权益筛选与权益标签都按账户列表的 plan_class 算，三处同一来源
  trialPlan?: TrialPlanStatus | null
}>()

const emit = defineEmits<{
  refresh: []
  notice: [message: string, tone: 'success' | 'error']
}>()

const { t, tf } = useI18n()
// studioKeys 为 AI Studio API Key 卡片：账户行的“获取 Key”与选中账户的批量按钮把账户交给它排队（服务端逐个处理、按间隔等待）
const studioKeys = ref<InstanceType<typeof StudioKeysPanel> | null>(null)
function fetchStudioKeys(ids: string[]): void {
  void studioKeys.value?.fetchKeys(ids)
}
const defaultAccountLocale = navigator.language || 'en-US'
const defaultAccountTimezone = Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC'

// ---------- 模型冷却概况 ----------

interface CooldownGroup {
  key: string
  model: string
  channel: Cooldown['channel']
  accounts: number
  earliest: number
  latest: number
  reason: string
}

// 每秒刷新一次倒计时
const clock = ref(Date.now())
let clockTimer: number | undefined
onMounted(() => {
  clockTimer = window.setInterval(() => {
    clock.value = Date.now()
  }, 1000)
})
onBeforeUnmount(() => {
  if (clockTimer !== undefined) window.clearInterval(clockTimer)
})

const parsedCooldowns = computed(() =>
  props.cooldowns
    .map((cooldown) => ({ cooldown, until: Date.parse(cooldown.until) }))
    .filter((item) => Number.isFinite(item.until)),
)

// cooldownSummary 按模型与通道汇总仍在冷却中的账号：账号数、最早与最晚恢复时间、最常见原因。需要验证账号整户暂停中的账户
// （forbiddenCooldownState.verifyPaused 的全部键，不看账户状态）整个不计：整户暂停按账户目录里的每个模型展开成一条冷却，原样计入时
// 每个模型都多出这些 30 天的冷却，账号数、全部恢复与主要原因都被它们占满；它们另见需要验证账号汇总块，标题后只写一句“另有 N 个”。
// 倒计时按秒级 clock，暂停集合沿用 forbiddenCooldownState 的分钟级 minuteClock（minuteClock 不晚于 clock）：仍生效的暂停一定在集合里，
// 暂停到期后最多一分钟内该账户的其余冷却仍不计、仍算在“另有 N 个”里，下一分钟随 403 列表与汇总块同时恢复计入，三处口径一致
const cooldownSummary = computed(() => {
  const now = clock.value
  const { verifyPaused } = forbiddenCooldownState.value
  const accountIDs = new Set<string>()
  // verifyModelIDs 为有单个模型需要验证冷却的账户：只跳过这一条（30 天的暂停会占满该模型的账号数与全部恢复），该账户其他冷却照计
  const verifyModelIDs = new Set<string>()
  const groups = new Map<string, { group: CooldownGroup; ids: Set<string>; reasons: Map<string, number> }>()
  let entries = 0
  let earliest = Number.POSITIVE_INFINITY
  let latest = 0
  for (const { cooldown, until } of parsedCooldowns.value) {
    if (until <= now || verifyPaused.has(cooldown.account_id)) continue
    if (cooldownVerifyKind(cooldown) === 'model') {
      verifyModelIDs.add(cooldown.account_id)
      continue
    }
    entries += 1
    accountIDs.add(cooldown.account_id)
    earliest = Math.min(earliest, until)
    latest = Math.max(latest, until)
    const key = `${cooldown.channel}:${cooldown.model_id}`
    let entry = groups.get(key)
    if (!entry) {
      entry = {
        group: { key, model: cooldown.model_id, channel: cooldown.channel, accounts: 0, earliest: until, latest: until, reason: '' },
        ids: new Set<string>(),
        reasons: new Map<string, number>(),
      }
      groups.set(key, entry)
    }
    entry.ids.add(cooldown.account_id)
    entry.group.earliest = Math.min(entry.group.earliest, until)
    entry.group.latest = Math.max(entry.group.latest, until)
    const reason = (cooldown.reason ?? '').trim()
    if (reason) entry.reasons.set(reason, (entry.reasons.get(reason) ?? 0) + 1)
  }
  const list: CooldownGroup[] = []
  for (const { group, ids, reasons } of groups.values()) {
    let topReason = ''
    let topCount = 0
    for (const [reason, count] of reasons) {
      if (count > topCount) {
        topReason = reason
        topCount = count
      }
    }
    list.push({ ...group, accounts: ids.size, reason: topReason })
  }
  list.sort((left, right) => right.accounts - left.accounts || left.earliest - right.earliest)
  return {
    accounts: accountIDs.size,
    entries,
    earliest,
    latest,
    groups: list,
    verifyExcluded: verifyPaused.size,
    verifyModelExcluded: verifyModelIDs.size,
  }
})

const showAllCooldowns = ref(false)
const visibleCooldownGroups = computed(() =>
  showAllCooldowns.value ? cooldownSummary.value.groups : cooldownSummary.value.groups.slice(0, 6),
)

// formatRemaining 把距恢复的剩余时间格式化为"X 小时 Y 分" / "X 分 Y 秒" / "X 秒"
function formatRemaining(until: number): string {
  const seconds = Math.max(0, Math.ceil((until - clock.value) / 1000))
  if (seconds <= 0) return t('accounts.cooldownSoon')
  const hours = Math.floor(seconds / 3600)
  const minutes = Math.floor((seconds % 3600) / 60)
  const rest = seconds % 60
  if (hours > 0) return tf('accounts.cooldownHours', { h: hours, m: minutes })
  if (minutes > 0) return tf('accounts.cooldownMinutes', { m: minutes, s: rest })
  return tf('accounts.cooldownSeconds', { s: rest })
}

function formatClock(until: number): string {
  return new Date(until).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false })
}

// ---------- 403 无权限账户 ----------

// 列表的最短刷新间隔：账户与冷却数据在每个请求结束后都会推送，列表不随它们高频请求，最多每 15 秒一次
const PERMISSION_DENIED_REFRESH_MS = 15000
// 收起时显示的账户数
const PERMISSION_DENIED_COLLAPSED = 20

const permissionDenied = ref<PermissionDeniedAccount[]>([])
const showAllPermissionDenied = ref(false)
const permissionDeniedClearing = ref(false)
// permissionDeniedRowClearing 为正在按行清除记录的账户 ID（同一时间只清一行）
const permissionDeniedRowClearing = ref('')
// verifyRequiredClearing 为需要验证账号汇总块正在“清除记录并解除暂停”
const verifyRequiredClearing = ref(false)
let permissionDeniedLoadedAt = 0
let permissionDeniedLoading = false
let permissionDeniedTimer: number | undefined
// permissionDeniedVersion 在清除记录或一键删除后递增：之前发出、之后才返回的读取结果不再覆盖列表
let permissionDeniedVersion = 0

const visiblePermissionDenied = computed(() =>
  showAllPermissionDenied.value
    ? permissionDeniedListed.value
    : permissionDeniedListed.value.slice(0, PERMISSION_DENIED_COLLAPSED),
)

// 所属组织停用了 AI Studio 的账户（与 403 无权限账户同一个接口读取、同一节奏刷新；旧版服务没有时为空、不显示）
const orgDisabled = ref<OrgDisabledAccount[]>([])
const showAllOrgDisabled = ref(false)
const orgDisabledClearing = ref(false)
const orgDisabledDeleting = ref(false)

const visibleOrgDisabled = computed(() =>
  showAllOrgDisabled.value
    ? orgDisabled.value
    : orgDisabled.value.slice(0, PERMISSION_DENIED_COLLAPSED),
)

// orgDisabledSourceKeys 为服务端来源（启动、模型目录、验证、登录、请求、登录复核）的界面文案；不认识的来源原样显示
const orgDisabledSourceKeys: Record<string, TranslationKey> = {
  启动: 'accounts.orgDisabledSourceStartup',
  模型目录: 'accounts.orgDisabledSourceCatalog',
  验证: 'accounts.orgDisabledSourceVerify',
  登录: 'accounts.orgDisabledSourceLogin',
  请求: 'accounts.orgDisabledSourceRequest',
  登录复核: 'accounts.orgDisabledSourceRecheck',
}

function orgDisabledSource(source: string): string {
  const key = orgDisabledSourceKeys[source]
  return key === undefined ? source : t(key)
}

// orgDisabledSources 为来源一栏：第一次进入的来源，最近一次不同时接在后面
function orgDisabledSources(account: OrgDisabledAccount): string {
  const first = orgDisabledSource(account.source)
  if (account.last_source === '' || account.last_source === account.source) return first
  return `${first} → ${orgDisabledSource(account.last_source)}`
}

// applyProblemLists 写入一次读取的两份列表
function applyProblemLists(lists: {
  permissionDenied: PermissionDeniedAccount[]
  orgDisabled: OrgDisabledAccount[]
}): void {
  permissionDenied.value = lists.permissionDenied
  orgDisabled.value = lists.orgDisabled
  if (orgDisabled.value.length <= PERMISSION_DENIED_COLLAPSED) showAllOrgDisabled.value = false
}

// loadPermissionDenied 读取 403 无权限账户与组织停用账户列表；失败时保留上一次的列表（旧版服务没有这个接口时不显示）
async function loadPermissionDenied(): Promise<void> {
  if (permissionDeniedLoading) return
  permissionDeniedLoading = true
  permissionDeniedLoadedAt = Date.now()
  const version = permissionDeniedVersion
  try {
    const lists = await api.accountProblemLists()
    if (version === permissionDeniedVersion) applyProblemLists(lists)
  } catch {
    // 保留上一次的列表
  } finally {
    permissionDeniedLoading = false
  }
}

// schedulePermissionDeniedLoad 账户或冷却数据变化后刷新列表；距上次刷新不到 15 秒时推迟到满 15 秒，期间的变化合并为一次
function schedulePermissionDeniedLoad(): void {
  if (permissionDeniedTimer !== undefined) return
  const wait = Math.max(0, permissionDeniedLoadedAt + PERMISSION_DENIED_REFRESH_MS - Date.now())
  permissionDeniedTimer = window.setTimeout(() => {
    permissionDeniedTimer = undefined
    void loadPermissionDenied()
  }, wait)
}

watch([() => props.accounts, () => props.cooldowns], schedulePermissionDeniedLoad)
onMounted(() => {
  void loadPermissionDenied()
})
onBeforeUnmount(() => {
  if (permissionDeniedTimer !== undefined) window.clearTimeout(permissionDeniedTimer)
})

// 陈旧的 403 记录：不是账户级（需要验证账号）的模型条目，最近一次 403 早于 PERMISSION_DENIED_STALE_HOURS 小时、且账户此刻不在
// 403 冷却或暂停里。阈值取 72 小时：单模型 403 冷却最长一档到太平洋时间次日零点（不超过 24 小时、至少 6 小时，见 forbidden_guard.go 的
// forbiddenModelCooldownUntil），多模型连续 403 的自动暂停为 30 分钟（forbiddenPause），都不超过 24 小时，再留两天余量；需要验证账号的
// 整户暂停（30 天）是账户级的，账户级条目从不算陈旧。一个账户的 403 模型条目都陈旧时不计入“出问题”，上方 403 列表里仍列出并灰显
const PERMISSION_DENIED_STALE_HOURS = 72
const PERMISSION_DENIED_STALE_MS = PERMISSION_DENIED_STALE_HOURS * 60 * 60 * 1000
// 服务端 forbiddenCooldown 认得的 403 冷却原因：单模型 403 冷却的前缀，多模型连续 403 自动暂停（含需要验证账号的整户暂停）的后缀
const FORBIDDEN_MODEL_REASON_PREFIX = '无权限（模型）: '
const FORBIDDEN_PAUSE_REASON_SUFFIX = '次返回 403 无权限，自动暂停'
// 账户级的 403（需要验证账号）ACCOUNT_LEVEL_DENIED 见 planClass.ts（与服务端 accountLevelPermissionDenied 相同）
// 单个模型需要验证账号的冷却原因开头（服务端 ModelVerifyRequiredReason）：旧版服务的冷却列表不带 verify 字段时按它区分整户暂停
const MODEL_VERIFY_REASON_PREFIX = '单个模型需要验证账号'
// 需要验证账号的两个桶：account 为整户（整户暂停此刻生效，或登记里账户级 403 涉及 2 个及以上模型），model 为单个模型需要验证（其余）。
// 与服务端判定同一口径（见 permission_denied.go 的 verifyAccountWideModels），一个账户只进一个桶
const VERIFY_ACCOUNT_WIDE_MODELS = 2
type VerifyBucket = 'account' | 'model'

// normalizeVerifyModel 把模型名归一（去掉 models/ 前缀、转小写），与服务端 normalizeGuardModel 相同：同一模型的不同写法只算一个
function normalizeVerifyModel(model: string): string {
  return model
    .trim()
    .replace(/^models\//, '')
    .toLowerCase()
}

// cooldownVerifyKind 返回冷却的需要验证账号种类：优先用服务端的 verify 字段；旧版服务没有这个字段时按原因判断
// （以 403 自动暂停的后缀结尾、含 verify-account；以单个模型需要验证的开头开头的是单个模型，其余为整户）
function cooldownVerifyKind(cooldown: Cooldown): VerifyBucket | undefined {
  if (cooldown.verify === 'account' || cooldown.verify === 'model') return cooldown.verify
  const reason = (cooldown.reason ?? '').trim()
  if (!reason.endsWith(FORBIDDEN_PAUSE_REASON_SUFFIX) || !ACCOUNT_LEVEL_DENIED.test(reason))
    return undefined
  return reason.startsWith(MODEL_VERIFY_REASON_PREFIX) ? 'model' : 'account'
}

// minuteClock 为按分钟取整的当前时间：陈旧判断不需要秒级精度，“出问题”的统计不随每秒的倒计时重新计算
const minuteClock = computed(() => Math.floor(clock.value / 60000) * 60000)

// forbiddenCooldownState 为此刻仍在 403 冷却或暂停里的账户，其中需要验证账号整户暂停的账户（账户 ID → 暂停原因与邮箱），
// 以及有单个模型需要验证冷却的账户（账户 ID → 邮箱与各模型：归一的模型名 → 显示用的模型名与恢复时间）。冷却列表把整户暂停按账户目录里的
// 每个模型展开、原因相同，单个模型的 Playground 与 Build 各一条，这里按账户合并。种类按服务端的 verify 字段，不再按原因猜
// （原先按后缀与 verify-account 判断，单个模型需要验证的冷却会被当成整户暂停）
const forbiddenCooldownState = computed(() => {
  const now = minuteClock.value
  const cooling = new Set<string>()
  const verifyPaused = new Map<string, { reason: string; label: string }>()
  const verifyModelCooled = new Map<
    string,
    { label: string; models: Map<string, { model: string; until: number }> }
  >()
  for (const { cooldown, until } of parsedCooldowns.value) {
    if (until <= now) continue
    const reason = (cooldown.reason ?? '').trim()
    const pause = reason.endsWith(FORBIDDEN_PAUSE_REASON_SUFFIX)
    if (pause || reason.startsWith(FORBIDDEN_MODEL_REASON_PREFIX)) cooling.add(cooldown.account_id)
    const kind = cooldownVerifyKind(cooldown)
    const label = cooldown.account_label || cooldown.account_id
    if (kind === 'account') {
      verifyPaused.set(cooldown.account_id, { reason, label })
    } else if (kind === 'model') {
      let entry = verifyModelCooled.get(cooldown.account_id)
      if (entry === undefined) {
        entry = { label, models: new Map() }
        verifyModelCooled.set(cooldown.account_id, entry)
      }
      const key = normalizeVerifyModel(cooldown.model_id)
      const current = entry.models.get(key)
      if (current === undefined || until > current.until)
        entry.models.set(key, { model: cooldown.model_id, until })
    }
  }
  return { cooling, verifyPaused, verifyModelCooled }
})

// planRecords 为各账户有试用档记录的模型（账户列表的 plan_limits，归一的模型名）
const planRecords = computed(() => planRecordIndex(props.accounts))

// permissionDeniedViews 为每个 403 账户的分类（verify、fresh、stale、plan 与计入“出问题”原因的条目，见 planClass.ts 的
// classifyPermissionDenied）：原文是“订阅不含此模型”、这个号在这个模型上有试用档记录的条目分到 plan，不计入“出问题”，也不按 72 小时判断陈旧
const permissionDeniedViews = computed(() => {
  const now = minuteClock.value
  const { cooling } = forbiddenCooldownState.value
  const views = new Map<string, PermissionDeniedView<PermissionDeniedModel>>()
  for (const account of permissionDenied.value) {
    views.set(
      account.id,
      classifyPermissionDenied(
        account.models,
        planRecords.value.get(account.id),
        cooling.has(account.id),
        now,
        PERMISSION_DENIED_STALE_MS,
      ),
    )
  }
  return views
})

// permissionDeniedStaleView 返回账户的分类；账户的 403 记录全部陈旧（没有账户级条目、不陈旧的条目为 0）时才返回，其余为 undefined
function permissionDeniedStaleView(
  account: PermissionDeniedAccount,
): PermissionDeniedView<PermissionDeniedModel> | undefined {
  const view = permissionDeniedViews.value.get(account.id)
  return view !== undefined && deniedAllStale(view) ? view : undefined
}

// verifyHiddenIDs 为不在“403 无权限账户”卡片里列出的账户：登记里有账户级条目（需要验证账号）的，以及需要验证账号整户暂停仍生效的，
// 不看账户状态。线上这类账户成百上千、整户暂停 30 天，原先和普通 403 列在一起，真正要看的普通 403 被淹没；它们另见需要验证账号汇总块
// （汇总块的计数与“出问题（403）→ 需要验证账号”同一口径，不含需要登录、组织已停用、不可用的账户）
const verifyHiddenIDs = computed(() => new Set<string>(verifyBuckets.value.keys()))

// verifyBuckets 为需要验证账号的账户分到的桶（与服务端同一口径，见 VERIFY_ACCOUNT_WIDE_MODELS）：整户暂停此刻生效、或登记里账户级 403
// 涉及 2 个及以上模型的为 account；其余有账户级登记、或只有单个模型需要验证冷却（登记已清除）的为 model。不看账户状态
const verifyBuckets = computed(() => {
  const { verifyPaused, verifyModelCooled } = forbiddenCooldownState.value
  const buckets = new Map<string, VerifyBucket>()
  for (const id of verifyPaused.keys()) buckets.set(id, 'account')
  for (const [id, view] of permissionDeniedViews.value) {
    if (buckets.has(id) || view.verifyModels.length === 0) continue
    const models = new Set(view.verifyModels.map((model) => normalizeVerifyModel(model.model)))
    buckets.set(id, models.size >= VERIFY_ACCOUNT_WIDE_MODELS ? 'account' : 'model')
  }
  for (const id of verifyModelCooled.keys()) if (!buckets.has(id)) buckets.set(id, 'model')
  return buckets
})

// permissionDeniedListed 为卡片里列出的普通 403 账户（含陈旧的）：标题计数、陈旧个数、行、展开全部、复制全部邮箱、下载列表、
// 清除记录与一键删除都只针对它
const permissionDeniedListed = computed(() =>
  permissionDenied.value.filter((account) => !verifyHiddenIDs.value.has(account.id)),
)

const permissionDeniedStaleCount = computed(
  () => permissionDeniedListed.value.filter((account) => permissionDeniedStaleView(account)).length,
)

// permissionDeniedPlanOnly 判断账户的 403 记录只有“订阅不含此模型”且有试用档记录的条目（试用档，其余模型照常能用）：不计入“出问题”，
// 一键删除也不删它（同陈旧的账户）
function permissionDeniedPlanOnly(account: PermissionDeniedAccount): boolean {
  const view = permissionDeniedViews.value.get(account.id)
  return view !== undefined && deniedPlanOnly(view)
}
const permissionDeniedPlanOnlyCount = computed(
  () => permissionDeniedListed.value.filter(permissionDeniedPlanOnly).length,
)

// formatShortTime 把时间写成本机时区的“MM-DD HH:MM”（与表格“最近一次”同一时区）
function formatShortTime(value: string): string {
  const time = Date.parse(value)
  if (!Number.isFinite(time)) return '—'
  const date = new Date(time)
  const pad = (number: number) => String(number).padStart(2, '0')
  return `${pad(date.getMonth() + 1)}-${pad(date.getDate())} ${pad(date.getHours())}:${pad(date.getMinutes())}`
}

// modelSeen 为模型的“最近 MM-DD HH:MM · N 次”
function modelSeen(model: PermissionDeniedModel): string {
  return tf('accounts.permissionDeniedSeen', {
    time: formatShortTime(model.last_at),
    count: model.count,
  })
}

// lastRequestText 为模型最近一次 403 的请求来源：“最近一次请求：path · 请求名 · N 条消息 · 图片 N · 文件 N · ID …”；
// 旧记录没有来源时为空
function lastRequestText(model: PermissionDeniedModel): string {
  const last = model.last_request
  if (last === undefined) return ''
  const parts = [
    last.path || '—',
    tf('accounts.permissionDeniedRequestModel', { model: last.requested_model || model.model }),
    tf('accounts.permissionDeniedRequestMessages', { count: last.messages ?? 0 }),
    tf('accounts.permissionDeniedRequestImages', { count: last.images ?? 0 }),
    tf('accounts.permissionDeniedRequestFiles', { count: last.files ?? 0 }),
  ]
  if (last.id) parts.push(`ID ${last.id}`)
  return tf('accounts.permissionDeniedLastRequest', { detail: parts.join(' · ') })
}

// latestRequestText 为模型一栏下的小字：账户里最近一次带请求来源的 403（模型按最近一次从新到旧排列），有多个模型时前面写模型名
function latestRequestText(account: PermissionDeniedAccount): string {
  const model = account.models.find((item) => item.last_request !== undefined)
  if (model === undefined) return ''
  const text = lastRequestText(model)
  return account.models.length > 1 ? `${model.model}：${text}` : text
}

// permissionDeniedModels 把账户的 403 模型格式化为"模型（通道）"，按最近一次从新到旧；原文是“订阅不含此模型”的条目后面标出来
function permissionDeniedModels(account: PermissionDeniedAccount): string {
  return account.models
    .map((model) => {
      const channels = model.channels.map((channel) => t(channelLabelKey(channel))).join('/')
      const text = channels === '' ? model.model : `${model.model} (${channels})`
      return planDeniedMessage(model.message) ? `${text} · ${t('accounts.planDeniedTag')}` : text
    })
    .join(', ')
}

// permissionDeniedPlan 判断 403 列表的这一行有“订阅不含此模型”的条目（标签与“清除试用档记录”按钮）
function permissionDeniedPlan(account: PermissionDeniedAccount): boolean {
  return account.models.some((model) => planDeniedMessage(model.message))
}

// permissionDeniedHasPlan 表示卡片列出的行里有“订阅不含此模型”的条目：标题旁的提示换一句（重新上传认证文件只清 403 登记、不清试用档记录，
// 对这类行不是办法），没有时同原来
const permissionDeniedHasPlan = computed(() =>
  permissionDeniedListed.value.some(permissionDeniedPlan),
)

// permissionDeniedDetail 为模型一栏的悬停提示：每个模型的最近时间、次数、是否陈旧、上游原文与最近一次请求
function permissionDeniedDetail(account: PermissionDeniedAccount): string {
  const view = permissionDeniedViews.value.get(account.id)
  return account.models
    .map((model) => {
      const stale = view?.stale.includes(model)
        ? ` · ${t('accounts.permissionDeniedStaleShort')}`
        : ''
      const head = `${model.model} · ${modelSeen(model)}${stale}${model.message ? `: ${model.message}` : ''}`
      const request = lastRequestText(model)
      return request === '' ? head : `${head}\n  ${request}`
    })
    .join('\n')
}

function formatDateTime(value: string): string {
  const time = Date.parse(value)
  if (!Number.isFinite(time)) return '—'
  return new Date(time).toLocaleString([], {
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hour12: false,
  })
}

// downloadPermissionDenied 下载卡片里列出的普通 403 账户的邮箱列表（txt，每行一个，与“复制全部邮箱”的内容相同，不含需要验证账号的账户）
function downloadPermissionDenied(): void {
  downloadEmails(permissionDeniedListed.value, 'permission-denied-accounts')
}

// downloadVerifyRequired 下载需要验证账号汇总块的邮箱列表（txt，每行一个）
function downloadVerifyRequired(): void {
  downloadEmails(verifyRequiredAccounts.value, 'verify-required-accounts')
}

// downloadVerifyModel 下载“403 单个模型需要验证”块的邮箱列表（txt，每行一个）
function downloadVerifyModel(): void {
  downloadEmails(verifyModelAccounts.value, 'verify-model-accounts')
}

// downloadOrgDisabled 下载组织停用账户的邮箱列表（txt，每行一个）
function downloadOrgDisabled(): void {
  downloadEmails(orgDisabled.value, 'org-disabled-accounts')
}

// downloadEmails 把账户邮箱下载为 txt（每行一个），文件名为 prefix 加时间
function downloadEmails(accounts: readonly { label: string }[], prefix: string): void {
  if (accounts.length === 0) return
  const text = `${accounts.map((account) => account.label).join('\n')}\n`
  const url = URL.createObjectURL(new Blob([text], { type: 'text/plain;charset=utf-8' }))
  const now = new Date()
  const pad = (value: number) => String(value).padStart(2, '0')
  const stamp = `${now.getFullYear()}${pad(now.getMonth() + 1)}${pad(now.getDate())}-${pad(now.getHours())}${pad(now.getMinutes())}`
  const link = document.createElement('a')
  link.href = url
  link.download = `${prefix}-${stamp}.txt`
  document.body.appendChild(link)
  link.click()
  link.remove()
  window.setTimeout(() => URL.revokeObjectURL(url), 1000)
}

// PERMISSION_DENIED_CLEAR_CHUNK 为按账户清除 403 记录时每次请求提交的账户数。清除接口不限账户个数，请求体受管理接口 8 MiB 的上限
// 约束（每个账户 ID 几十字节，上千个也只有几十 KB，远到不了）；仍按 500 个一批（与一键删除相同），服务端每次按号池对照账户 ID 的
// 耗时有上限，一批失败时前面已清除的照常生效、提示写明已清除多少
const PERMISSION_DENIED_CLEAR_CHUNK = 500

// ClearProgress 为分批清除的累计结果：requests 为已成功的请求数，sent 为这些请求提交的账户 ID，cleared 与 lifted 为服务端清除了登记、
// 解除了需要验证账号整户暂停的账户数
interface ClearProgress {
  requests: number
  sent: string[]
  cleared: number
  lifted: number
}

function newClearProgress(): ClearProgress {
  return { requests: 0, sent: [], cleared: 0, lifted: 0 }
}

// clearPermissionDeniedInChunks 按账户 ID 分批调用清除接口，progress 随每批累加；某一批失败时抛出，progress 留着已完成的部分。
// keep 不为空时每批提交前用它再筛一次（前面几批清除期间列表可能又刷新过），筛掉的不提交
async function clearPermissionDeniedInChunks(
  ids: readonly string[],
  progress: ClearProgress,
  keep?: (ids: readonly string[]) => string[],
): Promise<void> {
  for (let start = 0; start < ids.length; start += PERMISSION_DENIED_CLEAR_CHUNK) {
    const slice = ids.slice(start, start + PERMISSION_DENIED_CLEAR_CHUNK)
    const chunk = keep === undefined ? slice : keep(slice)
    if (chunk.length === 0) continue
    const result = await api.clearPermissionDenied({ account_ids: chunk })
    progress.requests += 1
    progress.sent.push(...chunk)
    progress.cleared += result.cleared
    progress.lifted += result.lifted ?? 0
  }
}

// clearFailed 提示分批清除的错误：已有成功的批次时写明已清除与已解除的账户数，否则同其他写操作
function clearFailed(error: unknown, progress: ClearProgress): void {
  if (progress.requests === 0) {
    actionError(error)
    return
  }
  emit(
    'notice',
    tf('accounts.permissionDeniedClearPartial', {
      cleared: progress.cleared,
      lifted: progress.lifted,
      error: messageOf(error),
    }),
    'error',
  )
}

// afterClear 在分批清除之后（成功或中途失败）收尾：已提交的账户先从列表里移除（之前发出、之后才返回的读取结果不再覆盖），
// 再重新读取列表并刷新账户状态（解除了整户暂停的账户重新参与调度）
function afterClear(progress: ClearProgress): void {
  if (progress.requests === 0) return
  const sent = new Set(progress.sent)
  permissionDeniedVersion += 1
  permissionDenied.value = permissionDenied.value.filter((account) => !sent.has(account.id))
  if (permissionDeniedListed.value.length <= PERMISSION_DENIED_COLLAPSED) {
    showAllPermissionDenied.value = false
  }
  emit('refresh')
  void loadPermissionDenied()
}

// clearPermissionDenied 清除卡片里列出的普通 403 账户的记录：按确认时列出的账户 ID 分批调用清除接口（原先发 all，连同上千个
// 需要验证账号的账户一起清除、解除它们的整户暂停）。需要验证账号的账户（verifyHiddenIDs）的登记与整户暂停一律不动。服务端对传入的
// 每个账户都会解除需要验证账号的整户暂停，而 403 发生时登记与暂停就已写好、冷却列表要等那次请求结束才推送：确认框打开期间刚转为
// 需要验证账号的账户，前端可能还不知道。所以与一键删除一样，确认后先重新读取一次列表，只提交确认时列出、此刻仍列在卡片里的账户
// （登记里有了账户级条目的已移出卡片），每批提交前再对照一次当前列表。剩下的窗口只有读取到提交之间的一次往返：那期间才转为需要验证账号
// 的账户会被解除暂停，它仍未验证，下一次请求会再返回 403 并重新暂停。不解除单模型 403 冷却与多模型 403 自动暂停
async function clearPermissionDenied(): Promise<void> {
  const confirmed = permissionDeniedListed.value.map((account) => account.id)
  if (confirmed.length === 0 || clearBusy()) return
  const view = viewEpoch()
  const verify = verifyRequiredAccounts.value.length + verifyModelAccounts.value.length
  // 有“订阅不含此模型”条目的账户：服务端清 403 登记时连同对应的试用档记录一起清（被挡的模型重新派给它们），确认框写明
  const plan = planDeniedAccounts(confirmed, permissionDeniedViews.value)
  const text =
    tf('accounts.permissionDeniedClearConfirm', { count: confirmed.length }) +
    (verify > 0 ? tf('accounts.permissionDeniedClearKeepVerify', { count: verify }) : '') +
    (plan > 0 ? tf('accounts.permissionDeniedClearPlan', { count: plan }) : '')
  if (!(await confirmAction(text, t('accounts.permissionDeniedClear')))) return
  if (clearBusy()) return
  permissionDeniedClearing.value = true
  const progress = newClearProgress()
  // listedNow 返回 ids 里此刻仍列在卡片里的账户（不含需要验证账号的，见 permissionDeniedListed）
  const listedNow = (ids: readonly string[]): string[] => {
    const listed = new Set(permissionDeniedListed.value.map((account) => account.id))
    return ids.filter((id) => listed.has(id))
  }
  // clearStillListed 重新读取列表之后清除。重读的错误不抛出，所以另看一次是不是还在查看确认时的那台服务器
  const clearStillListed = async (): Promise<void> => {
    await readPermissionDeniedNow()
    requireCurrentView(view)
    await clearPermissionDeniedInChunks(listedNow(confirmed), progress, listedNow)
  }
  try {
    // 整段登记为在途：切换查看的服务器时等它做完，不会读的是一台、清的是另一台
    await trackPendingWrite(clearStillListed())
    emit(
      'notice',
      tf('accounts.permissionDeniedCleared', { count: progress.cleared }) + liftedNotice(progress),
      'success',
    )
  } catch (error) {
    clearFailed(error, progress)
  } finally {
    permissionDeniedClearing.value = false
    afterClear(progress)
  }
}

// clearBusy 表示正在清除记录（卡片的“清除记录”、按行“清除”或汇总块的“清除记录并解除暂停”），同一时间只做一件
function clearBusy(): boolean {
  return (
    permissionDeniedClearing.value ||
    verifyRequiredClearing.value ||
    permissionDeniedRowClearing.value !== ''
  )
}

// clearPermissionDeniedAccount 清除一个账户的 403 记录（每行的“清除”，与“清除记录”相同：不解除单模型 403 冷却；卡片里只列普通 403，
// 万一这期间转为需要验证账号，服务端一并解除它的整户暂停，提示里写明），成功后刷新列表与账户状态
async function clearPermissionDeniedAccount(account: PermissionDeniedAccount): Promise<void> {
  if (clearBusy()) return
  permissionDeniedRowClearing.value = account.id
  try {
    const result = await trackPendingWrite(api.clearPermissionDenied({ account_ids: [account.id] }))
    permissionDeniedVersion += 1
    permissionDenied.value = permissionDenied.value.filter((item) => item.id !== account.id)
    if (permissionDeniedListed.value.length <= PERMISSION_DENIED_COLLAPSED) {
      showAllPermissionDenied.value = false
    }
    emit(
      'notice',
      tf(
        result.cleared > 0
          ? 'accounts.permissionDeniedRowCleared'
          : 'accounts.permissionDeniedRowMissing',
        { label: account.label },
      ) + liftedNotice(result),
      'success',
    )
    emit('refresh')
    void loadPermissionDenied()
  } catch (error) {
    actionError(error)
  } finally {
    permissionDeniedRowClearing.value = ''
  }
}

// clearVerifyModelAccount 清除“403 单个模型需要验证”块里一个账户的 403 记录并解除它这个模型的暂停（服务端按清除 403 记录解除需要验证账号的
// 两种暂停）：该模型重新参与调度，没在官网验证的下一次请求会再返回 403 并重新暂停。“订阅不含此模型”的条目连同试用档记录一起清（行说明
// verifyModelClearRowHelp 写明）。成功后刷新列表与账户状态
async function clearVerifyModelAccount(row: { id: string; label: string }): Promise<void> {
  if (clearBusy()) return
  permissionDeniedRowClearing.value = row.id
  try {
    const result = await trackPendingWrite(api.clearPermissionDenied({ account_ids: [row.id] }))
    permissionDeniedVersion += 1
    permissionDenied.value = permissionDenied.value.filter((item) => item.id !== row.id)
    emit(
      'notice',
      tf('accounts.verifyModelRowCleared', { label: row.label }) + liftedNotice(result),
      'success',
    )
    emit('refresh')
    void loadPermissionDenied()
  } catch (error) {
    actionError(error)
  } finally {
    permissionDeniedRowClearing.value = ''
  }
}

// liftedNotice 为清除结果里解除需要验证账号整户暂停的说明（旧版服务不返回 lifted，按 0 计）
function liftedNotice(result: { lifted?: number }): string {
  const lifted = result.lifted ?? 0
  return lifted > 0 ? tf('accounts.permissionDeniedLiftedMore', { count: lifted }) : ''
}

// liftVerifyRequired 清除需要验证账号汇总块里 N 个账户的 403 记录并解除它们的整户暂停（按确认时的账户 ID 分批调用清除接口；
// 登记表里没有、只有暂停的账户同样解除）：它们重新参与调度，没在官网验证的账户下一次请求会再返回 403 并重新暂停（那次请求换号重试）。
// 单模型 403 冷却不变
async function liftVerifyRequired(): Promise<void> {
  const targets = verifyRequiredAccounts.value.map((account) => account.id)
  if (targets.length === 0 || clearBusy()) return
  // 另有“订阅不含此模型”条目的账户：清除接口清 403 登记时连同对应的试用档记录一起清（与卡片的“清除记录”相同），确认框写明
  const plan = planDeniedAccounts(targets, permissionDeniedViews.value)
  if (
    !(await confirmAction(
      tf('accounts.verifyRequiredLiftConfirm', { count: targets.length }) +
        (plan > 0 ? tf('accounts.verifyRequiredLiftPlan', { count: plan }) : ''),
      t('accounts.verifyRequiredLift'),
    ))
  )
    return
  if (clearBusy()) return
  verifyRequiredClearing.value = true
  const progress = newClearProgress()
  try {
    await trackPendingWrite(clearPermissionDeniedInChunks(targets, progress))
    emit(
      'notice',
      tf('accounts.verifyRequiredLifted', { cleared: progress.cleared, lifted: progress.lifted }),
      'success',
    )
  } catch (error) {
    clearFailed(error, progress)
  } finally {
    verifyRequiredClearing.value = false
    afterClear(progress)
  }
}

// clearOrgDisabled 清除全部组织停用账户的状态，立即恢复调度（仍被组织停用的账户再次启动或同步时重新列出）
async function clearOrgDisabled(): Promise<void> {
  const count = orgDisabled.value.length
  if (count === 0) return
  if (
    !(await confirmAction(
      tf('accounts.orgDisabledClearConfirm', { count }),
      t('accounts.orgDisabledClear'),
    ))
  )
    return
  orgDisabledClearing.value = true
  try {
    const result = await trackPendingWrite(api.clearOrgDisabled({ all: true }))
    permissionDeniedVersion += 1
    orgDisabled.value = []
    showAllOrgDisabled.value = false
    emit('notice', tf('accounts.orgDisabledCleared', { count: result.cleared }), 'success')
    emit('refresh')
  } catch (error) {
    actionError(error)
  } finally {
    orgDisabledClearing.value = false
  }
}

// ---------- 需要登录记录（重启前已判定的需要重新登录、停放的疑似） ----------

// authSourceKeys 为需要登录记录的来源（服务端的中文枚举）的界面文案；不认识的来源原样显示
const authSourceKeys: Record<string, TranslationKey> = {
  启动: 'accounts.authSourceStartup',
  管理验证: 'accounts.authSourceVerify',
  生成: 'accounts.authSourceGeneration',
  流内: 'accounts.authSourceStream',
  续签重放: 'accounts.authSourceReplay',
  目录同步: 'accounts.authSourceCatalog',
  其他请求: 'accounts.authSourceOther',
  后台复核: 'accounts.authSourceReview',
  旧版本目录缓存: 'accounts.authSourceLegacy',
}

// authBasisKeys 为记录依据的界面文案
const authBasisKeys: Record<AuthRecordBasis, TranslationKey> = {
  login_page: 'accounts.authBasisLoginPage',
  challenge_page: 'accounts.authBasisChallenge',
  batch: 'accounts.authBasisBatch',
  api: 'accounts.authBasisApi',
  legacy: 'accounts.authBasisLegacy',
}

function authSourceText(source: string): string {
  const key = authSourceKeys[source]
  return key === undefined ? source : t(key)
}

function authBasisText(basis: AuthRecordBasis): string {
  const key = authBasisKeys[basis]
  return key === undefined ? basis : t(key)
}

// authRecordLine 为需要重新登录账户状态下的小字：重启前已判定的写明“重启前已判定”，都带来源与本地时间
function authRecordLine(record: AuthRecord | undefined): string {
  if (record === undefined) return ''
  const values = { source: authSourceText(record.source), time: formatDateTime(record.at) }
  return record.restored === true
    ? tf('accounts.authRecordRestored', values)
    : tf('accounts.authRecordLine', values)
}

// authRecordTooltip 为状态旁的悬停说明：种类的含义、是否重启前已判定、依据、来源与时间、页面、下次后台复核与原文。
// 停放的疑似按账户此刻的状态分三种说法：停放（启用、不是需要登录）、本次运行内仍是需要登录（重启后才停放，见 parkedAfterRestart）与
// 停用（启用后才停放，见 parkedWhenEnabled）
function authRecordTooltip(account: Account): string {
  const record = account.auth_record
  if (record === undefined) return ''
  let title = t('accounts.authRecordParkedTitle')
  if (record.kind === 'login') title = t('accounts.authRecordLoginTitle')
  else if (parkedAfterRestart(account)) title = t('accounts.authRecordParkedHeldTitle')
  else if (parkedWhenEnabled(account)) title = t('accounts.authRecordParkedDisabledTitle')
  const parts = [title]
  if (record.restored === true) parts.push(t('accounts.authRecordRestoredNote'))
  parts.push(tf('accounts.authRecordBasis', { basis: authBasisText(record.basis) }))
  parts.push(
    tf('accounts.authRecordSource', {
      source: authSourceText(record.source),
      time: formatDateTime(record.at),
    }),
  )
  if (record.page) parts.push(tf('accounts.authRecordPage', { page: record.page }))
  if (record.review_at) {
    parts.push(tf('accounts.authRecordReview', { time: formatDateTime(record.review_at) }))
  }
  if (record.message) parts.push(record.message)
  return parts.join(t('accounts.authRecordSeparator'))
}

// parkedNow 为账户现在是停放的疑似：记录种类为停放的疑似、启用、状态不是需要登录（冷启动与选号排最后；与服务端 parkedSplit 同一口径）
function parkedNow(account: Account): boolean {
  return (
    account.auth_record?.kind === 'suspect' &&
    account.state !== 'auth_required' &&
    account.state !== 'disabled'
  )
}

// parkedWhenEnabled 为停用账户带停放的疑似记录（管理员停用了接口 401 的账户、新账户自动处理验证后自动停用等）：不参与调度，
// 启用后才停放（不算在“停放的疑似”里）
function parkedWhenEnabled(account: Account): boolean {
  return account.auth_record?.kind === 'suspect' && account.state === 'disabled'
}

// parkedAfterRestart 为本次运行内按接口证据、确认身份页、同一出口成批标为需要登录的账户：记录种类也是停放的疑似，但本次运行内
// 状态仍是需要登录、不可调度，重启后才停放（不算在“停放的疑似”里）
function parkedAfterRestart(account: Account): boolean {
  return account.auth_record?.kind === 'suspect' && account.state === 'auth_required'
}

// parkedCount 为停放的疑似账户数（状态筛选“停放的疑似”的计数，只算现在停放的）
const parkedCount = computed(() => props.accounts.filter(parkedNow).length)

// parkedRecords 为需要登录记录块里“停放的疑似”的个数（状态接口的停放记录数减去本次运行内仍是需要登录的与停用的；旧版服务端没有后两者，按 0）
const parkedRecords = computed(() => {
  const records = props.authRecords
  if (!records) return 0
  return Math.max(
    records.parked - (records.parked_auth_required ?? 0) - (records.parked_disabled ?? 0),
    0,
  )
})

// authReviewPauseText 为后台复核暂停原因（服务端的中文枚举：等首轮预热、出口限流）的界面文案
function authReviewPauseText(reason: string): string {
  if (reason === '等首轮预热') return t('accounts.authReviewPauseFirstWarm')
  if (reason === '出口限流') return t('app.catalogPauseEgress')
  return reason
}

// authReviewText 为需要登录记录块里后台复核的一行：待复核个数（其中此刻不可调度、复核排在前面的个数）、进行中、下一轮时间或暂停原因
const authReviewText = computed(() => {
  const records = props.authRecords
  if (!records) return ''
  if (records.pause_reason) {
    return tf('accounts.authReviewPaused', {
      due: records.review_due,
      blocked: records.review_due_blocked ?? 0,
      reason: authReviewPauseText(records.pause_reason),
    })
  }
  return tf('accounts.authReviewLine', {
    due: records.review_due,
    blocked: records.review_due_blocked ?? 0,
    running: records.review_running,
    next: records.next_round ? formatDateTime(records.next_round) : '—',
  })
})

// authReviewDetail 为后台复核一行的悬停说明：复核方式与最近一小时的结论（含组织停用，各项之和为复核过的个数）
const authReviewDetail = computed(() => {
  const records = props.authRecords
  if (!records) return ''
  return tf('accounts.authReviewDetail', {
    recovered: records.recovered_1h,
    login: records.login_page_1h,
    challenge: records.challenge_1h,
    api: records.still_api_1h,
    org: records.org_disabled_1h ?? 0,
    failed: records.failed_1h,
    skipped: records.skipped_1h,
  })
})

// AuthClearScope 为一键解除的时间范围：全部、最近 1/6/24 小时标记的（按服务端时钟，见 serverNow）；可与“只解除重启前已判定的”组合
// （authClearRestoredOnly，默认勾上：只解除重启前那批，不动本次运行内判定的）
type AuthClearScope = 'all' | '1h' | '6h' | '24h'
// AuthClearKind 为一键解除的种类：两种、需要重新登录、停放的疑似
type AuthClearKind = 'both' | AuthRecordKind
const authClearScopeOptions: { value: AuthClearScope; label: TranslationKey }[] = [
  { value: 'all', label: 'accounts.authClearScopeAll' },
  { value: '1h', label: 'accounts.authClearScope1h' },
  { value: '6h', label: 'accounts.authClearScope6h' },
  { value: '24h', label: 'accounts.authClearScope24h' },
]
const authClearKindOptions: { value: AuthClearKind; label: TranslationKey }[] = [
  { value: 'both', label: 'accounts.authClearKindBoth' },
  { value: 'login', label: 'accounts.authClearKindLogin' },
  { value: 'suspect', label: 'accounts.authClearKindSuspect' },
]
const authClearHours: Record<'1h' | '6h' | '24h', number> = { '1h': 1, '6h': 6, '24h': 24 }
const authClearScope = ref<AuthClearScope>('all')
const authClearRestoredOnly = ref(true)
const authClearKind = ref<AuthClearKind>('both')
const authClearing = ref(false)

// authClearInput 按所选的时间范围、是否只解除重启前已判定的与种类组成解除条件
function authClearInput(): AuthRecordsClearInput {
  const input: AuthRecordsClearInput = {}
  const scope = authClearScope.value
  if (authClearRestoredOnly.value) input.restored_only = true
  if (scope !== 'all') {
    input.since = new Date(serverNow() - authClearHours[scope] * 3_600_000).toISOString()
  } else if (!authClearRestoredOnly.value) {
    input.all = true
  }
  if (authClearKind.value !== 'both') input.kind = authClearKind.value
  return input
}

// clearAuthRecords 一键解除需要登录记录：先按同样的条件取将解除的个数（dry_run），确认后提交；解除后需要重新登录的账户立即恢复就绪、
// 停放的恢复正常排序，仍然失效的下次使用时重新判定
async function clearAuthRecords(): Promise<void> {
  if (authClearing.value) return
  authClearing.value = true
  try {
    const input = authClearInput()
    const preview = await api.clearAuthRecords({ ...input, dry_run: true })
    if (preview.cleared === 0) {
      emit('notice', t('accounts.authRecordsNone'), 'success')
      return
    }
    if (
      !(await confirmAction(
        tf('accounts.authRecordsClearConfirm', {
          count: preview.cleared,
          restored: preview.restored ?? 0,
          current: Math.max(preview.cleared - (preview.restored ?? 0), 0),
          released: preview.released,
        }),
        t('accounts.authRecordsClear'),
      ))
    )
      return
    const result = await trackPendingWrite(api.clearAuthRecords(input))
    emit(
      'notice',
      tf('accounts.authRecordsCleared', { cleared: result.cleared, released: result.released }),
      'success',
    )
    emit('refresh')
  } catch (error) {
    actionError(error)
  } finally {
    authClearing.value = false
  }
}

// ---------- 弹窗与单账户操作 ----------

const showEditor = ref(false)
const showBrowserLogin = ref(false)
const showChromeImport = ref(false)
const editingAccountID = ref('')
const pendingAction = ref('')
const chromeProfiles = ref<ChromeImportProfile[]>([])
const selectedChromeProfiles = ref<string[]>([])
// chromeBulkSelectable 为“全选”会选中的 Chrome 账号：新账号与需要重新登录的已有账户。状态正常的已有账户要单独勾选：
// 就地重新导入会关掉它正在服务的 Worker、在 Google 侧新建一个会话，只为加新账号点全选时不应把它们一起重新导入
const chromeBulkSelectable = computed(() =>
  chromeProfiles.value
    .filter((profile) => !profile.existing || profile.state === 'auth_required')
    .map((profile) => profile.id),
)
const allChromeProfilesSelected = computed(
  () =>
    chromeBulkSelectable.value.length > 0 &&
    chromeBulkSelectable.value.every((id) => selectedChromeProfiles.value.includes(id)),
)
// chromeHealthyExisting 为列表里有状态正常的已有账户（全选不选它们，按钮旁给出说明）
const chromeHealthyExisting = computed(() =>
  chromeProfiles.value.some((profile) => profile.existing && profile.state !== 'auth_required'),
)
const accountEnvironment = reactive({
  proxy: '',
  locale: defaultAccountLocale,
  timezone: defaultAccountTimezone,
})
const draft = reactive<AccountDraft>({
  label: '',
  enabled: true,
  proxy: '',
  locale: defaultAccountLocale,
  timezone: defaultAccountTimezone,
})

// restrictionKeys 为 org_disabled 状态各原因种类的显示（组织停用、服务受限、年龄或资格、Workspace 未开放）
const restrictionKeys: Record<AccountRestriction, TranslationKey> = {
  org_disabled: 'restriction.org_disabled',
  service_restricted: 'restriction.service_restricted',
  age_requirement: 'restriction.age_requirement',
  workspace_disabled: 'restriction.workspace_disabled',
}

// restrictionLabel 返回原因种类的短标签；旧版服务没有种类、或种类不认识时按组织停用
function restrictionLabel(restriction: AccountRestriction | undefined): string {
  return t(restrictionKeys[restriction ?? 'org_disabled'] ?? 'restriction.org_disabled')
}

// restrictionReasonKeys 为组织停用以外的原因种类的完整说明（验证提示用）；组织停用沿用原有提示
const restrictionReasonKeys: Partial<Record<AccountRestriction, TranslationKey>> = {
  service_restricted: 'restrictionReason.service_restricted',
  age_requirement: 'restrictionReason.age_requirement',
  workspace_disabled: 'restrictionReason.workspace_disabled',
}

// restrictionReason 返回组织停用以外的原因种类的完整说明；组织停用（或旧版服务没有种类）时为空
function restrictionReason(restriction: AccountRestriction | undefined): string {
  const key = restriction ? restrictionReasonKeys[restriction] : undefined
  return key ? t(key) : ''
}

// deviceBoundBadge 判断账户行是否显示“约 2 小时内失效”：认证文件是复制出来会失效的设备绑定会话（服务端按平台判断，见
// device_bound_session）；已经需要登录时状态一栏已说明，不再重复
function deviceBoundBadge(account: Account): boolean {
  return account.device_bound_session === true && account.state !== 'auth_required'
}

// accountStateLabel 返回账户状态一栏的文字：org_disabled 按原因种类显示（组织已停用、服务受限等），其余按状态
function accountStateLabel(account: Account): string {
  if (account.state === 'org_disabled') return restrictionLabel(account.restriction)
  return t(stateKeys[account.state])
}

function messageOf(error: unknown): string {
  return error instanceof Error ? error.message : t('common.error')
}

// accountErrorKeys 为账户写操作中按错误码显示本地化文案的错误：录入的时区无效（400 invalid_timezone）。
// 添加的账户已经存在（409 account_exists）另按账户状态选文案，见 accountExistsNotice；同邮箱的路径是残留或不完整的账户目录
// （409 account_directory_leftover）见 accountLeftoverNotice
const accountErrorKeys: Record<string, TranslationKey> = {
  invalid_timezone: 'accounts.invalidTimezone',
}

// accountEmailPattern 从服务端错误消息里取出账户邮箱（账户 ID 就是邮箱）
const accountEmailPattern = /[^\s:：，,（）()]+@[^\s:：，,（）()]+/

// accountExistsNotice 返回添加的账户已经存在（409 account_exists，没有重复添加）的提示：从服务端消息里取出邮箱，
// 按它在账户列表里的状态说明怎么处理。“重新登录”只对需要登录的启用账户显示，原先一律提示对它使用“重新登录”，多数状态下照做不了；
// 列表里没有它时是同邮箱的账户目录已在 auth 目录下、还没被目录扫描载入（Chrome 导入多个账号时也能看出是哪一个）。取不出邮箱时用通用说明
function accountExistsNotice(message: string): string {
  const email = accountEmailPattern.exec(message)?.[0].toLowerCase()
  if (email === undefined) return t('accounts.accountExists')
  const account = props.accounts.find((item) => item.id.toLowerCase() === email)
  if (account === undefined) return tf('accounts.accountDirectoryExists', { email })
  if (!account.enabled) return tf('accounts.accountExistsDisabled', { email })
  if (account.state === 'auth_required') return tf('accounts.accountExistsRelogin', { email })
  return tf('accounts.accountExistsReady', { email })
}

// accountLeftoverNotice 返回添加账户时同邮箱的路径还在、却不是完整账户（409 account_directory_leftover：删除账户后的残留、只有
// account.json 或只有认证文件的不完整目录、同名的是文件，没有添加）的提示：从服务端消息里取出邮箱，按界面语言说明怎么处理。
// 服务端消息另列出目录里的残留项（只有中文）；取不出邮箱时原样显示服务端消息
function accountLeftoverNotice(message: string): string {
  const email = accountEmailPattern.exec(message)?.[0].toLowerCase()
  return email === undefined ? message : tf('accounts.accountDirectoryLeftover', { email })
}

// actionError 将账户写操作错误发送到全局通知
function actionError(error: unknown): void {
  if (error instanceof ApiError && error.code === 'account_exists') {
    emit('notice', accountExistsNotice(error.message), 'error')
    return
  }
  if (error instanceof ApiError && error.code === 'account_directory_leftover') {
    emit('notice', accountLeftoverNotice(error.message), 'error')
    return
  }
  const key = error instanceof ApiError ? accountErrorKeys[error.code] : undefined
  emit('notice', key === undefined ? messageOf(error) : t(key), 'error')
}

// transitionText 返回账户启停之后后台收尾阶段的说明，没有收尾时为空。draining 而没有进行中的请求时在等账户上的其他操作
// （登录、验证、目录同步、Worker 启动等，不计入请求数）结束，还没开始关闭 Worker；开始关闭后阶段为 closing
function transitionText(account: Account): string {
  if (account.transition === 'syncing') return t('accounts.transitionSyncing')
  if (account.transition === 'closing') return t('accounts.transitionClosing')
  if (account.transition !== 'draining') return ''
  const count = account.active_requests ?? 0
  return count > 0 ? tf('accounts.transitionDraining', { count }) : t('accounts.transitionWaiting')
}

// toggleAllChromeProfiles 全选新账号与需要重新登录的已有账户（保留已单独勾选的），再点一次取消全部勾选
function toggleAllChromeProfiles(): void {
  selectedChromeProfiles.value = allChromeProfilesSelected.value
    ? []
    : [...new Set([...selectedChromeProfiles.value, ...chromeBulkSelectable.value])]
}

function beginEdit(account: Account): void {
  editingAccountID.value = account.id
  draft.label = account.label
  draft.enabled = account.enabled
  draft.proxy = account.proxy
  draft.locale = account.locale
  draft.timezone = account.timezone
  showEditor.value = true
}

function closeEditor(): void {
  showEditor.value = false
  editingAccountID.value = ''
}

// editingAccount 为编辑对话框里的已有账户：“测试代理”留空时按账户测试，账户已保存的代理为空时测它实际的出口，
// 不为空（对话框里清空了）时测清空后 IP 池会给它的出口
const editingAccount = computed(() =>
  props.accounts.find((item) => item.id === editingAccountID.value),
)
const editingTestAccountID = computed(() => editingAccount.value?.id ?? '')
const editingTestCleared = computed(() => (editingAccount.value?.proxy ?? '') !== '')

function openBrowserLogin(): void {
  showBrowserLogin.value = true
}

function closeBrowserLogin(): void {
  if (pendingAction.value === 'browser-login') return
  showBrowserLogin.value = false
}

// beginBrowserLogin 启动浏览器登录并使用返回身份创建账户
async function beginBrowserLogin(): Promise<void> {
  pendingAction.value = 'browser-login'
  try {
    await trackPendingWrite(api.createAccount({ ...accountEnvironment }))
    showBrowserLogin.value = false
    emit('refresh')
    emit('notice', t('accounts.loginComplete'), 'success')
  } catch (error) {
    actionError(error)
  } finally {
    pendingAction.value = ''
  }
}

// openChromeImport 读取本机可导入的 Chrome 账户
async function openChromeImport(): Promise<void> {
  pendingAction.value = 'chrome-discover'
  try {
    chromeProfiles.value = await api.chromeImportProfiles()
    selectedChromeProfiles.value = []
    showChromeImport.value = true
  } catch (error) {
    actionError(error)
  } finally {
    pendingAction.value = ''
  }
}

function closeChromeImport(): void {
  if (pendingAction.value === 'chrome-import') return
  showChromeImport.value = false
  chromeProfiles.value = []
  selectedChromeProfiles.value = []
}

// importChromeAccounts 导入用户选中的 Chrome 账户
async function importChromeAccounts(): Promise<void> {
  pendingAction.value = 'chrome-import'
  try {
    const result = await trackPendingWrite(
      api.importChromeAccounts({
        account_ids: [...selectedChromeProfiles.value],
        ...accountEnvironment,
      }),
    )
    showChromeImport.value = false
    chromeProfiles.value = []
    selectedChromeProfiles.value = []
    emit('refresh')
    // 就地重新导入逐个处理：失败的已有账户列出原因，成功的照常计入
    const failed = result.failed ?? []
    if (failed.length === 0) {
      emit('notice', tf('accounts.importComplete', { count: result.accounts.length }), 'success')
    } else {
      const details = failed
        .map(
          (failure) =>
            `${failure.email}: ${failure.code === 'account_busy' ? t('accounts.bulkEnableBusy') : failure.message}`,
        )
        .join('; ')
      emit(
        'notice',
        tf('accounts.chromeImportPartial', {
          count: result.accounts.length,
          failed: failed.length,
          details,
        }),
        'error',
      )
    }
  } catch (error) {
    actionError(error)
  } finally {
    pendingAction.value = ''
  }
}

// saveAccount 保存已有账户配置并刷新产品数据
async function saveAccount(): Promise<void> {
  if (editingAccountID.value === '') return
  pendingAction.value = `edit:${editingAccountID.value}`
  try {
    await trackPendingWrite(api.updateAccount(editingAccountID.value, { ...draft }))
    closeEditor()
    emit('refresh')
    emit('notice', t('accounts.saved'), 'success')
  } catch (error) {
    actionError(error)
  } finally {
    pendingAction.value = ''
  }
}

// setEnabled 以账户现有配置切换启用状态
function setEnabled(account: Account, enabled: boolean): Promise<void> {
  return api.updateAccount(account.id, {
    label: account.label,
    enabled,
    proxy: account.proxy,
    locale: account.locale,
    timezone: account.timezone,
  })
}

// toggleAccount 切换账户是否参与请求
async function toggleAccount(account: Account): Promise<void> {
  pendingAction.value = `toggle:${account.id}`
  try {
    await trackPendingWrite(setEnabled(account, !account.enabled))
    emit('refresh')
  } catch (error) {
    actionError(error)
  } finally {
    pendingAction.value = ''
  }
}

// verifiedOrgDisabled 判断验证未通过是否因为账号所属组织停用了 AI Studio：停用账户的状态始终是 disabled，
// 按服务端的 org_disabled 判断（兼容只返回 state 为 org_disabled 的旧服务）
function verifiedOrgDisabled(verified: Account): boolean {
  return (
    verified.authenticated === false &&
    (verified.org_disabled === true || verified.state === 'org_disabled')
  )
}

// runAccountAction 执行登录或会话验证：验证按返回的 authenticated 提示“有效”或“登录已失效”（HTTP 200 只表示验证做完了）；
// 未通过且所属组织停用了 AI Studio 时（见 verifiedOrgDisabled）提示组织停用（不是登录失效，重新登录也没用），
// 服务受限、年龄或资格、Workspace 未开放时按原因种类提示
async function runAccountAction(account: Account, action: 'login' | 'verify'): Promise<void> {
  pendingAction.value = `${action}:${account.id}`
  try {
    // 登录完成、验证通过（登录有效）时服务端清除这个账户的 403 记录与冷却（冷却列表随即推送）：立即重读 403 列表，
    // 不等账户变化后的 15 秒节流，否则“403 单个模型需要验证”与汇总块里这一行要过一阵才消失
    if (action === 'login') {
      await trackPendingWrite(api.loginAccount(account.id))
      emit('refresh')
      void loadPermissionDenied()
      emit('notice', t('accounts.loginComplete'), 'success')
      return
    }
    const verified = await trackPendingWrite(api.verifyAccount(account.id))
    emit('refresh')
    if (verified.authenticated !== false && !verifiedOrgDisabled(verified)) void loadPermissionDenied()
    if (verifiedOrgDisabled(verified)) {
      const reason = restrictionReason(verified.restriction)
      emit(
        'notice',
        reason ? tf('accounts.verifyRestricted', { reason }) : t('accounts.verifyOrgDisabled'),
        'error',
      )
    } else if (verified.authenticated === false) {
      emit(
        'notice',
        tf('accounts.verifyInvalid', { reason: verified.verify_reason || verified.message || '-' }),
        'error',
      )
    } else {
      emit('notice', t('accounts.verified'), 'success')
    }
  } catch (error) {
    actionError(error)
  } finally {
    pendingAction.value = ''
  }
}

// removeAccount 删除用户确认的账户
async function removeAccount(account: Account): Promise<void> {
  if (!(await confirmAction(t('accounts.deleteConfirm'), t('common.delete')))) return
  pendingAction.value = `delete:${account.id}`
  try {
    await trackPendingWrite(api.deleteAccount(account.id))
    emit('refresh')
    emit('notice', t('accounts.deleted'), 'success')
  } catch (error) {
    actionError(error)
  } finally {
    pendingAction.value = ''
  }
}

// ---------- 筛选、排序、分页与选择 ----------

// problem 为“出问题”：只汇总 403 无权限的账户，按原因列出。需要登录、组织已停用、不可用各有单独的状态筛选，不计入。
// parked 为停放的疑似（重启前判定需要登录、证据只够停放：启用、不是需要登录，冷启动与选号排最后）
type StateFilter = 'all' | 'problem' | 'parked' | AccountState
// ProblemKind 为出问题账户的 403 类型：需要验证账号（含 403 记录已清除、整户暂停还在的账户）、多个模型、只有一个模型；
// 陈旧的 403 记录不计入（见 PERMISSION_DENIED_STALE_HOURS）。以后有新的 403 类型在这里加
type ProblemKind = 'verify' | 'verify_model' | 'forbidden' | 'model_forbidden'
const problemKindOptions: { value: ProblemKind; label: TranslationKey }[] = [
  { value: 'verify', label: 'accounts.problemKindVerify' },
  { value: 'verify_model', label: 'accounts.problemKindVerifyModel' },
  { value: 'forbidden', label: 'accounts.problemKindForbidden' },
  { value: 'model_forbidden', label: 'accounts.problemKindModelForbidden' },
]
type WorkerFilter = 'all' | WorkerState
// 权益筛选（TierFilter）与权益（accountTier）见 planClass.ts：Pro、Ultra 各拆成付费（已实测）、试用档、未确认，每项带计数
type SortKey = 'default' | 'state' | 'label' | 'models' | 'worker'

// proxy_paused（IP 池固定分配下固定端口暂停使用）只在有这样的账户或正在按它筛选时显示，见 visibleFilterStates
const filterStates: AccountState[] = [
  'ready',
  'busy',
  'cooldown',
  'auth_required',
  'org_disabled',
  'unavailable',
  'proxy_paused',
  'disabled',
]
const stateOrder: Record<AccountState, number> = {
  auth_required: 0,
  org_disabled: 1,
  unavailable: 2,
  proxy_paused: 3,
  cooldown: 4,
  busy: 5,
  ready: 6,
  disabled: 7,
}
const sortOptions: { value: SortKey; label: TranslationKey }[] = [
  { value: 'default', label: 'accounts.sortDefault' },
  { value: 'state', label: 'accounts.sortState' },
  { value: 'label', label: 'accounts.sortLabel' },
  { value: 'models', label: 'accounts.sortModels' },
  { value: 'worker', label: 'accounts.sortWorker' },
]
const workerFilterOptions: { value: WorkerFilter; label: TranslationKey }[] = [
  { value: 'all', label: 'accounts.workerFilterAll' },
  { value: 'warm', label: 'accounts.workerFilterWarm' },
  { value: 'starting', label: 'accounts.workerFilterStarting' },
  { value: 'none', label: 'accounts.workerFilterNone' },
]
// PoolFilter 按号池成员关系（account.pool）筛选，与按真实权益的 TierFilter 不同：关闭 PRO_POOL、开启 ULTRA_INCLUDE_PRO 时
// Pro 账户属于 Ultra 号池，开启 PRO_POOL 时属于 Pro 号池。extra 为补充池（Worker 计入补充池的账户与补充池成员），
// 账户的号池不变，所以只在补充池开启或有补充池账户时列出
type PoolFilter = 'all' | AccountPool | 'extra'
const basePoolFilterOptions: { value: PoolFilter; label: TranslationKey }[] = [
  { value: 'all', label: 'accounts.poolFilterAll' },
  { value: 'normal', label: 'accounts.poolFilterNormal' },
  { value: 'pro', label: 'accounts.poolFilterPro' },
  { value: 'ultra', label: 'accounts.poolFilterUltra' },
]
// tierFilterLabelKeys 为权益筛选里不分类的选项；Pro、Ultra 的三类按 tierFilterLabel 拼出“权益：Pro · 试用档”
const tierFilterLabelKeys: Record<
  'all' | 'Ultra' | 'Pro' | 'Plus' | 'Free' | 'unknown',
  TranslationKey
> = {
  all: 'accounts.tierFilterAll',
  Ultra: 'accounts.tierFilterUltra',
  Pro: 'accounts.tierFilterPro',
  Plus: 'accounts.tierFilterPlus',
  Free: 'accounts.tierFilterFree',
  unknown: 'accounts.tierFilterUnknown',
}
const planClassKeys = {
  paid: 'accounts.planClassPaid',
  trial: 'accounts.planClassTrial',
  unconfirmed: 'accounts.planClassUnconfirmed',
} as const satisfies Record<string, TranslationKey>

// tierFilterLabel 为权益筛选选项的文字（不含计数）
function tierFilterLabel(value: TierFilter): string {
  const [tier, plan] = value.split(':') as [
    keyof typeof tierFilterLabelKeys,
    keyof typeof planClassKeys | undefined,
  ]
  if (plan === undefined) return t(tierFilterLabelKeys[tier])
  return tf('accounts.tierFilterPlan', { tier, plan: t(planClassKeys[plan]) })
}
const workerOrder: Record<WorkerState, number> = { warm: 0, starting: 1, none: 2 }
const workerLabelKeys: Record<WorkerState, TranslationKey> = {
  warm: 'accounts.workerWarm',
  starting: 'accounts.workerStarting',
  none: 'accounts.workerNone',
}
const workerTextClass: Record<WorkerState, string> = {
  warm: 'text-green-400',
  starting: 'text-cyan-300',
  none: 'text-gray-600',
}
const workerDotClass: Record<WorkerState, string> = {
  warm: 'bg-green-500',
  starting: 'bg-cyan-400 animate-pulse',
  none: 'bg-gray-700',
}

// inUltraPool 判断账户是否属于 Ultra 号池（成员关系，不是权益）：经 /ultra 前缀的请求只用这些账户，
// 开启 ULTRA_INCLUDE_PRO 时其中含权益为 Pro 的账户，所以号池计数不能按权益统计
function inUltraPool(account: Account): boolean {
  return account.pool === 'ultra'
}

// inProPool 判断账户是否属于 Pro 号池（开启 PRO_POOL 时权益为 Pro 的账户）：经 /pro 前缀的请求只用这些账户
function inProPool(account: Account): boolean {
  return account.pool === 'pro'
}

// workerState 账户 Worker 的实时状态：运行中、启动中或未启动
function workerState(account: Account): WorkerState {
  if (props.workerSets.warm.has(account.id)) return 'warm'
  if (props.workerSets.starting.has(account.id)) return 'starting'
  return 'none'
}

// extraWorker 判断账户的 Worker 计入补充池：按状态接口的 extra_ids（实时），旧版服务端时按账户列表的 extra
function extraWorker(account: Account): boolean {
  const live = props.workerSets.extra
  if (live !== undefined && props.workerCounts !== null) return live.has(account.id)
  return account.extra === 'worker'
}

// extraMember 判断账户是补充池成员、Worker 没有计入补充池（显示“可补充”）
function extraMember(account: Account): boolean {
  return account.extra === 'member' && !extraWorker(account)
}

// inExtraPool 判断账户与补充池有关（号池筛选“补充池”）：Worker 计入补充池或是成员，与“补充池”“可补充”标签同一口径
// （有实时的 extra_ids 时不认账户列表里过时的 worker：账户列表不随 Worker 归还推送）
function inExtraPool(account: Account): boolean {
  return extraWorker(account) || extraMember(account)
}

// ---------- 代理列与 IP 池 ----------

const poolOn = computed(() => proxyPoolActive(props.proxyPool))
// poolFixed 为静态 IP 的固定分配生效：账户列表带固定端口（proxy_pool_fixed_port），代理列显示“端口 X（固定）”
const poolFixed = computed(() => proxyPoolFixedStatic(props.proxyPool))
// poolAssignments 按账户 ID 合并状态接口的活动租约（同一账户的 Worker 与登录、验证同时在用时以 Worker 为准）；
// 账户列表事件不随 Worker 启停推送，实时端口以这里为准
const poolAssignments = computed(() => {
  const assignments = new Map<string, ProxyPoolAssignment>()
  for (const assignment of props.proxyPool?.assignments ?? []) {
    if (assignment.account_id === '') continue
    const current = assignments.get(assignment.account_id)
    if (current === undefined || (current.kind !== 'worker' && assignment.kind === 'worker')) {
      assignments.set(assignment.account_id, assignment)
    }
  }
  return assignments
})

interface ProxyCell {
  text: string
  tooltip: string
  auth: boolean
  pinned: boolean
  className: string
}

// fixedPortOf 返回账户的固定端口（静态 IP 的固定分配生效、账户没有自己的代理时）；没有时为 0
function fixedPortOf(account: Account): number {
  if (!poolFixed.value || account.proxy !== '') return 0
  return account.proxy_pool_fixed_port ?? 0
}

// proxyCell 返回代理列的显示：账户代理（服务端按当前生效的默认代理标出不用 IP 池的，proxy_pool_pinned）> IP 池的实时租约 >
// 仍走默认代理的 Worker（开启 IP 池或改为跟随默认代理之前就在运行）> 固定分配的固定端口（暂停时标出）> 没有浏览器时后台请求暂用的出口 >
// 默认代理。固定分配下实时租约在固定端口上时同样标“固定”，不在固定端口上的是过渡中的浏览器（关闭后改用固定端口）
function proxyCell(account: Account): ProxyCell {
  const own = account.proxy
  if (own !== '') {
    const masked = maskProxy(own)
    const pinned = poolOn.value && account.proxy_pool_pinned === true
    return {
      text: masked,
      tooltip: pinned ? `${masked} · ${t('accounts.proxyPoolPinnedHelp')}` : masked,
      auth: proxyHasAuth(own),
      pinned,
      className: 'text-gray-400',
    }
  }
  const fixedPort = fixedPortOf(account)
  const assignment = poolAssignments.value.get(account.id)
  if (assignment !== undefined) {
    const login = assignment.kind === 'login'
    const usage = t(login ? 'accounts.proxyPoolLogin' : 'accounts.proxyPoolActive')
    if (fixedPort > 0 && assignment.slot === String(fixedPort)) {
      return {
        text: `${tf('accounts.proxyPoolFixedSlot', { port: fixedPort })} · ${usage}`,
        tooltip: t('accounts.proxyPoolFixedHelp'),
        auth: false,
        pinned: false,
        className: 'text-sky-300',
      }
    }
    return {
      text: `${tf('accounts.proxyPoolSlot', { slot: slotLabel(assignment.slot, tf) })} · ${usage}`,
      tooltip:
        fixedPort > 0
          ? tf('accounts.proxyPoolFixedTransitionalHelp', { port: fixedPort })
          : t(login ? 'accounts.proxyPoolLoginHelp' : 'accounts.proxyPoolActiveHelp'),
      auth: false,
      pinned: false,
      className: 'text-sky-300',
    }
  }
  if (poolOn.value && (props.proxyPool?.unpooled ?? 0) > 0 && props.workerSets.warm.has(account.id)) {
    return {
      text: t('accounts.proxyPoolUnpooled'),
      tooltip: t('accounts.proxyPoolUnpooledHelp'),
      auth: false,
      pinned: false,
      className: 'text-blue-300',
    }
  }
  if (fixedPort > 0) {
    const paused = account.state === 'proxy_paused'
    return {
      text: paused
        ? `${tf('accounts.proxyPoolFixedSlot', { port: fixedPort })} · ${t('accounts.proxyPoolFixedPaused')}`
        : tf('accounts.proxyPoolFixedSlot', { port: fixedPort }),
      tooltip: paused && account.message !== '' ? account.message : t('accounts.proxyPoolFixedHelp'),
      auth: false,
      pinned: false,
      className: paused ? 'text-purple-300' : 'text-gray-400',
    }
  }
  const slot = account.proxy_pool_slot ?? ''
  if (poolOn.value && slot !== '') {
    return {
      text: `${tf('accounts.proxyPoolSlot', { slot: slotLabel(slot, tf) })} · ${t('accounts.proxyPoolBackground')}`,
      tooltip: t('accounts.proxyPoolBackgroundHelp'),
      auth: false,
      pinned: false,
      className: 'text-gray-400',
    }
  }
  if (poolOn.value) {
    return {
      text: t('accounts.proxyPoolDefault'),
      tooltip: t('accounts.proxyPoolDefaultHelp'),
      auth: false,
      pinned: false,
      className: 'text-gray-400',
    }
  }
  return { text: t('accounts.direct'), tooltip: '', auth: false, pinned: false, className: 'text-gray-400' }
}

// proxySearchText 为搜索用的代理文本：账户代理按掩码后的显示值（搜不到账号密码），另加 IP 池的端口号或会话号与固定端口
function proxySearchText(account: Account): string {
  const slot = poolAssignments.value.get(account.id)?.slot ?? account.proxy_pool_slot ?? ''
  const fixedPort = fixedPortOf(account)
  return `${maskProxy(account.proxy)} ${slot}${fixedPort > 0 ? ` ${fixedPort}` : ''}`
}

const query = ref('')
const stateFilter = ref<StateFilter>('all')
const problemKind = ref<'all' | ProblemKind>('all')
const workerFilter = ref<WorkerFilter>('all')
const tierFilter = ref<TierFilter>('all')
const poolFilter = ref<PoolFilter>('all')
const sortKey = ref<SortKey>('default')
const selected = ref<Set<string>>(new Set())
// familyFilter 为家庭组下拉（见 FamilyFilterMenu），vaultFilter 为“资料”下拉：有资料、没有资料、有 2FA
type VaultFilter = 'all' | 'has' | 'none' | 'totp'
const familyFilter = ref<FamilyFilter>('all')
const vaultFilter = ref<VaultFilter>('all')
// 资料页家庭组卡片的“在账户页查看本组”：账户页不在 KeepAlive 里，切页会卸载，挂载时读取这个请求把下拉设为这一组
if (vaultNav.accounts !== null) {
  familyFilter.value = `group:${vaultNav.accounts.family}`
  vaultNav.accounts = null
}

const stateCounts = computed(() => {
  const counts: Record<AccountState, number> = {
    ready: 0,
    busy: 0,
    cooldown: 0,
    auth_required: 0,
    unavailable: 0,
    disabled: 0,
    org_disabled: 0,
    proxy_paused: 0,
  }
  for (const account of props.accounts) {
    // 旧数据或更新的服务端可能带来不认识的状态：不计入，避免 NaN
    if (account.state in counts) counts[account.state] += 1
  }
  return counts
})

// visibleFilterStates 为状态筛选里显示的状态：IP 暂停只在有这样的账户、或正在按它筛选时显示（大多数部署没有固定分配）
const visibleFilterStates = computed(() =>
  filterStates.filter(
    (state) =>
      state !== 'proxy_paused' || stateCounts.value.proxy_paused > 0 || stateFilter.value === state,
  ),
)

// tierCounts 按真实权益与试用档分类统计账户数，供权益筛选显示数量（见 planClass.ts）；planTrialCounts 为页头的“Pro 试用档 N · Ultra 试用档 M”，
// 直接取它的两项，与权益列的“试用档”标签同一个判断。ultraPoolCount 与 ultraReady 按号池成员关系统计 Ultra 号池的账户数与其中就绪的
// 账户数，开启 ULTRA_INCLUDE_PRO 时含 Pro 账户
const tierCounts = computed(() => tierFilterCounts(props.accounts))
const planTrialCounts = computed(() => trialCounts(tierCounts.value))
// tierFilterShown 为权益筛选里列出的选项：Pro、Ultra 的三类只在有这个权益的账户或正在按它筛选时列出
const tierFilterShown = computed(() =>
  tierFilterValues.filter((value) => {
    const tier = value.split(':')[0] as 'Pro' | 'Ultra'
    return !value.includes(':') || tierCounts.value[tier] > 0 || tierFilter.value === value
  }),
)
// planInactive 为 TRIAL_PLAN_MODE=off：分类照显示，标“未生效”
const planInactive = computed(() => props.trialPlan?.off === true)
const ultraPoolCount = computed(() => props.accounts.filter(inUltraPool).length)
// poolCounts 按号池成员关系统计账户数，供号池筛选显示数量；proPoolCount 与 proReady 为 Pro 号池的账户数与其中就绪的账户数
const poolCounts = computed(() => {
  const counts: Record<PoolFilter, number> = {
    all: props.accounts.length,
    normal: 0,
    pro: 0,
    ultra: 0,
    extra: 0,
  }
  for (const account of props.accounts) {
    counts[account.pool === 'ultra' || account.pool === 'pro' ? account.pool : 'normal'] += 1
    if (inExtraPool(account)) counts.extra += 1
  }
  return counts
})
const proPoolCount = computed(() => poolCounts.value.pro)
// extraShown 表示账户页显示补充池（筛选项、头部计数与标签）：状态接口有 extra_pool，或有账户与补充池有关
const extraShown = computed(
  () => (props.extraPool ?? null) !== null || props.accounts.some(inExtraPool),
)
const poolFilterOptions = computed(() =>
  extraShown.value || poolFilter.value === 'extra'
    ? [
        ...basePoolFilterOptions,
        { value: 'extra' as PoolFilter, label: 'accounts.poolFilterExtra' as TranslationKey },
      ]
    : basePoolFilterOptions,
)
// extraWorkerShown、extraMemberShown 表示有账户要显示“补充池”“可补充”标签：只在这时加宽 Worker 列与权益列
const extraWorkerShown = computed(() => props.accounts.some(extraWorker))
const extraMemberShown = computed(() => props.accounts.some(extraMember))
// tableMinWidth 为表格最小宽度（px）：固定列宽之和 + 账户列至少 200px（放得下“主/子”徽标、邮箱与钥匙按钮）。固定列为勾选 40、
// 状态 112、Worker 96（显示补充池时加宽为 160）、权益 80（加宽为 128）、模型 64、代理 176、区域 176（只在宽屏显示）、
// 操作 352（六个按钮放得下一行，放不下时换行，不再向左溢出盖住相邻列）
const tableMinWidth = computed(
  () =>
    40 +
    112 +
    (extraWorkerShown.value ? 160 : 96) +
    (poolTagShown.value ? 128 : 80) +
    64 +
    176 +
    (wideScreen.value ? 176 : 0) +
    352 +
    200,
)
const proReady = computed(
  () => props.accounts.filter((account) => inProPool(account) && account.state === 'ready').length,
)
// poolTagShown 表示有账户要在权益旁另加 Ultra 号池标记（权益不是 Ultra 却属于 Ultra 号池）、“可补充”、“试用档”或“试用档记录”标签。原来的权益列放不下
// “权益 + 标记”，只在这时加宽权益列并同样加大表格最小宽度，账户列不被挤窄；开关关闭时表格布局与原来一致
const poolTagShown = computed(
  () =>
    props.accounts.some((account) => inUltraPool(account) && accountTier(account) !== 'Ultra') ||
    extraMemberShown.value ||
    props.accounts.some((account) => planTrialTag(account) || planRecordTag(account)),
)
const ultraReady = computed(
  () =>
    props.accounts.filter((account) => inUltraPool(account) && account.state === 'ready').length,
)

// problemReasons 为出问题的账户及原因（账户 ID → 原因，多个原因用“；”连接）：只有 403 无权限（模型与上游原文），
// 以及 403 记录已清除、需要验证账号的整户暂停还在的账户（暂停原因）。需要登录、组织已停用、不可用已有单独的状态筛选，
// 这些账户即使有 403 记录或整户暂停也不在这里重复计（见 problemExcluded）。403 列表与页面上方的表同源，约 15 秒刷新一次
// problemKinds 为每个出问题账户的 403 类型（同一账户可以有多种），供“问题类型”下拉按类型分开查看
const problemInfo = computed(() => {
  const reasons = new Map<string, string[]>()
  const kinds = new Map<string, Set<ProblemKind>>()
  // problemExcluded 为不计入的账户：状态为需要登录、组织已停用、不可用的账户，另并入组织停用表（账户列表还没刷新到时）。
  // 它们的 403 记录在重新登录或更新认证文件后一并清除，上方 403 列表照常列出、可按行清除
  const problemExcluded = new Set<string>(
    props.accounts
      .filter(
        (account) =>
          account.state === 'auth_required' ||
          account.state === 'org_disabled' ||
          account.state === 'unavailable',
      )
      .map((account) => account.id),
  )
  for (const account of orgDisabled.value) problemExcluded.add(account.id)
  const add = (id: string, reason: string, kind: ProblemKind): void => {
    const list = reasons.get(id)
    if (list === undefined) reasons.set(id, [reason])
    else if (!list.includes(reason)) list.push(reason)
    const set = kinds.get(id)
    if (set === undefined) kinds.set(id, new Set([kind]))
    else set.add(kind)
  }
  // 403 原文去掉“AI Studio GenerateContent 返回 HTTP 403、协议错误码 7: ”这类前缀，需要验证账号时在前面写明
  const brief = (message: string): string => {
    const text = message.replace(/^.*?协议错误码 \d+:\s*/, '')
    return /verify-account|must be verified/i.test(text)
      ? `${t('accounts.problemVerifyRequired')}：${text}`
      : text
  }
  // 403 记录：每个模型带“最近 MM-DD HH:MM · N 次”；有账户级条目的为 verify，否则按不陈旧的条目数分为单个模型与多个模型，
  // 全部陈旧的账户不计入（上方 403 列表里灰显）
  for (const account of permissionDenied.value) {
    if (problemExcluded.has(account.id)) continue
    const view = permissionDeniedViews.value.get(account.id)
    if (view === undefined || !deniedProblem(view)) continue
    // 计入的条目不含“订阅不含此模型”且有试用档记录的（view.plan），有账户级条目时同样不含
    const counted = view.counted
    const messages = [
      ...new Set(
        counted
          .map((model) => model.message ?? '')
          .filter((m) => m !== '')
          .map(brief),
      ),
    ]
    const models = counted.map((model) => `${model.model} ${modelSeen(model)}`).join(', ')
    const kind: ProblemKind = view.verify
      ? verifyBuckets.value.get(account.id) === 'model'
        ? 'verify_model'
        : 'verify'
      : view.fresh.length === 1
        ? 'model_forbidden'
        : 'forbidden'
    const label = t(
      kind === 'model_forbidden'
        ? 'accounts.problemKindModelForbidden'
        : kind === 'verify_model'
          ? 'accounts.problemVerifyModel'
          : 'accounts.problemPermissionDenied',
    )
    const stale =
      !view.verify && view.stale.length > 0
        ? tf('accounts.problemStaleMore', { count: view.stale.length })
        : ''
    add(
      account.id,
      `${label}（${models}${stale}）${messages.length > 0 ? `：${messages.join(' / ')}` : ''}`,
      kind,
    )
  }
  // 需要验证账号的整户暂停还在、登记表里却没有账户级记录（旧版本点过“清除记录”）：同样列为需要验证账号，原因写暂停原因
  for (const [id, pause] of forbiddenCooldownState.value.verifyPaused) {
    if (problemExcluded.has(id) || kinds.get(id)?.has('verify')) continue
    add(id, `${t('accounts.problemVerifyPaused')}：${pause.reason}`, 'verify')
  }
  // 单个模型需要验证的暂停还在、登记表里却没有账户级记录（清除过记录、或手工改过登记）：同样列为单个模型需要验证
  for (const [id, cooled] of forbiddenCooldownState.value.verifyModelCooled) {
    const set = kinds.get(id)
    if (problemExcluded.has(id) || set?.has('verify') || set?.has('verify_model')) continue
    const models = [...cooled.models.values()].map((item) => item.model).join(', ')
    add(id, tf('accounts.problemVerifyModelOrphan', { models }), 'verify_model')
  }
  const joined = new Map<string, string>()
  for (const [id, list] of reasons) joined.set(id, list.join('；'))
  return { reasons: joined, kinds }
})
const problemReasons = computed(() => problemInfo.value.reasons)
// problemKindCounts 为各问题类型的账户数（下拉里显示）
const problemKindCounts = computed(() => {
  const counts: Record<ProblemKind, number> = {
    verify: 0,
    verify_model: 0,
    forbidden: 0,
    model_forbidden: 0,
  }
  for (const set of problemInfo.value.kinds.values()) for (const kind of set) counts[kind] += 1
  return counts
})

// verifyRequiredAccounts 为需要验证账号汇总块的账户：直接取 problemInfo 里类型为 verify 的账户（登记里有账户级条目的，加上需要验证账号
// 整户暂停仍生效、登记里没有账户级条目的），与“出问题（403）→ 需要验证账号”的计数完全相同；需要登录、组织已停用、不可用的账户
// 不计（见 problemExcluded），但它们同样不在 403 卡片里（见 verifyHiddenIDs）。邮箱优先取账户列表，其次 403 列表与冷却列表；按邮箱排列
const verifyRequiredAccounts = computed(() => {
  const labels = new Map<string, string>()
  for (const [id, pause] of forbiddenCooldownState.value.verifyPaused) labels.set(id, pause.label)
  for (const account of permissionDenied.value) labels.set(account.id, account.label)
  for (const account of props.accounts) labels.set(account.id, account.label)
  const list: { id: string; label: string }[] = []
  for (const [id, kinds] of problemInfo.value.kinds) {
    if (kinds.has('verify')) list.push({ id, label: labels.get(id) ?? id })
  }
  return list.sort((left, right) => left.label.localeCompare(right.label))
})

// VerifyModelRow 为“403 单个模型需要验证”块的一行：模型取登记的账户级条目与单个模型需要验证冷却的并集（全部列出），lastAt 与 count
// 为登记里这些条目的最近一次与次数（只有冷却、登记已清除时为空与 0），account 为账户列表里的账户（已不在列表里时为空，不显示“验证”）。
// pausedUntil 为这个账户单个模型需要验证的暂停此刻仍生效时最晚的恢复时间（毫秒），没有生效的暂停时为 0：登记不会过期，30 天的暂停
// 到期后（或生成路径没写入暂停时）登记还在、该模型已重新参与调度，与诊断脚本一样分开写暂停中与已到期
interface VerifyModelRow {
  id: string
  label: string
  models: string[]
  lastAt: string
  count: number
  account: Account | undefined
  pausedUntil: number
}

// verifyModelAccounts 为“403 单个模型需要验证”块的账户：problemInfo 里类型为 verify_model 的账户，与“出问题（403）→ 403 单个模型需要验证”
// 的计数完全相同（需要登录、组织已停用、不可用的不计）。按最近一次从新到旧排列，没有登记的排在最后
const verifyModelAccounts = computed<VerifyModelRow[]>(() => {
  const { verifyModelCooled } = forbiddenCooldownState.value
  const registry = new Map(permissionDenied.value.map((account) => [account.id, account]))
  const accounts = new Map(props.accounts.map((account) => [account.id, account]))
  const rows: VerifyModelRow[] = []
  for (const [id, kinds] of problemInfo.value.kinds) {
    if (!kinds.has('verify_model')) continue
    const listed = registry.get(id)
    const view = permissionDeniedViews.value.get(id)
    const models = new Map<string, string>()
    let lastAt = ''
    let latest = Number.NEGATIVE_INFINITY
    let count = 0
    for (const model of view?.verifyModels ?? []) {
      models.set(normalizeVerifyModel(model.model), model.model)
      count += model.count
      const at = Date.parse(model.last_at)
      if (Number.isFinite(at) && at > latest) {
        latest = at
        lastAt = model.last_at
      }
    }
    let pausedUntil = 0
    for (const [key, item] of verifyModelCooled.get(id)?.models ?? []) {
      if (!models.has(key)) models.set(key, item.model)
      pausedUntil = Math.max(pausedUntil, item.until)
    }
    const account = accounts.get(id)
    rows.push({
      id,
      label: account?.label ?? listed?.label ?? verifyModelCooled.get(id)?.label ?? id,
      models: [...models.values()].sort(),
      lastAt,
      count,
      account,
      pausedUntil,
    })
  }
  return rows.sort((left, right) => {
    const leftAt = left.lastAt === '' ? Number.NEGATIVE_INFINITY : Date.parse(left.lastAt)
    const rightAt = right.lastAt === '' ? Number.NEGATIVE_INFINITY : Date.parse(right.lastAt)
    return rightAt - leftAt || left.label.localeCompare(right.label)
  })
})

// verifyModelStateText 为“403 单个模型需要验证”块的状态说明：暂停中与暂停已到期的账户数（与诊断脚本同一口径）
const verifyModelStateText = computed(() => {
  const total = verifyModelAccounts.value.length
  const paused = verifyModelAccounts.value.filter((row) => row.pausedUntil > 0).length
  return paused >= total
    ? tf('accounts.verifyModelState', { paused })
    : tf('accounts.verifyModelStatePartial', { paused, expired: total - paused })
})

const showAllVerifyModel = ref(false)
const visibleVerifyModel = computed(() =>
  showAllVerifyModel.value
    ? verifyModelAccounts.value
    : verifyModelAccounts.value.slice(0, PERMISSION_DENIED_COLLAPSED),
)

// viewVerifyModel 在账户列表里查看单个模型需要验证的账户（同 viewVerifyRequired，问题类型切到“403 单个模型需要验证”）
async function viewVerifyModel(): Promise<void> {
  stateFilter.value = 'problem'
  problemKind.value = 'verify_model'
  query.value = ''
  workerFilter.value = 'all'
  tierFilter.value = 'all'
  poolFilter.value = 'all'
  familyFilter.value = 'all'
  vaultFilter.value = 'all'
  await nextTick()
  accountListAnchor.value?.scrollIntoView({ behavior: 'smooth', block: 'start' })
}

// verifyRequiredLatest 为汇总块账户最近一次账户级 403 的时间（取登记里的账户级条目；只有暂停、登记里没有账户级条目的账户没有这个
// 时间），都没有时为空字符串
const verifyRequiredLatest = computed(() => {
  const ids = new Set(verifyRequiredAccounts.value.map((account) => account.id))
  let latest = Number.NEGATIVE_INFINITY
  let text = ''
  for (const account of permissionDenied.value) {
    if (!ids.has(account.id)) continue
    for (const model of account.models) {
      if (!ACCOUNT_LEVEL_DENIED.test(model.message ?? '')) continue
      const at = Date.parse(model.last_at)
      if (Number.isFinite(at) && at > latest) {
        latest = at
        text = model.last_at
      }
    }
  }
  return text
})

// verifyRequiredPaused 为汇总块账户里需要验证账号整户暂停仍生效的个数（forbiddenCooldownState.verifyPaused，与模型冷却同一分钟级时钟）。
// 汇总块按登记计，暂停 30 天到期后、或旧版本留下的登记（启动补写暂停时已到期的不补），登记还在、暂停已没了：这些账户重新参与调度，
// 汇总块分开写，不对全部账户都说“整户暂停调度中”
const verifyRequiredPaused = computed(() => {
  const { verifyPaused } = forbiddenCooldownState.value
  return verifyRequiredAccounts.value.filter((account) => verifyPaused.has(account.id)).length
})

// verifyRequiredStateText 为汇总块的状态说明：全部暂停中、或部分暂停已到期，带最近一次账户级 403 的时间（有时）
const verifyRequiredStateText = computed(() => {
  const total = verifyRequiredAccounts.value.length
  const paused = verifyRequiredPaused.value
  const latest = verifyRequiredLatest.value
  const time = latest === '' ? '' : formatShortTime(latest)
  if (paused >= total) {
    return time === ''
      ? t('accounts.verifyRequiredState')
      : tf('accounts.verifyRequiredStateLatest', { time })
  }
  const counts = { paused, expired: total - paused }
  return time === ''
    ? tf('accounts.verifyRequiredStatePartial', counts)
    : tf('accounts.verifyRequiredStatePartialLatest', { ...counts, time })
})

// cooldownVerifyOther 为模型冷却“另有 N 个”里不在汇总块的账户数：整户暂停仍生效、状态为需要登录、组织已停用或不可用的
// （汇总块与“出问题（403）”不计它们，见 problemExcluded；模型冷却按暂停计，不看账户状态）
const cooldownVerifyOther = computed(() => {
  const listed = new Set(verifyRequiredAccounts.value.map((account) => account.id))
  let other = 0
  for (const id of forbiddenCooldownState.value.verifyPaused.keys()) if (!listed.has(id)) other += 1
  return other
})

// accountListAnchor 为账户列表上方的筛选栏，汇总块的“在账户列表查看”滚动到这里
const accountListAnchor = ref<HTMLElement | null>(null)

// viewVerifyRequired 在账户列表里查看需要验证账号的账户：状态筛选切到“出问题（403）”、问题类型切到“需要验证账号”，并清空搜索与
// Worker、权益筛选（否则列出的账户少于汇总块的个数），然后滚动到账户列表
async function viewVerifyRequired(): Promise<void> {
  stateFilter.value = 'problem'
  problemKind.value = 'verify'
  query.value = ''
  workerFilter.value = 'all'
  tierFilter.value = 'all'
  poolFilter.value = 'all'
  familyFilter.value = 'all'
  vaultFilter.value = 'all'
  await nextTick()
  accountListAnchor.value?.scrollIntoView({ behavior: 'smooth', block: 'start' })
}

// viewParked 在账户列表里查看停放的疑似：状态筛选切到“停放的疑似”，清空搜索与其他筛选（同 viewVerifyRequired），滚动到账户列表
async function viewParked(): Promise<void> {
  stateFilter.value = 'parked'
  query.value = ''
  workerFilter.value = 'all'
  tierFilter.value = 'all'
  poolFilter.value = 'all'
  familyFilter.value = 'all'
  vaultFilter.value = 'all'
  await nextTick()
  accountListAnchor.value?.scrollIntoView({ behavior: 'smooth', block: 'start' })
}

// viewTrialPlan 在账户列表里查看 Pro 或 Ultra 的试用档账户（页头“Pro 试用档 N · Ultra 试用档 M”的点击）：权益筛选切到“试用档”，
// 清空搜索与其他筛选（同 viewVerifyRequired），滚动到账户列表
async function viewTrialPlan(tier: PlanTier): Promise<void> {
  stateFilter.value = 'all'
  query.value = ''
  workerFilter.value = 'all'
  tierFilter.value = `${tier}:trial`
  poolFilter.value = 'all'
  familyFilter.value = 'all'
  vaultFilter.value = 'all'
  await nextTick()
  accountListAnchor.value?.scrollIntoView({ behavior: 'smooth', block: 'start' })
}

// ---------- 试用档（订阅不含此模型，见 planClass.ts）的权益标签与清除 ----------

// planChannelSuffix 为模型名后面的通道：Build 写“（Build）”，Playground 不写（大多数记录在 Playground）
function planChannelSuffix(channel: string | undefined): string {
  return channel === 'build' ? ` (${t(channelLabelKey('build'))})` : ''
}

// formatMonthDay 与 formatHourMinute 把毫秒时刻写成本机时区的“MM-DD”与“HH:MM”
function formatMonthDay(time: number): string {
  const date = new Date(time)
  return `${String(date.getMonth() + 1).padStart(2, '0')}-${String(date.getDate()).padStart(2, '0')}`
}
function formatHourMinute(time: number): string {
  const date = new Date(time)
  return `${String(date.getHours()).padStart(2, '0')}:${String(date.getMinutes()).padStart(2, '0')}`
}

// planTip 为权益列“试用档”（橙色）与“试用档记录”（灰色）标签的悬停说明（见 planClass.ts 的 planTagTooltip）：怎么认出来的、哪些模型不派
// （1 小时暂挡的写“暂挡到 HH:MM”）、哪天自动复查；TRIAL_PLAN_MODE=off 时写“未生效”，只列有记录的格
function planTip(account: Account): string {
  return planTagTooltip(account, clock.value, planInactive.value, {
    t,
    tf,
    shortTime: formatShortTime,
    hourMinute: formatHourMinute,
    monthDay: formatMonthDay,
    channel: planChannelSuffix,
  })
}

// planPaidTooltip 为付费（已实测）账户权益的悬停说明：在哪个模型上、什么时候成功过；其余账户为空（不显示）
function planPaidTooltip(account: Account): string {
  const evidence = account.plan_evidence
  if (accountPlanClass(account) !== 'paid' || evidence?.basis !== 'succeeded') return ''
  return tf('accounts.planEvidenceSucceeded', {
    model: evidence.model,
    channel: planChannelSuffix(evidence.channel),
    time: formatShortTime(evidence.at),
  })
}

// PLAN_CLEAR_CHUNK 为批量清除试用档记录时每次请求提交的账户数（与清除 403 记录相同）
const PLAN_CLEAR_CHUNK = 500
// planClearing 为正在清除试用档记录的对象：单个账户为它的 ID，批量为“*”；同一时间只做一件
const planClearing = ref('')

// hasPlanLimits 判断账户有试用档记录（账户行显示“清除试用档记录”）
function hasPlanLimits(account: Account): boolean {
  return (account.plan_limits ?? []).length > 0
}

// clearPlanLimitsOf 清除一个账户的试用档记录（账户行与上方 403 列表每行的“清除试用档记录”），服务端连同对应的 403 登记一起删；成功后刷新
// 账户与 403 列表
async function clearPlanLimitsOf(account: { id: string; label: string }): Promise<void> {
  if (planClearing.value !== '') return
  planClearing.value = account.id
  try {
    const result = await trackPendingWrite(api.clearPlanLimits({ account_ids: [account.id] }))
    permissionDeniedVersion += 1
    emit(
      'notice',
      result.cleared > 0
        ? tf('accounts.planCleared', { label: account.label, records: result.records })
        : tf('accounts.planClearMissing', { label: account.label }),
      'success',
    )
    emit('refresh')
    void loadPermissionDenied()
  } catch (error) {
    actionError(error)
  } finally {
    planClearing.value = ''
  }
}

// ---------- 账号资料与家庭组（只用于查看、复制与分类显示，不参与调度） ----------
// 账户按规范化邮箱（label 去首尾空白转小写）关联资料与家庭组；一个邮箱可能对应多个账户行。每行要用的装饰预先算进 Map，
// 模板与筛选里只做 O(1) 查找。资料或家庭组文件出错（或拉取失败）时与它有关的徽标、钥匙与计数都不显示，筛选栏给出入口
useVaultData()
const accountIndex = useAccountIndex(() => props.accounts)
const emptyProfiles = new Map<string, VaultProfile>()
const emptyFamilies = new Map<string, FamilyMembership>()

function vaultFileFailed(file: 'profiles' | 'families'): boolean {
  if (vaultData.value === null) return vaultStatus.error !== ''
  return vaultData.value.errors.some((entry) => entry.file === file)
}
const profilesFailed = computed(() => vaultFileFailed('profiles'))
const familiesFailed = computed(() => vaultFileFailed('families'))
const vaultFailText = computed(() => {
  const failed = (vaultData.value?.errors ?? []).map((entry) => entry.message)
  return failed.length > 0 ? failed.join(t('common.clauseSep')) : vaultStatus.error
})

interface AccountDecoration {
  email: string
  membership: FamilyMembership | undefined
  profile: VaultProfile | undefined
}
const decorations = computed(() => {
  const profiles = profilesFailed.value ? emptyProfiles : profileByEmail.value
  const families = familiesFailed.value ? emptyFamilies : familyByEmail.value
  const map = new Map<string, AccountDecoration>()
  const emailOf = accountIndex.value.emailOf
  for (const account of props.accounts) {
    const email = emailOf.get(account.id) ?? account.label.trim().toLowerCase()
    map.set(account.id, { email, membership: families.get(email), profile: profiles.get(email) })
  }
  return map
})
function decor(account: Account): AccountDecoration | undefined {
  return decorations.value.get(account.id)
}

// familyStatus 为各家庭组的权益分类（判断在 familyTier.ts）：账户列表还不知道（载入中，或载入失败且一个账户都没有，与 missingProfiles
// 同口径）或家庭组文件出错时为空，分组标题、徽标与下拉都不显示分类
const familyStatus = useFamilyStatus(
  () => accountIndex.value.byEmail,
  () =>
    !props.loading && !(props.error !== '' && props.accounts.length === 0) && !familiesFailed.value,
)

// familyCounts、vaultCounts 为两个下拉的计数（与权益、号池下拉同口径：对全部账户计，不受其他筛选影响）
const familyCounts = computed(() =>
  familyRowCounts(props.accounts.map((account) => decorations.value.get(account.id)?.membership)),
)
// familyCategoryCounts 为家庭组下拉“按权益”“按到期”小块的“组数 · 账户行数”（账户行数与上面 6 项同口径）
const familyCategoryCounts = computed(() =>
  categoryCounts(
    familiesBySeq.value.map((group) => group.id),
    familyCounts.value.groups,
    familyStatus.value,
  ),
)
// familyAttention 为筛选栏“家庭组：N 组要处理 ›”按钮（红 + 黄；有红色时按钮为红）
const familyAttention = computed(() => attentionSummary(familyStatus.value))
const vaultCounts = computed(() => {
  const result: Record<VaultFilter, number> = { all: props.accounts.length, has: 0, none: 0, totp: 0 }
  for (const account of props.accounts) {
    const profile = decorations.value.get(account.id)?.profile
    if (profile === undefined) result.none += 1
    else {
      result.has += 1
      if (profile.has_totp) result.totp += 1
    }
  }
  return result
})
const vaultFilterOptions: { value: VaultFilter; label: TranslationKey }[] = [
  { value: 'all', label: 'accounts.vaultFilterAll' },
  { value: 'has', label: 'accounts.vaultFilterHas' },
  { value: 'none', label: 'accounts.vaultFilterNone' },
  { value: 'totp', label: 'accounts.vaultFilterTotp' },
]

// groupStats 为每个家庭组在账户列表里的情况：账户行数、不在账户里的邮箱、各状态的账户数（按组内全部账户计，不只是当前筛出的）
const groupStats = computed(() => {
  const stats = new Map<
    string,
    { accounts: number; missing: string[]; states: Map<AccountState, number> }
  >()
  if (familiesFailed.value) return stats
  const byEmail = accountIndex.value.byEmail
  for (const group of familiesBySeq.value) {
    const entry = { accounts: 0, missing: [] as string[], states: new Map<AccountState, number>() }
    for (const email of groupEmails(group)) {
      const list = byEmail.get(email)
      if (list === undefined) {
        entry.missing.push(email)
        continue
      }
      for (const account of list) {
        entry.accounts += 1
        entry.states.set(account.state, (entry.states.get(account.state) ?? 0) + 1)
      }
    }
    stats.set(group.id, entry)
  }
  return stats
})

// missingProfiles 为资料里有、账户列表里没有的邮箱数（“资料中未存在的邮箱 N”）；账户或资料还没载入完时不算
const missingProfiles = computed(() => {
  // 账户列表还没载入完或载入失败（一个账户都没有）时不知道谁“未存在”，不显示入口
  if (props.loading || (props.error !== '' && props.accounts.length === 0)) return 0
  if (profilesFailed.value || vaultData.value === null) return 0
  const byEmail = accountIndex.value.byEmail
  let count = 0
  for (const profile of vaultData.value.profiles) if (!byEmail.has(profile.email)) count += 1
  return count
})

// groupedMode 为按家庭组排列（按家庭组显示、仅家庭组账户、按组选择、按权益、按到期）：组按创建顺序（按到期筛选时按到期日），
// 组内主邮箱在前，组之间插分组标题行
const groupedMode = computed(
  () =>
    familyFilter.value === 'grouped' ||
    familyFilter.value === 'in' ||
    familyFilterGroup(familyFilter.value) !== '' ||
    isFamilyCategory(familyFilter.value),
)

const filterResult = computed(() => {
  const term = query.value.trim().toLowerCase()
  // 搜索按家庭组整组匹配：搜索词是组名的子串或与主邮箱相同时，整组成员都算匹配（viaFamily 为只因整组匹配才出现的账户）
  const familyIds = familiesFailed.value ? new Set<string>() : matchFamilyIds(term)
  const viaFamily = new Set<string>()
  const list = props.accounts.filter((account) => {
    if (stateFilter.value === 'parked') {
      if (!parkedNow(account)) return false
    } else if (stateFilter.value === 'problem') {
      const kinds = problemInfo.value.kinds.get(account.id)
      if (kinds === undefined) return false
      if (problemKind.value !== 'all' && !kinds.has(problemKind.value)) return false
    } else if (stateFilter.value !== 'all' && account.state !== stateFilter.value) return false
    if (workerFilter.value !== 'all' && workerState(account) !== workerFilter.value) return false
    if (!tierFilterMatches(tierFilter.value, account)) return false
    if (poolFilter.value === 'extra') {
      if (!inExtraPool(account)) return false
    } else if (poolFilter.value !== 'all' && (account.pool ?? 'normal') !== poolFilter.value)
      return false
    const decoration = decorations.value.get(account.id)
    if (!familyFilterMatches(familyFilter.value, decoration?.membership, familyStatus.value))
      return false
    if (vaultFilter.value === 'has' && decoration?.profile === undefined) return false
    if (vaultFilter.value === 'none' && decoration?.profile !== undefined) return false
    if (vaultFilter.value === 'totp' && decoration?.profile?.has_totp !== true) return false
    if (term === '') return true
    // 代理按掩码后的显示值匹配，搜不到账号密码；IP 池的端口号或会话号也能搜
    if (
      [
        account.label,
        proxySearchText(account),
        account.message,
        account.benefit_tier,
        problemReasons.value.get(account.id) ?? '',
      ].some((value) => value.toLowerCase().includes(term))
    )
      return true
    const membership = decoration?.membership
    if (membership !== undefined && familyIds.has(membership.group.id)) {
      viaFamily.add(account.id)
      return true
    }
    return false
  })
  if (sortKey.value === 'state') {
    list.sort(
      (left, right) =>
        stateOrder[left.state] - stateOrder[right.state] || left.label.localeCompare(right.label),
    )
  } else if (sortKey.value === 'label') {
    list.sort((left, right) => left.label.localeCompare(right.label))
  } else if (sortKey.value === 'worker') {
    list.sort(
      (left, right) =>
        workerOrder[workerState(left)] - workerOrder[workerState(right)] ||
        left.label.localeCompare(right.label),
    )
  } else if (sortKey.value === 'models') {
    list.sort(
      (left, right) =>
        right.models.length - left.models.length || left.label.localeCompare(right.label),
    )
  }
  if (groupedMode.value) {
    // 组按创建顺序；默认排序时组内按主邮箱、成员的录入顺序（同一邮箱的多个账户行相邻），其他排序时主邮箱在前、成员按所选排序；
    // 非家庭组账户（只在“按家庭组显示”里出现）按所选排序排在最后。按到期筛选（要处理、付费未填日期）时组按到期日排（没填的在后），
    // seq 必须是第二键：同一天到期的两组否则会交错，displayRows 遇到组变化就插标题行，同一组会出现多个标题
    const order = new Map(list.map((account, index) => [account.id, index]))
    const byPosition = sortKey.value === 'default'
    const byExpiry = isExpiryCategory(familyFilter.value)
    const rank = (account: Account): [number, number, number, number, number] => {
      const membership = decorations.value.get(account.id)?.membership
      const index = order.get(account.id) ?? 0
      if (membership === undefined)
        return [Number.MAX_SAFE_INTEGER, Number.MAX_SAFE_INTEGER, 0, 0, index]
      return [
        byExpiry ? expirySortKey(membership.group.expires_on) : 0,
        membership.group.seq,
        membership.role === 'primary' ? 0 : 1,
        byPosition ? membership.position : 0,
        index,
      ]
    }
    list.sort((left, right) => {
      const a = rank(left)
      const b = rank(right)
      return a[0] - b[0] || a[1] - b[1] || a[2] - b[2] || a[3] - b[3] || a[4] - b[4]
    })
  }
  return { list, viaFamily }
})
const filtered = computed(() => filterResult.value.list)

const { page, pageSize, pageCount, pageItems } = usePaging(
  () => filtered.value,
  'aistudio2api_accounts_page_size',
  50,
)

watch(
  [query, stateFilter, problemKind, workerFilter, tierFilter, poolFilter, sortKey, familyFilter, vaultFilter],
  () => {
    page.value = 1
  },
)

// DisplayRow 为表格的一行：账户行，或按家庭组排列时插在组变化处与页首的分组标题行（跨页的组写“（续）”），
// 以及非家庭组账户前的灰色标题行。分页、全选本页都只按账户行计
interface DisplayRow {
  key: string
  kind: 'account' | 'head' | 'none'
  account?: Account
  group?: FamilyGroup
  continued?: boolean
}
const noneCount = computed(() =>
  groupedMode.value
    ? filtered.value.filter((account) => decorations.value.get(account.id)?.membership === undefined)
        .length
    : 0,
)
const displayRows = computed<DisplayRow[]>(() => {
  const items = pageItems.value
  if (!groupedMode.value) return items.map((account) => ({ key: account.id, kind: 'account', account }))
  const groupOf = (account: Account | undefined) =>
    account === undefined ? undefined : decorations.value.get(account.id)?.membership?.group
  const start = (Math.min(page.value, pageCount.value) - 1) * pageSize.value
  const before = start > 0 ? filtered.value[start - 1] : undefined
  const rows: DisplayRow[] = []
  let previous: string | null = null
  items.forEach((account, index) => {
    const group = groupOf(account)
    const key = group?.id ?? ''
    if (index === 0 || key !== previous) {
      const continued = index === 0 && before !== undefined && (groupOf(before)?.id ?? '') === key
      rows.push(
        group === undefined
          ? { key: `none:${page.value}`, kind: 'none', continued }
          : { key: `head:${group.id}:${page.value}`, kind: 'head', group, continued },
      )
    }
    rows.push({ key: account.id, kind: 'account', account })
    previous = key
  })
  return rows
})

// 区域 / 时区列只在宽屏（≥1600px）显示：窄一些的屏幕上账户列要放下“主/子”徽标与钥匙按钮，区域与时区并入邮箱的悬停说明
const wideQuery = window.matchMedia('(min-width: 1600px)')
const wideScreen = ref(wideQuery.matches)
function onWideChange(event: MediaQueryListEvent): void {
  wideScreen.value = event.matches
}
onMounted(() => wideQuery.addEventListener('change', onWideChange))
onBeforeUnmount(() => wideQuery.removeEventListener('change', onWideChange))
const columnCount = computed(() => (wideScreen.value ? 9 : 8))

function emailTooltip(account: Account): string {
  return wideScreen.value ? account.label : `${account.label} · ${account.locale} · ${account.timezone}`
}

function familyMatchedText(account: Account): string {
  const group = decorations.value.get(account.id)?.membership?.group
  return group === undefined ? '' : tf('accounts.familyMatched', { group: groupTitle(group) })
}

function groupHeadAccounts(group: FamilyGroup): string {
  const stats = groupStats.value.get(group.id)
  const accounts = tf('accounts.familyHeadAccounts', { count: stats?.accounts ?? 0 })
  const missing = stats?.missing.length ?? 0
  return missing > 0 ? `${accounts} · ${tf('accounts.familyHeadMissing', { count: missing })}` : accounts
}

function groupHeadStates(group: FamilyGroup): { state: AccountState; count: number }[] {
  const states = groupStats.value.get(group.id)?.states
  if (states === undefined) return []
  return filterStates
    .filter((state) => (states.get(state) ?? 0) > 0)
    .map((state) => ({ state, count: states.get(state) ?? 0 }))
}

async function copyGroupEmails(group: FamilyGroup): Promise<void> {
  const text = groupEmails(group).join('\n')
  if (await copyText(text)) {
    emit('notice', tf('accounts.copiedEmails', { count: groupSize(group) }), 'success')
  } else openManualCopy(text, t('family.copyAll'))
}

// filtersActive 为有任一筛选不是默认值（显示“重置筛选”）；默认值即各筛选的初值
const filtersActive = computed(
  () =>
    stateFilter.value !== 'all' ||
    problemKind.value !== 'all' ||
    query.value !== '' ||
    workerFilter.value !== 'all' ||
    tierFilter.value !== 'all' ||
    poolFilter.value !== 'all' ||
    familyFilter.value !== 'all' ||
    vaultFilter.value !== 'all' ||
    sortKey.value !== 'default',
)
function resetFilters(): void {
  stateFilter.value = 'all'
  problemKind.value = 'all'
  query.value = ''
  workerFilter.value = 'all'
  tierFilter.value = 'all'
  poolFilter.value = 'all'
  familyFilter.value = 'all'
  vaultFilter.value = 'all'
  sortKey.value = 'default'
}

// ---------- 复制选中账户的账号资料（整行） ----------

const copyIncludeNote = ref(false)
const copyingProfiles = ref(false)
// selectedProfileEmails 为选中账户里有资料的邮箱（按选中顺序、按规范化邮箱去重）
const selectedProfileEmails = computed(() => {
  const emails: string[] = []
  const seen = new Set<string>()
  for (const id of selected.value) {
    const decoration = decorations.value.get(id)
    if (decoration?.profile === undefined || seen.has(decoration.email)) continue
    seen.add(decoration.email)
    emails.push(decoration.email)
  }
  return emails
})

async function copySelectedProfiles(): Promise<void> {
  const emails = selectedProfileEmails.value
  if (emails.length === 0 || copyingProfiles.value) return
  copyingProfiles.value = true
  try {
    const total: ProfileExport = { lines: [], count: 0, missing: [], tab_lines: 0, lossy: [] }
    const batch = vaultData.value?.limits.emails_per_request ?? DEFAULT_LIMITS.emails_per_request
    for (let start = 0; start < emails.length; start += batch) {
      const part = await api.exportProfiles({
        emails: emails.slice(start, start + batch),
        include_note: copyIncludeNote.value,
      })
      total.lines.push(...part.lines)
      total.count += part.count
      total.tab_lines += part.tab_lines
      total.lossy.push(...(part.lossy ?? []))
    }
    const text = total.lines.join('\n')
    const without = [...selected.value].filter(
      (id) => decorations.value.get(id)?.profile === undefined,
    ).length
    if (await copyText(text)) {
      let message = tf('accounts.copyProfilesDone', { count: total.count, missing: without })
      if (total.tab_lines > 0 || total.lossy.length > 0)
        message += ` ${tf('vault.exportReport', { tab: total.tab_lines, lossy: total.lossy.length })}`
      emit('notice', message, 'success')
    } else {
      openManualCopy(text, tf('vault.copiedLinesTitle', { count: total.count }))
    }
  } catch (error) {
    emit('notice', vaultErrorText(error), 'error')
  } finally {
    copyingProfiles.value = false
  }
}

const selectedAccounts = computed(() =>
  props.accounts.filter((account) => selected.value.has(account.id)),
)
// planClearSelected 为选中账户里有试用档记录的（选择工具条的“清除试用档记录”）
const planClearSelected = computed(() => planClearTargets(selectedAccounts.value))

// clearSelectedPlanLimits 清除选中账户的试用档记录（确认后按 PLAN_CLEAR_CHUNK 分批），连同对应的 403 登记
async function clearSelectedPlanLimits(): Promise<void> {
  const targets = planClearSelected.value
  if (targets.length === 0 || planClearing.value !== '') return
  if (
    !(await confirmAction(
      tf('accounts.planClearConfirm', { count: targets.length }),
      t('accounts.planClear'),
    ))
  )
    return
  if (planClearing.value !== '') return
  planClearing.value = '*'
  const progress: PlanClearProgress = { requests: 0, accounts: 0, records: 0 }
  try {
    await clearPlanLimitsInChunks(
      targets.map((account) => account.id),
      PLAN_CLEAR_CHUNK,
      (ids) => trackPendingWrite(api.clearPlanLimits({ account_ids: ids })),
      progress,
    )
    emit(
      'notice',
      tf('accounts.planClearedBulk', { accounts: progress.accounts, records: progress.records }),
      'success',
    )
  } catch (error) {
    // 已有成功的批次时写明已清除多少（同 403 记录的分批清除，见 clearFailed），否则同其他写操作
    if (progress.requests === 0) actionError(error)
    else
      emit(
        'notice',
        tf('accounts.planClearPartial', {
          accounts: progress.accounts,
          records: progress.records,
          error: messageOf(error),
        }),
        'error',
      )
  } finally {
    planClearing.value = ''
    permissionDeniedVersion += 1
    emit('refresh')
    void loadPermissionDenied()
  }
}
const pageAllSelected = computed(
  () =>
    pageItems.value.length > 0 &&
    pageItems.value.every((account) => selected.value.has(account.id)),
)

function isSelected(account: Account): boolean {
  return selected.value.has(account.id)
}

function toggleSelected(account: Account): void {
  const next = new Set(selected.value)
  if (next.has(account.id)) next.delete(account.id)
  else next.add(account.id)
  selected.value = next
}

function togglePageSelection(): void {
  const next = new Set(selected.value)
  const selectAll = !pageAllSelected.value
  for (const account of pageItems.value) {
    if (selectAll) next.add(account.id)
    else next.delete(account.id)
  }
  selected.value = next
}

function selectAllFiltered(): void {
  selected.value = new Set(filtered.value.map((account) => account.id))
}

function clearSelection(): void {
  selected.value = new Set()
}

// fetchSelectedStudioKeys 只把选中的账户加入获取 Key 的队列（未选中的不处理），确认框写明个数与号与号之间的间隔
async function fetchSelectedStudioKeys(): Promise<void> {
  const ids = selectedAccounts.value.map((account) => account.id)
  if (ids.length === 0) return
  const message = tf('studioKey.fetchSelectedConfirm', {
    count: ids.length,
    delay: studioKeys.value?.delaySeconds ?? 30,
  })
  if (!(await confirmAction(message, t('studioKey.fetch')))) return
  fetchStudioKeys(ids)
}

// 账户被删除后从选择集中移除
watch(
  () => props.accounts,
  (accounts) => {
    if (selected.value.size === 0) return
    const ids = new Set(accounts.map((account) => account.id))
    const next = new Set([...selected.value].filter((id) => ids.has(id)))
    if (next.size !== selected.value.size) selected.value = next
  },
)

// ---------- 批量操作 ----------

const bulk = reactive<BulkState>(emptyBulkState())
// 账户编辑、浏览器登录或 Chrome 导入弹窗打开、批量任务进行中时，页面文件载入失败后不自动刷新（见 assetRecovery.ts）。
// 目前触发自动刷新的只有切到用量页，这时账户面板已经卸载、这项判定随之移除，实际起作用的是在途写操作的等待：
// 账户的写请求（添加、重新登录、验证、启停、修改、删除、Chrome 导入、清除列表与批量任务）在面板卸载后仍会完成，
// 都用 trackPendingWrite 登记，刷新前先等它们结束
useUnsavedGuard(
  () => showEditor.value || showBrowserLogin.value || showChromeImport.value || bulk.running,
)
const bulkPanelOpen = ref(false)
const showVerifyDialog = ref(false)
const verifyScope = ref<'problem' | 'enabled' | 'selection'>('problem')
const verifyConcurrency = ref(2)

const bulkActionKeys: Record<BulkAction, TranslationKey> = {
  enable: 'common.enable',
  disable: 'common.disable',
  verify: 'common.verify',
  delete: 'common.delete',
}

const bulkLabel = computed(() => (bulk.action === '' ? '' : t(bulkActionKeys[bulk.action])))
const bulkPercent = computed(() =>
  bulk.total === 0 ? 0 : Math.round((bulk.done / bulk.total) * 100),
)
// bulkOrgDisabled 为批量验证里账号所属组织停用了 AI Studio 的账户数（计在未通过里，与登录失效分开显示），
// bulkExpired 为其余的登录失效数；有组织停用的账户时明细标题改为“未通过明细”
const bulkOrgDisabled = computed(() => bulk.invalid.filter((entry) => entry.orgDisabled).length)
const bulkExpired = computed(() => bulk.invalid.length - bulkOrgDisabled.value)
const bulkInvalidListKey = computed<TranslationKey>(() =>
  bulkOrgDisabled.value > 0 ? 'accounts.progressNotPassedList' : 'accounts.progressInvalidList',
)
const busy = computed(() => bulk.running || pendingAction.value !== '')

const disabledAccounts = computed(() => props.accounts.filter((account) => !account.enabled))
const problemAccounts = computed(() =>
  props.accounts.filter(
    (account) =>
      account.enabled && (account.state === 'auth_required' || account.state === 'unavailable'),
  ),
)
const enabledAccounts = computed(() => props.accounts.filter((account) => account.enabled))
const selectionScopeAccounts = computed(() =>
  (selected.value.size > 0 ? selectedAccounts.value : filtered.value).filter(
    (account) => account.enabled,
  ),
)
const verifyTargets = computed(() => {
  if (verifyScope.value === 'enabled') return enabledAccounts.value
  if (verifyScope.value === 'selection') return selectionScopeAccounts.value
  return problemAccounts.value
})

// startBulk 执行批量任务，完成后刷新数据并给出汇总通知
async function startBulk(
  action: BulkAction,
  accounts: readonly Account[],
  concurrency: number,
  task: (account: Account) => Promise<BulkTaskResult | void>,
): Promise<void> {
  if (bulk.running || accounts.length === 0) return
  bulkPanelOpen.value = true
  await trackPendingWrite(runBulk(bulk, action, accounts, concurrency, task))
  finishBulk(action)
}

// finishBulk 批量任务结束后刷新数据并给出汇总通知：批量验证按“有效 / 登录失效 / 出错”三项汇总，有组织停用的账户时另列一项，
// 有固定端口暂停而跳过的账户时再接一句（跳过不算出错，只有跳过时仍用成功色）
function finishBulk(action: BulkAction): void {
  emit('refresh')
  if (action === 'verify') {
    const org = bulkOrgDisabled.value
    const counts = { ok: bulk.succeeded, invalid: bulkExpired.value, failed: bulk.failures.length }
    const summary =
      org > 0
        ? tf('accounts.verifyResultOrgDisabled', { ...counts, org })
        : tf('accounts.verifyResult', counts)
    emit(
      'notice',
      bulk.skipped.length > 0
        ? summary + tf('accounts.verifyResultSkippedPaused', { count: bulk.skipped.length })
        : summary,
      bulk.failures.length === 0 && bulk.invalid.length === 0 ? 'success' : 'error',
    )
    return
  }
  emit(
    'notice',
    tf('accounts.bulkFinished', {
      action: t(bulkActionKeys[action]),
      succeeded: bulk.succeeded,
      failed: bulk.failures.length,
    }),
    bulk.failures.length === 0 ? 'success' : 'error',
  )
}

// ENABLE_CHUNK 为批量启用每次请求提交的账户数：服务端每次最多处理 1000 个，500 个一批几秒内返回，
// 不会被反向代理的请求超时打断，两批之间也可以停止
const ENABLE_CHUNK = 500

// enableTargets 分批调用批量启用接口：原先逐个账户发请求，每启用一个服务端都要推送一次全部账户，上万个账户要几个小时。
// 原本已启用的账户计为成功，没有启用的列出原因
async function enableTargets(targets: readonly Account[]): Promise<void> {
  if (bulk.running || targets.length === 0) return
  bulkPanelOpen.value = true
  await trackPendingWrite(runChunkedBulk(bulk, 'enable', targets, ENABLE_CHUNK, enableChunk))
  finishBulk('enable')
}

// enableChunk 一次请求启用一批账户，把服务端的失败项换成面板的失败明细。管理员批量启用不等账户上的请求与操作，
// account_busy 只在另一个进程持有账户文件锁时出现（共用账户目录的另一个实例），等多久都不会好，提示先停掉它
async function enableChunk(chunk: readonly Account[]): Promise<BulkChunkResult> {
  const result = await api.enableAccounts({ account_ids: chunk.map((account) => account.id) })
  const labels = new Map(chunk.map((account) => [account.id, account.label]))
  return {
    succeeded: result.enabled + result.skipped,
    failures: (result.failed ?? []).map((failure) => ({
      id: failure.id,
      label: labels.get(failure.id) ?? failure.id,
      message: failure.code === 'account_busy' ? t('accounts.bulkEnableLocked') : failure.message,
    })),
  }
}

// enableAll 一键启用全部已停用账户
async function enableAll(): Promise<void> {
  const targets = disabledAccounts.value
  if (targets.length === 0) {
    emit('notice', t('accounts.noneDisabled'), 'success')
    return
  }
  if (!(await confirmAction(tf('accounts.enableAllConfirm', { count: targets.length }), t('common.enable'))))
    return
  await enableTargets(targets)
}

// PERMISSION_DENIED_DELETE_CHUNK 为 403 无权限账户一键删除每次请求提交的账户数（服务端每次最多 500 个），两批之间可以停止
const PERMISSION_DENIED_DELETE_CHUNK = 500
// 一键删除的结果提示最多列出的失败账户数，其余见批量进度面板的失败明细
const PERMISSION_DENIED_DELETE_FAILURES_SHOWN = 3

const permissionDeniedDeleting = ref(false)

// ListedKind 为一键删除针对的列表：403 无权限账户或组织停用账户
type ListedKind = 'permissionDenied' | 'orgDisabled'

// listedAccounts 返回该列表当前的账户：403 无权限账户为卡片里列出的普通 403 账户（不含需要验证账号的，见 permissionDeniedListed）
function listedAccounts(kind: ListedKind): readonly BulkTarget[] {
  return kind === 'permissionDenied' ? permissionDeniedListed.value : orgDisabled.value
}

// readPermissionDeniedNow 立即重新读取 403 无权限账户与组织停用账户列表（不受 15 秒刷新间隔限制）；读取失败时保留当前列表
async function readPermissionDeniedNow(): Promise<void> {
  try {
    const lists = await api.accountProblemLists()
    // 之前发出、之后才返回的读取结果不再覆盖这次读取
    permissionDeniedVersion += 1
    applyProblemLists(lists)
    permissionDeniedLoadedAt = Date.now()
  } catch {
    // 保留当前列表
  }
}

// stillListed 返回仍在该列表里的账户（账户 ID 按原样对照，与服务端一致）
function stillListed<T extends BulkTarget>(kind: ListedKind, accounts: readonly T[]): T[] {
  const listed = new Set(listedAccounts(kind).map((account) => account.id))
  return accounts.filter((account) => listed.has(account.id))
}

// deletePermissionDenied 一键删除 403 无权限账户（见 deleteListed）
async function deletePermissionDenied(): Promise<void> {
  await deleteListed('permissionDenied')
}

// deleteOrgDisabled 一键删除组织停用账户（见 deleteListed）：这些账户重新登录也没用，只能换号
async function deleteOrgDisabled(): Promise<void> {
  await deleteListed('orgDisabled')
}

// deleteListed 一键删除列表里的账户：删除完整列表（包括折叠未显示的）中的账户及其认证目录，
// 与单个“删除”效果相同，服务端同时清除它们的 403 与组织停用记录。按 500 个一批调用批量删除接口，进度与失败明细显示在
// 批量进度面板；正在处理请求的账户由服务端等它空闲后删除，等不到的列为失败。完成后刷新列表与账户列表。
// 确认框打开期间列表可能已经变化：重新上传了认证文件的账户会被服务端移出列表，这时再删除就会连同新的认证文件一起删掉。
// 所以确认后先重新读取一次列表，每批提交前再与当前列表对照，只删除确认时列出、提交时仍在列表里的账户；
// 确认后才列出的账户没有经过确认，也不删除。403 列表里 403 记录全部陈旧的账户（见 permissionDeniedStaleView，多半没有问题，
// 是很早以前或别人调用留下的）不删除：确认框与结果提示写明跳过的个数，要删除它们到账户列表里逐个删除。需要验证账号的账户
// 不在 403 列表里（见 permissionDeniedListed），不在确认的账户里；确认后才转为需要验证账号的账户提交时已不在列表里，同样不删除
async function deleteListed(kind: ListedKind): Promise<void> {
  const deleting = kind === 'permissionDenied' ? permissionDeniedDeleting : orgDisabledDeleting
  const listed = listedAccounts(kind)
  const view = viewEpoch()
  // 只有“订阅不含此模型”（有试用档记录）的账户同陈旧的一样不删除：它们是试用档，其余模型照常能用
  const planSkipped = kind === 'permissionDenied' ? permissionDeniedPlanOnlyCount.value : 0
  const confirmed = (
    kind === 'permissionDenied'
      ? permissionDeniedListed.value.filter(
          (account) => !permissionDeniedStaleView(account) && !permissionDeniedPlanOnly(account),
        )
      : listed
  ).map(({ id, label }) => ({ id, label }))
  const staleSkipped = listed.length - confirmed.length - planSkipped
  // planKept 接在确认框的整句之后（“另有 N 个……”）；没有可删账户时与结果里另用整句与后缀（见 deleteSkippedText、DeletePlanKeptSuffix）
  const planKept =
    planSkipped > 0 ? tf('accounts.permissionDeniedDeletePlanKept', { count: planSkipped }) : ''
  if (busy.value || permissionDeniedDeleting.value || orgDisabledDeleting.value) return
  if (confirmed.length === 0) {
    const skipped = deleteSkippedText(staleSkipped, planSkipped, { t, tf })
    if (skipped !== '') emit('notice', skipped, 'success')
    return
  }
  const confirmText =
    (staleSkipped > 0
      ? tf('accounts.permissionDeniedDeleteConfirmFresh', {
          count: confirmed.length,
          stale: staleSkipped,
        })
      : tf(
          planSkipped > 0
            ? 'accounts.permissionDeniedDeleteConfirmKept'
            : 'accounts.permissionDeniedDeleteConfirm',
          { count: confirmed.length },
        )) + planKept
  if (!(await confirmAction(confirmText, t('accounts.permissionDeniedDelete')))) return
  if (busy.value || permissionDeniedDeleting.value || orgDisabledDeleting.value) return
  deleting.value = true
  // skipped 为确认后已移出列表、没有删除的账户数
  const totals = { deleted: 0, missing: 0, remaining: 0, skipped: 0 }
  // removed 为已删除或号池里已经没有的账户，服务端已清除它们的记录
  const removed = new Set<string>()
  let failures: BulkFailure[] = []
  // deleteStillListed 重新读取列表之后删除。重读的错误不抛出，所以另看一次是不是还在查看确认时的那台服务器
  const deleteStillListed = async (): Promise<void> => {
    await readPermissionDeniedNow()
    if (!isCurrentView(view)) return
    const targets = stillListed(kind, confirmed)
    totals.skipped = confirmed.length - targets.length
    if (targets.length > 0) {
      bulkPanelOpen.value = true
      await runChunkedBulk(bulk, 'delete', targets, PERMISSION_DENIED_DELETE_CHUNK, async (chunk) => {
        // 前面几批删除期间列表可能又刷新过
        const listed = stillListed(kind, chunk)
        totals.skipped += chunk.length - listed.length
        if (listed.length === 0) return { succeeded: 0, failures: [] }
        const result = await api.bulkDeleteAccounts(listed.map((account) => account.id))
        const failed = result.failed ?? []
        totals.deleted += result.deleted
        totals.missing += result.missing
        totals.remaining += result.remaining
        // 有本次没有处理的账户时不知道是哪几个，这一批只靠重新读取列表；账户 ID 按不区分大小写对照
        if (result.remaining === 0) {
          const failedIDs = new Set(failed.map((failure) => failure.id.toLowerCase()))
          for (const account of listed) {
            if (!failedIDs.has(account.id.toLowerCase())) removed.add(account.id)
          }
        }
        const labels = new Map(listed.map((account) => [account.id.toLowerCase(), account.label]))
        return {
          succeeded: result.deleted + result.missing,
          failures: failed.map((failure) => ({
            id: failure.id,
            label: labels.get(failure.id.toLowerCase()) ?? failure.id,
            message:
              failure.code === 'account_busy'
                ? t('accounts.permissionDeniedDeleteBusy')
                : failure.message,
          })),
        }
      })
      failures = bulk.failures
    }
  }
  try {
    // 整段登记为在途：切换查看的服务器时等它做完，不会读的是一台、删的是另一台
    await trackPendingWrite(deleteStillListed())
  } finally {
    deleting.value = false
  }
  if (!isCurrentView(view)) return
  // 删除前发出、删除后才返回的读取结果不再覆盖列表；先移除已删除的账户，再重新读取
  permissionDeniedVersion += 1
  permissionDenied.value = permissionDenied.value.filter((account) => !removed.has(account.id))
  orgDisabled.value = orgDisabled.value.filter((account) => !removed.has(account.id))
  if (permissionDeniedListed.value.length <= PERMISSION_DENIED_COLLAPSED) {
    showAllPermissionDenied.value = false
  }
  if (orgDisabled.value.length <= PERMISSION_DENIED_COLLAPSED) {
    showAllOrgDisabled.value = false
  }
  void loadPermissionDenied()
  emit('refresh')

  let message = tf('accounts.permissionDeniedDeleteResult', {
    deleted: totals.deleted,
    missing: totals.missing,
    failed: failures.length,
  })
  if (failures.length > 0) {
    const shown = failures
      .slice(0, PERMISSION_DENIED_DELETE_FAILURES_SHOWN)
      .map((failure) => `${failure.label}: ${failure.message}`)
    if (failures.length > PERMISSION_DENIED_DELETE_FAILURES_SHOWN) {
      shown.push(
        tf('accounts.permissionDeniedDeleteMore', {
          count: failures.length - PERMISSION_DENIED_DELETE_FAILURES_SHOWN,
        }),
      )
    }
    message += tf('accounts.permissionDeniedDeleteFailures', { list: shown.join('; ') })
  }
  if (totals.remaining > 0) {
    message += tf('accounts.permissionDeniedDeleteRemaining', { count: totals.remaining })
  }
  if (totals.skipped > 0) {
    message += tf('accounts.permissionDeniedDeleteSkipped', { count: totals.skipped })
  }
  if (staleSkipped > 0) {
    message += tf('accounts.permissionDeniedDeleteStaleKept', { count: staleSkipped })
  }
  if (planSkipped > 0) {
    message += tf('accounts.permissionDeniedDeletePlanKeptSuffix', { count: planSkipped })
  }
  emit('notice', message, failures.length === 0 && totals.remaining === 0 ? 'success' : 'error')
}

function openVerifyDialog(): void {
  verifyScope.value = selected.value.size > 0 ? 'selection' : problemAccounts.value.length > 0 ? 'problem' : 'enabled'
  showVerifyDialog.value = true
}

function closeVerifyDialog(): void {
  showVerifyDialog.value = false
}

// closeDialogOnEscape 按 Esc 关闭账户页打开着的弹窗（编辑账户、浏览器登录、Chrome 导入、批量验证），经各自的关闭函数：浏览器登录、
// Chrome 导入进行中时照旧不关。页内控件已经处理过的 Esc（下拉框、浮层收起时 preventDefault）、输入法组字中的 Esc（含 Safari 结束组字后
// 才派发、isComposing 为假而 keyCode 为 229 的那一下），以及焦点在叠在上面的其他模态框（确认框、手动复制框等，它们自己处理 Esc）里时不算
function closeDialogOnEscape(event: KeyboardEvent): void {
  if (
    event.key !== 'Escape' ||
    event.defaultPrevented ||
    event.isComposing ||
    event.keyCode === 229
  )
    return
  if (event.target instanceof Element && event.target.closest('[aria-modal="true"]')) return
  if (showEditor.value) closeEditor()
  else if (showBrowserLogin.value) closeBrowserLogin()
  else if (showChromeImport.value) closeChromeImport()
  else if (showVerifyDialog.value) closeVerifyDialog()
}
onMounted(() => window.addEventListener('keydown', closeDialogOnEscape))
onBeforeUnmount(() => window.removeEventListener('keydown', closeDialogOnEscape))

// startVerify 按所选范围与并发批量验证账户
async function startVerify(): Promise<void> {
  const targets = verifyTargets.value
  showVerifyDialog.value = false
  if (targets.length === 0) {
    emit('notice', t('accounts.noneToVerify'), 'success')
    return
  }
  await startBulk('verify', targets, verifyConcurrency.value, async (account) => {
    let verified: Awaited<ReturnType<typeof api.verifyAccount>>
    try {
      verified = await api.verifyAccount(account.id)
    } catch (error) {
      // 固定分配下账户的固定端口暂停使用（409 proxy_pool_port_paused）：这次不验证，计为跳过（与新账户自动处理的“暂缓”同一口径），
      // 不计出错；端口恢复后再验证
      if (error instanceof ApiError && error.code === 'proxy_pool_port_paused') {
        return { skipped: true, message: error.message }
      }
      throw error
    }
    if (verifiedOrgDisabled(verified)) {
      const reason = restrictionReason(verified.restriction)
      return {
        invalid: true,
        orgDisabled: true,
        message: reason
          ? tf('accounts.verifyRestrictedReason', { reason })
          : t('accounts.verifyOrgDisabledReason'),
      }
    }
    if (verified.authenticated === false) {
      return { invalid: true, message: verified.verify_reason || verified.message || '-' }
    }
  })
}

// bulkSelected 对选中账户执行启用、停用或删除
async function bulkSelected(action: 'enable' | 'disable' | 'delete'): Promise<void> {
  const targets = selectedAccounts.value
  if (targets.length === 0) return
  if (action === 'disable') {
    if (!(await confirmAction(tf('accounts.bulkDisableConfirm', { count: targets.length }), t('common.disable'))))
      return
    await startBulk('disable', targets, 4, (account) => setEnabled(account, false))
    return
  }
  if (action === 'delete') {
    if (!(await confirmAction(tf('accounts.bulkDeleteConfirm', { count: targets.length }), t('common.delete'))))
      return
    await startBulk('delete', targets, 2, (account) => api.deleteAccount(account.id))
    clearSelection()
    return
  }
  await enableTargets(targets.filter((account) => !account.enabled))
}

// copyProblems 复制当前筛选出的出问题账户：withReason 时每行“邮箱<Tab>原因”，否则每行一个邮箱
async function copyProblems(withReason: boolean): Promise<void> {
  const list = filtered.value.filter((account) => problemReasons.value.has(account.id))
  if (list.length === 0) return
  const lines = list.map((account) =>
    withReason ? `${account.label}\t${problemReasons.value.get(account.id) ?? ''}` : account.label,
  )
  const copied = await copyText(lines.join('\n'))
  emit(
    'notice',
    copied ? tf('accounts.problemCopied', { count: list.length }) : t('common.error'),
    copied ? 'success' : 'error',
  )
}

// copyEmails 复制账户邮箱（每行一个），便于在本地批量重新登录
async function copyEmails(labels: readonly string[]): Promise<void> {
  if (labels.length === 0) return
  const copied = await copyText(labels.join('\n'))
  emit(
    'notice',
    copied ? tf('accounts.copiedEmails', { count: labels.length }) : t('common.error'),
    copied ? 'success' : 'error',
  )
}

function stopBulk(): void {
  bulk.cancelled = true
}

function closeBulkPanel(): void {
  if (bulk.running) return
  bulkPanelOpen.value = false
}
</script>

<template>
  <section class="min-h-0 flex-1 overflow-auto">
    <div class="page space-y-4">
      <!-- 标题与主要操作 -->
      <div class="flex flex-wrap items-center justify-between gap-3 border-b border-[#30363d] pb-3">
        <div class="flex flex-wrap items-baseline gap-x-3 gap-y-1">
          <h2 class="page-title">{{ t('section.accounts.title') }}</h2>
          <span class="font-mono text-xs text-gray-500">
            {{ tf('app.readyOf', { ready: stateCounts.ready, total: accounts.length }) }}
          </span>
          <span v-if="workerCounts" class="font-mono text-xs text-green-400">
            {{ tf('app.workers', { warm: workerCounts.warm, target: workerCounts.target }) }}
          </span>
          <span v-if="workerCounts && workerCounts.starting > 0" class="font-mono text-xs text-cyan-300">
            {{ tf('app.workersStarting', { count: workerCounts.starting }) }}
          </span>
          <span
            v-tooltip="t('accounts.ultraCountHelp')"
            class="tag tag-ultra"
            tabindex="0"
          >
            {{ tf('accounts.ultraCount', { ready: ultraReady, total: ultraPoolCount }) }}
          </span>
          <span
            v-if="ultraWorkerCounts && ultraPoolCount > 0"
            class="font-mono text-xs text-fuchsia-300"
          >
            {{
              tf('accounts.ultraWorkers', {
                warm: ultraWorkerCounts.warm,
                target: ultraWorkerCounts.target,
              })
            }}
          </span>
          <!-- Pro 号池只在开启 PRO_POOL 且有 Pro 账户时有成员 -->
          <span
            v-if="proPoolCount > 0"
            v-tooltip="t('accounts.proCountHelp')"
            class="tag tag-pro"
            tabindex="0"
          >
            {{ tf('accounts.proCount', { ready: proReady, total: proPoolCount }) }}
          </span>
          <span v-if="proWorkerCounts && proPoolCount > 0" class="font-mono text-xs text-sky-300">
            {{
              tf('accounts.proWorkers', {
                warm: proWorkerCounts.warm,
                target: proWorkerCounts.target,
              })
            }}
          </span>
          <!-- 补充池：状态接口有 extra_pool 时显示（Worker 计入补充池的数量与常驻数、成员数；关闭后还在归还时只写归还中的数量） -->
          <span
            v-if="extraPool"
            v-tooltip="t('accounts.extraCountHelp')"
            class="tag tag-extra"
            tabindex="0"
            data-testid="accounts-extra-count"
          >
            {{
              extraPool.enabled
                ? tf('accounts.extraCount', {
                    workers: extraPool.workers.occupied,
                    warm: extraPool.workers.warm_limit,
                    members: extraPool.members,
                  })
                : tf('accounts.extraCountOff', { workers: extraPool.workers.occupied })
            }}
          </span>
          <!-- 试用档：Pro、Ultra 的试用档账户数（与权益筛选、权益列的“试用档”标签同一份分类），点击即筛选；都为 0 时不显示 -->
          <span
            v-if="planTrialCounts.pro + planTrialCounts.ultra > 0"
            v-tooltip="
              planInactive
                ? t('accounts.planInactive') +
                  t('common.clauseSep') +
                  t('accounts.planTrialCountHelpOff')
                : t('accounts.planTrialCountHelp')
            "
            class="inline-flex items-baseline gap-1 font-mono text-xs text-orange-300"
            tabindex="0"
            data-testid="accounts-trial-count"
          >
            <button
              type="button"
              class="hover:underline"
              data-testid="accounts-trial-count-pro"
              @click="viewTrialPlan('Pro')"
            >
              {{ tf('accounts.planTrialCountPro', { count: planTrialCounts.pro }) }}
            </button>
            <span class="text-gray-500">·</span>
            <button
              type="button"
              class="hover:underline"
              data-testid="accounts-trial-count-ultra"
              @click="viewTrialPlan('Ultra')"
            >
              {{ tf('accounts.planTrialCountUltra', { count: planTrialCounts.ultra }) }}
            </button>
            <span v-if="planInactive" class="text-gray-500"
              >({{ t('accounts.planInactiveShort') }})</span
            >
          </span>
        </div>
        <div class="flex flex-wrap items-center gap-2">
          <button
            class="btn btn-success"
            type="button"
            :disabled="busy || disabledAccounts.length === 0"
            @click="enableAll"
          >
            <UiIcon name="play" :size="14" />
            {{ t('accounts.enableAll') }}
            <span class="seg-count">{{ disabledAccounts.length }}</span>
          </button>
          <button class="btn btn-primary" type="button" :disabled="busy" @click="openVerifyDialog">
            <UiIcon name="verify" :size="14" />
            {{ t('accounts.verifyAll') }}
          </button>
          <span class="mx-1 hidden h-5 w-px bg-[#30363d] sm:block"></span>
          <button
            class="btn"
            type="button"
            :disabled="busy"
            :aria-busy="pendingAction === 'chrome-discover'"
            @click="openChromeImport"
          >
            <UiIcon name="accounts" :size="14" />
            {{ t('accounts.importChrome') }}
          </button>
          <button class="btn" type="button" :disabled="busy" @click="openBrowserLogin">
            <UiIcon name="login" :size="14" />
            {{ t('accounts.browserLogin') }}
          </button>
        </div>
      </div>

      <p class="-mt-2 text-xs text-gray-500">{{ t('accounts.autoImportHint') }}</p>
      <OnboardingPanel :disabled-count="stateCounts.disabled" />
      <StudioKeysPanel ref="studioKeys" @notice="(message, tone) => emit('notice', message, tone)" />

      <!-- 403 无权限账户：只列普通 403（多半未同意 Google 政策，重新获取认证文件上传后自动清除）；需要验证账号的账户见下面的汇总块 -->
      <div
        v-if="permissionDeniedListed.length > 0"
        class="rounded-lg border border-red-500/30 bg-red-500/5 p-3 text-sm"
      >
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div class="flex min-w-0 flex-wrap items-baseline gap-x-2 gap-y-1">
            <span
              v-tooltip="
                tf('accounts.permissionDeniedHelp', { hours: PERMISSION_DENIED_STALE_HOURS })
              "
              class="font-bold text-red-300"
              tabindex="0"
            >
              {{ t('accounts.permissionDeniedTitle') }}
            </span>
            <span class="text-gray-300">{{
              t(
                permissionDeniedHasPlan
                  ? 'accounts.permissionDeniedHintPlan'
                  : 'accounts.permissionDeniedHint',
              )
            }}</span>
            <span class="font-mono text-red-300">
              {{ tf('accounts.permissionDeniedCount', { count: permissionDeniedListed.length }) }}
            </span>
            <span
              v-if="permissionDeniedStaleCount > 0"
              v-tooltip="
                tf('accounts.permissionDeniedStaleHelp', { hours: PERMISSION_DENIED_STALE_HOURS })
              "
              class="text-gray-400"
              tabindex="0"
            >
              {{ tf('accounts.permissionDeniedStaleCount', { count: permissionDeniedStaleCount }) }}
            </span>
          </div>
          <div class="flex flex-wrap gap-2">
            <button
              class="btn btn-sm"
              type="button"
              @click="copyEmails(permissionDeniedListed.map((account) => account.label))"
            >
              {{ t('accounts.copyAllEmails') }}
            </button>
            <button class="btn btn-sm" type="button" @click="downloadPermissionDenied">
              {{ t('accounts.permissionDeniedDownload') }}
            </button>
            <button
              class="btn btn-sm btn-danger"
              type="button"
              :disabled="clearBusy() || permissionDeniedDeleting"
              :aria-busy="permissionDeniedClearing"
              @click="clearPermissionDenied"
            >
              {{ t('accounts.permissionDeniedClear') }}
            </button>
            <button
              v-tooltip="
                t('accounts.permissionDeniedDeleteHelp') +
                t('accounts.permissionDeniedDeleteStaleHelp') +
                t('accounts.permissionDeniedDeletePlanHelp')
              "
              class="btn btn-sm btn-danger"
              type="button"
              :disabled="
                busy ||
                permissionDeniedDeleting ||
                clearBusy() ||
                permissionDeniedListed.length ===
                  permissionDeniedStaleCount + permissionDeniedPlanOnlyCount
              "
              :aria-busy="permissionDeniedDeleting"
              @click="deletePermissionDenied"
            >
              {{
                permissionDeniedDeleting
                  ? tf('accounts.progress', {
                      action: t('common.delete'),
                      done: bulk.done,
                      total: bulk.total,
                    })
                  : t('accounts.permissionDeniedDelete')
              }}
            </button>
          </div>
        </div>
        <div class="mt-2 overflow-x-auto">
          <table class="w-full text-xs">
            <thead>
              <tr class="text-left text-gray-500">
                <th class="py-1 pr-3 font-normal">{{ t('accounts.permissionDeniedEmail') }}</th>
                <th class="py-1 pr-3 font-normal">{{ t('accounts.permissionDeniedModels') }}</th>
                <th class="py-1 pr-3 font-normal">{{ t('accounts.permissionDeniedLast') }}</th>
                <th class="py-1 text-right font-normal">
                  {{ t('accounts.permissionDeniedTimes') }}
                </th>
                <th class="py-1 pl-3 text-right font-normal">{{ t('accounts.actions') }}</th>
              </tr>
            </thead>
            <tbody>
              <tr
                v-for="account in visiblePermissionDenied"
                :key="account.id"
                class="border-t border-[#30363d]"
                :class="{ 'opacity-60': permissionDeniedStaleView(account) }"
              >
                <td class="py-1 pr-3 font-mono text-gray-200">{{ account.label }}</td>
                <td class="max-w-md py-1 pr-3">
                  <div class="flex min-w-0 items-center gap-1">
                    <span
                      v-if="permissionDeniedPlan(account)"
                      v-tooltip="
                        tf(
                          planInactive
                            ? 'accounts.planDeniedTagHelpOff'
                            : 'accounts.planDeniedTagHelp',
                          {
                            hours: PERMISSION_DENIED_STALE_HOURS,
                          },
                        )
                      "
                      class="shrink-0 rounded bg-orange-500/15 px-1 text-orange-300"
                      tabindex="0"
                      data-testid="permission-denied-plan-tag"
                      >{{ t('accounts.planDeniedTag') }}</span
                    >
                    <div
                      class="cell-truncate text-gray-300"
                      :title="permissionDeniedDetail(account)"
                    >
                      {{ permissionDeniedModels(account) }}
                    </div>
                  </div>
                  <div
                    v-if="latestRequestText(account) !== ''"
                    class="cell-truncate text-[11px] text-gray-500"
                    :title="latestRequestText(account)"
                  >
                    {{ latestRequestText(account) }}
                  </div>
                </td>
                <td class="whitespace-nowrap py-1 pr-3 font-mono text-gray-300">
                  {{ formatDateTime(account.last_at) }}
                  <span
                    v-if="permissionDeniedStaleView(account)"
                    v-tooltip="
                      tf('accounts.permissionDeniedStaleHelp', {
                        hours: PERMISSION_DENIED_STALE_HOURS,
                      })
                    "
                    class="ml-1 rounded bg-gray-500/20 px-1 font-sans text-gray-400"
                    tabindex="0"
                  >
                    {{
                      tf('accounts.permissionDeniedStale', {
                        days: permissionDeniedStaleView(account)?.staleDays ?? 0,
                      })
                    }}
                  </span>
                </td>
                <td class="py-1 text-right font-mono text-red-300">{{ account.count }}</td>
                <td class="whitespace-nowrap py-1 pl-3 text-right">
                  <button
                    v-if="permissionDeniedPlan(account)"
                    v-tooltip="t('accounts.planClearHelp')"
                    class="btn btn-sm mr-1"
                    type="button"
                    :disabled="planClearing !== '' || permissionDeniedDeleting"
                    :aria-busy="planClearing === account.id"
                    data-testid="permission-denied-plan-clear"
                    @click="clearPlanLimitsOf(account)"
                  >
                    {{ t('accounts.planClear') }}
                  </button>
                  <button
                    class="btn btn-sm"
                    type="button"
                    :title="t('accounts.permissionDeniedClearRowHelp')"
                    :disabled="clearBusy() || permissionDeniedDeleting"
                    :aria-busy="permissionDeniedRowClearing === account.id"
                    @click="clearPermissionDeniedAccount(account)"
                  >
                    {{ t('accounts.permissionDeniedClearRow') }}
                  </button>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
        <button
          v-if="permissionDeniedListed.length > PERMISSION_DENIED_COLLAPSED"
          class="mt-2 text-xs text-blue-400 hover:underline"
          type="button"
          @click="showAllPermissionDenied = !showAllPermissionDenied"
        >
          {{
            showAllPermissionDenied
              ? t('accounts.cooldownShowLess')
              : tf('accounts.permissionDeniedShowAll', { count: permissionDeniedListed.length })
          }}
        </button>
      </div>

      <!-- 需要验证账号汇总块：与“出问题（403）→ 需要验证账号”同一口径，整户暂停调度中、不列入 403 卡片与模型冷却，只给个数与操作 -->
      <div
        v-if="verifyRequiredAccounts.length > 0"
        class="flex flex-wrap items-center gap-x-2 gap-y-1 rounded-lg border border-amber-500/30 bg-amber-500/5 px-3 py-2 text-xs"
      >
        <span
          v-tooltip="t('accounts.verifyRequiredHelp')"
          class="font-bold text-amber-200"
          tabindex="0"
        >
          {{ tf('accounts.verifyRequiredTitle', { count: verifyRequiredAccounts.length }) }}
        </span>
        <span class="min-w-0 text-gray-300">{{ verifyRequiredStateText }}</span>
        <span class="min-w-0 text-gray-300">{{ t('accounts.verifyRequiredAdvice') }}</span>
        <div class="flex flex-wrap gap-2">
          <button
            class="btn btn-sm"
            type="button"
            @click="copyEmails(verifyRequiredAccounts.map((account) => account.label))"
          >
            {{ t('accounts.copyEmails') }}
          </button>
          <button class="btn btn-sm" type="button" @click="downloadVerifyRequired">
            {{ t('accounts.permissionDeniedDownload') }}
          </button>
          <button class="btn btn-sm" type="button" @click="viewVerifyRequired">
            {{ t('accounts.verifyRequiredView') }}
          </button>
          <button
            class="btn btn-sm btn-danger"
            type="button"
            :disabled="clearBusy() || permissionDeniedDeleting"
            :aria-busy="verifyRequiredClearing"
            @click="liftVerifyRequired"
          >
            {{ t('accounts.verifyRequiredLift') }}
          </button>
        </div>
      </div>

      <!-- 403 单个模型需要验证：只在一个模型上要求验证账号、只暂停这个模型（最长 30 天），账户其他模型照常调度；与“出问题（403）→
           403 单个模型需要验证”同一口径。逐个列出模型、最近一次与次数，可验证或清除记录 -->
      <div
        v-if="verifyModelAccounts.length > 0"
        class="rounded-lg border border-yellow-500/30 bg-yellow-500/5 p-3 text-sm"
        data-testid="verify-model-block"
      >
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div class="flex min-w-0 flex-wrap items-baseline gap-x-2 gap-y-1">
            <span
              v-tooltip="t('accounts.verifyModelHelp')"
              class="font-bold text-yellow-200"
              tabindex="0"
            >
              {{ tf('accounts.verifyModelTitle', { count: verifyModelAccounts.length }) }}
            </span>
            <span class="min-w-0 text-xs text-gray-300" data-testid="verify-model-state">
              {{ verifyModelStateText }}
            </span>
            <span class="min-w-0 text-xs text-gray-300">{{ t('accounts.verifyModelHint') }}</span>
          </div>
          <div class="flex flex-wrap gap-2">
            <button
              class="btn btn-sm"
              type="button"
              @click="copyEmails(verifyModelAccounts.map((row) => row.label))"
            >
              {{ t('accounts.copyEmails') }}
            </button>
            <button class="btn btn-sm" type="button" @click="downloadVerifyModel">
              {{ t('accounts.permissionDeniedDownload') }}
            </button>
            <button class="btn btn-sm" type="button" @click="viewVerifyModel">
              {{ t('accounts.verifyRequiredView') }}
            </button>
          </div>
        </div>
        <div class="mt-2 overflow-x-auto">
          <table class="w-full text-left text-xs">
            <thead class="text-gray-500">
              <tr>
                <th class="py-1 pr-3 font-normal">{{ t('accounts.permissionDeniedEmail') }}</th>
                <th class="py-1 pr-3 font-normal">{{ t('accounts.verifyModelColumn') }}</th>
                <th class="py-1 pr-3 font-normal">{{ t('accounts.verifyModelPauseColumn') }}</th>
                <th class="py-1 pr-3 font-normal">{{ t('accounts.permissionDeniedLast') }}</th>
                <th class="py-1 text-right font-normal">
                  {{ t('accounts.permissionDeniedTimes') }}
                </th>
                <th class="py-1 pl-3 text-right font-normal">{{ t('accounts.actions') }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="row in visibleVerifyModel" :key="row.id" class="border-t border-[#30363d]">
                <td class="py-1 pr-3 font-mono text-gray-200">{{ row.label }}</td>
                <td class="max-w-md py-1 pr-3">
                  <div
                    class="cell-truncate font-mono text-yellow-200"
                    :title="row.models.join(', ')"
                  >
                    {{ row.models.join(', ') }}
                  </div>
                </td>
                <td
                  class="whitespace-nowrap py-1 pr-3"
                  :class="row.pausedUntil > 0 ? 'text-yellow-300' : 'text-gray-400'"
                  :title="row.pausedUntil > 0 ? undefined : t('accounts.verifyModelPauseExpiredHelp')"
                  data-testid="verify-model-pause"
                >
                  {{
                    row.pausedUntil > 0
                      ? tf('accounts.verifyModelPaused', {
                          time: formatShortTime(new Date(row.pausedUntil).toISOString()),
                        })
                      : t('accounts.verifyModelPauseExpired')
                  }}
                </td>
                <td class="whitespace-nowrap py-1 pr-3 font-mono text-gray-300">
                  {{
                    row.lastAt === ''
                      ? t('accounts.verifyModelNoRecord')
                      : formatDateTime(row.lastAt)
                  }}
                </td>
                <td class="py-1 text-right font-mono text-yellow-300">
                  {{ row.count > 0 ? row.count : '—' }}
                </td>
                <td class="whitespace-nowrap py-1 pl-3 text-right">
                  <button
                    v-if="row.account"
                    class="btn btn-sm"
                    type="button"
                    :title="t('accounts.verifyModelVerifyHelp')"
                    :disabled="busy"
                    @click="row.account && runAccountAction(row.account, 'verify')"
                  >
                    {{ t('common.verify') }}
                  </button>
                  <button
                    class="btn btn-sm ml-1"
                    type="button"
                    :title="t('accounts.verifyModelClearRowHelp')"
                    :disabled="clearBusy() || permissionDeniedDeleting"
                    :aria-busy="permissionDeniedRowClearing === row.id"
                    @click="clearVerifyModelAccount(row)"
                  >
                    {{ t('accounts.permissionDeniedClearRow') }}
                  </button>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
        <button
          v-if="verifyModelAccounts.length > PERMISSION_DENIED_COLLAPSED"
          class="mt-2 text-xs text-blue-400 hover:underline"
          type="button"
          @click="showAllVerifyModel = !showAllVerifyModel"
        >
          {{
            showAllVerifyModel
              ? t('accounts.cooldownShowLess')
              : tf('accounts.permissionDeniedShowAll', { count: verifyModelAccounts.length })
          }}
        </button>
      </div>

      <!-- 组织已停用 AI Studio 的账户：Google Workspace 账号所属组织关闭了 AI Studio，已停止调度；24 小时复查、认证文件更新或恢复调度后解除。
           服务受限、年龄或资格不符、Workspace 未开放的账户同样列在这里，“原因”一栏区分 -->
      <div
        v-if="orgDisabled.length > 0"
        class="rounded-lg border border-orange-500/30 bg-orange-500/5 p-3 text-sm"
      >
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div class="flex min-w-0 flex-wrap items-baseline gap-x-2 gap-y-1">
            <span
              v-tooltip="t('accounts.orgDisabledHelp')"
              class="font-bold text-orange-300"
              tabindex="0"
            >
              {{ t('accounts.orgDisabledTitle') }}
            </span>
            <span class="text-gray-300">{{ t('accounts.orgDisabledHint') }}</span>
            <span class="font-mono text-orange-300">
              {{ tf('accounts.permissionDeniedCount', { count: orgDisabled.length }) }}
            </span>
          </div>
          <div class="flex flex-wrap gap-2">
            <button
              class="btn btn-sm"
              type="button"
              @click="copyEmails(orgDisabled.map((account) => account.label))"
            >
              {{ t('accounts.copyAllEmails') }}
            </button>
            <button class="btn btn-sm" type="button" @click="downloadOrgDisabled">
              {{ t('accounts.permissionDeniedDownload') }}
            </button>
            <button
              class="btn btn-sm"
              type="button"
              :disabled="orgDisabledClearing || orgDisabledDeleting"
              :aria-busy="orgDisabledClearing"
              @click="clearOrgDisabled"
            >
              {{ t('accounts.orgDisabledClear') }}
            </button>
            <button
              v-tooltip="t('accounts.permissionDeniedDeleteHelp')"
              class="btn btn-sm btn-danger"
              type="button"
              :disabled="
                busy ||
                orgDisabledDeleting ||
                permissionDeniedDeleting ||
                orgDisabledClearing ||
                orgDisabled.length === 0
              "
              :aria-busy="orgDisabledDeleting"
              @click="deleteOrgDisabled"
            >
              {{
                orgDisabledDeleting
                  ? tf('accounts.progress', {
                      action: t('common.delete'),
                      done: bulk.done,
                      total: bulk.total,
                    })
                  : t('accounts.permissionDeniedDelete')
              }}
            </button>
          </div>
        </div>
        <div class="mt-2 overflow-x-auto">
          <table class="w-full text-xs">
            <thead>
              <tr class="text-left text-gray-500">
                <th class="py-1 pr-3 font-normal">{{ t('accounts.permissionDeniedEmail') }}</th>
                <th class="py-1 pr-3 font-normal">{{ t('accounts.orgDisabledReason') }}</th>
                <th class="py-1 pr-3 font-normal">{{ t('accounts.orgDisabledSource') }}</th>
                <th class="py-1 pr-3 font-normal">{{ t('accounts.permissionDeniedLast') }}</th>
                <th class="py-1 pr-3 font-normal">{{ t('accounts.orgDisabledNextCheck') }}</th>
                <th class="py-1 text-right font-normal">
                  {{ t('accounts.permissionDeniedTimes') }}
                </th>
              </tr>
            </thead>
            <tbody>
              <tr
                v-for="account in visibleOrgDisabled"
                :key="account.id"
                class="border-t border-[#30363d]"
              >
                <td class="py-1 pr-3 font-mono text-gray-200">{{ account.label }}</td>
                <td class="whitespace-nowrap py-1 pr-3 text-orange-300" :title="account.reason ?? ''">
                  {{ restrictionLabel(account.restriction) }}
                </td>
                <td class="max-w-md py-1 pr-3">
                  <div class="cell-truncate text-gray-300" :title="account.message ?? ''">
                    {{ orgDisabledSources(account) }}
                  </div>
                </td>
                <td class="whitespace-nowrap py-1 pr-3 font-mono text-gray-300">
                  {{ formatDateTime(account.last_at) }}
                </td>
                <td class="whitespace-nowrap py-1 pr-3 font-mono text-gray-300">
                  {{ formatDateTime(account.check_at) }}
                </td>
                <td class="py-1 text-right font-mono text-orange-300">{{ account.count }}</td>
              </tr>
            </tbody>
          </table>
        </div>
        <button
          v-if="orgDisabled.length > PERMISSION_DENIED_COLLAPSED"
          class="mt-2 text-xs text-blue-400 hover:underline"
          type="button"
          @click="showAllOrgDisabled = !showAllOrgDisabled"
        >
          {{
            showAllOrgDisabled
              ? t('accounts.cooldownShowLess')
              : tf('accounts.permissionDeniedShowAll', { count: orgDisabled.length })
          }}
        </button>
      </div>

      <!-- 需要重新登录记录（跨重启保留）：重启前浏览器停在登录页、仍不调度的账户，与停放的疑似（就绪，只在没有其他账户可用时才启动）；
           后台低速复核逐个确认，这里可以按范围与种类一键解除（先取个数再确认） -->
      <div
        v-if="authRecords && authRecords.login + authRecords.parked > 0"
        class="rounded-lg border border-slate-500/30 bg-slate-500/5 p-3 text-sm"
        data-testid="auth-records-block"
      >
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div class="flex min-w-0 flex-wrap items-baseline gap-x-2 gap-y-1">
            <span
              v-tooltip="t('accounts.authRecordsHelp')"
              class="font-bold text-slate-200"
              tabindex="0"
            >
              {{ t('accounts.authRecordsTitle') }}
            </span>
            <span class="text-gray-300">
              {{
                tf('accounts.authRecordsSummary', {
                  restored: authRecords.restored_login,
                  parked: parkedRecords,
                })
              }}
            </span>
            <span v-if="authRecords.login > authRecords.restored_login" class="text-gray-400">
              {{
                tf('accounts.authRecordsCurrent', {
                  count: authRecords.login - authRecords.restored_login,
                })
              }}
            </span>
            <!-- 本次运行内按接口证据等标为需要登录（状态仍是需要登录、不可调度），重启后才停放：不算在停放的疑似里 -->
            <span
              v-if="(authRecords.parked_auth_required ?? 0) > 0"
              v-tooltip="t('accounts.authRecordParkedHeldTitle')"
              class="text-gray-400"
              tabindex="0"
            >
              {{
                tf('accounts.authRecordsParkedHeld', {
                  count: authRecords.parked_auth_required ?? 0,
                })
              }}
            </span>
            <span v-tooltip="authReviewDetail" class="text-xs text-gray-400" tabindex="0">
              {{ authReviewText }}
            </span>
          </div>
          <div class="flex flex-wrap items-center gap-2">
            <UiSelect
              v-model="authClearScope"
              class="input min-w-[11rem] py-1 text-xs"
              :aria-label="t('accounts.authClearScope')"
              data-testid="auth-records-scope"
            >
              <option
                v-for="option in authClearScopeOptions"
                :key="option.value"
                :value="option.value"
              >
                {{ t(option.label) }}
              </option>
            </UiSelect>
            <label
              v-tooltip="t('accounts.authClearRestoredOnlyHelp')"
              class="flex items-center gap-1 text-xs text-gray-300"
            >
              <input
                v-model="authClearRestoredOnly"
                type="checkbox"
                data-testid="auth-records-restored-only"
              />
              {{ t('accounts.authClearRestoredOnly') }}
            </label>
            <UiSelect
              v-model="authClearKind"
              class="input min-w-[9rem] py-1 text-xs"
              :aria-label="t('accounts.authClearKind')"
              data-testid="auth-records-kind"
            >
              <option
                v-for="option in authClearKindOptions"
                :key="option.value"
                :value="option.value"
              >
                {{ t(option.label) }}
              </option>
            </UiSelect>
            <button
              v-tooltip="t('accounts.authRecordsClearHelp')"
              class="btn btn-sm"
              type="button"
              :disabled="authClearing"
              :aria-busy="authClearing"
              data-testid="auth-records-clear"
              @click="clearAuthRecords"
            >
              {{ t('accounts.authRecordsClear') }}
            </button>
            <button v-if="parkedCount > 0" class="btn btn-sm" type="button" @click="viewParked">
              {{ t('accounts.authRecordsViewParked') }}
            </button>
          </div>
        </div>
      </div>

      <!-- 模型冷却概况：按模型统计冷却中的账号与恢复倒计时 -->
      <div v-if="cooldownSummary.entries > 0" class="rounded-lg border border-yellow-500/30 bg-yellow-500/5 p-3 text-sm">
        <div class="flex flex-wrap items-baseline gap-x-4 gap-y-1">
          <span class="font-bold text-yellow-300">{{ t('accounts.cooldownTitle') }}</span>
          <span
            v-if="cooldownSummary.verifyExcluded > 0"
            v-tooltip="t('accounts.cooldownVerifyExcludedHelp')"
            class="text-xs text-gray-400"
            tabindex="0"
          >
            {{
              cooldownVerifyOther > 0
                ? tf('accounts.cooldownVerifyExcludedOther', {
                    count: cooldownSummary.verifyExcluded,
                    other: cooldownVerifyOther,
                  })
                : tf('accounts.cooldownVerifyExcluded', { count: cooldownSummary.verifyExcluded })
            }}
          </span>
          <span
            v-if="cooldownSummary.verifyModelExcluded > 0"
            v-tooltip="t('accounts.cooldownVerifyModelExcludedHelp')"
            class="text-xs text-gray-400"
            tabindex="0"
          >
            {{
              tf('accounts.cooldownVerifyModelExcluded', {
                count: cooldownSummary.verifyModelExcluded,
              })
            }}
          </span>
          <span class="text-gray-300">
            {{ tf('accounts.cooldownSummary', { accounts: cooldownSummary.accounts, entries: cooldownSummary.entries }) }}
          </span>
          <span class="font-mono text-xs text-gray-400">
            {{
              tf('accounts.cooldownEarliestAll', {
                time: formatRemaining(cooldownSummary.earliest),
                clock: formatClock(cooldownSummary.earliest),
              })
            }}
          </span>
          <span class="font-mono text-xs text-gray-400">
            {{
              tf('accounts.cooldownLatestAll', {
                time: formatRemaining(cooldownSummary.latest),
                clock: formatClock(cooldownSummary.latest),
              })
            }}
          </span>
        </div>
        <div class="mt-2 overflow-x-auto">
          <table class="w-full text-xs">
            <thead>
              <tr class="text-left text-gray-500">
                <th class="py-1 pr-3 font-normal">{{ t('accounts.cooldownModel') }}</th>
                <th class="py-1 pr-3 text-right font-normal">{{ t('accounts.cooldownAccounts') }}</th>
                <th class="py-1 pr-3 font-normal">{{ t('accounts.cooldownFirst') }}</th>
                <th class="py-1 pr-3 font-normal">{{ t('accounts.cooldownLast') }}</th>
                <th class="py-1 font-normal">{{ t('accounts.cooldownReason') }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="group in visibleCooldownGroups" :key="group.key" class="border-t border-[#30363d]">
                <td class="py-1 pr-3 text-gray-200">
                  {{ group.model }}
                  <span class="text-gray-500">· {{ t(channelLabelKey(group.channel)) }}</span>
                </td>
                <td class="py-1 pr-3 text-right font-mono text-yellow-300">{{ group.accounts }}</td>
                <td class="py-1 pr-3 font-mono text-gray-300">
                  {{ formatRemaining(group.earliest) }}
                  <span class="text-gray-500">({{ formatClock(group.earliest) }})</span>
                </td>
                <td class="py-1 pr-3 font-mono text-gray-300">
                  {{ formatRemaining(group.latest) }}
                  <span class="text-gray-500">({{ formatClock(group.latest) }})</span>
                </td>
                <td class="max-w-xs py-1">
                  <div class="cell-truncate text-gray-400" :title="group.reason">{{ group.reason || '—' }}</div>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
        <button
          v-if="cooldownSummary.groups.length > 6"
          class="mt-2 text-xs text-blue-400 hover:underline"
          type="button"
          @click="showAllCooldowns = !showAllCooldowns"
        >
          {{
            showAllCooldowns
              ? t('accounts.cooldownShowLess')
              : tf('accounts.cooldownShowAll', { count: cooldownSummary.groups.length })
          }}
        </button>
      </div>

      <!-- 批量进度 -->
      <div v-if="bulkPanelOpen" class="panel p-3">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div class="flex flex-wrap items-center gap-3 text-sm">
            <strong class="text-gray-200">
              {{ tf('accounts.progress', { action: bulkLabel, done: bulk.done, total: bulk.total }) }}
            </strong>
            <template v-if="bulk.action === 'verify'">
              <span class="text-xs text-green-400">
                {{ tf('accounts.progressValid', { count: bulk.succeeded }) }}
              </span>
              <span class="text-xs" :class="bulkExpired > 0 ? 'text-yellow-400' : 'text-gray-500'">
                {{ tf('accounts.progressInvalid', { count: bulkExpired }) }}
              </span>
              <span v-if="bulkOrgDisabled > 0" class="text-xs text-yellow-400">
                {{ tf('accounts.progressOrgDisabled', { count: bulkOrgDisabled }) }}
              </span>
              <span v-if="bulk.skipped.length > 0" class="text-xs text-gray-400">
                {{ tf('accounts.progressSkippedPaused', { count: bulk.skipped.length }) }}
              </span>
              <span class="text-xs" :class="bulk.failures.length > 0 ? 'text-red-400' : 'text-gray-500'">
                {{ tf('accounts.progressErrored', { count: bulk.failures.length }) }}
              </span>
            </template>
            <template v-else>
              <span class="text-xs text-green-400">
                {{ tf('accounts.progressSucceeded', { count: bulk.succeeded }) }}
              </span>
              <span class="text-xs" :class="bulk.failures.length > 0 ? 'text-red-400' : 'text-gray-500'">
                {{ tf('accounts.progressFailed', { count: bulk.failures.length }) }}
              </span>
            </template>
            <span v-if="!bulk.running" class="text-xs text-gray-500">
              {{ bulk.cancelled ? t('accounts.progressStopped') : t('accounts.progressDone') }}
            </span>
          </div>
          <div class="flex gap-2">
            <button
              v-if="bulk.running"
              class="btn btn-sm btn-danger"
              type="button"
              :disabled="bulk.cancelled"
              :aria-busy="bulk.cancelled"
              @click="stopBulk"
            >
              {{ t('accounts.progressStop') }}
            </button>
            <button
              v-else
              class="btn btn-sm btn-ghost"
              type="button"
              :aria-label="t('common.close')"
              @click="closeBulkPanel"
            >
              <UiIcon name="close" :size="14" />
            </button>
          </div>
        </div>
        <div class="progress-track mt-2">
          <div
            class="progress-bar"
            :class="bulk.failures.length > 0 || bulk.invalid.length > 0 ? 'bg-yellow-500' : ''"
            :style="{ width: `${bulkPercent}%` }"
          ></div>
        </div>
        <p v-if="bulk.active.length > 0" class="cell-truncate mt-2 font-mono text-xs text-gray-500">
          {{ tf('accounts.progressActive', { names: bulk.active.join(', ') }) }}
        </p>
        <details v-if="bulk.invalid.length > 0" class="mt-2 text-xs">
          <summary class="cursor-pointer text-yellow-400">
            {{ tf(bulkInvalidListKey, { count: bulk.invalid.length }) }}
            <button
              class="btn btn-sm ml-2"
              type="button"
              @click.prevent="copyEmails(bulk.invalid.map((entry) => entry.label))"
            >
              {{ t('accounts.copyEmails') }}
            </button>
          </summary>
          <ul class="mt-2 max-h-48 space-y-1 overflow-auto">
            <li v-for="entry in bulk.invalid" :key="entry.id" class="flex gap-2">
              <span class="shrink-0 font-mono text-gray-300">{{ entry.label }}</span>
              <span class="min-w-0 break-words text-yellow-300">{{ entry.message }}</span>
            </li>
          </ul>
        </details>
        <details v-if="bulk.skipped.length > 0" class="mt-2 text-xs">
          <summary class="cursor-pointer text-gray-400">
            {{ tf('accounts.progressSkippedPausedList', { count: bulk.skipped.length }) }}
            <button
              class="btn btn-sm ml-2"
              type="button"
              @click.prevent="copyEmails(bulk.skipped.map((entry) => entry.label))"
            >
              {{ t('accounts.copyEmails') }}
            </button>
          </summary>
          <ul class="mt-2 max-h-48 space-y-1 overflow-auto">
            <li v-for="entry in bulk.skipped" :key="entry.id" class="flex gap-2">
              <span class="shrink-0 font-mono text-gray-300">{{ entry.label }}</span>
              <span class="min-w-0 break-words text-gray-400">{{ entry.message }}</span>
            </li>
          </ul>
        </details>
        <details v-if="bulk.failures.length > 0" class="mt-2 text-xs">
          <summary class="cursor-pointer text-red-400">
            {{ tf('accounts.progressFailures', { count: bulk.failures.length }) }}
            <button
              class="btn btn-sm ml-2"
              type="button"
              @click.prevent="copyEmails(bulk.failures.map((failure) => failure.label))"
            >
              {{ t('accounts.copyEmails') }}
            </button>
          </summary>
          <ul class="mt-2 max-h-48 space-y-1 overflow-auto">
            <li v-for="failure in bulk.failures" :key="failure.id" class="flex gap-2">
              <span class="shrink-0 font-mono text-gray-300">{{ failure.label }}</span>
              <span class="min-w-0 break-words text-red-300">{{ failure.message }}</span>
            </li>
          </ul>
        </details>
      </div>

      <!-- 状态筛选、搜索、下拉筛选与排序（需要验证账号汇总块的“在账户列表查看”滚动到这里）。三行：状态胶囊；
           搜索、排序、重置与资料入口（靠右，放不下时另起一行，搜索框至少 20rem）；五个筛选下拉（手机两列等宽、字号小一号；
           平板以上按当前选项的文字定宽（field-sizing，不支持的浏览器按最长选项），1280 宽起排成一行、放不下再换行，计数不截断）。
           各筛选的含义与默认值不变 -->
      <div ref="accountListAnchor" class="scroll-mt-4 space-y-2" data-testid="accounts-filter-bar">
        <div class="flex flex-wrap items-center gap-2">
          <div class="seg">
            <button
              class="seg-item"
              :class="{ active: stateFilter === 'all' }"
              type="button"
              @click="stateFilter = 'all'"
            >
              {{ t('accounts.filterAll') }}
              <span class="seg-count">{{ accounts.length }}</span>
            </button>
            <button
              v-for="state in visibleFilterStates"
              :key="state"
              class="seg-item"
              :class="{ active: stateFilter === state }"
              type="button"
              @click="stateFilter = state"
            >
              <span class="dot" :class="stateDotClass[state]"></span>
              {{ t(stateKeys[state]) }}
              <span class="seg-count">{{ stateCounts[state] }}</span>
            </button>
            <button
              v-tooltip="tf('accounts.problemHelp', { hours: PERMISSION_DENIED_STALE_HOURS })"
              class="seg-item"
              :class="{ active: stateFilter === 'problem' }"
              type="button"
              @click="stateFilter = 'problem'"
            >
              <span class="dot bg-red-500"></span>
              {{ t('accounts.filterProblem') }}
              <span class="seg-count">{{ problemReasons.size }}</span>
            </button>
            <!-- 停放的疑似：只在有这样的账户或正在按它筛选时显示 -->
            <button
              v-if="parkedCount > 0 || stateFilter === 'parked'"
              v-tooltip="t('accounts.filterParkedHelp')"
              class="seg-item"
              :class="{ active: stateFilter === 'parked' }"
              type="button"
              data-testid="accounts-filter-parked"
              @click="stateFilter = 'parked'"
            >
              <span class="dot bg-slate-400"></span>
              {{ t('accounts.filterParked') }}
              <span class="seg-count">{{ parkedCount }}</span>
            </button>
          </div>
        </div>
        <div class="flex flex-wrap items-center gap-2">
          <input
            v-model="query"
            class="input min-w-48 flex-[1_1_20rem] sm:max-w-xl"
            type="search"
            :placeholder="t('accounts.search')"
            :aria-label="t('accounts.search')"
          />
          <select
            v-model="sortKey"
            class="input field-sizing-content min-w-[9.5rem] shrink-0"
            :aria-label="t('accounts.sortDefault')"
          >
            <option v-for="option in sortOptions" :key="option.value" :value="option.value">
              {{ t(option.label) }}
            </option>
          </select>
          <button
            v-if="filtersActive"
            class="btn shrink-0"
            type="button"
            data-testid="accounts-reset-filters"
            @click="resetFilters"
          >
            {{ t('accounts.resetFilters') }}
          </button>
          <!-- 资料与家庭组的入口：v-if / v-else-if 链之后另起“家庭组：N 组要处理 ›”，三个按钮一起靠右 -->
          <div
            v-if="
              profilesFailed ||
              familiesFailed ||
              missingProfiles > 0 ||
              familyAttention.red + familyAttention.yellow > 0
            "
            class="ml-auto flex shrink-0 flex-wrap gap-2"
          >
            <button
              v-if="profilesFailed || familiesFailed"
              v-tooltip="tf('accounts.vaultFileErrorHelp', { message: vaultFailText })"
              class="btn shrink-0 border-red-500/50 bg-red-500/10 text-red-300"
              type="button"
              data-testid="accounts-vault-error"
              @click="openVaultView({ sub: 'profiles' })"
            >
              <UiIcon name="warning" :size="12" />
              {{ t('accounts.vaultFileError') }} ›
            </button>
            <button
              v-else-if="missingProfiles > 0"
              v-tooltip="t('accounts.vaultMissingHelp')"
              class="btn shrink-0 border-amber-500/50 bg-amber-500/10 text-amber-300 hover:text-amber-200"
              type="button"
              data-testid="accounts-vault-missing"
              @click="openVaultView({ sub: 'profiles', filter: 'missing' })"
            >
              <UiIcon name="warning" :size="12" />
              {{ tf('accounts.vaultMissing', { count: missingProfiles }) }} ›
            </button>
            <button
              v-if="familyAttention.red + familyAttention.yellow > 0"
              v-tooltip="t('accounts.familyAttentionHelp')"
              class="btn shrink-0"
              :class="
                familyAttention.red > 0
                  ? 'border-red-500/50 bg-red-500/10 text-red-300'
                  : 'border-amber-500/50 bg-amber-500/10 text-amber-300 hover:text-amber-200'
              "
              type="button"
              :aria-pressed="familyFilter === 'expiry:attention'"
              data-testid="accounts-family-attention"
              @click="familyFilter = 'expiry:attention'"
            >
              <UiIcon name="users" :size="12" />
              {{
                tf('accounts.familyAttention', {
                  count: familyAttention.red + familyAttention.yellow,
                })
              }}
              ›
            </button>
          </div>
        </div>
        <!-- 字号写在容器上：控件的 font: inherit（style.css 未分层的基础规则）会盖过直接写在控件上的字号工具类 -->
        <div
          class="grid grid-cols-2 gap-2 max-sm:text-xs sm:flex sm:flex-wrap sm:items-center"
          data-testid="accounts-filter-selects"
        >
          <select
            v-model="workerFilter"
            class="input w-full min-w-0 sm:w-auto sm:min-w-[9.5rem] sm:field-sizing-content"
            :aria-label="t('accounts.worker')"
          >
            <option v-for="option in workerFilterOptions" :key="option.value" :value="option.value">
              {{ t(option.label) }}
            </option>
          </select>
          <select
            v-model="tierFilter"
            v-tooltip="t('accounts.tierFilterPlanHelp')"
            class="input w-full min-w-0 sm:w-auto sm:min-w-[9.5rem] sm:field-sizing-content"
            :aria-label="t('accounts.benefitTier')"
            data-testid="accounts-tier-filter"
          >
            <option v-for="value in tierFilterShown" :key="value" :value="value">
              {{ tierFilterLabel(value) }} ({{ tierCounts[value] }})
            </option>
          </select>
          <select
            v-model="poolFilter"
            v-tooltip="t('accounts.poolFilterHelp')"
            class="input w-full min-w-0 sm:w-auto sm:min-w-[9.5rem] sm:field-sizing-content"
            :aria-label="t('accounts.poolFilter')"
            data-testid="accounts-pool-filter"
          >
            <option v-for="option in poolFilterOptions" :key="option.value" :value="option.value">
              {{ t(option.label) }} ({{ poolCounts[option.value] }})
            </option>
          </select>
          <FamilyFilterMenu
            v-model="familyFilter"
            grouped
            :counts="familyCounts.result"
            :group-counts="familyCounts.groups"
            :statuses="familyStatus"
            :categories="familyCategoryCounts"
            :unavailable="familiesFailed ? t('accounts.familyFilterUnavailable') : ''"
            trigger-class="input input-trigger w-full min-w-0 sm:w-auto sm:min-w-[9.5rem] sm:max-w-[20rem]"
          />
          <select
            v-model="vaultFilter"
            class="input w-full min-w-0 max-sm:col-span-2 sm:w-auto sm:min-w-[9.5rem] sm:field-sizing-content"
            :aria-label="t('accounts.vaultFilter')"
            data-testid="accounts-vault-filter"
          >
            <option v-for="option in vaultFilterOptions" :key="option.value" :value="option.value">
              {{ t(option.label) }}{{ profilesFailed ? '' : ` (${vaultCounts[option.value]})` }}
            </option>
            <option v-if="profilesFailed" disabled value="">
              {{ t('accounts.vaultFilterUnavailable') }}
            </option>
          </select>
        </div>
      </div>

      <!-- 出问题的账户：一键复制邮箱与原因 -->
      <div
        v-if="stateFilter === 'problem'"
        class="flex flex-wrap items-center gap-2 rounded-md border border-red-500/40 bg-red-500/10 px-3 py-2 text-xs"
      >
        <select
          v-model="problemKind"
          class="input py-1 text-xs"
          :aria-label="t('accounts.problemKind')"
        >
          <option value="all">
            {{ t('accounts.problemKindAll') }} ({{ problemReasons.size }})
          </option>
          <option v-for="option in problemKindOptions" :key="option.value" :value="option.value">
            {{ t(option.label) }} ({{ problemKindCounts[option.value] }})
          </option>
        </select>
        <strong class="text-red-300">{{
          tf('accounts.problemCount', { count: filtered.length })
        }}</strong>
        <span class="text-gray-400">{{
          tf('accounts.problemHelp', { hours: PERMISSION_DENIED_STALE_HOURS })
        }}</span>
        <span class="flex-1"></span>
        <button
          class="btn btn-sm"
          type="button"
          :disabled="filtered.length === 0"
          @click="copyProblems(true)"
        >
          {{ t('accounts.problemCopyWithReason') }}
        </button>
        <button
          class="btn btn-sm"
          type="button"
          :disabled="filtered.length === 0"
          @click="copyProblems(false)"
        >
          {{ t('accounts.copyEmails') }}
        </button>
      </div>

      <!-- 选择工具条 -->
      <div
        v-if="selected.size > 0"
        class="flex flex-wrap items-center gap-2 rounded-md border border-blue-500/40 bg-blue-500/10 px-3 py-2 text-xs"
      >
        <strong class="text-blue-300">{{ tf('accounts.selected', { count: selected.size }) }}</strong>
        <button
          v-if="selected.size < filtered.length"
          class="text-blue-400 hover:text-blue-300"
          type="button"
          @click="selectAllFiltered"
        >
          {{ tf('accounts.selectFiltered', { count: filtered.length }) }}
        </button>
        <span class="flex-1"></span>
        <button class="btn btn-sm" type="button" :disabled="busy" @click="bulkSelected('enable')">
          {{ t('common.enable') }}
        </button>
        <button class="btn btn-sm" type="button" :disabled="busy" @click="bulkSelected('disable')">
          {{ t('common.disable') }}
        </button>
        <button class="btn btn-sm" type="button" :disabled="busy" @click="openVerifyDialog">
          {{ t('common.verify') }}
        </button>
        <button class="btn btn-sm" type="button" :disabled="busy" @click="fetchSelectedStudioKeys">
          {{ tf('studioKey.fetchSelected', { count: selected.size }) }}
        </button>
        <button
          v-if="planClearSelected.length > 0"
          v-tooltip="t('accounts.planClearHelp')"
          class="btn btn-sm"
          type="button"
          :disabled="busy || planClearing !== ''"
          :aria-busy="planClearing === '*'"
          data-testid="accounts-plan-clear-selected"
          @click="clearSelectedPlanLimits"
        >
          {{ tf('accounts.planClearSelected', { count: planClearSelected.length }) }}
        </button>
        <button
          class="btn btn-sm btn-danger"
          type="button"
          :disabled="busy"
          @click="bulkSelected('delete')"
        >
          {{ t('common.delete') }}
        </button>
        <span class="inline-flex items-center gap-1.5">
          <label class="flex items-center gap-1 text-gray-300">
            <input v-model="copyIncludeNote" type="checkbox" data-testid="accounts-copy-note" />
            {{ t('vault.includeNote') }}
          </label>
          <button
            v-tooltip="selectedProfileEmails.length === 0 ? t('accounts.copyProfilesNone') : ''"
            class="btn btn-sm"
            type="button"
            :disabled="selectedProfileEmails.length === 0 || copyingProfiles || profilesFailed"
            :aria-busy="copyingProfiles"
            data-testid="accounts-copy-profiles"
            @click="copySelectedProfiles"
          >
            <UiIcon name="key" :size="12" />
            {{ tf('accounts.copyProfiles', { count: selectedProfileEmails.length }) }}
          </button>
        </span>
        <button
          class="btn btn-sm"
          type="button"
          @click="copyEmails(selectedAccounts.map((account) => account.label))"
        >
          {{ t('accounts.copyEmails') }}
        </button>
        <button class="btn btn-sm btn-ghost" type="button" @click="clearSelection">
          {{ t('accounts.clearSelection') }}
        </button>
      </div>

      <!-- 列表 -->
      <div v-if="error" class="rounded border border-red-500/40 bg-red-500/10 p-4 text-red-300">
        {{ error }}
      </div>
      <div v-else-if="loading" class="py-12 text-center text-gray-500">
        {{ t('common.loading') }}
      </div>
      <div v-else-if="accounts.length === 0" class="panel py-10 text-center text-gray-500">
        <p class="mb-2">{{ t('accounts.empty') }}</p>
        <p class="text-xs">{{ t('accounts.emptyHint') }}</p>
      </div>
      <div v-else class="panel">
        <div class="overflow-x-auto">
          <table class="data-table" :style="{ minWidth: `${tableMinWidth}px` }">
            <colgroup>
              <col class="w-10" />
              <col class="w-28" />
              <col :class="extraWorkerShown ? 'w-40' : 'w-24'" />
              <col />
              <col :class="poolTagShown ? 'w-32' : 'w-20'" />
              <col class="w-16" />
              <col class="w-44" />
              <col v-if="wideScreen" class="w-44" />
              <col class="w-[22rem]" />
            </colgroup>
            <thead>
              <tr>
                <th>
                  <input
                    type="checkbox"
                    :checked="pageAllSelected"
                    :aria-label="t('accounts.selectPage')"
                    @change="togglePageSelection"
                  />
                </th>
                <th>{{ t('accounts.state') }}</th>
                <th>{{ t('accounts.worker') }}</th>
                <th>{{ t('accounts.account') }}</th>
                <th>{{ t('accounts.benefitTier') }}</th>
                <th>{{ t('accounts.models') }}</th>
                <th>{{ t('accounts.proxy') }}</th>
                <th v-if="wideScreen">{{ t('accounts.region') }}</th>
                <th class="text-right">{{ t('accounts.actions') }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-if="filtered.length === 0">
                <td :colspan="columnCount" class="py-8 text-center text-gray-500">
                  {{ t('accounts.noMatch') }}
                </td>
              </tr>
              <template v-for="row in displayRows" :key="row.key">
                <!-- 分组标题行：组色条、主邮箱、名称、人数、在账户里的情况与状态汇总（按组内全部账户计） -->
                <tr
                  v-if="row.kind === 'head'"
                  class="family-head"
                  :class="famClass(row.group!.color)"
                  data-testid="family-head"
                  :data-group="row.group!.id"
                >
                  <td :colspan="columnCount">
                    <div class="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs">
                      <span class="flex min-w-0 items-center gap-1.5">
                        <span class="fam-dot h-2.5 w-2.5"></span>
                        <span class="text-[var(--fam-text)]"><UiIcon name="crown" :size="12" /></span>
                        <span class="cell-truncate font-mono font-semibold text-gray-100">{{
                          row.group!.primary
                        }}</span>
                        <span v-if="row.group!.name" class="truncate font-semibold text-[var(--fam-text)]">{{
                          row.group!.name
                        }}</span>
                        <span v-if="row.continued" class="text-gray-500">{{
                          t('accounts.familyContinued')
                        }}</span>
                      </span>
                      <FamilyTierTag
                        v-if="familyStatus.get(row.group!.id)"
                        :status="familyStatus.get(row.group!.id)!"
                      />
                      <FamilyExpiryBadge
                        v-if="familyStatus.get(row.group!.id)"
                        :status="familyStatus.get(row.group!.id)!"
                        :expires-on="row.group!.expires_on"
                      />
                      <span :class="groupSize(row.group!) > 6 ? 'text-amber-300' : 'text-gray-400'">{{
                        tf('family.people', { count: groupSize(row.group!) })
                      }}</span>
                      <span
                        v-if="groupSize(row.group!) > 6"
                        class="tag border-amber-500/50 font-sans text-amber-300"
                        >{{ t('family.overSix') }}</span
                      >
                      <span
                        v-tooltip="(groupStats.get(row.group!.id)?.missing ?? []).join('\n')"
                        class="text-gray-400"
                        :tabindex="(groupStats.get(row.group!.id)?.missing.length ?? 0) > 0 ? 0 : undefined"
                        >{{ groupHeadAccounts(row.group!) }}</span
                      >
                      <span class="flex flex-wrap items-center gap-2">
                        <span
                          v-for="entry in groupHeadStates(row.group!)"
                          :key="entry.state"
                          v-tooltip="t(stateKeys[entry.state])"
                          class="inline-flex items-center gap-1 font-mono text-gray-400"
                          ><span class="dot" :class="stateDotClass[entry.state]"></span
                          >{{ entry.count }}</span
                        >
                      </span>
                      <span class="ml-auto flex items-center gap-1">
                        <button class="btn btn-sm btn-ghost" type="button" @click="copyGroupEmails(row.group!)">
                          <UiIcon name="copy" :size="12" />
                          {{ t('family.copyAll') }}
                        </button>
                        <button
                          class="btn btn-sm btn-ghost"
                          type="button"
                          @click="openVaultView({ sub: 'profiles', family: row.group!.id })"
                        >
                          {{ t('accounts.familyViewProfiles') }} ›
                        </button>
                      </span>
                    </div>
                  </td>
                </tr>
                <tr v-else-if="row.kind === 'none'" class="family-head-none" data-testid="family-head-none">
                  <td :colspan="columnCount" class="text-xs text-gray-400">
                    {{ tf('accounts.familyNoneHead', { count: noneCount }) }}
                    <span v-if="row.continued" class="text-gray-500">{{
                      t('accounts.familyContinued')
                    }}</span>
                  </td>
                </tr>
                <template v-else>
              <tr
                v-for="account in [row.account!]"
                :key="account.id"
                :class="{ 'is-selected': isSelected(account), 'opacity-60': !account.enabled }"
                :data-account="account.id"
              >
                <td
                  :class="
                    decor(account)?.membership
                      ? ['fam-bar', famClass(decor(account)?.membership?.group.color)]
                      : ''
                  "
                >
                  <input
                    type="checkbox"
                    :checked="isSelected(account)"
                    :aria-label="account.label"
                    @change="toggleSelected(account)"
                  />
                </td>
                <td>
                  <span class="flex items-center gap-2 text-xs" :class="stateTextClass[account.state]">
                    <span class="dot" :class="stateDotClass[account.state]"></span>
                    {{ accountStateLabel(account) }}
                    <!-- 停放的疑似：冷启动与选号排在最后，只在没有其他账户可用时才启动（悬停看依据、来源、时间与下次复核）；
                         本次运行内按接口证据等标为需要登录的，状态仍是需要登录，写“重启后停放”；停用账户写“启用后停放” -->
                    <span
                      v-if="parkedNow(account)"
                      v-tooltip="authRecordTooltip(account)"
                      class="tag tag-parked shrink-0"
                      tabindex="0"
                      data-testid="account-parked"
                      >{{ t('accounts.authParked') }}</span
                    >
                    <span
                      v-else-if="parkedAfterRestart(account)"
                      v-tooltip="authRecordTooltip(account)"
                      class="shrink-0 text-[11px] text-gray-400"
                      tabindex="0"
                      data-testid="account-parked-after-restart"
                      >{{ t('accounts.authParkedAfterRestart') }}</span
                    >
                    <span
                      v-else-if="parkedWhenEnabled(account)"
                      v-tooltip="authRecordTooltip(account)"
                      class="shrink-0 text-[11px] text-gray-400"
                      tabindex="0"
                      data-testid="account-parked-when-enabled"
                      >{{ t('accounts.authParkedWhenEnabled') }}</span
                    >
                  </span>
                  <!-- 需要重新登录（浏览器停在登录页）：写明重启前已判定、来源与时间 -->
                  <span
                    v-if="account.auth_record?.kind === 'login'"
                    v-tooltip="authRecordTooltip(account)"
                    class="mt-0.5 block max-w-full overflow-hidden text-[11px] text-ellipsis whitespace-nowrap text-red-300"
                    tabindex="0"
                    data-testid="account-auth-record"
                    >{{ authRecordLine(account.auth_record) }}</span
                  >
                  <span
                    v-if="transitionText(account) !== ''"
                    v-tooltip="t('accounts.transitionHelp')"
                    class="mt-0.5 block text-[11px] text-yellow-400"
                    tabindex="0"
                    >{{ transitionText(account) }}</span
                  >
                  <span
                    v-if="deviceBoundBadge(account)"
                    v-tooltip="t('accounts.deviceBoundHelp')"
                    class="tag tag-device-bound mt-0.5 max-w-full overflow-hidden text-ellipsis"
                    tabindex="0"
                    >{{ t('accounts.deviceBound') }}</span
                  >
                </td>
                <td>
                  <span
                    class="flex items-center gap-2 text-xs"
                    :class="workerTextClass[workerState(account)]"
                  >
                    <span class="dot" :class="workerDotClass[workerState(account)]"></span>
                    <span class="whitespace-nowrap">{{
                      t(workerLabelKeys[workerState(account)])
                    }}</span>
                    <span
                      v-if="extraWorker(account)"
                      v-tooltip="t('accounts.extraWorkerHelp')"
                      class="tag tag-extra shrink-0"
                      tabindex="0"
                      data-testid="account-extra-worker"
                      >{{ t('accounts.extraWorker') }}</span
                    >
                  </span>
                </td>
                <td>
                  <div class="flex min-w-0 items-center gap-1.5">
                    <FamilyBadge
                      v-if="decor(account)?.membership"
                      :membership="decor(account)!.membership!"
                      :missing="groupStats.get(decor(account)!.membership!.group.id)?.missing.length"
                      :status="familyStatus.get(decor(account)!.membership!.group.id)"
                    />
                    <span
                      v-tooltip="emailTooltip(account)"
                      class="cell-truncate min-w-0 font-mono text-gray-200"
                      >{{ account.label }}</span
                    >
                    <span
                      v-if="filterResult.viaFamily.has(account.id)"
                      v-tooltip="familyMatchedText(account)"
                      class="shrink-0 text-gray-500"
                      tabindex="0"
                      :aria-label="familyMatchedText(account)"
                      data-testid="family-matched"
                      ><UiIcon name="link" :size="11"
                    /></span>
                    <SecretMenu
                      v-if="decor(account)?.profile"
                      :email="decor(account)!.email"
                      :label="account.label"
                      :profile="decor(account)!.profile!"
                      :membership="decor(account)!.membership"
                    />
                    <button
                      v-else-if="!profilesFailed && vaultData !== null"
                      v-tooltip="t('accounts.addProfile')"
                      class="key-ghost inline-flex h-5 w-5 shrink-0 items-center justify-center rounded text-gray-400 hover:bg-raised hover:text-amber-200"
                      type="button"
                      :aria-label="t('accounts.addProfile')"
                      data-testid="account-add-profile"
                      @click="openProfileEditor(decor(account)?.email ?? account.label, 'add')"
                    >
                      <UiIcon name="key" :size="13" />
                    </button>
                  </div>
                  <div
                    v-if="stateFilter === 'problem' && problemReasons.has(account.id)"
                    v-tooltip="problemReasons.get(account.id)"
                    class="cell-truncate text-[11px] text-red-400"
                  >
                    {{ problemReasons.get(account.id) }}
                  </div>
                  <div
                    v-else-if="account.message"
                    v-tooltip="account.message"
                    class="cell-truncate text-[11px]"
                    :class="account.state === 'proxy_paused' ? 'text-purple-300' : 'text-red-400'"
                  >
                    {{ account.message }}
                  </div>
                </td>
                <td class="cell-truncate text-xs text-gray-300">
                  <span
                    v-if="accountTier(account) === 'Ultra'"
                    v-tooltip="t('accounts.ultraCountHelp')"
                    class="tag tag-ultra"
                    >{{ t('pool.ultra') }}</span
                  >
                  <span
                    v-else-if="accountTier(account) === 'unknown'"
                    v-tooltip="t('accounts.tierUnknownHelp')"
                    class="text-gray-500"
                    >{{ t('accounts.tierUnknown') }}</span
                  >
                  <template v-else>
                    <span v-tooltip="planPaidTooltip(account)">{{ accountTier(account) }}</span>
                    <!-- 权益不是 Ultra 却属于 Ultra 号池（开启 ULTRA_INCLUDE_PRO 的 Pro 账户）：权益照常显示，另加号池标记 -->
                    <span
                      v-if="inUltraPool(account)"
                      v-tooltip="t('accounts.proInUltraHelp')"
                      class="tag tag-ultra"
                      tabindex="0"
                      >{{ t('accounts.poolUltraTag') }}</span
                    >
                  </template>
                  <!-- 试用档（与权益筛选、页头计数同一份分类）：权益旁加橙色“试用档”，悬停写明怎么认出来的、哪些模型不派、哪天复查 -->
                  <span
                    v-if="planTrialTag(account)"
                    v-tooltip="planTip(account)"
                    class="tag ml-1 border-orange-500/50 bg-orange-500/10 text-orange-300"
                    :class="{ 'opacity-60': planInactive }"
                    tabindex="0"
                    data-testid="account-trial-tag"
                    >{{ t('accounts.planTrialTag') }}</span
                  >
                  <!-- 有试用档记录、但不算试用档（没把握的 1 小时暂挡、不是渠道受限的模型、Free 与 Plus）：灰色“试用档记录”，悬停同样写明
                       哪些模型不派、暂挡到几点（不写“试用档”那句说明），不改分类与计数 -->
                  <span
                    v-if="planRecordTag(account)"
                    v-tooltip="planTip(account)"
                    class="tag ml-1 border-gray-600 bg-gray-700/30 text-gray-400"
                    :class="{ 'opacity-60': planInactive }"
                    tabindex="0"
                    data-testid="account-plan-record-tag"
                    >{{ t('accounts.planRecordTag') }}</span
                  >
                  <!-- 补充池成员（Worker 没有计入补充池的）：权益旁加浅色的“可补充” -->
                  <span
                    v-if="extraMember(account)"
                    v-tooltip="t('accounts.extraMemberHelp')"
                    class="tag tag-extra-member ml-1"
                    tabindex="0"
                    data-testid="account-extra-member"
                    >{{ t('accounts.extraMember') }}</span
                  >
                </td>
                <td class="font-mono text-xs text-gray-300">
                  {{ account.models.length === 0 ? '—' : account.models.length }}
                </td>
                <td>
                  <div
                    v-tooltip="proxyCell(account).tooltip"
                    class="cell-truncate text-xs"
                    :class="proxyCell(account).className"
                  >
                    {{ proxyCell(account).text
                    }}<span
                      v-if="proxyCell(account).auth"
                      class="ml-1 rounded bg-[#21262d] px-1 text-[10px] text-gray-400"
                      >{{ t('proxy.authTag') }}</span
                    >
                  </div>
                  <div
                    v-if="proxyCell(account).pinned"
                    v-tooltip="t('accounts.proxyPoolPinnedHelp')"
                    class="cell-truncate text-[11px] text-yellow-400"
                  >
                    {{ t('accounts.proxyPoolPinned') }}
                  </div>
                </td>
                <td v-if="wideScreen">
                  <div class="cell-truncate text-xs text-gray-400">
                    {{ account.locale }} · {{ account.timezone }}
                  </div>
                </td>
                <td>
                  <div class="row-actions flex flex-wrap justify-end gap-1">
                    <button
                      class="btn btn-sm"
                      type="button"
                      :disabled="busy"
                      @click="beginEdit(account)"
                    >
                      {{ t('common.edit') }}
                    </button>
                    <button
                      class="btn btn-sm"
                      type="button"
                      :disabled="busy"
                      :aria-busy="pendingAction === `toggle:${account.id}`"
                      @click="toggleAccount(account)"
                    >
                      {{ t(account.enabled ? 'common.disable' : 'common.enable') }}
                    </button>
                    <button
                      v-if="account.state === 'auth_required'"
                      class="btn btn-sm btn-success"
                      type="button"
                      :disabled="busy || !account.enabled"
                      :aria-busy="pendingAction === `login:${account.id}`"
                      @click="runAccountAction(account, 'login')"
                    >
                      {{ t('common.relogin') }}
                    </button>
                    <button
                      class="btn btn-sm"
                      type="button"
                      :disabled="busy || !account.enabled"
                      :aria-busy="pendingAction === `verify:${account.id}`"
                      @click="runAccountAction(account, 'verify')"
                    >
                      {{ t('common.verify') }}
                    </button>
                    <button
                      class="btn btn-sm"
                      type="button"
                      :disabled="busy || !account.enabled"
                      @click="fetchStudioKeys([account.id])"
                    >
                      {{ t('studioKey.fetch') }}
                    </button>
                    <button
                      v-if="hasPlanLimits(account)"
                      v-tooltip="t('accounts.planClearHelp')"
                      class="btn btn-sm"
                      type="button"
                      :disabled="busy || planClearing !== ''"
                      :aria-busy="planClearing === account.id"
                      data-testid="account-plan-clear"
                      @click="clearPlanLimitsOf(account)"
                    >
                      {{ t('accounts.planClear') }}
                    </button>
                    <button
                      class="btn btn-sm btn-danger"
                      type="button"
                      :disabled="busy"
                      :aria-busy="pendingAction === `delete:${account.id}`"
                      @click="removeAccount(account)"
                    >
                      {{ t('common.delete') }}
                    </button>
                  </div>
                </td>
              </tr>
                </template>
              </template>
            </tbody>
          </table>
        </div>
        <div class="border-t border-[#30363d] px-3 py-2">
          <UiPager v-model:page="page" v-model:page-size="pageSize" :total="filtered.length" />
        </div>
      </div>
    </div>

    <Teleport to="body">
      <!-- 批量验证 -->
      <div v-if="showVerifyDialog" v-overlay-close="closeVerifyDialog" class="modal-overlay">
        <form
          class="mx-4 w-full max-w-md rounded-lg border border-[#30363d] bg-[#161b22] p-6 shadow-xl"
          @submit.prevent="startVerify"
        >
          <div class="mb-4 flex items-center justify-between">
            <h3 class="text-lg font-bold text-white">{{ t('accounts.verifyTitle') }}</h3>
            <button
              class="rounded p-1 text-gray-500 hover:bg-[#30363d] hover:text-white"
              type="button"
              :aria-label="t('common.close')"
              @click="closeVerifyDialog"
            >
              <UiIcon name="close" :size="16" />
            </button>
          </div>
          <div class="space-y-2 text-sm text-gray-300">
            <label class="flex cursor-pointer items-center gap-2">
              <input v-model="verifyScope" type="radio" value="problem" class="accent-blue-600" />
              {{ tf('accounts.verifyScopeProblem', { count: problemAccounts.length }) }}
            </label>
            <label class="flex cursor-pointer items-center gap-2">
              <input v-model="verifyScope" type="radio" value="enabled" class="accent-blue-600" />
              {{ tf('accounts.verifyScopeEnabled', { count: enabledAccounts.length }) }}
            </label>
            <label class="flex cursor-pointer items-center gap-2">
              <input v-model="verifyScope" type="radio" value="selection" class="accent-blue-600" />
              {{ tf('accounts.verifyScopeSelection', { count: selectionScopeAccounts.length }) }}
            </label>
          </div>
          <label class="mt-4 flex items-center justify-between gap-3 text-sm text-gray-400">
            {{ t('accounts.verifyConcurrency') }}
            <select v-model.number="verifyConcurrency" class="input w-24">
              <option :value="1">1</option>
              <option :value="2">2</option>
              <option :value="3">3</option>
              <option :value="4">4</option>
            </select>
          </label>
          <p class="mt-3 text-xs leading-5 text-gray-500">{{ t('accounts.verifyHint') }}</p>
          <div class="mt-6 flex gap-2">
            <button class="btn flex-1" type="button" @click="closeVerifyDialog">
              {{ t('common.cancel') }}
            </button>
            <button
              class="btn btn-primary flex-1"
              type="submit"
              :disabled="verifyTargets.length === 0"
            >
              {{ t('accounts.start') }} ({{ verifyTargets.length }})
            </button>
          </div>
        </form>
      </div>

      <!-- 编辑账户 -->
      <div v-if="showEditor" v-overlay-close="closeEditor" class="modal-overlay">
        <form
          class="mx-4 w-full max-w-md rounded-lg border border-[#30363d] bg-[#161b22] p-6 shadow-xl"
          @submit.prevent="saveAccount"
        >
          <div class="mb-4 flex items-center justify-between">
            <h3 class="text-lg font-bold text-white">{{ t('accounts.editTitle') }}</h3>
            <button
              class="rounded p-1 text-gray-500 hover:bg-[#30363d] hover:text-white"
              type="button"
              :aria-label="t('common.close')"
              @click="closeEditor"
            >
              <UiIcon name="close" :size="16" />
            </button>
          </div>
          <p class="mb-4 truncate font-mono text-sm text-gray-300">{{ draft.label }}</p>
          <div class="space-y-4">
            <label class="flex items-center justify-between">
              <span class="text-sm font-medium text-gray-400">{{ t('common.enable') }}</span>
              <input v-model="draft.enabled" class="h-4 w-4 accent-blue-600" type="checkbox" />
            </label>
            <!-- 代理输入里有掩码按钮与“测试代理”按钮，标题不用 label 包裹，避免点说明文字或测试结果时触发掩码按钮 -->
            <div>
              <span class="mb-1 block text-sm font-medium text-gray-400">{{
                t('accounts.proxy')
              }}</span>
              <ProxyInput
                v-model="draft.proxy"
                input-class="input w-full"
                :help="t('accounts.proxyHelp')"
                allow-empty-test
                :account-id="editingTestAccountID"
                :account-cleared="editingTestCleared"
                :pool-fixed="poolFixed"
                :label="t('accounts.proxy')"
              />
            </div>
            <div class="grid grid-cols-1 gap-4 sm:grid-cols-2">
              <label class="block">
                <span class="mb-1 block text-sm font-medium text-gray-400">{{
                  t('accounts.locale')
                }}</span>
                <input v-model.trim="draft.locale" class="input w-full" required />
              </label>
              <label class="block">
                <span class="mb-1 block text-sm font-medium text-gray-400">{{
                  t('accounts.timezone')
                }}</span>
                <input v-model.trim="draft.timezone" class="input w-full" required />
              </label>
            </div>
          </div>
          <div class="mt-6 flex gap-2">
            <button class="btn flex-1" type="button" @click="closeEditor">
              {{ t('common.cancel') }}
            </button>
            <button
              class="btn btn-primary flex-1"
              type="submit"
              :disabled="pendingAction !== ''"
              :aria-busy="pendingAction.startsWith('edit:')"
            >
              {{ t('common.save') }}
            </button>
          </div>
        </form>
      </div>

      <!-- 浏览器登录 -->
      <div v-if="showBrowserLogin" v-overlay-close="closeBrowserLogin" class="modal-overlay">
        <form
          class="mx-4 w-full max-w-md rounded-lg border border-[#30363d] bg-[#161b22] p-6 shadow-xl"
          @submit.prevent="beginBrowserLogin"
        >
          <div class="mb-4 flex items-center justify-between">
            <h3 class="text-lg font-bold text-white">{{ t('accounts.browserLogin') }}</h3>
            <button
              class="rounded p-1 text-gray-500 hover:bg-[#30363d] hover:text-white disabled:opacity-50"
              type="button"
              :disabled="pendingAction === 'browser-login'"
              :aria-label="t('common.close')"
              @click="closeBrowserLogin"
            >
              <UiIcon name="close" :size="16" />
            </button>
          </div>
          <div class="space-y-4">
            <div>
              <span class="mb-1 block text-sm font-medium text-gray-400">{{
                t('accounts.proxy')
              }}</span>
              <ProxyInput
                v-model="accountEnvironment.proxy"
                input-class="input w-full"
                :help="t('accounts.proxyHelp')"
                allow-empty-test
                :pool-fixed="poolFixed"
                :label="t('accounts.proxy')"
              />
            </div>
            <div class="grid grid-cols-1 gap-4 sm:grid-cols-2">
              <label class="block">
                <span class="mb-1 block text-sm font-medium text-gray-400">{{
                  t('accounts.locale')
                }}</span>
                <input v-model.trim="accountEnvironment.locale" class="input w-full" required />
              </label>
              <label class="block">
                <span class="mb-1 block text-sm font-medium text-gray-400">{{
                  t('accounts.timezone')
                }}</span>
                <input v-model.trim="accountEnvironment.timezone" class="input w-full" required />
              </label>
            </div>
          </div>
          <div class="mt-6 flex gap-2">
            <button
              class="btn flex-1"
              type="button"
              :disabled="pendingAction === 'browser-login'"
              @click="closeBrowserLogin"
            >
              {{ t('common.cancel') }}
            </button>
            <button
              class="btn btn-primary flex-1"
              type="submit"
              :disabled="pendingAction !== ''"
              :aria-busy="pendingAction === 'browser-login'"
            >
              {{ t('accounts.browserLogin') }}
            </button>
          </div>
        </form>
      </div>

      <!-- Chrome 导入 -->
      <div v-if="showChromeImport" v-overlay-close="closeChromeImport" class="modal-overlay">
        <form
          class="mx-4 w-full max-w-lg rounded-lg border border-[#30363d] bg-[#161b22] p-6 shadow-xl"
          @submit.prevent="importChromeAccounts"
        >
          <div class="mb-4 flex items-center justify-between">
            <h3 class="text-lg font-bold text-white">{{ t('accounts.chromeTitle') }}</h3>
            <button
              class="rounded p-1 text-gray-500 hover:bg-[#30363d] hover:text-white disabled:opacity-50"
              type="button"
              :disabled="pendingAction === 'chrome-import'"
              :aria-label="t('common.close')"
              @click="closeChromeImport"
            >
              <UiIcon name="close" :size="16" />
            </button>
          </div>
          <div class="mb-4 space-y-4">
            <div>
              <span class="mb-1 block text-sm font-medium text-gray-400">{{
                t('accounts.proxy')
              }}</span>
              <ProxyInput
                v-model="accountEnvironment.proxy"
                input-class="input w-full"
                :help="t('accounts.proxyHelp')"
                allow-empty-test
                :pool-fixed="poolFixed"
                :label="t('accounts.proxy')"
              />
            </div>
            <div class="grid grid-cols-1 gap-4 sm:grid-cols-2">
              <label class="block">
                <span class="mb-1 block text-sm font-medium text-gray-400">{{
                  t('accounts.locale')
                }}</span>
                <input v-model.trim="accountEnvironment.locale" class="input w-full" required />
              </label>
              <label class="block">
                <span class="mb-1 block text-sm font-medium text-gray-400">{{
                  t('accounts.timezone')
                }}</span>
                <input v-model.trim="accountEnvironment.timezone" class="input w-full" required />
              </label>
            </div>
          </div>
          <div v-if="chromeProfiles.length === 0" class="py-8 text-center text-sm text-gray-500">
            {{ t('accounts.chromeEmpty') }}
          </div>
          <div v-else class="mb-2 flex items-center justify-end gap-2">
            <span v-if="chromeHealthyExisting" class="min-w-0 flex-1 text-xs text-gray-500">{{
              t('accounts.chromeSelectAllHint')
            }}</span>
            <button
              v-if="chromeBulkSelectable.length > 0"
              class="shrink-0 text-xs text-blue-400 transition hover:text-blue-300"
              type="button"
              @click="toggleAllChromeProfiles"
            >
              {{ allChromeProfilesSelected ? t('accounts.deselectAll') : t('accounts.selectAll') }}
            </button>
          </div>
          <div v-if="chromeProfiles.length > 0" class="max-h-[50vh] space-y-2 overflow-auto">
            <label
              v-for="profile in chromeProfiles"
              :key="profile.id"
              class="flex cursor-pointer items-start gap-3 rounded border border-[#30363d] bg-[#0d1117] p-3 transition hover:border-[#4b5563]"
            >
              <input
                v-model="selectedChromeProfiles"
                class="mt-1 h-4 w-4 shrink-0 accent-blue-600"
                type="checkbox"
                :value="profile.id"
              />
              <span class="min-w-0 flex-1">
                <strong class="block truncate text-sm text-white">{{ profile.email }}</strong>
                <span
                  v-if="profile.existing"
                  v-tooltip="t('accounts.chromeExistingHelp')"
                  class="block truncate text-xs text-yellow-400"
                  tabindex="0"
                  >{{ t('accounts.chromeExisting')
                  }}<template v-if="profile.state === 'auth_required'">
                    · {{ t('state.auth_required') }}</template
                  ></span
                >
                <span class="block truncate text-xs text-gray-400">{{ profile.display_name }}</span>
                <span class="block truncate font-mono text-xs text-gray-500">{{
                  profile.profile
                }}</span>
              </span>
            </label>
          </div>
          <div class="mt-6 flex gap-2">
            <button
              class="btn flex-1"
              type="button"
              :disabled="pendingAction === 'chrome-import'"
              @click="closeChromeImport"
            >
              {{ t('common.cancel') }}
            </button>
            <button
              class="btn btn-primary flex-1"
              type="submit"
              :disabled="pendingAction !== '' || selectedChromeProfiles.length === 0"
              :aria-busy="pendingAction === 'chrome-import'"
            >
              {{ t('accounts.importSelected') }}
            </button>
          </div>
        </form>
      </div>
    </Teleport>
  </section>
</template>
