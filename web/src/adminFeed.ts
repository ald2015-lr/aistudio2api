import type { Account, AccountsDelta, Cooldown, CooldownsDelta } from '@/types'

// 管理事件流增量推送的页面端规则（服务端见 internal/app/admin_feed.go，协议见 docs/protocol.md“管理事件流”）。
// 这里只放纯函数、只用 import type（不依赖 Vue 与浏览器），node --test 直接跑（见 adminFeed.test.ts）。
//
// 账户列表与冷却列表各有一个版本号 seq：服务端每次有变化加一，起点为服务进程第一次推送时的 Unix 微秒数。页面记下当前这份列表的版本号：
// - 整份（事件流的 accounts、cooldowns 事件或 GET 的结果）：没有版本号（旧版服务、没有管理页连接时现建的 GET 结果）照旧替换、
//   本地版本号清空；本地没有版本号或新版本号不小于本地时替换；否则是更旧的一份，丢弃
// - 增量（accounts_delta、cooldowns_delta，把版本 base 或 base 与 seq 之间任一版本的列表变成 seq）：seq 不大于本地时丢弃；base 不大于
//   本地时合并；本地没有版本号、base 大于本地（断档）或合并对不上时接不上：重新读取整份
// - 事件流（重新）连接时清空版本号（新连接的第一份一定是整份）；连接之前发出、之后才返回的 GET 结果不采用（服务重启后版本号重新起算）
// - 重新读取（补全）同一时间只发一次（requestResync）。读取进行中收到的、接不上的增量先存着（queued），读取结果处理之后按到达顺序
//   重新处理（resyncDone）：seq 不大于读到的版本的丢弃，接得上的合并，仍然接不上的（读取之后又断档）再读一次。同一连接上每份增量的
//   base 等于上一份的 seq，读到的版本不早于触发读取的增量，所以读取期间服务端接着推的增量都接得上，列表持续变化、读取又慢时也只读一次

// QueuedDelta 为补全的读取进行中收到、接不上本地版本的一份增量（读取结束后按到达顺序重新处理，见 resyncDone）
export interface QueuedDelta<D> {
  seq: number
  delta: D
}

// ListVersion 为一份列表在页面上的版本：seq 为当前这份的版本号，null 为没有；epoch 为事件流连接的序号，每次（重新）连接加一；
// fetching 为补全的读取正在进行，queued 为这期间收到、接不上本地版本的增量（按到达顺序，最多 QUEUED_LIMIT 份）
export interface ListVersion<D = unknown> {
  seq: number | null
  epoch: number
  fetching: boolean
  queued: QueuedDelta<D>[]
}

// DeltaResult 为处理一份增量的结果：合并后的新列表（没变的条目沿用原对象）、ignore（丢弃，本地已有不旧于它的）、resync（接不上，
// 丢弃并重新读取整份）或 queued（接不上，补全的读取正在进行：先存着，读完重新处理）
export type DeltaResult<T> = T[] | 'ignore' | 'resync' | 'queued'

// QUEUED_LIMIT 为补全的读取进行中最多存下的增量份数（与服务端记下的最近变化数相同）：读取迟迟不返回时丢掉最早的，读完重新处理时
// 接不上就再读一次
export const QUEUED_LIMIT = 64

// newListVersion 返回还没有版本号的列表版本
export function newListVersion<D = unknown>(): ListVersion<D> {
  return { seq: null, epoch: 0, fetching: false, queued: [] }
}

// resetListVersion 在事件流（重新）连接时调用：清空版本号与存下的增量（新连接的第一份是整份），连接序号加一；进行中的补全读取照常
// 返回，结果不采用（见 acceptFetched）
export function resetListVersion(version: ListVersion): void {
  version.seq = null
  version.epoch += 1
  version.queued = []
}

// requestResync 返回要不要现在发出补全的读取：已有补全的读取在进行时不发（这期间接不上的增量先存着，见 receiveAccountsDelta）
export function requestResync(version: ListVersion): boolean {
  if (version.fetching) return false
  version.fetching = true
  version.queued = []
  return true
}

// resyncDone 在补全的读取结束、读到的结果按 acceptFetched 处理之后调用（ok 为读取成功）：返回读取期间存下的增量，调用方按到达顺序
// 重新处理（receiveAccountsDelta 等，接不上时再读一次）。读取失败或本地没有版本号（读到的没有版本号、其间重新连接过还没收到整份）
// 时丢掉存下的，之后的断档会再要求
export function resyncDone<D>(version: ListVersion<D>, ok: boolean): QueuedDelta<D>[] {
  const queued = version.queued
  version.fetching = false
  version.queued = []
  if (!ok || version.seq === null) return []
  return queued
}

// acceptFull 判断事件流推送的整份列表要不要替换本地的（seq 为事件的版本号，旧版服务没有）；替换时记下版本号
export function acceptFull(version: ListVersion, seq: number | undefined): boolean {
  if (seq === undefined) {
    version.seq = null
    return true
  }
  if (version.seq !== null && seq < version.seq) return false
  version.seq = seq
  return true
}

// acceptFetched 判断 GET 读到的整份列表要不要替换本地的：epoch 为发出 GET 时的连接序号，其间事件流重新连接过时不采用
export function acceptFetched(
  version: ListVersion,
  seq: number | undefined,
  epoch: number,
): boolean {
  if (epoch !== version.epoch) return false
  return acceptFull(version, seq)
}

// decideDelta 按版本号判断一份增量：apply 为合并，ignore 为丢弃，resync 为接不上
export function decideDelta(
  version: ListVersion,
  base: number,
  seq: number,
): 'apply' | 'ignore' | 'resync' {
  if (version.seq === null) return 'resync'
  if (seq <= version.seq) return 'ignore'
  if (base > version.seq) return 'resync'
  return 'apply'
}

// receiveAccountsDelta 处理账户列表的增量（事件流收到的，或补全的读取结束后交回的）：合并成功时记下版本号、返回新列表
export function receiveAccountsDelta(
  version: ListVersion<AccountsDelta>,
  current: readonly Account[],
  seq: number,
  delta: AccountsDelta,
): DeltaResult<Account> {
  return receiveDelta(version, current, seq, delta, applyAccountsDelta)
}

// receiveCooldownsDelta 处理冷却列表的增量，同 receiveAccountsDelta
export function receiveCooldownsDelta(
  version: ListVersion<CooldownsDelta>,
  current: readonly Cooldown[],
  seq: number,
  delta: CooldownsDelta,
): DeltaResult<Cooldown> {
  return receiveDelta(version, current, seq, delta, applyCooldownsDelta)
}

// receiveDelta 按版本号判断并合并一份增量；接不上时补全的读取正在进行就先存着（queued，超过 QUEUED_LIMIT 份丢掉最早的），否则要求
// 重新读取（resync）
function receiveDelta<T, D extends { base: number }>(
  version: ListVersion<D>,
  current: readonly T[],
  seq: number,
  delta: D,
  apply: (current: readonly T[], delta: D) => T[] | undefined,
): DeltaResult<T> {
  const action = decideDelta(version, delta.base, seq)
  if (action === 'ignore') return 'ignore'
  if (action === 'apply') {
    const merged = apply(current, delta)
    if (merged !== undefined) {
      version.seq = seq
      return merged
    }
  }
  if (!version.fetching) return 'resync'
  version.queued.push({ seq, delta })
  if (version.queued.length > QUEUED_LIMIT) version.queued.shift()
  return 'queued'
}

// applyAccountsDelta 把增量合并进账户列表：去掉 removed 与 accounts 里的账户，再把 accounts 放到 indexes 指定的位置；对不上时返回 undefined
export function applyAccountsDelta(
  current: readonly Account[],
  delta: AccountsDelta,
): Account[] | undefined {
  if (!Array.isArray(delta.accounts) || !Array.isArray(delta.removed)) return undefined
  const drop = new Set<string>(delta.removed)
  for (const account of delta.accounts) drop.add(account.id)
  return mergeByKey(
    current,
    (account) => account.id,
    drop,
    delta.accounts,
    delta.indexes,
    delta.total,
  )
}

// applyCooldownsDelta 把增量合并进冷却列表：去掉 accounts 里这些账户的全部冷却，再把 cooldowns（这些账户现在的冷却）放到 indexes
// 指定的位置；对不上（含 cooldowns 里有不在 accounts 里的账户）时返回 undefined
export function applyCooldownsDelta(
  current: readonly Cooldown[],
  delta: CooldownsDelta,
): Cooldown[] | undefined {
  if (!Array.isArray(delta.accounts) || !Array.isArray(delta.cooldowns)) return undefined
  const drop = new Set<string>(delta.accounts)
  if (delta.cooldowns.some((cooldown) => !drop.has(cooldown.account_id))) return undefined
  return mergeByKey(
    current,
    (cooldown) => cooldown.account_id,
    drop,
    delta.cooldowns,
    delta.indexes,
    delta.total,
  )
}

// mergeByKey 按增量合并一份列表：去掉键在 drop 里的条目，其余保持原来的相对顺序，再把 inserts 依次放到 indexes 指定的位置
// （新列表里的下标，从小到大），结果共 total 条。下标不递增、越界或条数对不上时返回 undefined（本地列表与增量的起点不一致）
function mergeByKey<T>(
  current: readonly T[],
  keyOf: (item: T) => string,
  drop: ReadonlySet<string>,
  inserts: readonly T[],
  indexes: readonly number[],
  total: number,
): T[] | undefined {
  if (
    !Array.isArray(inserts) ||
    !Array.isArray(indexes) ||
    inserts.length !== indexes.length ||
    !Number.isSafeInteger(total) ||
    total < 0
  ) {
    return undefined
  }
  const merged: T[] = []
  let next = 0
  const place = (): void => {
    while (next < inserts.length && indexes[next] === merged.length) {
      merged.push(inserts[next]!)
      next += 1
    }
  }
  for (const item of current) {
    if (drop.has(keyOf(item))) continue
    place()
    if (merged.length >= total) return undefined
    merged.push(item)
  }
  place()
  if (next !== inserts.length || merged.length !== total) return undefined
  return merged
}
