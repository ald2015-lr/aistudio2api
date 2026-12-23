import assert from 'node:assert/strict'
import { afterEach, beforeEach, describe, test } from 'node:test'
import { setFlagsFromString } from 'node:v8'
import { runInNewContext } from 'node:vm'
import { ClusterApiError, clusterApi, type ClusterAddInput } from './cluster.ts'
import { setClusterNode } from './clusterView.ts'
import { controllerClock } from './serverClock.ts'

// 多服务器接口请求的测试（9.9）：不带 X-Cluster-Node，带密码与令牌的请求不缓存，请求正文返回之后不留引用

interface Call {
  path: string
  init: RequestInit | undefined
}

const realFetch = globalThis.fetch
let calls: Call[] = []
let answer: () => Response = () => Response.json({})

beforeEach(() => {
  calls = []
  answer = () => Response.json({})
  globalThis.fetch = (async (path: string, init?: RequestInit) => {
    calls.push({ path, init })
    return answer()
  }) as typeof fetch
  setClusterNode('n-0a1b')
})
afterEach(() => {
  globalThis.fetch = realFetch
  setClusterNode('')
})

function addInput(password: string): ClusterAddInput {
  return {
    probe_id: 'p-1',
    fingerprint_confirmed: '',
    expected_fingerprint: '',
    user: 'root',
    password,
    name: '',
    install_dir: '/opt/aistudio2api',
    capacity_override: 0,
    auto_assign: false,
    disable_root_password_login: false,
    ufw_controller_only: false,
    plaintext_ack: false,
    fingerprint_unverified_ack: false,
    controller_ip_changes: false,
  }
}

const retryInput = {
  password: 'x',
  probe_id: '',
  fingerprint_confirmed: '',
  expected_fingerprint: '',
  plaintext_ack: false,
}

// requests 为每个方法一次，与它的请求方法、路径、缓存方式
const requests: Record<
  keyof typeof clusterApi,
  [run: () => Promise<unknown>, method: string, path: string, cache: string]
> = {
  summary: [() => clusterApi.summary(), 'GET', '/api/cluster/summary', 'default'],
  mode: [() => clusterApi.mode(), 'GET', '/api/cluster/summary', 'no-store'],
  nodes: [() => clusterApi.nodes(), 'GET', '/api/cluster/nodes', 'default'],
  node: [() => clusterApi.node('n-1'), 'GET', '/api/cluster/nodes/n-1', 'default'],
  probe: [
    () => clusterApi.probe({ host: 'node1.example.com', ssh_port: 22 }),
    'POST',
    '/api/cluster/nodes/probe',
    'default',
  ],
  add: [() => clusterApi.add(addInput('x')), 'POST', '/api/cluster/nodes', 'no-store'],
  retry: [
    () => clusterApi.retry('n-1', retryInput),
    'POST',
    '/api/cluster/nodes/n-1/provision/retry',
    'no-store',
  ],
  restart: [() => clusterApi.restart('n-1'), 'POST', '/api/cluster/nodes/n-1/restart', 'default'],
  remove: [
    () => clusterApi.remove('n-1', { wipe: true, force: false }),
    'DELETE',
    '/api/cluster/nodes/n-1?wipe=1',
    'default',
  ],
  reveal: [
    () => clusterApi.reveal('n-1'),
    'POST',
    '/api/cluster/nodes/n-1/reveal-admin',
    'no-store',
  ],
  setCapacity: [
    () => clusterApi.setCapacity('n-1', 48),
    'PUT',
    '/api/cluster/nodes/n-1/capacity',
    'default',
  ],
  settings: [() => clusterApi.settings(), 'GET', '/api/cluster/settings', 'default'],
  saveSettings: [
    () => clusterApi.saveSettings({ browser_nice: 7 }),
    'PUT',
    '/api/cluster/settings',
    'default',
  ],
  sync: [() => clusterApi.sync(), 'POST', '/api/cluster/settings/sync', 'default'],
}

describe('clusterApi（9.9）', () => {
  test('9.9 查看节点时也从不带节点的请求头与参数；添加、重试、显示直连地址不缓存', async () => {
    assert.deepEqual(Object.keys(requests).sort(), Object.keys(clusterApi).sort())
    for (const [name, [run, method, path, cache]] of Object.entries(requests)) {
      calls = []
      await run()
      assert.equal(calls.length, 1, name)
      const { path: got, init } = calls[0]!
      assert.equal(got, path, name)
      assert.equal(init?.method ?? 'GET', method, name)
      assert.equal(init?.cache ?? 'default', cache, name)
      const headers = new Headers(init?.headers)
      assert.equal(headers.has('X-Cluster-Node'), false, name)
      assert.equal(headers.has('Content-Type'), init?.body !== undefined, name)
    }
  })
  test('9.9 请求正文', async () => {
    await clusterApi.setCapacity('n-1', 0)
    assert.equal(calls[0]!.init?.body, '{"override":0}')
    await clusterApi.remove('n/1', { wipe: false, force: true })
    assert.equal(calls[1]!.path, '/api/cluster/nodes/n%2F1?wipe=0&force=1')
  })
  test('9.9 添加返回之后不留请求正文的引用', async () => {
    const password = `sentinel ${Math.random()}`
    const before = JSON.stringify(
      Object.entries(clusterApi).map(([key, value]) => [key, typeof value]),
    )
    let held: WeakRef<RequestInit> | undefined
    let sent = ''
    globalThis.fetch = (async (_path: string, init: RequestInit) => {
      held = new WeakRef(init)
      sent = String(init.body)
      return Response.json({ node_id: 'n-1', state: 'provisioning' }, { status: 202 })
    }) as typeof fetch
    const result = await clusterApi.add(addInput(password))
    assert.deepEqual(result, { node_id: 'n-1', state: 'provisioning' })
    assert.equal((JSON.parse(sent) as ClusterAddInput).password, password)
    assert.equal(
      JSON.stringify(Object.entries(clusterApi).map(([key, value]) => [key, typeof value])),
      before,
    )
    // 真的收一次垃圾：装着正文的 init 没有别处引用
    setFlagsFromString('--expose-gc')
    const gc = runInNewContext('gc') as () => void
    for (let round = 0; round < 10 && held?.deref() !== undefined; round += 1) {
      await new Promise((resolve) => setImmediate(resolve))
      gc()
    }
    assert.equal(held?.deref(), undefined)
  })
  test('错误带状态码、错误码与说明；不是 JSON 时按状态行', async () => {
    answer = () =>
      Response.json(
        { error: { code: 'cluster_node_busy', message: '集群：节点 n1 正在重启，稍后再试' } },
        { status: 409 },
      )
    await assert.rejects(clusterApi.restart('n-1'), (error) => {
      assert.ok(error instanceof ClusterApiError)
      assert.deepEqual(
        [error.status, error.code, error.message],
        [409, 'cluster_node_busy', '集群：节点 n1 正在重启，稍后再试'],
      )
      return true
    })
    answer = () => new Response('404 page not found', { status: 404 })
    await assert.rejects(clusterApi.nodes(), (error) => {
      assert.ok(error instanceof ClusterApiError)
      assert.deepEqual([error.status, error.code, error.message], [404, '', 'HTTP 404'])
      return true
    })
  })
  test('问现在的模式（查看节点时用）：只有 404 与写明的才算数，问不到时抛错', async () => {
    answer = () => new Response('404 page not found', { status: 404 })
    assert.deepEqual(await clusterApi.mode(), { mode: 'off' })
    answer = () => Response.json({ mode: 'controller', controller_id: 'c-1', nodes: 2 })
    assert.equal((await clusterApi.mode()).mode, 'controller')
    for (const status of [401, 500, 502]) {
      answer = () => new Response('x', { status })
      await assert.rejects(clusterApi.mode(), (error: ClusterApiError) => error.status === status)
    }
    answer = () => new Response('<html>')
    await assert.rejects(clusterApi.mode(), SyntaxError)
    answer = () => {
      throw new TypeError('fetch failed')
    }
    await assert.rejects(clusterApi.mode(), TypeError)
  })
  test('主控的时钟按每次回答的 Date 响应头估计，出错的回答也算，没有这个头时不变', async (t) => {
    const now = 1_800_000_000_000
    t.mock.timers.enable({ apis: ['Date'], now })
    controllerClock.reset()
    const dated = (offset: number, status = 200) =>
      Response.json({}, { status, headers: { Date: new Date(now + offset).toUTCString() } })
    answer = () => dated(-60_000)
    await clusterApi.nodes()
    assert.equal(controllerClock.offset(), -60_000)
    answer = () => dated(-59_000, 500)
    await assert.rejects(clusterApi.nodes())
    assert.equal(controllerClock.offset(), -59_000)
    answer = () => Response.json({})
    await clusterApi.nodes()
    assert.equal(controllerClock.offset(), -59_000)
    controllerClock.reset()
  })
  test('摘要：404、连不上、回答不是 JSON 都算单机，不抛错也不写控制台', async (t) => {
    const errors = t.mock.method(console, 'error', () => {})
    const warnings = t.mock.method(console, 'warn', () => {})
    answer = () => new Response('404 page not found', { status: 404 })
    assert.deepEqual(await clusterApi.summary(), { mode: 'off' })
    answer = () => new Response('<html>')
    assert.deepEqual(await clusterApi.summary(), { mode: 'off' })
    answer = () => {
      throw new TypeError('fetch failed')
    }
    assert.deepEqual(await clusterApi.summary(), { mode: 'off' })
    answer = () => Response.json({ mode: 'controller', controller_id: 'c-1', nodes: 0 })
    assert.deepEqual(await clusterApi.summary(), {
      mode: 'controller',
      controllerID: 'c-1',
      nodes: 0,
    })
    assert.equal(errors.mock.callCount() + warnings.mock.callCount(), 0)
  })
})
