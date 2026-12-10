import assert from 'node:assert/strict'
import { describe, test } from 'node:test'
import {
  quotaOverviewCarried,
  quotaOverviewShares,
  quotaOverviewState,
  quotaRecoverSeconds,
  type QuotaOverviewShares,
} from './quotaOverview.ts'

// 号池额度一览卡片的纯计算测试（npm test）

const row = (
  available: number,
  cooling: number,
  exhausted: number,
  forbidden: number,
  other: number,
) => ({
  available,
  cooling,
  exhausted,
  forbidden,
  other,
  total: available + cooling + exhausted + forbidden + other,
})

const sum = (shares: QuotaOverviewShares) =>
  Object.values(shares).reduce((a: number, b: number) => a + b, 0)

describe('quotaOverviewShares', () => {
  test('按最大余数法取整，和为 100', () => {
    const shares = quotaOverviewShares(row(2856, 324, 11489, 187, 0))
    assert.equal(sum(shares), 100)
    assert.deepEqual(shares, { available: 19, cooling: 2, exhausted: 78, forbidden: 1, other: 0 })
    for (const sample of [
      row(1, 1, 1, 0, 0),
      row(1, 1, 1, 1, 1),
      row(1, 2, 3, 4, 5),
      row(997, 1, 1, 1, 0),
    ]) {
      assert.equal(sum(quotaOverviewShares(sample)), 100)
    }
  })
  test('三等分时余数相同，按五段的顺序补', () => {
    assert.deepEqual(quotaOverviewShares(row(1, 1, 1, 0, 0)), {
      available: 34,
      cooling: 33,
      exhausted: 33,
      forbidden: 0,
      other: 0,
    })
  })
  test('总数为 0 时都为 0', () => {
    assert.deepEqual(quotaOverviewShares(row(0, 0, 0, 0, 0)), {
      available: 0,
      cooling: 0,
      exhausted: 0,
      forbidden: 0,
      other: 0,
    })
  })
})

describe('quotaRecoverSeconds', () => {
  const at = '2026-12-10T07:00:31Z'
  const atMs = Date.parse(at)
  test('按服务端时钟换算、向上取整', () => {
    assert.equal(quotaRecoverSeconds({ recover_at: at }, atMs - 25_300, Date.parse), 26)
    assert.equal(
      quotaRecoverSeconds({ recover_at: at }, atMs - 25_300, (time) => Date.parse(time) - 2000),
      24,
    )
  })
  test('已过去时为 0；没有或认不出时为 null', () => {
    assert.equal(quotaRecoverSeconds({ recover_at: at }, atMs + 5_000, Date.parse), 0)
    assert.equal(quotaRecoverSeconds({}, atMs, Date.parse), null)
    assert.equal(quotaRecoverSeconds({ recover_at: 'bad' }, atMs, Date.parse), null)
  })
})

describe('quotaOverviewState', () => {
  test('没有运行、还没有结果、已有结果', () => {
    assert.equal(quotaOverviewState({ running: false }), 'notRunning')
    assert.equal(quotaOverviewState({ running: true }), 'pending')
    assert.equal(
      quotaOverviewState({ running: true, generated_at: '2026-12-10T07:00:05Z' }),
      'ready',
    )
  })
})

describe('quotaOverviewCarried', () => {
  test('只有沿用的行带 as_of', () => {
    assert.equal(quotaOverviewCarried({}), false)
    assert.equal(quotaOverviewCarried({ as_of: '2026-12-10T06:58:05Z' }), true)
  })
})
