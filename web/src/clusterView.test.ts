import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { afterEach, describe, mock, test } from 'node:test'
import type { ClusterNodeRow, ClusterProbeResult, ClusterSettings, HostStats } from './cluster.ts'
import {
  addBody,
  alertTone,
  capacityValue,
  CLUSTER_SETTINGS,
  clusterHeaders,
  clusterSettingValue,
  confirmBlock,
  expectedState,
  formatAccounts,
  formatCapacity,
  formatHostStats,
  formatMillis,
  formatSeconds,
  getClusterNode,
  hostKeyInfo,
  hostPort,
  isCurrentView,
  isNodeAnswer,
  needsPlaintextAck,
  newWizard,
  NODE_STATES,
  NODE_VIEW_CSP,
  nodeActions,
  nodeViewable,
  normalizeFingerprint,
  onClusterNodeChange,
  parseSummary,
  probeBlock,
  PROVISION_STEPS,
  retryBody,
  retryMode,
  retryWizard,
  setClusterNode,
  settingInvalid,
  settingsPatch,
  stateLabelKey,
  stateText,
  stateTone,
  stepLabelKey,
  submitBlock,
  tabOrFallback,
  throttle,
  validHost,
  validInstallDir,
  validLoginUser,
  validNodeName,
  viewEpoch,
  viewSignal,
  visibleTabs,
  withClusterNode,
  wizardReducer,
  type WizardEvent,
  type WizardState,
} from './clusterView.ts'
import { clusterZhCN } from './i18n-cluster.ts'

// 多服务器页面规则的测试（npm test）：编号为规格 §9 的测试编号

const NODE = 'n-0a1b'
// 单机时的页签（与没有多服务器时 App.vue 的导航相同）
const TODAY_TABS = [
  'logs',
  'accounts',
  'vault',
  'models',
  'requests',
  'usage',
  'settings',
  'playground',
]

afterEach(() => setClusterNode(''))

function fingerprint(char: string): string {
  return `SHA256:${char.repeat(43)}`
}

function row(patch: Partial<ClusterNodeRow> = {}): ClusterNodeRow {
  return {
    id: NODE,
    name: 'n1',
    host: 'node1.example.com',
    ssh_port: 22,
    state: 'ready',
    install_dir: '/opt/aistudio2api',
    node_port: 2048,
    key_type: 'ssh-ed25519',
    fingerprint: fingerprint('a'),
    version: {
      sha256: 'a',
      revision: 'b',
      modified: false,
      shipped_sha256: 'a',
      match: true,
      controller_newer: false,
    },
    host_stats: null,
    accounts: { total: 0, ready: 0, pro: 0, ultra: 0 },
    workers: null,
    capacity: 8,
    capacity_override: 0,
    rtt_ms: 10,
    clock_skew_ms: 0,
    browser_nice: 5,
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

describe('单机、主控与节点（9.1～9.4）', () => {
  test('9.1 单机：摘要 404，页签与原来相同，没有请求头，地址不变', () => {
    assert.deepEqual(parseSummary(404, null), { mode: 'off' })
    assert.deepEqual(visibleTabs('off', ''), TODAY_TABS)
    assert.deepEqual(clusterHeaders('/api/status'), {})
    assert.equal(withClusterNode('/api/events?delta=1'), '/api/events?delta=1')
    assert.equal(
      withClusterNode('/api/usage/records.csv?from=1&to=2'),
      '/api/usage/records.csv?from=1&to=2',
    )
  })
  test('9.1 摘要出错、不是预期的内容都算单机', () => {
    for (const [status, body] of [
      [0, null],
      [401, { mode: 'controller' }],
      [500, { mode: 'controller' }],
      [200, null],
      [200, 'controller'],
      [200, {}],
      [200, { mode: 'off' }],
      [200, { mode: 1 }],
    ] as const) {
      assert.deepEqual(
        parseSummary(status, body),
        { mode: 'off' },
        `${status} ${JSON.stringify(body)}`,
      )
    }
  })
  test('9.2 主控看本机：有服务器页，没有请求头', () => {
    const summary = parseSummary(200, { mode: 'controller', controller_id: 'c-1', nodes: 2 })
    assert.deepEqual(summary, { mode: 'controller', controllerID: 'c-1', nodes: 2 })
    const tabs = visibleTabs('controller', '')
    assert.ok(tabs.includes('servers'))
    assert.deepEqual(
      tabs.filter((tab) => tab !== 'servers'),
      TODAY_TABS,
    )
    assert.deepEqual(clusterHeaders('/api/status'), {})
    setClusterNode('local')
    assert.equal(getClusterNode(), '')
    assert.deepEqual(clusterHeaders('/api/status'), {})
  })
  test('9.3 查看节点：管理请求带请求头，多服务器接口与资料库不带，地址加参数并保留原有的', () => {
    setClusterNode(NODE)
    for (const path of [
      '/api/status',
      '/api/config',
      '/api/accounts/plan-limits/clear',
      '/api/usage?from=1',
    ]) {
      assert.deepEqual(clusterHeaders(path), { 'X-Cluster-Node': NODE }, path)
    }
    for (const path of [
      '/api/cluster/nodes',
      '/api/cluster/summary',
      '/api/vault',
      '/api/vault?since=1',
      '/api/vault/profiles/import',
      '/v1/models',
    ]) {
      assert.deepEqual(clusterHeaders(path), {}, path)
      assert.equal(withClusterNode(path), path)
    }
    assert.equal(withClusterNode('/api/events?delta=1'), `/api/events?delta=1&cluster_node=${NODE}`)
    assert.equal(withClusterNode('/api/events'), `/api/events?cluster_node=${NODE}`)
    assert.equal(
      withClusterNode('/api/usage/records.csv?from=1&model=a%26b'),
      `/api/usage/records.csv?from=1&model=a%26b&cluster_node=${NODE}`,
    )
    assert.equal(
      withClusterNode('/api/usage/records.csv?'),
      `/api/usage/records.csv?cluster_node=${NODE}`,
    )
    const tabs = visibleTabs('controller', NODE)
    assert.ok(tabs.includes('servers') && tabs.includes('settings'))
    assert.ok(!tabs.includes('vault') && !tabs.includes('playground'))
  })
  test('9.4 节点自己的管理页：没有服务器页，有横幅用的节点 ID', () => {
    const summary = parseSummary(200, {
      mode: 'node',
      node_id: NODE,
      controller_id: 'c-1',
      claimed: false,
      inert_reason: 'unclaimed',
    })
    assert.deepEqual(summary, {
      mode: 'node',
      nodeID: NODE,
      claimed: false,
      inertReason: 'unclaimed',
    })
    assert.deepEqual(visibleTabs('node', ''), TODAY_TABS)
    assert.match(clusterZhCN['nodeView.nodeMode'], /^本机是集群节点 \{id\}，由主控管理/)
  })
})

describe('密码与输入校验（9.5、9.6）', () => {
  test('9.5 不是 HTTPS、也不是本机打开时要确认明文', () => {
    for (const [protocol, host, want] of [
      ['https:', 'panel.example.com', false],
      ['http:', '127.0.0.1', false],
      ['http:', '[::1]', false],
      ['http:', 'localhost', false],
      ['http:', 'LOCALHOST', false],
      ['http:', 'panel.example.com', true],
      ['http:', '192.0.2.10', true],
      ['http:', 'localhost.example.com', true],
    ] as const) {
      assert.equal(needsPlaintextAck(protocol, host), want, `${protocol}//${host}`)
    }
  })

  // internal/cluster/nodes_test.go 的 TestNodeInputValidation 的各行，另加 IPv6 地址与末尾换行几行
  const long = `/opt/${'a'.repeat(195)}`
  const label62 = `${'a'.repeat(62)}.`
  const rows: readonly [string, (value: string) => boolean, string, boolean][] = [
    ['install_dir', validInstallDir, '/opt/aistudio2api', true],
    ['install_dir', validInstallDir, '/srv/a/b', true],
    ['install_dir', validInstallDir, '/data/aistudio2api', true],
    ['install_dir', validInstallDir, '/www/wwwroot/x', true],
    ['install_dir', validInstallDir, '/opt/a.b_c-d/...x', true],
    ['install_dir', validInstallDir, long, true],
    ['install_dir', validInstallDir, `${long}a`, false],
    ['install_dir', validInstallDir, '/opt/x;rm -rf', false],
    ['install_dir', validInstallDir, '/opt/$(id)', false],
    ['install_dir', validInstallDir, '/opt/`id`', false],
    ['install_dir', validInstallDir, '/opt/../etc', false],
    ['install_dir', validInstallDir, '/opt/x/..', false],
    ['install_dir', validInstallDir, '/opt/./x', false],
    ['install_dir', validInstallDir, '/opt/x\ny', false],
    ['install_dir', validInstallDir, '/opt/x\n', false],
    ['install_dir', validInstallDir, '/opt/a b', false],
    ['install_dir', validInstallDir, '/opt//x', false],
    ['install_dir', validInstallDir, '/opt/x/', false],
    ['install_dir', validInstallDir, '/', false],
    ['install_dir', validInstallDir, '', false],
    ['install_dir', validInstallDir, 'opt/x', false],
    ['install_dir', validInstallDir, '/opt', false],
    ['install_dir', validInstallDir, '/www/wwwroot', false],
    ['install_dir', validInstallDir, '/www/other', false],
    ['install_dir', validInstallDir, '/etc/x', false],
    ['install_dir', validInstallDir, ['', 'root'].join('/'), false],
    ['install_dir', validInstallDir, ['', 'root', 'x'].join('/'), false],
    ['install_dir', validInstallDir, ['', 'home', 'ubuntu', 'x'].join('/'), false],
    ['install_dir', validInstallDir, '/usr/local/sbin', false],
    ['install_dir', validInstallDir, '/usr/local/bin', false],
    ['install_dir', validInstallDir, '/usr/local/lib/aistudio2api', false],
    ['install_dir', validInstallDir, '/tmp/x', false],
    ['install_dir', validInstallDir, '/var/tmp/x', false],
    ['install_dir', validInstallDir, '/dev/shm/x', false],
    ['install_dir', validInstallDir, '/var/spool/x', false],
    ['install_dir', validInstallDir, '/opt/节点', false],
    ['name', validNodeName, 'n1', true],
    ['name', validNodeName, '节点-1.a_b', true],
    ['name', validNodeName, '节'.repeat(32), true],
    ['name', validNodeName, '节'.repeat(33), false],
    ['name', validNodeName, '', false],
    ['name', validNodeName, 'a"b', false],
    ['name', validNodeName, "a'b", false],
    ['name', validNodeName, 'a|b', false],
    ['name', validNodeName, 'a b', false],
    ['name', validNodeName, 'a\nb', false],
    ['name', validNodeName, 'a；b', false],
    ['user', validLoginUser, 'root', true],
    ['user', validLoginUser, 'ubuntu', true],
    ['user', validLoginUser, '_svc-1', true],
    ['user', validLoginUser, 'Root', false],
    ['user', validLoginUser, 'a b', false],
    ['user', validLoginUser, '1abc', false],
    ['user', validLoginUser, 'a;id', false],
    ['user', validLoginUser, `a${'b'.repeat(32)}`, false],
    ['user', validLoginUser, '', false],
    ['host', validHost, 'node1.example.com', true],
    ['host', validHost, '127.0.0.1', true],
    ['host', validHost, '::1', true],
    ['host', validHost, '1:2:3:4:5:6:7:8', true],
    ['host', validHost, '1:2:3:4:5:6:7:8:9', false],
    ['host', validHost, '1::2::3', false],
    ['host', validHost, 'example', true],
    ['host', validHost, `${'a'.repeat(63)}.example.com`, true],
    ['host', validHost, `${'a'.repeat(64)}.example.com`, false],
    ['host', validHost, `${label62.repeat(4)}a`, true],
    ['host', validHost, `${label62.repeat(4)}ab`, false],
    ['host', validHost, 'a..b', false],
    ['host', validHost, '-x', false],
    ['host', validHost, 'x-.example.com', false],
    ['host', validHost, 'node1.example.com.', false],
    ['host', validHost, 'node1.example.com:22', false],
    ['host', validHost, '[127.0.0.1]', false],
    ['host', validHost, 'node1.example.com;id', false],
    ['host', validHost, 'node1.example.com\n', false],
    ['host', validHost, 'user@node1.example.com', false],
    ['host', validHost, '', false],
  ]
  test('9.6 校验与服务端的表相同', () => {
    for (const [field, check, value, want] of rows) {
      assert.equal(check(value), want, `${field} ${JSON.stringify(value)}`)
    }
  })
  test('9.6 指纹的几种写法', () => {
    const want = fingerprint('a')
    assert.equal(normalizeFingerprint(want), want)
    assert.equal(normalizeFingerprint(`  ${want.slice('SHA256:'.length)}=\n`), want)
    for (const bad of [
      '',
      want.slice(0, 49),
      `${want}A`,
      `MD5:${want.slice(7)}`,
      `${want.slice(0, 49)}!`,
    ]) {
      assert.equal(normalizeFingerprint(bad), null, bad)
    }
  })
  test('主机密钥类型对应的公钥文件', () => {
    assert.deepEqual(hostKeyInfo('ssh-ed25519'), {
      name: 'ED25519',
      file: '/etc/ssh/ssh_host_ed25519_key.pub',
    })
    assert.equal(hostKeyInfo('ecdsa-sha2-nistp256').file, '/etc/ssh/ssh_host_ecdsa_key.pub')
    assert.equal(hostKeyInfo('ssh-rsa').name, 'RSA')
    assert.equal(hostKeyInfo('rsa-sha2-512').name, 'RSA')
  })
  test('地址与端口：IPv6 加方括号', () => {
    assert.equal(hostPort('2001:db8::5', 22), '[2001:db8::5]:22')
    assert.equal(hostPort('192.0.2.10', 22), '192.0.2.10:22')
    assert.equal(hostPort('node1.example.com', 2222), 'node1.example.com:2222')
  })
})

describe('节点状态与行内操作（9.7）', () => {
  // 规格 §0.8 的派生状态（internal/cluster/status.go）
  const states = [
    'deleting',
    'provisioning',
    'provision_failed',
    'host_key_changed',
    'key_refused',
    'restarting',
    'connecting',
    'lost',
    'suspect',
    'incompatible',
    'inert',
    'running',
    'waiting_claim',
    'ready',
  ]
  test('9.7 每个状态都有颜色与文字，不认识的为中性', () => {
    assert.deepEqual([...NODE_STATES].sort(), [...states].sort())
    for (const state of states) {
      assert.notEqual(stateTone(state), 'neutral', state)
      assert.equal(stateLabelKey(state), `cluster.state.${state}`)
      assert.ok(Object.hasOwn(clusterZhCN, stateLabelKey(state)), state)
    }
    for (const state of ['', 'toString', 'something_new']) {
      assert.equal(stateTone(state), 'neutral')
      assert.equal(stateLabelKey(state), 'cluster.state.unknown')
    }
    assert.equal(stateTone('ready'), 'ok')
    assert.equal(stateTone('key_refused'), 'bad')
    assert.equal(stateTone('restarting'), 'busy')
  })
  test('9.7 与 Go 的常量相同', () => {
    const source = readFileSync(
      new URL('../../internal/cluster/status.go', import.meta.url),
      'utf8',
    )
    const found = [...source.matchAll(/^\tNodeState\w+\s*=\s*"(\w+)"/gm)].map((match) => match[1])
    const inert = 'inert' // 与节点自己报的状态共用 proto.go 的常量
    assert.deepEqual([...new Set([...found, inert])].sort(), [...states].sort())
    const provision = readFileSync(
      new URL('../../internal/cluster/fleet/provision.go', import.meta.url),
      'utf8',
    )
    const block = provision.slice(0, provision.indexOf('StepPending'))
    const steps = [...block.matchAll(/^\tStep\w+\s*=\s*"([\w-]+)"/gm)].map((match) => match[1])
    assert.deepEqual(steps, [...PROVISION_STEPS])
  })
  test('就绪写账户数，装机失败写第几步', () => {
    assert.deepEqual(stateText(row()), {
      key: 'cluster.state.readyCount',
      values: { count: 0 },
    })
    assert.equal(stateText(row({ accounts: null })).key, 'cluster.state.ready')
    const failed = row({
      state: 'provision_failed',
      provision: { state: 'failed', step: '', failed_step: 'root-setup', need_root: true },
    })
    assert.deepEqual(stateText(failed), {
      key: 'cluster.state.provisionFailedStep',
      values: { step: 4 },
    })
    failed.provision.failed_step = 'later'
    assert.equal(stateText(failed).key, 'cluster.state.provision_failed')
    assert.equal(stepLabelKey('env-parity'), 'cluster.step.env-parity')
    assert.equal(stepLabelKey('later'), undefined)
  })
  test('只能查看现在连着、有状态的节点', () => {
    for (const state of states) {
      const want = ['ready', 'inert', 'running', 'waiting_claim', 'suspect'].includes(state)
      assert.equal(nodeViewable(row({ state })), want, state)
    }
    assert.equal(nodeViewable(row({ version: null })), false)
  })
  test('一行能点的操作', () => {
    const op = (name: string, state: 'running' | 'done' | 'failed') => ({
      name,
      state,
      error: '',
      started: '',
    })
    const provision = {
      state: 'failed',
      step: '',
      failed_step: 'start',
      need_root: false,
    } as const
    assert.deepEqual(nodeActions(row()), {
      view: true,
      retry: false,
      reauthorize: false,
      restart: true,
      remove: true,
      force: false,
      reveal: true,
      capacity: true,
    })
    assert.equal(nodeActions(row({ provision })).retry, true)
    const refused = nodeActions(row({ state: 'key_refused', provision }))
    assert.deepEqual([refused.retry, refused.reauthorize, refused.restart], [false, true, false])
    assert.equal(nodeActions(row({ state: 'host_key_changed' })).reauthorize, true)
    for (const busy of [
      row({ op: op('restart', 'running'), provision }),
      row({ state: 'provisioning', provision }),
      row({ state: 'restarting', provision }),
      row({ state: 'deleting', op: op('delete', 'running'), provision }),
    ]) {
      const actions = nodeActions(busy)
      assert.deepEqual(
        [actions.retry, actions.restart, actions.remove, actions.force],
        [false, false, false, false],
        busy.state,
      )
    }
    assert.equal(nodeActions(row({ op: op('delete', 'failed') })).force, true)
    assert.equal(nodeActions(row({ op: op('restart', 'failed') })).force, false)
    const left = nodeActions(row({ state: 'deleting' }))
    assert.deepEqual(
      [left.remove, left.force, left.reveal, left.capacity],
      [true, true, false, false],
    )
    const fresh = nodeActions(row({ node_port: 0 }))
    assert.deepEqual([fresh.restart, fresh.reveal], [false, false])
  })
  test('告警的颜色', () => {
    assert.equal(alertTone('version_mismatch'), 'bad')
    assert.equal(alertTone('controller_newer'), 'neutral')
    assert.equal(alertTone('clock_skew'), 'warn')
    assert.equal(alertTone('something_new'), 'warn')
  })
})

describe('显示', () => {
  const stats: HostStats = {
    cpus: 16,
    load1: 4,
    cpu_busy: 0.374,
    mem_total_mb: 64 * 1024,
    mem_avail_mb: 40 * 1024,
    disk_free_mb: 180 * 1024,
    camoufox_procs: 3,
  }
  test('机器指标与容量', () => {
    assert.deepEqual(formatHostStats(stats), {
      cpu: '37%',
      load: '0.25',
      memory: '24.0 / 64.0 GB',
      disk: '180 GB',
    })
    const first: HostStats = { ...stats }
    delete first.cpu_busy
    assert.equal(formatHostStats(first).cpu, '—')
    assert.deepEqual(formatHostStats(null), { cpu: '—', load: '—', memory: '—', disk: '—' })
    assert.equal(formatCapacity(stats, 48), '3 / 48')
    assert.equal(formatCapacity(null, 8), '— / 8')
    assert.equal(formatAccounts({ total: 5, ready: 4, pro: 2, ultra: 1 }), '5（2/1）')
    assert.equal(formatAccounts(null), '—')
  })
  test('时间', () => {
    assert.equal(formatMillis(null), '—')
    assert.equal(formatMillis(0), '0 ms')
    assert.equal(formatMillis(-999), '-999 ms')
    assert.equal(formatMillis(-1500), '-1.5 s')
    assert.equal(formatSeconds(59.4), '59s')
    assert.equal(formatSeconds(65), '1m05s')
    assert.equal(formatSeconds(-1), '0s')
  })
})

describe('添加服务器向导（9.8）', () => {
  const probe: ClusterProbeResult = {
    probe_id: 'p-1',
    addr: 'node1.example.com:22',
    key_type: 'ssh-ed25519',
    fingerprint: fingerprint('a'),
    known: false,
    changed: false,
    known_node: '',
    same_key_as: '',
    expires_in: 600,
  }
  // other 为另一把主机密钥
  const other = { ...probe, fingerprint: fingerprint('c') }
  const run = (state: WizardState, ...events: WizardEvent[]) => events.reduce(wizardReducer, state)
  const edit = (fields: Extract<WizardEvent, { type: 'edit' }>['fields']): WizardEvent => ({
    type: 'edit',
    fields,
  })
  const probed = (state: WizardState, result: ClusterProbeResult = probe) =>
    run(state, { type: 'probe-start' }, { type: 'probe-done', result })
  const atConfirm = (plaintext = false) =>
    probed(run(newWizard(plaintext, ['n1']), edit({ host: 'node1.example.com' })))
  const atForm = (plaintext = false) =>
    run(atConfirm(plaintext), edit({ expected: probe.fingerprint }), { type: 'confirm' })

  test('9.8 填地址 → 核对指纹 → 登录与安装 → 提交 → 看进度', () => {
    let state = newWizard(false, [])
    assert.equal(state.step, 'probe')
    assert.equal(probeBlock(state), 'host')
    assert.equal(run(state, { type: 'probe-start' }).busy, '')
    state = run(state, edit({ host: 'node1.example.com', sshPort: '0' }))
    assert.equal(probeBlock(state), 'port')
    state = run(state, edit({ sshPort: '22' }), { type: 'probe-start' })
    assert.equal(state.busy, 'probe')
    state = run(state, { type: 'probe-done', result: probe })
    assert.deepEqual([state.step, state.busy], ['confirm', ''])
    state = run(state, edit({ expected: probe.fingerprint }), { type: 'confirm' })
    assert.equal(state.step, 'form')
    assert.equal(submitBlock(state), 'password')
    assert.equal(run(state, { type: 'submit-start' }).busy, '')
    state = run(state, edit({ hasPassword: true }), { type: 'submit-start' })
    assert.equal(state.busy, 'submit')
    state = run(state, { type: 'submit-done', nodeID: NODE })
    assert.deepEqual([state.step, state.nodeID, state.busy], ['progress', NODE, ''])
    assert.equal(state.hasPassword, false)
  })
  test('9.8 指纹不一致、写法不对时不能确认，也不能靠勾选绕过', () => {
    const state = atConfirm()
    for (const [expected, check, block] of [
      [fingerprint('b'), 'mismatch', 'expectedMismatch'],
      ['SHA256:short', 'format', 'expectedFormat'],
    ] as const) {
      const next = run(state, edit({ expected, unverified: true }))
      assert.equal(expectedState(next), check)
      assert.equal(confirmBlock(next), block)
      assert.equal(run(next, { type: 'confirm' }).step, 'confirm')
    }
    assert.equal(expectedState(run(state, edit({ expected: probe.fingerprint.slice(7) }))), 'match')
  })
  test('9.8 没有预期指纹时要勾“无法核对指纹”', () => {
    const state = atConfirm()
    assert.equal(confirmBlock(state), 'unverified')
    assert.equal(run(state, { type: 'confirm' }).step, 'confirm')
    const acked = run(state, edit({ unverified: true }), { type: 'confirm' })
    assert.equal(acked.step, 'form')
    const body = addBody(acked, 'x')
    assert.deepEqual([body.expected_fingerprint, body.fingerprint_unverified_ack], ['', true])
    assert.equal(submitBlock(run(acked, edit({ unverified: false }))), 'unverified')
  })
  test('9.8 这个地址已经是节点时停在核对指纹', () => {
    const state = probed(run(newWizard(false, []), edit({ host: 'node1.example.com' })), {
      ...probe,
      known_node: 'n1',
    })
    assert.equal(confirmBlock(run(state, edit({ expected: probe.fingerprint }))), 'exists')
  })
  test('9.8 改了地址或端口：指纹、预期指纹与“无法核对”的勾选都作废（D63）', () => {
    const ticked = run(atConfirm(), edit({ unverified: true, expected: 'SHA256:x' }))
    for (const fields of [{ host: 'node2.example.com' }, { sshPort: '2222' }]) {
      const state = run(ticked, { type: 'back' }, edit(fields))
      assert.deepEqual([state.probe, state.expected, state.unverified], [null, '', false])
      assert.equal(submitBlock(state), 'probe')
      assert.equal(confirmBlock(probed(state, other)), 'unverified')
    }
    // 只改别的项，或写回同样的地址，不影响
    const same = run(ticked, edit({ name: 'n9', host: ticked.host, sshPort: ticked.sshPort }))
    assert.deepEqual([same.probe, same.unverified], [ticked.probe, true])
  })
  test('9.8 每次重新获取指纹都要重新勾“无法核对”：取回的可能是另一把主机密钥（D63）', () => {
    const ticked = run(atConfirm(), edit({ unverified: true }))
    assert.equal(confirmBlock(ticked), null)
    // 核对指纹这一步的“重新获取”
    assert.equal(confirmBlock(probed(ticked, other)), 'unverified')
    // 提交之后探测结果用掉了，回到第一步重新获取
    for (const code of ['cluster_fingerprint_mismatch', 'cluster_probe_expired']) {
      const state = run(
        ticked,
        { type: 'confirm' },
        edit({ hasPassword: true }),
        { type: 'submit-start' },
        { type: 'failed', code, message: 'm' },
      )
      assert.deepEqual([state.step, state.busy], ['probe', ''], code)
      assert.equal(confirmBlock(probed(state, other)), 'unverified', code)
    }
    // 获取失败之后再获取
    const failed = run(
      ticked,
      { type: 'probe-start' },
      { type: 'failed', code: 'cluster_probe_failed', message: 'm' },
    )
    assert.equal(confirmBlock(probed(failed, other)), 'unverified')
  })
  test('9.8 从登录那一步退回去，密码的输入框就没有了：回来要重新输', () => {
    const typed = run(atForm(), edit({ hasPassword: true }))
    assert.equal(submitBlock(typed), null)
    const again = run(typed, { type: 'back' }, { type: 'confirm' })
    assert.deepEqual([again.step, submitBlock(again)], ['form', 'password'])
    assert.equal(run(again, { type: 'submit-start' }).busy, '')
    // 重新确认主机密钥同样
    const repin = run(
      probed(retryWizard(row(), 'repin', true, false)),
      edit({ expected: probe.fingerprint }),
      { type: 'confirm' },
      edit({ hasPassword: true }),
    )
    assert.equal(submitBlock(repin), null)
    assert.equal(submitBlock(run(repin, { type: 'back' }, { type: 'confirm' })), 'password')
  })
  test('9.8 向导开着时别处加了同名的节点：提交之前就拦下', () => {
    const state = run(atForm(), edit({ hasPassword: true, name: 'late' }))
    assert.equal(submitBlock(state), null)
    const taken = run(state, { type: 'names', names: ['n1', 'late'] })
    assert.equal(submitBlock(taken), 'nameTaken')
    assert.equal(submitBlock(run(taken, { type: 'names', names: ['n1'] })), null)
  })
  test('9.8 密码会明文经过网络时要勾选确认', () => {
    const state = run(atForm(true), edit({ hasPassword: true }))
    assert.equal(submitBlock(state), 'plaintext')
    assert.equal(run(state, { type: 'submit-start' }).busy, '')
    const acked = run(state, edit({ plaintextAck: true }))
    assert.equal(submitBlock(acked), null)
    assert.equal(addBody(acked, 'x').plaintext_ack, true)
    const secure = run(atForm(false), edit({ hasPassword: true, plaintextAck: true }))
    assert.equal(addBody(secure, 'x').plaintext_ack, false)
  })
  test('9.8 安装目录、用户、名称、容量不对时不能提交', () => {
    const state = run(atForm(), edit({ hasPassword: true }))
    assert.equal(submitBlock(state), null)
    for (const [fields, block] of [
      [{ installDir: '/usr/local/sbin' }, 'installDir'],
      [{ installDir: '/opt/../etc' }, 'installDir'],
      [{ user: 'Root' }, 'user'],
      [{ name: 'a|b' }, 'name'],
      [{ name: ' n1 ' }, 'nameTaken'],
      [{ capacity: '513' }, 'capacity'],
      [{ capacity: '1.5' }, 'capacity'],
    ] as const) {
      assert.equal(submitBlock(run(state, edit(fields))), block, JSON.stringify(fields))
    }
    assert.equal(submitBlock(run(state, edit({ name: 'n2', capacity: '512' }))), null)
  })
  test('9.8 请求正文：填的每一项都在自己的字段里（取值都不是默认值，两个开关一开一关）', () => {
    const filled = run(
      atForm(),
      edit({
        hasPassword: true,
        expected: `${probe.fingerprint.slice('SHA256:'.length)}=`,
        user: ' ubuntu ',
        installDir: ' /srv/a2a ',
        name: 'n2',
        capacity: ' 48 ',
        ufw: true,
        disableRootPassword: false,
      }),
    )
    assert.equal(submitBlock(filled), null)
    const body = addBody(filled, 'x')
    assert.deepEqual(body, {
      probe_id: 'p-1',
      fingerprint_confirmed: probe.fingerprint,
      expected_fingerprint: probe.fingerprint,
      user: 'ubuntu',
      password: 'x',
      name: 'n2',
      install_dir: '/srv/a2a',
      capacity_override: 48,
      auto_assign: false,
      disable_root_password_login: false,
      ufw_controller_only: true,
      plaintext_ack: false,
      fingerprint_unverified_ack: false,
      controller_ip_changes: false,
    })
    const swapped = addBody(run(filled, edit({ ufw: false, disableRootPassword: true })), 'x')
    assert.deepEqual(
      [swapped.ufw_controller_only, swapped.disable_root_password_login],
      [false, true],
    )
  })
  test('9.8 请求正文：自动分配总是 false，留空的容量为 0，密码只由调用方给', () => {
    const state = run(
      atForm(),
      edit({
        hasPassword: true,
        name: ' n2 ',
        ufw: true,
        disableRootPassword: true,
        controllerIPChanges: true,
      }),
    )
    const password = `sentinel ${Math.random()}`
    assert.deepEqual(addBody(state, password), {
      probe_id: 'p-1',
      fingerprint_confirmed: probe.fingerprint,
      expected_fingerprint: probe.fingerprint,
      user: 'root',
      password,
      name: 'n2',
      install_dir: '/opt/aistudio2api',
      capacity_override: 0,
      auto_assign: false,
      disable_root_password_login: true,
      ufw_controller_only: true,
      plaintext_ack: false,
      fingerprint_unverified_ack: false,
      controller_ip_changes: true,
    })
    assert.ok(!JSON.stringify(state).includes('sentinel'))
  })
  test('9.8 每次回答之后都要重新输密码；探测结果用掉了的回到第一步', () => {
    const submitting = run(atForm(), edit({ hasPassword: true }), { type: 'submit-start' })
    const failed = (code: string) => run(submitting, { type: 'failed', code, message: 'm' })
    const input = failed('cluster_node_input')
    assert.deepEqual([input.step, input.hasPassword, input.busy], ['form', false, ''])
    assert.deepEqual(input.error, { code: 'cluster_node_input', message: 'm' })
    assert.notEqual(input.probe, null)
    for (const code of [
      'cluster_probe_expired',
      'cluster_fingerprint_mismatch',
      'cluster_expected_fingerprint_mismatch',
      'cluster_node_exists',
      'cluster_key_failed',
      'cluster_internal',
    ]) {
      const state = failed(code)
      assert.deepEqual([state.step, state.probe], ['probe', null], code)
    }
    const plaintext = failed('cluster_plaintext_ack_required')
    assert.deepEqual([plaintext.step, plaintext.plaintext], ['form', true])
    assert.equal(submitBlock(run(plaintext, edit({ hasPassword: true }))), 'plaintext')
  })
  test('9.8 获取指纹失败时停在第一步', () => {
    const state = run(
      newWizard(false, []),
      edit({ host: 'node1.example.com' }),
      { type: 'probe-start' },
      { type: 'failed', code: 'cluster_probe_failed', message: 'm' },
    )
    assert.deepEqual([state.step, state.busy, state.probe], ['probe', '', null])
  })
  test('9.8 重试：要 root 的失败步骤要密码，别的不要', () => {
    const plain = retryWizard(row(), 'retry', false, true)
    assert.equal(plain.step, 'form')
    assert.equal(submitBlock(plain), null)
    assert.equal(retryBody(plain, 'x').password, '')
    const root = retryWizard(row(), 'retry', true, false)
    assert.equal(submitBlock(root), 'password')
    const ready = run(root, edit({ hasPassword: true }))
    assert.equal(submitBlock(ready), null)
    assert.deepEqual(retryBody(ready, 'x'), {
      password: 'x',
      probe_id: '',
      fingerprint_confirmed: '',
      expected_fingerprint: '',
      plaintext_ack: false,
    })
    const asked = run(
      plain,
      { type: 'submit-start' },
      { type: 'failed', code: 'cluster_password_required', message: 'm' },
    )
    assert.deepEqual([asked.step, submitBlock(asked)], ['form', 'password'])
  })
  test('9.8 主控密钥被拒绝：只要密码', () => {
    assert.equal(retryMode('key_refused', ''), 'reauthorize')
    assert.equal(retryMode('provision_failed', 'key_refused'), 'reauthorize')
    const state = retryWizard(row(), 'reauthorize', false, false)
    assert.deepEqual([state.step, state.needRoot], ['form', true])
    assert.equal(submitBlock(state), 'password')
    assert.equal(submitBlock(run(state, edit({ hasPassword: true }))), null)
  })
  test('9.8 主机密钥变了：要重新获取，必须填预期指纹，不提供勾选', () => {
    assert.equal(retryMode('host_key_changed', ''), 'repin')
    assert.equal(retryMode('provision_failed', 'host_key_changed'), 'repin')
    assert.equal(retryMode('provision_failed', 'root_script'), 'retry')
    const state = retryWizard(row(), 'repin', true, false)
    assert.equal(state.step, 'probe')
    assert.equal(submitBlock(state), 'probe')
    const ready = probed(state, { ...probe, known_node: 'n1' })
    assert.equal(confirmBlock(ready), 'expectedRequired')
    assert.equal(confirmBlock(run(ready, edit({ unverified: true }))), 'expectedRequired')
    assert.equal(run(ready, edit({ unverified: true }), { type: 'confirm' }).step, 'confirm')
    const form = run(ready, edit({ expected: probe.fingerprint }), { type: 'confirm' })
    assert.equal(form.step, 'form')
    assert.equal(submitBlock(form), 'password')
    const body = retryBody(run(form, edit({ hasPassword: true })), 'x')
    assert.deepEqual(
      [body.probe_id, body.fingerprint_confirmed, body.expected_fingerprint],
      ['p-1', probe.fingerprint, probe.fingerprint],
    )
  })
  test('9.8 重试时服务端说主机密钥变了：改走重新确认；进度页失败后重来', () => {
    const state = run(
      retryWizard(row(), 'retry', false, false),
      { type: 'submit-start' },
      { type: 'failed', code: 'cluster_host_key_changed', message: 'm' },
    )
    assert.deepEqual([state.mode, state.step, state.needRoot], ['repin', 'probe', true])
    const reopened = run(
      { ...atForm(true), step: 'progress', nodeID: NODE, plaintextAck: true, hasPassword: true },
      { type: 'reopen', mode: 'retry', needRoot: true },
    )
    assert.deepEqual(
      [reopened.mode, reopened.step, reopened.nodeID, submitBlock(reopened)],
      ['retry', 'form', NODE, 'password'],
    )
    assert.equal(submitBlock(run(reopened, edit({ hasPassword: true }))), 'plaintext')
  })
  test('容量覆盖值', () => {
    assert.equal(capacityValue(''), 0)
    assert.equal(capacityValue(' 48 '), 48)
    for (const bad of ['-1', '513', 'x', '1e2', '0x10']) assert.equal(capacityValue(bad), null, bad)
  })
})

describe('切换要查看的服务器（9.8a、9.8b）', () => {
  test('9.8a 换过服务器之后，之前的结果不再采用（切走又切回来也一样）', () => {
    const before = viewEpoch()
    assert.equal(isCurrentView(before), true)
    setClusterNode(NODE)
    assert.equal(isCurrentView(before), false)
    const after = viewEpoch()
    assert.equal(after, before + 1)
    assert.equal(isCurrentView(after), true)
    setClusterNode('')
    assert.equal(isCurrentView(after), false)
    assert.equal(isCurrentView(before), false)
  })
  test('切换时通知登记的回调，取消之后不再通知', () => {
    const seen: string[] = []
    const stop = onClusterNodeChange((id) => seen.push(id))
    setClusterNode(NODE)
    setClusterNode('local')
    stop()
    setClusterNode(NODE)
    assert.deepEqual(seen, [NODE, ''])
  })
  test('换到别的服务器时中止原来那个视图的信号，新的视图用新的', () => {
    const before = viewSignal()
    assert.equal(before.aborted, false)
    setClusterNode(NODE)
    assert.deepEqual([before.aborted, viewSignal().aborted], [true, false])
  })
  test('查看节点的回答的标记与服务端写的相同', () => {
    const read = (path: string) =>
      readFileSync(new URL(`../../internal/${path}`, import.meta.url), 'utf8')
    assert.ok(read('api/cluster_nodeview.go').includes(`nodeViewCSP = "${NODE_VIEW_CSP}"`))
    const answer = (csp: string) => isNodeAnswer(new Headers({ 'Content-Security-Policy': csp }))
    assert.equal(answer(NODE_VIEW_CSP), true)
    const own = /"Content-Security-Policy", "([^"]+)"/.exec(read('app/app.go'))![1]!
    assert.equal(answer(own), false)
    assert.equal(isNodeAnswer(new Headers()), false)
  })
  test('9.8b 现在看不到的页签换成日志', () => {
    assert.equal(tabOrFallback('servers', 'off', ''), 'logs')
    assert.equal(tabOrFallback('servers', 'node', ''), 'logs')
    assert.equal(tabOrFallback('vault', 'controller', NODE), 'logs')
    assert.equal(tabOrFallback('playground', 'controller', NODE), 'logs')
    assert.equal(tabOrFallback('servers', 'controller', NODE), 'servers')
    assert.equal(tabOrFallback('vault', 'off', ''), 'vault')
  })
})

describe('节流', () => {
  test('第一次立即执行，之后每个间隔至多一次，期间的合并成一次', () => {
    mock.timers.enable({ apis: ['setTimeout'] })
    try {
      let runs = 0
      const throttled = throttle(() => (runs += 1), 1000)
      throttled.call()
      throttled.call()
      throttled.call()
      assert.equal(runs, 1)
      mock.timers.tick(999)
      assert.equal(runs, 1)
      mock.timers.tick(1)
      assert.equal(runs, 2)
      throttled.call()
      assert.equal(runs, 2)
      mock.timers.tick(1000)
      assert.equal(runs, 3)
      mock.timers.tick(5000)
      assert.equal(runs, 3)
      throttled.call()
      throttled.call()
      assert.equal(runs, 4)
      throttled.cancel()
      mock.timers.tick(5000)
      assert.equal(runs, 4)
    } finally {
      mock.timers.reset()
    }
  })
})

describe('主控的四个键', () => {
  const saved: ClusterSettings = {
    mode: 'controller',
    browsers_per_core: 3,
    browser_mem_gb: 0.9,
    mem_reserve_gb: 6,
    browser_nice: 5,
    from_environment: [],
    public_key: '',
    fingerprint: '',
    mode_invalid_in_file: false,
  }
  const form = (patch = {}) => ({
    browsers_per_core: '3',
    browser_mem_gb: '0.9',
    mem_reserve_gb: '6',
    browser_nice: '5',
    ...patch,
  })
  test('范围与服务端相同', () => {
    const source = readFileSync(
      new URL('../../internal/config/cluster.go', import.meta.url),
      'utf8',
    )
    for (const { env, min, max, integer } of CLUSTER_SETTINGS) {
      const line = source.split('\n').find((text) => text.startsWith(`\t"${env}":`)) ?? ''
      assert.match(line, new RegExp(`\\{min: ${min}, max: ${max}, (integer: true, )?reason`))
      assert.equal(line.includes('integer: true'), integer, env)
    }
    assert.equal(clusterSettingValue('browsers_per_core', '1.5'), null)
    assert.equal(clusterSettingValue('browsers_per_core', '17'), null)
    assert.equal(clusterSettingValue('browser_mem_gb', ' 0.2 '), 0.2)
    assert.equal(clusterSettingValue('browser_mem_gb', '0.19'), null)
    assert.equal(clusterSettingValue('mem_reserve_gb', '0'), 0)
    for (const bad of ['', 'x', '-1', '1e1']) {
      assert.equal(clusterSettingValue('browser_nice', bad), null, bad)
    }
  })
  test('没有改过的键不校验：.env 里位数更多的数服务端认，不拦别的键', () => {
    const long = { ...saved, browser_mem_gb: 0.8333333333 }
    const text = form({ browser_mem_gb: '0.8333333333', browser_nice: '7' })
    assert.deepEqual(settingsPatch(text, long), { browser_nice: 7 })
    assert.equal(settingInvalid('browser_mem_gb', '0.8333333333', long), false)
    // 改过的照样校验
    assert.equal(settingInvalid('browser_mem_gb', '0.83333333333', long), true)
    assert.equal(settingsPatch({ ...text, browser_mem_gb: '0.83333333333' }, long), null)
    assert.equal(settingInvalid('browser_mem_gb', '0.9', long), false)
    assert.equal(settingInvalid('browser_nice', '20', long), true)
  })
  test('只提交改了的键', () => {
    assert.deepEqual(settingsPatch(form(), saved), {})
    assert.deepEqual(settingsPatch(form({ browser_nice: '7' }), saved), { browser_nice: 7 })
    // 改了写法、数没有变的也不提交
    assert.deepEqual(settingsPatch(form({ browser_nice: ' 5 ', mem_reserve_gb: '6.0' }), saved), {})
    assert.equal(settingsPatch(form({ browser_nice: '20' }), saved), null)
  })
  test('由进程环境变量设置的不提交，也不拦别的', () => {
    const locked = { ...saved, from_environment: ['CLUSTER_BROWSER_NICE'] }
    assert.deepEqual(settingsPatch(form({ browser_nice: '', mem_reserve_gb: '8' }), locked), {
      mem_reserve_gb: 8,
    })
  })
  test('.env 里的模式写错时连同 mode 一起提交', () => {
    const invalid = { ...saved, mode_invalid_in_file: true }
    assert.deepEqual(settingsPatch(form({ browsers_per_core: '2' }), invalid), {
      browsers_per_core: 2,
      mode: 'controller',
    })
    assert.deepEqual(settingsPatch(form(), invalid), { mode: 'controller' })
  })
})
