import assert from 'node:assert/strict'
import { afterEach, beforeEach, describe, mock, test } from 'node:test'
import {
  controllerClock,
  elapsedSecondsSince,
  resetServerClock,
  serverNow,
  serverTime,
  syncServerClock,
} from './serverClock.ts'

// 服务端时钟的测试（npm test）：查看节点时有两台服务器的时钟，各估计各的

const NOW = 1_800_000_000_000
const at = (offset: number) => new Date(NOW + offset).toISOString()

beforeEach(() => {
  mock.timers.enable({ apis: ['Date'], now: NOW })
  resetServerClock()
  controllerClock.reset()
})
afterEach(() => mock.timers.reset())

describe('服务端时钟', () => {
  test('取最近 10 份里最大的差；没有样本、没有 time 或写法不对时不变', () => {
    assert.equal(serverNow(), NOW)
    syncServerClock(undefined)
    syncServerClock('x')
    assert.equal(serverNow(), NOW)
    syncServerClock(at(5000))
    for (let i = 0; i < 9; i += 1) syncServerClock(at(4000))
    assert.equal(serverNow(), NOW + 5000)
    assert.equal(serverTime(at(5000)), NOW)
    syncServerClock(at(4000))
    assert.equal(serverNow(), NOW + 4000)
  })
  test('换了服务器之后重新估计：原来那台的样本一份都不留', () => {
    for (let i = 0; i < 10; i += 1) syncServerClock(at(20_000))
    resetServerClock()
    assert.equal(serverNow(), NOW)
    syncServerClock(at(-1000))
    assert.equal(serverNow(), NOW - 1000)
  })
  test('主控的时钟另外估计：查看的节点快 10 分钟时，主控的步骤照样按主控的时钟算', () => {
    controllerClock.sync(NOW - 2000)
    syncServerClock(at(600_000))
    assert.equal(elapsedSecondsSince(at(-62_000), NOW, controllerClock), 60)
    assert.equal(elapsedSecondsSince(at(540_000), NOW), 60)
    resetServerClock()
    assert.equal(controllerClock.offset(), -2000)
  })
})
