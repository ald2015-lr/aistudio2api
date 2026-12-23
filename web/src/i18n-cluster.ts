// 多服务器页面的文字（C3 提交 9）：服务器页、添加服务器向导、节点查看与横幅。i18n.ts 把两份各展开进中文与英文表（其他语言照旧按英文
// 显示）；键的前缀为 cluster.、servers.、nodeView. 与 nav.servers。英文表按中文表的键定类型，少一个就编译不过；占位符是否一致见
// i18n-cluster.test.ts

export const clusterZhCN = {
  'nav.servers': '服务器',

  // 派生状态（规格 §0.8）
  'cluster.state.deleting': '删除中',
  'cluster.state.provisioning': '装机中',
  'cluster.state.provision_failed': '装机失败',
  'cluster.state.provisionFailedStep': '装机失败（第 {step} 步）',
  'cluster.state.host_key_changed': '主机密钥变了',
  'cluster.state.key_refused': '主控密钥被拒绝',
  'cluster.state.restarting': '重启中',
  'cluster.state.connecting': '连接中',
  'cluster.state.lost': '失联',
  'cluster.state.suspect': '疑似失联',
  'cluster.state.incompatible': '协议不兼容',
  'cluster.state.inert': '惰性',
  'cluster.state.running': '运行',
  'cluster.state.waiting_claim': '等待认领',
  'cluster.state.ready': '就绪',
  'cluster.state.readyCount': '就绪（{count} 个账户）',
  'cluster.state.unknown': '未知',

  // 装机的 16 步
  'cluster.step.probe': '确认主机密钥',
  'cluster.step.login': '用密码登录',
  'cluster.step.preflight': '预检',
  'cluster.step.root-setup': 'root 装机脚本',
  'cluster.step.verify-key': '用主控密钥连接',
  'cluster.step.bundle': '上传程序',
  'cluster.step.write-env': '写节点的 .env',
  'cluster.step.write-node-json': '写节点身份',
  'cluster.step.write-launch-env': '写启动环境',
  'cluster.step.enable': '装 cron 守护',
  'cluster.step.start': '启动（第一次会下载 Camoufox）',
  'cluster.step.check-deps': '检查依赖',
  'cluster.step.read-admin-token': '读管理令牌',
  'cluster.step.connect': '连上并查询状态',
  'cluster.step.proxy-check': '抽测代理',
  'cluster.step.env-parity': '比对与主控的环境',
  'cluster.stepState.pending': '还没开始',
  'cluster.stepState.running': '进行中',
  'cluster.stepState.done': '完成',
  'cluster.stepState.failed': '失败',
  'cluster.stepState.skipped': '跳过',
  'cluster.steps.output': '输出（{count} 行，已打码）',
  'cluster.steps.needRoot': '要 root',
  'cluster.steps.empty': '还没有装机进度',

  // 告警（中文界面用服务端的说明，更具体；这里给其他语言与没有说明时用）
  'cluster.alert.controller_warning': '主控有需要处理的提示',
  'cluster.alert.host_key_changed': '节点的主机密钥与登记的不同，已拒绝连接',
  'cluster.alert.key_refused': '节点拒绝了主控密钥',
  'cluster.alert.clock_skew': '节点时钟有偏差',
  'cluster.alert.clock_skew_no_assign': '节点时钟偏差超过 30 秒，不分配账户',
  'cluster.alert.version_mismatch': '节点运行的程序与下发的不同',
  'cluster.alert.controller_newer': '主控程序已更新，节点还是装机时的版本',
  'cluster.alert.proto_mismatch': '节点的协议主版本不同，不再对接',
  'cluster.alert.node_inert': '节点处于惰性，不能接管账户',
  'cluster.alert.listen_not_loopback': '节点的管理监听不在回环地址',
  'cluster.alert.capacity_too_small': '节点容量太小',
  'cluster.alert.env_parity': '节点与主控的环境有不同',
  'cluster.alert.node_too_old': '节点程序太旧，状态里没有机器指标',
  'cluster.alert.provision_incomplete': '装机未完成',
  'cluster.alert.node_bad_status': '节点的状态不合规，已忽略',
  'cluster.alert.fingerprint_unverified': '添加时没有核对主机密钥的指纹',
  'cluster.alert.other_controller_removed': '装机时删掉了另一个主控的密钥',

  // 接口错误（同上：中文界面优先用服务端的说明）
  'cluster.err.cluster_node_input': '填写的内容不对',
  'cluster.err.cluster_plaintext_ack_required':
    '管理页不是经 HTTPS 或本机打开的：密码会明文经过网络，请勾选确认后再提交',
  'cluster.err.cluster_node_unknown': '集群：没有这个节点',
  'cluster.err.cluster_node_view_unsupported': '集群：查看节点时不支持这个接口',
  'cluster.err.cluster_probe_expired': '指纹已过期或不存在，请重新获取指纹',
  'cluster.err.cluster_probe_failed': '获取主机密钥失败',
  'cluster.err.cluster_fingerprint_mismatch': '确认的指纹与获取到的不一致，请重新获取',
  'cluster.err.cluster_expected_fingerprint_mismatch':
    '获取到的指纹与填写的预期指纹不一致，可能连到了别的机器',
  'cluster.err.cluster_fingerprint_unverified':
    '没有填写预期指纹：请从服务商控制台核对后填写，或勾选“无法核对指纹，接受风险”',
  'cluster.err.cluster_expected_fingerprint_required':
    '主机密钥变了：要粘贴从服务商控制台看到的指纹才能重新确认',
  'cluster.err.cluster_probe_wrong_host': '获取的指纹不是这台节点的地址，请对这台节点重新获取',
  'cluster.err.cluster_target_local': '不能把主控自己添加为节点',
  'cluster.err.cluster_mode_invalid_in_file':
    '.env 里的 CLUSTER_MODE 写错了：请同时选择模式一起保存，或先改正 .env',
  'cluster.err.cluster_node_exists': '这台服务器已经添加过',
  'cluster.err.cluster_node_busy': '集群：节点上有别的操作在进行，稍后再试',
  'cluster.err.cluster_password_required': '这一步要用 root 密码，请重新输入',
  'cluster.err.cluster_retry_not_failed': '这台节点没有失败的装机步骤',
  'cluster.err.cluster_host_key_changed': '节点的主机密钥变了：请重新获取并核对指纹',
  'cluster.err.cluster_node_not_ready': '节点还没有装好',
  'cluster.err.cluster_node_has_accounts': '节点上还有账户，C3 只能删除没有账户的节点',
  'cluster.err.cluster_node_accounts_unknown':
    '查不到节点上的账户数：等节点回答了状态再删，或保留节点上的数据、强制删除',
  'cluster.err.cluster_setting_from_environment': '这一项由进程环境变量设置，要在启动环境里修改',
  'cluster.err.cluster_feature_pending': '集群：这个操作在之后的版本开放（节点上的账户由主控分配）',
  'cluster.err.cluster_node_view_readonly':
    '集群：节点的设置由主控同步，请在本机修改；容量在服务器页修改',
  'cluster.err.cluster_key_failed': '集群：生成主控密钥失败',
  'cluster.err.cluster_node_auth': '集群：节点的管理令牌不符，已重新读取，请重试',
  'cluster.err.cluster_node_bad_gateway': '集群：节点没有回应',
  'cluster.err.cluster_node_unreachable': '集群：节点现在连不上',
  'cluster.err.cluster_fleet_unavailable': '集群：节点管理正在启动或停止，稍后再试',
  'cluster.err.cluster_internal': '集群：主控本机的文件或网络信息读写失败',
  'cluster.err.cluster_off': '集群模式没有开启',
  'cluster.err.cluster_mode_from_environment':
    'CLUSTER_MODE 由进程环境变量设置，要在启动环境里修改',
  'cluster.err.cluster_node_mode_managed': '节点模式只能由主控装机写入',
  'cluster.err.cluster_nodes_hold_accounts': '还有节点持有账户，不能关闭主控模式',

  // 不能继续的原因（向导按钮旁边）
  'cluster.block.host': '主机地址只能是 IP 地址或域名',
  'cluster.block.port': 'SSH 端口必须是 1 到 65535',
  'cluster.block.probe': '请先获取指纹',
  'cluster.block.exists': '这个地址已经添加为节点',
  'cluster.block.expectedFormat': '指纹应为 SHA256: 加 43 个字符（ssh-keygen -lf 显示的写法）',
  'cluster.block.expectedMismatch': '与获取到的指纹不一致：可能连到了别的机器，不要继续',
  'cluster.block.expectedRequired': '请粘贴从服务商控制台看到的指纹',
  'cluster.block.unverified': '请填写预期指纹，或勾选“无法核对指纹，接受风险”',
  'cluster.block.user': '登录用户名只能用小写字母、数字、_ 与 -（至多 32 个字符）',
  'cluster.block.password': '请输入密码',
  'cluster.block.installDir':
    '安装目录只能在 /opt、/srv、/data 或 /www/wwwroot 下面，只能用字母、数字与 ._/-，不能含 . 或 .. 段',
  'cluster.block.name': '名称只能用汉字、字母、数字与 ._-，1 到 32 个字符',
  'cluster.block.nameTaken': '名称与已有的节点重复',
  'cluster.block.capacity': '容量覆盖值必须是 0 到 512 的整数',
  'cluster.block.plaintext': '请勾选“我知道密码会明文经过网络”',

  // 服务器页
  'servers.title': '服务器',
  'servers.subtitle': '主控 {id} · {count} 台节点',
  'servers.add': '添加服务器',
  'servers.empty':
    '还没有节点。点“添加服务器”，主控会经 SSH 把一台新的 Ubuntu 22.04 服务器装成节点。',
  'servers.alerts': '告警（{count}）',
  'servers.colName': '名称 / ID',
  'servers.colState': '状态',
  'servers.colVersion': '版本',
  'servers.colCPU': 'CPU / 每核负载',
  'servers.colMemory': '内存 / 磁盘可用',
  'servers.colBrowsers': '浏览器 / 容量',
  'servers.colAccounts': '账户（Pro 池/Ultra 池）',
  'servers.colPorts': '端口',
  'servers.colLatency': '往返 / 时钟偏差',
  'servers.lastError': '最近的错误',
  'servers.local': '本机',
  'servers.localHelp': '主控自己，只作参考：容量按公式算，不会改主控的 Worker 上限',
  'servers.versionMatch': '节点运行的就是主控下发的程序',
  'servers.versionMismatch': '节点运行的程序与下发的不同',
  'servers.controllerNewer': '主控程序已更新，节点还是装机时的版本',
  'servers.controllerNewerTag': '主控较新',
  'servers.override': '覆盖',
  'servers.overrideHelp': '容量由覆盖值指定，不按公式算',
  'servers.portsHelp': '分配给节点的 IP 池端口数：这个版本还不分配账户与端口',
  'servers.incomplete': '装机未完成',
  'servers.restartRequired': '要重启',
  'servers.restartRequiredHelp': '最近一次同步的设置要重启节点进程才生效',
  'servers.opProvision': '装机',
  'servers.opRestart': '重启',
  'servers.opDelete': '删除',
  'servers.opFailed': '{op}失败：{error}',
  'servers.view': '查看',
  'servers.detail': '详情',
  'servers.collapse': '收起',
  'servers.progress': '装机进度',
  'servers.retry': '重试装机',
  'servers.reauthorize': '重新授权',
  'servers.restart': '重启',
  'servers.restartNode': '重启节点进程',
  'servers.remove': '删除',
  'servers.reveal': '显示直连管理地址',
  'servers.capacity': '容量覆盖',
  'servers.restartConfirm': '重启节点 {name} 的进程？节点上进行中的请求会中断。',
  'servers.restartStarted': '已开始重启 {name}',
  'servers.removeTitle': '删除节点 {name}',
  'servers.removeIntro':
    '主控会先到节点上停止服务、关掉守护并撤销主控密钥，再删掉本机的记录与这台节点的秘密。',
  'servers.removeWipe': '同时清掉节点上的账户、运行数据与 .env',
  'servers.removeKeep': '不勾时节点上的数据留着，要自己清理。',
  'servers.removeLeftover': '删除之后节点上还会留着（要彻底清理请自己删，或重装系统）：',
  'servers.removeLeftoverSystem': '装机时安装的系统包、字体与语言环境，系统用户 aistudio',
  'servers.removeLeftoverFiles':
    '/usr/local/lib/aistudio2api/、/etc/default/earlyoom、sshd 的 00-aistudio2api.conf 与 ufw 规则（勾过的话）',
  'servers.removeLeftoverDir': '安装目录 {dir} 里的程序文件与 .ssh/',
  'servers.removeForce': '强制删除：不连节点，只删主控上的记录',
  'servers.removeForceHelp':
    '连不上节点、上次删除失败时用。节点上可能还留着主控公钥与账户数据，要自己处理。',
  'servers.removeUnknownHint':
    '可以去掉“同时清掉节点上的账户、运行数据与 .env”的勾，把数据留在节点上；连不上节点的勾“强制删除”。',
  'servers.removeStarted': '已开始删除 {name}',
  'servers.revealTitle': '{name} 的直连管理地址',
  'servers.revealIntro':
    '地址里有这台节点完整的管理令牌：只显示这一次，写进审计日志。打开它的人可以完全控制这台节点。',
  'servers.revealShow': '显示',
  'servers.revealStepSSH': '1. 在你自己的电脑上执行（保持窗口开着）：',
  'servers.revealStepOpen': '2. 用浏览器打开：',
  'servers.revealOnlyHere':
    '只用这个 …localhost 地址打开节点，不要用主控管理页的主机名与端口：两边的登录才不会混在一起。',
  'servers.revealSafari':
    'Chrome、Edge、Firefox 会把 *.localhost 解析到本机；Safari 要在 hosts 里加一行 127.0.0.1 {host}，或换个浏览器。',
  'servers.revealClipboard': '剪贴板管理工具会留下历史，用完请清掉。',
  'servers.capacityTitle': '{name} 的容量覆盖值',
  'servers.capacityHelp':
    '这台节点能同时运行的浏览器数。0 为按公式算；填了就按填的算，各号池的 Worker 上限随之缩放，保存后立即同步到节点。',
  'servers.capacityCurrent': '现在的容量：{capacity}',
  'servers.capacitySaved': '{name} 的容量现在为 {capacity}',

  // 节点详情
  'servers.address': '地址',
  'servers.installDir': '安装目录',
  'servers.nodePort': '管理端口',
  'servers.hostKey': '主机密钥',
  'servers.fingerprintVerified': '已核对',
  'servers.fingerprintUnverified': '没有核对',
  'servers.addedAt': '添加时间',
  'servers.restrictFrom': '主控密钥只认主控的 IP',
  'servers.preflight': '预检',
  'servers.preflightText': '{os} · {arch} · glibc {glibc} · {cpus} 核 · {memory} GB',
  'servers.preflightNote': '往返时间、时间同步与上传带宽写在“预检”“上传程序”两步的输出里。',
  'servers.parity': '环境比对的不同',
  'servers.lastSync': '最近一次设置同步',
  'servers.lastSyncNever': '主控这次运行以来还没有同步过',
  'servers.syncUnchanged': '与主控一致，没有要改的',
  'servers.syncChanged': '改了：{keys}',
  'servers.syncFailed': '失败：{error}',
  'servers.nice': '浏览器优先级（nice）',
  'servers.niceText': '期望 {want}，节点回显 {got}',
  'servers.niceNone': '还没有回显',
  'servers.portReports': '节点报过的端口变化',

  // 多服务器设置
  'cluster.settings.title': '多服务器设置',
  'cluster.settings.formula':
    '每台节点的容量 = min(核数 × 每核浏览器数, ⌊(内存 GB × 0.85 − 留给系统的内存) ÷ 每个浏览器的内存⌋)。只在主控上，保存后立即生效，并按新的容量同步到各节点。',
  'cluster.settings.browsers_per_core': '每核浏览器数',
  'cluster.settings.browser_mem_gb': '每个浏览器的内存（GB）',
  'cluster.settings.mem_reserve_gb': '留给系统的内存（GB）',
  'cluster.settings.browser_nice': '节点上浏览器的 nice',
  'cluster.settings.niceHelp': '越大越让着别的进程。只调高：调小只对之后启动的浏览器生效。',
  'cluster.settings.range': '{min} 到 {max}',
  'cluster.settings.rangeInteger': '{min} 到 {max} 的整数',
  'cluster.settings.locked': '由进程环境变量 {key} 设置，要在启动环境里修改',
  'cluster.settings.invalid': '有取值不对的项',
  'cluster.settings.modeInvalid':
    '.env 里的 CLUSTER_MODE 写错了（主控照常运行）：保存时会把它改正为 controller。',
  'cluster.settings.saved': '多服务器设置已保存',
  'cluster.settings.publicKey': '主控公钥',
  'cluster.settings.publicKeyHelp':
    '装机时写进节点 aistudio 用户的 authorized_keys，只能执行限定的命令、只能转发到节点的管理端口。',
  'cluster.settings.publicKeyNone': '第一次添加服务器时生成。',
  'cluster.settings.copyKey': '复制公钥',
  'cluster.settings.sync': '同步设置到全部节点',
  'cluster.settings.syncNone': '没有可以同步的节点',
  'cluster.settings.disable': '关闭主控模式',
  'cluster.settings.disableConfirm':
    '关闭主控模式？这台马上按单机运行，服务器页不再显示。已登记的节点不会被卸载：程序照常惰性运行，主控公钥也留在节点上，直到重新开启主控模式把它们删除。',
  'cluster.settings.disabled': '已关闭主控模式，这台按单机运行',

  // 添加服务器向导
  'cluster.wizard.addTitle': '添加服务器',
  'cluster.wizard.retryTitle': '重试装机：{name}',
  'cluster.wizard.reauthorizeTitle': '重新授权：{name}',
  'cluster.wizard.progressTitle': '装机进度：{name}',
  'cluster.wizard.stepProbe': '地址',
  'cluster.wizard.stepConfirm': '核对指纹',
  'cluster.wizard.stepForm': '登录与安装',
  'cluster.wizard.stepProgress': '装机进度',
  'cluster.wizard.requirements':
    '节点要是全新的 Ubuntu 22.04，架构与主控相同；主控的 IP 能连到它的 SSH 端口；节点能访问 GitHub（第一次启动要下载 Camoufox）；节点的出口 IP 已加进代理商的白名单。',
  'cluster.wizard.host': '主机地址（IP 或域名）',
  'cluster.wizard.port': 'SSH 端口',
  'cluster.wizard.probe': '获取指纹',
  'cluster.wizard.probeAgain': '重新获取',
  'cluster.wizard.probeHelp': '只和节点交换密钥、取回指纹，不发送用户名与密码。',
  'cluster.wizard.fingerprint': '获取到的主机密钥指纹',
  'cluster.wizard.expires': '{minutes} 分钟内有效，用一次。',
  'cluster.wizard.known': '这个地址登记过，密钥与登记的相同。',
  'cluster.wizard.changed': '这个地址登记过另一把主机密钥，与这次的不同。',
  'cluster.wizard.knownNode': '这个地址已经添加为节点 {name}，不能重复添加。',
  'cluster.wizard.sameKey':
    '这台的主机密钥与节点 {name} 相同（可能是同一镜像克隆的），确认是不同的机器再继续。',
  'cluster.wizard.expected': '预期指纹（从服务商控制台看到的）',
  'cluster.wizard.expectedHelp':
    '在服务商控制台（网页终端）里执行，把结果里 SHA256: 开头的一段粘贴到这里：',
  'cluster.wizard.expectedMatch': '与获取到的指纹一致',
  'cluster.wizard.unverified': '无法核对指纹，接受风险',
  'cluster.wizard.unverifiedHelp':
    '不核对就无法发现中间有人冒充这台服务器：密码会交给对方。勾选会写进审计日志，节点一直带着提示。',
  'cluster.wizard.confirm': '我已核对指纹',
  'cluster.wizard.back': '上一步',
  'cluster.wizard.user': '登录用户',
  'cluster.wizard.userHelp': 'root，或者能用 sudo 的用户。',
  'cluster.wizard.password': 'root 或 sudo 密码',
  'cluster.wizard.passwordHelp':
    '只用这一次：只在主控的内存里，root 的几步做完就清掉，不写进任何文件与日志。每次提交之后都要重新输入。',
  'cluster.wizard.installDir': '安装目录',
  'cluster.wizard.installDirHelp':
    '只能在 /opt、/srv、/data 或 /www/wwwroot 下面，上级目录都要属于 root。',
  'cluster.wizard.name': '名称（可不填）',
  'cluster.wizard.namePlaceholder': 'n1、n2……自动编号',
  'cluster.wizard.capacity': '容量覆盖值（可不填）',
  'cluster.wizard.capacityHelp': '能同时运行的浏览器数；不填或 0 为按公式算。',
  'cluster.wizard.autoAssign': '装完自动分配账户（C4 起生效）',
  'cluster.wizard.disableRoot': '装完关闭 root 密码登录',
  'cluster.wizard.disableRootHelp':
    '只有你平时用 SSH 密钥登录这台服务器时才勾：没有密钥的话，之后只能从服务商控制台进去。',
  'cluster.wizard.ufw': '防火墙只放行主控',
  'cluster.wizard.ufwHelp': '只加一条放行主控 IP 的 ufw 规则，不会启用 ufw，也不删已有的规则。',
  'cluster.wizard.ipChanges': '主控的公网 IP 会变（不限制来源）',
  'cluster.wizard.ipChangesHelp':
    '默认主控密钥只认主控现在的 IP，IP 变了要重新授权。勾选后密钥从任何地址都能用：密钥文件泄露时风险更大。',
  'cluster.wizard.plaintext': '密码会明文经过网络，建议先给 nginx 配 HTTPS 或用 ssh -L',
  'cluster.wizard.plaintextAck': '我知道密码会明文经过网络，仍要提交',
  'cluster.wizard.submit': '开始装机',
  'cluster.wizard.submitRetry': '重试',
  'cluster.wizard.submitReauthorize': '重新授权',
  'cluster.wizard.retryNoPassword': '从失败的那一步继续，不用密码。',
  'cluster.wizard.retryPassword': '失败的那一步要用 root：从登录重新来，请再输一次密码。',
  'cluster.wizard.reauthorizeHelp':
    '节点拒绝了主控密钥：多半是主控的 IP 变了，也可能是节点上的密钥被删了。用密码登录一次，把主控密钥按现在的 IP 重新写好。',
  'cluster.wizard.repinHelp':
    '节点的主机密钥与登记的不同。重装过系统会这样，但也可能是有人冒充这台服务器：一定要从服务商控制台核对新的指纹，对不上就不要继续。',
  'cluster.wizard.running': '装机在主控后台进行，关掉这个窗口不影响，进度在节点详情里。',
  'cluster.wizard.done': '装机完成。节点现在有 0 个账户，这个版本还不分配账户。',
  'cluster.wizard.doneWarnings': '有 {count} 条警告，见下面各步。',
  'cluster.wizard.failed': '第 {step} 步“{name}”失败。',

  // 查看节点
  'nodeView.selector': '查看',
  'nodeView.local': '本机',
  'nodeView.banner': '正在查看节点 {name}（只读的项已锁定）',
  'nodeView.back': '回到本机',
  'nodeView.nodeMode': '本机是集群节点 {id}，由主控管理；节点专属设置不可修改',
  'nodeView.nodeModeNoID': '本机是集群节点（节点身份缺失或无效），由主控管理；节点专属设置不可修改',
  'nodeView.switching': '正在切换…',
  'nodeView.switchBlocked':
    '还有没做完的操作（批量操作、保存设置等），没有切换：等它们做完再换，否则剩下的会发到另一台服务器上',
  'nodeView.gone': '正在查看的节点已经不在了，已回到本机',
  'nodeView.modeOff':
    '主控模式已经关闭，已回到本机；发给节点的操作不再发出，恰好在关闭时发出的可能已由本机执行',
  'nodeView.unproven':
    '看不出回答来自节点，没有采用：前面的反向代理要转发请求头 X-Cluster-Node，也不能改写响应头 Content-Security-Policy',
  'nodeView.unprovenWrite':
    '看不出刚才的操作由哪台执行，可能是本机：前面的反向代理要转发请求头 X-Cluster-Node，也不能改写响应头 Content-Security-Policy',
  'nodeView.settingsTitle': '节点 {name} 的设置',
  'nodeView.settingsHint': '全局设置在本机修改，保存后自动同步到节点',
  'nodeView.settingsRestart': '节点上有设置要重启节点进程才生效（在服务器页重启）',
  'nodeView.settingsInvalid': '节点上取值无效、已按默认值生效的配置项',
  'nodeView.groupConnection': '连接与代理',
  'nodeView.groupWorkers': 'Worker 与号池（上限按这台节点的容量缩放）',
  'nodeView.groupRouting': '调度与模型',
  'nodeView.groupOutput': '请求与输出',
  'nodeView.groupOther': '其他',
  'nodeView.on': '开启',
  'nodeView.off': '关闭',
  'nodeView.none': '（空）',
} as const

export type ClusterKey = keyof typeof clusterZhCN

export const clusterEn: Record<ClusterKey, string> = {
  'nav.servers': 'Servers',

  'cluster.state.deleting': 'Deleting',
  'cluster.state.provisioning': 'Installing',
  'cluster.state.provision_failed': 'Install failed',
  'cluster.state.provisionFailedStep': 'Install failed (step {step})',
  'cluster.state.host_key_changed': 'Host key changed',
  'cluster.state.key_refused': 'Controller key refused',
  'cluster.state.restarting': 'Restarting',
  'cluster.state.connecting': 'Connecting',
  'cluster.state.lost': 'Lost',
  'cluster.state.suspect': 'Possibly lost',
  'cluster.state.incompatible': 'Incompatible protocol',
  'cluster.state.inert': 'Inert',
  'cluster.state.running': 'Running',
  'cluster.state.waiting_claim': 'Waiting for claim',
  'cluster.state.ready': 'Ready',
  'cluster.state.readyCount': 'Ready ({count} accounts)',
  'cluster.state.unknown': 'Unknown',

  'cluster.step.probe': 'Confirm the host key',
  'cluster.step.login': 'Log in with the password',
  'cluster.step.preflight': 'Preflight',
  'cluster.step.root-setup': 'Root setup script',
  'cluster.step.verify-key': 'Connect with the controller key',
  'cluster.step.bundle': 'Upload the program',
  'cluster.step.write-env': "Write the node's .env",
  'cluster.step.write-node-json': 'Write the node identity',
  'cluster.step.write-launch-env': 'Write the launch environment',
  'cluster.step.enable': 'Install the cron watchdog',
  'cluster.step.start': 'Start (the first start downloads Camoufox)',
  'cluster.step.check-deps': 'Check dependencies',
  'cluster.step.read-admin-token': 'Read the admin token',
  'cluster.step.connect': 'Connect and query the status',
  'cluster.step.proxy-check': 'Sample the proxy',
  'cluster.step.env-parity': 'Compare the environment with the controller',
  'cluster.stepState.pending': 'Not started',
  'cluster.stepState.running': 'Running',
  'cluster.stepState.done': 'Done',
  'cluster.stepState.failed': 'Failed',
  'cluster.stepState.skipped': 'Skipped',
  'cluster.steps.output': 'Output ({count} lines, redacted)',
  'cluster.steps.needRoot': 'needs root',
  'cluster.steps.empty': 'No install progress yet',

  'cluster.alert.controller_warning': 'The controller has a notice that needs attention',
  'cluster.alert.host_key_changed':
    "The node's host key differs from the pinned one; connections are refused",
  'cluster.alert.key_refused': 'The node refused the controller key',
  'cluster.alert.clock_skew': "The node's clock is off",
  'cluster.alert.clock_skew_no_assign':
    "The node's clock is off by more than 30 seconds; it gets no accounts",
  'cluster.alert.version_mismatch': 'The node runs a different program than the one shipped to it',
  'cluster.alert.controller_newer':
    'The controller was updated; the node still runs the version it was installed with',
  'cluster.alert.proto_mismatch': "The node's protocol major version differs",
  'cluster.alert.node_inert': 'The node is inert and cannot take accounts',
  'cluster.alert.listen_not_loopback': "The node's admin listener is not on the loopback address",
  'cluster.alert.capacity_too_small': "The node's capacity is too small",
  'cluster.alert.env_parity': "The node's environment differs from the controller's",
  'cluster.alert.node_too_old': "The node's program is too old: its status has no host metrics",
  'cluster.alert.provision_incomplete': 'The install is not finished',
  'cluster.alert.node_bad_status': 'The node sent an invalid status, which was ignored',
  'cluster.alert.fingerprint_unverified':
    'The host key fingerprint was not checked when the node was added',
  'cluster.alert.other_controller_removed':
    "The install removed another controller's key from the node",

  'cluster.err.cluster_node_input': 'A field has an invalid value',
  'cluster.err.cluster_plaintext_ack_required':
    'This page was not opened over HTTPS or from this machine: the password would cross the network in clear text. Tick the confirmation first',
  'cluster.err.cluster_node_unknown': 'There is no such node',
  'cluster.err.cluster_node_view_unsupported': 'This action is not available while viewing a node',
  'cluster.err.cluster_probe_expired':
    'The fingerprint has expired or does not exist; get the fingerprint again',
  'cluster.err.cluster_probe_failed': 'Could not get the host key',
  'cluster.err.cluster_fingerprint_mismatch':
    'The confirmed fingerprint differs from the one received; get it again',
  'cluster.err.cluster_expected_fingerprint_mismatch':
    'The fingerprint received differs from the expected one; this may be another machine',
  'cluster.err.cluster_fingerprint_unverified':
    'No expected fingerprint: check it in the provider console and paste it, or tick "I cannot check the fingerprint and accept the risk"',
  'cluster.err.cluster_expected_fingerprint_required':
    'The host key changed: paste the fingerprint shown in the provider console to confirm it',
  'cluster.err.cluster_probe_wrong_host':
    'That fingerprint belongs to another address; get it again for this node',
  'cluster.err.cluster_target_local': 'The controller itself cannot be added as a node',
  'cluster.err.cluster_mode_invalid_in_file':
    'CLUSTER_MODE in .env is invalid: choose a mode in the same save, or fix .env first',
  'cluster.err.cluster_node_exists': 'This server has already been added',
  'cluster.err.cluster_node_busy': 'Another operation is running on this node; try again later',
  'cluster.err.cluster_password_required': 'This step needs the root password; enter it again',
  'cluster.err.cluster_retry_not_failed': 'This node has no failed install step',
  'cluster.err.cluster_host_key_changed':
    "The node's host key changed: get the fingerprint again and check it",
  'cluster.err.cluster_node_not_ready': 'The node is not fully installed yet',
  'cluster.err.cluster_node_has_accounts':
    'The node still holds accounts; only nodes without accounts can be deleted for now',
  'cluster.err.cluster_node_accounts_unknown':
    "The node's account count is unknown: delete it once the node has answered, or keep its data, or force the deletion",
  'cluster.err.cluster_setting_from_environment':
    'This key is set in the process environment; change it in the launch environment',
  'cluster.err.cluster_feature_pending':
    'This action comes in a later version (the controller will assign the accounts of a node)',
  'cluster.err.cluster_node_view_readonly':
    "The controller syncs a node's settings: change them on this machine, and the capacity on the servers page",
  'cluster.err.cluster_key_failed': 'Could not create the controller key',
  'cluster.err.cluster_node_auth':
    'The node rejected the stored admin token; it is being read again, try again shortly',
  'cluster.err.cluster_node_bad_gateway': 'The node did not answer',
  'cluster.err.cluster_node_unreachable': 'The node cannot be reached right now',
  'cluster.err.cluster_fleet_unavailable':
    'Node management is starting or stopping; try again later',
  'cluster.err.cluster_internal': 'The controller could not read or write its own files',
  'cluster.err.cluster_off': 'Cluster mode is off',
  'cluster.err.cluster_mode_from_environment':
    'CLUSTER_MODE is set in the process environment; change it in the launch environment',
  'cluster.err.cluster_node_mode_managed':
    "Node mode is written only by the controller's installer",
  'cluster.err.cluster_nodes_hold_accounts':
    'Some nodes still hold accounts, so controller mode cannot be turned off',

  'cluster.block.host': 'The host must be an IP address or a host name',
  'cluster.block.port': 'The SSH port must be 1 to 65535',
  'cluster.block.probe': 'Get the fingerprint first',
  'cluster.block.exists': 'This address is already a node',
  'cluster.block.expectedFormat':
    'A fingerprint is SHA256: plus 43 characters, as ssh-keygen -lf prints it',
  'cluster.block.expectedMismatch':
    'Differs from the fingerprint received: this may be another machine, do not continue',
  'cluster.block.expectedRequired': 'Paste the fingerprint shown in the provider console',
  'cluster.block.unverified':
    'Paste the expected fingerprint, or tick "I cannot check the fingerprint and accept the risk"',
  'cluster.block.user': 'Lower-case letters, digits, _ and - only (at most 32 characters)',
  'cluster.block.password': 'Enter the password',
  'cluster.block.installDir':
    'Only directories under /opt, /srv, /data or /www/wwwroot, with letters, digits and ._/- only and no . or .. component',
  'cluster.block.name': 'Chinese characters, letters, digits and ._- only, 1 to 32 characters',
  'cluster.block.nameTaken': 'Another node already has this name',
  'cluster.block.capacity': 'The capacity override must be an integer from 0 to 512',
  'cluster.block.plaintext': 'Tick the clear-text confirmation first',

  'servers.title': 'Servers',
  'servers.subtitle': 'Controller {id} · {count} nodes',
  'servers.add': 'Add server',
  'servers.empty':
    'No nodes yet. "Add server" turns a fresh Ubuntu 22.04 server into a node over SSH.',
  'servers.alerts': 'Alerts ({count})',
  'servers.colName': 'Name / ID',
  'servers.colState': 'State',
  'servers.colVersion': 'Version',
  'servers.colCPU': 'CPU / load per core',
  'servers.colMemory': 'Memory / free disk',
  'servers.colBrowsers': 'Browsers / capacity',
  'servers.colAccounts': 'Accounts (Pro/Ultra pool)',
  'servers.colPorts': 'Ports',
  'servers.colLatency': 'Round trip / clock skew',
  'servers.lastError': 'Last error',
  'servers.local': 'This machine',
  'servers.localHelp':
    "The controller itself, for reference: its capacity follows the formula and never changes the controller's worker limits",
  'servers.versionMatch': 'The node runs the program the controller shipped',
  'servers.versionMismatch': 'The node runs a different program than the one shipped to it',
  'servers.controllerNewer':
    'The controller was updated; the node still runs the version it was installed with',
  'servers.controllerNewerTag': 'controller newer',
  'servers.override': 'override',
  'servers.overrideHelp': 'The capacity comes from the override, not from the formula',
  'servers.portsHelp':
    'IP pool ports assigned to the node: this version assigns no accounts and no ports yet',
  'servers.incomplete': 'Install not finished',
  'servers.restartRequired': 'Restart needed',
  'servers.restartRequiredHelp':
    'The settings synced last take effect only after the node process restarts',
  'servers.opProvision': 'install',
  'servers.opRestart': 'restart',
  'servers.opDelete': 'delete',
  'servers.opFailed': 'Failed: {op}. {error}',
  'servers.view': 'View',
  'servers.detail': 'Details',
  'servers.collapse': 'Collapse',
  'servers.progress': 'Install progress',
  'servers.retry': 'Retry install',
  'servers.reauthorize': 'Re-authorize',
  'servers.restart': 'Restart',
  'servers.restartNode': 'Restart the node process',
  'servers.remove': 'Delete',
  'servers.reveal': 'Show direct admin address',
  'servers.capacity': 'Capacity override',
  'servers.restartConfirm':
    'Restart the process of node {name}? Requests in progress on the node are interrupted.',
  'servers.restartStarted': 'Restarting {name}',
  'servers.removeTitle': 'Delete node {name}',
  'servers.removeIntro':
    "The controller stops the service on the node, removes its watchdog and revokes the controller key, then deletes the local record and this node's secrets.",
  'servers.removeWipe': "Also delete the node's accounts, runtime data and .env",
  'servers.removeKeep': 'Unticked, the data stays on the node and you have to clean it up.',
  'servers.removeLeftover':
    'These stay on the node (remove them yourself, or reinstall the system, for a full clean-up):',
  'servers.removeLeftoverSystem':
    'System packages, fonts and locales installed by the setup, and the system user aistudio',
  'servers.removeLeftoverFiles':
    '/usr/local/lib/aistudio2api/, /etc/default/earlyoom, the sshd file 00-aistudio2api.conf and the ufw rule (if chosen)',
  'servers.removeLeftoverDir': 'The program files and .ssh/ in the install directory {dir}',
  'servers.removeForce': "Force: do not contact the node, delete only the controller's record",
  'servers.removeForceHelp':
    'For a node that cannot be reached or whose deletion failed. The controller key and account data may stay on the node; clean them up yourself.',
  'servers.removeUnknownHint':
    'Untick the data deletion to keep the data on the node, or tick "Force" for a node that cannot be reached.',
  'servers.removeStarted': 'Deleting {name}',
  'servers.revealTitle': 'Direct admin address of {name}',
  'servers.revealIntro':
    'The address contains the full admin token of this node: it is shown this once and written to the audit log. Anyone who opens it controls the node.',
  'servers.revealShow': 'Show',
  'servers.revealStepSSH': '1. Run on your own computer (keep the window open):',
  'servers.revealStepOpen': '2. Open in the browser:',
  'servers.revealOnlyHere':
    "Open the node only at this …localhost address, never on the controller page's host name and port, so the two logins never mix.",
  'servers.revealSafari':
    'Chrome, Edge and Firefox resolve *.localhost to this computer; for Safari add the hosts line 127.0.0.1 {host}, or use another browser.',
  'servers.revealClipboard': 'Clipboard managers keep a history; clear it afterwards.',
  'servers.capacityTitle': 'Capacity override of {name}',
  'servers.capacityHelp':
    "How many browsers this node may run at once. 0 uses the formula; any other value replaces it, scales the pools' worker limits and is synced to the node at once.",
  'servers.capacityCurrent': 'Current capacity: {capacity}',
  'servers.capacitySaved': 'The capacity of {name} is now {capacity}',

  'servers.address': 'Address',
  'servers.installDir': 'Install directory',
  'servers.nodePort': 'Admin port',
  'servers.hostKey': 'Host key',
  'servers.fingerprintVerified': 'checked',
  'servers.fingerprintUnverified': 'not checked',
  'servers.addedAt': 'Added',
  'servers.restrictFrom': "Controller key accepted only from the controller's IP",
  'servers.preflight': 'Preflight',
  'servers.preflightText': '{os} · {arch} · glibc {glibc} · {cpus} cores · {memory} GB',
  'servers.preflightNote':
    'Round trip, time sync and upload bandwidth are in the output of the "Preflight" and "Upload the program" steps.',
  'servers.parity': 'Environment differences',
  'servers.lastSync': 'Last settings sync',
  'servers.lastSyncNever': 'No sync since the controller started',
  'servers.syncUnchanged': 'Same as the controller, nothing to change',
  'servers.syncChanged': 'Changed: {keys}',
  'servers.syncFailed': 'Failed: {error}',
  'servers.nice': 'Browser priority (nice)',
  'servers.niceText': 'wanted {want}, node reports {got}',
  'servers.niceNone': 'not reported yet',
  'servers.portReports': 'Port changes reported by the node',

  'cluster.settings.title': 'Multi-server settings',
  'cluster.settings.formula':
    'Capacity of a node = min(cores × browsers per core, ⌊(memory GB × 0.85 − memory kept for the system) ÷ memory per browser⌋). Controller only; saving takes effect at once and syncs the new capacity to the nodes.',
  'cluster.settings.browsers_per_core': 'Browsers per core',
  'cluster.settings.browser_mem_gb': 'Memory per browser (GB)',
  'cluster.settings.mem_reserve_gb': 'Memory kept for the system (GB)',
  'cluster.settings.browser_nice': 'nice of the browsers on nodes',
  'cluster.settings.niceHelp':
    'A higher value yields more to other processes. It is only ever raised: a lower value applies to browsers started later.',
  'cluster.settings.range': '{min} to {max}',
  'cluster.settings.rangeInteger': 'an integer from {min} to {max}',
  'cluster.settings.locked':
    'Set by the process environment variable {key}; change it in the launch environment',
  'cluster.settings.invalid': 'Some values are invalid',
  'cluster.settings.modeInvalid':
    'CLUSTER_MODE in .env is invalid (the controller keeps running): saving corrects it to controller.',
  'cluster.settings.saved': 'Multi-server settings saved',
  'cluster.settings.publicKey': 'Controller public key',
  'cluster.settings.publicKeyHelp':
    "Written to the authorized_keys of the node's aistudio user during the install; it can only run the allow-listed commands and forward to the node's admin port.",
  'cluster.settings.publicKeyNone': 'Created when the first server is added.',
  'cluster.settings.copyKey': 'Copy public key',
  'cluster.settings.sync': 'Sync settings to all nodes',
  'cluster.settings.syncNone': 'There is no node to sync',
  'cluster.settings.disable': 'Turn controller mode off',
  'cluster.settings.disableConfirm':
    'Turn controller mode off? This machine runs as a single server at once and the servers page disappears. Registered nodes are not uninstalled: they keep running inert, and the controller key stays authorized on them until controller mode is turned on again and they are deleted.',
  'cluster.settings.disabled': 'Controller mode is off; this machine runs as a single server',

  'cluster.wizard.addTitle': 'Add server',
  'cluster.wizard.retryTitle': 'Retry the install: {name}',
  'cluster.wizard.reauthorizeTitle': 'Re-authorize: {name}',
  'cluster.wizard.progressTitle': 'Install progress: {name}',
  'cluster.wizard.stepProbe': 'Address',
  'cluster.wizard.stepConfirm': 'Fingerprint',
  'cluster.wizard.stepForm': 'Login and install',
  'cluster.wizard.stepProgress': 'Progress',
  'cluster.wizard.requirements':
    "The node must be a fresh Ubuntu 22.04 with the controller's architecture; the controller's IP must reach its SSH port; it must reach GitHub (the first start downloads Camoufox); and its egress IP must be on the proxy provider's whitelist.",
  'cluster.wizard.host': 'Host (IP address or host name)',
  'cluster.wizard.port': 'SSH port',
  'cluster.wizard.probe': 'Get fingerprint',
  'cluster.wizard.probeAgain': 'Get it again',
  'cluster.wizard.probeHelp':
    'Only exchanges keys with the node and returns the fingerprint; no user name or password is sent.',
  'cluster.wizard.fingerprint': 'Host key fingerprint received',
  'cluster.wizard.expires': 'Valid for {minutes} minutes, for one use.',
  'cluster.wizard.known': 'This address is known and the key is the pinned one.',
  'cluster.wizard.changed': 'This address is pinned to another host key than the one received.',
  'cluster.wizard.knownNode': 'This address is already the node {name} and cannot be added again.',
  'cluster.wizard.sameKey':
    'This host key equals the one of node {name} (perhaps cloned from the same image); continue only if it is a different machine.',
  'cluster.wizard.expected': 'Expected fingerprint (from the provider console)',
  'cluster.wizard.expectedHelp':
    'Run this in the provider console (web terminal) and paste the part that starts with SHA256: here:',
  'cluster.wizard.expectedMatch': 'Matches the fingerprint received',
  'cluster.wizard.unverified': 'I cannot check the fingerprint and accept the risk',
  'cluster.wizard.unverifiedHelp':
    'Without the check, someone in the middle impersonating this server goes unnoticed and receives the password. Ticking this is written to the audit log and the node keeps a notice.',
  'cluster.wizard.confirm': 'I have checked the fingerprint',
  'cluster.wizard.back': 'Back',
  'cluster.wizard.user': 'Login user',
  'cluster.wizard.userHelp': 'root, or a user that can use sudo.',
  'cluster.wizard.password': 'root or sudo password',
  'cluster.wizard.passwordHelp':
    "Used this once: it stays in the controller's memory, is wiped once the root steps are done, and never reaches a file or a log. Enter it again for every submit.",
  'cluster.wizard.installDir': 'Install directory',
  'cluster.wizard.installDirHelp':
    'Only under /opt, /srv, /data or /www/wwwroot, with every parent directory owned by root.',
  'cluster.wizard.name': 'Name (optional)',
  'cluster.wizard.namePlaceholder': 'n1, n2, … by default',
  'cluster.wizard.capacity': 'Capacity override (optional)',
  'cluster.wizard.capacityHelp': 'Browsers running at once; empty or 0 uses the formula.',
  'cluster.wizard.autoAssign': 'Assign accounts after the install (from C4 on)',
  'cluster.wizard.disableRoot': 'Turn off root password login after the install',
  'cluster.wizard.disableRootHelp':
    'Only if you log in to this server with an SSH key: without a key, the provider console is the only way in afterwards.',
  'cluster.wizard.ufw': 'Firewall: allow the controller',
  'cluster.wizard.ufwHelp':
    "Adds one ufw rule for the controller's IP; never enables ufw and never removes existing rules.",
  'cluster.wizard.ipChanges': "The controller's public IP changes (no source restriction)",
  'cluster.wizard.ipChangesHelp':
    "By default the controller key works only from the controller's current IP, and a new IP needs a re-authorization. Ticked, the key works from any address, which is worse if the key file leaks.",
  'cluster.wizard.plaintext':
    'The password would cross the network in clear text; set up HTTPS in nginx or use ssh -L first',
  'cluster.wizard.plaintextAck':
    'I know the password crosses the network in clear text; submit anyway',
  'cluster.wizard.submit': 'Start the install',
  'cluster.wizard.submitRetry': 'Retry',
  'cluster.wizard.submitReauthorize': 'Re-authorize',
  'cluster.wizard.retryNoPassword': 'Continues at the failed step; no password needed.',
  'cluster.wizard.retryPassword':
    'The failed step needs root: the run starts again at the login, so enter the password again.',
  'cluster.wizard.reauthorizeHelp':
    "The node refused the controller key: most likely the controller's IP changed, or the key was removed from the node. One login with the password writes the key again for the current IP.",
  'cluster.wizard.repinHelp':
    "The node's host key differs from the pinned one. A reinstalled system does that, but so does someone impersonating this server: check the new fingerprint in the provider console and stop if it does not match.",
  'cluster.wizard.running':
    'The install runs in the background on the controller; closing this window does not stop it, and the node details show the progress.',
  'cluster.wizard.done':
    'The install is done. The node holds 0 accounts; this version does not assign accounts yet.',
  'cluster.wizard.doneWarnings': 'There are {count} warnings, see the steps below.',
  'cluster.wizard.failed': 'Step {step} "{name}" failed.',

  'nodeView.selector': 'View',
  'nodeView.local': 'This machine',
  'nodeView.banner': 'Viewing node {name} (read-only items are locked)',
  'nodeView.back': 'Back to this machine',
  'nodeView.nodeMode':
    'This machine is the cluster node {id}, managed by its controller; node-specific settings cannot be changed',
  'nodeView.nodeModeNoID':
    'This machine is a cluster node (its node identity is missing or invalid), managed by its controller; node-specific settings cannot be changed',
  'nodeView.switching': 'Switching…',
  'nodeView.switchBlocked':
    'Some operations are still running (a bulk action, a settings save and so on), so the view was not switched: the rest of them would go to the other server. Try again once they are done',
  'nodeView.gone': 'The node you were viewing is gone; back to this machine',
  'nodeView.modeOff':
    'Controller mode is off; back to this machine. Actions meant for the node are no longer sent; one sent just as it was turned off may have run on this machine',
  'nodeView.unproven':
    'The answer does not show that it came from the node, so it was not used: the reverse proxy in front must forward the X-Cluster-Node request header and must not rewrite the Content-Security-Policy response header',
  'nodeView.unprovenWrite':
    'Cannot tell which server ran the last action; it may have been this machine: the reverse proxy in front must forward the X-Cluster-Node request header and must not rewrite the Content-Security-Policy response header',
  'nodeView.settingsTitle': 'Settings of node {name}',
  'nodeView.settingsHint':
    'Change global settings on this machine; they are synced to the nodes after saving',
  'nodeView.settingsRestart':
    'Some settings take effect only after the node process restarts (restart it on the servers page)',
  'nodeView.settingsInvalid': 'Invalid configuration values on the node, running on their defaults',
  'nodeView.groupConnection': 'Connection and proxy',
  'nodeView.groupWorkers': "Workers and pools (limits scaled to this node's capacity)",
  'nodeView.groupRouting': 'Scheduling and models',
  'nodeView.groupOutput': 'Requests and output',
  'nodeView.groupOther': 'Other',
  'nodeView.on': 'On',
  'nodeView.off': 'Off',
  'nodeView.none': '(empty)',
}
