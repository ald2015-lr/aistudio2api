import type { TranslationKey } from '@/i18n'
import type { AutoBuiltinTools, ServiceConfig } from '@/types'

// 自动打开内置工具（AUTO_BUILTIN_TOOLS，docs/auto-tools.md 2.6）在设置页的显示规则：下拉框三项与默认值、旧版服务端不返回时的显示值、
// 保存前的校验（与服务端的取值一致：off、fallback 或 early）。请求卡片的标签在 antiTruncation.ts（requestTruncationTags），
// 文字在 i18n.ts（settings.autoBuiltinTools*、logs.autoTools*，中英两份）

// autoBuiltinToolsDefault 与服务端 AUTO_BUILTIN_TOOLS 的默认值一致：提前开 + 失败兜底
export const autoBuiltinToolsDefault: AutoBuiltinTools = 'early'

// AutoBuiltinToolsOption 为下拉框的一项：value 为保存的取值，key 为显示文字的翻译键
export interface AutoBuiltinToolsOption {
  value: AutoBuiltinTools
  key: TranslationKey
}

// autoBuiltinToolsOptions 为下拉框的三项，按 early（默认）、fallback、off 的顺序
export const autoBuiltinToolsOptions: readonly AutoBuiltinToolsOption[] = [
  { value: 'early', key: 'settings.autoBuiltinToolsEarly' },
  { value: 'fallback', key: 'settings.autoBuiltinToolsFallback' },
  { value: 'off', key: 'settings.autoBuiltinToolsOff' },
]

// isAutoBuiltinTools 判断取值是三项之一（服务端保存为小写，这里不做大小写转换）
export function isAutoBuiltinTools(value: unknown): value is AutoBuiltinTools {
  return autoBuiltinToolsOptions.some((option) => option.value === value)
}

// autoBuiltinToolsValid 判断自动打开内置工具的取值可以保存：off、fallback 或 early；旧版服务端不返回这一项时不校验
export function autoBuiltinToolsValid(value: unknown): boolean {
  return value === undefined || isAutoBuiltinTools(value)
}

// autoBuiltinToolsFormField 返回设置页读入服务配置时这一项的取值：服务端返回的值照搬（写法不认识时原样保留，保存前由
// autoBuiltinToolsValid 提示）；旧版服务端不返回时按默认 early 显示（保存时旧版服务端忽略这个字段，新版服务端总是返回，不会把默认值写回去）
export function autoBuiltinToolsFormField(
  config: Pick<ServiceConfig, 'auto_builtin_tools'>,
): AutoBuiltinTools {
  return config.auto_builtin_tools ?? autoBuiltinToolsDefault
}
