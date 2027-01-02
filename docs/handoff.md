# 交接文档（2026-12-11）

这份文档记录到 2026-12-11 为止的开发状态，方便接手的人从中断处继续。各项改动的细节以提交信息、`docs/upstream-port.md`、`docs/cluster.md`、`docs/cluster-plan.md` 为准，这里只写现状、缺口和下一步。

## 0. 现状

- **main = `d37684c`，CI 绿（run 48100542620）。** 12-08 先把 `ba4137d`、`ac66176` 与本文档第一版 `09c03a9` 快进进 main（那次 CI 因原有偶发 `TestRateLimitEscalatesUntilRetired` 变红），之后 `82fa078`（启动时只装配一遍）、`a980965`（这个偶发改用 `testing/synctest`）与移植批 4 的 `8920030`、`54a7d8c`、`d37684c` 一起快进进 main，CI 变绿。
- **墙钟测试加固（30 个提交，只改 `_test.go`）与本文档 12-09 已快进进 main（`26f3b9b`，CI 绿，run 48289653312）。** 做法与遗留见第 8 节。
- **“上游 429”标签（`24eddf9`）与对应的本文档更新 12-09 已快进进 main（`6c78900`，CI 绿，run 48302584737）。**
- **额度 P2（`f60b437` 功能、`5bbd61c` 金样）与对应的本文档更新 12-10 已快进进 main（`3e001ac`，CI 绿，run 48459178004）。**
- **额度 P3＋号池额度一览（`691b4b5`、`02904ee`、`b00317f`）与对应的本文档更新 12-10 已快进进 main（`3f296ff`，CI 绿，run 48506412916）。**
- **模型目录按内容只存一份（`dea6802`、`b66b383`）、对应的本文档更新与测试修复 `37975fb` 12-10 已快进进 main（`37975fb`，CI 绿，run 48555536048）。**
- **跨太平洋零点的测试（`cd98f1a`，只改测试）、原项目 v0.3.18/v0.3.19 评估的 T1（`5b561f1`）与测试修复 `a3adaae` 12-10 已快进进 main（`a3adaae`，CI 绿，run 48605131087）。**
- **同一评估的 T3（`46bdb69`，Camoufox 少开辅助进程，用户选的方案 B）与测试修复 `06d14e1` 12-10 已快进进 main（`06d14e1`，CI 绿，run 48614793429）。**
- **同一评估的批 5（`9a79fe2` 1a 本地分词缓存、`2417f3c` Set-Cookie 合并 ②③④ 与 go 模式的写回、`467c349` Schema 本地 `$ref` 内联与七个字段、`8e26d1e` 系统提示数组换行拼接、`d3c8356` 转录 404）与对应的本文档更新 12-11 已快进进 main（`6893ec9`，CI 绿，run 48692612893）。** 要点、留待以后的事与 L6 见第 5 节第 6 项。
- **（12-11 的状态，这些提交之后已随 `85bbd87` 进 main）开发分支 `claude/affectionate-hawking-7bf2l3` = main（`6893ec9`）+ 多服务器 C2（`256f310` `CLUSTER_MODE` 配置键、`a89664b` 身份与协议类型、`6b83e86` 模式接线、`5342a2f` 主控启动、`2771dc7` 单机与主控之间的热切换与设置接口、`bebfae2` 节点惰性启动、`2728936` 认领，加一个文档提交（含本文档更新）；规格的提交 7 推迟到 C4）。** 新配置项 `CLUSTER_MODE` 已同步 README.md、README_en.md 与 `.env.example`，管理页没有它的控件、不改前端（用户 12-11 的 Q3）；集群模式关闭（没有设置这一项）时与 `6893ec9` 逐字节相同：`/api/status` 与 AdminStatus 不变，第 3.4 节的金样测试（另加 `TestProxyPoolFixedDormantNoEffect`）通过，`internal/app/testdata` 不变；不碰 waa、chromeauth、proxydial*、proxyrelay、camoufoxnative、setup、`internal/aistudio` 与 `web/`。第 3.2～3.4 节的全部门禁与金样通过后按 3.6 快进进 main，看 CI。要点见第 5 节第 7 项，留给 C3～C5 的事见第 4 节第 6 条。
- **多服务器 C3（12-24 更新）**：C2 已随 `85bbd87` 进 main。C3（SSH 通道、装机、状态与设置同步、查看节点、服务器页签）的 10 个提交在开发分支 `claude/affectionate-hawking-7bf2l3` 上做完，期间六次把 main 合并进来（`2d3672a`、`715e230`、`8a30cba`、`458be89`、`001cff9`，最后一次到 main `fb22db7`，带进第 5 节第 9 项的四个提交），见第 1.3 节。最后那个合并提交跑过第 3 节的全部门禁之后，main 从 `fb22db7` 快进到它（第 3.6 节，不能 rebase）。要看有没有并进：`git fetch origin && git merge-base --is-ancestor 78ae9be origin/main && echo 已在 main`，没有输出就是还没有；那时 main 又前进了的话要再合并一次、重跑门禁。四个新配置键（`CLUSTER_BROWSERS_PER_CORE` 等）在服务器页改，已同步 README.md、README_en.md 与 `.env.example`；集群模式关闭时与 `fb22db7` 逐字节相同。**还没有在真机上装过节点**：真机验收见第 6 节。（12-28 补记：已随 `b69e539` 进 main，main 之后到 `c7a57c3`。）
- **工具连续调用中途 429（12-28）**：四个提交（`d252361`、`afc36c6`、`6c6d578`、`484260f`）加本文档更新，从 main `c7a57c3` 起，见第 1.4 节与第 5 节第 10 项。要看有没有并进：`git fetch origin && git merge-base --is-ancestor 484260f origin/main && echo 已在 main`。
- **工具续调 429 补齐（12-31）**：开发分支 `claude/friendly-carson-9jkop1` 上从 main `281e2d1` 起：`d170e79` Go 版本固定，`f22039c`、`558a7d6`、`c7db4e2`、`f9370b4`、`b9e9061` 补齐续调 429，本文档更新 `59e18f8`，之后对抗式复查（5 个方面、32 条全部确认）的修正 `d872280`、`9f44a38`、`641b7b9`、`26633b3`、`9598f34`、本文档的再次更新 `daf97c4` 与 `72f9e89`（文字协议开头的越界），第二轮独立复查（4 个方面、13 条，12 条确认）的修正 `15d6f09`、`69e1d21`、`a876c6e` 与本文档的第三次更新 `a4fd5f9`，第三轮独立复查（3 个方面、6 条，5 条确认）的修正 `d4b85b1` 与本文档的第四次更新 `6c7fcbc`，第四轮独立复查（3 个方面、4 条，3 条确认）的修正 `898faa5` 与本文档的第五次更新 `2976d95`，第五轮独立复查（5 条，全部确认，另找出越过之后照样用受限出口上热 Worker 的问题）的修正 `83f41d5`，第六轮独立复查（3 个方面、10 条，全部确认，合并为 6 个问题）的修正 `477d952` 与本文档的第六次更新 `0fc91ed`，第七轮独立复查（3 个方面、5 条，全部确认，合并为 4 个问题，其中 2 个是第六轮的修正带出来的）的修正 `2fdabb2` 与本文档的第七次更新 `a65c61d`，补充池 Worker 正在启动时的竞态 `cc01faf`，第八轮独立复查（3 个方面、9 条，全部确认，合并为 7 个问题，其中 3 个是第七轮的修正带出来的，1 个即 `cc01faf`）的修正 `dc338e2` 与本文档的第八次更新 `42ba6bf`，第九轮独立复查（3 个方面、10 条，确认 7 条，其中 3 条是第八轮的修正带出来的）的修正 `18bb60c` 与本文档的第九次更新，用户 01-02 同意并进 main（见下面“HTTP/2 保活”一条），见第 1.5 节与第 5 节第 12 项。要看有没有并进：`git fetch origin && git merge-base --is-ancestor 18bb60c origin/main && echo 已在 main`。
- **模型过载：非流式中途过载与诊断口径（01-01）**：同一开发分支上接着 `c0d0a33`：`5fe141c` 功能与诊断工具，之后三轮独立复查的修正 `ef6e870`、`9eb6f1b`、`8247f4a`，本文档的更新 `bd51489`，第四轮复查（只有两处文档）的修正与本文档的补记，用户 01-02 同意并进 main（见下面“HTTP/2 保活”一条），见第 1.6 节与第 5 节第 13 项；用户没定的其余几项见第 6 节。要看有没有并进：`git fetch origin && git merge-base --is-ancestor 8247f4a origin/main && echo 已在 main`。
- **模型过载：刹车试探提前判定与多个试探（01-02）**：同一开发分支上接着第 1.6 节：`78723f9` 功能、测试、回放脚本与文档，本文档更新 `ff6c908`，之后第一轮复查（4 个方面、37 条，确认或可能成立 34 条）的修正 `f56ed78`、核查补出的修正与测试 `f9046c7`、第二轮补测试与文档 `dd0efbf`，第二轮独立复查（4 个方面、12 条，全部确认，合并为 10 个问题）的修正 `0d25e50`，用户 01-02 同意并进 main（见下面“HTTP/2 保活”一条），见第 1.7 节与第 5 节第 14 项。01-02 在 `0d25e50` 上本机跑过第 3.2 节的全部门禁（整仓 `-race`、前端 lint/test/build、三平台与 go1.25.0 构建），全部通过；从 main `281e2d1` 快进到开发分支之后 CI 会再跑一次。要看有没有并进：`git fetch origin && git merge-base --is-ancestor 78723f9 origin/main && echo 已在 main`。
- **经代理时浏览器的 HTTP/2 保活（01-02）**：同一开发分支上接着第 1.7 节，用户在 carbon 变慢的诊断之后选的“1、b”，见第 1.8 节与第 5 节第 15 项，用户 01-02 同意后与前三项一起快进进 main（核对：`git fetch origin && git merge-base --is-ancestor ee7554d origin/main && echo 已并进`；CI 结果看那个提交的 check-runs）。另有“检查全部端口”误报的修复，见第 1.9 节。
- CI（`.github/workflows/build.yml`）只在推送 main、打 `v*` 标签、PR 和手动触发时运行，**推送开发分支不会跑 CI**。
- 用户 12-08 决定：服务器等这一轮工作全部做完后统一更新（更新命令与批 4 之后第一次更新的说明见第 7 节）。
- 运维脚本 `tools/split-migrate.sh` 只在分支 `claude/split-migrate`（`17fdc70`），不进 main，见第 9 节。

## 1. 分支与提交

### 1.1 main 上的提交（从旧到新）

| 提交 | 内容 | CI |
|---|---|---|
| `ccd91c6` | 多服务器设计文档 docs/cluster.md | — |
| `771f43a` | 原项目 v0.3.16/v0.3.17 移植计划 docs/upstream-port.md | — |
| `f92b1ed` | 额度 P1：其他模型排队上限 `OTHER_QUEUE_WAIT` | 绿 |
| `95a4b9c` | 移植批 1：只读诊断 `tools/diag_build.sh` 与文档 | 绿 |
| `f99de0c` | 移植批 2：模型列表只列调得了的模型、历史内联媒体过滤、Drive 授权按钮、弹窗关闭、残留账户目录 409 等小修 | 绿 |
| `8e12d36` | 移植批 3：管理页集中推送与增量协议（`admin_feed.go`）、日志页滚动补偿、账户载入耗时与上传分项计时日志 | 绿 |
| `d7c2e9d` | 同一邮箱并发新建账户时输家拿到带绝对路径的通用错误：删除/读取/改名失败时按当时状态重新判断 | 绿 |
| `f8115eb` | 重启后保留“需要重新登录”与 403 状态（`.auth-required.json`、停放、后台浏览器复核、403 档位持久化、关停写出顺序） | **红**（测试连外网，见 `87b2321`） |
| `87b2321` | CI 修复：`internal/app` 的 `TestMain` 默认装离线传输、`newRuntimeHooks.rpcTransport` 注入点；补充池预热接力丢失的真实竞态 | 绿 |
| `6d7c082` | 模型过载快速失败与刹车（`OVERLOAD_RETRY` 默认 1、`OVERLOAD_PAUSE` 默认 15s；`probe_gate.go`、`overload_guard.go`） | 绿 |
| `67b4f3c` | CI 的 `go test` 加 `-timeout 20m` | 绿 |
| `ba4137d` | 两个原有偶发测试（`TestExtraPrewarmAfterMain`、`TestRetryKeepsQueuePosition`）；顺带修 `forwardPoolChanges` 丢账户池变化的生产缺陷，新增 `TestPoolChangeAfterWakeNotLost` | — |
| `ac66176` | 多服务器批 1a 的 C1 归属内核（`internal/cluster`；休眠代码，集群关闭时行为逐字节不变，金样 `cluster_off_golden`） | — |
| `09c03a9` | 本文档第一版 | **红**（原有偶发，见 `a980965`） |
| `82fa078` | 启动时运行时只装配一遍（`manager.boot`，boot_start.go；4700 个账户交接 2.13s→1.9ms） | — |
| `a980965` | CI 偶发 `TestRateLimitEscalatesUntilRetired` 改在 `testing/synctest` 气泡里按假时钟走 | — |
| `8920030` | 移植批 4 的 3.1：bindingPrompt 先累计长度再一次写入的两遍写法，binding 输出与报错逐字节不变 | — |
| `54a7d8c` | 移植批 4 的 3.3 ①②：用户轮内联附件带显示名 `inline-media-N`；config[13] 只在目录主能力码含 18 且不是音频输出时发送 | — |
| `d37684c` | 移植批 4 的 3.2：go.mod 加 `toolchain go1.26.11`，CI 与 `./start.sh build` 相应调整 | 绿 |

同一次推送的几个提交只有最后一个有 CI 结果（表里写“—”）。

### 1.2 开发分支上 main 之后的提交

多服务器 C2（见第 0 节），从 main `6893ec9` 起，已随 `85bbd87` 进 main；之后的见第 1.3 节：

| 提交 | 内容 |
|---|---|
| `256f310` | C2 提交 1：配置键 `CLUSTER_MODE`（保存时文件里有就沿用、没有就不写） |
| `a89664b` | 提交 2：节点身份文件与认领协议的类型（`internal/cluster`） |
| `6b83e86` | 提交 3：启动时按身份文件判定模式，装配按模式选入口守卫 |
| `5342a2f` | 提交 4a：主控启动（收编、入口守卫、删除登记、服务器页的摘要接口） |
| `2771dc7` | 提交 4b：单机与主控之间的热切换与多服务器设置接口 |
| `bebfae2` | 提交 5：节点惰性启动（启动闸门、公开 API 的 503、`start.sh` 认得惰性节点） |
| `2728936` | 提交 6：节点内部接口（状态与认领）与认领 |
| `85bbd87` | 提交 8：protocol.md、development.md、cluster.md、cluster-plan.md 与本文档（规格的提交 7 推迟到 C4） |

每个提交都经过复查与修复，细节以提交说明为准。原来列在这里的墙钟测试加固（`a9d8c75`～`8914f9d`、`cbd440e`～`278e5c1`）已在 main（`26f3b9b`），见第 0 节。

### 1.3 多服务器 C3 的提交

都在开发分支上做，中间隔着第 0 节列的六个合并提交，随最后一个一起进 main：

| 提交 | 内容 |
|---|---|
| `653d5d8` | 提交 1：容量与优先级的四个键，多服务器设置接口逐项修改 |
| `687ee83` | 提交 2：两边共用的格式（节点记录、秘密类型、打码器、容量公式、派生状态、读 `/proc`） |
| `df981fa` | 提交 3：节点侧（状态字段、端口变化的确认、`node-settings`、renice、不带令牌的登录提示） |
| `3e5eb59`、`a7cecc5` | 提交 4：SSH 通道与测试用的 SSH 服务器；分发器 `cluster-ctl` |
| `794a9c9`、`0643c38`、`d27f55a` | 提交 5：程序包与装机进度；root 装机脚本；预检与 root 会话 |
| `51c6492`、`1529728`、`9919a5e` | 提交 6：节点管理与状态查询；添加与重试；列表、重启、删除、直连地址、容量 |
| `47359b1` | 补测试断言，测试地址改用文档地址段 |
| `5707bc6` | 提交 7：容量下发、设置同步、浏览器优先级 |
| `b143648` | 提交 8：查看节点 |
| `7686f0f` | 提交 9：服务器页签 |
| `78ae9be` | 提交 10：两进程的装机端到端测试、protocol.md、development.md、cluster.md、cluster-plan.md 与本文档；另修一处：sshd 开着键盘交互、没有 PAM 时，root 密码不对被报成网络错误 |

### 1.4 工具连续调用中途 429 的提交

从 main `c7a57c3` 起，每个提交单独能构建、带自己的文档与测试：

| 提交 | 内容 |
|---|---|
| `d252361` | 提交 1：请求标志 `tool_followup`（这一次是把工具结果送回来接着生成），只记账、不改行为 |
| `afc36c6` | 提交 2：带排队上限的流式请求扣住响应头到首个事件或 50 秒；200 已发出、还没有内容时占位继续等、用同一个模型再来一轮 |
| `6c6d578` | 提交 3：等待队列按（号池，模型）编组，工具续调排在新问题前面，过了 45 秒有占位就继续等 |
| `484260f` | 提交 4：离每日额度重置不到 3 分钟（工具续调 5 分钟）、那时有账号恢复时，等到重置，不返回 429 |

### 1.5 工具续调 429 补齐的提交（12-31）

用户 12-31 报告：连续调用工具时仍常见 `Provider error (429): Resource has been exhausted (e.g. check quota). Please try again in 32s.`，中途一次或最后一次 429 就整条失败、照样计费。第 1.4 节之后还剩的几条路径逐条补上。从 main `281e2d1` 起，每个提交单独能构建、带自己的文档与测试：

| 提交 | 内容 |
|---|---|
| `d170e79` | 发布包与 `start.sh`/`start.bat` 固定用 `go.mod` 的 toolchain（1.26.11）：CI 用 Go stable 1.27 打包、单元测试却跑在 1.26 上，1.27 的 JSON 解码改动让上游断流后不再续写 |
| `f22039c` | 用文字协议调工具的客户端（Cline、Roo Code 一类：`[name] Result:`、`<tool_use_result>` 等）与工具调用被裁掉的续调同样认作工具续调（`aistudio.FollowUpRequest`），不加新标志 |
| `558a7d6` | 续调遇到 30 来秒的冷却、额度试探或出口限速、过了分界线还没有占位时，能等到恢复的越过分界线占位再等一轮（最多 2 分钟，只一次）；号池额度已用完（`futile`）照旧 429 |
| `c7db4e2` | 占位数另按最近 2 分钟实测的放行速度算（`poolWaitRateLimit`，取较大的）；持有过占位的请求失败回来重新取时不看上限（`placedOnce`） |
| `f9370b4` | `MODEL_FALLBACKS` 改用的目标模型照样保护续调（`forTarget`）：在目标模型上排在新问题前面、占位按目标模型计，响应头不在改用之后提前写出 |
| `b9e9061` | 组里有同键、占着位等待的续调时，新问题不在到达时与每秒复查里抢先取空着的账号（`poolWait.yields`，原因 `工具续调优先`）；份额照旧 |
| `59e18f8` | 本文档更新 |
| `d872280` | 只改测试：`freshKey` 取消试探请求之后先 `synctest.Wait`、确认没有等待者再放账号（负载下 300 次里失败 21 次 → 0 次） |
| `9f44a38` | 复查后收窄让路：只对同一段空闲让 `poolWaitYieldMax`（2 秒），之后照常取；让路键 `dispatchPressureKey` 去掉流式优先 Playground 的两个标志；持有占位只在这次选号没有账号现场启动失败时记；流式 Playground 让路时不走立即取号 |
| `641b7b9` | 越过分界线补两处：`futile` 另认出口限流判定成立期间限流换号用完（`primaryQuotaReasonEgress`）；`crossed` 记下越过过一次（那一轮没发出去也算），不再越过 |
| `26633b3` | 改用的目标模型保护续调补三处：源模型没有挂上等待状态（不排队）时不套用；目标都没成功、回到源模型之前先归还目标的占位；目标上的本地限流拒绝记在源模型那一份上 |
| `9598f34` | 文字协议的结果开头放宽为“[工具名”加空格或右方括号、开头 2 KB 内有“] Result:”：Roo Code、Kilo Code 读单个或多个文件、改多个文件、切换模式、新任务的结果与 Cline 的新任务都认 |
| `daf97c4` | 本文档与日志说明的再次更新 |
| `72f9e89` | `9598f34` 的工具名不限长，开头是“[”加 2048 个以上字母时切片越界、请求处理 panic：工具名限 128 个字符 |
| `15d6f09` | 第二轮复查：让路到期按账号算（`dispatchQueue.idleAged`，组里让路的新问题看到的同一个账号一直空着满 2 秒才取、只取这样的账号），账号一个接一个空出时新问题不再取走刚空出的；带排除账号、有账号现场启动失败的续调同样算压力；扩容测试的时刻错开整秒（原先 40 次里失败 8～10 次） |
| `69e1d21` | 第二轮复查：出口限流判定成立期间遇到过限流的一轮不越过（`PrimaryQuotaError.EgressLimited`，不论以什么原因结束）；`forTarget` 看 `queued`（源模型挂上了排队预算），上限大于 45 秒的新问题写出响应头之后改用照样受保护 |
| `a876c6e` | 第二轮复查：开头单独一段、以“] Result:”结束的不限长（参数超过 2 KB 的命令与提问又认得出），与结果连在一起的窗口为 64 KB；要求上一条模型消息里有完整的开始标签 `<工具名>`（只比前缀会把 `<testcase`、`<input` 认成调用） |
| `a4fd5f9` | 本文档的第三次更新：补上第二轮复查之后的提交，退回改为从最新的往回连着撤（在工作树里试过） |
| `d4b85b1` | 第三轮复查：`futile` 的出口限流一条只在全部出口都判定为限流时算（`egressAllLimited`，之后的提交改为看候选）；这次选号里有账号现场启动失败的受保护请求在 `place` 时置上 `excluded`，它用不上的账号空出时的唤醒接着交给同键的新问题；Cline 用户反馈“…<feedback>…</feedback>”排在结果开头之前时跳过反馈（`skipToolFeedback`） |
| `6c7fcbc` | 本文档的第四次更新 |
| `898faa5` | 第四轮复查：越不越过改为看候选（`egressBlocked`、`pw.outside`、账户池 `CandidateOutsideEgress`：正常出口上要有现在能用或 2 分钟之内恢复、属于这个号池与模型的账号），去掉 `egressAllLimited`；已经以“[工具名”开头的结果不当反馈去掉（回归），反馈之后取第一段以“[工具名”开头的（夹着另附的文件也认） |
| `2976d95` | 本文档的第五次更新 |
| `83f41d5` | 第五轮复查：越不越过按下一轮选号的真实筛法判断（账户池 `EgressCandidates` 替换 `CandidateOutsideEgress`，`egressOutside` 按坏号、IP 池分配出口、补充池借用筛），越过之后避开受限出口（`poolWait.avoid`、`acquireLease` 的 `avoiding`、`extraRun.keepOnly`、`again` 的 `resumed`/`crossUntil`）；文字协议反馈之后的一段本身带反馈时认得出 |
| `477d952` | 第六轮复查：避开时按这次选号的条件看（Playground 优先在 Playground 上没有时返回让调用方改为不限通道），热 Worker 按现在挂着的出口筛；IP 池 `movableAccounts`（会分到的端口受限时不算）；借用一侧改为调用时读借用通道用得上的账户（`extraBorrowableIDs`）、不等待的选号另建只用来看的借用状态；固定账户的选号不更新候选；没启动的坏号不作为越过的理由 |
| `0fc91ed` | 本文档的第六次更新 |
| `2fdabb2` | 第七轮复查：由 IP 池分配出口的备用账户一律按启动时会分到的出口判断（`movableAccounts` 返回 movable 与 pooled，`staticStartPortLocked` 按 `allocateStaticLocked` 的顺序只读预测，默认出口退回 `PROXY` 时也一样）；只用来看的借用状态只为取不到时改为等待选号的那一次建（`withImmediateFallback`）；没有 Worker 的补充池成员只在补充池能扩容时算（`extraBorrowableIDs` 看 `extraExpandRoom`，`warmUntilPlace`） |
| `a65c61d` | 本文档的第七次更新 |
| `cc01faf` | 补充池 Worker 正在启动、或已就绪却不在这一轮热 Worker 快照里时借用一侧等它（`extraRun.starting`，`accountWorker.readyWarm`），不在 I6 以补充池此刻没有可借出的 Worker 立即结束（越过分界线之后的一轮原先在流内失败计费）；IP 池预测的同账号、端口都分不到两个分支补测试 |
| `dc338e2` | 第八轮复查：一轮之内的等待（`stay`、全部冷却时原地等的 `coolingBlocked`）与一轮结束时（`futile` 对额度、冷却原因的结束）同一口径看 `crossFutile`，出口限流期间下一轮只剩受限出口上的账号时在响应头之前 429；`egressUsable` 截断之后筛空再取全；`proxyPool.startEgress` 取代 `movableAccounts`（每账户一字节、出口键预先算好、分段持锁）；挑空闲端口与亲和端口时出口判定为限流的排最后（`setLimitedEgress`），预测检测别的进程的端口锁（`lockFreeLocked`）；Drive 排除带到下一轮候选（`withDriveIneligible`） |
| `42ba6bf` | 本文档的第八次更新 |
| `18bb60c` | 第九轮复查：以出口限速、驻留额度、等额度试探再排结束的一轮与等每日额度重置同样先看越过是不是白等（`again` 的 `busy` 分支、`resetFutile`）；`egressBlocked` 的窗口从分界线算起；一轮之内的等待看出口只对流式（`streamFutile`），非流式照旧等；预测每段重算共用端口、`defer` 放锁；检测端口锁锁得到时删掉之前的记录、出错同样缓存 |

### 1.6 模型过载：非流式中途过载与诊断口径（01-01）

用户 01-01 报告 `The model is overloaded. Please try again later. Please try again in 5s.` 常见。按现网 24 小时的账本与日志诊断（结论见第 5 节第 13 项）之后给了六项改进，用户说“先做最稳的两项”：① 非流式请求输出中途过载时丢弃已有输出、重发或换号，③ 过载诊断工具的统计口径；其余几项等用户决定（第 6 节）。从 `c0d0a33` 起，每个提交单独能构建、带自己的文档与测试：

| 提交 | 内容 |
|---|---|
| `5fe141c` | 过载功能开启时，经 Playground 的普通非流式请求把交给 app 层的事件扣到这次发送结束（`aistudio/reply_hold.go`）：以码 14 结束就整段丢弃、按还没交出走原有的同账号重发或换号，其他结果按原顺序放出；`tools/diag_busy.sh`、`tools/diag_overload.sh` 按首事件前后分开统计码 14 的 503 |
| `ef6e870` | 第一轮复查（确认的都修）：扣住第一个事件时经事件流交给 app 层一个内部的 `EventReplyHeld`，过载判定与额度试探在这一刻记成功（原先到放出时才记，长生成时刹车误成立、试探迟迟不出结论）；丢弃的过载不进过载耗时环（`ObserveDiscard`）；说法、`first_event_ms` 与排查记录按实际收到的提示；`diag_regen.sh`、`diag_truncation.sh` 认出扣住期间到期的新文本 |
| `9eb6f1b` | 第二轮复查：这次发送的判定成功总记在它自己的过载之前（`ObserveHeld` 与 `overloadAttemptPolicy.heldPending`，原先正文与码 14 同一次读到时过载先记、刹车误成立又被这个成功解除）；补上 7 处变异检查没发现的测试；文档 |
| `8247f4a` | 第三轮复查：同账号重发的判断（`AllowSameAccountResend`）同样先记扣住时的成功；丢弃重发之后最后一次发送只回结束帧时照常记成功（`heldLast`、`finalSendHeld`）；生成服务先记时的来源与分桶补确定的测试 |
| `bd51489` | 本文档的更新：第 0、1.6、2 节，第 5 节第 13 项，第 6 节 |
| 之后两个提交 | 第四轮复查（没有代码问题）：development.md 的一处旧说法（`heldResponded`）与 `heldSucceeded` 的注释；本文档的补记 |

### 1.7 模型过载：刹车试探提前判定与多个试探（01-02）

用户 01-02 说“先做试探改进”（第 6 节原来的 ②）。先用一轮只读摸清试探流程与上游更早的信号，再做设计评审（几个方案打分、合成），之后实现；从 `9df1591` 起：

| 提交 | 内容 |
|---|---|
| `78723f9` | 试探这次尝试的 Generate 同步返回而没有错误（HTTP 200、内容类型正确，唯一可靠的“已接下”信号；“已返回响应头”阶段在状态码检查之前报告，不能用）且 5 秒内既没有首个事件也没有扣住即提前判定成功、解除刹车，之后这次尝试在首个事件前以过载结束时撤回（按解除时的级别 +1 暂停，写“模型过载试探提前判定有误”）；到期后同时最多放 3 个试探，一个过载时其余仍在途就先记下、不再放新的，有成功即解除，都过载才翻倍；账本尝试记录新增 `header_ms`；`tools/diag_overload.sh` 按新规则回放（`PROBES`、`PROBE_EARLY`）并输出 `header_ms` 的间隔分布；README 两份、logging、development、`.env.example`、config 注释与管理页文案 |
| `f56ed78` | 第一轮复查的代码修正：撤回改到计入过载判定的地方（按上游已响应处理的 full- 救不回与工具约束违约走确认、不撤回）；提前判定成功的那次发送以别的错误结束时留给本请求之后在票所属分区的第一个过载（撤回）或成功（试探成功，`acceptCarry`，每次尝试开始时 `beginAttempt` 兜底）；设置改为 0 过不撤回（`clears`）；真实成功与撤回的竞态（闸门锁内的 `record`、`still` 回调与键的 `successes`）；撤回进入的暂停行不受同键限频；解除行改为“最后一轮 k 次过载”；非流式扣住过的发送不记 `header_ms` |
| `f9046c7` | 核查补出的两处并发缺口与口径：`Escalate` 为正常的键核对之前先把 `engaged` 置真（核对之后的成功不再走无锁的快路径漏掉解除）；`still` 同时核对 `clears`；按上游已响应处理的错误不记 `header_ms`；三个新测试文件 |
| `dd0efbf` | 测试补齐（闸门 `engaged` 预置的各条路径含先做到时解除、设置两次保存落在核对之间、更新的提前判定之后旧请求的过载、撤回在计入过载之前的真实链路顺序、`header_ms` 对三种上游已响应错误的排除）；回放脚本的跨尝试撤回、旧记录估计范围与 `SELFTEST` 场景自检（26 项，不受 `HOURS`、`MODELS` 影响）；README 两份、logging、development 的说法对齐代码 |
| `0d25e50` | 较早的提前判定那次发送收到首个事件（确认）按真实的成功处理：与 `observeSuccess` 一样清掉键上的撤回记录（不论是不是自己的）、递增 `successes`，同一键更新的提前判定随后过载不再撤回；回放脚本的版本分界按整张表第一条带 `header_ms` 的记录（不随 `HOURS` 变），确认同样清掉任何撤回记录；补测试（确认让更新的撤回不处理、确认解除再次成立的暂停、撤回升级时记为试探失败、升级交回多票名额、普通的延长行照旧限频）；文档写明多张票的一轮里的三处不同、纠正“只有一个试探时所有日志与原先逐字相同”，代码注释按多票的规则改正 |

### 1.8 经代理时浏览器的 HTTP/2 保活（01-02）

用户 01-02 报告 gemini-4-carbon 慢、常失败。在服务器上跑了四条只读命令（不进仓库），结论：

- 每天 UTC 06:40～08:00 全部失败是每日额度真的用完：一个额度日里 251 次 429 的 `retry in` 全部指到太平洋时间零点，225 个 Ultra 账号中位发 58 次就用完（单个请求输入中位 8.4 万 token；36 个账号撞上每天 150 次，其余多为 `generate_content_tokens_per_model_per_user`）。程序冷却到零点是对的，不改。
- 本来就慢：上游输出约 75 token/秒，74% 的请求是高思考（客户端没写思考级别时服务端按 high 发）。
- 17.1% 的发送（14399 次里 2463 次）在响应头之前被断开，能对上发送时刻的多在 50～57 秒，与代理断开静默约 50 秒的隧道相符。

给了三项办法，用户回复“1、b；2、不用变；3、不用变”：只做浏览器的 HTTP/2 保活；carbon 的默认思考级别、`MODEL_FALLBACKS` 与加账号都不动。

| 提交 | 内容 |
|---|---|
| 本文档同一提交 | `camoufoxnative` 有代理时写 `network.http.http2.ping-threshold=40`、`network.http.http2.ping-timeout=26`；测试、docs/development.md“经代理时的 HTTP/2 保活”与本文档。对用户说的是“每 30 秒左右”，实测后改为 40 秒：没有新请求时每 28 秒以内一个 PING，谷歌前端会在第 23 个断开整条连接，30 秒离它太近（30、40 秒实测都没有断）；等回应从 8 秒放宽到 26 秒，否则会误断上行慢的大请求 |

### 1.9 “检查全部端口”的误报（01-02）

用户贴图问 IP 池检查里 609 个失败的端口是不是代理坏了。2000 个端口、并发 10，5 分钟的总期限只够查 1391 个（日志 `耗时=5m0s`），之后的端口都用已到期的上下文去查，立刻记成“连接上游代理超时”，列表旁还有“换 IP”按钮，点了会停用好端口。用户说“修这个误报”。

| 提交 | 内容 |
|---|---|
| `ee7554d` | 到时还没有结论的端口记为未检查（`unchecked`、`unchecked_from`），不算失败；每个端口另有 40 秒的期限，接受隧道后不回应的坏端口按失败记；页面加“从 … 接着查”，只在这次请求里改起始端口，不动输入框（端口输入框失焦就会保存）；日志、README 两份、protocol.md、logging.md 与 `tools/diag_start.sh` 同步 |

## 2. 各项任务状态

| 任务 | 状态 |
|---|---|
| 移植批 1、2、3 | 完成，在 main |
| 重启后保留失效状态 | 完成，在 main；用户的服务器还没更新到这一版（见第 0 节） |
| 模型过载快速失败 | 完成，在 main |
| CI 测试不出网、超时放宽 | 完成，在 main |
| 偶发测试修复（`ba4137d`） | 完成，在 main |
| 多服务器 C1（`ac66176`） | 完成，在 main |
| CI 偶发 `TestRateLimitEscalatesUntilRetired`（`a980965`） | 完成，在 main |
| 启动时只装配一遍（`82fa078`） | 完成，在 main |
| 移植批 4（3.1、3.2、3.3 ①②） | 完成，在 main（`8920030`、`54a7d8c`、`d37684c`，CI 绿）。3.3 ③（Plus 账户的 TIER0 请求头）与 3.4 Drive token 缓存按用户 12-08 的决定不做 |
| 墙钟测试加固 | 完成，在 main（`26f3b9b`，CI 绿）；见第 8 节 |
| “上游 429”标签 | 完成，在 main（`24eddf9`，CI 绿）：模型目录同步的全局暂停原因拆成“上游 429”与“出口连不通”（拨号或代理握手失败），状态接口加 `unreachable_1h`、汇总行加 `出口连不通=`，暂停与调度行为不变 |
| 额度 P2（学习期试探闸门 `QUOTA_PROBE_LIMIT`） | 完成，在 main（`f60b437`、`5bbd61c`，CI 绿）。默认 1、更新后即开启；7 个细节按用户 12-09 的答复（全部按推荐）。设计、唤醒规则与测试见 docs/development.md“额度学习期试探闸门（P2）”与提交说明 |
| 额度 P3（可观测性）＋号池额度一览 | 完成，在 main（`691b4b5`、`02904ee`、`b00317f`，CI 绿）：额度试探的学习期与暂停写进运行日志的状态行、`/api/status` 的 `quota_probe` 与管理页侧栏；号池额度一览为 `GET /api/quota/overview` 与用量页卡片。没有新配置键；规格的两个待定按用户 12-10 的答复（按推荐），见第 5 节第 4 项。设计与测试见 docs/development.md“额度可观测性与号池额度一览（P3）”与提交说明 |
| 模型目录按内容只存一份 | 完成，在 main（`dea6802`、`b66b383`，CI 绿）：账户池的 Playground 与 Build 目录按完整内容共用一份只读切片（共用表按标记清除），`CachedModels` 按切片身份跳过重复的目录；各账户的目录、`/v1/models`、调度、写盘缓存格式与日志逐字节不变，没有新配置键。要点与内存数字见第 5 节第 5 项；设计、测量与服务器上核对内存的办法见 docs/development.md“模型目录按内容只存一份”与提交说明 |
| 跨太平洋零点的测试 | 完成，在 main（`cd98f1a`，CI 绿）；见第 4 节第 15 条 |
| 原项目 v0.3.18/v0.3.19 评估 | 完成（评估稿在仓库外）。用户 12-10 回复“按推荐”，各项的决定与去向见第 5 节第 6 项 |
| 评估的 T1（请求正文与生成配置末尾不发 null） | 完成，在 main（`5b561f1`，CI 绿）；规则见 docs/protocol.md 的 GenerateContent 一节 |
| 评估的 T3（Camoufox 少开辅助进程） | 完成，在 main（`46bdb69`，CI 绿）：用户选方案 B，只加 6 项启动首选项（见 `docs/upstream-port.md` 3.7）；上线前后的检查见第 7 节 |
| 评估的批 5（1a、2 ②③④、4、5、6） | 完成，在 main（`6893ec9`，CI 绿）：本地分词缓存、Set-Cookie 合并修正（含 go 模式写回认证文件时丢掉运行时改存后留下的不带点旧条目）、Schema 本地 `$ref` 内联与七个字段、OpenAI 系统提示数组换行拼接、转录清理 404 按已删除处理。没有新配置键；第 3.4 节的金样测试通过，`internal/app/testdata` 不变。要点、留待以后的事与 L6 见第 5 节第 6 项；规则见 docs/protocol.md，设计见 docs/development.md“本地分词缓存”与 Schema 一段 |
| 多服务器 C2（模式、节点身份与认领闸门） | 完成（7 个代码提交与文档，规格的提交 7 推迟到 C4），在 main（`85bbd87`）。用户 12-11 对规格的 6 个问题回“按推荐”，见第 5 节第 7 项；设计、锁序与已知限制见 docs/development.md“多服务器模式与认领闸门（C2）”，与计划不同的地方见 `docs/cluster-plan.md` 开头的进度说明 |
| 多服务器 C3（SSH 通道、装机、状态与设置同步、查看节点、服务器页签） | 代码与文档做完（第 1.3 节），最后一次合并的是 main `fb22db7`，跑过全部门禁后随那个合并提交进 main（怎么看有没有进见第 0 节）；还没做的是真机验收（第 6 节）。设计、锁序与已知限制见 docs/development.md“多服务器 SSH 通道、装机与节点查看（C3）”，与计划不同的地方见 `docs/cluster-plan.md` 开头的进度说明 |
| 工具连续调用中途 429 | 代码与文档做完（第 1.4 节）。并进 main 之前要跑过第 3 节的全部门禁（有没有并进见第 0 节）；上线前的设置、上线后看什么与退回的顺序见第 5 节第 10 项，改这部分代码之前先看第 4 节第 16 条 |
| 工具续调 429 补齐（12-31） | 代码与文档做完（第 1.5 节），四轮独立复查（32 条、13 条、6 条与 4 条）确认的问题都已修正或写进已知缺口，用户 01-02 同意并进 main（见第 0 节），上线后看什么见第 5 节第 12 项 |
| 模型过载：非流式中途过载与诊断口径（01-01） | 代码与文档做完（第 1.6 节），四轮独立复查（第四轮只有两处文档）确认的都已修正（第一轮 4 个代码问题加测试与文档缺口，第二轮 1 个代码问题加 6 处测试缺口与 3 处文档，第三轮 2 个代码问题加 1 处测试缺口与 1 处文档），用户 01-02 同意并进 main（见第 0 节）；上线后看什么见第 5 节第 13 项；其余几项等用户决定（第 6 节） |
| 模型过载：刹车试探提前判定与多个试探（01-02） | 代码与文档做完（第 1.7 节），用户 01-02 同意并进 main（见第 0 节）；上线前可选的核对与上线后看什么见第 5 节第 14 项 |
| 经代理时浏览器的 HTTP/2 保活（01-02） | 代码与文档做完（第 1.8 节），用户 01-02 同意并进 main（见第 0 节）；上线后看什么见第 5 节第 15 项 |
| 多服务器 C4、C5 | 没开始。计划见 `docs/cluster-plan.md` §8、§9；要做的事见第 4 节第 6 条 |
| 多服务器 1b、2、3 | 没开始 |

## 3. 还没跑的检查与命令

### 3.1 通用准备

```bash
cd <仓库目录>
export GOTOOLCHAIN=go1.26.11            # go.mod toolchain 行的版本；本机更高（如 1.27）时不设会有几十个测试失败
export GOCACHE=<一个固定的缓存目录>
export XDG_CACHE_HOME=$(mktemp -d)     # 每个 go test 进程一个，用完删除
(cd web && npm ci && npm run build)     # go vet/build 需要 internal/webui/dist（已被 .gitignore 忽略）
```

- go.mod 要求 go 1.25.0，`ba4137d` 用了 Go 1.25 才正式提供的 `testing/synctest`；批 4 起 go.mod 另有 `toolchain go1.26.11`。本机默认 go 低于 1.26.11（如 1.24、1.25.0）时会自动下载 go1.26.11 工具链；go 命令只把 toolchain 行当最低版本，本机更高（如 1.27）时直接用本机版本，所以上面显式设 `GOTOOLCHAIN=go1.26.11`（`./start.sh build`、`start.bat` 与 CI 的发布包已固定用它）；不要设 `GOTOOLCHAIN=local`。不能用 Go 1.27 的原因见 docs/development.md 第 6 节。最低版本另用 `GOTOOLCHAIN=go1.25.0` 检查（见 3.2，与 CI 的 Check Minimum Go Version 相同）。
- 机器只有 4 核时，不要同时跑两个全量 `go test`。

### 3.2 全部门禁（每个提交都要跑，与 CI 一致）

```bash
"$(go env GOROOT)/bin/gofmt" -l $(git ls-files '*.go')   # 输出应为空；PATH 里的 gofmt 不随 GOTOOLCHAIN 切换
go vet ./...
go build -mod=readonly -o /tmp/aistudio2api ./cmd/aistudio2api
GOOS=windows GOARCH=amd64 go build -o /dev/null ./cmd/aistudio2api
GOOS=darwin  GOARCH=arm64 go build -o /dev/null ./cmd/aistudio2api
GOTOOLCHAIN=go1.25.0 go vet ./... && GOTOOLCHAIN=go1.25.0 go build -mod=readonly -o /dev/null ./cmd/aistudio2api   # 最低版本
go test -mod=readonly -race -timeout 20m ./cmd/... ./internal/...
(cd web && npm run lint && npm test && npm run build)
bash -n tools/*.sh
```

- `internal/app` 整包 `-race` 在 CI 上约 8 分钟，本机 4 核约 10 分钟。本机跑时必须带 `-timeout 20m`，否则 go test 默认 10 分钟会超时，报的是 panic 而不是测试失败。
- 想分片跑 `internal/app` 时：`go test -list '.*' ./internal/app` 拿到名单，按名字分片，用 `-run '^(名1|名2|…)$'` 精确匹配，并核对每片实际执行的数目。

### 3.3 测试不得连外网（重要）

本机解析不了外部域名，测试里误连外网时在本机只会得到网络错误；CI 能连外网，会拿到 Google 真实的 401，结果不同（`f8115eb` 就是这样红的）。门禁里要在隔离网络里再跑一遍：

```bash
go test -c -race -o /tmp/app.test ./internal/app
sudo unshare -n sh -c 'ip link set lo up; cd internal/app && /tmp/app.test -test.timeout 20m'
```

- 只有回环网卡，任何外呼都会失败。更严格的做法是在命名空间里起一个假 DNS 与假 Google（自签 CA、经 `SSL_CERT_FILE` 信任，一律回 HTTP 401 与 `[16,"Request is missing required authentication credential…"]`），模拟 CI 能连外网的情形；`87b2321` 与 `6d7c082` 的门禁都按这个做过。
- 对 `internal/aistudio`、`internal/api`、`internal/cluster`、`internal/cluster/fleet`（C3 起）同样各跑一次。

### 3.4 负载下复跑与金样（本批另跑的）

```bash
go test -race -count=1 -run '^(TestClusterOffGolden|TestProxyPoolOffGolden|TestProxyPoolFixedOnGolden|TestProxyPoolFixedOnGoldenAutoReplace|TestExtraOffGolden|TestProxyPoolFixedDormantNoEffect)$' ./internal/app
git diff --exit-code <基准> -- internal/app/testdata     # 金样不应变化（<基准> 为固定的基准提交，本批是 6893ec9；已提交的改动也查得出来）
git status --porcelain -- internal/app/testdata           # 应无输出
go test -c -race -o /tmp/app.test ./internal/app
taskset -c 0 nice -n 10 yes >/dev/null &                   # 同一个核上占 CPU
cd internal/app && GOMAXPROCS=8 taskset -c 0 nice -n 10 /tmp/app.test -test.run '<要复跑的测试>' -test.count=100
kill %1
```

`ba4137d`、`ac66176` 原来列在这里的复查与门禁步骤 12-08 已做完，见本文件的 git 历史。

C3 起另跑：`internal/cluster/fleet` 的 `TestSSHKeepaliveSuspect`、`TestSSHKeepaliveDuringUpload` 与 `internal/app` 的 `TestStatusPollerTransitions`、`TestProvisionHappyPath` 同样各 100 次；`TestClusterProvisionTwoProcess` 装的是一百多 MiB 的测试二进制，只跑 5 次（`-test.count=5`）。`TestRealSSHDIntegration` 要本机有 `/usr/sbin/sshd`（`apt-get install openssh-server`，服务不用开），没有时跳过。单机模式的检查把基准换成合并进来的 main，禁改路径去掉 `web/`，加上 `web/src/components/SettingsPanel.vue`、`start.sh`、`tools/`、`internal/app/admin.go`、`lifecycle.go`。

### 3.6 并进 main 的做法

门禁通过后快进推 main，再看 CI：

```bash
git fetch origin main
git rebase origin/main            # main 若没动，就是快进；分支里有合并提交时跳过这一行，见下
git push origin HEAD:main
gh api repos/ald2015-lr/aistudio2api/commits/<sha>/check-runs --jq '.check_runs[] | "\(.name) \(.status) \(.conclusion)"'
# 失败时取日志：
gh api repos/ald2015-lr/aistudio2api/actions/jobs/<build 的 check run id>/logs
```

分支里有合并提交时（多服务器 C3 就是）不要 rebase：即使 main 没动，rebase 也会拆掉合并提交、重写已经推送的提交。改为看 `git merge-base --is-ancestor origin/main HEAD`：成立就直接推 main，不成立就先把 main 合并进来、重跑门禁。

想在推 main 之前先在 CI 上跑开发分支，可以手动触发（`release_tag` 留空时只跑检查与构建）：

```bash
gh api -X POST repos/ald2015-lr/aistudio2api/actions/workflows/build.yml/dispatches -f ref=claude/affectionate-hawking-7bf2l3
```

## 4. 已知风险与坑

1. **测试连外网**：见第 3.3 节。`internal/app` 的 `TestMain` 已默认装离线传输（`main_test.go`），新测试要用上游时经 `newRuntimeHooks.rpcTransport` 或已有的假上游注入；其他包没有这层兜底。
2. **`internal/app` 测试越来越慢**：CI 上约 480 秒，已放宽到 20 分钟。计时敏感的测试在负载下会偶发失败，修法是确定的同步或 `synctest`，不要拉长 sleep、不要跳过。墙钟测试加固已改了约 250 个这类测试（第 8 节），但补查没有查完，以后再遇到同类偶发按第 8 节的办法改。
3. **集群关闭金样随基准变化**：`cluster_off_golden.json` 记录了 `GET/PUT /api/config` 正文、保存后 `.env` 的全部字节和 `AdminStatus`。以后 P2 加配置键、P3 加状态字段时金样会变，这不是集群代码的回归。必须在**不含集群代码**的基准副本里只放金样测试、用 `-update` 重新生成，再回到带集群代码的树上验证逐字节一致；不得在带集群代码的树上 `-update`。新增配置键要补进测试里的 `clusterOffConfigKeys`。详见 `docs/cluster-plan.md` §4.2。
4. **类型重名**：过载刹车的 `probe_gate.go` 用了 `gateDecision`、`gateState` 等名字，C1 的入口守卫因此改名为 `entryDecision`、`entryAllow` 等。集群代码不要再用 `gate*` 前缀。
5. **账户包带登录 Cookie 与账户自带代理**：这是迁移本身的目的，设计（`docs/cluster.md` §6.5）已写明按机密对待：文件 0600、目录 0700，只经 SSH 传输，日志、错误与界面不出现原文。如要包内也不出现原文，C3 有了节点令牌后可以加一层由它派生密钥的 AES-GCM（可选）。
6. **C4、C5 必须做的事**（多服务器 C2、C3 留下的；C3 的已做完，见下面两条末尾的说明）。原来这一条“C2 必须做的事”（C1 规格留下的）都已做完，见第 5 节第 7 项；其中“`newRuntimeManager` 只在集群模式关闭时记下 boot（惰性实例与主控的初始实例都不记）”按 C2 规格 D3 改了，用户 12-11 确认（Q5）：主控与单机一样记下 boot（AUTO_START 直接启动进程启动时装配的实例，只装配一遍），单机与主控之间每次热切换都在 `mu` 内清掉；节点照旧不记（惰性实例的 gate 也是 nil，判断用的是模式，不是 gate==nil）。其余照做：409 闸门在 `startServiceWith` 开头、置 `intent.running` 之前；`switchGeneration` 装好真实实例后直接启动，不经 `StartService`/`autoStartService`；读配置的覆盖改为 `effectiveOverrides()`，原有的读取实际是三处（`loadServiceConfig`、`applyLiveFields`、`decorateRuntimeConfig`），不是一处，热开启主控检查账户目录时另加了第四处（`applyClusterConfigLocked`，只在单机时，`clusterAuth` 为 nil）；`releaseStaledEgress` 已在 `reconcileAssignment` 里调用，认领时不再另调；auth-files.json 的暂存在惰性实例装配之前、放回在真实实例装配之前，惰性实例在真实实例装配之后才关闭。
   - **C3 依赖的（已做完）**：认领之前启动回 409 `cluster_unclaimed`；重启惰性节点就是重启进程；`node.json` 的格式与校验（`cluster.NodeIdentity`：节点 ID 为 `n-` 加 4～32 位小写十六进制，主控 ID 为 `c-` 加 16 位，令牌 64 位小写十六进制，文件 0600、目录 0700）；`state.json` 的 `nodes` 是 `map[string]json.RawMessage`（值的类型由 C3 定，C2 原样保留但会重新编码）；认领接受 `browser_nice`（只校验、不用）与 `settings_digest`（忽略）；`NodeStatus` 要加主机指标与带确认收到的 `excluded_new`、`auto_moves`；“主控被手改为 off”（C2 只写日志 L25）与节点监听不在回环地址（C2 只写日志 L10）的页面提示属于服务器页签。C3 的做法：重启惰性节点即重启进程、以启动时刻前移判断做完（D61）；节点记录存在 `state.json` 的 `nodes` 里（D15），`node.json` 由装机的 `write-node-json` 写；机器指标与带序号确认的端口变化（D13、D14）；节点监听不在回环地址为告警 `listen_not_loopback`；“主控被手改为 off”仍只写日志（单机的页面不能多出提示）。
   - **C3 另外（已做完的除认领以外）**：服务器表格要的 `accounts`、`workers` 计数（计划 §7.6 的列与 §7.5 “只限 0 账户”的删除）加进 `NodeStatus`（只加 JSON 字段）；分配摘要的约定：节点持有的账户为 epoch 表里 active、账户目录也在的，有 `missing`、`ahead` 时两边的摘要不同，主控重发认领；认领进行中再来的认领回 409 `node_busy`，要重试；公开 API 503 的头是 `X-Cluster-Retryable: unclaimed` 或 `inert`；认领是同步的（第一次认领的回答要等装配做完，大节点几秒，要下载 Camoufox 时几分钟；`AUTO_START=true` 时还要等生成服务启动完，没有模型目录缓存时等第一个账户从上游读取目录），客户端的超时要盖住这两段并重试；设置同步要决定是否同步 `OVERLOAD_RETRY`、`OVERLOAD_PAUSE`（第 7 条）。C3 的做法：`accounts`、`workers` 已加（号池成员数，D13）；过载与额度试探的三个键整个集群一个值、照常同步；**C3 不认领节点（D1），所以认领的客户端、`node_busy` 重试、超时与按摘要重发认领都留给 C4**（见下）。
   - **测试的缺口**：C2 规格要 `TestClusterLogLinesDocumented` 另外断言 logging.md“多服务器”一节的模板行数等于它对照的模板数，C2 没有加（这个测试只从每个文案函数与 C1 日志出发找文档里的模板，那一节多出或过时的行不会让它失败）；C2 的文档提交只改文档，用脚本核对过：49 行，每行都对得上一个对照的模板。以后加多服务器日志的提交（C3 起）把这条断言补上。C3 提交 3 已补上，之后每加一行日志都要同时改文档与测试的模板表。
   - **C4 依赖与要做的**：主控的入口守卫把属于节点的 ID 暂存；`Direct`、`Group` 为零，分配之前要算；`X-Cluster-Retryable` 只有 `unclaimed`、`inert`；暂存的提交与丢弃、认证更新、`owner`，以及 C2 推迟的迁出、取包、迁入接口（连同迁移的协议类型与迁移期间启动回 409 `cluster_migrating`）都还没有；第一个节点分到端口时主控要 `setClusterPorts`（C2 的主控 `pool.cluster` 为 nil）；主控的迁移日志与 `.incoming` 恢复；运行中迁出 `unowned` 的账户；墓碑（在主控上删除账户会丢掉 epoch 历史，之后再加入从 epoch 1 起）；`X-Cluster-Token` 进排查记录请求头的黑名单（`internal/api/trace.go`）；解除节点上的删除拒绝（计划 §8.1：先转发给所属节点，再删记录）；换上实例时才接上主控守卫的实例没有经过装配前的暂存（`refreshGateLocked` 的限制），有了属于节点的记录之后要让热开启与进行中的装配串行，或在换上时暂存；节点一个端口都没有时不逐个写固定条目的暂停行，分配时不要认领有账户却没有端口的固定节点。
   - **C4 另外要做的（C3 留下的）**：
     - 认领的客户端：从空的节点到第一次真正的分配；409 `node_busy` 重试；超时盖住装配、Camoufox 下载与 `AUTO_START` 的启动；`assign_digest` 与 `Tables.Digest` 不同时重发认领。认领里的 `browser_nice` 不用（两次认领之间仍走 `node-settings`）；`settings_digest` 要么用起来、要么去掉，留着的话要把试用档的两个键（`trial_plan_mode`、`trial_plan_recheck_days`：取默认值时接口不返回）算进去。
     - 状态里的 `waiting_claim` 与 `running` 这时才会出现；处理并确认 `excluded_new`、`auto_moves`（C3 只在内存里记条数、照样确认）；“装完自动分配”生效；服务器页的端口一列现在固定为 0。
     - 不给这些节点分配账户：主机密钥变了、主控密钥被拒绝、重启中、告警 `node_bad_status` 或 `clock_skew_no_assign` 的；没有核对过指纹（`fingerprint_verified` 为假）的要用户再确认一次，才能把账户 Cookie 发过去。
     - 查看节点：添加、导入、删除账户改为集群流程（现在 409 `cluster_feature_pending`）；API 试用注明“经主控分发”后重新显示；`/media/` 链接；节点上 IP 池的操作在只读设置页里还没有入口。节点回 401、403 现在一律显示为“管理令牌不符”（502 `cluster_node_auth`），节点上有账户之后，管理操作自己的 403（例如启动服务时每个账户都没有权限）也会这样显示：要按节点回答的错误码 `admin_token_required` 区分。会移动账户的操作与现在的查看节点一样写审计。
     - 迁移的账户包要带 403 登记：目标节点迁入时按它补种试用档记录（`applyImportedAccount` 已经调用 `seedPlanLimits`）。每个账户的试用档记录不随设置同步。
     - 服务器表格要按 Free、Pro、Ultra 权益显示账户数时要另加字段（试用档的计数可以用 `AdminStatus.trial_plan` 的）。
     - 有账户之后重新测状态查询的开销：每台每 5 秒一次 `AdminStatus`，其中有试用档的 `PlanClassCounts`；主控“本机”一行的采样同样每 5 秒一次。连接池 2000 个通道的压测与 sshd 的文件描述符上限也在这时做。
     - 转发图片请求（计划 §8 写好之后 main 才加的接口与写法）：`POST /v1/images/edits` 的请求体有 multipart 与 JSON 两种，取模型名与 `/v1/files` 的文件 ID 时两种都要认，用了文件 ID 的按文件的归属转发；Responses 可以不带 `previous_response_id`、只在 `input` 里用 `image_generation_call` 的 `id`（或 `item_reference`）引用之前的图片，图片取自保存那次回复的节点，转到别的节点时不报错、只在请求日志里写一行，模型看不到那张图：这种 `id` 也要查归属，但不照续接返回 400，查不到归属（保存它的回复都已淘汰、节点已删除）或归属节点不可用时照常按负载转发，与单机一样只跳过那张图（设计见 `docs/cluster.md` §8.6，单机上两者的差别由 `TestMissingStateByReference` 固定；几个 `id` 分属不同节点时转给哪一台还没有定，C4 要定）；图片的思考签名（`internal/api/image_signature.go`）按图片内容登记在生成它的节点的内存里，Chat 等带回的图片没有 ID，软亲和要按图片内容查。
     - 要不要给主控自己的浏览器也调优先级；节点连不上 GitHub 时由主控把 Camoufox 传过去；请求转发、快速失败与 `X-Cluster-Retryable` 的新取值（计划 §8）。
     - 节点上分发器的日志不打码：`run/ctl-<命令>.log`（0600）是 `start.sh` 的原始输出，只有回给主控的那一份把 `admin_token=` 打码。C3 的节点是惰性的，新起的进程等到“等待主控分配”就返回、不印登录地址（进程已经在运行时再执行 `start` 会印）；C4 的节点进入 RUNNING 之后每次 `start`、`restart` 都会印，完整的管理令牌就多了 `.admin-token` 之外的一处。节点开始跑生成服务之前，让分发器把文件也打码（经同一条 `sed`），或者让 `start.sh` 在节点上不印令牌。
     - 主控核对节点身份现在只看节点 ID，不是秘密：账户 Cookie 要经这条通道走之前，改成随机挑战加节点令牌的 HMAC（见 docs/development.md“多服务器：主控核对节点的身份（C3）”）。
   - **C5**：不再分配的账户只在节点重启之后的认领才移进 stale（计划 §9.1 第 2 条与 §9.5 “节点复活后认领把这些账户移进 stale”因此成立：复活的节点会重启）；“脱离集群”之后节点留着 `auth-files.json.cluster-hold`，单机不改回它，C5 的脱离要改回或删掉。C3 留下的：在运行中的节点上单台更新与回滚（分发器的 `install-bundle`、`rollback` 已有，更新时要保留密钥行的 `from=`、`permitlisten` 与“root 不写安装目录”的规则）；轮换主控密钥（分发器要加一个写密钥行的命令）；`pull-account`；按号池分别覆盖容量（现在只有一个数）；从集群脱离；强制迁移。
   - **再以后**：Ubuntu 24.04（`libasound2t64`）与其他发行版；浏览器层面的环境比对。
7. **C3/C4 的提醒**：设置同步要决定是否同步 `OVERLOAD_RETRY`、`OVERLOAD_PAUSE`（C3 已定：同步）；C4 判断节点能否服务时，读节点上按（分区，模型）的过载刹车状态（`probe_gate` 的 `Snapshot`），P2 之后再读额度试探闸门。
8. **生产上的小偏差（已知、未改）**：补充池 `extraStart` 已记入启动中、但还没打补充池标记的极短时间里，`extraTarget` 会暂时少 1；如果对账恰好落在这段时间，接力可能少补一个，下一轮 keepWarm（5 秒内）补回。
9. **模型过载的已知边界**：neon 在 `/ultra` 上流量太低，不会成立刹车；高流量下过载比例在 0.85～0.88 附近时会间歇成立。上线前可在服务器上用 `HOURS=72 HOURLY=1 bash tools/diag_overload.sh` 回放，按 `/pro`、`/ultra` 看代价，再决定是否把 `OVERLOAD_PAUSE` 设为 0（只收紧、不拒绝）。
10. **重启修复第一次升级的表现**：启动日志 `启动时恢复需要登录记录` 里 `需要重新登录=0` 是正常的（旧版本没写过这份记录，旧标记按“旧版本记录迁入”停放）；后台浏览器复核在服务运行满 10 分钟、首轮预热出结果后才开始。
11. **工作树共用远程引用**：多个工作树共用同一个 `origin/main`，任一处 fetch 后它就前进；比较与压提交要用固定的基准提交，不要用 `origin/main`。
12. **编译缓存会很大**：多个工作树一起跑 `-race` 时，GOCACHE 能涨到几十 GB；磁盘紧时删 3 小时以上没用过的条目：`find "$GOCACHE" -type f -mmin +180 -delete`。
13. **容器会被重启**：本次开发中云端容器重启过多次，进行中的测试与改动会中断；重新开始前先看 `git status`，核对未提交的修改。
14. **两台服务器分一个 IP 池**：静态固定分配下账户的出口 IP 只由代理地址与端口决定；端口锁只认本机，看不到另一台服务器，两台的端口段必须靠配置保证不重叠。只拷账户目录、不搬端口也不缩小原服务器的端口段，账户会换出口 IP，两台还可能共用 IP。在多服务器 C2～C5 做好之前，按第 9 节的脚本拆。
15. **跨太平洋零点的测试**：`TestBalancedRotationDirectPath`（预热补位）的辅助函数在零点前写当天用量、零点后读取时当天用量清零，12-10 的一次全包测试恰好跨过太平洋时间零点失败一次（单独跑 200 次全过）。以后把这类测试改成固定时钟。
    - **已修复**：用 overlay 让真实墙钟在每一次额度日计算之后跨过零点，逐个找出会失败的 48 个测试（internal/app 35 个、internal/aistudio 13 个；今日发送数、轮换的当日计数、连续限流档位、截到零点的每日限额与限流冷却），都改在 `testing/synctest` 气泡里跑（假时钟从 2000-01-01 00:00 UTC 起，离零点 8 小时；需要单调时钟读数的 `TestQuotaDayUsageClockCorrectionMonotonic` 改为把墙钟钉在太平洋时间中午），`seedBalancedUsage` 在气泡外调用直接失败（`requireBubbleQuotaDay`）；离零点不到各自所需余量（3 分钟～1 小时）就跳过的 9 个测试（`skipNearQuotaDay`）不会失败，没改。生产代码不变。
16. **首个事件之前的等待与等待队列（工具连续调用中途 429 那一批）**：设计见 docs/development.md“首个事件之前的等待”与“工具续调优先”，规则见 README“主用模型”。改这部分时必须守住的：
    - 响应头还没写出的新问题，结束的时刻、状态、发送次数与 `c7a57c3` 相同，只有两处例外：响应头扣得更久，临近每日额度重置时等到重置。`TestPoolWaitFreshRequest` 逐行断言这些时刻，不要为了别的改动去改它的数字。
    - 组里只有一类请求时，唤醒方式与没有编组时逐项相同；`dispatch_test.go`、`quota_probe_wake_test.go` 不改就要通过。两类都在等时，一次变化只唤醒组里的第一个，由它转交：新加的等待、让出或返回路径，要么照 `wait` 转交唤醒，要么经 `stepAside` 标记为不听唤醒，否则后面的请求要等每秒复查。改完跑 `TestDispatchGroupNoLostWake`（可以把种子数调大）。
    - 取得租约的返回点有好几个，给了哪一类只在 `acquireLease` 的 defer 里计一次；新加返回点不要自己计数。
    - 占位在取得租约、改用其他模型、请求结束（含取消与 panic）时归还。`poolWait.stay` 返回真时，排队截止时间必须已经延到此刻之后，否则 `leaseWaitBudget.wait` 会空转并不停写日志。
    - 有自己上限的等待要另外照顾工具续调：其他模型按出口限速排队另有 30 秒的上限（`egressQueueWaitMax`），续调不按它结束，由 `poolWait.egressLeft` 排到分界线、有占位时排到最晚一轮。再来一轮代替不了它：先失败过一次、再排满 30 秒，隔 5 秒的下一轮离分界线已不到 10 秒，不会再来。新加这类等待时，把先发送失败一次、再进入等待的情形也测到（`TestPoolWaitEgressLine`）。
    - 占位数按整个号池的槽位算，这个请求换号时排除的账号也算（`startedWithExcluded`）。占位只解除额度失败之后的选号“只用已启动的 Worker”（`withoutColdStartAfterQuota`）；Build 试探等从不冷启动的选号（`withoutColdStart`）不解除，否则请求要陪它等一次冷启动。
    - 每个请求最多按 `MODEL_FALLBACKS` 走一次；再来一轮之前先结算模型过载的试探票与额度试探的名额，不在等待期间占着；交给它时撤销过扣住响应头，再来一轮时要重新扣住（`again`）。轮数看 `poolWait.sent`，源模型与目标模型的运行取得过租约都算，不看这次运行的 `tried`。
    - 指定账号的请求、`long-` 的续写运行、带着续写状态的运行（`dropPoolWait`）不套用。改用的目标模型（12-31 起）对受保护、源模型挂上了排队预算（`queued`；不要改成 `attached`，上限大于 45 秒的新问题 `attached` 为假）的请求套用：`forTarget` 另建一份目标模型的等待状态（`source` 指回源模型），选号、占位、放行记录都按它，再来一轮、轮数与本地限流拒绝的结算仍看源模型那一份；目标都没成功时先归还目标的占位再等源模型；新问题与源模型不排队时的目标模型运行照旧不套用。新加一种运行时先决定它属不属于这一类。
    - 认不认作工具续调只看 `aistudio.FollowUpRequest`（结构化的工具结果、`ToolFollowUpHint`、文字协议）。文字协议的识别要求上一条助手消息里有对应调用完整的开始标签（`<name>`；只比前缀会把 `<testcase`、`<input` 一类的普通标签当成调用），只看用户消息里的 `[x] Result:` 会把普通提问当成续调；开头只认“[工具名”加空格或右方括号（Cline 用户批准或拒绝时另写的反馈“…<feedback>…</feedback>”排在开头之前，`skipToolFeedback` 跳过它），单独一段、以“] Result:”结束的不限长，与结果连在一起的要在 64 KB 之内（`textToolResultName`；工具名限 128 个字符，要远小于这个窗口，否则切开头时越界）。工具名之后的说明各家各版本写法不同、参数原样引用（Roo Code 读单个文件还带一句提示，命令与提问可以超过 2 KB），不要再把它收紧成固定格式或短窗口。新加一种客户端格式时，在 `TestTextToolFollowUp` 里把正反两面都写上。
    - 越过分界线（`again` 的 `crossing`）每个请求只有一次（`crossed`，越过之后那一轮没发出去也算），那一次等恢复最多 2 分钟；之后占着位接着排到最晚一轮，响应头写出之后照已回 200 的规则再试（最多 3 轮，流内的错误照样计费）。`crossable` 是最晚一轮比写出响应头至少晚 1 分钟（只看流式）；`futile` 的四种情形（额度试探暂停、这一轮全是每日类额度失败、号池级裸限流 `systemicNow`、最近一次限流类失败时出口判定为限流 `EgressLimited`、而且未受限的出口上没有 2 分钟之内接得上的候选 `egressBlocked`，不论这一轮以什么原因结束）不越过（多出口时只看失败账号的出口会把等在正常出口上的续调也 429 掉；只看还有没有未受限的出口又会在那边只有停用、别的号池、长冷却的账号时越过、3 分钟后在流内计费。`pw.outside` 按下一轮的候选集算（`egressUsable`/`egressOutside`：没启动的坏号不算，由 IP 池分配出口的只按启动时真会分到的出口算（`movableAccounts`，现在的默认出口是退回的 `PROXY` 时也一样），借用一侧只算借用通道调用时借得到的（`extraBorrowableIDs`，没有 Worker 的成员只在补充池现在能扩容时算）；固定账户的重放不更新它，取不到就结束的不等待选号不看借用一侧），两头都有测试行），否则号池真用完时续调要白等、最后在流内失败。越过之后（以及已回 200 之后以出口限流结束再来的）避开受限出口（`avoid`）：热 Worker 按现在挂着的出口筛、补充池只借不在受限出口上的，不然受限出口上 10 秒短冷却的热 Worker 总有一个空着，正常出口上的账号轮不到，越过等于白等（`TestPoolWaitEgressOutside`）；Playground 优先的选号在 Playground 上没有时返回 `primaryQuotaReasonNoWarm` 让调用方改为不限通道（`TestPoolWaitEgressAvoidPlaygroundFirst`）。不要去掉，也不要把“一个都用不上时照常选号”改成空等（现场启动失败时会一直排到最晚一轮），也不要把热 Worker 改回按取到的候选列表筛（列表有个数上限，`TestPoolWaitEgressAvoidManyOutside`）。
    - 占位上限取 `poolWaitPlaceLimit` 与 `poolWaitRateLimit` 的较大者，放行只在源模型（或 `forTarget` 那一份）拿到首个事件时记；`placedOnce` 只放宽“持有过占位的”重新取，计数照常加减，不要把它变成不计数。
    - 新问题让路（`yields`）只看同一让路键（`dispatchPressureKey`）、持有占位、不在现场冷启动的受保护请求（带排除账号、有账号现场启动失败的同样算；后者在 `place` 时置上 `excluded`，不然唤醒停在它身上、同键的新问题每次都要重新等满 2 秒）；到期按账号算：组里让路的新问题看到的同一个账号一直空着满 `poolWaitYieldMax`（2 秒）才取，只取这样的账号（`idleAged`）。不要改回按这次选号让了多久算：账号一个接一个在没有调度信号时空出、每个都被续调在 1 秒内取走时，新问题会取走刚空出的那个（`TestFreshYieldsPerAccount`）；也不要再把带排除账号的续调排除在外，它们正是中途 429 换过号的。加长这 2 秒之前先想清楚：受保护的那个用不上的账号，新问题全靠它兜底才拿得到。已知（早于这一系列，784e378 起）：这次选号里现场启动失败的账号整个选号期间都不再用（`failedWorkers` 连热 Worker 一起剔除），之后别的启动把它拉起来、空着，这个续调也不用它、接着等别的账号；要改先想清楚 `failedWorkers` 防的是同一次选号里反复重启同一个账号，别人已经启动好的热 Worker 不用重启。
    - 时长、份额与上下限都是 `pool_wait.go` 与 `dispatch.go` 开头的常量，没有配置项；改之前先看第 5 节第 10 项的校准办法。
    - 测试都在 `testing/synctest` 气泡里按假时钟走。`runPoolWaitRows` 把每一行另晚 1 毫秒开始跑一遍：假时钟下没有耗时，两个时刻恰好相等时看不出线上差一点就赶不上（其他模型的出口排队 30 秒就这样漏过一次）；只有本来就卡在上限上的行标 `exact` 跳过。让槽位空出的时刻与每秒一次的复查错开（例如差半秒），两者重合时后到的请求可能碰巧先拿到。等重置的用例用 `reset` 指定离重置多久。按墙钟跑的测试在太平洋时间零点前 3 分钟内也会走到等重置的规则：12-28 把额度日改成每 150 秒一次、跑了选号与生成相关的测试，没有一个因此失败；新写的测试若让账号冷却到 `NextQuotaDay`、又断言立即返回 429，要放进气泡。
    - 用 `go test -overlay` 做变异检查时给输出加上限（例如 `| head -c`）：有的变异会让等待空转，几分钟就能写满磁盘。

## 5. 下一步

1. ~~多服务器 C2＋本文档（第 7 项）快进进 main~~：已完成（`85bbd87`）。
2. ~~“上游 429”标签~~：已完成（`24eddf9`）。原写的新原因是“代理连不通”，实现时改为“出口连不通”：直连（没有代理）时同样的拨号失败说明连不上上游，“出口”两种情况都对，也与已有的“出口限流”、IP 池日志的“出口连不通”同一套用词。SOCKS5 代理连不上（外层 `socks connect`）与 HTTP CONNECT 非 200 原本就不算全局暂停，这次照旧。
3. ~~额度 P2~~：已完成（`f60b437`、`5bbd61c`）。实现比原计划多了唤醒规则（释放的名额按到达顺序交给等待最久的一个请求；成功、暂停、改设置等状态变化唤醒被冷启动拒绝的等待者；调度系统来的唤醒照旧沿队伍转交，P2 自己的唤醒不沿队伍转交），这是为了同时避免同一时刻的空转重试与对有热 Worker 可用的请求的不公平，细节与对照测试见 docs/development.md。
4. ~~额度 P3＋号池额度一览~~：已完成（`691b4b5`、`02904ee`、`b00317f`）。
   - 可观测性：学习期与暂停的每次状态变化写一行 `额度试探 | 模型= | 号池= | 状态= | 在途= | 连续失败= | 近 1 分钟拦下=`（学习中、暂停中、已退出，另带学习至、级别、恢复或原因），同键每分钟最多一行，期间的变化由 keepWarm（每 5 秒）补写最后的状态并带合并说明；`/api/status` 新增可选 `quota_probe`（最多 20 个键，闲置时省略，状态 JSON 与之前逐字节相同），管理页侧栏在各号池的模型过载行之后列出。keepWarm 的 `quotaProbeTick` 与判断共用同一道 30 秒清理关口，没有请求时学习期同样会结束、写退出行。P2 的决定、唤醒、时间线与错误不变。
   - 号池额度一览：`GET /api/quota/overview` 与用量页卡片，按账户所在的号池（普通、Pro、Ultra，不是请求入口）× 模型列出可用、冷却、用尽、403/验证、其他与最早恢复时间。候选集另存与冷却期限平行的原因类别，账户池一次持锁只扫数组，不新建集、不更新 lastUsed；与主用模型供给同一 30 秒周期缓存，接口只读缓存；候选索引重建后扫不到的模型沿用上一次的统计最多 10 分钟（带 `as_of`）。只列候选索引里已有规范候选集的模型（主用、最近被请求过、预热分类过的）。
   - 规格的两个待定，用户 12-10 回复“按推荐”：
     - Q1（同键每分钟最多一行的例外）：采用模型过载刹车的先例：`QUOTA_PROBE_LIMIT` 改为 0 时学习中、暂停中的键立即写退出行，在设置行之前；停止服务时立即写出积压的行；这两种情况同一个键一分钟内可以有两行。docs/logging.md 写明了这两种例外。
     - Q2（一次持锁的尾部）：接受（不拆成多次持锁，也不加按集的结果缓存）。接受时规格写的前提是“自上次索引重建以来默认地址上请求过约 50～64 个不同模型才会超过 2 毫秒”，实现时发现不对：凡有冷却成员的集都要扫一遍长度为账户总数的数组（1.5 万个账户约 20～30µs/集），预热为每个驻留不足的分区按每个目录对话模型各建一个集，普通与 Ultra 都预热、目录约 32 个对话模型时每次启动后就到约 2 毫秒。实测数字见 docs/development.md 与 `691b4b5` 的提交说明；用户 12-10 按实际的成本重新确认：接受。
   - 金样不变：服务没有运行时 `quota_probe` 省略（与 `model_overload` 同一先例），第 4 节第 3 条原以为 P3 加状态字段会改金样，不会。“按账户展开”没有做（12-09 先不加，见第 6 节）。
5. ~~模型目录按内容只存一份~~：已完成（`dea6802`、`b66b383`）。
   - 共用：`SetCatalog`、`SetBuildCatalog` 与 `RestoreCatalogs` 经 `internCatalog`（`catalog_intern.go`）按完整内容（顺序、nil 与空、每个字段，`reflect.DeepEqual`）取得共用的只读切片，不按目录指纹（指纹按 ID 排序、不含 `ExtraHighThinking`）。共用表按标记清除：门槛为仍有账户引用的条目数的两倍、至少 64（常量，不是配置项），上一轮以来加入或命中过的条目多留一轮，`RestoreCatalogs` 整批存好、解锁之后才清理。账户目录发布后只读，访问器一律返回深拷贝（`cloneAccountModels`、`cloneModels` 起也深拷贝 `Channels`），`TestNoInPlaceAccountCatalogWrites` 扫描包内代码挡住原地改写。Client 侧本来就按内容键共用，核实后未改。
   - `CachedModels`：锁外的 `mergeModelSets` 同一份切片只合并一次（有负数 token 上限时退回逐份合并），锁内的 `buildOnlyModelsLocked` 跳过这次调用里已处理过、Playground 索引同一版本且此刻不会重建的 Build 切片；对照测试保留改前的两个函数逐一比较，输出逐字节不变。
   - 内存（合成测量，go1.26.11，Playground 60 个模型 × 15 个能力码、Build 35 个模型）：原先每个账户各一份约 121 KB，1.24 万个账户约 1.5 GB（Playground 约 1.0～1.65 GB，Build 默认启用、另约 0.25～0.42 GB）；改后 1.24 万个账户时每个账户约 60 B（`TestCatalogInternHeap` 的 `CATALOG_HEAP_ACCOUNTS=12400`：58 B 对原先 121,055 B，约 1/2074）。按账户的派生缓存（`Status` 与逐模型分类之后约 11 KB/账户）没有改，要不要共用等以后再看。
   - CPU（4 核沙箱，1.24 万个账户、Build 启用）：`CachedModels` 锁内约 18～21ms → 0.49～0.59ms，锁外合并 0.55～0.59s → 0.24～0.25ms；合成号池 1.5 万个账户共用一份 Build 目录时 `buildOnlyModelsLocked` 8.0～11.9ms → 0.43～0.48ms。共用表一次清理约 0.33ms（在账户池锁内），一次命中约 0.25ms（在锁外）。
   - 真实目录的大小与种数还没在服务器上核对，节省的内存与它成正比、不会增加。规格里可选的服务器测量不挡实施，见第 6 节；核对办法写在 docs/development.md 该条末尾。
   - `service.go` 只改 `CachedModels` 的一处注释，没动 bindingPrompt；金样不变。
6. ~~评估原项目 v0.3.18~~：已完成，v0.3.19 一起评（评估稿在仓库外，对照分叉 `37975fb` 与原项目 v0.3.17～v0.3.19）。用户 12-10 回复“按推荐”。
   - T1：已完成，在 main（`5b561f1`）。T3：用户选方案 B（去掉页面看得到的 JS 校验一项，只加其余 6 项），已完成，在 main（`46bdb69`），见 `docs/upstream-port.md` 3.7 与第 7 节的 B1、B2。
   - 批 5（已在 main，`6893ec9`；用户定了排在多服务器 C2 之前，第 2 项的 Cookie 修正按不碰禁区处理），各一个提交：
     - 1a 本地分词缓存（`tokenizer_cache.go`）：≥1 KB 的文本以 maphash 为键缓存 token 数（字节数也相同才算命中），最近最少使用、最多 65,536 条，只存哈希不存文本，不含指针的布局满时约 4.25 MiB；计数与不缓存时逐一相同。4 核沙箱基准：20 万 token 的 Anthropic 上下文估算 385～398 ms → 33～35 ms（剩下的几乎都是不足 1 KB、不缓存的短文本）。`GET /api/debug/perf` 加 `token_cache`，`./start.sh diag` 第 4b 段多一行命中率；没有状态字段、周期日志与配置键。
     - 2 Set-Cookie 合并的 ②③④（`auth.go` 照原项目 v0.3.18，另在 `accounts.go` 的写回 `mergeStateCookies` 加一条规则）：带 `Domain` 的去首尾空白、转小写、补前导点；找要替换的条目时先找域完全相同的，没有再找去点后相同的第一条（跳过来源主机自己的 host-only 条目），替换的条目保留位置、域改存为带点的写法（如 `.google.com`）；带 `Domain` 的删除把规范条目与不带点的重复条目一起删；`Max-Age>0` 优先于已过的 `Expires`；一批先全部解析，有一个解析不了就整批不写。Go 通道的 Cookie 头与签名值只在出现这类头或重复条目时变化，变化后与浏览器发的一致（下面的反方向除外）。`chromeauth/verify.go`（只在 Windows 上的 Chrome OAuth 导入验证）经同一个函数同样按 ②③④ 合并，代码不改，效果同样与浏览器一致；用户的 Linux 服务器不运行它。`Domain=google.com` 的 SIDCC 轮换现在是原地轮换，照常按 30 秒暂存写盘。`WAA_BACKEND=go` 下 Go 运行时（自己保留一份 Cookie）把只存了不带点条目的 Cookie 原地改存为 `.google.com` 后，写回认证文件时丢掉没有导出、而导出里有同名同路径带点条目的不带点旧条目（只这一个方向，带分区键的不动），运行时先轮换时认证文件里只留一条新值，签名与 Cookie 头取到新值；只改合并时这里会留下 `google.com` 旧条目在前、签名取到旧值（复查时发现的退步），在用户“按推荐”批的 Cookie 修正范围内改为在写回时处理。浏览器后端导出时带着 `installCookies` 装进去的 host-only 条目，按原来的规则替换，不丢、不多写盘，写回规则不改变 Cookie 头与签名。反方向（带点的旧条目没有导出、导出了不带点的）照旧两条都留、不带点的旧值在后：签名取到新值，Cookie 头里旧值排在第二。浏览器后端下 Go 通道改存只有不带点条目的 Cookie 之后一直这样（浏览器照样导出 host-only 条目）；go 模式下 Go 通道先于运行时轮换这个 Cookie、或同一 Worker 并发请求里改存之前取的导出晚于之后的导出写回时也这样，下次 Worker 或进程重启前运行时那一份带着带点的条目写回时收敛为一条，先重启就像下面 L6 的规范条目在前的重复条目一样留着。头里写 `Domain=google.com` 时这几种情形改前都只有一条（新值被之后的写回盖回旧值、签名取到旧值），写 `Domain=.google.com` 时改前旧值在前、签名取到旧值。规则见 docs/protocol.md 认证文件一节。
     - 4 JSON Schema（`schema.go`、`tools.go`）：工具参数与结构化输出里指向根 `$defs`/`definitions` 的本地 `$ref` 先内联（旁边只有注解、目标为 object 才展开；500 次、1 MiB、64 层任一超过就整个不内联），`exclusiveMaximum`、`uniqueItems`、`multipleOf`、`examples`、`deprecated`、`readOnly`、`writeOnly` 从线格式省略、不再让整个 Schema 降级为层级与类型。新编码出任何错误时按原先的方式再编码一次，与改前逐字节相同；原先能接受的函数说明与附加字数不变，完整 Schema 照旧附上。改前（`a3adaae`）143 个输入的结果存为 `testdata/schema_encode_before.json` 逐条对照，新增语料情形的做法见 docs/development.md。CPU：约 11 KB 的 pydantic 风格参数内联后约 32 KB，编码一次 6.5～6.7 ms（改前只编码形状 0.63～0.70 ms，直接发同样大小、没有 `$defs` 的 Schema 5.7～6.1 ms）；没有 `$defs` 的 Schema 只多两次子串查找。
     - 5 OpenAI Chat 与 Responses 的 system、developer 消息为数组时各段以换行拼接（照原项目 v0.3.18，原先首尾相连）；Gemini 多 part、字符串形式、Anthropic 的 system 块与 `instructions` 不变。发数组的客户端（LiteLLM 等转换器）更新后上游前缀缓存与降级判定记忆各重置一次。
     - 6 转录清理临时 Drive 文件时 DriveDelete 的 404 按已删除处理：转录照常返回，认证与模型可用照常记下；上传后回滚删除的 404 不再写 WARN（只改日志条件，上传并发与请求形态不变）。
     - 与原项目不同的地方都往保守的方向：第 2 项先找规范条目；第 4 项只让注解覆盖定义、只展开 object 目标、超限时整个不内联、结构化输出照旧附完整 Schema、新编码失败时退回原先的编码、内联后检查 `required`；1a 用不含指针的最近最少使用表。细节见各提交说明。
   - 留待以后，不挡上线：
     - **旧的不带点 Cookie 重复条目与 L6（第 2 项）**：旧合并另存的 `google.com` 条目（与 `.google.com` 同名同路径）不清理：清理后 `installCookies` 装进浏览器的 host-only 条目会在每个受保护请求的 `ReplaceCookies` 导出时又追加回来，反复写盘。规范条目在前时（旧合并把不带点的追加在后，通常如此；上面的反方向先重启时也是这样）更新落在规范条目上，签名取到新值、Cookie 头里旧值排在第二；不带点的条目在前、`.google.com` 在后时（之后浏览器导出才追加了 `.google.com`），签名与 Cookie 头一直取到旧值，直到服务器删除这个 Cookie 或旧条目自己过期。要不要一次性清理，等用户在服务器上跑 L6（命令见第 6 节）再定：“SID系同名重复”是有这种重复的认证文件数，“带分区Cookie”决定第 2 项 ①（分区 Cookie 不进第一方 Cookie 头、不参与签名取值）做不做，是 0 就不做。
     - **结构化输出的完整 Schema（第 4 项）**：内联后精确编码的结构化输出照旧在根说明附完整 Schema（说明与改前相同；原项目不附）。去掉它每个带 `$defs` 的结构化输出请求可少发最多 16 KB，代价是上游前缀缓存失效一次；用户问到 token 成本时再提。
   - 其余各项：第 7、8 项与 T7、T8 按用户 12-10 在主服务器的只读检查（L1、L4、L5 为 0，L3 为空）不做；T2 看评估稿附录的 C1（还没跑）；T4～T6 看 B2 等数据再定，统一更新之后单独上线；1a′、1a″ 是条件项，不在这一批；1b、zstd、原第 3 项、第 9 项与 multipleOf 改走 Build 不做。“这一轮”包不包括多服务器 C2～C5 还没定（默认批 5 之后接 C2）。
7. ~~多服务器 C2~~：已完成（提交 1 `CLUSTER_MODE` 配置键、2 身份与协议类型、3 模式接线、4a 主控启动、4b 单机与主控之间的热切换与设置接口、5 节点惰性启动、6 认领，8 文档；规格的提交 7 推迟到 C4）。
   - 用户 12-11 对规格的 6 个问题都回“按推荐”：Q1 节点的迁出、取包、迁入接口（提交 7）推迟到 C4，与主控的迁移调用方一起写；Q2 运行中重新认领时不再分配给本机的账户只报告（`unowned`）、照常运行，节点重启之后的认领才移进 stale；Q3 不改前端，`CLUSTER_MODE` 没有管理页控件，取值无效时出现在已有的无效配置提示里；Q4 除提交 7 外全做；Q5 主控与单机一样记下启动实例（改了第 4 节第 6 条原来的说法）；Q6 `CLUSTER_MODE` 取值无效时只在 `state.json` 读得出来、没有关闭过主控模式时按主控。
   - 现在能用的：`CLUSTER_MODE=controller` 时本机照常按单机服务，同时把账户与端口段登记进 `runtime/cluster/` 的归属表（为加入节点做准备），单机与主控之间保存设置即热切换，`PUT /api/cluster/settings {"mode":"off"}` 可以关闭；节点（只由主控装机写入，C3 才有装机）以空账户目录惰性启动，经节点内部接口的 `claim` 认领之后换上真实账户目录。节点只在测试里出现，请求不转发。
   - 与规格、计划不同的地方（以代码为准）见 `docs/cluster-plan.md` 开头的 C2 进度说明；设计、锁序（`clusterSwitchMu → envSaveMu → mu`、`node.mu → startMu → mu`）与 15 条已知限制见 docs/development.md“多服务器模式与认领闸门（C2）”；接口见 docs/protocol.md，日志见 docs/logging.md“多服务器”。
8. ~~多服务器 C3~~：代码与文档已完成（第 1.3 节）。用户 12-12 对规格的问题的答复：老服务器当主控（前提是合并已经跑完、不再回滚，验收之前要确认）；允许“显示直连管理地址”在页面上显示一次节点的完整管理令牌；全量做。两台机器的环境（系统版本、能不能下载 Camoufox）没有另外问，由验收指南的第 2 步检查。剩下的：合并 main `fb22db7` 之后的全部门禁与快进 main（有没有做完见第 0 节）→ **用户按验收指南在一台 Ubuntu 22.04 新服务器上实测**（第 6 节）→ 按结果修。
9. **能力码 91 模型的 `long-`、`full-` 回复仍被截断（四个提交 `99e93d4`、`fd35582`、`f6887f3`、`fb22db7`，接在 `45e1fb6` 之后，都已在 main）**：线上最近 40 次里有 7 次以没闭合的标签结束，都是写到一半被上游内容拦截之后没有救完整。
   - 提交 1（对所有模型）：其中 2 次是续写轮因静默、断流一个字没写出来就整个停了，还剩 4 轮没用。现在同一轮原样再发，连续最多 2 次（标志 `break_retry`）；续写的一轮在发送时网络就断了也按断流处理。规则见 docs/anti-truncation.md 3.4“无进展”的例外。只对假上游测过，真实上游要上线后看 `break_retry` 的救回比例。
   - 提交 2（只对能力码 91 的模型）：另外 5 次是续写轮以 `stop` 结束时标签仍开着（4 次只写了一两百到五百多字节），没有任何检测，当成写完、记“已救回”。现在这类模型的 `long-`、`full-` 从第一段起就加结束标记，缺标记、结尾没闭合时照样核对（所有者第 12 条，docs/anti-truncation.md 1.2 第 2 条 ③ 就此了结），`full-` 在 Playground 上改用标记、不包裹。核对轮被拦截时就此结束，不进换写法的阶梯；核对没问成时怎样结束见 3.5.3、3.5.5（标志 `check_failed`）。上线后先看：HTTP 400 有没有增加（历史补的标记与带签名的片段放在一起，没有实测过）、`原因=marker` 占比（模型常不常漏写标记，每次漏写多一轮核对）、结尾没闭合的比例（原来 40 次里 7 次）。400 增加时退回这一提交，再改成只加系统指令、不补历史。
   - 提交 3（只对能力码 91 的模型；线上还没有见过这种情形，先备着）：官网续写的一段写到上限、总上限还没写满，上游却没有给续写凭证时，原来回复就此按 `max_tokens` 结束；现在改用一次模拟续写接着写（标志 `token_lost`，规则见 docs/anti-truncation.md 3.11.2）。上线后按 `token_lost` 与 `方式=官网续写` 而有下一轮的进度行数，看目录单轮上限 32768 的模型给不给凭证；多半不给时另做一次改动，文字请求不再用官网分段。
   - 提交 4（只对能力码 91、目录单轮上限不低于总上限的模型，默认值下是单轮 65536 的三个）：文字请求只发一轮普通请求，不再按官网分段；结构化输出、必须调用函数的请求与抗截断关闭的 `long-` 照旧分段。依据是线上账本里这三个模型的普通请求都有一轮写过 32768 的（数字与规则见 docs/anti-truncation.md 3.11.1）。目录的上限写高了时有保险：一轮停在 32768 附近照样接着写。`LONG_OUTPUT_MAX_TOKENS` 在线上配成 262144 时这一提交对它们不起作用（总上限超过单轮上限，照旧分段），要在管理页改成 65536。只想退回这一提交时单独 revert 即可，这几个模型回到带标记的官网分段。

   退回的命令（在合并进 C3 的提交上试过）：提交 4 用 `git revert --no-edit fb22db7`，没有冲突。提交 2、3 单独 revert 在产品代码里就有冲突，要从新到旧连着退：先 `git revert --no-edit fb22db7 f6887f3`，要退提交 2 时再 `git revert --no-edit -X theirs fd35582`。最后这一条加 `-X theirs`，是因为合并时从 docs/protocol.md 的“哪些请求加”一条删掉了代码已经不写的原因 `官网续写计划`，revert 会在那一行冲突；取 revert 的一边就把它恢复了。

10. **工具连续调用中途 429（第 1.4 节的四个提交）**：客户端连续调用工具时，中途一次因号池侧的 429 失败，整条工具链就断了；200 已经发出之后才在流里报错的，中转还照样计费。多半发生在额度日末尾：主用模型在大多数账号上的当日额度已用完，剩下的几个账号全忙，工具续调与新问题一起先到先得、排满就 429。
    - 用户 12-28 的决定：不为这个问题改用其他模型，`model_fallback.go` 与规则不变；工具续调过了分界线最多按 5 分钟内能轮到的个数继续等；数据型心跳保留。没有新配置项，没有新的数据库列。
    - 代价：槽位总数不变，续调不丢，新问题就多失败一些，但都以 HTTP 429 结束，中转会退款。等过 50 秒的请求先回 200，这时用户停止、服务重启仍会计费；非流式的续调第一个字节可能很晚。首个事件来得慢的请求最晚 50 秒才收到响应头，前面反向代理的读超时要大于 50 秒。
    - 上线之前（提交 2 起的前提，用户在管理页“服务配置”里改，保存即生效）：上游已经下架的模型从 `ULTRA_PRIMARY_MODELS` 与 `MODEL_FALLBACKS` 里去掉。目录里还列着它时，规则触发就会去调用它；反复 403 还会让账号对它冷却，被当成额度用完。代码里的默认值这次没有改。
    - 上线之后，在服务器的程序目录里跑第 6 节的 T429 查询（只读，只输出个数），改前改后各跑一次。额度日最后一小时应当看到：续调的 429 接近 0，“先回200后报错”接近 0，其他的 429 与以前差不多或略多；重置之后恢复正常。“先回200后断开”是等待中被用户停掉、照样计费的次数，明显变多时再商量少给占位。`d252361` 上线之前的记录没有 `tool_followup`，都算在“其他”里。另看日志里占位的用量：`grep -h '继续等待 | 依据=' logs/aistudio2api*.log | grep -o '占位=[0-9]*/[0-9]*' | sort | uniq -c`，经常到上限说明光是续调就超过了供给，只能增加还有额度的账号。
    - 校准常量：主用模型整次生成的平均时长超过 5 分钟时调大 `poolWaitSlotTime`；首个事件的 90% 分位超过 60 秒时调大 `poolWaitTurnMargin`；重置后的第一秒出现裸 429 时调大 `poolWaitResetJitter`。
    - 退回：没有数据格式、配置或表结构的变化，旧版本可以直接用同一份数据，只是不认识新标志。按提交 4、3、2、1 的顺序撤：4 可以单独撤；撤 3 要先撤 4；撤 2 要先撤 4 和 3。把排队上限设为 0 不能代替退回：对主用模型 0 是“不排队”，对其他模型 0 是“不限时”。
11. **下一步：C4**（C3 验收之后）：请求转发、快速失败、分配与计划内迁移（计划 §8，含 C2 推迟的迁出、取包、迁入接口，读过载刹车与额度试探的状态，连同第 4 节第 6 条的 C4 各条）；**C5**：运维闭环（§9）。再之后是多服务器 1b（合并账本与诊断）、2（自动故障迁移与滚动更新）、3（体验与自动化）。
12. **工具续调 429 补齐（第 1.5 节的提交）**：第 10 项之后，续调仍会在这些地方 429：文字协议的客户端不认作续调；30 来秒的冷却、额度试探与出口限速在分界线之后才结束；占位按槽位估得太少，占过位的失败回来被挤掉；`/ultra` 默认 argon↔carbon 改用之后续调按新问题排；刚空出的账号被新问题在到达时抢走。报告里的“32s”是其他模型排满 `OTHER_QUEUE_WAIT` 之后的 Retry-After（30～33 秒），上面几条路径都会给出。
    - 用户 12-28 的决定照旧：不为这个问题改 `MODEL_FALLBACKS` 的规则与默认值，只让改用之后的运行同样保护续调。没有新配置项、数据库列与对外错误文本；新的日志字样只有 `越过分界线`、原因 `工具续调优先`、`占位=沿用` 与 `工具续调，占位已满，不再试`（见 docs/logging.md）。
    - 代价：额度日末尾新问题再多失败一些（都是 HTTP 429，中转会退款）；越过分界线的续调等恢复最多 2 分钟，之后还可能接着排到最晚一轮（首事件前期限之前 1 分钟）才拿到内容，那时再失败的错误在流内、照样计费；改用 carbon 的续调响应头最晚 50 秒才写出。
    - 已知局限（第五至九轮复查之后）：出口限流期间挑空闲端口时受限的排在最后，不受限的空闲端口只剩别的账号的亲和端口时，新启动的 Worker 占去它（原先先分受限的、从没分过或没有主人的端口），那个账号的亲和端口随之改写（第九轮复查判为取舍：不这样时没有亲和端口的备用账号都按受限的首选端口预测、全部剔除，扩容卡住）；Drive 条件下 Drive 状态未知的账号不算另一个出口上接得上的（多半没有 Drive 授权时越过又在流内失败）；流式新问题原地等全部冷却（最长 1 分钟）可能越过 50 秒写出响应头，之后受限出口上的账号裸 429 照样在流内失败（没改，新问题原先就这样）；判断时补充池有空位、之后一秒内被别的请求占满的竞态事先看不出，越过之后借不到，排队等它空出，仍可能失败计费；预测检测过没被别的进程锁住的端口 10 秒内不再检测，这期间被锁住时启动另找端口，仍可能落到受限端口上；越过时看不出另一个出口上唯一的备用账号现场启动会失败，失败之后照常用受限出口上的账号，仍可能在流内失败（`TestPoolWaitEgressOutside` 里现场启动失败的一行记着这个结果）；只有 Build 试探选过号的请求没有候选判断，一轮结束时按受限处理、不越过，一轮之内的等待（`stay`、原地等冷却）这时与只选过固定账户、绑定文件的选号一样不按出口判断，照旧可能越过；预测分段持锁之间让出一次（`runtime.Gosched`）只影响别的请求等 IP 池锁的时长，没有功能测试盯住（第八轮的基准测过）；另一个出口上只有坏号时不越过（宁可 429 退款，也不为多半被拒的账号写出 200）；下一轮借用条件去掉 Playground 优先这一步没有测试单独盯住（与主号池一侧对称）。
    - 上线之后跑第 6 节的 T429 查询，与第 10 项一样看额度日最后一小时；另看 `grep -h '越过分界线' logs/aistudio2api*.log | wc -l` 与 `grep -h '工具续调优先' logs/aistudio2api*.log | wc -l`，前者多而续调 429 仍不少时，看对应的 `原因=`；`占位=N/M` 的 M 比 1.4 那一批大得多是正常的（按放行速度算），N 偶尔大于 M 也正常（持有过占位的重新取时不看上限）。
    - 校准常量：`poolWaitRateWindow`（2 分钟）在放行很不均匀时可以加长；`poolWaitCrossWait`（2 分钟）在冷却普遍更长时可以加长，但不要超过最晚一轮减分界线。
    - 退回：没有数据格式与配置的变化。只能从最新的往回连着撤，撤到要去掉的那个为止：后面的提交改过前面的同一段代码与同一行文档（如 `26633b3` 改 `f9370b4` 的 `forTarget`、`69e1d21` 又改它；`d872280` 改 `b9e9061` 加的 `freshKey`；logging 的 `req_flags` 一行被好几个提交改过），跳着撤会冲突。全部撤掉的命令（在 12-31 的工作树里试过，没有冲突，撤完与 `d170e79` 逐字节相同；先撤本文档最近一次更新，`git log --format=%h -1 -- docs/handoff.md` 可以查到它）：`git revert --no-edit <本文档最近一次更新> 18bb60c 42ba6bf dc338e2 cc01faf a65c61d 2fdabb2 0fc91ed 477d952 83f41d5 2976d95 898faa5 6c7fcbc d4b85b1 a4fd5f9 a876c6e 69e1d21 15d6f09 72f9e89 daf97c4 9598f34 26633b3 641b7b9 9f44a38 d872280 59e18f8 b9e9061 f9370b4 c7db4e2 558a7d6 f22039c`；只撤一部分时取这串命令的前若干个。`d170e79`（Go 版本固定）与其余无关，不要撤。
13. **模型过载：非流式中途过载（第 1.6 节的提交）**：现网 24 小时 45 万个请求里过载相关的失败约 3000 个（0.66%）。用户看到的 “in 5s” 627 次：52% 是换号用尽仍过载（开头过载、连换几个号都过载），41% 是刹车试探期间被拒，其余是暂停末尾的拒绝与快速失败。被计费最多的是输出中途过载（1235 个）：流式 929 个已回 200、照样计费，非流式 306 个返回 503；这类失败零星、短暂，之后 5～40 秒内同模型的下一个请求 78～100% 成功。本批只做非流式的这 306 个（客户端还什么都没收到，丢弃重来对它不可见）与诊断口径。
    - 做法见 README“模型过载快速失败与刹车”的“非流式请求输出中途过载”一条与 docs/development.md“非流式交出前扣住”。要点：只扣经 Playground 的普通非流式请求（流式、long-/full-、Build、按官网分段即有官网续写能力的模型 max_tokens 超过 32768、Interaction、转写、视频不扣，两项都为 0 时不扣，与原先逐字节相同）；扣住不推迟过载判定与试探（每次发送扣住第一个事件时按收到首个上游事件记成功，总在这次发送自己的过载与同账号重发的判断之前）；丢弃的过载计入比例、不计入流式请求用的过载耗时估计。没有新配置项、数据库列与对外错误文本。新的日志字样：`非流式请求：上游在输出中途报模型过载（协议错误码 14，…），扣住的输出还没交给客户端，整段丢弃，按客户端还没收到内容处理 | 事件=… | 正文=… 字节 | 思考=… 字节 | 本次耗时=…`（INFO）、15 秒进度行 `非流式请求：输出扣住到本次生成结束（中途模型过载时丢弃重来）` 与 `非流式请求：扣住的输出已交出`；扣住期间上游卡住时的错误 `本服务扣住期间空闲期限 <期限> 到期（非流式请求扣住输出到本次生成结束，上游没有动静）`（功能关闭时同样的情形记为首事件后空闲期限，见 docs/logging.md）。
    - 代价：救回来的请求慢一次生成、多用一次额度；只输出了思考就过载的同样丢弃重来。
    - 上线之后看：`grep -h '非流式请求：上游在输出中途报模型过载' logs/aistudio2api*.log | wc -l`（丢弃的次数）；`tools/diag_busy.sh` 里首事件后的码 14 503 非流式的应降到接近 0（只剩 long-/full-、Build、按官网分段与 Interaction）；`grep -h '非流式请求扣住输出到本次生成结束' logs/aistudio2api*.log | wc -l` 为扣住期间上游卡住到期的个数，原先记为首事件后空闲期限；刹车的成立与解除次数不应因此变多（`模型过载，暂停新请求` 与紧跟着的 `原因=进行中的请求成功`）。
    - 已知局限：`full-` 的 `first_event_ms` 仍按放出的时刻（与原先相同），没有 full- 带访问日志的 app 测试环境来守住它，只由 full- 排查记录照旧按放出时刻的测试间接守住；扣住期间按空闲 `REQUEST_TIMEOUT` 判断，没有 full- 那种 90 秒上游静默检查。
    - 退回：没有数据格式与配置的变化。只能从最新的往回连着撤：后面的提交改过前面的同一段代码与同一行文档（`overload_run.go` 的 `ObserveResend`、`runtime.go` 的 `onHeld`、README 的同一条），跳着撤会冲突。全部撤掉（从本文档最近一次更新起，`git log --format=%h -1 -- docs/handoff.md` 可以查到它；中间那个只改文档与注释的提交同样要撤）：`git revert --no-edit <本文档最近一次更新> <第四轮的文档修正> bd51489 8247f4a 9eb6f1b ef6e870 5fe141c`，撤完与 `c0d0a33` 逐字节相同（在 01-01 的工作树里试过，没有冲突）。
14. **模型过载：刹车试探提前判定与多个试探（第 1.7 节的提交）**：针对第 13 项里刹车试探期间被拒的 258 次 “5s”（41%）。原先一段暂停到期后只放 1 个试探、要等首个上游事件才出结论，hydrogen 这类慢模型中位 30 秒、最长 48 秒，这段时间其余请求全部被拒；这些被拒请求的下一个请求 68% 成功，上游多半已经恢复。
    - 做法见 README“模型过载快速失败与刹车”的刹车一条与 docs/development.md 的“刹车”。要点：同时最多 3 个试探（`overloadParams.probeConcurrency`；额度试探的闸门不设、仍为 1）；提前判定的等待 5 秒（`probeAcceptGrace`），只用于试探这次同步发出、已接下、不是 long- 续写运行与续写状态、租约在票所属分区的尝试；到时先不阻塞地读一次事件流，同一时刻已到的事件优先。不变量：一轮只有这一张试探票（或提前判定时这一轮没有别的票在途、也没有失败）时，试探自己的过载恰在原规则会翻倍时翻倍（首个事件之前、这一轮兜底时刻之前、期间没有真实成功），提前判定只把解除提前；多张票时的三处不同见下面的已知偏差。没有新配置项与数据库列（`header_ms` 在已有的 attempts JSON 里），对外 503 的文字不变；`Retry-After` 只有一处不同：一个试探过载、其余试探仍在途时键仍为试探中，这个试探请求自己以 503 结束时 `Retry-After` 为试探中的 5 秒，不是下一段暂停的剩余。
    - 选择与理由：N=3 是设计评审的折中（N=2 的试探期拒绝多一些、白跑少一些，改一个常量）；G=5 秒取“响应头 503 约 1.5 秒就回”与“200 之后流尾报过载多半在几秒内”之间，现网还没有 `header_ms`，这个分布是估计。
    - 代价：上游没恢复时每轮最多 3 个试探白跑（多打上游几次；试探请求过载后按收紧规则最多再换 `OVERLOAD_RETRY` 个号，仍过载的收到 503）；提前判定可能误判，误判时撤回会再暂停一段（级别 +1），期间进来的请求按正常发往上游，最多多吃一轮过载。
    - 新的日志字样：时间线 `模型过载试探提前判定成功（上游已接下，5s 内没有报过载），刹车解除 | 分区=`（INFO）与 `提前判定成功的试探随后过载（上游接下后 Xs）| 处理=`（WARN）；运行日志 `模型过载试探提前判定有误 | 分区= | 模型= | 接下后= | 处理= | 请求=`（WARN）；时间线 `提前判定成功的试探没有收到首个事件就结束，本请求随后又过载（上游接下后 Xs）| 处理=`（WARN）；`处理=` 另有 `不处理（刹车设置改过）`、`不处理（之后已有请求成功）`、`不处理（已过兜底时刻）`、`不处理（已在级别 N 或以上）`；解除行的原因 `试探提前判定成功（上游已接下，5s 内没有报过载）` 与 `试探=N 次（最后一轮 k 次过载）`（N 为整段，k 只是最后一轮只记下、没有翻倍的）；试探失败行在兜底、最后一张没有证据与撤回时带 `原因=`；撤回进入新的一段时成立行以原因代替样本。只有一个试探、没有提前判定时试探失败行与原先逐字相同。
    - 上线之前可选：在旧版本的账本上跑 `bash tools/diag_overload.sh`（默认按新规则）与 `PROBES=1 PROBE_EARLY=0 bash tools/diag_overload.sh`（旧规则）对照，看每组的“试探：”一行（试探中被拒的个数、一轮的时长、撤回次数）；旧账本没有 `header_ms`，只对以过载结束、超过 5 秒的尝试按“接下之后才报”估计（撤回偏多），429 等其他失败不估计；`SELFTEST=1 bash tools/diag_overload.sh` 另核对 27 项回放场景。
    - 上线之后看：`grep -h '模型过载试探提前判定有误' logs/aistudio2api*.log | wc -l` 对比 `grep -h '原因=试探提前判定成功' logs/aistudio2api*.log | wc -l`（误判比例，超过三成就考虑把 5 秒调长）；跑 `bash tools/diag_overload.sh` 看开头“接下之后才报的过载”一行（HTTP 200 之后才报的占多少、接下到过载的间隔超过 5 秒的比例，这是调 5 秒的依据）；`tools/diag_busy.sh` 里 “5s” 的刹车拒绝应明显变少；`grep -h '模型过载暂停解除' logs/aistudio2api*.log | grep -c '原因=试探超时放开'` 应接近 0。
    - 调整：5 秒与 3 个都是 `internal/app/overload_guard.go` `defaultOverloadParams` 里的常量（`probeAcceptGrace`、`probeConcurrency`），改了同步 README 两份、docs/logging.md、docs/development.md、`.env.example`、config.go 注释、管理页文案与 `tools/diag_overload.sh` 的 `RULE`。
    - 已知偏差（复查之后留下，文档里写明，见 docs/development.md 的“刹车”）：提前判定时记的成功样本从不收回（撤回时、那次发送没有收到首个事件就结束时都留在窗口里，多一个成功）；一轮有多张票时提前判定的解除让其余票作废，之后与原规则有三处不同：那次发送没有收到首个事件而请求就此结束时这一轮别的票的过载不再翻倍，那次发送随后过载而其余票仍在途时撤回立即按 +1 重新暂停（原规则只记下、等其余票；之后别的票成功解除但保留 +1 之后的级别，期间 `Retry-After` 为暂停的剩余而不是 5 秒），这一轮已有别的票过载而那次发送到兜底时刻还没有首个事件时原规则在兜底时刻翻倍、现在不翻倍；闸门的事件在放锁之后交给 notify，两个并发的操作的日志行先后可能与发生的先后相反（只影响日志顺序，状态不受影响）。
    - 退回：没有数据格式与配置的变化，`header_ms` 是 omitempty，旧版本读到会忽略。从最新的往回连着撤到 `78723f9`（`git revert --no-edit <本文档最近一次更新> dd0efbf f9046c7 f56ed78 ff6c908 78723f9`），撤完与 `9df1591` 逐字节相同。
15. **经代理时浏览器的 HTTP/2 保活（第 1.8 节的提交）**：carbon 的发送有 17.1% 在响应头之前被断开，多数（对得上时刻的 90 次里 62 次）白等 50 多秒再换号，上游多半已经开始处理，可能还多扣一次额度（没有证实）。
    - 做法、取值的理由与实测见 docs/development.md“经代理时的 HTTP/2 保活”。没有新配置项；只对更新之后启动的浏览器生效（重启服务即全部生效）。
    - 预期：发送后 50～57 秒的那一批（对得上时刻的 90 次里 62 次）应基本消失；其余的时长分散，原因不全清楚，不一定都消失。代理的断开是推断，没有在代理商一侧核实：更新后比例没有明显下降就说明推断不对，按下面退回。
    - 更新后 1～2 天在服务器的程序目录里跑（只读，只输出个数；以最近一次启动为界；打印的“程序最近一次启动”不是更新那次时，守护自动拉起也会改它，前后两段都是新版本，不能比）：

      ```bash
      python3 -I - <<'PY'
      import sqlite3, json, os, time, collections
      start = os.path.getmtime("run/aistudio2api.pid") * 1000
      c = sqlite3.connect("file:runtime/requests.db?mode=ro", uri=True)
      n = collections.defaultdict(collections.Counter)
      for t, d, model, f, err, att in c.execute("SELECT time,duration_ms,model,first_event_ms,error,attempts FROM requests WHERE time>=? AND protocol IN "
              "('openai-chat','openai-responses','anthropic','gemini','interactions')", (min(start, time.time() * 1000) - 86400000,)):
          side = "启动之后" if t - d >= start else "启动前 24 小时"
          name = lambda m: m if m == "gemini-4-carbon" else "其他模型"
          for a in json.loads(att or "[]"):  # 改用其他模型的请求，每次尝试各记各的模型
              if a.get("account") and a.get("error"):
                  key = (side, name(a.get("model") or model))
                  n[key]["发送"] += 1
                  n[key]["响应头前断开"] += "NetworkError when attempting" in a["error"]
          key = (side, name(model))
          n[key]["发送"] += f > 0
          n[key]["中途断开"] += f > 0 and "Error in input stream" in (err or "")
      print("程序最近一次启动：" + time.strftime("%m-%d %H:%M", time.localtime(start / 1000)))
      for key in sorted(n, reverse=True):
          v = n[key]
          print("%s | %s：发送 %d，响应头前断开 %d（%.1f%%），中途断开 %d" % (key + (v["发送"], v["响应头前断开"], 100.0 * v["响应头前断开"] / max(v["发送"], 1), v["中途断开"])))
      PY
      ```

    - 要留意的坏迹象：其他模型的“响应头前断开”比更新前高，或 carbon 的没有降反而升。
    - 退回：`git revert` 这一个提交即可，没有数据格式与配置的变化。

12-09 告诉用户的顺序就是 2～7（第 8、11 项是第 7 项的后续，第 9、10、12 项是期间另做的；用户 12-10 定了批 5 排在多服务器 C2 之前）。C2 并进 main 之后接 C3。

每一批的做法：独立规格 → 实现 → 两轮独立复查 → 第 3 节的全部门禁 → 快进推 main → 看 CI。

## 6. 等用户回复的事项

- **多服务器 C3 的真机验收**：验收指南（中文，逐条命令、应该看到什么、发回什么）在仓库外交给用户；主控为老服务器，节点为一台全新的 Ubuntu 22.04，装机之前先拍快照。验收之前要做的：代理商后台把节点的出口 IP 加进白名单、安全组放行主控到节点 SSH 端口、宝塔的备份排除程序目录下的 `runtime/`。结果还没有，收到之后记在这里（步骤号与通过与否，不写地址）。

- **工具连续调用中途 429**（第 5 节第 10 项），第一条是上线的前提，其余不挡上线：
  - 下架的模型从 `ULTRA_PRIMARY_MODELS` 与 `MODEL_FALLBACKS` 里去掉了没有。
  - 中转里这个模型有没有别的渠道：有的话，工具续调在 45 秒时返回 HTTP 429、让中转换渠道更好，不必继续等。
  - 非流式的工具续调多不多、前面代理的读超时多长：超时短的话，非流式续调不该占位。
  - 中转有没有打开“无输出失败不扣费”一类的设置：打开后，200 之后没有内容就失败的请求不再计费（用户自己中途停止的不算）。
- 号池额度一览要不要加“按账户展开”（每个账户哪些模型用尽、几点恢复，数据在各账户的冷却记录里）：12-09 先不加，P3 没有做，用户想要时再加。
- 额度上限表与估算剩余次数（用户 12-10 给了按权益 Free/Pro/Ultra 的每账号各模型额度表，表本身不进仓库）：建议在管理页做可修改的“额度上限表”，号池额度一览按账户权益估算今天剩余次数与总容量。待用户回复 3 个问题：这些数是否为每账户每天的请求数、按太平洋时间零点重置；同一账户的 Playground 与 Build 是各一份还是共用；要不要做、排在第 5 节哪一项之前（原问的是排在“模型目录按内容只存一份”之前，用户回复之前那一项已按顺序做完）。用户 12-10 说晚点回复，在那之前按第 5 节的顺序做。另建议用户在两台服务器把 `PAID_ONLY_MODELS` 补上表里 Free 不能用的文本模型（画图模型等用户给模型 ID）。
- （可选）管理页“需要重新登录”与 403 的账号数，用来核对重启修复的效果。
- （可选，不挡实施）模型目录按内容只存一份在服务器上的核对：部署前不用重启，发启动日志 `模型目录缓存载入` 那一行的 `目录=` 与最大几个 blob 的大小，用来核对“10～30 种目录、每种 100～230 KB”的假设（1.0～1.65 GB 的估算按它算）；要准确的存活堆，需要带 `GODEBUG=gctrace=1` 重启一台约 25 小时（每次 GC 多一行日志），否则只在重启后 1 小时与 25 小时各读一次 RSS（可能差到两倍）。推荐只发前两个数、看 RSS。做法见 docs/development.md“模型目录按内容只存一份”末尾。
- （不挡上线）批 5 第 2 项留下的一件事，见第 5 节第 6 项：请用户在服务器上跑下面的 L6、把输出发回，再定要不要一次性清理旧合并留下的不带点 Cookie 重复条目、第 2 项 ① 做不做。

L6：认证文件里带分区 Cookie 的、SID 系 Cookie 同名重复的各有几个（在程序目录里跑，只输出个数，不含邮箱与 Cookie 值；认证目录不是默认的 `auth` 时换成实际的）：

```bash
find auth -name storage-state.json -print0 | python3 -I -c '
import json, sys
total = part = dup = bad = 0
for p in sys.stdin.buffer.read().split(b"\0"):
    if not p:
        continue
    total += 1
    try:
        with open(p, "rb") as f:
            cookies = json.load(f).get("cookies") or []
    except Exception:
        bad += 1
        continue
    if any(c.get("partitionKey") for c in cookies):
        part += 1
    seen = {}
    for c in cookies:
        if "SID" in c.get("name", ""):
            k = (c.get("name"), c.get("domain", "").lstrip(".").lower(), c.get("path"), c.get("partitionKey") or "")
            seen[k] = seen.get(k, 0) + 1
    if any(v > 1 for v in seen.values()):
        dup += 1
print("认证文件=%d 读不了=%d 带分区Cookie=%d SID系同名重复=%d" % (total, bad, part, dup))
'
```

T429：工具连续调用中途 429 上线前后的对比（第 5 节第 10 项）。最近 26 小时按北京时间的小时分“续调”与“其他”计数，把 `MODEL`、`POOL` 换成要看的模型与号池（账本的 `pool` 列）：

```bash
MODEL=主用模型的ID POOL=ultra python3 -I - <<'EOF'
import collections, os, sqlite3, time
db = sqlite3.connect("file:runtime/requests.db?mode=ro", uri=True)
rows = db.execute(
    "SELECT time, status, duration_ms, first_event_ms, stream, delivered, req_flags FROM requests"
    " WHERE time >= ? AND pool = ? AND model LIKE ?",
    (int((time.time() - 26 * 3600) * 1000), os.environ["POOL"], "%" + os.environ["MODEL"]))
hours = collections.defaultdict(collections.Counter)
for at, status, took, first, stream, delivered, flags in rows:
    kind = "续调" if "tool_followup" in (flags or "").split(",") else "其他"
    count = hours[time.strftime("%m-%d %H", time.gmtime(at / 1000 + 8 * 3600)), kind]
    empty = stream == 1 and took > 50000 and delivered == 0 and first == 0
    count["请求"] += 1
    count["429"] += status == 429
    count["先回200后报错"] += empty and status in (429, 503, 504)
    count["先回200后断开"] += empty and status == 499
    count["先回200后成功"] += stream == 1 and first > 50000 and status == 200
for key in sorted(hours):
    print(*key, *(f"{name}={number}" for name, number in hours[key].items()))
EOF
```

- **模型过载的其余改进**（第 5 节第 13 项；01-01 给用户解释的六项里 ①③ 已做，② 用户 01-02 说“先做试探改进”，已做，见第 1.7 节与第 5 节第 14 项；下面几项还没定，用户定了再做）：
  - ② 已做（01-02，第 1.7 节）：上线前可选用旧账本回放对照（第 5 节第 14 项），N=3 与 N=2 之间用户可以再定（改一个常量）。
  - ④ 换号用尽之后、回 200 之前再试一轮，针对换号用尽仍过载的 325 次（52% 的 “5s”）：最后仍失败的要多等 10 秒左右，过载时多打上游；会改“正常状态按原规则换号”的设计，要不要加开关由用户定。
  - ⑤ 流式中途过载（每天约 929 个、计费的大头），两个开关都默认关：A 先扣住思考、出现正文再一起放出（救只输出了思考的一半，代价是看不到实时思考，满 50 秒还没有正文时仍得先回 200）；B 正文写到一半断了换号接着写（复用续写，接缝处可能重复或不通顺，风险最高）。
  - ⑥ 不改代码就能试：管理页把 `OVERLOAD_PAUSE` 设成 0（只收紧、不暂停，保存即生效，随时能改回）：刹车拒绝与试探期的 “5s” 全部消失，过载期间每个请求最多试 2 个账号，失败时提示约 15 秒，代价是过载时多打上游。
  - 附带发现：`/ultra` 的 gemini-4-carbon 成功率只有 64%，过载只占它失败的约五分之一，其余多半是额度问题，可以另查。服务器上运行的程序是 12-24 启动的，第 1.5、1.6 节的改动都还没上线（用户 12-08 决定服务器等这一轮工作全部做完后统一更新，见第 0 节）。

Drive 授权的账户比例、移植计划附二第 3 条的输出与 Plus 账户数、服务器的 `go version` 用户 12-08 已答复或已决定，见 `docs/upstream-port.md` 第六节第 4～6 项。

## 7. 必须遵守的约束（摘要）

- 不改 `internal/waa`、`internal/chromeauth`、`internal/proxydial*`、`internal/proxyrelay`，不动浏览器指纹、TLS/HTTP2、网络形态与 WAA 模拟；`internal/camoufoxnative` 只做用户批准过的页面诊断与适配类改动。
- `internal/camoufoxnative` 的启动首选项例外（用户 12-10 特批 T3，见 docs/development.md“Camoufox 启动首选项”与 `docs/upstream-port.md` 3.7）：用户 12-10 选 B，只批了这 6 项，`network.process.enabled=false`、`extensions.webextensions.remote=false`、`media.utility-process.enabled=false`、`javascript.options.mem.nursery.max_kb=4096`、`gfx.webrender.max-shared-surface-size=512`、`media.sanity-test.disabled=true`，据我们所知页面都看不到。`browser.opaqueResponseBlocking.javascriptValidator=false` 明确不批：原项目在 152 上设了，但页面看得到（跨源 no-cors 载入的非 JS 内容由 `error` 变成 `load`，与原版 Firefox 不同），以后也不得加，ORB 的其他首选项也不动。`media.utility-process.enabled=false` 在 152 上实测不起作用，照原项目保留。详见 development.md 同一节。不得顺带加 `media.rdd-process.enabled=false`、`remote.prefs.recommended=false`、`browser.cache.memory.enable=false`、字节码缓存压缩或 `media.gmp-manager.updateEnabled`，磁盘缓存保持 256 MB；其他启动首选项仍要另行特批。
- 同一处的第二个例外（用户 01-02 特批“1、b”）：只在有代理时写 HTTP/2 保活的两项，`network.http.http2.ping-threshold=40` 与 `network.http.http2.ping-timeout=26`（见 docs/development.md“经代理时的 HTTP/2 保活”）。两个值有实测的约束，不要单独改其中一个，也不要把间隔改到 40 秒以下（谷歌前端嫌 PING 太密时断开整条连接）。TLS、SETTINGS 与其余 HTTP/2 行为仍不动。
- 尽量不改 `internal/aistudio/runtime_go.go`、`runtime_native.go`；`upload.go` 不改并发与请求形态；`service.go` 的 bindingPrompt 只做用户批准的 3.1。
- 新配置项必须能热更新，并同步 README.md、README_en.md、.env.example 与管理页。
- 对外错误文案用 `official_errors.go` 的英文写法，不引入 new-api 自动禁用渠道的关键词。
- 密码、代理凭据、Cookie 不进日志、错误与界面；API Key 只显示末 4 位、文件 0600。
- 仓库、测试、文档里不得出现真实邮箱、密钥、代理账号、服务器地址与密码；测试只用 example.com。
- 提交说明用中文：第一行写清现象与改法，正文分“现象、原因、改动、测试”四节，末尾两行署名照会话要求写；代码、文档与提交正文里不写 AI 助手的模型名称。
- 开发在 `claude/affectionate-hawking-7bf2l3` 上进行，main 只接受快进；不开 PR。
- 用户更新命令（在服务器的程序目录里）：

  ```bash
  git fetch https://github.com/ald2015-lr/aistudio2api.git main && git reset --hard FETCH_HEAD -- && ./start.sh build && ./start.sh restart
  ```

  批 4 并进 main 后的第一次更新：服务器的 Go 是 go1.25.0，低于 go.mod 的 `toolchain go1.26.11`，`./start.sh build` 会先经 GOPROXY（默认 proxy.golang.org）下载 go1.26.11 工具链一次，存进 Go 模块缓存，以后复用（原先模块缓存是热的，Go 部分不用联网）。下载失败时构建在前端构建与 Go 编译之前就报错退出，`&&` 不会执行 restart，运行中的服务不受影响；proxy.golang.org 不通时把命令里的 `./start.sh build` 换成 `USE_CN_MIRROR=1 ./start.sh build`（工具链与依赖都走 goproxy.cn）。

  更新挑北京时间凌晨 5～7 点的低峰；更新后看哪些日志与管理页，见 `f8115eb` 与 `6d7c082` 的提交信息和 docs/logging.md。

  T3（Camoufox 少开辅助进程）上线前后的检查：在服务器的程序目录里，更新前跑一次下面的 B1、B2，更新后 1～2 天再跑一次，两次的输出一起发回。B1 按进程类型数 Camoufox 进程，同一次更新里的其他改动不改这个数。

  ```bash
  # B1 每类 Camoufox 进程的个数和常驻内存（最后一列是进程类型，parent 是主进程）
  ps -eo rss=,args= | awk '/[c]amoufox/{t=($0~/-contentproc/)?$NF:"parent"; n[t]++; r[t]+=$1} END{for(k in n) printf "%-8s n=%d rss=%.1fGB\n",k,n[k],r[k]/1048576}'
  # B2 近 60 秒所有 Camoufox 进程合计用了几个核（平时的负载下跑一次，最好空闲时段再跑一次）
  pids=$(pgrep -f '[c]amoufox')
  ticks(){ for p in $pids; do sed 's/.*) //' /proc/$p/stat 2>/dev/null; done | awk '{s+=$12+$13} END{print s+0}'; }
  a=$(ticks); sleep 60; b=$(ticks)
  awk -v d=$((b-a)) -v hz=$(getconf CLK_TCK) -v n=$(echo $pids | wc -w) 'BEGIN{printf "camoufox 进程 %d 个，近 60 秒合计约 %.1f 核\n", n, d/hz/60}'
  ```

  - 更新前：用户 12-10 在主服务器（135 个浏览器）跑的 B1，主进程之外 socket 134、rdd 134、forkserver 134、utility 133，没有单独的 tab 进程。
  - 预期：更新后 socket 行没有了；utility、rdd、forkserver 行照旧（每个浏览器各 1 个；JS 校验开着时 utility 进程在浏览器启动后几秒就起，这一项没批，T3 不再省这个进程）；tab 行（扩展进程算在里面）不会比更新前多。RSS 会把共享页面重复计入，装了 smem 的话看 PSS 更准。
  - 更新后在可见登录浏览器里留意音视频是否正常（沙箱核对过 WAV、Opus、Vorbis、MP3、FLAC、VP8、VP9、AV1，没核对 H.264、AAC）。据我们所知 T3 的 6 项页面都看不到（见 docs/development.md“Camoufox 启动首选项”的“页面看得到的变化”）；检测方面有变化时，先按最后一条抓包对照 TLS 与 HTTP/2。
  - B2 比更新前明显高时，单独去掉 `javascript.options.mem.nursery.max_kb` 这一项（T3 里唯一用 CPU 换内存的一项）。
  - 上线前后各抓一次包，核对 TLS 与 HTTP/2 的字节不变（经代理的连接静默时 PING 由每 58 秒变成每 40 秒除外，是预期的，见 docs/development.md“经代理时的 HTTP/2 保活”）；沙箱里只核对过 ClientHello 与代理连不上时的错误页（见 docs/development.md“Camoufox 启动首选项”），没有核对 HTTP/2。

## 8. 墙钟测试加固（`a9d8c75`～`278e5c1`）

- **起因**：CI 机器一次超过 300ms 的停顿（写盘、GC、抢 CPU）就能让按墙钟只留亚秒余量的测试失败，`a980965` 修的偶发就是这样。
- **做法**：先列出按墙钟依赖 1 秒以内窗口、期限或用时上下限的测试；每个候选用 `go test -overlay` 在关键位置注入一次 350ms～1s 的停顿（overlay 里的辅助函数调 `syscall.Nanosleep`，被信号打断时续睡），改前确定失败、不注入时通过才算证实。证实的测试改在 `testing/synctest` 气泡里按假时钟走，用时与间隔断言收紧到假时钟下的确切值；需要真实 HTTP 连接的改经内存管道（`net.Pipe`）服务（internal/api 的 `newPipeServer`、`startStreamVia` 在 `cancel_diag_test.go`）。生产代码不变。
- **结果**：30 个提交，首轮 12 组 108 个、补查 18 组 139 个测试，涉及 internal/app、internal/aistudio、internal/api 的 84 个测试文件。每组独立复查、两个反驳者、修复，整合后再做最终审查（范围、运行、复核三个视角）。第 3 节全部门禁（含隔离网络复跑）、金样与负载下复跑都通过，标签 `g278e5c1`。
- **没改的**：
  - 禁区里的 6 个（第 7 节不许改）：internal/proxyrelay 的 `TestReleasedListenerStaysWhileActive`、`TestHeaderLimits`、`TestConcurrentTunnels`，internal/camoufoxnative 的 `TestProtectedCloseAfterDoneDoesNotBlock`、`TestCompleteOnboardingLoop`、`TestProtectedStaleWaiterDoesNotDelayNewPoll`；其中 `TestConcurrentTunnels` 与 `TestProtectedStaleWaiterDoesNotDelayNewPoll` 没有做停顿证实。
  - 证伪的 2 个（一次 350ms 或 1s 的停顿不会让它们失败）：`TestEgressConcurrentNoOversubscribe`、`TestLostWarmRaceNeverReportsAllCooling`。
- **没查完**：补查到第 3 轮的上限就停了，第 3 轮还找到 23 个新的，所以可能还有遗漏。

## 9. 运维脚本：按 IP 池端口段拆分到第二台服务器

`tools/split-migrate.sh` 只在分支 `claude/split-migrate`（`17fdc70`，基于 `d37684c`），不进 main。12-09 用它把一台服务器静态固定 IP 池的端口段一分为二：原服务器热更新缩小端口段（不重启），后一段端口上的账户连同端口一起搬到第二台，每个账户的端口（出口 IP）不变。

- 在原服务器上以 root 运行，子命令 `plan`（只读：检查两边、计算拆分点、预演第二台的 `.env`、从两台分别经代理测出口 IP）、`apply`（每步可从停下处继续）、`rollback`、`status`；第二台地址第一次用 `TARGET=root@<IP>` 指定，记在 `/root/split-migrate/target`。
- 只支持 `PROXY_POOL_MODE=static` 且 `PROXY_POOL_FIXED` 为真；其他出口方式拒绝。第二台先预置固定分配表再第一次启动，启动后逐个核对端口与日志里的“沿用分配表 … 段外重分=0”，不一致就停掉第二台。
- 第二台若是新版本、原服务器是重启修复之前的旧版本，旧版本记下的“需要登录”到了第二台会按“旧版本记录迁入”停放（第 4 节第 10 条），管理页的可用数暂时偏高，由后台浏览器复核陆续确认。
- 这是多服务器 C2～C5 之前的过渡办法；分支上只有生成后的单个脚本（内嵌 Python 部分）。
