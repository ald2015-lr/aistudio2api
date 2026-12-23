# 多服务器批 1a 实施计划：拆成 5 个子批次（C1～C5）

> **状态（2026-12-07）**：这是多服务器批 1a（C1～C5）的实施计划，随实施推进更新；设计见 [cluster.md](cluster.md)。文中的接口、类型与文件名是计划草案，以最终代码为准。

> **进度（2026-12-08）**：**C1 归属内核已完成**（当时是休眠代码：没有配置项、没有接网络、没有管理接口；集群模式关闭时 `proxyPool.cluster` 与入口守卫都为 nil，程序行为与加入多服务器之前逐字节一致，见 [development.md](development.md) 的“多服务器归属内核”；C2 的进度见下一条）。C1 与本计划 §5 的差异（以代码为准）：
>
> - **登记表**：按账户导出与导入的是 9 张登记表加出口状态，比 §5.1 多了需要登录记录（auth_required）；403 冷却档位随 403 登记的 `models[].levels` 一起走。导出改在独占登记的回调里（账户已独占、Worker 已关、Cookie 已写盘），不在登记之前：排空期间才结束的请求写下的 403、档位、组织停用与需要登录记录不会丢。模型目录缓存条目里的 `ar`/`am` 导出时清零，导入需要登录记录时把 horizon 推到迁入时刻，节点下次启动不会把旧标记迁入为停放。
> - **N1 守卫的范围**：除了 §1.2 列的四处，还补了绑定（端口为 0 时不取段内地址，原先会 panic）、首次迁移、跟随过渡 Worker、重新平均分配与坏 IP 自动换对迁出中端口的处理；端口不归本机时按新的暂停原因 `not_owned` 暂停使用。
> - **迁入不走目录扫描的通用导入**：通用导入会按“重新导入”清掉 403 与组织停用、排队验证并联网同步目录。迁入改为直接载入，载入后按启动对账的规则施加保持、停放、受限标记、403 档位、目录、Drive 与今日发送数（迁入等于一次原地重启）。顺序改为：解包校验（坏包不留副作用）→ 端口加进 owned（一个账户都没迁入成功时撤回本次新加的）→ 写登记表（必须项落盘）→ epoch 表记 active → 改名到位 → 载入。迁入目录名为 `auth/.incoming/<id>.<epoch>`（不是 `<id>`），崩溃后按 epoch 表判断提交没有。改名用新增的 `AccountStore.MoveIn`，与同名账户并发新建同一套规则（持有账户文件锁、不覆盖已有目录、残留报出）。
> - **入口守卫**：接口为 `AdmitStartup`、`AdmitScan`、`AuthRoot`、`CompleteAttach`，判定 `entryDecision` 有四种（`entryAllow` 照常载入、`entryStage` 暂存、`entrySkip` 本轮跳过、`entryAttach` 按迁入补完；§5.3 草案里的 `gateDecision` 与模型过载刹车（`probe_gate.go`）的类型同名，改用此名）；`buildRuntimeGeneration` 多一个 `gate` 参数，C1 恒传 nil。C2 起工厂按每次装配的账户目录选 gate：惰性实例（`runtime/cluster/empty-auth`）传 nil（`prepareAuthRoot` 要求账户目录与守卫管辖的一致，cluster_entry_guard.go:178-180），真实实例传节点内核，主控传主控守卫。节点侧的判定（按本机 epoch 表）由 `clusterKernel` 实现，主控侧留给 C2。
> - **`removeAccountWith`**：移出方式为 `accountRemoval`（停止起因、目录处理、释放原因、成功日志）；`removeAccount` 保留为“删除”方式的薄封装，单个删除与批量删除的调用点不变。迁出成功后另外删掉随包走了的缓存类登记（会话记录、模型目录、坏号、Drive、新账户处理记录）。
> - **认证文件状态记录**（auth-files.json，N12）：迁入改名之前删掉其中同 ID 的条目（运行中这份文件本来不存在，只是防御）。惰性实例装配时会读掉并删除这份记录（K9），C2 必须在 `runCommand` 调用 `newRuntimeManager` 之前（惰性实例就是它装配的初始实例）暂存，在 `switchGeneration` 装配真实实例之前放回；惰性实例要在真实实例装配之后才关闭（先关会因实例编号仍是最新而把放回的记录改写成空记录，见 auth_file_stamps.go 的 `authFileStampsOwner`；C2 在惰性实例装配之后把编号加一（D7），惰性实例关闭时改为删掉已有的记录，先关会删掉放回的记录，所以同样要后关）。
> - **测试**：同一进程里不起两个实例，迁出迁入测试直接装配两台机器的管理端，切换时换一份停用原因（导出 → 包 → 清空 → 导入的往返）；崩溃按磁盘状态构造，测试钩子 `clusterTestHook` 为 `func(step string) error`（注入某一步失败）。
> - **集群关闭金样**（C2 起变基时以此为准）：金样除了集群会碰到的表面，还记录了 GET/PUT `/api/config` 的 `RuntimeConfig` 正文、保存设置后 `.env` 的全部字节，以及停止服务的响应与第一条事件里的 `AdminStatus`；§2.2 第 3 条原先说额度修复不会让它失效，不对，已改正。基准改到这些（例如 P2 加配置键、P3 给状态加字段）时，变基后在新基准、不含任何集群代码的干净副本里只放金样测试、用 `-update` 重新生成，再放回集群代码验证逐字节一致，不得在带集群代码的树上直接 `-update`（§4.2 第 2 条）。C1 变基到 67b4f3c 时就是这样做的：金样只多了 6d7c082 的 `overload_retry`、`overload_pause` 两个字段与 `.env` 里 `OVERLOAD_RETRY`、`OVERLOAD_PAUSE` 两行，带 C1 代码逐字节通过。
> - **复查第 1 轮的修正**（C2 接入时以此为准）：跨设备移动在删除原目录之前先把它改成账户目录里点开头的隐藏名（`.moved-*`），强杀不会留下缺文件、照常载入的账户目录；同一 epoch 的迁出重放先清掉上次中断留下的 `detached/<id>.<epoch>/dir`。号池里没有、本机 epoch 表却仍是 active 且目录还在的账户（迁入后载入失败、启动时载入失败）按号池外迁出，不报 missing；missing 只在本机磁盘上也没有时报，同时删掉本机的 active 记录。迁入从写第一份登记表之前到改名到位一直持有账户文件锁；必须落盘的登记写不进去时按 `disk_full`/`internal` 拒绝；改名已经完成、只是之后同步目录失败的按完成处理（`cluster.MovedError`）。迁出、迁入、认领的错误文案不带服务器上的绝对路径；账户包里的路径每段不超过 255 字节、整条不超过 1024 字节、不超过 32 级。迁入的 403 档位以包为准，迁出后源端内存里的档位一并清掉。
> - **复查第 2 轮的修正**（C2 接入时以此为准）：迁入按批（每批至多 64 个，`attachBatch`）：各登记表只改内存，提交之前整批写一次，再同步迁入目录、账户目录与 IP 池记录所在的目录（账户目录可以在单独的卷上，`runtime/cluster` 卷上的 fsync 约束不了它），epoch 表整批一次记 active；迁出的清理不逐个写盘，整批结束后各表写一次（原先逐个账户整表重写，账户上千时以分钟计、全程持有内核的锁）。认领对账改为 `reconcileAssignment(kernel, pool, assigned, now, log)`：传进程级 IP 池，丢弃的没提交迁入（提交之前固定表已写）与认领时移走的账户的固定条目在里面释放（K17 不再由调用方另调），结果多一个 `Discarded`；`handleClaim` 在这之后才 `setClusterPorts`。补记迁出只校验、不解开写盘（`cluster.VerifyBundle`），读包出错报 `internal`、写 epoch 表失败报 `epochs`，不再一律报 `bundle`。迁入的账户的模型目录同步按启动的规则排进后台（`catalogSyncer.queueAccounts`），不立即联网同步：需要重新登录的不排、记录与保持原样，组织停用的只排长间隔复查。迁入后载入失败的账户，在源端队列里的排队状态写进 `.onboarding.json`，今日发送数导入时就并回账户池，号池外迁出与重启都不丢。迁移日志追加失败且截不回时停用，要重新打开（打开时截掉结尾的半行）。
> - **待用户确认**：账户包必然带登录 Cookie（storage-state.json）、账户自带代理（account.json，含代理账号密码）与 AI Studio API Key（studio-key.json，有才带）；manifest、registries.json、日志与错误文案里没有这些原文，包内文件要做到不出现原文只能另加加密层。

> **进度（2026-12-11）**：**C2 已完成**（提交 1 `CLUSTER_MODE` 配置键、2 身份与协议类型、3 模式接线、4a 主控启动、4b 单机与主控之间的热切换与设置接口、5 节点惰性启动、6 认领，8 为文档；规格的提交 7 推迟到 C4）。集群模式关闭时与 `6893ec9` 逐字节相同（§4.2 的四层，另有子进程测试 `TestOffModeChildProcess`）。设计、锁序与已知限制见 [development.md](development.md) 的“多服务器模式与认领闸门（C2）”，接口见 [protocol.md](protocol.md) 的“多服务器：管理接口与节点内部接口”，日志见 [logging.md](logging.md) 的“多服务器”。C3～C5 未开始。C2 的规格（仓库外）在本计划 §6 之上做的决定（D1～D24，需要用户的 Q1～Q6 都按推荐）与实现时的偏离（以代码为准）：
>
> - **提交 7 推迟到 C4**（D6、Q1）：节点内部接口的迁出、取包、迁入连同它们的协议类型（`DetachRequest` 等）与“迁移期间启动回 409 `cluster_migrating`”，与主控的迁移调用方（§8.3）一起在 C4 写；C1 内核的迁出、迁入仍只在进程内测试。附录 A 的状态因此为：C2 有 `status`（GET 与 POST 都接受，POST 的正文可选）与 `claim`；`accounts/detach`、`accounts/bundle`、`accounts/attach`、`accounts/staged/commit`、`accounts/staged/discard`、`accounts/auth-update`、`owner` 都在 C4（C2 的节点回 404；D6 原定迁出、取包、迁入在 C2 的提交 7，只有暂存、认证更新与 `owner` 到 C4 才注册）。
> - **配置与保存**（D1、D15、D20）：`CLUSTER_MODE` 默认空（按 off）；`save` 在值为空、又不是沿用文件原行时不写这一行（不另列 unset：§6.2 的 admin.go 一行与 cluster.md §2.4 原写的 keep + unset 会让已有的 `TestFixedHotToggle` 失败）；管理页没有控件、不改前端（Q3），取值无效时提示的原因写明要在 `.env` 里改；`PUT /api/cluster/settings` 只改 `.env` 的这一行（`config.SaveClusterSettings`，不并入进程环境变量、不补默认值），与管理页保存都经 `envSaveMu` 逐次写。
> - **模式判定**（D10、D11、D21）：主控与节点只支持 Linux；主控的文件读不出来时拒绝启动，节点不退出、永久惰性；无效值只在 `state.json` 读得出来且没有关闭过时按主控（偏离 cluster.md §2.2 原规则，Q6）。`node.json` 读不出来（不只是不存在）按身份无效。
> - **启动只装配一遍**（D3，Q5）：主控与单机一样记下 `manager.boot`（§6.1 第 3、5 条与交接文档原第 4 节第 6 条写的是“只在集群模式关闭时记下、主控启动照旧装配两遍”），单机与主控之间每次热切换都清掉；节点不记。
> - **主控**（D2、D4、D16、D17、D18）：IP 池保持 `pool.cluster == nil`（`ports.json` 只照抄本机的端口段，C4 在第一个节点分到端口时 `setClusterPorts`）；没有主控侧的内核、epoch 表与迁移日志，写到一半的归属表由启动时的那次提交重新写好；删除登记只挂在“删除”方式，账户移出账户池就算（之后的清理失败也算），目录扫描发现目录没了不删记录；归属表的写入合并在一个登记协程里（1 秒合并、每分钟兜底、停止时最后一次）；`Group`、`Direct` 留零。`state.json` 只有主控 ID、时刻、`disabled_at` 与 `nodes`，在归属表打开之后才写。§6.2 的 `cluster_controller.go` 以外，热切换与设置接口在 `cluster_switch.go`，节点在 `cluster_node.go`，认领在 `cluster_claim.go`。
> - **热切换**（D23）：模式与主控放在一个不可变的快照里整体替换，热切换在 `clusterSwitchMu` 内进行，换上实例时按当时的模式重新接守卫（`refreshGateLocked`）。实现时另外让管理页保存设置的主控检查与写 `.env` 也在 `clusterSwitchMu` 内（锁序 `clusterSwitchMu → envSaveMu → mu`；规格原写 `envSaveMu` 单独持有），开启主控同时检查当前实例与这次保存的配置的账户目录（规格只查当前实例）。
> - **错误格式**（D12）：节点内部接口与多服务器管理接口的错误为 `{"error":{"code","message"}}`（snake_case 代码、中文文案、不带服务器上的绝对路径，令牌从不回显），只有公开 API 用官方英文措辞（惰性节点的 503 为 `The service is currently unavailable.`）。
> - **节点**（D5、D7、D8、D9、D13、D14、D19、D22、D24）：节点上添加、导入、删除账户都回 409（§6.1 只写了添加与导入；`aistudio2api setup` 子命令不拦）；认证文件状态记录在惰性期间改名为 `auth-files.json.cluster-hold`，启动时有 `auth-files.json` 就替换暂存（它一定更新）；惰性实例 `setClusterPorts([]int{})`，固定分配的暂停全量扫描推迟到分到端口之后（否则每次启动每个端口一行暂停、认领时一行恢复）；公开 API 的 503 带 `X-Cluster-Retryable: unclaimed` 或 `inert`；认领之后 `applyLiveConfig` 补上装配期间保存的热更新；认领期间按停止不撤销认领、只是不按 `AUTO_START` 启动，装配只由进程退出取消（规格在 `switchGeneration` 里读停止计数，实现改为认领一开始、对账之前读：对账期间按的停止也算）；并发的认领回 409 `node_busy`；运行中的重新认领只报告不再分配的账户（`unowned`），不停止、不移动（Q2）。节点“持有”的账户为 epoch 表里 active、账户目录也在的（规格只看 epoch 表），分配摘要按它算；已认领时扫描不了账户目录的认领回 500、什么都不改。
> - **与 §6.3 草案不同的实现细节**：运行状态的类型叫 `clusterControllerRuntime`、`clusterNodeRuntime`（`clusterController`、`clusterNode` 是模式常量）；`switchGeneration(stops, claimed)` 不带 ctx（装配跟 `manager.lifecycle`），“已认领”那一行在换上真实实例的那一刻写；`resolveClusterMode` 只判定，`prepareClusterStartup` 打开主控的文件或准备节点；`internal/api` 的 `ClusterNodeService` 只有 `ClusterStatus`、`ClusterClaim`；`proxy_pool_store.go` 在节点账户池为空时不按账户池修剪 IP 池记录；节点目录建不出来、惰性账户目录里的账户目录移不走各多一行 WARN（没有编号）。没改的 C1 行为：有段外条目时 `fixedReconcileLocked` 总标记改动，节点每次惰性启动重写一次固定表（`saved_at` 变，条目不变）。
> - **留给 C3、C4、C5 的**：见交接文档第 4 节第 6 条。

> **进度（2026-12-24）**：**C3 已完成**（提交 1 容量与优先级的四个键、2 共用的格式与容量公式、3 节点侧、4 SSH 通道与分发器、5 装机用的库、6 节点管理与服务器页的接口、7 设置同步、8 查看节点、9 服务器页签、10 两进程的装机测试与文档；4、5、6 各拆成两三次提交）。集群模式关闭时与合并进来的 main 逐字节相同。设计、锁序与已知限制见 [development.md](development.md) 的“多服务器 SSH 通道、装机与节点查看（C3）”，接口见 [protocol.md](protocol.md) 的“多服务器：管理接口与节点内部接口”，日志见 [logging.md](logging.md) 的“多服务器”，真机验收按仓库外的验收指南做。C4、C5 未开始。C3 的规格（仓库外，D1～D63；需要用户定的 Q1、Q8、Q14 都按推荐：老服务器当主控、允许显示一次节点的管理令牌、全量做）与本计划 §7、§11 不同的地方（以代码为准）：
>
> - **不认领**（D1）：C3 的节点装好后保持惰性、等待认领，主控只查询状态。认领一个 0 账户、`AUTO_START=true` 的节点，生成服务会因没有账户反复启动失败；认领的客户端、`node_busy` 重试与按摘要重发认领都到 C4。
> - **包的划分**（D2）：SSH 与装机的代码在新的子包 `internal/cluster/fleet`，`internal/cluster` 仍只用标准库；§7.2 把它们都放在 `internal/cluster`。
> - **容量与优先级各走一条路**（D9、D10，X10）：各号池上限写进节点的 `.env`（装机时生成，之后经设置同步），浏览器 nice 经 `node-settings` 下发、节点只记在内存里并在状态里回显。附录 A 原写 `node-settings` 同时带 `browser_nice` 与 `capacity`，设计 §9.1 原写 renice 随认领下发。
> - **renice 的对象**（D11）：节点程序的全部 Camoufox 子孙进程、逐个线程，只调高；§7.2 写的“父进程是自己的进程”会漏掉 `camoufox-bin` 起的内容进程。
> - **上报的确认**（D14）：新停用的端口与自动换的搬动带序号，主控下一次状态查询用 `ack_seq` 确认；协议仍为 1.0，字段只加不改（D12）。状态里的账户数是号池成员数，不是权益档位（D13）。
> - **状态与重启**（D16、D61）：加了连接中、主机密钥变了、主控密钥被拒绝、重启中等派生状态与阈值（3 次、90 秒、连续 2 次成功恢复）；重启按启动时刻前移判断，期间不报失联。
> - **装机步骤**（D18，X2、X13、X14）：16 步；`read-admin-token` 排在 `start` 之后（这个文件由节点进程启动时生成，§11.3 排在前面）；`start` 至多等 35 分钟；重试时要 root 的几步从登录重来，其余从失败的那一步续跑。
> - **程序包**（D23、D24、X15、X42）：glibc 不够时预检失败、让用户手动编一份静态的 `aistudio2api-node`，主控不自己编译；带宽从 `install-bundle` 的上传量出来，没有单独的测速。
> - **明文提示按 `Origin` 判断**（D21，X8）：宝塔的 nginx 在前面时每个请求都来自 127.0.0.1，按来源地址判断不出来。
> - **直连管理地址**（D22、D60，X40）：用 `<节点 ID>.localhost` 与节点自己的 Cookie 名；节点的启动日志不再写带令牌的登录地址。
> - **查看节点**（D29～D32，X6、X19～X21）：请求头与响应头都改为白名单，节点的回答只当数据；`PUT /api/config` 一律拒绝，容量在服务器页改（`PUT /api/cluster/nodes/{id}/capacity`，一个数，D33；这是 §9.4 C5 的接口提前）；查看节点时不显示 API 试用；白名单加上计划写成之后新增的接口。
> - **设置在服务器页改**（D31）：四个键、主控公钥与关闭主控模式在服务器页，`SettingsPanel.vue` 不动。
> - **earlyoom 与 sshd**（D37、D38，X30、X31）：预检查 `universe` 仓库、`apt-get update` 之后再核对候选版本；关闭 root 密码登录写 `00-aistudio2api.conf`（sshd 只认第一次出现的取值，§11.2 的 `60-` 会被云镜像的 `50-cloud-init.conf` 盖过），用 `sshd -T` 核对，没有生效就撤回。
> - **复查时加的安全规则**（D49～D63）：root 不写安装目录里面的东西；安装目录用白名单、上级目录都要属于 root；已有的 `aistudio` 用户不能有附加组与 sudo；sudo 的密码不会进 bash；主控密钥带 `from=` 与 `permitlisten`，一台节点只留一个主控的密钥；预期指纹为常规做法，主机密钥变了时只能用控制台里的新指纹重新确认；不能把主控自己添加为节点；节点给的数据都有上限、先校验再用。
> - **删除**（D26，X17、X33）：节点上有账户，或安装目录里可能有数据而还查不到账户数时都拒绝（查不到不当作 0）；`wipe` 另删 `run/` 与 `.admin-token`。
> - **留给 C4、C5 的**：见交接文档第 4 节第 6 条。

- 读码基线：origin/main b19c2bc（只读副本 /home/user/aistudio2api）。本任务没有改动任何已跟踪文件；为验证 SSH 前提写过一个未跟踪探针 `internal/mediastore/zz_probe_plan-cluster_ssh_test.go`，已删除，`git status` 干净。
- 依据：最终设计 final_design.md、复核 verify.md、额度方案（P1/P2/P3）。
- 把握分大、中、小；依据标【读码】【探针】【推理】。
- 配套产物：仓库文档草稿 `docs/cluster.md`（拟放 docs/cluster.md）。

---

## 0. 结论

1. **批 1a 拆成 5 个子批次，依次实现，每个都能单独通过全部门禁并推送**：
   - **C1 归属内核**：端口 owned 集合、账户包、迁出与迁入、认领对账的内核，入口守卫的钩子。不加配置项、不接网络。**和额度修复没有共用文件，现在就能在另一个工作树并行开发。**
   - **C2 模式与认领闸门**：`CLUSTER_MODE`、节点身份文件、节点惰性启动、认领后换上真实实例、节点内部接口、start.sh 认得惰性节点。用两个进程、回环 HTTP 模拟主控和节点。
   - **C3 SSH 与装机**：受限密钥、主机指纹两步确认、分发器、Ubuntu 22.04 装机、状态与主机指标、容量下发、设置同步、节点查看（白名单代理），以及服务器页签第一版。这一批结束时，节点账户数为 0。
   - **C4 转发与分配（集群可用）**：请求转发、主控快速失败、重试规则、亲和兜底询问、模型并集、按端口组的计划内迁移与分配、直连账号排除、主控本机份额。
   - **C5 运维闭环**：单台手动更新与回滚、失联节点手动强制迁移、脱离集群与删除节点、容量覆盖，以及文档收尾和真机验收。
2. **工作量 19～24 人日**，比设计估的 15～19 人日多。原因是读码新发现了几处必须补的地方，见 §1.2。
3. **off 模式逐字节一致的做法**（§4）：
   - 所有集群分支都由“nil 指针或原子模式值为 off”守门；
   - 新增的 `.env` 键用现有的“没写过就不写这一行”机制（`SaveKeepingUnset` 的 unset），保存设置后 `.env` 不多一行；
   - 现有三份金样原样通过，另加一份集群金样（在 C1 之前的代码上生成），覆盖集群新增的全部接口表面；
   - 用脚本检查禁区路径没有被改动。
4. **额度修复冲突**（§2）：
   - 集群全程不改 runtime.go、primary_models.go、quota_probe.go、SettingsPanel.vue，也不改 `RuntimeConfig` 与 `AdminStatus` 两个 DTO。
   - C2 起要动 config.go、app/admin.go 的 `UpdateRuntimeConfig`、README、.env.example、i18n.ts、App.vue，这些等 P1～P3 合入主干后再做。
   - C4 的“节点能否服务”要读 P2 的试探暂停状态，必须排在 P2 之后。
5. **设计里有 4 处不改会出事**（§1.2 的 N1～N4）：
   - owned 为空时，现有调用方会写入端口 0，或在 `staticURLLocked` 越界 panic；
   - `SetDraining` 与 Worker 排空共用同一个布尔标记，迁出用它会被悄悄清掉，必须改用 `AccountReservation`；
   - 管理页保存设置会把 `CLUSTER_*` 抹掉，主控会悄悄变回 off；
   - earlyoom 配置里的内层单引号会被 systemd 原样传给 earlyoom，正则永远匹配不上。

---

## 1. 设计与代码核对（b19c2bc）

### 1.1 核对通过的引用（把握大【读码】）

| 设计说法 | 读码位置 | 结论 |
|---|---|---|
| 公开处理链 poolScope→requestLogging→cors→bodyLimit→browserOrigin→auth→proPoolGate→traceCapture→requestBody→thoughtSignatureRestore | api/router.go:126-131 | 属实 |
| `/media/` 不经 API key | router.go:121-123 | 属实 |
| `/api/` 在 sameOrigin→adminAccess→controlPlane 之后 | router.go:140（设计写 142） | 属实，行号偏 2 |
| 管理接口不信任回环，只认令牌或密码 | api/admin_auth.go:170-187 | 属实 |
| `dataConfigOverrides.authStates` 能换账户目录 | app/lifecycle.go:50-64 | 属实 |
| `startService` 只在 STOPPED 时换实例；运行中直接 `StartService` | lifecycle.go:216-220；shuttingDown 检查在 :211 | 属实 |
| 固定表 `fixedReconcileLocked` 不动 present 之外的条目 | proxy_pool_fixed.go:605-608 | 属实 |
| `fixedPortsLocked` 的调用点 350/610/716/942/995/1093/1288/1389；全部停用时退回整段 | proxy_pool_fixed.go:292-309（退回在 :302-307） | 属实 |
| 坏 IP 自动换另在 auto.go 挑目标 | proxy_pool_fixed_auto.go:356 `fixedAutoTargetsLocked` | 属实；另有 :376 漏列（见 N2） |
| 登记表按账户根目录存放（403、组织停用、新账户处理、停用原因、通道共用） | runtime.go:146-149、:54；`store.PrimaryDirectory()` | 属实 |
| Camoufox 固定 `152.0.4-beta.29` 并按 SHA-256 校验 | camoufoxnative/download.go:19、:116-125 | 属实 |
| 浏览器 `Pdeathsig=SIGKILL` | camoufoxnative/process_linux.go:9 | 属实 |
| 只推迟三个轮换 Cookie，间隔 30 s；`FlushDeferredStorage(id)`、`FlushDeferredModelAccess()` | aistudio/cookie_write.go:34、:305；model_access_deferral.go:44 | 属实 |
| 账本只记通过校验的 POST | app/request_logging.go:214-216 | 属实 |
| 三处 GET 显式 Content-Length | api/video.go:406、media.go:320、files.go:296 | 属实 |
| `removeAccount` 顺带清理固定位置、模型目录重试、403、组织停用、Build 暂停、停用原因 | app/admin.go:761-792 | 属实 |
| 重复检查只看本机号池 `StatusOf(email)` | app/admin.go:359、:417 | 属实 |
| `GET /api/config` 返回明文 `proxy_api_key`、`active_proxy_api_key`、`proxy`，打码只在前端 | app/admin.go:2353 `runtimeConfigDTO`；api/admin.go:637-642；web/src/proxy.ts:143 | 属实 |
| 前端 Vue 3，`requestJSON`、`requestCommand`、`vaultRequest`、`EventSource('/api/events')`；试用面板直连 `/v1/*` | web/src/api.ts:226、241、267、570、657 起 | 属实 |
| `AccountPool.SetDraining` 存在 | aistudio/accounts.go:4560（注释 :4556，字段 :628-630） | 属实，但不能用于迁出，见 N3 |
| `start.sh build` 没设 `CGO_ENABLED=0` | start.sh:387 | 属实。CI 发布包本来就用 `CGO_ENABLED=0`（.github/workflows/build.yml），只有本机 `./start.sh build` 的产物可能动态链接 |
| `wait_ready` 只认 RUNNING、AUTO_START=false、日志里的“没有可用账户” | start.sh:398-457 | 属实 |
| Camoufox 运行库清单，22.04 用 `libasound2` | start.sh:286 | 属实 |
| 已有二进制时 start 不编译 | start.sh:544-546 | 属实 |
| stop：TERM → 等 STOP_TIMEOUT → 守护模式下 SIGQUIT 5 s → KILL | start.sh:576-622 | 属实 |
| 守护拿不到锁就跳过本轮 | start.sh:1485-1490 | 属实 |
| enable 写当前用户的 crontab（@reboot、每小时轮转、每分钟守护） | start.sh:1577-1634 | 属实 |
| x/crypto v0.55.0 在 go.sum 与模块缓存中，离线可编译 | go.mod:37、go.sum:65-66 | 属实（本次探针 `GOPROXY=off` 编译运行通过） |
| 补充池只借本机账户 | app/extra_pool.go 头注释 | 属实 |
| 号池按权益划分，`/ultra`、`/pro` 前缀标号池 | aistudio/pool_scope.go:1-35；api/ultra.go:70-80 | 属实。转发时路径原样保留，节点按同样规则标号池 |
| 主用模型供给每 30 s 统计一次，可复用为节点的模型表 | app/primary_supply.go:155 `computePrimarySupply` | 设计没提，C4 复用 |

### 1.2 不一致与修正（实现时必须按“修正”做）

| # | 设计原文或位置 | 读码结果 | 修正 | 把握 |
|---|---|---|---|---|
| N1 | §4.2“`fixedPortsLocked()` 集合为空时返回空……调用方本来就有‘没有可用端口’的处理” | **不成立。** 只有新账户登录有这层处理（:879-883）。已有账户走 `fixedPortLocked`（:888），它返回 0 后，`fixedPauseLocked(0)` 为空，接着 `lockPortLocked(0)`，再到 `fixedBookLocked`（:930）里的 `staticURLLocked(0)`，计算 `urls[0-portStart]` 下标为负，直接 panic。对齐路径 :700、导入与登录 adopt 路径 :995 会把**端口 0 写进固定表**并落盘 | 集群模式（`pool.cluster != nil`）下补 4 处守卫：① `acquireFixedLocked` 已有账户拿到 0 时，按 `fixedPauseNoPort` 拒绝；② `fixedReconcileLocked` 新账户拿到 0 时不写条目；③ `fixedAdoptPortLocked` 拿到 0 时不写条目，并写 WARN；④ `fixedReassign` 只接受本机拥有的端口。off 模式下 0 本来就不可达，守卫只在集群模式下生效 | 大【读码】 |
| N2 | §4.2 只说 `fixedAutoTargetsLocked` 要和 owned 取交集 | `fixedAutoUsableLocked`（proxy_pool_fixed_auto.go:376）的“能用的端口不到一半”门槛也遍历整个端口段。节点上会把别台的端口算成能用，门槛永远不触发 | 两个函数都只遍历段内且 owned 的端口 | 大【读码】 |
| N3 | §4.7 迁出第 (2) 步“`AccountPool.SetDraining(id,true)`（现成函数）” | 这个标记与 Worker 排空共用：worker_drain.go:199 `clearDrain`、:209 `clearAllDrains` 会无条件 `SetDraining(id,false)`；:161、:182 还把“已经在排空”当作自己的排空接着用。集群一置上，Worker 排空结束（或服务停止调 `ResetAll`）就把它清掉，账户又开始接新请求 | 改用批量删除用的原语：`pool.ReserveAccount(id)` 加 `AccountReservation.Remove(ctx, 迁出回调)`（aistudio/accounts.go:1641-1800；bulk_delete.go:16-24 注释写明“登记按次计数……不改动排空等其他标记”）。登记期间不发新租约，进行中的请求照常结束，空闲后在同一次加锁内转为独占，没有空档；超时撤销登记，账户恢复原状 | 大【读码】 |
| N4 | §2.4“新增 `.env` 键（全部可以热更新）” | `config.save` 只按 `configKeys` 整体重写 `.env`（config.go:620-702），`UpdateRuntimeConfig` 用页面字段新建一个 `config.Config`（app/admin.go:1572-1610）。如果 `CLUSTER_*` 不在 `configKeys` 里，保存时会被删掉（README 对 WATCHDOG_* 已有这个说明）；放进去但没有带上原值，又会被写成空值。两种情况下，主控在管理页保存一次设置就会变回 off | `CLUSTER_*` 放进 `configKeys`。保存时同时放进 keep（文件里有这一行就沿用原值）和 unset（文件里没有就不写）。off 用户保存后 `.env` 逐字节不变，主控和节点的 `CLUSTER_*` 也不会被页面保存改掉 | 大【读码】 |
| N5 | §11.2 earlyoom：`EARLYOOM_ARGS="… --prefer '^(…)$' --avoid '^(…)$'"` | earlyoom 的 systemd 单元用 `EnvironmentFile` 加 `ExecStart=… $EARLYOOM_ARGS`。systemd 按空白切分变量值，不做 shell 去引号，内层单引号会原样成为正则的一部分，永远匹配不上；进程名 `Web Content` 里的空格也会把参数切断 | 用已验证的写法：不加内层引号，空格写成 `.`。`EARLYOOM_ARGS="-m 8 -s 50 -r 3600 --prefer ^(Web.Content|camoufox-bin|Isolated.Web.Co)$ --avoid ^(aistudio2api|sshd|systemd|systemd-journal|nginx)$"` | 中【推理】 |
| N6 | §3.1 第 3 步“创建系统用户 `aistudio`”，没说 shell | sshd 通过用户的登录 shell 执行强制命令（`shell -c "<command>"`）。shell 是 `/usr/sbin/nologin` 时，`command=` 分发器根本跑不起来 | `useradd --system --user-group --home-dir <安装目录> --no-create-home --shell /bin/bash aistudio`，再用 `usermod -p '*' aistudio` 去掉可用密码。用 `*` 而不用 `!`：`!` 在 `UsePAM no` 时算锁定账户，公钥登录也会被拒 | 中【推理】，C3 真机验收 |
| N7 | §3.1 第 2 步预检只看 `sshd -T` 的 allowtcpforwarding | 有的镜像配了 `AllowUsers`、`AllowGroups`、`DenyUsers`，或者 `AuthorizedKeysFile` 不是默认值，或者 `DisableForwarding yes`、`PubkeyAuthentication no`。这些情况下 aistudio 用户登不上，或者转发被禁 | 预检改用 `sshd -T -C user=aistudio,host=<主控>,addr=<主控IP>` 取该用户的生效配置。不满足时停在预检，给出明确提示，**不自动改 sshd 配置** | 中【推理】 |
| N8 | §4.3“目录扫描跳过 `auth/.incoming/`、`auth/.staging/`” | 已经天然跳过：`DiscoverDirectories` 跳过所有点开头的子目录（aistudio/account_discover.go:54），启动时的 `LoadTolerant` 也走它 | 这一条不用改代码，只补测试锁住这个行为 | 大【读码】 |
| N9 | §4.3 入口守卫只改目录扫描 | 新账户还有两条路不经扫描：浏览器添加（`CreateAccount` app/admin.go:313 起，经 `addAccount` :531 走 `store.Create` 后直接加入号池）和 Chrome 导入。启动装配时 `newRuntime` 也直接 `LoadTolerant`（runtime.go:39-40） | 守卫分三处：① 目录扫描加钩子（account_watch.go `scan`，`LoadDirectory` 之前）；② 装配前预处理：`buildRuntimeGeneration`（lifecycle.go:175）在 `newRuntime` 之前，把未分配的目录移进 `.staging`，这样不用改 runtime.go；③ 节点模式下 `CreateAccount` 和 `ImportChromeAccounts`，C2～C3 直接拒绝，C4 改为“写暂存、主控提交” | 大【读码】 |
| N10 | §4.8 节点以惰性实例启动，`AUTO_START=true` 由认领闸门把关 | `runServer` 在 `cfg.AutoStart` 为真时无条件调用 `runAutoStart`（app.go:243-251）。惰性实例没有账户，会写“自动启动未成功 \| 没有可用账户”，start.sh 的 `wait_ready` 就当成“没有可用账户”，跑一遍 `account_diagnose`，提示会误导人 | 节点在认领前跳过 `runAutoStart`。`StartService` 返回 409 `cluster_unclaimed`。监督器 `intent.running` 保持为假。认领后由 `switchGeneration` 按 `AUTO_START` 启动。闸门放在 `startServiceWith`（`StartService` 与 AUTO_START 的 `autoStartService` 共用）开头、置 `intent.running` 之前，监督器因而不会对惰性实例调用 `startService(ctx,false)`。 | 大【读码】 |
| N11 | §4.8 认领后“调用 `switchGeneration`，内部走 `startService` 的换实例逻辑” | `manager.overrides` 在 `startService`（lifecycle.go:234）、`applyLiveFields`（hot_config.go:279）、`decorateCurrent` 里都是无锁读。`requiresRebuild` 比较 `AuthStates`（hot_config.go:195），惰性期间如果覆盖值没同步，热更新会被判成“需要重建”而跳过 | 惰性目录的覆盖改用原子指针（`manager.clusterAuth`），所有 `overrides.Apply` 改为 `effectiveOverrides().Apply`。用 -race 测试覆盖“认领与保存设置并发”。启动时直接启动初始实例的修复（`manager.boot`）只在集群模式关闭时记下，惰性实例永远不会被直接启动；启动读配置集中在 `loadServiceConfig`，改 `effectiveOverrides().Apply` 只改这一处。 | 大【读码】 |
| N12 | §1.4 迁移要带的进程级缓存列了目录缓存、bad-accounts、drive-accounts、quota-usage | `runtime/model-catalogs/` 下还有 `auth-files.json`（auth_file_stamps.go:36、:47）。另外 `accountDisableNotes` 是包级单例（account_notes.go），`catalogCacheDir` 是包级变量 | `auth-files.json` 不进账户包：迁入后关闭时由最新实例重写。**同一进程里不能起两个实例来模拟主控和节点**，两节点测试必须用两个进程（C2 起） | 大【读码】 |
| N13 | §4.2“非固定的静态池：owned 就是分给该台的端口子集” | 非固定静态池挑端口不经 `fixedPortsLocked`：`pickFreeLocked`（proxy_pool.go:947）、`pickSharedLocked`（:978，第三轮连段内检查都没有）、`defaultPortLocked`（:2349，等待时直接返回 `portStart+offset`） | 批 1a 只支持：固定分配的静态池、动态 IP、账户自带代理、只有 `PROXY` 的单出口（页面提示多台共用一个出口）。**非固定静态池拒绝分配**，提示“请先开启固定分配（PROXY_POOL_FIXED=true）”。这样少改 3 个热路径 | 大【读码】 |
| N14 | §7.3 白名单只列了部分路径 | 现有 `/api/*` 共 60 多条（api/admin.go:888-929、egress.go:22-23、ledger.go:269-272、router.go:104-110、vault.go:36-46）。漏了 `GET /api/models`、`/api/debug/*`、`studio-keys` 的 fetch/stop/export/clear、`accounts/proxy/follow-default`、`proxy/pool/fixed/accounts/{id}/rotate`；而 egress 只有两条 POST，没有 GET | 按 §7.5（C3）的完整矩阵实现，未列出的一律 404 | 大【读码】 |
| N15 | §3.1 第 11 步“在两边打开指纹检测页，比对 canvas 和文字度量哈希” | camoufoxnative 的导出函数里没有“打开任意页面并执行脚本”的接口（只有 Start、Login、Verify、FetchStudioKey 等）。要做就得改 camoufoxnative，而那是禁区 | 批 1a 自动化只做系统层面的一致性检查：字体包与 `fc-list` 哈希、Camoufox 发行包 SHA、Mesa/GL 库版本。浏览器层面的比对改为真机验收时由人工做，列为残余风险 | 大【读码】 |
| N16 | §2.4 `CLUSTER_MODE` 热更新 | off 模式下 `/api/cluster/*` 不能出现，否则不再逐字节一致。可是从 off 热切到 controller 又需要一个入口 | 方案：`clusterControl` 包装器始终装上，模式为 off 时纯透传（未注册路由照旧 404）。从 off 开启主控：手改 `.env` 后在管理页任意保存一次（`applyLiveConfig` 会重读 `.env`），或者重启。controller→off、调各项参数在服务器页签里改，即时生效 | 中【推理】 |
| N17 | §3.1 第 4 步 apt 清单 | earlyoom 在 jammy 的 universe 仓库。诊断脚本要 python3（tools/diag_busy.sh:47、diag_403.sh:93）。比对字体要 `fc-list`（fontconfig 包）。查端口占用要 `ss`（iproute2）。守护要 cron 在运行 | 清单加上 `python3 fontconfig iproute2`。预检用 `apt-cache policy earlyoom` 看 universe 是否可用，不可用时停下提示，不擅自改 apt 源 | 大【读码】 |
| N18 | §4.11 迁出的目录放 `auth-detached/` | 仓库根目录下的新目录不在 .gitignore 里（主控是 git 检出目录）。`AISTUDIO_AUTH_STATES` 指向其他挂载点时，rename 会报 EXDEV | 改放 `runtime/cluster/detached/` 和 `runtime/cluster/stale/`（已在 /runtime/ 忽略之列）。移动先试 rename，遇到 EXDEV 改为“复制、fsync、删除”。集群模式要求 `AISTUDIO_AUTH_STATES` 是单个目录，逗号列表或单个文件都拒绝 | 大【读码】 |
| N19 | §3.1 第 2 步：非 root 用户用 `sudo -S -p ''`，密码走 stdin | sudoers 里是 NOPASSWD 时 sudo 不读密码，stdin 里的密码行会被当成脚本第一行执行，错误输出里就带出了密码 | 先跑 `sudo -n true`：成功就用 `sudo -n bash -s`（stdin 只放脚本）；失败才用 `sudo -k -S -p '' bash -s`（stdin 先放密码行，再放脚本）。输出照常按已知秘密精确打码。主路径仍是 root 密码登录 | 中【推理】 |
| N20 | §7.6 设置同步写死了“全局键”清单 | `RuntimeConfig` 会随额度修复增加 `other_queue_wait`、`quota_probe_limit` 等字段 | 设置同步改在 JSON 层合并：取主控 `GET /api/config` 的整个对象，去掉节点专属键与只读字段，再覆盖到节点。新增的全局键自动同步，不用跟着改。旧节点会忽略不认识的字段（`decodeJSON` 不禁止未知字段，api/admin.go:1087） | 大【读码】 |

行号小偏差（不影响结论）：`/api/` 在 router.go:140；`adminAccessMiddleware` 在 :170；`fixedAutoTargetsLocked` 在 :356；`SetDraining` 在 :4560；`fixedReconcileLocked` 在 :608。

### 1.3 本次探针（`GOPROXY=off`、go1.25.0、x/crypto v0.55.0、进程内 x/crypto/ssh 服务端；只用 127.0.0.1；已删除）

| 项目 | 结果 | 对计划的意义 |
|---|---|---|
| 主机密钥回调返回错误 | 握手在认证之前中止；服务端密码、键盘交互、公钥三种回调各 **0 次** | “先取指纹、确认后再发密码”可以直接实现 |
| 密码被拒后改用 keyboard-interactive | 依次各调用 1 次，登录成功 | 22.04 镜像只开 KbdInteractive 时也能装机 |
| `ssh.MarshalPrivateKey` | 生成 `-----BEGIN OPENSSH PRIVATE KEY-----`，能读回 | 主控私钥用 OpenSSH 格式落盘（0600） |
| `knownhosts` | 未知主机报 `KeyError` 且 `Want` 为空；指纹变化报 `KeyError` 且 `Want` 非空 | “未知”和“指纹变了”可以分开处理 |
| 只放行一个转发目标 | 经 `Client.Dial` 加 `http.Transport` 访问允许的目标返回 200；其他目标被拒（`ssh.Prohibited`） | permitopen 语义可在测试服务端模拟；OpenSSH 8.9 的真实行为仍列入真机验收 |
| go.mod | 只读模式下导入 x/crypto/ssh 不需要改 go.mod。C3 把 x/crypto 从 indirect 挪到直接依赖块即可，go.sum 不变 | 门禁的 `-mod=readonly` 能通过 |

---

## 2. 与额度修复 P1/P2/P3 的冲突热点与排期

### 2.1 热点表

| 文件 | P1/P2/P3 的改动 | 集群改动 | 处理 |
|---|---|---|---|
| internal/app/runtime.go | P1：:4190、:4256、:5438、:5460；可能还有 :167 `setPrimaryModelSettings`。P2（已合入）：`acquireLease` 的冷启动选号（G0～G2、三处后台扩容 W1～W3、拒绝块 D）、`generateForModel` 的 H0～H8（`begin`、`bind`、`succeeded`、`daily`、`endAttempt`、`settle`）、`expandInBackgroundThen`、`trackedService.quotaProbe` 字段与 `newTrackedService`、`newRuntime` 各一行 | **不改**。入口守卫放在 lifecycle.go 的装配前预处理（N9） | 不会冲突 |
| internal/app/primary_models.go | P1 核心 | **不改** | 不会冲突 |
| internal/app/quota_probe.go（新） | P2 | 只读。C4 在集群自己的文件里读它的暂停状态（同包可访问） | C4 排在 P2 之后 |
| internal/app/extra_select.go | P2 不改（补充池的借用与扩容不受额度试探限制，拒绝块在 I5 之后） | 不改 | 不会冲突 |
| internal/app/primary_supply.go | P3 可能在状态里加试探信息 | C4 只调用 `computePrimarySupply`，不改它 | C4 排在 P3 之后，以防函数签名变了 |
| internal/config/config.go | P1、P2 各加一个键（configKeys、结构体、Load、save、校验、JSON） | C2/C3/C4 各加 `CLUSTER_*` 键 | 集群的解析放进新文件 internal/config/cluster.go；config.go 里只加最少的挂接行，键追加在 `configKeys` 末尾。**C2 起在 P1～P3 合入后再做** |
| internal/app/admin.go `UpdateRuntimeConfig` | P1、P2 加字段，很可能也加“没写过就不写”的 unset 逻辑 | C2 加 keep/unset（N4），以及节点模式下拒绝改节点专属键 | **高冲突**：在 P1～P3 合入后再做 |
| internal/app/admin.go `Status`（:170） | P3 加试探状态 | 不改。集群用自己的 `/api/cluster/summary` | 不会冲突 |
| internal/api/admin.go `RuntimeConfig` 与 `AdminStatus` | P1/P2/P3 加字段 | **不改** | 不会冲突 |
| internal/app/hot_config.go | P1/P2 加热更新应用 | 只改 `overrides.Apply` 这一行（N11）；集群的热更新挂在 lifecycle.go 的 `UpdateRuntimeConfig` 之后 | 低冲突 |
| internal/app/lifecycle.go | P1 可能改 `sameDataConfig` | C1 改 `buildRuntimeGeneration`；C2 改 `StartService` 闸门、`UpdateRuntimeConfig` 挂接、`effectiveOverrides` | 改的不是同一个函数，低冲突 |
| web/src/components/SettingsPanel.vue | P1、P2 加字段 | **不改** | 不会冲突 |
| web/src/types.ts、api.ts、i18n.ts、App.vue | P1/P2/P3 加类型、文案、侧栏显示 | 集群类型与 API 放在新文件 web/src/cluster.ts；文案放在 web/src/i18n-cluster.ts，i18n.ts 里只加两行展开；api.ts 只改 `requestJSON`、`requestCommand` 的请求头和 EventSource 地址；App.vue 加导航项、页签和节点下拉 | i18n.ts、App.vue **在 P3 合入后再做**（C3） |
| README.md、README_en.md、.env.example、docs/logging.md | 都加配置表行和日志说明 | 集群用独立小节加 docs/cluster.md；主配置表只加一行指向小节 | 在 P1～P3 合入后再做（C2 起） |

### 2.2 推荐排期

1. **现在可以并行**：在新的工作树里开发 C1（归属内核）。它只动 proxy_pool_fixed*.go、proxy_pool.go（一个字段）、八个登记表文件（文件末尾追加方法）、app/admin.go 的 `removeAccount`（:761-792，与 P3 的 :170、P1/P2 的 `UpdateRuntimeConfig` 不是同一块）、account_watch.go、lifecycle.go 的 `buildRuntimeGeneration`、worker_stop_cause.go、aistudio/accounts.go（加 `MoveOut`），其余都是新文件。
   - 合入顺序：P1 先推，C1 变基后再推。
   - 门禁时不和别人在同一个工作树并发跑全量 `go test`。
2. **P1、P2、P3 全部合入后**：依次做 C2 → C3 → C4 → C5。
   - C4 的“节点能否服务”要读 P2 的试探暂停状态。
   - C3 的 i18n.ts、App.vue 等 P3 合入后再改。
3. 集群金样（§4.2）不只覆盖集群会碰到的表面：它还逐字节记录了管理页保存设置时 GET 与 PUT `/api/config` 的完整 `RuntimeConfig` 正文、保存之后 `.env` 的全部字节，以及停止服务的响应与 `/api/events` 第一条事件里的完整 `AdminStatus`（`omitempty` 且为空的字段不出现）。所以额度修复（P2 加配置键、P3 给状态加字段）与别的基准改动只要动到这几处输出，金样就会变：C1 变基到 67b4f3c 时，与集群无关的模型过载修复 6d7c082 只因为加了 `OVERLOAD_RETRY`、`OVERLOAD_PAUSE` 两个配置项，金样就多了两个字段与 `.env` 的两行（它给 `AdminStatus` 加的 `model_overload` 在服务未运行时省略，没有进金样）。这种差异不是集群代码的回归，按 §4.2 第 2 条在新基准、不含任何集群代码时重新生成；不得在带集群代码的树上直接 `-update`。

---

## 3. 子批次总览

| 子批次 | 交付后用户能看到什么 | 依赖 | 工作量 | 能否和额度修复并行 |
|---|---|---|---|---|
| C1 归属内核 | 什么也看不到（休眠代码，off 模式逐字节一致） | 无 | 4–5 人日 | 能 |
| C2 模式与认领闸门 | 可以把主控设成 controller（只有本机，行为与 off 相同，只多出归属表）；节点模式只能在测试里起 | C1、P1～P3 | 3–4 人日 | 否 |
| C3 SSH 与装机 | 服务器页签：添加服务器（指纹确认、装机进度）、节点状态、节点查看、设置同步、删除空节点。节点上 0 个账户 | C2 | 5–6 人日 | 否 |
| C4 转发与分配 | **集群可用**：挪端口组、装完自动分配、新号直接分到节点、转发、快速失败 | C3、P2/P3 | 5–6 人日 | 否 |
| C5 运维闭环 | 单台手动更新与回滚、失联节点强制迁移、脱离集群、删除带账户的节点、容量覆盖、文档定稿 | C4 | 2–3 人日 | 否 |

合计 19–24 人日（含测试与双语文档）。另加真机验收时间：C3、C4、C5 各需要半天到一天。

每个子批次的工作流程：
1. 在独立工作树里实现；
2. 两轮复查：一轮看正确性，一轮看对照禁区与隐私；
3. 跑完全部门禁（§4.1）；
4. 推送。提交正文写中文，末尾只带规定的两行署名，不写任何模型名称。

---

## 4. 每个子批次都执行的门禁与“off 逐字节一致”的验证

### 4.1 门禁（与 CI 一致，.github/workflows/build.yml）

```bash
# 前端（一次）：internal/webui/dist 不存在时先构建；不与 go 测试并发
(cd web && npm ci && npm run lint && npm run build)
# Go
gofmt -l $(git ls-files '*.go')            # 必须为空
export GOCACHE=<共享的构建缓存目录>
XDG_CACHE_HOME=$(mktemp -d) go vet ./...
XDG_CACHE_HOME=$(mktemp -d) go build -mod=readonly ./cmd/aistudio2api
XDG_CACHE_HOME=$(mktemp -d) CGO_ENABLED=1 go test -mod=readonly -race ./cmd/... ./internal/...
```

### 4.2 off 逐字节一致：四层验证

1. **现有金样原样通过**（testdata 一个字节都不能改，`git diff --exit-code internal/app/testdata` 为空）：
   - `proxy_pool_off_golden_test.go`（IP 池关闭）
   - `proxy_pool_fixed_on_golden_test.go`（固定分配开启）
   - `extra_off_golden_test.go`（补充池关闭）
   - C1 改的正是固定分配的挑端口路径，这三份是最重要的防线。
2. **新增集群金样** `internal/app/cluster_off_golden_test.go` 加 `testdata/cluster_off_golden.json`：
   - 生成时机：在 C1 的第一个提交里，**先在没改代码的基线上**用 `-update` 生成（沿用 extra_off_golden 的做法），之后每个子批次都必须原样通过。
   - 基准变了时重新生成：金样还记录了 GET/PUT `/api/config` 的正文、`.env` 的全部字节与 `AdminStatus`（§2.2 第 3 条），基准改到这些时，变基之后金样必然不同。做法：把新基准 `git archive` 成干净副本（补上被忽略的 `internal/webui/dist`），里面只放 `cluster_off_golden_test.go`（基准新增的配置键先补进它清空的 `clusterOffConfigKeys`，否则进程环境里设了这些键时结果随环境变化），用 `-update` 生成（同一场景跑两遍、逐字节相同才写入）；再回到带集群代码的树，不带 `-update` 验证逐字节一致。**不得在带集群代码的树上直接 `-update`**：那样会把集群代码造成的差异写进金样，金样就发现不了回归。
   - 场景用假生成服务工厂（同 extra_off_golden 的 `goldenUpstream`）：固定分配开启、3 个端口、4 个账户，账户邮箱都用 example.com。
   - 走真实的 `rootHandler`（app.go:302）加 `api.NewHandler`，依次记录状态码、响应头（去掉 Date）和正文：
     - `GET /health`
     - `GET /api/cluster/summary`、`PUT /api/cluster/settings`、`POST /api/cluster/nodes`（off 时都应与未注册路由一样）
     - `GET /internal/cluster/v1/status`、`POST /internal/cluster/v1/claim`（带与不带 `X-Cluster-Token`；off 时应落到管理页的 401 登录页）
     - `GET /v1/models` 带 `X-Cluster-Hop: 1`、`X-Cluster-Token`，结果要与不带这些头逐字节相同
     - `GET /api/accounts` 带 `X-Cluster-Node: n1`，结果与不带相同
     - `GET /api/events?cluster_node=n1` 的第一条事件
   - 接着依次做：管理页用当前值保存一次设置（记录 `.env` 的全部字节）、往 auth/ 放一个新账户目录（触发一次扫描）、删除一个账户、停止再启动生成服务。
   - 记录内容：规范化后的运行日志、`runtime/proxy-pool-fixed.json` 去掉 saved_at 后的文本、`runtime/` 下的文件树（文件名与权限）。
   - 断言没有 `runtime/cluster/` 目录，也没有 `auth/.staging`、`auth/.incoming`。
3. **配置往返测试**（internal/config/cluster_test.go）：
   - 读一份不含 `CLUSTER_*` 的 `.env`，按管理页的保存路径写回，结果要与“`configKeys` 里没有 `CLUSTER_*` 时”写出的字节相同。这一项用同一份代码算出两边，不依赖 P1～P3 有没有合入。
   - 文件里有 `CLUSTER_MODE=controller` 时，保存其他设置后这一行原样保留。
4. **禁区与隐私检查**（每次推送前跑，输出必须为空）：

```bash
git diff --name-only origin/main...HEAD | grep -E \
 '^internal/(waa|chromeauth|proxyrelay|camoufoxnative)/|proxydial|^internal/aistudio/(runtime_go|runtime_native|upload)\.go$'
git diff origin/main...HEAD -- . ':!*.sum' | grep -nE '@(gmail|outlook|qq|163)\.com|sk-[A-Za-z0-9]{20,}|AKIA|BEGIN [A-Z ]*PRIVATE KEY' 
# 另：diff 里不得出现 service.go 的 bindingPrompt 与 upload.go 的改动
```

---

## 5. C1 归属内核（不加配置、不接网络）

### 5.1 范围

1. proxyPool 的“本机拥有端口”集合与它约束的全部挑端口路径，加 N1、N2 的守卫。
2. 账户包：格式、编码与解码、校验；八个登记表按账户导出与导入；出口状态（固定条目、动态会话）导出与导入。
3. 节点侧内核：
   - 迁出：登记独占等待 → 关 Worker → flush → 包先落盘 → 移目录 → 清理；
   - 迁入：校验 epoch → 写 `.incoming` → 写 epochs → rename → 立即扫描；
   - 认领对账：对不上的移进 stale，缺的报告缺失。
4. 入口守卫钩子：目录扫描钩子加装配前预处理，off 模式下为 nil。
5. 主控侧的表与日志：`accounts.json`、`ports.json`、`journal.jsonl` 的类型、原子读写和恢复。只做单元测试，C2 起才接入。
6. `removeAccount` 重构为可指定“删除”或“迁出”，删除路径逐字节不变。

### 5.2 新增与修改的文件

| 包 | 文件 | 内容 |
|---|---|---|
| internal/cluster（新包） | doc.go | 包说明、集群协议版本 `ProtoMajor=1, ProtoMinor=0` |
| | files.go | 原子写（tmp → fsync → rename → fsync 目录）、0600/0700 校验、EXDEV 时退回复制 |
| | bundle.go | 账户包 tar.gz：manifest、sha256、大小上限、路径清洗（拒绝绝对路径、`..`、符号链接、设备文件） |
| | epochs.go | 节点的 `epochs.json` |
| | registry.go | 主控的 `accounts.json`、`ports.json` |
| | journal.go | 主控的 `journal.jsonl`（每步先写后做，fsync），`Pending()` 归并未完成的迁移 |
| internal/app | proxy_pool_cluster.go（新） | owned 集合与上报、出口状态导出导入 |
| | proxy_pool.go | `proxyPool` 结构体加一个字段 `cluster *proxyPoolCluster` |
| | proxy_pool_fixed.go | `fixedPortsLocked` 过滤 owned、集群模式下不退回整段；N1 的四处守卫 |
| | proxy_pool_fixed_auto.go | `fixedAutoTargetsLocked`、`fixedAutoUsableLocked` 过滤 owned |
| | cluster_bundle.go（新） | 汇总各登记表按账户的条目 |
| | permission_denied.go、org_disabled.go、account_notes.go、onboarding.go、catalog_cache.go、bad_accounts.go、drive_state.go、quota_usage_store.go | 文件末尾各追加一对 `exportAccount`、`importAccount` |
| | cluster_accounts.go（新） | `detachAccounts`、`attachAccounts`、`reconcileAssignment` |
| | cluster_entry_guard.go（新） | 守卫接口、`stageDirectory`、装配前预处理 `prepareAuthRoot` |
| | admin.go | `removeAccount` → `removeAccountWith`（约 30 行） |
| | account_watch.go | `scan` 里 `LoadDirectory` 之前加守卫钩子（约 6 行） |
| | lifecycle.go | `buildRuntimeGeneration` 在 `newRuntime` 之前调用预处理（3 行，钩子为 nil 时什么也不做） |
| | worker_stop_cause.go | 加 `workerStopMigrate = "迁出"` |
| internal/aistudio | accounts.go | `AccountStore.MoveOut(account, target)`：与 `Delete` 相同的归属检查（目录名等于 ID、属于本存储），先试 rename，遇 EXDEV 改为复制、fsync、删除 |
| 仓库根 | .gitignore | 不改（目录都在 `/runtime/` 下，N18） |

### 5.3 关键类型与接口（签名草案）

```go
// internal/app/proxy_pool_cluster.go

// proxyPoolCluster 为集群模式下本机拥有的端口；proxyPool.cluster 为 nil 时没有启用集群，所有分支与原来逐字节一致
type proxyPoolCluster struct {
	owned       map[int]struct{}         // 本机拥有、可以新分配的端口（含备用端口）
	releasing   map[int]struct{}         // 正在迁出：已有条目照常使用，不再新分配
	excludedNew []clusterExcludedPort    // 上次上报之后新停用的端口
	autoMoves   []clusterAutoMove        // 上次上报之后坏 IP 自动换的搬动
}

// setClusterPorts 整体替换本机拥有的端口（认领与分配更新时调用）；owned 为 nil 时关闭集群约束。返回要写的日志
func (pool *proxyPool) setClusterPorts(owned []int) []proxyPoolLog
// releaseClusterPorts 迁出第 1 步：端口不再新分配，已有条目照常使用
func (pool *proxyPool) releaseClusterPorts(ports []int)
// clusterCandidateLocked 判断端口可以新分配：没有启用集群时恒为真
func (pool *proxyPool) clusterCandidateLocked(port int) bool
// takeClusterPortReport 取走上报内容：owned 里各端口的账户数、新停用的端口、自动换的搬动
func (pool *proxyPool) takeClusterPortReport() clusterPortReport
// exportAccountEgress / importAccountEgress 导出、导入一个账户的出口状态（固定条目或动态会话号）；导入时固定条目来源记为 cluster
func (pool *proxyPool) exportAccountEgress(accountID string) (bundleEgress, bool)
func (pool *proxyPool) importAccountEgress(accountID string, egress bundleEgress) error

// fixedPortsLocked 改为：段内、没有停用、clusterCandidateLocked；集群模式下结果为空时返回空（不退回整段）
```

```go
// internal/app/cluster_bundle.go

// accountRegistries 为账户包里各登记表按账户导出的条目：各登记表自己决定 JSON 形状（按自身版本），汇总层只搬运
type accountRegistries struct {
	PermissionDenied json.RawMessage `json:"permission_denied,omitempty"`
	OrgDisabled      json.RawMessage `json:"org_disabled,omitempty"`
	DisableNote      json.RawMessage `json:"disable_note,omitempty"`
	Onboarding       json.RawMessage `json:"onboarding,omitempty"`
	Catalog          json.RawMessage `json:"catalog,omitempty"`     // index 条目和两份 blob 的原文
	BadAccount       json.RawMessage `json:"bad_account,omitempty"`
	Drive            json.RawMessage `json:"drive,omitempty"`
	QuotaUsage       json.RawMessage `json:"quota_usage,omitempty"` // 只在同一个太平洋日并回
	Egress           *bundleEgress   `json:"egress,omitempty"`
}
func (admin *runtimeAdmin) exportAccountRegistries(accountID string) (accountRegistries, error)
func (admin *runtimeAdmin) importAccountRegistries(accountID string, entries accountRegistries) error

// 各登记表（每个文件末尾追加，示例）
func (registry *permissionDeniedRegistry) exportAccount(accountID string) (json.RawMessage, bool)
func (registry *permissionDeniedRegistry) importAccount(accountID string, raw json.RawMessage) error
```

```go
// internal/app/cluster_accounts.go

type detachSpec struct {
	MoveID       string
	Epoch        uint64        // 新 epoch（e+1）
	IDs          []string
	ReleasePorts []int
	DrainTimeout time.Duration // 默认 10 分钟
	Target       string        // 日志“账户已迁出 | 目标=…”
	WithCache    bool          // CLUSTER_MIGRATE_CACHE（C4 起才有配置）
}
type detachOutcome struct {
	Detached []detachedAccount // 包已 fsync 落盘
	Busy     []string          // 期限内没空闲：登记已撤销，账户原样留在本机，下一轮再迁
	Missing  []string          // 号池里没有、本机磁盘上也没有（账户目录与这个 epoch 的包都没有）；epochs 里仍是 active、目录还在的按号池外迁出
}
type detachedAccount struct{ ID string; Epoch uint64; Bundle string; SHA256 string; Size int64 }

// detachAccounts 迁出（同一 epoch 重放时直接返回已落盘的包）。步骤：
//  1) releaseClusterPorts；2) FlushDeferredModelAccess；3) 导出登记表条目（此时还在号池）；
//  4) pool.ReserveAccount + reservation.Remove(ctx 带 DrainTimeout, 迁出回调)。
//     回调里依次：ResetFor(迁出) → 打包（removeExclusive 已经 flush 过轮换 Cookie）并 fsync 到
//     runtime/cluster/detached/<id>.<epoch>/bundle.tar.gz → MoveOut 到 …/dir/；
//  5) 回调成功后由 removeAccountWith 做原有的清理（固定条目、403、组织停用、Build 暂停、Worker、公共头、停用原因），
//     再 onboard.forget；6) epochs.Set(id, {epoch, detached})
func (admin *runtimeAdmin) detachAccounts(ctx context.Context, spec detachSpec) (detachOutcome, error)

type attachSpec struct {
	MoveID       string
	Epoch        uint64
	AcquirePorts []int
	Bundles      map[string]string // 账户 ID → 已收下、已校验 sha256 的包路径
}
type attachOutcome struct {
	Attached []string
	Already  []string           // 同一 epoch 重放
	Rejected []attachRejection  // epoch 更旧、包坏、磁盘满
}
// attachAccounts 迁入：校验 epoch ≥ 本地 → 加 owned → 写固定条目与登记表 → 解包到 auth/.incoming/<id>/ →
// epochs.Set(active) → rename 成 auth/<id>/ → 立即扫描；同一 epoch 重放直接算成功
func (admin *runtimeAdmin) attachAccounts(ctx context.Context, spec attachSpec) (attachOutcome, error)

// reconcileAssignment 认领对账的文件层面（C2 接到 HTTP 与换实例）：assigned 是主控期望的 {ID: epoch}
func reconcileAssignment(authRoot string, epochs *cluster.EpochStore, assigned map[string]uint64,
	staleRoot string, now time.Time) (kept, staled, missing []string, err error)
```

```go
// internal/app/admin.go（重构，删除路径的日志与行为不变）

// accountRemoval 为移出号池的方式：删除（原样）或迁出
type accountRemoval struct {
	stopCause     string                        // workerStopDelete / workerStopMigrate
	directory     func(*aistudio.Account) error // store.Delete / 打包后 MoveOut
	releaseReason string                        // "账户已删除" / "账户已迁出"
	finished      func(label string) string     // "账户已删除 | 账户=…" / "账户已迁出 | 账户=… | 目标=…"
}
func (admin *runtimeAdmin) removeAccountWith(remove accountRemover, how accountRemoval) (*aistudio.Account, error)
// removeAccount(remove) 改为 removeAccountWith(remove, admin.deleteRemoval())
```

```go
// internal/app/cluster_entry_guard.go

// clusterEntryGate 为入口守卫：off 模式为 nil（扫描与装配照旧）
type clusterEntryGate interface {
	Admit(accountID string) gateDecision // gateAllow：照常载入；gateStage：移进 auth/.staging，不载入
}
func (admin *runtimeAdmin) clusterGate() clusterEntryGate
// stageDirectory 把目录移进 auth/.staging/<id>.<UTC时间>/（0700），返回新路径，写 INFO 日志
func stageDirectory(authRoot, directory, reason string, now time.Time) (string, error)
// prepareAuthRoot 装配前预处理：gate 不为 nil 时把未分配的目录移进 .staging（lifecycle.go 在 newRuntime 之前调用）
func prepareAuthRoot(authRoot string, gate clusterEntryGate, log func(level, msg string)) error
```

```go
// internal/cluster/registry.go（主控，C2 起接入）
type AccountRecord struct {
	Owner   string    `json:"owner"`            // "local" 或节点 ID
	Epoch   uint64    `json:"epoch"`
	State   string    `json:"state"`            // active | moving | attach-unknown | parked | staged
	Group   string    `json:"group,omitempty"`  // "p10023"（端口组）或空（单个账户为单位）
	Direct  bool      `json:"direct,omitempty"` // 没有代理、直连出口（默认不迁）
	Updated time.Time `json:"updated"`
}
type PortRecord struct {
	Owner    string    `json:"owner"`
	Role     string    `json:"role"`               // assigned | spare
	Excluded time.Time `json:"excluded,omitzero"`  // 已停用（不再分配给任何节点）
}
type Tables struct{ /* accounts.json、ports.json，内存加原子写 */ }
func OpenTables(dir string) (*Tables, error)
func (t *Tables) AssignVersion() uint64
func (t *Tables) Digest(owner string) string // sha256(排序后的 id:epoch 与 owned 端口)
```

### 5.4 持久化格式（全部 0600，所在目录 0700，原子写）

- 账户包 `runtime/cluster/detached/<id>.<epoch>/bundle.tar.gz`，内容：

```text
manifest.json                         {"format":1,"cluster_proto":"1.0","account_id":"a@example.com","epoch":8,
                                       "source_node":"local","exported_at":"…","with_cache":false,
                                       "files":[{"name":"account/account.json","sha256":"…","size":812,"mode":384}],
                                       "registries_sha256":"…"}
account/account.json                  （含账户自带代理，机密）
account/storage-state.json
account/camoufox-fingerprint.json
account/runtime-state.json
account/studio-key.json               （有才带）
account/camoufox-cache/…              （with_cache 时才带）
registries.json                       （accountRegistries）
```

- 节点 `runtime/cluster/epochs.json`：`{"version":1,"accounts":{"a@example.com":{"epoch":8,"state":"active","at":"…"}}}`
- 主控 `runtime/cluster/accounts.json`：`{"version":1,"assign_version":42,"accounts":{"a@example.com":{AccountRecord}}}`
- 主控 `runtime/cluster/ports.json`：`{"version":1,"assign_version":42,"segment":{"start":10000,"end":10499},"ports":{"10023":{PortRecord}}}`
- 主控 `runtime/cluster/journal.jsonl`，一行一条：`{"at":"…","move":"m-…","group":"p10023","from":"local","to":"n-7f3a","epoch":8,"step":"detach-start|detached|mirrored|attach-start|attached|attach-unknown|parked|done","ids":["a@example.com"],"error":""}`
- 暂存目录 `auth/.staging/<id>.<时间>/`、迁入目录 `auth/.incoming/<id>/`：都是点开头，扫描天然跳过（N8）。

### 5.5 管理接口、管理页、配置项

都没有（内核阶段）。

### 5.6 测试清单

- **端口 owned**（internal/app/proxy_pool_cluster_test.go）：
  - 新账户、没有条目的账户启动 Worker、浏览器登录、Chrome 导入 adopt、重新平均、换 IP、端口段变化、坏 IP 自动换（目标与半数门槛），这 8 条路径都不越出 owned；
  - owned 为空时：已有账户申请返回 `fixedPauseNoPort` 而不 panic，对齐不写端口 0，adopt 不写端口 0；
  - `releasing` 的端口：已有条目照用，新账户不会分到；
  - 迁出后本机再也分不到那个端口；
  - `cluster == nil` 时，以上每条路径的结果与现有测试完全相同（直接复用现有用例，用表驱动各跑两遍）。
- **账户包**：
  - 往返后各文件 sha256 一致、权限 0600；
  - manifest 被篡改、文件 sha 不对、条目里有 `../x`、绝对路径、符号链接、超过大小上限时，全部拒绝且不留半个目录；
  - `with_cache` 开关正确。
- **登记表**：八个登记表各自往返一遍；导入到已有同一账户条目的登记表时按 epoch 新的覆盖；`quota_usage` 跨太平洋日时丢弃。
- **迁出**：
  - 有进行中租约时等它结束再迁，期间新请求不选它；
  - DrainTimeout 到期返回 Busy，账户恢复可调度，登记不残留；
  - 迁出过程中 Worker 排空、`ResetAll` 并发，迁出不会被它们解除（N3 的回归测试）；
  - 在“包已落盘、清理之前”注入崩溃，重放同一 epoch 返回同一个包，登记条目没丢（P0-6 回归）；
  - 日志 `账户已迁出 | 账户=… | 目标=…`，Worker 停止日志的起因写“迁出”。
- **迁入**：
  - epoch 更旧时拒绝；同一 epoch 重放算成功；
  - 先 `.incoming` 后 rename，rename 之前不会被扫描载入；
  - 固定条目来源为 cluster；owned 加上了 acquire 端口；
  - 扫描立即载入，各登记表条目都恢复。
- **认领对账**：对不上的移进 `runtime/cluster/stale/<id>.<epoch>/` 且不载入；缺的报告缺失；对上的保留。
- **入口守卫**：
  - 扫描钩子为 nil 时行为不变（金样）；
  - 返回 stage 时目录被移进 `.staging` 且没有载入；
  - 装配前预处理只在钩子不为 nil 时动目录；
  - 点开头的 `.staging`、`.incoming` 本来就不会被扫描（N8 锁定测试）。
- **跨实例顺序迁移**：同一个测试里先后起两个实例，用不同临时目录；先停 A 再起 B，避开包级单例 N12。A 迁出一个端口组，B 迁入；比较文件、登记表和固定条目；A 不再有这些账户，B 能载入。
- **journal**：每一步崩溃后 `Pending()` 能还原出未完成的迁移；文件被截断（最后一行写了一半）时忽略那一行。
- 金样：§4.2 的四层全部通过。

### 5.7 验收标准

- 门禁全过；现有三份金样与新的集群金样原样通过；
- `removeAccount` 重构前后，单个删除和批量删除的日志、固定表、登记表逐字节相同（用现有删除测试加一份删除路径对照测试）；
- 禁区检查为空。

### 5.8 风险与回滚

- **风险**：改的是固定分配的核心路径。所有改动都由 `pool.cluster != nil` 守门；现有约 5k 行 IP 池测试加三份金样兜底。
- **回滚**：revert 这一批提交即可。off 模式下不产生任何新文件，没有数据格式迁移。

### 5.9 工作量

4–5 人日：owned 与守卫加测试 2 天；账户包与八个登记表 1.5 天；迁出、迁入、对账、守卫和表 1.5 天。

---

## 6. C2 模式、节点身份与认领闸门（回环 HTTP，两个进程）

### 6.1 范围

1. 配置项 `CLUSTER_MODE`（off|controller|node）的读取、校验、热更新与“出错即停”。
2. 身份文件：节点 `runtime/cluster/node.json`，主控 `runtime/cluster/state.json`。
3. 节点生命周期：
   - 惰性启动：账户目录覆盖为 `runtime/cluster/empty-auth/`；
   - 认领前跳过 AUTO_START，`StartService` 返回 409；
   - 认领时对账，然后 `switchGeneration` 换上真实账户目录的实例，再按 AUTO_START 启动；
   - 运行中收到再次认领时只对差异。
   - 惰性实例就是 `newRuntimeManager` 装配的初始实例，不记 `manager.boot`（单机“启动时只装配一遍”只对集群关闭时的初始实例生效）；真实实例只由 `switchGeneration` 装配一次，`AUTO_START=true` 时由它直接启动，不依赖 `startService` 对 STOPPED 实例的重建。
4. 节点内部接口 `/internal/cluster/v1/*`：令牌鉴权，只在 node 模式注册。
5. 主控：
   - 首次进入 controller 时收编：本机全部账户登记为 owner=local、epoch=1，端口段全部登记为 local；
   - 主控入口守卫接上：新 ID 登记为本机，已归属节点的 ID 暂存（C4 才推送）；
   - 账户删除时同步删除归属记录；
   - 每次启动对账：已载入、但归属表没有的账户补登记为本机，所以手工改目录之后表会自愈。
   - C2 第一版主控不记 `manager.boot`，启动照旧装配两遍；但入口守卫、owned 端口（收编时整段归本机）与启动时的 `recoverIncoming` 仍要在 `newRuntimeManager` 装配初始实例之前就位：`AUTO_START=false` 时初始实例要服务很久，事后装上的守卫只作用于之后的目录扫描（cluster_entry_guard.go:66-72），不补做装配前预处理。以后要让主控也省掉这一遍：给 `bootGeneration` 加 gate 字段，复用条件加“工厂这次会选的 gate 与它相同”。
6. 节点模式下 `PUT /api/config` 拒绝改 `LISTEN_ADDR`、`PROXY_API_KEY`、`AISTUDIO_AUTH_STATES`（`CLUSTER_*` 本来就不在这个 DTO 里），也拒绝 `CreateAccount` 和 `ImportChromeAccounts`（C4 才开放）。
7. start.sh：`wait_ready` 和 `status` 认得惰性节点。
8. 文档：三份文档加 `CLUSTER_MODE`；docs/logging.md 加新日志行。

### 6.2 新增与修改的文件

| 包 | 文件 | 内容 |
|---|---|---|
| internal/config | cluster.go（新） | `ClusterSettings`、`loadClusterSettings`、`envValues`、校验、`ClusterKeys` |
| | config.go | `configKeys` 末尾追加 `CLUSTER_MODE`；`Config` 加 `Cluster ClusterSettings`；Load、save、configChecks、JSON 各加一行挂接 |
| internal/cluster | identity.go（新） | `NodeIdentity`、`ControllerState` 读写 |
| | proto.go（新） | `Claim`、`ClaimResult`、`NodeStatus`、`AttachManifest` 等 JSON 类型（主控和节点共用） |
| internal/app | cluster_mode.go（新） | `resolveClusterMode` |
| | cluster_node.go（新） | 节点侧：惰性、认领、`switchGeneration`、状态、内部接口实现 |
| | cluster_controller.go（新） | 主控侧：收编、守卫接入、`/api/cluster/summary`、`/api/cluster/settings` |
| | app.go | `runCommand` 解析模式（节点时设惰性覆盖、暂存 auth-files.json；集群模式下先就位守卫与 owned）后再调 `newRuntimeManager`；`runServer` 认领前跳过 `runAutoStart`；`rootHandler` 在 node 模式挂 `/internal/cluster/v1/` |
| | lifecycle.go | `startServiceWith` 开头、置 `intent.running` 之前加闸门（1 行，`StartService` 与 `autoStartService` 都经过它）；`newRuntimeManager` 只在集群模式关闭时记下 `boot`；`loadServiceConfig` 改用 `effectiveOverrides`；`effectiveOverrides`（N11）；`UpdateRuntimeConfig` 之后调用 `applyClusterConfig`；`DeleteAccount`、批量删除之后通知归属表（经 `removeAccountWith` 的钩子） |
| | hot_config.go | `manager.overrides.Apply` 改为 `manager.effectiveOverrides().Apply`（1 行） |
| | admin.go | `UpdateRuntimeConfig`：`CLUSTER_*` 进 keep 和 unset（N4）；节点模式下拒绝改节点专属键（约 15 行） |
| internal/api | cluster_internal.go（新） | 内部接口路由、令牌常量时间比较、回环来源检查 |
| | cluster_admin.go（新） | `clusterControl` 包装器（off 透传）与 `/api/cluster/summary`、`/api/cluster/settings` |
| | router.go | `control` 外面套一层 `clusterControl(config.Cluster, control)`（1 行） |
| 仓库根 | start.sh | `wait_ready` 的 STOPPED 分支认得“集群节点：等待主控分配”；`status_detail` 显示惰性 |
| 文档 | README.md、README_en.md、.env.example、docs/logging.md | 新增小节与键 |

### 6.3 关键类型与接口（签名草案）

```go
// internal/config/cluster.go
const (
	ClusterModeOff        = "off"
	ClusterModeController = "controller"
	ClusterModeNode       = "node"
)
// ClusterSettings 为多服务器设置（CLUSTER_*）；C2 只有 Mode，C3、C4 逐步加字段
type ClusterSettings struct {
	Mode string `json:"mode"` // 空值按 off
	// C3：BrowsersPerCore float64、BrowserMemGB float64、MemReserveGB float64、BrowserNice int
	// C4：LocalShare int、MigrateCache bool
}
func DefaultClusterSettings() ClusterSettings
func (s ClusterSettings) Normalized() ClusterSettings
func (s ClusterSettings) envValues() map[string]string
func loadClusterSettings(loader *envLoader, target *ClusterSettings) // 写错时记入无效项、按默认值（不是 fatal，由身份文件决定最终模式）
var ClusterConfigKeys = []string{"CLUSTER_MODE" /* C3、C4 追加 */}
```

```go
// internal/app/cluster_mode.go
type clusterMode int
const ( clusterOff clusterMode = iota; clusterController; clusterNode )

// clusterDecision 为启动时的模式判定（出错即停）
type clusterDecision struct {
	mode     clusterMode
	inert    bool     // node.json 存在但 .env 不是 node（或无效）：以惰性实例启动且永不自动认领，只告警
	warnings []string // 写进日志与 /api/cluster/summary
}
// resolveClusterMode：
//  - node.json 存在：CLUSTER_MODE=node → node；其余（off、controller、无效） → node 且 inert 永久（告警“节点身份存在但模式不是 node”）
//  - node.json 不存在：controller → controller；node → 惰性且永不认领（告警“缺少节点身份：请在主控重新装机或完成脱离集群”；
//    不退出进程，免得守护每分钟拉起、触发崩溃降频）；
//    无效值且 state.json 存在 → controller（记无效项）；无效值且没有 state.json → off（记无效项）；off → off
//  - controller 或 node 模式下 AISTUDIO_AUTH_STATES 必须是单个目录（N18），否则拒绝启动
func resolveClusterMode(cfg config.Config, workDir string) (clusterDecision, error)
```

```go
// internal/app/cluster_node.go
type clusterNode struct {
	identity  cluster.NodeIdentity // node.json：node_id、controller_id、node_token
	epochs    *cluster.EpochStore
	inertAuth string               // runtime/cluster/empty-auth（0700，空目录）
	realAuth  string               // .env 的 AISTUDIO_AUTH_STATES
	claimed   atomic.Bool
	assign    atomic.Pointer[cluster.Claim]
	mu        sync.Mutex           // 认领、迁入、迁出串行
}
// effectiveOverrides 返回命令行覆盖加集群惰性覆盖（N11：原子读取，不再无锁读字段）
func (manager *runtimeManager) effectiveOverrides() dataConfigOverrides
// switchGeneration 未认领 → 认领（只在 node 模式、未认领时调用）：持 startMu；清除惰性覆盖 → 放回暂存的 auth-files.json → 按最新 .env
// （effectiveOverrides）以节点内核为 gate 装配真实实例 → installGeneration 换上（同时清除 boot）→ 取消惰性实例生命周期 → 按 AUTO_START
// 置 intent.running 并直接启动这个新实例（同 startService 换上新实例之后的写法，lifecycle.go:284-298）→ 关闭惰性实例。
// 不得再经 StartService/autoStartService（真实实例会装配两遍）；持 startMu（不可重入）时也不得调用 startService
func (manager *runtimeManager) switchGeneration(ctx context.Context) error
// handleClaim 校验 controller_id 与协议主版本 → reconcileAssignment（C1，传进程级 IP 池：丢弃的没提交迁入与认领时移走的账户的固定条目
// 在里面释放）→ setClusterPorts → 未认领时 switchGeneration
func (manager *runtimeManager) handleClaim(ctx context.Context, claim cluster.Claim) (cluster.ClaimResult, error)
func (manager *runtimeManager) nodeStatus(ctx context.Context) (cluster.NodeStatus, error)
```

```go
// internal/api/cluster_internal.go
// ClusterNodeService 为节点内部接口需要的能力（app 实现；off、controller 模式不注册路由）
type ClusterNodeService interface {
	ClusterStatus(context.Context) (any, error)
	ClusterClaim(context.Context, json.RawMessage) (any, error)
	ClusterDetach(context.Context, json.RawMessage) (any, error)
	ClusterBundle(ctx context.Context, id string, epoch uint64) (io.ReadCloser, int64, error)
	ClusterAttach(ctx context.Context, body io.Reader) (any, error)
	ClusterStaged(ctx context.Context, action string, body json.RawMessage) (any, error)
	ClusterAuthUpdate(ctx context.Context, id string, body io.Reader) (any, error)
	ClusterOwner(context.Context, json.RawMessage) (any, error)
}
// ClusterInternalHandler 令牌用 X-Cluster-Token、subtle.ConstantTimeCompare；来源必须是回环（纵深防御，真正的防线是令牌）
func ClusterInternalHandler(service ClusterNodeService, token func() string) http.Handler
```

### 6.4 持久化格式

- 节点 `runtime/cluster/node.json`（0600，C3 起由主控经分发器从 stdin 写入；C2 的测试直接生成）：
  `{"version":1,"node_id":"n-7f3a","controller_id":"c-1b2e…","node_token":"<64 位十六进制>","created_at":"…"}`
- 主控 `runtime/cluster/state.json`（0600）：
  `{"version":1,"controller_id":"c-1b2e…","created_at":"…","adopted_at":"…","disabled_at":null,"nodes":{}}`（C3 起填 nodes）
- `runtime/cluster/empty-auth/`（0700，空）；`runtime/cluster/stale/`（0700，超过 7 天的子目录在启动和每天一次时清理）。

### 6.5 管理接口（全部在 `/api/` 下：sameOrigin → adminAccess（令牌或密码）→ controlPlane（no-store、8 MB 上限））

| 方法与路径 | 模式 | 请求 | 响应 |
|---|---|---|---|
| `GET /api/cluster/summary` | controller、node（off 时 404，与未注册路由相同） | — | controller：`{"mode":"controller","controller_id":"c-…","nodes":0,"local_accounts":2000,"warnings":[]}`；node：`{"mode":"node","node_id":"n-…","controller_id":"c-…","claimed":true,"inert_reason":""}` |
| `GET /api/cluster/settings` | controller | — | `{"mode":"controller"}`（C3、C4 逐步加字段） |
| `PUT /api/cluster/settings` | controller | `{"mode":"off"}` 等 | 200 新设置；有节点持有账户时，改 off 返回 409 `cluster_nodes_hold_accounts`；任何时候改成 node 都返回 409 `cluster_node_mode_managed` |

节点内部接口（`/internal/cluster/v1/`，POST/GET，`X-Cluster-Token`；JSON 见附录 A）：`status`、`claim`、`accounts/detach`、`accounts/bundle`（GET 流式取包）、`accounts/attach`、`accounts/staged/commit`、`accounts/staged/discard`、`accounts/auth-update`、`owner`。

### 6.6 管理页

C2 不改界面。节点自己的管理页（经 `ssh -L` 打开时）会看到：认领前启动按钮报 409，文案“集群节点：等待主控分配”。

### 6.7 配置项

| 键 | 默认 | 热更新 | 说明（同步写入 README.md、README_en.md、.env.example） |
|---|---|---|---|
| `CLUSTER_MODE` | `off` | 是，规则如下：off→controller：开启后立即收编并装上守卫（同时在 `mu` 内清除 `manager.boot`），行为与 off 相同直到加入节点；controller→off：有节点持有账户时拒绝保存，否则立即生效；→node 只能由主控装机写入；节点上改它不生效（以惰性实例运行并告警）。写错时由身份文件决定（见 `resolveClusterMode`） | .env.example 写成注释行 `# CLUSTER_MODE=off`，从没写过时管理页保存也不会写出这一行 |

### 6.8 测试清单

- 模式判定表驱动：node.json 有或无 × CLUSTER_MODE 取 off/controller/node/无效 × state.json 有或无，全部组合。
- **两个进程**（测试二进制自我重入的 helper 模式）：
  - 子进程在临时目录里按 node 模式起完整的管理器加 HTTP 监听，生成服务用假工厂，不联网，`WAA_BACKEND=go`；父进程扮主控，经回环 HTTP 调内部接口。依次验证：
  - 惰性启动：没有载入账户、`/health` 200、公开 API 回 503 `The service is currently unavailable.` 加 `X-Cluster-Retryable`、`StartService` 409、日志有“集群节点：等待主控分配”、没有“没有可用账户”；
  - 认领后换上真实实例并按 AUTO_START 启动；
  - 认领时本地有、但不归它的目录被移进 stale，而且全程不联系上游（假上游计数为 0）；
  - 子进程被 kill 再起，又回到惰性，重新认领后恢复；
  - 令牌错误时 401，常量时间比较；
  - controller_id 不对或协议主版本不对时拒绝。
- `PUT /api/config` 在节点上改 `listen_addr`、`proxy_api_key`、`auth_states` 返回 409；改全局字段正常。
- `.env` 保存（N4）：主控和节点保存其他设置后 `CLUSTER_MODE` 原样保留；off 用户的 `.env` 逐字节不变（§4.2 第 3 层）。
- 并发：认领与管理页保存设置、与停止服务并发，-race 不报。
- 主控收编：首次进入 controller 后 `accounts.json`、`ports.json` 完整；之后在 auth/ 手工加目录，扫描会补登记；删除账户后归属表跟着删。
- start.sh：用构建出的真实二进制以 node 模式（`WAA_BACKEND=go`）在临时目录跑 `START_WAIT=30 ./start.sh start`，几秒内返回 0 并提示等待主控分配，不调用 `account_diagnose`。这一项为集成测试，`-short` 时跳过。
- 节点日志里“运行时装配 | 1/3”恰好两次（惰性一次、`2/3 … 账户=0`；真实实例一次）；认领前 `StartService` 与 `autoStartService` 都返回 409，监督器不启动惰性实例；单机 `AUTO_START=true` 只装配一次、停止再启动照旧重建（cluster_off 金样不变）。

### 6.9 验收标准

- 门禁全过，四层金样全过；
- 在开发机上手工跑一遍：用一份手写的 node.json 起节点，用 curl 带令牌调用 claim，节点从惰性换成真实实例；
- 主控改成 controller 后跑一整天，行为与 off 相同（无节点时），账本与日志里没有新的 WARN。

### 6.10 风险与回滚

- **风险**：
  - 保存设置抹掉 `CLUSTER_MODE`（已有 N4 的测试）；
  - 认领闸门有缺陷时节点永远起不来（只影响集群用户）；
  - 惰性覆盖有竞态（已用 -race 测试覆盖）；
  - 与“启动时只装配一遍”的交互：惰性实例被误直接启动（节点以 0 个账户运行）、认领时真实实例装配两遍；靠“只在 off 时记 boot”、闸门位置与上面的两进程测试防住。
- **回滚**：
  - 主控：没有节点时把 `CLUSTER_MODE` 改回 off；
  - 代码：revert。`runtime/cluster/` 下的文件可以留着，off 模式不读它们，只在 `state.json` 存在时告警。

### 6.11 工作量

3–4 人日。

---

## 7. C3 SSH 通道、分发器、装机、状态、设置同步与节点查看

### 7.1 范围

1. **SSH**：
   - 主控 ed25519 密钥（OpenSSH 格式，0600）；
   - 主机指纹两步确认，加 known_hosts；
   - 每台节点 1 条控制连接，加 API 连接池（默认 2 条；单条在途通道超过 400 个时加开，上限 8 条）；
   - 每 10 s 发一次 `keepalive@openssh.com`，连续 3 次失败标 suspect；连接上连续 60 s 没有字节流动、而且保活也失败时才断开重连。
2. **分发器** `cluster-ctl`：bash 写，内嵌进二进制，装机时由 root 会话安装到 `/usr/local/lib/aistudio2api/`（root:root 0755）。
3. **装机**：第 0～11 步（第 12 步“分配”留到 C4），每步幂等，进度落盘；glibc 预检、程序包缓存、earlyoom、sysstat、专用用户、受限密钥、`.env` 与 node.json 写入、enable、start、接入、抽测代理、系统层面的指纹一致性检查（N15）。
4. **状态**：每 5 s 查询一次 `/internal/cluster/v1/status`。主机指标用 hoststat_linux.go 读 `/proc`。节点状态机：装机中、就绪（0 账户）、等待认领、运行、suspect、失联。
5. **容量与下发**：按容量公式把主控的各号池 Worker 上限按比例缩放后，经节点的 `PUT /api/config` 下发；浏览器 renice 值随认领下发，由节点进程每 30 s 扫一遍并调整。
6. **设置同步**（N20）：主控保存设置后，在 JSON 层合并，对每台节点执行“GET → 覆盖全局字段 → PUT”；需要重启的项在页面上提示，逐台点重启。
7. **节点查看**：顶栏下拉选“本机 / 某节点”。请求带 `X-Cluster-Node`（SSE 用 `?cluster_node=`），主控按白名单经隧道转发，换成节点的管理令牌，`GET /api/config` 在主控侧打码。
8. **服务器页签第一版**：节点表格、添加服务器向导、装机进度、重试装机、重启服务、删除（只限 0 账户的节点：stop、disable、wipe、revoke-self）、显示直连管理地址（显式 POST，加审计）。
9. **审计**：`runtime/cluster/audit.jsonl`。

### 7.2 新增与修改的文件

| 包 | 文件 | 内容 |
|---|---|---|
| go.mod | — | `golang.org/x/crypto v0.55.0` 从 indirect 挪到直接依赖，go.sum 不变（探针已验证） |
| internal/cluster | keys.go | 生成主控密钥、OpenSSH PEM、公钥行、指纹；目录 0700、文件 0600，启动时校验权限，不对时修正并 WARN |
| | hostkey.go | `ProbeHostKey`（只做密钥交换）、`knownhosts` 读写、变化检测 |
| | sshpool.go | 控制连接、API 连接池、`DialContext`、保活、suspect、重连 |
| | secret.go | `SecretBytes` |
| | redact.go | 输出打码 |
| | ctl.go | 分发器动词的客户端：参数正则、超时、stdin 上传 |
| | ctlscript/cluster-ctl.sh | 分发器脚本，`//go:embed` |
| | setup.go | root 装机脚本模板（`printf %q` 转义、`__ROOT` 前缀只供测试生成） |
| | provision.go | 装机状态机与 provision.json |
| | glibc.go | 用 `debug/elf` 分析本机二进制需要的最高 `GLIBC_x.y`，比对节点的 `ldd --version` |
| | program.go | 程序包（二进制、start.sh、tools/、.env.example）打 tar.gz，按 sha256 缓存在 `bundles/` |
| | status.go | 状态类型、陈旧度与滞回 |
| | hoststat_linux.go、hoststat_other.go | `/proc/stat`、`/proc/loadavg`、`/proc/meminfo`、statfs、本目录 Camoufox 进程数 |
| | capacity.go | 容量公式与 Worker 上限缩放 |
| | audit.go | 审计日志（5 MB 轮转） |
| internal/app | cluster_controller.go | 节点登记、装机编排、状态轮询、容量下发、设置同步、节点查看的转发器 |
| | cluster_node.go | renice 扫描（`unix.Setpriority`，只对本目录 `runtime/camoufox/` 下、父进程是自己的进程） |
| internal/api | cluster_admin.go | `/api/cluster/nodes*`、`settings/sync`、`reveal-admin` |
| | cluster_nodeview.go | 白名单矩阵、头部清洗、`GET /api/config` 打码、SSE 透传 |
| internal/config | cluster.go | 加 `CLUSTER_BROWSERS_PER_CORE`、`CLUSTER_BROWSER_MEM_GB`、`CLUSTER_MEM_RESERVE_GB`、`CLUSTER_BROWSER_NICE` |
| web/src | cluster.ts（新） | 类型与 API 客户端 |
| | i18n-cluster.ts（新） | 中英文文案；i18n.ts 里加两行展开 |
| | components/ServersPanel.vue（新） | 节点表、添加向导、进度、操作 |
| | components/NodeSelector.vue（新） | 顶栏节点下拉 |
| | App.vue | 导航项 `servers`（仅 controller 显示）、页签、下拉；节点视图下隐藏资料与家庭组页签 |
| | api.ts | `requestJSON`、`requestCommand` 读模块级的当前节点并加 `X-Cluster-Node`；`openAdminEvents` 带 `?cluster_node=` |
| 文档 | README.md、README_en.md、.env.example、docs/logging.md | 新键与“多服务器”小节（装机前提、受限密钥说明、残余风险） |

### 7.3 关键类型与接口（签名草案）

```go
// internal/cluster/secret.go
// SecretBytes 为只在内存里用一次的秘密（root 或 sudo 密码）：从请求体直接解码到自有切片，用完 Wipe 清零；
// String、MarshalJSON、LogValue、Format 都只输出 [redacted]
type SecretBytes struct{ b []byte }
func (s *SecretBytes) UnmarshalJSON(raw []byte) error // 只接受 JSON 字符串；在请求体缓冲上解引号到新切片
func (s *SecretBytes) Wipe()
func (s SecretBytes) String() string { return "[redacted]" }
func (s SecretBytes) LogValue() slog.Value
func (s SecretBytes) withString(fn func(string) error) error // 唯一出口：只交给 x/crypto/ssh 的认证回调
```

```go
// internal/cluster/hostkey.go
type HostKeyProbe struct {
	ID          string    // p-<随机>，10 分钟内有效
	Addr        string    // host:port（规范化）
	KeyType     string    // ssh-ed25519 等
	Fingerprint string    // SHA256:…
	Known       bool
	Changed     bool      // known_hosts 里有这台但指纹不同
	ExpiresAt   time.Time
}
// ProbeHostKey 只做密钥交换：HostKeyCallback 记下密钥后返回哨兵错误中止，不发送任何凭据（探针已验证 0 次认证尝试）
func ProbeHostKey(ctx context.Context, addr string, timeout time.Duration) (HostKeyProbe, ssh.PublicKey, error)
type KnownHosts struct{ /* runtime/cluster/known_hosts，0600 */ }
func (k *KnownHosts) Callback() ssh.HostKeyCallback // 指纹变化时拒绝（KeyError 且 Want 非空）
func (k *KnownHosts) Pin(addr string, key ssh.PublicKey) error
```

```go
// internal/cluster/sshpool.go
type NodeConn struct{ /* 控制连接 + API 连接池 */ }
type ConnOptions struct {
	Addr      string
	User      string          // 固定 aistudio
	Signer    ssh.Signer      // 主控私钥
	HostKeys  ssh.HostKeyCallback
	NodePort  int             // 节点 127.0.0.1 上的端口（permitopen 的目标）
	PoolMin   int             // 2
	PoolMax   int             // 8
	PerConnChannels int       // 400
}
func Dial(ctx context.Context, opts ConnOptions) (*NodeConn, error)
// Transport 返回经 API 连接池走 direct-tcpip 的 http.Transport：只用 HTTP/1.1，MaxIdleConnsPerHost 256
func (c *NodeConn) Transport() *http.Transport
// Exec 经控制连接执行分发器动词（会话由服务端的 command= 强制成分发器；动词与参数作为 SSH_ORIGINAL_COMMAND 传过去）
func (c *NodeConn) Exec(ctx context.Context, verb Verb, args []string, stdin io.Reader, stdout io.Writer) error
func (c *NodeConn) Suspect() bool
func (c *NodeConn) Close() error
```

```go
// internal/cluster/ctl.go
type Verb string
const (
	VerbStatus Verb = "status"; VerbStart = "start"; VerbStop = "stop"; VerbRestart = "restart"
	VerbEnable = "enable"; VerbDisable = "disable"; VerbInstallBundle = "install-bundle"; VerbRollback = "rollback"
	VerbWriteEnv = "write-env"; VerbWriteNodeJSON = "write-node-json"; VerbWriteLaunchEnv = "write-launch-env"
	VerbReadAdminToken = "read-admin-token"; VerbPullAccount = "pull-account"; VerbDisk = "disk"
	VerbCleanCache = "clean-cache"; VerbCheckDeps = "check-deps"; VerbWipe = "wipe"; VerbRevokeSelf = "revoke-self"
)
// ValidateArgs 主控侧先校验（分发器里同一套正则再校验一遍）：sha256 为 64 位小写十六进制；账户 ID 按现有规则且不含 / 与 ..；
// 主控 ID 为 ^c-[0-9a-f]{16}$
func ValidateArgs(verb Verb, args []string) error
```

```go
// internal/cluster/provision.go
type ProvisionRequest struct {
	ProbeID              string
	FingerprintConfirmed string      // 用户在页面确认的指纹（必须与探测结果一致）
	ExpectedFingerprint  string      // 可选：从云厂商控制台抄来的，填了就自动比对
	User                 string      // 默认 root；非 root 用 sudo（N19）
	Password             SecretBytes // 只在内存
	Name                 string
	InstallDir           string      // ^/[A-Za-z0-9._/-]+$，不含 ..；默认 /opt/aistudio2api
	CapacityOverride     int         // 0 为按公式
	AutoAssign           bool        // C3 只记下来，C4 起生效
	DisableRootPassword  bool        // 默认 false
	UFWControllerOnly    bool        // 默认 false
	PlaintextAck         bool        // 管理页不是 HTTPS 也不是回环访问时必须勾选
}
type ProvisionStep struct {
	Name     string    `json:"name"`     // probe、login、preflight、root-setup、verify-key、bundle、write-env、
	                                      // write-node-json、enable、start、connect、proxy-check、env-parity
	State    string    `json:"state"`    // pending | running | done | failed | skipped
	Started  time.Time `json:"started,omitzero"`
	Finished time.Time `json:"finished,omitzero"`
	Error    string    `json:"error,omitempty"`    // 只写类别加打码后的说明
	Output   []string  `json:"output,omitempty"`   // 打码后 stdout/stderr 末尾 200 行
	NeedRoot bool      `json:"need_root,omitempty"` // 重试这一步要重新输入密码
}
func (c *Controller) Provision(ctx context.Context, req ProvisionRequest) (nodeID string, err error) // 异步执行，返回 202
```

```go
// internal/cluster/capacity.go
type HostFacts struct{ CPUs int; MemTotalGB float64 }
// Capacity C = min(核数 × perCore, ⌊(内存GB × 0.85 − reserve) / perBrowser⌋)，不小于 0
func Capacity(h HostFacts, perCore, perBrowserGB, reserveGB float64) int
// ScaleWorkerLimits 把主控的各号池上限（WARM/MAX、ULTRA_*、PRO_*、EXTRA_*）按比例缩放到峰值总和 C−4，
// 保证 MAX ≥ WARM ≥ 0、各项至少 1（对应号池在主控上是 0 的保持 0），并通过 config 校验
func ScaleWorkerLimits(controller config.Config, capacity int, override int) map[string]int
```

### 7.4 持久化格式（主控 `runtime/cluster/`，目录 0700、文件 0600）

- `state.json`：补上 nodes 节点表：
  `"nodes":{"n-7f3a":{"name":"n1","host":"203.0.113.10","ssh_port":22,"user":"aistudio","install_dir":"/opt/aistudio2api","node_port":2048,"fingerprint":"SHA256:…","state":"ready","added_at":"…","capacity_override":0,"auto_assign":true,"arch":"x86_64","glibc":"2.35"}}`（不含任何秘密）
- `secrets/controller_ed25519`（OpenSSH PEM）、`secrets/controller_ed25519.pub`、`secrets/nodes/<id>.json`：`{"node_token":"…","api_key":"…","admin_token":"…"}`
- `known_hosts`（OpenSSH 格式）
- `nodes/<id>/provision.json`：`{"version":1,"steps":[ProvisionStep…],"updated":"…"}`
- `bundles/<sha256>.tar.gz`：程序包缓存，保留最近 3 个
- `audit.jsonl`：`{"at":"…","from":"198.51.100.7","action":"node.add|node.provision|node.retry|node.delete|node.reveal-admin|settings.sync|node.restart","node":"n-7f3a","result":"ok|error","code":""}`，不含秘密，超过 5 MB 轮转一份

节点 `runtime/cluster/node.json`（由 `write-node-json` 从 stdin 写入）；`.env`（由 `write-env` 从 stdin 写入，0600）；`run/watchdog.conf`（由 `write-launch-env` 写入，只允许 `LANG`、`LC_ALL`、`TZ` 三个键）。

### 7.5 管理接口

全部在 `/api/cluster/` 下，只在 controller 模式生效；鉴权同其他 `/api/`。

| 方法与路径 | 请求 | 响应 |
|---|---|---|
| `POST /api/cluster/nodes/probe` | `{"host":"203.0.113.10","ssh_port":22}` | `{"probe_id":"p-…","addr":"203.0.113.10:22","key_type":"ssh-ed25519","fingerprint":"SHA256:…","known":false,"changed":false,"expires_in":600}`；不发送任何凭据 |
| `POST /api/cluster/nodes` | `{"probe_id","fingerprint_confirmed","expected_fingerprint","user","password","name","install_dir","capacity_override","auto_assign","disable_root_password_login","ufw_controller_only","plaintext_ack"}` | 202 `{"node_id":"n-7f3a","state":"provisioning"}`。400：页面不是 HTTPS 也不是回环访问，又没勾 `plaintext_ack`；409：指纹不一致或探测已过期。密码不回显 |
| `GET /api/cluster/nodes` | — | `{"controller":{…本机一行…},"nodes":[{"id","name","host","state","version":{"sha256","revision","modified","match":true},"host_stats":{…},"accounts":{…},"capacity":48,"rtt_ms":12,"last_error":""}],"alerts":[…]}` |
| `GET /api/cluster/nodes/{id}` | — | 节点详情加 `provision.steps` |
| `POST /api/cluster/nodes/{id}/provision/retry` | `{"password":"…"}`（只在失败步骤 `need_root` 时需要） | 202 |
| `POST /api/cluster/nodes/{id}/restart` | — | 200；节点处于惰性时只重启进程 |
| `DELETE /api/cluster/nodes/{id}?wipe=1` | — | C3 只允许 0 账户的节点：stop → disable → wipe（可选，默认勾选）→ revoke-self → 删本地 secrets、known_hosts 条目和登记 → 审计；连不上时 `?force=1` 只删本地记录，并提示节点上仍有凭据 |
| `POST /api/cluster/nodes/{id}/reveal-admin` | — | `{"local_url":"http://127.0.0.1:2048/?admin_token=…","ssh_hint":"ssh -L 2048:127.0.0.1:2048 aistudio@…"}`；带 `Cache-Control: no-store`，写审计 |
| `GET /api/cluster/settings`、`PUT /api/cluster/settings` | `{"mode","browsers_per_core","browser_mem_gb","mem_reserve_gb","browser_nice"}` | 保存后立即重算各节点容量并下发 |
| `POST /api/cluster/settings/sync` | — | `{"nodes":[{"id","ok":true,"restart_required":false,"error":""}]}`（主控保存设置后也会自动触发一次） |
| `GET /api/events?cluster_node=<id>` | — | 节点事件流透传；本机的事件流里增加 `cluster` 类型事件（只在 controller 模式产生） |

节点查看的白名单矩阵（请求带 `X-Cluster-Node: <id>`；id 为 `local` 或缺省时不转发）：

| 类别 | 方法与路径 | 处理 |
|---|---|---|
| 只读 | GET `/api/status`、`/api/models`、`/api/accounts`、`/api/studio-keys`、`/api/onboarding`、`/api/cooldowns`、`/api/accounts/permission-denied`、`/api/requests`、`/api/requests/{id}/body`、`/api/usage`、`/api/usage/records`、`/api/usage/records.csv`、`/api/events`、`/api/debug/perf`、`/api/debug/duplicates`、`/api/debug/traces`、`/api/debug/traces/{name}`、`/api/debug/goroutines` | 放行 |
| 只读（打码） | GET `/api/config` | 主控侧打码：`proxy_api_key`、`active_proxy_api_key`、`proxy`、`proxy_pool.url` 里的凭据；其余字符串只要能解析成带 userinfo 的 URL，一律用 `config.RedactProxy` 打码 |
| 账户操作 | PUT `/api/accounts/{id}`；POST `/api/accounts/{id}/login`、`/api/accounts/{id}/verify`、`/api/accounts/bulk-enable`、`/api/accounts/permission-denied/clear`、`/api/accounts/org-disabled/clear`、`/api/accounts/proxy/follow-default`；PUT `/api/onboarding`；POST `/api/onboarding/queue-disabled`；POST `/api/requests/{id}/cancel`；DELETE `/api/logs`；POST `/api/egress/{id}/withdraw`、`/api/egress/{id}/resume`；POST `/api/proxy/test`、`/api/proxy/pool/check` | 放行 |
| IP 池 | POST `/api/proxy/pool/fixed/rebalance`、`/ports/{port}/reassign`、`/ports/{port}/restore`、`/auto/resume`、`/accounts/{id}/rotate` | 放行；节点只在 owned 里操作（C1） |
| Studio Key | POST `/api/studio-keys/fetch`、`/stop`、`/clear`；POST `/api/studio-keys/{id}/reveal`、`/export` | 放行；后两个保持 no-store |
| 控制 | POST `/api/control/start`、`/stop`、`/restart` | 放行；节点未认领时 start 返回 409 |
| 排查 | DELETE `/api/debug/traces` | 放行 |
| 只接受容量键 | PUT `/api/config` | 只接受各号池 WARM/MAX 与 `warm_startup_concurrency`，存为主控里这台的覆盖值再下发；带全局键返回 409“请在主控修改”；带节点专属键返回 409 |
| C4 才开放 | POST `/api/accounts`、POST/GET `/api/accounts/import/chrome`、DELETE `/api/accounts/{id}`、POST `/api/accounts/bulk-delete` | C3 返回 409 `cluster_feature_pending`；C4 改写成集群流程（§8.1） |
| 永不代理 | `/api/vault*`、`/api/cluster/*` | 始终由主控自己处理 |
| 其他 | 一切未列出的 | 404 |

转发时去掉浏览器的 `Cookie`、`Origin`、`Referer`、`Authorization`、`X-Admin-Token`，加上节点的管理令牌。响应头只透传 `Content-Type`、`Cache-Control`、`Content-Disposition`、`Retry-After`。

### 7.6 管理页

- **服务器页签**（只在 controller 模式显示）：
  - 节点表格的第一行是“本机”。状态显示装机中、就绪（0 个账户）、等待认领、运行、疑似失联、失联。
  - 各列：版本（与主控不一致时标红）、CPU%、负载/核、内存、磁盘、浏览器数/容量、账户数（Free/Pro/Ultra）、端口数、RTT、最近错误。
- **添加服务器向导**：
  1. 填 IP 和 SSH 端口，点“获取指纹”，显示 `ED25519 SHA256:…`，可填写“预期指纹”自动比对；
  2. 确认指纹后再填用户名（默认 root）和密码，以及选项：安装目录、名称、容量覆盖、“装完自动分配”（C3 显示为“C4 起生效”）、“装完关闭 root 密码登录”（默认不勾）、“防火墙只放行主控”（默认不勾）；
  3. 页面不是 HTTPS 也不是回环访问时，红字说明“密码会明文经过网络，建议先给 nginx 配 HTTPS 或用 ssh -L”，必须勾选确认才能提交；
  4. 进度页逐步显示，失败的步骤可以重试（需要时再次输入密码）。
- **顶栏“查看：本机 / n1 …”下拉**：
  - 选中节点时，日志、账户、冷却与请求、用量、模型、设置（只读，只能改容量）都显示那台的数据；
  - 资料与家庭组页签隐藏；
  - 试用面板标注“经主控分发，测的是整个集群”。
- **节点自己的管理页**（经 `ssh -L` 打开）顶部显示横幅：“本机是集群节点 n1，由主控管理；节点专属设置不可修改”。

### 7.7 配置项（主控的 `.env`；同步写进三份文档；全部可以热更新）

| 键 | 默认 | 范围 | 热更新语义 |
|---|---|---|---|
| `CLUSTER_BROWSERS_PER_CORE` | `3` | 1–16 | 保存后立即重算各节点的容量与 Worker 上限并下发 |
| `CLUSTER_BROWSER_MEM_GB` | `0.9` | 0.2–8 | 同上 |
| `CLUSTER_MEM_RESERVE_GB` | `6` | 0–64 | 同上 |
| `CLUSTER_BROWSER_NICE` | `5` | 0–19 | 立即下发；节点每 30 s 扫一遍。非 root 不能把已调低的优先级调回来，所以改小只对之后启动的浏览器生效（文档写明） |

写错时记入无效项并按默认值生效（不是 fatal）。凭据类的值不进无效项摘要。

### 7.8 测试清单

- **进程内 SSH 测试服务端**（x/crypto/ssh，模拟节点 sshd）：
  - 支持密码、键盘交互、公钥三种认证；
  - `exec` 请求按服务端的“强制命令”跑**真实的** cluster-ctl：用 bash，设好 `SSH_ORIGINAL_COMMAND`，在临时安装目录里执行，start.sh 换成只记录调用的桩；
  - `direct-tcpip` 只放行一个目标，模拟 permitopen。
- **指纹两步**：探测阶段服务端认证回调 0 次；确认之后才登录；指纹变化时拒绝连接，必须重新确认并输入密码；填了“预期指纹”但不一致时拒绝。
- **哨兵密码不落盘**：用哨兵串 `sentinel-PW-…` 走完整个装机流程，包括服务端故意把它回显进 stderr，再加一次认证失败和一次 NOPASSWD 的 sudo 场景（N19）。完了扫描临时目录下的所有文件（provision.json、audit.jsonl、日志、事件流、错误响应、`runtime/cluster/` 全树），哨兵串 0 次出现。
- **注入防护表**：安装目录里带 `;`、`$(`、反引号、`..`、换行、空格；账户 ID 带 `/`；名称带引号；指纹带换行；`.env` 的值带换行（config 写入器拒绝）。全部在发起 SSH 之前被拒绝；分发器侧对同样的输入再测一遍（直接用 bash 调用）。
- **分发器**：
  - 未知动词、多余参数、参数不合正则时退出码非 0，不执行任何东西；
  - `install-bundle` 的 sha 不对时拒绝；
  - 包里有 `../` 或绝对路径时拒绝；
  - 不会覆盖 `.env`、`auth/`、`runtime/`；旧版保留为 `.prev`；
  - `write-env` 用 umask 077、先写 tmp、chmod 600 再 mv；
  - `revoke-self` 只删带本主控注释的那一行。
- **root 装机脚本**：
  - 模板生成的单元测试：变量全部经过 `%q` 转义，没有拼接；
  - `bash -n` 语法检查；
  - 用 PATH 桩（apt-get、useradd、usermod、systemctl、locale-gen、sshd 都只记录调用）加 `__ROOT` 临时前缀跑一遍：命令序列和写出的文件内容与预期一致。earlyoom 那一行逐字节等于已验证的写法。
- **glibc**：动态的 `/bin/ls` 和用 `CGO_ENABLED=0` 现场编出的静态小程序各分析一次（没有 `/bin/ls` 时跳过），版本比较正确。
- **容量**：32 核/125 GB → 96；16/64 → 48；8/32 → 23；缩放之后通过 config 校验。
- **设置同步**：
  - 全局字段被覆盖、节点专属字段不动、容量字段按算出的值；
  - 主控上有、节点上没有的未知字段照样发过去（旧节点会忽略）；
  - 需要重启的项在结果里标出来。
- **节点查看**：
  - 矩阵里每条路径各测一次放行、改写或拒绝；
  - `GET /api/config` 结果里没有明文凭据；
  - Cookie 和 Origin 被去掉；
  - SSE 能透传、主控取消时上游也断开；
  - `/api/vault`、`/api/cluster` 从不转发。
- **API 连接池**：单条连接超过 400 个在途通道时加开；连接断了以后重连；suspect 节点不派新请求；大上传期间保活失败只标 suspect、不断开。
- **两进程端到端**：节点子进程加进程内 SSH 服务端转发，跑完装机第 5～10 步（程序包用测试二进制自己代替），节点进入“就绪（0 个账户）”，设置同步和节点查看都可用。

### 7.9 验收标准（含真机）

1. 自动化：门禁全过，四层金样全过。
2. 真机（一台新开的 Ubuntu 22.04，OpenSSH 8.9）：
   - 在页面上完成装机：除 Camoufox 下载外，15 分钟内节点就绪；
   - 在节点和主控上 grep 哨兵密码，0 命中；
   - 用主控私钥 `ssh aistudio@节点 'bash -c id'` 被分发器拒绝；
   - 转发到 127.0.0.1:2048 能用，转发到 127.0.0.1:22 被拒（administratively prohibited）；
   - `ls -l` 核对：私钥 0600，`secrets/` 0700，节点的 `.env`、`node.json` 0600；
   - `systemctl status earlyoom` 的启动日志里阈值为 8%/50%；`ps -eo comm` 核对 `Web Content`、`Isolated Web Co`、`camoufox-bin` 的进程名；
   - sysstat 开始记录（`sar -r` 有数据）；
   - 字体包和 `fc-list` 哈希与主控一致；
   - 用节点的“测试代理”抽测 3 个端口，都能通（用户名密码鉴权的代理）。
3. 删除这台节点后，节点上的 authorized_keys 里没有本主控的那一行，安装目录下的 auth、runtime、`.env` 都已删除。

### 7.10 风险与回滚

- **把用户锁在服务器外**：关闭 root 密码登录、ufw 两个选项默认不勾。勾选时先用 `sshd -t` 校验再 reload，ufw 只加放行主控 IP 的规则；装机不会重启 sshd。
- **apt 锁或镜像慢**：`DPkg::Lock::Timeout=600`；每步幂等，失败了可以重试。
- **秘密外泄**：有哨兵测试；输出先打码再存。
- **回滚**：
  - 删除节点（wipe 加 revoke-self）；
  - revert 代码；
  - 主控改回 off（这时还没有节点持有账户）。

### 7.11 工作量

5–6 人日：SSH 与指纹 1 天；分发器、root 脚本与装机状态机 2 天；状态、容量与设置同步 1 天；页签、向导与节点查看 1.5–2 天。

---

## 8. C4 请求转发、快速失败、分配与计划内迁移（集群可用）

### 8.1 范围

1. **转发**（只在 controller 模式；`api.Config.Cluster` 为 nil 时处理链与原来完全相同）：
   - 在公开处理链最里层，把 `s.withThoughtSignatureRestore(public)` 换成 `clusterDispatch`：选中本机就调原来的内层处理函数，选中远端就调 `clusterForward`。
   - 发往节点的请求：
     - 去掉 `?key=`、`Authorization`、`X-Goog-API-Key`、`X-API-Key`、`Api-Key`，换成 `X-API-Key: <节点 key>`；
     - 去掉 `Origin`、`Referer`、`Sec-Fetch-*`；
     - 按主控看到的地址设置 `X-Forwarded-Host`、`X-Forwarded-Proto`（复用 api/media_output.go:64 的 `requestOrigin`）；
     - 加 `X-Cluster-Hop: 1`、`X-Cluster-Token`、`X-Cluster-Request-ID`；
     - 路径原样保留（含 `/ultra`、`/pro`、`/trace` 前缀）。
   - 返回给客户端的响应：去掉 `Access-Control-*` 和所有 `X-Cluster-*`；**删除 `Trailer` 声明、不复制 `resp.Trailer`**；不用 `httputil.ReverseProxy`。
   - 流式按块转发，每块都 Flush；客户端断开时取消通道。
   - 请求体不超过 16 MB 时完整缓冲，可以重试，也能解析模型；超过 16 MB 时用 `MultiReader` 流式转发，只试一次。
   - WebSocket（`/v1/live`、`/v1/robotics/stream`）自己写 Upgrade 转发。
   - `/media/<名字>`：本机没有就查归属后转发。
   - `GET /v1/models`、`/v1beta/models`：本机与各节点目录的并集，按号池分别求，复用 aistudio/model_merge.go 的合并规则。节点目录经新的内部接口 `GET /internal/cluster/v1/models?pool=` 按摘要缓存。
2. **选节点**：
   - 硬过滤：状态 active、协议主版本一致、状态 30 s 内、没有被 (号池, 模型) 的 429 标成“到某时刻前不可用”、模型表里不是 `servable=false`（不在表里的模型当作能服务）；
   - 滞回：连续 2 次正常才恢复；suspect 的节点不派新请求；
   - 评分：`warm_free_est×4 + (1−在途/容量)×2 + (1−CPU)×2 − 失败率×3 − 陈旧秒数×0.1`；CPU 高于 97% 并且负载/核高于 2 时不派，除非没有别的选择；
   - 按评分加权随机抽两台，取分高的。
3. **主控快速失败**：
   - 全部节点都被硬过滤 → 503 `unavailablePublicError()`；
   - 合格节点全部不能服务、其中有冷却 → 429 `rateLimitPublicError()`，`Retry-After` 用 `retryAfterSeconds` 算（带抖动），消息末尾用 `retryHintMessage` 加重试提示，再加头 `X-AIStudio2API-Reason: local_cooling`；
   - 全部 parked → 按 `verifyParkedPublicError` 回 503；
   - 其余情况 → 503 `NoServingAccount` 文案；
   - 节点回 429 加 `Retry-After` 时，把这一 (节点, 号池, 模型) 标到那一刻前不可用。
   - 没有新增任何对外文案。
4. **重试**：
   - 只有文本生成（chat/completions、非 background 的 responses、messages、generateContent、streamGenerateContent），请求体已缓冲，而且“通道没建起来”或节点标了 `X-Cluster-Retryable` 时才换节点；最多再换 2 台，总时长不超过请求自己的期限；
   - 节点只给“还没联系上游”的错误标 `X-Cluster-Retryable`：惰性、service_stopped、capacity_busy、AllCoolingError、PrimaryQuotaError、NoServingAccount，以及 P2 的试探暂停；
   - 情况不明时回 503，不重试；视频、图片、`:predictLongRunning`、files、Interactions 后台任务、音频都不重试；
   - 节点回 401/403 一律改成 503 官方文案，换节点并告警“节点 n1 密钥不一致”。
5. **节点的模型表**（internal/app/cluster_servable.go）：
   - 复用 `computePrimarySupply`（primary_supply.go:155），统计“主用模型 + 近 15 分钟有请求的模型（最多 30 个）”在各号池的 warm、standby、cooling，每 30 s 一次；
   - 近期模型在 lifecycle.go 的 `RecordAccessLog` 里顺手记下；
   - `servable = warm + standby > 0`；冷却状态未知的账户算能服务；
   - `next_ready_at` 取冷却候选里最早到期的时间；
   - **P2 合入后**：试探暂停期内、而且没有已启动且不冷却的 Worker 时，算 `servable=false`，reason 为 `probe_paused`，`next_ready_at` 为暂停结束时刻（与节点自己“立即 429”的判断同源）。P2 的键是（请求号池，模型），不是账号的家分区：节点按自己的号池（默认地址、`/pro`、`/ultra`）换算成 P2 的键，读 `service.quotaProbe.gate.Snapshot()`（只读，同包可访问；状态 `paused` 的 `until` 为暂停结束）。
6. **亲和**（批 1a 还没有 trailer 回填）：
   - 资源类 ID（response、文件、视频、operation、媒体名）先查主控的 LRU 缓存（10 万条，按类型设 TTL）；
   - 没命中时并行问各节点 `POST /internal/cluster/v1/owner`，写进缓存；
   - 资源类必须回到归属节点，归属节点不可用时续接回 400、文件和视频回 503；
   - 思考签名是软亲和；账户迁移后节点回答“未找到”时清掉这条缓存再查一次。
7. **分配与计划内迁移**：
   - 分配器：
     - 单位：固定分配时按端口组；动态 IP、账户自带代理时按单个账户；
     - 目标份额与各台容量成正比，主控本机按 `CLUSTER_LOCAL_SHARE`；
     - 贪心：按 Ultra 数、Pro 数、总数降序，放进缺口最大的机器；
     - 节奏：同时最多迁 16 个账户、每分钟最多 200 个，同一组 30 分钟内不再挪，优先挪空闲组；
     - 再平衡只预览不自动执行；
     - 备用端口：每台 `max(2, 已分配端口数 × 2%)`。
   - 迁移状态机（主控）：每步先写 `journal.jsonl` 再执行，见 §8.3；
     - attach 结果未知时记 `attach-unknown`，确认之前不改投；
     - attach 明确失败时记 `parked`，放在镜像里，任何机器都不跑；
     - 主控崩溃重启后按 journal 恢复。
   - 入口守卫在主控上完整接上：
     - 新 ID 登记为 epoch=1，由分配器选机器：选中本机就提交载入，选中节点就打包 attach 过去；
     - 已归属节点 X 的 ID：把 `storage-state.json` 经 `accounts/auth-update` 推给 X（X 按现有重新上传规则处理），原目录移到 `runtime/cluster/forwarded/`，页面提示。
   - 节点查看的改写：
     - 节点上浏览器添加账户时写进 `.staging` 并返回 ID，主控查归属表：没有登记就让节点提交，已在别处就丢弃并返回与今天相同的 409（`errAccountExists` 语义）；
     - Chrome 导入只在主控执行；
     - 删除和批量删除：先转发给节点，成功后再从归属表删除。
   - 直连账号排除：没有代理、直连出口的账号默认留在主控，页面列出来，可以逐个确认后才迁（迁移等于换出口 IP）。
   - 主控本机份额 `CLUSTER_LOCAL_SHARE` 默认 0；节点容量不够时，剩下的账户留在主控，页面显示“本机仍有 N 个账户在等节点容量”。
   - 装机的“装完自动分配”这时生效（装机第 12 步）。

### 8.2 新增与修改的文件

| 包 | 文件 | 内容 |
|---|---|---|
| internal/api | cluster_forward.go（新） | `clusterDispatch`、`clusterForward`、头部改写、trailer 清洗、流式、WS、大请求体 |
| | cluster_fastfail.go（新） | 决定表（复用 official_errors.go 的函数，不新增文案） |
| | cluster_affinity.go（新） | 抽取资源 ID、LRU、兜底询问 |
| | router.go | 最里层的挂接（off 时为原函数，约 3 行）；`/media/` 在 controller 模式外包一层查归属 |
| internal/cluster | assign.go（新） | 分配器 |
| | migrate.go（新） | 迁移状态机、journal 恢复、节奏控制、镜像 |
| | selector.go（新） | 硬过滤、评分、滞回、两选一 |
| internal/app | cluster_servable.go（新） | 节点模型表（读 P2 状态） |
| | cluster_controller.go | 守卫完整版、分配与迁移编排、本机作为“节点”、`Models` 并集 |
| | lifecycle.go | `RecordAccessLog` 记近期模型（1 行）；`Models` 在 controller 模式下求并集（经 `manager.cluster`，off 时不变） |
| | admin.go | 节点模式下 `CreateAccount` 改为写暂存（C4 开放） |
| internal/config | cluster.go | 加 `CLUSTER_LOCAL_SHARE`、`CLUSTER_MIGRATE_CACHE` |
| web/src | components/AssignmentPanel.vue（新） | 端口组分布、“挪 N 个端口组”、预览与执行、迁移进度、停放和未知列表、直连账号 |
| | ServersPanel.vue、cluster.ts、i18n-cluster.ts | 对应扩充 |

### 8.3 关键类型与接口（签名草案）

```go
// internal/api/cluster_forward.go
// ClusterDispatcher 为主控分发需要的能力（app 实现；off 模式为 nil，处理链与原来相同）
type ClusterDispatcher interface {
	Active() bool                                                  // 当前是否 controller 模式（热切换）
	Pick(r *http.Request, intent DispatchIntent) (NodeChoice, *FastFail)
	Transport(node string) http.RoundTripper                       // 经 SSH API 连接池
	Rewrite(node string, header http.Header)                       // 换节点 key、加集群头
	Observe(node string, result ForwardResult)                     // 结果反馈：429 标记、失败率、401/403 告警
	Owner(ctx context.Context, kind string, id string) (string, bool)
}
type DispatchIntent struct {
	Pool        aistudio.PoolScope
	Model       string // 只解码 model、stream、previous_response_id、工具调用 ID；认不出时为空
	Retryable   bool   // 文本生成且请求体已缓冲
	Resource    string // 资源类亲和的 kind:id
	BodyBuffered bool
}
type NodeChoice struct{ Node string; Local bool }
type FastFail struct{ Status int; Kind string /* unavailable | cooling | parked | no_serving */; RetryAt time.Time; Pool aistudio.PoolScope; Model string }
func clusterDispatch(s *server, d ClusterDispatcher, inner http.Handler) http.Handler
```

```go
// internal/cluster/migrate.go
type MoveGroup struct {
	ID     string   // m-<随机>
	Group  string   // p10023 或 a:<账户 ID>
	From   string   // local 或节点 ID
	To     string
	Epoch  uint64
	IDs    []string
	Ports  []int
}
type Migrator struct{ /* journal、tables、节点连接、镜像目录、节奏器 */ }
// Run 依次：journal(detach-start) → 源端 detach → 拉包 → 镜像落盘 fsync（journal mirrored）→ 目标 attach（journal attached）→
// 更新 tables（assign_version+1）→ journal(done)。attach 超时或断线记 attach-unknown，只在目标明确回答“没有或 epoch 更小”时才改投
func (m *Migrator) Run(ctx context.Context, g MoveGroup) error
func (m *Migrator) Recover(ctx context.Context) error // 启动时按 journal.Pending() 逐个续做
```

### 8.4 持久化格式

- `runtime/cluster/mirror/<id>/<epoch>.tar.gz`（0600，目录 0700）：每个账户只保留最新的 epoch，按机密对待。
- `runtime/cluster/forwarded/<id>.<时间>/`：已转成认证更新的暂存目录，保留 7 天。
- `accounts.json` 里 `state` 用到 moving、attach-unknown、parked、staged。

### 8.5 管理接口（controller；鉴权同上）

| 方法与路径 | 请求 | 响应 |
|---|---|---|
| `GET /api/cluster/assignment` | — | `{"assign_version":42,"machines":[{"id":"local","target":0,"accounts":1800,"groups":450,"free":…,"pro":…,"ultra":…},{"id":"n-7f3a",…}],"direct":[{"id":"a@example.com"}],"parked":[],"attach_unknown":[],"waiting_capacity":120}` |
| `POST /api/cluster/assignment/preview` | `{"to":"n-7f3a","groups":30}` 或 `{"rebalance":true}` | `{"plan_id":"pl-…","moves":[{"group":"p10023","from":"local","to":"n-7f3a","accounts":4,"idle":true}],"accounts":120,"eta_seconds":60}` |
| `POST /api/cluster/assignment/apply` | `{"plan_id":"pl-…"}` | 202 `{"moves":30}`；进度经 `cluster` 事件推送 |
| `GET /api/cluster/migrations` | — | 进行中、未知、停放的迁移和最近 100 条完成记录 |
| `POST /api/cluster/accounts/{id}/allow-direct-migrate` | `{"confirm":true}` | 200；写审计 |
| `POST /api/cluster/migrations/{move}/place` | `{"to":"n-7f3a"}` | 把 parked 的组手动放到某台 |

### 8.6 配置项（主控；三份文档同步；可以热更新）

| 键 | 默认 | 热更新语义 |
|---|---|---|
| `CLUSTER_LOCAL_SHARE` | `0` | 主控本机的目标份额，占本机容量的百分比（0–100）。保存后分配器按节奏逐步调整，只生成计划；自动执行留到批 2，批 1a 在页面上提示“偏离目标 N%，点再平衡” |
| `CLUSTER_MIGRATE_CACHE` | `false` | 迁移时带上 camoufox-cache。下一次迁移起生效 |

### 8.7 测试清单

- **转发**（两个 httptest 假节点加假隧道，另有一套走进程内 SSH）：
  - SSE 逐块转发；客户端断开时上游也断开；
  - 只在建连失败或可重试时重试；视频等不重试；情况不明时回 503；
  - 401/403 改写成 503；
  - **客户端拿不到 `Trailer` 头和任何 trailer 值，也拿不到 `X-Cluster-*` 和账户 ID**；
  - 请求体超过 16 MB 只试一次；
  - WS 双向互通；
  - `/media` 按归属转发；
  - `X-Forwarded-*` 生成的媒体链接正确；
  - `?key=` 与各种密钥头都被替换。
- **快速失败**：
  - 全部冷却时 429 带 `Retry-After`（1 小时以内、有抖动）、消息带重试提示、带 `local_cooling` 头，节点请求计数为 0；
  - 全部被过滤时 503；全部 parked 时按 verifyParked 回 503；
  - 模型不在模型表里时照常转发；
  - 文案逐字等于 official_errors.go 里的常量，并检查不含 new-api 自动禁用渠道的关键词。
- **模型并集**：只有一个节点时，主控的 `/v1/models`、`/v1beta/models` 输出与节点逐字节相同；多个节点时求并集；号池规则版本变化时刷新。
- **迁移**：
  - 往返后文件与登记条目一致；
  - detach、attach 重放幂等；
  - `attach-unknown` 不改投；
  - **在每一步注入主控崩溃**（journal 写完、执行之前；执行完、journal 之前），重启后都能恢复。不变式检查器每 10 ms 扫描两边，任何时刻同一个 ID 最多只有一台载入；
  - 迁出的端口在本机再也分不出去。
- **入口守卫**：
  - 主控上新号落到节点，主控没有为它开浏览器（假浏览器启动计数为 0）；
  - 往主控 auth/ 拷一个已在节点上的账号，结果没有载入，转成了认证更新；
  - 节点视图里添加已存在的账号返回 409；
  - 删除先转发再改表。
- **分配器**：份额、贪心、节奏、30 分钟冷却、直连账号排除、非固定静态池拒绝（N13）。
- **两进程端到端**：一个主控加两个节点进程，SSH 走进程内服务端。挪 30% 端口组 → 请求被分发 → 把一台节点 kill 掉 → 它的请求在建连阶段失败，自动换到另一台（只限可重试的） → 节点重启后由认领恢复。

### 8.8 验收标准（含真机）

1. 自动化：门禁全过，四层金样全过。
2. 真机：
   1. 压测：单台节点 2000 个并发通道，失败为 0，或者开更多连接后解决；
   2. 挪 30% 端口组，然后观察 24 小时：被挪走的端口在主控固定表里的账户数一直是 0；节点的 owned 与 `ports.json` 一致；主控本机的 Worker 上限随之降低；
   3. 在主控添加新号，落到节点；往主控 auth/ 拷一个已在节点上的账号，没有载入，转成了认证更新；
   4. 运行 24 小时：
      - 主控 15 分钟负载/核小于 1，可用内存高于 30%；
      - 集群 429/504 的比例不高于单机基线；
      - new-api 没有收到任何 401/403；
      - 构造一个“已知全部冷却”的模型：主控直接回 429，节点的请求计数不变。

### 8.9 风险与回滚

- **风险**：
  - 转发层的缺陷直接影响 new-api；用金样、全量转发测试和先挪 10% 的灰度来压低风险。
  - 亲和兜底询问在主控重启后会带来短暂的额外延迟；批 1b 的 trailer 回填会消除它。
- **回滚**：
  - 运维层面：在页面上把全部端口组迁回本机。计划内迁移只要节点可达就能做，之后主控单机服务。
  - 代码层面：revert 前必须先把账户迁回本机，否则那些账户无人服务。

### 8.10 工作量

5–6 人日：转发、快速失败、重试与亲和 3 天；分配器、迁移与恢复 2 天；页面 1 天。

---

## 9. C5 运维闭环：单台手动更新与回滚、强制迁移、脱离与删除、验收

### 9.1 范围

1. **单台手动更新**：
   1. 节点标 draining，不派新请求；
   2. 等在途请求归零，最长 10 分钟；
   3. `install-bundle`（必要时先过 glibc 预检，或现场编一份 `CGO_ENABLED=0` 的节点包）；
   4. `restart`，节点以惰性实例起来；
   5. 认领；
   6. 版本一致、`/health` 正常后恢复派发；
   7. 5 分钟内起不来，就自动 `rollback` 到 `.prev` 并告警。
   - 页面上“全部更新到主控版本”是逐台确认执行。
2. **失联节点手动强制迁移**（2A 自动化之前的过渡）。放行条件二选一：
   - 主控能经 SSH 连上，确认进程已停（`cluster-ctl status` 和本目录的 Camoufox 都查不到），再用 `pull-account` 拉取节点磁盘上最新的账户文件；
   - 用户勾选“我确认这台已经关机或重装”，页面写明：如果它其实还活着，恢复联系前它会继续用这些账号的 Cookie。
   - 迁移来源：拉到了就用拉到的文件，否则用镜像里最后一次的包，并提示“可能需要重新登录一部分账号”。
   - 这台以后恢复联系时，认领会把已经迁走的账户移进 stale（C2 已实现）。
3. **脱离集群**：迁走全部账户 → 删 node.json → `write-env` 改 `CLUSTER_MODE=off` → 重启。节点连不上时只删主控记录。
4. **删除带账户的节点**：先迁走全部账户，再走 C3 的删除流程。
5. 节点排空与恢复按钮、容量覆盖界面。
6. **文档定稿**：docs/cluster.md（本计划附带的草稿）、README 两份的“多服务器”小节、docs/logging.md、docs/development.md 的目录与组件说明。

### 9.2 新增与修改的文件

- internal/cluster：update.go（新）、evacuate.go（新）
- internal/app：cluster_controller.go
- internal/api：cluster_admin.go
- web：ServersPanel.vue、cluster.ts、i18n-cluster.ts
- 文档

### 9.3 关键接口

```go
// internal/cluster/update.go
type UpdatePlan struct{ Node string; Bundle string /* sha256 */; DrainTimeout time.Duration; HealthTimeout time.Duration }
func (c *Controller) UpdateNode(ctx context.Context, plan UpdatePlan) error // 失败时自动回滚，审计里记 node.update / node.rollback

// internal/cluster/evacuate.go
type EvacuateMode int // EvacuateConfirmedStopped（SSH 确认进程已停）| EvacuateUserConfirmed（用户勾选确认）
func (c *Controller) ForceEvacuate(ctx context.Context, node string, mode EvacuateMode) (moved, parked []string, err error)
```

### 9.4 管理接口（controller）

| 方法与路径 | 请求 | 响应 |
|---|---|---|
| `POST /api/cluster/nodes/{id}/update` | — | 202；进度走 `cluster` 事件 |
| `POST /api/cluster/nodes/{id}/rollback` | — | 202 |
| `POST /api/cluster/nodes/{id}/drain`、`/resume` | — | 200 |
| `POST /api/cluster/nodes/{id}/force-evacuate` | `{"confirm_dead":true}`（只在失联时可用；SSH 能确认进程已停时可以不勾） | 202 `{"moved":N,"parked":M}`；写审计 |
| `POST /api/cluster/nodes/{id}/detach` | `{"wipe":true}` | 202 |
| `PUT /api/cluster/nodes/{id}/capacity` | `{"override":40}` | 200，立即下发 |

### 9.5 测试清单

- 更新：
  - 排空期间没有新请求；在途请求都完成；
  - 新包起不来时 5 分钟后自动回滚；
  - 回滚后版本回到旧值；
  - 更新过程中主控崩溃，重启后能从审计和节点状态判断出中断在哪一步并给出提示。
- 强制迁移：
  - SSH 确认已停时用拉到的文件迁移；
  - 用户勾选时用镜像迁移；
  - 节点“复活”后认领把这些账户移进 stale，而且不联系上游。
- 脱离集群：节点改成 off 后以单机运行；身份文件已删除；主控记录已删除。
- 两进程端到端：更新一台节点期间，其他节点照常服务，只有排空的那台没有新请求。

### 9.6 验收标准（真机）

1. 单台更新：除了排空的那台，请求没有失败；版本一致。
2. 把节点 reboot：它以惰性实例启动，认领后恢复；重启期间用强制迁移挪走的账户，它回来后没有运行，被移进了 stale。
3. 端到端运行 72 小时没有双跑：检查各台日志里同一个账户的 Worker 就绪记录，任何时刻只在一台出现。
4. 浏览器指纹人工比对（N15）：同一个测试账号在主控和节点上的检测结果一致，或者补装字体后一致。

### 9.7 风险与回滚

- 更新失败时自动回滚到 `.prev`。
- 强制迁移的“用户确认”分支有双跑风险：页面明示，审计记录。
- 回滚：revert 代码不影响已经迁好的账户，但更新和强制迁移的按钮会随之消失。

### 9.8 工作量

2–3 人日（另加真机验收）。

---

## 10. 安全专章

| 要求 | 做法 | 测试 |
|---|---|---|
| root 密码只在内存里用一次，装机后清零 | `SecretBytes` 从请求体直接解码（先把请求体读进自有缓冲，用 `json.Unmarshal` 解码，完成后把缓冲清零）；`withString` 是唯一出口，只交给 x/crypto/ssh 的认证回调；root 会话结束、另一条连接用密钥登录并跑通 `cluster-ctl status` 之后立即 `Wipe`；没有“取回密码”的接口；错误文案只写“认证失败”；`requestBody` 中间件只挂在公开 API 上（router.go:128），管理接口不记请求体。**说明边界**：Go 字符串不可清零，x/crypto/ssh 的密码报文会留副本，只能做到尽力而为（不落盘、不进日志、不进界面） | C3 的哨兵密码全树扫描（含故意回显、认证失败、NOPASSWD 场景） |
| 主控私钥 0600 | `secrets/` 0700、私钥 0600；启动时校验权限，不对就修正并写 WARN；页面只显示公钥和指纹，不提供导出；支持轮换（新公钥加到所有节点、验证通过后再删旧行） | 权限断言测试；真机 `ls -l` |
| SSH 主机指纹先确认 | 两步：探测（0 次认证，探针已验证）→ 用户核对（可以预填预期指纹自动比对）→ 才发密码；之后严格比对 known_hosts，指纹变了就拒绝连接，必须重新确认并输入密码 | 进程内 SSH 服务端测试 |
| 受限密钥 | `command="/usr/local/lib/aistudio2api/cluster-ctl",restrict,port-forwarding,permitopen="127.0.0.1:<端口>" ssh-ed25519 … aistudio2api-controller-<主控ID>`。装在 aistudio 用户下，**不装 root**；分发器归 root 所有，aistudio 改不了。aistudio 的 shell 必须是 `/bin/bash`（N6）。**边界写进文档**：主控私钥等于“以 aistudio 身份在所有节点上执行任意代码”（因为 `install-bundle` 能装任意二进制），拿不到 root | 测试服务端模拟；真机验收 OpenSSH 8.9 |
| 节点不开端口 | `LISTEN_ADDR=127.0.0.1:<端口>`（2048 被占用就换一个空闲的回环端口，permitopen 跟着改）；节点的 `PUT /api/config` 拒绝改它；node 模式监听在非回环地址时启动写 WARN 并在页面告警；ufw 选项默认不勾 | C2 的 409 测试；启动 WARN 测试 |
| 命令注入 | 主控**从不拼接远端 shell 命令**：日常操作只用分发器的固定动词，参数两边都用正则校验；root 会话只把内嵌的脚本模板经 stdin 交给 `bash -s`，变量只用 `printf %q` 转义后的、已过白名单的值；`.env` 用 config 包的写入器生成，值里有换行就拒绝；凭据永不出现在命令行参数里，都走 stdin | 注入表测试（主控和分发器两侧） |
| 输出打码 | 每一步的 stdout/stderr 末尾 200 行：先用已知秘密做精确替换（密码、节点令牌、API key、管理令牌、代理凭据，以及它们的 URL 编码形式），再做通用的 `user:pass@` 打码（`config.RedactProxy`），最后打码 `Authorization:`、`X-Admin-Token:`、`X-Cluster-Token:` 等头；然后才写 provision.json 和日志 | 打码单测；哨兵测试 |
| 节点查看不泄密 | 白名单；`GET /api/config` 在主控侧打码；节点管理令牌只在主控 secrets 里；显式取用需要 POST 加管理令牌，带 no-store 并写审计 | C3 矩阵测试 |
| 转发不泄密 | 不复制 trailer、删掉 `Trailer` 声明、剥掉 `X-Cluster-*`；节点 401/403 改写成 503 | C4 测试 |
| 镜像与备份 | `mirror/` 当作机密（0700/0600）；`report.sh` 不打包 `runtime/`（已核对 tools/report.sh）；每日状态打包放在批 2，默认不含 secrets | 权限测试 |

---

## 11. Ubuntu 22.04 装机的具体命令序列

### 11.1 预检（root 会话，只读）

```bash
uname -m                                   # 只支持与主控同架构（x86_64）
. /etc/os-release; echo "$ID $VERSION_ID"  # 期望 ubuntu 22.04（其他版本只警告）
nproc; grep -E 'MemTotal|MemAvailable' /proc/meminfo
df -P -k <安装目录的父目录>                # 门槛：10 GB + 计划账户数 × 主控实测的平均缓存（主控跑 ./start.sh disk 取得）
ldd --version | head -n1                   # glibc 版本，与主控二进制需要的最高 GLIBC_ 比较
timedatectl show -p NTPSynchronized --value
locale -a; fc-list | sort | sha256sum; dpkg-query -W -f='${Package}\n' 'fonts-*'
ss -ltnH 'sport = :2048'                   # 被占用就换一个空闲回环端口
sshd -T -C user=aistudio,host=<主控主机名>,addr=<主控IP> | grep -Ei \
  '^(allowtcpforwarding|disableforwarding|permitopen|authorizedkeysfile|pubkeyauthentication|allowusers|allowgroups|denyusers|denygroups|strictmodes) '
apt-cache policy earlyoom | grep -q Candidate   # universe 不可用就停下提示（N17）
command -v crontab && systemctl is-active cron
```

主控到节点的 RTT 和带宽由主控测：SSH 往返 10 次取中位数，超过 50 ms 警告；带宽经通道上传 20 MB 估算。

### 11.2 root 装机脚本

由主控从内嵌模板生成，经 stdin 交给 `bash -s`。变量都已校验、并用 `%q` 转义；下面写成具体值以便阅读。

```bash
set -euo pipefail
umask 022
INSTALL_DIR=/opt/aistudio2api
NODE_USER=aistudio
NODE_PORT=2048
CONTROLLER_ID=c-1b2e3f4a5b6c7d8e
CONTROLLER_IP=198.51.100.7
WANT_LOCALE=zh_CN.UTF-8                          # 主控的 LANG；节点 locale -a 里已有就跳过
EXTRA_FONTS=(fonts-noto-cjk)                     # 主控有、节点没有的字体包（^fonts-[a-z0-9][a-z0-9.+-]*$）
export DEBIAN_FRONTEND=noninteractive
APT=(apt-get -y -q -o DPkg::Lock::Timeout=600 -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold)
step() { printf '@@STEP %s\n' "$1"; }

step apt-update
"${APT[@]}" update

step apt-install
"${APT[@]}" install --no-install-recommends \
  ca-certificates curl tar gzip cron util-linux procps iproute2 locales fontconfig python3 sqlite3 earlyoom sysstat \
  libgtk-3-0 libasound2 libnss3 libdbus-glib-1-2 libxtst6 libxrandr2 libgbm1 libxkbcommon0 libpango-1.0-0 \
  libcairo2 libxcomposite1 libxdamage1 libxfixes3 fonts-liberation "${EXTRA_FONTS[@]}"
systemctl enable --now cron

step locale
if [[ -n "$WANT_LOCALE" ]] && ! locale -a | grep -qix "$(printf '%s' "$WANT_LOCALE" | sed 's/UTF-8/utf8/I')"; then
  locale-gen "$WANT_LOCALE"
fi

step earlyoom                                    # 已验证写法：不加内层引号，空格写成 .（N5）
cat >/etc/default/earlyoom <<'EOF'
EARLYOOM_ARGS="-m 8 -s 50 -r 3600 --prefer ^(Web.Content|camoufox-bin|Isolated.Web.Co)$ --avoid ^(aistudio2api|sshd|systemd|systemd-journal|nginx)$"
EOF
systemctl enable earlyoom
systemctl restart earlyoom

step sysstat
sed -i 's/^ENABLED=.*/ENABLED="true"/' /etc/default/sysstat
systemctl enable --now sysstat

step user                                        # 专用用户：bash 作 shell（强制命令要用），密码字段 *（N6）
id -u "$NODE_USER" >/dev/null 2>&1 || \
  useradd --system --user-group --home-dir "$INSTALL_DIR" --no-create-home --shell /bin/bash "$NODE_USER"
usermod -p '*' "$NODE_USER"
install -d -o "$NODE_USER" -g "$NODE_USER" -m 0750 "$INSTALL_DIR"
install -d -o "$NODE_USER" -g "$NODE_USER" -m 0700 "$INSTALL_DIR/.ssh"

step dispatcher                                  # 分发器归 root 所有，aistudio 改不了
install -d -o root -g root -m 0755 /usr/local/lib/aistudio2api
cat >/usr/local/lib/aistudio2api/cluster-ctl.new <<'CTL'
#（内嵌的 cluster-ctl.sh 原文，见附录 B）
CTL
install -o root -g root -m 0755 /usr/local/lib/aistudio2api/cluster-ctl.new /usr/local/lib/aistudio2api/cluster-ctl
rm -f /usr/local/lib/aistudio2api/cluster-ctl.new
printf 'INSTALL_DIR=%s\nNODE_PORT=%s\nCONTROLLER_ID=%s\nNODE_USER=%s\n' \
  "$INSTALL_DIR" "$NODE_PORT" "$CONTROLLER_ID" "$NODE_USER" >/usr/local/lib/aistudio2api/cluster-ctl.conf
chmod 0644 /usr/local/lib/aistudio2api/cluster-ctl.conf

step authorized-key                              # 同注释的行替换；AuthorizedKeysFile 非默认时用 sshd -T 的值
AK="$INSTALL_DIR/.ssh/authorized_keys"
KEYLINE='command="/usr/local/lib/aistudio2api/cluster-ctl",restrict,port-forwarding,permitopen="127.0.0.1:'"$NODE_PORT"'" ssh-ed25519 AAAA…（主控公钥） aistudio2api-controller-'"$CONTROLLER_ID"
touch "$AK"
{ grep -v " aistudio2api-controller-$CONTROLLER_ID\$" "$AK" || true; printf '%s\n' "$KEYLINE"; } >"$AK.new"
chown "$NODE_USER:$NODE_USER" "$AK.new"; chmod 0600 "$AK.new"; mv -f "$AK.new" "$AK"

# 以下两步只在用户勾选时生成（默认不勾）
step disable-root-password                       # 只写片段、先校验再 reload，不重启 sshd
printf 'PermitRootLogin prohibit-password\n' >/etc/ssh/sshd_config.d/60-aistudio2api.conf
sshd -t && systemctl reload ssh
step ufw-controller-only
ufw allow from "$CONTROLLER_IP" to any port 22 proto tcp
ufw status | grep -q 'Status: active' || echo '@@NOTE ufw 未启用，只添加了规则，未启用防火墙'

step done
```

### 11.3 之后的密钥会话（以 aistudio 身份，经分发器）

```text
cluster-ctl status                         # 新开一条连接用密钥登录，验证通过后立即清零内存里的密码
cluster-ctl install-bundle <sha256>        # stdin：程序包 tar.gz（二进制、start.sh、tools/、.env.example）
cluster-ctl write-env                      # stdin：config 写入器生成的 .env（CLUSTER_MODE=node、LISTEN_ADDR=127.0.0.1:2048、
                                           #   随机 PROXY_API_KEY、AUTO_START=true、REQUEST_BODY_LOG=false、全局设置含代理凭据、算好的 Worker 上限）
cluster-ctl write-node-json                # stdin：node.json
cluster-ctl write-launch-env               # stdin：LANG、TZ（与主控一致，写 run/watchdog.conf）
cluster-ctl read-admin-token               # 读一次 .admin-token 存进主控 secrets
cluster-ctl enable                         # = ./start.sh enable：写 aistudio 的 crontab（@reboot、每小时轮转、每分钟守护）
cluster-ctl start                          # = ./start.sh start：惰性实例；首次运行从 GitHub 下载固定版本 Camoufox 并校验 SHA
cluster-ctl check-deps                     # ldd 检查 Camoufox 系统库
```

### 11.4 自启与守护：选 `start.sh enable`（cron），不选 systemd

| 维度 | start.sh enable（选定） | systemd 单元 |
|---|---|---|
| 权限 | 写 aistudio 自己的 crontab，之后**不需要 root**，主控不持有 root 凭据也能 enable、disable | 装和改单元都要 root；日后调整就要再要一次 root 密码 |
| 一致性 | 与主控完全一致：status、report、diag、守护日志、崩溃降频、环境漂移提示都现成 | 要重写一套，与 start.sh 的守护语义重复 |
| 批 2 衔接 | 设计里的 `fence_kill` 本来就写在 start.sh 的守护里（§5.4） | 要另做 |
| 代价 | cron 粒度 1 分钟、`@reboot` 后等 20 s；cron 必须在运行（装机时 `systemctl enable --now cron`，预检确认） | — |
| fd 上限 | start.sh 拉起时把软上限提到硬上限（start.sh:507） | — |

sshd 的 fd 上限（ssh.service 默认软限制 1024）不改 sshd 配置，靠 API 连接池多开连接解决（每条连接是一个独立的 sshd 子进程）。C4 真机压测 2000 个通道。

---

## 附录 A　节点内部接口（`/internal/cluster/v1/`；只在 node 模式注册；`X-Cluster-Token`；来源须为回环）

> C3 之后有的是 `status`、`claim`（主控还不调用）与 `node-settings`。`NodeStatus` 在 C3 加了 `host`、`accounts`（`total`、`ready`、`pro`、`ultra` 四项，没有下面示例里的 `free`）、`workers`、`inflight`、`browser_nice`、`listen_loopback` 与 `ports` 里的 `report_seq`、`excluded_new`、`auto_moves`（后两个每条带 `seq`），`status` 的请求加了 `ack_seq`；`models` 到 C4。

> C2 实际有的只是 `status`（GET 与 POST）与 `claim`，下表“子批次”一列按 C2 的结果改过（迁出、取包、迁入与暂存、认证更新、`owner` 都在 C4）；字段以 [protocol.md](protocol.md) 的“多服务器：管理接口与节点内部接口”为准（例如认领的回答另有 `assign_digest`、`ahead`、`recovered`、`discarded`、`unowned`，C2 的 NodeStatus 只有 `node_id`、`cluster_proto`、`version`、`state`、`inert_reason`、`service`、`assign_version`、`assign_digest`、`ports`（`owned`、`releasing`、`counts`）、`staged`、`time`、`boot_ms`）。

| 方法 | 路径 | 子批次 | 请求 | 响应 |
|---|---|---|---|---|
| GET、POST | `/status` | C2 | POST 可带 `{"controller_id":"c-…","cluster_proto":"1.0"}`（可选） | NodeStatus（见下） |
| POST | `/claim` | C2 | `{"controller_id","cluster_proto":"1.0","assign_version":42,"accounts":[{"id":"a@example.com","epoch":8}],"owned_ports":[10023],"spare_ports":[10500],"browser_nice":5,"settings_digest":"sha256:…"}` | `{"node_id","state":"claimed","kept":[…],"staled":[{"id","local_epoch":7}],"missing":[…],"staged":[{"id","at"}],"assign_version":42}` |
| POST | `/accounts/detach` | C4（内核 C1；原计划 C2） | `{"move_id","epoch":9,"ids":[…],"release_ports":[10023],"drain_timeout_ms":600000,"target":"n-2","with_cache":false}` | `{"epoch":9,"detached":[{"id","sha256","size"}],"busy":[],"missing":[]}` |
| GET | `/accounts/bundle?id=&epoch=` | C4（原计划 C2） | — | `application/gzip` 流（包已落盘，可重放） |
| POST | `/accounts/attach` | C4（原计划 C2） | `application/x-tar` 流：先 `attach.json` `{"move_id","epoch":9,"acquire_ports":[10023],"accounts":[…],"source":"local"}`，再逐个 `bundles/<id>.tar.gz` | `{"attached":[…],"already":[…],"rejected":[{"id","reason":"epoch_older|bad_bundle|disk_full"}]}` |
| POST | `/accounts/staged/commit`、`/accounts/staged/discard` | C4（原计划 C2） | `{"ids":[…],"epoch":1}` | `{"done":[…]}` |
| POST | `/accounts/auth-update?id=` | C4（原计划 C2） | `application/x-tar`（只含 storage-state.json） | `{"queued":true}` |
| POST | `/owner` | C4（原计划 C2） | `{"kind":"response|file|video|operation|media","ids":[…]}` | `{"owned":[…]}` |
| POST | `/node-settings` | C3 | `{"browser_nice":5}`（原计划另带 `capacity`；容量改走设置同步） | `{"applied":true,"browser_nice":5}` |
| GET | `/models?pool=` | C4 | — | 该号池的模型目录加 `digest` |

`accounts/detach` 的 `missing` 为号池里没有、本机磁盘上也没有（账户目录与这个 epoch 的包都没有）的账户，节点同时删掉它在本机 epoch 表里的 active 记录；本机 epoch 表仍是 active、账户目录还在（载入失败）的不报 missing，按号池外迁出（C1 的 `detachUnloaded`）。

NodeStatus（C2 起，逐批补字段）：

```json
{"node_id":"n-7f3a","cluster_proto":"1.0",
 "version":{"sha256":"…","revision":"…","modified":false},
 "state":"inert|claimed","service":"RUNNING","assign_version":42,"assign_digest":"sha256:…",
 "host":{"cpus":16,"load1":3.2,"cpu_busy":0.71,"mem_total_mb":64000,"mem_avail_mb":20000,"disk_free_mb":80000,"camoufox_procs":180},
 "accounts":{"total":420,"ready":400,"free":200,"pro":150,"ultra":70},
 "workers":{"warm":40,"busy":12,"limit":44},"inflight":12,
 "models":[{"pool":"ultra","model":"…","servable":true,"reason":"ok","warm_free":3,"standby":20,"cooling":5,"next_ready_at":null}],
 "ports":{"owned":[10023],"counts":{"10023":4},"excluded_new":[{"port":10031,"at":"…"}],"auto_moves":[{"account":"a@example.com","from":10031,"to":10040}]},
 "staged":[{"id":"b@example.com","at":"…"}],
 "time":"…","boot_ms":123456789}
```

## 附录 B　分发器 `cluster-ctl`（bash；`set -euo pipefail`；不用 eval；参数正则；所有路径来自 root 所有的 cluster-ctl.conf）

> C3 已实现（`internal/cluster/fleet/ctlscript/cluster-ctl.sh`），命令、格式与退出码以 [protocol.md](protocol.md) 的“节点上的分发器 cluster-ctl（C3）”为准。与下表不同的：没有 `pull-account`（C5）；程序包不收 `VERSION`；`write-node-json` 的上限为 64 KB、`write-launch-env` 为 4 KB；`check-deps` 另输出与主控比对的环境；`wipe` 另删 `run/` 与 `.admin-token`；`start` 一族以 cron 那样的环境在自己的会话里跑 `start.sh`，不带进分发器与 SSH 会话的语言变量。

| 动词 | 参数与正则 | 行为 |
|---|---|---|
| `status` | — | JSON：pid、是否存活、二进制 sha256、`/health`、node.json 是否存在、本目录 Camoufox 进程数 |
| `start`、`stop`、`restart`、`enable`、`disable`、`disk`、`clean-cache` | — | 以 aistudio 身份在安装目录执行对应的 `./start.sh <动词>` |
| `install-bundle` | `^[0-9a-f]{64}$` | stdin 收包（上限 512 MB）到临时文件 → sha 比对 → 解到 staging（只允许二进制、start.sh、tools/*.sh、tools/*.py、.env.example、VERSION；拒绝 `..`、绝对路径、链接）→ 当前版本改名为 `.prev` → 原子换入 |
| `rollback` | — | `.prev` 换回 |
| `write-env`、`write-node-json`、`write-launch-env` | — | stdin（上限 256 KB）→ umask 077 → tmp → chmod 600 → mv；write-launch-env 只接受 `LANG`、`LC_ALL`、`TZ` 三个键，值按正则校验 |
| `read-admin-token` | — | 输出 `.admin-token`（只这一个文件） |
| `pull-account` | 账户 ID 正则，不含 `/` 与 `..` | 把 `auth/<id>/` 打成 tar 输出到 stdout（C5 强制迁移用） |
| `check-deps` | — | ldd 检查 `runtime/camoufox/camoufox-bin` 与 `libxul.so` |
| `wipe` | — | 删除安装目录下的 `auth/`、`runtime/`、`.env`、`logs/`（不动 `.ssh/`） |
| `revoke-self` | `^c-[0-9a-f]{16}$` | 只删 authorized_keys 里注释为 `aistudio2api-controller-<ID>` 的行 |
| 其他任何输入 | — | 退出码 64，写一行到 stderr，什么也不执行 |

## 附录 C　新增日志行（写进 docs/logging.md）

- `集群节点：等待主控分配 | 节点=n-7f3a`（INFO，节点惰性启动；start.sh 认这一行）
- `集群节点：已认领 | 账户=N | 端口=M | 分配版本=V`
- `集群节点：节点身份存在但模式不是 node，已保持惰性 | CLUSTER_MODE=…`（WARN）
- `账户已迁出 | 账户=… | 目标=…`；`账户已迁入 | 账户=… | 来源=… | epoch=…`
- `集群：账户目录未分配给本机，已暂存 | 账户=… | 目录=auth/.staging/…`（WARN）
- `集群：认领时移走不属于本机的账户 | 账户=… | 本地 epoch=… | 移到=runtime/cluster/stale/…`（WARN）
- `集群：节点 n1 疑似失联 | 保活连续 3 次失败`、`集群：节点 n1 密钥不一致，已改写为 503`（WARN）
- WAA Worker 停止日志里的 `起因=迁出`
