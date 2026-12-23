import type { TabID } from '@/types'
import type {
  AccountCounts,
  ClusterAddInput,
  ClusterNodeRow,
  ClusterProbeResult,
  ClusterRetryInput,
  ClusterSettings,
  ClusterSettingsUpdate,
  HostStats,
} from './cluster.ts'
import type { ClusterKey } from './i18n-cluster.ts'

// 多服务器页面的规则（C3 提交 9）：当前查看哪台节点、请求头与查询参数、哪些页签可见、装机向导的状态、输入校验与显示用的换算。
// 只有纯函数与“当前查看的节点”这一处模块状态，不依赖 Vue 与浏览器，node --test 直接跑（见 clusterView.test.ts）

// ---------- 多服务器模式 ----------

export type ClusterMode = 'off' | 'controller' | 'node'

// ClusterSummary 为 GET /api/cluster/summary 的回答：单机没有这个接口（404）
export type ClusterSummary =
  | { mode: 'off' }
  | { mode: 'controller'; controllerID: string; nodes: number }
  | { mode: 'node'; nodeID: string; claimed: boolean; inertReason: string }

function textField(value: object, key: string): string {
  const field: unknown = (value as Record<string, unknown>)[key]
  return typeof field === 'string' ? field : ''
}

// parseSummary 判断这台的模式：404 与其余任何回答（出错、不是预期的内容）都算单机，页面与没有多服务器时相同（D41）
export function parseSummary(status: number, body: unknown): ClusterSummary {
  if (status !== 200 || typeof body !== 'object' || body === null) return { mode: 'off' }
  const mode = textField(body, 'mode')
  if (mode === 'controller') {
    const nodes: unknown = (body as Record<string, unknown>).nodes
    return {
      mode,
      controllerID: textField(body, 'controller_id'),
      nodes: typeof nodes === 'number' ? nodes : 0,
    }
  }
  if (mode === 'node') {
    return {
      mode,
      nodeID: textField(body, 'node_id'),
      claimed: (body as Record<string, unknown>).claimed === true,
      inertReason: textField(body, 'inert_reason'),
    }
  }
  return { mode: 'off' }
}

// ---------- 当前查看的节点 ----------

// CLUSTER_NODE_HEADER 与 CLUSTER_NODE_QUERY 为选择节点的请求头与查询参数（与 internal/api/cluster_nodeview.go 相同）
export const CLUSTER_NODE_HEADER = 'X-Cluster-Node'
const CLUSTER_NODE_QUERY = 'cluster_node'

let currentNode = ''
let currentEpoch = 0
let viewAbort = new AbortController()
const nodeListeners = new Set<(id: string) => void>()

// getClusterNode 返回正在查看的节点 ID，空为本机
export function getClusterNode(): string {
  return currentNode
}

// setClusterNode 换要查看的节点（空或 local 为本机），视图序号加一：之前发出的请求的结果都不再是当前视图的（见 isCurrentView），
// 其中查看节点的读请求随之中止（见 viewSignal）
export function setClusterNode(id: string): void {
  currentNode = id === 'local' ? '' : id
  currentEpoch += 1
  viewAbort.abort()
  viewAbort = new AbortController()
  for (const listener of [...nodeListeners]) listener(currentNode)
}

// onClusterNodeChange 登记切换时的回调，返回取消函数
export function onClusterNodeChange(listener: (id: string) => void): () => void {
  nodeListeners.add(listener)
  return () => {
    nodeListeners.delete(listener)
  }
}

// viewEpoch 与 isCurrentView：发请求之前记下视图序号，结果回来时不是当前视图的就丢掉。只按节点 ID 比不出“切走又切回来”，
// 列表自己的版本号（adminFeed.ts 的 seq）也分不清是哪台服务器的
export function viewEpoch(): number {
  return currentEpoch
}

export function isCurrentView(epoch: number): boolean {
  return epoch === currentEpoch
}

// viewSignal 在换到别的服务器时中止：查看节点的读请求用它（nodeGuard.ts）。节点断了网时转发的请求要等主控判定失联才结束（至多 90 秒），
// 不中止的话它们一直占着浏览器到主控的连接（http:// 每个主机 6 个），换回本机之后的请求都排在后面
export function viewSignal(): AbortSignal {
  return viewAbort.signal
}

// requireCurrentView 在换过服务器时抛错（api.ts 收到回答时、分几步的操作写之前用）：先试算、确认之后再真的执行这类分几步的操作
// 就此停下，后面几步不会带着另一台服务器的请求头发出去。发起它的面板已经卸载，错误不会显示
export function requireCurrentView(epoch: number): void {
  if (!isCurrentView(epoch)) throw new Error('view changed')
}

// NODE_VIEW_CSP 为查看节点的回答一定带的 Content-Security-Policy（internal/api/cluster_nodeview.go 的 nodeViewCSP）：本机自己的回答
// 是另一种，据此看出一个回答是不是经主控转发、来自节点的
export const NODE_VIEW_CSP = "sandbox; default-src 'none'"

export function isNodeAnswer(headers: Headers): boolean {
  return (headers.get('Content-Security-Policy') ?? '').includes(NODE_VIEW_CSP)
}

// localOnly 判断接口总是主控自己的：/api/cluster/* 与账户资料库（与服务端的判断相同）；管理接口之外的路径也不带节点
function localOnly(path: string): boolean {
  return (
    !path.startsWith('/api/') || path.startsWith('/api/cluster/') || path.startsWith('/api/vault')
  )
}

// clusterHeaders 返回管理请求要另带的请求头：查看本机时、以及总是主控自己的接口没有
export function clusterHeaders(path: string): Record<string, string> {
  if (currentNode === '' || localOnly(path)) return {}
  return { [CLUSTER_NODE_HEADER]: currentNode }
}

// withClusterNode 给带不了请求头的地址（事件流、下载链接）加上 cluster_node=<节点 ID>，原有的参数照留；本机与总是主控自己的接口不变
export function withClusterNode(url: string, node: string = currentNode): string {
  if (node === '' || localOnly(url)) return url
  const separator = !url.includes('?') ? '?' : /[?&]$/.test(url) ? '' : '&'
  return `${url}${separator}${CLUSTER_NODE_QUERY}=${encodeURIComponent(node)}`
}

// ---------- 页签 ----------

const ALL_TABS: readonly TabID[] = [
  'logs',
  'accounts',
  'vault',
  'models',
  'requests',
  'usage',
  'servers',
  'settings',
  'playground',
]

// visibleTabs 返回导航里的页签（按显示顺序）：服务器页只在主控上有；查看节点时没有资料与家庭组（只在主控上）和 API 试用（D32）
export function visibleTabs(mode: ClusterMode, nodeView: string): TabID[] {
  return ALL_TABS.filter((tab) => {
    if (tab === 'servers') return mode === 'controller'
    if (tab === 'vault' || tab === 'playground') return nodeView === ''
    return true
  })
}

// tabOrFallback 返回能显示的页签：tab 现在看不到时（单机上记着的服务器页、切到节点时停在资料页）为日志
export function tabOrFallback(tab: TabID, mode: ClusterMode, nodeView: string): TabID {
  return visibleTabs(mode, nodeView).includes(tab) ? tab : 'logs'
}

// ---------- 节流 ----------

// throttle 返回限频的 run：第一次立即执行，之后每 interval 毫秒至多一次，期间的调用合并成结束时的一次；cancel 去掉还没执行的一次
export function throttle(
  run: () => void,
  interval: number,
): { call: () => void; cancel: () => void } {
  let timer: ReturnType<typeof setTimeout> | undefined
  let pending = false
  const arm = (): void => {
    timer = setTimeout(() => {
      timer = undefined
      if (!pending) return
      pending = false
      arm()
      run()
    }, interval)
  }
  return {
    call: () => {
      if (timer !== undefined) {
        pending = true
        return
      }
      arm()
      run()
    },
    cancel: () => {
      if (timer !== undefined) clearTimeout(timer)
      timer = undefined
      pending = false
    },
  }
}

// ---------- 节点行 ----------

export type Tone = 'ok' | 'busy' | 'warn' | 'bad' | 'neutral'

const STATES: Record<string, { tone: Tone; key: ClusterKey }> = {
  deleting: { tone: 'busy', key: 'cluster.state.deleting' },
  provisioning: { tone: 'busy', key: 'cluster.state.provisioning' },
  provision_failed: { tone: 'bad', key: 'cluster.state.provision_failed' },
  host_key_changed: { tone: 'bad', key: 'cluster.state.host_key_changed' },
  key_refused: { tone: 'bad', key: 'cluster.state.key_refused' },
  restarting: { tone: 'busy', key: 'cluster.state.restarting' },
  connecting: { tone: 'busy', key: 'cluster.state.connecting' },
  lost: { tone: 'bad', key: 'cluster.state.lost' },
  suspect: { tone: 'warn', key: 'cluster.state.suspect' },
  incompatible: { tone: 'bad', key: 'cluster.state.incompatible' },
  inert: { tone: 'warn', key: 'cluster.state.inert' },
  running: { tone: 'ok', key: 'cluster.state.running' },
  waiting_claim: { tone: 'busy', key: 'cluster.state.waiting_claim' },
  ready: { tone: 'ok', key: 'cluster.state.ready' },
}

// NODE_STATES 为服务端会给的全部派生状态（规格 §0.8）
export const NODE_STATES: readonly string[] = Object.keys(STATES)

function stateInfo(state: string): { tone: Tone; key: ClusterKey } | undefined {
  return Object.hasOwn(STATES, state) ? STATES[state] : undefined
}

// stateTone 与 stateLabelKey 为派生状态的颜色与文字；不认识的状态为中性、“未知”
export function stateTone(state: string): Tone {
  return stateInfo(state)?.tone ?? 'neutral'
}

export function stateLabelKey(state: string): ClusterKey {
  return stateInfo(state)?.key ?? 'cluster.state.unknown'
}

// PROVISION_STEPS 为装机的 16 步（与 internal/cluster/fleet/provision.go 的顺序相同），“第 N 步”按它数
export const PROVISION_STEPS = [
  'probe',
  'login',
  'preflight',
  'root-setup',
  'verify-key',
  'bundle',
  'write-env',
  'write-node-json',
  'write-launch-env',
  'enable',
  'start',
  'check-deps',
  'read-admin-token',
  'connect',
  'proxy-check',
  'env-parity',
] as const

export type ProvisionStepName = (typeof PROVISION_STEPS)[number]

// stepLabelKey 返回装机步骤的文字；不认识的步骤（主控比页面新）为 undefined，照写步骤名
export function stepLabelKey(name: string): ClusterKey | undefined {
  return (PROVISION_STEPS as readonly string[]).includes(name)
    ? `cluster.step.${name as ProvisionStepName}`
    : undefined
}

// StateText 为状态徽标的文字：键与占位符的取值
export interface StateText {
  key: ClusterKey
  values: Record<string, string | number>
}

// stateText 返回状态徽标的文字：就绪另写账户数，装机失败另写第几步
export function stateText(
  row: Pick<ClusterNodeRow, 'state' | 'accounts' | 'provision'>,
): StateText {
  if (row.state === 'ready' && row.accounts !== null) {
    return { key: 'cluster.state.readyCount', values: { count: row.accounts.total } }
  }
  if (row.state === 'provision_failed') {
    const index = (PROVISION_STEPS as readonly string[]).indexOf(row.provision.failed_step)
    if (index >= 0) return { key: 'cluster.state.provisionFailedStep', values: { step: index + 1 } }
  }
  return { key: stateLabelKey(row.state), values: {} }
}

// VIEWABLE_STATES 为可以查看的节点的派生状态：主控连着它、在规定时间里回答过状态查询（服务端另有更细的检查，不能查看时回 503 写明原因）
const VIEWABLE_STATES: readonly string[] = ['ready', 'inert', 'running', 'waiting_claim', 'suspect']

// nodeViewable 判断节点能不能在顶栏里选：状态如上，并且已经有状态回答
export function nodeViewable(row: Pick<ClusterNodeRow, 'state' | 'version'>): boolean {
  return row.version !== null && VIEWABLE_STATES.includes(row.state)
}

// NodeActions 为一行节点现在能点的操作：force 为提供强制删除（删除失败过，或记录停在删除中）
export interface NodeActions {
  view: boolean
  retry: boolean
  reauthorize: boolean
  restart: boolean
  remove: boolean
  force: boolean
  reveal: boolean
  capacity: boolean
}

// nodeActions 按节点行判断能点哪些操作（服务端还会再查一遍）：有长操作在跑时不能重试、重启与删除；主机密钥变了、主控密钥被拒绝时是
// 重新授权而不是重试
export function nodeActions(
  row: Pick<ClusterNodeRow, 'state' | 'version' | 'provision' | 'op' | 'node_port'>,
): NodeActions {
  const busy =
    row.op?.state === 'running' || row.state === 'provisioning' || row.state === 'restarting'
  const deleting = row.state === 'deleting'
  const refused = row.state === 'host_key_changed' || row.state === 'key_refused'
  return {
    view: nodeViewable(row),
    retry: !busy && !deleting && !refused && row.provision.state === 'failed',
    reauthorize: !busy && refused,
    restart: !busy && !deleting && !refused && row.node_port > 0,
    remove: !busy,
    force: !busy && (deleting || (row.op?.name === 'delete' && row.op.state === 'failed')),
    reveal: !deleting && row.node_port > 0,
    capacity: !deleting,
  }
}

// alertTone 为告警的颜色：只是提示的几种为中性，要处理的为红，其余为黄
export function alertTone(code: string): Tone {
  switch (code) {
    case 'controller_newer':
    case 'fingerprint_unverified':
    case 'other_controller_removed':
      return 'neutral'
    case 'host_key_changed':
    case 'key_refused':
    case 'version_mismatch':
    case 'proto_mismatch':
    case 'listen_not_loopback':
    case 'clock_skew_no_assign':
      return 'bad'
  }
  return 'warn'
}

// NONE 为没有数据时的写法
const NONE = '—'

// formatCapacity 写成“在跑的浏览器数 / 容量”；还没有状态时浏览器数写 —
export function formatCapacity(stats: HostStats | null, capacity: number): string {
  return `${stats === null ? NONE : stats.camoufox_procs} / ${capacity}`
}

export interface HostStatsText {
  cpu: string
  load: string
  memory: string
  disk: string
}

function gigabytes(mb: number): string {
  const value = Math.max(0, mb) / 1024
  return value >= 100 ? value.toFixed(0) : value.toFixed(1)
}

// formatHostStats 返回机器指标的写法：CPU 忙的百分比、每核负载、已用 / 总内存、磁盘可用；没有的写 —
export function formatHostStats(stats: HostStats | null): HostStatsText {
  if (stats === null) return { cpu: NONE, load: NONE, memory: NONE, disk: NONE }
  return {
    cpu: stats.cpu_busy === undefined ? NONE : `${Math.round(stats.cpu_busy * 100)}%`,
    load: stats.cpus > 0 ? (stats.load1 / stats.cpus).toFixed(2) : NONE,
    memory: `${gigabytes(stats.mem_total_mb - stats.mem_avail_mb)} / ${gigabytes(stats.mem_total_mb)} GB`,
    disk: `${gigabytes(stats.disk_free_mb)} GB`,
  }
}

// formatAccounts 写成“总数（Pro 池/Ultra 池）”；还没有状态或节点读不出号池时写 —
export function formatAccounts(accounts: AccountCounts | null): string {
  return accounts === null ? NONE : `${accounts.total}（${accounts.pro}/${accounts.ultra}）`
}

// formatMillis 写往返时间与时钟偏差：不到 1 秒写毫秒，否则写一位小数的秒；没有时写 —
export function formatMillis(ms: number | null): string {
  if (ms === null) return NONE
  return Math.abs(ms) < 1000 ? `${ms} ms` : `${(ms / 1000).toFixed(1)} s`
}

// formatSeconds 写装机步骤的用时
export function formatSeconds(seconds: number): string {
  const total = Math.max(0, Math.round(seconds))
  if (total < 60) return `${total}s`
  return `${Math.floor(total / 60)}m${String(total % 60).padStart(2, '0')}s`
}

// ---------- 输入校验（与 internal/cluster/nodes.go 相同，提交前先在页面上拦下） ----------

const FINGERPRINT = /^SHA256:[A-Za-z0-9+/]{43}$/
const INSTALL_DIR = /^\/(?:opt|srv|data|www\/wwwroot)(?:\/[A-Za-z0-9._-]+)+$/
const NODE_NAME = /^[\p{Script=Han}A-Za-z0-9._-]+$/u
const HOST_LABEL = /^[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?$/
const LOGIN_USER = /^[a-z_][a-z0-9_-]{0,31}$/

const MAX_INSTALL_DIR = 200
const MAX_NODE_NAME = 32
const MAX_HOST = 253
const MAX_HOST_LABEL = 63
export const MAX_CAPACITY = 512

// normalizeFingerprint 把指纹写成规范的 SHA256:<43 个 base64 字符>：去首尾空白，可以不写前缀，去掉末尾的 =；写法不对时为 null
export function normalizeFingerprint(text: string): string | null {
  let value = text.trim()
  if (!value.startsWith('SHA256:')) value = `SHA256:${value}`
  value = value.replace(/=+$/, '')
  return FINGERPRINT.test(value) ? value : null
}

// hostPort 写成“地址:端口”，IPv6 地址加方括号（登记的节点地址不带方括号，直接连起来分不清哪一段是端口）
export function hostPort(host: string, port: number): string {
  return host.includes(':') ? `[${host}]:${port}` : `${host}:${port}`
}

// validInstallDir 判断安装目录在允许的范围里（D50）：/opt、/srv、/data、/www/wwwroot 下面，不含 . 与 .. 段
export function validInstallDir(dir: string): boolean {
  return (
    dir.length <= MAX_INSTALL_DIR &&
    INSTALL_DIR.test(dir) &&
    dir.split('/').every((part) => part !== '.' && part !== '..')
  )
}

export function validNodeName(name: string): boolean {
  return NODE_NAME.test(name) && [...name].length <= MAX_NODE_NAME
}

export function validLoginUser(user: string): boolean {
  return LOGIN_USER.test(user)
}

// validHost 判断节点地址：IPv6 地址（不带方括号与区域）、IPv4 地址或主机名
export function validHost(host: string): boolean {
  if (/^[0-9A-Fa-f:.]+$/.test(host) && host.includes(':')) {
    try {
      return new URL(`http://[${host}]/`).hostname !== ''
    } catch {
      return false
    }
  }
  return (
    host !== '' &&
    host.length <= MAX_HOST &&
    host.split('.').every((label) => label.length <= MAX_HOST_LABEL && HOST_LABEL.test(label))
  )
}

// parseInteger 解析整数输入：不是 min 到 max 的十进制整数时为 null
export function parseInteger(text: string, min: number, max: number): number | null {
  const value = text.trim()
  if (!/^\d{1,6}$/.test(value)) return null
  const parsed = Number(value)
  return parsed >= min && parsed <= max ? parsed : null
}

// needsPlaintextAck 判断密码会不会明文经过网络（D21，与服务端按 Origin 的判断相同）：不是 HTTPS、也不是本机打开的页面
export function needsPlaintextAck(protocol: string, hostname: string): boolean {
  if (protocol === 'https:') return false
  const host = hostname.toLowerCase()
  return host !== '127.0.0.1' && host !== '[::1]' && host !== '::1' && host !== 'localhost'
}

// hostKeyInfo 返回主机密钥类型的短名与节点上公钥文件的路径（控制台里核对指纹的命令用）
export function hostKeyInfo(keyType: string): { name: string; file: string } {
  const name = keyType.startsWith('ecdsa') ? 'ecdsa' : keyType.includes('rsa') ? 'rsa' : 'ed25519'
  return { name: name.toUpperCase(), file: `/etc/ssh/ssh_host_${name}_key.pub` }
}

// ---------- 添加服务器向导 ----------

// WizardMode 为向导在做什么：add 添加；retry 重试失败的装机（失败的那一步要用 root 时要密码）；reauthorize 主控密钥被拒绝，只要密码；
// repin 主机密钥变了，要重新获取指纹、必须填预期指纹（D63，不提供“无法核对”），再输密码
export type WizardMode = 'add' | 'retry' | 'reauthorize' | 'repin'

// WizardStep 依次为：填地址获取指纹、核对指纹、填登录与安装、看装机进度
export type WizardStep = 'probe' | 'confirm' | 'form' | 'progress'

// WizardFields 为用户填的内容。没有密码：密码只在输入框里，这里只记有没有填（hasPassword）
export interface WizardFields {
  host: string
  sshPort: string
  expected: string
  unverified: boolean
  user: string
  hasPassword: boolean
  installDir: string
  name: string
  capacity: string
  disableRootPassword: boolean
  ufw: boolean
  controllerIPChanges: boolean
  plaintextAck: boolean
}

export interface WizardState extends WizardFields {
  mode: WizardMode
  step: WizardStep
  // nodeID 为正在装的节点：重试与重新授权时一开始就有，添加时提交之后才有
  nodeID: string
  // needRoot 为这次要输 root 或 sudo 密码
  needRoot: boolean
  // plaintext 为密码会明文经过网络，要勾选确认
  plaintext: boolean
  // takenNames 为已有的节点名称
  takenNames: readonly string[]
  probe: ClusterProbeResult | null
  busy: '' | 'probe' | 'submit'
  // error 为最近一次请求失败的错误码与说明
  error: { code: string; message: string } | null
}

export type WizardEvent =
  | { type: 'edit'; fields: Partial<WizardFields> }
  | { type: 'names'; names: readonly string[] }
  | { type: 'probe-start' }
  | { type: 'probe-done'; result: ClusterProbeResult }
  | { type: 'confirm' }
  | { type: 'back' }
  | { type: 'submit-start' }
  | { type: 'submit-done'; nodeID: string }
  | { type: 'failed'; code: string; message: string }
  | { type: 'reopen'; mode: WizardMode; needRoot: boolean }

export const DEFAULT_INSTALL_DIR = '/opt/aistudio2api'

// newWizard 返回添加服务器的初始状态
export function newWizard(plaintext: boolean, takenNames: readonly string[]): WizardState {
  return {
    mode: 'add',
    step: 'probe',
    nodeID: '',
    needRoot: true,
    plaintext,
    takenNames,
    probe: null,
    busy: '',
    error: null,
    host: '',
    sshPort: '22',
    expected: '',
    unverified: false,
    user: 'root',
    hasPassword: false,
    installDir: DEFAULT_INSTALL_DIR,
    name: '',
    capacity: '',
    disableRootPassword: false,
    ufw: false,
    controllerIPChanges: false,
    plaintextAck: false,
  }
}

// retryWizard 返回对一台已有节点重试或重新授权的初始状态（mode 见 retryMode）
export function retryWizard(
  row: Pick<ClusterNodeRow, 'id' | 'host' | 'ssh_port'>,
  mode: WizardMode,
  needRoot: boolean,
  plaintext: boolean,
): WizardState {
  return {
    ...newWizard(plaintext, []),
    mode,
    step: mode === 'repin' ? 'probe' : 'form',
    nodeID: row.id,
    needRoot: needRoot || mode !== 'retry',
    host: row.host,
    sshPort: String(row.ssh_port),
  }
}

// retryMode 判断对节点是重试还是哪一种重新授权：按派生状态，或失败的那一步的类别（装机途中主机密钥变了、密钥被拒绝时派生状态仍是
// 装机失败）
export function retryMode(state: string, failedCategory: string): WizardMode {
  if (state === 'host_key_changed' || failedCategory === 'host_key_changed') return 'repin'
  if (state === 'key_refused' || failedCategory === 'key_refused') return 'reauthorize'
  return 'retry'
}

// WizardBlock 为不能继续的原因（文字在 i18n-cluster.ts 的 cluster.block.*）
export type WizardBlock =
  | 'host'
  | 'port'
  | 'probe'
  | 'exists'
  | 'expectedFormat'
  | 'expectedMismatch'
  | 'expectedRequired'
  | 'unverified'
  | 'user'
  | 'password'
  | 'installDir'
  | 'name'
  | 'nameTaken'
  | 'capacity'
  | 'plaintext'

// probeBlock 为不能获取指纹的原因
export function probeBlock(state: WizardState): WizardBlock | null {
  if (!validHost(state.host.trim())) return 'host'
  return parseInteger(state.sshPort, 1, 65535) === null ? 'port' : null
}

// expectedState 比较填写的预期指纹与获取到的
export function expectedState(state: WizardState): 'empty' | 'format' | 'mismatch' | 'match' {
  if (state.expected.trim() === '') return 'empty'
  const expected = normalizeFingerprint(state.expected)
  if (expected === null) return 'format'
  return expected === state.probe?.fingerprint ? 'match' : 'mismatch'
}

// confirmBlock 为不能点“我已核对指纹”的原因：要有获取到的指纹；填了预期指纹就必须相同；没填时，添加要勾“无法核对指纹，接受风险”，
// 重新确认主机密钥不提供这个勾选、必须填
export function confirmBlock(state: WizardState): WizardBlock | null {
  if (state.probe === null) return 'probe'
  if (state.mode === 'add' && state.probe.known_node !== '') return 'exists'
  switch (expectedState(state)) {
    case 'match':
      return null
    case 'format':
      return 'expectedFormat'
    case 'mismatch':
      return 'expectedMismatch'
  }
  if (state.mode !== 'add') return 'expectedRequired'
  return state.unverified ? null : 'unverified'
}

// submitBlock 为不能提交的原因
export function submitBlock(state: WizardState): WizardBlock | null {
  if (state.mode === 'add' || state.mode === 'repin') {
    const block = confirmBlock(state)
    if (block !== null) return block
  }
  if (state.mode === 'add') {
    if (!validLoginUser(state.user.trim())) return 'user'
    if (!validInstallDir(state.installDir.trim())) return 'installDir'
    const name = state.name.trim()
    if (name !== '' && !validNodeName(name)) return 'name'
    if (state.takenNames.includes(name)) return 'nameTaken'
    if (capacityValue(state.capacity) === null) return 'capacity'
  }
  if (state.needRoot) {
    if (!state.hasPassword) return 'password'
    if (state.plaintext && !state.plaintextAck) return 'plaintext'
  }
  return null
}

// capacityValue 解析容量覆盖值：空为 0（按公式），不是 0 到 512 的整数时为 null
export function capacityValue(text: string): number | null {
  return text.trim() === '' ? 0 : parseInteger(text, 0, MAX_CAPACITY)
}

// PROBE_SPENT 为探测结果已经不能再用的错误码：过期、对不上，或添加时已经取走（取走之后才查重复地址、生成主控密钥与写文件）
const PROBE_SPENT: readonly string[] = [
  'cluster_probe_expired',
  'cluster_probe_wrong_host',
  'cluster_fingerprint_mismatch',
  'cluster_expected_fingerprint_mismatch',
  'cluster_fingerprint_unverified',
  'cluster_node_exists',
  'cluster_key_failed',
  'cluster_internal',
]

// wizardReducer 为向导的状态变化。不能继续时（confirmBlock、submitBlock）confirm 与 submit-start 不起作用；每次提交的回答（成功或失败）
// 之后都要重新输密码
export function wizardReducer(state: WizardState, event: WizardEvent): WizardState {
  switch (event.type) {
    case 'edit': {
      const next = { ...state, ...event.fields }
      // 改了地址，之前获取的指纹、填的预期指纹与“接受风险”就都不是这一台的
      if (next.host !== state.host || next.sshPort !== state.sshPort) {
        return { ...next, probe: null, expected: '', unverified: false }
      }
      return next
    }
    case 'names':
      return { ...state, takenNames: event.names }
    case 'probe-start':
      if (state.busy !== '' || probeBlock(state) !== null) return state
      // “无法核对指纹，接受风险”只对勾选时显示的那一把主机密钥算数（D63）：每次重新获取都要重新勾，取回的可能是另一把
      return {
        ...state,
        step: 'probe',
        busy: 'probe',
        error: null,
        probe: null,
        unverified: false,
      }
    case 'probe-done':
      return { ...state, busy: '', error: null, probe: event.result, step: 'confirm' }
    case 'confirm':
      return state.step === 'confirm' && confirmBlock(state) === null
        ? { ...state, step: 'form', error: null }
        : state
    case 'back':
      if (state.busy !== '') return state
      if (state.step === 'confirm') return { ...state, step: 'probe', error: null }
      if (state.step === 'form' && state.probe !== null) {
        // 密码的输入框随这一步卸载，填的密码没有了
        return { ...state, step: 'confirm', error: null, hasPassword: false }
      }
      return state
    case 'submit-start':
      return state.busy === '' && submitBlock(state) === null
        ? { ...state, busy: 'submit', error: null }
        : state
    case 'submit-done':
      return {
        ...state,
        busy: '',
        error: null,
        step: 'progress',
        nodeID: event.nodeID,
        hasPassword: false,
        probe: null,
      }
    case 'failed': {
      const next: WizardState = {
        ...state,
        busy: '',
        hasPassword: false,
        error: { code: event.code, message: event.message },
      }
      if (state.busy === 'probe') return next
      if (event.code === 'cluster_host_key_changed') {
        return { ...next, mode: 'repin', needRoot: true, step: 'probe', probe: null }
      }
      if (event.code === 'cluster_password_required')
        return { ...next, needRoot: true, step: 'form' }
      if (event.code === 'cluster_plaintext_ack_required') return { ...next, plaintext: true }
      if (state.probe !== null && PROBE_SPENT.includes(event.code)) {
        return { ...next, step: 'probe', probe: null }
      }
      return next
    }
    case 'reopen':
      return {
        ...state,
        mode: event.mode,
        needRoot: event.needRoot || event.mode !== 'retry',
        step: event.mode === 'repin' ? 'probe' : 'form',
        busy: '',
        error: null,
        probe: null,
        expected: '',
        unverified: false,
        hasPassword: false,
        plaintextAck: false,
      }
  }
}

// addBody 拼添加服务器的请求正文；password 由调用方直接从输入框读出，这里不保存。自动分配在 C4 起才生效，总是 false（D47）
export function addBody(state: WizardState, password: string): ClusterAddInput {
  const expected = normalizeFingerprint(state.expected) ?? ''
  return {
    probe_id: state.probe?.probe_id ?? '',
    fingerprint_confirmed: state.probe?.fingerprint ?? '',
    expected_fingerprint: expected,
    user: state.user.trim(),
    password,
    name: state.name.trim(),
    install_dir: state.installDir.trim(),
    capacity_override: capacityValue(state.capacity) ?? 0,
    auto_assign: false,
    disable_root_password_login: state.disableRootPassword,
    ufw_controller_only: state.ufw,
    plaintext_ack: state.plaintext && state.plaintextAck,
    fingerprint_unverified_ack: expected === '' && state.unverified,
    controller_ip_changes: state.controllerIPChanges,
  }
}

// retryBody 拼重试与重新授权的请求正文：只有重新确认主机密钥时带探测结果与预期指纹；不要密码的重试不带密码
export function retryBody(state: WizardState, password: string): ClusterRetryInput {
  const probe = state.mode === 'repin' ? state.probe : null
  return {
    password: state.needRoot ? password : '',
    probe_id: probe?.probe_id ?? '',
    fingerprint_confirmed: probe?.fingerprint ?? '',
    expected_fingerprint: probe === null ? '' : (normalizeFingerprint(state.expected) ?? ''),
    plaintext_ack: state.plaintext && state.plaintextAck,
  }
}

// ---------- 主控的四个键 ----------

export type ClusterSettingField =
  'browsers_per_core' | 'browser_mem_gb' | 'mem_reserve_gb' | 'browser_nice'

// CLUSTER_SETTINGS 为四个键的范围（与 internal/config/cluster.go 相同）
export const CLUSTER_SETTINGS: readonly {
  field: ClusterSettingField
  env: string
  min: number
  max: number
  integer: boolean
}[] = [
  { field: 'browsers_per_core', env: 'CLUSTER_BROWSERS_PER_CORE', min: 1, max: 16, integer: true },
  { field: 'browser_mem_gb', env: 'CLUSTER_BROWSER_MEM_GB', min: 0.2, max: 8, integer: false },
  { field: 'mem_reserve_gb', env: 'CLUSTER_MEM_RESERVE_GB', min: 0, max: 64, integer: false },
  { field: 'browser_nice', env: 'CLUSTER_BROWSER_NICE', min: 0, max: 19, integer: true },
]

// clusterSettingValue 解析一个键的输入；超出范围、不是数时为 null
export function clusterSettingValue(field: ClusterSettingField, text: string): number | null {
  const spec = CLUSTER_SETTINGS.find((item) => item.field === field)!
  const value = text.trim()
  if (!/^\d{1,4}(?:\.\d{1,6})?$/.test(value)) return null
  const parsed = Number(value)
  if (spec.integer && !Number.isInteger(parsed)) return null
  return parsed >= spec.min && parsed <= spec.max ? parsed : null
}

// settingEdited 判断一个键的输入有没有改过：没改过的不校验（服务端只查范围，.env 里可以是 0.8333333333 这样位数更多的数，照旧有效）
function settingEdited(field: ClusterSettingField, text: string, saved: ClusterSettings): boolean {
  return text !== String(saved[field])
}

// settingInvalid 判断一个键的输入改过而且写不对
export function settingInvalid(
  field: ClusterSettingField,
  text: string,
  saved: ClusterSettings,
): boolean {
  return settingEdited(field, text, saved) && clusterSettingValue(field, text) === null
}

// settingsPatch 返回要提交的项：只有改了的键，由进程环境变量设置的不提交；.env 里的 CLUSTER_MODE 写错时连同 mode 一起提交。
// 有写不对的取值时为 null，没有要提交的时为空对象
export function settingsPatch(
  form: Record<ClusterSettingField, string>,
  saved: ClusterSettings,
): ClusterSettingsUpdate | null {
  const patch: ClusterSettingsUpdate = {}
  for (const { field, env } of CLUSTER_SETTINGS) {
    if (saved.from_environment.includes(env)) continue
    if (!settingEdited(field, form[field], saved)) continue
    const value = clusterSettingValue(field, form[field])
    if (value === null) return null
    if (value !== saved[field]) patch[field] = value
  }
  if (saved.mode_invalid_in_file) patch.mode = 'controller'
  return patch
}
