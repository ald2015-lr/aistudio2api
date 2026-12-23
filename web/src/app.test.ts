import assert from 'node:assert/strict'
import { afterEach, beforeEach, describe, mock, test } from 'node:test'
import './testAlias.ts'
import {
  advance,
  all,
  button,
  byTestID,
  click,
  deferred,
  fill,
  fire,
  mount,
  settle,
} from './testDom.ts'
import type { ClusterNodeRow } from './cluster.ts'
import { NODE_VIEW_CSP, setClusterNode } from './clusterView.ts'

// 整个管理页的测试：真的挂载 App.vue，对着一个按服务端的规则（internal/api 的 clusterControl）分发请求的替身，看切换要查看的服务器、
// 主控模式在别处关闭、节点断网时每个请求到了哪一台、页面显示什么。时间都是假的

const { default: App } = await import('./App.vue')
const { confirmState, settleConfirm } = await import('./confirm.ts')
const { trackPendingWrite } = await import('./assetRecovery.ts')
const { useI18n } = await import('./i18n.ts')
const { openVaultView } = await import('./vault.ts')
// openTab 换到一个页签；懒加载的页（服务器页、节点的设置）载入要读文件，等它载入好
const lazyPages = () =>
  Promise.all([
    import('./components/ServersPanel.vue'),
    import('./components/NodeSettingsPanel.vue'),
  ])
async function openTab(label: string): Promise<void> {
  click(button(label))
  await settle()
  await lazyPages()
  await settle()
}
await lazyPages()

const N1 = 'n-0a1b2c3d'
const N2 = 'n-11112222'

interface Sent {
  method: string
  path: string
  // node 为请求带的 X-Cluster-Node（事件流为查询参数），served 为真正处理它的：local、节点 ID，或主控自己拒绝的 refused
  node: string
  served: string
  body: unknown
  at: number
  aborted: boolean
}

// 替身的状态：mode 为服务端现在的模式，nodes 为节点列表，marked 为转发的回答带不带查看节点的标记，forwarded 为前面的反向代理转不转发
// 请求头 X-Cluster-Node
let mode: 'controller' | 'node' | 'off'
let nodes: ClusterNodeRow[]
let marked: boolean
let forwarded: boolean
let sent: Sent[]
// holds 为要卡住的请求：键为“方法 路径”，值为放行之前等着的
let holds: Map<string, { match: (call: Sent) => boolean; wait: Promise<void> }>
let answers: Record<string, (call: Sent) => unknown>
// failures 为要回答 500 的请求（键为“方法 路径”）
let failures: Set<string>
let streams: FakeEventSource[]
let page: Awaited<ReturnType<typeof mount>>

function row(id: string, name: string): ClusterNodeRow {
  return {
    id,
    name,
    host: '192.0.2.10',
    ssh_port: 22,
    install_dir: '/opt/aistudio2api',
    node_port: 29000,
    key_type: 'ssh-ed25519',
    fingerprint: `SHA256:${'a'.repeat(43)}`,
    state: 'ready',
    version: {
      sha256: 'a',
      revision: 'abc',
      modified: false,
      shipped_sha256: 'a',
      match: true,
      controller_newer: false,
    },
    host_stats: null,
    capacity: 44,
    capacity_override: 0,
    auto_assign: false,
    accounts: { total: 0, ready: 0, pro: 0, ultra: 0 },
    workers: null,
    browser_nice: null,
    rtt_ms: 1,
    clock_skew_ms: 0,
    port_reports: 0,
    last_error: '',
    restart_required: false,
    op: null,
    provision: { state: 'done', step: '', failed_step: '', need_root: false },
    alerts: [],
  } as unknown as ClusterNodeRow
}

const problem = (status: number, code: string) => ({
  status,
  body: { error: { code, message: code } },
})

// statusOf 为一台服务器的状态：n1 的时钟快 10 分钟
function statusOf(server: string, extra: object = {}): object {
  return {
    state: 'RUNNING',
    version: `served-by-${server}`,
    active_requests: 0,
    accounts: { total: 0, ready: 0, enabled: 0 },
    time: new Date(Date.now() + (server === N1 ? 600_000 : 0)).toISOString(),
    ...extra,
  }
}

// adminAnswer 为一台服务器（local 或节点 ID）对管理接口的回答：版本号里写着是哪一台，看页面显示的是谁的
function adminAnswer(call: Sent, server: string): { status: number; body: unknown } {
  const key = `${call.method} ${call.path.split('?')[0]}`
  if (failures.has(key)) return problem(500, 'internal')
  if (key in answers) return { status: 200, body: answers[key]!(call) }
  switch (key) {
    case 'GET /api/status':
      return { status: 200, body: statusOf(server) }
    case 'GET /api/accounts':
      return { status: 200, body: { accounts: [] } }
    case 'GET /api/models':
      return { status: 200, body: { models: [] } }
    case 'GET /api/cooldowns':
      return { status: 200, body: { cooldowns: [] } }
    case 'GET /api/requests':
      return { status: 200, body: { requests: [] } }
    case 'GET /api/accounts/permission-denied':
      return {
        status: 200,
        body: {
          accounts: [`${server}-a`, `${server}-b`].map((id) => ({
            id,
            label: `${id}@example.com`,
            count: 1,
            first_at: new Date().toISOString(),
            last_at: new Date().toISOString(),
            models: [
              {
                model: 'm',
                channels: [],
                count: 1,
                first_at: new Date().toISOString(),
                last_at: new Date().toISOString(),
              },
            ],
          })),
          org_disabled: [],
        },
      }
    case 'POST /api/accounts/permission-denied/clear':
      return { status: 200, body: { cleared: 2 } }
    case 'POST /api/accounts/bulk-delete':
      return { status: 200, body: { deleted: 2, missing: 0, remaining: 0, failed: [] } }
    case 'POST /api/control/stop':
      return { status: 200, body: statusOf(server, { state: 'STOPPED' }) }
    case 'DELETE /api/logs':
      return { status: 200, body: null }
  }
  return problem(404, 'not_found')
}

function clusterAnswer(call: Sent): { status: number; body: unknown } {
  const key = `${call.method} ${call.path}`
  if (key in answers) return { status: 200, body: answers[key]!(call) }
  if (mode === 'node' && call.path === '/api/cluster/summary') {
    return { status: 200, body: { mode, node_id: 'n-self', claimed: true, inert_reason: '' } }
  }
  if (mode !== 'controller') return problem(404, '')
  if (call.path === '/api/cluster/summary') {
    return { status: 200, body: { mode, controller_id: 'c-1', nodes: nodes.length } }
  }
  if (call.path === '/api/cluster/nodes') {
    const controller = {
      controller_id: 'c-1',
      version: { revision: 'abc' },
      host_stats: null,
      capacity: 44,
      accounts: null,
    }
    return {
      status: 200,
      body: { controller, nodes: [...nodes], alerts: [], public_key: '', fingerprint: '' },
    }
  }
  if (call.path === '/api/cluster/settings') return problem(500, 'cluster_internal')
  return problem(404, 'cluster_node_unknown')
}

globalThis.fetch = (async (path: string, init?: RequestInit) => {
  const call: Sent = {
    method: init?.method ?? 'GET',
    path,
    node: new Headers(init?.headers).get('X-Cluster-Node') ?? '',
    served: '',
    body: typeof init?.body === 'string' ? JSON.parse(init.body) : undefined,
    at: Date.now(),
    aborted: false,
  }
  sent.push(call)
  const aborted = new Promise<never>((_, reject) => {
    init?.signal?.addEventListener('abort', () => {
      call.aborted = true
      reject(init.signal!.reason)
    })
  })
  aborted.catch(() => {})
  for (const hold of holds.values()) {
    if (hold.match(call)) await Promise.race([hold.wait, aborted])
  }
  const selected = forwarded ? call.node : ''
  // 与 clusterControl 相同：只有主控看 X-Cluster-Node；/api/cluster/* 与资料库总是主控自己的
  let answer: { status: number; body: unknown }
  let viewed = false
  if (path.startsWith('/api/cluster/')) {
    call.served = 'local'
    answer = clusterAnswer(call)
  } else if (mode === 'controller' && selected !== '' && !path.startsWith('/api/vault')) {
    viewed = true
    call.served = nodes.some((node) => node.id === selected) ? selected : 'refused'
    answer =
      call.served === 'refused'
        ? problem(404, 'cluster_node_unknown')
        : adminAnswer(call, call.served)
  } else {
    call.served = 'local'
    answer = adminAnswer(call, 'local')
  }
  const status = answer.body === null ? 204 : answer.status
  return new Response(answer.body === null ? null : JSON.stringify(answer.body), {
    status,
    headers: {
      'Content-Type': 'application/json',
      'Content-Security-Policy': viewed && marked ? NODE_VIEW_CSP : "frame-ancestors 'none'",
      Date: new Date().toUTCString(),
    },
  })
}) as typeof fetch

class FakeEventSource {
  static readonly CLOSED = 2
  readyState = 0
  closed = false
  readonly served: string
  readonly url: string
  onopen: () => void = () => {}
  onerror: () => void = () => {}
  onmessage: (message: { data: string }) => void = () => {}
  constructor(url: string) {
    this.url = url
    const node = new URL(url, 'http://127.0.0.1').searchParams.get('cluster_node') ?? ''
    this.served = mode === 'controller' && node !== '' ? node : 'local'
    streams.push(this)
  }
  open(): void {
    this.readyState = 1
    this.onopen()
  }
  // end 为连接断开：浏览器会自己重连（connecting），或回答不是 200 时不再重连（closed）
  end(state: 'connecting' | 'closed'): void {
    this.readyState = state === 'closed' ? 2 : 0
    this.onerror()
  }
  close(): void {
    this.closed = true
    this.readyState = 2
  }
}
Object.assign(globalThis, { EventSource: FakeEventSource })

// hold 卡住满足条件的请求，返回放行
function hold(match: (call: Sent) => boolean): () => void {
  const { promise, resolve } = deferred()
  const key = `hold-${holds.size}`
  holds.set(key, { match, wait: promise })
  return () => {
    holds.delete(key)
    resolve()
  }
}

// open 打开管理页，记着的页签为 tab
async function open(tab: string): Promise<void> {
  localStorage.setItem('aistudio2api_active_tab', tab)
  page = await mount(App)
  await lazyPages()
  await settle()
}

// accountOn 为账户列表里的一个账户：邮箱里写着是哪一台的
const accountOn = (server: string) => ({
  id: 'a',
  label: `on-${server}@example.com`,
  enabled: true,
  state: 'ready',
  proxy: '',
  locale: '',
  timezone: '',
  models: [],
  benefit_tier: 'pro',
  benefit_tier_known: true,
  pool: 'pro',
  message: '',
})

const { t, tf } = useI18n()
const text = () => document.body.textContent
// selected 为顶栏的“查看”（写着正在查看的那台），options 为打开之后列出的各项
const selected = () =>
  all((element) => element.getAttribute('role') === 'combobox', byTestID('node-selector'))[0]
const options = () => all((element) => element.getAttribute('role') === 'option')
// pick 在顶栏的“查看”里选一项（只点，不等切换做完），view 选完等它做完
async function pick(name: string): Promise<void> {
  click(selected())
  await settle()
  const option = options().find((element) => element.textContent.trim() === name)
  assert.ok(option !== undefined, name)
  click(option)
}
async function view(name: string): Promise<void> {
  await pick(name)
  await settle()
}
// shown 为页面现在显示的是哪一台的状态（侧栏的版本号），viewing 为有没有“正在查看节点”的横幅
const shown = () => /served-by-([\w-]+)/.exec(text())?.[1]
const viewing = () => button(t('nodeView.back')) !== undefined
const writes = (at = 0) => sent.slice(at).filter(({ method }) => method !== 'GET')
const live = () => streams.filter((stream) => !stream.closed)
// panel 为日志页还在不在（切换期间面板卸载，换成“正在切换”）
const panel = () => text().includes(t('logs.waiting'))

beforeEach(() => {
  mock.timers.enable({ apis: ['setTimeout', 'setInterval', 'Date'], now: 1_800_000_000_000 })
  mock.method(performance, 'now', () => Date.now())
  mode = 'controller'
  nodes = [row(N1, 'n1'), row(N2, 'n2')]
  marked = true
  forwarded = true
  sent = []
  holds = new Map()
  answers = {}
  failures = new Set()
  streams = []
  localStorage.clear()
})
afterEach(async () => {
  try {
    settleConfirm(false)
    page.unmount()
    setClusterNode('')
    await settle()
  } finally {
    mock.timers.reset()
    mock.restoreAll()
  }
  assert.deepEqual(page.errors, [])
})

describe('单机与节点自己的管理页', () => {
  test('单机：没有节点选择、横幅与服务器页签，只问一次摘要（D41）', async () => {
    mode = 'off'
    await open('logs')
    await advance(65_000)
    assert.ok(byTestID('node-selector') === undefined, '节点选择')
    assert.ok(byTestID('cluster-banner') === undefined, '横幅')
    assert.ok(button(t('nav.servers')) === undefined, '服务器页签')
    assert.deepEqual(
      sent.filter(({ path }) => path.startsWith('/api/cluster/')).map(({ path }) => path),
      ['/api/cluster/summary'],
    )
    assert.ok(sent.every(({ node }) => node === ''))
  })
  test('单机：事件流断开时由浏览器自己重连，页面不关掉也不重新建立（与没有多服务器时相同）', async () => {
    mode = 'off'
    await open('logs')
    live()[0]!.end('connecting')
    await advance(20_000)
    assert.deepEqual([streams.length, streams[0]!.closed], [1, false])
    assert.ok(text().includes(t('app.eventsReconnecting')))
    live()[0]!.open()
    await settle()
    assert.ok(!text().includes(t('app.eventsReconnecting')))
  })
  test('单机：服务配置页是能改的那一页，不是节点的只读设置', async () => {
    mode = 'off'
    await open('settings')
    const titles = all((element) => element.tagName === 'H2')
    assert.ok(titles.some((title) => title.textContent.trim() === t('section.settings.title')))
    assert.ok(byTestID('node-settings') === undefined)
  })
  test('单机：摘要一直不回答时页面照常读数据、建立事件流', async () => {
    mode = 'off'
    hold(({ path }) => path === '/api/cluster/summary')
    await open('logs')
    assert.equal(shown(), 'local')
    assert.equal(live().length, 1)
  })
  test('主控看本机时：有节点选择与服务器页签，没有横幅', async () => {
    await open('logs')
    assert.ok(byTestID('node-selector') !== undefined, '节点选择')
    assert.ok(button(t('nav.servers')) !== undefined, '服务器页签')
    assert.ok(byTestID('cluster-banner') === undefined, '横幅')
  })
  test('9.4 节点自己的管理页：横幅写着节点 ID，没有“回到本机”、节点选择与服务器页签（D43）', async () => {
    mode = 'node'
    await open('logs')
    assert.equal(
      byTestID('cluster-banner')?.textContent.trim(),
      tf('nodeView.nodeMode', { id: 'n-self' }),
    )
    assert.equal(viewing(), false)
    assert.ok(byTestID('node-selector') === undefined, '节点选择')
    assert.ok(button(t('nav.servers')) === undefined, '服务器页签')
  })
})

describe('切换要查看的服务器', () => {
  test('9.3 换到节点之后每个请求都带着它，数据与事件流都是它的；回到本机之后都不带', async () => {
    await open('logs')
    assert.equal(shown(), 'local')
    assert.deepEqual(
      live().map((stream) => stream.url),
      ['/api/events?delta=1'],
    )
    let at = sent.length
    await view('n1')
    assert.equal(shown(), N1)
    assert.equal(viewing(), true)
    await advance(6000)
    for (const { path, node, served } of sent.slice(at)) {
      const own = path.startsWith('/api/cluster/')
      assert.deepEqual([node, served], own ? ['', 'local'] : [N1, N1], path)
    }
    assert.deepEqual(
      live().map((stream) => stream.url),
      [`/api/events?delta=1&cluster_node=${N1}`],
    )
    at = sent.length
    await view(t('nodeView.local'))
    assert.equal(shown(), 'local')
    assert.equal(viewing(), false)
    assert.ok(sent.slice(at).every(({ node }) => node === ''))
    assert.deepEqual(
      live().map((stream) => stream.url),
      ['/api/events?delta=1'],
    )
  })
  test('9.8a 换了之后原来那台的数据马上清掉，不等新的回答', async () => {
    await open('logs')
    const logs = live()[0]!
    logs.onmessage({
      data: JSON.stringify({ type: 'log', data: { level: 'INFO', message: '本机的一行' } }),
    })
    await advance(250)
    assert.match(text(), /本机的一行/)
    const release = hold(({ node }) => node === N1)
    await view('n1')
    assert.equal(shown(), undefined)
    assert.doesNotMatch(text(), /本机的一行/)
    // 本机的事件流也马上关掉，不等节点回答（节点断了网时要等很久）
    assert.equal(live().length, 0)
    assert.equal(byTestID('sidebar-state')?.textContent.trim(), 'UNAVAILABLE')
    release()
    await settle()
    assert.equal(shown(), N1)
  })
  test('9.8a 账户列表同样：换了之后马上没有原来那台的账户', async () => {
    answers['GET /api/accounts'] = ({ served }) => ({ accounts: [accountOn(served)] })
    await open('accounts')
    assert.match(text(), /on-local@example\.com/)
    const release = hold(({ node }) => node === N1)
    await view('n1')
    assert.doesNotMatch(text(), /on-local@example\.com/)
    release()
    await settle()
    assert.match(text(), /on-n-0a1b2c3d@example\.com/)
  })
  for (const [what, tab, path, answer] of [
    [
      '模型目录',
      'models',
      '/api/models',
      (id: string) => ({ models: [{ id, name: id, methods: [], channels: [] }] }),
    ],
    [
      '请求列表',
      'requests',
      '/api/requests',
      (id: string) => ({
        requests: [
          {
            id,
            model: id,
            account_id: 'a',
            account_label: 'a',
            state: 'completed',
            started_at: new Date().toISOString(),
          },
        ],
      }),
    ],
    [
      '冷却列表',
      'requests',
      '/api/cooldowns',
      (id: string) => ({
        cooldowns: [
          {
            account_id: 'a',
            account_label: 'a',
            channel: 'playground',
            model_id: id,
            until: new Date(Date.now() + 3_600_000).toISOString(),
          },
        ],
      }),
    ],
  ] as const) {
    test(`9.8a ${what}同样：换了之后马上没有原来那台的，别的列表先读到了也不显示`, async () => {
      answers[`GET ${path}`] = ({ served }) => answer(`on-${served}`)
      await open(tab)
      assert.match(text(), /on-local/)
      const release = hold((call) => call.node === N1 && call.path === path)
      await view('n1')
      assert.doesNotMatch(text(), /on-local/)
      release()
      await settle()
      assert.match(text(), /on-n-0a1b2c3d/)
    })
  }
  test('9.8a 设置同样：读到节点的设置之前，节点的设置页上没有本机的', async () => {
    answers['GET /api/config'] = ({ served }) => ({
      warm_worker_limit: served === N1 ? 77 : 11,
    })
    const limit = () =>
      all((element) => element.getAttribute('data-key') === 'warm_worker_limit')[0]?.textContent
    await open('logs')
    const release = hold(({ node, path }) => node === N1 && path === '/api/config')
    await view('n1')
    await openTab(t('nav.settings'))
    assert.ok(byTestID('node-settings') !== undefined)
    assert.equal(limit(), undefined)
    release()
    await settle()
    assert.match(limit() ?? '', /77/)
  })
  test('列表的版本号各台各算：节点的比本机的小，照样采用', async () => {
    answers['GET /api/accounts'] = ({ served }) => ({
      seq: served === N1 ? 5 : 2_000_000,
      accounts: [accountOn(served)],
    })
    await open('accounts')
    assert.match(text(), /on-local@example\.com/)
    await view('n1')
    assert.match(text(), /on-n-0a1b2c3d@example\.com/)
  })
  test('正在读状态的时候切换：之后照样每 3 秒读一次', async () => {
    await open('logs')
    hold(({ node, path }) => node === '' && path === '/api/status')
    await advance(3000)
    await view('n1')
    const at = sent.length
    await advance(9000)
    assert.deepEqual(
      sent
        .slice(at)
        .filter(({ path }) => path === '/api/status')
        .map(({ served }) => served),
      [N1, N1, N1],
    )
  })
  for (const [label, path, state] of [
    ['app.start', '/api/control/start', 'STOPPED'],
    ['app.stop', '/api/control/stop', 'RUNNING'],
  ] as const) {
    test(`本机的“${t(label)}”还没有回答就切换：节点上的这个按钮照样能点`, async () => {
      answers['GET /api/status'] = ({ served }) => statusOf(served, { state })
      await open('logs')
      hold((call) => call.path === path)
      click(button(t(label)))
      await settle()
      assert.ok(button(t(label))?.disabled !== false, '回答之前点不了')
      await view('n1')
      assert.equal(shown(), N1)
      assert.equal(button(t(label))?.disabled, false)
    })
  }
  test('顶栏只列能查看的节点；正在查看的那台断开之后仍写着它', async () => {
    const lost = (node: ClusterNodeRow) => ({ ...node, state: 'lost', version: null })
    const names = async () => {
      click(selected())
      await settle()
      const listed = options().map((element) => element.textContent.trim())
      click(selected())
      await settle()
      return listed
    }
    const [first, second] = nodes as [ClusterNodeRow, ClusterNodeRow]
    nodes = [first, lost(second)]
    await open('logs')
    assert.deepEqual(await names(), [t('nodeView.local'), 'n1'])
    await view('n1')
    nodes = [lost(first), lost(second)]
    // 后台每 30 秒刷新一次节点列表
    await advance(31_000)
    assert.deepEqual(await names(), [t('nodeView.local'), 'n1'])
    assert.equal(selected()?.textContent.trim(), 'n1')
    assert.equal(viewing(), true)
  })
  test('查看节点时“已停止自动换”的提示没有“去处理”（节点的设置只读）', async () => {
    answers['GET /api/status'] = ({ served }) =>
      statusOf(served, {
        proxy_pool: {
          mode: 'static',
          total: 10,
          in_use: 1,
          leases: 1,
          capacity: 1,
          shared: 0,
          cooling: 0,
          external: 0,
          stale: 0,
          unpooled: 0,
          orphaned: 0,
          pinned_default: 0,
          affinity_hits: 0,
          affinity_misses: 0,
          fixed: {
            mode: 'static',
            accounts: 1,
            min_per_port: 1,
            max_per_port: 1,
            paused_ports: 0,
            paused_accounts: 0,
            auto: { limit: 1, window_minutes: 60, recent: 2, halted: true },
          },
        },
      })
    await open('logs')
    assert.ok(byTestID('proxy-pool-auto-halted-open') !== undefined, '本机')
    await view('n1')
    assert.ok(byTestID('proxy-pool-auto-halted-notice') !== undefined, '提示')
    assert.ok(byTestID('proxy-pool-auto-halted-open') === undefined, '节点')
  })
  for (const sub of ['profiles', 'families'] as const) {
    test(`查看节点时打开资料页（${sub}）：先回到本机；回不去（有写操作没做完）就不打开`, async () => {
      const tab = () => localStorage.getItem('aistudio2api_active_tab')
      await open('logs')
      await view('n1')
      const pending = deferred()
      void trackPendingWrite(pending.promise)
      openVaultView({ sub })
      await advance(6000)
      assert.deepEqual([viewing(), shown(), tab()], [true, N1, 'logs'])
      pending.resolve()
      await settle()
      openVaultView({ sub })
      await settle()
      assert.deepEqual([viewing(), shown(), tab()], [false, 'local', 'vault'])
    })
  }
  test('关掉页面之后没有开着的事件流，也不再有请求', async () => {
    await open('logs')
    await view('n1')
    page.unmount()
    const at = sent.length
    assert.equal(live().length, 0)
    await advance(40_000)
    assert.equal(sent.length, at)
  })
  test('节点断了网：换回本机时中止还在等的读请求，本机的数据马上就有', async () => {
    await open('logs')
    hold(({ node, method }) => node === N1 && method === 'GET')
    await view('n1')
    await advance(1000)
    const stuck = sent.filter(({ node }) => node === N1)
    assert.ok(stuck.length >= 6, String(stuck.length))
    assert.ok(stuck.every(({ aborted }) => !aborted))
    await view(t('nodeView.local'))
    assert.ok(stuck.every(({ aborted }) => aborted))
    assert.equal(shown(), 'local')
  })
  test('服务端时钟：换了服务器就重新估计，不受原来那台影响', async () => {
    const { serverNow } = await import('./serverClock.ts')
    await open('logs')
    await view('n1')
    await advance(30_000)
    assert.equal(serverNow() - Date.now(), 600_000)
    await view(t('nodeView.local'))
    assert.equal(serverNow() - Date.now(), 0)
  })
  test('有写操作 5 秒没有做完：不切换并说明（卸载面板前后都等）', async () => {
    await open('logs')
    const first = deferred()
    void trackPendingWrite(first.promise)
    await pick('n1')
    await advance(4500)
    assert.doesNotMatch(text(), new RegExp(t('nodeView.switchBlocked')))
    // 还没确定能不能换，面板不卸载
    assert.equal(panel(), true)
    await advance(1000)
    assert.match(text(), new RegExp(t('nodeView.switchBlocked')))
    first.resolve()
    await advance(10_000)
    assert.equal(viewing(), false)

    // 第一次等的时候没有写操作，卸载面板时才补发（例如设置页的自动保存）
    const second = deferred()
    await pick('n1')
    void trackPendingWrite(second.promise)
    await advance(6000)
    assert.equal(viewing(), false)
    assert.equal(shown(), 'local')
    assert.ok(sent.every(({ node }) => node === ''))
    second.resolve()
    await settle()
    await view('n1')
    assert.equal(shown(), N1)
  })
  test('正在查看的节点在别处删掉了：回到本机并说明', async () => {
    await open('logs')
    await view('n1')
    nodes = nodes.filter((node) => node.id !== N1)
    // 事件流是节点的，没有 cluster 事件：靠 30 秒一次的后台刷新
    await advance(31_000)
    assert.equal(viewing(), false)
    assert.equal(shown(), 'local')
    assert.match(text(), new RegExp(t('nodeView.gone')))
  })
  test('cluster 事件来时刷新节点列表', async () => {
    await open('logs')
    const lists = () => sent.filter(({ path }) => path === '/api/cluster/nodes').length
    const before = lists()
    live()[0]!.onmessage({
      data: JSON.stringify({ type: 'cluster', data: { node_id: N1, kind: 'state' } }),
    })
    await settle()
    assert.equal(lists(), before + 1)
  })
  test('9.8b 停在节点上没有的页签时换成日志', async () => {
    mode = 'off'
    await open('servers')
    assert.equal(localStorage.getItem('aistudio2api_active_tab'), 'logs')
    page.unmount()
    mode = 'controller'
    await open('playground')
    await view('n1')
    assert.equal(localStorage.getItem('aistudio2api_active_tab'), 'logs')
  })
})

describe('主控模式在别处关闭（单机与节点模式的服务端不看 X-Cluster-Node）', () => {
  for (const next of ['off', 'node'] as const) {
    test(`事件流断开时马上确认：不让浏览器自己重连，回到本机并说明（改成 ${next}）`, async () => {
      await open('logs')
      await view('n1')
      const at = sent.length
      const opened = streams.length
      mode = next
      live()[0]!.end('connecting')
      await settle()
      assert.equal(viewing(), false)
      assert.equal(shown(), 'local')
      assert.match(text(), new RegExp(t('nodeView.modeOff')))
      await advance(20_000)
      // 之后没有带着节点的请求，也没有带着节点的事件流
      assert.ok(sent.slice(at).every(({ node }) => node === ''))
      assert.deepEqual(
        streams.slice(opened).map((stream) => stream.url),
        ['/api/events?delta=1'],
      )
    })
  }
  test('事件流没有断：下一次读状态（3 秒）就发现，本机的数据不当成节点的显示', async () => {
    await open('logs')
    await view('n1')
    answers['GET /api/cluster/summary'] = () => {
      // 发现之前页面上仍是节点的数据
      assert.notEqual(shown(), 'local')
      delete answers['GET /api/cluster/summary']
      return { mode: 'off' }
    }
    mode = 'off'
    await advance(3000)
    assert.equal(viewing(), false)
    assert.equal(shown(), 'local')
  })
  test('写操作之前先问一次摘要：不发给这台自己', async () => {
    await open('logs')
    await view('n1')
    const at = sent.length
    mode = 'off'
    click(button(t('app.stop')))
    await settle()
    assert.deepEqual(writes(at), [])
    assert.equal(viewing(), false)
    assert.equal(shown(), 'local')
    // 仍是主控时照常发给节点
    page.unmount()
    mode = 'controller'
    await open('logs')
    await view('n1')
    click(button(t('app.stop')))
    await settle()
    assert.deepEqual(
      writes(at).map(({ method, path, served }) => [method, path, served]),
      [['POST', '/api/control/stop', N1]],
    )
  })
  test('问过摘要之后、发出之前才关闭：这一个操作由本机执行，页面写明，之后的都不带着节点', async () => {
    const clear = async () => {
      click(all((element) => element.getAttribute('aria-label') === t('logs.clear'))[0])
      await settle()
    }
    await open('logs')
    await view('n1')
    const at = sent.length
    answers['GET /api/cluster/summary'] = () => {
      delete answers['GET /api/cluster/summary']
      mode = 'off'
      return { mode: 'controller', controller_id: 'c-1', nodes: 2 }
    }
    await clear()
    const [write, ...rest] = writes(at)
    assert.deepEqual([write?.node, write?.served, rest.length], [N1, 'local', 0])
    assert.equal(viewing(), false)
    assert.ok(text().includes(t('nodeView.modeOff')))
    assert.match(t('nodeView.modeOff'), /可能已由本机执行/)
    // 回到本机之后点的是给本机的
    const after = sent.length
    await clear()
    assert.deepEqual(
      writes(after).map(({ node, served }) => [node, served]),
      [['', 'local']],
    )
  })
  test('问不到（服务正在重启）：写操作不发，也不当成单机；恢复之后重新建立事件流', async () => {
    await open('logs')
    await view('n1')
    const at = sent.length
    const opened = streams.length
    const down = globalThis.fetch
    globalThis.fetch = (async () => {
      throw new TypeError('fetch failed')
    }) as typeof fetch
    try {
      live()[0]!.end('connecting')
      click(button(t('app.stop')))
      await advance(12_000)
    } finally {
      globalThis.fetch = down
    }
    assert.equal(viewing(), true)
    assert.equal(streams.length, opened)
    await advance(6000)
    assert.deepEqual(writes(at), [])
    assert.deepEqual(
      streams.slice(opened).map((stream) => stream.url),
      [`/api/events?delta=1&cluster_node=${N1}`],
    )
    live()[0]!.open()
    await settle()
    assert.doesNotMatch(text(), new RegExp(t('app.eventsReconnecting')))
  })
  test('读不到状态：看节点时写明原因，看本机、连不上服务时与原来相同', async () => {
    const real = globalThis.fetch
    const failed = (status: number, message: string, csp: string) =>
      Response.json(
        { error: { code: 'x', message } },
        { status, headers: { 'Content-Security-Policy': csp } },
      )
    let fail: (() => Response) | null = () => failed(500, '本机的错误', "frame-ancestors 'none'")
    globalThis.fetch = (async (path: string, init?: RequestInit) =>
      path === '/api/status' && fail !== null ? fail() : real(path, init)) as typeof fetch
    try {
      const unreachable = () => text().includes(t('app.statusUnreachable'))
      await open('logs')
      await advance(3000)
      assert.deepEqual([unreachable(), text().includes('本机的错误')], [true, false])
      fail = null
      await view('n1')
      fail = () => failed(503, '集群：节点现在连不上', NODE_VIEW_CSP)
      await advance(3000)
      assert.deepEqual([unreachable(), text().includes('集群：节点现在连不上')], [false, true])
      fail = () => {
        throw new TypeError('fetch failed')
      }
      await advance(3000)
      assert.deepEqual([unreachable(), text().includes('集群：节点现在连不上')], [true, false])
      fail = null
      await advance(3000)
      assert.equal(unreachable(), false)
    } finally {
      globalThis.fetch = real
    }
  })
  test('节点断线（主控模式还在）：每 5 秒重新建立一次事件流，原来的关掉', async () => {
    await open('logs')
    await view('n1')
    const opened = streams.length
    live()[0]!.end('closed')
    await settle()
    assert.equal(live().length, 0)
    assert.match(text(), new RegExp(t('app.eventsReconnecting')))
    await advance(4500)
    assert.equal(streams.length, opened)
    await advance(750)
    assert.equal(streams.length, opened + 1)
    assert.equal(live()[0]?.served, N1)
    // 换走之后不再重试
    live()[0]!.end('connecting')
    await view(t('nodeView.local'))
    const after = streams.length
    await advance(10_000)
    assert.equal(streams.length, after)
    assert.equal(live()[0]?.served, 'local')
  })
  // 反向代理没有转发请求头（请求其实由这台自己处理），或者换掉了响应头（节点处理了，但看不出来）
  for (const [what, breakProxy] of [
    ['没有转发请求头', () => (forwarded = false)],
    ['换掉了响应头', () => (marked = false)],
  ] as const) {
    test(`看不出回答来自节点（反向代理${what}）：不采用，写明原因，操作不发`, async () => {
      await open('logs')
      breakProxy()
      await view('n1')
      assert.equal(viewing(), true)
      assert.equal(shown(), undefined)
      // 事件流用查询参数选节点，日志页上照样有节点的日志与“清空日志”
      assert.equal(live()[0]?.served, N1)
      // 第一次读状态就写明原因，不等点按钮
      await advance(3000)
      assert.ok(text().includes(t('nodeView.unproven')))
      assert.ok(!text().includes(t('app.statusUnreachable')))
      click(all((element) => element.getAttribute('aria-label') === t('logs.clear'))[0])
      await settle()
      assert.deepEqual(writes(), [])
      assert.equal(viewing(), true)
    })
  }
  for (const failed of [false, true]) {
    test(`查看节点的时候反向代理开始不转发请求头：第一个操作${failed ? '出错' : '成功'}之后的都不发，恢复之后照常`, async () => {
      const clear = async () => {
        click(all((element) => element.getAttribute('aria-label') === t('logs.clear'))[0])
        await settle()
      }
      await open('logs')
      await view('n1')
      forwarded = false
      if (failed) failures.add('DELETE /api/logs')
      // 上一个回答还带着标记，第一个仍发出去、由本机执行；从它的回答就看出来，不等下一次读状态。做成了的写明可能是本机执行的，
      // 不只说回答没有采用
      await clear()
      assert.equal(text().includes(t('nodeView.unprovenWrite')), !failed)
      await clear()
      await clear()
      assert.deepEqual(
        writes().map(({ served }) => served),
        ['local'],
      )
      assert.equal(viewing(), true)
      forwarded = true
      await clear()
      assert.deepEqual(
        writes().map(({ served }) => served),
        ['local', N1],
      )
    })
  }
  test('正在换到另一台的时候关闭：回到本机，不会换过去', async () => {
    await open('logs')
    await view('n1')
    const pending = deferred()
    await pick('n2')
    void trackPendingWrite(pending.promise)
    await settle()
    const at = sent.length
    mode = 'off'
    await advance(3000)
    pending.resolve()
    await settle()
    assert.equal(viewing(), false)
    assert.equal(shown(), 'local')
    assert.ok(sent.slice(at).every(({ node }) => node !== N2))
    await advance(6000)
    assert.doesNotMatch(text(), new RegExp(t('nodeView.switching')))
  })
  test('正在换到另一台、有写操作做不完的时候关闭：原来的切换到时间也不影响回到本机', async () => {
    await open('logs')
    await view('n1')
    const pending = deferred()
    void trackPendingWrite(pending.promise)
    await pick('n2')
    await advance(2000)
    mode = 'off'
    live()[0]!.end('connecting')
    await settle()
    // 原来的切换在第 5 秒放弃，这时回到本机还在等（到第 7 秒）
    await advance(4000)
    assert.equal(panel(), false)
    assert.doesNotMatch(text(), new RegExp(t('nodeView.switchBlocked')))
    await advance(2000)
    assert.deepEqual([viewing(), shown(), panel()], [false, 'local', true])
    pending.resolve()
  })
  test('正在等写操作做完、还没换的时候关闭：做完之后只回到本机，页面照常显示', async () => {
    await open('logs')
    await view('n1')
    const pending = deferred()
    void trackPendingWrite(pending.promise)
    await pick('n2')
    await advance(1000)
    mode = 'off'
    live()[0]!.end('connecting')
    await settle()
    pending.resolve()
    await settle()
    assert.deepEqual([viewing(), shown(), panel()], [false, 'local', true])
    await advance(6000)
    assert.deepEqual([viewing(), shown(), panel()], [false, 'local', true])
  })
  test('正在从本机换到节点的时候关闭：留在本机', async () => {
    await open('logs')
    const pending = deferred()
    await pick('n1')
    void trackPendingWrite(pending.promise)
    await settle()
    mode = 'off'
    live()[0]!.onmessage({
      data: JSON.stringify({ type: 'cluster', data: { node_id: N1, kind: 'state' } }),
    })
    await settle()
    pending.resolve()
    await settle()
    assert.deepEqual([viewing(), shown(), panel()], [false, 'local', true])
    assert.ok(sent.every(({ node }) => node === ''))
  })
  test('正在回到本机的时候关闭：只换一次', async () => {
    await open('logs')
    await view('n1')
    const pending = deferred()
    await pick(t('nodeView.local'))
    void trackPendingWrite(pending.promise)
    await settle()
    const at = sent.length
    mode = 'off'
    live()[0]!.end('connecting')
    await settle()
    pending.resolve()
    await settle()
    assert.deepEqual([viewing(), shown()], [false, 'local'])
    assert.equal(sent.slice(at).filter(({ path }) => path === '/api/config').length, 1)
  })
  test('这个页面自己关闭：回到本机，只有设置卡片的说明', async () => {
    answers['GET /api/cluster/settings'] = () => ({
      mode: 'controller',
      browsers_per_core: 3,
      browser_mem_gb: 0.9,
      mem_reserve_gb: 6,
      browser_nice: 5,
      from_environment: [],
      public_key: '',
      fingerprint: '',
      mode_invalid_in_file: false,
    })
    answers['PUT /api/cluster/settings'] = () => {
      mode = 'off'
      return { mode: 'off' }
    }
    await open('servers')
    await view('n1')
    click(byTestID('cluster-off'))
    await settle()
    settleConfirm(true)
    await settle()
    assert.equal(viewing(), false)
    assert.equal(shown(), 'local')
    assert.ok(text().includes(t('cluster.settings.disabled')))
    assert.ok(!text().includes(t('nodeView.modeOff')))
  })
})

describe('确认过的操作不会到另一台', () => {
  const cases = [
    ['accounts.permissionDeniedDelete', '/api/accounts/bulk-delete'],
    ['accounts.permissionDeniedClear', '/api/accounts/permission-denied/clear'],
  ] as const
  const reread = (call: Sent) => call.path === '/api/accounts/permission-denied'
  for (const [label, path] of cases) {
    for (const from of ['local', N1]) {
      const target = from === 'local' ? 'n1' : t('nodeView.local')
      test(`${t(label)}：确认之后正在重读列表时切换，等它做完再换（${from === 'local' ? '本机到节点' : '节点到本机'}）`, async () => {
        await open('accounts')
        if (from !== 'local') await view('n1')
        await settle()
        click(button(t(label)))
        await settle()
        const release = hold(reread)
        settleConfirm(true)
        await settle()
        await pick(target)
        await advance(1000)
        release()
        await settle()
        await settle()
        const [write, ...rest] = writes()
        assert.deepEqual(rest, [])
        assert.equal(write?.path, path)
        assert.equal(write?.served, from)
        assert.deepEqual(write?.body, { account_ids: [`${from}-a`, `${from}-b`] })
        assert.equal(viewing(), from === 'local')
      })
    }
    test(`${t(label)}：重读列表时主控模式在别处关闭，停下，不对这台自己做`, async () => {
      await open('accounts')
      await view('n1')
      click(button(t(label)))
      await settle()
      hold(reread)
      settleConfirm(true)
      await settle()
      mode = 'off'
      live()[0]!.end('connecting')
      await advance(6000)
      assert.equal(viewing(), false)
      assert.deepEqual(writes(), [])
    })
  }
  test('等写操作做完的时候到的试算结果：确认框随切换关掉，确认不了', async () => {
    answers['GET /api/status'] = ({ served }) =>
      statusOf(served, {
        auth_records: { login: 1, parked: 0, restored_login: 1, restored_parked: 0, review_due: 0 },
      })
    answers['POST /api/accounts/auth-records/clear'] = () => ({
      cleared: 7,
      released: 0,
      restored: 7,
    })
    await open('accounts')
    const release = hold(({ path }) => path === '/api/accounts/auth-records/clear')
    click(byTestID('auth-records-clear'))
    await settle()
    // 卸载面板时补发的保存还没有做完，试算的回答在等它的时候到
    const pending = deferred()
    await pick('n1')
    void trackPendingWrite(pending.promise)
    await settle()
    release()
    await settle()
    assert.equal(confirmState.open, true)
    pending.resolve()
    await settle()
    assert.equal(shown(), N1)
    assert.equal(confirmState.open, false)
    settleConfirm(true)
    await settle()
    assert.deepEqual(
      writes().map(({ body }) => (body as { dry_run?: boolean }).dry_run),
      [true],
    )
  })
})

describe('服务器页与节点的设置', () => {
  test('正在查看的节点没有了：开着的添加服务器向导与填的内容都在', async () => {
    await open('servers')
    await view('n1')
    click(byTestID('servers-add'))
    await settle()
    fill(byTestID('wizard-host'), 'node9.example.com')
    await settle()
    nodes = nodes.filter((node) => node.id !== N1)
    await advance(6000)
    assert.equal(viewing(), false)
    assert.equal(byTestID('wizard-host')?.value, 'node9.example.com')
  })
  test('查看节点时填的容量不对：在输入框里按回车也不保存', async () => {
    answers['GET /api/config'] = () => ({ warm_worker_limit: 44 })
    await open('logs')
    await view('n1')
    await openTab(t('nav.settings'))
    for (const value of ['abc', '-1', '1.5', '']) {
      fill(byTestID('node-capacity'), value)
      await settle()
      fire(byTestID('node-capacity'), 'keydown', 'Enter')
      await settle()
    }
    assert.deepEqual(writes(), [])
    answers[`PUT /api/cluster/nodes/${N1}/capacity`] = () => ({ ...row(N1, 'n1'), capacity: 7 })
    fill(byTestID('node-capacity'), '7')
    await settle()
    fire(byTestID('node-capacity'), 'keydown', 'Enter')
    await settle()
    assert.deepEqual(
      writes().map(({ body }) => body),
      [{ override: 7 }],
    )
  })
  test('查看节点时改容量：第一次没有读到上次同步的时刻，照样等到同步做完；同步慢时一直等', async () => {
    let failures = 1
    let synced = '2027-01-01T00:00:00Z'
    answers['GET /api/config'] = () => ({ warm_worker_limit: 44 })
    answers[`GET /api/cluster/nodes/${N1}`] = () => {
      if (failures > 0) {
        failures -= 1
        throw new TypeError('fetch failed')
      }
      return { last_sync: { time: synced } }
    }
    answers[`PUT /api/cluster/nodes/${N1}/capacity`] = () => ({ ...row(N1, 'n1'), capacity: 7 })
    const configs = () => sent.filter(({ path }) => path === '/api/config').length
    await open('logs')
    await view('n1')
    await openTab(t('nav.settings'))
    const before = configs()
    const save = async (value: string) => {
      fill(byTestID('node-capacity'), value)
      await settle()
      click(button(t('common.save')))
      await settle()
    }
    // 保存之前读详情失败：之后读到的第一个时刻是原来那次同步的，不当成做完了
    await save('7')
    assert.equal(failures, 0)
    await advance(5000)
    assert.equal(configs(), before)
    synced = '2027-01-01T00:00:05Z'
    await advance(1250)
    assert.equal(configs(), before + 1)
    // 主控一次同步至多 30 秒：到第 30 秒才做完的也等得到
    await save('6')
    await advance(29_500)
    assert.equal(configs(), before + 1)
    synced = '2027-01-01T00:00:35Z'
    await advance(1250)
    assert.equal(configs(), before + 2)
    // 一直没有做完（节点断线）：看满 35 次就重新读一次，不再看
    await save('5')
    await advance(33_000)
    assert.equal(configs(), before + 2)
    await advance(3000)
    assert.equal(configs(), before + 3)
    const polls = () => sent.filter(({ path }) => path === `/api/cluster/nodes/${N1}`).length
    const seen = polls()
    await advance(10_000)
    assert.equal(polls(), seen)
    assert.equal(configs(), before + 3)
  })
  test('查看节点时改容量：同步做完之后重新读节点的设置；换了页签回来也重新读', async () => {
    let limit = 44
    let synced = '2027-01-01T00:00:00Z'
    answers['GET /api/config'] = () => ({ warm_worker_limit: limit })
    answers[`GET /api/cluster/nodes/${N1}`] = () => ({ last_sync: { time: synced } })
    answers[`PUT /api/cluster/nodes/${N1}/capacity`] = () => ({ ...row(N1, 'n1'), capacity: 7 })
    const configs = () => sent.filter(({ path }) => path === '/api/config').length
    const value = () =>
      all((element) => element.getAttribute('data-key') === 'warm_worker_limit')[0]?.textContent
    await open('logs')
    await view('n1')
    await openTab(t('nav.settings'))
    assert.match(value() ?? '', /44/)
    const before = configs()
    fill(byTestID('node-capacity'), '7')
    await settle()
    click(button(t('common.save')))
    await settle()
    // 主控在后台同步，4 秒之后做完
    await advance(4000)
    assert.equal(configs(), before)
    // 这之前又改了一次：只由后一次等，做完只重新读一次
    fill(byTestID('node-capacity'), '6')
    await settle()
    click(button(t('common.save')))
    await settle()
    limit = 7
    synced = '2027-01-01T00:00:04Z'
    await advance(1250)
    assert.equal(configs(), before + 1)
    assert.match(value() ?? '', /7/)
    await advance(60_000)
    assert.equal(configs(), before + 1)

    limit = 9
    await openTab(t('nav.logs'))
    await openTab(t('nav.settings'))
    assert.equal(configs(), before + 2)
    assert.match(value() ?? '', /9/)

    // 又改了一次，没等同步做完就离开这一页：不再看
    fill(byTestID('node-capacity'), '8')
    await settle()
    click(button(t('common.save')))
    await advance(1000)
    await openTab(t('nav.logs'))
    const polls = () => sent.filter(({ path }) => path === `/api/cluster/nodes/${N1}`).length
    const seen = polls()
    await advance(5000)
    assert.equal(polls(), seen)
    assert.equal(configs(), before + 2)
  })
})
