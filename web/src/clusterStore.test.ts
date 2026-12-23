import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { afterEach, beforeEach, describe, mock, test } from 'node:test'
import { effectScope, type EffectScope } from 'vue'
import './testAlias.ts'

// 多服务器页面状态的测试：单机只问一次摘要，主控上读节点列表，主控模式在别处关闭时发现得了

Object.assign(globalThis, {
  window: globalThis,
  document: { visibilityState: 'visible', documentElement: {} },
})
const { useCluster, clusterErrorText, alertText } = await import('./clusterStore.ts')
const { ClusterApiError } = await import('./cluster.ts')
const { requireController } = await import('./nodeGuard.ts')
const { useI18n } = await import('./i18n.ts')
const { clusterZhCN } = await import('./i18n-cluster.ts')

const realFetch = globalThis.fetch
let paths: string[] = []
let routes: Record<string, () => Response | Promise<Response>> = {}
let scope: EffectScope

const missing = () => new Response('404 page not found', { status: 404 })
const controller = () => Response.json({ mode: 'controller', controller_id: 'c-1', nodes: 1 })
const list = (name: string) => () => Response.json({ nodes: [{ name }], alerts: [] })
// settle 等在途的请求与它们的后续跑完（setImmediate 不受假时钟影响）
const settle = async () => {
  for (let i = 0; i < 5; i += 1) await new Promise((resolve) => setImmediate(resolve))
}

beforeEach(() => {
  mock.timers.enable({ apis: ['setTimeout', 'setInterval'] })
  paths = []
  globalThis.fetch = (async (path: string) => {
    paths.push(path)
    return (routes[path] ?? missing)()
  }) as typeof fetch
  scope = effectScope()
})
afterEach(() => {
  scope.stop()
  mock.timers.reset()
  globalThis.fetch = realFetch
})

describe('useCluster', () => {
  test('单机：只问一次摘要，之后没有请求（D41）', async () => {
    routes = {}
    let off = 0
    const cluster = scope.run(() => useCluster(() => (off += 1)))!
    assert.equal(cluster.resolved.value, false)
    await cluster.load()
    assert.deepEqual([cluster.mode.value, cluster.resolved.value], ['off', true])
    cluster.onEvent()
    await cluster.refresh()
    mock.timers.tick(10 * 60_000)
    await settle()
    assert.deepEqual(paths, ['/api/cluster/summary'])
    assert.equal(off, 0)
  })
  test('主控：读节点列表，事件每秒至多刷新一次，平时每 30 秒一次', async () => {
    routes = { '/api/cluster/summary': controller, '/api/cluster/nodes': list('n1') }
    const cluster = scope.run(() => useCluster(() => {}))!
    await cluster.load()
    assert.equal(cluster.mode.value, 'controller')
    assert.equal(cluster.nodes.value?.nodes[0]?.name, 'n1')
    const count = () => paths.filter((path) => path === '/api/cluster/nodes').length
    assert.equal(count(), 1)
    for (let i = 0; i < 5; i += 1) cluster.onEvent()
    await settle()
    assert.equal(count(), 2)
    mock.timers.tick(1000)
    await settle()
    assert.equal(count(), 3)
    mock.timers.tick(29_000)
    await settle()
    assert.equal(count(), 4)
    // 页面关掉时还有一次等着的刷新：同样不再读
    cluster.onEvent()
    cluster.onEvent()
    await settle()
    assert.equal(count(), 5)
    scope.stop()
    mock.timers.tick(60_000)
    await settle()
    assert.equal(count(), 5)
  })
  test('窗口看不见时不定时刷新，看得见之后照常', async () => {
    routes = { '/api/cluster/summary': controller, '/api/cluster/nodes': list('n1') }
    const cluster = scope.run(() => useCluster(() => {}))!
    await cluster.load()
    const before = paths.length
    Object.assign(document, { visibilityState: 'hidden' })
    try {
      mock.timers.tick(90_000)
      await settle()
      assert.equal(paths.length, before)
    } finally {
      Object.assign(document, { visibilityState: 'visible' })
    }
    mock.timers.tick(30_000)
    await settle()
    assert.deepEqual(paths.slice(before), ['/api/cluster/nodes'])
  })
  test('在途时再要求刷新：结束后再读一次，用后一次的', async () => {
    let release: (value: Response) => void = () => {}
    routes = { '/api/cluster/summary': controller, '/api/cluster/nodes': list('n1') }
    const cluster = scope.run(() => useCluster(() => {}))!
    await cluster.load()
    routes['/api/cluster/nodes'] = () => new Promise<Response>((resolve) => (release = resolve))
    const first = cluster.refresh()
    const second = cluster.refresh()
    routes['/api/cluster/nodes'] = list('new')
    release(list('old')())
    await Promise.all([first, second])
    assert.equal(cluster.nodes.value?.nodes[0]?.name, 'new')
  })
  test('主控模式在别处关闭：节点接口 404 之后重新看摘要，按单机处理', async () => {
    routes = { '/api/cluster/summary': controller, '/api/cluster/nodes': list('n1') }
    const off: boolean[] = []
    const cluster = scope.run(() => useCluster((here) => off.push(here)))!
    await cluster.load()
    routes = {}
    await cluster.refresh()
    assert.deepEqual([cluster.mode.value, cluster.nodes.value, off], ['off', null, [false]])
    const before = paths.length
    mock.timers.tick(60_000)
    await settle()
    assert.equal(paths.length, before)
  })
  test('查看节点的请求发现已经不是主控：马上按摘要处理，不等刷新节点列表，只通知一次', async () => {
    routes = { '/api/cluster/summary': controller, '/api/cluster/nodes': list('n1') }
    const off: boolean[] = []
    const cluster = scope.run(() => useCluster((here) => off.push(here)))!
    await cluster.load()
    await requireController()
    assert.deepEqual([cluster.mode.value, off], ['controller', []])
    routes['/api/cluster/summary'] = () => Response.json({ mode: 'node', node_id: 'n-1' })
    await assert.rejects(requireController())
    await assert.rejects(requireController())
    assert.deepEqual([cluster.summary.value.mode, cluster.nodes.value], ['node', null])
    assert.deepEqual(off, [false])
    const before = paths.length
    mock.timers.tick(60_000)
    await settle()
    assert.equal(paths.length, before)
  })
  test('节点接口一时出错：模式不变，旧列表照常显示，写明错误', async () => {
    routes = { '/api/cluster/summary': controller, '/api/cluster/nodes': list('n1') }
    const cluster = scope.run(() => useCluster(() => {}))!
    await cluster.load()
    routes['/api/cluster/nodes'] = () =>
      Response.json({ error: { code: 'x', message: '坏了' } }, { status: 500 })
    await cluster.refresh()
    assert.equal(cluster.mode.value, 'controller')
    assert.equal(cluster.nodes.value?.nodes.length, 1)
    assert.equal(cluster.error.value, '坏了')
  })
  test('这个页面关闭主控模式', async () => {
    routes = { '/api/cluster/summary': controller, '/api/cluster/nodes': list('n1') }
    const off: boolean[] = []
    const cluster = scope.run(() => useCluster((here) => off.push(here)))!
    await cluster.load()
    cluster.turnedOff()
    assert.deepEqual([cluster.mode.value, cluster.nodes.value, off], ['off', null, [true]])
  })
  test('关闭时正在读节点列表：之后到的列表不采用', async () => {
    let release: (value: Response) => void = () => {}
    routes = { '/api/cluster/summary': controller, '/api/cluster/nodes': list('n1') }
    const cluster = scope.run(() => useCluster(() => {}))!
    await cluster.load()
    routes['/api/cluster/nodes'] = () => new Promise<Response>((resolve) => (release = resolve))
    const reading = cluster.refresh()
    cluster.turnedOff()
    release(list('late')())
    await reading
    assert.deepEqual([cluster.mode.value, cluster.nodes.value], ['off', null])
  })
})

describe('说明的语言', () => {
  test('中文界面用服务端的说明，没有时按代码', () => {
    assert.equal(
      alertText({ code: 'clock_skew', node: 'n-1', message: '节点时钟偏差 3 秒' }),
      '节点时钟偏差 3 秒',
    )
    assert.equal(alertText({ code: 'clock_skew', node: 'n-1', message: '' }), '节点时钟有偏差')
    assert.equal(
      clusterErrorText(new ClusterApiError('具体的说明', 409, 'cluster_node_busy')),
      '具体的说明',
    )
    assert.equal(clusterErrorText(new TypeError('fetch failed')), '服务离线')
  })
  test('其他语言：译文后面照写服务端说明里的原因，别处看得到的不重复', () => {
    const { setLocale } = useI18n()
    setLocale('en')
    try {
      const warning = (message: string) =>
        alertText({ code: 'controller_warning', node: '', message })
      assert.equal(
        warning('归属表里有读不出来的节点记录'),
        'The controller has a notice that needs attention: 归属表里有读不出来的节点记录',
      )
      assert.equal(warning(''), 'The controller has a notice that needs attention')
      assert.equal(
        clusterErrorText(
          new ClusterApiError('获取主机密钥失败：连接被拒绝', 502, 'cluster_probe_failed'),
        ),
        'Could not get the host key: 获取主机密钥失败：连接被拒绝',
      )
      assert.equal(
        alertText({ code: 'clock_skew', node: 'n-1', message: '节点时钟偏差 3 秒' }),
        "The node's clock is off",
      )
      assert.equal(alertText({ code: 'later', node: '', message: '新的告警' }), '新的告警')
    } finally {
      setLocale('zh-CN')
    }
  })
  test('说明里带原因的错误与告警都照写原因：对着服务端拼说明的地方核对', () => {
    const read = (file: string) =>
      readFileSync(new URL(`../../internal/app/${file}`, import.meta.url), 'utf8')
    const { setLocale } = useI18n()
    setLocale('en')
    try {
      // 错误：说明是拼出来的（字符串接变量）
      const errors = [
        ...read('cluster_nodes_api.go').matchAll(/code: "(cluster_\w+)",\s*message: "[^"]*" \+/g),
      ].map((match) => match[1]!)
      assert.ok(errors.length >= 5, errors.join())
      // detailed 为译文后面照写说明的代码
      const detailed = (prefix: string, textOf: (code: string) => string) =>
        Object.keys(clusterZhCN)
          .filter((key) => key.startsWith(prefix))
          .map((key) => key.slice(prefix.length))
          .filter((code) => textOf(code).endsWith(': 原因'))
      const shown = detailed('cluster.err.', (code) =>
        clusterErrorText(new ClusterApiError('原因', 400, code)),
      )
      for (const code of errors) assert.ok(shown.includes(code), code)
      assert.deepEqual(shown.sort(), [
        'cluster_internal',
        'cluster_key_failed',
        'cluster_node_accounts_unknown',
        'cluster_node_bad_gateway',
        'cluster_node_busy',
        'cluster_node_exists',
        'cluster_node_input',
        'cluster_node_not_ready',
        'cluster_node_unreachable',
        'cluster_probe_failed',
        'cluster_target_local',
      ])
      assert.deepEqual(
        detailed('cluster.alert.', (code) =>
          alertText({ code, node: 'n-1', message: '原因' }),
        ).sort(),
        [
          'controller_warning',
          'node_bad_status',
          'node_inert',
          'other_controller_removed',
          'proto_mismatch',
          'version_mismatch',
        ],
      )
    } finally {
      setLocale('zh-CN')
    }
  })
})
