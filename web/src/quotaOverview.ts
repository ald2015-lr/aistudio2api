import type { QuotaOverview, QuotaOverviewModel } from '@/types'

// 号池额度一览（GET /api/quota/overview，见 app/quota_overview.go）在用量页卡片里的纯计算：堆叠条的百分比、最早恢复的剩余秒数、
// 卡片该显示的状态与沿用的行

// QuotaOverviewShares 为堆叠条五段的百分比（整数，和为 100；总数为 0 时都为 0）
export interface QuotaOverviewShares {
  available: number
  cooling: number
  exhausted: number
  forbidden: number
  other: number
}

const shareParts = ['available', 'cooling', 'exhausted', 'forbidden', 'other'] as const

// quotaOverviewShares 按最大余数法把五项换成整数百分比，和正好为 100（只取整会差一两个点，堆叠条对不齐）；总数为 0 时都为 0
export function quotaOverviewShares(
  model: Pick<QuotaOverviewModel, (typeof shareParts)[number] | 'total'>,
): QuotaOverviewShares {
  const shares: QuotaOverviewShares = {
    available: 0,
    cooling: 0,
    exhausted: 0,
    forbidden: 0,
    other: 0,
  }
  const total = shareParts.reduce((sum, part) => sum + Math.max(0, model[part]), 0)
  if (total <= 0) return shares
  const remainders = shareParts.map((part, order) => {
    const exact = (Math.max(0, model[part]) * 100) / total
    shares[part] = Math.floor(exact)
    return { part, order, rest: exact - Math.floor(exact) }
  })
  let left = 100 - shareParts.reduce((sum, part) => sum + shares[part], 0)
  // 余数大的先补；余数相同时按五段的顺序
  remainders.sort((a, b) => b.rest - a.rest || a.order - b.order)
  for (const item of remainders) {
    if (left <= 0) break
    shares[item.part]++
    left--
  }
  return shares
}

// quotaRecoverSeconds 返回最早恢复距现在的整秒数（向上取整，已过去时为 0）；没有或认不出 recover_at 时为 null。
// now 为本机毫秒时刻，toLocal 把服务端时刻换算成本机毫秒时刻（serverClock 的 serverTime）
export function quotaRecoverSeconds(
  model: Pick<QuotaOverviewModel, 'recover_at'>,
  now: number,
  toLocal: (time: string) => number,
): number | null {
  if (model.recover_at === undefined) return null
  const at = toLocal(model.recover_at)
  if (!Number.isFinite(at)) return null
  return Math.max(0, Math.ceil((at - now) / 1000))
}

// quotaOverviewState 返回卡片的状态：生成服务没有运行、运行中还没有统计结果（服务启动后约 30 秒内）或已有结果
export function quotaOverviewState(
  overview: Pick<QuotaOverview, 'running' | 'generated_at'>,
): 'notRunning' | 'pending' | 'ready' {
  if (!overview.running) return 'notRunning'
  return overview.generated_at === undefined ? 'pending' : 'ready'
}

// quotaOverviewCarried 判断这一行是沿用上一次的统计（候选索引重建后这个模型还没有再被请求、也还没有再预热分类）
export function quotaOverviewCarried(model: Pick<QuotaOverviewModel, 'as_of'>): boolean {
  return model.as_of !== undefined
}
