import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { afterEach, beforeEach, describe, test } from 'node:test'
import './testAlias.ts'
import { NODE_VIEW_CSP, setClusterNode, type ClusterSummary } from './clusterView.ts'

// 管理请求带不带节点的测试（9.3）：真的导入 api.ts，逐个方法看发出去的请求

const { api, openAdminEvents } = await import('./api.ts')
const { onControllerGone } = await import('./nodeGuard.ts')
const { useI18n } = await import('./i18n.ts')

const { t } = useI18n()
const NODE = 'n-0a1b'
const SUMMARY = '/api/cluster/summary'
const realFetch = globalThis.fetch
let calls: { method: string; path: string; headers: Headers; signal: AbortSignal | null }[] = []
// summary 为 GET /api/cluster/summary 的回答，before 在它回答之前执行；csp 为带着节点的请求的回答里的 Content-Security-Policy；
// failure 为带着节点的请求的错误回答（空为成功）；respond 给出其余请求的回答
let summary: () => Response
let before: () => void
let csp: string
let failure: (() => Response) | null
let respond: () => Promise<unknown>
let gone: ClusterSummary[] = []

beforeEach(() => {
  calls = []
  gone = []
  summary = () => Response.json({ mode: 'controller', controller_id: 'c-1', nodes: 1 })
  before = () => {}
  csp = NODE_VIEW_CSP
  failure = null
  respond = async () => ({})
  onControllerGone((next) => gone.push(next))
  globalThis.fetch = (async (path: string, init?: RequestInit) => {
    const headers = new Headers(init?.headers)
    calls.push({ method: init?.method ?? 'GET', path, headers, signal: init?.signal ?? null })
    if (path === SUMMARY) {
      before()
      return summary()
    }
    if (failure !== null && headers.has('X-Cluster-Node')) return failure()
    const body = await respond()
    const local = "frame-ancestors 'none'"
    return Response.json(body, {
      headers: { 'Content-Security-Policy': headers.has('X-Cluster-Node') ? csp : local },
    })
  }) as typeof fetch
})
afterEach(() => {
  globalThis.fetch = realFetch
  setClusterNode('')
})

const sentPaths = () => calls.map(({ method, path }) => `${method} ${path}`)
// viewProven 换到节点并读一次状态：之后的写操作不用先确认回答来自节点，calls 从头记
async function viewProven(): Promise<void> {
  setClusterNode(NODE)
  await api.status()
  calls = []
}

// callAll 把 api 的每个方法调用一次，返回发出的请求
async function callAll(): Promise<typeof calls> {
  calls = []
  for (const [name, method] of Object.entries(api)) {
    if (name === 'usageExportURL') continue
    const run = method as (...args: unknown[]) => Promise<unknown>
    const query = new URLSearchParams({ from: '1' })
    await run(name.startsWith('usage') ? query : 'x', {}).catch(() => {})
  }
  return calls
}

describe('api.ts 的管理请求', () => {
  test('看本机：一个都不带请求头', async () => {
    const sent = await callAll()
    assert.ok(sent.length > 50, String(sent.length))
    assert.ok(sent.every(({ headers }) => !headers.has('X-Cluster-Node')))
    // 单机的页面不多发请求，也不带中止信号
    assert.ok(
      sent.every(({ path, signal }) => path !== SUMMARY && !(signal instanceof AbortSignal)),
    )
  })
  test('9.3 查看节点：资料库之外的都带，资料库的都不带', async () => {
    setClusterNode(NODE)
    const sent = await callAll()
    const vault = sent.filter(({ path }) => path.startsWith('/api/vault'))
    assert.ok(vault.length >= 10, String(vault.length))
    assert.ok(sent.some(({ path }) => path === '/api/accounts/plan-limits/clear'))
    for (const { path, headers } of sent) {
      assert.equal(
        headers.get('X-Cluster-Node'),
        path === SUMMARY || vault.some((call) => call.path === path) ? null : NODE,
        path,
      )
    }
    // 每个写操作的前一个请求都是问摘要，读的都不问
    sent.forEach(({ path, method }, index) => {
      if (path === SUMMARY || path.startsWith('/api/vault')) return
      assert.equal(sent[index - 1]?.path === SUMMARY, method !== 'GET', `${method} ${path}`)
    })
  })
  test('9.8a 等回答的时候换过服务器：抛错，分几步的操作不会接着发到另一台；资料库的不受影响', async () => {
    let resolve: (value: unknown) => void = () => {}
    const answer = new Promise((done) => (resolve = done))
    respond = () => answer
    // 设置页“重新平均分配”的写法：先试算，确认之后再真的执行
    const rebalance = async () => {
      await api.rebalanceProxyPool(true)
      await api.rebalanceProxyPool(false)
    }
    const steps = rebalance()
    const command = api.clearLogs()
    const vault = api.vault()
    setClusterNode(NODE)
    resolve({ moves: 1, unchanged: true })
    await assert.rejects(steps, /view changed/)
    await assert.rejects(command, /view changed/)
    assert.equal((await vault).unchanged, true)
    assert.equal(calls.length, 3)
  })
  test('主控模式在别处关闭：写操作不发，通知页面', async () => {
    await viewProven()
    for (const [answer, mode] of [
      [() => new Response('404 page not found', { status: 404 }), 'off'],
      [() => Response.json({ mode: 'node', node_id: 'n-1' }), 'node'],
    ] as const) {
      summary = answer
      await assert.rejects(api.stopService(), { message: t('nodeView.modeOff') })
      await assert.rejects(api.clearLogs(), { message: t('nodeView.modeOff') })
      assert.deepEqual(
        gone.map((next) => next.mode),
        [mode, mode],
      )
      gone = []
    }
    assert.ok(calls.every(({ path }) => path === SUMMARY))
  })
  test('问不到是不是主控：写操作不发，抛出原来的错误，不当成单机', async () => {
    await viewProven()
    summary = () => new Response('Bad Gateway', { status: 502, statusText: 'Bad Gateway' })
    await assert.rejects(api.stopService(), /Bad Gateway/)
    summary = () => Response.json({ error: { code: 'x', message: '要登录' } }, { status: 401 })
    await assert.rejects(api.stopService(), /要登录/)
    summary = () => {
      throw new TypeError('fetch failed')
    }
    await assert.rejects(api.stopService(), TypeError)
    assert.deepEqual(gone, [])
    assert.ok(calls.every(({ path }) => path === SUMMARY))
  })
  test('问的时候换过服务器：写操作不发', async () => {
    await viewProven()
    before = () => setClusterNode('')
    await assert.rejects(api.stopService(), /view changed/)
    assert.deepEqual(
      calls.map(({ path }) => path),
      [SUMMARY],
    )
  })
  test('成功的回答没有查看节点的标记：不采用；已经不是主控时通知页面，仍是主控时写明原因', async () => {
    setClusterNode(NODE)
    csp = "frame-ancestors 'none'"
    await assert.rejects(api.status(), { message: t('nodeView.unproven') })
    await assert.rejects(api.stopService(), { message: t('nodeView.unproven') })
    assert.deepEqual(gone, [])
    summary = () => new Response('404 page not found', { status: 404 })
    await assert.rejects(api.status(), { message: t('nodeView.modeOff') })
    assert.deepEqual(gone, [{ mode: 'off' }])
    // 反向代理另加了一个同名的响应头时照常采用
    csp = `${NODE_VIEW_CSP}, frame-ancestors 'self'`
    await api.status()
  })
  test('写操作发出去了，回答没有标记：写明可能由本机执行了；之后的不发，写明原因', async () => {
    await viewProven()
    csp = "frame-ancestors 'none'"
    await assert.rejects(api.stopService(), { message: t('nodeView.unprovenWrite') })
    assert.deepEqual(sentPaths(), [`GET ${SUMMARY}`, 'POST /api/control/stop', `GET ${SUMMARY}`])
    assert.match(t('nodeView.unprovenWrite'), /可能是本机/)
    calls = []
    await assert.rejects(api.stopService(), { message: t('nodeView.unproven') })
    assert.ok(calls.every(({ method }) => method === 'GET'))
    assert.deepEqual(gone, [])
    // 问过摘要之后主控模式才关闭：同样发出去了，通知页面
    csp = NODE_VIEW_CSP
    await viewProven()
    respond = async () => {
      csp = "frame-ancestors 'none'"
      summary = () => new Response('404 page not found', { status: 404 })
      return {}
    }
    await assert.rejects(api.stopService(), { message: t('nodeView.modeOff') })
    assert.deepEqual(sentPaths(), [`GET ${SUMMARY}`, 'POST /api/control/stop', `GET ${SUMMARY}`])
    assert.deepEqual(gone, [{ mode: 'off' }])
  })
  test('写操作之前没有带着标记的回答：先带着节点读一次状态，再问摘要；换过服务器、上一个回答没有标记之后重新来', async () => {
    const probed = ['GET /api/status', `GET ${SUMMARY}`, 'POST /api/control/stop']
    setClusterNode(NODE)
    await api.stopService()
    assert.deepEqual(sentPaths(), probed)
    assert.deepEqual(
      calls.map(({ headers }) => headers.get('X-Cluster-Node')),
      [NODE, null, NODE],
    )
    calls = []
    await api.stopService()
    assert.deepEqual(sentPaths(), probed.slice(1))
    for (const node of ['n-2', NODE]) {
      setClusterNode(node)
      calls = []
      await api.stopService()
      assert.deepEqual(sentPaths(), probed)
    }
    // 反向代理中途改成不转发请求头
    csp = "frame-ancestors 'none'"
    await assert.rejects(api.models(), { message: t('nodeView.unproven') })
    csp = NODE_VIEW_CSP
    calls = []
    await api.stopService()
    assert.deepEqual(sentPaths(), probed)
  })
  test('读状态的回答没有标记：写操作不发，不论成功与否；主控自己拒绝的有标记，照常发', async () => {
    const own = { 'Content-Security-Policy': "frame-ancestors 'none'" }
    setClusterNode(NODE)
    csp = own['Content-Security-Policy']
    await assert.rejects(api.stopService(), { message: t('nodeView.unproven') })
    assert.deepEqual(sentPaths(), ['GET /api/status', `GET ${SUMMARY}`])
    calls = []
    failure = () => new Response('Bad Gateway', { status: 502, headers: own })
    await assert.rejects(api.clearLogs(), { message: t('nodeView.unproven') })
    assert.deepEqual(sentPaths(), ['GET /api/status', `GET ${SUMMARY}`])
    // 读状态失败、摘要也问不到时抛出摘要的错误；已经不是主控时通知页面
    summary = () => Response.json({ error: { code: 'x', message: '要登录' } }, { status: 401 })
    await assert.rejects(api.clearLogs(), /要登录/)
    summary = () => new Response('404 page not found', { status: 404 })
    await assert.rejects(api.clearLogs(), { message: t('nodeView.modeOff') })
    assert.deepEqual(gone, [{ mode: 'off' }])
    assert.ok(calls.every(({ method }) => method === 'GET'))
    // 节点连不上：错误是主控给的，写操作照常发，显示它自己的错误
    summary = () => Response.json({ mode: 'controller', controller_id: 'c-1', nodes: 1 })
    failure = () =>
      Response.json(
        { error: { code: 'cluster_node_unreachable', message: '节点现在连不上' } },
        { status: 503, headers: { 'Content-Security-Policy': NODE_VIEW_CSP } },
      )
    calls = []
    await assert.rejects(api.clearLogs(), /节点现在连不上/)
    assert.deepEqual(sentPaths(), ['GET /api/status', `GET ${SUMMARY}`, 'DELETE /api/logs'])
  })
  test('换到别的服务器时中止节点的读请求，写请求不中止', async () => {
    await viewProven()
    respond = () => new Promise(() => {})
    void api.status()
    void api.stopService()
    const own = new AbortController()
    void api.usage(new URLSearchParams(), own.signal)
    void api.quotaOverview()
    await new Promise((resolve) => setImmediate(resolve))
    const signal = (path: string) => calls.find((call) => call.path.startsWith(path))!.signal
    own.abort()
    assert.equal(signal('/api/usage')?.aborted, true)
    assert.equal(signal('/api/status')?.aborted, false)
    setClusterNode('')
    assert.equal(signal('/api/status')?.aborted, true)
    assert.equal(signal('/api/quota/overview')?.aborted, true)
    assert.equal(signal('/api/control/stop'), null)
    // 之后查看节点的请求不受影响
    setClusterNode(NODE)
    void api.requests()
    assert.equal(signal('/api/requests')?.aborted, false)
  })
  test('9.3 事件流与 CSV 链接用查询参数', () => {
    const opened: string[] = []
    class FakeEventSource {
      constructor(url: string) {
        opened.push(url)
      }
      close(): void {}
    }
    Object.assign(globalThis, { EventSource: FakeEventSource })
    const open = () =>
      openAdminEvents(
        () => {},
        () => {},
      ).close()
    const query = new URLSearchParams({ from: '1' })
    open()
    assert.equal(api.usageExportURL(query), '/api/usage/records.csv?from=1')
    setClusterNode(NODE)
    open()
    assert.equal(api.usageExportURL(query), `/api/usage/records.csv?from=1&cluster_node=${NODE}`)
    assert.deepEqual(opened, ['/api/events?delta=1', `/api/events?delta=1&cluster_node=${NODE}`])
  })
})

describe('App.vue 的原文（页面的行为见 app.test.ts）', () => {
  const source = readFileSync(new URL('./App.vue', import.meta.url), 'utf8')
  const script = source.slice(0, source.indexOf('</script>'))
  test('9.8a 每个读写管理接口的函数都记下视图序号，结果回来先看是不是当前视图', () => {
    const functions = script.split(/^(?=async function )/m).slice(1)
    const names: string[] = []
    for (const text of functions) {
      const body = text.slice(0, text.search(/^\}/m))
      if (!body.includes('await api.')) continue
      const name = /^async function (\w+)/.exec(body)![1]!
      names.push(name)
      assert.match(body, /const view = viewEpoch\(\)[\s\S]*await api\./, name)
      // 结果先放进局部变量，不直接写进页面的状态
      assert.doesNotMatch(body, /\.value = await api\./, name)
      const branches = body.split(/\b(?:try|catch(?: \(error\))?|finally) \{/).slice(1)
      for (const branch of branches) assert.match(branch, /isCurrentView\(view\)/, name)
    }
    assert.ok(names.length >= 11, names.join())
  })
  test('9.8a 事件流的回调同样先看视图序号', () => {
    const connect = script.slice(script.indexOf('async function connectEvents()'))
    const body = connect.slice(0, connect.search(/^\}/m))
    assert.equal(body.match(/isCurrentView\(view\)/g)?.length, 5)
  })
  test('查看节点时没有家庭组提醒与 Pro 号池的升级提示', () => {
    for (const name of ['familyBanner', 'proPoolNotice']) {
      const start = script.slice(script.indexOf(`const ${name} = computed(`))
      assert.match(start.slice(0, 400), /nodeView\.value !== ''\) return null/, name)
    }
  })
})
