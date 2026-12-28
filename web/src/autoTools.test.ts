import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { describe, test } from 'node:test'
import type { TranslationKey } from '@/i18n'
import {
  requestTruncationTags,
  truncationTagHelp,
  truncationTagText,
  type TruncationTag,
} from './antiTruncation.ts'
import {
  autoBuiltinToolsDefault,
  autoBuiltinToolsFormField,
  autoBuiltinToolsOptions,
  autoBuiltinToolsValid,
  isAutoBuiltinTools,
} from './autoTools.ts'

// 自动打开内置工具（AUTO_BUILTIN_TOOLS，docs/auto-tools.md 2.6、7.4，测试计划 10.J）在管理页的显示规则（npm test）：
//   - J1 设置页：下拉框三项、默认 early，旧版服务端缺字段时按 early 显示，保存时带上这个字段，无效值提示，中英两份文字齐全；
//   - J2 请求卡片：auto_*、regen_*、want_*、auto_used、auto_off 的标签文字、色调与悬停说明，提前打开过工具（auto_search、auto_url、auto_code）
//     或兜底打开过搜索（regen_search）时不再显示“要求联网但没开工具”，旧记录不显示。
// i18n.ts 与 .vue 引用 vue 与路径别名，不能在 node 里直接导入：文字与接线读原文核对

type Dictionary = Map<string, string>

// readDictionaries 从 i18n.ts 原文读出中文（zhCN）与英文（en）两份文字（与 antiTruncation.test.ts 相同的读法）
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
const cjk = /[一-鿿]/

// texts 返回一组标签的中英文字
function texts(tags: TruncationTag[]): { zh: string[]; en: string[] } {
  return {
    zh: tags.map((tag) => truncationTagText(tag, zh, '、')),
    en: tags.map((tag) => truncationTagText(tag, en, ', ')),
  }
}

// helps 返回一组标签的中英悬停说明
function helps(tags: TruncationTag[]): { zh: string[]; en: string[] } {
  return {
    zh: tags.map((tag) => truncationTagHelp(tag, zh, '、')),
    en: tags.map((tag) => truncationTagHelp(tag, en, ', ')),
  }
}

const panel = readFileSync(new URL('./components/SettingsPanel.vue', import.meta.url), 'utf8')
const card = readFileSync(new URL('./components/RequestLogCard.vue', import.meta.url), 'utf8')

describe('设置页：自动打开内置工具（10.J1）', () => {
  test('下拉框三项（early、fallback、off），默认 early，与服务端取值一致', () => {
    assert.deepEqual(
      autoBuiltinToolsOptions.map((option) => option.value),
      ['early', 'fallback', 'off'],
    )
    assert.deepEqual(
      autoBuiltinToolsOptions.map((option) => option.key),
      [
        'settings.autoBuiltinToolsEarly',
        'settings.autoBuiltinToolsFallback',
        'settings.autoBuiltinToolsOff',
      ],
    )
    assert.equal(autoBuiltinToolsDefault, 'early')
    for (const option of autoBuiltinToolsOptions) {
      assert.equal(isAutoBuiltinTools(option.value), true, option.value)
    }
    // 设置页的下拉框照这三项渲染，放在“抗截断（long- / full-）”分组之后
    const select = panel.indexOf('data-testid="settings-auto-builtin-tools"')
    assert.ok(
      select > panel.indexOf('data-testid="settings-anti-truncation"'),
      '下拉框应在抗截断分组之后',
    )
    const block = panel.slice(select, panel.indexOf('</UiSelect>', select))
    assert.deepEqual(
      [...block.matchAll(/<option value="(\w+)">\{\{ t\('([\w.]+)'\) \}\}<\/option>/g)].map(
        (match) => [match[1], match[2]],
      ),
      autoBuiltinToolsOptions.map((option) => [option.value, option.key]),
    )
    assert.match(panel, /<UiSelect\s+v-model="autoBuiltinTools"/)
    assert.ok(panel.includes(':text="t(\'settings.autoBuiltinToolsHelp\')"'))
  })
  test('旧版服务端缺字段时按 early 显示，服务端返回的值照搬（off、fallback 不能被默认值盖掉）', () => {
    assert.equal(autoBuiltinToolsFormField({}), 'early')
    assert.equal(autoBuiltinToolsFormField({ auto_builtin_tools: 'off' }), 'off')
    assert.equal(autoBuiltinToolsFormField({ auto_builtin_tools: 'fallback' }), 'fallback')
    assert.equal(autoBuiltinToolsFormField({ auto_builtin_tools: 'early' }), 'early')
    // 设置页读入服务配置时经 autoBuiltinToolsFormField 写进表单；下拉框的 getter 在表单没有这一项时同样按默认值
    const watchStart = panel.indexOf('() => props.config,')
    assert.ok(watchStart >= 0, '找不到读入服务配置的 watch')
    const watch = panel.slice(watchStart, panel.indexOf('\n  },\n', watchStart))
    assert.ok(watch.includes('form.auto_builtin_tools = autoBuiltinToolsFormField(config)'))
    assert.ok(panel.includes('get: () => form.auto_builtin_tools ?? autoBuiltinToolsDefault,'))
  })
  test('保存时带上 auto_builtin_tools：在可保存（自动保存）的字段里，表单默认值为 early', () => {
    const declaration = 'const EDITABLE_KEYS: readonly EditableKey[] = ['
    const start = panel.indexOf(declaration)
    const end = panel.indexOf(']', start + declaration.length)
    assert.ok(start >= 0 && end > start, '找不到 EDITABLE_KEYS')
    assert.ok(
      panel.slice(start, end).includes("'auto_builtin_tools'"),
      'EDITABLE_KEYS 没有 auto_builtin_tools',
    )
    const blurStart = panel.indexOf('const BLUR_KEYS: readonly EditableKey[] = [')
    const blur = panel.slice(blurStart, panel.indexOf(']', blurStart))
    assert.ok(
      blurStart >= 0 && !blur.includes("'auto_builtin_tools'"),
      '下拉框选完即保存，不是失焦字段',
    )
    assert.ok(
      panel.includes('  auto_builtin_tools: autoBuiltinToolsDefault,'),
      '表单默认值应为 early',
    )
    // 提交的内容是整个表单（payload 展开 form），下拉框的 setter 只写入三项之一
    assert.ok(panel.includes('if (isAutoBuiltinTools(value)) form.auto_builtin_tools = value'))
  })
  test('无效值提示：off、fallback、early 以外的值不能保存，旧版服务端不返回时不校验', () => {
    for (const value of ['off', 'fallback', 'early', undefined]) {
      assert.equal(autoBuiltinToolsValid(value), true, String(value))
    }
    for (const value of ['', 'maybe', 'EARLY', ' early', 'on', null, true, 1]) {
      assert.equal(autoBuiltinToolsValid(value), false, String(value))
    }
    assert.ok(
      panel.includes(
        "if (!autoBuiltinToolsValid(value.auto_builtin_tools)) {\n    return t('settings.invalidAutoBuiltinTools')",
      ),
      '保存前应校验并提示 settings.invalidAutoBuiltinTools',
    )
    assert.equal(
      dictionaries.zh.get('settings.invalidAutoBuiltinTools'),
      '自动打开内置工具应为 off、fallback 或 early',
    )
    assert.equal(
      dictionaries.en.get('settings.invalidAutoBuiltinTools'),
      'Auto-enable built-in tools must be off, fallback or early',
    )
  })
  test('设置项的每个键中英两份都有，帮助文字写明要点', () => {
    const settingsKeys = [
      ...new Set(
        [...panel.matchAll(/'(settings\.(?:autoBuiltinTools|invalidAutoBuiltinTools)\w*)'/g)].map(
          (match) => match[1]!,
        ),
      ),
    ].sort()
    assert.deepEqual(settingsKeys, [
      'settings.autoBuiltinTools',
      'settings.autoBuiltinToolsEarly',
      'settings.autoBuiltinToolsFallback',
      'settings.autoBuiltinToolsHelp',
      'settings.autoBuiltinToolsOff',
      'settings.invalidAutoBuiltinTools',
    ])
    for (const key of settingsKeys) {
      const zhText = dictionaries.zh.get(key)
      const enText = dictionaries.en.get(key)
      assert.ok(zhText !== undefined && cjk.test(zhText), `中文缺少 ${key}`)
      assert.ok(enText !== undefined && enText !== '' && !cjk.test(enText), `英文缺少 ${key}`)
    }
    assert.equal(dictionaries.zh.get('settings.autoBuiltinToolsEarly'), '提前开 + 失败兜底（默认）')
    assert.equal(
      dictionaries.en.get('settings.autoBuiltinToolsEarly'),
      'Early + fallback (default)',
    )
    const zhHelp = dictionaries.zh.get('settings.autoBuiltinToolsHelp') ?? ''
    const enHelp = dictionaries.en.get('settings.autoBuiltinToolsHelp') ?? ''
    for (const fragment of [
      '升级后默认开启，想保持原先行为请选“关闭”',
      '每请求上限不变（1 次 + 交出前重新生成 2 次）',
      '现在会多发 1–2 次换一个正常回答',
      // 举例的字眼单独出现都命中扣住思考的提示词表（internal/aistudio 的 TestAutoHoldHintDocExamples 核对）
      '“搜、查一下、最新消息、新闻、天气、价格、代码、计算”这类字眼或 http(s)://、www. 网址的流式请求，思考通常最多晚约 15 秒显示',
      '其他流式请求的思考照常实时显示',
      '以角色扮演为主时建议选“失败后才开”',
      '读网页由 Google 服务器访问消息里的链接',
      '搜索额度用完时上游可能返回 429',
      // 第 13 节合并后整体复查：开关式写法与收紧后的提示词表
      '.env 里写 false、0、no、none、disable、disabled 按“关闭”',
      '英文只认 search the web、look it up、latest news、run this code 这类短语',
      'AUTO_BUILTIN_TOOLS',
    ]) {
      assert.ok(zhHelp.includes(fragment), `中文帮助没有写明 ${fragment}`)
    }
    for (const fragment of [
      'Enabled by default after upgrading; choose "Off" to keep the previous behavior',
      'The per-request limit is unchanged (1 send + 2 regenerations)',
      'English phrases such as search the web, look it up, latest news, weather today, run this code, calculate or compute) or an http(s):// or www. address',
      'false, 0, no, none, disable and disabled mean "Off"',
      'at most about 15 seconds later',
      "URL context lets Google's servers fetch links",
      'may answer 429',
      'AUTO_BUILTIN_TOOLS',
    ]) {
      assert.ok(enHelp.includes(fragment), `英文帮助没有写明 ${fragment}`)
    }
    for (const help of [zhHelp, enHelp]) {
      assert.ok(!help.includes('不额外多发'), '帮助文字不应写“不额外多发”')
    }
    // “保存后立即生效”的提示列出这一项
    assert.ok((dictionaries.zh.get('settings.liveHint') ?? '').includes('自动打开内置工具'))
    assert.ok(
      (dictionaries.en.get('settings.liveHint') ?? '').includes('auto-enabled built-in tools'),
    )
  })
})

describe('请求卡片：自动打开内置工具的标签（10.J2）', () => {
  test('提前打开：按固定顺序列出工具，悬停说明按 auto_used 写用没用上', () => {
    const used = requestTruncationTags({ req_flags: 'no_tools,ask_search,auto_search,auto_used' })
    assert.deepEqual(texts(used), { zh: ['已自动打开：搜索'], en: ['Auto-enabled: Search'] })
    assert.equal(used[0]!.tone, 'info')
    assert.equal(used[0]!.help, 'logs.autoToolsEarlyHelp')
    assert.deepEqual(helps(used), {
      zh: [
        '请求没声明工具，最后一条用户消息里有联网搜索、读链接或运行代码的迹象，网关第一次就打开了对应的内置工具（AUTO_BUILTIN_TOOLS=early）；工具已用上',
      ],
      en: [
        'The request declared no tools and the last user message asked to search the web, read a link or run code, so the gateway enabled the matching built-in tool from the first attempt (AUTO_BUILTIN_TOOLS=early); the tool was used',
      ],
    })
    // 标志的先后不影响工具的顺序（搜索、读网页、代码执行）；没有 auto_used 时写“这次没用上”
    const unused = requestTruncationTags({ req_flags: 'no_tools,auto_code,auto_search,auto_url' })
    assert.deepEqual(texts(unused), {
      zh: ['已自动打开：搜索、读网页、代码执行'],
      en: ['Auto-enabled: Search, URL context, Code execution'],
    })
    assert.ok(helps(unused).zh[0]!.endsWith('（AUTO_BUILTIN_TOOLS=early）；这次没用上'))
    assert.ok(helps(unused).en[0]!.endsWith('(AUTO_BUILTIN_TOOLS=early); not used this time'))
  })
  test('重新生成时打开、模型想调（没打开）、自动工具已停用：文字、色调与悬停说明', () => {
    const tags = requestTruncationTags({
      req_flags: 'no_tools,regen_url,regen_search,want_code,auto_used,auto_off',
    })
    assert.deepEqual(texts(tags), {
      zh: ['重新生成时打开：搜索、读网页', '模型想调：代码执行（没打开）', '自动工具已停用'],
      en: [
        'Enabled on regeneration: Search, URL context',
        'Model wanted: Code execution (not enabled)',
        'Auto tools disabled',
      ],
    })
    assert.deepEqual(
      tags.map((tag) => [tag.tone, tag.help]),
      [
        ['info', 'logs.autoToolsRegenHelp'],
        ['warn', 'logs.autoToolsWantedHelp'],
        ['warn', 'logs.autoToolsOffHelp'],
      ],
    )
    const help = helps(tags)
    assert.match(help.zh[0]!, /每打开一个工具即多发一次，占用交出前重新生成的每请求 2 次/)
    assert.match(help.zh[1]!, /原因见请求日志/)
    // want_url 也记提前开要读链接、请求里却有带凭据的链接而没打开的情形（模型没调用任何工具）
    assert.match(help.zh[1]!, /或最后一条消息要求读链接、但请求里有带凭据或一次性参数的链接/)
    assert.match(
      help.en[1]!,
      /or the last message asked to read a link while the request has a link carrying credentials or one-time parameters/,
    )
    assert.match(help.zh[2]!, /400、429、5xx/)
    for (const text of help.en) assert.doesNotMatch(text, cjk)
    // auto_used 只改提前打开那个标签的说明，自己不单独成标签
    assert.deepEqual(requestTruncationTags({ req_flags: 'auto_used' }), [])
  })
  test('提前打开过工具或兜底打开过搜索时不再显示“要求联网但没开工具”；只兜底打开了读网页、代码执行，或只有 auto_used、auto_off、want_* 时照常显示，自动工具标签排在它之前', () => {
    const askSearch = (flag: string) =>
      texts(requestTruncationTags({ req_flags: `long,no_tools,ask_search,${flag}` })).zh.filter(
        (text) => text === '要求联网但没开工具',
      )
    // 与日志“提示里要求联网搜索，但请求没有开启搜索工具”那一行、diag_truncation.sh 同一口径（docs/auto-tools.md 4.6）：提前打开过任何工具时
    // 发出去的请求已带工具，日志不写；兜底打开了搜索时日志也不写
    for (const flag of [
      'auto_search',
      'auto_url',
      'auto_code',
      'regen_search',
      'auto_url,auto_off',
      'regen_code,auto_search,auto_used',
    ]) {
      assert.deepEqual(askSearch(flag), [], flag)
    }
    // 只兜底打开了读网页、代码执行（第一次发送没带工具，日志照写），或只有 auto_used、auto_off：照常显示
    for (const flag of [
      'regen_url',
      'regen_code',
      'regen_url,regen_code',
      'auto_used',
      'auto_off',
    ]) {
      assert.deepEqual(askSearch(flag), ['要求联网但没开工具'], flag)
    }
    assert.deepEqual(
      texts(requestTruncationTags({ req_flags: 'long,no_tools,ask_search,regen_code' })).zh,
      ['重新生成时打开：代码执行', '要求联网但没开工具'],
    )
    assert.deepEqual(
      texts(requestTruncationTags({ req_flags: 'long,no_tools,ask_search,auto_search,auto_used' }))
        .zh,
      ['已自动打开：搜索'],
    )
    assert.deepEqual(
      texts(requestTruncationTags({ req_flags: 'full,no_tools,ask_search,want_search' })).zh,
      ['模型想调：搜索（没打开）', '要求联网但没开工具'],
    )
    // 与抗截断标签一起：按结果、工具说明、自动打开内置工具、联网识别、中断的顺序
    const tags = requestTruncationTags({
      recovery: 'partial:malformed;hint',
      req_flags: 'long,no_tools,ask_search,want_code',
      interrupts: '1.f=stop,d,v120,t0;2.r=malformed_function_call,d,v0,t0,hint',
    })
    assert.deepEqual(texts(tags).zh, [
      '未救回，按 length 返回（工具类异常结束）',
      '已加工具说明',
      '模型想调：代码执行（没打开）',
      '要求联网但没开工具',
      '中断 1 次：malformed_function_call',
    ])
  })
  test('旧记录、AUTO_BUILTIN_TOOLS=off 的记录（没有新标志）不显示自动工具标签', () => {
    assert.deepEqual(requestTruncationTags({}), [])
    assert.deepEqual(requestTruncationTags({ req_flags: 'no_tools,ask_search' }), [])
    assert.deepEqual(
      requestTruncationTags({
        req_flags: 'no_tools,ask_search,ask_url,tool_followup,tool_history',
      }),
      [],
    )
    assert.deepEqual(texts(requestTruncationTags({ req_flags: 'long,no_tools,ask_search' })).zh, [
      '要求联网但没开工具',
    ])
  })
  test('没有翻译占位符的标签，悬停说明与原来的写法相同', () => {
    const [tag] = requestTruncationTags({ rounds: 2, recovery: 'recovered:interrupted' })
    assert.equal(truncationTagHelp(tag!, zh, '、'), zh('logs.truncContinuedHelp', tag!.values))
    assert.equal(
      truncationTagHelp({ key: 'logs.truncWrap', tone: 'info', values: {} }, zh, '、'),
      '',
    )
  })
  test('只续写过的请求，悬停说明不提抗截断：不带前缀按官网分段的请求也用这个标签', () => {
    const [tag] = requestTruncationTags({ rounds: 2, recovery: 'extended:extend' })
    assert.equal(truncationTagText(tag!, zh, '、').startsWith('已续写 1 轮'), true)
    assert.doesNotMatch(truncationTagHelp(tag!, zh, '、'), /抗截断/)
    assert.doesNotMatch(truncationTagHelp(tag!, en, ', '), /anti-truncation/i)
  })
  test('标签与说明的每个键中英两份都有，中文是中文、英文不含中文', () => {
    const moduleSource = readFileSync(new URL('./antiTruncation.ts', import.meta.url), 'utf8')
    const keys = [
      ...new Set([...moduleSource.matchAll(/'(logs\.autoTools?\w+)'/g)].map((match) => match[1]!)),
    ].sort()
    assert.deepEqual(keys, [
      'logs.autoToolCode',
      'logs.autoToolSearch',
      'logs.autoToolURL',
      'logs.autoToolsEarly',
      'logs.autoToolsEarlyHelp',
      'logs.autoToolsOff',
      'logs.autoToolsOffHelp',
      'logs.autoToolsRegen',
      'logs.autoToolsRegenHelp',
      'logs.autoToolsUnused',
      'logs.autoToolsUsed',
      'logs.autoToolsWanted',
      'logs.autoToolsWantedHelp',
    ])
    for (const key of keys) {
      const zhText = dictionaries.zh.get(key)
      const enText = dictionaries.en.get(key)
      assert.ok(zhText !== undefined && cjk.test(zhText), `中文缺少 ${key}`)
      assert.ok(enText !== undefined && enText !== '' && !cjk.test(enText), `英文缺少 ${key}`)
    }
  })
  test('请求卡片的悬停说明经 truncationTagHelp 翻译占位符', () => {
    assert.ok(card.includes('help: truncationTagHelp(tag, tf, separator),'))
    assert.ok(card.includes('truncationTagText(tag, tf, separator)'))
  })
})
