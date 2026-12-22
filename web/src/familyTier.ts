// 家庭组按权益分类与到期提醒（纯函数，不导入任何运行时模块：不依赖 vue 与 @/ 别名，可用 node --test 直接测；vault.ts 只转调这里）。
// 分类只按主邮箱定档（Google 家庭组的会员是主邮箱买的，成员只是共享；用户拍板，设计第十三节问题 1 选 B）：
// 1. 主邮箱有“新鲜”的账户行且权益已读到 → 按主邮箱，fresh 为真；
// 2. 主邮箱在账户列表里但只有过时的值 → 仍用主邮箱的旧值，fresh 为假：标“权益可能过时”，不下红色结论；
// 3. 主邮箱不在账户列表里、或在列表里但没读到 → unknown，不按成员推断，不按 Free 算，也不计入 Free 那一类。
// 成员只用于两处提示，不影响定档：与整组不同的邮箱列在悬停里；主邮箱新鲜、又比新鲜成员严格多数的付费档低时标“疑似刚掉档”。
// “新鲜”与后台目录同步的 catalogEligible（internal/app/catalog_sync.go）同口径：启用，且状态为 ready、busy、cooldown。
// 停用、需要登录、不可用、组织停用、代理暂停的号不再同步目录，它们的 benefit_tier_known 仍为真（按目录指纹判断，指纹落盘），
// 显示的是最后一次读到的值，可能过时
export type Tier = 'Ultra' | 'Pro' | 'Plus' | 'Free' | 'unknown'

// TierAccount 为分类用到的账户字段（与 types.ts 的 Account 结构兼容，这里不导入它）
export interface TierAccount {
  id: string
  label: string
  benefit_tier: string
  benefit_tier_known?: boolean
  pool?: string
  enabled?: boolean
  state?: string
}

export interface TierGroup {
  primary: string
  members?: readonly string[]
  // expires_on 为手填的到期日（YYYY-MM-DD，没填为空或不带）
  expires_on?: string | undefined
}

// EmailTier 为组里一个邮箱的权益：fresh 为来自新鲜的账户行
export interface EmailTier {
  email: string
  tier: Tier
  fresh: boolean
}

export interface GroupTier {
  tier: Tier
  // basis 为定档依据：primary 主邮箱（新鲜或旧值），none 定不了档（unknown）。只按主邮箱定档，没有“按成员推断”
  basis: 'primary' | 'none'
  // fresh 为结论来自主邮箱的新鲜数据
  fresh: boolean
  // primary 为主邮箱的情况：fresh 新鲜且已读到、stale 只有过时的行、unknown 在列表里但没读到、missing 不在账户列表里
  primary: 'fresh' | 'stale' | 'unknown' | 'missing'
  // suspectDrop 为“疑似刚掉档”：主邮箱（新鲜）的档低于新鲜成员多数（过半数）的付费档，值为成员多数的那一档；否则为 null。
  // 只认过半数，不用定档的“并列取高档”：成员各档一样多（例如 Free、Pro 各一人）说明不了成员还停在付费档
  suspectDrop: Tier | null
  // differ 为已读到权益、与结论不同的邮箱（主邮箱在前，按组里的顺序；只进悬停说明）；结论为 unknown 时为空
  differ: readonly EmailTier[]
  // missing、unknown 为不在账户列表、在列表里但没读到权益的邮箱数
  missing: number
  unknown: number
}

// accountTier 与 AccountsPanel.vue 的 accountTier 同一口径（复制一份，不搬动原函数：试用档第 2 步正在改那个函数，搬动会冲突）。
// 没读到、且不在 Ultra/Pro 号池时为 unknown；开启 ULTRA_INCLUDE_PRO 后并入 Ultra 号池的 Pro 号仍算 Pro
export function accountTier(account: TierAccount): Tier {
  if (account.benefit_tier_known === false && account.pool !== 'ultra' && account.pool !== 'pro')
    return 'unknown'
  const tier = account.benefit_tier
  return tier === 'Ultra' || tier === 'Pro' || tier === 'Plus' ? tier : 'Free'
}

// isPaid 为付费档：Ultra、Pro、Plus
export function isPaid(tier: Tier): boolean {
  return tier === 'Ultra' || tier === 'Pro' || tier === 'Plus'
}

const FRESH_STATES: ReadonlySet<string> = new Set(['ready', 'busy', 'cooldown'])

export function isFresh(account: TierAccount): boolean {
  return account.enabled === true && FRESH_STATES.has(account.state ?? '')
}

const RANK: Record<Tier, number> = { Ultra: 4, Pro: 3, Plus: 2, Free: 1, unknown: 0 }

function highest(accounts: readonly TierAccount[]): Tier {
  let best: Tier = 'unknown'
  for (const account of accounts) {
    const tier = accountTier(account)
    if (RANK[tier] > RANK[best]) best = tier
  }
  return best
}

interface Entry {
  email: string
  tier: Tier | 'missing'
  fresh: boolean
}

// emailEntry 为一个邮箱的权益：同一邮箱有多行账户（两个目录）时先看新鲜的行、再取高档；没有新鲜的已读到行才用过时的行，
// 这样停用的旧行不会盖过刚刷新的新行
function emailEntry(email: string, accounts: readonly TierAccount[] | undefined): Entry {
  if (accounts === undefined || accounts.length === 0)
    return { email, tier: 'missing', fresh: false }
  const fresh = highest(accounts.filter(isFresh))
  if (fresh !== 'unknown') return { email, tier: fresh, fresh: true }
  return { email, tier: highest(accounts), fresh: false }
}

function known(entry: Entry): entry is EmailTier {
  return entry.tier !== 'missing' && entry.tier !== 'unknown'
}

// plurality 取人数最多的档，并列取高档；没有时为 unknown（只用于“疑似刚掉档”的提示，不用于定档）
function plurality(tiers: readonly Tier[]): Tier {
  const votes = new Map<Tier, number>()
  for (const tier of tiers) votes.set(tier, (votes.get(tier) ?? 0) + 1)
  let best: Tier = 'unknown'
  let bestVotes = 0
  for (const [tier, count] of votes) {
    if (count > bestVotes || (count === bestVotes && RANK[tier] > RANK[best])) {
      best = tier
      bestVotes = count
    }
  }
  return best
}

// classifyGroup 为一个家庭组的权益分类；byEmail 为规范化邮箱 → 账户行（vault.ts 的 useAccountIndex）
export function classifyGroup(
  group: TierGroup,
  byEmail: ReadonlyMap<string, readonly TierAccount[]>,
): GroupTier {
  const primary = emailEntry(group.primary, byEmail.get(group.primary))
  const members = (group.members ?? []).map((email) => emailEntry(email, byEmail.get(email)))
  const all = [primary, ...members]
  let missing = 0
  let unknown = 0
  for (const entry of all) {
    if (entry.tier === 'missing') missing += 1
    else if (entry.tier === 'unknown') unknown += 1
  }
  // 只按主邮箱定档：新鲜用新鲜值，只有旧值用旧值（fresh 为假），不在列表或没读到为 unknown
  const tier: Tier = known(primary) ? primary.tier : 'unknown'
  const basis: GroupTier['basis'] = known(primary) ? 'primary' : 'none'
  const fresh = known(primary) && primary.fresh
  let suspectDrop: Tier | null = null
  if (fresh) {
    const freshMembers = members
      .filter((entry) => known(entry) && entry.fresh)
      .map((entry) => entry.tier as Tier)
    const majority = plurality(freshMembers)
    const votes = freshMembers.filter((member) => member === majority).length
    if (votes * 2 > freshMembers.length && isPaid(majority) && RANK[majority] > RANK[tier])
      suspectDrop = majority
  }
  const differ: EmailTier[] = []
  if (tier !== 'unknown') {
    for (const entry of all) {
      if (known(entry) && entry.tier !== tier)
        differ.push({ email: entry.email, tier: entry.tier, fresh: entry.fresh })
    }
  }
  return {
    tier,
    basis,
    fresh,
    primary:
      primary.tier === 'missing'
        ? 'missing'
        : primary.tier === 'unknown'
          ? 'unknown'
          : primary.fresh
            ? 'fresh'
            : 'stale',
    suspectDrop,
    differ,
    missing,
    unknown,
  }
}

// TierNote 为权益标签旁的灰色小字（vault.ts 的 familyTierNotes 只把它换成显示文字）：stale 权益可能过时（主邮箱只有旧值）
export type TierNote = 'stale'

// tierNotes 为一组标签旁要加的小字；未知不加（标签本身就是“未知”）。数据过时时这是提醒别信旧值的唯一可见标记
export function tierNotes(info: GroupTier): TierNote[] {
  if (info.tier === 'unknown' || info.fresh) return []
  return ['stale']
}

// ---------- 到期（手填的到期日，设计第四节 4.2） ----------

// FAMILY_EXPIRY_SOON_DAYS 为“快到期”的天数：剩 0～7 天变黄（写死，不加设置项）
export const FAMILY_EXPIRY_SOON_DAYS = 7

const DAY_MS = 86_400_000

// dayNumber 为本地日期（年月日）的天序号：按打开页面那台电脑的日期算，与时区无关地落在同一个整数上
export function dayNumber(date: Date): number {
  return Math.round(Date.UTC(date.getFullYear(), date.getMonth(), date.getDate()) / DAY_MS)
}

// parseDay 校验 YYYY-MM-DD 是真实存在的日期并给出天序号；空串、没填与非法都为 null
export function parseDay(value: string | undefined): number | null {
  if (value === undefined || !/^\d{4}-\d{2}-\d{2}$/.test(value)) return null
  const [y, m, d] = value.split('-').map(Number) as [number, number, number]
  const time = Date.UTC(y, m - 1, d)
  const check = new Date(time)
  if (check.getUTCFullYear() !== y || check.getUTCMonth() !== m - 1 || check.getUTCDate() !== d)
    return null
  return Math.round(time / DAY_MS)
}

// formatDay 把天序号写回 YYYY-MM-DD
export function formatDay(day: number): string {
  return new Date(day * DAY_MS).toISOString().slice(0, 10)
}

// todayText 为本地日期的 YYYY-MM-DD（“今天不再提示”记的那一天、从今天起顺延的起点）
export function todayText(today: Date): string {
  return formatDay(dayNumber(today))
}

// shortDay 为到期日的短写法：离今天半年（183 天）以内写“01-15”，更远写完整的“2028-01-15”（跨年的近日期也写月-日，
// 和“剩 N 天”一起看不会误解）；不合法的原样返回
export function shortDay(value: string, today: Date): string {
  const day = parseDay(value)
  if (day === null) return value
  return Math.abs(day - dayNumber(today)) <= 183 ? value.slice(5) : value
}

export type AlertKind =
  | 'none'
  | 'unset_paid'
  | 'ok'
  | 'soon'
  | 'suspect_drop'
  | 'expired_paid'
  | 'expired_unsure'
  | 'expired_dropped'
  | 'dropped_early'

export interface GroupAlert {
  kind: AlertKind
  // level：red 用新鲜数据确认已掉档；yellow 要核对（快到期、过了日期仍是付费档或无法确认、疑似刚掉档）；gray 正常或未填；none 不显示
  level: 'red' | 'yellow' | 'gray' | 'none'
  // days 为到期日减今天的天数（没填为 null）
  days: number | null
}

function alert(kind: AlertKind, days: number | null): GroupAlert {
  const level =
    kind === 'expired_dropped' || kind === 'dropped_early'
      ? 'red'
      : kind === 'soon' ||
          kind === 'suspect_drop' ||
          kind === 'expired_paid' ||
          kind === 'expired_unsure'
        ? 'yellow'
        : kind === 'none'
          ? 'none'
          : 'gray'
  return { kind, level, days }
}

// groupAlert 为一组的到期与掉档状态（设计 4.2 的状态表）。“掉档”只按“新鲜数据已是 Free”判断：红色只在主邮箱新鲜时出现；
// 数据过时或未知时过了日期只给黄色“无法确认”，没到期照常灰色。疑似刚掉档填没填日期都算（黄）
export function groupAlert(
  info: GroupTier,
  expiresOn: string | undefined,
  today: Date,
  soonDays = FAMILY_EXPIRY_SOON_DAYS,
): GroupAlert {
  const end = parseDay(expiresOn)
  if (end === null) {
    if (info.suspectDrop !== null) return alert('suspect_drop', null)
    return alert(isPaid(info.tier) ? 'unset_paid' : 'none', null)
  }
  const days = end - dayNumber(today)
  const dropped = info.fresh && info.tier === 'Free'
  if (days < 0) {
    if (dropped) return alert('expired_dropped', days)
    if (info.fresh && isPaid(info.tier)) return alert('expired_paid', days)
    return alert('expired_unsure', days)
  }
  if (dropped) return alert('dropped_early', days)
  if (days <= soonDays) return alert('soon', days)
  if (info.suspectDrop !== null) return alert('suspect_drop', days)
  return alert('ok', days)
}

// needsAttention 为“要处理”：红 + 黄
export function needsAttention(value: GroupAlert | undefined): boolean {
  return value !== undefined && (value.level === 'red' || value.level === 'yellow')
}

// unsetPaid 为“付费未填日期”：付费档（Ultra、Pro、Plus，过时的旧值也算）的组没填到期日（不合法的日期按没填算）。
// 与 groupAlert 的 kind 分开判断：疑似刚掉档的付费组没填日期时 kind 为 suspect_drop（黄），但仍算没填，要能被“付费未填日期”筛出来
export function unsetPaid(info: GroupTier, expiresOn: string | undefined): boolean {
  return parseDay(expiresOn) === null && isPaid(info.tier)
}

// ExpiryInputState 为编辑框日期框的状态：empty 没填（或点了“清除”）；valid 真实存在的日期；incomplete 没填完整（浏览器的日期框
// 删掉某一段后值为空串、validity.badInput 为真，不能当成“清除”）；invalid 其他不合法的值
export type ExpiryInputState = 'empty' | 'valid' | 'incomplete' | 'invalid'

export function expiryInputState(value: string, badInput: boolean): ExpiryInputState {
  if (badInput) return 'incomplete'
  if (value === '') return 'empty'
  return parseDay(value) === null ? 'invalid' : 'valid'
}

// ---------- 已续费：顺延 ----------

// addMonths 把日期往后推 months 个月；目标月没有这一天时取该月最后一天（1-31 +1 个月 = 2-28，闰年 2-29）。
// 月底会逐月变早（1-31 → 2-28 → 3-28），最多早 3 天、从不变晚：提醒提前不误事，变晚才会误事。非法日期为 null
export function addMonths(value: string, months: number): string | null {
  if (parseDay(value) === null) return null
  const [y, m, d] = value.split('-').map(Number) as [number, number, number]
  const total = y * 12 + (m - 1) + months
  const year = Math.floor(total / 12)
  const month = total - year * 12
  const last = new Date(Date.UTC(year, month + 1, 0)).getUTCDate()
  return formatDay(Math.round(Date.UTC(year, month, Math.min(d, last)) / DAY_MS))
}

export interface RenewOption {
  // from：date 从原日期起，today 从今天起；months 为 1（+1 个月）或 12（+1 年）；value 为新日期（选项上直接写出）
  from: 'date' | 'today'
  months: 1 | 12
  value: string
}

// renewOptions 为“已续费”弹框里的选项：有日期时“原日期 +1 个月、+1 年”；日期已过或没填时另给“从今天起 +1 个月、+1 年”
// （断了一阵再重新订阅的，扣款日一般从重新订阅那天算）。今天到期不算已过
export function renewOptions(expiresOn: string | undefined, today: Date): RenewOption[] {
  const options: RenewOption[] = []
  const end = parseDay(expiresOn)
  if (end !== null) {
    for (const months of [1, 12] as const)
      options.push({ from: 'date', months, value: addMonths(expiresOn!, months)! })
  }
  if (end === null || end < dayNumber(today)) {
    const base = todayText(today)
    for (const months of [1, 12] as const)
      options.push({ from: 'today', months, value: addMonths(base, months)! })
  }
  return options
}

// RenewBase 为“已续费”弹框按哪个样子算选项、带哪个 rev 保存（FamilyGroup 结构兼容）
export interface RenewBase {
  rev: number
  expires_on?: string | undefined
}

// renewRebase 为弹框开着时数据刷新了（资料页轮询、窗口回到前台、409 后刷新）：弹框打开时记下的样子为 base，数据里的最新样子为
// latest（组在别处被解散时为 undefined，这时不换）。rev 变了才换成 latest；dateChanged 为到期日也变了，这时要提示“刚在别处改过，
// 请再选一次”，免得用户照原来的位置点下去顺延两次。只改了名称、成员等而日期没变时悄悄换上新的 rev（选项不变，不会误点）
export function renewRebase<T extends RenewBase>(
  base: T,
  latest: T | undefined,
): { base: T; dateChanged: boolean } {
  if (latest === undefined || latest.rev === base.rev) return { base, dateChanged: false }
  return { base: latest, dateChanged: (latest.expires_on ?? '') !== (base.expires_on ?? '') }
}

// ---------- 筛选与计数（vault.ts 的 familyFilterMatches 只转调这里） ----------

// FamilyStatus 为一个家庭组的分类与到期状态（useFamilyStatus 按组编号给出）；unsetPaid 见同名函数（与 alert.kind 分开看）
export interface FamilyStatus {
  info: GroupTier
  alert: GroupAlert
  unsetPaid: boolean
}

// familyStatus 为一个组的分类结果加上到期状态（familyStatuses 与测试共用）
export function familyStatus(
  info: GroupTier,
  expiresOn: string | undefined,
  today: Date,
): FamilyStatus {
  return { info, alert: groupAlert(info, expiresOn, today), unsetPaid: unsetPaid(info, expiresOn) }
}

// expiryBadgeKind 为到期徽标按哪种状态显示（vault.ts 的 familyExpiryView 按它取文字与颜色）；不需要徽标时为 null：没填日期的
// 非付费组；疑似刚掉档而没填日期时，付费组显示淡灰的“未填到期日”（疑似刚掉档本身由权益标签旁的黄字显示），非付费组不显示
export function expiryBadgeKind(status: FamilyStatus): Exclude<AlertKind, 'none'> | null {
  const kind = status.alert.kind
  if (kind === 'none') return null
  if (kind === 'suspect_drop' && status.alert.days === null)
    return status.unsetPaid ? 'unset_paid' : null
  return kind
}

// ExpiryHelpNote 为到期徽标“正常”“快到期”两种状态的悬停说明后面另起的一句（vault.ts 的 familyExpiryView 换成显示文字）：
// stale 主邮箱只有旧值（权益可能过时）；missing 主邮箱不在账户列表里、unknown 在列表里但没读到权益，这两种没有旧值，不能说“过时”，
// 只说过了到期日无法确认是否续上（与权益标签悬停里的“未知”说明一致）
export type ExpiryHelpNote = 'stale' | 'missing' | 'unknown'

// expiryHelpNote 按主邮箱的情况选那一句；主邮箱新鲜时为 null
export function expiryHelpNote(info: GroupTier): ExpiryHelpNote | null {
  return info.primary === 'fresh' ? null : info.primary
}

// familyStatuses 为各家庭组的分类与到期状态（组编号 → 状态；vault.ts 的 useFamilyStatus 只转调这里）。ready 为账户列表已知
// （载入中、或载入失败且一个账户都没有时为假），familiesFailed 为家庭组文件出错：任一不满足时为空表，不显示分类与到期提醒，
// 免得闪一下“未知”；空表下 categoryMatches 对任何一类都为假。today 为本地今天（vault.ts 的 familyToday，过了零点会变）
export function familyStatuses(
  groups: readonly (TierGroup & { id: string })[],
  byEmail: ReadonlyMap<string, readonly TierAccount[]>,
  ready: boolean,
  familiesFailed: boolean,
  today: Date,
): Map<string, FamilyStatus> {
  const map = new Map<string, FamilyStatus>()
  if (!ready || familiesFailed) return map
  for (const group of groups) {
    map.set(group.id, familyStatus(classifyGroup(group, byEmail), group.expires_on, today))
  }
  return map
}

export type TierCategory = `tier:${Tier}`
// expiry:attention 为“要处理”（红 + 黄），expiry:unset 为“付费未填日期”（unsetPaid：含没填日期的疑似刚掉档付费组）
export type ExpiryCategory = 'expiry:attention' | 'expiry:unset'
export type FamilyCategory = TierCategory | ExpiryCategory

// FAMILY_TIER_CATEGORIES 为家庭组下拉“按权益”小块与卡片筛选的顺序；FAMILY_EXPIRY_CATEGORIES 为“按到期”的小块
export const FAMILY_TIER_CATEGORIES: readonly TierCategory[] = [
  'tier:Ultra',
  'tier:Pro',
  'tier:Plus',
  'tier:Free',
  'tier:unknown',
]
export const FAMILY_EXPIRY_CATEGORIES: readonly ExpiryCategory[] = [
  'expiry:attention',
  'expiry:unset',
]
export const FAMILY_CATEGORIES: readonly FamilyCategory[] = [
  ...FAMILY_TIER_CATEGORIES,
  ...FAMILY_EXPIRY_CATEGORIES,
]

export function isFamilyCategory(value: string): value is FamilyCategory {
  return (FAMILY_CATEGORIES as readonly string[]).includes(value)
}

export function isTierCategory(value: string): value is TierCategory {
  return (FAMILY_TIER_CATEGORIES as readonly string[]).includes(value)
}

export function isExpiryCategory(value: string): value is ExpiryCategory {
  return (FAMILY_EXPIRY_CATEGORIES as readonly string[]).includes(value)
}

// categoryTier 为按权益筛选对应的权益档
export function categoryTier(category: TierCategory): Tier {
  return category.slice('tier:'.length) as Tier
}

// categoryMatches 判断一个组是否属于这一类；没有分类状态（账户列表没载入、家庭组文件出错）的组不属于任何一类，也不算 unknown
export function categoryMatches(
  category: FamilyCategory,
  status: FamilyStatus | undefined,
): boolean {
  if (status === undefined) return false
  if (category === 'expiry:attention') return needsAttention(status.alert)
  if (category === 'expiry:unset') return status.unsetPaid
  return `tier:${status.info.tier}` === category
}

export interface CategoryCount {
  // groups 为组数，rows 为这些组在账户列表里的账户行数（与家庭组下拉原有 6 项同口径），empty 为其中没有账户行的组数
  groups: number
  rows: number
  empty: number
}

// categoryCounts 为各类的“组数 · 账户行数”：rows 为每组在账户列表里的行数（familyRowCounts 的 groups；没有行的组只计组数）
export function categoryCounts(
  groupIds: readonly string[],
  rows: ReadonlyMap<string, number>,
  statuses: ReadonlyMap<string, FamilyStatus>,
): Map<FamilyCategory, CategoryCount> {
  const result = new Map<FamilyCategory, CategoryCount>()
  for (const category of FAMILY_CATEGORIES) result.set(category, { groups: 0, rows: 0, empty: 0 })
  for (const id of groupIds) {
    const status = statuses.get(id)
    for (const category of FAMILY_CATEGORIES) {
      if (!categoryMatches(category, status)) continue
      const entry = result.get(category)!
      const count = rows.get(id) ?? 0
      entry.groups += 1
      entry.rows += count
      if (count === 0) entry.empty += 1
    }
  }
  return result
}

// expirySortKey 为“按到期日”排序的第一键：到期日的天序号，没填（或不合法）的排在最后
export function expirySortKey(expiresOn: string | undefined): number {
  return parseDay(expiresOn) ?? Number.MAX_SAFE_INTEGER
}

// compareByExpiry 为家庭组按到期日排序：[到期日（没填的在后）, seq]。seq 必须是第二键：同一天到期的组不能交错
export function compareByExpiry(
  left: { expires_on?: string | undefined; seq: number },
  right: { expires_on?: string | undefined; seq: number },
): number {
  return expirySortKey(left.expires_on) - expirySortKey(right.expires_on) || left.seq - right.seq
}

// AttentionSummary 为侧栏提示条与导航徽标用的汇总：red 为已掉档的组数，yellow 为要核对的组数；signature 为要处理的组与各自状态
// （组编号:状态，按组编号排序），“今天不再提示”记的就是它：要处理的组有变化时提示重新出现
export interface AttentionSummary {
  red: number
  yellow: number
  signature: string
}

export function attentionSummary(statuses: ReadonlyMap<string, FamilyStatus>): AttentionSummary {
  let red = 0
  let yellow = 0
  const parts: string[] = []
  for (const [id, status] of statuses) {
    if (!needsAttention(status.alert)) continue
    if (status.alert.level === 'red') red += 1
    else yellow += 1
    parts.push(`${id}:${status.alert.kind}`)
  }
  parts.sort()
  return { red, yellow, signature: parts.join(',') }
}

// bannerVisible 判断侧栏提示条要不要显示：没有要处理的组不显示；有红色时一定显示（不能关）；只有黄色时，今天为这同一批组点过
// “今天不再提示”就不显示（dismissed 为本浏览器记下的“日期|签名”，第二天或要处理的组有变化时重新出现）
export function bannerVisible(
  summary: AttentionSummary,
  dismissed: string | null,
  today: Date,
): boolean {
  if (summary.red + summary.yellow === 0) return false
  if (summary.red > 0) return true
  return dismissed !== bannerDismissKey(summary, today)
}

// bannerDismissKey 为“今天不再提示”要记下的值
export function bannerDismissKey(summary: AttentionSummary, today: Date): string {
  return `${todayText(today)}|${summary.signature}`
}

// RowMembership 为一个账户行的家庭组身份（vault.ts 的 FamilyMembership 结构兼容）
export interface RowMembership {
  role: 'primary' | 'member'
  group: { id: string }
}

// familyRowCounts 为家庭组下拉原有 6 项的计数（按家庭组显示与“全部”同为 all）与每组的账户行数：对全部账户行计，
// 与“权益：全部 (N)”同口径，不受其他筛选影响。memberships 为每个账户行的家庭组身份（非家庭组为 undefined）
export function familyRowCounts(memberships: Iterable<RowMembership | undefined>): {
  result: { all: number; in: number; primary: number; member: number; none: number }
  groups: Map<string, number>
} {
  const result = { all: 0, in: 0, primary: 0, member: 0, none: 0 }
  const groups = new Map<string, number>()
  for (const membership of memberships) {
    result.all += 1
    if (membership === undefined) {
      result.none += 1
      continue
    }
    result.in += 1
    result[membership.role] += 1
    groups.set(membership.group.id, (groups.get(membership.group.id) ?? 0) + 1)
  }
  return { result, groups }
}
