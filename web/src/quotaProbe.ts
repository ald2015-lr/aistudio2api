import type { TranslationKey } from '@/i18n'
import type { QuotaProbeKey, WorkerPartition } from '@/types'

// 额度试探（冷启动学习期，QUOTA_PROBE_LIMIT，见 app/quota_probe.go）在服务配置页的取值规则，与服务端校验一致；
// 以及状态接口 quota_probe 在侧栏的显示（app/quota_probe_admin.go）：服务端只放状态变化时才改变的字段，暂停中的剩余秒数由页面
// 按 until 与服务端时钟换算，暂停到期、下一个请求认领试探之前状态仍为 paused，要写“等下一个请求试探”

// quotaProbeLimitMax 为 QUOTA_PROBE_LIMIT 的上限（每个号池每个模型同时最多几个冷启动试探）
export const quotaProbeLimitMax = 4

// quotaProbeLimitValid 判断额度试探并发数可以保存：0（关闭）到 quotaProbeLimitMax 的整数；旧版服务端不返回这一项时（undefined）不校验
export function quotaProbeLimitValid(value: unknown): boolean {
  if (value === undefined) return true
  return (
    typeof value === 'number' &&
    Number.isInteger(value) &&
    value >= 0 &&
    value <= quotaProbeLimitMax
  )
}

// quotaProbeSection 返回键显示在侧栏哪个号池的 Worker 行下面：按请求入口，默认地址写在普通号池下
export function quotaProbeSection(key: Pick<QuotaProbeKey, 'pool'>): WorkerPartition {
  return key.pool === 'ultra' || key.pool === 'pro' ? key.pool : 'normal'
}

// quotaProbeLabelKey 返回侧栏一行的前缀：按入口（默认、Ultra、Pro）与状态（学习期为“额度学习”，暂停与试探中为“额度暂停”）
export function quotaProbeLabelKey(key: Pick<QuotaProbeKey, 'pool' | 'state'>): TranslationKey {
  const learning = key.state === 'learning'
  switch (key.pool) {
    case 'ultra':
      return learning ? 'app.ultraQuotaProbeLearningModel' : 'app.ultraQuotaProbePausedModel'
    case 'pro':
      return learning ? 'app.proQuotaProbeLearningModel' : 'app.proQuotaProbePausedModel'
    default:
      return learning ? 'app.quotaProbeLearningModel' : 'app.quotaProbePausedModel'
  }
}

// quotaProbePoolLabel 返回悬停说明里的号池：默认地址按界面语言，/pro、/ultra 照写（与运行日志的号池标签相同，两种语言一样）
export function quotaProbePoolLabel(
  key: Pick<QuotaProbeKey, 'pool'>,
  t: (key: TranslationKey) => string,
): string {
  if (key.pool === 'pro') return '/pro'
  if (key.pool === 'ultra') return '/ultra'
  return t('app.quotaProbePoolNormal')
}

// quotaProbeRemaining 返回暂停中的键距恢复还剩的整秒数（向上取整；已到期时为 0 或负数）；不是暂停中、没有或认不出恢复时刻时为 null。
// now 为本机毫秒时刻，toLocal 把服务端时刻换算成本机毫秒时刻（serverClock 的 serverTime）
export function quotaProbeRemaining(
  key: Pick<QuotaProbeKey, 'state' | 'until'>,
  now: number,
  toLocal: (time: string) => number,
): number | null {
  if (key.state !== 'paused' || key.until === undefined) return null
  const until = toLocal(key.until)
  if (!Number.isFinite(until)) return null
  return Math.ceil((until - now) / 1000)
}

// quotaProbeAwaiting 判断暂停中的键已过恢复时刻、在等下一个请求试探（恢复时刻缺失或认不出时同样按已到期显示）
export function quotaProbeAwaiting(
  key: Pick<QuotaProbeKey, 'state' | 'until'>,
  now: number,
  toLocal: (time: string) => number,
): boolean {
  if (key.state !== 'paused') return false
  const seconds = quotaProbeRemaining(key, now, toLocal)
  return seconds === null || seconds <= 0
}
