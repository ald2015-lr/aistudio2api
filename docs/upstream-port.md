# 原项目 v0.3.16 / v0.3.17 移植计划（不含 -build）

> **状态（2026-12-08）**：用户 12-07 回复“按推荐”，按第五节顺序分批实施；批 1、批 2 已上线，批 3 已完成、待上线；批 4 按用户 12-08 的决定做 3.1、3.2、3.3 ①②，已在 `wip-batch4` 提交、待门禁，3.3 ③ 与 3.4 不做。用户已明确 `-build` 写代码助手模型不做。本文随实施推进更新，文中的文件位置以评估时的代码为准，实施时以最新代码为准。

> **v0.3.18 / v0.3.19 评估的 T1（2026-12-10）**：用户 12-10 批了这次评估（文档在仓库外）的特批项 T1，已做：GenerateContent 根数组与 generation config 末尾的 null 不再发送（照原项目 v0.3.18），根数组至少保留到 field 5（WAA proof）；字段、取值与顺序都不变。3.3 ② 之后不带能力码 18、不思考的请求在 generation config 末尾多出的一串 null，和 `long-` 官网续写第一轮根数组末尾的一串 null，都随之去掉。规则见 [protocol.md](protocol.md#generatecontent)。这次评估的其余各项另行决定。

> **v0.3.18 / v0.3.19 评估的批 5（2026-12-10）**：用户 12-10 回复“按推荐”：批 5 做、排在多服务器 C2 之前，第 2 项的 Cookie 修正按不碰禁区处理。已做 1a、2 ②③④、4、5、6，各一个提交，都不加配置键：1a 本地分词缓存（≥1 KB 的文本按内容缓存 token 数，最多 65,536 条、约 4 MiB，计数与不缓存时相同，`/api/debug/perf` 加命中统计）；2 ②③④（Set-Cookie 的 `Domain` 不带前导点时补上、替换原条目而不是另存一条，`Max-Age` 优先于已过的 `Expires`，一批先全部解析再合并，照原项目 v0.3.18；`WAA_BACKEND=go` 下 Go 运行时改存为 `.google.com` 的 Cookie 写回认证文件时丢掉没有导出的不带点旧条目，运行时先轮换时只留一条新值，浏览器后端不受影响；Go 通道先轮换或旧导出晚写回时两条都留，见 protocol.md）；4（工具参数与结构化输出 Schema 里指向根 `$defs`/`definitions` 的本地 `$ref` 先内联，`uniqueItems`、`exclusiveMaximum` 等七个字段从线格式省略、不再让整个 Schema 降级；新编码失败时按原先的方式编码，原先能接受的函数说明不变）；5（OpenAI Chat 与 Responses 数组形式的系统提示以换行拼接）；6（转录清理时 DriveDelete 的 404 按已删除处理）。与原项目不同的地方都往保守的方向（第 2 项先找规范的 `.google.com` 条目；第 4 项只展开旁边只有注解、目标为 object 的 `$ref`，超过上限时整个不内联，结构化输出照旧附完整 Schema），见各提交说明。规则见 [protocol.md](protocol.md)，设计见 [development.md](development.md)。旧合并留下的不带点 Cookie 重复条目没有清理，等 L6 的结果再定，见 docs/handoff.md 第 5 节第 6 项。不在这一批：第 2 项 ①（看 L6 的“带分区 Cookie”，是 0 就不做）、1a′、1a″（条件项）；不做：1b、zstd、原第 3 项、第 9 项、multipleOf 改走 Build。

- 对照的代码：分叉 main ccd91c6；原项目（Mag1cFall/AIStudio2API）v0.3.15 ddb1af5、v0.3.16 3a85bde、v0.3.17 5deae85。
- 文中“分叉”指本仓库，“原项目”指 Mag1cFall/AIStudio2API。把握分大、中、小；依据标【读码】【探针】。
- 评估时在仓库外的临时副本里做过试做补丁和探针，可能已随临时目录丢失；实施时按第七节的位置重新实现。

## 一、结论（先看这里）

1. **原项目 v0.3.17 说的“Build 新协议”，改的是 Build 页面右侧的写代码助手**，也就是模型名带 `-build` 的那类。你已经说不做，这部分不移植。把握：大。
2. **我们在用的 Build 通道是另一样东西**，是官网 Build 里的“应用代理”。原项目这两版在它上面只改了 7 行，协议没变。所以：
   - 你的 Playground 和 Build 通道都不受这次改动影响；
   - 移植 v0.3.17 也不会让 Build 通道变得更好用。原项目自己已经把它默认关掉了，理由是官网对账户停用了这个功能。
3. **官网停用 Build 的情况，我们已经能自己处理。** 上游返回 `PROXY_GENERATION_DISABLED` 时：
   - 当次请求不报错，立刻改走 Playground；
   - 该账号的 Build 暂停 30 分钟；
   - 10 分钟内有 3 个账号遇到，就全部暂停 Build，之后约每 30 分钟放一个请求去试，成功就恢复。

   你日志里几乎都是“通道 playground”，和这种情况吻合。这是推断，把握中。
4. **想确认的话，可以跑只读脚本 `bash tools/diag_build.sh`**（可选，用法见附一）。如果结果显示 Build 已经全局暂停，你可以在设置页把“上游通道”（`UPSTREAM_CHANNELS`）改成 `playground`，保存后立即生效，能省掉每半小时一次的试探。
   - 代价：之后不再试探，官网恢复 Build 后不会自动用回；只在 Build 目录里的模型（如 `gemini-4-argon`）在改回之前从模型列表消失、用不了；输入超过 Playground 账号上限（如 131072 token）的请求，不再返回写明上限、客户端能压缩上下文后重试的 400（OpenAI 附 `context_length_exceeded`），改为和安全拦截一样的 400（`PROHIBITED_CONTENT`），靠前者自动压缩上下文的客户端会卡住。用这类模型、或客户端常发超长上下文的话，建议不改。
   - 不改也不影响 Playground 能接的请求。
5. 原项目这两版里，还有十几项**不碰禁区、值得移植**的小修和优化，见第二节。另有几项**要用户特批**，见第三节。

## 二、值得移植、不碰禁区的改动

工作量已含测试，不含两轮复查和门禁。

| 编号 | 改动 | 对你的好处 | 工作量 |
|---|---|---|---|
| 1 | 调不了的模型（没有调用方法）不再出现在 `/v1/models`；管理页目录标出“仅限付费 key / 不能经 API 调用”；试用页和设置页的下拉框不再列出这类模型 | new-api 拉到这类模型后，每次调用都 404，渠道测试也会失败。把握：大 | 约 0.5 天 |
| 2 | 内联附件直接按字节编码（只改一行） | 没有 Drive 授权的账户，带图请求都走内联。每张 4 MB 的图少分配约 12 MB 内存，发出去的请求一个字节都不变。把握：大 | 半小时 |
| 3 | 请求正文日志截断时不再切坏中文；修好 diag_regen.sh 读正文时整批静默失败；改正 README 里 `REQUEST_BODY_LOG` 写成“默认开启”的错误（实际默认关闭） | 只在开了 `REQUEST_BODY_LOG` 时有用。开了以后，诊断脚本的正文分析就能用了。把握：大 | 约 1 小时 |
| 4 | 管理页弹窗：在框里拖选文字、到框外松手时不再关窗（8 处）；账户页 4 个弹窗支持按 Esc 关闭 | 在“资料与家庭组”改密码或 2FA 时，拖选出框就会丢掉没保存的内容。这个改完就不会了 | 约 0.5 天 |
| 5 | 历史消息里上游不收的媒体先过滤掉（按我们的情况改写，不照搬原项目） | 很少触发，但一旦触发，整段会话每一轮都报 400，直到删掉那段历史 | 约 0.5 天 |
| 6 | “浏览器登录”时，Drive 授权按钮不再只认英文界面 | 界面不是英文时，Drive 这一步白等 3 分钟，最后也拿不到授权。中文服务器上新账户默认就是中文界面。**这一项要改 camoufoxnative 里的按钮查找，请你确认按“页面适配”处理** | 约 0.5 天 |
| 7 | 日志页往上翻时，不再被新来的日志拖走 | 日志满 1500 条后，往上翻着找错误，正在看的那行会一直往上跑，最后被挤掉 | 约 0.5 天 |
| 8 | 管理页事件队列合并提速；账户快照按先后顺序推送 | 管理页积压时，每个打开的管理页省一点 CPU，收益小 | 约 0.5 天 |
| 9 | 启动时并行载入账户 | 按 1.24 万个模拟账户测，每次启动或重启少等 3～5 秒。先看附二第 2 条，现在不到 2 秒的话就不做（用户数据：约 1.05 秒，不做） | 约 0.5 天 |
| 10 | 带图请求先回完答案，再删 Drive 临时副本；给上传各步骤计时 | 只对真正传了 Drive 的带图请求有用：每个附件省一次删除等待，每次最多 5 秒。只改收尾顺序、加计时，不改上传并发和请求形态 | 1～1.5 天 |
| 11 | 号池额度一览：按“模型 × 号池”看可用、冷却、用尽和最早恢复时间 | 判断 429 会不会自己恢复、要不要加号。**并入额度 P3 一起做** | 1～1.5 天 |
| 12 | 删除账户后目录又被建回来，同名账户加不回去 | 修一个小毛病 | 约 0.5 天 |
| 13 | Live 补全几个状态码；收到坏数据时先回错误再断开 | 只对 Live 有用，new-api 应该不转发 Live（推断） | 约 0.5 天 |
| 14 | Gemini 格式输出里空的 `groundingChunkIndices` 不再输出 | 极小 | 半小时 |

我的推荐：1～10、12、14 做；13 不做；11 并入 P3。

### 评估时顺带发现的两个我们自己的问题

这两项不是原项目的改动，但比上表多数项更值得做：

- **管理页开着就一直耗 CPU。** 请求状态一变，每个打开的管理页大约 50 毫秒后就会把全部账户列表重新推送一遍，每个页面各算一遍。按模拟数据，3700 个账户时一次约 7～11 MB，1.5 万个约 28～46 MB，每次要算 0.03～0.2 秒。把握：中。
  - 现在就能缓解，不用改代码：管理页不用时关掉。
  - 建议放进批 3 一起改：降低推送频率，或者只推有变化的账户。约 1～2 天。
- **模型目录每个账户各存一份。** 每次同步目录后，每个账户都单独复制一份。按估算，1.24 万个账户全部刷新一遍后约占 1.2 GB 内存。重启后起初是共用的，24 小时内会慢慢变成每个账户一份。把握：中，真实目录多大没核实。
  - 建议在额度 P2/P3 之后做，让内容相同的目录只存一份。约 1～2 天。
  - 【已完成：`dea6802`、`b66b383`，在额度 P3 之后做。账户池里内容相同的 Playground 与 Build 目录只存一份；合成测量 1.24 万个账户时每个账户 121 KB → 约 60 B。真实目录多大仍没在服务器上核对。见第七节 7.1“目录共用”】
- 和整台机器比，这两项都不大。卡死的主因是浏览器：重启后约占 80 GB，主程序约 1.4 GB。

## 三、需要用户特批的改动

### 3.1 bindingPrompt 换一种写法，结果逐字节不变（我倾向批）
- 是什么：只换 service.go 里 `bindingPrompt` 的实现方式，组成规则不变。它是交给 WAA 算签名的那段原文，按你的规定不能随便改。
- 好处：带图请求少占内存、少用一点 CPU。每张走内联的 4 MB 图约少分配 11 MB。顺带去掉 Build 请求里一次白算。
- 不改：没有功能影响。
- 风险：结果只要差一个字节，带图请求就会被官网拒绝。已经用 20 万组随机输入比对过，结果完全相同，现有测试全部通过。把握：大。
- 工作量：1～2 小时。上线后我会再用排查地址拿同一个带图请求核对一次。

### 3.2 Go 编译器升到 1.26 的最新补丁版（推荐批）
- 用户 12-08 确认服务器现在用 go1.25.0 编译；批 4 在 go.mod 加 `toolchain go1.26.11`（1.26 的最新补丁），go 行不变（见第六节第 4 项）。下面是确认前的评估，留作记录。
- 是什么：go.mod 里加一行 `toolchain`，`go 1.25.0` 那行不动。以后 `./start.sh build` 会用新的补丁版编译。
- 为什么：你的服务器大概率还在用 go1.25.0 编译。这是 1.25 的第一个版本，1.25 已经停止维护，标准库的安全修复只能靠升级拿到。
- 风险：低。
  - 发给 Google 的 TLS 和 HTTP2 特征由 Camoufox 或专门的库生成，不随编译器变。
  - 不改任何禁区文件。
- 先做：在服务器上跑附二第 1 条，看现在的程序是用哪个版本编译的，把结果发我。
- 工作量：约 0.5 天。把握：中。
- 不包括 x/net、x/crypto 等依赖库升级，那些会动到网络特征，推荐不做。

### 3.3 Playground 请求和官网对齐的三处（用户 12-08 决定：第 1、2 处做，第 3 处不做）
- 用户 12-08 核对后决定：号池里没有 Plus 账户（只有普通、Pro、Ultra），第 3 处不做；主力模型都带能力码 18，第 1、2 处在批 4 做（见第六节第 5 项）。下面是决定前的评估，留作记录。

原项目 v0.3.17 说下面三处是照官网现场改的：
1. 内联附件加上显示名 `inline-media-序号`，算 token 的请求也带。
2. 请求里的 `config[13]` 改成“模型目录里有能力码 18、并且不是音频输出时才发”。我们现在一律发。
3. Plus 账户不再发 `X-AIStudio-G1-Tier: TIER0` 这个请求头。

说明：
- 这三处 12-03 才发布，没有测试，也没有抓包样本。第 3 处原项目自己的文档里还写着 Plus 要发 TIER0，前后矛盾。
- 不改：功能不变。按原项目的说法，请求和官网有差异，理论上更容易被识别。
- 改的风险：
  - 第 1 处：字段放错会报 400。原项目已经发布，出错可能性小。
  - 第 2 处：如果你主要用的模型目录里没有能力码 18，请求会少一项。
  - 第 3 处：如果 Plus 的额度或模型资格靠这个头，Plus 账户可能被当成免费账户。没证实。
- 推荐：先核对，不用改代码。
  1. 跑附二第 3 条，看哪些模型带能力码 18。
  2. 在管理页看一下 Plus 账户有几个。是 0 的话，第 3 处就不用做。
- 核对后，我建议批第 2 处和第 1 处，第 3 处看 Plus 账户数再定。约 0.5 天，上线后观察 1～2 天。把握：中。

### 3.4 Drive token 按账户缓存（不做）
- 用户 12-08 决定不做：Drive 授权账户的比例不清楚，缓存的收益没法估（见第六节第 6 项）。下面是决定前的评估，留作记录。
- 是什么：带图请求不再每次都重新换一次 Drive token，改成每个账户缓存 50 分钟。这会改动上传部分发请求的次数，属于禁区边缘。
- 推荐：先做第二节第 10 项的上传计时，看 1～2 天数据。换 token 的时间占比明显再批。Drive 授权的账户少的话，多半不用做。

### 3.5 被 Google 迁移的账户，gemini-4 要不要改回官网的“后台任务”接口（不做）
- 用户 12-07 跑 `tools/diag_build.sh`：号池 4707 个账户里只有 1 个（Pro）被迁移，影响可以忽略，确定不做。
- 现状：官网对这些账户发的是后台任务请求。我们从 7c1fa50 起对所有账户都直接发普通生成请求，现网 gemini-4-argon、gemini-4-neon 都正常。原项目提醒这样“和官网不同，可能触发风控”。
- 改的话：要新写一整条后台任务的流程，签名原文也会变（禁区），工作量不小。
- 推荐：现在不做。等 diag_403.sh 第 9 段显示被迁移账户的 403 明显偏高时再说。

### 3.6 Drive 授权按钮（第二节第 6 项）
要改 camoufoxnative/drive.go 里找按钮的写法，点击方式不变。我认为属于你允许的“页面适配”，请确认。

### 3.7 Camoufox 少开辅助进程（原项目 v0.3.18 / v0.3.19 评估的 T3，用户 12-10 按方案 B 特批，已提交）
- 来源：原项目 v0.3.18 / v0.3.19 的移植评估（评估稿不在仓库里）中的 T3。用户 12-10 回复“按推荐”，批准 T3、随这一轮统一更新上线；就其中页面看得到的 JS 校验一项，用户 12-10 回复“按推荐”选 B：去掉这一项，只批其余 6 项。这是 camoufoxnative 只做页面适配这条规定的例外，只限下面 6 项启动首选项。
- 加的 6 项（每项都在原项目用同一个 Camoufox 152.0.4-beta.29 时的启动首选项里）：`network.process.enabled=false`、`extensions.webextensions.remote=false`、`media.utility-process.enabled=false`、`javascript.options.mem.nursery.max_kb=4096`、`gfx.webrender.max-shared-surface-size=512`、`media.sanity-test.disabled=true`。
- 不加的：`browser.opaqueResponseBlocking.javascriptValidator=false`（原项目 v0.3.4 起设了；页面看得到，跨源 no-cors 载入的非 JS 内容由 `error` 变成 `load`，用户选 B 去掉）、`media.rdd-process.enabled=false`（坏视频解码）、`remote.prefs.recommended=false`（疑与原项目升级后成批登录失效有关）、`browser.cache.memory.enable=false`、字节码缓存压缩、`media.gmp-manager.updateEnabled`（没在 152 上跑过）；磁盘缓存保持 256 MB；指纹、Camoufox 版本、TLS/HTTP2、WAA、代理处理都不改。
- 效果：每个浏览器不再单独开 socket 进程与扩展进程；utility 进程照旧（JS 校验开着时浏览器启动后几秒就起，音频解码也用它），rdd、forkserver 照旧。据我们所知 6 项页面都看不到，`media.utility-process.enabled=false` 在 152 上不起作用，照原项目保留。
- 实现、测试与沙箱实测见 docs/development.md“Camoufox 启动首选项”；上线前后的检查（B1、B2）见 docs/handoff.md 第 7 节。

### 推荐不批的禁区改动（知情即可）
- 附件上传提速的主体部分：12 路并发、换上传地址、预先建连接等。会改上传的并发和请求形态，你规定不动。
- 页面伴随请求和行为模拟：统计上报、问卷等，属于 WAA 模拟和网络特征。
- WAA、浏览器指纹和身份数据表：都在禁区内，而且我们的 WAA 是另一套实现，对不上。
- TLS/HTTP2 相关库升级：会直接改变网络特征。除非出了安全通告，否则不动。
- DBSC 会话续签：只能在 Windows 加 TPM 芯片的机器上用，你的 Linux 服务器用不了。
- 其他 Go 依赖库升级：多数只服务 TLS/HTTP2；x/crypto 等做多服务器的 SSH 时再一起评估。
- Live 完整对齐：只有用 SDK 直连 Live 时才需要。

## 四、不移植的（简表）

- `-build` 写代码助手整套（你已说不做），以及只在做它时才需要的 `HIDE_MODELS` 等。
- API key 用量统计和费用：你只有一把 key，我们也不算费用。
- Voice Design 自定义声音、Live 标准端点、回复工具、首字对冲：和多账号文本反代无关，或者我们没有这些功能。
- 流式解码提速：每个流式块只省约 4 微秒，原项目修的序号乱序问题我们这里不存在。
- 号池额度里“每个账户都算一遍”的做法：上万个账户时太慢，改用第二节第 11 项的做法。
- 前端依赖升级、试用页、多语言、桌面版：我们的前端是另一套，不影响服务器。
- 日志缓冲提到 10000 条：我们的管理页会更卡。
- 其余十几项载入、锁、零散修复：我们要么已有更好的实现，要么没有对应代码。

## 五、分批和顺序

按你说的“v0.3.17 优先”，排在额度 P2/P3 和多服务器前面：

| 顺序 | 内容 | 工作量 |
|---|---|---|
| 已完成 | 额度 P1（已推送，f92b1ed） | — |
| 1 | 批 1：附一的检查脚本放进仓库（`tools/diag_build.sh`），README 和文档写清 Build 通道和原项目“Build 新协议”的区别（已完成） | 约 0.5 天 |
| 2 | 批 2：小修，第二节第 1～6 项，加 12、14（已完成） | 约 2～2.5 天 |
| 3 | 批 3：性能和体验，第二节第 7～10 项，加管理页推送（已完成） | 约 3.5～5 天 |
| 4 | 批 4：特批项 3.1、3.2、3.3 ①②（已在 `wip-batch4` 提交、待门禁）；3.3 ③ 与 3.4 按用户 12-08 的决定不做 | 约 1～1.5 天（含 3.3 的约 0.5 天） |
| 5 | 额度 P2/P3，加号池额度一览（第 11 项） | 原计划再加 1～1.5 天 |
| 6 | 模型目录只存一份（已完成） | 约 1～2 天 |
| 7 | 多服务器 1a，然后 1b、2、3 | 原计划 |

说明：
- 上表是一个人手工做的工作量。我是连续做的，实际用时会短不少，但每批都要两轮复查和门禁，大约每批多 3～6 小时。
- P1 改了不少和批 2～4 重叠的文件，所以先把 P1 推上去，再做批 2～4，冲突最少。
- 如果整机卡死还经常发生，你可以让我把多服务器提前。

## 六、待用户决定的事项

用户回复“按推荐”即同意下面全部推荐。用户 12-07 已回复“按推荐”，每条末尾【】里是回复后的处理：

1. 第二节：做 1～10、12、14，不做 13，11 并入 P3。【已同意：1～6、12、14 在批 2（已上线），7～10 在批 3，11 并入 P3，13 不做；第 9 项：用户 12-07 的日志显示载入 4705 个账户约 1.05 秒，不到 2 秒，不做】
2. 第 6 项 Drive 按钮：按“页面适配”处理。【已同意，批 2】
3. 3.1 bindingPrompt 换写法：批。【已同意，批 4】
4. 3.2 Go 编译器升级：批。另外请把附二第 1 条的输出发我。【已同意，批 4 照做工具链升级。用户 12-08 确认服务器现在用 go1.25.0 编译；go.mod 加 `toolchain go1.26.11`（proxy.golang.org 上 1.26 的最新补丁；1.27 已有，但用户批的是 1.26），go 行仍是 1.25.0】
5. 3.3 请求对齐：先把附二第 3 条的输出和 Plus 账户数发我，我再给建议。【用户 12-08 已决定：①② 做、③ 不做。③ 不做是因为用户没有 Plus 账户（号池只有普通、Pro、Ultra）；能力码 18 主力模型都带，② 之后主力模型的文字与图片请求与原先相同，只有音频输出（TTS 等）与不带能力码 18 的模型不再发 config[13]。①② 在批 4 照做：用户轮内联附件带显示名 inline-media-序号（CountTokens 同样带，binding 原文不变）；config[13] 只在目录带能力码 18、且不是音频输出时发送，不带目录信息的默认值照旧发送】
6. 3.4 Drive token 缓存：等数据再定。【用户 12-08 已决定：不做。Drive 授权账户的比例不清楚，缓存的收益没法估】
7. 3.5 迁移账户的任务接口：暂不做。【已同意；用户数据显示只有 1 个账户被迁移，确定不做】
8. 顺带发现的两项：管理页推送放进批 3，模型目录只存一份放在 P2/P3 之后。【已同意；模型目录只存一份已在 P3 之后做完（`dea6802`、`b66b383`）】
9. 可选：跑附一，把结果发我。如果 Build 已经全局暂停，要不要把上游通道改成只走 playground，由你决定。【批 1 已把脚本放进仓库；用户 12-07 的结果：`UPSTREAM_CHANNELS=playground`，本来就没开 Build，不用改】

## 七、实施细节（技术附录）

### 7.1 每批的文件、关键位置与测试

#### 批 1：Build 方案 A（0.5 天，已完成）
- **文件**：
  - 新增 tools/diag_build.sh：以评估时的检查脚本为基础，第 2 段的统计口径不变，按 tools/ 下其他诊断脚本的惯例调整：文件头说明与用法、程序目录识别（APP、APP_DIR）、DAYS 与 PYTHON 校验、`.env` 与进程环境的读法和服务一致、账本复制前的大小与空间检查；第 3 段的时间换成本机时间，去掉评估阶段的措辞。复查后又改了几处：`.env` 读不到时第 1 段不按默认值下结论，进程环境读不到时注明可能另有覆盖；第 3 段把“运行时装配 | 1/3”与 start.sh 的启动分隔行记为服务启动，按日志推断日志末尾时的状态（只剩试探也算全局暂停，暂停之后有服务启动算已清零）；有 `-wal` 而没有 `-shm` 时读临时副本；打码补上 IPv6、host:port:用户名:密码、不带协议的 用户名:密码@ 与 Bearer/Basic；用词改为“用量账本”“Build 上失败的尝试（含最终失败的那次）”。第 2 轮复查后：读不到与不存在分开写（`runtime/`、`logs/` 进不去时第 2、3 段不再写“找不到”“没有运行日志”，第 4 段同样提示换用户）；`UPSTREAM_CHANNELS` 为空、含 playground 与 build 以外的值或重复时，按服务的校验写“服务不接受”，不回落到默认值；“启动后清零”的结论行提示过十几分钟再跑；输出里指原项目时写明仓库名，不只写“上游”（同一份输出里“上游”指 AI Studio）。
  - README.md 和 README_en.md 的“官网停用 Build 通道的生成”一节末尾加三样：用法；读法（与附一的“结果怎么看”相同）；说明分叉的 Build 通道是应用代理，原项目的 assistant 通道（`-build`）分叉没有。
  - docs/build.md 开头补一段同样的区分。
  - 没有新配置项，不改 .env.example。
- **冲突**：P1 改了 README.md 和 README_en.md（各 +27 行），合并时手工对齐。
- **测试**：
  - `bash -n`。
  - 用几套模拟的程序目录（完整数据、带 WAL 的账本、空目录、只开 Playground）各跑一遍：与评估时的脚本相比，第 2 段的数字相同，不同的只是有意改动的措辞、第 3 段的时间与结论行、第 4 段的注释；空目录放在 tools/ 下自动识别时认不出程序目录、退出码为 1（用 `APP=` 指定时照常输出）。
  - 另造场景：`.env` 为 0600 时用 nobody 跑（第 1 段写“无法判断”）、进程环境读不到、日志读不出、`runtime/` 与 `logs/` 为 0700 时用 nobody 跑、全局暂停之后重启、只剩试探、有 `-wal` 而没有 `-shm`；`UPSTREAM_CHANNELS` 的十几种写法与服务的 `config.Load` 逐一对照（报不报错、得到的通道）。
  - 跑前跑后 sha256 不变（服务停止后留着 `-wal` 与 `-shm` 时，`-shm` 的内容与修改时间可能变，账本主文件与 `-wal` 不变）。
  - 输出里不能出现合成数据中的明文邮箱、代理口令、IP（含 IPv6）、`sk-`/`AIza` key。

#### 批 2：小修（约 2–2.5 天，已完成）
**完成情况**：第二节第 1～6、12、14 项都已做完，第 13 项（Live）按推荐不做；第 2、3、14 项照下面的计划，其余与计划不同的地方以代码为准：第 1 项能不能调用不按合并后的目录条目判断，按各账户自己的目录与启用的通道判断（各账户访问模式不一致时照常列出，Playground 目录没有方法、Build 目录能生成的按 build 列出），原因只在没有账户能调用时标注，补充池的生成借用也改按生成请求判断，带思考等级后缀等写法的基名已在目录里时不再触发读目录；第 4 项 8 处 `@click.self` 换成共用的 `v-overlay-close` 指令（web/src/overlay.ts），Esc 不处理输入法组字中的按键和叠在上面的其他弹窗里的按键；第 5 项另把 `video/x-msvideo`、`video/x-ms-wmv` 按表里的 `video/avi`、`video/wmv` 算（Omni 回传自己生成的这类视频照常恢复），WARN 写在请求日志；第 6 项扩展了 onboarding_test.go 的 node 假 DOM、新增 drive_test.go，可选的“找不到按钮时附页面快照”没做；第 12 项另把 studio-key.json 也改为不建目录的写入，残留目录返回 409 `account_directory_leftover` 并列出残留项（管理页按界面语言提示），只有 account.json 或只有认证文件的不完整目录也按残留处理，同一邮箱并发新建只报已存在或正在使用。待用户确认：在中文界面做一次浏览器登录，看 Drive 授权这一步能否自动通过（有条件再用英文界面做一次）。

1. **unavailable_models**：
   - 文件与位置：
     - aistudio/benefit.go：在 :135 modelAllowedByTier 附近新增 modelUnavailableReason，参照原项目 benefit.go:177-194。
     - types.go：Model 加 Unavailable 字段（omitempty）。
     - accounts.go:1352 CatalogModels：标原因、清通道、排到最后、Methods 为 nil 时改成 []。
     - pool_scope.go:486 EligibleModelsIn：跳过不可用的模型。
     - 前端：types.ts、ModelsTable.vue；App.vue 加 callableModels，替换 :1691、:1707 传给 PlaygroundPanel 和 SettingsPanel 的目录。
     - 文档：README.md:811、README_en.md:734、docs/protocol.md:1751/1753。
   - 不要顺带搬：RequestHeaderValue（属批 4 的 3.3③）、EnhancedCivicAnswers（属 3.3②）、decodeDefaultVoice、callable_models。
   - 测试：
     - 正常、无方法、[1]、[1,3] 四类模型，分别放在普通、Pro、Ultra、补充池里验证。
     - MODEL_FALLBACKS 的目标是无方法模型时会被跳过。
     - 直接请求无方法的模型，仍返回原来的 404 文案。
     - 升级前后 accountCatalogFingerprint 不变。
     - vue-tsc 与构建通过。
2. **text_truncation_utf8**：
   - api/ledger.go:500-521：bodyCapture.result 截断时去掉不完整的 UTF-8 尾巴，照搬原项目 ledger.go:453-477；分叉的 data 是 []byte，用 `string(capture.data)`。
   - tools/diag_regen.sh:662-676 load_bodies：改成 `CAST(request AS BLOB)`、`CAST(response AS BLOB)`，再用 `decode("utf-8","replace")` 解码。
   - README.md:207、README_en.md:838 的“默认开启 / on by default”改成默认关闭，与 .env.example:342 的 false 一致。
   - 测试：
     - 正好 64 KiB 时不截。
     - 3 字节汉字、4 字节 emoji 在各种错位下截断后合法。
     - 没截断的非法 UTF-8 原样保留。
     - RequestSize 不变。
     - 用含坏尾巴的账本跑 diag_regen.sh，能出现“请求正文（REQUEST_BODY_LOG）”那一行。
3. **request.go 改用 []byte**：
   - request.go:223 改成 `[]any{MIME, Data}`，删掉 :5 的 base64 import。
   - drive_memory_test.go:472-482 的 TestInlineDataPartEncoding 改为比较 JSON。
   - 不要动 interaction.go:315，interaction_summary.go:119 依赖那里的 string。
   - 这一批只改 request.go 和测试，service.go 的 bindingPrompt 部分留到批 4（要特批）。
   - 测试：用固定种子跑 2 万组请求，EncodeGenerateContentRequest 和 EncodeCountTokensRequest 的输出逐字节相同。
4. **inline_media_history**：
   - 新文件建议叫 model_media_filter.go，免得和原项目 `-build` 的 assistant*.go 混淆。
   - 挂点：分叉 internal/api/turns.go:45 normalizeTurnSplits 的开头。
   - 规则：
     - 图片按文件头判断（InteractionInlineImageMIME：PNG、JPEG、WebP、HEIC、HEIF、BMP、TIFF），保留并改成标准 MIME。
     - GIF 维持现状。
     - 其余按原项目 turns.go:33-85 的白名单处理。
     - 被丢的片段带签名时，留一个只带签名的片段。
     - 从本服务链接恢复的媒体被丢时，换回链接文本（参照 app/drive_select.go:275）。
     - 被清空的模型轮整轮删除。
     - 只写一行 WARN，记个数和 MIME。
   - 不做：CountTokens 的位置还原。
   - 文档：docs/protocol.md:1085、1098 的 Omni 说明。
   - 测试：
     - 深挖报告里列的 8 条。
     - TestRestoreOmniTableMediaLinks（media_output_test.go:1233）必须通过；照搬原项目白名单会让它失败。
5. **Drive 按钮**：
   - camoufoxnative/drive.go:20-24 改用原项目的选择器 `ms-auth-request-dialog mat-dialog-actions button:not([variant="borderless"]), button[aria-label="Allow Drive access"]`，并加上宽高大于 0 的判断；点击方式不变。
   - 测试设施：onboarding_test.go:29 的 node 假 DOM 不支持 `:not` 和 elementFromPoint，要么扩展它，要么另写一个最小假 DOM。
   - 真机验证：zh-CN 和 en-US 各做一次浏览器登录。
   - 可选：找不到按钮时用 withPageSnapshot 把页面快照接到 DriveError 后面。
6. **弹窗**：
   - 改动位置：AccountsPanel.vue:4097、4153、4223、4291，vault/ProfileEditor.vue:215，vault/FamilyEditor.vue:232，vault/ManualCopyDialog.vue:51，UiConfirm.vue:26。把 `@click.self` 改成“按下和松开都在遮罩上才关闭”，参照原项目 AccountsPanel.vue:648-657。
   - AccountsPanel 的 4 个弹窗加 Esc：走各自的关闭函数，保留 :997-1000、:1031-1036 的进行中拦截，参照原项目 :659-668。
   - 可顺手：FamilyFilterMenu.vue:113-124 的回车判断加 `!isComposing`。
7. **可选项**：
   - api/gemini.go:1401-1407：`groundingChunkIndices` 为空时省略。
   - Live：新建一张 Live 专用的状态码表，补上 2、6、10、11、12、15；不要动 interaction.go:46 的 interactionStatusHTTP。live.go:242 收到坏 JSON 时先回 `{"type":"error","code":"invalid_request","error":"Request contains an invalid argument."}` 再断开。
   - misc A（删除账户后目录被重建、同名账户加不回来）：
     - auth.go 新增 atomicWriteExistingDirFile；writeStorageLocked、writeAccountConfig、writeRuntime 改用它。
     - SaveConfig（accounts.go:2574）写盘前先调 validatePersistentAccountFiles。
     - Create 遇到空目录时先 os.Remove 再继续；遇到有残留的目录，给出明确的中文错误，不自动删除。

#### 批 3：性能与体验（约 2.5–3 天，已完成）
按设计与评审调整后的范围做完：第二节第 7 项与“另立项”的账户列表推送（管理页推送）全做；第 8 项并入管理页推送；第 9 项按你 12-07 的日志（载入 4705 个账户约 1.05 秒，不到 2 秒）不做，只加了载入耗时日志；第 10 项只做了计时，改顺序等数据再定。

1. **管理页推送（“另立项”的账户列表推送）**：
   - 集中推送（app/admin_feed.go）：全进程只建一份状态、账户列表与冷却列表，有变化才推。列表最多每秒一次：两次构建至少隔 1.05 秒，与账户池 `Status()` 的 1 秒缓存对齐；取走账户列表标记的构建 1.05 秒后再补建一次，低负载下忙碌变就绪约 2 秒内到页面。状态最多每 100 毫秒一次。每个版本只编码一次，所有连接共用字节。没有管理页连接时不构建，有连接时 30 秒兜底一次。`GET /api/accounts`、`/api/cooldowns` 读取时另构建所读的那份、有变化即推送，不计入节拍：外部程序频繁读一份列表时，另一份列表、补建与兜底照常按节拍进行。
   - 触发只置标记，由推送协程构建：`registry.publishLocked` 对每个 request 事件统一标记（markModelFallback 和以后新增的发事件函数都覆盖到），publishRuntimeSnapshot、publishModelAccessNow、publishCooldownsNow 也只标记。构建不取 manager.mu，buildMu 在最外层；开着管理页时启动、停止、重启服务和保存需要重建服务的配置都不会卡住，有带超时的 `-race` 回归测试。
   - 增量：现在的管理页连接 `/api/events?delta=1`，每次连上（含重连）先收一份整份，之后只收 `accounts_delta`、`cooldowns_delta`（带递增的 `seq`）；版本号接不上（断档）时用一次 GET 补全（GET 也带 `seq`）。不带参数的旧页面照常收整份，只是改为有变化才发。页面端的合并在 web/src/adminFeed.ts，`npm test`（`node --experimental-strip-types --test`）回放 Go 侧生成的金样，CI 在 lint 之后加了这一步。协议见 docs/protocol.md。
   - 实测（探针，4700 个账户、每个 60 个模型）：1 个页面、每秒 3 个请求，0.36～0.38 核降到 0.05～0.10 核；每秒 30 个请求，1.30～1.37 核降到 0.12～0.14 核；3 个页面、每秒 30 个请求，2.4～3.0 核降到约 0.14 核。旧页面每个连接约 9.8 MB/s（每秒最多一份整份）；增量页面 10 个账户变化约 24 KB。
   - 有管理页连接时每 10 分钟、最后一个连接断开时各写一行 `管理页推送 | …` 统计，用来在服务器上确认 CPU 和流量（见 docs/logging.md）。
2. **日志漂移（第二节第 7 项）**：
   - 原写的“按被丢掉的显示行数减 `n*30`”不成立：屏幕上的行是筛选、合并之后的显示项；请求的第一条事件被丢掉后，整行会移到下一条事件的位置；合并组的第一个成员被丢掉后，组的 key 会变。
   - 改为只改 web/src/components/LogsPanel.vue：不在底部时，按 row.key 找视口里各行在新列表中的位置，取新旧下标之差的众数补偿 scrollTop（`viewportShift` :311，`watch(items)` :338）。组件更新前读位置，更新后写入。视口加 `overflow-anchor: none`（:481）。补偿写入 scrollTop 同样触发 scroll 事件，`syncScroll`（:266）读到的还是补偿写入的位置时只读位置、不按“回到底部”恢复自动滚动：停在底部点“自动滚动”暂停后，每批新增一两行时补偿后离底部不到两行，原先第一批就把暂停又打开。App.vue 的 1500 条缓冲和 120 毫秒合并不变。
   - 行为变化：改筛选、切精简模式时同样保持视口里的内容（原来保持像素位置）。被挤出 1500 条缓冲的行仍然看不到（每秒 15～30 行时约 50～100 秒）；合并组来了新成员会移到末尾，这是原有语义。
   - 验证（脚本都不进仓库）：
     - node 脚本直接取 LogsPanel.vue 里的 `viewportShift`，按 logs.ts 的口径重放 flushLogs，合成数据刷新 2500 次。视口里仍在原位的行：精简 51.4% → 99.1%，非精简 35.4% → 99.5%，只看警告 73.4% → 99.6%，搜索 74.9% → 99.8%。9 条断言通过：请求第一条事件被裁、合并组第一个成员被裁、合并组来了新成员、只看警告、scrollTop=0、视口里的行全被丢弃、自动滚动、输入搜索词等。
     - 无头 Chrome 里挂真实组件，刷新 500 次：精简 68.4% → 99.6%，非精简 49.6% → 99.6%；自动滚动、顶部被裁照常，没有报错。`overflow-anchor: none` 在这个测试里没有可见差别（去掉也是 99.5%），作为防御保留。
     - 无头 Chrome 断言停在底部暂停的情形：缓冲区满、每批 1～3 行，精简与非精简，20 批后都仍是暂停、视口顶行不变；混合日志精简视图每批 1、3、5 行，40 批都不恢复；暂停后用户用滚轮滚回底部照常恢复，开着时往上翻照常暂停。
     - 门禁时仍要在真实浏览器里往上翻半屏、看一两分钟：触控板惯性滚动时的手感，无头测试测不到。
3. **事件队列与账户快照（第二节第 8 项）：并入管理页推送，O(1) 队列不做**：
   - accountsPublishMu、publishAccounts、adminAccountsSnapshot 都被集中推送取代：同一份快照只构建一次，按版本号先后发布。原先 Accounts、publishModelAccessNow、publishRuntimeSnapshot 各建一遍账户列表，现在两份列表共用一次 `Status()`。没有单独做 publishAccounts。
   - O(1) 事件队列不做：照搬原项目的写法与现有队列对跑差分（40 个种子各 6 万步），结果一致；但积压约 2250 个事件时，每次入队只从 1.28 微秒降到 0.023 微秒，按每个页面每秒 100 个事件算，省下不到单核的 0.02%，不值得多一套要复查的代码。
4. **并行载入（第二节第 9 项）：不做，只加了载入耗时日志**：
   - app/runtime.go 载入账户之后加一行 `账户载入完成 | 账户=N | 跳过=M | 耗时=…`。它不以“运行时装配”开头，tools/diag_build.sh 不会把它当成服务启动；docs/logging.md 已同步。
   - 并行载入（account_discover.go 的 LoadTolerant 改用多个 worker）和覆盖度一遍算完（pool_catalog_cache.go）不做：你 12-07 的日志显示载入 4705 个账户约 1.05 秒（“运行时装配 | 1/3”到“2/3”），不到 2 秒的门槛。以后账户数或账户文件明显变大时，可以用 `grep -h "账户载入完成" logs/aistudio2api.log.1 logs/aistudio2api.log | tail -3` 复核，不少于 2 秒再考虑。按 4700 个合成账户估算，每个账户的文件超过约 17～22 KB 时，串行载入就会超过 2 秒。
5. **收尾顺序与上传计时（第二节第 10 项）：只做了计时，改顺序等数据**：
   - 上传分项计时：参照原项目 v0.3.17 的 InlineMediaTiming，用 context 上的记录带出（aistudio/upload_timing.go）。“内联附件处理完成”那一行末尾追加 `| 换token=… | 上传=… | 绑定=…`，只在真的上传过时写；Build 通道、记忆命中、Drive 未授权、空间已满都不写。upload.go 只加了 9 行取时间与写记录（`git diff -U0 -- internal/aistudio/upload.go` 可逐行核对），并发、请求、取消与错误分支都没变。
   - “先回完答案再删 Drive 副本”的改顺序本批不做，原因有两条：
     - 先看这行计时和带图请求里真正上传 Drive 的比例，再决定值不值得改；
     - 它牵涉关停流程和管理页刷新。评审指出：用 WaitGroup 等清理，管不到客户端已断开的请求，有 Add 与 Wait 并发的误用风险，closeRuntime 多等的 10 秒也不在关停期限内；释放租约后还要补一次管理页的账户刷新。
   - 查看：`grep -h "内联附件处理完成" logs/aistudio2api.log.1 logs/aistudio2api.log | grep "换token=" | tail -20`。

#### 批 4：特批项（已提交、待门禁）
**完成情况**：用户 12-08 决定做 3.1、3.2、3.3 ①②，3.3 ③ 与 3.4 不做（见第六节第 4～6 项）。三项已在 `wip-batch4` 各一个提交，internal/aistudio 的 `-race` 与定向测试通过，还缺 docs/handoff.md 第 3 节的全部门禁；与下面计划不同的地方以代码与提交信息为准。上线前看 docs/handoff.md 第 7 节更新命令下的说明（服务器第一次 `./start.sh build` 要下载 go1.26.11 工具链）。

1. **bindingPrompt**：
   - service.go:243-264 改成两遍写法：先累计长度，再 `Builder.Grow`，用 `base64.NewEncoder` 直接写入。attachYouTubeMedia 每轮只调一次，把结果存起来。保留 ErrInvalidArgument 的包装。
   - DoProtected（service.go:111-118）改成 if/else。
   - 测试：
     - 把旧实现留在 _test.go 里作对照，用固定种子跑至少 20 万组随机输入。
     - 跑 compatibility_test、interaction_binding_test、interaction_image_test、interaction_steps_test。
     - 上线后用 `/trace/` 比对 interaction.go:409-410 记录的 binding 字节数和 sha256。
2. **请求形态 ①②③**（①② 已做；③ 不做，用户 12-08 决定，号池没有 Plus 账户）：
   - ①：request.go 的 encodeContent 加序号参数：所有角色都计数，只给没有文件名的 user 轮命名，和 upload.go:870 的 inline-media-N 保持一致；encodePart 写 Blob field 6；compatibility_test.go:293 的调用点跟着改。
   - ②：generate.go:249 的 wire[13] 改为“EnhancedCivicAnswers 且输出模态不含 3”。models.go 的 GenerationDefaults 新字段要加 `json:"-"`，否则 catalog_restore.go:72 的内容键会变一次、触发全部目录缓存重写；能力码 18 在 models.go:238 已经记成 capability_code_N。
   - ③（不做，用户 12-08 决定；benefit.go 没动）：benefit.go:53-65 加 RequestHeaderValue（Plus 返回空），applyBenefitTier（:120-131）改用它。camoufoxnative/protected.go:194 本来就跳过空头，不用改。
   - 文档：docs/protocol.md:27、186 的权益表，GenerationConfig 第 14 项和 Blob field 6 的说明，docs/build.md:70 附近的请求头说明（权益表与请求头说明属 ③，没改）。
   - 冲突：和批 2 的 []byte 改动在 encodePart 的同一个内联分支里，先做批 2 再 rebase。
   - 测试：
     - 四种权益 × 带或不带权益头的方法，包括 ProxyUnaryCall 和 Interaction（属 ③，不做）。
     - config[13] 的四种情形。
     - 命名：跨轮序号正确；CountTokens 带名字；换成 Drive 引用后不受影响；bindingPrompt 输出不变。
     - go vet，加 -race。
     - 上线后观察 400 INVALID_ARGUMENT 的比例、Plus 账户的 403 与输入超限、图片和 TTS 的成功率，并对比 diag_403.sh 前后的结果。
3. **工具链**：
   - go.mod 第 3 行后加 `toolchain go1.26.<最新补丁>`。补丁号离线查不到，落地时到 go.dev/dl 确认。【已做：`toolchain go1.26.11`，12-08 按 proxy.golang.org 的工具链版本列表确认是 1.26 的最新补丁】
   - tools/report.sh:63 加 `go version "$APP_DIR/aistudio2api"`。
   - .github/workflows/build.yml:103-107 的最低版本检查改成显式安装 1.25.0。推断 setup-go 的 go-version-file 遇到 toolchain 行会改装 toolchain 写的版本。【核对 setup-go 源码后：设了 `GOTOOLCHAIN=local` 时只认 go 行；落地时 gofmt 与单元测试显式安装 toolchain 行的版本，最低版本检查显式安装 go 行的版本】
   - 同步文案：README.md:59/92/119、README_en.md:73/106/133、docs/development.md:12、start.sh:346/389 里“Go 1.25+、自动下载”的说法。
   - 测试：
     - `GOTOOLCHAIN=go1.25.0 go test -race ./...`。
     - 在有网的机器上，用新工具链跑 go vet、`go test -race`，并用 govulncheck 对两个版本各跑一次做对比。
     - 服务器重建后冒烟：Playground 流式、HTTPS 与 SOCKS5 代理出口、proxy_probe、附件上传。
     - 对比升级前后的 RSS 和 CPU。
4. **Drive token 缓存**（不做，用户 12-08 决定；下面是原计划，留作记录）：
   - drive_memory.go:354-359 的 accessTokenForLease 按“账户对象＋认证代次”缓存 50 分钟，同账户的并发请求合并成一次。
   - upload.go 的上传、下载、删除遇到 401 时作废缓存、重新换，只重试一次。
   - Drive 授权记忆的语义不变；token 不进日志和界面。

#### 并入 P3：号池额度一览（1–1.5 天，已完成）
**完成情况**：随额度 P3 做完（`691b4b5` 账户池一次持锁的统计，`02904ee` 缓存、`GET /api/quota/overview` 与用量页卡片）。与下面计划不同的地方以代码、提交信息与 docs/development.md“额度可观测性与号池额度一览（P3）”为准：

- 不清掉已过期的冷却（那会改候选集）：期限不晚于此刻的直接算可用，结果与先清再数相同，调用前后候选集与 lastUsed 都不变。
- 锁内逐个读冷却原因在 1.5 万个账户时要 10～20 毫秒，所以候选集另存与冷却期限平行的原因类别（每个账户 1 字节，调度不读），统计时只扫数组。
- 除可用、冷却、用尽外另分 403/验证与其他（疑似登录失效等待复核、暂时故障），都不算可用、也不算用尽。
- 号池是账户所在的号池（分区），不是请求入口；只列候选索引里已有规范候选集的模型（主用模型、最近被请求过的、预热分类过的）；索引重建后扫不到的模型沿用上一次的统计最多 10 分钟（带 `as_of`）。
- 2 毫秒的目标：合成号池 20 个模型 × 普通、Ultra 号池时持锁 p50 0.39～0.61ms；成本按要扫的集数算（每个有冷却成员的集约 20～30µs），普通与 Ultra 都预热、目录约 32 个对话模型时每次启动后就到约 2ms。用户 12-10 按推荐接受一次持锁的尾部，接受时的前提不对，待重新确认（见 docs/handoff.md 第 5 节第 4 项与第 6 节）。

原计划：
- aistudio 新增一个只读汇总：一次持锁，遍历候选索引里已有的生成集。scheduling_index.go:32-35 定了上限 256，见 :301-321；不新建集，不更新 lastUsed。
- 按普通、pro、ultra 分开；每个集先清掉已过期的冷却，再统计：
  - 总数、可用；
  - 用尽：每日限额，包括“与另一通道共用额度，同步冷却”的情况；
  - 冷却：分钟限额、限流；
  - 最早恢复时间。
- 403 和需要验证的账户既不算可用，也不算用尽。
- app 层和 PrimarySupply（primary_supply.go:87-188）用同一个 30 秒周期缓存；新增 GET /api/quota/overview；前端在用量页加一张卡片。
- 目标：1.5 万个账户时持锁不超过 2 毫秒；调用前后候选集的数量和 lastUsed 都不变。

#### 另立项（顺带发现）
- **账户列表推送**：
  - 相关位置：app/admin.go:94 的 adminRequestRefreshLatency=50ms；:1792-1846 的 scheduleRequestRefresh；:1869-1895 的 adminRequestStateUpdates 每次都拉全量 Accounts；api/errors.go:67 的 writeSSE 对每个连接各 Marshal 一次。
  - 方向：拉长刷新间隔，或只推送有变化的账户。原项目 v0.3.15 有 sent 去重和 seen 过滤（admin.go:1978、2013），分叉没有。
- **目录共用**（已完成）：
  - 完成情况：`dea6802` 账户池的 Playground 与 Build 目录按内容共用一份，`b66b383` `CachedModels` 按切片身份跳过重复的目录。与下面原计划不同的地方以代码、提交说明与 docs/development.md“模型目录按内容只存一份”为准：
    - 不按目录指纹判断相同：指纹按 ID 排序、不含 `ExtraHighThinking`、含权益，顺序或 Extra High 标记不同的目录指纹也相同（别名取第一个匹配的模型、预热顺序与 `-xhigh` 列表都受影响）。改为账户池里一张按完整内容（`reflect.DeepEqual`）共用的表（`catalog_intern.go`，标记清除），`SetCatalog`、`SetBuildCatalog` 与 `RestoreCatalogs` 都经它。
    - `CachedModels` 除锁外的 `mergeModelSets` 去重（有负数 token 上限时退回逐份合并）之外，还去掉了锁内的重复：Build 默认启用时 `buildOnlyModelsLocked` 每次在账户池锁内扫一遍所有账户的 Build 目录（1.5 万个账户 8.0～11.9ms → 0.43～0.48ms）。`catalogApplyInterval` 不变。
    - Client 侧已核实：`loadModels`、`PrimeAccountCatalog`、`ReplaceAccountCatalog` 本来就经 `shareCatalogLocked` 按内容键共用，未改。
    - 合成测量：1.24 万个账户时每个账户 121 KB → 约 60 B；真实目录的大小与种数仍待在服务器上核对（docs/handoff.md 第 6 节）。
  - 原计划的相关位置（行号是当时的）：accounts.go:3112 的 SetCatalog 每次都复制；Build 目录在 channel.go:60；CachedModels 在 service.go:389-400；catalogApplyInterval 在 runtime.go:2704；另见 catalog_sync.go:686-699、1085-1095。
  - 方向：目录指纹相同时复用已有切片；CachedModels 先按切片是否同一份去重。
  - Client 侧的 loadModels、PrimeAccountCatalog 是否也有同样的复制，未核实。【已核实：按内容键共用，未改】
- **另议**：prepareProtectedRequest（service.go:192、203）对请求体整体复制了两次，每个 4 MiB 的请求多 12 MB。要去掉，先得确认各个 preparer 都不改写、也不持有请求体。

### 7.2 冲突热点

- **P1 分支**（wt-quota，quota-wip，9474ef3，基于 b19c2bc）改动的文件：
  - .env.example、README.md、README_en.md；
  - docs/development.md、logging.md、protocol.md；
  - internal/aistudio/accounts.go、stream_start.go；
  - internal/api/admin.go；
  - internal/app 下的 admin.go、build_pause.go（只改了注释）、drive_select.go、hot_config.go、lifecycle.go、other_queue.go、primary_models.go、queue_progress.go、quota_switch.go、runtime.go、startup_slots.go、worker_reset.go；
  - internal/config 下的 config.go、invalid.go；
  - tools/diag_busy.sh、diag_capacity.sh；
  - web/src 下的 SettingsPanel.vue、i18n.ts、types.ts。
- **和 P1 重叠的地方**：
  - runtime.go：批 3 的收尾顺序和账户快照；
  - admin.go：批 3 的事件队列；
  - accounts.go：批 2 的 CatalogModels 和 misc A；
  - types.ts：批 2 的 unavailable；
  - README 两份和 docs/protocol.md：几乎每批都会改。

  所以 P1 合入后再做批 2–4。
- **批与批之间**：
  - request.go 的 encodePart：批 2 的 []byte 对批 4 的显示名。
  - benefit.go：批 2 的 modelUnavailableReason 对批 4 的 RequestHeaderValue（③ 不做，已不存在）。
  - ModelsTable.vue、App.vue、UsagePanel：批 2 对 P3 的额度卡片。
- **多服务器**：
  - docs/cluster-plan.md:71/112/695 是按“x/crypto v0.55.0、go.sum 不变”设计的。批 4 只加 toolchain 行，不动 go.sum；x/crypto 的升级留给 C3。
  - 集群批 1b 给账本加 node 列（docs/cluster.md:610）时，沿用 migrate.go 的整表拷贝，不要引入原项目的 derived 重建。100 万条记录时两者分别是 2 分 8 秒和 3.2 秒。

### 7.3 未核实项

1. 用户的 `UPSTREAM_CHANNELS` 实际值，以及 Build 是否处在全局暂停：【已确认】12-07 `tools/diag_build.sh` 显示 `UPSTREAM_CHANNELS=playground`，本来就没开 Build，暂停与否与本机无关。
2. 新协议账户上，Build 应用代理是否另有变化：没有官网现场证据。【中】
3. 已迁移账户在官网实际走哪个接口：需要 HAR。哪边更接近官网现场：【小】【不再需要】号池里只有 1 个账户被迁移（12-07 `tools/diag_build.sh` 第 4 段），3.5 确定不做。
4. 请求形态 ①②③：没有抓包证据；主用模型有没有能力码 18、Plus 账户有多少，都要等用户核对；③ 原项目自己的文档前后矛盾。【已确认】用户 12-08：主力模型都带能力码 18，号池没有 Plus 账户，③ 不做；①② 照原项目在批 4 做了，仍没有抓包证据，上线后看 400 INVALID_ARGUMENT 的比例与带图、TTS 的成功率。
5. 模型轮里的 BMP、TIFF、GIF 上游收不收。【小】
6. AI Studio 的真实 DOM（ms-auth-request-dialog、variant="borderless"）没有在线核对。【中】
7. Go 版本相关：
   - 服务器上程序是用哪个 Go 版本编译的；【已确认】用户 12-08：go1.25.0。
   - 1.26 最新补丁号，离线查不到；【已确认】12-08 proxy.golang.org 的工具链版本列表里 1.26 最新是 go1.26.11，批 4 用它。
   - “Go 1.27 标准库是 Unicode 17”是推断【中】；
   - 新的 x/* 会不会把 go 行抬到 1.26【小】。
8. 号池里实际有没有“没有方法”的模型。原项目说现场遇到过；附二第 3 条能查。
9. 启动载入耗时：【已确认】12-07 用户日志显示载入 4705 个账户约 1.05 秒，第二节第 9 项不做。
10. Drive 授权账户的比例，以及换 token 往返的耗时。它们决定第 2 节第 10 项和 3.4 的价值。【3.4 不再需要】用户 12-08 已决定 3.4 不做；第 2 节第 10 项的改收尾顺序做不做，仍看这两项。
11. 目录私有副本真实占多少内存：真实目录大小未知。
12. 第 2 节第 4、7 项的工作量是本次合成估的，因为 frontend_ui 报告被截断。
13. “new-api 不中转 Gemini Live”是推断；“404 不在 new-api 默认的自动禁用条件里”来自记忆。【中】
14. 用户有没有开 `REQUEST_BODY_LOG`：决定第 2 节第 3 项的价值。
15. `-build` 写代码助手的额度有多大、可选哪些模型：即方案 B 的收益，未知。
16. 分叉 Build 通道和 Playground 的额度是否独立：分叉 README 说独立，原项目文档说免费账户共用同一模型的每日次数，未核实。

## 附一：Build 只读检查脚本（已放进 tools/diag_build.sh）

- 只读：不发网络请求，不改配置、记录和账户。
- 不输出密码、代理凭据、IP（含 IPv6）和 API key，邮箱打了码。
- 在 4 套模拟数据上跑过，跑前跑后文件都没变。60 万条请求记录时峰值内存约 23 MB，几秒跑完。
- 用 root 跑（或用运行服务的用户跑），才读得到服务写成 0600 的 .env、账本与模型目录缓存，还能看到运行中的程序是否有环境变量覆盖了 .env；运行日志一般谁都能读。读不到 .env 时第 1 段写“无法判断”，其他段读不到时写明，和“找不到”分开写。

服务器更新到含批 1 的代码后，在程序目录执行，默认看最近 7 天：

```bash
cd /www/wwwroot/Chat2API/build && bash tools/diag_build.sh            # 最近 7 天
cd /www/wwwroot/Chat2API/build && DAYS=14 bash tools/diag_build.sh    # 最近 14 天（账本只保留约 90 天）
```

- 脚本只读文件，跑它不需要重启。批 1 本身只有脚本与文档：`git reset --hard` 之后可以先跑脚本，再按需要 `./start.sh build`、`./start.sh restart`（同时更新到的程序改动要重启才生效）。
- 也可以只把 `tools/diag_build.sh` 拷到服务器上，用 `APP=/www/wwwroot/Chat2API/build bash diag_build.sh` 运行。
- 已经重启过（含重建生成服务）的，暂停状态从头判定，第 3 段多半只能写“启动后已清零”：过十几分钟、有请求经过 Build 之后再跑一次。Build 仍被停用时，10 分钟内 3 个账号遇到就会重新全局暂停。

依次输出 4 段：配置（生效的上游通道）、用量账本、运行日志里 Build 的暂停与恢复、模型目录缓存。各段的内容、`APP`、`PYTHON` 等参数见脚本开头的说明与 README 的“官网停用 Build 通道的生成”一节。

结果怎么看：
- 第 1 段“生效的上游通道”里没有 `build`：Build 怎么变都和你无关。写“读不到 .env，无法判断”时，换 root 再跑。写“服务不接受”时，`UPSTREAM_CHANNELS` 写错了（空、playground 与 build 以外的值或重复），服务启动或重建生成服务时会报错，先按提示改正。
- 有 `build`，同时满足下面两条，说明 Build 在你这里实际已经停用：
  - 第 2 段 Build 上失败的尝试几乎都是 `PROXY_GENERATION_DISABLED`；
  - 第 3 段最后一次是“全局暂停”，或者只剩“试探”（第 3 段数的“试探”是日志里的“Build 生成暂停中，这次请求作为试探改走 Build”，只在全局暂停中写；按账号暂停到期后的试探不写这一行），之后都没有“恢复”，也没有“服务启动”。第 3 段的“→”结论行会写明。

  这时 Playground 能接的请求都在 Playground 完成（只能经 Build 调用的模型返回 503，超过 Playground 输入上限的返回 400）。可以把上游通道改成 `playground`（保存后立即生效），可改可不改：
  - 好处：省掉每半小时一次的试探；
  - 代价：之后不再试探，官网恢复 Build 后不会自动用回；只在 Build 目录里的模型（如 `gemini-4-argon`）在改回之前从模型列表消失、用不了；输入超过 Playground 账号上限（如 131072 token）的请求，不再返回写明上限、客户端能压缩上下文后重试的 400（OpenAI 附 `context_length_exceeded`，Anthropic 以 `prompt is too long:` 开头），改为和安全拦截一样的 400（`PROHIBITED_CONTENT`，OpenAI 为 `content_policy_violation`），靠前者自动压缩上下文的客户端会卡住。用这类模型、或客户端常发超长上下文的话，建议不改；
  - 第 1 段写明 `UPSTREAM_CHANNELS` 来自进程环境时，管理页保存改不了它，要改启动环境。
- 有 `build`，而且最终走 Build 完成的请求不少：Build 对你的账号还能用，保持现状。
- 第 4 段“带 [null,null,1,2] 的”多于 0 份：号池里有被 Google 迁移的账户，对应 3.5，和 Build 无关。
- 第 3 段是按日志推断的，不是现在的状态：
  - 只读 `.log` 与 `.1`。暂停与恢复只在状态变化时各写一行，全局暂停持续较久时，那一行可能已随日志轮转删掉；试探行只在全局暂停中写，所以只剩试探也算全局暂停；
  - 暂停状态不持久化，服务重启或重建生成服务后从头判定，所以最后一次暂停之后有“服务启动”时，状态已清零，过十几分钟、有请求经过 Build 之后再跑一次；
  - 现在是否全局暂停，以 `bash tools/diag_start.sh` 状态段的“Build 通道：…”、管理页“服务配置 → 上游通道”下方或 `GET /api/status` 的 `build_channel` 为准。

## 附二：其他只读查看

1. 现在的程序是用哪个 Go 版本编译的（对应 3.2）：
```bash
go version /www/wwwroot/Chat2API/build/aistudio2api
```

2. 启动时载入账户花了多久（对应第二节第 9 项）。看“1/3”和紧接着的“2/3”两行差几秒：
```bash
cd /www/wwwroot/Chat2API/build && grep -h "运行时装配 | [12]/3" logs/aistudio2api.log.1 logs/aistudio2api.log 2>/dev/null | tail -6
```

3. 各号池有没有调不了的模型（对应第二节第 1 项），哪些模型带能力码 18（对应 3.3）。
   - 2048 是默认端口，改过的话换成你的。
   - 把 `<你的密钥>` 换成本服务的 API 密钥。命令在你自己的服务器上跑，密钥不要发到聊天里。
```bash
for p in "" /pro /ultra; do
  echo "== 号池 ${p:-默认}"
  curl -s "http://127.0.0.1:2048$p/v1/models" -H "Authorization: Bearer <你的密钥>" | python3 -I -c '
import json, sys
try:
    data = json.load(sys.stdin)["data"]
except Exception:
    sys.exit("读不到模型列表（检查端口和密钥）")
print("没有调用方法的模型：", " ".join(m["id"] for m in data if not m.get("supported_generation_methods")) or "无")
print("带能力码 18 的模型：", " ".join(m["id"] for m in data if (m.get("capabilities") or {}).get("capability_code_18")) or "无")
'
done
```

4. 在管理页看两个数，不用命令：
   - Plus 账户有几个（对应 3.3 第 3 处）；
   - 侧栏“Drive 授权 · 可用 / 不可用 / 未知”的比例（对应第二节第 10 项和 3.4）。
