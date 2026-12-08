import type { TranslationKey } from '@/i18n'
import type { ModelOverloadKey } from '@/types'

// 模型过载刹车状态（状态接口 model_overload.keys）在管理页的显示，侧栏与服务配置页共用：服务端只放状态变化时才改变的字段，不推送倒计时，
// 暂停中的键由页面按恢复时刻（until）与服务端时钟换算剩余秒数。暂停到期后、下一个请求认领试探之前状态仍为 paused（没有变化、不重推，
// 低流量的模型最长约 10 分钟），这时要写“暂停已到期，等下一个请求试探”，不能停在一个已过去的恢复时刻

// overloadPauseRemaining 返回暂停中的键距恢复还剩的整秒数（向上取整；已到期时为 0 或负数）；不是暂停中、没有或认不出恢复时刻时为 null。
// now 为本机毫秒时刻，toLocal 把服务端时刻换算成本机毫秒时刻（serverClock 的 serverTime）
export function overloadPauseRemaining(
  key: Pick<ModelOverloadKey, 'state' | 'until'>,
  now: number,
  toLocal: (time: string) => number,
): number | null {
  if (key.state !== 'paused' || key.until === undefined) return null
  const until = toLocal(key.until)
  if (!Number.isFinite(until)) return null
  return Math.ceil((until - now) / 1000)
}

// overloadPauseAwaiting 判断暂停中的键已过恢复时刻、在等下一个请求试探（恢复时刻缺失或认不出时同样按已到期显示，不写一个无效的时刻）
export function overloadPauseAwaiting(
  key: Pick<ModelOverloadKey, 'state' | 'until'>,
  now: number,
  toLocal: (time: string) => number,
): boolean {
  if (key.state !== 'paused') return false
  const seconds = overloadPauseRemaining(key, now, toLocal)
  return seconds === null || seconds <= 0
}

// overloadLabelKey 返回侧栏一个模型过载键的行前缀（按分区写在普通、Ultra、Pro 各自的 Worker 行下面）：刹车中（暂停、试探）为“过载刹车”；
// 只收紧（刹车暂停为 0、不刹车）时过载中的键为“过载收紧”，不写“刹车”
export function overloadLabelKey(
  key: Pick<ModelOverloadKey, 'state' | 'partition'>,
): TranslationKey {
  const hot = key.state === 'hot'
  switch (key.partition) {
    case 'ultra':
      return hot ? 'app.ultraOverloadHotModel' : 'app.ultraOverloadModel'
    case 'pro':
      return hot ? 'app.proOverloadHotModel' : 'app.proOverloadModel'
    default:
      return hot ? 'app.overloadHotModel' : 'app.overloadModel'
  }
}
