import type { TranslationKey } from '@/i18n'
import type { AntiTruncationFailure, RequestLog, ServiceConfig } from '@/types'

// 抗截断（long- 流式、full- 一次性完整输出，docs/anti-truncation.md）在管理页的显示规则，设置页与请求卡片共用：
//   - 设置页“每个请求最多救援轮数”的取值范围（与服务端 ANTI_TRUNCATION_MAX_ROUNDS 的校验一致：0 到 8 的整数）；
//   - 请求卡片“结束原因”旁的标签：只按 request.finished 已有的抗截断字段（rounds、recovery、tail、req_flags、interrupts，
//     未救回时另看 finish_reason）显示，
//     这些字段只在生成请求上写、零值不写，旧版服务端与旧记录没有它们时不显示任何标签。标签文字在 i18n.ts（logs.trunc*，中英两份）

// antiTruncationRoundsMax、antiTruncationRoundsDefault 与服务端 ANTI_TRUNCATION_MAX_ROUNDS 的上限、默认值一致
export const antiTruncationRoundsMax = 8
export const antiTruncationRoundsDefault = 5

// antiTruncationRoundsValid 判断每个请求最多救援轮数可以保存：0 到 8 的整数；旧版服务端不返回这一项时不校验
export function antiTruncationRoundsValid(value: unknown): boolean {
  if (value === undefined) return true
  return (
    typeof value === 'number' &&
    Number.isInteger(value) &&
    value >= 0 &&
    value <= antiTruncationRoundsMax
  )
}

// AntiTruncationFormFields 为设置页“抗截断（long- / full-）”分组的 4 项
export interface AntiTruncationFormFields {
  anti_truncation_enabled: boolean
  anti_truncation_max_rounds: number
  anti_truncation_nonstream_failure: AntiTruncationFailure
  full_output_wrap: boolean
}

// antiTruncationFormFields 返回设置页读入服务配置时这 4 项的取值：服务端返回的值照搬；旧版服务端不返回时按服务端的默认值
// （开启、5 轮、partial、包裹）显示（保存时旧版服务端忽略这几个字段，新版服务端总是返回，不会把默认值写回去）
export function antiTruncationFormFields(
  config: Pick<
    ServiceConfig,
    | 'anti_truncation_enabled'
    | 'anti_truncation_max_rounds'
    | 'anti_truncation_nonstream_failure'
    | 'full_output_wrap'
  >,
): AntiTruncationFormFields {
  return {
    anti_truncation_enabled: config.anti_truncation_enabled ?? true,
    anti_truncation_max_rounds: config.anti_truncation_max_rounds ?? antiTruncationRoundsDefault,
    anti_truncation_nonstream_failure: config.anti_truncation_nonstream_failure ?? 'partial',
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

// TruncationTag 为请求卡片的一个标签：key 为标签文字的翻译键（占位符取自 values，{causes} 由 causes 拼出），help 为悬停说明的翻译键
export interface TruncationTag {
  key: TranslationKey
  tone: TruncationTone
  values: Record<string, string | number>
  causes?: TruncationCause[]
  help?: TranslationKey
}

// triggerKeys 为 recovery 触发码的显示名；没有列出的（other、unspecified、malformed_response、4xx、too_many_tool_calls、
// missing_thought_signature 与以后新增的）按原码显示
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

// resultTag 返回 recovery 结果的标签：已续写 N 轮（N 为合并进回复的轮数减 1）、未救回按 length 返回、未救回按配置返回错误、救援轮被拦截；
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

// requestTruncationTags 返回请求卡片“结束原因”旁的抗截断标签（按结果、换号、换号未成功、工具包裹、官网续写中断、工具说明、联网识别、中断、
// 结尾形态的顺序）。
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
  if (
    recovery?.flags.includes('hint') ||
    segments.some((segment) => segment.flags.includes('hint'))
  ) {
    tags.push({ key: 'logs.truncHint', tone: 'info', values: {}, help: 'logs.truncHintHelp' })
  }
  // 要求联网但没开工具：只在抗截断范围内（带 long-、full-）或请求有中断时显示，免得普通请求里“实时”“检索”之类的词都挂一个标签
  if (
    flags.has('no_tools') &&
    flags.has('ask_search') &&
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

// truncationTagText 返回标签文字：translate 为当前语言的 tf；causes 拼成“断流、核对 ×2”（英文用逗号），extend 不写次数（已续写 N 轮已经说明）
export function truncationTagText(
  tag: TruncationTag,
  translate: (key: TranslationKey, values: Record<string, string | number>) => string,
  separator: string,
): string {
  const causes = (tag.causes ?? [])
    .map((cause) => {
      const name = cause.key === undefined ? cause.code : translate(cause.key, {})
      return cause.count > 1 && cause.code !== 'extend' ? `${name} ×${cause.count}` : name
    })
    .join(separator)
  return translate(tag.key, { ...tag.values, causes })
}
