import assert from 'node:assert/strict'
import { describe, test } from 'node:test'
import {
  overloadLabelKey,
  overloadPauseAwaiting,
  overloadPauseRemaining,
} from './overloadStatus.ts'

// 模型过载刹车状态显示的测试（npm test）：暂停中按恢复时刻与服务端时钟换算剩余秒数，过了恢复时刻按“等下一个请求试探”显示

const until = '2026-12-07T15:00:30Z'
const untilMs = Date.parse(until)
// 服务端时钟比本机快 2 秒时，服务端时刻换算成本机时刻要减 2 秒
const skewed = (time: string) => Date.parse(time) - 2000

describe('overloadPauseRemaining', () => {
  test('暂停中按恢复时刻向上取整到秒', () => {
    assert.equal(
      overloadPauseRemaining({ state: 'paused', until }, untilMs - 12_300, Date.parse),
      13,
    )
    assert.equal(overloadPauseRemaining({ state: 'paused', until }, untilMs - 12_300, skewed), 11)
  })
  test('到期后为 0 或负数', () => {
    assert.equal(overloadPauseRemaining({ state: 'paused', until }, untilMs, Date.parse), 0)
    assert.ok(
      (overloadPauseRemaining({ state: 'paused', until }, untilMs + 5_000, Date.parse) ?? 1) < 0,
    )
  })
  test('不是暂停中、没有或认不出恢复时刻时为 null', () => {
    assert.equal(
      overloadPauseRemaining({ state: 'probing', until }, untilMs - 1_000, Date.parse),
      null,
    )
    assert.equal(overloadPauseRemaining({ state: 'hot' }, untilMs, Date.parse), null)
    assert.equal(overloadPauseRemaining({ state: 'paused' }, untilMs, Date.parse), null)
    assert.equal(
      overloadPauseRemaining({ state: 'paused', until: 'bad' }, untilMs, Date.parse),
      null,
    )
  })
})

describe('overloadPauseAwaiting', () => {
  test('暂停中、恢复时刻未到：不是等试探', () => {
    assert.equal(overloadPauseAwaiting({ state: 'paused', until }, untilMs - 1, Date.parse), false)
  })
  test('暂停中、已过恢复时刻（状态没有变化、不重推）：等下一个请求试探', () => {
    assert.equal(overloadPauseAwaiting({ state: 'paused', until }, untilMs, Date.parse), true)
    assert.equal(
      overloadPauseAwaiting({ state: 'paused', until }, untilMs + 9 * 60_000, Date.parse),
      true,
    )
    assert.equal(overloadPauseAwaiting({ state: 'paused' }, untilMs, Date.parse), true)
  })
  test('试探中与只收紧不按暂停显示', () => {
    assert.equal(
      overloadPauseAwaiting({ state: 'probing', until }, untilMs + 1_000, Date.parse),
      false,
    )
    assert.equal(overloadPauseAwaiting({ state: 'hot' }, untilMs + 1_000, Date.parse), false)
  })
})

describe('overloadLabelKey', () => {
  test('刹车中（暂停、试探）按分区写“过载刹车”', () => {
    assert.equal(overloadLabelKey({ state: 'paused', partition: 'normal' }), 'app.overloadModel')
    assert.equal(
      overloadLabelKey({ state: 'probing', partition: 'ultra' }),
      'app.ultraOverloadModel',
    )
    assert.equal(overloadLabelKey({ state: 'paused', partition: 'pro' }), 'app.proOverloadModel')
  })
  test('只收紧时过载中的键按分区写“过载收紧”，不写“刹车”', () => {
    assert.equal(overloadLabelKey({ state: 'hot', partition: 'normal' }), 'app.overloadHotModel')
    assert.equal(
      overloadLabelKey({ state: 'hot', partition: 'ultra' }),
      'app.ultraOverloadHotModel',
    )
    assert.equal(overloadLabelKey({ state: 'hot', partition: 'pro' }), 'app.proOverloadHotModel')
  })
})
