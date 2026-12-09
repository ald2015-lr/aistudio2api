import assert from 'node:assert/strict'
import { describe, test } from 'node:test'
import { quotaProbeLimitMax, quotaProbeLimitValid } from './quotaProbe.ts'

// 额度试探并发数的校验（npm test）：0（关闭）到 4 的整数，与服务端的 QUOTA_PROBE_LIMIT 校验一致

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
