import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import process from 'node:process'
import { describe, test } from 'node:test'
import {
  accountTier,
  categoryCounts,
  categoryMatches,
  categoryTier,
  classifyGroup,
  dayNumber,
  familyRowCounts,
  familyStatuses,
  FAMILY_CATEGORIES,
  groupAlert,
  isFamilyCategory,
  isFresh,
  isPaid,
  parseDay,
  tierNotes,
  type FamilyStatus,
  type GroupTier,
  type RowMembership,
  type TierAccount,
} from './familyTier.ts'

// 家庭组按权益分类（设计第三节 3.1、第七节第 1 步）。邮箱都是 example.com 的虚构地址

let serial = 0
// acc 造一个账户行：默认启用、ready、已读到权益，号池按权益
const acc = (label: string, tier: string, extra: Partial<TierAccount> = {}): TierAccount => ({
  id: `${label}#${(serial += 1)}`,
  label,
  benefit_tier: tier,
  benefit_tier_known: true,
  pool: tier === 'Ultra' ? 'ultra' : tier === 'Pro' ? 'pro' : 'normal',
  enabled: true,
  state: 'ready',
  ...extra,
})
const index = (...list: TierAccount[]): Map<string, TierAccount[]> => {
  const map = new Map<string, TierAccount[]>()
  for (const account of list) map.set(account.label, [...(map.get(account.label) ?? []), account])
  return map
}
const P = 'p@example.com'
const M = (n: number) => `m${n}@example.com`
const today = new Date(2026, 11, 18)
const status = (info: GroupTier): FamilyStatus => ({ info })

describe('按主邮箱定档', () => {
  test('主邮箱有新鲜权益：整组按主邮箱（例 A）', () => {
    const by = index(acc(P, 'Ultra'), acc(M(1), 'Ultra'), acc(M(2), 'Ultra'))
    assert.deepEqual(classifyGroup({ primary: P, members: [M(1), M(2)] }, by), {
      tier: 'Ultra',
      basis: 'primary',
      fresh: true,
      primary: 'fresh',
      suspectDrop: null,
      differ: [],
      missing: 0,
      unknown: 0,
    })
  })

  test('主邮箱与成员不同时仍按主邮箱，悬停列出不同的成员（例 E）', () => {
    const by = index(acc(P, 'Pro'), acc(M(1), 'Pro'), acc(M(2), 'Pro'), acc(M(3), 'Ultra'))
    const r = classifyGroup({ primary: P, members: [M(1), M(2), M(3)] }, by)
    assert.equal(r.tier, 'Pro')
    assert.equal(r.basis, 'primary')
    assert.equal(r.suspectDrop, null)
    assert.deepEqual(r.differ, [{ email: M(3), tier: 'Ultra', fresh: true }])
  })

  test('busy、cooldown 也算新鲜', () => {
    for (const state of ['busy', 'cooldown']) {
      const by = index(acc(P, 'Ultra', { state }), acc(M(1), 'Free'))
      const r = classifyGroup({ primary: P, members: [M(1)] }, by)
      assert.equal(r.tier, 'Ultra', state)
      assert.equal(r.basis, 'primary', state)
      assert.equal(r.fresh, true, state)
    }
  })
})

describe('按成员多数推断', () => {
  test('主邮箱不在账户里：按新鲜成员多数（例 C），并列取高档', () => {
    const by = index(acc(M(1), 'Pro'), acc(M(2), 'Pro'), acc(M(3), 'Pro'), acc(M(4), 'Free'))
    const r = classifyGroup({ primary: P, members: [M(1), M(2), M(3), M(4)] }, by)
    assert.equal(r.tier, 'Pro')
    assert.equal(r.basis, 'members')
    assert.equal(r.fresh, true)
    assert.equal(r.primary, 'missing')
    assert.equal(r.missing, 1)
    assert.deepEqual(r.differ, [{ email: M(4), tier: 'Free', fresh: true }])
    const tie = classifyGroup({ primary: P, members: [M(1), M(4)] }, by)
    assert.equal(tie.tier, 'Pro')
    const tieTop = classifyGroup(
      { primary: P, members: [M(5), M(6)] },
      index(acc(M(5), 'Plus'), acc(M(6), 'Ultra')),
    )
    assert.equal(tieTop.tier, 'Ultra')
  })

  test('多数档低于最高档时取多数：2 个 Free 成员 + 1 个 Ultra 成员 → Free，不取最高档', () => {
    const by = index(acc(M(1), 'Free'), acc(M(2), 'Free'), acc(M(3), 'Ultra'))
    const r = classifyGroup({ primary: P, members: [M(1), M(2), M(3)] }, by)
    assert.equal(r.tier, 'Free')
    assert.equal(r.basis, 'members')
    assert.equal(r.fresh, true)
    assert.deepEqual(r.differ, [{ email: M(3), tier: 'Ultra', fresh: true }])
  })

  test('过时成员同样取多数：Pro、Pro、Ultra（都需要登录）→ Pro，结论不新鲜', () => {
    const by = index(
      acc(M(1), 'Pro', { state: 'auth_required' }),
      acc(M(2), 'Pro', { state: 'auth_required' }),
      acc(M(3), 'Ultra', { state: 'auth_required' }),
    )
    const r = classifyGroup({ primary: P, members: [M(1), M(2), M(3)] }, by)
    assert.equal(r.tier, 'Pro')
    assert.equal(r.basis, 'members')
    assert.equal(r.fresh, false)
    assert.deepEqual(r.differ, [{ email: M(3), tier: 'Ultra', fresh: false }])
  })

  test('主邮箱在列表里但没读到：按成员，primary 为 unknown', () => {
    const by = index(acc(P, 'Free', { benefit_tier_known: false }), acc(M(1), 'Ultra'))
    const r = classifyGroup({ primary: P, members: [M(1)] }, by)
    assert.equal(r.tier, 'Ultra')
    assert.equal(r.basis, 'members')
    assert.equal(r.primary, 'unknown')
    assert.equal(r.unknown, 1)
  })

  test('主邮箱停用（停在 Ultra），成员都已刷新成 Free → 按新鲜成员定 Free，主邮箱标过时（例 F）', () => {
    const by = index(
      acc(P, 'Ultra', { enabled: false, state: 'disabled' }),
      acc(M(1), 'Free'),
      acc(M(2), 'Free'),
      acc(M(3), 'Free'),
    )
    const r = classifyGroup({ primary: P, members: [M(1), M(2), M(3)] }, by)
    assert.equal(r.tier, 'Free')
    assert.equal(r.basis, 'members')
    assert.equal(r.fresh, true)
    assert.equal(r.primary, 'stale')
    assert.equal(r.suspectDrop, null)
    assert.deepEqual(r.differ, [{ email: P, tier: 'Ultra', fresh: false }])
    // 结论来自新鲜成员：过了日期、已是 Free 才出红色（第 2 步接线）
    assert.equal(groupAlert(r, '2026-12-10', today).level, 'red')
  })
})

describe('权益可能过时', () => {
  for (const [state, enabled] of [
    ['auth_required', true],
    ['unavailable', true],
    ['org_disabled', true],
    ['proxy_paused', true],
    ['disabled', false],
  ] as const) {
    test(`主邮箱与成员都是 ${state} → 结论不新鲜，过了日期只出“无法确认”、不出红色（例 G）`, () => {
      const by = index(acc(P, 'Free', { state, enabled }), acc(M(1), 'Free', { state, enabled }))
      const r = classifyGroup({ primary: P, members: [M(1)] }, by)
      assert.equal(r.tier, 'Free')
      assert.equal(r.basis, 'primary')
      assert.equal(r.fresh, false)
      assert.equal(r.primary, 'stale')
      const expired = groupAlert(r, '2026-12-10', today)
      assert.equal(expired.kind, 'expired_unsure')
      assert.notEqual(expired.level, 'red')
      assert.notEqual(groupAlert(r, '2027-01-15', today).level, 'red')
      assert.notEqual(groupAlert(r, '2026-12-20', today).level, 'red')
    })
  }

  test('启用但状态不在 ready、busy、cooldown，或状态 ready 但已停用：都不新鲜', () => {
    assert.equal(isFresh(acc(P, 'Ultra')), true)
    assert.equal(isFresh(acc(P, 'Ultra', { enabled: false })), false)
    assert.equal(isFresh(acc(P, 'Ultra', { state: 'auth_required' })), false)
    assert.equal(isFresh({ id: P, label: P, benefit_tier: 'Ultra', state: 'ready' }), false)
  })

  test('全组都不新鲜、主邮箱不在：按过时成员多数，basis 为 members', () => {
    const by = index(
      acc(M(1), 'Ultra', { state: 'auth_required' }),
      acc(M(2), 'Ultra', { state: 'unavailable' }),
      acc(M(3), 'Pro', { state: 'org_disabled' }),
    )
    const r = classifyGroup({ primary: P, members: [M(1), M(2), M(3)] }, by)
    assert.equal(r.tier, 'Ultra')
    assert.equal(r.basis, 'members')
    assert.equal(r.fresh, false)
    assert.equal(r.suspectDrop, null)
  })
})

describe('同一邮箱两行', () => {
  test('停用的旧 Ultra 行不盖过启用的新 Free 行', () => {
    const by = index(
      acc(P, 'Ultra', { enabled: false, state: 'disabled' }),
      acc(P, 'Free'),
      acc(M(1), 'Ultra'),
    )
    const r = classifyGroup({ primary: P, members: [M(1)] }, by)
    assert.equal(r.tier, 'Free')
    assert.equal(r.basis, 'primary')
    assert.equal(r.fresh, true)
    assert.equal(r.suspectDrop, 'Ultra')
  })

  test('两行都新鲜：取高档', () => {
    const by = index(acc(P, 'Pro'), acc(P, 'Ultra'))
    assert.equal(classifyGroup({ primary: P, members: [] }, by).tier, 'Ultra')
  })

  test('两行都过时：取高档，结论不新鲜', () => {
    const by = index(
      acc(P, 'Free', { state: 'auth_required' }),
      acc(P, 'Pro', { enabled: false, state: 'disabled' }),
    )
    const r = classifyGroup({ primary: P }, by)
    assert.equal(r.tier, 'Pro')
    assert.equal(r.fresh, false)
  })
})

describe('疑似刚掉档', () => {
  test('主邮箱 Free、新鲜成员多数 Ultra 时成立（例 B）', () => {
    const by = index(
      acc(P, 'Free'),
      acc(M(1), 'Ultra'),
      acc(M(2), 'Ultra'),
      acc(M(3), 'Ultra'),
      acc(M(4), 'Ultra'),
      acc(M(5), 'Free'),
    )
    const r = classifyGroup({ primary: P, members: [M(1), M(2), M(3), M(4), M(5)] }, by)
    assert.equal(r.tier, 'Free')
    assert.equal(r.basis, 'primary')
    assert.equal(r.suspectDrop, 'Ultra')
    assert.deepEqual(groupAlert(r, undefined, today), {
      kind: 'suspect_drop',
      level: 'yellow',
      days: null,
    })
  })

  test('主邮箱比成员多数低一档（Pro 对 Ultra）也成立', () => {
    const by = index(acc(P, 'Pro'), acc(M(1), 'Ultra'), acc(M(2), 'Ultra'))
    assert.equal(classifyGroup({ primary: P, members: [M(1), M(2)] }, by).suspectDrop, 'Ultra')
  })

  test('主邮箱高于成员、与成员一致、成员多数是 Free、成员都不新鲜：都不成立', () => {
    const higher = index(acc(P, 'Ultra'), acc(M(1), 'Pro'), acc(M(2), 'Free'))
    assert.equal(classifyGroup({ primary: P, members: [M(1), M(2)] }, higher).suspectDrop, null)
    // 成员过半数是付费档、但比主邮箱低（Ultra 主号，成员 Pro、Pro）
    const higherPaid = index(acc(P, 'Ultra'), acc(M(1), 'Pro'), acc(M(2), 'Pro'))
    assert.equal(classifyGroup({ primary: P, members: [M(1), M(2)] }, higherPaid).suspectDrop, null)
    const same = index(acc(P, 'Free'), acc(M(1), 'Free'), acc(M(2), 'Free'))
    assert.equal(classifyGroup({ primary: P, members: [M(1), M(2)] }, same).suspectDrop, null)
    const freeMajority = index(
      acc(P, 'Free'),
      acc(M(1), 'Free'),
      acc(M(2), 'Free'),
      acc(M(3), 'Ultra'),
    )
    assert.equal(
      classifyGroup({ primary: P, members: [M(1), M(2), M(3)] }, freeMajority).suspectDrop,
      null,
    )
    const staleMembers = index(acc(P, 'Free'), acc(M(1), 'Ultra', { state: 'auth_required' }))
    assert.equal(classifyGroup({ primary: P, members: [M(1)] }, staleMembers).suspectDrop, null)
  })

  test('成员各档一样多（没有过半数的一档）时不成立：Free、Pro 各一人；Free、Pro、Ultra 各一人', () => {
    const half = index(acc(P, 'Free'), acc(M(1), 'Free'), acc(M(2), 'Pro'))
    const r = classifyGroup({ primary: P, members: [M(1), M(2)] }, half)
    assert.equal(r.tier, 'Free')
    assert.equal(r.suspectDrop, null)
    assert.equal(groupAlert(r, undefined, today).kind, 'none')
    const threeWay = index(acc(P, 'Free'), acc(M(1), 'Free'), acc(M(2), 'Pro'), acc(M(3), 'Ultra'))
    assert.equal(
      classifyGroup({ primary: P, members: [M(1), M(2), M(3)] }, threeWay).suspectDrop,
      null,
    )
    // 并列但都是付费档（Pro、Ultra 各一人）也不成立：说不出“多数成员还是哪一档”
    const paidTie = index(acc(P, 'Free'), acc(M(1), 'Pro'), acc(M(2), 'Ultra'))
    assert.equal(classifyGroup({ primary: P, members: [M(1), M(2)] }, paidTie).suspectDrop, null)
    // 过半数才成立：4 人里 3 个 Ultra
    const most = index(
      acc(P, 'Free'),
      acc(M(1), 'Ultra'),
      acc(M(2), 'Ultra'),
      acc(M(3), 'Ultra'),
      acc(M(4), 'Free'),
    )
    assert.equal(
      classifyGroup({ primary: P, members: [M(1), M(2), M(3), M(4)] }, most).suspectDrop,
      'Ultra',
    )
  })

  test('主邮箱不新鲜时不判疑似掉档（按成员定档）', () => {
    const by = index(
      acc(P, 'Free', { state: 'auth_required' }),
      acc(M(1), 'Ultra'),
      acc(M(2), 'Ultra'),
    )
    const r = classifyGroup({ primary: P, members: [M(1), M(2)] }, by)
    assert.equal(r.tier, 'Ultra')
    assert.equal(r.basis, 'members')
    assert.equal(r.primary, 'stale')
    assert.equal(r.suspectDrop, null)
  })
})

describe('未知、Plus、号池', () => {
  test('全组都读不到 → unknown，不按 Free 算、不计入 Free 那一类（例 D）', () => {
    const by = index(
      acc(P, 'Free', { benefit_tier_known: false }),
      acc(M(1), 'Free', { benefit_tier_known: false }),
    )
    const r = classifyGroup({ primary: P, members: [M(1), M(2)] }, by)
    assert.equal(r.tier, 'unknown')
    assert.equal(r.basis, 'none')
    assert.equal(r.fresh, false)
    assert.equal(r.primary, 'unknown')
    assert.equal(r.unknown, 2)
    assert.equal(r.missing, 1)
    assert.deepEqual(r.differ, [])
    assert.equal(categoryMatches('tier:Free', status(r)), false)
    assert.equal(categoryMatches('tier:unknown', status(r)), true)
    assert.equal(groupAlert(r, '2026-12-10', today).kind, 'expired_unsure')
    assert.equal(groupAlert(r, undefined, today).kind, 'none')
  })

  test('全组都不在账户列表 → unknown', () => {
    const r = classifyGroup({ primary: P, members: [M(1)] }, new Map())
    assert.equal(r.tier, 'unknown')
    assert.equal(r.primary, 'missing')
    assert.equal(r.missing, 2)
  })

  test('Plus 单独一类，算付费档', () => {
    const by = index(acc(P, 'Plus'), acc(M(1), 'Plus'))
    const r = classifyGroup({ primary: P, members: [M(1)] }, by)
    assert.equal(r.tier, 'Plus')
    assert.equal(isPaid('Plus'), true)
    assert.equal(isPaid('Free'), false)
    assert.equal(isPaid('unknown'), false)
    assert.equal(categoryMatches('tier:Plus', status(r)), true)
    assert.equal(categoryMatches('tier:Pro', status(r)), false)
    assert.equal(groupAlert(r, undefined, today).kind, 'unset_paid')
    assert.equal(groupAlert(r, '2026-12-10', today).kind, 'expired_paid')
  })

  test('ULTRA_INCLUDE_PRO 下并入 Ultra 号池的 Pro 号仍算 Pro；已入池、还没有目录指纹的号不算未知', () => {
    const by = index(acc(P, 'Pro', { pool: 'ultra' }))
    assert.equal(classifyGroup({ primary: P, members: [] }, by).tier, 'Pro')
    assert.equal(
      accountTier(acc(P, 'Ultra', { benefit_tier_known: false, pool: 'ultra' })),
      'Ultra',
    )
    assert.equal(accountTier(acc(P, 'Pro', { benefit_tier_known: false, pool: 'pro' })), 'Pro')
    assert.equal(
      accountTier(acc(P, 'Free', { benefit_tier_known: false, pool: 'normal' })),
      'unknown',
    )
    assert.equal(accountTier(acc(P, '')), 'Free')
  })
})

describe('标签小字与不显示分类', () => {
  test('tierNotes：例 F 按成员推断 + 主邮箱权益可能过时；例 G 权益可能过时；例 A、未知不加', () => {
    const exampleF = classifyGroup(
      { primary: P, members: [M(1), M(2)] },
      index(
        acc(P, 'Ultra', { enabled: false, state: 'disabled' }),
        acc(M(1), 'Free'),
        acc(M(2), 'Free'),
      ),
    )
    assert.deepEqual(tierNotes(exampleF), ['byMembers', 'primaryStale'])
    const exampleG = classifyGroup(
      { primary: P, members: [M(1)] },
      index(
        acc(P, 'Free', { state: 'auth_required' }),
        acc(M(1), 'Free', { state: 'auth_required' }),
      ),
    )
    assert.deepEqual(tierNotes(exampleG), ['stale'])
    const staleMembers = classifyGroup(
      { primary: P, members: [M(1)] },
      index(acc(M(1), 'Pro', { state: 'unavailable' })),
    )
    assert.deepEqual(tierNotes(staleMembers), ['byMembers', 'stale'])
    const missingPrimary = classifyGroup({ primary: P, members: [M(1)] }, index(acc(M(1), 'Pro')))
    assert.deepEqual(tierNotes(missingPrimary), ['byMembers'])
    const exampleA = classifyGroup(
      { primary: P, members: [M(1)] },
      index(acc(P, 'Ultra'), acc(M(1), 'Ultra')),
    )
    assert.deepEqual(tierNotes(exampleA), [])
    const unknown = classifyGroup(
      { primary: P, members: [M(1)] },
      index(acc(P, 'Free', { benefit_tier_known: false, state: 'auth_required' })),
    )
    assert.equal(unknown.tier, 'unknown')
    assert.deepEqual(tierNotes(unknown), [])
  })

  test('familyStatuses：账户列表未就绪或家庭组文件出错时为空表，空表下任何一类都不匹配', () => {
    const groups = [
      { id: 'g1', primary: P, members: [M(1)] },
      { id: 'g2', primary: 'q@example.com', members: [] },
    ]
    const by = index(acc(P, 'Ultra'), acc(M(1), 'Ultra'))
    const ok = familyStatuses(groups, by, true, false)
    assert.deepEqual([...ok.keys()], ['g1', 'g2'])
    assert.equal(ok.get('g1')?.info.tier, 'Ultra')
    assert.equal(ok.get('g2')?.info.tier, 'unknown')
    for (const [ready, failed] of [
      [false, false],
      [true, true],
      [false, true],
    ] as const) {
      const empty = familyStatuses(groups, by, ready, failed)
      assert.equal(empty.size, 0, `ready=${ready} familiesFailed=${failed}`)
      for (const category of FAMILY_CATEGORIES)
        for (const id of ['g1', 'g2'])
          assert.equal(categoryMatches(category, empty.get(id)), false, `${category} ${id}`)
      const counts = categoryCounts(['g1', 'g2'], new Map([['g1', 2]]), empty)
      for (const entry of counts.values()) assert.deepEqual(entry, { groups: 0, rows: 0, empty: 0 })
    }
  })
})

describe('计数与筛选', () => {
  const fresh = (tier: GroupTier['tier']): GroupTier => ({
    tier,
    basis: 'primary',
    fresh: true,
    primary: 'fresh',
    suspectDrop: null,
    differ: [],
    missing: 0,
    unknown: 0,
  })

  test('categoryCounts：组数 · 账户行数，没有账户行的组只计组数；没有分类的组不计入任何一类', () => {
    const statuses = new Map<string, FamilyStatus>([
      ['a', status(fresh('Ultra'))],
      ['b', status(fresh('Ultra'))],
      ['c', status(fresh('Free'))],
      ['d', status(fresh('unknown'))],
    ])
    const counts = categoryCounts(
      ['a', 'b', 'c', 'd', 'e'],
      new Map([
        ['a', 6],
        ['c', 3],
        ['e', 4],
      ]),
      statuses,
    )
    assert.deepEqual(counts.get('tier:Ultra'), { groups: 2, rows: 6, empty: 1 })
    assert.deepEqual(counts.get('tier:Free'), { groups: 1, rows: 3, empty: 0 })
    assert.deepEqual(counts.get('tier:unknown'), { groups: 1, rows: 0, empty: 1 })
    assert.deepEqual(counts.get('tier:Pro'), { groups: 0, rows: 0, empty: 0 })
    assert.deepEqual([...counts.keys()], FAMILY_CATEGORIES)
    // e 没有分类（例如账户列表还没载入）：不算 unknown
    let total = 0
    for (const entry of counts.values()) total += entry.groups
    assert.equal(total, 4)
    assert.equal(categoryMatches('tier:Free', undefined), false)
    assert.equal(categoryMatches('tier:unknown', undefined), false)
  })

  test('isFamilyCategory、categoryTier 只认 tier:*，不把组编号与原有选项当分类', () => {
    for (const category of FAMILY_CATEGORIES) {
      assert.equal(isFamilyCategory(category), true)
      assert.equal(`tier:${categoryTier(category)}`, category)
    }
    for (const value of [
      'all',
      'grouped',
      'in',
      'primary',
      'member',
      'none',
      'group:tier:Ultra',
      'tier:',
      'tier:ultra',
    ])
      assert.equal(isFamilyCategory(value), false, value)
  })

  test('原有 6 项计数不变：全部、按家庭组显示、仅家庭组账户、仅主邮箱、仅子成员、非家庭组；各类账户行数之和等于仅家庭组账户', () => {
    const g1 = { id: 'g1' }
    const g2 = { id: 'g2' }
    const rows: (RowMembership | undefined)[] = [
      { role: 'primary', group: g1 },
      { role: 'member', group: g1 },
      { role: 'member', group: g1 },
      // 同一邮箱两行（两个目录）各计一行
      { role: 'member', group: g1 },
      { role: 'primary', group: g2 },
      undefined,
      undefined,
    ]
    const { result, groups } = familyRowCounts(rows)
    assert.deepEqual(result, { all: 7, in: 5, primary: 2, member: 3, none: 2 })
    assert.deepEqual(
      [...groups],
      [
        ['g1', 4],
        ['g2', 1],
      ],
    )
    // 小块的账户行数与“仅家庭组账户”同口径：每组都有分类时各类之和等于 in
    const statuses = new Map<string, FamilyStatus>([
      ['g1', status(fresh('Ultra'))],
      ['g2', status(fresh('Pro'))],
      ['g3', status(fresh('Pro'))],
    ])
    const counts = categoryCounts(['g1', 'g2', 'g3'], groups, statuses)
    let sum = 0
    for (const entry of counts.values()) sum += entry.rows
    assert.equal(sum, result.in)
    assert.deepEqual(counts.get('tier:Pro'), { groups: 2, rows: 1, empty: 1 })
    assert.deepEqual(familyRowCounts([]), {
      result: { all: 0, in: 0, primary: 0, member: 0, none: 0 },
      groups: new Map(),
    })
  })
})

describe('与时区无关', () => {
  // 本组在四个时区下各跑一遍（运行时改 TZ 立即生效；node --test 每个测试文件一个进程，改完即还原，不影响别的用例）。
  // 门禁机器默认是 UTC，只在 UTC 下跑抓不到“本地日期误用 UTC 取值”这类回退。offset 为 2026-12-18 的 getTimezoneOffset，
  // 先核对它，免得 TZ 没生效时这组空跑
  const ZONES = [
    ['UTC', 0],
    ['Asia/Shanghai', -480],
    ['America/Los_Angeles', 480],
    ['Pacific/Kiritimati', -840],
  ] as const
  const inZone = (zone: string, offset: number, run: () => void) => {
    const saved = process.env.TZ
    process.env.TZ = zone
    try {
      assert.equal(new Date(2026, 11, 18).getTimezoneOffset(), offset, `TZ=${zone} 没有生效`)
      run()
    } finally {
      if (saved === undefined) delete process.env.TZ
      else process.env.TZ = saved
    }
  }

  for (const [zone, offset] of ZONES) {
    test(`${zone}：本地日期的天序号与 YYYY-MM-DD 一致，零点与 23:59 同一天`, () => {
      inZone(zone, offset, () => {
        assert.equal(dayNumber(new Date(2026, 11, 18, 0, 0)), parseDay('2026-12-18'))
        assert.equal(dayNumber(new Date(2026, 11, 18, 23, 59)), parseDay('2026-12-18'))
        assert.equal(
          dayNumber(new Date(2027, 2, 28, 12, 0)) - dayNumber(new Date(2027, 2, 27, 12, 0)),
          1,
        )
      })
    })

    test(`${zone}：过了日期的判断按本地日期`, () => {
      inZone(zone, offset, () => {
        const stale = classifyGroup(
          { primary: P },
          index(acc(P, 'Ultra', { state: 'auth_required' })),
        )
        assert.equal(
          groupAlert(stale, '2026-12-17', new Date(2026, 11, 18, 0, 30)).kind,
          'expired_unsure',
        )
        assert.equal(groupAlert(stale, '2026-12-18', new Date(2026, 11, 18, 23, 30)).kind, 'soon')
      })
    })
  }
})

describe('接线（vault.ts 与账户页加载了 vue，node 测试载入不了，这里核对源码）', () => {
  const source = (path: string) => readFileSync(new URL(path, import.meta.url), 'utf8')
  const body = (text: string, head: string) => {
    const start = text.indexOf(head)
    assert.ok(start >= 0, `找不到 ${head}`)
    return text.slice(start, text.indexOf('\n}\n', start))
  }

  test('familyFilterMatches 先认按权益筛选，再进 switch（default 分支把不认识的取值都当组编号）', () => {
    const fn = body(source('./vault.ts'), 'export function familyFilterMatches(')
    const category = fn.indexOf('if (isFamilyCategory(filter))')
    assert.ok(category >= 0, '没有转调 isFamilyCategory')
    assert.ok(
      fn.includes('categoryMatches(filter, statuses?.get(membership.group.id))'),
      '没有转调 categoryMatches',
    )
    assert.ok(category < fn.indexOf('switch (filter)'), '按权益筛选的分支要在 switch 之前')
  })

  test('useFamilyStatus 转调 familyStatuses 并带上家庭组文件出错；familyTierNotes 转调 tierNotes', () => {
    const vault = source('./vault.ts')
    const use = body(vault, 'export function useFamilyStatus(')
    assert.ok(use.includes('familyStatuses('), 'useFamilyStatus 没有转调 familyStatuses')
    assert.ok(use.includes('ready(),'), 'useFamilyStatus 没有把 ready 传给 familyStatuses')
    assert.ok(
      use.includes("data.errors.some((entry) => entry.file === 'families')"),
      'useFamilyStatus 没有把家庭组文件出错传给 familyStatuses',
    )
    const notes = body(vault, 'export function familyTierNotes(')
    assert.ok(notes.includes('tierNotes(info)'), 'familyTierNotes 没有转调 tierNotes')
  })

  test('各页传给 useFamilyStatus 的“账户列表已知”：账户页含载入中、载入失败且没有账户、家庭组文件出错；资料页与卡片含载入中', () => {
    const call = (text: string) => {
      const start = text.indexOf('useFamilyStatus(\n')
      assert.ok(start >= 0, '找不到 useFamilyStatus 调用')
      return text.slice(start, text.indexOf('\n)\n', start))
    }
    const panel = call(source('./components/AccountsPanel.vue'))
    for (const part of [
      '!props.loading',
      "!(props.error !== '' && props.accounts.length === 0)",
      '!familiesFailed.value',
    ])
      assert.ok(panel.includes(part), `账户页的 ready 缺少 ${part}`)
    for (const file of ['./components/vault/ProfileList.vue', './components/vault/FamilyCards.vue'])
      assert.ok(
        call(source(file)).includes('!props.accountsLoading'),
        `${file} 的 ready 缺少载入中`,
      )
  })

  test('账户页原有 6 项计数走 familyRowCounts，筛选把分类传给 familyFilterMatches', () => {
    const panel = source('./components/AccountsPanel.vue')
    assert.ok(
      panel.includes(
        'familyRowCounts(props.accounts.map((account) => decorations.value.get(account.id)?.membership))',
      ),
      '家庭组下拉的计数没有走 familyRowCounts',
    )
    assert.ok(
      panel.includes(
        'familyFilterMatches(familyFilter.value, decoration?.membership, familyStatus.value)',
      ),
      '账户页筛选没有把分类传给 familyFilterMatches',
    )
  })
})
