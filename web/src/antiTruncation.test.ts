import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { describe, test } from 'node:test'
import type { TranslationKey } from '@/i18n'
import {
  antiTruncationBlockRetriesDefault,
  antiTruncationBlockRetriesMax,
  antiTruncationBlockRetriesValid,
  antiTruncationFormFields,
  antiTruncationRoundsDefault,
  antiTruncationRoundsMax,
  antiTruncationRoundsValid,
  antiTruncationTailCheckDefault,
  antiTruncationTailCheckValid,
  interruptedSegments,
  normalizeAntiTruncationTailCheck,
  parseInterrupts,
  parseRecovery,
  requestTruncationTags,
  segmentVerdict,
  truncationTagText,
  type TruncationTag,
} from './antiTruncation.ts'

// 抗截断在管理页的显示规则（npm test）：设置页“每个请求最多救援轮数”的取值范围（与服务端 ANTI_TRUNCATION_MAX_ROUNDS 一致：0 到 8 的整数）与
// “内容拦截后最多再换几种写法”的取值范围（与服务端 ANTI_TRUNCATION_BLOCK_RETRIES 一致：0 到 3 的整数）、“写完了但结尾没闭合时核对一轮”的写法
// （与服务端 ANTI_TRUNCATION_TAIL_CHECK 一致：off，或 fence、tag 中的一个或两个）；
// 请求卡片“结束原因”旁的标签只按 request.finished 已有的字段显示、旧记录不显示；标签与设置项的文字中英两份都有（读 i18n.ts 原文核对，
// i18n.ts 引用 vue 与路径别名，不能在 node 里直接导入）

type Dictionary = Map<string, string>

// readDictionaries 从 i18n.ts 原文读出中文（zhCN）与英文（en）两份文字
function readDictionaries(): { zh: Dictionary; en: Dictionary } {
  const source = readFileSync(new URL('./i18n.ts', import.meta.url), 'utf8')
  const zhStart = source.indexOf('const zhCN = {')
  const zhEnd = source.indexOf('\n} as const', zhStart)
  const enStart = source.indexOf('const en: Record<TranslationKey, string> = {')
  const enEnd = source.indexOf('\n}\n', enStart)
  assert.ok(zhStart >= 0 && zhEnd > zhStart && enStart > zhEnd && enEnd > enStart)
  const parse = (text: string): Dictionary => {
    const entries: Dictionary = new Map()
    const pattern = /^ {2}'([\w.]+)':\s*(?:'((?:[^'\\\n]|\\.)*)'|"((?:[^"\\\n]|\\.)*)")/gm
    for (const match of text.matchAll(pattern)) {
      entries.set(match[1]!, (match[2] ?? match[3] ?? '').replace(/\\(.)/g, '$1'))
    }
    return entries
  }
  return { zh: parse(source.slice(zhStart, zhEnd)), en: parse(source.slice(enStart, enEnd)) }
}

const dictionaries = readDictionaries()

// translator 返回按一份文字翻译并替换 {name} 占位符的函数（与 useI18n 的 tf 相同）
function translator(dictionary: Dictionary) {
  return (key: TranslationKey, values: Record<string, string | number>): string => {
    const text = dictionary.get(key)
    assert.ok(text !== undefined, `缺少文字 ${key}`)
    return text.replace(/\{(\w+)\}/g, (match: string, name: string) => {
      const value = values[name]
      return value === undefined ? match : String(value)
    })
  }
}

const zh = translator(dictionaries.zh)
const en = translator(dictionaries.en)

// texts 返回一组标签的中英文字
function texts(tags: TruncationTag[]): { zh: string[]; en: string[] } {
  return {
    zh: tags.map((tag) => truncationTagText(tag, zh, '、')),
    en: tags.map((tag) => truncationTagText(tag, en, ', ')),
  }
}

const cjk = /[一-鿿]/

describe('antiTruncationRoundsValid', () => {
  test('0 到 8 的整数可以保存，默认 5', () => {
    for (let value = 0; value <= 8; value += 1) {
      assert.equal(antiTruncationRoundsValid(value), true, String(value))
    }
    assert.equal(antiTruncationRoundsMax, 8)
    assert.equal(antiTruncationRoundsDefault, 5)
  })
  test('超出范围、小数与非数字不能保存', () => {
    for (const value of [
      -1,
      9,
      100,
      1.5,
      Number.NaN,
      Number.POSITIVE_INFINITY,
      '5',
      '',
      null,
      true,
    ]) {
      assert.equal(antiTruncationRoundsValid(value), false, String(value))
    }
  })
  test('旧版服务端不返回时不校验', () => {
    assert.equal(antiTruncationRoundsValid(undefined), true)
  })
})

describe('antiTruncationBlockRetriesValid', () => {
  test('0 到 3 的整数可以保存，默认 3', () => {
    for (let value = 0; value <= 3; value += 1) {
      assert.equal(antiTruncationBlockRetriesValid(value), true, String(value))
    }
    assert.equal(antiTruncationBlockRetriesMax, 3)
    assert.equal(antiTruncationBlockRetriesDefault, 3)
  })
  test('超出范围、小数与非数字不能保存', () => {
    for (const value of [-1, 4, 8, 2.5, Number.NaN, '3', '', null, false]) {
      assert.equal(antiTruncationBlockRetriesValid(value), false, String(value))
    }
  })
  test('旧版服务端不返回时不校验', () => {
    assert.equal(antiTruncationBlockRetriesValid(undefined), true)
  })
})

describe('normalizeAntiTruncationTailCheck 与 antiTruncationTailCheckValid', () => {
  test('与服务端同一规则：不分大小写、去空白、去重、顺序不限、空项跳过，规范写法按 fence,tag 的顺序', () => {
    const cases: [string, string][] = [
      ['fence,tag', 'fence,tag'],
      ['TAG , fence', 'fence,tag'],
      ['fence,fence', 'fence'],
      [' tag ', 'tag'],
      ['fence,', 'fence'],
      ['off', 'off'],
      ['OFF', 'off'],
      ['off,off', 'off'],
    ]
    for (const [value, want] of cases) {
      assert.equal(normalizeAntiTruncationTailCheck(value), want, value)
      assert.equal(antiTruncationTailCheckValid(value), true, value)
    }
    assert.equal(antiTruncationTailCheckDefault, 'fence,tag')
  })
  test('空值、只有逗号、off 与类别同时出现、不认识的名称（open 的子类在试点之前也不认）不能保存', () => {
    for (const value of [
      '',
      '  ',
      ',',
      ' , ',
      'off,fence',
      'tag,off',
      'colon',
      'fence,colon',
      'fences',
      'true',
    ]) {
      assert.equal(normalizeAntiTruncationTailCheck(value), null, value)
      assert.equal(antiTruncationTailCheckValid(value), false, value)
    }
    for (const value of [null, 0, false, ['fence']]) {
      assert.equal(antiTruncationTailCheckValid(value), false, String(value))
    }
  })
  test('旧版服务端不返回时不校验', () => {
    assert.equal(antiTruncationTailCheckValid(undefined), true)
  })
})

describe('antiTruncationFormFields', () => {
  test('服务端返回的值照搬（关掉的开关、0 轮、error、0 种换写法、打开的拦截换号、关掉的结尾核对不能被默认值盖掉）', () => {
    assert.deepEqual(
      antiTruncationFormFields({
        anti_truncation_enabled: false,
        anti_truncation_max_rounds: 0,
        anti_truncation_nonstream_failure: 'error',
        anti_truncation_block_retries: 0,
        anti_truncation_block_switch: true,
        anti_truncation_tail_check: 'off',
        full_output_wrap: false,
      }),
      {
        anti_truncation_enabled: false,
        anti_truncation_max_rounds: 0,
        anti_truncation_nonstream_failure: 'error',
        anti_truncation_block_retries: 0,
        anti_truncation_block_switch: true,
        anti_truncation_tail_check: 'off',
        full_output_wrap: false,
      },
    )
    assert.equal(
      antiTruncationFormFields({ anti_truncation_tail_check: 'tag' }).anti_truncation_tail_check,
      'tag',
    )
  })
  test('旧版服务端缺字段时按服务端默认值：开启、5 轮、partial、换写法 3 种、拦截不换号、结尾核对 fence,tag、包裹', () => {
    assert.deepEqual(antiTruncationFormFields({}), {
      anti_truncation_enabled: true,
      anti_truncation_max_rounds: 5,
      anti_truncation_nonstream_failure: 'partial',
      anti_truncation_block_retries: 3,
      anti_truncation_block_switch: false,
      anti_truncation_tail_check: 'fence,tag',
      full_output_wrap: true,
    })
  })
})

describe('parseRecovery', () => {
  test('拆出结果、触发码与标志', () => {
    assert.deepEqual(parseRecovery('recovered:interrupted'), {
      result: 'recovered',
      triggers: ['interrupted'],
      flags: [],
    })
    assert.deepEqual(parseRecovery('partial:interrupted,interrupted;same_cause'), {
      result: 'partial',
      triggers: ['interrupted', 'interrupted'],
      flags: ['same_cause'],
    })
    assert.deepEqual(parseRecovery('recovered:more;wrap_degraded,one_chunk'), {
      result: 'recovered',
      triggers: ['more'],
      flags: ['wrap_degraded', 'one_chunk'],
    })
  })
  test('没有或认不出时为 null', () => {
    assert.equal(parseRecovery(undefined), null)
    assert.equal(parseRecovery(''), null)
    assert.equal(parseRecovery('recovered'), null)
    assert.equal(parseRecovery(':interrupted'), null)
  })
})

describe('parseInterrupts 与 segmentVerdict、interruptedSegments', () => {
  test('按服务端的写法拆段，省略号与认不出的段跳过', () => {
    const segments = parseInterrupts(
      '1.f=unexpected_tool_call,v0,t812;2.g=malformed_function_call,call:default_api.google_search,hint,v0,t640;3.r=trailer_5xx:500,d,v12,t0;…',
    )
    assert.deepEqual(
      segments.map((segment) => [segment.stage, segment.cause]),
      [
        ['f', 'unexpected_tool_call'],
        ['g', 'malformed_function_call'],
        ['r', 'trailer_5xx:500'],
      ],
    )
    assert.deepEqual(segments[1]!.flags, ['call:default_api.google_search', 'hint', 'v0', 't640'])
    assert.deepEqual(parseInterrupts(undefined), [])
    assert.deepEqual(parseInterrupts('bad;2.x'), [])
  })
  test('按服务端的口径判断每一段：一定算、看不到内容（empty）、不算', () => {
    const judge = (text: string) => segmentVerdict(parseInterrupts(text)[0]!)
    assert.equal(judge('1.f=no_finish_frame,d,v2310,t0'), 'yes')
    assert.equal(judge('1.f=stop,d,v120,t0,shape'), 'yes', '帧形态异常')
    assert.equal(judge('1.r=stop,d,v0,t0,fc:lookup,ghost'), 'yes', '幽灵调用')
    assert.equal(judge('1.f=other,v0,t0'), 'yes')
    assert.equal(judge('1.f=stop,v0,t812'), 'empty', '只有思考')
    assert.equal(judge('1.f=max_tokens,v0,t65536'), 'empty', '只有思考写满')
    assert.equal(judge('1.f=stop,v0,t0'), 'empty', '空回复或只输出了媒体')
    assert.equal(judge('2.r=stop,d,v500,t0'), 'no')
    assert.equal(judge('2.e=max_tokens,d,v65536,t0'), 'no')
    assert.equal(judge('1.f=stop,v0,t0,fc:lookup'), 'no', '只有函数调用')
    assert.equal(judge('1.f=stop,v0,t0,code'), 'no', '只有代码执行')
    assert.equal(judge('1.f=stop_sequence,d,v10,t0'), 'no')
    assert.equal(judge('1.f=canceled,d,v10,t0'), 'no')
  })
  test('看不到内容的段：后面还有生成时算中断；是最后一段时只在没有别的中断时才算（可能只输出了媒体）', () => {
    const count = (text: string): string[] =>
      interruptedSegments(parseInterrupts(text), text.endsWith(';…')).map(
        (segment) => `${segment.stage}=${segment.cause}`,
      )
    // 只输出了图片、以 stop 结束的最后一段（服务端不算中断）
    assert.deepEqual(count('1.f=other,v0,t0;2.g=stop,v0,t0'), ['f=other'])
    assert.deepEqual(count('1.f=no_finish_frame,v0,t0;2.g=stop,v0,t500'), ['f=no_finish_frame'])
    // 空回复、只有思考被重新生成：后面还有生成，算中断
    assert.deepEqual(count('1.f=stop,v0,t0;2.g=stop,v0,t812;3.g=stop,v500,t0'), [
      'f=stop',
      'g=stop',
    ])
    // 记录里只有一段（或全都看不到内容）时，服务端写了这一列就说明最后一段是中断
    assert.deepEqual(count('1.f=stop,v0,t812'), ['f=stop'])
    assert.deepEqual(count('1.f=stop,v0,t0;2.g=stop,v0,t0'), ['f=stop'])
    // 超过 1 KB 以 ;… 结尾：解析出的最后一段后面还有生成
    assert.deepEqual(count('1.f=stop,v0,t0;2.g=stop,v0,t0;…'), ['f=stop', 'g=stop'])
  })
})

describe('requestTruncationTags', () => {
  test('旧记录、旧版服务端没有抗截断字段时不显示标签', () => {
    assert.deepEqual(requestTruncationTags({}), [])
    assert.deepEqual(requestTruncationTags({ rounds: 2 }), [])
    assert.deepEqual(requestTruncationTags({ tail: 'end' }), [])
  })
  test('普通请求没有救援与中断时不显示标签（只有请求标志）', () => {
    assert.deepEqual(requestTruncationTags({ req_flags: 'no_tools', tail: 'end' }), [])
    assert.deepEqual(requestTruncationTags({ req_flags: 'no_tools,ask_search' }), [])
  })
  test('已续写 N 轮：N 为合并进回复的轮数减 1，原因按触发码', () => {
    const tags = requestTruncationTags({
      rounds: 2,
      recovery: 'recovered:interrupted',
      tail: 'end',
    })
    assert.deepEqual(texts(tags), {
      zh: ['已续写 1 轮（断流）'],
      en: ['Continued 1 round(s) (stream break)'],
    })
    assert.equal(tags[0]!.tone, 'ok')
    assert.deepEqual(
      texts(requestTruncationTags({ rounds: 4, recovery: 'recovered:interrupted,marker,quiet' })),
      {
        zh: ['已续写 3 轮（断流、核对、上游静默）'],
        en: ['Continued 3 round(s) (stream break, marker check, upstream silence)'],
      },
    )
    // 只有延长轮（写到单轮上限）：不重复写次数
    assert.deepEqual(
      texts(requestTruncationTags({ rounds: 3, recovery: 'extended:extend,extend' })),
      {
        zh: ['已续写 2 轮（写到单轮上限）'],
        en: ['Continued 2 round(s) (per-round limit)'],
      },
    )
    // 救回而没有合并多轮（交出前的重发等）时不写轮数
    assert.deepEqual(texts(requestTruncationTags({ recovery: 'recovered:thought_only' })), {
      zh: ['已救回（只有思考）'],
      en: ['Recovered (thinking only)'],
    })
  })
  test('未救回按 length 返回、按配置返回错误、救援轮结束原因读不出', () => {
    const partial = requestTruncationTags({
      rounds: 6,
      recovery: 'partial:interrupted,interrupted;same_cause',
    })
    assert.deepEqual(texts(partial), {
      zh: ['未救回，按 length 返回（断流 ×2）'],
      en: ['Not recovered, returned as length (stream break ×2)'],
    })
    assert.equal(partial[0]!.tone, 'warn')
    assert.deepEqual(texts(requestTruncationTags({ recovery: 'partial:policy_frame' })), {
      zh: ['未救回，按 length 返回（策略提示帧嫌疑）'],
      en: ['Not recovered, returned as length (suspected policy frame)'],
    })
    // 没有显示名的触发码按原码显示
    assert.deepEqual(texts(requestTruncationTags({ recovery: 'partial:too_many_tool_calls' })), {
      zh: ['未救回，按 length 返回（too_many_tool_calls）'],
      en: ['Not recovered, returned as length (too_many_tool_calls)'],
    })
    const failed = requestTruncationTags({ rounds: 2, recovery: 'failed:interrupted,timeout' })
    assert.deepEqual(texts(failed), {
      zh: ['未救回，按配置返回错误（断流、流尾 504）'],
      en: ['Not recovered, returned an error (stream break, trailing 504)'],
    })
    assert.equal(failed[0]!.tone, 'bad')
    assert.deepEqual(texts(requestTruncationTags({ rounds: 2, recovery: 'blocked:interrupted' })), {
      zh: ['救援轮结束原因读不出（断流）'],
      en: ['Rescue round finish reason unreadable (stream break)'],
    })
    // 上游拦截续写救不回：拦截原因名按原码显示
    assert.deepEqual(
      texts(requestTruncationTags({ rounds: 2, recovery: 'partial:safety,safety;same_cause' })),
      {
        zh: ['未救回，按 length 返回（safety ×2）'],
        en: ['Not recovered, returned as length (safety ×2)'],
      },
    )
  })
  test('未救回而前面的轮次已交出函数调用、按 stop 结束：显示“已交出函数调用，按 stop 结束”', () => {
    // 服务端 finishAfterCall 把结束改为 stop、去掉 provider_finish_reason，recovery 照样记 partial
    const afterCall = requestTruncationTags({
      rounds: 2,
      recovery: 'partial:interrupted,interrupted',
      finish_reason: 'stop',
    })
    assert.deepEqual(texts(afterCall), {
      zh: ['未救回（已交出函数调用，按 stop 结束）（断流 ×2）'],
      en: ['Not recovered (function call delivered, ended with stop) (stream break ×2)'],
    })
    assert.equal(afterCall[0]!.tone, 'warn')
    assert.equal(afterCall[0]!.help, 'logs.truncPartialAfterCallHelp')
    assert.deepEqual(
      texts(
        requestTruncationTags({
          recovery: 'partial:extend,interrupted;official_break',
          finish_reason: 'stop',
        }),
      ).zh[0],
      '未救回（已交出函数调用，按 stop 结束）（写到单轮上限、断流）',
    )
    // 结束原因为 length 一类或缺字段（旧记录）时照旧显示“按 length 返回”
    for (const finish of ['max_tokens', 'length', 'max_output_tokens', '', undefined]) {
      const tags = requestTruncationTags({
        rounds: 2,
        recovery: 'partial:interrupted',
        ...(finish === undefined ? {} : { finish_reason: finish }),
      })
      assert.equal(tags[0]!.key, 'logs.truncPartial', `finish_reason=${String(finish)}`)
    }
    // 只有 partial 看结束原因：救回、按配置返回错误、救援轮被拦截不受影响
    assert.equal(
      requestTruncationTags({
        rounds: 2,
        recovery: 'recovered:interrupted',
        finish_reason: 'stop',
      })[0]!.key,
      'logs.truncContinued',
    )
    assert.equal(
      requestTruncationTags({ recovery: 'blocked:interrupted', finish_reason: 'safety' })[0]!.key,
      'logs.truncBlocked',
    )
  })
  test('换号 N 次：另起一个标签，原因里不重复列出', () => {
    const tags = requestTruncationTags({
      rounds: 3,
      recovery: 'recovered:interrupted,switch,switch',
    })
    assert.deepEqual(texts(tags), {
      zh: ['已续写 2 轮（断流）', '换号 2 次'],
      en: ['Continued 2 round(s) (stream break)', 'Switched account 2 time(s)'],
    })
    // 只有换号这一个触发码时照列
    assert.deepEqual(texts(requestTruncationTags({ rounds: 2, recovery: 'recovered:switch' })).zh, [
      '已续写 1 轮（换号）',
      '换号 1 次',
    ])
    assert.deepEqual(
      texts(requestTruncationTags({ rounds: 2, recovery: 'recovered:interrupted,switch' })).zh,
      ['已续写 1 轮（断流）', '换号 1 次'],
    )
    // 换成之后在新账号上又以别的原因救不回：换号照样算
    assert.deepEqual(texts(requestTruncationTags({ recovery: 'partial:switch,switch,4xx' })).zh, [
      '未救回，按 length 返回（4xx）',
      '换号 2 次',
    ])
  })
  test('换号未成功：救不回而最后一个触发码是 switch 时，最后一次换号没换成，不算进换号次数', () => {
    const tags = requestTruncationTags({ recovery: 'partial:interrupted,switch' })
    assert.deepEqual(texts(tags), {
      zh: ['未救回，按 length 返回（断流）', '换号未成功'],
      en: ['Not recovered, returned as length (stream break)', 'Account switch failed'],
    })
    assert.equal(tags[1]!.tone, 'warn')
    assert.equal(tags[1]!.help, 'logs.truncSwitchFailedHelp')
    // 换成一次（bob 到 carol）之后再换没换成
    assert.deepEqual(
      texts(requestTruncationTags({ recovery: 'partial:interrupted,switch,switch' })).zh,
      ['未救回，按 length 返回（断流）', '换号 1 次', '换号未成功'],
    )
    // full- 第一个账号写过之后，换到的账号一个字都没写就又失败（只记一次 switch）
    assert.deepEqual(texts(requestTruncationTags({ recovery: 'partial:switch' })).zh, [
      '未救回，按 length 返回（换号）',
      '换号未成功',
    ])
    assert.deepEqual(texts(requestTruncationTags({ recovery: 'failed:switch' })).zh, [
      '未救回，按配置返回错误（换号）',
      '换号未成功',
    ])
    // 换成之后新账号的续写轮结束原因读不出：换号成功
    assert.deepEqual(
      texts(requestTruncationTags({ rounds: 2, recovery: 'blocked:interrupted,switch' })).zh,
      ['救援轮结束原因读不出（断流）', '换号 1 次'],
    )
  })
  test('拦截后换写法、略过一段与退回上一句：只按 recovery 的 block_rewrite、block_skip、rollback 显示', () => {
    const rewritten = requestTruncationTags({
      rounds: 3,
      recovery: 'recovered:prohibited_content,prohibited_content;block_rewrite',
    })
    assert.deepEqual(texts(rewritten), {
      zh: ['已续写 2 轮（prohibited_content ×2）', '拦截后换写法续写'],
      en: ['Continued 2 round(s) (prohibited_content ×2)', 'Rewritten after a block'],
    })
    assert.equal(rewritten[1]!.tone, 'info')
    assert.equal(rewritten[1]!.help, 'logs.truncBlockRewriteHelp')
    const skipped = requestTruncationTags({
      rounds: 5,
      recovery:
        'partial:prohibited_content,prohibited_content,prohibited_content,prohibited_content,prohibited_content;block_rewrite,block_skip,same_cause',
    })
    assert.deepEqual(texts(skipped), {
      zh: ['未救回，按 length 返回（prohibited_content ×5）', '拦截后换写法续写', '拦截后略过一段'],
      en: [
        'Not recovered, returned as length (prohibited_content ×5)',
        'Rewritten after a block',
        'Passage skipped after a block',
      ],
    })
    assert.equal(skipped[2]!.tone, 'warn')
    assert.equal(skipped[2]!.help, 'logs.truncBlockSkipHelp')
    // 回退（尾部扣住）丢掉过残句：另显示“拦截后退回上一句”，排在换写法与略过一段之后
    const rolledBack = requestTruncationTags({
      rounds: 3,
      recovery: 'recovered:prohibited_content,prohibited_content;rollback,block_rewrite',
      interrupts:
        '1.f=prohibited_content,v40,t0;2.r=prohibited_content,d,v20,t0,rb8;3.r=stop,d,v30,t0,bp2',
    })
    assert.deepEqual(texts(rolledBack).zh.slice(0, 3), [
      '已续写 2 轮（prohibited_content ×2）',
      '拦截后换写法续写',
      '拦截后退回上一句',
    ])
    assert.deepEqual(texts(rolledBack).en.slice(1, 3), [
      'Rewritten after a block',
      'Rolled back after a block',
    ])
    assert.equal(rolledBack[2]!.tone, 'info')
    assert.equal(rolledBack[2]!.help, 'logs.truncRollbackHelp')
    // 中断记录的 rb<N> 按通用标志拆开，不影响中断的判断
    assert.deepEqual(parseInterrupts('2.r=prohibited_content,d,v20,t0,rb8')[0]!.flags, [
      'd',
      'v20',
      't0',
      'rb8',
    ])
    // 标志写在请求标志或中断记录里不算（只看 recovery）；只按原规则续写的拦截没有这三个标签
    assert.deepEqual(
      texts(
        requestTruncationTags({
          recovery: 'partial:safety,safety;same_cause',
          req_flags: 'long,block_rewrite,rollback',
        }),
      ).zh,
      ['未救回，按 length 返回（safety ×2）'],
    )
  })
  test('拦截后换号：按 recovery 的 block_switch 显示，换号次数照样按触发码 switch 数', () => {
    const switched = requestTruncationTags({
      rounds: 5,
      recovery:
        'recovered:prohibited_content,prohibited_content,prohibited_content,switch;block_rewrite,block_switch,block_skip',
    })
    assert.deepEqual(texts(switched), {
      zh: [
        '已续写 4 轮（prohibited_content ×3）',
        '换号 1 次',
        '拦截后换写法续写',
        '拦截后略过一段',
        '拦截后换号',
      ],
      en: [
        'Continued 4 round(s) (prohibited_content ×3)',
        'Switched account 1 time(s)',
        'Rewritten after a block',
        'Passage skipped after a block',
        'Switched account after a block',
      ],
    })
    assert.equal(switched[4]!.tone, 'info')
    assert.equal(switched[4]!.help, 'logs.truncBlockSwitchHelp')
    // 换不成（最后一个触发码是 switch 而结果为 partial）：照常显示“换号未成功”，block_switch 仍显示；第 4 级没有发出，服务端不记 block_skip，
    // 不显示“拦截后略过一段”
    const failed = requestTruncationTags({
      rounds: 4,
      recovery:
        'partial:prohibited_content,prohibited_content,prohibited_content,switch;block_rewrite,block_switch',
    })
    assert.ok(texts(failed).zh.includes('换号未成功'))
    assert.ok(texts(failed).zh.includes('拦截后换号'))
    assert.ok(!texts(failed).zh.includes('拦截后略过一段'))
    // 标志写在请求标志里不算（只看 recovery）
    assert.ok(
      !texts(
        requestTruncationTags({
          recovery: 'recovered:interrupted',
          req_flags: 'long,block_switch',
        }),
      ).zh.includes('拦截后换号'),
    )
  })
  test('中断记录的阶梯级别 bp<k> 按通用标志处理，不影响中断判断', () => {
    const segments = parseInterrupts(
      '1.f=prohibited_content,v40,t0;2.r=prohibited_content,d,v12,t0;3.r=prohibited_content,d,v8,t0,bp2',
    )
    assert.deepEqual(segments[2]!.flags, ['d', 'v8', 't0', 'bp2'])
    assert.equal(segmentVerdict(segments[2]!), 'yes')
  })
  test('工具包裹与降级', () => {
    assert.deepEqual(texts(requestTruncationTags({ req_flags: 'full,wrap,no_tools' })), {
      zh: ['工具包裹'],
      en: ['Tool wrapping'],
    })
    const degraded = requestTruncationTags({
      rounds: 2,
      recovery: 'recovered:more;wrap_degraded,one_chunk',
      req_flags: 'full,wrap,no_tools',
    })
    assert.deepEqual(texts(degraded), {
      zh: ['已续写 1 轮（包裹没写完）', '工具包裹（降级）'],
      en: ['Continued 1 round(s) (wrap unfinished)', 'Tool wrapping (fell back)'],
    })
    assert.equal(degraded[1]!.help, 'logs.truncWrapDegradedOneChunkHelp')
    assert.equal(
      requestTruncationTags({
        recovery: 'recovered:malformed;wrap_degraded',
        req_flags: 'full,wrap',
      })[1]!.help,
      'logs.truncWrapDegradedHelp',
    )
  })
  test('中断 N 次：按原因计数，同因护栏停下时注明', () => {
    const tags = requestTruncationTags({
      recovery: 'partial:malformed,malformed;same_cause,hint',
      req_flags: 'long,no_tools,ask_search',
      interrupts:
        '1.f=unexpected_tool_call,v0,t812;2.g=unexpected_tool_call,call:default_api.google_search,hint,v0,t640;3.r=unexpected_tool_call,d,v12,t0,hint',
    })
    assert.deepEqual(texts(tags), {
      zh: [
        '未救回，按 length 返回（工具类异常结束 ×2）',
        '已加工具说明',
        '要求联网但没开工具',
        '中断 3 次：unexpected_tool_call ×3（同因，已停止）',
      ],
      en: [
        'Not recovered, returned as length (tool-call error ×2)',
        'Tool notice added',
        'Asked to search without tools',
        'Interrupted 3 time(s): unexpected_tool_call ×3 (same cause, stopped)',
      ],
    })
    // 正常结束的段不计入中断次数；不同原因各计各的
    assert.deepEqual(
      texts(
        requestTruncationTags({
          rounds: 3,
          recovery: 'recovered:interrupted,other',
          interrupts: '1.f=no_finish_frame,d,v2310,t0;2.r=other,d,v100,t0;3.r=stop,d,v500,t0',
        }),
      ).zh,
      ['已续写 2 轮（断流、other）', '中断 2 次：no_finish_frame、other'],
    )
  })
  test('工具说明也从中断记录认出；要求联网但没开工具只在抗截断范围内或有中断时显示', () => {
    assert.deepEqual(
      texts(
        requestTruncationTags({
          interrupts: '1.f=unexpected_tool_call,v0,t812;2.g=stop,d,v80,t0,hint',
        }),
      ).zh,
      ['已加工具说明', '中断 1 次：unexpected_tool_call'],
    )
    assert.deepEqual(texts(requestTruncationTags({ req_flags: 'full,no_tools,ask_search' })).zh, [
      '要求联网但没开工具',
    ])
    assert.deepEqual(
      texts(
        requestTruncationTags({
          req_flags: 'no_tools,ask_search',
          interrupts: '1.f=other,d,v10,t0',
        }),
      ).zh,
      ['要求联网但没开工具', '中断 1 次：other'],
    )
  })
  test('官网续写中断后改用模拟续写：只在确实发过救援轮时这样写', () => {
    assert.deepEqual(
      texts(requestTruncationTags({ rounds: 2, recovery: 'recovered:interrupted;official_break' })),
      {
        zh: ['已续写 1 轮（断流）', '官网续写中断后改用模拟续写'],
        en: [
          'Continued 1 round(s) (stream break)',
          'Simulated continuation after official continuation broke',
        ],
      },
    )
    // 救援轮发出后又救不回：中断记录里有救援轮
    assert.deepEqual(
      texts(
        requestTruncationTags({
          rounds: 3,
          recovery: 'partial:interrupted,interrupted;official_break,same_cause',
          interrupts: '1.f=no_finish_frame,d,v2310,t0;2.r=no_finish_frame,d,v900,t0',
        }),
      ).zh,
      [
        '未救回，按 length 返回（断流 ×2）',
        '官网续写中断后改用模拟续写',
        '中断 2 次：no_finish_frame ×2（同因，已停止）',
      ],
    )
  })
  test('官网续写中途断开而没有发救援轮（结构化输出、救援轮数为 0、不能换号等）：不说改用了模拟续写', () => {
    const tags = requestTruncationTags({
      recovery: 'partial:interrupted;official_break',
      interrupts: '1.f=no_finish_frame,d,v2310,t0',
    })
    assert.deepEqual(texts(tags), {
      zh: ['未救回，按 length 返回（断流）', '官网续写中途断开', '中断 1 次：no_finish_frame'],
      en: [
        'Not recovered, returned as length (stream break)',
        'Official continuation broke off',
        'Interrupted 1 time(s): no_finish_frame',
      ],
    })
    assert.equal(tags[1]!.help, 'logs.truncOfficialBreakOnlyHelp')
    assert.deepEqual(texts(requestTruncationTags({ recovery: 'failed:4xx;official_break' })).zh, [
      '未救回，按配置返回错误（4xx）',
      '官网续写中途断开',
    ])
  })
  test('断流后重发同一轮：只按 recovery 的 break_retry 显示，排在官网续写中断之后、工具说明之前', () => {
    const tags = requestTruncationTags({
      rounds: 4,
      recovery: 'recovered:prohibited_content,quiet;official_break,break_retry,hint',
    })
    assert.deepEqual(texts(tags), {
      zh: [
        '已续写 3 轮（prohibited_content、上游静默）',
        '官网续写中断后改用模拟续写',
        '断流后重发同一轮',
        '已加工具说明',
      ],
      en: [
        'Continued 3 round(s) (prohibited_content, upstream silence)',
        'Simulated continuation after official continuation broke',
        'Round resent after a break',
        'Tool notice added',
      ],
    })
    assert.equal(tags[2]!.tone, 'info')
    assert.equal(tags[2]!.help, 'logs.truncBreakRetryHelp')
    assert.deepEqual(
      texts(
        requestTruncationTags({
          recovery: 'partial:prohibited_content,quiet',
          req_flags: 'long,break_retry',
        }),
      ).zh,
      ['未救回，按 length 返回（prohibited_content、上游静默）'],
    )
  })
  test('没有续写凭证：只按 recovery 的 token_lost 显示，排在断流后重发之前', () => {
    const tags = requestTruncationTags({
      rounds: 4,
      recovery: 'recovered:extend,interrupted;token_lost,break_retry',
    })
    assert.deepEqual(texts(tags), {
      zh: ['已续写 3 轮（写到单轮上限、断流）', '没有续写凭证，改用模拟续写', '断流后重发同一轮'],
      en: [
        'Continued 3 round(s) (per-round limit, stream break)',
        'No continuation token, simulated continuation used',
        'Round resent after a break',
      ],
    })
    assert.equal(tags[1]!.tone, 'info')
    assert.equal(tags[1]!.help, 'logs.truncTokenLostHelp')
    assert.deepEqual(
      texts(requestTruncationTags({ rounds: 2, recovery: 'extended:extend;token_lost' })).zh,
      ['已续写 1 轮（写到单轮上限）', '没有续写凭证，改用模拟续写'],
    )
    assert.deepEqual(
      texts(
        requestTruncationTags({
          rounds: 2,
          recovery: 'extended:extend',
          req_flags: 'long,token_lost',
        }),
      ).zh,
      ['已续写 1 轮（写到单轮上限）'],
    )
  })
  test('核对没问成：只按 recovery 的 check_failed 显示，排在断流后重发之后、工具说明之前', () => {
    const tags = requestTruncationTags({
      rounds: 4,
      recovery: 'recovered:marker,interrupted;break_retry,check_failed,hint',
    })
    assert.deepEqual(texts(tags), {
      zh: ['已续写 3 轮（核对、断流）', '断流后重发同一轮', '核对没问成', '已加工具说明'],
      en: [
        'Continued 3 round(s) (marker check, stream break)',
        'Round resent after a break',
        'Check got no answer',
        'Tool notice added',
      ],
    })
    assert.equal(tags[2]!.tone, 'info')
    assert.equal(tags[2]!.help, 'logs.truncCheckFailedHelp')
    assert.deepEqual(
      texts(
        requestTruncationTags({
          recovery: 'partial:marker,prohibited_content',
          req_flags: 'long,check_failed',
        }),
      ).zh,
      ['未救回，按 length 返回（核对、prohibited_content）'],
    )
  })
  test('只输出了图片的最后一段不算中断（记录里看不到媒体）', () => {
    assert.deepEqual(
      texts(requestTruncationTags({ interrupts: '1.f=other,v0,t0;2.g=stop,v0,t0' })).zh,
      ['中断 1 次：other'],
    )
  })
  test('结尾核对：触发码 tail_fence、tail_tag 按显示名列进原因，标志不另显示', () => {
    assert.deepEqual(
      texts(requestTruncationTags({ rounds: 2, recovery: 'recovered:tail_fence;tail_closed' })),
      {
        zh: ['已续写 1 轮（结尾代码块没闭合）'],
        en: ['Continued 1 round(s) (unclosed code block at the end)'],
      },
    )
    assert.deepEqual(
      texts(
        requestTruncationTags({
          rounds: 3,
          recovery: 'recovered:marker,tail_tag;tail_more,tail_short,tail_unclosed',
          tail: 'tag',
        }),
      ),
      {
        zh: ['已续写 2 轮（核对、结尾标签没闭合）', '标签没闭合'],
        en: ['Continued 2 round(s) (marker check, unclosed tag at the end)', 'Unclosed tag'],
      },
    )
  })
  test('结尾形态：句中断开、代码块没闭合、标签没闭合；正常结尾不显示', () => {
    assert.deepEqual(texts(requestTruncationTags({ tail: 'open' })), {
      zh: ['句中断开'],
      en: ['Ends mid-sentence'],
    })
    assert.deepEqual(texts(requestTruncationTags({ tail: 'fence' })), {
      zh: ['代码块没闭合'],
      en: ['Unclosed code block'],
    })
    assert.deepEqual(texts(requestTruncationTags({ tail: 'tag' })), {
      zh: ['标签没闭合'],
      en: ['Unclosed tag'],
    })
    assert.deepEqual(requestTruncationTags({ tail: 'end' }), [])
  })
  test('结果写法认不出时按原文显示', () => {
    assert.deepEqual(texts(requestTruncationTags({ recovery: 'future:interrupted' })), {
      zh: ['抗截断：future:interrupted'],
      en: ['Anti-truncation: future:interrupted'],
    })
  })
})

describe('中英两份文字', () => {
  // antiTruncation.ts 与设置页抗截断分组用到的全部翻译键
  const moduleSource = readFileSync(new URL('./antiTruncation.ts', import.meta.url), 'utf8')
  const moduleKeys = [
    ...new Set([...moduleSource.matchAll(/'(logs\.trunc\w+)'/g)].map((match) => match[1]!)),
  ]
  const panelSource = readFileSync(
    new URL('./components/SettingsPanel.vue', import.meta.url),
    'utf8',
  )
  const settingsKeys = [
    ...new Set(
      [
        ...panelSource.matchAll(
          /'(settings\.(?:antiTruncation|fullOutputWrap|invalidAntiTruncation)\w*)'/g,
        ),
      ].map((match) => match[1]!),
    ),
  ]

  test('标签与说明的每个键中英两份都有，中文是中文、英文不含中文', () => {
    assert.ok(moduleKeys.length >= 40, `只找到 ${moduleKeys.length} 个键`)
    for (const key of moduleKeys) {
      const zhText = dictionaries.zh.get(key)
      const enText = dictionaries.en.get(key)
      assert.ok(zhText !== undefined && zhText !== '', `中文缺少 ${key}`)
      assert.ok(enText !== undefined && enText !== '', `英文缺少 ${key}`)
      if (!key.startsWith('logs.truncCause')) assert.match(zhText, cjk, `${key} 的中文`)
      assert.doesNotMatch(enText, cjk, `${key} 的英文`)
    }
  })
  test('设置页抗截断分组的每个键中英两份都有', () => {
    assert.deepEqual(settingsKeys.sort(), [
      'settings.antiTruncation',
      'settings.antiTruncationBlockRetries',
      'settings.antiTruncationBlockRetriesHelp',
      'settings.antiTruncationBlockSwitch',
      'settings.antiTruncationBlockSwitchHelp',
      'settings.antiTruncationEnabled',
      'settings.antiTruncationEnabledHelp',
      'settings.antiTruncationFailureError',
      'settings.antiTruncationFailurePartial',
      'settings.antiTruncationHelp',
      'settings.antiTruncationMaxRounds',
      'settings.antiTruncationMaxRoundsHelp',
      'settings.antiTruncationNonstreamFailure',
      'settings.antiTruncationNonstreamFailureHelp',
      'settings.antiTruncationTailCheck',
      'settings.antiTruncationTailCheckHelp',
      'settings.fullOutputWrap',
      'settings.fullOutputWrapHelp',
      'settings.invalidAntiTruncationBlockRetries',
      'settings.invalidAntiTruncationMaxRounds',
      'settings.invalidAntiTruncationTailCheck',
    ])
    for (const key of settingsKeys) {
      const zhText = dictionaries.zh.get(key)
      const enText = dictionaries.en.get(key)
      assert.ok(zhText !== undefined && cjk.test(zhText), `中文缺少 ${key}`)
      assert.ok(enText !== undefined && enText !== '' && !cjk.test(enText), `英文缺少 ${key}`)
    }
  })
  test('“换号未成功”的说明只列会记 switch 的情形：救援轮数用完时服务端不记 switch，不列', () => {
    const zhText = dictionaries.zh.get('logs.truncSwitchFailedHelp') ?? ''
    const enText = dictionaries.en.get('logs.truncSwitchFailedHelp') ?? ''
    assert.match(zhText, /没有可换的账号/)
    assert.match(zhText, /每请求账号上限/)
    assert.doesNotMatch(zhText, /救援轮数/)
    assert.match(enText, /no account to switch to/)
    assert.doesNotMatch(enText, /rescue round/)
    // 拦截换号没换成同样显示这个标签：说明写明它，不只列 429 与 401
    assert.match(zhText, /ANTI_TRUNCATION_BLOCK_SWITCH/)
    assert.match(zhText, /没有其他已启动的 Worker/)
    assert.match(enText, /ANTI_TRUNCATION_BLOCK_SWITCH/)
  })
  test('“未救回（已交出函数调用，按 stop 结束）”的说明写明按 stop 结束、不附 provider_finish_reason', () => {
    assert.match(
      dictionaries.zh.get('logs.truncPartialAfterCallHelp') ?? '',
      /客户端已收到完整的函数调用，所以按 stop 结束、不附 provider_finish_reason/,
    )
    assert.match(
      dictionaries.en.get('logs.truncPartialAfterCallHelp') ?? '',
      /complete function call, so the reply ended with stop and no provider_finish_reason/,
    )
  })
  test('帮助文字写明要点：只对 long-/full- 生效、0 与关闭的区别、返回错误的范围、酒馆不显示结束原因、配置键名', () => {
    const help = (key: string, locale: 'zh' | 'en'): string => dictionaries[locale].get(key) ?? ''
    assert.match(
      help('settings.antiTruncationHelp', 'zh'),
      /只对模型名带 long- 或 full- 的请求生效/,
    )
    assert.match(help('settings.antiTruncationHelp', 'zh'), /酒馆/)
    assert.match(help('settings.antiTruncationHelp', 'zh'), /消耗账号额度/)
    assert.match(help('settings.antiTruncationHelp', 'zh'), /包括上游拦截在内的所有截断均尝试续写/)
    assert.match(
      help('settings.antiTruncationHelp', 'zh'),
      /内容类拦截（safety、recitation、blocklist、prohibited_content、spii）在同一断点原样续写仍被拦截时逐级换一种写法再试/,
    )
    assert.match(help('settings.antiTruncationHelp', 'zh'), /其他拦截原因同一原因连续 2 次就停/)
    assert.doesNotMatch(help('settings.antiTruncationHelp', 'zh'), /同一拦截原因连续 2 次就停/)
    assert.match(help('settings.antiTruncationHelp', 'en'), /upstream blocks included/)
    assert.match(
      help('settings.antiTruncationHelp', 'en'),
      /retried with a different way of writing/,
    )
    // 还没输出就被内容拦截时降低思考重新生成 1 次（第 0 轮），不再写“如实返回”一概而论
    assert.match(
      help('settings.antiTruncationHelp', 'zh'),
      /内容类拦截在思考还能降低时把思考降到最低重新生成 1 次/,
    )
    assert.match(
      help('settings.antiTruncationHelp', 'en'),
      /a content block is regenerated once with thinking lowered to the minimum/,
    )
    assert.doesNotMatch(help('settings.antiTruncationHelp', 'en'), /continue and is returned as is/)
    assert.match(help('settings.antiTruncationBlockRetriesHelp', 'zh'), /^0 到 3，默认 3/)
    assert.match(help('settings.antiTruncationBlockRetriesHelp', 'en'), /^0 to 3, default 3/)
    assert.match(
      help('settings.antiTruncationBlockRetriesHelp', 'zh'),
      /0：按原规则，同一拦截原因连续 2 次就停，不换写法/,
    )
    assert.match(help('settings.antiTruncationBlockRetriesHelp', 'zh'), /用户内容一个字不改/)
    assert.match(
      help('settings.antiTruncationBlockRetriesHelp', 'zh'),
      /还没交出的半句丢掉，从上一个完整句子接着写/,
    )
    assert.match(help('settings.antiTruncationBlockRetriesHelp', 'zh'), /不换写法、不回退/)
    assert.match(
      help('settings.antiTruncationBlockRetriesHelp', 'en'),
      /resumes from the last complete sentence/,
    )
    assert.match(help('settings.antiTruncationHelp', 'en'), /SillyTavern/)
    assert.match(help('settings.antiTruncationBlockSwitchHelp', 'zh'), /^默认关闭/)
    assert.match(help('settings.antiTruncationBlockSwitchHelp', 'en'), /^Off by default/)
    assert.match(
      help('settings.antiTruncationBlockSwitchHelp', 'zh'),
      /每个请求最多 1 次，计入每请求 2 次换号/,
    )
    assert.match(help('settings.antiTruncationBlockSwitchHelp', 'zh'), /换号不提高救回率/)
    assert.match(help('settings.antiTruncationBlockSwitchHelp', 'zh'), /被换下的账号不冷却/)
    assert.match(
      help('settings.antiTruncationBlockSwitchHelp', 'en'),
      /does not raise the rescue rate/,
    )
    assert.match(help('settings.antiTruncationTailCheckHelp', 'zh'), /^默认 fence,tag/)
    assert.match(help('settings.antiTruncationTailCheckHelp', 'en'), /^Default fence,tag/)
    assert.match(
      help('settings.antiTruncationTailCheckHelp', 'zh'),
      /每个请求最多 1 次，占一个救援轮数/,
    )
    assert.match(help('settings.antiTruncationTailCheckHelp', 'zh'), /不会因此变成“没写完”/)
    assert.match(help('settings.antiTruncationTailCheckHelp', 'zh'), /<details> 等 HTML 标签不算/)
    assert.match(
      help('settings.antiTruncationTailCheckHelp', 'en'),
      /At most once per request, using one rescue round/,
    )
    assert.match(help('settings.antiTruncationMaxRoundsHelp', 'zh'), /结尾核对/)
    assert.match(help('logs.truncSwitchesHelp', 'zh'), /ANTI_TRUNCATION_BLOCK_SWITCH/)
    assert.match(help('logs.truncSwitchesHelp', 'en'), /ANTI_TRUNCATION_BLOCK_SWITCH/)
    assert.match(
      help('settings.antiTruncationNonstreamFailureHelp', 'zh'),
      /上游拦截续写救不回时与其他原因一样按这一项结束/,
    )
    assert.match(help('settings.antiTruncationEnabledHelp', 'zh'), /救援轮数设为 0/)
    assert.match(help('settings.antiTruncationMaxRoundsHelp', 'zh'), /^0 到 8，默认 5/)
    assert.match(help('settings.antiTruncationMaxRoundsHelp', 'en'), /^0 to 8, default 5/)
    assert.match(
      help('settings.antiTruncationNonstreamFailureHelp', 'zh'),
      /只管全部 full- 请求与 long- 的非流式请求；long- 的流式请求已经边写边发，始终交出已写内容/,
    )
    const configKeys: [string, string][] = [
      ['settings.antiTruncationEnabledHelp', 'ANTI_TRUNCATION_ENABLED'],
      ['settings.antiTruncationMaxRoundsHelp', 'ANTI_TRUNCATION_MAX_ROUNDS'],
      ['settings.antiTruncationNonstreamFailureHelp', 'ANTI_TRUNCATION_NONSTREAM_FAILURE'],
      ['settings.antiTruncationBlockRetriesHelp', 'ANTI_TRUNCATION_BLOCK_RETRIES'],
      ['settings.antiTruncationBlockSwitchHelp', 'ANTI_TRUNCATION_BLOCK_SWITCH'],
      ['settings.antiTruncationTailCheckHelp', 'ANTI_TRUNCATION_TAIL_CHECK'],
      ['settings.fullOutputWrapHelp', 'FULL_OUTPUT_WRAP'],
    ]
    for (const [key, name] of configKeys) {
      assert.ok(help(key, 'zh').includes(name), `${key} 的中文没有 ${name}`)
      assert.ok(help(key, 'en').includes(name), `${key} 的英文没有 ${name}`)
    }
  })
})

describe('设置页与请求卡片的接线', () => {
  // 读 SettingsPanel.vue、RequestLogCard.vue 原文核对（.vue 不能在 node 里直接导入）：7 项读入表单（旧版服务端缺字段时按默认值）、
  // 放进可保存的字段、保存前校验轮数、换写法种数与结尾核对的写法；请求卡片按 requestTruncationTags 渲染标签
  const panel = readFileSync(new URL('./components/SettingsPanel.vue', import.meta.url), 'utf8')
  const card = readFileSync(new URL('./components/RequestLogCard.vue', import.meta.url), 'utf8')
  const keys = [
    'anti_truncation_enabled',
    'anti_truncation_max_rounds',
    'anti_truncation_nonstream_failure',
    'anti_truncation_block_retries',
    'anti_truncation_block_switch',
    'anti_truncation_tail_check',
    'full_output_wrap',
  ]

  test('7 项都在可保存的字段里，且都有输入框', () => {
    const declaration = 'const EDITABLE_KEYS: readonly EditableKey[] = ['
    const start = panel.indexOf(declaration)
    const end = panel.indexOf(']', start + declaration.length)
    assert.ok(start >= 0 && end > start, '找不到 EDITABLE_KEYS')
    const editable = panel.slice(start, end)
    for (const key of keys) {
      assert.ok(editable.includes(`'${key}'`), `EDITABLE_KEYS 没有 ${key}`)
    }
    assert.match(panel, /v-model="form\.anti_truncation_enabled"/)
    assert.match(panel, /v-model\.number="form\.anti_truncation_max_rounds"/)
    assert.match(panel, /v-model="antiTruncationFailure"/)
    assert.match(panel, /v-model\.number="form\.anti_truncation_block_retries"/)
    assert.match(panel, /v-model="form\.anti_truncation_block_switch"/)
    assert.match(panel, /v-model\.trim="form\.anti_truncation_tail_check"/)
    assert.match(panel, /v-model="form\.full_output_wrap"/)
  })
  test('读入服务配置时经 antiTruncationFormFields 写进表单，默认值也取自它', () => {
    const watchStart = panel.indexOf('() => props.config,')
    assert.ok(watchStart >= 0, '找不到读入服务配置的 watch')
    const watch = panel.slice(watchStart, panel.indexOf('\n  },\n', watchStart))
    assert.ok(watch.includes('Object.assign(form, antiTruncationFormFields(config))'))
    assert.ok(panel.includes('...antiTruncationFormFields({}),'))
  })
  test('保存前校验救援轮数与换写法种数的范围、结尾核对的写法', () => {
    assert.ok(panel.includes('antiTruncationRoundsValid(value.anti_truncation_max_rounds)'))
    assert.ok(panel.includes(':max="antiTruncationRoundsMax"'))
    assert.ok(
      panel.includes('antiTruncationBlockRetriesValid(value.anti_truncation_block_retries)'),
    )
    assert.ok(panel.includes(':max="antiTruncationBlockRetriesMax"'))
    assert.ok(panel.includes('antiTruncationTailCheckValid(value.anti_truncation_tail_check)'))
  })
  test('请求卡片按 requestTruncationTags 渲染标签', () => {
    assert.ok(card.includes('requestTruncationTags(request.value)'))
    assert.ok(card.includes('truncationTagText(tag, tf, separator)'))
    assert.ok(card.includes('data-testid="request-truncation-tags"'))
    assert.ok(card.includes('v-for="(tag, index) in truncationTags"'))
  })
})
