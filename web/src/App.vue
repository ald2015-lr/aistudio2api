<script setup lang="ts">
import {
  computed,
  defineAsyncComponent,
  h,
  nextTick,
  onMounted,
  onUnmounted,
  reactive,
  ref,
  toRaw,
  useId,
  watch,
  type Component,
} from 'vue'
import {
  acceptFetched,
  acceptFull,
  newListVersion,
  receiveAccountsDelta,
  receiveCooldownsDelta,
  requestResync,
  resetListVersion,
  resyncDone,
  type ListVersion,
} from '@/adminFeed'
import { api, openAdminEvents, type EventConnection, type EventsState } from '@/api'
import {
  assetReloadBlocked,
  recoverFromAssetError,
  useUnsavedGuard,
  waitPendingWrites,
} from '@/assetRecovery'
import { useCluster } from '@/clusterStore'
import {
  getClusterNode,
  isCurrentView,
  setClusterNode,
  tabOrFallback,
  viewEpoch,
  visibleTabs,
} from '@/clusterView'
import { settleConfirm } from '@/confirm'
import { useI18n, type TranslationKey } from '@/i18n'
import type {
  Account,
  AccountsDelta,
  AdminLog,
  AdminEvent,
  BalancedPartition,
  EgressStatus,
  Model,
  ModelOverloadKey,
  QuotaProbeKey,
  Cooldown,
  CooldownsDelta,
  RequestSummary,
  ServiceConfig,
  ServiceStatus,
  ServiceTransition,
  TabID,
  WorkerPartition,
} from '@/types'
import AccountsPanel from '@/components/AccountsPanel.vue'
import ClusterBanner from '@/components/ClusterBanner.vue'
import LogsPanel from '@/components/LogsPanel.vue'
import ModelsTable from '@/components/ModelsTable.vue'
import NodeSelector from '@/components/NodeSelector.vue'
import PlaygroundPanel from '@/components/PlaygroundPanel.vue'
import RequestsPanel from '@/components/RequestsPanel.vue'
import SettingsPanel from '@/components/SettingsPanel.vue'
import UiConfirm from '@/components/UiConfirm.vue'
import ManualCopyDialog from '@/components/vault/ManualCopyDialog.vue'
import UiIcon, { type IconName } from '@/components/UiIcon.vue'
import {
  formatClock,
  proxyPoolAutoHalted,
  proxyPoolFixedActive,
  proxyPoolPauseReasonKey,
} from '@/proxyPool'
import {
  elapsedSecondsSince,
  resetServerClock,
  serverTime,
  syncServerClock,
  useSecondClock,
} from '@/serverClock'
import { requireController } from '@/nodeGuard'
import { overloadLabelKey, overloadPauseAwaiting, overloadPauseRemaining } from '@/overloadStatus'
import {
  quotaProbeAwaiting,
  quotaProbeLabelKey,
  quotaProbePoolLabel,
  quotaProbeRemaining,
  quotaProbeSection,
} from '@/quotaProbe'
import { readStorage, writeStorage } from '@/storage'
import {
  familyToday,
  openVaultView,
  profileEditor,
  setVaultNoticeHandler,
  startVaultBackgroundRefresh,
  useAccountIndex,
  useFamilyStatus,
  vaultDraftDirty,
  vaultNav,
} from '@/vault'
import { attentionSummary, bannerDismissKey, bannerVisible } from '@/familyTier'

const { availableLocales, locale, setLocale, t, tf } = useI18n()
// 用量页按需加载：图表库只在打开用量页时下载，不进入主包。服务升级后旧页面载入旧版的块会失败，
// 确认服务端已换成新版本时自动刷新一次（见 assetRecovery.ts），否则照旧显示载入失败
const UsagePanel = defineAsyncComponent({
  loader: () =>
    import('@/components/UsagePanel.vue').catch((error: unknown) => {
      void recoverFromAssetError()
      throw error
    }),
  loadingComponent: {
    render: () =>
      h('p', { class: 'p-8 text-sm text-gray-500', role: 'status' }, t('usage.panelLoading')),
  },
  errorComponent: {
    render: () =>
      h('p', { class: 'p-8 text-sm text-red-300', role: 'alert' }, t('usage.panelFailed')),
  },
  delay: 150,
})
// 资料与家庭组页按需加载（导入、预览、家庭组卡片等只在打开这一页时下载）；资料编辑框是单独的块，账户页与资料页都经 vault.ts 打开它。
// 载入失败的恢复同用量页
function lazyPanel<T extends Component>(
  loader: () => Promise<{ default: T }>,
  loadingKey: TranslationKey,
  failedKey: TranslationKey,
) {
  return defineAsyncComponent({
    loader: () =>
      loader().catch((error: unknown) => {
        void recoverFromAssetError()
        throw error
      }),
    loadingComponent: {
      render: () => h('p', { class: 'p-8 text-sm text-gray-500', role: 'status' }, t(loadingKey)),
    },
    errorComponent: {
      render: () => h('p', { class: 'p-8 text-sm text-red-300', role: 'alert' }, t(failedKey)),
    },
    delay: 150,
  })
}
const VaultPanel = lazyPanel(
  () => import('@/components/vault/VaultPanel.vue'),
  'vault.panelLoading',
  'vault.panelFailed',
)
const ProfileEditor = defineAsyncComponent({
  loader: () =>
    import('@/components/vault/ProfileEditor.vue').catch((error: unknown) => {
      void recoverFromAssetError()
      throw error
    }),
})
// 服务器页与查看节点时的设置页按需加载：只有主控用得到
const ServersPanel = lazyPanel(
  () => import('@/components/ServersPanel.vue'),
  'common.loading',
  'common.error',
)
const NodeSettingsPanel = lazyPanel(
  () => import('@/components/NodeSettingsPanel.vue'),
  'common.loading',
  'common.error',
)
// 前端最多保留的日志条数；日志面板按可视区域渲染，这里只限制内存占用
const LOG_LIMIT = 1500
// 前端最多保留的请求条数；超出时先丢弃最早的已结束请求，进行中的请求始终保留
const REQUEST_LIMIT = 500
const TAB_STORAGE_KEY = 'aistudio2api_active_tab'
const validTabs: TabID[] = [
  'logs',
  'accounts',
  'models',
  'requests',
  'usage',
  'settings',
  'playground',
  'vault',
  'servers',
]
const savedTab = readStorage(TAB_STORAGE_KEY) as TabID | null
const currentTab = ref<TabID>(savedTab && validTabs.includes(savedTab) ? savedTab : 'logs')
watch(currentTab, (tab) => {
  writeStorage(TAB_STORAGE_KEY, tab)
})
const status = ref<ServiceStatus | null>(null)
const logs = ref<AdminLog[]>([])
const accounts = ref<Account[]>([])
const models = ref<Model[]>([])
const cooldowns = ref<Cooldown[]>([])
// accountsVersion、cooldownsVersion 为两份列表在页面上的版本号与事件流连接序号：事件流带 delta=1，第一份整份之后收增量，
// 按版本号合并或丢弃，断档时重新读取（规则见 adminFeed.ts）
const accountsVersion = newListVersion<AccountsDelta>()
const cooldownsVersion = newListVersion<CooldownsDelta>()
const requests = ref<RequestSummary[]>([])
const config = ref<ServiceConfig | null>(null)
const startPending = ref(false)
const stopPending = ref(false)
const launchCancellationRequested = ref(false)
const notice = reactive({ message: '', tone: 'success' as 'success' | 'error' })
const loading = reactive({
  accounts: true,
  models: true,
  requests: true,
  cooldowns: true,
  config: true,
})
const errors = reactive({ accounts: '', models: '', requests: '', cooldowns: '', config: '' })
let eventConnection: EventConnection | undefined
let noticeTimer: number | undefined
// noticeBody 为提示正文；noticeExpanded 为已展开全文，noticeClipped 为正文超过三行（折叠时被截断）
const noticeBody = ref<HTMLElement | null>(null)
const noticeBodyID = useId()
const noticeExpanded = ref(false)
const noticeClipped = ref(false)

const tabItems: Record<TabID, { label: TranslationKey; icon: IconName }> = {
  logs: { label: 'nav.logs', icon: 'dashboard' },
  accounts: { label: 'nav.accounts', icon: 'key' },
  vault: { label: 'nav.vault', icon: 'users' },
  models: { label: 'nav.models', icon: 'dashboard' },
  requests: { label: 'nav.requests', icon: 'info' },
  usage: { label: 'nav.usage', icon: 'usage' },
  servers: { label: 'nav.servers', icon: 'link' },
  settings: { label: 'nav.settings', icon: 'settings' },
  playground: { label: 'nav.playground', icon: 'chat' },
}
// 多服务器（见 clusterStore.ts、clusterView.ts）：单机没有服务器页、节点选择与横幅。nodeView 为正在查看的节点 ID（空为本机），
// 查看节点时下面的状态、列表、日志与设置都是那台节点的；viewHidden 为正在切换、面板已经卸载，viewBusy 为正在切换（含等在途的写操作）
const {
  summary: clusterSummary,
  mode: clusterMode,
  resolved: clusterResolved,
  nodes: clusterNodes,
  error: clusterError,
  load: loadCluster,
  refresh: refreshCluster,
  onEvent: onClusterEvent,
  turnedOff: clusterTurnedOff,
} = useCluster((here) => {
  if (nodeView.value !== '' && !here) showNotice(t('nodeView.modeOff'), 'error')
  void switchNodeView('', true)
})
const nodeView = ref(getClusterNode())
const viewHidden = ref(false)
const viewBusy = ref(false)
const viewedNode = computed(
  () => clusterNodes.value?.nodes.find((node) => node.id === nodeView.value) ?? null,
)
const navigation = computed(() =>
  visibleTabs(clusterMode.value, nodeView.value).map((id) => ({ id, ...tabItems[id] })),
)
// 现在看不到的页签换成日志：单机上记着的服务器页、切到节点时停在资料页或 API 试用。摘要回答之前先不动
watch([clusterResolved, clusterMode, nodeView], () => {
  if (clusterResolved.value) {
    currentTab.value = tabOrFallback(currentTab.value, clusterMode.value, nodeView.value)
  }
})

// stopSteps 为生成服务的停止步骤：停止期间状态已是 STOPPED，启动失败的清理期间仍是 LAUNCHING，有这些步骤时都显示为 STOPPING
const stopSteps = new Set<ServiceTransition>([
  'cancel_requests',
  'wait_catalog_stop',
  'close_workers',
  'flush_writes',
])
const serviceState = computed(() => {
  if (status.value === null) return 'unavailable'
  if (status.value.transition !== undefined && stopSteps.has(status.value.transition)) {
    return 'stopping'
  }
  if (status.value.state === 'RUNNING') return 'running'
  if (status.value.state === 'LAUNCHING') return 'launching'
  if (startPending.value && !launchCancellationRequested.value) return 'launching'
  return 'stopped'
})
// switching 表示生成服务正在启动或停止
const switching = computed(
  () => serviceState.value === 'launching' || serviceState.value === 'stopping',
)
const statusColor = computed(() => {
  if (serviceState.value === 'running') return 'bg-green-500 shadow-[0_0_10px_rgba(34,197,94,0.5)]'
  if (switching.value) return 'bg-cyan-400 animate-pulse'
  return 'bg-gray-600'
})
// 每份状态都校准一次服务端时钟（见 serverClock.ts）：步骤与首轮预热的已用时间按服务端时钟换算
watch(status, (value) => syncServerClock(value?.time))
// transitionLabels 与 transitionDetails 为生成服务各启动、停止步骤的文字与悬停说明
const transitionLabels: Record<ServiceTransition, TranslationKey> = {
  prepare_catalog: 'app.stepPrepareCatalog',
  wait_catalog: 'app.stepWaitCatalog',
  start_prewarm: 'app.stepStartPrewarm',
  cancel_requests: 'app.stepCancelRequests',
  wait_catalog_stop: 'app.stepWaitCatalogStop',
  close_workers: 'app.stepCloseWorkers',
  flush_writes: 'app.stepFlushWrites',
}
const transitionDetails: Record<ServiceTransition, TranslationKey> = {
  prepare_catalog: 'app.stepPrepareCatalogDetail',
  wait_catalog: 'app.stepWaitCatalogDetail',
  start_prewarm: 'app.stepStartPrewarmDetail',
  cancel_requests: 'app.stepCancelRequestsDetail',
  wait_catalog_stop: 'app.stepWaitCatalogStopDetail',
  close_workers: 'app.stepCloseWorkersDetail',
  flush_writes: 'app.stepFlushWritesDetail',
}
// partitionLabels 为首轮预热还没出结果的分区名
const partitionLabels: Record<WorkerPartition, TranslationKey> = {
  normal: 'app.partitionNormal',
  ultra: 'pool.ultra',
  pro: 'pool.pro',
}
// firstWarmPending 为首轮预热还没出结果的分区（生成服务运行中才显示）；旧版服务端没有这个字段
const firstWarmPending = computed(() =>
  serviceState.value === 'running'
    ? (status.value?.workers?.prewarm?.first_warm_pending ?? [])
    : [],
)
// clockNow 为有启动、停止步骤或首轮预热还没出结果时每秒刷新的本机时刻
const clockNow = useSecondClock(
  () => status.value?.transition_since !== undefined || firstWarmPending.value.length > 0,
)

// elapsedText 把已用秒数写成“N 秒”或“M 分 N 秒”
function elapsedText(seconds: number): string {
  if (seconds < 60) return tf('app.elapsedSeconds', { seconds })
  return tf('app.elapsedMinutes', {
    minutes: Math.floor(seconds / 60),
    seconds: String(seconds % 60).padStart(2, '0'),
  })
}

// transitionLine 为侧栏状态下方的启动、停止步骤行：步骤文字与进入该步骤以来的已用时间（服务端时钟），没有步骤时为 null
const transitionLine = computed(() => {
  const transition = status.value?.transition
  if (transition === undefined || !(transition in transitionLabels)) return null
  const since = status.value?.transition_since
  return {
    step: t(transitionLabels[transition]),
    elapsed: since === undefined ? '' : elapsedText(elapsedSecondsSince(since, clockNow.value)),
    detail: t(transitionDetails[transition]) + t('app.stepClockNote'),
  }
})

// firstWarmLine 为生成服务运行中、首轮预热还没出结果时的一行：哪些分区的请求在等首个 Worker，以及首轮预热已进行的时间
// （服务端给的本轮秒数 round_seconds 按状态的服务端时刻换算成开始时刻，之后每秒走表）
const firstWarmLine = computed(() => {
  const pending = firstWarmPending.value
  if (pending.length === 0) return null
  const prewarm = status.value?.workers?.prewarm
  const time = status.value?.time
  let elapsed = ''
  if (prewarm?.active && time !== undefined) {
    const startedAt = new Date(Date.parse(time) - prewarm.round_seconds * 1000).toISOString()
    elapsed = elapsedText(elapsedSecondsSince(startedAt, clockNow.value))
  }
  const separator = locale.value === 'zh-CN' ? '、' : ', '
  return {
    pools: tf('app.firstWarmPools', {
      pools: pending
        .filter((partition) => partition in partitionLabels)
        .map((partition) => t(partitionLabels[partition]))
        .join(separator),
    }),
    elapsed,
  }
})
// workerSets 由状态接口的账户列表构造，账户页据此标记每个账户的 Worker 状态
const workerSets = computed(() => ({
  warm: new Set(status.value?.workers?.warm_ids ?? []),
  starting: new Set(status.value?.workers?.starting_ids ?? []),
  // extra 为其中计入补充池的账户（状态接口的 extra_ids，每 3 秒更新）；补充池关闭且没有补充池 Worker 时为空
  extra: new Set(status.value?.workers?.extra_ids ?? []),
}))

// catalogSyncLine 为侧栏的模型目录同步行：暂停中（上游 429、出口连不通或出口限流）或有缺失时才显示
// catalogPauseReason 为目录同步暂停原因的显示：服务端给的是固定的中文枚举（上游 429、出口连不通、出口限流），按界面语言显示
function catalogPauseReason(reason: string): string {
  if (reason === '上游 429') return t('app.catalogPauseUpstream')
  if (reason === '出口连不通') return t('app.catalogPauseUnreachable')
  if (reason === '出口限流') return t('app.catalogPauseEgress')
  return reason
}

const catalogSyncLine = computed(() => {
  const sync = status.value?.catalog_sync
  if (sync === undefined) return null
  if (sync.pause_reason) {
    // 出口限流暂停没有恢复时间；服务端的零值时间（0001-01-01）同样按没有处理
    const until = sync.paused_until ? new Date(sync.paused_until) : null
    const time =
      until !== null && until.getTime() > 0
        ? until.toLocaleTimeString([], {
            hour: '2-digit',
            minute: '2-digit',
            second: '2-digit',
            hour12: false,
          })
        : '-'
    return {
      paused: true,
      text: tf('app.catalogSyncPaused', { time, reason: catalogPauseReason(sync.pause_reason) }),
    }
  }
  // 目录同步不再为疑似登录失效的账户排探测（停放的疑似见需要登录记录），这里只显示缺失目录的账户
  const missing = sync.missing ?? 0
  if (missing === 0) return null
  return { paused: false, text: tf('app.catalogSyncPending', { count: missing }) }
})

// authRecheckLine 为侧栏的登录复核行：有疑似登录失效、最近 10 分钟有新增需要登录或有坏号时才显示
const authRecheckLine = computed(() => {
  const value = status.value
  if (value === null) return null
  const recheck = value.auth_recheck
  const suspects = recheck?.suspects ?? 0
  const recent = value.accounts?.auth_required_10m ?? 0
  const bad = value.bad_accounts ?? 0
  if (suspects === 0 && recent === 0 && bad === 0) return null
  return {
    text: tf('app.authRecheckLine', { suspects, recent, bad }),
    detail: tf('app.authRecheckDetail', {
      cleared: recheck?.cleared_1h ?? 0,
      confirmed: recheck?.confirmed_1h ?? 0,
      recovered: recheck?.recovered_1h ?? 0,
      invalid: recheck?.still_invalid_1h ?? 0,
    }),
    warn: suspects > 0 || recent > 0,
  }
})

// authRecordsPauseReason 为后台复核暂停原因（服务端的中文枚举：等首轮预热、出口限流）的显示
function authRecordsPauseReason(reason: string): string {
  if (reason === '等首轮预热') return t('accounts.authReviewPauseFirstWarm')
  return catalogPauseReason(reason)
}

// authRecordsLine 为侧栏的需要登录记录行：有重启前已判定的需要重新登录或停放的疑似时显示；悬停为最近一小时后台复核的结论
// （含组织停用，与暂停原因）。停放只算启用、状态不是需要登录的（本次运行内按接口证据等标为需要登录、重启后才停放的与停用的不算）
const authRecordsLine = computed(() => {
  const records = status.value?.auth_records
  if (records === undefined) return null
  const restored = records.restored_login
  const parked = Math.max(
    records.parked - (records.parked_auth_required ?? 0) - (records.parked_disabled ?? 0),
    0,
  )
  if (restored + parked === 0) return null
  const detail = tf('app.authRecordsDetail', {
    recovered: records.recovered_1h,
    login: records.login_page_1h,
    challenge: records.challenge_1h,
    api: records.still_api_1h,
    org: records.org_disabled_1h ?? 0,
    failed: records.failed_1h,
    skipped: records.skipped_1h,
  })
  return {
    text: tf('app.authRecordsLine', { restored, parked, due: records.review_due }),
    detail: records.pause_reason
      ? `${detail} — ${tf('app.authRecordsPaused', { reason: authRecordsPauseReason(records.pause_reason) })}`
      : detail,
  }
})

// driveLine 为侧栏的 Drive 授权行：服务端报告了且有启用账户时显示；有启用账户却没有可用、也没有未知的账户时标黄
// （gemini-omni 的视频输入及不能内联的图片会返回 400，PNG、JPEG、WebP 等能内联的图片不受影响）。侧栏宽度下这一行常被截断，
// 悬停提示先写整行计数再接口径说明
const driveLine = computed(() => {
  const drive = status.value?.drive
  if (drive === undefined) return null
  const total = drive.available + drive.unavailable + (drive.storage_full ?? 0) + drive.unknown
  if (total === 0) return null
  return {
    text: tf('app.driveLine', {
      available: drive.available,
      unavailable: drive.unavailable,
      unknown: drive.unknown,
    }),
    warn: drive.available + drive.unknown === 0,
  }
})

// driveStorageFullLine 为侧栏的 Drive 空间已满行：有存储空间已满的账户时才显示、标黄（不算进“不可用”：它们有 Drive 授权，只是空间满了）。
// 单独一行：接在 Drive 授权行末尾时侧栏宽度下总被截断看不到
const driveStorageFullLine = computed(() => {
  const storageFull = status.value?.drive?.storage_full ?? 0
  return storageFull > 0 ? tf('app.driveLineStorageFull', { storageFull }) : null
})

// balancedLines 为侧栏的平均调用行（ROUTING_STRATEGY=balanced，开启且服务运行时服务端才返回）：普通分区一行（只有 Ultra、Pro 账号的部署不显示），
// Ultra 分区、Pro 分区有可调度账号时各再一行。每行为今日（太平洋时间）发送数的最少/中位/最多与已用账号数，有进行中的轮换或暂停原因时追加；
// 近 1 小时的轮换数是全部分区合计，只写在第一行。悬停看口径说明。暂停原因是服务端的中文说明，原样显示
const BALANCED_TITLES: Record<'normal' | 'ultra' | 'pro', TranslationKey> = {
  normal: 'app.balancedTitle',
  ultra: 'app.balancedUltraTitle',
  pro: 'app.balancedProTitle',
}
const balancedLines = computed(() => {
  const balanced = status.value?.balanced
  if (balanced === undefined) return []
  const parts: Array<{ key: 'normal' | 'ultra' | 'pro'; spread: BalancedPartition }> = []
  const pro = balanced.pro
  if (
    balanced.normal.accounts > 0 ||
    (balanced.ultra.accounts === 0 && (pro?.accounts ?? 0) === 0)
  ) {
    parts.push({ key: 'normal', spread: balanced.normal })
  }
  if (balanced.ultra.accounts > 0) parts.push({ key: 'ultra', spread: balanced.ultra })
  if (pro !== undefined && pro.accounts > 0) parts.push({ key: 'pro', spread: pro })
  return parts.map(({ key, spread }, index) => ({
    key,
    paused: !!spread.paused_reason,
    segments: [
      t(BALANCED_TITLES[key]),
      tf('app.balancedSpread', { min: spread.min, median: spread.median, max: spread.max }),
      tf('app.balancedUsed', { used: spread.used, accounts: spread.accounts }),
      ...(index === 0 ? [tf('app.balancedRotations', { count: balanced.rotations_1h })] : []),
      ...(spread.rotating > 0 ? [tf('app.balancedRotating', { count: spread.rotating })] : []),
      ...(spread.paused_reason ? [tf('app.balancedPaused', { reason: spread.paused_reason })] : []),
    ],
    detail: tf('app.balancedDetail', {
      day: balanced.quota_day,
      min: spread.min,
      median: spread.median,
      p90: spread.p90,
      max: spread.max,
      gap: balanced.gap,
      today: balanced.rotations_today,
    }),
  }))
})

// ultraWorkers 为侧栏显示的 Ultra 分区 Worker 计数；Ultra 号池没有账户（关闭 PRO_POOL、开启 ULTRA_INCLUDE_PRO 时 Pro 账户也计入）
// 也没有 Ultra Worker 时不显示
const ultraWorkers = computed(() => {
  const workers = status.value?.ultra_workers
  if (workers === undefined) return null
  const accounts = status.value?.ultra_accounts?.total ?? 0
  return accounts > 0 || workers.occupied > 0 || workers.warm + workers.starting > 0 ? workers : null
})

// proWorkers 为侧栏显示的 Pro 分区 Worker 计数：Pro 号池（开启 PRO_POOL 时权益为 Pro 的账户）没有账户也没有 Pro Worker 时不显示
// （关闭 PRO_POOL 时 Pro 分区为空）；旧版服务端不返回
const proWorkers = computed(() => {
  const workers = status.value?.pro_workers
  if (workers === undefined) return null
  const accounts = status.value?.pro_accounts?.total ?? 0
  return accounts > 0 || workers.occupied > 0 || workers.warm + workers.starting > 0
    ? workers
    : null
})

// extraPool 为侧栏的补充池行：状态接口有 extra_pool（开启，或关闭后仍有补充池 Worker 在归还）时显示；
// detail 为悬停说明（方式、是否含 Ultra、默认地址借付费模型、各计数与借出次数）。关闭后还在归还时只写“已关闭 · 归还中 N”：
// 关闭时常驻数与峰值按 0 计，写成“N / 0 · 峰值 0”并标黄会像是超限出错
const extraPool = computed(() => {
  const extra = status.value?.extra_pool
  if (extra === undefined) return null
  const yesNo = (value: boolean): string => t(value ? 'app.extraYes' : 'app.extraNo')
  const workers = extra.workers
  return {
    text: extra.enabled
      ? tf('app.extraWorkers', {
          workers: workers.occupied,
          warm: workers.warm_limit,
          max: workers.max,
          lendable: extra.lendable,
          members: extra.members,
        })
      : tf('app.extraWorkersOff', { workers: workers.occupied }),
    detail: tf('app.extraWorkersDetail', {
      state: t(extra.enabled ? 'app.extraStateOn' : 'app.extraStateOff'),
      mode: t(extra.mode === 'overflow' ? 'app.extraModeOverflow' : 'app.extraModeShare'),
      ultra: yesNo(extra.include_ultra),
      paid: yesNo(extra.default_paid),
      running: workers.warm,
      starting: workers.starting,
      target: workers.target,
      cold: extra.cold_members,
      free: extra.free,
      pro: extra.pro,
      ultraMembers: extra.ultra,
      returning: extra.returning,
      borrows: extra.borrows,
    }),
    full: extra.enabled && workers.occupied >= workers.max,
  }
})

// proPoolNotice 为 PRO_POOL 默认开启的升级提示（.env 与环境变量都没有写 PRO_POOL、又有 Pro 号池账户时服务端才返回）：
// 侧栏显示一条可关闭的提示。关闭只记在本浏览器，按稳定的值记：来源分区与当前各分区的常驻、峰值设置（与运行日志的去重相同，见服务端
// checkProPoolNotice），运维改了这些设置或来源分区变化时才再出现；建议值随可用账户数（冷却、需要登录）波动，只用于显示，变化不会让
// 关掉的提示重新出现。写明 PRO_POOL 后服务端不再返回
const PRO_NOTICE_STORAGE_KEY = 'aistudio2api_pro_pool_notice_dismissed'
const proNoticeDismissed = ref(readStorage(PRO_NOTICE_STORAGE_KEY) ?? '')
const proPoolNotice = computed(() => {
  const notice = status.value?.pro_pool_notice
  // 查看节点时不提示：节点的上限由主控按容量缩放下发
  if (notice === undefined || nodeView.value !== '') return null
  // 来源分区为 Ultra（升级前 ULTRA_INCLUDE_PRO=true，Pro 账户在 Ultra 分区）时建议减 ULTRA_*，普通分区不变
  const fromUltra = notice.source === 'ultra'
  const sourceWarm = fromUltra
    ? (notice.suggested_ultra_warm_worker_limit ?? 0)
    : notice.suggested_warm_worker_limit
  const sourceMax = fromUltra
    ? (notice.suggested_ultra_max_active_workers ?? 0)
    : notice.suggested_max_active_workers
  const key = [
    notice.source ?? 'normal',
    notice.warm_worker_limit,
    notice.max_active_workers,
    notice.ultra_warm_worker_limit ?? 0,
    notice.ultra_max_active_workers ?? 0,
    notice.pro_warm_worker_limit,
    notice.pro_max_active_workers,
  ].join('/')
  if (key === proNoticeDismissed.value) return null
  return {
    key,
    text: tf(fromUltra ? 'app.proPoolNoticeUltra' : 'app.proPoolNotice', {
      count: notice.pro_accounts,
      proWarm: notice.suggested_pro_warm_worker_limit,
      proMax: notice.suggested_pro_max_active_workers,
      warm: sourceWarm,
      max: sourceMax,
    }),
    detail: tf(fromUltra ? 'app.proPoolNoticeDetailUltra' : 'app.proPoolNoticeDetail', {
      count: notice.pro_accounts,
      proAvailable: notice.pro_available,
      normalAvailable: notice.normal_available,
      ultraAvailable: notice.ultra_available ?? 0,
      currentProWarm: notice.pro_warm_worker_limit,
      currentProMax: notice.pro_max_active_workers,
      proWarm: notice.suggested_pro_warm_worker_limit,
      proMax: notice.suggested_pro_max_active_workers,
      currentWarm: fromUltra ? (notice.ultra_warm_worker_limit ?? 0) : notice.warm_worker_limit,
      currentMax: fromUltra ? (notice.ultra_max_active_workers ?? 0) : notice.max_active_workers,
      warm: sourceWarm,
      max: sourceMax,
    }),
  }
})

function dismissProPoolNotice(key: string): void {
  proNoticeDismissed.value = key
  writeStorage(PRO_NOTICE_STORAGE_KEY, key)
}

// openProPoolSettings 为提示里的“去设置”：切到设置页并滚动到 Pro 号池分组（开关与 PRO_* 都在这里）。设置页的配置可能还在读取，
// 分组出现后再滚动，最多等约 3 秒，等不到就停在设置页顶部
async function openProPoolSettings(): Promise<void> {
  currentTab.value = 'settings'
  for (let attempt = 0; attempt < 30; attempt += 1) {
    await nextTick()
    if (currentTab.value !== 'settings') return
    const section = document.querySelector('[data-testid="settings-pro-pool"]')
    if (section) {
      section.scrollIntoView({ block: 'start' })
      return
    }
    await new Promise((resolve) => setTimeout(resolve, 100))
  }
}

// proxyPoolAutoNotice 为坏 IP（固定会话下为坏会话）过多、已停止自动换时侧栏的醒目提示：不可关闭，管理页点“恢复自动换”后服务端不再返回
// halted；悬停看停止时间、计数与原因（超过上限、静态下能用的端口会不到一半、换过的新 IP 或新会话又坏了、坏掉的账户超过一半），停止之后又坏的
// 个数大于 0 时附在后面；“去处理”打开设置页并
// 滚动到 IP 池分组
const proxyPoolAutoNotice = computed(() => {
  const auto = proxyPoolAutoHalted(status.value?.proxy_pool)
  if (auto === null) return null
  const dynamic = auto.mode === 'dynamic'
  const params = {
    time: formatClock(auto.halted_at, locale.value),
    count: auto.halted_count ?? 0,
    limit: auto.limit,
  }
  let key: TranslationKey = 'app.proxyPoolAutoHaltedDetail'
  if (auto.halted_reason === 'half') key = 'app.proxyPoolAutoHaltedDetailHalf'
  else if (auto.halted_reason === 'chain')
    key = dynamic ? 'app.proxyPoolAutoHaltedDetailChainDynamic' : 'app.proxyPoolAutoHaltedDetailChain'
  else if (auto.halted_reason === 'accounts')
    key = dynamic ? 'app.proxyPoolAutoHaltedDetailAccountsDynamic' : 'app.proxyPoolAutoHaltedDetailAccounts'
  let detail = tf(key, params)
  const skipped = auto.skipped ?? 0
  if (skipped > 0) detail += tf('app.proxyPoolAutoHaltedSkipped', { skipped })
  return {
    text: t(dynamic ? 'app.proxyPoolAutoHaltedDynamic' : 'app.proxyPoolAutoHalted'),
    detail,
  }
})

// openProxyPoolSettings 为提示里的“去处理”：切到设置页并滚动到 IP 池分组（写法同 openProPoolSettings）
async function openProxyPoolSettings(): Promise<void> {
  currentTab.value = 'settings'
  for (let attempt = 0; attempt < 30; attempt += 1) {
    await nextTick()
    if (currentTab.value !== 'settings') return
    const section = document.querySelector('[data-testid="settings-proxy-pool"]')
    if (section) {
      section.scrollIntoView({ block: 'start' })
      return
    }
    await new Promise((resolve) => setTimeout(resolve, 100))
  }
}

// proTierAccounts 为权益为 Pro 的账户数（按账户列表的真实权益，与服务端装配时判断 Pro 分区是否为空的口径相同），设置页估算 IP 池端口需求时用
const proTierAccounts = computed(
  () =>
    accounts.value.filter(
      (account) => account.benefit_tier_known !== false && account.benefit_tier === 'Pro',
    ).length,
)

// poolAccountCount 为没有自己代理的账户数（按账户列表），设置页开启 IP 池固定分配前估算每个端口的账户数
const poolAccountCount = computed(
  () => accounts.value.filter((account) => account.proxy.trim() === '').length,
)

// callableModels 为管理目录里本服务调用得了的模型：试用页与设置页只列它们。只对付费 API key 开放、上游没有提供方法的模型
// （unavailable，模型目录页照常列出并标明原因）不在公开 API 的模型列表里，选了必定 404
const callableModels = computed(() => models.value.filter((model) => !model.unavailable))

// proxyPoolLine 为侧栏 Worker 区下方的 IP 池一行：静态显示端口占用、冷却与共用，动态显示会话数与换会话次数，
// 有旧出口、仍走默认代理的 Worker、外部占用、已删账户占用时追加；悬停列出冷却端口与裸 429 最多的端口。
// 静态 IP 的固定分配下改为每端口账户数与暂停的端口（共用端口是常态，不因共用标黄；有暂停的端口或已删账户占用时标黄）
const PROXY_POOL_TOOLTIP_PORTS = 5

// listPorts 列出提示里的端口，最多 PROXY_POOL_TOOLTIP_PORTS 个，超出时以省略号结尾
function listPorts<T>(items: T[] | undefined, format: (item: T) => string): string {
  const values = (items ?? []).slice(0, PROXY_POOL_TOOLTIP_PORTS).map(format)
  if ((items?.length ?? 0) > PROXY_POOL_TOOLTIP_PORTS) values.push('…')
  return values.join('、')
}

const proxyPoolLine = computed(() => {
  const pool = status.value?.proxy_pool
  if (pool === undefined) return null
  const parts: string[] = []
  const details: string[] = []
  const fixed = proxyPoolFixedActive(pool)
  const fixedStatic = fixed?.mode === 'static'
  const shortage = pool.mode === 'static' && !fixedStatic && pool.total < pool.capacity
  if (fixed !== null && fixedStatic) {
    const perPort =
      fixed.min_per_port === fixed.max_per_port
        ? String(fixed.min_per_port)
        : `${fixed.min_per_port}–${fixed.max_per_port}`
    parts.push(tf('app.proxyPoolFixed', { perPort, paused: fixed.paused_ports }))
    details.push(
      tf('app.proxyPoolDetailFixed', {
        ports: fixed.ports ?? 0,
        accounts: fixed.accounts,
        perPort,
        inUse: pool.in_use,
        total: pool.total,
      }),
    )
    if ((fixed.paused ?? []).length > 0) {
      details.push(
        tf('app.proxyPoolDetailFixedPaused', {
          ports: listPorts(fixed.paused, (port) =>
            tf('app.proxyPoolDetailFixedPausedPort', {
              port: port.port,
              reason: proxyPoolPauseReasonText(port.reason),
              accounts: port.accounts,
            }),
          ),
        }),
      )
    }
    if ((fixed.transitional ?? 0) > 0) {
      details.push(
        tf('app.proxyPoolDetailFixedTransitional', { count: fixed.transitional ?? 0 }),
      )
    }
    if (fixed.auto !== undefined) {
      details.push(
        tf('app.proxyPoolDetailAuto', {
          limit: fixed.auto.limit,
          recent: fixed.auto.recent,
          replaced: fixed.auto.replaced_total ?? 0,
        }),
      )
    }
  } else if (pool.mode === 'static') {
    parts.push(
      tf('app.proxyPoolStatic', {
        inUse: pool.in_use,
        total: pool.total,
        cooling: pool.cooling,
        shared: pool.shared,
      }),
    )
    details.push(
      tf('app.proxyPoolDetailStatic', {
        endpoint: pool.endpoint ?? '',
        start: pool.port_start ?? '',
        end: pool.port_end ?? '',
        leases: pool.leases,
        capacity: pool.capacity,
        hits: pool.affinity_hits,
        misses: pool.affinity_misses,
      }),
    )
    if (shortage) details.push(tf('app.proxyPoolDetailShortage', { capacity: pool.capacity }))
  } else if (pool.mode === 'dynamic') {
    parts.push(
      fixed !== null
        ? tf('app.proxyPoolFixedDynamic', { inUse: pool.in_use })
        : tf('app.proxyPoolDynamic', { inUse: pool.in_use, rotations: pool.rotations ?? 0 }),
    )
    details.push(
      tf('app.proxyPoolDetailDynamic', {
        endpoint: pool.endpoint ?? '',
        leases: pool.leases,
        rotations: pool.rotations ?? 0,
      }),
    )
    if (fixed !== null) {
      details.push(tf('app.proxyPoolDetailFixedDynamic', { accounts: fixed.accounts }))
      if (fixed.auto !== undefined) {
        details.push(
          tf('app.proxyPoolDetailAutoDynamic', { limit: fixed.auto.limit, recent: fixed.auto.recent }),
        )
      }
    }
  } else {
    parts.push(t('app.proxyPoolOff'))
  }
  if (pool.stale > 0) parts.push(tf('app.proxyPoolStale', { count: pool.stale }))
  if (pool.unpooled > 0) parts.push(tf('app.proxyPoolUnpooled', { count: pool.unpooled }))
  // 固定分配下外部占用的端口照常使用、被其他进程占用的端口算作暂停，不另列“外部占用”
  if (pool.external > 0 && !fixedStatic) {
    parts.push(tf('app.proxyPoolExternal', { count: pool.external }))
  }
  if (pool.orphaned > 0) parts.push(tf('app.proxyPoolOrphaned', { count: pool.orphaned }))
  // 坏 IP（会话）过多、已停止自动换：一行里追加并标黄（侧栏上方另有醒目提示）
  const autoHalted = fixed?.auto?.halted === true
  if (autoHalted) {
    parts.push(t(fixed?.mode === 'dynamic' ? 'app.proxyPoolAutoStoppedDynamic' : 'app.proxyPoolAutoStopped'))
  }
  if ((pool.cooling_ports ?? []).length > 0) {
    details.push(
      tf('app.proxyPoolDetailCooling', {
        ports: listPorts(pool.cooling_ports, (port) =>
          tf('app.proxyPoolDetailCoolingPort', {
            port: port.port,
            until: formatClock(port.until, locale.value),
            level: port.level,
          }),
        ),
      }),
    )
  }
  // 出口限流判定的汇总：IP 池开启后每个端口或会话是一个出口，正常的不在侧栏逐个列出（判定成立或撤销的在上方的出口行里）
  const egressSummary = status.value?.egress_summary
  if (pool.mode !== 'off' && egressSummary && egressSummary.total > 0) {
    details.push(
      tf('app.proxyPoolDetailEgress', {
        total: egressSummary.total,
        limited: egressSummary.limited,
        rejected: egressSummary.rejected,
      }),
    )
  }
  if ((pool.hot_ports ?? []).length > 0) {
    details.push(
      tf('app.proxyPoolDetailHot', {
        ports: listPorts(pool.hot_ports, (port) =>
          tf('app.proxyPoolDetailHotPort', {
            port: port.port,
            count: port.rate_limited,
            accounts: port.accounts,
          }),
        ),
      }),
    )
  }
  return {
    text: parts.join(' · '),
    detail: details.join('；'),
    warn:
      autoHalted ||
      (fixedStatic
        ? (fixed?.paused_ports ?? 0) > 0 || pool.orphaned > 0
        : shortage || pool.shared > 0 || pool.orphaned > 0),
  }
})

// proxyPoolPauseReasonText 返回固定分配下端口暂停原因的说明；不认识的原因码原样显示
function proxyPoolPauseReasonText(reason: string): string {
  const key = proxyPoolPauseReasonKey(reason)
  return key === null ? reason : t(key)
}

// primarySupplyRows 为侧栏显示的主用模型供给；备用达到统计上限时显示为 1000+。
// 普通条目与 Ultra、Pro 条目（pool 为 ultra、pro）分开：同一个模型可能同时在几份列表里，Ultra、Pro 条目显示在各自的 Worker 行下面
const primarySupplyRows = computed(() =>
  (status.value?.primary_supply ?? []).map((supply) => ({
    ...supply,
    standbyLabel: supply.standby_capped ? `${supply.standby}+` : String(supply.standby),
  })),
)
const primarySupply = computed(() =>
  primarySupplyRows.value.filter((supply) => supply.pool !== 'ultra' && supply.pool !== 'pro'),
)
// Ultra 条目与 Ultra Worker 行一样只在有 Ultra 号池时显示：ULTRA_PRIMARY_MODELS 默认非空，Ultra 号池没有账户的部署也会统计出
// 全为 0 的条目，显示出来会被误读为备用账号已经用完
const ultraPrimarySupply = computed(() =>
  ultraWorkers.value ? primarySupplyRows.value.filter((supply) => supply.pool === 'ultra') : [],
)
// Pro 条目（开启 PRO_POOL 时同一份 Ultra/Pro 主用模型列表在 Pro 分区的供给）同样只在有 Pro 号池时显示
const proPrimarySupply = computed(() =>
  proWorkers.value ? primarySupplyRows.value.filter((supply) => supply.pool === 'pro') : [],
)

// overloadKeys 为模型过载刹车（暂停、试探中）与只收紧时过载中的“分区 × 模型”，只在生成服务运行时显示（旧版服务端不返回）
const overloadKeys = computed<ModelOverloadKey[]>(() =>
  serviceState.value === 'running' ? (status.value?.model_overload?.keys ?? []) : [],
)
// overloadClockNow 为有暂停中的键时每秒刷新的本机时刻：剩余时间按服务端给的恢复时刻与服务端时钟换算，服务端不推送倒计时
const overloadClockNow = useSecondClock(() =>
  overloadKeys.value.some((key) => key.state === 'paused' && key.until !== undefined),
)
// overloadTime 返回提示里的时刻（本地时间的时分秒）
function overloadTime(value: string | undefined): string {
  const time = Date.parse(value ?? '')
  if (!Number.isFinite(time)) return '-'
  return new Date(time).toLocaleTimeString(locale.value, {
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
  })
}

// overloadLine 为侧栏一个模型过载键的一行：暂停中写剩余秒数（过了恢复时刻写等下一个请求试探）与本段已拒绝数，试探中、只收紧时分别写明；
// detail 为悬停说明（级别、试探次数、开始与恢复时刻）
function overloadLine(key: ModelOverloadKey) {
  const values = { model: key.model, rejected: key.rejected }
  const pool = t(partitionLabels[key.partition] ?? 'app.partitionNormal')
  const retry = status.value?.model_overload?.retry ?? 0
  let text: string
  if (key.state === 'hot') {
    text = tf('app.overloadHot', { retry })
  } else if (key.state === 'probing') {
    text = tf('app.overloadProbing', values)
  } else {
    text = overloadPauseAwaiting(key, overloadClockNow.value, serverTime)
      ? tf('app.overloadAwaiting', values)
      : tf('app.overloadPaused', {
          ...values,
          seconds: overloadPauseRemaining(key, overloadClockNow.value, serverTime) ?? 0,
        })
  }
  const detail =
    key.state === 'hot'
      ? tf('app.overloadHotDetail', {
          pool,
          model: key.model,
          retry,
          since: overloadTime(key.since),
        })
      : tf('app.overloadDetail', {
          pool,
          model: key.model,
          level: key.level,
          probes: key.probes,
          rejected: key.rejected,
          since: overloadTime(key.since),
          until: overloadTime(key.until),
        })
  return {
    key: `${key.partition}:${key.model}`,
    // 行前缀按分区；只收紧时过载中的键写“过载收紧”，不写“刹车”（见 overloadLabelKey）
    label: tf(overloadLabelKey(key), { model: key.model }),
    text,
    detail,
  }
}

// overloadLines 为各分区的模型过载行（普通、Ultra、Pro 分别显示在各自的 Worker 行下面）
const overloadLines = computed(() => {
  const lines: Record<WorkerPartition, ReturnType<typeof overloadLine>[]> = {
    normal: [],
    ultra: [],
    pro: [],
  }
  for (const key of overloadKeys.value) {
    const partition = key.partition in lines ? key.partition : 'normal'
    lines[partition].push(overloadLine(key))
  }
  return lines
})

// quotaProbeKeys 为额度试探在学习期或暂停中的“请求号池 × 模型”，只在生成服务运行时显示（旧版服务端不返回）
const quotaProbeKeys = computed<QuotaProbeKey[]>(() =>
  serviceState.value === 'running' ? (status.value?.quota_probe?.keys ?? []) : [],
)
// quotaProbeClockNow 为有暂停中的键时每秒刷新的本机时刻：剩余时间按服务端给的恢复时刻与服务端时钟换算
const quotaProbeClockNow = useSecondClock(() =>
  quotaProbeKeys.value.some((key) => key.state === 'paused' && key.until !== undefined),
)

// quotaProbeLine 为侧栏一个额度试探键的一行：学习期写在途、连续失败与本段已拦下，暂停中写剩余秒数（过了恢复时刻写等下一个请求试探），
// 试探中写明；detail 为悬停说明
function quotaProbeLine(key: QuotaProbeKey) {
  const limit = status.value?.quota_probe?.limit ?? 0
  const values = { blocked: key.blocked }
  let text: string
  if (key.state === 'learning') {
    text = tf('app.quotaProbeLearning', {
      ...values,
      inflight: key.inflight,
      limit,
      streak: key.streak,
    })
  } else if (key.state === 'probing') {
    text = tf('app.quotaProbeProbing', values)
  } else {
    text = quotaProbeAwaiting(key, quotaProbeClockNow.value, serverTime)
      ? tf('app.quotaProbeAwaiting', values)
      : tf('app.quotaProbePaused', {
          ...values,
          seconds: quotaProbeRemaining(key, quotaProbeClockNow.value, serverTime) ?? 0,
        })
  }
  const pool = quotaProbePoolLabel(key, t)
  const detail =
    key.state === 'learning'
      ? tf('app.quotaProbeLearningDetail', {
          pool,
          model: key.model,
          limit,
          streak: key.streak,
          blocked: key.blocked,
          since: overloadTime(key.since),
          until: overloadTime(key.until),
        })
      : tf('app.quotaProbePausedDetail', {
          pool,
          model: key.model,
          level: key.level,
          blocked: key.blocked,
          since: overloadTime(key.since),
          until: overloadTime(key.until),
        })
  return {
    // 同一入口热更新 ULTRA_EXCLUSIVE、PRO_POOL 后新旧请求范围的键可能同时在，按范围区分
    key: `quota:${key.scope}:${key.model}`,
    label: tf(quotaProbeLabelKey(key), { model: key.model }),
    text,
    detail,
    // 暂停与试探中标黄，学习期用默认颜色
    warn: key.state !== 'learning',
  }
}

// quotaProbeLines 为各入口的额度试探行（默认地址、/ultra、/pro 分别显示在普通、Ultra、Pro 的 Worker 行下面，模型过载行之后）
const quotaProbeLines = computed(() => {
  const lines: Record<WorkerPartition, ReturnType<typeof quotaProbeLine>[]> = {
    normal: [],
    ultra: [],
    pro: [],
  }
  for (const key of quotaProbeKeys.value) {
    lines[quotaProbeSection(key)].push(quotaProbeLine(key))
  }
  return lines
})

// limitedEgress 为侧栏的出口限流行：只显示判定成立（limited，黄色）或已撤销（rejected，灰色）的出口，正常的不显示
// （服务端已只返回非正常的出口，这里仍过滤一次以兼容旧版服务端）。IP 池的端口占用、冷却与裸 429 最多的端口在 Worker 区下方的 IP 池行里，
// 两处不重复：出口行按限流判定，IP 池行按端口与会话
const limitedEgress = computed(() =>
  (status.value?.egress ?? []).filter((egress) => egress.mode !== 'normal'),
)
// egressPending 为正在撤销或恢复判定的出口编号
const egressPending = ref('')

// egressLabelText 为出口的显示名：服务端的直连标签是中文固定值，按界面语言显示；代理出口照原样（已脱敏）
function egressLabelText(egress: EgressStatus): string {
  return egress.label === '直连' ? t('app.egressDirect') : egress.label
}

// egressLine 为一个出口的侧栏文字：上游拒绝为发往上游的请求被拒的比例，本地限速拒绝为排队超限在本地返回的 429
function egressLine(egress: EgressStatus): string {
  const ratio = Math.round((egress.ratio_2m ?? 0) * 100)
  const local = egress.local_429_1m ?? 0
  const label = egressLabelText(egress)
  if (egress.mode === 'rejected') {
    const by =
      egress.rejected_by === '安全阀'
        ? t('app.egressRejectedByValve')
        : egress.rejected_by === '管理操作'
          ? t('app.egressRejectedByAdmin')
          : (egress.rejected_by ?? '')
    return tf('app.egressRejected', { label, by })
  }
  if (egress.limiter === 'suspended') {
    return tf('app.egressSuspended', { label, ratio, local })
  }
  return tf('app.egressLimited', {
    label,
    ratio,
    local,
    queued: egress.queued ?? 0,
    limit: egressLimitText(egress),
  })
}

// egressLimitText 为出口生效的限速：只取限速生效的通道（只挂 Ultra 账号的出口、普通通道已停止而 Ultra 通道仍在限速时，
// 普通通道的 limit_rpm 为 0，原先显示“限速 0/分钟”像是完全不放行）；两条通道都在限速时分别写出
function egressLimitText(egress: EgressStatus): string {
  const normal = egress.lanes?.find((lane) => lane.lane === 'normal')?.limit_rpm ?? 0
  const ultra = egress.lanes?.find((lane) => lane.lane === 'ultra')?.limit_rpm ?? 0
  if (normal > 0 && ultra > 0) return tf('app.egressLimitLanes', { normal, ultra })
  if (ultra > 0) return tf('app.egressLimitUltra', { limit: ultra })
  if (normal > 0) return tf('app.egressLimitRPM', { limit: normal })
  return t('app.egressLimitOff')
}

function egressDetail(egress: EgressStatus): string {
  if (egress.mode !== 'rejected') return t('app.egressLimitedDetail')
  const until = egress.rejected_until ? Date.parse(egress.rejected_until) : NaN
  const minutes = Number.isNaN(until) ? 30 : Math.max(1, Math.ceil((until - Date.now()) / 60000))
  return tf('app.egressRejectedDetail', { minutes })
}

// toggleEgress 撤销（限流中）或恢复（已撤销）出口的判定，按返回的最新状态刷新侧栏
async function toggleEgress(egress: EgressStatus): Promise<void> {
  egressPending.value = egress.id
  const view = viewEpoch()
  try {
    const next = await api.egressAction(
      egress.id,
      egress.mode === 'rejected' ? 'resume' : 'withdraw',
    )
    if (isCurrentView(view)) status.value = next
  } catch (error) {
    if (isCurrentView(view)) showNotice(messageOf(error), 'error')
  } finally {
    if (isCurrentView(view)) egressPending.value = ''
  }
}

// navBadge 在导航项旁显示账户就绪数、活动请求数，以及“资料与家庭组”旁要处理的家庭组数（红或黄底，见 navBadgeTone）
function navBadge(id: TabID): string {
  if (id === 'vault') {
    const count = familySummary.value.red + familySummary.value.yellow
    return count > 0 ? String(count) : ''
  }
  if (status.value === null) return ''
  if (id === 'accounts') return `${status.value.accounts.ready}/${status.value.accounts.total}`
  if (id === 'requests' && status.value.active_requests > 0) {
    return String(status.value.active_requests)
  }
  return ''
}

// navBadgeTone 为导航徽标的底色：家庭组有已掉档的为红、只有要核对的为黄；其余照旧
function navBadgeTone(id: TabID): string {
  if (id !== 'vault') return 'bg-black/20 opacity-80'
  return familySummary.value.red > 0 ? 'bg-red-600 text-white' : 'bg-amber-400 text-black'
}

const statusTextColor = computed(() => {
  if (serviceState.value === 'running') return 'text-green-400'
  if (switching.value) return 'text-cyan-300'
  return 'text-gray-500'
})

// messageOf 统一呈现服务端错误内容
function messageOf(error: unknown): string {
  return error instanceof Error ? error.message : t('common.error')
}

// showNotice 显示一次操作结果：成功提示约 3.2 秒后自动关闭；错误提示一直保留，直到手动关闭或被下一条提示替换。
// 新提示总是先折叠显示
function showNotice(message: string, tone: 'success' | 'error'): void {
  notice.message = message
  notice.tone = tone
  noticeExpanded.value = false
  clearNoticeTimer()
  if (tone === 'success') noticeTimer = window.setTimeout(closeNotice, 3200)
}

// closeNotice 关闭当前提示
function closeNotice(): void {
  clearNoticeTimer()
  notice.message = ''
  noticeExpanded.value = false
}

function clearNoticeTimer(): void {
  if (noticeTimer !== undefined) window.clearTimeout(noticeTimer)
  noticeTimer = undefined
}

// toggleNotice 展开或收起提示全文；展开后不再自动关闭，读完由用户关闭
function toggleNotice(): void {
  noticeExpanded.value = !noticeExpanded.value
  if (noticeExpanded.value) clearNoticeTimer()
}

// measureNotice 在折叠状态下判断正文是否超过三行（line-clamp 截断后 scrollHeight 大于 clientHeight）；展开时保留上次结果
function measureNotice(): void {
  const element = noticeBody.value
  if (element === null || noticeExpanded.value) return
  noticeClipped.value = element.scrollHeight - element.clientHeight > 1
}

watch(() => notice.message, measureNotice, { flush: 'post' })
// 提示框宽度随窗口变化（窄屏占满一行），宽度变化后重新判断是否超过三行
watch(noticeBody, (element, _previous, onCleanup) => {
  if (element === null || typeof ResizeObserver === 'undefined') return
  const observer = new ResizeObserver(measureNotice)
  observer.observe(element)
  onCleanup(() => observer.disconnect())
})

// 页面文件载入失败而有未保存的输入、没有自动刷新时，提示手动刷新（错误提示一直保留）
watch(assetReloadBlocked, () => {
  showNotice(t('app.assetReloadBlocked'), 'error')
})

let statusTimer: number | undefined

// pollStatus 定时刷新状态（Worker 数量变化不会单独推送事件）；失败时保留上一次状态并提示连接异常
let statusPolling = false
const statusUnreachable = ref(false)
// statusReason 为查看节点时没有读到状态的原因（看不出回答来自节点、节点连不上等）；本机与连不上这台服务时为空
const statusReason = ref('')
const eventsState = ref<EventsState>('open')

async function pollStatus(): Promise<void> {
  // 上一次还没返回时跳过本次，避免服务繁忙时请求越积越多
  if (document.visibilityState !== 'visible' || statusPolling) return
  statusPolling = true
  const view = viewEpoch()
  try {
    const next = await api.status()
    if (!isCurrentView(view)) return
    status.value = next
    statusUnreachable.value = false
  } catch (error) {
    // 网络抖动时保持现有显示，同时提示显示的是上一次的状态
    if (!isCurrentView(view)) return
    statusUnreachable.value = true
    statusReason.value = nodeView.value === '' || error instanceof TypeError ? '' : messageOf(error)
  } finally {
    if (isCurrentView(view)) statusPolling = false
  }
}

// 下面各个读取（与启动、停止）都先记下视图序号，结果回来时已经切到别的服务器就丢掉（见 clusterView.ts 的 isCurrentView）
async function loadStatus(): Promise<void> {
  const view = viewEpoch()
  try {
    const next = await api.status()
    if (isCurrentView(view)) status.value = next
  } catch {
    if (isCurrentView(view)) status.value = null
  }
}

// loadAccounts 读取账户列表，返回读取是否成功
async function loadAccounts(): Promise<boolean> {
  loading.accounts = accounts.value.length === 0
  errors.accounts = ''
  const epoch = accountsVersion.epoch
  const view = viewEpoch()
  try {
    const { list, seq } = await api.accounts()
    if (!isCurrentView(view)) return false
    // 比本地这份旧的（推送已经更新）或事件流在读取期间重新连接过的结果不采用
    if (acceptFetched(accountsVersion, seq, epoch)) accounts.value = list
    return true
  } catch (error) {
    if (isCurrentView(view)) errors.accounts = messageOf(error)
    return false
  } finally {
    if (isCurrentView(view)) loading.accounts = false
  }
}

async function loadAccountData(): Promise<void> {
  await Promise.all([loadAccounts(), loadModels(), loadStatus()])
}

async function loadModels(): Promise<void> {
  loading.models = models.value.length === 0
  errors.models = ''
  const view = viewEpoch()
  try {
    const list = await api.models()
    if (isCurrentView(view)) models.value = list
  } catch (error) {
    if (isCurrentView(view)) errors.models = messageOf(error)
  } finally {
    if (isCurrentView(view)) loading.models = false
  }
}

// loadCooldowns 读取冷却列表，返回读取是否成功
async function loadCooldowns(): Promise<boolean> {
  loading.cooldowns = cooldowns.value.length === 0
  errors.cooldowns = ''
  const epoch = cooldownsVersion.epoch
  const view = viewEpoch()
  try {
    const { list, seq } = await api.cooldowns()
    if (!isCurrentView(view)) return false
    if (acceptFetched(cooldownsVersion, seq, epoch)) cooldowns.value = list
    return true
  } catch (error) {
    if (isCurrentView(view)) errors.cooldowns = messageOf(error)
    return false
  } finally {
    if (isCurrentView(view)) loading.cooldowns = false
  }
}

// resync 在增量接不上（断档或对不上）时重新读取整份：同一时间只读一次，读取期间收到的接不上的增量先存着，读完按到达顺序交回
// deliver 重新处理：版本号不大于读到的丢弃，接得上的合并，仍然接不上的（读取之后又断档）再读一次（规则见 adminFeed.ts 的
// requestResync、resyncDone）。load 意外抛错时按读取失败结束，之后的断档照常再要求
async function resync<D>(
  version: ListVersion<D>,
  load: () => Promise<boolean>,
  deliver: (seq: number, delta: D) => void,
): Promise<void> {
  if (!requestResync(version)) return
  let ok = false
  try {
    ok = await load()
  } finally {
    for (const queued of resyncDone(version, ok)) deliver(queued.seq, queued.delta)
  }
}

// receiveAccounts 处理账户列表的一份增量（事件流收到的，或补全的读取结束后交回的）：合并出新数组再整体换上（没变的账户沿用原对象），
// 只看数组引用的监听照常触发
function receiveAccounts(seq: number, delta: AccountsDelta): void {
  const merged = receiveAccountsDelta(accountsVersion, toRaw(accounts.value), seq, delta)
  if (merged === 'resync') void resync(accountsVersion, loadAccounts, receiveAccounts)
  else if (Array.isArray(merged)) accounts.value = merged
}

// receiveCooldowns 处理冷却列表的一份增量，同 receiveAccounts
function receiveCooldowns(seq: number, delta: CooldownsDelta): void {
  const merged = receiveCooldownsDelta(cooldownsVersion, toRaw(cooldowns.value), seq, delta)
  if (merged === 'resync') void resync(cooldownsVersion, loadCooldowns, receiveCooldowns)
  else if (Array.isArray(merged)) cooldowns.value = merged
}

async function loadRequests(): Promise<void> {
  loading.requests = requests.value.length === 0
  errors.requests = ''
  const view = viewEpoch()
  try {
    const list = await api.requests()
    if (isCurrentView(view)) requests.value = list
  } catch (error) {
    if (isCurrentView(view)) errors.requests = messageOf(error)
  } finally {
    if (isCurrentView(view)) loading.requests = false
  }
}

async function loadRequestData(): Promise<void> {
  await Promise.all([loadRequests(), loadCooldowns()])
}

async function loadConfig(): Promise<void> {
  loading.config = config.value === null
  errors.config = ''
  const view = viewEpoch()
  try {
    const next = await api.config()
    if (isCurrentView(view)) config.value = next
  } catch (error) {
    if (isCurrentView(view)) errors.config = messageOf(error)
  } finally {
    if (isCurrentView(view)) loading.config = false
  }
}

async function refreshAll(): Promise<void> {
  await Promise.all([
    loadStatus(),
    loadAccounts(),
    loadModels(),
    loadCooldowns(),
    loadRequests(),
    loadConfig(),
  ])
}

async function startService(): Promise<void> {
  startPending.value = true
  launchCancellationRequested.value = false
  const view = viewEpoch()
  try {
    const next = await api.startService()
    if (!isCurrentView(view)) return
    status.value = next
    if (launchCancellationRequested.value || status.value.state !== 'RUNNING') return
    showNotice(t('app.start'), 'success')
    await Promise.all([loadAccounts(), loadModels(), loadCooldowns()])
  } catch (error) {
    if (!isCurrentView(view)) return
    if (!launchCancellationRequested.value) showNotice(messageOf(error), 'error')
    await loadStatus()
  } finally {
    if (isCurrentView(view)) startPending.value = false
  }
}

async function stopService(): Promise<void> {
  launchCancellationRequested.value = serviceState.value === 'launching'
  stopPending.value = true
  const view = viewEpoch()
  try {
    const next = await api.stopService()
    if (!isCurrentView(view)) return
    status.value = next
    showNotice(t('app.stop'), 'success')
    await Promise.all([loadAccounts(), loadModels(), loadCooldowns(), loadRequests()])
  } catch (error) {
    if (!isCurrentView(view)) return
    showNotice(messageOf(error), 'error')
    await loadStatus()
  } finally {
    if (isCurrentView(view)) stopPending.value = false
  }
}

let pendingLogs: AdminLog[] = []
let logFlushTimer: number | undefined

function flushLogs(): void {
  logFlushTimer = undefined
  if (pendingLogs.length === 0) return
  logs.value.push(...pendingLogs)
  pendingLogs = []
  if (logs.value.length > LOG_LIMIT) logs.value.splice(0, logs.value.length - LOG_LIMIT)
}

// dropLogs 清空页面上的日志（含还没刷出来的）
function dropLogs(): void {
  pendingLogs = []
  if (logFlushTimer !== undefined) {
    window.clearTimeout(logFlushTimer)
    logFlushTimer = undefined
  }
  logs.value = []
}

async function clearLogs(): Promise<void> {
  const view = viewEpoch()
  try {
    await api.clearLogs()
    if (isCurrentView(view)) dropLogs()
  } catch (error) {
    if (isCurrentView(view)) showNotice(messageOf(error), 'error')
  }
}

function replaceByID<T extends { id: string }>(items: T[], incoming: T): void {
  const index = items.findIndex((item) => item.id === incoming.id)
  if (index === -1) items.unshift(incoming)
  else items[index] = incoming
}

// trimRequests 请求事件包括已结束的请求，原先列表只增不减；超过上限时从最早的已结束请求开始丢弃
function trimRequests(items: RequestSummary[]): void {
  for (let index = items.length - 1; index >= 0 && items.length > REQUEST_LIMIT; index--) {
    const state = items[index]!.state
    if (state !== 'queued' && state !== 'running') items.splice(index, 1)
  }
}

function handleAdminEvent(event: AdminEvent): void {
  if (event.type === 'status') {
    status.value = event.data
    return
  }
  if (event.type === 'log') {
    pendingLogs.push(event.data)
    if (logFlushTimer === undefined) {
      logFlushTimer = window.setTimeout(flushLogs, 120)
    }
    return
  }
  if (event.type === 'accounts') {
    if (acceptFull(accountsVersion, event.seq)) accounts.value = event.data.accounts
    return
  }
  if (event.type === 'accounts_delta') {
    receiveAccounts(event.seq, event.data)
    return
  }
  if (event.type === 'models') {
    models.value = event.data.models
    return
  }
  if (event.type === 'cooldowns') {
    if (acceptFull(cooldownsVersion, event.seq)) cooldowns.value = event.data
    return
  }
  if (event.type === 'cooldowns_delta') {
    receiveCooldowns(event.seq, event.data)
    return
  }
  if (event.type === 'cluster') {
    onClusterEvent()
    return
  }
  replaceByID(requests.value, event.data)
  trimRequests(requests.value)
}

// 资料与家庭组：账户页、资料页之间的跳转请求（切页签后各自在挂载时读取筛选）；操作结果的提示走这里；
// 有没导入的草稿或资料编辑框开着时，页面文件更新后不自动刷新（草稿只在内存，刷新就丢）
watch(
  () => vaultNav.tab,
  async (tab) => {
    if (tab === null) return
    vaultNav.tab = null
    if (tab === 'vault' && nodeView.value !== '') {
      // 资料与家庭组只在主控上：先回到本机
      await switchNodeView('')
      if (nodeView.value !== '') return
    }
    currentTab.value = tab
  },
)
setVaultNoticeHandler(showNotice)
useUnsavedGuard(() => vaultDraftDirty() || profileEditor.open)

// 家庭组到期提醒（设计第四节 4.2）：App 一直持有账户列表，按它算各组的分类与到期状态（与账户页、资料页同一份算法，useFamilyStatus）。
// 侧栏提示条哪个页签都看得到：有已掉档（红）时红底、不能关；只有要核对（黄）时黄底，可以“今天不再提示”（只记在这台浏览器，
// 第二天或要处理的组有变化时重新出现）；“去查看”打开资料页的家庭组卡片并筛“要处理”；生成服务没在运行时加一句权益不会刷新。
// 数据由 startVaultBackgroundRefresh 在挂载时拉一次、之后每 15 分钟与窗口回到前台时刷新（只走本机管理接口）
const FAMILY_BANNER_STORAGE_KEY = 'aistudio2api_family_banner_dismissed'
const familyBannerDismissed = ref(readStorage(FAMILY_BANNER_STORAGE_KEY))
const appAccountIndex = useAccountIndex(() => accounts.value)
const appFamilyStatus = useFamilyStatus(
  () => appAccountIndex.value.byEmail,
  () => !loading.accounts && !(errors.accounts !== '' && accounts.value.length === 0),
)
const familySummary = computed(() => attentionSummary(appFamilyStatus.value))
const familyBanner = computed(() => {
  // 查看节点时不提示：家庭组资料是主控的，而这时的账户列表是节点的，按它算出来的权益与到期都不对
  if (nodeView.value !== '') return null
  const summary = familySummary.value
  if (!bannerVisible(summary, familyBannerDismissed.value, familyToday.value)) return null
  const parts: string[] = []
  if (summary.red > 0) parts.push(tf('family.bannerRed', { count: summary.red }))
  if (summary.yellow > 0) parts.push(tf('family.bannerYellow', { count: summary.yellow }))
  return {
    red: summary.red > 0,
    text: tf('family.bannerTitle', { detail: parts.join(' · ') }),
    stopped: serviceState.value !== 'running',
  }
})

function dismissFamilyBanner(): void {
  const key = bannerDismissKey(familySummary.value, familyToday.value)
  familyBannerDismissed.value = key
  writeStorage(FAMILY_BANNER_STORAGE_KEY, key)
}

function openFamilyAttention(): void {
  openVaultView({ sub: 'families', familyFilter: 'expiry:attention' })
}
let stopVaultBackground: (() => void) | undefined

// resetFeed 清掉由事件流累积的内容：新连接的第一份账户列表与冷却列表一定是整份，清空版本号（服务重启后版本号重新起算，
// 换了服务器更是另一套）
function resetFeed(): void {
  resetListVersion(accountsVersion)
  resetListVersion(cooldownsVersion)
  dropLogs()
  requests.value = []
}

// connectEvents 按当前视图（重新）建立事件流，原来的先关闭。本机照旧由浏览器自己重连。查看节点时一断开就关掉，每 EVENTS_RETRY_MS
// 重新建立一次，建立之前先确认这台仍是主控（requireController，不是时随即回到本机）：主控模式在别处关闭之后，浏览器自己重连上的是
// 本机的事件流，而页面看不到事件流的响应头，分不出来
const EVENTS_RETRY_MS = 5000
let eventsRetryTimer: number | undefined
function closeEvents(): void {
  window.clearTimeout(eventsRetryTimer)
  eventConnection?.close()
  eventConnection = undefined
}
async function connectEvents(): Promise<void> {
  closeEvents()
  const view = viewEpoch()
  if (nodeView.value !== '') {
    try {
      await requireController()
    } catch {
      if (isCurrentView(view)) retryEvents()
      return
    }
    if (!isCurrentView(view)) return
  }
  eventConnection = openAdminEvents(
    (event) => {
      if (isCurrentView(view)) handleAdminEvent(event)
    },
    () => {
      if (isCurrentView(view)) resetFeed()
    },
    (state) => {
      if (!isCurrentView(view)) return
      if (state === 'open' || nodeView.value === '') {
        eventsState.value = state
        return
      }
      retryEvents()
      // 断开多半是节点断线，也可能是主控模式关闭了：马上确认一次，不等下一次重连
      void requireController().catch(() => {})
    },
  )
}
function retryEvents(): void {
  closeEvents()
  eventsState.value = 'reconnecting'
  eventsRetryTimer = window.setTimeout(() => void connectEvents(), EVENTS_RETRY_MS)
}

// resetView 把页面上的数据清回刚打开时的样子（换了服务器，原来的都不是这一台的）；之前发出的请求的结果由视图序号挡掉
function resetView(): void {
  resetFeed()
  resetServerClock()
  status.value = null
  accounts.value = []
  models.value = []
  cooldowns.value = []
  config.value = null
  Object.assign(loading, {
    accounts: true,
    models: true,
    requests: true,
    cooldowns: true,
    config: true,
  })
  Object.assign(errors, { accounts: '', models: '', requests: '', cooldowns: '', config: '' })
  startPending.value = false
  stopPending.value = false
  launchCancellationRequested.value = false
  egressPending.value = ''
  statusPolling = false
  statusUnreachable.value = false
  eventsState.value = 'open'
}

// switchNodeView 换要查看的服务器（id 为空是本机）。请求发给哪台在发出时才定，所以先等在途的写操作做完：批量操作剩下的账户、
// 卸载面板时补发的自动保存，换了之后再发就到了另一台服务器上；几秒内没做完就不换。面板在切换之间卸载（KeepAlive 里的
// API 试用除外），之后按新的服务器重新读取。force 为主控模式已经关闭：服务端不再认节点，回到本机（正在进行的切换让给它），没有
// 做完的写操作至多等 5 秒，剩下的由 bulk.ts 与 requireCurrentView 停下
let switchRun = 0
async function switchNodeView(id: string, force = false): Promise<void> {
  if (id === nodeView.value || (viewBusy.value && !force)) return
  const run = ++switchRun
  viewBusy.value = true
  try {
    const idle = force || (await waitPendingWrites())
    if (run !== switchRun) return
    if (!idle) {
      showNotice(t('nodeView.switchBlocked'), 'error')
      return
    }
    settleConfirm(false)
    viewHidden.value = true
    await nextTick()
    const settled = await waitPendingWrites()
    if (run !== switchRun) return
    if (!settled && !force) {
      showNotice(t('nodeView.switchBlocked'), 'error')
      return
    }
    // 等的时候主控模式关闭了：没有节点可看
    if (id !== '' && clusterMode.value !== 'controller') return
    // 等的时候到的试算结果可能又打开了确认框，内容是原来那台的
    settleConfirm(false)
    closeEvents()
    setClusterNode(id)
    nodeView.value = id
    resetView()
  } finally {
    if (run === switchRun) {
      viewHidden.value = false
      viewBusy.value = false
    }
  }
  const view = viewEpoch()
  await refreshAll()
  if (isCurrentView(view)) await connectEvents()
}

// 正在查看的节点从列表里没有了（在别处删掉了）：回到本机
watch(clusterNodes, async (value) => {
  if (nodeView.value === '' || value === null) return
  if (value.nodes.some((node) => node.id === nodeView.value)) return
  await switchNodeView('')
  if (nodeView.value === '') showNotice(t('nodeView.gone'), 'error')
})

onMounted(async () => {
  document.title = t('app.title')
  stopVaultBackground = startVaultBackgroundRefresh()
  statusTimer = window.setInterval(() => void pollStatus(), 3000)
  void loadCluster()
  const view = viewEpoch()
  await refreshAll()
  if (isCurrentView(view)) await connectEvents()
})

watch(locale, () => {
  document.title = t('app.title')
})

onUnmounted(() => {
  stopVaultBackground?.()
  closeEvents()
  if (statusTimer !== undefined) window.clearInterval(statusTimer)
  if (logFlushTimer !== undefined) window.clearTimeout(logFlushTimer)
  clearNoticeTimer()
})
</script>

<template>
  <div class="flex h-full w-full flex-col md:flex-row">
    <aside
      class="flex min-w-0 w-full shrink-0 flex-col border-b border-[#30363d] bg-[#161b22] md:w-56 md:border-r md:border-b-0"
    >
      <div class="flex h-14 items-center justify-between gap-2 border-b border-[#30363d] px-4">
        <div class="flex min-w-0 items-center gap-2">
          <div class="h-3 w-3 shrink-0 rounded-full" :class="statusColor"></div>
          <h1 class="truncate text-lg font-bold text-white" title="AI Studio Proxy">AI Studio Proxy</h1>
        </div>
        <div class="group relative">
          <button
            class="flex shrink-0 items-center gap-1 whitespace-nowrap rounded border border-gray-700 px-1.5 py-0.5 font-mono text-xs text-gray-500 transition hover:text-white"
            type="button"
          >
            {{ locale }}
            <UiIcon name="chevronDown" :size="12" />
          </button>
          <div class="absolute top-full right-0 z-50 hidden pt-1 group-hover:block">
            <div class="overflow-hidden rounded border border-[#30363d] bg-[#161b22] shadow-xl">
              <button
                v-for="item in availableLocales"
                :key="item.code"
                class="block w-full px-4 py-2 text-left text-xs whitespace-nowrap text-gray-300 hover:bg-blue-600 hover:text-white"
                type="button"
                @click="setLocale(item.code)"
              >
                {{ item.label }}
              </button>
            </div>
          </div>
        </div>
      </div>

      <nav
        class="flex w-full min-w-0 flex-none gap-1 overflow-x-auto p-2 md:flex-1 md:flex-col md:space-y-1"
      >
        <button
          v-for="item in navigation"
          :key="item.id"
          :class="[
            'flex w-auto shrink-0 items-center gap-2 rounded-md px-3 py-2 text-left whitespace-nowrap transition md:w-full',
            currentTab === item.id
              ? 'bg-blue-600 text-white'
              : 'text-gray-400 hover:bg-[#21262d] hover:text-white',
          ]"
          type="button"
          @click="currentTab = item.id"
        >
          <UiIcon :name="item.icon" :size="16" />
          {{ t(item.label) }}
          <span
            v-if="navBadge(item.id) !== ''"
            class="ml-auto rounded px-1.5 font-mono text-[11px] leading-5"
            :class="navBadgeTone(item.id)"
            :aria-label="
              item.id === 'vault'
                ? tf('family.navAttention', { count: navBadge(item.id) })
                : undefined
            "
            :data-testid="item.id === 'vault' ? 'nav-family-attention' : undefined"
          >
            {{ navBadge(item.id) }}
          </span>
        </button>
      </nav>

      <div
        class="relative min-w-0 overflow-hidden border-t border-[#30363d] p-2 md:p-4"
        :class="switching ? 'launching-shell' : ''"
      >
        <div v-if="switching" class="launching-scan" aria-hidden="true"></div>
        <!-- 坏 IP（会话）过多、已停止自动换：红色、不可关闭，点“去处理”打开设置页的 IP 池分组；悬停看停止时间与计数 -->
        <div
          v-if="proxyPoolAutoNotice"
          v-tooltip="proxyPoolAutoNotice.detail"
          class="mb-3 rounded border border-red-500/50 bg-red-500/15 px-2 py-1.5 text-[11px] leading-4 text-red-200"
          role="alert"
          data-testid="proxy-pool-auto-halted-notice"
        >
          <p class="font-bold break-words">
            {{ proxyPoolAutoNotice.text }}
            <button
              v-if="nodeView === ''"
              type="button"
              class="whitespace-nowrap font-normal text-red-100 underline underline-offset-2 hover:text-white"
              data-testid="proxy-pool-auto-halted-open"
              @click="openProxyPoolSettings"
            >
              {{ t('app.proxyPoolAutoHaltedOpen') }}
            </button>
          </p>
        </div>
        <!-- PRO_POOL 默认开启的升级提示：可关闭，点“去设置”打开设置页并滚动到 Pro 号池分组；悬停看完整说明 -->
        <div
          v-if="proPoolNotice"
          v-tooltip="proPoolNotice.detail"
          class="mb-3 rounded border border-amber-500/40 bg-amber-500/10 px-2 py-1.5 text-[11px] leading-4 text-amber-200"
          role="status"
          data-testid="pro-pool-notice"
        >
          <div class="flex items-start gap-1">
            <span class="min-w-0 flex-1 font-bold break-words">{{ t('app.proPoolNoticeTitle') }}</span>
            <button
              type="button"
              class="shrink-0 rounded p-0.5 text-amber-300 transition hover:bg-amber-500/20 hover:text-white"
              :aria-label="t('app.proPoolNoticeDismiss')"
              :title="t('app.proPoolNoticeDismiss')"
              data-testid="pro-pool-notice-dismiss"
              @click="dismissProPoolNotice(proPoolNotice.key)"
            >
              <UiIcon name="close" :size="12" />
            </button>
          </div>
          <p class="break-words">
            {{ proPoolNotice.text }}
            <button
              type="button"
              class="whitespace-nowrap text-amber-100 underline underline-offset-2 hover:text-white"
              data-testid="pro-pool-notice-open"
              @click="openProPoolSettings"
            >
              {{ t('app.proPoolNoticeOpen') }}
            </button>
          </p>
        </div>
        <!-- 家庭组到期提醒：红（已掉档）不可关闭，黄（要核对）可“今天不再提示”；“去查看”打开家庭组卡片并筛“要处理” -->
        <div
          v-if="familyBanner"
          v-tooltip="t('family.bannerHelp')"
          class="mb-3 rounded border px-2 py-1.5 text-[11px] leading-4"
          :class="
            familyBanner.red
              ? 'border-red-500/50 bg-red-500/15 text-red-200'
              : 'border-amber-500/40 bg-amber-500/10 text-amber-200'
          "
          :role="familyBanner.red ? 'alert' : 'status'"
          data-testid="family-banner"
          :data-tone="familyBanner.red ? 'red' : 'yellow'"
        >
          <div class="flex items-start gap-1">
            <p class="min-w-0 flex-1 font-bold break-words">
              {{ familyBanner.text }}
              <button
                type="button"
                class="whitespace-nowrap font-normal underline underline-offset-2 hover:text-white"
                data-testid="family-banner-open"
                @click="openFamilyAttention"
              >
                {{ t('family.bannerOpen') }} ›
              </button>
            </p>
            <button
              v-if="!familyBanner.red"
              type="button"
              class="shrink-0 rounded p-0.5 text-amber-300 transition hover:bg-amber-500/20 hover:text-white"
              :aria-label="t('family.bannerDismiss')"
              :title="t('family.bannerDismiss')"
              data-testid="family-banner-dismiss"
              @click="dismissFamilyBanner"
            >
              <UiIcon name="close" :size="12" />
            </button>
          </div>
          <p v-if="familyBanner.stopped" class="mt-0.5 break-words font-normal">
            {{ t('family.bannerServiceStopped') }}
          </p>
        </div>
        <div class="mb-2 text-xs text-gray-500">{{ t('app.status') }}</div>
        <div class="mb-1 flex items-center justify-between">
          <span class="font-mono font-bold" :class="statusTextColor" data-testid="sidebar-state">
            {{ serviceState.toUpperCase() }}
          </span>
          <span
            v-tooltip="status?.version || ''"
            class="max-w-[65%] truncate font-mono text-xs text-gray-500"
          >
            {{ status?.version || '—' }}
          </span>
        </div>
        <!-- 启动、停止步骤与已用时间（服务端时钟）：步骤名过长时换行，悬停看步骤说明；已用时间不换行，与第一行对齐 -->
        <div
          v-if="transitionLine"
          v-tooltip="`${transitionLine.step} — ${transitionLine.detail}`"
          class="mb-1 flex min-w-0 items-baseline justify-between gap-2 text-xs"
          :class="statusTextColor"
          data-testid="sidebar-transition"
        >
          <span class="min-w-0 break-words">{{ transitionLine.step }}</span>
          <span class="shrink-0 font-mono text-[11px] text-gray-400 tabular-nums">{{
            transitionLine.elapsed
          }}</span>
        </div>
        <!-- 生成服务已在运行、首轮预热还在后台进行：哪些分区的请求在等首个 Worker 与首轮预热已进行的时间 -->
        <div
          v-else-if="firstWarmLine"
          v-tooltip="t('app.firstWarmDetail')"
          class="mb-1 text-xs"
          data-testid="sidebar-first-warm"
        >
          <div class="flex min-w-0 items-baseline justify-between gap-2 text-cyan-300">
            <span class="min-w-0 truncate">{{ t('app.firstWarm') }}</span>
            <span class="shrink-0 font-mono text-[11px] text-gray-400 tabular-nums">{{
              firstWarmLine.elapsed
            }}</span>
          </div>
          <div class="break-words text-[11px] text-gray-400">{{ firstWarmLine.pools }}</div>
        </div>
        <div v-if="status" class="mb-3 space-y-0.5 font-mono text-[11px] text-gray-500">
          <div>
            {{ tf('app.readyOf', { ready: status.accounts.ready, total: status.accounts.total }) }}
          </div>
          <div>{{ tf('app.activeRequests', { count: status.active_requests }) }}</div>
          <div v-if="status.workers" class="flex items-center gap-2">
            <span>{{
              tf('app.workers', { warm: status.workers.warm, target: status.workers.target })
            }}</span>
            <span v-if="status.workers.starting > 0" class="text-cyan-300">
              {{ tf('app.workersStarting', { count: status.workers.starting }) }}
            </span>
          </div>
          <div
            v-if="status.workers"
            :class="(status.workers.occupied ?? 0) >= status.workers.max ? 'text-yellow-400' : ''"
          >
            {{
              tf('app.workerCapacity', {
                occupied: status.workers.occupied ?? 0,
                max: status.workers.max,
              })
            }}
          </div>
          <div
            v-if="
              status.workers &&
              ((status.workers.dead ?? 0) > 0 ||
                (status.workers.draining ?? 0) > 0 ||
                (status.workers.unschedulable ?? 0) > 0)
            "
            class="flex items-center gap-2 text-yellow-400"
          >
            <span
              v-if="(status.workers.dead ?? 0) > 0 || (status.workers.draining ?? 0) > 0"
              v-tooltip="t('app.workersDeadDetail')"
            >
              {{ tf('app.workersDead', { count: status.workers.dead ?? 0 }) }}
            </span>
            <span
              v-if="(status.workers.draining ?? 0) > 0"
              v-tooltip="t('app.workersDrainingDetail')"
              class="text-cyan-300"
            >
              {{ tf('app.workersDraining', { count: status.workers.draining ?? 0 }) }}
            </span>
            <span
              v-if="(status.workers.unschedulable ?? 0) > 0"
              v-tooltip="t('app.workersUnschedulableDetail')"
            >
              {{ tf('app.workersUnschedulable', { count: status.workers.unschedulable ?? 0 }) }}
            </span>
          </div>
          <!-- 平均调用：窄侧栏里按段换行，不截断 -->
          <div
            v-for="line in balancedLines"
            :key="`balanced:${line.key}`"
            v-tooltip="line.detail"
            class="flex flex-wrap items-baseline gap-x-1"
            :class="
              line.paused
                ? 'text-yellow-400'
                : line.key === 'ultra'
                  ? 'text-fuchsia-300'
                  : line.key === 'pro'
                    ? 'text-sky-300'
                    : 'text-emerald-300'
            "
          >
            <span
              v-for="(segment, index) in line.segments"
              :key="index"
              class="max-w-full min-w-0 break-words"
              >{{ index > 0 ? `· ${segment}` : segment }}</span
            >
          </div>
          <!-- 模型名过长时数量换到下一行，不被截断 -->
          <div
            v-for="supply in primarySupply"
            :key="supply.model"
            v-tooltip="tf('app.primarySupplyDetail', { model: supply.model })"
            class="flex flex-wrap items-baseline gap-x-1"
            :class="supply.standby === 0 ? 'text-yellow-400' : ''"
          >
            <span class="max-w-full min-w-0 truncate">
              {{ tf('app.primarySupplyModel', { model: supply.model }) }}
            </span>
            <span class="whitespace-nowrap">
              {{
                tf('app.primarySupply', {
                  warm: supply.warm,
                  cooling: supply.cooling ?? 0,
                  standby: supply.standbyLabel,
                })
              }}
            </span>
          </div>
          <div
            v-for="line in overloadLines.normal"
            :key="`overload:${line.key}`"
            v-tooltip="line.detail"
            class="flex flex-wrap items-baseline gap-x-1 text-yellow-400"
            data-testid="sidebar-overload"
          >
            <span class="max-w-full min-w-0 truncate">{{ line.label }}</span>
            <span class="whitespace-nowrap">{{ line.text }}</span>
          </div>
          <div
            v-for="line in quotaProbeLines.normal"
            :key="line.key"
            v-tooltip="line.detail"
            class="flex flex-wrap items-baseline gap-x-1"
            :class="line.warn ? 'text-yellow-400' : ''"
            data-testid="sidebar-quota-probe"
          >
            <span class="max-w-full min-w-0 truncate">{{ line.label }}</span>
            <span class="whitespace-nowrap">{{ line.text }}</span>
          </div>
          <div
            v-for="egress in limitedEgress"
            :key="`egress:${egress.id}`"
            v-tooltip="egressDetail(egress)"
            class="flex flex-wrap items-baseline gap-x-1"
            :class="egress.mode === 'rejected' ? 'text-gray-500' : 'text-yellow-400'"
          >
            <span class="max-w-full min-w-0 break-all">{{ egressLine(egress) }}</span>
            <button
              type="button"
              class="rounded border border-gray-600 px-1 text-[10px] text-gray-300 transition hover:bg-gray-700 disabled:opacity-50"
              :disabled="egressPending === egress.id"
              @click="toggleEgress(egress)"
            >
              {{ egress.mode === 'rejected' ? t('app.egressResume') : t('app.egressWithdraw') }}
            </button>
          </div>
          <div
            v-if="ultraWorkers"
            v-tooltip="
              tf('app.ultraWorkersDetail', {
                warm: ultraWorkers.warm,
                starting: ultraWorkers.starting,
                dead: ultraWorkers.dead ?? 0,
                draining: ultraWorkers.draining ?? 0,
                unschedulable: ultraWorkers.unschedulable ?? 0,
                target: ultraWorkers.target,
                max: ultraWorkers.max,
              })
            "
            :class="ultraWorkers.occupied >= ultraWorkers.max ? 'text-yellow-400' : 'text-fuchsia-300'"
          >
            {{ tf('app.ultraWorkers', { occupied: ultraWorkers.occupied, max: ultraWorkers.max }) }}
          </div>
          <div
            v-for="supply in ultraPrimarySupply"
            :key="`ultra:${supply.model}`"
            v-tooltip="tf('app.ultraPrimarySupplyDetail', { model: supply.model })"
            class="flex flex-wrap items-baseline gap-x-1"
            :class="supply.standby === 0 ? 'text-yellow-400' : 'text-fuchsia-300'"
          >
            <span class="max-w-full min-w-0 truncate">
              {{ tf('app.ultraPrimarySupplyModel', { model: supply.model }) }}
            </span>
            <span class="whitespace-nowrap">
              {{
                tf('app.primarySupply', {
                  warm: supply.warm,
                  cooling: supply.cooling ?? 0,
                  standby: supply.standbyLabel,
                })
              }}
            </span>
          </div>
          <div
            v-for="line in overloadLines.ultra"
            :key="`overload:${line.key}`"
            v-tooltip="line.detail"
            class="flex flex-wrap items-baseline gap-x-1 text-yellow-400"
            data-testid="sidebar-overload"
          >
            <span class="max-w-full min-w-0 truncate">{{ line.label }}</span>
            <span class="whitespace-nowrap">{{ line.text }}</span>
          </div>
          <div
            v-for="line in quotaProbeLines.ultra"
            :key="line.key"
            v-tooltip="line.detail"
            class="flex flex-wrap items-baseline gap-x-1"
            :class="line.warn ? 'text-yellow-400' : ''"
            data-testid="sidebar-quota-probe"
          >
            <span class="max-w-full min-w-0 truncate">{{ line.label }}</span>
            <span class="whitespace-nowrap">{{ line.text }}</span>
          </div>
          <div
            v-if="proWorkers"
            v-tooltip="
              tf('app.proWorkersDetail', {
                warm: proWorkers.warm,
                starting: proWorkers.starting,
                dead: proWorkers.dead ?? 0,
                draining: proWorkers.draining ?? 0,
                unschedulable: proWorkers.unschedulable ?? 0,
                target: proWorkers.target,
                max: proWorkers.max,
              })
            "
            data-testid="sidebar-pro-workers"
            :class="proWorkers.occupied >= proWorkers.max ? 'text-yellow-400' : 'text-sky-300'"
          >
            {{ tf('app.proWorkers', { occupied: proWorkers.occupied, max: proWorkers.max }) }}
          </div>
          <div
            v-for="supply in proPrimarySupply"
            :key="`pro:${supply.model}`"
            v-tooltip="tf('app.proPrimarySupplyDetail', { model: supply.model })"
            class="flex flex-wrap items-baseline gap-x-1"
            :class="supply.standby === 0 ? 'text-yellow-400' : 'text-sky-300'"
          >
            <span class="max-w-full min-w-0 truncate">
              {{ tf('app.proPrimarySupplyModel', { model: supply.model }) }}
            </span>
            <span class="whitespace-nowrap">
              {{
                tf('app.primarySupply', {
                  warm: supply.warm,
                  cooling: supply.cooling ?? 0,
                  standby: supply.standbyLabel,
                })
              }}
            </span>
          </div>
          <div
            v-for="line in overloadLines.pro"
            :key="`overload:${line.key}`"
            v-tooltip="line.detail"
            class="flex flex-wrap items-baseline gap-x-1 text-yellow-400"
            data-testid="sidebar-overload"
          >
            <span class="max-w-full min-w-0 truncate">{{ line.label }}</span>
            <span class="whitespace-nowrap">{{ line.text }}</span>
          </div>
          <div
            v-for="line in quotaProbeLines.pro"
            :key="line.key"
            v-tooltip="line.detail"
            class="flex flex-wrap items-baseline gap-x-1"
            :class="line.warn ? 'text-yellow-400' : ''"
            data-testid="sidebar-quota-probe"
          >
            <span class="max-w-full min-w-0 truncate">{{ line.label }}</span>
            <span class="whitespace-nowrap">{{ line.text }}</span>
          </div>
          <div
            v-if="extraPool"
            v-tooltip="extraPool.detail"
            data-testid="sidebar-extra-workers"
            class="break-words"
            :class="extraPool.full ? 'text-yellow-400' : 'text-emerald-300'"
          >
            {{ extraPool.text }}
          </div>
          <div
            v-if="authRecheckLine"
            v-tooltip="authRecheckLine.detail"
            class="cell-truncate"
            :class="authRecheckLine.warn ? 'text-yellow-400' : ''"
          >
            {{ authRecheckLine.text }}
          </div>
          <div
            v-if="authRecordsLine"
            v-tooltip="authRecordsLine.detail"
            class="cell-truncate"
            data-testid="sidebar-auth-records"
          >
            {{ authRecordsLine.text }}
          </div>
          <div
            v-if="driveLine"
            v-tooltip="`${driveLine.text} — ${t('app.driveDetail')}`"
            class="cell-truncate"
            :class="driveLine.warn ? 'text-yellow-400' : ''"
          >
            {{ driveLine.text }}
          </div>
          <div
            v-if="driveStorageFullLine"
            v-tooltip="`${driveStorageFullLine} — ${t('app.driveDetail')}`"
            class="cell-truncate text-yellow-400"
          >
            {{ driveStorageFullLine }}
          </div>
          <div
            v-if="catalogSyncLine"
            v-tooltip="t('app.catalogSyncDetail')"
            class="cell-truncate"
            :class="catalogSyncLine.paused ? 'text-yellow-400' : ''"
          >
            {{ catalogSyncLine.text }}
          </div>
          <template v-if="status.workers?.prewarm">
            <div v-if="status.workers.prewarm.active" class="text-cyan-300">
              {{
                tf('app.prewarmActive', {
                  inflight: status.workers.prewarm.inflight,
                  launched: status.workers.prewarm.launched,
                })
              }}
            </div>
            <div
              v-if="status.workers.prewarm.active && status.workers.prewarm.loop_age_seconds > 15"
              class="text-yellow-400"
            >
              {{ tf('app.prewarmStalled', { seconds: status.workers.prewarm.loop_age_seconds }) }}
            </div>
            <!-- 预热空闲只在运行中显示：停止步骤期间 Worker 正在关闭，不是预热没有进行 -->
            <div
              v-if="
                serviceState === 'running' &&
                !status.workers.prewarm.active &&
                status.workers.warm < status.workers.target
              "
              v-tooltip="status.workers.prewarm.reason || ''"
              class="cell-truncate"
            >
              {{ t('app.prewarmIdle')
              }}<template v-if="status.workers.prewarm.reason">
                · {{ status.workers.prewarm.reason }}</template
              >
            </div>
          </template>
          <div v-if="status.workers && status.workers.target > 0" class="progress-track mt-1">
            <div
              class="progress-bar"
              :style="{
                width: `${Math.min(100, Math.round((status.workers.warm / status.workers.target) * 100))}%`,
              }"
            ></div>
          </div>
          <div
            v-if="proxyPoolLine"
            v-tooltip="proxyPoolLine.detail"
            class="mt-1"
            :class="proxyPoolLine.warn ? 'text-yellow-400' : 'text-sky-300'"
          >
            {{ proxyPoolLine.text }}
          </div>
        </div>
        <div v-else class="mb-3"></div>
        <button
          v-if="serviceState === 'stopped'"
          class="flex w-full items-center justify-center gap-2 rounded bg-green-600 py-2 font-bold text-white shadow transition hover:bg-green-500 disabled:opacity-50"
          type="button"
          :disabled="startPending || stopPending"
          @click="startService"
        >
          <UiIcon :name="startPending ? 'spinner' : 'play'" :size="16" />
          {{ t('app.start') }}
        </button>
        <!-- 停止步骤进行中（其他管理页发起的停止或启动失败的清理）时停止按钮不可点 -->
        <button
          v-else-if="serviceState !== 'unavailable'"
          class="flex w-full items-center justify-center gap-2 rounded bg-red-600 py-2 font-bold text-white shadow transition hover:bg-red-500 disabled:opacity-50"
          type="button"
          :disabled="stopPending || serviceState === 'stopping'"
          @click="stopService"
        >
          <UiIcon
            :name="stopPending || serviceState === 'stopping' ? 'spinner' : 'stop'"
            :size="16"
          />
          {{ t('app.stop') }}
        </button>
      </div>
    </aside>

    <main class="flex min-w-0 flex-1 flex-col bg-[#0d1117]">
      <!-- 多服务器：主控上为节点选择与“正在查看节点”，节点自己的管理页为一行说明；单机什么都没有 -->
      <NodeSelector
        v-if="clusterMode === 'controller'"
        :nodes="clusterNodes?.nodes ?? []"
        :current="nodeView"
        :busy="viewBusy"
        @switch="switchNodeView"
      />
      <ClusterBanner
        v-if="clusterSummary.mode === 'node' || nodeView !== ''"
        :node-page="clusterSummary.mode === 'node'"
        :node="clusterSummary.mode === 'node' ? clusterSummary.nodeID : (viewedNode?.name ?? nodeView)"
        :busy="viewBusy"
        @back="switchNodeView('')"
      />
      <div
        v-if="eventsState !== 'open' || statusUnreachable"
        class="flex items-center gap-2 border-b border-yellow-700/60 bg-yellow-900/30 px-4 py-2 text-sm text-yellow-200"
        role="status"
      >
        <UiIcon :name="eventsState === 'reconnecting' ? 'spinner' : 'info'" :size="14" />
        <span v-if="eventsState === 'closed'">{{ t('app.eventsClosed') }}</span>
        <span v-else-if="eventsState === 'reconnecting'">{{ t('app.eventsReconnecting') }}</span>
        <span v-else>{{ statusReason || t('app.statusUnreachable') }}</span>
      </div>
      <!-- API 试用页切走后保留组件：进行中的请求不中止，回来时结果仍在；其他面板照旧卸载。
           切换要查看的服务器时都卸载，服务器页除外：它的数据与操作总是主控自己的，开着的添加服务器向导不能丢 -->
      <KeepAlive include="PlaygroundPanel">
        <p
          v-if="viewHidden && currentTab !== 'servers'"
          class="p-8 text-sm text-gray-500"
          role="status"
        >
          {{ t('nodeView.switching') }}
        </p>
        <LogsPanel v-else-if="currentTab === 'logs'" :logs="logs" @clear="clearLogs" />
        <AccountsPanel
          v-else-if="currentTab === 'accounts'"
          :accounts="accounts"
          :loading="loading.accounts"
          :error="errors.accounts"
          :worker-sets="workerSets"
          :worker-counts="status?.workers ?? null"
          :ultra-worker-counts="status?.ultra_workers ?? null"
          :pro-worker-counts="status?.pro_workers ?? null"
          :extra-pool="status?.extra_pool ?? null"
          :proxy-pool="status?.proxy_pool ?? null"
          :cooldowns="cooldowns"
          :auth-records="status?.auth_records ?? null"
          :trial-plan="status?.trial_plan ?? null"
          @refresh="loadAccountData"
          @notice="showNotice"
        />
        <ModelsTable
          v-else-if="currentTab === 'models'"
          :models="models"
          :loading="loading.models"
          :error="errors.models"
          :trial-plan="status?.trial_plan ?? null"
        />
        <RequestsPanel
          v-else-if="currentTab === 'requests'"
          :accounts="accounts"
          :cooldowns="cooldowns"
          :requests="requests"
          :loading="loading.requests || loading.cooldowns"
          :cooldown-error="errors.cooldowns"
          :request-error="errors.requests"
          @refresh="loadRequestData"
          @notice="showNotice"
        />
        <UsagePanel
          v-else-if="currentTab === 'usage'"
          :extra-pool="status?.extra_pool !== undefined"
        />
        <NodeSettingsPanel
          v-else-if="currentTab === 'settings' && nodeView !== ''"
          :config="config"
          :loading="loading.config"
          :error="errors.config"
          :node="viewedNode"
          :name="viewedNode?.name ?? nodeView"
          @refresh="refreshCluster"
          @reload="loadConfig"
          @notice="showNotice"
        />
        <ServersPanel
          v-else-if="currentTab === 'servers'"
          :data="clusterNodes"
          :error="clusterError"
          :ready="clusterResolved"
          :current="nodeView"
          :view-busy="viewBusy"
          @refresh="refreshCluster"
          @view="switchNodeView"
          @mode-off="clusterTurnedOff"
          @notice="showNotice"
        />
        <SettingsPanel
          v-else-if="currentTab === 'settings'"
          :config="config"
          :loading="loading.config"
          :error="errors.config"
          :running="serviceState === 'running' || serviceState === 'launching'"
          :models="callableModels"
          :proxy-pool-status="status?.proxy_pool ?? null"
          :build-channel-status="status?.build_channel ?? null"
          :model-overload-status="
            serviceState === 'running' ? (status?.model_overload ?? null) : null
          "
          :pro-accounts="proTierAccounts"
          :pool-accounts="poolAccountCount"
          @saved="config = $event"
          @notice="showNotice"
        />
        <!-- loading 为账户列表还不知道（载入中，或载入失败且一个账户都没有）：这时不判断资料“未存在” -->
        <VaultPanel
          v-else-if="currentTab === 'vault'"
          :accounts="accounts"
          :loading="loading.accounts || (errors.accounts !== '' && accounts.length === 0)"
        />
        <PlaygroundPanel
          v-else
          :models="callableModels"
          :accounts="accounts"
          :api-key="config?.proxy_api_key ?? ''"
          :pro-pool="config?.pro_pool ?? true"
          :ultra-only-models="config?.ultra_only_models ?? []"
          :paid-only-models="config?.paid_only_models ?? []"
          :ultra-exclusive="config?.ultra_exclusive ?? true"
        />
      </KeepAlive>
    </main>

    <Transition name="notice">
      <!-- 窄屏时左右各留 1.25rem，不超出视口；长单词与地址可在任意处换行。层级高于弹窗遮罩（.modal-overlay 为 50）、
           低于下拉框与悬浮说明：弹窗里的操作出错（浏览器添加的账户已存在、时区无效等，弹窗保持打开）时，常驻的错误提示
           不被遮罩盖住，关闭与展开按钮可以点 -->
      <div
        v-if="notice.message"
        class="fixed right-5 bottom-5 z-[65] flex max-w-[calc(100vw-2.5rem)] items-start gap-2 rounded border bg-[#161b22] py-3 pr-2 pl-4 text-sm shadow-xl sm:max-w-md"
        :class="
          notice.tone === 'error'
            ? 'border-red-500/50 text-red-300'
            : 'border-green-500/50 text-green-300'
        "
      >
        <div class="min-w-0 flex-1">
          <!-- 实时播报区域只放在正文上：展开、关闭按钮在区域外，切换展开只改样式、不改区域里的文字，读屏软件不会重读整段提示。
               按类型换 key：成功提示还没消失时来了错误，重新创建区域，以新的角色播报新内容。
               展开与关闭按钮在 mousedown 时阻止默认行为，点它们不抢走焦点：焦点在失焦即保存的输入框（默认代理、本地 API 密钥、
               媒体链接地址等）时，点提示框不会先让输入框失焦、把输入到一半的值保存掉；click 与键盘操作照旧 -->
          <p
            :id="noticeBodyID"
            :key="notice.tone"
            ref="noticeBody"
            :role="notice.tone === 'error' ? 'alert' : 'status'"
            class="break-words"
            :class="noticeExpanded ? 'max-h-[40vh] overflow-y-auto' : 'line-clamp-3'"
          >
            {{ notice.message }}
          </p>
          <button
            v-if="noticeClipped || noticeExpanded"
            type="button"
            class="mt-1 text-xs text-gray-400 underline-offset-2 transition hover:text-gray-200 hover:underline"
            :aria-expanded="noticeExpanded"
            :aria-controls="noticeBodyID"
            @mousedown.prevent
            @click="toggleNotice"
          >
            {{ noticeExpanded ? t('app.noticeCollapse') : t('app.noticeExpand') }}
          </button>
        </div>
        <button
          type="button"
          class="-my-1 shrink-0 rounded p-1 text-gray-500 transition hover:bg-[#21262d] hover:text-gray-200"
          :aria-label="t('app.noticeClose')"
          :title="t('app.noticeClose')"
          @mousedown.prevent
          @click="closeNotice"
        >
          <UiIcon name="close" :size="14" />
        </button>
      </div>
    </Transition>
    <UiConfirm />
    <ManualCopyDialog />
    <ProfileEditor v-if="profileEditor.open" :key="profileEditor.email + profileEditor.mode" />
  </div>
</template>

<style scoped>
.launching-shell {
  background: radial-gradient(circle at 12% 0%, rgb(34 211 238 / 14%), transparent 55%), #161b22;
}

.launching-scan {
  position: absolute;
  top: 0;
  left: -45%;
  width: 45%;
  height: 1px;
  background: linear-gradient(90deg, transparent, rgb(103 232 249), transparent);
  animation: launching-scan 1.25s ease-in-out infinite;
}

@keyframes launching-scan {
  to {
    transform: translateX(320%);
  }
}
</style>
