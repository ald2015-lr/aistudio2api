# 运行日志

管理页面与控制台使用同一组结构化事件。页面按请求汇总展示，控制台向标准错误输出逐行 JSON。日志来源使用 `service`、`request` 或实际执行账户的 Google 邮箱。

管理 API 通过 `GET /api/events` 推送历史快照和后续增量。账户创建等尚未绑定正式账户的认证操作使用 `auth` 来源。

## 日志结构

| 列 | 含义 | 示例 |
| --- | --- | --- |
| 时间 | 事件发生时间 | `22:26:46` |
| 级别 | 当前事件结果 | `INFO`、`WARN`、`ERROR` |
| 来源 | 服务、待调度请求或执行账户 | `service`、`request`、`account@example.com` |
| 消息 | 阶段、现场指标和错误 | `生成服务就绪`、`事件流停顿` |

管理事件 DTO（管理 API 返回的事件对象）使用以下字段：

| 字段 | 语义 | 示例 |
| --- | --- | --- |
| `time` | RFC 3339 时间；页面显示本地时间 | `2026-08-30T02:10:00+08:00` |
| `level` | 当前事件级别 | `WARN` |
| `source` | `service`、`request`、`auth` 或账户 label | `request` |
| `message` | 阶段、指标和原始错误 | `事件流停顿 | ...` |
| `event` | 稳定事件名 | `request.started`、`request.progress`、`request.finished`、`runtime.message` |
| `request` | 请求标识、状态、用量与诊断字段 | 请求事件携带该对象 |

`INFO` 记录状态推进和完成结果，`WARN` 记录等待、切换与客户端取消，`ERROR` 记录失败结果。管理页面支持按级别、来源和消息文本筛选，日志正文可以选择和横向滚动。

请求错误保存在 `request.error` 并直接展示在请求行下方。运行事件的错误详情保留在 `message` 中。

网络错误（连接被拒、超时、TLS 失败等）的文本里，请求地址只保留到路径，查询串写成 `?<redacted>`，如 `Post "https://…/channel/bind?<redacted>": read: connection reset by peer`：WebChannel 的 `SID`、`gsessionid`、`RID` 与 Drive 断点续传的 `upload_id` 不进运行日志、冷却原因与 `tools/trace_pack.sh` 诊断包（见 [protocol.md](protocol.md)）。

## 启动过程

管理进程先载入账户并启动控制面。完成后管理页面可以查看账户、配置和日志，此时生成服务保持 `STOPPED`。

```text
INFO  service  运行时装配 | 1/3 | 载入账户
INFO  service  账户载入完成 | 账户=28 | 跳过=0 | 耗时=6ms
INFO  service  运行时装配 | 2/3 | 校验 Camoufox | 账户=28
INFO  service  运行时装配 | 3/3 | 创建协议客户端
INFO  service  协议运行时就绪 | 账户=28 | 耗时=31ms
INFO  service  管理监听启动 | 地址=127.0.0.1:2048
INFO  service  管理服务就绪 | 地址=http://127.0.0.1:2048
INFO  service  管理页面已打开 | 地址=http://127.0.0.1:2048
```

`账户载入完成` 为读全部账户目录（每个账户的 `account.json`、认证文件与运行态）的结果：`账户` 为载入的账户数，`跳过` 为无法载入、账户 ID 重复或资源冲突而跳过的目录数（每个另有一行 `WARN service 跳过无法载入的账户目录 | 错误=…`，写在这一行之前），`耗时` 为读这些目录用的时间（精确到毫秒）。每次装配生成服务（启动、重启、重建生成服务）都写一行；它不以 `运行时装配` 开头，`tools/diag_build.sh` 不把它记为服务启动。启动时要不要改为并行载入，按这一行的耗时判断（查看：`grep -h "账户载入完成" logs/aistudio2api.log.1 logs/aistudio2api.log | tail -3`）。

`AUTO_START=true`（默认）时，管理服务就绪后写 `INFO service 自动启动生成服务 | AUTO_START=true`，直接启动上面装配好的运行时，下一行生成服务日志就是 `生成服务启动 | 1/2 | 准备模型目录 | …`：每次进程启动只有一段 `运行时装配`（多服务器的节点除外：惰性实例与认领之后的真实实例各一段，`tools/diag_build.sh` 记为两次服务启动，见[多服务器](#多服务器)）。进程启动后、自动启动前 `.env` 有变化（例如这期间在管理页保存了设置）时，照旧先写 `生成服务停止 | Worker=0`、`生成服务已处于停止状态`，再按新配置重新装配一遍。手动启动、停止后再启动、应用配置与自动重新启动都重新装配，各写一段 `运行时装配`（`tools/diag_build.sh` 把每段记为一次服务启动）。

`.env` 或进程环境变量里取值无效的配置项（写法解析不了，或几项组合起来不成立）按默认值启动，管理进程启动时逐项写一行 WARN（不进控制台丢弃队列）；`PROXY_API_KEY`、`ADMIN_PASSWORD`、`PROXY`、`PROXY_POOL_URL`、`MEDIA_BASE_URL` 不写原值。决定发往 Google 的网络形态、通道、Worker 打开的官网页面与是否自动启动的键（代理相关的 `PROXY`、`PROXY_POOL_*`，以及 `WAA_BACKEND`、`UPSTREAM_CHANNELS`、`TEMPORARY_CHAT`、`AUTO_START`）无效时不会出现这一行：进程以 `AIStudio2API 启动失败` 退出，不会悄悄改成直连、改用 Camoufox 浏览器、打开 Build 通道、打开会自动保存历史的普通对话页或自动启动生成服务。管理页“服务配置”顶部同样列出这些项，保存设置后 `.env` 里本页编辑的值都改为有效值，只剩进程环境变量里的与本页不编辑的 `REQUEST_BODY_LOG`（保存时沿用 `.env` 里的原行，要在 `.env` 里改正）：

```text
WARN  service  配置项取值无效，已按默认值启动 | 键=INIT_TIMEOUT | 原值=abc | 来源=.env | 原因=INIT_TIMEOUT 必须是正数时长，例如 30s 或 5m
WARN  service  配置项取值无效，已按默认值启动 | 键=MAX_ACTIVE_WORKERS | 原值=3 | 来源=.env | 原因=MAX_ACTIVE_WORKERS 必须大于或等于 WARM_WORKER_LIMIT
WARN  service  配置项取值无效，已按默认值启动 | 键=MEDIA_BASE_URL | 原值=<已隐藏> | 来源=环境变量 | 原因=MEDIA_BASE_URL 必须是 http 或 https 地址，…
```

点击“启动服务”后状态进入 `LAUNCHING`。模型目录在装配运行时（`协议运行时就绪` 之前）已经从写盘缓存 `runtime/model-catalogs/` 一次载入（账户池与协议客户端的目录、权益与 Pro/Ultra 的权益头），启动时不再对全部账户全量同步：只把缺失、恢复时不一致与过期（24 小时 ±10%）的账户排进后台队列低速刷新（见[模型目录缓存与后台同步](#模型目录缓存与后台同步)）。缓存非空时不等任何账户；完全没有缓存（首次升级、缓存损坏）时等第一个非空目录，其余账户继续后台同步。之后开始首轮预热并立即进入 `RUNNING`、开始接收请求，首轮预热在后台进行：`生成服务就绪` 一行里的 `Worker=` 通常是 `0/N`，`WAA Worker 就绪 | … | 来源=预热` 在它之后出现。首轮预热出结果之前，不指定账户的请求排队等它的第一个 Worker（等待原因 `等待首个 Worker 预热`，见[排队等待](#排队等待)），不另起冷启动。`LAUNCHING` 期间点击“停止服务”会取消当前阶段并回到 `STOPPED`。管理页侧栏在状态下方显示当前启动或停止步骤与已用时间（按服务端时钟，见 [development.md](development.md) 的启动顺序），运行中首轮预热还没出结果时显示“首轮预热中 · 等首个 Worker：…”。

```text
INFO  service              模型目录缓存载入 | 账户=11872 | 目录=6 | 耗时=84ms | 跳过=权益不符 3、文件缺失 0、版本不符 0、已删除账户 12
INFO  service              生成服务启动 | 1/2 | 准备模型目录 | 缓存=39 | 来自磁盘=11872 | 待同步=41 | 过期=310 | 不一致=3 | 疑似失效=12
INFO  service              生成服务启动 | 2/2 | 后台预热 WAA Worker | 模型=39 | 目标=150
INFO  service              生成服务就绪 | 模型=39 | Worker=0/150 | 耗时=214ms
INFO  account@example.com  WAA Worker 就绪 | 页面模型=gemini-flash-latest | PID=18240 | 耗时=8.172s | 来源=预热 | 起因=空槽位
INFO  service              模型目录后台同步完成 | 同步=41 | 非空=40 | 模型=39 | 待重试账户=1 | 耗时=52.112s | 来自磁盘=11872
```

`准备模型目录` 的 `缓存` 是启动瞬间合并后的真实模型数（第一个键，旧版只有这一个键）；`来自磁盘` 为本代运行时从缓存恢复的账户数，`待同步` 为启用、就绪却没有目录的账户，`过期` 为已到刷新时间的，`不一致` 为恢复了但指纹与运行态不符（或 Build 目录没有恢复）的，`疑似失效`（沿用原字段名）为停放的疑似账户数（重启前判定需要登录、证据只够停放的账户，冷启动与选号排最后，见[需要登录记录与重启](#需要登录记录与重启)；只算启用、此刻不是需要登录的，本次运行内按接口证据等标为需要登录、重启后才停放的与停用的不算）。`模型目录后台同步完成` 在第一轮缺失任务全部有了结果时写：`同步` 为无错误返回的账户数（含空目录），`非空` 为返回非空目录的，`待重试账户` 为仍在退避重试的。

首轮预热这一轮结束时仍没有任何 Worker 就绪才写一行 WARN：所有分区的候选都试过并失败（例如 Camoufox 无法启动、出口不通、账户全部落到登录页或 403），或没有可预热的账户（例如启用账户全部需要登录、而目录缓存还在：服务照常进入 `RUNNING`，`生成服务就绪` 一行与侧栏的 Worker 为 `0/0`，`错误=没有可预热的账户: 没有符合条件的 AI Studio 账户`，请求按没有符合条件的账户返回 503，账户重新登录后自动补齐；原先这种情况按启动失败处理）。只有部分账户失败时预热换下一个候选继续，不写这一行，逐个账户的失败照常写 `WAA Worker 启动失败`、`账号需要登录 | 来源=启动` 等。账户多时系统性故障要试过很多账户才出现这一行（例如上千个账户、`WARM_STARTUP_CONCURRENCY=2`，每个启动都卡到 `INIT_TIMEOUT` 才失败时要几个小时），首轮期间请看管理页侧栏“首轮预热中”的已用时间与逐个 Worker 的启动失败日志。写这一行时服务保持 `RUNNING`，之后由 keepWarm 每 5 秒补齐（失败的账户在预热失败冷却期内不再自动预热）。它不是启动失败：不会关闭已经起来的 Worker，也不会触发 `AUTO_START` 的自动重新启动。`错误` 为各账户的失败原因合成的一行，最多 600 字：

```text
WARN   service  WAA Worker 首轮预热失败 | 耗时=41.307s | 错误=没有可预热的账户: 预热账户 account@example.com: 隔离登录态失效 url=https://accounts.google.com/… | 稍后自动重试
```

取消与失败日志（真正的启动失败只有准备模型目录失败与没有任何模型目录两类，后者在没有目录缓存、等到的目录也为空时出现，按没有可用账户返回；启用账户全部需要登录而目录缓存还在时不是启动失败，见上一段）：

```text
INFO   service  生成服务启动已取消 | 耗时=2.132s
ERROR  service  生成服务启动失败 | 耗时=2.132s | 错误=<ERROR>
```

启动失败、取消或 Stop 会通过 Go `context` 的取消信号停止模型目录后台同步（调度器退出前把缓存写盘），并最多等待 2 秒；超时错误为 `模型目录刷新停止超时`。控制请求等待正在进行的启动或停止操作最多 12 秒，对应 `生成服务启动停止超时`、`生成服务停止超时` 或 `生成服务切换停止超时`；这些错误与 Worker 清理错误进入同一错误链。

停止生成服务会保留管理监听器，并记录 Worker 数和总耗时：

```text
INFO   service  生成服务停止 | Worker=5
INFO   service  生成服务已停止 | 耗时=3.204s
INFO   service  生成服务已处于停止状态
ERROR  service  生成服务停止失败 | 耗时=10.006s | 错误=<JOINED_ERROR>
```

`服务配置已保存` 表示 `.env` 已写入。管理进程配置通过进程重启应用；生成服务配置通过停止、启动生成服务应用。

### Worker 生命周期

每个账户从自己的实时目录选择 WAA 启动模型。`gemini-flash-latest` 在目录中可用且明确支持 `generateContent` 与 `chat` 能力字段时优先，随后按实时目录顺序尝试其余合格模型。日志保留实际页面模型。

WAA Bootstrap（页面初始化）在页面生成 proof 能力和动态请求头后，通过 WebDriver BiDi 终止用于初始化的 `GenerateContent`，模型输出量为零。首个候选完成后结束候选循环。

```text
INFO  account@example.com  WAA Worker 启动 | 1/7 | 初始化页面 | 页面模型=gemini-flash-latest
INFO  account@example.com  WAA Worker 启动 | 2/7 | 准备浏览器配置
INFO  account@example.com  WAA Worker 启动 | 3/7 | 启动 Camoufox
INFO  account@example.com  WAA Worker 启动 | 4/7 | 连接 WebDriver BiDi
INFO  account@example.com  WAA Worker 启动 | 5/7 | 载入 AI Studio
INFO  account@example.com  WAA Worker 启动 | 6/7 | 定位 WAA 服务
INFO  account@example.com  WAA Worker 启动 | 7/7 | 执行 WAA Bootstrap
INFO  account@example.com  WAA Worker 就绪 | 页面模型=gemini-flash-latest | PID=18240 | 耗时=10.842s | 来源=按需 | 起因=替换
```

`WAA Worker 就绪` 末尾的 `来源=` 说明是谁要启动（预热、替补、扩容、按需、补覆盖、重开），其后的 `起因=` 说明新 Worker 的槽位从哪来：`空槽位`（分区有空槽位，含按需替换等待期间空出的）、`替换`（换掉同分区另一个账户的空闲 Worker，被换下的那个写 `WAA Worker 停止 | … | 起因=替换`）、`原槽位`（本账户已占着槽位，旧 Worker 失败或页面模型变了，发布时关掉自己的旧实例）。

Camoufox 冷启动名额已满时，`1/7` 之前先记录一行 `WAA Worker 启动 | 等待冷启动名额 | 类型=按需|预热 | 占用=N/M`：`M` 为该类型可用的名额，按需启动比预热多 1 个保留名额（见 `WARM_STARTUP_CONCURRENCY`）。预热等待名额超过单个预热任务的时限时按槽位已满处理，不记为账户预热失败。

启动失败记录页面模型、耗时和原始错误；页面类失败的错误末尾另带失败那一刻的页面快照 `| 页面=…`（见[失败时的页面快照](#失败时的页面快照)）。

页面停在 AI Studio 首次使用页时启动流程自动完成它，日志与失败文案见[AI Studio 首次使用页](#ai-studio-首次使用页)。

页面被跳到组织停用页（`access.workspace.google.com` 的 ServiceNotAllowed 等，账号所属组织关闭了 AI Studio）时启动立即失败、不再等页面就绪，日志与状态见[组织停用 AI Studio 的账户](#组织停用-ai-studio-的账户)。

只有轮换 Cookie（`SIDCC` 一类）变化时认证文件最多每 30 秒写一次（见 [protocol.md](protocol.md#账户持久状态)），Worker 冷启动前、账号被标为需要登录时（先写出再记认证文件的修改时间：目录缓存的 `ar/am` 只为回退旧版本保留，旧版本据此判断疑似失效，不会被稍后的暂存写盘打乱）、生成服务停止时（之后直接写盘）与进程关闭时（关闭 Worker 之前与之后；之后冻结认证文件写入、再写停服记录，收尾请求的写回不再落盘，见[关闭时的写出顺序](#关闭时的写出顺序)）先写出暂存的值；写盘失败时各写一行 WARN，Worker 照常启动（浏览器读到的是上一次写盘的值）。进程被强杀时没有这几次写盘，每个账号最多丢失 30 秒内的轮换 Cookie：

```text
WARN  account@example.com  暂存的认证 Cookie 写盘失败，Worker 照常启动 | 错误=<原因>
WARN  service              暂存的认证 Cookie 写盘失败 | 错误=<原因>
```

生成成功后只把已验证模型资格的检查时间（CheckedAt）往后推的那次写入同样推迟（见 [protocol.md](protocol.md#账户持久状态)）：并进这个账户下一次运行态写入，最多 30 秒后写出，生成服务停止与进程关闭时全部写出；写盘失败时写一行 WARN：

```text
WARN  service              推迟的模型资格成功时间写盘失败 | 错误=<原因>
```

### 平均调用

`ROUTING_STRATEGY=balanced`（平均调用，见 [README](../README.md#平均调用)）开启时写下面这些行。“今日发送”为本进程在当前太平洋时间额度日里发往上游的生成请求数（每次发送都计）；来源为账户的行写账户 ID（与其他 Worker 日志相同），正文不写其他账号、密码或代理凭据，概况行不列账户。

| 日志 | 级别 | 来源 | 何时写 |
| --- | --- | --- | --- |
| `平均调用概况 \| 额度日=<太平洋日期> \| 普通 可调度=<N> 今日用过=<U> 最少/中位/p90/最多=<a>/<b>/<c>/<d> \| Ultra 可调度=… \| 近 1 小时轮换=<K>` | INFO | `service` | 开启后第一次检查时写一条，之后每 10 分钟一条；`可调度` 不含不可调度的账号（需要验证账号的整户暂停、需要登录等），分区有进行中的轮换（登记还在的，含旧号只等手上请求跑完的）时在该分区后追加 ` 轮换中=<N>`，暂停时追加 ` 暂停=<原因>`；`近 1 小时轮换` 为旧号已关闭的轮换数，两个分区合计 |
| `WAA Worker 平均调用轮换登记 \| 今日发送=<N> \| 接替今日=<M> \| 差=<N-M>（门槛 50） \| 路径=先启后停/空闲直接换 \| 就绪=<时长>` | INFO | 被换下的账户 | 登记一次轮换；`接替今日` 为按替补挑法选出的接替账号的今日发送数 |
| `<Worker 前缀> 替补启动 \| 原因=平均调用轮换 \| …` | INFO | 接替的账户 | 先启后停的接替开始冷启动（与冷却淘汰的替补同一行，见上文） |
| `WAA Worker 平均调用 \| 接替已就绪，不再接新请求，进行中的请求结束后关闭 \| 进行中=<N>` | INFO | 被换下的账户 | 接替就绪，旧号开始排空（不固定账户的请求不再分给它，指定账户与文件绑定的照常）；`进行中` 为这一刻账号上的请求数 |
| `WAA Worker 平均调用 \| 让出的槽位已被请求扩容占用，不再接新请求，进行中的请求结束后关闭 \| 进行中=<N>` | INFO | 被换下的账户 | 接替的号启动前，先启后停让出的槽位被请求现场扩容的号用掉（替补按容量已满没有启动）：照样换下旧号，驻留数不超过峰值。分区排空数已达到排空名额上限（让出的槽位已封顶）时不会先启后停，所以这一行只在真有请求扩容时出现 |
| `WAA Worker 平均调用轮换 \| 今日发送=<N> \| 登记后=<时长> \| Worker=<n>/<m>` | INFO | 被换下的账户 | 旧号关闭（取得独占租约之后，账号上已没有请求）；Ultra 分区为 `Ultra Worker=<n>/<m>`；本号 30 分钟内不再被换下 |
| `WAA Worker 平均调用轮换失败 \| 错误=<原因> \| 30 分钟内不再换下本号` | WARN | 被换下的账户 | 关闭旧号出错（浏览器关不掉等，之后由清理重试处理），放弃这次轮换 |
| `平均调用轮换取消 \| 原因=<原因>` | WARN | 被换下的账户 | 原因为 `已关闭平均调用`（还没开始或接替还没就绪时关掉了开关；接替已就绪、已在排空的照常完成）、`接替的号没有启动起来，下一次换其他备用号`（接替的号自己的原因：浏览器启动失败、它的 WAA runtime 被其他进程占用；旧号从头到尾照常接单，分区不暂停，这个号 5 分钟内不再被挑中、2 小时内排在冷启动候选最后）、`替补没有启动`（没有可挑的号、出口限流拦下、超过一次冷启动的时限 `INIT_TIMEOUT` + 1 分钟 + 30 秒，或分区连续 3 次轮换的接替号都因自己的原因起不来；旧号从头到尾照常接单，分区暂停轮换 5 分钟）、`排空超时，30 分钟内不再换下本号`（旧号恢复接单）、`迟迟没有开始`（登记 2 分钟内没有开始：排空名额一直不够，或要空闲直接换的号一直有请求）、`冷却登记接管`（轮换中途撞到冷却或变得不可调度，转成冷却或不可调度登记，交给原来的淘汰与释放流程；先启后停中的旧号立即改为排空） |
| `平均调用暂停 \| 分区=普通/Ultra \| 原因=<原因>` | INFO | `service` | 分区暂停轮换，原因为 `出口限流中`、`有冷却占位或不可调度的 Worker 等着淘汰`、`替补没有启动，暂停 5 分钟`、`分区内没有可接替的备用号`、`没有多余的排空名额，在跑的号都在忙`（排空名额与排空总数都要给冷却占位留一个，分区排空数已达到排空名额上限时让出的槽位也已封顶，这些时候只能换空闲的号，而合格的号都在忙；默认的 Ultra 分区与峰值小于 8 的普通分区高负载时多半如此）、`备用号能服务的主用或热门模型比在跑的号少`（合格的在跑的号能服务的主用、热门模型都比接替的号多，换下后补位又会挑回它）；`有冷却占位或不可调度的 Worker 等着淘汰` 只在登记马上要处理时出现（空闲即关、马上要排空、排空的替补还在启动）；同一分区同一原因 5 分钟最多一条，分区里没有在跑的 Worker 时不写；状态接口 `balanced.normal.paused_reason`、`balanced.ultra.paused_reason` 为最近一次检查的原因（不暂停时没有） |
| `今日发送数写入失败 \| 错误=<原因>` | WARN | `service` | 写 `runtime/model-catalogs/quota-usage.json` 失败（每 30 秒检查一次、有变化才写，停止生成服务与关闭运行时各再写一次），计数仍在内存里，下一次照常重试 |
| `今日发送数记录读取失败，从 0 开始 \| 文件=<路径> \| 错误=<原因>` | WARN | `service` | 启动时文件损坏；不是今天的文件与格式版本不符的文件静默忽略 |

```text
INFO  service                平均调用概况 | 额度日=2026-11-18 | 普通 可调度=1250 今日用过=812 最少/中位/p90/最多=3/41/80/97 | Ultra 可调度=40 今日用过=31 最少/中位/p90/最多=0/12/30/44 | 近 1 小时轮换=38
INFO  account@example.com    WAA Worker 平均调用轮换登记 | 今日发送=152 | 接替今日=97 | 差=55（门槛 50） | 路径=先启后停 | 就绪=12m3s
INFO  spare@example.com      WAA Worker 替补启动 | 原因=平均调用轮换 | 范围=全局 | Worker=10/10
INFO  account@example.com    WAA Worker 平均调用 | 接替已就绪，不再接新请求，进行中的请求结束后关闭 | 进行中=2
INFO  account@example.com    WAA Worker 平均调用轮换 | 今日发送=154 | 登记后=1m12.408s | Worker=10/10
WARN  account@example.com    平均调用轮换取消 | 原因=排空超时，30 分钟内不再换下本号
INFO  service                平均调用暂停 | 分区=Ultra | 原因=分区内没有可接替的备用号
```

### 补充池

`EXTRA_POOL=true`（补充池，见 [README](../README.md#补充池额外浏览器号池)）时写下面这些行；`EXTRA_POOL=false` 且本进程没有补充池 Worker 时，除保存补充池设置时的“补充池设置已更新并立即生效”外一行都不写，原有各行的文本也与没有补充池时逐字相同。账号一律写账户标签，不写密码、代理凭据与 API Key。

| 日志 | 级别 | 来源 | 何时写 |
| --- | --- | --- | --- |
| `补充池已开启 \| 开启=是 \| 方式=<分担\|补充> \| 默认地址借付费模型=<是\|否> \| 含 Ultra=<是\|否> \| 常驻 Worker=<N> \| 峰值 Worker=<N>` | INFO | `service` | 装配生成服务时 `EXTRA_POOL=true`，只写一次 |
| `补充池设置已更新并立即生效 \| （同上字段）` | INFO | `service` | 保存服务配置时 6 个 `EXTRA_*` 与生效配置不同；`配置已热更新 \| …` 汇总行不带补充池字段、一个字也不改 |
| `补充池成员变化 \| 加入=<n> \| 退出=<n> \| 成员=<n>（Free <n> · Pro <n> · Ultra <n>） \| 补充池 Worker=<n>/<峰值>` | INFO | `service` | 对账（约每 5 秒）与上次相比有进出时，最多每 30 秒一行，间隔内的变化合并到下一行；成员按进入口径（含已有 Worker 的） |
| `WAA Worker 就绪 \| … \| 来源=<预热\|扩容\|重开…> \| 起因=… \| 分区=补充池` | INFO | 账户 | 补充池 Worker 就绪：只在末尾追加 `分区=补充池`，其余字段与主分区相同 |
| `补充池 WAA Worker 预热等待 \| Worker=<n>/<目标> \| 原因=<首轮预热未完成\|出口限流中，冷启动按配额进行\|主预热占满启动名额\|暂无可启动的成员>` | INFO | `service` | 低于目标（常驻数与“仍是成员的补充池 Worker + 冷成员”取小）却发不出启动；去重同 `WAA Worker 预热等待`，与主预热各记各的 |
| `补充池 WAA Worker 预热失败 \| 错误=<…>` | WARN | `service` | 补充池预热的启动失败；去重同上 |
| `补充池 WAA Worker 后台扩容失败 \| 错误=<…>` | WARN | 账户 | 请求触发的后台扩容启动失败（请求照常换号或等待） |
| `补充池 WAA Worker 按需扩容 \| Worker=<n>/<峰值> \| 超出常驻=<是\|否>`、`补充池 WAA Worker 按需替换 \| …`、`补充池 WAA Worker 空闲回收 \| Worker=<n>/<峰值>` | INFO | `service` | 与主分区同一格式，只换前缀 |
| `补充池接手 Worker \| 原分区=<普通分区\|Ultra 分区\|Pro 分区> \| 起因=<冷却淘汰\|冷却轮换\|回收冷却占位\|空闲回收\|替换> \| 补充池 Worker=<n>/<常驻>` | INFO | 账户 | 主分区要关闭成员的空闲 Worker 时原地接手（不关浏览器、PID 不变；按需替换换下的写 `起因=替换`）；原来那一行（如 `WAA Worker 冷却淘汰`、`WAA Worker 空闲回收`）末尾追加 ` \| 去向=补充池接手`，不再有对应的停止行 |
| `补充池 Worker 归还 \| 分区=<普通分区\|Ultra 分区\|Pro 分区> \| 原因=<冷却已结束\|补充池已关闭\|权益不在补充池范围> \| <分区 Worker>=<n>/<峰值>` | INFO | 账户 | 已不是成员、家分区有空位：原地去掉标记（不关浏览器） |
| `WAA Worker 停止 \| PID=… \| 起因=补充池释放`，随后 `补充池 Worker 释放 \| 原因=<家分区已满\|补充池已关闭，家分区已满\|全局冷却\|没有能用的模型> \| 补充池 Worker=<n>/<峰值>` | INFO | 账户 | 已不是成员、家分区没有空位（或全局冷却、没有能用的模型）：空闲时关闭，每轮最多 `max(WARM_STARTUP_CONCURRENCY,1)` 个；关闭补充池导致离开时原因写 `补充池已关闭，家分区已满`，此时补充池的峰值按 0 计；关闭出错时为 WARN `补充池 Worker 释放失败 \| 错误=<…>` |
| `WAA Worker 释放 \| 原因=<…> \| 登记后=<…> \| 补充池 Worker=<n>/<峰值>` | INFO | 账户 | 补充池 Worker 的账号变为不可调度（需要登录、停用等），由现有的不可调度释放关闭；与主分区同一行，只是槽位名写 `补充池 Worker`（没有单独的“补充池 WAA Worker 不可调度释放”行） |
| `补充池 Worker 超过峰值 \| 当前=<N> \| 峰值=<N> \| 空闲 Worker 将逐步回收，可调大 EXTRA_MAX_ACTIVE_WORKERS` | WARN | `service` | 调小峰值后越过峰值时写一次，回落到峰值以内之后才会再写；补充池满到峰值后的按需替换先启后停，新 Worker 启动期间已选为淘汰对象的旧 Worker 不计入，不算越过峰值 |

请求时间线（同时写进 `/trace` 的排查记录）：

| 日志 | 级别 | 何时写 |
| --- | --- | --- |
| `由补充池服务 \| 方式=<分担\|补充> \| 账号所在号池=<普通号池\|Pro 号池\|Ultra 号池>` | INFO | 这次尝试的租约借自补充池；来源为被借的账户 |
| `主号池没有可用账号，改用补充池 \| 原因=<全部冷却\|账号全部忙碌\|额度 429 后只能用已启动的 Worker\|排队 3 秒（最后原因=…）>` | INFO | `overflow` 方式第一次借用时写，每个请求最多一行 |
| `补充池已关闭或账号已不是补充池成员，不在原账号重放，换号` | WARN | 跨号池借来的 Worker 失效、要在原账号重放时账号已不是补充池成员（补充池已关闭、权益已不在范围、冷却已结束、全局冷却、没有能用的模型或整户不可调度）：放弃重放，换号重试 |

排队等待（见[排队等待](#排队等待)）的 `原因` 多出 `补充池 Worker 全部忙碌` 与 `补充池 Worker 正在扩容`（只能由补充池服务、或要借补充池的请求在等补充池；`正在扩容` 也包括别的请求发起、还没就绪的补充池 Worker）；借用生效时快照末尾追加 ` | 补充池空闲=<n> | 补充池忙碌=<n>`，不生效时不追加。

请求日志、活动请求与每次尝试的记录加 `extra`（只在为真时输出）：请求日志与活动请求的 `extra` 表示最后一次尝试的租约借自补充池（由补充池服务），中途借过、最后由主号池服务的请求为假，失败的那次借用尝试在 `attempts` 里带 `extra:true`。号池字段（`pool`）仍按请求入口记录。

```text
INFO  service              补充池设置已更新并立即生效 | 开启=是 | 方式=分担 | 默认地址借付费模型=是 | 含 Ultra=否 | 常驻 Worker=40 | 峰值 Worker=50
INFO  service              补充池成员变化 | 加入=12 | 退出=0 | 成员=357（Free 300 · Pro 57 · Ultra 0） | 补充池 Worker=0/50
INFO  member@example.com   WAA Worker 就绪 | 页面模型=gemini-flash-latest | PID=18240 | 耗时=10.842s | 来源=预热 | 起因=空槽位 | 分区=补充池
INFO  member@example.com   WAA Worker 冷却淘汰 | 范围=gemini-4-argon | 登记后=2m3s | Pro Worker=2/5 | 去向=补充池接手
INFO  member@example.com   补充池接手 Worker | 原分区=Pro 分区 | 起因=冷却淘汰 | 补充池 Worker=13/40
INFO  member@example.com   由补充池服务 | 方式=分担 | 账号所在号池=Pro 号池
INFO  member@example.com   补充池 Worker 归还 | 分区=Pro 分区 | 原因=冷却已结束 | Pro Worker=3/5
INFO  member@example.com   WAA Worker 停止 | PID=18240 | 起因=补充池释放
INFO  member@example.com   补充池 Worker 释放 | 原因=家分区已满 | 补充池 Worker=12/50
WARN  service              补充池 Worker 超过峰值 | 当前=45 | 峰值=40 | 空闲 Worker 将逐步回收，可调大 EXTRA_MAX_ACTIVE_WORKERS
```

### 组织停用 AI Studio 的账户

Google Workspace 账号所属组织（或 Google）关闭了 AI Studio 时，载入 AI Studio 被跳到 `access.workspace.google.com/ServiceNotAllowed`，RPC 返回 `HTTP 403、协议错误码 7: AI Studio app is disabled.`。启动、验证、登录与请求遇到时都进入同一个账户级状态（`org_disabled`，不参与任何调度，见[开发文档](development.md#组织停用-ai-studio-的账户)），不再干等、不再每分钟重试：

| 日志 | 级别 | 含义 |
| --- | --- | --- |
| `WAA Worker 启动失败 \| 页面模型=… \| 耗时=… \| 错误=AI Studio 已被账号所属组织停用 url=access.workspace.google.com/ServiceNotAllowed \| 页面={…}` | ERROR | 导航后页面停在组织停用页（就绪条件立刻成立，不等 120 秒）；地址只留 host+path，快照字段见[失败时的页面快照](#失败时的页面快照)。填写提示词、首次使用页处理途中或订阅网络事件之后被跳过去时同样以这个前缀失败。不算页面状态类，不清浏览器缓存。旧版本在这一页干等到超时，文案为 `AI Studio 输入框未就绪 url=https://access.workspace.google.com/…: context deadline exceeded` |
| `账号所属组织已停用 AI Studio，停止调度 \| 来源=启动\|模型目录\|验证\|登录\|请求\|登录复核 \| 下次复查=<RFC3339> \| 原文=<前 200 字，邮箱已打码>` | WARN | 账户进入组织停用状态（持久行，同一账户只写一行，复查仍是组织停用、其他路径再遇到时不再写）；`下次复查` 为模型目录长间隔复查的时间（24 小时 ±10%）；`登录复核` 为疑似登录失效或需要登录账户的复核请求返回 app is disabled |
| `组织停用账户复查未完成，顺延 \| 错误=<前 200 字，邮箱已打码> \| 下次复查=<RFC3339> \| 连续失败=<n>` | WARN | 到期的长间隔复查遇到其他失败（5xx、断网、代理不通（拨号或代理握手失败除外：照常全局暂停，原因=出口连不通）、空目录、401 等），账户仍是组织停用：复查从 1 分钟起翻倍顺延（±20%，最长 24 小时），401 直接顺延一个完整的复查间隔；顺延后的时间与次数写回 `.org-disabled.json`。同一账户只在第 1、2、4、8… 次写，不写 `模型目录同步失败` |
| `已清除组织停用标记，恢复调度 \| 来源=认证文件更新\|浏览器登录\|重新导入\|新增账户\|启动时发现认证文件已更新\|管理员清除\|验证通过\|复查通过` | INFO | 状态清除，账户立即重新参与调度（持久行）；`验证通过` 为管理验证时浏览器停在 AI Studio 输入框且接口复核通过 |
| `恢复组织停用账户的标记，不参与调度 \| 账户=<n>` | INFO | 启动时按 `.org-disabled.json` 恢复的账户数 |
| `清除已不在账户池中的账户的组织停用记录 \| 账户=<n>` | INFO | 启动时目录已删除的账户的记录 |
| `已清除组织停用账户的状态 \| 账户=<n>` | INFO | 管理页“恢复调度”（`POST /api/accounts/org-disabled/clear`） |
| `WAA Worker 释放 \| 原因=组织已停用 \| …` | INFO | 驻留 Worker 空闲后关闭（见[不可调度驻留 Worker 的释放](#不可调度驻留-worker-的释放)） |
| `新账户自动处理 \| 跳过 \| 原因=AI Studio 已被账号所属组织停用`、`新账户自动处理 \| 验证未通过，账号所属组织已停用 AI Studio，停止调度 \| 原因=…` | INFO/WARN | 新账户自动处理不再验证、启用组织停用的账户；验证时遇到的写后一种 |
| `账户验证完成 \| 已认证=false \| 耗时=… \| 接口复核=跳过\|组织停用 \| 页面=access.workspace.google.com/ServiceNotAllowed \| 原因=AI Studio 已被账号所属组织停用` | INFO | 管理验证遇到组织停用页（或浏览器已登录、接口返回 app is disabled）：未通过，不标需要登录 |

模型目录同步返回 `AI Studio app is disabled` 时不写 `模型目录同步失败`、不按失败退避，只排长间隔复查；状态清除（认证文件更新、管理员“恢复调度”）后目录任务改回常规、立即同步，不等原定的复查时间；生成请求遇到时按已冷却换号（不计连续失败上限、不退避），不写 `账号冷却 | 类型=无权限`，不登记为 403 无权限账户。交互式登录遇到组织停用页时写 `账户登录失败 | 错误=AI Studio 已被账号所属组织停用 url=…`，再用账户已保存的认证文件复核一次接口：同样返回 app is disabled 才进入这个状态（来源=登录）；复核通过、401 或出错时（可见浏览器里登录的可能是别的账号）写 `账户登录 | 登录后停在组织停用页，但已保存的认证文件接口复核没有返回 app is disabled（可能在浏览器里登录了别的账号），账户状态不变 | 接口复核=通过|401|出错|跳过`（WARN），账户状态不变。

#### 服务受限、年龄或资格、Workspace 未开放与出口地区

官网拒绝账号使用 AI Studio 的其他几种情况（按上游 a68acad 移植）走上表同一套机制，日志里的原因按种类写：

| 情况 | 识别 | Worker 启动错误开头 | 进入状态的日志 | 释放原因 |
| --- | --- | --- | --- | --- |
| Google 限制了该账号 | 页面跳到 `accounts.google.com/info/servicerestricted`（先于登录页判断，原先报 `隔离登录态失效`） | `Google 已限制该账号使用 AI Studio url=accounts.google.com/info/servicerestricted` | `Google 已限制该账号使用 AI Studio，停止调度 \| 来源=… \| 下次复查=… \| 原文=…` | `服务受限` |
| 年龄或使用资格 | 页面跳到 `aistudio.google.com/docs/troubleshoot-ai-studio#age-requirements`；RPC `HTTP 403、协议错误码 7: Account not supported.（账号不满足 AI Studio 的年龄或使用资格要求）` | `账号不满足 AI Studio 的年龄或使用资格要求 url=aistudio.google.com/docs/troubleshoot-ai-studio#age-requirements` | `账号不满足 AI Studio 的年龄或使用资格要求，停止调度 \| …` | `年龄或资格不符` |
| Workspace 没有开放 AI Studio | 页面跳到 `aistudio.google.com/docs/workspace`；RPC 403/7 `Early Access Apps disabled.`（含 `Core data access for Early Access Apps disabled.`） | `账号所属 Google Workspace 没有开放 AI Studio url=aistudio.google.com/docs/workspace` | `账号所属 Google Workspace 没有开放 AI Studio，停止调度 \| …` | `Workspace 未开放` |

同一账户再次遇到同一种原因时不再写日志，原因变了（例如先是服务受限、后来接口返回 `Account not supported.`）再写一行；`账户验证完成 \| … \| 原因=` 与 `新账户自动处理 \| 验证未通过，<原因>，停止调度` 同样写具体原因。

AI Studio 不支持当前出口地区（页面跳到 `aistudio.google.com/docs/available-regions`，RPC 403/7 `Region not supported.`）是出口的问题，不标记账号：Worker 启动写 `WAA Worker 启动失败 \| … \| 错误=AI Studio 不支持当前出口地区，为该账户或全局代理换用支持地区的出口 url=aistudio.google.com/docs/available-regions \| 页面={…}`（就绪条件立刻成立、不清浏览器缓存）；管理验证写 `账户验证失败 \| … \| 错误=AI Studio 不支持当前出口地区…`（不标需要登录）；RPC 的错误原文末尾补 `（AI Studio 不支持当前出口地区，为该账户或全局代理换用支持地区的出口）`，生成请求另写一行进度 `AI Studio 不支持当前出口地区（Region not supported），检查该账户或全局代理的出口，不标记账号`（WARN），不写 `账号冷却 \| 类型=无权限`、不登记 403 无权限账户、不计入 403 自动暂停，按一般失败换号。

### Camoufox 退出时的诊断

Camoufox 自行退出时（不是服务关闭它），错误写明退出码与浏览器最近 20 行输出（按上游 c3c9cbc 移植）：

| 时机 | 错误 |
| --- | --- |
| 启动时，报告 BiDi 端点之前 | `WAA Worker 启动失败 \| … \| 错误=Camoufox 在报告 BiDi 端点前退出，退出码 255 \| 最近输出=<行> ⏎ <行> …`（旧版本只有 `exit status 255`） |
| 运行中（BiDi 连接随之断开） | `BiDi 连接已断开: Camoufox 运行中退出，信号 killed \| 最近输出=…`：Worker 状态的失败原因、进行中的命令与随后的启动或请求失败都带这一句。连接一断开 Worker 就报告失败、新命令立即失败（这时原因还是原始的 `BiDi 连接已断开: <连接错误>`）；之后最多等 5 秒（等进程退出与等输出读完合计）确认进程是否退出，退出了就把原因换成上面这句、进行中的命令以它结束。服务自己关闭浏览器时不等、不报 |
| 浏览器登录期间 | 关掉登录窗口（退出码 0）：`登录窗口已关闭，登录没有完成（Camoufox 退出码 0）`；其他退出：`登录浏览器意外退出: BiDi 连接已断开: Camoufox 运行中退出，退出码 … \| 最近输出=…` |

退出码在 Windows 上为十六进制（如 `退出码 0xC0000005`），被信号结束时为 `信号 <名称>`，没有输出时写 `，没有输出`。`最近输出` 只留最近 20 行（stdout 与 stderr 合在一起，每行最多 200 字，以 ` ⏎ ` 分隔，整条仍是一行），写进错误前去掉敏感内容：URL 只留 scheme、host 与路径（账号密码、查询参数与片段去掉，有查询参数时写 `?…`），不带 scheme 的 `user:password@host` 写成 `***@host`，邮箱打码为前两位加 `***@***`，`Authorization`、`Proxy-Authorization`、`Cookie`、`Set-Cookie`（含 JSON 里带引号的键）冒号或等号之后到行尾整段写 `***`，`Bearer` 之后的令牌写 `***`，`password`、`token`、`api_key`、`secret`、`credentials` 等（键名可带前缀，如 `proxy_password`、`refresh_token`、`x-goog-api-key`；含 JSON 的 `"password":"…"` 写法）只留键名（值写 `***`），网页脚本的控制台消息（`JavaScript error: https://…`）不留。浏览器的输出本身不写运行日志：Worker 与登录构造 `Options`、`LoginOptions` 时都不设置 `Log`（与原先相同），只有这些退出错误带出最近 20 行，脱敏只靠上面的规则。

Worker 启动完成、发布之前，服务把浏览器 Cookie 合并写回认证文件，并用浏览器里 `https://aistudio.google.com` 的 localStorage 替换认证文件里这个 origin 的 localStorage（其他 origin 保留；启动期间保存过新登录或续签时不写，认证文件被外部换成另一个登录、扫描还没载入时 Cookie 与 localStorage 都不写；键名与值合计超过 512 KB 时不写，见[协议文档](protocol.md)第 2 节）。写回 localStorage 失败只记一行警告，不影响启动；`错误` 只写原因与大小，不写 localStorage 的值：

```text
WARN  account@example.com  WAA Worker 启动后写回 localStorage 失败 | 错误=浏览器 localStorage 超过写回上限（origin=https://aistudio.google.com，大小=530123 字节，上限=524288 字节）
WARN  account@example.com  WAA Worker 启动后写回 localStorage 失败 | 错误=导出浏览器 localStorage: 页面 origin 不是 AI Studio（https://accounts.google.com）
```

账户浏览器缓存（`camoufox-cache/`）的自愈清理（见[开发文档](development.md#账户浏览器缓存)）写下面几行，`大小` 为清理前的 MB 数。启动失败属于页面状态类（`AI Studio 输入框未就绪`（只算页面停在 `https://aistudio.google.com/` 的）、`填写 bootstrap 提示词失败`、`等待官网 Run 按钮启用`、`提交官网提示词`、`官网 WAA service 未暴露`、`官网 GenerateContent 拦截事件超时`、`官网高层 snapshot 函数定位超时`；首次使用页上的失败不算，见[AI Studio 首次使用页](#ai-studio-首次使用页)）时，紧跟 `WAA Worker 启动失败` 写一行，`原因` 为匹配的错误前缀，同一账户 10 分钟内最多一行；失败的这次启动没有用上账户缓存（缓存锁被同账户另一个 runtime 占着，用的是临时 profile 内的缓存）、清理时缓存锁被另一个 runtime 或没能确认退出的浏览器持有、缓存是 12 小时内新建或清空过的时不清理、不写（部署前留下、没有 `.created` 的旧缓存第一次失败就清）。启动时缓存超过 3 天先清空，`原因=缓存超过 3 天`，写在 `3/7 | 启动 Camoufox` 之前。清理失败写 WARN；过期清理失败后 3 天内不再重试、不再写：校验没通过（例如 `camoufox-cache` 是符号链接，错误里有 `拒绝清理`）时什么都不删、照常使用这份缓存，只删了一部分时这次启动改用临时 profile 内的缓存。连续 20 个清理过缓存的账号下一次启动仍以页面状态类失败时（多半是官网整体改版，或失败原因不在缓存），写一行 `暂停启动失败后的浏览器缓存清理`，之后 1 小时内不再清理；清理过缓存的账号启动成功时连续计数归零：

```text
ERROR  account@example.com  WAA Worker 启动失败 | 页面模型=gemini-flash-latest | 耗时=2m4.512s | 错误=AI Studio 输入框未就绪 url=https://aistudio.google.com/prompts/new_chat?model=gemini-flash-latest: 等待页面条件超时: ...
INFO   account@example.com  清理账号浏览器缓存 | 原因=AI Studio 输入框未就绪 | 大小=58.1MB
INFO   account@example.com  清理账号浏览器缓存 | 原因=缓存超过 3 天 | 大小=61.4MB
WARN   account@example.com  清理账号浏览器缓存失败 | 原因=缓存超过 3 天 | 错误=清空账户浏览器缓存: ...
WARN   service              暂停启动失败后的浏览器缓存清理 | 原因=连续 20 个清理过缓存的账号下一次启动仍失败 | 时长=1h0m0s
```

按需容量事件说明当前热池动作：

| 事件 | 语义 |
| --- | --- |
| `WAA Worker 按需扩容 | Worker=N/M` | 活动 Worker 未达 `MAX_ACTIVE_WORKERS`，新 Worker 成功发布 |
| `WAA Worker 按需替换 | Worker=N/M` | `pending Worker`（正在启动的替代 Worker）成功启动并替换一个空闲 Worker |
| `WAA Worker 空闲回收 | Worker=N/M` | 超出热池目标的 Worker 空闲 5 分钟后关闭；`N` 为关闭之后的数 |
| `WAA Worker 旧实例停止失败` | 旧实例关闭失败，发布中止并开始关闭 pending Worker |
| `WAA Worker 重建 | 模型=... | 重放当前请求` | 当前账户 Worker 已失效，业务请求在新实例重放；下一行 `原因:` 为触发重建的错误 |
| `WAA Worker 后台恢复放弃 | 等待=<DURATION> | ...` | 后台关闭失败的 Worker 时超过排空超时（总时长上限 + 30 秒，总时长上限为 1 小时与 `REQUEST_TIMEOUT` 中较长者；登记关闭时账号上还有 `long-` 自动续写的请求时按续写的绝对总时长上限，即总时长上限的 6 倍，再加到期后体面结束的 30 秒）仍有同账户请求在用，放弃这次关闭、账户恢复接受请求；浏览器已失败的 Worker 由失败 Worker 巡检重新登记，协议 Code 5 的 Worker 在再次失败时重新登记 |
| `WAA Worker 后台恢复出错 | 错误=...` | 后台关闭失败的 Worker 出错（浏览器关不掉时另有 `WAA Worker 停止失败`）；不固定账户的请求已经换号 |
| `常驻 Worker 已失败，后台关闭以便重新预热` | 失败 Worker 巡检登记的后台关闭完成，随后由预热补齐；出错时为 `关闭失败的常驻 Worker 出错 | ...` |
| `WAA Worker 已更新 | 模型=... | 重放当前请求` | 并发路径已经替换 Worker，当前请求使用新实例 |

不固定账户的生成请求没等到失败 Worker 的后台关闭完成就换号时，请求进度写 `WAA Worker 恢复等待 <DURATION> 未完成（同账号仍有进行中的请求），后台继续关闭失败的 Worker，换号重试 | 原因=...`（关闭出错时为 `WAA Worker 恢复时关闭失败的 Worker 出错（<ERROR>），换号重试`，后台放弃时为 `WAA Worker 恢复的后台关闭已放弃，换号重试`），随后照常记录 `账号切换`；换号没有其他可用账户时写 `换号没有可用账号，回到原账号等待 Worker 恢复后重放`，换号次数用完或到连续失败上限时还有没等到关闭就换走的原账户，同样回去等待，写 `换号次数已用完，回到原账号等待 Worker 恢复后重放` 或 `已连续 5 次失败，回到原账号等待 Worker 恢复后重放`。这次失败计入连续失败上限后就到上限的请求不再换号，直接等原账户关闭完成。换号后的选号在排队（其他账户都忙）时原账户关闭完成，写 `换号排队中原账号的 WAA Worker 已关闭完成，原账号重新参与选号`：不再排除原账户，按原来的排队位置重新选号，不固定到原账户（关闭后它没有 Worker，要冷启动并占一个 Worker 槽位），原账户与其他账户哪个先能用就用哪个。回到原账户等待时请求超时或被取消，错误为 `回到原账号等待 <DURATION> 后请求超时（最后原因=WAA Worker 恢复，上次失败=...）: context deadline exceeded`（取消时为 `请求已取消`），对外仍是 504 或取消的官方措辞；经生成服务以首事件前期限结束时，`request.error` 前面另加 `本服务首事件前期限 <DURATION> 到期: `（见[流式等待](#流式等待)）。

按需扩容、按需替换与空闲回收按 Worker 分区计数：上表的 `N/M` 为普通分区的 Worker 数与 `MAX_ACTIVE_WORKERS`；Ultra 分区（Ultra 号池的账户：权益为 Ultra，`PRO_POOL=false`、`ULTRA_INCLUDE_PRO=true` 时也含权益为 Pro 的账户）的同类事件以 `Ultra WAA Worker` 开头，`M` 为 `ULTRA_MAX_ACTIVE_WORKERS`，常驻数为 `ULTRA_WARM_WORKER_LIMIT`；Pro 分区（`PRO_POOL=true` 时权益为 Pro 的账户）的同类事件以 `Pro WAA Worker` 开头，`M` 为 `PRO_MAX_ACTIVE_WORKERS`，常驻数为 `PRO_WARM_WORKER_LIMIT`；补充池（`EXTRA_POOL=true`，见下文[补充池](#补充池)）的同类事件以 `补充池 WAA Worker` 开头，`M` 为 `EXTRA_MAX_ACTIVE_WORKERS`，常驻数为 `EXTRA_WARM_WORKER_LIMIT`。预热暂停原因中的 `Ultra Worker 槽位已满`、`Pro Worker 槽位已满` 表示该分区已满；预热不足按分区判断，Ultra 分区不足时记录 `Ultra WAA Worker 预热等待 | Worker=N/M`（Pro 分区为 `Pro WAA Worker 预热等待`），`N/M` 为该分区驻留的 Worker 数与预热目标；冷却轮换、平均调用轮换与分区相关的日志同样按 `普通`、`Ultra`、`Pro` 写明分区。保存服务配置或启动生成服务后生效的 `ULTRA_EXCLUSIVE` 发生变化时记录 `Ultra 独占设置已更新并立即生效 | 独占=<BOOL>`；`STREAM_DATA_HEARTBEAT` 发生变化时同样记录 `数据型心跳设置已更新并立即生效 | 开启=<BOOL>`（进程级设置，之后开始的流式请求按新设置写心跳）；`OMNI_IGNORE_SYSTEM_PROMPT` 发生变化时记录 `视频模型忽略系统提示设置已更新并立即生效 | 开启=<BOOL>`（进程级设置，之后进入的请求按新设置整理，Omni 请求去掉系统提示时的说明见 [API 请求](#api-请求)）。服务配置热更新的汇总行 `配置已热更新 | ...` 带 `Pro 并入 Ultra=<BOOL>`，为账户池当前生效的 `ULTRA_INCLUDE_PRO`（`PRO_POOL=true` 时为 `false`），之后为 `Pro 独立号池=<BOOL> | Pro 常驻 Worker=<N> | Pro 峰值 Worker=<N>`（`PRO_POOL=false` 时同样写出）；主用模型一段写作 `主用模型=… | Ultra/Pro 主用模型=…`（Ultra 列表同时作用于 `/ultra` 与 `/pro`）；其他模型的排队上限 `OTHER_QUEUE_WAIT` 不进汇总行，与生效配置不同时另写一行 `其他模型排队上限已更新并立即生效 | OTHER_QUEUE_WAIT=<DURATION>`（`0` 时为 `OTHER_QUEUE_WAIT=0（关闭，排队到 REQUEST_TIMEOUT）`；之后开始的请求按新值，进行中的请求沿用开始时的上限）；`策略=<ROUTING_STRATEGY>`（平均调用写成 `策略=balanced（平均调用）`，其余取值原样）之后带 `上游通道=<UPSTREAM_CHANNELS>`（如 `playground,build`），上游通道保存后随这次热更新立即生效，运行中新启用 Build 时另写一行 `已启用 Build 通道，后台补齐 Build 模型目录 | 账户=<N>`（没有 Build 目录的账户由后台目录同步按“不一致”优先级补齐）；`单账户并发=<N>` 之后带 `单账户每分钟上限=<N> 次`，为保存的 `ACCOUNT_RPM_LIMIT`，`0` 时写 `单账户每分钟上限=关闭`；`IP 池` 之前带 `自动续写=<关闭 / 开启（总上限 N）>`，为保存并随这次热更新生效的 `LONG_OUTPUT_ENABLED` 与 `LONG_OUTPUT_MAX_TOKENS`（之后开始的请求立即按新设置）；末尾带 `IP 池=<关闭 / 静态 scheme://host 端口 a-b（n 个）/ 动态 scheme://host>`，为保存并随这次热更新生效的 IP 池设置（只写 `scheme://host` 与端口段，不写地址全文、用户名和密码，见 [IP 池](#ip-池)）；开启固定分配（`PROXY_POOL_FIXED=true`）时静态末尾追加 `，固定分配`、动态末尾追加 `，固定会话`，关闭时不变（见 [固定分配](#固定分配)）。

空闲回收与按需替换只在 `rebalanceMu` 内选中并预留被关闭的 Worker（`tryReserveVictim`），关闭浏览器在锁外进行：关一个浏览器要几秒，原先这期间所有账户的冷启动、扩容、替换与删除都排队等它，日志里表现为一批 `WAA Worker 启动 | 1/7` 在某个 `WAA Worker 已停止` 之后才集中出现。被关闭的 Worker 关完之前照常占着它的槽位（按需替换时新 Worker 的启动占位也一直保留），容量判断不会多放出槽位；预留期间其他淘汰路径（替换、冷却轮换、死槽位回收）不会再选它；空闲回收关闭期间同分区的按需启动不走按需替换（不会为它再关掉另一个空闲 Worker），等回收关完后按空槽写 `按需扩容`。淘汰对象在关闭期间被删除时按已淘汰处理，不写 `WAA Worker 空闲回收失败`，按需替换的请求也不失败。淘汰对象的 `account.json` 或认证文件被外部移走、目录扫描还没把它移出账户池时（它的 Worker 还活着），空闲回收照旧写 `WAA Worker 空闲回收失败 | 错误=淘汰对象的账户文件已不在…` 并结束本轮；按需替换写 `WAA Worker 按需替换跳过淘汰对象 | 错误=…`（来源为该账户）并换下一个淘汰对象，请求不失败，驻留数不超过峰值；等下一个淘汰对象期间分区空出了槽位（跳过的账户被目录扫描移出、其他 Worker 被删除或回收）时直接发布新 Worker、写 `按需扩容`，跳过的账户文件放回后重新参与选号；一直没有空出槽位、也没有别的淘汰对象（例如只删了 `account.json`、目录还在，目录扫描不会移出它）时最多等约 70 秒，随后关掉没发布的新浏览器，后台扩容写 `WAA Worker 后台扩容失败 | 错误=淘汰对象的账户文件已不在…：等了 1m10s 仍没有空出槽位或其他可淘汰的 Worker`。按需替换的 `WAA Worker 停止`、`WAA Worker 已停止` 两行与新 Worker 的 `就绪`、`按需替换` 之间因此可能夹着其他账户的启动日志。

保存服务配置使 `ULTRA_INCLUDE_PRO` 实际切换时（热更新；同一次保存还改了需要重建生成服务的字段时随重建生效，不写这几行），`service` 依次记录下面几行。数值都在切换之后读取当前状态：`并入` 为账户池当前的开关，`Ultra 号池账户` 为当前属于 Ultra 号池的账户数，两个分区的 Worker 数为驻留与正在启动的 Worker 之和，`/` 后为 `ULTRA_MAX_ACTIVE_WORKERS` 与 `MAX_ACTIVE_WORKERS`。已运行的 Worker 不重启，只改按新分区计数：

- INFO `Pro 账户并入 Ultra 号池设置已更新并立即生效 | 并入=<BOOL> | Ultra 号池账户=<N> | Ultra 分区 Worker=<N>/<M> | 普通分区 Worker=<N>/<M>`：开关已在账户池生效，排空中的 Worker 已按新成员改标分区，等待容量的请求已唤醒。
- WARN `<分区> Worker 超过峰值 | 当前=<N> | 峰值=<M> | 空闲 Worker 将逐步回收，可调大对应峰值`：`<分区>` 为 `Ultra 分区` 或 `普通分区`，换分区的 Pro Worker 让该分区驻留与启动中的 Worker 超过峰值。不会主动关闭忙碌的 Worker，超出的空闲 Worker 空闲 5 分钟后回收；开启时通常是 Ultra 分区，可调大 `ULTRA_MAX_ACTIVE_WORKERS`。
- WARN `ULTRA_EXCLUSIVE=true 时 Pro 账户不再服务普通路径；Pro 账户上的文件与视频改从 /ultra 引用`：只在开关开启且 `ULTRA_EXCLUSIVE=true` 时记录（`ULTRA_EXCLUSIVE=false` 时普通路径仍可使用 Pro 账户，不记录）。此后普通路径的公开模型目录不再含只有 Pro、Ultra 账户能服务的模型，绑定在 Pro 账户上的资源从普通路径引用返回 400。

```text
INFO  service  Pro 账户并入 Ultra 号池设置已更新并立即生效 | 并入=true | Ultra 号池账户=42 | Ultra 分区 Worker=7/5 | 普通分区 Worker=6/10
WARN  service  Ultra 分区 Worker 超过峰值 | 当前=7 | 峰值=5 | 空闲 Worker 将逐步回收，可调大对应峰值
WARN  service  ULTRA_EXCLUSIVE=true 时 Pro 账户不再服务普通路径；Pro 账户上的文件与视频改从 /ultra 引用
```

上面三行只在 `PRO_POOL=false` 时出现（`PRO_POOL=true` 时 `ULTRA_INCLUDE_PRO` 不生效，切换它不改变成员、不写这几行），文案与没有 `PRO_POOL` 之前逐字相同。保存服务配置使 `PRO_POOL` 实际切换时（同样是热更新，随重建生效时不写），`service` 依次记录：

- INFO `Pro 独立号池设置已更新并立即生效 | 开启=<BOOL> | Pro 号池账户=<N> | Pro 分区 Worker=<N>/<M> | Ultra 分区 Worker=<N>/<M> | 普通分区 Worker=<N>/<M>`：成员与 `/pro` 的开关已在同一段锁内生效，排空中的 Worker 已按新成员改标分区；`/` 后为三个分区的峰值。
- WARN `<分区> Worker 超过峰值 | …`：与上面相同，开启时通常是 Pro 分区，可调大 `PRO_MAX_ACTIVE_WORKERS`。
- 开启时 WARN `PRO_POOL=true 时 Pro 账户只服务 /pro 前缀，不再服务默认地址与 /ultra；Pro 账户上的文件与视频改从 /pro 引用`；关闭时 WARN `PRO_POOL=false 时 /pro 前缀返回 404；Pro 账户回到普通号池（ULTRA_INCLUDE_PRO=true 时并入 Ultra 号池），Pro 账户上的文件与视频改从对应路径引用`。

此外还有三条只在 `PRO_POOL=true` 时出现的 WARN：

- `ULTRA_INCLUDE_PRO=true 在 PRO_POOL=true 时不生效：Pro 账户只服务 /pro`：两项都开启时，启动时写一次，之后只在两项之一变化的那次保存写，不是每次保存都写。
- `PRO_POOL 默认开启：<N> 个 Pro 账户只服务 /pro 前缀，默认地址与 /ultra 不再使用它们 | Pro 常驻/峰值 Worker=<A>/<B> | 建议 PRO_WARM_WORKER_LIMIT=<a>、PRO_MAX_ACTIVE_WORKERS=<b>（Pro 可用账户 <p>，普通可用账户 <q>），普通分区可相应减为 WARM_WORKER_LIMIT=<c>、MAX_ACTIVE_WORKERS=<d> | 要保持升级前的行为请设置 PRO_POOL=false，写明 PRO_POOL 后不再提示`：`.env` 与进程环境变量都没有写 `PRO_POOL`、又有 Pro 号池账户时，服务启动后第一次后台检查（`keepWarm`）写一次，之后只在提示里的 Worker 设置或来源分区变化时再写（可用账户数的波动不重复写）；提示消失后再出现时重新写。保存的 `ULTRA_INCLUDE_PRO` 为 `true` 时（升级前 Pro 账户在 Ultra 分区）括号内改为 `ULTRA_INCLUDE_PRO=true，升级前 Pro 账户在 Ultra 分区；Pro 可用账户 <p>，Ultra 可用账户 <u>），Ultra 分区可相应减为 ULTRA_WARM_WORKER_LIMIT=<c>、ULTRA_MAX_ACTIVE_WORKERS=<d>`，建议值按 Pro 占 Pro 与 Ultra 可用账户之和的比例分 `ULTRA_*`，普通分区不变（算法见 README“Pro 独立号池”的升级提醒）。同样的内容在 `/api/status` 的 `pro_pool_notice` 与管理页侧栏。
- `PRO_POOL=true 时 Pro 号池能服务只限 Ultra 的模型 | 模型=<MODEL> | 它不在 ULTRA_ONLY_MODELS 里，Pro 账户的目录也没有标注不能用，/pro 会选 Pro 账户服务它并失败；Pro 不能用这类模型只靠 ULTRA_ONLY_MODELS，请把它加回去`：默认只限 Ultra 的模型（`gemini-4-carbon`）或某个目录明确标注只有 Ultra 能用的模型被移出 `ULTRA_ONLY_MODELS`、Pro 号池又有账户能服务它时，每个模型写一次（消失后再出现时重新写）。

```text
INFO  service  Pro 独立号池设置已更新并立即生效 | 开启=true | Pro 号池账户=38 | Pro 分区 Worker=6/5 | Ultra 分区 Worker=2/5 | 普通分区 Worker=4/10
WARN  service  Pro 分区 Worker 超过峰值 | 当前=6 | 峰值=5 | 空闲 Worker 将逐步回收，可调大对应峰值
WARN  service  PRO_POOL=true 时 Pro 账户只服务 /pro 前缀，不再服务默认地址与 /ultra；Pro 账户上的文件与视频改从 /pro 引用
```

单个 Worker 停止事件：

```text
INFO   account@example.com  WAA Worker 停止 | PID=18240 | 起因=空闲回收
INFO   account@example.com  WAA Worker 已停止 | PID=18240 | 耗时=3.014s | 起因=空闲回收
ERROR  account@example.com  WAA Worker 停止失败 | PID=18240 | 耗时=10.002s | 起因=空闲回收 | 错误=<JOINED_ERROR>
```

`起因=` 说明 Worker 是被谁关掉的（参照上游 Mag1cFall/AIStudio2API c77dd89，追加在原有键之后，`停止失败` 写在 `错误=` 之前，按标题与键取值的诊断脚本不受影响）：`空闲回收`（超出常驻数、空闲超时）、`替换`（按需启动换掉这个空闲 Worker）、`冷却淘汰`（长时间冷却的死槽位）、`不可调度释放`（需要登录、组织停用、需要验证账号等，原因见同时写的 `WAA Worker 释放 | 原因=…`）、`回收冷却占位`（请求现场回收死槽位）、`平均调用轮换`、`冷却清扫`（关闭全局冷却的空闲 Worker）、`冷却轮换`（换下热门模型长时间冷却的 Worker）、`失败恢复`（Worker 失败、被替换或 WAA 运行态失败后的后台关闭）、`服务停止`（生成服务停止、重启或启动失败时关闭全部 Worker）、`停用`、`删除`、`登录`、`重新导入`、`认证文件更新`、`认证续签`（请求遇到登录失效、续签 Cookie 后重置协议运行时，见“账户事件”）、`账户移出`（账户目录已不在）。旧版本不写这个键。

关闭上界由三个连续阶段构成：

| 阶段 | 上界 | 错误语义 |
| --- | ---: | --- |
| BiDi `session.end` | 3 秒 | 超时后关闭 BiDi 连接并继续关闭进程 |
| 进程终止与 `command.Wait` | 5 秒 | Windows 依次执行 `taskkill /T /F` 与 `Process.Kill`，失败原因保留 |
| 浏览器 profile 目录删除重试 | 2 秒 | 每 100ms 重试，最终返回最后一次 `RemoveAll` 错误 |

`Worker.Close` 的正常总体上界约为 10 秒，另加调度开销。关闭失败时 Worker、进程句柄、`runtime lease`（Worker 占用的账户租约）、热池记录和 generation（Worker 版本号）保持可重试；再次 Stop 会重跑关闭链。热替换中旧实例与 pending Worker 都关闭失败时，两份实例都占用容量槽。

### 官网停用 Build 通道的生成

官网关闭了经 Build 应用代理的生成时，Build 代理调用（`ProxyStreamedCall`、需要订阅权益的模型走的 `ProxyUnaryCall`）返回 `HTTP 400、协议错误码 3: PROXY_GENERATION_DISABLED: streamGenerateContent is not supported`（或 `… generateContent is not supported`），可能是错误响应，也可能是流尾状态。只认 Build 代理调用、文案以 `PROXY_GENERATION_DISABLED` 开头（区分大小写，其后为冒号、空白或结束；先去掉 `[original: …]`、`generic::…:`、`beyond::…:` 与 `(qos=…)` 等上游内部标记，与对外返回上游文案时的清洗相同）的错误（`errors.Is(err, aistudio.ErrBuildGenerationDisabled)`），与普通 400（包括回显了客户端同名字段的参数错误）、额度 429、403 和组织停用分开。生成请求遇到时立即改走 Playground，账号随即暂停 Build，10 分钟内 3 个不同账号遇到即全局暂停（规则见[开发文档](development.md)与 README“官网停用 Build 通道的生成”）。运行日志只在状态变化时写，同一状态不重复写；这些行走独立队列，控制台队列满时也不丢：

| 日志 | 级别 | 含义 |
| --- | --- | --- |
| `官网停用了 Build 通道的生成（PROXY_GENERATION_DISABLED），暂停 Build，生成改走 Playground \| 下次试探=<RFC3339> \| 范围=该账号` | WARN | 写在账号名下：该账号第一次遇到，之后不经 Build 接生成请求（Playground 照常）。`下次试探` 为到期时间（30 分钟加最多 3 分钟随机），到期后它在 Build 上的下一次真实请求就是试探；试探仍遇到时顺延，不再写这一行。到期后又过 30 分钟仍没有它的 Build 结果（账号被停用、需要登录，或之后都没再经 Build）、或账号被删除、目录被移走时不再记着它（不写日志），之后再遇到按第一次写 |
| `官网停用了 Build 通道的生成（PROXY_GENERATION_DISABLED），暂停 Build，生成改走 Playground \| 下次试探=<RFC3339> \| 范围=全部账号 \| 触发=10 分钟内 <N> 个账号` | WARN | 写在 `service` 名下：进入全局暂停，所有账号都不再走 Build（选号里 Build 视为未启用）。触发全局暂停的那个账号不再另写按账号的一行；之后每到 `下次试探` 放行一个真实请求走 Build，试探失败只顺延（不写日志），请求照常换到 Playground |
| `Build 通道的生成已恢复，解除暂停 \| 范围=全部账号\|该账号 \| 试探账号=<账号> \| 暂停时长=<DURATION> \| 解除账号=<N>` | INFO | 试探成功（全局暂停中的试探，或暂停过的账号在 Build 上成功）：解除全局与全部账号的暂停 |

请求时间线（请求进度）另有这些行，不进运行日志、也不再逐个请求写 `账号切换`：

| 进度 | 级别 | 含义 |
| --- | --- | --- |
| `Build 通道的生成被官网停用（PROXY_GENERATION_DISABLED），改走 Playground 重试 \| 同账号=是`、`… \| 同账号=否 \| 该账号的 Playground 现在不可用（冷却中或接不了该模型），账号仍留在候选里、不占换号次数` 或 `… \| 同账号=否 \| 本请求刚在该账号的 Playground 上遇到额度 429，冷却剩余 <DURATION>，与只启用 Playground 时一样不在同账号上等它恢复，换其他账号（不占换号次数，没有时按额度不足返回 429）` | INFO | 当次请求改走 Playground，该账号的 Build 随即暂停。`是`：同账号的 Playground 现在可用，下一次在它上面重试。`否 \| 该账号的 Playground 现在不可用`：同账号的 Playground 暂时不可用（冷却中，或它的 Playground 接不了该模型），下一次按原规则选号（其他账号的 Playground，或剩下还没暂停的 Build）；账号仍放回候选：冷却中时算进全部冷却（冷却不到 1 分钟时照常排队等它恢复），号池里再没有能用的账号时按全部冷却或额度不足返回 429（带 `Retry-After`，交给 `MODEL_FALLBACKS`），不按 Build 不可用的 503 结束；接不了该模型时选号不会再选它。`否 \| 本请求刚在该账号的 Playground 上遇到额度 429`：本请求刚在这个账号的 Playground 上遇到冷却不到 1 分钟的额度 429（多半随后同账号换通道到 Build 被拒），与只启用 Playground 时一样不在同账号上等它恢复再试（限流类失败后同账号马上再试多半还是失败），账号留在排除名单里，换其他账号，没有时（号池里只剩需要重新登录、已停用等暂时不可调度的账号时同样如此）按额度不足（`没有其他可换的账号`）返回 429，`Retry-After` 取 5 秒与这次的冷却中较早者（不早于 1 秒），交给 `MODEL_FALLBACKS`；每日限额等更长的冷却照 `该账号的 Playground 现在不可用` 处理。三种都不占换号次数；之后的尝试每个账号先 Playground。不计连续失败上限、不退避、不冷却。Build 被拒只是换通道：之前那次额度 429 之后的处理与只启用 Playground 时相同，限流类失败后下一次选号同样只用已启动的 Worker（只剩要冷启动的备用账号时按 `额度 429 后没有已启动的 Worker` 返回 429、只发起后台扩容），第 2 次起的限流类换号前同样短暂等待 |
| `Build 通道的生成被官网停用（PROXY_GENERATION_DISABLED），指定账户的 Playground 本请求刚遇到额度 429，冷却剩余 <DURATION>，与只启用 Playground 时一样不等它恢复，按那次额度 429 结束` | WARN | 指定账户的请求（只能用这个账户）在它的 Playground 上遇到冷却不到 1 分钟的额度 429，同账号改走 Build 又被拒：按那次 429 结束，不等冷却恢复后在同一账户上再试（Ultra 主用模型另写一行额度不足的结束行）。冷却更长时按全部冷却（429）结束 |
| `Build 通道的生成被官网停用（PROXY_GENERATION_DISABLED），输入超过 Playground 上限，换账号的 Build 再试` | WARN | 输入超过 Playground 上限、只能走 Build 的请求还没有全局暂停：换另一个账号的 Build 再试（只取现在就能取得的账号） |
| `输入超过 Playground 上限，官网已停用 Build 通道的生成（PROXY_GENERATION_DISABLED），无法改走 Build，按 400 返回` | WARN | 没有能处理更长输入的通道（全局暂停中且没到试探时间，或改走 Build 时刚遇到），按 400 返回并写明上限；号池里有更高权益的账号时先照常改用它们再试一次 |
| `Build 生成暂停中，这次请求作为试探改走 Build` | INFO | 这次请求被放行作为全局暂停中的试探（只取已启动 Worker、现在就能用的 Build 账号，不在请求路径上冷启动；取不到就按原条件选号、一分钟后再放行。连续 3 次取不到时号池多半持续饱和，之后的试探排队等 Build 账号，最多 5 秒，带排队上限的请求（主用模型，以及 `OTHER_QUEUE_WAIT` 开启时的其他模型）不超过排队上限剩余的一半，等不到同样按原条件选号；所以负载一直很高时官网恢复后也只多几分钟就解除，而不是等负载降下来）。只放行 Build 能调用其模型的生成请求，优先不固定账号、不限定通道的（含输入超过 Playground 上限、改走 Build 的再试）；降级判定与流式优先 Playground 的请求在试探到期超过 5 分钟后才放行 |
| `官网停用了 Build 通道的生成，没有其他通道能接这个请求 \| 原因=…` | WARN | 本请求在 Build 上被拒之后，换号结束时最后的错误仍是 PROXY_GENERATION_DISABLED：按 Build 不可用的说明返回（只能经 Build 调用的模型与 Playground 接不了的请求 503，输入超过 Playground 上限 400），不把原文交给客户端。Playground 接不了指没有启用 Playground、这次请求能用的账户（这个号池里的、指定的账户）的 Playground 都接不了该模型，或最后在 Build 上被拒的账户自己的 Playground 接不了该模型，而其余能经 Playground 接的账户本请求都已因冷却以外的原因（上游 5xx、超时等）试过；只是冷却或额度用完时（包括被拒账户的 Playground 只是在冷却）不写这一行，按 429 结束（见上文 `同账号=否`）。Build 在请求之前已暂停时选号直接返回 503、不发上游请求，也不写这一行（见下文）。`bash tools/diag_busy.sh` 把这两种 503 分别归为 `503 Build 被官网停用、Playground 接不了` 与 `503 Build 被官网停用、模型只能经 Build`，不算 `503 号池不可用` |

只能经 Build 调用的模型（号池里没有账户能经 Playground 调用，如 `gemini-4-argon`）在全局暂停中不发上游请求，选号直接返回 503（`request.error` 为 `模型 <模型> 只能经 Build 通道调用，官网停用了 Build 通道的生成（PROXY_GENERATION_DISABLED），暂时无法处理`）；Playground 接不了的请求（没有启用 Playground，或这次请求能用的账户的 Playground 都接不了该模型）在 Build 已暂停、选号没有候选时同样不发上游请求，选号直接返回 503（`request.error` 为 `官网停用了 Build 通道的生成（PROXY_GENERATION_DISABLED），Playground 通道接不了模型 <模型> 的这个请求（没有启用或没有可用账号）`），这两种都不写上表的 `没有其他通道能接这个请求`。Playground 能调用的模型在 Playground 账号冷却或额度用完（包括本请求里刚返回额度 429、随后在同账号的 Build 上被拒，以及服务刚重启、按账号暂停刚到期时在 Build 上被拒）时，照常按全部冷却或额度不足（429，带 `Retry-After`）结束，`request.error` 为 `模型 <模型> 的可用账户均在冷却，最早恢复时间 …` 或额度不足的说明，额度类结束照常交给 `MODEL_FALLBACKS`；被换号排除（上游 5xx、超时等）的照原来的错误结束，或按上表的 503 结束。暂停期间 Worker 的死槽位判定、冷却淘汰登记、预热轮换与账户的冷却状态同样把暂停的 Build 当作不可用：Playground 额度用完的账号按 `WAA Worker 补登记淘汰` 等原有日志淘汰、轮换，账户显示冷却（只启用 Build 时不这样算）。暂停状态只在进程内，服务重启（含重建生成服务）后从头判定。当前状态见 `GET /api/status` 的 `build_channel`（`paused`、只在全局暂停时输出的 `since` 与 `next_probe`、`probing`、`paused_accounts`、按账号暂停已到期而等待试探的 `awaiting_probe`；全局暂停时所有账号都不走 Build、各账号也不单独试探，`paused_accounts` 为遇到过的账号数，`awaiting_probe` 为 0），`bash tools/diag_start.sh` 状态段写一行 `Build 通道：…`（正常、按账号暂停、等待试探，或全局暂停及遇到过的账号数）。

### AI Studio 首次使用页

页面停在 AI Studio 首次使用页（`aistudio.google.com/onboarding`，新的服务条款与年满 18 岁确认，老账号常见；服务端直接落到，或输入框出现后 1～2 秒被页面路由过去）时，启动流程自动完成它：只勾必选项（标签带 `*`、标为必选的服务条款与年满 18 岁等），邮件订阅、调研邀请、通知等可选项不碰，再点继续按钮。首次使用页是多步向导：服务条款那一步之后是用途调查（“What brings you to Google AI Studio?”，继续按钮在选一个用途前禁用），之后可能还有介绍卡片与结尾页；不涉及同意的步骤（用途调查：当前一步里有 `ms-intent-selection` 或其中的用途选项，没有必选项、服务条款或年龄勾选框、其他类型的勾选框，也没有服务条款组件；用途选项只算 `ms-intent-selection` 里、标签取自按钮自己的 `button[role=checkbox]`，同样写法的勾选框不在 `ms-intent-selection` 里或标签认不出时按涉及同意处理）在继续按钮不存在或持续 2 秒仍禁用时点当前一步的“跳过”（Skip、跳过、スキップ 等；轮播与卡片预览里的不点），不替账号选用途；服务条款与年龄那一步绝不跳过（条款内容还没渲染出来、只有页脚时也不跳过），介绍卡片与结尾页点继续类按钮。走完各步、离开首次使用页后重新导航对话页、从 `5/7` 重做到填好提示词（流程与上限见[开发文档](development.md#ai-studio-首次使用页)）。完成后写一行 INFO，之后照常写启动步骤；`勾选` 为勾选次数，括号里为各次勾选的标签（已打码，保留开头 20 字与结尾 9 字，以 `；` 分隔；按放宽规则补勾的、没有必选标记但标签含服务条款或年龄关键词的项带 `[补]`，见[开发文档](development.md#ai-studio-首次使用页)的“放宽”），`按钮` 为最后点击的继续按钮文字（已打码，前 40 字，没有点击时写 `-`），`已做` 为按顺序做过的每一步（`勾选:<标签>`、`点击:<继续按钮>`、`跳过:<跳过按钮>`，以 `；` 分隔，按钮文字去掉图标、打码、前 20 字；超过 12 步时保留开头 4 步与结尾 7 步，中间写 `…（省略 N 步）`），`耗时` 为从开始处理到离开首次使用页（不含离开之后为让官网发完保存请求再等的 2 秒）。同时把完成之后页面的 localStorage 写回认证文件（规则同启动完成后的写回；这次启动之后仍失败也写），写回失败只记一行警告 `完成 AI Studio 首次使用页后写回 localStorage 失败 | 错误=…`。账户验证（新账户自动验证、管理页验证）与登录、添加账户时遇到首次使用页同样自动完成，写同样的一行，前面带操作名；这两种情形不另写回 localStorage：登录导出的认证状态本身带着完成之后的值，验证不写回，之后 Worker 启动成功时照常写回：

```text
INFO   account@example.com  WAA Worker 启动 | 5/7 | 载入 AI Studio
INFO   account@example.com  完成 AI Studio 首次使用页 | 勾选=1（* 我已年满 18 周岁） | 按钮=开始使用 | 已做=勾选:* 我已年满 18 周岁；点击:继续；跳过:跳过；点击:开始使用 | 耗时=12.214s
INFO   account@example.com  WAA Worker 启动 | 5/7 | 载入 AI Studio
INFO   account@example.com  WAA Worker 启动 | 6/7 | 定位 WAA 服务
INFO   account@example.com  账户验证 | 完成 AI Studio 首次使用页 | 勾选=2（* 私は 18 歳以上です；[补]Google 利用規約に同意します） | 按钮=続行 | 已做=勾选:* 私は 18 歳以上です；点击:続行；勾选:[补]Google 利用規約に同意します；点击:続行；跳过:スキップ | 耗时=9.871s
ERROR  account@example.com  WAA Worker 启动失败 | 页面模型=gemini-flash-latest | 耗时=58.1s | 错误=AI Studio 首次使用页未能完成: 找不到可点的继续按钮 | 已做=- | 页面={"url":"aistudio.google.com/onboarding","title":"Welcome to AI Studio ¦ Google AI Studio",…} | 结构={"scope":"ms-onboarding","cur":["ms-tos-disclaimer"],"parts":["ms-tos-disclaimer"],"bodyBoxes":1,"allBoxes":1,"boxes":[{"req":true,"on":true,"by":"star","t":true,"kind":"input/mat-checkbox","label":"* 私は 18 歳以上です"}],"buttons":[{"text":"close_small","on":true,"skip":"neg"}],"links":["続行"],"outside":[{"text":"Get API key","on":true}]} | 端口=10001
ERROR  account@example.com  WAA Worker 启动失败 | 页面模型=gemini-flash-latest | 耗时=96.3s | 错误=AI Studio 首次使用页未能完成: 等待超时（继续按钮未启用） | 已做=勾选:* I am 18 years or older；点击:Continue；跳过:Skip | 页面={"url":"aistudio.google.com/onboarding",…} | 结构={"scope":"ms-onboarding","cur":["ms-model-intro"],"parts":["ms-model-intro","ms-stacked-cards-preview"],…} | 端口=10003
ERROR  account@example.com  WAA Worker 启动失败 | 页面模型=gemini-flash-latest | 耗时=31.7s | 错误=等待官网 Run 按钮启用: 等待页面条件超时: …；已完成首次使用页 | 页面={"url":"aistudio.google.com/onboarding",…} | 端口=10002
ERROR  account@example.com  账户验证失败 | 耗时=1m2.4s | 错误=AI Studio 首次使用页未能完成: 已自动完成 2 次仍回到首次使用页 | 页面={…} | 结构={…}
```

没能完成时启动失败（以及新账户验证、管理页验证的 `账户验证失败`）的错误以 `AI Studio 首次使用页未能完成: <原因>` 开头，原因之后接 ` | 已做=…`（这次按顺序做过的每一步，格式同完成日志；什么都没做时为 `-`，可据此看出服务条款那一步这次是否完成过：有 `勾选:` 与 `点击:` 就是做过；`已自动完成 2 次仍回到首次使用页` 没有这一段），再依次接页面快照与结构摘要 ` | 结构={…}`；这类失败与浏览器缓存无关，不触发缓存自愈清理。原因：

| 原因 | 含义 |
| --- | --- |
| `找不到可点的继续按钮` | 首次使用页已渲染、整页载入完成后，持续 10 秒找不到可点的继续按钮（作用域里当前一步只有关闭、返回、链接、订阅类按钮、卡片与轮播，或按钮都被排除；不到整页上找，Cookie 横幅不点；不涉及同意的用途调查一步里有跳过按钮时 2 秒后先点跳过），结构摘要列出看到的按钮与链接 |
| `等待超时（<最后的状态>）` | 75 秒内没有走完各步、离开首次使用页；括号里为最后一步的状态：`继续按钮未启用`（必选项都勾上了按钮仍禁用，已按服务条款与年龄关键词补勾过；结构摘要里看各勾选框的 `req`、`t`、`o` 与 `controls`，判断是没认出必选项、被邮件通知类关键词排除，还是被其他表单控件挡住；不涉及同意的一步里是没有找到跳过按钮，看 `buttons` 里的文字、`skip` 与 `off`；`cur` 不含 `ms-intent-selection`、`boxes` 里也没有 `intent` 的用途选项时不点跳过，`boxes` 里有不带 `intent` 的勾选框时这一步按涉及同意处理）、`必选项不可勾选`（必选项是禁用的）、`首次使用页尚未渲染`（只有页面外壳，或整页一直没有载入完成）、`页面正在载入`、`等待上一次点击生效`、`点击继续后仍停在首次使用页`、`跳过后仍停在首次使用页`、`勾选后页面没有变化`、`页面正在跳转` |
| `点击继续 8 次后仍停在首次使用页` | 每次完成最多点 8 次继续（多步向导每一步各一次），两次点击（继续或跳过）之间至少隔 3 秒；第 8 次点击 3 秒后再读一次页面，仍在首次使用页才失败 |
| `跳过 4 次后仍停在首次使用页` | 不涉及同意的步骤里每次完成最多点 4 次跳过（单独计数，不占点击继续的名额），跳过之后仍要跳过时失败 |
| `勾选 12 次后仍有必选项未勾上` | 勾了仍显示未勾选（页面没有收到 change），不无限重试 |
| `已自动完成 2 次仍回到首次使用页` | 每次启动（每次验证、登录）最多自动完成 2 次，完成后重新导航仍落到首次使用页时失败，防止来回跳转 |
| `页面脚本失败: …`、`页面脚本返回值无效` | 一步式页面脚本抛错或返回值无法解析 |
| `context deadline exceeded（<最后的状态>）` | 初始化超时（`INIT_TIMEOUT`）或验证超时先于 75 秒总时限到了（进入首次使用页时启动已用掉较多时间）；括号里为最后一步的状态，同 `等待超时（…）` |

结构摘要为单行 JSON，不超过 900 字符：`scope` 为查找范围（可见的 `ms-onboarding` 与 `ms-tos-disclaimer` 里含勾选框的那个，都不含时 `ms-onboarding` 优先，都没有时 `body`）；`cur` 为当前一步所在的 `ms-` 组件（当前一步的勾选框、挑出的继续按钮与要报告的跳过按钮各自往上最近的 `ms-` 组件，都没有时取当前一步第一个按钮或链接的；再接当前一步第一个在 `ms-` 组件里的可见标题（`h1`、`h2`、`h3`、`[role=heading]`）所在的组件；最多 4 个；停在多步向导的哪一步以它为准：含 `ms-tos-disclaimer` 为服务条款、含 `ms-intent-selection` 为用途调查；线上用途调查一步的跳过与继续在 `ms-horizontal-stepper` 里，介绍卡片、结尾页的继续也在共用页脚里时靠标题带出 `ms-stacked-cards-preview`、`ms-outro` 等）；`parts` 为范围里可见、不在 `aria-hidden`/`inert` 容器里也不整个在视口外的 `ms-` 组件（最多 6 个；可能包括同时渲染的其他各步与常驻的卡片预览，线上停在用途调查时 `ms-stacked-cards-preview`、`ms-outro` 也在里面，不代表停在了介绍卡片或结尾页）；`bodyBoxes` 为整页可见勾选框数（比 `boxes` 多时有勾选框在范围之外）；`allBoxes` 为整页全部勾选框数（含不可见的，比 `bodyBoxes` 多时有勾选框没被当作可见）；`boxes` 为勾选框（最多 6 个）：`req` 是否判定为必选、`on` 是否已勾、`dis` 不可勾、`by` 必选依据（`required` 属性、`aria` 为 aria-required、`star` 为标签带 `*` 或“必須”字样、`marker` 为含必填标记元素、`ctx` 为容器文字带 `*`）、`t` 标签含服务条款或年龄关键词（放宽时会补勾）、`o` 标签含邮件、订阅、调研、通知类关键词（不按文字判定为必选、不补勾）、`hid` 勾选框自己不可见（原生 input 被隐藏，靠所在组件或 label 算可见）、`intent` 用途调查选项（`ms-intent-selection` 里、标签取自按钮自己的 `button[role=checkbox]`；其余勾选框标签认不出也按涉及同意处理，这一步不点跳过）、`kind` 类别（`input` 或 `role` 加所在组件的标签名，如 `input/mat-checkbox`、`role/div`）、`label` 标签开头 40 字与结尾 15 字（中间以 `…` 省略，结尾的 `*` 不丢）；`buttons` 为看到的按钮（最多 8 个，先列当前一步的、再列其余各步的；本身就是勾选框的 `button[role=checkbox]`（用途选项）已在 `boxes` 里，不再列）：`text` 文字前 40 字（图标按钮取 aria-label）、`on` 是否启用、`off` 不在当前一步（在 `aria-hidden`、`inert` 容器里，或整个在视口左右之外）、`skip` 为不点的原因（`link` 链接、`area` 勾选框、开关与标签里或页头导航与全局横幅里的、`cookie` Cookie 同意横幅里的、`popup` 菜单与展开类、`card` 轮播与卡片预览里的卡片与“前往第 N 张幻灯片”类按钮（只有文字整句是继续类短语的 `button`，如“继续”“Next”“开始使用”，照常参与；卡片文字带 Try、开始等词也不算）、`neg` 关闭返回取消拒绝跳过与切换账号类（含没有 aria-label 的图标按钮 `close_small`、`arrow_back`、`chevron_left` 等，以及“跳到主要内容”这类无障碍跳转；跳过按钮只在不涉及同意、有用途调查选项的一步里另按跳过规则点）、`opt` 订阅邮件调研通知与注册类、`icon` 认不出是什么的按钮（没有 aria-label、title，文字为空或只有图标））；`links` 为范围内可见链接的文字（最多 3 个，继续是链接样式时在这里）；`controls` 为范围内勾选框以外的可见表单控件（`n` 数量，`kinds` 类别，如 `input:date`、`mat-select`、`role:radio`）；`outside` 为范围之外可见的按钮（最多 3 个，格式同 `buttons`）。文字里的邮箱打码为前两位加 `***@***`，`|` 换成 `¦`；超长时先缩短标签（仍保留开头与结尾）与范围外的按钮、再减少链接、`parts`（保留前 3 个）与条目（按钮保留 4 个时当前一步的优先，其中可以点的与 `neg` 优先，继续与跳过不被用途选项、卡片与轮播挤掉），`scope`、`cur`、勾选框数、`controls` 的计数与各条目的标记一直保留。

订阅网络事件、安装拦截之后（等 Run 按钮、提交、等 WAA service、等被拦截的请求、读取与移除请求捕获）的页面类失败发生时页面停在首次使用页（Run 按钮出现后才被路由过去），这次启动不重做（会重复订阅与拦截）：先采页面快照，就地完成首次使用页并写回完成之后的 localStorage（首次使用状态记在服务端时账号下次启动就能过，记在 localStorage 里时靠这次写回；写回没成功时会写上面那条警告），照常以原错误失败，原错误前缀不变，末尾补 `；已完成首次使用页`（勾选或点击过）；识别之后页面随即自己离开了首次使用页、什么都没点时补 `；首次使用页已自行离开`（不写 INFO）；没能完成时补 `；首次使用页未能完成: <原因> | 已做=…` 并在快照之后接结构摘要。就地完成同样写上面那行 `完成 AI Studio 首次使用页` INFO。这类失败同样不触发缓存自愈清理。运行中 Worker 准备 proof 时不处理首次使用页（`同步官网 prompt` 失败、Worker 重建，重建时由启动流程处理）。失败处判断是否停在首次使用页的那次页面读取与页面快照共用 4 秒上限，浏览器卡住时与原来只采快照一样很快失败。`bash tools/diag_start.sh` 最后一段按来源（Worker 启动、账户验证、账户登录、账户添加）统计自动完成次数（含就地完成；`；首次使用页已自行离开` 另计，不算完成）、按放宽规则补勾（`[补]`）的次数与勾选过的标签、点过跳过的次数与步数、自动完成时 `已做` 的常见序列，按 `WAA Worker 启动失败` 与 `账户验证失败` 两类统计未能完成的次数（同一次失败另写的 `账号切换`、`新账户自动处理出错` 不重复计），按结构摘要的 `scope` 与 `cur` 统计失败停在哪一步（如 `ms-onboarding: ms-intent-selection+ms-horizontal-stepper`，另按 `cur` 里的组件计数；旧版日志没有 `cur` 时按 `parts` 写并标 `（parts）`，不计入按组件的统计），统计失败前这次做过什么（勾选过、点击过继续、跳过过、什么都没做），并列出原因、`已做` 样本（前 5 条，停在哪一步之后括号里写范围里另外可见、不在 `cur` 里的 `ms-` 组件）与结构摘要样本（前 3 条）。

### 失败时的页面快照

Worker 启动与运行中准备 proof 时的页面类失败，在原错误末尾追加一段失败那一刻的页面快照 ` | 页面={…}`。原错误的前缀与文字逐字不变（按前缀匹配的应用层判断与 `tools/diag_*.sh` 照常工作），错误链也不变；按文案判断错误类型的地方（应用层的输入超限判断、`tools/diag_*.sh` 的失败分类）先去掉快照，页面上的文字与数字不参与判断。快照是错误文字的一部分，原错误写到哪里快照就跟到哪里：`WAA Worker 启动失败` 行里在 `| 端口=…` 之前，本机代理中转的说明（`；本机代理中转：…`，接在整条错误之后）接在快照之后；`WAA Worker 重建` 与 `账号切换` 在下一行 `原因:` 的末尾。请求时间线的原因按 300 字节截断，页面类失败的原错误本身多已超过这个长度，时间线里通常看不到快照，以运行日志的 `WAA Worker 启动失败`、`WAA Worker 重建`、`账号切换` 行为准。追加快照的失败：

- 启动 `5/7`：`AI Studio 输入框未就绪 url=…`（`url=` 为完整的 `location.href`，初始化超时时也能取到，不再为空）、读取页面地址与处理启动弹层失败（关闭欢迎对话框、引导浮层与 Cookie 告知条不依赖界面语言，找不到、认不出关闭按钮或页面抛错时都跳过，不再因为弹层让启动失败；只剩浏览器连接本身的错误）
- 启动 `6/7`：定位官网 snapshot 函数超时、安装 bootstrap 请求捕获失败
- 启动 `7/7`：`填写 bootstrap 提示词失败`、`等待官网 Run 按钮启用`、`提交官网提示词`、`官网 WAA service 未暴露`、`官网 GenerateContent 拦截事件超时`（等待被拦截的 GenerateContent）、`官网 bootstrap 请求正文未捕获` 等读取或移除请求捕获的失败
- 运行中：`同步官网 prompt`、`官网 prompt 状态未同步`、`生成 fresh WAA proof`、`fresh WAA proof 前缀无效`（外层为 `准备 fresh WAA proof: …`，Live（bidi）通道为 `准备 bidi setup fresh WAA proof: …` 或 `准备 bidi fresh WAA proof: …`）

快照只读：在页面里执行一次只读取 DOM 的脚本，不点击、不写值、不导航，只在失败时执行。启动时失败处的 ctx 可能已经过期（初始化超时），快照另用一个 4 秒的独立上下文；调用方已取消（停止服务、客户端断开）时不采集。运行中准备 proof 时快照受请求约束：上下文从请求派生，期限截在请求期限之前 200 毫秒（最多 4 秒），请求剩余不足 0.5 秒时不采集，快照期间请求被取消时立即结束、原样返回原错误。快照不会把请求拖过期限：调用方按请求是否已到期区分“请求自己结束”与“Worker 失败”，拖过期限会让坏页面的 Worker 被当成请求到期、不重建。网络拦截、订阅等 BiDi 命令的失败与代理、浏览器启动的失败不带快照。快照本身失败（浏览器已断开、4 秒内没有回应等）时写 ` | 页面=快照失败: <简短原因>`，原错误照常保留。

下面几条为示意：

```text
ERROR  account@example.com  WAA Worker 启动失败 | 页面模型=gemini-flash-latest | 耗时=2m0.012s | 错误=AI Studio 输入框未就绪 url=https://aistudio.google.com/prompts/new_chat?model=gemini-flash-latest: context deadline exceeded | 页面={"url":"aistudio.google.com/prompts/new_chat?model=gemini-flash-latest","title":"Google AI Studio","ready":"complete","vis":"visible","age":116,"since":118,"nav":"navigate","box":[1,0],"input":[1,0],"textareas":0,"run":[1,0,0],"waa":false,"hook":false,"cap":false,"overlays":["dialog: Welcome to the new AI Studio Signed in as ac***@*** Get started"],"ms":["ms-g1-welcome-dialog","ms-app","ms-navbar","ms-nav-item","ms-prompt-input-wrapper","ms-prompt-box"],"body":"Welcome to the new AI Studio"} | 端口=10001
ERROR  account@example.com  WAA Worker 启动失败 | 页面模型=gemini-flash-latest | 耗时=2m31.4s | 错误=AI Studio 输入框未就绪 url=https://aistudio.google.com/prompts/new_chat?model=gemini-flash-latest: context deadline exceeded | 页面={"url":"aistudio.google.com/prompts/new_chat?model=gemini-flash-latest","title":"Google AI Studio","ready":"complete","vis":"visible","age":14,"since":119,"nav":"navigate","box":[0,0],"input":[0,0],"textareas":0,"run":[0,0,0],"waa":false,"hook":false,"cap":false,"ms":["ms-app"],"body":"Loading"} | 端口=10003
WARN   account@example.com  WAA Worker 重建 | 模型=gemini-flash-latest | 重放当前请求
原因: 准备 fresh WAA proof: 同步官网 prompt: 页面表达式异常: {…Error: 提示词输入框不存在…} | 页面={"url":"aistudio.google.com/prompts/new_chat?model=gemini-flash-latest","title":"Google AI Studio","ready":"complete","vis":"visible","age":7,"since":3605,"nav":"reload","box":[0,0],"input":[0,0],"textareas":0,"run":[0,0,0],"waa":false,"hook":false,"cap":false,"ms":["ms-app"],"body":"Loading"}
ERROR  account@example.com  WAA Worker 启动失败 | 页面模型=gemini-flash-latest | 耗时=48.2s | 错误=填写 bootstrap 提示词失败 value="" err=页面表达式异常: {…Error: 提示词输入框不存在…} | 页面={"url":"aistudio.google.com/prompts/new_chat?model=gemini-flash-latest","title":"Google AI Studio","ready":"complete","vis":"visible","age":21,"since":23,"nav":"navigate","box":[0,0],"input":[0,0],"textareas":0,"ta":["div@ms-prompt-editor: Type something"],"run":[0,0,0],"waa":false,"hook":true,"cap":true,"ms":["ms-prompt-editor","ms-prompt-input-wrapper","ms-app","ms-send-button","ms-navbar"]} | 端口=10002
ERROR  account@example.com  WAA Worker 启动失败 | 页面模型=gemini-flash-latest | 耗时=12.4s | 错误=官网 WAA service 未暴露: BiDi 连接已断开: EOF | 页面=快照失败: BiDi 连接已断开: EOF
```

- 第一条停在 `5/7`：输入框在 DOM 里（`box`、`input` 总数为 1）但被页面隐藏了（可见数为 0），同时有一个欢迎弹层，`ms` 最前面的 `ms-g1-welcome-dialog` 是弹层里的组件。可见数不看遮挡（见下表 `input`），这里不能读成“弹层挡住了输入框”：被弹层盖住的输入框仍算可见，就绪检查也会通过；输入框被隐藏与弹层同时出现是否有因果，要结合 `ms`、`overlays` 判断（例如页面切到了新的引导状态）。`since` 只比 `age` 多 2 秒，导航之后文档没有被替换过：页面载入一次后输入框一直没出现。还没到 `6/7`，`hook`、`cap` 为 `false` 是正常的。
- 第二条也停在 `5/7`，但 `since` 比 `age` 多 105 秒：程序导航约 105 秒后文档被替换过（刷新或跳转），当前文档才载入 14 秒，输入框还没出来。`nav` 仍是 `navigate`：`location.replace`、`location.assign`、给 `location.href` 赋值与 meta refresh 都记为 `navigate`，只有 `location.reload()` 记为 `reload`，判断中途刷新看 `since` 与 `age` 之差，不看 `nav`。“耗时”从开始启动算起，含等冷启动名额、启动浏览器、连接 BiDi 的时间，不能拿来和 `age` 比。
- 第三条：Worker 早已就绪（`since` 3605 秒），页面却是整页刷新（`nav` 为 `reload`）后 7 秒，`hook` 为 `false`：`6/7` 写在 window 上的标记与 Bootstrap 取得的 WAA service（`waa`）都随刷新丢了。
- 第四条停在 `7/7`：`hook`、`cap` 仍为 `true`，`since` 与 `age` 只差 2 秒，页面没有重载；`ms-prompt-box` 不见了，可见的输入框是 `ms-prompt-editor` 里的 `div`（`ta`），Run 按钮也不在 `ms-run-button` 里（按文字找到的按钮在 `ms-send-button`）：多为官网改版。

| 字段 | 含义 |
| --- | --- |
| `url` | 页面地址，只保留 host、path 与查询参数里的 `model`（其余参数与 `#` 之后都去掉）；没有 host 的地址写 `about:blank` 这样的 scheme 加内容 |
| `title` | `document.title` 去掉多余空白后的前 120 字 |
| `ready` | `document.readyState`：`loading`、`interactive`、`complete` |
| `vis` | `document.visibilityState`：`visible`、`hidden` |
| `age` | 当前文档载入至今的秒数（`performance.now()`，从这份文档的导航开始算）：页面刷新或跳转后从 0 重新算，与 `since` 对照判断导航之后文档是否被替换过 |
| `since` | 程序发出导航 AI Studio 命令（`5/7` 开头）至今的秒数，由程序记录、不取自页面；运行中准备 proof 时同样从启动时的这次导航算起，登录等其他页面没有这一项。导航之后文档没被替换时 `since` 只比 `age` 多 0–2 秒（命令往返与取整）；多出几秒以上说明导航之后文档被替换过（刷新、`location.replace`/`assign` 跳转、meta refresh 等），替换发生在导航后约 `since − age` 秒，与 `nav` 无关 |
| `nav` | 当前文档的载入方式（`performance.getEntriesByType('navigation')[0].type`）：`navigate`（打开或跳转，含 `location.replace`/`assign`、给 `location.href` 赋值与 meta refresh）、`reload`（`location.reload()` 或浏览器刷新）、`back_forward` |
| `box` | `ms-prompt-box` 的 `[总数, 可见数]`，可见的判断同 `input` |
| `input` | `ms-prompt-box textarea`（启动与 proof 写入的提示词输入框）的 `[总数, 可见数]`：可见数为 0 即“提示词输入框不存在”，大于 1 即“匹配多个可见目标”。可见按 `checkVisibility` 判断（与就绪检查相同）：元素或祖先为 `display:none`、`visibility:hidden` 或处在 `content-visibility:hidden` 里时算不可见；不看透明度，也不看是否被别的元素盖住，被弹层盖住的输入框仍算可见（就绪检查也会通过，不会停在 `5/7`）。可见数为 0 是页面自己把输入框隐藏了，同时出现的弹层只说明它也在，不说明是它挡住了输入框 |
| `textareas` | 页面上所有可见 `textarea` 的个数：`input` 为 0 而这里不为 0，多为界面改版、输入框换了位置 |
| `ta` | 可见的文本输入框（`textarea`、`contenteditable`、`role=textbox`），最多 3 个，每个写成 `标签名@最近的 ms- 祖先: placeholder 或 aria-label 的前 40 字`（没有 `ms-` 祖先写 `-`）：`input` 为 0 时看输入框换到了哪个组件 |
| `run` | `ms-run-button button`（官网 Run 按钮）的 `[总数, 可见数, 可见且启用数]` |
| `waa` | `window.__aistudioWaaService` 是否存在：`7/7` 提交 bootstrap 提示词之后才出现，此前为 `false` 是正常的；运行中变成 `false` 说明页面已经刷新，Bootstrap 取得的 WAA service 随之丢失 |
| `hook` | `window.__aistudioWaaSnapshotKey` 是否存在：`6/7` 定位官网 snapshot 函数时写在 window 上，整页重载后消失。`7/7` 失败与运行中为 `false` 即 `6/7` 之后页面整页重载过；`6/7` 之前为 `false` 是正常的 |
| `cap` | `6/7` 安装的 bootstrap 请求捕获（`window.__aistudioRestoreBootstrapCapture`）是否还在：`7/7` 失败时为 `false` 即页面重载过；Bootstrap 完成时移除，运行中为 `false` 是正常的 |
| `overlays` | 可见的 `[role=dialog]`、`[role=alertdialog]`、`mat-dialog-container`、`.cdk-overlay-container` 里的文字，每条以 `dialog:`、`alertdialog:`、`mat-dialog:`、`cdk-overlay:` 开头，去掉多余空白、各取前 160 字，同一元素与相同文字只记一次，最多 6 条。没有文字的弹层也记一条：写 `(无文字)`，只含 iframe 时写 `(无文字, iframe)`；`.cdk-overlay-container` 常驻且平时为空，只在有遮罩（`.cdk-overlay-backdrop-showing`）时写 `(遮罩)` |
| `ms` | 页面上可见的、以 `ms-` 开头的自定义元素标签名，去重后最多 20 个，按优先级收集：先是可见输入框（同 `ta`）与 Run 按钮（`ms-run-button button`，没有时找文字或 aria-label 以 Run 开头的可见按钮）往上最近的 3 个 `ms-` 祖先，再是弹层里的组件（最多 6 个），最后按文档顺序补足。出现没见过的标签多为官网改版 |
| `alerts` | 弹层之外可见的提示条里的文字：`[role=alert]`、`[role=status]`、`aria-live` 为 `assertive` 或 `polite` 的区域与 `mat-error`，去掉多余空白、各取前 100 字，去重，最多 2 条；弹层里的提示已记在 `overlays`，不重复记。页面主区域里的错误条、加载失败提示多在这里 |
| `body` | `document.body.innerText` 去掉多余空白后的前 200 字（多是侧栏导航文字，超长时最先缩短） |
| `err` | 采集失败的单项与原因（如 `textareas: …`），最多 4 条；每项单独采集，一项失败不影响其他项 |

快照为单行 JSON，总长度不超过 800 字符：超出时依次缩短、清空 `body`，再缩短 `alerts`（只留 1 条、60 字）、`ms`（只保留前面的优先段）、`overlays`、`ta` 与 `title`，计数、`url`、`age`、`since`、`nav`、`waa`、`hook`、`cap` 一直保留，仍超出时按字符截断并以 `…` 结尾。文本里的邮箱一律打码为前两位加 `***@***`（如 `ac***@***`）：页面里先打码再截短（截断点落在邮箱中间也不会留下本地部分），截短处以 `…` 结尾，写日志前再打码一次（截断在域名里、以 `…` 结尾的残缺地址同样打码）；`|` 换成 `¦`（日志字段以 ` | ` 分隔），值为空的字段省略。`bash tools/diag_start.sh` 的“失败时的页面状态”一段按快照分组汇总这些失败（启动失败、`WAA Worker 重建`，以及原因为 `准备 fresh WAA proof: …`、`准备 bidi setup fresh WAA proof: …` 或 `准备 bidi fresh WAA proof: …` 的 `账号切换`：运行中准备 proof 失败后没等到 Worker 关闭就换号时只记这一行）。分组键（路径、标题、输入框可见数、Run 按钮可见数、弹层文字）相同的失败根因可能不同（改版、中途刷新、一直没加载出来），每组另列组内 `nav`、`hook`、`ready`、“导航后换过文档”（`since` 比 `age` 多 5 秒以上）与“输入组件”（`ta` 第一项所在的 `ms-` 组件）的分布，再按失败原因（前 3 种）各列该原因的分布与最近一条完整快照；失败原因里页面表达式异常折叠成报错正文（如 `Error: 提示词输入框不存在`），见 [README](../README.md#号池繁忙-429-与连续限流) 的“Worker 起不来”。

## 本机代理中转

带账号密码的代理由本机中转交给 Camoufox（见 [开发文档](development.md#本机代理中转)），中转日志使用 `service` 来源，setup 进程写到标准错误。`上游` 只写 `scheme://host:port`，不写用户名和密码；`本机` 是 `127.0.0.1:N`；`使用者` 是租约的使用方（Worker 为账户 ID，登录与验证为 `登录:<账户>`、`验证:<账户>`，新账户为 `登录:新账户`，测试代理为 `代理测试`），每个监听器只有一个使用者。`原因` 与 `错误` 字段先经过 `proxyrelay.Scrub` 去掉账号密码。不带账号密码的代理不经过中转，没有这些日志。

```text
INFO  service  本机代理中转启动 | 上游=http://1.2.3.4:8080 | 本机=127.0.0.1:41234 | 使用者=a@example.com
INFO  service  本机代理中转关闭 | 上游=http://1.2.3.4:8080 | 本机=127.0.0.1:41234 | 使用者=a@example.com | 释放后=5m12s
WARN  service  本机代理中转在租约释放后仍有新连接 | 本机=127.0.0.1:41234 | 使用者=a@example.com | 释放后=2m3s | 浏览器可能没有退出，中转继续保留
WARN  service  上游代理认证失败 | 上游=http://1.2.3.4:8080 | 本机=127.0.0.1:41234 | 使用者=a@example.com | 已向浏览器返回 502，请检查代理用户名和密码
WARN  service  上游代理拒绝隧道 | 上游=http://1.2.3.4:8080 | 本机=127.0.0.1:41234 | 状态=403 Forbidden | 目标=aistudio.google.com:443 | 使用者=a@example.com
WARN  service  上游代理连接失败 | 上游=http://1.2.3.4:8080 | 本机=127.0.0.1:41234 | 原因=连接被拒绝 | 使用者=a@example.com
WARN  service  本机代理中转拒绝请求 | 本机=127.0.0.1:41234 | 原因=不是 http:// 绝对地址的请求
WARN  service  本机代理中转连接数已满 | 本机=127.0.0.1:41234 | 范围=单个浏览器 | 上限=1024
WARN  service  本机代理中转连接数接近上限 | 进行中=13108 | 上限=16384
WARN  service  本机代理中转接受连接失败 | 本机=127.0.0.1:41234 | 错误=accept tcp 127.0.0.1:41234: accept4: too many open files
```

| 日志 | 含义 |
| --- | --- |
| `本机代理中转启动` / `本机代理中转关闭` | 一个租约的监听器起停。租约释放后，监听器在没有进行中的连接、且连续 5 分钟没有新连接时关闭，`释放后` 为从释放到关闭的时长 |
| `本机代理中转在租约释放后仍有新连接` | 租约释放后浏览器仍在发连接，说明浏览器可能没有退出（Close 失败或启动中途放弃），中转继续服务；每个监听器只记一次 |
| `上游代理认证失败` | HTTP 上游回 407（中转向浏览器返回 502），或 SOCKS5 上游拒绝账号密码、不接受账号密码认证（末尾写 `已向浏览器返回 SOCKS 失败`）。同时记入失败记录，Worker 启动、登录与验证失败时附在错误后面：`…；本机代理中转：上游代理拒绝了账号密码（407），请检查用户名和密码` |
| `上游代理拒绝隧道` | 上游对某个 CONNECT 回了非 200（`状态` 为状态码与原因短语），或上游 SOCKS5 连目标失败（`状态` 为 `SOCKS 05 拒绝连接` 这类回复码说明） |
| `上游代理连接失败` | 连不上上游代理本身：`原因` 为 `连接被拒绝`、`主机名无法解析`、`超时`、`TLS 握手失败` 或 `响应无法解析` |
| `本机代理中转拒绝请求` | 收到 origin-form（`/path`）、`OPTIONS *` 或 `https://` 绝对地址的明文请求，回 400；多半是本机其他程序误连了这个端口 |
| `本机代理中转连接数已满` | 单个浏览器（1024 条）或整个进程（按 `RLIMIT_NOFILE` 推算，Windows 16384）的连接数达到上限，HTTP 中转回 503、SOCKS5 中转回失败，不等待 |
| `本机代理中转连接数接近上限` | 整个进程的连接数达到上限的 80% |
| `本机代理中转接受连接失败` | `Accept` 出错（例如 fd 耗尽），从 5 毫秒起翻倍退避、最长 1 秒，不退出 |

**节流**：凭据错误时浏览器的每个资源请求都会失败，因此 WARN 按（监听器，日志名）节流，进程级的两条按（进程，日志名）节流：同一个键 60 秒内只记第一条，其余计数；窗口结束后再出现时，这一条末尾加 `| 60 秒内另有 N 次`。`本机代理中转启动`、`本机代理中转关闭` 与 `本机代理中转在租约释放后仍有新连接` 不节流（后者每个监听器本来只记一次）。

**代理测试**：管理页“测试代理”（`POST /api/proxy/test`）每次记一条，两条路径都成功为 INFO，否则为 WARN；`代理` 只写去掉账号密码的 `scheme://host:port`，失败说明同样不含账号密码：

```text
INFO  service  代理测试 | 代理=http://1.2.3.4:8080 | 认证=是 | 浏览器路径=203.0.113.7（812ms） | 后台请求路径=203.0.113.7（640ms）
WARN  service  代理测试 | 代理=http://1.2.3.4:8080 | 认证=是 | 浏览器路径=203.0.113.7（812ms） | 后台请求路径=失败：上游代理拒绝了账号密码（407），请检查用户名和密码
```

## IP 池

IP 池（`PROXY_POOL_*`，见 [开发文档](development.md#ip-池)）的日志只写 `scheme://host`、端口号、会话号与账户标签，不写地址全文、用户名和密码；IP 池关闭时的直通租约不记日志。全局状态用 `service` 来源，单个账户的分配、归还与换会话用账户标签（新账户登录还没有账户 ID 时为 `auth`）。诊断脚本不解析这些行。已有行的首段与字段不变，只在两类行的末尾追加 IP 池出口：生成本身裸限流 429 写入的 `账号冷却 | 类型=限流 | …` 行末尾追加账户当前出口的 ` | 端口=10023` 或 ` | 会话=3fa9c01b7d2e`（看得出裸 429 是否集中在某个端口上），`WAA Worker 启动失败 | 页面模型=… | 耗时=… | 错误=…` 行末尾追加这次启动用的端口或会话（启动失败归还之前取，不是之后的默认出口）；账户有自己的代理、IP 池关闭或走默认代理时不追加。诊断脚本按行首文案与 ` | ` 分隔的键值解析，不受影响。

```text
INFO  service  IP 池已更新 | 模式=静态 | 出口=http://isp.decodo.com | 端口=10001-10200（200 个） | 需要=188
INFO  service  IP 池已更新 | 模式=动态 | 出口=http://gate.ipfoxy.io
INFO  service  IP 池已关闭 | 仍在使用旧出口的浏览器=12（关闭后归还）
INFO  service  IP 池已开启，运行中的 Worker 仍走默认代理，关闭后改用 IP 池 | Worker=140 | 立即切换：停止服务后再启动
INFO  service  IP 池开启后，没有自己代理的账户不再使用默认代理 PROXY
WARN  service  IP 池端口少于可能同时运行的浏览器数，超出的会与其他账号共用端口 | 端口=100 | 需要=188
INFO  service  IP 池端口已足够 | 端口=200 | 需要=188
WARN  service  有账户固定了与默认代理相同的地址，不会使用 IP 池 | 账户=37 | 可在“服务配置 → IP 池”改为跟随默认代理
WARN  service  IP 池端口段与账户固定代理或 PROXY 重叠，这些端口不再分配 | 端口数=3 | 账户数=5
WARN  service  本机代理中转连接上限偏低，浏览器多时可能出现“连接数已满：整个进程” | 上限=1024 | 建议 ulimit -n ≥ 65536
WARN  service  IP 池跨进程端口锁不可用，多个进程使用同一端口段时会重复分配 | 错误=读取用户缓存目录: neither $XDG_CACHE_HOME nor $HOME are defined
WARN  service  IP 池跨进程端口锁不可用，多个进程使用同一端口段时可能重复分配，5 分钟后再试 | 错误=锁定 IP 池端口: too many open files
INFO  service  IP 池跨进程端口锁已恢复 | 补锁端口=12 | 已被其他进程占用=0（浏览器关闭前与其他进程共用）
INFO  a@example.com  IP 池分配 | 端口=10023 | 来源=亲和 | 用途=Worker | 使用中=37/200
INFO  a@example.com  IP 池分配 | 会话=3fa9c01b7d2e | 用途=Worker | 使用中=37
INFO  a@example.com  IP 池分配 | 会话=3fa9c01b7d2e | 来源=同账号 | 用途=验证 | 使用中=37
INFO  a@example.com  IP 池不分配，与仍走默认代理的 Worker 用同一出口 | 用途=验证
INFO  a@example.com  IP 池归还 | 端口=10023 | 使用中=36/200
INFO  a@example.com  IP 池归还 | 会话=3fa9c01b7d2e
WARN  a@example.com  IP 池端口不足，与其他账号共用 | 端口=10023 | 共用账号=2 | 使用中=200/200 | 冷却=3 | 这一分钟内另有 4 次
WARN  a@example.com  IP 池端口全部冷却，使用最早恢复的端口 | 端口=10023 | 恢复=2026-10-23T08:15:00Z
WARN  a@example.com  IP 池出口连不通 | 端口=10023 | 连续=1/2
WARN  a@example.com  IP 池没有可用端口，改用默认代理
WARN  service  IP 池端口冷却 | 端口=10023 | 第 1 档 | 时长=15m0s | 恢复=2026-10-23T08:15:00Z | 原因=10 分钟内 2 个账号返回限流且没有成功
WARN  service  IP 池端口冷却 | 端口=10087 | 第 2 档 | 时长=30m0s | 恢复=2026-10-23T08:30:00Z | 原因=连续 2 次出口连不通
WARN  service  IP 池多数端口同时出错，按上游或代理商整体问题处理，暂不冷却端口 | 出错端口=37/60
WARN  a@example.com  IP 池换会话 | 会话=3fa9c01b7d2e → 3fa9c01b7d2er1 | 原因=连续 2 次出口连不通 | 生效=立即（没有 Worker）
WARN  service  IP 池租约泄漏 | 已删除账户仍占用=2
WARN  service  IP 池占用超过可能的浏览器数 | 占用=205 | 需要=196
WARN  service  IP 池记录读取失败，重新开始记录 | 错误=invalid character '}' looking for beginning of value
WARN  service  IP 池记录写入失败 | 错误=no space left on device
INFO  service  账户改为跟随默认代理 | 账户=37 | 运行中的 Worker=12（关闭后改用 IP 池）| 跳过=0 | 耗时=1.2s
INFO  service  代理测试 | IP 池=静态 | 端口=10001 | 浏览器路径=203.0.113.7（812ms） | 后台请求路径=203.0.113.7（640ms）
INFO  service  代理测试 | 账户=a@example.com | 代理=http://isp.decodo.com:10023 | 端口=10023 | 浏览器路径=203.0.113.7（812ms） | 后台请求路径=203.0.113.7（640ms）
WARN  service  IP 池检查完成 | 出口=http://isp.decodo.com | 端口=200 | 成功=198 | 不同 IP=196 | 重复=2 组 | 失败=2 | 耗时=41s
```

| 日志 | 含义 |
| --- | --- |
| `IP 池已更新` / `IP 池已关闭` | 启动或热更新后生效的设置（配置与生效值相同时不记）；`需要` 为可能同时运行的浏览器数 Σ(峰值 + 排空上限)，不含登录与验证；开启固定分配时末尾多 ` \| 固定分配=开启`（静态）或 ` \| 固定会话=开启`（动态） |
| `IP 池已开启，运行中的 Worker 仍走默认代理…` | 关闭 → 开启时仍有 Worker 持有直通租约（继续走 `PROXY`），它们关闭后再启动时改用 IP 池；要立即全部切换，停止服务后再启动 |
| `IP 池开启后，没有自己代理的账户不再使用默认代理 PROXY` | 开启 IP 池且 `PROXY` 非空时，配置变化时记一次 |
| `IP 池端口少于可能同时运行的浏览器数…` / `IP 池端口已足够` | 端口数少于 `需要` 时超出的浏览器与其他账号共用端口；只在状态切换时记一行（改峰值、Ultra 峰值或启动并发都会重新判断）。固定分配下同一端口的账户本来就共用 IP，两行都不写（从不足切到固定分配时也不写“已足够”，切回非固定时重新判断） |
| `有账户固定了与默认代理相同的地址，不会使用 IP 池` | 账户代理的规范值与 `PROXY` 相同（多半是旧版 setup 写进去的），这些账户不用 IP 池；设置页可一键改为跟随默认代理 |
| `IP 池端口段与账户固定代理或 PROXY 重叠…` | 账户代理或 `PROXY` 指向池内端口，这些端口记为外部占用、不再分配；固定分配下改为 `…，固定分配照常使用这些端口（与它们共用 IP）`，见 [固定分配](#固定分配) |
| `本机代理中转连接上限偏低…` | 开启 IP 池时进程连接上限低于 `容量 × 16`，浏览器多时中转可能回 503；调高 `ulimit -n` 后重启 |
| `IP 池跨进程端口锁不可用…` | 启动时定不下锁目录（读不到用户缓存目录）时记一次，之后不跨进程加锁；运行中加锁出错（打开文件数用满、缓存目录暂时不可写等）时一段出错期记一次，5 分钟内照常分配、不加锁，到期再试。期间同一台机器上多个进程用同一端口段时可能分到同一端口 |
| `IP 池跨进程端口锁已恢复` | 出错后第一次正常加锁：给出错期间分出、仍在用的段内端口补锁；`已被其他进程占用` 不为 0 时为 WARN，这些端口在浏览器关闭前与其他进程共用 |
| `IP 池分配` / `IP 池归还` | 一个浏览器（Worker、登录、验证）或一次导入申请或归还出口。`来源`：`亲和`（回到上次的端口）、`空闲`、`同账号`（同一账户已有浏览器在用，共用它的端口；Worker 没有可分配端口时回到同一账户正在与别人共用的端口也记这个，另有一行端口不足的 WARN）、`共用`；固定分配下为 `固定`（账户的固定端口）、`跟随运行中的 Worker`（开启前就在别的端口上运行的过渡 Worker 关闭之前，同一账户的登录、验证跟着它）、`新账户`（新账户登录、导入分到的账户最少的端口）；动态 IP 的登录、验证沿用账户正在用的会话时带 `来源=同账号`（换会话之后、Worker 重启之前仍是旧会话）；`用途`：`Worker`、`登录`、`验证`、`导入`；`使用中` 为有浏览器占用的端口数 / 端口数（动态为在用的会话数）。Chrome 导入每个账号导入完就归还 |
| `IP 池不分配，与仍走默认代理的 Worker 用同一出口` | 账户正在服务的 Worker 是开启 IP 池之前（或当时没有可用端口时）启动的、仍走 `PROXY`：这次登录或验证与它用同一个上游，不另分端口或会话（同一账户同时只用一个 IP）；Worker 关闭后再启动时改用 IP 池 |
| `IP 池端口不足，与其他账号共用` | 没有可分配的端口，与持有最少的端口共用（两个账号同一个 IP）；每分钟最多一行，带这一分钟内另有的次数 |
| `IP 池端口全部冷却，使用最早恢复的端口` | 段内端口都在冷却，用恢复最早的那个 |
| `IP 池出口连不通` | Worker 启动因代理上游失败（连不上、超时、407 等，`errors.Is(err, proxyrelay.ErrUpstream)`）而失败，计入端口的规则 B 或动态 IP 的换会话；取消与其他原因的失败不记 |
| `IP 池端口冷却` | 端口开始冷却：规则 A 为 10 分钟内 2 个不同账号返回裸限流 429 且其间没有生成成功（只计自最近一次成功以来只在这个端口上被拒、被拒前还不是坏号的账号，且其中至少一个 24 小时内在别的端口或出口上成功过），规则 B 为连续 2 次出口连不通；第 n 档 `min(15m × 2^(n-1), 2h)`，冷却不影响已在用它的浏览器 |
| `IP 池多数端口同时出错…` | 出错端口达到 `max(5, 50% × 使用中端口数)`，按上游或代理商整体问题处理，暂不冷却；每个 10 分钟窗口最多一行 |
| `IP 池换会话` | 动态 IP：同一账户 30 分钟内 2 次出口连不通，换到下一个会话号，两次之间至少 10 分钟（开启固定会话、`PROXY_POOL_FIXED_AUTO_REPLACE` 为 0 或已停止自动换时不出现，改记 `IP 池固定会话不换会话`；大于 0 时照常出现，原因带“固定会话自动换会话（30 分钟内第 k 个，上限 N）”，见 [固定分配](#固定分配)）；`生效` 为 `立即（没有 Worker）` 或 `下次启动 Worker`。裸 429 不换会话：每个会话各自是一个出口、只有一个账号，凑不够出口限流判定的门槛（`原因=出口限流判定成立` 只在判定的出口就是账户当前会话时出现，实际不会出现；仍走 `PROXY` 的 Worker 所在出口判定成立时不换） |
| `IP 池端口冷却：撤回逐级冷却并换端口重启 Worker` | 端口冷却后（`service` 来源，持久行；固定分配下自动换了 IP 时改记 `IP 池端口冷却：固定分配已自动换 IP…`，没有自动换时改记 `IP 池端口冷却：固定分配不换端口…`，见 [固定分配](#固定分配)）：`规则=不同账号返回限流`（规则 A）时撤回计入规则 A 的账号（见上一行）的逐级冷却（缩到约 10 秒的短冷却并清除档位，原因改为 `限流: 出口限流撤回（原第 N 档），…`；被拒的是 IP 不是账号），`撤回账号` 为有冷却被撤回的账号数、`撤回坏号` 为坏号标记被撤回的账号数（这个窗口内因连续裸 429 标上的，见 `账号连续裸限流，移出预热与替补候选`；连续次数一并清零）、`失败` 为写运行态出错的；两种规则都让正用这个端口服务的 Worker 在后台关闭（等同账号进行中的请求结束），补齐预热时换到别的端口，`重启 Worker` 为登记关闭的个数（登记前核对账户仍用这个端口服务，已换到别的端口的不计）；`未登记` 只在有时出现，为 ResetAll、Close 期间或独占等待登记失败、没有登记关闭的个数。都为 0 时不记 |
| `IP 池端口冷却，已关闭用这个端口的 Worker，下次启动换端口` / `IP 池端口冷却后关闭 Worker 出错` | 上一行登记的后台关闭的结果（账户标签）；等不到同账号的请求结束时照常记 `WAA Worker 后台恢复放弃` |
| `IP 池端口冷却后撤回逐级冷却失败` | 撤回某个账号的冷却时写运行态出错（账户标签） |
| `IP 池租约泄漏` / `IP 池占用超过可能的浏览器数` | 已删除账户的浏览器关闭失败仍占着出口；或池租约数持续 5 分钟大于 `需要`（容量加登录、验证可能同时占用的 8 个）（多半有浏览器没经 `Close` 结束） |
| `IP 池记录读取失败…` / `IP 池记录写入失败` | `runtime/proxy-pool.json` 坏了、版本不认识或写不进去；读取失败时从空开始记录 |
| `IP 池没有可用端口，改用默认代理` | 端口段内的端口全是外部占用（账户固定代理、`PROXY` 指向或其他进程锁住），这次浏览器改走 `PROXY` |
| `账户改为跟随默认代理` | 设置页“改为跟随默认代理”的结果：`运行中的 Worker` 为不重启、关闭后才改用 IP 池的数量；`跳过` 为正忙或 Worker 正在启动、这次没改的账户（有跳过或失败时为 WARN） |
| `代理测试 \| IP 池=…` / `代理测试 \| 账户=…` | 设置页“抽测出口”每个出口一行，格式同上文“本机代理中转”里的代理测试，多一个 `端口` 或 `会话` 字段；账户编辑对话框里留空测试时测这个账户实际的出口，带它当前的端口或会话（账户原来有自己的代理、在对话框里清空了时测清空后 IP 池给它的默认出口，记一行 `代理测试 \| IP 池=…`）；新账户对话框（浏览器登录、Chrome 导入）里留空测试且 IP 池开启时测此刻会分给登录的出口，记一行 `代理测试 \| IP 池=…` |
| `IP 池检查完成` | “检查全部端口”结束：只走后台请求路径，`不同 IP` 为成功端口中不同出口 IP 的个数，`重复` 为出口 IP 相同的端口组数；`未检查` 为 5 分钟到时还没轮到或正在检查、没有结论的端口数，不算失败，都检查完时没有这一项；有重复、失败或未检查时为 WARN |

### 固定分配

IP 池固定分配（`PROXY_POOL_FIXED=true`，见 README 的“固定分配”）的日志同样只写端口号、会话号与账户标签。固定分配关闭时这些行都不出现，其余 IP 池日志与关闭前逐字相同。

```text
INFO  service  IP 池已更新 | 模式=静态 | 出口=http://isp.decodo.com | 端口=10001-10500（500 个） | 需要=188 | 固定分配=开启
INFO  service  IP 池固定分配已开启 | 端口=10001-10500（参与 500 个） | 账户=2000 | 每端口=4-4 | 保留原端口=431 | 新分配=1569 | 运行中不在固定端口的 Worker=12（关闭后改用固定端口；立即切换：停止服务后再启动）
INFO  service  IP 池固定分配已开启（沿用分配表） | 端口=10001-10500（参与 500 个） | 账户=2003 | 新分配=3 | 释放=0 | 段外重分=0 | 每端口=4-5 | 运行中不在固定端口的 Worker=0
INFO  service  IP 池固定分配已关闭，分配表保留（再次开启时沿用） | 账户=2003 | 运行中的浏览器关闭后按原方式分配端口
INFO  service  IP 池固定会话已开启：不再自动换会话 | 账户=600
INFO  service  IP 池固定会话已开启：会话连不通时自动换会话，30 分钟内超过 10 个就停止自动换、等手动处理 | 账户=600
INFO  service  IP 池固定会话已关闭，连续出口连不通时恢复自动换会话
INFO  a@example.com  IP 池固定分配 | 端口=10023 | 来源=新增 | 该端口账户=5
INFO  a@example.com  IP 池固定分配 | 端口=10087 | 来源=登录 | 该端口账户=4
INFO  b@example.com  IP 池固定分配 | 端口=10088 | 来源=导入 | 该端口账户=4 | 导入用的端口 10023 已换 IP 停用，改分到账户最少的端口
INFO  a@example.com  IP 池固定分配已释放 | 端口=10023 | 原因=账户已删除 | 该端口账户=3
WARN  service  IP 池端口段变化，固定分配只挪段外的账户 | 端口=10001-10400（参与 400 个） | 挪动=400 | 每端口=4-6 | 其他账户不变；需要均匀时在 IP 池设置里重新平均分配
INFO  a@example.com  IP 池固定分配换端口 | 端口=10450 → 10007 | 原因=端口段变化
WARN  service  IP 池固定端口暂停使用 | 端口=10023 | 原因=冷却中（连续出口连不通） | 恢复=2026-11-24T10:15:00Z | 账户=4 | 固定分配不换端口
WARN  service  IP 池固定端口暂停使用 | 端口=10101 | 原因=被其他进程占用（多个进程不要共用同一端口段） | 下次检查=2026-11-24T10:01:00Z | 账户=4 | 固定分配不换端口
INFO  service  IP 池固定端口恢复使用 | 端口=10023 | 账户=4 | 暂停=15m0s
WARN  a@example.com  IP 池固定端口暂停使用，不分配 | 端口=10023 | 原因=冷却中（连续出口连不通） | 用途=验证
WARN  auth  IP 池固定分配没有可用的端口（全部暂停使用），不分配 | 用途=登录
INFO  a@example.com  IP 池分配 | 端口=10023 | 来源=固定 | 用途=Worker | 使用中=37/500
INFO  a@example.com  WAA Worker 不启动：IP 池固定端口暂停使用 | 端口=10023 | 原因=冷却中（连续出口连不通）
INFO  a@example.com  新账户自动处理暂缓 | 原因=IP 池固定端口暂停使用 | 端口=10023 | 下次=2026-11-24T10:15:00Z | 不计重试次数，端口恢复后再处理
INFO  service  IP 池端口冷却：固定分配不换端口，这个端口上的账户暂停使用到恢复 | 端口=10023 | 规则=连续出口连不通 | 撤回账号=0 | 撤回坏号=0 | 失败=0 | 关闭过渡 Worker=1 | 耗时=3ms
INFO  a@example.com  IP 池固定分配：已关闭不在固定端口上的 Worker，下次启动用固定端口
INFO  service  IP 池固定分配已重新平均 | 账户=2000 | 端口=520 | 挪动=80 | 清理=3 | 每端口=3-4 | 运行中的浏览器=6（关闭后改用新端口）
INFO  a@example.com  IP 池固定分配换端口 | 端口=10023 → 10511 | 原因=重新平均分配
INFO  service  IP 池固定端口换 IP | 端口=10023 | 挪动=4 | 挪到=10077、10102、10230 | 重启 Worker=1 | 这个端口不再分配（可在 IP 池设置里恢复）
INFO  service  IP 池固定端口恢复分配 | 端口=10023
WARN  a@example.com  IP 池固定会话不换会话 | 会话=3fa9c01b7d2e | 原因=连续 2 次出口连不通 | 代理商恢复这个会话前，这个账户的 Worker 启动会失败
WARN  service  IP 池端口段与账户固定代理或 PROXY 重叠，固定分配照常使用这些端口（与它们共用 IP） | 端口数=1 | 账户数=1 | 可用“换 IP”挪走这些端口上的固定账户
INFO  service  IP 池换了代理商或子账号，固定分配按端口号保留（同一端口号的 IP 可能已变）
WARN  service  IP 池固定分配记录读取失败，已改名保留为 proxy-pool-fixed.json.bad-20261124T100000Z，从头分配 | 错误=invalid character '}' looking for beginning of value
WARN  service  IP 池固定分配记录写入失败，下次变化再写 | 错误=no space left on device
INFO  a@example.com  IP 池固定分配换端口 | 端口=10023 → 10087 | 原因=自动换 IP（连续出口连不通）
WARN  service  IP 池固定端口自动换 IP | 端口=10023 | 原因=连续出口连不通 | 挪动=4 | 挪到=10087、10088、10090、10101 | 30 分钟内坏掉=3/10 | 这个端口不再分配（可在 IP 池设置里恢复），用它的 Worker 在进行中的请求结束后关闭
INFO  service  IP 池端口冷却：固定分配已自动换 IP，关闭用这个端口的 Worker | 端口=10023 | 规则=连续出口连不通 | 挪动=4 | 撤回账号=0 | 撤回坏号=0 | 失败=0 | 关闭 Worker=2 | 耗时=3ms
WARN  service  IP 池坏 IP 过多，已停止自动换 IP，请手动处理 | 30 分钟内坏掉=11（上限 10） | 端口=10031 按暂停处理 | 已自动换过的不撤回；处理后在 IP 池设置里点“恢复自动换 IP”
WARN  service  IP 池坏 IP 过多，已停止自动换 IP，请手动处理 | 能用的端口不到一半：再自动换只剩 1/4 个（停用与冷却中的不算） | 30 分钟内坏掉=3（上限 10） | 端口=10003 按暂停处理 | 已自动换过的不撤回；处理后在 IP 池设置里点“恢复自动换 IP”
WARN  service  IP 池坏 IP 过多，已停止自动换 IP，请手动处理 | 能用的端口不到一半：再自动换只剩 2/5 个（停用与冷却中的不算，另有 5 个被其他进程占用、不计入） | 30 分钟内坏掉=3（上限 10） | 端口=10003 按暂停处理 | 已自动换过的不撤回；处理后在 IP 池设置里点“恢复自动换 IP”
WARN  service  IP 池坏 IP 过多，已停止自动换 IP，请手动处理 | 换过的新 IP 又坏了：这个端口上 1 个账户是 30 分钟内自动换 IP 挪过来的（像是代理商整体出了问题） | 30 分钟内坏掉=2（上限 10） | 端口=10004 按暂停处理 | 已自动换过的不撤回；处理后在 IP 池设置里点“恢复自动换 IP”
WARN  service  IP 池坏 IP 过多，已停止自动换 IP，请手动处理 | IP 坏掉的账户超过一半：30 分钟内 2/3 个账户所在的端口坏了（像是代理商整体出了问题） | 30 分钟内坏掉=2（上限 10） | 端口=10002 按暂停处理 | 已自动换过的不撤回；处理后在 IP 池设置里点“恢复自动换 IP”
INFO  service  IP 池自动换 IP 已停止（坏 IP 过多），这个端口按暂停处理 | 端口=10044 | 原因=连续出口连不通 | 账户=4 | 停止后又坏=1
WARN  service  IP 池固定端口没有自动换 IP：没有可挪的端口（其余端口都暂停或停用），这个端口上的账户暂停使用 | 端口=10023 | 原因=连续出口连不通 | 账户=4 | 30 分钟内坏掉=3/10
WARN  service  IP 池自动换坏 IP 仍处于停止状态（2026-11-26T10:05:00Z 因坏 IP 过多停止），请在 IP 池设置里处理后点“恢复自动换 IP”
INFO  service  IP 池已恢复自动换坏 IP（管理页） | 停止于=2026-11-26T10:05:00Z | 停止后又坏=2（仍按暂停处理，需要时手动换 IP） | 30 分钟计数从 0 开始
INFO  service  IP 池自动换坏 IP 设置已更新并立即生效 | 30 分钟内最多自动换=5 个（PROXY_POOL_FIXED_AUTO_REPLACE，0 为不自动换）
WARN  a@example.com  IP 池换会话 | 会话=3fa9c01b7d2e → 3fa9c01b7d2er1 | 原因=连续 2 次出口连不通，固定会话自动换会话（30 分钟内第 3 个，上限 10） | 生效=立即（没有 Worker）
WARN  service  IP 池坏会话过多，已停止自动换会话，请手动处理 | 30 分钟内连不通的会话=11（上限 10） | 已自动换过的不撤回；可在 IP 池设置里给账户“换会话”，处理后点“恢复自动换会话”
WARN  service  IP 池坏会话过多，已停止自动换会话，请手动处理 | 换出的新会话又连不通：这个账户 30 分钟内已自动换过会话（像是代理商整体出了问题） | 30 分钟内连不通的会话=2（上限 10） | 已自动换过的不撤回；可在 IP 池设置里给账户“换会话”，处理后点“恢复自动换会话”
WARN  service  IP 池坏会话过多，已停止自动换会话，请手动处理 | 连不通的账户超过一半：30 分钟内 5/8 个账户的会话连不通（像是代理商整体出了问题） | 30 分钟内连不通的会话=5（上限 10） | 已自动换过的不撤回；可在 IP 池设置里给账户“换会话”，处理后点“恢复自动换会话”
WARN  a@example.com  IP 池固定会话不换会话 | 会话=3fa9c01b7d2e | 原因=连续 2 次出口连不通 | 已停止自动换会话（坏会话过多），可在 IP 池设置里给这个账户换会话
INFO  a@example.com  IP 池固定会话手动换会话 | 会话=3fa9c01b7d2e → 3fa9c01b7d2er1 | 关闭 Worker=1
INFO  a@example.com  IP 池固定会话已换会话：已关闭用旧会话的 Worker，下次启动用新会话
WARN  a@example.com  IP 池换会话后关闭 Worker 出错 | 错误=…
```

| 日志 | 含义 |
| --- | --- |
| `IP 池固定分配已开启` | 第一次开启（启动时或热更新开启）：按账户上次用的端口与平均份额分配（`保留原端口` 为留在原端口的账户数，`新分配` 为其余的），写进 `runtime/proxy-pool-fixed.json`；`运行中不在固定端口的 Worker` 为开启前就在别的端口（或默认代理）上运行的过渡 Worker，关闭后改用固定端口 |
| `IP 池固定分配已开启（沿用分配表）` | 之后每次启动（以及关闭后再开启）沿用分配表：`新分配` 为表里还没有的账户（分到账户最少的端口），`释放` 为期间改用了自己代理的账户，`段外重分` 为端口段变化后端口已不在段内的账户 |
| `IP 池固定分配已关闭…` / `IP 池固定会话已开启…` / `IP 池固定会话已关闭…` | 热更新关闭固定分配（分配表保留）、开启或关闭动态 IP 的固定会话（启动时的状态见“IP 池已更新”行末的 `固定会话=开启`） |
| `IP 池固定分配` | 单个账户分到固定端口（账户标签）：`来源=新增`（新加入的账户、清空自己代理的账户）、`登录`（新账户浏览器登录用的端口）、`导入`（Chrome 导入用的端口）；`该端口账户` 为之后这个端口上的账户数。登录或导入期间它用的端口被“换 IP”停用或已不在端口段内时，改分到账户最少的端口，行末加 `\| 登录用的端口 N 已换 IP 停用，改分到账户最少的端口`（导入为 `导入用的端口`，端口段变了为 `已不在端口段内`） |
| `IP 池固定分配已释放` | `原因=账户已删除`（单个或批量删除）、`账户改用自己的代理`、`新增失败`（添加账户在写入之后失败、回滚）；只删这一条，其他账户不动 |
| `IP 池固定分配换端口 \| … \| 原因=自动换 IP（…）` / `IP 池固定端口自动换 IP` | 坏 IP 自动换（`PROXY_POOL_FIXED_AUTO_REPLACE` 大于 0，默认 10）：端口真正冷却（规则 A、规则 B；整体故障保护拦下的不算）、端口上有固定账户、没有停止自动换、有可挪的端口时，这个端口上的账户按 ID 逐个挪到其他账户最少、没有暂停、没有停用的端口（每个账户一行，账户标签，`原因=自动换 IP（连续出口连不通）` 或 `（不同账号返回限流）`），端口停用；汇总一行为持久 WARN，`挪到` 最多列 10 个（超出加“等”），`30 分钟内坏掉=k/N` 为记下这个端口之后 30 分钟滑动窗口内坏掉的端口（与会话）数与上限。被挪账户正用旧端口的 Worker 由冷却回调登记后台关闭（见下一行），关闭前这些账户的绑定带暂停（账户页“IP 暂停”） |
| `IP 池端口冷却：固定分配已自动换 IP，关闭用这个端口的 Worker` | 自动换 IP 之后的冷却回调（持久行）：`挪动` 为挪走的账户数，`关闭 Worker` 为登记后台关闭的 Worker（被挪账户与过渡 Worker 正用这个端口的，等进行中的请求结束；之后写 `IP 池固定分配：已关闭不在固定端口上的 Worker，下次启动用固定端口`）。没有要撤回的账号、没有要关的 Worker 时不写 |
| `IP 池坏 IP 过多，已停止自动换 IP，请手动处理` | 记下这个端口后 30 分钟内坏掉的个数超过上限；或再自动换会让能用的端口不到一半（带 `能用的端口不到一半：再自动换只剩 k/N 个`，k 为自动换之后还能用的端口数（没有停用、不在冷却、没被其他进程占用），N 为参与计算的端口数（端口段里除去被其他进程占用、没有停用也不在冷却的端口；有这样的端口时带 `另有 M 个被其他进程占用、不计入`）；N 不到 2 时不按这一条，写“没有可挪的端口”）；或有可挪的端口、但这个端口上有 30 分钟内刚被自动换 IP 挪过来的账户（带 `换过的新 IP 又坏了：这个端口上 k 个账户是 30 分钟内自动换 IP 挪过来的…`；手动换 IP、重新平均分配挪过去的不算）；或有可挪的端口、但 30 分钟内所在端口坏掉的账户超过走 IP 池的账户的一半（带 `IP 坏掉的账户超过一半：30 分钟内 k/N 个账户所在的端口坏了…`，只有 1 个账户时不按这一条）。后两条针对账户少的部署（代理商整体故障时同时出错的端口不到整体故障保护的 5 个、也到不了上限）：停止自动换（持久 WARN），这个端口与之后坏掉的端口按原规则暂停（`IP 池固定端口暂停使用`）、等手动“换 IP”；已经自动换过的不撤回。停止状态（时间、计数、原因、触发停止的端口与停止之后又坏的端口）写盘、跨重启保留，只有管理页“恢复自动换 IP”解除；状态接口 `proxy_pool.fixed.auto.halted` 为 `true`、`halted_reason` 为 `limit`、`half`、`chain` 或 `accounts`，侧栏与设置页醒目提示 |
| `IP 池自动换 IP 已停止（坏 IP 过多），这个端口按暂停处理` | 停止之后又坏的端口（INFO，不持久）：`停止后又坏` 为停止之后又坏、按暂停处理的端口数（不含触发停止的那一个，它冷却到期后再坏也不算；即状态里的 `skipped`） |
| `IP 池固定端口没有自动换 IP：没有可挪的端口…` | 其余端口都暂停或停用：不挪、不停用、计入窗口，这个端口按原规则暂停（持久 WARN）；冷却到期后再坏、届时有了目标时照常自动换（同一端口窗口内只算一个） |
| `IP 池自动换坏 IP 仍处于停止状态…` | 启动时第一次生效、上限大于 0、读回的状态已停止时提醒一次（动态写“坏会话”“恢复自动换会话”） |
| `IP 池已恢复自动换坏 IP（管理页）` | 管理页点“恢复自动换 IP”（动态为“恢复自动换会话”，行文为 `IP 池已恢复自动换坏会话（管理页）`）：清除停止状态与 30 分钟计数（连同连锁与按账户的记录；持久行），`停止后又坏` 同上；此刻暂停的端口不补做自动换，动态下此刻连不通的账户不立刻换（它的 Worker 再启动失败时按新的计数自动换）。没有停止时不写 |
| `IP 池自动换坏 IP 设置已更新并立即生效` | 管理页或手改 `.env` 后热更新改了上限；改小不撤回已经换过的，停止状态不随改值解除 |
| `IP 池换会话 \| … \| 原因=连续 2 次出口连不通，固定会话自动换会话（30 分钟内第 k 个，上限 N）` | 动态固定会话下的自动换会话（与非固定的动态模式相同：30 分钟内 2 次出口连不通、距上次换会话至少 10 分钟；`k` 为记下这个会话后窗口内的个数：按会话计数，同一会话只算一个）。上限为 0 时不换，照旧写 `IP 池固定会话不换会话 \| … \| 代理商恢复这个会话前…` |
| `IP 池坏会话过多，已停止自动换会话，请手动处理` / `IP 池固定会话不换会话 \| … \| 已停止自动换会话（坏会话过多）…` | 动态固定会话下 30 分钟内连不通的会话超过上限、这个账户 30 分钟内自动换出的新会话又连不通（带 `换出的新会话又连不通：…`；10 分钟的最短间隔让一个账户 30 分钟内最多 3 个坏会话，只看个数时同一账户反复连不通到不了上限），或会话连不通的账户超过走 IP 池的账户的一半（带 `连不通的账户超过一半：30 分钟内 k/N 个账户的会话连不通…`，只有 1 个账户时不按这一条）：停止自动换（持久 WARN）；之后连不通的账户不换会话（同一账户 30 分钟一次），设置页列出这些账户，可以手动换会话 |
| `IP 池固定会话手动换会话` | 管理页给账户“换会话”（账户标签，持久行）：`关闭 Worker` 为登记后台关闭的、用旧会话的 Worker（服务停止时为 0）；不计入自动换的计数。关闭后写 `IP 池固定会话已换会话：已关闭用旧会话的 Worker，下次启动用新会话`，关闭出错写 WARN `IP 池换会话后关闭 Worker 出错` |
| `IP 池端口段变化，固定分配只挪段外的账户` | 端口段改了、有账户的端口已不在新段里：只把这些账户挪到账户最少的端口（各写一行 `IP 池固定分配换端口 \| … \| 原因=端口段变化`）；扩大端口段时没有这一行 |
| `IP 池固定端口暂停使用` / `IP 池固定端口恢复使用` | 有固定账户的端口进入暂停（冷却中，或被其他进程占用：`下次检查` 为探测锁是否释放的时间）与解除（`暂停` 为持续时长）；暂停期间这个端口上的账户状态为 `proxy_paused`（“IP 暂停”），不参与调度、不启动 Worker，不换端口、不走默认代理、不直连。每次转换一行（持久） |
| `IP 池固定端口暂停使用，不分配` / `IP 池固定分配没有可用的端口（全部暂停使用），不分配` | 这次申请（Worker、登录、验证、导入）因固定端口暂停被拒；新账户登录或导入时所有端口都暂停或被其他进程占用 |
| `IP 池分配 \| … \| 来源=固定` | 见上表 `IP 池分配` 的来源说明 |
| `WAA Worker 不启动：IP 池固定端口暂停使用` | Worker 拿到启动名额之后端口才暂停（预检之后的竞态）：名额立即让出，不算容量已满、不记预热失败；预检时就暂停的不写这一行。预热、替补、补充池预热与后台扩容（含补充池）都按跳过处理，不写 `WAA Worker 后台扩容失败` 等失败 WARN |
| `新账户自动处理暂缓 \| 原因=IP 池固定端口暂停使用` | 新账户自动处理（含“处理现有停用账户”）验证时账户的固定端口暂停使用：不记为出错、不计重试次数、不写停用原因，放回队列，`下次` 之后（冷却的恢复时间，至少 2 分钟后）再处理；前面另有一行 `账户验证失败 \| 错误=这个账户的固定端口 N 暂停使用…` |
| `IP 池端口冷却：固定分配不换端口，这个端口上的账户暂停使用到恢复` | 没有自动换时（上限为 0、已停止自动换、没有可挪的端口）固定分配下的端口冷却回调（替代“撤回逐级冷却并换端口重启 Worker”，同条件才写；自动换了 IP 时写上面的 `IP 池端口冷却：固定分配已自动换 IP…`）：撤回账号与坏号同上；`关闭过渡 Worker` 为登记后台关闭的、固定端口不是这个端口的 Worker（下次启动回到自己的固定端口）；固定在这个端口上的账户不重启，暂停到恢复 |
| `IP 池固定分配：已关闭不在固定端口上的 Worker，下次启动用固定端口` / `IP 池固定分配调整后关闭 Worker 出错` | 冷却回调与“换 IP”登记的后台关闭的结果（账户标签） |
| `IP 池固定分配已重新平均` | 管理页“重新平均分配”：`挪动` 为换了端口的账户（各写一行 `IP 池固定分配换端口 \| … \| 原因=重新平均分配`），`清理` 为删掉的已不在账户池的记录（服务停止时不清理），`运行中的浏览器` 为被挪账户里有运行中 Worker 的（不重启，关闭后改用新端口） |
| `IP 池固定端口换 IP` / `IP 池固定端口恢复分配` | 管理页“换 IP”：这个端口上的账户挪到 `挪到` 列出的端口（超过 10 个加“等”），端口停用；`重启 Worker` 为登记后台关闭的、正用旧端口服务的 Worker（包括固定端口已在别处、还在这个端口上运行的过渡 Worker；它们的登录与验证此后改用固定端口，不再跟着走这个端口）。“恢复”让停用的端口重新参与分配（不挪任何账户） |
| `IP 池固定会话不换会话` | 动态 IP 开启固定会话、`PROXY_POOL_FIXED_AUTO_REPLACE` 为 0 时达到换会话条件（连续出口连不通）但不换（行末 `代理商恢复这个会话前…`；已停止自动换时的那种结尾见上文 `IP 池坏会话过多…`）；同一账户 30 分钟最多一行 |
| `IP 池端口段与账户固定代理或 PROXY 重叠，固定分配照常使用这些端口…` | 固定分配下外部占用的端口照常分配（与它们共用 IP），端口集合或账户数变化时记一次 |
| `IP 池换了代理商或子账号，固定分配按端口号保留…` | `PROXY_POOL_URL` 的主机或用户名变了：分配表不动，冷却与暂停记录清空后按新的记录重算 |
| `IP 池固定分配记录读取失败…` / `IP 池固定分配记录写入失败…` | `runtime/proxy-pool-fixed.json` 坏了或版本不认识：改名保留（文件名在日志里），按账户上次用的端口重新分配；改名也失败时这次运行不写分配记录。写入失败时保持未写状态，下次变化再写 |

固定分配下 keepWarm 补登记释放暂停账户的驻留 Worker，原因写 `IP 池端口暂停 <n>`（见[不可调度驻留 Worker 的释放](#不可调度驻留-worker-的释放)里 `WAA Worker 补登记释放` 一行）。

## 多服务器

多服务器（主控与节点，`CLUSTER_MODE`）的日志用 `service` 来源，不写服务器上的绝对路径与节点令牌。启动时按 `runtime/cluster/` 下的身份文件（节点的 `node.json`、主控的 `state.json`）与 `CLUSTER_MODE` 判定模式：有 `node.json` 时不论 `CLUSTER_MODE` 是什么都按节点（`node.json` 的权限宽于 0600 时先改为 0600）；没有 `node.json`、`CLUSTER_MODE` 没有设置或为 `off` 时按单机运行（集群模式关闭），启动时只尝试读这两个文件（只读，不建目录、不改权限），没有这两个文件时不写任何多服务器的日志，其余日志与没有多服务器时逐字相同。判定的提示在无效配置项的 WARN 之后写（不进控制台丢弃队列）。

```text
WARN  service  集群：这台曾以主控模式运行，现按单机运行 | 主控=c-3f9a1c0e7b2d4a68
```

以主控启动（`CLUSTER_MODE=controller`，见 README“多服务器（预览）”）时先写判定与权限修正的提示，装配好初始生成服务、开始监听之前登记一次归属表（`runtime/cluster/accounts.json` 与 `ports.json`），再写主控的启动行：第一次开启或关闭之后重新开启时为“已收编本机账户”，其余为“主控模式”（补登记了账户时前面另有一行）。之后目录扫描放进来的新账户、管理页添加与导入的账户、删除的账户约 1 秒后合并写一次归属表（每分钟另检查一次，没有变化时不写，进程退出时最后写一次），写成功时不写日志。下面是第一次开启与之后每次启动各自的那一行：

```text
INFO  service  集群主控：已收编本机账户 | 主控=c-3f9a1c0e7b2d4a68 | 账户=4 | 端口=3
INFO  service  集群主控：主控模式 | 主控=c-3f9a1c0e7b2d4a68 | 本机账户=4 | 节点=0
```

单机与主控之间不用重启也能切换：管理页每次保存设置（`PUT /api/config`）之后按 `.env` 里的 `CLUSTER_MODE` 热切换（`.env` 读不出来或这一项取值无效时不切换）。单机运行时改成 `controller` 再保存，与以主控启动一样写权限修正的提示与主控的那一行（收编或“主控模式”）；主控运行时改成 `off` 再保存，或调用多服务器设置接口 `PUT /api/cluster/settings {"mode":"off"}`（接口只改 `.env` 里的这一行，写“多服务器设置已保存”），关闭主控模式。热开启与以主控启动的区别只在开始的提示：没有判定的提示，不能开启时写一行“不能开启主控模式”并保持单机。设置接口也能逐项修改主控的容量参数与浏览器优先级（`CLUSTER_BROWSERS_PER_CORE` 等四个键，没写的字段不改），每个改了的键写一行“多服务器设置已保存”（取值与 `.env` 里相同时不写）；同一个请求里还关闭主控模式时，这几行在 `CLUSTER_MODE=off` 那一行之前。下面是改一个容量键的一行与用设置接口关闭的两行：

```text
INFO  service  多服务器设置已保存 | CLUSTER_BROWSER_NICE=7
INFO  service  多服务器设置已保存 | CLUSTER_MODE=off
INFO  service  集群主控：已关闭主控模式，按单机运行 | 主控=c-3f9a1c0e7b2d4a68
```

| 日志 | 含义 |
| --- | --- |
| `集群：这台曾以主控模式运行，现按单机运行 \| 主控=<主控 ID 或 未知>` | 集群模式关闭时启动，`runtime/cluster/state.json` 还在、但没有记下关闭主控模式的时刻（多半是直接改了 `.env` 里的 `CLUSTER_MODE` 或删掉了这一行之后重启，没有经过保存设置或设置接口关闭），或读不出来（`主控=未知`）；`CLUSTER_MODE` 取值无效且 `state.json` 读不出来时同样写这一行（另有一行 `配置项取值无效`）。进程按单机运行，`runtime/cluster/` 里的文件原样留着，每次启动都写这一行 |
| `集群：CLUSTER_MODE 取值无效，按主控身份文件以主控模式启动 \| 原值=<值>` | `CLUSTER_MODE` 取值无效（另有一行 `配置项取值无效`），`runtime/cluster/state.json` 读得出来、主控模式没有关闭：按主控启动（关闭过的、`state.json` 读不出来的按单机运行）。改正 `.env` 里的取值后重启 |
| `集群文件权限过宽，已改为 0600 \| 文件=<名字>` | 以主控启动（或热开启）时 `runtime/cluster/` 下的文件（`state.json`、`accounts.json`、`ports.json`；节点为 `node.json`、`epochs.json`）的权限宽于 0600（含可执行位或组、其他人的任何权限）：已改为 0600，进程照常启动；服务器页摘要（`/api/cluster/summary`）的提示里同样列出。某个文件读不出来、拒绝启动或不能热开启时，读之前已经改掉的权限同样照改：以主控启动时这一行接在拒绝启动的错误后面（“判定提示：”之后），热开启时写在“不能开启主控模式”那一行之前 |
| `集群目录权限过宽，已改为 0700 \| 目录=<名字>` | 以主控启动（或热开启）时 `runtime/cluster/` 目录的权限宽于 0700：已改为 0700，同上 |
| `集群主控：已收编本机账户 \| 主控=<主控 ID> \| 账户=<N> \| 端口=<M>` | 以主控启动或保存设置时热开启，第一次开启（没有 `state.json`，新建主控 ID）或关闭之后重新开启：账户目录里的全部账户登记进归属表（本机、epoch 1），静态固定分配的端口段照抄进 `ports.json`（停用的端口带停用时刻）；`账户`、`端口` 为归属表里属于本机的账户数与端口数。这次登记写失败（见下面的“归属表写入失败”）时等到写成功才写这一行 |
| `集群主控：主控模式 \| 主控=<主控 ID> \| 本机账户=<N> \| 节点=<K>` | 以主控启动（或热开启）、不是收编：每次一行（热开启而 `state.json` 没有记下关闭，多半是关闭时直接改了 `.env` 之后重启过）。`本机账户` 为归属表里属于本机的账户数（含目录已被手动删掉、记录还在的），`节点` 为节点数（还没有节点时为 0） |
| `集群主控：归属表已补登记本机账户 \| 账户=<N>` | 以主控启动（或热开启）时账户目录里有、归属表里没有记录的账户（如停服期间放进账户目录的）补登记了 N 个；写在“主控模式”那一行之前 |
| `集群主控：归属表写入失败，稍后重试 \| 错误=<错误>` | 归属表写入失败（磁盘满、目录只读等）：要登记与删除的记录都留着，约 1 秒后（有新的改动时）或下一分钟重试；同一个错误在写成功之前只写一次 |
| `集群主控：归属表上次没有写完，已按本机账户重新写好` | 两个归属表文件的分配版本不同（上次写到一半时进程被强杀或掉电）：启动时已按本机账户重新写成同一版本，摘要的提示里同样列出 |
| `集群主控：IP 池为静态、没有开启固定分配，加入节点之前请先开启固定分配（PROXY_POOL_FIXED=true）` | 以主控启动（或热开启）时 IP 池为静态而没有开启固定分配：多服务器只支持静态固定分配与动态 IP 池，`ports.json` 不记端口段；摘要的提示里同样列出 |
| `集群主控：账户目录名不能登记进归属表，已跳过 \| 原因=<原因>` | 有账户目录的名字不能当归属表的账户 ID（超过 200 字节、不是合法的 UTF-8、含反斜杠或控制字符：原因写作“含路径分隔符或控制字符”）：这些账户照常载入、不登记；每个进程只写一次，不写目录名 |
| `多服务器设置已保存 \| <键>=<值>` | 多服务器设置接口（`PUT /api/cluster/settings`）写好了 `.env`：每个改了的多服务器键一行（只改请求里写了的键，其余配置项与多服务器键按文件里的原值写回）。`键` 为 `CLUSTER_BROWSERS_PER_CORE`、`CLUSTER_BROWSER_MEM_GB`、`CLUSTER_MEM_RESERVE_GB`、`CLUSTER_BROWSER_NICE`（按这个顺序，`值` 为写进 `.env` 的规范写法，如 `CLUSTER_BROWSER_NICE=7`；取值与文件里相同时不写这一行）或 `CLUSTER_MODE`（最后一行，如 `CLUSTER_MODE=off`；`.env` 里的模式写错了、请求连同 `controller` 一起提交时为 `CLUSTER_MODE=controller`）；紧接着热切换（关闭时为下一行） |
| `集群主控：已关闭主控模式，按单机运行 \| 主控=<主控 ID>` | 用设置接口或手动把 `.env` 改为 `off`（或删掉这一行）再保存设置：主控模式关闭，按单机运行，登记协程最后写一次归属表，`state.json` 记下关闭的时刻（之后以单机启动不再提示“曾以主控模式运行”）；`runtime/cluster/` 原样留着，再开启时沿用原来的主控 ID 与记录（重新收编） |
| `集群主控：主控身份文件写入失败 \| 错误=<错误>` | 关闭主控模式时 `state.json` 写不进去（磁盘满、目录只读等）：照样关闭，但没有记下关闭的时刻，之后以单机启动时会提示“曾以主控模式运行”。改节点记录（如上次停在装机中的节点改为装机失败）时写不进去同样写这一行：内存里照样改，下一次写入时一起写进文件 |
| `集群主控：还有节点持有账户，不能改回 off，已保持主控模式` | 手动把 `.env` 改为 `off` 再保存设置时，归属表里还有属于节点的账户：保持主控模式（设置接口同样拒绝，409 `cluster_nodes_hold_accounts`）；每次这样保存都写一行。当前版本还没有节点，不会出现 |
| `集群：不能开启主控模式 \| 原因=<原因>` | 单机运行时把 `.env` 改为 `controller` 再保存设置，但不能开启：不是 Linux、当前或保存的账户目录（`AISTUDIO_AUTH_STATES`）不是单个目录，或 `runtime/cluster/` 下的文件读不出来、写不进去（原因写明是哪个文件）。保持单机，不改任何文件的内容（读不出来的文件原样留着；读之前已经把过宽的权限改为 0600/0700 的，这一行之前另有权限修正的提示）；改正之后再保存一次 |
| `集群：CLUSTER_MODE=node 只能由主控装机写入，本机保持<单机\|主控>模式 \| CLUSTER_MODE=node \| 重启后会以惰性节点启动、不提供服务，请改回原来的值` | 单机或主控运行时 `.env` 里写了 `CLUSTER_MODE=node` 再保存设置：不切换（节点只能由主控装机写入）；每个进程按当前模式只写一次。不改回的话下次重启按节点判定（没有 `node.json` 时为缺少节点身份、永久惰性的节点：公开 API 回 503、不启动生成服务） |
| `集群主控：新装配的生成服务没有接上入口守卫 \| 原因=<原因>` | 启动生成服务的装配在单机时开始、换上时已热开启主控模式，而这次装配用的账户目录不是单个目录：这个实例没有主控的入口守卫（目录扫描与删除不登记），下一次启动生成服务按主控装配时会因账户目录报错。改正账户目录后重启生成服务 |

主控登记了节点（在服务器页添加服务器，或用接口 `POST /api/cluster/nodes`：先探测并确认主机密钥的指纹、再按步骤装机，见下面的装机日志与 README“多服务器（预览）”）时，以主控启动或热开启时按 `runtime/cluster/state.json` 里的节点记录连接每台装好的节点（经 SSH，只用主控密钥），每 5 秒查询一次节点状态（协议版本、程序版本、惰性原因、机器指标等），算出节点的状态（连接中、就绪、疑似失联、失联、重启中……）与服务器页的告警，进入下表的状态时写一行（同一个状态里不重复写；节点报的取值不合规时不写进日志，服务器页告警 `node_bad_status`）。同时检查 `runtime/cluster/` 下节点用到的目录与文件（`secrets/` 与其中的主控密钥、节点秘密，`known_hosts`，`nodes/` 与各节点的 `provision.json`，`bundles/`，`audit.jsonl`）的权限，宽了改回并写上面的权限修正提示（名字为 `runtime/cluster/` 下的相对路径，如 `文件=secrets/nodes/n-0a1b2c3d.json`）；没有添加过节点的主控没有这些文件。关闭主控模式或进程退出时先停下到节点的连接与查询，再写最后一次归属表；节点记录留在 `state.json`，再开启时重新连接。日志按节点名称称呼节点，不写地址。下面是一台节点失联又恢复的三行：

```text
WARN  service  集群：节点 n1 疑似失联 | 状态查询连续 3 次失败
WARN  service  集群：节点 n1 失联 | 已 90 秒没有回应
INFO  service  集群：节点 n1 恢复连接
```

添加一台服务器（第一次添加，主控还没有密钥）到装完的三行：

```text
INFO  service  集群主控：已生成主控密钥 | 指纹=SHA256:N7vQpX2c9kTbW4mH1sLz8yR6dF0gJ5aE3uC7iO2nYq8
INFO  service  集群主控：开始装机 | 节点=n1（n-0a1b2c3d）
INFO  service  集群主控：装机完成，节点就绪 | 节点=n1 | 用时=412s | 容量=12
```

| 日志 | 含义 |
| --- | --- |
| `集群主控：已生成主控密钥 \| 指纹=<指纹>` | 第一次添加服务器（添加请求通过了指纹确认等检查）时生成主控密钥（`runtime/cluster/secrets/controller_ed25519` 与 `.pub`，0600，目录 0700）：`指纹` 为公钥的 `SHA256:` 指纹（公开的，与服务器页显示的相同）。从没添加过节点的主控没有这个密钥，也没有 `secrets/` |
| `集群主控：开始装机 \| 节点=<名称>（<节点 ID>）` | 添加服务器的请求通过了检查（指纹两步确认、地址不是主控自己、明文确认等），主机密钥已钉进 `runtime/cluster/known_hosts`，装机在后台开始（接口回 202）；重试或重新授权（`POST /api/cluster/nodes/<节点 ID>/provision/retry`）时同样写一行。之后每一步的进度在 `runtime/cluster/nodes/<节点 ID>/provision.json`，结束时为下面的“装机完成”或“装机失败” |
| `集群主控：装机失败 \| 节点=<名称> \| 步骤=<步骤> \| 原因=<原因>` | 装机的一步失败（`步骤` 为 `probe`、`login` … `env-parity` 之一，原因不带密码、令牌与绝对路径，如 `认证失败`、`root 装机脚本在“apt-update”失败（退出码 100）`）：节点改为装机失败，root 或 sudo 密码已清零（失败的是要用 root 的那一步时，重试要重新输入密码）。装机进行中关闭主控模式或进程退出时，正在跑的那一步记为被中断（`原因=装机被中断（主控重启或关闭了主控模式），请重试`）。以主控启动或热开启时，上次停在装机中的节点（主控被强杀等）同样改为装机失败，`原因=中断：主控重启或关闭了主控模式`（停下之前已经失败的为那一步的原因），`provision.json` 里那一步记为被中断（步骤都做完了、还没来得及改成就绪时为最后一步 `env-parity`）。之后在服务器页重试 |
| `集群主控：装机完成，节点就绪 \| 节点=<名称> \| 用时=<N>s \| 容量=<C>` | 装机的最后一步完成：节点就绪（0 个账户，等 C4 起分配），开始每 5 秒查询它的状态。`用时` 为这一次装机（或重试）的秒数，`容量` 为节点能同时运行的浏览器数（有覆盖值时为覆盖值，否则按节点的核数与内存算） |
| `集群：审计日志写入失败 \| 错误=<错误>` | 审计日志 `runtime/cluster/audit.jsonl` 写不进去（磁盘满、目录只读等；错误不带绝对路径）：操作照常进行，同一个错误只写一次。审计日志每次添加、重试、重新授权、装机结束、重启、删除、显示直连管理地址、改容量覆盖值、保存多服务器设置、手动同步设置与查看节点时 GET 之外的每个请求（动作 `nodeview.<方法>`，不常见的方法写成 `nodeview.OTHER`，另带接口的路由与状态码）各一行（JSON：时刻、来源 IP、动作、节点、结果、错误码），不含任何密码与令牌 |
| `集群：节点 <名称> 的主机密钥已重新确认 \| 旧=<指纹> \| 新=<指纹>` | 节点的主机密钥变了（上面的“主机密钥与登记的不同”）之后，在服务器页重新探测、填写从服务商控制台看到的预期指纹并输入 root 密码重新确认：新的主机密钥钉进 `known_hosts`，root 的几步重新跑一遍；两个指纹都是公开的，审计另记一行 `node.repin`。重新确认之后那一次装机没装成（例如密码输错）时，再重试只要密码；再确认的还是同一个指纹时不再写这一行 |
| `集群：节点 <名称> 疑似失联 \| <原因>` | 节点进入疑似失联：`原因` 为 `保活连续 3 次失败`（SSH 控制连接的保活连续 3 次没有回应）、`状态查询连续 3 次失败`（含连不上）或 `连接断开`（SSH 控制连接断开，自动重连）；之后连续 2 次状态查询成功才回到就绪。重启节点进程期间不写 |
| `集群：节点 <名称> 失联 \| 已 <N> 秒没有回应` | 90 秒没有成功的状态查询（重启节点进程期间不算，重启结束之后重新计时） |
| `集群：节点 <名称> 恢复连接` | 疑似失联或失联之后连续 2 次状态查询成功，回到就绪（或惰性） |
| `集群：节点 <名称> 的主机密钥与登记的不同，已拒绝连接 \| 要在服务器页重新确认指纹` | 连接节点时 SSH 主机密钥与添加时钉住的不同（重装了系统，或连到了别的机器）：不再连接，等在服务器页重新确认指纹 |
| `集群：节点 <名称> 协议主版本不同，不再对接 \| 节点=<版本> \| 主控=<版本>` | 节点报的集群协议主版本与主控不同，或节点对状态查询回 409 `proto_mismatch`（这时版本取自节点的说明；写法不对或取不到时为 `节点=未知`）：协议不兼容，不再对接（算联系上了，不算失联） |
| `集群：节点 <名称> 时钟偏差 <N> 秒` | 节点时钟与主控的偏差（按状态查询往返时间的一半校正，节点快为正；<N> 为整秒，绝对值向上取整）超过 2 秒：每次越过 2 秒写一次，越过之后偏差降到 1.5 秒及以内才算回来（测量有几十毫秒的抖动，在 2 秒上下来回时不重复写）；超过 30 秒时服务器页另标“不分配”（同样降到 29.5 秒及以内才取消） |
| `集群：节点 <名称> 运行的程序与下发的不同 \| 节点=<前 12 位> \| 下发=<前 12 位>` | 节点报的程序 sha256 与装机时下发的不同（节点上的程序被换过）：每次变得不同时写一次 |
| `集群：节点 <名称> 处于惰性，不能接管账户 \| 原因=<中文原因>` | 节点报永久惰性（原因为节点身份存在但模式不是 node、缺少节点身份、节点身份文件无效或 epoch 表读不出来，节点报了不认识的原因时为 `未知`）：进入时写一次，经过疑似失联、失联恢复为同一个原因时不再写 |
| `集群：节点 <名称> 拒绝了主控密钥 \| 主控的 IP 变了或密钥被删，请在服务器页重新授权` | 连接节点时公钥认证被拒（主控的公网 IP 不在节点上主控密钥的 `from=` 里，或密钥行被删了）：不再连接，等在服务器页用 root 密码重新授权 |

节点接口的重启与删除（`POST /api/cluster/nodes/<节点 ID>/restart`、`DELETE /api/cluster/nodes/<节点 ID>`，都在后台进行，进度在节点行的 `op`）结束时各写一行；失败的重启与删除不写日志，原因记进节点行的 `op.error` 与审计日志。删除一台装好的节点与重启一次的两行：

```text
INFO  service  集群：已重启节点进程 | 节点=n1
INFO  service  集群：已删除节点 | 节点=n1（n-0a1b2c3d） | 节点上清理=已清理
```

| 日志 | 含义 |
| --- | --- |
| `集群：已重启节点进程 \| 节点=<名称>` | 重启节点进程的操作完成：节点上 `./start.sh restart` 成功（经分发器 `cluster-ctl restart`，start.sh 在节点上自己的会话里跑完），之后状态查询看到节点进程的启动时刻前移（重启了）。重启期间节点显示“重启中”，不写疑似失联与失联；10 分钟内没有看到重启、或 start.sh 失败时操作记为失败，不写这一行 |
| `集群：已删除节点 \| 节点=<名称>（<节点 ID>） \| 节点上清理=<情形>` | 删除节点完成（节点上还有账户，或要清掉节点上的数据、安装目录里可能有数据而还没有查到账户数时，接口回 409，不删）：本机的节点记录、节点秘密（`secrets/nodes/<节点 ID>.json`）、`known_hosts` 里这一行与 `nodes/<节点 ID>/` 都已删掉。`情形` 为 `已清理`（在节点上依次 `stop`、`disable`、`wipe` 删掉账户、运行数据与 `.env`，`revoke-self` 撤销主控密钥；程序包还没装上的节点只做后两步）、`已停用并撤销密钥，保留了数据`（`?wipe=0`：不删节点上的数据）、`已撤销密钥，保留了数据`（`?wipe=0`，程序包还没装上的节点：只 `revoke-self`，不 `stop`、`disable`）或 `装机没有装上密钥，未清理`（主控密钥没有装进节点，只删本机的记录；root 装机脚本做过的其余改动留在节点上）。在节点上清理失败（连不上等）时不删，节点恢复原来的状态，页面提供强制删除 |
| `集群：强制删除了连不上的节点，节点上可能仍有主控公钥与账户数据 \| 节点=<名称>（<节点 ID>）` | 装过主控密钥的节点用 `?force=1` 删除（在节点上清理失败之后）：只删本机的记录、秘密、`known_hosts` 里这一行与 `nodes/<节点 ID>/`，节点上的主控公钥、程序与数据都没动，要自己到节点上处理 |

主控的设置同步到节点（见 README“多服务器（预览）”的“容量与设置同步”）：管理页每次保存设置、多服务器设置接口每次写了 `.env` 之后 2 秒（这期间再保存从最后一次重新算），主控按 `.env` 读出自己的设置，经 SSH 隧道读每台节点的设置（节点的 `GET /api/config`），节点自己的监听地址、公开 API 密钥与账户目录不动，各号池的 Worker 上限按这台节点的容量缩放，有改了的设置才写回节点（`PUT /api/config`，节点照常热更新或提示要重启）。改容量覆盖值时立即同步那一台；节点进程重启或重新连上时同步一次（每台每 30 秒至多一次）；装机的 `connect` 一步同步一次（结果只记在那一步的输出与警告里，不写下面两行）；`POST /api/cluster/settings/sync` 立即同步全部（同步进行，回答每台的结果，写审计 `settings.sync`）。装机中、删除中的节点不同步；自动同步跳过没有连着的节点（重新连上时同步）、还没有读到管理令牌的节点（装机重试到 `connect` 一步时同步）与节点 ID 还没有核对过的节点（轮询协程还没有收到状态、节点拒绝了状态查询而没有状态，或状态里的节点 ID 与登记的不同：节点 ID 相符的状态回来时同步），手动同步把它们记为失败。浏览器优先级（`CLUSTER_BROWSER_NICE`）另经节点内部接口 `node-settings` 下发（连上时、节点状态里回显的值与期望不同时、改了这个键时），不写日志。这两行只写节点名称、个数与原因：设置的取值、节点回答的原文、地址、令牌与代理凭据都不进日志（改了哪些键在同步结果与节点详情里，也只有键名）。一次同步改了一台、另一台连不上的两行：

```text
WARN  service  集群：节点 n2 设置同步失败 | 原因=现在连不上
INFO  service  集群：设置已同步到节点 | 成功=1 | 失败=1 | 需要重启=0
```

| 日志 | 含义 |
| --- | --- |
| `集群：设置已同步到节点 \| 成功=<N> \| 失败=<N> \| 需要重启=<N>` | 一次设置同步结束：`成功` 为同步成功的节点数（含没有要改的），`失败` 为失败的（每台另有下一行），`需要重启` 为成功而节点说要重启进程才生效的（改了 `PROXY`、`WAA_BACKEND` 这类要重建生成服务的设置，节点行与详情里提示，在服务器页逐台重启节点进程）。改了至少一台、失败了至少一台或手动同步时才写；读过都没有要改的不写 |
| `集群：节点 <名称> 设置同步失败 \| 原因=<原因>` | 这一台节点同步失败（之后按上一行计入 `失败`）：`原因` 为 `现在连不上`（手动同步时节点没有连着）、`读节点的设置失败：…`、`改节点的设置失败：节点回答 HTTP <状态码>（<错误码>）`、`节点的管理令牌不符（已重新读取，仍被拒绝）`（节点拒绝管理令牌时主控经分发器 `read-admin-token` 重新读一次再试，还是被拒）、`还没有读到节点的管理令牌（装机没有完成）`、`还没有收到节点的状态（节点 ID 没有核对）`、`节点的协议主版本不同，拒绝了状态查询（节点 ID 没有核对）`（节点对状态查询回了 409 `proto_mismatch`）、`节点登记的主控 ID 与本机不同，拒绝了状态查询（节点 ID 没有核对）`（回了 409 `controller_mismatch`）、`节点报的节点 ID 与登记的不同`、`同步超过 30 秒没有完成` 等；不带节点回答的原文。节点在下一次保存、重新连上或手动同步时再同步 |

节点（有 `runtime/cluster/node.json`，或 `CLUSTER_MODE=node`；节点只由主控装机写入，见 README“多服务器（预览）”）不论身份是否有效都照常启动、不退出（与主控相同，只是不是 Linux 或 `AISTUDIO_AUTH_STATES` 不是单个目录时拒绝启动并说明原因）：先以空账户目录 `runtime/cluster/empty-auth` 装配一个惰性实例（`运行时装配 | 2/3 | … | 账户=0`），写判定与准备的提示，再写节点的那一行。等主控认领之前不启动生成服务：进程启动时不写 `自动启动生成服务`（`AUTO_START` 在认领之后才生效），管理页“启动服务”回 409 `cluster_unclaimed`（`集群节点：等待主控分配，认领之后按 AUTO_START 启动`），永久惰性的节点（下表 L2～L5 的情形）回 409 `cluster_node_inert`（`集群节点：节点保持惰性，不会启动生成服务 \| 原因=<中文原因>`），都不设置“期望运行”，监督器不重试。公开 API 回 503（官方措辞 `The service is currently unavailable.`）并带响应头 `X-Cluster-Retryable: unclaimed`（永久惰性为 `inert`），`/health` 照常。节点上添加、Chrome 导入、删除与批量删除账户回 409 `cluster_node_managed`，管理页保存设置时不能改监听地址、公开 API 密钥与账户目录（409 `cluster_node_key_managed`，按 `.env` 里的值比较），其余设置照常热更新。

认领之后节点另装配一次真实账户目录的实例，所以节点每次启动有两段 `运行时装配`（`tools/diag_build.sh` 记为两次服务启动），`IP 池固定分配已开启（沿用分配表）` 也写两行（两次装配各一行）；`IP 池已更新` 只在第一次（惰性实例）写，真实实例的 IP 池设置相同。惰性实例里 IP 池开着集群约束、本机一个端口都没有：固定分配表里的端口都不归本机，但不逐个写 `IP 池固定端口暂停使用`（分到端口之后的第一次装配再按归属写），段外的固定条目也不挪进段内。认证文件状态记录 `auth-files.json` 在惰性实例装配之前改名暂存为 `auth-files.json.cluster-hold`（惰性实例不读也不写它，关闭时不写记录）。惰性实例的账户池是空的，IP 池记录 `runtime/proxy-pool.json` 不按账户池修剪：真实账户目录里 30 天以上没用过的账户的端口偏好与动态会话号留着（单机时修剪不在账户池里、30 天没用过的账户记录）。

```text
INFO  service  运行时装配 | 2/3 | WAA 后端=go | 账户=0
INFO  service  集群节点：等待主控分配 | 节点=n-0a1b
```

| 日志 | 含义 |
| --- | --- |
| `集群节点：等待主控分配 \| 节点=<节点 ID>` | 可认领的节点（身份有效、`CLUSTER_MODE=node`、epoch 表读得出来）装配好惰性实例，等主控认领 |
| `集群节点：节点身份存在但模式不是 node，已保持惰性 \| CLUSTER_MODE=<值>` | 有有效的 `node.json`，`CLUSTER_MODE` 却不是 `node`（没有设置时为 `<空>`）：永久保持惰性，不认领、不启动生成服务。多半是手动改了 `.env`；改回 `node` 后重启，或在主控重新装机 |
| `集群节点：缺少节点身份，已保持惰性 \| 请在主控重新装机或完成脱离集群` | `CLUSTER_MODE=node` 而没有 `node.json`：永久保持惰性 |
| `集群节点：节点身份文件无效，已保持惰性 \| 原因=<原因>` | `node.json` 读不出来或校验不过（原因只写哪个字段不对，不写令牌与取值）：永久保持惰性 |
| `集群节点：epoch 表读不出来，已保持惰性 \| 错误=<错误>` | `runtime/cluster/epochs.json` 读不出来（损坏、格式不对）：永久保持惰性，不认领、不清理 |
| `集群节点：管理监听不在回环地址，节点应只监听 127.0.0.1 \| 地址=<地址>` | 节点的 `LISTEN_ADDR` 不是回环地址：主控经本机隧道访问节点，节点应只监听 `127.0.0.1`；照常启动 |
| `集群节点：节点上修改 CLUSTER_MODE 不生效，保持节点模式 \| CLUSTER_MODE=<值>` | 节点上手动改了 `.env` 里的 `CLUSTER_MODE` 再保存设置（改成 `node` 与进程启动时的值以外的值）：不切换（节点的模式在进程里不变）；每个进程按取值只写一次，`.env` 里还是启动时的值（比如模式不是 node 的节点，启动时已写上面那一行）时保存不写。下次重启按改后的值判定（有 `node.json` 时为永久惰性的节点），请改回 `node` |
| `集群节点：惰性账户目录里有账户目录，已移到 stale \| 目录=<名字>` | 启动时 `runtime/cluster/empty-auth` 里有账户目录（惰性实例只装配空账户目录）：已移进 `runtime/cluster/stale/<名字>.0`（可认领的节点保留 7 天后清理，永久惰性的节点不清理）；点开头的条目不动 |
| `集群节点：惰性账户目录里的账户目录移不走 \| 目录=<名字> \| 错误=<错误>` | 同上，但没能移走：惰性实例会载入它（生成服务照样不启动），下次启动再试 |
| `集群节点：节点目录建不出来，这次启动不清扫惰性账户目录 \| 目录=<名字> \| 错误=<错误>` | 节点启动时建不出 `runtime/cluster`（目录名写作 `cluster`）或 `runtime/cluster/empty-auth`，比如同名的普通文件占着位置：照常启动（生成服务照样不启动），这次不清扫惰性账户目录。移走占位的文件（或改正目录的属主与权限）后重启 |
| `集群节点：清理过期的迁出与认领目录失败 \| 错误=<错误>` | 可认领的节点启动时与之后每天一次清理保留期（7 天）已过的迁出与认领移走的目录，删不掉时写这一行，下次照常再试 |
| `集群节点：内部接口令牌不符，已拒绝 \| 来源=<IP>` | 节点内部接口收到令牌不符的请求：只写来源 IP，不写令牌；每分钟至多一行 |
| `集群节点：认证文件状态记录暂存失败，这次启动不对照停服期间重新上传的认证文件 \| 错误=<错误>` | 节点启动时把 `auth-files.json` 改名为 `auth-files.json.cluster-hold` 失败：照常启动，惰性实例会读掉这份记录，这一次启动不对照服务停止期间重新上传的认证文件（见[重新上传认证文件](#重新上传认证文件)） |

节点启动时 `runtime/cluster` 与 `empty-auth` 的权限宽于 0700、`node.json` 或 `epochs.json` 的宽于 0600 时同样改回，写上面的 `集群目录权限过宽…` / `集群文件权限过宽…` 两行（写在判定的提示里）。

节点的管理监听就绪时，登录地址那一行不带令牌（集群模式关闭与主控照旧写 `管理页面登录地址（打开一次后浏览器记住登录；令牌保存在 .admin-token）| http://<地址>/?admin_token=<令牌>`）：经主控查看节点时能看到节点的运行日志，令牌只在主控的服务器页显示。节点的管理页登录 Cookie 名为 `aistudio2api_admin_<节点 ID>`（身份缺失或无效的节点沿用 `aistudio2api_admin`），同一个主机名上不会与主控的登录混在一起（Cookie 不按端口区分）。

主控经节点内部接口 `POST /internal/cluster/v1/node-settings {"browser_nice":N}`（0～19）下发浏览器的 nice（主控的 `CLUSTER_BROWSER_NICE`）。节点只把它记在内存里、在状态查询里回显（节点重启之后等主控再发），值变了写一行；之后每 30 秒（收到新值时立即）把本进程的 Camoufox 子孙进程（`camoufox-bin` 与它起的内容进程，按 `argv[0]` 在 `<程序目录>/runtime/camoufox/` 下认，与 `start.sh` 认残留进程的规则相同）的每个线程的 nice 调到这个值：只往大调（降低浏览器的优先级），已经不小于它的线程不动，从不往小调。还没收到这个值时不调整、不扫进程。

```text
INFO  service  管理页面登录地址：在主控的服务器页用“显示直连管理地址”获取（令牌保存在 .admin-token）
INFO  service  集群节点：浏览器优先级已更新 | nice=5
```

| 日志 | 含义 |
| --- | --- |
| `管理页面登录地址：在主控的服务器页用“显示直连管理地址”获取（令牌保存在 <路径>）` | 节点模式下管理监听就绪时写这一行，替代带令牌的登录地址（身份缺失或无效的节点同样）；令牌仍保存在程序目录的 `.admin-token`。集群模式关闭与主控不写这一行 |
| `集群节点：浏览器优先级已更新 \| nice=<N>` | 主控经 node-settings 下发了新的浏览器 nice（第一次收到也写，与原来相同时不写）：立即按它调整一遍，之后每 30 秒一遍。只往大调，所以改小之后已经调过的浏览器保持原来的 nice，之后启动的浏览器按新值 |
| `集群节点：调整浏览器优先级失败 \| 进程=<N> \| 错误=<错误>` | 一遍调整里有线程没调成：`进程` 为其中有线程没调成的 Camoufox 进程数（读不出进程列表时为 0），`错误` 为第一个错误（不带进程号与线程号）；扫描与调整之间退出的进程与线程不算。同一个错误每个进程只写一次，之后每 30 秒照常再试 |

认领由主控经节点内部接口发来（`POST /internal/cluster/v1/claim`，只接受本机回环地址的连接、带节点令牌；主控的这一侧在之后的版本）。第一次认领时节点先对账：账户目录里不归本机或本机 epoch 比主控的小（含没有 epoch 记录）的账户目录移进 `runtime/cluster/stale/<账户>.<本地 epoch>`，不联系上游、不载入它们，固定分配的条目随之释放；上次没做完的迁入补完或丢弃。再按认领设好本机拥有的端口，装配真实账户目录的实例（第二段 `运行时装配`），换上之后写“已认领”，按 `AUTO_START` 启动（与进程启动时的自动启动同样写 `自动启动生成服务 \| AUTO_START=true`，失败时写 `自动启动未成功…`），最后关闭惰性实例。认领只由进程退出打断；认领期间（对账、装配）在管理页按了停止的，认领照常完成，但不按 `AUTO_START` 启动。已认领的节点再收到认领时不重新装配、不移动文件：只重设本机端口、按 epoch 表与账户目录对照差异（epoch 记录还在、账户目录却不在的账户按缺少报告），分配版本变了写“已重新认领”，不再分配给本机的账户照常运行、写一行留待主控迁出；去掉的端口上的固定账户按 C1 的规则暂停（下表 `集群端口归属变化…` 与 `IP 池固定端口暂停使用 \| … \| 原因=端口不归本机（集群）…`），仍分配给本机的账户也一样。已认领的节点扫描不了账户目录时，再收到的认领回 500 `claim_failed`、什么都不改（不重设端口，节点照常运行；不写下表第一次认领的“认领失败，保持惰性”，运行中的目录扫描照常写 `账户目录扫描失败 \| 错误=<错误>`，来源 `auth`），这期间状态查询的分配摘要为空（与主控的一定不同）。认领进行中再来的认领回 409 `node_busy`，不写日志。下面是一次第一次认领（`x@example.com` 没有 epoch 记录）：

```text
WARN  auth     集群：认领时移走不属于本机的账户 | 账户=x@example.com | 本地 epoch=0 | 移到=runtime/cluster/stale/x@example.com.0
INFO  service  运行时装配 | 2/3 | WAA 后端=go | 账户=2
INFO  service  集群节点：已认领 | 账户=2 | 端口=0 | 分配版本=1
INFO  service  自动启动生成服务 | AUTO_START=true
```

| 日志 | 含义 |
| --- | --- |
| `集群节点：已认领 \| 账户=<N> \| 端口=<M> \| 分配版本=<V>` | 第一次认领换上了真实账户目录的实例：`账户` 为保留的账户数（epoch 对上的与本机 epoch 比主控新的），`端口` 为认领的已分配与备用端口数，`分配版本` 为主控归属表的分配版本；之后按 `AUTO_START` 启动。`端口=0` 时本机一个端口都没有：固定分配的账户照样按不归本机暂停使用，但不逐个写暂停那一行 |
| `集群节点：已重新认领 \| 账户=<N> \| 端口=<M> \| 分配版本=<V>` | 已认领（运行中）的节点收到分配版本变了的认领：只重设本机端口、对照差异，不移动文件、不重新装配；取值同上。同一分配版本再发（主控在两边的分配摘要不同期间会重发）不写 |
| `集群节点：运行中有不再分配给本机的账户，留待主控迁出 \| 账户=<N> \| 分配版本=<V>` | 运行中重新认领时，本机 epoch 表里 active、账户目录也在的账户不再分配给本机（或主控的 epoch 比本机新）：照常运行，在回答的 `unowned` 里报告，等主控迁出（之后的版本）；分配版本与这组账户都和上一次这一行相同时不再写。节点重启之后的认领才把它们移进 stale |
| `集群节点：认领失败，保持惰性 \| 错误=<错误>` | 第一次认领对账或装配真实实例失败（错误不带绝对路径；进程正在退出时为 `进程正在退出`）：节点保持惰性（账户目录覆盖与认证文件状态记录的暂存都恢复；已经移进 stale 的目录与设好的端口留着），认领回 500 `claim_failed`，主控可以再发。比如手动把 `.env` 的 `AISTUDIO_AUTH_STATES` 改成了别的目录：真实实例不装配（`集群：账户目录与入口守卫管辖的目录不一致`）。已认领的节点再收到认领时扫描不了账户目录也回 `claim_failed`，但不写这一行、照常运行（见上文） |
| `集群：认领时移走不属于本机的账户 \| 账户=<账户> \| 本地 epoch=<epoch> \| 移到=<目录>` | 第一次认领对账（来源 `auth`，本表以下 C1 的几行同样）：账户目录里的账户不归本机或本机的 epoch 比主控的小（没有记录时为 0）：不联系上游，移进 `runtime/cluster/stale/<账户>.<本地 epoch>`（重名加 `-2`……；保留 7 天后清理），epoch 记录删掉，固定分配的条目释放；分配给本机的同时在回答的 `missing` 里报告 |
| `集群：认领时移走的账户目录收尾没有完成 \| 账户=<账户> \| 错误=<错误>` | 同上，目录已经移走，之后同步目录或删掉跨设备复制后隐藏起来的原目录没有完成（隐藏的原目录由每天的清理删掉） |
| `集群：补完上次没做完的迁入 \| 账户=<账户> \| epoch=<epoch>` | 认领对账时 `auth/.incoming` 里有上次已提交（epoch 表已记为 active）、还没改名到位的迁入：改名到位，在回答的 `recovered` 里报告 |
| `集群：补完上次没做完的迁入时改名失败，留在迁入目录 \| 账户=<账户> \| epoch=<epoch> \| 错误=<错误>` | 同上，但账户目录里同名的路径已是完整的账户或残留：不覆盖，留在迁入目录 |
| `集群：补完上次没做完的迁入，收尾没有完成 \| 账户=<账户> \| epoch=<epoch> \| 错误=<错误>` | 同上，已经改名到位，之后同步目录没有完成 |
| `集群：丢弃上次没提交的迁入 \| 账户=<账户> \| epoch=<epoch>` | 认领对账时 `auth/.incoming` 里有上次没提交的迁入：删掉（固定分配的条目释放），在回答的 `discarded` 里报告 |
| `集群：丢弃上次没提交的迁入失败 \| 账户=<账户> \| epoch=<epoch> \| 错误=<错误>` | 同上，删不掉：留着，下次认领再试 |
| `集群：迁入目录里有不认识的条目，原样保留 \| 条目=<名字>` | `auth/.incoming` 里有名字不是 `<账户>.<epoch>` 的目录或不是目录的条目：不动 |
| `集群：账户目录未分配给本机，已暂存 \| 账户=<账户> \| 目录=<目录>` | 认领之后装配真实实例之前，或运行中目录扫描时，账户目录里有 epoch 表里没有 active 记录的账户（比如认领之后放进账户目录的）：移进 `auth/.staging/<账户>.<UTC 时刻>`，不载入；状态查询的 `staged` 里报告，由主控决定 |
| `集群：暂存不归本机的账户目录失败 \| 目录=<名字> \| 错误=<错误>` | 运行中目录扫描暂存失败：不载入，下一轮再试（装配之前暂存失败时这次装配失败，第一次认领回 `claim_failed`） |
| `集群：账户目录已暂存，收尾没有完成 \| 账户=<账户> \| 错误=<错误>` | 已暂存，之后同步目录没有完成 |
| `集群端口归属变化：本机不再拥有的端口上还有固定分配的账户，这些账户暂停使用、等主控迁移 \| 端口=<N> \| 账户=<M>` | 重新认领去掉了本机的端口（静态固定分配），去掉的端口上还有固定分配的账户：这些账户暂停使用（不换端口、不走默认代理），等主控迁移；仍分配给本机的账户也一样（只看端口）。之后每个端口另有一行下面的暂停 |
| `IP 池固定端口暂停使用 \| 端口=<端口> \| 原因=端口不归本机（集群） \| 账户=<N> \| 等主控迁移，固定分配不换端口` | 有固定账户的端口不归本机：认领之后真实实例装配时（固定表里有账户在不归本机的端口上）与重新认领去掉端口时各写一行；本机一个端口都没有时不逐个写（见上） |
| `IP 池固定分配没有本机可用的端口（集群），不分配 \| 用途=<用途>` | Worker、新账户登录或导入申请固定端口时本机没有能用的端口（本机一个端口都没有，或都在暂停）：拒绝这次申请 |

## API 请求

请求事件通过 `request.id` 关联。页面将开始、进展和结束合并为一行，展示最新账户、HTTP 状态、模型、耗时和输出统计。展开详情可查看接口、输入用量、原始终止原因、完整事件时间线与 JSON。

```text
22:11:47  200  gemini-3.8-flash  4.76 s  工具调用 1
思考 32 · 回复 38 · 输出合计 70 tokens · 平均速度 14.7 tokens/s
```

| 字段 | 含义 |
| --- | --- |
| HTTP 状态 | 请求结果；流式响应开始后的错误仍按实际失败状态记录 |
| 耗时 | 从请求进入服务到处理结束，单位为秒 |
| 思考 | `request.usage.reasoning_tokens` |
| 回复 | `request.usage.reply_tokens`，包含文本、工具调用等非思考输出 |
| 输出合计 | `request.usage.output_tokens`，等于思考加回复 |
| 平均速度 | `request.usage.generation_tokens_per_second`：输出合计除以首个上游分块到达之后到请求结束的时长，单位为 tokens/s；排队、WAA、等待首个分块与被放弃的重新生成都不算（同账号重新生成、换号与改用其他模型都在任何事件交到转发之前，首个分块取自交出回复的那次生成；工具约束要求必须调用时正文与思考扣住到调用出现才一起交出，按扣住第一个上游事件的时刻起算，不按交出的时刻）。只有一个分块，或思考不对外（Anthropic 关闭思考、Gemini 不要思考摘要）而用量带思考 token 时测不出，省略该字段，卡片改按 `average_tokens_per_second` 显示，悬停提示说明是哪一种 |
| 工具调用 | 本次模型输出的函数调用事件数 |
| 输入用量 | `request.usage.input_tokens`，包含输入消息与工具声明 |
| 总用量 | `request.usage.total_tokens`，包含输入和输出 |

用量在生成服务返回 usage 后展示；用量未知时省略 `request.usage`。`request.usage.average_tokens_per_second` 沿用原口径（输出合计除以请求总耗时，含准备与等待），衡量端到端吞吐，`tools/diag_slow.sh` 读它；`generation_tokens_per_second`（按上游 Mag1cFall/AIStudio2API a68acad 移植）只衡量生成本身，请求行右侧的 `tok/s` 与卡片的平均速度都优先显示它，旧版本写下的记录没有它时显示原口径。思考不对外时没有返回的思考事件不经转发，首个分块在思考结束之后才到，按它算会把思考 token 算进很短的时长，所以这时不写生成速度。

`request.state` 区分 `running`、`completed`、`tool_calls`、`limited`、`blocked`、`failed`、`overload_paused` 和 `cancelled`。`overload_paused` 为被模型过载刹车拒绝、没有发往上游的 503（错误以 `模型过载刹车中，未发往上游` 开头，见[模型过载快速失败与刹车](#模型过载快速失败与刹车)），用量汇总里同时计入失败；到过上游、因过载结束的照旧为 `failed`。策略终止保留 HTTP `200` 并显示原始 `finish_reason`；达到输出上限时显示 `max_tokens`。未知终止原因保留为 `provider_<code>`。

客户端还没收到任何内容时，上游以 `MALFORMED_FUNCTION_CALL`、`UNEXPECTED_TOOL_CALL`、`MALFORMED_RESPONSE`（Playground 终止原因 19，AI Studio 页面显示 Content blocked）结束，或流在完成帧之前中断（连接被重置、响应被截断、正常结束却没有完成帧）、流尾为 5xx（504 除外），这次请求在同一账号重新生成（每个请求最多 2 次，换号后的尝试共用），请求时间线每次写一行 WARN，末尾附被放弃那次的耗时与原文（`上游说明=` 为结束说明 `finishMessage` 或流尾错误说明，`错误=` 为中断时的错误，超过 200 字截断并以 `…` 结尾；app 层的 `上游结束说明` 只写最终交出的那次，前几次的原文只在这里），最后的 `输入=` 为 `已换随机后缀`（因结束原因重新生成，换一个随机后缀再发）或 `原样重发`（流中断、流尾 5xx）。没加随机后缀的请求（客户端指定了 seed、温度为 0、最后一轮是工具结果、`REPEAT_PROMPT_NONCE=false`）不因结束原因重新生成，写“请求没有加随机后缀……不因结束原因重新生成”。次数用完、账号不能再发或剩余时间不足时另写一行，之后按上游结果结束：账号不能再发时写明是哪一项——`账号冷却至 15:04:05（原因=…）`、`每分钟名额 10/10（已发出 9、预占 1，ACCOUNT_RPM_LIMIT）` 或 `出口 <出口>（普通通道|Ultra通道）限速 n 次/分钟，令牌未到`（出口按管理页的脱敏显示，不含代理密码），分别对应等冷却结束、调 `ACCOUNT_RPM_LIMIT`、调出口限速；剩余时间不足分两种：几次生成共用首事件前期限，剩余不到这次耗时的 1.2 倍；或首事件超时（`FIRST_EVENT_TIMEOUT`，每次重发重新起算）不到这次耗时的 1.2 倍。上游字段类型变了、函数调用缺少名称这类确定性的协议错误不算中断，不写这几行。重新生成不重复写“WAA proof 完成”“上游已返回响应头”“收到上游首个事件”，用量与访问日志只记最后一次；经 `/trace/` 的请求这几行只进排查记录的 `timeline`，不在 `notes` 里另写一份：

```text
WARN  account@example.com  客户端还没收到内容，同账号重新生成 | 第 1/2 次 | 结束原因=malformed_function_call | 本次耗时=41.207s | 上游说明=Malformed function call: print(default_api.lookup(id=)) | 输入=已换随机后缀
WARN  account@example.com  客户端还没收到内容，同账号重新生成 | 第 2/2 次 | 流尾错误=HTTP 503 | 本次耗时=2.315s | 上游说明=The service is currently unavailable. | 输入=原样重发
WARN  account@example.com  客户端还没收到内容，同账号重新生成 | 第 1/2 次 | 流中断 | 本次耗时=12.04s | 错误=AI Studio GenerateContent 协议位置 $[0][3]: read tcp …: connection reset by peer | 输入=原样重发
WARN  account@example.com  客户端还没收到内容，但请求没有加随机后缀（客户端指定了 seed、温度为 0、最后一轮是工具结果或 REPEAT_PROMPT_NONCE 关闭），原样重发多半得到同样的结果，不因结束原因重新生成 | 结束原因=malformed_function_call | 本次耗时=38.5s | 上游说明=Malformed function call: …
WARN  account@example.com  客户端还没收到内容，重新生成次数已用完（2 次），按上游结果结束 | 结束原因=malformed_function_call | 本次耗时=39.88s | 上游说明=Malformed function call: …
WARN  account@example.com  客户端还没收到内容，但每分钟名额 10/10（已发出 9、预占 1，ACCOUNT_RPM_LIMIT），不重新生成 | 流尾错误=HTTP 500 | 本次耗时=1.02s | 上游说明=Internal error encountered.
WARN  account@example.com  客户端还没收到内容，但账号冷却至 15:04:05（原因=分钟限额…），不重新生成 | 流中断 | 本次耗时=3.1s | 错误=…
WARN  account@example.com  客户端还没收到内容，但出口 socks5://gw.example:1080#a3f9（普通通道）限速 30 次/分钟，令牌未到，不重新生成 | 流尾错误=HTTP 503 | 本次耗时=0.9s | 上游说明=…
WARN  account@example.com  客户端还没收到内容，剩余期限不足（不到本次耗时的 1.2 倍），不重新生成 | 剩余=1m58.1s | 结束原因=malformed_function_call | 本次耗时=2m0.412s | 上游说明=Malformed function call: …
WARN  account@example.com  客户端还没收到内容，流尾为模型过载（协议错误码 14），过载收紧中不在同账号重发，交给换号规则 | 流尾错误=HTTP 503 | 本次耗时=9.2s | 上游说明=This model is currently experiencing high demand. …
WARN  account@example.com  客户端还没收到内容，首事件超时不到本次耗时的 1.2 倍（重发多半被首事件计时打断），不重新生成 | FIRST_EVENT_TIMEOUT=1m0s | 结束原因=malformed_function_call | 本次耗时=55.2s | 上游说明=Malformed function call: …
```

工具约束未满足（要求必须调用或指定函数而上游只回复文字、调用了没选的函数、`strict` 参数不符，见 [protocol.md](protocol.md) 的工具选择）而客户端还没收到任何内容时，同样在同一账号重新生成（与上面共用每请求 2 次、准入与时间判断，必须调用时上游的正文与思考在调用出现之前不交出），每次写一行 WARN：`原因=` 为违约原因（`要求调用工具 <函数>，上游没有返回工具调用（结束原因=<reason>）`、`上游调用了未选择的函数 "<名称>"`、`函数 "<名称>" 的参数不符合 strict Schema: <校验说明，超过 200 字截断>`），`输入=` 为 `已换随机后缀，已加强工具要求`、`已加强工具要求` 或 `已换随机后缀`（工具要求已是最高的第 2 级时不再加强：必须调用的请求第一次发送就写明必须调用，两次重新生成都是第 2 级；没有随机后缀时照样重新生成，但要求已是第 2 级、又没有随机后缀可换时这次发送会与上一次逐字节相同，与上面的确定性结束原因一样不再原样重发，写一行 `工具约束未满足，但请求没有加随机后缀（…）且工具要求已是最高的第 2 级，原样重发多半得到同样的结果，不再重新生成`，不占次数与准入）。不再重新生成时另写一行写明原因，之后对外 502；请求的错误（`request.error`）为 `上游回复不满足工具约束: <原因>（共生成 n 次）`：

```text
WARN  account@example.com  工具约束未满足，同账号重新生成 | 原因=要求调用工具 Kei_Workflow，上游没有返回工具调用（结束原因=stop） | 第 1/2 次 | 本次耗时=8.204s | 输入=已换随机后缀，已加强工具要求
WARN  account@example.com  工具约束未满足，同账号重新生成 | 原因=函数 "Kei_Workflow" 的参数不符合 strict Schema: jsonschema validation failed … | 第 2/2 次 | 本次耗时=3.1s | 输入=已换随机后缀
WARN  account@example.com  工具约束未满足，重新生成次数已用完（2 次），不再重新生成 | 原因=要求调用工具 Kei_Workflow，上游没有返回工具调用（结束原因=stop） | 本次耗时=7.9s
WARN  account@example.com  工具约束未满足，但请求没有加随机后缀（客户端指定了 seed、温度为 0、最后一轮是工具结果或 REPEAT_PROMPT_NONCE 关闭）且工具要求已是最高的第 2 级，原样重发多半得到同样的结果，不再重新生成 | 原因=要求调用工具 Kei_Workflow，上游没有返回工具调用（结束原因=stop） | 本次耗时=6.4s
WARN  account@example.com  工具约束未满足，但每分钟名额 10/10（已发出 9、预占 1，ACCOUNT_RPM_LIMIT），不重新生成 | 原因=上游调用了未选择的函数 "Kei_Search" | 本次耗时=2.2s
WARN  account@example.com  工具约束未满足，已向客户端交出内容，不重新生成 | 原因=函数 "lookup" 的参数不符合 strict Schema: …
WARN  account@example.com  工具约束未满足，续写已发第二轮，不重新生成 | 原因=要求调用工具 Kei_Workflow，上游没有返回工具调用（结束原因=stop）
WARN  account@example.com  工具约束未满足，上游以内容拦截结束（结束原因=safety），加强工具要求多半没有作用，不重新生成 | 原因=要求调用工具 Kei_Workflow，上游没有返回工具调用（结束原因=safety）
WARN  account@example.com  工具约束未满足，剩余期限不足（不到本次耗时的 1.2 倍），不重新生成 | 原因=… | 本次耗时=4m10s | 剩余=3m2s
WARN  account@example.com  工具约束未满足，首事件超时不到本次到扣住首个事件的耗时（52.3s）的 1.2 倍（重发多半被首事件计时打断），不重新生成 | FIRST_EVENT_TIMEOUT=1m0s | 原因=…
```

要求必须调用时本次请求第一次扣住上游事件写一行 INFO `工具约束要求必须调用：正文与思考扣住到调用出现 | 要求=<工具> | 首个上游事件=<DURATION>`（`首个上游事件` 为这次发送从开始到扣住第一个事件的耗时，含 WAA proof 与等响应头）。扣住期间上游已经在输出，首事件超时暂停、首事件前期限改按上游活动判空闲（见[流式等待](#流式等待)），所以之后的 `上游首事件等待` 改写为 INFO `生成服务扣住上游事件等待工具调用`，调用出现时的 `上游首事件到达` 改写为 `扣住的上游事件已交出`；访问日志的 `first_event_ms` 为调用出现、扣住的事件交出的时刻。上游以内容拦截类原因（`safety`、`recitation`、`prohibited_content` 等）结束时不重新生成、不占次数，对外说明写出结束原因；`max_tokens` 等其他结束原因照常重新生成，`原因=` 里带着结束原因；例外是按普通请求处理的请求（不带前缀的，以及抗截断关闭的 `long-` 经 Build 发送的等）写到客户端给出的最大输出仍没有调用（发送的上限就是客户端的值，没有被 `MIN_OUTPUT_TOKENS` 提高、没有截到单轮上限）：不算违约、不重新生成，写一行 INFO `要求调用工具 <工具>，回复写到客户端给出的最大输出 <N> 仍没有调用，按 max_tokens 结束，不重新生成`，扣住的内容随后交出，请求按 `max_tokens` 正常完成（经 Build 发送的同样写）。剩余期限按本次整段耗时判断（扣住期间请求上下文的期限为总时长上限）；扣住过事件的这次，首事件超时按到扣住第一个事件的耗时判断（首事件计时那时已暂停），说明写成 `首事件超时不到本次到扣住首个事件的耗时（<DURATION>）的 1.2 倍`。违约与账号、出口无关：按收到首事件记账号与出口的成功侧，不计入出口的其他失败。

工具声明里有超过 63 字节的函数名（Codex 的 `命名空间.函数名`、Claude Code 的 `mcp__<server>__<tool>`）时，每次尝试（换号时每个账号各一行）在发送前写一行 INFO `函数名超过 63 字节，按截短名发送（上游返回的调用换回原名） | 函数=<N> 个 | <截短名>=<原名>；…`，按声明顺序列出前 5 个，更多时末尾写 `…另有 <N> 个`（截短规则见 [protocol.md](protocol.md) 的函数名长度）。上游结束说明（例如 `MALFORMED_FUNCTION_CALL` 的 finishMessage）、重新生成说明与排查记录里的原始请求、响应引用的是截短名，客户端看到的、请求日志里工具要求写的是原名，按这一行对应。函数名不是提示词原文，也不是凭据。

重新生成与续写回退的重发都在任何事件交出之前，首事件超时（`FIRST_EVENT_TIMEOUT`）按每次发送重新起算（重发前与开始向上游发送时），上游每次都按时返回时不会写“上游首事件超时”。非流式请求同样以“已交出事件”为界：思考摘要先交出、之后才以函数调用格式错误结束或断流的不重新生成（交出的事件已经过首事件判定、降级判定与访问日志）。

以模型轮结尾、原样发送的预填充请求（3.5 以前的模型与 `gemma-`）被上游以 400 拒绝时，改回在末尾补用户消息重发一次，写一行 WARN；重发与重新生成一样先占每分钟名额与出口令牌，账号已冷却、名额已满或出口限速时不在这个账号重发，写另一行 WARN（写明是哪一项），换号再试（指定账号的请求在原账号再试），下一次尝试补用户消息，进度写“本账号不能马上重发（…），换号再试，下一次补用户消息 | 第 n/2 次”；这次再试不冷却账号、不计入连续失败上限与出口判定，运行日志不写“账号切换”；能换号或再试时不把这个 400 交给客户端，没有别的账号可换或已再试 2 次时按上游的 400 返回。之后一小时内同模型同通道直接补用户消息，只在排查记录里留一条说明。排查记录的预填充结论按实际处理写“已按原生续写原样以模型轮结尾发送”“已转成从上一条结尾接着写的用户消息”或“上游不接受，已改回补一条…用户消息”：

```text
WARN  account@example.com  上游不接受以模型轮结尾的请求，改回在末尾补用户消息重试一次 | 模型=gemini-3-flash-preview | 通道=playground | 原因=Requests ending with a model turn are not supported.
WARN  account@example.com  上游不接受以模型轮结尾的请求，但每分钟名额 10/10（已发出 10、预占 0，ACCOUNT_RPM_LIMIT），不在本次尝试重发，换号再试（下一次补用户消息） | 模型=gemini-3-flash-preview | 通道=playground | 原因=Requests ending with a model turn are not supported.
INFO  account@example.com  上游不接受以模型轮结尾的请求，本账号不能马上重发（每分钟名额 10/10（已发出 10、预占 0，ACCOUNT_RPM_LIMIT）），换号再试，下一次补用户消息 | 第 1/2 次
```

流尾 google.rpc 状态现在按状态码交出：原先一律写成 `AI Studio GenerateContent 协议位置 $: 流结束前没有完成帧`，现在是 `AI Studio GenerateContent 返回 HTTP 429、协议错误码 8: …` 这类上游错误，冷却与换号日志随之照常出现。

两帧之间的读流错误现在写原文。浏览器通道（camoufox）的响应体读出错误时只报一次、之后报正常结束，落在两帧之间（或 field 1、根数组的结束括号之前）的读错误原先被 JSON 解码器吞掉，`request.error`、用量账本的 `error` 与上面重新生成说明里的 `错误=` 一律写成 `AI Studio GenerateContent 协议位置 $[0]: EOF`（根数组这一层为 `$: EOF`；Interaction 的事件列表、Build 的响应列表两个元素之间写成 `AI Studio CreateInteractionStream 协议位置 $[0]: 事件列表没有正常结束`、`AI Studio ProxyStreamedCall 协议位置 $[0]: 响应列表没有正常结束`，不带原错误），与上游干净收流分不开。现在三种方法都写读出的原错误（下面以 GenerateContent 为例，Interaction 与 Build 只是方法名不同）：

- `… 协议位置 $[0]: TypeError: NetworkError when attempting to fetch resource.`：页面 fetch 读响应体出错（浏览器读流报错）
- `… 协议位置 $[0]: BiDi 连接已断开: …`：浏览器控制连接断开或 Camoufox 退出（退出时带 `最近输出=…`，里面可能有 Firefox 的 `TypeError` 行，按开头的 `BiDi 连接已断开` 认）
- `… 协议位置 $[0]: BiDi script.evaluate 等待回复超时: context deadline exceeded` 或 `… 协议位置 $[0]: context deadline exceeded`：浏览器连续 60 秒没有回应（`errors.Join` 合并了取消命令的结果时为多行）
- 第一行 `… 协议位置 $[0]: TypeError: …`、下一行 `BiDi script.evaluate 等待回复超时: context deadline exceeded`：页面读流报错（或取数出错），取消页面里的请求时取消命令也超时（浏览器卡顿，取消命令只等 2 秒）
- `… 协议位置 $[0]: BiDi script.evaluate 失败: {…}`、`… 页面表达式异常: …`、`… 浏览器响应块编号不连续：…`、`… 解码浏览器响应块: …`、`… 解析浏览器响应块: …`：浏览器取数本身出错（BiDi 命令失败多为浏览器上下文被销毁或导航，后面几种为页面里的取数表达式出错或响应块不完整）；之后可能另起一行取消命令的结果
- `… 协议位置 $[0]: EOF`：只剩干净结束：上游收流（HTTP/2 流正常结束），或页面里的请求状态已不存在（页面刷新或导航，取数仍按流结束处理），都没有收到完成帧与结尾括号（Interaction、Build 照旧写 `事件列表没有正常结束`、`响应列表没有正常结束`）

首字前同账号重新生成的判定与次数不变（仍按“流中断”，`错误=` 里是原错误；完成帧已经收到之后才读流中断的除外，见下一段），已交出内容后照旧不重新生成。对外只有错误链上带 `context.DeadlineExceeded` 的这一类有变化：浏览器 60 秒没有回应，或页面读流报错、取数出错时取消命令也超时（上一条），客户端从 500 INTERNAL 变为 504 DEADLINE_EXCEEDED 官方原句，首字前重新生成用完后按超时换号（与它们落在帧内或首块前时相同）；页面读流报错（取消命令没有超时）、BiDi 断开与 EOF 照旧 500、不按错误换号（Worker 已被标为失败时照旧按本地 Worker 失败换号）。已交出函数调用、还没有完成帧时两帧之间的这些错误照旧按 stop 正常结束（与原先报成 EOF 时相同，`函数调用之后上游结束生成` 这一行的 `原因=` 变为原错误），错误链上带期限的也不变成流内 504；帧中间或逗号之后的读错误原先就写原文，照旧。`WAA_BACKEND=go` 的 HTTP/2 正文出错后本来就一直返回同一个错误，GenerateContent 的文字不变。Interaction 与 Build 两个元素之间的读错误同样改为原文（`WAA_BACKEND=go` 的也一样，原先两种后端都只写“…没有正常结束”），对外的变化与上面相同：带期限的从 500 变为 504，Interaction 没有同账号重新生成，还没交出内容时直接按超时换号，Build 与 GenerateContent 一样先按“流中断”重新生成、用完后换号；Build 已交出函数调用时照旧按 stop 正常结束。

回答已经完整之后才读流中断的按正常完成处理，对 Playground 的 GenerateContent（含 `long-`、`full-` 续写的各轮）与 Build 通道（`ProxyStreamedCall`、`ProxyUnaryCall`，抗截断第 4 步起，普通请求也算）：完成帧（带能识别的结束原因的那一帧，`long-` 官网续写要求下一轮的那一帧同样算）已经收到，之后根数组已经闭合（`]]` 已收到、流尾不是错误）才读出错误，或在两帧之间、逗号之后、结尾括号之前读出错误或干净结束。根数组已经闭合时，只出现过读不出的结束原因的与干净结束一样按 `unspecified` 完成；没有完成帧的照旧报 `协议位置 $: <原错误>`。`long-` 续写的每一轮按这一轮处理（这一轮正常结束，按上面的规则续写或结束，不写 `续写第 N 轮输出中断`）。之后的处理与干净结束完全相同：客户端收到的正文、用量、结束原因与结束块与正常完成相同，用量账本与访问日志同正常完成（通常 `request.finished` 为 `completed`；还没交出内容时可能被重新生成或判为工具约束违约，见下文，按那一结果记录）。请求按正常完成结束时（含命中停止序列），请求时间线写一行 WARN（Playground 在请求结束时才写，被同账号重新生成放弃的尝试、以工具约束错误结束的请求不写；`long-` 每一轮各写一行），经 `/trace/` 的请求同样进排查记录的 `timeline`：

```text
WARN  account@example.com  回答已完整，之后读流中断，按正常完成 | 方法=GenerateContent | 情形=完成帧之后 | 位置=$[0] | 原错误=TypeError: NetworkError when attempting to fetch resource.
WARN  account@example.com  回答已完整，之后读流中断，按正常完成 | 方法=GenerateContent | 情形=根数组结束之后 | 位置=$ | 原错误=BiDi 连接已断开: unexpected EOF
WARN  account@example.com  回答已完整，之后读流中断，按正常完成 | 方法=GenerateContent | 情形=完成帧之后 | 位置=$[0] | 续写轮次=2 | 原错误=EOF
WARN  account@example.com  回答已完整，之后读流中断，按正常完成 | 方法=CreateInteractionStream | 情形=最终 interaction 之后 | 位置=$[0] | 原错误=BiDi script.evaluate 等待回复超时: context deadline exceeded
WARN  account@example.com  回答已完整，之后读流中断，按正常完成 | 方法=ProxyStreamedCall | 情形=完成帧之后 | 位置=$[0] | 原错误=EOF
```

| 字段 | 含义 |
| --- | --- |
| `情形` | `完成帧之后`、`根数组结束之后`（GenerateContent）、`最终 interaction 之后`（Interaction）或 `完成帧之后`（Build：`finishReason=STOP` 的完成 chunk 已经收到、之后没有再交出内容） |
| `位置` | 出错的协议位置：`$[0]` 为两帧之间或 field 1（Interaction 为事件列表）的结束括号之前，`$[0][N]` 为逗号之后什么都没收到，`$[N]`（N≥1）为 field 1 已经结束、后面的逗号之后什么都没收到（流尾还没到），`$` 为根数组结束括号之前或之后 |
| `续写轮次` | 只在 `long-`、`full-` 的续写各轮与不带前缀的官网分段各段出现，从 1 计（官网分段只有一段时也写 `续写轮次=1`） |
| `原错误` | 读流的原错误，干净结束为 `EOF`；多行用 ` / ` 连接，竖线换成 `/`，超过 200 字截断并以 `…` 结尾 |

还没向客户端交出内容就收到完成帧（空回复的 `stop`、内容拦截类原因、`malformed_function_call` 这类可重新生成的结束原因）、之后才读流中断的，同样与干净结束相同：是否同账号重新生成按结束原因判断（可重新生成的结束原因照常换随机后缀重新生成，没有随机后缀可换时写 `客户端还没收到内容，但请求没有加随机后缀…` 不重发），不再按“流中断”原样重发（原先最多重新生成 2 次，客户端可能拿到重新生成的正文）。必须调用工具（`tool_choice` 为 required 或指定函数）而上游只回复文字就结束、之后读流中断的，同样按工具约束判断：写 `工具约束未满足，同账号重新生成 …`、加强工具要求重新生成，仍不满足时以工具约束错误结束（对外 502，带工具约束说明，共生成 2 次）；原先按“流中断”原样重发 2 次、最后报 `$[0]: EOF`（对外 500，共生成 3 次）。被放弃的尝试与以工具约束错误结束的请求都不写这一行 WARN。Interaction 收到最终 interaction 之后同样写这一行，但它对外原本就是正常完成（最终 interaction 的结束事件先交出，之后的错误事件被丢弃），只是多了这一行便于统计。Build 通道起初不在这次范围内；抗截断第 4 步起 Build 同样按本节处理（所有 Build 请求）：`finishReason=STOP` 的完成 chunk 已经收到、之后没有再交出内容时，`ProxyStreamedCall` 两块之间、响应列表结尾之前、下一块或流尾读到一半读流出错或提前结束（含干净 EOF），`ProxyUnaryCall` 读响应体出错而已读到完整响应，都按正常完成并写上面这一行；结束原因不是 STOP、没有完成 chunk、完成 chunk 之后又交出了内容、JSON 语法错误或流尾形状不对时照旧报错（两个元素之间的读错误写原文，没有完成 chunk 的干净结束照旧 `响应列表没有正常结束`）。之后的流尾为上游错误时见[自动续写与抗截断](#自动续写与抗截断long---full-)的“回答已完整之后流尾报错”。

已经交出函数调用、完成帧也已收到之后才读流中断的，同样按本节正常完成，不再按下文“函数调用之后上游结束生成”处理：不写那一行 WARN，结束事件不带错误详情（用量账本的 `error` 为空），算作模型资格验证成功；内容拦截类完成帧之后断流的，原因只写拦截原因，不再接 `；之后上游以错误结束: …`。交给客户端的内容与原先相同。下文那一节只管还没有完成帧时的断流与流尾错误。

不放宽：没有完成帧（照旧 `协议位置 …: <原错误>` 或 `流结束前没有完成帧`，首字前照旧重新生成，根数组已经闭合之后才读出错误的同样照旧）、流尾状态里明确的上游错误、JSON 语法错误或形状不符、读到一半的帧或流尾、完成帧之后又交出了正文或其他事件（那时回答还没有完整），都照旧报错；本服务自己结束了请求（客户端断开、取消、期限到期）时照旧按请求结束的原因记录，不写这一行。偶尔出现不用处理；同一账号或同一时段集中出现时看同账号的浏览器告警，`bash tools/diag_regen.sh` 第 4 段按情形与原错误统计这一行。

上游在终止时给出结束说明（Gemini API 的 `finishMessage`，Playground 与 Build 都会解码；例如 `MALFORMED_FUNCTION_CALL` 时写明出错的调用）时，请求时间线另写一条进度 `上游结束说明 | 结束原因=<reason> | 说明=<message>`，排查时不用再抓原始响应。结束原因为 `stop` 或 `stop_sequence` 时级别为 INFO，其余为 WARN；说明超过 2000 字时截断并以 `…` 结尾。这一行同样进入排查记录（`/trace/`）的 `timeline`；`request.finished` 的字段不变。说明另外作为 Gemini 响应的 `finishMessage` 返回，其他协议不携带（见 [protocol.md](protocol.md)）。

```text
WARN  account@example.com  上游结束说明 | 结束原因=malformed_function_call | 说明=<上游说明>
```

`ABNORMAL_FINISH_ERROR=true`（默认关闭，管理页“服务配置”可改，保存后下一个请求立即按新值；按上游 Mag1cFall/AIStudio2API cd3d4ab 移植）时，重新生成用完（或不能重新生成）仍以 `malformed_function_call`、`unexpected_tool_call` 或 `malformed_response` 结束、客户端没收到任何正文、思考正文、函数调用、代码执行或媒体（思考签名、来源与引用不算）的请求不再交出空回复：上面的 `上游结束说明` 照常写，另写一行 WARN，请求按失败结束（对外 HTTP 502；流式请求在提交响应头之后才判定时为流内错误，见 [协议说明](protocol.md)；Gemini 原生接口不受影响），`request.finished` 的 `error` 为 `AI Studio 异常结束生成且没有输出: <REASON>（共生成 N 次）: <上游说明前 200 字>`（N 与下面的 `共生成=` 为交出结果的那个账号上的次数，含同账号重新生成，不含换号之前别的账号上的发送），`finish_reason` 与用量照旧记下（用量账本同样记这次的 token）。不算账户的问题：不冷却、不换号、不触发 `MODEL_FALLBACKS`，账号成功侧记账与模型资格验证照旧：

```text
WARN  account@example.com  上游异常结束且没有交出内容，按错误结束（ABNORMAL_FINISH_ERROR，对外 502） | 结束原因=MALFORMED_FUNCTION_CALL | 共生成=3 次
```

保存 `ABNORMAL_FINISH_ERROR` 且取值变化时运行日志写一行 INFO `异常结束按错误返回设置已更新并立即生效 | 开启=<BOOL>（ABNORMAL_FINISH_ERROR）`。

结束原因为 `missing_thought_signature`（缺少思考签名）、`too_many_tool_calls`（工具调用过多）或 `malformed_response`（响应格式异常，AI Studio 页面显示 Content blocked；Playground 终止原因 19 原先记为 `provider_19`）时，请求时间线另写一行 WARN 写明原因与建议（不论上游有没有给出结束说明）。客户端经 new-api 等中转时只看到 `content_filter` 或空回复（中转把不认识的结束原因一律当作内容拦截），原因只能在这里看；Gemini 响应的 `finishReason` 为官方枚举名 `MISSING_THOUGHT_SIGNATURE`、`TOO_MANY_TOOL_CALLS`、`MALFORMED_RESPONSE`：

```text
WARN  account@example.com  上游以缺少思考签名结束（MISSING_THOUGHT_SIGNATURE） | 原因=历史里的函数调用，或图片模型生成的图片与图片前的文字，没有带回生成时的思考签名（中转丢掉了签名、客户端改写了内容，或服务重启后本服务记的签名已不在） | 建议=让客户端或中转原样回传签名：函数调用与图片都是所在 part 的 thoughtSignature（OpenAI 格式的函数调用为 extra_content.google.thought_signature，Interactions 为前面的 thought 步骤）；不能回传时保留调用 ID、不要改动图片，本服务按调用 ID 与图片内容还原本进程登记的签名（服务重启后还原不到）
WARN  account@example.com  上游以工具调用过多结束（TOO_MANY_TOOL_CALLS） | 原因=模型在这一轮连续或并行调用工具的次数超过上游上限 | 建议=减少一次回复内的工具调用（限制客户端的检索轮数、合并工具或缩小每次返回的结果），或在提示词里要求先根据已有结果作答
WARN  account@example.com  上游以响应格式异常结束（MALFORMED_RESPONSE，AI Studio 页面显示 Content blocked） | 原因=上游生成的响应格式异常，通常没有正文；不算内容拦截，客户端还没收到内容时本服务会换随机后缀同账号重新生成（每请求最多 2 次，是否重新生成与原因见上面的请求说明） | 建议=重试一次；反复出现时缩短或拆分输入、减少附件，或换一个模型
```

上游在已经交给客户端的函数调用之后结束生成（流尾错误、完成帧之前中断、拦截请求、内容拦截类结束原因，或 `long-`、`full-` 续写的后续轮次失败；见 [protocol.md](protocol.md) 的终态）时，这一轮按正常完成交给客户端，请求时间线写一行 WARN `函数调用之后上游结束生成，客户端已收到完整的函数调用，按正常完成结束 | 原因=<原错误或原因>`（原因压成一行，超过 300 字节截断）。请求结果日志（`request.finished`）与用量账本的 `error` 写 `函数调用之后上游结束生成（已按正常完成交给客户端）: <原因>`，状态照常（通常为 `tool_calls`，HTTP 200）；内容拦截类原因与拦截请求的原因（如 `safety`）记为 `finish_reason`，这时状态为 `blocked`；内容拦截类完成帧之后又有流尾错误时原因写成 `上游以内容策略类原因结束生成: safety: <说明>；之后上游以错误结束: <错误>`，`finish_reason` 仍为拦截原因，上游错误照下文处理账号。上游已以 `max_tokens`、`malformed_function_call` 等原因完成之后才以流尾错误结束时，结束原因与 `上游结束说明` 照常记录，只多这一行 WARN 与错误详情（完成之后只是读流中断的按上文“回答已完整，之后读流中断”正常完成，不写这一行）。上游错误照流内错误的规则处理账号：上游 4xx 另写 `上游返回 4xx …| 函数调用之后`，额度 429 另写 `账号冷却 …| 函数调用之后`（不升档），401 照常复核登录；这次结束不算模型资格验证成功。`long-`、`full-` 续写后续轮次的失败已由 `自动续写 | …` 那几行（见[自动续写与抗截断](#自动续写与抗截断long---full-)）处理账号，不再重复。写回账号状态失败时另写 WARN `函数调用之后上游结束生成，写回账号状态失败 | 原因=<错误>`。

```text
WARN  account@example.com  函数调用之后上游结束生成，客户端已收到完整的函数调用，按正常完成结束 | 原因=AI Studio GenerateContent 返回 HTTP 429、协议错误码 8: Resource has been exhausted
WARN  account@example.com  函数调用之后上游结束生成，客户端已收到完整的函数调用，按正常完成结束 | 原因=上游以内容策略类原因结束生成: safety
```

系统提示里有 Claude Code 的计费行（行首为 `x-anthropic-billing-header:`，Claude Code 写在开头的计费归属行，内容随客户端版本变化）时，删去后再发送，所有生成入口都在选号前写一条进度 `已删除系统提示里 Claude Code 的计费行（x-anthropic-billing-header，<N> 处）：随客户端版本变化、对 Gemini 没有意义，删去后系统提示前缀可复用上游缓存`（INFO，来源 `service`，进入排查记录的 `timeline`，不写提示原文）；删除后系统提示为空时另写 `；删除后系统提示为空，不再发送系统提示`。只删前缀与其后的 `key=value;` 字段：这一行没有别的内容时整行删除；Gemini `systemInstruction` 的多个 part 首尾相连（或字符串里已经粘在一起）、计费块和下一段粘成一行时保留同一行其后的文本（OpenAI Chat 与 Responses 的 content 数组各段以换行拼接，计费块自成一行；规则见 [protocol.md](protocol.md)）。Claude Code 的每个请求都带这一行，这是常规整理，按 INFO 写，不按 WARN 淹没告警。计数接口同样删除、不记这一行。

```text
INFO  service  已删除系统提示里 Claude Code 的计费行（x-anthropic-billing-header，1 处）：随客户端版本变化、对 Gemini 没有意义，删去后系统提示前缀可复用上游缓存
```

模型名末尾带 `[1m]`（Claude Code 1M 上下文模式加的标记，例如 `gemini-4-argon[1m]`，不分大小写）时，去掉后再解析（规则见 [protocol.md](protocol.md) 的模型名后缀，参照上游 Mag1cFall/AIStudio2API 529043e），所有生成入口都在选号前写一条进度 `模型名 <客户端给的模型名> 末尾的 [1m]（Claude Code 1M 上下文模式的标记）已去掉，按 <去掉后的模型名> 处理`（INFO，来源 `service`，进入排查记录的 `timeline`，不写提示原文）：每个带 `[1m]` 的请求一行，`<去掉后的模型名>` 只去掉了 `[1m]`，其他后缀与 `long-` 前缀之后照常解析。请求日志、用量账本与响应里的模型名都不带 `[1m]`。Claude Code 开着 1M 模式时每个请求都有这一行，这是常规整理，按 INFO 写，不是异常；按 `MODEL_FALLBACKS` 改用其他模型时不再重复写。计数接口同样去掉、不记这一行。

```text
INFO  service  模型名 gemini-4-argon-xhigh[1m] 末尾的 [1m]（Claude Code 1M 上下文模式的标记）已去掉，按 gemini-4-argon-xhigh 处理
```

Gemini 原生与 OpenAI Chat 入口（以及 Responses 里用了 `image_generation` 工具或带回 `image_generation_call` 的图片模型请求）把模型历史里内联数据形式的 SVG（Gemini 原生 model 轮的 `inlineData`、Chat assistant 消息里的 `image_url` data URI、Responses 的 `image_generation_call` 与续接历史）改成 ```` ```svg ```` 源码文字发送时（规则见 [protocol.md](protocol.md) 的“模型历史里的 SVG”），在选号前写一条进度 `模型历史里有 <N> 个 SVG 改为源码文字发送`（INFO，来源 `service`，进入排查记录的 `timeline`，不写 SVG 内容）。模型读到的是同一段源码，不是偏离客户端要求的调整，按 INFO 写，不按 WARN 淹没告警。正文里的 Markdown 图片形式在解析请求时改写，不计入 `<N>`；超过 256 KiB 的不改、不计入。Gemini `countTokens` 同样改写、不记这一行；Messages、Interactions 入口与其他 Responses 请求不改写、不记这一行。

```text
INFO  service  模型历史里有 1 个 SVG 改为源码文字发送
```

NB3 的多轮改图里，客户端带回的上一轮图片没有思考签名、本服务按图片内容还原了时（规则见 [protocol.md](protocol.md) 的“图片模型的思考签名”），在选号前写一条进度（来源 `service`，进入排查记录的 `timeline`，每个请求最多一行，只写个数，不写签名与图片内容）。全部还原到了为 INFO，有还原不到的为 WARN（见下表）。AI Studio 缺签名时会不会拒绝没有证实，遇到多轮改图失败先看这一行：

| 消息 | 含义 |
| --- | --- |
| `已给模型历史里的图片还原本服务登记的思考签名 \| 还原的图片=<N>[ \| 还原的图片前文字=<N>]` | 五个生成入口：历史里模型生成的图片（以及同一次回复里图片之前的文字）缺的签名都补上了；个数为 0 的一项不写。客户端自己都带回了签名的不写这一行 |

```text
INFO  service  已给模型历史里的图片还原本服务登记的思考签名 | 还原的图片=2 | 还原的图片前文字=1
```

协议层整理请求时留下的其他说明同样在选号前写一条进度（WARN，来源 `service`），进入排查记录的 `timeline`，不影响响应（不写提示原文）。这些说明表示请求按与客户端要求不同的方式发送（例如图片尺寸按最接近的一档），所以按 WARN 写。`/v1/images/edits` 与 Responses 的 `image_generation` 工具的图片设置与 `/v1/images/generations` 共用一套映射，本节写着 `/v1/images/generations` 的各行对它们同样适用：

| 消息 | 含义 |
| --- | --- |
| `图片 size <WxH> 按最接近的宽高比 <W:H> 发送（不缩放、不裁切）` | `/v1/images/generations` 的 `size` 不是原先接受的三种、宽高比又不精确对应模型可选的宽高比：按最接近的一种发送，返回的图片是模型这一档的实际尺寸 |
| `图片 size <WxH> 按最接近的分辨率 <512/2K/4K/8K> 发送` | 同上，按面积推断出的分辨率不是 1K（客户端写了 `quality` 时以 `quality` 为准，不记这一行）。8K 只有 NB3 且模型目录列出 8K 时才选得到 |
| `Nano Banana 3 不支持 512 分辨率（官方说明），按最小的 1K 发送` | NB3 的 `/v1/images/generations` 请求没写 `quality`（或为 `auto`），`size` 更接近 512（如 `512x512`、`256x256`）：按 1K 发送，不写上一行。其他入口写 512 时同一行由选中的账户记，见下文图片模型按所选账户的目录行发送的一节 |
| `图片 quality max 对应 8K，模型目录没有列出 8K，按 4K 发送` | NB3 的 `/v1/images/generations` 请求的 `quality` 为 `max`，合并目录没有给这个模型列出 8K |
| `图片 n=<N>，依次生成后合并成一个响应：第 <K> 次` | 级别为 INFO。`/v1/images/generations`、`/v1/images/edits` 的 `n` 大于 1：本服务依次生成 `n` 次，每次开始时写一行，都在同一个请求 ID 下（规则见 [protocol.md](protocol.md#没有图片与多张图片)）。上面与下面这些协议层的说明只在第一次写；按所选账户写的说明（见下文）每次生成各写各的 |
| `/v1/images/edits 的 markup（画在图上的标记）不支持，已忽略；图片、mask 与提示词照常发送` | 图片编辑请求带了 OpenAI 的 `markup`（盖在第一张图上的标记层）：模型没有对应的输入，不发送。要圈出位置时用 `mask`，或把标记直接画在图片上再传 |
| `image_generation 工具的 input_image_mask 不支持，已忽略，遮罩之外也可能改动；只改一部分请用 /v1/images/edits` | 图片模型的 Responses 请求在 `image_generation` 工具里写了 `input_image_mask`：不发送，其余设置照常生效 |
| `input 里的 image_generation_call 没有可用的图片内容，本服务也没有保存那次回复，已跳过，模型看不到这几张图片：<张数> 张` | 图片模型的 Responses 请求在 `input` 里放回了上一轮的图片（`image_generation_call`，或引用它的 `item_reference`），却还原不到：没有 `result`、内容不是图片，按 `id` 也查不到（那次请求写了 `store:false`，那次回复与接着它的响应都已淘汰，或不是本服务的 ID）。客户端要么带上 `result`，要么去掉 `store:false`。规则见 [protocol.md](protocol.md#responses-的出图写法) |
| `input 引用的较早的图片在 previous_response_id 的历史里已经有了，没有再放一次（要改较早的一张时，只把它写在这次的要求旁边）：<张数> 张` | 级别为 INFO。图片模型的 Responses 请求带 `previous_response_id`，又在 `input` 里引用了历史里的图片，图片却不紧挨着最后一条用户消息，可能是把整段历史又放回了 `input`：不再放一次。模型仍看得到它们，只是离这次的要求最近的是没有引用的另一张（更晚的输出，或用户上传的照片）。引用写在要求旁边时会按需要再放一次，没有这一行；离要求最近的就是引用过的图片时也没有 |
| `<字段> 只对 Nano Banana 3 这类图片模型生效（<模型> 不在范围内），已忽略` | Gemini 原生请求写了 NB3 范围才生效的图片背景或任务（`<字段>` 为写了值的 `generationConfig.imageConfig.background`、`generationConfig.imageConfig.task`、`generationConfig.responseFormat.image.background`，以“、”分隔），或 Interactions 请求写了 `generation_config.image_config`（列出其中写了值的 `aspect_ratio`、`image_size`、`task`，不是对象时只写它本身）、`response_format.background`，而模型不在 NB3 范围（合并目录里查不到或目录取不到时同样；`<模型>` 为解析到的目录 ID，用目录别名请求时也写正式 ID，查不到时为请求的名称）：不解析、不报错（写错的值也一样），发出的请求与没写这些字段时相同。规则见 [protocol.md](protocol.md) 的 Gemini GenerateContent 与 Gemini Interactions 两节 |
| `google_search.search_types 只对 Nano Banana 3 这类图片模型生效（<模型> 不在范围内），已忽略` | Interactions 的 `google_search` 写了网页搜索以外的 `search_types`（例如 `image_search`，含写错的值），而模型不在 NB3 范围（`<模型>` 的写法同上一行）：照旧只搜网页，发出的请求与没写时相同。只写 `web_search` 时不写这一行 |
| `google_search.search_types 只支持 web_search 与 image_search，其他取值已忽略` | NB3 的 Interactions 请求，`search_types` 里有别的取值（例如 `enterprise_web_search`）：忽略这一个，其余照常；没有剩下的时搜网页 |
| `response_format 与 generation_config.image_config 写了不同的 <字段>，按 response_format 的发送` | NB3 的 Interactions 请求在两处都写了宽高比或分辨率，而且不一样（`<字段>` 为 `aspect_ratio`、`image_size`，以“、”分隔）：官方说明两处的字段不重叠时才能一起写，按现行写法 `response_format` 的发送。写得一样时不写这一行 |
| `annotations.reference_type 只对 Nano Banana 3 这类图片模型生效（<模型> 不在范围内），已忽略` | Interactions 请求的图片带了参考图角色（`annotations` 里 `type` 为 `image_metadata` 的 `reference_type`，含写错的值），而模型不在 NB3 范围（`<模型>` 的写法同上）：不插说明、不报错，发出的请求与没写时相同 |
| `annotations.reference_type 只对用户消息里的图片生效，model 消息里的已忽略` | NB3 的 Interactions 请求在 `model_output` 的图片上写了参考图角色（含写错的值）：不插说明、不报错；用户消息里的照常插入 |
| `annotations.reference_type 有一轮只标了底图、没有标遮罩：官方说明这样返回 400，本服务只用一句文字说明底图，照原样发送` | NB3 的 Interactions 请求里，有一轮用户消息标了底图（`base_image`）而没有遮罩（`mask`）：官方说明公开 API 会返回 400，本服务的角色只是图片后面的一句英文说明，照发也有用，请求内容不变。只想改图、没有遮罩时可以不标底图。一次请求最多一行；`task` 为 `upscale`、`svg_layering` 时不写。张数不对（底图或遮罩多于一张等）不写说明，直接返回 400，见 [protocol.md](protocol.md) 的 Gemini GenerateContent 一节 |
| `imageMetadata.referenceType 只对 Nano Banana 3 这类图片模型生效（<模型> 不在范围内），已忽略` | Gemini 原生请求里图片 part 写了参考图角色（`imageMetadata.referenceType` 或 `image_metadata.reference_type`，null 不算，含写错的值），而模型不在 NB3 范围（合并目录里查不到或目录取不到时同样；`<模型>` 的写法同上一行）：不插说明、不报错，发出的请求与没写时相同。按客户端写的原样判断（这张图之后被改成链接文本、源码文字或去掉的也算）。一次请求最多一行。规则见 [protocol.md](protocol.md) 的 Gemini GenerateContent 一节“NB3 范围的参考图角色” |
| `imageMetadata.referenceType 只对用户消息里的图片生效，model 消息里的已忽略` | NB3 范围的 Gemini 原生请求在 model 消息里的图片上写了参考图角色（含写错的值）：不插说明、不报错；用户消息里的照常插入。这张图之后被改成链接文本、源码文字或去掉的也算。一次请求最多一行 |
| `imageMetadata.referenceType 有一轮只标了底图、没有标遮罩：官方说明这样返回 400，本服务只用一句文字说明底图，照原样发送` | 同 `annotations.reference_type` 的那一行，Gemini 原生请求里的写法：有一条用户消息标了 `BASE_IMAGE` 而没有 `MASK` |
| `模型名后缀指定的思考等级 <等级> 对 <模型> 不生效：模型目录没有思考等级与思考预算，已忽略后缀` | Gemini 原生或 OpenAI Chat 请求的 NB3 范围图片模型名带思考等级后缀（`-low`、`-high`、`-128` 等，见 [protocol.md](protocol.md#图片模型名后缀nb3)），而合并目录没有给这个模型列出思考等级与思考预算：不改思考参数，名称里的分辨率、宽高比等其他后缀照常生效 |
| `模型目录没有给 <模型> 列出联网能力（能力码 12），-online 已忽略` | 同上，名称带 `-online` 而合并目录没有给这个模型列出联网搜索：不追加 Google 搜索，其他后缀照常生效 |
| `模型目录没有给 <模型> 列出宽高比 <宽>:<高>，-<宽>x<高> 已忽略` | 同上，名称带宽高比后缀，而合并目录没有给这个模型列出这种宽高比（例如 `-9x21`；目录一种都没有列出时按官方说明的 14 种判断）：当作没带这个后缀，其他后缀与请求参数里写的宽高比照常生效。原先原样发给上游 |
| `<写法> 只对图片模型生效（<模型> 不是图片模型），已忽略，发出的请求与没写时相同` | OpenAI Chat 请求写了图片设置（`<写法>` 为客户端用的 `image_config`、`imageConfig`、`extra_body.google.image_config`，写在几处时都列出，以“、”分隔；null 不算），而模型不是图片模型（文本、语音、Omni 等；合并目录里查不到或目录取不到时同样；`<模型>` 为解析到的目录 ID，查不到时为请求的名称）：不解析、不报错，整个丢掉，发出的请求与没写时逐字节相同（自动工具、续写计划、随机后缀照旧）。规则见 [protocol.md](protocol.md#图片设置nb3) |
| `<写法>.background、task 只对 Nano Banana 3 这类图片模型生效，已忽略；宽高比与分辨率照常生效` | OpenAI Chat 的图片设置（`<写法>` 同上，几处都写了时以“与”连接）写了 `background` 或 `task`，模型是不在 NB3 范围的图片模型：两项不发送、不校验，宽高比、分辨率照常发送 |
| `图片设置在几处写得不同：<字段> 以 <写法> 为准` | OpenAI Chat 请求在 `image_config`、`imageConfig`、`extra_body.google.image_config` 里不止一处写了同一项，而且不一样：按这个先后取排在最前的一处。`<字段>` 为 `aspect_ratio`、`image_size`、`background`、`task`、`output_format`、`output_compression`，有几项时以“，”分隔，例如 `aspect_ratio 以 image_config 为准，image_size 以 imageConfig 为准`。写得一样（不分大小写）、或模型名后缀已经定下这一项时不写 |
| `输出格式只对 Nano Banana 3 这类图片模型在本机转换（<模型> 不在范围内），按模型原样返回` | Gemini 原生请求写了输出格式（`imageConfig.outputMimeType`、`outputCompressionQuality`、`imageOutputOptions`、`responseFormat.image.mimeType`），或 OpenAI Chat 的图片设置写了输出格式（`output_format`、`output_compression`，两种别名里还有 Gemini 的三种写法），而模型不在 NB3 范围（Gemini 含合并目录里查不到或目录取不到；Chat 为不在 NB3 范围的图片模型，不是图片模型时只写上面“只对图片模型生效”那一行）：不解析、不报错、不转换，按模型输出的格式原样返回。与背景、任务的说明同时出现时各写一行。规则见 [protocol.md](protocol.md#图片设置nb3) 的“本机输出格式转换” |
| `webp 不在本机转换（不引入新库），按模型原样返回` | NB3 的请求要求 webp 输出：本服务只用 Go 标准库，没有 webp 编码，按模型输出的格式原样返回 |
| `gif 不在本机转换（模型只输出单张图片），按模型原样返回` | NB3 的 `/v1/images/generations` 请求的 `output_format` 为 `gif`：模型不出动图，按模型输出的格式原样返回 |
| `透明背景不转成 JPEG，按模型原样返回` | NB3 的请求要求透明背景（`background` 为 `transparent`）又要 JPEG 输出（官方说明公开 API 这时返回 400）：JPEG 没有透明通道，不转换，按模型输出的格式原样返回 |
| `8K 图片不在本机转换，按模型原样返回` | NB3 的请求尺寸为 `8K`（含 `IMAGE_SIZE_EIGHT_K`）又要求了输出格式：图片可能几十 MB，不在本机转换，按模型输出的格式原样返回 |
| `图片 output_format=<格式>：本服务不转码，按模型输出的格式原样返回（响应的 output_format 为实际格式）` | 不在 NB3 范围的模型，`/v1/images/generations` 的 `output_format` 不是 `png`（gpt-image 客户端要求 `jpeg`、`webp` 等）：不转码，响应顶层 `output_format` 写实际格式（通常为 `png`）。NB3 的写法见上面几行 |
| `模型历史里有 <N> 个上游不接受的内联媒体，已去掉、不发给上游（原样发送会被拒绝；带思考签名的留下签名，从本服务链接恢复的换回链接文本） \| 类型=<类型> <个数>、…` | assistant（model）消息里有上游不接受的内联媒体（`application/octet-stream` 的二进制、AVIF、7z、Matroska、`audio/x-m4a` 等，规则见 [protocol.md](protocol.md) 的“模型历史里上游不接受的内联媒体”）：去掉后发送，原样发出会被上游以 400 拒绝、客户端回传同一段历史时整段会话每轮都 400。类型为去掉参数、转小写的基础类型（没有声明为“未声明”，写法不合规为“无法解析”），按出现顺序最多分别列 6 种、其余合计，不写媒体内容与客户端原文。按文件头认得出、只是标错类型的图片改成标准 MIME 发送，不记这一行 |
| `模型历史里有图片或图片前的文字没有带回思考签名，本服务也还原不到，照原样发送（官方说明多轮改图要带回签名，上游可能因此拒绝） \| <原因>=<N> \| …` | NB3 的多轮改图（五个生成入口）：至少有一处签名还原不到，图片照样发送，不写跳过校验值、不改成用户的参考图。原因只列个数不为 0 的：`没有登记的图片`（不是这个模型经本服务生成的，例如别的模型或客户端自己放进 assistant 消息的；客户端改动或重新压缩过；服务重启过，登记只在内存里；已淘汰）、`生成时上游没有给签名的图片`、`与生成时不同的图片前文字`（图片认得出，文字被客户端改过），后面附上已经还原的个数。经中转使用时每轮都出现“没有登记”，多半是中转或客户端重新编码了图片。要求分层 SVG（`svg_layering`）时先不写：任务真的发送时历史不发，只有下文的 `图片任务 svg_layering 只支持单轮对话…` 一行；任务没有发送（Build 通道、账户的目录行不在 NB3 范围）时写在 `task 未发送` 的说明之后，带账号 |

```text
WARN  service  图片 size 1024x1792 按最接近的宽高比 9:16 发送（不缩放、不裁切）
WARN  service  模型历史里有图片或图片前的文字没有带回思考签名，本服务也还原不到，照原样发送（官方说明多轮改图要带回签名，上游可能因此拒绝） | 没有登记的图片=1（不是这个模型经本服务生成的、图片内容变了、服务重启过，或登记已淘汰） | 生成时上游没有给签名的图片=1 | 与生成时不同的图片前文字=1 | 还原的图片=1
WARN  service  模型历史里有 2 个上游不接受的内联媒体，已去掉、不发给上游（原样发送会被拒绝；带思考签名的留下签名，从本服务链接恢复的换回链接文本） | 类型=image/avif 1、application/x-7z-compressed 1
```

NB3 的本机输出格式转换（见 [protocol.md](protocol.md#图片设置nb3)，含 `/v1/images/generations` 与 Responses 的 `image_generation` 工具的 `output_format`）在事件开始返回之后才进行，不能再写请求说明：一张图片没有转换时按模型原样返回，客户端照常收到 200；原因写进该请求在请求日志里的错误列（已有错误时不覆盖），错误列非空，所以这一行请求日志按“请求失败”（ERROR，`state=failed`）记，用量账本同样记为失败（与“媒体保存失败，本次改为内联输出”相同；超过像素上限不是出错，也这样记），排查记录与运行日志（WARN，带 `request_id`）写同一句。客户端已断开（转换前或等转换名额时）的不转换、不写：

| 错误列 | 含义 |
| --- | --- |
| `图片转码失败，本次按模型原样返回: <原因>` | 解码或编码失败（例如模型给了 webp 或内容残缺的图片），`<原因>` 为读取尺寸、解码或编码的错误 |
| `图片超过本机转换像素上限，本次按模型原样返回` | 图片宽×高超过 2000 万像素，不在本机转换 |

NB3 的 `/v1/images/generations`、`/v1/images/edits` 或 Responses 的 `image_generation` 工具要求 `output_format` 为 `svg`（分层 SVG 任务），模型回了图片却没有 SVG 时（官方说明可能只有 PNG 预览；这次的账户或通道没有发送任务时也一样，另有说明），排查记录与运行日志（WARN，带 `request_id`）写一行 `要求了 output_format svg，回复里没有 SVG，按模型给的图片返回（响应的 output_format 为实际格式）`。请求照常成功，不写错误列、不按失败记。`n` 大于 1 时有任何一次缺 SVG 就写，仍只写一行。

`/v1/images/generations`、`/v1/images/edits` 的 `n` 大于 1，第一次出了图、之后有几次没成功时，已生成的图片照常返回（200），排查记录与运行日志（WARN，带 `request_id`）写一行 `图片 n 次生成没有全部成功，已生成的照常返回（响应的 data 比 n 少）`，后面接 `n` 与各次的原因：没有图片的为 `第 <K> 次上游没有给图片（…）`（跳过、接着生成），出错的为 `第 <K> 次出错，不再继续: <错误>`（错误最多 300 字）。请求按成功记，不写错误列；用量含没有出图的那几次。

```text
WARN  图片 n 次生成没有全部成功，已生成的照常返回（响应的 data 比 n 少） | n=4 | 第 2 次上游没有给图片（结束原因 image_safety） | 第 3 次上游没有给图片（结束原因 stop），模型写了 44 字
```

这两个接口没有得到图片、按 400（内容拦截，或模型只回了文字）或 502 返回时，请求日志与用量账本的错误列写 `上游没有给图片（结束原因 <原因>）`，模型写了文字时加 `，模型写了 <N> 字`。只写字数，不写模型的原话（客户端收到的错误里有）；上游的结束说明另有一行“上游结束说明”。

Anthropic `max_tokens` 为 `0` 的预热请求不调用上游、不进入生成服务，没有请求进度；请求结果写一行 INFO `预热完成（max_tokens 为 0，未调用上游，不计入用量账本）`（带模型、没有账户，状态 `completed`；模型不存在的 404 照常记“请求失败”），预热请求（含这类 404）都不写入用量账本，开启 `REQUEST_BODY_LOG` 时也不保存正文；排查记录（`/trace/`）的时间线写一行 `max_tokens 为 0：只做提示缓存预热，不调用上游，返回空内容、stop_reason 为 max_tokens（input_tokens 为本地估算）`。

Omni 视频模型的请求在协议层整理时，每条说明在选号前写一条进度（WARN，来源 `service`）；发送前按所选账户的目录再整理时留下的新说明（协议层所用的合并目录与所选账户的目录不一致，例如别名目录缓存还没刷新；或协议层没有整理到的请求，例如启动期间别名目录取不到、目录没有列出视频选项的 Interaction 模型）同样写一条进度（WARN，来源为该账户，换号重试时每个账户各记各的）。两种都进入排查记录的 `timeline`，不影响响应（规则见 [protocol.md](protocol.md#omni-视频设置与模型名后缀)）：

| 消息 | 含义 |
| --- | --- |
| `CreateInteractionStream 不带工具，已忽略 <N> 个函数声明与 <M> 个 Google 工具（Omni 模型不调用工具）` | 发往 Interaction 模型（gemini-omni）的请求带了函数或 Google 工具（new-api 自动附带的 save_memory、delete_memory 等）：请求体不带工具、Omni 目录也没有 function_declarations，选号前去掉（与协议层整理无关，所有入口都记），原先按通用的 400 `Request contains an invalid argument.` 结束 |
| `Omni 模型不调用工具：对话历史里的 <N> 个函数调用、函数结果与代码执行已改为文本发送（CreateInteractionStream 只接受文本、图片与视频）` | 发往 Interaction 模型的对话历史里有函数调用、函数结果或代码执行（同一段对话先用其他模型调用过 save_memory 等、再切到 Omni；OpenAI 格式为 `tool_calls` 与 `role=tool` 的消息，经 new-api 的 Gemini 渠道为 `functionCall` 与 `functionResponse`）：选号前改为文本（`Tool call <名称>: <参数 JSON>`、`Tool result <名称>: <结果 JSON>`，结果没有名称时按调用 ID 取调用的名称；代码执行为 `Executable code (<语言>):` 与 `Code execution result (<结果>):`），tool 消息改为用户消息，保留上下文。原先选到账号后编码报 `contents[<N>]: this model only accepts text, image and video parts; this part type is not supported`，按 400 结束 |
| `未确认 CreateInteractionStream 的停止序列字段，已忽略 <N> 个停止序列` | 请求带了 stop sequences（OpenAI `stop`、Anthropic `stop_sequences`、Gemini `stopSequences` 等）：官网 Run settings 有 Add stop sequence，但没有 CreateInteractionStream 停止序列字段的现场证据，不猜字段号，也不在本地匹配，已清空，不再整次返回参数错误 |
| `模型名后缀指定的思考等级 <等级> 对 <模型> 不生效：模型目录没有思考等级（能力码 52），与官网一样不发送思考等级，已忽略后缀` | 模型名带 `-low`、`-high`、`-xhigh`、`-minimal`、`-medium` 或 `-128`，而模型目录没有思考等级（如 `gemini-omni-1.2-flash`，官网页面没有 Thinking level）：请求体不带 GenerationConfig field 6（与官网一致），后缀不改思考参数（协议层整理时记） |
| `客户端的思考参数（reasoning_effort=<值>、思考预算=<N>）对 <模型> 不生效：模型目录没有思考等级（能力码 52），与官网一样不发送思考等级` | 同上，思考参数来自请求字段（OpenAI `reasoning_effort`、Anthropic `thinking.budget_tokens`、Gemini `thinkingConfig` 等）：按所选账号的目录发送前记（来源为该账号，换号时各记各的；协议层记过的同一条不重复） |
| `视频时长 <N> 秒不是模型可选的时长（<MIN>–<MAX> 秒、步长 <STEP>），按最接近的 <M> 秒发送` | 时长超出模型目录 `video_duration_range` 的范围或不在步长上 |
| `视频宽高比 <值> 不是模型选项，按最接近的 <16:9 或 9:16> 发送` | 宽高比不是 16:9、9:16 |
| `视频分辨率 <值> 不是模型选项，按最接近的 <分辨率> 发送` | 分辨率不在模型目录 `video_output_resolutions` 中（如 `2160p`、`1440p`）；目录的 `368p` 与请求的 `360p` 都按 `360p` 发送，不记这一行 |
| `视频任务 edit 不带输出格式，宽高比、时长与分辨率不发送` | 编辑任务同时设置了宽高比、时长或分辨率（编辑请求与官网一样不带输出格式） |
| `视频模型忽略系统提示：已去掉 <N> 字的系统提示，不发给上游（OMNI_IGNORE_SYSTEM_PROMPT）` | `OMNI_IGNORE_SYSTEM_PROMPT=true`（默认）且请求带了客户端的系统提示（OpenAI `system`、`developer` 消息，Responses `instructions`，Anthropic `system`，Gemini `systemInstruction`，Interactions `system_instruction`）：已去掉，不发给上游。`<N>` 为去掉的字数（多段系统提示按协议拼接后计，不写提示原文）；Anthropic `messages` 里有 `system` 角色消息时写成 `已去掉 <N> 字的系统提示（其中 <M> 条为 system 角色消息），不发给上游（OMNI_IGNORE_SYSTEM_PROMPT）`（这些消息整轮去掉，字数不计 `<system-reminder>` 包裹）。协议层按别名目录没有认出 Omni（启动期间别名目录取不到、别名目录缓存还没刷新）时，由生成服务按所选账户的目录在发送前去掉并记同一行，来源为该账户。Chatbox 等客户端自动加的系统提示会让 Omni 只回文字，关闭该设置后不再记这一行 |
| `视频模型忽略系统提示：请求除系统提示外没有对话消息，保留 <N> 字的系统提示（按用户消息发送）（OMNI_IGNORE_SYSTEM_PROMPT）` | 同上，但请求只有系统提示（例如只有 `systemInstruction`、只有 `system` 消息）：去掉后请求就空了，保留并由生成服务作为用户消息发送 |
| `视频模型忽略系统提示：已去掉 <N> 字的系统提示，不发给上游；请求除系统提示外没有对话消息，保留 <M> 条 system 角色消息（<K> 字，按用户消息发送）（OMNI_IGNORE_SYSTEM_PROMPT）` | 同上，但 Anthropic 请求除顶层 `system` 外只有 `messages` 里的 `system` 角色消息：只去掉顶层 `system`（不作为系统指令发给 Omni），这些消息照常按用户消息发送。没有顶层 `system` 时写成 `视频模型忽略系统提示：请求除系统提示外没有对话消息，保留 <M> 条 system 角色消息（<K> 字，按用户消息发送）（OMNI_IGNORE_SYSTEM_PROMPT）`，请求原样发送 |
| `模型名后缀指定的视频任务 <任务> 只能在对话第一轮使用，这是多轮对话（已有模型回复），已忽略任务、按未指定任务发送` | 任务只来自模型名后缀（`-edit`、`-extend`、`-t2v`、`-i2v`、`-r2v`，new-api 的静态模型映射只能这样传）而对话已有模型回复：忽略任务，不再返回 400；请求字段里显式写的任务照旧返回 400 |
| `回传历史里本服务的媒体链接没能恢复为媒体输入，按链接文本发送 \| 不在媒体目录（已清理或不是本服务的链接）=<N>（<文件>…） \| 超出单次请求恢复上限 64MB=<N>（<文件>…，较新的消息优先）` | 按恢复规则该恢复为媒体输入的本服务 `/media/` 链接、`fileData` 或外部地址没能恢复（文件已过期清理、读取失败、别的站点同样路径的地址，或一次请求合计超过 64MB）：按链接文本发送，原先静默。每类最多列出 3 个文件（哈希前 12 位加扩展名），一次请求一行；所有模型都记，Omni 的候选更多（assistant 视频链接、用户正文里的链接，见 [protocol.md](protocol.md)） |

```text
WARN  service  未确认 CreateInteractionStream 的停止序列字段，已忽略 1 个停止序列
WARN  service  视频时长 30 秒不是模型可选的时长（4–15 秒、步长 1），按最接近的 15 秒发送
WARN  account@example.com  视频时长 15 秒不是模型可选的时长（4–8 秒、步长 1），按最接近的 8 秒发送
WARN  service  模型名后缀指定的视频任务 edit 只能在对话第一轮使用，这是多轮对话（已有模型回复），已忽略任务、按未指定任务发送
WARN  service  视频模型忽略系统提示：已去掉 28 字的系统提示，不发给上游（OMNI_IGNORE_SYSTEM_PROMPT）
WARN  account@example.com  视频模型忽略系统提示：已去掉 28 字的系统提示，不发给上游（OMNI_IGNORE_SYSTEM_PROMPT）
WARN  service  回传历史里本服务的媒体链接没能恢复为媒体输入，按链接文本发送 | 不在媒体目录（已清理或不是本服务的链接）=1（3f9a0c1d2e4b….mp4）
```

图片模型按所选账户的目录行发送时偏离客户端要求的地方（Nano Banana 3 一代，判定见 [protocol.md](protocol.md) 的 ListModels 一节“NB3 范围”），在选中账户之后、发送之前写一条进度（WARN，来源为该账户；换号时各记各的；请求在本地校验不过而返回 400、不发上游时不写）：

| 消息 | 含义 |
| --- | --- |
| `模型目录不设输出上限（没有能力码 64），客户端的最大输出未发送` | NB3 范围的模型目录没有能力码 64：与官网一样不发最大输出（GenerationConfig field 4）。客户端给了最大输出（OpenAI `max_tokens`、Gemini `maxOutputTokens` 等）时写这一行；请求日志的“最大输出”一列照旧记客户端的值；`MIN_OUTPUT_TOKENS` 不起作用，不写“已提高到”（不发最大输出） |
| `模型目录没有输出上限也没有能力码 64，客户端也没给最大输出，最大输出未发送（原先在本地报错）` | 不在 NB3 范围的图片模型（能力码 21、没有视频码 20）目录既没有输出上限也没有能力码 64，客户端也没给正数的最大输出：原先在本地报“模型目录缺少有效 output token limit”（对外 500），现在不发最大输出、照常生成。客户端给了最大输出时照旧发送，不写这一行 |
| `模型目录给这个图片模型标了 Interaction 配置（field 79），本服务按 GenerateContent 发送` | 图片模型的目录行带 field 79（agent，或与 Omni 相同的 `[null,null,false,2]`）：不当成 Interaction 模型，照常按 GenerateContent 图片模型发送（见 [protocol.md](protocol.md) 的 Omni Interaction 一节） |
| `Build 通道不带图片背景与任务（与原项目相同），background、task 未发送` | NB3 的请求带了背景或任务（Gemini 原生 `imageConfig.background`、`imageConfig.task`、`responseFormat.image.background`，Interactions 的 `response_format.background`、`generation_config.image_config.task`，OpenAI Chat 的 `image_config.background`、`image_config.task` 与别名里的同名项，OpenAI Images 与 Responses 的 `image_generation` 工具的 `background`、`output_format:"svg"`），这次经 Build 通道发送：Build 的 `imageConfig` 只写宽高比与尺寸，两项都不发 |
| `所选账户的模型目录没有背景选项（能力码 102），background 未发送` | 协议层按各账户合并后的目录收下了背景，这次选中账户的目录行却没有能力码 102：不发背景，其余照发 |
| `所选账户的模型目录不在 Nano Banana 3 范围，<字段> 未发送` | 这次选中账户的目录行不在 NB3 范围（例如这个账户的目录还没有 NB3 的新字段）：`task` 不发；`background` 只在目录行带能力码 102 却不是图片模型（或带视频码 20）时这样写，否则写上一行。不在范围的账户发出的请求与没写这些字段时相同 |
| `Nano Banana 3 不支持 512 分辨率（官方说明），按最小的 1K 发送` | NB3 的请求写了 512（Gemini 的 `imageConfig.imageSize`、`responseFormat.image.imageSize`，含枚举名 `IMAGE_SIZE_FIVE_TWELVE`；OpenAI Chat 的 `image_config.image_size` 与别名里的同一项；模型名后缀 `-512`；Interactions 的 `response_format.image_size`、`generation_config.image_config.image_size`），这次选中账户的目录行属于 NB3 范围：Playground 与 Build 都改发 1K，不管目录列没列 512。官方只说明公开 API 不支持，网页协议是否同样不收没有证实。目录行不在 NB3 范围的账户与旧图片模型照旧发送 512，不写这一行；`/v1/images/generations`、`/v1/images/edits` 与 Responses 的 `image_generation` 工具在选号前已经改好（见上文）。放大任务真的发送时例外：512 不发、按没写处理（目录默认的 2K），不写这一行，写下文 `图片任务 upscale 的目标分辨率只能是…` 一行 |
| `Nano Banana 3 的像素尺寸与宽高比不能一起写（官方说明），按像素尺寸发送，宽高比未发送` | NB3 的请求写了像素尺寸（如 `768x512`；Gemini 的 `imageConfig.imageSize`、`responseFormat.image.imageSize`，OpenAI Chat 的 `image_config.image_size` 与别名里的同一项，Interactions 的 `response_format.image_size`、`generation_config.image_config.image_size`），又有宽高比（同一处的宽高比，或模型名后缀 `-16x9` 等），这次选中账户的目录行属于 NB3 范围：Playground 与 Build 都只发像素尺寸。官方只说明公开 API 两样都写会返回 400，网页协议是否同样拒绝没有证实。目录行不在 NB3 范围的账户与旧图片模型照旧两样都发，不写这一行 |
| `所选账户的模型目录没有列出宽高比 <宽>:<高>，模型名后缀 -<宽>x<高> 的宽高比未发送[，按请求参数里的宽高比发送]` | NB3 的模型名带宽高比后缀，合并目录列出了这种宽高比，这次选中账户的目录行却没有列出：不发后缀的宽高比，其余照发；请求参数里另写了宽高比时改发那一个（带上方括号里的一句，不写它的值），两处写得一样时照发、不写这一行。请求参数里写的宽高比不看目录，不写这一行；请求同时写了像素尺寸时只写上一行 |
| `Nano Banana 3 不支持结构化输出（官方说明），<字段> 未发送，其余照常发送，回复不一定是 JSON` | NB3 的请求要求结构化输出：OpenAI Chat 的 `response_format`、Responses 的 `text.format`（`json_object`、`json_schema`），Messages 的 `output_config.format`、`output_format`，Gemini 的 `responseMimeType`（`text/plain` 以外的值）、`responseSchema`、`responseJsonSchema`、`responseFormat.text`，Interactions 的 `response_format`（`type` 为 `text`、`mime_type` 为 `application/json`）。这次选中账户的目录行属于 NB3 范围时，Playground 与 Build 都不发。`<字段>` 为去掉的项，以“、”分隔，不分入口都写 Gemini 的字段名：`responseMimeType`（JSON 模式）、`responseSchema`（JSON Schema）；不写 Schema 内容。账本的 `req_flags` 按客户端的请求照旧记 `schema`。官方只说明公开 API，网页协议是否同样拒绝没有证实。目录行不在 NB3 范围的账户与旧图片模型照旧发送，不写这一行 |
| `Nano Banana 3 不收 responseMimeType（官方说明），纯文本格式未发送（与没写相同）`（INFO） | NB3 的请求只写了纯文本格式（Gemini 的 `responseMimeType:"text/plain"`、`responseFormat.text.mimeType:"TEXT_PLAIN"`，Interactions 的 `mime_type:"text/plain"`），没有要求结构化输出：纯文本本来就是默认值，不发也不影响结果，所以是 INFO |
| `所选账户的模型目录不在 Nano Banana 3 范围，image_size auto 未发送（按没写处理）` | OpenAI Chat 的 `image_config.image_size`（或别名里的同一项）为 `auto`，或 `/v1/images/edits` 没写尺寸、输入图片都在 1K 以内（按 `auto` 处理），协议层按合并目录判为 NB3 范围，这次选中账户的目录行却不在 NB3 范围：不把 `auto` 字样发给不认它的模型，按没写尺寸处理（Chat 写的各项都清掉时与没写 `image_config` 相同，例如旧编码器默认 `[null,"1K"]`）。Gemini 原生写的 `imageSize:"auto"` 照旧原样发送，不写这一行 |
| `模型目录没有给图片模型 <模型> 列出这些工具，已忽略、不发给上游：<清单>[；tool_choice <取值> 一并忽略][；照常发送：<保留清单>]` | 图片模型（能力码 21、没有视频码 20，NB3 与旧图片模型都算）的请求带了这次选中账户的目录行没有列出的工具（new-api、Cherry Studio 等自动附带的 `save_memory` 等函数、联网搜索、代码执行、读网页）：这些工具不发给上游，请求照常出图。原先在本地返回通用的 400 `Request contains an invalid argument.`、不发上游，访问日志错误列为 `AI Studio 请求参数无效: 模型 "<模型>" 不支持 function declarations`（或 `google_search`、`code_execution`、`url_context` 等）。`<清单>` 各项以“、”连接，按函数、搜索（网页、图片）、其余 Google 工具（按请求顺序）排列，写法为 `<N> 个函数声明（能力码 10）`、`google_search（能力码 12）`、`image_search（能力码 54）`、`code_execution（能力码 9）`、`url_context（能力码 13）`、`google_maps（能力码 58）`，同一工具只列一次；Gemini 的 snake_case 工具键与 new-api 的伪函数名 `googleSearch`、`codeExecution`、`urlContext` 按映射后的工具列（伪函数列作 `google_search` 等，不算函数声明；tool_choice 指定伪函数名时按 `required` 写，见 [protocol.md](protocol.md#函数与-google-工具)）。去掉了函数或什么都不剩时，客户端的 tool_choice 一并忽略，写成 `tool_choice required`、`tool_choice validated` 或 `tool_choice 指定的函数 <函数名>、…`（auto 与 `parallel_tool_calls` 不写），系统指令里为这些工具追加的要求一并撤回。还有工具照常发送时列在 `照常发送：` 之后（`<N> 个函数声明`、`google_search`、`image_search` 与其余 Google 工具名）。访问日志的工具统计、请求形态标志与排查记录的参数快照照旧按客户端原样记；countTokens 不去掉工具，不写这一行。Google Maps 与 Code Execution、URL Context 同时使用是与目录无关的写法冲突，在去掉之前按客户端原来的工具判断，照旧本地返回 400（错误列 `AI Studio 请求参数无效: google_maps 不能与 code_execution 或 url_context 同时使用`），不写这一行。文本、Omni、视频、语音模型目录缺能力时照旧返回 400，不写这一行 |
| `模型目录没有给图片模型 <模型> 列出函数声明能力（能力码 10）：对话历史里的 <N> 个函数调用、函数结果与代码执行已改为文本发送` | 图片模型（同上）这次选中账户的目录行没有函数声明能力，对话历史里却有函数调用、函数结果或代码执行（同一段对话先用文本模型调用过 `save_memory` 等函数、再切到图片模型；OpenAI Chat 为 `tool_calls` 与 `role=tool` 的消息，Responses 为 `function_call` 与 `function_call_output`，Anthropic 为 `tool_use` 与 `tool_result`，Gemini 为 `functionCall`、`functionResponse`、`executableCode` 与 `codeExecutionResult`）：发送前改为文本，写法与 Omni 相同（`Tool call <名称>: <参数 JSON>`、`Tool result <名称>: <结果 JSON>`，结果没有名称时按调用 ID 取调用的名称；代码执行为 `Executable code (<语言>):` 与 `Code execution result (<结果>):`），tool 消息改为用户消息，保留上下文。`<N>` 为改写的个数。原先原样发给没有函数能力的图片模型。与请求带不带工具无关；同时去掉了工具时写在上一行（NB3 图片任务时为下一行）之后。countTokens 不改写，不写这一行；目录列出码 10 的图片模型与文本、视频等其他模型照旧原样发送（Omni 另有一行，见上文） |
| `图片任务 <upscale\|svg_layering> 不带工具（与官方说明一致），已忽略、不发给上游：<清单>[；tool_choice <取值> 一并忽略]` | NB3 的放大（`upscale`）或分层 SVG（`svg_layering`）任务真的发送（Playground 通道、这次选中账户的目录行属于 NB3 范围），请求却带了工具（客户端附带的函数、联网搜索、代码执行、读网页，含 `-online` 追加的联网搜索）：官方说明这两种任务不带工具，整组不发给上游、不看目录，任务照常发送。`<清单>` 与 tool_choice 的写法同 `模型目录没有给图片模型 <模型> 列出这些工具…` 一行，清单不带能力码（`<N> 个函数声明`、`google_search`、`image_search`、`code_execution`、`url_context`、`google_maps`）；系统指令里为这些工具追加的要求一并撤回。写这一行时不写按目录去掉的那一行；历史改为文本的一行写在它之后。Build 通道与不在 NB3 范围的账户不发任务（见上文 `task 未发送` 的说明），工具照按目录去掉的规则处理；countTokens 不去掉工具，不写这一行 |
| `图片任务 upscale 放大最近一条带图片的消息里的 <N> 张图片：最后一轮没有可放大的图片，它之后的 <M> 条消息未发送（官方说明放大的这一轮不能有文字）` | NB3 的放大任务真的发送（条件同上一行），客户端最后一轮没有图片（例如聊天里写“放大到 4K”）：对话停在最近一条带图片的消息，之后的消息不发。这一行与下面几行每去掉一样各写一行，没有去掉就不写；写在工具与历史改写的说明之后。规则见 [protocol.md](protocol.md#gemini-generatecontent) 的“NB3 的放大与分层 SVG 任务只发官方说明收的内容” |
| `图片任务 upscale 的这一轮只收图片（官方说明），<N> 段文字未发送` | 要放大的这一轮用户消息里除图片外还有文字（OpenAI Chat 的请求通常带着提示词）：只发图片。说明不带文字内容 |
| `图片任务 upscale 的这一轮只收图片（官方说明），<N> 个不是图片的附件或工具内容未发送` | 同上，这一轮里有 PDF、音频、视频或工具结果 |
| `图片任务 <upscale\|svg_layering> 不收参考图角色（官方说明），<N> 个角色的说明未发送[，其中 <M> 张遮罩图片一并未发送]` | 要放大或分层的这一轮的图片标了底图或遮罩（Gemini 的 `imageMetadata.referenceType`、Interactions 的 `annotations`；分层 SVG 另有 `/v1/images/edits` 的 `mask`）：角色的英文说明不发；遮罩图片也不发，否则会被当成另一张要处理的图。底图照发 |
| `图片任务 upscale 保持输入图片的宽高比（官方说明不能指定），宽高比未发送` | 放大任务带了宽高比（图片设置里写的，或模型名后缀 `-16x9` 等给的） |
| `图片任务 upscale 保持输入图片的背景（官方说明不能指定），background 未发送` | 放大任务带了背景；写这一行时不再写 `background 未发送` 的其他几行 |
| `图片任务 upscale 的目标分辨率只能是 2K、4K、8K（官方说明），请求的分辨率未发送，按没写处理` | 放大任务要求 `512`、`1K` 或像素尺寸（如 `768x512`）：不发，按没写处理（发目录默认的 2K）；不再写 512 改按 1K 的一行 |
| `图片任务 upscale 放大到 8K 至少要约 2K 的输入图片（官方说明：面积大于约 210 万像素，或长边不小于 4096），太小的图片：<宽x高>[、<宽x高>…]；照原样发送，上游可能拒绝，可以先放大到 2K 再放大到 8K` | 放大到 8K 而输入图片太小：不替客户端换尺寸，照原样发送。读不出大小的图片（文件 ID、地址、HEIC 等）不算 |
| `图片任务 upscale 不收系统指令（官方说明），系统指令未发送` | 放大任务带了客户端的系统提示（OpenAI `system` 消息、Gemini `systemInstruction` 等）；本服务为工具追加的要求不算 |
| `图片任务 svg_layering 只支持单轮对话（官方说明），其余 <N> 条消息未发送[，带上了其中最近一条带图片的消息里的 <M> 张图片]` | NB3 的分层 SVG 任务真的发送，对话却有多轮：只发最后一轮用户消息；它没有图片时带上前面最近的图片（“把刚才那张图分层”）。末尾几条用户消息合成一条不算去掉、不写 |
| `历史以模型消息结尾，图片任务 <upscale\|svg_layering> 不发送本服务在末尾补的“请接着写”用户消息`（INFO） | 历史停在模型消息（官方放大上一张图的写法）时，协议层在选号之前补了一条请模型接着写的用户消息，任务真的发送时不发它 |

```text
WARN  account@example.com  模型目录不设输出上限（没有能力码 64），客户端的最大输出未发送
WARN  account@example.com  Nano Banana 3 不支持 512 分辨率（官方说明），按最小的 1K 发送
WARN  account@example.com  Nano Banana 3 的像素尺寸与宽高比不能一起写（官方说明），按像素尺寸发送，宽高比未发送
WARN  account@example.com  Nano Banana 3 不支持结构化输出（官方说明），responseMimeType、responseSchema 未发送，其余照常发送，回复不一定是 JSON
WARN  account@example.com  模型目录没有给图片模型 gemini-nano-banana-3 列出这些工具，已忽略、不发给上游：1 个函数声明（能力码 10）；tool_choice required 一并忽略
WARN  account@example.com  模型目录没有给图片模型 gemini-nano-banana-3 列出这些工具，已忽略、不发给上游：code_execution（能力码 9）、url_context（能力码 13）；照常发送：google_search
WARN  account@example.com  模型目录没有给图片模型 gemini-nano-banana-3 列出函数声明能力（能力码 10）：对话历史里的 2 个函数调用、函数结果与代码执行已改为文本发送
WARN  account@example.com  图片任务 upscale 不带工具（与官方说明一致），已忽略、不发给上游：google_search
WARN  account@example.com  图片任务 upscale 放大最近一条带图片的消息里的 1 张图片：最后一轮没有可放大的图片，它之后的 1 条消息未发送（官方说明放大的这一轮不能有文字）
WARN  account@example.com  图片任务 upscale 保持输入图片的宽高比（官方说明不能指定），宽高比未发送
WARN  account@example.com  图片任务 svg_layering 只支持单轮对话（官方说明），其余 2 条消息未发送，带上了其中最近一条带图片的消息里的 1 张图片
INFO  account@example.com  历史以模型消息结尾，图片任务 upscale 不发送本服务在末尾补的“请接着写”用户消息
```

Nano Banana 3（模型名含 `nano-banana-3`，或用它的目录别名请求）不加零宽随机后缀（`REPEAT_PROMPT_NONCE`），也不按 `MIN_OUTPUT_TOKENS` 提高最大输出，与模型名含 `image` 的图片模型相同；`nano-banana-2.1` 等名字不含 `image` 的图片模型照旧：请求没有图片设置、输出模态只有文字时照常加随机后缀、按 `MIN_OUTPUT_TOKENS` 提高最大输出。

客户端给出的最大输出超过所选账户的模型单轮上限、又不接着写下一段时，只能写到单轮上限为止，发送前写一条进度（INFO，来源为该账户）：`客户端最大输出 <N> 超过模型单轮上限 <M>，按 <M> 发送（官网分段只在 Playground、能力码 91 的模型上进行）`。常见于没有能力码 91 的模型与经 Build 发送的请求；图片、语音、Omni 请求，以及抗截断关闭的 `long-` 经 Build 发送时同样写。同一个请求里相同的一行只写一次，换号、改用其他模型后上限不同时才再写。照官网分段的请求不写；`long-`、`full-` 请求不按客户端的值发送，也不写，实际的总上限见访问日志的最大输出一栏与每轮进度的 `总上限`（[自动续写与抗截断](#自动续写与抗截断long---full-)）。

不带前缀的请求照官网分段而客户端的值超过总上限（65536；所选账户的模型单轮上限更高时为单轮上限）时，改写这一行（INFO，来源为该账户，时机与去重同上）：`客户端最大输出 <N> 超过普通请求的总上限 <M>，按 <M> 分段发送`。访问日志的最大输出一栏同时写 `<N>，已封顶到 <M>`（见 `max_output_tokens` 的说明）。

```text
INFO  account@example.com  客户端最大输出 70000 超过模型单轮上限 65536，按 65536 发送（官网分段只在 Playground、能力码 91 的模型上进行）
INFO  account@example.com  客户端最大输出 100000 超过普通请求的总上限 65536，按 65536 分段发送
```

OpenAI Chat 与 Responses 请求里的 `top_k` 不是可用的非负整数时按没写处理，选号前写一条进度（INFO，来源为 `service`），访问日志的 `top_k` 为 `默认`。原因为 `<值> 不是可用的非负整数`、`不是数字`（不写客户端给的内容）或 `超出范围`：

```text
INFO  service  请求里的 top_k -1 不是可用的非负整数，已忽略，按模型目录的默认值
```

Omni（Interaction 模型）的 PNG、JPEG、WebP、HEIC、HEIF、BMP、TIFF 图片按官网直接内联发送（GIF 转为 PNG），不需要 Drive；带视频、音频、文档（及不能内联的图片）的请求按 Drive 授权选号（规则见 [protocol.md](protocol.md#omni-interaction)）。请求时间线另有这些进度，不进运行日志、也不逐个请求写 `账号切换`：

| 进度 | 级别 | 含义 |
| --- | --- | --- |
| `Omni 图片按官网内联发送，不经 Drive \| 图片=<N> \| 字节=<B>B \| 格式=<格式 张数>、…` | INFO | 请求里有能内联的图片（按文件头识别，MIME 为空或 octet-stream 的也算；用户附件、会移到用户 step 的模型历史图片、从本服务链接恢复的图片都算）：在选号前整理时写一行，图片按官网的 Content field 2 内联发送（官网前端的枚举表：PNG 1、JPEG 2、WebP 3、HEIC 4、HEIF 5、BMP 8、TIFF 9，原字节），不上传 Drive、不换 Drive token；只有这些图片时与纯文本请求一样选号，号池里任何账号都能处理。`格式` 按格式名排序列出各格式的张数（转成 PNG 的 GIF 计为 PNG），例如 `HEIC 1、PNG 2`。有 GIF 时后面附 `\| GIF 转为 PNG=<N> \| GIF=<B>B \| PNG=<B>B`（取首帧转成 PNG 后按枚举 1 发送；客户端经各协议内联的 GIF 在解析请求时已转成 PNG，同样计入） |
| `Omni 图片无法内联，改走 Drive（需要有 Drive 授权的账号） \| 张数=<N> \| 原因=<原因>` | WARN | 请求里有不能内联的图片：官网枚举表里没有的格式（AVIF、SVG、ICO 等，原因为 `contents[<i>] 的 image/avif 图片不是能内联的格式（PNG、JPEG、WebP、HEIC、HEIF、BMP、TIFF 与 GIF），不能内联`）、画布超过 4096×4096 的 GIF、转出的 PNG 超过单次请求 64MB 的转换上限（客户端带的与从本服务链接恢复的 GIF 合计，原因为 `contents[<i>] 的 GIF 转为 PNG 后超过单次请求的转换上限 64MB（一次请求转出的 PNG 合计）`，协议层已转好的换回原 GIF 上传）、解码失败或数据与声明的格式不符（原因为 `contents[<i>] 声明为 image/png，数据的文件头却不是 PNG、JPEG、WebP、HEIC、HEIF、BMP、TIFF 与 GIF，不能内联`）；这些图片与视频一样先上传 Drive，原因只写第一张。号池里没有 Drive 授权的账号时随 400 返回英文说明（请改用 PNG、JPEG 或 WebP） |
| `账号没有 Drive 授权，Omni 的视频（及不能内联的图片）无法发送，换有 Drive 授权的账号 \| 附件=<N> \| 原始=<B>B` | WARN | 选到的账号上传附件时没有 Drive 授权（`GenerateAccessToken` 返回 401 / 协议错误码 16，或 24 小时内记着它返回过），附件仍是 inline data：不调用生成，排除这个账号换号；不冷却、不计入连续失败上限、不退避、不计入出口判定，只受每请求换号硬上限（8 个账号）约束，换满时写 `已尝试 8 个账号，不再换号`，号池里有记着 Drive 可用的账号时按 429 结束，否则按 503 结束（带图片的请求先被 403 拒绝、写了 `换一个账户再试` 之后换满时按带图被拒的 400 结束，见下文 `没有换到其他账户` 那一行）。指定账号的请求写 `账号没有 Drive 授权，Omni 的视频（及不能内联的图片）无法发送（指定账号，不能换号）` 并按 400 结束 |
| `号池里没有已知或可能有 Drive 授权的账号，Omni 的视频（及不能内联的图片）无法发送，按 400 返回 \| 候选=<N> 个都记着 Drive 不可用` | WARN | 候选（支持该模型的就绪账号，冷却中的也算）全部记着 Drive 不可用：不选号，按 400 `FAILED_PRECONDITION` 返回英文说明。经本服务的登录流程登录（账户页“登录”）能让账号获得 Drive 授权。候选集为空（账号都需要登录、不可调度）时不写这一行，与纯文本请求一样按号池暂时不可用返回 503 |
| `可能有 Drive 授权的账号本请求都试过或现在用不了，Omni 的视频（及不能内联的图片）无法发送，按 429 返回 \| 可用=<N> 个 \| 未知=<M> 个` | WARN | 号池里有记着 Drive 可用或状态未知的账号，但本请求都试过（或记着可用的账号现在用不了、状态未知的也试完了）：不再选号，按号池繁忙返回 429（Retry-After 10 秒），不按“号池里没有 Drive 授权的账号”返回 400。记着可用的账号只是在忙时照常排队，不写这一行；排队超过主用模型的排队预算时写 `主用模型排队超过 …，立即返回 429`。之前有没等到关闭就换走的原账号时先写 `可能有 Drive 授权的账号本请求都试过，回到原账号等待 Worker 恢复后重放 \| 原因=<错误>`（候选只剩记着不可用的账号时开头为 `号池里没有可用的 Drive 授权账号`），等它的 Worker 关闭结束后在原账号重放 |
| `<原因>，回传历史里恢复的 <N> 个媒体按链接文本发送（Omni 的视频及不能内联的图片需要 Drive 授权）` | WARN | 这一轮需要 Drive 的内联媒体全部是从本服务媒体链接恢复出来的（上一轮生成的视频或不能内联的图片、较早消息里粘贴的 `/media/` 链接；恢复出来的 PNG、JPEG、WebP 等直接内联，不算），客户端没有自己带需要 Drive 的附件、也没有指定视频任务，又取不到有 Drive 授权的账号：把这些媒体换回链接文本，按普通请求选号与发送（模型看不到原视频），不返回 400 或 503。恢复出视频时与客户端附件一样选号（照常排队、冷启动），原因只会是 `号池里没有可用的 Drive 授权账号`、`可能有 Drive 授权的账号本请求都试过或现在用不了`、`记着 Drive 可用的账号都在冷却（<错误>）`（排队等不到的长时间冷却）、`已试 <N> 个账号都没有 Drive 授权`（换满每请求换号硬上限）或 `指定账号没有 Drive 授权`；只恢复出不能内联的图片（如数据损坏的图片、超大 GIF）时另有 `没有记着 Drive 可用的账号，试过的状态未知账号也没有 Drive 授权`、`没有记着 Drive 可用的账号，也没有 Worker 已就绪的状态未知账号可试`、`没有记着 Drive 可用的账号，Worker 已就绪的状态未知账号现在也取不到`、`有 Drive 授权的账号现在都取不到（<错误>）`（记着可用的账号都在忙，只用已启动的 Worker 最多等 10 秒） |

不指定账户、不绑定文件的生成请求（所有模型）选号没有候选、而这次没有候选就是请求的最终错误时（号池目录列出了请求的模型，选号前已核对；之前没有失败的尝试），生成服务核对一次原因（同一选择条件与目录版本下的结果缓存几秒：模型不在列时 5 秒、在列时 1 秒，配置错误时不在账户池锁内为每个请求遍历全部账户）。换号用尽（能接的账号都试过、都失败）后的选号没有候选时请求按上一次尝试的错误结束，不核对、不写这一行。例外是试用档（`TRIAL_PLAN_MODE` 不是 `off`）：上一次尝试在“订阅不含此模型”的 403 上学到了试用档记录时，学完之后的选号没有候选、或换号次数随之用完，都核对一次：模型已不在这个入口的模型列表里（默认地址借用补充池服务付费模型时，补充池里也没有付费号能接）时写下面不在列的一行、按 404 结束，不再按那次 403 返回；仍在列（还有付费号）时不写这一行，结局与没有试用档号时相同：本请求有过额度失败（付费号刚被额度 429 冷却）就按额度不足 429 结束（学完之后的选号没有候选与换号次数用完两处同口径），付费号此刻在冷却（不是本请求遇到的）时按全部冷却 429（`Retry-After` 为它真实的恢复时间），付费号在忙时照常排队，付费号这次请求里已以别的原因失败（5xx 等）时照旧按那次 403 结束。连着碰到 8 个还没认出的试用档号、到每请求换号硬上限时模型仍在列（还有没认出的号），照旧按那次 403 结束。按结果写一行（来源 `service`）：

| 消息 | 级别 | 说明 |
| --- | --- | --- |
| `选号没有候选，逐个账户核对却还有候选（候选索引与账户状态不一致，或核对前账户状态刚变化），重试一次选号 \| <核对摘要>` | ERROR | 选号按候选索引分类没有候选，逐个账户核对（与候选索引同口径的参考实现）却还有：候选索引与账户状态不一致（假设，没有找到会造成它的代码路径），或核对前账户状态刚变化。候选索引没有候选时作废它（摘要末尾 `已作废候选索引（下次选号重建）`），按同样的条件重试一次选号，不占换号次数；输入超限后的再试（只取立即可用的账号、限定更高权益的账号）不重试，按输入超限结束。这是兜底：线上 Omni 只带图片的请求同一秒以 `没有符合条件的 AI Studio 账户` 结束、纯文字正常的根因尚未查明，选号条件与内容无关，不能确定是这一种原因。出现这一行请把整行连同前后的请求日志反馈 |
| `选号没有候选：模型不在这个号池的模型列表里，按 404 返回 \| <核对摘要>` | WARN | 目录列出该模型的账户都因权益、方法或启用的上游通道接不了（`/v1/models` 同样不列出它）：长期状态，对外按 404 `NOT_FOUND` 返回写明原因类别的英文说明（见 [protocol.md](protocol.md)）。只因试用档记录（订阅不含此模型），或只因它与权益不符时原因为试用档（`no account in this pool is on a Google AI plan that includes this model`），请求不发给 Google，`MODEL_FALLBACKS` 照常改用；默认地址借用补充池、补充池里能接的号都只因试用档接不了时同样按试用档，摘要末尾另有 `补充池=只因试用档接不了` |
| `选号没有候选：模型在这个号池的模型列表里，暂时没有账户能接，按 503 返回 \| <核对摘要>` | WARN | 模型在列（没有重试，或重试一次后仍没有候选）：对外按 503 `UNAVAILABLE` 与 `Retry-After` 返回 |

核对摘要为 `模型=<模型> \| 号池=<号池> \| 可用通道=<通道> \| 条件=<选择条件> \| 限定=<N> \| 排除=<N> \| 目录列出=<N> \| 停用=<N> \| 不可调度=<N> \| 不在选号范围=<N> \| 权益不符=<N> \| 方法不符=<N> \| 所选通道不支持=<N> \| 可接=<N> \| 排空中=<N> \| 模型列表=<列出或不列出> \| 候选索引=<建立于 … 前、成员 N（可用 N、冷却 N）、目录版本 建立时/现在，或无> \| 核对候选=索引 <N>、逐个账户 <N> \| Playground=<启用或未启用> \| Build=<启用、全局暂停等>`，沿用缓存时末尾另有 `沿用 <时长> 前的核对`。原因只计一项、按先后为：停用、不可调度（需要登录等）、不在这次选号范围（指定账户、限定或排除列表）、可接（按目录与通道能接）、权益不符（模型目录的 AccessModes 与账户权益不符）、方法不符、这次可用的通道都不支持（例如只启用 Build 时的 Omni，Interaction 模型不走 Build）；只因试用档记录（订阅不含此模型）接不了的计在权益不符之后、方法不符之前，有这样的账户时摘要末尾另有 `试用档不派=<N>`（`TRIAL_PLAN_MODE=off` 时不计）；`排空中` 只是附带的计数（排空中的账户分类时按忙碌处理，不会造成没有候选）。选号没有候选时不会有 Worker 启动失败（有时按启动失败的原因结束），所以不另计。

Interaction 模型（gemini-omni）的请求取得租约时另写一行临时诊断（来源 `service`，INFO）：`Omni 选号诊断（临时） \| 条件=<选择条件> \| 限定=<N> \| 排除=<N> \| 候选索引=<建立于 … 前、成员 N（可用 N、冷却 N）、目录版本 建立时/现在，或无>`，候选索引的概况只读、不建立。只发文字与带图片的同一模型请求选号条件相同，这两行的计数也应相同；线上两者结果不同时，请在同一秒内先后各发一次文字与图片请求，把成功请求的这一行与失败请求的核对摘要、以及当时的 `/v1/models`、`/api/status` 一起贴出来对照。原因查明后去掉这一行。

```text
WARN  service  选号没有候选：模型不在这个号池的模型列表里，按 404 返回 | 模型=gemini-omni-1.1-flash | 号池=普通号池 | 可用通道=build | 条件=无 | 限定=0 | 排除=0 | 目录列出=1000 | 停用=0 | 不可调度=0 | 不在选号范围=0 | 权益不符=0 | 方法不符=0 | 所选通道不支持=1000 | 可接=0 | 排空中=0 | 模型列表=不列出 | 候选索引=建立于 2.1s 前、成员 0（可用 0、冷却 0）、目录版本 41/41 | 核对候选=索引 0、逐个账户 0 | Playground=未启用 | Build=启用
ERROR service  选号没有候选，逐个账户核对却还有候选（候选索引与账户状态不一致，或核对前账户状态刚变化），重试一次选号 | 模型=gemini-omni-1.1-flash | 号池=普通号池 | 可用通道=playground | 条件=无 | 限定=0 | 排除=0 | 目录列出=1000 | 停用=0 | 不可调度=0 | 不在选号范围=0 | 权益不符=0 | 方法不符=0 | 所选通道不支持=0 | 可接=1000 | 排空中=0 | 模型列表=列出 | 候选索引=建立于 12s 前、成员 0（可用 0、冷却 0）、目录版本 41/41 | 核对候选=索引 0、逐个账户 1000 | Playground=启用 | Build=启用、全局暂停 | 已作废候选索引（下次选号重建）
INFO  service  Omni 选号诊断（临时） | 条件=无 | 限定=0 | 排除=0 | 候选索引=建立于 3.2s 前、成员 40（可用 38、冷却 2）、目录版本 41/41
```

```text
INFO  service  Omni 图片按官网内联发送，不经 Drive | 图片=1 | 字节=135169B | 格式=JPEG 1
WARN  service  Omni 图片无法内联，改走 Drive（需要有 Drive 授权的账号） | 张数=1 | 原因=contents[0] 的 image/avif 图片不是能内联的格式（PNG、JPEG、WebP、HEIC、HEIF、BMP、TIFF 与 GIF），不能内联
WARN  a@example.com  账号没有 Drive 授权，Omni 的视频（及不能内联的图片）无法发送，换有 Drive 授权的账号 | 附件=1 | 原始=48213B
WARN  service  号池里没有已知或可能有 Drive 授权的账号，Omni 的视频（及不能内联的图片）无法发送，按 400 返回 | 候选=958 个都记着 Drive 不可用
WARN  service  有 Drive 授权的账号现在都取不到（没有立即可用的账号：记着 Drive 可用的账号 10s 内没有空出），回传历史里恢复的 1 个媒体按链接文本发送（Omni 的视频及不能内联的图片需要 Drive 授权）
WARN  service  记着 Drive 可用的账号都在冷却（…），回传历史里恢复的 1 个媒体按链接文本发送（Omni 的视频及不能内联的图片需要 Drive 授权）
```

Omni 请求另有四类排查证据，同样只进请求时间线（`timeline`）与管理页的请求日志，来源为执行账号：

| 进度 | 级别 | 含义 |
| --- | --- | --- |
| `Interaction 请求结构 \| 方法=CreateInteractionStream \| 模型=<MODEL> \| 多轮=<是/否> \| step=<N>（<角色>[<种类> <数量>、…] …） \| 图片=<N> 张（<格式> <N> 张 <B>B、…） \| Drive 引用=<N> \| 校验值含图片=<是（N 张）/否/关闭> \| 文本=<N> 段 <B>B \| 系统指令=<有/无> \| 思考等级=<L 或 不发送> \| 输出上限=<N> \| 视频设置=<设置> \| 视频格式=<JSON> \| 任务=<任务> \| 请求体=<B>B` | INFO | 每次向上游发送 CreateInteractionStream 之前写一行（换号时每个账号各一行），按编码出的 step 统计（相邻同角色的消息已合并、模型历史媒体已移到用户 step）：part 种类为 `说明`（移过去的模型媒体前的说明文字）、`图片`、`Drive`（文件引用）、`文本`、`其他`，按发送顺序列出，连续同类合并计数（例如 `用户[文本 1、图片 1]` 是文本在前、图片在后，官网两份抓包都是图片在前的 `用户[图片 1、文本 1]`；`用户[文本 1、图片 1、文本 1]` 是图片夹在两段文本之间）；`视频设置` 为请求里写的宽高比、时长、分辨率、帧率与任务（都没写时为 `未设置`），`视频格式` 为 field 54 视频格式原样（编辑任务没有输出格式时为 `无（编辑任务不带输出格式）`），`任务` 为发送的视频任务与枚举；`思考等级` 为 GenerationConfig field 6 的 Interaction 枚举，模型目录没有思考等级（能力码 52，如 `gemini-omni-1.2-flash`）、请求体不带这一项时为 `不发送`；`校验值含图片` 为这次尝试的 WAA binding 是否计入了请求体里内联发送的图片（`OMNI_IMAGE_BINDING`，见 [protocol.md](protocol.md) 的“带图请求的 binding 与 403”）：`是（N 张）` 为计入了 N 张，`否` 为开关开启但请求体里没有内联图片（纯文字、只有 Drive 引用），`关闭` 为开关关闭（binding 只含文本）。不含提示词、系统指令正文、图片数据与 Drive 文件 ID。上游返回笼统的 400、带图请求返回 403 时与官网抓包逐项对照 |
| `视频模型带图请求被官网拒绝（没有权限），可能是校验值与官网不一致；不冷却、不登记账户，第 <n>/<上限> 个账户，<换一个账户再试 \| 不再换号，按 400 返回（可以去掉图片重试） \| 没有其他可换的账户，不再换号，按 400 返回（可以去掉图片重试）> \| OMNI_IMAGE_BINDING=<true/false> \| 图片=<N> 张` | WARN | 上游原文是“订阅不含此模型”（试用档，`TRIAL_PLAN_MODE` 不是 `off`）时规则相同（不写试用档记录、不冷却、最多 2 个账户），只把“按 400 返回（可以去掉图片重试）”写成 `按上游 403 返回 503（订阅不含此模型）`，结局按上游 403 返回 503 通用说明，不返回 400。带内联图片的 Omni 请求被上游以 HTTP 403 / 协议错误码 7 拒绝时每次一行（紧跟在同一次尝试的 `上游返回 4xx` 证据行之后；错误体解析不出协议错误码的 403，即 `协议错误码` 缺省、带 `原文` 的 HTML 错误页等，不写这一行，照原规则冷却与登记）：`<n>` 为本请求第几个这样拒绝的账户，上限不固定账户为 2、指定账户为 1；`不再换号` 为已到上限，`没有其他可换的账户` 为还没到上限、但这次之后本来也不会再换号（号池里只有这个可试的账户、换号次数已用完或到每请求换号硬上限），两种都就此结束，不再回到等待 Worker 关闭的原账号重放；`OMNI_IMAGE_BINDING` 为这次尝试的开关取值，`图片` 为请求体里内联发送的图片数。账户不进入单模型 403 冷却、不计入多模型 403 自动暂停、不登记为 403 无权限账户、不计入出口判定，换号不退避，运行日志不写 `账号切换`；结束时请求按 400 `FAILED_PRECONDITION` 结束（英文说明写明 Omni 拒绝了带图请求、可以去掉图片重试）。这套处理与 `OMNI_IMAGE_BINDING` 的取值无关。纯文字请求与其他模型的 403 不写这一行，照原规则冷却与登记 |
| `视频模型带图请求被官网拒绝（没有权限），没有换到其他账户，不再换号，按 400 返回（共试 <N> 个账户，可以去掉图片重试） \| OMNI_IMAGE_BINDING=<true/false> \| 图片=<N> 张 \| 原因=<选号失败原因>` | WARN | 来源为 `service`。上游原文是“订阅不含此模型”（试用档，`TRIAL_PLAN_MODE` 不是 `off`）时为 `…，不再换号，按上游 403 返回 503（订阅不含此模型，共试 <N> 个账户） \| …`，结局按上游 403 返回 503 通用说明。上一行写的是 `换一个账户再试`，却没有换到其他真正发出请求的账户就以这个 403 结束时补写一行，与对外的 `tried on <N> accounts` 一致；`<N>` 为被这样拒绝的账户数。中间换到、却没有向上游发出的账户（没有 Drive 授权、发出前已进入冷却、准备 WAA proof 等发出前的本地步骤失败、文件复制或附件上传失败等，各有自己的进度行）不算换到了其他账户，也不计入 `<N>`；换到的账户真正发到上游、以别的错误失败（5xx、额度 429 等）时不写这一行，照那个错误返回。换号的选号失败时请求同样按带图被拒的 400 结束，不换成号池繁忙、额度不足等 429 或需要 Drive 授权的 400（被拒的账户不冷却，按 429 结束时中转重发多半又落到它上面），也不再写那些情况原本的 `…按 429 返回`、`主用模型排队超过 …，立即返回 429` 等选号日志，失败原因写在行尾 `原因=`：没有候选（例如其他账户都接不了 Omni）、`可能有 Drive 授权的账号本请求都试过或现在用不了`（带需要 Drive 的视频等时 Drive 选号用尽）、`号池里没有其他已知或可能有 Drive 授权的账号`、主用模型排队超限、其余候选全部冷却、额度失败后没有其他可换的账户等（选号错误原文，压成一行，过长截断）；换到的账户没有向上游发出后换号次数用完时为 `换号次数已用完（号池里没有其他可试的账户）：<那次尝试的错误>`，到每请求换号硬上限（例如带视频时换到的都是其实没有 Drive 授权的账户）时为 `已尝试 <N> 个账号，到每请求换号上限：<那次尝试的错误>`；释放租约出错等没有这类原因时没有 `原因=` |
| `上游返回 4xx \| 方法=<RPC> \| HTTP=<状态> \| 协议错误码=<CODE> \| 文案=<上游原文> \| 详情类型=<TYPES> \| 详情=<RAW> \| 原文=<BODY>` | WARN | 所有模型、所有上游 4xx（400、401、403、404、429 等，不只额度 429）：发送前的文件复制、附件上传（`DriveUpload` 等）与生成本身以上游 4xx 失败时写一行，已输出内容后流内收到上游 4xx 时写一行并在末尾加 `\| 已输出内容后`（函数调用之后上游以 4xx 结束、按正常完成交给客户端时为 `\| 函数调用之后`），`long-`、`full-` 续写的后续轮次（发送时或流内，含救援换号前的原账号）收到上游 4xx 时写一行并在末尾加 `\| 自动续写第 <N> 轮`（这一轮按抗截断的判定结束或换号接着写，见下文自动续写与抗截断）。`文案` 为去掉内部标记（`[original: …]`、`generic::…:`、`(qos=…)`）、压成一行的上游原文，超过 500 字截断；`详情类型` 为状态 details 的全部类型（去掉 `type.googleapis.com/` 前缀，逗号分隔），`详情` 为 details 原文（压缩后最多 1200 字节，超出时注明总字节数）；错误响应体不是状态数组（HTML 错误页等）时另有 `原文`（响应体开头，同样最多 1200 字节）。没有协议错误码、details 或原文时省略对应字段。删除临时 Drive 副本时的错误不写（不是这次尝试本身的错误）；额度 429 照常另有 `账号冷却` 那一行 |

```text
INFO  a@example.com  Interaction 请求结构 | 方法=CreateInteractionStream | 模型=models/gemini-omni-1.1-flash | 多轮=否 | step=1（用户[图片 1、文本 1]） | 图片=1 张（JPEG 1 张 135169B） | Drive 引用=0 | 文本=1 段 12B | 系统指令=无 | 思考等级=4 | 输出上限=65536 | 视频设置=时长 10s | 视频格式=[null,null,null,null,[10],1] | 任务=未指定 | 请求体=180512B
WARN  a@example.com  上游返回 4xx | 方法=CreateInteractionStream | HTTP=400 | 协议错误码=3 | 文案=Request contains an invalid argument. | 详情类型=google.rpc.BadRequest | 详情=[["type.googleapis.com/google.rpc.BadRequest",[[["contents[0].parts[0]","…"]]]]]
INFO  b@example.com  Interaction 请求结构 | 方法=CreateInteractionStream | 模型=models/gemini-omni-1.1-flash | 多轮=是 | step=3（用户[文本 1] 模型[文本 1] 用户[文本 1、图片 1、文本 1]） | 图片=1 张（PNG 1 张 268114B） | Drive 引用=0 | 校验值含图片=是（1 张） | 文本=4 段 96B | 系统指令=无 | 思考等级=4 | 输出上限=65536 | 视频设置=未设置 | 视频格式=[null,null,null,null,null,1] | 任务=未指定 | 请求体=358290B
WARN  b@example.com  上游返回 4xx | 方法=CreateInteractionStream | HTTP=403 | 协议错误码=7 | 文案=The caller does not have permission
WARN  b@example.com  视频模型带图请求被官网拒绝（没有权限），可能是校验值与官网不一致；不冷却、不登记账户，第 1/2 个账户，换一个账户再试 | OMNI_IMAGE_BINDING=true | 图片=1 张
INFO  c@example.com  Interaction 请求结构 | …（与上一个账户相同）
WARN  c@example.com  上游返回 4xx | 方法=CreateInteractionStream | HTTP=403 | 协议错误码=7 | 文案=The caller does not have permission
WARN  c@example.com  视频模型带图请求被官网拒绝（没有权限），可能是校验值与官网不一致；不冷却、不登记账户，第 2/2 个账户，不再换号，按 400 返回（可以去掉图片重试） | OMNI_IMAGE_BINDING=true | 图片=1 张
```

号池里只有 1 个能试的账户时第一次就写 `第 1/2 个账户，没有其他可换的账户，不再换号，按 400 返回（可以去掉图片重试）`，对外 `tried on 1 account`；写了 `换一个账户再试` 却没有换到其他账户时接着补一行（下面第一组是只带图片的请求，其余候选都在冷却；第二组是带视频和图片的请求，换到的账户没有 Drive 授权、没有向上游发出，再换号时 Drive 选号用尽）：

```text
WARN  b@example.com  视频模型带图请求被官网拒绝（没有权限），可能是校验值与官网不一致；不冷却、不登记账户，第 1/2 个账户，换一个账户再试 | OMNI_IMAGE_BINDING=true | 图片=1 张
WARN  service        视频模型带图请求被官网拒绝（没有权限），没有换到其他账户，不再换号，按 400 返回（共试 1 个账户，可以去掉图片重试） | OMNI_IMAGE_BINDING=true | 图片=1 张 | 原因=模型 gemini-omni-1.1-flash 的可用账户均在冷却，最早恢复时间 2026-11-05T18:00:00+08:00

WARN  a@example.com  视频模型带图请求被官网拒绝（没有权限），可能是校验值与官网不一致；不冷却、不登记账户，第 1/2 个账户，换一个账户再试 | OMNI_IMAGE_BINDING=true | 图片=1 张
WARN  d@example.com  账号没有 Drive 授权，Omni 的视频（及不能内联的图片）无法发送，换有 Drive 授权的账号 | 附件=1 | 原始=5242880B
WARN  service        视频模型带图请求被官网拒绝（没有权限），没有换到其他账户，不再换号，按 400 返回（共试 1 个账户，可以去掉图片重试） | OMNI_IMAGE_BINDING=true | 图片=1 张 | 原因=可能有 Drive 授权的账号本请求都试过或现在用不了
```

生成服务的运行日志在管理页保存 `OMNI_IMAGE_BINDING` 且取值变化时写一行 INFO `视频模型带图校验值设置已更新并立即生效 | 开启=<BOOL>（OMNI_IMAGE_BINDING）`，下一次尝试起按新值计算 binding。

管理页保存生成媒体输出设置且取值变化时写一行 INFO `媒体输出设置已更新并立即生效 | 输出=<inline/url> | 链接地址=<地址/按请求地址> | 保存期限=<时长/不清理> | 总量上限=<大小/不限>`，之后进入的请求按新设置输出。`MEDIA_OUTPUT=url` 只对视频与音频生效：图片（画图模型的输出与任何 `image/*` 媒体）总是按官网原样以 Base64 内联返回，不保存到 `runtime/media/`，媒体目录与清理日志里只会有视频与音频；视频或音频保存失败时这一个媒体改为内联输出，访问日志的错误写 `媒体保存失败，本次改为内联输出: <原因>`，客户端照常收到成功响应（错误列非空，这一行请求日志按“请求失败”记，用量账本同样记为失败）。

经排查路由（`/trace/`）的 Omni 请求，排查记录的 `attempts[].requests` 有发往上游的 CreateInteractionStream 请求体（图片 Base64 只留长度、指纹与开头），`attempts[].upstream_head` 为上游原始响应开头（上游返回 HTTP 错误时为错误响应体），`timeline` 有上面的请求结构摘要与 4xx 证据行（与请求日志同一行，来源为执行账号），`notes` 有 `CreateInteractionStream binding | 字节=<N> | sha256=<HEX>`（参与 WAA proof 的 binding 字符串的字节数与摘要，与官网页面算 proof 时的输入对照用；`OMNI_IMAGE_BINDING` 开启且带图时字节数含图片 Base64，是否计入见请求结构摘要的 `校验值含图片`）。

Interaction 模型（CreateInteractionStream）的最终状态（规则见 [protocol.md](protocol.md#interaction-终态)）在请求日志里这样体现：

- 输出达到上限（状态 6）：按 `max_tokens` 结束，`request.state` 为 `limited`、摘要 `达到输出上限`（原先已交出内容时为 `blocked`“上游终止生成”、结束原因 `other`，没交出时为 500 `未识别的最终状态`）；状态 2 与 3 一样为 `completed`。
- 上游返回失败（状态 4）：`request.error` 为 `AI Studio CreateInteractionStream 返回 HTTP 502: interaction failed: <错误码>: <说明>`，原因取自最终 interaction 的 field 28（多项以 `; ` 分隔；去掉内部标记与零宽、方向控制等格式字符，压成一行，邮箱（含网址里 `%40` 的写法）打码为前两位加 `***@***`，像 API Key 的片段打码为 `<key:…末四位>`，超过 300 字截断）。没有原因时与原先一样只有 `interaction failed`；有值却读不出（含条目的错误码与说明都没有、下标 1 之后却有内容）时同样只有固定文案（读出的条目照常附上），运行日志另写一行解码容错（见下文），`kind` 为 `失败原因（field 28）读不出，按固定文案报错` 或 `失败原因（field 28）有条目读不出，已跳过`，`raw` 同样打码；原因像输入超过上限的原文时不附上（附上会被按输入过长改判），`kind` 为 `失败原因（field 28）像输入超过上限，不附在文案里，按固定文案报错`。客户端收到的仍是上游 5xx 的官方通用措辞（500 `An internal error has occurred…`），不带原因；换号重试与出口统计与其他上游 5xx 相同，不进 403 登记。同一段错误原文（带原因）还会出现在账本的 `error` 与逐次尝试、这次失败的“账号切换 … 原因:”行与请求进度“换号重试 | 原因=”“已连续 N 次失败，不再换号 | 原因=”里；与其他上游 5xx 一样不写冷却，冷却原因里没有它。原因里可能有 `PERMISSION_DENIED`、`DEADLINE_EXCEEDED`、`HTTP 429` 这类上游字样，`tools/diag_busy.sh`、`diag_regen.sh`、`diag_slow.sh`、`diag_403.sh` 对账本 error 与日志里的换号原因按子串归类之前都先去掉原因，照样按 5xx 统计，不算成 403、429、超时或 Google 侧期限（`diag_slow.sh` 的“换号原因”、`diag_regen.sh` 的“账本 error 文案命中”也一样）；样例与错误原文照常带原因显示。取消（状态 5）仍为 `interaction cancelled`。

启用账户的 Drive 授权状态计数见 `GET /api/status` 的 `drive`（`available` 换到过 Drive token 或经本服务登录时完成了 Drive 授权、`unavailable` 没有 Drive 授权、`unknown` 还没试过或记录已过期；可用、不可用各 24 小时，写在 `runtime/model-catalogs/drive-accounts.json`，重启后沿用），管理页侧栏写 `Drive 授权 · 可用 N · 不可用 N · 未知 N`（有启用账户却没有可用也没有未知的账户时标黄），`bash tools/diag_start.sh` 状态段写一行 `Drive 授权：可用 N，不可用 N，未知 N`（有空间已满的账户时在不可用之后另写 `，空间已满 N`）（没有可用或未知的账户时附一句 gemini-omni 的视频输入（及不能内联的图片）会返回 400，PNG、JPEG、WebP 等能内联的图片不受影响）。

Drive 授权状态记录的运行日志（`service`）：装配运行时恢复写盘的记录时写 `Drive 授权状态载入 | 记录=<N> | 恢复=<M>（账户已删除、重新登录或已过期的不恢复）`（INFO，没有记录时不写）；写盘失败时写 `Drive 授权状态记录写入失败 | 错误=<原因>`（WARN，下次有变化时重写），文件损坏时写 `Drive 授权状态记录读取失败，从空开始 | 文件=<路径> | 错误=<原因>`（WARN）。

上游拒绝当前输入（prompt feedback）并给出拦截说明（`blockReasonMessage`）时，`request.error` 在原因后附上这段说明，例如 `AI Studio 拒绝当前输入: prohibited_content: <上游说明>`；没有说明时只有原因。客户端收到的错误消息仍按原因生成官方措辞，不含这段说明。

控制台每行是一条独立 JSON 事件，请求数据与中文摘要分离：

```json
{"time":"2026-09-06T14:11:47Z","level":"INFO","msg":"工具调用完成","event":"request.finished","source":"account@example.com","request":{"id":"chatcmpl_example","state":"tool_calls","model":"gemini-3.8-flash","status":200,"duration_ms":4758,"tool_calls":1,"finish_reason":"stop","usage":{"input_tokens":100,"reasoning_tokens":32,"reply_tokens":38,"output_tokens":70,"total_tokens":170,"average_tokens_per_second":14.712064,"generation_tokens_per_second":31.25}}}
```

客户端请求的模型名与最终的 `model` 不同时，`request.finished` 另带 `requested_model`，与同一请求 `request.started` 的 `model` 含义相同：协议层已解析名称后缀（`-high`、`-online` 等）与 `long-` 前缀，号池目录里的别名还没换成正式 ID。例如请求一个只作为 Omni 别名存在的名字时，`request.started` 的 `model` 与 `request.finished` 的 `requested_model` 都是这个名字，`request.finished` 的 `model` 为 Omni 的正式 ID；额度用完改用其他模型时 `model` 为目标模型、`fallback_from` 为改用前的模型、`requested_model` 为客户端请求的名字。两者相同时不带这个字段（旧版本也没有），其他字段与用量账本不变：

```json
{"time":"2026-11-13T02:00:00Z","level":"ERROR","msg":"请求失败","event":"request.finished","source":"account@example.com","request":{"id":"chatcmpl_example","state":"failed","model":"gemini-omni-1.1-flash","method":"POST","path":"/v1/chat/completions","status":503,"duration_ms":1830,"requested_model":"veo-alias-example","error":"…"}}
```

采样参数保存在 `request.parameters`。其中 `max_output_tokens`（管理日志的“最大输出”）为客户端给出的值，没给时为 `默认`；被 `MIN_OUTPUT_TOKENS` 提高时 `request.finished` 写成 `<客户端的值>，已提高到 <N>`，例如 `1000，已提高到 60000`。`<N>` 为实际采用的值，即 min(下限, 所选账户的模型单轮上限)，模型上限为 8192 时写 `1000，已提高到 8192`。值没有真正提高（不低于 `<N>`、下限为 0（默认）、Omni 不套下限）与还没有发送就结束的请求不写“已提高到”。不带前缀的请求照官网分段、客户端的值超过总上限时写成 `<客户端的值>，已封顶到 <M>`，例如 `100000，已封顶到 65536`，`<M>` 为实际采用的总上限。`long-`、`full-` 请求的总上限固定为 `LONG_OUTPUT_MAX_TOKENS`（默认 65536），与客户端的值不同时按大小写成其中一种，例如 `1000，已提高到 65536`、`100000，已封顶到 65536`（结构化输出等只写一轮的，数字为这一轮的上限）。普通请求只是截到单轮上限（不分段）的不写，见上文 `客户端最大输出 <N> 超过模型单轮上限 …` 一行。换号与改用其他模型时以最后一次尝试为准。`request.started` 在选号之前写，只有客户端的值。`tools/diag_truncation.sh` 按这两种写法取实际采用的值；`tools/diag_slow.sh` 的“达到输出上限”只把写成一个数的算作客户端给的上限，其余（`默认`、`，已提高到`、`，已封顶到`）算模型或本服务的上限；截到单轮上限的那种请求这一栏也是一个数，这两个脚本按 `客户端最大输出 <N> 超过模型单轮上限 <M>` 那一行认出来，算模型的上限；`tools/diag_regen.sh` 比较两个请求的输入是否相同时只取 `，已提高到`、`，已封顶到` 之前客户端给出的值。经 `/trace/` 路由的请求，排查记录的 `notes` 另记一行 `客户端设置的最大输出 <客户端的值> 低于下限，发送时已提高到 <N>（不超过模型上限）`，两个数与这一栏相同；在选好账户之后写，Omni 不写，同一个请求里相同的一行只写一次，换到单轮上限不同的账户再试时 `<N>` 不同，会多写一行。`long-`、`full-` 请求的客户端值与总上限不同时，这一行写成 `客户端设置的最大输出 <客户端的值> 不改变 long-、full- 请求的总上限，按 <N> 发送`。`seed` 后面的 `（已忽略）`、`，已加随机后缀` 在改用其他模型后保留。

`first_event_ms`、`queue_ms`、`proof_ms` 和 `upstream_bytes` 作为 JSON 诊断字段保留：`queue_ms` 是请求进入服务到取得最终执行账户的时间，`proof_ms` 是等待并生成 WAA proof 的累计时间。页面支持按级别、账户以及模型、请求 ID、状态码搜索。

客户端取消记录为 `499`；认证、额度和上游失败分别使用对应 HTTP 状态与 `request.error`。

管理端取消活动请求时，仍连接的客户端按公开协议收到 `503 request_canceled` 或对应的流式 error event，请求日志的状态为取消。停止或重启生成服务时（管理页停止，或保存需要重启生成服务的设置后自动应用），进行中的请求（生成，含排队等首轮预热第一个 Worker 的请求；计数、视频、文件、转写与 Live 会话建立）改为收到 `503 service_stopped` 或对应的流式 error event（对外文案照旧是官方的不可用说法），请求日志的状态为失败、`request.error` 为 `AIStudio2API 服务已停止`（参照上游 Mag1cFall/AIStudio2API 792d67a；旧版本同样记为 `request_canceled`，分不清是服务停止还是取消）。只在请求的最终出口换：换号循环里照旧按取消处理，不换号、不冷却、不按 `MODEL_FALLBACKS` 改用其他模型；客户端先断开、管理端先取消或期限先到期的请求照旧按原来的原因结束（客户端断开仍记 `499`）。结束事件或错误事件已经交给客户端、只在等上游事件流关闭时才遇到服务停止、管理端取消、客户端断开或总时长上限的请求，只结束上游与租约，结果仍按已交出的终态记录（完整的回复记为完成、访问日志与 `requests.db` 为 200 且没有错误，交出的是错误时仍按那个错误记为失败；与下文 `终态后上游事件流 <DURATION> 内没有结束，结束转发` 同一口径。旧版本按上下文的原因改记成取消或失败。客户端断开时访问日志照旧记 `499`）。

### 自动续写与抗截断（long- / full-）

模型名带 `long-`（流式抗截断）或 `full-`（非流抗截断、一次性完整输出）前缀的请求（规则见 [protocol.md](protocol.md#自动续写与抗截断long--前缀)，设计见 [anti-truncation.md](anti-truncation.md)）在请求时间线里写识别、每轮进度、接缝、结束标记、工具包裹、中断记录与最终结果；用量账本与请求日志的 `request.finished` 各只记一条（用量为合并后的一份，`model` 为目录模型名，不带前缀）。不带前缀的请求不写这些行（中断记录与 `帧形态异常` 除外，见下文），请求体、事件与日志与原先逐字节相同；例外是能力码 91 的模型照官网分段时写每轮进度（见下文“不带前缀的官网分段”）。这些行都不含正文、思考、提示词与用户输入，账号按管理页的显示名写。

**request.finished 的抗截断字段**（只在生成请求上写，零值不写，旧版本的记录没有；管理页请求卡片在“结束原因”旁按它们显示标签，例如“已续写 1 轮（断流）”“未救回，按 length 返回”“救援轮结束原因读不出”“换号 1 次”“换号未成功”“拦截后换写法续写”“拦截后略过一段”“拦截后退回上一句”“工具包裹（降级）”“中断 3 次：unexpected_tool_call ×3（同因，已停止）”“要求联网但没开工具”“已加工具说明”“官网续写中断后改用模拟续写”“官网续写中途断开”“没有续写凭证，改用模拟续写”“断流后重发同一轮”“核对没问成”与结尾形态“句中断开”“代码块没闭合”“标签没闭合”；结尾核对的原因写“结尾代码块没闭合”“结尾标签没闭合”）：

| 字段 | 含义 |
| --- | --- |
| `rounds` | 合并进这条回复的上游生成轮数（第一轮、延长轮与救援轮都算，被放弃的重新生成不算），只在大于 1 时写 |
| `recovery` | `<结果>:<触发码,…>[;标志,…]`。结果：`recovered`（救回）、`partial`（救不回，返回已写内容）、`failed`（救不回，按 `ANTI_TRUNCATION_NONSTREAM_FAILURE=error` 返回错误）、`blocked`（救援轮的结束原因读不出，如实结束；上游给出明确拦截原因时断点续写，不记 `blocked`）、`extended`（只有延长轮）。触发码：`interrupted`（断流、流尾 5xx，续写的一轮在发送时网络就断了也算）、`stall`（浏览器无回应）、`idle`（首事件后空闲期限）、`quiet`（正文开始后上游静默）、`timeout`（流尾 504）、`deadline`（总时长到期）、`4xx`、`switch`（救援换号；交出续写状态、准备换号时就记，换不成时也留着，所以 `partial`、`failed` 以 `switch` 结尾表示最后一次没换成）、`other`、`unspecified`、`malformed`（工具类异常结束）、`malformed_response`、`thought_only`、`marker`（结束标记或包裹核对）、`more`（包裹 `more=true` 而上游已结束）、`extend`（延长轮）、`policy_frame`、`tail_fence`、`tail_tag`（结尾核对：模型表示写完而结尾的代码块、自定义标签没闭合或停在标签头里，见 [anti-truncation.md](anti-truncation.md) 3.5.5）、`too_many_tool_calls`、`missing_thought_signature`，以及上游拦截原因名（`safety`、`prohibited_content`、`provider_<N>`、解码器保留的未知名称等，救援轮的请求被 promptFeedback 拦截为 `prompt_<原因>`）。标志：`preamble`、`seam_space`、`same_cause`、`hint`、`official_break`、`token_lost`（官网续写的一段写到上限、总上限还没写满，上游没有给续写凭证，改用了模拟续写；那一段没有断开，不会与 `official_break` 同时出现，[anti-truncation.md](anti-truncation.md) 3.11.2）、`wrap_degraded`、`one_chunk`、`bypass`、`block_rewrite`（上游内容拦截救援阶梯发过换写法的一级，第 2–4 级）、`block_skip`（发过第 4 级“略过这一段”，回复里少了一段；拦截换号时记在新账号真正接着写的这次，排在 `block_switch` 之后，换不成号时不记）、`block_switch`（第 4 级改在新账号上发，`ANTI_TRUNCATION_BLOCK_SWITCH=true`，同时记触发码 `switch`；与 `switch` 一样交出续写状态时就记，换不成号也留着）；`block_rewrite`、`block_skip` 只记真发出的级，三个阶梯标志被护栏拦下时都不记（见 [anti-truncation.md](anti-truncation.md) 3.14.6）；`rollback`（阶梯期间被拦那一轮还没交出的残句丢掉过、从上一个完整句子接着写，3.9.1）；`break_retry`（续写轮因断流、上游静默、5xx 或浏览器无回应没写出正文，同一轮原样再发过，3.4“无进展”）；`check_failed`（能力码 91 的模型：标记核对被拦截、断流或出错而没问成，或因救援轮数用完、剩余额度不足等没有发出，照核对前的 `stop` 结束，3.5.3；按没写完结束的不记；没有发出的没有触发码 `marker`）；结尾核对的结局：`tail_merged`（这一轮代替了标记核对或包裹核对）、`tail_kept`（核对轮没有新的可见正文）、`tail_closed`（新正文只有闭合写法与空白）、`tail_more`（有闭合以外的内容）、`tail_short`（与 `tail_more` 同现，闭合以外的内容不到 64 字节）、`tail_dropped`（回复被收口检查丢掉，或核对轮从头重写）、`tail_failed`（核对轮新正文不到 1KB 就失败，按核对前的 `stop` 结束）、`tail_unclosed`（发过结尾核对、请求结束时仍有结构没闭合），每次核对恰好一个 kept、closed、more、dropped，顺序为 `tail_merged` → 内容标志 → `tail_short` → `tail_failed` → `tail_unclosed`。例：`recovered:tail_fence;tail_closed`、`recovered:tail_tag;tail_kept,tail_unclosed`、`recovered:tail_fence;tail_merged,tail_more`、`recovered:interrupted`、`recovered:prohibited_content,quiet;break_retry`、`partial:prohibited_content,quiet,quiet;break_retry`、`recovered:marker;check_failed`、`recovered:interrupted;check_failed`（核对没有发出）、`partial:prohibited_content,tail_tag,prohibited_content;official_break,tail_merged,tail_kept,tail_unclosed`（能力码 91 的模型：拦截之后续写轮短停、核对又被拦）、`partial:interrupted,interrupted;same_cause`、`recovered:safety`、`partial:language,language;same_cause`（非内容类拦截、`ANTI_TRUNCATION_BLOCK_RETRIES=0` 时 `partial:safety,safety;same_cause`）、`recovered:prohibited_content,prohibited_content;block_rewrite`、`recovered:prohibited_content,prohibited_content;rollback,block_rewrite`、`partial:prohibited_content,prohibited_content,prohibited_content,prohibited_content,prohibited_content;rollback,block_rewrite,block_skip,same_cause`、`recovered:prohibited_content,prohibited_content,prohibited_content,switch;block_rewrite,block_switch,block_skip`、`partial:prohibited_content,prohibited_content,prohibited_content,switch;block_rewrite,block_switch`（拦截换号没有换成）、`recovered:interrupted,prompt_safety`、`recovered:more;wrap_degraded,one_chunk`、`extended:extend,extend`、`extended:extend;token_lost`、`recovered:thought_only;token_lost` |
| `tail` | 最终可见正文的结尾形态，v1 口径（不含内容，口径不变）：`fence` 代码块没闭合、`tag` 停在未闭合的标签里、`end` 以句末符号、右括号、右引号、`*`、`~`、`>`、`—`、反引号或 emoji 结尾、`open` 其他（停在句中）；没有正文时不写。按末尾字符判断，以普通词结尾的诗句、列表项也会算 `open`，只作参考 |
| `tail_kind` | 最终可见正文的结尾形态，新口径（不含内容，只记类别）：按全文、接上客户端预填充判断栅栏与自定义标签，open 再按最后一个非空行细分。取值：`fence`、`fence_tilde`（没闭合的是信息串不是单个语言名的 `~~~`，如没有信息串或 `~~~ 次日 ~~~` 一类分隔线）、`tag`、`tag_head`（停在标签头或注释里）、`end`，以及 open 的 19 个细分 `colon`、`comma`、`connector`、`heading`、`table_cut`、`cjk_prose`、`ascii_func`（多为真截断）、`call`（正文之后交出了函数调用）、`list`、`cjk_short`、`soft_end`、`url`、`rule`、`table`、`quote`（多为良性）、`digit`、`ascii_prose`、`ascii_short`、`other`（两可）；没有正文时不写。规则见 [anti-truncation.md](anti-truncation.md) 3.17，与 `tail` 并存，只作测量 |
| `stream` | 客户端要求流式（为真时写） |
| `delivered` | 已向客户端交出过正文、思考或调用（为真时写，失败的请求也写） |
| `req_flags` | 请求形态标志，逗号分隔，按 `functions`、`required`、`google`、`schema`、`long`、`full`、`wrap`、`no_tools`、`ask_search`、`ask_url`、`tool_followup`、`tool_history` 的顺序：`functions` 实际发往上游的函数声明、`required` 必须调用或指定函数、`google` Google 内置工具、`schema` 结构化输出、`long`/`full` 请求带的前缀、`wrap` 用了工具包裹、`no_tools` 发往上游的请求没有任何工具（含 `tool_choice=none`）、`ask_search` 最后一条用户消息或系统提示含联网、搜索类词语、`ask_url` 最后一条用户消息带链接又没开读网页、`tool_followup` 这次请求是工具续调（客户端把函数结果送回来接着生成：从最后一条内容往前看，先遇到函数结果、还没有遇到模型消息；结果之后另有图片、系统消息或用户文字的也算，调用被客户端裁掉、结果改写成文字说明的按改写之前的算；用文字协议调工具的客户端送回的结果也算：Cline、Roo Code、Kilo Code 的“[工具名 …] Result:”（工具名之后的说明各家写法不同、可以很长，只要求以“] Result:”结束；用户批准或拒绝时另写的反馈“<feedback>…</feedback>”排在前面也认；上一条模型消息里有这个工具完整的开始标签 `<工具名>`）与“[ERROR] You did not use a tool in your previous response!”，Cherry Studio 一类的 `<tool_use_result>`（上一条模型消息里有 `<tool_use>`）。客户端自己的提问工具（如 `ask_followup_question`）送回的回答同样算。文字协议的续调不带 `tool_history`；改写之前认出的看改写之后还剩什么：Omni 模型整段改写成文字、被裁掉的是唯一一组调用时不带，只裁掉最后一组、之前几轮的调用还在时带，账本里分不出它们与原生的续调）、`tool_history` 历史里有函数调用或结果。其后是自动打开内置工具（`AUTO_BUILTIN_TOOLS` 不是 `off` 时，见下文[自动打开内置工具](#自动打开内置工具)）在生成时补的 11 个，按 `auto_search`、`auto_url`、`auto_code`、`regen_search`、`regen_url`、`regen_code`、`want_search`、`want_url`、`want_code`、`auto_used`、`auto_off` 的顺序：`auto_*` 提前打开了该工具、`regen_*` 兜底打开了该工具（每个即多发了一次）、`want_*` 模型想调该工具但没打开（L4），或最后一条用户消息要求读链接、但请求里有带凭据或一次性参数的链接而没打开读网页（`want_url`，L2）、`auto_used` 自动打开的工具确实用上了（交出的输出里有带查询或来源的搜索事件或代码执行片段）、`auto_off` 本请求因上游报错停用了自动工具。`no_tools`、`google`、`ask_search`、`ask_url` 仍按客户端的请求算，不含本服务自动打开的工具（“`no_tools` + `auto_search`”即客户端没开、网关替它开了）。只记标志，不记命中的文字 |
| `interrupts` | 中断记录：每次上游生成一段 `<序号>.<阶段>=<原因>[,标志…]`，用 `;` 连接，最长 1 KB（放不下时以 `;…` 结尾）；请求里一次中断都没有时不写。写法见下文“中断记录” |

用量账本 `requests` 表同步有 10 列：`finish_reason`、`rounds`、`recovery`、`tail`、`stream`、`delivered`、`out_bytes`（已交给客户端的可见正文字节数）、`req_flags`、`interrupts`、`tail_kind`（见[用量账本](#用量账本)）。`bash tools/diag_truncation.sh` 按这些列与运行日志统计疑似没写完的回复、救援结果与反复中断，有 `tail_kind` 时另打 tail=open 的细分与结尾形态 v1→v2 的对照（见 README 的“自动续写与抗截断”）。

**识别与开关**（选号前写的来源为 `service`；经 Build 的说明、建不出续写计划的原因与扣住等待写在执行账户名下）：

| 进度 | 级别 | 含义 |
| --- | --- | --- |
| `模型名带 <long-/full-/long- 与 full-> 前缀已识别，发送时按模型目录决定是否自动续写 \| 客户端输出上限=<<N>（不改变总上限） 或 <N>（不改变总上限，经 Build 发送时除外） 或 未给出> \| LONG_OUTPUT_MAX_TOKENS=<N>` | INFO | 是否续写在发送时按该账号的模型目录决定；总上限固定为 `LONG_OUTPUT_MAX_TOKENS`（0 为不延长，按模型单轮上限）。第二种写法只在抗截断关闭的 `long-` 出现：它经 Build 发送时按普通请求处理，用客户端的值（那次尝试另写下面“但本次经 Build 通道发送”一行） |
| `同时带 long- 与 full-：一次性交付，总时长按 long-` | INFO | 两个前缀叠加（`long-full-x`、`full-long-x`）：交付按 `full-`，总时长与账号排空按 `long-` |
| `模型名带 long- 前缀，但自动续写已关闭（LONG_OUTPUT_ENABLED=false），按普通请求处理` | INFO | `LONG_OUTPUT_ENABLED=false` 只关 `long-` |
| `模型名带 full- 前缀，但抗截断已关闭（ANTI_TRUNCATION_ENABLED=false），按普通请求处理` | INFO | `ANTI_TRUNCATION_ENABLED=false` 时 `full-` 去掉前缀按普通请求处理；`long-` 回到抗截断之前的规则（只在写到单轮上限时续写、只在 Playground），不另写说明 |
| `模型名带 long- 与 full- 前缀，但自动续写与抗截断都已关闭（LONG_OUTPUT_ENABLED=false、ANTI_TRUNCATION_ENABLED=false），按普通请求处理` | INFO | 叠加、两个开关都关 |
| `模型名带 long- 与 full- 前缀，但自动续写已关闭（LONG_OUTPUT_ENABLED=false）：去掉 long-，按 full- 处理（总时长不按 long- 重新计算）` | INFO | 叠加、只关 `long-` |
| `模型名带 long- 与 full- 前缀，但抗截断已关闭（ANTI_TRUNCATION_ENABLED=false）：去掉 full-，long- 只在写到单轮上限时续写` | INFO | 叠加、只关抗截断 |
| `模型名带 long- 与 full- 前缀，但自动续写已关闭（LONG_OUTPUT_ENABLED=false）：去掉 long-，按 full- 处理（Interactions 入口的流式请求边写边发，按 long- 抗截断）` | INFO | Interactions 入口的叠加流式请求只关 `long-` |
| `模型名带 full- 前缀，但 Interactions 入口的流式请求改为边写边发（按 long- 抗截断）：这种格式等待期间的保活信号会被中转丢掉，整篇扣住容易被前面的代理按读超时断开` | INFO | Interactions 入口的 `full-` 流式请求不扣住（非流式照常一次性交付） |
| `模型名带 <前缀> 前缀，但该模型经 Interaction 通道生成：自动续写只在 Playground GenerateContent 进行，按普通请求处理` | INFO | 兜底：协议层没有按目录认出的 Interaction 模型 |
| `模型名带 <前缀> 前缀，但 <模型> 不是能经 Playground 调用的文本对话模型，不自动续写，按普通请求处理` | WARN | 图片、语音、只在 Build 可用的模型、Omni 等（协议层整理时留下的说明） |
| `模型名带 <前缀> 前缀，本次经 Build 通道发送：自动续写与抗截断照常进行（各轮按 Gemini API 格式发送）` | INFO | 这次尝试的租约在 Build 通道（一个请求最多一行）；Build 上同样续写、判定、加结束标记，能包裹的 `full-` 同样包裹 |
| `模型名带 long- 前缀，但本次经 Build 通道发送：自动续写只在 Playground 通道进行，按普通请求处理` | INFO | 只在 `ANTI_TRUNCATION_ENABLED=false` 时：抗截断关闭的 `long-` 照抗截断之前的规则，经 Build 按普通请求处理，最大输出也用客户端的值 |
| `模型名带 <前缀> 前缀，本次不自动续写：<原因>，按普通请求处理`（`full-` 为 `…：<原因>，仍扣住输出、写完一次性交付`） | INFO | 发送时建不出续写计划（一个请求最多一行），原因有 `该模型经 Interaction 通道生成`、`该模型是图片模型`、`模型目录没有单轮输出上限`、`语音、转写或图片请求`、`请求要求非文本输出` 等；带 Google 内置工具、结构化输出的请求照常建计划（结构化输出为“不续写、只体面结束”的计划），不写这一行 |
| `full- 一次性交付：扣住输出直到写完 \| 已等待=<DURATION> \| 模型=<模型> \| …` | INFO | `full-` 扣住期间超过 15 秒还没放出首个事件时写（代替“生成服务扣住上游事件等待工具调用”；上游一直有事件，只是扣住到写完） |

保存服务配置且抗截断的 7 项有变化时，运行日志（来源 `service`）写一行 INFO `抗截断设置已更新并立即生效 | ANTI_TRUNCATION_ENABLED=<BOOL> | ANTI_TRUNCATION_MAX_ROUNDS=<N> | ANTI_TRUNCATION_NONSTREAM_FAILURE=<partial/error> | FULL_OUTPUT_WRAP=<BOOL> | ANTI_TRUNCATION_BLOCK_RETRIES=<0 到 3> | ANTI_TRUNCATION_BLOCK_SWITCH=<BOOL> | ANTI_TRUNCATION_TAIL_CHECK=<off/fence/tag/fence,tag>`（后加的项接在末尾，前面的写法不变；结尾核对按规范写法），之后开始的请求按新值，进行中的请求按开始时的值。

**结束标记与工具包裹**（每句每请求最多一行，换号与改用其他模型的各次尝试共用）：

| 进度 | 级别 | 含义 |
| --- | --- | --- |
| `抗截断 \| 已加结束标记 [[END]] \| 历史补标记=<N> 条` | INFO | 系统指令末尾加了结束标记规则，历史里 N 条模型消息补了标记 |
| `抗截断 \| 不加结束标记：<原因>` | INFO | 范围内不加，原因：`模型经 Interaction 通道生成`、`建不出续写计划（<原因>）`、`本请求用工具包裹`、`必须调用或指定函数`、`结构化输出`、`ANTI_TRUNCATION_MAX_ROUNDS=0（不发核对轮）`。官网续写的请求（能力码 91）同样加 |
| `抗截断 \| 正文中间出现结束标记，原样保留` | INFO | `[[END]]` 不在结尾，不删 |
| `抗截断 \| 结束标记写在没闭合的代码块里，已按结尾删除` | INFO | 本轮以完成帧 `stop` 结束、结尾是没闭合的代码块里独占一行的 `[[END]]`：按结尾删掉（连同前面紧挨着的空白），不发标记核对，代码块仍没闭合（[anti-truncation.md](anti-truncation.md) 3.5.2 例外 3），交给结尾核对 |
| `抗截断 \| 结尾未闭合，不核对：<原因>` | INFO | 模型表示写完（标记在结尾，或包裹 `more=false`）而结尾的代码块或自定义标签没闭合，却不发结尾核对（[anti-truncation.md](anti-truncation.md) 3.5.5），照原来的 `stop` 结束。原因：`救援轮数已用完（<N>）`、`救援轮数达到硬上限（16）`、`剩余输出额度不足 256`、`达到最多轮数`、`完成帧 stop 之后流尾报错`、`malformed_response 之后不核对`、`标签没有成对写法`、`裸 ~~~ 栅栏`（信息串不是单个语言名的 `~~~`，含 `~~~ 次日 ~~~` 一类分隔线写法）、`闭合写法无法点名`。结构闭合、`ANTI_TRUNCATION_TAIL_CHECK=off` 或该类不在列表里、`ANTI_TRUNCATION_MAX_ROUNDS=0`、本请求已发过结尾核对时不写；只记原因，不记标签名 |
| `抗截断 \| 结尾核对轮的回复没有收住结构，已丢弃（<N> 字节）` | INFO | 结尾核对轮（写完之后发的那一轮）的回复整轮落在接缝窗口里、没有收住任何核对前没闭合的结构（旁白、致意等），收口检查把它丢掉，客户端看不到；只记字节数 |
| `工具包裹 \| 已启用 \| 声明=final` | INFO | `full-` 请求声明内部函数 `final`，模型分段交付，客户端只看到还原后的正文；请求标志补上 `wrap` |
| `工具包裹 \| 不包裹：<原因>` | INFO | `full-` 范围内不包裹（改用结束标记），原因：`FULL_OUTPUT_WRAP 已关闭`、`本请求已降级为不包裹`、`模型经 Interaction 通道生成`、`不是纯文本请求（图片、语音、转写或要求非文本输出）`、`模型目录没有 function_declarations 能力`、`建不出续写计划（<原因>）`、`tool_choice=none（客户端明确不要工具）`、`客户端带了函数声明`、`带 Google 内置工具`、`结构化输出`、`历史里有函数调用或函数结果`、`历史以模型轮结尾（客户端预填充或“继续”）`、`有官网续写能力的模型`（能力码 91，经 Playground 发送时）、`本模型近期连续 3 次发一段就停，暂停包裹至 <HH:MM>`（暂停包裹：同一模型按通道连续 3 次“发一段就停”，进程内记 30 分钟） |
| `工具包裹 \| 第 <N> 轮 \| 段数=<N> \| 各段字数=<…> \| 段间最长间隔=<秒>s \| 绕过=<N> 字节 \| 通道冲突丢弃=<N> 字节 \| 幽灵调用=<名字或 无>` | INFO | 每个包裹轮一行（分段与绕过的观测，不含正文） |
| `工具包裹 \| 第 <N> 轮丢弃与已送达的某一段完全相同的段 \| 字数=<N>` | INFO | 整段重复的 `final` 丢弃 |
| `工具包裹 \| 降级：<原因>` | WARN | 本请求从下一轮起不包裹、改用结束标记接着写，原因：`工具类中断第 2 次（<结束原因或幽灵调用、参数不符>）`、`发一段就停（疑似在等回执）`（包裹轮以 stop 结束、只交出 1 段且 `more=true`）、`包裹轮因上游静默被判断流连续第 2 次` |

**每轮进度**（来源为执行账户）：

| 进度 | 级别 | 含义 |
| --- | --- | --- |
| `自动续写 \| 第 <N> 轮结束 \| 方式=<方式> \| 本轮结束原因=<reason> \| 本轮输入=<N> \| 本轮输出=<N> \| 累计输出=<N> \| 总上限=<N> \| 下一步=<第 N+1 轮（接续方式）/结束（原因）>` | INFO | 每一轮结束一行（第一轮还没交出内容、交回生成链路按现有规则重新生成或结束时不写；只有一轮、不续写的请求通常也不写）。方式：`官网续写`（能力码 91 的模型按官网分段；默认的总上限下只有目录单轮上限 32768 的分段，65536 的只发一轮普通请求，见 [anti-truncation.md](anti-truncation.md) 3.11.1）、`模拟续写`（延长轮与“发一段就停”的降级轮）、`模拟续写（官网续写中断后）`、`断点续写`（含换号后的续写轮）、`异常结束续写`、`思考耗尽重发`、`标记核对`、`结尾核对`（含与标记核对、包裹核对合并的那一轮）、`包裹续写`、`包裹核对`；接续方式：`原生预填充`、`补用户消息`、`不带模型轮`（只交出了思考）、`回执续接`（仍包裹的轮次）。有不计入总上限的输出（救援轮的思考、没有交给客户端的正文、从头重写之前的各轮，见 [anti-truncation.md](anti-truncation.md) 3.4）时累计输出写成 `累计输出=<N>（其中 <M> 不计入总上限）`，累计输出因此可以大于总上限；下面几行的 `累计输出` 相同。本轮结束原因为上游原始原因，断流时为 `-`。`下一步=结束（<原因>）` 的原因除下文“不续写”一行列出的以外还有（这些照上游结束，只写在进度行，不写“不续写”行）：`上游结束`、`达到输出总上限`（剩余额度不足 256 token 也算）、`上游要求续写但没有续写 token，按 max_tokens 结束`（带前缀的请求只在不能改用模拟续写时写：之前或本轮交出过函数调用、媒体输出，结构化输出，必须调用函数，总上限已写满，或思考还没交出、改由重新生成处理）、`本轮没有新的正文（思考占满单轮上限），不续写`、`达到最多轮数`（一个请求最多 64 轮）、`本轮有工具调用或媒体输出，不续写`、`缺结束标记，malformed_response 之后不核对`、`标记核对通过`、`more=false（写完了）`、`包裹核对通过`、`包裹核对：malformed_response 之后不核对`、`完成帧 stop 之后流尾报错，不核对`；体面结束而没有特别原因时为 `未救回，按 max_tokens 返回已写内容` |
| `自动续写第 <N> 轮等待<账号每分钟窗口/出口令牌/账号短冷却结束> \| 方式=<方式> \| 原因=<原因> \| 等待=<时长>` | INFO | 下一轮等号池准入（每轮每种原因最多一行），原因写法与重新生成不准入时相同 |
| `自动续写第 <N> 轮：上游不接受以模型轮结尾的请求，改回在末尾补用户消息重试一次 \| 模型=<模型> \| 通道=<playground/build> \| 原因=<上游说明>` | WARN | 原生预填充被 400 拒绝，这一轮补用户消息重发（与客户端预填充同一份记忆） |
| `自动续写 \| 第 <N> 轮接缝处理 \| 规则=<末尾重叠/重写半句/词中断开/去掉前言> \| 去掉=<N> 字节` | INFO | 新一轮开头与已写正文重复或重写了半句，去掉重复部分；去掉前言只出现在结尾核对轮：回复第一行像前言、其余只有闭合写法时去掉第一行 |
| `自动续写 \| 第 <N> 轮接缝处理 \| 规则=<补空格/段间分隔/栅栏换行> \| 补上=<N> 字节` | INFO | 补上词间空格；段间分隔只出现在“发一段就停”的降级轮；栅栏换行为上文停在没闭合的代码块里的一行中间、新一轮第一行就是闭合栅栏时先补的 1 字节换行（所有非包裹的续写轮，不记 recovery 标志） |
| `自动续写 \| 第 <N> 轮开头疑似前言（未删除）` | INFO | 只记标志 `preamble`，不删 |
| `自动续写 \| 第 <N> 轮正文开始后上游静默 <秒>s，结束这一轮改为断点续写` | WARN | 正文开始后上游连续 90 秒没有任何字节（连接没断），只结束这一轮、断点续写（`full-` 扣住期间同样计时；只有思考时不算） |
| `自动续写 \| 官网续写第 <N> 轮中途断开，之后改用模拟续写 \| 已写=<N> token` | WARN | 能力码 91 的模型中途断开（下一段在发送时网络就断了也算）、允许救援：从下一轮起按模拟续写，不再切回（`official_break`）。某一段以 `stop` 写完之后发核对轮也改用模拟续写，但没有断开，不写这一行 |
| `自动续写 \| 官网续写第 <N> 轮写到上限却没有续写凭证，之后改用模拟续写` | WARN | 能力码 91 的模型写满了一段（以 22 或 `max_tokens` 结束）、总上限还没写满，上游却没有给下一段要用的续写 token：从下一轮起按模拟续写接着写，不再切回（`token_lost`，[anti-truncation.md](anti-truncation.md) 3.11.2）。每请求最多一行，写在这一轮（第 N 轮）的进度行之后；那一行的“方式”为 `模拟续写`，还没有正文、只有思考时为 `思考耗尽重发`。只写带 `long-`、`full-` 的请求；不带前缀按官网分段的请求在这种情况下就此结束，只在进度行写原因 |
| `抗截断 \| 第 <N> 轮没有写出正文（<原因>），同一轮再发一次 \| 连续第 <k> 次` | INFO | 续写轮因断流、流尾 5xx、上游静默或浏览器无回应而一个字都没写出来：同一轮原样再发（[anti-truncation.md](anti-truncation.md) 3.4“无进展”，recovery 标志 `break_retry`），连续最多 2 次、每次照占一轮救援名额；同一类断流连续第 2 次照旧停，停止原因为 `无进展（救援轮没有新的正文）`。写在没写出正文的这一轮（第 N 轮）的进度行之后，`<原因>` 与那一行的结束原因相同，如 `流中断（页面读流报错）`、`流尾 HTTP 503`、`正文开始后上游静默`；下一轮的“方式”与这一轮相同。只记轮次、原因与次数，不记正文 |
| `抗截断 \| 上游拦截后换写法续写 \| 第 <N> 轮 \| 写法=<概括写法/只写概要/略过这一段/略过这一段，换号> \| 原因=<拦截原因> \| 同一断点第 <k> 次` | INFO | 上游内容拦截救援阶梯（[anti-truncation.md](anti-truncation.md) 3.14.6）：已输出后以内容类原因（`safety`、`recitation`、`blocklist`、`prohibited_content`、`spii`）被拦截、同一断点原样续写之后仍被拦截，第 N 轮换成第 k 级（2–4）的写法要求：`概括写法` 用自己的话、一般读者可读，`只写概要` 下一段只写概要，`略过这一段` 略过下一段（`block_skip`），`略过这一段，换号` 为第 4 级改在新账号上发（`ANTI_TRUNCATION_BLOCK_SWITCH=true`，`block_switch`，写在“准备换号”那一行之前，新账号上不再写）。写在这一轮的进度行之后、发出之前（每个换写法的轮一行）；只记轮次、写法、原因码与级，不记正文。第 1 级（原样续写）不写这一行；用完时停止原因为 `同因重复：<原因> 连续 <N> 次（换写法已用完）` |
| `抗截断 \| 第 <N> 轮被上游拦截，退回到上一个完整句子 \| 丢掉未交出的 <N> 字节` | INFO | 拦截后的回退（[anti-truncation.md](anti-truncation.md) 3.9.1）：本请求出现过拦截救援阶梯判定之后，第 N 轮又被内容拦截、判定按阶梯续写，这一轮句末之后还没交给客户端的残句丢掉，模型从上一个完整句子接着写（recovery 标志 `rollback`，中断记录这一段 `rb<N>`）。写在这一轮的进度行之前；只记轮次与字节数，不记正文。没有丢掉任何字节（这一轮正好停在句末）时不写 |
| `自动续写 \| 第 <N> 轮因账号失败准备换号接着写 \| 方式=<方式> \| 本轮结束原因=<reason 或 -> \| 原因=<额度用完（429）/登录失效（401）/账号额度冷却（由 429 写入）> \| 已输出=<N> 字节 \| 累计输出=<N> \| 总上限=<N> \| 错误=<错误>` | WARN | 救援中遇到账号失败，交出续写状态给换号（只写日志，账号状态由接手的一方处理一次） |
| `自动续写 \| 第 <N> 轮被上游拦截，准备换号接着写 \| 方式=<方式> \| 本轮结束原因=<拦截原因> \| 原因=上游拦截（<拦截原因>） \| 已输出=<N> 字节 \| 累计输出=<N> \| 总上限=<N>` | WARN | 内容拦截救援阶梯第 4 级改在新账号上发（`ANTI_TRUNCATION_BLOCK_SWITCH=true`，[anti-truncation.md](anti-truncation.md) 3.12.2、3.14.6），交出续写状态给换号。不是账号失败：旧账号不冷却、不复核、不记 4xx 证据、不计连续失败与出口失败，运行日志不写“账号切换”；只记轮次、原因码与字节数 |
| `自动续写 \| <停止说明> \| 方式=<方式> \| 累计输出=<N> \| 总上限=<N> \| 原因=<错误>[ \| 断流前最后一帧：…]` | WARN | 这一轮以错误结束、不能再续写（输入超过账号上限时为 INFO）：已写内容保留，照流内错误的规则写上游 4xx 证据（`上游返回 4xx … \| 自动续写第 <N> 轮`）、处理账号状态（额度冷却不升档、登录失效复核）。停止说明：`第 1 轮…`/`续写第 <N> 轮…` 后接 `输出中断，`、`发送失败，`、`从头重写，已放弃，`、`完成帧 stop 之后流尾报错，`、`被本服务结束（<原因>），`，再接 `按 max_tokens 结束（已输出的内容完整返回）` 或 `按配置返回错误`；输入超限为 `续写后的输入超过账号输入上限，不再续写，<结尾>`；`full-` 扣住期间续写循环以外的失败为 `full- 一次性交付：输出中断，<结尾>` 或 `full- 一次性交付：第 1 轮被本服务结束（<原因>），<结尾>`（结尾为 `按 max_tokens 结束（已写内容完整返回）` 或 `按配置返回错误`）。读流中断时末尾附“断流前最后一帧”（见下文） |

`ANTI_TRUNCATION_ENABLED=false` 的 `long-` 按抗截断之前的写法，停止说明为 `续写第 <N> 轮输出中断，按 max_tokens 结束（已输出的内容完整返回）`、`续写第 <N> 轮发送失败，按 max_tokens 结束（已输出的内容完整返回）`、`续写第 <N> 轮被本服务结束（<原因>），按 max_tokens 结束（已输出的内容完整返回）`、`续写后的输入超过账号输入上限，不再续写，按 max_tokens 结束`，只在第二轮起出现（不附 `provider_finish_reason`）。这时客户端还没收到任何内容的（必须调用工具而扣着的内容不交出，或不返回的思考）没有内容可交，停止说明为 `续写第 <N> 轮发送失败，客户端还没收到任何内容，整个请求按失败处理（重新生成、换号或报错）` 或 `续写第 <N> 轮输出中断，…`（WARN）：这一行只说明情况，之后与第一轮失败时一样写——断流与流尾 5xx 写 `客户端还没收到内容，同账号重新生成 | …`，其余由换号循环写 4xx 证据、冷却与换号；作废的几轮不计入 `rounds` 与 `recovery`。必须调用工具而扣着的内容还没交出时本服务的期限到期，不写 `被本服务结束`，整个请求按扣住期间到期结束（`本服务期限截断 | 阶段=扣住期间…`，对外 504）。建不出续写计划时 `模型名带 long- 前缀，本次不自动续写：<原因>，按普通请求处理`（INFO）的原因除上文“识别与开关”列出的模型目录类原因外，另有 `总上限 <N> 不超过官网续写的单轮上限 <N>`、`结构化输出（JSON Schema 或 JSON 模式）不能模拟续写`、`请求带 Google 内置工具（联网搜索、URL Context、地图、代码执行），来源与引用位置按单轮给出，不能模拟续写`、`LONG_OUTPUT_MAX_TOKENS=0（不延长）`、`总上限 <N> 不超过模型单轮上限 <N>`（默认总上限 65536、单轮 65536 的模型就写这一条）；这时只发一轮，最大输出为 min(单轮上限, 总上限)，不按客户端的值。每轮进度的 `下一步=结束（<原因>）` 同样照抗截断之前写：`上游结束`、`上游要求续写但没有续写 token，按 max_tokens 结束`、`本轮有工具调用，不续写`、`本轮有代码执行或媒体输出，不续写`、`本轮有搜索来源（groundingMetadata），不续写`、`本轮没有新的正文（思考占满单轮上限），不续写`、`达到输出总上限`、`达到最多轮数`。唯一的例外是安全边界：本来要发延长轮而本轮最后一个带内容的帧形态异常时不发，这一轮的进度行写 `下一步=结束（本轮最后一个带内容的帧形态异常（策略提示帧嫌疑），不续写）`（中断记录的下一步同样写这个原因），结束事件照上游原样（不附 `provider_finish_reason`）。本服务的期限结束一轮时 `被本服务结束（<原因>）` 的原因为 `本服务首事件后空闲期限 <DURATION> 到期`、`本服务正文开始后上游静默 <秒>s 到期`、`本服务总时长上限 <DURATION> 到期`、`离续写的绝对总时长上限 <DURATION> 不到 <DURATION>，不再续写`（只带 `full-` 的请求为 `离总时长上限 <DURATION> 不到 <DURATION>，不再续写`；`full-` 扣住期间的总时长到期为 `本服务总时长上限 <DURATION> 到期（full- 一次性交付扣住输出）`）。处理账号状态失败时另写 WARN `自动续写失败后写回账号状态失败 | 原因=<错误>` 或 `自动续写失败后写回账号冷却失败 | 原因=<错误>`。

**不带前缀的官网分段**：能力码 91 的模型经 Playground 收到不带前缀、客户端最大输出超过 32768 的请求时照官网分段（规则见 [protocol.md](protocol.md#不带前缀的官网分段能力码-91)），行的写法、级别与来源同上一段抗截断关闭的 `long-`，方式都是 `官网续写`：

- 每段结束写一行 `自动续写 | 第 <N> 轮结束 | 方式=官网续写 | …`，只有一段时也写（下一步为 `结束（上游结束）` 等）：这一行说明这次按官网分段编码发送。第一段还没交出内容、可能重新生成时不写。
- 下一段等号池准入时写 `自动续写第 <N> 轮等待…`；第二段起失败时写 `自动续写 | 续写第 <N> 轮输出中断，…`、`…发送失败，…` 或 `…被本服务结束（<原因>），…`（WARN），上游 4xx 另写一行证据（末尾 `| 自动续写第 <N> 轮`），账号的额度冷却、登录复核照流内错误写。客户端还没收到任何内容时同上一段。写了几段、客户端仍没收到任何内容而要重新生成的（必须调用工具却一直没有调用、函数调用格式错误等），与只发一段的请求一样写 `工具约束未满足，同账号重新生成 | …` 或 `客户端还没收到内容，同账号重新生成 | …`，之后各段从第 1 轮重新计；不写 `工具约束未满足，续写已发第二轮，不重新生成`（`long-` 请求写；不带前缀的请求只在续写后的输入超过账号输入上限、或离绝对总时长上限太近而停止续写时写）。
- 不写 `…前缀已识别`、`本次不自动续写` 与 `抗截断 | …`；没有分段的请求（经 Build 发送、模型没有能力码 91 等）不写上面这些行，最大输出因此被截到单轮上限时只写一行 `客户端最大输出 <N> 超过模型单轮上限 <M>，…`（见 [API 请求](#api-请求)）。总上限最多 65536（单轮上限更高的模型为单轮上限），客户端给得更大时发送前写一行 `客户端最大输出 <N> 超过普通请求的总上限 <M>，按 <M> 分段发送`，各行的 `总上限` 为 `<M>`。前缀被开关去掉的 `long-`、`full-` 请求照旧先写上文“识别与开关”里 `…已关闭（…），按普通请求处理` 那一行，之后同样分段。
- `request.finished` 与用量账本的 `rounds` 为段数，`recovery` 为 `extended:extend[,extend…]`（只有一段时不写）；`req_flags` 不因分段带 `long`、`full`。中断记录里第二段起的阶段为 `延长轮`（`interrupts` 列写 `e`）。

**最终结果**（每个触发过救援或因某个原因不续写的请求一行）：

| 进度 | 级别 | 含义 |
| --- | --- | --- |
| `抗截断 \| 已救回 \| 轮数=<N> \| 原因=<各次触发的中文原因,…> \| 最终结束原因=<reason>` | INFO | 救回。`原因` 为各次触发的中文写法，逗号连接，例如 `流中断（流结束前没有完成帧）`、`正文开始后上游静默`、`本服务首事件后空闲期限到期`、`缺结束标记`、`写到单轮上限`、`more=true 但上游已结束`、`结尾代码块没闭合`、`结尾标签没闭合`、`结尾停在标签中间`；触发码只写在 `recovery` 里 |
| `抗截断 \| 未救回，按 max_tokens 返回已写内容 \| 轮数=<N> \| 原因=<各次触发的中文原因,…> \| 停止原因=<原因>[ \| 最后错误=<错误>]` | WARN | 救不回：已写内容完整交给客户端，按 `max_tokens`（OpenAI 为 `length`）结束并附 `provider_finish_reason`（`interrupted`、`other`、`unspecified`、`malformed_function_call`、`unexpected_tool_call`、`malformed_response`、`policy_frame`、`too_many_tool_calls`、`missing_thought_signature`；上游拦截续写救不回时为 `interrupted`，不写拦截原因名；Gemini 写进 `finishMessage`）。例外：前面的轮次已交出函数调用、最后一轮以错误中断时，客户端看到 `stop`、不附 `provider_finish_reason`（这一行与 `recovery` 照样记未救回，见 [protocol.md](protocol.md)“函数调用之后上游结束生成”）。救援换号换不成时停止原因为 `换号没有成功（<原因>）`，原因与 `救援换号 \| 未换成：<原因>` 相同（下一行同） |
| `抗截断 \| 未救回，按配置返回错误（ANTI_TRUNCATION_NONSTREAM_FAILURE=error） \| 轮数=<N> \| 原因=<各次触发的中文原因,…> \| 停止原因=<原因>[ \| 最后错误=<错误>]` | WARN | `error` 方式（全部 `full-` 与客户端要求非流式的 `long-`）：丢掉已写内容，响应头还没发出时对外 502（英文文案，见 protocol.md），本服务内不换号重来 |
| `抗截断 \| 救援轮结束原因读不出，如实返回 \| 结束原因=<reason> \| 轮数=<N>` | WARN | 救援轮的结束原因读不出（可能是本服务不认识的拦截原因，也可能是协议变了）：已写内容保留，结束原因原样（`unspecified`，标明读不出），不续写、不重来、不换号。上游给出明确拦截原因（`safety`、`prohibited_content` 等）或救援轮的请求被 promptFeedback 拦截时照常断点续写（内容类原因按拦截救援阶梯换写法，其他拦截原因与 promptFeedback 同一拦截原因连续 2 次就停），结果记在“已救回”或“未救回”那一行 |
| `抗截断 \| 不续写：<原因>` | INFO | 没有发救援轮、因某个原因不续写（按 3.16 体面结束或如实结束），或按 stop 结束而另有原因（核对后仍缺标记、包裹核对后仍未表态或仍是绕过、`ANTI_TRUNCATION_MAX_ROUNDS=0` 不核对；之前发过救援轮时同样写这一行，不写“已救回”）。原因有：`本轮有函数调用`、`结束原因读不出`、`本轮最后一个带内容的帧形态异常（策略提示帧嫌疑）`、`续写轮从头重写，已放弃`、`核对后仍缺标记`、`救援轮数已用完（<N>）`、`救援轮数达到硬上限（16）`、`无进展（救援轮没有新的正文）`、`同一位置反复断（救援轮新增 <N> 字节又以同一原因结束）`、`剩余输出额度不足 256`、`过载收紧中不在同账号重发`、`同因重复：<原因> ×2`（工具类另有 `，已加工具说明`）、`同因重复：<原因> 连续 2 次`（非内容类拦截原因、promptFeedback 与 `ANTI_TRUNCATION_BLOCK_RETRIES=0` 时的上游拦截，不看进展）、`同因重复：<原因> 连续 <N> 次（换写法已用完）`（内容类拦截在同一断点超过最高级 1+`ANTI_TRUNCATION_BLOCK_RETRIES`，N 为同一断点被拦截的次数，默认 5；另记 `same_cause`）、`malformed_response 已续写过一次`、`思考耗尽重发已用过一次`、`浏览器无回应已续写过一次`、`流尾 504 已续写过一次`、`TOO_MANY_TOOL_CALLS`、`MISSING_THOUGHT_SIGNATURE`、`结构化输出`（只体面结束的计划）、`官网续写中途断开，之前的轮次已交出函数调用或媒体输出，不改用模拟续写`、`包裹核对后仍未表态`、`包裹核对后仍是绕过`、`ANTI_TRUNCATION_MAX_ROUNDS=0，不核对`、`结尾核对后仍没闭合`（发过结尾核对、照上游结束时结尾仍有结构没闭合）、`结尾核对轮的回复没有收住结构，已丢弃，按核对前的 stop 结束`、`结尾核对轮从头重写，已丢弃，按核对前的 stop 结束`、`结尾核对轮<原因>，按核对前的 stop 结束`（核对轮新正文不到 1KB 就失败，原因为 `中途断开（<分类>）`、`出错（<分类>）`、`被上游拦截（<原因>）`、`只有思考`、`没有回复`、`结束原因读不出`、`策略提示帧嫌疑`、`异常结束（<原因>）`；这些都按 `stop` 结束，不受 `ANTI_TRUNCATION_NONSTREAM_FAILURE` 影响）、`标记核对轮<原因>，按核对前的 stop 结束`（能力码 91 的模型：标记核对没问成，原因写法同上，另有 `从头重写，已丢弃`、`换号没有成功（<原因>）` 与 `没有发出：<停止原因>`——要发的核对被护栏拦下，停止原因为 `救援轮数已用完（<N>）`、`无进展（救援轮没有新的正文）`、`剩余输出额度不足 256`、`达到最多轮数` 等；`recovery` 标志 `check_failed`）、`核对轮被上游拦截，不再续写`（能力码 91 的模型：核对轮被拦截又不能照核对前的 stop 结束，按没写完结束，写在“未救回”一行的停止原因里）、`完成帧 stop 之后流尾报错，不在同一账号上续写`、`包裹轮写到单轮上限、被切断的那段连续整段丢失，不再延长`、`续写后的输入超过账号输入上限`、`达到最多轮数`（一个请求最多 64 轮，之前各轮都是延长轮、这一轮本要发救援轮时）与不可续写的错误的中文名（`流尾 HTTP 504`、`流尾 HTTP 429`、`本服务期限到期`、`协议解析错误（JSON 语法错误）` 等，写法同中断记录的原因）。只写在每轮进度 `下一步=结束（<原因>）` 里、不写这一行的原因见上文“每轮进度” |

**交出前的重新生成与工具说明**（抗截断范围内；写法与上文“客户端还没收到内容，同账号重新生成”相同，WARN）：

```text
WARN  account@example.com  客户端还没收到内容，同账号重新生成 | 第 1/2 次 | 结束原因=空回复（stop 且没有任何输出） | 本次耗时=4.2s | 输入=已换随机后缀
WARN  account@example.com  客户端还没收到内容，同账号重新生成 | 第 1/2 次 | 结束原因=只有思考（max_tokens，正文为空） | 本次耗时=31.0s | 输入=思考降到最低
WARN  account@example.com  客户端还没收到内容，同账号重新生成 | 第 1/2 次 | 结束原因=unexpected_tool_call | 本次耗时=9.2s | 输入=已换随机后缀，已加工具说明
WARN  account@example.com  客户端还没收到内容，已加工具说明重新生成后仍是 unexpected_tool_call，同因重复，不再重新生成 | 结束原因=unexpected_tool_call | 本次耗时=8.7s
WARN  account@example.com  客户端还没收到内容，同账号重新生成 | 第 1/2 次 | 结束原因=prohibited_content（交出前被上游拦截） | 本次耗时=6.3s | 输入=思考降到最低
WARN  account@example.com  客户端还没收到内容，被上游拦截而思考已是最低，不重新生成（拦截不换随机后缀） | 结束原因=prohibited_content（交出前被上游拦截） | 本次耗时=5.9s
```

交出前被上游内容拦截（结束原因为 `safety`、`recitation`、`blocklist`、`prohibited_content`、`spii`，没有任何可见输出，`full-` 只扣住了思考也算；`ANTI_TRUNCATION_BLOCK_RETRIES` 不为 0）时，原因写 `结束原因=<原因>（交出前被上游拦截）`，只把思考降到最低重新生成（`输入=思考降到最低`），不换随机后缀、不加工具说明，与其他交出前重新生成共用每请求 2 次。客户端思考已是最低或关闭、或模型不支持调节思考（降低思考后发往上游的请求不变）时不重新生成，写 `客户端还没收到内容，被上游拦截而思考已是最低，不重新生成（拦截不换随机后缀） | 结束原因=<原因>（交出前被上游拦截） | 本次耗时=<DURATION>`，按上游结果结束；重新生成的那次再被拦截时同样写这一行（每请求实际最多重新生成 1 次）。`language`、`image_*`、`provider_N`、未知名称、完成帧之后流尾另有错误、`ANTI_TRUNCATION_BLOCK_RETRIES=0` 时不写这两行，照上游结果结束（[anti-truncation.md](anti-truncation.md) 3.14.6 的第 0 轮）。

| 进度 | 级别 | 含义 |
| --- | --- | --- |
| `抗截断 \| 已加工具说明 \| 原因=上一次 <结束原因或迹象> \| 类型=<无可用工具/只能用声明的工具/只有 final 可用>` | INFO | 被放弃的这次表现出想调工具（工具类结束原因、幽灵调用、没开工具又要求联网时的只有思考或空回复），这次发送在系统指令末尾加了工具说明（每次发送一行；第一轮永远不加，拦截类原因、`malformed_response`、策略提示帧之后不加） |
| `抗截断 \| 提示里要求联网搜索，但请求没有开启搜索工具（模型名加 -online 可开启）\| 依据=联网/搜索类词语 \| 本请求在抗截断范围内：截断后的重试会加工具说明` | INFO | 请求没开任何工具、提示里又要求联网（每请求最多一行，只写类别，不写命中的文字；不改请求）。只在本请求真的自动打开了搜索（请求标志有 `auto_search` 或 `regen_search`，含之前的尝试已提前打开、随后停用并换号的）时不写（提前打开了读网页或代码执行时请求已带工具，同样不写；与管理页标签、`diag_truncation.sh` 同一口径，见[自动打开内置工具](#自动打开内置工具)）；`off` 时照写 |

**中断记录与帧形态**：每次上游生成（第一轮、被放弃的重新生成、救援轮、延长轮）记一段，请求里有中断（不是正常结束；或空回复、只有思考；或帧形态异常；或调用了没有声明的函数）时，每次中断写一行 WARN（不论带不带前缀；Build 通道只在建出了续写计划时记）：

```text
WARN  account@example.com  中断记录 | 第 1 次 | 阶段=首轮 | 原因=unexpected_tool_call(12) | 已交出=否 | 本次正文=0 字节 | 本次思考=812 字节 | 工具调用片段=无 | 函数调用 Part=0 | 帧形态=正常 | 请求标志=no_tools,ask_search | 耗时=9.2s | 下一步=同账号重新生成（输入=已换随机后缀，已加工具说明）
WARN  account@example.com  中断记录 | 第 2 次 | 阶段=重新生成 | 原因=malformed_function_call(10) | 已交出=否 | 本次正文=0 字节 | 本次思考=640 字节 | 工具调用片段=结束说明里的调用 default_api.google_search | 函数调用 Part=0 | 说明=无可用工具 | 同因连续=2 | 帧形态=正常 | 请求标志=no_tools,ask_search | 耗时=8.7s | 下一步=停止（同因重复，已加工具说明）
WARN  account@example.com  中断记录 | 第 1 次 | 阶段=首轮 | 原因=流结束前没有完成帧 | 已交出=是 | 本次正文=2310 字节 | 本次思考=0 字节 | 工具调用片段=无 | 函数调用 Part=0 | 帧形态=正常 | 请求标志=long,no_tools | 耗时=41.3s | 下一步=断点续写第 2 轮 | 断流前最后一帧：角色=有 | 用量=无 | 生成标记=有 | 结束原因=无 | 片段=1 | 正文=312 字节
```

| 字段 | 含义 |
| --- | --- |
| `阶段` | `首轮`、`重新生成`、`救援轮`、`延长轮`（序列化写法 `f`、`g`、`r`、`e`） |
| `原因` | 结束原因带编号（如 `unexpected_tool_call(12)`），或断流与错误的中文名：`流结束前没有完成帧`、`帧间 EOF（上游干净收流）`、`帧中途 EOF`、`页面读流报错`、`浏览器连接断开`、`浏览器无回应`、`浏览器取数出错`、`连接重置`、`读流出错`、`流尾 HTTP <码>`、`本服务期限到期`、`本服务首事件后空闲期限到期`、`正文开始后上游静默`、`策略提示帧嫌疑`、`续写轮从头重写`、`协议解析错误`、`输入被拦截（<原因>）` 等；序列化写法为原因码（`no_finish_frame`、`page_read_error`、`browser_disconnected`、`browser_stall`、`eof_between_frames`、`conn_reset`、`trailer_5xx:<码>`、`trailer_504`、`idle`、`quiet`、`policy_frame`、`429`、`401` 等） |
| `工具调用片段` | 结束说明里被调用的名字（只取 `print(` 之后、`(` 之前的标识符，最长 64 字符，不取参数）；包裹轮只写函数名与 `（结束说明共 <N> 字）`，不截取原文 |
| `未声明的函数调用` | 这次生成调用了请求里没有声明的函数（幽灵调用，包裹轮的 `final` 不算）时写 `未声明的函数调用=<名字>`（第一个这样的函数名，只取标识符），写在 `函数调用 Part` 之后；序列化标志为 `ghost` |
| `说明`、`同因连续` | 只在抗截断范围内：这次加了工具说明的类型、同一类原因连续出现的次数（2 次起写） |
| `中间帧续写凭证` | 只在按官网续写编码时写：`中间帧续写凭证=无` 或 `中间帧续写凭证=有（第 N 帧）`（只记有无与帧序号，不记内容） |
| `帧形态` | 本次最后一个带内容的帧与本次前面带内容的帧比较：`正常`、`异常`（策略提示帧嫌疑）、`无`（没有带内容的帧） |
| 序列化标志 | `d`（之前已交出）、`v<字节>`（本次正文）、`t<字节>`（本次思考）、`call:<被调名>`、`fc:<函数名>`、`ghost`（调用了没有声明的函数）、`code`（代码执行）、`hint`（加了工具说明）、`bp<k>`（这一段按上游内容拦截救援阶梯第 k 级发出，k 为 2–4；第 1 级原样续写不写）、`rb<N>`（这一段被内容拦截后回退、丢掉了 N 字节还没交出的残句；`v<字节>` 照旧是上游写出的全部正文）、`shape`（帧形态异常）。例：`1.f=unexpected_tool_call,v0,t812;2.g=malformed_function_call,call:default_api.google_search,hint,v0,t640`、`1.f=prohibited_content,v2310,t0;2.r=prohibited_content,d,v40,t0,rb12;3.r=stop,d,v900,t0,bp2` |

读流中断时，“中断记录”、`自动续写 | … | 原因=…` 与交出前重新生成的那一行末尾附上本次最后一个带内容的帧的形态摘要 `断流前最后一帧：角色=<有/无> | 用量=<有/无> | 生成标记=<有/无> | 结束原因=<有/无> | 片段=<N> | 正文=<N> 字节`（Build 的 chunk 没有生成标记这一项；不含内容）。以完成帧、异常结束原因或流尾 4xx/5xx 结束而最后一个带内容的帧形态异常时，另写一行 INFO `帧形态异常 | 阶段=<阶段> | 本轮结束=<原因> | 断流前最后一帧：…`（判定表第 21 行的依据：上线后在运行日志里搜 `断流前最后一帧`、`帧形态异常`，看形态异常的有多少、集中在哪些模型）。

**救援换号**（只因额度用完 429、登录失效 401 与由 429 写入的额度类冷却，每请求最多 2 次；另外内容拦截救援阶梯第 4 级在 `ANTI_TRUNCATION_BLOCK_SWITCH=true` 时可换号 1 次，计入这 2 次）：

| 进度 | 级别 | 含义 |
| --- | --- | --- |
| `救援换号 \| 第 <N> 轮 \| 原账号=<账号> \| 原因=<额度用完（429）/登录失效（401）/账号额度冷却（由 429 写入）/上游拦截（<拦截原因>）> \| 已输出=<N> 字节 \| 新账号=<账号>` | WARN | 新账号选到后一次写出；新账号接着写，写的内容接在同一条回复里。原因为 `上游拦截（<拦截原因>）` 时是拦截换号（新账号上的第一轮就是第 4 级“略过这一段”），旧账号照正常响应记成功侧 |
| `救援换号 \| 未换成：<原因>，交出已写内容`（`error` 方式为 `…，按配置返回错误`） | WARN | 没有可换的账号、刹车拒绝、登录失效或额度的换号上限或每请求账号上限用完等，按失败方式结束（来源 `service`）；紧接着的最终结果行（`抗截断 \| 未救回，…`）停止原因为 `换号没有成功（<原因>）`，原因与这一行相同 |
| `…，救援换号换不成，按失败方式结束` | （选号日志原有级别） | 带着续写状态以额度不足、候选全部冷却、额度试探暂停或排队超限结束选号时，选号日志的结尾（代替“立即返回 429/503”），结果看紧接着的 `救援换号 \| 未换成` |
| `模型过载刹车中，救援换号不发往上游，交出已写内容 \| 分区=<分区> \| <恢复时刻>\| 级别=<N>` | WARN | 换号的续写运行被模型过载刹车拒绝（不记 `overload_paused`） |
| `救援换号前释放原账号租约失败 \| 原因=<错误>` | WARN | `long-` 换号前释放旧租约失败（不结束请求） |
| `救援换号前写回账号状态失败 \| 原因=<错误>`、`救援换号前原账号的上游事件流未及时结束` | WARN | `long-` 换号前处理旧账号时的异常 |
| `救援换号的新账号没有交出首个事件 \| 原因=<原因>`、`救援换号的新账号空闲到期后上游事件流未及时结束` | WARN | 新账号发出后一直不回，按“换不成”交出已写内容 |

换号时旧账号照流内错误处理一次：上游 4xx 证据行末尾写 `自动续写第 <N> 轮`，额度 429 写冷却（出过字的账号不升档），401 复核标记登录失效。账本的账户与访问日志的目标账号是最后一个账号（用量全记在它名下），之前的账号在 attempts 里，`recovery` 带触发码 `switch`。

**回答已完整之后流尾报错**（抗截断范围内的 Playground 请求与所有 Build 请求；判定表第 15 行）：完成帧 `stop` 已经收到、回答已交出之后流尾才报错（5xx、429、401 等），按正常完成交给客户端，写一行 WARN `回答已完整（完成帧 stop），之后流尾报错，按正常完成 | 错误=<摘要>`（完成帧是其他结束原因或交给客户端的结束原因不同时为 `上游已结束生成（完成帧 <reason>），之后流尾报错，按 <reason> 结束 | 错误=<摘要>`）；`request.finished` 与用量账本的 `error` 写 `回答已完整后上游流尾报错（已按正常完成交给客户端）: <原因>`（另一种为 `上游已结束生成（完成帧 <reason>）后流尾报错（按 <reason> 交给客户端）: <原因>`），不复用“函数调用之后”的写法。上游错误照流内错误处理账号（4xx 证据与冷却日志末尾写 `回答已完整之后`），写回失败时另写 WARN `回答已完整之后上游流尾报错，写回账号状态失败 | 原因=<错误>`。

**时间线示例**（`long-` 流式请求在第一轮中途断流，第二轮写完）：

```text
INFO  service  模型名带 long- 前缀已识别，发送时按模型目录决定是否自动续写 | 客户端输出上限=未给出 | LONG_OUTPUT_MAX_TOKENS=65536
INFO  a@example.com  抗截断 | 已加结束标记 [[END]] | 历史补标记=3 条
INFO  a@example.com  自动续写 | 第 1 轮结束 | 方式=断点续写 | 本轮结束原因=- | 本轮输入=18234 | 本轮输出=2310 | 累计输出=2310 | 总上限=65536 | 下一步=第 2 轮（补用户消息）
WARN  a@example.com  中断记录 | 第 1 次 | 阶段=首轮 | 原因=流结束前没有完成帧 | 已交出=是 | 本次正文=2310 字节 | … | 下一步=断点续写第 2 轮 | 断流前最后一帧：…
INFO  a@example.com  自动续写 | 第 2 轮接缝处理 | 规则=末尾重叠 | 去掉=42 字节
INFO  a@example.com  自动续写 | 第 2 轮结束 | 方式=断点续写 | 本轮结束原因=stop | 本轮输入=20611 | 本轮输出=5120 | 累计输出=7430 | 总上限=65536 | 下一步=结束（上游结束）
INFO  a@example.com  抗截断 | 已救回 | 轮数=2 | 原因=流中断（流结束前没有完成帧） | 最终结束原因=stop
```

后续轮次的准备 WAA proof、等响应头不再逐轮写 `WAA proof 完成`、`上游已返回响应头`（第一轮照常写）；两轮之间超过 15 秒没有事件时照常写 `事件流停顿` 与之后的 `事件流恢复`；等号池准入的时间不触发首事件后空闲期限，开始发送下一轮后，准备 WAA proof、等响应头与首个字节仍受它约束（见 protocol.md）。

### 自动打开内置工具

`AUTO_BUILTIN_TOOLS` 不是 `off` 时（默认 `early`；README 的“自动打开内置工具”，设计见 [auto-tools.md](auto-tools.md)），客户端没声明任何函数与内置工具的请求可能由本服务替它打开谷歌搜索（`google_search`）、读网页（`url_context`）或代码执行（`code_execution`），写下面这些行：L1–L8、L10 写在请求时间线（来源为执行账户；经请求进度写，有排查观察者时同步进排查记录时间线），以固定前缀 `自动打开内置工具 | ` 开头（app 层的扣住说法为 `自动打开内置工具：`，见表后）；L9 是保存设置、这一项有变化时写在运行日志（来源 `service`）的一行，以 `自动打开内置工具设置已更新并立即生效 | ` 开头，不进请求时间线。这些行只写类别名、工具名、模型 ID、通道、状态码与判断原因，不写用户正文、提示词、链接、搜索词、上游结束说明原文与错误文案。`off` 时（以及客户端自己声明了工具、模型名带 `-online`、`tool_choice=none` 的请求）请求时间线里一行都不写，请求、事件与日志与原先逐字节相同。

```text
INFO  a@example.com  自动打开内置工具 | 提前打开 google_search | 依据=联网/搜索类词语 | 客户端没声明工具（AUTO_BUILTIN_TOOLS=early）
INFO  a@example.com  自动打开内置工具 | 思考先扣住，等正文开始或本次生成结束再交出（模型若去调没开的内置工具，可同账号打开它重新生成） | 首个上游事件=1.2s
WARN  a@example.com  自动打开内置工具 | 客户端还没收到内容，模型去调没开的 google_search：同账号打开它重新生成 | 第 1/2 次 | 迹象=结束原因 malformed_function_call，结束说明里的调用 google_search | 本次耗时=3.2s | 输入=已打开 google_search，已换随机后缀
INFO  a@example.com  自动打开内置工具 | 模型去调 code_execution，但客户端已收到内容（不改工具，救援轮的工具与第一轮逐字节相同），按原有规则处理 | 迹象=幽灵函数调用 code_execution
```

| # | 进度 | 级别 | 含义 |
| --- | --- | --- | --- |
| L1 | `自动打开内置工具 \| 提前打开 <工具>[、<工具>…] \| 依据=<类别>[、<类别>…] \| 客户端没声明工具（AUTO_BUILTIN_TOOLS=early）` | INFO | 最后一条用户消息命中提前开的词表，第一次发送就带上对应工具（每请求一行，换号、改用其他模型后的尝试决定相同时不重复）。工具按 `google_search`、`url_context`、`code_execution` 的固定顺序；类别为 `联网/搜索类词语`、`时效信息类词语`、`网页链接`、`运行代码/计算类词语`。请求标志补 `auto_search`、`auto_url`、`auto_code` |
| L2 | `自动打开内置工具 \| 不提前打开 <工具>：<原因>[ \| 依据=<类别>]` | INFO | 词表命中却不打开、兜底打开过的工具这次加不上、编码前校验不通过（每请求每工具一行）。原因：`不是纯文本请求`、`结构化输出`、`历史里有函数调用或函数结果`、`模型目录没有 <能力名> 能力`（能力名为 `google_search`、`browse`、`code_execution`）、`请求里有带凭据或一次性参数的链接`（读网页，另补 `want_url`）、`本模型在 <Playground/Build> 上暂不自动打开（上游拒绝过，至 15:04:05）`、`抗截断关闭的 long- 只做失败兜底`、`这次的模型不支持兜底打开过的 <工具>`、`编码前校验不通过，已去掉自动工具`（后两种不写 `依据`；时刻按服务器本地时区） |
| L3 | `自动打开内置工具 \| 客户端还没收到内容，模型去调没开的 <工具>：同账号打开它重新生成 \| 第 <N>/2 次 \| 迹象=<迹象> \| 本次耗时=<DURATION> \| 输入=<改动>` | WARN | 失败兜底：客户端还没收到任何内容，同账号把这个工具追加进请求重新生成（每次一行，占用交出前重新生成的每请求 2 次，每个即多发了一次）。迹象：`结束原因 <reason>，结束说明里的调用 <名字>`、`幽灵函数调用 <名字>`、`代码执行片段`、`包裹轮里的调用 <名字>`（名字只取标识符）；输入：`已打开 <工具>`，工具包裹的 `full-` 另有 `已去掉工具包裹（改用结束标记）`（`ANTI_TRUNCATION_MAX_ROUNDS=0` 时为 `已去掉工具包裹`），有随机后缀时另有 `已换随机后缀`，用 `，` 连接。被放弃的那次扣住的思考不交给客户端；中断记录这一段为 `已交出=否`、`下一步=同账号重新生成（输入=<改动>）`。请求标志补 `regen_search`、`regen_url`、`regen_code` |
| L4 | `自动打开内置工具 \| 模型去调 <工具>，但<原因>，按原有规则处理 \| 迹象=<迹象>` | INFO | 有信号但没兜底（每请求每工具一行），请求照原规则结束。原因：`客户端已收到内容（不改工具，救援轮的工具与第一轮逐字节相同）`、`流式请求没有查资料类字眼，思考未扣住`、`思考已扣住满 15 秒`、`重新生成次数已用完（2 次）`、`本请求已打开过 <工具>`（这一种不补 `want_*`）、`请求已结束`、`续写循环没有交回第一轮`（按构造不出现）、与 L2 相同的条件原因（`模型目录没有 <能力名> 能力`、`请求里有带凭据或一次性参数的链接`、`结构化输出` 等），以及与“客户端还没收到内容，同账号重新生成”相同的期限与准入原因（`剩余期限不足（不到本次耗时的 1.2 倍），不重新生成 \| 剩余=<DURATION>`、`首事件超时不到…的 1.2 倍…`、`账号冷却至 15:04:05（原因=…）` 等 `ReserveRegeneration` 的原文）。请求标志补 `want_search`、`want_url`、`want_code` |
| L5 | `自动打开内置工具 \| 思考先扣住，等正文开始或本次生成结束再交出（模型若去调没开的内置工具，可同账号打开它重新生成） \| 首个上游事件=<DURATION>` | INFO | 第一次扣住思考（每请求最多一行）：可能兜底、这次发送没有任何工具、不是 `full-` 与抗截断关闭的 `long-`，且非流式或流式请求的最后一条用户消息带查资料类字眼。扣住期间首事件超时暂停、首事件前期限改按上游活动判空闲 |
| L6 | `自动打开内置工具 \| 思考已扣住 <DURATION>，先交出；这次生成之后不再因模型调内置工具而重新生成` | INFO | 流式请求扣住满 15 秒（以之后的第一个上游事件或这次生成结束时发现为准）先放出（每请求最多一行） |
| L7 | `自动打开内置工具 \| 上游拒绝了带自动工具的请求（HTTP 400），去掉 <工具>[、<工具>…] 原样重发`；搜索额度为 `（搜索额度 HTTP 429）` | WARN | 带自动工具的发送还没交出任何内容就被上游以 400 拒绝，或这次发送带 `google_search` 时遇到能认出是搜索额度的 429（额度指标含 search 或 grounding，或错误说明含 grounding）：本请求先停用自动工具（补 `auto_off`），去掉全部自动工具在同账号原样重发一次（不占重新生成次数，搜索额度 429 不冷却账号、不换号）。本账号不能马上重发（每分钟名额已满、出口限速、账号冷却）时写 `…，但<ReserveRegeneration 原文>，不在本账号马上重发，交给生成服务再试（不冷却账号，之后的尝试不带自动工具）`：错误不交给客户端，生成服务换号再试（号池里没有其他可用账号时在原账号排队等名额；指定账号的请求在原账号），不写账号冷却、不计入额度失败与连续失败上限、不退避，随后写一行 `自动打开内置工具：上游拒绝了带自动工具的请求，本账号不能马上去掉工具重发（<原因>），<换号（没有其他可用账号时在原账号排队）/原账号（指定账号）>再试，之后的尝试不带自动工具 \| 第 1/1 次`（INFO，见表后）；本请求已重发过一次时写 `…，但本请求已重发过一次，按原规则返回错误`。中断记录的下一步为 `去掉自动工具重发` |
| L8 | `自动打开内置工具 \| 去掉自动工具后上游接受：<模型>（<Playground/Build>）暂不自动打开内置工具（至 15:04:05）` | INFO | L7 的重发没有再报同类错误，按“模型 + 通道”记下：400 记 30 分钟，搜索额度 429 按上游给的重试时间（没有时 30 分钟，最长到次日额度重置）；时刻按服务器本地时区。记忆期内的请求：提前开的词表命中时写 L2；出现兜底信号时写 L4 并补 `want_*`（两者的原因同为 `本模型在 … 上暂不自动打开…`）；两者都没有时不写 |
| L9 | `自动打开内置工具设置已更新并立即生效 \| AUTO_BUILTIN_TOOLS=<early/fallback/off>（<提前开 + 失败兜底/失败后才开/关闭>）` | INFO | 保存服务配置、这一项的生效值有变化时写在运行日志（来源 `service`）；之后开始的请求按新值，进行中的请求、换号与改用其他模型沿用开始时的值 |
| L10 | `自动打开内置工具 \| 带自动工具的发送遇到 HTTP <状态码>（分不清是否由自动工具引起）：照原规则处理，本请求之后不再自动打开内置工具`；首事件超时写 `带自动工具的发送遇到 首事件超时（…）` | WARN | 带自动工具的发送遇到分不清原因的 429（裸限流、只靠文案判出的额度 429、这次发送没带 `google_search` 时的搜索额度 429 等）或 5xx，或开启 `FIRST_EVENT_TIMEOUT` 时首事件超时（提前打开的搜索可能让首事件变晚；只在这次发送带着自动工具时写，状态写类别、不附错误文案）：照原规则冷却、换号或重发，本请求之后的尝试不再加自动工具（补 `auto_off`，每请求最多一行）；同一次生成里流尾 5xx 之后的原样重发先去掉自动工具，`客户端还没收到内容，同账号重新生成 \| …` 一行与中断记录的输入写 `已去掉自动工具`。带额度指标的模型额度 429、过载 503、原生续写被拒的 400、输入超过上限、官网停用 Build 生成的 400、401、403 照原规则、不停用、不写这一行 |

上游拒绝了带自动工具的请求、本账号不能马上去掉工具重发（L7 的“交给生成服务再试”写法）时，生成服务另写一行（INFO，与原生续写被拒、本账号不能马上重发的“上游不接受以模型轮结尾的请求，本账号不能马上重发（…）”同一处理）：

| 进度 | 级别 | 含义 |
| --- | --- | --- |
| `自动打开内置工具：上游拒绝了带自动工具的请求，本账号不能马上去掉工具重发（<原因>），<换号（没有其他可用账号时在原账号排队）/原账号（指定账号）>再试，之后的尝试不带自动工具 \| 第 1/1 次` | INFO | 不冷却账号、不计入额度失败与连续失败上限、不退避、不计入出口判定、不写“账号切换”；不固定账号的请求换号，号池里没有其他可用账号（单账号号池、其余账号冷却或不可用）时原账号仍在候选里，照选号的原规则排队等它的名额再试；指定账号的请求在原账号再试；每请求最多一次 |

扣住思考期间，app 层的首事件等待说法改写（`AUTO_BUILTIN_TOOLS` 不是 `off`、不是 `full-`、工具约束不要求必须调用时；`off` 时逐字节不变，见[流式等待](#流式等待)）：

| 进度 | 级别 | 含义 |
| --- | --- | --- |
| `自动打开内置工具：思考先扣住，等正文开始或本次生成结束再交出 \| 已等待=<DURATION> \| 模型=<模型> \| 网络字节=<N> \| 最近网络=<DURATION>` | INFO | 扣住超过 15 秒还没交出首个事件（代替 `上游首事件等待` 与“生成服务扣住上游事件等待工具调用”） |
| `自动打开内置工具：扣住的上游事件已交出 \| 等待=<DURATION> \| 事件=<KIND> \| 模型=<模型>` | INFO | 扣住超过 15 秒后交出（代替“扣住的上游事件已交出”）；访问日志的 `first_event_ms`、排查记录的首事件时间与“上游第一个事件在第 N 秒才到达”的发现都按交出时刻算，以 L5 的 `首个上游事件=` 为准 |

扣住期间本服务的期限到期时，`request.error` 为 `本服务扣住期间空闲期限 <DURATION> 到期（自动打开内置工具扣住思考，上游没有动静）: …` 或 `本服务总时长上限 <DURATION> 到期（自动打开内置工具扣住思考）: …`（代替“生成服务扣住上游事件等待工具调用”的写法；客户端收到的仍是 504 官方原句）。`long-` 的第一轮在扣住期间到期时与 `full-` 一样只结束这一轮：扣住的思考先放出，之后照判定表断点续写或保留内容体面结束（与 `off` 时思考已交出的结果相同，`自动续写 | 第 1 轮结束 | 方式=断点续写 | 本轮结束原因=本服务首事件后空闲期限到期`），不以这两种错误结束；只有这一轮什么都还没交出（兜底重新生成之后的那次发送在任何事件之前停住）时才照原规则以它结束整个请求。

`抗截断 | 提示里要求联网搜索，但请求没有开启搜索工具…` 一行只在本请求真的自动打开了搜索（请求标志有 `auto_search` 或 `regen_search`）时不写：搜索可能由自动工具接手时（`AUTO_BUILTIN_TOOLS` 不是 `off`、客户端没声明工具、模型支持搜索、不在拒绝记忆期内、本请求没有停用等）留到这次生成结束再决定，没打开搜索（`fallback` 而模型照常回答、`early` 没命中词表等）照 `off` 的原文写；自动工具不会接手的请求当场决定：本请求之前的尝试已自动打开过搜索（提前打开后被上游拒绝、首事件超时等停用并换号）时同样不写，否则照原样写。每请求最多一行（换号、救援换号接着写共用）；第一次尝试结束时已写、换号后的尝试才兜底打开搜索的，已写的一行不撤回。管理页请求卡片在结束原因旁按上面的标志显示“已自动打开：搜索”（悬停说明写这次用没用上）“重新生成时打开：搜索”“模型想调：搜索（没打开）”“自动工具已停用”，提前打开过任何工具（`auto_search`、`auto_url`、`auto_code`：发出去的请求已带工具）或兜底打开过搜索（`regen_search`）时不再显示“要求联网但没开工具”。`bash tools/diag_truncation.sh` 按“模型 × 通道”另写一行 `自动打开内置工具：提前打开 N（其中用上 M），兜底打开 K（即兜底额外发送 K 次），想调没打开 J，因上游报错停用 E`（K 为 `regen_*` 标志个数之和），“要求联网但没开工具”一项不计带 `auto_search`、`auto_url`、`auto_code`、`regen_search` 的记录。日志那一行、管理页标签与诊断脚本三处口径一致：提前打开过任何工具（`auto_search`、`auto_url`、`auto_code`：发出去的请求已带工具）或兜底打开过搜索（`regen_search`）时日志不写（提前打开的工具已在请求里，请求不算“没开任何工具”）、标签不显示、诊断不计；只兜底打开了读网页或代码执行（`regen_url`、`regen_code`，第一次发送没带工具）或只有 `auto_used`、`auto_off` 时日志照写、标签照常显示、诊断照常计。罕见例外：日志按每次尝试发出去的请求判断，标签与诊断按整个请求的标志判断，之前的尝试提前打开过读网页或代码执行、之后的尝试没再带上（停用后换号、改用不支持该工具的模型、拒绝记忆等）时，之后的尝试可能写那一行，标签与诊断仍排除；反过来先写了那一行、之后的尝试才提前打开的，同样日志有、标签没有（[auto-tools.md](auto-tools.md) 4.6）。

### 请求取消的断开现场

状态为 `cancelled`（HTTP `499`）的请求，`request.finished` 的摘要后附上断开现场，载荷里另有 `request.disconnect`：

```text
WARN  account@example.com  请求已取消 | 客户端断开 | 阶段=首事件前 | 响应头=已提交（断开前 0s） | 已写出=1 块 196 B | 距最近写出=0s | 距最近数据=0s | 距上游最近事件=无 | 已用时=10.1s | 写响应头后立即断开（经中转时多为下游在响应头之前已断开）
WARN  account@example.com  请求已取消 | 客户端断开 | 阶段=流中 | 响应头=已提交（断开前 0s） | 已写出=1 块 210 B | 距最近写出=0s | 距最近数据=0s | 距上游最近事件=0s | 已用时=3.4s | 写响应头后立即断开（经中转时多为下游在响应头之前已断开）
WARN  account@example.com  请求已取消 | 客户端断开 | 阶段=首事件前 | 响应头=已提交（断开前 50s） | 已写出=6 块 6 B | 距最近写出=9.9s | 距最近数据=无 | 距上游最近事件=无 | 已用时=60.1s
WARN  account@example.com  请求已取消 | 客户端断开 | 阶段=流中 | 响应头=已提交（断开前 41.8s） | 已写出=4 块 1.5 KB | 距最近写出=9.8s | 距最近数据=31.2s | 距上游最近事件=31.2s | 已用时=42s
WARN  service  请求已取消 | 服务端取消（管理端取消请求，或服务停止、重启时关闭的 Live 会话） | 阶段=首事件前 | 响应头=未提交 | 已写出=0 块 0 B | 距最近写出=12.3s | 距最近数据=无 | 距上游最近事件=无 | 已用时=12.3s
```

```json
{"time":"2026-10-31T10:05:39Z","level":"WARN","msg":"请求已取消 | 客户端断开 | 阶段=流中 | …","event":"request.finished","source":"account@example.com","request":{"id":"resp_example","state":"cancelled","status":499,"disconnect":{"initiator":"client","phase":"mid_stream","headers_sent":true,"written_bytes":1536,"written_chunks":4,"since_last_write_ms":9800,"since_last_data_write_ms":31200,"since_headers_sent_ms":41800,"since_upstream_event_ms":31200,"elapsed_ms":42000}}}
```

| 字段 | 摘要里的写法 | 含义 |
| --- | --- | --- |
| `initiator` | `客户端断开` / `服务端取消（…）` | `client`：下一跳关闭了连接（请求的 context 被取消，在处理函数返回前发现）；经 new-api 等中转时指中转关闭了到本服务的连接，不一定是手机断开的那一刻（见下文）。`service`：连接没有断开，请求以取消结束（管理端取消请求；停止或重启生成服务时关闭已建立的 Live 会话也可能记在这里，其余进行中的请求按 `503 service_stopped` 记为失败，不是取消） |
| `phase` | `阶段=首事件前` / `阶段=流中` | 断开时是否已收到上游首个事件（`before_first_event` / `mid_stream`） |
| `headers_sent`、`since_headers_sent_ms` | `响应头=已提交（断开前 X）` / `未提交` | 断开前是否已提交响应头（流式请求首事件前的等待到时也会先提交），以及提交后多久断开；没提交时省略 `since_headers_sent_ms` |
| `right_after_headers` | 末尾的 `写响应头后立即断开（…）` | 客户端在提交响应头后 1 秒内断开，与 `phase` 无关；为假时省略。经 new-api 等中转时多为下游在本服务写响应头之前就已断开（见下文） |
| `written_chunks`、`written_bytes` | `已写出=N 块 X` | 断开前写给下一跳的响应体块数与字节数，含心跳；SSE 每个事件算一块 |
| `since_last_write_ms` | `距最近写出` | 最后一次写出（含换行与 `: ping` 心跳、响应头）到断开的时长；什么都没写过时从请求进入服务算起。只反映本服务到下一跳这一段：中转会丢掉换行与注释心跳 |
| `since_last_data_write_ms` | `距最近数据` | 最后一次写出中转会转发的数据（SSE 的 `data:` 行与非 SSE 响应体的内容，含数据型心跳；不含换行与 `: ping`）到断开的时长，反映中转后面的客户端那一段多久没收到字节；一块数据都没写过时省略，摘要写 `无` |
| `since_upstream_event_ms` | `距上游最近事件` | 上游最近一次事件（生成服务每转发一个上游事件记一次）到断开的时长；还没有上游事件时省略，摘要写 `无` |
| `elapsed_ms` | `已用时` | 请求进入服务到断开的时长 |

怎么看（直连与经 new-api 等中转统一按下面的规则）：

- **先看 `距最近数据`**。几十秒、`已用时` 扎堆在 60 秒或 100 秒附近：连接这么久没有中转会转发的数据，被前置 nginx（`proxy_read_timeout` 默认 60 秒）、Cloudflare（100 秒）或手机系统、VPN、运营商掐断。开启数据型心跳（`STREAM_DATA_HEARTBEAT`，默认开启）；Interactions 只有 `: ping` 注释心跳，经中转时这一段同样没有数据，靠中转自己的 ping。Responses 平时也写 `: ping`，但连续 30 秒没有写出事件时那一次心跳改发 `response.in_progress`（data，中转会转发），所以 Responses 的 `距最近数据` 正常不超过约 40 秒（30 秒阈值加 10 秒心跳间隔）：更长本身就是异常（例如写出被阻塞），不要靠打开中转的 ping 解决。`距最近写出` 很短而 `距最近数据` 很长，说明换行或 `: ping` 心跳一直在写，但中转把它们丢了，传不到它后面的客户端。
- **`响应头=已提交` 而 `距最近数据=无`**：响应头提交后一块中转会转发的数据都没写出，只有换行或 `: ping` 心跳（关闭数据型心跳或官方 SDK 直连）。Responses、Interactions 提交响应头后立即写出 `response.created`、`interaction.created`（data），不会是 `无`；它们按上一条看 `距最近数据` 的长短（Responses 超过约 40 秒即为异常）。经中转时等同于从进入服务到断开，中转后面的客户端一直零字节（本次事故的形状：响应头已提交、只有换行心跳、`已用时` 约 60 秒），按 `已用时` 代替 `距最近数据` 套用上一条。直连的客户端能收到这些心跳，不在此列。
- **`距最近数据` 在 10 秒以内仍断开**：数据型心跳已经写到下一跳，客户端那一段仍断开，多半是客户端自己走了（转入后台、切网、用户取消），或中转没把数据转给它的客户端（Claude 格式的客户端经 new-api 时，第一块心跳让 new-api 写出 `message_start`，之后的空心跳块被丢弃），对照中转与客户端的日志。带 `写响应头后立即断开` 的先按下一条看。
- **“写响应头后立即断开”**（摘要末尾带这一句，`right_after_headers` 为真：`响应头=已提交（断开前 0s 左右）`，提交后 1 秒内断开，已写出的块很少）：与阶段无关。经 new-api 时多为手机在本服务写响应头之前就断开了：new-api 发上游请求时不绑定手机那条连接，要等收到本服务的响应头、进入读流的循环后，才发现手机那条连接的 context 已取消，随即关闭上游响应体（到本服务的连接），所以这里看到的断开时刻晚于手机真实断开的时刻。首个事件在等待时长（带排队上限的请求，即两份主用模型列表里的模型与 `OTHER_QUEUE_WAIT` 开启时的其他模型，为 50 秒；没有排队上限的默认 10 秒；按 `MODEL_FALLBACKS` 改用的目标模型从改用时刻起按它自己的排队上限加 5 秒重新计，合计最多 50 秒）到时之前没到时，响应头随一块心跳提交，表现为 `阶段=首事件前`、`已用时` 接近等待时长；首个事件在等待内就到了（多数第 4 轮这类请求，首个思考几秒内就到）时，响应头随首个事件提交，表现为 `阶段=流中`、`距上游最近事件≈0`、`已用时` 为首个事件的时刻，已写出的是首个事件的块，**不代表手机收到过数据**，不要按上一条当成“收到数据后客户端自己走了”。真实断开时刻看 new-api 日志里的 `stream ended … reason=client_gone` 及其时间；这类断开发生在本服务写响应头之前，只能靠 new-api 自己的 ping 保活。
- **`距上游最近事件` 很长而 `距最近数据` 很短**：上游在长思考或排队，数据型心跳一直在写。
- **`服务端取消`**：看同一时刻的管理操作（管理端取消活动请求）与生命周期日志。停止或重启生成服务时，进行中的生成（含排队等首轮预热第一个 Worker 的请求）、计数、视频、文件、转写与 Live 会话建立改为按 `503 service_stopped` 记为失败（见上文“管理端取消活动请求时”一段），不再记成这里的取消；已经建立的 Live 会话被停止时仍可能记在这里。旧版本经管理页停止、重启（含保存需要重启生成服务的设置后自动应用）时，进行中的生成与转写几乎总是记成这里的取消，首轮等待中的请求错误为 `排队 … 后请求已取消（最后原因=等待首个 Worker 预热）`：停止先取消数据上下文，再由后台清理取消登记的请求，后者通常赶在服务停止的回调之前，现在两者谁先到都按服务停止记录。

生成服务转发上游事件时，下游（客户端或协议层）在终态之前先结束，请求时间线另写一行，记下断开前上游的状态：

```text
WARN  account@example.com  下游已断开，结束转发 | 阶段=流中 | 已用时=42.1s | 距上游最近事件=31.2s | 最近事件=reasoning | 推理=12 | 正文=0 | 网络字节=18240 | 最近网络=31.2s
```

`bash tools/diag_cancel.sh`（只读，读运行日志，邮箱打码）汇总最近被取消的请求：谁断开、断开阶段、是否已提交响应头、写响应头后 1 秒内断开的个数（不论阶段，两组都给提示；经 new-api 时多为手机在本服务写响应头之前就断开了）、断开前距最近数据写出、距最近写出与距上游最近事件的分布（响应头已提交却一块数据都没写出的按已用时计入“30 秒以上没有数据”与“只有换行或 `: ping` 在写”两条提示），并列出最近几个请求；`MINUTES`、`SAMPLES`、`MODEL`、`LOG_FILE`、`DIAG_NOW` 见脚本开头的用法。程序版本早于断开诊断的取消记录没有 `request.disconnect`，单独计数；早于数据写出诊断的记录没有 `since_last_data_write_ms`，按“距最近写出”计并注明。

### 处理请求时的 panic

下面这些地方 panic 时进程不退出，请求按 500 失败结束：HTTP 处理函数；生成请求的后台 goroutine（换号重试、转发上游事件、降级判定、开始生成时登记请求之后的步骤）；解码上游事件流（`GenerateContent` 与 Interaction 流）；核对工具调用契约；协议层的事件过滤（隐藏思维链、补发函数调用 ID、转换图片格式、登记图片签名）与后台刷新别名模型目录。租约照常释放，请求登记照常结束。

- 响应头提交前：客户端收到官方结构的 500（Gemini `INTERNAL`、OpenAI `server_error`、Anthropic `api_error`，消息为官方的内部错误措辞）。
- 响应头提交后：后台 goroutine 里的 panic 以流内的官方错误事件结束；HTTP 处理函数里的 panic 写完请求日志后中止连接（不写正常的流结尾，HTTP/1.1 不写 chunked 结尾、HTTP/2 发 `RST_STREAM`），客户端读到意外断开、知道回复不完整可以重试。不能正常收尾：Gemini SSE 没有结束标记，截断的流会被 SDK 当成完整回复。

运行日志另记一行带栈的 ERROR（`请求处理 panic，已恢复`、`生成请求后台 panic，已恢复` 或 `<步骤>时 panic，已恢复`，字段 `request_id`、`where`、`panic`、`stack`），生成请求的时间线写一行 `<步骤>时发生 panic，已恢复并结束本请求 | 错误=<panic 的值>`，`request.error` 为 `<步骤>时发生 panic（已恢复，栈见运行日志）: <panic 的值>`。处理函数主动中止连接（`http.ErrAbortHandler`）时同样写完请求日志后交给 net/http 断开。

### 解码容错

官网响应里有读不懂、但不影响正文的位置时（字段省略成 `null`、枚举不在表里、引用缺少网址、grounding 出现新的来源类型、函数参数的写法不常见、用量写成带小数的数、多个候选、Build 与 Interaction 的流尾状态码省略、Build 的图片搜索词与按模态用量明细类型不对等，完整的规则见 [protocol.md](protocol.md#解码容错规则)），本服务跳过这一项或取缺省值继续解码，正文照常交给客户端；原先这些位置按协议证据错误中止整次生成，客户端拿到 500 `An internal error has occurred`。每次容错在运行日志写一行 WARN，同一请求里同一种容错（方法、种类与去掉数组下标的位置都相同）只写一行，换号、重新生成与 `long-` 续写的各轮共用；Live 与 Robotics 会话按会话去重（整个会话的各条消息共用一份，音频分片不逐条刷屏）：

```json
{"time":"2026-11-03T13:10:48.66Z","level":"WARN","msg":"上游响应解码容错，已继续","request_id":"req_1762175448660000000_42","method":"GenerateContent","path":"$[0][][0][0][6][0][0][2]","kind":"引用条目缺少 URI，已跳过该条目","raw":"[0,10]"}
{"time":"2026-11-03T13:10:48.66Z","level":"WARN","msg":"上游响应解码容错，已继续","request_id":"req_1762175448660000000_42","method":"GenerateContent","path":"$[0][][0][0][7][1][1]","kind":"grounding chunk 的来源类型未知（下标 3），换成占位项","raw":"[null,null,null,[\"https://new.example\"]]"}
{"time":"2026-11-03T13:10:48.66Z","level":"WARN","msg":"上游响应解码容错，已继续","request_id":"req_1762175448660000000_42","method":"GenerateContent","path":"$[0][][2]","kind":"用量不是数组，已丢弃，改用本地估算","raw":"\"broken\""}
{"time":"2026-11-03T13:10:48.66Z","level":"WARN","msg":"上游响应解码容错，已继续","request_id":"req_1762175448660000000_43","method":"CreateInteractionStream","path":"$delta[1][7]","kind":"未识别的 content delta 字段（下标 7），已跳过","raw":"[\"new kind\"]"}
{"time":"2026-11-03T13:10:48.66Z","level":"WARN","msg":"上游响应解码容错，已继续","request_id":"req_1762175448660000000_43","method":"CreateInteractionStream","path":"$event[19][0][1]","kind":"最终状态不在表里，已交出内容，按 other 结束","raw":"7"}
{"time":"2026-11-03T13:10:48.66Z","level":"WARN","msg":"上游响应解码容错，已继续","request_id":"req_1762175448660000000_43","method":"CreateInteractionStream","path":"$delta[1][4][0]","kind":"视频 MIME 枚举不是整数，取缺省 MIME video/mp4","raw":"\"VIDEO_MP4\""}
{"time":"2026-11-03T13:10:48.66Z","level":"WARN","msg":"上游响应解码容错，已继续","request_id":"req_1762175448660000000_43","method":"CreateInteractionStream","path":"$event[19][0][12]","kind":"用量无法解码，改用本地估算","raw":"\"broken\""}
{"time":"2026-11-03T13:10:48.66Z","level":"WARN","msg":"上游响应解码容错，已继续","request_id":"req_1762175448660000000_44","method":"ProxyStreamedCall","path":"$[1][0]","kind":"流尾状态码省略或为 null，按 0（成功）","raw":"[]"}
{"time":"2026-11-03T13:10:48.66Z","level":"WARN","msg":"上游响应解码容错，已继续","request_id":"req_1762175448660000000_46","method":"ProxyStreamedCall","path":"$chunk.groundingMetadata.imageSearchQueries","kind":"图片搜索词列表不是数组，已忽略","raw":"\"类型=string\""}
{"time":"2026-11-03T13:10:48.66Z","level":"WARN","msg":"上游响应解码容错，已继续","request_id":"req_1762175448660000000_46","method":"ProxyStreamedCall","path":"$chunk.usageMetadata.promptTokensDetails[1]","kind":"按模态的用量明细有一项读不出，已忽略","raw":"{\"modality\":1}"}
{"time":"2026-11-03T13:10:48.66Z","level":"WARN","msg":"上游响应解码容错，已继续","request_id":"req_1762175448660000000_45","method":"GenerateContent","path":"$[0][][0][0][1]","kind":"结束原因为空串，按这一帧没有结束原因","raw":"\"\""}
```

| 字段 | 含义 |
| --- | --- |
| `request_id` | 请求 ID，与管理日志的 `request.id` 相同（经 `DecodeGenerateStream` 等直接解码、Live 会话时为空） |
| `method` | 上游方法：`GenerateContent`（Playground）、`ProxyStreamedCall`（Build）、`CreateInteractionStream`（Omni） |
| `path` | 第一次出现时的协议位置（`$[0][]` 为某一帧，路径规则同协议证据错误） |
| `kind` | 容错的种类与处理（中文），按它统计 |
| `raw` | 该位置的原文，最多 240 字节，超出部分写 `…（共 N 字节）`；先脱敏再截断：每个 JSON 字符串按解码后的值判断（`\n` 换行、`\/` 等转义已还原），去掉空白后 96 个字符以上、全是 Base64 字母的（媒体数据、签名）只写 `"<N 字符>"`；其他字符串里 96 个字符以上的 Base64 字母连续段（data URL 的数据部分、夹在文本或代码里的一段，分行的按换行连成一段）同样换成 `<N 字符>`、其余文字保留，如 `"data:image/png;base64,<480 字符>"`。不写媒体数据与提示词；图片搜索词由提示词得来，它与图片来源的图片地址只写 `"类型=<JSON 类型>"` |

经排查路由（`/trace/`）的请求在排查记录的 `notes` 里同样只记一次：`解码容错 | GenerateContent | 位置=$[0][][0][0][6][0][0][2] | 引用条目缺少 URI，已跳过该条目 | 原文=[0,10]`。请求的管理日志（时间线）不写这一行，`/api/status` 不加字段，`request.finished` 照常为成功。

怎么看：偶尔一行不用处理；某种 `kind` 持续出现说明官网改了协议，把这一行（含 `path` 与 `raw`）发给开发者，按新的字段补上解码。正文本身读不出来（正文、代码执行的代码或输出是对象或数组，帧、候选或代码执行 part 不是数组，函数调用缺少函数名，媒体数据不是 Base64）时仍按错误结束，`request.error` 带 `AI Studio <方法> 协议位置 …`；函数调用缺少函数名时为 `… 上游返回的函数调用缺少函数名，无法交给客户端执行`，对外 502 `The model returned a function call without a function name, so it cannot be executed. Please retry.`（原先为 500 通用措辞），不重新生成。

## 排队等待

生成请求在选号时没有立即可用的账号或 Worker 就排队等待。一次尝试排队满 2 秒仍没有取得账号时，请求时间线写一条 INFO `排队等待`；之后仍在等待的，每个请求最多每 15 秒写一条 WARN。很快取得账号的请求不写。重复的 WARN 全进程限流：每秒最多 2 条，最多攒 30 条；被省略的条数在下一次放行时另写一条服务日志 `排队进度日志已省略 N 条`，不写进任何请求的时间线。主用模型（按请求的号池命中 `PRIMARY_MODELS` 或 `ULTRA_PRIMARY_MODELS`）因容量原因排队时不写这一行，超过排队上限时只写 `主用模型排队超过 Xs，立即返回 429`（过了排队截止时间、有占位接着排的照常写，见下文 `继续等待` 一行）；普通号池的主用模型在候选全部冷却时的等待不受上限限制，照常写；Ultra 主用模型不等待冷却，写下一节的进度。其他模型（不在请求号池对应的列表里）的容量排队受 `OTHER_QUEUE_WAIT`（默认 30 秒，`0` 为关闭）限制，照常写这一行，超过上限时另写 `其他模型排队超过 Xs，立即返回 429`（见下文）。不等待的选号（流式优先 Playground 的第一步）不写。

| 字段 | 含义 |
| --- | --- |
| `原因` | 当前在等什么：`账号全部忙碌`、`没有空闲的 Worker 槽位`、`Worker 正在启动`、`Worker 正在扩容`、`Worker 容量已满`、`账号忙碌`、`账号冷却中`，开启补充池时另有 `补充池 Worker 全部忙碌`、`补充池 Worker 正在扩容`（见[补充池](#补充池)）；生成服务刚启动、请求号池里还没有已就绪的 Worker、要冷启动的备用账号所在的分区首轮预热还没出结果时为 `等待首个 Worker 预热`（等后台预热的第一个 Worker，不另起冷启动；该分区有 Worker 就绪或已没有可启动的账户时结束等待；备用账号都在首轮已出结果的分区时不等）；出口限流判定成立期间另有 `出口限速`（候选所在出口的令牌桶已满）与 `驻留账号该模型额度已用完`（受限出口上的备用账户已剔除、驻留里没有能服务该模型的热 Worker，补覆盖配额已满或正在启动），非主用模型按这两个原因累计排队最多 30 秒（见[出口限流](#出口限流)），这段时间不计入 `OTHER_QUEUE_WAIT`；某个号池的某个模型在额度学习期、冷启动试探的名额被占着时，需要冷启动的请求为 `等待额度试探结果`（计入排队上限，见[额度试探（冷启动学习期）](#额度试探冷启动学习期)）；同条件里有工具续调过了分界线、占着位在等、又有空着的账号时，新问题为 `工具续调优先`（先让续调取，同一个账号一直空着满 2 秒还没人取时照常取、只取这样的账号，计入排队上限；进度行里少见） |
| `已等待` | 排队的时间：每次选号从第一次等待到取得账号或选号结束按墙钟计，换号重试接着累加；两次选号之间上游处理、退避与 Worker 恢复的时间不算 |
| `尝试` | 第几次选号（换号重试递增） |
| `同条件队列` | 在选择条件相同的请求（模型、通道限定、号池等）中排第几、共几个，按取得槽位的先后：工具续调与响应头已写出的请求在前，同类按到达先后。同一个模型、选择条件不同的请求（例如 `long-`）也一起分先后，不计在这里 |
| `热空闲`、`热忙碌`、`备用`、`备用忙碌` | 本轮复查时该模型的候选数：已有 Worker 的账号与备用账号，冷却中的不计 |
| `每分钟已满` | 其中因最近 60 秒的生成请求已达 `ACCOUNT_RPM_LIMIT` 而按忙碌分组的候选数（已计入 `热忙碌` 与 `备用忙碌`）；为 0 时不写。在排除本请求已失败的 Worker 之前取，只作提示。满窗不算冷却，不新增等待原因：热账号都满时原因照常为 `账号全部忙碌` 等 |
| `启动中`、`最早恢复` | 有候选的 Worker 正在启动；候选中最早恢复的冷却还剩多久 |
| `出口限速`、`出口已满`、`下一个令牌` | 只在有候选因所在出口的令牌桶已满而按忙碌分组时写（写在 `启动中` 之后、`最早恢复` 之前）：`出口限速=<L>/分钟` 为候选所在出口通道当前的限速，`出口已满=<n>` 为这样的候选数，`下一个令牌=<DURATION>` 为主用模型下一个令牌还要等多久 |

请求在排队中超时或被取消时，错误写明最后的等待原因与已等待时间（同样只算排队的时间，上一次尝试在上游处理的时间不算），例如 `排队 5m0.004s 后请求超时（最后原因=账号全部忙碌）: context deadline exceeded`（其他模型开启 `OTHER_QUEUE_WAIT` 时多半先按下面的排队超限以 429 结束，排到请求期限的主要是 `OTHER_QUEUE_WAIT=0` 或排队上限接近 `REQUEST_TIMEOUT` 的情形）。它随 `request.finished` 的 `request.error` 写进请求日志与用量账本，对外仍是 504 或取消的官方措辞。生成请求以首事件前期限结束时前面另加 `本服务首事件前期限 <DURATION> 到期: `，例如 `本服务首事件前期限 5m0s 到期: 排队 4m59.9s 后请求超时（最后原因=账号全部忙碌）: context deadline exceeded`（见[流式等待](#流式等待)）。

```text
INFO  service  排队等待 | 原因=账号全部忙碌 | 已等待=2.004s | 尝试=1 | 模型=gemini-3.7-flash | 同条件队列=3/57 | 热空闲=0 | 热忙碌=40 | 备用=0 | 备用忙碌=0
WARN  service  排队等待 | 原因=账号冷却中 | 已等待=17.012s | 尝试=2 | 模型=gemini-3.7-flash | 同条件队列=1/12 | 热空闲=0 | 热忙碌=0 | 备用=0 | 备用忙碌=0 | 最早恢复=41s
INFO  service  排队等待 | 原因=账号全部忙碌 | 已等待=2.001s | 尝试=1 | 模型=gemini-3.7-flash | 同条件队列=1/4 | 热空闲=0 | 热忙碌=10 | 备用=0 | 备用忙碌=0 | 每分钟已满=6
WARN  service  排队进度日志已省略 128 条（全局限流：每秒最多 2 条）
```

主用模型排队超过排队上限时，请求时间线在 `service` 名下写一条 WARN，随后请求以 429 结束（对外 `Retry-After` 与响应头 `X-AIStudio2API-Reason: local_queue`，不按 `MODEL_FALLBACKS` 改用其他模型；原因为 `等待额度试探结果` 时照常改用，写法见[额度试探（冷启动学习期）](#额度试探冷启动学习期)）：

- `主用模型排队超过 <上限>，立即返回 429 | 原因=<原因> | 已排队=<DURATION> | 总耗时=<DURATION> | 尝试=<N> | 模型=<MODEL>[ | 同条件队列=<i>/<n>] | 热空闲=<N> | 热忙碌=<N> | 备用=<N> | 备用忙碌=<N>[ | 每分钟已满=<N>][ | 启动中=是][ | 最早恢复=<DURATION>][ | 驻留冷却=<N>][ | 工具续调=是][ | 占位=<已用>/<上限>]`
- 排队上限为 0 时为 `主用模型不排队，立即返回 429 | 原因=<原因> | 总耗时=<DURATION> | 尝试=<N>`，后面接同样的快照（从 `模型=` 起）。
- 其他模型（不在请求号池对应的主用列表里）超过 `OTHER_QUEUE_WAIT` 时为 `其他模型排队超过 <上限>，立即返回 429 | 原因=<原因> | 已排队=<DURATION> | 总耗时=<DURATION> | 尝试=<N>`，后面接同样的快照；`已排队` 另不含出口限速的排队（它有自己的上限），也不含失败的尝试、换号退避、等失败的 Worker 关闭这些不在选号里的时间（`OTHER_QUEUE_WAIT` 只计选号时的排队，`总耗时` 仍是全部）。出口限流判定成立期间按 `出口限速` 或 `驻留账号该模型额度已用完` 排队超过出口排队上限（30 秒）时同样写这一句（原先首段误写为“主用模型”），`<上限>` 为出口排队上限（工具续调为实际排的时长，见下文），`总耗时=0s`、`尝试=1`，不带候选快照。

`原因` 为最后一次等待的原因；`已排队` 为计入排队上限的时间（整个请求共用一份预算，不含请求自己现场冷启动、等这次选号发起的后台扩容与候选冷却的等待；后两者同样延后截止时间），`总耗时` 为从第一次选号起的墙钟时间（含失败的尝试与换号退避；主用模型的 `已排队` 同样含这两项，其他模型的不含），`尝试` 为第几次选号。从 `模型=` 起是超限这一刻的候选快照，`同条件队列` 到 `最早恢复` 与上表相同；`驻留冷却` 取自主用模型供给（`/api/status` 的 `primary_supply[].cooling`，约 30 秒统计一次的缓存）里该模型在请求号池对应分区的条目：不在排空中、是该模型的候选、但所有支持的启用通道都在冷却的驻留 Worker 数（含剩余不到 2 分钟的短冷却），缓存里没有对应条目时不写。快照只写进这一行，不进 `request.error` 与用量账本，那里仍是 `号池繁忙：模型 <MODEL> 暂时没有空闲的账号或 Worker，请稍后重试（[Ultra 号池，]已排队 <DURATION>，上限 <DURATION>[，总耗时 <DURATION>[（含<冷启动与扩容>）]][，第 <N> 次尝试]，最后等待原因：<原因>）`，其中 `<冷启动与扩容>` 为 `现场冷启动 <DURATION>`、`等后台扩容 <DURATION>` 之一，或两项都有时 `现场冷启动 <DURATION>、等后台扩容 <DURATION>`；生成服务刚启动时等首轮预热第一个 Worker（原因 `等待首个 Worker 预热`）的时间与等后台扩容一样按现场冷启动抵扣，同样记在 `等后台扩容` 里。出口限速排队超限另用首段 `出口限速：模型 <MODEL> 所在出口每分钟请求已满，请稍后重试（…）`（不写最后等待原因）。出口限流期间要冷启动的 Worker 被冷启动闸门暂停（转写、Live、Veo 选中没有 Worker 的账号，指定账户的生成请求）时同样按号池繁忙 429 返回：`已排队 0s，上限 0s`（没有排队），最后等待原因为 `出口限流中，冷启动按配额进行`，`Retry-After` 5 秒，响应头 `X-AIStudio2API-Reason: egress_limited`。`驻留冷却` 不小于 `热空闲` 加 `热忙碌` 时，驻留 Worker 大多对该模型在冷却（见[额度冷却日志](#额度冷却日志)的连续限流）；`bash tools/diag_busy.sh` 按这些快照归因并汇总。

```text
WARN  service  主用模型排队超过 10s，立即返回 429 | 原因=账号全部忙碌 | 已排队=10.204s | 总耗时=25.311s | 尝试=3 | 模型=<MODEL> | 同条件队列=2/9 | 热空闲=0 | 热忙碌=2 | 备用=0 | 备用忙碌=0 | 最早恢复=4m10s | 驻留冷却=6
WARN  service  主用模型不排队，立即返回 429 | 原因=没有空闲的 Worker 槽位 | 总耗时=1.2s | 尝试=1 | 模型=<MODEL> | 热空闲=0 | 热忙碌=4 | 备用=3 | 备用忙碌=0 | 每分钟已满=4 | 驻留冷却=1
WARN  service  其他模型排队超过 30s，立即返回 429 | 原因=没有空闲的 Worker 槽位 | 已排队=30.012s | 总耗时=30.012s | 尝试=1 | 模型=<MODEL> | 同条件队列=37/412 | 热空闲=0 | 热忙碌=0 | 备用=1 | 备用忙碌=0
```

工具续调，响应头已写出（200 已发出）、还没有内容的流式请求，以及临近每日额度重置时的新问题，到了排队截止时间不立即结束，以号池侧的原因结束后还可能用同一个模型再来一轮（规则见 README 的“主用模型”一节与 [development.md](development.md) 的“首个事件之前的等待”）。请求时间线在 `service` 名下写：

| 消息 | 级别 | 含义 |
| --- | --- | --- |
| `排队超过 <上限>，继续等待 \| 依据=<依据> \| 原因=<原因> \| 占位=<已用>/<上限> \| 最晚=<DURATION>` | WARN | 到了排队截止时间，取得占位、继续排队。`依据` 为 `工具续调`（响应头还没写出，`<上限>` 为分界线，一般为 `45s`）、`已回 200`，或 `每日额度 <DURATION> 后重置`（响应头还没写出的新问题，重置就在 3 分钟内、那时有已启动的账号恢复；重置在到达后不到 40 秒时不用占位，没有 `占位` 一项，`最晚` 为 `45s`）。`原因` 为这时在等什么；`占位` 为这个号池这个模型正在这样等的请求数（含本请求）与上限，上限按槽位与最近 2 分钟实际放行的个数算、随时在变，取得过占位的请求再要时不看上限（只是不超过请求数），所以已用可能大于上限（如 `3/2`）；`最晚` 为从请求到达算起最晚等到什么时候（首事件前期限之前 1 分钟）。取得账号后归还占位，之后的尝试失败、又要排队时会再写一行。工具续调在号池级裸限流成立、或出口限流期间等的只是受限出口上的账号（没有不在受限出口上、2 分钟内接得上的候选）时不写这一行、不再等，照排队超限以 HTTP 429 结束（越过之后多半又是裸 429，响应头写出之后的失败照样计费） |
| `已回 200 还没有内容，<DURATION> 后再试（第 <n>/3 轮）\| 原因=<原因>` | WARN | 这一轮以号池侧的原因结束，等这么久后重新选号、发送。`原因` 为 `额度不足：<具体原因>`、`候选全部冷却`、`租约账号发出前已冷却`、`模型过载`、`出口限速`、`驻留账号该模型额度已用完` 或 `等待额度试探结果`；这一轮一次都没有发往上游、只是等恢复或按出口限速排队时不计轮数，括号里写 `等恢复` |
| `工具续调，<DURATION> 后再试（第 <n>/3 轮）\| 原因=<原因>` | WARN | 响应头还没写出的工具续调，同上（`模型过载` 只再来一轮）；下一轮在到达后 35 秒左右之前开始，不用占位 |
| `工具续调，越过分界线，<DURATION> 后再试（第 1/3 轮 或 等恢复）\| 原因=<原因> \| 占位=<已用>/<上限>` | WARN | 响应头还没写出的工具续调，下一轮要到 35 秒左右之后才能开始：取得占位（已持有时写 `沿用`），越过分界线等下去，响应头在 50 秒时按 200 写出。只给一次机会（越过之后那一轮没发出去也算用过；之前已经整轮发出去、失败再来过的不越过），等恢复最多等 2 分钟，之后与拿到占位的续调一样接着排到最晚一轮；号池级限流成立、出口限流判定成立期间遇到过限流（而且正常的出口上没有 2 分钟之内接得上的账号；多出口时正常出口上有这样的账号照常越过，还没启动的坏号、启动时会分到受限出口的备用账号（由 IP 池分配出口时按会分到的端口判断，不看现在的默认出口）、补充池借不到的账号（没有 Worker 的成员在补充池已满、没有可替换的空闲 Worker 时）不算）、这一轮全是每日类额度失败、额度试探暂停中时不越过，照原规则立即返回 HTTP 429。`REQUEST_TIMEOUT` 使最晚一轮比写出响应头晚不到 1 分钟时同样不越过（非流式没有这个限制）。因正常出口上有接得上的账号而越过的，之后只用正常出口上的账号（Playground 优先的选号在 Playground 上没有时改为不限通道，照常写 `降级判定` 一类的 trace） |
| `工具续调，越过分界线之后等未受限出口上的账号恢复，<DURATION> 后再试（等恢复）\| 原因=<原因>` | WARN | 越过分界线之后只用正常出口上的账号（不再发往判定限流的出口），它们都还在冷却、这一轮没发往上游：在越过时的期限（越过那一刻加 2 分钟）之内接着等它们恢复，不算第二次越过；恢复晚于期限时照原规则返回 HTTP 429 |
| `每日额度 <DURATION> 后重置，<DURATION> 后再试（第 <n>/3 轮）\| 原因=<原因>` | WARN | 响应头还没写出时候选全部冷却，每日额度重置就在眼前（新问题 3 分钟内、工具续调 5 分钟内）、那时有已启动的账号恢复：等到重置再来一轮，随机延后不到 2 秒。`原因` 为 `候选全部冷却`、`额度不足：其余候选全部冷却` 或 `额度不足：没有其他可换的账号`；括号里同上 |
| `<开头>，占位已满，不再试 \| 原因=<原因> \| 占位=<已用>/<上限>` | WARN | 本可以再来一轮，但这样等的请求已到上限：随后按这一轮的错误结束。`<开头>` 为 `已回 200 还没有内容`（错误在流内）、`工具续调`（要越过分界线时，返回 HTTP 429）或 `每日额度 <DURATION> 后重置`（返回 HTTP 429；新问题的上限为恢复的槽位数的三分之二，工具续调与平时相同） |

- 这些请求以额度不足、候选全部冷却、额度试探暂停、等额度试探结果超限、上游出口限流或出口限速排队超限结束选号时，那一行的结尾写 `结束这次选号，可能稍后再试`，代替 `立即返回 429`；之后还会交给 `MODEL_FALLBACKS` 时仍写交给它。响应头还没写出的新问题只有候选全部冷却、每日额度重置就在 3 分钟内时才这样写。有没有再来看紧接着的一行，没有时就是按这个错误结束（响应头已写出时在流内，还没写出的为 HTTP 429）。模型过载的 `换号用尽仍过载，返回 503` 与账号全部忙碌等的排队超限一行不改写。
- 工具续调的排队超限一行末尾写 `工具续调=是`，`<上限>` 为排到分界线的时长（一般为 `45s`，不是配置的排队上限）；其他模型按出口限速排队超限的一行没有候选快照，同样写这两项，`<上限>` 为按出口限速实际排的时长（例如先有一次 4 秒的失败尝试时为 `41s`）。
- 占位后仍等到最晚一轮的，照常写 `主用模型排队超过 <上限>，立即返回 429 | …`（或 `其他模型排队超过 …`），`<上限>` 为实际用的上限，例如 `14m0s`；没有占位而结束时 `<上限>` 仍是配置的排队上限，行尾另写 `占位=<已用>/<上限>`。不占位等到每日额度重置、之后仍排不到的新问题写到分界线为止的时长（`45s`）。对外的 `Retry-After` 建议间隔仍按配置的排队上限。
- 等待再试期间请求被取消时，`request.error` 为 `已回 200，等待再试 <DURATION> 后请求结束（上一轮：<错误>）: context canceled`，响应头还没写出的工具续调开头写 `工具续调，等待再试`，新问题写 `等每日额度重置，等待再试`。

```text
WARN  service  排队超过 30s，继续等待 | 依据=已回 200 | 原因=账号全部忙碌 | 占位=1/8 | 最晚=14m0s
WARN  service  排队超过 45s，继续等待 | 依据=工具续调 | 原因=账号全部忙碌 | 占位=3/8 | 最晚=14m0s
WARN  service  主用模型排队超过 45s，立即返回 429 | 原因=账号全部忙碌 | 已排队=45s | 总耗时=45s | 尝试=1 | 模型=<MODEL> | 同条件队列=9/21 | 热空闲=0 | 热忙碌=4 | 备用=2 | 备用忙碌=0 | 工具续调=是 | 占位=8/8
WARN  account@example.com  Ultra 主用模型额度不足，结束这次选号，可能稍后再试 | 原因=额度失败已达换号上限 | 额度失败=3 | 总耗时=1m0.4s | 建议重试=5s
WARN  service  已回 200 还没有内容，5s 后再试（第 1/3 轮）| 原因=额度不足：额度失败已达换号上限
WARN  service  排队超过 30s，继续等待 | 依据=每日额度 1m30s 后重置 | 原因=账号全部忙碌 | 占位=2/5 | 最晚=14m0s
WARN  service  Ultra 主用模型候选全部冷却，结束这次选号，可能稍后再试 | 最早恢复=2m0s
WARN  service  每日额度 2m0s 后重置，2m1s 后再试（等恢复）| 原因=候选全部冷却
WARN  service  Ultra 主用模型候选全部冷却，结束这次选号，可能稍后再试 | 最早恢复=36s
WARN  service  工具续调，越过分界线，36s 后再试（等恢复）| 原因=候选全部冷却 | 占位=1/4
```

## Ultra 主用模型额度不足

按请求的号池命中 `ULTRA_PRIMARY_MODELS`（默认 `gemini-4-argon`）的请求没有额度时立即返回 429，不在服务里一直换号重试，请求时间线写下面几种进度（普通号池的 `PRIMARY_MODELS` 与其他模型不写）：

| 进度 | 级别 | 何时写 |
| --- | --- | --- |
| `Ultra 主用模型候选全部冷却，立即返回 429` | WARN | 选号时候选全部冷却（还没有遇到额度 429）：不再等待 1 分钟内恢复的冷却，立即按全部冷却返回；`最早恢复` 为候选中最早恢复的冷却还剩多久，也是 `Retry-After`。这个模型有额度用完改用其他模型的规则、请求能改用时（见[额度用完改用其他模型](#额度用完改用其他模型)）首段为 `Ultra 主用模型候选全部冷却，结束这个模型的选号，交给 MODEL_FALLBACKS 改用其他模型`，结果看紧接着的改用日志 |
| `Ultra 主用模型候选都在等人工验证账号（需要验证账号的暂停，不会自行恢复），立即返回 503` | WARN | 选号时候选全部只被需要验证账号的暂停（整户暂停或单个模型需要验证）挡住：对外 503、不带 `Retry-After`，不写最早恢复（30 天只是兜底上限；原先写“立即返回 429 \| 最早恢复=720h0m0s”，实际返回的是 503）。能按 `MODEL_FALLBACKS` 改用时结尾同样换成 `结束这个模型的选号，交给 MODEL_FALLBACKS 改用其他模型` |
| `额度 429，换号重试（只用已启动的 Worker）` | INFO | 遇到每日类额度失败（每日限额，剩余不少于 15 分钟的冷却，或租到的账号在请求发出前被这样的长冷却拦下）后换号：`额度失败` 为本请求遇到每日类额度失败的账号数与上限（最多再换 2 次账号；同一账号另一通道的探测再遇到每日类不另计），`类型` 为冷却类型（拦在发出前时为 `发出前已冷却`），`原因` 为这次的上游错误；紧接着的这次换号只用已启动的 Worker，不现场冷启动备用账号（之后再因额度以外的原因换号时按普通规则选号） |
| `限流 429，换号重试（只用已启动的 Worker）` | INFO | 遇到限流类额度失败（分钟限额、没有额度信息的限流）后换号：`限流失败` 为本请求的限流类失败次数与上限（最多再换 5 次账号），`类型` 为 `分钟限额` 或 `限流`，`额度失败` 为每日类的账号数与上限；其余同上。租到的账号在请求发出前被短冷却拦下时两种进度都不写，照常换号 |
| `额度 429，同账号换通道重试`／`限流 429，同账号换通道重试` | INFO | 额度冷却只写在本通道、同一账号的另一通道仍可用时（例如每日额度通道判定还在观察中、判定共用后定期复核放行另一通道，或两个通道判定为独立额度）不换号，在同账号另一通道再试；字段与对应的“换号重试”相同。这次不换号，所以不带“只用已启动的 Worker”。每日类同一账号只计一次：另一通道的探测再遇到每日限额时 `额度失败` 不变，紧接着的换号进度与它是同一个 N/2；限流类照常计一次 |
| `Ultra 主用模型额度不足，立即返回 429` | WARN | 请求以额度不足结束：某一类额度失败达到它的换号上限、其余候选全部冷却、额度 429 后没有已启动的 Worker（这时分区还能扩容就在后台为一个备用账号启动 Worker，不等它），或没有其他可换的账号。之后还会按 `MODEL_FALLBACKS` 改用其他模型时（原因为上游出口限流的除外）首段为 `Ultra 主用模型额度不足，结束这个模型的选号，交给 MODEL_FALLBACKS 改用其他模型`，普通号池的 `换号上限，立即返回 429` 同样改为 `换号上限，结束这个模型的选号，交给 MODEL_FALLBACKS 改用其他模型` |

最后一行的字段：

| 字段 | 含义 |
| --- | --- |
| `原因` | `额度失败已达换号上限`（每日类）、`限流失败已达换号上限`（限流类）、`其余候选全部冷却`、`额度 429 后没有已启动的 Worker` 或 `没有其他可换的账号`（额度失败后号池里能服务该模型的账号都已试过，或剩下的暂时不可调度，例如需要重新登录；换号次数用完时也是这个原因，账号少的 Ultra 号池常见） |
| `额度失败` | 本请求遇到每日类额度失败的账号数（同一账号两个通道都失败、或发出前又被长冷却拦下只计一次；输入超过账号上限的 429 不算） |
| `限流失败` | 本请求因限流类额度失败（分钟限额、限流）的尝试次数；为 0 时不写 |
| `总耗时` | 从第一次选号到返回 429 的墙钟时间 |
| `建议重试` | 写进 `Retry-After` 的时间：其余候选全部冷却时为最早恢复；每日类达到换号上限或没有其他可换的账号时为 5 秒与本请求遇到的最早额度恢复中较早者；限流类达到换号上限时为本请求遇到的限流冷却中最早的恢复，不超过 1 分钟，不知道时 5 秒；没有已启动的 Worker 时为 5 秒；都至少 1 秒。响应头里的 `Retry-After` 另随机往后加 0 到 3 秒（建议间隔不到 5 秒不加），这里不含 |

额度失败后换号的进度，以及尝试结束时就判定额度不足的（达到换号上限、换号次数用完）写在这次尝试的账号名下；选号时判定的（全部冷却、没有已启动的 Worker、没有其他可换的账号）写在 `service` 名下。请求以 HTTP 429 结束，`request.error` 为中文说明（号池、模型、原因、额度失败次数，有限流失败时另写 `限流失败 N 次`，以及最早恢复），对外只返回固定的限流文案 `Resource has been exhausted (e.g. check quota).`，不含上游原文。

```text
WARN  service  Ultra 主用模型候选全部冷却，立即返回 429 | 最早恢复=42s
INFO  account@example.com  额度 429，换号重试（只用已启动的 Worker）| 额度失败=1/2 | 类型=每日限额 | 原因=AI Studio GenerateContent 返回 HTTP 429、协议错误码 8: …
INFO  account2@example.com  限流 429，换号重试（只用已启动的 Worker）| 限流失败=1/5 | 类型=分钟限额 | 额度失败=1/2 | 原因=AI Studio GenerateContent 返回 HTTP 429、协议错误码 8: …
INFO  account3@example.com  额度 429，同账号换通道重试 | 额度失败=1/2 | 类型=每日限额 | 原因=AI Studio GenerateContent 返回 HTTP 429、协议错误码 8: You've reached your usage limit. …
WARN  account@example.com  Ultra 主用模型额度不足，立即返回 429 | 原因=额度失败已达换号上限 | 额度失败=3 | 总耗时=6.214s | 建议重试=5s
WARN  account6@example.com  Ultra 主用模型额度不足，立即返回 429 | 原因=限流失败已达换号上限 | 额度失败=0 | 限流失败=6 | 总耗时=3.871s | 建议重试=49s
WARN  service  Ultra 主用模型额度不足，立即返回 429 | 原因=额度 429 后没有已启动的 Worker | 额度失败=1 | 总耗时=1.032s | 建议重试=5s
```

## 额度用完改用其他模型

`MODEL_FALLBACKS`（默认 `gemini-4-argon=gemini-4-carbon,gemini-4-carbon=gemini-4-argon`）在范围内（`MODEL_FALLBACK_SCOPE`，默认只对 `/ultra`）的请求以额度用完结束、还没有交出任何内容时改用规则里的目标模型（触发与不触发的条件见 README“额度用完自动改用其他模型”），请求时间线写下面几种进度，来源都是 `service`：

| 进度 | 级别 | 何时写 |
| --- | --- | --- |
| `模型 <源模型> 额度用完（<原因>），按 MODEL_FALLBACKS 改用 <目标模型>` | WARN | 每改用一次写一行。`原因` 为源模型的结束原因与最早恢复：`候选全部冷却`（含 Ultra 主用模型的立即 429）、`额度不足：<PrimaryQuotaError 的原因>`、`每日限额 429`／`分钟限额 429`（换号到最后仍是额度 429）、`租约账号发出前已冷却（<冷却类型>）`，后接 `，最早恢复 <本地时区 RFC3339>（约 <时长> 后）`（不知道恢复时间时省略）；源模型的候选全部只被需要验证账号的暂停挡住时为 `候选都在等人工验证账号，不会自行恢复`，租约账号发出前被它拦下时为 `租约账号发出前被需要验证账号的暂停拦下，不会自行恢复`，都不写最早恢复（首段仍是“额度用完”，诊断脚本按它匹配）；源模型在这个入口只因试用档记录没有账户能接（不在列的 404）时为 `号池里没有订阅含此模型的账户`，同样不写最早恢复。历史里有不是目标模型签发的思考签名时行尾另写 `\| 历史里的 N 个思考签名换成跳过校验的占位值或去掉`（函数调用的换成占位值，只有签名的部分去掉，其余部分去掉签名；N 只算真实签名，跳过校验值与 new-api 写的占位值 `context_engineering_is_the_way_to_go` 照常换掉但不计数），按目标模型的作用域还原出它签发过的签名时另写 `\| 按 <目标模型> 签发过的签名还原了 N 个函数调用的签名`。之后按目标模型的进度照常写（选号、换号、额度冷却等的模型都是目标模型）。这时前面那行选号日志不写“立即返回 429”（见上面 Ultra 主用模型额度不足一节） |
| `历史里的 <N> 个思考签名是额度用完改用其他模型时由 <模型> 签发的，发给 <模型> 前换成跳过校验的占位值或去掉` | WARN | 之前改用时目标模型交出的思考签名（只记改用期间签发的，进程内保存）出现在发给另一个模型的请求里（例如第二天源模型恢复额度后的下一轮）：发送前同样换成占位值或去掉，不把目标模型的签名发给源模型。没有发生过改用时不写 |
| `MODEL_FALLBACKS 的目标 <模型> <原因>，跳过` | WARN | 目标不能改用：`不在这个号池的模型目录里`、`号池里没有订阅含此模型的账户`（目录里有，只因试用档记录不在这个号池的模型列表里）、`与源模型 <模型> 是同一个模型`（目录别名解析后）、`已经试过`、`不支持 generateContent`、`是 Interaction（Omni）模型，请求方式不同`、`不是文本对话模型`、`不支持请求的工具（<原因>）`（按目标模型整理过的请求检查，`-online` 追加的搜索不算）、`在降级判定里（DOWNGRADE_GUARD_MODELS），改用后没有按它建立的判定` |
| `模型 <源模型> 额度用完（<原因>），但<原因>，不按 MODEL_FALLBACKS 改用` | WARN | 有规则、以额度用完结束，但请求不能改用：`请求指定了账户`、`请求带的文件属于某个账户（文件绑定）`、`请求在降级判定里（DOWNGRADE_GUARD_MODELS）…`、`源模型是 Interaction（Omni）模型`、`源模型是图片模型（Nano Banana 3）`（NB3 范围的模型不改用：Chat 请求不带图片参数时看不出它是图片请求，改用到文本模型会把画图请求变成文字回复；其他图片模型照旧）、`请求不是文本对话生成（图片、语音、转录等）`；请求照原来的错误结束 |
| `模型 <源模型> 额度用完，按 MODEL_FALLBACKS 改用其他模型也没有成功，按源模型的错误返回 \| 试过=… \| 最早恢复=…` | WARN | 所有目标都额度用完、不可用或被跳过：`试过` 依次写每个目标的结果（`<模型> 额度用完（<原因>）`、`<模型> 不可用（<错误摘要>）`、`<模型> 跳过（<原因>）`，以“；”分隔），`最早恢复` 为源模型与各目标的建议重试中最早的时刻（额度用完的目标为它的恢复时间，号池繁忙等暂时不可用的目标为它自己建议的重试时间；目标以模型过载结束时只算它在刹车中给出的恢复时刻，正常状态换号用尽仍过载与只收紧时的建议不计；需要验证账号的暂停不计），也是 `Retry-After`（另加最多 3 秒的抖动）；都不知道时为 `-`、不带 `Retry-After`（例如源模型与目标都只被需要验证账号的暂停挡住，或目标都被跳过，按源模型的 503 返回）。改用后请求超时或取消时同样写这一行，`按源模型的错误返回` 换成 `请求已结束（<原因>）`，请求按那次的错误结束（504、499） |

改用成功时，请求日志的 `model` 为实际使用的目标模型并另带 `fallback_from`（改用前的模型，管理页的请求日志与活动请求显示“改用”标记），活动请求列表的 `model` 同样改为目标模型并带 `fallback_from`；用量账本的模型记目标模型，上游尝试里多一条改用备注（账户、通道与模型为空，错误为上面那行 WARN，耗时为改用前的模型用掉的时间：从请求开始或上一次改用算起；不是上游尝试，`tools/diag_busy.sh` 不计入此前失败的上游尝试）；这类请求的每次上游尝试另带 `model`（`requests.attempts[].model`：改用前源模型的尝试在改用时补记源模型，目标模型的尝试记目标模型；没有改用的请求不带这个字段，与没有这项设置时相同），`tools/diag_busy.sh` 按尝试的模型统计上游 429。所有目标都不可用时请求日志与账本的模型记回源模型、不带 `fallback_from`，账户、通道与请求日志的采样参数恢复为源模型运行结束时的值（源模型候选全部冷却、一次也没有发出时账户与通道为空，不记成目标模型最后用过的账户与通道），`request.error` 为源模型的错误加 `（已按 MODEL_FALLBACKS 改用其他模型：<目标> 额度用完；<目标> 不可用；<目标> 跳过）`，只写目标与结果类别（原因写在上面那行时间线里），按源模型的错误分类（`tools/diag_busy.sh` 分类前去掉这一段）。保存设置后运行日志写一行 `额度用完改用其他模型的设置已更新并立即生效 | MODEL_FALLBACKS=… | MODEL_FALLBACK_SCOPE=…`（规则为空时写 `<空>`）。

```text
WARN  service  Ultra 主用模型候选全部冷却，结束这个模型的选号，交给 MODEL_FALLBACKS 改用其他模型 | 最早恢复=15h35m40s
WARN  service  模型 gemini-4-argon 额度用完（候选全部冷却，最早恢复 2026-11-11T00:00:00-08:00（约 15h35m40s 后）），按 MODEL_FALLBACKS 改用 gemini-4-carbon | 历史里的 3 个思考签名换成跳过校验的占位值或去掉 | 按 gemini-4-carbon 签发过的签名还原了 1 个函数调用的签名
WARN  service  MODEL_FALLBACKS 的目标 gemini-plain 不支持请求的工具（模型 "gemini-plain" 不支持 function declarations），跳过
WARN  service  模型 gemini-4-argon 额度用完，按 MODEL_FALLBACKS 改用其他模型也没有成功，按源模型的错误返回 | 试过=gemini-4-carbon 额度用完（候选全部冷却，最早恢复 2026-11-11T00:00:00-08:00（约 15h35m40s 后）） | 最早恢复=2026-11-11T00:00:00-08:00（约 15h35m40s 后）
INFO  service  额度用完改用其他模型的设置已更新并立即生效 | MODEL_FALLBACKS=gemini-4-argon=gemini-4-carbon,gemini-4-carbon=gemini-4-argon | MODEL_FALLBACK_SCOPE=ultra
```

## 模型过载快速失败与刹车

`OVERLOAD_RETRY`（默认 1）与 `OVERLOAD_PAUSE`（默认 15s）不全为 0 时，上游以协议错误码 14 拒绝（模型过载：`high demand`、`service unavailable`）按“分区 × 模型”判定与刹车（规则见 README“模型过载快速失败与刹车”，常量与设计取舍见 [development.md](development.md#模型过载快速失败与刹车)）。分区为这次尝试所用账号的家分区，日志写 `普通`、`Ultra`、`Pro`。两项都为 0 时不写下面任何一行，日志与原先完全相同。

运行日志只在状态变化时写（`logDurable`，控制台队列满也不丢），来源都是 `service`：

| 日志 | 级别 | 何时写 |
| --- | --- | --- |
| `模型过载，暂停新请求 \| 分区=Pro \| 模型=gemini-4-neon \| 样本=40（过载 40、成功 0，下界 0.86）\| 账号=37 \| 请求=9 \| 级别=0（暂停 15s）\| 恢复=15:03:25 \| 上游=high_demand，RetryInfo=无` | WARN | 判定成立、进入暂停（`OVERLOAD_PAUSE` 不为 0）。`样本` 为判定用的尝试数（过载加成功，按尝试开始时刻取整个 10 秒桶都开始于一分钟以前的最近 6 个桶，不够 40 个时往前补，最早到 30 分钟以前，遇到连续 5 分钟没有任何尝试开始即停：空档以前的样本不再参与）、其中的过载与成功数和 Wilson 下界；`账号`、`请求` 为最近 40 个样本里的过载来自多少个不同账号与不同请求；`上游` 为触发那次的文案（`high_demand`、`unavailable`、`other`）与上游给的重试间隔（RetryInfo，没有时为“无”）。解除后 10 分钟内再次成立时沿用上一段的级别，写成 `级别=2（暂停 1m0s，10 分钟内再次成立沿用）`（以 `到期后 10 分钟没有请求` 解除的不沿用，从第 0 级起）。撤回提前判定成功（见下面的 `模型过载试探提前判定有误`）、键已经正常时也写这一行，样本的位置写撤回的缘由，没有 `上游` 与“沿用”：`模型过载，暂停新请求 \| 分区=Pro \| 模型=gemini-4-neon \| 试探提前判定有误（上游接下后 8s 报过载） \| 级别=2（暂停 1m0s）\| 恢复=15:05:40`；这种成立行不受下面的同键限频（提前判定的解除行刚写过也立即写出），紧接着写 `模型过载试探提前判定有误` |
| `模型过载试探失败，暂停延长 \| 分区=Pro \| 模型=gemini-4-neon \| 级别=2（暂停 1m0s）\| 恢复=15:05:40 \| 本段已拒绝=23 \| 试探=2` | WARN | 暂停到期后最多同时放 3 个试探（`试探` 为本段领过的试探票数）。一个试探请求在票所属分区遇到第一个过载时，这一轮其余试探都已出结论即写这一行：级别加一（最高 3，即 `OVERLOAD_PAUSE` 的 8 倍），从这时起重新暂停；其余试探仍在途时先只记下、不再放新的试探，等它们：有成功即解除（结论行注明 `（最后一轮 N 次过载）`），都过载即在最后一个过载时写这一行。另有三种按失败翻倍的情形，末尾带 `\| 原因=…`：`有试探过载、其余试探结束而没有成功`（其余试探以额度不足、请求取消等没有证据的原因结束）、`有试探过载、其余试探到兜底上限仍没有结论`（第一张票认领后 30 秒）、`试探提前判定有误（上游接下后 8s 报过载）`（撤回提前判定成功、这时键已因窗口再次成立而在较低的级别暂停：升到解除时的级别加一，见下面的 `模型过载试探提前判定有误`；这种延长行与撤回的成立行一样不受同键限频，写在误判行之前）；只有一个试探时的普通失败没有 `原因`，与原先逐字相同。遇到过载的试探请求之后仍按 `OVERLOAD_RETRY` 再换账号（请求时间线里接着是“按收紧规则换号”）：再换的账号成功时以 `试探请求换号后成功` 解除、级别保留；翻倍后被拒的请求按新的恢复时刻给 `Retry-After`。只记下、还没翻倍时（其余试探仍在途）键仍在试探中：这个试探请求自己以 503 结束时与其间被拒的请求一样建议 5 秒后重试（时间线 `建议重试=5s`，被拒的请求为 `试探中（建议 5s 后重试）`），不是下一段暂停的恢复时刻；这期间不再放新的试探，5 秒后重试的请求要到其余试探出结论（有成功即解除，或翻倍后按新的恢复时刻）才不再被拒 |
| `模型过载暂停解除 \| 分区=Pro \| 模型=gemini-4-neon \| 原因=试探成功 \| 共暂停=4m12s \| 试探=5 次 \| 拒绝=48 个请求 \| 级别=2（10 分钟内再次成立沿用）` | INFO | 每一段暂停都以这一行结束（结论行，不受下面的限频，立即写出）。`原因`：`试探成功`（试探请求在票所属分区的第一个结果是成功；提前判定成功之后那次发送收到首个事件，或没有收到首个事件就以别的错误结束、这个请求之后在票所属分区先成功，这期间又成立的暂停同样按它解除）；`试探提前判定成功（上游已接下，5s 内没有报过载）`（试探请求的这次发送上游已接下（HTTP 200），5 秒内既没有报过载也还没有首个事件：不等慢模型吐出第一段内容即解除；这次发送随后在首个事件之前仍报过载，或没有收到首个事件就以别的错误结束、这个请求之后在票所属分区又过载时撤回，见 `模型过载试探提前判定有误`）；`试探请求换号后成功`（试探的过载已记下（其余试探仍在途时只记下、不翻倍）或已让暂停翻倍（含撤回提前判定成功重新暂停），同一请求按收紧规则再换的账号在这个分区成功：解除，级别照旧保留 10 分钟）；`进行中的请求成功`（不是试探的普通请求在这个分区收到首个事件：暂停前已在路上的请求，含响应头已写出、按原规则继续换号的流；请求号池还有正常分区时放行、租到这个分区账号的请求）；`排查请求成功`（`/trace/` 或指定账号的请求，不受刹车拦截）；`试探没有过载证据（<结束原因>）`，结束原因为 `额度不足`、`候选全部冷却`、`号池繁忙`、`请求已取消`、`请求超时`、`本请求在票所属分区以外成功`、`过载不在票所属分区` 或 `其他失败：<摘要>`，试探请求改用其他模型时另带 `，改用其他模型`，按 `MODEL_FALLBACKS` 改用过来的目标模型领到的试探按目标模型这次运行自己的结束原因写（不写成源模型的错误）；`试探超时放开（认领后 30s 没有结论）`（从这一轮第一张票认领时起算，之后领的票不延长；这一轮已有试探过载时改为按失败翻倍）；`到期后 10 分钟没有请求`（这段时间没有任何请求、不知道现在的情况：级别清掉，不写“沿用”，之后再成立从第 0 级、按首次的下界 0.82 起算）；`设置关闭`（`OVERLOAD_PAUSE` 改为 0，级别清零，不写“沿用”）。其余原因级别大于 0 时附“10 分钟内再次成立沿用”。最后一轮（上次进入或重新暂停以后）有试探过载、仍以别的结论解除时，`试探` 写成 `试探=3 次（最后一轮 1 次过载）`：括号里只数最后一轮只记下、没有翻倍的过载，之前各轮让暂停翻倍的过载不算在内，`试探=` 则是整段领过的试探票数（跨重新暂停累计），两者不是同一个范围 |
| `模型过载试探提前判定有误 \| 分区=Pro \| 模型=gemini-4-neon \| 接下后=8s \| 处理=重新暂停（级别 2） \| 请求=<请求 ID>` | WARN | 提前判定成功（上面的 `原因=试探提前判定成功…`）的那次发送随后在首个事件之前以计入判定的过载结束（`接下后` 为上游接下到过载的时长）；或那次发送没有收到首个事件就以别的错误结束（429、5xx、断流、首事件超时等不计入判定的失败：判定没有被证实），这个请求之后在票所属分区的第一个过载（`接下后` 为那次发送上游接下（HTTP 200）到这次过载的时长，这次过载可能已在换到的别的账号上，中间含那次失败与换号：与账本 `header_ms` 的间隔不可比；运行日志的这一行与直接撤回的写法相同，只有请求时间线的 `提前判定成功的试探没有收到首个事件就结束，本请求随后又过载…` 分得出是这一种）：撤回，在计入这次过载之前。首个事件就是按上游已响应处理的错误（抗截断救不回、带已写输出的续写状态、工具约束违约）时按确认处理，不撤回。`处理`：`重新暂停（级别 N）`（键已正常，按解除时的级别加一进入新的一段：先写一行样本位置为撤回缘由的 `模型过载，暂停新请求`，再写这一行）；`暂停升到级别 N`（键已因窗口再次成立、在较低的级别暂停，升上去：先写一行带 `原因=试探提前判定有误…` 的 `模型过载试探失败，暂停延长`，再写这一行）；`不处理（已在级别 N 或以上）`；`不处理（之后已有请求成功）`（提前判定之后这个键已有真实的成功，含较早的提前判定那次发送收到首个事件；或同一键有更新的提前判定；含撤回在闸门里核对之前刚记下的成功：成功先记在守卫里，撤回在闸门的锁内再核对一次）；`不处理（已过兜底时刻）`（过了那一轮第一张票认领后 30 秒：原规则这时已按超时放开，这次过载只计入比例；这一轮已有别的试探过载时原规则在兜底时刻按失败翻倍，现在已提前解除、不翻倍，见 docs/development.md 的“刹车”）；`不处理（刹车设置改过）`（提前判定之后 `OVERLOAD_PAUSE` 改为 0 过，之后又改回来也算：那一段的级别已随设置关闭清掉，不按旧的级别加一；闸门锁内的那次核对也会给出这一项：设置在两次核对之间保存了两次，改为 0 又改回）；`不处理（设置关闭）`（`OVERLOAD_PAUSE` 恰在这时改为 0）。两项都为 0 时不写。这一行与它之前撤回引起的成立或延长行都不受同键限频（每一轮最多一行），先后与上面所写相同。提前判定时记的那个成功样本从不收回：撤回时如此，那次发送没有收到首个事件就结束时也如此，不论这个请求之后撤回、先成功还是就此结束（已知的小偏差：窗口里比原规则多一个成功）。撤回暂停了时这个请求再换的账号成功以 `试探请求换号后成功` 解除。按它统计提前判定的误判率：`grep -c "模型过载试探提前判定有误"` 与 `grep -c "原因=试探提前判定成功"` 之比（账本 `header_ms` 的间隔分布不是误判率，见下文） |
| `模型过载比例高，收紧换号 \| 分区=Pro \| 模型=gemini-4-neon \| 样本=40（过载 39、成功 1，下界 0.83）\| 账号=12 \| 请求=8 \| 过载后最多再换 1 个账号` | WARN | 只收紧（`OVERLOAD_PAUSE=0`、`OVERLOAD_RETRY>0`）时判定成立：不拒绝请求，遇到过载的请求最多再换 `OVERLOAD_RETRY` 个账号 |
| `模型过载收紧解除 \| 分区=Pro \| 模型=gemini-4-neon \| 共收紧=3m10s` | INFO | 比例回落或样本不够（连续 5 分钟没有尝试开始时，之前的样本不再参与）、退出收紧；10 分钟没有过载或成功的尝试（客户端因持续失败停止调用等）时同样退出，另带 `\| 原因=10 分钟没有过载或成功的尝试`（只收紧没有暂停到期这样的时刻，不这样就会一直停在收紧中；共收紧算到闲置满 10 分钟的那一刻，之后再进入按首次的下界 0.82，不按退出后 10 分钟内的 0.75）；设置变化引起时另带 `\| 原因=设置关闭` 或 `\| 原因=改为刹车（OVERLOAD_PAUSE>0）` |
| `模型过载快速失败设置已更新并立即生效 \| OVERLOAD_RETRY=1 \| OVERLOAD_PAUSE=15s（最长 2m0s）` | INFO | 管理页保存、两项有变化时写一行（`OVERLOAD_PAUSE=0s` 时没有“最长”）；`OVERLOAD_PAUSE` 改为 0 时另带 `\| 解除 3 个暂停`（各个暂停的 `原因=设置关闭` 解除结论行在应用设置时先写，这一行在它们之后），两项都为 0 时另带 `\| 已关闭（与旧版相同）`。只保存其他设置不写 |

**限频与补写**：同一键（分区与模型）的成立、延长、收紧与收紧解除两行至少隔 10 秒。期间的变化不立即写，只记下最后的状态与次数，到 10 秒时补写最后状态那一行，末尾加 `| 10 秒内合并 N 次变化（成立 a、延长 b、解除 c）`（这里的解除只有收紧解除），日志不会停在旧状态。刹车每一段暂停的解除结论行不受限频、立即写出：高流量时一段刚解除、几秒后又成立又解除，每一段仍各有一行结论（原因、共暂停、试探数、拒绝数）；那一段积压着、还没补写的成立或延长行先补写在它前面（附合并说明），之后不再补写。撤回提前判定成功引起的成立或延长行（样本位置或 `原因=` 为 `试探提前判定有误（…）`）同样不受限频、立即写出：提前判定的解除结论行通常几秒前刚写过，按限频它会推迟到 `模型过载试探提前判定有误` 之后、还带合并说明，现在总是先写它、紧接着写误判行（见下面的例子）。

请求时间线（请求进度，不进运行日志）另有这些行：

| 进度 | 级别 | 何时写 |
| --- | --- | --- |
| `模型过载刹车中，未发往上游，返回 503 \| 分区=Pro \| 恢复=15:03:25（剩 12s）\| 级别=1` | WARN | 请求号池能用到的分区对这个模型都在刹车中，入口拒绝（不排队、不选号）；试探进行中写 `试探中（建议 5s 后重试）`。分区为最早可以恢复的分区 |
| `目标模型过载刹车中，未发往上游，记为不可用 \| 分区=Ultra \| 恢复=15:03:25（剩 12s）\| 级别=0` | WARN | 源模型额度用完、按 `MODEL_FALLBACKS` 改用的目标模型在入口被刹车挡下：记为目标“不可用”（建议重试时刻参与 `Retry-After`），之后试下一个目标或按源模型的错误结束，不是 503；不计入最近一小时的刹车拒绝（与账本 `overload_paused` 同口径），计入那一段暂停的拒绝数 |
| `本请求作为模型过载试探发送 \| 分区=Pro \| 级别=1` | INFO | 暂停到期后的请求领到试探票（同时最多 3 个，这一轮有试探过载后不再发；不借补充池；流式请求从这里起扣住响应头） |
| `模型过载试探提前判定成功（上游已接下，5s 内没有报过载），刹车解除 \| 分区=Pro` | INFO | 试探请求的这次发送上游已接下（HTTP 200），5 秒内既没有报过载也还没有首个事件：按试探成功解除（运行日志的结论行在这一行之前写出）。来源为 `service`（下一行与再下一行同样），不是账号。只在票还有效、租约在票所属分区、这次尝试确实在同步部分发出时计时（long- 续写运行与救援换号的占位不计） |
| `提前判定成功的试探随后过载（上游接下后 8s）\| 处理=重新暂停（级别 2）` | WARN | 提前判定之后这次发送在首个事件之前以计入判定的过载结束：撤回（`处理` 同运行日志 `模型过载试探提前判定有误`，那一行先写），之后这个请求照收紧规则换号 |
| `提前判定成功的试探没有收到首个事件就结束，本请求随后又过载（上游接下后 12s）\| 处理=重新暂停（级别 2）` | WARN | 提前判定成功的那次发送没有收到首个事件就以别的错误结束（429、5xx、断流、首事件超时等不计入判定的失败，判定没有被证实），这个请求之后在票所属分区的第一个过载：按撤回处理（在计入这次过载之前；`接下后` 为那次发送上游接下到这次过载的时长，这次过载可能已在换到的别的账号上，与账本 `header_ms` 的间隔不可比；`处理` 同上；运行日志的误判行与直接撤回的相同，只有这一行标出是之后的过载）。之后在票所属分区先成功的，按 `试探成功` 处理、不撤回（键这时在刹车中即以它解除）；请求就此结束的，提前判定照旧成立（一轮有多张票时，这一轮别的票的过载也不再让暂停翻倍，见 docs/development.md 的“刹车”） |
| `模型过载，按收紧规则换号 \| 本请求过载=1 \| 还能再换=0 个` | WARN | 试探或收紧中的请求遇到过载，按 `OVERLOAD_RETRY` 继续换号 |
| `模型过载，不再换号，返回 503 \| 原因=刹车中遇过载即停 \| 建议重试=15s` | WARN | 过载快速失败：`原因` 为 `刹车中遇过载即停`（刹车中、响应头还没写出的进行中请求）、`已再换 1 个账号`（试探或收紧中已再换够 `OVERLOAD_RETRY` 个）或 `距写出响应头只剩 8s、不够再试一次`（流式请求的 50 秒扣住上限） |
| `模型过载刹车中，响应头已写出，按原规则换号` | INFO | 刹车中遇到过载，但响应头已经写出（已是 200 流）：不截停、按原有规则继续换号（每个请求只写一行） |
| `换号用尽仍过载，返回 503 \| 本请求过载=5 \| 试过=5 个账号 \| 建议重试=5s` | WARN | 按原有规则换号用尽，最后仍是过载（不写“快速失败”）。刹车中以它结束（响应头已写出、按原规则继续换号的流，或 `OVERLOAD_RETRY=0` 时的进行中请求与试探）、重试也会被拒时，建议重试为刹车的恢复时刻，不是 5s；`/trace/` 与指定账号的请求重试不受刹车拦截，照旧 5s |
| `目标模型过载快速失败，记为不可用 \| 原因=已再换 1 个账号` | WARN | 源模型额度用完、按 `MODEL_FALLBACKS` 改用的目标模型过载快速失败（原因同上一行）：记为目标“不可用”，之后试下一个目标或按源模型的错误结束，不是 503；不计入最近一小时的快速失败。只有刹车给出的建议重试（刹车中遇过载即停、试探失败后的暂停）参与 `Retry-After`，只收紧时的 15s 不参与 |
| `目标模型换号用尽仍过载，记为不可用 \| 本请求过载=5 \| 试过=5 个账号` | WARN | 同上，改用的目标模型按原有规则换号用尽、最后仍是过载：不计入最近一小时的换号用尽仍过载；正常状态的 5s 不参与 `Retry-After`（与关闭这项功能时相同），刹车中以它结束时暂停的恢复时刻参与 |
| `非流式请求：上游在输出中途报模型过载（协议错误码 14，high_demand），扣住的输出还没交给客户端，整段丢弃，按客户端还没收到内容处理 \| 事件=12 \| 正文=830 字节 \| 思考=2400 字节 \| 本次耗时=41.2s` | INFO | 过载功能开启时经 Playground 发送的普通非流式请求（不是 long-/full-、不按官网分段），这次发送先交出了内容、再以模型过载结束：扣住的内容客户端还没收到，整段丢弃，随后与过载发生在首个事件之前一样——允许时写 `客户端还没收到内容，同账号重新生成 \| …`，收紧、刹车与试探时写下一行（`客户端还没收到内容，流尾为模型过载…`）再换号，仍过载时按快速失败或换号用尽仍过载结束；访问日志的首事件耗时、`delivered` 与中断记录都按丢弃之后的那次发送记。扣住不推迟判定：每次发送扣住第一个事件时生成服务先交给 app 层一个内部提示（`EventReplyHeld`，不转发），app 层在这一刻按收到首个上游事件记过载判定与额度试探的成功（刹车中即解除、试探出结论），丢弃时那次过载另记（只计入比例，不计入过载耗时的估计；总在这次发送的成功之后），所以 `模型过载暂停解除 \| … \| 原因=试探成功` 等行在上游返回第一个事件时就写，不等写完。只记事件个数与字节数，不含内容；变体为 `high_demand`、`unavailable` 或 `other` |
| `客户端还没收到内容，流尾为模型过载（协议错误码 14），过载收紧中不在同账号重发，交给换号规则 \| …` | WARN | 收紧、刹车或试探时流尾过载不在同账号重新生成（正常状态与响应头已写出时照旧重发，见上文“同账号重新生成”） |

请求日志与用量账本的 `request.error` 按三种情形开头，后接 `号池=/pro | 模型=… | 分区=…`：刹车拒绝为 `模型过载刹车中，未发往上游 | … | 分区=Pro（恢复 15:03:25，级别 1）| 本段已拒绝=37`（状态 `overload_paused`，没有尝试记录、账号与通道为空、排队约 0，不含“协议错误码 14”）；过载快速失败为 `模型过载快速失败 | … | 原因=… | 本请求过载 2 次、试过 2 个账号 | 建议重试=15s：<上游原文>`；换号用尽为 `换号用尽仍过载 | … | 本请求过载 5 次、试过 5 个账号 | 建议重试=5s：<上游原文>`（刹车中结束时建议重试为暂停的剩余，还在试探中时为 5 秒）。后两种状态为 `failed`，保留上游的“协议错误码 14”原文，按它统计的脚本照样认得；每次尝试照旧逐条记在 `attempts` 里。只有上游接下这次尝试的第一次发送（HTTP 200 与正确的内容类型，`Generate` 同步返回）之后、首个事件之前失败的尝试另带 `header_ms`（从尝试开始到接下的毫秒数，至少 1；`attempts` 按 JSON 存，不需要迁移）：流尾的过载、首事件超时、首事件前断流等；响应头就是错误（例如响应头 503）、没有发出、long- 续写运行与救援换号的占位（由续写循环发送）不带；上游这次已有输出的失败同样不带：非流式交出前扣住过的发送（生成服务已收到首个上游事件，见 `EventReplyHeld`）以失败结束时是输出中途的失败（例如中途过载、整段丢弃）；按上游已响应处理的错误（full- 抗截断救不回、带已写输出的续写状态、工具约束违约）作为首个事件到达时，上游这次已正常返回过回复，错误文字里即使带着 `协议错误码 14` 也不是首个事件之前的失败。这两类排除是后来补上的：较早的版本写下的记录在这些尝试上可能仍带 `header_ms`。`duration_ms` 减 `header_ms` 约为接下到失败的间隔（含同账号重发），带 `header_ms` 的码 14 尝试即 HTTP 200 之后、首个事件之前才报的过载（较早版本的记录除外，见上）：按它核对试探提前判定的 5 秒够不够。其中间隔超过 5 秒的比例是 5 秒的等待没有等到的那部分（这些过载在提前判定之后才来，落在试探上就会撤回），不是误判率：分母只有接下之后以过载结束的尝试，不含接下之后慢慢成功的尝试（提前判定对了的多半是这些）。误判率按运行日志算：`模型过载试探提前判定有误` 与 `原因=试探提前判定成功` 的行数之比（见上表）。对外都是 503 `The model is overloaded. Please try again later.`，附 `Retry-After` 与 `X-AIStudio2API-Reason`（`model_overload_pause` 或 `model_overloaded`）。`bash tools/diag_busy.sh` 把这几类 503 分开统计；上游原样（没有包装）的码 14 503 按首事件前后分开：首事件之后（`first_event_ms` 大于 0 或 `delivered=1`）才报过载的是输出中途过载，功能开启时同样原样结束（交出首个事件时过载判定已记成功，之后的错误不换号、不计入判定；流式的客户端已收到 200 与部分内容，非流式的只收到 503），首事件之前就原样的才是功能关闭、旧版或转写等不经过载规则的请求；功能开启的新版本里非流式请求首事件后的过载会丢弃已有输出、重发或换号，仍过载时记为快速失败或换号用尽仍过载，非流式仍落在首事件后这一类的是 long-/full-、Build 通道、按官网分段（有官网续写能力的模型 max_tokens 超过 32768）与 Interaction 等不重发的请求。`bash tools/diag_overload.sh` 用账本回放这套规则（首事件后失败的请求与现网一样按首个事件记判定的成功，成功率按失败计）。

```text
WARN  service  模型过载，暂停新请求 | 分区=Pro | 模型=gemini-4-neon | 样本=40（过载 40、成功 0，下界 0.86）| 账号=37 | 请求=9 | 级别=0（暂停 15s）| 恢复=15:03:25 | 上游=high_demand，RetryInfo=无
WARN  service  模型过载刹车中，未发往上游，返回 503 | 分区=Pro | 恢复=15:03:25（剩 12s）| 级别=0
INFO  service  本请求作为模型过载试探发送 | 分区=Pro | 级别=0
WARN  service  模型过载试探失败，暂停延长 | 分区=Pro | 模型=gemini-4-neon | 级别=1（暂停 30s）| 恢复=15:04:05 | 本段已拒绝=23 | 试探=1
WARN  account@example.com  模型过载，按收紧规则换号 | 本请求过载=1 | 还能再换=0 个
WARN  account@example.com  模型过载，不再换号，返回 503 | 原因=已再换 1 个账号 | 建议重试=21s
INFO  service  本请求作为模型过载试探发送 | 分区=Pro | 级别=1
INFO  service  模型过载暂停解除 | 分区=Pro | 模型=gemini-4-neon | 原因=试探成功 | 共暂停=1m0s | 试探=2 次 | 拒绝=41 个请求 | 级别=1（10 分钟内再次成立沿用）
```

暂停到期后同时放 3 个试探：一个很快过载（只记下，不翻倍），另一个上游接下后 5 秒内没有报过载，提前判定成功解除：

```text
INFO  service  本请求作为模型过载试探发送 | 分区=Pro | 级别=1
INFO  service  本请求作为模型过载试探发送 | 分区=Pro | 级别=1
INFO  service  本请求作为模型过载试探发送 | 分区=Pro | 级别=1
WARN  account@example.com  模型过载，按收紧规则换号 | 本请求过载=1 | 还能再换=0 个
INFO  service  模型过载暂停解除 | 分区=Pro | 模型=gemini-4-neon | 原因=试探提前判定成功（上游已接下，5s 内没有报过载） | 共暂停=36s | 试探=3 次（最后一轮 1 次过载） | 拒绝=17 个请求 | 级别=1（10 分钟内再次成立沿用）
INFO  service  模型过载试探提前判定成功（上游已接下，5s 内没有报过载），刹车解除 | 分区=Pro
```

提前判定成功之后，这次发送在首个事件之前仍报过载：撤回，按解除时的级别加一重新暂停（先写新一段的成立行，再写误判行：撤回的成立行不受同键限频，解除行 3 秒前刚写过也立即写出），同一请求再换的账号成功时以 `试探请求换号后成功` 解除（第 1 级、`OVERLOAD_PAUSE=15s`：暂停 30 秒到期后领票、上游接下再等 5 秒，提前判定时共暂停至少 35 秒）：

```text
INFO  service  模型过载暂停解除 | 分区=Pro | 模型=gemini-4-neon | 原因=试探提前判定成功（上游已接下，5s 内没有报过载） | 共暂停=37s | 试探=1 次 | 拒绝=9 个请求 | 级别=1（10 分钟内再次成立沿用）
INFO  service  模型过载试探提前判定成功（上游已接下，5s 内没有报过载），刹车解除 | 分区=Pro
WARN  service  模型过载，暂停新请求 | 分区=Pro | 模型=gemini-4-neon | 试探提前判定有误（上游接下后 8s 报过载） | 级别=2（暂停 1m0s）| 恢复=15:05:40
WARN  service  模型过载试探提前判定有误 | 分区=Pro | 模型=gemini-4-neon | 接下后=8s | 处理=重新暂停（级别 2） | 请求=chatcmpl_example
WARN  service  提前判定成功的试探随后过载（上游接下后 8s）| 处理=重新暂停（级别 2）
WARN  account@example.com  模型过载，按收紧规则换号 | 本请求过载=1 | 还能再换=0 个
INFO  service  模型过载暂停解除 | 分区=Pro | 模型=gemini-4-neon | 原因=试探请求换号后成功 | 共暂停=12s | 试探=0 次 | 拒绝=4 个请求 | 级别=2（10 分钟内再次成立沿用）
```

提前判定成功的那次发送没有收到首个事件就以别的错误结束（例如流尾 429），这个请求换号后在票所属分区又过载：按撤回处理（中间 429 换号的几行略）。换号后先成功的则不撤回，键这时在刹车中（例如窗口又成立了）即以 `试探成功` 解除：

```text
INFO  service  模型过载暂停解除 | 分区=Pro | 模型=gemini-4-neon | 原因=试探提前判定成功（上游已接下，5s 内没有报过载） | 共暂停=36s | 试探=1 次 | 拒绝=6 个请求 | 级别=1（10 分钟内再次成立沿用）
INFO  service  模型过载试探提前判定成功（上游已接下，5s 内没有报过载），刹车解除 | 分区=Pro
WARN  service  模型过载，暂停新请求 | 分区=Pro | 模型=gemini-4-neon | 试探提前判定有误（上游接下后 12s 报过载） | 级别=2（暂停 1m0s）| 恢复=15:05:44
WARN  service  模型过载试探提前判定有误 | 分区=Pro | 模型=gemini-4-neon | 接下后=12s | 处理=重新暂停（级别 2） | 请求=chatcmpl_example
WARN  service  提前判定成功的试探没有收到首个事件就结束，本请求随后又过载（上游接下后 12s）| 处理=重新暂停（级别 2）
WARN  account2@example.com  模型过载，按收紧规则换号 | 本请求过载=1 | 还能再换=0 个
```

试探翻倍之后、同一请求再换的账号成功时，结论行写 `试探请求换号后成功`（级别保留）：

```text
WARN  service  模型过载试探失败，暂停延长 | 分区=Pro | 模型=gemini-4-neon | 级别=1（暂停 30s）| 恢复=15:04:05 | 本段已拒绝=23 | 试探=1
WARN  account@example.com  模型过载，按收紧规则换号 | 本请求过载=1 | 还能再换=0 个
INFO  service  模型过载暂停解除 | 分区=Pro | 模型=gemini-4-neon | 原因=试探请求换号后成功 | 共暂停=31s | 试探=1 次 | 拒绝=23 个请求 | 级别=1（10 分钟内再次成立沿用）
```

管理页把 `OVERLOAD_PAUSE` 改为 0 时，先写各个暂停的结论行，再写设置行：

```text
INFO  service  模型过载暂停解除 | 分区=Pro | 模型=gemini-4-neon | 原因=设置关闭 | 共暂停=20s | 试探=0 次 | 拒绝=6 个请求 | 级别=0
INFO  service  模型过载快速失败设置已更新并立即生效 | OVERLOAD_RETRY=1 | OVERLOAD_PAUSE=0s | 解除 1 个暂停
```

## 429 治理

这一组日志对应“无缘无故 429”的五项治理：普通号池的换号上限、出口限流判定与每出口限速、模型目录写盘缓存、不可调度驻留 Worker 的释放，以及“需要登录”的误判收紧与自动恢复。标“持久”的行走独立的控制台队列（`logDurable`），普通日志把控制台队列挤满时也不丢；`bash tools/diag_busy.sh` 按这些行的首段与 `键=值` 统计，首段文字与键名不要改。

### 普通号池的换号上限

不固定账号、文件绑定的生成请求（普通号池的主用与非主用模型，以及 `/ultra` 上的非主用模型）遇到额度类 429 时按类计数：每日类（每日限额、usage limit、剩余不少于 15 分钟的冷却）最多再换 4 个账号，限流类（裸 `Quota exceeded`、分钟限额）最多再换 2 次，限流类失败后紧接着的选号只用已启动的 Worker；出口正常时第 2 次限流类换号前等 0.3–0.8 秒错开并发重试。每个请求最多在 8 个不同账号上尝试；因登录失效（上游 401）换号最多 2 次，与额度换号分开计。Ultra 主用模型的规则与文案不变（见上一节）。请求进度：

| 进度 | 级别 | 何时写 |
| --- | --- | --- |
| `额度 429，换号重试 \| 额度失败=<n>/4 \| 类型=<冷却类型> \| 原因=…` | INFO | 每日类额度失败后换号 |
| `限流 429，换号重试（只用已启动的 Worker）\| 限流失败=<n>/2 \| 类型=限流 \| 额度失败=<n>/4 \| 原因=…` | INFO | 限流类额度失败后换号（出口正常） |
| `限流 429，经出口限速换号重试 \| 限流失败=<n>/2 \| 出口=<标签> \| 限速=<L>/分钟 \| 原因=…` | INFO | 所在出口正在限流且限速生效：这次换号经出口令牌桶排队，不再抖动 |
| `限流 429，同账号换通道重试 \| 限流失败=<n>/2 \| …` | INFO | 冷却只写在本通道、同账号另一通道可用（出口限流时不再这样探测） |
| `换号上限，立即返回 429 \| 原因=<原因> \| 额度失败=<n> \| 限流失败=<m> \| 尝试账号=<k> \| 总耗时=<d> \| 建议重试=<d>` | WARN | 普通号池以额度不足结束：某类失败达到上限、额度失败后没有已启动的 Worker、其余候选全部冷却或没有其他账号 |
| `上游出口限流，换号已达上限，立即返回 429 \| 出口=<标签> \| 限速=<L>/分钟 \| 限流失败=<m> \| 尝试账号=<k> \| 总耗时=<d> \| 建议重试=<d>` | WARN | 限流类达到上限时所在出口正在限流（限速已停止时写 `限速=已停止`） |
| `已尝试 <n> 个账号，不再换号 \| 原因=…` | WARN | 达到每请求 8 个账号的硬上限（本请求第一次用到、只在 Build 上被官网停用的账号不计入）。这次是额度失败，或本请求有过额度失败、这次在 Build 上被官网停用时，按额度不足结束（429，带 `Retry-After`；普通号池写上文 `换号上限，…` 一行，`原因=换号次数已达上限`），不按 Build 不可用的 503 结束 |
| `登录失效换号已达上限，不再换号 \| 登录失效=<n>/3 \| 原因=…` | WARN | 一个请求第 3 次遇到登录失效（一批账号同时 401 时不把号池逐个试一遍），按原错误结束（对外 503） |

普通号池的额度不足 `request.error` 以 `额度不足：<号池的>模型 <ID> 换号重试已达上限，立即返回（…）` 或 `上游限流：<号池的>模型 <ID> 所在出口 <标签> 正在限流，立即返回（…）` 开头，不含“主用模型”字样；对外仍是 429 与固定的限流文案，`Retry-After` 为 `建议重试`（限流类上限、没有已启动的 Worker、硬上限为 5 秒，出口限流时按出口的排队长度估计，限定在 5 到 60 秒）。CountTokens、Live、转写、Veo 这些不固定账户的数据请求最多试 4 个账户。

### 出口限流

按出口（账号代理规范化后的值，空为直连）判定：2 分钟内裸 429 不少于 10 次、来自不少于 5 个账号，并且“比例 ≥ 0.5 且冷号首发被拒 ≥ 3”或“比例 ≥ 0.8 且 ≥ 20 个账号”时判定成立。冷号首发：本进程本额度日内这个账号此前没有任何结果、第一次就被裸 429；已标为坏号（见[坏号与冷启动节奏](#坏号与冷启动节奏)）的账号不计。判定成立期间裸 429 只冷却 10 秒、不升档，冷启动只做低于常驻数的补位与补覆盖，按需替换与扩容暂停，目录同步与登录复核暂停，账户池按出口限速发送（主用模型优先，非主用保底 25%）。以下全部是持久行：

| 日志 | 级别 | 含义 |
| --- | --- | --- |
| `出口限流判定成立 \| 出口=<标签> \| 窗口=2m \| 账号=<D> \| 裸限流=<B> \| 尝试=<T> \| 比例=<R%> \| 冷号首发被拒=<F> \| 条件=冷号首发\|高比例 \| 初始限速=<L>/分钟 \| 下限=<f>/分钟` | WARN | 判定成立，普通通道按最近 60 秒成功 ×1.25 启用令牌桶 |
| `出口限速调整 \| 出口=<标签> \| 通道=普通\|Ultra \| 限速=<A>→<B>/分钟 \| 原因=降速\|降速回退\|快速提速\|提速\|启用 \| 30秒裸限流=<n> \| 30秒成功=<s> \| 30秒发送=<k> \| 排队30秒=<q>` | INFO/WARN | AIMD：30 秒内裸 429 ≥3 且比例 ≥0.2 时 ×0.7；降速满 60 秒成功数少了 20% 以上就回到原值并锁定 10 分钟；没有裸 429 时每 15 秒 ×1.5 |
| `出口限速无效，停止限速 \| 出口=<标签> \| 通道=… \| 进入时比例=<a%> \| 限速后比例=<b%> \| 成功1分钟=<s> \| 限流类换号放宽到 4 次` | WARN | 限速 3 分钟、一直在起作用，比例却没改善 0.2：拒绝与发送速率无关，停止限速，其余保护保留 |
| `出口几乎完全被拒 \| 出口=<标签> \| 限速=<L>/分钟（下限） \| 10分钟比例=<r%> \| 10分钟成功=<s> \| 判定保持，不交回逐级冷却` | WARN | 停在下限 10 分钟仍 ≥90% 被拒，只告警（同出口 10 分钟一条） |
| `出口限流：撤回逐级冷却 \| 出口=<标签> \| 账号=<n> \| 失败=<m> \| 耗时=<d>` | INFO | 判定成立时撤回第 2 档以上的逐级冷却（一次性） |
| `出口限流：账号按账号级失败冷却 \| 出口=<标签> \| 新增=<n> \| 合计=<m> \| 门槛=<k>次 \| 兜底=<b>` | WARN | 判定期间连续被拒、与出口按比例拒绝区分得开的账号写 30 分钟账号冷却（同出口每分钟汇总一条） |
| `出口限流暂停冷启动 \| 出口=<标签> \| 通道=… \| 路径=替换\|超出常驻\|补覆盖配额已满\|补位并发已满 \| 10分钟内跳过=<n>` | INFO | 冷启动闸门拦下的路径（同出口同路径 10 分钟一条） |
| `出口每分钟请求已满 \| 出口=<标签> \| 通道=… \| 限速=<L>/分钟 \| 令牌释放前新请求按“出口限速”排队` | INFO | 令牌桶满（同出口 10 分钟一条） |
| `出口限流解除 \| 出口=<标签> \| 持续=<d> \| 最终限速=<L>/分钟 \| 期间成功=<s> \| 期间裸限流=<b> \| 复试账号=<t> \| 恢复账号=<r> \| 降级账号=<x>` | INFO | 持续 ≥3 分钟、2 分钟比例 <5%、限速连续 2 分钟不起作用时解除 |
| `出口限流判定撤销 \| 出口=<标签> \| 原因=复试账号零成功\|管理操作 \| 持续=<d> \| 30分钟内不再判定` | WARN | 安全阀 A 或管理页“撤销判定”：交回逐级冷却，30 分钟内不再判定 |
| `出口限流判定恢复 \| 出口=<标签> \| 原因=管理操作\|撤销到期` | INFO | 管理页“恢复判定”或撤销到期 |

判定期间的额度冷却日志在 `账号冷却 | 类型=限流 | …` 后追加 ` | 出口限流不升档 | 出口=<标签>`，按账号降级的追加 ` | 出口限流按账号冷却 | 连续=<N> | 出口=<标签>`。只因出口令牌桶已满而排队超限的 `request.error` 以 `出口限速：模型 <ID> 所在出口每分钟请求已满，请稍后重试（…）` 开头，对外 429。`WAA Worker 就绪` 末尾带 ` | 来源=预热|替补|扩容|按需|补覆盖|重开`（其后为 ` | 起因=空槽位|替换|原槽位`，见 [Worker 生命周期](#worker-生命周期)），`按需扩容`、`按需替换` 无条件写并带 ` | 超出常驻=是|否`。转写、Live、Veo 不经生成的选号：判定成立期间还有热 Worker 时，它们的候选去掉受限出口上的备用账户，只在热 Worker 与未受限出口的备用账户里选；选中的账号要冷启动、被冷启动闸门暂停时按号池繁忙 429 返回（最后等待原因 `出口限流中，冷启动按配额进行`，`Retry-After` 5 秒），指定账户的生成请求同样。

### 额度试探（冷启动学习期）

`QUOTA_PROBE_LIMIT`（默认 1，0 关闭；规则见 README 的“额度试探（冷启动学习期）”）。按“请求号池 × 模型”：号池写 `默认`、`/pro`、`/ultra`。请求时间线见下表（管理页请求详情与 `/trace/` 记录里同样有）；另在运行日志写状态行（下一表），`/api/status` 的 `quota_probe` 与管理页侧栏列出学习中、暂停中的键。

| 日志 | 级别 | 含义 |
| --- | --- | --- |
| `额度试探：冷启动账号作为试探 \| 模型=<M> \| 号池=<P> \| 在途=<i>/<limit> \| 连续失败=<n>` | INFO | 学习期里这个请求领到名额、冷启动的账号这次尝试作为试探 |
| `额度试探：暂停到期，冷启动账号作为试探 \| 模型=<M> \| 号池=<P> \| 级别=<L>` | INFO | 暂停到期后这个请求领到试探票 |
| `额度试探：后台扩容账号作为试探 \| 账号=<账号> \| 模型=<M> \| 号池=<P> \| 在途=<i>/<limit>` | INFO | 这个请求发起的后台扩容领到名额（扩容的账号第一次被这个模型、号池用上时作为试探） |
| `额度试探：暂停到期，后台扩容账号作为试探 \| 账号=<账号> \| 模型=<M> \| 号池=<P> \| 级别=<L>` | INFO | 后台扩容领到暂停到期后的试探票 |
| `额度试探：后台扩容的账号第一次使用，作为试探 \| 模型=<M> \| 号池=<P>` | INFO | 取得的租约是后台扩容占着名额的账号（另一个请求发起的扩容同样算） |
| `额度试探进行中，不为该模型后台扩容，等已有 Worker 空出 \| 模型=<M> \| 号池=<P>` | INFO | Worker 都在忙、名额被占着：不发起后台扩容，照常等忙碌的 Worker（每次选号一行） |
| `额度试探暂停中，不为该模型后台扩容，等已有 Worker 空出 \| 模型=<M> \| 号池=<P>` | INFO | 同上，暂停中 |
| `额度试探成功，退出学习期 \| 模型=<M> \| 号池=<P>` | INFO | 试探收到首个上游事件：退出学习期、解除暂停，唤醒等结果的请求 |
| `额度试探失败（每日额度用完）\| 连续失败=<n> \| 模型=<M> \| 号池=<P>[ \| 暂停=<d> \| 恢复=<HH:MM:SS>]` | WARN | 冷启动的账号这次尝试每日额度用完；这次进入或延长了暂停时带暂停时长与恢复时刻 |
| `额度试探没有额度证据，放开名额 \| 原因=<原因>` | INFO | 这个请求的名额或试探票没有额度证据就结束（`限流类 429，没有每日额度证据`、`模型过载（协议错误码 14），没有额度证据`、`冷启动失败`、`请求已取消`、`请求超时`、`选号没有冷启动`、`借用补充池`、`其他失败：…` 等）：不改连续失败；试探票交还时解除暂停、回到学习期 |
| `额度试探暂停中，不为该模型冷启动，立即返回 429 \| 模型=<M> \| 号池=<P> \| 恢复=<HH:MM:SS> \| 级别=<L> \| 额度失败=<a> \| 尝试账号=<k> \| 总耗时=<d> \| 建议重试=<秒>` | WARN | 暂停中、这次选号需要冷启动：没有发往上游，按 429 结束（之后还会交给 `MODEL_FALLBACKS` 时 `立即返回 429` 换成“结束这个模型的选号，交给 MODEL_FALLBACKS 改用其他模型”）；`建议重试` 为剩余暂停时间，号池里有更早结束冷却的候选时取那个时刻 |
| `排队等待 \| 原因=等待额度试探结果 \| …` | INFO/WARN | 名额被占着，需要冷启动的请求等试探结果（见[排队等待](#排队等待)） |
| `主用模型排队超过 <上限>，<结尾> \| 原因=等待额度试探结果 \| …`（其他模型为 `其他模型排队超过 …`，上限为 0 时 `主用模型不排队，<结尾> \| …`） | WARN | 等试探结果超过排队上限，429（`local_queue`）；之后还会交给 `MODEL_FALLBACKS` 时结尾为“结束这个模型的选号，交给 MODEL_FALLBACKS 改用其他模型”，否则为 `立即返回 429` |
| `其他模型排队上限已关闭（OTHER_QUEUE_WAIT=0），额度试探进行中不排队，<结尾> \| 原因=等待额度试探结果 \| 总耗时=<d>` | WARN | `OTHER_QUEUE_WAIT=0` 时试探进行中、需要冷启动的请求不排队，立即 429（建议 5 秒后重试） |

暂停中以 429 结束时 `request.error`（用量账本同样）以 `额度不足：<号池>的模型 <M> 额度试探暂停中（冷启动的账号接连每日额度用完），不再冷启动、立即返回（额度失败 <n> 次，限流失败 <m> 次，…，建议重试时间 <RFC3339>）` 开头（不含“换号重试已达上限”与“主用模型”）；等试探结果超限的 `request.error` 为号池繁忙，`最后等待原因：等待额度试探结果`。改用其他模型时改用日志的原因分别为 `额度不足：额度试探暂停中` 与 `额度试探进行中`。被额度试探挡下的过载刹车试探，过载刹车的解除原因为 `试探没有过载证据（额度试探暂停中）` 或 `（等待额度试探结果）`。

**状态行**（运行日志，来源 `service`，`logDurable`）：每个“请求号池 × 模型”进入学习期、进入或延长暂停、解除暂停回到学习期、退出学习期时写一行，号池写法同上：

| 日志 | 级别 | 何时写 |
| --- | --- | --- |
| `额度试探 \| 模型=<M> \| 号池=<P> \| 状态=学习中 \| 在途=<i> \| 连续失败=<n> \| 近 1 分钟拦下=<b> \| 学习至=<HH:MM:SS>` | INFO | 进入学习期：冷启动的账号每日额度用完（`连续失败=1`）或不是冷启动的请求每日额度用完（`连续失败=0`）；`学习至` 为没有新的每日额度失败时学习期结束的时刻 |
| `额度试探 \| 模型=<M> \| 号池=<P> \| 状态=学习中 \| 在途=<i> \| 连续失败=<n> \| 近 1 分钟拦下=<b> \| 学习至=<HH:MM:SS> \| 级别=<L> \| 原因=<解除原因>` | INFO | 暂停解除、回到学习期（级别保留）：`试探没有额度证据（<原因>）`、`试探超时放开（认领后 5m0s 没有结论）` |
| `额度试探 \| 模型=<M> \| 号池=<P> \| 状态=暂停中 \| 在途=<i> \| 连续失败=<n> \| 近 1 分钟拦下=<b> \| 级别=<L> \| 恢复=<HH:MM:SS>` | WARN | 冷启动的账号连续 3 次每日额度用完，暂停为这个模型冷启动 |
| `额度试探 \| 模型=<M> \| 号池=<P> \| 状态=暂停中 \| 在途=<i> \| 连续失败=<n> \| 近 1 分钟拦下=<b> \| 级别=<L> \| 恢复=<HH:MM:SS> \| 原因=试探失败` | WARN | 暂停到期后的试探每日额度用完，暂停翻倍（最长 30 分钟） |
| `额度试探 \| 模型=<M> \| 号池=<P> \| 状态=已退出 \| 在途=<i> \| 连续失败=<n> \| 近 1 分钟拦下=<b> \| 原因=<原因>` | INFO | 退出学习期：`成功`、`10 分钟内没有每日额度失败`、`到期后 10 分钟没有请求`、`设置关闭` |
| `\| <S> 秒内合并 <N> 次变化（进入学习 <a>、暂停 <p>、解除暂停 <r>、退出 <e>）` | — | 接在上面任一行末尾的合并说明：这一行是限频推迟后补写的，或并进了两次以上的变化；`N` 为上一行之后的变化数（含这一行的），`S` 为限频间隔（60） |

`在途` 与 `连续失败` 为这次变化之后的在途试探数与冷启动账号的连续每日额度失败数；`近 1 分钟拦下` 为写这一行时最近 60 秒内（按秒）这个键被挡下冷启动的选号数（每次选号最多一次）。同一批变化只写最后的状态（例如暂停到期后 10 分钟没有请求，解除与退出写成一行“已退出”，算一次退出）。

**限频**：同一个键每分钟最多一行。期间的变化不立即写，只记下最后的状态与次数，由 keepWarm（每 5 秒）补写最后状态那一行，带上面的合并说明，最多晚约 65 秒；日志不会停在旧状态。两种例外与模型过载刹车相同，这时同一个键一分钟内可以有两行：
- 管理页把 `QUOTA_PROBE_LIMIT` 改为 0 时，学习中、暂停中的每个键立即写一行 `状态=已退出 | … | 原因=设置关闭`（积压的变化并进它的合并说明），都在 `额度试探设置已更新并立即生效 | QUOTA_PROBE_LIMIT=0 | …` 这一行之前；这些行的 `在途` 都是 0（设置关闭已给每个名额出了结论），`连续失败` 为清掉时的值，不写设置行里的解除数。`原因=设置关闭` 的行数与设置行的解除数一致：学习期已经结束、还没等到清理（每 30 秒顺带一次）的键不计入解除数，这时按清理的原因写 `原因=10 分钟内没有每日额度失败`，不是例外，照常限频。
- 停止生成服务时（写出步骤）立即写出全部积压的行；停止之后到下一次启动之间不写。

号池是请求入口：`默认` 含默认地址的全部请求范围（不限号池、普通号池、普通与 Ultra 号池）。热更新 `ULTRA_EXCLUSIVE` 或 `PRO_POOL` 之后，旧范围的键退出之前（最长学习期 10 分钟，或暂停加 10 分钟空闲）与新范围的键可能同时存在，两者都写 `号池=默认`（状态接口按 `scope` 区分）。

```text
INFO  service  额度试探 | 模型=gemini-4-argon | 号池=/ultra | 状态=学习中 | 在途=0 | 连续失败=1 | 近 1 分钟拦下=0 | 学习至=15:13:05
WARN  service  额度试探 | 模型=gemini-4-argon | 号池=/ultra | 状态=暂停中 | 在途=0 | 连续失败=3 | 近 1 分钟拦下=4 | 级别=0 | 恢复=15:05:40 | 60 秒内合并 1 次变化（进入学习 0、暂停 1、解除暂停 0、退出 0）
INFO  service  额度试探 | 模型=gemini-4-argon | 号池=/ultra | 状态=已退出 | 在途=0 | 连续失败=3 | 近 1 分钟拦下=7 | 原因=成功
INFO  service  额度试探 | 模型=gemini-4-argon | 号池=默认 | 状态=已退出 | 在途=0 | 连续失败=2 | 近 1 分钟拦下=0 | 原因=设置关闭
INFO  service  额度试探设置已更新并立即生效 | QUOTA_PROBE_LIMIT=0 | 已关闭（与旧版相同） | 解除 1 个学习期或暂停
```

管理页保存设置、`QUOTA_PROBE_LIMIT` 的生效值变化时写一行运行日志（`logDurable`）：`额度试探设置已更新并立即生效 | QUOTA_PROBE_LIMIT=<n>（学习期每个号池每个模型同时最多 <n> 个冷启动试探）`；改为 0 时为 `额度试探设置已更新并立即生效 | QUOTA_PROBE_LIMIT=0 | 已关闭（与旧版相同） | 解除 <k> 个学习期或暂停`。启动时按配置静默应用，不写这一行。

### 模型目录缓存与后台同步

目录保存在 `runtime/model-catalogs/`：`index.json`（账户 → 目录 blob 与同步状态）与按内容去重的 `blobs/`，最多每 30 秒写一次，原子写、跨进程加锁。后台只刷新缺失、恢复时不一致、失败待重试与过期的账户，并且只取空闲账户：常规 2 并发、两次开始至少间隔 1 秒，完全没有缓存时 4 并发、间隔 500 毫秒；上游 429 与连不上出口（拨号或代理握手失败）全局暂停 30 秒起翻倍到 30 分钟（共用一个指数），出口限流时该出口的账户推后，其他失败按账户退避 1 分钟起到 6 小时；空目录在账户已有目录时不覆盖，连续 3 次且跨 1 小时才接受。

| 日志 | 级别 | 含义 |
| --- | --- | --- |
| `模型目录缓存载入 \| 账户=<n> \| 目录=<blob 数> \| 耗时=<d> \| 跳过=权益不符 <a>、文件缺失 <b>、版本不符 <c>、已删除账户 <d>` | INFO | 启动时一次恢复 |
| `模型目录缓存损坏 \| 文件=<path> \| 已改名=<path>.corrupt-<unix> \| 错误=<err>` | WARN | index 解析失败，改名保留后按空缓存继续（持久） |
| `模型目录缓存读取失败 \| 目录=<dir> \| 错误=<err>` | WARN | 打开缓存时读不了 index（权限、跨进程锁等），按空缓存继续 |
| `模型目录缓存写入失败 \| 错误=<err>` | WARN | 写盘失败（blob 或 index），变化留在内存，下个间隔重试；停止服务、关闭运行时前的写盘失败同样写这一行 |
| `模型目录缓存版本不符，不写盘 \| 文件=<path>/index.json` | WARN | 磁盘上是另一个版本的 index（例如回退过旧版本）：不覆盖也不删，本进程的变化只留在内存；只提示一次 |
| `模型目录后台同步 \| 成功=<s> \| 失败=<f> \| 限流429=<q> \| 出口连不通=<u> \| 空目录=<e> \| 账户忙推后=<b> \| 缺失=<a> \| 过期=<x> \| 疑似失效=<p> \| 队列=<n> \| 暂停到=<RFC3339 或 -> \| 原因=<上游 429\|出口连不通\|出口限流\|->` | INFO | 每 5 分钟汇总；`限流429` 为上游 429（含协议错误码 8）、`出口连不通` 为连不上出口（拨号或代理握手失败）的次数，两者都触发全局暂停（旧版本没有 `出口连不通=`，这类失败计在 `限流429`）；全局暂停中 `原因` 为设下这次暂停的那次失败（见下一行）；`疑似失效` 沿用原字段名，为停放的疑似账户数（只算启用、此刻不是需要登录的；状态接口 `catalog_sync.auth_suspects` 同此） |
| `模型目录同步暂停 \| 原因=上游 429\|出口连不通 \| 暂停=<d> \| 连续=<k> \| 错误=<摘要>` | WARN | 全局暂停（持久）。`上游 429` 为上游返回 HTTP 429 或协议错误码 8（RESOURCE_EXHAUSTED）；`出口连不通` 为连不上出口：拨号或代理握手失败（`net.OpError` 的 `dial`、`proxyconnect`；配了代理时是连不上代理，直连时是连不上上游；SOCKS5 代理连不上时错误为 `socks connect`，不在此列，按其他失败退避）。两种原因的暂停时长相同、共用一个指数 `连续`；暂停期间并发返回的失败（两种都算）只计数并推后到暂停结束，不另写这一行，也不改暂停原因；暂停到期后再遇到时按那次失败的原因写新的一行。旧版本两种都写 `原因=上游 429` |
| `模型目录同步恢复 \| 暂停=<d>` | INFO | 暂停结束（持久） |
| `模型目录同步失败 \| 错误=<err> \| 下次=<d> \| 连续失败=<f>` | WARN | 同账户只在第 1、2、4、8… 次失败时写 |
| `模型目录为空，保留原目录 \| 模型=<n> \| 连续空结果=<k> \| 首次为空=<d> 前` | WARN | 已有目录时空结果不覆盖 |
| `模型目录为空，已接受 \| 连续空结果=<k> \| 首次为空=<d> 前` | WARN | 连续 3 次且跨 1 小时后才接受 |
| `目录缺少请求模型，立即读取 \| 模型=<请求的模型> \| 号池=不限\|普通号池\|Ultra 号池\|Pro 号池\|普通号池与 Ultra 号池 \| 已读=<账户,…或 -> \| 跳过=<n> \| 结果=已读到（<账户>），已合并进目录\|仍没有这个模型\|没有可读的空闲账户[，因上游 429\|出口连不通\|上游 429 暂停\|出口连不通暂停停止] \| 耗时=<d>[ \| 错误=<摘要>]` | INFO/WARN | 请求的模型不在号池任何账户的目录里时，后台按权益从高到低读最多 3 个空闲账户的目录（同一模型名 10 分钟一次、全局 1 分钟一次，目录同步全局暂停期间不读）；读到上游 429 或连不上出口即停（`因上游 429 停止`、`因出口连不通停止`，按读到的错误，调度器随之全局暂停），读的过程中调度器已在全局暂停时停在下一个账户之前（`因上游 429 暂停停止`、`因出口连不通暂停停止`，按当前暂停的原因）；`跳过` 为忙碌、出口限流、疑似登录失效或正在后台同步的候选；读到错误且没找到时为 WARN。当前请求照旧以目录中没有请求模型结束 |

有缓存以后重启不再清掉“需要登录”与账号全局冷却：原先启动全量同步顺带把它们清了（所以“重启就好”），现在由下面的登录复核恢复；需要登录的判定跨重启按[需要登录记录](#需要登录记录与重启)恢复。目录同步成功不影响任何登录判定（用磁盘 Cookie 的 Go 通道通过不说明浏览器能登录），也不再为疑似登录失效的账户优先排探测。后台刷新目录成功也不清账号的全局冷却（全局每日限额、403 自动暂停、出口限流期间的账号冷却都到期自然恢复）；管理页刷新目录与验证照旧清。删除的账户超过 7 天的条目在每小时一次的清理里从 index 与内存一并删掉。

升级到支持 Nano Banana 3 的版本后，目录里有 NB3 范围行（图片模型的 field 91 默认分辨率在 2K 及以上，或带能力码 102，见 [protocol.md](protocol.md#listmodels)）的账户，Playground 目录的内容键会变（默认分辨率与 8K 进了内容键）；没有这种行的账户内容键不变。新字段不写进模型对象的 JSON，账户目录指纹不变，不会整批补拉；启动恢复不按内容键校验，照常从磁盘恢复、不联网，该账户下一次按期同步时按新键写新的 blob。例外是图片模型的目录行带 field 79、且这项配置原本会让它算作 Interaction 模型（类型 `1` 的 agent，或与 Omni 相同的 `[null,null,false,2]`，见 [protocol.md](protocol.md#omni-interaction)）：本版本起不再给它标 `interactions_api`，这些账户的内容键与账户目录指纹都会变，升级后启动时算作指纹不一致（启动日志 `准备模型目录` 的 `不一致=`），后台尽快重新同步一次目录（每个这样的账户一次 ListModels）。按现有资料没有这种目录行。只有多服务器迁移受影响：到该账户下一次按期同步之前，迁出时按内容键校验 blob 对不上，迁出不带目录，迁入方按新账户同步一次目录；新旧版本混跑时，迁入方按自己的版本重算内容键，对不上就不导入这份目录（迁入照常完成），写一行 `迁入时缓存项没有导入，之后按需重建 | 账户=<ID> | 说明=模型目录：模型目录的 Playground 内容与键不符`（WARN，来源 `auth`），同样按新账户同步一次。这个窗口不另做处理。

### 资源绑定到期清理

生成服务运行期间每 10 分钟（启动 2 分钟后第一轮，积压时 1 分钟）清理过了保留期的本地资源绑定：Live 续接凭证 24 小时、Veo 任务与结果文件 72 小时，只清 `runtime-state.json` 里的绑定、不删 Drive 文件，上传文件不按时间清理（依据见 [protocol.md](protocol.md)）。

| 日志 | 级别 | 含义 |
| --- | --- | --- |
| `资源绑定到期清理 \| 账户=<n> \| 绑定=<m>（Live 续接 <a>、视频任务 <b>、视频文件 <c>） \| 账户忙推后=<k> \| 待处理=<r>` | INFO | 本轮清理了绑定（没有清理时不写）；`账户忙推后` 为有到期绑定但账户正持有独占租约（登录、重新导入、删除、关闭 Worker）或在做认证续签写回、留到下一轮的账户数（正有普通请求的账户照常清理），`待处理` 为达到每轮 200 个账户上限后留到下一轮的账户数 |
| `资源绑定到期清理失败 \| 账户=<n> \| 错误=<第一个错误>` | WARN | 写回 `runtime-state.json` 失败（账户文件缺失、跨进程锁等），下一轮重试 |

### 不可调度驻留 Worker 的释放

驻留 Worker 的账号需要登录、已停用、不可用、所属组织停用了 AI Studio、需要验证账号的整户暂停生效中（全局冷却的原因为 `需要验证账号（verify-account）…`），或目录加载过却没有可初始化的模型时，它不是任何模型的候选，却占着驻留槽位。确认需要登录、生成请求写入需要验证账号的整户暂停后立即登记释放，`keepWarm` 每 5 秒补登记其他路径造成的（含重启后读回、其他进程写入的暂停）；空闲即关，忙碌等请求结束（不排空、不要求可接替账户），槽位由预热补上。需要验证账号的整户暂停虽是全局冷却，但不按冷却淘汰（`WAA Worker 冷却淘汰`、`冷却清扫`、`冷却轮换` 要等分区里有可接替账户，并启动替补），只走这里的释放；同时既长时间冷却又不可调度的账号同样只写释放，不写 `WAA Worker 补登记淘汰`。只在一个模型上要求验证账号的账户只暂停那个模型（Playground 键与 Build 键，原因以 `单个模型需要验证账号（verify-account）` 开头）：它不在这里释放，也不算死槽位，不写冷却淘汰、补登记淘汰、冷却清扫与冷却轮换，这个模型也不因它成为热门冷却模型（账户其他模型照常调度，Worker 照常服务）。

| 日志 | 级别 | 含义 |
| --- | --- | --- |
| `WAA Worker 释放 \| 原因=需要登录\|组织已停用\|需要验证账号\|已停用\|不可用\|没有模型目录\|不可调度 \| 登记后=<d> \| Worker=<n>/<max>`（Ultra 分区为 `Ultra Worker=`） | INFO | 关闭了一个不可调度的驻留 Worker |
| `WAA Worker 补登记释放 \| 新增=<n> \| 驻留中不可调度=<k>/<warm> \| 原因=需要登录 <a>、需要验证账号 <v>、已停用 <b>、没有模型目录 <c>` | INFO | keepWarm 补登记（持久），原因按需要登录、组织已停用、需要验证账号、IP 池端口暂停（固定分配下固定端口暂停使用）、已停用、不可用、没有模型目录、不可调度的顺序，只写非零的 |
| `启动时整理需要验证账号的暂停 \| 整户暂停改为单个模型=<c> \| 整户暂停保留=<p> \| 补写整户暂停=<w> \| 补写单个模型=<m> \| 已有单个模型=<k> \| 没有登记的整户暂停=<o> \| 最近一次 403 超过 30 天=<e> \| 之后有更新的记录=<s> \| 失败=<f>` | INFO | 启动时按 403 记录整理需要验证账号的暂停（持久；只有改为单个模型、补写、超过 30 天、之后有更新的记录或失败时写；只有计数，不写账户）：记录里只有一个模型要求验证、此刻却整户暂停的改为只暂停那个模型（到期时间沿用），两个及以上模型的保留或补写整户暂停，只有一个模型、没有暂停的补写那个模型的暂停；到期为最近一次 403 后 30 天；`之后有更新的记录` 为 403 之后该作用域（整户为全局、单个模型为那个模型的两个键）有更晚的记录，不补写；`没有登记的整户暂停` 为记录已清除、整户暂停仍生效的账户（不动）。原先为 `启动时补写需要验证账号的整户暂停 \| 补写=… \| …` |
| `启动时整理需要验证账号的暂停失败 \| 错误=<err>` | WARN | 写回该账户的 `runtime-state.json` 失败 |
| `启动时恢复 403 冷却档位 \| 作用域=<n> \| 第 2 档=<a> \| 第 3 档及以上=<b>` | INFO | 启动时（按登录签名对账 403 登记之后）按 `.permission-denied.json` 里按通道保存的档位（`levels`）种回单模型 403 冷却的递增档位（持久；有种回时写，只有计数）：最近一次 403 在 24 小时内或本档冷却还没到期的种回，冷却到期再 403 接着升档（30 分钟 → 6 小时 → 太平洋时间次日零点），不再从第 1 档重新计；`作用域` 为种回的账户、通道与模型数，`第 2 档`、`第 3 档及以上` 为其中的个数（其余为第 1 档）。进程内重建生成服务时同样种回（登记表在进程内共用）；旧版本写的登记没有档位，照旧从第 1 档起 |
| `WAA Worker 释放失败 \| 原因=… \| 错误=<err>` | WARN | 关闭失败，后台重试清理 |
| `账号需要登录 \| 来源=生成\|流内\|续签重放\|启动\|目录同步\|管理验证\|其他请求\|后台复核 \| 证据=浏览器登录页\|浏览器确认身份页\|接口 \| 重启后=仍需要登录\|停放\|停放（同一出口成批） \| 出口=<标签> \| 出口限流中=是\|否 \| 错误=<摘要>[ \| 复核=仍失效]` | WARN | 账号被标为需要登录（持久，同账号 1 分钟最多一条；需要登录记录每次都写，不受这一条去重的限制，见[需要登录记录与重启](#需要登录记录与重启)）；经登录复核确认的末尾带 `复核=仍失效`，`来源` 为最初那次 401 的路径。`证据` 为浏览器证据（浏览器停在 Google 登录页，或确认身份、挑战等页与认不出的页面）或接口证据（上游 401、管理验证“浏览器已登录、接口 401”、纯 Go 运行时的登录页跳转），`重启后` 为这次记录在重启后的处理：只有浏览器登录页、不是同一出口成批的仍需要登录，其余只停放。`来源=启动` 含 Camoufox Worker 启动停在 Google 登录或确认身份页（`错误=隔离登录态失效 url=https://accounts.google.com/…`）：没有租约的启动（预热、后台扩容、替补）在不能续签的平台（Linux）上直接标记，带请求租约的按需启动先按平台续签、不能续签时标记；这次启动期间本机代理中转记到了连上游代理的失败（错误带 `；本机代理中转：…`）时不标，只写启动失败。这类标记是浏览器证据，定期登录复核不复核，到期后由后台浏览器复核低速确认（见[需要登录记录与重启](#需要登录记录与重启)）。`来源=后台复核` 为后台浏览器复核时浏览器仍停在 Google 登录页 |

### 登录失效的复核与恢复

一次上游 401 不再直接判死：只有用 Cookie 认证的 MakerSuite RPC（生成、目录、CountTokens 等）返回 HTTP 401 / 协议错误码 16 才算登录失效的证据；`Drive*` 的 Bearer 401 不算；`GenerateAccessToken`（带图请求换 Drive token）的 401 / 协议错误码 16 表示账号没有 Drive 授权：附件改为内联发送（写 `Drive 未授权，附件改为内联`），不写冷却、不改账户状态、不登记淘汰（原先写 2 分钟模型无关的全局冷却，原因以 `附件授权失败` 开头）。登录页跳转、签名 Cookie 缺失这类本地证据照常直接标记。运行中租约路径上的上游 401 先记“疑似登录失效”：写 5 分钟全局冷却，用磁盘 Cookie 经 Go HTTP 发一次 `GetAiStudioBenefitTier`（不续签、不重放）复核，仍是 401 才标需要登录，通过则解除冷却。需要登录的账户每 15 分钟一轮、每轮最多 50 个低速复核（与疑似复核共用并发 2、每秒最多 1 个），复核仍失效的按账户退避 15 分钟起翻倍到 6 小时，复核通过即恢复就绪并放回目录同步队列。定期复核只复核按接口证据（上游 401，含管理验证里“浏览器已登录、接口 401”）标记的账户：管理验证判定未登录、Worker 启动跳到登录页是浏览器证据，接口用同一份 Cookie 通过不说明浏览器能登录，这些账户等重新登录、认证文件更新或管理验证通过。浏览器登录、认证文件更新、管理验证通过三条人工恢复路径同样清掉疑似失效、登录复核记录与疑似登录失效冷却。出口限流判定成立期间不复核（疑似账号保持短冷却）。非 Windows 平台不再尝试原地续签（chromeauth 只支持 Windows），有续签材料也按没有处理。

| 日志 | 级别 | 含义 |
| --- | --- | --- |
| `账号疑似登录失效 \| 来源=生成\|目录同步\|其他请求 \| 出口=<标签> \| 冷却=5m0s \| 复核=排队 \| 错误=<摘要>` | WARN | 上游 401，排队复核 |
| `疑似登录失效复核通过 \| 来源=… \| 疑似=<d> \| 接口认证正常，已解除冷却` | INFO | 复核通过，账号照常可调度 |
| `疑似登录失效复核未完成，不标记 \| 来源=… \| 复核=<n> 次 \| 错误=<摘要>` | WARN | 复核一直出错（上游 429、连接失败），不标记，冷却自行到期 |
| `登录复核恢复 \| 复核次数=<n> \| 耗时=<d> \| 接口认证正常，账号恢复就绪` | INFO | 需要登录的账户复核通过 |
| `登录复核 \| 恢复=<N> \| 仍失效=<M> \| 跳过=<K> \| 下一轮=<d> \| 疑似排除=<a> \| 疑似确认=<b> \| 待复核疑似=<c> \| 浏览器判定失效不复核=<e>` | INFO | 每轮汇总（持久，没有任何结果时不写）：本轮定期队列做完时一条，期间疑似账户的结果累计到下一次轮次边界（每 15 分钟最多两条）；`跳过` 为账户忙、出口限流或复核出错；`浏览器判定失效不复核` 为本轮开始时因浏览器证据不复核的需要登录账户 |
| `账户验证完成 \| 已认证=true\|false \| 耗时=<d> \| 接口复核=通过\|401\|出错\|跳过 \| 页面=<host+path 或 ->` | INFO | 管理验证的结论：浏览器已登录时用接口复核一次，401 时结论改为未认证；浏览器判定未登录时 `页面` 为跳转到的登录页（不含查询参数） |

管理验证的接口返回带 `authenticated` 与 `verify_reason`：浏览器判定未登录时原因带跳转页，如 `AI Studio 登录已失效（跳转到 accounts.google.com/v3/signin/identifier）`（`speedbump`、`challenge`、`rejected` 等路径多为安全验证或风控）；浏览器已登录、接口复核 401 时为 `浏览器已登录，但接口认证失败：Cookie 可能已被 Google 作废，需要重新登录`，目录保留。验证不导出浏览器 Cookie（要改隔离浏览器的验证流程），这样的账号需要重新登录。Worker 启动完成后会立即把浏览器 Cookie 按 (name, domain, path) 合并写回认证文件，Go 通道随后用的是浏览器轮换过的 Cookie；AI Studio 页面的 localStorage 同时写回（见 [Worker 生命周期](#worker-生命周期)）。状态接口 `accounts.auth_required_10m` 为最近 10 分钟新被标为需要登录的账户数（后台浏览器复核再次确认本来就是需要登录的账户只写日志、不算新增），`auth_recheck` 为复核的计数。

### 需要登录记录与重启

需要登录的判定写进账户目录（`AUTH_STATES` 的第一个目录）下的 `.auth-required.json`，与 `.permission-denied.json`、`.org-disabled.json` 同一目录：紧凑 JSON、原子写，变化后 2 秒内合并写一次，停止服务时与关闭时写出（关闭时在关闭 Worker 之前写，见[关闭时的写出顺序](#关闭时的写出顺序)）；不写进各账户的 `runtime-state.json`（原项目严格解析它，回退时带新字段的账户会整目录被跳过）。每次“账号需要登录”都记一条（同一账户只留最近一次的证据），带来源、证据类型、页面（host+path，不含查询参数）、出口编号（不含代理原文）、登录签名、时间与次数，原文最多 200 字、邮箱打码。记录分两种：

- **需要重新登录**：只来自浏览器证据，即 Worker 启动或管理验证时浏览器停在 Google 登录页（路径含 `identifier`、`ServiceLogin`、`AccountChooser`、`InteractiveLogin`、`AddSession`），且不是同一出口成批出现。重启、更新与进程内重建后仍是需要登录、不可调度，账户页的原因写成 `需要重新登录（重启前已判定 · 来源=启动 · <时间> · 页面=accounts.google.com/v3/signin/identifier）：<原文>`；停用账户启用时同样推导为需要登录；接口定期复核不复核它。
- **停放的疑似**：接口证据（上游 401 用磁盘 Cookie 复核仍是 401、管理验证“浏览器已登录、接口 401”、纯 Go 运行时的登录页跳转）、确认身份或挑战页（路径含 `challenge`、`speedbump`、`rejected`、`confirm`、`sorry`、`recovery`、`deniedsignin`、`checkcookie`，以及认不出的页面，可能与出口 IP 有关）、同一出口成批的登录页（同一出口 10 分钟内非复核来源的登录页不少于 5 次、且多于这个出口的浏览器成功登录次数），以及旧版本目录缓存记下的需要登录。重启后仍就绪，但在预热、请求现场冷启动、后台扩容、替补、补充池、补覆盖里都排在最后，只有没有其他候选时才启动；转写、Live 与不固定账户的 Veo 由账户池在候选里按账户 ID 轮转选号、不看候选顺序，还有别的可用候选（热 Worker，或不停放的就绪备用账户）时不选停放的账户，没有时照旧可用（磁盘 Cookie 过期的账户浏览器冷启动后常能自愈：浏览器轮换 Cookie 并写回）。

本次运行内被标记的账户照旧是需要登录，与以前相同，两种记录只影响重启以后。清除只按显式事件，不看状态迁移，也不看模型资格的成功时间：管理验证通过、浏览器重新登录、Chrome 重新导入、重新上传认证文件（运行中或服务停止期间，不论账户是否停用）、Worker 启动成功、请求成功、接口定期复核通过、续签成功、后台浏览器复核确认能登录、管理页一键解除、账户删除或目录移走。启动时记录的登录签名与当前不同（服务停止期间换了登录）只删这条记录：403 与组织停用登记照旧各自按登录签名对账，不会因此被清掉；没有停服记录（强杀、进程内重建）时内容变了也不算重新上传，需要登录记录、403 无权限与组织停用都只在登录签名变了时解除（本服务自己写回过非轮换 Cookie 的照旧保留）。目录同步成功、本服务自己写认证文件、重启都不清除。

**后台浏览器复核**（`internal/app/auth_review.go`）：记录到了复核时间就低速启动一次浏览器、只判定登录，免得记录永久卡住。复核时间：需要重新登录的 24 小时后（管理验证判定的，含新账户与重新上传后的自动验证，1 小时后：验证的结论不带本机代理中转记到的连上游代理失败，出口异常时停在登录页也会记下，复核走 Worker 启动路径、能排除这种情况；之后每次仍停在登录页按 ×2 退避，第二次起 48 小时、4 天、最长 7 天，×U(0.9, 1.1)；复核把停放的疑似改记为需要重新登录时按新种类从头计，同样 24 小时后）；停放的疑似按依据，接口证据 30 分钟后（让接口定期复核先试一次；运行中按接口证据标为需要登录的账户同样由它确认）、确认身份页 1 小时后、同一出口成批 30 分钟后、旧版本记录与重启恢复的 10 分钟后，复核后仍未恢复的 2、4、8、16 小时，最长 24 小时。复核用 Worker 的方式启动浏览器（独立的复核名额，不占 `WARM_STARTUP_CONCURRENCY` 的冷启动名额，不经冷启动闸门，不续签），运行日志照常有 `WAA Worker 启动 | 1/7 …` 与失败时的 `WAA Worker 启动失败 | …`（这两行带 `来源=登录复核`，与预热、扩容等冷启动区分），但不会有 `WAA Worker 就绪`。账户没有可初始化的模型目录时（需要登录的账户不进目录同步、补不上目录，目录缓存缺失、损坏或权益不符时同样）用默认初始化模型（即平时首选的初始化模型）启动：页面停在 Google 登录或确认身份页在核对初始化模型之前就已判定，能登录时照常写回 Cookie，恢复就绪后由目录同步补上目录（结果行带 `目录=无`，每轮汇总另计 `无目录`）。浏览器能登录时先把浏览器 Cookie 与 localStorage 写回认证文件（磁盘 Cookie 过期的账户随之自愈）、立即关闭（不发布 Worker、不占分区槽位），再取空闲独占租约用磁盘 Cookie 做一次接口复核：接口通过、出错或账户忙都按恢复处理（清除记录：需要重新登录的撤下保持、接口证据的需要登录改回就绪、停放的恢复正常排序，并清掉疑似登录失效冷却与登录复核记录；不清 403、组织停用与 Drive 记忆，不改新账户自动处理记录），写回之后接口仍是 401 的改为接口证据的停放。浏览器停在 Google 登录页时：就绪（停放）的账户先标需要登录，再按浏览器证据记下（`账号需要登录 | 来源=后台复核`，不计入同一出口成批判定的登录页次数）；但记录是这个出口的成批停放、或这个出口 1 小时内成批判定成立过，而在那之后、最近 1 小时内这个出口没有浏览器成功登录时，按出口还没恢复处理，仍记为成批停放（不挡调度，按停放的退避再复核），换了出口（IP 池新会话）复核、或出口有过浏览器成功（任何账户在这个出口上启动成功、验证或复核能登录）之后才记为需要重新登录，出口被风控期间成批停放的账户不会在原出口上被逐个固化成需要重新登录；停在确认身份或挑战页改为确认身份页的停放（本次运行内状态不变）；组织停用照常进入组织停用状态并清除记录；网络、代理、超时、页面没有就绪等出错不说明登录状态，按 30 分钟×连续出错次数（最多 4 倍）推后。纯 Go 后端没有浏览器，只做接口复核。速度为常量（没有配置项）：同时 1 个，两次开始至少间隔 10 秒，每 10 分钟一轮、每轮最多复核 40 个到期的记录（此刻不可调度的排在前面：本次运行内按接口证据、确认身份页、同一出口成批标为需要登录的，以及挂着保持的需要重新登录；每 4 个名额里留 1 个给就绪的停放记录，两类各按复核时间先后。重启时大批停放记录统一排到启动后 10 分钟，不再压住本次运行内被标记、完全不可调度的账户；每个 10–40 秒，约每小时 100–240 个），生成服务进入运行满 10 分钟、各分区首轮预热都出了结果才开始（不满 10 分钟时状态接口的 `next_round` 为第一轮最早开始的时间，满了还在等首轮预热才显示暂停原因“等首轮预热”）；停用、组织停用的账户不复核（复核时间不变），已有就绪或忙碌驻留 Worker 的账户按已登录恢复，正在启动、所在出口判定限流、固定端口暂停、账户忙、账户被其他进程占用或复核名额已满时推后 30 分钟（计为跳过）。推后的（没有启动浏览器，也没有发出接口请求）不占两次开始的间隔，也不占本轮的 40 个名额（排在后面的到期记录照常复核）。

**进程内重建**（管理页重启服务、改了需要重建的设置）：新旧两代生成服务共用这份记录，挂着的保持却在各代自己的账户池里。新一代先装配（按记录挂上保持），旧一代之后才关闭，这期间旧一代清除了记录（目录扫描载入重新上传、新账户自动验证、还在进行的管理验证或一键解除）或把记录改成了停放的疑似时，新一代的保持没有对应记录。后台复核循环每分钟检查一次（生成服务进入运行即开始，不等第一轮复核），放开挂着保持、却没有需要重新登录记录的账户（需要登录的启用账户改回就绪，记录改成停放的随之停放）；新一代收到恢复事件（重新上传、验证通过等）时也立即放开。每个账户写一行 `已放开没有记录的需要重新登录保持（另一代生成服务已清除或改了记录） | …`。

**管理页**：账户页的状态一栏里，需要重新登录的账户下方小字写 `重启前已判定 · <来源> · <时间>`（本次运行判定的只写来源与时间），停放的疑似（启用、此刻不是需要登录，冷启动与选号排最后）在状态旁加“停放”徽标，悬停看依据、来源、时间、页面与下次复核；本次运行内按接口证据、确认身份页、同一出口成批标为需要登录的账户（记录种类也是停放的疑似）状态仍是需要登录，旁边写“重启后停放”，不算在“停放的疑似”里；停用账户的停放记录同样不算（不参与调度，启用后才停放）；状态筛选“停放的疑似”只列启用、状态不是需要登录的。403 与组织停用两块旁边的“需要重新登录记录”块写重启前已判定的需要重新登录、停放的疑似与“本次运行需要登录、重启后停放”的个数、后台复核的待复核数（其中此刻不可调度的个数）与下一轮（或暂停原因；悬停为最近一小时的结论，含组织停用），可以按范围（全部、最近 1/6/24 小时标记的，可另勾“只解除重启前已判定的”，默认勾上）与种类（两种、需要重新登录、停放的疑似）一键解除：先按同样条件取将解除的个数（`dry_run`，确认框分列重启前已判定与本次运行判定的个数，重启前已判定的含需要重新登录与停放的疑似）再确认，解除后需要重新登录的账户立即恢复就绪、停放的恢复正常排序，仍然失效的下次使用时重新判定。侧栏另有一行 `需要重新登录记录 · 重启前 L · 停放 P · 待复核 D`（L+P>0 时显示，L 为重启前已判定的需要重新登录，P 只算启用、状态不是需要登录的，悬停为最近一小时后台复核的结论，含组织停用）。状态接口 `auth_records` 与账户的 `auth_record` 字段见 [protocol.md](protocol.md)。

装上这个版本的第一次启动就生效：旧版本目录缓存里记过需要登录（`ar`）的账户不看认证文件的修改时间，全部迁入为停放的疑似，之后只迁入晚于记录文件 `saved_at` 的（回退旧版本期间的新标记）。目录缓存的 `ar/am` 仍照写，只为回退旧版本保留。回退旧版本运行一段时间后再升级：本版本写模型目录缓存的 `index.json` 时带 `auth_records`，旧版本重写 index 会丢掉它，启动时据此认出期间运行过旧版本（那段时间旧版本不读写这份记录，账户可能已经恢复），按记录恢复的需要重新登录降为停放的疑似（依据为旧版本记录，10 分钟后由后台复核确认，不直接挡住调度），启动汇总写 `期间运行过旧版本降为停放=<n>`；之后最多 30 秒内带上标记重写 index，下一次启动照常恢复。也可以在账户页按“重启前已判定”一键解除。多个进程共用账户目录时，记录在启动时读取，各进程整份覆盖写（与 403、组织停用登记相同）。

| 日志 | 级别 | 含义 |
| --- | --- | --- |
| `启动时恢复需要登录记录 \| 需要重新登录=<n>（重启前浏览器停在登录页，不调度；其中停用 <d>） \| 停放的疑似=<p>（接口 <a>、确认身份页 <c>、同一出口成批 <b>、旧版本记录 <l>；只在没有其他账户可用时才启动） \| 旧版本记录迁入=<m> \| 期间运行过旧版本降为停放=<v> \| 换了登录已清除=<r> \| 停服期间重新上传已清除=<u> \| 已删除账户=<x> \| 403 无权限保留=<f> \| 组织停用保留=<o>` | INFO | 启动时一行（持久，都为零时不写），在对照服务停止期间重新上传的认证文件之后：恢复后仍需要登录与停放的账户数，迁入、降级与清除的记录数，以及对账之后仍保留的 403 无权限与组织停用账户数。`期间运行过旧版本降为停放` 为模型目录缓存最后是旧版本写的（回退旧版本后再升级）、降为停放的疑似的需要重新登录记录数（计入停放的疑似里的旧版本记录） |
| `同一出口短时间内多个账号停在 Google 登录页，按疑似处理（重启后停放，不持久挡住） \| 出口=<标签> \| 登录页=<L> \| 浏览器成功=<S> \| 窗口=10m0s \| 回溯改为停放=<n>` | WARN | 同一出口成批判定从不成立变为成立时一条（持久）：这一次与窗口内同一出口之前记为需要重新登录的都改为停放。管理员对一批失效账号批量验证也可能触发，它们先按疑似停放 |
| `已清除需要重新登录记录 \| 原记录=需要重新登录/浏览器登录页\|停放的疑似/接口 401\|停放的疑似/确认身份页\|停放的疑似/同一出口成批\|停放的疑似/旧版本记录 \| 来源=<事件>` | INFO | 按显式事件清除了记录（`来源` 为管理验证通过、浏览器登录、认证文件更新、Chrome 重新导入、服务停止期间重新上传、Worker 启动成功、请求成功、登录复核通过、续签成功等）；请求成功与 Worker 启动成功只在原记录是停放的疑似时写；后台浏览器复核与管理页一键解除不写这一行（各写自己的结果与汇总） |
| `启动停放的疑似账户（<原因>） \| 启动来源=<预热\|替补\|扩容\|补覆盖\|按需\|重开> \| 原判定=<依据>（来源=<来源>，于 <RFC3339>）` | INFO | 冷启动停放的疑似账户之前写，`原因` 按冷启动来源：预热、替补、扩容、补覆盖（含补充池）为 `没有其他可用账户`（停放的账户排在候选最后）；按需为 `没有其他可用账户，或请求固定了这个账户`（请求现场冷启动排在最后，转写、Live、Veo 有别的可用候选时不选它；指定账户、文件或会话绑定的请求只能用它）；重开为 `原 Worker 已不在，重新启动`。冷启动成功即清除记录，停在登录页时按浏览器证据重新记下 |
| `已放开没有记录的需要重新登录保持（另一代生成服务已清除或改了记录） \| 恢复就绪=是\|否 \| 来源=定期检查\|<事件>` | INFO | 进程内重建时旧一代在新一代按记录挂上保持之后清除了记录或改成停放的疑似（见上文“进程内重建”）：后台复核循环每分钟检查一次（`来源=定期检查`），或新一代收到恢复事件时（`来源` 为事件，如认证文件更新、管理验证通过），放开挂着保持却没有需要重新登录记录的账户；`恢复就绪` 为由需要登录改回就绪 |
| `后台登录复核 \| 恢复=<n> \| 仍停在登录页=<n> \| 确认身份页=<n> \| 接口仍401=<n> \| 组织停用=<n> \| 出错=<n> \| 跳过=<n> \| 无目录=<n> \| 待复核=<n> \| 其中不可调度=<n> \| 下一轮=<时长>` | INFO | 后台浏览器复核每轮一条（持久）：本轮取到的到期记录做完（或复核满 40 个）时写，没做完的到下一轮边界或服务停止时写，没有任何结果时不写。`跳过` 为推后（正在启动、出口限流、固定端口暂停、账户忙、账户被其他进程占用、复核名额已满；不占本轮名额），`无目录` 为其中账户没有模型目录、用默认初始化模型启动浏览器的复核数（已计入前面的结论），`待复核` 为复核时间已到的记录数（含停用、组织停用的账户：它们不复核），`其中不可调度` 为其中账户此刻是需要登录、完全不能调度的（复核排在前面；积压时据此看出它们还在等） |
| `后台登录复核结果 \| 结果=恢复 \| 方式=浏览器已登录、接口通过\|浏览器已登录、接口复核跳过\|浏览器已登录、接口复核出错\|已有驻留 Worker\|接口通过 \| 恢复就绪=是\|否 \| 原记录=<种类/依据> \| 耗时=<d>[ \| 目录=无]` | INFO | 一个账户复核为能登录：记录已清除（不另写“已清除需要重新登录记录”），`恢复就绪` 为由需要登录改回就绪；`目录=无` 为账户没有模型目录、用默认初始化模型启动了浏览器（各结果行相同） |
| `后台登录复核结果 \| 结果=仍停在登录页 \| 页面=<host+path> \| 重启后=仍需要登录\|停放（同一出口成批） \| 下次复核=<RFC3339> \| 原记录=… \| 耗时=<d>` | INFO | 浏览器仍停在 Google 登录页：记为需要重新登录（另有 `账号需要登录 \| 来源=后台复核`），按退避再复核；`重启后=停放（同一出口成批）` 为出口还没证明已恢复（记录是这个出口的成批停放、或出口 1 小时内成批判定成立过，之后这个出口没有浏览器成功），仍按成批停放、不挡调度 |
| `后台登录复核结果 \| 结果=确认身份页\|接口仍 401 \| [页面=<host+path> \| ]下次复核=<RFC3339> \| 原记录=… \| 耗时=<d>` | INFO | 停在确认身份或挑战页，或浏览器已登录、写回 Cookie 后接口仍是 401：改为停放的疑似，按停放的退避再复核 |
| `后台登录复核结果 \| 结果=组织停用\|出错\|记录已清除或换了登录，不处理 \| …` | INFO | 组织停用：清除记录（组织停用状态照常进入）；出错：`连续出错=<n> \| 下次复核=<RFC3339> \| 错误=<摘要>`；复核期间记录已被清除或保存过新登录时这次结论作废 |
| `后台登录复核 \| 关闭浏览器失败，稍后清理 \| 错误=<err>` | WARN | 复核用的浏览器没能确认关闭，由 Worker 管理器的清理流程稍后关闭 |
| `后台登录复核写回需要登录失败 \| 错误=<err>` | WARN | 浏览器停在登录页、账户池写回需要登录出错 |
| `已解除需要重新登录记录 \| 范围=全部\|指定账户 N 个\|重启前已判定\|自 <RFC3339>\|至 <RFC3339> \| 种类=两种\|需要重新登录\|停放的疑似 \| 解除=<n> \| 其中重启前已判定=<r> \| 恢复就绪=<m>` | INFO | 管理页一键解除（`POST /api/accounts/auth-records/clear`，持久）：不逐个写“已清除需要重新登录记录”；`范围` 的几项可组合（如“重启前已判定、自 <RFC3339>”），`其中重启前已判定` 为解除的记录里重启前已判定的个数（其余为本次运行判定的），`恢复就绪` 为由需要登录改回就绪的账户数 |
| `需要重新登录记录读取失败，重新开始记录 \| 错误=<err>` | WARN | `.auth-required.json` 读不出来或版本不符，从空表开始（不影响启动） |
| `需要重新登录记录保存失败 \| 错误=<err>` | WARN | 写盘失败（磁盘满、目录权限、路径被占），变化留在内存、仍记为未保存，下一次变化或停止服务、关闭时再写（403 无权限与组织停用登记的保存失败同样） |

后台复核的效果：按轮汇总 `后台登录复核 | 恢复=… | 仍停在登录页=…` 的各项，或看状态接口 `auth_records` 的最近一小时计数。重启后停放的账户冷启动有多少自愈：统计重启后的 `已清除需要重新登录记录 | 原记录=停放的疑似/… | 来源=Worker 启动成功`（自愈）与同一批账户的 `账号需要登录 | 来源=启动 | … | 重启后=仍需要登录`（确认失效）的条数。

### 关闭时的写出顺序

进程退出（`./start.sh stop`、`./start.sh restart`、SIGTERM）与进程内重建生成服务（旧一代在新一代启动之后关闭）时，关闭运行时按下面的顺序写出：

1. 停用原因与新账户处理记录；
2. 需要登录记录、403 无权限登记（含单模型 403 冷却档位）、组织停用登记与模型目录缓存（原先排在关闭 Worker 之后）；
3. 暂存的轮换 Cookie，之后直接写盘；
4. 关闭全部 Worker：关停里最长的一段，Worker 多时可能超过 `STOP_TIMEOUT`（`./start.sh restart` 等 90 秒后直接 SIGKILL）；
5. 收尾请求暂存的 Cookie 再写一次，然后冻结认证文件写入：之后还在收尾的请求写回的 Cookie 与 localStorage 一律丢弃，不写盘；
6. 停服记录 `runtime/model-catalogs/auth-files.json`（下次启动据此对照服务停止期间重新上传的认证文件，见[重新上传认证文件](#重新上传认证文件)）；
7. 推迟写盘的模型资格成功时间、IP 池记录；登记表与模型目录缓存再写一次关闭期间的变化；坏号记忆、今日发送数与 Drive 授权状态。

关闭 Worker 期间被强杀时只丢关闭期间的变化：原先会丢最后约 3 秒的 403 登记与组织停用（组织停用的账户重启后整个回到就绪）和最近 30 秒的目录缓存。停服记录写出之后的在途写回不再改认证文件，下次启动不会被当成服务停止期间的重新上传而清掉 403 与组织停用、排队验证。停止服务（不退出进程）时同样立即写出需要登录、403 无权限与组织停用三张登记表。没有停服记录（强杀、进程内重建）时启动不对照认证文件内容，需要登录记录、403 无权限与组织停用都只在登录签名变了时解除。这一段没有新的日志：写盘失败照旧写各自的 `需要重新登录记录保存失败`、`403 无权限账户记录保存失败`、`组织停用账户记录保存失败`、`模型目录缓存写入失败` 等；三张登记表写盘失败后变化仍记为未保存，关闭时最后那次写出会再试一次（原先第一次失败就清了未保存的标记，之后没有新变化时关闭也不再写，这批记录重启后丢失）。

### 坏号与冷启动节奏

账号（不分模型）连续 2 次裸限流、期间没有成功就标为坏号：2 小时内移出预热、扩容（含按需提升）与替补的候选（还有其他候选时），成功一次即清除；预热与替补先按能服务的主用模型个数、其次热门模型个数排，个数相同时最近 24 小时成功过的账号在前：近期成功过、对主用模型冷却（如单模型 403 无权限；剩余不到 2 分钟的短冷却不算）的账号排在能服务主用模型的账号之后；请求为其他模型按需扩容、现场启动备用账号时同样先比主用模型、再比热门模型（只去坏号，不看近期成功）。记录写在 `runtime/model-catalogs/bad-accounts.json`，重启后保留；出口判定的“冷号首发被拒”不计坏号。按需替换与扩容不换就绪不到 2 分钟的 Worker（不可调度与死槽位除外），每个分区每分钟最多 10 次按需替换，超过时排队等待；同分区有 Worker 在启动时，按需替换也可以换掉对请求模型不可服务、或空闲超过 2 分钟的健康 Worker（与现场提升的判断同一口径，不再出现“Worker 容量已满”）。主用模型等这次选号发起的后台扩容时，等待的时间与自己的现场冷启动一样延后排队截止时间（合计不超过 `INIT_TIMEOUT`）。

| 日志 | 级别 | 含义 |
| --- | --- | --- |
| `账号连续裸限流，移出预热与替补候选 \| 连续=<n> \| 时长=2h0m0s \| 恢复=<RFC3339>` | WARN | 标为坏号；状态接口 `bad_accounts` 为现在的坏号数 |

### 429 的原因响应头

对外的 429 文案与状态码不变（兼容中转与客户端），另加响应头 `X-AIStudio2API-Reason`（模型过载的 503 另有 `model_overloaded` 与 `model_overload_pause` 两个取值，见[模型过载快速失败与刹车](#模型过载快速失败与刹车)）：`local_queue`（本地排队超限，请求多半没有发往上游）、`local_cooling`（候选全部冷却，或租约账号在发出前进入冷却）、`upstream_quota`（上游额度或限流 429，含换号上限；含额度试探暂停中按上游每日额度证据在本地拒绝、未为该请求冷启动）、`egress_limited`（出口限速排队超限，所在出口正在限流、换号已达上限，或出口限流期间要冷启动的 Worker 被冷启动闸门暂停）。四种协议（OpenAI Chat/Responses、Anthropic、Gemini、Interactions）的流式与非流式 429 都带。

## 流式等待

连续 15 秒没有阶段进展时会写入诊断日志。请求在收到上游终态、客户端取消，或本服务的期限到期时结束：首个上游事件之前为首事件前期限（`REQUEST_TIMEOUT`，含排队、冷启动与首事件前的换号），开始输出后为首事件后空闲期限（上游连续 `REQUEST_TIMEOUT` 既没有事件也没有网络字节）与总时长上限（1 小时与 `REQUEST_TIMEOUT` 中较长者，从请求开始算；`long-` 与按官网分段的请求每一轮重新计算），见[长生成与中转重试](development.md#长生成与中转重试)。设置了 `FIRST_EVENT_TIMEOUT` 时，一次尝试从向上游发送起超过该时长仍没有上游事件，写入"上游首事件超时"并换号重试。NB3 的大图（4K、8K、放大、分层 SVG）可能到图片完成才有第一个事件：这时每有一行"上游首事件超时"，就有一次生成被放弃，换号后同一张图从头再来，应关闭 `FIRST_EVENT_TIMEOUT`，见 [protocol.md](protocol.md#图片格式分辨率与超时nb3)。

| 事件 | 当前停留位置 | 重点字段 |
| --- | --- | --- |
| `请求准备等待` | 账户已选定，正在准备 WAA proof 或等待 GenerateContent 响应头 | `当前`、`模型` |
| `请求准备结束` | 准备阶段超过 15 秒后开始接收响应体 | `等待`、`WAA`、`响应头`、`模型` |
| `上游首事件等待` | 上游响应体已经建立，尚未解出语义事件 | `网络字节`、`最近网络` |
| `上游首事件到达` | 首事件等待后解出第一个语义事件 | `等待`、`事件`、`模型` |
| `生成服务扣住上游事件等待工具调用` | 强制调用工具时上游早已返回正文、思考，生成服务扣住到调用出现（见 [protocol.md](protocol.md) 的工具选择），不是上游慢（INFO，代替 `上游首事件等待`） | `已等待`、`网络字节`、`最近网络` |
| `扣住的上游事件已交出` | 扣住超过 15 秒后调用出现，扣住的事件随调用交出（INFO，代替 `上游首事件到达`）；访问日志的 `first_event_ms` 与 `收到上游首个事件` 都是这一刻，扣住开始的时刻见请求时间线的 `工具约束要求必须调用：…` | `等待`、`事件`、`模型` |
| `自动打开内置工具：思考先扣住，等正文开始或本次生成结束再交出` | 自动打开内置工具的观察器扣住思考（截住的幽灵调用、代码执行片段在同一个缓冲里），等正文开始或本次生成结束，不是上游慢（INFO，代替 `上游首事件等待`，见[自动打开内置工具](#自动打开内置工具)） | `已等待`、`模型`、`网络字节`、`最近网络` |
| `自动打开内置工具：扣住的上游事件已交出` | 扣住超过 15 秒后交出（INFO，代替 `上游首事件到达`）；访问日志的 `first_event_ms` 与 `收到上游首个事件` 都是这一刻，扣住开始的时刻见请求时间线的 `自动打开内置工具 \| 思考先扣住…` | `等待`、`事件`、`模型` |
| `非流式请求：输出扣住到本次生成结束（中途模型过载时丢弃重来）` | 过载功能开启时经 Playground 发送的普通非流式请求，生成服务把交给 app 层的事件扣住到这次发送结束（中途以模型过载结束时整段丢弃、重发或换号，见[模型过载快速失败与刹车](#模型过载快速失败与刹车)），不是上游慢（INFO，代替 `上游首事件等待`；按这次尝试实际扣住与否写，同时有工具约束或自动打开内置工具扣住、还没交到这一层时仍写那两种说法） | `已等待`、`模型`、`网络字节`、`最近网络` |
| `非流式请求：扣住的输出已交出` | 扣住超过 15 秒后这次发送结束、扣住的事件交出（INFO，代替 `上游首事件到达`）；访问日志的 `first_event_ms` 与排查记录的事件时刻仍按上游返回事件的时刻（事件放进缓冲时记下的到达时刻），不是交出的时刻；扣住期间本服务期限到期、什么都没交出时 `first_event_ms` 为 0 | `等待`、`事件`、`模型` |
| `事件流停顿` | 已有语义事件，连续 15 秒没有下一事件 | `最近事件`、`推理`、`正文`、`网络字节`、`最近网络` |
| `事件流恢复` | 停顿后解出下一语义事件 | `停顿`、`当前事件` |
| `账号切换` | 当前账户在首个上游语义事件前失败 | 当前账户来源、模型和下一行原始原因 |
| `本服务期限截断` | 本服务自己的期限到期（WARN）：首事件前写在 `service` 名下，首事件后写在账户名下 | `阶段`、`期限`、`已用时`，首事件前另有 `停在`、`原因`，首事件后另有 `最近事件`、`推理`、`正文`、`网络字节`、`最近网络` |
| `上游首事件到达时请求已结束，不转发` | 首个上游事件与首事件前期限到期（或请求取消）同时到达：这个事件丢弃，没有向客户端输出任何内容（WARN） | `原因` |
| `终态后上游事件流 <DURATION> 内没有结束，结束转发` | 终态已经交给客户端，上游事件流在空闲期限内仍不关闭：只结束上游与租约，请求仍按终态记录（WARN） | `模型`、`网络字节`、`最近网络` |

`账号切换` 的原因以 `账户已进入冷却` 开头时（如 `账户已进入冷却（分钟限额，恢复时间 <RFC3339>，请求没有发到上游）`），这次请求在发往上游前被租约账号的冷却拦下（多半是同账号别的请求刚遇到额度 429）：任何模型都按已冷却换号，不计入连续失败上限（`已连续 5 次失败，不再换号`）、不退避，不再是 500。普通模型（以及 Ultra 主用模型被剩余不到 15 分钟的冷却拦下、本请求此前也没有额度失败时）不能再换号就以 429 结束，`Retry-After` 为拦下它的冷却的恢复时间。Ultra 主用模型被剩余不少于 15 分钟的冷却拦下时记一次每日类额度失败（进度 `额度 429，换号重试` 的类型为 `发出前已冷却`），超过换号上限或没有其他可换的账号时以 `Ultra 主用模型额度不足` 结束（即使还有其他账号，这样拦下 3 次后也不再换号），`Retry-After` 见上一节的 `建议重试`。

原因为 `读取 AI Studio <方法> 错误响应（HTTP <状态码>）: <原因>` 时，上游已返回非 200 响应头，读错误响应体时连接或代理中断（`aistudio.ResponseReadError`，参照上游 Mag1cFall/AIStudio2API 529043e）：错误体没读到，不知道上游具体是什么错误。请求未结束、原因不是取消或超时时按一般失败换号（计入连续失败上限并退避），状态码只写在这里，不据此冷却、不算额度失败、不按 `MODEL_FALLBACKS` 改用其他模型；计数、视频等数据接口同样换号（与上游 5xx 一样，把这个账号的该模型短暂冷却 30 秒）。原先这类读错误不换号，当场以对外 500（`An internal error has occurred…`）结束；现在换号用尽时同样以 500 结束。

本服务期限截断（`本服务期限截断 | …`，WARN）的两种格式：

- 首事件前：`本服务期限截断 | 阶段=首事件前 | 期限=<DURATION> | 已用时=<DURATION> | 停在=<位置> | 原因=<原因>`，写在 `service` 名下。`停在` 为期限在某次尝试中到期时那次尝试停在哪一步：`WAA proof`、`等待上游响应头`、`等待上游首事件`、`文件复制或附件上传`、`首事件与期限同时到达（已丢弃，未向客户端输出）`；在两次尝试之间的等待中到期为那段等待：`换号退避`（非额度类失败换号前的退避，200ms 起翻倍、最长 2 秒）、`限流换号前等待`（第 2 次起的限流类换号前错开并发重试的 0.3–0.8 秒）；其他不在尝试中（排队、回到原账号等待时）到期为 `-`。`原因` 为加前缀之前的错误。在换号退避或限流换号前等待中到期时 `原因` 为上一次尝试的错误，不管它是什么（上游 RPC 错误如协议错误码 4、5xx，429，`AI Studio stream closed before first event` 这类断流，首事件超时、`BiDi … 等待回复超时` 等超时类错误）都加前缀、写这一行，`request.error` 为 `本服务首事件前期限 <DURATION> 到期（停在 换号退避）: <上一次错误>`：只改文本，错误链接着上一次的错误（含 `context.Canceled` 时只到 `context.DeadlineExceeded`），客户端收到的与没有前缀时相同，HTTP 状态与用量账本的 `status` 随之：协议错误码 4 与超时类为 504 官方原句，上游 503（协议错误码 14）为 503、429 为 429，其他 5xx（如协议错误码 13 的 500 INTERNAL）与断流为 500，状态 `failed`。原先上一次是上游 RPC 错误（不满足 `context.DeadlineExceeded`）时只留那次的上游错误、不加前缀也不写这一行，码 4 时 `request.error` 与用量账本看起来像 Google 侧期限；上一次为超时类错误时有前缀但没有 `（停在 …）`，为 `本服务首事件前期限 <DURATION> 到期: <上一次错误>`（`tools/diag_regen.sh` 把这两种旧文本分别按“本服务首事件前期限在换号退避中到期（上一次为码 4，旧版本文本）”（状态 504、没有首事件、耗时不小于 `REQUEST_TIMEOUT` 减 2 秒）与“尝试之间（退避等）”统计）。文件资源刷新（引用的文件在请求开始时刷新）时到期的不写这一行，`request.error` 为 `本服务首事件前期限 <DURATION> 到期（停在 文件资源刷新）: …`。
- 扣住期间（强制调用工具时生成服务扣住上游事件，见 [protocol.md](protocol.md) 的工具选择）：格式与首事件前相同，`阶段=扣住期间空闲`（上游连续 `REQUEST_TIMEOUT` 没有网络字节，也没有新的发送）或 `阶段=扣住期间总时长上限`，`期限` 为空闲期限或总时长上限，`停在=扣住上游事件`。扣住期间不受首事件前期限的固定时长约束；扣住的尝试以错误结束、换号再试后，首事件前期限顺延扣住的累计时长，之后到期的 `request.error` 带 `（扣住上游事件的 <DURATION> 不计入）`。
- 首事件后：`本服务期限截断 | 阶段=首事件后空闲 | 期限=<DURATION> | 已用时=<DURATION> | 最近事件=<KIND> | 推理=<N> | 正文=<N> | 网络字节=<N> | 最近网络=<DURATION>`，写在账户名下；总时长上限到期时 `阶段=总时长上限`、`期限` 为总时长上限（`long-` 自动续写与不带前缀的官网分段每开始一轮重新计算，整段到总时长上限的 6 倍时 `期限` 为这个绝对上限；只带 `full-` 时不重新计算；`long-`、`full-` 请求到期时只结束这一轮、保留已写内容按 `max_tokens` 结束并附 `provider_finish_reason`，写 `第 1 轮被本服务结束（…）` 或 `续写第 <N> 轮被本服务结束（…）`，不写这一行；不带前缀的官网分段从第二段起同样只结束这一段、写 `续写第 <N> 轮被本服务结束（…）`，不附 `provider_finish_reason`，见[自动续写与抗截断](#自动续写与抗截断long---full-)）；还没有收到网络字节时末尾只有 `网络字节=0`。`已用时` 从请求开始算，`推理`、`正文` 为首事件后收到的推理与正文事件数（模型名带 `-nothinking` 时推理事件在协议层丢弃，同样计数；Anthropic `thinking.type=disabled`、Gemini `includeThoughts=false` 时推理事件在本服务调用上游的一层就丢弃（Build 通道上游不返回），不计入 `推理`，Playground 通道的思考字节仍计入 `网络字节` 与 `最近网络`）。

请求随后以 `request.finished` 结束，`request.error` 分别为：

```text
本服务首事件前期限 5m0s 到期（停在 等待上游首事件）: context deadline exceeded
本服务首事件前期限 5m0s 到期: 排队 4m59.9s 后请求超时（最后原因=账号全部忙碌）: context deadline exceeded
本服务首事件前期限 5m0s 到期（停在 换号退避）: AI Studio GenerateContent 返回 HTTP 504、协议错误码 4: Deadline expired before operation could complete.
本服务首事件后空闲期限 5m0s 到期（已输出 推理=812 正文=40）: context deadline exceeded
本服务总时长上限 1h0m0s 到期（已输出 推理=812 正文=4033）: context deadline exceeded
本服务扣住期间空闲期限 5m0s 到期（生成服务扣住上游事件等待工具调用，上游没有动静）: context deadline exceeded
本服务扣住期间空闲期限 5m0s 到期（自动打开内置工具扣住思考，上游没有动静）: context deadline exceeded
本服务扣住期间空闲期限 15m0s 到期（非流式请求扣住输出到本次生成结束，上游没有动静）: context deadline exceeded
本服务首事件前期限 5m0s 到期（扣住上游事件的 3m12.5s 不计入）（停在 等待上游首事件）: context deadline exceeded
```

这些错误都只解包为 `context.DeadlineExceeded`：HTTP 状态记 504、状态为 `failed`，客户端收到的仍是 504 官方原句 `Deadline expired before operation could complete.`，不含“本服务”字样。停在 `换号退避`、`限流换号前等待` 的例外：解包为上一次尝试的错误，客户端收到的与没有前缀时相同（上一次为协议错误码 4 时同样是这句 504 官方原句，为上游 503、429 时为 503、429，为其他 5xx（如 500 INTERNAL）与断流时为 500），本服务前缀与上一次的错误原文只在请求日志与账本里。上游自己的期限是以 `AI Studio <方法> 返回 HTTP 504、协议错误码 4: …` 开头、不带这个前缀的错误，上游断流是 `AI Studio stream closed before finish`。排查记录（`/trace/`）的 `notes` 另记 `本服务首事件前期限到期: <错误>` 或 `本服务期限截断: <错误>`。

截断或丢弃首事件之后，服务读完这次尝试的事件流、确认上游 goroutine 退出后再释放租约；5 秒内没有结束时另写一条 WARN：首事件前为 `首事件到达时请求已结束，上游事件流未及时结束`，首事件后为 `本服务期限截断后上游事件流未及时结束`。

```text
WARN  service  本服务期限截断 | 阶段=首事件前 | 期限=5m0s | 已用时=5m0.001s | 停在=等待上游首事件 | 原因=context deadline exceeded
WARN  service  本服务期限截断 | 阶段=首事件前 | 期限=5m0s | 已用时=5m0s | 停在=- | 原因=排队 4m59.9s 后请求超时（最后原因=账号全部忙碌）: context deadline exceeded
WARN  service  本服务期限截断 | 阶段=首事件前 | 期限=5m0s | 已用时=5m0s | 停在=换号退避 | 原因=AI Studio GenerateContent 返回 HTTP 504、协议错误码 4: Deadline expired before operation could complete.
WARN  account@example.com  本服务期限截断 | 阶段=首事件后空闲 | 期限=5m0s | 已用时=9m12.408s | 最近事件=reasoning | 推理=812 | 正文=40 | 网络字节=1832210 | 最近网络=5m0.002s
WARN  account@example.com  本服务期限截断 | 阶段=总时长上限 | 期限=1h0m0s | 已用时=1h0m0s | 最近事件=text | 推理=812 | 正文=4033 | 网络字节=9921034 | 最近网络=180ms
WARN  account@example.com  上游首事件到达时请求已结束，不转发 | 原因=context deadline exceeded
WARN  account@example.com  终态后上游事件流 5m0s 内没有结束，结束转发 | 模型=gemini-3.7-flash | 网络字节=20480 | 最近网络=5m0.004s
```

`网络字节` 是当前账户尝试累计读取的上游响应体字节数，`最近网络` 是最近一次读取距日志时刻的时间。`网络字节=0` 表示响应体尚未产生数据；数值增长且 `最近网络` 较短，表示网络仍有数据进入、解码器尚未形成新的语义事件。

```text
WARN  account@example.com  请求准备等待 | 已等待=15s | 当前=等待上游响应头 | 模型=gemini-3.7-flash
INFO  account@example.com  请求准备结束 | 等待=47.755s | WAA=1.204s | 响应头=46.551s | 模型=gemini-3.7-flash
```

```text
WARN  account@example.com  上游首事件等待 | 已等待=15s | 模型=gemini-3.7-flash | 网络字节=0
INFO  account@example.com  上游首事件到达 | 等待=28.447s | 事件=reasoning | 模型=gemini-3.7-flash
```

```text
WARN  account@example.com  事件流停顿 | 模型=gemini-3.7-flash | 已等待=15s | 最近事件=reasoning | 推理=4 | 正文=0 | 网络字节=18240 | 最近网络=15.001s
INFO  account@example.com  事件流恢复 | 模型=gemini-3.7-flash | 停顿=1m31.208s | 当前事件=reasoning
```

流式公开协议在连续 10 秒没有语义事件时发送心跳，格式按协议不同。默认开启的数据型心跳（`STREAM_DATA_HEARTBEAT=true`）下，Gemini SSE（`alt=sse`）每次心跳都写一块空候选块（`responseId`、`modelVersion` 与本流其他块一致；上一块是思考时 part 为 `{"text":"","thought":true}`，搜索来源与引用块不改变这一判断），OpenAI Chat 写空 delta 块（`id`、`model`、`created` 与本流一致，`include_usage` 时同样带 `"usage":null`）。首个事件还没到就提交响应头时，提交时立刻再写一块（Gemini 为空候选块，OpenAI Chat 在 role 块之后写空 delta，把 role 块顶出落后一块转发的 new-api OpenAI 渠道）；首个事件已到时不写，快速返回的流里没有心跳块。官方 SDK 直连（`x-goog-api-client` 带 `google-genai-sdk/`、`genai-py/`、`genai-js/` 或 `gl-python/`）时 Gemini SSE 不写数据型心跳，与关闭时相同（直连不经过中转，换行就能保活，也不再多写一种 SDK 判为无效的块，见 [protocol.md](protocol.md)）：

```text
data: {"candidates":[{"content":{"parts":[{"text":""}],"role":"model"},"index":0}],"modelVersion":"gemini-3.8-flash","responseId":"resp_1"}

data: {"candidates":[{"content":{"parts":[{"text":"","thought":true}],"role":"model"},"index":0}],"modelVersion":"gemini-3.8-flash","responseId":"resp_1"}

data: {"choices":[{"delta":{},"finish_reason":null,"index":0}],"created":1700000000,"id":"chatcmpl_1","model":"gemini-3.8-flash","object":"chat.completion.chunk"}

```

new-api 等中转逐行读取上游 SSE，只转发 `data:` 行：空候选块被转成 `delta.content=""`（空思考为 `delta.reasoning_content=""`）的空增量写给它 OpenAI 格式的客户端，与它自己在流开头写的 role 块同形；没有 `finishReason` 不会被当成回复结束，也不带用量（Claude 格式的客户端经 new-api 时，第一块心跳让 new-api 写出 `message_start`，之后的空心跳块被丢弃）。new-api 在收到第一条 data 时记首字时间：首个事件晚于响应头等待时，它的首字时间与模型性能 TTFT 反映的是本服务提交响应头的时刻，真实首字时间看本服务请求日志的 `first_event_ms`。new-api 收到过 data（心跳块也算）后，流结束时没有带 token 的 `usageMetadata`（客户端断开、流被截断）就按估算的输入 token 计费，所以首个事件之前就断开的请求在 new-api 里不再计 0（见 [protocol.md](protocol.md)）。关闭数据型心跳时与原先一致，OpenAI Chat、OpenAI Responses 与 Gemini Interactions 发送 SSE 注释帧（Responses 与 Interactions 不论开关都发送注释帧：它们的事件都有官方语义，没有客户端会忽略的空数据事件；例外是 Responses 连续 30 秒没有写出事件时，那一次心跳改发 `response.in_progress`，中转会转发，见 [protocol.md](protocol.md) 的流式心跳表）：

```text
: ping

```

Anthropic 按官方格式发送 ping 事件（Anthropic SDK 识别并跳过，new-api 按官方事件转发）：

```text
event: ping
data: {"type":"ping"}

```

关闭数据型心跳时 Gemini `:streamGenerateContent` 在 SSE（`alt=sse`）与 JSON 数组两种格式下都只写一个空行（JSON 数组格式不论开关都是这样）：SSE 中的空行不构成事件，JSON 数组元素之间的空白不影响解析。google-genai Python SDK 会把 `: ping` 注释行当作 JSON 解析而报 `UnknownApiResponseError`，所以 Gemini 不用注释帧。

客户端把心跳作为连接存活信号，正文、推理和 usage 继续使用各协议的 `data` 或命名事件。Anthropic 在调用生成服务前发送起始事件；OpenAI Chat 与 Responses 在取得生成事件流后发送起始事件。

## 账户事件

HTTP `401`、协议 Code 16、Worker 启动时跳转登录页或签名 Cookie 失效会使用该 Chrome 导入账户保存的 OAuth/DBSC 材料续签 Cookie、重置 WAA Worker（`2/2 | 重置协议运行时` 之后关闭 Worker 的停止行带 `起因=认证续签`）并重放一次请求。续签先等待同账户其他请求结束，12 秒内没有结束时不再等待、继续续签（写 `账户认证续签 | 同账户其他请求 12s 内没有结束，不再等待`）；正在等同账户 Worker 启动结束的请求不算（它还没拿到 Worker，续签打断不了它）：冷启动时续签多半就在那次启动里，原先启动它的请求与等它的同账户请求互相等满 12 秒，现在立即续签，12 秒只作兜底。等待期间请求取消时放弃本次续签，记录 `账户认证续签放弃`。

```text
INFO  account@example.com  账户认证续签 | 1/2 | 刷新 Cookie
INFO  account@example.com  账户认证续签 | 2/2 | 重置协议运行时
INFO  account@example.com  账户认证续签完成 | 耗时=1.116s
ERROR account@example.com  账户认证续签失败 | 耗时=1.116s | 错误=<ERROR>
WARN  account@example.com  账户认证续签 | 同账户其他请求 12s 内没有结束，不再等待
WARN  account@example.com  账户认证续签放弃 | 错误=<ERROR>
```

HTTP `403` 与协议 Code 7 保留当前账户和模型的 `verified` 记录，不标记永久权限失败；没有文件绑定的生成请求对该账号该通道的这个模型写入冷却并记 `账号冷却 | 类型=无权限 | 范围=<模型或 build:模型> | 恢复=<时间> | 档位=<1..>`（30 分钟、6 小时、到太平洋时间次日零点，该通道上该模型成功一次即从头计；档位按通道随 403 登记写进 `.permission-denied.json`，重启与进程内重建后接着升档，见 `启动时恢复 403 冷却档位`）。上游要求验证账号（`Your account must be verified … verify-account`）的 403 不写这条阶梯冷却、不计入多模型连续 403 的自动暂停（`账号自动暂停`），按这个账户登记里要求验证的模型数处理：只有一个模型时写 `账号冷却 | 类型=单个模型需要验证 | 范围=<模型> | 通道=playground、build | 恢复=验证通过、认证文件更新或清除 403 记录（最迟 <RFC3339>）`（WARN；两个键都没写入时为 INFO `账号冷却未写入 | 类型=单个模型需要验证 | 范围=<模型> | 原因=<同账号取得租约更晚的请求已写回结果\|模型目录已更新…>`），不暂停整户、不释放 Worker；两个及以上模型时照旧先写这条阶梯冷却，再写 `账号暂停调度 | 原因=需要验证账号（verify-account）… | 恢复=… | 需要验证的模型=<模型>、<模型>`（WARN，整户暂停，释放 Worker；暂停没写入时为 INFO `账号暂停未写入 | 类型=需要验证账号 | 原因=…`，不再照写“账号暂停调度”）。管理页清除 403 记录解除整户暂停时写 `已清除 403 记录，解除需要验证账号的整户暂停，账户重新参与调度 | 来源=管理页清除 403 记录 | …`，解除单个模型的写 `已清除 403 记录，解除单个模型需要验证的暂停，该模型重新参与调度 | 来源=管理页清除 403 记录 | …`；账户通过验证（请求成功）时写 `账户已通过验证（请求成功），清除需要验证账号的 403 记录与冷却 | 模型=… | 冷却=<n>`。协议 Code 5、Worker 进程失败或 Worker 被替换时重建当前账户 Worker 并重放一次；其他可重试错误写入临时冷却。

```text
WARN  account@example.com  账号切换 | 模型=gemini-3.7-flash
                           原因: AI Studio GenerateContent 返回 HTTP 403、协议错误码 7: The caller does not have permission
```

同一账户 Build 与 Playground 是否共用某模型每日额度的判定每记录一次证据，`service` 写一行 `每日额度通道判定 | 模型=<MODEL> | 另一通道也达到限额=<N> | 另一通道仍可用=<N> | 结论=<VERDICT>`，结论为 `共用（达到每日限额时同时冷却两个通道）`、`独立（两个通道分别计算额度）` 或 `观察中`，结论变化的那次为 WARN、其余为 INFO。判定按账户真实权益分组：权益为 Ultra 的账户单独一组，这一行在模型后带 `权益=Ultra`（`每日额度通道判定 | 模型=<MODEL> | 权益=Ultra | ...`）；其余权益不带这个字段，`ULTRA_INCLUDE_PRO=true` 时并入 Ultra 号池的 Pro 账户同样不带。

账户页的 `Free`、`Pro`、`Ultra` 与 `Plus` 来自 `GetAiStudioBenefitTier`，始终是账户的真实权益：`PRO_POOL=false`、`ULTRA_INCLUDE_PRO=true` 时并入 Ultra 号池的 Pro 账户仍显示 `Pro`，另带“Ultra 号池”标记；`PRO_POOL=true` 时 Pro 账户属于 Pro 号池（权益与号池一致，不另加标记，账户页可按号池筛选）。Paid 模型先按权益和模型访问方式筛选，成功调用过目标模型的账户排在同模型未知账户之前。

管理端账户操作事件：

| 事件 | 结果 |
| --- | --- |
| `账户添加 | 1/2`、`2/2`、`账户添加完成` | 隔离登录、保存认证状态、同步模型目录 |
| `账户添加 | 账户已在号池中，没有重复添加 | 账户=<邮箱>`（WARN） | 浏览器里登录的是已有账户：接口返回 409 `account_exists`，不覆盖已有账户；管理页按该账户的状态提示（需要登录时重新登录、停用的先启用、其他状态不用再添加） |
| `账户登录 | 1/2`、`2/2`、`账户登录完成` | 更新当前账户认证材料与 Worker 实例 |
| `账户登录 | 沿用原有的 Chrome OAuth 续签材料` | 重新登录的状态没有 OAuth 续签材料、账户原有的有（Chrome 导入的账户），保存时沿用，之后遇到 401 仍能原地续签 |
| `账户已就地重新导入 | 来源=Chrome 重新导入 | 保留指纹、资源绑定与运行态 | 耗时=<d>` | Chrome 导入选中了已有账户：只替换 Cookie 与续签材料（见 [protocol.md](protocol.md)） |
| `账户验证`、`账户验证完成` | 验证 AI Studio、权益与实时目录 |
| `账户配置已更新`、`账户已删除` | 账户配置与运行对象已更新；只切换启用状态时 `账户配置已更新` 在写回 `account.json` 后立即写，不等账户上的请求 |
| `账户已停用 | 通过管理页或管理接口停用…`（WARN，来源为账户） | 启用改为停用；停用账户再次停用写 `停用账户记为手动停用，重启与认证文件更新后保持停用 | …`（INFO） |
| `账户停用完成 | 耗时=<d>` | 停用后的后台收尾结束：进行中的请求都已结束、Worker 已关闭（停止行带 `起因=停用`），`耗时` 含等请求结束；收尾期间又启用时不写 |
| `账户停用收尾失败 | 错误=…`（WARN） | 停用后的后台收尾（等请求结束后关闭 Worker、重建固定出口）出错；账户已停用，Worker 之后由不可调度登记释放 |
| `启动时载入的认证文件中有 <N> 个账户是设备绑定会话（带 __Secure-1PSIDRTS，…[；其中 <M> 个带 Chrome 续签材料，但只有 Windows 能原地续签][；另有 <K> 个带 Chrome 续签材料、可原地续签，不计入]） | 账户=<最多 5 个>[ 等 <N> 个]`（WARN，来源 `auth`） | 启动时（目录扫描导入时开头为 `导入时`，认证文件更新一批载入完时为 `认证文件更新时`）统计认证文件带 `__Secure-1PSIDRTS` 的账户：这类会话复制出来约 2 小时后失效，批量导入或批量覆盖认证文件的账户一起变成需要登录时看这一行。本服务 Chrome 导入、带续签材料的账户在能原地续签的平台（Windows）上不计入 `<N>` 与名单；提示语按平台给出（非 Windows 只提示浏览器登录）。只读 Cookie 名与续签材料的有无，不写任何值；全部可原地续签时不写 |
| `Chrome 就地重新导入失败 | 错误=…`（WARN，来源为账户） | Chrome 导入里一个已有账户没有重新导入（正忙、邮箱不一致、签发失败），记入接口返回的 `failed`，接着处理下一个 |
| `批量删除账户` | 批量删除接口（403 无权限账户的“一键删除”）一次请求的汇总，每个删除的账户另写一条 `账户已删除` |
| `账户模型目录同步完成` | 新目录已写入当前模型目录和账户调度状态 |
| `账户模型目录等待重试` | 当前同步失败，运行期重试继续处理 |

### 重新上传认证文件

已有账户的 `storage-state.json` 被覆盖（或 Chrome 重新导入已有账户）后的处理（见 README“账户停用原因与认证文件更新”），来源除注明外为 `auth`；只写账户 ID 与原因，不写 Cookie 值：

| 日志 | 含义 |
| --- | --- |
| `检测到新的认证文件，已重新载入并恢复调度 \| 账户=<ID>` | 需要登录的账户换上了内容不同的文件：清除旧判定、标为就绪、同步一次模型目录 |
| `检测到认证文件更新，已载入新的登录 Cookie \| 账户=<ID>`（停用账户另带 `；账户是手动停用的，保持停用` 或写 `…并启用账户（没有手动停用记录）`） | 其他状态的账户换上了内容不同的文件 |
| `Chrome 重新导入，已载入新的登录 Cookie 并启用账户（没有手动停用记录） \| 账户=<ID>` | Chrome 就地重新导入自动停用（没有手动停用记录）的账户：按默认启用，随后加入队列验证 |
| `认证文件已重新上传，内容与当前登录状态相同；账户处于失效状态，按重新上传处理（清除旧判定、重新认证并验证） \| 账户=<ID> \| 状态=<需要登录\|自动停用\|组织停用等\|403 无权限\|403 无权限冷却\|需要验证账号（整户暂停）\|单个模型需要验证\|疑似登录失效\|需要登录（重启前已判定）\|停放的疑似（重启前判定需要登录）>` | 处于失效状态的账户被原样重新上传（文件被重新写入、修改时间变新，内容与当前登录状态相同）；`需要登录（重启前已判定）` 为停用账户挂着的需要重新登录记录，`停放的疑似（重启前判定需要登录）` 为停放的疑似记录（状态就绪的账户同样按失效状态处理：原样重新上传会清除记录、重新认证并加入验证，见[需要登录记录与重启](#需要登录记录与重启)）；随后一行为 `认证文件已重新上传（内容与当前登录状态相同），已清除旧判定并恢复调度\|并重新认证`（停用账户为 `…已清除旧判定；账户是手动停用的，保持停用`） |
| `认证文件已更新，但内容与当前登录状态相同，未重新认证 \| 账户=<ID> \| 状态=正常\|手动停用 \| …` | 本来就正常的账户（或只是手动停用的账户）原样重新上传，不重新认证，面板计入“认证文件未变化”；每次外部重新写入写一行 |
| `认证文件内容有变化，但登录签名 Cookie 没变（同一会话重新导出，或共用账户目录的其他进程回写）；账户状态正常，未重新载入、未重新验证 \| 账户=<ID> \| …` | 状态正常的启用账户换上了登录签名没变的文件，按原口径不重新载入，面板计入“登录未变、未重新载入”；同一账户每小时最多一行 |
| `认证文件只多了或换了 Google 轮换的 Cookie、AI Studio 的 localStorage\|只是 Google 轮换的 Cookie 或 AI Studio 的 localStorage 比当前登录状态旧，其余与当前登录状态相同，也不是本服务读入或写过的那一份：按共用账户目录的其他进程回写处理，未清除旧判定、未重新认证 \| 账户=<ID> \| 状态=<失效类状态> \| …` | 失效账户的文件只差轮换 Cookie 与 localStorage：与另一个进程的回写分不开，不按重新上传处理；确实是重新上传（同一会话重新导出、重启后原样上传最初那份）时点“验证”。同一账户每小时最多一行（面板“未按重新上传处理”同样每小时最多计一次），健康账户不写 |
| `认证文件被重新写入，但内容与本服务上次读入或写入的相同、修改时间没有变新，按原来的文件处理，未重新认证 \| 账户=<ID> \| 状态=<失效类状态> \| …` | 失效账户的文件被原样重新写入、修改时间却变早（上传工具保留了原文件的修改时间）：按本服务自己的文件处理，面板计入“未按重新上传处理”；提示关闭保留时间戳、上传后 touch 或点“验证” |
| `认证文件在载入前又被替换（检测之后又上传了新的文件，或在管理页重新登录、续签），这次不写回，下一轮扫描按新的文件重新检查 \| 账户=<ID>` | 排队等载入期间（或等账户空闲期间）又上传了新文件，或在管理页重新登录、Chrome 重新导入、续签了（认证代际变了）：这次不写回（原先会把之前的内容写回、覆盖新文件），下一轮扫描等新文件稳定后重新检查。等账户空闲期间本服务自己把旧浏览器的 Cookie 写回了文件（认证代际没变）不算，照样写回检测时读到的新文件 |
| `检测到认证文件更新 \| 本轮新增 <N> 个 \| 等待载入 <M> 个 \| 后台每轮扫描（约 10 秒）最多载入 40 个，载入前账户列表仍显示原来的状态` | 一轮扫描新检测到的认证文件更新超过 40 个（批量重新上传）时写一行；没载入的计入面板“等待载入” |
| `重新载入认证文件失败 \| 账户=<ID> \| 错误=…`（WARN） | 新文件读不出来或缺登录签名 Cookie；需要登录的账户的原因改为 `新的认证文件无法读取：…` 或 `新的认证文件无法用于 AI Studio：…`（只含 Cookie 名） |
| `认证文件更新后自动验证 \| 已加入队列\|已在队列中，按新的认证文件验证\|已在本批中、尚未开始验证，按新的认证文件验证\|正在验证，结束后按新的认证文件再验证一次 \| 账户=<ID> \| 来源=认证文件更新\|认证文件重新上传（内容相同）\|Chrome 重新导入\|服务停止期间重新上传` | 载入后仍是启用的账户加入新账户自动处理队列（不管之前有没有处理记录，立即开批）；已取进本批、还没开始验证的只更新加入时间（验证用的就是新文件，不重复验证） |
| `认证文件更新后自动验证 \| 自动验证已关闭，只重新载入 \| 账户=<ID> \| 来源=…` | 面板关闭了自动验证：只重新载入，结果记为“已重新载入，未验证” |
| `认证文件更新后自动验证开始 \| 本批=<N> \| …`、`认证文件更新后自动验证完成 \| 已启用=… \| 耗时=…` | 本批全是重新上传的账户时开始与完成两行的开头；混有新账户时照原句（`新账户自动处理开始\|完成`），在开始行末尾、完成行的耗时之前追加 ` \| 其中认证文件更新=<M>`；没有重新上传的与原来逐字相同 |
| `认证文件更新后自动验证 \| 通过，恢复调度`、`… \| 验证未通过，账户需要重新登录 \| 原因=…`、`认证文件更新后自动验证暂缓 \| 原因=IP 池固定端口暂停使用 \| …`、`认证文件更新后自动验证出错，2m0s 后重试 \| …`（来源为账户） | 与新账户自动处理的同名日志相同，只是开头换成 `认证文件更新后自动验证`。载入新文件时账户已经恢复调度，`通过，恢复调度` 只表示这次验证通过；未通过的这时才标回需要登录 |
| `认证文件更新后 \| 重新上传后：<结果> \| 账户=<ID>[ \| 原因=…][ \| 来源=…]`（结果为已恢复、跳过、已重新载入，未验证时 INFO，其余 WARN） | 每个账户重新上传后的最终结果：`已恢复`（验证通过）、`仍需登录`（验证未通过，原因为这次验证的）、`仍需验证`（排队期间或验证通过后 24 小时内又返回需要验证账号的 403，来源=`验证通过后的请求`）、`仍有 403`（同上，普通 403）、`仍受限`（组织停用或受限）、`跳过（手动停用）`、`跳过`（原因=`账户仍是停用（按默认启用未成功），未验证` 等）、`已重新载入，未验证`、`验证出错`（重试用完）；面板“最近处理”与顶部“重新上传后”的计数同口径（这些账户不计入“已启用、验证通过”等处理结果）。结果是仍需登录、仍需验证、仍有 403、仍受限或验证出错的账户之后在管理页验证通过或重新登录成功时，改记为 `已恢复`（原因=`管理页验证通过`\|`管理页重新登录成功`，来源=`管理页`）。来源=`上一份认证文件（已按新的重新排队）` 的是验证开始后又重新上传、这次结果属于上一份文件：只写最近处理不写处理记录，随后按新文件再验证一次 |
| `新账户自动处理 \| 重新加入队列 <N> 个账户：服务停止期间新增 <a> 个、“处理现有停用账户”加入、尚未处理完的 <b> 个（仍按当时的要求处理）、认证文件更新后待验证的 <c> 个` | 重启时有没验证完的重新上传账户（`.onboarding.json` 的 `reauth`），放回队列仍按重新上传的验证处理；只列出不为 0 的项。没有重新上传的账户时与原来逐字相同（`发现服务停止期间新增的账户 N 个，已加入队列`，或“处理现有停用账户”的那一句） |
| `服务停止期间认证文件已重新上传，已清除旧判定，加入验证 \| 账户=<ID> \| 状态=<失效类状态>` | 启动时对照上次正常关闭时写下的认证文件记录（`runtime/model-catalogs/auth-files.json`，关闭时在冻结认证文件写入之后写出：之后还在收尾的请求的写回不落盘，不会被当成这里的重新写入，见[关闭时的写出顺序](#关闭时的写出顺序)），失效账户的文件在服务停止期间被重新写入（内容变了或逐字节相同）：清除这个账户的旧判定并加入验证队列（来源=`服务停止期间重新上传`）；启动对账按登录签名清除了 403 或组织停用登记的账户同样写这一行（状态=`403 无权限或组织停用（登录签名与登记时不同，启动对账已清除登记）`），没有记录时也一样 |
| `服务停止期间认证文件被重新写入，但只差 Google 轮换的 Cookie 或 AI Studio 的 localStorage：按共用账户目录的其他进程回写处理，未清除旧判定、未重新认证 \| 账户=<ID> \| 状态=<失效类状态> \| …` | 同上，但失效账户的文件只差轮换 Cookie 与 localStorage：不按重新上传处理，面板计入“未按重新上传处理” |
| `启动时对照认证文件 \| 服务停止期间重新上传、按重新上传处理 <a> 个 \| 状态正常换了登录、加入验证 <b> 个 \| 状态正常内容相同 <c> 个 \| 状态正常登录签名没变 <d> 个 \| 失效账户只差轮换 Cookie 或 localStorage <e> 个` | 启动时对照的汇总，都为 0 时不写；状态正常、内容相同或登录签名没变的只计入面板“认证文件未变化”“登录未变、未重新载入”，不逐个写 |
| `认证文件状态记录写入失败，下次启动不对照服务停止期间重新上传的认证文件 \| 错误=…`、`认证文件状态记录删除失败 \| 错误=…`、`认证文件状态记录损坏或版本不符，这次启动不对照服务停止期间重新上传的认证文件`（WARN，来源 `service`） | 记录写不出、读后删不掉（删不掉时进程被强杀后下次启动可能用到过时的记录）或损坏；进程被强杀、断电后（以及进程内重建生成服务时）没有记录，启动时不对照，不写日志：这时 403 无权限、组织停用与需要登录记录都只在登录签名变了时解除 |

批量删除接口每次请求结束写一行 `批量删除账户 | 删除=<N> | 不存在=<N> | 失败=<N> | 剩余=<N>`：`删除` 为本次删除的账户数，`不存在` 为号池里已经没有的账户数（只清除它的 403 记录），`失败` 为没有删掉的账户数（多半是一直在处理请求、等不到空闲，即 `account_busy`），`剩余` 为号池里还有、超过单次上限 500 本次没有处理的账户数（单次上限只计号池里还有的账户，已经没有的计入 `不存在`，不占名额，也不计入 `剩余`）。

资源与 `scope`（状态记录范围）事件：

| 事件 | 语义 |
| --- | --- |
| `文件引用复制` | Drive file 已临时复制到本次目标账户 |
| `内联附件处理完成` | `内联附件处理完成 \| 附件=<N> \| 原始=<B>B \| 耗时=<d>[ \| 换token=<d> \| 上传=<d> \| 绑定=<d>]`（INFO）：本次请求的附件数量、原始字节数与处理耗时：附件已上传为临时 Drive 文件（Build 通道直接携带附件，同样写这一行）。附件真的上传过时末尾另有三项分项耗时：`换token` 为换 Drive token（`GenerateAccessToken`），`上传` 为全部附件并发上传到全部返回，`绑定` 为把上传的文件绑定到账户、写回账户状态（各项精确到毫秒，不到 0.5ms 写 `0s`）；`耗时` 为整段处理，三项都包含在内。Build 通道没有上传，不带这三项。查看上传主要慢在哪一步：`grep -h "内联附件处理完成" logs/aistudio2api.log.1 logs/aistudio2api.log \| grep "换token=" \| tail -20` |
| `Drive 未授权，附件改为内联` | `Drive 未授权，附件改为内联 \| 附件=<N> \| 原始=<B>B \| 耗时=<d>`（INFO）：Playground 通道上账号没有 Drive 授权（`GenerateAccessToken` 返回 401 / 协议错误码 16，或 24 小时内记着它返回过，这时不换 token、耗时接近 0），附件随生成请求内联发送，不冷却、不换号（Interaction 模型的视频与不能内联的图片不能内联：不写这一行，改写 `账号没有 Drive 授权，Omni 的视频（及不能内联的图片）无法发送…` 并换号；PNG、JPEG、WebP 等能内联的图片本来就按官网内联发送、不经上传，见上文）；同账号 10 分钟最多一行，走独立的控制台队列（`logDurable`），普通日志挤满控制台队列时也不丢。写这一行时不写 `内联附件处理完成`，诊断按开头分开计数 |
| `Drive 空间已满，附件改为内联` | `Drive 空间已满，附件改为内联 \| 附件=<N> \| 原始=<B>B \| 耗时=<d>`（INFO）：与上一行相同，只是原因为账号的 Drive 存储空间已满（Drive 上传返回 403 `storageQuotaExceeded`，或 24 小时内记着它返回过，这时不换 token、不上传）；附件随生成请求内联发送，不冷却、不换号，Drive 的 403 不计入 403 自动暂停。Interaction 模型的视频与不能内联的图片改写 `账号 Drive 空间已满，Omni 的视频（及不能内联的图片）无法发送…` 并换号。与 `Drive 未授权` 共用同账号 10 分钟一行的限频 |
| `临时文件清理失败` | 本次请求的临时 Drive 文件回收失败，原始错误保留（`DriveDelete` 返回 404 时按文件已删除处理、照常解绑，不写这一行；失败的尝试里回收副本的错误照旧并进这次的错误，但不参与是否换号的判断） |
| `转录账号切换` | 转录生成阶段在首个结果前切换候选 |
| `Bidi 账号切换` | Live/Robotics setup 阶段切换候选 |

较晚返回的认证结果只有在 `authGeneration` 和 `checkedAt` 均匹配当前账户时才应用；较晚返回的模型成功或冷却结果只有在 `modelAccessGeneration` 和 `checked_at` 均匹配当前模型目录时才应用。日志记录实际应用到当前状态的变更和持久化错误。

### 账号资料与家庭组

资料与家庭组页（见 README“账号资料与家庭组”）的写操作在生效后写一行，来源一律为 `auth`；只写计数、模式与字段名，**不写邮箱、来源文件名、密码、2FA 密钥、验证码与备注**。预览（`dry_run`）、取出（`reveal`，每次点复制都会调用）、冲突（409 `vault_conflict`）与可疑提示未核对（409 `vault_suspect_unacked`）只返回给页面，不写日志。启动与装配阶段不打开这两个文件，一行都不写；第一次调用管理接口时才读盘，读到正常文件或文件不存在也不写。管理页一打开就会拉一次（侧栏的家庭组到期提示要用），所以文件出错时下面的 WARN 在打开管理页时就会写出，不必等进资料页。

```text
INFO  auth  账号资料导入 | 模式=合并 | 行=720 | 新增=500 | 更新=150 | 未变化=40 | 无法识别=15 | 重复行=4 | 覆盖已有=密码 12、2FA 3 | 已核对可疑提示=否
INFO  auth  账号资料已修改 | 新建=否 | 修改=辅助邮箱 | 清空=备注
INFO  auth  账号资料已删除 | 删除=2 | 不存在=0
INFO  auth  账号资料导出 | 条数=3 | 不存在=0 | 含备注=是 | Tab 分隔=1 | 不能完全还原=0
INFO  auth  家庭组录入 | 模式=按块 | 块=12 | 新建=5 | 替换成员=1 | 换主=0 | 未变化=2 | 拒绝=3 | 无法识别=1 | 移动邮箱=6 | 移出=3 | 自动解散=1
INFO  auth  家庭组已新建 | 成员=3 | 移动邮箱=0 | 自动解散=0
INFO  auth  家庭组已修改 | 新增成员=1 | 移出成员=1 | 换主=否 | 改名=是 | 改色=否 | 改到期=否 | 移动邮箱=1 | 自动解散=0
INFO  auth  家庭组已解散 | 成员=6
WARN  auth  账号资料文件无法读取，已停止写入以免覆盖 | 文件=<路径> | 原因=JSON 格式错误（第 N 字节附近） | 备份=<路径>.bak（2026-11-26 04:19:45） | 快照=6 份
WARN  auth  家庭组文件不见了，但还有备份，已停止写入以免覆盖备份 | 文件=<路径> | 备份=<路径>.bak（12 条，2026-11-26 04:19:45） | 快照=1 份
```

| 日志 | 级别 | 何时 |
| --- | --- | --- |
| `账号资料导入 \| 模式=<合并\|只补空字段> \| 行= \| 新增= \| 更新= \| 未变化= \| 无法识别= \| 重复行= \| 覆盖已有=<密码 N、辅助邮箱 N、2FA N、备注 N 或 -> \| 已核对可疑提示=<是\|否>` | INFO | 确认导入后（即使全部未变化）；`行` 为各来源的总行数（含空行与注释，与预览里“共 N 行”相同；文本末尾的换行不另算一行），覆盖只列不为 0 的字段；“已核对可疑提示”只在这一批确实有“格式可能错位”的提示时写“是” |
| `账号资料已修改 \| 新建=<是\|否> \| 修改=<密码、辅助邮箱、2FA、备注 或 -> \| 清空=<… 或 ->` | INFO | 编辑框保存且有变化（含新增资料） |
| `账号资料已删除 \| 删除=<N> \| 不存在=<N>` | INFO | 删除（单条或批量，每批一行） |
| `账号资料导出 \| 条数=<N> \| 不存在=<N> \| 含备注=<是\|否> \| Tab 分隔=<N> \| 不能完全还原=<N>` | INFO | 导出 TXT、资料页“复制选中（整行）”与账户页“复制选中的账号资料”（都走导出接口，每批一行） |
| `家庭组录入 \| 模式=<按块\|每行一组> \| 块= \| 新建= \| 替换成员= \| 换主= \| 未变化= \| 拒绝= \| 无法识别= \| 移动邮箱= \| 移出= \| 自动解散=` | INFO | 确认录入后 |
| `家庭组已新建 \| 成员=<总人数> \| 移动邮箱=<N> \| 自动解散=<N>` | INFO | 新建家庭组生效（`成员` 为主邮箱 + 成员的总人数） |
| `家庭组已修改 \| 新增成员= \| 移出成员= \| 换主=<是\|否> \| 改名=<是\|否> \| 改色=<是\|否> \| 改到期=<是\|否> \| 移动邮箱= \| 自动解散=` | INFO | 编辑家庭组生效（含设为主邮箱、移出成员，以及改到期日：编辑框里填写或清除、“已续费”、“不再续费”；什么都没变不写）；到期日本身不写进日志，只写“改到期=是/否” |
| `家庭组已解散 \| 成员=<总人数>` | INFO | 解散（含移出最后一个成员） |
| `账号资料从空开始 \| 原备份=<已移到 snapshots/…\|没有>`、`家庭组从空开始 \| …` | INFO | 主文件缺失而有备份时点了“从空开始” |
| `账号资料文件已恢复可读 \| 文件=<路径>`、`家庭组文件已恢复可读 \| 文件=<路径>` | INFO | 出错的文件修好（或备份复制回来）后第一次读到时 |
| `账号资料文件无法读取，已停止写入以免覆盖 \| 文件=<路径> \| 原因=<JSON 格式错误（第 N 字节附近）\|有重复的键（第 N 字节附近）\|版本 N 不认识\|读取失败\|第 N 条记录不合法…> \| 备份=<<路径>.bak（修改时间）\|没有> \| 快照=<N> 份` | WARN | 主文件损坏或读不出：不覆盖、不改名，这个文件停止写入；同一文件状态只写一次；家庭组文件开头为 `家庭组文件无法读取，…` |
| `账号资料文件不见了，但还有备份，已停止写入以免覆盖备份 \| 文件=<路径> \| 备份=<<路径>.bak（N 条，修改时间）\|<路径>.bak（读不出来，修改时间）\|没有> \| 快照=<N> 份` | WARN | 主文件缺失而 `.bak` 或快照还在（只有快照时 `备份=没有`，快照份数只在 `快照=` 里）；同一状态只写一次；家庭组同理，开头为 `家庭组文件不见了，…` |
| `账号资料写入失败 \| 文件=<路径> \| 错误=<系统错误>`、`家庭组写入失败 \| …` | WARN | 写快照、`.bak` 或主文件失败（路径说明是哪一个），这次操作不生效、旧数据不变 |

三种 WARN 走持久队列（与其他必须留下的运行日志一样，不因日志缓冲满而丢弃）。所有行都会经管理事件流推送到页面，因此只含计数与路径；没有新的事件类型。

### 额度冷却日志

生成请求遇到额度 429 时按冷却类型写入冷却，并在执行账号名下记一行：

- 写入时 WARN `账号冷却 | 类型=<类型> | 范围=<范围> | 恢复=<RFC3339>[ | 上限=<N>][ | 指标=<METRIC>][ | 模型=<QUOTA_MODEL>][ | 详情类型=<TYPES>][ | 已输出内容后]`。
  - `类型` 为 `每日限额`、`分钟限额` 或 `限流`（没有额度周期信息的 429：上游给出恢复时间时冷却到那时，账号全局的冷却 30 秒，文件复制、附件上传返回的只冷却本通道 30 秒，其余按连续次数逐级冷却，见下）。只按这次尝试本身的错误判断：生成失败后删除临时 Drive 副本返回的 429、403 照旧并入请求的错误，但不写冷却。
  - `范围` 为 `全局`（账号全局 `*` 冷却，例如按账号计的分钟限额 `GeneratePerMinutePerProjectPerUser`，冻结这个账号的所有模型与两个通道到窗口结束）、模型 ID（Playground）或 `build:<模型>`。
  - 恢复时间依次取上游 RetryInfo、错误文案里的 `retry in <时长>`（如 `Please retry in 16h6m4.716518794s.`，超过 24 小时按 24 小时）与 HTTP `Retry-After` 中第一个有的；每日限额取它与太平洋时间次日零点中较晚的一个，分钟限额与 `限流` 以它为准。冷却到太平洋时间次日零点时（每日限额没有更晚的 `retry in`），`恢复` 按太平洋时区输出，例如 `2026-10-23T00:00:00-07:00`（冬令时为 `-08:00`）。
  - 三种常见额度 429 的识别结果：free 账号的每日限额（文案 `You exceeded your current quota …`，详情只有 GeminiApiErrorDetails，文案带 `Please retry in <时长>`）记 `类型=每日限额`、范围为请求的模型，`上限=10 | 指标=generate_requests_per_model_per_user | 模型=gemini-3.1-pro`，`恢复` 为太平洋时间次日零点与 `retry in` 中较晚的一个；pro/ultra 账号的每日限额（文案 `You've reached your usage limit …`，详情同上、没有恢复时间）记 `类型=每日限额`、`上限=50`，冷却到太平洋时间次日零点；pro/ultra 账号每分钟 12 次的限额（ErrorInfo `GeneratePerMinutePerProjectPerUser`）记 `类型=分钟限额 | 范围=全局 | … | 上限=12 | 指标=generate_requests_global`。每日限额按模型冷却，再按两个通道的共用判定决定是否同步冷却另一通道（见上文账户事件里的 `每日额度通道判定`：已判定共用时同步冷却，观察中时同账号另一通道先再试一次）。
  - `上限` 为上游给出的限额值：ErrorInfo 的 `quota_limit_value`（如 `12`），或 QuotaFailure、GeminiApiErrorDetails 违规项的 `quota_value`（如 `10`、`50`）；`指标` 为 `quota_metric` 去掉服务名前缀（`alkalimakersuite-pa.googleapis.com/generate_requests_global` 记为 `generate_requests_global`）；`模型` 为违规项维度里的 `model`，即上游计额度用的模型（如 `gemini-3.1-pro`，可能与请求的模型名如 `gemini-3.1-pro-preview` 不同）。上游没给时不写，三者只用来核实各档位、各模型的真实上限。
  - `详情类型` 只在没有 `指标` 时写：状态 details 里出现过的全部类型（去掉 `type.googleapis.com/` 前缀，按出现顺序去重，逗号分隔，含没有解析的类型），用来核实裸 429 带了哪些详情；状态没有 details 时不写。
  - `已输出内容后` 表示流已经输出内容后才遇到这次 429；`函数调用之后` 表示已交出函数调用之后上游以这次 429 结束（请求按正常完成交给客户端），同样按流内错误处理。
  - 每日限额且该模型已判定两个通道共用额度时，另一通道的同步冷却另记 `账号冷却 | 类型=每日限额 | 范围=<另一通道> | 恢复=<RFC3339> | 与另一通道共用额度，同步冷却`，不带上限、指标与模型。
- 没有写入时 INFO `账号冷却未写入 | 类型=<类型> | 范围=<范围> | 恢复=<RFC3339>[ | 上限=<N>][ | 指标=<METRIC>][ | 模型=<QUOTA_MODEL>][ | 详情类型=<TYPES>] | 原因=<原因>[ | 已输出内容后]`。`原因` 为 `同账号取得租约更晚的请求已写回结果`（该作用域已有不早于本次租约的记录，例如同账号更晚取得租约的请求已经成功或已写入冷却）、`模型目录已更新，旧租约的结果不再写回`，或 `已有相同或更晚的冷却，保留原冷却`（该作用域已有仍生效且不早于本次的冷却，例如同账号并发请求刚写入的逐级冷却：不缩短，只推进检查时间，这时 `恢复` 为保留的冷却的恢复时间；恢复时间相同的同样保留，例如同账号并发请求都被每日限额拒绝、恢复时间都是太平洋时间次日零点，第二次不再写 `账号冷却` WARN、不再登记淘汰、不再同步另一通道，参照上游 Mag1cFall/AIStudio2API ea74f2f；旧版本这里写 `已有更晚的冷却，保留原冷却`，恢复时间相同时照样重写并再写一行 WARN）。这时不登记淘汰、不做通道共用额度的学习，请求照常按已冷却换号。
- 生成请求本身返回的、没有额度周期信息、上游也没给恢复时间的非全局限流 429（裸 `Quota exceeded` 等）按连续次数逐级冷却，这一行在上限、指标、模型、详情类型之后另带档位：WARN `账号冷却 | 类型=限流 | 范围=<模型或 build:模型> | 恢复=<RFC3339>[ | 上限=<N>][ | 指标=<METRIC>][ | 模型=<QUOTA_MODEL>][ | 详情类型=<TYPES>] | 连续限流=第 <N> 档[ | 同步=两个通道][ | 号池级限流不升档][ | 已输出内容后]`。
  - `连续限流` 为写入后的档位，第 1 档也写：第 1～4 档冷却 30 秒、5 分钟、30 分钟、2 小时，第 5 档冷却到太平洋时间次日零点，每档都不超过次日零点。同一账号同一模型（两个通道共用时共用一份）冷却到期后再次失败才升一档；冷却写入前就已发出的请求、同一请求换通道再试，以及带 `号池级限流不升档` 或 `已输出内容后` 的这一次不升档，冷却续到本档到期与第 1 档时长中较晚的一个。
  - `恢复` 为本通道实际生效的恢复时间：该键已有更晚的冷却时保留它，不缩短。
  - `同步=两个通道` 表示另一个启用通道同步冷却（该通道已有更晚的冷却时保留它），不另写一行：两个通道没有判定为独立额度（每日额度通道判定为共用、观察中或没有记录）时共用一份档位；另一通道已有不早于本次租约的记录，或另一通道没有启用时不带这个字段。
  - `号池级限流不升档` 表示这次判定为号池级限流（见下），档位不变；`已输出内容后`、`函数调用之后` 表示流已经输出内容后才遇到这次 429，同样不升档。
  - 没有写入时照常记 INFO `账号冷却未写入 | 类型=限流 | 范围=<范围> | 恢复=<RFC3339>[ | 上限=<N>][ | 指标=<METRIC>][ | 模型=<QUOTA_MODEL>][ | 详情类型=<TYPES>] | 原因=<原因>[ | 已输出内容后]`，`恢复` 为第 1 档的恢复时间，档位不变。
- 档位清零：该账号在某个通道上生成成功（收到结束事件）、这次成功能清的档位此前到第 2 档以上时，在账号名下记 INFO `限流档位清零 | 范围=<模型或 build:模型> | 此前连续=第 <N> 档`，`范围` 为成功的通道（Build 为 `build:<模型>`），`此前连续` 为被清档位中的最高档。清两个通道共用的一份与这个通道自己的一份，只在这次成功的租约晚于档位最近一次失败的租约时清；从第 1 档清零不写，跨过太平洋时间零点作废的档位不写，重启后档位从第 1 档起（档位只在内存中）也不写。
- 号池级限流：同一号池 10 分钟内至少 5 个不同账号对同一模型逐级限流、这段时间该模型在号池里又没有任何成功时，`service` 记 WARN `号池级限流 | 模型=<MODEL>[ | 号池=<号池>] | 号池内 10 分钟内至少 5 个账号返回限流且没有成功，不升级冷却`，同一号池同一模型每 10 分钟最多一条；判定成立期间的冷却都带 `号池级限流不升档`。`号池` 为请求的号池：`/ultra` 请求为 `Ultra 号池`，普通路径在 `ULTRA_EXCLUSIVE=true` 时为 `普通号池`，不限号池（`ULTRA_EXCLUSIVE=false`）时不写。号池内该模型有一次请求成功即清空判定。
- 额度 429 详情未识别：额度 429 带着 GeminiApiErrorDetails（AI Studio 网页后端的私有详情）、冷却日志却没有 `指标`（带 `详情类型=`）时（布局与已知的每日限额样本不同：没有从中解析出违规项，或违规项只有限额名、维度而没有指标；冷却只能按文案判断，裸 `Quota exceeded` 按裸限流逐级兜底），在上面的冷却日志（写入或未写入）之后于执行账号名下记 INFO `额度 429 详情未识别 | 类型=<TYPE> | 文案=<MESSAGE> | 原文=<RAW> | 请把这一行发给开发者`（进入独立的小队列、优先写出，普通日志占满控制台队列时也不丢：这时它在文件里可能先于还在队列里的冷却日志出现，按 `time` 字段仍在其后；前面那条冷却日志本身也可能已被丢弃，只剩这一行）。日志里出现这一行时请把整行发给开发者，据此扩展解析；`bash tools/diag_busy.sh` 在第 3 段列出窗口内的这些行。
  - `类型` 为这个详情的类型（去掉 `type.googleapis.com/` 前缀）；`文案` 为上游错误文案，压成一行（连续空白合成一个空格），超过 200 字截断并加 `…`；`原文` 为该详情值的原样 JSON（压缩掉空白，不改内容，来自上游），超过 1200 字节按 UTF-8 边界截断并注明 `…（已截断，共 <N> 字节）`。同一个 429 带多个这样的详情时写第一个没有解析出违规项的，都解析出违规项（没有指标）时写第一个；任何详情（含 ErrorInfo、QuotaFailure）解析出指标时不写。
  - 同一种详情（`类型` 加 `文案`，文案里的连续数字不计，只差 project_number、retry 时长等数字的算同一种，日志照原样写文案）10 分钟内最多一条，不论来自哪个账号；最多同时记 64 种，满时先清掉过期的，仍满时这一种先不写、不挤掉其他种；此后 10 分钟内已记下的种类过期后再来也不写、不续期，把名额留给这一种，所以它隔不到 10 分钟又来时，等最早的一种过期（最晚 10 分钟）后再来就写（同时被拒的不止一种时按到来先后），任意 10 分钟最多 64 行。文件复制、附件上传阶段与已输出内容后的额度 429 同样写。这一行不影响冷却的分类与档位。

```text
WARN  account@example.com  账号冷却 | 类型=分钟限额 | 范围=全局 | 恢复=2026-10-21T21:03:19+08:00 | 上限=12 | 指标=generate_requests_global
INFO  account@example.com  账号冷却未写入 | 类型=分钟限额 | 范围=全局 | 恢复=2026-10-21T21:03:19+08:00 | 上限=12 | 指标=generate_requests_global | 原因=同账号取得租约更晚的请求已写回结果
WARN  free@example.com  账号冷却 | 类型=每日限额 | 范围=gemini-3.1-pro-preview | 恢复=2026-10-23T16:05:04+08:00 | 上限=10 | 指标=generate_requests_per_model_per_user | 模型=gemini-3.1-pro
WARN  pro@example.com  账号冷却 | 类型=每日限额 | 范围=gemini-3.1-pro-preview | 恢复=2026-10-23T00:00:00-07:00 | 上限=50 | 指标=generate_requests_per_model_per_user | 模型=gemini-3.1-pro
WARN  pro@example.com  账号冷却 | 类型=每日限额 | 范围=build:gemini-3.1-pro-preview | 恢复=2026-10-23T00:00:00-07:00 | 与另一通道共用额度，同步冷却
WARN  account4@example.com  账号冷却 | 类型=限流 | 范围=<MODEL> | 恢复=2026-10-21T21:03:49+08:00 | 详情类型=google.rpc.Help | 连续限流=第 1 档 | 同步=两个通道
WARN  account@example.com  账号冷却 | 类型=限流 | 范围=<MODEL> | 恢复=2026-10-21T21:08:19+08:00 | 连续限流=第 2 档 | 同步=两个通道
WARN  account@example.com  账号冷却 | 类型=限流 | 范围=build:<MODEL> | 恢复=2026-10-21T21:38:21+08:00 | 连续限流=第 3 档 | 同步=两个通道
INFO  account2@example.com  限流档位清零 | 范围=<MODEL> | 此前连续=第 2 档
WARN  account3@example.com  账号冷却 | 类型=限流 | 范围=<MODEL> | 恢复=2026-10-21T21:03:49+08:00 | 连续限流=第 1 档 | 号池级限流不升档
WARN  service  号池级限流 | 模型=<MODEL> | 号池=普通号池 | 号池内 10 分钟内至少 5 个账号返回限流且没有成功，不升级冷却
INFO  account@example.com  额度 429 详情未识别 | 类型=google.internal.alkali.applications.makersuite.v1.GeminiApiErrorDetails | 文案=Quota exceeded | 原文=[null,null,null,3] | 请把这一行发给开发者
```

`ACCOUNT_RPM_LIMIT` 大于 0 时，生成请求（经 `generateWithRetry`，含流式）取得的租约刚好占满账号最近 60 秒的名额（已发出数加预占数达到上限）时，在该账号名下记 INFO `账号每分钟请求已满 | 上限=<N> 次/60 秒 | 窗口释放前新请求换到其他账号，热 Worker 都满且分区有空槽时扩容`，`上限` 为当前生效的 `ACCOUNT_RPM_LIMIT`；同一账号 10 分钟最多一条，这 10 分钟从写出这条日志时算起。转写自取的租约占满窗口时不写这条日志，也不占用这 10 分钟的名额。满窗不写冷却、不记 `账号冷却`。

```text
INFO  account@example.com  账号每分钟请求已满 | 上限=10 次/60 秒 | 窗口释放前新请求换到其他账号，热 Worker 都满且分区有空槽时扩容
```

统计分钟限额（日志文件为 `logs/aistudio2api.log`，每行一个 JSON 事件）：

- `grep -c '账号冷却 | 类型=分钟限额'` 只数写入的冷却。写入按取得租约的时刻判断：处理较晚、租约也较晚的 429 会再写一次，所以同一窗口内同一账号可能有多行；只有租约较晚的请求先写回结果（成功或冷却）时，租约较早的才记为 `账号冷却未写入`。
- `grep -cE '账号冷却(未写入)? \| 类型=分钟限额'` 数经 `generateWithRetry`（含流式）的生成请求的全部分钟限额 429。只搜 `类型=分钟限额` 还会数进 Ultra 主用模型的 `限流 429，换号重试` 进度行。
- 这两条 grep 只覆盖经 `generateWithRetry` 的生成请求：转写（与聊天共用每账号每分钟的窗口）、Live 与 Veo 的 429 直接写冷却，不写 `账号冷却` 这一行，也不记进下面的 `requests.attempts`。转写换号时只写 `账号切换`（下一行原因里带上游原文；生成请求换号时同样写这一行），转写的分钟限额 429 只能从转写请求的这类行里数，下面的 SQL 也数不到。
- `grep -oE '连续限流=第 [0-9]+ 档' logs/aistudio2api.log | sort | uniq -c` 数各档写入的次数，`grep -c '限流档位清零'` 与 `grep -c '号池级限流 |'` 数清零与号池级限流；`bash tools/diag_busy.sh` 把档位、清零、号池级限流、当前冷却的档位与号池繁忙快照一起汇总（见 [README](../README.md#号池繁忙-429-与连续限流)）。
- 控制台日志缓冲（4096 条）满时会丢弃新日志（每 10 秒检查一次，有丢弃时在 `service` 名下汇总记一行 WARN `控制台队列已满，丢弃 <COUNT> 条日志 | 丢弃=<COUNT> | 管理页面只保留最近 1500 条，计数以用量账本为准`，这一行只写运行日志、不进管理页面；`额度 429 详情未识别`、`号池级限流`、结论变化时的 `每日额度通道判定`、`排队进度日志已省略`、`请求账本写入队列已满`、`收到停止信号`、`等待超时，仍有 N 个请求未完成` 与 `应用新配置 | 重启生成服务` 走独立的小队列（256 条）、优先写出，普通日志占满控制台队列时也不丢；停止服务时写入协程收尾，写完两个队列里剩下的日志与丢弃汇总（进程退出前最多等 5 秒），收尾开始后的日志直接写），管理页只保留最近的日志，生成请求较准确的统计仍是 `runtime/requests.db`，SQL 不变：每次失败尝试都在 `requests.attempts`（JSON 数组，元素含 `account`、`channel`、`error`、`duration_ms`；额度用完改用过其他模型的请求另有 `model`，为这次尝试所用的模型）里，例如 `SELECT json_extract(j.value,'$.account') a, count(*) FROM requests r, json_each(r.attempts) j WHERE json_extract(j.value,'$.error') LIKE '%per minute per user%' AND r.time > (strftime('%s','now')-3600)*1000 GROUP BY a ORDER BY 2 DESC LIMIT 20;` 列出最近一小时每个账号撞上分钟限额的次数。

## 用量账本

`runtime/requests.db` 是本地 SQLite 账本（纯 Go 驱动，`CGO_ENABLED=0` 构建同样可用）。`/v1`、`/v1beta`、`/trace/`、`/ultra/` 与 `/pro/` 下通过 API key 校验的每个 POST 请求完成后写入一行：请求 ID、完成时间、协议、路径、号池（按请求入口记录：`/ultra` 请求为 `ultra`，`/pro` 请求为 `pro`，其余为空，用量接口中显示为 `normal`；并入 Ultra 号池的 Pro 账户服务的 `/ultra` 请求同样为 `ultra`，`PRO_POOL=false` 时 Pro 账户服务的普通路径请求为空，`ULTRA_INCLUDE_PRO`、`PRO_POOL` 切换前写入的记录不改写；`PRO_POOL=false` 时被拒绝的 `/pro` 请求是 404，同样按 `pro` 记）、模型、账户、通道、HTTP 状态、`request.state`、耗时、首个上游事件、排队时间、token 用量、工具调用数、错误摘要、最终结果之前未成功的上游尝试（额度用完改用其他模型时另有一条改用备注，模型记实际使用的目标模型，见[额度用完改用其他模型](#额度用完改用其他模型)），以及本地的实际服务模型、降级判定结论与回复指纹。token 计数请求（`/v1/messages/count_tokens`、`:countTokens`）与 Anthropic `max_tokens` 为 `0` 的预热请求（不调用上游，见 [API 请求](#api-请求)的预热说明）不写入，避免抬高请求数、拉低耗时分位；协议按路径归为 `openai-chat`、`openai-responses`、`anthropic`、`interactions`（`/v1/interactions` 与 `/v1beta/interactions`，不并入 `gemini`）、`gemini`、`images`、`audio`、`videos`、`files` 或 `other`，排查路由、Ultra 路由与 Pro 路由的请求按去掉 `/trace`、`/ultra`、`/pro` 前缀后的协议归类。账户与错误内容与请求日志相同，不保存 API key、管理令牌、Cookie 与请求头；错误摘要与路径按 2000 字截断；模型名来自客户端，没有通过模型目录校验的请求也会记录，模型名与实际服务模型按 200 字截断。

同一事务按 UTC 小时与服务器本地日累加汇总与耗时分布（汇总键包含号池）：完整落在范围与单个分桶内的本地日读取日汇总，其余整小时读取小时汇总，范围边缘与跨分桶的部分读取原始记录。服务器时区变化后，下次启动时从小时汇总与原始记录重建本地日汇总。写入由后台协程批量提交，不阻塞响应：等待写入的记录超过 4096 条时丢弃新记录，写入恢复后输出丢弃数。记录与汇总按服务器本地日整日保留 90 天，启动时与之后每天清理一次。账本打开失败时写一条 WARN，本次运行不记录用量、不注册用量接口，服务照常运行。

`requests` 表另有抗截断观测的 10 列（见[自动续写与抗截断](#自动续写与抗截断long---full-)）：`finish_reason`（最终的内部结束原因，TEXT，默认空）、`rounds`（合并进回复的上游生成轮数，INTEGER，默认 1）、`recovery`（续写与救援的结果、触发码与标志，TEXT）、`tail`（最终可见正文的结尾形态，v1 口径，TEXT）、`stream`（客户端要求流式为 1，否则为 0）、`delivered`（已向客户端交出过正文、思考或调用为 1，否则为 0）、`out_bytes`（已交给客户端的可见正文字节数，失败的请求也有值）、`req_flags`（请求形态标志）、`interrupts`（中断记录，最长 1 KB）、`tail_kind`（最终可见正文的结尾形态，新口径，只记类别，TEXT，默认空）；都不含正文。旧账本打开时逐列追加（写一行 `请求账本已加入抗截断观测列 | 列=<COLUMNS>`，已有前 9 列的账本只补 `tail_kind`），加列之前写入的旧记录 `stream`、`delivered` 为 -1（未知），其余为默认值；加列不重写表，旧版本程序写入时写明了列名，回滚之后照常写入、`tail_kind` 取空串；`tools/diag_truncation.sh` 按这些列统计，旧记录按旧口径。汇总表、用量接口与 CSV 的列不变。

降级拦截率为降级判定结论 `rejected` 的请求占经过判定请求的比例；重复回复率为回复正文与 2 小时内某次回复完全相同的请求占回复不少于 50 token 的请求的比例（与请求日志的重复回复检测一致，过短的固定答复不计入）。用量页的请求记录可以按回复指纹搜索同一回复的全部请求。

```text
WARN  service  请求账本打开失败，本次运行不记录用量 | 路径=<PATH> | 错误=<ERROR>
INFO  service  请求账本已按服务器时区重建本地日汇总 | 天数=<COUNT>
INFO  service  请求账本已加入号池列 | 原始记录=<BOOL> | 重建汇总表=<COUNT>
INFO  service  请求账本已加入抗截断观测列 | 列=<COLUMNS>
WARN  service  请求账本写入队列已满 | 丢弃=<COUNT>
ERROR service  请求账本写入失败 | 记录=<COUNT> | 错误=<ERROR>
ERROR service  请求账本清理失败 | 错误=<ERROR>
```

由补充池服务的请求（最后一次尝试借自补充池，见[补充池](#补充池)）另写一行附表 `extra_served(id, time)`：附表在第一次写入这样的记录时才在同一个写事务里建立，从没用过补充池的账本没有这张表，数据库文件与查询都和以前一样；旧版本打开同一个数据库时不认识它，原样留着。`requests` 表与汇总表的列、号池（仍按入口）与 CSV 的列都不变；记录查询在附表存在时 `LEFT JOIN` 它，给记录加 `extra`（只在为真时输出），`GET /api/usage/records` 与 `records.csv` 带 `extra=1` 时只返回由补充池服务的请求（附表还不存在时为空）；清理过期记录时一并删除附表里过期的行。

同一个数据库的 `response_states` 表保存 Responses 与 Interactions 的续接状态（`previous_response_id`、`previous_interaction_id` 指向的最多 256 个节点，规则见 [protocol.md](protocol.md)）：节点的改动经同一个写入协程排队写入，服务启动时读回，重启后仍可续接。

注意这张表与上面的正文记录不同：

- 表里是明文的对话内容（提示词、回复、函数调用与结果、4 MiB 以内的内联图片与文件原字节），按 gob 编码保存；与 `REQUEST_BODY_LOG` 无关，默认就保存。多人共用 key 的中转部署里，库里留着最近 256 个节点的终端用户对话，拷贝、备份 `requests.db` 时会一起带走。
- 请求带 `store: false`（Responses 与 Interactions 都支持）时不保存节点，也就不写库。
- 客户端放回 Responses `input` 的图片每张单独一行（`id` 以 `pic_` 开头），节点只记引用，不算进节点的 4 MiB；没有节点引用时删除。
- 总量受 256 个节点与单个节点 4 MiB 限制，最坏约 256 × 4 MiB ≈ 1 GiB，另加放回的图片最多约 1 GiB（内存里同一批节点没有单个上限，只会更大）。删除的节点留下的空闲页由 SQLite 复用，文件不会自动缩小；要清空并回收空间，先停止服务，再执行 `sqlite3 runtime/requests.db "DELETE FROM response_states; VACUUM;"`（之后这些响应不能再续接）。

日志只写节点 ID、个数与字节数，不写提示词与回复：

```text
INFO  service  已读回 Responses 与 Interactions 的续接状态（状态库以明文保存这些节点的对话内容）| 节点=<COUNT>
INFO  service  已读回 Responses 与 Interactions 的续接状态（状态库以明文保存这些节点的对话内容）| 节点=<COUNT> | 丢弃读不出的节点=<COUNT> | 丢弃续接起点已不在的节点=<COUNT>
INFO  service  已读回 Responses 与 Interactions 的续接状态（状态库以明文保存这些节点的对话内容）| 节点=<COUNT> | 没有保存下来的放回图片=<COUNT>
WARN  service  读取续接状态失败，本次运行从空状态开始，previous_response_id 与 previous_interaction_id 指向重启前的响应时返回 not found | 错误=<ERROR>
INFO  service  续接状态节点内容至少 <BYTES> 字节，超过 4 MiB，不写入状态库（只留在内存，重启后不能从它续接）| 节点=<ID>
INFO  service  续接状态节点编码后 <BYTES> 字节，超过 4 MiB，不写入状态库（只留在内存，重启后不能从它续接）| 节点=<ID> | 一并从状态库删除以它为续接起点的节点=<COUNT>
WARN  service  续接状态节点编码失败（<ERROR>），不写入状态库（只留在内存，重启后不能从它续接）| 节点=<ID>
WARN  service  续接状态写入排队已满，丢弃 <COUNT> 次改动（状态库停在之前的状态，重启后从这些响应续接可能返回 not found）
```

读回时丢弃的节点：编码读不出（版本不认识或数据损坏），或续接链上有节点已不在库里（续接起点超过 4 MiB 没有写入、或那次写入被丢弃）；它们同时从库里删除。续接起点只要在库里就不丢，不论它排在子节点前面还是后面（起点的首次写入被丢弃、之后在淘汰时重新写入的，排在子节点之后）。读不出的放回图片也算在“丢弃读不出的节点”里。

`没有保存下来的放回图片` 为各节点引用、却不在库里的图片张数（同一张被几个节点引用算几次）：单张连同签名超过 4 MiB、放回的图片合计超过 1 GiB，或那次写入被丢弃。节点照常读回，从它们续接时模型看不到这几张。

超过 4 MiB 的节点通常带大图片、视频等内联附件，或在淘汰最早的节点时被并入了很长的上文。这是常规情形，按 INFO 记，每条续接链只记一行：节点与它当时的后代一起从库里删除（重启后都接不上，`一并从状态库删除以它为续接起点的节点` 为后代个数，没有后代时不写这一段），之后以它们为续接起点保存的节点不再写库、不再记日志。编码前先按文本与内联数据的字节数粗估，粗估已超限的不编码（记 `内容至少 <BYTES> 字节`），不在持锁时为注定丢弃的节点编码几 MiB。编码失败不该发生，按 WARN 记。排队的续接状态合计超过 64 MiB 时丢弃新的改动（落盘后释放排队字节）。账本打开失败时续接状态只在内存里保存，与原先相同。

管理页的用量看板通过 `GET /api/usage`、`GET /api/usage/records`、`GET /api/usage/records.csv` 与 `GET /api/requests/{id}/body` 查询，与其他控制面接口一样需要管理令牌。主报告带 `pairs=0`，不含账户×模型组合；展开排行行时以 `pairs_account` 或 `pairs_model` 另读这一行的组合（参数见 [protocol.md](protocol.md)），不带这些参数的脚本与旧版页面照旧拿到全部组合。

`REQUEST_BODY_LOG=true` 时，账本同时保存通过 API key 校验的 POST 请求与响应的原始正文（token 计数请求与 `max_tokens` 为 `0` 的预热请求除外），各截断到 64 KiB 并记录原始字节数，只保留最近 1000 条；流式响应保存 SSE 原文。截断处落在多字节字符中间（中文 3 字节、emoji 4 字节）时去掉末尾这半个字符（最多 3 字节），保存的正文比 64 KiB 略短，原始字节数照旧是完整正文的字节数；没有截断的正文按原样保存（客户端发来的非法 UTF-8 不改）。旧版本截断时会留下半个字符，管理页正文末尾显示 `�`，`tools/diag_regen.sh` 按 BLOB 读正文、坏字节换成 `�`，不受影响。正文包含提示词与模型输出，以明文保存在本机。用量页的请求详情中按请求 ID 查看正文。

## 管理事件流

管理页面连接 `GET /api/events` 时先收到当前状态、模型、账户、最近 200 条日志事件、冷却和活动请求，随后接收增量事件。请求事件在页面按 ID 汇总，控制台通过 Go `slog.JSONHandler` 输出逐行 JSON。

初始事件顺序：

1. `status`
2. `models`
3. `accounts`
4. 最多 200 条 `log`
5. `cooldowns`
6. 按开始时间排序的活动 `request`

后续增量事件类型为 `status`、`models`、`accounts`、`log`、`cooldowns` 和 `request`；页面带 `?delta=1` 连接时（现在的管理页），账户列表与冷却列表在初始的整份之后改为 `accounts_delta`、`cooldowns_delta`，只含变了的账户与这些账户的冷却，断档时页面读一次 `GET /api/accounts`、`/api/cooldowns` 补全（不带参数的旧页面照常收整份）。每个 SSE `data` 行是 `{"type":"<TYPE>","data":<DTO>}`，其中 `<DTO>` 是对应类型的事件对象；集中推送的 `status`、`accounts`、`cooldowns` 与两种增量事件另带 `seq`（版本号）。字段定义与页面端的合并规则见 [protocol.md](protocol.md)。

状态、账户列表与冷却列表由全进程共用的集中推送构建（`internal/app/admin_feed.go`）：请求事件、账户与模型目录的变化、需要登录记录的变化（标记、清除、后台复核的结论、一键解除、启动恢复，见[需要登录记录与重启](#需要登录记录与重启)）只标记“有变化”，由推送协程构建，同一份快照只构建、编码一次，所有管理页连接写出同一份字节；有变化才推送，账户列表与冷却列表最多每秒一次（`GET /api/accounts`、`/api/cooldowns` 读取时另构建一次所读的那份，有变化即推送，不受这个限制，也不推后推送的节拍），状态最多每 100 毫秒一次；有连接时每 30 秒兜底构建一次，没有管理页连接时不构建。账户多于 200 个时，请求结束后账户由忙碌变就绪最晚约 2 秒体现在页面上。

有管理页连接时每 10 分钟、以及最后一个连接断开时写一行推送统计（这段时间没有构建过时不写）：

```text
INFO  service  管理页推送 | 时长=10m0s | 连接=2 | 增量连接=1 | 状态 构建=4870 平均=0.6ms 有变化=4102 | 列表 构建=571 平均=6.3ms 最长=41.0ms 间隔=1.05s | 账户列表 有变化=548 | 冷却列表 有变化=203 | 编码=4853 | 发出=8957 份 5.6 GB | 增量=751 份 1.5 MB 编码=751
```

| 字段 | 含义 |
| --- | --- |
| `时长` | 这一行统计的时间段 |
| `连接` | 这段时间同时连接的最多管理页数 |
| `增量连接` | 其中带 `?delta=1`、收增量事件的最多页面数（现在的管理页都带；为 0 而 `连接` 不为 0 时是浏览器里还开着升级前的旧页面，或在浏览器端关掉了增量） |
| `状态 构建`、`平均`、`有变化` | 状态的构建次数、平均耗时与发布新版本的次数（内容不变不发布） |
| `列表 构建`、`平均`、`最长`、`间隔` | 账户列表与冷却列表（同一节拍构建，共用一次账户池状态）的构建次数、平均与最长耗时（含 GET 读取触发的构建），现在两次按节拍构建的最短间隔（构建变慢时按 10 倍构建耗时加长，最长 5 秒；读取触发的构建不计入） |
| `账户列表 有变化`、`冷却列表 有变化` | 发布新版本的次数 |
| `编码` | 编码的整份版本数：每个版本最多编码一次，所有连接共用（只有增量连接时，账户列表与冷却列表只在连接的第一份与改发整份时编码整份） |
| `发出` | 写给各连接的整份事件份数与字节数（按连接累计：旧页面的每一份、增量连接的第一份与改发整份的那些） |
| `增量`、`编码` | 写给各连接的增量事件份数与字节数（按连接累计），以及编码的增量数（同一版本、同一起点的增量只编码一次，跟得上的连接共用） |

确认管理页的开销：在服务器上比较开着与关着管理页时进程的 CPU（例如 `top -p <PID>`）；`列表 平均` 乘以每秒构建次数约为列表构建占用的 CPU，`发出` 与 `增量` 的字节数之和除以时长约为管理页连接的流量（例子里一个旧页面收整份占了几乎全部流量；只开现在的管理页时主要是 `增量`，每秒几 KB 到几十 KB）。构建出错时保留上一份，每分钟最多写一行 `WARN service 管理页推送构建失败，保留上一份 | 错误=…`（只有测试替身之类的来源会出错）。

## 守护日志

`./start.sh enable` 后 cron 每分钟执行一次 `./start.sh watchdog`（判定规则见 [README](../README.md#方式三linux-服务器后台运行startsh)），记录写在 `logs/watchdog.log`，与程序的 JSON 日志分开；超过 5MB 时改名为 `watchdog.log.1`（只保留一个）。进程正常、处于人为停止状态或锁被手动命令占着时不写任何内容。每条记录一行 `时间 [级别] 内容`，附加内容以 `    | ` 开头写在其后几行；`./start.sh status` 显示最近 3 条记录。

| 记录 | 含义 |
| --- | --- |
| `[WARN] 进程不在运行：<原因>` | 原因为 `PID 文件里的进程 N 已不存在`（附 `被系统 OOM 结束`、`系统重启过（PID 文件早于本次开机）`，或 `（读不到内核日志，无法判断是否被 OOM 结束）`）、`PID 文件里的进程 N 已不是 aistudio2api（PID 已被其他程序复用）`、`PID 文件里的进程 N 是其他目录的 aistudio2api（PID 已被复用）`（工作目录不是本目录）、`没有 PID 文件`。其后附主日志里最近一次 start.sh 分隔行之后整段（即退出的这个进程的输出）的线索：第一行 `panic: `、`fatal error: `、`runtime: `、`SIGxxx: ` 或 `unexpected fault` 及其后 7 行（fatal error 打印全部 goroutine 栈时也不会丢；没有这类行时取最后一条 JSON 之后的开头 8 行），最后 20 行中的非 JSON 行，最后一条 `level=ERROR` 的时间与 `msg`、`error` 字段（各前 200 字，以 `：` 连接；启动失败时具体原因在 `error` 里），`这个进程在主日志里最后一条记录的时间`，以及推断的退出方式：`进程收到停止信号（SIGTERM 或 Ctrl+C）后退出…`（主日志里有“收到停止信号”：被打断的 restart、手动 kill 或其他程序），或 `主日志里没有崩溃输出：多半被 SIGKILL 直接结束…`（没有非 JSON 行，也不是“AIStudio2API 启动失败”） |
| `[INFO] 已自动拉起（PID N，打开文件数上限 M，30 分钟内第 K 次）` | 拉起成功；主日志同时写分隔行 `===== 时间 start.sh watchdog 自动拉起：<原因> =====`。降频期间的拉起另注明 `降频中` |
| `[WARN] 自动拉起失败：进程启动后立即退出（PID N，…）` | 下一轮的“进程不在运行”记录附有这次退出前的输出 |
| `[INFO] 健康检查失败 第 N/5 次（PID，http://地址/health 原因）` | 原因为 `10 秒内无响应`、`连接被拒绝`、`返回错误状态码` 等；成功一次写 `健康检查恢复（…此前连续失败 N 次），计数清零`。上次检查已超过 150 秒（守护停用过、cron 中断）时旧计数作废，从第 1 次重新计 |
| `[WARN] 判定卡死：健康检查连续 5 次失败（…），重启（PID N）` | 其后附 stop 的输出与这个进程的主日志线索，再是拉起结果。SIGTERM 后 `STOP_TIMEOUT` 秒内没有退出时发 SIGQUIT（`发送 SIGQUIT（goroutine 栈写进主日志…）`），Go 运行时把全部 goroutine 的栈写进主日志后退出；附加内容里是 `SIGQUIT 时共 N 个 goroutine，按等待原因与第一个非标准库函数计数（前 8 项）`，例如 `120  sync.Mutex.Lock  github.com/…/internal/app.(*runtimeManager).status`，完整的栈在主日志这个进程最后一段的 `SIGQUIT: quit` 之后；5 秒后仍未退出才强制结束 |
| `[WARN] 旧进程 N 强制结束后仍未退出，本轮不拉起，下一轮再检查` | 卡死重启时 stop 之后旧进程还在，不拉起新进程，免得两个实例同时运行 |
| `[INFO] 判定卡死（…），但守护处于降频中，暂不重启，最早 HH:MM:SS 重启（PID N）` | 降频期间每次推迟只记一条；失败计数停在阈值，不再继续累加 |
| `[WARN] 找不到本目录的进程（<原因>），但监听地址 <地址> 上已有程序应答 /health，找不到它的 PID，不拉起…` | PID 文件丢失或程序经另一种路径启动；不拉起第二个实例，每小时最多记一次 |
| `[INFO] 健康检查：PID N 还没有在 <地址> 应答过 /health，不做卡死判定` | 每个进程最多一次；可能是启动卡在开始监听之前（例如首次下载 Camoufox），或 `.env` 的 `LISTEN_ADDR` 与运行中的程序不一致。探测地址优先取运行中进程启动时环境里的 `LISTEN_ADDR` |
| `[WARN] 连续崩溃，降低拉起频率：30 分钟内已自动拉起 5 次，…` | 之后每 10 分钟最多拉起一次，30 分钟内没有再自动拉起时恢复（`./start.sh status` 也不再显示降频）；`./start.sh start`、`restart` 清空计数 |
| `[WARN] 运行中进程的环境里有这些配置不在 .env 里或与 .env 不同：…` | 卡死重启前检查，只列配置名，不写取值 |
| `[WARN] 运行中进程的环境里这些变量与守护拉起时不同：…` | 同上，针对程序只从进程环境读取的 `CAMOUFOX_PATH`、`SHUTDOWN_GRACE`、语言、`TZ` 与代理变量：应写进 `run/watchdog.conf` |
| 附加行 `[INFO] 进程环境里没有、按 …/run/watchdog.conf 补上：CAMOUFOX_PATH …` | 拉起记录前的附加内容：从 `run/watchdog.conf` 补上的变量（只列名字）；`按系统默认补上 LANG=…` 为语言变量都没有时按系统默认语言补上 |
| `[WARN] 进程不在运行：…；没有可执行文件 …，守护不构建也不拉起` | 同样的情况每小时最多记一次 |
| `[WARN] 未找到 flock 命令（util-linux），改用目录锁 …/run/start.lock.d…` | 只记一次；之后守护与 start/stop/restart 用目录锁互斥 |
| `[WARN] 缺少 ps/pgrep（procps），无法判断进程是否在运行，守护不做任何动作…` | 每小时最多记一次；装上 procps 后恢复 |

附加内容先打码再截短（每行最多 300 字）：邮箱只留前两位（`ac***@***`），`scheme://user:pass@`、`user:pass@host` 与 `host:port:user:pass` 中的账号密码（密码一直打码到这一段里最后一个 `@`，密码里有 `/`、`@`、`,` 也不会漏出）、`sk-` 与 `AIza` 开头的密钥、`Bearer`/`Basic` 凭据（含 `Proxy-Authorization`）、Google 登录 Cookie（`SAPISID`、`__Secure-*` 等）、查询参数里的 `key=`/`token=`，`password=`、`token=`、`x-goog-api-key:`、`x-api-key:` 一类键值，以及 `.admin-token`、`ADMIN_PASSWORD`、`PROXY_API_KEY` 的原值都替换为 `***`，规则与 `tools/report.sh` 一致。

守护用到的文件都在 `run/`：`watchdog.conf`（可选，用户自己建，格式同 `.env`，程序不会改写：`WATCHDOG_HEALTH_FAILS`、`WATCHDOG_GRACE` 优先于 `.env`；`CAMOUFOX_PATH`、`SHUTDOWN_GRACE`、`LANG`/`LC_ALL`/`LC_MESSAGES`、`TZ`、`http_proxy` 等代理变量在拉起程序时进程环境里没有才补上）、`stopped`（人为停止标记，内容为时间与 `用户执行 stop`；`restart` 不写）、`start.lock`（start/stop/restart 与守护共用的锁；没有 flock 时改为目录 `start.lock.d`，里面的 `pid` 是持锁的 start.sh）、`watchdog.health`（PID、探测地址、是否应答过、连续失败次数、这次检查的时间）、`watchdog.launches`（30 分钟内每次自动拉起的时间）、`watchdog.throttle`（降频中）、`watchdog.deferred`（降频中推迟卡死重启的记录）、`watchdog.nobin`、`watchdog.orphan` 与 `watchdog.noprocps`（“没有可执行文件”“监听地址上已有程序”“缺少 ps/pgrep”每小时最多记一次）、`watchdog.noflock`（“未找到 flock”只记一次）。
