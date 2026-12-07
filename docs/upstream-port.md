# 原项目 v0.3.16 / v0.3.17 移植计划（不含 -build）

> **状态（2026-12-07）**：评估已完成，等用户对第六节的事项做决定；用户已明确 `-build` 写代码助手模型不做。本文随实施推进更新，文中的文件位置以评估时的代码为准，实施时以最新代码为准。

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
4. **想确认的话，可以跑附一的只读脚本**（可选）。如果结果显示 Build 已经全局暂停，你可以在设置页把“上游通道”（`UPSTREAM_CHANNELS`）改成 `playground`，保存后立即生效，能省掉每半小时一次的试探。不改也不影响使用。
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
| 9 | 启动时并行载入账户 | 按 1.24 万个模拟账户测，每次启动或重启少等 3～5 秒。先看附二第 2 条，现在不到 2 秒的话就不做 | 约 0.5 天 |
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
- 和整台机器比，这两项都不大。卡死的主因是浏览器：重启后约占 80 GB，主程序约 1.4 GB。

## 三、需要用户特批的改动

### 3.1 bindingPrompt 换一种写法，结果逐字节不变（我倾向批）
- 是什么：只换 service.go 里 `bindingPrompt` 的实现方式，组成规则不变。它是交给 WAA 算签名的那段原文，按你的规定不能随便改。
- 好处：带图请求少占内存、少用一点 CPU。每张走内联的 4 MB 图约少分配 11 MB。顺带去掉 Build 请求里一次白算。
- 不改：没有功能影响。
- 风险：结果只要差一个字节，带图请求就会被官网拒绝。已经用 20 万组随机输入比对过，结果完全相同，现有测试全部通过。把握：大。
- 工作量：1～2 小时。上线后我会再用排查地址拿同一个带图请求核对一次。

### 3.2 Go 编译器升到 1.26 的最新补丁版（推荐批）
- 是什么：go.mod 里加一行 `toolchain`，`go 1.25.0` 那行不动。以后 `./start.sh build` 会用新的补丁版编译。
- 为什么：你的服务器大概率还在用 go1.25.0 编译。这是 1.25 的第一个版本，1.25 已经停止维护，标准库的安全修复只能靠升级拿到。
- 风险：低。
  - 发给 Google 的 TLS 和 HTTP2 特征由 Camoufox 或专门的库生成，不随编译器变。
  - 不改任何禁区文件。
- 先做：在服务器上跑附二第 1 条，看现在的程序是用哪个版本编译的，把结果发我。
- 工作量：约 0.5 天。把握：中。
- 不包括 x/net、x/crypto 等依赖库升级，那些会动到网络特征，推荐不做。

### 3.3 Playground 请求和官网对齐的三处（先核对，再决定）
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

### 3.4 Drive token 按账户缓存（等数据再定）
- 是什么：带图请求不再每次都重新换一次 Drive token，改成每个账户缓存 50 分钟。这会改动上传部分发请求的次数，属于禁区边缘。
- 推荐：先做第二节第 10 项的上传计时，看 1～2 天数据。换 token 的时间占比明显再批。Drive 授权的账户少的话，多半不用做。

### 3.5 被 Google 迁移的账户，gemini-4 要不要改回官网的“后台任务”接口（推荐暂不做）
- 现状：官网对这些账户发的是后台任务请求。我们从 7c1fa50 起对所有账户都直接发普通生成请求，现网 gemini-4-argon、gemini-4-neon 都正常。原项目提醒这样“和官网不同，可能触发风控”。
- 改的话：要新写一整条后台任务的流程，签名原文也会变（禁区），工作量不小。
- 推荐：现在不做。等 diag_403.sh 第 9 段显示被迁移账户的 403 明显偏高时再说。

### 3.6 Drive 授权按钮（第二节第 6 项）
要改 camoufoxnative/drive.go 里找按钮的写法，点击方式不变。我认为属于你允许的“页面适配”，请确认。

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
| 进行中 | 额度 P1 收尾、推送 | — |
| 1 | 批 1：附一的检查脚本放进仓库（`tools/diag_build.sh`），README 和文档写清 Build 通道和原项目“Build 新协议”的区别 | 约 0.5 天 |
| 2 | 批 2：小修，第二节第 1～6 项，加 12、14 | 约 2～2.5 天 |
| 3 | 批 3：性能和体验，第二节第 7～10 项，加管理页推送 | 约 3.5～5 天 |
| 4 | 批 4：你批了的特批项（3.1、3.2、3.3） | 约 1～1.5 天 |
| 5 | 额度 P2/P3，加号池额度一览（第 11 项） | 原计划再加 1～1.5 天 |
| 6 | 模型目录只存一份 | 约 1～2 天 |
| 7 | 多服务器 1a，然后 1b、2、3 | 原计划 |

说明：
- 上表是一个人手工做的工作量。我是连续做的，实际用时会短不少，但每批都要两轮复查和门禁，大约每批多 3～6 小时。
- P1 改了不少和批 2～4 重叠的文件，所以先把 P1 推上去，再做批 2～4，冲突最少。
- 如果整机卡死还经常发生，你可以让我把多服务器提前。

## 六、待用户决定的事项

用户回复“按推荐”即同意下面全部推荐：

1. 第二节：做 1～10、12、14，不做 13，11 并入 P3。
2. 第 6 项 Drive 按钮：按“页面适配”处理。
3. 3.1 bindingPrompt 换写法：批。
4. 3.2 Go 编译器升级：批。另外请把附二第 1 条的输出发我。
5. 3.3 请求对齐：先把附二第 3 条的输出和 Plus 账户数发我，我再给建议。
6. 3.4 Drive token 缓存：等数据再定。
7. 3.5 迁移账户的任务接口：暂不做。
8. 顺带发现的两项：管理页推送放进批 3，模型目录只存一份放在 P2/P3 之后。
9. 可选：跑附一，把结果发我。如果 Build 已经全局暂停，要不要把上游通道改成只走 playground，由你决定。

## 七、实施细节（技术附录）

### 7.1 每批的文件、关键位置与测试

#### 批 1：Build 方案 A（0.5 天）
- **文件**：
  - 新增 tools/diag_build.sh，内容是 build_check.sh 原文；脚本正文不改，最多在文件头补一行用法注释。
  - README.md 和 README_en.md 的诊断段（diag_403 第 9 段的说明在 README.md:220 附近）加三样：用法；读法（正文 1.3 的四条）；说明分叉的 build 是应用代理，原项目的 assistant 通道（`-build`）分叉没有。
  - docs/build.md 开头补一句同样的区分。
  - 没有新配置项，不改 .env.example。
- **冲突**：P1 改了 README.md 和 README_en.md（各 +27 行），合并时手工对齐。
- **测试**：
  - `bash -n`。
  - 用几套模拟的程序目录（完整数据、带 WAL 的账本、空目录、只开 Playground）各跑一遍，输出与评估时的结果一致。
  - 跑前跑后 sha256 不变。
  - 输出里不能出现合成数据中的明文邮箱、代理口令、IP、`sk-`/`AIza` key。

#### 批 2：小修（约 2–2.5 天，可选项另加约 1 天）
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

#### 批 3：性能与体验（约 2.5–3 天）
1. **日志漂移**：
   - 位置：App.vue:1062-1067 的 flushLogs 从头部 splice；LogsPanel.vue:46 的 ROW_HEIGHT=30、:94 的 rows=groupLogs、:157-171 的虚拟窗口、:266-291 的 autoScroll。
   - 修法：不在底部时，按被丢掉的显示行数把 scrollTop 往回减 `n*30`。注意这里的行是 groupLogs 分组之后的行，不是日志条数。
   - 缓冲保持 1500。
2. **事件队列与账户快照**：
   - 把 app/admin.go:2153-2265（newEventSubscriber、enqueueLocked、trimPendingLocked、activate、next）换成原项目 request_registry.go 的 O(1) 版本；常量沿用分叉 admin.go:89-93 的值。
   - 新增 accountsPublishMu 和 publishAccounts。
   - 抽出 adminAccountsSnapshot(pool, workers)，给 Accounts、publishModelAccessNow（runtime.go:3714）、publishRuntimeSnapshot（admin.go:1230）共用。ipPool().markAccounts 和 markExtraAccounts 现在在 admin.go:292-300 与 runtime.go:3721-3728 各写了一份，一并收进去。
   - 不搬原项目 markAuthenticationRequired 里的同步推送。
   - 测试：新旧队列做差分测试，结果一致。
   - 锁顺序：accountsPublishMu → pool.mu / proxyPool.mu → registry.mu → subscriber.mu。
3. **并行载入**：
   - account_discover.go:74-111 LoadTolerant 读文件那一段改成 max(GOMAXPROCS,8) 个 worker（原项目 accounts.go:757-776）；读完后的处理仍按目录顺序单线程做。
   - 覆盖度：pool_catalog_cache.go:295-299 改成一遍查表，保留 tierRuleAllowsAccountModelLocked。
   - 前提：服务器日志里 1/3 到 2/3 的间隔不少于 3 秒（附 3 第 2 条）。
4. **收尾顺序**：
   - app/runtime.go:7660-7690 改成先 close(destination)，再 Cleanup、Release；Release 出错只写日志，不再往已关闭的流里发。
   - 要保证清理仍在释放租约之前完成，账户占用数在清理之后才减少。
   - 换号前的同步清理（6299-6301）留待以后再评估。
   - 上传计时：在 upload.go 和 drive_memory.go 的“内联附件处理完成”那行加 `换token=…|上传=…`，另记一行“临时 Drive 副本删除 | 个数 | 耗时”。只加计时，不改 upload.go 的并发和请求形态，评审时要确认这一点。
   - 先看 Drive 授权账户的比例：可用的很少，就往后放。

#### 批 4：特批项（批准后做）
1. **bindingPrompt**：
   - service.go:243-264 改成两遍写法：先累计长度，再 `Builder.Grow`，用 `base64.NewEncoder` 直接写入。attachYouTubeMedia 每轮只调一次，把结果存起来。保留 ErrInvalidArgument 的包装。
   - DoProtected（service.go:111-118）改成 if/else。
   - 测试：
     - 把旧实现留在 _test.go 里作对照，用固定种子跑至少 20 万组随机输入。
     - 跑 compatibility_test、interaction_binding_test、interaction_image_test、interaction_steps_test。
     - 上线后用 `/trace/` 比对 interaction.go:409-410 记录的 binding 字节数和 sha256。
2. **请求形态 ①②③**：
   - ①：request.go 的 encodeContent 加序号参数：所有角色都计数，只给没有文件名的 user 轮命名，和 upload.go:870 的 inline-media-N 保持一致；encodePart 写 Blob field 6；compatibility_test.go:293 的调用点跟着改。
   - ②：generate.go:249 的 wire[13] 改为“EnhancedCivicAnswers 且输出模态不含 3”。models.go 的 GenerationDefaults 新字段要加 `json:"-"`，否则 catalog_restore.go:72 的内容键会变一次、触发全部目录缓存重写；能力码 18 在 models.go:238 已经记成 capability_code_N。
   - ③：benefit.go:53-65 加 RequestHeaderValue（Plus 返回空），applyBenefitTier（:120-131）改用它。camoufoxnative/protected.go:194 本来就跳过空头，不用改。
   - 文档：docs/protocol.md:27、186 的权益表，GenerationConfig 第 14 项和 Blob field 6 的说明，docs/build.md:70 附近的请求头说明。
   - 冲突：和批 2 的 []byte 改动在 encodePart 的同一个内联分支里，先做批 2 再 rebase。
   - 测试：
     - 四种权益 × 带或不带权益头的方法，包括 ProxyUnaryCall 和 Interaction。
     - config[13] 的四种情形。
     - 命名：跨轮序号正确；CountTokens 带名字；换成 Drive 引用后不受影响；bindingPrompt 输出不变。
     - go vet，加 -race。
     - 上线后观察 400 INVALID_ARGUMENT 的比例、Plus 账户的 403 与输入超限、图片和 TTS 的成功率，并对比 diag_403.sh 前后的结果。
3. **工具链**：
   - go.mod 第 3 行后加 `toolchain go1.26.<最新补丁>`。补丁号离线查不到，落地时到 go.dev/dl 确认。
   - tools/report.sh:63 加 `go version "$APP_DIR/aistudio2api"`。
   - .github/workflows/build.yml:103-107 的最低版本检查改成显式安装 1.25.0。推断 setup-go 的 go-version-file 遇到 toolchain 行会改装 toolchain 写的版本。
   - 同步文案：README.md:59/92/119、README_en.md:73/106/133、docs/development.md:12、start.sh:346/389 里“Go 1.25+、自动下载”的说法。
   - 测试：
     - `GOTOOLCHAIN=go1.25.0 go test -race ./...`。
     - 在有网的机器上，用新工具链跑 go vet、`go test -race`，并用 govulncheck 对两个版本各跑一次做对比。
     - 服务器重建后冒烟：Playground 流式、HTTPS 与 SOCKS5 代理出口、proxy_probe、附件上传。
     - 对比升级前后的 RSS 和 CPU。
4. **Drive token 缓存**（等数据）：
   - drive_memory.go:354-359 的 accessTokenForLease 按“账户对象＋认证代次”缓存 50 分钟，同账户的并发请求合并成一次。
   - upload.go 的上传、下载、删除遇到 401 时作废缓存、重新换，只重试一次。
   - Drive 授权记忆的语义不变；token 不进日志和界面。

#### 并入 P3：号池额度一览（1–1.5 天）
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
- **目录共用**：
  - 相关位置：accounts.go:3112 的 SetCatalog 每次都复制；Build 目录在 channel.go:60；CachedModels 在 service.go:389-400；catalogApplyInterval 在 runtime.go:2704；另见 catalog_sync.go:686-699、1085-1095。
  - 方向：目录指纹相同时复用已有切片；CachedModels 先按切片是否同一份去重。
  - Client 侧的 loadModels、PrimeAccountCatalog 是否也有同样的复制，未核实。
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
  - benefit.go：批 2 的 modelUnavailableReason 对批 4 的 RequestHeaderValue。
  - ModelsTable.vue、App.vue、UsagePanel：批 2 对 P3 的额度卡片。
- **多服务器**：
  - docs/cluster-plan.md:71/112/695 是按“x/crypto v0.55.0、go.sum 不变”设计的。批 4 只加 toolchain 行，不动 go.sum；x/crypto 的升级留给 C3。
  - 集群批 1b 给账本加 node 列（docs/cluster.md:610）时，沿用 migrate.go 的整表拷贝，不要引入原项目的 derived 重建。100 万条记录时两者分别是 2 分 8 秒和 3.2 秒。

### 7.3 未核实项

1. 用户的 `UPSTREAM_CHANNELS` 实际值，以及 Build 是否处在全局暂停：等脚本结果。
2. 新协议账户上，Build 应用代理是否另有变化：没有官网现场证据。【中】
3. 已迁移账户在官网实际走哪个接口：需要 HAR。哪边更接近官网现场：【小】
4. 请求形态 ①②③：没有抓包证据；主用模型有没有能力码 18、Plus 账户有多少，都要等用户核对；③ 原项目自己的文档前后矛盾。
5. 模型轮里的 BMP、TIFF、GIF 上游收不收。【小】
6. AI Studio 的真实 DOM（ms-auth-request-dialog、variant="borderless"）没有在线核对。【中】
7. Go 版本相关：
   - 服务器上程序是用哪个 Go 版本编译的；
   - 1.26 最新补丁号，离线查不到；
   - “Go 1.27 标准库是 Unicode 17”是推断【中】；
   - 新的 x/* 会不会把 go 行抬到 1.26【小】。
8. 号池里实际有没有“没有方法”的模型。原项目说现场遇到过；附 3 第 3 条能查。
9. 启动载入耗时：附 3 第 2 条能查。
10. Drive 授权账户的比例，以及换 token 往返的耗时。它们决定第 2 节第 10 项和 3.4 的价值。
11. 目录私有副本真实占多少内存：真实目录大小未知。
12. 第 2 节第 4、7 项的工作量是本次合成估的，因为 frontend_ui 报告被截断。
13. “new-api 不中转 Gemini Live”是推断；“404 不在 new-api 默认的自动禁用条件里”来自记忆。【中】
14. 用户有没有开 `REQUEST_BODY_LOG`：决定第 2 节第 3 项的价值。
15. `-build` 写代码助手的额度有多大、可选哪些模型：即方案 B 的收益，未知。
16. 分叉 Build 通道和 Playground 的额度是否独立：分叉 README 说独立，原项目文档说免费账户共用同一模型的每日次数，未核实。

## 附一：Build 只读检查脚本（批 1 会放进 tools/diag_build.sh）

- 只读：不发网络请求，不改配置、记录和账户。
- 不输出密码、代理凭据、IP 和 API key，邮箱打了码。
- 在 4 套模拟数据上跑过，跑前跑后文件都没变。60 万条请求记录时只占约 18 MB 内存，几秒跑完。
- 用 root 跑，还能看到运行中的程序是否有环境变量覆盖了 .env。

把下面整段复制，粘到服务器终端。它会先把脚本写到 `/tmp/build_check.sh`，再到程序目录执行，默认看最近 7 天。想看 14 天，把最后一行改成 `cd /www/wwwroot/Chat2API/build && DAYS=14 bash /tmp/build_check.sh`。

```bash
cat > /tmp/build_check.sh <<'BUILD_CHECK_EOF'
#!/usr/bin/env bash
# Build 通道只读检查（合成数据试跑过；不改任何配置、记录与账户，不发网络请求，不输出密码、代理凭据、IP 与 API key，邮箱打码）
# 用法：在程序目录里执行  bash build_check.sh            （默认看最近 7 天）
#       或              APP=/opt/aistudio2api DAYS=14 bash build_check.sh
# 读：.env 的白名单项、本机 aistudio2api 进程环境里的同名项（读得到时）、runtime/requests.db（只读打开）、
#     logs/aistudio2api.log 与 .1 里含 Build 暂停/恢复字样的行、runtime/model-catalogs/ 的 index.json 与 blobs、auth/ 下的账户目录名
set -u
APP="${APP:-$(pwd)}"
DAYS="${DAYS:-7}"
command -v python3 >/dev/null 2>&1 || { echo "需要 python3"; exit 1; }
# 本机进程环境里的同名项（与程序一致：非空的进程环境覆盖 .env）：只取白名单键，读不到（非 root）时说明
PROC_ENV=""
for p in $(pgrep -x aistudio2api 2>/dev/null); do
  d="$(readlink "/proc/$p/cwd" 2>/dev/null)" || continue
  [ "$(readlink -f "$d")" = "$(readlink -f "$APP")" ] || continue
  if [ -r "/proc/$p/environ" ]; then
    PROC_ENV="$PROC_ENV$(tr '\0' '\n' < "/proc/$p/environ" | grep -E '^(UPSTREAM_CHANNELS|STREAM_PLAYGROUND_MODELS|WAA_BACKEND|AISTUDIO_AUTH_STATES)=.*[^[:space:]]' | sed "s/^/pid=$p /")
"
  else
    PROC_ENV="${PROC_ENV}pid=$p 进程环境读不到（换 root 执行才能看进程环境是否覆盖 .env）
"
  fi
done
WORK="$(mktemp -d)" || { echo "建临时目录失败"; exit 1; }
trap '[ -n "${WORK:-}" ] && [ -d "$WORK" ] && rm -rf -- "$WORK"' EXIT
APP="$APP" DAYS="$DAYS" PROC_ENV="$PROC_ENV" WORK="$WORK" python3 -I - <<'PY'
import collections, datetime, json, os, re, shutil, sqlite3, urllib.parse

APP, DAYS, WORK = os.environ["APP"], int(os.environ.get("DAYS") or 7), os.environ["WORK"]
EMAIL = re.compile(r"([A-Za-z0-9._+-]{1,64})(?:@|%40)([A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,})")
SECRETS = [(re.compile(r"AIza[0-9A-Za-z_\-]{16,}"), "AIza***"), (re.compile(r"\bsk-[A-Za-z0-9_\-]{6,}"), "sk-***"),
           (re.compile(r"ya29\.[0-9A-Za-z_\-.]+"), "ya29.***"), (re.compile(r"([A-Za-z][A-Za-z0-9+.\-]*://)[^/\s:@]+:[^/\s@]+@[^/\s]*"), r"\1***:***@***"),
           (re.compile(r"\b(?:\d{1,3}\.){3}\d{1,3}(?::\d+)?\b"), "<IP>")]


def mask(text):
    text = str(text or "")
    for pattern, repl in SECRETS:
        text = pattern.sub(repl, text)
    return EMAIL.sub(lambda m: m.group(1)[:2] + "***@***", text)


def short(text, limit=150):
    text = re.sub(r"\s+", " ", mask(text)).strip()
    return text if len(text) <= limit else text[:limit] + "…"


print("==================== Build 通道只读检查 %s ====================" % datetime.datetime.now().astimezone().strftime("%F %T %z"))
print("程序目录：%s；统计最近 %d 天" % (mask(APP), DAYS))

# ---------- 1. 配置 ----------
print("\n== 1. 配置（只列与通道有关的非敏感项）")
WANTED = ("UPSTREAM_CHANNELS", "STREAM_PLAYGROUND_MODELS", "WAA_BACKEND", "AISTUDIO_AUTH_STATES")
env = {}
try:
    with open(os.path.join(APP, ".env"), encoding="utf-8", errors="replace") as handle:
        for line in handle:
            line = line.strip()
            if not line or line.startswith("#") or "=" not in line:
                continue
            key, value = line.split("=", 1)
            key = key.strip()
            if key.startswith("export "):
                key = key[len("export "):].strip()
            if key in WANTED:
                env[key] = value.strip().strip('"').strip("'")
except OSError as error:
    print(".env 读不到（%s）" % type(error).__name__)
for key in WANTED:
    shown = env.get(key)
    print("  %s=%s" % (key, mask(shown) if shown is not None else "（.env 没写，按默认值%s）" % (
        "：playground,build" if key == "UPSTREAM_CHANNELS" else "：camoufox" if key == "WAA_BACKEND" else "")))
channels = [c.strip().lower() for c in (env.get("UPSTREAM_CHANNELS") or "playground,build").split(",") if c.strip()]
proc = os.environ.get("PROC_ENV", "").strip()
if proc:
    print("  运行中进程的环境（覆盖 .env）：")
    for line in proc.splitlines():
        print("    " + mask(line))
        if "UPSTREAM_CHANNELS=" in line:
            channels = [c.strip().lower() for c in line.split("UPSTREAM_CHANNELS=", 1)[1].split(",") if c.strip()]
else:
    print("  （本机没有找到在这个目录运行的 aistudio2api 进程，或进程环境里没有这几项；管理页保存的设置写在 .env 里）")
print("  → 生效的上游通道：%s；%s" % (",".join(channels) or "（空）",
      "启用了 Build 应用代理通道" if "build" in channels else "没有启用 Build 通道，Build 的任何变化都影响不到生成"))

# ---------- 2. 账本 ----------
print("\n== 2. 请求账本 runtime/requests.db（最近 %d 天）" % DAYS)
db = os.path.join(APP, "runtime", "requests.db")


def open_db(path):
    if not os.path.isfile(path):
        return None, "找不到 %s" % path
    try:
        uri = "file:" + urllib.parse.quote(os.path.abspath(path)) + "?mode=ro"
        if not os.path.exists(path + "-wal"):
            uri += "&immutable=1"
        conn = sqlite3.connect(uri, uri=True, timeout=15)
        conn.execute("PRAGMA query_only = ON")
        conn.execute("SELECT 1 FROM requests LIMIT 1").fetchall()
        return conn, ""
    except Exception as error:
        first = str(error)
    try:  # 只读打开失败（-shm 没有权限等）时复制到临时目录再读，程序目录不动
        copy = os.path.join(WORK, "requests.db")
        shutil.copyfile(path, copy)
        if os.path.isfile(path + "-wal"):
            shutil.copyfile(path + "-wal", copy + "-wal")
        conn = sqlite3.connect(copy, timeout=15)
        conn.execute("SELECT 1 FROM requests LIMIT 1").fetchall()
        return conn, "只读打开失败（%s），改读临时副本" % first
    except Exception as error:
        return None, "账本读不出：%s；%s" % (first, error)


def category(error):
    text = error or ""
    if "PROXY_GENERATION_DISABLED" in text:
        return "PROXY_GENERATION_DISABLED（官网停用 Build 代理生成）"
    if re.search(r"HTTP 429|RESOURCE_EXHAUSTED|exhausted|quota|额度|冷却", text, re.I):
        return "429/额度/冷却"
    if re.search(r"HTTP 403|PERMISSION_DENIED|permission|verify|验证", text, re.I):
        return "403/权限/验证"
    if re.search(r"HTTP 5\d\d|Internal error|unavailable", text, re.I):
        return "上游 5xx"
    if re.search(r"deadline|timeout|超时", text, re.I):
        return "超时"
    if re.search(r"协议|EOF|没有完成的回复|protocol", text, re.I):
        return "协议/流中断"
    return "其他"


conn, note = open_db(db)
if conn is None:
    print(note)
else:
    if note:
        print(note)
    since = int((datetime.datetime.now().timestamp() - DAYS * 86400) * 1000)
    cursor = conn.execute("SELECT time, channel, status, state, error, attempts FROM requests WHERE time >= ?", (since,))
    total, finals, build_states, failed = 0, collections.Counter(), collections.Counter(), collections.Counter()
    attempt_count, rescued, per_day, accounts, disabled_final = 0, 0, collections.Counter(), set(), 0
    reasons, texts = collections.Counter(), collections.Counter()
    for at, channel, status, state, error, raw_attempts in cursor:  # 边读边统计，不把几天的记录一次读进内存
        if isinstance(error, bytes):
            error = error.decode("utf-8", "replace")
        if isinstance(raw_attempts, bytes):
            raw_attempts = raw_attempts.decode("utf-8", "replace")
        total += 1
        finals[channel or "（未选到通道）"] += 1
        if channel == "build":
            build_states[(state, status)] += 1
            if state != "completed" and error:
                failed[short(error)] += 1
        if error and "PROXY_GENERATION_DISABLED" in error:
            disabled_final += 1
        if not raw_attempts or "build" not in raw_attempts:
            continue
        try:
            items = json.loads(raw_attempts) or []
        except ValueError:
            items = []
        build_items = [a for a in items if isinstance(a, dict) and a.get("channel") == "build"] if isinstance(items, list) else []
        if build_items and channel == "playground" and state == "completed":
            rescued += 1
        for a in build_items:
            attempt_count += 1
            accounts.add(a.get("account") or "")
            per_day[datetime.datetime.fromtimestamp(at / 1000).strftime("%m-%d")] += 1
            reasons[category(a.get("error"))] += 1
            texts[short(a.get("error"))] += 1
    print("请求 %d 个；按最终通道：%s" % (total, "，".join("%s %d" % kv for kv in finals.most_common()) or "无"))
    if build_states:
        print("最终走 Build 的 %d 个：%s" % (sum(build_states.values()), "，".join("%s/%s %d" % (state, status, n) for (state, status), n in
              build_states.most_common())))
        for text, n in failed.most_common(5):
            print("  失败 %d 次：%s" % (n, text))
    print("Build 上失败后换走的尝试 %d 次（涉及 %d 个账户）；其中之后在 Playground 完成的请求 %d 个；最终错误带 PROXY_GENERATION_DISABLED 的请求 %d 个" % (
        attempt_count, len([a for a in accounts if a]), rescued, disabled_final))
    if attempt_count:
        for name, n in reasons.most_common():
            print("  按原因：%s %d 次" % (name, n))
        for text, n in texts.most_common(5):
            print("  原文 %d 次：%s" % (n, text))
        print("  按天：%s" % "，".join("%s %d" % kv for kv in sorted(per_day.items())))
    latest = conn.execute("SELECT MAX(time) FROM requests").fetchone()[0]
    if latest:
        print("账本最新一条：%s" % datetime.datetime.fromtimestamp(latest / 1000).astimezone().strftime("%F %T %z"))
    conn.close()

# ---------- 3. 运行日志 ----------
print("\n== 3. 运行日志里的 Build 暂停与恢复（logs/aistudio2api.log 与 .1）")
KEYS = (("官网停用了 Build 通道的生成（PROXY_GENERATION_DISABLED），暂停 Build", "暂停"), ("Build 通道的生成已恢复，解除暂停", "恢复"),
        ("Build 生成暂停中，这次请求作为试探改走 Build", "试探"), ("改走 Playground 重试", "当次改走 Playground"))
events, seen_files = [], 0
for name in ("aistudio2api.log.1", "aistudio2api.log"):
    path = os.path.join(APP, "logs", name)
    if not os.path.isfile(path):
        continue
    seen_files += 1
    with open(path, "rb") as handle:
        for raw in handle:
            if b"Build" not in raw:
                continue
            try:
                item = json.loads(raw)
            except ValueError:
                continue
            message = str(item.get("msg") or "")
            for key, kind in KEYS:
                if key in message:
                    scope = "全部账号" if "范围=全部账号" in message else ("该账号" if "范围=该账号" in message else "")
                    events.append((str(item.get("time") or ""), kind, scope, mask(item.get("source"))))
if not seen_files:
    print("没有运行日志")
elif not events:
    print("没有 Build 暂停、恢复与试探的记录（启用了 Build 且没有这些行时，说明这段日志里 Build 没有遇到 PROXY_GENERATION_DISABLED）")
else:
    counts = collections.Counter((kind, scope) for _, kind, scope, _ in events)
    print("、".join("%s%s %d 行" % (kind, "（%s）" % scope if scope else "", n) for (kind, scope), n in sorted(counts.items())))
    for at, kind, scope, source in [e for e in events if e[1] in ("暂停", "恢复")][-5:]:
        print("  %s %s%s 来源=%s" % (at[:19], kind, "（%s）" % scope if scope else "", source))
    last = [e for e in events if e[1] in ("暂停", "恢复")]
    if last and last[-1][1] == "暂停" and last[-1][2] == "全部账号":
        print("  → 最近一次是全局暂停、之后没有恢复：Build 现在不接生成，请求都走 Playground（每 30 分钟左右放一个请求去试探）")

# ---------- 4. 模型目录缓存 ----------
print("\n== 4. 模型目录缓存 runtime/model-catalogs/")
cat_dir = os.path.join(APP, "runtime", "model-catalogs")
GEMINI4 = re.compile(r"^(?:models/)?gemini-4(?![0-9])", re.I)
try:
    with open(os.path.join(cat_dir, "index.json"), encoding="utf-8") as handle:
        index = json.load(handle)
    entries = index.get("accounts") if isinstance(index, dict) and index.get("version") == 1 else None
    if not isinstance(entries, dict):
        print("index.json 的版本或格式不认识（version=%s），确认脚本与程序是同一版本" % (index.get("version") if isinstance(index, dict) else "?"))
except (OSError, ValueError) as error:
    entries = None
    print("index.json 读不出（%s）" % type(error).__name__)
if isinstance(entries, dict):
    pool = set()
    for root in (os.environ.get("AISTUDIO_AUTH_STATES") or env.get("AISTUDIO_AUTH_STATES") or "auth").split(","):
        root = root.strip()
        path = root if os.path.isabs(root) else os.path.join(APP, root)
        if os.path.isdir(path):
            for item in os.scandir(path):
                if item.is_dir() and any(os.path.isfile(os.path.join(item.path, f)) for f in ("account.json", "storage-state.json")):
                    pool.add(item.name)
    live = {k: v for k, v in entries.items() if not pool or k in pool}
    build_synced = sum(1 for v in live.values() if isinstance(v, dict) and v.get("bs"))
    build_models = sum(1 for v in live.values() if isinstance(v, dict) and v.get("b"))
    print("目录缓存里有记录的号池账户 %d 个（账户目录里共 %d 个）；同步过 Build 目录的 %d 个，其中 Build 目录非空的 %d 个" % (len(live), len(pool), build_synced, build_models))
    blobs = collections.defaultdict(list)
    for account, value in live.items():
        if isinstance(value, dict) and value.get("p"):
            blobs[value["p"]].append(value.get("t"))
    marked, plain, bad = [], [], 0
    for key, tiers in blobs.items():
        try:
            with open(os.path.join(cat_dir, "blobs", key + ".json"), encoding="utf-8") as handle:
                raw = json.load(handle).get("raw")
            rows = raw[0] if isinstance(raw, list) and raw and isinstance(raw[0], list) else None
        except (OSError, ValueError, AttributeError):
            rows = None
        if rows is None:
            bad += 1
            continue
        hit = False
        for row in rows:
            if isinstance(row, list) and row and isinstance(row[0], str) and GEMINI4.match(row[0]):
                f79 = row[78] if len(row) > 78 else None
                if isinstance(f79, list) and len(f79) > 3 and f79[3] == 2 and f79[2] in (1, True):
                    hit = True
        (marked if hit else plain).append((key, tiers))
    names = {0: "Free", 1: "Pro", 2: "Ultra", 3: "Plus"}
    print("号池引用的 Playground 目录 %d 份：带 [null,null,1,2] 的 %d 份（共用它们的账户 %d 个），不带的 %d 份（账户 %d 个），读不出的 %d 份" % (
        len(blobs), len(marked), sum(len(t) for _, t in marked), len(plain), sum(len(t) for _, t in plain), bad))
    for key, tiers in sorted(marked, key=lambda x: -len(x[1]))[:5]:
        print("  带标记 %s…：%d 个账户（%s）" % (key[:8], len(tiers), "、".join("%s %d" % (names.get(t, "未知"), n) for t, n in collections.Counter(tiers).most_common())))
    print("  注：目录按内容共用一份原文，[null,null,1,2] 不改变内容键（探针已证实），带标记只说明号池里出现过被迁移的账户，不能按账户区分；")
    print("      它说的是 Interaction 迁移（gemini-4 等改走 CreateInteraction），与 Build 应用代理通道、Build 对话新协议都不是一回事")
PY
BUILD_CHECK_EOF
cd /www/wwwroot/Chat2API/build && bash /tmp/build_check.sh
```

结果怎么看：
- 第 1 段“生效的上游通道”里没有 build：Build 怎么变都和你无关。
- 有 build，同时满足下面两条，说明 Build 在你这里实际已经停用：
  - 第 2 段 Build 上的失败几乎都是 `PROXY_GENERATION_DISABLED`；
  - 第 3 段最后一次是“全局暂停”，之后没有“恢复”。

  这时可以把上游通道改成 `playground`，可改可不改。
- 有 build，而且最终走 Build 完成的请求不少：Build 对你的账号还能用，保持现状。
- 第 4 段“带 [null,null,1,2] 的”多于 0 份：号池里有被 Google 迁移的账户，对应 3.5，和 Build 无关。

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
