import type { TranslationKey } from '@/i18n'
import type { AntiTruncationFailure, RequestLog, ServiceConfig } from '@/types'

// 抗截断（long- 流式、full- 一次性完整输出，docs/anti-truncation.md）在管理页的显示规则，设置页与请求卡片共用：
//   - 设置页“每个请求最多救援轮数”的取值范围（与服务端 ANTI_TRUNCATION_MAX_ROUNDS 的校验一致：0 到 8 的整数）、“内容拦截后最多再换几种写法”的
//     取值范围（与服务端 ANTI_TRUNCATION_BLOCK_RETRIES 的校验一致：0 到 3 的整数）与“结尾没闭合时核对”的写法（与服务端 ANTI_TRUNCATION_TAIL_CHECK
//     的校验一致：off，或 fence、tag 中的一个或两个）；
//   - 请求卡片“结束原因”旁的标签：只按 request.finished 已有的抗截断字段（rounds、recovery、tail、req_flags、interrupts，
//     未救回时另看 finish_reason）显示，
//     这些字段只在生成请求上写、零值不写，旧版服务端与旧记录没有它们时不显示任何标签。标签文字在 i18n.ts（logs.trunc*，中英两份）；
//   - 自动打开内置工具（AUTO_BUILTIN_TOOLS，docs/auto-tools.md 7.4）的标签同样只按 req_flags 显示：auto_*（提前打开）、regen_*（兜底打开）、
//     want_*（模型想调但没打开）、auto_used（打开的工具确实用上了）、auto_off（本请求因上游报错停用了自动工具），文字在 i18n.ts（logs.autoTool*）

// antiTruncationRoundsMax、antiTruncationRoundsDefault 与服务端 ANTI_TRUNCATION_MAX_ROUNDS 的上限、默认值一致
export const antiTruncationRoundsMax = 8
export const antiTruncationRoundsDefault = 5

// antiTruncationBlockRetriesMax、antiTruncationBlockRetriesDefault 与服务端 ANTI_TRUNCATION_BLOCK_RETRIES 的上限、默认值一致（换写法的提示只有 3 种）
export const antiTruncationBlockRetriesMax = 3
export const antiTruncationBlockRetriesDefault = 3

// integerInRange 判断取值是 0 到 max 的整数；旧版服务端不返回这一项（undefined）时不校验
function integerInRange(value: unknown, max: number): boolean {
  if (value === undefined) return true
  return typeof value === 'number' && Number.isInteger(value) && value >= 0 && value <= max
}

// antiTruncationRoundsValid 判断每个请求最多救援轮数可以保存：0 到 8 的整数；旧版服务端不返回这一项时不校验
export function antiTruncationRoundsValid(value: unknown): boolean {
  return integerInRange(value, antiTruncationRoundsMax)
}

// antiTruncationBlockRetriesValid 判断内容拦截后最多再换几种写法可以保存：0 到 3 的整数；旧版服务端不返回这一项时不校验
export function antiTruncationBlockRetriesValid(value: unknown): boolean {
  return integerInRange(value, antiTruncationBlockRetriesMax)
}

// antiTruncationTailCheckDefault 与服务端 ANTI_TRUNCATION_TAIL_CHECK 的默认值一致：代码块与自定义标签都核对
export const antiTruncationTailCheckDefault = 'fence,tag'

// tailCheckClasses 为结尾核对可选的类别，按服务端规范写法的顺序
const tailCheckClasses = ['fence', 'tag']

// normalizeAntiTruncationTailCheck 按服务端的规则规范结尾核对的写法（config.NormalizeAntiTruncationTailCheck）：不分大小写，各项去空白、去重、
// 顺序不限，空项跳过，返回 off、fence、tag 或 fence,tag；空值、不认识的名称、off 与类别同时出现、只有空项时为 null（不能保存）
export function normalizeAntiTruncationTailCheck(value: string): string | null {
  const items = value
    .toLowerCase()
    .split(',')
    .map((item) => item.trim())
    .filter((item) => item !== '')
  if (items.length === 0) return null
  const off = items.includes('off')
  const classes = tailCheckClasses.filter((name) => items.includes(name))
  if (items.some((item) => item !== 'off' && !tailCheckClasses.includes(item))) return null
  if (off) return classes.length === 0 ? 'off' : null
  return classes.join(',')
}

// antiTruncationTailCheckValid 判断结尾核对的写法可以保存（见 normalizeAntiTruncationTailCheck）；旧版服务端不返回这一项（undefined）时不校验
export function antiTruncationTailCheckValid(value: unknown): boolean {
  if (value === undefined) return true
  return typeof value === 'string' && normalizeAntiTruncationTailCheck(value) !== null
}

// AntiTruncationFormFields 为设置页“抗截断（long- / full-）”分组的 7 项
export interface AntiTruncationFormFields {
  anti_truncation_enabled: boolean
  anti_truncation_max_rounds: number
  anti_truncation_nonstream_failure: AntiTruncationFailure
  anti_truncation_block_retries: number
  anti_truncation_block_switch: boolean
  anti_truncation_tail_check: string
  full_output_wrap: boolean
}

// antiTruncationFormFields 返回设置页读入服务配置时这 7 项的取值：服务端返回的值照搬；旧版服务端不返回时按服务端的默认值
// （开启、5 轮、partial、换写法 3 种、拦截不换号、结尾核对 fence,tag、包裹）显示（保存时旧版服务端忽略这几个字段，新版服务端总是返回，
// 不会把默认值写回去）
export function antiTruncationFormFields(
  config: Pick<
    ServiceConfig,
    | 'anti_truncation_enabled'
    | 'anti_truncation_max_rounds'
    | 'anti_truncation_nonstream_failure'
    | 'anti_truncation_block_retries'
    | 'anti_truncation_block_switch'
    | 'anti_truncation_tail_check'
    | 'full_output_wrap'
  >,
): AntiTruncationFormFields {
  return {
    anti_truncation_enabled: config.anti_truncation_enabled ?? true,
    anti_truncation_max_rounds: config.anti_truncation_max_rounds ?? antiTruncationRoundsDefault,
    anti_truncation_nonstream_failure: config.anti_truncation_nonstream_failure ?? 'partial',
    anti_truncation_block_retries:
      config.anti_truncation_block_retries ?? antiTruncationBlockRetriesDefault,
    anti_truncation_block_switch: config.anti_truncation_block_switch ?? false,
    anti_truncation_tail_check: config.anti_truncation_tail_check ?? antiTruncationTailCheckDefault,
    full_output_wrap: config.full_output_wrap ?? true,
  }
}

// ParsedRecovery 为 recovery 字段（<结果>:<触发码,…>[;标志,…]）拆开的结果
export interface ParsedRecovery {
  result: string
  triggers: string[]
  flags: string[]
}

// parseRecovery 拆开 recovery 字段；没有或写法认不出（没有冒号、结果为空）时为 null
export function parseRecovery(value: string | undefined): ParsedRecovery | null {
  if (value === undefined || value === '') return null
  const colon = value.indexOf(':')
  if (colon <= 0) return null
  const result = value.slice(0, colon)
  const rest = value.slice(colon + 1)
  const semicolon = rest.indexOf(';')
  const triggerText = semicolon < 0 ? rest : rest.slice(0, semicolon)
  const flagText = semicolon < 0 ? '' : rest.slice(semicolon + 1)
  const split = (text: string): string[] => text.split(',').filter((item) => item !== '')
  return { result, triggers: split(triggerText), flags: split(flagText) }
}

// InterruptSegment 为中断记录的一段（<序号>.<阶段>=<原因>[,标志…]）：stage 为 f 第一轮、g 被放弃的重新生成、r 救援轮、e 延长轮
export interface InterruptSegment {
  stage: string
  cause: string
  flags: string[]
}

// parseInterrupts 拆开中断记录（各段用 ; 连接；超过 1 KB 时服务端以 ;… 结尾，省略的段不计）；写法认不出的段跳过
export function parseInterrupts(value: string | undefined): InterruptSegment[] {
  if (value === undefined || value === '') return []
  const segments: InterruptSegment[] = []
  for (const item of value.split(';')) {
    const match = /^\d+\.([a-z])=([^,]+)(?:,(.*))?$/.exec(item)
    if (match === null) continue
    const flags = match[3] === undefined || match[3] === '' ? [] : match[3].split(',')
    segments.push({ stage: match[1]!, cause: match[2]!, flags })
  }
  return segments
}

// normalEndings 与服务端中断记录的 normalEndings 一致：不算中断的结束原因
const normalEndings = new Set(['stop', 'max_tokens', 'continuation', 'stop_sequence', 'canceled'])

// SegmentVerdict 为一段算不算中断：yes 一定算；empty 为以 stop、max_tokens 结束而序列化里看不到任何内容（见 segmentVerdict）；no 不算
export type SegmentVerdict = 'yes' | 'empty' | 'no'

// segmentVerdict 按服务端 interruptSegment.interrupted 的口径判断一段：不是正常结束、最后一个带内容的帧形态异常（shape）或调用了没有声明的
// 函数（ghost）时一定算中断；以 stop、max_tokens 结束却没有正文、函数调用与代码执行时为 empty。与服务端有一处已知差异：服务端把媒体输出也算
// 内容（只输出了图片的成功回复不算中断），序列化写法里却没有媒体标志，前端分不出“空回复、只有思考”与“只输出了媒体”，由 interruptedSegments
// 按位置判断
export function segmentVerdict(segment: InterruptSegment): SegmentVerdict {
  if (!normalEndings.has(segment.cause)) return 'yes'
  if (segment.flags.includes('shape') || segment.flags.includes('ghost')) return 'yes'
  const content = segment.flags.some(
    (flag) => (flag.startsWith('v') && flag !== 'v0') || flag.startsWith('fc:') || flag === 'code',
  )
  return !content && (segment.cause === 'stop' || segment.cause === 'max_tokens') ? 'empty' : 'no'
}

// interruptedSegments 返回算作中断的段。empty 的段后面还有生成时算中断（空回复、只有思考会被重新生成或重发；只输出媒体的成功回复之后
// 不会再有生成）；是最后一段时可能只是只输出了媒体，只在没有别的段算中断时才算（服务端只在至少有一段中断时才写这一列，这时只能是它）。
// 所以以只有思考结束的最后一段在前面另有中断时不计入（结果标签里的“只有思考”照样说明）。truncated 为记录超过 1 KB、以 ;… 结尾（解析出的
// 最后一段后面还有生成）
export function interruptedSegments(
  segments: InterruptSegment[],
  truncated: boolean,
): InterruptSegment[] {
  const verdicts = segments.map(segmentVerdict)
  const last = truncated ? -1 : segments.length - 1
  const counted = segments.filter(
    (_, index) => verdicts[index] === 'yes' || (verdicts[index] === 'empty' && index !== last),
  )
  if (counted.length === 0 && last >= 0 && verdicts[last] === 'empty') return [segments[last]!]
  return counted
}

// TruncationCause 为标签里列出的一个原因：key 为翻译键（没有翻译、按原码显示时为 undefined），code 为原码，count 为出现次数
export interface TruncationCause {
  key?: TranslationKey
  code: string
  count: number
}

// TruncationTone 为标签的配色：ok 救回或续写成功，warn 没写完、中断与结尾形态，bad 返回了错误，info 只是说明
export type TruncationTone = 'ok' | 'warn' | 'bad' | 'info'

// TruncationTag 为请求卡片的一个标签：key 为标签文字的翻译键（占位符取自 values，{causes} 由 causes 拼出），help 为悬停说明的翻译键；
// translated 为要按当前语言翻译的占位符（每项是一组翻译键，翻译后用分隔符连接，例如自动工具标签的 {tools} 与悬停说明的 {used}）
export interface TruncationTag {
  key: TranslationKey
  tone: TruncationTone
  values: Record<string, string | number>
  causes?: TruncationCause[]
  translated?: Record<string, TranslationKey[]>
  help?: TranslationKey
}

// triggerKeys 为 recovery 触发码的显示名（tail_fence、tail_tag 为结尾核对，ANTI_TRUNCATION_TAIL_CHECK，docs/anti-truncation.md 3.5.5）；
// 没有列出的（other、unspecified、malformed_response、4xx、too_many_tool_calls、missing_thought_signature、上游拦截原因名 safety、prompt_safety 等
// 与以后新增的）按原码显示
const triggerKeys: Partial<Record<string, TranslationKey>> = {
  interrupted: 'logs.truncCauseInterrupted',
  stall: 'logs.truncCauseStall',
  idle: 'logs.truncCauseIdle',
  quiet: 'logs.truncCauseQuiet',
  timeout: 'logs.truncCauseTimeout',
  deadline: 'logs.truncCauseDeadline',
  switch: 'logs.truncCauseSwitch',
  malformed: 'logs.truncCauseMalformed',
  thought_only: 'logs.truncCauseThoughtOnly',
  marker: 'logs.truncCauseMarker',
  more: 'logs.truncCauseMore',
  extend: 'logs.truncCauseExtend',
  policy_frame: 'logs.truncCausePolicyFrame',
  tail_fence: 'logs.truncCauseTailFence',
  tail_tag: 'logs.truncCauseTailTag',
}

// countCauses 按首次出现的顺序合并相同的码并计数；withKeys 为按 triggerKeys 翻译（中断记录的原因按原码显示）
function countCauses(codes: string[], withKeys: boolean): TruncationCause[] {
  const causes: TruncationCause[] = []
  for (const code of codes) {
    const existing = causes.find((cause) => cause.code === code)
    if (existing !== undefined) {
      existing.count += 1
      continue
    }
    const key = withKeys ? triggerKeys[code] : undefined
    causes.push(key === undefined ? { code, count: 1 } : { key, code, count: 1 })
  }
  return causes
}

// lengthFinishReasons 为救不回时“按 length 返回”的结束原因写法：内部名 max_tokens、OpenAI 的 length、Responses 的 max_output_tokens
const lengthFinishReasons = new Set(['max_tokens', 'length', 'max_output_tokens'])

// resultTag 返回 recovery 结果的标签：已续写 N 轮（N 为合并进回复的轮数减 1）、未救回按 length 返回、未救回按配置返回错误、救援轮结束原因读不出；
// 换号另有标签，原因里不重复列出（只有换号这一个触发码时照列）。
// 未救回（partial）而前面的轮次已交出函数调用时，生成服务把结束改为 stop、去掉 provider_finish_reason（aistudio/trailing.go 的
// finishAfterCall），recovery 照样记 partial：finishReason 有值、又不是 length 一类时显示“未救回（已交出函数调用，按 stop 结束）”；
// finishReason 缺字段（旧记录）时照旧显示“按 length 返回”
function resultTag(
  recovery: ParsedRecovery,
  rounds: number | undefined,
  raw: string,
  finishReason: string | undefined,
): TruncationTag {
  const listed = recovery.triggers.filter((trigger) => trigger !== 'switch')
  const causes = countCauses(listed.length > 0 ? listed : recovery.triggers, true)
  const values = { value: raw, rounds: rounds ?? 1 }
  switch (recovery.result) {
    case 'recovered':
    case 'extended':
      if (rounds !== undefined && rounds > 1) {
        return {
          key: 'logs.truncContinued',
          tone: 'ok',
          values: { ...values, count: rounds - 1 },
          causes,
          help: 'logs.truncContinuedHelp',
        }
      }
      return {
        key: 'logs.truncRecovered',
        tone: 'ok',
        values,
        causes,
        help: 'logs.truncRecoveryHelp',
      }
    case 'partial':
      if (
        finishReason !== undefined &&
        finishReason !== '' &&
        !lengthFinishReasons.has(finishReason)
      ) {
        return {
          key: 'logs.truncPartialAfterCall',
          tone: 'warn',
          values,
          causes,
          help: 'logs.truncPartialAfterCallHelp',
        }
      }
      return {
        key: 'logs.truncPartial',
        tone: 'warn',
        values,
        causes,
        help: 'logs.truncPartialHelp',
      }
    case 'failed':
      return { key: 'logs.truncFailed', tone: 'bad', values, causes, help: 'logs.truncFailedHelp' }
    case 'blocked':
      return {
        key: 'logs.truncBlocked',
        tone: 'warn',
        values,
        causes,
        help: 'logs.truncBlockedHelp',
      }
  }
  return { key: 'logs.truncRecoveryRaw', tone: 'info', values, help: 'logs.truncRecoveryHelp' }
}

// tailKeys 为结尾形态的标签；end（以句末符号、右括号、右引号等结尾）与没有正文时不显示
const tailKeys: Partial<Record<string, TranslationKey>> = {
  open: 'logs.truncTailOpen',
  fence: 'logs.truncTailFence',
  tag: 'logs.truncTailTag',
}

type TruncationFields = Pick<
  RequestLog,
  'rounds' | 'recovery' | 'tail' | 'req_flags' | 'interrupts' | 'finish_reason'
>

// autoToolNames 为自动打开内置工具的请求标志后缀与工具显示名，按服务端打开工具的固定顺序（google_search、url_context、code_execution）
const autoToolNames: readonly (readonly [string, TranslationKey])[] = [
  ['search', 'logs.autoToolSearch'],
  ['url', 'logs.autoToolURL'],
  ['code', 'logs.autoToolCode'],
]

// autoToolList 返回带 <prefix>_<工具> 标志的工具显示名（按固定顺序）
function autoToolList(flags: Set<string>, prefix: string): TranslationKey[] {
  return autoToolNames.filter(([suffix]) => flags.has(`${prefix}_${suffix}`)).map(([, key]) => key)
}

// askSearchSuppressed 判断“要求联网但没开工具”是否因自动打开内置工具而不显示（ask_search、no_tools 仍描述客户端的请求），与日志“提示里要求联网搜索，
// 但请求没有开启搜索工具”那一行和 diag_truncation.sh 同一口径（docs/auto-tools.md 4.6）：提前打开过任何工具（auto_search、auto_url、auto_code：
// 发出去的请求已带工具，日志不写）或兜底打开过搜索（regen_search）时不显示；只兜底打开了读网页或代码执行（regen_url、regen_code：第一次发送没带工具），
// 或只有 auto_used、auto_off、want_* 时照常显示
function askSearchSuppressed(flags: Set<string>): boolean {
  return ['auto_search', 'auto_url', 'auto_code', 'regen_search'].some((flag) => flags.has(flag))
}

// autoToolTags 返回自动打开内置工具的标签（docs/auto-tools.md 7.4）：已自动打开（auto_*，悬停说明按 auto_used 写用没用上）、重新生成时打开
// （regen_*，每个即多发了一次）、模型想调（want_*，没打开）、自动工具已停用（auto_off）；没有这些标志（旧记录、AUTO_BUILTIN_TOOLS=off）时为空
function autoToolTags(flags: Set<string>): TruncationTag[] {
  const tags: TruncationTag[] = []
  const early = autoToolList(flags, 'auto')
  if (early.length > 0) {
    tags.push({
      key: 'logs.autoToolsEarly',
      tone: 'info',
      values: {},
      translated: {
        tools: early,
        used: [flags.has('auto_used') ? 'logs.autoToolsUsed' : 'logs.autoToolsUnused'],
      },
      help: 'logs.autoToolsEarlyHelp',
    })
  }
  const regen = autoToolList(flags, 'regen')
  if (regen.length > 0) {
    tags.push({
      key: 'logs.autoToolsRegen',
      tone: 'info',
      values: {},
      translated: { tools: regen },
      help: 'logs.autoToolsRegenHelp',
    })
  }
  const wanted = autoToolList(flags, 'want')
  if (wanted.length > 0) {
    tags.push({
      key: 'logs.autoToolsWanted',
      tone: 'warn',
      values: {},
      translated: { tools: wanted },
      help: 'logs.autoToolsWantedHelp',
    })
  }
  if (flags.has('auto_off')) {
    tags.push({ key: 'logs.autoToolsOff', tone: 'warn', values: {}, help: 'logs.autoToolsOffHelp' })
  }
  return tags
}

// requestTruncationTags 返回请求卡片“结束原因”旁的抗截断标签（按结果、换号、换号未成功、拦截后换写法、略过一段、退回上一句与拦截后换号、工具包裹、官网续写中断、断流后重发、核对没问成、工具说明、
// 自动打开内置工具、联网识别、中断、结尾形态的顺序）。
// 没有任何抗截断字段（旧记录、旧版服务端、不是生成请求）时为空
export function requestTruncationTags(request: TruncationFields): TruncationTag[] {
  const tags: TruncationTag[] = []
  const recovery = parseRecovery(request.recovery)
  const flags = new Set((request.req_flags ?? '').split(',').filter((flag) => flag !== ''))
  const segments = parseInterrupts(request.interrupts)
  if (recovery !== null) {
    tags.push(resultTag(recovery, request.rounds, request.recovery ?? '', request.finish_reason))
  }
  // 触发码 switch 在交出续写状态（准备换号）时就记下，换号没成功时也留着：结果为 partial、failed 而最后一个触发码是 switch 时，最后一次换号
  // 没有换成（没有可换的账号、登录失效或额度的换号上限或每请求账号上限用完、过载刹车等，服务端按救不回结束；救援轮数用完、每请求
  // 2 次换号用完时服务端不记 switch，不会走到这里），“换号 N 次”只算换成的
  const lastSwitchFailed =
    recovery !== null &&
    (recovery.result === 'partial' || recovery.result === 'failed') &&
    recovery.triggers.at(-1) === 'switch'
  const switchTriggers = recovery?.triggers.filter((trigger) => trigger === 'switch').length ?? 0
  const switches = lastSwitchFailed ? switchTriggers - 1 : switchTriggers
  if (switches > 0) {
    tags.push({
      key: 'logs.truncSwitches',
      tone: 'info',
      values: { count: switches },
      help: 'logs.truncSwitchesHelp',
    })
  }
  if (lastSwitchFailed) {
    tags.push({
      key: 'logs.truncSwitchFailed',
      tone: 'warn',
      values: {},
      help: 'logs.truncSwitchFailedHelp',
    })
  }
  // 上游内容拦截救援阶梯（docs/anti-truncation.md 3.14.6）：block_rewrite 为发过换写法的一级（第 2–4 级），block_skip 为发过“略过这一段”（第 4 级，
  // 回复里少了一段）；只记真发出的级，被护栏拦下时不记
  if (recovery?.flags.includes('block_rewrite')) {
    tags.push({
      key: 'logs.truncBlockRewrite',
      tone: 'info',
      values: {},
      help: 'logs.truncBlockRewriteHelp',
    })
  }
  if (recovery?.flags.includes('block_skip')) {
    tags.push({
      key: 'logs.truncBlockSkip',
      tone: 'warn',
      values: {},
      help: 'logs.truncBlockSkipHelp',
    })
  }
  // rollback 为阶梯期间被拦那一轮还没交出的残句丢掉过、从上一个完整句子接着写（docs/anti-truncation.md 3.9.1，尾部扣住）
  if (recovery?.flags.includes('rollback')) {
    tags.push({
      key: 'logs.truncRollback',
      tone: 'info',
      values: {},
      help: 'logs.truncRollbackHelp',
    })
  }
  // block_switch 为阶梯第 4 级改在新账号上发（ANTI_TRUNCATION_BLOCK_SWITCH，docs/anti-truncation.md 3.12、3.14.6）；换号次数照样按触发码 switch 数
  if (recovery?.flags.includes('block_switch')) {
    tags.push({
      key: 'logs.truncBlockSwitch',
      tone: 'info',
      values: {},
      help: 'logs.truncBlockSwitchHelp',
    })
  }
  if (recovery?.flags.includes('wrap_degraded')) {
    tags.push({
      key: 'logs.truncWrapDegraded',
      tone: 'warn',
      values: {},
      help: recovery.flags.includes('one_chunk')
        ? 'logs.truncWrapDegradedOneChunkHelp'
        : 'logs.truncWrapDegradedHelp',
    })
  } else if (flags.has('wrap')) {
    tags.push({ key: 'logs.truncWrap', tone: 'info', values: {}, help: 'logs.truncWrapHelp' })
  }
  // official_break 在官网续写中途断开、要发救援轮时就记下：结构化输出、之前已交出函数调用或媒体输出、救援轮数为 0 或用完、不能换号的 429/401
  // 等情形同样带着它，但并没有改用模拟续写。确实发过救援轮（结果为救回或只延长，或中断记录里有救援轮）时才写“改用模拟续写”
  if (recovery?.flags.includes('official_break')) {
    const simulated =
      recovery.result === 'recovered' ||
      recovery.result === 'extended' ||
      segments.some((segment) => segment.stage === 'r')
    tags.push(
      simulated
        ? {
            key: 'logs.truncOfficialBreak',
            tone: 'info',
            values: {},
            help: 'logs.truncOfficialBreakHelp',
          }
        : {
            key: 'logs.truncOfficialBreakOnly',
            tone: 'warn',
            values: {},
            help: 'logs.truncOfficialBreakOnlyHelp',
          },
    )
  }
  // token_lost 为官网续写的一段写到上限却没有续写凭证、改用了模拟续写（docs/anti-truncation.md 3.11.2）：真的改用时才记，与 official_break 不会同时出现
  if (recovery?.flags.includes('token_lost')) {
    tags.push({
      key: 'logs.truncTokenLost',
      tone: 'info',
      values: {},
      help: 'logs.truncTokenLostHelp',
    })
  }
  // break_retry 为救援轮因断流、上游静默等没写出正文、同一轮原样再发过（docs/anti-truncation.md 3.4 的“无进展”）
  if (recovery?.flags.includes('break_retry')) {
    tags.push({
      key: 'logs.truncBreakRetry',
      tone: 'info',
      values: {},
      help: 'logs.truncBreakRetryHelp',
    })
  }
  // check_failed 为标记核对被上游拦截、断流或出错而没问成，或被护栏拦下、没有发出，按核对前的 stop 结束（能力码 91 的模型，docs/anti-truncation.md
  // 3.5.3）；没问成而按没写完结束的不带它（结果标签已写明）
  if (recovery?.flags.includes('check_failed')) {
    tags.push({
      key: 'logs.truncCheckFailed',
      tone: 'info',
      values: {},
      help: 'logs.truncCheckFailedHelp',
    })
  }
  if (
    recovery?.flags.includes('hint') ||
    segments.some((segment) => segment.flags.includes('hint'))
  ) {
    tags.push({ key: 'logs.truncHint', tone: 'info', values: {}, help: 'logs.truncHintHelp' })
  }
  tags.push(...autoToolTags(flags))
  // 要求联网但没开工具：只在抗截断范围内（带 long-、full-）或请求有中断时显示，免得普通请求里“实时”“检索”之类的词都挂一个标签；
  // 网关已提前打开过内置工具或兜底打开过搜索时不显示（askSearchSuppressed）
  if (
    flags.has('no_tools') &&
    flags.has('ask_search') &&
    !askSearchSuppressed(flags) &&
    (flags.has('long') || flags.has('full') || segments.length > 0)
  ) {
    tags.push({
      key: 'logs.truncAskSearch',
      tone: 'info',
      values: {},
      help: 'logs.truncAskSearchHelp',
    })
  }
  const interrupted = interruptedSegments(segments, (request.interrupts ?? '').endsWith(';…'))
  if (interrupted.length > 0) {
    const sameCause = recovery?.flags.includes('same_cause') ?? false
    tags.push({
      key: sameCause ? 'logs.truncInterruptsSameCause' : 'logs.truncInterrupts',
      tone: 'warn',
      values: { count: interrupted.length, value: request.interrupts ?? '' },
      causes: countCauses(
        interrupted.map((segment) => segment.cause),
        false,
      ),
      help: 'logs.truncInterruptsHelp',
    })
  }
  const tail = request.tail === undefined ? undefined : tailKeys[request.tail]
  if (tail !== undefined) {
    tags.push({ key: tail, tone: 'warn', values: {}, help: 'logs.truncTailHelp' })
  }
  return tags
}

type Translate = (key: TranslationKey, values: Record<string, string | number>) => string

// translatedValues 返回标签里要按当前语言翻译的占位符（translated 的每一项翻译后用分隔符连接）
function translatedValues(
  tag: TruncationTag,
  translate: Translate,
  separator: string,
): Record<string, string> {
  return Object.fromEntries(
    Object.entries(tag.translated ?? {}).map(([name, keys]) => [
      name,
      keys.map((key) => translate(key, {})).join(separator),
    ]),
  )
}

// truncationTagText 返回标签文字：translate 为当前语言的 tf；causes 拼成“断流、核对 ×2”（英文用逗号），extend 不写次数（已续写 N 轮已经说明）；
// translated 的占位符（如自动工具的 {tools}）翻译后同样用分隔符连接
export function truncationTagText(
  tag: TruncationTag,
  translate: Translate,
  separator: string,
): string {
  const causes = (tag.causes ?? [])
    .map((cause) => {
      const name = cause.key === undefined ? cause.code : translate(cause.key, {})
      return cause.count > 1 && cause.code !== 'extend' ? `${name} ×${cause.count}` : name
    })
    .join(separator)
  return translate(tag.key, {
    ...tag.values,
    ...translatedValues(tag, translate, separator),
    causes,
  })
}

// truncationTagHelp 返回标签的悬停说明（没有说明时为空串）：占位符取自 values 与按当前语言翻译的 translated（如自动工具的 {used}）
export function truncationTagHelp(
  tag: TruncationTag,
  translate: Translate,
  separator: string,
): string {
  if (tag.help === undefined) return ''
  return translate(tag.help, { ...tag.values, ...translatedValues(tag, translate, separator) })
}
