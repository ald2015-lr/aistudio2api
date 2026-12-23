import { computed, onScopeDispose, ref, shallowRef } from 'vue'
import {
  ClusterApiError,
  clusterApi,
  type ClusterAlert,
  type ClusterNodeRow,
  type ClusterNodesDTO,
} from '@/cluster'
import { stateText, throttle, type ClusterMode, type ClusterSummary } from '@/clusterView'
import { useI18n } from '@/i18n'
import { clusterZhCN, type ClusterKey } from '@/i18n-cluster'
import { onControllerGone } from '@/nodeGuard'

// 多服务器页面的状态（App.vue 用一次）与几处共用的文字。单机只在挂载时问一次 GET /api/cluster/summary（404），之后没有任何请求与
// 定时器（D41）；主控上节点列表给服务器页与顶栏的节点选择共用：服务器页打开时由它每 5 秒要求刷新，cluster 事件来时每秒至多刷新一次，
// 其余时候每 30 秒刷新一次（顶栏的选项与“节点还在不在”靠它）

// BACKGROUND_MS 为服务器页没有打开时节点列表的刷新间隔，EVENT_MS 为 cluster 事件触发刷新的最小间隔
const BACKGROUND_MS = 30_000
const EVENT_MS = 1_000

// useCluster 返回多服务器的状态；onModeOff 在发现主控模式已经关闭时调用，here 为是这个页面关的（假为别处关的）
export function useCluster(onModeOff: (here: boolean) => void) {
  const { errorText } = useI18n()
  const summary = shallowRef<ClusterSummary>({ mode: 'off' })
  // resolved 为摘要已经回答过：在此之前记着的服务器页先等着，不急着换成日志
  const resolved = ref(false)
  const mode = computed<ClusterMode>(() => summary.value.mode)
  const nodes = shallowRef<ClusterNodesDTO | null>(null)
  const error = ref('')
  let inflight: Promise<void> | null = null
  let again = false
  let timer: number | undefined

  function stop(): void {
    window.clearInterval(timer)
    timer = undefined
    events.cancel()
  }

  function apply(next: ClusterSummary, here = false): void {
    const wasController = mode.value === 'controller'
    summary.value = next
    if (next.mode === 'controller') {
      if (timer === undefined) {
        timer = window.setInterval(() => {
          if (document.visibilityState === 'visible') void refresh()
        }, BACKGROUND_MS)
      }
      return
    }
    stop()
    nodes.value = null
    error.value = ''
    if (wasController) onModeOff(here)
  }

  async function fetchNodes(): Promise<void> {
    try {
      const list = await clusterApi.nodes()
      if (mode.value !== 'controller') return
      nodes.value = list
      error.value = ''
    } catch (reason) {
      if (reason instanceof ClusterApiError && reason.status === 404) {
        // 接口没有了：主控模式在别处关闭了，重新看一次模式
        apply(await clusterApi.summary())
        if (mode.value !== 'controller') return
      }
      error.value = clusterErrorText(reason, errorText)
    }
  }

  // refresh 重新读节点列表：已有请求在途时并入它，并在它结束后再读一次（操作之后的刷新不会拿到操作之前的列表）。从不抛错
  function refresh(): Promise<void> {
    if (mode.value !== 'controller') return Promise.resolve()
    if (inflight !== null) {
      again = true
      return inflight
    }
    inflight = (async () => {
      try {
        do {
          again = false
          await fetchNodes()
        } while (again && mode.value === 'controller')
      } finally {
        inflight = null
      }
    })()
    return inflight
  }

  const events = throttle(() => void refresh(), EVENT_MS)

  // load 在页面挂载时读一次摘要
  async function load(): Promise<void> {
    apply(await clusterApi.summary())
    resolved.value = true
    await refresh()
  }

  onScopeDispose(stop)
  // 查看节点的请求发现这台已经不是主控（见 nodeGuard.ts）：不等下一次刷新节点列表
  onControllerGone((next) => apply(next))

  return {
    summary,
    mode,
    resolved,
    nodes,
    error,
    load,
    refresh,
    // onEvent 在事件流收到 cluster 事件时调用
    onEvent: events.call,
    // turnedOff 在这个页面关闭了主控模式之后调用
    turnedOff: () => apply({ mode: 'off' }, true),
  }
}

function clusterKey(prefix: 'cluster.alert.' | 'cluster.err.', code: string): ClusterKey | null {
  const key = prefix + code
  return Object.hasOwn(clusterZhCN, key) ? (key as ClusterKey) : null
}

// DETAILED 为说明里另有原因、字段、名称或版本，而页面别处没有写着的代码：其他语言在译文后面照写服务端的说明（中文），不然看不出是什么
// 问题。没列的说明与译文相同，或者数值在表格与详情里有
const DETAILED: ReadonlySet<string> = new Set([
  'controller_warning',
  'node_inert',
  'node_bad_status',
  'version_mismatch',
  'proto_mismatch',
  'other_controller_removed',
  'cluster_node_input',
  'cluster_probe_failed',
  'cluster_key_failed',
  'cluster_internal',
  'cluster_target_local',
  'cluster_node_exists',
  'cluster_node_busy',
  'cluster_node_not_ready',
  'cluster_node_unreachable',
  'cluster_node_bad_gateway',
  'cluster_node_accounts_unknown',
])

// localized 选择说明：中文界面用服务端的中文说明（带节点名称、原因等，更具体），其他语言按代码换成译文（DETAILED 里的另加服务端的
// 说明）；没有译文时照写服务端的
function localized(
  prefix: 'cluster.alert.' | 'cluster.err.',
  code: string,
  message: string,
): string {
  const { t, locale } = useI18n()
  const key = clusterKey(prefix, code)
  if (key === null || (locale.value === 'zh-CN' && message !== '')) return message
  return DETAILED.has(code) && message !== '' ? t(key) + t('common.colon') + message : t(key)
}

// clusterErrorText 返回多服务器接口错误的界面文字；连不上服务时为服务离线
export function clusterErrorText(error: unknown, fallback?: (error: unknown) => string): string {
  if (error instanceof ClusterApiError) {
    return codeText(error.code, error.message)
  }
  return (fallback ?? useI18n().errorText)(error)
}

// codeText 按错误码与服务端的说明返回界面文字（同步结果、向导里记下的错误）
export function codeText(code: string, message: string): string {
  return localized('cluster.err.', code, message)
}

// alertText 返回一条告警的界面文字
export function alertText(alert: ClusterAlert): string {
  return localized('cluster.alert.', alert.code, alert.message)
}

// nodeStateText 返回节点状态徽标的文字
export function nodeStateText(
  row: Pick<ClusterNodeRow, 'state' | 'accounts' | 'provision'>,
): string {
  const { tf } = useI18n()
  const { key, values } = stateText(row)
  return tf(key, values)
}

// toneClass 为状态徽标、告警圆点与文字的颜色
export const TONE_DOT = {
  ok: 'bg-green-500',
  busy: 'bg-cyan-400 animate-pulse',
  warn: 'bg-yellow-400',
  bad: 'bg-red-500',
  neutral: 'bg-gray-500',
} as const

export const TONE_TEXT = {
  ok: 'text-green-400',
  busy: 'text-cyan-300',
  warn: 'text-yellow-400',
  bad: 'text-red-300',
  neutral: 'text-gray-400',
} as const
