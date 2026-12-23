import { useI18n } from '@/i18n'
import { clusterApi } from './cluster.ts'
import {
  CLUSTER_NODE_HEADER,
  isNodeAnswer,
  requireCurrentView,
  viewEpoch,
  viewSignal,
  type ClusterSummary,
} from './clusterView.ts'

// 查看节点时管理请求的几道检查（C3 提交 9，api.ts 的 requestJSON 与 requestCommand、App.vue 的事件流用）。
// 单机的服务端不看 X-Cluster-Node（单机模式与没有多服务器时逐字节相同），节点模式也一样：主控模式在别处关闭之后（另一个页面、另一个
// 管理员，或改了 .env 再重启），带着节点的请求会由这台自己执行，只有页面发现得了。前面的反向代理没有转发这个请求头时，主控同样
// 自己执行。所以：
// - 成功的回答要带着查看节点的标记（isNodeAnswer），没有的不采用，并再问一次摘要：已经不是主控的回到本机；仍是主控的多半是反向代理
//   没有转发 X-Cluster-Node、或换掉了响应头 Content-Security-Policy，页面上写明；
// - 写操作之前，当前视图的上一个回答要带着标记（provenView），还没有的先带着节点读一次状态，读到的没有标记就不发；然后问一次摘要，
//   不是主控、或问不到时不发；
// - 剩下的窗口有两处，这时发出的操作仍会由这台自己执行：问到摘要与发出之间的一次往返里主控模式关闭；正在查看节点时反向代理改成
//   不转发请求头，下一次读状态（窗口可见时 3 秒一次）之前的第一个操作。从它的回答就发现：之后的不再发，做成了的写明可能已由本机执行；
// - 读请求在换到别的服务器时中止（见 viewSignal）。写操作不中止：切换之前会先等它们做完

let gone: (summary: ClusterSummary) => void = () => {}

// onControllerGone 登记“这台已经不是主控”的回调（clusterStore.ts 的 useCluster 用），只有一个
export function onControllerGone(listener: (summary: ClusterSummary) => void): void {
  gone = listener
}

// requireController 问一次这台是不是主控：不是时通知页面回到本机并抛错；问不到时抛出请求的错误（不当成单机：服务可能正在重启）
export async function requireController(): Promise<void> {
  const summary = await clusterApi.mode()
  if (summary.mode === 'controller') return
  gone(summary)
  throw new Error(useI18n().t('nodeView.modeOff'))
}

// provenView 为带着节点的请求最近一个回答有查看节点的标记时，发出它的视图序号；那个回答没有标记时为 -1。主控自己拒绝的（节点连不上等）
// 同样有标记：请求头到了主控就算
let provenView = -1

// adminFetch 发出一个管理请求；请求头里没有 X-Cluster-Node（看本机，或总是主控自己的接口）时就是 fetch
export async function adminFetch(
  path: string,
  init: RequestInit & { headers: Headers },
): Promise<Response> {
  if (!init.headers.has(CLUSTER_NODE_HEADER)) return fetch(path, init)
  const view = viewEpoch()
  const read = (init.method ?? 'GET') === 'GET'
  let response: Response
  if (read) {
    const signals = [viewSignal(), init.signal].filter((signal) => signal instanceof AbortSignal)
    response = await fetch(path, { ...init, signal: AbortSignal.any(signals) })
  } else {
    if (provenView !== view) await probeView(init.headers.get(CLUSTER_NODE_HEADER)!)
    await requireController()
    requireCurrentView(view)
    if (provenView !== view) throw new Error(useI18n().t('nodeView.unproven'))
    response = await fetch(path, init)
  }
  const marked = isNodeAnswer(response.headers)
  provenView = marked ? view : -1
  if (response.ok && !marked) {
    await requireController()
    throw new Error(useI18n().t(read ? 'nodeView.unproven' : 'nodeView.unprovenWrite'))
  }
  return response
}

// probeView 带着节点读一次状态，只看回答有没有标记（记在 provenView 里），正文不要
async function probeView(node: string): Promise<void> {
  const headers = new Headers({ [CLUSTER_NODE_HEADER]: node })
  const { body } = await adminFetch('/api/status', { headers })
  await body?.cancel()
}
