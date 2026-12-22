import type { TranslationKey } from '@/i18n'
import type { Account, PlanClass, PlanEvidence, UpstreamChannel } from '@/types'

// 试用档（订阅不含此模型，见服务端 aistudio/plan_status.go）在账户页的分类规则：Pro、Ultra 各拆成付费（已实测）/ 试用档 / 未确认，
// 分类由服务端按同一个判断给出（plan_class），权益筛选的计数、页头的“Pro 试用档 N · Ultra 试用档 M”与权益列的“试用档”标签都按它算，
// 三处同一来源；“出问题（403）”不计原文是这句、且这个号在这个模型上有记录的 403（plan_limits），72 小时陈旧规则对它们不适用。
// 403 列表每个账户的分类（classifyPermissionDenied）、权益列标签的悬停说明（planTagTooltip）与分批清除（clearPlanLimitsInChunks）也写在这里，
// AccountsPanel.vue 只调用它们（.vue 不能在 node 里直接测试）

// AccountTier 为筛选与显示用的权益：unknown 表示权益尚未从官网读取
export type AccountTier = 'Ultra' | 'Pro' | 'Plus' | 'Free' | 'unknown'

// PlanTier 为分类的权益（只有 Pro、Ultra 分类）
export type PlanTier = 'Pro' | 'Ultra'

// TierFilter 为权益筛选：Pro、Ultra 为全部，Pro:paid 等为其中一类
export type TierFilter = 'all' | AccountTier | `${PlanTier}:${PlanClass}`

// planClasses 为分类的显示顺序：付费（已实测）、试用档、未确认
export const planClasses: readonly PlanClass[] = ['paid', 'trial', 'unconfirmed']

// tierFilterValues 为权益筛选的选项顺序：Ultra 与它的三类、Pro 与它的三类、Plus、Free、未读到
export const tierFilterValues: readonly TierFilter[] = [
  'all',
  'Ultra',
  ...planClasses.map((plan): TierFilter => `Ultra:${plan}`),
  'Pro',
  ...planClasses.map((plan): TierFilter => `Pro:${plan}`),
  'Plus',
  'Free',
  'unknown',
]

// accountTier 返回账户的真实权益，不随号池变化：开启 ULTRA_INCLUDE_PRO 后 Pro 账户属于 Ultra 号池，仍显示为 Pro，
// 也仍能用“权益：Pro”筛出来。权益尚未读取时为 unknown（服务端暂按 Free 显示，计入普通号池）；
// 已经属于 Ultra 号池的账户不按 unknown 显示，这样有权益但还没有目录指纹的已入池账户仍显示它的权益
export function accountTier(
  account: Pick<Account, 'benefit_tier' | 'benefit_tier_known' | 'pool'>,
): AccountTier {
  if (account.benefit_tier_known === false && account.pool !== 'ultra' && account.pool !== 'pro')
    return 'unknown'
  const tier = account.benefit_tier
  return tier === 'Ultra' || tier === 'Pro' || tier === 'Plus' ? tier : 'Free'
}

type PlanAccount = Pick<Account, 'benefit_tier' | 'benefit_tier_known' | 'pool' | 'plan_class'>

// accountPlanClass 返回 Pro、Ultra 账户的试用档分类：服务端给出的 plan_class（服务端省略未确认，旧版服务端也没有），没有时按未确认；其余权益为 undefined
export function accountPlanClass(account: PlanAccount): PlanClass | undefined {
  const tier = accountTier(account)
  if (tier !== 'Pro' && tier !== 'Ultra') return undefined
  const plan = account.plan_class
  return plan === 'paid' || plan === 'trial' ? plan : 'unconfirmed'
}

// planTrialTag 判断权益列显示“试用档”标签：与权益筛选的“试用档”、页头计数同一个判断
export function planTrialTag(account: PlanAccount): boolean {
  return accountPlanClass(account) === 'trial'
}

// tierFilterMatches 判断账户符合权益筛选
export function tierFilterMatches(filter: TierFilter, account: PlanAccount): boolean {
  if (filter === 'all') return true
  const tier = accountTier(account)
  const [filterTier, filterPlan] = filter.split(':') as [string, string | undefined]
  if (tier !== filterTier) return false
  return filterPlan === undefined || accountPlanClass(account) === filterPlan
}

// tierFilterCounts 按权益筛选的每个选项统计账户数（下拉里显示）：Pro、Ultra 为全部，三类之和等于它
export function tierFilterCounts(accounts: readonly PlanAccount[]): Record<TierFilter, number> {
  const counts = Object.fromEntries(tierFilterValues.map((value) => [value, 0])) as Record<
    TierFilter,
    number
  >
  counts.all = accounts.length
  for (const account of accounts) {
    const tier = accountTier(account)
    counts[tier] += 1
    const plan = accountPlanClass(account)
    if (plan !== undefined && (tier === 'Pro' || tier === 'Ultra')) counts[`${tier}:${plan}`] += 1
  }
  return counts
}

// trialCounts 为页头的“Pro 试用档 N · Ultra 试用档 M”：直接取权益筛选的计数，两处数字相同
export function trialCounts(counts: Record<TierFilter, number>): { pro: number; ultra: number } {
  return { pro: counts['Pro:trial'], ultra: counts['Ultra:trial'] }
}

// PLAN_DENIED 为“订阅不含此模型”403 的原文（不分大小写），与服务端 planLimitedDenied 相同
const PLAN_DENIED = /subscription does not include access/i

// planDeniedMessage 判断 403 原文是“订阅不含此模型”
export function planDeniedMessage(message: string | undefined): boolean {
  return PLAN_DENIED.test(message ?? '')
}

// planModelKey 把模型名归一（去掉 models/ 前缀、转小写），403 登记与试用档记录的模型按它对照
export function planModelKey(model: string): string {
  return model
    .trim()
    .replace(/^models\//, '')
    .toLowerCase()
}

// planRecordIndex 返回各账户有试用档记录的模型（账户 ID → 归一的模型名），没有记录的账户不在表里
export function planRecordIndex(
  accounts: readonly Pick<Account, 'id' | 'plan_limits'>[],
): Map<string, Set<string>> {
  const index = new Map<string, Set<string>>()
  for (const account of accounts) {
    const limits = account.plan_limits ?? []
    if (limits.length === 0) continue
    index.set(account.id, new Set(limits.map((limit) => planModelKey(limit.model))))
  }
  return index
}

// splitPlanDenied 把一个账户的 403 条目分成两份：plan 为原文是“订阅不含此模型”、而且这个号在这个模型上有试用档记录的（不计入“出问题”，
// 也不按 72 小时判断陈旧），rest 为其余的（照旧分类）
export function splitPlanDenied<T extends { model: string; message?: string }>(
  entries: readonly T[],
  records: ReadonlySet<string> | undefined,
): { plan: T[]; rest: T[] } {
  const plan: T[] = []
  const rest: T[] = []
  for (const entry of entries) {
    if (
      records !== undefined &&
      planDeniedMessage(entry.message) &&
      records.has(planModelKey(entry.model))
    )
      plan.push(entry)
    else rest.push(entry)
  }
  return { plan, rest }
}

// ACCOUNT_LEVEL_DENIED 为账户级的 403（需要验证账号）：与服务端 accountLevelPermissionDenied 相同
export const ACCOUNT_LEVEL_DENIED = /verify-account|must be verified/i

const DAY_MS = 24 * 60 * 60 * 1000

// PermissionDeniedView 为一个 403 账户的分类：verify 为有账户级条目（需要验证账号），verifyModels 为这些账户级条目；fresh 与 stale
// 为不是账户级的条目里不陈旧与陈旧的；staleDays 为陈旧条目里最近一次 403 距今的天数；plan 为原文是“订阅不含此模型”、这个号在这个模型上
// 有试用档记录的条目（见 splitPlanDenied）：不进 verify、fresh、stale，不计入“出问题”，也不按陈旧阈值判断，上方 403 列表里标“订阅不含此模型”；
// counted 为写进“出问题（403）”原因（及“复制邮箱与原因”）的条目：有账户级条目时为除 plan 以外的全部（原有顺序），否则为 fresh
export interface PermissionDeniedView<T> {
  verify: boolean
  verifyModels: T[]
  fresh: T[]
  stale: T[]
  staleDays: number
  plan: T[]
  counted: T[]
}

// classifyPermissionDenied 给一个 403 账户分类（now 为毫秒）：records 为这个号有试用档记录的模型（planRecordIndex），cooling 为账户此刻在
// 403 冷却或暂停里（不判陈旧），staleMs 为陈旧阈值（最近一次 403 早于它、不是账户级的条目为陈旧）
export function classifyPermissionDenied<
  T extends { model: string; message?: string; last_at: string },
>(
  entries: readonly T[],
  records: ReadonlySet<string> | undefined,
  cooling: boolean,
  now: number,
  staleMs: number,
): PermissionDeniedView<T> {
  const { plan, rest } = splitPlanDenied(entries, records)
  const view: PermissionDeniedView<T> = {
    verify: false,
    verifyModels: [],
    fresh: [],
    stale: [],
    staleDays: 0,
    plan,
    counted: [],
  }
  let staleLatest = 0
  for (const entry of rest) {
    if (ACCOUNT_LEVEL_DENIED.test(entry.message ?? '')) {
      view.verify = true
      view.verifyModels.push(entry)
      continue
    }
    const last = Date.parse(entry.last_at)
    if (!cooling && Number.isFinite(last) && now - last > staleMs) {
      view.stale.push(entry)
      staleLatest = Math.max(staleLatest, last)
    } else {
      view.fresh.push(entry)
    }
  }
  if (staleLatest > 0) view.staleDays = Math.floor((now - staleLatest) / DAY_MS)
  view.counted = view.verify ? rest : view.fresh
  return view
}

// deniedProblem 判断 403 账户计入“出问题（403）”：有账户级条目，或有不陈旧的普通条目（只有“订阅不含此模型”条目的不计）
export function deniedProblem(view: PermissionDeniedView<unknown>): boolean {
  return view.verify || view.fresh.length > 0
}

// deniedAllStale 判断 403 账户的记录全部陈旧（没有账户级条目、不陈旧的条目为 0、有陈旧条目）：上方 403 列表灰显，一键删除不删
export function deniedAllStale(view: PermissionDeniedView<unknown>): boolean {
  return !view.verify && view.fresh.length === 0 && view.stale.length > 0
}

// deniedPlanOnly 判断 403 账户只有“订阅不含此模型”且有试用档记录的条目（试用档，其余模型照常能用）：不计入“出问题”，一键删除不删
export function deniedPlanOnly(view: PermissionDeniedView<unknown>): boolean {
  return !view.verify && view.fresh.length === 0 && view.stale.length === 0 && view.plan.length > 0
}

// planDeniedAccounts 为 ids 里有“订阅不含此模型”条目（有试用档记录）的账户数：清除 403 记录时服务端连同对应的试用档记录一起清，确认框写明
export function planDeniedAccounts(
  ids: readonly string[],
  views: ReadonlyMap<string, PermissionDeniedView<unknown>>,
): number {
  return ids.filter((id) => (views.get(id)?.plan.length ?? 0) > 0).length
}

// Translate 为页面的翻译函数（useI18n 的 t、tf），由调用方传入，这里的纯函数不依赖 vue
export interface Translate {
  t: (key: TranslationKey) => string
  tf: (key: TranslationKey, values: Record<string, string | number>) => string
}

// deleteSkippedText 为一键删除没有可删账户时的提示（stale 为记录全部陈旧的账户数，plan 为只有“订阅不含此模型”条目的账户数，都不删）；
// 两者都为 0 时为空
export function deleteSkippedText(stale: number, plan: number, text: Translate): string {
  if (stale > 0 && plan > 0)
    return text.tf('accounts.permissionDeniedDeleteStaleAndPlan', { stale, plan })
  if (stale > 0) return text.tf('accounts.permissionDeniedDeleteAllStale', { count: stale })
  if (plan > 0) return text.tf('accounts.permissionDeniedDeleteAllPlan', { count: plan })
  return ''
}

// PlanBlockedModel 为悬停说明里一格不派的记录：short 为 1 小时暂挡（until 为挡到的时刻），recheck 为已到期、下一个请求放行一次复查
export interface PlanBlockedModel {
  model: string
  channel: UpstreamChannel
  short: boolean
  until: number
  recheck: boolean
}

// PlanTagInfo 为权益列“试用档”标签的悬停说明：evidence 为怎么认出来的，blocked 为此刻不派的格（长记录与还没到期的暂挡，按模型、通道），
// released 为已到期的暂挡（照常派，成功即清除），recheckAt 为长记录里最早的复查日（毫秒，没有复查日时为 0），recheckPending 为有已到期、
// 等下一个请求复查的格
export interface PlanTagInfo {
  evidence: PlanEvidence | undefined
  blocked: PlanBlockedModel[]
  released: PlanBlockedModel[]
  recheckAt: number
  recheckPending: boolean
}

// planTagInfo 整理账户的试用档说明（now 为毫秒）：到期的暂挡不再列为不派
export function planTagInfo(
  account: Pick<Account, 'plan_evidence' | 'plan_limits'>,
  now: number,
): PlanTagInfo {
  const info: PlanTagInfo = {
    evidence: account.plan_evidence,
    blocked: [],
    released: [],
    recheckAt: 0,
    recheckPending: false,
  }
  for (const limit of account.plan_limits ?? []) {
    const until = limit.until === undefined ? 0 : Date.parse(limit.until)
    const short = limit.short === true
    if (short && !(Number.isFinite(until) && until > now)) {
      info.released.push({
        model: limit.model,
        channel: limit.channel,
        short,
        until: Number.isFinite(until) ? until : 0,
        recheck: false,
      })
      continue
    }
    const recheck = !short && limit.recheck === true
    info.blocked.push({
      model: limit.model,
      channel: limit.channel,
      short,
      until: Number.isFinite(until) ? until : 0,
      recheck,
    })
    if (recheck) info.recheckPending = true
    else if (!short && Number.isFinite(until) && until > 0)
      info.recheckAt = info.recheckAt === 0 ? until : Math.min(info.recheckAt, until)
  }
  return info
}

// planClearTargets 为“清除试用档记录”的对象：有试用档记录的账户
export function planClearTargets<T extends Pick<Account, 'plan_limits'>>(
  accounts: readonly T[],
): T[] {
  return accounts.filter((account) => (account.plan_limits ?? []).length > 0)
}

// planRecordTag 判断权益列显示灰色的“试用档记录”标签：账户有试用档记录、但不算试用档（没把握的 1 小时暂挡、模型不是同权益的渠道受限模型，
// 或权益是 Free、Plus）。悬停同样写明哪些模型不派、暂挡到几点（见 planTagTooltip），不改分类与计数
export function planRecordTag(account: PlanAccount & Pick<Account, 'plan_limits'>): boolean {
  return (account.plan_limits ?? []).length > 0 && !planTrialTag(account)
}

// PlanTipFormat 为悬停说明里的时间与通道写法（本机时区），由调用方传入
export interface PlanTipFormat extends Translate {
  // shortTime 为“MM-DD HH:MM”，hourMinute 为“HH:MM”，monthDay 为“MM-DD”（后两个的参数为毫秒）
  shortTime: (value: string) => string
  hourMinute: (time: number) => string
  monthDay: (time: number) => string
  // channel 为模型名后面的通道：Build 写“（Build）”，Playground 不写
  channel: (channel: UpstreamChannel | undefined) => string
}

// planTagTooltip 为权益列“试用档”（橙色）与“试用档记录”（灰色）标签的悬停说明（now 为毫秒，off 为 TRIAL_PLAN_MODE=off）：
//   - 试用档：先说明是什么，再写怎么认出来的（在哪个模型上被拒、时间、次数）；试用档记录：说明为什么不算试用档；
//   - 生效时：哪些模型不派（1 小时暂挡的写“暂挡到 HH:MM”）、已到期照常派的暂挡、哪天自动复查；
//   - off 时：开头写“未生效”，只列有记录的格，不写“不派”“暂挡”与复查（记录照记、选号不挡，设计第七节）。
export function planTagTooltip(
  account: PlanAccount & Pick<Account, 'plan_evidence' | 'plan_limits'>,
  now: number,
  off: boolean,
  text: PlanTipFormat,
): string {
  const trial = planTrialTag(account)
  const info = planTagInfo(account, now)
  const parts: string[] = []
  const cell = (item: { model: string; channel: UpstreamChannel }) =>
    `${item.model}${text.channel(item.channel)}`
  const list = (items: string[]) => items.join(text.t('common.listSep'))
  if (off) parts.push(text.t('accounts.planInactive'))
  if (trial) parts.push(text.t(off ? 'accounts.planTrialHelpOff' : 'accounts.planTrialHelp'))
  else parts.push(text.t(off ? 'accounts.planRecordHelpOff' : 'accounts.planRecordHelp'))
  const evidence = info.evidence
  if (trial && evidence?.basis === 'denied') {
    parts.push(
      text.tf('accounts.planEvidenceDenied', {
        model: evidence.model,
        channel: text.channel(evidence.channel),
        time: text.shortTime(evidence.at),
        count: evidence.count ?? 0,
      }),
    )
  }
  if (off) {
    const recorded = (account.plan_limits ?? []).map(cell)
    if (recorded.length > 0)
      parts.push(text.tf('accounts.planRecorded', { models: list(recorded) }))
  } else {
    if (info.blocked.length > 0) {
      const models = info.blocked.map((item) => {
        if (item.short)
          return text.tf('accounts.planBlockedShort', {
            model: cell(item),
            time: text.hourMinute(item.until),
          })
        return item.recheck
          ? text.tf('accounts.planBlockedRecheck', { model: cell(item) })
          : cell(item)
      })
      parts.push(text.tf('accounts.planBlocked', { models: list(models) }))
    }
    if (info.released.length > 0)
      parts.push(text.tf('accounts.planReleased', { models: list(info.released.map(cell)) }))
    if (info.recheckPending) parts.push(text.t('accounts.planRecheckPending'))
    if (info.recheckAt > 0)
      parts.push(text.tf('accounts.planRecheckAt', { date: text.monthDay(info.recheckAt) }))
    else if (!info.recheckPending && info.blocked.some((item) => !item.short))
      parts.push(text.t('accounts.planRecheckNever'))
  }
  parts.push(text.t('accounts.planClearAdvice'))
  return parts.join(text.t('common.clauseSep'))
}

// PlanClearProgress 为分批清除试用档记录的进度：requests 为已完成的批次数，accounts、records 为已清除的账户数与记录格数
export interface PlanClearProgress {
  requests: number
  accounts: number
  records: number
}

// clearPlanLimitsInChunks 按 chunk 个账户一批调用清除接口（clear），progress 随每批累加；某一批失败时抛出，progress 留着已完成的部分，
// 调用方据此写明已清除多少（同 403 记录的分批清除）
export async function clearPlanLimitsInChunks(
  ids: readonly string[],
  chunk: number,
  clear: (ids: string[]) => Promise<{ cleared: number; records: number }>,
  progress: PlanClearProgress,
): Promise<void> {
  for (let start = 0; start < ids.length; start += chunk) {
    const result = await clear(ids.slice(start, start + chunk))
    progress.requests += 1
    progress.accounts += result.cleared
    progress.records += result.records
  }
}
