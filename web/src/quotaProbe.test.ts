import assert from 'node:assert/strict'
import { describe, test } from 'node:test'
import {
  quotaProbeAwaiting,
  quotaProbeLabelKey,
  quotaProbeLimitMax,
  quotaProbeLimitValid,
  quotaProbePoolLabel,
  quotaProbeRemaining,
  quotaProbeSection,
} from './quotaProbe.ts'

// 额度试探的页面规则（npm test）：并发数的校验（0（关闭）到 4 的整数，与服务端的 QUOTA_PROBE_LIMIT 校验一致）；
// 侧栏的行前缀、号池标签、所在的号池块与暂停中的剩余时间

describe('quotaProbeLimitValid', () => {
  test('0 到 4 的整数可以保存', () => {
    for (const value of [0, 1, 2, 3, 4])
      assert.equal(quotaProbeLimitValid(value), true, String(value))
    assert.equal(quotaProbeLimitMax, 4)
  })
  test('超出范围、小数与非数字不能保存', () => {
    for (const value of [-1, 5, 100, 1.5, Number.NaN, '1', '', null]) {
      assert.equal(quotaProbeLimitValid(value), false, String(value))
    }
  })
  test('旧版服务端不返回时不校验', () => {
    assert.equal(quotaProbeLimitValid(undefined), true)
  })
})

describe('quotaProbeLabelKey', () => {
  test('按入口与状态取行前缀：学习期为额度学习，暂停与试探中为额度暂停', () => {
    assert.equal(
      quotaProbeLabelKey({ pool: 'normal', state: 'learning' }),
      'app.quotaProbeLearningModel',
    )
    assert.equal(
      quotaProbeLabelKey({ pool: 'normal', state: 'paused' }),
      'app.quotaProbePausedModel',
    )
    assert.equal(
      quotaProbeLabelKey({ pool: 'normal', state: 'probing' }),
      'app.quotaProbePausedModel',
    )
    assert.equal(
      quotaProbeLabelKey({ pool: 'ultra', state: 'learning' }),
      'app.ultraQuotaProbeLearningModel',
    )
    assert.equal(
      quotaProbeLabelKey({ pool: 'ultra', state: 'probing' }),
      'app.ultraQuotaProbePausedModel',
    )
    assert.equal(
      quotaProbeLabelKey({ pool: 'pro', state: 'learning' }),
      'app.proQuotaProbeLearningModel',
    )
    assert.equal(
      quotaProbeLabelKey({ pool: 'pro', state: 'paused' }),
      'app.proQuotaProbePausedModel',
    )
  })
})

describe('quotaProbePoolLabel 与 quotaProbeSection', () => {
  const t = (key: string) => (key === 'app.quotaProbePoolNormal' ? '默认地址' : key)
  test('默认地址按界面语言，/pro、/ultra 照写', () => {
    assert.equal(quotaProbePoolLabel({ pool: 'normal' }, t), '默认地址')
    assert.equal(quotaProbePoolLabel({ pool: 'pro' }, t), '/pro')
    assert.equal(quotaProbePoolLabel({ pool: 'ultra' }, t), '/ultra')
  })
  test('按入口写在对应号池的 Worker 行下面', () => {
    assert.equal(quotaProbeSection({ pool: 'normal' }), 'normal')
    assert.equal(quotaProbeSection({ pool: 'ultra' }), 'ultra')
    assert.equal(quotaProbeSection({ pool: 'pro' }), 'pro')
  })
})

describe('quotaProbeRemaining 与 quotaProbeAwaiting', () => {
  const until = '2026-12-10T15:05:40Z'
  const untilMs = Date.parse(until)
  test('暂停中按恢复时刻与服务端时钟向上取整到秒', () => {
    assert.equal(quotaProbeRemaining({ state: 'paused', until }, untilMs - 86_200, Date.parse), 87)
    assert.equal(
      quotaProbeRemaining(
        { state: 'paused', until },
        untilMs - 86_200,
        (time) => Date.parse(time) - 2000,
      ),
      85,
    )
    assert.equal(quotaProbeAwaiting({ state: 'paused', until }, untilMs - 1, Date.parse), false)
  })
  test('过了恢复时刻、没有或认不出恢复时刻时等下一个请求试探', () => {
    assert.equal(quotaProbeAwaiting({ state: 'paused', until }, untilMs, Date.parse), true)
    assert.equal(quotaProbeAwaiting({ state: 'paused' }, untilMs, Date.parse), true)
    assert.equal(quotaProbeRemaining({ state: 'paused', until: 'bad' }, untilMs, Date.parse), null)
  })
  test('学习期与试探中不按暂停显示', () => {
    assert.equal(
      quotaProbeRemaining({ state: 'learning', until }, untilMs - 1_000, Date.parse),
      null,
    )
    assert.equal(
      quotaProbeAwaiting({ state: 'probing', until }, untilMs + 1_000, Date.parse),
      false,
    )
    assert.equal(
      quotaProbeAwaiting({ state: 'learning', until }, untilMs + 1_000, Date.parse),
      false,
    )
  })
})
