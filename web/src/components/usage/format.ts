import { computed } from 'vue'
import { channelLabelKey, useI18n, type TranslationKey } from '@/i18n'
import type { UpstreamChannel, UsageDimension } from '@/types'
import { protocolLabels } from './model'

const stateKeys: Record<string, TranslationKey> = {
  completed: 'usage.state.completed',
  tool_calls: 'usage.state.tool_calls',
  limited: 'usage.state.limited',
  blocked: 'usage.state.blocked',
  failed: 'usage.state.failed',
  overload_paused: 'usage.state.overload_paused',
  cancelled: 'usage.state.cancelled',
}

// protocolKeys 是按端点类别归类的协议的翻译键；产品协议名（OpenAI、Anthropic、Gemini 等）不翻译，见 protocolLabels
const protocolKeys: Record<string, TranslationKey> = {
  images: 'usage.protocol.images',
  audio: 'usage.protocol.audio',
  videos: 'usage.protocol.videos',
  files: 'usage.protocol.files',
  other: 'usage.protocol.other',
}

const downgradeKeys: Record<string, TranslationKey> = {
  rejected: 'usage.downgrade.rejected',
  passed: 'usage.downgrade.passed',
  unjudged: 'usage.downgrade.unjudged',
}

// useUsageFormat 提供随界面语言变化的数字、耗时、时间与维度取值格式
export function useUsageFormat() {
  const { t, tf, locale } = useI18n()
  const compactFormat = computed(
    () => new Intl.NumberFormat(locale.value, { notation: 'compact', maximumFractionDigits: 1 }),
  )
  const integerFormat = computed(() => new Intl.NumberFormat(locale.value))

  // compact 以紧凑格式显示数量
  const compact = (value: number): string => compactFormat.value.format(value)

  // integer 以千分位显示整数
  const integer = (value: number): string => integerFormat.value.format(value)

  // percent 显示比例，空值显示破折号
  const percent = (value: number | null, digits = 1): string =>
    value === null
      ? '—'
      : `${(value * 100).toLocaleString(locale.value, { maximumFractionDigits: digits })}%`

  // duration 把毫秒显示为毫秒、秒或分钟。先按显示精度取整再决定单位：
  // 原先分钟以下的秒数单独四舍五入，119.6 秒显示为 "1 min 60 s"，59.96 秒显示为 "60 s"
  const duration = (milliseconds: number): string => {
    if (milliseconds <= 0) return '—'
    const rounded = Math.round(milliseconds)
    if (rounded < 1000) return `${rounded} ms`
    const tenths = Math.round(milliseconds / 100)
    if (tenths < 600)
      return `${(tenths / 10).toLocaleString(locale.value, { maximumFractionDigits: 1 })} s`
    const totalSeconds = Math.round(milliseconds / 1000)
    return `${Math.floor(totalSeconds / 60)} min ${totalSeconds % 60} s`
  }

  // dateTime 显示带月日的本地时间，seconds 为真时显示秒
  const dateTime = (value: string | Date, seconds = false): string =>
    new Date(value).toLocaleString(locale.value, {
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
      ...(seconds ? { second: '2-digit' } : {}),
      hour12: false,
    })

  // clock 显示本地时分秒
  const clock = (value: string | Date): string =>
    new Date(value).toLocaleTimeString(locale.value, { hour12: false })

  // ago 显示距今的相对时间
  const ago = (value: string, now: number): string => {
    const seconds = Math.max(0, Math.round((now - new Date(value).getTime()) / 1000))
    if (seconds < 10) return t('usage.justNow')
    if (seconds < 60) return tf('usage.secondsAgo', { n: seconds })
    if (seconds < 3600) return tf('usage.minutesAgo', { n: Math.floor(seconds / 60) })
    if (seconds < 86_400) return tf('usage.hoursAgo', { n: Math.floor(seconds / 3600) })
    return tf('usage.daysAgo', { n: Math.floor(seconds / 86_400) })
  }

  // bucketLabel 按分桶粒度格式化横轴时间，跨天的分钟或小时分桶带上日期
  const bucketLabel = (at: string, bucketSeconds: number, multiDay: boolean): string => {
    const date = new Date(at)
    const day = date.toLocaleDateString(locale.value, { month: '2-digit', day: '2-digit' })
    if (bucketSeconds >= 86_400) return day
    const time = date.toLocaleTimeString(locale.value, {
      hour: '2-digit',
      minute: '2-digit',
      hour12: false,
    })
    return multiDay ? `${day} ${time}` : time
  }

  // dimensionLabel 返回维度取值的显示名
  const dimensionLabel = (dimension: UsageDimension | 'status', key: string): string => {
    if (key === '') return t('usage.unassigned')
    if (dimension === 'channel' && (key === 'build' || key === 'playground'))
      return t(channelLabelKey(key as UpstreamChannel))
    if (dimension === 'protocol') {
      const protocolKey = protocolKeys[key]
      return protocolKey === undefined ? (protocolLabels[key] ?? key) : t(protocolKey)
    }
    if (dimension === 'state') {
      const stateKey = stateKeys[key]
      return stateKey === undefined ? key : t(stateKey)
    }
    if (dimension === 'pool') {
      if (key === 'ultra') return t('pool.ultra')
      if (key === 'pro') return t('pool.pro')
      if (key === 'normal') return t('pool.normal')
    }
    return key
  }

  // downgradeLabel 返回降级判定结论的显示名
  const downgradeLabel = (verdict: string): string => {
    const key = downgradeKeys[verdict]
    return key === undefined ? verdict : t(key)
  }

  return {
    compact,
    integer,
    percent,
    duration,
    dateTime,
    clock,
    ago,
    bucketLabel,
    dimensionLabel,
    downgradeLabel,
  }
}

// formatBytes 以 KiB 或 B 显示字节数
export function formatBytes(value: number): string {
  return value >= 1024 ? `${(value / 1024).toFixed(1)} KiB` : `${value} B`
}
