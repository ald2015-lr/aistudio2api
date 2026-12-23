import { parseSummary, type ClusterSummary } from './clusterView.ts'
import { controllerClock } from './serverClock.ts'

// 多服务器接口（/api/cluster/*）的类型与请求（C3 提交 9）。类型与服务端的回答逐字段对应（internal/api/cluster_admin.go、
// cluster_nodes.go，internal/cluster/proto.go 的 HostStats 等）。
// 这里不用浏览器存储，node --test 直接跑（见 cluster.test.ts）。约定：
// - 用自己的请求函数，从不带 X-Cluster-Node：这些接口总是主控自己的；
// - 添加、重试（带 root 密码）与显示直连管理地址（回答带节点的管理令牌）一律 cache: 'no-store'；
// - 请求正文只在调用 fetch 时现拼，返回之后不留引用；
// - 每次回答的 Date 响应头用来估计主控的时钟（serverClock.ts 的 controllerClock），除此之外没有可变状态

export type { ClusterSummary }

// NodeState 为节点行的派生状态（internal/cluster/status.go）
export type NodeState =
  | 'deleting'
  | 'provisioning'
  | 'provision_failed'
  | 'host_key_changed'
  | 'key_refused'
  | 'restarting'
  | 'connecting'
  | 'lost'
  | 'suspect'
  | 'incompatible'
  | 'inert'
  | 'running'
  | 'waiting_claim'
  | 'ready'

// HostStats 为机器指标：cpu_busy 为 0～1（第一次采样时没有），内存与磁盘的单位为 MiB
export interface HostStats {
  cpus: number
  load1: number
  cpu_busy?: number
  mem_total_mb: number
  mem_avail_mb: number
  disk_free_mb: number
  camoufox_procs: number
}

// AccountCounts 为号池里的账户数（pro、ultra 为 Pro 池与 Ultra 池，不是权益档位）
export interface AccountCounts {
  total: number
  ready: number
  pro: number
  ultra: number
}

export interface WorkerCounts {
  warm: number
  busy: number
  limit: number
}

export interface NodeVersion {
  sha256: string
  revision: string
  modified: boolean
}

// ClusterNodeVersion 为节点运行的程序：match 为与装机时下发的相同，controller_newer 为主控自己已经更新过（只是提示）
export interface ClusterNodeVersion extends NodeVersion {
  shipped_sha256: string
  match: boolean
  controller_newer: boolean
}

// ClusterAlert 为一条告警：code 为告警代码，node 为节点 ID（主控自己的提示为空），message 为服务端的中文说明
export interface ClusterAlert {
  code: string
  node: string
  message: string
}

// ClusterNodeOp 为节点上最近一次长操作（provision、restart、delete）
export interface ClusterNodeOp {
  name: string
  state: 'running' | 'done' | 'failed'
  error: string
  started: string
}

// ClusterProvisionSummary 为装机概况：need_root 为重试要输入 root 或 sudo 密码
export interface ClusterProvisionSummary {
  state: 'pending' | 'running' | 'failed' | 'done'
  step: string
  failed_step: string
  need_root: boolean
}

export interface ClusterNodeRow {
  id: string
  name: string
  host: string
  ssh_port: number
  state: string
  install_dir: string
  node_port: number
  key_type: string
  fingerprint: string
  version: ClusterNodeVersion | null
  host_stats: HostStats | null
  accounts: AccountCounts | null
  workers: WorkerCounts | null
  capacity: number
  capacity_override: number
  rtt_ms: number | null
  clock_skew_ms: number | null
  browser_nice: number | null
  last_error: string
  provision: ClusterProvisionSummary
  op: ClusterNodeOp | null
  alerts: ClusterAlert[]
  auto_assign: boolean
  port_reports: number
  restart_required: boolean
}

export interface ClusterControllerRow {
  controller_id: string
  version: NodeVersion
  host_stats: HostStats | null
  accounts: AccountCounts | null
  workers: WorkerCounts | null
  capacity: number
}

export interface ClusterNodesDTO {
  controller: ClusterControllerRow
  nodes: ClusterNodeRow[]
  alerts: ClusterAlert[]
  public_key: string
  fingerprint: string
}

// ClusterProvisionStep 为装机的一步：文字都已打码；还没有开始、结束时没有 started、finished
export interface ClusterProvisionStep {
  name: string
  state: 'pending' | 'running' | 'done' | 'failed' | 'skipped'
  category: string
  error: string
  started?: string
  finished?: string
  output: string[]
  warnings: string[]
  note: string
  need_root: boolean
}

export interface ClusterProvisionDetail extends ClusterProvisionSummary {
  steps: ClusterProvisionStep[]
  updated?: string
}

export interface ClusterPreflightSummary {
  arch: string
  os: string
  glibc: string
  cpus: number
  mem_total_mb: number
  authorized_keys: string
  controller_ip: string
}

// ClusterSyncNode 为一台节点的设置同步结果：changed 只有键名，没有取值
export interface ClusterSyncNode {
  id: string
  name: string
  ok: boolean
  restart_required: boolean
  changed: string[]
  error: string
  code: string
  reason: string
  time: string
}

export interface ClusterNodeDetail extends Omit<ClusterNodeRow, 'provision'> {
  provision: ClusterProvisionDetail
  preflight: ClusterPreflightSummary | null
  parity: string[]
  login_user: string
  added_at: string
  restrict_from: boolean
  fingerprint_verified: boolean
  last_sync: ClusterSyncNode | null
}

export interface ClusterProbeInput {
  host: string
  ssh_port: number
}

// ClusterProbeResult 为获取指纹的结果（只做密钥交换）：known、changed 为 known_hosts 里这个地址的登记，known_node 为同一地址已添加的
// 节点，same_key_as 为主机密钥相同的另一台节点；expires_in 秒内用一次
export interface ClusterProbeResult {
  probe_id: string
  addr: string
  key_type: string
  fingerprint: string
  known: boolean
  changed: boolean
  known_node: string
  same_key_as: string
  expires_in: number
}

export interface ClusterAddInput {
  probe_id: string
  fingerprint_confirmed: string
  expected_fingerprint: string
  user: string
  password: string
  name: string
  install_dir: string
  capacity_override: number
  auto_assign: boolean
  disable_root_password_login: boolean
  ufw_controller_only: boolean
  plaintext_ack: boolean
  fingerprint_unverified_ack: boolean
  controller_ip_changes: boolean
}

export interface ClusterRetryInput {
  password: string
  probe_id: string
  fingerprint_confirmed: string
  expected_fingerprint: string
  plaintext_ack: boolean
}

export interface ClusterAddResult {
  node_id: string
  state: string
}

export interface ClusterOpResult {
  node_id: string
  op: string
}

// ClusterRevealResult 为直连管理地址：local_url 带完整的节点管理令牌，只在这一次回答里出现
export interface ClusterRevealResult {
  local_url: string
  ssh_hint: string
  local_port: number
}

// ClusterSettings 为主控的多服务器设置：四个键为生效值，from_environment 为由进程环境变量设置、不能在线修改的键；
// mode_invalid_in_file 为 .env 里的 CLUSTER_MODE 写错了，保存时要连同 mode 一起提交
export interface ClusterSettings {
  mode: string
  browsers_per_core: number
  browser_mem_gb: number
  mem_reserve_gb: number
  browser_nice: number
  from_environment: string[]
  public_key: string
  fingerprint: string
  mode_invalid_in_file: boolean
}

// ClusterSettingsUpdate 为逐项修改：没写的不改
export interface ClusterSettingsUpdate {
  mode?: 'off' | 'controller'
  browsers_per_core?: number
  browser_mem_gb?: number
  mem_reserve_gb?: number
  browser_nice?: number
}

export interface ClusterSyncResult {
  nodes: ClusterSyncNode[]
}

// ClusterApiError 为接口的错误：code 为 {"error":{"code","message"}} 里的错误码（不是 JSON 时为空），message 为服务端的说明
export class ClusterApiError extends Error {
  readonly status: number
  readonly code: string

  constructor(message: string, status: number, code: string) {
    super(message)
    this.name = 'ClusterApiError'
    this.status = status
    this.code = code
  }
}

async function responseError(response: Response): Promise<ClusterApiError> {
  let message = response.statusText || `HTTP ${response.status}`
  let code = ''
  try {
    const value = (await response.json()) as {
      error?: { code?: unknown; message?: unknown }
    } | null
    if (typeof value?.error?.message === 'string') message = value.error.message
    if (typeof value?.error?.code === 'string') code = value.error.code
  } catch {
    // 不是 JSON（未注册的路径、反向代理的错误页）：按状态行
  }
  return new ClusterApiError(message, response.status, code)
}

// request 执行一次请求；body 现拼成 JSON，不留引用。不带 X-Cluster-Node（见文件开头）
async function request<T>(
  method: string,
  path: string,
  body?: unknown,
  cache: RequestCache = 'default',
): Promise<T> {
  const response = await fetch(path, {
    method,
    cache,
    ...(body === undefined
      ? {}
      : { headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) }),
  })
  controllerClock.sync(Date.parse(response.headers.get('Date') ?? ''))
  if (!response.ok) throw await responseError(response)
  return (await response.json()) as T
}

function nodePath(id: string, rest = ''): string {
  return `/api/cluster/nodes/${encodeURIComponent(id)}${rest}`
}

export const clusterApi = {
  // summary 读这台的多服务器模式：404（单机）与任何出错都算单机，不抛错、不写控制台（D41）
  summary: async (): Promise<ClusterSummary> => {
    try {
      const response = await fetch('/api/cluster/summary')
      const body: unknown = response.ok ? await response.json() : null
      return parseSummary(response.status, body)
    } catch {
      return parseSummary(0, null)
    }
  },
  // mode 与 summary 相同，但问不到（连不上、登录过期、反向代理的错误页）时抛错：查看节点时靠它确认这台仍是主控（nodeGuard.ts），
  // 问不到不能当成单机，也不能当成主控
  mode: async (): Promise<ClusterSummary> => {
    const response = await fetch('/api/cluster/summary', { cache: 'no-store' })
    if (!response.ok && response.status !== 404) throw await responseError(response)
    return parseSummary(response.status, response.ok ? await response.json() : null)
  },
  nodes: () => request<ClusterNodesDTO>('GET', '/api/cluster/nodes'),
  node: (id: string) => request<ClusterNodeDetail>('GET', nodePath(id)),
  probe: (input: ClusterProbeInput) =>
    request<ClusterProbeResult>('POST', '/api/cluster/nodes/probe', input),
  add: (input: ClusterAddInput) =>
    request<ClusterAddResult>('POST', '/api/cluster/nodes', input, 'no-store'),
  retry: (id: string, input: ClusterRetryInput) =>
    request<ClusterAddResult>('POST', nodePath(id, '/provision/retry'), input, 'no-store'),
  restart: (id: string) => request<ClusterOpResult>('POST', nodePath(id, '/restart')),
  // remove 删除节点：wipe 为清掉节点上的数据（服务端默认也是），force 为连不上时只删本机的记录
  remove: (id: string, options: { wipe: boolean; force: boolean }) =>
    request<ClusterOpResult>(
      'DELETE',
      nodePath(id, `?wipe=${options.wipe ? 1 : 0}${options.force ? '&force=1' : ''}`),
    ),
  reveal: (id: string) =>
    request<ClusterRevealResult>('POST', nodePath(id, '/reveal-admin'), undefined, 'no-store'),
  setCapacity: (id: string, override: number) =>
    request<ClusterNodeRow>('PUT', nodePath(id, '/capacity'), { override }),
  settings: () => request<ClusterSettings>('GET', '/api/cluster/settings'),
  // saveSettings 只提交要改的项；关闭主控模式之后的回答只有 {"mode":"off"}
  saveSettings: (update: ClusterSettingsUpdate) =>
    request<ClusterSettings | { mode: 'off' }>('PUT', '/api/cluster/settings', update),
  sync: () => request<ClusterSyncResult>('POST', '/api/cluster/settings/sync'),
}
