# Build 通道

AI Studio 的 Build 应用经官网宿主页调用 MakerSuite 代理 RPC 访问 Gemini API，这部分调用使用与 Playground 分开计算的额度。服务把 Build 作为与 Playground 对等的生成通道：同一账户同时拥有两份额度，生成请求按账户与通道的组合调度。本文定义代理 RPC 的 wire、请求头与 WAA、模型目录与资格、调度与冷却、Gemini API JSON 的逐字段映射、响应解码、错误与额度处理，以及通道的配置与显示。WAA proof 的生成见 [WAA 实现](waa.md)，Playground 的 `GenerateContent` 见 [协议规范](protocol.md)。

本文的 Build 通道即 Build 应用代理（`ProxyStreamedCall`、`ProxyUnaryCall`），与原项目（上游 Mag1cFall/AIStudio2API）v0.3.17 适配的“Build 新协议”不是一回事：后者指 Build 页面右侧的写代码助手（模型名带 `-build`，新协议为 `AppletGenerationService/StreamRunAgentTask`），本服务没有这类模型，那次改动不影响 Playground 与本通道。官网停用经 Build 代理的生成（`PROXY_GENERATION_DISABLED`）时，服务自动暂停 Build、当次请求改走 Playground（见 [协议规范](protocol.md) 的“Build 代理”一节）；本机 Build 实际还在不在用、运行日志里最近是否全局暂停，可以用 `bash tools/diag_build.sh` 只读检查，用法与结果的读法见 README 的[官网停用 Build 通道的生成](../README.md#官网停用-build-通道的生成)；现在是否全局暂停以 `bash tools/diag_start.sh` 的状态段或 `GET /api/status` 的 `build_channel` 为准。

## 1. 官网机制与通道配置

Build 应用运行在 `*.scf.usercontent.goog` 的 blob 沙箱 iframe 中。宿主页先向 iframe 发送 `bootstrap` 消息与 `MessagePort`，iframe 内的 shim 接管匹配 `https://generativelanguage.googleapis.com/.*`、`https://ai.studio/.*` 与 `applet:.*` 的 `fetch`，再通过端口发送 `fetch`、`websocket_open`、`get_host_url`、`get_model_quota` 等消息。用户选择付费 API key 时，宿主页携带该 key 直连 Gemini API；AIStudio2API 实现无 key 的 MakerSuite 代理分支。

宿主页转发前要求 `navigator.userActivation.hasBeenActive` 为真，同时满足累计 30 次可信 `mousemove`、5 次可信 `keydown` 或处于移动设备中的任一条件。未满足时 iframe 的 `fetch` 保持等待；这个状态只存在于页面桥接层，代理 RPC 的字段和请求头不携带激活标记。服务由账户 Worker 直接发送代理 RPC，以 RPC wire 为实现边界，无需复制 iframe 的交互门控。

| Gemini API 请求 | 代理 RPC |
| --- | --- |
| `:streamGenerateContent` | `ProxyStreamedCall` |
| 其他方法 | `ProxyUnaryCall` |
| Files 与缓存上传 | `ProxyUnaryFileApiCall` |
| Live WebSocket | 宿主页 WebChannel 转发 |

服务接入 `ProxyStreamedCall` 与 `ProxyUnaryCall` 上的生成和模型目录。`ProxyUnaryFileApiCall` 与 Live 桥接的处理见“能力路由与边界”。

### 配置与显示

`UPSTREAM_CHANNELS` 列出启用的生成通道：

| 值 | 通道 |
| --- | --- |
| `playground` | 官网 Playground 的 `GenerateContent` |
| `build` | Build 应用代理的 Gemini API 调用 |

- 默认值为 `playground,build`；逗号分隔，去除空白并转小写；至少一个，不能重复，其他值在配置校验时报错
- 列表顺序即同一账户内的通道顺序
- 配置来源为 `.env`、管理页面设置中的“上游通道”（至少保留一个，保存为 `playground,build` 顺序）或 `PUT /api/config` 的 `upstream_channels`；保存后立即生效，不需要重启生成服务（候选索引按新的通道顺序重建；运行中新启用 Build 时，没有 Build 目录的账户由后台目录同步补齐）
- 官网停用经 Build 代理的生成（`PROXY_GENERATION_DISABLED`）时不必改这个配置：服务自动暂停 Build、生成改走 Playground，并定期试探恢复，见 [协议规范](protocol.md) 的“Build 代理”一节

通道在以下位置显示：

| 位置 | 字段 |
| --- | --- |
| `GET /v1/models`（OpenAI 格式）、`GET /v1beta/models`（Gemini 格式）、管理端 `GET /api/models` 与管理页面模型列表 | 模型对象的 `channels`，列出至少一个启用账户可调用该模型的通道 |
| `GET /api/requests` 与管理页面请求列表 | 请求当前尝试的 `channel` |
| 请求日志 `request.channel` 与管理页面日志 | 请求实际使用的通道 |
| `GET /api/cooldowns` 与管理页面冷却列表 | `channel` 与去掉 `build:` 前缀的 `model_id` |

## 2. 代理 RPC 与 WAA

两个 RPC 位于 MakerSuite 服务：

```text
https://alkalimakersuite-pa.clients6.google.com/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/ProxyStreamedCall
https://alkalimakersuite-pa.clients6.google.com/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/ProxyUnaryCall
```

### 请求

| protobuf field | 内容 |
| ---: | --- |
| 1 | Gemini API 路径 |
| 2 | 请求体 JSON 字符串；GET 为查询参数的 JSON 对象 |
| 3 | WAA proof；模型目录请求为 `null` |
| 4 | HTTP 方法，只用于 `ProxyUnaryCall` |

```json
["/v1beta/models/<MODEL_ID>:streamGenerateContent", "<GEMINI_API_JSON>", "<WAA_PROOF>"]
["/v1beta/models/<MODEL_ID>:generateContent", "<GEMINI_API_JSON>", "<WAA_PROOF>", "POST"]
```

模型的 AccessModes 非空且 Free 权益不能使用时（需要 Pro、Ultra 等订阅），生成经 `ProxyUnaryCall` 与 `:generateContent`；其余模型经 `ProxyStreamedCall` 与 `:streamGenerateContent`。`ProxyUnaryCall` 在整段回复生成完后一次返回，不能逐块输出：这类模型的流式请求落到 Build 通道时，客户端会在结束时一次收到全部内容。需要逐块输出时，把模型加入 `STREAM_PLAYGROUND_MODELS`（见“调度与冷却”），其流式请求先用 Playground 通道（`GenerateContent` 携带权益头、逐块返回），Playground 繁忙时立即改用 Build。管理页目录的 `build_unary` 标出这类模型，服务配置页据此列出可以加入的模型（只列同时可经 Playground 调用的）。

### 请求头

代理 RPC 的请求头集合、顺序与取值和 Playground 文本请求的 `GenerateContent` 相同：`content-type`、`x-goog-api-key`、`x-goog-authuser`、`x-user-agent`、`x-aistudio-visit-id`、`x-goog-ext-519733851-bin`、`authorization` 与账户 Cookie。Playground 图片请求不带 `x-goog-ext-519733851-bin`，Build 代理请求生成图片时仍携带该头。权益头 `X-AIStudio-G1-Tier` 只随 `ProxyUnaryCall` 发送（Pro 为 `TIER1`、Ultra 为 `TIER2`、Plus 为 `TIER0`，Free 不带），`ProxyStreamedCall` 不带该头。需订阅权益的模型经 `ProxyStreamedCall` 调用时上游返回 HTTP 403 与 Code 7，因此这类模型固定使用 `ProxyUnaryCall`。

### WAA

proof 位于 field 3，由账户的同一个 WAA Worker 生成，与 Playground 共用 VM。binding 为 field 1 与 field 2 以单个空格连接：

```text
/v1beta/models/<MODEL_ID>:streamGenerateContent {"contents":[...],"generationConfig":{...}}
```

摘要为 binding 的 SHA-256 小写十六进制。受保护请求由 Worker 发送，Camoufox 后端经页面原生 `fetch`，纯 Go 后端经账户固定出口的 Go HTTP。

### 响应

`ProxyUnaryCall` 成功响应为一个 ProxyResponse：

```json
["<GenerateContentResponse JSON>"]
```

`ProxyStreamedCall` 响应的 field 1 为 repeated ProxyResponse；流中出错时响应列表之后带 google.rpc 状态 `[code, message]`：

```json
[[["<GenerateContentResponse JSON>"], ["<GenerateContentResponse JSON>"]]]
[[["<GenerateContentResponse JSON>"]], [8, "<MESSAGE>"]]
```

ProxyResponse 的索引 `0` 是 JSON 字符串正文，索引 `2` 是 Base64 字节正文，两者取其一。每个正文是一段完整的 Gemini API `GenerateContentResponse`。流式解码器在响应列表中每出现一个完整元素时立即解码。

## 3. 模型、资格与调度

### Build 目录

账户同步模型目录时，Playground `ListModels` 成功后，Build 通道启用的账户再经 `ProxyUnaryCall` 读取 Gemini API 模型列表：

```json
["/v1beta/models", "{\"pageSize\":\"200\"}", null, "GET"]
```

响应含 `nextPageToken` 时把它写入查询对象的 `pageToken` 继续读取，最多 10 页。每个模型条目映射为：

| Gemini API 字段 | 目录字段 |
| --- | --- |
| `name` | 去掉 `models/` 的 ID |
| `displayName`、`description` | 名称与描述 |
| `inputTokenLimit`、`outputTokenLimit` | token 上限 |
| `supportedGenerationMethods` | methods；含 `generateContent` 时设置聊天能力 |
| `thinking` | 思考能力 |

Build 目录保存在账户内存中，不写入 `runtime-state.json`。读取失败时该账户本轮目录同步记为失败，进入待重试集合，按 30 秒周期重试。

### 通道资格

账户的 Build 通道可以承担模型 M 的请求，需要同时满足：

1. 请求是普通生成：方法为 `generateContent`，没有 capability 限定、资源绑定、专用 scope 或 Playground 固定要求
2. `UPSTREAM_CHANNELS` 启用 `build`
3. 账户的 Build 目录包含 M 且 methods 含 `generateContent`
4. M 出现在任一账户的 Playground 目录时：M 不是 Interactions 或转录模型，且账户权益满足 M 的 AccessModes
5. M 只在 Build 目录中时：M 不是只能配合 Computer Use 工具的模型

以下请求只使用 Playground：CountTokens、Live 与 Robotics、Veo、转录、Interactions 模型、带 Drive 文件引用的生成、带多说话人 `mode` 的 TTS。embedding、`aqa` 与只支持实时方法的模型没有 `generateContent`，不进入 Build 通道。

### 公开目录

公开目录是已启用通道的并集。Build 独有且至少一个启用账户可经 Build 调用的可生成模型加入公开目录。模型出现在 Playground 目录时，Build 请求使用 Playground 目录的默认参数与能力；Build 独有模型的默认输出上限为 `outputTokenLimit`，思考能力取 `thinking`。每个模型的 `channels` 列出可调用它的通道。

### 调度与冷却

候选单位为账户与通道的组合，组合按账户 ID 升序、同一账户内按 `UPSTREAM_CHANNELS` 顺序排列。调度仍先尝试已有热 Worker 的账户，再按需启动待机账户的 Worker，规则见 [开发与贡献](development.md)。

| 策略 | 组合推进 |
| --- | --- |
| `round-robin` | 每个模型记录上次选中的账户与通道，从其后的组合开始 |
| `fill-first` | 始终从首个可用组合开始 |
| `balanced` | 组合推进与 `round-robin` 相同（账户池把它存成 `round-robin`）；app 层另让不固定账户的选号先用没有进行中请求的热 Worker，冷启动按今日发送数挑号，并轮换驻留 Worker，见 [README](../README.md#平均调用) |

- 并发槽位、Worker 与 WAA 按账户共享，两个通道占用同一组请求槽位
- 冷却按通道记录：Playground 为 `<模型>`，Build 为 `build:<模型>`；全局 `*` 冷却对两个通道都生效
- 账户只有在其全部支持的通道都冷却时才视为该模型冷却
- 一个通道返回额度错误后写入该通道冷却；同一账户另一通道可用时，请求在同一账户的另一通道重试，不计为已尝试账户
- 全部候选组合冷却时，最早恢复时间在 1 分钟内的请求排队等待，更晚的请求返回 HTTP 429 `rate_limit_exceeded`，消息给出最早恢复时间
- 生成成功在该通道的 scope（`<模型>` 或 `build:<模型>`）上写入 `verified`

`STREAM_PLAYGROUND_MODELS`（逗号分隔的模型 ID，默认为空）列出流式请求优先走 Playground 的模型。为空时两个通道按上表照常轮询。请求的模型（别名已解析为规范 ID，按降级判定的规则整理：去空白、去 `models/` 前缀、不分大小写）在列表中、请求为流式、两个通道都启用，且请求没有指定账号、没有绑定文件、不限定只走某个通道时，每次尝试：

1. 先不等待地取 Playground 账号（`acquireWarmLeaseNow`）：空闲的热 Worker 账号直接使用；没有时，所在 Worker 分区有空槽且冷启动名额空闲的备用账号现场启动 Worker；不加入调度等待队列，不等账号空闲、Worker 启动或替换、冷却结束
2. 没有立即可用的 Playground 账号（全部忙碌、达到单账户并发或 Worker 容量上限、冷却、不支持该模型）时写入请求进度（忙碌、容量已满或冷却中为“Playground 繁忙，改用其他通道”，不支持该模型或全部冷却超过 1 分钟为“Playground 没有可用账号，改用其他通道”）与 trace 记录，立即按默认条件在全部启用通道中选号，这一步照常排队等待。两个通道共用账户并发，排队等到的账户空闲时它的 Playground 同样空闲：这一步每个账户先 Playground 后 Build，轮询只在账户之间推进，账户的 Playground 冷却或不支持该模型时才用它的 Build；第 1 步现场启动 Worker 失败的账号这一步不再启动，候选用尽时按启动失败原因返回

换号重试的每次尝试都按同样的规则选号，号池（`/ultra`）限制不变。非流式请求与不在列表中的模型不受影响。降级判定拦截的模型沿用降级判定自己的 Playground 优先：等待 Playground 账号，只有 Playground 没有可用账号时才改用其他通道；模型同时在两个列表中时按降级判定处理。设置可在管理页“服务配置”或 `PUT /api/config` 的 `stream_playground_models` 修改，保存后立即生效。

### 附件与文件引用

| 输入 | Build | Playground |
| --- | --- | --- |
| 内联附件 | 直接写入 `inlineData` | 上传到本次生成账户的 Drive，以 file ID 引用；账户没有 Drive 授权时保持 inline data 内联发送（见 [protocol.md](protocol.md)） |
| YouTube 链接 | `fileData` | external media Part |
| Drive 文件引用 | 不接受 | 使用文件所属账户 |

带 Drive 文件引用的生成固定走 Playground。文件所属账户没有可调度的 Playground 候选，或其冷却在 1 分钟后才恢复时，文件临时复制到其他账户，由该账户的 Playground 生成，请求结束后回收副本。

## 4. 请求映射

Build 请求与 Playground 共用同一预处理：工具可用性校验、模型媒体默认值、TTS 台词处理、参数校验与目录默认值。停止序列不发送，由本地匹配截断（见本节“停止序列、usage 与终态”）。请求体顶层字段：

| 字段 | 取值 |
| --- | --- |
| `contents` | 规范 contents |
| `systemInstruction` | system 非空时为 `{"parts":[{"text":"<SYSTEM>"}]}` |
| `tools` | 工具声明 |
| `toolConfig` | 同时声明函数与 Google 工具时为 `{"includeServerSideToolInvocations":true}`；工具选择写 `functionCallingConfig`（见 [protocol.md](protocol.md) 的“工具选择”）；`full-` 工具包裹时为 `{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["final"]}}`（见下文“tools”） |
| `generationConfig` | 生成参数 |
| `safetySettings` | 骚扰、仇恨、色情、危险四类 `OFF`，请求中的类别按名称覆盖或追加；图片路由只发送请求中的类别，没有时不发送 |

```json
{
  "contents": [{"role": "user", "parts": [{"text": "Reply OK"}]}],
  "systemInstruction": {"parts": [{"text": "你是诊断助手"}]},
  "generationConfig": {
    "maxOutputTokens": 512,
    "temperature": 0.2,
    "thinkingConfig": {"includeThoughts": true, "thinkingLevel": "LOW"}
  },
  "safetySettings": [
    {"category": "HARM_CATEGORY_HARASSMENT", "threshold": "OFF"},
    {"category": "HARM_CATEGORY_HATE_SPEECH", "threshold": "OFF"},
    {"category": "HARM_CATEGORY_SEXUALLY_EXPLICIT", "threshold": "OFF"},
    {"category": "HARM_CATEGORY_DANGEROUS_CONTENT", "threshold": "OFF"}
  ]
}
```

### contents

user 与 tool 角色写为 `user`，assistant 写为 `model`，没有 part 的 content 省略。user 文本中的 YouTube 链接先转为 external media part。

| 规范 Part | Gemini API Part |
| --- | --- |
| text | `text`；带说话人或风格时附 `speechMetadata {speaker, style}`；思考文本带 `thought: true` |
| inline data | `inlineData {mimeType, data}`，data 为标准 Base64 |
| external media | `fileData {mimeType, fileUri}` |
| Drive file | 返回参数错误 |
| function call | `functionCall {name, args, id?}` |
| function result | `functionResponse {name, response, id?}` |
| executable code | `executableCode {language, code}` |
| code execution result | `codeExecutionResult {outcome, output?}` |
| 只有签名 | `text: ""` |

- thought signature 写入 Part 的 `thoughtSignature`；函数调用没有签名时写 `skip_thought_signature_validator`
- function result 与 Playground 的关联规则相同：先按 call ID 关联当前轮尚未返回结果的调用，未匹配且只剩一个待返回调用、结果不带名称或名称与它相同时关联该调用；缺少名称时补上调用的名称，关联上的调用从待返回列表移除。同一轮两个调用时，第一个结果按 ID 关联后，第二个不带 ID 的结果关联剩下的调用；两个不带名称的结果对应同一个调用时返回参数错误
- 函数参数与结果是 JSON 对象时原样写入，其他 JSON 值封装为 `{"result":<VALUE>}`
- 代码执行结果的 outcome 不是 `OUTCOME_OK` 时 `output` 写错误文本

### tools

| 工具 | Gemini API |
| --- | --- |
| 函数声明 | `{"functionDeclarations":[{"name","description?","parametersJsonSchema?"}]}`，JSON Schema 原样发送（OpenAPI 写法的 `parameters`，即类型名大写、`nullable`，先转成 JSON Schema），只为 `required` 列出而 `properties` 没有定义的属性补上 `{}`（上游否则以 `property is not defined` 拒绝；超过 1 MiB 的 Schema 不补，不需要补齐时发送原始字节，规则见 [protocol.md](protocol.md) 的 Schema 归一化） |
| Google Search、Image Search | `{"googleSearch":{...}}`；请求 Image Search 时带 `searchTypes {imageSearch, webSearch?}`；时间范围写 `timeRangeFilter {startTime, endTime}`（RFC 3339 UTC） |
| Code Execution | `{"codeExecution":{}}` |
| URL Context | `{"urlContext":{}}` |
| Google Maps | `{"googleMaps":{}}` |

工具选择为默认或 `auto` 时发送工具声明，`none` 时省略 `tools`，其他取值返回参数错误。

`full-` 的工具包裹（抗截断第 4 步起，见 [protocol.md](protocol.md) 的“工具包裹（full-）”）：能包裹的 `full-` 请求落到 Build 时，`tools` 只多一个内部函数 `final`（照上表的函数声明写法，`parametersJsonSchema` 为 `content` 字符串、`more` 布尔值、两项必填），`toolConfig` 写 `{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["final"]}}`（由请求上不序列化的内部标记决定，不改客户端的工具选择），系统指令末尾换行追加交付规则；回执续接的各轮在 `contents` 末尾按批追加 `role=model` 的 `functionCall`（参数与 `thoughtSignature` 原样，缺签名补 `skip_thought_signature_validator`）与 `role=user` 的 `functionResponse`（`name=final`，`response` 为 `{"status":"delivered"}`，最新一批最后一条另带 `instruction`），`safetySettings`、`tools`、`toolConfig` 与第一轮逐字节相同；降级之后去掉 `final` 与 ANY + `["final"]`，`tools`、`toolConfig` 回到客户端原始请求的写法。带 Google 内置工具或 `tool_choice=none` 时不包裹。

### generationConfig

| 字段 | 取值 |
| --- | --- |
| `maxOutputTokens` | 请求值或目录默认值，按模型上限校验；带语音配置且未显式设置时不发送 |
| `temperature`、`topP`、`topK`、`seed` | 请求值或目录默认值 |
| `responseMimeType` | 请求值 |
| `mediaResolution` | 请求值，大写的 Gemini API 枚举名；未设置或 `MEDIA_RESOLUTION_UNSPECIFIED` 时不发送 |
| `responseJsonSchema` | 请求的 JSON Schema 原样发送 |
| `responseModalities` | 大写模态名；图片模型补 `IMAGE`、`TEXT`，TTS 与音乐模型补 `AUDIO` |
| `imageConfig` | `{aspectRatio?, imageSize?}`；可设置分辨率的图片模型默认 `1K` |
| `speechConfig` | 单声音为 `voiceConfig.prebuiltVoiceConfig.voiceName`；多说话人为 `multiSpeakerVoiceConfig.speakerVoiceConfigs[{speaker, voiceConfig}]` |
| `thinkingConfig` | 模型支持思考时发送：`includeThoughts: true`、`thinkingBudget`、`thinkingLevel` |

thinking level 由 Playground 枚举换算：Low=`LOW`、Medium=`MEDIUM`、High=`HIGH`、Minimal=`MINIMAL`、Extra High=`EXTRA_HIGH`（GenerationConfig 里的请求编号 `6`，ListModels 编号 `5` 同样认）；只在 Build 可用的模型没有等级列表，`xhigh` 与 `-xhigh` 按 `HIGH`。`reasoning_effort`、预算与等级之间的换算规则与 Playground 相同。

TTS 模型带 `speech_metadata` 能力时，`说话人: 台词` 文本按多说话人配置拆成带 `speechMetadata` 的分段；其他 TTS 模型把分段的说话人与风格折叠回台词文本。Build 代理请求的 `multiSpeakerVoiceConfig` 只含 `speakerVoiceConfigs`，带 `mode` 的请求走 Playground。

Playground 私有字段在 Build 请求中不发送：账户时区、GenerateContent 与 generation config 的固定槽、可设置分辨率图片模型的默认工具槽。不等于 1 的 `candidateCount` 由公开适配器拒绝；penalty 与 logprobs 参数由公开适配器忽略，不发送。

## 5. 响应、终止与 usage

每段 `GenerateContentResponse` 解码为规范事件：

| 字段 | 事件 |
| --- | --- |
| `text`（`thought` 为假） | text |
| `text`（`thought: true`） | reasoning |
| `inlineData`（`thought` 为假） | media，Base64 解码为字节（标准与 URL 安全两种字母表、带或不带填充都接受；`mimeType` 为空时按文件头判断） |
| `executableCode` | executable code |
| `codeExecutionResult` | code execution result；`OUTCOME_OK` 时 `output` 为输出，否则为错误 |
| `functionCall` | tool call，`args` 缺失时为 `{}` |
| 只有 `thoughtSignature` 的 Part | thought signature |
| `citationMetadata.citationSources` | citation（`uri`、`title`、`startIndex`、`endIndex`） |
| `groundingMetadata` | grounding |
| `usageMetadata` | usage |
| `finishReason` | usage 与 finish；同一 candidate 的 `finishMessage` 作为 finish 的结束说明 |

- Part 的 `thoughtSignature` 附在该 Part 产生的事件上
- 带 `thought: true` 的 `inlineData` 是图片模型思考过程中的草图，不作为输出媒体
- `groundingMetadata` 读取 `webSearchQueries`、`searchEntryPoint {renderedContent, sdkBlob}`、`groundingChunks` 的 `web`、`retrievedContext`、`maps`（`uri`、`title`、`text`、`placeId`）与 `image`（`sourceUri`、`title`、`domain`）：每个 chunk 取第一个能读的来源，一个都没有时换成 `unknown` 占位项（原先跳过，后面 chunk 的索引整体错位）；`groundingSupports`（segment 的 `partIndex`、`startIndex`、`endIndex`、`text`，`groundingChunkIndices`，`confidenceScores`）与 `googleMapsWidgetContextToken`
- `usageMetadata` 的 `totalTokenCount` 大于 0 时记录：`promptTokenCount` 为输入，`candidatesTokenCount` 为输出，`thoughtsTokenCount` 为思考，`toolUsePromptTokenCount` 为工具；缺少 `candidatesTokenCount` 时输出为总数减去其余三项
- 只对 NB3 范围（所选账户的目录行，见 [protocol.md](protocol.md#listmodels)）另外读取 `groundingMetadata.imageSearchQueries`、`groundingChunks` 里 `image` 的 `imageUri`，以及 `usageMetadata` 的 `promptTokensDetails`、`candidatesTokensDetails`、`toolUsePromptTokensDetails`（`{modality,tokenCount}`，proto3 省略的 `tokenCount` 按 0、`modality` 按 `MODALITY_UNSPECIFIED`）。它们写得不对时只忽略读不出的那一项、写一行容错日志，不影响这一块的其余内容。其他模型不读，响应与原先相同。各入口怎样输出见 [NB3 图片搜索的来源](protocol.md#nb3-图片搜索的来源)与 [Gemini GenerateContent](protocol.md#gemini-generatecontent)
- 第一次出现 `finishReason` 时先发出最近的 usage，再发出 finish；终止原因为去掉 `FINISH_REASON_` 前缀后的小写枚举名，与 Playground 的规范终止原因一致，`UNSPECIFIED` 为 `unspecified`
- 没有 candidate 且带 `promptFeedback.blockReason` 时返回 prompt feedback 错误，原因为去掉 `BLOCK_REASON_` 前缀的小写枚举名；`promptFeedback.blockReasonMessage` 作为拦截说明附在内部错误与管理日志里，公开错误消息不含这段原文
- candidate 的 `finishMessage`（上游对结束原因的说明）去掉首尾空白后随 finish 事件保留：写进管理日志的 `上游结束说明`，并作为 Gemini 响应的 `finishMessage` 返回
- 多于一个 candidate 时取第一个并写一行容错日志（原先按协议错误中止）；正文不是 JSON（含字段类型变化，如用量写成字符串、`thought` 写成 `"true"`，整块失败，见下文）或 Base64 无效时返回带路径的协议错误；流结束时没有 `finishReason` 同样为协议错误。容错规则与日志见[解码容错规则](protocol.md#解码容错规则)
- 未做的容错（通道目前被官网停用，重新启用前再改）：字段类型变化（`usageMetadata` 的数写成字符串或带小数、`thought` 写成字符串、`executableCode.language` 与 `codeExecutionResult.outcome` 写成数字、`groundingChunkIndices` 写成字符串）仍使整块解码失败；代理响应元素为 `[]` 或只带头部时仍报“代理响应缺少正文”

### 停止序列、usage 与终态

Build 与 Playground 的事件流经过同一处理：

1. 停止序列不发送给上游；本地在 text 事件中匹配，命中时截断正文并关闭上游流，终态为 `stop_sequence`
2. 带停止序列的请求并行调用同账户的 Playground `CountTokens`，命中时用计数的输入总数加已输出内容构造 usage；计数失败时省略 usage
3. 上游没有返回 usage 时在本地统计输入、工具声明、思考与输出
4. usage 在 finish 之前发出

## 6. 错误、额度与能力边界

HTTP 非 200 响应解码为协议错误，保留 HTTP 状态、google.rpc code、消息与 `ErrorInfo` 元数据。错误正文有两种形状：

```json
[7, "The caller does not have permission"]
[null, [7, "The caller does not have permission"]]
```

`ProxyStreamedCall` 流尾状态的 code 为 0 表示成功（流尾为 `null`、`[]` 或 code 为 `null` 时同样按 0：JSON+protobuf 省略了默认值；原先报“流尾状态无效”，内容与完成事件已经解出，最后仍按错误结束），其他 code 按下表换算 HTTP 状态：

| code | HTTP |
| ---: | ---: |
| 3、9 | 400 |
| 4 | 504 |
| 5 | 404 |
| 7 | 403 |
| 8 | 429 |
| 13 | 500 |
| 14 | 503 |
| 16 | 401 |
| 其他 | 502 |

- HTTP 429 按 `quota_unit`、`quota_limit`、`quota_metric`、错误文案的顺序取第一个有周期证据的字段，识别分钟限额与每日限额（同一指标名同时有分钟和每日两种限额，不能按指标名猜周期；没有任何周期证据、只有通用文案 “You exceeded your current quota” 时按每日限额处理，文案带 “reached your usage limit” 也是每日证据；QuotaFailure 与 GeminiApiErrorDetails 违规项的 `quota_id`、`quota_metric` 同样参与，见 [development.md](development.md) 的“额度 429 的识别”）：分钟限额冷却到窗口重置（`window_start_time` 异常时最多一分钟），每日限额冷却到下一个额度日，没有周期证据的 429 冷却 30 秒；其中生成请求本身返回的、非全局、上游也没给恢复时间的（裸 `Quota exceeded` 等）在冷却到期后再次出现时逐级加长（5 分钟、30 分钟、2 小时、到次日零点，该通道成功一次即清零；没有判定为独立额度时两个通道共用一份档位，任一通道成功都清零，冷却也同步到另一启用通道，见 [development.md](development.md) 的“连续裸限流逐级冷却”），文件复制、附件上传返回的 429 只冷却本通道 30 秒。上游给出恢复时间（依次取 `google.rpc.RetryInfo`、错误文案里的 `retry in <时长>`、`Retry-After`）时，分钟限额与无证据 429 以它为准，每日限额取它与下一个额度日中较晚的时间。只有元数据明确为全局（`_global`、`PerProjectPerUser`）且没有按模型标记时写入账户 `*`，其余写入 `build:<模型>`。流尾错误与已经输出内容后才出现的 429 同样写回冷却
- 流尾错误按换算后的 HTTP 状态处理；首个上游语义事件之前的 401、403、404、429 与 5xx 进入换号、换通道与冷却流程，之后的错误以流内 error 结束。例外（抗截断第 4 步，对所有经 Build 的请求）：`finishReason` 为 `STOP` 的完成 chunk 之后、没有再交出内容时的流尾错误、读流出错、断开与 EOF 异常按正常完成（流尾错误挂在结束事件上、照流内错误处理账号状态，429 照常冷却），见 [protocol.md](protocol.md) 的“Build 代理”
- 模型名带 `long-`、`full-` 的请求落到 Build 时同样自动续写与抗截断（第 4 步起，各轮按 Gemini API 格式发送；能包裹的 `full-` 同样用工具包裹，`toolConfig` 写 ANY + `["final"]`，见上文“tools”），见 [protocol.md](protocol.md) 的“自动续写与抗截断”
- HTTP 403 与 Code 7 保留账户与模型资格，请求切换到其他账户；生成请求对该账号 Build 通道的这个模型（`build:<模型>`）写入递增冷却，同一账号 Playground 仍可用时先在那里再试一次
- 模型不存在返回 404 Code 5；只能配合 Computer Use 的模型在纯文本请求时返回 400 Code 3，这类模型不进入 Build 通道

### 能力路由与边界

| 能力 | 当前处理 |
| --- | --- |
| Live WebSocket | 使用 Playground `BidiGenerateContent` |
| Files 与缓存上传（`ProxyUnaryFileApiCall`） | 未接入；附件以 `inlineData` 发送 |
| embedding | 上游 `batchEmbedContents` 返回 200，`embedContent` 返回 404；服务未公开接入 |
| Interactions（`/v1beta/interactions` 返回 404） | 使用 Playground `CreateInteractionStream` |
| Free 账户的订阅图片模型 | 上游返回 403，调度按 AccessModes 排除 |
| 付费 API key 直连 | 不使用 |

## 7. 实现位置

| 路径 | 职责 |
| --- | --- |
| `internal/config/config.go` | `UPSTREAM_CHANNELS` 解析与校验 |
| `internal/app/channels.go` | 配置到调度池通道的转换 |
| `internal/aistudio/channel.go` | 通道定义、冷却 scope、通道资格、组合排序与公开目录 `channels` |
| `internal/aistudio/accounts.go` | 候选分类、租约通道、全部冷却错误 |
| `internal/aistudio/build.go` | 请求编码、代理 wire、binding、响应与流尾解码、Build 目录 |
| `internal/aistudio/generate.go` | 通道分派、共用预处理、停止序列与 usage |
| `internal/aistudio/service.go` | 受保护发送与 Build proof field |
| `internal/aistudio/upload.go` | Build 通道保留内联附件 |
| `internal/app/runtime.go` | 重试、冷却写入、同账户换通道、文件引用复制 |
| `internal/app/admin.go`、`internal/api` | 冷却、请求、日志与模型目录中的通道字段 |
| `web/src` | 设置页通道选择与各列表的通道显示 |

### 协议实现

新增一个 Build 代理方法或把现有公开能力接到 Build 时，按以下顺序落点：

1. 在 `internal/aistudio/build.go` 定义 Gemini API 路径、HTTP 方法、JSON 请求体与 `ProxyStreamedCall` 或 `ProxyUnaryCall` 外层；binding 始终取最终路径和最终 JSON 文本，避免编码后再改正文
2. 在 `internal/aistudio/channel.go` 声明候选资格与 Playground 固定条件；文件归属、专用 scope、模型方法和账户权益必须在取得租约前确定
3. 在 `internal/aistudio/generate.go` 复用规范请求预处理，并为 Build 编码器只映射 Gemini API 公开字段；Playground 私有槽位留在 Playground 编码器
4. 在 `DecodeBuildStream` 或 `DecodeBuildUnary` 把完整 Gemini API 响应转成规范事件；流式外层按完整 ProxyResponse 元素切分，不能按网络 chunk 猜测 JSON 边界
5. 把错误映射到统一的 HTTP 状态、重试阶段与通道冷却 scope；首个语义事件之后的错误只能作为流内终态
6. 将模型 `channels`、请求 `channel` 与冷却 `channel` 暴露到管理 API 和页面，使实际路由可以直接观察

### 最小验收矩阵

| 范围 | 必须确认的结果 |
| --- | --- |
| 通道选择 | `playground`、`build` 单独启用和同时启用时，目录与实际路由一致 |
| 额度隔离 | 一个通道进入模型冷却后，同一账户的另一个通道仍可承担请求；全局冷却同时作用于两者 |
| 协议 | Chat、Responses、Anthropic 与 Gemini 的非流式、流式正文和终态一致 |
| 内容 | system、多轮、函数、Google 工具、图片输入、TTS 与图片输出按模型能力编码 |
| 生命周期 | 取消、客户端断开、停止序列与流尾错误都释放租约和账户并发槽位 |
| 可观测性 | 模型目录、请求列表、请求日志和冷却列表显示同一个实际通道 |

调试代理正文时先保存最终 Gemini API JSON、外层数组和解码后的 google.rpc 状态。HTTP 200 只表示代理 RPC 到达；业务通过条件是收到预期内容、合法 usage 和唯一终态。
