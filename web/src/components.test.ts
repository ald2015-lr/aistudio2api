import assert from 'node:assert/strict'
import { afterEach, beforeEach, describe, mock, test } from 'node:test'
import './testAlias.ts'
import {
  advance,
  all,
  button,
  byTestID,
  click,
  fill,
  fire,
  mount,
  pressEscape,
  setVisibility,
  settle,
  tick,
} from './testDom.ts'
import type { ClusterNodeRow, ClusterNodesDTO, ClusterProvisionStep } from './cluster.ts'

// 多服务器组件的测试：真的挂载，对着替身接口点按钮、填输入框，看发出的请求与显示的内容（规则本身见 clusterView.test.ts）

const { reactive } = await import('vue')
const { default: ServersPanel } = await import('./components/ServersPanel.vue')
const { default: AddServerWizard } = await import('./components/AddServerWizard.vue')
const { default: NodeActionDialog } = await import('./components/NodeActionDialog.vue')
const { default: NodeDetail } = await import('./components/NodeDetail.vue')
const { default: ProvisionSteps } = await import('./components/ProvisionSteps.vue')
const { default: SettingsCard } = await import('./components/ClusterSettingsCard.vue')
const { controllerClock, resetServerClock, syncServerClock } = await import('./serverClock.ts')
const { confirmState, settleConfirm } = await import('./confirm.ts')
const { useI18n } = await import('./i18n.ts')

const { t, tf } = useI18n()
const NOW = 1_800_000_000_000
const key = (char: string) => `SHA256:${char.repeat(43)}`

interface Sent {
  method: string
  path: string
  body: Record<string, unknown> | undefined
}
let sent: Sent[]
let routes: Record<string, () => Response>
let page: Awaited<ReturnType<typeof mount>>

const problem = (status: number, code: string, message: string) => () =>
  Response.json({ error: { code, message } }, { status })
const settings = (patch: object = {}) =>
  Response.json({
    mode: 'controller',
    browsers_per_core: 3,
    browser_mem_gb: 0.9,
    mem_reserve_gb: 6,
    browser_nice: 5,
    from_environment: [],
    public_key: '',
    fingerprint: '',
    mode_invalid_in_file: false,
    ...patch,
  })

function row(patch: Partial<ClusterNodeRow> = {}): ClusterNodeRow {
  return {
    id: 'n-1',
    name: 'n1',
    host: 'node1.example.com',
    ssh_port: 22,
    state: 'ready',
    install_dir: '/opt/aistudio2api',
    node_port: 2048,
    key_type: 'ssh-ed25519',
    fingerprint: key('a'),
    version: null,
    host_stats: null,
    accounts: null,
    workers: null,
    capacity: 8,
    capacity_override: 0,
    rtt_ms: null,
    clock_skew_ms: null,
    browser_nice: null,
    last_error: '',
    provision: { state: 'done', step: '', failed_step: '', need_root: false },
    op: null,
    alerts: [],
    auto_assign: false,
    port_reports: 0,
    restart_required: false,
    ...patch,
  }
}

function list(nodes: ClusterNodeRow[], patch: Partial<ClusterNodesDTO> = {}): ClusterNodesDTO {
  return {
    controller: {
      controller_id: 'c-1',
      version: { sha256: '', revision: '', modified: false },
      host_stats: null,
      capacity: 8,
      accounts: null,
    },
    nodes,
    alerts: [],
    public_key: '',
    fingerprint: '',
    ...patch,
  } as ClusterNodesDTO
}

// probed 为获取主机密钥的回答
const probed = (patch: object = {}) =>
  Response.json({
    probe_id: 'p-1',
    addr: '192.0.2.20:22',
    key_type: 'ssh-ed25519',
    fingerprint: key('b'),
    known: false,
    changed: false,
    known_node: '',
    same_key_as: '',
    expires_in: 600,
    ...patch,
  })

// onAddress 按管理页的地址为 url 跑一段（向导按它判断密码会不会明文经过网络）
async function onAddress(url: string, run: () => Promise<void>): Promise<void> {
  const { protocol, hostname } = window.location
  const { protocol: nextProtocol, hostname: nextHostname } = new URL(url)
  Object.assign(window.location, { protocol: nextProtocol, hostname: nextHostname })
  try {
    await run()
  } finally {
    Object.assign(window.location, { protocol, hostname })
  }
}

const count = (path: string) => sent.filter((call) => call.path === path).length
const last = () => sent.at(-1)!

beforeEach(() => {
  mock.timers.enable({ apis: ['setTimeout', 'setInterval', 'Date'], now: NOW })
  sent = []
  routes = {}
  globalThis.fetch = (async (path: string, init?: RequestInit) => {
    const method = init?.method ?? 'GET'
    const body = typeof init?.body === 'string' ? JSON.parse(init.body) : undefined
    sent.push({ method, path, body })
    return (routes[`${method} ${path}`] ?? problem(404, 'cluster_node_unknown', 'x'))()
  }) as typeof fetch
})
afterEach(async () => {
  settleConfirm(false)
  setVisibility('visible')
  page.unmount()
  await settle()
  mock.timers.reset()
  resetServerClock()
  controllerClock.reset()
  assert.deepEqual(page.errors, [])
})

describe('服务器页的设置卡片', () => {
  const props = reactive({ list: list([]) })
  const refreshed = async (patch: Partial<ClusterNodesDTO> = {}) => {
    props.list = list([], patch)
    await settle()
  }

  test('打开时没有读到设置：节点列表每刷新一次再读一次，读到之后不再读、不盖掉正在改的', async () => {
    props.list = list([])
    routes['GET /api/cluster/settings'] = problem(500, 'cluster_internal', '读取 .env 失败')
    page = await mount(SettingsCard, props)
    assert.match(document.body.textContent, /读取 \.env 失败/)
    assert.ok(byTestID('cluster-save') === undefined, '保存')
    await refreshed()
    assert.equal(count('/api/cluster/settings'), 2)
    routes['GET /api/cluster/settings'] = () => settings()
    await refreshed()
    assert.doesNotMatch(document.body.textContent, /读取 \.env 失败/)
    assert.equal(byTestID('cluster-browser_nice')?.value, '5')
    fill(byTestID('cluster-browser_nice'), '7')
    await refreshed()
    assert.equal(count('/api/cluster/settings'), 3)
    assert.equal(byTestID('cluster-browser_nice')?.value, '7')
  })
  test('第一次添加服务器之后主控公钥随节点列表显示', async () => {
    props.list = list([])
    routes['GET /api/cluster/settings'] = () => settings()
    page = await mount(SettingsCard, props)
    assert.ok(document.body.textContent.includes(t('cluster.settings.publicKeyNone')))
    await refreshed({ public_key: 'ssh-ed25519 AAAA aistudio', fingerprint: key('k') })
    assert.equal(byTestID('cluster-public-key')?.textContent.trim(), 'ssh-ed25519 AAAA aistudio')
    assert.ok(document.body.textContent.includes(key('k')))
    assert.equal(count('/api/cluster/settings'), 1)
  })
  test('没有改过的项位数再多也不标红、不拦保存；改过的照样拦', async () => {
    props.list = list([])
    routes['GET /api/cluster/settings'] = () => settings({ browser_mem_gb: 0.8333333333 })
    routes['PUT /api/cluster/settings'] = () => settings({ browser_nice: 7 })
    page = await mount(SettingsCard, props)
    assert.equal(byTestID('cluster-browser_mem_gb')?.getAttribute('aria-invalid'), 'false')
    fill(byTestID('cluster-browser_nice'), '7')
    await settle()
    click(byTestID('cluster-save'))
    await settle()
    assert.deepEqual(last(), {
      method: 'PUT',
      path: '/api/cluster/settings',
      body: { browser_nice: 7 },
    })
    fill(byTestID('cluster-browser_mem_gb'), '0.12345678')
    await settle()
    assert.equal(byTestID('cluster-browser_mem_gb')?.getAttribute('aria-invalid'), 'true')
    assert.equal(byTestID('cluster-save')?.disabled, true)
  })
  test('由进程环境变量设置的项不能改，写明是哪个变量；其余的照常', async () => {
    props.list = list([])
    routes['GET /api/cluster/settings'] = () =>
      settings({ from_environment: ['CLUSTER_BROWSERS_PER_CORE'] })
    page = await mount(SettingsCard, props)
    const disabled = ['browsers_per_core', 'browser_mem_gb', 'mem_reserve_gb', 'browser_nice'].map(
      (field) => byTestID(`cluster-${field}`)?.disabled,
    )
    assert.deepEqual(disabled, [true, false, false, false])
    assert.ok(
      document.body.textContent.includes(
        tf('cluster.settings.locked', { key: 'CLUSTER_BROWSERS_PER_CORE' }),
      ),
    )
  })
  test('关闭主控模式先问一次：回答之前与取消之后都不发，页面照旧', async () => {
    let off = 0
    routes['GET /api/cluster/settings'] = () => settings()
    page = await mount(SettingsCard, { list: list([]), onModeOff: () => (off += 1) })
    click(byTestID('cluster-off'))
    await settle()
    assert.equal(confirmState.open, true)
    assert.equal(confirmState.message, t('cluster.settings.disableConfirm'))
    assert.ok(sent.every(({ method }) => method === 'GET'))
    settleConfirm(false)
    await settle()
    assert.ok(sent.every(({ method }) => method === 'GET'))
    assert.equal(off, 0)
    assert.equal(byTestID('cluster-off')?.disabled, false)
  })
})

describe('添加服务器向导', () => {
  const props = reactive({ names: ['n1'], target: null, detail: null })
  let fingerprint: string
  let closed: number
  let refreshes: number

  // toForm 走到“登录与安装”：没有预期指纹，勾“无法核对”
  async function toForm(): Promise<void> {
    fill(byTestID('wizard-host'), 'node2.example.com')
    await settle()
    click(byTestID('wizard-probe'))
    await settle()
    tick(byTestID('wizard-unverified'), true)
    await settle()
    click(byTestID('wizard-confirm'))
    await settle()
  }
  const password = () => byTestID('wizard-password')
  // wizard 打开向导（beforeEach 已经打开一个；要换了管理页的地址再打开的，先卸载）
  const wizard = async () => {
    page = await mount(AddServerWizard, {
      get names() {
        return props.names
      },
      target: null,
      detail: null,
      onClose: () => (closed += 1),
      onRefresh: () => (refreshes += 1),
    })
  }

  beforeEach(async () => {
    fingerprint = key('b')
    closed = 0
    refreshes = 0
    props.names = ['n1']
    routes['POST /api/cluster/nodes/probe'] = () => probed({ fingerprint })
    await wizard()
  })

  test('S23 密码的输入框不让浏览器保存；提交之后（失败与成功）都清空，请求正文里才有它', async () => {
    await toForm()
    assert.equal(password()?.getAttribute('autocomplete'), 'new-password')
    assert.equal(password()?.getAttribute('type'), 'password')
    assert.equal(all((element) => element.tagName === 'FORM').length, 0)
    assert.equal(byTestID('wizard-submit')?.disabled, true)
    routes['POST /api/cluster/nodes'] = problem(400, 'cluster_node_input', '安装目录不对')
    for (const answer of ['failed', 'done']) {
      fill(password(), 'pw-sentinel')
      await settle()
      const input = password()!
      if (answer === 'done') {
        routes['POST /api/cluster/nodes'] = () => Response.json({ node_id: 'n-2', state: 'x' })
        routes['GET /api/cluster/nodes/n-2'] = () =>
          Response.json({ ...row({ id: 'n-2' }), provision: { state: 'running', steps: [] } })
      }
      click(byTestID('wizard-submit'))
      await settle()
      const add = sent.filter(({ path }) => path === '/api/cluster/nodes').at(-1)!
      assert.equal(add.body?.password, 'pw-sentinel')
      assert.equal(input.value, '', answer)
      assert.ok(!document.body.textContent.includes('pw-sentinel'))
    }
    assert.equal(count('/api/cluster/nodes'), 2)
    assert.equal(count('/api/cluster/nodes/n-2'), 1)
  })
  test('退回上一步再回来：密码是空的，不能提交', async () => {
    await toForm()
    fill(password(), 'pw')
    await settle()
    assert.equal(byTestID('wizard-submit')?.disabled, false)
    click(button(t('cluster.wizard.back')))
    await settle()
    click(byTestID('wizard-confirm'))
    await settle()
    assert.equal(password()?.value, '')
    assert.equal(byTestID('wizard-submit')?.disabled, true)
  })
  test('重新获取到另一把主机密钥：“无法核对”要重新勾', async () => {
    fill(byTestID('wizard-host'), 'node2.example.com')
    await settle()
    click(byTestID('wizard-probe'))
    await settle()
    tick(byTestID('wizard-unverified'), true)
    await settle()
    assert.equal(byTestID('wizard-confirm')?.disabled, false)
    fingerprint = key('c')
    click(button(t('cluster.wizard.probeAgain')))
    await settle()
    assert.ok(byTestID('wizard-fingerprint')?.textContent.includes(key('c')))
    assert.equal(byTestID('wizard-unverified')?.checked, false)
    assert.equal(byTestID('wizard-confirm')?.disabled, true)
  })
  test('向导开着时节点列表里多了同名的节点：不能提交', async () => {
    await toForm()
    fill(password(), 'pw')
    fill(byTestID('wizard-name'), 'late')
    await settle()
    assert.equal(byTestID('wizard-submit')?.disabled, false)
    props.names = ['n1', 'late']
    await settle()
    assert.equal(byTestID('wizard-submit')?.disabled, true)
    assert.ok(document.body.textContent.includes(t('cluster.block.nameTaken')))
  })
  test('密码会明文经过网络时（管理页是别处打开的 http）先警告：没有勾选就不发，按回车也不发（D21）', async () => {
    const start = async () => {
      page.unmount()
      await wizard()
      await toForm()
      fill(password(), 'pw')
      await settle()
    }
    // 本机上打开的 http 不经过网络，不用勾
    await onAddress('http://127.0.0.1:2048', async () => {
      await start()
      assert.ok(byTestID('wizard-plaintext') === undefined, '警告')
      assert.equal(byTestID('wizard-submit')?.disabled, false)
    })
    await onAddress('http://admin.example.com', async () => {
      await start()
      assert.ok(byTestID('wizard-plaintext') !== undefined, '警告')
      assert.equal(byTestID('wizard-submit')?.disabled, true)
      click(byTestID('wizard-submit'))
      fire(password(), 'keydown', 'Enter')
      await settle()
      assert.equal(count('/api/cluster/nodes'), 0)
      tick(byTestID('wizard-plaintext-ack'), true)
      await settle()
      click(byTestID('wizard-submit'))
      await settle()
      const adds = sent.filter(({ path }) => path === '/api/cluster/nodes')
      assert.deepEqual(
        adds.map(({ body }) => [body?.password, body?.plaintext_ack]),
        [['pw', true]],
      )
    })
  })
  test('地址写得不对：在输入框里按回车也不去获取', async () => {
    for (const host of ['', 'node 2', 'http://node2.example.com']) {
      fill(byTestID('wizard-host'), host)
      await settle()
      assert.equal(byTestID('wizard-probe')?.disabled, true)
      fire(byTestID('wizard-host'), 'keydown', 'Enter')
      await settle()
    }
    assert.deepEqual(sent, [])
    fill(byTestID('wizard-host'), 'node2.example.com')
    await settle()
    fire(byTestID('wizard-host'), 'keydown', 'Enter')
    await settle()
    assert.equal(count('/api/cluster/nodes/probe'), 1)
  })
  test('主机密钥与另一台节点相同：提醒并写明是哪一台（D62）', async () => {
    const warned = () =>
      document.body.textContent.includes(tf('cluster.wizard.sameKey', { name: 'n1' }))
    await toForm()
    click(button(t('cluster.wizard.back')))
    await settle()
    assert.equal(warned(), false)
    routes['POST /api/cluster/nodes/probe'] = () => probed({ same_key_as: 'n1' })
    click(button(t('cluster.wizard.probeAgain')))
    await settle()
    assert.equal(warned(), true)
  })
  test('添加被拒而探测结果已经用掉：回到第一步重新获取，写着原因', async () => {
    await toForm()
    fill(password(), 'pw')
    await settle()
    routes['POST /api/cluster/nodes'] = problem(409, 'cluster_probe_expired', '探测结果过期了')
    click(byTestID('wizard-submit'))
    await settle()
    assert.ok(byTestID('wizard-probe') !== undefined, '第一步')
    assert.ok(password() === undefined, '密码')
    assert.equal(byTestID('wizard-host')?.value, 'node2.example.com')
    assert.equal(byTestID('wizard-error')?.textContent.trim(), '探测结果过期了')
  })
  test('装机进度每 2 秒读一次，窗口看不见时不读；装完就不再读，刷新一次节点列表', async () => {
    let state = 'running'
    routes['POST /api/cluster/nodes'] = () => Response.json({ node_id: 'n-2', state: 'x' })
    routes['GET /api/cluster/nodes/n-2'] = () =>
      Response.json({ ...row({ id: 'n-2' }), provision: { state, failed_step: '', steps: [] } })
    const reads = () => count('/api/cluster/nodes/n-2')
    await toForm()
    fill(password(), 'pw')
    await settle()
    click(byTestID('wizard-submit'))
    await settle()
    assert.deepEqual([reads(), refreshes], [1, 1])
    await advance(4000)
    assert.equal(reads(), 3)
    setVisibility('hidden')
    await advance(4000)
    assert.equal(reads(), 3)
    setVisibility('visible')
    state = 'done'
    await advance(2000)
    assert.deepEqual([reads(), refreshes], [4, 2])
    assert.ok(byTestID('wizard-done') !== undefined, '装完')
    await advance(10_000)
    assert.deepEqual([reads(), refreshes], [4, 2])
  })
  test('“装完自动分配账户”现在不能勾，提交的总是不分配（C4 起生效）', async () => {
    await toForm()
    assert.equal(byTestID('wizard-auto-assign')?.disabled, true)
    fill(password(), 'pw')
    await settle()
    click(byTestID('wizard-submit'))
    await settle()
    const add = sent.find(({ path }) => path === '/api/cluster/nodes')
    assert.equal(add?.body?.auto_assign, false)
  })
  test('填到一半时 Esc 不关', async () => {
    pressEscape()
    assert.equal(closed, 1)
    fill(byTestID('wizard-host'), 'node2.example.com')
    pressEscape()
    assert.equal(closed, 1)
  })
})

describe('节点的对话框', () => {
  test('删除默认清掉节点上的数据，不强制', async () => {
    routes['DELETE /api/cluster/nodes/n-1?wipe=1'] = () =>
      Response.json({ node_id: 'n-1', op: 'delete' })
    page = await mount(NodeActionDialog, { kind: 'remove', row: row() })
    assert.ok(byTestID('node-remove-force') === undefined, '强制删除')
    click(byTestID('node-remove-submit'))
    await settle()
    assert.deepEqual(
      sent.map(({ method, path }) => [method, path]),
      [['DELETE', '/api/cluster/nodes/n-1?wipe=1']],
    )
  })
  test('S23 直连管理地址：确认之前不请求，关掉之后页面上没有它', async () => {
    const url = 'http://n-1.localhost:42048/?admin_token=sentinel'
    routes['POST /api/cluster/nodes/n-1/reveal-admin'] = () =>
      Response.json({ local_url: url, ssh_hint: 'ssh -N', local_port: 42048 })
    const notices: string[] = []
    page = await mount(NodeActionDialog, {
      kind: 'reveal',
      row: row(),
      onNotice: (message: string) => notices.push(message),
    })
    await advance(5000)
    assert.deepEqual(sent, [])
    assert.ok(document.body.textContent.includes(t('servers.revealIntro')))
    click(byTestID('node-reveal-submit'))
    await settle()
    assert.equal(count('/api/cluster/nodes/n-1/reveal-admin'), 1)
    assert.equal(byTestID('node-reveal-url')?.value, url)
    // 提示条在对话框关掉之后还在，地址不能写到那里
    assert.deepEqual(notices, [])
    page.unmount()
    assert.ok(byTestID('node-reveal-url') === undefined, '地址')
  })
})

describe('节点的详情与装机进度', () => {
  test('IPv6 的地址加方括号', async () => {
    page = await mount(NodeDetail, { row: row({ host: '2001:db8::5' }), niceWanted: null })
    assert.ok(document.body.textContent.includes('[2001:db8::5]:22'))
  })
  test('步骤的输出是节点上来的文字，照原样写，不当成 HTML', async () => {
    const output = ['<img src=x onerror=alert(1)>', 'a & b']
    const step = {
      name: 'bundle',
      state: 'done',
      error: '',
      need_root: false,
      note: '',
      warnings: [],
      output,
    } as unknown as ClusterProvisionStep
    page = await mount(ProvisionSteps, { steps: [step] })
    assert.equal(all((element) => element.tagName === 'PRE')[0]?.textContent, output.join('\n'))
  })
  test('进行中的一步按主控的时钟走表，不受正在查看的节点的时钟影响', async () => {
    // 主控的时钟比浏览器慢 1 小时，节点的快 10 分钟
    const hour = 3_600_000
    for (let i = 0; i < 10; i += 1) controllerClock.sync(NOW - hour)
    syncServerClock(new Date(NOW + 600_000).toISOString())
    const step: ClusterProvisionStep = {
      name: 'bundle',
      state: 'running',
      category: '',
      error: '',
      started: new Date(NOW - hour - 65_000).toISOString(),
      need_root: false,
      note: '',
      warnings: [],
      output: [],
    } as unknown as ClusterProvisionStep
    page = await mount(ProvisionSteps, { steps: [step] })
    assert.match(document.body.textContent, /(?<!\d)1m05s/)
    await advance(3000)
    assert.match(document.body.textContent, /(?<!\d)1m08s/)
  })
})

describe('服务器页的表格', () => {
  const panel = (nodes: ClusterNodeRow[], more: object = {}) =>
    mount(ServersPanel, {
      data: list(nodes),
      error: '',
      ready: true,
      current: '',
      viewBusy: false,
      ...more,
    })
  // buttons 为各节点那一行里文字为 text 的按钮
  const buttons = (text: string) =>
    all((element) => element.tagName === 'BUTTON' && element.textContent.trim() === text)
  const version = {
    sha256: 'a',
    revision: 'abc',
    modified: false,
    shipped_sha256: 'a',
    match: true,
    controller_newer: false,
  }

  beforeEach(() => {
    routes['GET /api/cluster/settings'] = () => settings()
  })

  test('重启先问一次，写明是哪一台：回答之前与取消之后都不发，确认了才发', async () => {
    const restarts = () => count('/api/cluster/nodes/n-1/restart')
    page = await panel([row()])
    for (const confirmed of [false, true]) {
      click(button(t('servers.restart')))
      await settle()
      assert.equal(confirmState.message, tf('servers.restartConfirm', { name: 'n1' }))
      assert.equal(restarts(), 0)
      settleConfirm(confirmed)
      await settle()
      assert.equal(restarts(), confirmed ? 1 : 0)
    }
  })
  test('打开时与之后每 5 秒要求刷新一次；窗口看不见时不刷新，离开这一页之后也不', async () => {
    let asked = 0
    page = await panel([row()], { onRefresh: () => (asked += 1) })
    assert.equal(asked, 1)
    await advance(10_000)
    assert.equal(asked, 3)
    setVisibility('hidden')
    await advance(10_000)
    assert.equal(asked, 3)
    setVisibility('visible')
    await advance(5000)
    assert.equal(asked, 4)
    // 卸载之后 Vue 不再派发事件，定时器停没停看不出来：直接看有没有清掉
    const cleared = mock.method(window, 'clearInterval')
    page.unmount()
    const calls = cleared.mock.callCount()
    cleared.mock.restore()
    assert.equal(calls, 1)
    await advance(10_000)
    assert.equal(asked, 4)
  })
  test('“查看”只有能查看、又不是正在查看的节点才能点；正在切换时都不能', async () => {
    const nodes = [
      row({ id: 'n-1', version }),
      row({ id: 'n-2', version }),
      row({ id: 'n-3', state: 'lost', version }),
      row({ id: 'n-4', version: null }),
    ]
    const viewable = () => buttons(t('servers.view')).map((element) => !element.disabled)
    page = await panel(nodes, { current: 'n-1' })
    assert.deepEqual(viewable(), [false, true, false, false])
    page.unmount()
    page = await panel(nodes, { viewBusy: true })
    assert.deepEqual(viewable(), [false, false, false, false])
  })
  test('按钮、错误与详情在按看得见的宽度排的一层里（窄屏时不用横向滚动）', async () => {
    page = await panel([row({ last_error: '连不上' })])
    click(button(t('servers.detail')))
    await settle()
    const extra = byTestID('node-extra')!
    assert.match(extra.className, /\bsticky\b.*\bw-\[calc\(100cqw-1\.5rem\)\]/)
    for (const inside of [
      byTestID('node-error'),
      byTestID('node-detail'),
      button(t('servers.remove')),
    ]) {
      assert.equal(extra.contains(inside ?? null), true)
    }
    let container = extra.parentNode
    while (container !== null && !/@container/.test((container as typeof extra).className)) {
      container = container.parentNode
    }
    assert.match((container as typeof extra | null)?.className ?? '', /overflow-x-auto/)
  })

  // reopen 点一台节点的“重新授权”或“重试”（label）：先读详情，再打开向导
  async function reopen(label: string, node: ClusterNodeRow, steps: object[] = []): Promise<void> {
    routes['GET /api/cluster/nodes/n-1'] = () =>
      Response.json({ ...node, provision: { ...node.provision, steps } })
    page = await panel([node])
    click(button(label))
    await settle()
  }
  const retries = () =>
    sent
      .filter(({ path }) => path === '/api/cluster/nodes/n-1/provision/retry')
      .map(({ body }) => body)

  test('主机密钥变了的重新授权：从获取指纹开始，要填预期指纹，不提供“无法核对”，之后才要密码（D63）', async () => {
    routes['POST /api/cluster/nodes/probe'] = () => probed({ changed: true })
    await reopen(t('servers.reauthorize'), row({ state: 'host_key_changed' }))
    assert.ok(byTestID('wizard-probe') !== undefined, '获取指纹')
    assert.ok(byTestID('wizard-password') === undefined, '密码')
    click(byTestID('wizard-probe'))
    await settle()
    assert.ok(byTestID('wizard-fingerprint')?.textContent.includes(key('b')))
    assert.ok(byTestID('wizard-unverified') === undefined, '无法核对')
    assert.equal(byTestID('wizard-confirm')?.disabled, true)
    fill(byTestID('wizard-expected'), key('b'))
    await settle()
    click(byTestID('wizard-confirm'))
    await settle()
    fill(byTestID('wizard-password'), 'pw')
    await settle()
    click(byTestID('wizard-submit'))
    await settle()
    assert.deepEqual(retries(), [
      {
        password: 'pw',
        probe_id: 'p-1',
        fingerprint_confirmed: key('b'),
        expected_fingerprint: key('b'),
        plaintext_ack: false,
      },
    ])
  })
  test('装机途中主机密钥变了（状态仍是装机失败）：点“重试”也从获取指纹开始', async () => {
    const provision = { state: 'failed', step: '', failed_step: 'bundle', need_root: false }
    const step = { name: 'bundle', state: 'failed', category: 'host_key_changed' }
    const node = row({ state: 'provision_failed', provision } as Partial<ClusterNodeRow>)
    await reopen(t('servers.retry'), node, [step])
    assert.ok(byTestID('wizard-probe') !== undefined, '获取指纹')
    assert.ok(byTestID('wizard-submit') === undefined, '重试')
    page.unmount()
    // 别的原因失败的直接重试
    await reopen(t('servers.retry'), node, [{ ...step, category: 'failed' }])
    assert.ok(byTestID('wizard-probe') === undefined, '获取指纹')
    assert.equal(byTestID('wizard-submit')?.disabled, false)
  })
  test('主控密钥被拒绝的重新授权：直接要密码；会明文经过网络时同样先警告', async () => {
    await onAddress('http://admin.example.com', async () => {
      await reopen(t('servers.reauthorize'), row({ state: 'key_refused' }))
      assert.ok(byTestID('wizard-probe') === undefined, '获取指纹')
      assert.ok(byTestID('wizard-plaintext') !== undefined, '警告')
      fill(byTestID('wizard-password'), 'pw')
      await settle()
      fire(byTestID('wizard-password'), 'keydown', 'Enter')
      await settle()
      assert.deepEqual(retries(), [])
      tick(byTestID('wizard-plaintext-ack'), true)
      await settle()
      click(byTestID('wizard-submit'))
      await settle()
      assert.deepEqual(
        retries().map((body) => [body?.password, body?.probe_id, body?.plaintext_ack]),
        [['pw', '', true]],
      )
    })
  })
})
