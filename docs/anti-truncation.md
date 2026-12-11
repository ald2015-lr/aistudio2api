# 抗截断：结论、方案与实施计划

适用范围：所有经 Playground GenerateContent 与 Build 通道生成的文本模型（OpenAI Chat、OpenAI Responses、Anthropic Messages、Gemini generateContent / streamGenerateContent、Interactions 入口的非 Omni 模型）。画图、语音、转写、视频、Omni 不在范围内。

代码基线：main 6893ec9。文中 `文件:行` 以这个基线为准，简写：aistudio = internal/aistudio，app = internal/app，api = internal/api。本文只是方案，还没有任何代码改动。

---

## 0. 结论与推荐

### 0.1 截断是什么

“截断”指模型的回答没写完就停了。用户看到的是半句话、半个代码块，或者干脆一个空回复、一条报错。它不是一种故障，而是好几种原因的统称。上游（Google AI Studio）对每种原因给的信号不同，能不能救、该不该救也不同。

#### 本文常用的几个词

- **结束原因**：每条回复末尾带的一个英文代码，告诉客户端这条回复为什么停。常见的有：`stop`（OpenAI 格式；Anthropic 格式叫 `end_turn`，Responses 叫 `completed`），意思是“正常写完了”；`length`（Anthropic 叫 `max_tokens`），意思是“写到长度上限，没写完”；`content_filter`（Anthropic 叫 `refusal`），意思是“被内容审核拦下”。
- **上游结束原因**：Google 告诉本服务的结束原因，全大写。`STOP` 正常结束；`MAX_TOKENS` 写到长度上限；`OTHER`、`UNSPECIFIED` 没说原因就停了；`MALFORMED_FUNCTION_CALL`、`UNEXPECTED_TOOL_CALL` 是上游生成的函数调用格式坏了；`MALFORMED_RESPONSE` 名义上是“响应格式异常”，但 AI Studio 页面对它显示“Content blocked”（内容被拦），性质存疑（第 1 节第 23 条）；`SAFETY`（安全策略）、`RECITATION`（照搬了受保护的原文）、`LANGUAGE`（不支持的语言）、`PROHIBITED_CONTENT`（违禁内容）、`BLOCKLIST`（命中屏蔽词）、`SPII`（敏感个人信息）都是上游给出的明确拦截理由；`provider_N` 是本服务还不认识的编号，另有一些不认识的名称按小写原名出现（例如 `escalation`）。`MALFORMED_*` 是 `MALFORMED_` 开头的几种的统称。
- **`provider_finish_reason`**：本服务附在回复末尾的一个补充说明，写明真实原因，例如 `interrupted` 表示“上游中途断了、没补上”。多数客户端（包括酒馆）不显示它，在 new-api 日志和原始响应里能看到。
- **token**：模型计算长度的单位，大致一个汉字算一个。客户端设的最大输出长度（`max_tokens`）就以它为单位。
- **流式／非流式**：流式是边生成边发给客户端（打字机效果）；非流式是全部生成完再一次发出。
- **HTTP 状态码**：5xx 表示服务端出错，其中 504 是超时；429 表示账号额度或频率用完；401 表示账号登录失效。
- **函数声明／函数调用**：客户端告诉模型“你可以调用这些工具”（编码助手、开了插件或工具功能的聊天客户端会这样做），模型的回答可以是“调用某个工具”，而不是文字。
- **中转（new-api）**：客户端先连 new-api，它再转发给本服务。本服务返回 5xx 时，它可以换别的渠道重试；返回 200 时不重试。
- **Worker**：本服务为每个账号开的一个浏览器页面，请求经它发往 AI Studio。

### 0.2 截断的几种原因

| 原因 | 上游怎么表现 | 现在用户看到什么 | 能救吗 |
|---|---|---|---|
| 写到输出上限 | 结束原因 `MAX_TOKENS`，有正文 | 半截回复，结束原因 `length` | 能（用 `long-` 前缀自动续写，已有） |
| 思考把预算吃光 | `MAX_TOKENS`（偶尔 `STOP`、`OTHER`、`UNSPECIFIED`），只有思考、没有正文 | 空回复 | 能 |
| 流写到一半断了 | 没有结束帧、读到一半连接断开、流尾 5xx、浏览器无回应 | 流式：流内报错；非流式：HTTP 5xx，已生成的内容全部丢掉 | 能 |
| 上游无明确理由中止 | `OTHER`、`UNSPECIFIED` | 半截回复，却显示“正常结束” | 能 |
| 上游格式异常 | `MALFORMED_FUNCTION_CALL`、`UNEXPECTED_TOOL_CALL` | 还没输出时会自动重来（需要请求加过随机后缀：客户端指定 seed、温度为 0、最后一轮是工具结果，或关了 `REPEAT_PROMPT_NONCE` 时不重来）；已输出时半截、显示“正常结束” | 能 |
| 响应异常（AI Studio 页面显示 Content blocked） | `MALFORMED_RESPONSE` | 还没输出时自动重来（条件同上，现状）；已输出时半截、显示“正常结束” | **交出后第一期不续写**：它很可能是输出侧审核，保留已输出内容、按现在的方式如实结束，等第 1 步数据再定（第 1 节第 23 条） |
| 空回复 | `STOP` 但什么都没有 | 空回复 | 能（同样需要随机后缀） |
| 上游静默 | 开始输出后长时间没有任何字节 | 默认 5 分钟（`REQUEST_TIMEOUT`）后报超时 | 能 |
| `STOP` 但内容明显没写完 | 正常结束，正文停在半句或代码块没闭合 | 半截回复 | 只有“结束标记”能识别 |
| 内容策略与硬性拦截 | `SAFETY`、`RECITATION`、`LANGUAGE`、`PROHIBITED_CONTENT`、`BLOCKLIST`、`SPII`、输入被拦截，以及本服务不认识的结束原因 | 如实返回拦截原因（多数显示为被内容审核拦下；`LANGUAGE` 与不认识的原因显示为正常结束，原因写在补充字段里） | **不救**：上游给了明确理由，如实返回 |

现状的三个主要缺口（代码可证）：

1. 已经向客户端输出内容之后，任何中断都直接失败：流式收到流内错误，非流式收到 5xx、已生成的内容全部丢掉。
2. `OTHER`、`UNSPECIFIED`、`MALFORMED_*` 在 OpenAI、Anthropic、Responses 客户端看来都是正常结束（`stop`、`end_turn`、`completed`），客户端无从知道没写完。
3. 只有带 `long-` 的请求能续写，而且只认“写到上限”。

### 0.3 两种做法分别能救什么、救不了什么

**第一种：把输出（和输入）包进工具调用**，让模型把回答写进一个函数调用的参数里，网关再还原成正文。

- 能救：它带一个“写完没写完”的信号（参数没闭合、或者分段时带 `more` 标志），所以能识别“`STOP` 但没写完”。
- 救不了，甚至更糟：
  - 流断了：函数调用总是整块到达，没到达的那段整段丢；
  - 写到上限：被切断的调用整段丢，单调用方案会整篇丢；
  - 长参数更容易触发 `MALFORMED_FUNCTION_CALL`。
- 不能真流式：Gemini API 不支持流式函数参数（官方类型定义写明只有 Vertex 支持）。单调用时首字时间等于整段生成时间。经 new-api 转发时，响应头最多扣住 50 秒；Interactions 入口在整段生成期间，中转后面那段连接收不到任何字节，容易被 nginx（默认 60 秒）、Cloudflare（100 秒）的读超时掐断（见 2.4.1）。
- 社区宣称它“抗截断”，理由几乎都是“函数参数被外审掐断得少”，所有作者都承认没做过对照实验。这个收益落在安全边界之外，本方案不以它为目标。
- “把用户输入也包进工具”的目的是避开输入侧审核，和输出截断无关，不采纳。

**第二种：酒馆里的“防截断”办法**，要分两类看：

- 酒馆自带的“自动继续”（Auto-Continue）：你的理解是对的，它不是抗截断，只是多次调用。酒馆的自动继续只看“这条消息的 token 数是否小于目标长度”，小于就模拟点一次“继续”，完全不看结束原因（源码可证）。
  - 能救：写到上限、断流后留下的半截，可以靠多点几次“继续”补上（每次都是一个新请求）。
  - 救不了：自然写完的短回复也会被续写；被拦截的回复同样会续写；酒馆前端不读结束原因，分不清是哪种截断。
  - 本服务已经支持客户端的“继续”（预填充），它可以和本方案共存，但不需要依赖它。
- 第三方的“防截断”插件（如 ST-Gemini-Reply、momiao-gemini-transport）：做法其实是第一种，把回答包进工具调用，结论和第一种相同；插件作者自己也写明没做过对照实验，不能保证消除截断。

### 0.4 推荐怎么做

推荐**分层方案**（第 2 节的方案 C）：

1. **第一层：信号续写**（最终对所有文本模型默认开启）。
   - 只在上游信号明确表明“没写完”时动作：流断了、`OTHER`、`UNSPECIFIED`（上游明确给出的；本服务读不出的结束原因不算）、`MALFORMED_FUNCTION_CALL` 等函数调用格式异常、思考吃光预算、空回复、上游静默。`MALFORMED_RESPONSE` 在已输出内容之后第一期不续写（第 1 节第 23 条）。
   - 已经输出了内容：在同一个账号上，把已输出的正文放回对话、请模型接着写，接成同一条回复（“断点续写”）。思考吃光预算时，降低思考强度重发一次。
   - 还没输出内容：沿用现有的“同账号重新生成”，新增“空回复”“只有思考”两种原因。
   - 救不回时：流式保留已输出内容，按 `length` 结束，并附 `provider_finish_reason`（例如 `interrupted`），不再报错。非流式默认同样保留内容，也可以配置成和现在一样返回 5xx，方便 new-api 换渠道重试（第 1 节第 4 条）。
   - 没有截断的请求完全不受影响：不改请求、不加提示词、不多发请求，首字时间不变，照样真流式。
2. **第二层：结束标记**（可选，模型名加 `full-` 前缀开启）。要求模型写完后单独一行输出 `[[END]]`，网关边转发边删掉。缺标记时发一轮“核对续写”，模型认为已经写完就只回一个标记。这是唯一能识别“`STOP` 但其实没写完”的办法，代价是给请求加了提示词，所以默认关闭，先用观测数据看这种情况有多常见。
3. **不做工具调用包裹，也不提供实验开关**：它被宣称的“抗截断”收益是躲外审，落在安全边界之外；它唯一正当的好处（识别“`STOP` 但没写完”）由第二层结束标记覆盖（2.4、2.6）。
4. **明确拦截如实返回**：`PROHIBITED_CONTENT`、`BLOCKLIST`、`SPII`、`SAFETY`、`RECITATION`、`LANGUAGE`、未知的 `provider_N`、输入被拦截，以及可续写名单以外的任何结束原因（含本服务不认识、按小写原名出现的名称），一律不续写、不重来、不换号。救援轮里遇到这类拦截，也按拦截如实结束。

**要知道的代价**：

- 每一轮救援都是一次新的上游请求，计入账号每分钟窗口与日额度。默认每个请求最多救 3 轮。
- 拼接处可能不够通顺。原项目和另一个社区项目都因为“拼接后质量变差”回滚过同类功能，所以先在 `long-`、`full-` 上试用，用账本统计救回率并人工抽查接缝。
- 酒馆前端不显示结束原因：救不回时，酒馆用户看到的是一条外观正常的半截回复，不再弹错误提示。运营者可以在请求详情卡上看到“未救回”标签。

**实施**：分 6 步，可以各自单独提交。

- 第 1 步只加观测（账本新列与诊断脚本），先拿基线数据。
- 第 2、3 步是核心机制，先只对 `long-`、`full-` 生效，作为试用期；`LONG_OUTPUT_ENABLED=false` 可以一并关掉。
- 第 4 步加配置与管理页，把第一层改为全局默认。这一步要改另一个会话正在改的文件，需要协调先后。
- 第 5 步覆盖 Build 通道，第 6 步处理“上游静默”。

### 0.5 上线后怎么看效果

- 第 7.1 节的只读诊断命令：上线前跑一次留作基线；试用期只看每组下面“其中带 long-/full- 的请求”那一行（试用期只有这些请求会被救），全局开启后再看整体；对比“疑似没写完”的比例，以及“抗截断处理”里“结果=partial”（未救回）的占比。
- 管理页运行日志里搜 `抗截断 |` 与 `自动续写 | 第`，看每个被救的请求怎么救的、救回没有。
- 从“已救回”的请求里抽 10–20 个，人工看接缝处是否通顺。

---

## 1. 要你拍板的事（每条附推荐答案）

共 23 条。第 1、2、3、4、5、17、21、23 条直接决定用户看到什么，请重点看；其余是细节，按推荐即可（第 10、14 条是实现细节，列出来只是让你知道）。

1. **采用哪个方案？** 推荐 **分层方案 C**：上游明确表示没写完时自动接着写（第一层）；可选让模型在结尾写一个结束标记，用来发现“看似写完、其实没写完”（第二层）。**不做“把回答包进工具调用”（方案 B），也不提供实验开关**：它能识别的“`STOP` 但没写完”，第二层的结束标记同样能识别；其余各项都不如 C（2.6）；社区宣称的额外好处只有“被外审掐断得少”，这属于躲审核，不在本方案允许的范围内（2.4）。
2. **第一层是否最终对所有文本请求默认开启？** 推荐 **开启**（第 4 步把默认设为 `signal`）。它只在今天已经算失败、或者半截却显示正常的情形下动作。
3. **流式请求救不回时怎么结束？** 推荐 **保留已输出内容，按 `length`（没写完）结束，附 `provider_finish_reason`**（断流类为 `interrupted`，异常结束类为原结束原因）。理由：流已经开始，中转本来就不能重试；按 `length` 结束时客户端能拿到用量，多数客户端会保留文字。代价：酒馆不再弹错误提示（它在流内错误时弹提示，半截文字两种情况都保留）。备选：维持现在的流内错误。
4. **非流式请求救不回时怎么结束？** 推荐 **默认保留内容（200 + 已输出内容 + `length`），提供配置 `ANTI_TRUNCATION_NONSTREAM_FAILURE=error` 恢复现在的 5xx**。判断办法：如果你的 new-api 开了失败重试（重试次数大于 0）并且配了多个渠道，选 `error`，new-api 会换渠道重来（2xx 一律不重试）；否则选默认值，现在的 5xx 只会让用户拿到报错、已生成的内容全丢。试用期（第 4 步之前）固定为保留内容，选 `error` 要等第 4 步才生效。
5. **带工具的请求怎么处理？**（编码助手、开了插件或工具功能的聊天客户端，每个请求都会附带“可调用的函数”）推荐 **默认不接着写**（`ANTI_TRUNCATION_TOOLS=false`），**但中途断了时，仍把已写出的文字交给客户端**，前提是这一轮还没交出工具调用。客户端明确设了“不允许调用工具”（`tool_choice` 为 `none`）的请求，函数不会发往上游，不算带工具。
6. **用了 Google 自带工具的请求怎么处理？**（联网搜索、读取网页、代码执行，包括模型名带 `-online` 的）推荐 **沿用现有规则：已经开始输出后不接着写，也不加结束标记**，只做“还没输出时重新生成”和“断了时保留已写出的内容”。理由：搜索来源和引用位置都按一轮给出，接起来会对不上。
7. **不带 `long-` 的请求写到输出上限（有正文）时，要不要自动续写？** 推荐 **不续写，如实返回 `length`**：这是客户端给的预算，需要更长时用 `long-`。
8. **思考吃光预算时降思考重发：对外用量可能超过客户端的 `max_tokens`，接受吗？** 推荐 **接受，用量如实合并**（第一轮的思考加第二轮的输出）。经 new-api 时下游会按这个用量计费；不救的话用户通常也要自己重来一次。备选：只报第二轮的输出用量。
9. **上游报超时（504），或浏览器页面卡住时，要不要在同一个账号上接着写？** 推荐 **超时不接着写**（现有代码已经判断同一个账号再试多半还是超时），直接把已写出的内容交给客户端，按“没写完”结束；**浏览器页面卡住最多接着写 1 次**。代价：页面卡住后这个账号的 Worker 已被标为不可用，接着写要先等它重建（通常几十秒；出口冷启动暂停时直接按救不回结束），非流式请求一般会被第 11 条的 100 秒预算挡住。
10. **被救的请求最长能持续多久？**（实现细节）推荐 **和普通请求一样，从请求开始算最长 1 小时**（总时长上限），救援不会把这个时间往后延（只有 `long-` 请求按现有规则可以更长）；救援轮到点就把已写出的内容交给客户端，按“没写完”结束。注意：第一轮（还没开始救援的那一轮）期限到期时，要到第 6 步之后才能“保留内容结束”，在那之前照旧报错（流式为流内错误，非流式为 504）。细节见 3.9。
11. **非流式请求的救援时间预算？** 推荐 **请求已用时超过 100 秒就不再发救援轮**，直接按救不回结束。非流式生成期间连接上没有任何字节，前面有 Cloudflare 一类 100 秒读超时的，下游这时已经断开，而 new-api 不把断开传给本服务，再救只会白耗额度。这是代码里的固定值，不做成配置；如果你确认前面没有这类中间层，可以选“不设上限”，那就是对所有非流式请求去掉这条限制（选定后写进代码）。
12. **结束标记（第二层）默认开启吗？** 推荐 **默认关闭**，用 `full-` 前缀按需开启；标记固定为 `[[END]]`，不做成配置。先用第 1 步的“结尾形态”统计看“`STOP` 但没写完”有多常见；这个指标可能偏高（酒馆预设的状态栏、动作描写结尾等），要结合人工抽查再决定是否全局切到 `marker`。
13. **缺标记时要不要发一轮“核对续写”（模型可以只回标记）？** 推荐 **要**，每个请求最多 1 次。
14. **历史里的模型消息要不要补标记？**（实现细节）推荐 **要**，前提是实测思考签名不报错；报错就退回只加系统指令。
15. **每个请求最多救几轮？** 推荐 **3 轮**（可在 0–8 之间配置）。
16. **新前缀叫 `full-`，并像 `long-` 一样列在 `/v1/models` 里？** 推荐 **是**，new-api 的“获取模型列表”可以直接勾选。
17. **请求不在抗截断范围内时（带函数声明且 `ANTI_TRUNCATION_TOOLS=false`、结构化输出、带 Google 内置工具，或 `ANTI_TRUNCATION=off`），如果上游没说原因就停了（`OTHER`、`UNSPECIFIED`）或函数调用格式坏了（`MALFORMED_FUNCTION_CALL` 等），对外的结束原因要不要从“正常写完”（`stop`）改成“没写完”（`length`）？** 推荐 **不改**，维持现状：编码助手一类客户端看到“没写完”会当作失败重试，影响面大。在抗截断范围内的请求，只要出现这类信号、最后又没补完（包括救援轮数用完、额度不足、超时、504 等一轮救援都没发就停下的情形），都按 `length` 结束，并附上真实原因（3.11）。`MALFORMED_RESPONSE` 另见第 23 条。
18. **“正文开始后上游静默”多久算断流？** 推荐 **90 秒**（第 6 步，做成常量）。备选：维持现在的 `REQUEST_TIMEOUT`（默认 5 分钟）。
19. **Build 通道要不要纳入？** 推荐 **纳入**（第 5 步），先补上“回答已完整后断流按完成”的容错。
20. **自带续写功能的模型（模型目录里标了官方续写能力、能力码 91 的，如 gemini-4-argon）加 `long-` 使用时，中途断了要不要接着写？** 推荐 **第一期不做**：断了就把已写出的内容交给客户端，按“没写完”结束（现在是直接报错）；以后看数据再做，要改的地方较多，见 3.6.5。这些模型不加 `long-` 时（包括只加 `full-`）照常享受第一层；`long-` 和 `full-` 一起加时两层都不做。
21. **提交顺序与试用期？** 推荐按第 1→2→3 步做，第 5、6 步可以在第 4 步之前做。第 4 步之前是试用期：第 2、3、5、6 步的新行为都只对 `long-`、`full-` 请求生效，`LONG_OUTPUT_ENABLED=false` 同时关掉 `long-` 与 `full-` 的抗截断。试用期里非流式救不回固定返回已写出的内容（200），第 4 条选 `error` 要等第 4 步才生效。第 4 步（配置，碰避让清单）等另一个会话合入 main 后再做，动之前先在协调 PR 留言。
22. **救援时账号额度用完（429）或登录失效（401），要不要换一个账号接着写？** 推荐 **第一期不做**：在同一个账号上把已写出的内容交给客户端，按“没写完”结束。等诊断数据显示“未救回”里额度类占多数，再单独设计“换号接着写”（改动较大）。
23. **已经输出内容之后以 `MALFORMED_RESPONSE` 结束的，要不要接着写？** 推荐 **第一期不接着写**：AI Studio 页面对它显示“Content blocked”（内容被拦），社区也报告 AI Studio 的输出审核会“整段抹掉并显示 Content blocked”，它很可能是输出侧审核。按“上游给了拦截信号就如实返回”的原则，保留已输出内容，按现在的方式结束（对外显示正常结束，附 `provider_finish_reason=malformed_response`）。第 1 步的诊断会把它单列为“待查:Content blocked”，看它出现在哪些场景再决定。还没输出时的同号重新生成是现状，不在本方案改动范围内。

---

## 2. 成因、现状与方案比较（详细）

### 2.1 成因与上游信号总表

几个说法：

- “交出前”：客户端还没收到任何内容。代码里对应 aistudio/generate.go:848 的 `delivered`，以及 app 层的首事件。
- “交出后”：已经交出了正文、思考或调用。

| # | 成因 | 上游信号（Playground / Build） | 现在：交出前 | 现在：交出后（流式） | 现在：交出后（非流式） | 可救吗 | 本方案 |
|---|---|---|---|---|---|---|---|
| 1 | 写到输出上限，有正文 | finish = `max_tokens`（2） | — | 按 `length` 结束；`long-` 在单轮上限处续写 | 同左 | 可救 | 不带 `long-` 照旧如实 `length`；`long-` 照旧 |
| 2 | 思考吃光预算，正文为空 | `max_tokens`，偶尔 `stop`、`other`、`unspecified`；正文为 0、思考 > 0 | 照常结束：只有思考 | 同左；`long-` 也不续写（continuation.go:752） | 同左 | 可救 | **思考耗尽重发** |
| 3 | 官方长解码一轮写满 | 终止原因 22，带续写 token（只在 `long-` 官网续写编码下出现） | — | `long-` 官网续写 | 同左 | 可救 | 照旧 |
| 4 | 流中途断开 | 没有完成帧、JSON 读到一半 EOF、读流出错、浏览器无回应；Build 为“流结束前没有 finishReason”（build.go:636） | 同账号原样重发，最多 2 次，用完后对外 500；浏览器无回应且请求未到期时换号（runtime.go:8023） | **流内错误**（openai.go:1195-1198） | **HTTP 5xx，内容全部丢弃**（openai.go:206-211） | 可救 | **断点续写**；浏览器无回应最多 1 轮；救不回时保留内容 |
| 5 | 交出后流尾报错 | 流尾 google.rpc 状态：5xx、504、429、401、403、400 | 5xx（504 除外）同账号重发；504、429、401、403 换号；400 直接返回 | 流内错误；429 写冷却 | HTTP 错误，内容丢弃 | 5xx 可救；504 同号多半还是超时；4xx 是账号或请求问题 | 5xx（非 504）断点续写；504 与 4xx 保留内容结束，账号照常冷却或复核 |
| 6 | 完成帧 `stop` 已到，之后流尾又报错 | 先 finish = `stop`，流尾状态码不为 0 | — | 正文已完整，客户端却收到错误（decoder.go:256-258、protocol.md:730） | 内容丢弃 | 不是截断，是误报 | 按正常完成，错误另记（新错误类型，3.4 第 15 行） |
| 7 | 正文开始后上游静默 | 没有字节、没有事件 | — | 每 15 秒一行“事件流停顿”；`REQUEST_TIMEOUT`（默认 5 分钟）后空闲期限到期，504 或流内错误 | 同左 | 可救 | 第 6 步：正文开始后 90 秒没有字节，结束这一轮、断点续写 |
| 8 | 无明确理由的中止 | `other`（5）、`unspecified`（编号 0；本服务读不出的结束原因记成的 `unspecified` 不算，见 3.4） | 不重来，按 `stop` + `provider_finish_reason` 返回空内容 | 半截，对外 `stop` + `provider_finish_reason`；Anthropic `end_turn`，Responses `completed`；账本 state = `blocked` | 同左 | 可救（安全边界允许） | 交出前空的：同号重新生成；交出后：**异常结束续写** |
| 9 | 上游格式异常 | `malformed_response`（19）、`malformed_function_call`（10）、`unexpected_tool_call`（12） | 换随机后缀同号重新生成，最多 2 次（没有随机后缀时不重来，regenerate.go:20-23）；`ABNORMAL_FINISH_ERROR` 可改为 502 | 半截，对外 `stop` + `provider_finish_reason` | 同左 | 可救；`malformed_response` 存疑（AI Studio 页面显示 Content blocked，疑似输出侧审核） | 交出前照旧；交出后有正文时：`malformed_function_call`、`unexpected_tool_call` **异常结束续写**，`malformed_response` 第一期不续写、按现有映射如实结束（第 1 节第 23 条）。注意 `malformed_function_call` 基本只出现在带函数声明的请求里，默认配置下这类请求不续写（只保留内容） |
| 10 | 空回复 | `stop` 但没有任何 parts | 照常 `stop` + 空内容 | — | — | 可救 | 交出前同号重新生成（新原因“空回复”） |
| 11 | `STOP` 但明显没写完 | `stop`，停在半句或代码块没闭合 | 照常 `stop` | 照常 `stop` | 同左 | 可救，但没有可靠信号 | 默认只记录“结尾形态”；结束标记模式下做**标记核对续写** |
| 12 | 内容策略、语言 | `safety`（3）、`recitation`（4）、`language`（6） | 如实返回 | 同左 | 同左 | **不救**（上游给了明确理由） | 不变 |
| 13 | 硬性拦截 | `prohibited_content`（8）、`blocklist`（7）、`spii`（9）、未知的 `provider_N`，以及可续写名单以外的任何未知原因（本服务不认识的名称按小写原名出现，例如 `escalation`、`pup_limited_disabled`、`model_armor`；Build 通道的未知原因都是这样。ESCALATION、PUP_LIMITED_DISABLED 在 Playground 上的编号未证实） | 如实返回 | 同左 | 同左 | **不救** | 不变；救援轮遇到也按它如实结束 |
| 14 | 输入被拦截 | promptFeedback.blockReason | 对外 400 | — | — | **不救** | 不变；救援轮的请求被拦截时，按内容拦截如实结束 |
| 15 | 预填充被拒 | 400 “Requests ending with a model turn are not supported” | 改补用户消息重发，或换号（prefill.go） | — | — | 请求形态问题 | 救援轮沿用同一套记忆与回退 |
| 16 | 中间层超时（nginx、CF、客户端） | 本服务看不到 | 流式有心跳（api/generate.go:356）；非流式生成期间没有任何字节 | — | — | 本服务只能缓解 | 不变；建议下游用流式；非流式救援设时间预算（第 1 节第 11 条） |
| 17 | 函数调用之后上游出错或被拦截 | 已交出完整调用 | — | 按 `stop` 结束，原因挂在 TrailingError 上（trailing.go） | 同左 | 不属于截断 | 不变 |

### 2.2 对外映射（现状，api/generate.go:427-450 与各格式写出函数）

| 内部终态 | OpenAI Chat | Anthropic | Gemini 原生 | Responses |
|---|---|---|---|---|
| stop | `stop`（有调用时 `tool_calls`） | `end_turn` / `tool_use` | `STOP` | `completed` |
| max_tokens | `length` | `max_tokens` | `MAX_TOKENS` | `incomplete` / `max_output_tokens` |
| safety、recitation、blocklist、prohibited_content、spii | `content_filter` | `refusal` | 对应枚举 | `incomplete` / `content_filter` |
| language、other、unspecified、malformed_*、provider_* 等 | `stop` + `provider_finish_reason` | `end_turn` + `provider_finish_reason` | 同名枚举，或 `OTHER` | `completed` + `provider_finish_reason` |

`language` 不在 `finishFiltered` 里（api/generate.go:441-450），对外是 `stop` 加 `provider_finish_reason=language`，不是 `content_filter`。按安全边界它仍属于“上游给了明确理由”，不救。

酒馆前端不读 finishReason（SillyTavern #6161），new-api 多半也只透传，所以第 8、9 行在下游看来就是“正常写完了”。本方案不改这张映射表，只在“按规则该救、最后没补完”时按 `max_tokens` 结束（包括一轮救援都没发就停下的情形，见 3.11），并附 `provider_finish_reason` 说明原因（3.10）。

### 2.3 方案 A：结束标记 + 自动续写

- **机理**：在系统指令末尾要求模型“写完后单独一行输出标记”，网关边转发边删掉；一轮结束时没见到标记，或信号表明中断，就把已输出正文作为模型轮再要一轮。
- **能救**：`STOP` 但没写完（唯一可靠手段）；断流、`OTHER`、`UNSPECIFIED`、空回复；写到上限。
- **救不了**：明确拦截（按边界不救）；模型从头重写（只能检测后放弃）；续写请求本身被输入侧拦截；同账号额度耗尽。
- **代价**：所有请求的提示词都有轻微侵入；模型漏写标记时多一轮，可能画蛇添足；长对话历史里以前的回复都没有标记，模型会照历史漏写；中文语境下可能写成全角括号。gcli2api 的作者已经弃用纯标记版。
- **兼容性**：以函数调用结尾的回复不该有标记；结构化输出要跳过；思考里出现的标记要忽略。

### 2.4 方案 B：工具调用包裹 + 伪流式（你提出的第一种）

- **机理**：注入合成函数（gcli2api 的 `emit_answer(content)`，或原项目 v0.3.15 的 `final(content, more)`），要求正文都写进参数，网关还原成正文，等待期间发心跳。Playground 没有工具选择字段（docs/protocol.md:991，tool_guard.go:13-15），只能靠系统指令要求再核对；Build 可以用 `mode: ANY` + `allowedFunctionNames` 强制（build.go:864）。
- **能救**：`STOP` 但没写完（`more=true` 或参数没闭合）。
- **更糟的情形**：断流时没到达的调用整段丢（trailing.go 注释：上游函数调用 Part 总是整块到达）；写到上限时被切断的调用整段丢（ken050210 在上限 300 时实测，缓冲模式最终正文为空）；长参数更容易 `MALFORMED_FUNCTION_CALL`（Google 维护者在 js-genai #1619 建议大段内容先作为普通文本输出）。
- **质量与代价**：模型在 JSON 字符串里写长文，转义与 Markdown 稳定性没有数据；正文在工具参数和回执里各存一份，占双倍上下文；模型可能绕开包装直接输出正文；与客户端工具冲突（`tool_choice`、工具名、并行调用）；思考签名要改写；与 `long-` 不兼容。
- **实现量**：大，约 1200 行 Go 加 1000 行测试。
- **证据**：所有项目都承认没有对照实验。gcli2api 新版文件头原话是“以此绕过外审截断”，uncut-bridge 原话是“这也是在躲谷歌的审查”，并提示有封号风险。这个收益落在安全边界不允许设计的方向上。

#### 2.4.1 方案 B 的流式体验与超时链路

- Gemini API 不支持流式函数参数（google-genai types.py 的 `stream_function_call_arguments`、`partial_args` 注明 “not supported in Gemini API”）。单调用方案的首字时间等于整段生成时间；分段方案每 300–600 字一段，在 Playground 上能否逐段到达没有实测。
- 经 new-api 时的零字节窗口（api/heartbeat.go:8-13 的注释：new-api 只转发 data 行，收到第一条 data 之前不给它自己的客户端写任何字节）：
  - 扣住响应头最长 50 秒（api/generate.go:37 的 `streamStartHoldMax`），这段时间连接上没有任何字节；
  - OpenAI Chat 与 Gemini SSE 有数据型空块心跳（`STREAM_DATA_HEARTBEAT`，默认开），Anthropic 的 `ping` 事件带 data，都会被 new-api 转发；
  - Responses 提交响应头时已写出 `response.created`，之后静默满 30 秒发一次 `response.in_progress`（responses.go:877-884），零字节窗口最长约 30 秒；
  - Interactions 提交响应头时写出 `interaction.created`，之后的心跳只有 `: ping` 注释（interaction_output.go:332），new-api 会丢掉，整段生成期间中转后面的客户端那一段连接零字节，容易被 nginx（默认 60 秒）或 Cloudflare（100 秒）的读超时掐断。
- 结论：方案 B 在本项目上不能真流式，在 Interactions 上还有断连风险。

### 2.5 方案 C：分层组合（推荐）

- **第一层，信号续写**（最终默认开启）：完全按上游信号判定（3.4），不改请求。第一层能救的，都是现在“报错、丢内容或半截却显示正常”的情形。
- **第二层，结束标记**（可选）：只在请求要求（`full-`）或全局切到 `marker` 时加，专门补第一层识别不了的“`STOP` 但没写完”。
- 两层共用一个续写循环：把现有 `decodeLongRounds` 通用化。
- **能救**：第一层救 2.1 表第 2、4、5（非 504 的 5xx）、6（误报）、7、8、9（`malformed_response` 交出后除外）、10 行；第二层再加第 11 行；`long-` 的第 1、3 行照旧。带函数声明的请求默认只保留内容、不续写（第 1 节第 5 条）。
- **救不了**：明确拦截（第 12–14 行，按边界不救）；模型从头重写（检测到就放弃）；同账号额度或登录失效（体面结束）。
- **流式体验**：第一轮与现在逐字节相同，首字时间不变。只在触发救援时中途停顿几秒（等准入、准备 WAA proof、新一轮首字，再加接缝比对最多扣住 1024 字节），期间照常发心跳。第二层另外在末尾扣住几个字节用来认标记。
- **实现量**：第 1–3 步约 1750 行 Go、3000 行测试；第 4–6 步约 850 行（含 Vue 与文档）加 1200 行测试（逐步明细见 4.2）。

### 2.6 对比总表

| 维度 | A 结束标记 + 续写 | B 工具包裹 + 伪流式 | C 分层（推荐） |
|---|---|---|---|
| 断流、无完成帧 | ✔ 续写 | ✘ 没到达的调用整段丢 | ✔ 断点续写 |
| OTHER / UNSPECIFIED 半截 | ✔ | ？ 无证据 | ✔ |
| MALFORMED_* 半截 | ✔ | ⚠ 本身会增加 MALFORMED_FUNCTION_CALL | ✔（`MALFORMED_RESPONSE` 第一期不续写；带函数声明的请求默认只保留内容） |
| 思考吃光、正文为空 | △ 续写的是空的 | ⚠ 正文为空 | ✔ 降思考重发 |
| 交出前空回复 | ✔ | ✘ | ✔ 重新生成 |
| STOP 但没写完 | ✔（唯一手段） | ✔（`more` 标志），代价大 | 默认只观测；`full-` / `marker` 时 ✔ |
| 写到上限（非 long-） | 可以 | △ 丢最后一段 | 如实 `length`（需要时用 `long-`） |
| 明确拦截 | 必须专门排除 | 社区用它躲审核，不采纳 | 不救，如实返回 |
| 首字时间 | 不变 | 单调用：等于整段生成时间 | 不变 |
| 真流式 | ✔ | ✘ | ✔ |
| 没有截断时的额外代价 | 提示词侵入；漏写标记多一轮 | 全部请求扣住，双倍上下文 | 零 |
| 与客户端工具 | 需要跳过 | 冲突大 | 默认只保留内容、不续写 |
| 证据 | 社区实践，无对照 | 无对照，作者都承认 | 第一层只处理今天已算失败的情形 |

---

## 3. 详细设计

### 3.1 总体结构与数据流

```
客户端 → api 各格式入口（解析 long- / full- 前缀）
  → app trackedService：选号、期限、请求日志、账本；按配置填 AntiTruncation；挂续写进度观察者
    → aistudio.Client.Generate
         ├─ 交出前：同账号重新生成（已有原因 + 新增“空回复”“只有思考”，共用每请求 2 次）
         └─ sendPlayground → 续写循环 decodeRounds（由 decodeLongRounds 通用化）
               每一轮：上游帧
                 → [救援轮与 long- 模拟续写轮：丢掉思考与独立签名，正文去签名]
                 → 结束标记过滤（第二层；正文判定与删除，思考里只删标记字面量）
                 → 接缝处理（第 2 轮起，扣住开头 ≤1024 字节：去重、补空格、从头重写检测）
                 → Generate 的 emit（停止序列、工具核对、隐藏思维链）→ app forwardEvents → api 写出
               轮末：按 3.4 判定表决定下一轮或结束；用量与结束事件只在最后发一次
```

第一轮的正文、思考、调用和现在一样实时转发，只有两处例外：第二层开启时末尾可能是标记的几个字节要扣住；第 2 轮起开头最多 1024 字节要扣住做接缝比对。是否续写只在轮末判定，依据是这一轮的完成帧或错误。

### 3.2 开关与配置

#### 3.2.1 全局配置（第 4 步加，保存后对新请求立即生效）

| 配置 | 取值 | 默认 | 说明 |
|---|---|---|---|
| `ANTI_TRUNCATION` | `off` / `signal` / `marker` | `signal` | `off`：与现在逐字节相同（`long-` 照旧，`full-` 被忽略并记一行说明）。`signal`：第一层。`marker`：第一层，并对所有符合条件的请求加结束标记 |
| `ANTI_TRUNCATION_MAX_ROUNDS` | 0–8 | 3 | 每个请求最多的救援轮数（断点续写、异常结束续写、思考耗尽重发、标记核对）；`long-` 的延长轮与官网续写轮不算 |
| `ANTI_TRUNCATION_TOOLS` | true / false | false | 带函数声明的请求是否也做交出后续写与结束标记。“救不回时保留内容”不受它影响 |
| `ANTI_TRUNCATION_NONSTREAM_FAILURE` | `partial` / `error` | `partial` | 非流式请求救不回时：`partial` 返回 200 + 已输出内容 + `length`；`error` 与现在一样返回 5xx（方便 new-api 换渠道重试） |

- 结束标记固定为 `[[END]]`（代码常量），不做成配置。
- 非流式救援的 100 秒时间预算也是代码常量，不做成配置（第 1 节第 11 条选“不设上限”时改常量后发版）。
- `MAX_ROUNDS=0` 与 `off` 的区别（管理页帮助里写明）：`0` 不发任何救援轮，但仍做交出前的“空回复”“只有思考”重新生成、“救不回时保留内容”、`provider_finish_reason` 与“完成帧后误报按完成”；`off` 与现在逐字节相同。

#### 3.2.2 按请求开启

- `long-`：现有含义不变；`ANTI_TRUNCATION` 不为 `off` 时同时带第一层。
- `full-`（新）：这一请求用第二层，也就是第一层加标记。可以与 `long-` 任意顺序组合，例如 `long-full-gemini-3.8-flash`。
- 解析规则与 `long-` 相同：先按整个名称解析，目录 ID 本身以前缀开头时按目录 ID；解析不到再剥前缀。
- `full-` 与 `long-` 一样只在 Playground 生效（第 5 步之前）：选号时先选 Playground（`PlaygroundFirst`，runtime.go:5884），不拿来做 Build 试探（runtime.go:5993）；经 Interaction 生成的模型清掉标记并写一行说明（同 prepareLongOutput 的现有写法）；没有可用的 Playground 账号、仍落到 Build 时不加标记，写一行 `抗截断 | 不加结束标记：本次经 Build 通道发送`。
- `/v1/models` 为每个文本对话模型多列一个 `full-<模型>`，显示名后加“ · 结束标记”。
- 不提供请求体参数：new-api 可能剥掉未知字段，模型名前缀是穿过中转最可靠的办法。

#### 3.2.3 试用期（第 2、3 步上线后、第 4 步之前）

- 第一层只对 `long-`、`full-` 请求生效，第二层只对 `full-` 生效。
- 救援轮数固定为 3，`TOOLS` 固定为 false，非流式失败固定为 `partial`（与 `long-` 现在第二轮起失败的做法一致），所以第 1 节第 4 条选 `error` 要等第 4 步才生效。
- 第 2 步对 aistudio 解码与重新生成层的改动（完成帧 `stop` 之后流尾报错按完成、交出前“空回复”“只有思考”的重新生成）同样只对开了抗截断的请求生效：由请求的 `AntiTruncation.Mode` 决定（生成服务传给 FrameDecoder 与重新生成判定），普通请求的结果与现在逐字节相同。第 5、6 步的新行为在试用期同样只对 `long-`、`full-` 生效。
- **关闭办法**：`LONG_OUTPUT_ENABLED=false`（现有的热更新开关）在试用期同时关掉 `long-` 与 `full-` 的第一层和第二层，两种前缀都按普通请求处理（prepareLongOutput 现有写法，long_output.go:40-52）。不碰避让清单。
- 第 4 步之后，`LONG_OUTPUT_ENABLED=false` 只关 `long-` 的延长，抗截断由 `ANTI_TRUNCATION` 管。
- `long-` 在能力码 91 的模型上走官网续写，第一期不做断点续写（3.6.5）。这些模型的试用数据从 `full-<模型>` 请求拿（不带 `long-` 时走普通编码，第一层照常）。

### 3.3 适用范围

**对外格式**：OpenAI Chat、OpenAI Responses、Anthropic Messages、Gemini generateContent / streamGenerateContent（SSE 与 JSON 数组），Interactions 入口的非 Omni 模型。机制在生成服务里，五种入口的流式与非流式自动一致。

**模型与通道**：第 2、3 步为能经 Playground GenerateContent 调用的文本对话模型（复用 api/model_alias.go 的 `longOutputModel` 判定），并且只在本次租约经 Playground 发送时生效（Generate 在 Build、Interaction 分叉之前就能看到请求，判断要看实际通道，见 3.5.1）；第 5 步加 Build 通道；不做 Interaction（Omni）、图片、语音、转写、视频。

**按请求形态排除**（自上而下，先命中的一行优先）：

| 请求形态 | 交出后续写 | 结束标记 | 交出前重新生成 | 救不回时保留内容 |
|---|---|---|---|---|
| `tool_choice` 为 required 或指定函数 | ✘（toolGuard 扣住期间 D 为否，交给现有核对与重来；交出调用之后出错按 trailing.go 的 `stop`） | ✘ | ✔（现有） | 不适用 |
| 结构化输出（JSON 模式或 Schema） | ✘（第二轮会从头再出一个 JSON，continuation.go:230-232 的理由） | ✘ | ✔ | ✔ |
| 带 Google 内置工具（含 `-online`） | ✘（沿用 continuation.go:233-235 的现有规则：来源、片段位置与工具结果按单轮给出） | ✘（交出后不续写，缺标记也无从核对；不加标记，按 3.5.1 第 3 条写一行说明） | ✔ | ✔ |
| 带函数声明（实际发往上游的，`tool_choice=none` 不算），`TOOLS=false` | ✘ | ✘ | ✔ | ✔（本轮还没交出调用时；交出调用后按 trailing.go） |
| 带函数声明，`TOOLS=true` | ✔（正文半截时续写，续写轮里的调用照常交出） | ✔ | ✔ | ✔ |
| `long-` 且能力码 91（官网续写计划） | ✘（第一期；3.6.5） | ✘（第一期不加，写一行说明） | ✔ | ✔ |
| 停止序列 | ✔（停止序列在合并后的流上匹配） | ✔ | ✔ | ✔ |

### 3.4 截断判定规则

每一轮的几个量：

- D：Generate 已向下游交出过事件（generate.go:848 的 `delivered`）。停止序列暂存的正文、toolGuard 扣住的事件、隐藏思维链下不带签名的思考不算；隐藏思维链下带签名的思考会以独立签名事件交出（generate.go:870-875），算 D=是。
- V：本轮放行的可见正文（已去标记、已去重）。“有进展”指 V 去掉空白后不为空。
- S：各轮累计的可见正文。
- T：本轮有函数调用、代码执行、媒体或搜索来源。
- R：本轮有思考（交出或隐藏都算）。救援轮的 R 在丢弃思考事件之前统计（现有代码在救援轮里先丢掉思考再统计，continuation.go:661-665 在 :616 的 observe 之前返回，要改）。
- P：续写计划类型：普通请求、`long-` 模拟续写、`long-` 官网续写。

**可续写名单（白名单）**：只有第 3、5、6、7 行列出的结束原因与第 10、11、13 行的中断会触发重发、重新生成或续写；其余一切结束原因，包括本服务不认识的名称，都按第 16 行如实结束。表按名单写，不按黑名单写。

**`unspecified` 的口径**：第 3、5、7 行的 `unspecified` 只认上游真实给出的 0 号或名称 `UNSPECIFIED`。结束原因读不出（对象、数组、不像枚举名的字符串）、流结束时由 flushPendingFinish 补成的 `unspecified`（event.go:249-261、:336 的 `finishUnreadable`）原因不明，可能就是一个本服务没读懂的拦截原因：按第 16 行处理，不续写、不重来，保留内容如实结束，并写一行“结束原因读不出，不续写”。实现上给结束事件加一个标志（`Event.FinishUnreadable`，FrameDecoder 记下后交给判定），与真正的 0 号区分。

| # | 本轮结果 | 条件 | 动作 | 触发码（账本 recovery） |
|---|---|---|---|---|
| 1 | 完成帧 `stop` | 有 S 或 T；第二层对本请求关闭（含 3.3 表里标 ✘ 的请求形态）、标记在结尾、本轮有 T（以函数调用结尾不要求标记），或本请求已核对过（核对后仍缺标记，按 `stop` 结束并记一行） | 结束（`stop`） | — |
| 2 | 完成帧 `stop` | 第二层开启，S>0，缺标记，没有 T，请求不带 Google 内置工具，本请求还没核对过，P 不是官网续写 | **标记核对轮**（3.5.3） | `marker` |
| 3 | `max_tokens` / `stop` / `other` / `unspecified` | S=0，没有 T，R>0，D=是（思考已交出），P 不是官网续写 | **思考耗尽重发**（在续写循环里）：不带模型轮、不加提示，思考降到最低；每请求 1 次，占救援轮数；**不受剩余额度护栏限制**（见下） | `thought_only` |
| 4 | 同上 | S=0，没有 T，R>0，D=否（隐藏思维链下不带签名的思考被丢掉，或思考还在扣住） | 交给 Generate 的重新生成路径，新原因“只有思考”，思考降到最低（请求已改变，不要求随机后缀）；首事件计时按重新生成的规则重新起算；共用每请求 2 次 | （重新生成） |
| 5 | `stop` / `other` / `unspecified` | S=0，没有 T，R=0，D=否 | 交给 Generate 同号重新生成，新原因“空回复”；与现有规则一样需要随机后缀，没有随机后缀的请求（客户端指定 seed、温度为 0、最后一轮是工具结果、`REPEAT_PROMPT_NONCE` 关闭）不重新生成，按上游结果结束并写一行说明；共用 2 次 | （重新生成） |
| 6 | `malformed_*` / `unexpected_tool_call` | D=否 | 现有：换后缀同号重新生成 | （重新生成） |
| 7 | `other` / `unspecified` / `malformed_function_call` / `unexpected_tool_call` | S>0，没有 T，P 不是官网续写，本请求还没做过异常结束续写（`malformed_function_call` / `unexpected_tool_call` 在 S=0、D=是即只交出了思考时不发救援轮，按 3.11 体面结束：`length` 加 `provider_finish_reason`=原结束原因） | **异常结束续写**（每请求最多 1 轮，见护栏“同因重复”） | `other` / `unspecified` / `malformed` |
| 7a | `malformed_response` | D=是 | **第一期不续写**：保留内容，按现有映射如实结束（OpenAI `stop`、Anthropic `end_turn`、Responses `completed`，均附 `provider_finish_reason=malformed_response`；Gemini 为 `MALFORMED_RESPONSE`），写一行“交出后以 malformed_response 结束，第一期不续写”（第 1 节第 23 条） | —（发生在救援轮时结果 `blocked`） |
| 8 | `max_tokens` / 22 | `long-`，满足现有延长条件 | 现有的模拟续写或官网续写（不占救援轮数） | `extend` |
| 9 | `max_tokens` | 不带 `long-`，S>0 | 如实 `length` | — |
| 10 | 流中断：没有完成帧、JSON 中途 EOF、非 EOF 读流错误、流尾 5xx（504 除外） | D=是，没有 T，P 不是官网续写 | **断点续写**。S=0（只交出了思考）时按原思考配置重发 1 次（断流不是预算问题，不降思考） | `interrupted` |
| 11 | 浏览器无回应（带 DeadlineExceeded、请求本身未到期的 ProtocolEvidenceError） | D=是，没有 T，P 不是官网续写 | 断点续写，**每请求最多 1 轮**；再次无回应时体面结束。这时这个 Worker 已被标记不可用（camoufoxnative/protected.go:499-500，状态报 WorkerFailed），救援轮在同一租约内发送前要等浏览器重建（冷启动通常几十秒；出口冷启动暂停时按发送失败体面结束），实现前先用测试确认走哪条路；非流式一般会被 100 秒预算挡住 | `stall` |
| 12 | 流尾 504（DEADLINE_EXCEEDED） | D=是 | **体面结束**（不续写：regenerate.go:221-225 已判断同号多半还是超时） | `timeout`，结果 `partial` |
| 13 | 本服务首事件后空闲期限到期；第 6 步起另含“正文开始后上游静默 90 秒” | D=是，没有 T，没有 Google 内置工具；第 2–5 步只对第 2 轮起（救援轮、`long-` 延长轮）有效。第 1 轮要等第 6 步把结束函数登记扩展到第一轮，在那之前第 1 轮到期照旧结束整个请求（流式为流内错误，非流式为 504） | 结束这一轮，断点续写 | `idle` |
| 14 | 总时长上限、绝对总时长上限到期；流尾 4xx；准入被拒；续写输入超过账号上限 | D=是；期限类只对第 2 轮起有效（第 1 轮同第 13 行，第 6 步起才体面结束） | **体面结束**：保留内容；账号状态照流内错误处理（429 冷却，401 复核） | `deadline` / `4xx`，结果 `partial` |
| 15 | 完成帧 `stop` 之后流尾报错 | — | 按正常完成。新错误类型“回答已完整后流尾报错”（不复用 TrailingError 的函数调用文案，见 3.12）；账号状态经 settleStreamError 照常处理；不续写 | — |
| 16 | 可续写名单以外的一切结束原因：`safety` / `recitation` / `language` / `blocklist` / `prohibited_content` / `spii` / `image_*` / `too_many_tool_calls` / `missing_thought_signature` / `provider_N`；解码器保留的未知名称（Playground 不在表里的枚举名、Build 通道的未知名称，都按小写原名出现，例如 `escalation`、`pup_limited_disabled`、`model_armor`）；读不出、被补成 `unspecified` 的结束原因 | 任何时候 | 照现在结束，不续写、不重来，也**不走 3.11 的“救不回按 length”**，最终结束原因就是它（对外按 2.2 的映射）。发生在救援轮时，已输出内容保留 | 结果 `blocked` |
| 17 | promptFeedback 拦截 | — | 第一轮：照旧 400。救援轮：保留已输出内容，按内容拦截结束。拦截原因为 safety、blocklist、prohibited_content 等时用同名结束原因；为 other、unspecified 时也必须映射为 `content_filter` / `refusal` / `incomplete(content_filter)`，不能落到 `stop`（finishFiltered 不认这两个，api/generate.go:441-449；实现上可让内部结束原因带上“输入被拦截”的标记，例如 `prompt_other`，并让 finishFiltered 认它）。终止原因写进账本，与 trailing.go 处理“交出调用后被拦截”的做法一致 | 结果 `blocked` |
| 18 | 本轮出现 T | — | 不再续写（现有规则）；交出调用后出错按 `stop`（trailing.go） | — |
| 19 | 命中停止序列 | — | `stop_sequence` 结束 | — |
| 20 | 客户端断开或取消 | — | 立即停止，不发下一轮 | — |
| 21 | 第 10、11、13 行的断流，而断流前最后一个带正文的帧缺少本轮前面正文帧都有的字段（用量 frame[2]、生成标记 frame[4] 或 content 的角色；本轮至少有两个正文帧才比较；口径与 3.14 的“最后一帧形态摘要”相同） | D=是 | **不续写**，保留已输出内容体面结束（同 3.11）。第 1 步观测证实这是策略提示帧之后，改为按 `content_filter` 如实结束。本行从第 2 步起生效，不等证实 | `policy_frame`，结果 `partial`（证实后为 `blocked`） |
| 22 | P 为官网续写，第 7、10、11、13 行的情形 | D=是 | 第一期不续写，体面结束 | 结果 `partial` |

**可续写的错误**：新增 `continuableRoundError(err)`。

- 算：StreamInterrupted（errMissingFinishFrame、io.ErrUnexpectedEOF、EOF）；非 EOF 的读流错误；RPCError ≥ 500 且不是 504；浏览器无回应（每请求最多 1 轮）；ContinuationInterruptedError 且原因是首事件后空闲期限或第 6 步的上游静默。
- 不算：504；总时长、绝对总时长到期的 ContinuationInterruptedError；确定性的格式不符（字段类型变了、函数调用缺名、JSON 语法错误）；4xx；PromptFeedbackError；ToolContractError；PrefillRetryError（另有回退）；停止序列；ctx 已结束。
- 区分阶段要靠带类型的错误，不比对文字：现在生成服务传给 `Interrupt` 的原因全是无类型的文字（runtime.go:8331、generate_context.go:442 与 :457、long_output.go:120），扣住期间到期的分支（generate_context.go:442 的 `cause.head()`）可能是空闲到期，也可能是总时长到期。第 2 步在 aistudio 包新增 `RoundDeadlineError{Stage}`（Stage 取 idle、total、ceiling、quiet），生成服务在这四处按阶段传入；`continuableRoundError` 用 `errors.As` 读 Stage，只有 idle 与第 6 步的 quiet 可续写。

**护栏**（任何一条触发都停止救援，按 3.11 结束）：

- 救援轮数达到 `ANTI_TRUNCATION_MAX_ROUNDS`。
- 无进展：救援轮的 V 去掉空白后为空、且没有 T。唯一例外是标记核对轮只回了标记，那算核对通过、按 `stop` 结束。
- 同因重复：异常结束续写每请求最多 1 轮；救援轮再次以 `other` / `unspecified` / `malformed_function_call` / `unexpected_tool_call` 结束就停止救援，按 3.11 结束（附原结束原因作为 `provider_finish_reason`）。无进展护栏只拦“救援轮没有新正文”，拦不住“每轮写一点又被同一机制掐断”，这一条补上；断流前最后一帧形态异常的由第 21 行直接拦下。
- 从头重写：3.7 规则 4。
- 剩余输出额度不足 1024 token（本请求总上限减去已输出）。**思考耗尽重发（第 3 行）不受这一条限制**。
- 剩余总时长不到一个首事件后空闲期限（3.9）。
- 非流式请求自开始已超过 100 秒（第 1 节第 11 条）。
- 过载：本轮以模型过载结束（`aistudio.ModelOverloadFailure`：流尾码 14 或 503 high demand），且挂了过载策略、`AllowSameAccountResend()` 为假（收紧、刹车或试探中）：不发救援轮，体面结束（与 3.9、3.15 一致；其他原因的中断不看这个策略，与现有重新生成的用法相同，generate.go:977-979）。注意这个函数在响应头已提前写出（`StreamStartHold.Committed`）或排查、指定账号时恒为真（overload_run.go:310-316），过载功能关闭时策略不挂（runtime.go:6547-6551）：这类请求过载时仍会同号救援；需要更严时给策略加一个不看 Committed 的方法。

**每个请求的总上限**（与 `long-` 一致，正文与思考都计入；continuation.go:551）：

- 不带 `long-` 时，等于第一轮实际发送的输出上限：客户端的值套用 `MIN_OUTPUT_TOKENS` 下限之后的结果；客户端没给时取模型单轮上限。
- 救援轮的上限为 min(单轮上限, 总上限 − 已输出)。
- **思考耗尽重发的例外**：这一轮的输出上限等于第一轮实际发送的上限；重发后总上限改为“已输出 + 第一轮上限”，相当于作废第一轮的配额。合并后的对外用量可能超过客户端的 `max_tokens`（第 1 节第 8 条）。

**结束原因到下一步的报告**：不带 `long-` 的请求只在决定发下一轮（Next 为真）或已经是第 2 轮起时报告“这一轮结束”，普通请求的时间线不会每次多一行“自动续写 | 第 1 轮结束 … 下一步=结束”。

### 3.5 结束标记（第二层）

#### 3.5.1 注入

在 Generate 里 `applyPrefillMemory` 之后、`playgroundWireRequest` 之前做（aistudio/generate.go:717 附近）。这样重新生成、改补用户消息、救援轮都带着同样的注入，`reportSentInput` 也按注入后的内容校准。

**只在经 Playground 发送时注入**：这个位置在 Interaction 与 Build 两条路径分叉之前（generate.go:722 的 `if interaction`、:756 的 `if build`），而删标记的 markerFilter 只挂在 Playground 的续写循环里。所以注入条件必须带上 `!build && !interaction`；经 Build 或 Interaction 发送时不加标记，写一行 `抗截断 | 不加结束标记：本次经 Build 通道发送`（第 5 步之前）或 `抗截断 | 不加结束标记：模型经 Interaction 通道生成`。否则 `full-` 请求一旦落到 Build（Playground 冷却、没有可用的 Playground 账号），模型会按指令输出 `[[END]]`，网关又不删，用户直接看到。第 5 步给 Build 挂续写计划时，若第 3 步已合入，把注入条件放宽为 `!interaction`，Build 同样挂 markerFilter 与标记核对轮（两者必须同时上线）。

1. **系统指令**：末尾另起一段追加以下原文（没有系统指令时新建）：

```
Completion marker: when your entire reply is finished, end it with [[END]] on its own line as the very last text. Write it exactly once and only after the whole reply is complete — never in your thinking, inside code, or in the middle of the reply. It is removed automatically and the user never sees it.
结束标记：整条回复全部写完后，在最后单独一行写 [[END]]，作为回复的最后一段文字；只写一次，只在整条回复写完之后写，不要写在思考里、代码块里或回复中间。它会被自动删除，用户看不到。
```

   中英双语的理由与原项目 REPLY_TOOL 相同：长篇中文角色扮演预设会把单独的英文规则“淹没”。

2. **历史补标记**（实现细节，第 1 节第 14 条）：对历史里每一条以文字结尾的模型消息（最后一个 part 是正文，不是函数调用，也不是思考），在末尾追加一个新的正文 part `"\n[[END]]"`。不改原来的 part，不动思考签名。历史以模型消息结尾（客户端预填充或“继续”）时，最后这一条不补。这条要实测思考签名兼容性，有问题就退回只加系统指令。

3. **跳过**：3.3 表里标 ✘ 的请求形态（含带 Google 内置工具的请求），以及经 Build、Interaction 发送的请求，写一行说明（只在请求了 `full-` 或全局为 `marker` 时写，避免刷屏）。

#### 3.5.2 识别与删除（markerFilter，每一轮一个）

**识别形状**（状态机，不分大小写）：

- 两个 `[` 或 `［`，可选空格，`END`，可选空格，两个 `]` 或 `］`；
- Markdown 转义写法 `\[\[END\]\]`；
- 外面可以包一层 `**`、`__` 或反引号；后面可以跟一个 `.` 或 `。`。

**只在结尾删除**：

- 标记（连同包裹符号与句点）独占一行，而且之后到本轮结束只剩空白时，才算“标记在结尾”，整段删掉，连同它前面紧挨着的空白。
- 例外：结尾是“栅栏内只有标记”的代码块（```` ``` ```` 换行 `[[END]]` 换行 ```` ``` ````），或者标记是最后一个代码块的最后一行、后面只有闭合栅栏与空白：按结尾处理，删掉标记那一行（前者连同空栅栏一起删）。
- 出现在正文中间（之后又有非空白内容）：**原样放行，不删**，写一行“正文中间出现结束标记，原样保留”。这样不会误删 wiki 链接 `[[End]]`、讨论这个功能本身的文字、模板或代码里的同样字面。
- 过滤器跟踪 ```` ``` ```` 与 `~~~` 栅栏的开闭；栅栏内的标记除上面的例外外一律不算结尾。

**流式处理**：可能是标记开头的字节（含包裹符号）连同之后的空白一起扣住；来了非空白内容就原样放行，本轮结束时仍满足“结尾”条件就删掉。扣住的只是几个字节。

**例子**：正文分块到达 `好的。\n**[`、`[EN`、`D]]**`、`\n`，客户端只收到 `好的。`，本轮记为标记在结尾。把这四块在每一个字节位置切开，结果都应相同（测试覆盖）。

**思考**：思考事件用同一个识别器，只删标记字面量、不做判定（模型在思考里复述标记规则时，用户不会看到标记本身）。“结束标记”“completion marker”这类复述规则的文字删不掉，按风险记录（第 6 节）。

**停止序列**：标记过滤在 Generate 的停止序列匹配之前，停止序列看到的是干净文本；命中停止序列按 `stop_sequence` 结束，不要求标记。

**用量与指纹**：标记本身的几个 token 计入输出用量；回复指纹（reply_hash）与重复回复检测按删掉标记后的正文算。

#### 3.5.3 标记核对轮

- **触发**：判定表第 2 行，每请求最多 1 次，占救援轮数。
- **构造**：一律用“补用户消息”方式（原生预填充下模型会直接往下写）。提示原文见 3.6.3。
- **结果**：
  - 只回了标记（去掉后没有正文）：核对通过，按 `stop` 结束，不追加任何内容，结果记 `recovered`。
  - 回了正文：经接缝处理后接上，标记照样删掉。这一轮以标记结尾就算完成；又缺标记就按 `stop` 结束，不再核对，请求日志记“核对后仍缺标记”。
  - 这一轮被中断或异常结束：按判定表继续处理。

#### 3.5.4 与其他功能

- `long-` 模拟续写：标记只在最后一轮的结尾检查。`long-` 官网续写：第一期不加标记。
- 隐藏思维链（`-nothinking`）：不影响，标记只认正文。

### 3.6 续写请求构造（逐字）

#### 3.6.1 断点续写、异常结束续写、标记核对（第 2、7、10、11、13 行）

```
systemInstruction: 原系统指令（第二层开启时，末尾带 3.5.1 的标记规则）
contents:
  …客户端原来的历史（第二层开启时，历史里的模型消息已补标记）
  model: <各轮已输出的可见正文：已删标记、已去重、不含思考>   ← 历史原本以 model 结尾时并入那一条（现有 simulatedRound 的做法）
  user:  <续写提示>                                          ← 原生预填充方式时没有这一条
generationConfig: 与原请求相同，除了：
  maxOutputTokens = min(单轮上限, 总上限 − 已输出)
  思考强度降到最低，只降不升（现有 lowerContinuationThinking）
  停止序列照旧在本地匹配，不发上游
随机后缀（REPEAT_PROMPT_NONCE）：沿用第一轮实际发送时的那一个
其余字段（safetySettings、tools、toolConfig 等）：与原请求逐字节相同；救援轮不改安全阈值
```

- 断点续写与异常结束续写：模型在 `NativePrefillModel` 名单内、近 1 小时没被拒过，就原样以 model 轮结尾（原生预填充，模型会自然补出前导空格）；被拒（400）时在这一轮内改为补用户消息，并记 1 小时。
- 标记核对一律补用户消息。

#### 3.6.2 续写提示原文

放进代码常量 `ContinuationPrompt`，取代 `long-` 模拟续写现在用的 `PrefillContinuationPrompt`。客户端预填充的补用户消息仍用原来那句，普通请求的字节不变。

```
Your previous message was cut off before it was finished. Continue it from the exact point where it stops: output only the text that comes next. Do not repeat, summarize, rewrite or restart anything already written, and do not add any preamble, acknowledgement, heading, label, speaker name or quotation marks. If it stops in the middle of a word, begin by writing that whole word again; if it stops in the middle of a sentence, list, table, code block or markup tag, complete that first. Keep the same language, point of view, tone and formatting.
```

中文意思：你上一条消息还没写完就被截断了。请从它停下的确切位置接着写，只输出接下来的文字。不要重复、总结、改写或从头重写已经写过的内容，也不要加任何开场白、确认语、标题、标签、说话人名字或引号。如果停在一个词的中间，先把这个词完整地重写一遍；如果停在句子、列表、表格、代码块或标记标签的中间，先把它补完。保持同样的语言、视角、语气和格式。

- “词中断开时把整个词重写一遍”是为了让接缝规则 3 确定地去掉重复的词头，并让 3.7 的“补空格”规则成立：新一轮以字母开头、又不是重写的那个词，就说明上一轮停在完整的词后面。
- 第二层开启时，后面接一句：`When the whole reply is finished, end it with [[END]] on its own line.`（中文意思：整条回复写完后，单独一行写 [[END]]。）
- 措辞综合了 ken050210 的续写指令（只输出新增文本、先补完断开的句子或标记、保持语言视角格式、不加前言或说话人前缀）与 gcli2api 的“不要重复、直接继续”。提示用英文，是因为现有提示都是英文；“Keep the same language” 防止模型改用英文回复。中文长篇角色扮演下的效果要实测。

#### 3.6.3 标记核对提示原文（`MarkerCheckPrompt`）

```
Your previous message ended without the completion marker [[END]]. If that message was already complete, reply with only [[END]] and nothing else. Otherwise continue it from the exact point where it stops: output only the text that comes next, without repeating, summarizing or restarting anything, without any preamble, and in the same language and formatting; end with [[END]] on its own line when the whole reply is finished.
```

中文意思：你上一条消息结尾没有结束标记 [[END]]。如果那条消息其实已经写完，只回复 [[END]]，别的什么都不写。否则从它停下的确切位置接着写：只输出接下来的文字，不重复、不总结、不从头写，不加开场白，保持同样的语言和格式；整条回复写完后，单独一行写 [[END]]。

#### 3.6.4 思考耗尽重发（第 3、4 行）

```
contents: 客户端原来的历史（第二层开启时已补标记），不加模型轮，不加提示
generationConfig: 与原请求相同，除了思考强度降到最低；maxOutputTokens = 第一轮实际发送的上限
其余字段（systemInstruction、safetySettings、tools、toolConfig 等）：与原请求逐字节相同；不改安全阈值
```

- 第一轮的思考已交出时（第 3 行），客户端看到的是“第一轮的思考 + 第二轮的正文”，第二轮的思考不输出。
- 第一轮的思考没交出时（第 4 行），走 Generate 的重新生成：前一次的事件丢弃，首事件计时与 StreamStartHold 按重新生成的现有规则处理。
- 第 10 行“断流且只交出了思考”的重发用原思考配置，不降。

#### 3.6.5 `long-` 延长轮与官网续写轮

- `long-` 模拟续写的延长轮：与现在相同（continuation.go:313-332 的 `simulatedRound`），提示换成 `ContinuationPrompt`。
- 官网续写轮本来就不带提示，不变。
- **官网续写计划（能力码 91）第一期不做交出后救援**。原因：官网计划下 `decodeLongRounds` 不累计正文（只在 `!plan.official` 时写 text，continuation.go:620）；续写 token 只在完成帧里给出，中途断流或以 `other`、`malformed` 结束时没有 token，官网续写接不下去；要救只能把这一轮改成模拟编码（去掉 field 46、恢复 field 11，加模型轮和提示），同时改用量合并（官网计划的输入取新一轮，continuation.go:371）、补上正文累计与接缝处理，并另行排除官网计划原本允许的结构化输出与 Google 内置工具。第一期只做“救不回时保留内容按 `length` 结束”（第一轮失败也体面结束，不再报错），以后按数据决定是否做这套改造。

### 3.7 拼接与接缝处理

第一轮原样输出。第 2 轮起扣住开头最多 1024 字节（现有 `seamWindow`），凑够或本轮结束时按下面的顺序处理。比对前先剥掉新一轮开头的空白；某条规则命中时，剥掉的空白与被去掉的部分一起丢弃；没有规则命中时，新一轮按原样放行（开头的空白保留）。规则 3、5 看的是剥空白之前的开头。

1. **末尾重叠**（现有 `seamOverlap`）：新一轮开头与已输出正文末尾相同、且至少 20 字节，去掉重叠部分。
2. **重写半句**（新）：已输出正文最后一个句末符号之后的残句 F（句末符号指 `。！？!?…`、ASCII 句点加空白、或换行，后面可以跟右引号或右括号），F 为 4–200 个字符，新一轮以 F 开头时去掉 F。用来处理“他慢慢地走向”被重写成“他慢慢地走向门口”：中文 6 个字只有 18 字节，规则 1 认不出。
3. **词中断开**（新，只针对拉丁字母，只在补用户消息方式下）：已输出正文以 3 个及以上字母结尾、末尾不是空白，新一轮开头没有空白、直接以这串字母开头且后面紧跟字母时，去掉这串字母。新一轮开头有空白（模型在写新词）或原生预填充方式下（模型接着词尾写，`underst` + `anding`）不适用。处理 `underst` + `understanding`，不会把 `went to the` + ` theater` 拼成 `went to theater`。
4. **从头重写检测**（新）：新一轮开头（去掉空白后）至少 min(64, 已输出长度) 字节、且不少于 20 字节，与**本条回复的开头**相同，判为从头重写：丢弃这一轮已扣住的内容，停止救援，按 3.11 结束，请求日志记“续写轮从头重写，已放弃”。只比对回复开头，不再查“任意位置出现”，避免表格分隔行、代码、状态栏模板、叠句等正常重复被误判。
5. **补空格**（新，只在补用户消息方式下）：规则 1–3 都没命中，已输出正文以 ASCII 字母结尾，新一轮以 ASCII 字母开头且开头没有空白，已输出正文不在未闭合的代码栅栏内：在两者之间补一个空格。处理“…went to the” + “store …” 拼成 `thestore`。已知残余风险：模型没有照提示重写整词、而是直接续写词尾（`underst` + `anding`）时会多出一个空格；按日志计数观测。原生预填充方式下不补（模型自然带前导空格）。

其他：

- 搜索来源里的片段位置，按现有 `shiftGrounding` 换算（只有不带 Google 内置工具时偶尔出现）。
- 每次处理写一行请求日志：规则名与去掉或补上的字节数，不记内容（3.12）。
- 前言检测（只观测，不删）：续写轮开头第一行不超过 40 个字、以冒号或换行结尾，并且匹配常见致意词（好的、当然、继续、接着、以下、Sure、Okay、Continuing 等）时，写一行“续写轮开头疑似前言”，账本 recovery 加标志 `preamble`。数据证明误判率低以后，再考虑自动删除。
- 不用模糊匹配：模糊去重有误删正文的风险，宁可偶尔留下几个字的重复。

### 3.8 思考内容与工具调用

**思考**：

- 第一轮照常。
- 救援轮的思考正文与独立签名不输出，正文去签名，强度降到最低（与现有 `long-` 相同，continuation.go:661-670）。
- 续写历史里只放可见正文，不放思考（gcli2api 两版都把思考当正文放回历史，这是缺陷，不照搬）。
- 救援轮的 model 轮是纯文本、不带签名，与已在生产运行的 `long-` 模拟续写相同；历史补的标记是新 part，也不带签名。

**工具**：

- 本轮出现函数调用、代码执行、媒体或搜索来源之后，不再续写（现有规则）。
- 已交出函数调用后出错，按 `stop` 结束（trailing.go，不变）。
- 带函数声明的请求默认不续写（`ANTI_TRUNCATION_TOOLS=false`），但本轮还没交出调用时，“救不回时保留内容”照做。受影响的不只是编码智能体：Cherry Studio、LobeChat 开了 MCP，或酒馆打开函数调用之后，每个请求都带函数声明。第 1 步账本的 `req_flags` 列用来统计这部分请求的占比与疑似截断数，再决定 `TOOLS` 的默认值。
- 判定口径是实际发往上游的函数声明：`tool_choice=none` 时函数不发往上游（docs/protocol.md:991），不算带函数声明。
- `tool_choice` 为 required 或指定函数时一律不做交出后续写。

### 3.9 期限、轮数、准入、账号与过载

**租约与准入**：同一个租约，不换号、不重新排队。每一轮都是新的 GenerateContent：取新的 WAA proof，计入账号每分钟窗口与出口令牌桶，发送前经 `waitNextRound` 预占名额并等准入（与重新生成共用 resend_admission.go）。

**期限**：

- 不带 `long-` 的请求，救援轮**不重新计算总时长上限**：整个请求仍以第一轮开始时算出的总时长上限（`generateMaxDuration`，默认 1 小时，generate_context.go:41）为准；剩余时间不到一个首事件后空闲期限时不发救援轮。
- 只有救援的请求**不标记租约为 long-**：`ReserveContinuation` 现在会调用 `markLongOutputLocked`（resend_admission.go:205-225），把该账号的排空超时与后台关闭失败 Worker 的等待上限拉到 6 小时加 1 分钟（worker_drain.go:337-343）。救援轮改为不做这个标记（给 `ReserveContinuation` 加参数，或改用 `reserveResendLocked`），排空超时保持 `generateMaxDuration`。
- `long-` 请求照现有规则：延长轮每轮重算总时长，绝对上限为 6 倍（generate_context.go:53）。`long-` 请求的救援轮也沿用 `long-` 的规则。
- 可续写的期限到期只有首事件后空闲期限（和第 6 步的上游静默）；总时长、绝对总时长到期直接体面结束。两者都靠 3.4 的 `RoundDeadlineError` 区分。第 2–5 步只对第 2 轮起有效：第一轮没有登记结束函数，到期时照旧结束整个请求（generate_context.go:450-463、:611-628；continuation.go:702 在 round 为 0 时原样返回错误）。
- 轮与轮之间等准入的时间不算空闲。
- 第 6 步把“登记这一轮的结束函数”扩展到第一轮（现在只有第二轮起才登记：generate_context.go:586 的 `beginLongRound`，由 long_output.go:117 在决定发下一轮时调用；aistudio 也只在第二轮起才建这一轮的上下文与 `Interrupt`，continuation.go:531、:771-774，第 6 步要一并改）：首事件后空闲期限到期或正文开始后上游静默 90 秒，都只结束第一轮，然后断点续写；第一轮总时长到期时同样只结束这一轮，然后体面结束（保留内容）。

**过载**：某一轮以模型过载中断（`aistudio.ModelOverloadFailure`：流尾码 14 或 503 high demand），且挂了过载策略、`AllowSameAccountResend()` 为假（收紧、刹车或试探中）时，不续写，直接体面结束；其他原因的中断不看这个策略（与 3.4 护栏一致，注意那里写的恒为真的例外）。模型级刹车只拦新请求，不打断进行中的请求。

**额度与登录**：救援轮遇 429 写冷却（不升档）、体面结束；遇 401 经复核标记登录失效（现有 `continuationFailureState`）。第一期不换号续写。

**计数**：三种次数各算各的。重新生成每请求 2 次（只在交出前）；救援轮默认 3；`long-` 延长轮 64。

### 3.10 对外输出

| 格式 | 流式 | 非流式 |
|---|---|---|
| OpenAI Chat | 续写正文继续作为同一个 choice 的 `delta.content`；`finish_reason` 只在最后一块；`[DONE]` 只在真正结束时发 | 一个 `message.content`，合并后的全文 |
| Anthropic | 续写正文接在当前 text content block（`text_delta`），不新开 message；救援轮思考不输出，不会新出 thinking block | 一个 message |
| Gemini 原生 | 继续输出带正文的候选块，最后一块带 `finishReason` 与合并用量；SSE 与 JSON 数组都一样 | 一个响应 |
| Responses | 续写正文作为同一个 output_text item 的 delta | 一个 response |
| Interactions（非 Omni） | 同一条输出流 | 同左 |

**结束原因**：

| 情形 | 内部终态 | OpenAI | Anthropic | Gemini | Responses | Interactions |
|---|---|---|---|---|---|---|
| 救回 | 最后一轮的原因，通常是 `stop` | `stop` | `end_turn` | `STOP` | `completed` | `completed` |
| 救不回（流式；非流式为 `partial` 时） | `max_tokens`（带 ContinuationErr） | `length` + `provider_finish_reason` | `max_tokens` + `provider_finish_reason` | `MAX_TOKENS` + finishMessage | `incomplete/max_output_tokens` + `provider_finish_reason` | `incomplete`（现有 `interactionStatus` 对 length 的映射，不另加字段） |
| 救不回（非流式为 `error` 时） | 错误 | HTTP 5xx（与现在相同） | 同左 | 同左 | 同左 | 同左 |
| 救援轮以判定表第 7a、16、17 行的原因结束 | 该原因 | 按 2.2 现有映射：内容拦截类为 `content_filter`；`language`、`provider_N`、`malformed_response`、未知名称等为 `stop` + `provider_finish_reason`（第 17 行的输入拦截一律按内容拦截类） | 同理：`refusal`，或 `end_turn` + `provider_finish_reason` | 对应枚举（不认识的为 `OTHER`） | `incomplete/content_filter`，或 `completed` + `provider_finish_reason` | 内容拦截类为 `incomplete`，其余为 `completed` |

**`provider_finish_reason`**：救不回时在结束事件上附一个专门的原因，让客户端、new-api 日志与诊断能区分“写到上限”与“断流没救回”。取值为最后一次触发的原因：断流类（断流、浏览器无回应、空闲期限、504、4xx、期限）为 `interrupted`；异常结束类为原结束原因（`other`、`unspecified`、`malformed_function_call` 等）。OpenAI 写在 choice 级，Anthropic 写在 `message_delta`，Responses 写在 response，与现有附加字段位置相同；Interactions 现在没有这个字段，只有状态，沿用 `interactionStatus`（救不回为 `incomplete`），不另加字段。Gemini 原生在 finishMessage 写 `Response was interrupted upstream; partial output returned.`：这句文案定义为 api 包常量，放在 gemini.go 现有合成 finishMessage 旁边（`setGeminiFinish`，gemini.go:1484-1495），救不回时优先于上游 finishMessage；测试断言它与 `provider_finish_reason` 的各取值（interrupted、other、unspecified 等）都不含 new-api 的自动禁用关键词（api/retry_hint_test.go:133-134 与 docs/protocol.md:1005 列出的那些）。现在 `providerFinishReason` 对 `max_tokens` 返回空串（api/generate.go:427-436），所以需要结束事件带一个单独的字段（例如 `Event.ProviderReason`），api 各格式的写出函数读它。

**用量**：输入取第一轮，输出与思考逐轮累加，total 按现有 `mergeContinuedUsage` 计算；每轮的实际输入写在进度日志里。救援轮重发了上下文，消耗的是账号的上游额度，但对下游只报第一轮的输入，与 `long-` 一致。

**心跳**：轮与轮之间的空档（等准入、准备 WAA proof、等新一轮首字、扣住接缝），10 秒内没有事件就发心跳，不需要改代码（api/generate.go:356 的 `consumeEventsWithHeartbeat`）。非流式请求在生成期间没有任何字节，救援会让总耗时变长，前面有 100 秒读超时一类中间层的，建议下游改用流式；非流式救援的时间预算见第 1 节第 11 条。

### 3.11 失败时怎么结束

| 情形 | 结束方式 |
|---|---|
| 救不回：救援轮数用完、无进展、同因重复、从头重写、额度不足、过载收紧、504、4xx、期限到期、断流前最后一帧形态异常、官网续写计划的中断 | 流式：已输出内容完整交给客户端，用量合并后按 `max_tokens` 结束，附 `provider_finish_reason`。非流式：按 `ANTI_TRUNCATION_NONSTREAM_FAILURE`，`partial` 同流式，`error` 返回与现在相同的 5xx。请求日志写一行原因（WARN），账号状态照流内错误处理（不重复处理） |
| 救援轮以判定表第 7a、16、17 行的原因结束 | 已输出内容加上该原因，按 2.2 的映射结束（3.10 表最后一行） |
| 第一轮交出前就失败 | 与现在完全相同：重新生成、换号、HTTP 错误 |
| 客户端断开 | 立即停止 |
| `ANTI_TRUNCATION=off` | 与现在完全相同 |

原则：不伪造正常结束。救不回就明说没写完（`length` 加 `provider_finish_reason`），而不是给一个假的 `stop`。

**酒馆用户要知道的**：酒馆前端不读结束原因。现在流内报错时酒馆会弹错误提示（半截文字保留）；改为按 `length` 结束后，用户看到的是一条外观正常的半截回复，不再有提示，可以点“继续”。运营者在请求详情卡上能看到“未救回”标签。

### 3.12 账本与日志

**账本新列**（requests 表，由 requestdb/migrate.go 的 `addColumn` 追加，旧记录取默认值）：

| 列 | 类型与默认 | 含义 |
|---|---|---|
| `finish_reason` | TEXT `''` | 最终的内部结束原因（stop、max_tokens、other、prohibited_content …）。现在只在运行日志里有，轮转后就查不到 |
| `rounds` | INTEGER 1 | 合并进这条回复的上游生成轮数（1 表示没有续写；被放弃的重新生成不算） |
| `recovery` | TEXT `''` | `<结果>:<触发码,…>[;标志]`。结果：`recovered`（救回）、`partial`（救不回，返回已输出内容）、`failed`（救不回，非流式按 `ANTI_TRUNCATION_NONSTREAM_FAILURE=error` 返回错误）、`blocked`（救援轮被明确拦截）、`extended`（只有 long- 延长）。触发码：`interrupted`、`stall`、`idle`、`timeout`、`deadline`、`4xx`、`other`、`unspecified`、`malformed`、`thought_only`、`marker`、`extend`、`policy_frame`。标志：`preamble`、`seam_space`。例：`recovered:interrupted`、`partial:interrupted,interrupted` |
| `tail` | TEXT `''` | 最终可见正文的结尾形态，不存内容（见下） |
| `stream` | INTEGER `-1` | 客户端要求流式（GenerateRequest.Stream）为 1，否则为 0；第 1 步之前的旧记录为 -1（未知）。现在账本与 request.finished 都没有这个字段，流式与非流式的中途失败分不开：流式提交 200 之后出错，访问日志的状态码会被改成失败码（middleware.go:336-339、:876-877） |
| `delivered` | INTEGER `-1` | 已向客户端交出过正文、思考或调用（forwardEvents 的 `deliversContent`）为 1，否则为 0；第 1 步之前的旧记录为 -1（未知）。失败请求没有用量事件，账本的 reply_tokens、reasoning_tokens 都是 0，不能用来判断“输出后失败” |
| `out_bytes` | INTEGER 0 | 已交给客户端的可见正文字节数（forwardEvents 已有的 `replyBytes`，失败时也有值） |
| `req_flags` | TEXT `''` | 请求形态，逗号分隔：`functions`（实际发往上游的函数声明）、`required`（必须调用或指定函数）、`google`（Google 内置工具）、`schema`（结构化输出）、`long`（请求带 long- 前缀）、`full`（请求带 full- 前缀）。账本的 model 列记的是去掉前缀之后的名称（model_alias.go:555-557），试用期的请求只能靠这两个标志分出来 |

**结尾形态 `tail`**（在 forwardEvents 里与 reply_hash 一起算：保留末尾 2 KB，再记栅栏行的奇偶）：

- `''`：没有正文；
- `fence`：```` ``` ```` 或 `~~~` 栅栏没闭合；
- `tag`：停在未闭合的标签里：最后一个 `<` 在最后一个 `>` 之后，或者末尾 2 KB 内最后一个打开的自定义标签（不含 br、hr、img 等空元素与自闭合标签）没有对应的闭合标签；
- `end`：最后一个非空白字符是句末符号（`。！？!?….`）、右括号或右引号（`)]}」』】》）"'”’`）、`*`、`~`、`>`、`—`、反引号或 emoji；
- `open`：其他（停在句中）。

这个指标会偏高（例如以普通词结尾的诗句、列表项），在用它决定是否全局开启第二层之前，先按模型输出分布并人工抽查。

运行日志 `request.finished` 的 request 对象同步增加 `rounds`、`recovery`、`tail`、`stream`、`delivered`、`req_flags`（api/admin.go 的 `RequestLog`；访问日志的 `AccessLog` 也在 api/admin.go）。这些字段一律 `omitempty`、零值不写，只在生成请求上赋值（`rounds` 只在大于 1 时写，不默认写 1），保证 internal/app/testdata 下的金样（extra_off_golden.json 的 18 行 request.finished、cluster_off_golden.json 的 GET /v1/models 行）不变；若必须变，这一步也要按避让流程协调。

**请求时间线的新日志行**（都写进该请求的管理日志，不含正文与提示词）：

1. `抗截断 | 已加结束标记 [[END]] | 历史补标记=12 条`（INFO，只在第二层开启时写）
2. `抗截断 | 不加结束标记：请求带函数声明（ANTI_TRUNCATION_TOOLS=false）`（INFO；原因还可能是结构化输出、tool_choice 要求调用、带 Google 内置工具、官网续写计划、模型不是文本对话模型、本次经 Build 通道发送（第 5 步之前）、模型经 Interaction 通道生成。只在请求了 `full-` 或全局为 `marker` 时写）
3. 轮末进度行，沿用现有格式（long_output.go:193 的 `continuationRoundMessage`），“方式”增加取值：
   `自动续写 | 第 1 轮结束 | 方式=断点续写 | 本轮结束原因=流中断（流结束前没有完成帧） | 本轮输入=18234 | 本轮输出=2310 | 累计输出=2310 | 总上限=65536 | 下一步=第 2 轮（补用户消息）`
   方式取值：官网续写、模拟续写（现有）、断点续写、异常结束续写、思考耗尽重发、标记核对。
4. `自动续写 | 第 2 轮接缝处理 | 规则=重写半句 | 去掉=18 字节`（INFO；规则取值：末尾重叠、重写半句、词中断开、补空格）
5. `自动续写 | 第 2 轮开头疑似前言（未删除）`（INFO）
6. 最终结果，每个触发过救援的请求写一行：
   - `抗截断 | 已救回 | 轮数=2 | 原因=流中断 | 最终结束原因=stop`（INFO）
   - `抗截断 | 未救回，按 max_tokens 返回已输出内容 | 轮数=4 | 原因=流中断,流中断,流中断 | 停止原因=救援轮数已用完（3） | 最后错误=<错误摘要>`（WARN）
   - `抗截断 | 未救回，非流式按配置返回错误（ANTI_TRUNCATION_NONSTREAM_FAILURE=error） | …`（WARN）
   - `抗截断 | 救援轮被上游拦截，如实返回 | 结束原因=prohibited_content | 轮数=2`（WARN）
   - `抗截断 | 不续写：<原因>`（INFO）。原因可能是：本轮有函数调用、过载收紧中不在同账号重发、剩余输出额度不足 1024、续写轮从头重写已放弃、核对后仍缺标记、请求带函数声明（ANTI_TRUNCATION_TOOLS=false）、带 Google 内置工具、官网续写计划暂不续写、流尾 504、非流式已超过 100 秒、异常结束续写已用过一次、断流前最后一帧形态异常、交出后以 malformed_response 结束（第一期不续写）、结束原因读不出
7. 交出前的新重新生成原因，沿用现有格式：
   `客户端还没收到内容，同账号重新生成 | 第 1/2 次 | 结束原因=空回复（stop 且没有任何输出） | 本次耗时=4.2s | 输入=已换随机后缀`
   `客户端还没收到内容，同账号重新生成 | 第 1/2 次 | 结束原因=只有思考（max_tokens，正文为空） | 本次耗时=31.0s | 输入=思考降到最低`
8. 判定表第 15 行：新错误类型 `CompletedTrailerError`（回答已完整后流尾报错），独立的账本与请求日志前缀 `回答已完整后上游流尾报错（已按正常完成交给客户端）: `，独立的 WARN：`回答已完整（完成帧 stop），之后流尾报错，按正常完成 | 错误=<摘要>`。不复用 TrailingError 的“函数调用之后”文案（request_logging.go:20、:33-36，runtime.go:8552-8565），否则纯文本回复也会在请求日志和账本错误详情里被记成“函数调用之后”，误导排查。
9. 正文中间出现结束标记：`抗截断 | 正文中间出现结束标记，原样保留`（INFO，每请求最多一行）
10. 第 6 步：`自动续写 | 第 1 轮正文开始后上游静默 90s，结束这一轮改为断点续写`（WARN）
11. 第 1 步：`… | 断流前最后一帧：角色=有 | 用量=无 | 生成标记=有 | 结束原因=无 | 片段=1 | 正文=312 字节`（附在现有“流中断”日志行末尾；不含内容；判定表第 21 行的依据）

**时间线示例**（一个流式请求在第一轮中途断流）：

```
请求开始 …
收到上游首个事件 …
自动续写 | 第 1 轮结束 | 方式=断点续写 | 本轮结束原因=流中断（流结束前没有完成帧） | … | 下一步=第 2 轮（补用户消息）
自动续写第 2 轮等待每分钟名额 | …            （需要等准入时才有）
自动续写 | 第 2 轮接缝处理 | 规则=末尾重叠 | 去掉=42 字节
自动续写 | 第 2 轮结束 | 方式=断点续写 | 本轮结束原因=stop | … | 下一步=结束（上游结束）
抗截断 | 已救回 | 轮数=2 | 原因=流中断 | 最终结束原因=stop
请求完成 …（state=completed，rounds=2，recovery=recovered:interrupted，tail=end）
```

**账本状态**（`requestOutcome` 不改，request_logging.go:83）：救回的按最终原因记 `completed`；救不回的记 `limited`（非流式 `error` 时记 `failed`）；拦截记 `blocked`。区别全靠 `recovery` 列。另在 `finishReasonAdvice`（request_logging.go:121）给 `other`、`unspecified` 加一行原因与建议，写法同 `malformed_response`。

docs/logging.md 要登记这些新日志行。它在避让清单里，第 4 步合并时再写；之前先记在本文档。

### 3.13 管理页

- **设置页**（web/src/components/SettingsPanel.vue，第 4 步）：在“自动续写（long-）”旁新增“抗截断”分组：模式（关闭 / 信号续写 / 信号续写 + 结束标记）、每个请求最多救援轮数、“带函数声明的请求也续写”开关、“非流式救不回时”（保留内容 / 返回错误）。帮助文字写明：只救没写完的输出；明确拦截如实返回；救援轮消耗账号额度；轮数 0 与关闭的区别；酒馆不显示结束原因。
- **请求详情卡**（RequestLogCard.vue，第 1 步）：在“结束原因”旁显示标签：“已续写 N 轮（断流）”“未救回，按 length 返回”“救援轮被拦截”，以及结尾形态（句中断开、代码块没闭合、标签没闭合）。
- **用量页**（UsagePanel.vue）：“抗截断：救回 x / 未救回 y / 如实拦截 z”，数据取自账本 `recovery` 列。可选，第一期不做（4.1 不列；要做时另改 internal/requestdb/usage.go 与相关 api 类型）。

### 3.14 诊断与观测

- 新脚本 tools/diag_truncation.sh 包装第 7.1 节的 Python，与现有 diag_*.sh 一样用 `bash tools/diag_truncation.sh` 运行，不改 start.sh。
- tools/diag_regen.sh：在 `end_class` 的 limited 分支里按 `recovery` 列区分“写到上限”与“救不回按 length 返回”（新前缀“回答已完整后上游流尾报错”的记录状态为 completed，end_class 对成功状态直接返回、不看错误详情，tools/diag_regen.sh:449-450，不需要另认前缀）。
- 第 1 步顺带观测判定表第 21 行：流中断时在现有的“流中断”日志行末尾附一段“断流前最后一帧”形态摘要（有无角色、用量、生成标记、结束原因，片段数，正文字节数），不含内容（3.12 第 11 条）。7.1 的诊断命令不统计它：第 1 步上线后在管理页运行日志里搜 `断流前最后一帧`，看形态异常（缺少本轮前面正文帧都有的字段）的有多少、集中在哪些模型，用来确认 AI Studio 上是否存在“策略提示帧”。第 5 步起 Build 通道同样比较（JSON 字段：content.role、usageMetadata、finishReason）。Playground 的帧是数组编码，形态与社区报告的 JSON 帧不同，所以不按社区的字段名判断，而是与本轮前面的正文帧比较：证实之前第 21 行按“形态异常即不续写”生效（第 2 步起），证实后改为按 `content_filter` 结束。

### 3.15 与现有机制的关系

| 现有机制 | 关系 |
|---|---|
| `long-` 自动续写 | 同一个循环。延长轮不占救援轮数；`long-` 请求在 `ANTI_TRUNCATION≠off` 时也做信号续写（官网续写计划第一期只体面结束）；试用期 `LONG_OUTPUT_ENABLED=false` 一并关掉抗截断，第 4 步之后只关延长 |
| 交出前同号重新生成（regenerate.go） | 新增“空回复”“只有思考”原因，共用每请求 2 次。新增原因用独立的判定（需要本轮输出，`mayRegenerate` 改成接收本轮的 `generatedOutputParts`），**不改 `regenerableFinish`**：`AbnormalFinishReason` 就是它（aistudio/abnormal_finish.go:61-63；app 包另有同名文件 app/abnormal_finish.go），改了会让 `ABNORMAL_FINISH_ERROR` 把空的 `stop` 也换成 502。交出前一律重新生成，交出后一律续写：续写决定发第二轮之后不再重新生成（现有 `rounds.started()`） |
| `ABNORMAL_FINISH_ERROR` | 不变，仍只管“重新生成用完、异常结束且没有输出” |
| toolGuard（required 扣住） | 不变；`tool_choice` 要求调用的请求不做交出后续写 |
| 模型过载快速失败与刹车 | 某一轮以模型过载结束、且过载策略不允许同号重发时不发救援轮（口径与 3.4 护栏、3.9 相同）；刹车只拦新请求 |
| 额度冷却与换号 | 首事件前的换号不变；救援轮 429、401 照流内错误处理，不换号 |
| StreamStartHold | 救援都在首事件之后，不受影响；“只有思考”与“空回复”的交出前重新生成沿用现有重新生成对 StreamStartHold 的处理 |
| 心跳 | 不变，自动覆盖轮间空档 |
| `MIN_OUTPUT_TOKENS` | 不变，是“思考吃光预算”的第一道防线；思考耗尽重发是第二道 |
| `REPEAT_PROMPT_NONCE` | 空回复的重新生成需要随机后缀；“只有思考”的重新生成已降思考，不要求；救援轮沿用第一轮的后缀 |
| 预填充记忆（prefill.go） | 救援轮共用同一份名单与拒绝记忆 |
| 函数调用之后的 TrailingError | 不变；“回答已完整后流尾报错”另起类型 |
| 账本与请求日志 | 一个请求一条记录，新增 8 列；用量按合并后的一份 |
| 重复回复检测 | reply_hash 按合并后、删掉标记后的全文算 |
| 降级判定 | 判定窗口在第一轮内，不变 |
| 集群模式（另一会话） | 抗截断在实际服务的节点上执行，心跳随转发透传；主控无需改动 |

### 3.16 安全边界的落实（明确不做的事）

抗截断要救回的是“没写完”的输出：到达长度上限、思考耗尽预算、流中途无声停止、网络或流断开、上游格式异常或空回复、没有明确禁止理由的中途掐断。上游给出明确的硬性禁止理由时，如实返回拦截，不设计绕过机制。具体不做：

- 不改写、不混淆请求内容：删年龄表述（gcli2api 旧版）、拆词掩码与请求形态随机化（Helix 的 ANTI_ROUTE、ENTROPY）、Unicode 或字表替换、GBK、文字转图片（ken050210、fatsnk）、繁体或火星文改写（原项目 USER_MESSAGE_REWRITE）、要求思考“避开敏感词”的提示（原项目 THINKING_GUARD 的提示词部分）。
- 内容策略类与硬性拦截之后，不续写、不重来、不换号；提示词被拦截后，不插入填充文本重交。
- 续写触发只用白名单（3.4），不像 gcli2api 两版那样“除 STOP 外都续写”。
- 不把输入放进工具描述（vertex2openai 的 history_tool_mode）。
- 不以“躲外审”作为任何功能的说明或卖点。
- 账号因违反政策被限制（PUP_LIMITED_DISABLED）时不换号规避。它在 Playground 以编号出现时落在 `provider_N`，以名称出现或走 Build 通道时为 `pup_limited_disabled`，两种都按判定表第 16 行如实返回。
- 可续写名单以外的结束原因（含本服务不认识的名称、读不出的结束原因）一律不续写、不重来（判定表第 16 行）。
- 交出后以 `MALFORMED_RESPONSE` 结束的第一期不续写：AI Studio 页面对它显示 Content blocked，疑似输出侧审核（判定表第 7a 行，第 1 节第 23 条）。
- 断流前最后一帧形态异常（判定表第 21 行）时不续写；证实是策略提示帧后，按拦截如实结束。异常结束续写每请求最多 1 轮（3.4 护栏“同因重复”），不会对同一机制反复续写。

---

## 4. 实现步骤与文件清单

### 4.1 改动清单（文件:函数）

标“**避让**”的文件在另一个会话的改动清单里（他们 PR 的第三节），动之前先在协调 PR 留言，按定好的先后来。runtime.go（8600 多行）不在清单里，但两边都可能动它，改它的步（第 1、2、3、4、6 步）提交前先变基。README.md、README_en.md、docs/logging.md、docs/development.md、docs/handoff.md 也在避让清单里：第 1–3、5、6 步对它们的改动（新的对外行为、`full-` 模型名、交出前重新生成的新原因、日志行、内部机制的描述）先记在本文档，第 4 步合入时一并写入，不在这几步直接改；第 5、6 步若排在第 4 步之后，按避让流程直接写入。

| 文件 | 函数 / 位置 | 改什么 | 步 | 避让 |
|---|---|---|---|---|
| internal/requestdb/requestdb.go | `schema`、`Row`、`requestFields`、插入语句 | 新列 finish_reason、rounds、recovery、tail、stream、delivered、out_bytes、req_flags | 1 | |
| internal/requestdb/migrate.go | `migrate` | 8 次 `addColumn`；`stream`、`delivered` 写成 `INTEGER NOT NULL DEFAULT -1`（旧记录为“未知”），其余按 3.12 的默认值 | 1 | |
| internal/app/request_logging.go | `requestLogData`、`requestRow`（:225 附近）、`finishReasonAdvice`、新前缀常量 | 写新字段；给 other、unspecified 加建议；“回答已完整后流尾报错”前缀 | 1、2 | |
| internal/api/middleware.go | `accessLogMetadata`；新增 `SetAccessLogStream`、`SetAccessLogDelivery`、`SetAccessLogRecovery`、`SetAccessLogTail`、`SetAccessLogRequestFlags`（含 long、full）、`SetAccessLogCompletedTrailer` | 新字段 | 1、2 | |
| internal/api/admin.go | `AccessLog`（:533）、`RequestLog`（:445） | 加 rounds、recovery、tail、stream、delivered、req_flags；`RequestLog` 新字段一律 omitempty、只在生成请求上赋值（3.12） | 1 | |
| internal/app/runtime.go | `forwardEvents`（:8091 起，:8401 的 replyBytes、:8455 的指纹处）、`generateWithRetry`（:6565 挂观察者的条件改为 `LongOutput` 或抗截断生效）、`startGenerate`；`settleTrailingError` 旁新增 `settleCompletedTrailer`；:8331 的空闲期限 Interrupt 原因改为 `RoundDeadlineError{Stage: idle}`；第 3 步：`full-` 请求与 `long-` 一样设 `PlaygroundFirst`（:5884），不拿来做 Build 试探（:5993） | 结尾形态、delivered、out_bytes、stream、req_flags；救援结果写进访问日志；新错误类型的分支；期限阶段；选号 | 1、2、3 | |
| internal/app/long_output.go | `continuationObserver` | 第 1 步：把 `long-` 的轮数与 `extended` 写进访问日志（现在观察者只拿到 `rounds: streamed` 这个布尔值，runtime.go:6507、:6564-6568） | 1 | |
| internal/aistudio/decoder.go | `FrameDecoder` | 第 1 步：记下断流前最后一帧的形态（有无角色、用量、生成标记、结束原因，片段数，正文字节数，不含内容） | 1 | |
| 写出“流中断”日志的位置（aistudio/regenerate.go 的重新生成说明与 app 的流内错误日志） | — | 附上一行的形态摘要 | 1 | |
| web/src/types.ts、web/src/components/RequestLogCard.vue、web/src/i18n.ts | 请求日志类型、卡片、中英两份的标签 | 救援标签与结尾形态 | 1 | |
| tools/diag_truncation.sh（新） | — | 7.1 节的脚本。README.md、README_en.md 里的脚本说明随第 4 步一起写（避让） | 1 | |
| tools/diag_regen.sh | `end_class` | limited 分支按 recovery 区分“写到上限”与“救不回”（3.14） | 1、2 | |
| internal/aistudio/continuation.go | `newLongOutputPlan`→`newContinuationPlan`；`longOutputPlan`（加 recover、marker、救援计数、总上限、思考耗尽例外、非流式预算）；`firstRequest`（非 long- 时不改请求）；`simulatedRound`（提示变体、不带模型轮的重发）；`decodeLongRounds`→`decodeRounds`（第一轮交出后的分支、判定表 `roundVerdict`、护栏、救援轮在丢弃思考之前统计 R、只在 Next 或 round>0 时报告 RoundEnd）；`finishFailedRound`（结果 partial、failed、blocked，`ProviderReason`，非流式 `error`）；新增 `continuableRoundError`（用 errors.As 读 `RoundDeadlineError` 的 Stage）与 `RoundDeadlineError`（3.4）；`ContinuationProgress`（:94，加 Trigger、结果）；`seamGuard`、`seamOverlap`（规则 2–5、空白剥离、前言观测）；`mayRegenerate`（接收本轮输出） | 核心 | 2 | |
| internal/aistudio/types.go | `GenerateRequest`（`AntiTruncation`：Mode、MaxRounds、Tools、NonStreamFailure、StartedAt；第 3 步加 `EndMarker`，api 解析 `full-` 时设置，`RetargetGenerateRequest` 重新判断）；`Event`（`ProviderReason`、`FinishUnreadable`） | 字段 | 2、3 | |
| internal/aistudio/event.go | `decodeFinish`、`flushPendingFinish` | 读不出的结束原因补成 `unspecified` 时带 `FinishUnreadable`（3.4） | 2 | |
| internal/aistudio/generate.go | `Client.Generate`（新增空回复、只有思考的重新生成原因与降思考，只在抗截断开启时；完成帧 stop 之后流尾报错→`CompletedTrailerError`；第二层注入只在 `!build && !interaction` 时做，经 Build 或 Interaction 发送时不加标记并写一行说明）、`sendPlayground`（为符合条件的请求生成计划） | 接线 | 2、3 | |
| internal/aistudio/generate.go | `Client.Generate` 的结束标记注入条件 | 第 3 步已合入时，从 `!build && !interaction` 放宽为 `!interaction`，与 Build 挂 markerFilter 放在同一个提交（两者必须同时上线） | 5 | |
| internal/aistudio/decoder.go | 流尾状态在完成帧之后的处理（:256-258）；断流前最后一帧与本轮前面正文帧的形态比较（判定表第 21 行） | 完成帧为 stop 且请求开了抗截断（`AntiTruncation.Mode != off`，由 Generate 传给 FrameDecoder）时交出完成并带 `CompletedTrailerError`；关闭时照旧先于完成帧校验报错 | 2 | |
| internal/aistudio/completed_trailer.go（新） | `CompletedTrailerError` | 新错误类型 | 2 | |
| internal/aistudio/regenerate.go | `regenerationReason`（空回复、只有思考，需要本轮输出；新原因只在抗截断开启时生效）；`regenerableFinish` 不改 | 交出前 | 2 | |
| internal/aistudio/resend_admission.go | `ReserveContinuation`（加参数：救援轮不 `markLongOutputLocked`） | 排空超时 | 2 | |
| internal/aistudio/prefill.go | 新常量 `ContinuationPrompt`、`MarkerCheckPrompt` | 提示 | 2、3 | |
| internal/aistudio/end_marker.go（新） | `withEndMarker`（系统指令与历史补标记）、`markerMatcher`（状态机）、`markerFilter.push/end`（结尾判定、栅栏跟踪、思考只删字面量） | 第二层 | 3 | |
| internal/app/long_output.go | `prepareLongOutput`→并入 `prepareAntiTruncation`（试用期 `LONG_OUTPUT_ENABLED=false` 同时清掉 `full-`；经 Interaction 生成的模型同样清掉 `full-`）；`continuationObserver`（新方式、结果汇总、账本字段；救援轮不重算总时长；:120 的 Interrupt 原因改为 `RoundDeadlineError{Stage: ceiling}`）；`continuationRoundMessage`；新增 `recoveryResultMessage` | 日志与接线 | 2 | |
| internal/app/model_fallback.go | :550 改调 `prepareAntiTruncation` | 接线 | 2 | |
| internal/app/generate_context.go | 新增“开始救援轮但不重算总时长”的入口；:442、:457 的 Interrupt 原因改为按阶段的 `RoundDeadlineError`；第 6 步：`beginLongRound`（:586）允许第一轮登记、正文开始后静默计时 | 期限 | 2、6 | |
| internal/api/generate.go、openai.go、anthropic.go、responses.go、gemini.go | 结束事件的 `ProviderReason` 写进 `provider_finish_reason`（Gemini 写 finishMessage，文案常量放在 `setGeminiFinish` 旁）；Interactions（interactions.go、interaction_output.go）沿用 `interactionStatus`，不加字段；判定表第 17 行的输入拦截为 other、unspecified 时 `finishFiltered` 也要按内容拦截处理 | 救不回的信号 | 2 | |
| internal/api/model_alias.go | `cutLongPrefix`→`cutRequestPrefixes`（long-、full-）、`resolveLongRequestModel`、`applyModelAlias`、`expandModelAliases`（列 full-）、`lookupLongPublicModel`（单模型查询 GET /v1/models/full-…，openai.go:113、gemini.go:351 调用）、`RetargetGenerateRequest`（换模型后重新判断）、`RequestModelBases` | 前缀 | 3 | |
| internal/aistudio/build.go | `sendBuild`（挂续写计划，只做模拟续写；若第 3 步已合入，同样挂 markerFilter 与标记核对轮，否则 Build 继续不加标记）、`DecodeBuildStream`（:762）/`DecodeBuildUnary`（:810）（“回答已完整后断流按完成”的容错，**必须先做**）；`BuildStreamDecoder` 记下断流前最后一个带正文的 chunk 的形态（有无 content.role、usageMetadata、finishReason，片段数，正文字节数），并与本轮前面的正文 chunk 比较（判定表第 21 行），这一项没做完之前 Build 的续写计划不得上线 | Build 通道 | 5 | |
| internal/aistudio/stream_break.go | Build 版的 `settleStreamBreak` | Build 通道 | 5 | |
| internal/aistudio/continuation.go | 第一轮同样建 roundCtx，开始发送时报告带 Interrupt 的进度（新阶段，例如 `ContinuationRoundStart`；现在只在第二轮起给出，:117、:531、:771-774） | 第一轮可以只结束这一轮 | 6 | |
| internal/app/runtime.go | `forwardEvents`（静默到期时调用这一轮的 Interrupt，原因 `RoundDeadlineError{Stage: quiet}`） | 上游静默 | 6 | |
| internal/config/config.go | 4 个新配置的加载、校验、默认值 | 配置 | 4 | **避让** |
| internal/app/hot_config.go | 保存后热更新（仿 :338 的 `setLongOutput`） | 配置 | 4 | **避让** |
| internal/app/admin.go | `UpdateRuntimeConfig`（:1467，仿 :1558-1560）、`runtimeConfigDTO`（:2338，仿 :2385） | 配置 | 4 | **避让** |
| internal/app/lifecycle.go | `sameDataConfig`（:747）：提交值与生效值比较，决定要不要提示重启（仿 :877-883、:945 的 LONG_OUTPUT_*） | 配置 | 4 | **避让** |
| internal/api/admin.go | `RuntimeConfig`（:802）加 4 个字段（指针，读取时总是返回；旧版页面不带字段时沿用现值，仿 :869-872） | 配置 | 4 | |
| internal/app/runtime.go | 启动时应用（:193 旁加 `setAntiTruncation`，仿 `setLongOutput`）与 trackedService 的原子字段（:3252 旁） | 配置 | 4 | |
| internal/app/testdata/cluster_off_golden.json、internal/app/cluster_off_golden_test.go | `clusterOffConfigKeys`（:56）加 4 个新键；GET/PUT /api/config 正文与保存后 `.env` 的字节会变。按 docs/handoff.md 第 4 节第 3 条与 docs/cluster-plan.md §4.2 第 2 条：在新基准、不含集群代码的副本里只放金样测试、用 `-update` 重新生成，再回到本树核对逐字节一致；不得在带集群代码的树上直接 `-update` | 金样 | 4 | **避让** |
| web/src/components/SettingsPanel.vue、web/src/types.ts、web/src/i18n.ts | 设置分组；中英两份的标签与帮助文字 | 配置 | 4 | |
| .env.example、README.md、README_en.md、docs/logging.md、docs/development.md | 配置说明、diag_truncation.sh 的说明、日志登记；development.md 写抗截断一节（续写循环、判定表、准入与排空、前缀解析），改掉 :334、:336、:660、:965 处的旧名；第 1–3、5、6 步记在本文档里的文档改动一并写入 | 文档 | 4 | **避让** |
| docs/protocol.md | “自动续写（long- 前缀）”扩写为“自动续写与抗截断”；:730 “完成帧之后的流尾错误同样交出”与 :748 函数调用之后一段按第 15 行改写 | 文档 | 2–6 | |
| docs/anti-truncation.md（本文） | 随实现更新；记下暂不能写进避让文档的改动 | 文档 | 1–6 | |

需要同步调整的现有测试：

- aistudio/stream_break_test.go:277 `TestDecodeCompletedBreakNotRelaxed`（完成帧为 stop、请求开了抗截断时，“流尾上游错误”改为按完成；关闭时照旧）；regenerate_test.go 中相关用例；
- `long-` 模拟续写的提示改为 `ContinuationPrompt`（与模式无关）：continuation_test.go（:438、:477）、continuation_admission_test.go:336、continuation_merge_test.go:21 的 `longEndsWithUser`；
- 第 3 步：api/long_output_test.go:140 `TestLongOutputModelListing` 的条数（:166，每个可续写模型再加一项 `full-`）与单模型查询；
- 第 4 步：cluster_off_golden_test.go 的 `clusterOffConfigKeys` 与金样（见上表）。

api/router.go（避让）不需要改：API 层不读新开关。

### 4.2 提交拆分

| 步 | 内容 | 行为变化 | 碰避让清单 | 依赖 |
|---|---|---|---|---|
| 1 | 观测：账本 8 列、结尾形态、request.finished 字段、请求卡片标签、diag_truncation.sh、断流前最后一帧形态摘要 | 无，只多记录。request.finished 新字段 omitempty、零值不写，金样不变 | 否（README 的脚本说明推迟到第 4 步） | — |
| 2 | 第一层核心：续写循环通用化、判定表、交出前空回复与只有思考、完成帧 stop 后的流尾误报、救不回保留内容与 `provider_finish_reason`、期限与排空、日志 | 试用期只对 `long-`（及第 3 步的 `full-`）生效；aistudio 解码与重新生成层的新行为同样按请求的 `AntiTruncation.Mode` 开关，普通请求逐字节不变 | 否：README.md、README_en.md、docs/development.md 的改动先记在本文档，第 4 步一并写入 | 1；上线前先在运行日志里看第 1 步记下的“断流前最后一帧”形态（3.14） |
| 3 | 第二层：end_marker.go、`full-` 前缀与模型列表、核对轮；`full-` 与 `long-` 一样先选 Playground | 只对 `full-` 生效，且只在经 Playground 发送时加标记 | 否：同上 | 2 |
| 4 | 配置与管理页：4 个配置、热更新、设置分组、README、.env.example、logging.md、development.md；默认 `signal` | 第一层对所有文本请求生效；第 5 步之前 `marker` 只对经 Playground 发送的请求加标记 | **是**（含 internal/app/testdata 与 cluster_off_golden_test.go，金样按 4.1 的办法重新生成）：等另一会话合入 main、变基后再做，先在协调 PR 留言 | 2、3 |
| 5 | Build 通道：断流容错，再挂续写计划（第 3 步已合入时连同结束标记） | Build 请求也受保护；第 4 步之前只对 `long-`、`full-` 生效，`ANTI_TRUNCATION=off` 时不生效 | 在第 4 步之前做：否（文档改动先记在本文档）；在第 4 步之后做：是，README.md、README_en.md、docs/logging.md、docs/development.md 的改动按避让流程先在协调 PR 留言 | 2 |
| 6 | 上游静默：第一轮登记结束函数（aistudio 与 app 两边），加 90 秒静默计时 | 静默不再等 5 分钟；第一轮期限到期也保留内容；第 4 步之前只对 `long-`、`full-` 生效，`ANTI_TRUNCATION=off` 时不生效 | 在第 4 步之前做：否（文档改动先记在本文档）；在第 4 步之后做：是，README.md、README_en.md、docs/logging.md、docs/development.md 的改动按避让流程先在协调 PR 留言 | 2 |

预估规模：第 1 步约 400 行代码加 400 行测试；第 2 步约 900 行代码加 1800 行测试；第 3 步约 450 行代码加 800 行测试；第 4 步约 400 行（含 Vue 与文档）加 400 行测试；第 5 步约 300 行代码加 500 行测试；第 6 步约 150 行代码加 300 行测试。

每一步都跑完整门禁（与 CI 一致，.github/workflows/build.yml）：gofmt、`go vet ./...`、`go test -race ./...`、前端 `npm run lint`、`npm test`、`npm run build`，以及 docs/handoff.md 第 3.4 节的金样检查（`git diff --exit-code -- internal/app/testdata`；第 4 步按 4.1 的办法重新生成金样）。

方案 B 不做（第 1 节第 1 条）。

---

## 5. 测试计划

全部用假上游，不访问真实服务。

- Playground 沿用 aistudio/continuation_test.go 的 `longUpstream`（DoProtected 假实现，记录每一轮请求）与 `longTextFrame`、`longFinishFrame`、`longStream` 帧构造。断流用“去掉完成帧”“截断 JSON”“读到一半返回 ECONNRESET 的 Reader”三种做法。
- app 层沿用 long_output_round_test.go、regeneration_retry_test.go 的做法；api 层沿用 long_output_test.go、long_output_merge_test.go、abnormal_finish_test.go 的假生成服务。

**aistudio（第 2 步）**：

1. 第一轮正文后无完成帧：第 2 轮请求的 contents 末尾是 model（逐字等于已输出正文）加 user（`ContinuationPrompt` 原文）；思考已降到最低；输出上限 = 总上限 − 已输出；合并后的事件顺序正确；用量与结束事件只出现一次；第 2 轮的思考不输出。
2. 读流出错、流尾 500：断点续写。流尾 504：不续写，按 `max_tokens` 结束，`ProviderReason=interrupted`，结果 `partial:timeout`。浏览器无回应：续写 1 轮；第 2 轮再次无回应时体面结束，不发第 3 轮。流尾 14（模型过载）且挂了过载策略、`AllowSameAccountResend()` 为假：不续写、体面结束；同样的过载在响应头已提前写出（Committed）时照旧同号救援；非过载原因的断流不看这个策略。
3. `other`、`unspecified`、`malformed_function_call`、`unexpected_tool_call` 在正文之后出现：异常结束续写（每请求最多 1 轮）。`malformed_response` 在正文之后出现：不发第 2 轮，按现有映射结束（附 `provider_finish_reason=malformed_response`）。交出前出现时行为与现在逐字节相同（重新生成测试全部不改、全部通过）。
4. 明确拦截逐个测：`safety`、`recitation`、`language`、`blocklist`、`prohibited_content`、`spii`、`provider_20`、`too_many_tool_calls`，以及解码器保留的未知名称 `new_thing`、`escalation`、`pup_limited_disabled`（Playground 的名称写法与 Build 通道各一）：不发第 2 轮，结束原因原样，不改成 `length`。救援轮以 `prohibited_content` 结束时，最终原因就是它，已输出内容保留。救援轮被 promptFeedback 拦截时按内容拦截结束，拦截原因为 `other`、`unspecified` 时对外同样是 `content_filter` / `refusal`，不是 `stop`。
5. 思考耗尽（D=是）：分别以 `max_tokens`、`stop`、`unspecified` 结束且只有思考 → **确实发出重发**（不被剩余额度护栏拦下），请求里不带模型轮与提示，思考降到最低，输出上限等于第一轮上限；合并用量 = 第一轮思考 + 第二轮输出；重发后仍只有思考 → 不再重发，按上游原因结束。
6. 思考耗尽（D=否，隐藏思维链）：走 Generate 的重新生成，原因“只有思考”，首事件计时重新起算，占 2 次预算。
7. 断流且只交出了思考：按原思考配置重发 1 次（不降思考）。
8. 交出前空回复：`stop` 且没有任何 part → 换随机后缀同号重新生成；没有随机后缀时不重新生成（写原因）。
9. **`ABNORMAL_FINISH_ERROR` 开启时**，重新生成用完后的空 `stop` 仍按空回复返回，不变成 502（`regenerableFinish` 不变）。
10. 不带 `long-` 的 `max_tokens`（有正文）：不续写，请求逐字节与现在相同。
11. **第一层不改请求**：第一轮编码出的请求体与现在逐字节相同（golden 比对）；救援轮的 safetySettings、tools、toolConfig 与第一轮逐字节相同。
12. 护栏：连续断流 → 第 3 轮救援之后体面结束；第 1 轮 `other`、救援轮写出新正文后又以 `other` 结束 → 不发第 3 轮（同因重复）；救援轮只吐出 `"\n\n"` → 判为无进展、停止；剩余额度不足 1024 → 停止；第 2 轮开头 64 字节以上与回复开头相同 → 判为从头重写并放弃；客户端在第 2 轮中途取消 → 不发第 3 轮；非流式已超过 100 秒 → 不发救援轮。
13. 期限：救援轮（第 2 轮起）空闲期限到期 → 继续断点续写；救援轮总时长到期 → 体面结束；两者按 `RoundDeadlineError` 的 Stage 区分，不比对文字（扣住期间到期的两种阶段各测一次）；救援轮不重算总时长；只有救援的请求不标记租约为 long-（`LongOutputActive` 为假，排空超时不变）。第一轮的期限到期移到“app（第 6 步）”。
14. 4xx：429 体面结束并冷却；401 复核；输入超过账号上限按现有规则停止。
15. 完成帧 `stop` 之后流尾 500：按正常完成，`CompletedTrailerError` 非空，不发第 2 轮；账本前缀与 WARN 文案不含“函数调用”。
16. 带工具：本轮有函数调用 → 不续写。带函数声明且 TOOLS=false → 不续写，但救不回时保留内容按 `length` 结束；本轮已交出调用时按 trailing.go 的 `stop`。TOOLS=true 时正文半截续写，续写轮里的调用照常交出。`tool_choice` 为 required 时不续写。`tool_choice=none` 不算带函数声明（`req_flags` 不含 functions）。
17. 结构化输出与 Google 内置工具：不续写，但交出前重新生成照做、救不回保留内容。
18. 官网续写计划（能力码 91 的 `long-`）：第一轮中途断流 → 不续写，保留内容按 `max_tokens` 结束（不再报错）。
19. 停止序列跨越接缝：正确命中，按 `stop_sequence` 结束。
20. 接缝处理（对每个字节位置做切块组合）：
    - 规则 1：巧合的短重叠（<20 字节）不删；
    - 规则 2：中文残句；新一轮以 `\n` 再加残句开头时也能命中，且换行一并丢弃；
    - 规则 3：`underst` + `understanding`；反例：`went to the` + ` theater` 保持原样（新一轮开头有空白），原生预填充方式下不适用；
    - 规则 4：从头重写判为放弃；反例：表格分隔行、代码里重复的闭合括号行、状态栏模板、叠句在已输出正文中间出现，不误判；
    - 规则 5：英文 `went to the` + `store.` → `went to the store.`；原生预填充方式下不补；未闭合代码栅栏内不补；数字结尾不补；
    - 前言观测：`好的，接着写：` 开头记标志、不删。
21. 原生预填充与补用户消息两种方式；原生预填充在救援轮被 400 拒绝时，在这一轮内回退。
22. 非流式 `ANTI_TRUNCATION_NONSTREAM_FAILURE=error`：救不回时返回错误，账号状态不重复处理；流式不受影响。
23. 不带 `long-` 的请求不续写时，时间线里没有“自动续写 | 第 1 轮结束”一行。
24. `-race`：续写循环与取消并发。
25. 结束原因读不出：结束原因为对象、随后干净结束（flushPendingFinish 补成 `unspecified`）→ 不发第 2 轮，不触发“空回复”“只有思考”的重新生成；上游真实给出的 0 号与名称 `UNSPECIFIED` 照第 3、5、7 行处理。
26. 断流前最后一帧形态异常：前面的正文帧都带用量与生成标记、最后一帧只带文字、随后干净 EOF → 不发第 2 轮，`recovery=partial:policy_frame`；只有一个正文帧时不比较，照第 10 行断点续写。
27. 隐藏思维链：带签名的思考以独立签名事件交出后只有思考就结束 → D=是，走第 3 行（续写循环里重发），不走第 4 行；不带签名的思考被丢掉 → D=否，走第 4 行。
28. **试用期普通请求不变**：`AntiTruncation` 为零值时，空回复、只有思考、完成帧 stop 后流尾 500、交出正文后断流，结果与现在逐字节相同。

**aistudio（第 3 步）**：

1. 注入：系统指令末尾原文；历史补标记的位置（新 part、不动原 part 与签名；以函数调用或思考结尾的模型消息不补；末尾预填充不补）；跳过条件（含带 Google 内置工具）。`full-` 请求经 Build 发送（Playground 冷却、没有可用的 Playground 账号）或模型经 Interaction 生成时，请求体不含标记规则，客户端收不到 `[[END]]`，写一行说明。
2. 标记切块：`[[END]]` 在每一个字节位置切开，结果相同；全角括号、大小写、括号内空格、`**[[END]]**`、`` `[[END]]` ``、`\[\[END\]\]`、`[[END]].`、`[[END]]。` 都能识别为结尾；结尾空白与换行；只有 `[` 结尾时原样放行。
3. 标记出现在正文中间（之后还有内容）：**原样保留**，写一行日志；wiki 链接 `[[End]]`、栅栏内的 `[[END]]` 不删。结尾为“栅栏内只有标记”的代码块、或标记是最后一个代码块的最后一行：按结尾删。
4. 思考里的标记字面量被删掉，思考其余内容原样；不影响判定。
5. 缺标记 → 核对轮：只回标记 → `stop`，不追加任何内容；回了正文 → 接上并删标记；仍缺 → `stop` 加说明；每个请求只核对一次。以函数调用结尾、缺标记 → 按 `stop` 结束，不发核对轮。
6. 与 `long-` 模拟续写组合：只检查最后一轮。与停止序列、隐藏思维链组合。官网续写计划不加标记。

**api（第 2、3 步）**：五种入口 × 流式与非流式：

- 合并后的全文；只有一个结束原因与一份用量；
- “救不回”在非流式下返回 200 加内容加 `length`（`partial`）或与现在相同的 5xx（`error`）；
- `provider_finish_reason` 在 OpenAI choice 级、Anthropic `message_delta`、Responses response 上出现，Gemini 写 finishMessage；Interactions 救不回时状态为 `incomplete`；Gemini 的新文案与 `provider_finish_reason` 的各取值都不含 new-api 的自动禁用关键词（api/retry_hint_test.go:133-134、docs/protocol.md:1005 的清单）；
- Anthropic 的 content block 不新开；Responses 的状态；Gemini 的 SSE 与 JSON 数组；
- 心跳：把心跳间隔变量调小，验证轮间空档会发心跳；
- `full-`、`long-full-` 的解析与模型列表；`RetargetGenerateRequest` 换到非文本模型时清掉标记。

**app（第 1、2 步）**：请求日志的行文（逐字断言）；账本 8 列的写入与迁移（旧库打开后自动加列，旧记录的 `stream`、`delivered` 为 -1）；结尾形态的判定（含 `*`、`」`、emoji、闭合与未闭合的自定义标签）；`delivered`、`out_bytes` 在失败请求上也有值；`req_flags` 带 long、full；request.finished 新字段零值不写，`go test -run '^(TestClusterOffGolden|TestExtraOffGolden)$' ./internal/app` 通过且 `git diff --exit-code -- internal/app/testdata` 无变化；观察者对非 `long-` 的符合条件请求也挂上；救援轮的账号状态处理；试用期 `LONG_OUTPUT_ENABLED=false` 时 `long-`、`full-` 都按普通请求。诊断脚本：用 requestdb 建一个没有新列的旧库、一个新库、一个加列前后记录混在统计窗口里的库，各跑一次 tools/diag_truncation.sh，断言不报错、按旧口径与新口径都能出统计、混合时旧记录不被错分。

**app（第 6 步）**：第一轮总时长到期 → 保留内容结束；第一轮空闲期限到期 → 断点续写；正文开始后静默计时到期只结束第一轮，然后续写；aistudio 第一轮的 `Interrupt` 只结束这一轮。

**config、app（第 4 步）**：取值校验（无效值按默认启动并在管理页提示，`MAX_ROUNDS` 超出 0–8 被拒）；.env 往返；保存后下一个请求立即按新值（仿 internal/app/abnormal_finish_test.go:387 的 `TestAbnormalFinishErrorHotConfig`）；旧版页面不带字段时沿用现值；`off` 时请求、响应与日志和第 1 步之前逐字节相同；`MAX_ROUNDS=0` 不发救援轮，但仍做交出前重新生成、保留内容、`provider_finish_reason`、完成帧后误报按完成；`LONG_OUTPUT_ENABLED=false` 在第 4 步之后只关 `long-` 延长；按 4.1 的办法重新生成金样后金样测试通过；前端跑 `npm run lint` 与 `npm test`。

**Build（第 5 步）**：第 2 步测试矩阵在 `DecodeBuildStream` 与 unary 上各跑一遍；先单独测“回答已完整后断流按完成”；断流前最后一个 chunk 缺少前面 chunk 都有的 usageMetadata 或 role、随后干净 EOF 时不续写（`partial:policy_frame`，同第 2 步测试第 26 条）；第 3 步已合入时，Build 上的 `full-` 同样删标记、缺标记时发核对轮；Build 通道的未知结束原因（小写原名）不续写。

---

## 6. 风险与待实测

本机不能访问真实上游，以下几项都要上线后实测：

1. **拼接质量**：原项目 v0.3.6/0.3.7（issue #157）与 Qimen-pwa #18 都因“质量变差”回滚过。缓解：只在信号明确时触发；接缝规则；从头重写检测；每个请求最多 3 轮；试用期；质量抽查。
2. **续写提示的效果**：中文长篇角色扮演下，英文提示能否让模型无缝接着写、不寒暄、不换语言；“词中断开时重写整词”是否被遵守（看“补空格”与“词中断开”的计数比例）；原生预填充与补用户消息哪个更好，按模型比较。
3. **续写轮的前言**：第一期只观测不删。
4. **结束标记**：遵从率；全角括号比例；历史补标记后思考签名会不会报错（例如 “Corrupted thought signature”）；核对轮会不会画蛇添足；**思考里复述标记规则**（“我需要在结尾写 …”）会被展示给用户：标记字面量已删，但规则文字删不掉，实测时统计思考里出现 “completion marker”“结束标记” 的比例；第二层开启时文档写明这一点。
5. **静默断流的真实帧形态**：社区（CLIProxyAPI PR #7242）发现部分上游的“静默拦截”帧把策略提示放在正文里。AI Studio 是否有类似帧未证实，第 1 步观测。第 2 步起，断流前最后一帧形态异常的一律不续写（判定表第 21 行）。无进展护栏只拦“救援轮没有新正文”，拦不住“每轮写一点又被掐断”，不能当作这类情形的保护。
6. **OTHER 与 MALFORMED_RESPONSE 的性质**：AI Studio 页面对 MALFORMED_RESPONSE 显示 “Content blocked”，社区报告 AI Studio 的输出审核正是“整段抹掉并显示 Content blocked”，所以交出后以它结束的第一期不续写（判定表第 7a 行，第 1 节第 23 条），按第 1 步数据再定。OTHER、UNSPECIFIED 如果实际是“每轮写一点又被同一机制掐断”，由“同因重复”护栏在第二次出现时停止（异常结束续写每请求最多 1 轮），并按第 1 步数据决定是否把它移出可续写名单。
7. **ESCALATION 与 PUP_LIMITED_DISABLED 的编号**没有证实：以编号出现时落在 `provider_N`，以名称出现或走 Build 通道时为小写原名，都按判定表第 16 行如实返回。
8. **非流式总耗时**变长，可能撞上中间层超时；已设 100 秒预算（代码常量，按第 1 节第 11 条的选择定）。
9. **账号额度**：每一轮救援都计入账号每分钟窗口与日额度，高峰期救援多时会挤占新请求，可以用 `ANTI_TRUNCATION_MAX_ROUNDS` 调。
10. **酒馆用户感知**：救不回时不再弹错误提示，可能被理解为“截断更多了”。看“未救回”比例，必要时把第 1 节第 3 条改回流内错误。
11. **结尾形态指标偏高**：决定是否全局开启第二层之前人工抽查。
12. **与另一会话的冲突面**：runtime.go 不在避让清单里，但两边都可能动它，第 1、2、3、4、6 步提交前先变基。第 4 步会改集群关闭金样（新配置键进 GET/PUT /api/config 正文与 `.env`），必须按 4.1 的办法在不含集群代码的副本里重新生成。

---

## 7. 上线验证办法

### 7.1 只读诊断命令

在服务器的程序目录运行（start.sh 所在、里面有 runtime/requests.db 与 logs/ 的目录），整段复制即可。

- 账本以只读方式打开：服务运行时（`-wal`、`-shm` 都在）按只读读者打开；没有 `-wal` 时加 `immutable=1`；有 `-wal` 而没有 `-shm`（例如服务崩溃后）或只读打开失败时，复制到系统临时目录再读，程序目录不动（账本 4 GiB 起或临时目录空间不足时不复制）；临时副本用后删除，脚本中途出错或被 Ctrl+C 中断时同样删除。服务运行时，SQLite 会在共享内存文件 requests.db-shm 里登记一个读锁（任何读者都这样，服务自己也一直在写这个文件），账本本身和 `-wal` 不会变。
- 运行日志只读。账本 bodies 表开着保存时，只从请求原文里取 `"stream"` 这一个布尔值判断流式，不输出任何原文。
- 只输出按“模型 × 通道”的聚合数字，不输出正文、请求 ID、账号或错误原文。
- `HOURS` 可改统计窗口，默认 72 小时。
- 第 1 步之前：账本没有结束原因列，从运行日志 logs/aistudio2api.log 与轮转出的 .1 里的 `request.finished` 补查；日志已轮转掉的请求只能按状态粗分。“输出后失败”只能按“收到过上游首个事件”近似，流式与否只能从 Gemini 原生路径或已保存的请求原文判断，其余记为“流式与否未知”。`ABNORMAL_FINISH_ERROR` 换成的 502 单独列出，不算“输出后失败”。
- 第 1 步上线后，同一条命令会自动改用新列：按 `delivered` 判断交出后失败、按 `stream` 区分流式，并多出“结尾不完整”、请求形态与救援结果的统计。第 1 步之前写入的旧记录（新列为 -1）仍按旧口径统计，新旧记录混在统计窗口里也不会错分。
- 试用期只有带 `long-`、`full-` 的请求会被救，账本的模型列又不带前缀：每组下面另打一行“其中带 long-/full- 的请求”（第 1 步之后才有）。
- “写到客户端上限（有正文）”单列为“上限”，按设计如实返回 `length`，不算在“疑似没写完”里；交出后（有正文）以 `malformed_response` 结束的单列为“待查:Content blocked”，也不计入“疑似”；没有正文的归入“失败:没有输出”。
- `max_output_tokens` 被 `MIN_OUTPUT_TOKENS` 提高时（“300，已提高到 60000”）按提高后的值算“顶到上限”；客户端没给上限时记为“无法判断”。

```bash
HOURS=72 python3 -I - <<'PY'
import atexit, collections, json, os, re, shutil, sqlite3, sys, tempfile, time, urllib.parse
DB, LOG = "runtime/requests.db", "logs/aistudio2api.log"
HOURS = float(os.environ.get("HOURS", "72"))
try:
    open(DB, "rb").close()
except (FileNotFoundError, NotADirectoryError, IsADirectoryError):
    sys.exit("找不到 runtime/requests.db：请在服务器的程序目录（start.sh 所在目录）运行")
except OSError as error:
    sys.exit("账本读不到（%s）：请用 root 或运行服务的用户执行" % type(error).__name__)
WORK = None
def open_db():
    # 服务运行时 -wal、-shm 都在：按只读读者打开；没有 -wal 时加 immutable=1（不在程序目录新建任何文件）；
    # 有 -wal 而没有 -shm（服务崩溃后）或只读打开失败时，复制到临时目录再读，程序目录不动
    global WORK
    wal = os.path.exists(DB + "-wal")
    why = "有 -wal 而没有 -shm"
    if not wal or os.path.exists(DB + "-shm"):
        try:
            uri = "file:" + urllib.parse.quote(os.path.abspath(DB)) + "?mode=ro" + ("" if wal else "&immutable=1")
            con = sqlite3.connect(uri, uri=True, timeout=15)
            con.execute("PRAGMA query_only = ON")
            con.execute("SELECT 1 FROM requests LIMIT 1").fetchall()
            return con, ""
        except sqlite3.Error as error:
            why = "只读打开失败（%s）" % error
    size = os.path.getsize(DB) + (os.path.getsize(DB + "-wal") if wal else 0)
    WORK = tempfile.mkdtemp(prefix="diag_truncation_")
    atexit.register(shutil.rmtree, WORK, True)       # 中途出错或按 Ctrl+C 中断时同样删除临时副本
    if size >= 4 << 30 or shutil.disk_usage(WORK).free <= size * 2:
        sys.exit("账本读不出：%s；账本 %d MB，临时目录空间不足，不复制" % (why, size >> 20))
    copy = os.path.join(WORK, "requests.db")
    shutil.copyfile(DB, copy)
    if wal:
        shutil.copyfile(DB + "-wal", copy + "-wal")
    return sqlite3.connect(copy, timeout=15), why + "，改读临时副本"
con, note = open_db()
cols = {row[1] for row in con.execute("PRAGMA table_info(requests)")}
# 抗截断第 1 步之后才有的列：没有时按旧口径统计
EXTRA = [c for c in ("finish_reason", "rounds", "recovery", "tail", "stream", "delivered", "out_bytes", "req_flags") if c in cols]
since = int((time.time() - HOURS * 3600) * 1000)
rows = con.execute(
    "SELECT id, model, channel, protocol, path, status, state, first_event_ms, reply_tokens, reasoning_tokens, tool_calls, error"
    + "".join(", " + c for c in EXTRA) + " FROM requests WHERE time >= ? AND state <> 'overload_paused'"
    " AND protocol IN ('openai-chat','openai-responses','anthropic','gemini','interactions')"
    " AND (protocol <> 'gemini' OR path LIKE '%enerateContent%')", (since,)).fetchall()
NON_TEXT = ("image", "banana", "imagen", "veo", "omni", "tts", "audio", "lyria", "live", "embedding")
rows = [dict(zip(["id", "model", "channel", "protocol", "path", "status", "state", "first", "reply", "reasoning", "tools", "err"] + EXTRA, r))
        for r in rows]
rows = [r for r in rows if not any(k in (r["model"] or "").lower() for k in NON_TEXT)]
want = {r["id"] for r in rows}
# 流式与否：第 1 步之后读 stream 列（第 1 步之前写入的旧记录为 -1，按旧口径）；之前只有 Gemini 原生能从路径看出，
# 其余协议在账本 bodies 表存了请求原文时只取其中的 "stream" 布尔值
streamed = {}
for r in rows:
    if r.get("stream") in (0, 1):
        streamed[r["id"]] = bool(r["stream"])
    elif ":streamGenerateContent" in (r["path"] or ""):
        streamed[r["id"]] = True
    elif ":generateContent" in (r["path"] or ""):
        streamed[r["id"]] = False
lookup = [r["id"] for r in rows if r["id"] not in streamed and r["state"] == "failed" and (r["first"] or 0) > 0]
if lookup and {row[1] for row in con.execute("PRAGMA table_info(bodies)")} >= {"id", "request"}:
    for start in range(0, len(lookup), 500):
        part = lookup[start:start + 500]
        for rid, head in con.execute("SELECT id, substr(request, 1, 65536) FROM bodies WHERE id IN (%s)" % ",".join("?" * len(part)), part):
            match = re.search(r'"stream"\s*:\s*(true|false)', head or "")
            if match:
                streamed[rid] = match.group(1) == "true"
con.close()
if WORK:
    shutil.rmtree(WORK, ignore_errors=True)
finish, maxout = {}, {}
def limit_of(text):
    # parameters.max_output_tokens：数字；被 MIN_OUTPUT_TOKENS 提高时为“300，已提高到 60000”（取提高后的值）；客户端没给时为“默认”（无法判断）
    text = str(text or "")
    match = re.search(r"已提高到\s*(\d+)", text) or re.match(r"\s*(\d+)", text)
    return int(match.group(1)) if match else 0
for path in (LOG + ".1", LOG):                     # 旧文件在前，同一请求以新文件为准
    if not os.path.isfile(path):
        continue
    with open(path, "rb") as handle:
        for line in handle:
            if b'"request.finished"' not in line:
                continue
            try:
                req = json.loads(line).get("request") or {}
            except (ValueError, AttributeError):
                continue
            rid = req.get("id") if isinstance(req, dict) else None
            if rid in want:
                finish[rid] = str(req.get("finish_reason") or "").lower()
                maxout[rid] = limit_of((req.get("parameters") or {}).get("max_output_tokens"))
HARD = {"prohibited_content", "spii", "blocklist"}
POLICY = {"safety", "recitation", "language"}
SAVABLE = {"other", "unspecified", "malformed_function_call", "unexpected_tool_call"}
CUT = ("stream closed before finish", "协议位置", "首事件后空闲期限", "总时长上限", "等待回复超时")
def classify(r):
    fr = str(r.get("finish_reason") or finish.get(r["id"], "")).lower()
    err, state, reply = r["err"] or "", r["state"], r["reply"] or 0
    if state == "cancelled": return "取消"
    if err.startswith("AI Studio 拒绝当前输入"): return "如实:输入被拦截"
    if fr in HARD: return "如实:硬性拦截"
    if fr in POLICY: return "如实:内容策略或语言(" + fr + ")"
    if str(r.get("recovery") or "").startswith("partial"): return "疑似:救援未救回(保留内容按length)"
    if str(r.get("recovery") or "").startswith("failed"): return "疑似:救援未救回(按配置返回错误)"
    if state == "limited": return "上限:写到客户端上限(有正文,按设计如实length)" if reply > 0 else "疑似:达到上限(只有思考)"
    if state == "failed":
        if err.startswith("AI Studio 异常结束生成且没有输出"): return "失败:异常结束且没有输出(ABNORMAL_FINISH_ERROR)"
        # 第 1 步之后按 delivered 列（已向客户端交出正文、思考或调用）；之前的旧记录（-1）与没有这一列时只能按“收到过上游首个事件”近似
        known = r.get("delivered") in (0, 1)
        after = bool(r["delivered"]) if known else (r["first"] or 0) > 0
        if after:
            mode = {True: "流式", False: "非流式,内容丢弃"}.get(streamed.get(r["id"]), "流式与否未知")
            return "疑似:%s后失败(%s)" % ("交出内容" if known else "首事件", mode)
        return "失败:没有输出" + ("(断流/期限)" if any(m in err for m in CUT) else "")
    if state == "blocked":
        if fr in SAVABLE: return "疑似:异常结束(" + fr + ")"
        if fr == "malformed_response": return "待查:Content blocked(malformed_response)" if reply > 0 else "失败:没有输出(malformed_response)"
        return "如实:其他结束(" + fr + ")" if fr else "待查:上游中止(日志已轮转,原因不明)"
    if reply == 0 and (r["tools"] or 0) == 0: return "疑似:只有思考没有正文" if (r["reasoning"] or 0) > 0 else "疑似:空回复"
    if r.get("tail") in ("open", "fence", "tag"): return "疑似:正常结束但结尾不完整(tail=%s)" % r["tail"]
    return "正常"
groups = collections.defaultdict(collections.Counter)
lengths = collections.defaultdict(list)
capped, unknown_cap, flagged = collections.Counter(), collections.Counter(), collections.defaultdict(collections.Counter)
outcomes, triggered = collections.defaultdict(collections.Counter), collections.defaultdict(collections.Counter)
trial = collections.defaultdict(collections.Counter)
for r in rows:
    key = (r["model"] or "?", r["channel"] or "-")
    kind = classify(r)
    groups[key][kind] += 1
    if kind in ("正常", "上限:写到客户端上限(有正文,按设计如实length)"):
        lengths[key].append(r["reply"] or 0)
    m = maxout.get(r["id"], 0)
    if m:
        if (r["reply"] or 0) + (r["reasoning"] or 0) >= 0.95 * m:
            capped[key] += 1
    else:
        unknown_cap[key] += 1
    flags = [f for f in str(r.get("req_flags") or "").split(",") if f]
    for flag in flags:
        flagged[key][flag] += 1
        if kind.startswith("疑似"):
            flagged[key][flag + "且疑似没写完"] += 1
    if "long" in flags or "full" in flags:       # 试用期只有带 long-、full- 的请求会被救：单独计数，便于前后对比
        trial[key]["n"] += 1
        trial[key]["suspect"] += kind.startswith("疑似")
    if r.get("recovery"):
        outcome, _, triggers = str(r["recovery"]).split(";")[0].partition(":")   # 去掉“;标志”
        outcomes[key]["结果=" + outcome] += 1
        for trigger in filter(None, triggers.split(",")):
            triggered[key]["原因=" + trigger] += 1
def pct(values, p):
    values = sorted(values)
    return values[min(len(values) - 1, int(round((len(values) - 1) * p)))] if values else "-"
total = sum(sum(c.values()) for c in groups.values())
print("统计窗口：最近 %g 小时；文本生成请求 %d 个（不含图片、语音、视频、Omni 模型与过载刹车拒绝）；运行日志里查到结束原因的 %d 个%s"
      % (HOURS, total, len(finish), "" if finish or "finish_reason" in EXTRA else "（运行日志里没有这些请求，异常结束只能按状态粗分）"))
if note:
    print("账本：" + note)
print("账本已有抗截断观测列：" + (", ".join(EXTRA) if EXTRA else "没有（第 1 步之前，按旧口径统计；流式与否只能从 Gemini 路径或已保存的请求原文判断）"))
print("“疑似”= 可能没写完、属于可救范围；“如实”= 上游给了明确理由，按设计如实返回，不救；“上限”= 写到客户端给的长度上限，"
      "按设计如实返回（需要更长时用 long-），不算在“疑似没写完”里；“待查”= 原因不明或疑似审核，不计入“疑似”；“失败:没有输出”不算截断。")
for key, counter in sorted(groups.items(), key=lambda kv: -sum(kv[1].values())):
    n = sum(counter.values())
    suspect = sum(v for k, v in counter.items() if k.startswith("疑似"))
    print("\n%s [%s]  请求=%d  疑似没写完=%d（%.1f%%）" % (key[0], key[1], n, suspect, suspect * 100.0 / n))
    print("  " + "，".join("%s %d" % kv for kv in counter.most_common()))
    v = lengths[key]
    print("  可见正文 token：P50=%s P90=%s P99=%s 最大=%s；输出(正文+思考)顶到客户端上限 95%% 以上=%d（上限无法判断的 %d 个）"
          % (pct(v, .5), pct(v, .9), pct(v, .99), max(v) if v else "-", capped[key], unknown_cap[key]))
    if trial[key]:
        t = trial[key]
        print("  其中带 long-/full- 的请求：请求=%d 疑似没写完=%d（%.1f%%）" % (t["n"], t["suspect"], t["suspect"] * 100.0 / t["n"]))
    if flagged[key]:
        print("  请求形态：" + "，".join("%s %d" % kv for kv in sorted(flagged[key].items())))
    if outcomes[key]:
        print("  抗截断处理（按请求）：" + "，".join("%s %d" % kv for kv in outcomes[key].most_common())
              + ("；触发原因（按次数）：" + "，".join("%s %d" % kv for kv in triggered[key].most_common()) if triggered[key] else ""))
PY
```

这条命令已用按 requests 表真实结构（取自 internal/requestdb/requestdb.go 的建表语句）建的夹具账本与夹具运行日志跑通：第 1 步新列存在与不存在两种情况；加列前后的记录混在统计窗口里（旧记录的 `stream`、`delivered` 为 -1）；服务运行中（`-wal`、`-shm` 都在）；有 `-wal` 而没有 `-shm`（改读临时副本、临时目录用后删除）；读临时副本时查询出错（临时副本照样删除）；找不到账本；`max_output_tokens` 为“300，已提高到 4000”与“默认”；流式断流按真实访问日志记为 500、504；`recovery` 带 `;标志`；`req_flags` 带 long、full。程序目录在没有 `-wal` 时逐字节不变；服务运行时只有 `-shm` 的读锁登记会变。输出里没有请求 ID、账号与错误原文。

**怎么读**：

- “疑似:首事件后失败”“疑似:交出内容后失败”“疑似:异常结束(other/unspecified/malformed_function_call 等)”多：第一层的收益最大。其中“非流式,内容丢弃”是今天连半截都拿不到的；“流式与否未知”在第 1 步之前无法再细分。
- “疑似:只有思考没有正文”“疑似:达到上限(只有思考)”多：思考耗尽重发有用；也可以检查客户端是否恒发最高思考强度。
- “上限:写到客户端上限(有正文,按设计如实length)”多，并且“顶到上限”多：建议这些用户用 `long-`，或者考虑第 1 节第 7 条。
- “待查:Content blocked(malformed_response)”：交出后以 `MALFORMED_RESPONSE` 结束的，第一期不续写；看它的数量和集中在哪些模型，再决定第 1 节第 23 条。
- “如实:硬性拦截”“如实:内容策略或语言”：按设计不救，只供了解占比。
- “失败:异常结束且没有输出(ABNORMAL_FINISH_ERROR)”：交出前重新生成用完仍异常结束，不属于本方案的交出后救援。
- “可见正文 token”的分位数若在 8192、32768、65536 附近扎堆，说明碰到了上游的单轮上限。
- “请求形态”（第 1 步之后）：`functions且疑似没写完` 多，说明值得考虑把 `ANTI_TRUNCATION_TOOLS` 打开。
- “其中带 long-/full- 的请求”（第 1 步之后）：试用期看这一行的前后变化，整体比例基本不会变。
- “抗截断处理”（第 2 步之后）：前半段按请求计，`结果=partial`（加上非流式按配置报错的 `结果=failed`）的占比是“未救回率”；后半段“触发原因”按次数计，是哪类截断最多。

### 7.2 上线后看哪些日志

1. **管理页 → 运行日志**，按请求展开时间线，搜索：
   - `自动续写 | 第`：每一轮的方式、结束原因、输出量、下一步；
   - `抗截断 |`：最终结果（已救回、未救回、救援轮被上游拦截、不续写：…）；
   - `接缝处理`：规则与字节数。“补空格”很多、或者出现“续写轮从头重写，已放弃”时，要看提示是否需要调整；
   - `开头疑似前言`：续写提示是否被遵守；
   - `客户端还没收到内容，同账号重新生成`：其中“空回复”“只有思考”的次数；
   - `回答已完整（完成帧 stop），之后流尾报错`：判定表第 15 行的频率；
   - `正文中间出现结束标记`：第二层误写的频率；
   - `断流前最后一帧`：判定表第 21 行的依据，看形态异常的比例。
2. **请求详情卡**：救援标签与结尾形态。
3. **诊断命令**：上线前跑一次留作基线；试用期（第 2、3 步）只看“其中带 long-/full- 的请求”那一行，全局开启（第 4 步）后再看整体；对比“疑似没写完”的比例与 `结果=partial` 的比例。
4. **质量抽查**：从 `recovery=recovered:*` 的请求里抽 10–20 个，看接缝处是否通顺。账本 bodies 表开着保存时可以看原文；只在自己的服务器上看，不外传。社区有两个因质量回滚的先例，这一步不能省。

### 7.3 试用建议

- 第 2、3 步上线后，先让少数用户用 `long-`、`full-` 跑几天。
- 第 4 步默认改为 `signal` 之前，用诊断命令确认“未救回率”和质量抽查都可以接受。
- 要打开 `marker` 全局模式，至少在常用的 3 个模型上实测：标记遵从率（`原因=marker` 占比低于 10% 为宜）；核对轮里“只回标记”的比例；思考里复述标记规则的比例。

---

## 8. 参考资料

官方与协议：

- Gemini API 长解码（CONTINUATION 与 continuation_token）：https://ai.google.dev/gemini-api/docs/generate-content/long-decode
- Gemini API generateContent 参考：https://ai.google.dev/api/generate-content
- Gemini API 安全设置：https://ai.google.dev/gemini-api/docs/safety-settings
- Gemini v1beta proto（FinishReason、BlockedReason）：https://raw.githubusercontent.com/googleapis/googleapis/master/google/ai/generativelanguage/v1beta/generative_service.proto
- google-genai Python 类型定义（`stream_function_call_arguments`、`partial_args` 只在 Vertex 支持；`continuation_token`）：https://github.com/googleapis/python-genai
- Vertex 内容过滤配置：https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/capabilities/configure-safety-filters

问题报告与讨论：

- python-genai #782（思考预算不被遵守、正文为空）：https://github.com/googleapis/python-genai/issues/782
- python-genai #2062（思考与正文共用输出预算）：https://github.com/googleapis/python-genai/issues/2062
- js-genai #1619（长参数导致 MALFORMED_FUNCTION_CALL，建议大段内容作为普通文本输出）：https://github.com/googleapis/js-genai/issues/1619
- SillyTavern #6161（前端不读 finishReason）：https://github.com/SillyTavern/SillyTavern/issues/6161
- CLIProxyAPI PR #7242（流中途的策略提示帧）：https://github.com/router-for-me/CLIProxyAPI/pull/7242
- Qimen-pwa PR #18（续写拼接质量问题后回滚）：https://github.com/kth2/Qimen-pwa/pull/18
- ag2 PR #3560（官方自动续写的计费与行为）：https://github.com/ag2ai/ag2/pull/3560
- Google AI 开发者论坛：Gemini 4 Argon 只有思考的 MAX_TOKENS：https://discuss.ai.google.dev/t/gemini-4-argon-thought-only-max-tokens-with-preserved-signatures-including-thinkinglevel-low/198148
- Google AI 开发者论坛：STOP 但代码被截断：https://discuss.ai.google.dev/t/gemini-3-1-pro-preview-truncated-responses-code-with-finishreason-stop-in-ai-studio/136758
- Google AI 开发者论坛：大段参数导致 MALFORMED_FUNCTION_CALL：https://discuss.ai.google.dev/t/getting-finishreason-malformed-function-call-when-function-calling-arugments-contain-large-amount-of-text-content/69488
- lobe-chat 讨论 #2655（中间层导致的断流）：https://github.com/lobehub/lobe-chat/discussions/2655

社区抗截断实现（只读、只引用）：

- gcli2api 旧版（`[done]` 结束标记 + 续写）：https://raw.githubusercontent.com/bungphe/gcli2api/master/README.md
- gcli2api 新版（合成工具 `emit_answer`）：https://github.com/Intorain/gcli2api/commits/master/src/converter/anti_truncation.py
- Helix Gateway（原 Antigravity-anti-truncation-gateway）：https://github.com/Xeltra233/Antigravity-anti-truncation-gateway
- vertex-streaming-anti-truncation：https://github.com/ken050210/vertex-streaming-anti-truncation/tree/main/src
- gemini-anti-truncation（上一项的分支）：https://github.com/fatsnk/gemini-anti-truncation
- vertex2openai：https://github.com/qyh9527/vertex2openai/tree/main/app
- ST-Gemini-Reply（酒馆插件，工具 `output_reply`）：https://github.com/ShirahaTobisa/ST-Gemini-Reply
- momiao-gemini-transport（酒馆插件）：https://github.com/cy4268/momiao-gemini-transport
- uncut-bridge：https://github.com/meowmana/uncut-bridge
- 原项目 Mag1cFall/AIStudio2API（REPLY_TOOL、部分正文续写与回滚）：https://github.com/Mag1cFall/AIStudio2API/releases ，issue #157：https://github.com/Mag1cFall/AIStudio2API/issues/157 ，issue #92：https://github.com/Mag1cFall/AIStudio2API/issues/92 ，issue #227：https://github.com/Mag1cFall/AIStudio2API/issues/227

中转与客户端源码：

- new-api 重试判定 `DecideRelayRetry`（2xx 一律不重试）：https://github.com/QuantumNous/new-api/blob/main/service/relay_error.go
- SillyTavern：public/scripts/openai.js（流内每条数据调用 `tryParseStreamingError`，遇 `data.error` 弹提示并抛出）、public/script.js（抛出后 `onErrorStreaming`，返回已收到的文字；Auto-Continue 的 `shouldAutoContinue` 只比较消息长度）：https://github.com/SillyTavern/SillyTavern

本仓库内：docs/protocol.md 的“客户端还没收到内容时重新生成”“函数调用之后上游结束生成”“自动续写（long- 前缀）”各节；internal/aistudio/continuation.go 文件开头说明。

---

## 附：评审意见处理

两路评审共 29 条（可行性 13 条、产品 16 条）。逐条核实了代码与资料，处理如下。

### 可行性评审

1. **诊断命令把流式中途失败全部归为“非流式,内容丢弃”**（中）——**基本成立，一处建议不采纳**。核实：middleware.go:336-339 与 :876-877 确实用失败码覆盖 200；`'tag'` 原先没有定义；“已提高到 N”会让 `int()` 抛错；有 `-wal` 无 `-shm` 没处理；ABNORMAL 502 会被算成输出后中断。处理：账本加 `stream`、`delivered`、`out_bytes` 列（3.12）；第 1 步之前只用 Gemini 路径与 bodies 原文里的 `"stream"` 布尔值判断流式，其余记“流式与否未知”，不再按状态码猜；ABNORMAL 502 按错误文案单独列出；解析“已提高到 N”，没给上限的记“无法判断”；定义 `tag`；补上复制到临时目录的分支，并用真实失败码（500、504、502）重新造数据验证（7.1）。**不采纳**“输出后的判定加上 reply_tokens+reasoning_tokens>0”：失败请求没有用量事件（Generate 出错时只发错误事件，generate.go:1086-1089；forwardEvents 的 usage 只来自用量事件，runtime.go:8404），账本的这两列都是 0，加上这个条件会把全部中途失败算成“没有输出”。改为第 1 步的 `delivered` 列。
2. **思考耗尽重发与剩余额度护栏矛盾**（中）——**成立**。continuation.go:551 确实把思考计入已输出。处理：思考耗尽重发不受剩余额度护栏限制，输出上限取第一轮上限，重发后总上限改为“已输出 + 第一轮上限”；用量超过客户端上限列为拍板（第 1 节第 8 条）；测试第 5 条断言确实发出重发并核对用量。
3. **`long-` 官网续写（能力码 91）的救援缺前提**（中）——**成立**。continuation.go:620、:605、:610、:371 属实；官网续写轮本来不带提示。处理：选评审的方案（2），第一期官网续写计划不做交出后救援，只做“救不回保留内容”（3.6.5，判定表第 22 行）；这些模型的试用数据从 `full-` 请求拿（3.2.3）；拍板第 20 条。
4. **补用户消息方式下拉丁文字接缝缺空格**（中）——**成立**。原生预填充名单（prefill.go:26-36）只有少数模型，属实。处理：原生预填充优先（已是现行规则）；续写提示改为“词中断开时把整个词重写一遍”，让规则 3 确定地去重；新增规则 5“补空格”（只在补用户消息方式、未闭合栅栏外、字母接字母时）；规则比对前剥掉开头空白；日志计数“补空格”；测试补英文接缝用例（3.6.2、3.7）。
5. **表 3.3 说带 Google 内置工具可以续写，与代码相反**（低）——**成立**（continuation.go:233-235）。处理：沿用现有规则，带 Google 内置工具时只做交出前处理与“救不回保留内容”（3.3），拍板第 6 条。
6. **浏览器无回应与流尾 504 同租约连续救援多半白等**（低）——**成立**（runtime.go:8023、protected.go:479、regenerate.go:221-225）。处理：504 不续写、直接体面结束；浏览器无回应每请求最多 1 轮（判定表第 11、12 行）。
7. **结束标记过滤误删合法正文、漏认改写写法**（低）——**成立**。处理：只在标记独占一行且之后只剩空白时删除；中间出现原样保留并记日志；跟踪栅栏；识别 `**`、反引号包裹、`\[\[END\]\]` 转义、句点结尾；“栅栏内只有标记”与“最后一个代码块最后一行”按结尾处理；补切块测试（3.5.2，第 3 步测试第 2–3 条）。
8. **接缝与护栏边界**（低）——**成立**。处理：无进展按去掉空白后判断；规则比对前剥掉开头空白，命中时一并丢弃、未命中时原样保留；规则 4 改为只与本条回复开头比对（3.4、3.7）。
9. **判定表第 13 行复用 TrailingError 的“函数调用之后”文案**（低）——**成立**（request_logging.go:20、:33-36，runtime.go:8552-8565，decoder.go:256-258，protocol.md:730、:748，stream_break_test.go:275）。处理：新错误类型 `CompletedTrailerError`，独立前缀与 WARN，app 侧分支，账号状态经 settleStreamError；4.1 补上 decoder.go、request_logging.go、runtime.go、protocol.md 两处、相关测试与 diag_regen.sh。
10. **通用化后每个请求多一行 RoundEnd；空回复重新生成碰 mayRegenerate 陷阱**（低）——**成立**（continuation.go:780、:492；abnormal_finish.go:61-63）。处理：非 `long-` 请求只在 Next 为真或 round>0 时报告；新增独立的“空回复可重新生成”判定，`mayRegenerate` 改为接收本轮输出，不改 `regenerableFinish`；补 `ABNORMAL_FINISH_ERROR` 测试（3.4 末尾、3.15，测试第 9、23 条）。
11. **思考耗尽重发的两个边界**（低）——**成立**（firstEventDeadline.start 在已启动时不重新起算，runtime.go:7768；续写轮在原始 ctx 上发送）。处理：断流且只交出思考时按原思考配置重发；D=否时走 Generate 的重新生成路径（新原因“只有思考”），首事件计时与 StreamStartHold 按现有规则（判定表第 3、4、10 行）。
12. **带函数声明默认不救：覆盖面无法观测、口径与表内部矛盾**（低）——**成立**（requestdb.go:104-111 无此列；protocol.md:991）。处理：账本加 `req_flags`；按实际发往上游的函数声明判断，`tool_choice=none` 不算；3.3 表改为自上而下优先并写明 required 一行“不适用”；`TOOLS=false` 时也做“救不回保留内容”（本轮没有交出调用时）。
13. **几处小的事实与引用错误**（nit）——**成立**。处理：`language` 的对外映射改正（2.1、2.2）；引用改为 continuation.go:229-231；删掉“官网续写轮提示换成 ContinuationPrompt”；diag_regen.sh 补进 4.1；救援轮时长改为不重算总时长（3.9）；浏览器无回应在交出前换号、交出后最多续 1 轮的取舍写进 2.1 第 4 行与判定表第 11 行。

### 产品评审

1. **“救不回按 length 正常返回”让酒馆看不到失败提示、new-api 不再换渠道重试**（高）——**成立**。核实：SillyTavern openai.js 对流内每条数据调用 `tryParseStreamingError`，遇 `data.error` 弹提示并抛出，script.js 抛出后保留已收到的文字；new-api `DecideRelayRetry` 对 2xx 直接停止重试（经源码核实）。处理：拆成流式与非流式两条拍板（第 1 节第 3、4 条）；非流式新增配置 `ANTI_TRUNCATION_NONSTREAM_FAILURE`；救不回时附 `provider_finish_reason`；文档写明酒馆不显示结束原因、要看请求卡片的“未救回”标签（3.11）。
2. **救援轮套用 long- 期限规则，占号数小时、排空超时被放大**（中）——**成立**（continuation.go:116-127，generate_context.go:41、:53，resend_admission.go:205-225，worker_drain.go:337-343）。处理：救援轮不重算总时长；只有空闲期限（与第 6 步静默）算可续写，总时长与绝对总时长到期直接体面结束；只有救援的请求不 `markLongOutputLocked`；补测试（3.9，测试第 13 条）。
3. **思考耗尽重发与护栏矛盾、用量超过 max_tokens**（中）——**成立**，与可行性第 2 条合并处理。
4. **流尾 504 同账号断点续写**（中）——**成立**，与可行性第 6 条合并处理；触发码单列 `timeout`。
5. **结尾形态把酒馆角色扮演的常见结尾误判为停在句中**（中）——**成立**。处理：`end` 加入 `*`、`~`、`」』】》）`、`—`、emoji、`>`；定义 `tag`（未闭合的自定义标签）；写明指标偏高，决策前人工抽查（3.12，拍板第 12 条）。
6. **试用期没有关闭开关，而且改变现有 long- 行为**（中）——**成立**。处理：采用评审的方案（a），试用期 `LONG_OUTPUT_ENABLED=false` 同时关掉 `long-` 与 `full-` 的第一层和第二层（3.2.3）。
7. **第 7 节漏了几项需要拍板的取舍**（中）——**成立**。处理：补进第 1 节第 4、8、9、11 条与第 3 条中的 `provider_finish_reason`。非流式时间预算推荐 100 秒，与评审建议的 80 秒略有不同：Cloudflare 的读超时是 100 秒，nginx 默认 60 秒只管它与 new-api 之间、通常可调；用户可以选“不设上限”。
8. **救不回的结束原因与真正写到上限无法区分**（低）——**成立**（api/generate.go:427-436）。处理：结束事件加 `ProviderReason`，各格式写进 `provider_finish_reason`，Gemini 写 finishMessage（3.10）；4.1 的“不需要改 api 写出函数”随之更正。
9. **结束标记和注入规则从可见思考里漏给用户**（低）——**部分成立**。处理：思考里用同一识别器删掉标记字面量；风险表补“思考里复述标记规则”并在实测时统计；文档写明。复述规则的文字删不掉，只能观测（3.5.2、第 6 节第 4 条）。
10. **“带函数声明默认不续写”影响开了 MCP 的聊天客户端；MALFORMED_FUNCTION_CALL 覆盖说法偏乐观**（低）——**成立**。处理：拍板第 5 条写明受影响的客户端；救不回保留内容与续写拆开；更正 2.1 第 9 行与 2.5 的覆盖说法。
11. **从头重写检测误伤内容本身有重复的回复**（低）——**成立**，与可行性第 8 条合并：只与回复开头比对，补反例测试。
12. **续写轮的前言既没有缓解也没有观测**（低）——**成立**。处理：第一期只观测，写日志并在 recovery 加 `preamble` 标志（3.7）。
13. **方案 B 的伪流式没有分析超时链路**（低）——**部分成立**。补了 2.4.1 的超时分析。更正一处：Responses 提交响应头时已写出 `response.created`，静默满 30 秒发 `response.in_progress` 数据事件（responses.go:877-884、:909-912），中转后面的零字节窗口最长约 30 秒，不算长；真正长时间零字节的是 Interactions（只有 `: ping`）与扣住响应头的最长 50 秒。实验开关只对有数据型心跳的入口开放（拍板第 1 条）。（第二轮评审后，方案 B 不做，也不再作为实验开关提供。）
14. **流中途的策略提示帧会被当作正文并续写**（低）——**部分成立**。规则先写好（判定表第 21 行，不续写、按 `content_filter` 如实结束），第 1 步观测断流前最后一帧的字段形态。但不能直接按“没有 role、没有 finishReason”判断：AI Studio 是否有这种帧未证实，Playground 的帧是数组编码，形态与社区报告的 JSON 帧不同，所以证实之前不启用。（第二轮评审改为：第 2 步起按“与本轮前面正文帧相比形态异常就不续写”生效，不等证实；证实后再改为按 `content_filter` 如实结束。）
15. **LANGUAGE 的对外映射写错**（nit）——**成立**，已更正（2.1、2.2）。
16. **配置项还能再少**（nit）——**成立**。标记做成代码常量；写清 `MAX_ROUNDS=0` 与 `off` 的区别（3.2.1）。因为产品第 1 条需要非流式失败方式的配置，总数仍为 4 个。

### 第二轮评审（文档复查）

四路复查共 55 条（代码核对甲 13 条、代码核对乙 15 条、安全边界 11 条、用户视角 16 条）。逐条回到代码与文档核实，都成立。除用户视角第 8 条没有照改（改用标注，理由见该行）外都已改；代码核对乙第 11 条、用户视角第 7 条的改法与建议不同，理由也写在该行。

代码核对甲：

1. 带 Google 内置工具的请求标“结束标记 ✔”，缺标记会发核对轮，等于交出后续写（重要）→ 已改：3.3 表该行结束标记改为 ✘，判定表第 2 行补“请求不带 Google 内置工具”，3.5.1 第 3 条、第 1 节第 6 条同步。
2. 接缝规则 3 剥掉开头空白后再比对，会把 `went to the` + ` theater` 拼成 `went to theater`（重要）→ 已改：规则 3 只在补用户消息方式、新一轮开头没有空白时适用，3.7 开头写明规则 3、5 看剥空白之前的开头；补反例测试（第 5 节第 2 步第 20 条）。
3. 期限阶段只能靠比对中文文字区分（重要）→ 已改：3.4“可续写的错误”新增 `RoundDeadlineError{Stage}`，4.1 的 continuation.go、generate_context.go、runtime.go、long_output.go 四处写明按阶段传入；测试第 13 条改为按 Stage 断言。
4. 判定表第 13、14 行与第 1 节第 10 条没写“第 1 轮要到第 6 步才生效”（重要）→ 已改：两行条件、第 1 节第 10 条、3.9 都写明第 2–5 步只对第 2 轮起有效，第 1 轮在第 6 步之前照旧报错。
5. `unspecified` 混进了“读不出的结束原因”（重要）→ 已改：与安全边界第 5 条合并处理，3.4 新增“`unspecified` 的口径”，读不出的按第 16 行如实结束，加 `Event.FinishUnreadable`；2.1 第 8 行同步；补测试第 25 条。
6. 工具包裹仍留作“坚持就做实验开关”，而它宣称的收益就是躲外审（重要）→ 已改：0.4 第 3 条、第 1 节第 1 条、2.4.1 结论、4.2 末尾都改为“不做，也不提供实验开关”；附录第一轮产品第 13 条加注。
7. 过载护栏两处口径不一致，`AllowSameAccountResend()` 的语义也写错（次要）→ 已改：3.4 护栏、3.9、3.15 统一为“本轮以模型过载结束且策略不允许同号重发才不救”，并写明 Committed、排查与指定账号时恒为真、功能关闭时不挂。
8. D 的定义漏了“隐藏思维链下带签名的思考会交出”（次要）→ 已改：D 的定义与判定表第 4 行措辞；补测试第 27 条。
9. 判定表有未覆盖的组合（有 T 缺标记、核对后仍缺标记、救援轮 R 恒为 0）（次要）→ 已改：第 1 行条件补齐，R 的定义写明在丢弃思考之前统计；第 3 步测试第 5 条补“以函数调用结尾不核对”。
10. 第 17 行没说救援轮输入拦截为 other、unspecified 时怎么映射（次要）→ 已改：第 17 行写明必须按内容拦截映射，不能落到 `stop`；4.1 api 行与 api 测试同步。
11. 浏览器无回应后 Worker 已被标记不可用，续写要等重建（次要）→ 已改：判定表第 11 行与第 1 节第 9 条写明代价；救援轮在同一租约里怎样经重建后的浏览器发送，本次没有逐行核实，写成“实现前先用测试确认”。
12. 交出前因结束原因重新生成需要随机后缀，现状表没写前提（次要）→ 已改：0.2 表、2.1 第 9 行、判定表第 5 行。
13. 几处行号错开（次要）→ 已改：api/generate.go:37、long_output.go:40-52、continuation.go:230-232、continuation.go:313-332。

代码核对乙：

1. 结束标记在 Build、Interaction 分叉之前注入，`full-` 落到 Build 时用户会看到 `[[END]]`（阻断）→ 已改：3.5.1 写明只在 `!build && !interaction` 时注入；3.2.2、3.3 写明 `full-` 与 `long-` 一样先选 Playground、不做 Build 试探；4.1 的 generate.go、runtime.go、build.go 行，4.2 第 3、4 步，第 3 步测试第 1 条同步。
2. 新配置键会改集群关闭金样，而金样在避让清单里、只能在不含集群代码的副本里重新生成（阻断）→ 已改：4.1 加金样一行（标避让，写明重新生成的办法），4.2 第 4 步与第 6 节第 12 条同步。
3. 配置热更新链路漏了文件，lifecycle.go 的用途写错（重要）→ 已改：4.1 加 api/admin.go 的 `RuntimeConfig`、runtime.go:193 的启动时应用、web/src/i18n.ts；lifecycle.go 改为 `sameDataConfig`；app/admin.go 写明 `UpdateRuntimeConfig` 与 `runtimeConfigDTO`。
4. docs/development.md 与 README 的改动没有标避让（重要）→ 已改：4.1 开头与文档行写明这些文件（含 docs/handoff.md）的改动先记在本文档、第 4 步一并写入；4.2 各步“碰避让清单”一栏同步。
5. 100 秒预算写成“可调”，却没有对应配置（重要）→ 已改：选“不做成配置”，3.2.1、第 1 节第 11 条、第 6 节第 8 条统一写成代码常量。
6. 解码与重新生成层的新行为没有按请求开关，与“off 逐字节相同”“试用期只对前缀请求生效”矛盾（重要）→ 已改：3.2.3、4.1 decoder.go 与 regenerate.go 行写明按 `AntiTruncation.Mode` 开关；补测试第 28 条。
7. 第 1 步文件清单不全，也没要求新字段零值不写（重要）→ 已改：4.1 补 decoder.go、long_output.go、流中断日志位置、api/admin.go 的 `AccessLog`；3.12 与 4.2 第 1 步写明 omitempty、金样不变。
8. 第 6 步漏了 aistudio/continuation.go，测试第 13 条把第 6 步的用例放进了第 2 步（重要）→ 已改：4.1 加第 6 步的 continuation.go 行；测试第 13 条拆开，第一轮的期限用例移到“app（第 6 步）”。
9. 没有第 4 步的测试（重要）→ 已改：第 5 节新增“config、app（第 4 步）”一组，第 1 步补诊断脚本在旧库、新库、混合库上的测试。
10. “复用前缀会污染 diag_regen.sh 的统计”不成立（次要）→ 已改：3.12 第 8 条与 3.14 改写，diag_regen.sh 只需在 limited 分支按 recovery 区分。
11. 过载护栏 3.4 与 3.9 不一致（次要）→ 已改：与代码核对甲第 7 条合并处理。没有采用“任何原因都停”的较严口径：现有代码只在过载时查这个策略，其他中断照旧同号重发，救援与它保持一致。
12. Interactions 没有 `provider_finish_reason` 字段（次要）→ 已改：3.10 结束原因表加 Interactions 一列，4.1 api 行写明沿用 `interactionStatus`、不加字段。
13. 几处位置写错或漏列（次要）→ 已改：`ContinuationProgress` 移到 continuation.go 行；`AccessLog` 改在 api/admin.go；`beginLongRound` 改为 generate_context.go:586；abnormal_finish.go 写明 aistudio 包；补 model_fallback.go:550 与 `lookupLongPublicModel`；types.go 加 `EndMarker`；用量页写明第一期不做。
14. 待调整的现有测试列得不全（次要）→ 已改：4.1 末尾的测试清单补 continuation_admission_test.go:336、continuation_merge_test.go:21、long_output_test.go 的条数断言与第 4 步金样测试。
15. 变基要求前后不一，门禁漏了 gofmt、lint、前端测试与金样检查（次要）→ 已改：4.1 开头与第 6 节第 12 条统一为改 runtime.go 的第 1、2、3、4、6 步（第 3 步也要改选号）；4.2 门禁写全。

安全边界：

1. 策略提示帧要等证实才拦，之前会被当成断流续写（阻断）→ 已改：判定表第 21 行改为第 2 步起“与本轮前面正文帧相比形态异常就不续写”，证实后改为按 `content_filter` 结束；3.14、3.16、第 6 节第 5 条、4.2 第 2 步的依赖、附录第一轮产品第 14 条同步；补测试第 26 条。
2. `MALFORMED_RESPONSE` 在页面上显示 Content blocked，很可能是输出侧审核，却被当成可续写（阻断）→ 已改：交出后第一期不续写（判定表新增第 7a 行），0.2 表单列一行，第 1 节新增第 23 条，2.1 第 9 行、2.5、2.6、3.10、3.16、第 6 节第 6 条、测试第 3 条同步；7.1 命令把它移出“疑似”，单列“待查:Content blocked”。
3. 工具包裹留作实验开关（重要）→ 已改：与代码核对甲第 6 条合并处理。
4. 明确拦截名单漏了解码器保留的未知小写名称（重要）→ 已改：判定表第 16 行改为“可续写名单以外的一切”，并列出未知名称、写明不走“救不回按 length”；3.4 新增“可续写名单（白名单）”；0.4 第 4 条、2.1 第 13 行、3.16、第 6 节第 7 条、测试第 4 条同步。
5. `unspecified` 混进了读不出的结束原因（重要）→ 已改：与代码核对甲第 5 条合并处理。
6. “无进展护栏会拦下”的说法与护栏定义矛盾（重要）→ 已改：护栏新增“同因重复”（异常结束续写每请求最多 1 轮），第 6 节第 5、6 条改写；测试第 12 条补用例。
7. 第 4 步配置接线与金样、第 1 步零值省略（重要）→ 已改：与代码核对乙第 2、3、7 条合并处理。
8. 3.10“救援轮被拦截”一律写成 content_filter，与 2.2 的现有映射冲突（次要）→ 已改：3.10 该行与 3.11 第 2 行改为按 2.2 的映射。
9. 没写救援轮不得改动安全阈值（次要）→ 已改：3.6.1、3.6.4 的构造写明其余字段逐字节相同、不改安全阈值；测试第 11 条覆盖。
10. Gemini 救不回的新文案没定放在哪、没要求关键词测试（次要）→ 已改：3.10 写明定义为 api 包常量、放在 `setGeminiFinish` 旁、优先于上游 finishMessage，并加关键词测试。
11. 临时副本在中途出错或中断时会留在临时目录（次要）→ 已改：7.1 命令在建临时目录后立即用 `atexit` 登记删除，说明同步；用“有 -wal 没有 -shm、查询出错”的夹具复跑，临时目录不再残留（旧命令会残留整份副本）。

用户视角：

1. 第 1 步之前的旧记录 `stream`、`delivered` 会被当成 0，混在统计窗口里时错分（重要）→ 已改：3.12 两列默认 -1（旧记录为未知），4.1 migrate.go 行写明；7.1 命令按 0/1 才算已知；用加列前后混合的夹具复跑，旧记录回到旧口径。
2. 试用期请求在诊断里分不出来（重要）→ 已改：`req_flags` 加 long、full；7.1 每组多打一行“其中带 long-/full- 的请求”；0.5、7.1、7.2 第 3 条同步。
3. 100 秒预算写成可选却不是配置（重要）→ 已改：与代码核对乙第 5 条合并处理。
4. 第 17 条题目与答案矛盾，“救过才改”的说法不准，3.10 与 0.2 的拦截映射不对（重要）→ 已改：第 1 节第 17 条重写，2.2 末段改为“按规则该救、最后没补完”，3.10 与 0.2 最后一行同步。
5. 酒馆的第三方防截断插件其实是工具包裹（重要）→ 已改：0.3 第二种分为“自动继续”与“第三方插件”两类。
6. 第 0、1 节的英文代码和术语没有解释（重要）→ 已改：0.1 末尾加“本文常用的几个词”。
7. 第 1 节多条用实现术语（次要）→ 已改：第 5、6、9、10、20、22 条按建议改为白话；第 1 条没有照建议保留实验开关，按安全边界改为不做。
8. 第 1 节应合并成约 13 条（次要）→ 不改编号：全文与附录有十多处按条号引用，合并容易引错；改为在第 1 节开头标出必须看的 8 条，并把第 10、14 条标为实现细节。
9. 2.5 与 4.2 的代码量对不上（次要）→ 已改：2.5 改为按 4.2 合计，4.2 第 4 步补测试行数。
10. 带 Google 内置工具的结束标记（次要）→ 已改：与代码核对甲第 1 条合并处理。
11. 第 21 条没写第 5、6 步排在哪、试用期里第 4 条选 error 不生效（次要）→ 已改：第 1 节第 4、21 条，3.2.3，4.2 第 5、6 步。
12. 诊断命令把“写到客户端上限”算进疑似、标志混进触发码、没有“非流式报错”的结果（次要）→ 已改：7.1 命令单列“上限”、去掉“;标志”、按请求与按次数分开打印、recovery 加 `failed`；3.12 与“怎么读”同步；夹具复跑通过。
13. 服务运行时 -shm 会变，文档只说“逐字节不变”（次要）→ 已改：7.1 说明与验证说明写明 -shm 的读锁登记会变。
14. 新诊断脚本的 README 说明与第 4 步漏列的文件（次要）→ 已改：4.1 diag_truncation.sh 行写明 README 随第 4 步写；第 4 步文件与代码核对乙第 3 条合并处理。
15. 续写提示与核对提示只有英文（次要）→ 已改：3.6.2、3.6.3 各加“中文意思”。
16. 0.2、0.3 几处措辞不准（次要）→ 已改：“已生成的内容全部丢掉”、“默认 5 分钟（REQUEST_TIMEOUT）”、0.3 的超时链路改为只说 Interactions 整段零字节、响应头最多扣住 50 秒。

### 第三轮（复核修订结果）

1. “断流前最后一帧”形态没有任何工具产出统计，却被写成第 21 行与第 2 步的依据（重要）→ 已改：3.14 写明 7.1 命令不统计它，改为在运行日志里搜 `断流前最后一帧`；3.12 新日志行加第 11 条；4.2 第 2 步依赖、7.2 第 1 条同步；摘要字段补上“生成标记”。
2. Build 通道没写第 21 行怎么实现（重要）→ 已改：4.1 build.go 行加 `BuildStreamDecoder` 的形态比较，没做完之前 Build 的续写计划不得上线；第 5 节 Build 测试补上 `partial:policy_frame`。
3. 第 5 步漏写放宽结束标记的注入条件 → 已改：4.1 新增 generate.go 第 5 步一行，3.5.1 同步，注入与 Build 挂 markerFilter 必须同时上线。
4. “不加结束标记”的日志原因不全、格式不一 → 已改：3.12 第 2 条补两种原因；3.2.2、3.5.1 统一为 `抗截断 | 不加结束标记：…`。
5. 判定表第 4 行说明与 D 的定义矛盾 → 已改。
6. 只交出思考、以 `malformed_function_call` / `unexpected_tool_call` 结束的组合没覆盖 → 已改：第 7 行写明这时不发救援轮，按 3.11 体面结束。
7. 诊断命令把没有输出的 `malformed_response` 也算进“待查” → 已改：两份命令同改（逐字一致），没有正文的归入“失败:没有输出”；用夹具按现有表结构、第 1 步表结构、新旧混合三种情形重跑，退出码 0，运行前后文件清单与校验和一致，输出只有聚合数字。
8. 第 5、6 步若排在第 4 步之后没标出要碰避让清单 → 已改：4.2 两行与 4.1 开头同步。
9. 0.2 表少列 `REPEAT_PROMPT_NONCE` 关闭时不重来 → 已改。
