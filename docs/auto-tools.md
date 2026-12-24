# 自动打开内置工具（谷歌搜索 / 读网页 / 代码执行）

> 状态：**已实现**。后端分三段提交：第 1a 段 `30b45a3`（配置与热更新、适用条件、提前开）、第 1b 段 `8e2cc24`（失败兜底：观察器扣住思考、截住幽灵调用与代码执行片段，同账号打开工具重新生成）、第 1c 段 `1df54d4`（`long-`/`full-` 的落点、交出后只记不动、上游因自动工具报错时的退路与停用）；管理页与 README、`.env.example`、docs/logging.md 等文档为第 2 段。设计经第一轮复查（20 条意见，处理结果见第 13 节“复查记录”）与所有者两次拍板（第 12 节，12-14 已全部拍板：Q1–Q3 按推荐；另定 Q4，流式请求只在“像要查资料”时扣住思考，见 4.8、5.3）；实现时相对本文的出入记在附录 A26–A31 与第 13 节“第 1c 段实现复查”。第 2 段的对外文案按代码写，以 README、`.env.example` 与管理页为准，与 0.6 第 5 条、2.4–2.6 原文有两处出入：扣住思考的举例按 4.8 提示词表改为“搜、查一下、最新消息、新闻、天气、价格、代码、计算”加 `http(s)://`、`www.` 网址（单独的“查”“最新”“链接”不命中）；“代价”一条按 5.8 改写：能认出的搜索额度 429 只在这次发送带自动打开的 `google_search` 时去掉自动工具同账号重发一次、不冷却，重发成功后按上游给的重试时间暂不自动打开（没有时 30 分钟），只自动打开了读网页或代码执行时按认不出的处理（照原规则冷却、换号，本请求停用），带额度指标的模型或项目额度 429 与工具无关、不停用。基线 main `505ba73`（抗截断第 1–8 步已合入），本文所有行号都指这个基线。合并进 main（`e2b2931`）之后的跨段整体复查（11 条，均已核实）的处理结果见第 13 节“合并后整体复查”，相应改动了 2.1、4.3、4.4、4.6、4.8、5.3、5.8、7.2、10、11.R8 与附录 B。对这些修复的两轮复查见第 13 节“合并后复查第二轮”“合并后复查第三轮”（第三轮的第 2 条留有一处待所有者决定：管理页标签与诊断脚本的排除口径）。
> 依据：所有者 12-14 拍板“自动打开内置工具”（三条：模式做成配置、默认“提前开 + 失败兜底”；三种工具都处理、只在模型支持且客户端没声明任何工具时开；先做这个）；两份调研（代码路径 survey-paths、现状实测 survey-behaviour，探针用 `go test -overlay` 加假上游跑出，不联网）；本文附录 B 的词表与取名探针。
> 相关文档：[anti-truncation.md](anti-truncation.md)（3.4 判定表、3.14 工具说明与同因护栏、第 5 节安全必测）、[protocol.md](protocol.md)、[logging.md](logging.md)、[development.md](development.md)。

**术语**

| 叫法 | 含义 |
|---|---|
| 内置工具 | 本文只管三种 Google 内置工具：`google_search`（谷歌搜索，目录能力码 12）、`url_context`（读网页，目录能力名 `browse`，能力码 13）、`code_execution`（代码执行，能力码 9）（models.go:13-45，tool_validation.go:23-31） |
| 自动工具 | 客户端没有声明、由本服务加进发往上游请求的内置工具 |
| 提前开 | 第一次发送就带上自动工具 |
| 失败兜底 | 客户端还没收到内容时，发现模型想调某个没开的内置工具，同一账号打开它重新生成 |
| 交出 | Generate 把事件交给 app 层（generate.go:1001-1012 的 `delivered`）；`full-` 为正文或客户端函数调用放进扣住缓冲（full_output.go:226 `fullHoldDelivers`，思考不算） |
| 尝试 | 一次 `Client.Generate` 调用（一个账号、一个模型）；换号、改用其他模型各是一次新的尝试 |

---

## 0 背景与结论

### 0.1 用户实测

用户在官网用 `gemini-3.8-flash` 发“网络搜索最新新闻”、没开谷歌搜索：模型思考后去调 `google_search`，上游以 `MALFORMED_FUNCTION_CALL`（Playground 结束码 10）结束，没有正文，`finishMessage` 为：

```
Malformed function call: call:google_search{queries:[最新新闻 今日头条 国际 国内]}
```

开了谷歌搜索（Playground 请求第 7 项工具位为 `[[null,null,null,[null,[[]]]]]`）就正常回答、带搜索来源。

### 0.2 根因

不是截断，是**缺工具**：请求里没有任何工具，模型仍按习惯生成对内置工具的调用——新写法 `call:google_search{…}`、旧写法 `print(default_api.google_search(…))`，或直接给出一个函数调用 Part。上游无法执行这个调用，就以结束码 10（`malformed_function_call`）或 12（`unexpected_tool_call`）结束（event.go:459-480）。工具打开后同一提示正常。

### 0.3 现有网关怎么处理（survey-behaviour 情形 1，默认配置，OpenAI Chat，流式与非流式相同）

| 上游表现 | 普通请求 | `long-` | `full-`（包裹） |
|---|---|---|---|
| 思考 + 10 + `call:google_search{…}`（用户现场） | 发 1 次；200，空正文 + 思考，`stop` + `provider_finish_reason=malformed_function_call` | 发 1 次；200，`length` + 同一 provider 原因，`recovery=partial:malformed` | 发 2 次（第 2 次加“只有 final 可用”说明），同因停，200 空 |
| 同上，`ABNORMAL_FINISH_ERROR=true` | 仍 200（思考算内容） | 仍 200 | 仍 200 |
| 无思考 + 10 | 发 3 次，只换随机后缀；空回复（开关为 true 时 502） | 发 2 次，第 2 次加“无可用工具”说明，之后同因停 | 发 2 次 |
| 思考 + 函数调用 Part `google_search`（幽灵调用） | 发 1 次，原样交出 `tool_calls`（客户端根本没声明工具） | 同左 | 发 2 次，同因停 |

要点（调研 K1–K4）：

- **思考先交出就一次都不重来**：任何事件交给 app 层 `delivered` 就置真（generate.go:1001-1012），之后 generate.go:1089 直接结束；regenerate_test.go:853 `TestGenerateNoRegenerateAfterThoughtOrToolCall` 锁定了这条。thinking 模型“先思考、再以 10 结束”是常态，所以普通请求与 `long-` 对用户现场一次重来都没有。
- **新写法取不出名字**：`finishCallName`（interrupt_record.go:351-363）只认 `print(名字(`，`wrapFinishCall`（wrap.go:312-320）只认 `名字(`、对 `call:code_execution{code:print(1)}` 还会错取成 `code:print`。
- **幽灵调用直接交给客户端**：没有工具的请求工具契约为 nil（tool_contract.go:290-292），调用照常交出。
- **现有“要求联网”标志漏掉用户原句**：`ask_search`（request_flags.go:19-24）对“网络搜索最新新闻”“最新新闻”返回假；又按子串匹配、把系统提示也算进去，“实时聊天系统”“检索增强生成”“你可以联网”都会误报。

### 0.4 为什么抗截断管不了

1. 抗截断只对 `long-`、`full-`（所有者第 2 条），普通请求不管。
2. 抗截断只会“重来 / 接着写”。输入里“想调工具却没有工具”的矛盾不变，结果多半相同（anti-truncation.md 2.4）；3.14.1 的“本次没有可用工具”说明最多让模型改口说“现在无法联网”，拿不到用户要的最新信息。
3. 思考先交出时，普通请求与 `long-` 一次都不重来（0.3）。
4. 方案 3.14.3 原写“不自动给这类请求打开 Google 搜索”，所有者 12-14 改为要做。

### 0.5 `-online` 的现有办法与不足

- 模型名加 `-online`：`applyModelAlias`（api/model_alias.go:650-653）在模型目录有 `google_search` 且 `tool_choice≠none` 时追加 `google_search`，记 `Alias.OnlineAppended`；改用其他模型时 `RetargetGenerateRequest`（:672-711）先删再按目标重算。
- 不足：要用户事先知道并改模型名；只有搜索，没有读网页、代码执行；酒馆、new-api 等下游通常固定模型名，每条消息都开搜索也不合适。

### 0.6 结论（本设计做什么）

1. 新配置 `AUTO_BUILTIN_TOOLS=off|fallback|early`，默认 `early`（提前开 + 失败兜底），保存后对新请求立即生效。
2. 只对“客户端什么工具都没声明（含协议层会悄悄丢掉的写法，3.1）、`tool_choice` 为空或 auto、模型目录支持该工具”的纯文本请求动手（第 3 节）。
3. **提前开**：只看最后一条用户消息，用新写的三类专用词表（搜索、读网页、代码），**只收明确意图**（“联网/上网/谷歌 + 搜/查”、带疑问的时效问题、要求打开或总结某个链接、要求运行代码或带算式的计算），含糊的写法交给失败兜底；**不改** `ask_search`/`ask_url`（第 4 节）。带登录凭据、一次性验证或签名参数的链接一律不自动打开读网页。
4. **失败兜底**：三类信号——工具类结束原因（10、12）且结束说明里能取出内置工具名、幽灵函数调用、代码执行片段；客户端还没收到内容时，同账号打开对应工具重新生成，**每请求上限不变**（1 次 + 交出前重新生成 2 次，兜底占用这 2 次），不加“没有可用工具”说明（第 5 节）。注意：模型先思考再去调工具的请求，原来发 1 次就以空回复结束，现在会多发 1–2 次来换一个正常回答；每次兜底都能在日志 L3 与 `regen_*` 标志里数到。
5. 为了让兜底在“先思考”的真实流量上生效：可能兜底、且这次发送没有任何工具的请求，**先扣住思考**——非流式一律扣到本次结束（客户端无感）；流式只在最后一条用户消息带“搜、查、最新、新闻、天气、价格、链接、代码、计算”这类查资料字眼时扣（4.8，所有者 12-14 拍板，12.Q4），通常最多晚约 15 秒；其他流式请求的思考照常实时显示，先思考再调工具时兜不了底（与现状相同）。幽灵调用与代码片段放进同一个缓冲先截住；不兜底时整个缓冲原样放出，事件内容与顺序不变（5.3）。抗截断范围内，本轮帧形态异常（策略提示帧嫌疑）、结束原因读不出、本轮写到单轮上限时一律不兜底（5.1、5.5）。
6. **交出后不改工具**：救援轮的工具与交出的第一轮逐字节相同（安全必测第 7 条，5.6）。
7. **上游因自动工具报错时停用**：HTTP 400 与能认出是搜索额度的 429 去掉自动工具在同账号原样重发一次；分不清原因的 429（裸限流等）与 5xx 照原规则处理，但本请求之后的尝试不再加自动工具；带额度指标的模型额度 429 与过载照原规则、不停用（5.8）。
8. **关闭时逐字节不变**：`off` 时 app 层不给请求挂自动工具设置（没有应用过设置时也按 `off`，2.2），aistudio 的全部新逻辑都以它为前提；新增“关闭金样”测试比对上游请求体、客户端响应、日志与账本，并用 `early` 跑同一组场景证明金样确实能区分（10.B）。

---

## 1 目标与不做的事

**目标**

1. 用户现场（没开工具、提示要求联网）默认第一次就带搜索，拿到带来源的回答。
2. 词表没认出的，模型真去调某个内置工具而失败（或交出幽灵调用）时，只要客户端还没收到内容，同账号打开该工具重新生成。
3. 三种工具；Playground 与 Build 两个通道；OpenAI Chat、Responses、Gemini、Anthropic Messages、Interactions 五种入口；普通请求、`long-`、`full-`；流式与非流式。
4. `off` 时所有请求逐字节、逐事件与 `505ba73` 相同。
5. 日志只记命中的类别、工具名与判断原因，不记用户正文、提示词与上游结束说明原文。

**不做**

1. 不给客户端声明了任何函数或内置工具的请求加工具（含 `-online`、协议层映射时丢掉的工具写法（3.1 的 `Tools.Dropped`）、`tool_choice=none`/`required`、OpenAI 旧版 `function_call`）；不替客户端加函数。
2. 不处理 `image_search`、`google_maps` 及其他工具（所有者第②条只要三种）。
3. 交出后（客户端已收到正文、函数调用，或扣住的思考已放出）不改工具；救援轮、核对轮、换号续写轮的工具与交出的第一轮逐字节相同。
4. 不改 `ask_search`、`ask_url`、`finishCallName`、`wrapFinishCall`（改了会让 `off` 时的请求标志、中断记录与工具说明判断变样；缺陷另列 11.R10，本期不修，所有者 12-14 按 12.Q2 推荐另开小改动）。
5. 不改写用户消息、系统提示与历史；不加“已为你打开搜索”之类的提示词。工具包裹的 `full-` 兜底时去掉包裹、改用结束标记，属于现有注入机制（5.5）。
6. 不因自动工具换号；不提高每请求的发送上限（1 次 + 交出前重新生成 2 次；只有上游因自动工具报 400 或搜索额度 429 时另有一次去掉工具的重发，5.8）；不在分不清原因的 429 之后同账号重发；不新增对外错误文案（对外仍只用 official_errors.go 的现有写法，不引入 new-api 自动禁用关键词）。
7. 不碰硬约束清单：`internal/waa`、`chromeauth`、`proxydial*`、`proxyrelay`、`internal/aistudio/runtime_go.go`、`runtime_native.go`、浏览器指纹/TLS/网络形态/WAA 模拟一律不改，`camoufoxnative` 只读，`service.go` 的 `bindingPrompt` 不动（它只拼 Contents，改工具不影响 WAA binding，service.go:255-）。

---

## 2 配置

### 2.1 键名、取值与默认值

| 键 | 取值 | 默认 | 含义 |
|---|---|---|---|
| `AUTO_BUILTIN_TOOLS` | `off` | | 关闭：请求、响应、日志与原先逐字节相同 |
| | `fallback` | | 失败后才开：只做失败兜底（第 5 节） |
| | `early` | **是** | 提前开 + 失败兜底：词表命中时第一次就打开（第 4 节），没提前打开的工具仍按失败兜底 |

- 不分大小写、去首尾空白；空值按默认 `early`（照 `AntiTruncationFailureOrDefault` 的写法，config.go:191-197）。开关式写法（第 13 节合并后整体复查第 10 条：同一组配置的开关都写 true/false，升级时想保持原样很容易写成 `false`，原先会按默认 `early` 打开）：`false`、`0`、`no`、`off`、`disable`、`disabled`、`none` 一律按 `off`，`true`、`1`、`yes`、`on`、`enable`、`enabled` 按 `early`（`NormalizeAutoBuiltinTools` 换成规范写法，保存时写规范写法）。其他值校验失败：写 `.env`、管理页保存时报错 `AUTO_BUILTIN_TOOLS 必须是 off、fallback 或 early（false、0、no、none、disable、disabled 按 off，true、1、yes、on、enable、enabled 按 early）`（`config.AutoBuiltinToolsInvalidMessage`），启动时按默认值启动并在管理页提示（invalid.go 现有做法）。
- 常量：`config.AutoBuiltinToolsOff = "off"`、`AutoBuiltinToolsFallback = "fallback"`、`AutoBuiltinToolsEarly = "early"`；函数 `NormalizeAutoBuiltinTools`、`AutoBuiltinToolsOrDefault`。
- 键在 `configKeys`（config.go:142-148）里排在 `FULL_OUTPUT_WRAP` 之后；`.env` 保存时同样排在它之后。

### 2.2 热更新与每请求快照

- 照 at8a 的套路：`trackedService` 上一个 `atomic.Pointer[string]`（或与抗截断同样的设置结构），启动时静默应用（runtime.go:194-196 旁，`service.setAutoBuiltinTools(cfg.AutoBuiltinToolsOrDefault())`），保存设置时 `hot_config.go` 应用并在变化时写一行（7.2 的 L9）。
- **与 at8a 唯一不同：没有应用过设置（指针为 nil）时按 `off` 处理**（`antiTruncationSettings` 在 nil 时取默认值，long_output.go:135-140，这里不照抄）。生产路径只有 `newTrackedService`（runtime.go:3340）一处构造，启动时必定应用配置（默认 `early`）；app 层带假上游的测试直接写 `trackedService{…}` 字面量（first_event_timeout_test.go:95-100、regeneration_retry_test.go:78-101 等 59 个文件），不经过 `config.Load` 与启动应用，这样它们天然是 `off`：现有测试的预期不变，关闭金样（10.B1）在基准与新代码上用同一个测试文件即可比对。`setAutoBuiltinTools` 的“有变化”判断：之前为 nil 时与 `off` 比较。
- **每个请求在开始时取一份**：`startGenerate` 在 `prepareAntiTruncation`（runtime.go:5394）之后，设置不是 `off` 时给 `request.AutoTools` 赋 `&aistudio.AutoToolsOptions{Early: mode == early}`；`off` 时保持 nil。进行中的请求沿用开始时的那一份，换号、改用其他模型、救援换号都沿用（与 `request.AntiTruncation` 相同，long_output.go:170-178）。
- `GenerateRequest.AutoTools` 用 `json:"-"`，排查记录的“发往上游”参数不变。
- `sameDataConfig`（lifecycle.go:1004-1018）把这一项列为不需重启的字段；`liveFieldsEqual`（hot_config.go:200-230）与抗截断字段一起比较。

### 2.3 与其他配置的关系

| 配置 | 关系 |
|---|---|
| `LONG_OUTPUT_ENABLED`、`ANTI_TRUNCATION_*`、`FULL_OUTPUT_WRAP` | 互不依赖。自动工具对普通请求、`long-`、`full-` 都生效；在抗截断范围内时影响包裹与工具说明的取舍（4.6、6） |
| `ANTI_TRUNCATION_ENABLED=false` 的 `long-`（legacy） | 只做失败兜底，不提前开：legacy 计划遇 Google 工具就不模拟续写（legacy_long.go 的 `newLegacyLongPlan`），提前开会让这类请求失去写到单轮上限后的续写 |
| `REPEAT_PROMPT_NONCE`、客户端 seed、温度 0 | 失败兜底不要求随机后缀（打开工具已改变输入，与加工具说明同理，generate.go:1166-1172）；有后缀时照样换 |
| `ABNORMAL_FINISH_ERROR` | 兜底用完仍失败、客户端什么都没收到时照原规则：默认空回复，开关为 true 时 502（文案不变，“tried N times”含兜底的那次） |
| `ACCOUNT_RPM_LIMIT`、出口限速 | 兜底的重新生成照原规则经 `ReserveRegeneration` 准入（generate.go:1179-1185） |
| `MODEL_FALLBACKS` | 改用其他模型后按目标模型重新判断（3.4） |
| `-online` 后缀 | 带 `-online` 的请求视为客户端已决定工具，不再自动加任何工具（3.1 第 5 条） |

### 2.4 `.env.example` 原文（放在 `FULL_OUTPUT_WRAP` 一段之后）

```
# 自动打开内置工具（默认 early，升级后即生效；想保持原先行为请设 off）：客户端没声明任何函数与内置工具、模型又需要联网搜索、读网页
# 或运行代码时，由网关替请求打开对应的 Google 内置工具（google_search、url_context、code_execution，模型目录支持时才开）。取值：
#   early     提前开 + 失败兜底：最后一条用户消息明确要求联网搜索（“联网搜索”“上网查查”“谷歌一下”“今天有什么新闻”“今天天气怎么样”
#             “search the web”等）、要求打开或总结某个链接、要求运行代码或带算式的计算时，第一次就打开对应工具；没提前打开的照 fallback
#             处理。角色扮演里直接问“今天天气怎么样”这类问题也会打开搜索，以角色扮演为主的部署建议用 fallback
#   fallback  失败后才开：模型去调没开的内置工具而失败（MALFORMED_FUNCTION_CALL、UNEXPECTED_TOOL_CALL）或交出没声明的调用、客户端
#             还没收到任何内容时，同账号打开该工具重新生成。每请求上限不变（1 次 + 交出前重新生成 2 次），但模型先思考再去调工具的
#             请求原来发 1 次就以空回复结束，现在会多发 1-2 次换一个正常回答。为此最后一条消息带“搜、查、最新、新闻、天气、
#             链接、代码、计算”这类字眼的流式请求，思考会晚到正文开始才显示（通常最多晚约 15 秒，以 15 秒后上游的下一个事件为准）；
#             其他流式请求的思考照常实时显示，模型先思考再去调工具时兜不了底（与原先相同）。非流式请求全部兜底，客户端感觉不到
#   off       关闭，请求、响应与日志与原先逐字节相同
# 客户端自己声明了函数或工具、模型名带 -online、tool_choice=none、结构化输出、Omni 等非文本请求不受影响；已经交出内容后不改工具。
# 读网页由 Google 服务器访问消息里的链接；带登录凭据、一次性验证或签名参数的链接不会自动打开。打开后回复带搜索来源或代码执行结果，
# 通常更慢、用量更多；上游可能对联网搜索另有次数限制，额度用完时可能返回 429 让账号进入冷却，看到大量 429 可改 fallback 或 off。
# 不分大小写，写错时按默认值启动并在管理页提示；管理页“服务配置”可改，保存后对新请求立即生效
AUTO_BUILTIN_TOOLS=early
```

### 2.5 README 原文

**配置表一行**（README.md 在 `FULL_OUTPUT_WRAP` 一行之后，README_en.md 对应位置同步英文）：

```
| `AUTO_BUILTIN_TOOLS` | `early` | 自动打开内置工具：客户端没声明任何函数与内置工具、模型需要时替请求打开谷歌搜索、读网页或代码执行（模型支持时）。`early` 提前开 + 失败兜底（最后一条用户消息明确要求联网搜索、打开链接或运行代码时第一次就打开，其余照 `fallback`）；`fallback` 失败后才开（模型去调没开的内置工具而失败、客户端还没收到内容时同账号打开它重新生成，占用交出前重新生成的每请求 2 次）；`off` 关闭（与原先逐字节相同）。升级后默认开启，想保持原先行为请设 `off`。见[自动打开内置工具](#自动打开内置工具搜索--读网页--代码执行)。取值无效时按默认值启动并在管理页提示；保存后立即生效 |
```

**新小节**（README.md 放在模型后缀表与“自动续写与抗截断”之间，`-online` 一行的“效果”栏补一句“`AUTO_BUILTIN_TOOLS` 默认在提示明确要求联网时也会自动打开，见下文”）：

```
#### 自动打开内置工具（搜索 / 读网页 / 代码执行）

**升级后默认开启（`early`）。想保持原先行为，请设 `AUTO_BUILTIN_TOOLS=off`。**

客户端没有声明任何工具时，模型有时仍会去调谷歌搜索、读网页或代码执行（例如提示“网络搜索最新新闻”），上游因为请求里没有这个工具，
以 `MALFORMED_FUNCTION_CALL` 结束、没有正文。本服务默认替这类请求打开对应的 Google 内置工具（`AUTO_BUILTIN_TOOLS`，管理页“服务配置”
可改，保存后对新请求立即生效）：

| 取值 | 行为 |
| --- | --- |
| `early`（默认） | 提前开 + 失败兜底：最后一条用户消息明确要求联网搜索（“联网搜索”“网络搜索”“上网查查”“谷歌一下”“帮我搜索今天的新闻”“今天有什么新闻”“今天天气怎么样”“search the web”“what's the latest news” 等）、打开某个链接（带 http(s) 链接并要求打开、总结、翻译、分析，或整条消息只有链接）、运行代码或带算式的计算（“运行这段代码”“算一下 2 的 100 次方”“run this code”）时，第一次就打开对应工具；没提前打开的照 `fallback`。单独的“搜一下”“最新新闻”“Google it”等含糊写法不提前打开，交给失败兜底 |
| `fallback` | 失败后才开：模型去调没开的内置工具而失败（结束原因 `MALFORMED_FUNCTION_CALL`、`UNEXPECTED_TOOL_CALL`，结束说明里写着 `google_search`、`url_context`、`code_execution` 等名字），或给出了这类没声明的函数调用、代码执行片段，而客户端还没收到任何内容时，在同一账号打开该工具重新生成 |
| `off` | 关闭，请求、响应与日志与原先逐字节相同 |

- **只在这些情况下打开**：客户端没声明任何函数与内置工具（模型名带 `-online` 也算声明了搜索；Gemini 的 `function_declarations`、`google_search` 等 snake_case 工具写法和 `fileSearch` 等本服务不支持的工具、OpenAI 旧版的 `functions`/`function_call`、Anthropic 的工具搜索与 MCP 工具也都算声明过）、`tool_choice` 为空或 `auto`、不是结构化输出（JSON Schema、JSON 模式）、历史里没有函数调用、模型目录支持该工具（搜索、读网页、代码执行分别看目录能力 `google_search`、`browse`、`code_execution`），图片、语音、转写与 Omni 等经 Interaction 生成的模型不打开。只认最后一条用户消息，系统提示里写“你可以联网”不会触发；代码块与行内代码里的词和链接不算；`localhost`、内网地址、图片与音视频链接、YouTube 与 Google 文档链接不算读网页，问“这个网站打不开、报 502”这类排障问题也不算。
- **已知会误开的情形**：词表只收明确的说法，但仍有误开。例如角色扮演里直接问“今天天气怎么样”“现在气温多少”会打开搜索（模型可能去查现实中的天气写进情节）；问“目前热点问题有哪些可以写作文”也会打开。以角色扮演为主的部署建议用 `fallback`（只在模型自己去调工具时才开）。
- **读网页由 Google 访问链接**：打开读网页后，由 Google 服务器去访问消息里的链接（`off` 时不会发生）。带登录凭据（`https://用户:密码@…`）、`token`、`code`、`signature`、`X-Amz-*` 等参数，或路径里有 reset、verify、confirm、unsubscribe、login、oauth、callback 等一次性用途的链接，只要出现在请求里，就不自动打开读网页（提前开与失败兜底都不开）。
- **失败兜底的次数**：每请求上限不变（1 次 + 客户端还没收到内容时重新生成 2 次），兜底占用这 2 次，同一种工具每请求最多打开一次。但要注意：模型先思考、再去调工具的请求，原来发 1 次就以空回复结束，现在会多发 1–2 次来换一个正常回答；每次兜底都能在请求日志与 `regen_*` 标志里数到。有随机后缀时照样换，没有随机后缀（seed、温度 0）也会重新生成（输入已经变了）。兜底那次仍失败时照原规则结束（空回复，或 `ABNORMAL_FINISH_ERROR=true` 时 502）。
- **部分流式请求的思考会晚一点显示**：模型通常先思考、再去调工具，思考一交给客户端就不能再重来。所以开启兜底时，请求没带任何工具、模型又支持至少一种内置工具的：非流式请求先扣住思考到这次生成结束（客户端反正要等全部收齐，感觉不到）；流式请求只在最后一条用户消息带“搜、查、最新、新闻、天气、价格、链接、代码、计算”这类查资料字眼时（完整列表见 [docs/auto-tools.md](docs/auto-tools.md) 4.8）先扣住思考，等正文开始（或这次生成结束）再交出，通常最多晚约 15 秒（以 15 秒后上游的下一个事件为准；超过就照常显示，这次之后不再兜底）。其他流式请求（普通聊天、角色扮演等）的思考照常实时显示，模型先思考再去调工具时兜不了底，照原规则结束（与原先相同）。正文的速度不受影响。
- **已经交出内容后不改工具**：`long-` 写到一半、模型才去调工具时照抗截断原有规则接着写，不中途打开工具（救援轮的工具与第一轮逐字节相同）。
- **打开之后**：OpenAI Chat 与 Responses 的来源为 `annotations`（Responses 不发 `web_search_call` 项，客户端没声明），Gemini 为 `groundingMetadata`，Interactions 不输出来源；Anthropic 入口对自动打开的搜索不输出 `server_tool_use`/`web_search_tool_result` 块、不报告 `server_tool_use.web_search_requests`（不让下游按次计费），有来源时在正文末尾追加 `Sources:` 列表（与 `-online` 搜索没有查询词时的写法相同）——这一行会进入酒馆等客户端的聊天记录；客户端自己声明了 `web_search` 或用 `-online` 时照旧。代码执行的代码与结果在 OpenAI、Anthropic、Interactions 里以 Markdown 出现在正文中（同样进入聊天记录），Gemini 为原生 part。`full-` 打开工具后不用工具包裹、改用结束标记。
- **代价**：搜索、读网页、代码执行要上游多做事，首字更晚，输入与输出 token 更多（搜索结果、网页内容、代码与执行结果计入用量）；上游可能对联网搜索另有次数限制，额度用完时可能返回 429：能认出是搜索额度的，去掉自动工具在同账号重发一次、该模型 30 分钟内不再自动打开；认不出的照原规则让账号进入冷却并换号（本请求之后不再自动打开）。看到大量 429 可改 `fallback` 或 `off`。不想要时设 `off`，或只在需要时用 `-online`。
- **怎么看效果**：请求日志写 `自动打开内置工具 | …`（写法见 [docs/logging.md](docs/logging.md)），请求标志（账本 `req_flags`）记 `auto_search`/`auto_url`/`auto_code`（提前打开）、`regen_search`/`regen_url`/`regen_code`（兜底打开，每个即多发了一次）、`want_search`/`want_url`/`want_code`（模型想调但没打开）、`auto_used`（打开的工具确实用上了）、`auto_off`（上游报错后本请求停用了自动工具）；管理页请求卡片显示“已自动打开：搜索”“重新生成时打开：搜索”“模型想调：搜索（没打开）”“自动工具已停用”等标签。设计细节见 [docs/auto-tools.md](docs/auto-tools.md)。
```

### 2.6 管理页文案原文

放在“抗截断（long- / full-）”分组之后，单独一个 `HelpField`，下拉框（`UiSelect`），`data-testid="settings-auto-builtin-tools"`。

| i18n 键 | 中文 | English |
|---|---|---|
| `settings.autoBuiltinTools` | 自动打开内置工具（搜索 / 读网页 / 代码执行） | Auto-enable built-in tools (Search / URL context / Code execution) |
| `settings.autoBuiltinToolsEarly` | 提前开 + 失败兜底（默认） | Early + fallback (default) |
| `settings.autoBuiltinToolsFallback` | 失败后才开 | Only after a failed call |
| `settings.autoBuiltinToolsOff` | 关闭 | Off |
| `settings.autoBuiltinToolsHelp` | 见下 | 见下 |
| `settings.invalidAutoBuiltinTools` | 自动打开内置工具应为 off、fallback 或 early | Auto-enable built-in tools must be off, fallback or early |

`settings.autoBuiltinToolsHelp` 中文：

```
客户端没声明任何工具、模型又需要联网搜索、读网页或运行代码时，由网关替请求打开对应的 Google 内置工具（模型支持时才开）。升级后默认开启，想保持原先行为请选“关闭”。
“失败后才开”：模型去调没开的工具而失败、客户端还没收到内容时，同账号打开它重新生成。每请求上限不变（1 次 + 交出前重新生成 2 次），但先思考再去调工具的请求原来发 1 次就以空回复结束，现在会多发 1–2 次换一个正常回答；为此最后一条消息带“搜、查、最新、新闻、天气、链接、代码、计算”这类字眼的流式请求，思考通常最多晚约 15 秒显示；其他流式请求的思考照常实时显示（这类请求先思考再调工具时兜不了底）。
“提前开 + 失败兜底”：最后一条用户消息明确要求联网搜索、打开链接或运行代码时第一次就打开，其余照“失败后才开”。角色扮演里直接问天气等也会打开搜索，以角色扮演为主时建议选“失败后才开”。
读网页由 Google 服务器访问消息里的链接，带登录凭据、一次性验证或签名参数的链接不会自动打开。打开后回复会带搜索来源或代码执行结果，可能更慢、用量更多；搜索额度用完时上游可能返回 429 使账号冷却。
客户端自己声明了函数或工具、模型名带 -online、tool_choice=none、结构化输出的请求不受影响；已交出内容后不改工具。保存后对新请求立即生效。
```

English：

```
When the client declares no tools and the model needs web search, a web page or code execution, the gateway enables the matching Google built-in tool for that request (only if the model supports it). Enabled by default after upgrading; choose "Off" to keep the previous behavior.
"Only after a failed call": if the model calls a tool that is not enabled and the call fails before anything reached the client, the request is regenerated on the same account with that tool enabled. The per-request limit is unchanged (1 send + 2 regenerations), but a request where the model thinks first and then calls the tool used to end after 1 send with an empty reply and now takes 1–2 more sends to get a real answer; for streaming requests whose last message mentions searching, news, weather, prices, links, code or calculation, thinking usually shows up at most about 15 seconds later; other streaming requests show thinking in real time (if the model thinks first and then calls a tool, they cannot be retried).
"Early + fallback": the tool is enabled from the first attempt when the last user message clearly asks to search the web, open a link or run code; otherwise as "Only after a failed call". Role-play questions such as asking about today's weather also enable search; prefer "Only after a failed call" for role-play deployments.
URL context lets Google's servers fetch links found in the messages; links carrying credentials, one-time verification or signature parameters are never enabled automatically. Replies then carry search sources or code results, may be slower and use more tokens; when the search quota runs out the upstream may answer 429 and the account cools down.
Requests that declare their own functions or tools, use -online, set tool_choice=none or ask for structured output are not affected; tools never change after content was delivered. Takes effect for new requests after saving.
```

`settings.liveHint` 补“自动打开内置工具”。旧版服务端缺这个字段时按 `early` 显示（与 at8b 的 `antiTruncationFormFields` 做法相同）。

---

## 3 适用条件

### 3.1 条件表

每次尝试（每次 `Client.Generate`）按下表顺序判断，第一条不满足即不打开；唯一的例外是静默的第 5、6 条先于带原因的第 4 条判断：客户端声明过工具（含 `Tools.Dropped`、`-online`、`tool_choice=none`）的非文本请求不写任何原因，任何配置下日志都与 `off` 相同。“不打开原因”只在**提前开的词表命中**或**出现兜底信号**时写进日志（L2、L4），其余情况静默。

| # | 条件 | 依据 | 不打开原因（日志原文） |
|---|---|---|---|
| 1 | `request.AutoTools != nil`（配置不是 `off`） | 2.2 | 不判断、不写 |
| 2 | 不是救援换号接着写（`request.Resume == nil`）；换号接着写时照原请求恢复（3.4） | 安全必测第 7 条 | 不写 |
| 3 | 不经 Interaction 通道（`entry.defaults.InteractionStream && !build` 为假，generate.go:730） | Omni 能力码 {1,25,52,59} 没有工具码（protocol.md:312），runtime.go:5368-5373 已清空工具 | 不写 |
| 4 | 纯文本：不是图片路由，没有 `SpeechConfig`/`TranscriptionConfig`/`ImageConfig`，`ResponseModalities` 只有 TEXT（与 `wrapEligible` 的 nonText 相同，wrap.go:230-233、:242） | 非文本请求与内置工具组合没有证据 | `不是纯文本请求` |
| 5 | 客户端没声明任何工具：`Tools.Functions`、`Tools.Google` 都为空，`Tools.GoogleSearch == nil`，`Tools.Dropped` 为假，`Alias == nil \|\| !Alias.Online`。**按客户端的请求判断**（`applyInitial` 加工具之前），见下“判断时机” | 所有者第②条；`Dropped` 见下 | 不写（客户端自己决定工具） |
| 6 | `ToolConfig.Mode` 为 `""` 或 `"auto"` | 所有者第②条（`none`）；`required`/`validated` 没有函数时选号前已 400（runtime.go:5397-5402 的 `ValidateToolChoice`） | 不写 |
| 7 | 不是结构化输出（`structuredOutput`，continuation.go:334-340：有 `ResponseSchema` 或 MIME 不是 text/plain） | 搜索来源与 JSON 输出的组合在旧模型上不被支持，客户端要的是可解析的 JSON | `结构化输出` |
| 8 | 历史里没有函数调用或函数结果（`toolHistory`，request_flags.go） | 客户端在走自己的工具流程；“历史有调用、当前无声明”再加内置工具没有证据 | `历史里有函数调用或函数结果` |
| 9 | 模型目录有该工具的能力：`google_search`→`google_search`，`url_context`→`browse`，`code_execution`→`code_execution`；按**这次尝试的** `entry.model` 判断。`url_context` 另要求整个请求（系统提示与全部消息的文字 part，去掉零宽字符后）里没有带凭据或一次性参数的链接（4.3 的“敏感链接”） | tool_validation.go:23-31；K5：只在 Build 上有的模型没有工具能力（build.go:1403-1431），协议层的合并目录可能与选中账号对不上；敏感链接见 4.3 | `模型目录没有 <能力名> 能力`；`请求里有带凭据或一次性参数的链接` |
| 10 | 本模型在这个通道上不处于“上游拒绝过自动工具”的记忆期内（400 或搜索额度 429，5.8） | 防止每个请求都多发一次 | `本模型在 <通道> 上暂不自动打开（上游拒绝过，至 15:04:05）` |
| 11 | 本请求没有因上游报错停用自动工具（`AutoToolState.disabled`，5.8） | 3.4；复查意见第 3、15 条 | 不写（停用时已写 L7 或 L10） |
| 12 | 只对提前开：不是抗截断关闭的 `long-`（legacy，generate.go:743） | legacy_long.go 的 `newLegacyLongPlan` | `抗截断关闭的 long- 只做失败兜底` |

说明：

- **`Tools.Dropped`**（新字段，`json:"-"`）：客户端用某种写法声明了工具、协议层映射时却悄悄丢掉（Go JSON 忽略不认识的键）就置真。只多记一个不输出的字段，不改原有映射，`off` 时对外与排查记录逐字节不变。逐个入口核实过（探针用 `go test -overlay` 跑 `internal/api`）：
  - **Anthropic**：`tool_search_tool_*` 与 `*toolset*`（anthropic.go:739-741，现有忽略分支）；顶层 `mcp_servers`（`anthropicRequest` 没有这个字段，复查时补查）：给结构体加 `MCPServers json.RawMessage \`json:"mcp_servers,omitempty"\``，非空数组即置真。
  - **Gemini**：`geminiToolGroup`（gemini.go:304-317）只有 camelCase 字段，`normalizeVariants`（gemini.go:1823-1862）不转换 `tools`，于是官方 REST 也接受的 snake_case 写法（`function_declarations`、`google_search`、`code_execution`、`url_context` 等）与本服务不支持的工具（`fileSearch`、`computerUse` 等）都被丢掉，映射成 functions=0、mode=auto、无错误。做法：给 `geminiToolGroup` **加 `json.RawMessage` 字段**接住这些键——`function_declarations`、`google_search`、`google_search_retrieval`、`url_context`、`code_execution`、`google_maps`、`image_search`、`fileSearch`/`file_search`、`computerUse`/`computer_use`、`mcpServers`/`mcp_servers`、`enterpriseWebSearch`/`enterprise_web_search`、`retrieval`（都带 `omitempty`；该结构体不被重新序列化）。任何一个工具组里这些字段有非 `null` 的值（`function_declarations` 为空数组的照“空声明”不算）就置真。**不用自定义 `UnmarshalJSON`**：探针实测它会把解码出错时的内部错误文字从 `of type api.geminiToolGroup` 变成 `of type api.plain`、字段路径也变（这段文字经 `recordResponseError` 进访问日志与账本），违反关闭时逐字节相同；加 `RawMessage` 字段的写法实测错误文字不变，`internal/api` 全部测试照过。拼错、不在上表里的键仍认不出（11.R14）。
    - **后来的变化**（NB3 工具修复的补充提交）：前 7 个 snake_case 键（`function_declarations`、`google_search`、`google_search_retrieval`、`url_context`、`code_execution`、`google_maps`、`image_search`）改为与 camelCase 照同一规则映射（`mapGeminiTools`），不再置 `Dropped`：SillyTavern 的 Google 源、one-api 的 Gemini 渠道发的联网与函数原先在这里悄悄丢掉。映射出的工具本身就让请求算“客户端声明过工具”，第 5 条照旧静默。只剩 `fileSearch` 起的本服务不支持的工具仍置 `Dropped`。函数声明与搜索选项仍按 `RawMessage` 收下、在映射时解码，camelCase 字段的类型不变，解码出错时的错误文字照旧。关闭金样与敏感性检查里“协议层丢掉的 Gemini 写法”一例相应改用 `file_search`（在 505ba73 里同样是认不出的键，金样逐字节不变）。
  - **OpenAI Chat**：`chatRequest`（openai.go:20 起）没有旧版 `functions`/`function_call` 字段，`functions:[…]`、`function_call:"none"` 映射成 functions=0、mode=auto。做法：加 `Functions json.RawMessage \`json:"functions,omitempty"\`` 与 `FunctionCall json.RawMessage \`json:"function_call,omitempty"\``，`functions` 为非空数组或 `function_call` 为非 `null` 的任何值（含 `"none"`）就置真。
  - **Responses、Interactions、OpenAI `tools[]` 里不认识的 `type`**：照原样报 400（responses.go:566、interaction_input.go:182、openai.go:916），到不了自动工具，不需要处理。
  - **图片模型按目录去掉的工具**：生成服务按这次选中账户的目录行给图片模型（能力码 21、没有视频码 20）去掉接不了的工具时（image_tools.go，在 applyInitial 之前）同样置真，于是第 5 条照旧静默。图片模型本来就不会被自动加工具，置真只是让去掉工具的请求不落到带原因的第 4 条（否则提前开且命中词表时会多写一行“不是纯文本请求”）。
- **空声明**：Gemini 的 `tools: [{"functionDeclarations": []}]`、`tools: [{}]`，OpenAI 的 `tools: []`、`functions: []` 等映射后什么都没有，视为没声明。
- **`-online` 但模型不支持搜索**：`-online` 静默不加（model_alias.go:650），按第 5 条仍视为客户端已决定，不自动加读网页或代码执行。
- **判断时机**：条件 1–8、10、11 是“这次尝试能不能自动打开”的总条件（`autoEligible`），第 9 条按工具逐个判断，得到“可开集合”。两者都在 `applyInitial` 里、**加任何自动工具之前、按客户端的请求**每次尝试算一次，存在这次 Generate 的观察器上（5.3）。之后每次发送重新武装时只重算“可开集合 − 这次发送已带的工具”与剩余重新生成次数，**不再对已加了自动工具的请求重判第 5 条**——否则提前开或兜底开过一种工具后第 5 条不再成立，“提前开了搜索、模型改调代码执行仍兜底”就做不到。换号、改用其他模型是新的尝试，按客户端的请求与新的 `entry.model` 重算。

### 3.2 编码（两个通道）

自动工具一律写进 `Tools.Google`（不设 `GoogleSearch` 选项，不加 `searchHints`，tool_contract.go:218-233），走现有编码，不另写编码器：

- **顺序**：提前开按 `google_search`、`url_context`、`code_execution` 的固定顺序追加；兜底打开的追加在已有自动工具之后。没有证据表明官网对多个内置工具有特定顺序，固定顺序便于金样与排查。
- **Playground**（tools.go:19-83，写在请求第 7 项 wire[6]，generate.go:76-85）：

| 自动工具 | wire[6] |
|---|---|
| `google_search` | `[[null,null,null,[null,[[]]]]]`（与用户现场、`-online` 逐字节相同） |
| `url_context` | `[[null,null,null,null,null,null,null,[]]]` |
| `code_execution` | `[[[]]]` |
| 三种同时 | `[[null,null,null,[null,[[]]]],[null,null,null,null,null,null,null,[]],[[]]]` |

  没有函数声明，`serverSideTools` 不成立，请求仍为 11 项、没有第 14 项（generate.go:48-56、:89-92）。可设分辨率的模型在没有显式工具时 wire[6] 写默认槽 `[[null,null,null,[null,[]]]]`（generate.go:81-83），带了自动工具后改写为上表（与 `-online` 相同）。

- **Build**（build.go:289-363）：`{"urlContext":{}}`、`{"codeExecution":{}}`、`{"googleSearch":{}}`，`googleSearch` 固定排在最后（现有规则）；系统指令不因自动工具追加任何内容（Google 工具、mode=auto 时工具契约为 nil，tool_contract.go:290-292）。
- **安全网**：自动工具加完后再调一次 `validateRequestedTools`（tool_validation.go:5-44，按 `entry.model`）；万一报错（按条件表不会），去掉全部自动工具照原请求发送、写 L2，**绝不因自动工具返回 400**（K5）。

### 3.3 在哪里加（为什么在 aistudio.Generate 而不在协议层）

调研 §7 的三个挂点比较：

- 协议层 `applyModelAlias`：拿不到热配置；协议层按合并目录判断、可能与选中账号对不上；会把自动工具写进 app 层的请求，`FallbackTargetUnsupported`（aistudio/model_fallback.go:239-254）与 `RetargetGenerateRequest` 都要跟着改，`RequestFlags` 的 `no_tools`/`google` 也会在 `off` 之外的含义上变样。不选。
- app 层 `startGenerate`：有热配置，但同样拿不到这次尝试的 `entry.model`。只在这里**取快照**（2.2）。
- **`Client.Generate`**（选定）：`validateRequestedTools`（generate.go:703）之后能拿到这次尝试的 `entry.model` 与通道，也在包裹决定（:763）与结束标记（:765）之前，兜底所需的重新生成循环也在这里。

具体位置：generate.go:703 之后、`ignoreOmniSystemPromptBeforeSend`（:717）与 `truncateRequest`（:720）之前，调用 `request = auto.applyInitial(ctx, request)`（4.6、3.4），使截断计数、续写计划的 planInput（:750）、包裹判断、`reportSentInput`（:767）都看到带工具的请求。为此 `interaction`（:730）提前到 :703 之后算。

### 3.4 什么时候判断、换号与换模型怎么重算

- **每次尝试独立判断**：可开集合、词表命中都按这次的 `entry.model` 与请求重新算。
- **每请求状态** `AutoToolState`（新，挂在 ctx 上，在 `generateWithRetry` 里与同因护栏一起建，runtime.go:5518；没有挂时每次 Generate 各建一份）：记“兜底打开过的工具（按顺序）”、“已写过的每请求一行日志”、“本请求已用过去掉自动工具的那一次重发”（`fallbackUsed`，400 与搜索额度 429 共用）、**`disabled`（本请求停用自动工具）**。之后的尝试（换号、改用其他模型）在 `applyInitial` 里**一开始就带上兜底打开过的工具**（这次的模型支持时；不支持时跳过并写 L2）。
- **`disabled`**：上游因自动工具报错（5.8：400 退路触发、搜索额度 429 退路触发、分不清原因的 429/5xx）时置真，**先置真，再改请求与重发**。置真之后本请求的所有尝试与发送（同一 Generate 之后的发送、换号、改用其他模型）：`applyInitial` 不加任何自动工具（也不加兜底打开过的），观察器不武装（不扣思考、不截调用），条件表第 11 条不满足；同一 Generate 里下一次发送若还带着自动工具，发送前去掉（只在还没交出时发生）。救援换号接着写（`Resume`）不受影响，仍照 `ResumeState.autoTools` 原样恢复（续写各轮的工具与之前逐字节相同，安全必测第 7 条）。
- **改用其他模型（MODEL_FALLBACKS）**：app 层的请求里从来没有自动工具，`RetargetGenerateRequest` 与 `FallbackTargetUnsupported` 不用改，也不会因为自动工具把目标误判为不支持（调研 §1 的风险由挂点选择消除）；目标模型的那次尝试按目标目录重新判断提前开与可开集合。
- **救援换号接着写**（`request.Resume != nil`，第 7 步）：`ResumeState` 新增 `autoTools []string`，在建状态处记下本次 Generate 自动打开的工具；`restoreInjection`（resume.go:168-176）之前按原顺序原样加回，**不按新账号重新判断**——续写各轮的工具与之前各轮逐字节相同（安全必测第 7 条）。

### 3.5 已知不兼容组合的处理

| 组合 | 处理 | 理由 |
|---|---|---|
| 结构化输出 | 不开（第 7 条） | 见条件表 |
| `google_maps` 与读网页/代码执行 | 不会出现（客户端没声明任何工具） | tool_validation.go:37-39 |
| 工具包裹的 `full-` | 提前开：包裹判断看到 Google 工具，按 `wrapEligible` 第 5 条（wrap.go:252-254）不包裹，改用结束标记；兜底：去掉包裹再开（5.5） | `final` 的 ANY 模式与内置工具同开没有证据（anti-truncation.md 3.6.9） |
| 抗截断关闭的 `long-` | 只兜底 | 2.3 |
| 官网续写计划（能力码 91） | 照常开（`-online` 现在也这样组合），列为待实测（11.R6）；标记核对与结尾核对轮（按模拟续写发）带着同样的工具 | 计划不依赖工具（continuation.go:269-319） |
| Build 独有模型 | 不开（目录没有能力） | K5 |
| 原生预填充（以模型轮结尾） | 照常开 | 预填充与工具无关；不包裹的原因另算（wrap.go:261） |

---

## 4 提前开

### 4.1 看哪些文字

- **只看最后一条用户消息**的文字 part（`lastUserText`，request_flags.go 同名函数，不含思考），**不看系统提示**：长预设里“你可以联网”“实时翻译助手”“可以浏览网页”很常见（survey-behaviour §4：系统提示参与时这些都会触发），用来决定“提前开”误报太高。最后一条是“继续”而前面要求过联网时不触发——交给失败兜底。
- **预处理**（顺序执行）：
  1. 去掉零宽字符 `U+200B U+200C U+200D U+FEFF`（随机后缀就是零宽字符串，duplicates.go:360-372，不能影响整词边界与链接识别），并把排印撇号 `’`、`‘` 换成直撇号 `'`（iOS 等输入法默认输入排印撇号，词表里的 `what'?s`、`today'?s` 只认直撇号；合并后复查第二轮第 3 条）；
  2. 去掉围栏代码块（```` ``` ```` 到下一个 ```` ``` ```` 或结尾）与行内代码（`` `…` ``），代码里的词与链接不算；
  3. 超过 2000 个字符时只看开头 500 与结尾 500 个字符（贴进来的长文档、长角色卡里的词不算，指令通常在开头或结尾）。
- **只返回类别**，不返回命中的文字；日志、标志、中断记录都只写类别名。

### 4.2 搜索类（打开 `google_search`）

**原则：提前开只收明确意图**。第一稿的“搜一下”“帮我/去 + 搜”、句首“搜”、不带疑问的时效词、英文 `check online`/`google it`/`what's the weather` 在角色扮演与编程问答里误报很多（复查实测：“今天天气真好啊”“我们去搜刮一下战利品”“去搜查那间屋子”“搜狗输入法怎么卸载”“搜索二叉树的时间复杂度”“Check the web console for errors”“Google it yourself, dummy!”等都会命中）。误报的代价不只是多一点用量：搜索打开后模型可能在角色扮演里去搜现实信息写进情节，首字更晚。所以这些写法改为只走失败兜底（模型真去调搜索时才开），用户现场“网络搜索最新新闻”由 S1b 覆盖，不受影响。

类别名：`联网/搜索类词语`（S1、S1b、S1c、S3、E1）与 `时效信息类词语`（S4、S5、E2、E3）。正则为 Go RE2 原文（附录 B 的探针 `autotools/triggers2/` 逐条测过）：

```go
// 排除后缀（S1、S1b、S3 共用，作为该式的第 3 组）：搜索引擎、搜索功能等名词，以及“查到/找了/搜过”等叙述
const searchNounExclude = `(引擎|算法|功能|框|栏|结果|接口|服务|优化|排名|技术|系统|模块|组件|api|API|课|费|速|到|了|过|不到)?`
// S1 联网动作：联网/上网/网上/网络上/互联网上/谷歌/百度/必应 + 搜/查/找/检索
`(?i)(联网|上网|网上|网络上|互联网上?|谷歌|google|百度|必应|bing)\s*(搜索|搜一搜|搜一下|搜搜|搜下|搜|查一查|查一下|查查|查找|查询|查|检索|找一下|找找|找)` + searchNounExclude
// S1b 网络/在线只配强动词
`(网络|在线)\s*(搜索|搜一下|搜一搜|检索)` + searchNounExclude
// S1c 点名搜索引擎 + 一下
`(?i)(谷歌|google|百度|必应|bing)\s*一下`
// S3 请求式搜索：只认“帮我/请/麻烦/替我/给我 + 搜索/检索”（单字“搜”有搜身、搜查、搜刮等实义，不收；“去搜”不收）
`(帮我|帮忙|请你?|麻烦你?|给我|替我)\s*(搜索|检索)` + searchNounExclude
// S4 带疑问的时效问题：时间词 + 不超过 6 个非标点字符（第 2 组）+ 时效名词，且第 2 组里有“有什么/有哪些/有啥/什么/哪些”，
//    或名词后 6 个字符内有疑问词或问号（第 4 组）
`(最新|今天|今日|明天|昨天|本周|这周|最近|近期|当前|目前|现在|实时)([^\s，。！？、,.!?;；:：]{0,6}?)(新闻|资讯|头条|热点|热搜|大事|天气|气温|股价|汇率|油价|金价|币价|比分|赛果|票房)([^\n，。！,.!]{0,6}?(怎么样|如何|多少|几度|是什么|是多少|有哪些|有什么|是啥|吗|呢|？|\?))?`
// S5 明确的查找动作 + 时效名词：查一下/搜一下/搜索… + 8 个字符内的时间词 + 时效名词
`(查一下|查查|查询|搜索|搜一下|搜搜|找一下)[^\s，。！？]{0,8}?(最新|今天|今日|最近|近期|当前|目前|现在|实时)[^\s，。！？]{0,6}?(新闻|资讯|头条|热点|热搜|大事|天气|气温|股价|汇率|油价|金价|币价|比分|赛果|票房)`
// E1–E3 英文（整词）：search/look up + web/internet/online 一律算；check/browse + web/internet/online 只在后面紧接 for/about 或句末时算；
//    时效新闻只认提问或要求的形式；天气、股价、汇率只认 what's/how's + 名词 + 时间词
`(?i)\b(search|look\s+up)\s+(the\s+)?(web|internet|online)\b|\blook\s+(it|this|that)\s+up\s+online\b|\b(check|browse)\s+(the\s+)?(web|internet|online)\s*(for\b|about\b|[.!?]|$)|\b(what'?s|what\s+(is|are)|any|tell\s+me|give\s+me|show\s+me|find|get\s+me)\s+(the\s+)?(latest|today'?s|current|recent|breaking)\s+(news|headlines)\b|\b(what'?s|what\s+is|how'?s|how\s+is)\s+(the\s+)?(weather|forecast|temperature|stock\s+price|exchange\s+rate)\b[^.!?\n]{0,30}\b(today|now|tomorrow|this\s+week)\b`
```

- 带排除组的 S1、S1b、S3 用 `FindAllStringSubmatchIndex` 逐处检查：排除组有值的那一处不算，其他处照算（“你搜索引擎用的什么”“实现网络搜索功能”“网上查到的资料说……”“我在网上找了很久”都不触发）。S4 同样逐处检查第 2、4 组。
- 改为只走失败兜底（不提前开）：单独的“搜一下”“搜索一下”“搜一搜”“帮我搜/去搜”、句首“搜索 X”、不带疑问的“最新新闻”“今天天气不错”、英文 `google it`、`check online later`、`latest news about X`、`what's the weather like`。
- 故意不收：单独的“检索”“实时”“最新消息”“browse”“real-time”“web search”（现有 `ask_search` 的误报来源，survey-behaviour §4）；价格类“现在比特币多少钱”（“现在的价格策略”之类误报难排除）——这些交给失败兜底。
- 仍会误开的已知情形（README 写明）：角色扮演里直接问“今天天气怎么样”“现在气温多少”；“目前热点问题有哪些可以写作文”。这些是带疑问的时效问题，与真实需求无法从文字上区分。

### 4.3 读网页类（打开 `url_context`）

类别名：`网页链接`。

**为什么要格外小心**：打开 `url_context` 后，由 Google 服务器去访问用户贴在消息里的链接，这是 `off` 时不会发生的外部访问。带登录凭据、令牌或签名的链接会被第三方取走，一次性的验证、重置、退订链接会被访问并消费掉。所以先定义“敏感链接”，只要请求里出现，就**既不提前开、也不兜底开** `url_context`（条件表第 9 条）。

**敏感链接**（满足任一；宁可错杀，多认出的只会让读网页不打开）：

- 带 userinfo（`https://用户:密码@主机/…`，`url.Parse` 后 `User != nil`），或解析失败；
- 查询串、片段（`#` 之后）里有凭据类的键：**手工**按 `&` 与 `;` 两种分隔符切开（`url.Query()` 会整对丢掉含 `;` 的参数），片段另把 `?` 也当分隔符（哈希路由 `#/verify?code=123456`、`#/oauth/callback?code=abc` 里 `?` 之后才是参数），键逐个 `url.QueryUnescape`，解码出错一律算敏感；路径各段里 `;名=值` 的键（`;jsessionid=`）同样查；
- 键按 `[`、`]` 拆成若干段（下标里的名字同样查：`user[password]`、`data[access_token]`、`oauth[token]`、`[token]` 都算，`fields[]`、`fields[name]` 不算；合并后复查第二轮第 5 条，原先去掉下标只看前面的名字），任一段改小写、去掉 `-`、`_`、`.` 后按集合比较：`token`、`accesstoken`、`idtoken`、`refreshtoken`、`authtoken`、`oauthtoken`、`privatetoken`、`sessiontoken`、`code`、`key`、`apikey`、`accesskey`、`accesskeyid`、`secretkey`、`privatekey`、`authkey`、`secret`、`clientsecret`、`sig`、`signature`、`hmac`、`auth`、`authorization`、`session`、`sessionid`、`sid`、`jsessionid`、`phpsessid`、`password`、`passwd`、`pwd`、`pass`、`otp`、`ticket`、`jwt`、`credential`、`credentials`、`expires`，以及一次性验证码 `authcode`、`authorizationcode`、`verificationcode`、`verifycode`、`smscode`、`otpcode`、`mfacode`、`passcode`、`confirmationcode`、`activationcode`、`resetcode`（合并后复查第三轮第 1 条顺带补上；不按 `code` 后缀比较，否则 `zipcode`、`countrycode` 也算）；或按后缀 `token`、`secret`、`signature`、`password`、`passwd`、`apikey`、`sessid`、`sessionid`、`credential(s)`；或按前缀 `xamz`、`xgoog`（`X-Amz-*`、`X-Goog-*`）。所以 `accessToken`、`access-token`、`auth_token`、`client_secret`、`clientSecret`、`refreshToken`、`session_id`、`x-api-key`、`userPassword` 都算（第 13 节合并后整体复查第 9 条）；
- 路径或片段（解码后与原样各查一次）含 `(?i)(reset|verify|verification|confirm|activate|activation|unsubscribe|magic|login|signin|sign-in|callback|oauth|password)`（子串匹配：`/blog/how-to-reset-router` 也算；片段是哈希路由时 `#/verify`、`#/oauth/callback` 同样是一次性用途，页内锚点 `#login` 也会被认成敏感，宁可错杀）。

**取链接**：敏感检查**不借用**提前开的 `autoURLPattern`（它遇 ASCII 的 `[ ] ( ) ' { }` 就截断，截断之后的 `access_token` 看不到，IPv6 字面量取不出来；第 13 节合并后整体复查第 7 条），另用宽松提取式 `(?i)(?:https?://|\bwww\.)[^\s\p{Z}<>，。！？；：、（）【】「」『』《》“”‘’]+`：从 `http(s)://` 或 `www.` 起到空白、尖括号或中文标点为止，ASCII 的圆括号、方括号、花括号与引号不截断（`fields[]=name&access_token=`、`report(1).pdf&token=`、`q='a'&token=`、`http://[2001:db8::1]/reset?token=` 都取得到完整链接）；不带协议的 `www.` 按 `http://` 解析；先把 JSON 转义的 `\/` 还原成 `/`、`\u0026` 还原成 `&`（`\u003d`、`\u003f`、`\u0023` 同样还原成 `=`、`?`、`#`；预设里贴的 JSON，Go 的 `json.Marshal` 默认把 `&` 写成 `\u0026`，合并后复查第二轮第 5 条）；不还原 `\u003c`、`\u003e`（还原成尖括号会让提取式提前截断）。宽松提取式会把紧挨着的几个链接取成一段（紧凑 JSON 数组 `["…/a?x=1","…/cb?token=…"]`、相邻的 Markdown 链接 `[a](…?x=1)[b](…?token=…)`、逗号连写），后面链接的键与路径都落进第一个链接某个参数的值里、认不出：所以段内每个 `http(s)://` 或 `www.` 起点再各取一次子串分别检查（查询值里嵌着的跳转链接 `?next=https://…/cb?token=…` 同样单独检查）；最后再按提前开的 `autoURLPattern` 在只去掉零宽字符的原文上取一遍（与改动前的取法相同），保证不比改动前少认（例如只带键、紧接引号或括号收尾的 `"…?x=1&token"`，宽松提取式会把引号算进键名）。两遍都只往“多认”方向走（合并后复查第三轮第 1 条：只用宽松提取式时，上面三种写法比 `e2b2931` 少认）。提前开的命中逻辑（可用链接、意图、排障）不变。

敏感链接的检查范围是**整个请求**：系统提示与全部消息的文字 part（去掉零宽字符，代码块里的也算，因为模型同样看得到），不只是最后一条用户消息。提前开时在词表命中后检查，兜底时在信号指向 `url_context` 时检查；命中时写 L2 或 L4（原因 `请求里有带凭据或一次性参数的链接`）并补 `want_url`。

**提前开**同时满足：

1. 最后一条用户消息（4.1 预处理后）里有可用链接：`(?i)https?://[^\s<>"'()（）\[\]【】{}，。！？；、]+`（遇中文标点与括号截止，末尾的 `.,;:!?` 去掉），且：
   - 不是 Markdown 图片 `![…](链接)`；
   - 不是敏感链接；
   - 主机不是 `localhost`、`*.localhost`、`*.local`、`*.internal`、`*.lan`、不带点的主机名，也不是回环、私网、未指定、链路本地 IP；
   - 主机不是 `youtube.com`、`youtu.be`、`drive.google.com`、`docs.google.com` 及其子域（读网页工具不读视频与 Workspace 文件）；
   - 路径不以图片、音视频扩展名结尾：`(?i)\.(png|jpe?g|gif|webp|bmp|svg|ico|avif|heic|mp3|wav|ogg|flac|m4a|mp4|mov|webm|mkv|avi)$`（PDF 保留，读网页能读）。
2. 去掉链接后的文字**没有排障迹象**：`(?i)(打不开|报错|错误|出错|失败|无法访问|访问不了|进不去|超时|挂了|\b[45]\d\d\b|\berror\b|\bbroken\b|\bdown\b|\btimeout\b|\bnot\s+working\b)`（“这个网站 https://… 打不开，报 502”“…/api/v1 文档里的 401 是什么意思”是在问故障，不是要读内容）。
3. 并且有阅读意图：去掉链接后的文字命中
   `(?i)(打开|访问|看看|看一下|看下|读一下|读读|阅读|总结|概括|摘要|归纳|翻译|分析|解读|讲讲|说说|介绍一下)|(这篇|这个|该)(文章|网页|页面|帖子|博客|文档)?\s*(讲了|说了|写了|讲的|说的|主要|内容)|\b(open|visit|read|summari[sz]e|translate|analy[sz]e|explain|review|check\s+out|look\s+at|tl;?dr)\b`，
   **或者**整条消息去掉链接、空白与标点后什么都不剩（只发了链接）。第一稿里单独的名词（网站、链接、页面、文档、博客等）不再算意图（“我的博客 https://… 你觉得名字好吗”不触发）。

与 `ask_url` 的差别：`ask_url` 只要有 http(s) 链接就算（survey-behaviour §4：“`http://localhost:8080` 报错”“API 地址 …/v1”“图片链接”都误报），这里加了敏感链接、主机、扩展名、排障与意图五道过滤。不带协议的 `example.com/a` 不算（误报面太大）。主机名解析到内网的公网域名（如 `*.nip.io`）不额外处理：访问发生在 Google 一侧，不涉及本服务的网络。

### 4.4 代码类（打开 `code_execution`）

类别名：`运行代码/计算类词语`。满足其一：

```go
// C1 运行代码（第 5 组为排除后缀：后面紧跟“时/报错/权限/会”等是在排障或提问，这一处不算）；宾语为代码、脚本、python
`(?i)(运行|执行|跑一下|跑跑|跑下|跑一跑)\s*(一下)?\s*(这段|这个|下面的?|以下的?|上面的?|我的)?\s*(代码|脚本|python)(时|的时候|报错|出错|失败|权限|会|后|出现|一直|总是|很慢|太慢)?`
// C1' 宾语为“程序”时要求明确的指代（这段、下面的、以下的、上面的、我的；不收可选的“这个”与没有指代的写法：科幻、赛博设定角色扮演里的
//     “AI，执行程序！”“他运行这个程序”是叙述，第 13 节合并后整体复查第 2 条）；第 5 组同样为排除后缀
`(运行|执行|跑一下|跑跑|跑下|跑一跑)\s*(一下)?\s*(这段|下面的?|以下的?|上面的?|我的)\s*(程序)(时|的时候|报错|出错|失败|权限|会|后|出现|一直|总是|很慢|太慢)?`
// C2 用代码算；C3 英文（宾语为 program 时同样要求 my、(the) following/below/above，不收 this、the：“Run the program, Jarvis.”是叙述）
`(?i)(用|写)\s*(python|代码|程序)\s*(来|帮我)?\s*(算|计算|求|统计|画|绘制|模拟|验证)|\b(run|execute)\s+(this|the|my|(the\s+)?(following|below|above))\s+(code|script|snippet|python)\b|\b(run|execute)\s+(my|(the\s+)?(following|below|above))\s+program\b|\buse\s+(python|code)\s+to\b`
```

或者“计算请求 + 算式”同时出现：

```go
// 计算请求（第 2 组为排除后缀：计算机、计算器、计算量、计算力不算）
`(?i)(算一下|算算|计算一下|帮我算|帮我计算|精确计算|计算|求值|\bcalculate\b|\bcompute\b|\bevaluate\b)(机|器|量|力)?`
// 算式：二元运算两侧都要有数字，“-”与“%”不单独算（“第1-2章”“95%”“3000-3500”“2024-12-14”都不是算式）
`(?i)\d\s*(\*\*|[+*/×÷^])\s*\d|\d+(\.\d+)?\s*(次方|次幂|的阶乘|阶乘|开方|平方根|立方根)|\d+\s*(乘以|除以|加上|减去|\bmod\b)\s*\d|\d+\s*的\s*\d+\s*次(方|幂)|(sqrt|factorial|log)\s*\(?\s*\d`
```

“写一个计算器程序”“计算机网络第1-2章重点”“计算机专业就业率 95% 是真的吗”“这段代码的时间复杂度怎么计算”“运行时间太长怎么办”“运行程序时报错了 permission denied 怎么办”“执行脚本时权限不够”“运行这个程序会输出什么”“AI，执行程序！”“他运行这个程序”“Run the program, Jarvis.”都不触发；“运行这段程序”“跑一下我的程序”“run the following program”照常触发（附录 B）。

### 4.5 误报控制小结

| 手段 | 作用 |
|---|---|
| 只看最后一条用户消息、不看系统提示 | 去掉长预设带来的大部分误报 |
| 去掉代码块、行内代码、零宽字符；长消息只看首尾 | 贴进来的代码、文档、角色卡不触发 |
| 只收明确意图：中文要“联网/上网/谷歌 + 搜/查”“帮我 + 搜索”或带疑问的时效问题，排除“查到/找了”等叙述；英文只认 search the web、提问形式的新闻与天气 | “搜一下”“搜刮/搜查/搜身/搜狗”“今天天气真好啊”“搜索引擎优化”“网络搜索功能”“Check the web console”“Google it yourself”不触发 |
| 链接要过敏感链接、主机、扩展名、排障、意图五道过滤 | 带令牌或一次性用途的链接、报错日志里的本机地址、API 地址、图片链接、“网站打不开”不触发 |
| 代码类要“运行 + 代码”（排除“运行时报错”）或“计算 + 两侧都有数字的算式” | “计算机”“运行时间”“第1-2章”“95%”不触发 |
| 误报语料回归（10.L1） | 角色扮演样例误报必须为 0，编程样例不超过写死的上限 |
| 误报的代价仍在 | 打开搜索后由模型决定搜不搜，但可能在角色扮演里去查现实信息；用 `auto_used` 统计“打开了却没用上”的比例，据此调词表（7.3）；README 写明已知误开情形，建议以角色扮演为主的部署用 `fallback` |

### 4.6 打开之后的影响

`applyInitial` 在这次尝试里依次：①救援换号时原样恢复（3.4）并返回；②按客户端的请求算总条件与可开集合（3.1“判断时机”），存进这次 Generate 的观察器，不满足总条件时返回；③加上 `AutoToolState` 里兜底打开过、这次模型支持的工具（`url_context` 另查敏感链接）；④模式为 `early` 且不是 legacy `long-` 时跑词表，命中且在可开集合里的工具按固定顺序追加；⑤`validateRequestedTools` 安全网；⑥写 L1/L2、补标志。之后：

- **工具包裹**（`full-`）：`applyWrapDecision`（generate.go:763）看到 Google 工具，按 wrap.go:252-254 不包裹，写现有的 `工具包裹 | 不包裹：带 Google 内置工具`，改由 `applyEndMarker` 加结束标记（与 `full-` 加 `-online` 现在的行为相同）。
- **结束标记**：`long-` 与不包裹的 `full-` 照常加 `[[END]]` 规则；自动工具不改变是否加标记。
- **工具说明**（3.14.1）：请求已有工具，`requestNoTools` 为假（tool_unavailable_hint.go:153-158），“本次没有可用工具”两段说明不会再加；模型调用了没开的其他工具时按现有规则加第三段“只能使用本次请求里声明的工具”（事实成立：发往上游的请求里只有这些工具）。带工具时的迹象只有：没声明的函数调用 Part、没开的代码执行片段、`finishCallName` 取得出且没声明的名字、`unexpected_tool_call` 而取不出名字（tool_unavailable_hint.go:110-125）。**新写法 `call:名字{…}` 因 `finishCallName` 未改（只认 `print(名字(`，interrupt_record.go:354，11.R10）取不出名字，配 `malformed_function_call` 时不算带工具时的迹象，不加第三段**；旧写法 `print(code_execution(…))` 或幽灵 `code_execution` 函数调用 Part 才加。
- **legacy `long-`**：不提前开（条件 12）。
- **“要求联网但没开工具”日志**（`noteAskSearchWithoutTools`，tool_unavailable_hint.go）：**只在本请求真的自动打开了搜索**（请求标志有 `auto_search` 或 `regen_search`；原句“截断后的重试会加工具说明”“模型名加 -online 可开启”这时不准确）**时不写**，否则照 `off` 的原文写（第 13 节合并后整体复查第 6 条；原先按“总条件成立、`google_search` 在可开集合里”就不写，`fallback` 或 `early` 没命中词表时日志不写、标签与诊断却照样算“要求联网但没开工具”）。**管理页标签与 `diag_truncation.sh` 与这一行同一口径**（所有者 12-17 定，第 13 节“所有者 12-17 的两处决定”；合并后复查第三轮第 2 条时那两处按任意 `auto_*`/`regen_*` 排除，与日志有出入）。日志除了上面“自动打开了搜索不写”，还有 `noteAskSearchWithoutTools` 本身的前提：发出去的请求没开任何工具（`requestNoTools`）；提前打开的工具在这之前已写进 `Tools.Google`，所以提前打开了读网页或代码执行（`auto_url`、`auto_code`）时日志同样不写。三处的共同口径：提前打开过任何工具（`auto_search`、`auto_url`、`auto_code`：发出去的请求已带工具）或兜底打开过搜索（`regen_search`）时日志不写、标签不显示、诊断不计；只兜底打开了读网页或代码执行（`regen_url`、`regen_code`：第一次发送没带工具），或只有 `auto_used`、`auto_off` 时日志照写、标签照常显示、诊断照常计（`TestAutoToolAskSearchNote` 锁住日志这一侧：`early` 提前打开读网页、代码执行不写，提前打开读网页后上游 400、同账号去掉工具重发也不写，`off` 下同样的提示照写）。罕见例外（一个请求有多次尝试，日志按每次尝试发出去的请求判断，标签与诊断按整个请求的标志判断）：之前的尝试提前打开过读网页或代码执行、之后的尝试没再带上（停用后换号、`MODEL_FALLBACKS` 改用不支持该工具的模型、两次尝试之间别的请求写了拒绝记忆、换到 Build 通道等），之后的尝试会写这一行，标签与诊断仍按 `auto_url`/`auto_code` 排除；反过来之前的尝试没带工具（拒绝记忆期内、换模型前的模型不支持）写了这一行、之后的尝试才提前打开的，同样日志有、标签没有。做法：这次尝试的总条件成立、`google_search` 在可开集合里（搜索可能由自动工具接手）时，Generate 留到这次结束（发送阶段就失败返回之前、解码 goroutine 退出之前）再看本请求是否自动打开过搜索（`autoSearchOpened`：标志，或这次发送、每请求状态里带着自动加的 `google_search`），没有打开就照原文写；`off` 时，以及客户端声明过工具（含 `Tools.Dropped`、`tool_choice=none`、`-online`）、结构化输出、历史有函数调用、拒绝记忆期内、本请求已停用、模型不支持搜索等自动工具不会接手搜索的请求，当场决定：本请求之前的尝试已自动打开过搜索（提前打开后被上游拒绝、首事件超时或分不清原因的 429 而停用并换号，标志已有 `auto_search`）时同样不写，否则照原样写（`off` 时没有这些标志，与原先逐字节相同；合并后复查第二轮第 2 条）。每请求最多一行（换号、救援换号接着写共用同因护栏的记录）；第一次尝试结束时已经写了、换号后的尝试才兜底打开搜索的，已写的一行不撤回（罕见，日志里那一行之后会有 L3）。调用点 generate.go 的 `noteAskSearchAtExit`。
- **请求标志**：`no_tools`、`google`、`ask_search`、`ask_url` 仍描述**客户端的请求**（`RequestFlags` 在 runtime.go:5389 计算，那时还没有自动工具），另补 `auto_*`（7.3）。

### 4.7 为什么另写词表、不改 `ask_search`

- `ask_search` 的结果写进 `req_flags`、3.14.3 的日志、管理页“要求联网但没开工具”标签与 `diag_truncation.sh` 的统计；改它，`off` 时这些都会变，违反“关闭时逐字节相同”（K2）。
- 两者用途不同：`ask_search` 是观测（宁多勿漏、只记标志），提前开是动作（要准）。

### 4.8 扣住思考的提示词表（只决定流式请求扣不扣思考）

所有者 12-14 拍板（12.Q4）：流式请求只在“像要查资料”时扣住思考（5.3），普通聊天、角色扮演的思考照常实时显示。这个表**不打开任何工具**，只决定 5.3 的思考扣住在流式请求上是否生效；非流式请求不看它（一律扣，客户端无感）。

- **看哪些文字**：同 4.1，只看最后一条用户消息；预处理只做 4.1 的第 1、3 步（去零宽字符、排印撇号换成直撇号；超过 2000 字只看首尾各 500 字），**不做第 2 步**：代码块与行内代码保留，消息里有围栏代码块（```` ``` ````）本身就算命中（用户贴代码时模型可能想运行它）。
- **取向**：只收与“搜、查、最新消息、新闻、天气、价格、多少钱、链接、代码、计算”对应的明确说法（所有者 12-14 拍板的口径：普通聊天、角色扮演的思考照常实时显示）。不收单独的“今天、现在、目前、最近”等高频时间词；英文不收会在角色扮演叙述里大量出现的裸词（run、code、script、web、online、browse、look up、price(s)、score(s)、news、weather、search 单独出现，如“I run my fingers”“I look up at her”“spider web”“dress code”），只收 search the web/online、look it up、latest news、weather today、what is / how's the weather 这类短语与带请求语气的 can/could/would/will you、please + search for、look up（后面不是 at）；中文不收单独的“执行”“运行”、“上网”“网上”（后面跟着看看、有没有、有什么、有哪些时算）（“执行任务”、预设尾巴“请严格执行”）；裸算式（状态栏的 3/4、35/100）不单独算（第 13 节合并后整体复查第 1 条）。误报的代价是这次流式请求的思考晚一点显示（最多约 15 秒，上游停顿时更久）；漏报的代价是这次请求先思考再调工具时兜不了底，与现状相同。
- **在哪里算**：`applyInitial` 里按客户端请求算一次（与总条件、可开集合同时，3.1“判断时机”），结果存在观察器上；只返回类别名 `查资料类字眼`，日志与标志不写命中的文字。
- **命中任一即算**（Go RE2 原文）：

```go
// H0 提前开的三类词表（4.2–4.4）任一命中（fallback 模式下不据此打开工具，但算提示）
// H1 搜索与联网动作（单字“查”有检查、调查、查看等实义，不收；单字“搜”收，但搜查、搜刮、搜身、搜肠刮肚、搜寻、搜罗、搜集是叙述，不算；单独的“上网”
//    “网上”“互联网”不收，后面 4 个字符内跟着看看、看一下、有没有、有什么、有哪些时算）；英文只收短语，另收带请求语气的 can/could/would/will you、
//    please + search for、look up（后面不是 at：“Could you look up at me?”是叙述）
`(?i)(搜([^查刮身肠寻罗集]|$)|检索|帮我查|联网|(上网|网上|互联网上?)[^。！？\n]{0,4}?(看看|看一下|有没有|有什么|有哪些)|谷歌|百度|必应|\bgoogle\b|\bbing\b|\bsearch\s+(the\s+)?(web|internet|online)\b|\bsearch\s+(it|this|that)\s+up\b|\b(look|check)\s+(it|this|that)\s+up\b|\blook\s+up\s+(online|on\s+the\s+(web|internet))\b|\bweb\s+search\b|\bgo\s+online\s+to\s+(search|check|find|look)\b|\b((can|could|would|will)\s+you|please)\s+(please\s+)?(search\s+for|look\s+up\s+([^a\s]|a\s|a[^t\s]|at\S)))`
// H1b “查一下”等前面不是检、调、审、排、核、盘、复、普、抽（“检查一下”“调查”不算；叙述的“查到”不收）
`(?:^|[^检调审排核盘复普抽])(查一下|查一查|查查|查询|查找)`
// H2 时效信息：中文信息名词单独出现即算；英文只收短语（latest news、weather today、what's/what is/how's/how is the weather、stock price、exchange rate 等）
`(?i)(新闻|资讯|头条|热搜|热点|快讯|天气|气温|预报|股价|股市|汇率|油价|金价|币价|行情|报价|价格|多少钱|比分|赛果|赛程|票房|\b(latest|today'?s|current|recent|breaking|live)\s+(news|headlines?|weather|forecast|prices?|scores?|stock\s+prices?|exchange\s+rates?)\b|\b(news|headlines|weather|forecast|prices?|scores?)\s+(today|tonight|right\s+now|this\s+(week|morning|evening))\b|\bweather\s+forecast\b|\bstock\s+(prices?|market)\b|\bexchange\s+rates?\b|\bwhat'?s\s+(the\s+)?(news|weather|forecast)\b|\b(what\s+is|how'?s|how\s+is)\s+the\s+(news|weather|forecast)\b)`
// H2b 时间词只在后面 8 个字符内跟这些名词时算；“情况”只跟在最新、最近、近期之后时算（“俄乌战争最新情况”是时效查询；“现在的情况”“目前的情况”在
//     角色扮演里太常见，不收）
`(最新|最近|近期|今天|今日|昨天|明天|本周|这周|今年|现在|目前|当前|实时)[^。！？\n]{0,8}?(消息|动态|进展|版本|发布|政策|数据|排名)|(最新|最近|近期)[^。！？\n]{0,8}?情况`
// H3 链接
`(?i)(https?://|\bwww\.)`
// H4 代码与计算：中文收“代码”“计算”（计算机、计算器不算）与求值、问输出的说法，不收裸的“运行”“执行”“脚本”“程序”；英文只收 python、calculate、
//    compute 与 run this code、the following script、source code 等短语。裸算式（3/4、35/100）不单独算：要伴随“算一下”“计算”“calculate”等请求词
//    （与 4.4 的“计算请求 + 算式”相同，由 H0 或本式的请求词命中）
`(?i)(代码|计算([^机器]|$)|算一下|算算|求值|输出(什么|是什么|结果)|运行结果|执行结果|\x60{3}|\bpython\b|\bcalculate\b|\bcompute\b|\b(run|execute|debug|fix|test)\s+(this|the|my|following|below|above)\s+(code|script|snippet)\b|\b(this|following|below|above)\s+(code|script|snippet)\b|\bsource\s+code\b|\bcode\s+(snippet|block)\b)`
```

- 已知仍会实时显示思考、兜不了底的情形：最后一条只是“继续”“然后呢”，或用表里没有的说法要求查资料（例如“比特币涨了没”“目前的疫情情况怎么样”“any news about the election?”——后者与角色扮演里的“Any news from the capital?”分不开）。上线后看 L4 原因 `流式请求没有查资料类字眼，思考未扣住` 与 `want_*` 的数量，按需补表。
- 已知会多扣的情形：角色扮演里出现“搜”“价格”“多少钱”“天气”“新闻”“代码”“计算”等字眼（如“你在搜什么呢？”“老板，这个多少钱？”“*计算着距离城门还有多远*”、预设尾巴里的“不要输出代码块”）——只是这次思考晚一点显示，不打开任何工具。收紧前后在 10.L1 角色扮演语料（并入酒馆角色扮演、状态栏与预设尾巴后共 91 条）上的命中数为 59 → 22，复查探针的 47 句为 33 → 12，状态栏与预设尾巴 10 句为 8 → 0（10.L2）。合并后复查第二轮补回带请求语气的英文搜索、排印撇号、what is/how's the weather、“最新情况”“上网看看”之后，这几个数不变（角色扮演仍 22、日常问答仍 7、编程问答仍 18、翻译仍 13），另有只要求扣住思考的应命中句子 14 句（`autoHoldExpected`）漏报为 0。
- 测试：10.C5、10.E14、10.L2。

---

## 5 失败兜底

### 5.1 哪些信号算“模型想调某个内置工具”

先排除（满足任一就**没有任何信号**，缓冲立即原样放出）：

1. 这次的结束事件属于 `hintExcludedFinish`（tool_unavailable_hint.go：读不出的结束原因、`ProviderReason=policy_frame`、`malformed_response` 与判定表第 16a 行），或以上游拦截类结束原因（`blockedFinish`：`safety`、`prohibited_content`、`provider_N`、解码器保留的未知名称等）结束——交出前被拦截照上游如实结束，不兜底、不重来（第 8 节第 1 条）；输入被拦截（promptFeedback）以错误结束，属于下一条；
2. 以错误结束（断流、流尾 5xx 等，`err != nil`）；
3. **抗截断范围的第一轮钩子（5.5）另有三条**，由续写循环在调用钩子时以 `excluded` 参数传入：本轮最后一个带内容的帧形态异常（`decoder.shapes().anomalous()`，即策略提示帧嫌疑）、本轮只出现过读不出的结束原因（`finished.unreadable`）、本轮写到单轮上限或上游要求续写（结束原因 `max_tokens`/`continuation` 或 `finished.continuationRequired`，判定会走延长而不是交回 Generate）。必须单列：钩子在判定之前运行，这时结束事件还是上游原样（continuation.go:1215-1218），`ProviderReason=policy_frame` 要等判定表第 21 行判完才挂在最终结束事件上（rescue.go:648-658、continuation.go:1908），只看 `hintExcludedFinish(state.finish)` 排除不掉策略提示帧嫌疑（复查意见第 1、11 条）。

普通请求与抗截断关闭的 `long-`（legacy）不判帧形态：策略提示帧嫌疑是抗截断范围内的判定（判定表第 21 行），这两类请求现在的交出前重新生成也不看它（generate.go:1100 起），本功能与它同口径。

其余按优先级取第一个：

| # | 信号 | 来源 | 迹象写法（日志原文） |
|---|---|---|---|
| 1 | 幽灵函数调用：函数调用事件，名字映射到三种内置工具之一 | `Event.ToolCall.Name`（最可靠，survey-behaviour §2），由 5.3 的观察器截住 | `幽灵函数调用 <名字>` |
| 2 | 代码执行片段：`ExecutableCode` 或 `CodeExecutionResult` 事件（请求没开代码执行） | 同上，截住 | `代码执行片段` |
| 3 | 包裹轮里的调用：工具包裹的 `full-`，`rounds.wrapLast.builtin` 非空 | wrap.go 的 `wrapRound`（5.5） | `包裹轮里的调用 <名字>` |
| 4 | 工具类结束原因（`malformed_function_call`、`unexpected_tool_call`）且结束说明里取出的名字映射到内置工具 | `Event.FinishMessage`（Playground 候选第 4 项，event.go:209-239；Build 的 `finishMessage`，build.go:467、695） | `结束原因 <原因>，结束说明里的调用 <名字>` |

- `<名字>` 只是标识符（字母、数字、下划线、`.`、`:`，最长 64 字符，经 `recordName`），不含参数，不是用户文字。
- 结束原因为 `other`、`unspecified` 时不按结束说明取名（所有者口径是“结束原因 10/工具类”；`other` 带 `print(…)` 说明的情形由原有规则处理）。
- 只有思考、空 `STOP`（即使提示要求联网）**不算**信号：所有者的口径是“模型真去调”；这类情形照原有规则（范围内加工具说明）。

### 5.2 取名与映射（原文）

新函数 `builtinCallName(message string) string`，**不改** `finishCallName`：

```go
// 第一处 `call:名字{`（call: 与名字之间不许有空白，免得把 "function call: call:x{" 里的第一个 call: 当成名字）或 `print(名字(`
var builtinCallPattern = regexp.MustCompile(`(?:(?:^|[^A-Za-z0-9_])call:|print\(\s*)([A-Za-z_][A-Za-z0-9_]*(?:[.:][A-Za-z_][A-Za-z0-9_]*)*)\s*[({]`)
```

新函数 `builtinToolFor(name string) string`：转小写、去掉 `default_api.`/`default_api:` 前缀；先查整名表，再取第一个 `.` 或 `:` 之前的部分查头名表；查不到返回空串（不兜底，照原有规则）。

| 归到 | 整名表 | 头名表（`头.任意`、`头:任意` 同样算） |
|---|---|---|
| `google_search` | `search`、`web_search`、`google:search`、`google.search` | `google_search`、`concise_search` |
| `url_context` | — | `url_context`、`browse` |
| `code_execution` | — | `code_execution`、`python`、`tool_code`、`code_interpreter` |

- 有实测依据的：`google_search`（用户现场）、`default_api.google_search`、`google_search.search`（survey-behaviour §2 的旧写法）。`search`、`concise_search`、`browse`、`browse.open`、`web_search`、`code_interpreter`、`python`、`tool_code` 是推测的写法，依据是模型常见的工具名习惯；误映射的代价只是一次带工具的重新生成。上线后按 `regen_*`、`want_*` 与 L3/L4 日志里的名字补表（11.R3）。
- 附录 B 列出取名探针的全部用例（含 `recall:google_search{` 不算、`call:lookup{` 映射为空）。

### 5.3 交出前：思考扣住与幽灵截住（`autoToolWatch`）

**为什么要扣住**（方案外的新决定，见附录 A1）：现有规则“交出过任何事件就不再重新生成”（generate.go:1089）是整个网关的不变量——交出的事件已经过 app 层的首事件判定、降级判定与访问日志，撤不回（regenerate.go:53-55）。用户现场“先思考、再以 10 结束”里思考先到，不扣住就永远兜不了底。备选“交出思考后照样重来、把第二次的思考接在后面”违反这条不变量（客户端会看到两段思考、两份思考签名，用量只记最后一次），不选。扣住有先例：工具约束要求必须调用时扣住事件并暂停首事件计时（tool_guard.go:173-187），`full-` 扣住时思考不算交出（full_output.go:226）。

**观察器** `autoToolWatch`（新文件 auto_tools_watch.go），每次 Generate 一个。创建时由 `applyInitial` 交给它“总条件是否成立”与“可开集合”（3.1“判断时机”，按客户端请求算），由 Generate 交给它两个闭包：`deliverOne`（放出）与 `commit`（提交一次重新生成，见下）。

- **武装**（每次发送开始时重算；能兜底）要同时满足：`request.AutoTools != nil`；`AutoToolState.disabled` 为假；总条件成立（创建时的结果，不对已加工具的请求重判）；“可开集合 − 这次发送已带的工具”非空；本请求重新生成次数还有剩（`RegenerationBudget` 新增只读的 `Remaining()`）；不是救援换号；续写还没发第二轮（`!rounds.started()`）。
- **思考扣住**另要求：不是 `full-`（`hold == nil`，`full-` 本来就不把思考算交出）；不是 legacy `long-`（legacy 在一次解码里可能跨轮，generate.go:1425-1433）；**这次发送的请求没有任何工具**（已提前开或已兜底开过工具的，不再为第二种工具扣思考，减少延迟面，附录 A9）；**非流式，或流式且最后一条用户消息命中 4.8 的提示词表**（所有者 12-14 拍板，12.Q4，附录 A25）。流式而没命中时思考直接放行，观察器照常武装（无思考时的幽灵调用、代码片段与结束说明信号仍可兜底）；思考一放行 `delivered` 即为真，之后有信号时写 L4（原因 `流式请求没有查资料类字眼，思考未扣住`）并补 `want_*`。“已交出的只有思考”里，第 2、3 步那一类事件（名字映射到“可开集合 − 已带”的调用、代码执行在其中时的代码执行片段）只因 `delivered` 已为真而截不住、随后放行的，不算思考以外的内容：它们本身就是信号，扣住思考本可以截住它们兜底；放行过正文、媒体、来源等其他内容时原因才是 `客户端已收到内容…`。
- **缓冲**：一个按到达顺序排列的事件缓冲。扣住的思考、签名，截住的幽灵调用与代码执行片段**都放进这同一个缓冲**；放出时整个缓冲按原顺序交出，一个不少。
- **扣住上限**：`holdExpired()` = 流式请求（`request.Stream`）、缓冲里还扣着事件，且距第一次往缓冲里放事件已满 `autoToolThoughtHoldLimit`（包级变量，默认 15 秒，测试可改小）。非流式不设上限。没有定时器：到限由之后的第一个事件或 `resolve` 发现，所以客户端看到的延迟是“15 秒后上游的下一个事件”到来的时刻。
- **`admit(event)`**（在 `emitEvent` 里，`output.observe` 与 HideThinking 换成签名事件之后、`guard.admit` 之前，generate.go:974-982 之间；用量与结束事件不经过这里）。观察器对这次发送已失效（没武装、已放出过、`resolve` 已算过）时一律放行（直接 `deliverOne`）。否则先查 `holdExpired()`：到限就把缓冲按原顺序放出、再放行这个事件，这次发送之后观察器失效，写 L6（每请求最多一行）。没到限时：
  0. 缓冲里已有截住的调用或片段，又来了第 2、3 步截不住的任何事件（含思考）：先把缓冲按原顺序放出，再放行这个事件；这次发送之后观察器失效。接连的几个调用或片段都截住（代码执行片段通常是代码与结果两个 part），信号取第一个。
  1. 思考与独立签名事件（`EventReasoning`、`EventThoughtSignature`）：思考扣住有效时放进缓冲；第一次往缓冲里放事件时调 `PauseFirstEvent`（regenerate.go:142-149 的 `FirstEventClock` 接口），记下“到第一个放进缓冲的事件的耗时”，写 L5（每请求最多一行）。思考扣住无效时（`full-`、legacy、这次发送已带工具）直接放行，**观察器不因此失效**：`full-` 的思考不算交出，之后的幽灵调用仍要截住；其他情形思考一放行 `delivered` 即为真，第 2、3 步自然不再成立。
  2. 函数调用事件，名字映射到内置工具 T（5.2）、T 在“可开集合 − 已带”里、本次还没交出过、**此刻** `!rounds.started()`：放进缓冲，记下名字与 T（取第一个）；第一次往缓冲里放事件时同样调 `PauseFirstEvent`。
  3. `ExecutableCode`、`CodeExecutionResult`，`code_execution` 在“可开集合 − 已带”里、本次还没交出过、此刻 `!rounds.started()`：放进缓冲，记下。
  4. 其他事件（正文、媒体、来源、映射不到的函数调用、第 2、3 步条件不成立的调用与片段等）：先把缓冲按原顺序放出，再放行这个事件；这次发送之后观察器失效。
- **`resolve(finish, output, wrapLast, err, excluded)`**（每次发送只算一次；**算完之后观察器对这次发送永久失效**，之后 `admit` 一律放行）：按 5.1 求信号（`excluded` 为真时没有信号）。信号存在时依次检查，第一项不过即“开不了”，原因写进 L4：
  1. 信号的工具在“可开集合 − 已带”里（`url_context` 另查敏感链接，4.3）；工具已在这次发送里时原因为 `本请求已打开过 <工具>`、不补 `want_*`（工具已开、调用格式坏了，照原有规则处理）；不在可开集合时原因取 3.1 的原文（静默的条件不写）；
  2. 没有 `holdExpired()`（原因 `思考已扣住满 15 秒`，并补写 L6）；
  3. 本次还没交出过、`!rounds.started()`；停止序列匹配器暂存着的正文（可能是停止序列的开头，还没经过观察器；之后跟着任何非正文事件——含这一轮的结束事件——都会先被放出、交给客户端）也算交出过，抗截断范围的第一轮钩子在本轮结束事件发出之前，这时不能再重新生成。有暂存正文时原因为 `客户端已收到内容…`，不写 `流式请求没有查资料类字眼，思考未扣住`（交出的不只思考）；
  4. `commit()` 成功。`commit` 是 Generate 交来的闭包，把 5.4 里**所有会让兜底放弃的判断都提前到这里**：`ctx.Err()`（`请求已结束`）→ `regenerationTimeShort(ctx, elapsed, firstEventElapsed(elapsed))`（原文）→ `regenerations.take()`（`重新生成次数已用完（2 次）`）→ `lease.ReserveRegeneration(entry.model.ID)`（拒绝原文，拒绝时 `giveBack`）。全部通过即已占用一次重新生成与一次重发名额。

  全部通过时**保留缓冲、返回已提交的信号**；否则把缓冲按原顺序放出（经 `deliverOne`，`delivered` 照常置真），有信号而开不了时写 L4、补 `want_*`。这样钩子（5.5）保留信号之后，Generate 一定能重新生成，不会再出现“已按未交出返回、Generate 却放弃兜底”的结束形态差别（第一稿的 11.R11，复查意见第 8、20 条）。
- **`release()`**（幂等）：缓冲里还有事件时按原顺序放出；还有未消费的已提交信号时清除它并 `giveBack` 占用的次数（5.4 消费信号时先清除，之后 `release` 不再退次数）。**不变量：保留的信号要么由 5.4 消费，要么在出口前经 `release()` 放出。** Generate 在重发循环（generate.go:1045 起的 `for {}`）结束之后、处理停止序列与结束事件之前统一调用一次，循环内直接 `return` 的路径 return 前也调用；续写循环在判定之后发现已保留信号而判定不是 `actionEnd` 时也调用（5.5）。按构造，保留信号之后只会走到 5.4，`release()` 是兜底。
- **放出**用的 `deliverOne(next Event) error` 就是现在 generate.go:987-1013 的循环体（`full-` 放进扣住缓冲或 `send`、置 `delivered`、`rounds.markDelivered()`、置 `calledFunction`）抽成的闭包；`admit` 的放行、`resolve` 与 `release` 的放出都走它，所以放出的事件与原来**内容、顺序完全相同**，只是更晚交给 app 层，并且都在最终结束事件之前（Generate 的结束事件在重发循环之后才发出）。
- **`reset()`**：与 `guard.reset()`、`hold.reset()`（generate.go:1234-1235）同处调用，**丢弃**缓冲（属于被放弃的这次发送，与工具约束扣住的事件同理）；下一次发送开始时重新武装（已带的工具变多、次数变少）。
- **`firstEventElapsed(elapsed)`**：放进过缓冲时为到第一个放进缓冲的事件的耗时；并入 generate.go:956-958 的 `min(...)`，`regenerationTimeShort` 照此判断。

**不兜底时与原来的差别只有交给 app 层的时刻**：正常回答时思考在正文第一个事件到来时一并放出；以拦截、`other`、断流等结束时在本次结束时放出（截住的调用与片段一并放出），随后原有分支看到 `delivered` 为真、照原样结束。`long-` 第一轮扣住思考期间本服务的期限（扣住期间空闲、总时长上限）到期时，app 层与 `full-` 一样只结束这一轮（`generate_context.go` 的 `deadlineReached` 按 `autoTools` 调登记的第一轮结束函数，`RoundDeadlineError`），钩子以错误结束、没有信号，扣住的思考按原顺序放出，之后照判定表断点续写或体面结束，与 `off` 时思考已交出、首事件后空闲期限只结束第一轮的结果相同；这一轮什么都还没交出时（兜底重新生成之后的那次发送在任何事件之前停住）仍由 `expireHeldRound` 照原规则以期限到期结束整个请求（对外 504）（第 13 节合并后整体复查第 0、5 条）。首事件计时已暂停（app 层改按上游活动判空闲，regenerate.go:142-149 的约定），不会因扣住被首事件超时打断。随交出时刻一起变的 app 层观测见 7.2 表后的说明（首事件等待的进度日志、`first_event_ms` 与排查记录的首事件时间）。

legacy `long-` 的一处差别：legacy 在续写解码里写每轮的轮末报告，那时解码还没结束、`resolve` 还没算。原有的“还可能被重新生成放弃”判断（`regenerableFinish`、工具约束）按 `deliveredOrHeld()` 算（扣着的按已交出算，与 off 相同）；另加一条：观察器扣着的事件在这一轮结束后还可能兜底（`mayFallback(finish)`：还扣着事件、结束不属于 5.1 先排除的那一类——上游拦截类结束原因、`malformed_response`、读不出的结束原因等（5.1 第 1 条）——、没有扣住满上限；legacy 不扣思考，扣着的只会是截住的幽灵调用或代码执行片段，此时 `resolve` 的第 1–3 项都成立）时，第一轮按“还可能被重新生成放弃”处理、不写轮末报告（`legacyMayRegenerate(rounds, finishReason, finish)`，与 5.5 的 `mayRegenerate` 同一口径），免得先写“第 1 轮结束 … 下一步=结束（上游结束）”、紧接着又写 L3。剩下的代价只有 `resolve` 第 4 项 commit 不通过（次数用完、准入被拒、期限不够）而最终没兜底的情形不写这一行，与现有“第一轮可能重新生成却没有重新生成时不报告”相同；扣着事件、以明确拦截或 `malformed_response` 结束时轮末报告照写，与 off 相同。中断记录的“已交出”与 Build 的流尾判断同样按 `deliveredOrHeld()`（扣着的按已交出算，不兜底时与原来相同）。

### 5.4 打开并重新生成

在 Generate 的重发循环里（generate.go:1045 起）：

1. 解码结束后**第一步**调 `watch.resolve(finish, &output, rounds.wrapLast, err, false)`（generate.go:1046-1047 之后、:1050 的策略提示帧判断之前；普通请求与 legacy 的 `excluded` 恒为假，见 5.1）。抗截断范围的第一轮已在续写循环里由钩子算过（5.5），这里返回同一结果。放出出错（客户端已断开）时 `err` 取放出的错误。
2. 工具约束分支（:1054-1088）不变（自动工具只对没声明工具的请求，`guard` 为 nil）。
3. **新分支**放在 :1089 的 `delivered` 判断**之前**：`else if signal := watch.committed(); signal.tool != "" { … }`。准入、期限、次数都已在 `commit` 里通过（5.3），这里只做改请求与重发：

```go
if ctx.Err() != nil { watch.giveUp(ctx, signal, "请求已结束"); break } // 提交之后请求才被取消：放出缓冲、写 L4、补 want_*、giveBack
watch.consume() // 清除已提交的信号；缓冲留到下面收尾时的 watch.reset() 丢弃（属于被放弃的这次发送）
sequence, elapsed := signal.sequence, time.Since(attemptStarted)
changed := []string{"已打开 " + signal.tool}
if source.wrap != nil { // 工具包裹的 full-：去掉包裹、改用结束标记（5.5）
	source = applyEndMarker(ctx, unwrapRequest(source), plan, planSkip, false, sameCause)
	if source.endMarker {
		changed = append(changed, "已去掉工具包裹（改用结束标记）")
	} else { // ANTI_TRUNCATION_MAX_ROUNDS=0：包裹照常启用，去掉后却不加标记（5.5 的例外）
		changed = append(changed, "已去掉工具包裹")
	}
}
source.Tools.Google = append(slices.Clone(source.Tools.Google), signal.tool)
if varied, ok := regenerationVariant(ctx, source); ok { // 有随机后缀照样换（与加工具说明相同）
	source, changed = varied, append(changed, "已换随机后缀")
}
toolHint = "" // 不加“没有可用工具”说明：与打开的工具矛盾
rebuild()
autoState.noteFallback(signal.tool) // 之后的尝试一开始就带上（3.4）
interruptRecordFrom(ctx).addFlag(regenFlag(signal.tool))
if signal.toolClass { trail.markSameCauseTool() }
input := strings.Join(changed, "，")
ReportRequestNote(ctx, autoFallbackNote(signal, sequence, elapsed, input)) // L3，不附上游结束说明原文
resend = "同账号重新生成（输入=" + input + "）"
```

   之后与现有分支共用 generate.go:1226-1253 的收尾：`trail.settle`、关闭响应体、清空用量/输出/扣住状态、`watch.reset()`、重新起算首事件计时（`restartFirstEvent`，ABNORMAL_FINISH_ERROR 的响应头等待也随之重新计）、`sendRequest(resendCtx)`。

4. **计数关系**：兜底占用现有的每请求 2 次（`RegenerationBudget`，regenerate.go:56、runtime.go:5558），换号的各次尝试共用；不另开预算，**上限不变**（1 次 + 2 次重新生成）。但实际发送次数会变多：现状下“先思考、再以 10 结束”的请求思考一交出就不再重来（generate.go:1089），普通请求与 `long-` 都只发 1 次；本设计扣住思考后会兜底重来，最多发 3 次（另有 5.8 的退路重发一次）。每次兜底都写 L3、补 `regen_*`，`diag_truncation.sh` 统计“兜底额外发送 N 次”（7.3）。同一种工具每请求最多兜底打开一次（打开后不在“可开集合 − 已带”里）。例（**第二次发送没有思考时**）：第 1 次 `call:google_search` → 打开搜索（1/2）；第 2 次 `call:code_execution` → 再打开代码执行（2/2）；第 3 次仍失败 → 照原规则结束。第 1 次以 10 结束但取不出名字 → 原有规则换后缀（1/2）；第 2 次 `call:google_search` → 打开搜索（2/2）。**带思考的模型在已开工具之后不再为第二种工具兜底**：第二次发送已带工具，按 5.3 与附录 A9 不扣思考，思考一交出就不能再重来，只写 L4（`客户端已收到内容…`）与 `want_*`。
5. **随机后缀**：有就换（与加工具说明一致，generate.go:1166-1172 的注释）；没有（seed、温度 0、`REPEAT_PROMPT_NONCE=false`、最后一轮是工具结果）也重新生成——输入已经因为打开工具而改变（regenerate.go:20-23 “原样重发多半还是同一个错误调用”的理由不成立）。
6. **不再加“没有可用工具”说明**：`toolHint` 清空。若之前一次已加过说明（例如第 1 次取不出名字、第 2 次范围内加了说明），这次照样兜底：打开工具是实质性的输入变化，优先于“加了说明仍是工具类原因就停”（generate.go:1135-1143）。兜底分支排在它之前，自然满足。
7. **之后的失败**按原有分支处理，`source` 已带工具：范围内 `toolHintFor` 走“带了工具”的分支（tool_unavailable_hint.go:125-150），只会在调用了没声明的工具时加第三段；`call:google_search` 而搜索已开（格式坏了）不加说明、照常换后缀重新生成（次数有剩时）。

### 5.5 `long-` 与 `full-` 的落点

**`long-`（以及建出续写计划的 `full-`）**：第一轮在续写循环里解码，结束事件不经过 Generate 的 `emitEvent`（continuation.go:1215-1218 只记进 `state.finish`），续写循环在 continuation.go:1411 按 `rounds.delivered` 建 `outcome`、判定。所以：

- `longOutputRounds`（continuation.go:671-689）新增 `auto *autoToolWatch`，Generate 建 `rounds` 时（generate.go:823）挂上。
- **钩子**：第一轮（`round == 0`）在 `finished := decoder.finishState()`（continuation.go:1381）之后、建 `outcome`（:1411）之前调 `rounds.settleAuto(state.finish, state.parts, wrapLast, err, excluded)`，即 `watch.resolve`，其中

  ```go
  reason := ""
  if state.finish != nil { reason = state.finish.FinishReason }
  excluded := decoder.shapes().anomalous() || // 策略提示帧嫌疑（判定表第 21 行）
  	finished.unreadable || // 只出现过读不出的结束原因（第 16 行）
  	reason == "max_tokens" || reason == "continuation" || finished.continuationRequired // 判定会走延长，不交回 Generate
  ```

  `excluded` 为真时没有信号，缓冲立即按到达顺序放出、`delivered` 置真，随后的判定与 `off` 时完全相同（策略提示帧嫌疑照第 21 行体面结束、如实返回，不重来、不换号）。解码在 Generate 的同一个 goroutine 里运行（`decodeStream(reader, emit)`，generate.go:1046），同步调用 `deliverOne` 与 `commit` 是安全的。
  - **为什么三条都要排除**（复查意见第 1、11 条）：判定表的顺序是 官网续写的延长（rescue.go:434-439）→ `outcome.tools`（:440）→ 读不出（:443）→ 上游拦截（交出后断点续写，第一轮还没交出时照上游结束）→ 16a → `outcome.policy`（:454）→ 延长（:459）→ “第一轮未交出 → actionEnd”（:462）。钩子在判定之前，看到的 `state.finish` 还没挂 `policy_frame`。如果不排除：①“幽灵 `google_search` + 帧形态异常”会先命中 `outcome.tools` → actionEnd，交回 Generate 后 :1050 的策略帧判断不成立，进 5.4 同账号重新生成，违反“策略提示帧嫌疑如实返回、不重来”；②“思考 + 10 + `call:google_search` + 帧形态异常”会命中 `outcome.policy` 体面结束，Generate 在 :1050 直接 break，扣住的思考没有出口；③写到单轮上限的轮会走延长，保留的信号与缓冲留在已经开始续写的请求里。
  - 保留信号时（已提交，5.3）`delivered` 仍为假：工具类结束走 rescue.go:462-463 的“第一轮还没交出 → actionEnd 交回 Generate”；幽灵调用走 `outcome.tools` → actionEnd（rescue.go:440-442）；代码执行片段（续写循环不置 `state.tools`，continuation.go:1139-1160）以 `stop` 等结束时同样落到 :462。Generate 随后进 5.4 的分支，一定能重新生成（准入、期限、次数都已在钩子里通过）。
  - **判定后核对**：判定之后若 `rounds.autoPending()` 而 `verdict.action != actionEnd`（按上面的排除不会发生），续写循环在执行判定之前调 `watch.release()`（放出缓冲、`giveBack` 次数），保证扣住的事件先于这一轮的结束事件交出，再照判定执行。
  - 不保留时扣住的思考在判定之前放出、`delivered` 置真，判定与原来完全相同（例如“只交出了思考 + 工具类原因”照旧体面结束，rescue.go:482-486）。
- `mayRegenerate`（continuation.go:702-713）加一条 `|| rounds.autoPending()`：保留信号的第一轮不写轮末报告（continuation.go:1751），免得时间线前后矛盾。
- **结束形态与 `off` 相同**：第一稿的“罕见差别”（钩子保留信号、Generate 却因期限或准入放弃，结束形态从体面结束的 `length` 变成上游原样的 `stop`）已消除：期限、准入、次数都在钩子里判断并提交，不通过就不保留信号、照 `off` 判定。只剩“提交之后、重发之前请求被取消”（客户端断开或总期限恰在这一瞬到期）一种，此时请求本身已经结束（11.R11）。
- **第二轮起观察器已失效**：钩子算过之后观察器对这次发送永久失效（5.3），`admit` 第 2、3 步另实时检查 `!rounds.started()`。所以官网续写计划下“第一轮只有思考写到上限 → 延长 → 第二轮出现幽灵调用”时，第二轮的调用照常交出，与 `off` 相同（`full-` 不扣思考、思考不算交出，这一情形在复查前会被截住且永远放不出来，复查意见第 9 条）。
- Build 的续写（`buildRoundWire`）共用同一个循环，同样生效。
- 重新生成后的请求带着工具，之后的救援轮、核对轮、延长轮都以它为基准（`rebuild` 改的是 `wireRequest`，`sendRequest` 闭包读最新的，generate.go:813-817、:831-836），**与交出的第一轮逐字节相同**。

**工具包裹的 `full-`**：包裹轮的幽灵调用由 `wrapRound.unpack` 吞掉（wrap.go:507-511），含函数调用的结束说明在到达 Generate 前被改写成 `Upstream function call omitted: undeclared function (N characters)`（wrap.go:488-498），Generate 看不到名字。所以：

- `wrapRoundInfo`（wrap.go:649-652）新增 `builtin string`：`rewriteFinish` 在改写前用 `builtinCallName` 取原说明里的名字（只在工具类结束原因时）并映射；`unpack` 的幽灵分支对名字映射；取第一个非空的。`rounds.wrapLast` 照现在的方式在每轮末更新（continuation.go:1327）。只是多记一个字段，`off` 时不被读取，行为不变。
- 兜底时：`unwrapRequest`（wrap.go:201-210，系统提示与工具恢复成客户端原始字节）→ `applyEndMarker` → 加工具（5.4 代码）。下一次发送的 `newWrapRun`（continuation.go:890）看到没有包裹，不再建包裹状态。`req_flags` 里已有的 `wrap` 保留（表示本请求用过包裹），日志输入写“已去掉工具包裹（改用结束标记）”。例外（附录 A29）：`ANTI_TRUNCATION_MAX_ROUNDS=0` 时包裹照常启用（`wrapEligible` 不看轮数），`applyEndMarker` 却因核对轮发不出不加标记（`endMarkerSkipReason` 的 `noRescueRounds`，同一请求写 INFO“不加结束标记：ANTI_TRUNCATION_MAX_ROUNDS=0（不发核对轮）”），第 2 次请求既没有包裹也没有标记，日志输入只写“已去掉工具包裹”。
- 换号后的尝试：`AutoToolState` 里有兜底打开的工具，`applyInitial` 一开始就加上，`wrapEligible` 第 5 条随之不包裹，前后一致。

**不包裹的 `full-`**（`FULL_OUTPUT_WRAP=false`、建不出计划等）：幽灵调用在 `admit` 里先于 `hold.admit` 截住，放进观察器的缓冲、不进 `full-` 的扣住缓冲，`calledFunction` 不置真；不兜底时经 `deliverOne` 放出，照原路径进 `full-` 的扣住缓冲（与 `off` 相同）。思考不扣（`full-` 本来不算交出）。

### 5.6 已交出后：不改工具（明确取舍）

- **规则**：客户端已收到正文、函数调用，或扣住的思考已放出，之后不论模型调用什么内置工具，**都不改变工具**。`long-` 续写中途照抗截断原有规则处理（工具类原因异常结束续写 1 轮、加 3.14.1 的说明，再出现就停，anti-truncation.md 3.14.2），普通请求照原样结束。
- **理由**：
  1. 安全必测第 7 条要求救援轮、核对轮、思考耗尽重发、换号续写轮的 tools、toolConfig 与第一轮逐字节相同（唯一例外是包裹降级去掉 `final`）。
  2. 续写轮从已写正文接着写，中途开搜索会让来源的片段位置按轮换算（continuation.go:1260 的 `shiftGrounding`）、前后文风不一致，也可能在接缝处写出“我刚搜索了……”之类的旁白。
  3. 用户已看到部分正文，中途改变回答依据的风险大于收益；所有者要的是“没有正文时打开工具重来”。
- **观测**（只记不动，`watch.noteAfterDelivery(finish, parts, wrapLast, excluded)`，`wrapLast` 见附录 A30）：交出之后模型仍去调没开的内置工具时写 L4（原因 `客户端已收到内容（不改工具，救援轮的工具与第一轮逐字节相同）`）并补 `want_*`，每请求每工具最多一行。判断用 5.1 的信号（排除条件相同），工具已在这次发送的请求里时不记（那是工具已开、调用格式坏了）；观察器总条件不成立（客户端声明了工具等）时也不记。检查点两处：
  1. **续写循环每轮末**（抗截断范围）：判定之后、`trail.end` 旁（continuation.go:1534 附近），这一轮 `outcome.delivered` 为真时以本轮的 `state.finish`、`state.parts`、包裹摘要（`wrapRound.info()`，工具包裹的 `full-` 据此认出 5.1 第 3 项“包裹轮里的调用”）与同样的 `excluded` 调用。这样 `long-` 交出正文后某一轮以 `10 + call:code_execution{…}` 结束（之后救援轮写完、最终结束为 `stop`）也能记到 `want_code`。
  2. **Generate 出口**（普通请求、legacy 与建不出续写计划的 `full-`）：最终结束事件发出之前（generate.go:1280 起），已交出时以最终结束事件与已交出的输出调用。

### 5.7 兜底后仍失败怎么结束

- 重新生成次数用完、准入或期限不允许、或再没有可开的工具时，照原有规则交出最后一次的结果：客户端什么都没收到时为空回复（结束原因原样，OpenAI 为 `stop` + `provider_finish_reason`）；`ABNORMAL_FINISH_ERROR=true` 时 502（official_errors.go 现有文案，“tried N times”的 N 为交出结果的那个账号上共生成的次数，含兜底那次）。
- `long-`/`full-` 交出后照抗截断判定表（3.4）续写或体面结束。
- 不换号、不改用其他模型（换号只认 429/401，与原规则一致）。

### 5.8 上游因自动工具报错时的退路与停用

客户端原来没有工具的请求，因为本服务加了工具而得到错误，对客户端是凭空多出来的失败；换号后的尝试如果又加上同样的工具，还会再失败一次，冷却与坏号还会波及这个账号上的其他请求。分三种情形处理（另有一种与之相关的停用：开启 `FIRST_EVENT_TIMEOUT` 时，带自动工具的发送首事件超时（提前打开的搜索可能让首事件变晚，11.R8），app 层调 `DisableAutoToolsAfterFirstEventTimeout` 先停用本请求的自动工具、写 L10（状态写“首事件超时”）、补 `auto_off`，换号后的尝试按 `off` 发送；这次发送没带自动工具时不停用，第 13 节合并后整体复查第 3 条），共同的前提是：**这次发送的请求带自动工具、本次还没交出任何内容**（已交出时照原规则，不改工具，5.6；以错误结束时 `resolve` 没有信号、会先放出扣住的思考，所以“思考之后流尾报错”算已交出，与 `off` 时思考先到的结果相同。工具不被接受的 400 通常在发送阶段就返回，不受影响）；续写还没发第二轮；上游没有先以 5.1 先排除的那类结束（明确拦截、输入被拦截、读不出的结束原因、`malformed_response`、判定表第 16a 行）收尾——明确拦截之后的流尾错误照 `off` 的原有分支处理，不走退路也不停用（第 8 节：明确拦截不重来；附录 A28）。只出现过读不出的结束原因、之后流尾报错时 `DecodeGenerateStream` 不放出待定的结束事件（Generate 看到的结束事件为空，`hintExcludedFinish` 排除不掉），普通解码与抗截断关闭的 `long-`（legacy）的第一轮另按解码器的 `pendingFinish` 记下（`longOutputRounds.unreadableTail`），同样不走退路（第 13 节合并后整体复查第 8 条）。

**情形一：HTTP 400**（`*RPCError` 且 `StatusCode == 400`，发送阶段或解码出流尾 400），而且不是原生续写被拒（`prefillRejectedError`，prefill.go:116-128，那个照原规则改回补用户消息），也不是输入超限或 Build 停用的 400（附录 A26、A27，见下面“与工具无关、不处理的错误”）。

**情形二：能认出是搜索额度的 429**：`StatusCode == 429`，而且 `quota_metric`、`quota_id`、`quota_limit`（不分大小写）含 `search` 或 `grounding`，或错误文案（不分大小写）含 `grounding`（新函数 `searchQuotaError`，放在 aistudio/quota.go 旁；只认这些字样，模型级、项目级的常规额度指标不含它们；文案不按 `search` 判断，英文文案里的 `research` 等词也含它，附录 A31）。这次发送带 `google_search` 时才算。

情形一、二的做法相同：

1. **先**置 `AutoToolState.disabled = true`（3.4），再去掉全部自动工具（`source.Tools` 恢复为客户端的工具，即空），`rebuild`；
2. 每请求最多一次（`AutoToolState.fallbackUsed`，两种情形共用）：已用过时不重发，照原规则把错误交出；
3. 经 `ReserveRegeneration` 准入后在同账号原样重发**一次**（不占重新生成次数，照 `prefillFallback` 的先例，generate.go:844-861），写 L7；不准入（每分钟名额已满、出口限速、账号冷却）时**不把错误原样交出**，也照 `prefillFallback` 的先例包成 `*AutoToolRetryError`（`Unwrap` 为上游原错误）交出、写 L7 的“交给生成服务再试”写法（不写去向）：app 层在额度冷却之前认出它，不固定账号的请求换号再试，原账号仍留在候选里，号池里没有其他可用账号（单账号号池、其余账号冷却或不可用）时照选号的原规则在原账号排队等名额（与 prefillFallback 的先例不同，那个把原账号排除在外，没有别的账号时以上游的 400 结束）；指定账号的请求在原账号再试；不写账号冷却、不计入额度失败、连续失败上限与出口判定、不退避，之后的尝试已停用自动工具、按 `off` 发送，对外与 `off` 一致（等名额时首字更晚；等不到名额、请求先到期时照原规则 504）（第 13 节合并后整体复查第 4 条：原先原样交出，400 直接回给客户端，能认出的搜索额度 429 让健康账号按每日额度冷却到次日；合并后复查第二轮第 1、4 条）；本请求已用过退路时照原规则把错误交出（L7 写“本请求已重发过一次”）；
4. **记忆**：重发**成功**（拿到响应、没有再报同类错误）时记下“本模型在这个通道上暂不自动打开内置工具”（进程内，照 wrap_pause.go 与 prefill 拒绝记忆的写法，挂在 `Client` 上）：400 记 30 分钟；搜索额度 429 按 `Retry-After`/`RetryDelay` 定时长，没有时 30 分钟，最长到次日额度重置（`nextQuotaDay`）。写 L8；期间条件表第 10 条不满足。重发仍失败时不记忆、照原样返回这次的错误（对外文案不变，app 层照原规则处理）——说明错误与工具无关。
5. 情形二的那个 429 不交给 app 层冷却：准入时在同账号重发、不交出；不准入时包成 `*AutoToolRetryError` 交出，app 层认出它就跳过额度冷却。所以不写账号冷却、不计入 IP 端口限流、坏号记忆与额度失败（它是搜索额度，不是账号的模型额度）。

**情形三：分不清原因的 429 与 5xx**：裸限流 429（没有 `quota_metric`、`quota_id`，`QuotaCooldownForError` 归为 `RateLimitKind`，quota.go:75-77），只靠文案判出的额度 429（如“you exceeded your current quota”，quota.go:92），过载策略认不出的 5xx（500、502、504、流尾 5xx）。**不在同账号重发**（429 之后马上在同账号重发是现有设计刻意避免的，高并发下裸限流很常见，每个带自动工具的请求都重发一次会让被限流的账号多挨一倍请求），错误照原规则交给 app 层（冷却、逐级冷却、坏号、换号都不变）。但**先置 `AutoToolState.disabled = true`**，写 L10、补 `auto_off`：本请求之后的尝试（换号、改用其他模型）不再加自动工具；同一 Generate 里若还有发送（例如流尾 5xx 的原样重发），发送前去掉自动工具。这样即使真是搜索引起的，本请求在下一个账号上也能照 `off` 的样子拿到结果，不会每换一个号都失败一次；代价是与工具无关的限流也会让这个请求失去自动工具（结果与 `off` 相同，不会更差）。是否再加“进程内暂停该模型自动工具 10 分钟”见 12.Q3。

**与工具无关、不处理的错误**（照原规则，不停用）：带额度指标（`quota_metric` 或 `quota_id` 非空）且不含 `search`/`grounding` 的 429——那是模型级或项目级额度，不带工具也会一样；过载策略认出的过载（协议错误码 14、503 high demand）——那是模型过载；输入超过上限（上游有时按 400 INVALID_ARGUMENT、有时按 429 返回，`InputTokenLimitError`）——去掉几个工具声明也放不下，按情形一重发只会多发一次（附录 A26）；官网停用 Build 生成（`PROXY_GENERATION_DISABLED` 的 400，build_pause.go）——生成服务随后按原规则改走 Playground，停用自动工具会让那次尝试既不提前开也不兜底（附录 A27）。这几类本请求换号（或改走 Playground）后照常自动打开。

发送时的位置：第一次发送 generate.go:863-875 之间；重发 generate.go:1243-1248 的 `sendErr`；解码后的流尾错误在 5.4 新分支之后、`delivered` 判断之前单独一个分支。抗截断范围的第一轮还没交出时，流尾错误经续写循环 `judgeError` 判为原样交回（`actionReturn`，rescue.go:525-527）后同样落到这个分支；被判为策略提示帧嫌疑等体面结束的，照 `off` 结束，不走退路。

---

## 6 与其他机制的交互

| 机制 | 交互 |
|---|---|
| 抗截断范围（`long-`/`full-`） | 提前开的工具第一轮就在，续写各轮照带；兜底只在交出前，之后各轮以兜底后的请求为基准（5.5） |
| 工具说明（3.14.1） | 有自动工具时“没有可用工具”两段不会再加；兜底那次清空说明；之后按“带了工具”的规则（5.4 第 7 条） |
| 同因护栏（3.14.2） | 兜底排在“加了说明仍是工具类原因就停”之前；兜底计入中断记录的“同因连续”（`markSameCauseTool`）；交出后的救援轮规则不变 |
| 工具包裹（3.6） | 提前开 → 不包裹、用结束标记；兜底 → 去掉包裹再开（5.5）；包裹降级、暂停记忆不受影响 |
| 结束标记（3.5） | 是否加标记照原规则；兜底去掉包裹时由 `applyEndMarker` 补上 |
| 交出前重新生成 | 共用每请求 2 次（上限不变，实际发送可能变多，5.4 第 4 条）；准入、期限、次数在 `commit` 里提前判断（5.3） |
| 随机后缀 | 兜底不要求；有就换 |
| 换号（只 429/401） | 不因自动工具换号；换号后的尝试带上兜底打开过的工具（3.4）；带自动工具的发送遇到分不清原因的 429/5xx 后本请求停用自动工具（5.8 情形三），能认出是搜索额度的 429 不交给 app 层、不冷却（情形二），400 与这类 429 去掉工具在同账号重发不准入时包成 `AutoToolRetryError` 由 app 层换号再试、不冷却（照原生续写被拒 `PrefillRetryError` 的先例，换号后的尝试不带自动工具，与 `off` 的请求相同），带额度指标的模型额度 429 照原规则、不停用 |
| 救援换号（第 7 步） | 新账号续写轮的工具照 `ResumeState.autoTools` 原样恢复（3.4） |
| 改用其他模型 | 目标那次尝试按目标目录重新判断；Retarget 与目标校验不变（3.4） |
| 过载（协议错误码 14） | 兜底信号只来自完成帧或截住的事件，不涉及过载；兜底后的那次发送遇到过载照过载策略；过载与工具无关，不停用自动工具（5.8） |
| 策略提示帧嫌疑（判定表第 21 行） | 抗截断范围第一轮的钩子把帧形态异常列为排除条件，一律没有兜底信号、照 `off` 体面结束（5.1、5.5） |
| 额度试探（冷启动学习期） | 不变：兜底是同账号的重新生成，照原规则经准入；试探请求的成败照最终结果计 |
| `ACCOUNT_RPM_LIMIT`、出口限速 | 兜底与 5.8 的退路重发都经 `ReserveRegeneration`，不准入时不在本账号重发（写 L4/L7 原因）；5.8 的退路不准入时由 app 层换号再试（不冷却） |
| 首事件超时 / `REQUEST_TIMEOUT` | 扣住时暂停首事件计时；`regenerationTimeShort` 用扣住前的耗时；提前开的搜索让首事件变晚（与 `-online` 相同，11.R8） |
| `ABNORMAL_FINISH_ERROR` | 不变（5.7） |
| 降级判定 | 计时从第一块正文开始，扣住思考与搜索都发生在正文之前，不受影响 |
| 停止序列 | 匹配器只处理正文，正文到来时扣住已放出；不受影响 |
| 工具约束（toolGuard） | 不相交（自动工具只对没声明工具的请求，契约为 nil） |
| HideThinking / `-nothinking` | HideThinking 下不带签名的思考本来就丢弃，带签名的换成签名事件后照样扣住；`-nothinking` 只在协议层隐藏，扣住对客户端无感 |
| 原生预填充 | 照常；原生续写被拒的 400 仍走原规则（5.8） |
| 官网续写（能力码 91） | 照常开，待实测（11.R6）；第一轮写到上限走延长时钩子不保留信号，第二轮起观察器失效（5.5）；之后的核对轮同样算第二轮起 |
| 截断（`Truncate`） | 自动工具在截断之前加上，计数包含工具（3.3） |

---

## 7 对外表现、日志、标志

### 7.1 各格式客户端看到什么（除 Anthropic 一处外照 `-online` 的路径）

| 入口 | 搜索、读网页的来源 | 代码执行 | 兜底成功时 |
|---|---|---|---|
| OpenAI Chat | `annotations` 的 `url_citation`（非流式 openai.go:1073-1075，流式在末尾 :1201-1202） | 代码与结果以 Markdown 进正文（openai.go:1180-1190、1333-1340），会进入酒馆等客户端的聊天记录 | 只看到成功那次的思考与正文 |
| Responses | 只有 `annotations`（responses.go:603、1246-1254）；**不发** `web_search_call` 项（客户端没声明 web_search，responses.go:591、907 与 responses_google_tools.go:91-93 以客户端声明为门） | `code_interpreter_call` 项照发（不看声明，responses.go:590） | 同上 |
| Gemini | `groundingMetadata`（gemini.go:1152-1156、1728-1733） | 原生 `executableCode`/`codeExecutionResult` part | 同上 |
| Anthropic | **自动打开的搜索**（所有者 12-14 确认，12.Q1）：不输出 `server_tool_use`/`web_search_tool_result` 块、不报 `usage.server_tool_use.web_search_requests`；有来源时走现有“没有搜索查询”的写法，`Sources:\n- [标题](链接)` 追加在正文末尾（anthropic.go:975-981、1282-1290 的 `renderCitationsMarkdown`），会进入聊天记录。客户端自己声明了 `web_search` 或用 `-online` 时照旧（anthropic.go:835、1278 的 `anthropicSearchBlocks`，:863、1320 报次数） | Markdown 进正文（anthropic.go:963-973、1156），会进入聊天记录 | 同上 |
| Interactions（非 Omni） | 不输出来源（只有 NB3 图片搜索的图片来源例外，见 [protocol.md](protocol.md#nb3-图片搜索的来源)，自动打开的搜索只搜网页） | Markdown（interaction_output.go:96） | 同上 |

结束原因、用量的写法与 `-online` 相同；兜底时只交出最后一次的用量（原规则）。

**Anthropic 一处的实现**（12.Q1，所有者 12-14 确认）：`aistudio.Event` 新增 `AutoSearch bool \`json:"-"\``；Generate 在交出 `EventGrounding` 时，若这次发送的 `google_search` 是自动加的（不是客户端声明、也不是 `-online`），给事件置 `AutoSearch`。api 层 `anthropicSearchBlocks` 跳过带 `AutoSearch` 的事件：于是 `searchCount` 为 0、`result.citations` 不清空，走现有的 Markdown 来源写法。`off` 时没有自动搜索、从不置位，逐字节不变；Responses 已经以客户端声明为门，不需要改；OpenAI Chat、Gemini 的来源没有计费含义，不改。

### 7.2 日志行原文

全部写进该请求的进度日志（经 `ReportRequestInfo`/`ReportRequestNote`，有观察者时同步进排查记录时间线）。**不含**用户正文、提示词、上游结束说明原文与搜索词；`<名字>` 只是标识符。

| # | 级别 | 何时 | 原文 |
|---|---|---|---|
| L1 | INFO | 提前打开（每请求一行；换号后的尝试决定相同不重复） | `自动打开内置工具 \| 提前打开 google_search \| 依据=联网/搜索类词语 \| 客户端没声明工具（AUTO_BUILTIN_TOOLS=early）`；多个工具与依据用顿号连接，如 `提前打开 google_search、url_context \| 依据=时效信息类词语、网页链接` |
| L2 | INFO | 词表命中但不打开、兜底打开过的工具这次加不上、安全网去掉（每请求每工具一行） | `自动打开内置工具 \| 不提前打开 code_execution：模型目录没有 code_execution 能力 \| 依据=运行代码/计算类词语`；原因取 3.1 的原文，另有 `这次的模型不支持兜底打开过的 google_search`、`编码前校验不通过，已去掉自动工具` |
| L3 | WARN | 兜底重新生成（每次一行，ReportRequestNote） | `自动打开内置工具 \| 客户端还没收到内容，模型去调没开的 google_search：同账号打开它重新生成 \| 第 1/2 次 \| 迹象=结束原因 malformed_function_call，结束说明里的调用 google_search \| 本次耗时=3.2s \| 输入=已打开 google_search，已换随机后缀` |
| L4 | INFO | 有信号但没兜底（每请求每工具一行） | `自动打开内置工具 \| 模型去调 google_search，但重新生成次数已用完（2 次），按原有规则处理 \| 迹象=幽灵函数调用 google_search`；原因还有 `模型目录没有 google_search 能力`、`本请求已打开过 google_search`、`请求里有带凭据或一次性参数的链接`、`思考已扣住满 15 秒`、`剩余期限不足（…）`、`账号冷却至 15:04:05（原因=…）` 等 `ReserveRegeneration` 原文、`客户端已收到内容（不改工具，救援轮的工具与第一轮逐字节相同）`、`流式请求没有查资料类字眼，思考未扣住`（流式、没命中 4.8、已交出的只有思考时代替上一条；因思考已交出而截不住的幽灵调用、代码执行片段不算思考以外的内容，5.3）、`请求已结束`、`续写循环没有交回第一轮`（5.5 判定后核对，按构造不出现） |
| L5 | INFO | 第一次扣住思考（每请求最多一行） | `自动打开内置工具 \| 思考先扣住，等正文开始或本次生成结束再交出（模型若去调没开的内置工具，可同账号打开它重新生成） \| 首个上游事件=1.2s` |
| L6 | INFO | 流式扣住满上限放出（每请求最多一行；在 `admit` 或 `resolve` 里发现到限时写） | `自动打开内置工具 \| 思考已扣住 15s，先交出；这次生成之后不再因模型调内置工具而重新生成` |
| L7 | WARN | 5.8 情形一、二的退路（每请求最多一行） | `自动打开内置工具 \| 上游拒绝了带自动工具的请求（HTTP 400），去掉 google_search 原样重发`；情形二写 `（搜索额度 HTTP 429）`；不准入时写 `…，但<ReserveRegeneration 原文>，不在本账号马上重发，交给生成服务再试（不冷却账号，之后的尝试不带自动工具）`；本请求已用过时写 `…，但本请求已重发过一次，按原规则返回错误` |
| L8 | INFO | 退路重发成功、开始记忆 | `自动打开内置工具 \| 去掉自动工具后上游接受：gemini-x（Playground）暂不自动打开内置工具（至 15:04:05）` |
| L9 | INFO | 设置变化（hot_config.go:395-397 旁） | `自动打开内置工具设置已更新并立即生效 \| AUTO_BUILTIN_TOOLS=early（提前开 + 失败兜底）`；`fallback` 写 `（失败后才开）`，`off` 写 `（关闭）` |
| L10 | WARN | 5.8 情形三，或带自动工具的发送首事件超时（每请求最多一行） | `自动打开内置工具 \| 带自动工具的发送遇到 HTTP 429（分不清是否由自动工具引起）：照原规则处理，本请求之后不再自动打开内置工具`；状态码照实写（429、500、503 等），首事件超时写 `遇到 首事件超时（…）`，不附错误文案 |

- 观察器扣住思考期间 app 层的说法（runtime.go 的首事件等待与 generate_context.go 的扣住期间到期）：扣住超过首事件等待的提示时间（15 秒）时写 INFO `自动打开内置工具：思考先扣住，等正文开始或本次生成结束再交出 | 已等待=15s | 模型=… | 网络字节=… | 最近网络=…`，交出时写 INFO `自动打开内置工具：扣住的上游事件已交出 | 等待=16.003s | 事件=reasoning | 模型=…`（代替工具约束的“生成服务扣住上游事件等待工具调用”与“扣住的上游事件已交出”）；扣住期间到期的错误文本写 `本服务扣住期间空闲期限 … 到期（自动打开内置工具扣住思考，上游没有动静）`、`本服务总时长上限 … 到期（自动打开内置工具扣住思考）`。判断（`autoToolsHolding`）：`AUTO_BUILTIN_TOOLS` 不是 `off`、不是 `full-`（照旧写一次性交付的说法）、工具约束不要求必须调用（工具约束只在客户端要求必须调用时扣住，观察器只在客户端没声明工具时武装，两者互斥）；`off` 时逐字节不变。扣住期间首事件还没交给 app 层，所以首事件之后的“事件流停顿 / 事件流恢复”在扣住期间不写；访问日志的 `first_event_ms`、排查记录的首事件时间与“上游第一个事件在第 N 秒才到达”的发现都按交出时刻算（与工具约束、`full-` 扣住时相同），非流式思考很长时会看到这条发现，以 L5 的“首个上游事件=”为准。
- 中断记录（interrupt_record.go）格式不变；兜底那次的“下一步”为 `同账号重新生成（输入=已打开 google_search，已换随机后缀）`。
- 现有“同账号重新生成 | … | 上游说明=<前 200 字>”与“上游结束说明”两行照旧（只在原有分支写），本功能的行不附上游说明；是否收紧那两行另行决定（survey-behaviour §0 第 6 条，不在本期）。
- docs/logging.md 在“自动续写与抗截断”之后新增一节“自动打开内置工具”，登记 L1–L10 与新标志。

### 7.3 请求标志、账本与 request.finished

- `requestFlagOrder`（request_flags.go:67）在 `tool_history` 之后追加 11 个：`auto_search`、`auto_url`、`auto_code`、`regen_search`、`regen_url`、`regen_code`、`want_search`、`want_url`、`want_code`、`auto_used`、`auto_off`。`RequestFlags` 本身不变（它算的是客户端的请求），新标志都经 `interruptRecordFrom(ctx).addFlag`（interrupt_record.go:91-102，`wrap` 的先例 wrap.go:288）在 Generate 里补上，经 `OnFlags` 进访问日志、账本 `req_flags` 列（request_logging.go:73、276）与 `request.finished`。已有标志的位置不变（`insertRequestFlag` 按序号插入）。

| 标志 | 含义 |
|---|---|
| `auto_search` / `auto_url` / `auto_code` | 本请求某次尝试提前打开了该工具 |
| `regen_search` / `regen_url` / `regen_code` | 本请求兜底打开了该工具 |
| `want_search` / `want_url` / `want_code` | 模型想调该工具但没打开（原因见 L4） |
| `auto_used` | 自动工具确实用上了：交出的输出里有带查询或来源的 `EventGrounding`、或代码执行片段，且这次发送带自动工具（用于统计提前开的误报：`auto_search` 而没有 `auto_used` 即“开了没用上”）。重新生成放弃的那次不算；`full-` 扣住、随错误丢掉的不算；`full-` 救援换号时之前扣住的来源随续写状态交出，接手的 Generate 交出时、或换不成号按 partial 交出时照样算 |
| `auto_off` | 本请求因上游报错停用了自动工具（5.8 三种情形任一） |

- 账本不加列；`recovery`、`interrupts` 不变。`no_tools`、`google`、`ask_search`、`ask_url` 仍描述客户端的请求（4.6），所以“`no_tools` + `auto_search`”表示“客户端没开、网关替它开了”。
- `tools/diag_truncation.sh`：“要求联网但没开工具”一项排除提前打开过任何工具（`auto_search`、`auto_url`、`auto_code`：发出去的请求已带工具）或兜底打开过搜索（`regen_search`）的记录（与 4.6 日志、管理页标签同一口径；原先按任意 `auto_*`/`regen_*`，12-17 改），另加一行“自动打开内置工具：提前打开 N（其中用上 M），兜底打开 K（即兜底额外发送 K 次），想调没打开 J，因上游报错停用 E”（commit 2）。K 为全部记录里 `regen_*` 标志的个数之和（每个兜底打开的工具对应恰好一次额外发送）。

### 7.4 管理页请求卡片标签

在 `requestTruncationTags`（web/src/antiTruncation.ts:265-370）里，排在“要求联网但没开工具”之前；提前打开过任何工具（`auto_search`、`auto_url`、`auto_code`：发出去的请求已带工具）或兜底打开过搜索（`regen_search`）时不再显示“要求联网但没开工具”（`askSearchSuppressed`；原先按任意 `auto_*`/`regen_*`，12-17 改为与 4.6 日志同一口径）。工具显示名：中文 搜索 / 读网页 / 代码执行，英文 Search / URL context / Code execution。

| 键 | 中文 | English | 色调 | 悬停说明（中文） |
|---|---|---|---|---|
| `logs.autoToolsEarly` | 已自动打开：{tools} | Auto-enabled: {tools} | info | 请求没声明工具，最后一条用户消息里有联网搜索、读链接或运行代码的迹象，网关第一次就打开了对应的内置工具（AUTO_BUILTIN_TOOLS=early）{used} |
| `logs.autoToolsRegen` | 重新生成时打开：{tools} | Enabled on regeneration: {tools} | info | 模型去调没开的内置工具而失败，客户端还没收到内容，网关在同一账号打开该工具重新生成（每打开一个工具即多发一次，占用交出前重新生成的每请求 2 次） |
| `logs.autoToolsWanted` | 模型想调：{tools}（没打开） | Model wanted: {tools} (not enabled) | warn | 模型去调了没开的内置工具，但没有打开（模型不支持、已交出内容、重新生成次数用完、链接带凭据等），原因见请求日志 |
| `logs.autoToolsOff` | 自动工具已停用 | Auto tools disabled | warn | 带自动工具的发送遇到上游错误（400、429、5xx），本请求之后不再自动打开内置工具，原因见请求日志 |

`{used}`：有 `auto_used` 时为“；工具已用上”，否则为“；这次没用上”。

---

## 8 安全与边界

1. **拦截不兜底**：`SAFETY`、`RECITATION`、`LANGUAGE`、`BLOCKLIST`、`PROHIBITED_CONTENT`、`SPII`、`provider_N`、解码器保留的未知名称、读不出的结束原因、输入被拦截（promptFeedback）、策略提示帧嫌疑、`MALFORMED_RESPONSE`、判定表第 16a 行，一律**没有兜底信号**，不因它打开内置工具重来。交出之后的上游拦截在抗截断范围内由续写循环照判定表第 16、17 行断点续写（与 `off` 相同，自动工具不插手；救援轮的工具不变，5.6）。普通请求与 legacy `long-` 按 `hintExcludedFinish`（tool_unavailable_hint.go）与上游拦截类结束原因排除（这两类请求不判帧形态，与现有交出前重新生成同口径）；抗截断范围的第一轮另按本轮帧形态异常、只出现过读不出的结束原因、写到单轮上限排除（钩子的 `excluded`，5.1、5.5）——钩子在判定之前，结束事件上还没有 `policy_frame`，只靠 `hintExcludedFinish` 排除不掉。扣住的思考、截住的调用与片段在本次结束时原样放出（同一个缓冲，按到达顺序），随后原有分支照原样处理：交出前不重来、不换号、不加任何东西，结束原因原样；抗截断范围内交出后的上游拦截照判定表续写。保留的信号要么由 5.4 消费、要么在出口前放出（5.3 的不变量）。安全必测第 1–5、10 条在 `early` 下各跑一遍（10.E11、10.F8）。
2. **不改写用户内容**：只往发往上游的请求里加工具；用户消息、系统提示、历史一字不改。兜底去掉包裹时由 `unwrapRequest` 恢复客户端原始的系统提示与工具字节，再按现有规则加结束标记规则（系统指令末尾一段，3.5.1 原文）。不加任何“已为你打开搜索”的提示词。
3. **关闭时逐字节不变**：`off` 时（以及没有应用过设置时，2.2）`request.AutoTools` 为 nil；aistudio 的 `applyInitial`、观察器、新分支、5.8 的退路与停用、L1–L10、新标志、`Event.AutoSearch`、`noteAskSearchWithoutTools` 的新参数分支都以它为前提，观察器为 nil 时 `emitEvent` 走原路径；`wrapRoundInfo.builtin` 只多记不读；`requestFlagOrder` 只在末尾追加；`Tools.Dropped`、`AutoTools`、`Event.AutoSearch` 都是 `json:"-"`；api 层新增的 `RawMessage` 字段只用于置 `Dropped`，不改映射、不改解码出错时的错误文字（3.1，探针实测）。唯一会变的金样是含配置正文与 `.env` 的那几处（`cluster_off_golden.json` 的 `GET/PUT /api/config` 与保存后的 `.env`，K6），按 docs/handoff.md 第 4 节第 3 条在不含本改动的基准副本里重新生成，是唯一例外；另加“关闭金样”逐字节比对生成请求，并用 `early` 做敏感性检查（10.B）。
4. **不对客户端声明了工具的请求动手**：3.1 第 5、6 条；包括协议层映射时丢掉的工具写法（Anthropic 工具搜索、toolset 与 `mcp_servers`，Gemini snake_case 与不支持的工具，OpenAI 旧版 `functions`/`function_call`）与 `-online`。
5. **交出后不改工具**：5.6；安全必测第 7 条扩充“自动工具在救援、核对、延长、换号续写各轮保持不变”。
6. **不换号**：自动工具不引入任何新的换号条件；换号仍只认 429、401 与由 429 写入的额度类冷却。唯一的例外沿用原生续写被拒的先例（`PrefillRetryError`）：上游因本服务自动加的工具报 400 或搜索额度 429、本账号又不能马上去掉工具重发时，交给 app 层换号再试（`AutoToolRetryError`，不冷却；原账号仍留在候选里，没有其他可用账号时在原账号排队等名额，指定账号的请求在原账号再试），再试的尝试已停用自动工具、就是客户端原来的请求；明确拦截（含输入被拦截、读不出的结束原因之后的流尾错误）不在此列，照旧如实返回。能认出是搜索额度的 429 不交给 app 层冷却（准入时去掉自动工具同账号重发一次）；分不清原因的 429/5xx 照原规则，只是本请求之后不再加自动工具；模型额度 429 与过载照原规则、不停用（5.8）。
7. **日志与机密**：日志只记类别、工具名、标识符、状态码与判断原因；不写用户文字、结束说明原文、搜索查询、链接与错误文案；代码与文档不写真实邮箱、Key、服务器地址（示例用 example.com）。
8. **计费与额度如实写进 README**（2.5“代价”“失败兜底的次数”两条）：每请求上限不变，但先思考再去调工具的请求会多发 1–2 次（可在 `regen_*` 与 L3 里数到）；打开工具后更慢、用量更多；上游可能对搜索另有次数限制，额度用完可能返回 429 使账号冷却；流式请求只在最后一条用户消息带查资料类字眼时扣住思考（4.8），通常最多晚约 15 秒（以 15 秒后上游的下一个事件为准），其他流式请求的思考照常实时显示；升级后默认开启。
9. **对外错误**：不新增任何对外文案；退路重发仍失败时返回上游原错误的现有映射。
10. **读网页的外部访问**：打开 `url_context` 会让 Google 服务器访问消息里的链接（`off` 时不会发生）。请求里出现带凭据或一次性参数的链接时既不提前开、也不兜底开（4.3）；README 写明。
11. **下游计费**：Anthropic 入口对自动打开的搜索不报 `web_search_requests`、不输出搜索块（所有者 12-14 确认，12.Q1），避免用户没要求搜索（包括词表误开）却被中转按次计费。

---

## 9 改动清单（建议 2 个提交）

### 提交 1：后端（配置、热更新、aistudio 自动打开、标志与日志、测试）

| 文件 | 位置 | 改动 |
|---|---|---|
| internal/config/config.go | :142-148 `configKeys`；:180-198 枚举区；:301-315 字段；:462-465 `Default`；:662-672 `Load`；:824-827 `saveValues`；:909-915 `Validate`；JSON 往返 :1025-1028、:1091-1094、:1161-1164、:1243、:1309-1312 | `AUTO_BUILTIN_TOOLS` 键、三个常量、`NormalizeAutoBuiltinTools`/`AutoBuiltinToolsOrDefault`、`Config.AutoBuiltinTools string \`json:"auto_builtin_tools"\``、默认 `early`、读写与校验 |
| internal/config/invalid.go | :181-182、:411-412 | 无效值按默认启动并提示 |
| internal/api/admin.go | :900-909 `RuntimeConfig` | `AutoBuiltinTools *string \`json:"auto_builtin_tools,omitempty"\`` |
| internal/api/anthropic.go | :13 起 `anthropicRequest`；:739-741；:835、:1278 `anthropicSearchBlocks` 调用处 | 丢掉 `tool_search_tool_*`、`*toolset*` 时 `mapped.Dropped = true`；新增 `MCPServers json.RawMessage \`json:"mcp_servers,omitempty"\``，非空数组置 `Dropped`（Anthropic 映射测试里按 `Tools` 整体比较的用例相应补上这个字段；它是 `json:"-"`，对外与排查记录都不变）；`anthropicSearchBlocks` 跳过带 `AutoSearch` 的来源事件（7.1，12.Q1 所有者已确认） |
| internal/api/gemini.go | :304-317 `geminiToolGroup`；:999-1069 `mapGeminiTools` | 加 snake_case 与不支持工具的 `json.RawMessage` 字段（3.1 列表，均 `omitempty`），有非 `null` 值时 `Dropped = true`；不加自定义 `UnmarshalJSON` |
| internal/api/openai.go | :20 起 `chatRequest`；映射处 | 加 `Functions`、`FunctionCall` 两个 `json.RawMessage` 字段，非空时 `Dropped = true` |
| internal/app/runtime.go | :194-196 启动应用；:3259-3261 设置字段；:5394 之后取快照；:5518 挂 `AutoToolState` | 2.2（没有应用过设置时为 `off`）、3.4 |
| internal/app/auto_tools.go（新） | — | 设置结构、`setAutoBuiltinTools`/`autoBuiltinTools`、`summary()`（L9 用）、快照函数 |
| internal/app/hot_config.go | :200-230 `liveFieldsEqual`（:219 附近）；:257-264 比较；:349-350 应用；:395-397 日志 | 热更新与 L9 |
| internal/app/admin.go | :1574-1592 保存合并（旧版页面缺字段沿用现值）；:1741-1744 构建；:2379、:2446-2449 读取 | 配置接口 |
| internal/app/lifecycle.go | :1004-1018 `sameDataConfig` | 不需重启 |
| internal/aistudio/types.go | :192-198 `Tools`；:348 附近 `GenerateRequest`；`Event` | `Tools.Dropped bool \`json:"-"\``；`AutoTools *AutoToolsOptions \`json:"-"\``；`Event.AutoSearch bool \`json:"-"\``（7.1） |
| internal/aistudio/auto_tools.go（新） | — | `AutoToolsOptions`、`AutoToolState`（`NewAutoToolState`、`ContextWithAutoToolState`；`disabled`、`fallbackUsed`）、`autoEligible`、`autoTriggers`（4.2–4.4 原文）、`holdHints`（4.8 原文）、敏感链接判断（4.3）、`builtinCallName`/`builtinToolFor`（5.2）、`applyInitial`、信号求取、L1–L10 常量、标志名、拒绝记忆（`Client` 上的 map，400 为 30 分钟，搜索额度 429 按重试时间） |
| internal/aistudio/auto_tools_watch.go（新） | — | `autoToolWatch`（5.3）：`arm`、`admit`、`holdExpired`、`resolve`（含 `excluded` 参数与 `commit` 闭包）、`committed`、`consume`、`giveUp`、`release`、`reset`、`firstEventElapsed`、`pending`、`noteAfterDelivery`；包级变量 `autoToolThoughtHoldLimit` |
| internal/aistudio/quota.go | `QuotaCooldownForError` 旁 | `searchQuotaError`（5.8 情形二） |
| internal/aistudio/regenerate.go | :52-96 | `RegenerationBudget.Remaining()`（只读） |
| internal/aistudio/generate.go | :703 之后（`interaction` 提前、`applyInitial`）；:823 `rounds.auto`；:824-827 `noteAskSearchWithoutTools` 新参数；:863-875 首次发送的退路与停用；:956-958 `firstEventElapsed`；:959-1016 `emitEvent` 抽出 `deliverOne`、插 `watch.admit`、交出来源事件时置 `AutoSearch`；:1046-1047 之后 `watch.resolve`；:1089 之前兜底分支与流尾错误分支；:1232-1236 `watch.reset()`；:1243-1248 重发的退路与停用；重发循环结束后（:1258）`watch.release()`；:1280 起出口前 `noteAfterDelivery`、`auto_used` | 5.3–5.8、7.1、7.3 |
| internal/aistudio/continuation.go | :671-689 `longOutputRounds.auto`；:702-713 `mayRegenerate`；:1381 与 :1411 之间 round 0 钩子（`excluded`）；判定之后的核对与每轮末 `noteAfterDelivery`（:1534 附近） | 5.5、5.6 |
| internal/aistudio/wrap.go | :488-498 `rewriteFinish`；:507-511 `unpack` 幽灵分支；:649-665 `wrapRoundInfo.builtin` | 5.5 |
| internal/aistudio/resume.go | `ResumeState` 字段与构造处；:168-176 `restoreInjection` 之前 | `autoTools` 记下与恢复（3.4） |
| internal/aistudio/request_flags.go | :67 `requestFlagOrder` | 末尾追加 11 个标志 |
| internal/aistudio/tool_unavailable_hint.go | :194-199 | `noteAskSearchWithoutTools` 在自动工具负责搜索时不写 |
| 测试（新） | aistudio：auto_tools_test.go、auto_tools_watch_test.go、auto_tools_generate_test.go、auto_tools_continuation_test.go；app：auto_tools_config_test.go、auto_tools_entries_test.go、auto_tools_off_golden_test.go + testdata/auto_tools_off_golden.json、auto_tools_off_golden_sensitivity_test.go（只在新树）；api：auto_tools_dropped_test.go；config：auto_builtin_tools_test.go | 第 10 节 |
| 金样 | internal/app/cluster_off_golden_test.go:58 `clusterOffConfigKeys` 加键；testdata 中含配置的金样 | 按 handoff 第 4 节第 3 条在基准副本里重新生成（K6） |

### 提交 2：管理页与文档

| 文件 | 位置 | 改动 |
|---|---|---|
| web/src/types.ts | :1339-1347 | `auto_builtin_tools?: 'off' \| 'fallback' \| 'early'` |
| web/src/components/SettingsPanel.vue | :119-122、:185-188 可编辑键；:858 校验；:991-994 下拉 getter 旁；:2700 之后模板 | 2.6 |
| web/src/i18n.ts | :505-520、:2813-2830 旁 | 2.6、7.4 的中英键 |
| web/src/antiTruncation.ts | :265-370（:342-354） | 7.4 的标签与抑制规则 |
| README.md、README_en.md | 模型后缀表 `-online` 一行（:339）、新小节、配置表 `FULL_OUTPUT_WRAP` 之后（:916 附近）、故障排除“长回复中途截断或重新生成”（:1567）补一句 | 2.5 |
| .env.example | `FULL_OUTPUT_WRAP` 一段之后（:326 附近） | 2.4 |
| docs/logging.md | “自动续写与抗截断”之后（:1196 附近）；:1065 `req_flags` 一行 | 7.2、7.3 |
| docs/anti-truncation.md | 3.14.3 最后一条、3.14.4、第 5 节安全必测第 7 条 | 改为指向本文：“自动打开内置工具见 docs/auto-tools.md”；第 7 条补自动工具 |
| docs/development.md | 抗截断一节之后 | 实现位置、观察器、测试清单 |
| tools/diag_truncation.sh | :203-205 | 7.3 |
| 测试（新） | web 的 vitest（设置页、卡片标签）；internal/config/auto_builtin_tools_docs_test.go | 10.J、10.K |

提交说明照仓库惯例写现象、原因、改动与验证；提交 1 说明“`off` 时请求与 505ba73 逐字节相同（关闭金样），唯一变化的金样是配置正文与 `.env`”。

---

## 10 测试计划

全部用假上游与假生成服务，不联网（只用 example.com 与 127.0.0.1）。aistudio 层沿用 continuation_test.go 的 `longUpstream`、`longTextFrame`、`longFinishFrame`、`longToolFrame`、`longPart`（:30-71）与 regenerate_test.go 的帧构造；app 层沿用 regeneration_retry_test.go、long_output_round_test.go 的做法；新测试放新文件，不放 app/main_test.go。命令：`GOCACHE=… go test ./internal/...`、`go vet ./...`、`gofmt -l`、web 的 lint/test/build。

### A 配置与热更新

- **A1** `TestAutoBuiltinToolsConfig`（config）：默认 `early`；`.env` 写 ` Early ` 读成 `early`；空值读成 `early`；`maybe` 校验报 `AUTO_BUILTIN_TOOLS 必须是 off、fallback 或 early`、启动按默认并进无效项列表；保存写出 `AUTO_BUILTIN_TOOLS=early` 且位于 `FULL_OUTPUT_WRAP=` 之后；JSON 往返；`Config{}` 字面量按默认。合并后整体复查第 10 条：`false`、`0`、`no`、`off`、`disable`、`disabled`、`none`（不分大小写）读成 `off`，`true`、`1`、`yes`、`on`、`enable`、`enabled` 读成 `early`，都不进无效项，保存写规范写法；`maybe`、`2`、`offf` 等仍按默认 `early` 启动并进无效项，报错为 `AutoBuiltinToolsInvalidMessage`；app 层管理页提交 `false`、`Yes` 按 `off`、`early` 生效（`TestAutoBuiltinToolsHotReload`）。
- **A2** `TestAutoBuiltinToolsHotReload`（app）：`PUT /api/config` 改 `fallback` → 下一个请求 `AutoTools.Early=false`；进行中的请求（假上游阻塞住）沿用 `early`；L9 原文；改 `off` → 下一个请求 `AutoTools == nil`；旧版页面不带字段时沿用现值；只改这一项不触发重启（`sameDataConfig`）。
- **A2b** 默认值落点：经启动应用路径（与 runtime.go:194-196 相同的应用函数，`config.Default()`）建出的服务，下一个请求 `AutoTools.Early=true`；直接写 `trackedService{…}` 字面量、没有应用过设置的服务，`AutoTools == nil`（2.2）；`setAutoBuiltinTools("off")` 从 nil 改 off 返回“没有变化”。
- **A3** 金样：`cluster_off_golden.json` 等按 handoff 第 4 节第 3 条重新生成，`git diff` 只有新键所在的配置正文与 `.env` 行（人工审阅并写进提交说明）。

### B 关闭金样（逐字节）

- **B1** `TestAutoToolsOffGolden`（app，新）：场景矩阵——入口 {OpenAI Chat 流式/非流式、Responses 流式、Gemini 流式/非流式、Anthropic 流式/非流式、Interactions 非流式} × 上游 {思考 + 正文 stop；思考 + 10 `call:google_search{…}`；无思考 + 10；思考 + 幽灵 `google_search`；代码执行片段；提示“网络搜索最新新闻”+ 正常；提示带链接；提示“运行这段代码”；上游带搜索来源（`groundingMetadata` 有查询与来源）}，外加 `long-` 思考 + 10、`full-` 包裹 + 幽灵、普通请求 + safety、Gemini snake_case 工具、OpenAI 旧版 `functions`、Gemini 解码出错（`tools:["x"]`）各一。**假上游的模型目录必须带能力码 12、13、9**（否则自动工具根本不会动，金样是空测）。记录：每次上游请求体（随机后缀的零宽串归一为 `<nonce>`）、客户端响应字节、请求日志行（耗时、ID、时刻归一）、账本行与 `request.finished`。
  - **怎么做到“关闭”**：测试文件只用 505ba73 已有的接口，直接写 `trackedService{…}` 字面量构造服务，不经过 `config.Load` 与启动应用；按 2.2，新代码里没有应用过设置即 `off`。所以同一个测试文件在 505ba73 的基准副本里用 `-update` 生成金样（照 docs/handoff.md 第 4 节第 3 条），回到新代码直接比对，必须逐字节相同。不靠环境变量（`AUTO_BUILTIN_TOOLS` 只在 `config.Load` 里读，config.go:480，测试构造不经过它）。
  - **显式 off**：新树另有一个只在新树存在的辅助文件，同一组场景先 `setAutoBuiltinTools("off")` 再跑，结果与金样逐字节相同。
  - **敏感性检查** `TestAutoToolsOffGoldenSensitivity`（只在新树）：同一组场景在 `setAutoBuiltinTools("early")` 下运行，断言至少“提示‘网络搜索最新新闻’+ 正常”（上游请求体 wire[6] 不同）与“思考 + 10 `call:google_search{…}`”（上游发送 2 次；金样场景的提示“搜一下最新新闻”命中提前开的 S5，`early` 下第一次就带搜索、只发 1 次，所以这一例在 `fallback` 下跑，流式入口靠它命中 4.8 扣住思考）两例与金样不同，证明金样确实能区分 `off`。
- **B2** aistudio 层：`AutoTools == nil` 时现有全部测试不改即过（regenerate_test.go、rescue_test.go、wrap_test.go、continuation_test.go 等，含 :853 `TestGenerateNoRegenerateAfterThoughtOrToolCall`）。

### C 判定与词表（aistudio 单元）

- **C1** `TestAutoToolTriggers`：附录 B 全部正例、反例（含“改为只走失败兜底”的写法断言为不命中）；系统提示里有“你可以联网”“你是一个实时翻译助手”“You can browse files”不触发；前面要求联网、最后一条是“继续”不触发；代码块与行内代码里的词和链接不算；带随机后缀（零宽串）不影响；超过 2000 字只看首尾 500 字（中间放“联网搜索”不触发、结尾放触发）；返回值只有类别。
- **C2** `TestBuiltinCallName`：附录 B 取名表全部用例。
- **C3** `TestAutoToolEligibility`：3.1 每一行一个反例、一个正例：Anthropic 只带 `tool_search_tool_regex_*`（`Dropped`）、Anthropic 带 `mcp_servers`、Gemini `tools:[{"google_search":{}}]`、`[{"function_declarations":[{"name":"f"}]}]`、`[{"code_execution":{}}]`、`[{"fileSearch":{"x":1}}]`（都 `Dropped`，不开）、Gemini `[{"function_declarations":[]}]` 与 `[{}]`（空声明，可开）、OpenAI `functions:[{name:lookup}]` 与 `function_call:"none"`（`Dropped`，不开）、OpenAI `functions:[]`（可开）、`-online` 而模型不支持搜索、Gemini 空 `functionDeclarations`（视为没声明，可开）、`tool_choice` none/required、Interaction、Build 独有模型、结构化输出（schema 与 `application/json` 各一）、历史有函数调用、图片与语音模型、legacy `long-`（只兜底）、拒绝记忆期内、`AutoToolState.disabled`、请求里有敏感链接（`url_context` 不在可开集合，搜索仍可开）。另有一例“判断时机”：`early` 提前开了搜索后，无思考的 `10 + call:code_execution{…}` → 兜底打开代码执行（总条件按客户端请求算，不因已加搜索而失效）。
- **C3b** `TestAutoToolDroppedDecode`（api）：上面各写法的映射结果 `Dropped` 正确；`tools:["x"]`、`[1]`、`[{"functionDeclarations":"x"}]`、`[{"functionDeclarations":[{"name":1}]}]`、`requests` 包装里的类型错误等解码出错的错误文字与 505ba73 逐字节相同（探针 `autotools/revise/api/` 已实测加 `RawMessage` 字段的写法满足这一条，自定义 `UnmarshalJSON` 不满足）。
- **C4** `TestAutoToolSensitiveLinks`：4.3 的敏感链接判断：userinfo、`token`/`code`/`signature`/`X-Amz-Signature`/`access_token` 等查询键、reset/verify/unsubscribe/oauth/callback 路径都算敏感；`?id=2&page=3` 不算；敏感链接在系统提示或历史消息里同样阻止 `url_context`（提前开与兜底）；排障句“这个网站 https://example.com 打不开，报 502”“…/api/v1 文档里的 401 是什么意思”不提前开。合并后整体复查第 7、9 条另有 `TestAutoToolSensitiveLinksLenient`（附录 B 补的全部写法：分号、方括号、括号、引号、花括号、IPv6、同义键名、路径参数、片段、`www.`、JSON 转义，以及不算敏感的对照）与端到端 `TestAutoToolsSensitiveLinkEntries`（app，early，经 OpenAI Chat 入口：这些链接第一次发往上游时都不带读网页、没有 `auto_url`，普通链接照常提前开）。合并后复查第二轮第 5 条在两个测试里补嵌套下标（`user[password]`、`api[key]`、`data[access_token]`、`oauth[token]`、`[token]`、`data%5Baccess_token%5D`）、哈希路由片段（`#/verify?code=123456`、`#/oauth/callback?code=abc`、`#/home?token=abc`、`#/reset-password`）与 JSON 的 `\u0026` 写法，以及不算敏感的对照（`fields[name]=1&sort[order]=asc`、`#/home?page=2`、`\u0026page=2`、`#section-2`）；`autoSensitiveKey` 的单元表补下标写法。合并后复查第三轮第 1 条在两个测试里补紧挨着的几个链接（紧凑 JSON 数组、相邻的 Markdown 链接、逗号连写、JSON 对象里的数组、`www.` 与 JSON 转义的变体、查询值里嵌着的跳转链接）、只带键并以引号或括号收尾的写法（靠 `autoURLPattern` 那一遍）与一次性验证码键（`auth_code`、`verification_code`、`verify_code`、`sms_code`、`otp_code`、`passcode`），不算敏感的对照补紧挨着的普通链接与 `countrycode`、`zip_code`，端到端另有相邻的普通 Markdown 链接照常提前开读网页。
- **C5** `TestAutoToolHoldHints`：4.8 的正例（“搜一下最新新闻”“最新新闻”“今天比特币多少钱”“帮我查查”“https://example.com/a 讲了什么”“带 python 围栏代码块的消息”“算一下 3*7”“what's the news”“look it up”）与反例（“你好呀”“*摸摸头* 今天陪我玩吧”“现在你是一个猫娘”“继续”“我们走吧”“检查一下我的语法”）；提前开词表命中的必然命中（H0）；零宽串不影响；超过 2000 字只看首尾；返回值只有类别。合并后整体复查第 1 条：角色扮演叙述里的英文裸词（look up、run、news、search、price、weather、score、online、web、code、browse）、中文的“执行任务”“请严格执行”“运行一下扫描程序”、搜查/搜刮/搜身/搜集、“现在的情况”、“计算机”、“我查到了线索”与状态栏数字（“3/4 past noon”“35/100”“HP: 80/100”）不命中；同样的意思写成短语（search the web、look it up、latest news、weather today、stock price、run this code、source code）或带请求词（“计算 3/4”“calculate 35/100”）时命中；`TestAutoHoldHintDocExamples` 核对 README 两份、`.env.example` 与管理页帮助文字的举例。合并后复查第二轮第 3、9 条补的短语不波及叙述：“Could you look up at me?”“Can you search the room?”“我观察了一下目前的情况”“*在网上看到一个有趣的帖子*”“我在网上找了很久”不命中（命中的一侧见 10.L2 的 `autoHoldExpected`）。

### D 提前开

- **D1** 编码：Playground wire[6] 逐字节等于 3.2 表（三种单独、三种同时按固定顺序），请求仍为 11 项、没有第 14 项；可设分辨率模型的默认槽被替换；Build 请求体 `tools` 逐字节（`googleSearch` 在最后）。
- **D2** 模型不支持：不加、写 L2；`validateRequestedTools` 不因自动工具返回 400（安全网用例：构造目录与能力不一致时去掉全部自动工具照原请求发送）。
- **D3** `full-` + 提前开：不包裹（`工具包裹 | 不包裹：带 Google 内置工具`），系统指令带结束标记规则、没有 `final` 声明；`long-` 带标记；系统指令里没有任何工具说明。
- **D4** legacy `long-`：不提前开（L2 原因 `抗截断关闭的 long- 只做失败兜底`），失败兜底照做。
- **D5** 标志：`auto_search` 等插在 `tool_history` 之后，`no_tools`、`ask_search` 照旧；访问日志、账本、`request.finished` 三处一致；搜索事件出现时补 `auto_used`，没有时不补。
- **D6** `noteAskSearchWithoutTools`（合并后整体复查第 6 条改了口径）：只在本请求真的自动打开了搜索时不写——`early` 提前打开搜索（标志 `auto_search`）不写；`fallback` 兜底打开了搜索（`regen_search`）不写；`fallback` 而模型照常回答（没打开搜索）照写；`fallback` 兜底打开的是代码执行（`regen_code`）、搜索仍没开照写（管理页标签与诊断脚本对这类请求同样显示、照计，12-17 起三处同一口径，见 4.6）；`early` 提前打开读网页（`auto_url`）或代码执行（`auto_code`）时请求已带工具、不写，提前打开读网页后上游 400、同账号去掉工具重发（`auto_url`、`auto_off`）也不写，`off` 下同样的提示照写；`off` 照写（原文不变）；客户端声明过工具（`Tools.Dropped`、函数加 `tool_choice=none`、`-online` 加 none）、结构化输出、历史有函数调用、拒绝记忆期内、本请求已停用的请求在 `early`/`fallback` 下照写、与 `off` 相同，但本请求之前的尝试已自动打开过搜索、随后停用并换号的不写（合并后复查第二轮第 2 条，`TestAutoToolsAskSearchAfterDisableSwitch`：app，`long-`，第一次发送提前开搜索后遇分不清原因的 429 写 L10 换号，或 `ACCOUNT_RPM_LIMIT=1` 时 400 交给生成服务再试，`early` 整个请求 0 行、`off` 1 行）；救援换号接着写时每请求最多一行（`fallback` 第一次 Generate 没打开搜索、结束时写一行，接手时不再写）。
- **D7** L1 每请求一行：第一个账号的发送遇到带 `quota_metric` 的模型额度 429（与工具无关，不停用，5.8）换号，第二个账号同样提前开，L1 不重复。

### E 失败兜底（aistudio）

说明：E、F、G、H、I 组的流式用例默认用命中 4.8、但不命中提前开词表的提示（如“最新新闻”；“搜一下最新新闻”会命中提前开的 S5），不命中时的行为单独见 E14。

- **E1** 普通请求，思考 + 10 + `call:google_search{queries:[…]}`，流式与非流式：上游 2 次；第 2 次 wire[6] 为搜索、系统指令没有工具说明、随机后缀已换；客户端事件里没有第 1 次的思考，只有第 2 次的思考与正文，用量一次；`PauseFirstEvent` 被调用；L5、L3 原文，日志里不出现“最新新闻”等查询词与结束说明原文；标志 `regen_search`；中断记录第 1 段“已交出=否”“下一步=同账号重新生成（输入=已打开 google_search，已换随机后缀）”。
- **E2** 无思考 + 10：同上，不写 L5。
- **E3** 12 + `print(default_api.url_context(url='…'))` → 打开 `url_context`。
- **E4** 幽灵调用事件 `google_search`（有思考、无思考各一）：客户端收不到 `tool_calls`/`tool_use`/`functionCall`；第 2 次带搜索；`calledFunction` 为假。
- **E5** 代码执行片段（`ExecutableCode`）→ 打开 `code_execution`；片段没有交给客户端。
- **E6** 无信号对照：`call:lookup{}`（映射不到）、`other` 带 `print(google_search(…))`、只有思考 + 空 STOP 且提示要求联网：发送次数、客户端事件（内容与顺序）、结束原因、请求日志（除 L5 外）与 `AutoTools == nil` 时完全相同。
- **E7** 扣住后正常回答（思考 + 正文 stop）：客户端事件内容与顺序与 `off` 相同；流式在扣住满上限（测试把包级变量 `autoToolThoughtHoldLimit` 调成 50ms）时，下一个思考事件到来即先放出并写 L6，之后以 10 + `call:google_search` 结束 → 不兜底、`want_search`、L4 原因“客户端已收到内容…”；另一例：**思考停了、超过上限之后才来 10 + `call:google_search`**（中间没有任何事件）→ `resolve` 发现到限，不兜底，放出思考、写 L6 与 L4（原因 `思考已扣住满 15 秒`）、补 `want_search`，上游只发 1 次；再一例：无思考、幽灵调用被截住后超过上限才来结束帧 → 同样不兜底、调用照 `off` 交出。非流式不受上限影响。
- **E8** 计数（**都用无思考的帧**）：两种工具各兜底一次（1/2、2/2），第 3 次失败照原规则结束；`early` 提前开了搜索（提示“网络搜索最新新闻”）后，第 1 次无思考的 10 + `call:code_execution{…}` → 兜底打开代码执行（1/2），第 2 次请求的工具为搜索 + 代码执行；先原规则换后缀（1/2）再兜底（2/2）；次数用完时 L4 原文；`ABNORMAL_FINISH_ERROR=true` 时最终 502、文案“tried 3 times”。另一例：第 1 次思考 + 10 `call:google_search` → 兜底打开搜索；**第 2 次有思考** + 10 `call:code_execution{…}` → 不兜底（第二次已带工具，不扣思考，思考已交出），`want_code`、L4（`客户端已收到内容…`），上游共 2 次。
- **E9** 没有随机后缀（seed、温度 0、`REPEAT_PROMPT_NONCE=false` 各一）：照样兜底，输入只写“已打开 google_search”。
- **E10** 准入与期限：`ReserveRegeneration` 拒绝、剩余期限不足 → 放出扣住内容、写 L4、按原规则结束；**普通请求**断言结束形态与 `off` 时同样输入相同（除日志）；**`long-`/`full-`** 同样两例，断言钩子不保留信号（`commit` 在钩子里失败）、判定照 `off`（“只交出了思考 + 工具类原因”体面结束，`length` + `provider_finish_reason`、`recovery=partial:malformed`），客户端事件与结束原因与 `off` 逐字节相同，上游只发 1 次。准入被拒时 `regenerations` 已 `giveBack`（后续原规则的重新生成次数不受影响）。
- **E11** 上游拦截：思考 + `safety`、`recitation`、`language`、`blocklist`、`prohibited_content`、`spii`、`provider_20`、未知名称 `new_thing`、读不出的结束原因、`malformed_response`、promptFeedback（Playground 与 Build 写法各一）：不兜底、不换号，客户端事件与结束原因与 `off` 完全相同（`long-` 交出后的上游拦截照判定表断点续写，两种设置相同）。另一例 **“思考 + 幽灵 `google_search` 调用 + `safety` 结束”**：截住的调用随缓冲原样放出，客户端收到的 `tool_calls`（各入口的对应写法）与结束原因和 `off` 相同。策略提示帧嫌疑见 F8（只在抗截断范围内判定）。安全必测第 1–5、10 条在 `AUTO_BUILTIN_TOOLS=early` 下全部重跑。
- **E12** 模型三种工具都不支持：观察器不武装（不扣思考、不写 L5）；有信号时 `want_*` 与 L4“模型目录没有 … 能力”。
- **E13** Build 通道：`finishMessage`（JSON 字段）与 `functionCall` part 两种信号；第 2 次 Build 请求体带 `{"googleSearch":{}}`。
- **E14** 流式思考扣住的范围（12.Q4）：①流式、提示“你好”（不命中 4.8）、思考 + 10 + `call:google_search{…}`：思考实时交出（不扣、不写 L5、不调 `PauseFirstEvent`），上游只发 1 次，客户端事件与结束形态与 `off` 相同，写 L4（原因 `流式请求没有查资料类字眼，思考未扣住`）、补 `want_search`；“思考 + 幽灵 `google_search` 调用 + STOP”与“思考 + 代码执行片段”同样写这个原因（分别补 `want_search`、`want_code`），思考之后已交出正文时原因为 `客户端已收到内容…`；②同样提示、无思考 + 10 + `call:google_search{…}`：照常兜底（上游 2 次）；③同样提示的**非流式**：扣住思考并兜底（上游 2 次）；④流式、提示“最新新闻”（命中 4.8、不命中提前开）：扣住思考并兜底；⑤流式、`fallback` 模式、提示“网络搜索最新新闻”（命中提前开词表，经 H0 算提示）：扣住思考并兜底。`long-` 与不包裹的 `full-` 各补①④两例。

### F `long-` 与 `full-`（aistudio）

- **F1** `long-` 第一轮思考 + 10 + `call:google_search`：续写循环不写轮末报告，交回 Generate；Generate 打开搜索重新生成；系统指令里没有“无可用工具”；之后正文中途断流 → 断点续写轮的 tools、toolConfig 与重新生成后的第一轮逐字节相同（安全必测第 7 条扩充）。
- **F2** `long-` 第一轮思考 + `other`、思考 + `max_tokens`（无信号）：判定与 `off` 相同（`thoughtVerdict`、体面结束）。
- **F3** `long-` 交出正文后以工具类原因结束，四例：
  - 请求无工具，10 + `call:code_execution{…}`：异常结束续写 1 轮，tools 不变，系统指令加 3.14.1 第一段，`want_code`、L4（续写循环每轮末的观测，5.6）；
  - 提前开过搜索，**新写法** 10 + `call:code_execution{…}`（`malformed_function_call`）：只续写 1 轮、**不加任何说明**（`finishCallName` 取不出名字，4.6、11.R10），写 `want_code` 与 L4；
  - 提前开过搜索，**旧写法** 10 + `print(code_execution(…))`：续写 1 轮，加第三段“只能使用本次请求里声明的工具”，`want_code`、L4；
  - 提前开过搜索，幽灵 `code_execution` 函数调用 Part（`stop`）：按 `outcome.tools` 不续写（第 18 行），下一次说明判断加第三段的前提成立，`want_code`、L4。
- **F4** `full-` 包裹：第一轮 10 + `call:google_search`（说明被改写）与幽灵调用各一：去掉包裹、加结束标记、打开搜索；第 2 次请求没有 `final` 声明（Build 上没有 ANY + `["final"]`）；L3 输入“已打开 google_search，已去掉工具包裹（改用结束标记），已换随机后缀”；`req_flags` 含 `wrap` 与 `regen_search`。例外：`ANTI_TRUNCATION_MAX_ROUNDS=0` 时第 2 次请求没有包裹、也没有结束标记，L3 输入为“已打开 google_search，已去掉工具包裹，已换随机后缀”，不出现“改用结束标记”（5.5、附录 A29）。
- **F5** 不包裹的 `full-`（`FULL_OUTPUT_WRAP=false`）幽灵调用：不进扣住缓冲，打开搜索重新生成；之后正文照扣住一次交出。另一组为建不出续写计划的 `full-`（模型目录没有单轮输出上限，也不包裹），流式与非流式：幽灵 `google_search`、思考 + 幽灵调用、思考 + 10 + `call:google_search` 都兜底（上游 2 次，第 2 次带搜索，客户端看不到第 1 次的思考与调用）；无信号对照（幽灵 `lookup` 调用、思考 + 正文 `stop`）与 `off` 相同；交出正文后以 10 + `call:code_execution` 结束时不兜底、与 `off` 相同，写 L4“客户端已收到内容…”、补 `want_code`；Build 通道交出正文 + 幽灵 `code_execution` 调用 + `STOP` 之后流尾 13（解码以错误结束、`resolve` 不求信号，流尾错误随后按完成照做）时由 Generate 出口观测（5.6 检查点 2）写同样的 L4、补 `want_code`。
- **F6** 救援换号：提前开（或兜底）打开搜索后，救援中 429 换号接着写：新账号续写轮的 tools 与之前各轮逐字节相同（`ResumeState.autoTools`），即使新账号目录缓存里没有该能力也照原样。
- **F7** 官网续写计划（能力码 91）+ 提前开：编码不报错，延长轮复制原请求（含工具）。
- **F8** 策略提示帧嫌疑（复查意见第 1、11 条），`long-` 与不包裹的 `full-` 各两例，`early` 与 `fallback` 下各跑：①“幽灵 `google_search` 调用 + 最后一帧形态异常”；②“思考 + 10 + `call:google_search{…}` + 最后一帧形态异常”。另加包裹的 `full-` 一例：包裹轮两帧 `final`（参数不合法，记 mismatched、不交出，wrap.go:511-516）+ 形态异常的最后一帧 + 10 + `call:google_search{…}`。全部断言：上游只发 1 次；钩子 `excluded` 为真、不保留信号；客户端事件（含思考与调用的内容、顺序）与结束原因（`max_tokens` + `policy_frame`，或照 `off` 的写法）与 `off` 逐字节相同；不写 L3。
- **F9** 观察器在第二轮失效（复查意见第 9 条）：`full-` + 官网续写计划，第一轮只有思考就写到上限（`max_tokens`，延长）、第二轮出现幽灵 `google_search` 调用：与 `off` 相同（调用照常进 `full-` 的扣住缓冲、照原规则结束），钩子因 `excluded`（写到上限）不保留信号，第二轮 `admit` 一律放行。`long-` 同样一例。
- **F10** 判定后核对：用测试钩子强制让判定返回 `actionGraceful` 而钩子已保留信号，断言缓冲先于结束事件放出、`regenerations` 已 `giveBack`、写 L4“续写循环没有交回第一轮”。

### G 换号与改用其他模型（app）

- **G1** 第 1 个账号兜底打开搜索后，重新生成的那次发送遇到**带 `quota_metric` 的模型额度 429** → 换号：第 2 个账号第一次发送就带搜索，重新生成次数共用（第 2 个账号再失败时只剩 0 或 1 次）。
- **G1b** 同上但为**裸限流 429**：第 1 个账号照原规则冷却，第 2 个账号的尝试不带任何自动工具（`disabled`），L10、`auto_off`。
- **G2** `MODEL_FALLBACKS` 改用不支持搜索的模型：目标那次不带搜索、写 L2；`FallbackTargetUnsupported` 不因自动工具跳过目标。

### H 上游报错的退路与停用（5.8）

- **H1** 提前开的请求发送阶段 400 → 去掉自动工具重发成功 → L7、L8、`auto_off`；同模型同通道下一个请求不提前开、L2 原因为记忆期；30 分钟后（注入时钟）恢复。
- **H2** 重发仍 400 → 返回原错误（对外文案与 `off` 相同），不记忆。
- **H3** 兜底那次发送 400 → 同 H1；流尾 400 → 同 H1。
- **H4** 原生续写被拒的 400（`prefillRejectedError`）仍按原规则改回补用户消息，不当成工具被拒。
- **H5** 停用之后（复查意见第 3 条）：①400 退路重发后，模型再以 10 + `call:google_search{…}` 结束 → 不再兜底（观察器不武装），结果与 `off` 相同；②退路重发遇 429 → app 层换号，新账号的尝试不带任何自动工具（`applyInitial` 看到 `disabled`），也不扣思考；③退路已用过的请求再遇 400 → 照原规则返回错误，L7 写“本请求已重发过一次”。
- **H6** 搜索额度 429（`quota_metric` 含 `search` 或 `grounding`，另一例为文案含 `grounding`）：去掉自动工具同账号重发一次、不写账号冷却（`applyRateLimitCooldown`、坏号记忆、IP 端口限流都没有被调用）、成功后记忆（有 `RetryDelay` 时按它）；重发仍失败照原规则；这次发送不带 `google_search`（只带代码执行）时不算搜索额度，按 H7。
- **H7** 分不清原因的错误（裸限流 429、只靠文案判出的额度 429、发送阶段 500、流尾 5xx）：照原规则冷却、换号（与 `off` 下同样错误的 app 层处理一致），写 L10、补 `auto_off`；换号后的尝试不带自动工具；同一 Generate 里流尾 5xx 的原样重发去掉了自动工具。对照：带 `quota_metric`（不含 search/grounding）的模型额度 429、过载 503 high demand → 照原规则，**不停用**，换号后照常自动打开，不写 L10。

### I 五种入口 × 流式/非流式（app + api，假上游）

- **I1** OpenAI Chat：提前开搜索时 `annotations` 带 `url_citation`（流式在末尾）；兜底场景客户端只看到成功那次；代码执行以 Markdown 进正文。
- **I2** Responses：只有 `annotations`，没有 `web_search_call` 项；代码执行有 `code_interpreter_call`。
- **I3** Gemini：`groundingMetadata`；`includeThoughts=false`（HideThinking）时签名事件同样扣住、兜底后不交出第 1 次的签名。
- **I4** Anthropic：自动打开的搜索（上游带查询与来源）**没有** `server_tool_use`/`web_search_tool_result` 块、用量里没有 `server_tool_use`，正文末尾有 `Sources:` 列表（流式与非流式各一）；对照：模型名带 `-online` 的同一上游照旧输出搜索块与 `web_search_requests`（与 505ba73 相同）；`thinking.disabled`；客户端只带 `tool_search_tool_*` 或 `mcp_servers` 时不动手。
- **I5** Interactions（非 Omni）：正文正常、不输出来源；Omni 模型 `AutoTools` 无效、没有新标志与日志。
- 每个入口流式、非流式各一，普通、`long-`、`full-` 各一（组合按入口差异挑选，至少覆盖每个入口的三种前缀各一次）。

### J 管理页（vitest）

- **J1** 设置页：下拉三项、默认 `early`；旧版服务端缺字段按 `early` 显示；保存带 `auto_builtin_tools`；无效值提示；中英 i18n 键齐全。
- **J2** 请求卡片：`auto_*`、`regen_*`、`want_*`、`auto_used` 的标签文字、色调与悬停说明；有 `auto_search`、`auto_url`、`auto_code` 或 `regen_search` 时不显示“要求联网但没开工具”，只兜底打开了读网页、代码执行或只有 `auto_used`、`auto_off` 时照常显示（与 4.6 日志同一口径）；旧记录不显示。

### K 文档

- **K1** `TestAutoBuiltinToolsDocs`（config，照 anti_truncation_docs_test.go）：README×2、.env.example 写明键名、三个取值与默认 `early`、“升级后默认开启”、读网页由 Google 访问链接、搜索额度 429；README×2 与 .env.example **不出现**“不额外多发”字样；docs/logging.md 登记 L1–L10 的固定前缀与 11 个新标志；docs/anti-truncation.md 3.14.3 不再写“不自动给这类请求打开 Google 搜索”。

### L 误报对照

- **L1** `TestAutoToolTriggerCorpus`：仓库内自造的样例集（不含真实用户数据），四类：
  - **角色扮演**（91 条：原有 40 条，合并后整体复查第 1、2 条并入复查探针的 41 句酒馆角色扮演与 10 句状态栏、预设尾巴、科幻叙述，如“*I look up at her*”“"AI，执行程序！"”“*他运行这个程序*”“"Run the program, Jarvis."”“（系统提示：好感度 +5，当前 35/100）”“[以下为系统指令，请严格执行：…]”；含复查意见列出的全部句子：“*看了看窗外* 今天天气真好啊，我们去公园吧”“今天天气不错”“What's the weather like in your kingdom, my lord?”“我们去搜刮一下战利品吧”“去搜查那间屋子”“*在脑海里搜一下关于她的记忆*”“帮我搜集一些写作素材”“搜身”“最近家里大事多”“今天的头条是你哦~”“最近热搜体质的我”“Let's check online later, honey.”“Google it yourself, dummy!”“*She browses the web on her phone*”“The weather today is lovely, my lord.”“*reads the latest news from the capital*”“帮我搜一下他的口袋”等）：三类词表**误报必须为 0**；
  - **编程问答**（约 30 条，含“搜狗输入法怎么卸载”“搜索二叉树的时间复杂度”“搜索结果排序怎么实现”“当前热点代码路径怎么优化”“Check the web console for errors”“计算机网络第1-2章重点”“计算机专业就业率 95% 是真的吗”“运行程序时报错了 permission denied 怎么办”“执行脚本时权限不够”“这个网站 https://example.com 打不开，报 502”“https://example.com/api/v1 文档里的 401 是什么意思”）：误报数不超过写死的常数 2（v2 词表探针实测为 0，留余量给语料扩充）；
  - **翻译、日常问答**（各约 30 条）：误报数不超过写死的常数 2；
  - **应命中**（37 条，用户现场“网络搜索最新新闻”必在其中；合并后整体复查并入角色扮演里真的在要求上网查、问新闻与天气的 5 句，如“*掏出手机* 等等，我上网查查这家店的评价”“*看着窗外* 明天天气怎么样啊”；合并后复查第二轮并入排印撇号写法的“Give me today’s news”“What’s the latest news on AI?”）：漏报为 0。
  失败时打印命中的样例编号与类别（不打印原文到日志）。已知误开的带疑问时效问题（“今天天气怎么样”“现在气温多少度了”）单列为“应命中”，不放进角色扮演类，README 写明。
- **L2** `TestAutoToolHoldHintCorpus`：4.8 在 L1 角色扮演语料上的命中数不要求为 0，但写死上限（按实测值加少量余量固定，防止有人把表放宽到几乎全中）；日常问答类同样写死上限；L1“应命中”类在 4.8 上漏报为 0。合并后整体复查第 1 条收紧 4.8 之后：角色扮演 91 条命中 59 → 22，上限 24（原先 40 条时为 26）；日常问答 30 条 7 → 7，上限 9；编程问答 26 → 18、翻译 19 → 13（不设上限）；复查探针的 47 句 33 → 12，状态栏与预设尾巴 10 句 8 → 0；语料条数写死为 91 条，改了语料要同步上限与这里的前后对比。合并后复查第二轮第 3、9 条另加只要求扣住思考、不要求提前开的应命中句子 `autoHoldExpected`（14 句：排印撇号的“What’s the weather like in Paris?”、“Please search for …”“Could you look up …”“Can you search for …”、“What is the weather in Tokyo?”“how's/how’s the weather …”“How is the forecast for tomorrow?”、“俄乌战争最新情况”“最近的情况怎么样了”“近期疫情情况如何”、“上网看看最近有什么新电影”“网上有没有关于这个手机的评价”），漏报为 0；排印撇号写法的“Give me today’s news”“What’s the latest news on AI?”并进 L1 应命中（提前开，37 条）。补回之后角色扮演仍 22、日常问答仍 7、编程问答仍 18、翻译仍 13，角色扮演提前开误报仍为 0。

### N 合并后整体复查的回归测试

第 13 节“合并后整体复查”各条对应的测试（假上游，不联网）：

- **N1**（第 0、5 条）`TestAutoToolsLongFirstRoundHeldStall`（app，off/fallback/early × 流式/非流式，`long-` 第一轮只给一段思考后停住，期望与 off 一样断点续写救回，客户端内容与 off 相同）、`TestAutoToolsHeldFirstRoundDeadline`（generateContext 单元：扣住期间空闲与总时长上限 × 自动工具/`full-`/工具约束）、`TestAutoToolsLongRegenerationHeldStall`（兜底重新生成之后的那次发送在任何事件之前停住：照原规则 504）。
- **N2**（第 4 条）`TestAutoToolUpstreamDenied`（aistudio：第一次发送阶段 400、搜索额度 429、流尾 400、兜底之后的发送阶段 400，`ReserveRegeneration` 不准入时交出 `AutoToolRetryError`、L7 换号写法、`auto_off`、已停用）、`TestAutoToolsDeniedRetrySwitch`（app，`ACCOUNT_RPM_LIMIT=1`：换号后成功 200、不冷却、不写额度失败与账号切换、没有拒绝记忆；在 synctest 里核对换号前不退避，即耗时小于 `generateRetryBackoff(1)`；`retryableGenerateAccountError`、`egressCountsOther`）、`TestAutoToolsDeniedRetrySingleAccount`（app，号池只有一个账号、不固定账号，synctest：在原账号等每分钟窗口释放后不带工具再试、200、两次都在唯一的账号上、不冷却）、`TestAutoToolsDeniedRetryBoundAccount`（app，指定账号 `AccountID=alice`、号池里另有 bob，synctest，400 与搜索额度 429 各一例：在 alice 上等每分钟窗口释放后不带自动工具再试并成功、两次都在 alice 上、耗时 1 到 2 分钟、不冷却，进度写“原账号（指定账号）再试”，运行日志不写账号切换；合并后复查第三轮第 3 条，把分支条件改成指定账号直接以 400 结束的变异体会失败）。
- **N3**（第 7、9 条）见 10.C4 的两个测试。
- **N4**（第 8 条）`TestAutoToolUpstreamAfterUnreadable`（aistudio：普通请求只出现过读不出的结束原因、之后流尾 400 或搜索额度 429，流式与非流式，与 off 相同、只发 1 次；legacy `long-` 兜底之后的那次发送同样不走退路，走普通解码的模型与能力码 91、按官网续写编码的模型各一；对照：没有读不出的结束原因时照常走退路）。
- **N5**（第 1、2 条）见 10.C1（C1′、C3 的 program）、10.C5、10.L1、10.L2。
- **N6**（第 6 条）见 10.D6。
- **N7**（第 3 条）`TestAutoToolsFirstEventTimeoutDisable`（app，`FIRST_EVENT_TIMEOUT=2s`、第一次发送 3s 才返回：early 写 L10“首事件超时”、补 `auto_off`、换号后的尝试不带任何自动工具；fallback 与 off 不停用、不写 L10）。
- **N8**（第 10 条）见 10.A1。
- **N9**（合并后复查第二轮，第 13 节同名小节）：第 1 条见 N2 的 `TestAutoToolsDeniedRetrySingleAccount`；第 2 条见 10.D6 的 `TestAutoToolsAskSearchAfterDisableSwitch`；第 3、9 条见 10.C5、10.L1、10.L2；第 4 条见 N2 两个测试里 L7 的新写法；第 5 条见 10.C4；第 6 条见 N2 的耗时断言。每个测试都用 overlay 把对应改动回退核对过会失败。

### M 门禁

- `go vet ./...`、`gofmt -l` 为空、`go test ./...` 全过。直接构造 `trackedService` 字面量的 app 层测试天然是 `off`（2.2），预期不变；经启动应用或配置接口建服务的测试会拿到默认 `early`，失败用例逐个归类——本功能预期内的变化改为显式 `off` 保留原断言并另加 `early` 用例，预期外的修代码。web 的 lint、test、build；`go test -run '^(TestClusterOffGolden|TestExtraOffGolden|TestAutoToolsOffGolden|TestAutoToolsOffGoldenSensitivity)$' ./internal/app` 通过；安全必测第 1–11 条在 `early` 与 `off` 下各跑一遍。

---

## 11 风险与待实测项

| # | 风险 / 待实测 | 说明与缓解 |
|---|---|---|
| R1 | 上游是否接受自动工具 | 目录能力码由各账号 ListModels 实时给出，仓库里没有样本；三种工具同开、与思考等级等组合没有实测。缓解：5.8 的退路、记忆与停用；真机验收逐个工具试 |
| R2 | 思考扣住的体验 | 流式通常最多晚约 15 秒（没有定时器，到限由 15 秒后上游的下一个事件或结束帧触发放出，上游停顿时会更久；非流式无感）；长思考模型超过 15 秒就放出、这次不再兜底。待实测：用户常用模型从开始思考到去调工具的时长；必要时调包级变量；流式只对命中 4.8 的请求扣住（所有者 12-14，12.Q4），其他流式请求不受影响 |
| R3 | 名字写法覆盖 | 5.2 表里的推测项。按 `regen_*`、`want_*` 与 L3/L4 里的名字补表 |
| R4 | 词表误报与漏报 | 词表已收紧到明确意图（4.2），含糊写法交给兜底，漏报会多一些（由兜底接住，代价是多发一次）。用 `auto_search` 与 `auto_used` 的比例看误报，用 `regen_search` 看漏报；L1 语料（角色扮演误报为 0）防退化；带疑问的时效问题在角色扮演里仍会误开（README 写明，建议这类部署用 `fallback`） |
| R5 | 搜索的额度与报错形态 | 免费账号联网搜索是否另有每日次数、超了返回什么都没有样本。本期：额度指标或文案含 search/grounding 的 429 当作搜索额度（不冷却、去掉工具同账号重发一次、记忆）；认不出的 429 与 5xx 照原规则冷却、换号，但本请求之后不再加自动工具（5.8）。剩余风险：搜索额度若以裸 429 返回，第一个账号会被照原规则冷却（每请求最多一次，之后不再带工具）；本期不加进程内暂停（12.Q3，所有者 12-14 按推荐）。真机验收时观察 L10 与 `auto_off` 的数量 |
| R6 | 官网续写（能力码 91）+ 工具 | `-online` 今天也能这样组合，但续写 token 与工具同用没有专门验证 |
| R7 | 下游计费 | Anthropic 格式若对自动打开的搜索照报 `server_tool_use.web_search_requests`，new-api 等会按次计费（包括词表误开）。不报（7.1），所有者 12-14 确认（12.Q1） |
| R8 | 首字变慢与首事件超时 | 提前开的搜索发生在首个上游事件之前，可能被 `FIRST_EVENT_TIMEOUT` 判超时而换号（`-online` 同样存在）。合并后整体复查第 3 条起：带自动工具的发送首事件超时时本请求停用自动工具（L10、`auto_off`），换号后的尝试按 `off` 发送，不会每个号都带着搜索再超时一次。观察首事件超时率；对带自动搜索的请求放宽超时不在本期 |
| R9 | Interactions 不显示来源 | 现状如此（interaction_output.go），回答正文不受影响 |
| R10 | `finishCallName`/`wrapFinishCall` 对 `call:名字{` 写法的缺陷未修 | 中断记录的“工具调用片段”对新写法仍写“无”，`long-`/`full-` 救援轮的工具说明判断对新写法仍只按结束原因（K1）；带工具时新写法不算迹象、不加第三段（4.6、10.F3）。修它会改变 `off` 时的日志与判断，本期不做，是否另行修复见 12.Q2 |
| R11 | `long-` 钩子提交之后请求被取消 | 期限、准入、次数已提前到钩子里判断并提交（5.3、5.5），第一稿的“保留信号后放弃兜底、结束形态从 `length` 变成 `stop`”已消除。只剩“提交之后、重发之前请求被取消”（客户端断开或总期限恰在这一瞬到期）：此时放出扣住内容、按未交出的形态结束，请求本身已经结束，只在非 `off` 时 |
| R12 | 默认 `early` 改变升级后的行为 | 所有没声明工具、提示命中词表的请求会带搜索等工具，先思考再去调工具的请求会多发 1–2 次；README（小节开头一句加粗提示）、配置表、.env.example、管理页都写明“升级后默认开启，想保持原先行为请设 off” |
| R13 | 现有测试的预期 | 直接构造 `trackedService` 的 app 层测试天然是 `off`（2.2），不受影响；经启动应用或配置接口建服务、目录带能力码 12/13/9、提示命中词表的测试会变化，按 10.M 归类处理 |
| R14 | Gemini 拼错或不在列表里的工具键 | 3.1 用 `RawMessage` 字段接住官方工具字段的 snake_case 写法与已知的不支持工具；拼错或将来新增、不在列表里的键仍会被 Go JSON 静默丢掉，按没声明处理（这类请求今天本来就被静默忽略工具）。不用自定义 `UnmarshalJSON` 的原因见 3.1。官方新增工具字段时补表 |
| R15 | 读网页的外部访问 | `url_context` 让 Google 服务器访问消息里的链接。敏感链接规则（4.3）挡住凭据、令牌、签名与一次性用途的常见写法，但挡不住所有私密链接（如不带参数、靠路径中随机串保密的分享链接）。README 写明；对此敏感的部署可设 `fallback`（只在模型自己去调读网页时才开，仍查敏感链接）或 `off` |

**真机验收（所有者或部署后）**：
1. `gemini-3.8-flash` 发“网络搜索最新新闻”，流式、非流式各一：带来源，日志 L1，标志 `auto_search,auto_used`。
2. 发词表不认的“今天比特币多少钱”：若模型去调搜索，看 L5、L3 与 `regen_search`，记录思考被扣住多久。
3. 读网页（“总结 https://…”）、代码执行（“算一下 2 的 100 次方”）各一。
4. `long-`、`full-` 各一；Anthropic 与 Responses 入口各一（看来源形态）。
5. 跑 7 天后用 `diag_truncation.sh` 看 `auto_*`、`regen_*`（即兜底额外发送次数）、`want_*`、`auto_used`、`auto_off` 的数量，决定是否调词表、调 15 秒、是否需要 12.Q3 的进程内暂停。
6. 角色扮演部署抽查：开 `early` 跑一段日常对话，确认没有误开搜索（L1 日志）。

---

## 12 所有者决定（12-14 已拍板）

所有者 12-14 拍板：Q1、Q2、Q3 均按推荐；另加 Q4（流式请求的思考扣住范围），选“只扣像要查资料的请求”。下文保留选项与理由备查。

### Q1 Anthropic 入口：自动打开的搜索要不要照 `-online` 报告搜索次数（R7）

现状：Anthropic 入口只要有搜索查询，就输出 `server_tool_use` + `web_search_tool_result` 块，并在用量里报 `usage.server_tool_use.web_search_requests`（anthropic.go:835、863、1278、1320），不看客户端有没有声明搜索；new-api 等中转会按这个次数计费。Responses 入口已经以客户端声明为门（responses.go:591、907，responses_google_tools.go:91-93）。

| 选项 | 客户端看到 | 计费 | 代价 |
|---|---|---|---|
| A 照报 | 搜索块 + 次数，与 `-online` 相同 | 中转按次计费，用户没要求搜索（包括词表误开）也会被扣 | 用户投诉风险 |
| **B 不报（推荐）** | 不出搜索块、不报次数；有来源时正文末尾追加 `Sources:` 列表（现有“没有查询词”的写法） | 不产生按次计费 | 来源列表进入酒馆等客户端的聊天记录 |
| C 不报、也不输出来源 | 只有正文 | 不产生按次计费 | 看不到来源 |

推荐 B：与 Responses 的做法一致，不让下游为没要求的搜索付费；来源仍可见。实现见 7.1（`Event.AutoSearch` + api 层跳过），`off` 时逐字节不变。选 A：删去 7.1 的那一处，README“打开之后”改为“Anthropic 为 `server_tool_use` 与 `web_search_tool_result` 块并在用量里报告 `server_tool_use.web_search_requests`”，“代价”补“经 new-api 等中转会按次计费，词表误开时也一样”，10.I4 改为断言与 `-online` 相同。选 C：api 层对带 `AutoSearch` 的来源事件连 `citations` 也不收。

### Q2 `call:名字{…}` 新写法的取名缺陷要不要另行修复（R10）

`finishCallName`（interrupt_record.go:351-363）只认 `print(名字(`，`wrapFinishCall`（wrap.go:312-320）对 `call:code_execution{code:print(1)}` 会错取成 `code:print`。影响：中断记录的“工具调用片段”对新写法写“无”；`long-`/`full-` 带工具时的工具说明对新写法不加第三段（4.6）。修它会改变 `off` 时的中断记录与工具说明判断，违反本功能“关闭时逐字节相同”的约束。

推荐：本期不改；另开一个小改动（不挂在 `AUTO_BUILTIN_TOOLS` 上），说明里写明它会改变哪几行日志与哪种情形的工具说明，由所有者单独批准。备选：本期顺带修，并把关闭金样里相关的几行列为第二个例外。

### Q3 分不清原因的 429/5xx 之后，要不要在进程内暂停该模型的自动工具（R5）

现设计（5.8 情形三）：只在本请求内停用（之后的尝试不再加自动工具），不影响其他请求；账号照原规则冷却。

| 选项 | 好处 | 代价 |
|---|---|---|
| **只停用本请求（推荐，现设计）** | 不因与工具无关的限流让自动工具大面积失效 | 若搜索额度以裸 429 返回，每个新请求的第一个账号都可能被冷却一次 |
| 另加进程内暂停 10 分钟（按模型 + 通道） | 搜索额度问题时最多每 10 分钟冷却一个账号 | 高并发下裸限流很常见，自动工具会频繁被暂停，接近 `off` |

推荐先不加，跑 7 天看 L10 与 `auto_off` 的数量和分布（真机验收第 5 条）再定；要加时只改 5.8 情形三一处（复用拒绝记忆的表）。

### Q4 流式请求的思考扣住范围（所有者 12-14 追加，已选定）

| 选项 | 说明 |
|---|---|
| **只扣像要查资料的请求（所有者选定）** | 流式请求只在最后一条用户消息命中 4.8 提示词表时扣住思考；非流式一律扣（客户端无感）。普通聊天、角色扮演的思考照常实时显示 |
| 所有没带工具的请求都扣 | 第一轮设计稿的写法，兜底最全，但所有流式请求的思考都要等正文开始才显示（最多约 15 秒） |
| 流式都不扣 | 只有非流式兜底，流式只靠提前开 |

落点：4.8（提示词表）、5.3（思考扣住的条件）、7.2 L4 新原因、2.4–2.6 文案、10.C5、10.E14、10.L2、附录 A25。

---

## 附录 A：方案外的新决定（及理由）

| # | 决定 | 理由 |
|---|---|---|
| A1 | 可能兜底、这次发送没有任何工具的请求扣住思考（非流式到本次结束；流式只对命中 4.8 提示词表的请求，通常最多晚约 15 秒）；幽灵调用与代码片段放进同一个缓冲 | 不扣住时用户现场永远兜不了底（K3）；“交出后照样重来”违反交出不变量；扣住有工具约束与 `full-` 的先例；15 秒是延迟与覆盖面的折中，非流式无感 |
| A2 | 提前开只看最后一条用户消息，不看系统提示 | 系统提示参与时长预设大量误报（survey-behaviour §4） |
| A3 | 另写三类词表，不改 `ask_search`/`ask_url` | 关闭时逐字节相同；观测与动作的精度要求不同（4.7） |
| A4 | 兜底与交出前重新生成共用每请求 2 次 | 不提高每请求的发送上限（所有者 12-13 关心浪费请求次数）；同一工具每请求最多开一次。实际发送次数会比现状多（先思考再调工具的请求原来只发 1 次），文档与 README 如实写明，并可在 `regen_*` 与 L3 里数到 |
| A5 | 交出后不改工具 | 安全必测第 7 条；来源位置与文风连续性（5.6） |
| A6 | 结构化输出、历史有函数调用、`-online`、映射丢掉的工具都不动手 | 组合没有证据或客户端已表达工具意图（3.1） |
| A7 | 400 退路与 30 分钟记忆 | 不让自动工具凭空制造 400；只在去掉工具后成功才记忆，避免把无关的 400 记成工具问题 |
| A8 | 自动工具固定顺序 `google_search`、`url_context`、`code_execution` | 没有官网顺序的证据，固定顺序便于金样与排查 |
| A9 | 思考扣住只在这次发送没有任何工具时 | 缺工具是主要失败形态；已开工具后不再为第二种工具付延迟 |
| A10 | `no_tools`/`google` 仍描述客户端请求，另加 11 个标志 | `off` 时标志不变；能区分“客户端开的”与“网关开的” |
| A11 | 本请求真的自动打开了搜索（`auto_search`、`regen_search`）时不写 3.14.3 的“要求联网但没开工具”行（合并后整体复查第 6 条把原先的“自动工具负责搜索时不写”改成这个口径；提前打开了读网页或代码执行时请求已带工具、同样不写；管理页标签、诊断脚本 12-17 起与日志同一口径，见 4.6） | 原句的“截断后的重试会加工具说明”“-online 可开启”在此时不准确 |
| A12 | 新增 `auto_used` 标志 | 量化提前开的误报，作为调词表的依据 |
| A13 | 抗截断关闭的 `long-` 只兜底、不提前开 | legacy 的模拟续写计划遇 Google 工具不续写（legacy_long.go 的 `newLegacyLongPlan`；官网续写不受影响） |
| A14 | 代码执行片段算信号并截住 | 没开代码执行时模型给出的代码片段本身就是“想用代码执行”，交出去只是一段没执行的代码 |
| A15 | 结束说明只在工具类结束原因时取名 | 所有者口径“结束原因 10/工具类”；`other` 带说明的情形由原规则处理 |
| A16 | 判断放在 `aistudio.Generate`，app 层只取快照 | 能按这次尝试的目录判断、不改 Retarget 与目标校验、不改变 app 层请求（3.3） |
| A17 | 没有应用过设置（nil）时按 `off`（与 at8a 的“nil 取默认值”不同） | 生产路径启动必定应用（默认 `early`）；直接构造服务的测试天然是 `off`，关闭金样能在基准与新代码上用同一个测试文件比对（2.2、10.B1） |
| A18 | 抗截断第一轮钩子按帧形态异常、读不出、写到上限排除；期限、准入、次数提前到 `resolve` 里提交 | 钩子在判定之前，看不到 `policy_frame`；提交后 Generate 一定重新生成，消除“保留信号却放弃”的结束形态差别（5.5） |
| A19 | 保留的信号要么由 5.4 消费，要么在出口前放出（`release()` 不变量） | 防止扣住的思考、调用丢失或排到结束事件之后（5.3） |
| A20 | 400 与能认出的搜索额度 429 去掉工具同账号重发一次；分不清原因的 429/5xx 照原规则但本请求停用自动工具；模型额度 429 与过载不停用 | 不在 429 之后同账号盲目重发（保护账号与出口），又不让同一个请求每换一个号都失败一次（5.8） |
| A21 | 敏感链接（凭据、令牌、签名、一次性用途）出现在请求任何位置都不自动打开读网页 | 打开读网页会让 Google 访问链接，`off` 时不会发生（4.3） |
| A22 | 提前开只收明确意图，含糊写法交给兜底 | 角色扮演与编程问答误报实测很多，误开的代价不只是用量（4.2） |
| A23 | Anthropic 入口对自动打开的搜索不报次数、不输出搜索块（所有者 12-14 确认） | 避免用户没要求搜索却被中转按次计费；与 Responses 以客户端声明为门的做法一致（7.1、12.Q1） |
| A24 | 协议层悄悄丢掉的工具写法一律算“客户端声明过工具” | 所有者第②条；Gemini 用 `RawMessage` 字段而不是自定义 `UnmarshalJSON`，保证解码出错时的错误文字逐字节不变（3.1） |
| A25 | 流式请求只在最后一条用户消息命中 4.8 的提示词表时扣住思考；提示词表宁多勿漏、不打开任何工具 | 所有者 12-14 拍板（12.Q4）：普通聊天、角色扮演的思考照常实时显示；漏报时兜不了底，与现状相同 |

A26–A31 为第 1c 段实现时新定（不是所有者拍板的内容），**待所有者确认**；复查经过见第 13 节“第 1c 段实现复查”。

| # | 决定 | 理由 |
|---|---|---|
| A26 | 输入超过上限的错误（`InputTokenLimitError`：上游有时按 400 INVALID_ARGUMENT、有时按 429 返回）不走 5.8 情形一、二，照原规则、不停用。原文情形一只写“HTTP 400，不是原生续写被拒” | 去掉几个工具声明也放不下，同账号重发只会多发一次；停用会让换号后的尝试也失去自动工具，而错误与工具无关 |
| A27 | 官网停用 Build 生成的 400（`PROXY_GENERATION_DISABLED`，build_pause.go）不走 5.8 情形一，照原规则、不停用。同样改了情形一的字面规则 | 生成服务随后按原规则改走 Playground；按情形一会在已停用的 Build 上同账号再发一次，停用自动工具还会让改走 Playground 的那次既不提前开也不兜底 |
| A28 | 上游先以 5.1 先排除的那类结束（上游拦截、读不出的结束原因、`malformed_response`、判定表第 16a 行）收尾之后的流尾错误，不走 5.8 的退路、不停用（5.8 新增的共同前提） | 第 8 节：交出前的拦截如实返回、不重来；走情形一会去掉工具在同账号原样重发，等于对拦截重来一次 |
| A29 | 工具包裹的 `full-` 在 `ANTI_TRUNCATION_MAX_ROUNDS=0` 时兜底只去掉包裹、不加结束标记，L3 输入写“已去掉工具包裹”（不写“改用结束标记”） | 轮数为 0 时核对轮发不出，`endMarkerSkipReason` 本来就不加标记（加了反而把漏写标记的完整回复按“救援轮数已用完”标成没写完）；包裹的判断（`wrapEligible`）不看轮数，所以只有兜底这一步碰到。日志照实写，免得与同一请求的“不加结束标记：ANTI_TRUNCATION_MAX_ROUNDS=0”INFO 矛盾（5.5、F4） |
| A30 | 5.6 的观测签名另传包裹摘要：`noteAfterDelivery(finish, parts, wrapLast, excluded)`（续写循环每轮末传 `wrapRound.info()`，Generate 出口传零值）；`wrapRoundInfo` 除 5.5 写的 `builtin` 外另记调用名 `builtinName` | 工具包裹的 `full-` 里幽灵调用被 `unpack` 吞掉、结束说明被改写，不传摘要时交出之后的“包裹轮里的调用”补不到 `want_*`；调用名用于迹象“包裹轮里的调用 <名字>” |
| A31 | 搜索额度 429 的错误文案只按 `grounding` 判断，不按 `search`（额度元数据 `quota_metric`、`quota_id`、`quota_limit` 仍认 `search` 与 `grounding`）。原文情形二为“错误文案含 search 或 grounding”；第 1c 段的任务说明写的是“文案含 grounding” | 英文错误文案里的 `research` 等词也含 `search`，按它判断会把无关的 429 当成搜索额度：不冷却账号、同账号重发，违背“429 之后不在同账号盲目重发” |

## 附录 B：探针结果（词表与取名）

探针为独立 Go 包。第一稿的词表在 scratchpad 的 `autotools/triggers/`；复查后的词表（本文 4.2–4.4 的原文，含敏感链接判断）在 `autotools/triggers2/`（`triggers.go` 与 `triggers_test.go`），`go test` 全部通过；取名探针 `names.go` 不变。实现时把这些用例原样搬进 C1、C2、C4 与 L1。

**搜索类（提前开）**

- 命中：网络搜索最新新闻 / 帮我搜索今天的新闻 / 今天有什么新闻 / 今天北京天气怎么样 / 在网上找一下 / 联网搜索一下 / 上网查查 / 谷歌一下 / 百度一下 / search online for the iPhone price / what's the weather today in Paris / Search the web for X / look it up online / 帮我查一下今天的新闻 / 最近有什么大事 / 网络搜索 Go 1.26 的发布说明 / 在线搜索一下 / 谷歌搜索 aistudio / Google 搜索一下 / What's the latest news on AI? / check online for the price / 最新新闻有哪些？ / 今天的汇率是多少 / 搜一下最新新闻 / 帮我检索一下最近的热点 / 前后带零宽随机后缀的“网络搜索最新新闻”
- 改为只走失败兜底（第一稿命中，现不命中）：搜索一下 / 搜一下 / 最新新闻 / Google it / latest news about AI / 搜索最新的 Go 版本
- 不命中（第一稿已有）：搜索引擎优化（SEO） / 最新版本的 Go / Write a browser extension / 实时聊天系统 / 二分检索算法 / 检索增强生成 RAG / 联网汽车 / Kafka 的最新消息队列 / 上网课 / browse 按钮 / Real-time OS / Implement a web search feature / 翻译“最新消息显示……” / 现在比特币多少钱（故意不收，交给兜底） / 运行这段代码 / 你搜索引擎用的是什么 / 实现网络搜索功能 / 帮我查一下这段代码哪里错了 / 代码块里的“# 最新新闻” / 网络查询性能优化 / 在线搜索框的样式 / 上网课怎么提高效率
- 不命中（复查意见列出的误报，第一稿全部命中）：\*看了看窗外\* 今天天气真好啊，我们去公园吧 / 今天天气不错 / What's the weather like in your kingdom, my lord? / 我们去搜刮一下战利品吧 / 去搜查那间屋子 / \*在脑海里搜一下关于她的记忆\* / 帮我搜集一些写作素材 / 搜狗输入法怎么卸载 / 搜身 / 搜索二叉树的时间复杂度 / 搜索结果排序怎么实现 / 当前热点代码路径怎么优化 / 最近家里大事多 / 今天的头条是你哦~ / Check the web console for errors / Google it yourself, dummy! / Let's check online later, honey. / I like to browse the internet at night / 最近热搜体质的我 / 我在网上找了很久都没找到答案，你能解释一下吗 / 网上查到的资料说这个方法不行，是真的吗 / 我去搜了一下，发现没有 / The weather today is lovely, my lord. / \*reads the latest news from the capital\* / 帮我搜一下他的口袋
- 已知仍会命中（带疑问的时效问题，README 写明）：现在气温多少度了？你冷不冷 / 目前热点问题有哪些可以写作文
- 合并后复查第二轮第 3 条（4.1 预处理把排印撇号换成直撇号）：命中“Give me today’s news”“What’s the latest news on AI?”（与直撇号写法相同）

**扣住思考的提示词表（4.8，只决定流式请求扣不扣思考）**

- 合并后复查第二轮第 3、9 条补回（收紧时一度漏掉，现命中）：What’s the weather like in Paris? / Please search for the population of Tokyo / Could you look up the latest Go release? / Can you search for the latest iPhone reviews? / can you please look up Atlantis / What is the weather in Tokyo? / how's the weather today / how’s the weather in London / How is the forecast for tomorrow? / 俄乌战争最新情况 / 最近的情况怎么样了 / 近期疫情情况如何 / 上网看看最近有什么新电影 / 网上有没有关于这个手机的评价
- 补回的短语不波及的叙述（不命中）：Could you look up at me? / Can you search the room? / Would you look up AT the stars? / Please, look up! / 我观察了一下目前的情况 / \*在网上看到一个有趣的帖子\* / 我在网上找了很久
- 仍不命中（已知漏报）：目前的疫情情况怎么样 / any news about the election?（与角色扮演的“Any news from the capital?”分不开）

**读网页类（提前开）**

- 命中：打开 https://example.com/a / 总结 https://example.com/post/1 / Read https://example.com/x / https://example.com/a（只有链接） / 看看这个网页 https://example.com/a。 / 这篇文章讲了什么 https://example.com/p?id=1 / 翻译一下 https://example.com/en/doc.pdf
- 不命中：`` `http://localhost:8080` 报错 `` / http://localhost:8080 报错 / API 地址 https://api.example.com/v1 报错了怎么办 / ![图](https://example.com/a.png) / 总结 https://example.com/a.png / 看看这个网页 example.com/a（不带协议） / 打开 https://www.youtube.com/watch?v=1 / 总结 http://192.168.1.10/a / 代码块里的“总结 https://example.com” / 我的博客 https://example.com 你觉得名字好吗 / 这个网站 https://example.com 打不开，报 502 / https://example.com/api/v1 文档里的 401 是什么意思
- 敏感链接（不命中，且请求里出现时兜底也不开）：打开 https://admin:secret@example.com/a / 这个重置密码链接打不开 https://example.com/reset?token=abc123 / https://example.com/download?X-Amz-Signature=abc&X-Amz-Expires=300 / 看看 https://example.com/unsubscribe?id=1 / 总结 https://example.com/a 顺便看看 https://example.com/verify?code=1（同一条消息里有一个敏感链接就整条不开） / 打开 https://example.com/oauth/callback?state=1 / 历史消息里的 https://example.com/x?access_token=1；普通链接 https://example.com/post/1?id=2&page=3 不算敏感
- 敏感链接（第 13 节合并后整体复查第 7、9 条补的写法，`TestAutoToolSensitiveLinksLenient` 与 `TestAutoToolsSensitiveLinkEntries`）：`?token=abc;x=1` / `?x=1;token=abc` / `?fields[]=name&access_token=abc` / `?name=report(1).pdf&token=abc` / `?q='a'&token=abc` / `?q={a}&token=abc` / `http://[2001:db8::1]/reset?token=abc` / `http://[2001:db8::1]:8080/a?token=abc` / `accessToken`、`access-token`、`access.token`、`authToken`、`auth_token`、`oauth_token`、`client_secret`、`clientSecret`、`private_token`、`sessionid`、`session_id`、`JSESSIONID`、`refreshToken`、`jwt`、`apiKey`、`api-key`、`x-api-key`、`userPassword`、`X-Goog-Signature`、`x_amz_security_token`、`token[]` / 路径参数 `/app;jsessionid=ABC123`、`/a/b;sessionid=1/c` / 片段 `#access_token=abc` / 解码出错的键 `%zz` / 不带协议的 `www.example.com/reset?token=abc` / JSON 转义的 `https:\/\/example.com\/a?token=abc` / 混合句“总结 https://example.com/a 顺便看看 http://[2001:db8::1]/verify?code=1”；不算敏感：`?fields[]=name&sort=asc`、`?name=report(1).pdf`、`?keyword=go&monkey=1`、`?zipcode=1`、`(https://example.com/a)`、Markdown 链接、`http://[2001:db8::1]/a?x=1`
- 敏感链接（合并后复查第二轮第 5 条补的写法）：嵌套下标 `?user[password]=abc`、`?api[key]=abc`、`?data[access_token]=abc`、`?oauth[token]=abc`、`?[token]=abc`、`?data%5Baccess_token%5D=abc` / 哈希路由 `#/verify?code=123456`、`#/oauth/callback?code=abc`、`#/home?token=abc`、`#/reset-password` / JSON 的 `?x=1\u0026token=abc`、`?x=1\u0026access_token=abc`、`https:\/\/example.com\/a?x=1\u0026Signature=abc`；不算敏感：`?fields[name]=1&sort[order]=asc`、`#/home?page=2`、`?x=1\u0026page=2`、`/docs#section-2`
- 敏感链接（合并后复查第三轮第 1 条补的写法）：紧凑 JSON 数组 `["https://example.com/a?x=1","https://example.com/cb?token=abc"]` / 相邻的 Markdown 链接 `[a](https://example.com/a?x=1)[b](https://example.com/cb?token=abc)` / 逗号连写 `https://example.com/a?x=1,https://example.com/cb?access_token=abc` / JSON 对象里的数组 `{"links":["https://example.com/a?page=1","https://example.com/reset?x=1"]}` / 数组里不带协议的 `www.example.com/cb?token=abc` / JSON 转义的相邻链接 / 跳转参数 `?next=https://example.com/cb?token=abc` / 只带键、以引号或括号收尾的 `"https://example.com/a?x=1&token"`、`(https://example.com/a?token)` / 一次性验证码键 `auth_code`、`verification_code`、`verify_code`、`sms_code`、`otp_code`、`passcode`；不算敏感：紧挨着的普通链接（`["…/a?x=1","…/b?page=2"]`、`[a](…/a?x=1)[b](…/b)`、`…/a?x=1,…/b?y=2`）、`?countrycode=86&zip_code=1`

**代码类（提前开）**

- 命中：运行这段代码 / 算一下 2 的 100 次方 / 帮我计算 123456*789 / run this code / calculate 17 * 23 / 用 Python 算一下圆周率前 50 位 / 执行下面的脚本看看输出 / Use python to plot y=x^2 / 帮我算一下 3.5 乘以 12 / 计算 100 的阶乘
- 不命中：写一个计算器程序 / 执行计划 / 计算机网络是什么 / 这段代码的时间复杂度怎么计算 / 运行时间太长怎么办 / The runtime is slow / 计算一下你的感受 / 计算机网络第1-2章重点 / 计算机专业就业率 95% 是真的吗 / 运行程序时报错了 permission denied 怎么办 / 执行脚本时权限不够 / 我的程序运行时间太长 / 帮我计算下这个月的预算：房租 3000-3500 / 算一下 2024-12-14 是星期几 / 运行这个程序会输出什么？int main(){return 0;} / 计算器 1+1 按键坏了
- 第 13 节合并后整体复查第 2 条：命中“运行这段程序”“跑一下我的程序”“执行下面的程序看看输出”“run the following program”“run my program”；不命中“"AI，执行程序！"*我按下了按钮*”“*他运行这个程序，屏幕亮了起来*”“系统，运行一下扫描程序”“执行程序”“"Run the program, Jarvis."”“*She runs this program on the console.*”

**取名与映射**

| 结束说明 | `builtinCallName` | `builtinToolFor` |
|---|---|---|
| `Malformed function call: call:google_search{queries:[最新新闻 今日头条 国际 国内]}` | `google_search` | `google_search` |
| `call:google_search.search{q:1}` | `google_search.search` | `google_search` |
| `call:default_api.google_search{q:1}` | `default_api.google_search` | `google_search` |
| `call:url_context{urls:[x]}` / `call:browse{url:x}` | `url_context` / `browse` | `url_context` |
| `call:concise_search{q:x}` / `call:google:search{q:x}` | `concise_search` / `google:search` | `google_search` |
| `call:code_execution{code:print(1)}` / `call:python{code:print(1)}` / `call:tool_code{code:x=1;print(x)}` | `code_execution` / `python` / `tool_code` | `code_execution` |
| `Malformed function call: print(default_api.google_search(query='x'))` | `default_api.google_search` | `google_search` |
| `print(google_search.search(queries=['x']))` / `print(python.run(code='1'))` | `google_search.search` / `python.run` | `google_search` / `code_execution` |
| `print(default_api.lookup(id=1))` / `call:lookup{id:1}` | `default_api.lookup` / `lookup` | 空（不兜底） |
| `Malformed function call: something odd` / `recall:google_search{q}` | 空 | 空 |

---

## 13 复查记录

### 第一轮（20 条意见）

核实方式：逐条对照 505ba73 的代码；需要实测的用 `go test -overlay` 在 scratchpad 跑探针（只用 example.com 与 127.0.0.1，不改代码文件）：Gemini 与 OpenAI 映射丢工具（`autotools/review-safety/api/`，复查者的探针，复跑结果一致）、Gemini 加字段与自定义 `UnmarshalJSON` 对解码错误文字的影响（`autotools/revise/api/`）、词表误报（`autotools/review-safety/triggers/` 复跑一致；修订后的词表 `autotools/triggers2/`）。

| # | 意见（摘要） | 结论 | 处理 |
|---|---|---|---|
| 1 | 抗截断第一轮钩子排除不掉策略提示帧嫌疑：幽灵调用 + 帧异常会同账号重来；思考 + 10 + 帧异常时扣住的思考没有出口 | 成立（continuation.go:1414 才取 `anomalous()`，`policy_frame` 只挂在体面结束的最终结束事件上，rescue.go:440 的 `outcome.tools` 先于 :454 的 `outcome.policy`，generate.go:1050 在新分支之前 break） | 钩子增加 `excluded`（帧形态异常、读不出、写到上限），5.1 先排除改写；新增 `release()` 不变量与重发循环出口统一放出、续写循环判定后核对（5.3、5.5）；测试 F8、F10 |
| 2 | Gemini snake_case 与未知工具键被丢掉，被当成“没声明” | 成立（探针复跑：三种写法都映射成 functions=0、mode=auto） | 3.1 改写 `Dropped` 范围。**未采用**建议的“给 `geminiToolGroup` 加 `UnmarshalJSON`”：探针实测它把解码出错时的内部错误文字从 `of type api.geminiToolGroup` 变成 `of type api.plain`、字段路径也变，这段文字经 `recordResponseError` 进访问日志与账本，违反关闭时逐字节相同；改用加 `json.RawMessage` 字段接住官方 snake_case 与已知不支持工具的键，实测错误文字不变、`internal/api` 全部测试照过。拼错或不在列表里的键仍认不出，列为 R14。测试 C3、C3b |
| 3 | 400 退路之后没有停用，会再次打开刚被拒的工具 | 成立 | `AutoToolState.disabled`，先置真再重发；之后所有尝试不加工具、不武装（3.4、5.8）；测试 H5 |
| 4 | 关闭金样靠环境变量不成立，nil 时取默认 `early` | 成立（config.go:480 只在 `Load` 里读；测试直接构造 `trackedService`） | 采用 (a)：没有应用过设置时为 `off`，生产启动必定应用（2.2）；B1 重写：目录必须带 12/13/9，加显式 off 与 `early` 敏感性检查；测试 A2b |
| 5 | F3 的“提前开搜索后 `call:code_execution{}` 加第三段”不成立 | 成立（`finishCallName` 只认 `print(名字(`） | 4.6 补说明；F3 拆成四例；5.6 的观测改到续写循环每轮末，`want_code` 才记得到 |
| 6 | 每次发送重判第 5 条会让“提前开搜索后仍兜底代码执行”做不到 | 成立 | 总条件与可开集合在 `applyInitial` 里按客户端请求每次尝试算一次，之后只重算“可开集合 − 已带”与次数（3.1“判断时机”、5.3）；测试 C3 |
| 7 | 15 秒上限只在思考事件上检查 | 成立 | `holdExpired()` 在 `admit` 每一步与 `resolve` 里都判断，包级变量；README 改“通常最多晚约 15 秒（以 15 秒后上游的下一个事件为准）”；测试 E7 |
| 8 | 钩子不查期限，`long-` 会落到不同的结束形态 | 成立 | 比建议更进一步：期限、准入、次数全部移到 `resolve` 的 `commit` 里提交，钩子保留信号后 Generate 一定重新生成，R11 收窄到“提交后请求被取消”；测试 E10 |
| 9 | `resolve` 之后观察器没失效，官网续写第二轮的幽灵调用会被截住且放不出 | 成立（rescue.go:434-439 官网续写的延长不看是否已交出） | `resolve` 后观察器对本次发送永久失效，`admit` 第 2、3 步实时查 `!rounds.started()`；钩子把写到上限列入 `excluded`；测试 F9 |
| 10 | 计数示例只在第二次没有思考时成立 | 成立 | 5.4 第 4 条注明前提并补“带思考的模型已开工具后不再为第二种工具兜底”；E8 拆分 |
| 11 | 同第 1 条（安全视角） | 成立 | 同第 1 条；8 第 1 条改写；测试 F8（含包裹轮 `final` 参数不合法的一例） |
| 12 | Gemini snake_case 与 OpenAI 旧版 `functions`/`function_call` 被丢掉 | 成立（探针复跑） | OpenAI 加两个 `RawMessage` 字段置 `Dropped`；Gemini 同第 2 条；另查出 Anthropic 顶层 `mcp_servers` 同样被丢，一并置 `Dropped`；README 写明 |
| 13 | 提前开词表在角色扮演与编程问答里误报很多 | 成立（复跑一致） | 4.2–4.4 重写为只收明确意图，修订后探针对复查列出的误报全部不命中、原有正例中明确的仍命中。与建议的差别：保留“谷歌/百度/必应一下”（点名搜索引擎，意图明确）；S3 不整条删除，只留“帮我/请/替我 + 搜索/检索”（单字“搜”与“去搜”删除）；新增 S5“查一下/搜一下 + 时效名词”；S4 的疑问判断同时认名词前的“有什么/有哪些”。“现在气温多少度了”“目前热点问题有哪些”仍会命中（带疑问的时效问题，与真实需求无法区分），README 写明并建议角色扮演部署用 `fallback`；L1 改为角色扮演误报必须为 0、其他类写死上限 |
| 14 | 自动打开读网页会让 Google 访问带凭据或一次性参数的链接 | 成立 | 4.3 新增敏感链接（userinfo、凭据类查询键、一次性用途路径），比建议更严：检查整个请求而不只最后一条用户消息，提前开与兜底都不开；另加排障过滤；README、.env.example、管理页写明；测试 C4，风险 R15 |
| 15 | 只有 400 有退路，搜索额度 429/5xx 会冷却账号且换号后再失败 | 部分成立 | 采用：能认出是搜索额度的 429 与 400 同样处理（不交给 app 层、不冷却、去掉工具同账号重发一次、记忆）；分不清原因的 429/5xx 本请求停用自动工具（建议的“最低要求”）。**未采用**“对分不清原因的 429/5xx 也先在同账号重发”：429 之后马上在同账号重发是现有设计刻意避免的，高并发下裸限流很常见，每个带自动工具的请求都会让被限流的账号多挨一次请求，与所有者在意的请求次数和账号健康相悖；带额度指标的模型额度 429 与过载与工具无关，不停用。进程内暂停 10 分钟列为 12.Q3。测试 H6、H7、G1b |
| 16 | “不额外多发”与设计矛盾 | 成立 | 0.6、2.4、2.5、2.6、5.4、7.4、8、附录 A4 全部改为“上限不变，但先思考再调工具的请求会多发 1–2 次”；`diag_truncation.sh` 统计兜底额外发送次数；K1 断言文档不再出现“不额外多发” |
| 17 | Anthropic 自动搜索照报次数会被中转计费；“所有者问题”一节不存在 | 成立 | 新增第 12 节；推荐不报次数、不出搜索块（与 Responses 一致），设计按推荐写好（7.1 的 `Event.AutoSearch`），待所有者确认（Q1） |
| 18 | 截住的调用是否进同一缓冲、不兜底时是否放出没写清 | 成立 | 5.3 明确“同一个按到达顺序的缓冲”，放出时整个缓冲一个不少；测试 E11 新增“思考 + 幽灵调用 + safety” |
| 19 | README 漏写 Sources 进正文、15 秒不是真上界、升级默认开启、误报例子、读网页说明 | 成立 | 2.5 补齐（小节开头加粗提示升级默认开启）；管理页与 .env.example 同步 |
| 20 | 同第 8 条（安全视角）：放弃兜底时结束形态与 `off` 不同 | 成立 | 同第 8 条。建议的“放弃后交回续写循环按已交出重新判定”**不需要**：期限、准入、次数已在钩子里提交，不会再出现放弃的情形 |

修订后的通读核对：第 0–11 节、附录与第 12 节里的“条件编号”（3.1 新增第 11 条 `disabled`，legacy 改为第 12 条）、日志编号（L1–L10）、标志个数（11 个）、“每请求上限不变但实际发送会变多”的说法、Anthropic 来源写法（按 12.Q1 推荐）已统一。

### 所有者第二次拍板（12-14）

- 12.Q1–Q3 按推荐：Anthropic 入口对自动打开的搜索不报次数、来源以 `Sources:` 追加在正文末尾；`call:名字{` 取名缺陷本期不修；分不清原因的 429/5xx 之后不加进程内暂停。
- 新增 12.Q4：流式请求只在最后一条用户消息命中 4.8 提示词表时扣住思考，非流式一律扣。改动落在 0.6、2.4–2.6、4.8（新）、5.3、7.2 L4、8.8、10（C5、E14、L2 与 E 组说明、B1 敏感性场景）、11.R2、附录 A1、A25。

### 第 1c 段实现复查

实现第 1c 段（抗截断范围的落点、5.6 每轮末观测、5.8 退路与停用）时，复查发现几处实现相对已定稿设计的偏离与日志不一致。偏离都记进附录 A26–A31，**待所有者确认**；其余为照设计修正的实现问题。

| # | 意见（摘要） | 处理 |
|---|---|---|
| 1 | 包裹的 `full-` 在 `ANTI_TRUNCATION_MAX_ROUNDS=0` 时兜底，L3 写“改用结束标记”，实际第 2 次请求没有标记，与同一请求的“不加结束标记”INFO 矛盾 | 按 `applyEndMarker` 之后有没有标记决定写法（附录 A29，5.5、F4 注明例外）；测试 `TestAutoToolContinuationWrappedNoRounds` |
| 2 | 停止序列匹配器暂存的正文按已交出算之后，流式、没命中 4.8 时 L4 仍写“流式请求没有查资料类字眼，思考未扣住” | 观察器另接 `pendingText`：有暂存正文时按“客户端已收到内容…”写（5.3 `resolve` 第 3 项）；测试 `TestAutoToolContinuationStopPending` 末段 |
| 3 | 建不出续写计划的 `full-` 从第 1c 段起才有观察器，没有测试 | 行为照 5.5“不包裹的 `full-`”，补测试 `TestAutoToolContinuationNoPlan`（10.F5 另一组，含经 Generate 出口观测的一例）；5.6 检查点 2 补写建不出计划的 `full-` |
| 4 | 5.8 的几处改写与 5.6 观测签名没记进附录 A；5.8 情形二仍写“文案含 search 或 grounding” | 附录 A26–A31；情形二改为元数据认 `search`/`grounding`、文案只认 `grounding` |

### 合并后整体复查

合并进 main（`e2b2931`）之后的跨段整体复查（traffic、joints、safety 三个视角）提出 11 条，复查者逐条核实（10 条确认，第 3 条只确认了机制）。逐条处理如下（第 0 条与第 5 条是同一个问题）；只往保守方向改，`off` 时请求、响应、事件与日志不变（关闭金样照过），客户端声明了工具的请求不动，明确拦截照旧如实返回、不重来、不换号。

| # | 意见（摘要） | 处理 | 测试 |
|---|---|---|---|
| 0、5 | `long-` 第一轮被观察器扣住思考时，扣住期间空闲（或总时长上限）到期结束整个请求、对外 504，`off` 下同样的停顿只结束第一轮、断点续写救回 | `generate_context.go` 的 `deadlineReached` 扣住分支条件加 `c.autoTools`：与 `full-` 一样只结束第一轮，钩子以错误结束、没有信号，扣住的思考先放出，之后照判定表断点续写（5.3）。**与复查建议的出入**：`heldRoundCause` 仍按第一轮登记（不改成只给 `full-`）。探针实测只给 `full-` 时，兜底重新生成之后的那次发送在任何事件之前停住，结束会从原来的 504（本服务期限）变成 `ContinuationInterruptedError` 落到默认的 502；而扣住的思考一放出，`beginStreaming` 就清掉登记，保留它不会把能救回的请求改成 504 | 10.N1 |
| 1 | 4.8 提示词表在角色扮演里命中面过大（英文裸词、“执行”“运行”、搜查/搜刮、状态栏数字），与“普通聊天、角色扮演的思考照常实时显示”不符 | 4.8 收紧（取向与原文见 4.8）：英文只收短语，中文去掉裸的“执行”“运行”“脚本”“程序”、`搜` 排除搜查/搜刮/搜身/搜肠/搜寻/搜罗/搜集、去掉“上网”“网上”“互联网”“去查”“查到”“情况”，“计算”排除计算机、计算器，裸算式不再单独算；为保住原正例“这个 `print(2**10)` 输出什么”，H4 另收“输出什么/运行结果/执行结果”。复查探针的 47 句与状态栏、预设尾巴等 10 句并进 10.L1/L2 语料：角色扮演 4.8 命中 59 → 22（91 条），47 句 33 → 12，状态栏与预设尾巴 8 → 0，应命中类漏报仍为 0。复查建议的“扣过思考”计数标志没有加（会改请求标志与账本的口径，L5 本来就每请求一行，可按 L5 统计） | 10.C5、10.L1、10.L2 |
| 2 | C1 的“这个”可选，科幻设定的“AI，执行程序！”“他运行这个程序”提前打开代码执行 | 宾语为“程序”时拆成 C1′，要求“这段、下面的、以下的、上面的、我的”（4.4）；同理 C3 的 program 要求 my、(the) following/below/above（另补“Run the program, Jarvis.”这类英文叙述，是比原意见多走的一步）。L1 角色扮演误报仍为 0 | 10.C1、10.L1 |
| 3 | `FIRST_EVENT_TIMEOUT` 开启时，提前开的搜索让首事件超时而换号，换号后的每次尝试照样带搜索、同样超时 | 首事件超时且这次发送带自动工具（`AutoToolState.sentAuto`，`sendRequest` 每次发送前记）时，app 层调 `aistudio.DisableAutoToolsAfterFirstEventTimeout`：先停用、写 L10（状态写“首事件超时”，不附错误文案）、补 `auto_off`，换号后的尝试按 `off` 发送；`off` 与这次发送没带自动工具时不变（5.8、11.R8） | 10.N7 |
| 4 | 5.8 情形一、二的同账号重发不准入（`ACCOUNT_RPM_LIMIT` 已满、出口限速、冷却）时，400 直接回给客户端，能认出的搜索额度 429 让健康账号冷却到次日 | 照 `prefillFallback` 的先例：不准入时把上游错误包成 `*AutoToolRetryError` 交出，L7 写换号写法；app 层在额度冷却之前认出它（`autoToolRetry`）：换号（指定账号的请求在原账号）再试，不冷却、不计入额度失败与连续失败上限、不计入出口判定、不写“账号切换”，每请求最多一次；之后的尝试已停用自动工具、按 `off` 发送，对外与 `off` 一致或更好（5.8 第 3 步） | 10.N2 |
| 6 | “要求联网但没开工具”的日志按“自动工具可能接手搜索”压掉，管理页标签与 `diag_truncation.sh` 却按 `auto_*`/`regen_*` 排除，三处口径不一 | 取复查建议之外的第三种做法，日志改成“本请求真的自动打开了搜索（`auto_search`、`regen_search`）才不写”：管理页标签与诊断脚本不变，日志留到这次 Generate 结束再决定，没打开就照 `off` 的原文写（4.6）。已知边界：第一次尝试结束时已写、换号后的尝试才兜底打开搜索的，已写的一行不撤回。**更正**（合并后复查第三轮第 2 条）：这里原写“三处统一”不准确，管理页标签与诊断脚本仍按任意 `auto_*`/`regen_*` 排除，只开了读网页或代码执行、只有 `auto_off` 的请求与日志有出入（12-17 已改为与日志同一口径，见本节末“所有者 12-17 的两处决定”） | 10.D6 |
| 7、9 | 敏感链接检查借用提前开的链接正则：ASCII 括号、方括号、引号、花括号截断，`;` 分隔的参数被 `url.Query()` 丢掉，IPv6 字面量取不出；键名只认精确名单 | 敏感检查另用宽松提取式（ASCII 括号引号不截断），查询串、片段与路径段的 `;名=值` 手工按 `&`、`;` 拆开、键逐个解码（出错按敏感），键名小写并去掉 `- _ .` 后按集合、后缀（token、secret、signature、password 等）、前缀（X-Amz、X-Goog）比较（4.3）。比意见多做的三处（都往保守方向）：不带协议的 `www.` 链接、JSON 转义的 `\/`、片段里的 `#access_token=` 也查 | 10.C4、10.N3 |
| 8 | 只出现过读不出的结束原因、之后流尾报错时，`DecodeGenerateStream` 不放出待定的结束事件，Generate 的 `finish` 为空，A28 的 `!hintExcludedFinish(finish)` 失效，`early` 会走 5.8 的退路重发 | 照复查建议的等价做法，不改 `DecodeGenerateStream` 的对外行为（放出待定结束事件会改变 `off` 的事件序列）：普通解码闭包在解码以错误结束时按解码器的 `pendingFinish && !finished` 记下 `longOutputRounds.unreadableTail`，`autoRetry` 另查 `unreadableTailSeen`；只在这次发送带自动工具时有读者，`off` 不变。抗截断关闭的 `long-`（legacy）遇 Google 工具只是不建模拟续写计划、走普通解码；能力码 91 的模型照样建官网续写计划（它不看 Google 工具），兜底打开工具后的那次发送由 `decodeLegacyLongRounds` 解码，第一轮同样记 `unreadableTail`；不带前缀、照官网分段的请求（protocol.md“不带前缀的官网分段”）走同一处解码，每一段都记：客户端还没收到任何内容时第二段起的错误也交回 Generate，会走到 5.8 的判断。**更正**：这里原写“带自动工具的发送一定走普通解码，不需要另改”，只对模拟续写成立；补上之前，能力码 91 的模型上这样的发送仍会去掉工具重发一次 | 10.N4 |
| 10 | `AUTO_BUILTIN_TOOLS=false`（以及 `0`、`no`、`disabled` 等）是无效值、按默认 `early` 启动，关闭开关写错反而打开（fail-open） | `NormalizeAutoBuiltinTools` 把 `false`、`0`、`no`、`off`、`disable`、`disabled`、`none`（不分大小写）换成 `off`，`true`、`1`、`yes`、`on`、`enable`、`enabled` 换成 `early`；其他无效值仍按默认 `early` 启动并在管理页提示；报错文字写明开关式写法（2.1），README 两份、`.env.example`、管理页帮助文字、docs/protocol.md 同步 | 10.A1 |

文档同步：README 两份（配置表一行、扣住思考的举例、敏感链接、“代价”里的不准入换号与首事件超时、故障排除里 `long-` 第一轮的说法）、`.env.example`、管理页帮助文字（`web/src/i18n.ts`）、docs/logging.md（L7 换号写法、L10 首事件超时、生成服务的换号再试一行、“要求联网但没开工具”的口径、`long-` 第一轮扣住期间到期）、docs/development.md、docs/protocol.md。`internal/app/testdata` 的金样没有改动。

### 合并后复查第二轮

对上面“合并后整体复查”修复结果的复查（correct、safety、regress 三个视角）提出 9 条（第 1、7 条是同一个问题，第 2、8 条是同一个问题），均成立，逐条处理如下；同样只往保守方向改，`off` 时请求、响应、事件与日志不变，`internal/app/testdata` 的金样没有改动。每个新测试都用 overlay 把对应改动回退核对过会失败。

| # | 意见（摘要） | 处理 | 测试 |
|---|---|---|---|
| 1、7 | 第 4 条只修好了号池里还有别的账号的情形：不固定账号的请求照 `prefillRetry` 把原账号留在排除名单里，单账号号池或其余账号都不可用时选号没有候选，自动工具引起的 400（搜索额度时 429）照旧交给客户端，`off` 下同一请求是 200；进度却写“换号再试” | `runtime.go` 的 `autoToolRetry` 对所有请求都 `delete(attempted, request.AccountID)`：选号本来就跳过冷却中的账号、把每分钟名额已满的账号按忙碌处理，有其他可用账号时照样换号，没有时照选号的原规则在原账号排队等名额，再不带工具发送；进度的去向写“换号（没有其他可用账号时在原账号排队）”（5.8 第 3 步、8.6）。**没有改 `prefillRetry`**：原生续写被拒在 `off` 时同样会出现，改它会让 `off` 的行为与 505ba73 不同，留作已知的先例问题 | 10.N2 `TestAutoToolsDeniedRetrySingleAccount` |
| 2、8 | 第 6 条的口径在多次尝试的请求里仍不一致：第一次尝试已提前打开搜索（`auto_search`），随后停用并换号（L10、`AutoToolRetryError`、首事件超时），换号后的尝试 `autoSearchHandled` 为假、当场照写“要求联网但没开工具”；docs/logging.md 那一行的说明仍是旧口径 | generate.go 当场写的分支同样查 `autoSearchOpened`：本请求已有 `auto_search`/`regen_search` 时不写（`off` 时没有这些标志，逐字节不变）；docs/logging.md 两处与 4.6 同步 | 10.D6 `TestAutoToolsAskSearchAfterDisableSwitch` |
| 3 | 收紧 4.8 后英文的应命中说法回退：排印撇号（`What’s the weather`、`today’s news`）匹配不上；“Please search for …”“Could you look up …”“Can you search for …”这类明确的请求句式不再命中 | 4.1 预处理第 1 步与 4.8 的预处理把 `’`、`‘` 换成 `'`（提前开一起受益：`Give me today’s news` 现在提前开搜索）；H1 加 `(can/could/would/will you \| please) (please)? (search for \| look up 后面不是 at)` | 10.C5、10.L1、10.L2（`autoHoldExpected`） |
| 4 | L7 的不准入写法固定写“换号再试”，指定账号的请求其实在原账号等名额，同一请求两行日志矛盾 | L7 改为不写去向：`…，不在本账号马上重发，交给生成服务再试（不冷却账号，之后的尝试不带自动工具）`，去向由生成服务的进度行写明（7.2、docs/logging.md） | 10.N2 两个测试的 L7 期望 |
| 5 | 敏感链接还有三种写法认不出：嵌套下标里的凭据键（`user[password]`、`data[access_token]`、`[token]`）、哈希路由片段（`#/verify?code=123456`）、JSON 的 `\u0026` | `autoSensitiveKey` 按 `[`、`]` 拆段、任一段命中即算；片段另按 `?` 拆参数，并对片段也查一次性用途的字样；`autoSensitiveUnescape` 另还原 `\u0026`、`\u003d`、`\u003f`、`\u0023`（4.3、附录 B）。片段查一次性用途后，页内锚点 `#login` 之类也会被认成敏感，宁可错杀 | 10.C4（单元与端到端） |
| 6 | 第 4 条的“不计连续失败上限、不退避”没有测试锁定：删掉 `countsHard` 里的 `!autoToolRetry`，换号前多退避 200ms，现有测试照过 | `TestAutoToolsDeniedRetrySwitch` 两个子测试放进 synctest，断言耗时小于 `generateRetryBackoff(1)`（变异体实测 200ms 失败） | 10.N2 |
| 9 | 收紧 4.8 时把所有者保留的时效说法收掉了一部分：“XX最新情况”“最近的情况”，`What is the weather`、`how's the weather` 都不再命中；H1 去掉的“上网”“网上”让“上网看看最近有什么新电影”“网上有没有这个手机的评价”也不命中 | H2b 加 `(最新\|最近\|近期)…情况`（“现在/目前的情况”仍不收）；H2 加 `(what is\|how's\|how is) the (news\|weather\|forecast)`；H1 加“上网/网上/互联网 + 4 个字符内的 看看、看一下、有没有、有什么、有哪些”（单独的“上网”“网上”与“网上找了很久”“网上看到”这类叙述仍不收，“网上查查”“上网搜一下”本来由 H0 的 S1 命中）。补回之后 L1 各类在 4.8 上的命中数不变（角色扮演 22、日常问答 7、编程问答 18、翻译 13），角色扮演提前开误报仍为 0。**请所有者确认的取舍**：上一轮去掉的“上网”“网上”“互联网”“去查”（H1）与“查到”（H1b）没有整条恢复，只按上面的组合补回；“目前的疫情情况怎么样”“any news about the election?”仍不命中（4.8 已知漏报） | 10.C5、10.L2 |

文档同步：docs/auto-tools.md（4.1、4.3、4.6、4.8、5.8 第 3 步、7.2 L7、8.6、10.C4/C5/D6/L1/L2/N2/N9、附录 B）、docs/logging.md（L7 与生成服务再试一行、“要求联网但没开工具”两处）、README 两份与 docs/development.md（不准入时的去向）。

### 合并后复查第三轮

对第二轮修复结果的复查提出 3 条（1 条 major、2 条 minor），逐条核实后处理如下；同样只往保守方向改，`off` 时请求、响应、事件与日志不变，`internal/app/testdata` 的金样没有改动。每个新测试都用 overlay 把对应改动回退核对过会失败。

| # | 意见（摘要） | 处理 | 测试 |
|---|---|---|---|
| 1 | 第 7 条的宽松提取式带来相对 `e2b2931` 的回退：遇 ASCII 引号、括号、逗号都不截断，紧挨着的几个链接（紧凑 JSON 数组、相邻的 Markdown 链接、逗号连写）被取成一段，后面链接的 `token`、`access_token` 或 reset 路径落进第一个链接某个参数的值里，认不出；`e2b2931` 用 `autoURLPattern` 截断反而认得出 | 成立（探针在工作树上复现：前三种写法与 JSON 对象里的数组都是 `sensitive=false`、提前开读网页）。`autoAnySensitive` 分两遍取链接：宽松提取出的每一段里，从每个 `http(s)://` 或 `www.` 起点各取一次子串分别检查（顺带覆盖逗号连写与查询值里嵌着的跳转链接 `?next=https://…`，这两种 `e2b2931` 也认不出）；再按 `autoURLPattern` 在只去掉零宽字符的原文上取一遍（与 `e2b2931` 的取法相同；改动后的 `autoSensitiveLink` 对同一段链接的判断是原先的超集），保证不比原先少认——核对时另发现只带键、以引号或括号收尾的 `"…?x=1&token"`、`(…?token)` 第二轮同样少认，这一遍补上。复查顺带提到的一次性验证码键（`auth_code`、`verification_code`、`verify_code`、`sms_code`）不是本轮回退，往保守方向一并补进集合（另加 `authorizationcode`、`otpcode`、`mfacode`、`passcode`、`confirmationcode`、`activationcode`、`resetcode`；不按 `code` 后缀比较，`zipcode`、`countrycode` 不算）；误认的代价只是读网页不自动打开、与 `off` 相同，所有者若不要这些键可整行去掉（4.3、附录 B） | 10.C4（单元 `TestAutoToolSensitiveLinksLenient` 与端到端 `TestAutoToolsSensitiveLinkEntries`；去掉逐段检查、去掉 `autoURLPattern` 那一遍、去掉验证码键三个变异体各自失败，端到端在第二轮的取法下失败） |
| 2 | 第 6 条的“三处一致”没有做到、文档却写成一致：日志只在有 `auto_search`/`regen_search` 时不写，管理页标签与 `diag_truncation.sh` 却按任意 `auto_*`/`regen_*` 排除，只自动打开了读网页或代码执行、只有 `auto_off` 的请求两边不一致 | 成立。任务原文“只有真的自动打开了搜索才压掉日志”与“管理页、诊断脚本按 `auto_*`/`regen_*` 排除、保持不变”两句本身冲突，复查建议的 (a)（把管理页与诊断脚本收窄为只看 `auto_search`、`regen_search`）违背“保持不变”的字面要求、需所有者点头，本轮取 (b)：代码不动，把 4.6、10.D6、附录 A11、第 13 节第 6 行、docs/logging.md 两处、docs/anti-truncation.md 3.14.3、docs/development.md 里“口径相同/三处统一”的说法改成如实说明，写明仍有出入的情形（只开了读网页或代码执行：`auto_url`、`auto_code`、`regen_url`、`regen_code`；只有 `auto_off`）。**待所有者决定**：是否照 (a) 收窄管理页标签（web/src/antiTruncation.ts 的 `autoToolsHandled`）与诊断脚本（tools/diag_truncation.sh 的 `auto_handled`，连同 docs/anti-truncation.md 里逐字相同的那段与 internal/requestdb 的夹具） | 10.D6 补“`fallback` 兜底打开的是代码执行（`regen_code`）、搜索没开照写 1 行”（`TestAutoToolAskSearchNote`；把 `regen_code` 也算进 `autoSearchOpened` 的变异体失败） |
| 3 | 第 4 条指定账号的分支没有测试锁定：把分支条件改成指定账号直接以 400 结束，现有测试全部照过 | 成立（变异体在工作树上同样存活）。行为本身正确，只补测试 | 10.N2 `TestAutoToolsDeniedRetryBoundAccount`（synctest，`AccountID=alice`、`ACCOUNT_RPM_LIMIT=1`，400 与搜索额度 429 各一例：200、两次都在 alice、第二次不带自动工具、耗时 1 到 2 分钟、不冷却、进度写“原账号（指定账号）再试…第 1/1 次”、运行日志不写账号切换；复查给的变异体下两例都失败） |

文档同步：docs/auto-tools.md（4.3、4.6、10.C4、10.D6、10.N2、附录 A11、附录 B、第 13 节第 6 行的更正）、docs/logging.md（“要求联网但没开工具”两处与管理页、诊断脚本的出入）、docs/anti-truncation.md 3.14.3、docs/development.md、README 两份（敏感链接：紧挨着的几个链接逐个认、一次性验证码参数）。

### 所有者 12-17 的两处决定

合并后复查第三轮留给所有者的两处取舍，12-17 按推荐定下：

- **不准入时换号再试**（5.8 第 3 步、7.2 L7）：网关自动加的工具引起上游 400（或能认出是搜索额度的 429）、同账号重发又因账号每分钟次数、出口限速或冷却不准入时，交给生成服务换号再试（没有其他可用账号或指定了账号时在原账号等名额），保留现状。这与“只有 429、401 才换号”字面上不同，理由是这次拒绝由网关自动加的工具引起，不是账号的问题；沿用原生续写被拒改回补用户消息时 400 换号的先例。
- **“要求联网但没开工具”三处同一口径**（4.6、7.4）：管理页请求卡片的标签（`askSearchSuppressed`）与 `diag_truncation.sh` 的“要求联网但没开工具”一项，由“带任意 `auto_*`/`regen_*` 就排除”改为与日志那一行一致：提前打开过任何工具（`auto_search`、`auto_url`、`auto_code`：发出去的请求已带工具）或兜底打开过搜索（`regen_search`）时排除；只兜底打开了读网页或代码执行（`regen_url`、`regen_code`）、只有 `auto_used` 或 `auto_off` 时照常显示、照常计。推荐时原写“只看 `auto_search`、`regen_search`”，复查发现日志在提前打开读网页或代码执行时也不写（请求已带工具，`requestNoTools` 为假），只看搜索反而会在这两种情形造出新的出入，所以按“三处一致”的本意把 `auto_url`、`auto_code` 也算进排除。罕见例外见 4.6。`off` 时没有这些标志，三处都与原先相同；Go 代码只改注释与测试，请求、响应、事件与日志不变，`internal/app/testdata` 的金样没有改动。测试：`web/src/autoTools.test.ts` 的 J2 用例（排除与照常显示的各种标志组合）；`internal/requestdb` 的 `TestDiagTruncationAskSearchExclusion`（13 种标志组合各占一个模型、逐组核对计 0 还是 1）与 `TestDiagTruncationScript`（混合库里带 `auto_url`+`auto_off`、`regen_search` 的不计，带 `regen_code`、只有 `auto_off` 的照计）；`internal/aistudio` 的 `TestAutoToolAskSearchNote`（日志一侧：提前打开读网页、代码执行不写，提前打开读网页后 400 去掉工具重发不写，`off` 下同样的提示照写）。
