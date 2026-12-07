import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { describe, test } from 'node:test'
import type { Account, AccountsDelta, AdminEvent, Cooldown, CooldownsDelta } from '@/types'
import {
  acceptFetched,
  acceptFull,
  applyAccountsDelta,
  applyCooldownsDelta,
  decideDelta,
  newListVersion,
  QUEUED_LIMIT,
  receiveAccountsDelta,
  receiveCooldownsDelta,
  requestResync,
  resetListVersion,
  resyncDone,
  type DeltaResult,
  type ListVersion,
} from './adminFeed.ts'

// 管理事件流增量合并的测试（npm test，即 node --experimental-strip-types --test）：逐条规则的表格用例，加上回放 Go 生成的跨语言金样
// internal/app/testdata/admin_feed_stream.json（TestAdminFeedDeltaFixture 用 -update 重新生成），判定与合并结果必须与 Go 的模拟页面相同

function account(id: string, state = 'ready'): Account {
  return {
    id,
    label: id,
    enabled: true,
    state: state as Account['state'],
    proxy: '',
    locale: '',
    timezone: '',
    models: ['m'],
    benefit_tier: 'Free',
    message: '',
    benefit_tier_known: true,
    pool: 'normal',
  }
}

function cooldown(accountID: string, model: string): Cooldown {
  return {
    account_id: accountID,
    account_label: accountID,
    channel: 'playground',
    model_id: model,
    until: '2026-12-07T08:00:00Z',
  }
}

function versionAt<D = unknown>(seq: number | null): ListVersion<D> {
  const version = newListVersion<D>()
  version.seq = seq
  return version
}

// oneDelta 为把第 index 个账户改成 state 的账户增量（共 total 个账户）
function oneDelta(base: number, index: number, state: string, total = 4): AccountsDelta {
  return { base, total, accounts: [account(`a${index}`, state)], indexes: [index], removed: [] }
}

function ids(list: readonly Account[] | undefined): string[] | undefined {
  return list?.map((item) => `${item.id}:${item.state}`)
}

describe('版本号规则', () => {
  test('整份列表：没有本地版本号或不旧于本地时替换，更旧的丢弃，旧版服务不带版本号时照旧替换并清空', () => {
    const version = newListVersion()
    assert.equal(acceptFull(version, 10), true)
    assert.equal(version.seq, 10)
    assert.equal(acceptFull(version, 10), true)
    assert.equal(acceptFull(version, 9), false)
    assert.equal(version.seq, 10)
    assert.equal(acceptFull(version, 12), true)
    assert.equal(version.seq, 12)
    assert.equal(acceptFull(version, undefined), true)
    assert.equal(version.seq, null)
    assert.equal(acceptFull(version, 3), true)
  })

  test('读取的结果：事件流其间重新连接过时不采用，其余同整份列表', () => {
    const version = versionAt(20)
    const epoch = version.epoch
    assert.equal(acceptFetched(version, 25, epoch), true)
    assert.equal(acceptFetched(version, 21, epoch), false)
    resetListVersion(version)
    assert.equal(version.seq, null)
    // 服务重启后版本号可能变小：连接之前发出的读取即使版本号更大也不采用
    assert.equal(acceptFetched(version, 99, epoch), false)
    assert.equal(acceptFull(version, 5), true)
    assert.equal(acceptFetched(version, 6, version.epoch), true)
  })

  test('增量：本地没有版本号或断档时重新读取，不比本地新的丢弃，起点不晚于本地的合并', () => {
    assert.equal(decideDelta(versionAt(null), 1, 2), 'resync')
    assert.equal(decideDelta(versionAt(10), 9, 10), 'ignore')
    assert.equal(decideDelta(versionAt(10), 5, 8), 'ignore')
    assert.equal(decideDelta(versionAt(10), 10, 11), 'apply')
    // 本地来自比增量起点新的读取：起点与本地之间的变化已含在增量里，照样合并
    assert.equal(decideDelta(versionAt(10), 7, 12), 'apply')
    assert.equal(decideDelta(versionAt(10), 11, 12), 'resync')
  })

  test('补全的读取同一时间只发一次；读取期间接不上的增量先存着，读完按到达顺序交回，接得上的合并、仍断档的再读', () => {
    const list = [account('a0'), account('a1'), account('a2'), account('a3')]
    const version = versionAt<AccountsDelta>(10)
    // 第 11 版没收到：第 12 版接不上，要求读取
    assert.equal(receiveAccountsDelta(version, list, 12, oneDelta(11, 1, 'busy')), 'resync')
    assert.equal(requestResync(version), true)
    assert.equal(requestResync(version), false, '读取进行中不另发')
    // 读取期间服务端接着推：接不上本地的 10，先存着
    assert.equal(receiveAccountsDelta(version, list, 13, oneDelta(12, 2, 'busy')), 'queued')
    assert.equal(receiveAccountsDelta(version, list, 14, oneDelta(13, 3, 'busy')), 'queued')
    // 读到第 13 版（读取在第 13 版之后处理）：第 13 版丢弃，第 14 版接得上、合并，不再读
    const fetched = [account('a0'), account('a1', 'busy'), account('a2', 'busy'), account('a3')]
    assert.equal(acceptFetched(version, 13, version.epoch), true)
    const queued = resyncDone(version, true)
    assert.deepEqual(
      queued.map((entry) => entry.seq),
      [13, 14],
    )
    assert.equal(version.fetching, false)
    let current: Account[] = fetched
    const decisions = queued.map(({ seq, delta }) => {
      const result = receiveAccountsDelta(version, current, seq, delta)
      if (Array.isArray(result)) {
        current = result
        return 'apply'
      }
      return result
    })
    assert.deepEqual(decisions, ['ignore', 'apply'])
    assert.equal(version.seq, 14)
    assert.deepEqual(ids(current), ['a0:ready', 'a1:busy', 'a2:busy', 'a3:busy'])

    // 第 15 版没收到，第 16 版接不上、要求读取；读取期间第 17 版又没收到（读取之后又断档）：存下的第 18 版接不上读到的第 16 版，
    // 交回时要求再读一次
    assert.equal(receiveAccountsDelta(version, current, 16, oneDelta(15, 0, 'busy')), 'resync')
    assert.equal(requestResync(version), true)
    assert.equal(receiveAccountsDelta(version, current, 18, oneDelta(17, 0, 'ready')), 'queued')
    assert.equal(acceptFetched(version, 16, version.epoch), true)
    const [again] = resyncDone(version, true)
    assert.ok(again !== undefined)
    assert.equal(receiveAccountsDelta(version, current, again.seq, again.delta), 'resync')
    assert.equal(requestResync(version), true)
  })

  test('补全的读取失败、读到的没有版本号或其间重新连接时丢掉存下的增量；最多存 QUEUED_LIMIT 份', () => {
    const list = [account('a0'), account('a1'), account('a2'), account('a3')]
    const version = versionAt<AccountsDelta>(10)
    assert.equal(requestResync(version), true)
    receiveAccountsDelta(version, list, 13, oneDelta(12, 1, 'busy'))
    assert.deepEqual(resyncDone(version, false), [], '读取失败不立即重试，之后的断档会再要求')
    assert.equal(version.fetching, false)
    assert.equal(receiveAccountsDelta(version, list, 14, oneDelta(13, 1, 'busy')), 'resync')

    assert.equal(requestResync(version), true)
    receiveAccountsDelta(version, list, 15, oneDelta(14, 1, 'busy'))
    version.seq = null // 读到的没有版本号（旧版服务或没有管理页连接）
    assert.deepEqual(resyncDone(version, true), [])

    version.seq = 20
    assert.equal(requestResync(version), true)
    receiveAccountsDelta(version, list, 22, oneDelta(21, 1, 'busy'))
    resetListVersion(version) // 读取期间重新连接：旧连接上存下的增量作废，新连接的第一份是整份
    assert.equal(acceptFetched(version, 30, version.epoch - 1), false)
    assert.deepEqual(resyncDone(version, true), [])

    const long = versionAt<AccountsDelta>(10)
    assert.equal(requestResync(long), true)
    for (let seq = 12; seq < 12 + QUEUED_LIMIT + 5; seq += 1) {
      assert.equal(receiveAccountsDelta(long, list, seq, oneDelta(seq - 1, 1, 'busy')), 'queued')
    }
    assert.equal(long.queued.length, QUEUED_LIMIT)
    assert.equal(long.queued[0]?.seq, 17, '超过上限时丢掉最早的')
  })
})

describe('账户列表的增量合并', () => {
  const base = [account('a'), account('b'), account('c'), account('d')]

  test('改动、新增、删除与挪位置', () => {
    const delta: AccountsDelta = {
      base: 1,
      total: 4,
      accounts: [account('x'), account('c', 'busy'), account('a')],
      indexes: [0, 2, 3],
      removed: ['b'],
    }
    const merged = applyAccountsDelta(base, delta)
    assert.deepEqual(ids(merged), ['x:ready', 'd:ready', 'c:busy', 'a:ready'])
    // 没变的账户沿用原对象，原列表不改
    assert.equal(merged?.[1], base[3])
    assert.deepEqual(ids(base), ['a:ready', 'b:ready', 'c:ready', 'd:ready'])
  })

  test('对不上时返回 undefined：条数不符、下标不递增或越界、插入与下标个数不同', () => {
    const one = [account('b', 'busy')]
    assert.equal(
      applyAccountsDelta(base, { base: 1, total: 5, accounts: one, indexes: [1], removed: [] }),
      undefined,
    )
    assert.equal(
      applyAccountsDelta(base, { base: 1, total: 3, accounts: one, indexes: [1], removed: [] }),
      undefined,
    )
    assert.equal(
      applyAccountsDelta(base, {
        base: 1,
        total: 4,
        accounts: [account('a'), account('b')],
        indexes: [1, 0],
        removed: [],
      }),
      undefined,
    )
    assert.equal(
      applyAccountsDelta(base, { base: 1, total: 4, accounts: one, indexes: [9], removed: [] }),
      undefined,
    )
    assert.equal(
      applyAccountsDelta(base, { base: 1, total: 4, accounts: one, indexes: [], removed: [] }),
      undefined,
    )
    assert.deepEqual(
      ids(
        applyAccountsDelta(base, { base: 1, total: 4, accounts: one, indexes: [1], removed: [] }),
      ),
      ['a:ready', 'b:busy', 'c:ready', 'd:ready'],
    )
  })

  test('处理增量：合并成功时记下版本号，对不上时要求重新读取', () => {
    const version = versionAt<AccountsDelta>(5)
    const ok = receiveAccountsDelta(version, base, 6, {
      base: 5,
      total: 4,
      accounts: [account('d', 'busy')],
      indexes: [3],
      removed: [],
    })
    assert.ok(Array.isArray(ok))
    assert.equal(version.seq, 6)
    const bad = receiveAccountsDelta(version, base, 7, {
      base: 6,
      total: 9,
      accounts: [],
      indexes: [],
      removed: [],
    })
    assert.equal(bad, 'resync')
    assert.equal(version.seq, 6)
  })
})

describe('冷却列表的增量合并', () => {
  const base = [cooldown('a', 'm1'), cooldown('a', 'm2'), cooldown('b', 'm1'), cooldown('c', 'm1')]
  const key = (list: readonly Cooldown[] | undefined): string[] | undefined =>
    list?.map((item) => `${item.account_id}/${item.model_id}`)

  test('列出的账户整组替换：改、清空、新增一组', () => {
    const delta: CooldownsDelta = {
      base: 1,
      total: 4,
      accounts: ['a', 'b', 'd'],
      cooldowns: [cooldown('a', 'm3'), cooldown('d', 'm1'), cooldown('d', 'm2')],
      indexes: [0, 2, 3],
    }
    assert.deepEqual(key(applyCooldownsDelta(base, delta)), ['a/m3', 'c/m1', 'd/m1', 'd/m2'])
  })

  test('插入的冷却不属于列出的账户时对不上', () => {
    const delta: CooldownsDelta = {
      base: 1,
      total: 4,
      accounts: ['a'],
      cooldowns: [cooldown('b', 'm9')],
      indexes: [0],
    }
    assert.equal(applyCooldownsDelta(base, delta), undefined)
  })

  test('全部清空', () => {
    const version = versionAt<CooldownsDelta>(3)
    const merged = receiveCooldownsDelta(version, base, 4, {
      base: 3,
      total: 0,
      accounts: ['a', 'b', 'c'],
      cooldowns: [],
      indexes: [],
    })
    assert.deepEqual(merged, [])
    assert.equal(version.seq, 4)
  })
})

// ---------- 跨语言金样回放 ----------

type Kind = 'accounts' | 'cooldowns'

interface FixtureStep {
  page: number
  op: 'open' | 'event' | 'get' | 'check'
  kind?: Kind
  epoch?: number
  resync?: boolean
  expect?: string
  // replay 为补全的读取处理之后，交回的各份增量（读取期间存下的）的判定
  replay?: string[]
  data?: unknown
}

type FetchedBody = { accounts?: Account[]; cooldowns?: Cooldown[]; seq?: number }

// FixturePage 照 App.vue 的 handleAdminEvent、loadAccounts、resync、receiveAccounts 处理账户列表与冷却列表
class FixturePage {
  accounts: Account[] = []
  cooldowns: Cooldown[] = []
  readonly accountsVersion = newListVersion<AccountsDelta>()
  readonly cooldownsVersion = newListVersion<CooldownsDelta>()
  // resyncGets 为按 requestResync 应发出、还没处理的补全读取数
  readonly resyncGets: Record<Kind, number> = { accounts: 0, cooldowns: 0 }

  version(kind: Kind): ListVersion {
    return kind === 'accounts' ? this.accountsVersion : this.cooldownsVersion
  }

  open(): void {
    resetListVersion(this.accountsVersion)
    resetListVersion(this.cooldownsVersion)
  }

  event(event: AdminEvent): string {
    switch (event.type) {
      case 'accounts':
        if (!acceptFull(this.accountsVersion, event.seq)) return 'stale'
        this.accounts = event.data.accounts
        return 'full'
      case 'cooldowns':
        if (!acceptFull(this.cooldownsVersion, event.seq)) return 'stale'
        this.cooldowns = event.data
        return 'full'
      case 'accounts_delta':
        return this.accountsDelta(event.seq, event.data)
      case 'cooldowns_delta':
        return this.cooldownsDelta(event.seq, event.data)
      default:
        throw new Error(`金样里不应有 ${event.type} 事件`)
    }
  }

  // accountsDelta、cooldownsDelta 处理一份增量（事件流收到的，或补全的读取结束后交回的），返回判定
  accountsDelta(seq: number, delta: AccountsDelta): string {
    const result = receiveAccountsDelta(this.accountsVersion, this.accounts, seq, delta)
    return this.settle('accounts', result, (list) => {
      this.accounts = list
    })
  }

  cooldownsDelta(seq: number, delta: CooldownsDelta): string {
    const result = receiveCooldownsDelta(this.cooldownsVersion, this.cooldowns, seq, delta)
    return this.settle('cooldowns', result, (list) => {
      this.cooldowns = list
    })
  }

  settle<T>(kind: Kind, result: DeltaResult<T>, store: (list: T[]) => void): string {
    if (result === 'resync') {
      if (requestResync(this.version(kind))) this.resyncGets[kind] += 1
      return 'resync'
    }
    if (result === 'ignore' || result === 'queued') return result
    store(result)
    return 'apply'
  }

  // fetched 处理一次读取的响应（epoch 为发出读取时的连接序号）；resync 为补全的读取：处理之后把读取期间存下的增量按到达顺序交回
  // 重新处理。返回读取的判定与交回的各份增量的判定
  fetched(
    kind: Kind,
    body: FetchedBody,
    epoch: number,
    resync: boolean,
  ): { decision: string; replay: string[] } {
    let decision = 'stale'
    if (acceptFetched(this.version(kind), body.seq, epoch)) {
      if (kind === 'accounts') this.accounts = body.accounts ?? []
      else this.cooldowns = body.cooldowns ?? []
      decision = 'full'
    }
    const replay: string[] = []
    if (resync && kind === 'accounts') {
      for (const { seq, delta } of resyncDone(this.accountsVersion, true)) {
        replay.push(this.accountsDelta(seq, delta))
      }
    } else if (resync) {
      for (const { seq, delta } of resyncDone(this.cooldownsVersion, true)) {
        replay.push(this.cooldownsDelta(seq, delta))
      }
    }
    return { decision, replay }
  }
}

test('回放 Go 生成的跨语言金样：每一步的判定与检查点的两份列表都与 Go 的模拟页面相同', () => {
  const path = new URL('../../internal/app/testdata/admin_feed_stream.json', import.meta.url)
  const fixture = JSON.parse(readFileSync(path, 'utf8')) as { steps: FixtureStep[] }
  const pages = [new FixturePage(), new FixturePage()]
  const seen = new Set<string>()
  let checks = 0
  fixture.steps.forEach((step, index) => {
    const where = `第 ${index} 步（页面 ${step.page} ${step.op} ${step.kind ?? ''}）`
    if (step.op === 'check') {
      const want = step.data as { accounts: Account[]; cooldowns: Cooldown[] }
      for (const page of pages) {
        assert.deepStrictEqual(page.accounts, want.accounts, `${where}账户列表`)
        assert.deepStrictEqual(page.cooldowns, want.cooldowns, `${where}冷却列表`)
      }
      checks += 1
      return
    }
    const page = pages[step.page]
    assert.ok(page !== undefined, where)
    if (step.op === 'open') {
      page.open()
      return
    }
    const kind = step.kind
    assert.ok(kind !== undefined, where)
    let decision: string
    if (step.op === 'event') {
      decision = page.event(step.data as AdminEvent)
      seen.add(decision)
    } else {
      const resync = step.resync === true
      if (resync) {
        assert.ok(page.resyncGets[kind] > 0, `${where}：页面没有要求补全的读取`)
        page.resyncGets[kind] -= 1
      }
      const result = page.fetched(kind, step.data as FetchedBody, step.epoch ?? 0, resync)
      decision = result.decision
      assert.deepEqual(result.replay, step.replay ?? [], `${where}：交回的增量的判定`)
      seen.add(`get-${decision}`)
      for (const replayed of result.replay) seen.add(`replay-${replayed}`)
    }
    assert.equal(decision, step.expect, where)
  })
  for (const page of pages) assert.deepEqual(page.resyncGets, { accounts: 0, cooldowns: 0 })
  assert.ok(checks > 0)
  // 金样覆盖全部判定（Go 端 TestAdminFeedDeltaFixture 同样检查）
  for (const decision of FIXTURE_DECISIONS) {
    assert.ok(seen.has(decision), `金样没有覆盖判定 ${decision}`)
  }
})

// FIXTURE_DECISIONS 为金样必须覆盖的判定（与 Go 端 feedFixtureDecisions 相同）
const FIXTURE_DECISIONS = [
  'full',
  'stale',
  'apply',
  'ignore',
  'resync',
  'queued',
  'get-full',
  'get-stale',
  'replay-apply',
  'replay-ignore',
  'replay-resync',
  'replay-queued',
]

// ---------- 补全的读取期间列表持续变化 ----------

// simulateResync 离散事件模拟：服务端照 admin_feed.go 的连接语义（连接记下上一份的版本，增量从它到当前版本，落后超过记下的变化数
// 发整份），页面用 FixturePage（即 App.vue 的处理）。每秒改一个账户，事件流延迟 50ms，GET 25ms 后在服务端生成、再过 25ms 加
// transfer 毫秒交给页面；lose 列出的时刻发出的那份增量页面没能处理（断档）。返回补全读取的次数、合并的增量份数（含读完交回的）
// 与结束时页面是否与服务端相同
function simulateResync(
  transfer: number,
  lose: readonly number[],
  seconds = 60,
): { gets: number; applied: number; caughtUp: boolean } {
  const tasks: { at: number; order: number; run: () => void }[] = []
  let now = 0
  let order = 0
  const at = (time: number, run: () => void): void => {
    tasks.push({ at: time, order: order++, run })
    tasks.sort((left, right) => left.at - right.at || left.order - right.order)
  }
  const total = 20
  let list = Array.from({ length: total }, (_, index) => account(`s${index}@example.com`))
  let seq = 1_000_000
  const history: { seq: number; touched: string }[] = []
  let sent = 0
  let random = 7
  const page = new FixturePage()
  page.open()
  let gets = 0
  let applied = 0

  const issueResyncs = (): void => {
    while (page.resyncGets.accounts > 0) {
      page.resyncGets.accounts -= 1
      gets += 1
      const epoch = page.accountsVersion.epoch
      at(now + 25, () => {
        const body = JSON.parse(JSON.stringify({ accounts: list, seq })) as FetchedBody
        at(now + 25 + transfer, () => {
          const { replay } = page.fetched('accounts', body, epoch, true)
          applied += replay.filter((decision) => decision === 'apply').length
          issueResyncs()
        })
      })
    }
  }
  const send = (lost: boolean): void => {
    const base = sent
    sent = seq
    let event: AdminEvent
    if (base === 0 || seq - base > history.length) {
      event = { type: 'accounts', seq, data: { accounts: list } }
    } else {
      const touched = new Set(
        history.filter((change) => change.seq > base).map((change) => change.touched),
      )
      const indexes: number[] = []
      const accounts: Account[] = []
      list.forEach((item, index) => {
        if (!touched.has(item.id)) return
        indexes.push(index)
        accounts.push(item)
      })
      event = {
        type: 'accounts_delta',
        seq,
        data: { base, total, accounts, indexes, removed: [] },
      }
    }
    if (lost) return
    const payload = JSON.parse(JSON.stringify(event)) as AdminEvent
    at(now + 50, () => {
      if (page.event(payload) === 'apply') applied += 1
      issueResyncs()
    })
  }

  send(false)
  for (let time = 1000; time <= seconds * 1000; time += 1000) {
    at(time, () => {
      random = (random * 1103515245 + 12345) % 2147483648
      const index = random % total
      const next = list.slice()
      const changed = next[index]!
      next[index] = account(changed.id, changed.state === 'ready' ? 'busy' : 'ready')
      list = next
      seq += 1
      history.push({ seq, touched: changed.id })
      if (history.length > 64) history.shift()
      send(lose.includes(time))
    })
  }
  while (tasks.length > 0) {
    const task = tasks.shift()!
    now = task.at
    task.run()
  }
  const caughtUp =
    page.accountsVersion.seq === seq && JSON.stringify(page.accounts) === JSON.stringify(list)
  return { gets, applied, caughtUp }
}

describe('补全的读取期间列表持续变化', () => {
  test('读取慢、列表每秒都在变：断档之后只读一次，读取期间推来的增量读完补上，回到增量合并', () => {
    for (const transfer of [200, 1500, 3000, 6000]) {
      const result = simulateResync(transfer, [10_000])
      const where = `传输 ${transfer}ms：${JSON.stringify(result)}`
      assert.equal(result.gets, 1, where)
      // 60 份变化里第 10 秒的没收到、第 11 秒的触发读取，其余（含读取期间推来、读完补上的）都按增量合并
      assert.ok(result.applied >= 57, where)
      assert.equal(result.caughtUp, true, where)
    }
  })

  test('读取期间又断档：读完交回的增量接不上，再读一次，之后回到增量合并', () => {
    for (const transfer of [200, 1500, 3000, 6000]) {
      const result = simulateResync(transfer, [10_000, 12_000])
      const where = `传输 ${transfer}ms：${JSON.stringify(result)}`
      assert.equal(result.gets, 2, where)
      assert.ok(result.applied >= 50, where)
      assert.equal(result.caughtUp, true, where)
    }
  })
})
