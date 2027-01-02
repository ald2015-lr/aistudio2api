# Google AI Studio 私有协议

本文定义 AIStudio2API 使用的 Google AI Studio 私有协议、认证状态、WAA 运行时、JSON+protobuf 数组、增量事件、工具与媒体链。模型方法、限制和能力由账户的实时 `ListModels` 返回，公开 API 将原始结构投影为规范事件和兼容响应。

## 1. 协议范围、入口与公共头

| 用途 | 入口 | 格式 |
| --- | --- | --- |
| 页面 origin | `https://aistudio.google.com` | HTTPS |
| MakerSuite RPC | `https://alkalimakersuite-pa.clients6.google.com/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/<METHOD>` | `application/json+protobuf` |
| WAA RPC | `https://waa-pa.clients6.google.com/$rpc/google.internal.waa.v1.Waa/<METHOD>` | `application/json+protobuf` |
| BotGuard interpreter | `https://www.google.com/js/bg/<INTERPRETER_HASH>.js` | JavaScript |
| Drive 上传 | `https://www.googleapis.com/upload/drive/v3/files?uploadType=multipart&fields=id` | `multipart/related` |
| Drive resumable 上传 | `https://www.googleapis.com/upload/drive/v3/files?uploadType=resumable&fields=id` | 分块 HTTPS body |
| Drive 下载 | `https://www.googleapis.com/drive/v3/files/<FILE_ID>?alt=media` | HTTPS body |

MakerSuite 请求使用以下公共头：

| Header | 来源 |
| --- | --- |
| `content-type` | 固定为 `application/json+protobuf` |
| `user-agent` | 账户固定指纹的 Firefox UA |
| `x-user-agent` | 官网 gRPC-Web 标识 |
| `x-goog-api-key` | AI Studio 首页或当前官网请求动态值 |
| `x-goog-authuser` | 当前账户官网请求 |
| `x-aistudio-visit-id` | 首页初始化或当前官网请求 |
| `x-aistudio-g1-tier` | `GetAiStudioBenefitTier` 返回值映射为 `TIER0`、`TIER1` 或 `TIER2` |
| `x-goog-ext-519733851-bin` | 当前官网请求动态值；纯 Go WAA 后端由 `GetLoggingContext` 编码 |
| `authorization` | 三段 SAPISID 签名 |
| `cookie` | 当前账户对目标 RPC 可见的 Cookie |
| `origin`、`referer` | `https://aistudio.google.com` |
| `accept-language` | 账户 locale |

请求头 `x-goog-api-key` 是 AI Studio 页面使用的动态公共值，与用户创建的 Google Cloud API key 不同；免费网页链仍依赖 Cookie、SAPISID 签名和 WAA proof。

受 WAA 保护的 `GenerateContent` 通过账户固定指纹 Camoufox 页面发送，保留原生 Firefox TLS、HTTP/2、请求头、Cookie 与页面指纹；其他 MakerSuite 与 Drive 请求使用同账户固定出口的 Go HTTP transport。`WAA_BACKEND=go` 时受保护请求由服务进程以 Firefox 152 网络形状经同一固定出口发送，见 [WAA 实现](waa.md)。

JSON+protobuf 使用数组表示 protobuf message。数组索引从 `0` 开始，protobuf field 从 `1` 开始，因此 field `N` 对应索引 `N-1`。Google 响应允许省略空槽并形成 `[,value]`；解码器先把省略槽规范化为 `null`，再从完整 JSON 根值中提取 repeated message。HTTPS chunk 仅提供字节序列，业务事件起止由数组结构确定。

协议核心使用以下 MakerSuite RPC：

| RPC | 用途 |
| --- | --- |
| `ListModels` | 读取模型、方法、限制、默认参数与能力选项 |
| `CountTokens` | 权威输入 token 计数 |
| `GenerateContent` | 文本、思考、函数、Google 工具、图片、语音与音乐 |
| `GenerateAccessToken` | 获取 Drive bearer token |
| `GenerateVideo` | 创建 Veo 长任务 |
| `GetGenerateVideoOperation` | 轮询 Veo 长任务 |

AI Studio 页面初始化还包含以下控制面 RPC：

| RPC | 用途 |
| --- | --- |
| `GetLoggingContext` | 页面日志上下文 |
| `GetUserPreferences` | 用户偏好与欢迎状态 |
| `UpdateUserPreferences` | 更新欢迎状态等用户偏好 |
| `ListPromos` | 页面活动信息 |
| `GetAiStudioBenefitTier` | 账户权益枚举与 tier 请求头 |
| `ListRecentApplets` | 最近 Applet |
| `ListPrompts` | 提示词目录 |
| `GetUserRestrictions` | 账户限制 |

管理进程启动时加载账户并准备公共头。`POST /api/control/start` 准备实时模型目录（没有目录缓存时等首个账户读到目录）后即启用数据面，WAA Worker 的首轮预热在后台进行，业务能力随后按需调用对应 RPC。

本文中的数据面指处理公开 API 请求、可通过 Stop/Start 启停的生成服务。

## 2. SAPISID、Chrome DBSC、Cookie 与账户状态

### SAPISID 授权

`authorization` 由三个 Cookie 分别签名：

| 令牌标签 | Cookie |
| --- | --- |
| `SAPISIDHASH` | `SAPISID` |
| `SAPISID1PHASH` | `__Secure-1PAPISID` |
| `SAPISID3PHASH` | `__Secure-3PAPISID` |

三段使用相同的 Unix 秒级时间戳：

```text
source = "<TIMESTAMP> <COOKIE_VALUE> https://aistudio.google.com"
digest = lowercase_hex(SHA1(source))
token = "<LABEL> <TIMESTAMP>_<DIGEST>"
authorization = token_1 + " " + token_2 + " " + token_3
```

MakerSuite 响应的 `Set-Cookie` 在响应头到达时与账户最新 `storage-state.json` 串行合并并原子写回。签名、Cookie 选择和过期判断均以请求时重新读取的账户状态为准。

### Windows Chrome DBSC 导入

Windows Chrome 导入从 Profile 恢复 OAuth 与 Device Bound Session Credentials：

```text
Chrome Local State + Profile Preferences + Web Data/token_service
  -> Gaia ID、v20 refresh token 密文、wrapped binding key
  -> 解开 App-Bound v20 主密钥
  -> AES-256-GCM 解密 refresh token
  -> OAuthMultilogin sentinel 请求取得 DBSC challenge
  -> NCrypt 设备密钥签发 ES256 assertion
  -> X25519/HPKE 解密服务端 Cookie
  -> 保存 Playwright storage state 结构与续签材料
```

`Local State.os_crypt.app_bound_encrypted_key` 使用 Base64 编码并带 `APPB` 前缀。程序把内嵌 ABE helper 加载到独立、隐藏的 Chrome 进程中，取得 32 字节主密钥；临时进程树由 Windows Job Object 管理。`token_service.encrypted_token` 使用 `v20 || nonce[12] || ciphertext+tag`，以该主密钥执行 AES-GCM 解密。

OAuthMultilogin 使用 `MultiOAuth` 头。第一次 assertion 为 `DBSC_CHALLENGE_IF_REQUIRED`，响应提供 challenge；第二次 assertion 的 JWT header 使用 `ES256` 与 `DEVICE_BOUND_SESSION_CREDENTIALS_ASSERTION`。payload 绑定 Google OAuth client、challenge、设备公钥 issuer 和临时 HPKE 公钥。Cookie 密文使用 X25519、HKDF-SHA256 与 AES-128-GCM 解密。

Chrome 导入状态在 `storage-state.json` 的 `aistudio2api` 扩展中保存来源、Gaia ID、refresh token 与 wrapped binding key。用 Cookie 认证的 MakerSuite RPC 返回 HTTP `401` 或协议 Code 16、纯 Go 后端载入首页跳转到 `accounts.google.com`、Camoufox Worker 启动停在 `accounts.google.com` 的登录或确认身份页（`隔离登录态失效 url=…`，servicerestricted 等拒绝页先判断；这次启动本机代理中转记到上游代理失败时除外）、签名 Cookie 缺失或过期都按登录失效处理，覆盖普通 RPC、受保护 RPC、Live 建连和按需启动 Worker；`Drive*` 的 Bearer 401 与 `GenerateAccessToken` 的 401 不算（后者表示账户没有授权 Google Drive：内联附件改为内联发送，其他需要 Drive 的路径只让这次尝试失败，都不写冷却、不改账户状态，见“Drive 上传与文件 Part”）。有续签材料且平台支持（只有 Windows，其他平台视为没有续签材料）时服务在同一账户出口续签 Cookie、使动态头失效、关闭该账户 WAA runtime，并重放一次。没有续签材料、续签失败或重放仍失效时：生成服务运行中、失效证据只是上游的 401 / Code 16 时，账户先记“疑似登录失效”、写 5 分钟全局冷却，后台用磁盘 Cookie 经 Go HTTP 再发一次 `GetAiStudioBenefitTier`（不续签、不重放）复核，仍是 401 才标为 `auth_required`、释放驻留 Worker，复核通过则解除冷却；登录页跳转、签名 Cookie 缺失这类本地证据，以及生成服务没有运行时，直接标为 `auth_required`。`auth_required` 的账户每 15 分钟一轮低速复核（每轮最多 50 个、并发 2、每秒最多 1 个，按账户退避 15 分钟起到 6 小时，出口限流期间暂停），复核通过即恢复为就绪并重新排进目录同步。单个生成请求因登录失效最多换号 2 次，之后按原错误结束（对外 503）。Worker 启动完成后浏览器的 Cookie 按 (name, domain, path) 合并写回 `storage-state.json`（新值覆盖旧值，浏览器没有导出的保留），生成后的写回同样改为合并。续签先等待同账户其他正常请求结束（最多 12 秒，超过后不再等待、继续续签；正在 `ensureWorker` 里等同账户 Worker 启动结束的租约经 `AccountLease.BeginOpeningWait` 标记、不计入：`WaitForAuthRefresh` 按 `active <= authRefreshers + openingWaiters` 判断，标记随等待结束或租约释放撤销，冷启动时续签所在的启动与等它的同账户请求不再互相等满 12 秒），并发失效复用一次提交结果；降级判定借用生成租约的计数不做认证恢复。预热没有请求租约，没有续签材料的账户直接标为 `auth_required`，有续签材料的留给按需启动恢复。生成只在正常结束时确认登录有效，正文之后返回的 401 仍写回 `auth_required`；认证结果按认证代际和请求开始时间写回，管理端重新登录或验证之前开始的请求不会覆盖其结果。HTTP `403`、协议 Code 7 与 Drive `unauthorized_client` 保留上游错误，不清除账户或模型成功状态；首个上游语义事件前可以切换到下一个同能力账户。隔离 Camoufox 登录和外部 storage state 不携带 Chrome OAuth 扩展。

`storage-state.json` 保留 Playwright 根字段和未知扩展字段，已定义形状如下。`wrapped_binding_key` 是 Go `[]byte` 的 Base64 JSON 字符串。

```json
{
  "cookies": [
    {
      "name": "<NAME>",
      "value": "<VALUE>",
      "domain": ".example.com",
      "path": "/",
      "expires": -1,
      "httpOnly": true,
      "secure": true,
      "sameSite": "Lax",
      "partitionKey": "<OPTIONAL>"
    }
  ],
  "origins": [
    {
      "origin": "https://example.com",
      "localStorage": [{"name": "<NAME>", "value": "<VALUE>"}]
    }
  ],
  "aistudio2api": {
    "source": {"browser": "chrome", "profile": "<PROFILE>", "email": "<EMAIL>"},
    "oauth": {
      "gaia_id": "<GAIA_ID>",
      "refresh_token": "<REFRESH_TOKEN>",
      "wrapped_binding_key": "<BASE64>"
    }
  }
}
```

Cookie 的 `name`、`value`、`domain`、`path`、`expires`、`httpOnly`、`secure`、`sameSite` 与可选 `partitionKey` 原样持久化；`sameSite` 接受空值、`Lax`、`Strict` 或 `None`。origin 必须包含 scheme 与 host。请求 Cookie 过滤过期项与不匹配的 Secure/domain/path 条目，同名项按 path 长度降序发送；普通 HTTP 响应的 `Set-Cookie` 按 name、domain、path 替换或删除未分区项，同名分区项独立保留。带 `Domain` 属性的 Cookie 去掉首尾空白、转小写并补前导点（`Domain=google.com` 存为 `.google.com`），不带的按来源主机名存（host-only）；找要替换的条目时先找域完全相同（不分大小写）的，没有时带 `Domain` 的 Cookie 再找去掉前导点后相同的第一条（旧版本另存的不带点 `google.com` 条目，不论头里的 `Domain` 带不带点，替换后改存为 `.google.com`；域等于来源主机名的条目是来源主机自己的 host-only Cookie，与 `Domain=.aistudio.google.com` 的是两个 Cookie，不算）。替换时不清理旧版本留下的不带点条目：规范条目在前时（旧版本把不带点的追加在后）更新落在规范条目上，签名取到新值；不带点的条目在前、`.google.com` 在后时，之后的更新都先找到规范条目、碰不到前面的旧条目，签名与 Cookie 头一直取到旧值，直到服务器删除这个 Cookie 或旧条目自己过期。只有不带点条目的 Cookie 在浏览器导出时又追加了 `.google.com`（浏览器里 host-only 与域 Cookie 两条都在）会变成这种状态。`WAA_BACKEND=go` 时 Go 运行时（启动时载入认证文件、自己保留一份 Cookie）第一次轮换只有不带点条目的 Cookie 时同样原地改存为 `.google.com`，导出里只剩带点的新值；受保护请求之后写回认证文件（`ReplaceCookies`，Worker 启动后的 `MergeBrowserCookies` 同样）按 name、domain、path 合并、没有导出的旧 Cookie 保留，但域不带前导点、不带分区键的旧条目没有导出，而导出里有同名同路径、域为点加这个域的条目时丢掉，运行时先轮换时认证文件里只剩一条 `.google.com` 的新值（追加在后，与浏览器里新建的域 Cookie 相同），头里两种写法都一样，签名与 Cookie 头取到新值（原先运行时与认证文件都按头里的写法存：`Domain=google.com` 时仍是一条 `google.com`；`Domain=.google.com` 时追加一条，旧值在前、签名取到旧值，直到之后一次不带点的合并更新旧条目）。浏览器后端导出时带着 `installCookies` 装进去的 host-only 条目，按同名、同域、同路径替换，两条都留、不多写盘；反方向（带点的旧条目没有导出、导出了不带点的）照旧保留：两条都留、不带点的旧值追加在后，签名取到新值，Cookie 头里旧值排在第二。这出现在浏览器后端下 Go 通道把认证文件里只有不带点的条目改存为 `.google.com` 之后（浏览器照样导出原来的 host-only 条目，一直这样）；`WAA_BACKEND=go` 下 Go 通道先于运行时轮换这个 Cookie（运行时那一份仍是 `google.com` 旧值），或同一 Worker 并发的受保护请求里运行时改存之前取的导出晚于之后的导出写回，也会这样。go 模式下，下次 Worker 或进程重启（写盘后运行时重新从认证文件载入）之前运行时那一份带着带点的条目写回时（前一种要等运行时自己轮换这个 Cookie，后一种下一次写回就是），按上面的规则丢掉旧条目、只剩一条；先重启时运行时载入两条，之后的轮换都先找到 `.google.com`，旧条目像旧版本留下的规范条目在前的重复条目一样一直留着，直到服务器删除这个 Cookie 或旧条目自己过期。头里写 `Domain=google.com` 时这几种情形原先都只有一条 `google.com`（新值被之后的写回盖回旧值，签名取到旧值，Cookie 头里只有一个值），写 `Domain=.google.com` 时原先旧值在前、签名取到旧值。删除时找得到的都删，规范条目与不带点的重复条目一起删（只删一条时剩下的那条照样发给子域，签名与 Cookie 头取到服务器刚删掉的值）。`Max-Age>0` 时按它计算过期时间、忽略 `Expires`，没有 `Max-Age` 时 `Expires` 已过才删除。一次响应的全部 `Set-Cookie` 先解析，任何一个解析不出恰好一个 Cookie 时返回错误、状态不变，之后按顺序合并（原项目 v0.3.18，RFC 6265）；替换（如 `__Secure-1PSIDTS`、`SIDCC` 轮换）写回原来的位置，新 Cookie 追加到末尾，过期或 `Max-Age<=0` 时删除。RFC 6265 5.3 要求替换时保留旧 Cookie 的创建时间，浏览器的 Cookie 请求头顺序因此不随轮换变化；同路径长度的 Cookie 按保存顺序发送，原先先删后追加，轮换过的 Cookie 每次都挪到同级 Cookie 的最后。浏览器恢复时，`partitionKey` 映射到 BiDi `storageKey.sourceOrigin`，空值使用默认分区。

localStorage 由站点脚本之前运行的 preload 按 origin 恢复，只写入页面里还没有的键（`getItem` 为 `null` 时才 `setItem`）：每次启动的 Camoufox profile 都是新建的，第一次载入时保存的键全部写入；preload 在每次导航（含页面自己刷新）时都会运行，页面自己写入或原地升级过的值保留，不再被保存的旧值覆盖。这与 Playwright storageState（建上下文时每个 origin 只写一次）不同：之后每次导航仍会补上为 `null` 的键，页面删掉的键（`removeItem` 或 `clear` 之后刷新）会被重新写入；没有在 `sessionStorage` 等处记标记让它只生效一次，因为页面脚本能看到多出来的存储项。WAA Worker 启动完成、发布之前，服务用只读的 `script.evaluate` 读出当前 `https://aistudio.google.com` 页面的全部 localStorage，替换 `storage-state.json` 里这个 origin 的 `localStorage`（浏览器里的值以保存的值为起点、经页面升级，是权威版本），其他 origin 原样保留。写回与 Cookie 写回一样按认证代际判断，启动期间保存过新登录或续签时不写；认证文件被外部换成另一个登录（登录签名 Cookie 与内存不同）、扫描还没载入时 Cookie 与 localStorage 都不写，记下账户交给账户目录扫描载入；浏览器没有导出任何项、与磁盘相同时不写文件；键名与值合计超过 512 KB 时不写。多个进程共用账户目录时，403 无权限账户按认证文件内容判断是否重新上传，这个 origin 的 localStorage 与轮换 Cookie 一样不计入比较。写回只在启动成功后发生：如果保存的旧格式本身就让页面起不来，这些账号拿不到新格式，需要重新登录（登录用全新的浏览器，导出页面新建的 localStorage）。读取或写回失败只记一条 `WAA Worker 启动后写回 localStorage 失败` 警告，不影响启动；日志只写原因与大小，不写 localStorage 的值。纯 Go 后端没有浏览器页面，不写回。

### 账户持久状态

| 文件 | 内容 |
| --- | --- |
| `auth/<Google 邮箱>/account.json` | 邮箱、enabled（缺少该字段按启用读取）、proxy（规范化后的上游 URL，可含账号密码，明文保存，文件 0600）、locale、timezone |
| `auth/<Google 邮箱>/storage-state.json` | Cookie、localStorage 和可选 Chrome 续签材料；只有轮换 Cookie（`SIDCC`、`__Secure-1PSIDCC`、`__Secure-3PSIDCC`）的值或过期时间变化、且文件 30 秒内写过时不立即写盘，最新状态暂存在账户上、到 30 秒写出（见下文） |
| `auth/<Google 邮箱>/camoufox-fingerprint.json` | 账户固定的 navigator、屏幕、字体、语言、地区和时区配置 |
| `auth/<Google 邮箱>/runtime-state.json` | 账户权益、实测模型资格、冷却与 Drive/Veo 资源绑定 |
| `auth/<Google 邮箱>/camoufox-cache/` | 该账户 Camoufox 的 HTTP 磁盘缓存（上限 256 MB），使用它的 WAA Worker 持有目录内 `.lock` 独占；`.created` 记录这份缓存的创建时间，超过 3 天的在下次启动拿到锁后先清空再用；页面状态类启动失败后清空（12 小时内新建或清空过的不清，同账户 10 分钟最多一次），见 [开发文档](development.md#账户浏览器缓存) |
| `auth/.leases/<Google 邮箱>.lock` | 同一账户目录的跨进程占用锁 |
| `auth/.leases/<Google 邮箱>.runtime.lock` | 每次 `runtime-state.json` 读取、合并与写回的短事务锁 |
| `[用户缓存]/AIStudio2API/runtime-leases/<Google 邮箱>.lock` | 当前电脑上该邮箱的 WAA Worker 占用锁 |

认证文件的 Cookie 写回：每个受保护请求结束后把浏览器 Cookie 合并写回（`ReplaceCookies`），Go 通道的响应 `Set-Cookie` 也逐次合并（`MergeSetCookieHeaders`）。合并后与当前状态相比只有轮换 Cookie 的值或过期时间不同（按 name、domain、path 对应，顺序不算变化）、且文件修改时间在 30 秒内时，合并结果暂存在账户上（受账户的 storage 锁保护），内存里的状态照常更新，到 30 秒时由计时器写盘；其他任何 Cookie 变化立即写盘，连同暂存的轮换值。持 storage 锁读认证文件的路径（Go 通道发请求前的 `ReloadStorageState`、续签、Set-Cookie 合并、Worker 启动后的 Cookie 与 localStorage 写回）先取暂存状态；Worker 冷启动前先写盘，删除账户前也先写出。生成服务停止时（Worker 都已重置）把全部暂存写盘，之后这个账户池直接写、不再暂存（`AccountPool.SetStorageDeferral`，启动时恢复）：停止再启动时新一代生成服务先建好、旧一代最后才关闭，新一代从磁盘载入认证文件，读到的是最新值。进程关闭时在关闭 Worker 之前写一次（Worker 多、关闭超过 `STOP_TIMEOUT` 被强杀时也已落盘），关闭之后再写一次收尾，随后冻结这个账户池的认证文件写入（`AccountPool.FreezeStorageWrites`），再写停服记录 `runtime/model-catalogs/auth-files.json`：之后还在收尾的请求写回的 Cookie 与 localStorage 一律丢弃（内存照常更新，不写盘），保存新登录与续签提交返回错误（`aistudio.ErrStorageWritesFrozen`），下次启动不会把这些写回当成服务停止期间的重新上传。写盘间隔按文件修改时间算，修改时间在未来（从时钟偏快的机器拷来、解压保留了时间、手动 touch）时按刚写过处理，但最多等 30 秒。暂存之后文件被外部改过（修改时间或大小变化，如重新上传）或认证代际变了（新登录、续签）时丢弃暂存、以磁盘为准。本进程正常运行与正常停止时发给 Google 的 Cookie 与每次都写盘时相同；进程被强杀（OOM、`kill -9`、守护脚本判定卡死后结束进程）时每个账号最多丢失 30 秒内的轮换 Cookie，重启后带的是稍早的值（与浏览器自身约每 30 秒落盘一次 Cookie 相当）。

Google 邮箱的小写形式同时作为账户目录、管理页面标识和日志来源。新账户的 locale 与 timezone 读取当前电脑设置，管理页面使用浏览器语言和 IANA 时区；CLI 使用操作系统语言和时区。初始化、WAA、MakerSuite、OAuth 续签和 Drive 使用账户固定代理。代理带账号密码时，Camoufox（WAA Worker、隔离登录与登录验证）经 `127.0.0.1` 随机端口上的本机中转连接上游代理（Firefox prefs 没有账号密码字段），隧道内字节不变；Go 侧请求（MakerSuite、Drive、WebChannel、Go WAA、Chrome OAuth 导入与续签）直接带认证连接上游，两条路径的出口相同；不带账号密码的代理不经过中转，见 [开发文档](development.md#本机代理中转)。locale 同时设置 navigator language、Accept-Language 与地区，timezone 设置浏览器时区；重新登录和 WAA runtime 复用同一账户指纹。同一电脑上的多个进程按邮箱共享 WAA runtime lease，调度器只会为未被占用的邮箱创建 Worker。

`runtime-state.json` 根字段为 `cooldowns`、`resources`、`model_access`、`benefit_tier`、`catalog_fingerprint`。cooldown value 为 `{until,reason?}`；model access value 为 `{state,checked_at,reason?}`；resource value 为 `{kind?,name?,mime?,size?,purpose?,created_at,video?:{model,seconds,size}}`。

资源绑定按保留期清理（只清本地绑定，不删 Drive 上的文件；`aistudio.ReclaimExpiredResourceBindings`，生成服务运行期间启动 2 分钟后第一轮、之后每 10 分钟一轮，每轮最多写回 200 个账户，达到上限时 1 分钟后接着清）：`bidi-session`（Live 续接凭证，每次上游发放新凭证换成新绑定）自 `created_at` 起 24 小时，官方续接凭证只在会话结束后的短时间内可用（文档写的是 2 小时），24 小时与上游 v0.3.5 相同；`video-operation` 与 `video-file`（Veo 任务与结果文件）自 `created_at` 起 72 小时，官方 Veo 文档写明生成的视频在服务器上只保存 2 天，多留 1 天覆盖任务从登记到完成的几分钟、结果文件晚于完成才被轮询登记与时钟偏差，官方仍可下载期间绑定一定还在；`drive-file`（`/v1/files` 与 Gemini Files 上传的文件）与未标类型的绑定不按时间清理，由客户端删除。账户正持有独占租约（登录、重新导入、删除、关闭 Worker）或在做认证续签写回时跳过、下一轮再清；正有普通请求的账户照常清理（能清的绑定都已过了官方有效期，上游已取不到，不会再被续接、轮询或下载；原先有租约就跳过，持续有请求的高负载账户一直清不掉），写回前按磁盘上的最新状态在账户池锁内再判断一次；每个账户只在有到期绑定时重写一次 `runtime-state.json`（原先这些绑定永久保留，而每次写冷却都要整个重写这个文件）。清理之后用这些 ID 续接或查询按资源不存在处理（视频为 404），与上游过期后的结果相同；Drive 里的生成视频文件保留在账户的 Drive 中。

每次运行状态事务先取得 `auth/.leases/<账户>.runtime.lock`，每 25ms 尝试一次，等待上限为 2 秒；携带调用方 context（Go 取消上下文）的事务在调用方取消或 deadline 更早到达时立即结束。取得锁后重新读取当前磁盘值，只合并目标字段，以临时文件原子替换 `runtime-state.json`，再同步内存状态与资源归属。锁等待失败、读取失败、写回失败和 unlock 失败均返回原始错误链。

生成成功后只把已验证模型资格与账号全局 `*` 的 `checked_at` 往后推的写入推迟（`aistudio/model_access_deferral.go`）：这个作用域已是已验证且没有冷却、账号全局 `*` 上没有要清除的冷却（短的分钟限额或限流冷却本来就只推进 `checked_at`）、也没有可清零的连续限流档位时，成功时间记在账户上（同一作用域只留最晚的一个），并进这个账户下一次运行状态事务（读完磁盘值、执行这次修改之前按成功时的规则并入，之后取得租约更早的 429 照旧判为过时），最多 30 秒后由计时器写出；生成服务停止与进程关闭时全部写出并改回每次立即写。状态变化、清除冷却、清零档位的成功照旧立即写。进程被强杀时每个账号最多丢失 30 秒内的 `checked_at` 推进

调度器按实时模型方法、capability、AccessModes 和账户权益选择候选，优先使用已经成功调用目标 scope（模型资格与冷却的状态记录范围）的预热账户，再按目标模型最近一次真实首事件耗时排序。Code 7 保留已有账户和模型成功记录。常驻 Worker 优先覆盖可调用模型更多的账户。预热数量低于上限时提升待机账户，预热账户均忙时等待并发槽位。同账号 WAA proof 串行生成，已准备的 MakerSuite HTTP 请求并发执行；首个活动请求获取 `.leases/<邮箱>.lock`，最后一个释放。Drive file、Veo operation 与产物 file 始终使用创建账户。

### 账户权益

`GetAiStudioBenefitTier` 请求为 `[]`，响应 field 1 的枚举映射如下。`[]`、`[null]` 和 `[0]` 均表示 Free；响应存在后续字段时，权益仍由 field 1 决定。

| 值 | 权益 | RPC Header |
| ---: | --- | --- |
| 0 | Free | 无 |
| 1 | Pro | `X-AIStudio-G1-Tier: TIER1` |
| 2 | Ultra | `X-AIStudio-G1-Tier: TIER2` |
| 3 | Plus | `X-AIStudio-G1-Tier: TIER0` |

官网为 `GenerateContent`、`CountTokens`、Interaction、Code Assistant 与 Veo RPC 注入该 header。模型 field 83 描述访问方式：`1` 为付费 API key，`3` 为 Pro/Ultra 订阅，`4` 为 Ultra 订阅。公开模型目录合并全部账户的实时 `ListModels` 记录（只有 `1` 的模型本服务调用不了，不列入公开目录，见第 7 节的模型目录说明）；账户调度使用 AccessModes、BenefitTier 与成功调用历史选择具体账户。号池划分（见下段）不改变权益：`ULTRA_INCLUDE_PRO=true` 时并入 Ultra 号池的 Pro 账户仍发 `X-AIStudio-G1-Tier: TIER1`，access mode `3` 的模型 Pro 与 Ultra 账户都可服务，只有 access mode `4`（Ultra 订阅）可用的模型仍只由 Ultra 账户服务。目录不一定标注这些访问模式（Build 独有的模型在 Build 目录里也没有这一列），本服务另有按配置的权益规则在其上收窄：`ULTRA_ONLY_MODELS`（默认 `gemini-4-carbon`）里的模型只分给权益为 Ultra 的账户，`PAID_ONLY_MODELS`（默认 `gemini-3.1-pro-preview`）里的只分给 Pro 与 Ultra，按真实权益判断（并入 Ultra 号池的 Pro 仍是 Pro，权益未读取按 Free），只影响选号与模型列表，不改变请求形态（权益请求头、Build 是否一次性返回）；见 README 的“Ultra 号池”。

账户按当前权益、`PRO_POOL` 与 `ULTRA_INCLUDE_PRO` 分为三个号池：权益为 Ultra 的账户组成 Ultra 号池；`PRO_POOL=true`（默认）时权益为 Pro 的账户组成 Pro 号池，`PRO_POOL=false`、`ULTRA_INCLUDE_PRO=true` 时并入 Ultra 号池（付费号池，`PRO_POOL=true` 时 `ULTRA_INCLUDE_PRO` 不生效）；其余账户（Free、Plus 与尚未读取权益的账户，`benefit_tier_known=false`）组成普通号池。`/ultra` 前缀的请求只在 Ultra 号池内选号，`/pro` 前缀的请求只在 Pro 号池内选号（不借用其他号池，`PRO_POOL=false` 时 `/pro` 返回 404）；`ULTRA_EXCLUSIVE=true`（默认）时普通路径只在普通号池内选号，为 `false` 时普通路径不限号池（`PRO_POOL=true` 时为普通号池与 Ultra 号池，不用 Pro 账户）。号池限定作用于全部选号、模型存在性校验、公开模型目录与别名解析、换号、通道回退、文件复制与上传候选；不和请求关联的预热、轮换、登录检查不限号池。权益在目录同步或运行状态刷新后变化、或 `ULTRA_INCLUDE_PRO` 保存后切换时，账户立即按新的划分归入号池（开关不需要重启生成服务）。`ULTRA_EXCLUSIVE=true` 且 `ULTRA_INCLUDE_PRO=true` 时普通路径不再使用 Pro 账户：只有 Pro、Ultra 账户能服务的模型（access mode `3`、`4`；只在 Build 通道提供的模型如 `gemini-4-argon` 不按权益判断，只看哪些账户的 Build 目录列出它，普通号池里没有这样的账户时同样如此）不再出现在普通路径的公开模型目录里，普通路径上输入超限后的更高权益重试也不会再选到 Pro 账户。Worker 按同样的划分计入普通分区或 Ultra 分区，两个分区分别受 `WARM_WORKER_LIMIT`/`MAX_ACTIVE_WORKERS` 与 `ULTRA_WARM_WORKER_LIMIT`/`ULTRA_MAX_ACTIVE_WORKERS` 约束，淘汰与轮换不跨分区。

## 3. WAA challenge、官方 VM 与 fresh proof

受保护请求使用以下链路：

```text
Waa/Create
  -> decode challenge
  -> load interpreter by current hash
  -> initialize official VM lifecycle
  -> SHA-256(binding prompt) as lowercase hex
  -> snapshot({TYb:{content:<DIGEST>}})
  -> write fresh proof into request
  -> send protected MakerSuite RPC
```

`WAA_BACKEND=camoufox` 时官方 VM 运行在账户固定指纹的 Camoufox 页面，受保护请求由页面原生 `fetch` 发送；`WAA_BACKEND=go` 时 VM 运行在服务进程内的 goja 与 Firefox 形状宿主中，受保护请求由 Go HTTP 以 Firefox 152 网络形状发送。bootstrap、challenge 解码、解释器、初始化参数、宿主、生命周期、失败处理与上游变化的定位方法见 [WAA 实现](waa.md)。

`Waa/Create` 请求是 JSON+protobuf 数组。Worker 启动时只带 request key，VM 刷新时追加当前 interpreter hash 与上一 VM 的无绑定 snapshot：

```json
["lmnUSbltwc5ULv48iKLX"]
["lmnUSbltwc5ULv48iKLX", "<INTERPRETER_HASH>", "<PREVIOUS_SNAPSHOT>"]
```

响应外层索引 `1` 是 Base64 challenge，解码后每个字节加 `97`，得到 message ID、interpreter、program、全局函数名与 client experiments 状态。interpreter 按 hash 缓存，摘要为 SHA-256 的 Base64URL 无 padding 编码；program 属于当前 Create 生命周期，proof 绑定当前 prompt 摘要与 VM 内部状态，每个请求生成新的 proof。

snapshot 的底层输入是四槽数组，首槽承载 binding：

```javascript
[{content: sha256(bindingPrompt)}, undefined, undefined, undefined]
```

返回值是 `!` 开头的 proof。`GenerateContent` 与 `CreateInteractionStream` 写入 field 5，Build 代理写入 field 3，`GenerateVideo` 写入 field 8，Bidi 的每个客户端 wire 写入 field 6；原请求的其他槽位保持不变。各 RPC 的 binding prompt 见 [WAA 实现](waa.md)，GenerateContent 按 contents 和 parts 原顺序以单个空格连接。

`Waa/Ping` 请求和成功响应：

```json
["lmnUSbltwc5ULv48iKLX", "<BOTGUARD_RESPONSE>"]
[]
```

field 1 是 `request_key`，field 2 是 `botguard_response`。正确 proof、损坏 proof、省略 field 2、错误 request key 与无账户认证均可返回 HTTP 200 和 `[]`。Ping 成功表示 WAA RPC、API consumer identity 与字段类型可达；Worker VM、snapshot proof、binding、账户会话、模型资格和 GenerateContent 接受状态由实际受保护业务 RPC 判定。

生成服务启动时按配置的常驻数与启动并发数预热账户 WAA Worker。一个账户 Worker 为该账户的所有普通生成模型提供 proof，业务模型切换直接复用当前 Worker；同一账户的 snapshot 串行执行。

## 4. ListModels、CountTokens 与 GenerateContent 请求

### ListModels

请求正文：

```json
[]
```

响应根形状为 `[[<MODEL_ROW>, ...]]`。模型列表位于 field 1，后续根字段不改变模型目录。模型行字段：

| JSON 索引 | protobuf field | 内容 |
| ---: | ---: | --- |
| 0 | 1 | `models/<MODEL_ID>` |
| 2 | 3 | 版本 |
| 3 | 4 | 显示名称 |
| 4 | 5 | 描述 |
| 5 | 6 | 输入 token 上限 |
| 6 | 7 | 输出 token 上限 |
| 7 | 8 | 支持的方法 |
| 8 | 9 | 默认 temperature |
| 9 | 10 | 默认 topP |
| 10 | 11 | 默认 topK |
| 56 | 57 | 模型别名 |
| 64 | 65 | 主能力码 |
| 66 | 67 | TTS voice 列表 |
| 70 | 71 | Veo 配置 |
| 71 | 72 | thinking 默认配置 |
| 74 | 75 | 次能力码 |
| 75 | 76 | 图片宽高比码 |
| 76 | 77 | 图片输出分辨率码 |
| 77 | 78 | Paid 标记，值 `2` 时显示 Paid |
| 78 | 79 | Interaction 配置：索引 2 为后台任务，索引 3 类型 `1` 为 agent、`2` 为模型 |
| 82 | 83 | 模型访问方式 |
| 90 | 91 | 图片默认分辨率码（官网没改分辨率时发送的那一档，码值同图片分辨率，另有 `5=8K`；只对 NB3 范围的行记下，见下文） |

能力码映射：

| 码 | 能力 | 码 | 能力 |
| ---: | --- | ---: | --- |
| 1 | chat model | 9 | code execution |
| 10 | function declarations | 12 | Google Search |
| 13 | URL Context | 20 | Veo route |
| 21 | image route | 25 | thinking |
| 26 | live route | 35 | thinking budget |
| 37 | speech route | 43 | media resolution |
| 47 | aspect ratio | 49 | output resolution |
| 52 | thinking level | 53 | music route |
| 54 | image search | 58 | Google Maps |
| 59 | thinking summaries（思考摘要） | 85 | TTS 分段说话人 |
| 46 | Live 实时翻译 | | |

未知能力码按原值保留为 `capability_code_<N>` 或 `secondary_capability_code_<N>`。能力码 18（官网 EnhancedCivicAnswers）没有语义键，只保留为 `capability_code_18`；GenerateContent 据它决定 generation config 第 14 项发不发（见 [GenerateContent](#generatecontent)）。

公开模型对象为已知主能力码增加以下语义键：

| 码 | capability 键 | 码 | capability 键 |
| ---: | --- | ---: | --- |
| 1 | `chat_model` | 9 | `code_execution` |
| 10 | `function_declarations` | 12 | `google_search` |
| 13 | `browse` | 20 | `video_route` |
| 21 | `image_route` | 25 | `thinking` |
| 26 | `live_route` | 35 | `thinking_budget` |
| 37 | `speech_route` | 43 | `media_resolution` |
| 47 | `aspect_ratio` | 49 | `output_resolution` |
| 52 | `thinking_level` | 53 | `music_route` |
| 54 | `image_search` | 58 | `google_maps` |
| 59 | `thinking_summaries` | 74 | `transcription_word_timestamps` |
| 76 | `transcription_language_codes` | 77 | `transcription_output` |
| 80 | `transcription_speaker_labels` | 81 | `transcription_custom_vocabulary` |
| 84 | `transcription_smart` | 85 | `speech_metadata` |
| 46 | `speech_translation` | 91 | `output_continuation` |

每个主能力码都保留为 `capability_code_<N>`，同时为上表中的已知码增加语义键；次能力码保留为 `secondary_capability_code_<N>`。

能力码 59 为思考摘要（与上游 Mag1cFall/AIStudio2API 591c81f 起的 `thinking_summaries` 相同；原先误称 `interaction_route`），会思考的普通文本模型也会带（Omni 1.1 的目录为 `{1,25,52,59}`）。模型是否经 CreateInteractionStream 生成只看目录 field 79（语义键 `interactions_api`）：文本对话模型的判定（后缀别名、`long-` 自动续写、额度用完改用其他模型的目标筛选）与 Build 通道的模型索引都不再因能力码 59 把模型当成 Interaction（Omni）模型。

图片与视频选项使用枚举码：

| 类型 | 码值映射 |
| --- | --- |
| 图片/视频宽高比 | `1=1:1`、`2=9:16`、`3=16:9`、`4=3:4`、`5=4:3`、`6=3:2`、`7=2:3`、`8=5:4`、`9=4:5`、`10=21:9`、`11=9:21`、`12=1:4`、`13=4:1`、`14=1:8`、`15=8:1` |
| 图片分辨率 | `1=1K`、`2=2K`、`3=4K`、`4=512`（field 77 里的 `5=8K` 不列进 `image_output_resolutions`，见下文 NB3 范围） |
| 视频时长 | `1=5s`、`2=6s`、`3=7s`、`4=8s`、`5=4s` |
| 视频分辨率 | `1=720p`、`2=1080p`、`3=4k`、`4=368p`、`5=360p` |

Veo field 71 的宽高比、时长和分辨率分别位于子索引 `4`、`5`、`9`；子索引 `7` 含 `3` 而子索引 `9` 没有列出分辨率时，`video_output_resolutions` 取官网提供的 `720p`、`1080p`、`4k`（与上游 Mag1cFall/AIStudio2API 相同）；子索引 `7` 含 `4` 时模型接受起始帧与尾帧，含 `5` 时接受参考图，公开为 `video_inputs` 的 `frames` 与 `reference_images`。Omni 的 field 71 子索引 `10` 为时长滑块的下限、上限、步长与默认值（秒），公开为 `video_duration_range` 的 `min=`、`max=`、`step=`、`default=` 四项；子索引 `11` 为帧率，`1` 公开为 `24fps`；field 85 为视频任务，`1`–`5` 公开为 `text_to_video`、`image_to_video`、`reference_to_video`、`edit`、`extend`。这四项（`video_inputs`、`video_duration_range`、`video_frame_rates`、`video_tasks`）取值不是整数数组时只省略该项，不让整个目录解析失败；每个账户原始目录里 `video_output_resolutions` 的第一项为该账户 Omni 的默认分辨率。TTS field 67 是 repeated voice row，每行索引 `0` 为 voice name。thinking field 72 的默认 level 位于子索引 `5`。

field 57 alias 可以是 `["models/<ALIAS>"]`，也可以是 repeated row；row 形状时取每行索引 `0` 并移除 `models/` 前缀。公开 `capability_options` 的键全集为 `aliases`、`voices`、`image_aspect_ratios`、`image_output_resolutions`、`video_aspect_ratios`、`video_durations_seconds`、`video_output_resolutions`、`video_inputs`、`video_duration_range`、`video_frame_rates` 和 `video_tasks`；没有值的键省略。公开的目录（`/v1/models`、`/v1beta/models` 与管理页模型详情）是各账户目录的合并结果，只有一个账户时也一样：每个键的取值按字符串排序去重，不代表上游顺序。Omni 的默认分辨率取所选账户原始目录 `video_output_resolutions` 的第一项（官网一般为 `360p`），在公开列表里看不出。`video_duration_range` 合并后同名项可能出现多次，使用时按数值取各账户都能接受的范围：下限取最大值、上限取最小值、步长取最大值，默认值取落在范围内的最大一个（都不在范围内时换成范围内最接近的）；范围为空时协议层不调整时长，交给发送前按所选账户的目录调整。Omni 的公开目录示例：

```json
"capability_options": {
  "video_aspect_ratios": ["16:9", "9:16"],
  "video_output_resolutions": ["1080p", "360p", "4k", "720p"],
  "video_duration_range": ["default=10", "max=15", "min=4", "step=1"],
  "video_frame_rates": ["24fps"],
  "video_tasks": ["edit", "extend", "image_to_video", "reference_to_video", "text_to_video"]
}
```

示例中的时长范围为示意，以实时目录为准。

**NB3 范围（gemini-nano-banana-3 这一代图片模型）**：图片模型（能力码 21、没有视频码 20）满足以下任一条时算在 NB3 范围（`aistudio.ImageV3Model`）：field 91 的默认分辨率在 2K 及以上，或带能力码 102（能指定背景）。默认 1K 的图片模型带了 field 91 也不算（与原先的默认分辨率相同），例如带 field 91=1 的 nano-banana-2.1 照旧。编码层按所选账户自己的目录行判断，协议层按各账户合并后的目录判断（能力码取或、默认分辨率取较大的一档）。只对 NB3 范围的行记下的几项：

- field 91（默认分辨率）：`1=1K`、`2=2K`、`3=4K`、`4=512`、`5=8K`；不是整数（字符串、对象、数组）或不在表里时当没有，不让整份目录失败；
- field 77 的码 `5`（8K）：`image_output_resolutions` 照旧不列（8K 暂不对外），`/v1/images/generations` 按它决定能不能选到 8K（见 [NB3 的图片请求](#nb3-的图片请求)）；
- 能力码 102：能指定背景。所选账户的目录行属于 NB3 范围且带码 102 时，才发送 GenerationConfig field 27 的背景，否则不发并写一行请求说明（见 [GenerateContent](#generatecontent) 的 field 27 与 [Gemini GenerateContent](#gemini-generatecontent) 的 NB3 背景与任务一段）；
- 能力码 64：可以发送最大输出（GenerationConfig field 4）。NB3 范围的行没有码 64 时不发最大输出，与官网相同（见 [GenerateContent](#generatecontent)）。

这几项不写进模型对象的 JSON（与 `ExtraHighThinking` 相同）：账户目录指纹不变，升级后不会整批重新同步目录（图片模型的目录行带 field 79 时例外，见 [Omni Interaction](#omni-interaction)）。默认分辨率与 8K 进目录内容键，只差这两项的两份含 NB3 的目录不共用一份；不在范围的行（含带 field 91=1、分辨率列表含码 5 的旧图片模型）这几项全为空，内容键、共用目录与合并结果与原先相同。

### CountTokens

纯文本且无 system：

```json
["models/<MODEL_ID>", [<CONTENT>, ...]]
```

含 system、inline data、外部媒体或 Drive file：

```json
["models/<MODEL_ID>", null, ["models/<MODEL_ID>", [<CONTENT>, ...], null, null, null, <SYSTEM>]]
```

请求形状选择：

| 条件 | 根结构 | GenerateContent 子消息位置 |
| --- | --- | --- |
| 纯文本 contents | `[model, contents]` | — |
| system instruction | `[model, null, generate]` | `$[2][5]` |
| function / Google tools | `[model, null, generate]` | `$[2][6]` |
| inline data、external media、Drive、function call/result、code result | `[model, null, generate]` | `$[2][1]` |

工具照客户端原样计入：图片模型接不了、生成时会去掉的工具（见[函数与 Google 工具](#函数与-google-工具)）在 countTokens 里不去掉，计数会多算这些工具声明（计数不校验工具，不会因此报错）。对话历史里的函数调用、函数结果与代码执行同样照原样计入，不像生成请求那样为目录没有码 10 的图片模型改为文本。

包含 system 与函数声明的完整计数请求：

```json
[
  "models/gemini-3.6-flash",
  null,
  [
    "models/gemini-3.6-flash",
    [
      [
        [[null, "调用 ping 检查服务"]],
        "user"
      ]
    ],
    null,
    null,
    null,
    [
      [[null, "你是诊断助手"]],
      "user"
    ],
    [
      [null, [["ping", "检查服务"]]]
    ]
  ]
]
```

响应为单元素数组：

```text
[<INPUT_TOKEN_COUNT>]
```

索引 `0` 是权威输入 token 数。其他槽按不透明协议字段保留。

### Content、Part 与 system

Content 形状：

```json
[[<PART>, ...], "user|model"]
```

带 finish reason 的模型完成帧可以使用 `[null,"model"]`，该帧只提供终止状态与 usage。

客户端 tool result 使用 `user` role。Part 字段：

| JSON 索引 | protobuf field | 内容 |
| ---: | ---: | --- |
| 1 | 2 | 文本 |
| 2 | 3 | inline data（Blob）`[mime, base64]`；带显示名时为 `[mime, base64, null, null, null, "inline-media-<N>"]`（Blob field 6） |
| 5 | 6 | Drive file `[fileId]` |
| 6 | 7 | 外部媒体 `[mime, url]` |
| 7 | 8 | executable code `[languageCode, code]` |
| 8 | 9 | code execution result `[outcomeCode, output]` |
| 10 | 11 | function call `[name, Struct, callId?]` |
| 11 | 12 | function result `[name, Struct, callId?]` |
| 12 | 13 | thought boolean |
| 14 | 15 | thought signature |
| 22 | 23 | transcription metadata `[text, speaker?, timestamp spans?]` |

内联附件的显示名（Blob field 6，原项目 Mag1cFall/AIStudio2API v0.3.17 照官网对齐）：整个请求的内联数据按对话顺序（各角色、各轮）从 1 累计编号，用户轮的写成 `inline-media-<N>`，模型轮与工具结果轮的只占序号、不带名字；文本、Drive file、外部媒体等不占序号。编号规则与内联附件上传到 Drive 时起文件名的规则相同（见 [Drive 上传与文件 Part](#drive-上传与文件-part)）：上传成功后这些 Part 换成 Drive file Part，不带显示名；账户没有 Drive 授权、存储空间已满等改为内联发送时，对话没有截断的话用户轮的 Blob 带上同一个名字。上传按完整对话编号，Responses `truncation: auto` 删掉最早的轮次后，编码按截断后实际发送的对话重新从 1 编号，名字可能与上传时的文件名不同（内联发送时并没有这个名字的 Drive 文件，不冲突；原项目同样先截断再编码）。CountTokens 与 GenerateContent 共用这套编码，计数请求同样带显示名。显示名只写进请求体，不进 WAA binding：binding 里的内联数据照旧只是原字节的 Base64，binding 原文与加显示名之前逐字节相同。

system instruction：

```json
[[[null, "<SYSTEM_TEXT>"]], "user"]
```

客户端的系统提示在协议转换之后、按工具设置追加要求之前统一整理一次（协议层 `prepareClientSystem`，各生成入口与 Gemini `countTokens`、Anthropic `count_tokens` 相同，计数与实际发送的内容一致）：删除 Claude Code 写在系统提示开头的计费归属行（`x-anthropic-billing-header: cc_version=…; cc_entrypoint=…;`，随客户端版本变化、对 Gemini 没有意义，一变就让整段系统提示前缀无法复用上游缓存）。只按行首前缀匹配，只删前缀与其后以分号结尾的 `key=value` 字段（值里没有空白；最后一个字段没有分号时只在它一直到行尾时才删）：这一行没有别的内容时整行删除；同一行在字段之后还有文本时保留这些文本——Gemini 把 `systemInstruction` 的多个 part 首尾相连，经 claude-code-router、LiteLLM 等转换器转来的计费块（不以换行结尾）会和下一段（身份句或正文）粘成一行，字符串形式的系统提示里也可能已经这样粘在一起，整行删除会连带删掉它们（这种同一行的处理对 Gemini 与字符串形式照旧适用）。OpenAI Chat 与 Responses 的 system、developer 消息为 content 数组时各段文本以换行拼接（照原项目 v0.3.18；空文本占位不算，各段不去首尾空白，段末已有换行时多一行空行；原先首尾相连），自成一段的计费块因此自成一行、整行删除；多条 system 消息之间照旧以换行拼接，`instructions` 与 Anthropic 的 system 块不变。其余内容逐字节不变，删除后只剩空白时不发送系统提示；删除时在该请求的管理日志按 INFO 记一行（不写原文，见 [logging.md](logging.md)）。之后再按 `OMNI_IGNORE_SYSTEM_PROMPT` 处理 Omni 视频模型。不带这一行的请求不变。本服务的 Live 不接受系统提示，不涉及。系统提示不参与 WAA binding。

### GenerateContent

根消息字段：

| JSON 索引 | protobuf field | 内容 |
| ---: | ---: | --- |
| 0 | 1 | `models/<MODEL_ID>` |
| 1 | 2 | contents |
| 2 | 3 | safety settings |
| 3 | 4 | generation config |
| 4 | 5 | fresh WAA proof |
| 5 | 6 | system instruction |
| 6 | 7 | tools |
| 10 | 11 | 固定值 `1`；按官网自动续写编码时省略（见[不带前缀的官网分段](#不带前缀的官网分段能力码-91)与[自动续写与抗截断](#自动续写与抗截断long--前缀)） |
| 13 | 14 | `[[null,null,<TIMEZONE>]]` |
| 14 | 15 | 用户 Cloud API key，免费网页链保持 `null` |
| 16 | 17 | 官网自动续写的续写 token（只在续写轮，根数组共 17 项） |

根数组末尾没有值的项不发送（与官网的 JSPB 序列化一致，原项目 Mag1cFall/AIStudio2API v0.3.18），至少保留到 field 5：Worker 把 fresh WAA proof 写进这一项（`ProofField` 5，根数组不到 5 项时 Worker 拒绝准备）。普通请求以 field 11 的 `1` 结尾（共 11 项），同时使用内置工具与函数调用时以 field 14 结尾，官网自动续写的续写轮以 field 17 结尾，这些都不受影响；官网自动续写的第一轮省略 field 11，原先后面跟着一串 `null`、仍是 11 项，现在截到最后一项有值的字段：带工具（函数声明或内置工具，field 7）时到 field 7，只有系统提示时到 field 6，都没有时到 field 5。中间没有值的项照旧写 `null`，字段、取值与顺序都不变。`tool_choice` 为 `none`（tools 为空）时 field 7 同样留空。CountTokens 与 Build 通道有自己的编码，不受影响。

safety settings：

```json
[
  [null, null, 7, 5],
  [null, null, 8, 5],
  [null, null, 9, 5],
  [null, null, 10, 5]
]
```

每项为 `[null, null, 类别, 阈值]`，编号与 Gemini API 枚举相同：类别 `HARM_CATEGORY_HARASSMENT`=7、`HATE_SPEECH`=8、`SEXUALLY_EXPLICIT`=9、`DANGEROUS_CONTENT`=10、`CIVIC_INTEGRITY`=11；阈值 `BLOCK_LOW_AND_ABOVE`=1、`BLOCK_MEDIUM_AND_ABOVE`=2、`BLOCK_ONLY_HIGH`=3、`BLOCK_NONE`=4、`OFF`=5。非图片模型默认发送上面 7–10 四类 `OFF`，Gemini 协议请求中的类别按名称（不区分大小写）覆盖或追加，未列出的类别保持 `OFF`；图片模型只发送请求中的类别，没有时为 `null`。上游对 `HARM_CATEGORY_UNSPECIFIED`（0）与 `DEROGATORY` 至 `DANGEROUS`（1–6）返回 400，这些类别与其他未知类别或阈值在选号前跳过并记一条 WARN（最多逐条列出 8 条、其余计数，过长的名称截断；排查记录同时写入时间线），其余设置照常发送；阈值 `HARM_BLOCK_THRESHOLD_UNSPECIFIED` 沿用默认值。

generation config 字段：

| JSON 索引 | protobuf field | 内容 |
| ---: | ---: | --- |
| 1 | 2 | stop sequences |
| 3 | 4 | max output tokens |
| 4 | 5 | temperature |
| 5 | 6 | topP |
| 6 | 7 | topK |
| 7 | 8 | response MIME type |
| 8 | 9 | response schema |
| 13 | 14 | EnhancedCivicAnswers：模型目录主能力码含 18、且 response modalities 不含 AUDIO（`3`）时为 `1`，否则留空 |
| 14 | 15 | response modalities：TEXT=`1`、IMAGE=`2`、AUDIO=`3` |
| 15 | 16 | speech config |
| 16 | 17 | thinking config `[1, budget?, null, level]` |
| 17 | 18 | media resolution：LOW=`1`、MEDIUM=`2`、HIGH=`3` |
| 18 | 19 | seed |
| 26 | 27 | image config `[aspectRatio?, imageSize?, background?, task?]`：背景 auto=`1`、transparent=`2`、opaque=`3`，任务 upscale=`1`、svg_layering=`2`（原项目 v0.4.1）；背景与任务只发给 NB3 范围的目录行（见 [ListModels](#listmodels)），背景另要所选账户的目录行有能力码 102；末尾没有值的项不发 |
| 31 | 32 | transcription config |
| 45 | 46 | 官网自动续写开启为 `1`（只在按官网自动续写编码时，generation config 补到 46 项） |

generation config 末尾没有值的项同样不发送（原项目 v0.3.18）：数组以最后一项有值的字段结尾。按上表各字段的位置，只有第 14 项留空（见下文）、后面又没有思考、输出模态、语音、媒体分辨率、seed、画图与转写配置时末尾才有空项，这时数组到前面最后一项有值的字段为止（通常是 field 4 的 max output，如 `[null,null,null,8192]`）；其余请求原本就以有值的一项结尾，不受影响。只去掉 `null`：客户端有意发送的 0、空串与空数组照常发送，例如不带能力码 18 的模型收到 temperature 0（没有 top_p、top_k）时为 `[null,null,null,8192,0]`，seed 0 照旧是第 19 项。按官网自动续写编码时照旧补到 46 项、以 field 46 结尾。Build 通道从同一份 generation config 按下标取值，下标超出数组时按没有值处理，请求体不变。

生成参数校验：

| 参数 | 默认来源 | 有效值 |
| --- | --- | --- |
| max output | ListModels field 7 | `1..model.outputTokenLimit`，超过时按上限发送；按官网自动续写编码时为累计上限，可以超过它（见[不带前缀的官网分段](#不带前缀的官网分段能力码-91)） |
| temperature | ListModels field 9 | `0..2` |
| topP | ListModels field 10 | `0..1` |
| topK | ListModels field 11 | 非负整数 |
| thinking level | ListModels field 72 | Low=`1`、Medium=`2`、High=`3`、Minimal=`4`、Extra High=`5`（ListModels 编号；请求里写 `6`，见下文） |
| thinking budget | 请求值 | 模型能力码包含 thinking budget |

`reasoning_effort` / `thinkingLevel` / Anthropic `output_config.effort` 接受 `none`、`minimal`、`low`、`medium`、`high` 与 `xhigh`；`extra_high`、`extra-high`、`extrahigh`（Gemini 枚举 `EXTRA_HIGH`）、`max`（Anthropic 最高档）、`maximum`、`highest` 同 `xhigh`（Extra High，原先归为 `high`），`min` 同 `minimal`，`off`、`disabled` 同 `none`，`auto` 等其他写法按未设置。

Extra High 在 ListModels field 72 的默认等级（子索引 5）与等级列表（子索引 6）中为 `5`，GenerateContent 请求的 GenerationConfig field 17 第 4 项写 `6`（上游 Mag1cFall/AIStudio2API a68acad 抓包；`xhigh` 与目录默认等级 `5` 都按 `6` 发送，其他等级编号相同）；Live setup 的 GenerationConfig 是同一个结构，目录默认等级为 `5` 时同样写 `6`。等级列表没有列出 `5`（包括目录没有等级列表）、目录默认等级也不是 `5` 时 `xhigh` 按 High（`3`）发送、High 也没有时取最接近的等级，不给不支持的模型发 `6`；目录默认等级为 `5` 的模型不带思考参数时本来就发 `6`，即使等级列表为空或没有列出 `5`，`xhigh` 同样发 `6`（原先按 `3`，比默认还低）；思考预算换算不会得到 Extra High，只支持预算的模型收到 `xhigh` 按 high 的预算。模型目录列出 Extra High（等级列表含 `5` 或默认等级为 `5`，与 `xhigh` 是否按 `6` 发送用同一个判断 `extraHighThinkingSupported`）时 `aistudio.Model.ExtraHighThinking` 为真（多账户合并取或，不写进 JSON：账户目录指纹不变），公开模型列表只给这类模型列出 `-xhigh` 别名。`none` 在只支持 thinking budget 的模型使用预算 0，支持 thinking level 的模型使用最低可用 level，不支持思考的模型忽略该值。模型只有 thinking budget 能力时，显式 effort 需要同时提供 budget；模型只有 thinking level 能力时，显式 budget 退化为 level。两类能力都缺少时返回参数错误。

response modalities：

`wire` 指发送给上游的原始数组字段。

| 输出 | wire | 默认路由 |
| --- | --- | --- |
| text | `[1]` | chat |
| image | `[2]` | image route |
| image + text | `[2,1]` | 显式组合请求 |
| audio | `[3]` | speech / music route |

generation config 第 14 项按原项目 Mag1cFall/AIStudio2API v0.3.17 照官网对齐（原先一律写 `1`）：目录明确不带能力码 18 的模型、以及请求音频输出（TTS 等）时留空；图片、图片加文本输出照常写 `1`。留空后它就是末尾的空项时连同前面的空项不发送（见上文 generation config 末尾一段，v0.3.19 评估的 T1，12-10 起；原先留空但数组长度不变，末尾多出一串 `null`）。Playground 生成总是先取到账户目录里的模型条目（目录没载入时先载入，目录里没有这个模型时报模型不存在、不发请求），所以实际发送时都按目录的能力码判断；不带目录信息的默认值（只在测试与 Build 的参数校验里出现）按带能力码 18 处理，与原先一样写 `1`（音频输出时同样留空）。这一判断只在生成时由能力码推出，不写进目录写盘缓存的内容键。

AUDIO 采用独立输出模态。JSON Schema type code 为 string=`1`、number=`2`、integer=`3`、boolean=`4`、array=`5`、object=`6`；schema 支持 format、description、nullable、enum、items、properties、required 和 field 23 `propertyOrdering`。

以下最小组合请求包含 system、文本、函数声明、generation config、WAA proof 与账户时区。连续空槽保持在同行，字段含义查上表：

```json
[
  "models/gemini-3.6-flash",
  [
    [
      [[null, "调用 ping 检查服务"]],
      "user"
    ]
  ],
  [
    [null, null, 7, 5],
    [null, null, 8, 5],
    [null, null, 9, 5],
    [null, null, 10, 5]
  ],
  [null, null, null, 512, 0.2, 0.95, 40, null, null, null, null, null, null, 1],
  "!WAA_PROOF",
  [
    [[null, "你是诊断助手"]],
    "user"
  ],
  [
    [null, [["ping", "检查服务"]]]
  ],
  null,
  null,
  null,
  1,
  null,
  null,
  [[null, null, "Asia/Taipei"]]
]
```

## 5. 增量流、思考、usage、来源与错误

`GenerateContent` 返回持续增长的 JSON+protobuf 根数组，根索引 `0` 是 repeated frames。帧结构：

| 路径 | 内容 |
| --- | --- |
| `$[0][frame][0]` | candidates |
| `$[0][frame][0][0][0]` | candidate content |
| `$[0][frame][0][0][1]` | finish reason code |
| `$[0][frame][0][0][3]` | finish message（上游对结束原因的说明，如 `MALFORMED_FUNCTION_CALL` 的具体问题；不是字符串时忽略） |
| `$[0][frame][0][0][6]` | citations |
| `$[0][frame][0][0][7]` | grounding metadata |
| `$[0][frame][2]` | usage |
| `$[0][frame][4]` | 生成标记 `[id, 序号]`，同一流交错多条生成时出现 |
| `$[0][frame][7]` | response ID |
| `$[0][frame][3]` 且 frame 0 为空 | interaction metadata |
| `$[0][frame][1]` 且 frame 0 为 null 或候选为空数组 | prompt feedback：`[0]` 为 block reason code，`[2]` 为拦截说明（block reason message，不是字符串时忽略） |

传输正文是一个 JSON 根值，网络 chunk 提供字节；解码器在 `$[0]` 中每出现一个完整 repeated frame 时立即消费该 frame。每个内容帧包含一个 candidate，candidate content 为 `[[parts...], "model"]`。完成帧可以同时携带最后一组 Part、usage、response ID 和 finish reason，根数组解析完成后结束读取。

上游有时在同一个流里交错发出两条独立生成（上游 Mag1cFall/AIStudio2API bd7f202）：流首帧 frame 0 为 null、索引 `5` 为 `[id, 0]`，每条生成的内容帧在索引 `4` 带各自的生成标记 `[id, 序号]`，并各有正文、函数调用、usage 与 finish reason，流尾为每条生成各一个 frame 0 为 null、索引 `4` 为生成标记的帧。解码器（`FrameDecoder.Decode`）只保留第一个出现候选帧（frame 0 不为 null、候选不为空）的生成（只带用量的空候选帧 `[[],null,[用量],null,[id, 序号]]` 不决定保留哪条，否则另一条生成的用量帧先到时，随后真正出内容的那条会被整条丢弃；锁定前读到的用量被保留那条随后的用量覆盖），其他标记的帧整帧丢弃（包括它们 frame 0 为 null 的流尾帧，那里的 prompt feedback 不会让保留的生成按拦截结束），并写一行解码容错日志 `同一流交错多条生成，只保留第一条，已丢弃其他生成的帧`（位置 `$[0][][4]`，同一请求只写一次）；原先两条都解码，正文与函数调用各出现两遍、结束之后还有正文、usage 被后一条覆盖。只认恰好两项、id 为字符串或数字、序号为数字的形状，其他形状不过滤；没有生成标记的流与原先完全相同。`long-` 自动续写每一轮新建解码器，各轮按各自的生成标记判断。

从 `$[0]` 提取出的文本帧：

```json
[
  [
    [
      [
        [[null, "42"]],
        "model"
      ]
    ]
  ]
]
```

随后到达的完成帧包含 `finish=1`、usage 和 response ID：

```json
[
  [[null, 1]],
  null,
  [27, 1, 28, null, null, null, null, 0, null, 0],
  null,
  null,
  null,
  null,
  "response_01"
]
```

高频路径速查：

| 结构 | JSONPath | 内容 |
| --- | --- | --- |
| GenerateContent | `$[0]` | model |
| GenerateContent | `$[1]` | contents |
| GenerateContent | `$[3]` | generation config |
| GenerateContent | `$[4]` | WAA proof |
| GenerateContent | `$[5]` | system instruction |
| GenerateContent | `$[6]` | tools |
| GenerateContent | `$[13][0][2]` | timezone |
| response root | `$[0][frame]` | repeated frame |
| candidate content | `$[0][frame][0][0][0]` | `[[parts], "model"]` |
| candidate finish | `$[0][frame][0][0][1]` | finish reason code |
| Part text | `...parts[part][1]` | text |
| Part inline data | `...parts[part][2]` | `[mime, base64]`；GenerateContent 与 CountTokens 请求里用户轮的为 `[mime, base64, null, null, null, "inline-media-<N>"]`（Blob field 6 显示名，见 Part 字段表） |
| Part function call | `...parts[part][10]` | `[name, Struct, callId?]` |
| Part thought | `...parts[part][12]` | boolean |
| Part signature | `...parts[part][14]` | signature |
| frame usage | `$[0][frame][2]` | usage array |
| frame generation | `$[0][frame][4]` | `[id, 序号]`，交错生成时只保留第一条 |
| frame response ID | `$[0][frame][7]` | response ID |

Part 文本带 `part[12]=true` 时属于 reasoning summary，普通文本属于可见正文；带 `part[12]=true` 的内联图片是图片模型思考过程中的草图，不作为输出媒体返回，最终图片以普通 Part 另行返回；`part[14]` 是 thought signature。签名可以附在文本、函数调用或独立空 Part 上，下一轮必须原样回传。只带签名、没有其他内容的 Part（Anthropic `thinking`/`redacted_thinking` 块、Responses `reasoning` 项、Gemini 原生只带 `thoughtSignature` 的部分）按官网写法编码为空正文加签名 `[null,"",null,…,null,"<signature>"]`（`part[1]` 为空串、`part[14]` 为签名；上游流里这类 Part 就是空正文加签名，Build 通道同样写 `text:""`）；原先 `part[1]` 也省略，只有 `part[14]`。WAA binding 对这个 Part 照旧计一个空占位，不受影响：

| 公开协议 | 签名输入 | 签名输出 |
| --- | --- | --- |
| OpenAI Chat | assistant tool call 的 `extra_content.google.thought_signature` | tool call 的同名扩展字段 |
| OpenAI Responses | `reasoning.encrypted_content` 紧邻后续 `function_call` | reasoning item 的 `encrypted_content` |
| Anthropic | `thinking` 或 `redacted_thinking` block 的 `signature` | thinking block 的 `signature` |
| Gemini | 数据 Part 或独立 Part 的 `thoughtSignature` | Part 的 `thoughtSignature` |
| Gemini Interactions | `thought` 步骤的 `signature`，挂到随后的 `model_output` 或 `function_call` 上 | 函数调用、NB3 图片与图片之前的文字携带的签名，在它们之前作为 `thought` 步骤 |

OpenAI Chat 与 Gemini GenerateContent 共用一份本进程签发的函数调用签名（流式与非流式输出函数调用时登记，保留最近 4096 条）。每条都带作用域：请求的目录模型名（带后缀的别名解析为目录模型名）、号池与本服务 API key 的摘要，三者都相同才还原，另一个模型的签名可能被上游拒绝。作用域分不出对话：经 new-api 等中转时所有终端用户共用本服务的同一把 API key，所以只按调用 ID 还原。下一轮带回的调用签名缺失、为 new-api 的占位值 `context_engineering_is_the_way_to_go`（new-api 回程丢掉 `thoughtSignature`，下一轮给每条 assistant 消息的第一个 `functionCall` 写它）或 `skip_thought_signature_validator` 时补回真签名，同时改写 Part 与函数调用上的签名（编码时 Part 上的签名优先）：

- 只按“调用 ID + 函数名”还原：本服务补发的 `call_local_*`（进程内唯一）参数被改写也认，其他 ID 要求规范化参数（键排序、数值按通用写法，空参数与 `null` 同 `{}`）一致。Gemini 只给并行调用的第一个签名，其余调用登记为“已签发、没有签名”，还原时保持缺失；ID 查不到（服务重启、已淘汰、客户端改写了 ID）时同样保持原样。
- 不带 ID 的调用不还原，照原样发送占位值或跳过校验值。不按“函数名 + 参数”去找：不同用户问同一件事、同一段对话里重复检索同一关键词时，同名同参的调用很常见，按它还原会把别的对话、别的轮次的签名套上来（上游拒绝，或把另一位用户那一轮的思考上下文带进本对话）。new-api 原样带回本服务输出的调用 ID，主场景不受影响。

客户端带回的真实签名不动，还原不到时保持原样（占位值照原样发送，缺失时写 `skip_thought_signature_validator`）。还原的个数写进排查记录。上游对“签名无效”没有已确认的错误形状，不做退回占位值的重试。

图片模型的思考签名（`internal/api/image_signature.go`，只对 NB3 范围的图片模型）：公开 API 的官方说明里，回复中每张图片都带签名，图片之前有文字时思考之后的第一段文字也带签名，多轮改图时要原样带回；Google Cloud 一侧写明 Nano Banana 3 缺了返回 400，Gemini Developer API 一侧只说可能失败。AI Studio 网页协议缺签名时是否拒绝、甲账户签发的签名由乙账户带回时是否接受都没有证实（没有公开资料，也没有实测）。签名只有 Gemini 原生与 Interactions 能交给客户端，OpenAI Chat、Messages、Responses 的图片没有放签名的地方，中转把 Gemini 回复转成 Markdown 时也会丢掉，所以本服务另做登记与还原：

- 登记：五个生成入口（流式与非流式）与 `/v1/images/generations`、`/v1/images/edits`（先出图、再到聊天接口里接着改的客户端）在图片交给客户端之前，按作用域（同上：目录模型名、号池、API key 摘要）加图片内容的 SHA-256 登记它的签名，内容为客户端收到的字节（在本机转换过格式的登记转换之后的）。同一次回复里第一张图片之前的文字，签名记在这张图片的记录里，不单独按文字登记：作用域分不出对话，“这是图片”这类短句单按文字还原会套上别的对话的签名。上游没有给签名的图片也记下“没有签名”；没有图片的回复不登记。
- 还原：整理分轮、解析模型名之后（五个生成入口共用的 `prepareGenerate`），给 assistant（model）消息里没有签名或只有占位值的图片补回；它前面的文字与登记时相同（不计首尾空白；客户端拆成几段带回时连起来比较）而没有签名的同样补回。客户端带回的真实签名不动。Gemini 原生与 OpenAI Chat 入口（以及用了出图写法的 Responses 请求）把历史里的 SVG 改成源码文字，签名补在这段文字上，与客户端自己带回签名时相同。`countTokens` 不还原。
- 还原不到时图片照原样发送，请求日志写一行 WARN（见 [logging.md](logging.md)）。不写 `skip_thought_signature_validator`：官方只给函数调用写了这个用法。也不改成用户消息里的参考图。
- 存储：只在本进程的内存里，与函数调用的签名分开，签名合计最多 256 MiB、最多 2048 张图片，超过时从最久没用的淘汰，24 小时没有用到的删除；单条超过 256 MiB 的不登记。官方说明 2K PNG 的签名可以超过 2000 万字符，所以按字节限制。
- Responses 无状态多轮里的 `image_generation_call` 在图片模型上还原成模型消息里的图片（见 [Responses 的出图写法](#responses-的出图写法)），签名照上面的规则补回；客户端自己把图片放进 assistant 消息的同样。带 `previous_response_id`、`previous_interaction_id` 的续接，以及只带 `id` 引用的图片（带了内容而与保存的完全相同的也算），由本服务保存的历史给出，签名本来就在。

Anthropic redacted thinking block 以 `data` 承载同一份不透明状态；适配器在输入与输出两侧保留该值。正文块打开时单独到达的签名（流式与非流式）先暂存，正文块结束后按到达顺序输出为 `redacted_thinking`，与上一个相同的签名只输出一次，正文不会被切成多个文本块；随后是不带签名的工具调用时排在该调用之后输出（紧挨在 `tool_use` 前的 `redacted_thinking` 回传时会成为该调用的签名）。正文分片自带的签名不输出。

reasoning summary 是服务端返回的摘要文本。thought signature 作为下一轮请求的协议状态字段原样回传。

协议核心按网络顺序输出 `text`、`reasoning`、`tool_call`、`executable_code`、`code_execution_result`、`grounding`、`citation`、`media`、`thought_signature`、`usage`、`finish` 和 `error`。

### Grounding 与引用

grounding metadata 字段：

| JSON 索引 | 内容 |
| ---: | --- |
| 0 | search entry point `[renderedContent?, sdkBlob?]` |
| 1 | grounding chunks |
| 2 | grounding supports |
| 3 | retrieval metadata，动态分数位于子索引 1 |
| 4 | web search queries |
| 5 | 第二个 repeated web search query 槽 |
| 6 | Maps widget context token |

索引 `4`、`5` 按槽位与元素顺序合并并去重。

图片搜索词、图片来源里图片自己的地址，以及用量的按模态明细在公开 API 里都有（`imageSearchQueries`、`image.imageUri`、`promptTokensDetails` 等），Playground 网页协议把它们放在哪个槽位没有抓帧确认，本服务只在 Build 通道解码（见 [build.md](build.md)）；图片搜索词若放在索引 `5`，现在会并进网页搜索词。

`oneof` 表示同组字段中最多选择一种值。

grounding chunk 的 oneof 索引 `0/1/2` 分别为 web、图片来源（image）、maps；web 与 maps 的内部字段依次为 URI、title、text、place ID，图片来源依次为 source URI（图片所在网页）与 domain（按上游 Mag1cFall/AIStudio2API bd6c40f 的现场确认，原先把索引 1 当作 retrieved context）。来源为空、只有未知索引（3 及以上）或不是数组的 chunk 换成 `unknown` 占位项，保持 support 的 chunk 索引对齐（见[解码容错规则](#解码容错规则)）。support 为 `[segment, chunkIndices, confidenceScores]`，segment 为 `[partIndex,startIndex,endIndex,text]`。candidate citations 的 entries 位于 metadata 索引 0，每项 URL 在索引 2、title 在索引 3。

包含 web chunk、maps chunk、正文 support、检索分数和查询词的 raw metadata：

```json
[
  ["<div>Search results</div>", "SDK_BLOB"],
  [
    [["https://example.com/gemini", "Gemini Guide", "Protocol overview"]],
    [null, null, ["https://maps.google.com/?cid=1", "Google Taipei", "", "ChIJ_demo"]]
  ],
  [
    [[0, 0, 12, "Gemini Guide"], [0], [0.98]]
  ],
  [null, 0.91],
  ["Gemini AI Studio protocol"],
  null,
  "MAPS_WIDGET_CONTEXT_TOKEN"
]
```

Code Execution 的 language code 为 `0=LANGUAGE_UNSPECIFIED`、`1=PYTHON`。执行结果 outcome code 为 `0=OUTCOME_UNSPECIFIED`、`1=OUTCOME_OK`、`2=OUTCOME_FAILED`、`3=OUTCOME_DEADLINE_EXCEEDED`；`OUTCOME_OK` 的文本为 output，其余为 error。枚举为 `null`、缺位或不在表中时的取值，以及客户端回放这些枚举时的编码，见[解码容错规则](#解码容错规则)。

### Usage

完成帧 usage：

| 数组索引 | 语义 | 规范字段 |
| ---: | --- | --- |
| 0 | input tokens | `input_tokens` |
| 1 | visible output tokens | `output_tokens` |
| 2 | total tokens | `total_tokens` |
| 7 | tool tokens | `tool_tokens` |
| 9 | thought tokens | `reasoning_tokens` |

完整 usage 直接按上游原值返回。完成帧省略 visible output tokens 时，服务按上游 total 与其余分类字段恢复该值。完整 usage 缺失时，内置 Gemini SentencePiece tokenizer 在本地统计可观测输入、工具声明、reasoning summary 和实际输出。本地统计对 1 KB 及以上的文本按内容缓存 Token 数（最多 65,536 条，约 4 MiB），结果与不缓存时逐一相同。

OpenAI 与 Anthropic 的输入统计为 input + tool，输出统计为 visible output + reasoning。Gemini 分别投影 `promptTokenCount`、`candidatesTokenCount`、`thoughtsTokenCount` 与 `totalTokenCount`。隐藏思考用量来自上游 usage field 9；本地 fallback 统计服务端返回的 reasoning summary。

Anthropic 流式 `message_start` 写入即时输入估算，最终 `message_delta` 使用完成 usage 覆盖为权威输入与输出统计。

携带 stop sequence 的请求并行执行同账户 `CountTokens`。正文匹配实际序列时，协议核心关闭生成流，使用 `CountTokens` 的输入总数以及已输出的正文、reasoning 和工具统计构造最终 usage；计数失败时仍返回 `stop_sequence` 终态并省略 usage。

### Finish 与错误

| code | reason | code | reason |
| ---: | --- | ---: | --- |
| 0 | unspecified | 1 | stop |
| 2 | max_tokens | 3 | safety |
| 4 | recitation | 5 | other |
| 6 | language | 7 | blocklist |
| 8 | prohibited_content | 9 | spii |
| 10 | malformed_function_call | 11 | image_safety |
| 12 | unexpected_tool_call | 13 | too_many_tool_calls |
| 14 | image_prohibited_content | 15 | image_other |
| 16 | no_image | 17 | image_recitation |
| 18 | missing_thought_signature | 19 | malformed_response |
| 22 | continuation | 其他整数 | `provider_<code>` |

错误响应根形状为 `[null,[code,message,...]]`。HTTP 200 的流在帧列表之后也可能带 google.rpc 状态：`[[帧...],[code,message,details]]`，code 不为 0 时按 Interaction 同一张表换算 HTTP 状态（3→400、4→504、5→404、7→403、8→429、9→400、13→500、14→503、16→401，其余 502），带 ErrorInfo 与 RetryInfo 的完整状态照常解码；完成帧之后的流尾错误同样交出，先于完成帧校验（例外：`long-`、`full-` 请求在完成帧 `stop` 已经到达、回答已经完整之后的流尾错误按正常完成交给客户端，错误只交给生成服务处理账号状态，见[自动续写与抗截断](#自动续写与抗截断long--前缀)的“流尾”；Build 代理第 4 步起对所有请求都这样处理，见[Build 代理](#build-代理)）。流尾为 code 0、`[]`、`null` 或其他不是状态的形状（第一项不是整数）时照常结束；Build 代理与 Interaction 的流尾为 `null`、`[]` 或状态码为 `null`（JSON+protobuf 省略了默认值 0）时同样按 0（成功），其他不是状态的形状仍为协议错误。field 1 为 `null`（`[null,[code,message]]`）时没有帧，照常读取流尾：流尾是错误时交出上游错误，否则按缺少完成帧报错。原先 Playground 跳过流尾，429 不冷却、5xx 不重试、400 对外成了 502（Build 代理一直这样处理）。协议核心保留 HTTP 状态、协议 code 与 message；公开适配器映射为 OpenAI、Anthropic 或 Gemini 错误对象。Chat、Responses、Anthropic Messages 与 Gemini GenerateContent 将媒体模型的普通文本作为文本结果输出；专用图片端点要求图片结果。HTTP/协议错误或缺失完成帧形成失败（`long-` 请求已交出内容之后的失败按抗截断判定接着写，或交出已写内容、按“没写完”结束）；上游 finish reason 作为正常终态保留并映射到各公开协议。

frame 0 为 null（或候选为空数组）且带 prompt feedback 时表示上游拒绝当前输入（Build 为没有 candidate 而带 `promptFeedback.blockReason`），形成输入拦截错误。上游给出的拦截说明（Playground 的 prompt feedback `[2]`、Build 的 `promptFeedback.blockReasonMessage`）只附在内部错误与管理日志的 `request.error` 中（`AI Studio 拒绝当前输入: <reason>: <说明>`）；公开协议的错误消息仍按 block reason 统一生成官方措辞，不含这段原文。

客户端还没收到内容时重新生成（Playground 与 Build 代理，Interaction 不在此列）：上游以 `malformed_function_call`、`unexpected_tool_call` 或 `malformed_response`（Playground 终止原因 19、Build 的 `FINISH_REASON_MALFORMED_RESPONSE`，AI Studio 页面显示 `Content blocked`，与上游 Mag1cFall/AIStudio2API 0008880 相同；不算内容拦截）结束，或流在完成帧之前中断（读取响应出错、响应在 JSON 结构中途结束即 `io.ErrUnexpectedEOF`/`io.EOF`、正常结束却没有完成帧）、流尾为 5xx 状态（504 `DEADLINE_EXCEEDED` 除外：上游在这个账号上超时，同账号再来多半还是超时，交给换号），而这次请求还没有向客户端交出任何事件（正文、思考、签名、工具调用、媒体、来源；协议层的数据型心跳不算）时，在同一租约、同一账号上重新发送同一请求。每个请求最多 2 次，同一请求换号后的尝试共用这 2 次；每次重新生成先像取得租约一样占用每账号每分钟名额（`ACCOUNT_RPM_LIMIT`）与出口令牌（`AccountLease.ReserveRegeneration`），账号已冷却、名额已满或出口不准入时不重新生成，原样交出结果（错误照旧由换号与冷却规则处理），说明里写明是哪一项（冷却截止与原因、窗口内已发出 + 预占 / 上限、出口的脱敏显示与限速）。因结束原因（`malformed_function_call`、`unexpected_tool_call`、`malformed_response`）重新生成时换一个输入：上游对完全相同的输入返回完全相同的回复，原样重发多半还是同一个错误调用，app 层在加过随机后缀的请求上挂换后缀的函数（`aistudio.ContextWithRegenerationVariant`，见 `app/duplicates.go` 的 `promptNonceVariant`），重发前把后缀换成新的、按第一次发送的步骤（媒体默认值、图片路由、语音台词分段、去掉停止序列）重建线格式请求；没加随机后缀的请求（客户端指定了 seed、温度为 0、最后一轮是工具结果、`REPEAT_PROMPT_NONCE` 关闭）不因结束原因重新生成（`long-` 请求在抗截断范围内的例外：工具类原因第 1 次重新生成加工具说明，输入已经变了，不要求随机后缀；加了说明仍是工具类原因就不发第 2 次，见[自动续写与抗截断](#自动续写与抗截断long--前缀)的“工具说明”）。抗截断范围内另有交出前被上游内容拦截（`safety`、`recitation`、`blocklist`、`prohibited_content`、`spii`，没有任何可见输出，`ANTI_TRUNCATION_BLOCK_RETRIES` 不为 0）：只把思考降到最低重新生成，不换随机后缀（不调用换后缀的函数）、不加工具说明；思考已是最低或模型不支持调节思考时不重新生成、写一行说明，见 [anti-truncation.md](anti-truncation.md) 3.14.6 的第 0 轮。流中断与流尾 5xx 不是确定性的，照旧原样重发。几次生成共用首事件前期限（`REQUEST_TIMEOUT`）：重新生成前按 `ctx.Deadline()` 比较，剩余时间不到这次耗时的 1.2 倍时不重新生成、按这次的结果结束，免得把本可以交出的结果拖成 504、白白多烧一次额度。首事件超时（`FIRST_EVENT_TIMEOUT`）由 app 层经 `aistudio.ContextWithFirstEventClock` 交来，按每次发送计：重发前与重发开始向上游发送时重新起算，`FIRST_EVENT_TIMEOUT` 不到这次耗时的 1.2 倍时不重新生成，免得重发被首事件计时打断、把上游按时返回的结果记成首事件超时并换号。确定性的格式不符不算中断、不重新生成：上游字段类型变了（`json.UnmarshalTypeError`）、函数调用缺少名称、JSON 语法错误，同账号重发只会得到同样的结果。前几次的用量与结束事件丢弃，只交出最后一次的，用量账本与访问日志只记一次；重新生成的发送不报告请求阶段（“WAA proof 完成”“上游已返回响应头”与首事件计时只按第一次），每次写一行请求说明（`ReportRequestNote`：有观察者时只交给观察者，经 `/trace/` 的请求只出现在排查记录的时间线里，不另写一份 notes；见 [logging.md](logging.md)），附上被放弃那次的耗时与原文（结束说明 `finishMessage`、流尾错误说明或中断时的错误，截断到 200 字）；降级判定从第一块正文起计时，不受影响。已经交出事件的照旧结束：429、400 等其他错误不重新生成。long- 请求（见“自动续写”）只在第一轮、还没交出事件时重新生成，重发的第一轮照旧按续写计划编码；续写决定发第二轮之后不再重新生成，重新生成次数与续写轮数互不占用。非流式请求同样以“已交出事件”为界：思考摘要先交给 app 层、之后才以函数调用格式错误结束或断流的，虽然客户端要等全部收齐才看到响应，也不重新生成（交出的事件已经过 app 层的首事件判定、降级判定与访问日志，四个协议的非流式汇总也没有撤回已收集思考的办法）。

各协议的具体终态转换如下：

| 上游终态 | OpenAI Chat | OpenAI Responses | Anthropic Messages | Gemini GenerateContent |
| --- | --- | --- | --- | --- |
| `stop` 且包含函数调用 | `tool_calls` | `completed`，保留 function call item | `tool_use` | `STOP`，保留 functionCall Part |
| `stop_sequence` | `stop` | `completed` | `stop_sequence` 与实际序列 | `STOP` |
| `max_tokens`、`continuation`（官网自动续写的终止原因 22，只在按官网自动续写编码时出现；续写循环不再续写时已按 `max_tokens` 结束） | `length` | `incomplete/max_output_tokens` | `max_tokens` | `MAX_TOKENS` |
| 内容拦截：`safety`、`recitation`、`blocklist`、`prohibited_content`、`spii`、`image_safety`、`image_prohibited_content`、`image_recitation` | `content_filter` | `incomplete/content_filter` | `refusal` | 对应 Gemini 枚举 |
| 其他非标准终态：`malformed_function_call`、`unexpected_tool_call`、`malformed_response`、`too_many_tool_calls`、`missing_thought_signature`、`other`、`unspecified`、`provider_*` 等 | `stop`（含函数调用时 `tool_calls`） | `completed` | `end_turn`（含函数调用时 `tool_use`） | 对应 Gemini 枚举（`MALFORMED_FUNCTION_CALL`、`UNEXPECTED_TOOL_CALL`、`MALFORMED_RESPONSE`、`TOO_MANY_TOOL_CALLS`、`MISSING_THOUGHT_SIGNATURE` 等官方枚举名，`missing_thought_signature` 与 `malformed_response` 原先报成 `OTHER`）或 `OTHER` |

内容拦截终态优先于同一结果中的工具调用终态，已产生的正文、reasoning、工具事件和 usage 保持在响应中；例外是函数调用已经交给客户端之后才出现的内容拦截，见下一段。非标准终态（包括内容拦截与 `provider_*`）在 Chat choice、Responses response、Anthropic message 或 `message_delta` 的 `provider_finish_reason` 中保留原值。Gemini 的 `finishMessage` 优先原样使用上游给出的结束说明（Playground 的 candidate `[3]`、Build 的 `finishMessage`）；上游没有给出时，`missing_thought_signature` 写 `Missing thought signature`，`provider_*` 写 `AI Studio finish reason <code>` 保留编号。OpenAI、Responses、Anthropic 与 Interactions 不携带这段说明。上游给出结束说明时，管理日志另记一条 `上游结束说明`（见 [logging.md](logging.md)）。`malformed_response`（Playground 终止原因 19，与 Build 通道 `FINISH_REASON_MALFORMED_RESPONSE` 同名；原先 Playground 报成 `provider_19`，Gemini 输出 `OTHER` 与 `finishMessage` `AI Studio finish reason 19`）对应 AI Studio 页面的 `Content blocked`，不算内容拦截，客户端还没收到内容时按上文的规则重新生成。`long-` 请求例外（见[自动续写与抗截断](#自动续写与抗截断long--前缀)的“对外输出”）：救不回时按 `max_tokens` 结束（OpenAI Chat `length`、Responses `incomplete/max_output_tokens`），这个标准终态同样在上述位置写 `provider_finish_reason`（真实原因：`interrupted`、`other`、`unspecified`、`malformed_response`、`policy_frame` 等）；Gemini 的 `finishMessage` 改为按原因写的一句英文说明，优先于上游给出的结束说明；交出后的 `too_many_tool_calls`、`missing_thought_signature` 也这样按“没写完”结束，不按上表最后一行；救援轮的请求被 prompt feedback 拦截时按内容拦截结束（`provider_finish_reason` 为 `prompt_<拦截原因>`），Gemini 补拦截原因的官方说明（与第一轮就被拦截时 400 的错误消息相同）。

函数调用之后上游结束生成（Playground 与 Build 代理；Interaction 通道不输出函数调用；`internal/aistudio/trailing.go`，参照上游 Mag1cFall/AIStudio2API a68acad；完成帧之后才出现流尾错误时与上游不同，见本段后半）：已经把函数调用交给生成链路（必须调用时工具约束扣住、没有放出的不算）之后，上游以流尾错误结束、在完成帧之前中断（读取出错、没有完成帧）、拦截请求（frame 0 为 null 的 prompt feedback），或以内容拦截类原因（上表第四行）结束时，这一轮按 `stop` 正常结束：上游的函数调用 Part 总是整个到达，客户端已收到完整的调用，各协议按上表第一行输出，不带 `provider_finish_reason` 与结束说明；上游用量没有到达时按已交出的输出本地估算。原错误或原因挂在结束事件的 `TrailingError` 上（内容拦截类原因为 `ContentPolicyFinishError`，不进 JSON），生成服务写一行 WARN、写进请求结果日志与用量账本的错误详情，内容拦截类原因与拦截请求的 block reason 同时作为请求记录的终止原因；上游错误照流内错误的规则处理账号（4xx 证据、401 复核、额度 429 冷却且不升档），这次结束不算模型资格验证成功（见 [logging.md](logging.md)）。`long-` 请求救不回（原本按 `max_tokens` 加真实原因结束，见[自动续写与抗截断](#自动续写与抗截断long--前缀)）而前面的轮次已交出函数调用、最后一轮以错误中断时同样按 `stop` 结束、不带 `provider_finish_reason`，`TrailingError` 为续写失败的原因，`ContinuationErr` 保留（账号已在续写进度里处理，不重复）；最后一轮以 `other`、`malformed_response` 等完成帧结束（没有错误）时照下文“完成帧为其他非 `stop` 原因”原样按 `max_tokens` 加真实原因交出。完成帧已经到达、之后才出现流尾错误时以完成帧为准，同一个上游结果是否带流尾错误不改变客户端看到的结束：完成帧为内容拦截类原因时照样按 `stop` 结束，`TrailingError` 为 `ContentPolicyFinishError`，流尾错误挂在它的 `Cause` 上（`Unwrap` 可取得，拦截原因照样作为终止原因，上游错误照样处理账号）；完成帧为其他非 `stop` 原因（`max_tokens`、`malformed_function_call` 等）时原因与结束说明原样交出，只挂上 `TrailingError`。原先这种情况整次请求以错误结束（流式为流内错误、非流式为 5xx）；上游 a68acad 在这种情况下一律改成 `stop` 并去掉结束说明，内容拦截类完成帧的拦截原因也随之丢失，这里不照搬。本服务自己的结束原因不在此列：工具约束违约（`*ToolContractError`，照旧 502）、原生续写被拒改换号、命中停止序列、客户端断开与取消；没有交出函数调用（只有正文、思考）时照旧按原错误或原结束原因处理；`long-` 请求例外：完成帧 `stop` 之后的流尾错误按正常完成（`CompletedTrailerError`，不用本段“函数调用之后”的文案），其他流尾错误按抗截断判定（见[自动续写与抗截断](#自动续写与抗截断long--前缀)的“流尾”）。已交出函数调用即已交出事件，不会再重新生成，两者互不影响。

`ABNORMAL_FINISH_ERROR=true`（默认关闭，保存后立即生效；按上游 Mag1cFall/AIStudio2API cd3d4ab 移植）时，同账号重新生成用完（或不能重新生成：请求没有随机后缀、剩余期限不够、账号这时不准入）仍以 `malformed_function_call`、`unexpected_tool_call` 或 `malformed_response` 结束、又没有交出任何正文、思考正文、函数调用、代码执行或媒体（思考签名、来源与引用不算）的回复，不再按上表交出空回复：OpenAI Chat、OpenAI Responses、Anthropic Messages 与 Interactions 返回 HTTP 502（RPC 状态 `INTERNAL`），消息为 `The model ended the response with <REASON> and returned no content (tried N times). Please retry.`（N 为交出结果的那个账号上共生成的次数，含同账号重新生成，不含换号之前别的账号上的发送；只生成一次时不写次数；上游说明不对外）；流式请求：开关打开时首个事件之前的每次同账号重新生成都让写出响应头前的等待从重新生成时刻起重新计（与额度用完改用其他模型相同，见 `aistudio.StreamStartHold.RestartWait`，从调用生成服务起合计不超过 50 秒），判定一般在提交响应头之前完成，同样按 HTTP 502 返回；第一次生成本身就超过写出响应头前的等待（带排队上限的请求一直扣住，只看 50 秒的总上限；没有排队上限时默认 10 秒）、或合计超过 50 秒才判定时，响应头已经提交（开着 `STREAM_DATA_HEARTBEAT` 时之后还有心跳块），只能以流内错误结束，new-api 等中转一般不会再重试；先到的思考签名、来源与引用不会提前提交响应头（见下文的扣住）。Gemini GenerateContent 按官方形状照旧以该结束原因结束（`KeepAbnormalFinish`）。判定在 app 层转发事件处（`internal/app/abnormal_finish.go`）：没交出内容时不算内容的事件（用量、思考签名、来源、引用、空正文的思考）先扣住到第一个内容事件或结束事件，结束事件是这种原因时换成 `*aistudio.AbnormalFinishError`、扣住的事件不交出，否则照原顺序先放出；不算账户的问题，不冷却、不换号、不触发 `MODEL_FALLBACKS`，用量照旧记进请求日志与用量账本

### 解码容错规则

官网的 JSON+protobuf 响应会省略末尾未设置的字段、把未设置的枚举写成 `null`，也会新增枚举值与来源类型。解码器原先“读不懂的位置一律中止”：按协议证据错误（`ProtocolEvidenceError`）结束整次生成，对外为 500 `An internal error has occurred`，正文往往已经生成、额度已扣（Omni 视频 MIME 枚举省略成 `null` 即为一例），非流式请求整份作废，流式请求在正文之后报错，也不重新生成。现在按下面的规则继续解码（`internal/aistudio/decode_tolerance.go`），只有正文本身读不出来时才报错：

- 结构性问题跳过这一帧或元素：field 1 里的 `null` 与稀疏元素（`[[,<帧>]]`）、空帧 `[]`、候选为空数组（这一帧的用量照常读取）。多个候选取第一个：本服务只请求一个候选（OpenAI `n`、Gemini `candidateCount` 不是 1 时按 400 拒绝），客户端也只要一个；其余候选也必须是数组或 `null`，有标量时说明嵌套层次变了（如少一层 parts 时 `[content, 1]` 被当成候选列表），仍按协议证据错误返回，不把错位的数据当正文交出
- 枚举为 `null`、缺位或不在表中取缺省值，不在表中的保留为 `*_<n>` 可读名，不丢正文
- 辅助元数据（用量、引用、grounding、promptFeedback）解码失败时丢掉这一项或这一条目，继续解码其余内容；用量读不出时按读不出处理，生成服务改用本地估算（Playground 与上游没有返回用量时相同；Omni 见下表 Interaction 一行）。promptFeedback 是例外：它决定这一帧是不是输入拦截，还没有交出正文时读不出就按 `unspecified` 拦截，不按未拦截跳过（跳过后流里没有完成帧，会按“没有完成帧”在同账号重新生成）；已经交出过正文时不可能是输入拦截，读不出按未拦截继续
- 每次容错写一行容错日志（见下文），能正常解码的响应逐事件结果不变

| 位置 | 原先 | 现在 |
| --- | --- | --- |
| field 1 的 `null` 与稀疏元素、空帧 `[]` | 报“空流帧” | 跳过 |
| 候选 `[]` | 报“候选数量不是现场确认的 1” | 跳过候选，读取本帧用量；frame `[1]` 的 promptFeedback 与 frame 0 为 `null` 时一样读取（`[[],[1,…]]` 照旧按输入拦截结束，不重新生成） |
| 多个候选 | 同上 | 取第一个；其余候选有不是数组的元素时仍报错（嵌套层次变了） |
| 同一流交错多条生成（帧索引 `4` 的生成标记 `[id, 序号]` 不同） | 两条都解码：正文与函数调用重复、结束之后还有正文、usage 被后一条覆盖 | 只保留第一条出现候选帧（候选不为空）的生成，丢弃其他标记的整帧（见[增量流](#5-增量流思考usage来源与错误)） |
| 响应角色缺失、为 `null` 或不是 `"model"` | 报“期望字符串”“响应角色不是 model” | 按 model 处理 |
| promptFeedback 没有拦截原因（`null`、缺位或空白字符串，如只有安全评级 `[null,[[1,1],[2,1]]]`、`[null,[""]]`） | 报“期望整数” | 不是拦截，跳过这一帧；有拦截原因时照旧按拦截处理（写成名称时按名称，读不出时按 `unspecified` 拦截） |
| promptFeedback 本身不是数组（如 `{"blockReason":1}`） | 报“期望数组” | 还没有交出正文时读不出有没有拦截，按 `unspecified` 拦截（对外 400，不重新生成）；已经交出过正文时不可能是输入拦截，按未拦截继续 |
| 引用条目缺少 URI（只有起止位置的 `[[[0,10]]]`）、URI 为 `null` 或空串；标题不是字符串；引用元数据不是数组 | 报“期望字符串”或产生网址为空的引用 | 跳过该条目；忽略标题；丢掉引用 |
| grounding chunk 来源为空、只有未知索引（3 及以上）、不是数组 | 报“grounding chunk 缺少来源” | 换成 `unknown` 占位项（不带网址，各协议不产生引用，Gemini 输出为 `{}`），support 的 chunk 索引对齐 |
| grounding chunk 同时设置多个来源 | 报“同时设置多个来源” | 取第一个 |
| grounding 的字符串字段不是字符串（chunk 字段、查询词、搜索入口、Maps token、segment 文本） | 报“期望字符串” | 忽略该字段或该查询词 |
| support 的 chunk 索引为 `null` 或读不出 | 报“期望整数” | 跳过该索引，等长的置信度去掉同一位置；置信度读不出时丢掉这一组置信度；segment 位置读不出时忽略 |
| grounding 本身、chunk 列表、support 列表不是数组 | 报“期望数组” | grounding 本身：只写日志、不发 grounding 事件；chunk 列表：丢掉 chunk 与 support；support 列表：丢掉 support |
| executable code 的 language 为 `null` 或缺位；不在表中；code 缺位 | 报“期望整数”“未识别的 language”“字段不足” | `LANGUAGE_UNSPECIFIED`；`LANGUAGE_<n>`；空串 |
| code execution result 为 `[]`、outcome 为 `null`；不在表中 | 报“字段不足”“期望整数”“未识别的 outcome” | `OUTCOME_UNSPECIFIED`；`OUTCOME_<n>`。outcome 不确定时文本同时放进 Output 与 Error：OpenAI、Responses 与 Anthropic 按 outcome 取 Error，Gemini 输出同时写标准的 `output` 与本服务一直输出的 `error`（Gemini API 只有 `outcome` 与 `output` 两个字段，new-api 的 Gemini 渠道与 google-genai SDK 只读 `output`），文本不丢；表内整数照旧（`OUTCOME_OK` 为 output，其余为 error，Gemini 输出不变）；写成名称时按名称 |
| 客户端回放含这些枚举的历史（Gemini 原生客户端把上一轮的 `executableCode`、`codeExecutionResult` 原样发回） | 报“未识别的 executable code language”“未识别的 code execution outcome”，下一轮 500 | 编码与解码对称：表里的名称（不分大小写）按表；`LANGUAGE_<n>`、`OUTCOME_<n>` 按 n 原样发回；其他名称按 0（`*_UNSPECIFIED`）；按 outcome 选中的字段（`OUTCOME_OK` 为 output，其余为 error）为空时用另一个 |
| executable code、code execution result 不是数组；代码或执行输出是对象或数组 | 报“期望数组”“期望字符串” | 仍报错（读不出代码或输出，与正文相同；不静默丢掉这一项或交出空代码块）。代码与输出为数字或布尔值时按原文转成文本 |
| 函数参数 Struct 的 map entry 只有键 | 报“字段数量错误” | 该参数为 `null` |
| map entry 多于两项、为空、键不是字符串 | 同上 | 只取键与值；跳过；跳过 |
| Value 一个字段都没有（`[]`、`[null]`）、设置了多个、`null_value` 不是 `0`、不是数组 | 报“缺少 oneof”“多个 oneof”“null Value 枚举无效” | `null`；取第一个；`null`；`null` |
| number 写成字符串（`"1.5"`）；`"NaN"`、`"Infinity"` | 报“number Value 无效” | 按数字解析；JSON 表示不了，按 `null` |
| string 写成数字或布尔值；bool 写成 `"true"`、`2` | 报“期望字符串”“期望布尔值” | 按原文转成字符串；按“非 0、非 false 即为真” |
| Struct、ListValue 不是数组 | 报“期望数组” | `{}`、`[]` |
| 函数调用 ID 不是字符串 | 报“期望字符串” | 忽略（之后补发本地 ID） |
| 函数名缺失、为 `null`、不是字符串或为空串 | 报“期望字符串”“缺少名称” | 仍是错误（无法交给客户端执行），带 `ErrFunctionCallMissingName`，对外 502 `The model returned a function call without a function name, so it cannot be executed. Please retry.`；不是流中断，不重新生成 |
| 用量各数写成带小数的数（`10.0`）或数字字符串 | 前者报“期望整数” | 按整数换算（四舍五入） |
| 用量不是数组、某个数读不出 | 报“期望数组”“期望整数” | 丢掉这一帧的用量（前面帧已记的用量一并丢掉，不交出偏小的数），改用本地估算 |
| finishReason 写成名称（`"STOP"`、`"FINISH_REASON_MAX_TOKENS"`，不分大小写）、带小数的数；不在表中的枚举样式名称（大写字母、数字与下划线） | 报“期望整数” | 按名称或编号换算；保留为小写可读名。照常发完成事件，续写判断按换算出的编号（`"CONTINUATION"` 为 22，`"MAX_TOKENS"` 为 2） |
| finishReason 为空白字符串 | 同上 | 等同这一帧没有结束原因（不结束，后面的完成帧照常结束与续写） |
| finishReason 读不出（对象、数组、`"model"` 这类不像枚举名的字符串） | 同上 | 不在这一帧定终态：后面的帧出现能识别的结束原因时以后者为准；流正常结束（流尾不是错误）时仍只有读不出的，才在最后按 `unspecified` 结束（带那一帧的结束说明与最后的用量） |
| thought 标记为 `2`、`"true"` 等；对象等读不出 | 报“期望布尔值” | 非 0、非 false 即为真；按 false |
| 思考签名不是字符串 | 报“期望字符串” | 忽略签名 |
| 正文为 `null`；为数字或布尔值 | 前者照常；后者报“期望字符串” | 空串；按原文转成文本 |
| inline media 的 Base64 为 URL 安全或不带填充的写法；MIME 不是字符串或为空 | 报“不是有效 Base64”；MIME 为空时输出空 MIME | 接受（标准带填充的写法最先尝试，结果不变）；按文件头判断 MIME。Live 会话不按文件头判断：MIME 为空时照旧输出空 MIME（客户端按缺省的 PCM 处理） |
| 转写元数据（Part field 23）的 speaker 不是字符串；时间戳列表不是数组；某个时间戳读不出；整段读不出而同一 Part 已有正文 | 报“期望字符串”“期望数组”“期望整数” | 忽略 speaker；丢掉时间戳；丢掉该项；丢掉元数据（正文照常）。转写正文按正文规则读取，读不出且 Part 没有别的正文时仍报错 |
| field 1 为 `null`（`[null,[code,message]]`） | 报“field 1 不是 repeated 数组” | 照常读取流尾 |
| Build 代理流尾为 `null`、`[]`、`[null]`、`[null,"OK"]`；多个候选 | 报“流尾状态无效”“期望整数”“候选数量不是 1” | 按 0（成功）；取第一个 |
| Build 的 grounding chunk 没有能读的来源；同时有多个来源 | 跳过该 chunk（后面的索引整体错位）；每个来源各算一个 chunk | `unknown` 占位项；取第一个。`image` 来源按 `sourceUri`、`domain` |
| Build 的图片搜索词（`imageSearchQueries`）、图片来源的图片地址（`imageUri`）、按模态的用量明细（`promptTokensDetails` 等）类型不对，只对 NB3 范围解码 | 不读这几项 | 只忽略读不出的那一项（搜索词、明细各按一个元素），其余照常；搜索词与图片地址的日志只写类型，不写原文 |
| Interaction 流尾为 `null`、`[]` 或状态码为 `null`；没见过的 content delta 字段；没有 content 的 delta；空文本 delta（content field 1 为 `[]`，TextContent 全为缺省值）；正文为数字或布尔值；引用字段不足或缺少网址 | 报“流尾状态无效”“未识别的 content delta 字段”“content delta 字段不足”“文本 delta 无效”“期望字符串”“引用缺少网址”等 | 按 0（成功）；跳过该字段；跳过；跳过；按原文转成文本；跳过该条目 |
| Interaction 媒体的 MIME 枚举不在表中、带小数（`7.0`、`"7.0"`）、写成 MIME 字符串、写成名称等其他写法 | 表外整数取缺省 MIME 但不写日志；不是整数时报“期望整数”，整次生成中止（媒体已生成、额度已扣，与这次的线上事故相同） | 取该类的缺省 MIME；按编号；按字符串（只认表里有的 MIME）；取缺省 MIME。都写一行容错日志（整数写成的数字字符串 `"7"` 与原先一样直接按整数读）。`null` 与 `0`（未设置，官网现有的视频即为 `[null,<数据>]`）照旧取缺省 MIME、不写日志，免得每个正常的视频请求都写一行 |
| Interaction 用量各数带小数（`5.0`、`"16.0"`）；总数缺位或为 0；用量不是数组、某个数读不出、各数全为 0 | 前两种报“期望整数”“缺少 total tokens”，整次生成中止 | 按整数换算；按输入、输出、思考三项之和；按已交出的正文与思考做本地估算（与 Playground 相同；视频本身不计 token，至少保住输入数与正文数，用量账本不记 0）。上游完全没有带用量时与原先相同（不估算） |
| Interaction 最终状态不在表中（2、3 完成，4 失败，5 取消，6 输出达到上限之外，见 [Interaction 终态](#interaction-终态)）、为 `null` 或不是整数；最终 interaction 为 `[]`、`[[]]` 或 `[null]`（字段全为缺省值） | 报“未识别的最终状态”“最终 interaction 为空” | 已经交出过正文或媒体时按 `other` 结束：前者照常读取 usage，后者没有 usage 可读，交出本地估算（视频已生成、额度已扣，不让非流式整份作废）；还没交出内容时仍报错 |
| Interaction 失败（状态 `4`）的 field 28 不是数组、条目不是数组、错误码或说明是对象或数组，或条目的错误码与说明都没有、下标 1 之后却还有内容（原因不在上游读的位置） | 不读 field 28，固定文案 `interaction failed` | 跳过读不出的部分，读出的照常附在失败文案后面，什么都没读出时为固定文案；写一行容错日志（`失败原因（field 28）读不出，按固定文案报错` 或 `失败原因（field 28）有条目读不出，已跳过`，原文去掉格式字符后把邮箱与像 API Key 的片段打码）；HTTP 状态与分类不变 |

仍按协议证据错误结束（读不出正文，或继续会交出错误内容）：帧、候选、content 或 Part 不是数组；正文是对象或数组；inline media 不是数组、缺少数据或数据不是 Base64；executable code、code execution result 不是数组，或代码、执行输出是对象或数组；函数调用不是数组或缺少函数名；其余候选有不是数组的元素（嵌套层次变了）；转写正文读不出且 Part 没有别的正文；Interaction 媒体 delta 字段不足或数据不是 Base64、文本 delta 不是数组或正文是对象或数组、还没交出内容时最终 interaction 为空或状态不在表中；Build 代理正文不是 JSON（字段类型变化仍整块失败，见 [Build 通道](build.md)）；流尾不是状态（Build 与 Interaction）；流结束前没有完成帧。重新生成、自动续写与流尾的判断不变：容错本身不产生错误，也不改变哪些错误会重新生成；但跳过整帧后流里可能没有完成帧（如每一帧都是空帧或候选为空数组），这时与原先流里没有完成帧时一样按“没有完成帧”处理，还没交出内容时在同账号重新生成。因此决定输入拦截的 promptFeedback 不按跳过处理：候选为空数组时照常读取，本身读不出时按 `unspecified` 拦截，真正的拦截照旧对外 400、不重新生成。

容错日志：同一请求里同一种容错（方法、种类与去掉数组下标的位置）只写一行 WARN 到运行日志（`上游响应解码容错，已继续`，字段 `request_id`、`method`、`path`、`kind`、`raw`）与该请求的排查记录（`解码容错 | <方法> | 位置=<路径> | <种类> | 原文=<原文>`）；同一请求的换号、重新生成与续写各轮共用（app 层按请求挂 `ContextWithDecodeTolerance`）；Live 会话按会话去重（会话对象持有一份，整个会话的各条消息共用）。原文最多 240 字节，先脱敏再截断：每个 JSON 字符串按解码后的值判断（`\n` 换行、`\/` 等转义都已还原），去掉空白后 96 个字符以上、全是 Base64 字母的字符串（媒体数据、签名）只写长度（`"<N 字符>"`）；不全是 Base64 的字符串里 96 个字符以上的 Base64 字母连续段（data URL 的数据部分、夹在文本里的一段，分行的按换行连成一段）同样换成 `<N 字符>`，其余文字保留。请求的管理日志不写（不逐帧刷屏）；`/api/status` 不加字段。格式见 [logging.md](logging.md#解码容错)。

### 不带前缀的官网分段（能力码 91）

官网的 Output length 超过 32768 时，网页把回复切成每段 32768 token 的多段，自动一段接一段续写。模型名不带 `long-`、`full-` 的请求照样处理，代码是抗截断关闭的 `long-` 的官网续写分支（`internal/aistudio/legacy_long.go` 的 `PlainOfficialCandidate`、`plainOfficialRequest`、`newLegacyLongPlan`），请求体、事件与每轮进度与它逐字节相同。全部满足时分段：

- 请求不带 `long-`、`full-`，包括前缀被 `LONG_OUTPUT_ENABLED=false` 或 `ANTI_TRUNCATION_ENABLED=false` 去掉、按普通请求处理的。两个开关都不影响分段本身，也没有单独的配置。
- 客户端给出的最大输出严格大于 32768。只看客户端的原值，不看套用 `MIN_OUTPUT_TOKENS` 之后的值：运营者把它设为 60000 时单轮上限 65536 的模型上小值会被提高到 60000，按提高后的值判断会让几乎所有请求都分段。与模型目录的单轮上限无关：单轮上限为 65536 时同样按 32768 分段。
- 模型目录有能力码 91（`output_continuation`），`inputTokenLimit` 大于 32768。
- 这次尝试经 Playground GenerateContent 发送。Build 的编码没有 field 46 与续写 token，照旧截到单轮上限、只发一次。
- 不是图片模型、Interaction 模型，不带语音、转写、图片配置，不要求非文本输出，目录有单轮上限。

有一条不满足时照原来的编码发送，与没有这项功能时逐字节相同，不写原因；客户端的值因此被截到单轮上限时，请求日志写一行 `客户端最大输出 <N> 超过模型单轮上限 <M>，按 <M> 发送（…）`。结构化输出、函数声明、必须调用工具、Google 内置工具、停止序列与历史以模型消息结尾的请求照样分段。

各段的编码（其余字段与普通请求相同，后续段复制第一段的请求，工具、思考与系统指令都不变）：

| 段 | max output（config field 4） | config field 46 | 根 field 11 | 根 field 17 |
| --- | --- | --- | --- | --- |
| 第 0 段 | `min(总上限, 32768)` | `1` | 省略 | 无 |
| 第 N 段 | `min(总上限, (N+1) × 32768)`，可以超过目录的单轮上限 | `1` | 省略 | 上一段给出的续写 token |

总上限为客户端的值先套用 `MIN_OUTPUT_TOKENS`（默认 0，不调整；不超过目录的单轮上限），再封顶到 65536（`plainOfficialTotalTokens`，固定值，不随 `LONG_OUTPUT_MAX_TOKENS` 变；目录的单轮上限更高时为单轮上限，`inputTokenLimit` 更低时为它）；正文与思考都计入。官网最多约 100 万（`inputTokenLimit`），本服务的普通请求按所有者的决定最多 65536。例如客户端 40000、下限 60000：单轮上限 32768 的模型总上限为 40000，65536 的为 60000；客户端 100000：两者都为 65536。客户端的值因此被封顶时请求日志写一行 `客户端最大输出 <N> 超过普通请求的总上限 <M>，按 <M> 分段发送`，访问日志的最大输出写 `<N>，已封顶到 <M>`。

- **续写与结束**：上游以终止原因 22 带续写 token 结束，或以 `max_tokens` 带 token 结束而这一段的累计上限小于总上限时，发下一段。上游正常结束、没有给 token、累计输出达到总上限（最后一段之后只差不到 256 token 也算）、满 64 段，或最后一个带内容的帧形态异常（策略提示帧嫌疑，见下文“抗截断判定”表）时结束。22 对外写成 `max_tokens`，不附 `provider_finish_reason`。
- **拼接**：各段的正文、思考、函数调用与来源按到达顺序交给客户端，用量与结束事件只在最后发一次。Gemini 非流式回复的 `groundingMetadata` 合并各段的来源（后一段的下标依次后移，与 `long-` 相同）；这里按每段只给出本段的来源处理，上游若把之前各段的来源也重复给出，合并后会有重复项（没有带搜索的多段抓包，待核实）。
- **用量**：正文、思考与工具 token 逐段累加，输入取最后一段；某一段上游没有给出用量时（中途出错，或写完却没带用量），只累加本地估算的输出，输入保留之前各段的。
- **第一段失败**：与普通请求完全相同（交出前重新生成、换号，交出后按错误结束）。
- **第二段起失败**（发送失败、断流、流尾错误、本服务的期限到期）：交出已写内容，按 `max_tokens` 结束，不附 `provider_finish_reason`；上游 4xx 写一行证据，额度 429 给这个账号写冷却，401 复核登录，与流内错误相同。这时客户端还没收到任何内容的除外（要求必须调用工具而调用还没出现，扣着的内容不交出；或思考不返回、前几段只有思考）：没有已写内容可交，整个请求与第一段失败时一样处理——断流与流尾 5xx（504 除外）在同账号重新生成，发送失败与流尾 4xx、504 交回原错误，由换号循环冷却、换号或报错；必须调用工具而扣着时本服务的期限到期按 504 结束。续写后的输入超过账号输入上限时不适用，照旧按 `max_tokens` 结束。
- **写完仍没有交出内容**：几段都写完而客户端什么都没收到时（要求必须调用工具却一直没有调用、调用不符合约束，或以函数调用格式错误等原因结束），与只发一段的请求一样按重新生成的规则在同账号重来（每请求最多 2 次），不因为已经分过段而直接返回 502。
- **账号与期限**：各段在同一个租约上发送，每段取新的 WAA proof、计入每账号每分钟上限，发送前按下文续写的准入规则等待；总时长上限每段重新计算，整条不超过它的 6 倍；从决定发第二段起，租约按 `long-` 计算排空超时。
- **不做的事**：不救援、不换号接着写、不加结束标记、不包裹、不加工具说明，不按上游静默结束一段。

日志见 [logging.md](logging.md#自动续写与抗截断long---full-) 的“不带前缀的官网分段”。

<a id="自动续写long--前缀"></a>

### 自动续写与抗截断（long- 前缀）

模型名前缀 `long-`（不分大小写）开启自动续写与抗截断：回复写到单轮上限时接着写（延长轮），回复被上游掐断（断流、异常结束等）时从断开处接着写（救援轮），救不回时把已写内容完整交给客户端、按“没写完”结束并附真实原因，不伪造正常结束（详细设计见 [anti-truncation.md](anti-truncation.md)）。前缀与各后缀照常组合（`long-gemini-4-argon-low`、`long-gemini-3.8-flash-nothinking`）。解析先按不带前缀的规则解析整个名称（目录 ID 本身以 `long-` 开头时按目录 ID，与原先完全相同）；解析不到时去掉一次前缀再解析，能解析时按去掉前缀的请求原样整理（思考强度、搜索、隐藏思维链、Omni 视频设置都与不带前缀相同），只对能经 Playground 调用的文本对话模型标记续写，其他模型（图片、语音、只在 Build 可用的模型、Omni）按普通请求处理并在请求日志记一行说明；未知模型保持原名，由上游返回原有错误。四套协议入口、Interactions、单模型查询（`GET /v1/models/<名称>`、`GET /v1beta/models/<名称>`）、`countTokens` 与思考签名缓存按同一规则解析；响应里的模型名、用量账本与请求日志的模型为目录模型名（与后缀同口径）。`/v1/models` 为能经 Playground 调用的文本对话模型多列一个 `long-<模型>`（显示名后加 ` · 自动续写`），不逐个列出 `long-` 与后缀的组合。另有非流抗截断的 `full-` 前缀（扣住整篇回复、写完才一次性交出，续写与判定与 `long-` 相同，见下文[“full- 前缀”](#full--前缀一次性完整输出)）。不带前缀的请求不做抗截断，请求体、事件、日志与各协议的响应与原先逐字节相同；例外是能力码 91 的模型收到最大输出超过 32768 的请求时照官网分段（见上文[“不带前缀的官网分段”](#不带前缀的官网分段能力码-91)），分段同样不做抗截断。

续写在 Playground GenerateContent 与 Build 通道进行（Build 第 4 步起）：选号先在所有账号的 Playground 里选（`PlaygroundFirst`，与降级判定相同；某个账号的 Playground 冷却时取其他账号的 Playground，不落到这个账号的 Build），没有可用的 Playground 账号（不支持该模型或全部冷却）时去掉再选，每个账号仍先 Playground（`PreferPlayground`）；Build 生成暂停期间不拿 long- 请求做 Build 试探。Playground 都选不到、落到 Build 通道的尝试同样续写与抗截断（写一行 `模型名带 long- 前缀，本次经 Build 通道发送：自动续写与抗截断照常进行（各轮按 Gemini API 格式发送）`，一个请求最多一行）：判定表、护栏、接缝、结束标记与核对、工具说明、`full-` 的扣住与失败方式都与 Playground 相同；各轮按 Gemini API 格式编码（`contents` 末尾追加已写正文的模型轮与用户续写提示，签名照 Build 现有规则；`safetySettings`、`tools`、`toolConfig` 与第一轮逐字节相同），只限付费权益、经 `ProxyUnaryCall` 一次返回的模型同样判定与续写；能力码 91 的模型在 Build 上不建官网续写计划（Build 的编码没有 field 46 与续写 token），按模拟续写；Build 的结束原因为小写原名（未知名称如 `escalation`、`pup_limited_disabled`、`model_armor` 与 Playground 的上游拦截类原因同样处理：交出后断点续写），救援轮的请求被 `promptFeedback` 拦截时同样断点续写。只在 Build 上可用的模型仍按上文不适用。能包裹的 `full-` 在 Build 上同样用工具包裹（Build 编码另写 `toolConfig.functionCallingConfig` 为 ANY + `["final"]`，见下文[“工具包裹”](#工具包裹full-)的 Build 一条），不能包裹的照常加结束标记。Interaction 模型按普通请求处理。`LONG_OUTPUT_ENABLED=false` 时 `long-` 前缀照常解析、按普通请求处理（`模型名带 long- 前缀，但自动续写已关闭（LONG_OUTPUT_ENABLED=false），按普通请求处理`；只管 `long-`，`full-` 由 `ANTI_TRUNCATION_ENABLED` 管）。`ANTI_TRUNCATION_ENABLED=false`（抗截断总开关，默认 `true`，保存后对新请求立即生效）时 `long-` 回到抗截断之前的规则，与之前逐字节相同、不另写说明：只在 Playground 续写（经 Build 发送的尝试按普通请求处理，写 `模型名带 long- 前缀，但本次经 Build 通道发送：自动续写只在 Playground 通道进行，按普通请求处理`），只在写到单轮上限时发延长轮（模拟续写补用户消息为 `PrefillContinuationPrompt`，接缝只去掉与已写正文末尾重复的部分；结构化输出、带 Google 内置工具、总上限不超过单轮上限时不续写），第二轮起发送失败或输出中途失败按 `max_tokens` 交出已写内容（不附 `provider_finish_reason`；客户端还没收到任何内容时例外，见下），不加结束标记、不发救援轮与核对轮、不加工具说明、不按空回复或只有思考重新生成、不换号、不按上游静默结束这一轮，完成帧之后的流尾报错照普通请求处理。续写判断上唯一的例外是安全边界：本来要发延长轮（官网续写带续写 token、模拟续写满足上面的条件）而本轮最后一个带内容的帧形态异常（策略提示帧嫌疑，见下文“抗截断判定”表）时不发（官网续写与模拟续写相同），结束事件照上游原样（`max_tokens` 不附 `provider_finish_reason`），轮末进度的下一步写 `本轮最后一个带内容的帧形态异常（策略提示帧嫌疑），不续写`；抗截断之前只按结束原因判断，这一处与那时不同。本来就不续写的轮次（完成帧 `stop` 写完、没有续写 token、有工具调用、达到总上限等）即使形态异常，原因与结束事件也照抗截断之前写。合并用量另有一处不同：官网续写第二轮起上游没有给出用量的一轮（中途出错，或写完却没带用量、用量读不出），只累加本地估算的输出，输入保留之前各轮合并后的值（抗截断之前合并后的输入变成 0），与抗截断开着时相同。另有两处与那时不同，与不带前缀的官网分段（见上文）相同：第二轮起失败而客户端还没收到任何内容时（必须调用工具而扣着的内容不交出，或不返回的思考）交回原错误，由重新生成、换号或报错处理，扣着内容时期限到期按 504 结束（那时一律按 `max_tokens` 结束，必须调用工具的请求因此变成 502）；官网续写各轮的搜索来源在 Gemini 非流式回复里合并（那时只留最后一轮的）。整个过程在同一个租约上：不换号（429、401 等账号失败时的换号见下文[“救援时换号”](#救援时换号第-7-步)）、不重新排队，每一轮（延长轮与救援轮）都是一次新的 GenerateContent，照常取新的 WAA proof、计入每账号每分钟上限。下一轮发送前照号池的准入规则：决定续写时为本租约重新预占一个每分钟名额（与取得租约时的预占相同，新的选号看得到它，发送时抵掉，没有发出时释放租约退还），发送前等到 窗口内已发出数 + 同账号其他租约的预占 < `ACCOUNT_RPM_LIMIT`（同账号的续写预占按登记先后发出，后登记的不挡先登记的）；出口被判定限流（出口令牌桶限速）时同样消耗一个令牌，按 GCRA 排在已发出的令牌之后，等到它可以使用；租约账号在本模型范围内处于分钟限额或限流这类剩余不到 2 分钟的冷却时等它结束，更长的冷却不等（发送被冷却拦下，按下文的“救不回”结束）。等待中每 5 秒报告一次进度。

总上限：对所有模型固定取 `LONG_OUTPUT_MAX_TOKENS`（默认 65536，即官网单次请求最多的输出；能力码 91 的模型另不超过官网的续写总量 `inputTokenLimit`），正文与思考都计入。客户端给出的最大输出不论大小都不改变它，也不改变各轮发给上游的上限，`MIN_OUTPUT_TOKENS` 不起作用；`0` 为不延长，按模型的单轮上限只写一轮。与客户端的值不同时，访问日志的最大输出写 `<N>，已提高到 <总上限>` 或 `<N>，已封顶到 <总上限>`。抗截断关闭的 `long-` 相同（只发一轮时也按 min(单轮上限, 总上限) 发送）；建不出计划的请求与抗截断关闭的 `long-` 经 Build 发送时照普通请求用客户端的值。救援中白耗的输出不计入总上限（下文的“已计入的输出”），不让正文提前停下：还没有正文就从头写时之前各轮作废；接着已有正文写的救援轮，思考与没有交给客户端的正文不计；包裹的轮按真正交出的部分计（写到上限的轮丢掉的部分合计最多一个总上限不计入，超出的照计，请求因此一定收敛）。剩余额度不足 256 token 就算写满，不再延长。第一轮、官网续写各轮与延长轮的思考与正文照官网单次请求的算法全部计入。详见 [anti-truncation.md](anti-truncation.md) 3.4“每个请求的总上限”。续写计划在生成链路里按请求算一次（交出前的重新生成、原生预填充被拒后改补用户消息的重发都复用同一份），三选一：

- 官网续写：能力码 91，总上限超过 32768、也超过目录的单轮上限（见下文第 1 条）。结构化输出、必须调用函数（含指定函数）的请求与抗截断关闭的 `long-` 只看 32768。
- 模拟续写：其他文本模型，以及能力码 91 而不按官网分段的请求（见下文第 2 条）。总上限超过单轮上限（目录的输出上限）时可以延长；总上限不超过单轮上限（默认值下单轮 65536 的模型就是这样，能力码 91 的 `gemini-4-neon` 等也是），或 `LONG_OUTPUT_MAX_TOKENS=0` 时为“只救援”的计划：不延长（例外见第 2 条的延长条件），第一轮请求除下文的结束标记外与最大输出为 min(单轮上限, 总上限) 的普通请求逐字节相同，回复被掐断时照样救援。
- 结构化输出（`responseSchema` 非空，或 `responseMimeType` 不是空也不是 `text/plain`，如 `application/json`、`text/x.enum`）且没有官网续写：“只体面结束”的计划，不延长、不发救援轮（上游按约束解码要求回复从头就是一个完整的 JSON，第二轮带着同一个 schema 会从头输出一个新的 JSON，接缝处理不了），需要救援时按下文“救不回”结束；写到单轮上限如实 `max_tokens`。官网续写由上游接着同一次生成往下写，不受这条影响；但官网续写中途断开、需要救援时同样不改用模拟续写（见下文第 1 条）。

带函数声明与 Google 内置工具（联网搜索、URL Context、地图、代码执行，`-online` 自动加的 `google_search` 同样）的请求照常建计划，见下文“函数与 Google 内置工具”；经 Interaction 生成、图片模型、目录没有单轮上限、语音、转写、图片配置与要求非文本输出的请求不建计划。建不出计划时请求日志记一行原因，请求与不带前缀时相同。能力码 91 的模型有两类：目录单轮上限 65536 的三个（如 `gemini-4-neon`）在默认的总上限下只发一轮普通请求（根 field 11 为 1、没有 field 46，最大输出 65536），线上的普通请求里这三个模型一轮都写到过 32768 以上；目录单轮上限 32768 的（`gemini-4-argon`、`gemini-4-carbon`）照官网分段，与官网 Output length 超过 32768 时相同，思考由上游接着。结构化输出与必须调用函数的请求写到上限之后只有官网分段能接着写，所以不看目录的单轮上限。依据与数字见 [anti-truncation.md](anti-truncation.md) 3.11.1。一个请求最多 64 轮（含第一轮；延长轮与救援轮都算）。

1. **官网续写**（能力码 91 `output_continuation`，如 `gemini-4-argon`）：与上游 Mag1cFall/AIStudio2API 相同。generation config field 46 为 `1`，根 field 11 省略；第 N 轮（从 0 计）的 max output 为 `min(总上限, (N+1) × 32768)`。候选 field 9（JSON 索引 8）给出续写 token；完成帧以终止原因 22 结束，或以 `max_tokens` 结束且同一帧带 token、本轮上限小于总上限时，本轮不形成终态（不发用量与结束事件），下一轮复制原请求、根 field 17 写入最近的 token。总上限已写满（剩余不足 256 token 也算，例如最后一段只差几个 token 仍以 22 带 token 结束）时按 `max_tokens` 结束（不报错）。总上限还没写满、上游却没有给 token（22 而一直没有给过 token，或本轮上限小于总上限而以 `max_tokens` 结束、同一帧没有带 token）时，从下一轮起改用模拟续写接着写，不再切回：编码与下文中途断开之后相同，但这一轮写到了上限、不算中途断开，发的是延长轮（不占救援轮数），方式写 `模拟续写`，请求日志写一行 `自动续写 | 官网续写第 N 轮写到上限却没有续写凭证，之后改用模拟续写`（WARN），`recovery` 带标志 `token_lost`（例：`extended:extend;token_lost`）；还没有正文、只有思考时照下文“只交出了思考”重发（`recovered:thought_only;token_lost`）。之前或本轮交出过函数调用、媒体输出的，结构化输出，必须调用函数的请求，模拟续写接不了，仍按 `max_tokens` 结束（不报错）；写到上限之后流尾又出错的照出错处理。某一轮中途断开（交出后断流、浏览器无回应、空闲期限或上游静默到期、`other`/`unspecified`/工具类原因、`malformed_response`、只交出了思考等下文判定表要发救援轮的情形；第一轮交出前的失败仍按现有规则重新生成、换号或报错）、又允许救援时，从下一轮起这个请求改用模拟续写的编码与规则（方案第 6 步：中途断开时没有续写 token，官网续写接不下去；切换后不再切回）：救援轮不写 generation config field 46、根 field 11 恢复为 `1`、不带续写 token，已写正文（官网续写的各轮同样累计）按第 2 条作为 model 轮发回，原生预填充名单外的模型（如 `gemini-4-argon`）补续写提示，名单内的按原生预填充的规则与拒绝记忆；思考降到最低，单轮上限按目录的单轮上限（如 65536，不再是 32768），输出上限仍受“总上限 − 已计入的输出”约束；接缝处理、延长条件、判定表与护栏、用量合并都按模拟续写；结束标记从第一段起就加、照样带着（不在中途改系统指令），缺标记时照常核对，工具包裹不加；`full-` 照常扣住、写完一次性交付。结构化输出不切换（第二轮会从头再出一个 JSON），交出已写内容、按“救不回”结束（真实原因照实际中断原因，断流为 `interrupted`）；之前的轮次已交出函数调用或媒体输出时也不切换（model 轮放不进已交出的调用），交出已写内容、按“救不回”结束：交出过函数调用、而这一轮以错误中断（断流、流尾 5xx、期限到期等）时，再照“函数调用之后上游结束生成”改按 `stop`（去掉真实原因，原因挂在 `TrailingError` 上）；这一轮以 `other`、`unspecified`、工具类原因或 `malformed_response` 结束（没有错误）时，照实际原因按 `max_tokens` 结束（与“完成帧为其他非 `stop` 原因时原样交出”一致）；只交出过媒体输出时真实原因照实际中断原因。切换时请求日志写一行 `自动续写 | 官网续写第 N 轮中途断开，之后改用模拟续写 | 已写=<正文 token 数> token`（WARN）；切换后的第一轮与之后的延长轮“方式”为 `模拟续写（官网续写中断后）`，之后的救援轮照各自的方式，接续方式照实际（补用户消息或原生预填充）；账本与访问日志的 `recovery` 带标志 `official_break`（例：`recovered:interrupted;official_break`；结构化输出、之前已交出函数调用或媒体输出等不切换而按“救不回”结束时同样带；交出后的流尾 429、401（请求不允许换号时按“救不回”结束，例 `partial:4xx;official_break`；按下文[“救援时换号”](#救援时换号第-7-步)换号接着写时同样带，换号后一律按模拟续写），以及某一轮以 `other` 等要救援的原因结束、之后流尾又报不可续写的错误（4xx、504 等，不在刚报错的账号上再发救援轮）时也带；没有完成帧的流尾 504、总时长到期、其他 4xx 不带）。已写正文很长时救援轮的输入可能超过账号输入上限，上游报输入超限时按“救不回”结束（不换号、不从头重来；按配置返回错误时照下文）。官网续写编码的这一轮写“中断记录”日志行时另记 `中间帧续写凭证=无` 或 `中间帧续写凭证=有（第 N 帧）`（中间帧有没有带过续写 token，只记有无与帧序号、不记内容，供以后研究带最近的 token 重发，现在不依赖它；不进账本的中断记录列）。
2. **模拟续写**（其他文本模型）：延长轮的条件为本轮以 `max_tokens` 结束、本轮的上限是单轮上限（不是总上限的剩余量；本轮有白耗的输出时除外）、剩余额度不少于 256 token、有新的正文、没有函数调用与媒体输出（代码执行与搜索来源不再停止续写）。能力码 91 的模型另有一条：上游报告的本轮输出（正文加思考）不少于 32512、离本轮发送的上限还差 256 以上时，说明目录写的单轮上限比实际给的高，同样延长（结构化输出、必须调用函数的请求与 `LONG_OUTPUT_MAX_TOKENS=0` 时除外）；救援轮的条件见下文抗截断判定。两种轮的请求写法相同：把各轮已输出的内容按片段作为一个 model 轮接在历史末尾（相邻的正文并成一个文字 part，代码执行与执行结果按出现的顺序各一个 part，都不带签名；历史本来以 model 轮结尾时并入那一轮；只交出了思考、还没有正文时不带 model 轮，见下文），是否原样以 model 轮结尾与客户端预填充共用同一套规则（见下文 Anthropic assistant prefill 一段：同一份名单与判断函数 `NativePrefillModel`、同一个拒绝判断与同一份按“模型 + 通道”记 1 小时的记忆）：名单内、近期没被拒过的模型原样以 model 轮结尾发送；上游以 400 拒绝时（发送时，或流尾 `[3,"Requests ending with a model turn are not supported"]` 且这一轮还没有任何输出）记住这个模型与通道，在这一轮内改为补用户消息重发（不换号，不经 `PrefillRetryError`；之后各轮都补；被拒的那次已计入每分钟窗口，重发前同样重新预占、等号池准入），之后一小时内同模型的续写与客户端预填充都直接补用户消息；反过来，客户端预填充被拒过的模型续写时也直接补；其余模型在末尾补一条用户消息（`aistudio.ContinuationPrompt`，原文：`Your previous message was cut off before it was finished. Continue it from the exact point where it stops: output only the text that comes next. Do not repeat, summarize, rewrite or restart anything already written, and do not add any preamble, acknowledgement, heading, label, speaker name or quotation marks. If it stops in the middle of a word, begin by writing that whole word again; if it stops in the middle of a sentence, list, table, code block or markup tag, complete that first. Keep the same language, point of view, tone and formatting.`，加了结束标记时后面隔一个空格接 `When the whole reply is finished, end it with [[END]] on its own line.`，没加时逐字节不变；客户端预填充补的用户消息仍是 `Continue exactly from where your previous message ended. Do not repeat any of it; output only the continuation.`）。系统指令、safetySettings、tools 与 toolConfig 与第一轮逐字节相同（救援轮不去掉工具；救援轮按下文“工具说明”在系统指令末尾另加一段的情形除外）。下一轮的 max output 为 `min(单轮上限, 总上限 − 已计入的输出)`，思考强度降到最低、只降不升：客户端已经要求不思考或最低思考（`reasoning_effort` 为 `none`、`minimal` 及其同义写法，或思考预算 0 到 128）时保留客户端的设置，否则按 `minimal`（不支持时取最接近的等级或预算 128）。新一轮开头最多 1024 字节的正文先扣住，按以下顺序做接缝处理（比对前剥掉新一轮开头的空白，命中时一起丢弃）：末尾重叠（新一轮开头与已输出正文末尾相同至少 20 字节时去掉重复部分，更短的按巧合保留）；重写半句（已输出正文最后一个句末符号之后 4–200 个字符的残句，新一轮以它开头时去掉）；词中断开（只在补用户消息方式下：已输出正文以 3 个以上拉丁字母结尾、新一轮紧接着以这串字母开头且后面还是字母时去掉）；从头重写（新一轮开头至少 min(64, 已输出长度) 字节、不少于 20 字节与本条回复开头相同时丢弃这一轮、停止续写，按“救不回”结束）；栅栏换行（已输出正文停在没闭合的代码块里的一行中间、新一轮第一行就是闭合栅栏时先补一个换行，免得闭合栅栏粘在上一行末尾）；补空格（只在补用户消息方式下：已输出正文以 ASCII 字母结尾、新一轮以 ASCII 字母开头且不在未闭合的代码栅栏内时补一个空格）。栅栏状态接上客户端预填充（预填充打开、还没闭合的代码块也算）。后续轮次的思考正文与独立的思考签名不输出，正文的签名去掉，函数调用的签名保留；后续轮次的搜索来源里正文片段的位置（字节）加上之前各轮放行的正文字节数、减去接缝去掉的重复字节数，换算到合并后的正文；来源的下标（`groundingChunkIndices`）不偏移，指向这个事件自己的来源列表，多轮来源的合并见下文“函数与 Google 内置工具”。Playground 的引用（候选 field 7）只有地址与标题、不带位置，不需要换算。

抗截断判定（`internal/aistudio/rescue.go`；判定表的完整写法见 [anti-truncation.md](anti-truncation.md) 3.4）：每一轮结束时按这一轮怎样结束决定下一步。“已交出”指这次生成已经向下游交出过事件（停止序列暂存的正文、工具约束扣住的事件、隐藏思维链下不带签名的思考不算；带签名的思考以独立签名事件交出，算已交出）。按下表续写、重发或结束（上游拦截类原因与本服务不认识的名称也在表里，交出后断点续写），表里没有的结束原因如实结束：

| 本轮怎样结束 | 条件 | 下一步 |
| --- | --- | --- |
| 流中断（没有完成帧、JSON 中途结束、非 EOF 的读流错误）、流尾 5xx（504 除外）、本服务的首事件后空闲期限到期（第一轮起都适用）；续写的一轮在发送时网络就断了（页面 `NetworkError`、连接重置、浏览器断开等；延长轮也算，官网续写的下一段从此改用模拟续写） | 已交出，本轮没有函数调用与媒体输出 | **断点续写**；只交出了思考、还没有正文时改为不带 model 轮、不加提示、按原思考配置重发。这一轮是救援轮而没写出正文时，同一轮原样再发（见下文护栏） |
| 浏览器无回应（带 DeadlineExceeded、请求本身没有到期的协议证据错误） | 同上 | 断点续写，每请求最多 1 轮 |
| `other`、`unspecified`（只认上游真实给出的 0 号或名称 `UNSPECIFIED`）、`malformed_function_call`、`unexpected_tool_call` | 已有正文，本轮没有函数调用 | **异常结束续写**，工具类与 `other`/`unspecified` 分开计数、每请求各 1 轮；工具类原因的续写轮按下文“工具说明”加说明 |
| `malformed_response` | 已交出 | 续写 1 轮（续写轮不加任何说明）；救援轮再次以它结束、或交出前已因它重新生成过（换号的各次尝试与额度用完改用其他模型共用）时不续写，按“救不回”结束（`malformed_response`） |
| `max_tokens`、`stop`、`other`、`unspecified` 且只有思考、没有正文与函数调用 | 已交出思考 | **思考耗尽重发**：不带 model 轮、不加提示、思考降到最低，输出上限等于第一轮实际发送的上限（写到它而总上限还没写满时照样延长；之前各轮作废、不占总上限，总上限不变），每请求 1 次，不受下文剩余额度护栏限制 |
| 同上 | 还没交出（隐藏思维链丢掉了不带签名的思考） | 交出前重新生成，原因“只有思考”，思考降到最低（请求已改变，不要求随机后缀） |
| `stop`、`other`、`unspecified` 且没有任何输出 | 还没交出 | 交出前重新生成，原因“空回复”：与现有原因一样要换随机后缀，没有随机后缀时照上游结束并记一行说明 |
| `max_tokens`（或 22）写到单轮上限 | 总上限还没到 | **延长轮**，不占救援轮数 |
| `max_tokens` 写满总上限 | — | 如实 `max_tokens`，不附 `provider_finish_reason` |
| 流尾 504（没有完成帧，或写到单轮上限而还要延长） | 已交出 | 断点续写 1 轮（每请求 1 次），这一轮输出上限减半（不低于 4096 token），写到减半的上限照样延长；再次 504 按“救不回”结束（`timeout`） |
| 其他完成帧之后的流尾 504、总时长或绝对总时长到期、流尾 4xx（429 照常写冷却，401 交登录复核，都不换号；允许换号的请求的 429（额度类）、401 与发送救援轮前被由 429 写入的额度类冷却拦下见下文[“救援时换号”](#救援时换号第-7-步)）、准入被拒、续写后的输入超过账号输入上限、认不出的发送错误、JSON 语法错误等确定性的格式不符 | 已交出 | 不续写，按“救不回”结束（`interrupted`），账号状态照流内错误处理 |
| 流尾 14（模型过载）且挂了过载策略、不允许同账号重发（收紧、刹车或试探中） | 已交出 | 不续写，按“救不回”结束；其他原因的中断不看这个策略 |
| 完成帧 `stop` 之后流尾报错 | 已交出（或第二轮起），有可见正文、函数调用或媒体 | 按正常完成，见下文“流尾” |
| 结束原因读不出（读不出而被补成的 `unspecified`，可能是本服务不认识的拦截原因） | 任何时候 | **如实结束**：不续写、不重来、不换号、不发延长轮；发生在救援轮时已写内容保留 |
| 上游拦截：`safety`、`recitation`、`language`、`blocklist`、`prohibited_content`、`spii`、`image_*`、`provider_<N>`、解码器保留的未知名称（如 `escalation`）；救援轮的请求被 prompt feedback 拦截 | 已交出 | **断点续写**（优先于下面的策略提示帧嫌疑）；救援轮的请求被拦截时这一轮没有新正文，不算无进展（等于把同一请求重发一次，与被拦的那次逐字节相同）。内容类拦截（`safety`、`recitation`、`blocklist`、`prohibited_content`、`spii`）且已交出可见正文时按拦截救援阶梯在同一断点逐级换一种写法续写（原样续写 → 用自己的话、一般读者可读 → 下一段只写概要 → 略过下一段，最多 1+`ANTI_TRUNCATION_BLOCK_RETRIES` 轮，只换本服务自己写的续写提示，见 [anti-truncation.md](anti-truncation.md) 3.14.6），阶梯期间被拦那一轮还没交出的半句丢掉、从上一个完整句子接着写（尾部扣住，3.9.1：出现过阶梯判定之后、每个 Generate 的第一轮之后才扣，其余结局照常放出），第 4 级在 `ANTI_TRUNCATION_BLOCK_SWITCH=true` 时可改在新账号上发（每请求 1 次，计入 2 次救援换号，被换下的账号不冷却、不计失败，3.12），用完就停；其他拦截原因、救援轮的请求被拦截与 `ANTI_TRUNCATION_BLOCK_RETRIES=0` 时同一拦截原因连续 2 次就停；都按“救不回”结束（`provider_finish_reason=interrupted`，不写拦截原因名）。还没交出时：内容类拦截在思考能降低时降低思考同账号重新生成 1 次（共用交出前重新生成的每请求 2 次，不换随机后缀，3.14.6 的第 0 轮），否则如实结束；其他拦截原因如实结束（不重新生成、不换号）；第一轮的 prompt feedback 拦截照旧以 400 返回 |
| `too_many_tool_calls`、`missing_thought_signature` | 已交出 | 不续写、不重来，按“救不回”结束（`provider_finish_reason` 为原结束原因）；还没交出时与普通请求相同 |
| 本轮最后一个带内容的帧缺少本轮前面带内容的帧都有的字段（用量、生成标记或 content 的角色；Build 通道为最后一个带内容的 chunk 缺少前面带内容的 chunk 都有的 `usageMetadata`、`content.role` 或 `finishReason`；本轮至少两个带内容的帧才比较，单次调用整段一个 chunk 比较不了；策略提示帧嫌疑） | 任何时候，不论本轮随后以断流、`stop`、`max_tokens`、其他原因还是流尾错误结束 | 不续写、不发延长轮、不重来、不换号，按“救不回”结束（`policy_frame`，不受非流式失败开关影响）；还没交出时同样以空回复按它结束，不交出前重新生成、不回 HTTP 错误。只让位于上面两行（读不出的结束原因、上游拦截）与下一行 |
| `stop`，有正文、本轮没有函数调用与媒体输出，标记在结尾（或包裹的最后一个有效 `final` 为 `more=false`），而结尾的代码块或有成对写法的自定义标签没闭合（见下文“结尾核对”） | 已交出（或第二轮起），完成帧之后没有流尾报错 | **结尾核对轮**（`ANTI_TRUNCATION_TAIL_CHECK`，默认 `fence,tag`），每请求 1 次，占救援轮数；不经下面的护栏，只看救援轮数、剩余输出额度与 64 轮，发不出就照 `stop` 结束 |
| `stop`，有正文、本轮没有函数调用与媒体输出，加了结束标记而结尾缺标记（见下文“结束标记”） | 已交出（或第二轮起），完成帧之后没有流尾报错 | **标记核对轮**（一律补用户消息 `MarkerCheckPrompt`），每请求 1 次，占救援轮数；本请求已核对过时按 `stop` 结束（写“不续写：核对后仍缺标记”）。结尾结构没闭合、本请求还没发过结尾核对时改发结尾核对（合并成一轮） |
| 本轮有函数调用或媒体输出；命中停止序列；客户端断开或取消 | — | 不再续写（函数调用之后的结束见“函数调用之后上游结束生成”）；`stop_sequence` 结束；立即停止、不发下一轮 |

只交出了思考、还没有正文时，凡是要带 model 轮的续写一律改为不带 model 轮、不加提示的重发（断流类按原思考配置，其余思考降到最低），占同一个计数（工具类原因不发，按“救不回”结束）。护栏（任一条成立就不再发救援轮，按“救不回”结束；按下列先后检查）：每请求最多 `ANTI_TRUNCATION_MAX_ROUNDS` 轮救援（默认 5，0 到 8，保存后对新请求立即生效，进行中的请求按开始时的值；断点续写、异常结束续写、`malformed_response` 续写、思考耗尽重发、标记核对、结尾核对、包裹的续写与核对、换号后的续写都算，延长轮不算；设为 0 时一轮救援都不发，交出前的“空回复”“只有思考”重新生成、救不回时保留内容并按 `max_tokens` 加 `provider_finish_reason` 结束、完成帧之后流尾报错按完成照做；核对轮发不出，所以不加结束标记（写 `抗截断 | 不加结束标记：ANTI_TRUNCATION_MAX_ROUNDS=0（不发核对轮）`），`full-` 包裹轮绕过或 more 未表态时也不核对、照上游 stop 结束（与核对过后的口径相同），以完成帧 stop 结束的回复不会因为没核对而被标成没写完）；救援轮没有新正文（去掉空白后为空；因断流、流尾 5xx、上游静默或浏览器无回应而一个字节的正文都没写出来时例外：同一轮原样再发，请求与没写出正文的那一轮逐字节相同，连续最多 2 次、每次照占一轮救援名额，`recovery` 带标志 `break_retry`；同一类断流连续第 2 次、流尾 504、空闲期限、4xx、这一轮跑过代码执行或包裹轮记下过批次、本请求出现过 `malformed_response` 时不再发）；同因重复（见下文）；救援轮新增不到 64 字节又以同一原因结束；剩余输出额度（总上限减去已计入的输出）不足 256 token（还没有正文、从头写的不受限）；过载收紧中；接缝处理判出从头重写；客户端已断开。

同因重复就停（`internal/aistudio/same_cause.go`）：同一请求里同样的原因反复出现时不再白耗额度与每分钟名额。状态每个请求一份（生成服务在请求开始时建、挂在请求上下文上，换号的各次尝试与额度用完改用其他模型共用），只数交出后的救援轮：工具类原因（`unexpected_tool_call`、`malformed_function_call`）续写 1 轮并加工具说明，加说明后再出现一次就停（停止原因 `同因重复：<原因> ×2，已加工具说明`）；`other`、`unspecified` 续写 1 轮，再次出现时那一轮写出了明显进展（新增正文 ≥1024 字节）就再续写，没有就停（`同因重复：<原因> ×2`）；`malformed_response` 续写 1 轮，再次出现（含交出前已因它重新生成过）就停；同一类断流（没有完成帧、帧间 EOF、帧中途 EOF、页面读流报错、浏览器连接断开、浏览器取数出错、连接重置、读流出错、流尾 5xx 不分状态码）连续 2 次、第 2 次那一轮没有明显进展就停（`同因重复：<断流类别> 连续 2 次`；有明显进展不算连续），非内容类的同一上游拦截原因连续 2 次就停（不看进展；内容类按拦截救援阶梯，阶梯轮不经同因判断，超过最高级时停止原因为 `同因重复：<原因> 连续 <N> 次（换写法已用完）`，同样带 `same_cause`；`ANTI_TRUNCATION_BLOCK_RETRIES=0` 时内容类也按同一原因连续 2 次就停），浏览器无回应、流尾 504 各最多 1 次；思考耗尽重发 1 次。因同因重复停止时账本 `recovery` 带标志 `same_cause`（例：`partial:interrupted,interrupted;same_cause`）。交出前的重新生成仍是每请求 2 次（工具类原因的例外见下文“工具说明”）。第一轮还没交出事件就失败时与普通请求相同（交出前重新生成、换号、HTTP 错误；策略提示帧嫌疑除外）。交出前的重新生成在抗截断范围内另认上表的“空回复”“只有思考”，与现有原因共用每请求 2 次；结束原因读不出、已按“救不回”结束、第一轮被本服务的期限结束时不重新生成；范围外的重新生成规则与 `ABNORMAL_FINISH_ERROR` 都不变。

工具说明（`internal/aistudio/tool_unavailable_hint.go`）：没开工具、提示里却要求联网搜索等情形下，上游常以 `unexpected_tool_call`、`malformed_function_call` 或只有思考结束，原样重来与接着写的输入里“想调工具却没有工具”的矛盾不变，结果多半相同。模型已经表现出想调工具之后，交出前的重新生成与救援轮在系统指令末尾另起一段（与工具要求同样以换行接在客户端的系统指令之后，只在发往上游的请求里，不改请求日志与请求标志所依据的系统指令）写明这次能不能用工具，同时满足以下各条才加：

- 请求在抗截断范围内（带 `long-` 且建出了续写计划）；普通请求不加。
- 这一次发送是交出前的重新生成或救援轮；第一轮永远不加工具说明，延长轮不加（官网续写的延长轮复制原请求，第一轮是加了说明的重新生成时随之保留）。每次按上一次生成重新判断，不沿用前一次的说明。
- 上一次有“想调工具”的迹象。没开任何工具的请求（没有函数也没有 Google 内置工具，或 `tool_choice` 为 `none`）：结束原因为 `unexpected_tool_call`、`malformed_function_call`；结束说明里取得出被调用的名字（如 `print(default_api.google_search(...))`，只取标识符）；出现了函数调用（幽灵调用）；出现代码执行片段；只有思考或空 `STOP`（都要收到完成帧：只有思考之后断流、期限到期或浏览器无回应按断流处理），而且最后一条用户消息或系统提示含联网、搜索类词语（请求标志 `ask_search`）。带了工具的请求：调用了没声明的函数或没开的内置工具（函数调用、结束说明里的名字或代码执行片段），或以 `unexpected_tool_call` 结束而结束说明里没有声明过的名字；调用声明过的函数却格式坏了（`malformed_function_call`）不加，照常续写 1 轮。
- 上一次的结束原因不是读不出的结束原因、`malformed_response`、策略提示帧嫌疑、`too_many_tool_calls` 或 `missing_thought_signature`：这几种之后的发送一定没有说明（`malformed_response` 的续写轮与普通续写轮逐字节相同）。上游拦截类原因与救援轮的请求被拦截照常按迹象判断。

说明原文（中英双语）。没开任何工具时，救援轮用：

```
Tool availability: no tools are available in this conversation — you cannot search the web, open links, run code or call any function. Do not attempt or write out any tool call; keep writing in plain text using only what you already know.
工具说明：本次对话没有任何可用工具——不能联网搜索、不能打开链接、不能运行代码、不能调用任何函数。不要尝试或写出任何工具调用，只用你已经知道的内容，直接以文字往下写。
```

交出前的重新生成，以及只交出了思考、不带 model 轮与提示的重发（思考耗尽重发等，都还没写出正文），在上面那段后面接：

```
Answer directly in plain text; if up-to-date information would be needed, say briefly that you cannot search right now.
请直接用文字回答；如果需要最新信息，简短说明现在无法联网搜索。
```

带了工具、模型却调用了没声明的工具时用：

```
Only the tools declared in this request may be used; do not call or write out any other tool.
只能使用本次请求里声明的工具，不要调用或写出其他任何工具。
```

交出前的重新生成：工具类迹象第 1 次重新生成加说明，输入已经变了，不要求随机后缀（有随机后缀时照样换一个；原来因为没有随机后缀不重新生成的请求在范围内也可以重新生成 1 次）；加了说明的这次仍是工具类原因（又有想调工具的迹象，或结束原因为 `unexpected_tool_call`、`malformed_function_call`，带了工具时调用声明过的函数却格式坏了也算）就不发第 2 次（同因重复），按这次的结果结束（空回复，或 `ABNORMAL_FINISH_ERROR` 打开时 502）。流中断原样重发，不重新决定。普通请求不变（每请求 2 次、只换随机后缀）。每次加说明写一行 `抗截断 | 已加工具说明 | 原因=上一次 <迹象> | 类型=<无可用工具|只能用声明的工具>`（INFO），重新生成说明的“输入”写 `已加工具说明`（换了随机后缀时为 `已换随机后缀，已加工具说明`），中断记录这一段带标志 `hint`、日志行带 `说明=<类型>`，账本 `recovery` 带标志 `hint`。范围内的“中断记录”日志行另在同一类原因连续出现 2 次起带 `同因连续=<N>`（工具类原因与想调工具的迹象、上游给出的 `other`/`unspecified`、`malformed_response`、同一类断流、浏览器无回应各算一类，类别只看这一段本身的结果、不看之后是否真的发了带说明的一次，交出前的重新生成与交出后的各轮都算，中间夹着别的结束就从头计；只写进日志行，不进账本的中断记录列），普通请求的日志行不变。说明只陈述“这次能不能用工具”这一事实：不改写、不编码、不拆分用户内容，不针对任何审核。

结束标记（`internal/aistudio/end_marker.go`，第二层）：请模型在整条回复写完后单独一行写 `[[END]]`，网关把每一轮结尾的标记删掉；上游给出 `stop` 却缺标记时发一轮标记核对，认出“看似写完、其实没写完”的回复。

- 哪些请求加：带 `long-` 或 `full-`（`full-` 能包裹就包裹、不加标记，不能包裹、关了包裹或包裹降级之后才加，见下文[“工具包裹”](#工具包裹full-)）、本次经 Playground 或 Build 发送（第 4 步起 Build 与 Playground 一样挂续写计划、删标记的过滤器与核对轮，注入条件从“不经 Build、不经 Interaction”放宽为“不经 Interaction”；Build 编码同样在系统指令末尾拼接规则）、建出了允许续写的计划（不是结构化输出的“只体面结束”计划；官网续写计划从第一段起就加，之后各段除 max output 与续写 token 外逐字节相同，中途断开改用模拟续写之后照样带着）、`tool_choice` 不是必须调用或指定函数、救援轮数（`ANTI_TRUNCATION_MAX_ROUNDS`）不为 0。计划在注入之前按第一次发送的请求算出（与续写循环用的是同一份）；`LONG_OUTPUT_MAX_TOKENS=0` 时按单轮上限建“只救援”计划，照常加标记。带函数声明、带 Google 内置工具（含 `-online`）、`tool_choice=none`、历史里有函数调用、带停止序列的请求照常加。模型经 Interaction 通道生成、建不出计划（目录没有单轮上限、图片、语音、转写、要求非文本输出）时请求体里一律没有标记规则（删标记的过滤器只挂在续写循环里，加了规则网关又不删，客户端会直接看到 `[[END]]`）。加了时写一行 `抗截断 | 已加结束标记 [[END]] | 历史补标记=<N> 条`（INFO），范围内不加时写 `抗截断 | 不加结束标记：<原因>`（INFO；原因为 `模型经 Interaction 通道生成`、`建不出续写计划（<计划给出的原因>）`、`本请求用工具包裹`、`必须调用或指定函数`、`结构化输出`、`ANTI_TRUNCATION_MAX_ROUNDS=0（不发核对轮）`），同一句每请求最多一行。普通请求不加、不写。
- 注入的位置：在原生预填充记忆之后、整理成线格式之前，交出前的重新生成、改回补用户消息的重发、救援轮与延长轮都带着同样的注入，请求日志与降级判定用的“实际发送的输入”与停止序列的计数按注入后的内容。系统指令末尾另起一段（与客户端的系统指令之间空一行；没有系统指令时新建）追加下面的原文，在上文的工具说明之前；只在发往上游的请求里，不改请求日志与请求标志所依据的系统指令：

```
Completion marker: when your entire reply is finished, end it with [[END]] on its own line as the very last text. Write it exactly once and only after the whole reply is complete — never in your thinking, inside code, or in the middle of the reply. It is removed automatically and the user never sees it.
结束标记：整条回复全部写完后，在最后单独一行写 [[END]]，作为回复的最后一段文字；只写一次，只在整条回复写完之后写，不要写在思考里、代码块里或回复中间。它会被自动删除，用户看不到。
```

- 历史补标记：历史里每一条以正文结尾的 model 消息末尾追加一个新的文字 part `"\n[[END]]"`，不改原来的 part、不动思考签名（末尾只带思考签名的 part，如 Anthropic 客户端回传的正文块之后的 `redacted_thinking`，跳过它看前面的 part；新 part 仍追加在整条消息末尾）；以函数调用、思考或其他内容结尾的不补，只有签名、没有正文的也不补；历史以 model 消息结尾（客户端预填充或“继续”，含协议层已为它在末尾补了预填充提示的）时最后这一条不补。
- 识别（不分大小写）：两个 `[` 或 `［`、可选空格、`END`、可选空格、两个 `]` 或 `］`；Markdown 转义写法 `\[\[END\]\]`；外面可以包一层 `**`、`__` 或反引号；后面可以跟一个 `.` 或 `。`。
- 删除（每一轮一个过滤器，在丢掉后续轮次的思考与接缝处理之后，也在停止序列匹配之前：过滤器看到的正是客户端收到的正文，接缝去掉的重写部分不经过它，里面的代码栅栏不会被重复计入；接缝比对时不看扣住部分结尾独占一行的标记（连同它前后的空白），处理后原样接回去交给过滤器，短的一轮整轮扣在接缝里时结尾的标记不会被当成开头的残句、重叠或前言）：只在结尾删——标记（连同包裹符号与句点）独占一行、之后到本轮结束只剩空白时整段删掉，连同它前面紧挨着的空白；结尾是“栅栏内只有标记”的代码块（开头栅栏、标记、闭合栅栏）时连同空栅栏一起删；标记是最后一个代码块的最后一行、后面只有闭合栅栏与空白时只删标记那一行（闭合栅栏留下）。过滤器跟踪 ```` ``` ```` 与 `~~~` 栅栏，栅栏状态跨轮接上：每一轮开始时从本条回复已有的正文（客户端预填充或“继续”的那条 model 消息，加上之前各轮放行、已删标记的正文）算出仍打开的栅栏，上一段停在没闭合的代码块里时，这一轮的闭合栅栏不会被当成打开，标记是继承来的代码块的最后一行时同样只删标记那一行；行首状态每一轮重新算（续写轮、核对轮开头单独写的标记照样按独占一行判断）。这一轮还没放行过正文、整轮只是空白与一个标记时，不论栅栏状态都按结尾删（上一段留着没闭合的栅栏、核对轮只回了 `[[END]]`）。这一轮以完成帧 `stop` 结束、结尾是没闭合的代码块里独占一行的标记、之后只剩空白时，同样按结尾删（连同前面紧挨着的空白，不发核对，代码块仍没闭合；流式时这个标记一直扣在过滤器里，还没交出），写一行 `抗截断 | 结束标记写在没闭合的代码块里，已按结尾删除`（INFO，每请求最多一行）；不是以 `stop` 结束、或函数调用、代码执行与媒体之前扣住的这种标记不适用。除上面这些情形，栅栏内的标记、不独占一行的标记（如 wiki 链接 `[[End]]`）与正文中间的标记一律原样放行，放行的正文里出现过标记时写一行 `抗截断 | 正文中间出现结束标记，原样保留`（INFO，每请求最多一行）。流式只扣住可能是标记开头的几个字节连同前后的空白，来了不能接成标记的内容就放行（被整个扣住的正文事件带着思考签名时，签名作为独立签名事件照常交出；思考事件带着签名而末尾被扣住时，签名挂在之后放出的那段思考上，与不过滤时一样落在同一个思考块上，扣住的部分也不跨过签名与下一段思考接上）；函数调用、代码执行与媒体到来时，扣住的已是完整的结尾序列（模型照规则在调用之前把标记写成最后一段文字）就删掉，否则放行（标记不再在结尾），这一轮有函数调用本来就不要求标记、不核对；来源与引用不打断，独立签名不打断扣住的正文，但先放出扣住的思考（签名标志着一个思考 part 结束）。这一轮不是以完成帧 `stop` 结束（断流、出错、空闲到期、写到单轮上限等）时，结尾写到一半的标记（独占一行、两个左括号之后已写到 `END` 的开头，如 `\n[[EN`、`\n**[[END]]` 缺闭合包裹）丢掉，不交给客户端，也不写进下一轮的 model 轮，免得续写轮接着写出后半截、拼成客户端看得到的标记；只有括号（可能是链接的开头）、不在行首的照常放行；以 `stop` 结束时写到一半的标记原样交出，按缺标记核对。思考事件用同一个识别器只删标记字面量，不做判定。用量照上游（标记的 token 照常计入），回复指纹与重复回复检测按删掉标记后的正文算。与延长轮组合时只看最后一轮的结尾。
- 标记核对轮（上表）：一律补用户消息（原生预填充名单内的模型也补），续写的 model 轮照常（已写正文，已删标记），思考降到最低，工具与安全设置照原请求，提示原文（`aistudio.MarkerCheckPrompt`）为 `Your previous message ended without the completion marker [[END]]. If that message was already complete, reply with only [[END]] and nothing else. Otherwise continue it from the exact point where it stops: output only the text that comes next, without repeating, summarizing or restarting anything, without any preamble, and in the same language and formatting; end with [[END]] on its own line when the whole reply is finished.`。只回了标记（删掉后没有正文）：核对通过，按 `stop` 结束、不追加任何内容，不算无进展（这一轮只回了标记之后断流、流尾 5xx 或 503 等可续写的错误，或以 `other` 等结束同样算通过；之后的错误不丢，与“完成帧 stop 之后流尾报错”一样挂在结束事件上，客户端照样看到 `stop`，生成服务写一行 WARN、照流内错误处理账号状态，这次结束也不算模型资格验证成功）；回了正文：经接缝处理接上、标记照样删掉，以标记结尾算完成，又缺标记就按 `stop` 结束、不再核对；这一轮被中断或异常结束按判定表继续（断流而没写出正文时原样再发同一轮核对，见上文护栏）。每请求最多核对 1 次（计数在请求的同因护栏上，换号与改用其他模型共用）。请求日志的“方式”为 `标记核对`，账本 `recovery` 的触发码为 `marker`（例：`recovered:marker`）。以函数调用结尾的回复不要求标记；上游拦截、`malformed_response`、策略提示帧嫌疑、读不出的结束原因、救援轮的请求被拦截都不核对（按各自的行处理）；本请求出现过 `malformed_response`（交出后续写过，或交出前因它重新生成过）之后缺标记也不核对，按 `stop` 结束（交出后续写每请求最多 1 轮）；完成帧之后流尾报错也不核对；核对轮被内容拦截时与其他续写轮一样进换写法的阶梯。能力码 91 的模型（经 Playground 发送）不同：核对轮被拦截时不进阶梯、不重发，回复就此结束；核对没问成（被拦截，断流、出错而原样再发也用完，或因救援轮数用完、剩余额度不足等没有发出）时，核对轮没写出正文、本请求之前也没有被内容拦截过（交出前被拦截、重新生成过的也算拦截过），就照核对前的 `stop` 结束（`recovery` 标志 `check_failed`，例 `recovered:marker;check_failed`，核对轮的错误挂在结束事件上），否则按没写完结束（`max_tokens` + `interrupted`）；都不受 `ANTI_TRUNCATION_NONSTREAM_FAILURE` 影响。官网续写的一段以 `stop` 结束而缺标记时，核对轮按模拟续写发送（`stop` 没有续写 token），不算中途断开、不记 `official_break`；之前的分段交出过函数调用或媒体时不核对。官网续写带着续写 token 结束的一段放行标记过滤器扣住的全部内容（下一段接着同一次生成写），标记正好被切在两段之间时会原样交给客户端、多发一轮核对。
- 结尾核对（`internal/aistudio/tail_check.go`，方案 [anti-truncation.md](anti-truncation.md) 3.5.5）：模型已表示写完（以完成帧 `stop` 结束、标记在结尾，含上面写在没闭合代码块里、按结尾删掉的；包裹的最后一个有效 `final` 为 `more=false`），可见正文（接上客户端预填充）结尾的代码块或自定义标签却没闭合时，再发一轮点名结构的核对，请模型只补上闭合或接着写完。开关 `ANTI_TRUNCATION_TAIL_CHECK`（`off`，或 `fence`、`tag` 的组合，默认 `fence,tag`）。栅栏按 CommonMark 判断（去掉引用与列表标记，同种字符、不短于打开的才闭合），信息串不是单个语言名的 `~~~`（没有信息串，或 `~~~ 次日 ~~~` 一类）不核对（常被当作分隔线）；自定义标签只认行首打开或这一行最后一样东西的，要在系统指令、对话里任何一条消息的正文或本条回复里出现过 `</name>` 才核对（HTML 元素与 `<details>` 等容器不算），停在写到一半的标签头里不要求。每请求 1 次，占救援轮数，发出时同时算一次核对（之后不再发标记核对或包裹核对，所以每请求最多 2 轮核对）；本来要发标记核对或包裹核对（`more` 未表态）而结构没闭合时合并成一轮结尾核对（失败语义与原来的核对相同）。不包裹时一律补用户消息（`aistudio.TailCheckFencePrompt`、`TailCheckTagPrompt`、`TailCheckHeadPrompt`，按结构填上闭合写法，后接结束标记那一句），包裹时回执续接、最新一批最后一条回执带对应的指令，原文见 anti-truncation.md 3.8.7；思考降到最低，工具与安全设置照原请求，不加工具说明。核对轮的接缝按核对前的结尾形态认代码块（列表里、引用里与缩进 4 格以上的栅栏也算），点名的闭合栅栏不会粘在上一行末尾；停在标签头里时不补空格。写完之后发的这一轮：整轮落在接缝窗口里（窗口要凑到去掉重复的上文之后仍有 1024 字节才算满，接缝扣着开头时到达的来源、代码执行、函数调用等也先扣着）而没有收住任何结构的回复（旁白、致意）连同这些事件丢掉，第一行像前言、其余只有闭合写法时去掉第一行；因断流、上游静默等没写出正文时先把同一轮核对原样再发（见上文护栏）；不能再发，或新正文不到 1KB 就失败（断流、出错、429、被拦截、只有思考、从头重写）时按核对前的 `stop` 结束（这一轮的错误挂在结束事件上交给生成服务，客户端照样看到 `stop`，不换号、不进拦截阶梯），不受 `ANTI_TRUNCATION_NONSTREAM_FAILURE` 影响；写出 1KB 以上之后才失败的按上表接着救。能力码 91 的模型（经 Playground 发送）另有几处不同：核对轮被拦截时不进阶梯、不重发，回复就此结束；本请求之前被内容拦截过、核对轮又失败而结构还开着时，不退回核对前的 `stop`，写出的正文照交，因断流失败的接着续写，其余按没写完结束；与标记核对合并的那一轮已收住结构、没写别的时照核对前的 `stop` 结束。结构化输出、必须调用或指定函数、本轮（或官网续写之前的分段）有函数调用或媒体、出现过 `malformed_response`、完成帧之后流尾报不可续写的错误时不核对。请求日志的“方式”为 `结尾核对`，账本 `recovery` 的触发码为 `tail_fence`、`tail_tag`，结局标志为 `tail_merged`、`tail_kept`、`tail_closed`、`tail_more`、`tail_short`、`tail_dropped`、`tail_failed`、`tail_unclosed`（例：`recovered:tail_fence;tail_closed`）；发过核对、请求结束时结构仍没闭合时最终结果写“不续写：结尾核对后仍没闭合”。

没开任何工具、提示里又要求联网搜索的范围内请求，每请求写一行 `抗截断 | 提示里要求联网搜索，但请求没有开启搜索工具（模型名加 -online 可开启）| 依据=联网/搜索类词语 | 本请求在抗截断范围内：截断后的重试会加工具说明`（INFO，只写命中的类别，不写命中的文字）。第一轮不因此加说明，也不替请求打开搜索（会改变计费、额度与回复形态）；需要联网时模型名加 `-online`。

函数与 Google 内置工具：带函数声明的请求正文写到一半断了（断流、`other`、写到上限等）照常续写；本轮出现函数调用就不再续写（调用交出以后这一回合该由客户端执行工具），续写轮里出现的函数调用照常交出（本地调用 ID、工具约束核对照旧）并随即停止，结束事件照常交出，OpenAI Chat 的结束原因为 `tool_calls`。要求必须调用或指定函数（`tool_choice` 为 `required`、指定函数）时工具约束先扣住事件，扣住期间不算交出，按“工具选择”的核对与重新生成处理（加强工具要求，不加上文的工具说明）；调用出现后本轮即停，不涉及交出后续写。例外：要求调用却没有调用、上游以内容拦截类原因（`safety`、`recitation`、`blocklist`、`prohibited_content`、`spii`、`image_*`）结束时与普通请求一样不在同一账号上重新生成；范围内结束原因读不出时同样不重新生成；两者都以违约 502 结束（`The model stopped (<原因>) without calling …`；原因只写结束原因表里的名称与 `provider_<N>`，解码器保留的未知名称是上游给的任意枚举名，可能含中转禁用词，不写，改为 `The model stopped without calling …`，日志照常写原名）。`language`、`provider_<N>` 与解码器保留的未知名称与普通请求相同，照旧加强工具要求重新生成。带 Google 内置工具的请求同样续写，救援轮保留原工具与工具配置（同时带函数与内置工具时根 field 14 每轮照旧），代码执行片段按片段进入救援轮的 model 轮（模型知道已经执行过）；以 `too_many_tool_calls` 结束的照判定表按“救不回”结束。各轮的搜索来源与引用事件带轮次（`Event.Round`，不进 JSON），来源下标只指向这个事件自己的来源列表：流式各协议逐事件写出（Gemini 每块带本轮的 `groundingMetadata`），每个事件自洽；非流式在协议层按轮次合并：每轮取最后一份，来源列表依次追加，后一轮的 `groundingChunkIndices` 加上之前各轮的来源数，`webSearchQueries` 去重，`searchEntryPoint` 与 Maps 小部件 token 取最后一轮的（最后一轮没有时保留之前的），片段位置已在续写循环里换算到合并后的正文；合并了多轮的结果另把引用（OpenAI Chat 与 Responses 的 `url_citation`、Anthropic 末尾的来源列表）里完全相同的项去掉，普通请求与只有一轮的请求照原先逐事件追加、不去重。

“救不回”时不报错：模拟续写先交出扣住待比对接缝的正文，再发合并后的用量与 `max_tokens` 结束事件，结束事件带真实原因（`Event.ProviderReason`）：断流类（断流、浏览器无回应、空闲期限、504、4xx、期限、发送失败等）为 `interrupted`，异常结束类为原结束原因（`other`、`unspecified`、`malformed_function_call`、`unexpected_tool_call`、`malformed_response`），判定表第 16a 行为原结束原因（`too_many_tool_calls`、`missing_thought_signature`），上游拦截（含救援轮的请求被拦截）续写救不回时为 `interrupted`（不写拦截原因名：解码器保留的未知名称可能含中转的禁用词），策略提示帧嫌疑为 `policy_frame`。已输出的内容不重发也不丢；生成服务照流内错误的规则处理账号状态（额度 429 写回冷却、401 经复核标记登录失效）并记一行原因（上游 4xx 另记一行证据，末尾带 `| 自动续写第 <N> 轮`，见 [logging.md](logging.md)），这次结束也不算模型资格验证成功（不清掉刚写回的冷却）。前面的轮次已交出函数调用、最后一轮以错误中断时改按 `stop` 结束、去掉真实原因（客户端已收到完整的调用，见“函数调用之后上游结束生成”；最后一轮以 `other` 等完成帧结束、没有错误时照实际原因按 `max_tokens` 结束），账号的处理不变。每一轮的进度、救援的方式与触发原因、最终结果（已救回、未救回按 `max_tokens` 返回已写内容、救援轮结束原因读不出如实返回）写进请求日志，访问日志与用量账本的 `recovery` 记结果与触发码，日志不含正文、思考与提示词（行文见 [anti-truncation.md](anti-truncation.md) 3.17）。

对外输出：各轮的正文、思考与工具事件按顺序接成一条事件流（OpenAI Chat 为同一个 choice 的 `delta.content`，Anthropic 接在当前 text content block、不新开 message 与 block，Responses 为同一个 output_text item，Gemini 继续输出带正文的候选块，Interactions 为同一条输出流），用量与结束事件只在最后发一次，`[DONE]`、`message_stop`、`response.completed`/`response.incomplete`、`interaction.completed` 只在真正结束时写；轮与轮之间没有事件时各协议照常写心跳。结束原因：

| 情形 | 内部终态 | OpenAI Chat | Anthropic Messages | Gemini GenerateContent | OpenAI Responses | Interactions |
| --- | --- | --- | --- | --- | --- | --- |
| 救回（或没有截断） | 最后一轮的原因，通常是 `stop` | `stop` | `end_turn` | `STOP` | `completed` | `completed` |
| 救不回 | `max_tokens` 加真实原因 | `length`，choice 上带 `provider_finish_reason` | `max_tokens`，`message_delta`（非流式为 message）上带 `provider_finish_reason` | `MAX_TOKENS`，`finishMessage` 按原因写一句英文说明（见下） | `incomplete`/`max_output_tokens`，response 上带 `provider_finish_reason` | `incomplete`（没有这个字段） |
| 上游拦截而还没交出（如实结束；普通请求同样；抗截断范围内的内容类拦截先降低思考重新生成 1 次，重新生成之后仍被拦截或降不了思考时才是这一行） | 该原因 | 按上文“各协议的具体终态转换”：内容拦截类为 `content_filter`，`language`、`provider_<N>`、未知名称等为 `stop` 加 `provider_finish_reason` | `refusal`，或 `end_turn` 加 `provider_finish_reason` | 对应枚举（不认识的为 `OTHER`） | `incomplete`/`content_filter`，或 `completed` 加 `provider_finish_reason` | 内容拦截类为 `incomplete`，其余为 `completed` |

交出后的上游拦截（含救援轮的请求被 prompt feedback 拦截）断点续写，救回时按救回结束，救不回时按“救不回”一行结束（`provider_finish_reason=interrupted`），不再以拦截原因或 `prompt_<拦截原因>` 结束。结束原因写成 `prompt_<x>` 的只有上游把结束原因写成 `PROMPT_<X>` 这类表外名称（解码器保留的写法），按未知名称处理（`stop` 加 `provider_finish_reason`，Gemini 为 `OTHER`、不补说明），普通请求的输出不变。第一轮就被 prompt feedback 拦截时 400 的错误消息按拦截原因的官方说明（如 `unspecified` 为 `Prompt was blocked. (blockReason: UNSPECIFIED)`）。Gemini 救不回时的 `finishMessage` 优先于上游给出的结束说明：`interrupted` 为 `Response was interrupted upstream; partial output returned.`，`malformed_response` 为 `Response ended with a malformed upstream response; partial output returned.`，`policy_frame` 为 `Response stopped after a suspected upstream notice frame; partial output returned.`，其余为 `Response ended early upstream (<原因>); partial output returned.`。`provider_finish_reason` 的取值与这些说明都不含 quota、balance、credit、billing、permission、denied、insufficient、forbidden、api_key 等会让中转自动禁用渠道的单词（与下文工具约束违约的说明同一份清单）。救不回而抗截断参数要求返回错误（`aistudio.AntiTruncationOptions.FailureError`，由 `ANTI_TRUNCATION_NONSTREAM_FAILURE=error` 打开（默认 `partial`，保存后对新请求立即生效），对全部 `full-` 请求与客户端要求非流式的 `long-` 请求生效，`long-` 的流式请求固定交出已写内容；策略提示帧嫌疑与第二次 `malformed_response` 不受影响，始终交出已写内容，上游拦截续写救不回时与其他原因一样受它影响）时丢掉已写内容，以 `*aistudio.AntiTruncationFailedError` 结束：四套协议与 Interactions 一律按 HTTP 502（Gemini 格式 `INTERNAL`）返回固定英文文案，断流类原因为 `The response was interrupted upstream and could not be completed. Please retry.`，异常结束类为 `The response ended early upstream (<原因>) and could not be completed. Please retry.`，不按里面最后一轮的错误（上游 5xx、504、429、本服务期限）映射，不带 `Retry-After`、原因头与重试提示，上游原文只写管理日志；响应头已经提交时写流内错误，消息相同。本服务内不换号、不从头重来，是否换渠道交给中转。

用量：官网续写以最后一轮为基础（输入取最后一轮，正文、思考与工具 token 逐轮累加，total 为最后一轮 total 加之前各轮的这三项）；模拟续写以第一轮为基础（输入取第一轮：后续轮次的输入含发回上游的已输出正文，不是客户端的输入；total 为之前的 total 加新一轮的这三项；失败的一轮按已收到的输出估算），官网续写中途断开改用模拟续写之后的各轮按模拟方式并入（输入取之前各轮合并后的基准；官网续写的一轮上游没有给出用量时（中途出错，或写完却没带用量），这一轮的估算同样按模拟方式并入，不把输入记成 0），各轮实际的输入写在每轮的进度日志里。结束原因取最后一轮，不再续写时的 22 按 `max_tokens`。

与重新生成（见“客户端还没收到内容时重新生成”）的嵌套：重新生成只在还没向下游交出任何事件时发生，只可能落在第一轮的正文之前。第一轮的每次发送（含重新生成换了随机后缀、改回补用户消息的重发）都用同一份续写计划，官网续写的编码（generation config field 46、省略根 field 11）照旧；各轮的合并用量在每次发送的解码里从头计，被放弃那次的用量与结束事件不会并进来；第一轮还没交出事件就以可重新生成的原因（`malformed_function_call`、`unexpected_tool_call`、`malformed_response`、空回复、只有思考）结束时不写“第 1 轮结束”进度行（这次结果可能被重新生成放弃，不重新生成时只有一轮，等同普通请求，原因另有请求说明）；不延长的计划（只救援、结构化输出）第一轮就结束时同样不写。续写决定发第二轮之后不再重新生成、也不再按原生续写被拒换号，第二轮起的失败按上文的判定结束；接上新一轮之前先关闭上一轮已读完的响应体（第一轮的响应体同样提前关闭，原先各轮都挂到整个请求结束）；每个响应体只关一次（发下一轮之前、取消这一轮与请求结束几处关的是同一个只关一次的包装：`WAA_BACKEND=go` 的 HTTP/2 响应体重复关闭会对已结束的流多发一个 `RST_STREAM(CANCEL)`，浏览器不会这样发帧）；重新生成次数（每个请求 2 次）、续写轮数（64 轮）与救援轮数（`ANTI_TRUNCATION_MAX_ROUNDS`，默认 5 轮）互不占用。重新生成、续写回退的重发与续写的下一轮共用同一套号池准入（预占每分钟名额与出口令牌、按其他租约的预占判断、自己的预占不挡自己、同一租约不重复预占、没发出的随租约释放退还，不准入的原因写法相同）：重新生成与回退重发不准入时不发，续写的下一轮先预占再等到准入。

流尾：每一轮的流尾 google.rpc 状态在这一轮的帧之后、续写判断之前处理，按上文的判定表：5xx（504 除外）断点续写，504 与 4xx 按“救不回”结束；第一轮还没交出事件时与普通请求相同（429 照常冷却换号、5xx 重新生成）。同一个响应既以终止原因 22 要求续写、流尾又是错误（状态码不为 0）时按错误处理，不再延长。完成帧 `stop` 已经到达、之后流尾又报错时按回答已完整处理（`CompletedTrailerError`，不复用“函数调用之后”的文案）：不再发下一轮，客户端看到正常结束；生成服务写一行 WARN，照流内错误的规则处理账号状态（冷却、登录复核），这次结束不算模型资格验证成功，访问日志与用量账本的错误详情用独立前缀 `回答已完整后上游流尾报错（已按正常完成交给客户端）: `。完成帧结束原因读不出、或第一轮还没交出事件时以上游拦截类原因结束的，按该结束原因如实结束，流尾错误只交给生成服务处理账号状态（错误详情写明完成帧与交给客户端的结束原因，不因流尾错误重新生成）；已交出后以上游拦截类原因结束、之后流尾报错的照判定表断点续写（错误不可续写时不再发救援轮，按“救不回”结束）；已交出后的 `too_many_tool_calls`、`missing_thought_signature` 照判定表按“救不回”结束（`max_tokens`，`provider_finish_reason` 为原结束原因），流尾错误随失败进度交给生成服务；`other`、`unspecified`、工具类原因与 `malformed_response` 照判定表各自的行处理（流尾错误不把它们变成断点续写；错误不可续写时不再发救援轮，按“救不回”结束）；写满总上限之后才报错时如实 `max_tokens`。流尾状态码为 0 时照常续写。

期限：首事件前期限与 `FIRST_EVENT_TIMEOUT` 只管第一轮（第一轮里的重新生成照常每次重发重新起算首事件计时；续写的各轮在原始上下文上发送，不重新起算）；决定发下一轮时与开始发送时，总时长上限从此刻重新计算（照上游每轮重新计时的做法；每一轮仍受总时长上限约束），整段从建立请求上下文算起不超过总时长上限的 6 倍（默认 6 小时，原因里的期限为这个绝对上限）。一轮结束到下一轮开始发送之间（等号池准入）不算首事件后空闲，开始发送时从此刻重新计，准备 WAA proof、等响应头与首个字节仍受首事件后空闲期限约束。从第一轮起（第一轮开始解码时登记、不重算总时长；之后每轮决定发送时登记，`ContinuationProgress.Interrupt`）本服务的期限到期时只结束这一轮：取消这一轮的上下文（等号池准入、发送与响应体都用它），首事件后空闲期限到期按断点续写，这一轮的总时长上限或绝对上限到期按“救不回”结束（期限阶段由 `aistudio.RoundDeadlineError` 区分，不比对文字）；30 秒（`longRoundGrace`）后整个请求仍没有结束时才按期限到期结束，这一轮已经结束过一次后空闲期限再到期同样按原规则。正文开始后上游静默 90 秒（方案第 5 步，代码常量 `upstreamQuietLimit`，不做配置）：本请求有了第一个可见正文（正文或客户端函数调用；思考不算；`full-` 包裹时为第一个有效 `final` 还原出的正文）之后，上游连续 90 秒没有任何活动（与空闲期限同一来源：响应体实际到达的字节、事件、新的发送；上游还在发字节、只是没有正文事件时不算，包裹轮里 `final` 参数生成期间就是这样）就只结束这一轮（`RoundDeadlineError{Stage: quiet}`），按断点续写（判定表第 13 行，`recovery` 触发码与中断记录的原因都为 `quiet`；救援轮因此没写出正文时同一轮原样再发），写一行 `自动续写 | 第 N 轮正文开始后上游静默 90s，结束这一轮改为断点续写`（WARN）；只有思考时不查，仍按空闲期限（`REQUEST_TIMEOUT`）。静默算一类断流：连续两轮都因静默结束时按“同一类断流连续 2 次就停”体面结束（`same_cause`），中间隔着别的断流不算连续；包裹的 `full-` 例外（见下文“降级”）。首事件后由转发在收到第一个正文事件时开始查（本请求一旦有了正文，之后各轮都查；两轮之间等号池准入不算静默，开始发送下一轮时从此刻重新计），`full-` 扣住期间见下文。只结束登记的这一轮，不结束整个请求：没有登记、这一轮已经结束过一次时不做任何事，照空闲期限的规则；`REQUEST_TIMEOUT` 不长于 90 秒时不另查（空闲期限先到）。Build 流式代理调用同样按响应体实际到达的字节计（与 Playground 同一个计数）；Build 单次调用（只限付费权益的模型）的每一轮整段生成完才一次返回、生成期间没有任何上游字节，不查静默（续写进度带 `ContinuationProgress.Unary`，第一轮与之后各轮都是），这些轮次仍按空闲期限（`REQUEST_TIMEOUT`）。不带前缀的请求不查，行为与原先相同。首事件前扣住期间（必须调用工具）不触发，按原期限规则结束整个请求（`full-` 扣住整篇回复时例外，见下文）；第一轮被本服务结束而还没交出事件时不按“流中断”重新生成。离绝对上限不到一个首事件后空闲期限时不再发下一轮（同样按这一轮被结束处理）。账号上有 long- 请求的租约时，排空超时与后台关闭失败 Worker 的等待上限按这个绝对上限加 30 秒（体面结束的等待）再加 30 秒计算；救援轮的预占不把租约标记为 long-。每一轮结束记一行进度（见 [logging.md](logging.md)）。

#### full- 前缀（一次性完整输出）

模型名前缀 `full-`（不分大小写）为非流抗截断：生成服务把整篇回复扣住，写完（或确实救不回）才连同用量与结束事件一次交出，中途断了、停早了都在后台按上文的续写计划与判定表补好（续写、救援与护栏与 `long-` 相同；能包裹的请求用下文的工具包裹认出“看似写完、其实没写完”，不能包裹的才加结束标记），客户端看不到半截；代价是要等整篇写完才有内容。

- 解析：与 `long-` 同一套规则（`internal/api/model_alias.go` 的 `resolveRequestPrefixes`）：先去掉首尾空白与 `models/`，先按整个名称解析（目录 ID 本身以前缀开头时按目录 ID）；解析不到时去掉开头的一个前缀再试，剩下的名称能解析就停（例如目录里有 `long-context-model` 时 `full-long-context-model` 解析为它、只带 `full-`），还不行再去掉另一种前缀；每种前缀最多去一次（`full-full-x`、`long-long-x` 只去一次，剩下的名称按目录 ID 解析，解析不到时原名转发）。前缀与各后缀照常组合（`full-gemini-4-argon-low`）。只对能经 Playground 调用的文本对话模型标记，其他模型按普通请求处理并记一行说明（`模型名带 full- 前缀，但 <模型> 不是能经 Playground 调用的文本对话模型，不自动续写，按普通请求处理`，与 `long-` 同一措辞）；额度用完改用其他模型时按目标模型重新判断（换到不适用的模型时清掉标记、写同样的说明）。请求日志写 `模型名带 full- 前缀已识别，发送时按模型目录决定是否自动续写 | …`；访问日志与用量账本的模型为去掉前缀的目录模型名，靠 `req_flags` 的 `full` 区分。
- 两个前缀叠加：`long-full-x` 与 `full-long-x` 都接受、不分先后：交付按 `full-`（扣住、一次性交出、失败方式生效），总时长与账号排空按 `long-`（每轮重新计算总时长、绝对上限 6 倍，租约标记 long-），请求日志另写一行 `同时带 long- 与 full-：一次性交付，总时长按 long-`。
- 模型列表与单模型查询：`/v1/models`、`/v1beta/models` 为每个能续写的文本对话模型再列一个 `full-<模型>`（显示名后加 ` · 一次性完整输出`）；前缀与后缀的组合、两个前缀叠加的写法不逐个列出，单模型查询（`GET /v1/models/full-…`）按上面的规则查到并以请求的名称返回（去掉前缀之后不再按列表里的 `long-<模型>`、`full-<模型>` 查，`full-full-x`、`long-long-x` 与生成请求一样查不到）。
- 范围：与 `long-` 相同，选号先在所有账号的 Playground 里选，不拿来做 Build 试探；没有可用的 Playground 账号、经 Build 通道发送时同样扣住、续写与一次性交出（第 4 步起；写 `模型名带 full- 前缀，本次经 Build 通道发送：自动续写与抗截断照常进行（各轮按 Gemini API 格式发送）`；能包裹的照下文“工具包裹”在 Build 上同样包裹，不能包裹的加结束标记 `[[END]]` 并做标记核对）；Interaction 模型清掉标记并写说明。`ANTI_TRUNCATION_ENABLED=false` 时 `full-` 去掉前缀按普通请求处理（`模型名带 full- 前缀，但抗截断已关闭（ANTI_TRUNCATION_ENABLED=false），按普通请求处理`；两个前缀叠加时只去掉 `full-`，`long-` 按上文抗截断关闭时的规则，写 `模型名带 long- 与 full- 前缀，但抗截断已关闭（ANTI_TRUNCATION_ENABLED=false）：去掉 full-，long- 只在写到单轮上限时续写`）；`LONG_OUTPUT_ENABLED` 不管 `full-`（叠加时只去掉 `long-`，按 `full-` 处理）。Interactions 入口的流式 `long-full-` 请求（`full-` 退回边写边发、按 `long-` 抗截断）同样只去掉对应的前缀：只关抗截断时按 `long-` 抗截断关闭时的规则、写同一行说明；只关 `LONG_OUTPUT_ENABLED` 时照只带 `full-` 的流式请求边写边发，写 `模型名带 long- 与 full- 前缀，但自动续写已关闭（LONG_OUTPUT_ENABLED=false）：去掉 long-，按 full- 处理（Interactions 入口的流式请求边写边发，按 long- 抗截断）`。建不出续写计划（目录没有单轮上限、要求非文本输出等）的请求照样扣住、一次性交出，只是不续写、不加结束标记。
- 扣住（`internal/aistudio/full_output.go`）：Generate 在解码循环里把交给下游的内容事件（正文、思考、函数调用、来源等）全部扣住，与必须调用工具的扣住叠加时“都放行才放出”；扣住开始时暂停首事件计时，请求仍在首事件前（换号、首事件判定不变），首事件前期限改为总时长上限、连续一个 `REQUEST_TIMEOUT` 没有上游活动才算空闲。事件放进扣住缓冲的那一刻就当作已交出（判定表的 D）：正文或客户端函数调用进了缓冲之后的中断由续写接着写，不再“交出前重新生成”；只扣住了思考或什么都没有时仍按交出前处理（同账号重新生成、换号、冷却或 HTTP 错误，与普通请求相同）。同账号重新生成时扣住的内容随之丢掉。只有客户端函数调用进了缓冲才算“已交出函数调用”（之后的上游拦截照“函数调用之后上游结束生成”按 `stop`），正文不算：扣住正文后上游以 `safety`、`prohibited_content` 等结束时结束原因原样交出。命中停止序列时先交出停止序列之前的正文。放出的内容事件带上游到达时刻，降级判定按它计算出字速度（不按一次放出的时刻）。
- 扣住期间本服务的期限：第一轮开始解码时登记的这一轮结束函数在扣住期间同样生效（建不出续写计划的请求也登记）：空闲期限到期只结束这一轮（已得到正文时断点续写；建不出计划时按下面的失败方式收尾），总时长上限到期按“救不回”交出已写内容（失败方式为 `error` 时回 502，不是 504）；这一轮还没得到正文时按原期限规则结束整个请求（对外 504，`本服务扣住期间空闲期限 <期限> 到期（full- 一次性交付扣住输出，上游没有动静）`），不换号、不同账号重新生成。正文开始后上游静默 90 秒（第 5 步）在扣住期间同样生效：扣住开始不等于正文开始（思考也扣住），Generate 把第一个可见正文（正文或客户端函数调用，包裹时为第一个有效 `final` 还原出的正文或绕过的普通正文；思考不算）放进扣住缓冲时经首事件计时通知生成服务（`FirstEventClock.MarkHeldContent`，与 `PauseFirstEvent` 同一个对象），之后请求上下文的扣住分支另按 90 秒查（仍按上游活动续期），到期只结束登记的这一轮、断点续写（写同一行 WARN），不等 `REQUEST_TIMEOUT`；之前（只扣住了思考或还什么都没有）仍按空闲期限，避免在思考阶段按“还没得到正文”从头重来。建不出续写计划的 `full-` 不通知（不能断点续写，扣住期间只按空闲期限）；Build 单次调用的各轮同样不查（见上文 `long-` 的期限）；扣住没有生效时（首事件计时恰好到期）的通知不算，新的一次扣住从没有可见正文算起。救援轮同样在扣住期间按 90 秒查（新一轮登记时重设计时）。只带 `full-` 时续写的各轮不重新计算总时长上限（整个请求以第一轮开始时算出的总时长上限为准，默认 1 小时），离它不到一个首事件后空闲期限时不再发下一轮；租约与续写预占都不标记 long-（排空超时保持普通请求的上限）。
- 心跳与写出：客户端要求流式时协议层照常先扣住响应头（最多 50 秒，见“写出流式响应头前的等待”），之后按各格式发心跳（OpenAI Chat 的数据型空块、Anthropic 的 `ping`、Responses 的 `response.in_progress`、Gemini 的空候选块），写完时一次写出全部内容（OpenAI Chat 的各个 `delta.content` 块、Anthropic 的完整 content block 等，写出函数与边写边发相同）。非流式请求生成期间连接上没有任何字节（本服务不设写超时，不写前导空白当心跳），写完时一个响应。
- Interactions 入口的例外：`full-` 流式请求退回边写边发（按 `long-` 抗截断，`Alias.FullStreamed`，额度用完改用其他模型时同样按 `long-`；源模型对 `full-` 不适用、改用能续写的模型时同样按 `long-`，不变回扣住整篇），请求日志写一行 `模型名带 full- 前缀，但 Interactions 入口的流式请求改为边写边发（按 long- 抗截断）：…`（这种格式等待期间只有 `: ping` 注释，中转会丢掉，整篇扣住时中转后面的连接一直没有数据）；`req_flags` 仍记 `full`、不记 `long`。非流式照样一次性交付。
- 失败方式（`ANTI_TRUNCATION_NONSTREAM_FAILURE`：`partial` 默认或 `error`，保存后对新请求立即生效，进行中的请求按开始时的值）：对全部 `full-` 请求生效（客户端要求流式也管），也管客户端要求非流式的 `long-` 请求（`long-` 的流式请求固定 `partial`）。`partial`：救不回时交出已写内容，按 `max_tokens` 结束并附真实原因（上表“救不回”一行）。`error`：扣住的内容丢掉，交出 `*AntiTruncationFailedError`，响应头还没提交时回 HTTP 502（`The response was interrupted upstream and could not be completed. Please retry.`，见上文状态映射），已提交（扣住超过写出响应头前的等待）时写流内错误；本服务内不换号、不从头重来（扣住期间已得到正文后的 429（额度类）、401 与由 429 写入的额度类冷却不在此列，先按下文[“救援时换号”](#救援时换号第-7-步)换号接着写，不受失败方式影响，换不成才按失败方式结束；错误原因里带着的输入超限不改走 Build 或更高权益的账号，Worker 失败不在重建后重放）、不按额度用完改用其他模型（源模型额度用完、已改用目标模型时也不再试后面的目标，不换成源模型的 429），也不包装成模型过载，是否换渠道交给中转；账号状态与 `partial` 时相同，只按流内错误的规则处理一次（4xx 证据、401 复核、429 不升档的冷却，403 只记证据），不按首个事件的错误再冷却、登记或计入出口判定。策略提示帧嫌疑与 `MALFORMED_RESPONSE` 第二次出现不受失败方式影响，始终交出已写内容；上游拦截续写救不回时与其他原因一样按失败方式结束。工具约束违约（必须调用、指定函数、strict Schema 核对不过）不算截断，同样不受失败方式影响：扣住的内容丢掉，与普通请求一样按工具约束的错误返回（不改写成 `max_tokens`，扣住的是函数调用时也不改成 `stop`）。已得到正文后、续写循环之外以错误结束（建不出续写计划时的断流等）同样按失败方式：`partial` 按 `max_tokens`（`provider_finish_reason=interrupted`）交出已写内容，错误照流内错误的规则处理账号状态，请求日志写 `自动续写 | full- 一次性交付：输出中断，按 max_tokens 结束（已写内容完整返回） | …`（扣住期间被本服务的期限结束时写 `full- 一次性交付：第 1 轮被本服务结束（<原因>），…`）。
- 日志：首事件等待超过提示时间时写 `full- 一次性交付：扣住输出直到写完 | 已等待=… | 模型=… | …`（INFO，代替“生成服务扣住上游事件等待工具调用”）；访问日志的首事件时间是整段写完的时刻，诊断时按 `req_flags` 的 `full` 区分。只带 `full-` 的请求第一轮就写完时不写“自动续写 | 第 1 轮结束”（时间线不多一行），发了救援轮或延长轮时照 `long-` 写每轮进度与最终结果。

##### 工具包裹（full-）

`full-` 请求在 Playground 与 Build 上额外声明一个内部函数 `final(content, more)`，并在系统指令末尾写明整篇回复在这一轮里按顺序拆成多次 `final` 调用连续发出、不用等回执（通常每次一个自然段，只在自然段之间分段，一个自然段不管多长都放在同一次里，很长的代码块可以在行与行之间分开），只有完成整篇的那一次 `more=false`；网关在每一轮的解码里把 `final` 还原成正文，客户端只看到普通文字，看不到任何 `final`、函数调用、`tool_calls`、`tool_use` 或 `finish_reason=tool_calls`（`internal/aistudio/wrap.go`，方案 [anti-truncation.md](anti-truncation.md) 3.6）。包裹时不加结束标记，`more` 就是结束记号：`more=true` 而上游已正常结束就是“看似写完、其实没写完”，直接续写，不用核对。只包模型输出：用户消息、客户端系统提示与历史一个字不改，指令只讲交付格式。

- 适用条件（全部满足才包裹，在 `Client.Generate` 里判断）：带 `full-`（叠加 `long-` 也算）且包裹开着（`FULL_OUTPUT_WRAP`，默认 `true`，保存后对新请求立即生效；为 `false` 时 `full-` 一律改用结束标记 `[[END]]` 加核对（`ANTI_TRUNCATION_MAX_ROUNDS=0` 时不加标记，见上文“结束标记”的“哪些请求加”），写 `工具包裹 | 不包裹：FULL_OUTPUT_WRAP 已关闭`）；本次经 Playground 或 Build 发送（第 4 步起 Build 也包裹，写法见下文的 Build 一条；模型经 Interaction 通道生成时不包裹）；不是图片、语音、转写或要求非文本输出；模型目录有 `function_declarations` 能力且建得起续写计划；客户端没有函数声明、`tool_choice` 不是 `none`（`none` 时编码器一个工具都不发，`final` 会被丢掉）；没有 Google 内置工具（含 `-online`）；不是结构化输出；历史里没有函数调用或函数结果；历史不以 model 轮结尾（客户端预填充或“继续”）；不是经 Playground 发给能力码 91 的模型（不论这次分不分段：一次 `final` 调用整段到达，被拦截切断时整段都没了，普通正文能留到断处；经 Build 发送时照样包裹）；本请求还没有降级；本模型（目录模型 ID + 通道）没有因连续 3 次“发一段就停”暂停包裹（进程内记忆，见下文“降级”；这一条排在最后，原因写 `本模型近期连续 3 次发一段就停，暂停包裹至 HH:MM`）。不满足时照常加结束标记 `[[END]]`（上文），写一行 `工具包裹 | 不包裹：<原因>`（INFO），满足时写 `工具包裹 | 已启用 | 声明=final`（INFO），每请求各最多一行；包裹时另写 `抗截断 | 不加结束标记：本请求用工具包裹`。请求标志 `req_flags` 补上 `wrap`（插在 `full` 之后；包裹的 `full-` 照样记 `no_tools`）。
- 注入（通过适用条件后、本次发送之前加在整理前的请求上，重新生成经同一份请求重建，不重复叠加）：函数声明追加到 tools（`ToolConfig` 留空，即自动；Playground 线格式为 `["final", <说明>, [6,…,[["content",[1,null,<说明>]],["more",[4,null,<说明>]]],["content","more"]]]`，只声明 `final` 时根数组 11 项，不出现根 field 14）；系统指令在客户端系统提示之后换行追加交付规则（客户端系统提示的字节不变，没有系统提示时就是规则本身）。`final` 不进客户端工具契约、不经过工具约束的核对。声明的说明与交付规则原文：

```
name: final
description: Deliver the next chunk of your reply to the user. One-way output: it performs no action and only returns a delivery receipt. Emit the whole reply as consecutive final calls in this turn, in reading order. Set more=false only on the chunk that completes the entire reply.
content (string, 必填): The next chunk of the reply, exactly as the user should see it (keep Markdown, code and line breaks). Usually one paragraph. Split only at a paragraph break (blank line); never inside a paragraph, sentence, list or table. A very long code block may be split between lines. A long paragraph stays in one chunk whatever its length.
more (boolean, 必填): true if more chunks of this reply follow in further final calls; false only on the chunk that completes the entire reply.
```

```
[Reply delivery]
Deliver 100% of your user-facing reply through the `final` function. Do not write reply text outside `final` calls.
`final` only carries text to the user. It performs no action and returns only a delivery receipt.
Split the reply into consecutive `final` calls in this same turn, in reading order, usually one paragraph per call. Split only at a paragraph break (blank line); never inside a paragraph, sentence, list or table. A very long code block may be split between lines. A long paragraph stays in one call whatever its length.
Emit all calls in this turn without waiting for the receipts.
Set `more: true` on every call except the last. Set `more: false` only on the call that completes the entire reply.
Write the reply exactly as you would without this rule: same content, language, formatting and length. This delivery format does not change the task.
No other tools are available. Never call or invent any function other than `final`.
【回复交付】全部回复正文都通过 `final` 函数在这一轮里按顺序连续分段发出，不用等回执；通常每次一个自然段，只在自然段之间（空行处）分段，不要在自然段、句子、列表或表格中间分段，很长的代码块可以在行与行之间分开，一个自然段不管多长都放在同一次里；不要在 `final` 之外直接写正文。除最后一次外 `more` 都设为 true，只有整篇回复完全写完的那一次设为 false。这只是交付方式，回复的内容、语言、格式和长度与平时完全一样。除 `final` 外没有其他工具，不要调用或编造其他函数。
```

- 拆包（在续写循环每一轮的解码回调里、交给 Generate 之前，`final` 绝不以函数调用事件到达 Generate：否则“已交出函数调用”的处理会把之后的拦截改成 `stop`）：名字为 `final`（兼容 `default_api:final`、`default_api.final`）且 `content` 为字符串的调用转成一段正文（分隔 + content，清掉签名），原调用连同签名记下供续接；`more` 缺失或不是布尔值记“未表态”；`content` 缺失或不是字符串记“参数不符”，不交出；名字不是 `final` 的调用是幽灵调用，不交出、只记名字（不记参数）；普通正文先放进本轮缓冲，轮末先去掉策略提示帧嫌疑那一帧（本轮形态异常的最后一个带内容的帧）里的普通正文（不算正文、不交出，也不计入绕过字节数；之前形态正常的照常处理），之后有有效 `final` 就丢掉缓冲（通道冲突，常见的是开场白），没有就是本轮输出（绕过）；思考第一轮照常、第二轮起丢弃；独立签名不交给客户端；引用、来源、代码执行、媒体万一出现照常交出，并按“本轮有其他输出”停止续写。带 `final` 调用的帧也参与“本轮最后一个带内容的帧”的形态比较（策略提示帧嫌疑）。由 `final` 还原的正文不算“已交出函数调用”，之后的上游拦截照判定表续写，不会因此被改成 `stop`。
- 拼接与去重：段与段之间，上一段以换行结尾或下一段以换行开头时直接拼，否则在代码栅栏外补 `\n\n`、栅栏内只补一个 `\n`（跨轮的第一段同样适用，栅栏状态与结束标记过滤器同一套规则）；续写轮的第一段与已累计正文末尾按上文的接缝处理比对（“发一段就停”的降级轮已是纯文本续写：接缝的末尾重叠、重写半句、词中断开、从头重写都没命中、开头没有空白时，照段间分隔补 `\n\n`、栅栏内补 `\n`，不补空格，请求日志写 `自动续写 | 第 N 轮接缝处理 | 规则=段间分隔 | 补上=… 字节`；W8 第 2 次的降级轮照普通接缝处理）；续写轮开头与之前各轮已送达的某一段完全相同（去掉首尾空白后不少于 20 字节）的段丢弃（续写轮把已送达的段重发了一遍），写一行 `工具包裹 | 第 N 轮丢弃与已送达的某一段完全相同的段 | 字数=…`，出现第一个不重复的段之后不再去重；第一轮不去重，同一轮里合法重复的段（副歌、重复的代码块）原样保留。
- 结束说明改写：包裹轮（以及降级之后的各轮）的结束事件里含函数调用写法的结束说明（工具类结束原因的说明一律算）在交给 Generate 之前换成 `Upstream function call omitted: <函数名> (N characters)`（函数名只取标识符：`final` 写 `final`，幽灵调用一律写 `undeclared function`；N 为原说明的字数），管理日志的“上游结束说明”、重新生成说明、Gemini 原生接口的 `finishMessage`、`ABNORMAL_FINISH_ERROR` 的错误与账本错误列都只看到改写后的文字；中断记录只记被调用的名字与原说明的总字数（`工具调用片段=结束说明里的调用 default_api.final（结束说明共 812 字）`）。
- 判定增量（在上文判定表之上，先判读不出与策略提示帧嫌疑）：读不出的结束原因与策略提示帧嫌疑照判定表如实结束，之前还原的正文照样交出；上游拦截类结束原因不再先判，与其他结束原因一样按包裹的规则：最后一个有效调用 `more=false`（`stop`、上游拦截或其他原因，之后才断流的也算）按 `stop` 结束，`more=true` 或还没表态时断点续写；工具类结束原因、幽灵调用、参数不符续写 1 轮（回执末尾加“没有其他工具”），第 2 次出现降级为不包裹再续写 1 轮（不受“无进展”“同一位置反复断”与同因护栏限制，只放行这一次），降级后同因再现才按同因护栏停；`stop` 且 `more=true` 直接续写（触发码 `more`，不占核对次数），例外是“发一段就停”：本轮有效 `final` 恰好 1 个、`more=true`、以 `stop` 结束（没有幽灵调用、参数不符，不是策略提示帧嫌疑；有效调用之外的开场白是通道冲突、不影响认定；完成帧 `stop` 之后流尾报错时照 `more=true` 体面结束、不算）时疑似在等回执，不发回执续接，本请求立即降级为不包裹再续写 1 轮（见下文“降级”），有效 `final` ≥2 个的照常回执续接；`stop` 而 `more` 未表态、或只有普通正文（绕过，recovery 标志 `bypass`）发 1 次核对轮（与标记核对共用每请求 1 次，本请求出现过 `malformed_response` 后不核对），核对过后按 `stop` 结束、不降级；写到单轮上限延长（被切断的那段整段丢失，有正文 token 而没有还原出正文时同样延长，但只放行连续 1 次：上一次还原出正文以来已经整段丢失过一次、这一轮又是这样时不再延长，按 `length` 体面结束、`provider_finish_reason=interrupted`，不一轮接一轮地延长到输出总上限）、断流、504、`malformed_response`、`other`/`unspecified` 照判定表；完成帧之后才出错的工具类中断，错误可续写（流尾 5xx 等）时同样按上面的工具类规则，不可续写时按判定表体面结束。已有正文之后，续写轮一个有效调用、普通正文都没有、只有思考（`stop`、`other`、`unspecified`，或只有思考就写到单轮上限、总上限还没到）时发思考耗尽重发（每请求 1 次，占救援轮数，回到上一批回执、指令同上一轮，输出上限照常、剩余输出额度护栏照常）；什么都没有就以 `stop` 结束时不按写完了交出（最后一个有效调用不是 `more=false`），照 `more=true` 再发一轮回执续接，上一轮也是救援轮时按“无进展”体面结束；核对轮什么都没回（只有思考或空回复，以 `stop`、`other`、`unspecified` 结束或只有思考就写到单轮上限都一样）按核对过、`stop` 结束，不再发送（不发思考耗尽重发，免得沿用核对指令再问一次）。完成帧 `stop` 之后流尾报错（判定表第 15 行）时不在刚报错的账号上再发一轮：本该续写的（`more=true`、`stop` 加幽灵调用或参数不符、只有思考、空回复）按 `length` 体面结束，本该核对的按 `stop` 结束，流尾错误都随结束事件交给生成服务（429 写冷却、401 复核照常）；失败方式为 `error`、按配置返回错误时结束事件不再交出，流尾错误就是这一轮的错误，随续写失败进度与返回的错误交给生成服务（同样写冷却、复核），不丢。还没有正文时只有思考照判定表；第一轮一个字都没得到时照判定表交给 Generate 的同号重新生成，这时要加说明只加包裹专用说明 `Only the final function is available; do not call or invent any other function. Deliver the reply through final.`（另起一行接中文“只有 final 一个函数可用，不要调用或编造其他函数，回复通过 final 交付。”），不加“本次没有可用工具”那三段；被放弃的这次以 `malformed_response`、读不出的结束原因等结束时（判定表里不加说明的几种），即使另有幽灵调用、参数不符或结束说明里的调用也不加任何说明，中断记录的“同因连续”也不按工具类计。
- 回执续接（包裹的续写轮，请求日志的方式为 `包裹续写`、`包裹核对`，接续方式为 `回执续接`）：contents 为客户端原对话，加上之前各轮中至少有一个有效调用的批次，每批一条 model 轮（有效 `final` 调用，参数与签名原样，没有签名的编码时补跳过值）与一条工具结果轮（每个调用一条名为 `final` 的 functionResponse），前面各批回执只写 `{"status":"delivered"}`，最新一批最后一条回执带指令：正常续写 `The chunks above were delivered. The reply is not finished yet. Continue it immediately from exactly where the last delivered chunk ends: do not repeat, summarize or restart anything already delivered, and do not add a preamble. Emit all remaining chunks now as consecutive final calls in this turn, and set more=false only on the chunk that completes the entire reply.`；被切断时开头换成 `The reply was cut off after the chunks above; anything after them was not delivered.`；工具类原因末尾再加 `No other tools exist; deliver the rest of the reply only through final.`；核对为 `The last chunk did not state whether the reply is finished. If the entire reply is already complete, call final once with content "" and more=false. Otherwise continue from exactly where the last delivered chunk ends, without repeating anything, and set more=false only on the chunk that completes the entire reply.`（核对轮回 `content=""`、`more=false` 算核对通过，按 `stop` 结束、不追加内容）。绕过的那一轮追加一条文字 model 轮与一条用户轮 `Your previous message was delivered as plain text. If it is already complete, call final once with content "" and more=false. Otherwise continue it from exactly where it stops through final calls, without repeating anything, and set more=false only on the chunk that completes the entire reply.`。最新一轮一个有效调用都没有时回到上一批回执。思考降到最低，输出上限为 `min(单轮上限, 总上限 − 已计入的输出)`，safetySettings、tools、toolConfig 与第一轮逐字节相同；系统指令照第一轮，只有不带模型轮的重发与思考耗尽重发在有想调工具的迹象时，按方案 3.14.1 在末尾另接包裹专用说明（见上文判定增量）。
- 降级（W8 第 2 次；“发一段就停”第一次出现；包裹轮因上游静默被判断流连续第 2 次）：本请求之后不再包裹（换号与改用其他模型的各次尝试也不包裹）。降级后的下一轮把之前的回执批次与文字轮合并成一条纯文本 model 轮（已累计的正文），去掉 `final` 声明与交付规则（tools、系统提示与客户端原始请求逐字节相同），加结束标记（历史补标记照常），用户轮用上文的续写提示（接结束标记的一句），系统指令末尾按普通请求的规则加工具说明（W8 引起的加前两段；“发一段就停”与静默引起的迹象按去掉包裹的客户端请求判断，通常不加，这一段为空串或只重发已送达的段而提示要求联网时照规则加）；请求日志里降级轮的方式为 `异常结束续写`（W8 第 2 次）、`模拟续写`（“发一段就停”，不记 `包裹续写`）或 `断点续写`（静默），接续方式为 `补用户消息`；静默引起的：包裹轮第 1 次因静默结束照判定表断点续写（仍包裹，回执为被切断），紧接着的包裹轮又因静默结束时（这一轮常常只新增了不到 64 字节）不按“同一类断流连续 2 次”“同一位置反复断”停，降级再续写 1 轮，降级后再因静默结束才按同因护栏停（`recovery` 例 `recovered:quiet,quiet;wrap_degraded`），接缝照普通接缝处理（与 W8 第 2 次相同）；之后各轮按普通请求的续写规则（结束标记、标记核对、续写），函数调用（原请求没有函数，都是幽灵调用）照样拦下、不交给客户端。降级轮占救援轮数，与 W8 第 2 次一样只放行这一次（不受“无进展”“同一位置反复断”与同因护栏限制）。写一行 `工具包裹 | 降级：<原因>`（WARN；原因为 `工具类中断第 2 次（…）`、`发一段就停（疑似在等回执）` 或 `包裹轮因上游静默被判断流连续第 2 次`），账本 `recovery` 带标志 `wrap_degraded`（“发一段就停”另加 `one_chunk`，触发码仍为 `more`，例 `recovered:more;wrap_degraded,one_chunk`）。进程内的包裹暂停记忆（`internal/aistudio/wrap_pause.go`）：按“目录模型 ID + 通道（Playground/Build）”记，同一键连续 3 次“发一段就停”就暂停包裹 30 分钟（该键的 `full-` 改用结束标记，每请求写一行 `工具包裹 | 不包裹：本模型近期连续 3 次发一段就停，暂停包裹至 HH:MM`），到期自动恢复；该键的一次包裹轮里交出 ≥2 个有效 `final`、或第一轮就 `more=false` 写完时计数清零；W8 第 2 次、静默等其他降级不计入，不包裹的请求不影响计数；认出即计入：救援轮数用完（含配成 0）、剩余输出额度不足、过载收紧、达到最多轮数而不让发降级轮时，本请求不降级、按“救不回”结束（`recovery` 没有 `wrap_degraded`、`one_chunk`，不写降级的 WARN，最终结果行的原因里有 `发一段就停（疑似在等回执）`），但仍计入记忆；没有配置项，重启后清空。其余的“包裹失败记忆”第二期再做。
- Build 上的包裹（第 4 步起，方案 3.6.9）：适用条件、注入的声明与交付规则（逐字与 Playground 相同）、拆包、判定、回执续接、拼接去重、降级与暂停记忆都与 Playground 相同（续写循环两个通道共用），只有编码不同。Build 能真正强制：编码器见到请求带包裹（`GenerateRequest` 上不序列化的内部标记，不借 `ToolConfig.Mode = "required"`，工具约束的核对等也读那个字段）时写 `toolConfig.functionCallingConfig = {"mode":"ANY","allowedFunctionNames":["final"]}`，`final` 声明照 Build 现有规则写进 `functionDeclarations`（`parametersJsonSchema`：`content` 为字符串、`more` 为布尔值、两项必填，与 Playground 的声明同义）；用户消息、客户端系统提示与历史一个字不改，WAA binding 的组成规则不变（Build 的 binding 取整个代理请求体，包裹只改变请求体内容），发送方式不变。ANY 模式下模型只能输出函数调用，绕过正常不会出现，万一出现照上文规则处理。函数参数在 Build 的流式与单次调用（只限付费权益、经 `ProxyUnaryCall` 一次返回的模型）里都整段到达，同样在解码回调里拆包，`final` 不以函数调用事件到达生成链路；结束说明（`candidates[].finishMessage`）照上文改写；带 `final` 调用的 chunk 也参与“本轮最后一个带内容的 chunk”的形态比较。回执续接按 Gemini API 格式：每批一条 `role=model` 的 content（有效 `final` 的 `functionCall`，参数与 `thoughtSignature` 原样，没有签名的照 Build 现有规则补 `skip_thought_signature_validator`）加一条 `role=user` 的 content（每个调用一条 `functionResponse`，`name=final`，`response` 前面各批只写 `{"status":"delivered"}`、最新一批最后一条带指令），safetySettings、tools、toolConfig（含 ANY + `["final"]`）与第一轮逐字节相同；系统指令照第一轮，只有不带模型轮的重发与思考耗尽重发在有想调工具的迹象时，按方案 3.14.1 在末尾另接包裹专用说明（与 Playground 相同）。降级之后的各轮去掉 `final` 声明的同时去掉 ANY + `["final"]`，tools 与 toolConfig 回到客户端原始请求的写法（客户端没有工具时两项都不写）。带 Google 内置工具（含 `-online`）、`tool_choice=none` 时 Build 上同样不包裹（不会写出 ANY + `googleSearch`）。暂停记忆按“目录模型 ID + Build”单独记，与 Playground 互不影响。只在 Build 上可用的模型目录没有 `function_declarations` 能力，不包裹。
- 日志：每轮一行 `工具包裹 | 第 N 轮 | 段数=… | 各段字数=… | 段间最长间隔=…s | 绕过=… 字节 | 通道冲突丢弃=… 字节 | 幽灵调用=<名字>`（INFO，不含正文）。回复指纹（reply_hash）按还原、拼接后的全文算。静默 90 秒按上游网络字节计（见上文 `long-` 的期限与 `full-` 扣住期间一条）；救援换号见下文[“救援时换号”](#救援时换号第-7-步)（W12：包裹状态随续写状态交出，换号后按回执续接）。

##### 救援时换号（第 7 步）

`long-`、`full-` 请求已经得到可见正文之后，某一轮因账号的问题失败时换一个账号接着写，不从头重来（所有者第 22 条，方案 [anti-truncation.md](anti-truncation.md) 3.12；`internal/aistudio/resume.go`、`internal/app/resume_switch.go`）。`full-` 在扣住阶段：续写状态作为这次尝试的首个事件错误交回换号循环，在新账号上接着写，写完一次交出。`long-` 已经交出内容：转发不把这个错误交给客户端，生成服务另开一次“续写运行”在新账号上接着写，新账号写出的内容接着交给同一条回复，客户端只看到一条回复、一个结束与一份用量（流式各入口与非流式相同；流已开始，HTTP 状态不变）。

- 触发（判定表第 14a 行，账号失败只认这三种）：上游 429 且是额度类（与冷却同一套判断，输入超过上限按 429 返回的不算）、401 登录失效（Cookie 认证的 RPC 返回 HTTP 401 或协议错误码 16），或发送救援轮前发现账号处于由 429 写入的额度类冷却（冷却类别为每日限额或分钟限额/限流）。需要验证账号（verify-account）、单模型 403 阶梯冷却、连续 403 自动暂停等由 403 写入的冷却与其他冷却（疑似登录失效等待复核、暂时故障）不换号；403、504、模型过载（码 14 或 503 high demand）、上游拦截（照判定表在同一账号上断点续写）、策略提示帧嫌疑、`MALFORMED_RESPONSE` 一律不换号，照判定表处理。唯一的例外是拦截换号（`ANTI_TRUNCATION_BLOCK_SWITCH=true`，默认关，方案 3.14.6）：内容类拦截（`safety`、`recitation`、`blocklist`、`prohibited_content`、`spii`）的救援阶梯要发第 4 级（略过这一段，也是最高级，即 `ANTI_TRUNCATION_BLOCK_RETRIES=3`），护栏与 64 轮检查都放行，请求允许换号、2 次换号与每请求 1 次拦截换号都没用完、这个账号出过字、不是结构化输出时，第 4 级改在新账号上发；`ResumableError.Cause` 为 `*aistudio.BlockedSwitchError{Reason}`（不是账号失败，错误链上没有上游错误）。被护栏拦下、`ANTI_TRUNCATION_BLOCK_RETRIES` 为 1、2、非内容类拦截原因、救援轮的请求被 promptFeedback 拦截（第 17 行）时都不因拦截换号。只在一轮输出中途失败或救援轮发送失败时换号：完成帧 `stop` 之后流尾报错仍按正常完成，以 `other` 等完成帧结束之后流尾才报错的照原来按“救不回”结束。
- 不能换号的请求（遇到上面三种照“流尾 4xx”一行按“救不回”结束，账号照常冷却或复核）：指定账号、带已上传文件（文件在原账号的 Drive 上）、Interaction 带图绑定、租约借自补充池的跨号池账号、只能经 Build 处理的请求（Playground 已返回输入超过账号上限，带续写状态的尝试只用 Playground，换到的账号注定又是输入超限）。官网续写在之前的轮次已交出函数调用或媒体输出之后同样不换号（换号接着写要改用模拟续写，放不进已交出的调用），与不允许换号时相同按“救不回”结束（`recovery` 例 `partial:extend,4xx;official_break`，不记 `switch`）。降级判定请求照常换号（续写接到新账号上判定）。
- 次数：每请求最多换 2 次号（拦截换号最多 1 次，与 429/401 共用这 2 次），与每请求的救援轮数（`ANTI_TRUNCATION_MAX_ROUNDS`，默认 5 轮；写出 1KB 以上新正文的救援轮退还名额，合计最多 16 轮）、每请求 8 个不同账号、换号循环原有的额度换号上限与登录失效换号上限同时生效，先到先停（`long-` 的续写运行接着之前各次的计数算）；换号后发出的续写轮占救援轮数（发送延长轮时就因账号失败结束、换号后原样重发这一轮的，这次换号同样占一轮救援，结果因此是 `recovered`；救援轮数已用完时不换号，按“救不回”结束、不记 `switch`）。`full-` 只数原账号出过字之后的换号：换到的账号第 0 轮一个字都没有就又失败时由换号循环按自己的规则再换，不占这 2 次；`long-` 的一次续写运行只试一个新账号（429 可能是出口限流，换到同一出口上的账号多半还是 429），新账号第 0 轮一个字都没有就又失败也计一次换号，次数没用完时再开一次续写运行。同因护栏、各类每请求 1 次的计数、已用救援轮数与用量从续写状态接着算，换号后不归零；“同一位置反复断”的护栏不管换号（429、401 与断在哪里无关）。
- 交出续写状态：续写循环先写一行 `自动续写 | 第 N 轮因账号失败准备换号接着写 | 方式=… | 本轮结束原因=… | 原因=<额度用完（429）/登录失效（401）/账号额度冷却（由 429 写入）> | 已输出=… 字节 | 累计输出=… | 总上限=… | 错误=…`（WARN，只写日志，不处理账号状态；拦截换号写 `自动续写 | 第 N 轮被上游拦截，准备换号接着写 | 方式=… | 本轮结束原因=… | 原因=上游拦截（<拦截原因>） | 已输出=… 字节 | 累计输出=… | 总上限=…`，不写错误，之前另写一行 `抗截断 | 上游拦截后换写法续写 | 第 N 轮 | 写法=略过这一段，换号 | …`，被扣住的残句先丢掉），关闭这一轮的响应体，交出续写状态（已写正文与片段、之前各轮的来源与 `full-` 扣住的内容、合并用量、计数与同因护栏、换号次数、计划方式、包裹状态、停止序列匹配器暂存的正文）；这一轮及以前的用量与结束事件都不发出。`full-` 作为这次尝试的首个事件错误交给换号循环；`long-` 作为流内错误交给转发。
- 账号状态只处理一次：`full-` 由换号循环处理，`long-` 由转发按流内错误的规则处理（不升档）。拦截换号不处理旧账号：它按“正常响应”记成功侧，不冷却、不复核、不记 4xx 证据、不计连续失败（因此不退避）、不计出口的其他失败、不记坏号记忆，运行日志不写“账号切换”、请求日志不写“换号重试”；`long-` 的转发不按流内错误处理它。以下说的是 429、401 与额度冷却：4xx 证据一行（末尾 `| 自动续写第 N 轮`）、401 照常经账户池复核标记、额度 429 写一次冷却；原账号已经出过字，裸限流不升档（与已输出后的流内错误相同），端口限流计数与坏号记忆各记一次，不计入出口的其他失败；不在原账号的另一通道再试，原账号留在排除名单里、不在它上面重建后重放。换到的账号一个字都没写出就以不换号的错误按“救不回”结束（403、504、换号次数用完后的 429/401 等，交出的是之前账号写的内容）时，这个账号按首个事件错误的规则处理一次（裸限流可以升档，403 计入连续 403 并写单模型 403 的阶梯冷却，401 照常复核），不记它的成功侧；`full-` 扣住时救援轮 401 复核写下的需要登录记录不会被随后放出的内容清掉。
- 期限：`full-` 换号等待期间从此刻起重新给一个完整的首事件前期限（之前扣住、等待的时间都不算）。`long-` 的续写运行在首事件之后：旧账号的转发返回时不取消请求，换号等待（选号、排队、等号池准入）不算空闲；新账号这一轮开始发送起（准备 WAA proof、等响应头都算在内，与 `long-` 后续轮次同一口径），本请求早已有正文，按上游静默 90 秒（不查静默时按首事件后空闲期限）只结束这一轮（第 0 轮照常登记结束函数），再过一个阈值仍没有首个事件时结束这次续写运行、交出已写内容；`FIRST_EVENT_TIMEOUT` 照常，与普通尝试同一口径，从新账号这一轮向上游发送时起计（换号等待与准备 WAA proof 不计入），到时同样交出已写内容；新账号交出首个事件之后由转发的空闲与静默计时接管。总时长与绝对总时长照常（`long-` 每轮重算）。
- 新账号：带续写状态的尝试一律限定 Playground（本期 Build 不读续写状态：选不到 Playground 时不去掉条件、不落到 Build），`long-` 的续写运行与拦截换号之后的下一次选号（`full-` 也一样）另外只用已启动的 Worker（不现场冷启动、不替换空闲 Worker），`long-` 的续写运行还要重新过一次模型过载刹车、不再结算流式响应头的等待；选到后写一行 `救援换号 | 第 N 轮 | 原账号=… | 原因=… | 已输出=… 字节 | 新账号=…`（WARN，账号按管理页的显示名；拦截换号的原因值为 `上游拦截（<拦截原因>）`）。拦截换号之后新账号上的第 0 轮就是第 4 级（补用户轮，提示见方案 3.8.6），再被拦、写不到 1KB 时阶梯用完、按同因重复停，不第二次换号。生成服务按续写状态接着写：第 0 轮直接是续写轮（由续写循环像第二轮起那样预占、等号池准入后发送，新租约取得时的预占不重复，只在 `long-` 的延长轮标记；模拟续写，已写正文作为 model 轮、补续写提示，开头照接缝规则处理，思考降到最低；只交出了思考时不带 model 轮）；`full-` 之前各轮扣住的内容先放进这次的扣住缓冲（扣住即暂停首事件计时，已有正文时按上游静默阈值判断），`long-` 之前的内容早已交出、不重发；不触发交出前的重新生成；官网续写计划一律改成模拟续写（换号后没有续写凭证，新账号有没有能力码 91 都一样，`recovery` 带 `official_break`；交出时还是官网续写的——延长轮在发送阶段就因账号失败结束——在新账号接着写时写一行 `自动续写 | 官网续写第 N 轮中途断开，之后改用模拟续写 | 已写=… token`，已有输出之后换号的在交出前写）；停止序列在合并后的流上匹配（接缝前暂存、还没放行的正文随续写状态交出、接着匹配，跨接缝同样命中、按 `stop_sequence` 结束；换不成时照已写内容交出）；允许换号按这次尝试的请求重新判断（换到借自补充池的跨号池账号后不再换号）；包裹与结束标记照原请求的注入（与之前各轮逐字节相同），包裹的请求按回执续接（被切断的指令），续接历史里的思考签名一律改为不带、编码时补跳过值；模型目录与请求上下文按新账号取。最后一次生成交出的用量已包含之前各次（如实合并、只算一次：`long-` 交出续写状态时不发用量，转发也不累计）。`long-` 续写运行的转发接着之前的累计：工具调用数、回复指纹、可见正文字节数、首个分块时间（生成速度从第一个分块起算）与上游网络字节，首事件时间不改；`ABNORMAL_FINISH_ERROR` 不再生效（回复早已有内容）。
- 换不成：带着续写状态而没有换成（没有可换的账号、号池里只剩 Build 能接、换号次数用完、额度换号上限或登录失效换号上限用完、到每请求 8 个账号、模型过载刹车拒绝、`long-` 的续写运行或拦截换号时没有其他已启动的 Worker、`long-` 新账号一直没有首个事件等）时，不改用其他模型（`MODEL_FALLBACKS` 不生效），写一行 `救援换号 | 未换成：<原因>，交出已写内容`（WARN）与未救回的结果行：失败方式 `partial` 时交出之前各轮扣住的已写内容（`long-` 早已交出，只补停止序列暂存的正文）、合并用量与 `max_tokens` 结束（`provider_finish_reason=interrupted`，HTTP 200）；`error` 时按 `*AntiTruncationFailedError` 结束（502，固定英文文案，行尾写“按配置返回错误”；`long-` 只在客户端要求非流式时适用）。刹车拒绝的那一行写 `模型过载刹车中，救援换号不发往上游，交出已写内容`；以额度不足、候选全部冷却、额度试探暂停或排队超限结束选号的那一行结尾写 `救援换号换不成，按失败方式结束`（不写“立即返回 429/503”，请求不按这个错误返回）。`partial` 交出时照常写回复指纹（`reply_hash`）与交出观测，降级判定拒绝了交出的内容时请求按失败登记。
- 账本：`account` 列与访问日志的目标账号为最后一个账号（换不成时为最后一个出过字的账号），用量全记在它名下，之前的账号在 `attempts` 里；请求日志的生成速度从第一个账号扣住（`long-` 为收到）第一个上游事件起算；`recovery` 触发码 `switch`（例：`recovered:interrupted,switch`、`partial:interrupted,switch`、换号 2 次后又是 429 为 `partial:switch,switch,4xx`）；拦截换号另记标志 `block_switch`（换不成也留着），第 4 级在新账号真正接着写时才记 `block_skip`（例：`recovered:prohibited_content,prohibited_content,prohibited_content,switch;block_rewrite,block_switch,block_skip`，换不成为 `partial:…,switch;block_rewrite,block_switch`）。

## 6. 函数、Google 工具、Drive 与媒体

### 函数与 Google 工具

根 field 7 是 repeated Tool：

| 工具 | Tool 数组形状 |
| --- | --- |
| Function declarations | `[null, [[name, description?, schema?], ...]]` |
| Code Execution | `[[]]` |
| Google Search | `[null,null,null,[null,[searchTypes]]]`，searchTypes 索引 0 为 `[]` |
| Image Search | 同一 Search tool，searchTypes 索引 1 为 `[]` |
| URL Context | 8 槽数组，索引 7 为 `[]` |
| Google Maps | 11 槽数组，索引 10 为 `[]` |

Search tool 的 index `3` 是 `[timeRange?,searchTypes]`。timeRange 为 `[start?,end?]`，每个时间值编码为 `["<UNIX_SECONDS>"]`；searchTypes 的索引 `0/1` 分别启用 web 与 image search。

公开工具名称归一化后再生成上述 Tool 数组：

| AI Studio 工具 | OpenAI Chat / Responses | Anthropic | Gemini |
| --- | --- | --- | --- |
| function declarations | `function` | 空 type 或 `custom` | `functionDeclarations` |
| Google Search | `web_search`、`web_search_preview` | `web_search*` | `googleSearch`、`googleSearchRetrieval` |
| Image Search | `image_search` | `image_search` | `imageSearch` |
| URL Context | `url_context` | `web_fetch*`、`url_context*` | `urlContext` |
| Code Execution | `code_interpreter` | `code_execution*` | `codeExecution` |
| Google Maps | `google_maps` | `google_maps*` | `googleMaps` |

另有两种写法与上表照同一规则映射，之后按同样的规则校验（文本等模型目录缺能力时 400，图片模型按目录去掉，见下文）：

- **Gemini 的 snake_case 工具键**：官方 REST 两种写法都接受，SillyTavern 的 Google 源、one-api 的 Gemini 渠道就发 `function_declarations` 与 `google_search`。`function_declarations`、`google_search`、`google_search_retrieval`、`url_context`、`code_execution`、`google_maps`、`image_search` 与对应的 camelCase 键相同，写法细节见 [Gemini GenerateContent](#gemini-generatecontent) 的 tool group 字段。原先这些键被悄悄丢掉（只算“客户端声明过工具”，见 [auto-tools.md](auto-tools.md) 3.1）：联网不生效，文本模型上的函数调用也失效。
- **new-api 的伪函数名**：OpenAI Chat 里名为 `googleSearch`、`codeExecution`、`urlContext`（区分大小写）而且没有声明参数的函数，分别按 Google Search、Code Execution、URL Context 映射。这是 new-api 的约定：它的 Gemini 渠道把这三个名字的函数认作内置工具，经它的 OpenAI 渠道转发到本服务时仍是普通函数。“没有声明参数”指 `parameters` 省略、为 `null`，或为只含这些键的对象：`type` 为 `"object"`、`properties` 为空对象或 `null`、`required` 为空数组或 `null`，以及 `additionalProperties`、`$schema`、`title`、`description`。带了参数的同名函数是客户端自己的函数，照常声明。原先这三个名字一律当作函数声明发送。`tool_choice` 指定这三个名字之一（客户端没有声明同名的真函数）时与 Anthropic 指定 server tool 相同：仍为必须调用，本次只开启它对应的内置工具，真函数与其余内置工具不发（`web_search_options` 只在指定的是 `googleSearch` 时生效），请求与只带这个内置工具、`tool_choice` 为 `required` 时相同。原先这样写在文本模型上是强制调用名为 `googleSearch` 等的函数；这三个名字已不是函数，不这样改写就会按引用了未声明的函数在选号前返回 400。

Anthropic 接受的具体 server tool type 为：

| AI Studio 工具 | Anthropic type |
| --- | --- |
| Google Search | `web_search_*`（任何日期版本，如 `web_search_20250305`） |
| Image Search | `image_search` |
| URL Context | `web_fetch_*`（任何日期版本，如 `web_fetch_20250910`）、`url_context` |
| Code Execution | `code_execution_*`（任何日期版本，如 `code_execution_20250522`、`code_execution_20250825`） |
| Google Maps | `google_maps` |
| 无（忽略） | `tool_search_tool_*`、type 含 `toolset` 的定义 |

根 field 7 按请求声明逐项编码，函数声明和各类 Google 工具按上表对应的 Tool entry 编码。模型的工具范围取自实时能力码。根 field 14 为 ToolConfig；请求同时携带函数声明与 Google 工具时，其 field 3 `include_server_side_tool_invocations` 为 `true`，由上游在同一轮内执行 Google 工具并返回函数调用。

图片模型（能力码 21、没有视频码 20，不是 Interaction 模型；NB3 与旧图片模型都算）带了模型目录没列出的工具时不按目录报错，而是在发送前按这次选中账户的目录行逐项去掉（生成服务在校验工具之前做，Playground 与 Build 两个通道相同）。new-api、Cherry Studio 等客户端与中转给每个请求自动附带的函数（`save_memory` 等）、联网搜索、代码执行，原先让这类请求在本地返回通用的 400 `Request contains an invalid argument.`、不发上游：

| 请求里的工具 | 去掉的条件 |
| --- | --- |
| 函数声明 | 目录没有码 10，整组去掉 |
| Google Search 的网页搜索（网页、图片两项都没写时按网页） | 没有码 12 |
| Google Search 的图片搜索 | 没有码 54 |
| `code_execution`、`google_search`、`url_context`、`image_search`、`google_maps` | 对应的码 9、12、13、54、58 没有列出，逐个去掉 |

- 去掉了函数、或去掉后什么都不剩时，tool_choice 按 auto 处理：`required`、`validated`、指定函数与 `parallel_tool_calls` 都不再生效，不转嫁给剩下的搜索。函数保留（目录有码 10）、只去掉部分 Google 工具时 tool_choice 不动。tool_choice 为 `none` 时本来不发工具，不处理。
- 目录列出的工具照常发送，例如 `-online` 追加的联网搜索（合并目录有码 12、这个账户的目录行没有时同样去掉并记一行，不再按账户返回 400）。
- 例外：NB3 的放大（`upscale`）与分层 SVG（`svg_layering`）任务真的发送时（Playground 通道、这次选中账户的目录行属于 NB3 范围，与 field 27 发送任务的条件相同），整组工具不发、不看目录：官方说明这两种任务不带工具，目录列出的函数、联网搜索（含 `-online` 追加的）、代码执行等也不发。tool_choice 按“去掉后什么都不剩”的情形处理（见本列表第一条），请求日志只记任务的一行，不再记按目录去掉的一行。Build 通道与不在 NB3 范围的账户不发任务，工具照这张表处理。
- 系统指令里为去掉的工具追加的要求（必须调用、单次调用，见“工具选择”）与核对契约一并撤回，再按剩下的工具重新整理：保留的搜索照旧带搜索偏好。
- 请求照常出图，请求日志记一行 WARN（原文见 [logging.md](logging.md)）。访问日志的工具统计、请求形态标志与排查记录的参数快照照旧按客户端原样记。换号时下一个账户按自己的目录行重新判断；额度用完改用其他模型（`MODEL_FALLBACKS`）时，目标拿到的仍是客户端原来的工具。
- 目录行没有函数声明能力（码 10）时，对话历史里的函数调用、函数结果与代码执行改为文本发送，写法与 Omni 相同（见 [Omni Interaction](#omni-interaction)）：`Tool call <名称>: <参数 JSON>`、`Tool result <名称>: <结果 JSON>`（结果没有名称时按调用 ID 取调用的名称）、`Executable code (<语言>):` 与 `Code execution result (<结果>):`；tool 消息改为用户消息并与相邻的用户消息合并，函数调用上的思考签名随之不发。同一段对话先用文本模型调用过 `save_memory` 等函数、再切到图片模型时历史里就有这些内容，原先原样发给没有函数能力的图片模型。与请求带不带工具、tool_choice 是否为 `none` 无关；请求日志另记一行（同时去掉了工具时写在去掉工具的一行之后），排查记录的参数快照照旧是客户端原来的历史。目录列出码 10 的图片模型照旧原样发送。
- 与目录无关的写法冲突照旧返回 400：Google Maps 与 Code Execution、URL Context 同时使用，或不认识的 Google 工具名。前者在去掉工具之前按客户端原来的工具判断，不随这次选中账户的目录行、通道与是否发送图片任务变：目录两边都列、只列出其中一边或都没列时都是同一个 400（tool_choice 为 `none` 时不发工具，不算冲突）。本地返回 400 的请求不发上游，请求日志不写上面说的说明。
- Gemini 的 snake_case 工具键与 new-api 的伪函数名（见上文）映射成对应的工具后同样按这张表处理。例如 SillyTavern 的 `[{function_declarations:[…]},{google_search:{}}]`，在目录有码 12、没有码 10 时去掉函数，照常发送搜索。
- 文本、Omni、视频、语音模型不在范围，目录缺能力时照旧返回 400 参数错误。countTokens 不去掉工具（见 [CountTokens](#counttokens)）。

编码器将全部函数声明合并为一个 Tool entry；Google Search 与 Image Search 合并为一个 search entry 并分别占用 `searchTypes` 索引 `0/1`；Code Execution、URL Context 与 Maps 各占一个 entry。Google Maps 与 Code Execution/URL Context 构成互斥工具组，每个请求选择其中一组。

函数名最长 63 字节（ASCII 名字即 63 个字符；与上游 Mag1cFall/AIStudio2API c57d06e 相同；声明里有更长的名字时上游拒绝整个请求，Codex 的 namespace、MCP 与 apps 工具拼成的 `命名空间.函数名`、Claude Code 的 `mcp__<server>__<tool>` 常超过）。更长的名称在 Playground `GenerateContent` 与 `CountTokens` 的函数声明、历史函数调用与函数结果中统一编码为原名的前 50 个字节、`_` 与原名 SHA-256 前 6 字节的十六进制，共 63 字节（截取处落在多字节字符中间时退到这个字符之前，截短名始终是合法 UTF-8：切开的字符在请求体里会变成 U+FFFD，上游按它调用时就换不回原名；ASCII 名字与上游逐字节相同）；Build 通道（Gemini API 的函数名同样有长度上限）的 `functionDeclarations`、`functionCallingConfig.allowedFunctionNames`、历史 `functionCall` 与 `functionResponse` 用同一个名字；必须调用、指定函数时写进系统指令与最后一条用户消息的工具要求（见“工具选择”）也写这个名字，与声明一致（工具要求在选通道之前写成，两个通道用同一个名字才对得上）。上游返回的函数调用在交给生成链路之前换回声明的原名（普通请求与 `long-` 续写的各轮都换），本地调用 ID、工具约束核对、停止序列匹配、公开协议与思考签名登记看到的都是原名；上游万一按原名调用，对不上截短名，原样交出。不超过 63 字节的名称原样发送（请求逐字节不变）；有名称被截短时，每次尝试在请求日志写一行 INFO 截短名与原名的对照（见 [logging.md](logging.md)），上游结束说明、重新生成说明与排查记录里引用的截短名据此对应；Live 会话（BidiGenerateContent）的函数名参与它的 WAA binding，照旧按原名发送。函数名不参与 GenerateContent 的 WAA binding（只拼正文、内联数据与文件 ID），binding 不变。

Anthropic server tool 的 `name` 必须分别为 `web_search`、`image_search`、`web_fetch`、`code_execution`、`url_context` 或 `google_maps`。这些定义接受 `type` 与对应 `name`，各 type 的文档化选项见 Anthropic Messages 一节，其余选项与 custom tool 一样忽略；`description` 或 `input_schema` 返回 `400 invalid_request_error`。被忽略的 `tool_search_tool_*` 与 toolset 定义不做这些检查。

函数 JSON Struct 使用 protobuf `Struct/Value` 数组：map 为 `[[[key,value],...]]`；Value oneof 索引 `0..5` 分别表示 null、number、string、bool、Struct、ListValue。对象键排序后编码。

例如以下函数参数：

```json
{
  "city": "Taipei",
  "days": 2,
  "metric": true,
  "note": null,
  "units": ["C", "F"]
}
```

编码后的 Struct 为：

```json
[
  [
    ["city", [null, null, "Taipei"]],
    ["days", [null, 2]],
    ["metric", [null, null, null, true]],
    ["note", [0]],
    [
      "units",
      [
        null,
        null,
        null,
        null,
        null,
        [[[null, null, "C"], [null, null, "F"]]]
      ]
    ]
  ]
]
```

完整 function call Part 的关键槽位为：

```json
[
  null,
  null,
  null,
  null,
  null,
  null,
  null,
  null,
  null,
  null,
  ["multiply", [[["a", [null, 21]], ["b", [null, 2]]]], "call_01"],
  null,
  null,
  null,
  "!THOUGHT_SIGNATURE"
]
```

其中 Part 索引 `10` 保存 function call，索引 `14` 保存 thought signature。

函数参数和结构化输出 Schema 使用以下 protobuf fields：

| JSON Schema | Field | JSON Schema | Field |
| --- | ---: | --- | ---: |
| `type` | 1 | `format` | 2 |
| `description` | 3 | `nullable` | 4 |
| `enum` | 5 | `items` | 6 |
| `properties` | 7 | `required` | 8 |
| `minProperties` | 9 | `maxProperties` | 10 |
| `minimum` | 11 | `maximum` | 12 |
| `minLength` | 13 | `maxLength` | 14 |
| `pattern` | 15 | `example` | 16 |
| `oneOf` | 17 | `anyOf` | 18 |
| `allOf` | 19 | `not` | 20 |
| `maxItems` | 21 | `minItems` | 22 |
| `propertyOrdering` | 23 | | |

Schema 归一化规则：

| 输入结构 | 编码结果 |
| --- | --- |
| `$schema`、`default`、`additionalProperties`、`exclusiveMinimum`、`propertyNames`、`prefixItems` | 从 wire schema 中省略 |
| `exclusiveMaximum`、`uniqueItems`、`multipleOf`、`examples`、`deprecated`、`readOnly`、`writeOnly`（任何取值，含 `false`） | 从 wire schema 中省略，其余部分照常编码；完整 Schema 仍附在函数说明（结构化输出附在根节点说明），与原先一样。原先这些字段让整个 Schema 降级为层级与类型。只看编码器实际走到的位置（`items`、`properties`、`anyOf`/`oneOf`/`allOf` 的非 null 分支、`not`），`additionalProperties` 等位置里的照旧不附（`exclusiveMinimum` 原先就接受，同样不附）。原先整个降级的 Schema（含这七个字段或内联过 `$ref`，原先发出去的没有 `not`）现在精确编码时，`not` 的子 Schema 省略了约束（`exclusiveMaximum`、`uniqueItems`、`multipleOf`，原先就省略的 `exclusiveMinimum`、`additionalProperties`、`propertyNames`、`prefixItems`，删去不发的值为 `false` 的属性与 `not:true`、`not:{}`，以及没能改写为 `minLength` 的空串排除）就按下面 `enum` 只有空串时的规则删除这个 `not`（或 `not` 内 `anyOf` 的这个分支；`oneOf` 要求恰好一个分支成立，只去掉分支会让同时满足两个分支、原先被接受的值反被排除，所以删除整个 `not`），不把 `not:{"type":"integer","multipleOf":2}` 发成“不能是整数”、把 `not:{"properties":{"a":false}}` 发成“不能是 object”；原先就精确编码的 Schema 不变 |
| 指向根 `$defs` / `definitions` 的本地 `$ref`（`#/$defs/名称`、`#/definitions/名称`，支持 `~1`、`~0` 转义；pydantic、zod 等的默认输出） | 先内联再编码（照原项目 v0.2.13 起的做法）：`$ref` 旁只有注解（`$schema`、`$id`、`$comment`、`title`、`description`、`default`、`example`、`examples`、`deprecated`、`readOnly`、`writeOnly`）时展开，注解覆盖定义的同名字段；`$ref` 旁有其他字段（`properties`、`type`、`required`、`nullable` 等）或定义为 `true`/`false` 时不展开，按下面的降级处理。循环引用只展开第一层，里层的 `$ref` 保留（降级）。展开 500 次、展开的定义累计 1 MiB、展开后 64 层三者任一超过时整个不内联（与原先相同）。外部引用、深层指针、`#` 与根以下的 `$defs` 不处理。完整 Schema（含 `$defs`）仍附在函数说明（结构化输出附在根节点说明），与原先一样。结构化输出不补齐 `required`：内联后某个定义的 `required` 列出它没有定义的属性时不内联（发出去会被上游以 `property is not defined` 拒绝）；省略了上一行七个字段时同样检查（原先的降级形状没有 `not`、`prefixItems`，那里的 `required` 发不出去），有未定义的属性就按原先的方式编码。函数参数在内联前补齐 `required`，补齐不处理位于 64 层的节点，内联后（根 `$ref` 展开后上移到 63 层，或被引用后仍在 64 层）仍有未定义的属性时同样不内联；省略了七个字段、64 层的节点（如 63 层节点的 `not`）里有未定义的属性时按原先的方式编码 |
| 顶层 schema 为空或 `null` | 按没有参数的 object 编码；`response_format` 等结构化输出的 `schema: null` 按未设置处理，只保留 JSON 模式 |
| 值为显式 `null` 的字段（`const` 除外） | 按缺省处理 |
| `minItems`、`maxItems`、`minProperties`、`maxProperties`、`minLength`、`maxLength` 的字符串写法（`"5"`，`@google/genai` 等 SDK 把 int64 序列化为字符串）或零小数写法（`5.0`） | 按整数 `5` 编码；带小数、负数、非数字或超过 2^53 的写法照旧按其他 Schema 字段降级 |
| `minimum`、`maximum` 的字符串写法（`"1"`、`" 2.5 "`，同上） | 去掉引号与首尾空白后按数字编码，与数字写法相同（与上游 Mag1cFall/AIStudio2API c77dd89 相同；原先解析失败，降级编码仍带着这个字符串，函数声明编码失败、整个请求失败）；不是数字的字符串与 `NaN`、`Inf` 照旧报错 |
| `type: "TYPE_UNSPECIFIED"`（Gemini 枚举零值，不区分大小写），包括 `anyOf` / `oneOf` / `allOf` 的直接分支 | 按没有声明 `type` 处理，由下面的缺少 `type` 规则推断，推断时不借用这个值 |
| `required` 列出而 `properties` 没有定义的属性（MCP 与 agent 客户端常见） | 函数参数补上不限类型的定义 `{}`，上游不再以 `property is not defined` 拒绝；递归处理 `properties`、`$defs`、`definitions`、`items`、`additionalProperties`、`not`、`anyOf`、`oneOf`、`allOf`、`prefixItems`；`properties` 不是 object 时不补 |
| `items: true` / `items: false` | `true` 不限制元素；`false` 编码为 `maxItems=0`，元素类型按缺省补齐 |
| `properties` 中的 `true` / `null` / `false` | `true` 与 `null` 按开放节点处理；`false` 删除该属性并同步移出 `required` |
| `not` 为 `null`、`false`、`true`、空对象 | 删除；`true` 本应禁止所有值，按宽松处理 |
| `not: {"type":"null"}` | `nullable=false` |
| `not` 为字符串或数组 | 转为 `not: {"enum": [...]}` |
| `enum` 含空串 `""` | 官网拒收（整单 400 `Request contains an invalid argument.`）：线格式去掉空串，去完为空时不写 `enum`；函数说明或结构化输出根说明附上完整 Schema（`const: ""` 同样） |
| `not` 排除空串（`not: ""`、`not: {"enum":[""...]}`、`not: {"const":""}`、数组写法含 `""`） | 纯枚举排除（`not` 里除 `enum` 或字符串 `const` 外只有 `type:"string"` 与说明字段）且节点类型为 string 时写 `minLength: 1`（已有不小于 1 的不动），其余排除值照旧写进 `not.enum`；联合类型、其他节点类型与带其他约束（如 `pattern`）的 `not` 只去掉空串，不收紧其余取值；没有剩下的排除值时删除 `not` |
| `not` 里用组合写出的空串排除（`not: {"anyOf":[{"const":""}]}`、`not` 内的对象属性或数组元素为 `const: ""` 等） | 去掉空串后子 Schema 只剩类型、取反就成了“一律禁止”：编码时跟踪 `not` 的奇偶层，`not` 之内 `anyOf`、`oneOf` 被放宽的分支删除（并集变小，取反后只会少排除），分支全删或 `items`、`properties`、`allOf` 被放宽时删除整个 `not`，宁可放宽，不发出无法满足的约束 |
| `type: [T, "null"]` | 根类型 `T` 与 `nullable=true` |
| `anyOf` / `oneOf` 的 null 分支 | 移除 null 分支并设置 `nullable=true` |
| 多个非 null `type` | 首项作为根类型，完整类型集合写入 `anyOf` |
| 组合 Schema 缺少根 `type` | 首个带类型的分支作为根类型，该分支的 `items` 同时写入根节点 |
| 其他节点缺少 `type` | 含 `properties` 为 object，含 `items` 或 `prefixItems` 为 array，其余为 string |
| array 缺少 `items` | `prefixItems` 中带类型的项组成 `anyOf`；没有时为 string |
| 其他 Schema 字段 | 降级编码：只编码层级与类型，完整 Schema 附在说明里（函数参数附在函数说明，结构化输出附在根节点说明；见下文） |

函数参数 Schema 含 Playground 无法编码的写法（内联后仍保留的 `$ref`、数值或 null 常量、非字符串 `enum` 等）时不再让请求失败：只编码层级与类型（常量与非字符串枚举写进字段说明；已内联的定义同样只保留层级与类型），并在函数说明末尾附上 `Arguments must follow this JSON Schema: <完整 Schema>`（压缩后超过 16 KB 时不附）。`strict` 函数、`enum` 含空串、内联过 `$ref` 或省略了上表七个字段的函数同样附上完整 Schema。超过 1 MiB 或 64 层嵌套的 Schema 仍返回 400。内联与七个字段的处理不会让结果变差：新的编码出任何错误（例如内联或接受七个字段后编码走到了原先降级时走不到的超过 64 层的节点）时，按原先的方式编码，线格式、说明与错误都与原先逐字节相同；原先能接受的函数声明，函数说明与附加字数都不变，只有参数线格式变得更完整。Build 通道发送 `parametersJsonSchema`，不经过降级，字符串整数原样发送，只补齐 `required` 中未定义的属性；Gemini 入口 `parameters` 的 OpenAPI 写法（new-api 把 OpenAI 的 parameters 转成 Gemini 请求时就是这种：类型名大写如 `OBJECT`、`STRING`，`nullable`，字符串枚举的 `format: enum`）先转成 JSON Schema：类型名改小写、`TYPE_UNSPECIFIED` 去掉，`nullable:true` 改为类型数组加 `"null"`（没有 `type` 但有 `anyOf` 时补一个 `{"type":"null"}` 分支；带 `enum` 时给 `enum` 补上 `null`，否则 null 不满足 enum、字段实际不可为 null），`format: enum` 去掉、其余 `format` 保留，子 Schema 逐层同样处理；本来就是 JSON Schema 时原样发送。Playground 通道不经过这一步（Schema 编码本来就接受这些写法）。

`required` 补齐在 Playground 编码、Build `parametersJsonSchema` 与 `strict` 参数核对三处一致（核对用补齐后的 Schema，`additionalProperties:false` 时这些必填属性才可能满足，缺少必填属性的调用仍判为不符合）。大小与嵌套检查在前：超过 1 MiB 的 Schema 原样交给原有处理（Playground 返回 400，Build 原样发送）；已处于嵌套上限的节点不补，补齐不会让原本合规的 Schema 超过嵌套上限。不需要补齐时原样发送原始字节；补齐后重新编码，数值保留原写法，键顺序与空白可能变化。

结构化输出（`response_format` / `text.format` / `responseSchema` / Anthropic `output_config.format`）在 Playground 上按同样规则编码与降级（整数与 `TYPE_UNSPECIFIED` 规则同样适用，不做 `required` 补齐，`$ref` 内联与七个字段同上），完整 Schema 以 `The response must follow this JSON Schema: ...` 附在根节点说明，何时附上与原先相同；根节点本身是 `$ref` 时根说明现在取被引用定义的说明（原先降级后没有），附上时多一个连接的换行。Build 通道原样发送 `responseJsonSchema`。NB3 范围的图片模型例外：两个通道都不发输出格式与 Schema，见 [Gemini GenerateContent](#gemini-generatecontent) 一节“NB3 不支持结构化输出”。

AI Studio 网页协议使用自动函数调用：auto 请求只携带根 field 7 的函数声明，由模型决定是否调用；none 省略 tools。Playground 没有工具选择字段，必须调用、指定函数与单次调用以系统指令写明要求，再由生成链路核对上游实际返回的调用（必须调用时第一次发送就写 `You must call the function <name> in this response with arguments that match its schema. Do not reply with plain text.`，多个工具与只要求内置工具时的写法见下文；原先第一次发送的 `Use one of these tools in this response: …. Use the tool before answering.` gemini-4 等走 Playground 时常不照做。单次调用写 `Call at most one function in this response.`）；Build 通道写入原生 `toolConfig.functionCallingConfig`（必须调用为 `ANY`，指定函数写入 `allowedFunctionNames`，`validated` 或任一函数 `strict` 时为 `VALIDATED`；`full-` 的工具包裹另写 `ANY` + `["final"]`，客户端的工具选择不变，见“工具包裹（full-）”）。客户端工具选择映射如下：

| 公开协议 | 自动 / 不调用 | 必须调用 | 指定函数 | 单次调用 |
| --- | --- | --- | --- | --- |
| OpenAI Chat / Responses | 默认、`auto`、`none` | `required` | `{"type":"function","function":{"name"}}`；Responses 为 `{"type":"function","name","namespace"?}`（`namespace` 为空或 `functions` 时指定原名，其余为 `命名空间.函数名`） | `parallel_tool_calls:false` |
| Anthropic | 默认、`auto`、`none` | `any` | `{"type":"tool","name"}` | `disable_parallel_tool_use:true` |
| Gemini | 默认、`AUTO`、`NONE` | `ANY` | `allowedFunctionNames` | — |

Gemini `VALIDATED` 对所有函数按 Schema 核对参数。核对规则：指定函数时只发送被选中的函数；上游调用了未选择的函数、`strict` 函数的参数不符合 Schema（JSON Schema 2020-12 校验，`pattern` 按 ECMAScript 正则、单次匹配最多 1 秒）、要求调用却没有任何工具调用（声明了 Google 搜索等内置工具且上游使用了它们时视为满足；命中停止序列时同样按结束核对）时为违约。要求单次调用而上游返回多个调用时只保留第一个。客户端 Schema 本身无法编译（如引用了未提供的外部定义）时不阻止请求，只是不核对该函数的参数。

Playground 通道在生成服务的解码循环里核对（`aistudio/tool_guard.go`）：

- 扣住：要求必须调用（必须调用或指定函数）时，正文、思考、思考签名、引用与搜索来源等事件先扣住，出现第一个通过核对的调用（或要求的内置工具已使用）时按原顺序先交出扣住的事件、再交出调用，之后照常转发。只有 `strict` 或单次调用、没有要求必须调用的契约不扣住。流式请求扣住期间协议层照常写数据型心跳；首事件超时（`FIRST_EVENT_TIMEOUT`）在扣住第一个事件时暂停（上游已有响应），同一尝试内的重发照常重新起算。扣住第一个事件时生成服务经 `FirstEventClock.PauseFirstEvent` 通知 app 层（不论是否开启首事件超时），请求上下文仍在首事件前（换号与首事件判定不变），但退出首事件前的固定期限（`generateContext.holdUpstream`）：`Deadline()` 改为总时长上限，上游连续 `REQUEST_TIMEOUT` 既没有网络字节也没有新的发送（同一尝试内的重新生成从开始发送重新计）时按“扣住期间空闲”到期（504，`request.error` 为 `本服务扣住期间空闲期限 <DURATION> 到期（…）`），到总时长上限时按“扣住期间总时长上限”到期；`long-` 续写在扣住期间开始的各轮照常重新计算总时长上限，第二轮起登记的这一轮结束函数同样生效（只结束这一轮，按续写失败体面结束，随后按违约 502）。扣住的尝试以错误结束、换号再试时退出扣住（`endHold`），首事件前期限恢复并顺延扣住的累计时长（不超过总时长上限）
- 同账号重新生成：违约而还没有向下游交出任何事件时，在同一租约上重新发送，与“客户端还没收到内容时重新生成”共用每请求 2 次的次数、`ReserveRegeneration` 的准入（账号冷却、每分钟名额、出口令牌）与剩余期限、首事件超时的判断（剩余期限按本次整段耗时的 1.2 倍；扣住过事件的这次，首事件超时按到扣住第一个事件的耗时的 1.2 倍，首事件计时那时已暂停，扣住流中断后按批次 B 重新生成时同样如此）；有随机后缀时换一个，并把工具要求写得更明确。工具要求分两级：第 1 级为 `You must call the function <name> in this response with arguments that match its schema. Do not reply with plain text.`（多个工具时为 `You must call one of these tools in this response: …. The arguments must match the tool's schema. Do not reply with plain text.`；没有要求必须调用时为 `If you call a function in this response, call only these functions: …, with arguments that match the function's schema exactly.`），第 2 级再加一句（`Reply with the function call only.` 等），必须调用时另在最后一条用户文字消息末尾附上同样的要求（最后一条是工具结果时不附）。必须调用时第一次发送就是第 1 级，两次重新生成都是第 2 级；没有要求必须调用（auto 模式只有 `strict` 或指定函数）时第一次发送不写要求，第一次重新生成为第 1 级，第二次为第 2 级。只要求内置工具（没有声明函数，如只有 `google_search` 的必须调用）时要求为 `You must use the tool google_search in this response before answering. Do not answer from memory.`（多个时为 `You must use one of these tools in this response before answering: …. Do not answer from memory.`），第二级再加 `Base the answer on the tool results.`，不称为函数、不要求只回复调用（模型照做会输出同名的函数调用，被判为调用了未选择的函数）。没有随机后缀的请求同样重新生成；要求已是第 2 级（必须调用时的第二次重新生成）而没有随机后缀可换（客户端指定了 seed、温度为 0、最后一轮是工具结果或 `REPEAT_PROMPT_NONCE` 关闭）时，这次发送会与上一次逐字节相同，上游对完全相同的输入返回完全相同的回复，与批次 B 遇到确定性结束原因时一样不再重新生成，写一行说明后按违约 502 结束（不占次数与准入，对外说明里的次数为实际生成的次数）；WAA binding 的组成规则不变，内容变化照常参与。扣住的事件属于被放弃的那次，不交出；用量只记最后一次
- 不重新生成：已经交出过事件（auto 模式的 `strict` 违约发生在正文之后）、`long-` 续写已决定发第二轮（第一轮还没调用就结束时不报告这一轮结束，与函数调用格式错误相同；不带前缀的官网分段不算，写了几段仍没有调用时照常重新生成）、按普通请求处理的请求被客户端给出的最大输出截断（见下一条，不算违约）、要求必须调用而上游以内容拦截类原因结束（`safety`、`recitation`、`blocklist`、`prohibited_content`、`spii`、`image_safety`、`image_prohibited_content`、`image_recitation`：加强工具要求对它基本没有作用，不占次数；`max_tokens` 等其他结束原因照常重新生成；`long-` 请求在抗截断范围内另按安全边界把续写名单以外的结束原因，即 `language`、`provider_<N>`、解码器保留的未知名称与读不出的结束原因，也当作这一类，见[自动续写与抗截断](#自动续写与抗截断long--前缀)的“函数与 Google 内置工具”）、次数用完、不准入或时间不够时按违约结束：事件流以错误结束，HTTP 状态 502（首个事件之前发生时按非流式返回），消息写明违约种类与共生成的次数：`The model did not call the required function <name> (tried n times). Please retry.`（多个工具时为 `The model did not call any of the required tools (…)`）、`The model called a function that was not selected (…). Please retry.`（未选择的函数名来自上游输出，不写进消息）、`The model's arguments for <name> did not match the strict schema (…). Please retry.`（客户端声明的函数名含 quota、balance、credit、billing、permission、denied、insufficient、forbidden、api_key 等会让中转自动禁用渠道的单词时不写名字，改为 `… the required function (…)`、`… any of the required tools (…)`、`The model's function arguments did not match the strict schema (…)`；日志照常写原名）；内容拦截时为 `The model stopped (<reason>) without calling the required function <name>.`（多个工具时为 `… without calling any of the required tools (…).`，不写 Please retry）；只生成一次时不写次数。违约与账号、出口无关：生成服务按收到首事件记账号与出口的成功侧，不冷却、不换号，不计入出口的其他失败
- 被客户端给出的最大输出截断：按普通请求处理的请求（不带前缀的，建不出续写计划的 `long-`、`full-`，以及抗截断关闭的 `long-` 经 Build 发送的）要求必须调用，却以 `max_tokens` 结束、没有调用，而发送的上限就是客户端给出的值（没有被 `MIN_OUTPUT_TOKENS` 提高，也没有截到单轮上限；按官网分段时为写到了总上限，且总上限没有封顶）时不算违约、不重新生成：扣住的事件按原顺序交出，按 `max_tokens` 结束（HTTP 200），与官网相同，请求日志写一行 `要求调用工具 <工具>，回复写到客户端给出的最大输出 <N> 仍没有调用，按 max_tokens 结束，不重新生成`（INFO）。Build 通道同样不报违约；照常续写的 `long-`、`full-` 请求（总上限不是客户端的值）与 Interaction 通道不变。没有工具约束的请求以 `max_tokens` 结束时（包括只有思考、正文为空）本来就不重新生成。

Build 通道（`functionCallingConfig` 原生执行）与 Interaction 通道照旧在事件流上核对，不扣住、不重新生成。不带工具约束的请求逐字节、逐事件不变；第一次就满足约束时事件序列不变。

函数调用响应 Part 为 `[name, Struct, callId?]`；上游没有给出 callId 时，代理补一个 `call_local_` 开头的本地 ID 返回给客户端，客户端带回结果时按它关联，发回上游时去掉；下一轮 function result 使用同一形状并原样带回 thought signature。tool result 显式提供函数名时保留该值；缺少名称时，先按 call ID 关联当前轮尚未返回结果的调用，未匹配且仅剩一个调用时使用其名称。每个结果对应一个调用，关联上的调用从待返回列表移除，调用与结果之间的助手文本不影响关联，新一轮普通对话开始后重新建立关联；存在歧义或缺少调用记录时返回参数错误。Build 通道按同样规则关联（同一轮两个调用时，第一个结果按 ID 关联后，第二个不带 ID 的结果关联剩下的调用；两个不带名称的结果对应同一个调用时同样返回参数错误）。函数参数和结果使用 JSON object，标量或数组结果封装为 `{"result":<VALUE>}`。

### Drive 上传与文件 Part

```text
GenerateAccessToken ["users/me"]
  -> response ["<BEARER_TOKEN>"]
  -> POST Drive multipart/related
       part 1: {"mimeType":"<MIME>","name":"<NAME>"}
       part 2: raw bytes
  -> {"id":"<FILE_ID>"}
  -> GenerateContent Part field 6 ["<FILE_ID>"]
```

Drive token、上传和下载使用文件所属账户的固定出口。文件 ID 与账户绑定写入 `runtime-state.json`；生成请求可以组合不同账户的文件，其他账户的文件会临时复制到本次生成账户，并在请求结束后回收副本。回收临时副本（复制的文件与内联附件上传的文件）时 `DriveDelete` 返回 404（文件已被外部删除或回收）按已删除处理、照常解绑，解绑时映射已经不在同样算成功（按上游 Mag1cFall/AIStudio2API a9a4aa5 移植）；原先 404 时既不解绑、`runtime-state.json` 留下已不存在文件的绑定，又把 404 并进这次尝试的错误。生成请求是否换号只按这次尝试本身的错误（文件复制、附件上传与生成）判断，回收副本的错误照旧并进返回与日志的错误，但不参与换号判断：原先并进去之后再判断，生成以不可换号的错误失败、清理时 Drive 返回 404、429 或 5xx 时会换到另一个账户再失败一次（额度冷却与单模型 403 早已只看这次尝试本身的错误）。

生成请求的内联附件优先上传到本次生成账户，正文使用 Drive file Part。上传时 Drive 文件名为 `inline-media-<N>`（整个请求的内联附件按对话顺序累计编号，编号规则与改为内联发送时用户轮 Blob 的显示名相同；Responses `truncation: auto` 截断对话后显示名按截断后的对话重新编号，可能与这里的文件名不同，见 [Content、Part 与 system](#contentpart-与-system)）。`GenerateAccessToken` 返回 `401` 或协议 Code 16 表示账户没有授权 Google Drive，包括 `OAuth error: unauthorized_client` 与 `Request is missing required authentication credential`（导入的账户多半没有走过官网的 Drive 同意，这些账户用 Cookie 认证的其他 RPC 与生成都正常）：正文保留原始 inline data Part，请求在这个账户上继续生成（Interaction 模型能内联的图片——PNG、JPEG、WebP、HEIC、HEIF、BMP、TIFF——按官网内联发送、不经这里；视频等需要 Drive 的附件改为换有 Drive 授权的账户，见 [Omni Interaction](#omni-interaction)），不写冷却、不换号、不改账户状态，也不计入登录失效与换号的次数；管理日志写 `Drive 未授权，附件改为内联`（同账户 10 分钟最多一行，见 [logging.md](logging.md)）。账户没有 Drive 授权时附件内联发送，服务不为此另设大小上限（仍只有公开接口的请求体上限），过大的文件可能被上游以 400 拒绝；较大或要重复使用的附件可先经 `/v1/files` 上传、再按文件 ID 引用。服务按账户记住“Drive 不可用”，有效期 24 小时（原先 6 小时，没有 Drive 授权的账户每 6 小时就要被请求重新试一遍；账户获得 Drive 授权只发生在重新登录或人工操作之后，两者都会让记录失效或清除），记录带着发出那次 `GenerateAccessToken` 之前的认证代际：重新登录、续签或更新认证文件推进认证代际后失效，管理验证通过时清除，任何路径换 token 成功也清除并改记“Drive 可用”（24 小时，同样带认证代际，供 Interaction 模型带视频等需要 Drive 的附件的请求选号）；记录有效期间这个账户的内联附件不再调用 `GenerateAccessToken`。两种记录写在 `runtime/model-catalogs/drive-accounts.json`（账户 ID、状态、记下时间与认证文件登录签名 Cookie 的指纹；有变化最多每 30 秒写一次，同一状态的续期最多每小时写一次，停止服务时立即写出），装配运行时按记下时间恢复，账户已删除、认证文件已换成另一个登录或已过期的记录不恢复；读到较旧快照的一方不删除比快照新的记录（读快照之后重新登录、另一个请求按新代际记下的），旧登录的结果也不覆盖新代际的记录。签名 Cookie 缺失、登录页跳转等登录失效照旧按登录失效处理；内联发送后账户若其实已登出，随后的 `GenerateContent` 返回 401，由生成的认证流程处理。Drive 上传（`DriveUpload`，可续传上传为 `DriveUploadInit`、`DriveUploadChunk`）返回 403、正文的 `reason` 为 `"storageQuotaExceeded"`（账户的 Drive 存储空间已满）时，这次的附件全部保留原始 inline data Part 随生成请求内联发送（同一批里已上传成功的副本不引用，留在临时文件里随本次尝试结束删除），不写冷却、不换号、不计入认证失败与 403 自动暂停，管理日志写 `Drive 空间已满，附件改为内联`；只认这一种原因，Drive 的其他 403（`rateLimitExceeded` 等）或空间已满与其他失败同时出现时保持失败语义（按上游 Mag1cFall/AIStudio2API efda79b、e6f067a 移植；与上游 e6f067a 不同，已上传的那几份也不引用，整批按内联发送）。服务另记“空间已满”（有效期与“Drive 不可用”相同的 24 小时，同样带认证代际、写进 `drive-accounts.json`，状态写 `f`）：记录有效期间这个账户的内联附件直接内联、不换 token、不上传，Interaction 模型需要 Drive 的附件与“Drive 不可用”一样不选它（选到时换号），`/v1/files` 上传把它排到候选最后；换到 Drive token 不清除这条记录（空间满与授权无关），任何路径的 Drive 上传成功、重新登录、管理验证通过时清除。其他需要 Drive 的路径（`/v1/files` 上传、文件下载与删除、跨账户复制文件引用、转写的临时上传）遇到 `GenerateAccessToken` 的 401 只让这次尝试失败、按原有逻辑换号（换号只在本请求内排除失败的账户），不写全局冷却，同样记住“Drive 不可用”；不固定账户的文件上传先试没有这条记录的账户，有记录的账户排在最后仍会尝试。原先除 `unauthorized_client` 外的 401 让附件尝试失败、对账户写 2 分钟模型无关的全局冷却后换号，冷却原因以 `附件授权失败` 开头；没有 Drive 授权的账户一多，带图请求把大部分驻留 Worker 挡住，纯文字请求也用不上。其他令牌错误保持失败语义。Drive 上传、下载、删除的 Bearer 401 同样不改账户状态。上传使用公开适配器输出的 MIME 和字节内容；内联 GIF 在适配层提取首帧并编码为 `image/png`。图片、音频、视频、PDF 等附件的支持范围由所选模型决定。普通文本和 YouTube 外部媒体保持各自的 Part 编码。

OpenAI 文件入口接收 `multipart/form-data` 的 `file` 与 `purpose`，单文件上限为 512 MiB。未知长度的请求使用 Drive resumable upload 和 8 MiB 分块；上传完成后 `POST /v1/files` 返回持久文件对象，`GET /v1/files/{id}` 从资源绑定读取文件名、大小、purpose 与创建时间。客户端取消会终止上传并释放账户租约。

### Gemini 3.5 Transcribe

`gemini-3.5-transcribe` 使用 Drive file Part 与 GenerateContent generation config field 32。转录配置子字段如下：

| protobuf field | 内容 |
| ---: | --- |
| 5 | word timestamps，启用值为 `1` |
| 6 | speaker labels，启用值为 `1` |
| 7 | repeated custom vocabulary |
| 8 | repeated language codes |
| 9 | smart transcription，启用值为 `2` |

转录元数据位于响应 Part field 23，子字段 1 为文本、2 为 speaker label、3 为 repeated timestamp span。每个 span 的 field 2 与 field 3 分别是开始和结束时间，时间消息使用 seconds 与 nanos。

`POST /v1/audio/transcriptions` 接受最大 512 MiB 的音频、MP4 或 WebM 文件，公开格式为 `json`、`text`、`verbose_json` 与 `diarized_json`。每次账户尝试创建一个临时 Drive file；生成结束后在同一账户删除该文件。删除时 `DriveDelete` 返回 404 表示文件已经不在，按已删除处理，不算转录失败，也不写回收失败（照原项目 v0.3.18；原先生成成功时整次转录也以清理失败返回错误，不换号，认证有效与模型可用都不记）。其他删除失败照旧：生成成功时以清理失败返回错误，生成失败时写一条 WARN `转录临时文件回收失败`。文件上传后绑定资源失败、回滚删除时，404 同样不写 `Drive 文件回收失败`。`smart_transcription` 与显式 word timestamps 或 speaker labels 的组合返回 `400 invalid_request`。

### Nano、TTS 与 Lyria

三类媒体复用 `GenerateContent`：

| 路由 | generation config | 响应 |
| --- | --- | --- |
| Nano image | modalities `[2]`，image config `[aspectRatio?, imageSize?, background?, task?]`（背景与任务只对 NB3 范围） | Part field 3 `[mime, base64]` |
| TTS | modalities `[3]`，speech config | Part field 3 音频 chunk |
| Lyria | modalities `[3]` | Part field 3 音频 chunk |

单声音 speech config 为 `[[[voiceName]]]`。多说话人 speech config 为 `[null,null,[null,[[speaker,[[voiceName]]],...],mode?]]`，mode `1` 为 `VERBATIM`、`2` 为 `CONVERSATIONAL`。文本 Part field 41 为 SpeechMetadata `[speaker?, style?]`；能力码 85 的 TTS 模型要求多说话人请求的每个文本 Part 带 speaker，且台词不写 `## Transcript:`。非流式结果只把相邻、MIME 相同且前后都不带签名的 `audio/l16` 音频 Part 按到达顺序拼接，其他音频格式与带签名的分片保持独立；`/v1/audio/speech` 按到达顺序拼接同一 MIME 的全部音频片段。图片宽高比、图片分辨率与 TTS voice 必须来自当前模型能力选项。

### Veo

`GenerateVideo` 使用 8 槽数组，WAA proof 位于 field 8：

```json
[
  "models/<MODEL_ID>",
  "<PROMPT>",
  [1, "<ASPECT_RATIO>", ["<SECONDS>"], "<RESOLUTION>"],
  ["<IMAGE_MIME>", "<BASE64>"] | null,
  ["<DRIVE_FILE_ID>"] | null,
  null,
  null,
  "<WAA_PROOF>"
]
```

起始帧的图像来源 oneof 为 inline image 或 Drive file。创建响应 field 1 是 operation ID。轮询请求为 `["<OPERATION_ID>"]`；轮询响应 field 1 是 done，产物 Drive file ID 位于 `$[1][0][0][0]`。operation 与结果 file 均绑定创建账户，再通过 Drive bearer 下载媒体。count、宽高比、秒数和分辨率按实时模型 field 71 校验。

### Omni Interaction

2026-11 起 Google 逐个账户给 `gemini-4-argon`、`gemini-4-neon` 等普通文本模型的目录加上 field 79 `[null,null,1,2]`（类型为模型、field 3 为 1）：按 field 3 算作后台任务，不经 CreateInteractionStream，照常经 GenerateContent 生成，也不算 Interaction 模型（不标 `interactions_api`，照常接模型名后缀、`long-` 续写、Build 通道与额度用完改用）。

图片模型（能力码 21、没有视频码 20）的目录行带 field 79、且这项配置原本会让它算作 Interaction 模型（类型 `1` 的 agent，或与 Omni 相同的 `[null,null,false,2]`）时，本服务不让它生效：不标 `interactions_api`、不经 CreateInteractionStream，照常按 GenerateContent 图片模型发送（工具按图片模型的规则处理、媒体照 GenerateContent 上传、可走 Build），请求日志写一行 `模型目录给这个图片模型标了 Interaction 配置（field 79），本服务按 GenerateContent 发送`。官网图片模型都经 GenerateContent 生成，按现有资料没有这种目录行；保护放在目录解析，免得 NB3 一类模型哪天带上这项配置后整个发不对。这种行少了 `interactions_api`，模型对象的 JSON 随之变化：目录里有这种行的账户，账户目录指纹与目录内容键都会变，升级后启动时算作指纹不一致、后台尽快重新同步一次目录（每个这样的账户一次 ListModels，见 [logging.md](logging.md#模型目录缓存与后台同步)），按现有资料不会发生。连带的行为变化：这类模型带函数声明的请求原先由服务替客户端去掉工具，现在按目录能力处理，目录没有函数声明能力（码 10）时去掉函数并记一行说明（见[函数与 Google 工具](#函数与-google-工具)），照常按 GenerateContent 发送。Omni（能力码 1、25、52、59，没有 21）与 `[null,null,1,2]` 的文本模型不受影响。

模型目录 field 79 类型为 `2` 且不是后台任务的模型（`gemini-omni-1.1-flash`、`gemini-omni-flash-preview`）不接受 `GenerateContent`，四套公开生成接口对这类模型改用 `CreateInteractionStream`，账户选择、Worker 与 WAA 与 GenerateContent 相同，WAA proof 位于 field 5，binding 为发送的全部文本以空格连接：

```json
[1, 1, null, <INTERACTION>, "<WAA_PROOF>", 1]
```

| interaction 索引 | 内容 |
| ---: | --- |
| 6 | system instruction |
| 17 | `["models/<MODEL_ID>", [null,null,null,null,null,<THINKING_LEVEL>,1,<MAX_OUTPUT_TOKENS>]]`，历史中没有模型输出时配置索引 24（GenerationConfig field 25）为 `[]`，设置视频任务时为 `[<TASK>]`（`1`–`5` 依次为 text_to_video、image_to_video、reference_to_video、edit、extend）；有模型输出时配置只到索引 7，不能设置视频任务 |
| 26 | `[[<STEP>...]]`，用户 step 为 `[[<CONTENT>...]]`，模型 step 为 `[null,[<CONTENT>...]]`，相邻同角色的消息合并为一条 step；content 按客户端给的顺序：文本为 `[[<TEXT>]]`（Content field 1），内联图片为 `[null,[<MIME>,"<BASE64>"]]`（Content field 2，枚举见下文的媒体 MIME 枚举表：`1` png、`2` jpeg、`3` webp、`4` heic、`5` heif、`8` bmp、`9` tiff，Base64 为原文件字节），Drive 附件为 `[null×8,["<DRIVE_FILE_ID>"]]`（Content field 9） |
| 53 | 输出格式（field 54）`[[[null,null,null,[null,null,null,<ASPECT>,[<SECONDS>],<RESOLUTION>]]]]`：宽高比 `1` 为 16:9、`2` 为 9:16，未设置（官网 Auto）时为 null；时长未设置时为 null；分辨率 `1`–`4` 为 360p、720p、1080p、4k，未设置时取所选账户目录 `video_output_resolutions` 的第一项（`368p` 按 `360p`；目录没有时为 `1`，即官网默认 360p）；任务为 `edit` 时没有输出格式，interaction 只到索引 26 |

thinking level 取值 MINIMAL=1、LOW=2、MEDIUM=3、HIGH=4，由 `reasoning_effort` 或思考预算按模型支持的等级换算，默认使用目录默认等级。Interaction 没有 Extra High：`xhigh` 与目录默认等级 `5` 都按 HIGH（目录等级列表没有 High 时取最接近的），原先目录默认等级为 `5` 时以“未识别的 thinking level 5”失败。模型目录没有思考等级（能力码 52，如 `gemini-omni-1.2-flash`，官网页面没有 Thinking level）时与官网一样不发送：GenerationConfig 索引 5 为 `null`（与上游 Mag1cFall/AIStudio2API 4c44cb9 相同），`reasoning_effort`、思考预算与模型名的思考等级后缀都不起作用，请求日志各记一行说明（后缀为 `模型名后缀指定的思考等级 <等级> 对 <模型> 不生效：…，已忽略后缀`，客户端参数为 `客户端的思考参数（reasoning_effort=<值>、思考预算=<N>）对 <模型> 不生效：…`）；带 52 的模型（如 `gemini-omni-1.1-flash`，目录为 `{1,25,52,59}`）请求体不变。Interaction 请求接受 user 与 assistant 的文本内容，以及 user 的图片与视频附件。

图片按官网内联发送（Content field 2），不需要 Drive。官网给 gemini-omni-1.1-flash 附一张图片、输入文字后 Run 的两份抓包：用户 step 的 parts 依次为图片与文本，图片 part 为 `[null,[1,"<PNG 的 Base64>"]]`（PNG）与 `[null,[2,"<JPEG 的 Base64>"]]`（JPEG 照片，原文件字节，JFIF、EXIF 与 XMP 段原样保留，没有转码、没有去掉元数据），没有 Drive 文件引用；GenerationConfig、field 54 与纯文本请求相同（JPEG 那份设了 10 秒时长，field 54 为 `[[[null,null,null,[null,null,null,null,[10],1]]]]`）。本服务按同样的结构编码，两份抓包里的图片与文本经本服务编码（含 Gemini `inlineData` 与 OpenAI `image_url` data URI 两个入口）后与抓包逐字节一致（第 5 项 WAA proof 换成 null 比较）。图片格式以文件头为准（MIME 不分大小写，`image/jpg`、`image/pjpeg` 等别名与 `image/jpeg` 相同，标错 MIME 的图片按实际格式发送），枚举取官网前端的媒体 MIME 枚举表（输入 step 与输出 content delta 是同一种 Content 结构，两份抓包的 PNG `1`、JPEG `2` 与表一致）：PNG `1`（PNG 签名）、JPEG `2`（SOI 标记）、WebP `3`（`RIFF…WEBP`）、HEIC `4`、HEIF `5`（HEIF 容器的 ftyp 品牌：主品牌或兼容品牌有 `heic`、`heix`、`hevc` 等 HEVC 品牌的为 HEIC，通用品牌 `mif1`、`msf1` 的为 HEIF，声明为 `image/heic` 或 `image/heif` 时按声明区分；AVIF 品牌与 `isom`、`mp42` 等视频品牌不算）、BMP `8`（`BM` 加有效的 DIB 头长度）、TIFF `9`（`II*\0` 或 `MM\0*`），原字节发送（WebP、HEIC、HEIF、BMP、TIFF 没有官网抓包，按同一张表编码）。MIME 为空或 `application/octet-stream`（以及 `binary/octet-stream` 等）而文件头是这些格式的附件按图片内联，明确声明为 `video/*`、`audio/*`、`application/pdf` 等其他类型的不按文件头改判。GIF 取首帧转成 PNG 后按枚举 `1` 发送（枚举 `7` 的 GIF 不用于输入）：客户端经各协议内联的 GIF 在解析请求时已转成 PNG（与其他模型相同，画布超过 4096×4096 的不解码），原 GIF 留在不序列化的 `Blob.SourceGIF`（只用于本次请求：Responses 与 Interactions 存续接状态时去掉，续接历史里的这张 PNG 按普通 PNG 内联，不计入下面的转换额度）；从本服务链接恢复的 GIF 在选号前转换（解码前用 DecodeConfig 检查画布不超过 4096×4096，同时最多 2 个转换）；两种转出的 PNG 按出现顺序合计不超过 64MB（与单次请求从媒体目录恢复的上限相同），超出的不转换、协议层已转好的换回原 GIF；枚举表里没有的格式（AVIF、SVG、ICO 等）、数据与声明的格式不符的图片、超过画布或体积上限、解码失败的 GIF 与视频一样先上传 Drive（assistant 消息里的先按下文“模型历史里上游不接受的内联媒体”整理：AVIF、ICO 等不在上游类型表里、文件头又认不出的图片已去掉，从本服务链接恢复的换回链接文本；声明为 PNG、JPEG、WebP、HEIC、HEIF 而数据不符的图片与文件头为 GIF 的照旧）。用户附件、移到 user step 的模型历史图片与从本服务链接恢复的图片同样内联；图片数据是否参与 binding 见下文“带图请求的 binding 与 403”（`OMNI_IMAGE_BINDING`，默认参与）。视频（官网发送视频时同样先上传 Drive，用户 step 为 `[[null×8,["<DRIVE_FILE_ID>"]],[["<TEXT>"]]]`；本服务照官网，不用 field 5 内联视频）与音频、PDF 等其他文件先上传到所选账户的 Drive，再以 file ID 引用，文件 ID 不参与 binding。

相邻同角色的消息合并为一条 step（与上游 Mag1cFall/AIStudio2API 的 `encodeInteractionSteps` 相同；官网每轮只有一条用户 step 与一条模型 step）：连续两条用户消息、只有附件的模型消息整条省略后前后两条用户消息、连续的模型消息，part 按原顺序接在上一条 step 后面。binding 不随 step 合并：与合并前、与上游相同，仍按消息逐条生成（每条编码出 part 的消息一条，以 assistant 消息结尾时移过去的说明文字另成一条），参与 WAA proof 的字符串与合并前逐字节相同（binding 按消息去掉 YouTube 链接文本、各补一个占位，只在同一条消息内去重；合并成一条后同一链接只剩一个占位，字符串就变了）。

带图请求的 binding 与 403：binding 交给 `bindingPrompt`，与 GenerateContent 同一个函数（各 part 以单个空格连接：文本为原文，inline data 为原字节的标准 Base64，file 为 file ID，其余为空串）。原先 Interaction 的 binding 只放文本与移过去的说明文字（图片数据与文件 ID 不参与），这条规则来自上游 Mag1cFall/AIStudio2API，但上游的 Interaction 从不内联图片（inline data 一律要求 Drive），内联图片时 binding 怎么算没有验证过。线上同一个 gemini-omni-1.1-flash 纯文字的多轮请求（25 步、67KB）正常，带一张 268KB PNG 的请求（`用户[文本 1、图片 1、文本 1]`）在 5 个账户上都返回 HTTP 403、协议错误码 7 `The caller does not have permission`，推断官网页面算 proof 时计入了图片（未证实）。`OMNI_IMAGE_BINDING=true`（默认，热更新）时请求体里内联发送的图片（Content field 2，含 GIF 转成的 PNG、移到 user step 的模型历史图片、从本服务链接恢复的图片）以 `{inlineData}` part 计入 binding，`bindingPrompt` 写出的是与请求体里同一段原字节的 `base64.StdEncoding`，位置与它在 step 里的位置一致（例如 `用户[文本 1、图片 1、文本 1]` 的 binding 为 `<文本> <图片 Base64> <文本>`，移过去的历史图片在说明文字之后、随后那条 user 消息的文本之前）；Drive 文件引用（file ID）不计入；`false` 时只含文本，与 a574e64 逐字节相同。请求体与开关无关，纯文字的 Interaction 请求两种取值相同，GenerateContent、Build 与其他 RPC 的 binding 不受影响。例如带一张图的请求：

```text
关闭（与 a574e64 相同）：你好 你好，需要什么 参考这张图 生成视频
开启（默认）：          你好 你好，需要什么 参考这张图 <PNG 的 Base64> 生成视频
```

带内联图片的 Interaction 请求被上游以 HTTP 403 / 协议错误码 7 拒绝时（只认错误体里解析出协议错误码 7 的：错误体解析不出状态的 403，例如 GFE 或出口被封时的 HTML 错误页，协议错误码为 0，与图片、校验值无关，照原规则单模型 403 冷却、登记并计入出口被拒判定；组织停用 `AI Studio app is disabled` 除外，照组织停用处理）与账户无关：不写单模型 403 冷却、不计入“同一账号短时间内对多个模型连续 403 自动暂停”、不登记为 403 无权限账户、不计入号池级 403 与出口被拒判定、不计入连续失败上限、不退避；不固定账户的请求最多试 2 个账户（第一次 403 后换一个账户再试一次，第二次仍 403 就结束），指定账户的请求试 1 个。每次在该请求的管理日志记一行 WARN `视频模型带图请求被官网拒绝（没有权限），可能是校验值与官网不一致；不冷却、不登记账户，第 <n>/<上限> 个账户，<换一个账户再试 | 不再换号，按 400 返回（可以去掉图片重试） | 没有其他可换的账户，不再换号，按 400 返回（可以去掉图片重试）> | OMNI_IMAGE_BINDING=<true/false> | 图片=<N> 张`，运行日志不写“账号切换”：还没到上限、但这次之后本来也不会再换号（号池里只有这个可试的账户、换号次数已用完、到每请求换号硬上限）时写 `没有其他可换的账户`，请求就此结束，不再回到等待 Worker 关闭的原账号重放；写 `换一个账户再试` 时被拒的账户的 Worker 正好失败或已被替换，同样不在它上面重建 Worker 后重放、也不回到它等 Worker 关闭后重放，下一次尝试照常换到其他账户；写了 `换一个账户再试` 却没有换到其他账户就以这个 403 结束时补写一行 `视频模型带图请求被官网拒绝（没有权限），没有换到其他账户，不再换号，按 400 返回（共试 <N> 个账户，可以去掉图片重试） | … | 原因=<选号失败原因>`，日志与对外的 `tried on <N> accounts` 一致。换号的选号失败（没有候选、带需要 Drive 的视频等时 Drive 选号用尽、主用模型排队超限、其余候选全部冷却、额度失败后没有其他可换的账户等）时同样以这个 403 结束、按下面的 400 返回，不换成号池繁忙（429）、额度不足（429）或需要 Drive 授权（400）等选号错误：被拒的账户不冷却，按 429 结束时中转重发多半又落到它上面再 403，客户端一直看不到去掉图片重试的说明；中间换到的账户没有向上游发出（账号没有 Drive 授权、发出前已进入冷却、Worker 已更新或初始化失败、准备 WAA proof 或读取浏览器 Cookie 等发出前的本地步骤失败、文件复制或附件上传失败）不算换到了其他账户：之后的选号失败、换号次数用完或到每请求换号硬上限（例如带视频时换到的都是状态未知、其实没有 Drive 授权的账户）同样以这个 403 结束、按 400 返回，补写的一行与 `tried on <N> accounts` 都不计这些账户；换到的账户真正把请求发到上游、以别的错误失败（5xx、额度 429、首事件超时等）时不再保留这个 403，之后照原规则按各自的错误返回。能回到等待 Worker 关闭的原账号重放、文件所属账号不可用时复制文件再试（复制后的选号再失败同样按 400 结束）、Worker 重建后的重放选号失败时换号，这几种仍照常再试；中间那次尝试本身不可重试的错误（附件过大等）、连续失败上限、请求超时或取消照原来的错误返回。这套处理与 `OMNI_IMAGE_BINDING` 的取值无关（开关只决定 binding 是否计入图片）。请求以这个 403 结束时（到上限、指定账户或没有其他可换的账户）对外返回 400 `FAILED_PRECONDITION`：`The Omni model <模型> rejected this request because it contains image input (tried on <N> accounts). Remove the images and send the request again; text-only requests are not affected.`（`aistudio.InteractionImageRejectedError`，内部错误保留最后一次上游错误，只写管理日志）。例外：上游原文是“订阅不含此模型”（`Your Google AI subscription does not include access to this model.`，试用档，`TRIAL_PLAN_MODE` 不是 `off`，见 `app/plan_limits.go`）时照这里的规则换号、不写试用档记录、不冷却、最多 2 个账户，但结局按上游 403 的现有口径返回 503 通用说明（不包装成 `InteractionImageRejectedError`，不返回 400）：每次的那行里“按 400 返回（可以去掉图片重试）”写成 `按上游 403 返回 503（订阅不含此模型）`，结束补写的一行写成 `…，没有换到其他账户，不再换号，按上游 403 返回 503（订阅不含此模型，共试 <N> 个账户） | …`；`off` 时照旧按 400。状态码选 400：部分版本或设置下，new-api 等中转可能按 401、403 或 `permission denied` 一类文案自动禁用整个渠道（是否自动禁用取决于中转的版本与“自动禁用”设置），5xx 会让中转立即换渠道重发同一个带图请求、再耗掉 2 个账户；400 是请求本身的问题，一般不会让中转禁用渠道，中转也不重发，客户端直接看到说明。纯文字的 Interaction 请求、其他模型的 403 照原规则（单模型 403 冷却、换号、登记、号池级 403）。视频（Drive 引用）如果也出现同样的 403，是否把文件 ID 计入 binding 需要另行确认，目前不计入。

模型 step 只带文本：assistant 消息里的附件（客户端回传的生成图片、本服务恢复的图片链接、`previous_interaction_id` 续接历史里模型生成的视频，按 user 附件的规则内联或先上传 Drive；上游不接受的类型在协议层已去掉，见“模型历史里上游不接受的内联媒体”，例如从本服务链接恢复、数据损坏的图片换回链接文本；从本服务链接恢复的 `.avi`（`video/x-msvideo`）、`.wmv`（`video/x-ms-wmv`）视频按上游表里的 AVI、WMV 算，照常上传 Drive）连同一句说明“以下是上文模型回复里的图片或视频：”移到紧随其后的 user 消息最前面（与前一条 user 消息合并时在这条消息的位置上），以 assistant 消息结尾时单独成一条 user 消息（前面是 user step 时按上一段合并）；只有附件的 assistant 消息整条省略，说明文字参与 binding。例如先用图片模型出图，再在同一对话里换成 Omni 让它“动起来”时，Omni 能看到这张图。需要 Drive 的附件仍是 inline data（账户没有 Drive 授权）时不发送：生成服务按 Drive 授权选号，选到的账户没有授权时换号（见下段），编码层只作兜底，返回英文参数错误 `contents[N]: video, audio and document input for this model must be uploaded to Google Drive first, which requires an account with Google Drive authorized`（不能内联的图片为 `contents[N]: this image/avif image cannot be sent inline to this model (only PNG, JPEG, WebP, HEIC, HEIF, BMP and TIFF images are, and GIF is converted to PNG) and must be uploaded to Google Drive first, …`）；user 与 assistant 消息里的外部地址（http(s) 图片、视频与 YouTube 链接）在选号前返回 400 `contents[N]: this model only accepts inline or uploaded image and video input; external URLs are not supported, send the media as base64 data (inline data or a data: URI) instead`（本服务没有带大小上限与地址安全限制的远程媒体下载，不替客户端下载），函数调用、函数结果与代码执行在选号前已改为文本（见下文），编码层遇到其余不支持的 part 时返回 `contents[N]: this model only accepts text, image and video parts; this part type is not supported`；这些说明原样返回客户端，不再换成通用的 `Request contains an invalid argument.`，不静默丢弃；原先 assistant 消息里带附件的请求一律返回 400。

带需要 Drive 的内联附件（视频、音频、文档等文件与不能内联的图片，含会移到用户 step 的模型历史媒体）的 Interaction 请求只交给能上传 Drive 的账户；只有能内联的图片（PNG、JPEG、WebP、HEIC、HEIF、BMP、TIFF 与转成 PNG 的 GIF）的请求与纯文本请求一样选号，不查 Drive 状态、不换 Drive token、不因账户没有 Drive 授权换号，号池里任何账户都能处理（原先图片也要上传 Drive，线上约 1000 个账户里 958 个没有 Drive 授权，带图的 Omni 请求多半返回 400）。上传时图片先从内容里拿出、上传后按原位置放回，只上传视频等需要 Drive 的附件。服务按账户记 Drive 状态：`GenerateAccessToken` 换到 token 记为可用，返回 401 / Code 16 记为不可用（各 24 小时，写盘与恢复见“Drive 上传与文件 Part”），经本服务的登录流程登录（管理页“登录”“添加账户”）、官网 Drive 授权完成并保存新认证文件后按新的认证代际直接记为可用，其余为未知；记录带认证代际，重新登录、续签或更新认证文件后失效。不固定账户的选号每次尝试按候选集（模型、方法、通道与号池）读一次各账户状态（结果缓存 1 秒，状态变化时立即失效）：有记着可用、本请求还没试过的账户时只在这些账户里选（限定列表，可用账户多于其余账户时改为排除记着不可用与状态未知的账户，列表不随号池增长），先不等待地取（热 Worker 空闲，或所在分区有空槽时现场冷启动），取不到时最多试一个状态未知、Worker 已就绪的账户（不冷启动、不替换 Worker），之后照常排队等记着可用的账户（排队、预热 Worker、Ultra 分区、主用模型排队预算、排空与按通道计档照旧，可以替换空闲 Worker、冷启动可用的备用账户），排队超过主用模型的排队预算时返回 429；这些账户现在用不了（刚被停用、需要登录、启动失败）时改在状态未知的账户里选，不占换号次数。没有记着可用的账户时只在状态未知的账户里选（限定列表或排除记着不可用的账户，取较短的一种）。候选里没有本请求还能试的账户时不选号：先回到没等到关闭就换走的原账户（Worker 失败、短等待内没关闭完；它可能是唯一有 Drive 的账户），等关闭结束后在它上面重放，与普通请求换号没有可用账户时相同；没有这样的账户时，候选只剩记着不可用的账户返回 400 `FAILED_PRECONDITION` `Video input for model <模型> (and audio, document or image input that cannot be sent inline) requires an account with Google Drive authorized, and no account in the pool has Google Drive authorization.`（请求里有不能内联的图片时后面附上那张图的说明，例如 `contents[0]: image/avif images cannot be sent inline to this model (only PNG, JPEG, WebP, HEIC, HEIF, BMP and TIFF images are, and GIF is converted to PNG); send the image as PNG, JPEG or WebP instead.`），有记着可用或状态未知的账户但本请求都试过时按号池繁忙返回 429（Retry-After 10 秒）。候选集为空（账户都需要登录、不可调度，或号池里没有支持该模型的账户）时不按 Drive 状态限定，交给普通选号返回原有的 503、404 或全部冷却错误，与纯文本请求相同。原先记着可用的账户一忙就按排除列表选到状态未知的账户，线上状态未知的账户绝大多数没有 Drive，连续试满 8 个后返回 503。取得租约后上传附件仍留下 inline data 时不调用生成：请求进度记 `账号没有 Drive 授权，Omni 的视频（及不能内联的图片）无法发送，换有 Drive 授权的账号`，排除这个账户换号，不冷却、不计入连续失败上限、不退避、不计入出口判定、不占换号次数，只受每请求换号硬上限（8 个账户）约束；换满时号池里有记着可用的账户则按号池繁忙返回 429，否则返回 503 `UNAVAILABLE` `… none of the 8 accounts tried for this request has Google Drive authorization. Please try again later.`（请求还带内联图片、之前已被 403 拒绝并写了换号时按带图被拒的 400 结束，见上文）；指定账户的请求（管理页测试）返回 400 `FAILED_PRECONDITION` `… the requested account has no Google Drive authorization.`。纯文本与只有能内联的图片的 Interaction 请求、其他模型不按 Drive 状态选号；其他模型的附件处理不变（全部内联附件照旧先试上传 Drive，没有授权时内联发送）。

请求里需要 Drive 的内联媒体全部是协议层从回传历史里本服务媒体链接恢复出来的（assistant 正文里的 `/media/` 链接、指向它的 `fileData` 与外部地址、较早用户消息里粘贴的链接；恢复的 part 带不序列化的标记与原链接文本，最后一条用户消息里恢复的不带，与客户端直接带的附件相同），客户端没有自己带需要 Drive 的附件、也没有指定视频任务时，号池里没有可用的 Drive 授权账户就把这些恢复媒体换回恢复前的链接文本（与恢复时拆开的前后文本合并、签名留在第一段；恢复出来的能内联的图片与转成 PNG 的 GIF 照样内联，不换回），按普通请求选号与发送，请求进度记 `<原因>，回传历史里恢复的 <N> 个媒体按链接文本发送（Omni 的视频及不能内联的图片需要 Drive 授权）`。按需要 Drive 的恢复媒体分两种：

- 有视频（上一轮生成的视频，编辑或延长要让模型看到原视频）：与客户端附件一样按上段选号（照常排队、冷启动与替换 Worker，排队超过主用模型的排队预算时返回 429），只在候选里没有本请求还能试的账户、记着可用的账户都在长时间冷却（排队等不到的冷却，例如每日额度）、换满每请求换号硬上限或指定账户没有 Drive 授权时换回链接文本。
- 只有不能内联的图片（如数据损坏的图片、超大 GIF，多半只是上文）：选号只用已启动的 Worker（记着可用的账户都没有热 Worker 时为其中一个发起后台扩容、不等它），在记着可用的账户上最多排队 10 秒（带排队预算的请求，即主用模型与 `OTHER_QUEUE_WAIT` 开启时的其他模型，另不超过排队预算剩余的一半），没有记着可用的账户时只试一个 Worker 已就绪的状态未知账户，取不到同样换回链接文本。

原先恢复出来的历史视频让这段对话之后的每一轮都只能交给有 Drive 的账户，号池缺这类账户时原本能成功的追问返回 400 或 503；之后改为恢复的媒体一律只等 10 秒、不冷启动，有 Drive 的账户在跑一两分钟的生成时多半等不到，“把它改成夜景”这类编辑多数在模型看不到原视频的情况下完成。指定了视频任务时恢复的媒体就是任务的输入（edit、extend 的视频，image_to_video 的图片），与客户端自己带的附件一样按上段处理，不换回链接文本（换回后任务缺少输入或按多轮返回 400）。

视频任务只能在第一轮使用：是否已有模型轮次按客户端回传的对话判断，assistant 消息里从本服务链接恢复出来、带链接文本的媒体按链接文本算（上一轮回复只有 `[video](…)`、恢复后只剩视频时同样是多轮），与换回链接文本后的判断一致；协议层据此忽略模型名后缀指定的任务、对请求字段里显式写的任务返回 400，生成层不会因为换回链接文本再按多轮返回 400。

`/api/status` 的 `drive`（`available`、`unavailable`、`unknown`）为启用账户的三种状态计数。音频附件由上游以 code 3 `Audio input modality is not enabled for this model` 拒绝，映射为 HTTP 400；函数与 Google 工具不发送：CreateInteractionStream 请求体不带工具，Omni 的模型目录也没有 `function_declarations`，生成服务在选号前去掉请求里的工具，并在该请求的管理日志记一行 `CreateInteractionStream 不带工具，已忽略 <N> 个函数声明与 <M> 个 Google 工具（Omni 模型不调用工具）`（原先函数声明在发送前按模型目录校验，对外返回通用的 400 `Request contains an invalid argument.`，new-api 等中转自动附带记忆函数的多轮请求因此失败）。对话历史里的函数调用、函数结果与代码执行（同一段对话先用其他模型调用过函数、再切到 Omni 时就有；CreateInteractionStream 的 step 只接受文本、图片与视频）同样在选号前改为文本：`Tool call <名称>: <参数 JSON>`、`Tool result <名称>: <结果 JSON>`（结果没有名称时按调用 ID 取调用的名称）、`Executable code (<语言>):` 与 `Code execution result (<结果>):`，与协议层改写孤立工具结果的写法一致，tool 消息改为用户消息并与相邻的用户消息合并，管理日志记一行 `Omni 模型不调用工具：对话历史里的 <N> 个函数调用、函数结果与代码执行已改为文本发送（CreateInteractionStream 只接受文本、图片与视频）`（原先选到账号后编码报 `this part type is not supported`，按 400 结束）；temperature、topP、topK 与 seed 不发送。stop sequences 不发送也不在本地匹配：没有 CreateInteractionStream 停止序列字段的现场证据，不猜字段号（官网 Run settings 有 Add stop sequence，上游 Mag1cFall/AIStudio2API 同样不发送，改为与 GenerateContent 一样在本地匹配正文；本服务 GenerateContent 的 stop sequences 也只在本地匹配，但 Omni 的回复主要是视频，在本地按正文截断会连带切掉视频，所以不匹配）。协议层对能输出视频的 Omni 模型清空并在该请求的管理日志记一行 `未确认 CreateInteractionStream 的停止序列字段，已忽略 <N> 个停止序列`；协议层没有处理到的请求（启动期间别名目录取不到、目录没有列出视频选项的 Interaction 模型）在发送前补记同一行（原先整次请求返回参数错误）。

视频设置（官网 Run settings 的 Aspect ratio、Video duration、Resolution、Frame rate 与 Advanced 的 Video task）的公开写法见 [Omni 视频设置与模型名后缀](#omni-视频设置与模型名后缀)。协议层按合并目录整理并留下请求日志说明，发送前再按所选账户的目录整理一次（合并目录的时长范围已取各账户的交集，一般不会再改；别名目录缓存还没刷新或协议层没有整理到时可能不同），这一次留下的新说明（协议层没有记过的）以该账户为来源写进同一请求的管理日志；视频任务是否可用以合并目录为准，所选账户目录没有列出时照发，由上游判断（不按单个账户返回 400，免得另一个账户能完成的请求直接失败）；编码时宽高比与分辨率取最接近的上游枚举，在上游能编码的取值上与上游 Mag1cFall/AIStudio2API 的 `interactionVideoFormat` 一致；有两处不同：所选账户目录的默认分辨率为空或为 `368p` 时本服务发 `1`（官网默认 360p），上游不带；另外本服务多接受 `auto`、`ASPECT_RATIO_UNSPECIFIED`、`16x9`、`VIDEO_RESOLUTION_` 与 `VIDEO_TASK_` 前缀、`unspecified` 等写法，上游会报错。帧率只校验不发送（官网只有 24fps 且不可选）。

响应为 `[[<EVENT>...], <STATUS>?]`。事件索引 10 的 content delta 中 field 1 为正文、field 2 至 5 为图片、音频、文档与视频 `[<MIME 枚举>,"<BASE64>"]`、field 6 为思考摘要、field 7 为思考签名（忽略）、field 10 为引用 `[[[<START>,<END>,…,["<URL>",…]]…]…]`（每项为正文中引用标记的起止字符位置与来源网址，取第一个网址），分别映射为 text、对应 MIME 的媒体、reasoning 与 citation 事件（媒体与引用按上游 Mag1cFall/AIStudio2API 的解码移植，带图片输入后模型可能返回图片）；不是 Base64 的数据（标准与 URL 安全两种字母表、带或不带填充都接受）或媒体字段不足时按协议证据错误返回，MIME 枚举为 `null` 或不在表里时取该类的缺省 MIME（不是整数等其他写法同样不中止，见[解码容错规则](#解码容错规则)），字段不足或缺少网址的引用只跳过该条目，没见过的 content 字段跳过并写一行容错日志（正文与媒体照常），没有 content 的 delta 与空文本 delta 跳过；索引 19 的最终 interaction 按下面的 [Interaction 终态](#interaction-终态) 定结束原因或错误；正常结束时产生 usage（输入、输出、思考、总 token 位于 usage 索引 0、4、8、9；带小数或数字字符串按整数换算，总数缺位时按三项之和）与结束事件，usage 读不出时生成服务按已交出的正文与思考做本地估算，结束事件照常发出。事件列表后的 google.rpc 状态（为 `null`、`[]` 或状态码为 `null` 时按 0）按 code 映射 HTTP 状态，额度 code 8 为 429；首个正文事件之前的错误进入换号与冷却，之后的错误以流内 error 结束。

媒体 MIME 枚举与官网前端相同（按上游 45e33b4 移植），枚举为 `null` 或不在表中时取该类的默认 MIME，不按文件头另行判断；原先只认图片 `1`、`2` 与视频 `1`，视频返回 `[null,…]`、表外枚举或 field 3、4 时整次按协议证据错误返回 502（此时视频已经生成、额度已扣）。输入编码用同一张表（见上文的图片输入）：

| 字段 | 枚举 | 默认 |
| --- | --- | --- |
| 图片 field 2 | 1 png、2 jpeg、3 webp、4 heic、5 heif、7 gif、8 bmp、9 tiff | `image/jpeg` |
| 音频 field 3 | 1 wav、2 mp3、3 aiff、4 aac、5 ogg、6 flac、7 mpeg、8 m4a、9 l16、10 s16le、11 opus、12 alaw、13 mulaw | `audio/wav` |
| 文档 field 4 | 1 pdf | `application/pdf` |
| 视频 field 5 | 1 mp4、2 mpeg、3 mpg、4 mov、5 avi、6 x-flv、7 webm、8 wmv、9 3gpp | `video/mp4` |

排查证据：每次发送前在该请求的管理日志记一行 INFO 请求结构摘要 `Interaction 请求结构 | …`（按编码出的 step 列出角色与 part 种类、数量（按发送顺序，连续同类合并计数，能看出图片与文本谁在前），图片格式与字节数，Drive 引用数，binding 是否计入了图片（`校验值含图片=是（N 张）`、`否`（开关开启、请求体里没有内联图片）或 `关闭`），文本段数与字节数，系统指令有无，思考等级（不发送时为 `不发送`），输出上限，视频设置、field 54 视频格式原样与任务，请求体字节数；不含提示词、系统指令正文、图片数据与文件 ID）；上游返回 4xx（不只 429）时记一行 WARN `上游返回 4xx | 方法=CreateInteractionStream | HTTP=<状态> | 协议错误码=<CODE> | 文案=<上游原文> | 详情类型=<TYPES> | 详情=<details 原文>`（格式见 [logging.md](logging.md)）。经排查路由（`/trace/`）的请求与 GenerateContent 一样记下发往上游的 CreateInteractionStream 请求体与上游原始响应开头（上游返回 HTTP 错误时为错误响应体），请求结构摘要与请求日志同一行、在排查记录的 timeline 里，notes 另记 `CreateInteractionStream binding | 字节=<N> | sha256=<HEX>`（binding 字符串的字节数与摘要，只是证据；是否计入图片见请求结构摘要），便于与官网页面算 proof 时的输入对照。本服务只发 CreateInteractionStream；目录里的 CreateInteraction、GetInteractionStream、CancelInteraction（后台任务）没有调用路径。

#### Interaction 终态

最终 interaction 的状态（interaction field 2）：

| 状态 | 结果 | 各出口 |
| --- | --- | --- |
| `3`（完成）、`2`（等待函数结果；本服务不给 Interaction 模型发工具） | 按 `stop` 正常结束 | OpenAI `stop`、Responses `completed`、Anthropic `end_turn`、Gemini `STOP` |
| `6`（输出达到上限截断） | 按 `max_tokens` 正常结束，正文与用量照常交出，客户端可以自己续写 | OpenAI `length`、Responses `incomplete`（`incomplete_details.reason` 为 `max_output_tokens`）、Anthropic `max_tokens`、Gemini `MAX_TOKENS`；请求日志为 `limited`（达到输出上限） |
| `4`（失败） | 502 错误 `interaction failed`，field 28 能读出原因时接在后面（见下文） | 与其他上游 5xx 相同：还没交出内容时换号重试，用完后对外 500 `INTERNAL` 官方通用措辞（`An internal error has occurred…`，不带原因）；已交出内容时以流内 error 结束 |
| `5`（取消） | 502 错误 `interaction cancelled` | 同上 |
| 其他（`0`、`1`、`7` 及以上）、`null`、不是整数；最终 interaction 为空 | 已经交出正文或媒体时按 `other` 结束并写一行容错日志；还没交出时为协议证据错误（对外 500） | 见[解码容错规则](#解码容错规则) |

状态 `2`、`6` 原先与表外状态相同（已交出内容时按 `other` 结束，没交出时报“未识别的最终状态”、对外 500），现在按上游 ddb1af5 的映射；`6` 的含义来自上游对官网前端的阅读，我们的抓包里还没见过。

状态 `4` 的原因：最终 interaction 的 field 28（下标 27）为错误列表，每项 `[<错误码>, <说明>]`（按上游 ddb1af5 的 `decodeInteractionErrors` 移植，同样还没在抓包里见过）。读出的错误码与说明接在内部错误文案后面：`interaction failed: <错误码>: <说明>`，多项以 `; ` 分隔，只有其中一项时只写那一项，错误码写成整数时按原文，错误码或说明读出时条目下标 1 之后的内容不管；附上前去掉内部标记（`[original: …]`、`generic::…:`、`(qos=…)`）与格式字符（零宽空格与连接符、方向控制、软连字符等 Unicode Cf 类：夹在邮箱里会让打码认不出，方向控制会改变日志的显示顺序），控制字符与连续空白合成一个空格，邮箱打码为前两位加 `***@***`（网址里编码成 `%40` 的 `@` 同样认，如 `authuser=name%40example.com`），像 API Key 的片段打码为 `<key:…末四位>`，整段超过 300 字截断。原因只进管理端的日志与账本（`request.error`、账本 `error`、“账号切换”行与换号进度）与排查记录，不进对外错误；与其他上游 5xx 一样不写冷却，冷却原因里没有它；HTTP 状态（502）、换号重试与 403 分类都与原先相同（5xx 不进 403 登记）。原因是上游原文，可能带 `PERMISSION_DENIED`、`DEADLINE_EXCEEDED`、`HTTP 429` 这类字样，`tools/diag_busy.sh`、`diag_regen.sh`、`diag_slow.sh`、`diag_403.sh` 对账本 error 与日志里的换号原因按子串分类前先去掉 `interaction failed: ` 之后的原因（后面接着的 `MODEL_FALLBACKS` 改用说明保留），与运行时一样按 5xx 统计。唯一按文案、不看状态码的判断是输入超过上限（改为 400、不换号）：原因恰好是这类原文时不附在文案里，改写一行容错日志 `失败原因（field 28）像输入超过上限，不附在文案里，按固定文案报错`。field 28 缺位、为 `null` 或没有条目时为固定文案 `interaction failed`，不写日志；有值却读不出时见[解码容错规则](#解码容错规则)。

### Build 代理

官网 Build 应用经宿主页调用 MakerSuite 代理 RPC 访问 Gemini API，额度与 Playground 分开计算。`UPSTREAM_CHANNELS` 启用 `build` 时，生成请求在 Build 通道上编码为 Gemini API JSON：

```json
["/v1beta/models/<MODEL_ID>:streamGenerateContent", "<GEMINI_API_JSON>", "<WAA_PROOF>"]
["/v1beta/models/<MODEL_ID>:generateContent", "<GEMINI_API_JSON>", "<WAA_PROOF>", "POST"]
```

前者发往 `ProxyStreamedCall`，后者发往 `ProxyUnaryCall`。WAA proof 位于 field 3，binding 为路径与请求体以空格连接后的 SHA-256。权益头 `X-AIStudio-G1-Tier` 只随 `ProxyUnaryCall` 发送，需订阅权益的模型经 `ProxyUnaryCall` 生成，其余经 `ProxyStreamedCall`。模型目录、资格、调度与冷却、请求字段映射、响应解码、错误映射与未接入范围见 [Build 通道](build.md)。

官网停用经 Build 代理的生成时，两个 RPC 返回 HTTP 400、协议错误码 3，文案为 `PROXY_GENERATION_DISABLED: streamGenerateContent is not supported`（`ProxyUnaryCall` 为 `… generateContent is not supported`），可能是错误响应（`[3,"…"]` 或流式封装 `[null,[3,"…"]]`），也可能是流尾状态（`[[], [3,"…"]]`）。服务只把 Build 代理调用、文案（去掉 `[original: …]`、`generic::…:`、`beyond::…:` 与 `(qos=…)` 等上游内部标记与首尾空白，与对外返回上游文案时的清洗 `CleanUpstreamMessage` 相同）以 `PROXY_GENERATION_DISABLED` 开头、其后为冒号、空白或结束（区分大小写）的 `RPCError` 归为 `ErrBuildGenerationDisabled`（`errors.Is` 经 `%w`、`errors.Join` 包装后仍成立，错误链保留原文），与普通 400（参数错误）、额度 429、403 与组织停用分开；Playground 的同名文案不算，参数错误回显客户端请求里同名字段（如工具参数的属性名 `proxy_generation_disabled`）的 400 也不算。处理：

- 当次请求：错误在首个事件之前，生成请求立即改走 Playground（同账号的 Playground 可用时在同账号重试，否则按原规则选号，之后的尝试每个账号先 Playground；账号的 Build 随即暂停，不占换号次数：它的 Playground 在冷却时账号仍留在候选里、算进全部冷却，号池里再没有能用的账户时按全部冷却或额度不足 429 结束；本请求刚在它的 Playground 上遇到冷却不到 1 分钟的额度 429 时不在同账号上等它恢复，换其他账号，没有时按额度不足 429 结束，指定账户的请求按那次 429 结束），不计连续失败上限、不退避、不写冷却，流式请求同样无缝重试
- 按账号暂停：账户池给该账号记 Build 生成暂停（`SetAccountBuildPaused`），选号时它的 Build 通道不接生成请求；30 分钟（加最多 3 分钟随机）后到期，它在 Build 上的下一次真实请求即为试探；不在全局暂停时，到期后又过 30 分钟仍没有它的 Build 结果的记录删除，账号移出账户池（删除、批量删除、目录被移走）时记录随即删除（最近遇到的时间仍算进全局判定）；再遇到时每次都把账户池的暂停标记写回（账号移出后又加入时池里是新的账户、没有标记）
- 全局暂停：10 分钟内 3 个不同账号遇到即全局暂停（`SetBuildGenerationPaused`）：生成选号的通道顺序去掉 Build（与没有启用 Build 相同，Playground 照常；只启用 Build 时没有候选）。之后每 30 分钟（加最多 3 分钟随机）放行一个真实请求作为试探：选择条件带 `BuildProbe` 与 `BuildOnly`（忽略暂停、只走 Build），只取已启动 Worker、立即可用的账号（不等待、不在请求路径上冷启动，没有热的 Build Worker 时最多发起一次后台扩容），取不到时按原条件选号、1 分钟后再放行；连续 3 次取不到时之后的试探改为排队等 Build 租约（`acquireWarmLease`，仍只用已启动的 Worker），最多 5 秒，带排队预算的请求（主用模型，以及 `OTHER_QUEUE_WAIT` 开启时的其他模型）不超过排队预算剩余的一半（不到 0.5 秒时仍只取立即可用的），输入超限后只接受立即可用账号的再试不排队，等不到同样按原条件选号（按请求到达序号排回原来的位置），取得过租约后恢复只取立即可用的；试探只给号池里有账号的 Build 能生成其模型的请求（`BuildServesModel`，Build 接不了的模型不认领、不推后下次试探），优先不固定账号、不限定通道的生成请求（含输入超过 Playground 上限、改走 Build 的再试），降级判定（`PlaygroundFirst`）与流式优先 Playground 的请求在到期超过 5 分钟仍没有试探时也放行，固定账号、带文件或语音的请求不试探；试探失败时这次请求照常换到 Playground 并顺延下次试探，试探成功（或暂停过的账号在 Build 上成功）解除全局与全部账号的暂停（`ClearBuildPauses`）
- 依赖 Build 的请求：Playground 返回账号输入上限、要改走 Build 的请求在全局暂停中（且没到试探时间）不再改走 Build，改走 Build 时遇到并已全局暂停的同样结束，按 400 返回 `BuildGenerationUnavailableError`（写明上限；号池里有更高权益的账号时先照常改用它们再试一次）；中途在 Build 上以其他原因失败后再遇到时同样写明上限；只能经 Build 调用的模型在没有候选时选号直接返回 `BuildGenerationUnavailableError`（503），不发上游请求、不无限换号；换号结束时最后的错误仍是 PROXY_GENERATION_DISABLED 时同样换成它。账户池只在 Build 暂停确实是没有候选的原因时返回它：选择范围内（号池、指定账户、限定账户集合）有暂停中、能经 Build 调用该模型的账户，且（只走 Build 的选择除外）没有任何账户能经 Playground 接这个选择（不看换号排除、冷却与 Worker）；降级判定的 Playground 优先不经 Build，同样不算。其余照旧返回 `ErrNoEligibleAccount`（Playground 账号额度用完时换号按额度不足 429 结束）。账户池返回的 `BuildGenerationUnavailableError` 带 `NoCandidate`，同时满足 `errors.Is(err, ErrNoEligibleAccount)`，换号重试照原规则保留上一次尝试的错误、回到原账号等 Worker 关闭；API 层先判断这个类型，对外状态码与文案见下文错误对象与状态语义
- 死槽位与冷却状态：暂停期间（全局或该账号）`longCoolingLocked`（Worker 淘汰、轮换、`WarmWorkerStates.Dead`、`LongCoolingSet`）与状态口径的冷却（`accountModelCoolingLocked`、候选索引的 `coolUntil`）把 Build 当作不可用，不看暂停的剩余时间；只启用 Build 时不这样算（否则暂停期间全部账户都是死槽位）
- 已经取得的 Build 租约不受之后开始的暂停与热更新去掉 Build 影响（`validateLeaseSelection` 只核对 Build 目录）；模型列表只看目录与通道配置，暂停期间只能经 Build 调用的模型照常列出
- 暂停状态只在进程内，服务重启（含重建生成服务）后从头判定；状态见 `GET /api/status` 的 `build_channel`（`AdminBuildChannel`）

回答已完整后断开按完成（抗截断第 4 步，对所有经 Build 的请求生效，不带前缀的请求也是；`internal/aistudio/build.go` 的 `breakAfterStop`、`stream_break.go` 的 `settleBuildStreamBreak`）：已经收到 `finishReason` 为 `STOP` 的完成 chunk、之后没有再交出内容（正文、调用、来源等）时，`ProxyStreamedCall` 两块之间、响应列表结尾之前、下一块或流尾读到一半读流出错或提前结束（含干净 EOF），以及 `ProxyUnaryCall` 读响应体出错而已读到完整响应，按正常完成：事件与正常结束相同，请求按正常完成结束时写一行 WARN `回答已完整，之后读流中断，按正常完成 | 方法=ProxyStreamedCall | 情形=完成帧之后 | 位置=… | 原错误=…`（续写循环里另带 `续写轮次=N`），本服务自己结束了请求时交回原错误。之后的流尾为上游错误（5xx、429 等，判定表第 15 行）时：回答确实已经交出（已向下游交出过事件，并且有可见正文、函数调用或媒体）按正常完成，流尾错误挂在结束事件的 `CompletedTrailer` 上（`CompletedTrailerError`，与 Playground 抗截断范围内同一类型、日志与账本前缀），生成服务写 WARN、照流内错误处理账号状态（429 照常写冷却），不续写；空回复、只有思考、还没向下游交出内容时照原来的错误处理（交出流尾错误，重新生成、换号或冷却）。结束原因不是 `STOP`、没有完成 chunk、完成 chunk 之后又交出了内容、JSON 语法错误或流尾形状不对时照旧报错（续写循环里的处理见下段）；没有这几种情形的普通 Build 请求的请求体、事件与日志与原来逐字节、逐事件相同。原先这几种情形让整个回答作废：已交出内容的请求对外是流内错误，还没交出的按“流中断”同账号重发。已交出函数调用、完成 chunk `STOP` 之后流尾报错的同样按这里正常完成（`CompletedTrailer`，不再经“函数调用之后”的 `TrailingError`）。

`long-`、`full-` 请求在 Build 上同样自动续写与抗截断（第 4 步起，见[自动续写与抗截断](#自动续写与抗截断long--前缀)）：本轮最后一个带内容的 chunk 与本轮前面带内容的 chunk 比较 `content.role`、`usageMetadata` 与 `finishReason` 的有无（策略提示帧嫌疑，判定表第 21 行），不论随后以断流、`stop`、`max_tokens`、其他原因还是流尾 5xx/429/401 结束，形态异常时都不续写、不发延长轮、不核对、不换号（`partial:policy_frame`）；“断流前最后一帧”的写法与 Playground 相同，只是 chunk 没有生成标记这一项（`断流前最后一帧：角色=有 | 用量=无 | 结束原因=无 | 片段=1 | 正文=312 字节`），流中断时附在“中断记录”那一行末尾，其他结束方式下形态异常另写一行 `帧形态异常 | …` 的 INFO。中断记录只在建出续写计划时记（没有计划的 Build 请求不记）。续写循环里（只限建出续写计划的请求，普通 Build 请求照上段不变）另有几处与 Playground 对齐：完成 chunk 已经收到（不论结束原因，读不出的除外）、之后没有再交出内容，`ProxyStreamedCall` 在两个值之间（两块之间、响应列表结尾之前、流尾两个值之间）读流出错或提前结束，`ProxyUnaryCall` 读完完整的响应之后读响应体出错，都与 Playground 两帧之间读流中断一样按这一轮正常完成（写上段那一行 WARN，读流错误不挂在结束事件上），再按完成 chunk 走判定表：`max_tokens` 而总上限未到照常发延长轮（不占救援轮数，不受“剩余额度不足”与“同一类断流连续 2 次”护栏限制），只有思考就写到上限的按思考耗尽重发（降到最低思考、不带模型轮），上游拦截照判定表（交出后断点续写，交出前如实结束、不重来），异常结束与 `MALFORMED_RESPONSE` 计入同因；下一块读到一半才断开的照旧只认 `STOP`（其余按断流处理）；读不出的结束原因（判定表第 16 行）之后断开照样如实结束，读流错误挂在结束事件上，与 Playground 相同。`ProxyUnaryCall` 读完完整响应之后读错而没有完成 chunk 时先交出解码出的事件再交回读流错误，整段是 `promptFeedback` 拦截时按内容拦截结束，不再把整段响应连同结束原因丢掉、当成断流同账号重发或续写。`ProxyStreamedCall` 的响应列表没有闭合、上游就干净结束（没有完成 chunk，流结束前没有完成帧最典型的形状）按帧间 EOF 断点续写（中断记录为 `eof_between_frames`，“断流前最后一帧”附在中断那一行末尾），不按协议错误体面结束。响应开头的左括号就读流出错或提前结束（延长轮、救援轮发出后零字节就连接重置、浏览器无回应、干净结束）时与 Playground 读根括号出错一样带原错误，按连接重置、浏览器无回应（每请求最多 1 轮）、帧中 EOF 等断点续写，救援轮零字节照“无进展”结束、触发码照原错误写，不按“协议解析错误”结束（普通 Build 请求照旧报不带原错误的“根值不是数组”“响应列表不是数组”）。`finishReason` 不是字符串时（proto3 JSON 对未知的枚举值写成整数，也可能是对象、数组），数字按编号换算（与 Playground 同一个枚举，未知编号为 `provider_<n>`，中断记录与 Playground 一样写 `provider_<n>(<n>)`），读不出的按 `unspecified` 如实结束（结束事件带 `FinishUnreadable`，判定表第 16 行），其他字段类型不符（如用量写成字符串）是确定性的格式不符，不续写、按错误体面结束。

`UPSTREAM_CHANNELS` 保存后立即生效：`SetUpstreamChannels` 让候选索引按新的通道顺序整个重建，进行中的请求不受影响。启动时没有启用 Build 也会恢复写盘缓存里的 Build 目录（账户池不使用），运行中新启用 Build 时立即可用；没有缓存的账户由后台目录同步按“不一致”优先级补齐，补齐前只走 Playground。

### Live 与 Robotics WebSocket

`GET /v1/live` 与 `GET /v1/robotics/stream` 升级为 WebSocket。连接建立后的首个客户端 JSON 必须是 setup：

```json
{"type":"setup","model":"gemini-3.1-flash-live-preview","input_modalities":["text"],"output_modalities":["audio"],"tools":[{"name":"get_weather","description":"Get weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}],"session_token":""}
```

Live 的 input modalities 可以由 text、audio、image 组成，output modalities 为 `["audio"]` 或 `["text"]`，按模型能力确定：能力码 46 的实时翻译模型输出 audio 并要求 `translation`，能力码 77 的实时转录模型输出 text 并可带 `transcription`，其他 Live 模型输出 audio。Robotics 输入输出均为 text。两个入口都使用客户端提供的模型，并由实时模型目录的 `bidiGenerateContent` 方法选择账户。客户端在 WebSocket 建立后 10 秒内发送 setup 首帧；上游握手、backchannel 就绪和 setup complete 共用 `INIT_TIMEOUT`，随后依次发送 `session_opened` 与 `setup_complete`。

上游 WebChannel 由握手、前向 POST、长轮询 backchannel 与 terminate 组成。握手 query 使用 `VER=8`、随机 `RID`、`CVER=22`、`X-HTTP-Session-Id=gsessionid` 与 `count=0`；响应 header 给出 gsessionid，首个控制 envelope 为：

```json
[[0,["c","<SID>","",8]]]
```

后续前向请求的 query 字段为 `VER`、`gsessionid`、`SID`、`RID`、`AID`、`zx`、`t`；form 字段依次为 `count=<N>`、`ofs=<OFFSET>`、`req0___data__` 至 `req<N-1>___data__`。客户端消息按到达顺序排队，同一时间只有一个前向 POST，在途期间到达的消息合并进下一个 POST，每个 POST 最多 25 条，与官网页面一致。audio 与 image 帧入队即返回，text、tool_response、media_end 等待自身所在 POST 的 ACK，因此 media_end 返回时此前的媒体帧均已送达；前向 POST 失败后，队列内与后续发送均返回该错误。成功响应是三个整数的 ACK 数组，三个槽只校验整数形状，第二槽不绑定本地 RID、AID 或 ofs。HTTP 200 且 ACK 合法后提交 `RID+1` 与 `ofs+N`；失败、取消或 ACK 无效时保持原值。

backchannel 使用 `RID=rpc`、当前 SID、gsessionid 与 AID。每个网络帧为十进制长度、LF 和对应 JSON 文本，长度按 UTF-16 码元计数：

```text
<DECIMAL_UTF16_LENGTH><LF>
<JSON_TEXT>
```

JSON 根值包含 repeated `[serverAID,payload]` envelope。payload 解码成功并按顺序发布后，将 AID 提交为 `max(currentAID,serverAID)`。首次 backchannel 建立后的临时读取失败保留 SID、gsessionid 与已提交 AID 并重新连接；首次建立失败、协议终态、显式 close 或不可恢复错误进入关闭链。会话状态为 `new -> handshaking -> ready -> reconnecting -> ready`，关闭路径依次进入 `closing -> closed`。

网络错误里的地址去掉查询串：Go 通道请求失败时 `*url.Error` 的文本带完整 URL，WebChannel 的 `SID`、`gsessionid`、`RID`，握手 `$httpHeaders` 里的授权头，以及 Drive 断点续传地址的 `upload_id` 会随它进入运行日志、冷却原因（`runtime-state.json`）与 `tools/trace_pack.sh` 诊断包。`aistudio.sendHTTP` 把错误链里每一层 `*url.Error` 的地址换成 `<去掉查询串的地址>?<redacted>`（浏览器形状传输经 fhttp 返回的 `*url.Error` 又被 `net/http.Client` 包一层，两层都带完整 URL；原先 WebChannel 只改最外层，里层照样带出会话参数），发出的请求不变。覆盖 WebChannel 的握手、前向 POST、backchannel 与 terminate、MakerSuite 普通 RPC、首页公共头发现与 Drive 上传、下载、删除；WAA 运行时文件（`runtime_go.go`）与浏览器传输本身不改。

客户端帧：

| type | 字段 | 作用 |
| --- | --- | --- |
| `text` | `text` | 发送文本输入 |
| `audio` | `mime_type: audio/pcm`、`data` | 发送 PCM Base64 |
| `image` | `mime_type: image/jpeg`、`data` | 发送 JPEG Base64 |
| `media_end` | 无 | 结束当前媒体输入 |
| `tool_response` | `tool_responses` | 批量发送函数结果，保留调用的 `id` 与 `name` |
| `close` | 无 | 关闭逻辑会话 |

`tool_response` 示例：

```json
{"type":"tool_response","tool_responses":[{"id":"call-1","name":"get_weather","content":{"temperature":26}}]}
```

服务端事件使用 `session_opened`、`setup_complete`、`text`、`media`、`input_transcription`、`output_transcription`、`interim_input_transcription`、`tool_call`、`tool_call_cancellation`、`interrupted`、`generation_complete`、`turn_complete`、`session_resumption`、`usage`、`go_away`、`provider`、`closed` 和 `error`。`tool_call` 携带单个函数调用；一条上游消息包含多个调用时按顺序发送多条事件。`tool_call_cancellation.tool_call_ids` 携带被取消的调用 ID。新的 `session_resumption.session_token` 原子替换上一枚 token；后续 setup 携带该 token 时绑定原账户恢复。

Live 纯文本使用模型 scope，Live 音频/图像和 Robotics 使用 `bidi-media:<modelID>` scope。上游 Code 7 通过 `error` 事件返回并结束当前连接。客户端单帧上限为 8 MiB，超限使用 WebSocket close code `1009`。

上游 Bidi 客户端 wire 使用六槽或七槽稀疏数组。setup 位于外层 field 7：

| setup JSON 索引 | protobuf field | 内容 |
| ---: | ---: | --- |
| 0 | 1 | `models/<MODEL_ID>` |
| 1 | 2 | generation configuration |
| 2 | 3 | tools |
| 6 | 7 | `[sessionToken]`；无 token 时 Live 对话与 Robotics 为 `[]`，实时翻译与转录省略 |
| 7 | 8 | `[104857,[52428]]` buffering 参数；实时翻译与转录省略 |
| 9 | 10 | 输入音频转录参数；空数组，实时转录的语言写在子索引 `7` |
| 10 | 11 | 固定空数组 |
| 15 | 16 | timezone `[null,null,null,null,[zone]]` |

Live 对话与 Robotics 的 configuration 使用 18 槽数组：

| JSON 索引 | 内容 |
| ---: | --- |
| 14 | 输出 modalities；TEXT=`[1]`、AUDIO=`[3]` |
| 15 | Live voice `[[["Zephyr"]]]` |
| 16 | thinking `[1,null,null,level]`；Live Minimal=`4`、Robotics High=`3` |
| 17 | MediaResolution 固定值 `2` |

实时翻译模型不接受 MediaResolution，configuration 使用 31 槽：索引 13 为 `0`、14 为 `[3]`、30 为 TranslationConfig `[echoTargetLanguage 0/1, targetLanguageCode]`。实时转录模型只接受 TEXT 输出，configuration 为 `[null×14,[1]]`。两者均不带 voice 与 thinking。上游在 serverContent 索引 5、6 返回输入与翻译文本，实时转录在索引 10 返回当前累计的临时输入转写，映射为 `interim_input_transcription`，音频结束后在索引 5 返回最终输入转写。

最小 setup 外层形状：

```json
[
  null, null, null, null, null, null,
  [
    "models/<MODEL_ID>",
    [null, null, null, null, null, null, null, null, null, null, null, null, null, null, [3], [[["Zephyr"]]], [1, null, null, 4], 2],
    null,
    null, null, null,
    [],
    [104857, [52428]],
    null,
    [],
    [],
    null, null, null, null,
    [null, null, null, null, ["Asia/Taipei"]]
  ]
]
```

后续客户端 wire：

| 公开帧 | 外层位置 | 子消息 |
| --- | --- | --- |
| `text` | index 2 / field 3 | realtime input index 4 保存文本 |
| `audio` | index 2 / field 3 | realtime input index 1 保存 `[mime,base64]` |
| `image` | index 2 / field 3 | realtime input index 3 保存 `[mime,base64]` |
| `media_end` | index 2 / field 3 | realtime input index 2 为 `1` |
| `tool_response` | index 3 / field 4 | 子消息 index 1 保存 repeated `[name,Struct,id]` |

setup 与每个后续客户端 wire 都在发送前把 fresh WAA proof 写入外层 index `5` / field `6`。snapshot binding 输入：

| wire | binding prompt |
| --- | --- |
| setup | `models/<MODEL_ID>`，随后按声明顺序追加每个 `name + " " + description`，各段以单个空格连接 |
| text、audio、image、media end | 空字符串 |
| tool response | 第一条 function response 的 call ID |

服务端业务 message 索引：

| JSON 索引 | 内容 |
| ---: | --- |
| 1 | setup complete |
| 2 | server content |
| 3 | tool calls |
| 4 | tool cancellation |
| 5 | usage raw |
| 6 | go away raw |
| 7 | session resumption |

server content 的 index `0/1/2/4/5/6` 分别为 model content、turn complete、interrupted、generation complete、input transcription、output transcription；model content 的 index `0` 是 repeated Part。transcription 子索引 `0/1/2/3` 分别为 text、finished、duration milliseconds、language code。tool calls 位于 message index `3` 的子索引 `1`，每项为 `[name,Struct,id]`；tool cancellation 位于 message index `4` 的子索引 `0`，值为 repeated call ID。session resumption 子索引 `0/1` 分别为 token 与 resumable。对象状态错误形状为 `{"__sm__":{"status":[[[code,message]]]}}`；字符串 payload `"noop"`、`"close"`、`"stop"` 分别表示空操作、正常关闭与错误停止。

## 7. 公开端点、状态映射与实现

| 协议 | 端点 |
| --- | --- |
| OpenAI Chat | `GET /v1/models`、`GET /v1/models/{model}`、`POST /v1/chat/completions` |
| OpenAI Responses | `POST /v1/responses` |
| Gemini Interactions | `POST /v1beta/interactions`、`POST /v1/interactions` |
| OpenAI 媒体 | `POST /v1/images/generations`、`POST /v1/images/edits`、`POST /v1/audio/speech`、`POST /v1/videos`、`GET /v1/videos/{id}`、`GET /v1/videos/{id}/content` |
| Anthropic | `POST /v1/messages`、`POST /v1/messages/count_tokens` |
| Gemini | `GET /v1beta/models`、`GET /v1beta/models/{model}`、`POST /v1beta/models/{model}:generateContent`、`:streamGenerateContent`、`:countTokens`、`:predictLongRunning`、`GET /v1beta/operations/{id}` |

扩展端点：

| 协议 | 端点 |
| --- | --- |
| OpenAI 文件 | `POST /v1/files`、`GET /v1/files/{id}`、`GET /v1/files/{id}/content`、`DELETE /v1/files/{id}` |
| OpenAI 转录 | `POST /v1/audio/transcriptions` |
| 实时 WebSocket | `GET /v1/live`、`GET /v1/robotics/stream` |

上表全部端点另有 `/pro` 与 `/ultra` 前缀的版本（`/pro/v1/...`、`/pro/v1beta/...`、`/ultra/v1/...`、`/ultra/v1beta/...`）。`/pro` 的挂载、转义、404 与错误规则与下面的 `/ultra` 完全相同，只是只用 Pro 号池的账户（`PRO_POOL=true` 时权益为 Pro 的账户）：客户端地址为 OpenAI `http://<host>:<port>/pro/v1`、Anthropic 与 Gemini `http://<host>:<port>/pro`；`/trace/pro/v1/...` 为它的排查路由，`/pro/trace/...` 返回 404；Pro 号池为空或账户都不可调度时返回 503（`The service is currently unavailable: no account in the Pro pool is ready.`，请求进行中 `PRO_POOL` 被关闭时同样如此），全部冷却、`ULTRA_PRIMARY_MODELS` 额度不足或排队超限返回 429 与 `Retry-After`；`gemini-4-carbon` 等 `ULTRA_ONLY_MODELS` 里的模型不在 `/pro` 的模型目录里、请求返回 404 `model_not_found`；资源属于 Pro 账户时只能经 `/pro` 引用，消息为 `resource <ID> belongs to an account of the Pro pool; request it through the /pro endpoints`，`/pro` 引用普通号池账户的资源时为 `… belongs to an account of the normal pool; request it without the /pro prefix`。`PRO_POOL=false` 时 `/pro` 与 `/trace/pro` 仍挂载，在 API key 校验之后按协议返回 404，消息为 `Invalid URL (<方法> /pro<转义后的路径>): the /pro endpoints are disabled on this server.`（排查路由带 `/trace` 前缀；没带密钥时仍是 401，CORS 头照常，请求日志记 `/pro` 路径与 `pool=pro`）。`/ultra` 的版本去掉前缀后交给与主路由完全相同的处理链（API key、CORS、来源检查、请求体上限、请求日志、排查记录与正文记录），只是请求只使用 Ultra 号池的账户；去掉前缀时保留客户端的转义（如 ID 中的 `%2F`），与直接请求 `/v1` 时匹配到同一个路由；客户端的接口地址为 OpenAI `http://<host>:<port>/ultra/v1`、Anthropic `http://<host>:<port>/ultra`、Gemini `http://<host>:<port>/ultra`（请求 `/ultra/v1beta/...`）。其余 `/ultra/*` 路径返回 404；排查路由 `/trace/` 按普通路径的规则选号，`/trace/ultra/v1/...` 去掉两个前缀并只用 Ultra 号池，`/ultra/trace/...` 返回 404。`/ultra` 请求在 Ultra 号池为空或账户都不可调度时返回 503（消息说明 Ultra 号池没有可用账户），全部冷却返回 429 与 `Retry-After`；`ULTRA_PRIMARY_MODELS` 中的模型没有额度时立即返回 429 与 `Retry-After`（见下文 `PrimaryQuotaError`）；引用的文件、视频或 operation 绑定在另一号池的账户上时（`ULTRA_EXCLUSIVE=true` 时普通路径引用 Ultra 号池账户的资源同样如此，含 `ULTRA_INCLUDE_PRO=true` 时 Pro 账户上的资源）按各协议格式返回 400，消息说明资源属于哪个号池。资源不随 `ULTRA_INCLUDE_PRO` 切换迁移，是否放行按资源所属账户当前的号池判断：开启后，`ULTRA_EXCLUSIVE=true` 时经普通路径引用 Pro 账户上已有的资源返回 400（消息说明资源属于 Ultra 号池，要改用 `/ultra`），`ULTRA_EXCLUSIVE=false` 时普通路径不检查号池，开启不会产生 400；关闭后经 `/ultra` 引用 Pro 账户上的资源返回 400（消息说明资源属于普通号池，要改用普通路径）。`/ultra/v1/models`、`/ultra/v1beta/models` 与 Anthropic 模型列表只列 Ultra 号池账户可用的模型。

`/v1/`、`/v1beta/` 下没有注册的路径或方法不对（如 `GET /v1/chat/completions`）的请求返回 404，错误体按 `protocolForRequest` 选协议，消息为 `Invalid URL (<方法> <转义后的路径>)`：`/v1beta/` 与 `/v1/interactions` 为 Gemini 格式（`status: "NOT_FOUND"`），`/v1/messages` 开头或带 `Anthropic-Version` 头为 Anthropic 格式（`not_found_error`），其余为 OpenAI 格式（`invalid_request_error`，`param` 与 `code` 为 null，与官方一致）；`/ultra`、`/pro`、`/trace` 前缀去掉后同样处理，消息里是去掉前缀后的路径。API key 校验在前，没带密钥时仍返回 401。原先是 Go 默认的纯文本 `404 page not found` 与 405。

动态路由的注册形状为 `GET /v1/files/{file}`、`GET /v1/files/{file}/content`、`DELETE /v1/files/{file}`、`GET /v1/videos/{video}`、`GET /v1/videos/{video}/content`、`POST /v1beta/models/{action}` 与 `GET /v1beta/operations/{operation}`；端点表中的 `{id}` 表示对应资源标识。

公开 `/v1` 与 `/v1beta` 从 `?key=`、`X-Goog-API-Key`、`X-API-Key`、`api-key` 请求头与 `Authorization: Bearer` 读取 API key，任一来源与配置的密钥相同即通过，每个来源分别按常量时间比较；其他来源为空、是旧密钥或下游令牌都不影响结果（例如经 new-api 转发时 `?key=` 里是下游令牌、请求头里才是本服务密钥）。只支持配置一个密钥，不按逗号拆分。配置为空时关闭本地 API key 校验，此时 `Origin` 为 `null` 或非 localhost、非回环地址的 http/https 页面请求返回 401，不带 `Origin` 的客户端与其他 scheme 不受限制。`/v1*` 响应允许任意 origin，允许 `GET/POST/PUT/DELETE/OPTIONS` 与 `Authorization`、`Content-Type`、`X-API-Key`、`X-Goog-API-Key`、`Api-Key`、`Anthropic-Version`、`Anthropic-Beta` headers。`/v1*` 请求体上限约为 684 MiB，可容纳 Base64 编码的 512 MiB 文件。`/api` 控制面要求来源地址为 loopback 且 `Host` 为 localhost 或回环地址，携带 Origin 时执行 same-origin 校验。全部响应携带 `X-Frame-Options: DENY`、`Content-Security-Policy: frame-ancestors 'none'`、`X-Content-Type-Options: nosniff` 与 `Referrer-Policy: no-referrer`。`GET /health` 返回 `{"status":"ok"}`。

| 控制能力 | 端点 |
| --- | --- |
| 状态与模型 | `GET /api/status`、`GET /api/models` |
| 生成服务 | `POST /api/control/start`、`POST /api/control/stop` |
| 账户 | `GET /api/accounts`、`POST /api/accounts`、`GET/POST /api/accounts/import/chrome`、`POST /api/accounts/bulk-enable`、`PUT /api/accounts/{id}`、`DELETE /api/accounts/{id}`、`POST /api/accounts/bulk-delete`、`POST /api/accounts/proxy/follow-default` |
| 账户认证 | `POST /api/accounts/{id}/login`、`POST /api/accounts/{id}/verify` |
| 配置 | `GET /api/config`、`PUT /api/config` |
| 代理测试 | `POST /api/proxy/test`、`POST /api/proxy/pool/check` |
| IP 池固定分配 | `POST /api/proxy/pool/fixed/rebalance`、`POST /api/proxy/pool/fixed/ports/{port}/reassign`、`POST /api/proxy/pool/fixed/ports/{port}/restore`、`POST /api/proxy/pool/fixed/auto/resume`、`POST /api/proxy/pool/fixed/accounts/{id}/rotate` |
| 冷却与请求 | `GET /api/cooldowns`、`GET /api/requests`、`POST /api/requests/{id}/cancel` |
| 号池额度一览 | `GET /api/quota/overview`（管理服务没有实现时 404） |
| 多服务器 | `GET /api/cluster/summary`、`GET /api/cluster/settings`、`PUT /api/cluster/settings`、`POST /api/cluster/settings/sync`、`POST /api/cluster/nodes/probe`、`GET /api/cluster/nodes`、`POST /api/cluster/nodes`、`GET /api/cluster/nodes/{id}`、`DELETE /api/cluster/nodes/{id}`、`POST /api/cluster/nodes/{id}/provision/retry`、`POST /api/cluster/nodes/{id}/restart`、`POST /api/cluster/nodes/{id}/reveal-admin`、`PUT /api/cluster/nodes/{id}/capacity`（主控有这些，节点只有 `summary`；集群模式关闭时与其他没有注册的路径一样 404，见下文“多服务器：管理接口与节点内部接口”）；主控上其余接口带 `X-Cluster-Node` 时转发到节点，见下文“查看节点” |
| 403 无权限账户与组织停用账户 | `GET /api/accounts/permission-denied`、`POST /api/accounts/permission-denied/clear`、`POST /api/accounts/org-disabled/clear` |
| 需要登录记录 | `GET /api/accounts/auth-records`、`POST /api/accounts/auth-records/clear`（管理服务没有实现时 404） |
| 出口限流判定 | `POST /api/egress/{id}/withdraw`、`POST /api/egress/{id}/resume` |
| 日志与事件 | `DELETE /api/logs`、`GET /api/events` |
| 用量账本 | `GET /api/usage`、`GET /api/usage/records`、`GET /api/usage/records.csv`、`GET /api/requests/{id}/body`（账本打开失败时不注册） |
| 账号资料与家庭组 | `GET /api/vault`、`POST /api/vault/profiles/{import,update,delete,reveal,export}`、`POST /api/vault/families/import`、`POST /api/vault/families`、`PUT/DELETE /api/vault/families/{id}`、`POST /api/vault/start-empty`（只用于查看、复制与分类显示，不参与登录与调度；管理端不支持时 501 `vault_unsupported`） |

管理 API 使用 DTO（data transfer object）表示请求、响应和事件对象。端点结果：

| 端点 | 成功状态 | body |
| --- | ---: | --- |
| `GET /api/status` | 200 | `AdminStatus` |
| `GET /api/models` | 200 | `{"models":[Model,...]}` |
| `GET /api/accounts` | 200 | `{"accounts":[AdminAccount,...],"seq"?:N}`：有管理页事件流连接时返回集中推送的当前版本（先构建一次，与事件流同一份数据）并带它的 `seq`，没有连接时照常现建、不带 `seq`（见下文“管理事件流”的增量） |
| `POST /api/accounts` | 201 | `{"account":AdminAccount}` |
| `GET /api/accounts/import/chrome` | 200 | `{"profiles":[ChromeImportProfile,...]}` |
| `POST /api/accounts/import/chrome` | 201 | `ChromeImportResult`：`{"accounts":[AdminAccount,...],"failed":[ChromeImportFailure,...]}` |
| `POST /api/accounts/bulk-enable` | 200 | `BulkEnableResult` |
| `PUT /api/accounts/{id}` | 200 | `{"account":AdminAccount}` |
| `POST /api/accounts/{id}/login`、`verify` | 200 | `{"account":AdminAccount}` |
| `DELETE /api/accounts/{id}` | 204 | 空 body |
| `POST /api/accounts/bulk-delete` | 200 | `BulkDeleteResult` |
| `POST /api/control/start`、`stop` | 200 | `AdminStatus` |
| `GET /api/config`、`PUT /api/config` | 200 | `RuntimeConfig` |
| `POST /api/proxy/test` | 200 | `ProxyTestResult`，见下文“代理测试” |
| `POST /api/proxy/pool/check` | 202 | 空 body；请求体 `{"pool"?:ProxyPoolConfig}`（省略 `pool` 或请求体为空时用当前生效的设置，只支持静态 IP），在后台检查端口段里每个端口的出口 IP，进度与结果在 `AdminStatus.proxy_pool.check`；已在进行时 409，见下文“IP 池” |
| `POST /api/accounts/proxy/follow-default` | 200 | `{"changed":N,"running":N,"skipped":N}`，见下文“IP 池” |
| `POST /api/proxy/pool/fixed/rebalance` | 200 | `ProxyPoolFixedRebalanceResult`；请求体 `{"dry_run"?:bool}`（为空按 `{}`），见下文“IP 池固定分配” |
| `POST /api/proxy/pool/fixed/ports/{port}/reassign` | 200 | `ProxyPoolFixedReassignResult`；请求体 `{"dry_run"?:bool}`，`{port}` 不是 1–65535 的整数时 400 `invalid_request`，见下文“IP 池固定分配” |
| `POST /api/proxy/pool/fixed/ports/{port}/restore` | 200 | `{"port":N,"restored":bool}`，见下文“IP 池固定分配” |
| `POST /api/proxy/pool/fixed/auto/resume` | 200 | `{"resumed":bool,"halted_at"?:time,"skipped":N}`（无请求体），见下文“IP 池固定分配” |
| `POST /api/proxy/pool/fixed/accounts/{id}/rotate` | 200 | `{"account_id":"…","from":"…","to":"…","restarted":N}`（无请求体），见下文“IP 池固定分配” |
| `GET /api/cooldowns` | 200 | `{"cooldowns":[AdminCooldown,...],"seq"?:N}`，`seq` 同 `GET /api/accounts` |
| `GET /api/quota/overview` | 200 | `AdminQuotaOverview`；读 keepWarm 约每 30 秒统计一次的缓存（与 `primary_supply` 同一周期），不在请求里扫描账户；生成服务没有运行时为 `{"running":false,"pools":[]}`，运行中还没有统计结果时 `pools` 为空数组 |
| `GET /api/cluster/summary` | 200 | 主控为 `{"mode":"controller","controller_id":"c-…","nodes":N,"local_accounts":N,"warnings":[…]}`，节点为 `{"mode":"node","node_id":"n-…","controller_id":"c-…","claimed":bool,"inert_reason":"…"}`，见下文“多服务器：管理接口与节点内部接口” |
| `GET /api/cluster/settings`、`PUT /api/cluster/settings` | 200 | 主控的全部多服务器设置（模式、四个容量键、主控公钥等）；`PUT` 只改请求里写了的项，关闭主控模式之后为 `{"mode":"off"}`，见下文“多服务器：管理接口与节点内部接口” |
| `/api/cluster/nodes*`、`POST /api/cluster/settings/sync` | 200 或 202 | 服务器页的节点接口（只有主控），见下文“服务器页的节点接口” |
| `GET /api/accounts/permission-denied` | 200 | `{"accounts":[AdminPermissionDenied,...],"org_disabled":[AdminOrgDisabled,...]}`，`accounts` 按最近一次 403 从新到旧；`org_disabled` 为组织停用 AI Studio 的账户（见下文“组织停用 AI Studio 的账户”） |
| `POST /api/egress/{id}/withdraw`、`resume` | 200 | `AdminStatus`（动作后的最新状态）；`{id}` 为 `AdminEgress.id`。`withdraw` 撤销该出口的判定，30 分钟内不再判定（交回逐级冷却），`resume` 取消撤销、回到 `normal`；只改内存，不落盘、不是配置项。没有这个出口或管理端不支持时 404 |
| `POST /api/accounts/org-disabled/clear` | 200 | 请求体同下一行；清除组织停用状态、立即恢复调度，返回 `{"cleared":<清除的账户数>}` |
| `GET /api/accounts/auth-records` | 200 | `{"accounts":[...]}`：需要登录记录（跨重启保留，写在账户目录的 `.auth-required.json`），每项为 `id`、`label` 与 `AdminAuthRecord` 的字段平铺，按最近一次从新到旧；没有时为空数组 |
| `POST /api/accounts/auth-records/clear` | 200 | 请求体 `AuthRecordsClearInput`：`account_ids`（不区分大小写）、`all`、`since`/`until`（RFC 3339，按记录的最近一次时间，含两端）、`restored_only`（只解除重启前已判定的）至少给一个，否则 400 `invalid_request`；可选 `kind`（`login` 或 `suspect`，省略为两种，其他值 400）、`dry_run`（只返回将解除的个数）。时间范围与 `restored_only` 可以组合（如最近 6 小时标记的、只要重启前已判定的）。返回 `{"cleared":<解除的记录数>,"restored":<其中重启前已判定的个数>,"released":<由需要登录恢复就绪的账户数>}`（`dry_run` 时为将解除的记录数、其中重启前已判定的个数与此刻需要登录、将恢复的启用账户数；`cleared` 减去 `restored` 为本次运行内判定的）。解除后需要重新登录的账户撤下保持、立即恢复就绪，停放的恢复正常排序，仍然失效的下次使用时重新判定；写一行持久日志 `已解除需要重新登录记录 \| …` |
| `POST /api/accounts/permission-denied/clear` | 200 | 请求体 `{"account_ids":[...]}` 或 `{"all":true}`（两者都没有时 400；账户 ID 只去掉首尾空白，匹配不区分大小写）；返回 `{"cleared":<清除了登记的账户数>,"lifted":<解除需要验证账号整户暂停的账户数>}`；冷却只解除需要验证账号的整户暂停（指定的账户，登记表里没有它们时同样解除；`all` 时为号池里的全部账户），单模型 403 冷却与多模型 403 自动暂停不变。管理页不用 `all`：403 列表的“清除记录”按列出的普通 403 账户（确认后先重新读取一次列表、每批提交前再对照，只提交此刻仍在表里的账户：接口对传入的账户都会解除需要验证账号的整户暂停）、需要验证账号汇总块的“清除记录并解除暂停”按汇总的账户，都以 `account_ids` 每批 500 个提交（请求体受管理接口 8 MiB 上限约束，接口本身不限个数） |
| `GET /api/requests` | 200 | `{"requests":[AdminRequest,...]}` |
| `POST /api/requests/{id}/cancel` | 204 | 空 body |
| `DELETE /api/logs` | 204 | 空 body |
| `GET /api/events` | 200 SSE | `{"type":"<TYPE>","seq"?:N,"data":<DTO>}`（集中推送的 `status`、`accounts`、`cooldowns` 带 `seq`）；带 `?delta=1` 时账户列表与冷却列表在第一份整份之后改发增量事件 `accounts_delta`、`cooldowns_delta`，取其他值或不带时照常整份（见下文“管理事件流”） |
| `GET /api/usage` | 200 | `UsageReport`；必填 `from`、`to`（RFC 3339，不超过 93 天），可选 `tz`、`bucket`、`stack` 与按维度逗号分隔的 `model`、`account`、`channel`、`protocol`、`state`、`pool`（`normal`、`pro` 或 `ultra`）筛选；`stack` 与分项 `groups` 同样包含 `pool`。账户×模型组合明细 `pairs`：不带参数或 `pairs=1` 时与原先相同返回全部组合；`pairs=0` 不聚合组合，`pairs` 为空数组，其余字段不变（管理页的主报告这样请求）；`pairs_account=<账户>` 或 `pairs_model=<模型>`（二选一，取值原样使用、可以为空即未分配的那一行）只返回这一行的组合，时间范围与各维度筛选与主报告相同，组合的统计与主报告里这一行的组合逐项相同，其余字段（`totals`、`buckets`、`groups`、`series`、`options` 等）为空或零值；该维度原有筛选不含这个取值时 `pairs` 为空。`pairs` 取 `0`、`1` 以外的值、两个行参数同时出现或与 `pairs=0` 同时出现时 400。各组统计（`UsageStats`）另有 `overload_paused`：状态为 `overload_paused`（模型过载刹车拒绝，没有发往上游）的请求数，同时计入 `failed`；汇总键本来就含状态，不需要迁移 |
| `GET /api/usage/records`、`records.csv` | 200 | `{"items":[UsageRecord,...],"next_cursor"?}` 或带 BOM 的 UTF-8 CSV；另接受 `status`、`q`（请求 ID、错误或回复指纹）、`cursor`、`limit`（1 到 200）与 `extra=1`（只要由补充池服务的请求，其他取值等于不带；补充池附表还不存在时为空）；记录与 CSV 带 `pool`（`normal`、`pro` 或 `ultra`，按入口），记录另有可选的 `extra`（由补充池服务时为 `true`，CSV 的列不变） |
| `GET /api/requests/{id}/body` | 200 / 404 | `RequestBody`；只在 `REQUEST_BODY_LOG=true` 时保存 |
| `GET /api/vault?since=<revision>` | 200 | `VaultView`；`since` 等于当前 `revision` 时只回 `{"revision":…,"unchanged":true}` |
| `POST /api/vault/profiles/import` | 200 | `ProfileImportResult`；请求 `{"dry_run":bool,"mode":"merge"\|"fill_empty","sources":[{"name","text"}],"base_revision"?,"expect_overwrites"?,"acknowledge_suspect"?:bool}`，预览与确认同一接口 |
| `POST /api/vault/profiles/update` | 200 | `{"profile":VaultProfile,"created":bool,"changed":[…],"cleared"?:[…],"revision"}`；请求 `{"email","password"?,"recovery_email"?,"totp"?,"note"?,"clear"?:[…]}`，空串等于没给，不存在则新建 |
| `POST /api/vault/profiles/delete` | 200 | `{"deleted":N,"missing":N,"revision"}`；请求 `{"emails":[…]}`（去重后 ≤ 20 000），删除前存快照 |
| `POST /api/vault/profiles/reveal` | 200 / 404 / 409 | `ProfileSecret`；请求 `{"email","fields"?:["password","recovery_email","totp","note","totp_code","line"]}`（缺省为全部）；资料不存在 404 `vault_not_found`；`fields` 只有 `totp_code` 时没有 2FA 404 `vault_totp_missing`、算不出码 409 `vault_totp_invalid`，其他组合只给 `totp_code_error`；`Cache-Control: no-store`、`Pragma: no-cache` |
| `POST /api/vault/profiles/export` | 200 | `ProfileExport`；请求 `{"emails":[…]}`（≤ 20 000，按请求顺序）或 `{"all":true}`（按邮箱排序），可加 `"include_note":true`；从不 404，不存在的列进 `missing`；`no-store` + `Pragma: no-cache` |
| `POST /api/vault/families/import` | 200 | `FamilyImportResult`；请求 `{"dry_run":bool,"text","mode":"blocks"\|"lines","base_revision"?,"acknowledge_suspect"?:bool}` |
| `POST /api/vault/families` | 200 | `FamilyBlockResult`（带 `group`）；请求 `{"dry_run":bool,"primary","members":[…],"name"?,"color"?,"expires_on"?,"base_revision"?}`，规则同录入的一块；`members` 为空 400 `vault_family_empty`；`expires_on` 为到期日 `YYYY-MM-DD`（真实存在的日期、年份 2000–2100；空串等于没填），不合法 400 `vault_invalid_field`、不写盘；落到已有家庭组时与名称、颜色一样不采用，提示 `expiry_ignored` |
| `PUT /api/vault/families/{id}` | 200 | `FamilyBlockResult`；请求 `{"dry_run":bool,"rev"?,"name"?,"color"?,"primary"?,"members"?,"expires_on"?,"base_revision"?}`，`rev` 不符 409 `vault_conflict`，成员为空 400 `vault_family_empty`；`expires_on` 不带为不改、空串为清除、其余同新建（不合法 400 `vault_invalid_field`）；值与原来相同不算改动（不加 `rev`、不写盘），只改到期日时 `status` 为 `updated`、`expiry_changed:true` |
| `DELETE /api/vault/families/{id}?rev=N` | 200 | `{"dissolved":true,"members":N,"revision"}`（`members` 为主邮箱 + 成员的总人数）；`rev` 可省略，解散前存快照 |
| `POST /api/vault/start-empty` | 200 | `{"file","moved_backup"?,"revision"}`；请求 `{"file":"profiles"\|"families"}`，只在主文件缺失而有备份时可用，否则 409 `vault_conflict` |

管理 DTO 字段：

| DTO | 字段 |
| --- | --- |
| `AdminStatus` | `state`、`running`、`ready`、`version`、`active_requests`、`accounts`、`workers`、`ultra_accounts`、`ultra_workers`、`pro_accounts`、`pro_workers`（Pro 号池与 Pro 分区，`PRO_POOL=false` 时各项为 0；`workers` 只含普通分区）、可选 `pro_pool_notice`（`AdminProPoolNotice`：`.env` 与进程环境变量都没有写 `PRO_POOL`、开关按默认开启且有 Pro 号池账户时返回：`pro_accounts`、`source`（升级前 Pro 账户所在、建议从中分出 Pro 容量的分区：保存的 `ULTRA_INCLUDE_PRO` 为 `true` 时为 `ultra`，否则为 `normal`）、`pro_available`、`normal_available`、`ultra_available`、当前的 `warm_worker_limit`、`max_active_workers`、`ultra_warm_worker_limit`、`ultra_max_active_workers`、`pro_warm_worker_limit`、`pro_max_active_workers` 与按 Pro 可用账户占它与来源分区可用账户之和的比例得出的 `suggested_pro_warm_worker_limit`、`suggested_pro_max_active_workers`、`suggested_warm_worker_limit`、`suggested_max_active_workers`、`suggested_ultra_warm_worker_limit`、`suggested_ultra_max_active_workers`，不是来源的分区建议值与当前值相同）、可选 `primary_supply`（`AdminPrimarySupply` 数组，`PRIMARY_MODELS` 与 `ULTRA_PRIMARY_MODELS` 的每个模型各一项，同一模型在两份列表里时有两项；两份列表都为空、服务未运行或还没统计过时省略）；服务运行时另有 `egress`（`AdminEgress` 数组，出口的限流判定与限速：出口不超过 16 个时全部列出、含正常的，否则只列出判定成立或已撤销的、正常的不列出，这时全部正常则省略）、`egress_summary`（`AdminEgressSummary`，全部出口的汇总计数）、`catalog_sync`（`AdminCatalogSync`，模型目录缓存与后台同步）、`auth_recheck`（`AdminAuthRecheck`，登录复核）；可选 `auth_records`（`AdminAuthRecords`，需要登录记录与后台浏览器复核：服务停止时同样返回，没有记录、最近一小时也没有复核结论时省略）；`bad_accounts` 为现在标为坏号（连续裸限流、期间没有成功）、移出预热、扩容与替补候选的账号数；可选 `proxy_pool`（`AdminProxyPool`：`PROXY_POOL_MODE` 不为 `off`，或关闭后仍有浏览器在用旧出口时返回）；可选 `build_channel`（`AdminBuildChannel`：服务运行且 `UPSTREAM_CHANNELS` 启用了 Build 时返回，见“Build 代理”一节）；可选 `balanced`（`AdminBalanced`：`ROUTING_STRATEGY=balanced` 且服务运行、已统计过一次时返回，关闭或服务停止时省略，见 README“平均调用”一节）；可选 `transition`（正在进行的启动或停止步骤：启动为 `prepare_catalog`、`wait_catalog`、`start_prewarm`，停止为 `cancel_requests`、`wait_catalog_stop`、`close_workers`、`flush_writes`，启动失败的清理同样经过后三个；没有步骤时省略）与 `transition_since`（进入该步骤的服务端时刻，RFC 3339）；`time`（生成这份状态的服务端时刻，RFC 3339，总有，管理页据此按服务端时钟换算步骤的已用时间；管理事件流的状态推送按连接去重，比较时不含它，生成时刻早于已发出那份的不再发出）；`extra_pool`（`AdminExtraPool`，补充池，`EXTRA_POOL=false` 且没有补充池 Worker 时省略）；可选 `model_overload`（`AdminModelOverload`：模型过载快速失败与刹车，`OVERLOAD_RETRY` 与 `OVERLOAD_PAUSE` 都为 0 或服务未运行时省略）；可选 `quota_probe`（`AdminQuotaProbe`：额度试探在学习期或暂停中的“号池 × 模型”；`QUOTA_PROBE_LIMIT=0`、服务未运行或没有这样的键时省略） |
| `AdminBalanced` | 平均调用的概况，`keepWarm` 约每 30 秒统计一次并缓存，状态请求只读缓存：`quota_day`（当前太平洋时间额度日，如 `2026-11-18`；每日限额在太平洋时间零点恢复）、`gap`（轮换门槛，驻留号比接替它的备用号多发这么多次才换下，现为 50）、`normal`、`ultra`（`AdminBalancedPartition`，普通与 Ultra 分区各一份）、可选 `pro`（Pro 分区，只在 Pro 号池有可调度账号时返回）、`rotations_1h`、`rotations_today`（最近 1 小时与本额度日完成的轮换数：旧号已关闭的才算，全部分区合计，进行中、取消或失败的不计）。“今日发送数”为本进程在当前额度日里真正发往上游的生成请求数（每次发送都计，含换号重试、401 续签后的重放、`long-` 续写的每一轮与重新生成；Live、Veo、`countTokens` 与文件操作不计），与用量报告按服务器本地日、每个请求一行的口径不同 |
| `AdminBalancedPartition` | `accounts`（分区号池内启用、且不是不可调度的账号数：需要验证账号的整户暂停、需要登录、组织停用等不算）、`used`（其中今天发送过的账号数）、`min`、`median`、`p90`、`max`（这些账号今日发送数的最少、中位（下中位）、p90 与最多，就近取秩；没有账号时都为 0）、`rotating`（进行中的轮换数：还没开始的、先启后停等接替就绪的与旧号只等手上请求跑完的都算）、可选 `paused_reason`（最近一次判断里轮换暂停的原因，没有暂停时省略，取值如 `出口限流中`、`有冷却占位或不可调度的 Worker 等着淘汰`、`替补没有启动，暂停 5 分钟`、`分区内没有可接替的备用号`、`没有多余的排空名额，在跑的号都在忙`、`备用号能服务的主用或热门模型比在跑的号少`） |
| `AdminBuildChannel` | `paused`（Build 生成全局暂停）、可选 `since`（全局暂停开始时间）、可选 `next_probe`（下次放行试探的时间）、可选 `probing`（试探进行中）、`paused_accounts`（不在全局暂停时为按账号暂停中的账号数，到期等待试探的不算；全局暂停时所有账号都不走 Build、各账号也不单独试探，为遇到过 PROXY_GENERATION_DISABLED、还记着的全部账号数，含各自暂停已到期的）、可选 `awaiting_probe`（不在全局暂停时按账号暂停已到期、等它在 Build 上的下一次结果的账号数；全局暂停时为 0，没有时省略）；`since`、`next_probe` 只在全局暂停时输出（`omitzero`，不暂停时没有这两个字段）；进程内状态，服务重启后从头判定 |
| `AdminModelOverload` | `retry`、`pause`（生效的 `OVERLOAD_RETRY` 与 `OVERLOAD_PAUSE`，后者为时长文本）、可选 `max_pause`（试探失败翻倍到最高第 3 级时的暂停，`OVERLOAD_PAUSE=0` 时省略）、可选 `keys`（`AdminModelOverloadKey` 数组：刹车中与只收紧时过载中的“分区 × 模型”，按开始时刻排，最多 20 个，没有时省略）、`hour`（`AdminModelOverloadHour`，最近一小时的计数）。只放状态变化时才改变的字段（不放剩余时间，管理页按 `until` 与状态的 `time` 换算），管理事件流的状态推送按内容去重：刹车成立、延长、解除与设置变化时推送，没有变化时不重发 |
| `AdminModelOverloadKey` | `partition`（`normal`、`ultra` 或 `pro`：尝试所用账号的家分区，补充池借来的账号记在它自己的分区）、`model`（目录模型 ID）、`state`（`paused` 暂停中，含已到期、等下一个请求试探；`probing` 试探中；`hot` 为 `OVERLOAD_PAUSE=0` 时过载比例高、只收紧换号）、`since`（这一段开始的时刻）、可选 `until`（暂停的恢复时刻，试探中为这一段暂停的到期时刻；`hot` 没有）、`level`（级别，暂停为 `OVERLOAD_PAUSE × 2^级别`，最高 3）、`rejected`（这一段被刹车挡下、没有发往上游的这个模型的请求数，含按 `MODEL_FALLBACKS` 改用过来的目标模型请求）、`probes`（这一段的试探次数）。`hot` 的键 10 分钟没有过载或成功的尝试即退出、不再列出；`paused` 过了 `until` 仍列出时为已到期、等下一个请求试探（状态没有变化不重推，页面按服务端时钟自己判断） |
| `AdminModelOverloadHour` | `trips`（成立次数：进入暂停或收紧，试探失败延长不算）、`rejected`（以刹车拒绝结束的请求数，与账本 `overload_paused` 同口径）、`fast_failed`（以过载快速失败结束的请求数）、`exhausted`（以换号用尽仍过载结束的请求数）。三项都按请求最终的结束计、每个请求最多计一次：改用其他模型时目标模型被刹车挡下、过载快速失败或换号用尽仍过载的都不算，那个请求按源模型的错误结束 |
| `AdminQuotaProbe` | `limit`（生效的 `QUOTA_PROBE_LIMIT`）、`keys`（`AdminQuotaProbeKey` 数组：额度试探在学习期或暂停中的“请求号池 × 模型”，按进入学习期的时刻、请求范围、模型排，最多 20 个）。只放状态变化时才改变的字段（不放剩余时间，管理页按 `until` 与状态的 `time` 换算），管理事件流的状态推送按内容去重：进入、退出学习期、暂停、解除时推送，没有变化时不重发 |
| `AdminQuotaProbeKey` | `pool`（`normal` 为默认地址、`pro`、`ultra`：按请求入口，与用量账本的 `pool` 同口径）、`scope`（请求范围：`normal`、`normal_ultra`、`all`（默认地址按 `ULTRA_EXCLUSIVE`、`PRO_POOL`）、`pro`、`ultra`；热更新这两项后旧范围的键在退出前（最长学习期 10 分钟，或暂停加 10 分钟空闲）与新范围的键可能同时列出，`pool` 相同、`scope` 不同）、`model`、`state`（`learning` 学习期；`paused` 暂停中，含已到期、等下一个请求试探；`probing` 试探中）、`since`（进入学习期的时刻）、可选 `until`（学习期结束或暂停到期的时刻）、`level`（暂停级别，暂停为 2 分钟 × 2^级别、最长 30 分钟）、`streak`（冷启动的账号连续每日额度用完的次数）、`inflight`（在途的试探）、`blocked`（本段即进入学习期以来被挡下冷启动的选号数，每次选号最多一次） |
| `AdminAccountCounts` | `total`、`ready`、`busy`、`cooldown`、`auth_required`、`org_disabled`（所属组织停用了 AI Studio 的启用账户），`accounts` 另有 `auth_required_10m`（最近 10 分钟新被标为需要登录的账户数）；`accounts` 为全部账户，`ultra_accounts` 只含 Ultra 号池成员（`ULTRA_INCLUDE_PRO=true` 时含权益为 Pro 的账户） |
| `AdminAuthRecords` | `login`、`parked`（需要重新登录与停放的疑似的记录数：`parked` 为种类是 `suspect` 的记录）、`parked_auth_required`（`parked` 里本次运行内仍是需要登录的：接口证据、确认身份页、同一出口成批在本次运行内照旧 `auth_required`、不可调度，重启后才停放）、`parked_disabled`（`parked` 里停用的账户：不参与调度，启用后才停放；其余为停放，启用、不是需要登录，冷启动与选号排最后）、`restored_login`、`restored_parked`（其中重启前已判定的：记录时间早于本代生成服务按记录恢复的时刻）、`review_due`（复核时间已到的记录数，含停用、组织停用的账户：它们不复核）、`review_due_blocked`（其中账户此刻不可调度、原因是需要登录的：复核排在前面，每 4 个名额里留 1 个给就绪的停放记录）、`review_running`（进行中的后台复核）、可选 `next_round`（下一轮复核的时间；生成服务进入运行不满 10 分钟时为第一轮最早开始的时间，满了还在等首轮预热时省略）、可选 `pause_reason`（满 10 分钟后仍在等首轮预热时为 `等首轮预热`，或 `出口限流`）、最近一小时的复核结论 `recovered_1h`（浏览器能登录、已清除记录）、`login_page_1h`（仍停在 Google 登录页）、`challenge_1h`（确认身份页）、`still_api_1h`（浏览器已登录、写回 Cookie 后接口仍 401）、可选 `org_disabled_1h`（组织停用：会话有效，清除记录、照常进入组织停用状态）、`failed_1h`（出错）、`skipped_1h`（推后：正在启动、出口限流、固定端口暂停、账户忙、账户被其他进程占用等）；复核的规则见 [logging.md](logging.md#需要登录记录与重启) |
| `AdminAuthRecord` | `kind`（`login` 需要重新登录：浏览器停在 Google 登录页，重启后仍不调度；`suspect` 停放的疑似：重启后仍就绪，只在没有其他账户可用时才启动）、`basis`（`login_page`、`challenge_page`、`batch`、`api`、`legacy`）、`evidence`（`browser`、`api`、`legacy`）、`source`（最近一次标记的来源，中文：启动、管理验证、生成、流内、续签重放、目录同步、其他请求、后台复核、旧版本目录缓存）、可选 `page`（浏览器证据的页面 host+path，不含查询参数）、`at`、`first_at`、`count`、可选 `restored`（重启前已判定）、可选 `review_at`（下一次后台复核）、可选 `reviews`、可选 `message`（最近一次的原文，已打码、截短） |
| `AdminAuthRecheck` | `suspects`（疑似登录失效、等待复核的账户）、`queued`（本轮还没复核的需要登录账户）、`running`、`cleared_1h`（疑似复核通过）、`confirmed_1h`（疑似复核仍是 401、已标需要登录）、`recovered_1h`（需要登录账户复核通过、已恢复）、`still_invalid_1h`、`skipped_1h`（账户忙、出口限流或复核出错）、`next_round`、可选 `pause_reason`（`出口限流`） |
| `AdminWorkerCounts` | `warm`、`starting`、`target`、`max`、`occupied`、`dead`、`prewarm`、`warm_ids`、`starting_ids`；`prewarm`（`AdminPrewarmState`）为预热循环的实时状态：`active`、`inflight`、`launched`、`round_seconds`、`loop_age_seconds`、可选 `reason`，生成服务启动后首轮预热还没出结果时另有 `first_warm_pending`（还没出结果的分区 `normal`、`ultra`、`pro`，这些分区没有已就绪的 Worker 时不固定账户的请求等首轮预热的第一个 Worker，都已出结果时省略）；数量与上限只含普通分区，`warm_ids`、`starting_ids` 包含两个分区；`occupied` 为占用的槽位（含正在关闭的；排空中的 Worker 按已让出计，与调度的容量判断一致，排空期间浏览器数可以比它多）；`dead` 为 `warm` 中账号全局长时间冷却，或在热门冷却模型、所在分区的主用模型（普通分区按 `PRIMARY_MODELS`，Ultra 分区按 `ULTRA_PRIMARY_MODELS`）上长时间冷却（如每日限额）、占着名额却服务不了请求、等待淘汰的死槽位，与淘汰登记的口径一致；`draining` 为其中排空中的 Worker（不再接不固定账户的新请求，进行中的请求结束后关闭，替补已先启动）；`retiring` 为待淘汰登记数；`unschedulable` 为 `warm` 中账号已不能服务任何模型（需要登录、已停用、不可用、目录加载过却没有可初始化的模型）、等待释放的驻留 Worker；`extra_ids` 为 `warm_ids`、`starting_ids` 中计入补充池的账户（没有时省略） |
| `AdminWorkerPartition` | `warm`、`starting`、`occupied`、`dead`、`draining`、`retiring`、`unschedulable`、`target`、`warm_limit`、`max`；`ultra_workers` 为 Ultra 分区，`pro_workers` 为 Pro 分区，`target` 为常驻数与分区内可预热账户数取小，其余字段口径同 `AdminWorkerCounts` |
| `AdminEgress` | `id`（出口编号，代理键 sha256 前 12 位，管理动作用，不含代理原文）、`label`（脱敏显示：`直连`、`scheme://host:port`，带用户名时追加 `#` 与用户名 sha256 前 4 位；IP 池的会话号写在密码里时出口键带 `#会话号`，这时是“用户名#会话号”一起取 sha256 前 4 位，同一用户名的不同会话标签不同；无法解析时为 `<无法识别的代理>#` 加原文哈希）、`mode`（`normal`、`limited`、`rejected`）、`limiter`（`off`、`active`、`suspended`：限速判为无效已停止）、可选 `since`、`accounts`、`lanes`（`AdminEgressLane` 数组）、`success_1m`、`bare_429_1m`、`other_1m`、`ratio_2m`（2 分钟内裸 429 占尝试结果的比例，0–1，不含已降级账号）、可选 `ratio_entry`（判定成立时的比例）、`fresh_rejects_2m`（冷号首发被拒）、`queued`（正在按“出口限速”排队的请求）、`local_429_1m`（本地返回的 429：出口限速排队超限与出口限流换号上限，请求以它结束时计一次，再来一轮的不计）、可选 `retried`、`recovered`、`demoted`、`relaxed`（本次判定期间复试、复试后成功、按账号证据降级、判定成立时撤回逐级冷却的账号数）、可选 `retry_at`、`rejected_until`、`rejected_by`（`安全阀` 或 `管理操作`） |
| `AdminEgressSummary` | `total`（有账户、有活动或有判定记录的出口数）、`normal`、`limited`、`rejected`；IP 池开启后静态每个端口、动态每个会话各是一个出口，出口多于 16 个时 `egress` 只列出 `limited` 与 `rejected` 的 |
| `AdminEgressLane` | `lane`（`normal` 或 `ultra`：Ultra 分区的账户单独一条令牌桶，Pro 分区与普通分区共用 `normal`）、`accounts`、`limit_rpm`（0 为不限）、可选 `burst`、`sent_1m`、`primary_sent_1m`、`other_sent_1m`（经租约发出的非生成 RPC，只计数）、`pending`（已取得生成租约、还没发出的预占）、`cold_starting`（闸门放行、正在启动的冷启动）、`cold_started_1m`、`refill_deferred_1m`（最近一分钟因补位并发已满被推迟的补位） |
| `AdminCatalogSync` | `cached`（有目录的账户，含来自磁盘的）、`from_disk`（本代运行时启动时从磁盘恢复的账户）、`missing`（启用、就绪却没有目录）、`expired`（超过有效期、等待刷新）、`auth_suspects`（沿用原字段名，为停放的疑似账户数：重启前判定需要登录、证据只够停放，冷启动与选号排最后；只算启用、此刻不是需要登录的，本次运行内按接口证据等标为需要登录、重启后才停放的与停用的不算）、`queued`、`running`、可选 `paused_until`、`pause_reason`（`上游 429`、`出口连不通` 或 `出口限流`：前两者为全局暂停，`paused_until` 为暂停到，原因为设下这次暂停的那次失败；`出口限流` 为该出口的账户推后）、`synced_1h`、`failed_1h`、`rate_limited_1h`（上游 429 与协议错误码 8）、`unreachable_1h`（连不上出口：拨号或代理握手失败；旧版本没有这个字段，这类失败计在 `rate_limited_1h`）、`skipped_busy_1h`（账户有进行中的请求、推后刷新的次数） |
| `AdminPrimarySupply` | `model`、`warm`、`standby`、`cooling`、可选 `standby_capped`、可选 `pool`；一个主用模型在所属分区的可用供给：`PRIMARY_MODELS` 的条目统计普通分区，`pool` 省略；`ULTRA_PRIMARY_MODELS` 的条目 `pool` 为 `ultra`，只统计 Ultra 分区的驻留 Worker 与 Ultra 号池的账号（`PRO_POOL=false`、`ULTRA_INCLUDE_PRO=true` 时含 Pro 账户）；`PRO_POOL=true` 时同一份列表另有 `pool` 为 `pro` 的条目，只统计 Pro 分区与 Pro 号池（跳过权益规则不让 Pro 用的模型，如 `gemini-4-carbon`）。供给由 `keepWarm` 约每 30 秒统计一次并缓存（任一份主用模型列表变化或 `ULTRA_INCLUDE_PRO` 切换后的下一个周期立即重新统计，约 5 秒内），状态请求只读缓存。`warm` 为能服务它的驻留 Worker（是该模型的候选、对它没有冷却、不在排空中），`standby` 为能服务它的空闲备用账号（没有驻留 Worker、不在启动中、空闲、对它没有冷却），最多统计 1000 个，达到上限时 `standby_capped` 为 `true`；`cooling` 总是输出，为对它冷却中的驻留 Worker（不在排空中、是该模型的候选，但所有支持的启用通道都在冷却，含剩余不到 2 分钟的短冷却，与调度分类口径一致），这些 Worker 既不计入 `warm` 也不计入 `standby`，驻留 Worker 大多在这里时，主用模型的请求只能等冷却到期或换上新号；模型在号池里找不到时各项都为 0。`standby` 为 0 表示没有还能服务该模型的空闲账号，多半是当天额度已用完（太平洋时间零点重置） |
| `AdminQuotaOverview` | `running`（生成服务是否在运行）、可选 `generated_at`（统计时刻）、可选 `daily_reset`（下一次每日限额恢复，太平洋时间零点）、`pools`（`AdminQuotaOverviewPool` 数组，从不为 `null`；号池按 `normal`、`pro`、`ultra`，没有行的号池不出现）。还没有统计结果时两个时刻省略。时间都是 UTC（RFC 3339，`Z` 结尾）。只列出调度候选索引里已有规范候选集的模型：主用模型（`primary_supply` 每 30 秒统计时建立）、最近被请求过的模型，以及预热分类过的模型（生成服务启动的首轮预热与 keepWarm 补齐驻留 Worker 时，驻留 Worker 少于预热目标的分区按规范选择把启用账户目录里的每个对话模型（`generateContent`、`chat_model`、权益允许）分类一次，没被请求过的也列出，所以启动后普通号池通常每个目录对话模型一行）；降级防护（只用 Playground 选号）与只走 Build 的请求本身不建立规范的候选集，这些模型只在同时属于上面三种之一时列出。某个号池里没有候选账号的模型（这个号池里的账号都需要登录、停用、组织停用，或模型不在它们的目录里）不在该号池下列出，`total` 不会为 0；一个号池都没有时 `pools` 为空数组。候选索引重建后（删除账户、上游通道或号池划分规则变化、Build 生成自动暂停与恢复、权益规则、模型目录恢复、补充池、没有候选的复查），主用模型在下一次供给统计时回来，其他模型在再被请求或下一次预热分类之前最多 10 分钟内沿用上一次的数字并带 `as_of`；号池划分规则变化时不沿用。统计按调度增量维护的候选集：账户自身的变化立即反映，Build 通道依赖其他账户 Playground 目录的部分在该模型下一次被请求或预热分类时更新（主用模型每 30 秒）。统计一次持有账户池锁一次，扫描已有的候选集，不新建、不重建候选集 |
| `AdminQuotaOverviewPool` | `pool`（账户所在号池即分区：`normal`、`pro`、`ultra`；不是请求入口，`ULTRA_EXCLUSIVE=false` 时默认地址的请求同时用普通与 Ultra 号池的账户，与用量账本按请求入口统计的 `pool` 不同）、`models`（`AdminQuotaOverviewModel` 数组，按模型 ID 排） |
| `AdminQuotaOverviewModel` | `model`、`total`、`available`、`cooling`、`exhausted`、`forbidden`、`other`、可选 `recover_at`、`cooling_until`、`exhausted_until`、`as_of`。只计候选账号：启用、就绪、在这个号池里、至少一个启用的通道支持该模型；需要登录、组织停用、IP 池端口暂停与停用的账号不计。`total` 为其余五项之和；`available` 为没有冷却的（含正在忙、每分钟请求已满与出口限流中的）；`cooling` 为分钟限额与限流（含连续限流逐级、出口限流短冷却、按账号冷却与出口限流撤回）；`exhausted` 为当天的每日限额（含与另一通道共用额度的同步冷却）；`forbidden` 为 403 无权限与需要验证账号（单模型 403、多模型连续 403 自动暂停、整户与单个模型的需要验证）；`other` 为其他（疑似登录失效等待复核、暂时故障的 30 秒冷却等）。类别按决定账户恢复时间的那一条冷却（每个通道取全局与该模型冷却中较晚的，通道之间取较早的）。`recover_at` 为冷却中的候选最早的恢复时间（与调度的最早恢复时间同口径），`cooling_until`、`exhausted_until` 为冷却、用尽两类各自最早的恢复时间，没有时省略；`as_of` 只在沿用上一次统计的行上，为这一行数字的统计时刻 |
| `AdminAccount` | `id`、`label`、`enabled`、`state`、`proxy`、`locale`、`timezone`、`models`、`benefit_tier`、`benefit_tier_known`、`pool`（`ultra`、`pro` 或 `normal`，账户当前所属的号池，即成员关系：`PRO_POOL=true` 时 Pro 账户为 `pro`，`PRO_POOL=false`、`ULTRA_INCLUDE_PRO=true` 时为 `ultra`）、`message`、可选 `proxy_pool_slot`（账户没有自己的代理时 IP 池分给它的端口号或会话号）、可选 `proxy_pool_active`（有浏览器正在用这个出口）、可选 `proxy_pool_pinned`（IP 池开启、账户代理与当前生效的 `PROXY` 规范值相同，因此不用 IP 池；与 `AdminProxyPool.pinned_default`、`POST /api/accounts/proxy/follow-default` 同一份判断，保存了新的 `PROXY` 但还没重启生成服务时仍按旧值）、可选 `org_disabled`（账户所属组织停用了 AI Studio，不区分是否启用：启用账户的 `state` 为 `org_disabled`，停用账户的 `state` 仍为 `disabled`、`message` 在停用原因后接上 `AI Studio 已被账号所属组织停用`；服务受限、年龄或资格、Workspace 未开放同样为 `true`，`message` 接上对应的原因）、可选 `restriction`（`org_disabled` 为真时的原因种类：`org_disabled` 组织停用、`service_restricted` Google 限制了该账号、`age_requirement` 年龄或使用资格、`workspace_disabled` 所属 Workspace 没有开放 AI Studio；没有标记时省略）、可选 `transition`（管理页启停之后的后台收尾阶段：`draining` 为已停用、等进行中的请求与账户上的其他操作（登录、验证、目录同步、Worker 启动等）结束后关闭 Worker，`closing` 为已停用、已没有要等的请求与独占操作，正在关闭 Worker，`syncing` 为已启用、合并模型目录或同步一次目录；没有收尾时省略）与 `active_requests`（收尾期间账户上进行中的请求数，独占操作不计入，只在有 `transition` 时出现；`draining` 而没有这个字段时在等独占操作结束）、可选 `device_bound_session`（认证文件是设备绑定会话、复制出来约 2 小时后失效：带 `__Secure-1PSIDRTS`，且本平台不能用 Chrome 续签材料原地续签，即没有续签材料或不是 Windows；与启动、导入时那行“设备绑定会话”WARN 同一口径。两项判断在账户池构建状态时算出，有没有续签材料按认证扩展缓存在账户上，列表轮询不重复解析；不是时省略，管理页在账户行状态下方显示“2 小时内失效”）；`benefit_tier` 始终是账户的真实权益，并入 Ultra 号池的 Pro 账户仍为 `Pro`。`POST /api/accounts/{id}/verify` 的返回另带 `authenticated`（浏览器已登录且接口复核通过才为 `true`）与 `verify_reason`（未通过的原因：浏览器判定未登录时带跳转到的登录页 host+path，接口复核 401 时为 `浏览器已登录，但接口认证失败：Cookie 可能已被 Google 作废，需要重新登录`，遇到组织停用时为 `AI Studio 已被账号所属组织停用`，同时 `org_disabled` 为 `true`；服务受限、年龄或资格、Workspace 未开放时为对应的原因，`org_disabled` 同样为 `true`、另带 `restriction`）；停用账户的 `state` 始终是 `disabled`，验证结果看 `authenticated`、是否组织停用看 `org_disabled`；账户列表不随 Worker 启停推送，两个 IP 池字段可能晚于实际，实时端口看 `AdminProxyPool.assignments`；可选 `proxy_pool_fixed_port`（IP 池固定分配生效（静态 IP、`PROXY_POOL_FIXED=true`）时账户的固定端口，只有端口号；没有自己代理、分到段内端口的账户才有，pinned 为 0 时也有）；固定端口暂停使用（冷却中或被其他进程占用）的就绪账户 `state` 为 `proxy_paused`、`message` 为原因（只含端口号与固定文案；冷却带恢复时间，被其他进程占用不带时间），不参与调度（端口暂停与恢复、固定分配开启与关闭、端口段变化改了分配表、换代理商时账户列表随即合并推送一次，约 1 秒内），需要登录、组织停用、停用、不可用优先（`AdminAccountCounts` 不单列，只计入 `total`）；可选 `extra`：`worker`（Worker 计入补充池，含启动中）或 `member`（补充池成员，Worker 驻留在主分区或没有 Worker），按最近一次对账的成员缓存，补充池关闭且没有补充池 Worker 时省略；可选 `auth_record`（`AdminAuthRecord`，账户的需要登录记录；没有记录时省略：需要重新登录的账户 `state` 为 `auth_required`，停放的疑似 `state` 照常为就绪等；`kind` 为 `suspect` 而 `state` 为 `auth_required` 的是本次运行内按接口证据、确认身份页、同一出口成批标为需要登录的账户，本次运行内照旧不可调度，重启后才停放；`state` 为 `disabled` 的停用账户不参与调度，启用后才停放） |
| `AdminExtraPool` | `enabled`、`mode`（`share` 或 `overflow`）、`default_paid`、`include_ultra`、`members`（最近一次对账按进入口径的成员数，含已有 Worker 的）、`free`（含 Plus 与权益尚未读取的）、`pro`、`ultra`、`cold_members`（没有 Worker、也不在启动中的成员）、`lendable`（仍是成员、可以借出的补充池 Worker）、`returning`（已不是成员、等待归还或释放的补充池 Worker）、`borrows`（本进程借出次数）、`workers`（`AdminWorkerPartition`：补充池 Worker 的计数，`target` 为常驻数与成员数取小，`dead`、`draining`、`retiring` 恒为 0）；对账约每 5 秒一次，状态请求只读缓存、不分类账户 |
| `AdminProxyPool` | `mode`（`off`、`static`、`dynamic`）、可选 `endpoint`（脱敏的 `scheme://host`，不含端口、账号密码与会话号）、可选 `port_start`、`port_end`、`total`（静态的端口数，动态为 0）、`in_use`（静态为有浏览器占用的端口，动态为有浏览器在用的会话）、`leases`（池分配的活动租约：Worker 与登录、验证）、`capacity`（可能同时运行的浏览器数 Σ(峰值 + 排空上限)，不含登录与验证）、`shared`（被两个及以上账号同时占用的端口）、`cooling`、`external`（账户固定代理或 `PROXY` 指向、或被其他进程锁住、不再分配的端口）、`stale`（改配置前分出、浏览器还没关闭的出口）、`unpooled`（IP 池开启时仍走 `PROXY` 的 Worker）、`orphaned`（账户已删除、浏览器关闭失败仍占着的租约）、`pinned_default`（账户代理与 `PROXY` 规范值相同、因此不用 IP 池的账户数）、可选 `rotations`（动态换会话次数）、`affinity_hits`、`affinity_misses`（本次运行回到上次端口的次数与没能回到的次数）、可选 `cooling_ports`（`{port,until,level}`，最多 20 个，按恢复时间）、可选 `hot_ports`（`{port,rate_limited,accounts}`，最近 10 分钟裸 429 最多的 5 个端口）、可选 `assignments`（`{account_id,slot,kind}`：活动的池租约，`kind` 为 `worker` 或 `login`（登录、验证、导入），新账户登录中还没有账户 ID 时 `account_id` 为空）、可选 `check`（最近一次“检查全部端口”：`running`、`started_at`、可选 `finished_at`、`total`、`done`、`ok`、`distinct_ips`、可选 `duplicates`（`{ip,ports}`，出口 IP 相同的端口组，最多 20 组）、可选 `failed`（`{port,error}`，最多 50 个，错误已脱敏）、可选 `unchecked` 与 `unchecked_from`（5 分钟到时还没有结论的端口数与其中最小的端口，不计入 `done`、不算失败；都检查完时不出现））、可选 `relay_limit`（本机代理中转的进程连接上限）、可选 `fixed`（`AdminProxyPoolFixed`：固定分配开启且模式不为 `off` 时才有，见下文“IP 池固定分配”）。不含账号密码与用户名 |
| `AdminProxyPoolFixed` | `mode`（`static` 或 `dynamic`）、可选 `since`（首次分配的时刻）；静态：可选 `ports`（参与分配的端口数：段内、没有停用的）、`accounts`（分配表里的账户数）、`min_per_port`、`max_per_port`（参与分配的端口上的最少、最多账户数）、可选 `empty`（没有账户的端口）、`stray`（分配表里已不在账户池的账户，保留位置；服务停止时不算，正在新增、还没进账户池与还有活动租约的不算）、`unassigned`（走 IP 池却没有分到段内端口的账户，正常为 0）、`reserved`（登录、导入中预留的位置）、`transitional`（运行中、还不在固定端口上的 Worker）、`external_ports`（有固定账户、同时被账户固定代理或 `PROXY` 指向的端口）、`excluded`（“换 IP”后停用的端口，升序，最多 50 个；有 `auto` 时不含自动换过的端口，它们在 `auto.replaced` 里）、`excluded_total`、`paused_ports`、`paused_accounts`（暂停使用的端口与其上的账户数）、可选 `paused`（`{port,reason,until,accounts}`，最多 50 个，按恢复时间、端口；`reason` 为 `cooling_upstream`、`cooling_rate_limited`、`cooling`（规则未知，如重启后读回）或 `locked_elsewhere`，`until` 为冷却恢复时间或下次检查时间；可选 `auto`：这个端口为什么没有自动换 IP，`halted`（坏 IP 过多、已停止自动换）或 `no_target`（当时没有可挪的端口），只在 `PROXY_POOL_FIXED_AUTO_REPLACE` 大于 0 时有）；动态：`accounts` 为走 IP 池的账户数，其余为 0。可选 `auto`（`AdminProxyPoolFixedAuto`，`PROXY_POOL_FIXED_AUTO_REPLACE` 大于 0 时才有；为 0 时整个状态与没有这项设置时相同）：`limit`（设置值）、`window_minutes`（30）、`recent`（30 分钟内坏掉的端口或会话数，含没有换的；同一端口、同一会话只算一个，账户换了会话后新会话再坏另算一个）、`halted`（坏得太多已停止自动换）、可选 `halted_at`、`halted_count`（停止时窗口内的个数）、`halted_reason`（`limit`：窗口内超过上限；`half`：静态下再自动换会让能用的端口不到一半，被其他进程占用的端口不计入；`chain`：换过的新 IP 或账户自动换出的新会话 30 分钟内又坏了；`accounts`：30 分钟内 IP 或会话坏掉的账户超过走 IP 池的账户的一半；旧版只有前两种）、`skipped`（停止之后又坏、按暂停处理的个数，不含触发停止的那一个）、可选 `replaced`（静态：自动换过、仍停用的端口 `{port,at,rule,moved}`，`rule` 为 `upstream` 或 `rate_limited`，最多 50 个，新到旧）与 `replaced_total`、可选 `stuck`（动态：会话连不通、没有自动换的账户 `{account_id,session,since}`，最多 50 个，按开始时间）与 `stuck_total`。只有端口号、会话号、账户 ID 与计数，不含地址 |
| `AccountCreateInput` | `proxy`、`locale`、`timezone` |
| `AccountInput` | `label`、`enabled`、`proxy`、`locale`、`timezone` |
| `ChromeImportProfile` | `id`、`profile`、`display_name`、`email`、`locale`、可选 `existing`（邮箱已是号池里的账户：导入时就地重新导入）、可选 `state`（该账户当前的状态） |
| `ChromeImportFailure` | `id`（Chrome 账号 ID）、`email`（账户邮箱）、可选 `code`（`account_busy`、`invalid_account` 等）、`message`：没有就地重新导入的已有账户 |
| `ChromeImportInput` | `account_ids`、`proxy`、`locale`、`timezone` |
| `BulkEnableInput` | `account_ids`、`all_disabled`（为 `true` 时启用全部停用账户，忽略 `account_ids`） |
| `BulkEnableResult` | `enabled`（本次启用数）、`skipped`（原本已启用数）、`failed`（`{id,code,message}` 数组，`code` 为 `account_busy`、`account_not_found` 等）、`remaining`（超过单次上限 1000、本次没有处理的停用账户数） |
| `BulkDeleteInput` | `account_ids`（必填；去掉首尾空白、去重，没有账户时返回 400） |
| `BulkDeleteResult` | `deleted`（本次删除数）、`missing`（号池里已经没有的账户数，已删除或从未载入，同时清除它的 403 记录，不算失败）、`failed`（`{id,code,message}` 数组，`code` 为 `account_busy`（等不到账户空闲）或其他错误码）、`remaining`（号池里还有、超过单次上限 500 本次没有处理的账户数；已经没有的账户计入 `missing`，不计入这里） |
| `AdminCooldown` | `account_id`、`account_label`、`model_id`、`until`、可选 `reason` |
| `AdminAccountsDelta` | 增量事件 `accounts_delta` 的 `data`：`base`（起点版本号）、`total`（新列表的账户数）、`accounts`（变了的账户，每项是整个 `AdminAccount`、含 `auth_record`，页面按账户整条替换；含新增与挪了位置的，按新列表的顺序）、`indexes`（这些账户在新列表里的下标，从小到大，与 `accounts` 一一对应）、`removed`（删掉的账户 ID，按字典序）；三个数组总有，没有时为 `[]` |
| `AdminCooldownsDelta` | 增量事件 `cooldowns_delta` 的 `data`：`base`、`total`（新列表的冷却条数）、`accounts`（冷却有变化的账户 ID，按字典序，含冷却全部清空的）、`cooldowns`（这些账户现在的全部冷却，按新列表的顺序）、`indexes`（这些冷却在新列表里的下标，从小到大）；三个数组总有 |
| `AdminPermissionDenied` | `id`、`label`、`models`、`count`（各模型次数之和）、`first_at`、`last_at`；`models` 每项为 `model`、`channels`（返回过 403、之后还没有成功过的通道）、`count`、`first_at`、`last_at`、可选 `message`（上游原文，最多 300 字符） |
| `AdminRequest` | `id`、`model`、`account_id`、`account_label`、`state`、`started_at`、可选 `channel`、`pool`（`/ultra` 请求为 `ultra`，`/pro` 请求为 `pro`）；可选 `extra`（这次或最后一次尝试的租约借自补充池时为 `true`） |
| `AdminLog` | `time`、`level`、`source`、`message`、`event`；请求事件携带 `request`，包含 `id`、`state`（另有 `overload_paused`：被模型过载刹车拒绝、没有发往上游的 503）、HTTP `status`、`model`、`path`（`/ultra`、`/pro` 请求带前缀）、`pool`（`/ultra` 请求为 `ultra`，`/pro` 请求为 `pro`）、`duration_ms`、`tool_calls`、`usage` 与诊断字段，字段口径见 [logging.md](logging.md)；请求事件的 `request.extra` 为由补充池服务（最后一次尝试的租约借自补充池），只在为真时出现 |
| `AdminEvent` | `type`、`data` |

账号资料与家庭组的 DTO（Go 定义在 `internal/vault/types.go`，管理页 `web/src/types.ts` 同名同字段）。列表、预览与录入结果都只有打码信息；明文只在 `ProfileSecret` 与 `ProfileExport` 里：

| DTO | 字段 |
| --- | --- |
| `VaultView` | `revision`（“资料文件标记.家庭组文件标记”，标记为文件内容 sha256 的前 12 位；没有文件为 `0`，错误状态以 `e`、主文件缺失有备份以 `m` 开头）、`unchanged`、`dir`（只在内存时为空）、`persistent`、`profiles`（`VaultProfile`，按邮箱排序）、`families`（`FamilyGroup`，按 `seq` 排序）、`errors?`（`VaultFileError`）、`backups?`（`{file,bak_time?,snapshots,snapshot_latest?}`，只有时间与份数）、`limits`（导入、存储与请求上限）、`palette`（色板颜色数 12） |
| `VaultProfile` | `email`、`has_password`、`recovery_email?`、`has_totp`、`totp_last4?`、`totp_ok`（存着的 2FA 能算出验证码）、`totp_flags?`（`letters_only`：没有数字 2–7；`otpauth_params`：链接参数不是 6 位/30 秒/SHA1）、`has_note`、`created_at`、`updated_at` |
| `FamilyGroup` | `id`（`fam-` + 12 位十六进制）、`seq`（创建顺序）、`rev`（每次改动加 1）、`name?`、`color`（0–11）、`primary`、`members`（不含主邮箱，保持录入顺序）、`expires_on?`（手填的到期日 `YYYY-MM-DD`，没填时省略；文件里只在 `families.json` 版本 2 出现：有任何组填了才写版本 2，否则仍是版本 1）、`created_at`、`updated_at` |
| `VaultFileError` | `file`（`profiles`/`families`）、`code`（`vault_unreadable`）、`reason`（`read`、`json`、`version`、`invalid`、`missing_with_backup`）、`message`、`path?`、`backup?`、`backup_time?`、`backup_count?`、`snapshots?` |
| `ProfileImportResult` | `dry_run`、`mode`、`revision`（预览为当前版本，确认时作 `base_revision`；确认后为写入后的版本）、`sources`（`{name,lines}`）、`summary`（`lines`、`blank`、`comments`、`valid`、`invalid`、`new`、`updated`、`unchanged`、`duplicate_lines`、`overwrites`/`kept`（按字段 `password`、`recovery_email`、`totp`、`note`；`kept` 只在 `fill_empty` 时有，只算导入前就有值的字段，同一批前面的行写进的值不算）、`warnings`（提示码 → 行数）、`suspect`（“格式可能错位”的提示码）、`hints?`（`looks_like_family_list`）、`total_after`、`over_limit`）、`items`（每行：`source`、`line`、`email?`（无法识别时只在第 1 段是合法邮箱时给）、`status`（`new`/`update`/`unchanged`/`invalid`）、`fields?`（`password`、`recovery_email?`、`totp`、`totp_last4?`、`totp_flags?`、`note`，只有布尔与末四位）、`changes?`、`overwrites?`、`kept?`、`warnings?`、`also?`（同一邮箱的其他行）、`reason?`、`hint?`、`field?`）；空行与注释不在 `items` 里，不回显无法识别行的内容 |
| `ProfileSecret` | `email`、`password?`、`recovery_email?`、`totp?`、`note?`、`line?`（整行）、`line_format?`（`dash`/`tab`）、`line_lossy?`（重新导入不能完全还原的原因：`edge_whitespace`、`note_ambiguous`、`empty_record`、`other`）、`totp_code?`（`{code,next_code,period,remaining,server_time,flags?}`，RFC 6238：SHA1、30 秒、6 位）、`totp_code_error?`（`missing`/`invalid`） |
| `ProfileExport` | `lines`、`count`、`missing`、`tab_lines`（改用 Tab 分隔的行数）、`lossy`（`[{email,reason}]`） |
| `FamilyImportResult` | `dry_run`、`mode`、`revision`、`summary`（`blocks`、`created`、`replaced`、`primary_changed`、`unchanged`、`rejected`、`invalid`、`moved`、`removed`、`dissolved`、`warnings`、`suspect`）、`batch_warnings`（`{code:"primary_repeated"\|"email_in_blocks",email,blocks}`）、`blocks`（`FamilyBlockResult`） |
| `FamilyBlockResult` | `index`、`first_line?`、`last_line?`、`status`（`created`、`replaced`、`primary_changed`、`updated`（只改了名称、颜色或到期日）、`unchanged`、`rejected`、`invalid`）、`primary?`、`members?`、`group_id?`（预览里新建的组为临时编号 `new-1`…）、`color?`、`name?`、`added?`、`removed?`、`moved?`（`{email,from_group,from_primary}`）、`dissolved?`（被移空而自动解散的组 `{group_id,primary,name?,color,expires_on?}`，`expires_on` 为它带的到期日，随组一起删除）、`reason?`（`single_email`、`block_too_large`、`token_not_email`、`looks_like_profile`、`member_is_primary`、`primary_is_other_primary`、`limit_groups`、`ambiguous_block`）、`hint?`（`looks_like_name`）、`detail?`（`{email,group_primary,group_name,line,position}`）、`warnings?`（`over_five`、`duplicate_in_block`、`primary_in_members`、`maybe_missing_blank`、`name_ignored`、`expiry_ignored`（新建落到已有家庭组，填写的到期日不采用）、`comment_split`）、`comment_line?`、`renamed?`、`recolored?`、`expiry_changed?`（改了到期日）、`group?`（新建与编辑接口返回生效后的组，预览为预计结果）、`dry_run?`、`revision?` |

错误体为管理端通用的 `{"error":{"code","message"}}`，`message` 是固定的中文说明（不回显请求、文件内容与解析错误原文）：400 `invalid_request`、`vault_invalid_email`、`vault_invalid_field`、`vault_family_empty`；413 `vault_too_large`（请求体超过 8 MiB、来源超过 50 个、文本超过 4 MiB、非空行超过 20 000）；409 `vault_unreadable`（文件处于错误状态，含主文件缺失而有备份）、`vault_full`、`vault_conflict`、`vault_suspect_unacked`、`vault_totp_invalid`；404 `vault_not_found`、`vault_family_not_found`、`vault_totp_missing`；503 `vault_busy`（跨进程锁等待超时）；500 `vault_write_failed`；501 `vault_unsupported`。用 GET 访问只接受 POST 的路由返回 405。确认时的冲突为 409 `{"error":{"code":"vault_conflict","message":…},"preview":{…}}`，`preview` 与对应接口 dry-run 的返回同形：资料导入带了 `expect_overwrites` 而按当前内容算出的覆盖条数不同（`base_revision` 不同而覆盖条数相同时照常应用），家庭组录入、新建与编辑带的 `base_revision` 与当前家庭组文件不同；两个字段都省略（脚本直接调用）时不检查。预览里有“格式可能错位”（资料第 2 段像邮箱、像 2FA 或为空的行过多）或“可能少了空行”（家庭组）的提示时，确认请求必须带 `acknowledge_suspect:true`，否则 409 `vault_suspect_unacked`、不写盘。

`AdminAccount`、`AccountCreateInput`、`AccountInput`、`ChromeImportInput` 与 `RuntimeConfig` 的 `proxy` 字段不变：提交时接受任何支持的写法，服务端规范化后保存；读取时返回完整的规范值（含账号密码），只在管理页前端掩码显示。

`AdminStatus.state` 为 `STOPPED`、`LAUNCHING` 或 `RUNNING`；停止期间 `state` 已是 `STOPPED`、`transition` 为停止步骤，启动失败的清理期间 `state` 仍为 `LAUNCHING`；`running` 只在 `RUNNING` 为 true；`ready` 要求 `RUNNING` 且至少一个账户处于 ready 或 busy；`version` 来自构建信息；`active_requests` 是当前进程请求注册表数量。`AdminAccount.message` 保存当前状态原因，`models` 是该账户实时目录 ID。`until` 与 `started_at` 使用 RFC 3339 JSON time。

Chrome 导入列表按 `Preferences.account_info` 中的 Gaia ID 与邮箱逐个列出账号，同一 Profile 可以包含多个账号，同一邮箱只列出一次。`ChromeImportProfile.id` 为 `<Profile>/<Gaia ID>`；导入读取 `token_service` 中 service 为 `AccountId-<Gaia ID>` 的凭据。管理页列表默认不勾选，并提供全选：全选只选新账号与需要重新登录（`state` 为 `auth_required`）的已有账户，状态正常的已有账户要单独勾选（就地重新导入会关闭它正在服务的 Worker、在 Google 侧新建一个会话，只为加新账号点全选时不应把它们一起重新导入）。邮箱已是号池里账户的 Chrome 账号同样列出，带 `existing: true` 与该账户的 `state`：导入时就地重新导入（对应上游 84efa78、f27c6c4），先取消它的启停收尾（结束后按原阶段重新开始），用账户自己的出口（账户代理，或 IP 池里它的端口、会话号；不登记新出口）签发 Cookie，邮箱必须与账户一致，然后在独占租约内关闭旧 Worker、只替换认证状态（Cookie 与 Chrome OAuth 续签材料），标为就绪，清除 403 无权限记录与冷却（一并清除组织停用状态）、需要登录记录与登录复核记录，再同步一次模型目录；`account.json`（启用状态、代理、语言、时区）、Camoufox 指纹、Worker 回写的 AI Studio localStorage（Chrome 导入的状态没有任何 origin，沿用原有的 `aistudio.google.com` 这一个 origin）、`runtime-state.json` 的资源绑定、冷却与模型资格都保留，`ChromeImportInput` 的 `proxy`、`locale`、`timezone` 只用于新账户。已有账户逐个重新导入：某个账户正忙（等不到独占租约，`account_busy`）、邮箱不一致（`invalid_account`）或签发失败时记入返回的 `failed`（`ChromeImportFailure`），接着处理下一个，已经新增与重新导入的账户照常列在 `accounts` 里；新账号的导入失败仍整批返回错误。浏览器重新登录与就地重新导入共用认证写回：新状态没有 Chrome OAuth 续签材料、账户原有状态有时沿用原有的来源与 OAuth。上游的会话序号同步（`setCookieAuthUser`）不适用：本分叉的 `x-goog-authuser` 固定为 0，没有多会话的 Cookie 粘贴导入。CLI 的 `--profile` 导入该 Profile 下的全部账号，交互编号对应单个账号。

`AccountCreateInput` 启动隔离 Camoufox 登录，邮箱由 AI Studio 页面读取；可见登录最多等 30 分钟（不跟随 `REQUEST_TIMEOUT`，验证仍用它）。登录的邮箱已是号池里的账户时返回 409 `account_exists`（`账户已存在: <邮箱>，没有重复添加：状态为需要登录时在账户列表里对它使用重新登录，停用的先启用，其他状态不需要再添加`；账户行的“重新登录”只对需要登录的启用账户显示），同邮箱的完整账户目录（`account.json` 与 `storage-state.json` 都在）已在 auth 目录下、还没被目录扫描载入时（浏览器添加与 Chrome 导入新账号都会遇到）同样返回 409 `account_exists`（`账户目录已存在: <邮箱>，没有重复添加：目录扫描会自动载入它，载入后需要登录时再对它使用重新登录`）；这两种 `account_exists` 管理页都从消息里取出邮箱，按列表里该账户的状态显示本地化文案。同邮箱的路径还在、却不是完整的账户（删除账户后留下的残留、外部同步还没完成）时，空目录直接删掉后照常新建，其余返回 409 `account_directory_leftover`、不自动删除：目录里没有这两个文件、只有别的东西时为 `账户目录已存在但不是完整的账户: <邮箱>（<目录> 里没有 account.json 与 storage-state.json，只有 <最多 5 项>[ 等 N 项]），没有添加：…`；只有其中一个时（旧版本在账户目录被删除后写回配置会留下只有 `account.json` 的目录；目录扫描要两个都在才载入，这种目录永远载入不了）为 `账户目录不完整: <邮箱>（<目录> 里有 <在的文件>、没有 <缺的文件>，目录扫描载入不了它；目录里有 <最多 5 项>[ 等 N 项]），没有添加：…外部同步没完成时稍后再试，否则确认不再需要后手工删除这个目录，再重新添加`；同名的不是目录时为 `账户目录位置被占用: …`。原先没有账户文件的几种情形到最后改名时才失败（`保存账户目录: rename …`），只有其中一个文件的按 `account_exists` 提示等目录扫描载入。同一邮箱并发新建（两个浏览器登录窗口，或 Chrome 导入与浏览器登录撞上）时只有一个建成，其余按 409 `account_exists` 返回，另一方还在发布新账户时报 `账户正在使用: <邮箱>`；原先检查同名空目录时另一方刚好删掉它会报 `读取账户目录: readdirent …`，走到改名时另一方已建成会报 `保存账户目录: rename …: file exists`（都带服务器上的绝对路径）。管理页对 `account_directory_leftover` 同样取出邮箱、按界面语言显示怎么处理（不列残留项，取不出邮箱时原样显示消息）。不就地覆盖：这次登录用的是新生成的浏览器指纹。邮箱要到登录完成才知道，所以这个 409 在浏览器登录之后返回。`AccountCreateInput`、`ChromeImportInput` 的 `timezone` 非空时、`AccountInput.timezone` 与账户现有值不同时用 `time.LoadLocation` 校验（程序内嵌时区数据），拼错、含空白或零宽等不可见字符、`Local` 都返回 400 `invalid_timezone`，文案里的值按 Go 的 `%q` 转义；原样保存账户现有的时区不校验，读入 `account.json` 时也不改写。`ChromeImportInput.account_ids` 可一次选择多个账号。`AccountInput.label` 必须与不可变的 Google 邮箱 ID 一致，`locale` 与 `timezone` 必须非空，`proxy` 接受 `config.NormalizeProxy` 支持的全部写法：不带认证的 `http`/`https`/`socks5` URL、`http://用户名:密码@host:port`、`socks5://用户名:密码@host:port`、`host:port:用户名:密码`、`用户名:密码@host:port`（不写协议按 http，`socks5h` 按 `socks5`），不能带 path、query 或 fragment；三个入口在校验与 Chrome 导入之前规范化，格式错误返回 400 `invalid_account`，文案以固定前缀 `账户 proxy 无效: ` 开头、不含输入内容。保存与返回的 `AdminAccount.proxy` 是规范化后的上游 URL（例如 `1.2.3.4:8080:u:p` 保存为 `http://u:p@1.2.3.4:8080`），不是本机中转地址。管理接口与 `.env`、`account.json` 的信任级别相同（需要管理令牌或管理密码），因此照旧返回含账号密码的完整规范值，与 `proxy_api_key` 明文返回同级：服务端返回掩码的话，新账户自动处理的回写、启停与编辑草稿会把掩码写回磁盘。新增、导入、登录和验证成功后立即刷新该账户模型目录，并发布最新账户与模型事件。

`POST /api/accounts/bulk-enable` 一次请求启用一批账户：去重后只处理停用的账户，单次最多 1000 个（其余计入 `remaining`），16 个并行、与单个启用同一路径（按账户串行，先取消停用收尾，不取独占租约，在 `account.json` 的跨进程文件锁内写入；另一个进程持有该锁时记为 `account_busy`；停用之后还有请求在跑的账户因此能立即启用，原先要等独占租约，3 秒后报 `account_busy`）只把 `account.json` 的 `enabled` 改为 `true`，代理、语言、时区不变，不重建固定出口与 Worker 配置，清除停用原因；全部写完后登记一次模型变化、合并并推送一次快照，再在后台为没有模型目录的账户同步目录（与单个启用共用 16 个并发名额，整批同步完合并一次）。启用不等待目录，登录已失效的账户由目录同步标为 `auth_required`。请求体缺少 `account_ids` 且 `all_disabled` 不为 `true` 时返回 400 `invalid_account`。管理页“一键启用”与选中账户的启用按 500 个一批依次提交，两批之间可以停止。

`POST /api/accounts/bulk-delete` 一次请求删除一批账户，每个账户的效果与 `DELETE /api/accounts/{id}` 相同：从账户池移除并删除账户目录，清除它的 403 无权限记录、停用原因与新账户自动处理记录，关闭它的 Worker；每个账户仍写一条“账户已删除”，整批结束后只合并、推送一次账户与模型快照，并写一条汇总日志（见 [logging.md](logging.md)）。`account_ids` 去掉首尾空白、去重后按顺序处理：号池里已经没有的账户（已删除或从未载入）计入 `missing` 并清除它的 403 记录，不占单次名额；号池里还有的账户单次最多删除 500 个，其余计入 `remaining`。例如 600 个 ID 中前 100 个已经删除时返回 `deleted` 500、`missing` 100、`remaining` 0。原样再次提交同一列表即可继续：已经删掉的按 `missing` 处理，不占名额。同一账户被并发删除时同样按 `missing` 处理。账户 ID 按原样精确匹配（区分大小写，与 `DELETE /api/accounts/{id}` 相同），只差大小写的 ID 按 `missing` 处理，也只清除这个 ID 原样对应的 403 记录。正在处理请求的账户不在请求进行中删除：先不再接新请求，在整批共用的等待上限（约 10 秒）内等它空闲后删除；等不到的记为 `account_busy` 并撤销为删除做的准备，账户恢复正常调度。请求体没有账户时返回 400。管理页 403 无权限账户列表的“一键删除”按 500 个一批依次提交整个列表（包括折叠未显示的；需要验证账号的账户不在这个列表里，403 记录全部陈旧的账户不提交），两批之间可以停止；确认后先重新读取一次列表，每批提交前再对照，只提交确认时列出、提交时仍在列表里的账户（确认期间重新上传认证文件、已移出列表的账户不提交）。

`GET /api/accounts/permission-denied` 列出的账户在认证文件更新时移出，同时解除它的 403 冷却与暂停：账户目录扫描发现登录签名 Cookie（`SAPISID`、`__Secure-1PAPISID`、`__Secure-3PAPISID`）变了，或者列出的账户磁盘上的 `storage-state.json` 与本进程内存中的登录状态不同（同一登录会话里重新导出时登录签名不变）；内容比较不计 Google 定期轮换的 `__Secure-1PSIDTS`、`__Secure-3PSIDTS`、`SIDCC`、`__Secure-1PSIDCC`、`__Secure-3PSIDCC`，也不计 `https://aistudio.google.com` 的 localStorage（Worker 启动成功后写回），只有这些不同的重新导出不算更新。本服务自己写回认证文件（回写 Cookie 与 localStorage、续签）时同时更新内存，续签提交时还更新登记时记下的登录签名，都不算更新；服务停止期间换上的认证文件在启动时按登录签名对照。这套判断假定只有本进程写这个账户目录：多个进程共用一个 auth 目录时，另一个进程回写轮换 Cookie 与 AI Studio 的 localStorage 不算更新，但它写进认证文件的其他变化（轮换 Cookie 之外的 Cookie、其他 origin 的本地存储）在本进程看来与内存不同，仍按重新上传清除本进程的记录与 403 冷却；`.permission-denied.json` 也由各进程整份写出，不做合并。

`AdminOrgDisabled` 为所属组织停用了 AI Studio 的账户（Google Workspace 账号所属组织关闭了 AI Studio：载入时跳到 `access.workspace.google.com`，RPC 返回 HTTP 403、协议错误码 7、`AI Studio app is disabled`）：`id`、`label`、`source`（第一次进入的来源：启动、模型目录、验证、登录、请求、登录复核；登录复核为疑似登录失效或需要登录账户的复核请求返回 app is disabled）、`last_source`、`count`、`first_at`、`last_at`、`check_at`（下一次长间隔复查）、`message`（最近一次的原文，已打码截短）、`restriction`（原因种类，同 `AdminAccount.restriction`）、`reason`（原因的说明），按最近一次从新到旧。服务受限（跳到 `accounts.google.com/info/servicerestricted`）、年龄或使用资格（跳到 `aistudio.google.com/docs/troubleshoot-ai-studio#age-requirements`，RPC 403/7 `Account not supported.`）、Workspace 未开放（跳到 `aistudio.google.com/docs/workspace`，RPC 403/7 `Early Access Apps disabled.`）的账户同样列在这里；不支持当前出口地区（跳到 `aistudio.google.com/docs/available-regions`，RPC 403/7 `Region not supported.`）不标记账户、不列在这里。这些账户的对外状态为 `org_disabled`、不参与任何调度，`POST /api/accounts/org-disabled/clear` 清除后立即恢复；识别、进入、持久化、复查与清除规则见[开发文档](development.md#组织停用-ai-studio-的账户)。

`PUT /api/accounts/{id}` 的 `proxy`、`locale`、`timezone` 都与账户现有配置相同（只切换 `enabled`，或原样保存）时立即生效并返回，不取独占租约：在 `account.json` 的跨进程文件锁内（账户有租约时本进程已持有，空闲时临时取得；另一个进程持有时返回 409 `account_busy`）只改写 `enabled` 并更新账户池，停用时写手动停用记录、启用时清除记录，IP 池重算出口；停用后账户不再发出新的生成租约，进行中的请求照常结束。启用状态有变化时在后台收尾，返回的 `AdminAccount.transition` 为 `draining`（登记独占等待，进行中的请求都结束、取得独占租约后关闭 Worker、重建固定出口，关闭期间为 `closing`；账户正由不持有租约的预热启动 Worker 时先等启动结束，这段等待可以被再次启停、删除取消）或 `syncing`（没有模型目录时同步一次），收尾结束后清除并推送账户列表；模型目录的合并刷新与快照推送合并约 300 毫秒做一次。同一账户的启停按账户串行：收尾期间改为另一状态先取消并等待上一次收尾退出，写入失败（另一个进程持有账户文件锁返回 `account_busy`、写 `account.json` 失败）时启用状态不变，按取消前的阶段重新开始收尾；再次提交账户当前的状态（原样保存、批量停用里包含正在收尾的账户、重复提交）不取消同方向进行中的收尾，阶段照常显示；批量启用同样先取消停用收尾。改代理、语言或时区，删除账户（单个与批量），就地重新导入先取消收尾；这些操作失败（账户仍有请求、等不到租约或删除失败）或就地重新导入结束后，按取消前的阶段重新开始收尾（停用的账户继续等请求结束、关闭 Worker，启用的账户没有目录时同步一次）；生成服务实例关闭时取消全部收尾。新账户自动处理的启用仍按下面的顺序在租约内复核停用记录。其余情况的提交顺序固定为：校验不可变邮箱 ID，取得账户独占租约，创建未发布的新固定出口，关闭当前 Worker 并把新 Worker 配置标记为 `pending`（尚未发布），在模型目录写锁内原子写入 `account.json` 并更新账户池，随后发布 Worker 配置、替换固定出口、释放租约并重建模型缓存。`account.json` 写入是唯一持久提交点。提交前的出口创建、Worker 关闭或写入错误会丢弃这份待发布配置并保持旧配置；已经关闭的 Worker 由后续请求按旧配置重建。持久写入后，新配置、Worker 配置与固定出口共同成为已提交状态。租约释放错误保留该提交状态并返回原始 unlock 错误；释放成功后记录完成日志并同步模型缓存；账户由停用改为启用且没有模型目录时，在后台补一次目录同步。

`RuntimeConfig` 字段。`response-only` 表示字段由服务器填充，客户端提交的值不参与保存：

| 字段 | 读写与生效时机 |
| --- | --- |
| `auth_states`、`proxy`、`init_timeout`、`request_timeout` | 保存值；下一次启动生成服务时使用。`proxy` 提交时接受任何支持的写法，服务端先规范化再写入 `.env`（格式错误返回 400 `invalid_config`，文案为固定文本），响应里是规范值；管理页保存后把它同步回表单 |
| `first_event_timeout` | 保存值，保存后立即生效；`0s` 为关闭，提交时省略则沿用现值 |
| `warm_worker_limit`、`max_active_workers`、`warm_startup_concurrency`、`per_account_concurrency` | 保存值，保存后立即热更新；`warm_worker_limit` 与 `max_active_workers` 只约束普通分区 |
| `account_rpm_limit` | 保存值，保存后立即热更新：单账号最近 60 秒最多发出的生成请求数（整数 `0..1000`，默认 `10`，`0` 为关闭），满窗的账号按忙碌处理、请求换到其他账号；读取时总是返回，提交时省略（旧版页面）则沿用现值；超出范围时返回 400 `invalid_config` |
| `proxy_pool` | 保存值，保存后立即热更新（不重启生成服务）：`ProxyPoolConfig` `{mode, url, port_start, port_end}`，对应 `PROXY_POOL_MODE`、`PROXY_POOL_URL`、`PROXY_POOL_PORT_START`、`PROXY_POOL_PORT_END`。读取时总是返回，`url` 与 `proxy` 一样是含账号密码的规范全文（只在这个接口返回，管理页掩码显示）；提交时省略（旧版页面）则沿用现值。`mode` 不区分大小写、保存为小写；`url` 按 `NormalizeProxy` 的全部写法规范化，`{session}` 与 `%7Bsession%7D` 不区分大小写、保存为 `{session}`；端口任何模式下都要 `1..65535` 且起始不大于结束、最多 5000 个；`static` 时 `url` 必填且不能含 `{session}`，`dynamic` 时必填且必须在用户名或密码里含 `{session}`，`off` 时可以保留地址。不合法时返回 400 `invalid_config`，文案为固定文本、不含输入内容 |
| `proxy_pool_fixed` | 保存值，保存后立即热更新：IP 池固定分配（`PROXY_POOL_FIXED`，默认 `false`），静态 IP 时每个走 IP 池的账户固定一个端口、按账户数平均分到端口段的端口上，动态 IP 时每个账户一直用它的会话号（坏 IP、坏会话的自动换见 `proxy_pool_fixed_auto_replace`）；读取时总是返回（顶层字段，不在 `proxy_pool` 里），提交时省略（旧版页面）则沿用现值。`.env` 与进程环境变量都没有写过这一项时保存 `false` 不写出它 |
| `proxy_pool_fixed_auto_replace` | 保存值，保存后立即热更新：固定分配下坏 IP 自动换的上限（`PROXY_POOL_FIXED_AUTO_REPLACE`，0 到 5000 的整数，默认 `10`，`0` 为不自动换）：30 分钟内最多自动换几个坏 IP（动态固定会话下为坏会话），超过时停止自动换、之后坏的暂停等手动处理；读取时总是返回（顶层字段），提交时省略（旧版页面）则沿用现值，越界时 400 `invalid_config`。`.env` 与进程环境变量都没有写过这一项时保存默认值 `10` 不写出它 |
| `ultra_exclusive` | 保存值，保存后立即生效：`true` 时普通路径不使用 Ultra 号池的账户；读取时总是返回，提交时省略则沿用现值 |
| `ultra_include_pro` | 保存值，保存后立即热更新（不重启生成服务与 Worker）：只在 `pro_pool` 为 `false` 时生效，`true` 时权益为 Pro 的账户并入 Ultra 号池与 Ultra 分区，按全部 Ultra 号池设置调度，账户权益不变；读取时总是返回，提交时省略（旧版页面）则沿用现值；默认 `false`。进程环境变量设置了 `ULTRA_INCLUDE_PRO` 时以环境变量为准 |
| `ultra_warm_worker_limit`、`ultra_max_active_workers` | 保存值，保存后立即热更新：Ultra 分区的常驻数（可以为 0）与峰值数（至少 1 且不小于常驻数）；读取时总是返回，提交时省略则沿用现值 |
| `pro_pool` | 保存值，保存后立即热更新（不重启生成服务与 Worker）：`true`（默认）时权益为 Pro 的账户组成 Pro 号池与 Pro 分区，只服务 `/pro`，`ultra_include_pro` 不生效；`false` 时 `/pro` 返回 404；读取时总是返回，提交时省略（旧版页面）则沿用现值。进程环境变量设置了 `PRO_POOL` 时以环境变量为准 |
| `pro_warm_worker_limit`、`pro_max_active_workers` | 保存值，保存后立即热更新：Pro 分区的常驻数（可以为 0，默认 2）与峰值数（至少 1 且不小于常驻数，默认 5）；读取时总是返回，提交时省略则沿用现值 |
| `extra_pool`、`extra_pool_mode`、`extra_pool_default_paid`、`extra_pool_include_ultra`、`extra_warm_worker_limit`、`extra_max_active_workers` | 保存值，保存后立即热更新（不重启生成服务与 Worker）：补充池开关（默认 `false`）、方式（`share` 或 `overflow`，默认 `share`，不区分大小写，保存为小写）、默认地址能否借补充池的付费账户（默认 `true`）、Ultra 账户能否进补充池（默认 `false`）、补充池常驻数（可以为 0，默认 40）与峰值数（至少 1 且不小于常驻数，默认 50）；读取时总是返回，提交时省略则沿用 `.env` 现值；只改这 6 项时 `service_restart_required` 为 `false` |
| `primary_models`、`primary_queue_wait` | 保存值，保存后立即生效：普通号池的主用模型（字符串数组）与排队上限（时长文本，`0s` 为不排队，不超过 `request_timeout`）；读取时总是返回，提交时省略则沿用现值，空数组为清空 |
| `ultra_primary_models`、`ultra_primary_queue_wait` | 保存值，保存后立即生效：Ultra/Pro 主用模型，作用于 `/ultra` 与 `/pro`（字符串数组，默认 `["gemini-4-argon"]`，关闭时为空数组）与排队上限（规则同上）；读取时总是返回，提交时省略（`null` 或空串）则沿用现值，空数组为关闭 |
| `other_queue_wait` | 保存值，保存后立即生效（进行中的请求沿用开始时的上限）：不在请求号池对应主用列表里的模型（其他模型）因容量原因排队的上限（时长文本，默认 `30s`；`0s` 为关闭、一直排到 `request_timeout`，与 `primary_queue_wait` 的 `0s` 不排队不同；例外是额度试探进行中、需要冷启动的请求：`0s` 时不排队，立即返回 429；不超过 `request_timeout`）；读取时总是返回，提交时省略则沿用现值 |
| `overload_retry`、`overload_pause` | 保存值，保存后立即生效（下一次决定按新值；`overload_pause` 改为 `0s` 时立即解除全部暂停）：模型过载（上游 503、协议错误码 14）后最多再换的账号数（整数 `0` 到 `4`，默认 `1`，`0` 为不收紧、照旧换号）与刹车的起始暂停（时长文本，默认 `15s`，`0s` 为不刹车，否则 `5s` 到 `5m`）；两项都为 0 时与没有这项功能时相同。读取时总是返回，提交时省略则沿用现值，超出范围返回 400 `invalid_config` |
| `quota_probe_limit` | 保存值，保存后立即生效（改为 `0` 时立即解除全部学习期与暂停）：额度试探（冷启动学习期，`QUOTA_PROBE_LIMIT`）每个号池每个模型同时最多几个冷启动试探（整数 `0` 到 `4`，默认 `1`，`0` 为关闭、与没有这项功能时相同）。读取时总是返回，提交时省略则沿用现值，超出范围返回 400 `invalid_config` |
| `long_output_enabled`、`long_output_max_tokens` | 保存值，保存后对新请求立即生效：`LONG_OUTPUT_ENABLED`（默认 `true`）只决定认不认 `long-`（关闭时 `long-` 按普通请求处理，`full-` 不受影响）；`LONG_OUTPUT_MAX_TOKENS` 为 `long-`、`full-` 请求的输出总上限（整数 `0` 到 `1048576`，默认 `65536`，对所有模型固定按它、不随客户端给出的最大输出变，`0` 为不延长、只救援）。读取时总是返回，提交时省略则沿用现值，超出范围返回 400 `invalid_config` |
| `anti_truncation_enabled`、`anti_truncation_max_rounds`、`anti_truncation_nonstream_failure`、`anti_truncation_block_retries`、`anti_truncation_block_switch`、`anti_truncation_tail_check`、`full_output_wrap` | 保存值，保存后对新请求立即生效（进行中的请求按开始时的值），见[自动续写与抗截断](#自动续写与抗截断long--前缀)：抗截断总开关（`ANTI_TRUNCATION_ENABLED`，默认 `true`；关闭时 `long-` 回到抗截断之前的规则，`full-` 按普通请求处理）、每请求最多的救援轮数（`ANTI_TRUNCATION_MAX_ROUNDS`，整数 `0` 到 `8`，默认 `5`，延长轮不算；`0` 为不发救援轮，也不加结束标记、不发包裹核对轮）、救不回时的写出方式（`ANTI_TRUNCATION_NONSTREAM_FAILURE`，`partial` 或 `error`，默认 `partial`，不区分大小写、保存为小写）、已输出后被上游内容拦截时同一断点在原样续写之后最多再换几种写法（`ANTI_TRUNCATION_BLOCK_RETRIES`，整数 `0` 到 `3`，默认 `3`；`0` 为原规则：同一拦截原因连续 2 次就停）、换写法的第 4 级是否换一个账号发（`ANTI_TRUNCATION_BLOCK_SWITCH`，`true` 或 `false`，默认 `false`）、结尾核对开着的类别（`ANTI_TRUNCATION_TAIL_CHECK`，`off`，或 `fence`、`tag` 中的一个或两个，逗号分隔，默认 `fence,tag`，不区分大小写、去重、顺序不限，保存与返回为 `fence,tag` 顺序的规范写法）、`full-` 是否用工具包裹（`FULL_OUTPUT_WRAP`，默认 `true`）。读取时总是返回，提交时省略（旧版页面）则沿用现值；轮数或换写法种数超出范围、写出方式或结尾核对类别无效（含空串）时返回 400 `invalid_config`，不保存（`.env` 里写错时按默认值启动，该项连同原因列在响应的 `invalid_config` 数组里，管理页据此提示） |
| `auto_builtin_tools` | 保存值，保存后对新请求立即生效（进行中的请求按开始时的值，换号与改用其他模型同样沿用）：自动打开内置工具（`AUTO_BUILTIN_TOOLS`，`off`、`fallback` 或 `early`，默认 `early`，不区分大小写、保存为小写；开关式写法 `false`、`0`、`no`、`none`、`disable`、`disabled` 按 `off` 保存，`true`、`1`、`yes`、`on`、`enable`、`enabled` 按 `early` 保存；见 [docs/auto-tools.md](auto-tools.md)）。客户端没声明任何函数与内置工具、模型目录支持时由本服务替请求打开谷歌搜索、读网页或代码执行；`off` 时请求、响应与日志与原先逐字节相同。读取时总是返回，提交时省略（旧版页面）则沿用现值；取值无效时返回 400 `invalid_config`，不保存（`.env` 里写错时按默认值启动，该项连同原因列在 `invalid_config` 数组里） |
| `omni_image_binding` | 保存值，保存后立即生效（热更新，下一次尝试按新值）：`OMNI_IMAGE_BINDING`，`true`（默认）时 Omni 带内联图片的请求把图片计入 WAA binding，见“带图请求的 binding 与 403”；读取时总是返回，提交时省略则沿用现值 |
| `temporary_chat` | 保存值；下一次启动生成服务时使用 |
| `listen_addr`、`proxy_api_key` | 保存值；下一管理进程使用 |
| `active_listen_addr`、`active_proxy_api_key` | response-only；当前管理进程固定值 |
| `management_restart_required` | response-only；保存的 listen/key 与当前管理进程不同 |
| `service_restart_required` | response-only；保存的生成服务配置与当前生成服务实例不同 |

`PUT /api/config` 原子保存配置。监听地址和 API key 在管理进程重启后生效；账户路径、代理、timeout、容量与临时对话在 Stop/Start 创建的新生成服务实例中生效。`proxy` 的保存值与生效值都是规范化后的上游 URL（`config.Load`、命令行 `--proxy` 与页面提交都经同一个规范化函数），`service_restart_required` 比较时对提交值再规范化一次，写法不同但上游相同不算变化，只有上游真正变化时才为真。启动时读取最新配置；配置加载、校验、实例创建失败或启用前取消时保留原实例，切换到新实例后由它完成启动或进入 `STOPPED`。

**代理测试**：`POST /api/proxy/test` 经代理访问第三方出口 IP 服务 `https://api.ipify.org?format=json`，分别测试 Camoufox 的路径（带账号密码时经本机中转）与 Go 后台请求的路径（直连上游代理），检查账号密码是否有效、IP 是否按连接轮换。只访问 api.ipify.org，不访问 Google 的任何域名；api.ipify.org 会看到出口 IP。实现挂在生成服务管理器上，生成服务 `STOPPED` 时也能测试。请求体为 `ProxyTestInput`：

```json
{"proxy":"1.2.3.4:8080:user:pass"}
```

`proxy` 为输入框原文（任何支持的写法）；为空时测试新账户登录实际会用的出口：IP 池开启时为此刻会分给登录的池出口（静态为按挑选次序的第一个可分配端口，动态为一个新的临时会话号；不占用，响应另有 `slot`，日志与抽测相同），否则为当前生成服务实例的默认代理，即登录与 Worker 实际使用的那份配置快照（保存后还没重启生成服务时仍是旧值）。服务端先按 `config.NormalizeProxy` 规范化，再并发跑两次探测，每次用一条新连接，共用 40 秒期限（不小于中转连上游的 25 秒加 TLS 与一次请求的余量）；探测与 Go 后台请求使用同一个 `aistudio.NewProxyHTTPClient`，不跟随跳转（3xx 报 `出口 IP 服务返回 HTTP 30x`），状态码必须是 200，响应最多读 4 KiB，`ip` 用 `net.ParseIP` 校验。浏览器路径失败时，用本次中转租约自己的失败记录（只认上游层面的失败与目标为 `api.ipify.org` 的失败）替换错误说明，例如 407 显示为 `上游代理拒绝了账号密码（407），请检查用户名和密码`。成功时返回 200 与 `ProxyTestResult`：

```json
{
  "proxy": "http://1.2.3.4:8080",
  "authenticated": true,
  "relayed": true,
  "browser": {"ip": "203.0.113.7", "elapsed_ms": 812},
  "direct": {"ip": "203.0.113.9", "elapsed_ms": 640},
  "same_ip": false,
  "warnings": ["rotating_ip"]
}
```

| 字段 | 语义 |
| --- | --- |
| `proxy` | 去掉账号密码的 `scheme://host:port`（`config.RedactProxy`），不含用户名 |
| `authenticated` | 规范化后的代理是否带账号密码 |
| `relayed` | 浏览器路径是否经本机中转（带账号密码时为 `true`） |
| `browser`、`direct` | `ProxyTestProbe`：`ip`（成功时的出口 IP，失败时省略）、`elapsed_ms`（耗时毫秒）、`error`（失败时的中文说明，已去掉账号密码，最长 200 个字符，成功时省略） |
| `same_ip` | 两边都拿到 IP 且相同时为 `true` |
| `warnings` | 可选：`rotating_ip`（两边都成功但 IP 不同，代理按连接轮换）、`https_plain_browser`（`https://` 且不带账号密码，Camoufox 会以明文 HTTP 代理的方式连接） |

两条路径都失败也返回 200，失败写在各自的 `error` 里。接口本身的错误按管理端错误外壳返回：

| 状态 | `error.code` | 情况 |
| --- | --- | --- |
| 400 | `invalid_request` | 请求体不是合法 JSON |
| 400 | `invalid_config` | 代理格式无效，文案为规范化的固定错误文本，不含输入内容 |
| 400 | `proxy_required` | `没有填写代理，服务配置的默认代理也为空` |
| 409 | `proxy_test_busy` | `上一次代理测试还没有结束`：同一时间只跑一次测试 |
| 500 | `proxy_relay_failed` | 启动本机中转失败（如监听 `127.0.0.1:0` 失败）；错误文本不含代理地址与账号密码 |
| 501 | `proxy_test_unsupported` | 管理服务不支持代理测试 |

每次测试在 `service` 来源记一条日志，两边都成功为 INFO，否则为 WARN，代理只写 `RedactProxy` 的结果（格式见 [logging.md](logging.md#本机代理中转)）。

**IP 池**：`ProxyTestInput` 另有两种用法，旧请求（只有 `proxy`）行为不变：

```json
{"pool":{"mode":"static","url":"http://user:pass@isp.decodo.com:10000","port_start":10001,"port_end":10200},"samples":3}
{"account_id":"a@example.com"}
```

- `pool`（`ProxyPoolConfig`，输入框里当前的设置，不必先保存）与可选 `samples`（默认 3，最多 10）：抽测 IP 池。静态在端口段里均匀抽首、中、尾等 `min(samples, 端口数)` 个端口，动态用 `t` 开头的临时会话号（15 个字符，等于程序可能生成的会话号最大长度，能提前发现代理商的长度限制）；每个出口各测浏览器路径与后台请求路径，并发 5，共用同一个期限。响应另有 `samples`（`ProxyTestSample` 数组：`slot`（端口号或临时会话号）、`browser`、`direct`、`same_ip`）与 `distinct_ips`（不同出口 IP 数）；`warnings` 可能另有 `duplicate_ip`（有出口的 IP 相同）与 `pool_partial`（部分出口失败）。错误按该出口的上游脱敏。
- `account_id`（`proxy` 为空）：管理页账户编辑对话框里代理留空点“测试代理”时用它。账户没有自己的代理时测它实际使用的出口（`EffectiveProxy`：IP 池绑定或默认代理），响应另有 `slot`（当前的端口号或会话号，不在 IP 池时省略）；账户有自己的代理（对话框里清空了，还没保存）时测清空后 IP 池会给它的出口：静态为它的默认出口（归自己的端口或探测序列上第一个可用的端口，之后启动的 Worker 可能另分端口），动态为它的会话号，响应另有 `slot`，日志与抽测相同；IP 池关闭、或静态没有可用端口且 `PROXY` 不为空时测当前生成服务的 `PROXY`，`PROXY` 也为空时返回 400 `proxy_required`。

`POST /api/proxy/pool/check` 在后台逐个检查静态 IP 端口段里每个端口的出口 IP：只走后台请求路径，并发 10，每个端口最长 40 秒，合计最长 5 分钟，不占“测试代理”的单飞（检查进行中也能测试代理）；请求体 `{"pool":ProxyPoolConfig}` 省略 `pool` 或请求体为空时用当前生效的设置（IP 池热更新，保存后即生效；管理页总会带上输入框里当前的设置）。返回 202，进度与结果写进 `AdminStatus.proxy_pool.check`；已在进行时返回 409，动态 IP 或设置不合法时返回 400。结束时记一行 `IP 池检查完成`（见 [logging.md](logging.md#ip-池)）。

`POST /api/accounts/proxy/follow-default` 把 `pinned_default` 里的账户（账户代理与 `PROXY` 规范值相同）改为跟随默认代理：逐个取账户租约后把 `account.json` 的 `proxy` 写为空，与单个账户保存走同一条路径；运行中的 Worker 不重启（补登记直通租约，Go 侧在浏览器关闭前仍走 `PROXY`），关闭后再启动时改用 IP 池；正在被其他操作使用、取不到租约的账户跳过。返回 `changed`（改了的账户数）、`running`（其中仍有运行中 Worker 的）与 `skipped`（跳过的）。

**IP 池固定分配**（`PROXY_POOL_FIXED=true`，见 README“固定分配”）：静态 IP 下账户的 Worker、登录、验证、获取 Studio Key、Chrome 导入与就地重新导入、Go 侧请求都只用账户的固定端口；已有账户的固定端口暂停使用时 `POST /api/accounts/{id}/login`、`POST /api/accounts/{id}/verify`、Chrome 就地重新导入与获取 Studio Key 返回 409 `proxy_pool_port_paused`（说明带端口号与原因；获取 Studio Key 时记为这个账户的失败原因）；新账户还没有固定端口，`POST /api/accounts`（新账户浏览器登录）与新账户的 Chrome 导入只在所有端口都暂停或被其他进程占用时返回 503 `proxy_pool_no_port`，否则分到负载最少、没有暂停的端口（登录或导入期间这个端口被“换 IP”停用时，新账户改分到账户最少的端口）；不改用默认代理、不直连。对外生成接口照常：暂停账户不参与调度，没有可用账户时按官方英文措辞返回 503。三个管理接口由支持的管理端按可选接口实现（不支持时 501 `proxy_pool_unsupported`），服务停止时也能用（改的是进程级的分配表）：

- `POST /api/proxy/pool/fixed/rebalance`：重新平均分配（最少挪动：只挪超出平均份额的账户、端口不在参与分配集合里的账户）。服务运行中先清理分配表里已不在账户池的记录（`pruned`；正在新增、还没进账户池的账户（浏览器登录或 Chrome 导入已固定到登录用的端口、目录扫描已登记）与还有活动租约的不算，与状态里的 `stray` 同一口径），服务停止时不清理。`dry_run=true` 只计算。结果 `ProxyPoolFixedRebalanceResult`：`dry_run`、`accounts`、`ports`、`moved`、`pruned`、`running`（被挪账户里有运行中 Worker 的，不重启，关闭后改用新端口）、`min_per_port`、`max_per_port`（之后每个端口的账户数）。
- `POST /api/proxy/pool/fixed/ports/{port}/reassign`：给端口换 IP：这个端口上的账户挪到其他账户最少的端口（优先没有暂停的），端口停用（之后不再分配，可恢复）；正用旧端口服务的 Worker 登记后台关闭（等进行中的请求结束；包括固定端口已在别处、还在这个端口上运行的过渡 Worker，它们的登录与验证此后不再跟着走这个端口）。结果 `ProxyPoolFixedReassignResult`：`dry_run`、`port`、`moved`、可选 `targets`（挪到的端口，去重升序，最多 20 个）、`running`（被挪账户里有运行中 Worker 的，不论在哪个端口）、`closing`（此刻用这个端口服务、服务运行中时登记后台关闭的 Worker 数，含过渡 Worker；预演与执行同一口径，管理页确认框按它写会关闭的浏览器数）、`restarted`（执行时真正登记了后台关闭的 Worker）、`excluded`。端口不在当前端口段内时 400 `proxy_pool_port_out_of_range`，没有其他可分配的端口时 409 `proxy_pool_no_target`。
- `POST /api/proxy/pool/fixed/ports/{port}/restore`：恢复停用的端口（不挪任何账户）；本来就没有停用时 `restored` 为 `false`。自动换过的端口恢复时一并从 `auto.replaced` 去掉（还在这个端口上的旧 Worker 的账户随即解除自动换的暂停）。

三个接口在固定分配没有生效（不是静态 IP 或没有开启）时返回 409 `proxy_pool_not_fixed`，IP 池还没就绪时 503 `proxy_pool_unavailable`；管理接口的错误说明为中文。执行（非 dry_run）后写日志（见 [logging.md](logging.md#固定分配)）、立即写盘；改了账户的端口时推送一次账户列表（账户页的固定端口）。

**坏 IP 自动换**（`PROXY_POOL_FIXED_AUTO_REPLACE`，默认 10）：静态固定分配下端口真正冷却（规则 A、规则 B）时自动做一次与 `reassign` 相同的挪动与停用，被挪账户正用旧端口的 Worker 在进行中的请求结束后关闭，关闭前这些账户的 `state` 为 `proxy_paused`、`message` 为 `IP 池固定端口 N 已自动换 IP，这个账户改用端口 M；用旧端口的 Worker 关闭后恢复`；动态固定会话下连续出口连不通时自动换会话。30 分钟内坏掉的个数超过上限时停止自动换（像代理商整体出了问题时不到上限也停止：换过的新 IP、新会话 30 分钟内又坏了，IP 或会话坏掉的账户超过一半，静态下再自动换会让能用的端口不到一半），之后坏的按原规则暂停（静态）或不换会话（动态），`proxy_pool.fixed.auto.halted` 为 `true`。两个接口由支持的管理端按另一个可选接口实现（不支持时 501 `proxy_pool_unsupported`），服务停止时也能用：

- `POST /api/proxy/pool/fixed/auto/resume`：恢复自动换（静态与动态共用）：清除停止状态并清空 30 分钟计数与连锁、按账户的记录（否则窗口里仍超过上限，下一个坏的立刻再次停止），立即写盘，写日志 `IP 池已恢复自动换坏 IP（管理页）`；此刻暂停的端口不补做自动换，动态下此刻连不通的账户不立刻换（它的 Worker 再启动失败时按新的计数自动换），停用的端口不恢复。结果 `resumed`（为 `false` 时本来就没有停止，什么也不做）、可选 `halted_at`、`skipped`（停止之后又坏、仍按暂停处理的个数，不含触发停止的那一个）。固定分配与固定会话都没有开启时 409 `proxy_pool_not_fixed`（说明为“固定分配或固定会话没有开启”）。
- `POST /api/proxy/pool/fixed/accounts/{id}/rotate`：动态固定会话下给账户换会话（代号 +1，持久化在 `runtime/proxy-pool.json`；没有浏览器的账户立即用新会话），服务运行中时给仍用旧会话服务的 Worker 登记后台关闭（等进行中的请求结束，下次启动用新会话）；不计入自动换的计数。结果 `account_id`、`from`、`to`（换前与换后的会话号）、`restarted`（登记后台关闭的 Worker 数，0 或 1）。不是动态固定会话时 409 `proxy_pool_not_fixed_dynamic`，账户有自己的代理时 409 `proxy_pool_account_not_pooled`，账户没有登记时 404 `account_not_found`。

成功后（恢复了、换了会话）推送一次账户列表。

`GET /api/events` 的初始顺序为 `status`、`models`、`accounts`、最近 200 条 `log`、`cooldowns`、按开始时间排序的活动 `request`。后续事件的 `data` 形状：

| `type` | `data` |
| --- | --- |
| `status` | `AdminStatus` |
| `models` | `{"models":[Model,...]}` |
| `accounts` | `{"accounts":[AdminAccount,...]}` |
| `log` | `AdminLog` |
| `cooldowns` | `[AdminCooldown,...]` |
| `accounts_delta` | `AdminAccountsDelta`，只发给带 `?delta=1` 的连接 |
| `cooldowns_delta` | `AdminCooldownsDelta`，只发给带 `?delta=1` 的连接 |
| `request` | `AdminRequest`，状态变化时重复发送同一 ID |

`status`、`accounts`、`cooldowns` 由全进程共用的集中推送构建（`internal/app/admin_feed.go`）：同一份快照只构建、编码一次，所有连接收到同一份字节；有变化才推送（账户列表、冷却列表逐字段与上一份比较，状态比较时不含 `time`），账户列表与冷却列表最多每秒推送一次（构建变慢时按 10 倍构建耗时加长，最长 5 秒；`GET /api/accounts`、`/api/cooldowns` 的读取另算，见下文增量一节），状态最多每 100 毫秒一次。请求事件之后约 1～2 秒内推送（账户多于 200 个时账户池的状态列表缓存 1 秒，忙碌与就绪的切换最晚约 2 秒；账户与模型目录在请求之外的变化先经原有的 3 秒合并；需要登录记录的变化，即标记、清除、后台复核的结论、一键解除与启动恢复，直接标记、不经这 3 秒）；有连接时每 30 秒兜底构建一次（冷却到期这类按时间发生的变化），没有变化不推送。这三种事件带 `seq`：各自递增的版本号，起点为进程里第一次推送时的 Unix 微秒数（进程重启后一定更大），同一连接收到的 `seq` 只增不减；步骤变化等即时推送的 `status` 不带 `seq`。旧版本的页面忽略 `seq`，照常整份替换。

**增量（`GET /api/events?delta=1`）**：账户上千时整份账户列表每份几 MB，每次变化都发整份时慢链路被占满、浏览器每秒解析几十 MB。带 `delta=1` 的连接（现在的管理页）第一份账户列表与冷却列表仍是整份，之后改收只含变化部分的增量：

- 每个版本记下相对上一个版本变了哪些账户（账户列表：新增、删除、内容变了或与其他账户的相对顺序变了的账户；冷却列表：冷却有变化的账户，按账户整组）。连接按它上次发出的版本 `base` 把其间（最多最近 64 个版本）的变化合起来，生成到当前版本的增量；跟得上的连接 `base` 都是上一个版本，共用同一份编码。
- 增量的事件 `seq` 为当前版本，`data.base` 为这个连接上一份（整份或增量）的版本号：同一连接上每份的 `base` 等于上一份的 `seq`。增量把版本 `base` 的列表，或 `base` 与 `seq` 之间任一版本的列表，变成版本 `seq`：先去掉增量列出的账户（`accounts_delta` 的 `accounts` 与 `removed`；`cooldowns_delta` 的 `accounts` 这些账户的全部冷却），其余条目保持原来的相对顺序，再把增量里的条目依次放到 `indexes` 指定的位置，结果应正好 `total` 条。
- 改发整份（`accounts`、`cooldowns`，带 `seq`）的情形：连接落后超过 64 个版本；其间有不能按账户表示的变化（账户 ID 重复、同一账户的冷却不相连、列表是否为 `null` 变了）；变了的条目超过新列表的一半（增量不比整份小多少）。
- `GET /api/accounts`、`/api/cooldowns` 在有管理页连接时先构建一次，再返回集中推送的当前版本与它的 `seq`（与事件流同一份数据、同一个版本号，构建出的新版本照常推给各连接），页面拿它补全之后接着合并增量；没有连接时照常现建、不带 `seq`。读取触发的构建不受“最多每秒一次”的限制（管理操作之后的读取要看到操作的结果，不论有没有变化标记都构建），也不推后推送的节拍：外部程序频繁读取一份列表时，各连接收到这份列表的频率随读取频率（旧页面每次都是整份），另一份列表照常按节拍推送。

页面端的规则（`web/src/adminFeed.ts`，`npm test` 回放 Go 生成的金样 `internal/app/testdata/admin_feed_stream.json` 核对与服务端一致）：

| 收到 | 本地版本号 | 处理 |
| --- | --- | --- |
| 整份（事件流的 `accounts`、`cooldowns` 或 GET 的结果） | — | 没有 `seq`（旧版服务、没有管理页连接时的 GET）：照旧替换，本地版本号清空；本地没有版本号或 `seq` 不小于本地：替换；否则是更旧的一份，丢弃 |
| 增量 | 没有 | 接不上：重新读取（GET）；补全的读取正在进行时先存着（见下） |
| 增量 | `seq` 不大于本地 | 丢弃（本地已有不旧于它的，例如 GET 先到） |
| 增量 | `base` 不大于本地、`seq` 大于本地 | 合并；条数或下标对不上时按接不上处理 |
| 增量 | `base` 大于本地（断档） | 接不上：重新读取；补全的读取正在进行时先存着（见下） |

- 事件流（重新）连接时清空两份列表的版本号：新连接的第一份一定是整份（服务重启后版本号重新起算）；连接之前发出、之后才返回的 GET 结果不采用。重连不需要 GET；断档时读 GET 补全，不重连（重连会清空日志页）。
- 补全的 GET 同一时间只发一次。读取进行中收到的、接不上的增量先存着（最多 64 份，再多丢掉最早的），GET 的结果处理之后按到达顺序重新处理：`seq` 不大于读到的版本的丢弃，接得上的合并，仍然接不上的（读取之后又断档）再读一次。同一连接上每份增量的 `base` 等于上一份的 `seq`，读到的版本不早于触发读取的那份增量，所以读取期间服务端接着推来的增量读完都接得上：列表持续变化、GET 又慢时也只读一次，不会一次接一次地整份读取。读取失败或读到的没有 `seq` 时丢掉存下的增量；读取期间重连时旧连接上存下的作废、读到的结果也不采用；之后的断档会再要求。
- 合并出新数组再整体换上（没变的条目沿用原对象），依赖数组引用的监听与整份替换时一样触发。

兼容：旧页面（不带 `delta=1`）收到的事件与原先相同，只多一个 `seq`；现在的页面连接旧版服务（回退之后没刷新页面）时服务端忽略这个参数、推不带 `seq` 的整份，页面照旧替换。浏览器端可以关掉增量：在开发者工具的控制台执行 `localStorage.aistudio2api_events_delta='0'` 后刷新，事件流不带 `delta=1`，回到整份推送（删掉这一项恢复），不用改服务端。

管理错误统一为：

```json
{"error":{"code":"invalid_request","message":"..."}}
```

控制面错误码包括 `control_plane_forbidden`、`control_plane_origin_forbidden`、`invalid_request`、`invalid_account`、`invalid_timezone`、`account_not_found`、`account_busy`、`account_exists`、`account_directory_leftover`、`account_required`、`request_not_found` 和 `upstream_error`。

| HTTP | 管理错误码 |
| ---: | --- |
| 400 | `invalid_request`、`invalid_account`、`invalid_timezone`、`account_required` |
| 403 | `control_plane_forbidden`、`control_plane_origin_forbidden` |
| 404 | `account_not_found`、`request_not_found` |
| 409 | `account_busy`、`account_exists`、`account_directory_leftover` |
| 上游状态或 502 | `upstream_error` |

多服务器的管理错误码（`cluster_unclaimed`、`cluster_node_inert`、`cluster_node_managed`、`cluster_node_key_managed`、`cluster_node_mode_managed`、`cluster_nodes_hold_accounts`、`cluster_mode_from_environment`，以及这些接口用到的 `invalid_config`、`config_unreadable`）与服务器页、查看节点的错误码见下文“多服务器：管理接口与节点内部接口”。

运行状态机如下。目录缓存为 `runtime/model-catalogs/` 下的写盘缓存，后台同步只低速刷新缺失、不一致、失败待重试与过期的账户：

```text
process start
  -> control plane ready
  -> STOPPED

runtime assembly
  -> restore catalogs, benefit tiers and tier headers from runtime/model-catalogs (one lock)

POST /api/control/start
  -> LAUNCHING
  -> load CachedModels
  -> queue missing / stale / suspected / expired accounts for background sync
     (2 concurrent, >=1s apart; 4 concurrent while no catalog is cached)
  -> start login recheck (suspected 401s and auth_required accounts)
  -> if cache is empty, wait for the first non-empty live catalog
  -> mark the normal / ultra / pro partitions "first prewarm pending"
  -> start the first prewarm in the background (up to WARM_WORKER_LIMIT workers
     with WARM_STARTUP_CONCURRENCY bootstraps), without waiting for it
  -> RUNNING
  -> requests without a pinned account wait for the first worker of their pool's
     pending partitions instead of cold-starting another one
  -> a first prewarm with no ready worker only logs WARN; keepWarm tops up every 5s
  -> continue background catalog sync (idle accounts only; upstream 429 and an unreachable
     egress pause globally, egress-limited accounts are deferred) and remaining worker prewarm

request
  -> resolve model and endpoint capability
  -> acquire one PER_ACCOUNT_CONCURRENCY slot
  -> reserve one ACCOUNT_RPM_LIMIT slot (generateContent only)
  -> prepare WAA proof
  -> record generation send (60s window)
  -> send MakerSuite RPC
  -> stream frames
  -> release slot

POST /api/control/stop
  -> cancel launch or active requests
  -> bound catalog sync shutdown to 2s (flush the catalog cache)
  -> close WAA workers
  -> flush buffered cookies, deferred model eligibility, bad-account memory,
     Drive state and today's send counts
  -> bound unfinished lifecycle-transition wait to 12s
  -> STOPPED
```

管理状态字段使用大写服务状态 `STOPPED`、`LAUNCHING`、`RUNNING`。请求状态使用 `queued`、`running`、`completed`、`cancelled`、`failed`。视频状态使用 `queued`、`completed`、`failed`，对应 progress `0` 或 `100`。

模型目录保存在写盘缓存 `runtime/model-catalogs/`：`index.json` 记录每个账户的目录 blob 键、权益、最近一次成功同步、连续失败与下次重试、最近一次被标需要登录的时间与当时认证文件的修改时间（`ar/am`，只为回退旧版本保留：本版本的需要登录记录在账户目录的 `.auth-required.json`，启动时只把晚于它的 `ar` 迁入为停放的疑似），`blobs/` 按内容去重保存 `ListModels` 原文（恢复时用同一个解析器重新解析）与 Build 目录。写盘最多每 30 秒一次，跨进程加锁、先写 blob 再写 index、同目录临时文件加改名；index 损坏时改名为 `index.json.corrupt-<unix>` 保留、按空缓存继续。新 generation（`runtimeGeneration` 表示的一次生成服务实例）装配时一次恢复账户池与协议客户端的目录与权益（含 Pro/Ultra 的 `X-AIStudio-G1-Tier`），权益不符、blob 缺失或版本不符的账户不恢复、排进队列。启动只把缺失、不一致与过期（上次成功 + 24 小时 ×U(0.9, 1.1)）的账户排进后台队列，不再全量同步；后台同步只取空闲账户（有进行中的请求推后 2 分钟），常规 2 并发、两次开始至少间隔 1 秒，完全没有缓存时 4 并发、间隔 500 毫秒；上游 429 与连不上出口（拨号或代理握手失败）全局暂停 30 秒起翻倍到 30 分钟（共用一个指数，连续 10 次成功后清零；暂停原因分别为 `上游 429`、`出口连不通`），出口限流判定成立时该出口的账户推后，其他失败按账户退避 1 分钟起到 6 小时，疑似登录失效、等待复核的账户推后到复核之后；ListModels 返回空列表时账户已有目录就保留原目录，连续 3 次且跨 1 小时才接受。当前 generation 有目录时直接开始后台预热；完全没有目录时等第一个非空结果。后台结果最多每 30 秒合并应用一次。开始首轮预热后重新读取当前缓存，并在持有账户与配置变化锁时把服务状态设为 `RUNNING`，不等首个 Worker。重启不再清掉 `auth_required` 与账号全局冷却（原先由启动全量同步顺带清掉），需要登录的账户由登录复核恢复；后台刷新目录成功同样不清账号的全局冷却（全局每日限额、403 自动暂停等到期自然恢复），管理页刷新目录与验证照旧清。第一轮后台同步只算启动时就到期的缺失账户，重启前同步失败、还在退避中的到期后照常重试；一个目录都没有恢复出来时重启当作一次重试，缺失账户立即同步。删除的账户超过 7 天的条目在每小时一次的清理里从 index 与内存一并删掉。

账户状态：

| 状态 | 调度语义 |
| --- | --- |
| `ready` | 认证有效且存在可用槽位 |
| `busy` | 就绪账户存在独占操作、认证刷新或活动请求；调度仍按 `PER_ACCOUNT_CONCURRENCY` 判断剩余槽位。需要登录或不可用的账户有活动请求时仍显示原状态。每分钟请求已满（`ACCOUNT_RPM_LIMIT`）只让调度把账户当作忙碌，不改变账户状态 |
| `cooldown` | 账户的全局 `*` 冷却仍有效，或至少有一个模型在账户可用的每个启用通道上都在冷却（Playground 键为模型 ID，Build 键为 `build:<模型>`；只有一个通道冷却、另一个通道还能用时仍为 `ready`）；忙碌优先于冷却。状态摘要 `accounts.cooldown` 按同一口径计数；单个模型 scope 的冷却只影响对应请求的候选分类 |
| `auth_required` | 账户级认证失败 |
| `unavailable` | 当前运行时不可用 |
| `disabled` | 配置已停用 |

认证状态写回携带 `authGeneration` 与 `checkedAt`，仅应用账户对象、`authGeneration` 值与时间均匹配当前状态的结果；相同时间以 `ready` 为最终状态。模型访问和冷却写回携带 `modelAccessGeneration` 与 `checked_at`，仅应用 `modelAccessGeneration` 值匹配且时间不早于当前状态的结果；相同时间以 `verified` 为最终状态。账号全局 `*` 上剩余不到 2 分钟的分钟限额或限流冷却，成功写回（包括非生成操作的成功清除）只推进 `*` 的 `checked_at`，不清除这条冷却，等它自行到期；其他冷却照旧被成功清除，包括剩余不少于 2 分钟的冷却与转录上传失败等暂时故障写的 30 秒全局冷却。`verified` 表示该账户已经成功调用对应模型或能力。

`ModelAccessKey(scope, model)` 先移除 `models/` 前缀；空 scope 返回 canonical model ID（规范化模型 ID），非空 scope 返回 `<scope>:<canonicalModelID>`。各能力使用以下值：

| 能力 | scope | 成功记录 |
| --- | --- | --- |
| 普通生成 | `<modelID>` | 规范事件 `EventFinish` 到达时写 `verified` |
| CountTokens | `count-tokens:<modelID>` | 清 scope 冷却，保留普通生成资格 |
| Transcribe | `<modelID>` | 非空 text 或 segments 写 `verified` |
| Live 文本 | `<modelID>` | setup complete 写 `verified`；每次 text 开始一次模型资格检查 |
| Live 音频/图像 | `bidi-media:<modelID>` | media 开始媒体资格检查；Live text 使用普通模型 scope |
| Robotics | `bidi-media:<modelID>` | text 开始模型资格检查 |

Code 7 保留当前 operation scope 的 verified 状态；认证失败更新账户级 `auth_required`。上传、临时文件清理等非生成失败使用全局 `*` 冷却。

普通流式生成在消费到规范事件 `EventFinish` 时写入 verified。正文、reasoning、工具、usage 与首事件用于输出和性能统计；终态前断流、客户端取消或错误保持原有验证状态。

Bidi setup 成功使用 lease（本次会话持有的账户租约）的 `checkedAt`。此后每个会更新模型资格的轮次分配会话内严格递增的 attempt 时间，`turn_complete` 消费对应 attempt 并写入资格。Code 7 不更新模型资格。Bidi 认证成功与 401 使用相同 attempt 顺序，setup 后较晚返回的 401 可以更新账户为 `auth_required`。

确认浏览器进程退出后，将 process 和 Worker 状态设置为 `closed`。关闭失败时保留 Worker、runtime lease、warm 标记与 generation（Worker 实例版本号）；后续 Stop 即使服务状态已经是 `STOPPED`，也会再次执行 Worker reset。Camoufox 关闭阶段上界为 BiDi 3 秒、进程终止与等待 5 秒、profile 删除 2 秒；各阶段错误使用 `errors.Join` 保留。

模型目录 fan-out 绑定当前生成服务的 context。启动失败、启动取消或 Stop 会取消全部目录任务，并最多等待 2 秒确认后台目录协程退出。Stop 遇到尚未完成的 `LAUNCHING` 或其他启动/停止切换时，等待 transition channel（切换完成通知 channel）的上界为 12 秒；该上界覆盖 2 秒目录退出与有界 Worker 清理，超时错误与清理错误使用 `errors.Join` 返回。

请求（生成、Live 会话与转写）的模型不在号池任何账户的目录里（选号以“目录中没有请求模型”失败，不是方法或能力不支持）时，后台立即按权益从高到低（Ultra、Pro、Plus、Free，同档随机）读最多 3 个就绪、空闲账户的目录，读到即停并合并应用；当前请求不等待，照旧返回 404。限频：同一模型名（不分大小写）10 分钟一次，任意模型 1 分钟一次，同时只有一轮；目录同步全局暂停（上游 429 或出口连不通）期间不读，出口限流、疑似登录失效与正在后台同步的账户跳过，读到上游 429 或连不上出口即停（随之全局暂停）。读取复用后台调度器的单账户同步（只在空闲时读，结果写缓存、排下次刷新），不另发其他请求。

按需热替换先启动 pending Worker（正在启动、尚未发布的替代 Worker），再关闭旧 Worker；旧实例成功退出后，替代 Worker 才成为当前 Worker。旧实例关闭和替代 Worker 回收同时失败时，两者都保留等待再次清理，并各占一个活动容量槽；达到容量上限后停止新建 Worker。完整生成服务 Stop/Start 的顺序为：Start 创建新生成服务实例前先重试停止旧实例，旧 PID 未退出时返回停止错误并保留原实例。

管理状态使用 `STOPPED`、`LAUNCHING` 与 `RUNNING`。生成服务未运行（`STOPPED`、`LAUNCHING` 或停止步骤中，管理页侧栏显示 `STOPPING`）时生成与计数端点返回 `503 service_stopped`；停止或重启时被结束的进行中请求（含排队等首轮预热第一个 Worker 的生成请求）同样返回 `503 service_stopped`，请求登记为失败，不记为取消。Code 7 不清除账户或 operation scope 的成功状态。Worker 进程故障、Worker 被替换与协议 Code 5 会重建当前账户 Worker：失败的 Worker 在后台关闭（同一 Worker 版本只关闭一次，关闭前等同账户其他进行中的请求结束，期间该账户不接新请求）。不指定账户、也没有文件绑定的生成请求最多等 2 秒（`PRIMARY_MODELS` 中的模型最多 1 秒且不超过剩余排队预算的四分之一），关闭完成就在原账户重放一次，否则换到其他账户重试；换号时没有其他可用账户则回到原账户，等关闭完成后重放。这次失败计入连续失败上限（5 次）后就不能再换号的请求不再只等 2 秒，一直等关闭完成后在原账户重放；换号次数用完或到连续失败上限时还有没等到关闭就换走的原账户，同样回到原账户等关闭完成后重放；换号后排队等其他账户时原账户关闭完成，即不再排除原账户，按原来的排队位置重新选号，原账户与其他账户哪个先能用就用哪个。回到原账户等待期间请求超时或被取消时按超时（504）或取消结束。指定账户、文件绑定的请求以及 Veo 等关闭完成后在原账户重放一次；Live 不指定账户、还有其他候选时（转录只在协议 Code 5 时；正在后台关闭失败 Worker 的候选不算）同样最多等 2 秒，等不到就换号，否则等关闭完成后重放（转录受 `REQUEST_TIMEOUT` 限制；Live 最多等 `REQUEST_TIMEOUT`，到期返回 503，关闭没有结束时按同一账户重试同样最多等 `REQUEST_TIMEOUT`）。Live 会话建立时取账户租约最多等 `REQUEST_TIMEOUT`（候选都在后台关闭或并发都已占满时），到期返回 503；会话建立后不受这个期限限制。号池中没有任何账户符合请求的模型、方法、能力、通道与权益时按请求本身的原因返回：请求指明模型时为 HTTP 404 模型不存在，否则为 HTTP 400（Gemini status 为 `INVALID_ARGUMENT`）。不指定账户、不绑定文件的生成请求（`generateContent` 与各协议的对话、Interactions 入口）的号池目录列出了请求的模型（选号前已核对），选号却没有候选、这次没有候选就是请求的最终错误时（之前没有失败的尝试；换号用尽后的没有候选按上一次尝试的错误结束，不核对），生成服务先核对一次（`AccountPool.NoCandidateReport`，同一选择条件与目录版本下的结果缓存几秒：模型不在列时 5 秒、在列时 1 秒）：逐个账户核对还有候选时重试一次选号（不占换号次数；候选索引没有候选时先作废它；输入超限后的再试不重试，按输入超限结束），这是兜底，假设的原因是候选索引与账户状态不一致或核对前账户状态刚变化，线上 Omni 只带图片的请求同一秒没有候选、纯文字正常的根因尚未查明；模型不在这个号池的模型列表里（与 `/v1/models` 同口径：目录列出它的账户都因权益、方法或启用的上游通道接不了，例如只启用 Build 时的 Omni、模型的权益要求与账户不符）时按 `NoServingAccountError` 返回 HTTP 404（Gemini status 为 `NOT_FOUND`，OpenAI code 为 `model_not_found`），消息为 `models/<模型> is not available to the accounts in this pool: <原因>. Call ListModels to see the list of available models.`，原因写明是权益（`no account in this pool has a subscription tier that allows this model`）、启用的上游通道（`the enabled upstream channels (build) cannot serve this model`）还是方法，不带 `Retry-After`；模型在列时（没有重试，或重试一次后仍没有候选）返回 HTTP 503（Gemini status 为 `UNAVAILABLE`，OpenAI code 为 `model_unavailable`），消息为 `Model <模型> is listed, but no account in the pool can serve this request right now. Please try again later.`，附 `Retry-After`。管理日志写一行核对摘要（见 [logging.md](logging.md)）。指定账户与绑定文件的选号不核对，照原来的规则返回。号池一侧的暂时性原因返回 HTTP 503（OpenAI type 为 `server_error`，Anthropic type 为 `api_error`，Gemini status 为 `UNAVAILABLE`）：支持请求的账户都处于需要重新登录、不可用或已停用状态，候选账户的 runtime 被其他进程占用，号池为空或模型目录尚未加载；管理日志里的错误逐个列出账户、状态与原因，客户端只收到官方措辞。候选全部冷却时返回 HTTP 429，并在 `Retry-After` 中给出距最早恢复时间的秒数。`PRIMARY_MODELS` 中的模型排队超过 `PRIMARY_QUEUE_WAIT` 仍没有空闲的账号或 Worker 时同样返回 HTTP 429 与 `Retry-After`（排队上限限定在 1 到 30 秒，上限为 0 时 5 秒），不换号；排队上限整个请求共用一份、按实际经过的时间计，换号重试的尝试与退避都算在内，请求自己现场冷启动的浏览器启动时间不计；管理日志、请求列表与用量账本记录“号池繁忙：模型 X 暂时没有空闲的账号或 Worker，请稍后重试”，客户端只收到官方的限流措辞。主用模型按请求的号池查找：`/ultra` 只查 `ULTRA_PRIMARY_MODELS`（默认 `gemini-4-argon`），`ULTRA_EXCLUSIVE=true` 的普通路径只查 `PRIMARY_MODELS`，`ULTRA_EXCLUSIVE=false` 的普通路径先查 `PRIMARY_MODELS`、没有再查 `ULTRA_PRIMARY_MODELS`。按 Ultra 列表命中的请求没有额度时立即返回 HTTP 429 与 `Retry-After`，不在号池里挨个换号：候选全部冷却时立即按全部冷却返回（不再等待 1 分钟内恢复的冷却，降级判定的 Playground 优先选号仍先改为不限通道）；请求中遇到额度 429（输入超过账号上限的 429 不算）后，额度失败分两类计数：每日类（每日限额，以及剩余不少于 15 分钟的冷却）最多再换 2 次账号，限流类（分钟限额、没有额度信息的 30 秒限流）最多再换 5 次；租约账号在请求发出前进入冷却时，只有拦下它的冷却剩余不少于 15 分钟才记一次每日类，短冷却照常换号、不计数。每次额度失败后紧接着的那次选号只用已启动的 Worker，不现场冷启动备用账号，某一类额度失败达到它的换号上限（原因分别为“额度失败已达换号上限”“限流失败已达换号上限”）、其余候选全部冷却、没有已启动的 Worker，或没有其他可换的账号（能服务该模型的账号都已试过、剩下的暂时不可调度，或换号次数用完）时返回 `PrimaryQuotaError`。`Retry-After`：其余候选全部冷却时为最早恢复（不设上限），每日类达到换号上限或没有其他可换的账号时为 5 秒与本请求遇到的最早额度恢复中较早者，限流类达到换号上限时为本请求遇到的限流冷却中最早的恢复（不超过 1 分钟，不知道时 5 秒），没有已启动的 Worker 时为 5 秒，都至少 1 秒。管理日志写明原因、额度失败与限流失败次数、总耗时，客户端只收到与全部冷却相同的官方限流措辞，不含上游原文。租约账号在请求发出前进入冷却（`AccountCoolingDownError`，请求没有发到上游，多半是同账号别的请求刚遇到额度 429）时，任何模型都按已冷却换号，不计入连续失败上限、不退避；普通模型（以及 Ultra 主用模型被剩余不到 15 分钟的冷却拦下、此前也没有额度失败时）不能再换号时返回 HTTP 429，`Retry-After` 为拦下它的冷却的恢复时间；Ultra 主用模型被剩余不少于 15 分钟的冷却拦下时按上文记一次每日类额度失败，以额度不足结束时 `Retry-After` 按上文每日类的规则。所有带 `Retry-After` 的 429 在建议间隔上随机往后加 0 到 min(建议间隔 ÷ 5 秒, 3) 秒（建议间隔不到 5 秒不加），免得冷却一到期所有客户端同时重试。

额度用完改用其他模型（`MODEL_FALLBACKS`，规则 `源模型=目标1|目标2`、逗号分隔，默认 `gemini-4-argon=gemini-4-carbon,gemini-4-carbon=gemini-4-argon`；`MODEL_FALLBACK_SCOPE` 为 `ultra`（默认，只对 `/ultra` 请求，不含 `/pro`）、`all`（含 `/pro`）或 `off`；都可热更新）：实现在生成服务的换号重试外层（`trackedService.generateForModel` 以错误结束、还没有交出任何事件时，见 `app/model_fallback.go`）。触发条件：请求号池在范围内；请求的目录模型 ID（协议层已去掉后缀与 `long-` 前缀，目录别名按号池解析）有规则，规则的源模型与目标同样按号池目录解析别名、比较不分大小写；以额度类错误结束——`AllCoolingError`（含 Ultra 主用模型的立即 429）、`PrimaryQuotaError`（`QuotaFailEgress` 与原因为上游出口限流的除外）、换号到最后仍是按模型的每日或分钟额度 429（整个账号的全局额度除外）、`AccountCoolingDownError`/`ErrAccountCoolingDown`，以及源模型在这个入口只因试用档记录（订阅不含此模型）没有候选的 `NoServingAccountError`（`PlanLimited`，对外 404；与只被需要验证账号挡住一样不带恢复时间，`TRIAL_PLAN_MODE=off` 时不会出现）；不固定账户、没有文件绑定、源模型不在降级判定里、是文本对话生成（没有图片生成、语音、转录、图片或视频设置，输出模态只有文本，不是 Interaction 模型：只看目录 field 79 即 `interactions_api`，能力码 59 是思考摘要 `thinking_summaries`，argon、carbon 带它时照常互相改用）。不触发：参数错误、内容拦截、上游 5xx、超时、取消、`NoServingAccountError`（只因试用档的 `PlanLimited` 除外）、带图 403 等非额度原因，以及 `CapacityBusyError`（号池繁忙：账号有额度只是忙，改用其他模型落在同一批账号与 Worker 上；例外是原因为 `等待额度试探结果` 的，即额度试探进行中、需要冷启动的请求等试探结果超过排队上限或没有排队上限时立即返回的，照常触发，见 `app/quota_probe.go`）。目标按顺序检查，不在请求号池的模型目录里（`EligibleModelsIn`；只因试用档记录不在列时原因写 `号池里没有订阅含此模型的账户`，见 `aistudio.AccountPool.ModelPlanLimitedIn`）、与源模型相同、已经试过、不支持 `generateContent`、不是文本对话模型（含 Interaction 即 Omni）或不支持请求的工具（先对源请求的副本执行 `api.RetargetGenerateRequest` 再按发送前的 `validateRequestedTools` 检查：`-online` 让协议层追加的 `google_search` 按目标的能力重新决定，不算客户端要求的工具）、在降级判定里（`DOWNGRADE_GUARD_MODELS` 覆盖目标且是文本输出：判定只在 `startGenerate` 按源模型建立）时跳过并在请求日志写一行原因；目标不递归套用它自己的规则。改用时请求从源模型入口的请求重新整理：`api.RetargetGenerateRequest` 按 `GenerateRequest.Alias`（协议层记下的客户端原始思考参数、名称后缀的思考等级、`-online`、`long-`）对目标模型重新执行 `applyThinkingAlias`、`-online` 的 `google_search`（协议层追加的先去掉）与 `long-` 判断，`PrefillTail` 在目标不在原生续写名单里时改为补用户消息；`MIN_OUTPUT_TOKENS` 与 `prepareAntiTruncation` 按目标重新判断；流式请求的 `aistudio.StreamStartHold.RestartWait` 让 `awaitStreamStart` 从改用时刻起按 `max(源模型的等待, 目标模型的 StreamStartWait)` 重新等首个事件（合计不超过 `streamStartHoldMax`），目标模型首事件前的错误照常以 HTTP 状态返回；之后按目标模型重新调用 `generateForModel`（选号、排队预算、额度快速失败、换号上限、冷却都按目标模型）。思考签名：`aistudio.ReplaceThoughtSignatures` 处理历史里不是目标模型在改用期间签发的签名——函数调用的换成 `skip_thought_signature_validator`，只有签名、没有其他内容的部分（Anthropic `thinking`/`redacted_thinking` 块转成的部分、Responses `reasoning` 项与 `previous_response_id` 保存的只带签名的思考、Gemini 原生只带 `thoughtSignature` 的部分）整个去掉（只清签名会留下空部分，`encodePart`/`encodeBuildPart` 报“part 必须且只能设置一种内容”），去掉后没有部分的消息一起去掉，其余部分只去掉签名；目标模型在之前改用时交出的签名（`trackedService.fallbackSignatures`，`forwardEvents` 在改用的运行里登记事件上的签名摘要）原样保留；随后按协议层挂在请求 context 上的 `aistudio.ThoughtSignatureRestore`（`server.withThoughtSignatureRestore`）以目标模型的作用域按调用 ID 还原签名缺失或为占位值的函数调用。改用期间登记的签名之后发给别的模型时（`generateForModel` 开头，源模型的运行；范围改为 `off` 或清空规则之后也是）同样按 `ReplaceThoughtSignatures` 换掉，请求日志写一行；没有发生过改用时没有登记，请求原样发送。登记只在进程内、最多 32768 条（按登记顺序淘汰）：重启或淘汰后认不出的目标模型签名原样发给别的模型，上游可能以思考签名无效 400，本服务不按这类 400 重试。跳过校验值与 new-api 的占位值（`PlaceholderThoughtSignature`）照常换成跳过校验值，但不计入日志里换掉的签名数。响应：协议层每个公开 API 请求的 context 上挂一份 `aistudio.ModelSwitch`，生成服务在交出首个事件前写入目标模型，OpenAI、Anthropic、Responses、Interactions 的 `model` 与 Gemini 的 `modelVersion` 按它报告实际使用的模型（流式在收到首个事件后确定）；提交响应头之后才改用时，已写出的部分保留请求的模型（OpenAI 的 role 块与之前的心跳块、Gemini 之前的心跳块、Anthropic 的 `message_start`、Responses 的 `response.created`/`response.in_progress`、Interactions 的 `interaction.created`），之后 OpenAI Chat 与 Gemini 的块（含心跳块）逐块按它更新，Responses 的输出项与 `response.completed`、Interactions 的 `interaction.completed` 按目标模型；函数调用的思考签名按目标模型的作用域登记。所有目标都额度用完或不可用时按源模型原来的错误返回（`modelFallbackExhaustedError` 的 `Unwrap` 为源模型的错误，对外状态码、消息与 `X-AIStudio2API-Reason` 不变；`Error()` 只在源模型的错误后写目标与结果类别；访问日志与账本的模型、账户与通道（访问日志另有生成参数）恢复为源模型运行结束时的值，上游尝试各带所用的模型 `RequestAttempt.Model`），`RetryAt` 为源模型与各目标的建议重试中最早的时刻（额度用完的目标为它的恢复时间，以非额度错误结束但错误带 `RetryAt` 的目标——号池繁忙、出口限流、发出前冷却等——为它建议的重试时间；源模型只因试用档没有候选时按它的 404 返回，不带 `Retry-After`）；改用之后请求超时或取消时按那次的错误结束。

管理操作（新增、登录、验证、批量启用）的单账户同步不受暂停与速率限制，结果照常写缓存、排下次刷新，并立即发布当前快照。需要登录、停用、不可用的账户移出后台队列，恢复就绪后由对照账户池（每分钟一次）或登录复核的放回重新入队；删除账户同时移除它的任务、嫌疑与登录复核记录。目录同步遇到 401 时同样先记疑似登录失效、由登录复核确认，确认前不移出队列。

模型目录投影：

| 规则 | 结果 |
| --- | --- |
| OpenAI | `GET /v1/models` 返回 OpenAI model list |
| Anthropic | `GET /v1/models` 携带 `Anthropic-Version` 时返回 Anthropic model list |
| 单模型查询 | `GET /v1/models/{model}` 按正式 ID、`models/` 前缀、目录别名或后缀别名（含 Omni 视频后缀组合与 NB3 图片后缀组合，见 [图片模型名后缀（NB3）](#图片模型名后缀nb3)）查找，携带 `Anthropic-Version` 时返回 Anthropic model 对象；不存在时 OpenAI 返回 404 `model_not_found`，Anthropic 返回 404 `not_found_error`。NB3 的后缀组合只在 OpenAI 格式与 Gemini 格式下认，携带 `Anthropic-Version` 时不认（与 Messages 不认这些后缀一致，返回 404 `not_found_error`）。`GET /v1beta/models/{model}` 规则相同，返回 Gemini 格式 |
| Gemini | 模型名称使用 `models/<ID>` |
| 多账户同模型 | generation methods 与能力选项取并集 |
| 多账户 token limit | 输入和输出上限分别取正数最小值 |
| 模型别名 | 来自 ListModels field 57 |
| 请求匹配 | model ID/alias、method、capability、AccessModes、账户权益与运行状态决定候选集合 |
| 候选排序 | `verified` 与目标模型首事件耗时用于排序，未验证账户仍可进入候选 |
| capability 约束 | 端点要求的 capability 与账户实时能力同时命中 |

管理模型对象完整字段：

```json
{
  "id": "gemini-example",
  "name": "Gemini Example",
  "description": "...",
  "methods": ["countTokens", "generateContent"],
  "input_token_limit": 1048576,
  "output_token_limit": 65536,
  "capabilities": {"thinking": true, "capability_code_25": true},
  "capability_options": {"aliases": ["gemini-example-latest"]},
  "access_modes": [3, 4],
  "paid": true,
  "build_unary": true
}
```

`build_unary` 只出现在管理目录（`GET /api/models` 与管理事件流的 `models` 事件）：模型需要订阅权益、在 Build 通道只能一次性返回整段回复时为 `true`。服务配置页据此列出可以加入 `STREAM_PLAYGROUND_MODELS` 的模型（只列 `channels` 同时含 `playground` 与 `build` 的模型），见 [Build 通道](build.md)。

OpenAI `GET /v1/models`：

```json
{
  "object": "list",
  "data": [{
    "id": "gemini-example",
    "object": "model",
    "created": 0,
    "owned_by": "google",
    "name": "Gemini Example",
    "description": "...",
    "supported_generation_methods": ["countTokens", "generateContent"],
    "input_token_limit": 1048576,
    "output_token_limit": 65536,
    "capabilities": {},
    "capability_options": {},
    "access_modes": [],
    "paid": true,
    "channels": ["playground", "build"]
  }]
}
```

请求携带 `Anthropic-Version` 时，同一路由返回：

```json
{
  "data": [{"id":"gemini-example","type":"model","display_name":"Gemini Example","created_at":"1970-01-01T00:00:00Z"}],
  "has_more": false,
  "first_id": "gemini-example",
  "last_id": "gemini-example"
}
```

Gemini `GET /v1beta/models` 返回 `{"models":[...]}`，单模型路由直接返回一个对象。字段为 `name`、`baseModelId`（不带 `models/` 前缀的模型 ID）、`displayName`、`description`、`supportedGenerationMethods`、`inputTokenLimit`、`outputTokenLimit`、可选 `capabilities`、`capabilityOptions`、`accessModes`、`paid`、`channels`。`supportedGenerationMethods` 只列模型目录里本服务提供的方法，按目录顺序：`generateContent`、`streamGenerateContent`、`countTokens`（`POST /v1beta/models/{model}:方法`）、`bidiGenerateContent`（Live，只表示本服务自定义协议的 `GET /v1/live`，首帧 `type:"setup"`，见“Live 与 Robotics 公开帧”；本服务没有官方 Gemini Live 的 WebSocket 端点 `/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent`，官方 SDK 的 Live 连接（如 google-genai 的 `client.aio.live.connect`）按这个方法选中模型后连接返回 404，与原先相同）与 `predictLongRunning`（Veo，`:predictLongRunning` 与 `GET /v1beta/operations/{id}`）；`createCachedContent`、`embedContent`、`batchGenerateContent` 等本服务没有的方法不列出，按方法筛选模型的客户端不会选到调用后才返回 `unknown method` 的方法。

`GET /v1beta/models/{model}` 只按 canonical model ID 查找；生成、计数、视频、转录与 Bidi 同时接受 canonical ID 和 `capability_options.aliases` 中的 alias；alias 在调度和发送上游前换成对应的 canonical ID。

管理模型中的 `description`、token limits、capabilities、capability options、access modes、false `paid`、false `build_unary` 与空的 `unavailable` 使用 `omitempty`；`methods` 总是数组，没有方法时为 `[]`（不为 `null`）。OpenAI 和 Gemini 响应始终包含身份、methods 与 token limits，并在 map/slice 非空或 `paid=true` 时增加对应扩展字段。

管理目录合并全部账户的上游实时模型集合，并按 ID 排序，本服务调用不了的模型排在最后。公开目录保留至少一个启用账户具有访问资格、且当前公开协议承载其调用方法的模型；启用 Build 通道时同时包含 Build 独有的可生成模型，`channels` 列出可调用该模型的通道，见 [Build 通道](build.md)。本服务调用不了的模型不列入公开目录（`/v1/models`、`/v1beta/models`，含 `/pro`、`/ultra` 与默认地址合并的补充池模型，也不作为 `MODEL_FALLBACKS` 的目标）。公开目录与管理目录的 `channels` 都按各账户自己的目录与启用的通道判断（与选号相同），不按合并后的条目：合并后没有任何方法的模型按生成请求（`generateContent`）查，Playground 目录没有这个方法接不了，原先仍按 Playground 通道列出（`supportedGenerationMethods` 为空，调用时 404），现在只在启用 Build 通道、有账户的 Build 目录声明了 `generateContent` 时按 `build` 列出；只对付费 API key 开放（`access_modes` 非空且取值都是 1，本服务以账户登录调用，任何订阅权益都调用不了）的模型没有账户能接，原先就不列；各账户目录对同一模型的访问模式不一致（一个不限、一个为 `[1]`，例如 Google 调整访问模式、各账户目录陆续刷新的过渡期）时合并后为 `[1]`，不限的账户照常能接，照常列出。默认地址合并补充池（`EXTRA_POOL_DEFAULT_PAID`）时，生成请求能不能借补充池按同一口径（生成请求）判断：本路由账户的目录列出、却没有账户能生成的模型（例如 Playground 没有方法、只有补充池里 Pro 账户的 Build 能生成，或本路由账户的目录只有 `countTokens`）算作本路由列表之外的模型，按只能由补充池服务借用（原先算作本路由能服务、不借，列出了请求却 404）；补充池账户的目录列出、却没有账户能生成的模型不列出，请求按 404 返回（原先按“模型在列、此刻借不到”返回 503）；`count_tokens` 是否借补充池仍不限方法判断。管理目录照常列出没有通道的模型，看得出原因的标 `unavailable`（合并后的 `access_modes` 取值都是 1 为 `paid_api_key`，合并后没有任何方法为 `no_methods`），这类模型不含 `channels`、排在最后，管理页的 API 试用页与设置页不列它们（参照上游 Mag1cFall/AIStudio2API 5deae85；上游按合并后的条目判断，本服务按账户与通道判断）。直接请求这类模型时选号与对外错误不变：没有方法的按目录里没有这个方法返回 404 `models/<模型> is not found for API version v1beta, or is not supported for generateContent. …`，只对付费 API key 开放的按号池里没有权益相符的账户返回 404；没有方法的模型带思考等级后缀（如 `-low`）或 `long-` 前缀的写法不再按模型列表换成正式模型名，仍返回 404 与同样的说明，只是说明里原样写请求的名称（与目录里没有的名称相同，原先写去掉后缀的正式模型名；只对付费 API key 开放的模型原先就不在模型列表里，这类写法与原先相同），去掉后缀的名称在目录里，不触发缺少模型时的后台读目录。`access_modes` 含 1 以外取值的模型照常按账户权益判断；这一项只设在管理目录的副本上，账户目录、目录写盘缓存与账户目录指纹不变。短期冷却和忙碌状态由请求调度处理。多账户同 ID 的 methods、capabilities、capability options 和 access modes 取并集，`paid` 取逻辑 OR，正数 token limit 取最小值。调度使用上游 methods、capabilities、access modes、账户权益和当前运行状态。

主要请求格式：

| 端点 | 必需字段 | 主要结果 |
| --- | --- | --- |
| `/v1/chat/completions` | `model`、非空 `messages` | Chat completion 或增量 chunk |
| `/v1/responses` | `model`、`input` | Response object 或 `response.*` 事件 |
| `/v1/files` | multipart `file`、`purpose` | OpenAI file object |
| `/v1/messages` | `model`、非空 `messages`、`max_tokens`（`0` 只做预热、不调用上游） | Anthropic message 或 message 事件 |
| `:generateContent` / `:streamGenerateContent` | 非空 `contents` | Gemini candidates、usage 与 grounding metadata |
| `/v1/images/generations` | `model`、`prompt`，`n` 为 1～4 | 默认同时带 `b64_json` 与 data URL，`response_format` 明确要求时只给一种 |
| `/v1/images/edits` | multipart 或 JSON：`model`、`prompt`、至少一张图片，`n` 为 1～4 | 同上 |
| `/v1/audio/speech` | `model`、`input` | WAV、PCM 或 MP3 body |
| `/v1/audio/transcriptions` | multipart `file`；`model` 默认 `gemini-3.5-transcribe` | 文本或转录 JSON |
| `/v1/videos` | `model`、`prompt` | 长任务对象，随后轮询并下载内容 |

Anthropic assistant prefill 以最后一条 `assistant` message 表示。AI Studio 当前没有对应生成前缀字段，`/v1/messages` 与其他三个入口一样按续写处理（`prepareGenerate`，模型名后缀解析之后按规范模型 ID 决定）：接受以 model 轮结尾的模型（`aistudio.NativePrefillModel`：`gemini-3.1-pro-preview`、`gemini-pro-latest`、`gemini-3.1-flash-lite`、`gemini-3-flash-preview`、`gemini-nano-banana-2.1`、`gemini-3.1-flash-image`、`gemini-3.1-flash-lite-image`、`gemini-3-pro-image`、`gemini-2.5-flash-image` 与 `gemma-` 前缀，取自上游 Mag1cFall/AIStudio2API 的名单）原样以模型轮结尾发送（`GenerateRequest.PrefillTail`），由模型从这段文字结尾原生续写；其余模型在历史末尾补一条请模型从上一条消息结尾处接着写、不重复已有内容的用户消息（`aistudio.PrefillContinuationPrompt`）。Omni 经 CreateInteractionStream 编码，不在名单里。名单内的模型上游仍返回 400 且说明含 `model turn`、`ending with a model`、`last turn`、`final turn` 或 `last message`（如 “Requests ending with a model turn are not supported”）时——无论是发送时的 HTTP 400 还是流尾 400、只要客户端还没收到内容——同一请求改回补用户消息重发一次（不占重新生成次数，但与重新生成一样先经 `AccountLease.ReserveRegeneration` 占每分钟名额与出口令牌；账号已冷却、名额已满或出口不准入时不在本次尝试重发，写一行说明并交出 `*aistudio.PrefillRetryError`（`Unwrap` 为上游的 400，流尾 400 时作为首个事件），app 层按可换号的错误处理：不冷却、不计入连续失败上限与出口判定、不占换号次数，不固定账号的请求换号、指定账号的请求在原账号再试，每个请求最多 2 次，下一次尝试经 `applyPrefillMemory` 补用户消息），写一行请求说明，并按模型与通道记住 1 小时（不重发时同样记住），期间同模型同通道直接补用户消息。带 `long-` 前缀时按去掉前缀（与各后缀）后的目录模型判断；`PrefillRetryError` 的换号只用于不带续写的普通请求与 long- 请求的第一轮，续写的第二轮起被拒时在这一轮内改补用户消息重发（见“自动续写”），两者共用同一份名单、拒绝判断与记忆。计数接口照旧补用户消息后计数。以工具调用结尾的历史仍按缺少工具结果处理。NB3 的放大与分层 SVG 任务真的发送时不发补的这条用户消息（见 [Gemini GenerateContent](#gemini-generatecontent) 一节）。

模型历史里上游不接受的内联媒体：五个生成入口与两个计数入口整理分轮的第一步（`normalizeTurnSplits`，在恢复本服务媒体链接之后，在预填充判断、Drive 上传与 WAA binding 之前）检查 assistant（model）消息里的内联媒体，参照上游 Mag1cFall/AIStudio2API e4e958b、92c47fb，按本服务的情况改写：按文件头认得出的图片（PNG、JPEG、WebP、HEIC、HEIF、BMP、TIFF）保留，MIME 改成标准写法（`image/jpg`、`application/octet-stream` 等标错类型的图片原先每轮都被拒）；GIF 原样保留（Omni 在选号前转成 PNG，其他模型原样发送）；其余按上游的类型表处理：`text/*`，JSON、ipynb、PDF、zip、HWP、Office 与 ODF 文档，AAC、AIFF、A-law、FLAC、L16、M4A、MP3、MP4、MPEG、μ-law、OGG、Opus、PCM、S16LE、WAV（含 `audio/wave`、`audio/x-wav`）、WebM 音频，MP4、MPEG、MOV、QuickTime、AVI（`video/avi`）、FLV、MPG、WebM、WMV（`video/wmv`）、3GPP 视频，PNG、JPEG、WebP、HEIC、HEIF 图片；按去掉参数的基础类型判断（AVI、WMV 的另一种写法 `video/x-msvideo`、`video/x-ms-wmv` 按表里的 `video/avi`、`video/wmv` 算：本服务媒体目录提供 `.avi`、`.wmv` 时用这两种写法，Omni 回传自己生成的这类视频链接恢复出的就是它们），发出的 MIME 原样不改（如 `audio/L16;codec=pcm;rate=24000`），在表里且数据不为空的保留，其余（`application/octet-stream` 的二进制、AVIF、7z、Matroska、`audio/x-m4a` 等）去掉。去掉的 part 带思考签名时留一个只带签名的 part；从本服务媒体链接恢复的换回恢复前的链接文本，与恢复时拆开的前后文本合并回一段；去掉后没有内容的 assistant 消息整条不发（前后的 assistant 消息照常合并，末尾的这种消息去掉后不再按预填充补续写提示）。用户消息与工具结果里的媒体不动。原先这类媒体原样发出、上游返回 400，客户端每轮都回传同一段历史，整段会话从此每轮 400，Playground 上每次尝试还先把它上传 Drive。生成请求去掉了媒体时在请求日志写一行 WARN `模型历史里有 <N> 个上游不接受的内联媒体，已去掉、不发给上游（…） | 类型=<基础类型> <个数>、…`，只写个数与去掉参数的类型，不写媒体内容；Gemini `countTokens` 与 Anthropic `count_tokens` 计数的内容与生成请求发出的相同（只回总数，不像上游那样按原位置还原逐轮计数）。上游对 assistant 消息里的 BMP、TIFF、GIF 收不收没有核实，这三种维持原样。

模型历史里的 SVG（Gemini 原生与 OpenAI Chat 入口，含 Gemini `countTokens`，计数与实际发送的内容一致；另有 Responses 里用了[出图写法](#responses-的出图写法)的请求）：assistant（model）消息里模型生成过的 SVG（Nano Banana 3 的分层 SVG 等）在恢复本服务媒体链接之后（从链接恢复出的也算）、整理分轮之前改成一段 ```` ```svg ```` 源码文字 part（`svg_history.go`），模型读到的是源码，能接着改。三种写法都改：Gemini 原生 model 轮的 `inlineData`、Chat assistant 消息里结构化的 `image_url` data URI（这两种解析时声明的类型不是文本、内容却是文本，已按 `text/plain` 内联，原先在 Playground 上每次尝试先上传 Drive；内容判不成文本、仍为 `image/svg+xml` 的原先由上一段的整理去掉并写 WARN），以及正文里的 Markdown 图片 `![…](data:image/svg+xml;base64,…)`（原先整段 Base64 当文字发回，见下文 Markdown 图片的拆分）。判断：去掉参数的类型为 `image/svg+xml` 或 `text/plain`，数据是合法 UTF-8，去掉 BOM 与前后空白后以 `<svg` 或 `<?xml` 开头，且第一个元素是 `svg`（跳过 XML 声明、处理指令、注释与 DOCTYPE，`<svg` 后紧跟空白、`>` 或 `/`），不超过 256 KiB（约 6～8 万 token）；超过上限的、声明为 SVG 而数据是 PNG 等图片的、根元素不是 `svg` 的 XML 文档（draw.io 的 `mxfile`、XHTML 等）不改，照旧按上一段与 Markdown 图片的规则处理；Markdown 写在围栏代码或行内代码里的同样不拆。带思考签名的保留签名。换成文字 part 而不是上游原项目的 `text/plain` 内联块：内联块在 Playground 上要先上传 Drive，文字 part 不涉及上传。用户消息与工具结果里的 SVG 不动，照原先的规则发送。改了内联数据形式的 SVG 时生成请求在请求日志写一行 INFO `模型历史里有 <N> 个 SVG 改为源码文字发送`（Markdown 形式在解析请求时改写，不计入）。SVG 源码作为文字进入 WAA binding 原文（`bindingPrompt` 本身不变）：原先内联数据形式的这段 SVG 作为附件进入（上传 Drive 后为文件 ID，没有 Drive 授权时为原字节的 Base64），Markdown 写法整段 Base64 文字进入，现在都是源码文字。Messages、Interactions 入口与没有用出图写法的 Responses 请求不做这一步，发往上游的内容与原先相同（内容是文本的 SVG 照旧按 `text/plain` 内联，判不成文本的照旧去掉并写 WARN，Messages 正文里的 Markdown SVG 照旧当文字发送）。

流式请求在写出响应头前等待首个事件：首个事件之前出现的参数错误、无可用账号、全部冷却、号池繁忙、额度不足、模型过载、降级拒绝等错误按非流式返回 HTTP 状态与官方格式的错误对象；等待期内没有事件时照常开始推流，之后的错误在流内返回。带排队上限的请求（请求号池对应的 `PRIMARY_MODELS`、`ULTRA_PRIMARY_MODELS` 里的模型，以及 `OTHER_QUEUE_WAIT` 开启时的其他模型；上限为 0 的除外）从开始就扣住响应头（`StreamStartHold.Pin`），直到首个事件或从调用生成服务算起满 50 秒，代价是首个事件来得慢的请求最晚 50 秒才写出响应头。其余请求按 `StreamStartWait` 等待，至少 10 秒：排队上限为 0 的主用模型与没有出口限流时 `OTHER_QUEUE_WAIT=0` 的其他模型为 10 秒，出口限流期间其他模型为出口排队上限加 5 秒（35 秒）；按 `MODEL_FALLBACKS` 改用的目标模型（没有成功、源模型再来一轮时重新扣住）从改用时刻起按它自己的排队上限（其他模型为 `OTHER_QUEUE_WAIT` 与出口限流时的出口排队上限中较长者）加 5 秒重新计，它的排队、现场冷启动、出口排队与尝试对这段等待的延长照旧（`StreamStartHold.Extend`、`BeginColdStart`、`BeginAway`），合计仍不超过 50 秒，见本节后面的“首个事件之前扣住响应头”。

响应头已写出、还没有交出任何事件的请求（只写过心跳）不提前放弃：到了排队截止时间时继续排队，最晚到首事件前期限（`REQUEST_TIMEOUT`）之前 1 分钟；以额度不足、候选全部冷却、出口限速、等额度试探结果超限、租约账号发出前已冷却或模型过载结束时，等一会儿用同一个模型重新选号、发送。仍然没有结果时照旧以流内错误结束，错误对象、文案与没有这些规则时相同。同时这样等的请求数有上限，满了立即在流内报错。写出过任何内容事件之后不重来。已经写出的心跳不受影响，客户端看到的仍是同一条流。规则见 [development.md](development.md) 的“首个事件之前的等待”。

工具续调（协议层整理后的历史从最后一条往前看，先遇到函数结果、还没有遇到模型消息，`aistudio.ToolFollowUp`）的错误对象、状态码、`Retry-After` 与原因头都与其他请求相同，不同的只是等多久：带排队上限的工具续调排在同一个号池同一个模型的新问题前面，排到请求到达后 45 秒（配置的排队上限更长时按它，`REQUEST_TIMEOUT` 更短时为期限前 5 秒），那时同时这样等的请求数没到上限就接着排，最晚到首事件前期限之前 1 分钟，否则返回 HTTP 429；其他模型按出口限速排队时同样如此，不按出口排队的 30 秒上限结束。流式请求接着排时满 50 秒照常提交响应头、写心跳；非流式请求没有先写出的响应头，始终以 HTTP 状态结束，第一个字节可能晚到首事件前期限之前 1 分钟。响应头还没写出时以额度不足、候选全部冷却等结束的，下一轮能在 35 秒之前开始就用同一个模型再选号、发送。

临近每日额度重置（太平洋时间零点）、那时有已启动的账号恢复时，带排队上限的请求等到重置，不返回 429：新问题在重置前 3 分钟内到了排队上限或候选全部冷却时，工具续调在重置前 5 分钟内候选全部冷却时。重置在请求到达后不到 40 秒的，最多等到到达后 45 秒，仍以 HTTP 状态结束；更晚的占用上面说的数量上限（新问题最多用到恢复的槽位数的三分之二），流式请求满 50 秒照常提交响应头。错误对象、状态码、`Retry-After` 与原因头都不变。

既没有系统提示也没有对话内容的请求在选择账户前返回 400。

四套生成入口共享同一规范请求，输入映射如下：

| 能力 | OpenAI Chat | OpenAI Responses | Anthropic | Gemini |
| --- | --- | --- | --- | --- |
| system | `system` / `developer` messages | `instructions` 和 system/developer message items | `system` 字符串或 text blocks | `systemInstruction` text parts，以及 contents 里 role 为 `system`/`developer` 的消息（见 Gemini GenerateContent） |
| text | 字符串或 text content part | 字符串、message item | 字符串或 text block | Part `text` |
| image/document | Base64 data URL、`file_id` | `input_image`、`input_file` | base64、URL 或 file source；document 另有 text 与 content source | `inlineData`、`fileData` |
| audio input | `input_audio` Base64 | message content 中的 `input_audio` | base64 document source | `inlineData` |
| YouTube | `video_url` / `input_video` | `input_video` | URL source | `fileData.fileUri` |
| function call | assistant `tool_calls` | `function_call` item | `tool_use` block | `functionCall` Part |
| function result | tool message | `function_call_output` item | `tool_result` block | `functionResponse` Part |
| structured output | `response_format` | `text.format` | `output_config.format`、`output_format` | `responseMimeType` 与 response schema |
| thinking | `reasoning_effort` 或 `reasoning.effort` | `reasoning.effort` | `thinking.budget_tokens`、`output_config.effort` | `thinkingConfig` |

Gemini 附件与 `predictLongRunning` 的图片输入接受 `inlineData` / `inline_data`、`fileData` / `file_data`、`mimeType` / `mime_type` 和 `fileUri` / `file_uri`。同一别名对同时出现时，外层优先选择驼峰对象，内层优先选择非空驼峰值。

媒体 Base64 输入接受标准和 URL-safe 字母表、可选的 `=` 填充，以及 `data:<MIME>;base64,` 前缀。GIF 内联图片和 OpenAI 视频 `input_reference` 表单附件提取首帧，按逻辑画布尺寸与帧偏移编码为 PNG 后发送。透明首帧保留透明背景；不透明首帧的未覆盖区域使用全局色表中的背景色。

OpenAI Chat 与 Anthropic 省略转换后没有 parts 的空历史消息；纯空白文本、工具调用、工具结果及媒体保留原有内容。

生成参数映射：

| 参数 | 规则 |
| --- | --- |
| OpenAI max tokens | `max_completion_tokens` 优先于 `max_tokens` |
| Anthropic max tokens | `max_tokens` 映射 generation config field 4 |
| Gemini max tokens | `maxOutputTokens` 映射 generation config field 4；NB3 范围的模型目录不带能力码 64 时不发送（写一行请求说明）；不在范围的图片模型没有码 64、目录没有输出上限、客户端也没给时不发送（原先本地报错，写一行请求说明），客户端给了照旧发送 |
| temperature / topP / topK / seed | 映射 generation config fields 5 / 6 / 7 / 19 |
| stop sequence | 映射 generation config field 2 |
| stop sequence 命中 | 协议核心在正文事件流中匹配并返回实际命中的序列；最多 32 个、单个最长 1024 字节，超过时返回 400 |
| structured output | MIME type 映射 field 8，Schema 映射 field 9 |
| Gemini `mediaResolution` | 映射 generation config field 18；Build 发送枚举名 |
| Gemini `safetySettings` | 映射 GenerateContent field 3；Build 发送 `safetySettings`；OpenAI Chat、Responses 与 Anthropic 没有对应字段，按默认值发送（非图片模型四类 `OFF`，图片模型不发送） |
| OpenAI Chat `n` | 仅接受省略或 `1` |
| OpenAI Chat `parallel_tool_calls` | `false` 时一次回复最多一个函数调用（见上文工具选择） |
| OpenAI Chat `logprobs` / `top_logprobs` / `logit_bias` | 上游没有对应参数，任何取值都忽略；不返回对数概率，非流式 choice 的 `logprobs` 恒为 `null` |
| OpenAI Chat frequency / presence penalty | 上游没有对应参数，任何取值都忽略（SillyTavern、LobeChat 等客户端常带非 0 值） |
| OpenAI Chat function `strict` | `true` 时核对上游返回的参数（见上文工具选择） |
| Responses `parallel_tool_calls` | 写入响应元数据；`false` 时一次回复最多一个函数调用 |
| Responses `truncation` | 省略、`disabled` 或 `auto`；`auto` 在本地估算超过模型输入上限一半时按 CountTokens 权威计数，超出上限则从最早的完整轮次开始删除（不拆开工具调用与结果，最多计数 6 次），最新一轮本身超限时返回 400 |
| Responses function `strict` | `true` 时核对上游返回的参数 |
| Responses `store` | 省略或 `true` 时保存续接节点：写进状态库（`runtime/requests.db` 的 `response_states` 表），服务重启后仍可续接，表里是明文对话（见下文“续接状态”）；`false` 只返回本次结果，不保存节点、也不写库（不让对话落盘的唯一办法） |
| Gemini frequency / presence penalty | 上游没有对应参数，任何取值都忽略 |
| Gemini `candidateCount` | 仅接受省略或 `1` |
| Gemini `responseLogprobs` / `logprobs` | 上游没有对应参数，任何取值都忽略，响应不含 `logprobsResult` |
| Gemini `googleSearchRetrieval` | 接受任意对象，映射为 Google Search；`dynamicRetrievalConfig`（旧版动态检索阈值）没有对应参数，忽略 |
| Gemini snake_case 工具键 | `function_declarations`、`google_search`（含 `search_types`）、`google_search_retrieval`、`url_context`、`code_execution`、`google_maps`、`image_search` 与 camelCase 写法相同（见上文函数与 Google 工具）；原先悄悄丢掉 |
| OpenAI Chat 函数 `googleSearch` / `codeExecution` / `urlContext` | 没有声明参数时按 new-api 的约定映射为 Google Search、Code Execution、URL Context（见上文函数与 Google 工具）；原先当作函数声明 |
| Anthropic `thinking` | `enabled` 携带 `budget_tokens`，支持 thinking budget 的模型直接写入预算，只支持 thinking level 的模型按 0、1024、8192 以内与更大预算分别使用 minimal、low、medium、high；`adaptive` 使用模型默认思考 |
| Anthropic thinking capability | 模型既不支持 thinking budget 也不支持 thinking level 时形成 `invalid_request_error`；非流式返回 HTTP 400，流式返回 Anthropic error event |
| Anthropic thinking type | `disabled` 按最低思考强度（minimal）生成，不返回思考正文（保留思考签名），优先于 `output_config.effort`；未知 type 返回 `400 invalid_request_error` |
| Anthropic 结构化输出 | `output_config.format` 与 beta 写法 `output_format` 为 `{type:"json_schema",schema}`，两者同时出现时以 `output_config.format` 为准；映射为与 OpenAI `response_format` 相同的 JSON 模式与 response schema（Playground 无法编码的 Schema 同样降级，仍按 JSON 输出）；`schema` 为 `null` 或省略时只保留 JSON 模式；其他 `type` 返回 `400 invalid_request_error` |

### 多服务器：管理接口与节点内部接口

多服务器（`CLUSTER_MODE`，见 README“多服务器（预览）”、[cluster.md](cluster.md)、[development.md](development.md#多服务器模式与认领闸门c2)）有两组接口：管理接口 `/api/cluster/*`（与其他管理接口同一条处理链：同源检查 → 管理令牌或密码 → 控制面中间件（`no-store`、正文上限），`clusterControl` 包在原路由外面）与节点内部接口 `/internal/cluster/v1/*`（只在节点上注册，主控经 SSH 隧道调用）。C2 有摘要、设置、状态与认领，C3 加服务器页的节点接口、查看节点、`node-settings` 与节点上的分发器（各在下面单独的一小节）；认领的调用方、账户迁移与请求转发在 C4。集群模式关闭时 `clusterControl` 原样交给原路由（`/api/cluster/*` 与其他没有注册的路径一样 404），不注册 `/internal/cluster/v1/`（请求照旧落到管理页），公开 API 的处理链也没有惰性节点那一层：与加入多服务器之前逐字节相同。

管理接口：

| 方法与路径 | 模式 | 成功时 |
| --- | --- | --- |
| `GET /api/cluster/summary` | 主控、节点 | 主控：`{"mode":"controller","controller_id":"c-…","nodes":0,"local_accounts":N,"warnings":[]}`。`nodes` 为 `state.json` 里登记的节点数，`local_accounts` 为归属表里属于本机的账户数（含目录已被手动删掉、记录还在的），`warnings` 为以主控启动或热开启时的权限修正提示、归属表上次没写完（已重新写好）与 IP 池为静态不固定的提示，另有节点管理的提示（权限修正、某台节点的秘密文件读不出来、删除节点时本机的文件没有删干净；相同的只列一次，没有时为 `[]`）。节点：`{"mode":"node","node_id":"n-…","controller_id":"c-…","claimed":false,"inert_reason":"unclaimed"}`。`inert_reason` 为 `unclaimed`（等主控认领）或永久惰性的原因 `mode_mismatch`、`identity_missing`、`identity_invalid`、`epochs_invalid`，认领之后为空串；身份缺失或无效时两个 ID 为空串 |
| `GET /api/cluster/settings` | 主控 | 全部设置：`{"mode":"controller","browsers_per_core":3,"browser_mem_gb":0.9,"mem_reserve_gb":6,"browser_nice":5,"from_environment":[],"public_key":"ssh-ed25519 … aistudio2api-controller-c-…","fingerprint":"SHA256:…","mode_invalid_in_file":false}`。四个容量键为生效值（`.env` 与进程环境变量；没有设置或写错时为默认值 3、0.9、6、5）；`from_environment` 为进程环境变量里设了（去掉首尾空白后不为空）、不能在线修改的多服务器键名（按名字排序）；`public_key`、`fingerprint` 为主控公钥行与指纹，第一次添加服务器之前为空串；`mode_invalid_in_file` 为 `.env` 里的 `CLUSTER_MODE` 写错了（主控因 `state.json` 照常运行）。只读：不建目录、不改权限 |
| `PUT /api/cluster/settings` | 主控 | 只改请求里写了的项：`mode`、`browsers_per_core`（1～16 的整数）、`browser_mem_gb`（0.2～8）、`mem_reserve_gb`（0～64）、`browser_nice`（0～19 的整数），一项都没写时 400。在写 `.env` 的锁内读文件里的多服务器设置、只改要改的键再整体写回（`config.SaveClusterSettings`：其余配置键与没写的多服务器键按文件里原有的值写回，不并入进程环境变量、不补写文件里没有的键；与管理页保存一样按配置键的顺序整体重写，注释与程序不认识的键去掉）；取值与文件里的相同时不写。每个改了的键写一行 `多服务器设置已保存 | <键>=<值>`，写了文件时审计 `settings.update`，放开锁之后热切换。返回热切换之后的全部设置（同 `GET`）；`{"mode":"off"}` 关闭主控模式，返回 `{"mode":"off"}`。`{"mode":"controller"}` 只在 `.env` 里的模式写错了时写进文件。请求里不认识的字段忽略 |

节点上除 `summary` 以外的 `/api/cluster/` 路径、主控上方法不对与没有的路径都交给原路由（404）。错误为管理接口的 `{"error":{"code","message"}}`（中文文案，不带服务器上的绝对路径）：

| HTTP | code | message | 出现在 |
| ---: | --- | --- | --- |
| 400 | `invalid_request` | 解析错误 | `PUT /api/cluster/settings` 的请求体不是合法 JSON |
| 400 | `invalid_config` | `CLUSTER_MODE 必须是 off、controller 或 node` | `PUT /api/cluster/settings` 的 `mode` 为空或不认识，或五项都没写 |
| 400 | `invalid_config` | 键与范围，如 `CLUSTER_BROWSER_NICE 必须是 0 到 19 的整数` | `PUT /api/cluster/settings` 的容量键取值不对（不回显取值） |
| 400 | `invalid_config` | 账户目录的要求，如 `集群模式要求账户目录（AISTUDIO_AUTH_STATES）是单个目录，不能是逗号分隔的多个路径` | 主控的 `PUT /api/config` 把 `auth_states` 改成多个路径、单个认证文件或某个账户目录本身（`.env` 不改） |
| 409 | `cluster_node_mode_managed` | `节点模式只能由主控装机写入` | `PUT /api/cluster/settings {"mode":"node"}` |
| 409 | `cluster_mode_from_environment` | `CLUSTER_MODE 由进程环境变量设置，要在启动环境里修改` | `{"mode":"off"}`，而进程环境变量的 `CLUSTER_MODE` 去掉首尾空白后不为空 |
| 409 | `cluster_setting_from_environment` | `<键> 由进程环境变量设置，要在启动环境里修改` | `PUT /api/cluster/settings` 要改的容量键在进程环境变量里设了 |
| 409 | `cluster_mode_invalid_in_file` | `.env 里的 CLUSTER_MODE 写错了：请同时选择模式一起保存，或先改正 .env` | `PUT /api/cluster/settings` 没有写 `mode`，而文件里的模式写错了（不写文件） |
| 409 | `cluster_nodes_hold_accounts` | `还有节点持有账户，不能关闭主控模式` | `{"mode":"off"}`，而归属表里有属于节点的账户（账户从 C4 起才分给节点，C3 不会出现）。只登记了节点、节点上没有账户时可以关闭 |
| 409 | `config_unreadable` | `现有配置文件读取失败，未保存（请先修正 .env）: <错误>` | `PUT /api/cluster/settings`，而现有 `.env` 读不出来（`GET` 为 `现有配置文件读取失败（请先修正 .env）: <错误>`） |
| 409 | `cluster_unclaimed` | `集群节点：等待主控分配，认领之后按 AUTO_START 启动` | 认领之前的节点上 `POST /api/control/start`（在设置“期望运行”之前拒绝；进程启动时节点不自动启动） |
| 409 | `cluster_node_inert` | `集群节点：节点保持惰性，不会启动生成服务 \| 原因=<中文原因>` | 永久惰性的节点上启动生成服务 |
| 409 | `cluster_node_managed` | `集群节点：账户由主控管理，不能在节点上添加、导入或删除` | 节点上 `POST /api/accounts`、`POST /api/accounts/import/chrome`、`DELETE /api/accounts/{id}`、`POST /api/accounts/bulk-delete` |
| 409 | `cluster_node_key_managed` | `集群节点：监听地址、公开 API 密钥与账户目录由主控管理，不能在节点上修改` | 节点上 `PUT /api/config` 改了 `listen_addr`、`proxy_api_key` 或 `auth_states`（按 `.env` 读出的值比较，不按 `--auth` 等命令行覆盖；`.env` 读不出来时放行，由保存本身回 `config_unreadable`） |

公开 API：认领之前与永久惰性的节点对 `/v1`、`/v1beta`、`/pro`、`/ultra`、`/trace` 一律回 503（官方措辞 `The service is currently unavailable.`，按请求协议的错误体），带 `X-Cluster-Retryable: unclaimed`（等主控认领）或 `inert`（永久惰性），不带 `Retry-After` 与 `X-AIStudio2API-Reason`；这一层在 API key 校验之后（没有密钥照常 401，请求日志照常写），`/health` 不受影响。主控转发（C4）据此判断能不能换一台重试，C4 另加其他取值。认领之后照常服务。

节点内部接口（`api.ClusterInternalHandler`）直接挂在根路由上（不经过公开 API 与管理页的处理链，不写访问日志），只在节点身份有效的节点上注册：可认领的，以及永久惰性里的 `mode_mismatch`、`epochs_invalid`；身份缺失或无效的节点没有令牌，与单机一样不注册。每个请求依次：

1. 来源（`RemoteAddr`）必须是回环地址，否则 403 `cluster_loopback_only`（`集群：节点内部接口只接受本机回环地址的连接`），不看令牌：主控经本机隧道访问节点，这是纵深防御，真正的防线是令牌；
2. 请求头 `X-Cluster-Token` 与 `node.json` 的节点令牌按常数时间比较（`crypto/subtle`），没有或不符时 401 `cluster_token_invalid`（`集群：节点令牌不符`），节点写一行 `集群节点：内部接口令牌不符，已拒绝 | 来源=<IP>`（每分钟至多一行，不写令牌）；
3. 路由：

| 方法与路径 | 请求 | 成功时 |
| --- | --- | --- |
| `GET /internal/cluster/v1/status` | — | 200 `NodeStatus` |
| `POST /internal/cluster/v1/status` | 正文可选（64 KiB 以内）：`{"controller_id":"c-…","cluster_proto":"1.0","ack_seq":12}`，前两项写了的由节点校验（不对时与认领相同的 409）；`ack_seq` 见下面“端口变化的确认收到” | 200 `NodeStatus` |
| `POST /internal/cluster/v1/node-settings` | `{"browser_nice":5}`（必填，64 KiB 以内；C3） | 200 `{"applied":true,"browser_nice":5}` |
| `POST /internal/cluster/v1/claim` | `Claim`（16 MiB 以内） | 200 `ClaimResult` |

其余路径与方法回 404 `not_found`（`集群：没有这个节点内部接口`），包括计划附录 A 里的 `accounts/detach`、`accounts/bundle`、`accounts/attach`、`accounts/staged/commit`、`accounts/staged/discard`、`accounts/auth-update` 与 `owner`（C4）。正文超过上限 413 `request_too_large`，读不出来或不是 JSON 400 `invalid_request`，不认识的字段忽略。每个响应带 `Cache-Control: no-store`；错误为 `{"error":{"code","message"}}`（中文文案，不带服务器上的绝对路径，令牌从不回显），状态码与代码取错误本身，没有时 500 `internal`。回答里的列表一律写成 `[]`、端口计数写成 `{}`，不写 `null`。协议版本 `cluster_proto` 为 `主版本.次版本`（本机 `1.0`）：主版本不同的两端不对接，次版本只增加对端可以忽略的字段。

认领（`cluster.Claim`）：

```json
{"controller_id":"c-…","cluster_proto":"1.0","assign_version":1,
 "accounts":[{"id":"a@example.com","epoch":1}],"owned_ports":[10001],"spare_ports":[10002],
 "browser_nice":5,"settings_digest":"sha256:<sha256>"}
```

- 校验（400 `invalid_request`，文案只回显账户 ID 与端口）：`assign_version` 至少为 1；账户不超过 100000 个，ID 合规、epoch 至少为 1、不重复；`owned_ports`、`spare_ports` 都在 1～65535、各自不重复（同一个端口可以同时出现在两边，本机拥有的端口为两者的并集）；`browser_nice` 可选，-20～19（只校验、不应用：节点上浏览器的 nice 经 `node-settings` 下发）；`settings_digest` 可选，C2 忽略。
- 之后依次：永久惰性的节点 409 `node_inert`（`集群节点：节点保持惰性（<中文原因>），不接受认领`）；`controller_id` 与 `node.json` 里的不同 409 `controller_mismatch`（`集群：认领来自另一个主控`）；`cluster_proto` 写法不对或主版本不同 409 `proto_mismatch`（`集群：协议主版本不同（本机 1.0）`）；另一个认领正在进行时 409 `node_busy`（`集群节点：正在认领或迁移，稍后重试`，不排队）。
- 第一次认领（节点还是惰性实例）：对账（不归本机或本机 epoch 比认领的小的账户目录移进 `runtime/cluster/stale/`，不联系上游）→ 按认领设好本机拥有的端口 → 装配真实账户目录的实例并换上 → 按 `AUTO_START` 启动。对账或装配失败时 500 `claim_failed`（`集群节点：认领失败：<原因>`），节点保持惰性，可以再发。认领不随请求取消（主控断开、超时时节点照样做完，之后查询状态或重发），只有进程退出打断装配；认领期间在节点的管理页按了停止的，认领照常完成、不按 `AUTO_START` 启动。回答在这些步骤都做完之后才返回：`AUTO_START=true` 时包括生成服务启动（准备模型目录，没有目录缓存时等第一个账户读取目录），启动失败只写日志、认领照常成功。
- 已认领的节点再收到认领：`assign_version` 比已认领的小时 409 `assign_version_older`（`集群：分配版本比本机已认领的旧`）；扫描不了账户目录时 500 `claim_failed`、什么都不改；否则只重设本机端口、按 epoch 表与账户目录对照差异，不移动文件、不重新装配（不再分配给本机的账户照常运行，在 `unowned` 里报告）。

认领的回答（`cluster.ClaimResult`）：

```json
{"node_id":"n-0a1b","state":"claimed","assign_version":1,"assign_digest":"sha256:<sha256>",
 "kept":["a@example.com"],"staled":[{"id":"x@example.com","local_epoch":0}],"ahead":[],"missing":[],
 "recovered":[],"discarded":[],"unowned":[],"staged":[{"id":"y@example.com","at":"2026-12-01T08:00:00Z"}]}
```

`kept` 为分配给本机、epoch 对上的账户；`ahead` 为本机 epoch 比认领的大的（保留，带本机 epoch）；`missing` 为分配给本机却没有持有的（第一次认领为账户目录里没有，含刚移进 stale 的；重新认领为 epoch 表里没有 active 记录或账户目录不在的）；`staled` 为第一次认领时移进 stale 的账户，`local_epoch` 为对账之前的 epoch（之前不是 active 时为 0）；`recovered`、`discarded` 为第一次认领时补完与丢弃的上次没做完的迁入；`unowned` 只在重新认领时有：本机持有、却不再分配给本机（或主控的 epoch 比本机新）、仍在运行的账户，与 `ahead` 一样带本机 epoch（元素为 `{"id","local_epoch"}`）；`staged` 为账户目录 `.staging/` 里等主控决定的账户（目录名 `<账户>.<UTC 时刻>[-N]`，解析不了的跳过）。

节点状态（`cluster.NodeStatus`）：

```json
{"node_id":"n-0a1b","cluster_proto":"1.0",
 "version":{"sha256":"<sha256>","revision":"<提交>","modified":false},
 "state":"claimed","service":"RUNNING","assign_version":1,"assign_digest":"sha256:<sha256>",
 "ports":{"owned":[10001,10002],"releasing":[],"counts":{"10001":4,"10002":0}},
 "staged":[],"time":"2026-12-11T08:00:00Z","boot_ms":123456}
```

- `state` 为 `inert`（另带 `inert_reason`）或 `claimed`（不写 `inert_reason`）；`service` 为生成服务的状态（与管理接口的相同）；`assign_version`、`assign_digest` 只在已认领时有值（惰性时为 0 与空串）。
- `assign_digest` 为 `sha256:` 加 sha256（按 ID 排序的 `a <账户> <epoch>\n`，再接按端口排序、去重的 `p <端口>\n`）的十六进制（`cluster.AssignmentDigest`）。节点按它持有的账户（epoch 表里 active、账户目录里也在）与本机拥有的端口计算，主控按归属表里这个节点 active 的账户与没有停用的已分配、备用端口计算（`Tables.Digest`）：两者相同当且仅当节点按认领持有账户与端口，有 `missing`、`ahead` 的账户时不同，主控据此重发认领。扫描不了账户目录时为空串（与主控的一定不同）。
- `ports` 为本机拥有与正在交出的端口（升序）与各端口上的固定账户数（键为十进制端口号）；只读，不取走待上报的端口变化（新停用的端口与自动换的搬动要主控确认收到之后才清掉，见下面“端口变化的确认收到”）。
- `version` 为可执行文件的 sha256（读不出来时为空串）、构建信息里的提交与是否有未提交的改动（进程里只算一次）；`time` 为节点的当前时刻（UTC），`boot_ms` 为进程启动以来的毫秒数。
- 状态查询不取认领的锁，认领装配期间照常回答；已认领时每次查询为分配摘要列一次账户目录。C3 追加的字段见下面一小节，模型表等 C4 起追加。

#### 服务器页的节点接口（C3）

只在主控上、与管理接口同一条处理链；设计见 [development.md](development.md#多服务器-ssh-通道装机与节点查看c3)，页面上的用法见 README“多服务器（预览）”。节点 ID 为 `n-` 加 8 位小写十六进制。列表没有内容时写 `[]`，回答里没有密码、节点令牌、API Key 与管理令牌（显示直连管理地址除外）。

| 方法与路径 | 请求 | 成功时 |
| --- | --- | --- |
| `POST /api/cluster/nodes/probe` | `{"host":"…","ssh_port":22}` | 200 `ClusterProbeResult`。只做 SSH 的密钥交换（15 秒），不发用户名与任何凭据 |
| `POST /api/cluster/nodes` | `ClusterAddNodeInput` | 202 `{"node_id":"n-…","state":"provisioning"}`，装机在后台进行 |
| `POST /api/cluster/nodes/{id}/provision/retry` | `ClusterRetryInput` | 202，同上 |
| `GET /api/cluster/nodes` | — | 200 `ClusterNodesDTO`：本机一行、各节点一行（按添加的时刻）、告警与主控公钥 |
| `GET /api/cluster/nodes/{id}` | — | 200 `ClusterNodeDetail`：节点行加 16 步的进度与输出、预检信息、环境比对、最近一次设置同步 |
| `POST /api/cluster/nodes/{id}/restart` | 无正文 | 202 `{"node_id":"n-…","op":"restart"}`，重启节点进程（不是机器） |
| `DELETE /api/cluster/nodes/{id}` | `?wipe=1`（默认）删掉节点上的账户、运行数据、日志、`.env` 与 `.admin-token`，`?wipe=0` 保留；`?force=1` 不连节点、只删本机的记录。取值只认 `0`、`1`、`false`、`true` | 202 `{"node_id":"n-…","op":"delete"}` |
| `POST /api/cluster/nodes/{id}/reveal-admin` | 无正文 | 200 `{"local_url":"http://n-….localhost:22048/?admin_token=<节点的管理令牌>","ssh_hint":"ssh -N -L 22048:127.0.0.1:2048 -p 22 root@…","local_port":22048}`。带完整的节点管理令牌，是“密钥只显示后 4 位”的唯一例外：回答另带 `Pragma: no-cache`，写审计，不写日志、不发事件。`local_port` 为 20000 + 节点端口 % 10000 |
| `PUT /api/cluster/nodes/{id}/capacity` | `{"override":N}`，0～512，0 为按公式 | 200 改过的节点行；随即把新的 Worker 上限同步到这台节点 |
| `POST /api/cluster/settings/sync` | 无正文 | 200 `{"nodes":[ClusterSyncNode,…]}`。先按 `.env` 重新读主控的设置，再同步全部节点，等都做完才回答（各台并行，每台至多 30 秒）；装机中与删除中的节点不列出 |

重启、删除、装机的进度在节点行的 `op`（`{"name":"provision|restart|delete","state":"running|done|failed","error":"…","started":"…"}`）与管理事件流的 `cluster` 事件里：`{"type":"cluster","data":{"node_id":"n-…","kind":"state|provision|op|removed"}}`，只有主控发，页面收到后重新读节点列表。每台节点同时只有一个这样的操作。

探测（`ClusterProbeResult`）：

```json
{"probe_id":"p-…","addr":"node1.example.com:22","key_type":"ssh-ed25519","fingerprint":"SHA256:…",
 "known":false,"changed":false,"known_node":"","same_key_as":"","expires_in":600}
```

`probe_id` 在 `expires_in` 秒内用一次，主控内存里至多留 32 个。`known`、`changed` 为 `known_hosts` 里登记着同一把、不同的主机密钥；`known_node` 为同一地址已添加的节点名称；`same_key_as` 为主机密钥与它相同的另一台节点（多半是同一镜像克隆的）。

添加（`ClusterAddNodeInput`；正文至多 64 KiB）：

```json
{"probe_id":"p-…","fingerprint_confirmed":"SHA256:…","expected_fingerprint":"SHA256:…",
 "user":"root","password":"…","name":"","install_dir":"/opt/aistudio2api","capacity_override":0,
 "auto_assign":false,"disable_root_password_login":false,"ufw_controller_only":false,
 "plaintext_ack":false,"fingerprint_unverified_ack":false,"controller_ip_changes":false}
```

- `user` 空为 `root`，`install_dir` 空为 `/opt/aistudio2api`（只能在 `/opt`、`/srv`、`/data`、`/www/wwwroot` 下面），`name` 空为 `n<k>`（1～32 个汉字、字母、数字与 `._-`，不能重复）。`auto_assign` 只记下，C3 不起作用。
- `fingerprint_confirmed` 为页面上确认的、探测到的指纹；`expected_fingerprint` 为从服务商控制台看到的指纹，不填时要 `fingerprint_unverified_ack` 为真。
- 页面不是经 HTTPS 或本机打开时要 `plaintext_ack` 为真。按浏览器的 `Origin` 判断：协议为 `https`，或主机为 `127.0.0.1`、`::1`、`localhost`；没有 `Origin`（不是浏览器）时看这一跳有没有 TLS、是不是来自回环地址。
- `controller_ip_changes` 为真时节点上的主控密钥不限制来源（不写 `from=`）。
- `password` 只用一次：读进内存之后正文的缓冲立即清零，装机的第 5 步（`verify-key`）成功之后、任何失败或取消时清零；不写日志、不写文件、没有接口返回它。

重试（`ClusterRetryInput`）：`{"password":"…","probe_id":"…","fingerprint_confirmed":"…","expected_fingerprint":"…","plaintext_ack":false}`，都可以不写。有三种用法：

- 装机的某一步失败（`provision_failed`，或就绪之后又重新装机时失败）：失败的步骤要用 root 时（节点行的 `provision.need_root` 为真）要 `password`，从第 2 步（`login`）重来；否则从失败的那一步继续，不要密码（带了的密码在回答之前清零）。
- 主控密钥被拒绝（`key_refused`）：要 `password`。
- 主机密钥变了（`host_key_changed`）：另要对这台节点地址的新探测、`fingerprint_confirmed` 与 `expected_fingerprint`（不接受“无法核对”）；换上新的主机密钥之后，再重试只要密码。

后两种都从第 2 步重来，重跑要 root 的 4 步与 `connect`，已经做完的其他步骤不动；预检沿用原来的节点端口。

节点行（`ClusterNodeRow`）：

```json
{"id":"n-0a1b2c3d","name":"n1","host":"node1.example.com","ssh_port":22,"state":"ready",
 "install_dir":"/opt/aistudio2api","node_port":2048,"key_type":"ssh-ed25519","fingerprint":"SHA256:…",
 "version":{"sha256":"<sha256>","revision":"<提交>","modified":false,"shipped_sha256":"<sha256>",
            "match":true,"controller_newer":false},
 "host_stats":{"cpus":8,"load1":0.2,"cpu_busy":0.01,"mem_total_mb":15998,"mem_avail_mb":14802,
               "disk_free_mb":70211,"camoufox_procs":0},
 "accounts":{"total":0,"ready":0,"pro":0,"ultra":0},"workers":{"warm":0,"busy":0,"limit":4},
 "capacity":8,"capacity_override":0,"rtt_ms":31,"clock_skew_ms":-4,"browser_nice":5,"last_error":"",
 "provision":{"state":"done","step":"","failed_step":"","need_root":false},
 "op":{"name":"provision","state":"done","error":"","started":"2026-12-24T08:00:00Z"},
 "alerts":[],"auto_assign":false,"port_reports":0,"restart_required":false}
```

- `state` 为派生状态，按这个顺序第一个成立的为准：`deleting` 删除中、`provisioning` 装机中、`provision_failed` 装机失败（还没有连上过；连上之后才失败的按下面的状态，另带告警 `provision_incomplete`）、`host_key_changed` 主机密钥变了、`key_refused` 主控密钥被拒绝、`restarting` 重启中、`connecting` 连接中、`lost` 失联（90 秒没有成功的状态查询）、`suspect` 疑似失联（保活或状态查询连续失败 3 次，或控制连接断开；之后连续成功 2 次才恢复）、`incompatible` 协议不兼容、`running` 运行、`waiting_claim` 等待认领、`ready` 就绪、`inert` 惰性。`running` 与 `waiting_claim` 要节点上有账户，C3 不会出现。
- `version`、`host_stats`、`accounts`、`workers`、`rtt_ms`、`clock_skew_ms`、`browser_nice` 在还没有成功的状态查询（或节点没有报）时为 `null`；`op` 在主控这次运行以来还没有操作时为 `null`。`accounts` 为号池成员数，不是权益档位；`match` 为节点运行的程序与装机时下发的相同，`controller_newer` 为主控自己的程序已经与下发的不同。
- `capacity` 为节点的容量（覆盖值优先，否则按公式），`last_error` 为最近一次状态查询失败的原因，`port_reports` 为记下的端口变化条数，`restart_required` 为同步过去的设置要重启节点进程才生效。
- `provision.state` 为 `pending`、`running`、`failed` 或 `done`。
- `alerts` 的元素为 `{"code":"…","node":"n-…","message":"…"}`，`code` 有：`capacity_too_small`、`clock_skew`（偏差超过 2 秒）、`clock_skew_no_assign`（超过 30 秒）、`controller_newer`、`env_parity`、`fingerprint_unverified`、`host_key_changed`、`key_refused`、`listen_not_loopback`、`node_bad_status`、`node_inert`、`node_too_old`、`other_controller_removed`、`proto_mismatch`、`provision_incomplete`、`version_mismatch`；节点列表总的 `alerts` 另有 `controller_warning`（主控自己的提示，`node` 为空串）。

节点列表为 `{"controller":{"controller_id","version","host_stats","accounts","workers","capacity"},"nodes":[…],"alerts":[…],"public_key":"…","fingerprint":"…"}`：`controller` 为“本机”一行，容量只作参考（C3 不改主控自己的上限）。

节点详情在节点行之外：

- `provision` 另带 `steps` 与 `updated`。`steps` 为 16 步，每步 `{"name","state","category","error","started","finished","output","warnings","note","need_root"}`，`state` 为 `pending`、`running`、`done`、`failed` 或 `skipped`；`output` 为打过码的末尾 200 行，每行至多 1000 个字符。步骤依次为 `probe`、`login`、`preflight`、`root-setup`、`verify-key`（这 5 步的 `need_root` 为真）、`bundle`、`write-env`、`write-node-json`、`write-launch-env`、`enable`、`start`、`check-deps`、`read-admin-token`、`connect`、`proxy-check`、`env-parity`。
- 失败的类别 `category`：`auth_failed`、`host_key_changed`、`host_key_unknown`、`key_refused`、`network`、`preflight`、`root_script`、`dispatcher`、`bundle`、`env_render`、`start_timeout`、`start_failed`、`deps_missing`、`node_status`、`proxy_check`、`interrupted`、`internal`。
- `preflight` 为 `{"arch","os","glibc","cpus","mem_total_mb","authorized_keys","controller_ip"}`（还没有预检过时为 `null`），`parity` 为环境比对的警告；另有 `login_user`、`added_at`、`restrict_from`、`fingerprint_verified`。
- `last_sync` 为最近一次设置同步的结果（`ClusterSyncNode`，主控这次运行以来还没有同步过时为 `null`）：`{"id","name","ok","restart_required","changed","error","code","reason","time"}`。`changed` 只有设置的键名；`code` 只有连不上时为 `cluster_node_unreachable`，其余失败为空串；`reason` 为起因：`save`、`manual`、`capacity`、`connect`、`boot`、`reconnect`。

节点接口的错误（`{"error":{"code","message"}}`）：

| HTTP | code | message | 出现在 |
| ---: | --- | --- | --- |
| 400 | `invalid_request` | `请求格式不对` | 添加、重试的正文太长、读不出或格式不对（不回显正文） |
| 400 | `invalid_request` | 解析错误；`wipe 只能是 0、1、true 或 false`（`force` 同样） | 探测、改容量的正文；删除的查询参数 |
| 400 | `cluster_node_input` | 字段与规则，如 `容量覆盖值必须是 0 到 512 的整数（0 为按公式）`（不回显取值） | 探测、添加、改容量 |
| 400 | `cluster_target_local` | `不能把主控自己添加为节点`（主机密钥与主控本机的相同时另写原因） | 探测、添加：回环、未指定、链路本地地址与主控网卡上的地址，或经 NAT 连回了主控 |
| 400 | `cluster_plaintext_ack_required` | `管理页不是经 HTTPS 或本机打开的：密码会明文经过网络，请勾选确认后再提交` | 添加；要密码的重试 |
| 400 | `cluster_fingerprint_unverified` | `没有填写预期指纹：请从服务商控制台核对后填写，或勾选“无法核对指纹，接受风险”` | 添加 |
| 404 | `cluster_node_unknown` | `集群：没有这个节点` | 带 `{id}` 的接口、查看节点 |
| 409 | `cluster_probe_expired` | `指纹已过期或不存在，请重新获取指纹` | 添加、重新确认指纹 |
| 409 | `cluster_fingerprint_mismatch` | `确认的指纹与获取到的不一致，请重新获取` | 同上 |
| 409 | `cluster_expected_fingerprint_mismatch` | `获取到的指纹与填写的预期指纹不一致，可能连到了别的机器` | 同上 |
| 409 | `cluster_expected_fingerprint_required` | `主机密钥变了：要粘贴从服务商控制台看到的指纹才能重新确认` | 重新确认指纹 |
| 409 | `cluster_probe_wrong_host` | `获取的指纹不是这台节点的地址，请对这台节点重新获取` | 重新确认指纹 |
| 409 | `cluster_host_key_changed` | `节点的主机密钥变了：请重新获取并核对指纹` | 主机密钥变了的节点重试而没有带探测 |
| 409 | `cluster_node_exists` | `这台服务器已经添加过（<名称>）` | 添加已有的地址与端口 |
| 409 | `cluster_password_required` | `这一步要用 root 密码，请重新输入` | 重试要密码而没有带 |
| 409 | `cluster_retry_not_failed` | `这台节点没有失败的装机步骤` | 重试 |
| 409 | `cluster_node_busy` | `集群：节点 <名称> 正在<操作>，稍后再试`，操作为装机、重启、删除、同步设置、重新读取管理令牌或进行别的操作 | 重试、重启、删除；删除中的节点改容量、显示直连管理地址 |
| 409 | `cluster_node_not_ready` | `节点还没有装好（读不到管理令牌）`；重启另有三种说明（root 装机脚本没有跑完、协议主版本不同、秘密文件读不出来） | 显示直连管理地址、重启 |
| 409 | `cluster_node_has_accounts` | `节点上还有账户，C3 只能删除没有账户的节点` | 删除 |
| 409 | `cluster_node_accounts_unknown` | `还没有查到节点上的账户数，删除会清掉节点上的数据：等节点回答了状态再删，或带 ?wipe=0 保留节点上的数据`；主控查询不了状态时写出原因、改为提示 `?wipe=0` 与 `?force=1` | 删除要清掉节点上的数据，而那里可能有数据、账户数又没有查到（不当作 0） |
| 500 | `cluster_key_failed` | `集群：生成主控密钥失败：<原因>` | 添加、重试 |
| 404 | `cluster_off` | `集群模式没有开启` | 请求处理到一半时主控模式被关闭了（关闭之后再来的请求按没有注册的路径回 404，不带错误码） |
| 500 | `cluster_internal` | `集群：<原因>` | 主控本机的文件写不进去、读不出主控网卡的地址 |
| 502 | `cluster_probe_failed` | `获取主机密钥失败：<原因>` | 探测；添加时主机名解析不了 |
| 503 | `cluster_fleet_unavailable` | `集群：节点管理正在启动或停止，稍后再试` | 添加、重试、重启、删除、改容量、手动同步，恰在开启或关闭主控模式的一瞬间 |

#### 查看节点（C3）

主控的管理接口带请求头 `X-Cluster-Node: <节点 ID>` 时，按白名单把请求经 SSH 隧道转发给那台节点自己的管理接口；事件流与下载链接带不了请求头，用查询参数 `cluster_node=<节点 ID>`（请求头优先）。空或 `local` 为本机。写了几个不同的值、查询参数的写法不对，都按没有这个节点回 404 `cluster_node_unknown`，不当成本机。集群模式关闭与节点上这两样不起作用。

| 接口 | 处理 |
| --- | --- |
| `GET`：`/api/status`、`/api/models`、`/api/accounts`、`/api/accounts/permission-denied`、`/api/accounts/auth-records`、`/api/studio-keys`、`/api/onboarding`、`/api/cooldowns`、`/api/requests`、`/api/requests/{id}/body`、`/api/usage`、`/api/usage/records`、`/api/usage/records.csv`、`/api/quota/overview`、`/api/events`、`/api/debug/perf`、`/api/debug/duplicates`、`/api/debug/traces`、`/api/debug/traces/{name}`、`/api/debug/goroutines` | 转发 |
| `GET /api/config` | 转发，回答打码（见下） |
| 账户与请求：`PUT /api/accounts/{id}`、`POST /api/accounts/{id}/login`、`…/verify`、`POST /api/accounts/bulk-enable`、`…/permission-denied/clear`、`…/org-disabled/clear`、`…/plan-limits/clear`、`…/auth-records/clear`、`…/proxy/follow-default`、`PUT /api/onboarding`、`POST /api/onboarding/queue-disabled`、`POST /api/requests/{id}/cancel`、`DELETE /api/logs`、`DELETE /api/debug/traces` | 转发 |
| 出口与 IP 池：`POST /api/egress/{id}/withdraw`、`…/resume`、`POST /api/proxy/test`、`POST /api/proxy/pool/check`、`POST /api/proxy/pool/fixed/rebalance`、`…/auto/resume`、`…/ports/{port}/reassign`、`…/ports/{port}/restore`、`…/accounts/{id}/rotate` | 转发 |
| `POST /api/studio-keys/fetch`、`…/stop`、`…/clear`、`…/{id}/reveal`、`…/export` | 转发 |
| `POST /api/control/start`、`…/stop`、`…/restart` | 转发（还没有认领的节点对启动回 409 `cluster_unclaimed`） |
| `PUT /api/config` | 409 `cluster_node_view_readonly`（`集群：节点的设置由主控同步，请在本机修改；容量在服务器页修改`），不转发 |
| `POST /api/accounts`、`GET` 与 `POST /api/accounts/import/chrome`、`DELETE /api/accounts/{id}`、`POST /api/accounts/bulk-delete` | 409 `cluster_feature_pending`（`集群：这个操作在之后的版本开放（节点上的账户由主控分配）`），不转发 |
| `/api/cluster/*`、`/api/vault*` | 不看节点，总由主控处理 |
| 其余 | 404 `cluster_node_view_unsupported`（`集群：查看节点时不支持这个接口`） |

- 请求：只带 `Content-Type`、`Accept`、`Last-Event-ID` 三个头，`X-Admin-Token` 换成节点的管理令牌，查询参数去掉 `cluster_node` 与 `admin_token`；主控的 Cookie、令牌与 `X-Forwarded-*` 等都不到节点。正文上限与管理接口相同（8 MiB，超过 400 `invalid_request`）。
- 回答只当数据：`Content-Type` 只认 `application/json`、`text/event-stream`、`text/csv`、`text/plain`（带字符集），其余为 `application/octet-stream`；另外只留 `Retry-After`，与用量 CSV 的 `Content-Disposition`（一律 `attachment`）；`Content-Security-Policy` 换成 `sandbox; default-src 'none'`，`Cache-Control: no-store` 与 `X-Content-Type-Options: nosniff` 照旧，事件流另带 `X-Accel-Buffering: no`。节点的 1xx 回答与 trailer 不转发。正文里的 `admin_token=<十六进制>` 换成 `admin_token=[已打码]`。页面按这个 `Content-Security-Policy` 认出回答确实来自节点（见 README“服务器页”）。
- `GET /api/config`：`proxy_api_key`、`active_proxy_api_key` 为 `****` 加后 4 位（不到 8 个字符的只写 `****`），`proxy` 与 `proxy_pool.url` 有账号密码时只留协议、主机与端口（认不出的为 `<已隐藏>`），`media_base_url` 去掉账号密码；其余成员逐字节不变，回答至多 4 MiB。
- 能转发的节点：记录为就绪，或装机失败但做完了 `connect` 一步；主控连着它、最近一次状态的节点 ID 相符、90 秒之内回答过状态查询、读到过管理令牌。否则 503 `cluster_node_unreachable`（`集群：节点 <名称> 现在连不上`，能写出原因时接在后面）。转发期间节点失联时，还没有回答的回 502，已经在写正文的断开。
- 节点回 401、403 时回 502 `cluster_node_auth`（`集群：节点的管理令牌不符，已重新读取，请重试`），并在后台经分发器重新读一次管理令牌（每台每分钟至多一次）；其余转发失败为 502 `cluster_node_bad_gateway`（`集群：节点没有回应：<原因>`）。
- `GET` 与 `HEAD` 之外的请求，转发的与拒绝的都写审计 `nodeview.<方法>`（不常见的方法为 `nodeview.OTHER`），带路由、节点与状态码。

#### 节点内部接口的 C3 部分

- **`node-settings`**：`browser_nice` 必填，0～19，不对时 400 `invalid_request`（`browser_nice 必须是 0 到 19 的整数`，没写时为 `node-settings 没有要改的设置（至少要写 browser_nice）`）。节点只记在内存里，在状态的 `browser_nice` 里回显，值变了时写一行 `集群节点：浏览器优先级已更新`；节点进程重启之后没有这个值，主控看到回显没有或不同时再发。
- **`NodeStatus` 追加的字段**（没有值时不写，C2 的编码不变，协议仍为 1.0）：

  ```json
  {"host":{"cpus":8,"load1":0.2,"cpu_busy":0.01,"mem_total_mb":15998,"mem_avail_mb":14802,
           "disk_free_mb":70211,"camoufox_procs":0},
   "accounts":{"total":0,"ready":0,"pro":0,"ultra":0},"workers":{"warm":0,"busy":0,"limit":4},"inflight":0,
   "browser_nice":5,"listen_loopback":true,
   "ports":{"owned":[10001],"releasing":[],"counts":{"10001":4},"report_seq":12,
            "excluded_new":[{"seq":11,"port":10002,"at":"2026-12-24T08:00:00Z","auto":true}],
            "auto_moves":[{"seq":12,"account":"a@example.com","from":10002,"to":10001,"at":"2026-12-24T08:00:00Z"}]}}
  ```

  `host` 为机器指标（`cpu_busy` 为两次查询之间 CPU 忙的比例，两次隔不到 1 秒时没有；`disk_free_mb` 为程序目录所在的文件系统）；`accounts` 为全部、可用、Pro 池与 Ultra 池的账户数（号池成员，不是权益档位）；`workers` 为各分区与补充池的常驻、占用之和与配置的峰值之和；`listen_loopback` 为管理监听是否在回环地址。
- **端口变化的确认收到**：节点上新停用的端口（`excluded_new`）与自动换 IP 的搬动（`auto_moves`）各带一个递增的序号，`report_seq` 为其中最大的，状态查询照读、不清掉。主控记下之后在下一次状态查询带 `ack_seq`，节点先删掉序号不大于它的，再回答；比本进程记过的最大序号还大的确认（节点重启之前的序号）一条也不删。序号只在内存里、节点重启后从 1 重新数，所以主控看到节点进程重启（启动时刻 `time − boot_ms` 前移超过 2 秒）时把 `ack_seq` 清零。C3 的节点没有端口，这几项都不出现；主控只记条数（每台每种至多 1024 条），C4 起处理。
- 主控每 5 秒查询一次（5 秒超时，回答至多 1 MiB），`node_id` 与登记的不同的回答不采用；`cluster_proto`、`version` 与 `inert_reason` 的写法不合规时不用那一项，告警 `node_bad_status`。

#### 节点上的分发器 cluster-ctl（C3）

主控密钥在节点 `aistudio` 用户的 `authorized_keys` 里只有一行：`command="/usr/local/lib/aistudio2api/cluster-ctl",restrict,port-forwarding,permitopen="127.0.0.1:<节点端口>",permitlisten="127.0.0.1:1",from="<主控 IP>" ssh-ed25519 … aistudio2api-controller-<主控 ID>`（勾了“主控的公网 IP 会变”时没有 `from=`）。每次会话都执行分发器，命令只取自 `SSH_ORIGINAL_COMMAND`：整条先按 `^[a-z-]+( [a-z0-9-]+)?$` 匹配，再按命令校验参数；秘密与文件内容都走 stdin，不在命令行里。

| 命令 | stdin | 做什么 | 退出码 |
| --- | --- | --- | --- |
| `status` | — | 一行 JSON：`{"ctl_version":1,"pid":N或null,"alive":bool,"starting":bool,"health":bool,"node_json":bool,"binary_sha256":"…","camoufox_procs":N}` | 0 |
| `start`、`stop`、`restart`、`enable`、`disable`、`disk`、`clean-cache` | — | 以 cron 那样的环境、在自己的会话里跑 `./start.sh <命令>`，SSH 断了也跑完；输出原样留在 `run/ctl-<命令>.log`（0600，不打码，可能带节点的管理令牌），跑完再把 `admin_token=` 打码的一份回给主控 | `start.sh` 的 |
| `install-bundle <sha256>` | 程序包 | 核对大小（至多 512 MiB）、sha256 与每个条目之后换上，旧的改名为 `.prev` | 0、65 |
| `rollback` | — | 与 `.prev` 互换；没有时 66 | 0、66 |
| `write-env` | `.env`（至多 256 KiB） | 必须有 `CLUSTER_MODE=node` 与 `LISTEN_ADDR=127.0.0.1:<端口>` | 0、65 |
| `write-node-json` | `node.json`（至多 64 KiB） | 恰好五个字段，`controller_id` 与分发器配置里的相同 | 0、65 |
| `write-launch-env` | `LANG`、`LC_ALL`、`TZ`（至多 4 KiB） | 换掉 `run/watchdog.conf` 里的这三项 | 0、65 |
| `read-admin-token` | — | 输出 `.admin-token`；还没有时 66 | 0、65、66 |
| `check-deps` | — | 一行 JSON：Camoufox 缺的库与符号版本，和与主控比对的环境（Camoufox 文件与 `fc-list` 的 sha256、字体与 Mesa/GL 包、语言环境） | 0 |
| `wipe` | — | 删掉安装目录里的 `auth`、`runtime`、`logs`、`run`、`.env`、`.admin-token`，不动 `.ssh` 与程序文件 | 0 |
| `revoke-self <主控 ID>` | — | 删掉 `authorized_keys` 里这个主控的那一行 | 0 |

退出码 64 为不认识的命令或参数不对（`bash`、`sftp` 等都是），65 数据不对，66 前提不满足，70 内部错误或配置文件不对，77 不是节点用户。出错时标准错误恰好一行 `cluster-ctl: <说明>`，不回显 stdin 的内容。C3 的主控用到其中的 `status`、`install-bundle`、三个 `write-*`、`enable`、`start`、`check-deps`、`read-admin-token`、`restart`、`stop`、`disable`、`wipe` 与 `revoke-self`；`rollback`、`disk`、`clean-cache` 留给以后。

### Omni 视频设置与模型名后缀

能输出视频的 Omni 模型（目录带 Interaction 配置 field 79，且列出 `video_output_resolutions`、`video_duration_range` 或 `video_tasks`，如 `gemini-omni-1.1-flash`）接受下列视频设置；其他模型忽略这些字段，也不解析视频后缀。

| 协议 | 写法 |
| --- | --- |
| Gemini GenerateContent | `generationConfig.responseFormat`（单个对象或数组）的 `video:{aspectRatio,duration,resolution,frameRate,fps}`；扩展字段 `generationConfig.videoConfig:{task,aspectRatio,durationSeconds,duration,resolution,frameRate,fps}`，同一项以 `videoConfig` 为准；snake_case 键名同样接受 |
| OpenAI Chat Completions、OpenAI Responses、Anthropic Messages | 顶层 `video_config:{aspect_ratio,duration_seconds,duration,resolution,frame_rate,fps,task}`（OpenAI SDK 的 `extra_body` 会合并到顶层）；`duration_seconds` 与 `duration` 同时出现时以前者为准 |
| Gemini Interactions | `response_format` 的 `{type:"video",aspect_ratio,duration,resolution,frame_rate,fps,mime_type?:"video/mp4"}` 与 `generation_config.video_config:{task,aspect_ratio,duration_seconds,duration,resolution,frame_rate,fps}`，同一项以 `video_config` 为准 |
| 模型名后缀 | `-16x9`、`-9x16`（宽高比），`-360p`、`-720p`、`-1080p`、`-4k`（分辨率），`-<N>s`（时长，1–3 位数字，如 `-8s`），`-t2v`、`-i2v`、`-r2v`、`-edit`、`-extend`（任务）；优先于以上参数；目录 ID 与 Omni 的目录别名都可以带 |

取值与整理规则：

| 项 | 规则 |
| --- | --- |
| 宽高比 | `auto`、`ASPECT_RATIO_UNSPECIFIED`、空或省略时不指定（官网 Auto）；`16:9`、`9:16`、`16x9` 与 Gemini 枚举名 `ASPECT_RATIO_SIXTEEN_BY_NINE` 等；其他比例按比值对数换成模型选项（`video_aspect_ratios` 与上游枚举的交集）中最接近的，距离相同取较大值（`1:1` → `16:9`），管理日志记 `视频宽高比 4:3 不是模型选项，按最接近的 16:9 发送`；无法解析时 400 |
| 分辨率 | `360p`、`720p`、`1080p`、`4k`，不区分大小写，接受 `VIDEO_RESOLUTION_` / `RESOLUTION_` 前缀；模型选项先换成像素高度最接近的上游取值（目录的 `368p` 即 `360p`，请求 `360p` 或 `368p` 都按 `360p` 发送、不记说明）；其他高度（`2160p`、`1440p`）换成模型选项中最接近的并记一行说明；省略、`auto` 或 `VIDEO_RESOLUTION_UNSPECIFIED` 时由编码取所选账户的默认分辨率；无法解析时 400 |
| 时长 | JSON 数字或 `"8s"`、`"8"` 字符串，四舍五入为整秒；负数或无法解析时 400；省略或 0 时不带，由上游按模型默认（与上游 `interactionVideoFormat` 一致；上游试用页的时长滑块停在目录默认值时同样不发送）；超出 `video_duration_range` 的范围或不在步长上（从下限起算）时换成范围内最接近的合法秒数（距离相同取较大值，超过上限时退一个步长），不返回 400，管理日志记 `视频时长 30 秒不是模型可选的时长（4–15 秒、步长 1），按最接近的 15 秒发送`；目录只有 `video_durations_seconds` 时取其中最接近的 |
| 帧率 | 数字或 `"24fps"`，各协议都接受 `frame_rate`（`frameRate`）与 `fps` 两种字段名，同时出现时以前者为准；只校验，不发送：不在 `video_frame_rates`（目录没有时为 `24fps`）中时 400 `video frame_rate 30 is not supported; this model only supports 24fps` |
| 任务 | `text_to_video`、`image_to_video`、`reference_to_video`、`edit`、`extend`，不区分大小写，接受 `VIDEO_TASK_` 前缀；`unspecified`、`auto`、`VIDEO_TASK_UNSPECIFIED` 与省略相同（官网 Unspecified）；其他值 400；合并目录的 `video_tasks` 没有列出时 400（所选账户的目录没有列出时照发，见 [Omni Interaction](#omni-interaction)）；对话里已有会编码为模型 step 的模型消息时，请求字段里写的任务 400 `Video task is only supported on the first turn of a conversation`（与官网提示一致；只有附件或只有思考的模型消息不算），只来自模型名后缀的任务（new-api 的静态模型映射只能这样传）忽略、按未指定任务发送，并记一行 `模型名后缀指定的视频任务 <任务> 只能在对话第一轮使用，这是多轮对话（已有模型回复），已忽略任务、按未指定任务发送`（后缀与字段都写了任务时按字段的规则 400）；`image_to_video`、`reference_to_video` 需要至少一张图片、`edit`、`extend` 需要至少一段视频（模型消息里会移到用户 step 的附件同样计入；是图片还是视频与编码用同一套识别：内联附件的 MIME 为空或 `application/octet-stream` 一类时按文件头判断，是已知图片格式的算图片，不是的按需要 Drive 的文件算视频，声明了 MIME 的按 MIME 前缀、不按文件头改判；文件引用与外部地址的 MIME 为空或 octet-stream 一类时类型不明，两种都算），缺少时 400 `video task edit requires an input video`、`video task image_to_video requires an input image`；`edit` 的请求不带输出格式，同时设置了宽高比、时长或分辨率时记一行 `视频任务 edit 不带输出格式，宽高比、时长与分辨率不发送` |

错误在选号前返回（OpenAI、Responses 为 OpenAI 格式，Anthropic 为 Anthropic 格式，Gemini 与 Interactions 为 Gemini 格式），说明为英文原文；整理说明写进该请求的管理日志（WARN，`来源=service`），不影响响应。

模型名后缀可与 `-low`、`-high`、`-xhigh`（按 HIGH）、`-minimal`、`-medium`、`-128`、`-nothinking` 组合，顺序不限、不分大小写，同一项出现多次时以最靠后的为准，例如 `gemini-omni-1.1-flash-9x16-720p-8s-low`；模型目录没有思考等级（能力码 52，如 `gemini-omni-1.2-flash`）时等级后缀照常剥离但不改思考参数，请求日志记一行 `模型名后缀指定的思考等级 <等级> 对 <模型> 不生效：…`（见上文 Omni Interaction）。解析先按原有后缀进行（与原先完全相同）；解析不到时再连同视频后缀解析，且结果必须是能输出视频的 Omni 模型，其他模型名带 `-720p`、`-8s` 等字样时保持原名，目录 ID 本身带这类字样时按目录 ID。视频后缀也可以加在 Omni 的目录别名（`capability_options.aliases`）后面，别名与某个目录 ID 同名时按该 ID；按别名调用时请求与响应里的模型名为去掉后缀的别名，调度前再换成目录 ID。Omni 的思考等级后缀优先于请求参数，不带等级后缀时沿用请求参数与模型默认等级（不像文本模型那样设为 HIGH）；`-online` 对 Omni 不生效。响应里的模型名为去掉后缀的目录模型名。`/v1/models` 不展开这些组合，单模型查询能查到。

模型名末尾的 `[1m]`（Claude Code 1M 上下文模式加的标记，例如 `gemini-4-argon[1m]`、`gemini-4-argon-xhigh[1m]`，不分大小写）在各生成与计数入口去掉后再解析（`api.trimOneMillionContext`，与上游 Mag1cFall/AIStudio2API 529043e 相同）：在其他后缀与 `long-` 前缀之前处理，可与它们组合；不论别名目录取不取得到、是不是文本对话模型都先去掉，交给生成服务的 `GenerateRequest.Model` 不带它，`MODEL_FALLBACKS`、`ULTRA_ONLY_MODELS`/`PAID_ONLY_MODELS`、选号、请求日志与用量账本都按去掉后的名称，响应里报告去掉后的模型名，请求日志记一行 INFO 说明。AI Studio 没有对应的上下文开关，上下文上限仍是模型自身的。只认名称末尾；原先整个名称按模型名处理，返回模型不存在。

系统提示：`OMNI_IGNORE_SYSTEM_PROMPT=true`（默认，热更新）时，发给能输出视频的 Omni 模型（同上，含带后缀的名称与目录别名）的请求去掉客户端的系统提示，不发给上游：OpenAI Chat 的 `system`、`developer` 消息，Responses 的 `instructions` 与 `input` 里的 `system`、`developer` 消息（含 `previous_response_id` 续接带上的系统指令），Anthropic 的顶层 `system` 与 `messages` 里的 `system` 角色消息（转成的 `<system-reminder>` 用户消息整轮去掉），Gemini 的 `systemInstruction`（`system_instruction`）与 `contents` 里 role 为 `system`、`developer` 的消息（开头的已并入系统指令，中途转成的 `<system-reminder>` 用户消息整轮去掉），Interactions 的 `system_instruction`。去掉发生在恢复回传的媒体链接与整理分轮之前（去掉后的请求与不带系统提示时完全相同，例如末尾的 `system` 角色消息去掉后，最后一条用户消息才是“这一轮”），其余消息原样；请求除系统提示外没有任何对话消息时保留（生成服务按用户消息发送），Anthropic 请求除顶层 `system` 外只有 `system` 角色消息时只去掉顶层 `system`，这些消息照常按用户消息发送。Gemini `countTokens` 与 Anthropic `count_tokens` 按同一规则计数。协议层按别名目录没有认出 Omni（启动期间别名目录取不到、别名目录缓存还没刷新，例如新加入的账户是唯一带 Omni 的账户）时只做标记（`GenerateRequest.IgnoreOmniSystemPrompt`），生成服务按所选账户的目录判定为 Omni 时在发送前按同一规则去掉。Omni 请求的工具（含 `tool_choice`）在选号前已整个去掉（见上文），不会追加工具要求。说明写进该请求的管理日志（见 [logging.md](logging.md)）。Chatbox 等客户端自动加的 “You are a helpful assistant.” 会让 Omni 只回文字、说无法生成视频，因此默认开启；`false` 时与原先完全一致。

### 图片设置（NB3）

图片模型（能力码 21、没有视频码 20）的宽高比、分辨率，以及 Nano Banana 3 一代（NB3 范围，判定见 [ListModels](#listmodels)）才有的背景、任务与本机输出格式转换，在各格式里的写法：

| 协议 | 写法 |
| --- | --- |
| Gemini GenerateContent | `generationConfig.imageConfig:{aspectRatio,imageSize,background,task,outputMimeType,outputCompressionQuality,imageOutputOptions:{mimeType,compressionQuality}}`；`generationConfig.responseFormat`（单个对象或数组）的 `image:{aspectRatio,imageSize,background,mimeType}`；snake_case 键名同样接受。规则见 [Gemini GenerateContent](#gemini-generatecontent) 的 image 一行与 NB3 背景与任务、输出格式两段；用户消息里图片的参考图角色 `contents[].parts[].imageMetadata.referenceType` 见同一节的“NB3 范围的参考图角色” |
| Gemini Interactions | `response_format` 里 `type` 为 `image` 的一项 `{aspect_ratio,image_size,background,mime_type}`，`generation_config.image_config:{task,aspect_ratio,image_size}`；图片的参考图角色写在 `annotations` 里。规则见 [Gemini Interactions](#gemini-interactions) |
| OpenAI Chat Completions | 顶层 `image_config:{aspect_ratio,image_size,background,task,output_format,output_compression}`（本服务的扩展字段，OpenAI SDK 的 `extra_body` 会合并到顶层）；别名为顶层 `imageConfig` 与 `extra_body.google.image_config`，见下文“Chat 的三种写法”；输出格式见下文“本机输出格式转换” |
| OpenAI Responses | `image_generation` 工具的 `size`、`quality`、`background`、`output_format`、`output_compression`，见 [Responses 的出图写法](#responses-的出图写法) |

Chat 的图片设置按原文收下，模型名解析之后按合并目录（各账户目录合并的结果；模型名按目录 ID 及后缀、`long-`/`full-` 前缀的写法解析，解析不到时再按目录别名查，与 Gemini 相同）分三种处理（下表以 `image_config` 为例，别名相同，报错与说明写客户端用的字段名）：

| 模型 | 处理 |
| --- | --- |
| 不是图片模型（文本、语音、Omni、Veo、带视频码 20 的模型；合并目录里查不到或目录取不到时同样） | 不解析、不报错（写错与类型不对也一样），整个丢掉：发出的请求与没写 `image_config` 时逐字节相同，自动打开内置工具、包裹、续写计划、额度用完改用与随机后缀照旧（图片设置会关掉这些，所以在协议层丢掉）；请求日志写一行说明 |
| 不在 NB3 范围的图片模型 | 只取 `aspect_ratio`、`image_size`（不是字符串或为空串时不取，`image_size` 为 `auto` 时按没写；`image_config` 不是对象时什么也不取），不报错；`background`、`task` 不发送，写了值时请求日志写一行说明；`output_format`、`output_compression` 不校验、不转换，写了值时另写一行说明。例如 `{aspect_ratio:"16:9",background:"transparent"}` 的 GenerationConfig field 27 为 `["16:9"]`（与 Gemini 只写宽高比时相同）。取到了宽高比或分辨率时按图片请求处理，与 Gemini 写了 `imageConfig` 时相同：不加零宽随机后缀、不按 `MIN_OUTPUT_TOKENS` 提高最大输出、额度用完不按 `MODEL_FALLBACKS` 改用（名字不含 `image` 的旧图片模型不写 `image_config` 时照旧） |
| NB3 范围 | 全部校验：`image_config` 不是对象时 400 `image_config must be an object`；宽高比、分辨率不是字符串时 400 `image_config.aspect_ratio must be a string`、`image_config.image_size must be a string`；`background` 取 `auto`、`opaque`、`transparent`，`task` 取 `upscale`、`svg_layering`（写法同 Gemini：不分大小写，背景可带 `BACKGROUND_` 前缀，`BACKGROUND_UNSPECIFIED`、`TASK_UNSPECIFIED`、空串与 `null` 按没写），写错时 400 `image_config.background must be auto, opaque or transparent`、`image_config.task must be upscale or svg_layering`；`output_format` 取 `png`、`jpeg`、`jpg`、`webp`（不分大小写，空串与 `null` 按没写），写错时 400 `image_config.output_format must be png, jpeg or webp`，`output_compression` 为 0～100 的整数，写错时 400 `image_config.output_compression must be between 0 and 100`（文案不带客户端写的值）。都没写时与没写 `image_config` 相同（默认分辨率由所选账户目录给出，NB3 为 `2K`）；只写了 `output_format`、`output_compression` 时也是这样，输出格式不发给上游、只在本机转换 |

**Chat 的三种写法**：new-api 的 OpenAI 渠道没打开“透传请求体”时按自己的字段重新拼请求，顶层 `image_config` 在那里就丢了，`imageConfig` 与 `extra_body` 则原样转发，所以这两种当作 `image_config` 的别名：

| 写法 | 键名 |
| --- | --- |
| `image_config` | 只认 snake_case（与原先相同） |
| `imageConfig` | camelCase 与 snake_case 都认：`aspectRatio`、`imageSize`、`background`、`task`、`outputFormat`、`outputCompression`；它也是 Gemini 的字段名，所以另认 Gemini 写法的 `outputMimeType`、`outputCompressionQuality`、`imageOutputOptions`（取值与规则见下文“本机输出格式转换”，同一处两种都写时以 `outputFormat`、`outputCompression` 为准） |
| `extra_body.google.image_config` | 同 `imageConfig`。这里的 `extra_body` 是请求体里真有这个键（Google 的 OpenAI 兼容接口就是这样写），不是 OpenAI SDK 的 `extra_body` 参数。`extra_body` 里的其他内容不读；`extra_body` 或 `google` 不是对象时当没写，不报错 |

- **优先级**：`image_config`、`imageConfig`、`extra_body.google.image_config`，每一项分别取排在最前、写了值的那一处（`null`、空串与 `BACKGROUND_UNSPECIFIED` 一类不算写了），例如只在前一处写宽高比、后一处写分辨率时两项都生效。几处写得不同时请求日志记一行，列出各项以哪一处为准（模型名后缀已经定下的一项不记）。new-api 的 Gemini 渠道转换时反过来，以 `extra_body` 为准。
- **校验**：NB3 对每一处都校验，写错返回 400，例如 `imageConfig.imageSize must be a string`、`extra_body.google.image_config.background must be auto, opaque or transparent`。
- **旧图片模型**：两种别名与 `image_config` 一样，宽高比、分辨率生效（原先忽略）。

`image_size` 去掉首尾空白，`512`、`1k`、`2k`、`4k`、`8k` 不分大小写换成 `512`、`1K`、`2K`、`4K`、`8K`，其他写法（如 `768x512`）原样发送，是否接受由上游决定（与 Gemini 的 `imageSize` 相同；NB3 写了像素尺寸时不发宽高比，见下文）；`aspect_ratio` 去掉首尾空白后原样发送。NB3 的 `image_size:"auto"` 不发尺寸、由模型决定（只写了 `auto` 时不发 field 27）；合并目录判为 NB3 而这次所选账户的目录行不在 NB3 范围时，`auto` 不发送（按没写处理，例如旧编码器默认 `[null,"1K"]`），请求日志写一行说明（Gemini 写的 `imageSize:"auto"` 不受这条影响，照旧原样交给编码层）。背景与任务发送前同样按所选账户的目录行与通道再定（Build 不带、账户没有能力码 102 不带背景、账户不在 NB3 范围不带任务，见 Gemini 一节）；任务真的发送时请求不带工具（官方说明这两种任务不带工具，含 `-online` 追加的联网搜索），请求日志记一行（见[函数与 Google 工具](#函数与-google-工具)），放大也不带提示词、系统提示、宽高比与背景，分层 SVG 只带最后一轮用户消息（见 [Gemini GenerateContent](#gemini-generatecontent) 一节“NB3 的放大与分层 SVG 任务只发官方说明收的内容”）；Chat 写的各项都被清掉时与没写 `image_config` 相同。例如 NB3（账户有码 102）收到 `image_config:{aspect_ratio:"16:9",image_size:"4k",background:"transparent"}` 时 field 27 为 `["16:9","4K",2]`，`{task:"svg_layering"}` 为 `[null,"2K",null,2]`，回复里是 SVG 与 PNG 预览两张 Markdown 图片。流式与非流式相同；错误在选号前返回（OpenAI 格式，`invalid_request_error`）。Anthropic Messages、Responses 没有这些字段（写了照旧忽略），Responses 的写法是 `image_generation` 工具。经 new-api 时用 `imageConfig` 或 `extra_body.google.image_config`（见上文），其他中转两种都不转发时需直连，或把设置写进[模型名后缀](#图片模型名后缀nb3)。

NB3 不支持 512 分辨率：官方分辨率一节点名 NB3 不支持，没有写收到时怎么报错；说的是公开 API，AI Studio 网页协议是否同样不收没有证实。所选账户的目录行属于 NB3 范围时，各入口（Gemini、Chat、模型名后缀 `-512`、Interactions）写的 `512`（去掉首尾空白，含 `IMAGE_SIZE_FIVE_TWELVE`）改按最小的 `1K` 发送，Playground 与 Build 相同，不管目录的分辨率列表有没有 512，请求日志写一行说明；目录行不在范围的账户与旧图片模型照旧原样发送。放大任务真的发送时例外：512 与 1K 都不是放大的目标，不发、按没写处理（见 [Gemini GenerateContent](#gemini-generatecontent) 一节）。

NB3 的像素尺寸（如 `768x512`）与宽高比不一起发：Google Cloud 的公开 API 文档写明两样互斥，都写返回 400；AI Studio 一侧的官方文档没有提像素尺寸，网页协议收不收像素尺寸、两样都写时是否同样拒绝没有证实。所选账户的目录行属于 NB3 范围时，各入口（Gemini、Chat、Interactions）写的尺寸是 `<宽>x<高>`（`x` 不分大小写，两边可以有空白）、又有宽高比（请求参数写的或模型名后缀 `-16x9` 等给的）时，尺寸照发、宽高比不发（像素尺寸已经定下了宽高比），Playground 与 Build 相同，请求日志写一行说明；目录行不在范围的账户与旧图片模型照旧两样都发。单独写的像素尺寸原样发送，是否接受由上游决定。`/v1/images/generations`、`/v1/images/edits` 与 Responses 的 `image_generation` 工具的 `size` 本来就换成宽高比与分辨率档，不发像素尺寸。

OpenAI Images（`/v1/images/generations`、`/v1/images/edits`）与 Responses 的 `image_generation` 工具的 `size`、`quality`、`background`、`output_format`、`output_compression` 对 NB3 的映射见 [NB3 的图片请求](#nb3-的图片请求)。

本机输出格式转换（只对 NB3 范围，原项目 v0.4.1；只用 Go 标准库，不引入第三方库）：客户端明确要求 PNG 或 JPEG、模型给的是另一种时，本服务在返回前把图片转成要求的格式；输出格式不发给上游。

| 项 | 规则 |
| --- | --- |
| 写法 | Gemini：`imageConfig.outputMimeType`、`imageConfig.imageOutputOptions.mimeType` 取 `IMAGE_PNG`、`IMAGE_JPEG`、`IMAGE_WEBP` 或 `image/png`、`image/jpeg`、`image/webp`（不分大小写，`MIME_TYPE_UNSPECIFIED`、空串与 `null` 按没写），`responseFormat.image.mimeType` 只取 PNG 与 JPEG 两种；压缩质量为 `imageConfig.outputCompressionQuality`、`imageConfig.imageOutputOptions.compressionQuality`。Interactions：`response_format.mime_type` 取 `image/png`、`image/jpeg`，没有压缩质量。Chat：`image_config.output_format` 取 `png`、`jpeg`、`jpg`、`webp`，压缩质量为 `image_config.output_compression`；两种别名里另认 Gemini 的三种写法。压缩质量为 0～100 的整数（`85.0` 这样整数值的数字也收），只用于 JPEG，0 按 1，没写时按 Go 的默认质量 75 |
| 优先级 | Gemini 按 `outputMimeType`、`outputCompressionQuality`、`imageOutputOptions`、各项 `responseFormat.image.mimeType`（数组按出现顺序）的顺序，后写的优先（`MIME_TYPE_UNSPECIFIED` 不覆盖前面的）。Chat 写在几处时按 `image_config`、`imageConfig`、`extra_body` 的顺序，格式与压缩质量分别取（见上文“Chat 的三种写法”） |
| 校验 | 只对合并目录判为 NB3 范围的模型（模型名解析与背景、任务相同）：写错或类型不对时 400，`generationConfig.imageConfig.outputMimeType must be image/png, image/jpeg or image/webp`（`imageOutputOptions.mimeType` 同样写法）、`generationConfig.responseFormat.image.mimeType must be IMAGE_PNG or IMAGE_JPEG`、`generationConfig.imageConfig.outputCompressionQuality must be between 0 and 100`（`imageOutputOptions.compressionQuality` 同样写法）、`imageOutputOptions` 写了值但不是对象时 `generationConfig.imageConfig.imageOutputOptions must be an object`；Interactions 为 `response_format.mime_type must be image/png or image/jpeg`；Chat 见上表。背景与任务写错时先报它们。文案不带客户端写的值。其他模型（旧图片模型、文本模型、合并目录里查不到）不解析、不报错、不转换，按模型原样返回，请求日志写一行说明；Chat 发给不是图片模型时图片设置整个丢掉（见上表），Interactions 的 `mime_type` 发给 NB3 以外的模型时照旧返回 400 |
| 不转换 | 要求 `webp`（不引入 webp 编码库）、透明背景（`background` 为 `transparent`）又要 JPEG（JPEG 没有透明通道）、尺寸为 `8K`（含 `IMAGE_SIZE_EIGHT_K`）时不转换，按模型原样返回，请求日志写一行说明 |
| 转换 | 只转带内容的图片（`image/*`，`image/svg+xml` 不转：分层 SVG 的 SVG 原样、PNG 预览照常转换）；已是目标格式且目标为 PNG 或没给压缩质量时原样；只给压缩质量、没给格式时只把 JPEG 按它重新压缩。转 JPEG 时有不是完全不透明的像素先画到白底。不缩放、不裁切，尺寸不变；图片文件里的元数据（C2PA、EXIF、XMP、色彩配置）不保留，见[图片格式、分辨率与超时](#图片格式分辨率与超时nb3)。Gemini 的 `inlineData.mimeType`、Chat 的 data URI 类型随之是目标格式 |
| 上限 | 宽×高超过 2000 万像素的不转换；整个服务同时最多转换 2 张，其余等名额（客户端已断开时不再转换、不再等，原样放行）；`/v1/images/edits` 的遮罩换成黑白图也占用这两个名额，两张都在转换时，带遮罩的编辑请求在选号之前等。一张 4K（4096×4096）图 PNG 转 JPEG 约占 70 MB、约 1 秒，JPEG 转 PNG 约占 130 MB、约 1.5 秒（PNG 用标准库编码器的最快压缩级别，文件比默认级别约大 40%），两张同时最多约 260 MB |
| 失败 | 解码或编码失败（例如模型给了 webp）、超过像素上限时这一张按模型原样返回，客户端照常收到 200；请求日志的错误列写 `图片转码失败，本次按模型原样返回: <原因>` 或 `图片超过本机转换像素上限，本次按模型原样返回`（已有错误时不覆盖），所以这一行请求日志按“请求失败”记，用量账本同样记为失败（与媒体保存失败相同），排查记录与运行日志（WARN，带请求 ID）写同一句 |
| 流式 | 转换在交付这张图片之前完成，这张图会晚一点到，其他事件顺序不变；要求了格式的流式请求在首个事件到达前提交响应头时照样写一块心跳（与隐藏思维链时相同）。不写输出格式的请求不经过转换，响应与原先逐字节相同 |

### 图片格式、分辨率与超时（NB3）

官方对 NB3 输出格式、默认分辨率与耗时的说法都出自公开 API 的两套文档：Gemini API（[图片生成](https://aistudio.google.com/docs/image-generation?generate-content=true)、[模型页](https://aistudio.google.com/docs/models/gemini-nano-banana-3)）与 Google Cloud（[运行限制](https://docs.cloud.google.com/gemini/platform/models/capabilities/gemini-image-generation-limitations)、[模型页](https://docs.cloud.google.com/gemini/platform/models/gemini/nano-banana-3)、[内容凭证](https://docs.cloud.google.com/gemini/platform/models/safety/content-credentials)、[分层 SVG](https://docs.cloud.google.com/gemini/platform/models/capabilities/svg-layering)），原文于 2026-12-23 核对。**没有一页说明 AI Studio 网页协议是否一样**，下表第一列因此都要按“公开 API 这样说”来读；最后一列是本服务的做法。

| 官方说法 | 出处与原文 | 本服务 |
| --- | --- | --- |
| 不透明的图为 JPEG，透明的图为 PNG | Gemini API：“the API returns `image/png` when `background` is `"TRANSPARENT"` (or when `"AUTO"` produces a transparent image) and `image/jpeg` for opaque outputs” | 没要求输出格式时原样返回，类型按上游给的写。文档与示例不要假定是 PNG |
| 不透明的图也可以要无损 PNG | Gemini API：“When you need lossless PNG output for opaque images, set `response_format.mime_type` to `"image/png"` on the Interactions API” | 做不到：网页协议有没有这一项没有证实，不发给上游。`mime_type`、`output_format` 等要求的 PNG 由本机转换，源头仍是 JPEG |
| 图片带 C2PA 内容凭证 | Google Cloud 的内容凭证页把 `gemini-nano-banana-3` 列为支持：“All images or videos created or modified using the listed models are automatically digitally signed by Google LLC”；“Any modification to a C2PA-compliant media file using a non-C2PA tool is considered tampering” | 原样返回时不动；本机转换后没有了，见下文 |
| 图片带 SynthID 水印 | Gemini API：“All generated images include a SynthID watermark” | 在像素里，本服务不处理；本机转换（JPEG 会再压缩一次）之后还能不能识别没有测过 |
| 不写分辨率时为 1K，放大与分层 SVG 为 2K | Gemini API 模型页：“`1K` (default), `2K`, `4K`, and `8K` output resolutions”；放大：“When you omit `imageSize`, the API defaults to `"2K"`”。Google Cloud：分层 SVG “Defaults to 2K”；其他任务 “Omitting `imageConfig.imageSize` defaults to a 1K ceiling (preserving the input resolution up to 1K on unmasked edits …)” | 按所选账户目录行的 field 91 发送，NB3 为 2K（网页的默认，见 [ListModels](#listmodels)），是有意选择。写 `1K` 得到 1K；`auto` 不发尺寸，由上游决定；`/v1/images/edits` 的小图自动不发尺寸，见[图片编辑](#图片编辑) |
| 每张图的输出 token | Gemini API：1K 1120、2K 1680、4K 3780、8K 11340，各宽高比相同 | 用量照上游给的写，不按这张表推算 |
| 不写宽高比 | 两套不一致。Gemini API：“defaults to matching the output image size to that of your input image, or otherwise generates 1:1 squares”；Google Cloud：“the model selects an aspect ratio from the prompt (falling back to `16:9` if unspecified)” | 没写就不发，由上游决定 |
| 客户端超时不短于 300 秒 | Gemini API 对 4K、8K 输出与放大、分层 SVG、拆图层都写了 “Configure a client timeout of 300 seconds or higher”；Google Cloud：“with at least a 300-second timeout for 4K and 8K images”，分层 SVG 同样 | 不替客户端设超时；本服务自己的两个期限见下文 |
| 8K 很大 | Google Cloud：“Full 8K RGBA PNG outputs can reach 80 MB to 155 MB and take several minutes, so unary `generateContent` calls can encounter HTTP 503 timeouts” | 不限制大小、不转换 8K 图；整张图以 Base64 放在响应里，再大三分之一 |
| 4K、8K 用流式，分层 SVG 用非流式 | Google Cloud：4K、8K “Use direct Cloud Storage output or `streamGenerateContent`”，分层 SVG “use unary `generateContent`” | 对本服务不适用：客户端用不用流式，发往上游的请求都一样。客户端用流式的好处是等待时有心跳 |
| 放大小图到 4K 不一定得到 4K | Gemini API：“`512x512` outputs `2048x2048`” | 照发，不补放大 |
| 参考图张数 | Google Cloud：“14 recommended (hard limit of 14 for direct upsampling and in the console)” | 不限制，多了照发 |
| 图片搜索不能搜人 | Gemini API：“Grounding with Google Search for images can't be used to search for people” | 照发 |
| 在提示词里要求拆成几张图层时不要设透明背景 | Gemini API：“Setting `"background": "TRANSPARENT"` forces transparency on every returned image, including the base background layer” | 照发；这不是 `svg_layering` 任务 |

本机转换与元数据：转换是解码后重新编码（`image_convert.go` 的 `transcodeImage`），只留下画面，图片文件里的 C2PA、EXIF、XMP、ICC 色彩配置都不带过去。按压缩质量重新压缩 JPEG（`output_compression` 等）也是重新编码。没写输出格式、模型给的已经是要求的格式又没写压缩质量，以及“不转换”与“失败”两种情形（见[图片设置](#图片设置nb3)的“本机输出格式转换”）时一个字节都不改，元数据都在（`TestConvertImageEventsMetadata`）。Interactions 与 Responses 的续接状态保存转换前的图，下一轮发回上游的仍是模型原来的文件。

本服务的两个期限对大图的影响（`TestNB3FirstEventTimeoutRepeatsImage`）：

- 上游在图片完成之前给不给事件（例如思考）没有真实帧可以确认，按可能不给来设。客户端不要思考正文（Gemini `includeThoughts:false`、Anthropic `thinking.type=disabled`）时，思考被丢掉、不算首个事件。
- `REQUEST_TIMEOUT`（默认 `5m`）是首个事件之前的总期限，含排队、冷启动、附件上传、出图与换号，到期返回 504，请求日志的错误为 `本服务首事件前期限 <期限> 到期…`。`n` 大于 1 时每次生成各算各的。
- `FIRST_EVENT_TIMEOUT`（默认 `0`，关闭）从每次向上游发送起算，到期只放弃这一次、换号把同样的请求体再发一次，请求日志每次写一行 `上游首事件超时`。它比出图时间短时，每次都在图片完成之前放弃：同一张图重复生成，直到没有账号可换或 `REQUEST_TIMEOUT` 到期，返回 504。被放弃的那次上游多半已经开始生成，会不会退回额度没有证实。
- 中转另有自己的期限与上限，例如 new-api（按源码核对，2026-12）：流式读上游时两次数据之间最长等 `STREAMING_TIMEOUT`（默认 300 秒，本服务的心跳会让它重新计时），单行上限 `STREAM_SCANNER_MAX_BUFFER_MB`（默认 128 MB；旧版 v0.9.0 为 10 MB，4K、8K 图容易超过，见 [Chat 的 images 字段](#chat-的-images-字段)）。

### 图片模型名后缀（NB3）

不能传额外参数的客户端（界面上只能选模型，或经过会丢掉扩展字段的中转）可以用模型名给 Nano Banana 3 一代图片模型（NB3 范围，判定见 [ListModels](#listmodels)）选分辨率、宽高比、思考等级与联网，例如 `gemini-nano-banana-3-4k`、`gemini-nano-banana-3-16x9-2k-high`、`gemini-nano-banana-3-online`。只在 Gemini 原生（路径里的模型名：`generateContent`、`streamGenerateContent`、`countTokens`）与 OpenAI Chat Completions（`model` 字段，流式与非流式）生效。

| 后缀 | 含义 |
| --- | --- |
| `-512`、`-1k`、`-2k`、`-4k`、`-8k` | 分辨率 `512`、`1K`、`2K`、`4K`、`8K`（GenerationConfig field 27 的第 2 项）；NB3 不支持 512，`-512` 改按 `1K` 发送，见[图片设置](#图片设置nb3) |
| `-1x1`、`-16x9`、`-9x16`、`-3x4`、`-4x3`、`-3x2`、`-2x3`、`-5x4`、`-4x5`、`-21x9`、`-9x21`、`-1x4`、`-4x1`、`-1x8`、`-8x1` | 宽高比（`:` 写成 `x`）。只有模型目录给这个模型列出的（`image_aspect_ratios`，field 76）才生效，没有列出的忽略，见下文 |
| `-minimal`、`-low`、`-medium`、`-high`、`-xhigh`、`-128` | 思考等级，优先于客户端的思考参数，编码时按模型目录的等级就近换算（只支持思考预算的换算为预算）；合并目录没有给模型列出思考等级与思考预算时不生效，请求日志记一行说明 |
| `-nothinking` | 模型会思考时不返回思维链（与文本模型相同） |
| `-online` | 合并目录给模型列出联网能力（能力码 12）时开启 Google 搜索（`tool_choice` 为 `none` 时不加）；没有列出时不生效，请求日志记一行说明。合并目录列出、这次选中账户的目录行没有码 12 时不发搜索，请求日志记一行（原先 400，见[函数与 Google 工具](#函数与-google-工具)）；NB3 的放大与分层 SVG 任务真的发送时同样不发搜索、记一行（同一节） |

- 可以组合，顺序不限、不分大小写，同一项出现多次以最靠后的为准；可带 `models/` 前缀与末尾的 `[1m]`。`long-`、`full-` 前缀照常识别，但对图片模型不适用（请求日志记一行“不是能经 Playground 调用的文本对话模型”），不续写、不扣住整篇，请求形态标志不带 `long`、`full`，也不取抗截断设置。
- 只在名称真的带了后缀时改写请求：交给生成服务的模型名为目录 ID，响应里的 `model`、`modelVersion` 为去掉后缀的目录 ID（与文本模型带后缀时相同）。不带后缀（含 `models/` 前缀、目录别名、只带 `long-`/`full-` 前缀）时与原先完全相同：不改写模型名、不设后缀选项，响应里的模型名照旧（只带前缀时照旧报告去掉前缀的名称）。
- 不带等级后缀时不改思考参数（沿用客户端的参数与模型默认等级，不像文本模型那样设为 HIGH）。
- 分辨率与宽高比后缀优先于请求参数：Gemini 的 `imageConfig`、`responseFormat.image` 与 Chat 的图片设置（`image_config` 与两种别名）里同一项不生效（照常校验，写错照常 400），其他项（宽高比或分辨率中后缀没给的一项、背景、任务、输出格式）照常生效。例如 `gemini-nano-banana-3-4k` 加 Chat `image_config:{image_size:"1K",background:"transparent"}` 时 field 27 为 `[null,"4K",2]`。
- 宽高比后缀按模型目录判断，与 `/v1/images/generations` 选宽高比用同一份列表；目录没有给这个模型列出宽高比时，按官方 API 参考的 14 种（`1:1`、`1:4`、`4:1`、`1:8`、`8:1`、`2:3`、`3:2`、`3:4`、`4:3`、`4:5`、`5:4`、`9:16`、`16:9`、`21:9`）。宽高比编号表里还有 `9:21`，不在这 14 种里，目录没有列出它时 `-9x21` 忽略：请求照常发送，等于名称里没有这个后缀（请求参数里写的宽高比照常生效），请求日志写一行说明，原先原样发给上游。Google Cloud 的公开 API 文档写明没有列出的宽高比返回 400，要这类画幅可以写在提示词里；AI Studio 网页协议是否同样拒绝没有证实。先按各账户合并后的目录判断；合并目录列出、这次选中账户的目录行却没有列出时，这次不发后缀的宽高比，也写一行说明；请求参数里另写了宽高比时改发那一个，没有写时不发宽高比。请求参数里写的宽高比不看目录，照旧原样发送。
- 宽高比后缀遇上请求参数里的像素尺寸（如 `768x512`）时以像素尺寸为准，后缀的宽高比不发，见[图片设置](#图片设置nb3)；分辨率后缀照旧覆盖像素尺寸。
- 与 Omni 视频后缀同名的 `-4k`、`-16x9`、`-9x16` 按模型类型分开认：能输出视频的 Omni 只认视频后缀（`-4k` 为视频 4k），NB3 只认图片后缀（`-4k` 为图片 4K）。解析先按文本后缀，再按 Omni 视频后缀，最后按图片后缀，结果必须是 NB3 范围的模型。
- 不在 NB3 范围的图片模型、文本模型带图片后缀，以及未知后缀（`gemini-nano-banana-3-foo`）照旧原名转发，按模型不存在返回 404；NB3 的目录别名后面加图片后缀同样不解析。
- Anthropic Messages、OpenAI Responses、Gemini Interactions 与 OpenAI Images 不认图片后缀：生成请求带这类名称时原名转发（与原先相同），Messages 的 `max_tokens:0` 预热照旧返回模型不存在，携带 `Anthropic-Version` 的单模型查询同样查不到（NB3 带后缀的名称都返回 404 `not_found_error`）。Gemini `countTokens` 与生成按同一个模型计数；Anthropic `count_tokens` 与思考签名的作用域共用同一套解析，同样把带图片后缀的名称解析为 NB3（只影响计数与作用域用的模型名）。
- 单模型查询（`GET /v1beta/models/{model}`、不带 `Anthropic-Version` 的 `GET /v1/models/{model}`）认 NB3 的图片后缀，返回以请求名为 ID 的条目；`/v1/models`、`/v1beta/models` 不展开这些组合。
- NB3 只在别的号池时，带图片后缀的名称得到普通的模型不存在，没有“在其他号池”的提示：找其他号池时不剥图片后缀（不看目录分不出 `-4k` 是后缀还是名称的一部分，与 Omni 视频后缀相同）；不带后缀的名称照常有提示。

### OpenAI Chat Completions

`POST /v1/chat/completions` 请求字段：

| 字段 | 类型与语义 |
| --- | --- |
| `model` | 必需模型 ID；NB3 可带图片模型名后缀，见 [图片模型名后缀（NB3）](#图片模型名后缀nb3) |
| `messages` | 必需非空 message 数组 |
| `stream` | boolean |
| `stream_options.include_usage` | 在 finish chunk 后发送 usage-only chunk |
| `tools` | function 或 Google server tool 数组 |
| `tool_choice` | 省略/`auto`/`none`/`required`/指定函数 |
| `web_search_options` | 对象，开启 Google Search；`search_context_size`（low/medium/high）与 `user_location` 以系统指令提示传给上游（软约束） |
| `temperature`、`top_p` | 可选采样值 |
| `top_k` | 扩展字段（OpenAI 没有这个参数，OpenAI SDK 的 `extra_body` 会合并到顶层）：非负整数，映射与 Anthropic 的 `top_k`、Gemini 的 `topK` 相同（generation config field 7），`0` 原样发送，值为整数的小数（`40.0`）按整数发送；省略或 `null` 时用模型目录的默认值；其他值（负数、带小数的数、大于 2147483647 的数、字符串等）按没写处理、请求日志写一行说明，不返回 400（Anthropic、Gemini、Interactions 照旧返回 400）。原先一律忽略 |
| `max_tokens`、`max_completion_tokens` | 后者优先 |
| `frequency_penalty`、`presence_penalty` | 接受任意值，忽略 |
| `n` | 省略或 `1` |
| `parallel_tool_calls` | `false` 时一次回复最多一个函数调用 |
| `logprobs`、`top_logprobs` | 接受任意值，忽略；非流式 choice 的 `logprobs` 为 `null` |
| `logit_bias` | 接受任意值，忽略 |
| `stop` | string 或 string array；空字符串从条件中移除 |
| `response_format` | `{type:"text"}`、`{type:"json_object"}` 或 `{type:"json_schema",json_schema:{schema}}` |
| `reasoning_effort` | thinking effort |
| `reasoning.effort` | nested thinking effort；与顶层字段映射到同一配置 |
| `seed` | 64 位整数 |
| `video_config` | Omni 视频设置扩展字段，见 [Omni 视频设置与模型名后缀](#omni-视频设置与模型名后缀) |
| `image_config` | 图片设置扩展字段 `{aspect_ratio,image_size,background,task,output_format,output_compression}`，宽高比与分辨率对图片模型生效，背景、任务与本机输出格式转换只对 NB3 范围；不是图片模型时丢掉，见 [图片设置（NB3）](#图片设置nb3) |
| `imageConfig`、`extra_body.google.image_config` | `image_config` 的别名（new-api 会转发的写法），三处都写时每一项按这个先后取，`image_config` 最优先；`extra_body` 里的其他内容忽略 |
| `modalities` | string 数组，含 `image`（不分大小写）时图片模型的回复另带 `images` 字段，见[下文](#chat-的-images-字段)；只影响响应写法，不发给上游。其他取值与写法不对的（不是数组等）忽略，不返回 400 |

message 字段为 `role`、`content`、可选 `name`、`tool_call_id`、`tool_calls`。assistant tool call：

```json
{
  "id": "call_01",
  "type": "function",
  "function": {"name":"get_weather","arguments":"{\"city\":\"Taipei\"}"},
  "extra_content": {"google":{"thought_signature":"<SIGNATURE>"}}
}
```

历史 tool call 的 `arguments` 为空时按 `{}` 发送；不是 JSON object 时（被截断的 JSON、字符串、数组、`null` 等）包成 `{"_raw":"<原文>"}` 发送，不返回 400。Cline、Roo 等客户端回放一次被截断的调用后，会话照常继续。

`content` 可以是 string 或 Part 数组。Part 字段：

| `type` | 其他字段 |
| --- | --- |
| `text`、`input_text`、`output_text` | `text` |
| `image_url`、`input_image` | `image_url` string 或 `{"url":"..."}` |
| `video_url`、`input_video` | `video_url` string 或 `{"url":"..."}` |
| `input_file`、`file` | `file_id`，或 `filename` + `file_data` |
| `input_audio` | `input_audio.data`、`input_audio.format` |

OpenAI `image_url` / `input_image` 值为 Base64 data URL 时形成 inline data，值为 YouTube URL 时形成 external media，其他 http/https 地址同样作为 external media 交给上游读取（媒体类型按扩展名推断，未知时为 `image/*`，与 Anthropic URL source 一致；适配器自己不下载），其余字符串按已上传 file ID 解析。`video_url` / `input_video` 只接受 YouTube URL。Chat 的 file part 为 `{"type":"file","file":{"file_id"|"file_data","filename"}}`，Responses 的 `input_file` 把这些字段放在顶层并可用 `file_url`；`file_data` 接受 Base64 data URL 或不带前缀的 Base64（类型按文件名推断，默认 PDF）。

文本类附件按内容以 `text/plain` 发送：OpenAI `file_data`（data URL 与不带前缀的 Base64）与其他 data URL、Anthropic base64 source、Gemini `inlineData` 与 `/v1/files` 上传，内容是文本（开头 512 字节为不含二进制控制字符的 UTF-8，`http.DetectContentType` 判为 `text/*`；截断处不完整的多字节字符不计，以 PDF 文件头 `%PDF` 开头的不算）而声明的类型不是 `text/*`、`application/json`、`application/x-ipynb+json` 时，MIME 改为 `text/plain`。编码客户端常把代码文件标成 `application/octet-stream`、`application/x-sh`，`.ts` 按 Debian 系的 MIME 表会被认成 `video/mp2t`，推断不出类型的 `file_data` 默认 `application/pdf`，AI Studio 对这些类型拒收或按二进制误判。只改 MIME，附件字节不变（WAA binding 按内联数据的 base64 计算，不受影响）；图片、PDF、音视频等二进制内容与已经是文本类型的附件原样发送。

function tool 使用 `{"type":"function","function":{"name","description","parameters","strict"}}`。`strict:true` 时核对上游返回的参数。Google tool type 为 `web_search`、`web_search_preview`、`image_search`、`url_context`、`code_interpreter`、`google_maps`。名为 `googleSearch`、`codeExecution`、`urlContext` 且没有声明参数的函数（new-api 的伪函数名）分别按 `web_search`、`code_interpreter`、`url_context` 处理，不作为函数声明发送，判断规则见 [函数与 Google 工具](#函数与-google-工具) 一节。

非流式响应：

```json
{
  "id": "chatcmpl_...",
  "object": "chat.completion",
  "created": 0,
  "model": "gemini-example",
  "provider_model": "gemini-provider-id",
  "choices": [{
    "index": 0,
    "message": {
      "role": "assistant",
      "content": "...",
      "reasoning_content": "...",
      "tool_calls": [],
      "annotations": []
    },
    "logprobs": null,
    "finish_reason": "stop",
    "provider_finish_reason": "malformed_response"
  }],
  "usage": {
    "prompt_tokens": 10,
    "completion_tokens": 20,
    "total_tokens": 30,
    "completion_tokens_details": {"reasoning_tokens": 5}
  }
}
```

`provider_model`、`provider_finish_reason`、`reasoning_content`、`tool_calls`、`annotations` 和 `usage` 仅在有对应数据时出现，`images` 另要请求的 `modalities` 含 `image`；`logprobs` 与官方一致始终出现且为 `null`（请求里的 `logprobs` 被忽略）。annotation 形状为 `{"type":"url_citation","url_citation":{"url","title","start_index","end_index"}}`。

Chat SSE 顺序：

1. role chunk：`delta={"role":"assistant","content":""}`
2. 正文 `delta.content`、思考 `delta.reasoning_content`、工具 `delta.tool_calls`、媒体或代码渲染 `delta.content`；要求了 `images` 时每张图片的正文之后另有一块 `delta.images`
3. 引用 `delta.annotations`
4. finish chunk：`finish_reason`，可选 `provider_finish_reason`
5. `include_usage=true` 且上游有 usage 时发送 `choices:[]` 的 usage-only chunk
6. `data: [DONE]`

每个普通 chunk 为 `{id,object:"chat.completion.chunk",created,model,choices:[{index,delta,finish_reason}],usage?}`。响应头已发送后的失败为 `data: {"error":{"message","type","code"}}`。

#### Chat 的 images 字段

OpenAI Chat 没有放生成图片的字段，本服务把图片写成 `content` 里的 Markdown（`![media](data:<MIME>;base64,…)`）。请求的 `modalities` 含 `image` 时，图片另外按 OpenRouter 的写法放进 `images`：

```json
{"role":"assistant","content":"画好了\n![media](data:image/png;base64,…)","images":[{"type":"image_url","image_url":{"url":"data:image/png;base64,…"},"index":0}]}
```

| 项目 | 规则 |
| --- | --- |
| 模型 | 合并目录里的图片模型（能力码 21，没有视频码 20），NB3 与旧图片模型都算；只在 Build 目录里的模型没有能力码，按名称认（含 `image` 或 `nano-banana`，与 [`/v1/images`](#没有图片与多张图片) 相同）；文本模型经代码执行画出的图仍只在正文里，Omni 等其他模型的响应不变 |
| 内容 | 回复里全部 `image/*` 媒体，含 SVG；`url` 与正文里的那一份相同，要求了输出格式（`image_config.output_format`）时为转换后的图片。`index` 在整个回复里从 0 连续编号。没有出图时不带这个字段 |
| 流式 | 每张图片先照常写一块正文，紧接着单独一块 `delta={"images":[…]}`，每块一张。不合在同一块：一张图有几 MB 到几十 MB，合在一起会让最长的一行翻倍，而中转对单行长度有上限（new-api v0.9.0 为 10MB），超过时整个流中断 |
| 正文 | Markdown 照旧保留，多轮改图时从正文还原上一张图；请求消息里的 `images` 不读，把整条 assistant 消息原样带回来不会重复 |
| 没写 `modalities` | 响应逐字节不变，也不多查目录 |

按客户端源码核对过的用法（2026-12）：OpenRouter 的 AI SDK 只从 `images` 取图；LobeChat 的 OpenRouter 渠道对图片模型会带 `modalities`，流式里正文与 `images` 都认，同一张图会出现两次；LobeChat 的 `:image` 生图模式只读 `message.images[0]`，但请求不带 `modalities`，要由中转补上（new-api 渠道的“参数覆盖”会并进转发的请求体）。new-api（v0.9.0）的 OpenAI 渠道转发 `modalities`，响应按原文转发；渠道打开“强制格式化”时会按它自己的字段重写，`images` 在那里丢掉。

### OpenAI Responses

`POST /v1/responses` 请求字段：

| 字段 | 类型与语义 |
| --- | --- |
| `model` | 必需模型 ID |
| `input` | string 或 input item 数组 |
| `instructions` | 顶层 system instruction |
| `stream` | boolean |
| `tools`、`tool_choice` | function、namespace 与 Google tools；namespace 内的 function 以 `命名空间.函数名` 的全名发给上游（不同命名空间可以有同名函数），调用结果还原为原函数名并以 `namespace` 字段标明所属命名空间，全名重复时返回 400；名为 `functions` 的命名空间是默认命名空间，其中的函数与顶层函数相同、按原名发送（与上游 Mag1cFall/AIStudio2API a68acad 相同，原先拼成 `functions.<名>`）；choice 为 auto/none/required/指定函数。图片模型另认 `image_generation`，见[下文](#responses-的出图写法) |
| `temperature`、`top_p`、`max_output_tokens` | 生成参数 |
| `top_k` | 扩展字段，与 Chat 相同；响应对象不回显 |
| `reasoning` | `{"effort":"..."}` |
| `text` | `{"format":{"type":"text|json_object|json_schema","schema":...}}` |
| `previous_response_id` | 已保存的前一响应 ID（节点写进状态库，服务重启后仍可续接，见下文“续接状态”） |
| `parallel_tool_calls` | `false` 时一次回复最多一个函数调用 |
| `truncation` | 省略、`disabled` 或 `auto`（见上文） |
| `metadata` | string-to-string object |
| `store` | 省略/`true` 保存续接节点（写进状态库 `response_states`，重启后仍可续接，表里是明文对话，见下文“续接状态”）；`false` 只返回本次结果，也不写库 |
| `video_config` | Omni 视频设置扩展字段，与 Chat 相同 |

input item 字段为 `type`、`role`、`content`、`call_id`、`name`、`namespace`、`arguments`、`output`、`encrypted_content`、`status`，以及 `image_generation_call` 的 `id`、`result`。`reasoning` 项的 `encrypted_content` 作为随后 `function_call` 的思考签名；没有 `encrypted_content` 的 `reasoning`（只带摘要）不清掉之前待用的签名（原先清掉，随后的调用丢了签名）。`function_call_output` 的 `status` 为 `incomplete` 时结果包成 `{"status":"incomplete","output":<结果>}` 发送，让模型知道结果不完整，其他 `status` 不影响内容（这两条与上游 Mag1cFall/AIStudio2API 529043e 相同）。`function_call` 的 `namespace` 与声明相同换算：为空或 `functions`（Codex 给顶层函数的调用记这个默认命名空间）时用原名，其余为 `命名空间.函数名`，历史调用名与声明一致。支持 message、`function_call`、`function_call_output`、reasoning 与 `agent_message` item（Codex 多智能体会话里智能体之间的消息，按 user 轮发送：`content` 中 `input_text` 的 `text` 与 `encrypted_content` 的 `encrypted_content` 依次作为文本 Part，空文本与普通 message 一样省略（全部为空时这一轮不发送），其他类型返回 400；与上游 Mag1cFall/AIStudio2API 42fa603 相同，原先整个请求返回 400）；`function_call.arguments` 为空时按 `{}`，不是 JSON object 时与 Chat 相同包成 `{"_raw":"<原文>"}`，不返回 400；无状态客户端把上一轮输出放回 input 时，`web_search_call`、`code_interpreter_call`、`image_generation_call` 与 `item_reference` 按已在上游执行的调用跳过（图片模型把其中的图片还原出来，见[下文](#responses-的出图写法)）。message content Part：

| type | 字段 |
| --- | --- |
| `input_text`、`output_text` | `text` |
| `input_image` | `image_url` string 或 `{url}` |
| `input_file` | `file_id`，或 `filename` + `file_data` |
| `input_audio` | `input_audio:{data,format}` |
| `input_video` | `video_url` string 或 `{url}` |

Responses 的图片、视频与文件 Part 复用上述 data URL、file ID 与 YouTube 规则。

Responses tool 字段：

| tool type | 字段 |
| --- | --- |
| `function` | `name`、`description`、`parameters`、`strict` |
| `web_search`、`web_search_2025_08_26`、`web_search_preview`、`web_search_preview_2025_03_11` | `search_context_size`、`user_location`、`filters.allowed_domains` 以系统指令提示传给上游（软约束） |
| `image_search`、`url_context`、`google_maps` | `type` |
| `code_interpreter` | `container` 可省略、为 `"auto"`，或为 `{"type":"auto","file_ids":[]}`；非空 `file_ids` 返回 400 |
| `image_generation` | 只有图片模型认，见下文；其他模型返回 400 `unsupported tool type "image_generation"` |

响应 shell 的字段始终存在：

```json
{
  "id": "resp_...",
  "object": "response",
  "created_at": 0,
  "completed_at": null,
  "status": "in_progress",
  "error": null,
  "incomplete_details": null,
  "instructions": null,
  "metadata": {},
  "model": "gemini-example",
  "output": [],
  "output_text": "",
  "parallel_tool_calls": true,
  "previous_response_id": null,
  "reasoning": null,
  "temperature": null,
  "text": {"format":{"type":"text"}},
  "tool_choice": "auto",
  "tools": [],
  "top_p": null,
  "truncation": "disabled",
  "max_output_tokens": null,
  "usage": null
}
```

完成对象可以增加 `provider_model` 与 `provider_finish_reason`。status 为 `completed`、`incomplete` 或 `failed`；长度终态使用 `incomplete_details.reason=max_output_tokens`，策略终态使用 `content_filter`。

output item 联合类型：

| type | 字段 |
| --- | --- |
| `reasoning` | `id`、`status`、`summary:[{type:"summary_text",text}]`、可选 `encrypted_content` |
| `message` | `id`、`status`、`role:"assistant"`、`content:[{type:"output_text",text,annotations}]` |
| `function_call` | `id`、`status`、`call_id`、`name`、`arguments` |
| `code_interpreter_call` | `id`、`status`、`code`、`container_id:"aistudio"`、`outputs:[{type:"logs",logs}]` |
| `image_generation_call` | `id`（`ig_<响应 ID>_<序号>`）、`status`、Base64 `result`；请求的 `image_generation` 工具写了 `output_format` 时另有 `output_format` |
| `web_search_call` | `id`、`status`、`action` |

`web_search_call.action` 为 `{"type":"search","query":"...","sources":[{"type":"url","url":"..."}]}`，query 按首次出现去重，sources 按 URI 去重。`code_interpreter_call.status` 在没有结果时为 `incomplete`，成功结果为 `completed`，非 `OUTCOME_OK` 结果为 `failed`；stdout 写入 `outputs[].logs`，失败文本加 `stderr:` 前缀。流式 `output_item.added` 使用 `in_progress`，对应 `output_item.done` 使用最终状态。

Responses usage：

```json
{
  "input_tokens": 10,
  "output_tokens": 20,
  "total_tokens": 30,
  "input_tokens_details": {"cached_tokens":0},
  "output_tokens_details": {"reasoning_tokens":5}
}
```

每个 Responses SSE payload 都包含 `type` 和从 0 单调递增的 `sequence_number`：

| 事件 | 事件字段 |
| --- | --- |
| `response.created`、`response.in_progress` | `response` shell；`response.in_progress` 在开头写一次，流里连续 30 秒没有写出任何事件时再发一次（见下文心跳） |
| `response.output_item.added`、`response.output_item.done` | `output_index`、`item` |
| `response.reasoning_summary_part.added`、`response.reasoning_summary_part.done` | `item_id`、`output_index`、`summary_index`、`part` |
| `response.reasoning_summary_text.delta` | `item_id`、`output_index`、`summary_index`、`delta` |
| `response.reasoning_summary_text.done` | 上述索引与 `text` |
| `response.content_part.added`、`response.content_part.done` | `item_id`、`output_index`、`content_index`、`part` |
| `response.output_text.delta` | `item_id`、`output_index`、`content_index`、`delta`、`logprobs:[]` |
| `response.output_text.done` | 上述索引与 `text`、`logprobs:[]` |
| `response.output_text.annotation.added` | `item_id`、`output_index`、`content_index`、`annotation_index`、`annotation` |
| `response.function_call_arguments.delta` | `item_id`、`output_index`、`delta` |
| `response.function_call_arguments.done` | `item_id`、`output_index`、`arguments`、`name` |
| `response.image_generation_call.in_progress`、`response.image_generation_call.completed` | `item_id`、`output_index` |
| `response.code_interpreter_call.in_progress`、`response.code_interpreter_call.interpreting`、`response.code_interpreter_call.completed` | `item_id`、`output_index` |
| `response.code_interpreter_call_code.delta` | `item_id`、`output_index`、`delta` |
| `response.code_interpreter_call_code.done` | `item_id`、`output_index`、`code` |
| `response.web_search_call.in_progress`、`response.web_search_call.searching`、`response.web_search_call.completed` | `item_id`、`output_index` |
| `response.completed`、`response.incomplete`、`response.failed` | 完整 `response` |

web search 发生时，search call item 排在 message 前；无 grounding query 时只输出 message。已产生的 delta 在 `response.failed` 前保持原顺序。

NB3 范围的图片搜索：客户端声明了 `image_search` 时，图片搜索词（只有 Build 通道有）同样写成 `web_search_call`，`action.query` 为搜索词、`action.sources` 为来源网页；流式里在上游给出来源时写出，图片多半已经先写出。来源另写进正文的 `annotations`；模型只回图片、没有正文时，补一条正文为空串的 `message` 承载 `annotations`（流式在最后）。客户端把它原样放回 `input` 时按没有内容跳过。

#### Responses 的出图写法

图片模型（能力码 21、没有视频码 20，NB3 与旧图片模型都算）认 OpenAI 的图片生成写法（`internal/api/responses_image.go`）。模型按合并目录判断，认目录 ID 与目录别名，不认图片后缀（`-4k` 等，原名转发）。文本模型、Omni、目录里查不到或目录取不到时照旧：工具与指定它的 `tool_choice` 返回 400，`image_generation_call` 跳过。Interactions 没有这种写法，照旧返回 400。

| 写法 | 处理 |
| --- | --- |
| `tools` 里的 `{"type":"image_generation"}` | 图片模型本来就会出图，这个工具不发给上游，其余工具照常。`size`、`quality`、`background`、`output_format`、`output_compression` 与 `/v1/images/generations` 同一套映射（NB3 见 [NB3 的图片请求](#nb3-的图片请求)，旧图片模型只认 `size` 与 `quality`）；都没写时 NB3 发往上游的请求与没有这个工具时相同。带了它就是图片请求，旧图片模型与 `/v1/images/generations` 一样不加零宽随机后缀、不提高最大输出，额度用完不按 `MODEL_FALLBACKS` 改用文本模型。写错返回 400，文案前面加 `image_generation tool: `。声明了几个时取最后一个 |
| `input_image_mask` | 不支持，忽略，请求日志记一行；只改一部分用 [`/v1/images/edits`](#图片编辑) |
| `action`、`model`、`moderation`、`input_fidelity`、`partial_images` 等 | 忽略 |
| `tool_choice` | `{"type":"image_generation"}`（没有声明工具也认）、列出它的 `{"type":"allowed_tools"}`，以及声明了它时的 `required`，都按 `auto` 发送；`allowed_tools` 没有列出的其他工具不发。`auto`、`none` 与指定函数照原来的规则。没有列出它的 `allowed_tools` 照旧返回 400 |

响应：`tools` 与 `tool_choice` 照客户端写的回显（工具只回显上面映射的五个字段）。写了 `output_format` 时，每个 `image_generation_call` 输出项另带 `output_format`，值为这张图片的实际格式（OpenAI 的输出项也有这个字段）；没写时没有。要求 `svg` 时按分层 SVG 任务发送，SVG 与 PNG 预览各是一个输出项，顺序照模型给的；有图片而没有 SVG 时运行日志与排查记录写一行。不发 `partial_image` 事件。

多轮改图时，`input` 里的 `image_generation_call` 还原成模型消息里的图片，思考签名照上文“图片模型的思考签名”的规则补回。原先这一项整个跳过，不用 `previous_response_id` 的客户端说“把刚才那张图改成……”时模型看不到图。

| 写法 | 处理 |
| --- | --- |
| 带 `result` | Base64（标准与 URL 安全的字母表，有没有填充都收）或 data URL，类型按内容认。`store:false` 的客户端把上一轮 `output` 原样放回 `input` 就是这种。与本服务保存的那次回复里的图片完全相同时用保存的那一份，签名也在，服务重启之后同样 |
| 只有 `id`，或 `{"type":"item_reference","id":"ig_…"}` | 从本服务保存的那次回复（`store` 不为 `false`，见“续接状态”）里取出图片：模型原来的输出，不是转换过格式的。前一种是 OpenAI 官方示例的写法，后一种是 AI SDK 默认的写法。那次回复已经淘汰时，只要还保存着接着它的响应（上下文并入了那里），`id` 就仍然有效。同一张图片引用几次只放一次；又写在这次的要求旁边、中间隔着别的图片时按下一行再放一次 |
| `previous_response_id` 的历史里已经有的图片（以上几种写法） | 一般不再放。模型多半去改离这次的要求（最后一条用户消息）最近的图片，所以看紧挨着要求写的最后一张：它本来就最近时不放；离得更近的是别的图片时（更晚的输出、用户后来上传的照片、以前再放过的，或这次 `input` 里排在前面的），把要求旁边的几张在原位置再放一次。不在要求旁边的（例如把整段历史又放回 `input`）不放；这时离要求最近的不是 `input` 引用的图片，请求日志就记一行（INFO） |
| 写在这次的要求之后（官方示例的顺序） | 最后一条用户消息排到这些图片之后，否则对话以模型消息结尾，会被当成续写 |
| 没有内容又查不到，或内容不是图片 | 跳过，请求日志记一行 |

续接状态里保存的是模型原来的图片：要求了格式转换时，下一轮带 `previous_response_id` 发回上游的仍是转换之前的，与 Interactions 相同。客户端放回 `input` 的图片随这一轮保存，同样的图片各轮共用一份，不影响这一轮能不能落盘（见“续接状态”）。用了上面任何一种写法的请求还把历史里的 SVG 改成源码文字（见上文“模型历史里的 SVG”），模型可以接着改；没有用的照旧去掉 SVG、只留预览。旧图片模型同样还原图片，没有签名。

### Anthropic Messages

`POST /v1/messages` 请求字段：

| 字段 | 类型与语义 |
| --- | --- |
| `model` | 必需模型 ID；末尾的 `[1m]`（Claude Code 1M 上下文模式的标记，不分大小写）去掉后再解析（见下文） |
| `messages` | 必需非空 `{role,content}` 数组；role 为 `user`、`assistant` 或 `system`，`system` 消息在原位置以 `<system-reminder>` 包裹的用户内容发送 |
| `system` | string 或 text block 数组 |
| `max_tokens` | 必需非负整数；`0` 只做提示缓存预热（见下文） |
| `stop_sequences` | string array |
| `stream` | boolean |
| `temperature`、`top_p`、`top_k` | 生成参数 |
| `tools`、`tool_choice` | custom/server tools 与 auto/none/any/指定 tool |
| `thinking` | `{type:"enabled",budget_tokens:<INT>}` 或 `{type:"adaptive"}` |
| `output_config` | `{effort:"...",format:{type:"json_schema",schema}}`；`format` 为结构化输出（见上文生成参数映射） |
| `output_format` | 结构化输出的 beta 写法 `{type:"json_schema",schema}`；与 `output_config.format` 同时出现时以后者为准 |
| `video_config` | Omni 视频设置扩展字段，与 Chat 相同，见 [Omni 视频设置与模型名后缀](#omni-视频设置与模型名后缀) |

`max_tokens` 为 `0` 时与官方 Messages API 一样只做提示缓存预热，不生成内容：请求照常整理（参数错误同样返回 400），别名目录取得到且不为空、模型却不在其中时与生成请求一样返回 404；模型在这个入口只因试用档记录不在模型列表里（别名目录补上了它）时与生成请求一样返回试用档的 404（`NoServingAccountError`，`PlanLimited`，见下面错误表不在列的一行；源模型在这个入口有 `MODEL_FALLBACKS` 规则、正式请求会改用时照旧按预热返回），都不调用上游；本服务不调用上游，返回 `content:[]`、`stop_reason:"max_tokens"`，`usage.input_tokens` 为本地估算（与流式 `message_start` 相同）、`output_tokens` 为 0；流式为 `message_start` → `message_delta`（`stop_reason:"max_tokens"`）→ `message_stop`，没有内容块。原先 `0` 被当作没有设置，按模型上限完整生成一次。上游 Mag1cFall/AIStudio2API 改为发一次只输出 1 个 token 的生成；本服务不发：AI Studio 没有客户端能写入的提示缓存，号池按账户分散选号，预热落到的账户与下一次请求多半不是同一个，发出去也预热不到什么，却同样占一次请求额度、一次选号与 WAA proof。预热请求不计入用量账本，请求日志写一行“预热完成”（见 [logging.md](logging.md#api-请求)）。`max_tokens` 为正数时不变。

message content 可以是 string 或 block 数组：

| block type | 字段 |
| --- | --- |
| `text` | `text` |
| `thinking` | `thinking`、`signature` |
| `redacted_thinking` | `data` |
| `image`、`document` | `source:{type,media_type,data,url,file_id,content}` |
| `tool_use` | `id`、`name`、object `input` |
| `tool_result` | `tool_use_id`、`content`、`is_error` |
| `server_tool_use` | `id`、`name`、`input`；web_search 为 `input:{query}` |
| `web_search_tool_result` | `tool_use_id`、`content:[{type:"web_search_result",url,title,encrypted_content,page_age}]` 或失败对象 `{type:"web_search_tool_result_error",error_code}` |
| `search_result` | `source`、`title`、`content`（字符串或 text、image block 数组） |
| `web_fetch_tool_result`、`code_execution_tool_result`、`bash_code_execution_tool_result`、`text_editor_code_execution_tool_result`、`tool_search_tool_result` | `tool_use_id`、`content` |

`image` / `document` 的 Base64 source 使用 `type:"base64"`、`media_type`、`data`；URL source 使用 `type:"url"` 与非空 `url`，省略 media type 时 image 默认 `image/*`、document 默认 `application/pdf`；file source 使用 `type:"file"` 与非空 `file_id`，按本服务 Files 接口上传的文件 ID 引用（与 OpenAI 的 `file_id` 相同），缺少 `file_id` 时返回 `invalid_request_error`。document 另外接受 text source（`type:"text"`，`data` 为纯文本文档正文，作为文本发送，空文本省略）与 content source（`type:"content"`，`content` 为字符串或 text、image 块数组）。客户端提供的 `search_result` 块以 `Search result: <title>` 加来源的文本发送，`content` 同样只接受字符串或 text、image 块。这两处嵌套内容出现其他块（如再嵌套的 `search_result`、`document` 或 `tool_use`）时返回 `invalid_request_error`，不再按普通内容块逐层递归转换：逐层递归时每层都要重新解析剩余的 JSON，几千层嵌套的请求体就会耗尽内存。

其他服务端工具的历史调用与结果按文本保留上下文，不返回 400（会话从别的 Claude 渠道切过来时常带这些块）：非 web_search 的 `server_tool_use` 写成 `Server tool call <name>: <input>`；`web_fetch_tool_result` 写成 `Web fetch: <url>`，结果的 `content` 须为单个 `document` 块，按上文 document source 转换（文本、PDF 等），其他块返回 `invalid_request_error`，失败结果写成 `Web fetch failed: <error_code>`；code_execution 与 tool_search 的结果写成 `Server tool result <type>: <content>`。`container_upload` 等其他未知块仍返回 `invalid_request_error`。

`tool_result` 中的 Base64 图片、`document`（如 PDF）、MCP `resource` blob 与 `audio` 作为附件放在随后的用户消息中，原位置换成说明文字；沿 `{"content": ...}` 对象向内查找附件最多 8 层，更深的部分原样按 JSON 发送（OpenAI Chat、Responses 与 Interactions 的工具结果同样如此）；结果本身（或包装字段的值）是单个媒体内容块对象（`{"type":"image","data":…,"mimeType":…}`、`{"type":"input_image","image_url":"data:…"}` 等）时按只含它的块数组处理，媒体同样取出、原位置换成说明文字，解码失败时原样按 JSON 发送（与上游 Mag1cFall/AIStudio2API 529043e 相同；各协议的工具结果共用）；`tool_result.is_error=true` 把合法 JSON content 包装为 `{"error":<CONTENT>}`；普通标量或数组结果包装为 `{"result":<CONTENT>}`。

custom tool 为 `{name,description,input_schema}`，可选 `type:"custom"`；`strict:true` 时核对上游返回的参数，`cache_control`、`defer_loading` 等其他字段只影响 Anthropic 自身的缓存与加载，忽略。server tool 字段：

| type | 必需 name |
| --- | --- |
| `web_search_*`（任何日期版本，如 `web_search_20250305`） | `web_search` |
| `image_search` | `image_search` |
| `web_fetch_*`（任何日期版本，如 `web_fetch_20250910`） | `web_fetch` |
| `code_execution_*`（任何日期版本，如 `code_execution_20250522`、`code_execution_20250825`） | `code_execution` |
| `url_context` | `url_context` |
| `google_maps` | `google_maps` |
| `tool_search_tool_*`（如 regex、bm25 两种工具搜索），以及 type 含 `toolset` 的定义（如 MCP toolset） | 忽略整个定义，不检查 name 与其他字段 |

server tool type 不区分大小写，`web_search_`、`web_fetch_`、`code_execution_` 按前缀识别：Anthropic 定期发布带新日期的版本，新版本无需等本服务更新。工具搜索只决定 Anthropic 侧按需加载哪些工具，MCP toolset 由 Anthropic 连接远端 MCP 服务器，上游都没有对应能力：这两类定义直接忽略，`defer_loading` 的函数照常全部声明。`bash_*`、`text_editor_*`、`memory_*` 等其他 type 仍返回 `invalid_request_error`（`unsupported tool type`）。

`web_search_*` 接受 `max_uses`，调用次数由上游决定，忽略；`allowed_domains`（`site:` 查询）、`blocked_domains`（`-site:` 查询）与 `user_location` 以系统指令提示传给上游（软约束）；`allowed_domains` 与 `blocked_domains` 同时非空时返回 `invalid_request_error`。`web_fetch_*` 的 `max_uses`、`citations`、`max_content_tokens` 上游没有对应参数，忽略；`allowed_domains`、`blocked_domains` 是显式的抓取范围限制，URL Context 无法遵守，非空时返回 `invalid_request_error`，不悄悄放开限制。

server tool 的 `cache_control`、`defer_loading` 等只影响 Anthropic 自身缓存与加载的字段以及未知字段忽略，与 custom tool 一致；`description` 或 `input_schema` 返回 `invalid_request_error`。tool choice 接受省略、`{"type":"auto"}`、`{"type":"none"}`、`{"type":"any"}` 与 `{"type":"tool","name"}`，以及 `disable_parallel_tool_use`。`{"type":"tool","name"}` 指定上表的 server tool（如 `web_search`）时为必须调用，本次只开启该工具对应的 Google 工具（`web_search` 保留它的搜索偏好），不声明函数，与只带这一个 server tool 的请求相同；原先 server tool 不是函数，这种请求在选号前返回 `400`（与上游 Mag1cFall/AIStudio2API 886e0c0 相同）。

非流式响应：

```json
{
  "id": "msg_...",
  "type": "message",
  "role": "assistant",
  "model": "gemini-example",
  "content": [
    {"type":"thinking","thinking":"...","signature":"..."},
    {"type":"text","text":"..."},
    {"type":"tool_use","id":"call_01","name":"get_weather","input":{}}
  ],
  "stop_reason": "end_turn",
  "stop_sequence": null,
  "provider_model": "gemini-provider-id",
  "provider_finish_reason": "malformed_response",
  "usage": {"input_tokens":10,"output_tokens":20}
}
```

content 输出 block 为 `text`、`thinking`、`redacted_thinking`、`tool_use`、`server_tool_use` 或 `web_search_tool_result`。非流式响应里搜索块放在开头的 `thinking`、`redacted_thinking` 之后、正文与工具调用之前，与官方顺序一致（原先拼在全部内容之后）；流式响应的正文实时写出，搜索块仍在流尾。stop reason 为 `end_turn`、`tool_use`、`stop_sequence`、`max_tokens`、`pause_turn` 或 `refusal`。`POST /v1/messages/count_tokens` 接受同一 message/system/tools 输入并返回 `{"input_tokens":<INT>}`；它提供独立计数估算，PDF 等媒体请求的最终用量以生成响应 `usage.input_tokens` 为准。

Anthropic 响应中的媒体编码为 text block 中的 Markdown：`MEDIA_OUTPUT=inline` 时为 data URL，`url` 时视频与音频为本服务链接（见下文“生成媒体链接”，图片总是 data URL），代码编码为 fenced text。Google Search 的每个去重查询生成一组 `server_tool_use` 和 `web_search_tool_result`，结果按 URL 去重，来源集合覆盖本次搜索的全部查询。`usage.server_tool_use.web_search_requests` 记录上游报告的去重查询数，`web_fetch_requests` 为 `0`。URL Context 等其余引用在末尾追加 `Sources:` Markdown 列表。

搜索来源的 `encrypted_content` 由本服务生成，保存上游返回的 URL、标题与可用摘要。客户端在下一轮消息中回传搜索块时，`server_tool_use` 与对应的 `web_search_tool_result` 合并为一个文本块 `Web search: <query>`，后面逐条列出结果的标题与 URL；摘要只从本服务用当前 `PROXY_API_KEY` 签发、且 URL 与结果一致的来源中恢复。以下情况都按文本保留，不返回 400：更换 API key 后或会话从别的 Claude 渠道切过来、`encrypted_content` 解不开（只保留标题与 URL）；调用与结果缺少对应的一半（只有结果时以 `Web search results:` 开头）；结果为 `error_code` 失败对象（写成 `Web search failed: <error_code>`）。`content` 既不是结果数组也不是带 `error_code` 的对象时仍返回 `invalid_request_error`。该字段用于本服务的多轮会话，和 Anthropic 服务的来源令牌分别使用。

Anthropic SSE：

| 事件 | payload |
| --- | --- |
| `message_start` | `{type,message:{id,type,role,model,content:[],stop_reason:null,stop_sequence:null,usage}}` |
| `content_block_start` | `{type,index,content_block}` |
| `content_block_delta` | `{type,index,delta}` |
| `content_block_stop` | `{type,index}` |
| `message_delta` | `{type,delta:{stop_reason,stop_sequence,provider_finish_reason?},usage}` |
| `message_stop` | `{type:"message_stop"}` |
| `ping` | `{type:"ping"}`；10 秒没有语义事件时作为心跳发送 |
| `error` | `{type:"error",error:{type,message}}` |

delta 联合类型为 `text_delta{text}`、`thinking_delta{thinking}`、`signature_delta{signature}`、`input_json_delta{partial_json}`。thinking signature 在对应 thinking block 关闭前发送；redacted thinking 使用一个 start/stop block；tool_use 先发送空 input，再通过 `input_json_delta` 发送完整参数 JSON。搜索块在来源汇总后以完整的 start/stop block 输出，查询计数随最终 `message_delta.usage` 返回。

### Gemini Interactions

`POST /v1beta/interactions` 与 `POST /v1/interactions` 接受同一创建请求，与其他公开端点一样必须携带 API key（`x-goog-api-key`、Bearer、`X-API-Key`、`api-key` 或 `key` 查询参数，任一来源相同即通过）；缺少或错误时两个入口都返回 Gemini 格式的 401 `UNAUTHENTICATED`。

```json
{
  "model": "<TTS 模型>",
  "input": [{"type":"user_input","content":[{
    "type":"text","text":"Have a wonderful day!",
    "annotations":[{"type":"speech_metadata","style":"cheerful and friendly"}]
  }]}],
  "response_format": {"type":"audio","mime_type":"audio/l16","sample_rate":24000},
  "generation_config": {"speech_config":[{"voice":"Kore"}]},
  "stream": true
}
```

| 字段 | 映射 |
| --- | --- |
| `model` | 必需；可带 `models/` 前缀，文本对话模型的 `-low`、`-medium`、`-high`、`-xhigh`、`-minimal`、`-128`、`-nothinking`、`-online` 后缀与 Omni 的视频后缀与其他入口一样解析，交互资源的 `model` 报告去掉后缀的模型名；NB3 的图片后缀不解析（名称原样转发，见 [图片模型名后缀（NB3）](#图片模型名后缀nb3)） |
| `input` | 字符串、单个内容块、内容块数组或步骤数组；内容类型为 `text`、`image`、`audio`、`video`、`document`。没有输入、续接历史和系统指令时选号前返回 400，只有系统指令时按用户消息生成 |
| 媒体内容 | `mime_type` 与 `data`（Base64）或 `uri` 二选一，复用 Gemini 文件与内联媒体解析。图片可带 `annotations:[{type:"image_metadata",reference_type}]`（参考图角色，只对 NB3 范围，见下文） |
| 输入步骤 | `user_input`、`model_output`、`thought`、`function_call`、`function_result`；`function_call` 必须带 `id`，函数结果通过 `call_id` 匹配历史调用并补齐名称，对不上任何调用时返回 400；`thought.signature` 挂到随后的模型内容或函数调用上，连续多个签名各自保留 |
| 函数结果媒体 | `function_result.result` 中以 Base64 内嵌的 `image`、`audio`、`document`（`data` 与 `mime_type`）以及其他协议的图片、文件写法先取出作为真正的媒体发送，原位置换成文字说明 |
| `system_instruction` | 当前请求的系统指令 |
| `generation_config` | `temperature`、`top_p`、`top_k`、`max_output_tokens`、`seed`、`stop_sequences`、`thinking_level`、`thinking_summaries`（`auto` 或 `none`）、`speech_config`、`tool_choice`、`video_config`（Omni 视频任务与设置）、`image_config`（图片任务与设置，只对 NB3 范围，见下文） |
| `response_format` | 单对象或数组；文本使用 `{type:"text",mime_type:"application/json",schema:{...}}` 请求结构化输出；图片使用 `{type:"image",aspect_ratio?,image_size?,background?,mime_type?}`（后两项只对 NB3 范围，见下文）；音频使用 `{type:"audio",mime_type?:"audio/wav|audio/l16"}`；Omni 视频使用 `{type:"video",aspect_ratio?,duration?,resolution?,frame_rate?,fps?}`，见 [Omni 视频设置与模型名后缀](#omni-视频设置与模型名后缀) |
| 语音配置 | `speech_config:[{voice}]`；多说话人使用 `{speakers:[{speaker,voice}],mode?}`，`mode` 为 `verbatim` 或 `conversational` |
| 语音文本 | 文本块 `annotations` 中的 `{type:"speech_metadata",speaker?,style?}` 保留说话人与风格 |
| 函数与工具 | `tools:[{type:"function",name,description?,parameters?}]`；另接受 `google_search`（`search_types` 只对 NB3 范围，见下文）、`url_context`、`code_execution`、`google_maps`；`tool_choice` 为 `auto` 或 `none` |
| 续接 | 默认保存；`previous_interaction_id` 重建前序内容，`store:false` 仅返回本次响应。与 Responses 共用最多 256 个响应节点（写进状态库，服务重启后仍可续接），只接受 `int_` 开头的交互 ID，`resp_` 开头的 Responses ID 返回 400；音频输出不保存进节点（只保留音频分片带的签名），图片保存模型原来的输出、不是在本机转换过格式的。续接请求的交互资源回显 `previous_interaction_id`（非流式资源与流式的 `interaction.created`、`interaction.completed`），不续接的请求没有这个字段 |

音频输出为 24 kHz、16-bit 小端、单声道。非流式默认 `audio/wav`，流式默认 `audio/l16`；显式 WAV 流在音频汇总完成后发送一个有效 WAV 块。`sample_rate` 可省略或设为 `24000`，`delivery` 可省略或设为 `inline`。创建请求在当前连接内执行，`background` 可省略或设为 `false`。

NB3 范围的图片设置（`internal/api/interaction_image.go`），写法照官方的 Nano Banana 3 示例：

| 字段 | 处理 |
| --- | --- |
| `response_format` 的 `background` | `auto`、`opaque`、`transparent`，写法同 Gemini 的 `imageConfig.background`；写错时返回 400 `response_format: background must be auto, opaque or transparent` |
| `response_format` 的 `mime_type` | `image/png`、`image/jpeg`，在本机转换，不发给上游，见[图片设置（NB3）](#图片设置nb3)的“本机输出格式转换”；其他值（含模型不输出的 `image/webp`）返回 400 `response_format.mime_type must be image/png or image/jpeg` |
| `generation_config.image_config` | `task` 为 `upscale` 或 `svg_layering`，写法同 Gemini 的 `imageConfig.task`，这两种任务不收的内容同样不发（带 `previous_interaction_id` 时放大上一轮的图片，分层 SVG 不带历史、只带上最近的图片）；写错时返回 400 `generation_config.image_config: task must be upscale or svg_layering`。`aspect_ratio`、`image_size` 只补 `response_format` 没写的那一项，两处写得不同时按 `response_format` 的发送、请求日志写一行说明（官方说明两处的字段不重叠时才能一起写）。`person_generation`、`prominent_people` 与其他键忽略。不是对象时返回 400 `generation_config.image_config must be an object`，宽高比、分辨率不是字符串时返回 400 `generation_config.image_config.aspect_ratio must be a string`（`image_size` 同样写法） |
| 图片的 `annotations` | `{type:"image_metadata",reference_type}`，`reference_type` 为 `base_image` 或 `mask`，同 Gemini 的 `imageMetadata.referenceType`：图片后紧跟一段英文说明，规则与原文见 [Gemini GenerateContent](#gemini-generatecontent) 一节“NB3 范围的参考图角色”。写错时返回 400 `input[I].content[J].annotations: reference_type must be base_image or mask`（没有放在步骤里的图片为 `input[I].annotations`；下标是这次请求 `input` 里的位置，不算续接的历史）。`model_output` 里的忽略，请求日志写一行说明。张数也同样核对，报错为 `input[I].content[J].annotations: only one mask is allowed per turn, and input[I].content[K] is already marked as mask` 等；相邻的用户步骤与内容块合成一轮发送，张数合在一起算 |
| `google_search` 的 `search_types` | `web_search`、`image_search` 组成的数组，也收单个字符串：有 `image_search` 时开图片搜索，只写它时不搜网页；没写、空数组与只有不支持的取值时搜网页。几个 `google_search` 合在一起算。`enterprise_web_search` 等不支持的取值忽略，请求日志写一行说明；不是字符串时返回 400 `google_search.search_types must be an array of web_search or image_search` |

- `response_format` 可以是单个对象或数组；有几个 `type:"image"` 的项时，背景与格式按出现顺序后写的优先，宽高比与分辨率照旧只看最后一项。
- 取值、校验、报错与请求说明和 Gemini 原生入口用同一段代码，发送前同样按所选账户的目录行与通道再定（Build 不带背景与任务等，见 Gemini 一节）。`image_size` 为 `auto` 时不发尺寸。
- 只对合并目录判为 NB3 范围的模型生效，目录 ID 与目录别名都认，图片后缀不认。其他模型（含合并目录里查不到、目录取不到）：图片的 `mime_type` 照旧返回 400 `image mime_type is selected by the model`；其余不解析、不报错（写错的也一样），发出的请求与没写时相同，请求日志写一行说明。
- 参考图说明随这一轮存进续接状态，下一轮带 `previous_interaction_id` 时仍在图片后面。续接状态里的图片是模型原来的输出：要求 PNG 而模型给 JPEG 时，下一轮发回上游的仍是那张 JPEG，既不多一次有损转换，也不容易超过单个节点 4 MiB 的落盘上限。
- 分层 SVG 的回复是 SVG 与 PNG 预览两张图片。带 `previous_interaction_id` 继续时，历史里的 SVG 源文件去掉、只留预览（请求日志写一行“上游不接受的内联媒体”）；要让模型接着改 SVG 源码，用 Gemini 原生或 Chat 入口。

例如 NB3（账户有码 102）收到下面的请求时，GenerationConfig field 27 为 `["1:1","2K",2]`：

```json
{
  "model": "gemini-nano-banana-3",
  "input": "A brass compass game icon with crisp edges",
  "response_format": {"type":"image","mime_type":"image/png","aspect_ratio":"1:1","image_size":"2K","background":"transparent"}
}
```

官方说明与示例说的都是公开 API；AI Studio 网页协议对背景、任务与遮罩的处理是否相同没有证实。

图片搜索的来源（只对 NB3 范围，为什么要给见 [NB3 图片搜索的来源](#nb3-图片搜索的来源)）照官方的写法放在内容的 `annotations` 里，图片与文字都可以带：

```json
{"type":"image","mime_type":"image/jpeg","data":"...","annotations":[{"type":"url_citation","url":"https://example.com/bird","title":"Blue magpie","image_url":"https://example.com/bird.jpg"}]}
```

- `url` 为图片所在的网页，`image_url` 为图片自己的地址（只有 Build 通道有），上游没给的 `title`、`image_url` 不写。
- 挂在来源到达时正在输出的内容上，多半是刚生成的图片；来源先到时挂在下一个内容上。上游没有说明哪个来源对应哪张图。
- 流式另发一次 `step.delta`，`delta` 为 `{type:"image_annotation_delta",annotations:[...]}`，挂在文字上时为 `text_annotation_delta`。
- 最后一步不是图片或文字、没有内容可挂时，另起一步输出列出来源的文字（`Sources:` 列表），并带同样的 `annotations`。
- 客户端把步骤原样放回 `input` 时，`url_citation` 忽略，不影响续接。

非流式响应包含 `id`、`object:"interaction"`、`model`、`created`、`updated`、`status`、`steps`、`usage`，续接请求另有 `previous_interaction_id`。`steps` 的 `model_output.content` 保存文本或媒体，音频位于 `{type:"audio",data,mime_type,sample_rate,channels}`。函数调用作为 `function_call` 步骤返回，`id` 一定非空：上游没有给调用 ID 时为 `call_local_` 开头的本地 ID，客户端原样回传即可对应结果，发回上游时去掉；调用携带的思考签名在调用之前作为 `thought` 步骤返回。NB3 范围的图片模型同样：每张图片携带的签名在图片之前作为 `thought` 步骤返回，图片因此各在自己的 `model_output` 步骤里（原先一次回复的文字与图片都在同一个步骤里，不返回签名），第一张图片之前的文字携带的签名在文字之前返回；`store:false` 的客户端把全部步骤原样放回 `input` 即可（官方要求如此）。其他模型的步骤不变。有函数调用时状态为 `requires_action`；输出上限与内容拦截为 `incomplete`；停止序列、`malformed_function_call` 等其他结束原因与其他协议一样为 `completed`。

SSE 使用相同的事件名与 JSON `event_type`：`interaction.created` → `step.start` → `step.delta` → `step.stop` → `interaction.completed`。步骤以 `index` 对应，思考的增量为 `thought_summary` 与 `thought_signature`，已带签名的思考再遇到签名时另起一步；`model_output` 进行中到达的只带签名的思考（流式与非流式）暂存到这段正文结束后再作为 thought 步骤输出，与上一个相同的签名只输出一次，正文保持一个步骤；随后是不带签名的函数调用或不带签名的思考摘要时排在它们之后，回传时不会成为不带签名的调用的签名；NB3 图片自己的签名不暂存，结束当前的 `model_output` 后紧接着输出，图片另起一步；音频增量为 `{type:"audio",data,mime_type,sample_rate,channels}`。与其他流式入口一样，写出响应头前等待首个事件（带排队上限的请求最多 50 秒，没有排队上限时默认 10 秒，见上文“流式请求在写出响应头前等待首个事件”一段），首个事件就是错误时返回 Gemini HTTP 错误对象；开始推流后，10 秒无语义事件时发送 `: ping`，上游错误或缺失终态发送 `error` 事件 `{"event_type":"error","error":{"code":"<RPC 状态名>","message":"..."}}` 并结束，消息与 HTTP 错误一样按官方措辞脱敏；客户端断开会取消上游生成。

### Gemini GenerateContent

`POST /v1beta/models/{model}:generateContent`、`:streamGenerateContent` 与 `:countTokens` 接受：

```json
{
  "contents": [{"role":"user","parts":[{"text":"Hello"}]}],
  "systemInstruction": {"role":"user","parts":[{"text":"Be concise"}]},
  "generationConfig": {},
  "tools": [],
  "toolConfig": {},
  "safetySettings": [{"category":"HARM_CATEGORY_HARASSMENT","threshold":"BLOCK_ONLY_HIGH"}]
}
```

`safetySettings` 也可写成 `safety_settings`，不是数组或条目字段类型不对时返回 400；类别与阈值的取值见上文 GenerateContent 的 safety settings。

Content 字段为 `role` 与 `parts`。`role` 为 `user`（或省略）、`model`/`assistant`、`function`/`tool`、`system` 或 `developer`。`system`、`developer` 消息（中转与 Agent 框架按 OpenAI 写法转来的系统消息，原先返回 `400 unsupported content role`）只接受文本、空的忽略，带媒体或函数时返回 400：出现在任何对话消息之前的并入系统指令（另起一行接在 `systemInstruction` 之后）；对话中途的留在原位，与 Anthropic 的 `system` 角色消息一样以 `<system-reminder>` 包成单独一轮用户消息发送（`Content.FromSystem`，`OMNI_IGNORE_SYSTEM_PROMPT` 时整轮去掉，与相邻的用户消息不合并）。上游 Mag1cFall/AIStudio2API 529043e 把中途的系统消息并进相邻的用户消息，这里不照搬。Part oneof：

| Part | 字段 |
| --- | --- |
| text/thought | `text`、可选 `thought`、`thoughtSignature` |
| inline data | `inlineData:{mimeType,data}`；可带 `imageMetadata:{referenceType}`（参考图角色，只对 NB3 范围，见下文） |
| file data | `fileData:{mimeType?,fileUri,displayName?}`；`fileUri` 必需，`mimeType` 可省略；可带 `imageMetadata:{referenceType}`（同上） |
| function call | `functionCall:{id,name,args}`；`args` 缺省或为 `null` 按 `{}` |
| function response | `functionResponse:{id,name?,response,parts?}`；`name` 可以为空（按调用 ID 或唯一待返回的调用补名），`response` 为 `null` 按 `{}`，`parts` 为附带的媒体（`inlineData` 或 `fileData`） |
| executable code | `executableCode:{language,code}` |
| code result | `codeExecutionResult:{outcome,output,error}`；输出时 `OUTCOME_OK` 写 output、其余写 error，outcome 不确定（上游为 `null` 或不在表中）时两个都写；回放时 `LANGUAGE_<n>`、`OUTCOME_<n>` 按编号发回，其他不认识的名称按 0 |

函数结果的媒体与 OpenAI 入口一致拆分：`functionResponse.response` 里以 base64 内嵌的图片与文件（`{"result":[…]}`，即 new-api 把 OpenAI 的数组结果转成 Gemini 时的包装；`{"content":[…]}`，即 MCP 工具结果；内容块的写法见 OpenAI Chat 一节）与 `functionResponse.parts` 的媒体作为真正的媒体附在这组工具结果之后的用户消息里，结果原位置换成文字说明。历史中任何位置没有对应调用的工具结果（客户端截断或压缩上下文时把调用那一轮裁掉了，同一个结果发了两次）改写成 `Tool result <名称>: <结果 JSON>` 文字说明（名称为空时写 `(<调用 ID>)`）；各协议都经过同一步（`internal/api/turns.go` 的 `orphanResultsAsText`，改写成文字的做法参照上游 Mag1cFall/AIStudio2API d94bf91，关联顺序与说明的位置不同，见下文；放在协议层做：WAA binding 按改写后的历史计算）。按顺序记下待返回的函数调用，普通用户消息（不含工具结果）之后清空，没有部件的用户消息（Responses 的空消息，编码时整条跳过）不清空，与编码时相同；每组连续的工具结果先全部按调用 ID 关联（同 ID 的调用不止一个时先找同名的），剩下的有名称的结果按同名的待返回调用（多个时取最早的）关联，最后没有名称的结果按唯一的待返回调用关联。先按名称再按唯一：排在前面的无名结果不会因为同名结果还没取走调用而被判为孤立。上游 d94bf91 在编码层逐个结果依次按调用 ID、唯一待返回调用、同名调用关联并原位替换成文字：无名结果排在前面、面对两个待返回调用时被改写成文字，留下一个没有结果的调用，改写的说明也留在这组结果中间；原先这种中段的无名结果交给编码层，报“function result 缺少名称且无法唯一关联调用”按 400 返回。关联上的结果没有名称时补上调用的名称；关联不到的改写成文字说明，连同随它取出的媒体作为一条用户消息放在这组工具结果之后（不插在调用与结果之间，整条消息都是孤立结果时整条移走）。原先只改写历史开头（任何函数调用之前）的，中段的孤立结果按原样发出：有名称时上游以函数结果与调用数量不一致拒绝，没有名称时编码报错按 400 返回。

NB3 范围的参考图角色（原项目 v0.4.1）：用户消息（不是 model 消息；带 `functionResponse` 的用户消息同样算，说明插在这条工具结果消息里、紧跟这张图片）里 `inlineData`、`fileData` 的 part 可带 `imageMetadata:{referenceType}`（或 `image_metadata:{reference_type}`，内外两层各自也认另一种写法，同时写时以 camelCase 为准），取 `BASE_IMAGE`（要编辑的底图）或 `MASK`（遮罩：白色区域要改、黑色区域保留），不分大小写，`REFERENCE_TYPE_UNSPECIFIED`、空串与 `null` 按没写。合并目录判为 NB3 范围的模型（模型名的解析与背景、任务相同，见下文）在这张图片后面紧跟一段英文说明，原文照搬原项目：`BASE_IMAGE` 为 `The previous image is the base image to edit.`，`MASK` 为 `The previous image is an edit mask for the base image: white pixels mark the area to edit and black pixels mark the area to keep. Apply the following edit only inside the white area and keep everything else unchanged.`。例如 `[{inlineData…,imageMetadata:{referenceType:"BASE_IMAGE"}},{inlineData…,imageMetadata:{referenceType:"MASK"}},{text:"把白色区域改成蓝天"}]` 发往上游的是 图片、说明 1、图片、说明 2、文字。说明在整理分轮之后插入（恢复本服务媒体链接、工具结果图片移到随后的用户消息、相邻 model 消息合并之后），作为请求内容进入 WAA binding 原文（`bindingPrompt` 本身不变）；回传历史里的本服务链接没能恢复为图片、按链接文本发送或整段去掉（同一条消息里已有这张图的链接文本）时不插说明。`:countTokens` 经同一个函数插入同样的说明，计数与实际发送的内容一致。报不报错、写不写下面的请求说明在恢复本服务媒体链接之前按客户端写的原样决定，不看文件还在不在、同一条消息里有没有这张图的链接文本，也不看 model 消息里的图片之后有没有被改成源码文字或去掉。取值不对、不是字符串或 `imageMetadata` 不是对象时，NB3 在选号前返回 400 `contents[I].parts[J].imageMetadata: reference_type must be base_image or mask`（`I`、`J` 为客户端请求里的下标：前面有并进系统指令的 `system` 消息、空消息、会合并的消息，或同一条消息里前面有不发送的空文本、思考文本、拆成多段的函数结果时仍是客户端写的位置；文案不带客户端写的值），countTokens 同样 400。model 消息里的参考图角色不插说明、不报错；其他模型（含合并目录里查不到时）不插说明、不报错（写错的也一样），发出的请求与没写 `imageMetadata` 时相同；这两种情况生成请求的请求日志写一行说明（见 [logging.md](logging.md) 的 API 请求一节）。`imageMetadata` 写成任何 JSON 值都不改变请求体解码的结果，解码出错时的文案与原先相同。OpenAI Chat 的图片块没有对应字段；Interactions 写在图片内容块的 `annotations` 里，见 [Gemini Interactions](#gemini-interactions)。

取值都写对之后再核对张数（只对 NB3 范围，countTokens 同样；`internal/api/image_options.go` 的 `checkTurn`）。`contents` 里每条用户消息各算一轮，历史里的也核对：

| 一轮里的图片 | 处理 |
| --- | --- |
| 底图多于一张，或遮罩多于一张 | 400 `contents[I].parts[J].imageMetadata: only one base_image is allowed per turn, and contents[I].parts[K] is already marked as base_image`（遮罩为 `mask`）：`J` 为第二张，`K` 为先标的那一张 |
| 有一张遮罩，另有两张以上图片，没有标底图 | 400 `contents[I].parts[J].imageMetadata: when a turn has a mask and two or more other images, one of those images must be marked as base_image`：`J` 为遮罩 |
| 标了底图，没有遮罩 | 照原样发送，请求日志写一行说明（一次请求最多一行） |
| 只有遮罩，或遮罩之外只有一张图片 | 照原样发送，不写说明：只有一张时它就是底图，没有别的图片时改的是上一轮的图 |

- 依据是官方对公开 API 的说明：一轮里底图最多一张、遮罩恰好一张；遮罩之外有两张以上图片时要标出底图；只有底图没有遮罩时返回 400。最后一种本服务照发：角色只是图片后面的一句英文说明，发往上游的请求里没有角色字段，只标底图也有用。AI Studio 网页协议有没有对应字段没有证实。
- “另外的图片”按客户端写的 `inlineData`、`fileData` 的类型算。PDF 等附件、看不出类型的文件、`functionResponse` 里的图片与文字里的本服务链接都不算，宁可照发也不误拒。
- 要求放大或分层 SVG（`imageConfig.task` 为 `UPSCALE`、`SVG_LAYERING`）时不核对张数、不写上面这行说明：任务真的发送时角色与遮罩本来就不发（见下文“放大与分层 SVG”的表）。

`fileData.fileUri` 指向本服务 `/media/<文件名>` 且文件仍保存着时，用户消息里的恢复为内联媒体，模型消息里的只恢复图片（见下文“生成媒体链接”），不按已上传文件查找。`fileData` 省略 `mimeType` 时（官方 Files API 的 `fileUri` 自带类型）按 `displayName` 的扩展名推断，推断不出再按 `fileUri` 路径（URL 取 path，不含查询参数）的扩展名推断，仍推断不出时留空；本服务上传的文件按文件 ID 发送，不依赖这里的类型，YouTube 等外部媒体 URL 按外部媒体处理。缺少 `fileUri` 时返回 400。

`generationConfig` 全字段：

| 类别 | 字段 |
| --- | --- |
| sampling | `temperature`、`topP`、`topK`、`seed`；`frequencyPenalty`、`presencePenalty` 接受任意值并忽略 |
| media | `mediaResolution`：`MEDIA_RESOLUTION_LOW`、`MEDIA_RESOLUTION_MEDIUM`、`MEDIA_RESOLUTION_HIGH`，不区分大小写；其他值在选号前返回 400 |
| output limits | `candidateCount`、`maxOutputTokens`、`stopSequences` |
| log probabilities | `responseLogprobs`、`logprobs` 接受任意值并忽略 |
| structured output | `responseMimeType`、`responseSchema`、`responseJsonSchema`；`responseFormat` 的 `text:{mimeType,schema}` 与之等价（`APPLICATION_JSON`、`TEXT_PLAIN` 换成 MIME）；NB3 范围不发给上游，见下文 |
| modalities | `responseModalities` |
| image | `imageConfig:{aspectRatio,imageSize,background,task,outputMimeType,outputCompressionQuality,imageOutputOptions}`；`responseFormat` 的 `image:{aspectRatio,imageSize,background,mimeType}` 与之等价（`ASPECT_RATIO_*`、`IMAGE_SIZE_*` 枚举名换成取值）；`background`、`task` 与输出格式只对 NB3 范围生效，见下文 |
| video | Omni：`responseFormat` 的 `video:{aspectRatio,duration,resolution,frameRate,fps}` 与扩展字段 `videoConfig:{task,aspectRatio,durationSeconds,resolution,frameRate,fps}`，见 [Omni 视频设置与模型名后缀](#omni-视频设置与模型名后缀)；`responseFormat` 可以是单个对象或数组，`null` 为未设置 |
| thinking | `thinkingConfig:{thinkingBudget,thinkingLevel,includeThoughts}`；`thinkingBudget:-1`（动态思考）按未设置处理，使用模型默认强度；`includeThoughts:false` 照常思考但不返回思考正文（保留签名），未设置时返回思考 |
| transcription | `transcriptionConfig:{languageCodes,customVocabulary,wordTimestamps,speakerLabels,smartTranscription}` |
| speech | `speechConfig` |

上表的键名（含各层嵌套对象与数组里的对象）都可以写成 snake_case，并可与 camelCase 混写：官方接口按 proto3 JSON 的规则，每个字段的 camelCase 名与 proto 原名都接受。LiteLLM 的 Gemini 渠道就是混着发的：`{"generationConfig":{"max_output_tokens":1000,"top_p":0.8,"stop_sequences":["END"],"thinkingConfig":{"includeThoughts":true}}}`。`internal/api/gemini_config_keys.go` 在解码前把键名统一成 camelCase（`generateContentRequest` 与 `requests` 包装里的也统一），规则：

- **没有 snake_case 键时原文不动**：解码结果与类型不对时的 400 文案都和原先相同；请求体里 `generationConfig` 与其他字段同时有类型错误时，先报其他字段的（原先按出现的先后）。
- **Schema 不动**：`responseSchema`、`responseJsonSchema` 与 `responseFormat.text.schema`（及它们的 snake_case 写法）里是用户定义的属性名，内容与属性的先后顺序原样保留。
- **同一个字段两种写法都有**：以 camelCase 为准，与书写顺序无关；camelCase 写成 `null` 或空字符串算没写，用 snake_case 的；两边都是对象时（`thinkingConfig` 与 `thinking_config`）逐个字段合并，数组与 Schema 整个以 camelCase 的为准。
- **`generationConfig` 与 `generation_config` 都写**：按同一规则逐个字段合并，以 `generationConfig` 为准（原先整个丢掉 `generation_config`，只有 `generationConfig` 没写任何认识的字段时才用它）。`generation_config` 不是对象时忽略。
- **只写 `generation_config`**：照旧（Schema 重新序列化一遍，属性名不改，先后按名字排序）；里面同一个字段两种写法都有时也以 camelCase 为准（原先取哪个是随机的）。带下划线的 `_responseJsonSchema` 里用户定义的属性名也原样保留（原先会被改成 camelCase）。

官方遇到两种写法都有时怎么处理没有核实过，以上是本服务的约定。原先写在 `generationConfig` 里的 snake_case 键除 `media_resolution` 外都被丢掉，不报错；现在与 camelCase 写法同样校验，例如 `candidate_count:2` 返回 400。`tools`、`toolConfig` 与 part 里的字段不在此列（`inline_data`、`file_data` 等已另外支持的除外）：`function_declarations`、`function_call`、`function_response` 仍不认。

`responseModalities` 接受 `TEXT`、`IMAGE` 与 `AUDIO`，`AUDIO` 与其他模态互斥；枚举零值 `MODALITY_UNSPECIFIED`（SDK 序列化未赋值的枚举时会带上）忽略，只有它时与省略 `responseModalities` 相同，其他值返回 400。图像模型省略模态或仅请求 `IMAGE` 时发送 `[IMAGE,TEXT]`；`imageConfig` 保留显式宽高比与尺寸，支持输出分辨率的模型省略图片配置时使用 `1K`。NB3 范围（见 [ListModels](#listmodels)）省略尺寸时（不写 `imageConfig`、或只写宽高比）用所选账户目录的默认分辨率（field 91，NB3 为 `2K`；目录没有给出时 `1K`），`imageSize` 为 `auto`（不分大小写）时不发尺寸、由模型决定（只写了 `auto` 时不发 image config）；`512`（含 `IMAGE_SIZE_FIVE_TWELVE`）改按 `1K` 发送并写一行请求说明（见 [图片设置（NB3）](#图片设置nb3)）；其他尺寸（含 `8K`）原样发送，其中像素尺寸（如 `768x512`）不与宽高比一起发（同一节）。Build 通道相同。

NB3 范围的背景与任务（原项目 v0.4.1）：`imageConfig.background` 与 `responseFormat.image.background` 取 `auto`、`opaque`、`transparent`（不分大小写，可带 `BACKGROUND_` 前缀，`BACKGROUND_UNSPECIFIED` 按没写）；`imageConfig.task` 取 `upscale`（放大客户端带的图片）或 `svg_layering`（分层 SVG：响应为 `image/svg+xml` 与 PNG 预览两段 `inlineData`，原样返回）（不分大小写，`TASK_UNSPECIFIED` 按没写）；`null` 与省略为没写。背景按出现顺序合并，`responseFormat.image` 里写的优先，没写时保留 `imageConfig` 的；宽高比与尺寸照旧由 `responseFormat.image` 整个替换 `imageConfig` 的；`responseFormat.image` 不认 `task`。只对合并目录（各账户目录合并的结果）判为 NB3 范围的模型解析与校验（模型名先按目录 ID 及后缀、`long-`/`full-` 前缀的写法解析，解析不到时再按目录别名 `capability_options.aliases` 查：用不含原名的目录别名请求 NB3 时同样生效，与生成时把别名换成正式 ID 一致；别名后面再带后缀或前面带前缀时不认）：取值不对或不是字符串时返回 400，`generationConfig.imageConfig: background must be auto, opaque or transparent`（写在 `responseFormat.image` 里时前缀为 `generationConfig.responseFormat.image:`）、`generationConfig.imageConfig: task must be upscale or svg_layering`，文案不带客户端写的值；其他模型（含合并目录里查不到时）不解析、不报错，发出的请求与没写这些字段时相同，请求日志写一行说明。发送前按所选账户的目录行再定（GenerationConfig field 27 的第 3、4 项）：背景只在账户目录行属于 NB3 范围且有能力码 102 时发送，任务只在账户目录行属于 NB3 范围时发送；Build 通道两项都不发（Gemini API 的 `imageConfig` 只写宽高比与尺寸，与原项目相同）；没发的各写一行说明（见 [logging.md](logging.md) 的 API 请求一节）。任务真的发送时（Playground、账户目录行属于 NB3 范围）请求不带工具：函数声明、联网搜索、代码执行等整组不发，不看目录（官方说明这两种任务不带工具），请求日志记一行（见[函数与 Google 工具](#函数与-google-工具)）；对话与图片设置里这两种任务不收的内容也不发，见下一段。例如 NB3（账户有码 102、默认 2K）收到 `imageConfig:{background:"TRANSPARENT"}` 时 field 27 为 `[null,"2K",2]`，`imageConfig:{task:"UPSCALE",imageSize:"4K"}` 为 `[null,"4K",null,1]`。流式与非流式相同，snake_case 写法（`generation_config.image_config.background` 等）同样生效；countTokens 不看这几项（与其他 generationConfig 字段一样），写错也照常计数。

NB3 的放大与分层 SVG 任务只发官方说明收的内容：任务真的发送时（Playground、账户目录行属于 NB3 范围，与 field 27 发送任务的条件相同），发送前去掉下表里的内容，每去掉一样请求日志写一行（原文见 [logging.md](logging.md) 的 API 请求一节），请求照常发送。各入口共用（Gemini 原生、OpenAI Chat、Interactions；`output_format:"svg"` 的 OpenAI Images 与 Responses 只有分层 SVG）。官方说明都出自公开 API，AI Studio 网页协议是否同样拒绝没有证实。

| 内容 | 放大（`upscale`） | 分层 SVG（`svg_layering`） |
| --- | --- | --- |
| 对话 | 停在最近一条带图片的消息，之后的消息不发。它是模型消息时原样留下，前面的历史与签名照带（官方的写法：历史停在上一条模型消息，不带末尾的用户消息；放大会用上一轮生成时的提示词）；是用户消息时它就是要放大的这一轮。最后一轮只有空白文字时照原样发（官方说明可以带） | 只发最后一轮用户消息（末尾连着的几条合成一条），历史不发：官方说明只支持单轮。最后一轮没有图片时带上前面最近一条消息里的图片，排在最前、不带签名（“把刚才那张图分层”）；历史停在带图片的模型消息时只发它的图片 |
| 要放大的这一轮里的文字、PDF、音频、视频、工具结果 | 不发，只留图片（官方说明这一轮有文字或别的媒体返回 400） | 照发 |
| [参考图角色](#gemini-generatecontent) | 角色的英文说明不发，遮罩图片一并不发 | 同样不发（Google Cloud：“Can't be combined with binary masks (`BASE_IMAGE` or `MASK`)”），底图照发、不带说明；去掉遮罩后最后一轮没有图片时照上面的规则带上前面的图片。`/v1/images/edits` 带 `mask`、`output_format` 又为 `svg` 时相同 |
| 宽高比（含模型名后缀给的）、背景、系统指令 | 不发 | 照发 |
| 分辨率 | 只收 `2K`、`4K`、`8K`：`512`、`1K` 与像素尺寸（如 `768x512`）不发，按没写处理（发目录默认的 2K；目录没有给出 2K 及以上的默认值时不发尺寸，官方说明省略时按 2K 放大） | 照发 |

- 历史以模型消息结尾时，协议层在选号之前补的“请从这里接着写”用户消息（见 Anthropic assistant prefill 一段）在两种任务里都不发，写一行 INFO。原先放大带着这句话发送，正好成了官方说明会拒绝的“带文字”。
- 放大到 8K 至少要约 2K 的输入图片（官方说明：超过 2048 个 32×32 的块，约 210 万像素；或长边不小于 4096），更小的返回 400。输入太小时尺寸照发、不换成别的，写一行说明列出太小的图片；要到 8K 可以先放大到 2K。读不出大小的（文件 ID、地址、HEIC 等）不判断。
- 要放大而整段对话里没有图片（只有遮罩也算没有）时返回 400 `the upscale task needs an image to upscale, but the conversation contains no image`，不发上游。要分层而最后一轮只有遮罩、前面也没有图片时返回 400 `the svg_layering task does not accept masks, and the last turn contains nothing else`。
- 模型历史里有还原不到签名的图片时，分层 SVG 不写“没有带回思考签名、照原样发送”的说明（历史不发，见 [logging.md](logging.md)）；任务没有发送、历史照发时才写。
- Build 通道与不在 NB3 范围的账户不发任务，上面这些内容照原样发送；换号时下一个账户按客户端原来的请求重新判断。官方说明放大一次最多 14 张图片，超过时照发。countTokens 不看任务，按原来的对话计数。

NB3 不支持结构化输出：所选账户的目录行属于 NB3 范围时，不发 GenerationConfig field 8（response MIME type）与 field 9（response schema），Build 不发 `responseMimeType` 与 `responseJsonSchema`；请求其余部分照常发送，回复不一定是 JSON，请求日志写一行（原文见 [logging.md](logging.md) 的 API 请求一节）。只在 `Client.Generate` 选中账户之后去掉一次（`prepareImageStructuredOutput`），各入口的写法都覆盖：Chat 的 `response_format`、Responses 的 `text.format`、Messages 的 `output_config.format` 与 `output_format`、Gemini 的 `responseMimeType`、`responseSchema`、`responseJsonSchema` 与 `responseFormat.text`、Interactions 的 `response_format`；各入口自己的校验（例如不认识的 `type` 返回 400）不变，输出模态也不变（Interactions 只写 `type:"text"` 时照旧只要文字）。官方的两套公开文档都把结构化输出列为不支持，其中只有 Google Cloud 一套写明设置 `responseMimeType`、`responseSchema`、`responseJsonSchema` 返回 400；AI Studio 网页协议是否同样拒绝没有证实。原文说的是设置 `responseMimeType`，没有限定取值，所以只写 `text/plain` 时也不发，它与没写相同，只记一行 INFO。旧图片模型与目录行不在 NB3 范围的账户照旧发送。

NB3 范围的输出格式（原项目 v0.4.1）：`imageConfig.outputMimeType`、`imageConfig.outputCompressionQuality`、`imageConfig.imageOutputOptions:{mimeType,compressionQuality}` 与 `responseFormat.image.mimeType` 要求 PNG 或 JPEG 时，本服务在返回前把模型给的图片在本机转成要求的格式（`inlineData.mimeType` 随之改变），输出格式不发给上游；写法、优先级、错误文案、不转换的情形（webp、透明背景要 JPEG、8K）、像素上限与并发数见 [图片设置（NB3）](#图片设置nb3) 的“本机输出格式转换”。只对合并目录判为 NB3 范围的模型解析与校验；其他模型不解析、不报错、不转换，请求日志写一行说明。例如 NB3 收到 `imageConfig:{outputMimeType:"image/jpeg",outputCompressionQuality:85}`、模型给 PNG 时，响应的 `inlineData` 为质量 85 的 `image/jpeg`；`responseFormat.image.mimeType:"IMAGE_WEBP"` 返回 400 `generationConfig.responseFormat.image.mimeType must be IMAGE_PNG or IMAGE_JPEG`。流式与非流式相同，snake_case 写法（`generation_config.image_config.output_mime_type` 等）同样生效；countTokens 不看这几项。

`speechConfig.voiceConfig` 与 `multiSpeakerVoiceConfig` 互斥；单声音必须提供 `prebuiltVoiceConfig.voiceName`，每个多说话人条目必须提供非空 `speaker` 与 `voiceConfig.prebuiltVoiceConfig.voiceName`；`multiSpeakerVoiceConfig.mode` 可选 `VERBATIM` 或 `CONVERSATIONAL`。文本 part 的 `speechMetadata`（或 `speech_metadata`）`{speaker,style}` 写入 Part field 41。能力码 85 的模型把未带 speaker 的文本按行拆分，以配置中说话人名加冒号开头的行开始新分段，续行并入上一分段，首个说话人行之前的文本不发送；没有匹配行的文本原样发送。旧 TTS 模型把 `speechMetadata` 写回 `speaker: 台词` 前缀与 `style\n\n` 说明段落。`transcriptionConfig.smartTranscription=true` 与显式 true 的 `wordTimestamps` 或 `speakerLabels` 互斥；language code `detect` 归一为空自动检测。

单声音 speech config：

```json
{"voiceConfig":{"prebuiltVoiceConfig":{"voiceName":"Kore"}}}
```

多说话人：

```json
{
  "multiSpeakerVoiceConfig": {
    "speakerVoiceConfigs": [{
      "speaker": "Speaker A",
      "voiceConfig": {"prebuiltVoiceConfig":{"voiceName":"Kore"}}
    }]
  }
}
```

tool group 字段：

| 工具 | 字段 |
| --- | --- |
| functions | `functionDeclarations:[{name,description,parameters,parametersJsonSchema}]`，或 `function_declarations`（`parametersJsonSchema` 也可写 `parameters_json_schema`） |
| search | `googleSearch` 或 `googleSearchRetrieval`，或 `google_search`、`google_search_retrieval` |
| URL | `urlContext` 或 `url_context` |
| code | `codeExecution` 或 `code_execution` |
| maps | `googleMaps` 或 `google_maps` |
| image search | `imageSearch` 或 `image_search` |

snake_case 与 camelCase 两种写法映射结果相同，同一工具组里两种写法都写了时一并映射（函数 camelCase 的在前）；写错时的错误文字带客户端写的键名，如 `google_search must be an object`、`function_declarations must be an array of function declarations`。`fileSearch`、`computerUse`、`mcpServers`、`enterpriseWebSearch`、`retrieval` 等本服务不支持的工具（两种写法）仍不发送。

`googleSearch.searchTypes` 可以包含 `webSearch` 与 `imageSearch` 空对象；未提供或两项均未启用时默认 web search。`timeRangeFilter.startTime/endTime` 使用 RFC 3339 Nano。`googleSearch` 与 `google_search` 里的键同样两种写法都认（`search_types`、`web_search`、`image_search`、`time_range_filter`、`start_time`、`end_time`），同一项两种写法都写了时以 camelCase 为准。`googleSearchRetrieval` 接受任意对象并映射为 Google Search，`dynamicRetrievalConfig`（旧版动态检索阈值）没有对应参数，忽略。tool choice 位于 `toolConfig.functionCallingConfig:{mode,allowedFunctionNames}`，接受 `AUTO`、`NONE`、`ANY` 与 `VALIDATED`，枚举零值 `MODE_UNSPECIFIED` 与省略相同（按 `AUTO`）；`allowedFunctionNames` 限定可调用的函数（见上文工具选择）。

`:countTokens` 返回：

```json
{"totalTokens": 123}
```

非流式生成响应：

```json
{
  "candidates": [{
    "content": {"role":"model","parts":[]},
    "index": 0,
    "finishReason": "STOP",
    "finishMessage": "...",
    "groundingMetadata": {},
    "citationMetadata": {}
  }],
  "modelVersion": "gemini-requested-model",
  "responseId": "request-id",
  "usageMetadata": {
    "promptTokenCount": 10,
    "candidatesTokenCount": 20,
    "thoughtsTokenCount": 5,
    "toolUsePromptTokenCount": 0,
    "totalTokenCount": 35
  }
}
```

NB3 范围的图片模型经 Build 通道生成、上游给了按模态的明细时，`usageMetadata` 另带 `promptTokensDetails`、`candidatesTokensDetails`、`toolUsePromptTokensDetails`，元素为 `{modality,tokenCount}`，字段名、模态名与数值都照上游，没给的一项不写。Playground 通道与其他模型没有这几项（文本等模型的响应保持不变），其他入口的 `usage`、请求日志与用量账本也不带。

输出 Part 使用与输入相同的 `text`、`thought`、`thoughtSignature`、`inlineData`、`fileData`、`functionCall`、`executableCode`、`codeExecutionResult`。转录文本可以携带：

```json
{
  "text": "...",
  "transcriptionMetadata": {
    "speaker": "Speaker 1",
    "timestamps": [{
      "start":{"seconds":0,"nanos":0},
      "end":{"seconds":1,"nanos":250000000}
    }]
  }
}
```

`groundingMetadata` 字段为 `searchEntryPoint`、`groundingChunks`、`groundingSupports`、`retrievalMetadata`、`webSearchQueries`、`googleMapsWidgetContextToken`，NB3 范围经 Build 通道另有 `imageSearchQueries`。`searchEntryPoint` 包含 `renderedContent`、`sdkBlob`；`groundingChunks` 元素的 oneof 为 `web:{uri,title}`、`image:{sourceUri,title?,domain?,imageUri?}`（`sourceUri` 为图片所在网页，`imageUri` 为图片自己的地址、只有 NB3 范围经 Build 通道才有）、`retrievedContext:{uri,title,text}`（Build 通道）或 `maps:{uri,title,text,placeId}`，读不出来源的占位项输出为空对象 `{}`，`groundingChunkIndices` 照常对齐；`groundingSupports` 元素包含 `segment:{partIndex,startIndex,endIndex,text}`、`groundingChunkIndices` 和可选 `confidenceScores`，没有来源下标（上游没给或给了空数组）时与官方 API 一样省略 `groundingChunkIndices`（旧版本输出 `null` 或 `[]`）；`retrievalMetadata` 包含 `googleSearchDynamicRetrievalScore`。`citationMetadata.citationSources` 的元素包含 `uri`、`title`、`startIndex`、`endIndex`。

非流式响应把相邻的同类正文或思考片段合并为一个 Part，不论片段是否带签名；同一段里出现多个签名时保留最后一个（gemini-4 等模型给许多正文分片都带签名，按签名拆开时 new-api、SillyTavern 拼接多个 Part 会在句子中间断行）。工具调用、媒体与带转录元数据的 Part 保持独立；引用、搜索来源与用量不产生 Part，也不打断合并。正文或思考中途单独到达的签名挂到正在合并的 Part 上；输出开头的单个签名在合并完成后挂到随后的第一个 Part 上，该 Part 合并后已带签名时前置签名单独成 Part，不因前置签名拆开连续正文。其余无处可挂的独立签名（工具调用、媒体之后，以及流式响应中的独立签名）以 `{"text":"","thought":true,"thoughtSignature":"..."}` 承载，作为输入回传时还原为纯签名 Part。

`modelVersion` 为请求的模型名去掉 `-low`、`-128`、`-nothinking` 等后缀（与 OpenAI、Anthropic、Responses、Interactions 的 `model` 一致），流式的每一帧相同，不换成上游报告的实际服务模型版本；额度用完改用其他模型（`MODEL_FALLBACKS`）时为实际使用的目标模型（改用在提交响应头之后才决定时，之前写出的心跳块仍是请求的模型，之后的块含心跳块为目标模型）；实际服务的模型与请求的不是同一系列时，管理日志另记 `served_model`（同一系列的版本号差异不记录）。

`:streamGenerateContent` 与官方一致：带 `alt=sse` 时使用 SSE，不带时返回逐块写出的 JSON 数组（`application/json`）。开启数据型心跳（`STREAM_DATA_HEARTBEAT`，默认开启，官方 SDK 直连时除外）时 SSE 每次心跳都写一块空候选块（首个事件还没到就提交响应头时，提交时也写一块） `{"candidates":[{"content":{"parts":[{"text":""}],"role":"model"},"index":0}],"modelVersion":…,"responseId":…}`（上一块是思考时 part 为 `{"text":"","thought":true}`），不带 `finishReason` 与 `usageMetadata`；new-api 把它转成空增量转发给它的客户端，空行则被它丢弃。JSON 数组格式与关闭时的 SSE 心跳都是一个空行：JSON 数组元素之间的空白不影响解析，SSE 中的空行不构成事件，官方 SDK 与 new-api 都直接跳过。SSE 不使用 `: ping` 注释帧：google-genai Python SDK 把不以 `data: ` 开头的行当作分行的 JSON 错误体拼接解析，注释行会让整个流报 `UnknownApiResponseError`。每个语义事件发送一个部分 `GenerateContentResponse`，包含 `responseId`、`modelVersion` 与一个 candidate Part、grounding 或 citation；最后一帧包含 candidate `finishReason`、可选 `finishMessage`（与非流式相同，上游给出的结束说明优先，见第 5 节“Finish 与错误”）和 `usageMetadata`。响应头后的错误以 `{"error":{"code","message","status"}}` 作为一帧（SSE 的 `data:` 或数组元素）发出。

### Files、Transcribe 与媒体

`POST /v1/files` 接受 multipart `file` 与 `purpose`，两者可以按任意顺序到达。文件上限 512 MiB，请求额外允许 1 MiB multipart overhead；普通 scalar part 上限 64 KiB。filename、非空 file 和非空 purpose 必需。Content-Type 为空或 `application/octet-stream` 时从文件前缀检测 MIME。

File object：

```json
{
  "id": "file_...",
  "object": "file",
  "bytes": 1234,
  "created_at": 0,
  "filename": "document.pdf",
  "purpose": "assistants",
  "status": "processed"
}
```

`POST /v1/files` 与 `GET /v1/files/{id}` 返回该对象。`GET /v1/files/{id}/content` 返回原始 body，并设置 `Content-Type`、attachment `Content-Disposition` 和已知时的 `Content-Length`。`DELETE /v1/files/{id}` 返回：

```json
{"id":"file_...","object":"file","deleted":true}
```

未知文件返回 404 `file_not_found`，超过大小限制返回 413 `file_too_large`。Drive file 绑定创建账户；跨账户生成会临时复制文件并在本次尝试结束后清理副本。

`POST /v1/audio/transcriptions` multipart 字段：

| 字段 | 取值与处理 |
| --- | --- |
| `file` | 必需非空；`audio/*`、`video/mp4`、`video/webm`；最大 512 MiB |
| `model` | 默认 `gemini-3.5-transcribe`；接受可选 `models/` 前缀 |
| `response_format` | `json`、`text`、`verbose_json`、`diarized_json`；默认 `json` |
| `language` | 语言码；`detect` 与 `auto` 映射为空自动检测 |
| `temperature` | `0..2` |
| `custom_vocabulary` | 可重复文本字段或 JSON string array |
| `word_timestamps`、`speaker_labels`、`smart_transcription` | `true` 或 `false` |
| `prompt` | 当前 wire 无对应字段，非空值返回 400 |

`smart_transcription=true` 与显式 true 的 word timestamps 或 speaker labels 互斥；custom vocabulary 与 word timestamps 互斥。每次账户尝试创建临时 Drive file，生成结束、失败或取消后在同账户清理。

`text` 格式返回 `text/plain; charset=utf-8`。`json` 返回 `{"text":"...","usage":...}`。详细格式：

```json
{
  "task": "transcribe",
  "language": "en",
  "duration": 1.25,
  "text": "Hello",
  "segments": [{"id":0,"start":0,"end":1.25,"text":"Hello","speaker":"Speaker 1"}],
  "words": [{"word":"Hello","start":0,"end":1.25,"speaker":"Speaker 1"}],
  "usage": {"input_tokens":10,"output_tokens":2,"total_tokens":12}
}
```

`verbose_json` 与 `diarized_json` 使用同一详细对象形状。`language` 是规范化后的请求语言；`detect` / `auto` 时为空并省略。`segments` 来自 response Part field 23；单词数与 timestamp span 数一致时生成 `words`。

`POST /v1/images/generations`（下表是不在 NB3 范围的模型，NB3 不同的地方见[下文](#nb3-的图片请求)）：

| 字段 | 取值与处理 |
| --- | --- |
| `model`、`prompt` | 必需 |
| `n` | `1`～`4`，省略、`null` 与 `0` 都按 1；大于 1 时依次生成再合并，见[没有图片与多张图片](#没有图片与多张图片)；负数与大于 4 的返回 400 `n must be between 1 and 4`。模型目录里列出、却不是图片模型的，不是 `0` 或 `1` 就返回 400 `AI Studio image models generate one image per request` |
| `size` | `auto`、`1024x1024`、`1536x1024`、`1024x1536` 照原样（只写宽高比 1:1、3:2、2:3）；其他 `WIDTHxHEIGHT`（宽高 1–16384，如 gpt-image、DALL·E 的 `1024x1792`、`1792x1024`、`512x512`）按宽高比取模型目录 `image_aspect_ratios` 里最接近的一种（目录没有列出时取 Gemini 通用的 1:1、2:3、3:2、3:4、4:3、4:5、5:4、9:16、16:9、21:9，按比值的对数比较），分辨率按面积取目录 `image_output_resolutions` 里最接近的一档（512、1K、2K、4K；1K 是模型默认、不写；目录没有分辨率选项时不写）。只换成最接近的档位，不缩放、不裁切、不转码，返回的图片是模型这一档的实际尺寸；宽高比不是精确对应、或按 size 写了分辨率时请求日志记一行说明。写法不对的 size 返回 400 |
| `quality` | `auto`；`low/standard=1K`、`medium/hd=2K`、`high=4K`；写了时优先于按 size 推断的分辨率；其他值返回 400（`xhigh`、`max` 只有 NB3 接受） |
| `response_format` | 省略时每张图同时带 `b64_json` 与 `url`（data URL，同一份数据）；`b64_json` 只给 Base64；`url` 与其他值只给 data URL |
| `output_format` | gpt-image 的 `png`、`jpeg`、`webp`：不转码，按模型输出的格式原样返回，响应顶层 `output_format` 为实际格式；不是 `png` 时请求日志记一行说明 |
| `output_compression`、`background`、`moderation`、`style`、`user` 等 | 接受并忽略 |

响应为 `{"created":<UNIX>,"data":[{"b64_json":"...","url":"data:<MIME>;base64,...","revised_prompt":"..."}],"usage":{...}}`（`response_format` 明确要求时只有其中一个字段）。gpt-image 客户端默认读 `b64_json`，旧的 DALL·E 写法读 `url`，同时带两个字段时两类客户端都能用（原先省略 `response_format` 时只有 `url`）。图片总是以 Base64 内联返回，不存成本服务链接。`usage` 为 gpt-image 写法 `{"input_tokens","output_tokens","total_tokens","input_tokens_details":{"text_tokens","image_tokens":0}}`（输入只有文字提示词，输出为图片与思考的 token），上游没有给用量时省略。`revised_prompt` 只在上游同时返回文本时出现。

#### 没有图片与多张图片

`/v1/images/generations` 与 `/v1/images/edits` 相同，所有图片模型都一样。上游结束了生成却没有给图片时：

| 情况 | HTTP | OpenAI `code` | 消息 |
| --- | ---: | --- | --- |
| 结束原因为内容拦截：`SAFETY`、`RECITATION`、`BLOCKLIST`、`PROHIBITED_CONTENT`、`SPII`、`IMAGE_SAFETY`、`IMAGE_PROHIBITED_CONTENT`、`IMAGE_RECITATION` | 400 | `content_policy_violation` | 按原因的一句说明加 `(finishReason: <原因>)`，后面附上游的结束说明（`finishMessage`），没有时附模型写的文字（`The model replied: …`） |
| 结束原因为 `STOP` 或 `NO_IMAGE`，没有图片、只有文字 | 400 | `content_policy_violation` | `The model replied with text instead of an image: <模型的原话>` |
| 其他：`STOP`、`NO_IMAGE` 而什么都没有，`IMAGE_OTHER`、`OTHER`、`MAX_TOKENS` 等 | 502 | null | `The model did not return an image`，不是 `STOP` 时加 `: finish reason <原因>` |

整条提示词被拦（`promptFeedback`）照旧返回 400 `content_policy_violation`，消息为 `Prompt was blocked … (blockReason: …)`。只有文字也按 400：官方说明安全拒绝可能只给文字、结束原因是 `STOP`（“for text-only safety refusals, `FinishReason` can be `STOP`”，出自公开 API，AI Studio 网页协议是否一样没有证实）；模型反问、闲聊也会落到这里，看附上的原话就能分辨。原先这几种都是 502，new-api、AI SDK 把 5xx 当成可以重试，被拦的提示词会反复生成。附上的文字最多 500 字，含中转自动禁用关键词（`permission`、`quota`、`not allowed` 等，见 `aistudio.RelaySafeText`）的句子换成 `[...]`，全被去掉时不附；请求日志只写结束原因与字数，不写模型的原话。模型目录里列出、却不是图片模型的，一律为 502。

图片模型按合并目录的能力码 21（没有视频码 20）认。只在 Build 目录里的模型没有能力码（Gemini API 的模型列表不给），按名称认：含 `image` 或 `nano-banana` 的算图片模型，其余按不是图片模型。

`n` 为 2～4：上游一次只给一个候选（官方说明 NB3 的 `candidateCount` 只能为 1），本服务依次发 `n` 次同样的请求（同一个请求 ID，上游请求体相同），每次照常选号、排队、换号，再合并成一个响应：

- `data` 按生成的顺序排列，`revised_prompt` 为同一次生成里的文字；`output_format` 为 `svg` 时各次的 SVG 排在最前，其余在后。`usage` 为各次之和，没有出图的那次也算。
- 第一次就没有成功：与 `n` 为 1 时一样返回错误，不再生成。
- 之后某一次没有图片（上表的任何一种）：跳过，接着生成余下的。同样的提示词已经出过图，这一次被拦多半只是偶然。
- 之后某一次出错（额度用完、过载、超时、整条提示词被拦、管理端取消等）：停下，不再生成。
- 后两种返回 200 与已经生成的图片，`data` 比 `n` 少，运行日志写一行（见 [logging.md](logging.md)）。不返回错误：那会丢掉已经用掉额度的图片，中转还会从头再生成 `n` 张。客户端断开时不再生成。
- 不并发：一个请求同时占几个账户会挤掉别的请求。耗时是各次之和，响应在全部生成完之后一次返回，客户端与中转的超时要按 `n` 加长。
- 内存：各次的图片在全部生成完之前都留在内存里（按图片文件的大小，Google Cloud 的公开 API 文档说 8K 的透明 PNG 一张可达 80～155 MB）。写响应时边编码 Base64 边写出，写完一张放掉一张，不另占几倍的内存。

请求日志与用量账本仍是一个请求一条：用量、上游字节、排队与 WAA proof 时间为各次之和，未成功的上游尝试依次列出，账户、通道与结束原因为最后一次出图的，不写生成速度。

#### NB3 的图片请求

合并目录判为 NB3 范围（见 [ListModels](#listmodels)）的模型，`/v1/images/generations` 另按下表处理；模型名按目录 ID 与目录别名认，不认图片后缀（`-4k` 等，原名转发）。没列出的字段与上文相同。`size`、`quality` 为 `auto` 或不写、又没写其他字段时，发出的请求与原先相同（分辨率由所选账户的目录给出，NB3 为 `2K`）。

| 字段 | NB3 的处理 |
| --- | --- |
| `size` | 宽高比同上文。分辨率按面积取最接近的一档，选到 1K 时也明确写 `1K`，含 `1024x1024`、`1536x1024`、`1024x1536`：NB3 不写尺寸时按目录默认的 2K 出图，原先这几种实际得到 2K 图。模型目录的分辨率列表含 8K（field 77 的码 `5`）时可以选到 `8K`；更接近 512 的（如 `512x512`）按 `1K` 发送并写一行说明（NB3 不支持 512，见[图片设置](#图片设置nb3)）；目录没有列出分辨率时按官方说明的 1K、2K、4K 选 |
| `quality` | `low/standard=1K`、`medium/hd=2K`、`high/xhigh=4K`、`max=8K`（目录没有列出 8K 时 `4K`，写一行说明），优先于 `size`；其他值返回 400 `quality must be auto, low, medium, high, xhigh or max`。`xhigh` 与 `high` 相同：4K 之上只有 8K，留给 `max` |
| `background` | `auto`、`opaque`、`transparent`（写法同 `image_config.background`），写进 field 27 的第 3 项；没有能力码 102 的账户与 Build 通道不发、写一行说明。写错返回 400 `background must be auto, opaque or transparent` |
| `output_format` | `png`、`jpeg`（也收 `jpg`）：在本机转换，不发给上游，规则与上限见[图片设置](#图片设置nb3)的“本机输出格式转换”。`svg`：按分层 SVG 任务发送（field 27 的第 4 项为 `2`）。`webp`、`gif`：模型不输出、本机也不转换，按模型原样返回并写一行说明；透明背景要 `jpeg`（官方说明这样组合返回 400）、尺寸为 8K 时同样按模型原样返回并写一行说明。其他值返回 400 `output_format must be png, jpeg, webp, gif or svg` |
| `output_compression` | 0～100 的整数，只用于 JPEG，规则同 `image_config.output_compression`（没写 `output_format` 时只重新压缩模型给的 JPEG）；为 `100`（OpenAI 的默认值）时已经是 JPEG 的图片原样返回，不重新压缩。`svg` 不用它。写错返回 400 `output_compression must be between 0 and 100` |

例如 NB3 收到 `{"size":"1024x1024","background":"transparent","output_format":"png"}` 时 field 27 为 `["1:1","1K",2]`，`{"output_format":"svg"}` 为 `[null,"2K",null,2]`。客户端写了 `output_format` 时响应顶层的 `output_format` 为第一张图片的实际格式。

分层 SVG 的响应：官方说明先给自带图层的 SVG、再给 PNG 预览，SVG 有时没有。`data` 里 SVG 总排在最前，其余图片按模型给的顺序在后，`output_format` 为 `svg`；没有 SVG 时只有预览，`output_format` 为 `png`，运行日志与排查记录写一行。官方说明分辨率为 4K、8K 时只放大 PNG 预览，SVG 里的图层最高 2K。官方建议 4K、8K 与分层 SVG 的客户端超时不短于 300 秒，见[图片格式、分辨率与超时](#图片格式分辨率与超时nb3)。以上官方说明都出自公开 API，AI Studio 网页协议是否一样没有证实。

#### 图片编辑

`POST /v1/images/edits` 收 `multipart/form-data` 与 JSON 两种请求体（`Content-Type` 不是 `multipart/form-data` 的一律按 JSON 读）。请求体上限、密钥校验、请求日志（协议归为 `images`）、`size` 等字段的映射、响应与报错都与 `/v1/images/generations` 共用，旧图片模型与 NB3 都可以用。下表只列与生成不同的：

| 字段 | 取值与处理 |
| --- | --- |
| 图片 | 必需，按出现的顺序排列，第一张是要改的图。multipart：`image`、`image[]`、`image[0]` 等（也认 `images`），可以重复；没有文件名的 part 可以是地址、data URL 或文件 ID。JSON：`images`（也认 `image`），数组或单个，每项为 `{"image_url":"<地址或 data URL>"}`（`image_url` 也可以是 `{"url"}`）、`{"file_id"}`、`{"url"}` 或字符串。格式按文件头认，标错的 MIME 改正后发送：PNG、JPEG、WebP、HEIC、HEIF、BMP、TIFF，GIF 取首帧转成 PNG；其他内容（含 SVG）返回 400。https 地址交给上游读取，文件 ID 为 `/v1/files` 上传的文件 |
| `mask` | 可选，一个，写法与图片相同，但不收 https 地址（遮罩要在本机转换，本服务不替客户端下载），文件 ID 由本服务下载。见下文 |
| `n` | 同生成，multipart 里为文字，不是整数时返回 400 |
| `markup` | 忽略，写一行说明 |
| `stream`、`input_fidelity`、`moderation`、`svg`、`previous_request_id` 等 | 接受并忽略；响应总是一次返回的 JSON |
| `usage` | `input_tokens_details` 按本地分词估算文字（含本服务加的说明），其余算图片：上游只给输入合计，没有按模态的明细 |

发给模型的是一条用户消息，依次为图片、遮罩、提示词。

遮罩：OpenAI 用完全透明的像素（alpha 为 0）标出要改的地方；Google 官方的硬遮罩是同样大小的黑白 PNG，白色（大于 127）为要改的地方，并且说明不支持只有透明度的遮罩。所以本服务先把遮罩换成同样大小的 8 位灰度 PNG，完全透明的像素为白，半透明与不透明的为黑，再配上英文说明：

- NB3：复用[参考图角色](#gemini-generatecontent)的两句，第一张图片后为 `The previous image is the base image to edit.`，遮罩后为 `The previous image is an edit mask for the base image: white pixels mark the area to edit …`。`output_format` 为 `svg` 时例外：分层 SVG 任务真的发送时遮罩与这两句都不发（见 [Gemini GenerateContent](#gemini-generatecontent) 一节“NB3 的放大与分层 SVG 任务只发官方说明收的内容”）；
- 其他图片模型：遮罩后为原项目图片编辑接口的同一句（写作 `for the first image`）。

AI Studio 网页协议有没有硬遮罩字段没有证实，本服务不发，Build 通道也一样，所以遮罩只是很强的提示，**不保证遮罩之外逐像素不变**（官方对硬遮罩也写明不保证，OpenAI 同样说明遮罩只起引导作用）。遮罩没有完全透明的像素（没有透明通道的 PNG、JPEG、黑白遮罩）或解不开时返回 400 `mask must be a PNG image whose fully transparent pixels mark the area to edit`：各家黑白遮罩的约定有正有反，不去猜。宽高比与第一张图片不同（取对数相差超过 0.02）时返回 400 `mask must have the same dimensions as the first image`；同比例而大小不同的照样发送；第一张图片读不出大小时不核对。第一张图片按 EXIF 方向（5 到 8，读 JPEG、WebP 与 PNG 里的）要转 90° 显示时，例如手机竖拍的照片，存储的宽高与看到的横竖相反：遮罩照看到的方向画（官方说明的要求）或照存储的方向画都收。其他图片横竖对调的遮罩同样返回 400。遮罩的转换与图片格式转换共用两个名额（见[图片设置](#图片设置nb3)的“上限”），超过 2000 万像素，或按文件 ID 下载的超过 64 MB 时返回 400。文件 ID 不存在返回 404 `file_not_found`。

没写尺寸（`size` 与 `quality` 都没写或为 `auto`）时，NB3 按输入图片的大小决定：

| 输入图片 | 发送 |
| --- | --- |
| 都在 1K 以内（宽×高不超过 1024×1024 的 1.13 倍，包括上一代图片模型输出的 1K 图，其中最大的是 1:8 与 8:1 的 384×3072、3072×384） | 不发分辨率（`imageSize` 按 `auto`，编码时省略），由模型按原图的大小出图 |
| 有更大的，或有读不出大小的（https 地址、文件 ID、HEIC、HEIF、BMP、TIFF） | 与生成相同，按所选账户的目录发 `2K` |
| `output_format` 为 `svg` | 与生成相同，按目录发 `2K`（官方说明分层任务省略尺寸时就是 2K） |

官方说明编辑图片时省略尺寸按输入的大小、最高 1K 出图：小图固定发 2K 会被放大，大图不发会缩到 1K。这条说的是公开 API 上没有遮罩的编辑，网页协议省略尺寸时是否一样没有证实。宽高比只在写了 `size` 时发送，不写时由模型沿用原图的。所选账户的目录行不在 NB3 范围时按没写尺寸处理，写一行说明。其他图片模型没写尺寸时照旧不发。

经中转时：new-api 的 OpenAI 渠道按 multipart 或 JSON 原样转发这个接口；one-api 自己没有实现（返回“未实现”，请求到不了本服务），要直连本服务。

`POST /v1/audio/speech`：

| 字段 | 取值与处理 |
| --- | --- |
| `model`、`input` | 必需 |
| `voice` | 默认 `Zephyr` |
| `response_format` | 默认 `wav`；支持 `wav`、`pcm`，上游已经返回 `audio/mpeg` 时支持 `mp3` |
| `speed` | 省略/`0` 或 `1` |
| `instructions` | 作为文本 part 的 `speechMetadata.style`；旧 TTS 模型以 `instructions + "\n\n" + input` 形成提示 |

`pcm` 返回上游 PCM body 与 MIME；`wav` 要求上游 `audio/l16` 和有效 rate，再封装 16-bit WAV；响应设置 `Content-Type` 与 `Content-Length`。

旧 TTS 模型的语音请求按官网 wire 在首个文本前写入 `## Transcript:\n`，AUDIO-only generation config 不写默认 `maxOutputTokens`；`responseModalities` 与 `speechConfig` 分别写入官网确认的槽位。

### Video

OpenAI `POST /v1/videos` 接受 JSON 或 multipart：

| 字段 | 取值与处理 |
| --- | --- |
| `model`、`prompt` | 必需 |
| `seconds` | 整数字符串；默认 4 |
| `size` | `1280x720`、`720x1280`、`1792x1024`、`1920x1080`、`1024x1792`、`1080x1920` |
| `input_reference` | JSON 中为 file ID/data URL；multipart 中为文件 |

OpenAI video object：

```json
{
  "id": "operation-id",
  "object": "video",
  "model": "veo-example",
  "status": "queued",
  "progress": 0,
  "created_at": 0,
  "size": "1280x720",
  "seconds": "4"
}
```

`GET /v1/videos/{id}` 返回当前对象。完成时 status 为 `completed`、progress 为 `100`；上游 done 且无 file 时 status 为 `failed`。`GET /v1/videos/{id}/content` 接受省略或 `variant=video`，未完成时返回 409 `video_not_ready`；成功下载设置媒体 `Content-Type`、`attachment; filename="video.mp4"` 和已知的 `Content-Length`。

视频创建成功后按 operation ID 写入以下资源绑定：

```json
{
  "kind": "video-operation",
  "created_at": "2026-01-01T00:00:00Z",
  "video": {
    "model": "veo-example",
    "seconds": "4",
    "size": "1280x720"
  }
}
```

`model`、`seconds`、`size` 与 UTC `created_at` 随创建账户持久保存（自 `created_at` 起保留 72 小时，见“资源绑定按保留期清理”），后续轮询从资源绑定恢复；生成服务或进程重新启动后，OpenAI POST 与 GET 仍返回相同字段。OpenAI 请求显式提供 `size` 时原样保存该公开值，省略时按默认 16:9、720p 保存 `1280x720`。Gemini 请求保存归一化输出尺寸：720p 为 `1280x720` 或 `720x1280`，1080p 为 `1920x1080` 或 `1080x1920`，4k 为 `3840x2160` 或 `2160x3840`。公开对象的 `created_at` 是绑定创建时间的 Unix 秒。

Gemini `:predictLongRunning` 请求：

```json
{
  "instances": [{
    "prompt": "...",
    "image": {
      "inlineData": {"mimeType":"image/jpeg","data":"..."}
    }
  }],
  "parameters": {
    "numberOfVideos": 1,
    "sampleCount": 1,
    "aspectRatio": "16:9",
    "durationSeconds": 4,
    "resolution": "720p"
  }
}
```

`instances` 必须只有一个非空 prompt；image 必须在 `inlineData` 与 `fileData:{mimeType,fileUri}` 中选择一个。`numberOfVideos` 为 0 时读取 `sampleCount`，两者均为 0 时默认 1，最终只接受一个结果。`durationSeconds` 接受 JSON integer 或十进制字符串。duration、aspect ratio 与 resolution 省略时分别为 `4`、`16:9`、`720p`，并与实时模型的 `video_durations_seconds`、`video_aspect_ratios`、`video_output_resolutions` 校验。创建返回 `{"name":"operations/<ID>"}`。Gemini operation 使用同一份持久元数据恢复创建账户与轮询上下文；Gemini 响应只包含 `name`、`done` 与完成后的 `response.generateVideoResponse.generatedSamples`。

`GET /v1beta/operations/{id}`：

```json
{
  "name": "operations/<ID>",
  "done": true,
  "response": {
    "generateVideoResponse": {
      "generatedSamples": [{
        "video": {"uri":"http://<HOST>/v1/videos/<ID>/content","mimeType":"video/mp4"}
      }]
    }
  }
}
```

`response` 只在 done 时出现；done 且无产物时 `generatedSamples` 为空。operation 与结果 file 绑定创建账户。经 `/ultra/v1beta/operations/<ID>` 查询时下载地址带 `/ultra` 前缀（`http://<HOST>/ultra/v1/videos/<ID>/content`），按该地址下载仍使用 Ultra 号池；经 `/pro` 查询时同样带 `/pro` 前缀。

### Live 与 Robotics 公开帧

连接升级后 10 秒内发送 setup：

```json
{
  "type": "setup",
  "model": "gemini-live-model",
  "input_modalities": ["text", "audio", "image"],
  "output_modalities": ["audio"],
  "tools": [{"name":"get_weather","description":"...","parameters":{"type":"object"}}],
  "session_token": ""
}
```

Live input modalities 是 text/audio/image 的非空子集，output 为 `["audio"]` 或 `["text"]`。实时翻译模型要求 output `["audio"]` 与 `"translation":{"target_language_code":"es","echo_target_language":false}`，输入音频的原文经 `input_transcription`、译文经 `output_transcription` 与 `media` 返回；实时转录模型要求 output `["text"]`，可带 `"transcription":{"language_codes":["en"]}`，转写经 `interim_input_transcription`（当前累计文本）与 `input_transcription`（最终文本）返回。两类模型不接受 tools。Robotics input/output 必须分别为 `["text"]` 与 `["text"]`，不接受 translation 与 transcription。数组不接受空字符串或重复项。

setup 之后的客户端对象统一字段为 `type`、可选 `text`、`mime_type`、Base64 `data`、`tool_responses`。各帧字段：

| type | 字段 |
| --- | --- |
| `text` | `text`，且 setup 声明 text |
| `audio` | `mime_type:"audio/pcm"`、`data`；MIME 省略时使用该默认值 |
| `image` | `mime_type:"image/jpeg"`、`data`；MIME 省略时使用该默认值 |
| `media_end` | 无附加字段 |
| `tool_response` | `tool_responses:[{id,name,content}]`，setup 必须声明 tools |
| `close` | 无附加字段 |

服务端对象字段全集：

```json
{
  "type": "text",
  "model": "gemini-live-model",
  "text": "...",
  "mime_type": "audio/l16;rate=24000",
  "data": "<BASE64>",
  "transcription": {"text":"...","finished":true,"duration_ms":1000,"language_code":"en"},
  "tool_call": {"id":"call-1","name":"get_weather","arguments":{}},
  "tool_call_ids": ["call-1"],
  "session_token": "...",
  "resumable": true,
  "raw": {},
  "error": "...",
  "code": "...",
  "retryable": true
}
```

按 type 使用对应字段：`session_opened{model}`、`setup_complete`、`text{text}`、`media{mime_type,data}`、`input_transcription/output_transcription/interim_input_transcription{transcription}`、`tool_call{tool_call}`、`tool_call_cancellation{tool_call_ids}`、`interrupted`、`generation_complete`、`turn_complete`、`session_resumption{session_token,resumable}`、`usage{raw}`、`go_away{raw}`、`provider{raw}`、`closed`、`error{error,code,retryable,raw?}`。

首帧或后续客户端字段无效时发送 `{type:"error",code:"invalid_request",error:"..."}`。上游错误保留原始 `error` 内容。客户端单帧上限 8 MiB，超限发送 WebSocket close code 1009。每次写操作上限 10 秒；会话结束等待读取和发送 goroutine（Go 协程）的上限各 5 秒。

流式端点统一使用 `text/event-stream`，每个 SSE frame 以空行结束：

| 协议 | 首事件 | 内容序列 | usage | 终止事件 |
| --- | --- | --- | --- | --- |
| OpenAI Chat | assistant role chunk | chat completion delta | `include_usage=true` 时位于 finish chunk 之后 | `data: [DONE]` |
| OpenAI Responses | `response.created`、`response.in_progress` | output item / content part / delta / done | 完成 response 的 `usage` | `response.completed` 或 `response.incomplete` |
| Anthropic | `message_start` | `content_block_start`、delta、`content_block_stop` | `message_delta.usage` | `message_stop` |
| Gemini | candidate Part | `GenerateContentResponse` 增量 | 最后一帧 `usageMetadata` | 最后一帧 finish reason |

上游语义事件间隔达到 10 秒时，各流式协议发送心跳并立即 flush：

| 协议 | 心跳（`STREAM_DATA_HEARTBEAT=true`，默认） | 关闭时 |
| --- | --- | --- |
| OpenAI Chat | 空 delta 块：`id`、`model`、`created` 与本流一致，`choices[0].delta` 为 `{}`，`finish_reason` 为 `null`（`include_usage` 时带 `"usage":null`） | SSE 注释帧 `: ping` |
| OpenAI Responses | SSE 注释帧 `: ping`；连续 30 秒没有写出任何事件时，那一次心跳改发 `response.in_progress`（当前的 `response` shell，`sequence_number` 接着递增），之后每满 30 秒再发一次 | 同左 |
| Gemini Interactions | SSE 注释帧 `: ping`（事件都带步骤，没有客户端会忽略的空数据事件） | 同左 |
| Anthropic | 官方 ping 事件 `event: ping` 加 `data: {"type":"ping"}`；Anthropic SDK 识别并跳过，new-api 按官方事件转发 | 同左 |
| Gemini `:streamGenerateContent` SSE | 空候选块（part 为空文本，上一块是思考时为空思考）；首个事件还没到就提交响应头时，提交时另写一块。官方 SDK 直连（`x-goog-api-client` 带 `google-genai-sdk/`、`genai-py/`、`genai-js/` 或 `gl-python/`）时与关闭时相同 | 一个空行 |
| Gemini `:streamGenerateContent` JSON 数组 | 一个空行 | 同左 |

new-api 等中转逐行读取上游 SSE，只转发 `data:` 行，并且在收到第一条 data 之前不给它的客户端写任何字节：空行与 `: ping` 只能保住本服务到中转这一段，数据型心跳能一直传到中转后面 OpenAI 格式的客户端（Gemini 空候选块被转成 `delta.content=""` 或 `delta.reasoning_content=""` 的空增量，与 new-api 自己在流开头写的 role 块同形；没有 `finishReason`，不会被当成回复结束）。Claude 格式的客户端经 new-api 时，提交响应头时写的第一块心跳会让 new-api 先写出 `message_start`（new-api 收到第一条 data 时先补一个起始块，Claude 格式由它生成 `message_start`），之后的空心跳块在转换时被丢弃，流中保活仍要靠 new-api 自己的 ping。new-api 的 OpenAI 渠道落后一块转发（收到下一条 data 才把上一条写给它的客户端），所以首个事件还没到就提交响应头时，OpenAI Chat 在 role 块之后立刻再写一块空 delta，把 role 块顶出去；首个事件已到时不另写。

数据型心跳会改变 new-api 的首字时间统计：new-api 在收到第一条 data 时记首字时间，首个事件晚于响应头等待时，它日志里的首字时间与模型性能的 TTFT、生成速度反映的是本服务提交响应头（写出第一块心跳）的时刻，带排队上限的请求约 50 秒，没有的约 10 秒，而不是真实首字；真实首字时间看本服务请求日志的 `first_event_ms`。数据型心跳还会改变 new-api 的计费：new-api 每读到一条 data 都计一次上游响应（心跳块也算），流结束时没有带 token 的 `usageMetadata`（客户端断开、流被截断）且已收到过 data 时，按估算的输入 token 计费；原先首个事件之前只有换行心跳、没有 data，这类请求计 0。开启后，首个事件之前就断开的请求在 new-api 里按估算的输入计费（第 4 轮工具调用约 16k token，重试 6 次约 96k）。介意时可以关闭 `STREAM_DATA_HEARTBEAT`，只依赖 new-api 的 ping。

Responses 静默时改发 `response.in_progress`：Codex 读 SSE 时空闲 5 分钟就断开，计时只看事件，`: ping` 注释不算；new-api 等只转发 data 行的中转还会丢掉注释，中转后面的客户端那一段一直零字节。强制调用扣住、重新生成、`long-` 续写换轮、隐藏思考（只有签名与用量、不写出事件）期间都可能长时间没有事件。阈值取 30 秒：低于常见的 60 秒读超时（nginx `proxy_read_timeout` 默认值），离 Codex 的 5 分钟也有充足余量；事件不断的流不受影响，仍只有开头那一条 `response.in_progress`。静默按“上一次写出事件”计：心跳计时被只有签名、用量的上游事件重置时，处理完每个事件也按同一阈值检查一次。官方 OpenAI SDK 与 Codex 对重复的 `response.in_progress` 只当作状态提示（Codex 落在未处理事件分支、直接忽略），不推进输出项；原先为避免“打乱按事件推进的状态”不重复发送，现在只在长时间静默时发。

官方 SDK 直连时 Gemini SSE 不写数据型心跳：直连不经过只转发 data 行的中转，换行心跳就能保活，也不再多写一种 SDK 判为无效的块。google-genai Python 的 chats 对流里每一块做 `_validate_response`：没有 `content` 的块都判为无效（1.55 与 2.34 相同），1.55 及以前还把 text 为 `""` 的 part（不论是不是思考）判为无效（2.x 不再这样判）；`send_message_stream` 里任一块无效，这一轮就不写进精选对话历史。本服务 Gemini SSE 的结束块只带 `finishReason` 与 `usageMetadata`、没有 `content`，所以官方 SDK 的 chats 流式这一轮本来就不记历史，换行回退并不能保住对话历史，根因在结束块的形状（与心跳无关，另行处理）。经 new-api 的 Gemini 原生格式中转时，new-api 原样转发 data、默认也不透传 `x-goog-api-client`，中转后面的官方 SDK 同样会收到空心跳块。

OpenAI Chat 先发送 assistant role chunk，Responses 先发送 `response.created` 与 `response.in_progress`，Anthropic 先发送 `message_start`；这些起始事件在账户调度期间即可到达客户端。Gemini 在首个事件还没到就提交响应头时先写一块空候选心跳；首个事件已到（多数请求）时首个帧就是首个事件，流里没有多余的心跳块（关闭数据型心跳或官方 SDK 直连时首个帧总是来自上游语义事件，之前只有心跳空行）。

首个事件之前扣住响应头（首事件前的错误按 HTTP 状态返回）合计不超过 50 秒，从调用生成服务算起：生成服务到时还没返回（降级判定严格模式在判定出结果前不返回）、或带排队上限的请求一直没有事件时，到时都照常提交响应头开始推流，之后的错误在流内返回。处理请求时 panic 不让进程退出：响应头提交前按协议返回官方结构的 500，提交后写完请求日志就中止连接（不写正常的流结尾），客户端读到意外断开、知道回复不完整（见 [logging.md](logging.md#处理请求时的-panic)）。

Responses 的 `web_search_call` 由实际 grounding query 触发。搜索发生时，SSE 先输出 index 0 的 search call，再输出 index 1 的 message；模型未调用搜索时仅输出 message，并按正文事件逐块发送。上游在正文后失败时，已收到的正文 delta 位于 `response.failed` 之前。

公开适配规则：

| 规范事件 | OpenAI Chat | Responses | Anthropic | Gemini |
| --- | --- | --- | --- | --- |
| text | message/content delta | output_text | text block | candidate text Part |
| reasoning | `reasoning_content` | reasoning summary | thinking block | thought Part |
| function | `tool_calls` | function_call item | tool_use block | functionCall Part |
| function result | tool message | function_call_output | tool_result | functionResponse Part |
| code execution | 可读 Markdown | code_interpreter item | text block | executableCode/result Part |
| grounding/citation | annotations | output annotations | text sources | groundingMetadata |
| media | data URL、`/media/` 链接或媒体端点 | output content | content block | inlineData Part；url 模式为链接文本 Part 加 fileData Part |
| usage | prompt/completion/total | input/output/total | input/output | prompt/candidates/thoughts/total |

Responses 媒体使用 image generation item；Anthropic 媒体使用 text block 中的 Markdown（data URL 或 `/media/` 链接）。Anthropic 来源在 text block 末尾使用 `Sources:` Markdown 列表。

#### NB3 图片搜索的来源

官方把展示来源列为图片搜索的使用条件：必须给出图片所在网页的链接（Gemini Developer API 图片搜索一节原文 “You must provide a link to the webpage containing the source image”）。这里说的是公开 API，AI Studio 网页是否另有规定没有证实，本服务按同样的要求把来源都交给客户端（`internal/api/image_sources.go`），展示由客户端负责。只对所选账户的目录行属于 NB3 范围的请求，两个通道都一样：

| 入口 | 图片来源 |
| --- | --- |
| Gemini 原生 | `groundingMetadata.groundingChunks` 的 `image:{sourceUri,imageUri?,title?,domain?}` 与 `imageSearchQueries`（`imageUri` 与搜索词只有 Build 通道有） |
| OpenAI Chat | `annotations` 的 `url_citation`，与网页来源相同 |
| Responses | 正文的 `annotations`，没有正文时补一条正文为空的 `message`；声明了 `image_search` 时搜索词另写成 `web_search_call` |
| Anthropic | 正文末尾的 `Sources:` 列表；同时搜了网页时在 `web_search_tool_result` 里。图片搜索词不算 `web_search_requests` |
| Interactions | 图片或文字内容的 `annotations`，见 [Gemini Interactions](#gemini-interactions)。网页来源这个入口照旧不输出 |

- 链接是图片所在的网页（`sourceUri`），不是图片自己的地址；没有网页地址的来源给不出链接，只在 Gemini 原生响应里看得到。
- 上游给了正文片段（`groundingSupports`）时，引用原先只列片段指到的来源。片段没有指到的图片来源现在也列出，起止位置为 0；同一个网页已经列出时不重复。
- 其他图片模型与文本模型用图片搜索时，响应与原先相同：没有 `imageSearchQueries` 与 `imageUri`，片段没有指到的图片来源只在 Gemini 原生响应里有。

OpenAI Chat 使用 Markdown data URL 承载生成图片；客户端把 assistant `message.content`（字符串，或数组里的 text 块）回传下一轮时，适配器将其中的图片恢复为 inline data Part，保留图片多轮上下文。图片 Base64 支持标准与 URL-safe 字母表、可选填充及 CR/LF 换行；图片前后的文本保持原顺序。Messages 的 assistant 文本（字符串或 text 块，本服务的图片就以这种 Markdown 写在 text 块里）与 Gemini 原生的 model 轮文本 part（new-api 等中转把 `inlineData` 转成 `![image](data:…)` 交给客户端，下一轮作为 model 文本回传）按同样规则拆回 inline data Part，思考签名留在拆出的第一个 Part 上（三个入口共用 `restoreAssistantInlineImages`）。原先这两个入口把整段 Base64 当作文本发给上游，多轮改图时输入 token 暴涨、模型也看不到原图。只拆上游能收的图片：Base64 解码得出、按文件头识别为 PNG、JPEG、WebP、HEIC、HEIF、BMP 或 TIFF 的（GIF 先转成 PNG，判断与 Omni 直接内联的图片相同，`aistudio.InteractionInlineImage`），拆出的 Part 按识别出的格式写标准 MIME（`aistudio.InteractionInlineImageMIME`：声明为 `image/svg+xml`、`image/jpg` 等而数据是 PNG、JPEG 的，Playground/Build 会把声明的类型原样发给上游）；解码不出、SVG 等声明为图片而数据不是这些格式的（SVG 只在 Messages 入口如此；Gemini 原生与 OpenAI Chat 入口把不超过 256 KiB 的拆成 ```` ```svg ```` 源码文字 Part，见上文“模型历史里的 SVG”），以及落在 ``` 或 `~~~` 围栏代码块（含写在列表项标记之后的，如 `- ```go`，按列表项的内容列判断闭合与结束）、成对反引号的行内代码里的（模型写给用户看的 Markdown 源码）留在原文本里照样发送，同一段文本里能拆的照拆。代码按 CommonMark 判断：行内代码只在同一段落里配对，空行、ATX 标题、分隔线与 setext 下划线结束段落，列表项与引用的开头另起一段；紧挨在奇数个反斜杠之后的反引号已被转义，不作为起点。段落边界宁多勿少：多算只会少认一段行内代码，少算会把正常显示的图片当成代码、几 MB 的 Base64 每轮按文本回传。这段历史每轮都会回传：拆成上游不收的图片（Omni 没有 Drive 授权账号时 400、Playground/Build 不收 SVG 或坏图）会让整段会话从此每轮失败，所以三个入口都不因此返回 400（Chat 入口原先对解码不出的 data URI 返回 400，同样改为按文本发送）。用户消息里的同样文本不拆。

**生成媒体链接（MEDIA_OUTPUT=url）**

`MEDIA_OUTPUT` 只作用于 Chat Completions、Messages 与 Gemini 原生接口（`generateContent`、`streamGenerateContent`，含 `/pro`、`/ultra` 前缀），并且只对视频（`video/*`）与音频（`audio/*`）生效；Responses、Interactions、Live、`/v1/images/generations`、`/v1/audio/speech` 与视频接口的输出不变。默认 `inline` 时输出与原先逐字节相同。图片（`gemini-3-pro-image` 等画图模型，以及任何模型输出的 `image/*` 媒体）不论设置如何都按官网原样以 Base64 内联返回：Chat Completions 与 Messages 为 `![media](data:<MIME>;base64,…)`，Gemini 原生接口为 `inlineData`（签名在 `inlineData` 上），与 `inline` 时逐字节相同，不保存到媒体目录。`url` 时带内容的视频与音频按内容 SHA-256 命名保存（PCM `audio/L16` 包装成 `audio/wav`；流式时连续、不带签名的 PCM 分片合并到下一个其他事件之前输出一次），正文改为 `<base>/media/<64 位十六进制>.<扩展名>`：`base` 为 `MEDIA_BASE_URL`，为空时取请求的 `X-Forwarded-Proto`（只认 http、https）与 `X-Forwarded-Host` 或 `Host`，主机含不能写进链接的字符时为空（链接为相对地址）。链接文字视频为 `video`、音频 `audio`（历史里旧版本留下的图片链接为 `image`，回传时照常恢复，见下文）。保存失败时该媒体按 inline 输出，客户端照常收到成功响应（原因写进请求日志的错误列，这一行请求日志与用量账本按失败记，见 [logging.md](logging.md)）。只有地址没有内容的媒体（上游返回的 URL）与原先一样输出。

OpenAI Chat（非流式 `message.content`，流式 `delta.content`，与 inline 一样在前面正文没有以换行结尾时先补一个换行）：

```json
{"choices":[{"message":{"role":"assistant","reasoning_content":"…","content":"视频已生成：\n[video](https://ai.example.com/media/3d29…a370d0.mp4)"}}]}
```

```text
data: {"choices":[{"index":0,"delta":{"content":"\n[video](https://ai.example.com/media/3d29…a370d0.mp4)"},"finish_reason":null}],…}
```

Anthropic Messages：每个媒体另起一个 text block（与 inline 相同），流式为该 block 的一个 `text_delta`：

```json
{"content":[{"type":"text","text":"视频已生成："},{"type":"text","text":"[video](https://ai.example.com/media/3d29…a370d0.mp4)"}]}
```

Gemini：每个媒体输出两个 Part，先是链接文本（前面的正文没有以换行结尾时先补一个换行，末尾总带一个换行），再是 `fileData`；流式时两者在同一块里，文本在前。媒体事件的签名放在 `fileData` 上（inline 时在 `inlineData` 上）。new-api 等把 Gemini 回复转成 OpenAI 格式的中转只保留文本、思考与图片 `inlineData`，文本链接能带给用户，`fileData` 被当作空文本；原生 SDK 从 `fileData.fileUri` 取地址：

```json
{"candidates":[{"content":{"role":"model","parts":[
  {"text":"视频已生成："},
  {"text":"\n[video](https://ai.example.com/media/3d29…a370d0.mp4)\n"},
  {"fileData":{"mimeType":"video/mp4","fileUri":"https://ai.example.com/media/3d29…a370d0.mp4"}}
]},"index":0}]}
```

`GET`/`HEAD /media/<文件名>` 不校验 API key：文件名必须为 64 位小写十六进制加 `png`、`jpg`、`webp`、`gif`、`heic`、`heif`、`bmp`、`tiff`、`mp4`、`webm`、`mov`、`mpg`、`avi`、`flv`、`wmv`、`3gp`、`mp3`、`wav`、`ogg`、`m4a`、`aac`、`flac`、`aiff`、`opus`、`pdf` 或 `bin`，只提供媒体目录第一层的普通文件；`Content-Type` 按扩展名（`bin` 为 `application/octet-stream`；不是图片、视频与音频的 `bin`、`pdf` 带 `Content-Disposition: attachment`），支持 Range 与 `If-None-Match`，`ETag` 为内容哈希，`Cache-Control: public, max-age=31536000, immutable`，`X-Content-Type-Options: nosniff`。名字不合法、文件不存在或已清理、不是 url 模式时返回 404，其他方法返回 405。

回传恢复（不区分是否为 url 模式）：Chat、Messages 与 Gemini 的 assistant 文本里指向本服务的 Markdown 图片（`![…](…/media/<哈希>.png|jpg|webp|gif|heic|heif|bmp|tiff)`，绝对或相对地址；扩展名与媒体目录按图片提供的扩展名一致）恢复为 inline data Part，前后文本保持原顺序，视频与音频链接保持文本；用户消息的 `image_url`、`fileData` 等外部地址指向已保存的媒体时恢复为 inline data Part（含视频）；模型消息的 `fileData` 只恢复图片，视频与音频在同一条消息里已有文本链接时去掉（签名单独保留），没有时改为文本链接；文件已清理时图片链接保持原样，`fileData` 改为文本链接。同一文件一次请求只恢复一处：从最新的消息往前选，同一条消息里 `fileData` 与外部地址先于文本链接，其余引用不恢复（文本链接保持文本，`fileData` 与外部地址按上面的规则去掉或改为文本链接）；一次请求恢复的内容合计不超过 64MB，超出时较早的引用不恢复（文本链接保持文本，`fileData` 改为文本链接，外部地址保持原样）。目标模型（按模型名后缀与目录别名解析后）是能输出视频的 Omni 时另有：assistant 文本里的 Markdown 视频链接（`[video](…/media/<哈希>.mp4|webm|mov|mpg|avi|flv|wmv|3gp)`，Omni 输出枚举解码出的 MPEG、AVI 等视频按这些扩展名保存）与 assistant 消息的视频 `fileData` 同样恢复为 inline data Part（编辑或延长上一轮的视频要让模型看到原视频；new-api 回传的历史只剩链接文本），用户文本里的本服务图片与视频链接（Markdown 链接，或裸地址：前面是开头、空白、非 ASCII 字符或括号引号等分隔符，后面不接查询串、片段与更长路径）在原位置拆成文本与 inline data Part；不能恢复的外部地址改为文本链接（Omni 不接受外部地址）。按规则该恢复却没能恢复的文件（不在媒体目录：已清理、读取失败或不是本服务的链接；超出 64MB）在该请求的管理日志记一行（见 [logging.md](logging.md)），不再静默；其他模型的恢复规则不变。

用户文本中的 `youtu.be/<ID>`、`youtube.com/watch?v=<ID>`、`/shorts/<ID>`、`/live/<ID>` 和 `/embed/<ID>` 会转换为 `video/*` 外部媒体 part，并从用户 text part 中移除；重复 URL 合并为一个附件。链接只由 ASCII URL 字符组成（字母、数字与 ``-._~:/?#[]@!$&()*+,;=%``），遇到空白、引号、尖括号、反引号与非 ASCII 字符（汉字、全角标点）结束：“看下https://youtu.be/<ID>讲了什么”只取到 ID 为止，后面的汉字留在正文里（原先按“非空白、非引号尖括号”匹配，汉字、全角括号、反引号会被吞进链接，视频 ID 无效，这段汉字又随链接一起删掉）。只有视频 ID 恰好 11 位（`[A-Za-z0-9_-]`）的链接才转换，`VIDEO_ID`、`${videoId}` 这类示例占位与太短的 ID 原样保留为文本。请求编码与 WAA binding（`bindingPrompt`）调用同一个函数，发送的正文与 binding 按同一份结果一起变化，binding 的组成规则不变。OpenAI `video_url`/`input_video`、Anthropic URL source 与 Gemini `fileData.fileUri` 使用相同的外部媒体编码。

OpenAI Responses 的 `previous_response_id` 与 Gemini Interactions 的 `previous_interaction_id` 共用最多 256 个响应节点并重建完整 contents（续接状态）。节点按保存顺序淘汰，淘汰时把上下文并入以它为续接起点的子节点，并记下其中带图片的回复原来的响应 ID（按图片输出项的 `id` 仍找得到）；存入前去掉 GIF 转 PNG 留下的原 GIF。客户端放回 `input` 的图片（见 [Responses 的出图写法](#responses-的出图写法)）类型、内容与思考签名都相同的，各节点共用一份，最后一个引用它的节点淘汰时放掉：每一轮都放回全部图片的客户端，占用的内存仍随轮数线性增长。节点的每次变化写进请求账本的 SQLite（`runtime/requests.db` 的 `response_states` 表：`seq` 保存顺序、`id` 响应 ID、`data` 为 gob 编码的节点，含 JSON 不序列化的 `FromSystem`、`FromToolResult`、`RestoredLink` 标记，内联数据按原字节保存），经账本的写入协程排队、与用量记录合并成事务，不阻塞请求；服务启动创建处理器时按保存顺序读回，`start.sh` 自动拉起或崩溃自愈后仍能续接。表里是明文的对话内容（含 4 MiB 以内的内联附件），与 `REQUEST_BODY_LOG` 无关、默认保存；`store: false` 的请求不保存节点，也不写库。单个节点超过 4 MiB（通常是带大图片、视频等内联附件，或被并入了很长的上文；编码前先按文本与内联数据的字节数粗估，粗估已超限的不编码）时不写入，它与它当时的后代一起从状态库删除，之后以它们为续接起点保存的节点也不写库（重启后都接不上），只留在内存，重启后从它们续接返回 not found；每条续接链只记一行日志。读回时先解码所有行，再按整条续接链判定：编码读不出、续接链上有节点不在库里的节点丢弃并从库里删除（续接起点在库里但排在子节点之后的不算），超过 256 个时照常淘汰；排队的续接状态超过 64 MiB 时丢弃这一次改动（状态库停在之前的一致状态）。放回的图片在库里每张单独一行（`id` 为 `pic_` 加摘要，写在引用它的节点之后），节点只记引用，不算进上面的 4 MiB：节点能不能落盘与客户端没有放回图片时相同。单张连同签名超过 4 MiB、合计超过 1 GiB、或排队已满而丢弃的不在库里，重启后从引用它的节点续接时没有这一张，其余照常；没有节点引用的图片行在淘汰时与读回时删除。引用了图片的节点与图片行用新的编码版本，回滚到旧版本时按读不出丢弃（其他节点新旧版本都读得懂）。总量最坏约 256 × 4 MiB ≈ 1 GiB，另加放回的图片最多约 1 GiB，SQLite 复用删除留下的空闲页，文件不会自动缩小（清空方法见 [logging.md](logging.md)）。只新建表、不改动已有的表：回滚到旧版本时旧版本不认识这张表，原样留着、不报错，再升级回来时读回。账本打开失败时续接状态只在内存里保存（与原先相同）。Drive 与 Veo 资源绑定持久化到磁盘。

`store` 省略或为 `true` 时建立响应节点（同时写进状态库）；`store=false` 返回当前响应并保持既有续接链，这次的对话不保存、也不写库。

模型、参数、账户与上游错误按下方状态表投影。客户端取消会关闭上游 reader并释放账户租约。

错误对象与状态语义：

| 情况 | HTTP | OpenAI | Anthropic | Gemini |
| --- | ---: | --- | --- | --- |
| 参数、Schema、tool choice 无效 | 400 | `invalid_request` | `invalid_request_error` | `INVALID_ARGUMENT` |
| 输入超过模型本身的 token 上限（带计数的谷歌原文） | 400 | `context_length_exceeded` | `invalid_request_error`（消息以 `prompt is too long:` 开头） | `INVALID_ARGUMENT` |
| 输入超过账号的输入上限（`… allowed 131072`；上游以 400 或 429 返回都算，不冷却账号）：文案与安全拦截相同 | 400 | `content_policy_violation` | `invalid_request_error` | `INVALID_ARGUMENT` |
| `/v1/images/generations`、`/v1/images/edits` 没有图片，原因是内容拦截，或模型只回了文字（`openAIImageMissingError`），见[没有图片与多张图片](#没有图片与多张图片) | 400 | `content_policy_violation` | — | — |
| 输入超过 Playground 的输入上限、而官网停用了 Build 通道的生成（`BuildGenerationUnavailableError`，`Reason` 为输入超限）：消息写明上限与原因，如 `The input token count exceeds the maximum number of tokens allowed (131072) on the AI Studio Playground channel, and longer inputs cannot be processed because AI Studio has disabled generation through the Build channel.` | 400 | `context_length_exceeded` | `invalid_request_error`（消息以 `prompt is too long:` 开头） | `INVALID_ARGUMENT` |
| 官网停用了 Build 通道的生成，而请求只能经 Build 处理（`BuildGenerationUnavailableError`：只能经 Build 调用的模型，消息为 `Model <模型> is only available through the AI Studio Build channel, …`；只启用 Build 或 Playground 接不了）；Build 的 `PROXY_GENERATION_DISABLED` 原样落到 API 层时同样按这一行，消息为 `The service is currently unavailable: AI Studio has disabled generation through the Build channel. Please try again later.` | 503 | `null` | `api_error` | `UNAVAILABLE` |
| 没有符合条件的账户 | 400 | `account_required` | `invalid_request_error` | `INVALID_ARGUMENT` |
| 不固定账户的生成选号没有候选、模型不在这个号池的模型列表里（`NoServingAccountError`，权益、方法或启用的上游通道接不了）：消息为 `models/<模型> is not available to the accounts in this pool: <原因>. Call ListModels to see the list of available models.`；只因试用档记录（订阅不含此模型，或它与权益不符；默认地址借用补充池时补充池里能接的号都只因试用档接不了）时原因为 `no account in this pool is on a Google AI plan that includes this model`（`PlanLimited`，不发给 Google，`MODEL_FALLBACKS` 照常改用；同一请求学到这句 403 之后入口里没有可派的号时同样按这一行，默认地址借用补充池时补充池里还有付费号能接就算还在列；仍在列时不按这一行，照旧按那次 403 结束，本请求有过额度失败（付费号刚被额度 429 冷却）时按额度不足的 429 结束；协议层解析后缀与 `long-`、`full-` 前缀用的别名目录在模型列表之外补上这类模型（`trackedService.AliasModels`），带前缀或后缀的写法同样解析到它、同样按这一行返回）；`PRO_POOL=true` 时普通路径请求的模型只有 Pro 或 Ultra 号池能服务的（`ModelInOtherPoolError`，下面“模型或方法不存在”一行同样如此），末尾加 `This model is available through the /pro or /ultra endpoints.`（只写能服务它的入口；按请求的方法与能力判断，`/pro`、`/ultra` 同样不支持时不加；带思考等级、`-nothinking`、`-online` 后缀或 `long-` 前缀的写法按去掉后缀的模型名判断，见 `api.RequestModelBases`；先按号池目录汇总核对，不存在的模型名不逐个账户查找） | 404 | `model_not_found` | `not_found_error` | `NOT_FOUND` |
| 不固定账户的生成选号没有候选、模型在列（`NoServingAccountError`，没有重试，或作废候选索引重试一次后仍没有候选）：消息为 `Model <模型> is listed, but no account in the pool can serve this request right now. Please try again later.`，附 `Retry-After` | 503 | `model_unavailable` | `api_error` | `UNAVAILABLE` |
| 支持请求的账户均不可调度（`/pro`、`/ultra` 请求的号池没有可用账户时消息为 `The service is currently unavailable: no account in the Pro pool is ready.`，Ultra 号池为 `… Ultra pool …`） | 503 | `account_unavailable` | `api_error` | `UNAVAILABLE` |
| 本地 API key 无效 | 401 | `invalid_api_key` | `authentication_error` | `UNAUTHENTICATED` |
| 模型或方法不存在 | 404 | `model_not_found` | `not_found_error` | `NOT_FOUND` |
| 路径不存在或 HTTP 方法不对（如 `GET /v1/chat/completions`）：消息为 `Invalid URL (<方法> <路径>)`，按路径所属协议的错误结构返回 | 404 | code 为 null（type `not_found`） | `not_found_error` | `NOT_FOUND` |
| `PRO_POOL=false` 时请求 `/pro` 或 `/trace/pro`（API key 校验之后）：消息为 `Invalid URL (<方法> /pro<路径>): the /pro endpoints are disabled on this server.` | 404 | code 为 null（type `not_found`） | `not_found_error` | `NOT_FOUND` |
| 本地文件不存在 | 404 | `file_not_found` | `not_found_error` | `NOT_FOUND` |
| 上游拒绝权限 | 403 | `upstream_error` | `permission_error` | `PERMISSION_DENIED` |
| 视频仍在生成 | 409 | `video_not_ready` | `api_error` | `INTERNAL` |
| 文件超过 512 MiB | 413 | `file_too_large` | `request_too_large` | `INTERNAL` |
| 上游配额或限流（输入超限的 429 除外，见上） | 429 | `upstream_error` | `rate_limit_error` | `RESOURCE_EXHAUSTED` |
| 候选账户均在冷却且 1 分钟内不恢复（生成请求按整个请求累计：换号重试与 `MODEL_FALLBACKS` 改用的目标模型共用一份，已等的冷却加上这次超过 1 分钟即返回；最早恢复晚于请求期限时不等；countTokens、文件上传、视频、转写等经 `AcquireFor` 的数据接口同样如此，只是忙碌、每分钟请求已满、等出口令牌或文件租约时照旧排队） | 429 | `rate_limit_exceeded` | `rate_limit_error` | `RESOURCE_EXHAUSTED` |
| 主用模型（`PRIMARY_MODELS`、`ULTRA_PRIMARY_MODELS`）排队超过对应的排队上限没有空闲的账号或 Worker（号池繁忙） | 429 | `rate_limit_exceeded` | `rate_limit_error` | `RESOURCE_EXHAUSTED` |
| Ultra 主用模型（`ULTRA_PRIMARY_MODELS`）额度不足（`PrimaryQuotaError`：额度 429 后达到每日类或限流类的换号上限、其余候选全部冷却、没有已启动的 Worker 或没有其他可换的账号），带 `Retry-After`，消息固定为 `Resource has been exhausted (e.g. check quota).`（末尾另有 ` Please try again in <N>s.`，见下文） | 429 | `rate_limit_exceeded` | `rate_limit_error` | `RESOURCE_EXHAUSTED` |
| 普通号池额度不足（`PrimaryQuotaError` 的 `Kind` 为 `QuotaFailSwitchLimit`：每日类额度失败超过 4 个账号、限流类超过 2 次、额度失败后没有已启动的 Worker、其余候选全部冷却、没有其他可换的账号，或达到每请求 8 个账号的硬上限）与上游出口限流（`QuotaFailEgress`：所在出口正在限流、限流类换号已达上限），带 `Retry-After`，消息固定为 `Resource has been exhausted (e.g. check quota).`（末尾另有 ` Please try again in <N>s.`，见下文） | 429 | `rate_limit_exceeded` | `rate_limit_error` | `RESOURCE_EXHAUSTED` |
| 额度用完改用其他模型（`MODEL_FALLBACKS`）后所有目标也都额度用完或不可用：按源模型原来的错误映射（上面几行之一，`X-AIStudio2API-Reason` 同源模型的错误；源模型只因试用档没有候选时为上面不在列的 404，不带 `Retry-After`），`Retry-After` 取源模型与各目标的建议重试中最早的时刻（目标只是号池繁忙等暂时不可用时为它建议的重试时间；目标以模型过载结束时只算它在刹车中给出的恢复时刻，正常状态换号用尽仍过载与只收紧时的建议不参与，与关闭模型过载快速失败时相同） | 429 | 同源模型的错误 | 同源模型的错误 | 同源模型的错误 |
| 出口限速排队超限（`CapacityBusyError` 的 `Reason` 为 `出口限速`：所在出口每分钟请求已满，主用模型按 `PRIMARY_QUEUE_WAIT`、其他模型整个请求累计 30 秒），带 `Retry-After` | 429 | `rate_limit_exceeded` | `rate_limit_error` | `RESOURCE_EXHAUSTED` |
| 出口限流期间要冷启动的 Worker 被冷启动闸门暂停（`CapacityBusyError` 的 `Reason` 为 `出口限流中，冷启动按配额进行`：转写、Live、Veo 选中没有 Worker 的账号，或指定账户的生成请求），带 `Retry-After`（5 秒） | 429 | `rate_limit_exceeded` | `rate_limit_error` | `RESOURCE_EXHAUSTED` |
| 租约账号在请求发出前进入冷却、又不能再换号（`AccountCoolingDownError`，`errors.Is(err, ErrAccountCoolingDown)` 成立；请求没有发到上游），带类型时附 `Retry-After`（拦下它的冷却的恢复时间），消息固定为 `Resource has been exhausted (e.g. check quota).`；原先落到兜底的 502/500 | 429 | `rate_limit_exceeded` | `rate_limit_error` | `RESOURCE_EXHAUSTED` |
| 上游过载（协议错误码 14）：正常换号用尽仍过载、模型过载快速失败、模型过载刹车中（没有发往上游，见 README“模型过载快速失败与刹车”）；开启时（默认）附 `Retry-After`（刹车中为暂停的恢复时刻，试探进行中约 5 秒；快速失败与换号用尽仍过载在重试也会被刹车拒绝时（请求号池能用到的分区都在刹车中）同样按刹车的恢复时刻，快速失败只收紧时 15 秒，其余 5 秒（排查路由 `/trace/` 与指定账号的请求重试不受刹车拦截，同样 5 秒）；上游给了重试间隔时不早于它、最多按 60 秒）与消息末尾的重试提示，`OVERLOAD_RETRY`、`OVERLOAD_PAUSE` 都为 0 时没有 | 503 | `null`（type `server_error`） | `overloaded_error` | `UNAVAILABLE` |
| 多服务器的节点还没有被主控认领，或永久保持惰性（API key 校验之后、`/health` 照常；带 `X-Cluster-Retryable`，见表后讲这个头的一段） | 503 | code 为 null（type `server_error`） | `api_error` | `UNAVAILABLE` |
| 当前客户端请求被管理端取消 | 503 | `request_canceled` | `api_error` | `UNAVAILABLE` |
| 生成服务未运行（`STOPPED`、`LAUNCHING` 或停止步骤中），以及停止或重启时被结束的进行中请求 | 503 | `service_stopped` | `api_error` | `UNAVAILABLE` |
| 请求期限到期（本服务的首事件前期限、首事件后空闲期限或总时长上限，见 [长生成与中转重试](development.md#长生成与中转重试)；上游的协议错误码 4 同样映射到这里） | 504 | `upstream_error` | `api_error` | `DEADLINE_EXCEEDED` |
| `long-`、`full-` 请求抗截断救不回、而抗截断参数要求返回错误（`AntiTruncationFailedError`，对客户端要求非流式的 `long-` 请求与全部 `full-` 请求，由 `ANTI_TRUNCATION_NONSTREAM_FAILURE=error` 打开，见[自动续写与抗截断](#自动续写与抗截断long--前缀)；`full-` 流式请求在响应头已提交后为流内错误）：已写内容丢掉，消息为 `The response was interrupted upstream and could not be completed. Please retry.`（上游异常结束类原因为 `The response ended early upstream (<原因>) and could not be completed. Please retry.`），不按里面最后一轮的错误（上游 5xx、504、429、本服务期限）映射，不带 `Retry-After` 与原因头 | 502 | code 为 null（type `server_error`） | `api_error` | `INTERNAL` |
| 传输、Content-Type、解码或缺失终态 | 502 | `upstream_error` | `api_error` | `INTERNAL` |

429 响应另带 `X-AIStudio2API-Reason` 区分本地与上游原因（文案与状态码不变）：`local_queue`（号池繁忙，本地排队超限）、`local_cooling`（候选全部冷却或租约账号在发出前进入冷却）、`upstream_quota`（上游额度或限流 429，含换号上限；含额度试探暂停中按上游每日额度证据在本地拒绝、未为该请求冷启动）、`egress_limited`（出口限速排队超限，出口限流时换号已达上限，或出口限流期间要冷启动的 Worker 被闸门暂停）。模型过载的 503 同样带这个头：`model_overloaded`（请求到过上游、因上游过载结束，含过载快速失败与换号用尽仍过载）与 `model_overload_pause`（模型过载刹车中，请求被本地拒绝、没有发往上游）；上游原样的 503（`OVERLOAD_RETRY`、`OVERLOAD_PAUSE` 都为 0 时的过载、其他 5xx）与其他 503 不带。判断顺序上过载的包装最先认：它能展开到上游的 RPC 错误，放在后面会被当成 `upstream_quota`。

多服务器的惰性节点（还没有被主控认领，或永久保持惰性）对公开 API 一律回 503（官方措辞 `The service is currently unavailable.`），另带 `X-Cluster-Retryable`：`unclaimed` 为等主控认领，`inert` 为永久惰性（节点身份缺失或无效、模式不是 `node`、epoch 表读不出来）；不带 `X-AIStudio2API-Reason` 与 `Retry-After`。集群模式关闭与主控时没有这个头，见上文“多服务器：管理接口与节点内部接口”。

带 `Retry-After` 的 429（`AllCoolingError`、`CapacityBusyError`、`PrimaryQuotaError`、`AccountCoolingDownError`）在 HTTP 边界写入整秒数：建议间隔向上取整、至少 1 秒，再随机往后加 0 到 min(建议间隔 ÷ 5 秒, 3) 秒（建议间隔不到 5 秒或已过时不加），只往后加、不早于真实恢复时间，免得冷却一到期所有客户端同时重试；管理日志与请求进度里的恢复时间不含这部分。带 `Retry-After` 的 429、503（另有 `NoServingAccountError`、模型过载的 `ModelOverloadedError` 等给出恢复时间的 503）在消息末尾另起一句 `Please try again in <N>s.`（原消息不以句号结尾时先补句号），N 与同一响应的 `Retry-After` 是同一次计算的值；写出响应头之后的流内错误事件（OpenAI 与 Responses 的 error、Anthropic 的 error 事件、Gemini 与 Interactions 的 error、Live 的 error 消息）没有响应头，同样带这句（按上游 Mag1cFall/AIStudio2API cd3d4ab 移植）。这句不含 new-api 的自动禁用关键词；没有恢复时间的错误（上游限流原文等）不带。

上游 RPC 的 HTTP 404 表示传输或上游失败，默认映射为 502；公开 404 对应本地模型目录或本地资源查找失败。客户端自身断开时，访问日志记录 499 并结束响应写入。

错误对象 raw body：

**OpenAI Chat / Responses**

```json
{
  "error": {
    "message": "upstream response ended before finish frame",
    "type": "api_error",
    "code": "upstream_error"
  }
}
```

**Anthropic**

```json
{
  "type": "error",
  "error": {
    "type": "api_error",
    "message": "upstream response ended before finish frame"
  }
}
```

**Gemini**

```json
{
  "error": {
    "code": 502,
    "message": "upstream response ended before finish frame",
    "status": "INTERNAL"
  }
}
```

已开始流式响应后的终止原文：

```text
# OpenAI Chat
data: {"error":{"message":"...","type":"api_error","code":"upstream_error"}}

# OpenAI Responses
event: response.failed
data: {"response":{"id":"resp_...","object":"response","status":"failed","error":{"code":"upstream_error","message":"..."}}}

# Anthropic（5xx 的类型为 overloaded_error，见下）
event: error
data: {"type":"error","error":{"type":"overloaded_error","message":"..."}}

# Gemini
data: {"error":{"code":502,"message":"...","status":"INTERNAL"}}

# Gemini Interactions
event: error
data: {"event_type":"error","error":{"code":"INTERNAL","message":"..."}}
```

Anthropic 流内 `error` 事件的 `error.type`：5xx（上表 HTTP 状态为 500、502、503、504、529 的各行）一律为 `overloaded_error`，Claude Code 把流内的 `overloaded_error` 当作可重试、自动重发这一轮（`api_error` 让这一轮直接失败）；4xx 与上表相同。消息与上表同一条官方措辞（含 `Please try again in <N>s.`）；提交响应头之前与非流式的错误体仍按上表（与上游 Mag1cFall/AIStudio2API 529043e 相同）。自动重发会再占一次请求额度。

MakerSuite 错误解析：

| 来源 | 路径 | 公开结果 |
| --- | --- | --- |
| HTTP status | response status | 保留原状态码 |
| protocol code | `$[1][0]` | 映射到协议 error code/type/status |
| protocol message | `$[1][1]` | 写入公开错误的 `message` |
| 原始形状 | `[null,[code,message,...]]` | 解析后进入规范错误事件 |

请求生命周期：

| 阶段 | HTTP / SSE 行为 | 资源状态 |
| --- | --- | --- |
| response headers 前失败 | 返回对应 HTTP status 与协议 JSON error | 释放账户槽位 |
| SSE 已开始后失败 | 发送 OpenAI error、`response.failed`、Anthropic `error` 或 Gemini error frame | 关闭上游 reader并释放账户槽位 |
| 完成帧 | 输出 finish reason、usage 与协议终止事件 | 合并 Set-Cookie并释放账户槽位 |
| 客户端取消 | 结束上游读取 | 取消请求上下文并释放账户槽位 |

欢迎二次开发，如果对你有帮助，考虑给仓库点一个Star~
