import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { describe, test } from 'node:test'
import {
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
  planTagInfo,
  planTagTooltip,
  planTrialTag,
  splitPlanDenied,
  tierFilterCounts,
  tierFilterMatches,
  tierFilterValues,
  trialCounts,
  type PlanClearProgress,
  type PlanTipFormat,
  type TierFilter,
} from './planClass.ts'
import type { Account, PlanLimit } from './types.ts'

// 试用档在账户页的分类规则（npm test）：权益筛选把 Pro、Ultra 各拆成付费（已实测）/ 试用档 / 未确认，计数、页头的试用档计数与权益列的
// “试用档”标签同一来源；“出问题（403）”不计原文是“订阅不含此模型”且有试用档记录的条目，其余照旧；悬停说明的不派模型、暂挡与复查日

const DENIED = 'Your Google AI subscription does not include access to this model.'

function account(id: string, fields: Partial<Account>): Account {
  return {
    id,
    label: `${id}@example.com`,
    enabled: true,
    state: 'ready',
    proxy: '',
    locale: 'en-US',
    timezone: 'UTC',
    models: [],
    benefit_tier: 'Free',
    message: '',
    benefit_tier_known: true,
    pool: 'normal',
    ...fields,
  }
}

function limit(model: string, fields: Partial<PlanLimit> = {}): PlanLimit {
  return {
    model,
    channel: 'playground',
    first_at: '2026-12-17T07:00:00Z',
    last_at: '2026-12-18T07:19:00Z',
    count: 5,
    until: '2026-12-25T07:19:00Z',
    restricted: true,
    source: '403',
    ...fields,
  }
}

// 一组混合账户：Pro 试用档 3、付费 1、未确认 1（旧版服务端没有 plan_class），Ultra 试用档 1、未确认 1，Plus、Free、权益未读取各 1
const sample: Account[] = [
  account('p1', {
    benefit_tier: 'Pro',
    pool: 'pro',
    plan_class: 'trial',
    plan_limits: [limit('gemini-4-neon')],
  }),
  account('p2', {
    benefit_tier: 'Pro',
    pool: 'pro',
    plan_class: 'trial',
    plan_limits: [limit('gemini-4-neon')],
  }),
  account('p3', {
    benefit_tier: 'Pro',
    pool: 'ultra',
    plan_class: 'trial',
    plan_limits: [limit('gemini-4-neon')],
  }),
  account('p4', { benefit_tier: 'Pro', pool: 'pro', plan_class: 'paid' }),
  // p5：旧版服务端没有 plan_class；有一格没把握的 1 小时暂挡（服务端不算试用档）
  account('p5', {
    benefit_tier: 'Pro',
    pool: 'pro',
    plan_limits: [limit('gemini-4-neon', { short: true, until: '2026-12-18T09:00:00Z' })],
  }),
  account('u1', {
    benefit_tier: 'Ultra',
    pool: 'ultra',
    plan_class: 'trial',
    plan_limits: [limit('gemini-4-neon')],
  }),
  account('u2', { benefit_tier: 'Ultra', pool: 'ultra', plan_class: 'unconfirmed' }),
  account('plus', { benefit_tier: 'Plus' }),
  account('free', {
    benefit_tier: 'Free',
    plan_limits: [limit('gemini-4-argon', { restricted: false })],
  }),
  account('unread', { benefit_tier: 'Free', benefit_tier_known: false }),
]

describe('tierFilterCounts', () => {
  test('Pro、Ultra 各拆成三类，三类之和等于全部', () => {
    const counts = tierFilterCounts(sample)
    assert.equal(counts.all, sample.length)
    assert.equal(counts.Pro, 5)
    assert.equal(counts['Pro:trial'], 3)
    assert.equal(counts['Pro:paid'], 1)
    assert.equal(counts['Pro:unconfirmed'], 1)
    assert.equal(counts.Ultra, 2)
    assert.equal(counts['Ultra:trial'], 1)
    assert.equal(counts['Ultra:paid'], 0)
    assert.equal(counts['Ultra:unconfirmed'], 1)
    assert.equal(counts.Plus, 1)
    assert.equal(counts.Free, 1)
    assert.equal(counts.unknown, 1)
    for (const tier of ['Pro', 'Ultra'] as const)
      assert.equal(
        counts[`${tier}:paid`] + counts[`${tier}:trial`] + counts[`${tier}:unconfirmed`],
        counts[tier],
      )
  })
  test('每个选项都有计数，筛选结果的个数与计数相同', () => {
    const counts = tierFilterCounts(sample)
    for (const value of tierFilterValues) {
      const matched = sample.filter((item) => tierFilterMatches(value, item)).length
      assert.equal(matched, counts[value], value)
    }
  })
  test('页头计数、权益筛选与“试用档”标签三处同一来源', () => {
    const counts = tierFilterCounts(sample)
    const header = trialCounts(counts)
    const tagged = (tier: string) =>
      sample.filter((item) => planTrialTag(item) && accountTier(item) === tier).length
    assert.deepEqual(header, { pro: 3, ultra: 1 })
    assert.equal(header.pro, tagged('Pro'))
    assert.equal(header.ultra, tagged('Ultra'))
    assert.equal(header.pro, sample.filter((item) => tierFilterMatches('Pro:trial', item)).length)
    // 改一个账户的分类，三处一起变
    const changed = sample.map((item) =>
      item.id === 'p1' ? { ...item, plan_class: 'paid' as const, plan_limits: [] } : item,
    )
    const next = tierFilterCounts(changed)
    assert.deepEqual(trialCounts(next), { pro: 2, ultra: 1 })
    assert.equal(changed.filter(planTrialTag).length, 3)
    assert.equal(next['Pro:paid'], 2)
  })
})

describe('accountPlanClass', () => {
  test('只有 Pro、Ultra 分类；旧版服务端没有 plan_class 时按未确认', () => {
    const byId = new Map(sample.map((item) => [item.id, item]))
    assert.equal(accountPlanClass(byId.get('p5')!), 'unconfirmed')
    assert.equal(accountPlanClass(byId.get('p3')!), 'trial')
    assert.equal(accountPlanClass(byId.get('plus')!), undefined)
    assert.equal(accountPlanClass(byId.get('free')!), undefined)
    assert.equal(accountPlanClass(byId.get('unread')!), undefined)
    // 权益未读取但已在 Pro 号池的账户按 Pro 显示、按它的分类
    assert.equal(
      accountPlanClass(
        account('x', {
          benefit_tier: 'Pro',
          benefit_tier_known: false,
          pool: 'pro',
          plan_class: 'trial',
        }),
      ),
      'trial',
    )
  })
  test('权益筛选：Pro 为全部，Pro:trial 只要试用档，别的权益不匹配', () => {
    const p1 = sample[0]!
    for (const [filter, want] of [
      ['all', true],
      ['Pro', true],
      ['Pro:trial', true],
      ['Pro:paid', false],
      ['Ultra:trial', false],
      ['Free', false],
    ] as [TierFilter, boolean][])
      assert.equal(tierFilterMatches(filter, p1), want, filter)
  })
})

describe('splitPlanDenied（出问题（403）的排除规则）', () => {
  const records = planRecordIndex(sample)
  test('原文是这句、且这个号在这个模型上有记录的条目不计入，大小写与 models/ 前缀不影响', () => {
    const entries = [
      { model: 'models/Gemini-4-Neon', message: DENIED.toUpperCase() },
      { model: 'gemini-3-pro-image', message: DENIED },
      { model: 'gemini-4-argon', message: 'The caller does not have permission' },
    ]
    const { plan, rest } = splitPlanDenied(entries, records.get('p1'))
    assert.deepEqual(
      plan.map((entry) => entry.model),
      ['models/Gemini-4-Neon'],
    )
    // 这个号在 3-pro-image 上没有记录：照旧计入；别的 403 照旧
    assert.deepEqual(
      rest.map((entry) => entry.model),
      ['gemini-3-pro-image', 'gemini-4-argon'],
    )
  })
  test('没有试用档记录的账户全部照旧', () => {
    const { plan, rest } = splitPlanDenied(
      [{ model: 'gemini-4-neon', message: DENIED }],
      records.get('p4'),
    )
    assert.equal(plan.length, 0)
    assert.equal(rest.length, 1)
  })
  test('Free 的记录同样排除它自己那一格', () => {
    const { plan } = splitPlanDenied(
      [{ model: 'gemini-4-argon', message: DENIED }],
      records.get('free'),
    )
    assert.equal(plan.length, 1)
  })
  test('原文识别与服务端一致', () => {
    assert.equal(planDeniedMessage(DENIED), true)
    assert.equal(planDeniedMessage('your google ai subscription does not include access'), true)
    assert.equal(planDeniedMessage('The caller does not have permission'), false)
    assert.equal(planDeniedMessage(undefined), false)
  })
})

describe('planTagInfo', () => {
  const now = Date.parse('2026-12-18T08:00:00Z')
  test('不派的模型：长记录、还没到期的暂挡（带挡到时刻）、待复查；到期的暂挡不列；复查日取最早的', () => {
    const info = planTagInfo(
      {
        plan_evidence: {
          basis: 'denied',
          model: 'gemini-4-neon',
          channel: 'playground',
          at: '2026-12-18T07:19:00Z',
          count: 5,
        },
        plan_limits: [
          limit('gemini-3-pro-image', { until: '2026-12-24T00:00:00Z' }),
          limit('gemini-4-neon'),
          limit('gemini-4-neon', { channel: 'build', recheck: true }),
          limit('gemini-nano-banana-3', { short: true, until: '2026-12-18T08:30:00Z' }),
          limit('lyria-4', { short: true, until: '2026-12-18T07:30:00Z' }),
        ],
      },
      now,
    )
    assert.equal(info.evidence?.model, 'gemini-4-neon')
    assert.deepEqual(
      info.blocked.map((item) => [item.model, item.channel, item.short, item.recheck]),
      [
        ['gemini-3-pro-image', 'playground', false, false],
        ['gemini-4-neon', 'playground', false, false],
        ['gemini-4-neon', 'build', false, true],
        ['gemini-nano-banana-3', 'playground', true, false],
      ],
    )
    assert.equal(info.blocked[3]!.until, Date.parse('2026-12-18T08:30:00Z'))
    assert.equal(info.recheckAt, Date.parse('2026-12-24T00:00:00Z'))
    assert.equal(info.recheckPending, true)
  })
  test('不复查（长记录没有复查日）时 recheckAt 为 0', () => {
    const { until: _until, ...never } = limit('gemini-4-neon')
    void _until
    const info = planTagInfo({ plan_limits: [never] }, now)
    assert.equal(info.recheckAt, 0)
    assert.equal(info.blocked.length, 1)
  })
})

describe('planClearTargets', () => {
  test('只清有试用档记录的账户', () => {
    assert.deepEqual(
      planClearTargets(sample).map((item) => item.id),
      ['p1', 'p2', 'p3', 'p5', 'u1', 'free'],
    )
  })
})

// ---------- 403 列表每个账户的分类（AccountsPanel 的 permissionDeniedViews、problemInfo、一键删除都调用它） ----------

const STALE_MS = 72 * 60 * 60 * 1000
const NOW = Date.parse('2026-12-18T08:00:00Z')
const VERIFY = 'Account must be verified at https://example.com/verify-account'
const OTHER = 'The caller does not have permission'

function denied(model: string, message: string, lastAt = '2026-12-18T07:00:00Z') {
  return { model, message, last_at: lastAt }
}

describe('classifyPermissionDenied（出问题（403）的排除规则）', () => {
  const neon = new Set(['gemini-4-neon', 'gemini-nano-banana-3'])
  test('只有这类条目（有记录）：不计入出问题、没有计入的原因条目，只有它们的账户一键删除不删', () => {
    const view = classifyPermissionDenied(
      [denied('gemini-4-neon', DENIED), denied('models/gemini-nano-banana-3', DENIED)],
      neon,
      false,
      NOW,
      STALE_MS,
    )
    assert.equal(view.plan.length, 2)
    assert.deepEqual([view.fresh.length, view.stale.length, view.counted.length], [0, 0, 0])
    assert.equal(deniedProblem(view), false)
    assert.equal(deniedPlanOnly(view), true)
    assert.equal(deniedAllStale(view), false)
  })
  test('这类条目混着普通条目：只计普通条目（单个模型无权限），这类不进原因', () => {
    const view = classifyPermissionDenied(
      [denied('gemini-4-neon', DENIED), denied('gemini-4-argon', OTHER)],
      neon,
      false,
      NOW,
      STALE_MS,
    )
    assert.deepEqual(
      view.counted.map((entry) => entry.model),
      ['gemini-4-argon'],
    )
    assert.deepEqual(
      view.fresh.map((entry) => entry.model),
      ['gemini-4-argon'],
    )
    assert.equal(deniedProblem(view), true)
    assert.equal(deniedPlanOnly(view), false)
  })
  test('没有记录时这句 403 照旧计入（不陈旧时进 fresh 与原因）', () => {
    const view = classifyPermissionDenied(
      [denied('gemini-4-neon', DENIED)],
      undefined,
      false,
      NOW,
      STALE_MS,
    )
    assert.equal(view.plan.length, 0)
    assert.deepEqual(
      view.counted.map((entry) => entry.model),
      ['gemini-4-neon'],
    )
    assert.equal(deniedProblem(view), true)
    // 没有记录、超过 72 小时的照旧按陈旧算
    const old = classifyPermissionDenied(
      [denied('gemini-4-neon', DENIED, '2026-12-10T00:00:00Z')],
      undefined,
      false,
      NOW,
      STALE_MS,
    )
    assert.equal(deniedAllStale(old), true)
    assert.equal(old.staleDays, 8)
  })
  test('这类条目不按 72 小时判断陈旧：很久以前的也不灰显，账户仍是只有这类条目', () => {
    const view = classifyPermissionDenied(
      [denied('gemini-4-neon', DENIED, '2026-12-01T00:00:00Z')],
      neon,
      false,
      NOW,
      STALE_MS,
    )
    assert.equal(view.stale.length, 0)
    assert.equal(view.staleDays, 0)
    assert.equal(deniedAllStale(view), false)
    assert.equal(deniedPlanOnly(view), true)
  })
  test('有账户级条目（需要验证账号）时：账户照旧计入，原因条目按原顺序列出除这类以外的全部', () => {
    const view = classifyPermissionDenied(
      [
        denied('gemini-4-argon', OTHER, '2026-12-01T00:00:00Z'),
        denied('gemini-4-neon', DENIED),
        denied('gemini-3-flash', VERIFY),
      ],
      neon,
      false,
      NOW,
      STALE_MS,
    )
    assert.equal(view.verify, true)
    assert.equal(deniedProblem(view), true)
    assert.deepEqual(
      view.counted.map((entry) => entry.model),
      ['gemini-4-argon', 'gemini-3-flash'],
    )
    assert.deepEqual(
      view.plan.map((entry) => entry.model),
      ['gemini-4-neon'],
    )
    assert.equal(deniedPlanOnly(view), false)
  })
  test('在 403 冷却里的账户不判陈旧（同原规则）', () => {
    const view = classifyPermissionDenied(
      [denied('gemini-4-argon', OTHER, '2026-12-01T00:00:00Z')],
      neon,
      true,
      NOW,
      STALE_MS,
    )
    assert.equal(view.fresh.length, 1)
    assert.equal(deniedAllStale(view), false)
  })
  test('清除 403 记录的确认框：数出列表里有这类条目的账户', () => {
    const views = new Map([
      [
        'a',
        classifyPermissionDenied([denied('gemini-4-neon', DENIED)], neon, false, NOW, STALE_MS),
      ],
      [
        'b',
        classifyPermissionDenied([denied('gemini-4-argon', OTHER)], neon, false, NOW, STALE_MS),
      ],
      [
        'c',
        classifyPermissionDenied(
          [denied('gemini-4-neon', DENIED), denied('gemini-4-argon', OTHER)],
          neon,
          false,
          NOW,
          STALE_MS,
        ),
      ],
    ])
    assert.equal(planDeniedAccounts(['a', 'b', 'c', 'missing'], views), 2)
    assert.equal(planDeniedAccounts(['b'], views), 0)
  })
})

// 翻译函数的替身：写出键与参数，断言用到了哪句
const stubText = {
  t: (key: string) => `[${key}]`,
  tf: (key: string, values: Record<string, string | number>) =>
    `[${key} ${JSON.stringify(values)}]`,
} as unknown as PlanTipFormat
const tipText: PlanTipFormat = {
  ...stubText,
  shortTime: (value) => value.slice(5, 16).replace('T', ' '),
  hourMinute: (time) => new Date(time).toISOString().slice(11, 16),
  monthDay: (time) => new Date(time).toISOString().slice(5, 10),
  channel: (channel) => (channel === 'build' ? ' (Build)' : ''),
}

describe('一键删除没有可删账户时的提示', () => {
  test('陈旧、只有这类条目、两者都有各用一句完整的话；都没有时为空', () => {
    assert.match(deleteSkippedText(2, 0, stubText), /permissionDeniedDeleteAllStale/)
    assert.match(deleteSkippedText(0, 3, stubText), /permissionDeniedDeleteAllPlan/)
    assert.match(
      deleteSkippedText(2, 3, stubText),
      /permissionDeniedDeleteStaleAndPlan \{"stale":2,"plan":3\}/,
    )
    assert.equal(deleteSkippedText(0, 0, stubText), '')
  })
})

describe('planRecordTag 与 planTagTooltip（权益列标签的悬停说明）', () => {
  const now = Date.parse('2026-12-18T08:00:00Z')
  const byId = new Map(sample.map((item) => [item.id, item]))
  test('有记录、不算试用档的号（没把握的暂挡、Free）显示灰色“试用档记录”，试用档与没有记录的号不显示', () => {
    assert.deepEqual(
      sample.filter(planRecordTag).map((item) => item.id),
      ['p5', 'free'],
    )
    for (const item of sample) assert.equal(planRecordTag(item) && planTrialTag(item), false)
  })
  test('暂挡的付费号：悬停写“暂挡到 HH:MM”，不写试用档那句说明', () => {
    const tip = planTagTooltip(byId.get('p5')!, now, false, tipText)
    assert.match(tip, /accounts\.planRecordHelp\]/)
    assert.doesNotMatch(tip, /planTrialHelp/)
    // 不派的格嵌在 planBlocked 的参数里（替身把引号转义了）
    assert.match(tip, /planBlocked \{"models":"\[accounts\.planBlockedShort .*gemini-4-neon.*09:00/)
    // 暂挡到期以后：不再列为不派，写“暂挡已到期、照常派”
    const later = planTagTooltip(
      byId.get('p5')!,
      Date.parse('2026-12-18T09:30:00Z'),
      false,
      tipText,
    )
    assert.doesNotMatch(later, /planBlocked/)
    assert.match(later, /planReleased \{"models":"gemini-4-neon"\}/)
  })
  test('试用档：写怎么认出来的、不派哪些、哪天复查', () => {
    const tip = planTagTooltip(
      {
        ...byId.get('p1')!,
        plan_evidence: {
          basis: 'denied',
          model: 'gemini-4-neon',
          channel: 'build',
          at: '2026-12-18T07:19:00Z',
          count: 5,
        },
      },
      now,
      false,
      tipText,
    )
    assert.match(tip, /accounts\.planTrialHelp\]/)
    assert.match(tip, /planEvidenceDenied \{"model":"gemini-4-neon","channel":" \(Build\)"/)
    assert.match(tip, /planBlocked \{"models":"gemini-4-neon"\}/)
    assert.match(tip, /planRecheckAt \{"date":"12-25"\}/)
    assert.doesNotMatch(tip, /planInactive/)
  })
  test('TRIAL_PLAN_MODE=off：开头写未生效，只列有记录的格，不写不派、暂挡与复查', () => {
    for (const id of ['p1', 'p5', 'free']) {
      const tip = planTagTooltip(byId.get(id)!, now, true, tipText)
      assert.match(tip, /^\[accounts\.planInactive\]/, id)
      assert.match(tip, /planRecorded \{"models":"gemini-4-(neon|argon)"\}/, id)
      assert.doesNotMatch(
        tip,
        /planBlocked|planRecheck|planReleased|planTrialHelp\]|planRecordHelp\]/,
        id,
      )
      assert.match(tip, id === 'p1' ? /planTrialHelpOff/ : /planRecordHelpOff/, id)
    }
  })
})

describe('clearPlanLimitsInChunks（批量清除试用档记录）', () => {
  test('按批累加；中途某批失败时抛出，进度留着已完成的部分', async () => {
    const ids = Array.from({ length: 7 }, (_, index) => `a${index}`)
    const calls: string[][] = []
    const progress: PlanClearProgress = { requests: 0, accounts: 0, records: 0 }
    await assert.rejects(
      clearPlanLimitsInChunks(
        ids,
        3,
        async (chunk) => {
          calls.push(chunk)
          if (calls.length === 3) throw new Error('boom')
          return { cleared: chunk.length, records: chunk.length * 2 }
        },
        progress,
      ),
      /boom/,
    )
    assert.deepEqual(calls, [['a0', 'a1', 'a2'], ['a3', 'a4', 'a5'], ['a6']])
    assert.deepEqual(progress, { requests: 2, accounts: 6, records: 12 })
  })
})

// ---------- 页面接线（.vue 不能在 node 里直接导入，读原文核对：组件里的接线改坏时这里失败） ----------

const panel = readFileSync(new URL('./components/AccountsPanel.vue', import.meta.url), 'utf8')
const modelsTable = readFileSync(new URL('./components/ModelsTable.vue', import.meta.url), 'utf8')
const i18nSource = readFileSync(new URL('./i18n.ts', import.meta.url), 'utf8')

// messageTexts 返回 i18n.ts 原文里 key 的中英文两句（各取到下一个键为止）；不是正好两句时测试失败
function messageTexts(key: string): [string, string] {
  const texts = i18nSource
    .split(`\n  '${key}':`)
    .slice(1)
    .map((rest) => rest.split("\n  '")[0] ?? '')
  assert.equal(texts.length, 2, key)
  return [texts[0] ?? '', texts[1] ?? '']
}

// block 返回原文里从 start 到 end（不含）的一段；找不到时测试失败
function block(source: string, start: string, end: string): string {
  const from = source.indexOf(start)
  assert.notEqual(from, -1, start)
  const to = source.indexOf(end, from + start.length)
  assert.notEqual(to, -1, end)
  return source.slice(from, to)
}

describe('AccountsPanel 的接线', () => {
  test('403 账户的分类经 classifyPermissionDenied，传入这个号的试用档记录、冷却与陈旧阈值', () => {
    const views = block(panel, 'const permissionDeniedViews = computed(', '\n})\n')
    assert.match(
      views,
      /classifyPermissionDenied\(\s*account\.models,\s*planRecords\.value\.get\(account\.id\),\s*cooling\.has\(account\.id\),\s*now,\s*PERMISSION_DENIED_STALE_MS,\s*\)/,
    )
    assert.match(
      block(panel, 'function permissionDeniedStaleView(', '\n}\n'),
      /deniedAllStale\(view\)/,
    )
    assert.match(
      block(panel, 'function permissionDeniedPlanOnly(', '\n}\n'),
      /deniedPlanOnly\(view\)/,
    )
  })
  test('“出问题（403）”只计 deniedProblem 的账户，原因只写 view.counted（不含这类条目）', () => {
    const problems = block(panel, 'const problemInfo = computed(', 'const problemReasons')
    assert.match(problems, /if \(view === undefined \|\| !deniedProblem\(view\)\) continue/)
    assert.match(problems, /const counted = view\.counted\n/)
    assert.doesNotMatch(problems, /account\.models/)
    assert.doesNotMatch(problems, /view\.fresh\.length === 0\)/)
  })
  test('页头计数、权益筛选与“试用档”标签同一来源', () => {
    assert.match(
      panel,
      /const tierCounts = computed\(\(\) => tierFilterCounts\(props\.accounts\)\)/,
    )
    assert.match(
      panel,
      /const planTrialCounts = computed\(\(\) => trialCounts\(tierCounts\.value\)\)/,
    )
    assert.match(panel, /planTrialCounts\.pro \+ planTrialCounts\.ultra > 0/)
    assert.match(panel, /count: planTrialCounts\.pro \}/)
    assert.match(panel, /count: planTrialCounts\.ultra \}/)
    assert.match(panel, /\{\{ tierFilterLabel\(value\) \}\} \(\{\{ tierCounts\[value\] \}\}\)/)
    assert.match(panel, /if \(!tierFilterMatches\(tierFilter\.value, account\)\) return false/)
    assert.match(panel, /v-if="planTrialTag\(account\)"/)
    assert.match(panel, /v-if="planRecordTag\(account\)"/)
  })
  test('一键删除跳过只有这类条目的账户；清除 403 记录的确认框写明会连同试用档记录一起清', () => {
    const remove = block(panel, 'async function deleteListed(', '\n}\n')
    assert.match(
      remove,
      /!permissionDeniedStaleView\(account\) && !permissionDeniedPlanOnly\(account\)/,
    )
    assert.match(remove, /deleteSkippedText\(staleSkipped, planSkipped,/)
    assert.match(remove, /accounts\.permissionDeniedDeletePlanKeptSuffix/)
    const clear = block(panel, 'async function clearPermissionDenied(', '\n}\n')
    assert.match(clear, /planDeniedAccounts\(confirmed, permissionDeniedViews\.value\)/)
    assert.match(clear, /accounts\.permissionDeniedClearPlan/)
  })
  test('需要验证账号汇总块的“清除记录并解除暂停”与“403 单个模型需要验证”每行的“清除”同样写明会连同试用档记录一起清', () => {
    const lift = block(panel, 'async function liftVerifyRequired(', '\n}\n')
    assert.match(lift, /const plan = planDeniedAccounts\(targets, permissionDeniedViews\.value\)/)
    assert.match(
      lift,
      /tf\('accounts\.verifyRequiredLiftConfirm', \{ count: targets\.length \}\) \+\s*\(plan > 0 \? tf\('accounts\.verifyRequiredLiftPlan', \{ count: plan \}\) : ''\)/,
    )
    assert.match(
      block(panel, 'async function clearVerifyModelAccount(', '\n}\n'),
      /api\.clearPermissionDenied\(\{ account_ids: \[row\.id\] \}\)/,
    )
    assert.match(panel, /:title="t\('accounts\.verifyModelClearRowHelp'\)"/)
    const [zh, en] = messageTexts('accounts.verifyModelClearRowHelp')
    assert.match(zh, /“订阅不含此模型”的条目连同对应的试用档记录一起清除/)
    assert.match(en, /cleared together with the matching trial plan records/)
  })
  test('403 卡片的说明与标题旁提示写明这类条目：不判陈旧、不计入出问题、清除连同试用档记录、重新上传认证文件不清', () => {
    const [zh, en] = messageTexts('accounts.permissionDeniedHelp')
    assert.match(zh, /有试用档记录的这类条目不按 \{hours\} 小时判断陈旧，也不计入“出问题（403）”/)
    assert.match(zh, /“清除”与“清除记录”会连同对应的试用档记录一起清除/)
    assert.match(zh, /重新上传认证文件只清这一行的 403 登记、不清试用档记录/)
    assert.match(zh, /“清除试用档记录”/)
    assert.match(
      en,
      /not judged stale after \{hours\} hours and are not counted in "Problems \(403\)"/,
    )
    assert.match(en, /"Clear records" also clear the matching trial plan records/)
    assert.match(en, /keeps the trial plan records/)
    assert.match(en, /"Clear trial plan records"/)
    for (const text of messageTexts('accounts.permissionDeniedHintPlan'))
      assert.match(text, /订阅不含此模型|Subscription excludes model/)
    assert.match(
      block(panel, 'const permissionDeniedHasPlan = computed(', '\n)\n'),
      /permissionDeniedListed\.value\.some\(permissionDeniedPlan\)/,
    )
    assert.match(
      panel,
      /permissionDeniedHasPlan\s*\?\s*'accounts\.permissionDeniedHintPlan'\s*:\s*'accounts\.permissionDeniedHint'/,
    )
  })
  test('批量清除试用档记录中途失败时写明已清除多少；off 时悬停换成不含“不再派”的说明', () => {
    const bulk = block(panel, 'async function clearSelectedPlanLimits(', '\n}\n')
    assert.match(bulk, /clearPlanLimitsInChunks\(/)
    assert.match(bulk, /accounts\.planClearPartial/)
    assert.match(panel, /planTagTooltip\(account, clock\.value, planInactive\.value,/)
    assert.match(
      panel,
      /planInactive\s*\?\s*'accounts\.planDeniedTagHelpOff'\s*:\s*'accounts\.planDeniedTagHelp'/,
    )
    assert.match(panel, /t\('accounts\.planTrialCountHelpOff'\)/)
    assert.match(modelsTable, /off \? 'models\.planLimitedHelpOff' : 'models\.planLimitedHelp'/)
  })
  test('新加的文字中英文都有', () => {
    for (const key of [
      'accounts.permissionDeniedClearPlan',
      'accounts.verifyRequiredLiftPlan',
      'accounts.permissionDeniedHintPlan',
      'accounts.permissionDeniedDeletePlanKeptSuffix',
      'accounts.permissionDeniedDeleteAllPlan',
      'accounts.permissionDeniedDeleteStaleAndPlan',
      'accounts.planClearPartial',
      'accounts.planRecordTag',
      'accounts.planRecordHelp',
      'accounts.planRecordHelpOff',
      'accounts.planTrialHelpOff',
      'accounts.planRecorded',
      'accounts.planReleased',
      'accounts.planDeniedTagHelpOff',
      'accounts.planTrialCountHelpOff',
      'models.planLimitedHelpOff',
    ])
      assert.equal(i18nSource.split(`'${key}':`).length - 1, 2, key)
  })
})
