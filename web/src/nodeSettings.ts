import type { TranslationKey } from '@/i18n'
import type { ServiceConfig } from '@/types'
import { trialPlanFormFields } from './trialPlan.ts'

// 查看节点时的设置页（NodeSettingsPanel.vue）列出节点的设置：只读，按组排列，标签沿用服务配置页的。只有纯函数，node --test 直接跑
// （见 nodeSettings.test.ts）。主控已经给密钥与代理打过码（规格 D30），这里照样显示。
// 表里没有的设置（节点比这里的表新）列在“其他”里、写键名，不会漏掉

// NodeSettingValue 为一项设置的取值：option 为有固定文字的选项，bool 为开关，text 为照写的文字（列表用顿号之类连接由显示的一方做）
export type NodeSettingValue =
  | { kind: 'option'; label: TranslationKey }
  | { kind: 'bool'; on: boolean }
  | { kind: 'list'; items: string[] }
  | { kind: 'text'; text: string }

// NodeSettingRow 为一行：label 为 null 时写键名
export interface NodeSettingRow {
  key: string
  label: TranslationKey | null
  value: NodeSettingValue
}

export interface NodeSettingGroup {
  title: TranslationKey
  rows: NodeSettingRow[]
}

// Spec 为一项设置：path 为在设置对象里的位置（downgrade_guard.enabled 等），options 为取值 → 选项文字
interface Spec {
  path: string
  label: TranslationKey
  options?: Record<string, TranslationKey>
}

const GROUPS: readonly { title: TranslationKey; specs: readonly Spec[] }[] = [
  {
    title: 'nodeView.groupConnection',
    specs: [
      { path: 'auth_states', label: 'settings.authPath' },
      { path: 'listen_addr', label: 'settings.listen' },
      { path: 'proxy_api_key', label: 'settings.apiKey' },
      { path: 'proxy', label: 'settings.proxy' },
      {
        path: 'waa_backend',
        label: 'settings.waaBackend',
        options: { camoufox: 'settings.waaBackendCamoufox', go: 'settings.waaBackendGo' },
      },
      { path: 'temporary_chat', label: 'settings.temporaryChat' },
      { path: 'init_timeout', label: 'settings.initTimeout' },
      { path: 'request_timeout', label: 'settings.requestTimeout' },
      { path: 'first_event_timeout', label: 'settings.firstEventTimeout' },
      { path: 'stream_data_heartbeat', label: 'settings.streamDataHeartbeat' },
    ],
  },
  {
    title: 'settings.proxyPoolTitle',
    specs: [
      {
        path: 'proxy_pool.mode',
        label: 'settings.proxyPoolMode',
        options: {
          off: 'settings.proxyPoolModeOff',
          static: 'settings.proxyPoolModeStatic',
          dynamic: 'settings.proxyPoolModeDynamic',
        },
      },
      { path: 'proxy_pool.url', label: 'settings.proxyPoolURL' },
      { path: 'proxy_pool.port_start', label: 'settings.proxyPoolPortStart' },
      { path: 'proxy_pool.port_end', label: 'settings.proxyPoolPortEnd' },
      { path: 'proxy_pool_fixed', label: 'settings.proxyPoolFixed' },
      { path: 'proxy_pool_fixed_auto_replace', label: 'settings.proxyPoolAutoReplace' },
    ],
  },
  {
    title: 'nodeView.groupWorkers',
    specs: [
      { path: 'warm_worker_limit', label: 'settings.warmWorkerLimit' },
      { path: 'max_active_workers', label: 'settings.maxActiveWorkers' },
      { path: 'warm_startup_concurrency', label: 'settings.warmStartupConcurrency' },
      { path: 'per_account_concurrency', label: 'settings.perAccountConcurrency' },
      { path: 'account_rpm_limit', label: 'settings.accountRpmLimit' },
      { path: 'studio_key_delay', label: 'settings.studioKeyDelay' },
      { path: 'pro_pool', label: 'settings.proPool' },
      { path: 'pro_warm_worker_limit', label: 'settings.proWarmWorkerLimit' },
      { path: 'pro_max_active_workers', label: 'settings.proMaxActiveWorkers' },
      { path: 'ultra_exclusive', label: 'settings.ultraExclusive' },
      { path: 'ultra_include_pro', label: 'settings.ultraIncludePro' },
      { path: 'ultra_warm_worker_limit', label: 'settings.ultraWarmWorkerLimit' },
      { path: 'ultra_max_active_workers', label: 'settings.ultraMaxActiveWorkers' },
      { path: 'extra_pool', label: 'settings.extraPool' },
      {
        path: 'extra_pool_mode',
        label: 'settings.extraPoolMode',
        options: { share: 'settings.extraModeShare', overflow: 'settings.extraModeOverflow' },
      },
      { path: 'extra_pool_default_paid', label: 'settings.extraDefaultPaid' },
      { path: 'extra_pool_include_ultra', label: 'settings.extraIncludeUltra' },
      { path: 'extra_warm_worker_limit', label: 'settings.extraWarmWorkerLimit' },
      { path: 'extra_max_active_workers', label: 'settings.extraMaxActiveWorkers' },
    ],
  },
  {
    title: 'nodeView.groupRouting',
    specs: [
      {
        path: 'routing_strategy',
        label: 'settings.routingStrategy',
        options: {
          'round-robin': 'settings.routingRoundRobin',
          'fill-first': 'settings.routingFillFirst',
          balanced: 'settings.routingBalanced',
        },
      },
      { path: 'ultra_only_models', label: 'settings.ultraOnlyModels' },
      { path: 'paid_only_models', label: 'settings.paidOnlyModels' },
      {
        path: 'trial_plan_mode',
        label: 'settings.trialPlanMode',
        options: { learn: 'settings.trialPlanModeLearn', off: 'settings.trialPlanModeOff' },
      },
      { path: 'trial_plan_recheck_days', label: 'settings.trialPlanRecheckDays' },
      { path: 'upstream_channels', label: 'settings.upstreamChannels' },
      { path: 'stream_playground_models', label: 'settings.streamPlaygroundModels' },
      { path: 'primary_models', label: 'settings.primaryModels' },
      { path: 'primary_queue_wait', label: 'settings.primaryQueueWait' },
      { path: 'ultra_primary_models', label: 'settings.ultraPrimaryModels' },
      { path: 'ultra_primary_queue_wait', label: 'settings.ultraPrimaryQueueWait' },
      { path: 'other_queue_wait', label: 'settings.otherQueueWait' },
      { path: 'overload_retry', label: 'settings.overloadRetry' },
      { path: 'overload_pause', label: 'settings.overloadPause' },
      { path: 'quota_probe_limit', label: 'settings.quotaProbeLimit' },
    ],
  },
  {
    title: 'settings.modelFallbackTitle',
    specs: [
      { path: 'model_fallbacks', label: 'settings.modelFallbacks' },
      {
        path: 'model_fallback_scope',
        label: 'settings.modelFallbackScope',
        options: {
          ultra: 'settings.modelFallbackScopeUltra',
          all: 'settings.modelFallbackScopeAll',
          off: 'settings.modelFallbackScopeOff',
        },
      },
    ],
  },
  {
    title: 'nodeView.groupOutput',
    specs: [
      { path: 'ignore_client_seed', label: 'settings.ignoreClientSeed' },
      { path: 'repeat_prompt_nonce', label: 'settings.repeatPromptNonce' },
      { path: 'abnormal_finish_error', label: 'settings.abnormalFinishError' },
      { path: 'min_output_tokens', label: 'settings.minOutputTokens' },
      { path: 'long_output_enabled', label: 'settings.longOutputEnabled' },
      { path: 'long_output_max_tokens', label: 'settings.longOutputMaxTokens' },
      { path: 'anti_truncation_enabled', label: 'settings.antiTruncationEnabled' },
      { path: 'anti_truncation_max_rounds', label: 'settings.antiTruncationMaxRounds' },
      {
        path: 'anti_truncation_nonstream_failure',
        label: 'settings.antiTruncationNonstreamFailure',
        options: {
          partial: 'settings.antiTruncationFailurePartial',
          error: 'settings.antiTruncationFailureError',
        },
      },
      { path: 'anti_truncation_block_retries', label: 'settings.antiTruncationBlockRetries' },
      { path: 'anti_truncation_block_switch', label: 'settings.antiTruncationBlockSwitch' },
      { path: 'anti_truncation_tail_check', label: 'settings.antiTruncationTailCheck' },
      { path: 'full_output_wrap', label: 'settings.fullOutputWrap' },
      {
        path: 'auto_builtin_tools',
        label: 'settings.autoBuiltinTools',
        options: {
          early: 'settings.autoBuiltinToolsEarly',
          fallback: 'settings.autoBuiltinToolsFallback',
          off: 'settings.autoBuiltinToolsOff',
        },
      },
      { path: 'omni_ignore_system_prompt', label: 'settings.omniIgnoreSystemPrompt' },
      { path: 'omni_image_binding', label: 'settings.omniImageBinding' },
    ],
  },
  {
    title: 'settings.downgradeGuard',
    specs: [
      { path: 'downgrade_guard.enabled', label: 'settings.downgradeGuard' },
      { path: 'downgrade_guard.models', label: 'settings.downgradeModels' },
      { path: 'downgrade_guard.speed_threshold', label: 'settings.downgradeSpeed' },
      { path: 'downgrade_guard.min_tokens', label: 'settings.downgradeMinTokens' },
      { path: 'downgrade_guard.min_window_ms', label: 'settings.downgradeMinWindow' },
      { path: 'downgrade_guard.fuzzy_low', label: 'settings.downgradeFuzzyLow' },
      { path: 'downgrade_guard.fuzzy_high', label: 'settings.downgradeFuzzyHigh' },
      { path: 'downgrade_guard.count_timeout_ms', label: 'settings.downgradeCountTimeout' },
      { path: 'downgrade_guard.fast_mode', label: 'settings.downgradeFastMode' },
      { path: 'downgrade_guard.memory_minutes', label: 'settings.downgradeMemory' },
      { path: 'downgrade_guard.max_hold_ms', label: 'settings.downgradeMaxHold' },
      { path: 'downgrade_guard.reject_status', label: 'settings.downgradeRejectStatus' },
    ],
  },
  {
    title: 'settings.mediaTitle',
    specs: [
      {
        path: 'media_output',
        label: 'settings.mediaOutput',
        options: { inline: 'settings.mediaOutputInline', url: 'settings.mediaOutputURL' },
      },
      { path: 'media_base_url', label: 'settings.mediaBaseURL' },
      { path: 'media_retention', label: 'settings.mediaRetention' },
      { path: 'media_max_size', label: 'settings.mediaMaxSize' },
    ],
  },
]

// NOT_SETTINGS 为设置接口里不是设置的只读字段：正在生效的监听地址与密钥、要不要重启（页面另外提示）、无效的配置项与权益规则的提示
const NOT_SETTINGS: ReadonlySet<string> = new Set([
  'active_listen_addr',
  'active_proxy_api_key',
  'management_restart_required',
  'service_restart_required',
  'invalid_config',
  'tier_rule_hints',
])

function settingValue(value: unknown, options?: Record<string, TranslationKey>): NodeSettingValue {
  if (typeof value === 'boolean') return { kind: 'bool', on: value }
  if (Array.isArray(value)) return { kind: 'list', items: value.map((item) => plainText(item)) }
  const text = plainText(value)
  const option = options !== undefined && Object.hasOwn(options, text) ? options[text] : undefined
  return option === undefined ? { kind: 'text', text } : { kind: 'option', label: option }
}

function plainText(value: unknown): string {
  if (value === null || value === undefined) return ''
  return typeof value === 'object' ? JSON.stringify(value) : String(value)
}

// flatten 把设置展开成“路径 → 取值”：对象（proxy_pool、downgrade_guard）逐个成员展开一层
function flatten(config: Record<string, unknown>): Map<string, unknown> {
  const values = new Map<string, unknown>()
  for (const [key, value] of Object.entries(config)) {
    if (NOT_SETTINGS.has(key)) continue
    if (typeof value === 'object' && value !== null && !Array.isArray(value)) {
      for (const [name, member] of Object.entries(value)) values.set(`${key}.${name}`, member)
    } else values.set(key, value)
  }
  return values
}

// nodeSettingGroups 返回要显示的各组设置：节点没有返回的不列（试用档的两项除外：等于默认值时节点不返回，按默认值显示）
export function nodeSettingGroups(config: ServiceConfig): NodeSettingGroup[] {
  const values = flatten({ ...config, ...trialPlanFormFields(config) })
  const groups: NodeSettingGroup[] = []
  for (const { title, specs } of GROUPS) {
    const rows: NodeSettingRow[] = []
    for (const { path, label, options } of specs) {
      if (!values.has(path)) continue
      rows.push({ key: path, label, value: settingValue(values.get(path), options) })
      values.delete(path)
    }
    if (rows.length > 0) groups.push({ title, rows })
  }
  if (values.size > 0) {
    groups.push({
      title: 'nodeView.groupOther',
      rows: [...values].map(([key, value]) => ({ key, label: null, value: settingValue(value) })),
    })
  }
  return groups
}
