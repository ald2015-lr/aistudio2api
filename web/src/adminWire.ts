import type { AdminEvent } from '@/types'
import { withClusterNode } from './clusterView.ts'

// 管理接口里不经 fetch 的几处写法：事件流的事件外壳、事件流与 CSV 下载的地址（这两个带不了请求头，查看节点时把节点写进查询参数）。
// 只有纯函数、运行时只引用相对路径的模块，node --test 直接跑（见 adminWire.test.ts）；api.ts 引用这里的

// parseAdminEvent 校验单一事件流的事件外壳；不认识的事件返回 undefined
export function parseAdminEvent(raw: string): AdminEvent | undefined {
  const value: unknown = JSON.parse(raw)
  if (typeof value !== 'object' || value === null || !('type' in value) || !('data' in value)) {
    return undefined
  }

  const type = value.type
  if (type === 'accounts_delta' || type === 'cooldowns_delta') {
    // 增量事件必须带版本号与起点版本号，缺了无法按版本合并
    const data = value.data
    if (
      !('seq' in value) ||
      typeof value.seq !== 'number' ||
      typeof data !== 'object' ||
      data === null ||
      !('base' in data) ||
      typeof data.base !== 'number'
    ) {
      return undefined
    }
    return value as AdminEvent
  }
  if (type === 'cluster') {
    // 节点有变化（只有主控推送）：页面据此重新读节点列表
    const data = value.data
    if (
      typeof data !== 'object' ||
      data === null ||
      !('node_id' in data) ||
      typeof data.node_id !== 'string'
    ) {
      return undefined
    }
    return value as AdminEvent
  }
  if (
    type !== 'status' &&
    type !== 'log' &&
    type !== 'accounts' &&
    type !== 'models' &&
    type !== 'cooldowns' &&
    type !== 'request'
  ) {
    return undefined
  }

  return value as AdminEvent
}

// adminEventsURL 返回管理事件流的地址：delta 为真时带 delta=1，账户列表与冷却列表在第一份整份之后改收增量（旧版服务忽略这个参数，
// 照常推整份）；node 为正在查看的节点（空为本机）
export function adminEventsURL(delta: boolean, node: string): string {
  return withClusterNode(delta ? '/api/events?delta=1' : '/api/events', node)
}

// usageExportURL 返回用量明细 CSV 的下载地址：同源链接自动携带管理令牌 Cookie；node 同上
export function usageExportURL(query: URLSearchParams, node: string): string {
  return withClusterNode(`/api/usage/records.csv?${query.toString()}`, node)
}
