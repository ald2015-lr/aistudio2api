import assert from 'node:assert/strict'
import { test } from 'node:test'
import { uncheckedStart } from './proxyPool.ts'

// 上次“检查全部端口”没查完时，从没查到的第一个端口接着查
test('uncheckedStart returns where an unfinished port check continues', () => {
  const pool = { port_start: 10001, port_end: 12000 }
  const check = {
    running: false,
    started_at: '2027-01-02T10:04:00Z',
    total: 2000,
    done: 1391,
    ok: 1391,
    distinct_ips: 1391,
    unchecked: 609,
    unchecked_from: 11392,
  }
  assert.equal(uncheckedStart(check, pool), 11392)
  // 没有检查过、正在检查、都查完、旧版服务端没有这两个字段：不能接着查
  assert.equal(uncheckedStart(null, pool), 0)
  assert.equal(uncheckedStart({ ...check, running: true }, pool), 0)
  assert.equal(uncheckedStart({ ...check, unchecked: 0, unchecked_from: 0 }, pool), 0)
  const { unchecked, unchecked_from, ...old } = check
  assert.equal(unchecked + unchecked_from, 12001)
  assert.equal(uncheckedStart(old, pool), 0)
  // 端口段改过、不再包含它：不能接着查
  assert.equal(uncheckedStart(check, { port_start: 10001, port_end: 11000 }), 0)
  assert.equal(uncheckedStart(check, { port_start: 11500, port_end: 12000 }), 0)
})
