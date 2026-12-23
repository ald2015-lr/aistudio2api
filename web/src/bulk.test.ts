import assert from 'node:assert/strict'
import { afterEach, describe, test } from 'node:test'
import './testAlias.ts'
import type { Account } from '@/types'
import { setClusterNode } from './clusterView.ts'

// 批量账户操作的测试（npm test）：换了要查看的服务器之后，剩下的账户不再处理

const { emptyBulkState, runBulk, runChunkedBulk } = await import('./bulk.ts')

const accounts = Array.from({ length: 7 }, (_, index) => ({
  id: `a${index}`,
  label: `a${index}@example.com`,
})) as Account[]

afterEach(() => setClusterNode(''))

describe('批量操作', () => {
  test('逐个处理：做到一半换了服务器，不再领取新的', async () => {
    const state = emptyBulkState()
    const done: string[] = []
    await runBulk(state, 'disable', accounts, 2, async ({ id }) => {
      done.push(id)
      if (id === 'a2') setClusterNode('n-1')
    })
    assert.deepEqual(done, ['a0', 'a1', 'a2'])
    assert.equal(state.running, false)
  })
  test('分批处理：同样', async () => {
    const state = emptyBulkState()
    const done: string[] = []
    await runChunkedBulk(state, 'enable', accounts, 3, async (chunk) => {
      done.push(...chunk.map(({ id }) => id))
      setClusterNode('')
      return { succeeded: chunk.length, failures: [] }
    })
    assert.deepEqual(done, ['a0', 'a1', 'a2'])
    assert.equal(state.running, false)
  })
  test('没有换服务器：全部做完', async () => {
    const state = emptyBulkState()
    await runBulk(state, 'disable', accounts, 2, async () => {})
    assert.equal(state.succeeded, 7)
    await runChunkedBulk(state, 'enable', accounts, 3, async (chunk) => ({
      succeeded: chunk.length,
      failures: [],
    }))
    assert.equal(state.succeeded, 7)
  })
})
