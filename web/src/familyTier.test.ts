import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import process from 'node:process'
import { describe, test } from 'node:test'
import {
  accountTier,
  addMonths,
  attentionSummary,
  bannerDismissKey,
  bannerVisible,
  categoryCounts,
  categoryMatches,
  categoryTier,
  classifyGroup,
  compareByExpiry,
  dayNumber,
  expiryBadgeKind,
  expiryHelpNote,
  expiryInputState,
  expirySortKey,
  familyRowCounts,
  familyStatus,
  familyStatuses,
  FAMILY_CATEGORIES,
  FAMILY_EXPIRY_CATEGORIES,
  FAMILY_EXPIRY_SOON_DAYS,
  FAMILY_TIER_CATEGORIES,
  formatDay,
  groupAlert,
  isExpiryCategory,
  isFamilyCategory,
  isFresh,
  isPaid,
  isTierCategory,
  needsAttention,
  parseDay,
  renewOptions,
  renewRebase,
  shortDay,
  tierNotes,
  todayText,
  unsetPaid,
  type FamilyStatus,
  type GroupAlert,
  type GroupTier,
  type RowMembership,
  type TierAccount,
} from './familyTier.ts'

// 家庭组按权益分类（设计第三节 3.1；用户拍板只按主邮箱定档，第十三节问题 1 选 B）与到期提醒（第四节 4.2、第七节第 2 步）。
// 邮箱都是 example.com 的虚构地址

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
const status = (info: GroupTier, expiresOn?: string): FamilyStatus =>
  familyStatus(info, expiresOn, today)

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

describe('只按主邮箱定档：主邮箱不在池里或读不到为未知，不按成员推断', () => {
  // 第 1 步曾按新鲜成员多数推断；用户拍板改为只按主邮箱（设计第十三节问题 1 选 B），这些用例原来断言“按成员推断”，现在断言“未知”
  const expectUnknown = (r: GroupTier, primary: GroupTier['primary']) => {
    assert.equal(r.tier, 'unknown')
    assert.equal(r.basis, 'none')
    assert.equal(r.fresh, false)
    assert.equal(r.primary, primary)
    assert.equal(r.suspectDrop, null)
    assert.deepEqual(r.differ, [])
    assert.deepEqual(tierNotes(r), [])
    for (const tier of ['Ultra', 'Pro', 'Plus', 'Free'] as const)
      assert.equal(categoryMatches(`tier:${tier}`, status(r)), false, tier)
    assert.equal(categoryMatches('tier:unknown', status(r)), true)
  }

  test('主邮箱不在账户里、成员 3 Pro 1 Free（例 C）→ 未知，不按成员多数算 Pro', () => {
    const by = index(acc(M(1), 'Pro'), acc(M(2), 'Pro'), acc(M(3), 'Pro'), acc(M(4), 'Free'))
    const r = classifyGroup({ primary: P, members: [M(1), M(2), M(3), M(4)] }, by)
    expectUnknown(r, 'missing')
    assert.equal(r.missing, 1)
    // 成员全是同一付费档也一样：主邮箱不在就是未知
    const same = classifyGroup(
      { primary: P, members: [M(5), M(6)] },
      index(acc(M(5), 'Ultra'), acc(M(6), 'Ultra')),
    )
    expectUnknown(same, 'missing')
  })

  test('主邮箱不在账户里、成员 2 Free 1 Ultra → 未知；成员都过时（Pro、Pro、Ultra）→ 未知', () => {
    expectUnknown(
      classifyGroup(
        { primary: P, members: [M(1), M(2), M(3)] },
        index(acc(M(1), 'Free'), acc(M(2), 'Free'), acc(M(3), 'Ultra')),
      ),
      'missing',
    )
    expectUnknown(
      classifyGroup(
        { primary: P, members: [M(1), M(2), M(3)] },
        index(
          acc(M(1), 'Pro', { state: 'auth_required' }),
          acc(M(2), 'Pro', { state: 'auth_required' }),
          acc(M(3), 'Ultra', { state: 'auth_required' }),
        ),
      ),
      'missing',
    )
  })

  test('主邮箱在列表里但没读到、成员是 Ultra → 未知，primary 为 unknown', () => {
    const by = index(acc(P, 'Free', { benefit_tier_known: false }), acc(M(1), 'Ultra'))
    const r = classifyGroup({ primary: P, members: [M(1)] }, by)
    expectUnknown(r, 'unknown')
    assert.equal(r.unknown, 1)
  })

  test('主邮箱停用、停在 Ultra，成员都已刷新成 Free（例 F）→ 用主邮箱的旧值 Ultra、标权益可能过时，不按成员定 Free', () => {
    const by = index(
      acc(P, 'Ultra', { enabled: false, state: 'disabled' }),
      acc(M(1), 'Free'),
      acc(M(2), 'Free'),
      acc(M(3), 'Free'),
    )
    const r = classifyGroup({ primary: P, members: [M(1), M(2), M(3)] }, by)
    assert.equal(r.tier, 'Ultra')
    assert.equal(r.basis, 'primary')
    assert.equal(r.fresh, false)
    assert.equal(r.primary, 'stale')
    assert.equal(r.suspectDrop, null)
    assert.deepEqual(tierNotes(r), ['stale'])
    // 成员不一致仍在悬停里列出
    assert.deepEqual(r.differ, [
      { email: M(1), tier: 'Free', fresh: true },
      { email: M(2), tier: 'Free', fresh: true },
      { email: M(3), tier: 'Free', fresh: true },
    ])
    // 结论不新鲜：过了日期只出黄色“无法确认”，不出红色
    const expired = groupAlert(r, '2026-12-10', today)
    assert.equal(expired.kind, 'expired_unsure')
    assert.equal(expired.level, 'yellow')
    assert.equal(groupAlert(r, '2027-01-15', today).kind, 'ok')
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

  test('全组都不新鲜、主邮箱不在 → 未知（不按过时成员多数）', () => {
    const by = index(
      acc(M(1), 'Ultra', { state: 'auth_required' }),
      acc(M(2), 'Ultra', { state: 'unavailable' }),
      acc(M(3), 'Pro', { state: 'org_disabled' }),
    )
    const r = classifyGroup({ primary: P, members: [M(1), M(2), M(3)] }, by)
    assert.equal(r.tier, 'unknown')
    assert.equal(r.basis, 'none')
    assert.equal(r.fresh, false)
    assert.equal(r.suspectDrop, null)
  })

  test('主邮箱只有旧值、成员都新鲜：仍用主邮箱的旧值，不看成员', () => {
    const by = index(
      acc(P, 'Pro', { state: 'proxy_paused' }),
      acc(M(1), 'Ultra'),
      acc(M(2), 'Ultra'),
    )
    const r = classifyGroup({ primary: P, members: [M(1), M(2)] }, by)
    assert.equal(r.tier, 'Pro')
    assert.equal(r.basis, 'primary')
    assert.equal(r.fresh, false)
    assert.equal(r.primary, 'stale')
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

  test('主邮箱不新鲜时不判疑似掉档：用主邮箱的旧值定档（不按成员）', () => {
    const by = index(
      acc(P, 'Free', { state: 'auth_required' }),
      acc(M(1), 'Ultra'),
      acc(M(2), 'Ultra'),
    )
    const r = classifyGroup({ primary: P, members: [M(1), M(2)] }, by)
    assert.equal(r.tier, 'Free')
    assert.equal(r.basis, 'primary')
    assert.equal(r.fresh, false)
    assert.equal(r.primary, 'stale')
    assert.equal(r.suspectDrop, null)
    // 不新鲜的 Free：没过期不出红色，过期只出“无法确认”
    assert.equal(groupAlert(r, '2027-01-15', today).level, 'gray')
    assert.equal(groupAlert(r, '2026-12-17', today).kind, 'expired_unsure')
  })

  test('疑似刚掉档不影响定档：仍按主邮箱 Free，并计入要处理', () => {
    const by = index(acc(P, 'Free'), acc(M(1), 'Ultra'), acc(M(2), 'Ultra'))
    const r = classifyGroup({ primary: P, members: [M(1), M(2)] }, by)
    assert.equal(r.tier, 'Free')
    assert.equal(r.suspectDrop, 'Ultra')
    assert.equal(categoryMatches('tier:Free', status(r)), true)
    assert.equal(categoryMatches('tier:Ultra', status(r)), false)
    assert.equal(categoryMatches('expiry:attention', status(r)), true)
    // 填了日期：新鲜的 Free 在到期前就是红色“未到期但已是 Free”（掉档优先于疑似刚掉档）
    assert.equal(groupAlert(r, '2027-06-01', today).kind, 'dropped_early')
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
  test('tierNotes：主邮箱只有旧值（例 F、例 G）加“权益可能过时”；新鲜（例 A）、未知不加', () => {
    const exampleF = classifyGroup(
      { primary: P, members: [M(1), M(2)] },
      index(
        acc(P, 'Ultra', { enabled: false, state: 'disabled' }),
        acc(M(1), 'Free'),
        acc(M(2), 'Free'),
      ),
    )
    assert.deepEqual(tierNotes(exampleF), ['stale'])
    const exampleG = classifyGroup(
      { primary: P, members: [M(1)] },
      index(
        acc(P, 'Free', { state: 'auth_required' }),
        acc(M(1), 'Free', { state: 'auth_required' }),
      ),
    )
    assert.deepEqual(tierNotes(exampleG), ['stale'])
    const missingPrimary = classifyGroup({ primary: P, members: [M(1)] }, index(acc(M(1), 'Pro')))
    assert.deepEqual(tierNotes(missingPrimary), [])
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
    const ok = familyStatuses(
      [{ ...groups[0]!, expires_on: '2026-12-20' }, groups[1]!],
      by,
      true,
      false,
      today,
    )
    assert.deepEqual([...ok.keys()], ['g1', 'g2'])
    assert.equal(ok.get('g1')?.info.tier, 'Ultra')
    assert.deepEqual(ok.get('g1')?.alert, { kind: 'soon', level: 'yellow', days: 2 })
    assert.equal(ok.get('g2')?.info.tier, 'unknown')
    assert.deepEqual(ok.get('g2')?.alert, { kind: 'none', level: 'none', days: null })
    for (const [ready, failed] of [
      [false, false],
      [true, true],
      [false, true],
    ] as const) {
      const empty = familyStatuses(groups, by, ready, failed, today)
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
    for (const category of FAMILY_TIER_CATEGORIES) total += counts.get(category)!.groups
    assert.equal(total, 4)
    assert.equal(categoryMatches('tier:Free', undefined), false)
    assert.equal(categoryMatches('tier:unknown', undefined), false)
  })

  test('isFamilyCategory 认 tier:* 与 expiry:*，categoryTier 只用于 tier:*；不把组编号与原有选项当分类', () => {
    for (const category of FAMILY_TIER_CATEGORIES) {
      assert.equal(isFamilyCategory(category), true)
      assert.equal(isTierCategory(category), true)
      assert.equal(isExpiryCategory(category), false)
      assert.equal(`tier:${categoryTier(category)}`, category)
    }
    assert.deepEqual(FAMILY_EXPIRY_CATEGORIES, ['expiry:attention', 'expiry:unset'])
    for (const category of FAMILY_EXPIRY_CATEGORIES) {
      assert.equal(isFamilyCategory(category), true)
      assert.equal(isExpiryCategory(category), true)
      assert.equal(isTierCategory(category), false)
    }
    assert.deepEqual(FAMILY_CATEGORIES, [...FAMILY_TIER_CATEGORIES, ...FAMILY_EXPIRY_CATEGORIES])
    for (const value of [
      'all',
      'grouped',
      'in',
      'primary',
      'member',
      'none',
      'group:tier:Ultra',
      'group:expiry:attention',
      'tier:',
      'tier:ultra',
      'expiry:',
      'expiry:due',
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
    for (const category of FAMILY_TIER_CATEGORIES) sum += counts.get(category)!.rows
    assert.equal(sum, result.in)
    assert.deepEqual(counts.get('tier:Pro'), { groups: 2, rows: 1, empty: 1 })
    assert.deepEqual(familyRowCounts([]), {
      result: { all: 0, in: 0, primary: 0, member: 0, none: 0 },
      groups: new Map(),
    })
  })
})

describe('到期状态（groupAlert，设计 4.2 状态表）', () => {
  const info = (
    tier: GroupTier['tier'],
    fresh = true,
    suspectDrop: GroupTier['suspectDrop'] = null,
  ): GroupTier => ({
    tier,
    basis: tier === 'unknown' ? 'none' : 'primary',
    fresh: tier === 'unknown' ? false : fresh,
    primary: tier === 'unknown' ? 'missing' : fresh ? 'fresh' : 'stale',
    suspectDrop,
    differ: [],
    missing: 0,
    unknown: 0,
  })
  // 今天 2026-12-18：当天、第 7 天、第 8 天、昨天
  const TODAY = '2026-12-18'
  const DAY7 = '2026-12-25'
  const DAY8 = '2026-12-26'
  const YESTERDAY = '2026-12-17'

  test('剩 8 天以上灰、0～7 天黄（当天写今天到期）、过期仍付费黄、付费未填淡灰', () => {
    const cases: [
      GroupTier,
      string | undefined,
      GroupAlert['kind'],
      GroupAlert['level'],
      number | null,
    ][] = [
      [info('Ultra'), DAY8, 'ok', 'gray', 8],
      [info('Ultra'), '2027-01-15', 'ok', 'gray', 28],
      [info('Ultra'), DAY7, 'soon', 'yellow', 7],
      [info('Ultra'), TODAY, 'soon', 'yellow', 0],
      [info('Ultra'), YESTERDAY, 'expired_paid', 'yellow', -1],
      [info('Pro'), YESTERDAY, 'expired_paid', 'yellow', -1],
      [info('Plus'), YESTERDAY, 'expired_paid', 'yellow', -1],
      [info('Ultra'), undefined, 'unset_paid', 'gray', null],
      [info('Ultra'), '', 'unset_paid', 'gray', null],
      [info('Pro'), undefined, 'unset_paid', 'gray', null],
      [info('Plus'), undefined, 'unset_paid', 'gray', null],
      // 不合法的日期按没填处理
      [info('Ultra'), '2027-02-30', 'unset_paid', 'gray', null],
    ]
    for (const [group, date, kind, level, days] of cases)
      assert.deepEqual(
        groupAlert(group, date, today),
        { kind, level, days },
        `${group.tier} ${date}`,
      )
    assert.equal(FAMILY_EXPIRY_SOON_DAYS, 7)
  })

  test('红色只给新鲜数据确认的掉档：过期已掉档、未到期已掉档（当天也算未到期）', () => {
    const free = info('Free')
    assert.deepEqual(groupAlert(free, YESTERDAY, today), {
      kind: 'expired_dropped',
      level: 'red',
      days: -1,
    })
    assert.deepEqual(groupAlert(free, TODAY, today), {
      kind: 'dropped_early',
      level: 'red',
      days: 0,
    })
    assert.deepEqual(groupAlert(free, DAY7, today), {
      kind: 'dropped_early',
      level: 'red',
      days: 7,
    })
    assert.deepEqual(groupAlert(free, DAY8, today), {
      kind: 'dropped_early',
      level: 'red',
      days: 8,
    })
    // Free 组没填日期：不提醒
    assert.deepEqual(groupAlert(free, undefined, today), {
      kind: 'none',
      level: 'none',
      days: null,
    })
  })

  test('权益过时或未知：过了日期只出黄色“无法确认”，没到期照常灰色，任何日期都不出红色', () => {
    for (const group of [
      info('Free', false),
      info('Ultra', false),
      info('Pro', false),
      info('unknown'),
    ]) {
      assert.deepEqual(
        groupAlert(group, YESTERDAY, today),
        { kind: 'expired_unsure', level: 'yellow', days: -1 },
        group.tier,
      )
      assert.equal(groupAlert(group, DAY8, today).kind, 'ok', group.tier)
      assert.equal(groupAlert(group, DAY7, today).kind, 'soon', group.tier)
      for (let offset = -40; offset <= 40; offset += 1) {
        const date = formatDay(dayNumber(today) + offset)
        assert.notEqual(groupAlert(group, date, today).level, 'red', `${group.tier} ${date}`)
      }
    }
    // 过时的付费档没填日期仍算“付费未填”；未知没填不提醒
    assert.equal(groupAlert(info('Ultra', false), undefined, today).kind, 'unset_paid')
    assert.equal(groupAlert(info('unknown'), undefined, today).kind, 'none')
  })

  test('疑似刚掉档（黄）：没填日期、远未到期时都算；快到期、过期按到期日', () => {
    const suspect = info('Pro', true, 'Ultra')
    assert.deepEqual(groupAlert(suspect, undefined, today), {
      kind: 'suspect_drop',
      level: 'yellow',
      days: null,
    })
    assert.deepEqual(groupAlert(suspect, DAY8, today), {
      kind: 'suspect_drop',
      level: 'yellow',
      days: 8,
    })
    assert.equal(groupAlert(suspect, DAY7, today).kind, 'soon')
    assert.equal(groupAlert(suspect, YESTERDAY, today).kind, 'expired_paid')
  })

  test('needsAttention：要处理 = 红 + 黄', () => {
    assert.equal(needsAttention(undefined), false)
    assert.equal(needsAttention({ kind: 'expired_dropped', level: 'red', days: -1 }), true)
    assert.equal(needsAttention({ kind: 'soon', level: 'yellow', days: 3 }), true)
    assert.equal(needsAttention({ kind: 'ok', level: 'gray', days: 30 }), false)
    assert.equal(needsAttention(groupAlert(info('Ultra'), undefined, today)), false)
    assert.equal(needsAttention({ kind: 'none', level: 'none', days: null }), false)
  })

  test('unsetPaid：付费档（含过时旧值）没填或日期不合法；疑似刚掉档的付费组没填日期也算，非付费与未知不算', () => {
    for (const tier of ['Ultra', 'Pro', 'Plus'] as const) {
      assert.equal(unsetPaid(info(tier), undefined), true, tier)
      assert.equal(unsetPaid(info(tier), ''), true, tier)
      assert.equal(unsetPaid(info(tier), '2027-02-30'), true, tier)
      assert.equal(unsetPaid(info(tier, false), undefined), true, `${tier} 过时`)
      assert.equal(unsetPaid(info(tier), DAY8), false, tier)
    }
    assert.equal(unsetPaid(info('Free'), undefined), false)
    assert.equal(unsetPaid(info('unknown'), undefined), false)
    // 疑似刚掉档：主邮箱 Pro、成员多数 Ultra，没填日期 → kind 为 suspect_drop，同时算未填
    const suspect = familyStatus(info('Pro', true, 'Ultra'), undefined, today)
    assert.equal(suspect.alert.kind, 'suspect_drop')
    assert.equal(suspect.unsetPaid, true)
    assert.equal(familyStatus(info('Pro', true, 'Ultra'), DAY8, today).unsetPaid, false)
    // 主邮箱已是 Free 的疑似刚掉档不是付费档，不算未填
    assert.equal(familyStatus(info('Free', true, 'Ultra'), undefined, today).unsetPaid, false)
  })

  test('expiryBadgeKind：没填日期的疑似刚掉档付费组显示“未填到期日”，非付费的不显示徽标；其他按 alert.kind', () => {
    const badge = (group: GroupTier, date?: string) =>
      expiryBadgeKind(familyStatus(group, date, today))
    assert.equal(badge(info('Pro', true, 'Ultra')), 'unset_paid')
    assert.equal(badge(info('Ultra', true, 'Ultra')), 'unset_paid')
    assert.equal(badge(info('Free', true, 'Ultra')), null)
    assert.equal(badge(info('Pro', true, 'Ultra'), DAY8), 'suspect_drop')
    assert.equal(badge(info('Ultra')), 'unset_paid')
    assert.equal(badge(info('Free')), null)
    assert.equal(badge(info('unknown')), null)
    assert.equal(badge(info('Ultra'), DAY8), 'ok')
    assert.equal(badge(info('Ultra'), DAY7), 'soon')
    assert.equal(badge(info('Free'), YESTERDAY), 'expired_dropped')
  })

  test('expiryHelpNote：正常、快到期的悬停另起一句，只有旧值写“可能过时”，不在列表或没读到不写“过时”，新鲜时不加', () => {
    // 复查意见：原来主邮箱不在列表、没读到（未知档，fresh 也为假）也被追加“主邮箱的权益可能过时”，与权益标签悬停的“未知”说明矛盾
    const cases: [string, Map<string, TierAccount[]>, ReturnType<typeof expiryHelpNote>][] = [
      ['新鲜', index(acc(P, 'Ultra')), null],
      ['只有旧值', index(acc(P, 'Ultra', { enabled: false })), 'stale'],
      ['没读到', index(acc(P, 'Ultra', { benefit_tier_known: false, pool: 'normal' })), 'unknown'],
      ['不在列表', index(acc(M(1), 'Ultra')), 'missing'],
    ]
    for (const [label, by, want] of cases) {
      const group = classifyGroup({ primary: P, members: [M(1)] }, by)
      assert.equal(expiryHelpNote(group), want, label)
      // 这几种都能落在“正常”“快到期”（只有这两种状态的悬停会追加这一句）
      assert.equal(expiryBadgeKind(familyStatus(group, DAY8, today)), 'ok', label)
      assert.equal(expiryBadgeKind(familyStatus(group, DAY7, today)), 'soon', label)
    }
  })
})

describe('顺延（addMonths、renewOptions）', () => {
  test('addMonths：月底取当月最后一天、闰年、跨年；非法为 null', () => {
    const cases: [string, number, string | null][] = [
      ['2027-01-15', 1, '2027-02-15'],
      ['2026-12-15', 1, '2027-01-15'],
      ['2026-12-31', 1, '2027-01-31'],
      ['2027-01-31', 1, '2027-02-28'],
      ['2028-01-31', 1, '2028-02-29'],
      ['2027-03-31', 1, '2027-04-30'],
      ['2027-10-31', 1, '2027-11-30'],
      ['2027-02-28', 1, '2027-03-28'],
      ['2027-01-15', 12, '2028-01-15'],
      ['2028-02-29', 12, '2029-02-28'],
      ['2026-12-31', 12, '2027-12-31'],
      ['2027-02-30', 1, null],
      ['2027-1-5', 1, null],
      ['', 1, null],
    ]
    for (const [value, months, expected] of cases)
      assert.equal(addMonths(value, months), expected, `${value} +${months}`)
    // 月底逐月变早、从不变晚：1-31 → 2-28 → 3-28
    assert.equal(addMonths(addMonths('2027-01-31', 1)!, 1), '2027-03-28')
  })

  test('addMonths：2027–2028 每一天 +1 个月、+1 年都落在目标月，日不大于原日、最多早 3 天', () => {
    for (let day = parseDay('2027-01-01')!; day <= parseDay('2028-12-31')!; day += 1) {
      const value = formatDay(day)
      const [y, m, d] = value.split('-').map(Number) as [number, number, number]
      for (const months of [1, 12]) {
        const next = addMonths(value, months)!
        const [ny, nm, nd] = next.split('-').map(Number) as [number, number, number]
        assert.equal(ny * 12 + nm - (y * 12 + m), months, `${value} +${months}`)
        assert.ok(nd <= d && d - nd <= 3, `${value} +${months} → ${next}`)
        assert.notEqual(parseDay(next), null)
      }
    }
  })

  test('renewOptions：没过期只按原日期；当天到期不算过期；已过期或没填另给从今天起；选项直接写出新日期', () => {
    const text = (options: ReturnType<typeof renewOptions>) =>
      options.map((option) => `${option.from}+${option.months}=${option.value}`)
    assert.deepEqual(text(renewOptions('2027-01-15', today)), [
      'date+1=2027-02-15',
      'date+12=2028-01-15',
    ])
    assert.deepEqual(text(renewOptions('2026-12-18', today)), [
      'date+1=2027-01-18',
      'date+12=2027-12-18',
    ])
    assert.deepEqual(text(renewOptions('2026-12-10', today)), [
      'date+1=2027-01-10',
      'date+12=2027-12-10',
      'today+1=2027-01-18',
      'today+12=2027-12-18',
    ])
    assert.deepEqual(text(renewOptions('2027-01-31', new Date(2027, 1, 5))), [
      'date+1=2027-02-28',
      'date+12=2028-01-31',
      'today+1=2027-03-05',
      'today+12=2028-02-05',
    ])
    assert.deepEqual(text(renewOptions(undefined, today)), [
      'today+1=2027-01-18',
      'today+12=2027-12-18',
    ])
    assert.deepEqual(text(renewOptions('', today)), ['today+1=2027-01-18', 'today+12=2027-12-18'])
    assert.deepEqual(text(renewOptions('2027-02-30', today)), [
      'today+1=2027-01-18',
      'today+12=2027-12-18',
    ])
    // 月底的今天：从今天起 +1 个月取下月最后一天
    assert.deepEqual(text(renewOptions(undefined, new Date(2027, 0, 31))), [
      'today+1=2027-02-28',
      'today+12=2028-01-31',
    ])
  })

  test('renewRebase：弹框开着时别处改了到期日 → 换上新样子并要提示；只改了别的 → 悄悄换 rev；rev 没变或组已解散 → 不换', () => {
    const opened = { id: 'g', rev: 3, expires_on: '2027-01-15' }
    // 另一个标签页已经续到 02-15：选项要按新日期重算，并提示再选一次（不会照原来的位置点下去顺延两次）
    const renewed = { id: 'g', rev: 4, expires_on: '2027-02-15' }
    assert.deepEqual(renewRebase(opened, renewed), { base: renewed, dateChanged: true })
    assert.deepEqual(
      renewOptions(renewRebase(opened, renewed).base.expires_on, today).map((o) => o.value),
      ['2027-03-15', '2028-02-15'],
    )
    // 别处清掉了日期、或原来没日期别处填了
    const cleared = { id: 'g', rev: 4 }
    assert.deepEqual(renewRebase(opened, cleared), { base: cleared, dateChanged: true })
    assert.deepEqual(renewRebase(cleared, { ...opened, rev: 5 }), {
      base: { ...opened, rev: 5 },
      dateChanged: true,
    })
    // 只改了成员或名称：换上新的 rev，不提示
    const renamed = { id: 'g', rev: 4, expires_on: '2027-01-15' }
    assert.deepEqual(renewRebase(opened, renamed), { base: renamed, dateChanged: false })
    // 空串与没有这个字段同为没填
    assert.equal(
      renewRebase({ id: 'g', rev: 1, expires_on: '' }, { id: 'g', rev: 2 }).dateChanged,
      false,
    )
    // rev 没变（刷新回来的是同一个样子）：不换
    const same = { ...opened }
    assert.equal(renewRebase(opened, same).base, opened)
    assert.equal(renewRebase(opened, same).dateChanged, false)
    // 组在别处被解散
    assert.deepEqual(renewRebase(opened, undefined), { base: opened, dateChanged: false })
  })
})

describe('日期工具', () => {
  test('parseDay 只认 YYYY-MM-DD 的真实日期；formatDay、todayText 写回同一写法', () => {
    for (const bad of [
      '2027-02-30',
      '2027-02-29',
      '2027-1-5',
      ' 2027-01-05',
      '2027-01-05 ',
      '',
      '2027/01/05',
      '２０２７-01-05',
    ])
      assert.equal(parseDay(bad), null, bad)
    assert.equal(parseDay(undefined), null)
    for (const good of ['2028-02-29', '2000-01-01', '2100-12-31', '2026-12-18'])
      assert.equal(formatDay(parseDay(good)!), good)
    assert.equal(todayText(today), '2026-12-18')
    assert.equal(todayText(new Date(2027, 0, 1, 23, 59)), '2027-01-01')
  })

  test('shortDay：半年以内写月-日（跨年也一样），更远写完整日期，非法原样', () => {
    assert.equal(shortDay('2027-01-15', today), '01-15')
    assert.equal(shortDay('2026-12-10', today), '12-10')
    assert.equal(shortDay('2027-06-19', today), '06-19')
    assert.equal(shortDay('2027-06-20', today), '2027-06-20')
    assert.equal(shortDay('2028-01-15', today), '2028-01-15')
    assert.equal(shortDay('2026-06-17', today), '2026-06-17')
    assert.equal(shortDay('2027-02-30', today), '2027-02-30')
  })
})

describe('编辑框日期框（expiryInputState）', () => {
  test('没填完整（badInput，框的值为空串）不能当成清除；空为没填；真实日期可保存；其他不合法', () => {
    assert.equal(expiryInputState('', true), 'incomplete')
    assert.equal(expiryInputState('', false), 'empty')
    assert.equal(expiryInputState('2027-01-15', false), 'valid')
    assert.equal(expiryInputState('2027-02-30', false), 'invalid')
    assert.equal(expiryInputState('2027-1-5', false), 'invalid')
    // 浏览器在 badInput 时值总是空串；万一带着旧值，也按没填完整算
    assert.equal(expiryInputState('2027-01-15', true), 'incomplete')
  })
})

describe('按到期筛选、排序与提示条', () => {
  const fresh = (
    tier: GroupTier['tier'],
    suspectDrop: GroupTier['suspectDrop'] = null,
  ): GroupTier => ({
    tier,
    basis: 'primary',
    fresh: true,
    primary: 'fresh',
    suspectDrop,
    differ: [],
    missing: 0,
    unknown: 0,
  })
  const unknownInfo: GroupTier = {
    ...fresh('unknown'),
    basis: 'none',
    fresh: false,
    primary: 'missing',
  }

  test('categoryCounts、categoryMatches：要处理 = 红 + 黄（含疑似刚掉档、无法确认），付费未填日期只算付费档（含没填日期的疑似刚掉档付费组）', () => {
    const statuses = new Map<string, FamilyStatus>([
      ['soon', status(fresh('Ultra'), '2026-12-20')],
      ['unset', status(fresh('Ultra'))],
      ['early', status(fresh('Free'), '2027-01-01')],
      ['free', status(fresh('Free'))],
      ['unsure', status(unknownInfo, '2026-12-01')],
      ['ok', status(fresh('Pro'), '2027-03-01')],
      ['suspect', status(fresh('Pro', 'Ultra'))],
      ['plus', status(fresh('Plus'))],
    ])
    const ids = [...statuses.keys(), 'nostatus']
    const rows = new Map([
      ['soon', 6],
      ['early', 3],
      ['unset', 2],
      ['nostatus', 9],
    ])
    const counts = categoryCounts(ids, rows, statuses)
    assert.deepEqual(counts.get('expiry:attention'), { groups: 4, rows: 9, empty: 2 })
    // 付费未填日期含没填日期的疑似刚掉档付费组（suspect：主邮箱 Pro、成员多数 Ultra）
    assert.deepEqual(counts.get('expiry:unset'), { groups: 3, rows: 2, empty: 2 })
    assert.deepEqual(counts.get('tier:Ultra'), { groups: 2, rows: 8, empty: 0 })
    const attention = ids.filter((id) => categoryMatches('expiry:attention', statuses.get(id)))
    assert.deepEqual(attention, ['soon', 'early', 'unsure', 'suspect'])
    const unset = ids.filter((id) => categoryMatches('expiry:unset', statuses.get(id)))
    assert.deepEqual(unset, ['unset', 'suspect', 'plus'])
    for (const category of FAMILY_EXPIRY_CATEGORIES)
      assert.equal(categoryMatches(category, undefined), false, category)
  })

  test('compareByExpiry：[到期日（没填与非法的在后）, seq]，同一天到期的组按 seq 不交错', () => {
    const groups = [
      { seq: 3, expires_on: '2027-01-15' },
      { seq: 1 },
      { seq: 2, expires_on: '2027-01-15' },
      { seq: 5, expires_on: '2027-02-30' },
      { seq: 4, expires_on: '2026-12-20' },
      { seq: 0, expires_on: '' },
    ]
    assert.deepEqual(
      [...groups].sort(compareByExpiry).map((group) => group.seq),
      [4, 2, 3, 0, 1, 5],
    )
    assert.equal(expirySortKey(undefined), Number.MAX_SAFE_INTEGER)
    assert.equal(expirySortKey('2027-01-15'), parseDay('2027-01-15'))
  })

  test('attentionSummary：红、黄各几组；签名按组编号排序，只含要处理的组与状态', () => {
    const statuses = new Map<string, FamilyStatus>([
      ['g3', status(fresh('Free'), '2026-12-10')],
      ['g1', status(fresh('Ultra'), '2026-12-20')],
      ['g2', status(fresh('Ultra'), '2027-03-01')],
      ['g4', status(unknownInfo, '2026-12-01')],
      ['g5', status(fresh('Ultra'))],
    ])
    assert.deepEqual(attentionSummary(statuses), {
      red: 1,
      yellow: 2,
      signature: 'g1:soon,g3:expired_dropped,g4:expired_unsure',
    })
    assert.deepEqual(attentionSummary(new Map()), { red: 0, yellow: 0, signature: '' })
  })

  test('bannerVisible：没有要处理的不显示；有红色时不能关；只有黄色时“今天不再提示”到第二天或组有变化为止', () => {
    const none = { red: 0, yellow: 0, signature: '' }
    const yellow = { red: 0, yellow: 2, signature: 'g1:soon,g4:expired_unsure' }
    const red = { red: 1, yellow: 1, signature: 'g1:soon,g3:expired_dropped' }
    assert.equal(bannerVisible(none, null, today), false)
    assert.equal(bannerVisible(yellow, null, today), true)
    const dismissed = bannerDismissKey(yellow, today)
    assert.equal(dismissed, '2026-12-18|g1:soon,g4:expired_unsure')
    assert.equal(bannerVisible(yellow, dismissed, today), false)
    // 第二天重新出现
    assert.equal(bannerVisible(yellow, dismissed, new Date(2026, 11, 19)), true)
    // 要处理的组有变化（多了一组、或状态变了）时重新出现
    assert.equal(
      bannerVisible(
        { ...yellow, yellow: 3, signature: yellow.signature + ',g5:soon' },
        dismissed,
        today,
      ),
      true,
    )
    assert.equal(
      bannerVisible({ ...yellow, signature: 'g1:soon,g4:expired_paid' }, dismissed, today),
      true,
    )
    // 有红色时不能关：记下的值与它相同也照常显示
    assert.equal(bannerVisible(red, bannerDismissKey(red, today), today), true)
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

    test(`${zone}：顺延、今天与短写法按本地日期，零点与 23:59 一样`, () => {
      inZone(zone, offset, () => {
        for (const now of [new Date(2026, 11, 18, 0, 0), new Date(2026, 11, 18, 23, 59)]) {
          assert.equal(todayText(now), '2026-12-18')
          assert.deepEqual(
            renewOptions('2026-12-10', now).map((option) => option.value),
            ['2027-01-10', '2027-12-10', '2027-01-18', '2027-12-18'],
          )
          assert.equal(renewOptions('2026-12-18', now).length, 2)
          assert.equal(shortDay('2027-01-15', now), '01-15')
          assert.deepEqual(
            groupAlert(classifyGroup({ primary: P }, index(acc(P, 'Ultra'))), '2026-12-25', now),
            {
              kind: 'soon',
              level: 'yellow',
              days: 7,
            },
          )
        }
        assert.equal(addMonths('2027-01-31', 1), '2027-02-28')
        assert.equal(addMonths('2028-01-31', 1), '2028-02-29')
        assert.equal(addMonths('2027-03-31', 12), '2028-03-31')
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
    assert.ok(use.includes('familyToday.value,'), 'useFamilyStatus 没有按 familyToday 算到期')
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
    const app = call(source('./App.vue'))
    for (const part of [
      '!loading.accounts',
      "!(errors.accounts !== '' && accounts.value.length === 0)",
    ])
      assert.ok(app.includes(part), `App 的 ready 缺少 ${part}`)
  })

  test('App：挂载时启动后台刷新（卸载时停止），侧栏提示条与导航徽标按 attentionSummary、bannerVisible', () => {
    const app = source('./App.vue')
    const mounted = app.slice(app.indexOf('onMounted(async () => {'))
    assert.ok(
      mounted.indexOf('stopVaultBackground = startVaultBackgroundRefresh()') >= 0 &&
        mounted.indexOf('stopVaultBackground = startVaultBackgroundRefresh()') <
          mounted.indexOf('\n})'),
      '挂载时没有启动后台刷新',
    )
    assert.ok(app.includes('stopVaultBackground?.()'), '卸载时没有停止后台刷新')
    assert.ok(
      app.includes('attentionSummary(appFamilyStatus.value)'),
      '提示条没有按 attentionSummary 汇总',
    )
    assert.ok(
      app.includes('bannerVisible(summary, familyBannerDismissed.value, familyToday.value)'),
      '提示条没有按 bannerVisible 判断',
    )
    assert.ok(
      app.includes("openVaultView({ sub: 'families', familyFilter: 'expiry:attention' })"),
      '“去查看”没有打开家庭组卡片并筛要处理',
    )
    assert.ok(app.includes("serviceState.value !== 'running'"), '提示条没有写生成服务未运行')
  })

  test('后台刷新：15 分钟一次、只在窗口可见且没有页面轮询时；每分钟与回到前台时检查日期', () => {
    const vault = source('./vault.ts')
    assert.ok(vault.includes('const VAULT_BACKGROUND_MS = 15 * 60_000'), '后台刷新间隔不是 15 分钟')
    const start = body(vault, 'export function startVaultBackgroundRefresh(')
    assert.ok(
      start.includes("document.visibilityState === 'visible' && users === 0"),
      '后台刷新没有避开页面轮询',
    )
    assert.ok(
      start.includes('window.setInterval(checkFamilyToday, FAMILY_TODAY_CHECK_MS)'),
      '没有每分钟检查日期',
    )
    assert.ok(start.includes('checkFamilyToday()'), '回到前台时没有检查日期')
    const check = body(vault, 'function checkFamilyToday(')
    assert.ok(
      check.includes(
        'if (dayNumber(now) !== dayNumber(familyToday.value)) familyToday.value = now',
      ),
      '日期没变也换了 familyToday（会每分钟触发重算）',
    )
    // 开发文档写明这条 App 层的拉取（复查意见：原来只写了页面的 60 秒轮询）
    const dev = readFileSync(new URL('../../docs/development.md', import.meta.url), 'utf8')
    const revision = dev.slice(
      dev.indexOf('- **revision**'),
      dev.indexOf('\n', dev.indexOf('- **revision**')),
    )
    for (const part of ['startVaultBackgroundRefresh', '每 15 分钟', '只走本机管理接口'])
      assert.ok(revision.includes(part), `docs/development.md 的 revision 一条没写 ${part}`)
  })

  test('按到期排列：账户页分组排序第一键为到期日、第二键为 seq；卡片按 compareByExpiry', () => {
    const panel = source('./components/AccountsPanel.vue')
    const first = panel.indexOf('byExpiry ? expirySortKey(membership.group.expires_on) : 0,')
    const second = panel.indexOf('membership.group.seq,', first)
    assert.ok(first >= 0 && second > first, '账户页按到期排列的排序键不对')
    assert.ok(
      panel.includes('const byExpiry = isExpiryCategory(familyFilter.value)'),
      '账户页没有按到期筛选时排序',
    )
    assert.ok(
      panel.includes('@click="familyFilter = \'expiry:attention\'"'),
      '筛选栏按钮没有筛要处理',
    )
    const cards = source('./components/vault/FamilyCards.vue')
    assert.ok(
      cards.includes("sortMode.value === 'expiry' ? list.sort(compareByExpiry) : list"),
      '卡片没有按到期日排序',
    )
  })

  test('保存到期日后核对返回值（旧版服务端会忽略这个字段照样回成功）：已续费、编辑框、不再续费', () => {
    const renew = source('./components/vault/FamilyRenewDialog.vue')
    assert.ok(
      renew.includes("if ((result.group?.expires_on ?? '') !== option.value) {"),
      '已续费没有核对返回的到期日',
    )
    assert.ok(
      renew.includes('rev: target.rev, expires_on: option.value'),
      '已续费没有带 rev、只带 expires_on',
    )
    assert.ok(
      renew.includes("reason.code === 'vault_conflict'") && renew.includes('await refreshVault()'),
      '409 后没有刷新',
    )
    const editor = source('./components/vault/FamilyEditor.vue')
    const apply = body(editor, 'async function apply(')
    assert.ok(apply.indexOf('if (expiryLost(result)) {') >= 0, '编辑框没有核对返回的到期日')
    assert.ok(
      apply.indexOf('if (expiryLost(result)) {') < apply.indexOf("emit('close')"),
      '编辑框核对到期日要在关闭之前',
    )
    const cards = source('./components/vault/FamilyCards.vue')
    assert.ok(
      cards.includes("if (result.group === undefined || (result.group.expires_on ?? '') !== '')"),
      '不再续费没有核对返回值',
    )
  })

  test('已续费弹框：选项与 rev 按打开时记下的样子；弹框开着时数据刷新了经 renewRebase 换上并提示，保存在途时不换；409 后同样换上', () => {
    const renew = source('./components/vault/FamilyRenewDialog.vue')
    assert.ok(
      renew.includes('const base = shallowRef<FamilyGroup>(props.group)'),
      '没有记下打开时的样子',
    )
    assert.ok(
      renew.includes('renewOptions(base.value.expires_on, familyToday.value)'),
      '选项没有按打开时记下的样子算（刷新会把别处的改动悄悄换进来）',
    )
    assert.ok(renew.includes('const target = base.value'), '保存没有带打开时记下的 rev')
    assert.ok(
      renew.includes('watch(latest, () => {\n  if (!saving.value) rebase(false)\n})'),
      '数据刷新后没有换上并提示（或保存在途时也换了）',
    )
    const rebase = body(renew, 'function rebase(')
    assert.ok(
      rebase.includes('renewRebase(base.value, latest.value)'),
      'rebase 没有转调 renewRebase',
    )
    assert.ok(
      rebase.includes('if (conflict || next.dateChanged) note.value = conflictNote()'),
      '别处改了日期没有提示再选一次',
    )
    const choose = body(renew, 'async function choose(')
    assert.ok(choose.includes('await refreshVault()\n      rebase(true)'), '409 后没有换上并提示')
  })

  test('编辑框：日期没填完整（validity.badInput）不能保存、不当清除；成员删空解散时写明到期日会一起删除', () => {
    const editor = source('./components/vault/FamilyEditor.vue')
    assert.ok(
      editor.includes('dateIncomplete.value = dateInput.value?.validity.badInput === true'),
      '没有读日期框的 validity.badInput',
    )
    assert.ok(
      editor.includes('expiryInputState(expiresOn.value, dateIncomplete.value)'),
      '日期框状态没有转调 expiryInputState',
    )
    assert.ok(
      editor.includes("expiryState.value === 'empty' || expiryState.value === 'valid'"),
      '没填完整的日期也能保存',
    )
    const save = body(editor, 'async function save(')
    assert.ok(
      save.includes('if (!willDissolve.value && checkDate()) return') &&
        save.indexOf('checkDate()') < save.indexOf('request(true)'),
      '保存前没有再读一次日期框',
    )
    for (const handler of ['@input="onDateInput"', '@keyup="checkDate"', '@blur="checkDate"'])
      assert.ok(editor.includes(handler), `日期框缺少 ${handler}`)
    assert.ok(
      editor.includes(
        "tf('family.dissolveConfirmExpiry', { date: familyShortDay(props.group.expires_on) })",
      ),
      '成员删空解散时没有写明到期日会一起删除',
    )
    assert.ok(
      editor.includes('v-if="willDissolve && dissolveExpiry !== \'\'"'),
      '解散提示里没有显示到期日那一句',
    )
  })

  test('资料页：跳转带来的卡片筛选只用一次，离开家庭组子页签就清掉', () => {
    const panel = source('./components/vault/VaultPanel.vue')
    assert.ok(
      panel.includes(
        "watch(sub, (next, prev) => {\n  if (prev === 'families' && next !== 'families') cardsFilter.value = undefined\n})",
      ),
      '离开家庭组子页签没有清掉跳转筛选',
    )
  })

  test('到期徽标按 expiryBadgeKind 取状态（没填日期的疑似刚掉档付费组显示未填到期日）', () => {
    const view = body(source('./vault.ts'), 'export function familyExpiryView(')
    assert.ok(
      view.includes('switch (expiryBadgeKind(status)) {'),
      '到期徽标没有转调 expiryBadgeKind',
    )
  })

  test('到期徽标悬停：正常、快到期后面另起一句（按 expiryHelpNote 选），句号之后不再接“；”，未知档不写“过时”', () => {
    const vault = source('./vault.ts')
    const view = body(vault, 'export function familyExpiryView(')
    assert.ok(view.includes('const note = expiryHelpNote(info)'), '没有按 expiryHelpNote 选那一句')
    assert.ok(!view.includes('common.clauseSep'), '整句后面又用分句的“；”连接')
    assert.ok(!view.includes('info.fresh'), '又按 info.fresh 一刀切（未知档也会写“可能过时”）')
    for (const kind of ['Ok', 'Soon'])
      assert.ok(
        view.includes(`withNote(tf('family.expiryHelp${kind}', { date }))`),
        `expiryHelp${kind} 没有接上那一句`,
      )
    const map = body(vault, 'const EXPIRY_HELP_NOTE_KEYS')
    const keys = {
      stale: 'family.expiryHelpStale',
      missing: 'family.expiryHelpPrimaryMissing',
      unknown: 'family.expiryHelpPrimaryUnread',
    }
    for (const [note, key] of Object.entries(keys))
      assert.ok(map.includes(`${note}: '${key}',`), `${note} 没有对应 ${key}`)
    // 按 i18n.ts 的实际文案拼出悬停，核对标点与措辞（中文、英文两份）
    const i18n = source('./i18n.ts')
    const dicts = {
      zh: i18n.slice(i18n.indexOf('const zhCN = {'), i18n.indexOf('export type TranslationKey')),
      en: i18n.slice(
        i18n.indexOf('const en: Record<TranslationKey, string> = {'),
        i18n.indexOf('const legacyKeyMap'),
      ),
    }
    const value = (dict: string, key: string) => {
      const match = new RegExp(
        `'${key.replaceAll('.', '\\.')}':\\s*(['"])((?:\\\\.|(?!\\1).)*)\\1`,
        's',
      ).exec(dict)
      assert.ok(match !== null, `找不到 ${key}`)
      return match[2]!.replaceAll("\\'", "'")
    }
    for (const [lang, dict] of Object.entries(dicts)) {
      const end = lang === 'zh' ? '。' : '.'
      for (const [note, key] of Object.entries(keys)) {
        const text = value(dict, key)
        assert.ok(text.endsWith(end), `${lang} ${key} 不是独立成句：${text}`)
        if (note !== 'stale')
          assert.ok(!/过时|outdated/.test(text), `${lang} ${key} 没有旧值却写了“过时”：${text}`)
        for (const head of ['family.expiryHelpOk', 'family.expiryHelpSoon']) {
          const help = [value(dict, head), text].join(' ')
          assert.ok(!/[。.]\s*[；;]/.test(help), `${lang} 悬停里出现“句号 + 分号”：${help}`)
        }
      }
    }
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
