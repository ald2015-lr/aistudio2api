// 家庭组按权益分类（纯函数，不导入任何运行时模块：不依赖 vue 与 @/ 别名，可用 node --test 直接测；vault.ts 只转调这里）。
// 分类规则（按顺序，第一条成立就停）：
// 1. 主邮箱有“新鲜”的账户行且权益已读到 → 按主邮箱（Google 家庭组的会员是主邮箱买的，成员只是共享）；
// 2. 否则按“新鲜”成员里已读到权益的多数（并列取高档），basis 为 members；主邮箱只有过时的行时 primary 为 stale；
// 3. 都没有新鲜数据 → 退回过时数据（先主邮箱、再成员多数），fresh 为假：只标“权益可能过时”，不下红色结论；
// 4. 全组都读不到 → unknown，不按 Free 算，也不计入 Free 那一类。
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
}

// EmailTier 为组里一个邮箱的权益：fresh 为来自新鲜的账户行
export interface EmailTier {
  email: string
  tier: Tier
  fresh: boolean
}

export interface GroupTier {
  tier: Tier
  basis: 'primary' | 'members' | 'none'
  // fresh 为结论来自新鲜数据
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

// plurality 取人数最多的档，并列取高档；没有时为 unknown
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
  const freshMembers = members
    .filter((entry) => known(entry) && entry.fresh)
    .map((entry) => entry.tier as Tier)
  const staleMembers = members
    .filter((entry) => known(entry) && !entry.fresh)
    .map((entry) => entry.tier as Tier)
  let tier: Tier = 'unknown'
  let basis: GroupTier['basis'] = 'none'
  let fresh = false
  if (known(primary) && primary.fresh) {
    tier = primary.tier
    basis = 'primary'
    fresh = true
  } else if (freshMembers.length > 0) {
    tier = plurality(freshMembers)
    basis = 'members'
    fresh = true
  } else if (known(primary)) {
    tier = primary.tier
    basis = 'primary'
  } else if (staleMembers.length > 0) {
    tier = plurality(staleMembers)
    basis = 'members'
  }
  let suspectDrop: Tier | null = null
  if (basis === 'primary' && fresh && freshMembers.length > 0) {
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

// TierNote 为权益标签旁的灰色小字（vault.ts 的 familyTierNotes 只把它换成显示文字）：byMembers 按成员推断；
// stale 权益可能过时（全组都不新鲜）；primaryStale 主邮箱权益可能过时（按新鲜成员定档、主邮箱只有旧值时）
export type TierNote = 'byMembers' | 'stale' | 'primaryStale'

// tierNotes 为一组标签旁要加的小字；未知不加（标签本身就是“未知”）。数据过时时这是提醒别信旧值的唯一可见标记
export function tierNotes(info: GroupTier): TierNote[] {
  const notes: TierNote[] = []
  if (info.tier === 'unknown') return notes
  if (info.basis === 'members') notes.push('byMembers')
  if (!info.fresh) notes.push('stale')
  else if (info.primary === 'stale') notes.push('primaryStale')
  return notes
}

// ---------- 筛选与计数（vault.ts 的 familyFilterMatches 只转调这里） ----------

// FamilyStatus 为一个家庭组的分类状态（useFamilyStatus 按组编号给出）；第 2 步在这里加到期状态
export interface FamilyStatus {
  info: GroupTier
}

// familyStatuses 为各家庭组的分类状态（组编号 → 状态；vault.ts 的 useFamilyStatus 只转调这里）。ready 为账户列表已知
// （载入中、或载入失败且一个账户都没有时为假），familiesFailed 为家庭组文件出错：任一不满足时为空表，不显示分类，
// 免得闪一下“未知”；空表下 categoryMatches 对任何一类都为假
export function familyStatuses(
  groups: readonly (TierGroup & { id: string })[],
  byEmail: ReadonlyMap<string, readonly TierAccount[]>,
  ready: boolean,
  familiesFailed: boolean,
): Map<string, FamilyStatus> {
  const map = new Map<string, FamilyStatus>()
  if (!ready || familiesFailed) return map
  for (const group of groups) map.set(group.id, { info: classifyGroup(group, byEmail) })
  return map
}

export type FamilyCategory = `tier:${Tier}`

// FAMILY_CATEGORIES 为家庭组下拉“按权益”小块与卡片筛选的顺序
export const FAMILY_CATEGORIES: readonly FamilyCategory[] = [
  'tier:Ultra',
  'tier:Pro',
  'tier:Plus',
  'tier:Free',
  'tier:unknown',
]

export function isFamilyCategory(value: string): value is FamilyCategory {
  return (FAMILY_CATEGORIES as readonly string[]).includes(value)
}

// categoryTier 为分类筛选对应的权益档
export function categoryTier(category: FamilyCategory): Tier {
  return category.slice('tier:'.length) as Tier
}

// categoryMatches 判断一个组是否属于这一类；没有分类状态（账户列表没载入、家庭组文件出错）的组不属于任何一类，也不算 unknown
export function categoryMatches(
  category: FamilyCategory,
  status: FamilyStatus | undefined,
): boolean {
  return status !== undefined && `tier:${status.info.tier}` === category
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

// ---------- 到期（第 2 步接线；第 1 步只用于测试“结论不新鲜时不出红色”） ----------

export const FAMILY_EXPIRY_SOON_DAYS = 7

// dayNumber 为本地日期（年月日）的天序号；parseDay 校验 YYYY-MM-DD 是真实存在的日期，空串、没填与非法都为 null
export function dayNumber(date: Date): number {
  return Math.round(Date.UTC(date.getFullYear(), date.getMonth(), date.getDate()) / 86_400_000)
}

export function parseDay(value: string | undefined): number | null {
  if (value === undefined || !/^\d{4}-\d{2}-\d{2}$/.test(value)) return null
  const [y, m, d] = value.split('-').map(Number) as [number, number, number]
  const time = Date.UTC(y, m - 1, d)
  const check = new Date(time)
  if (check.getUTCFullYear() !== y || check.getUTCMonth() !== m - 1 || check.getUTCDate() !== d)
    return null
  return Math.round(time / 86_400_000)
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
  // level：red 已掉档；yellow 要核对（快到期、过了日期仍是付费档或无法确认、疑似刚掉档）；gray 正常或未填；none 不显示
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

// groupAlert 为一组的到期与掉档状态。红色只在结论来自新鲜数据时出现；数据过时只给黄色“无法确认”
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
