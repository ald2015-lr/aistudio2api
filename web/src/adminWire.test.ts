import assert from 'node:assert/strict'
import { describe, test } from 'node:test'
import { adminEventsURL, parseAdminEvent, usageExportURL } from './adminWire.ts'

// 事件流与 CSV 下载地址、事件外壳的测试（9.9a）：看本机时与原来 api.ts 里的逐字节相同

const NODE = 'n-0a1b'

describe('地址（9.9a）', () => {
  test('9.9a 看本机：与原来相同', () => {
    assert.equal(adminEventsURL(true, ''), '/api/events?delta=1')
    assert.equal(adminEventsURL(false, ''), '/api/events')
    const query = new URLSearchParams({ from: '2026-12-01', model: 'a&b' })
    assert.equal(usageExportURL(query, ''), '/api/usage/records.csv?from=2026-12-01&model=a%26b')
    assert.equal(usageExportURL(new URLSearchParams(), ''), '/api/usage/records.csv?')
  })
  test('9.9a 查看节点：带上节点，原有的参数照留', () => {
    assert.equal(adminEventsURL(true, NODE), `/api/events?delta=1&cluster_node=${NODE}`)
    assert.equal(adminEventsURL(false, NODE), `/api/events?cluster_node=${NODE}`)
    const query = new URLSearchParams({ from: '2026-12-01', model: 'a&b' })
    const url = new URL(usageExportURL(query, NODE), 'http://127.0.0.1')
    assert.equal(url.pathname, '/api/usage/records.csv')
    assert.deepEqual(
      [...url.searchParams],
      [
        ['from', '2026-12-01'],
        ['model', 'a&b'],
        ['cluster_node', NODE],
      ],
    )
  })
})

describe('parseAdminEvent（9.9a）', () => {
  const parse = (value: unknown) => parseAdminEvent(JSON.stringify(value))
  test('9.9a 认 cluster 事件，node_id 要是字符串', () => {
    const event = { type: 'cluster', data: { node_id: NODE, kind: 'state' } }
    assert.deepEqual(parse(event), event)
    for (const data of [{ node_id: 1, kind: 'state' }, { kind: 'state' }, null, 'x']) {
      assert.equal(parse({ type: 'cluster', data }), undefined, JSON.stringify(data))
    }
  })
  test('原有的事件照旧', () => {
    for (const type of ['status', 'log', 'accounts', 'models', 'cooldowns', 'request']) {
      assert.deepEqual(parse({ type, data: {} }), { type, data: {} })
    }
    const delta = { type: 'accounts_delta', seq: 2, data: { base: 1 } }
    assert.deepEqual(parse(delta), delta)
    for (const bad of [
      { type: 'accounts_delta', data: { base: 1 } },
      { type: 'cooldowns_delta', seq: 2, data: {} },
      { type: 'cooldowns_delta', seq: 2, data: null },
      { type: 'something', data: {} },
      { type: 'status' },
      null,
      1,
    ]) {
      assert.equal(parse(bad), undefined, JSON.stringify(bad))
    }
  })
})
