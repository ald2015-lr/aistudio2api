# 合并迁移脚本 merge-migrate.sh 使用说明

这个脚本把旧服务器上的全部账户搬到新服务器，以后只在新服务器上运行；旧服务器停下来，暂时不再运行。

文中的称呼：

- **SOURCE**：旧服务器，也就是脚本运行的那台。程序目录是 `/www/wwwroot/Chat2API/build`，端口段 10001-10976。
- **TARGET**：新服务器，也就是拆分时迁过去的那台。程序目录相同，端口段 10977-12000，约 2160 个账户。

脚本只在 SOURCE 上运行，必须用 root。它通过 SSH 操作 TARGET：TARGET 的 root 密码只在第一次连接时输入一次，这条连接保持 4 小时，之后的操作都复用它。

**最短步骤**（细节见后文）：

1. 在 SOURCE 的 root 终端里粘贴 `merge-paste-block.txt` 的全部内容。它会写出 `/root/merge-migrate.sh` 并自动运行 plan（只读）。
2. 看 plan 的结果：最后一行是 `[ OK ] plan 检查全部通过`，并看清容量与停机说明。
3. 在业务量低的时候，在 tmux 里运行 `bash /root/merge-migrate.sh apply`，看清提示后输入 `yes`。
4. 完成后运行 `bash /root/merge-migrate.sh status` 检查，再把客户端改到 TARGET。
5. 要撤销，运行 `bash /root/merge-migrate.sh rollback`。

---

## 一、它做什么

1. **账户全部搬到 TARGET，端口不变。**
   - 每个账户的端口（也就是出口 IP）保持不变：SOURCE 的账户在 TARGET 上仍然用原来的端口，TARGET 原有的账户也不变。
   - TARGET 的端口段从 10977-12000 扩大为 10001-12000，两张固定分配表合并在一起，每条记录的端口不变。唯一的例外是两边表里都有、账户只在一边的旧记录：只保留账户所在那一边的，见第四节。
   - 停用（换 IP）的端口、冷却记录、自己设了代理的账户，都原样带过去。
2. **同一个账户不会同时在两台服务器上运行。**
   - SOURCE 先停止，并确认已经放开全部账户，脚本才把账户装到 TARGET。
   - 如果两边有同一个账户，或两张分配表里有同一个端口，脚本拒绝执行：plan 和 apply 开始时发现的，什么都不改；apply 中途才出现的，在改动 TARGET 之前停下。
3. **SOURCE 停止并保持停止**，开机自启和守护都被取消，详见第七节。
4. **SOURCE 的账户文件不删除。**
   - 账户目录原样移到 `auth/.merge-migrate-<时间>/`，留作备份。
   - 以点开头的目录，程序不会载入。
5. **旧的拆分迁移记录被屏蔽。**
   - `/root/split-migrate/current` 改名为 `current.merged-<时间>`，所以合并之后 `split-migrate.sh rollback` 不会再动那次拆分。
   - 合并回滚时会把它改回来。
6. **中途出错可以继续，也可以完整回滚。**
   - 任何一步出错，脚本都会立即停下。
   - 再运行一次 `apply`，就从停下的那一步继续。
   - 运行 `rollback`，两台服务器都恢复到合并之前的样子。
7. **不打印机密。** 代理账号密码、管理令牌、API Key、Cookie 都不会出现在屏幕或日志里。

## 二、停机时间（请先看清楚）

- **TARGET 会重启一次**：停止 → 装入合并后的分配表 → 启动并逐个核对端口 → 启动生成服务。
  - 这期间 TARGET 原有的约 2160 个账户停机几分钟。
  - plan 会按上次启动的耗时估算这段时间，apply 确认之前也会再提示一次。
- **SOURCE 的账户在一段时间内都不可用**：从 SOURCE 停止开始，到 TARGET 生成服务启动为止。这段时间包括：
  - 观察 75 秒，确认 SOURCE 没有被别的方式拉起；
  - 传输账户文件；
  - TARGET 重启的那几分钟。
- **合并之后只有 TARGET 对外服务。**
  - 原来调用 SOURCE 的客户端或反向代理，要改成调用 TARGET。
  - TARGET 的 API Key 可能和 SOURCE 不同，plan 会提示（只比较摘要，不显示 Key）。
- **SOURCE 本机的运行数据不迁移。** 请求记录、用量统计（`runtime/requests.db`）以及 SOURCE 生成的媒体链接，在 SOURCE 停止后都会失效。
- **合并后同时运行的浏览器数不会变多。** 它由 TARGET 的 Worker 上限决定，与账户数无关；原来两台加起来的 Worker 数，合并后只剩 TARGET 这一台的。plan 的“容量”一段会算给你看，见第四节第 2 步。
- **建议在业务量最低的时段运行**，例如北京时间 05:00～07:00。

## 三、运行前准备

1. 用 root 登录 **SOURCE**（旧服务器），不是 TARGET。
2. 打开 tmux 或 screen，在里面运行 apply 和 rollback：`tmux new -s merge`。
   - 没有 tmux 的话，先安装：`yum install -y tmux` 或 `apt install -y tmux`。
   - SSH 断开后，用 `tmux attach -t merge` 回来。
   - 即使没用 tmux，SSH 断开时脚本也会继续运行，输出同时记在运行目录的 `apply.log` 或 `rollback.log` 里。
3. 准备好 TARGET 的 root 密码。
4. 合并期间，两边都不要做以下操作：
   - 添加、登录、删除账户；
   - 修改 IP 池设置；
   - 手动启动或停止程序。

## 四、怎么运行

### 1. 粘贴代码块（会自动运行 plan）

1. 把 `merge-paste-block.txt` 的**全部内容**粘贴到 SOURCE 的 root 终端里。
2. 它会写出 `/root/merge-migrate.sh`，然后自动运行 `bash /root/merge-migrate.sh plan`。

说明：

- 代码块比较大（约 360 KB、6600 多行），粘贴需要一些时间。等它跑完、出现 plan 的结果再继续。
- 也可以不粘贴：用宝塔的文件管理或 scp，把 `merge-migrate.sh` 上传成 `/root/merge-migrate.sh`，再运行：

```
chmod 700 /root/merge-migrate.sh
bash /root/merge-migrate.sh plan
```

- plan 只读，不改动任何东西，可以随时重复运行。

### 2. 看 plan 的结果

最后一行应该是 `[ OK ] plan 检查全部通过`。如果出现 `[拒绝]`，按提示处理后重新运行 plan；有 `[拒绝]` 时 apply 不会执行。

还要看下面这些内容：

- **合并方案**：
  - 端口段，例如“SOURCE 端口段 10001-10976 + TARGET 端口段 10977-12000 → 合并后 10001-12000”；
  - 两边的账户数和合并后的账户数；
  - 停用端口的数量。
- **出口 IP 测试**：
  - 抽样的几个端口，从 SOURCE 和从 TARGET 测到的 IP 必须“相同”；
  - 账户自己设的代理也会抽样测试。
- **容量**（只是说明，不会挡住 apply）：
  - 两台的内存总量、可用内存和“已用”（MemTotal - MemAvailable），TARGET 的 CPU 和负载；
  - 两台各个分区的 Worker 上限（常驻/峰值）：普通、Ultra，开着 PRO_POOL 时还有 Pro，开着 EXTRA_POOL 时还有补充池，以及峰值合计；
  - 程序的内存（RSS）和浏览器进程数。浏览器进程的 RSS 相加会把共用的内存算好几遍，比实际占用大得多，只作参考；看“已用”更准。

  怎么理解：
  - 内存主要花在正在运行的 Worker 上（每个 Worker 一个浏览器）。同时运行的 Worker 数由 TARGET 的上限决定，和账户数无关。
  - **不改 TARGET 的上限**：合并后 TARGET 的内存大致保持现在的水平；但两台合计的 Worker 变少，总吞吐大约降到 plan 里写的百分比（和现在两台各自的峰值合计相比）。
    - 例外：TARGET 开着 PRO_POOL、现在没有 Pro 账户，而 SOURCE 有 Pro 账户时，合并后 TARGET 的 Pro 分区开始运行，不改上限也会多出这些 Worker。plan 会写“Pro 分区开始运行：峰值合计从 X 个变为 Y 个”，并按每个 Worker 的粗略估计写明内存大约多多少、TARGET 现在的可用内存够不够。生产上 TARGET 已经有 Pro 账户，不是这种情况。
  - **想保持两台合计的吞吐**：合并后在 TARGET 管理页把各分区上限调到 plan 里写的“两边之和”。这大约还需要 SOURCE 现在“已用”的那么多内存；plan 会把它和 TARGET 现在的可用内存比一比，写明够不够。不够时只能先调一部分，或者给 TARGET 加内存。
  - plan 还会给一个“每个 Worker 约多少 GB”的粗略估计，只供参考。
- **两张分配表里都有的账户**：如果有，plan 会用一行 `[INFO]` 按类说明数量，例如“有 13 个账户两边的固定分配表里都有记录、账户现在在 TARGET 上”。这是正常的旧记录：合并时只保留账户所在那一边的记录，账户照常用它现在的端口；回滚时旧记录原样恢复。只有同一个账户在两边都有（号池里或有账户目录）时才会拒绝。
- **machine-id 相同**：如果两台服务器是用同一个系统镜像装的，plan 会提示“两台服务器的 /etc/machine-id 相同……已确认是两台不同的机器”。这是正常的，不影响合并。脚本用一个临时的随机标记文件确认 TARGET 不是本机。
- **停机说明**：上面第二节的内容，带有估算的时间。
- **可能把 SOURCE 拉起来的其他自启方式**：如果有提示（systemd、supervisor、宝塔“进程守护”、其他 crontab 行），请先在宝塔或系统里停用它们。
  - 如果不停用，apply 在观察期内发现 SOURCE 被拉起，就会停下。
  - 即使以后 SOURCE 被拉起，它的账户目录已经移走，也不会运行任何账户。

### 3. 执行合并

```
tmux new -s merge
bash /root/merge-migrate.sh apply
```

apply 会先把 plan 的检查全部重做一遍，然后列出要执行的步骤，其中有一行黄色的提示：“TARGET 会重启一次……”。

确认无误后输入 `yes`，输入其他任何内容都会取消，取消时不做任何改动。

之后脚本依次执行：

1. 屏蔽拆分记录。
2. 取消 SOURCE 的开机自启，停止 SOURCE，观察 75 秒。
3. 把 SOURCE 的账户目录移到备份目录。
4. 把账户文件传到 TARGET（这期间 TARGET 照常运行），并逐个校验 sha256。
5. 停止 TARGET，备份它的文件，装入合并后的分配表与 .env。
6. 启动 TARGET。此时生成服务先不启动，逐个核对每个账户的端口和合并前相同。
7. 核对通过后，启动生成服务（合并前 TARGET 的生成服务在运行时），再核对一次。
8. 把 TARGET .env 的 AUTO_START 改回原来的写法。

成功时最后几行是：

```
[ OK ] 合并完成：TARGET 端口段 10001-12000，N 个 SOURCE 账户与 TARGET 原有账户在 TARGET 上按原端口运行；SOURCE 已停止并取消开机自启
[INFO] SOURCE 账户目录备份：/www/wwwroot/Chat2API/build/auth/.merge-migrate-<时间>/（N 个账户目录，合并前的旧副本，不要手动放回）
[INFO] 旧的拆分迁移记录已屏蔽（current → current.merged-<时间>），split-migrate.sh rollback 不会再动这次拆分
[WARN] 不要在 TARGET 上点“重新平均分配”（账户会换端口 = 换 IP）
```

结果前面还会打印一次状态和“实际停机时间”。

SOURCE 有程序载入不了的账户目录时（plan 里“账户目录里没有载入的 2 个”），“校验通过”和“合并完成”两行只数载入的账户，并单独写出这 2 个，例如 `2572 个 SOURCE 账户（另有 2 个合并前就没有载入的账户目录，已一起搬到 TARGET，同样不载入）`；备份那一行仍是全部 2574 个账户目录。这是正常的，不是少了账户。

### 4. 中途停下怎么办

脚本在任何一步出错都会立即停下，打印 `[FAIL] 原因` 和一行 `[提示]`。提示会说明：

- 现在哪台服务器在运行；
- 账户在哪台服务器上；
- 下一步该做什么。

处理方法：

- 按提示处理好原因后，再运行 `bash /root/merge-migrate.sh apply`，会从停下的那一步继续。
- 不想继续了，就运行 `bash /root/merge-migrate.sh rollback`，两边恢复原样。
- **不要手动启动停着的服务器**（`./start.sh start`）。要恢复运行，请用 rollback。如果已经手动启动了，先运行 `status` 看清楚，再运行 apply 或 rollback；脚本会重新检查，并重新记录状态。
- 如果在 TARGET 停着的时候出错，提示会说“SOURCE 与 TARGET 都已停止”。这时请尽快 apply 继续，或者 rollback。
- 如果提示“另一个 merge-migrate……正在运行（持锁进程：……）”，有两种可能：
  - 别的终端或 tmux 窗口里还有一个 merge-migrate 在运行。请等它结束。
  - 上一次运行被中断了，留下的子进程还没退出。它们最多 15 分钟内会自己退出；确认之后，也可以先 `kill` 掉提示里列出的 PID。

  无论哪种情况，都不要删除锁文件。

## 五、合并后检查什么

1. 运行 `bash /root/merge-migrate.sh status`。正常时应看到：
   - `SOURCE：程序已停止；本目录的开机自启/守护 crontab 行：0 行（合并前 3 行，rollback 时恢复）`
   - `人为停止标记：有；说明文件：有；账户目录里的账户：0 个；备份目录：…/auth/.merge-migrate-<时间>（N 个）`
   - `同时在两边的账户：0 OK`
   - `合并名单 N 个：在 TARGET N 个（端口与合并前相同 N 个）`
   - `TARGET 原有账户 M 个：在 TARGET M 个（端口不变 M 个）`
   - SOURCE 有程序载入不了的账户目录时（plan 里“账户目录里没有载入的 2 个”），这一行写成：
     `合并名单 2574 个：合并前载入的 2572 个，在 TARGET 2572 个（端口与合并前相同 2572 个）；另有 2 个合并前就没有载入的账户目录（已一起搬到 TARGET），同样没有载入 2 个（正常）`。
     这 2 个目录合并前在 SOURCE 上就没有载入，搬到 TARGET 后同样不载入，不是少了账户。apply 结束时的“校验通过”和“合并完成”两行也是只数载入的账户，并单独写出这 2 个。
   - `TARGET 端口段 10001-12000（应为 10001-12000） OK`
   - `拆分迁移记录：已屏蔽（…）`
   - 如果两张分配表里有旧记录，还有一行 `两边分配表里都有的账户：SOURCE 表里 13 条、TARGET 表里 0 条旧记录没有带到合并后的表……`，这是正常的。

   任何一行带 `！`，都说明有问题。例如 `SOURCE 程序在运行 ！`：合并后 SOURCE 应该停着，按那一行给的命令停下它。
2. 在 TARGET 管理页确认：
   - 账户总数是两边之和；
   - IP 池端口段是 10001-12000；
   - 生成服务是 RUNNING；
   - 随便抽查几个原来在 SOURCE 上的账户，端口和合并前一样。
3. 合并后的一两个小时里，在 TARGET 上看看内存（`free -m`）和负载。需要的话，在管理页调整 Worker 上限。
4. 把客户端或反向代理改到 TARGET，必要时换成 TARGET 的 API Key。

## 六、回滚（撤销合并）

**回滚之前，SOURCE 的程序必须是停着的。** 合并之后 SOURCE 本来就是停着的；但如果你按第七节把它空着启动过，或者它被别的自启方式拉了起来，回滚会在一开始就拒绝，什么都不改（TARGET 照常运行），并打印要执行的命令：

```
[FAIL] SOURCE 上的程序在运行（进程 …，号池里 0 个账户）：回滚要把账户目录放回 SOURCE、再由回滚启动并核对端口，必须先停止 SOURCE
[提示] 回滚这次没有改动任何东西。先在 SOURCE 上执行：cd /www/wwwroot/Chat2API/build && ./start.sh stop，然后重新运行 bash /root/merge-migrate.sh rollback
```

照着执行 `cd /www/wwwroot/Chat2API/build && ./start.sh stop`，再运行 rollback 就行。`bash /root/merge-migrate.sh status` 也会在 SOURCE 运行时显示一行带 `！` 的同样提示。

如果这时 SOURCE 的号池里有账户，拒绝之前还会有 `[WARN]` 说明是哪一类：

- `SOURCE 号池里现在有 N 个合并名单里的账户（账户目录还在 SOURCE 账户目录里，没有移到备份目录）`：通常是 apply 在移动账户目录时中途停下、之后 SOURCE 又被启动。停下 SOURCE 后回滚，它们随 SOURCE 一起恢复运行。
- `SOURCE 号池里现在有 N 个不在这次合并名单里的账户（合并后在 SOURCE 上新加的？）`：合并之后有人在 SOURCE 上加了账户。停止 SOURCE 时它们也会停下；回滚之前请先确认这些账户怎么处理。

回滚的命令（在 SOURCE 上运行）：

```
tmux new -s merge
bash /root/merge-migrate.sh rollback
```

脚本先说明这次会做什么，输入 `yes` 后执行。合并完成后再回滚，会做下面这些事：

1. 停止 TARGET。
2. 从 TARGET 取回这些账户最新的凭据文件。合并期间 Cookie 可能已经更新过，所以用 TARGET 上的版本。
3. 把搬过去的账户目录移出 TARGET，放到 `merge-migrate-returned-<时间>/`，不删除。
4. TARGET 恢复原来的端口段 10977-12000、分配表与 .env，重新启动，并逐个核对端口。
5. SOURCE 放回全部账户目录，分配表恢复为合并前的样子（合并时没有带过去的旧记录也原样放回），用 10001-10976 重新启动，逐个核对端口，再恢复生成服务。
6. 原样恢复 SOURCE 的开机自启与守护：crontab 里本目录的行按合并前的样子放回原来的位置（合并后 crontab 里别的行没有变时，整个 crontab 与合并前逐字相同；别的行变了，就跟在合并前它前面的那一行后面）。然后删除说明文件，把拆分迁移记录改回 `current`。

注意事项：

- **回滚也会让 TARGET 重启一次**，SOURCE 的账户在这期间不可用。
- 回滚中途出错，处理好原因后再运行 `rollback`，会从停下的那一步继续。这时 `apply` 会被拒绝。
- **合并期间在 TARGET 上新加了账户**：
  - 如果新账户分在 10001-10976 段的端口上，回滚默认拒绝，并说明是哪些账户。此时还没有改动任何东西。
  - 加 `ALLOW_NEWCOMER_REASSIGN=1` 再运行回滚，这些账户会留在 TARGET，并重新分配端口（会换 IP）。
- **TARGET 连不上**（密码输错、网络问题）：回滚会停下，不做任何改动。等 TARGET 能连上后再运行 rollback。
  - 只有 TARGET 已经关机、永远连不上时，才用 `TARGET_GONE=1 bash /root/merge-migrate.sh rollback`。这时要求输入 TARGET 的地址来确认，脚本会说明 TARGET 以后再上线前必须先处理什么。
- **回滚后 TARGET 上留下的两个目录**，确认无用后可以删除：
  - `merge-migrate-backup-<时间>/`：合并前文件的备份；
  - `merge-migrate-returned-<时间>/`：移出的账户目录。

  这两个目录里有凭据和 .env，删除之前不要随意拷给别人。

## 七、SOURCE 怎样保持停止，以后怎样再启动

### 怎样保持停止

1. **开机自启、守护、日志轮转都已取消。** 合并时执行了 `./start.sh disable`，crontab 里本目录的 3 行（`@reboot … start`、`watchdog`、`rotate`）被去掉。
   - 原来的行保存在 `/root/merge-migrate/runs/<时间>/backup/source/crontab.mine`（完整的 crontab 在同一目录的 `crontab.full`），回滚时原样放回原来的位置。
   - crontab 里其他目录、其他任务的行不受影响。
2. **人为停止标记 `run/stopped` 第一行写明了合并。**
   - 守护（watchdog）看到这个标记就不会拉起程序。
   - 在程序目录执行 `./start.sh status` 会显示：`人为停止中（… merge-migrate：全部账户已迁到新服务器 TARGET（…），本机保持停止 …）`。
3. **账户目录已经移到 `auth/.merge-migrate-<时间>/`。** 万一有人或别的自启方式把程序启动了，SOURCE 也不会运行任何账户。
4. **程序目录里有说明文件 `MERGED-TO-NEW-SERVER.txt`**，写明发生了什么、备份在哪里、怎么撤销。

SOURCE 的程序、.env、管理令牌、`runtime/` 都没有删除，也没有改动。

### 以后怎样再启动

- **想把账户搬回 SOURCE、恢复合并前的样子**：运行 `bash /root/merge-migrate.sh rollback`。这是唯一安全的办法，见第六节。
- **只想让 SOURCE 的程序先跑起来、不带账户**，例如多服务器功能做好后，让它当主控服务器：

  ```
  cd /www/wwwroot/Chat2API/build
  ./start.sh start      # 启动程序（去掉人为停止标记），账户目录是空的，不会运行任何账户
  ./start.sh enable     # 恢复开机自启与守护
  ```

  想再停下，执行 `./start.sh stop`，再执行 `./start.sh disable`。

  只要没有手动把账户放回去，这样做之后仍然可以用 rollback 撤销合并。但**回滚之前必须先执行 `./start.sh stop` 把 SOURCE 停下**；忘了的话，回滚会在一开始拒绝并提示这条命令，见第六节。
- **多服务器功能做好后**，要把账户迁回来，请用那个功能（它会用 TARGET 上最新的账户文件），**不要**手动把 `.merge-migrate-<时间>/` 里的旧副本放回去。到那时我们会给出具体步骤。

## 八、不要做的事

- 不要在 TARGET 上运行这个脚本，也不要在两个终端里同时运行 apply 或 rollback。
- apply 或 rollback 进行中，不要手动启动、停止任何一台服务器。停下之后也不要手动启动，按提示运行 apply 或 rollback。
- 不要把 `auth/.merge-migrate-<时间>/` 里的账户目录手动放回 `auth/`，否则同一个账户会在两台服务器上同时运行，也就是用两个 IP 登录。
- 不要在 TARGET 管理页点“重新平均分配”，也不要改 TARGET 的端口段，否则账户会换端口，也就是换 IP。
- 合并期间不要在两边添加、登录、删除账户，也不要改 IP 池设置。
- 不要删除 `/root/merge-migrate/` 和 `/root/split-migrate/`：回滚要用到里面的记录。
- 不要删除锁文件 `.lock`。删掉也解除不了别的进程占着的锁，只会让两个实例同时改动。
- 不要对旧的拆分运行 `split-migrate.sh rollback`。合并之后它会提示“没有可回滚的 apply 记录”，这是正常的；要撤销，请用本脚本的 rollback。
- 没看懂提示之前，不要用 `ALLOW_*`、`TARGET_GONE` 这些放宽检查的开关。

## 九、文件位置

| 位置 | 内容 |
|---|---|
| SOURCE `/root/merge-migrate.sh` | 脚本 |
| SOURCE `/root/merge-migrate/runs/<时间>/` | 这次合并的记录：`apply.log`、`rollback.log`、SOURCE 的 crontab 与 .env 备份、TARGET 文件备份的副本、快照、核对结果。其中有两边 .env 的副本，回滚后还有取回的账户凭据，所以文件都是 600 权限、目录是 700，不要拷给别人 |
| SOURCE `/root/merge-migrate/current` | 指向进行中或已完成的那次合并；回滚完成后删除 |
| SOURCE `/root/merge-migrate/target` | TARGET 地址（默认取自 `/root/split-migrate/target`） |
| SOURCE `/root/split-migrate/current.merged-<时间>` | 被屏蔽的拆分记录；回滚时改回 `current` |
| SOURCE `…/build/auth/.merge-migrate-<时间>/` | SOURCE 全部账户目录的备份（合并前的旧副本） |
| SOURCE `…/build/run/stopped`、`…/build/MERGED-TO-NEW-SERVER.txt` | 人为停止标记、说明文件 |
| TARGET `…/build/merge-migrate-backup-<时间>/` | TARGET 合并前的 .env、分配表、登记表等的备份 |
| TARGET `…/build/merge-migrate-returned-<时间>/` | 回滚时从 TARGET 移出的账户目录（只有回滚后才有） |

## 十、可选开关（一般不用设）

- `TARGET=root@<新服务器IP>`：默认用拆分迁移时记下的地址。第一次运行后会记在 `/root/merge-migrate/target`；之后如果指定了不同的地址，脚本会拒绝执行。
- `TARGET_SSH_PORT=22`：TARGET 的 SSH 端口。
- `IP_URL=https://api.ipify.org`：测试出口 IP 用的服务。如果它本身不可用，可以换一个。
- `YES=1`：不再询问 yes。要求输入 TARGET 地址的那种确认，不受这个开关影响。
- `ALLOW_OWN_PROXY_FAIL=1`：账户自己设的代理在 SOURCE 上能用、从 TARGET 上不通时，仍然继续合并。这些账户搬过去后连不上，但 IP 不会变。
- `ALLOW_NEWCOMER_REASSIGN=1`：只用于回滚，见第六节。
- `TARGET_GONE=1`：只用于回滚，并且只在 TARGET 永久连不上时使用，见第六节。

## 十一、测试情况

在本地的模拟环境里验证过：两套程序目录、模拟代理（每个端口返回固定的 IP）、模拟 SSH。

- 按“拆分之后”的状态：SOURCE 有 33 个账户（其中 2 个自带代理），TARGET 有 30 个账户，两边各有一个停用端口。
- 用最终版脚本走了完整流程：粘贴代码块（写出的脚本与发布版逐字节相同，并自动运行了 plan）→ apply（先回答 no 取消，再回答 yes）→ status → rollback → 再 apply 一次。
- 合并后：每个账户的端口都和合并前相同，TARGET 端口段是两段之和，TARGET 只重启了一次。SOURCE 停止、开机自启已取消，守护不会拉起它；拆分记录被屏蔽，`split-migrate.sh rollback` 找不到记录。
- 回滚后：两边的状态（账户、端口、分配表、.env、crontab、拆分记录）和合并前完全相同。
- 所有输出与日志里都没有出现机密。
- 整个过程中每 0.5 秒读一次两边的账户列表：没有任何时刻同一个账户同时在两边载入，也没有任何账户出现在和合并前不同的端口上。
- 两边都换成当前 main（6893ec9）编译的程序，再走一遍同样的流程，结果相同。
- 按第七节的做法验证过：合并后把 SOURCE 空着启动（start、enable），它不载入任何账户，TARGET 不受影响；再停下（stop、disable）也正常。
- SOURCE 在运行时回滚（合并完成后、以及合并做到一半时）：回滚一开始就拒绝，两边什么都没改，TARGET 照常运行；`status` 显示带 `！` 的提示。停下 SOURCE 再回滚，两边回到合并前的状态。
- 按生产上的情况：SOURCE 的分配表里有 13 条旧记录（账户已经在 TARGET 上运行，记录的端口在 SOURCE 段内）。plan 通过并说明数量；合并后每个账户的端口都和合并前相同，这 13 个账户仍用 TARGET 的端口；回滚后两边（包括 SOURCE 分配表里的这 13 条旧记录）和合并前完全相同。另外测了反过来的情况（TARGET 表里有旧记录、账户在 SOURCE 上）和两边都没有这个账户的记录，以及从合并中途回滚。
- 模拟“两台服务器 machine-id 相同”：plan 通过并提示；TARGET 指向本机同一个程序目录：plan 和 apply 都拒绝，什么都不改。
- 容量说明：TARGET 设了 Ultra、Pro、补充池的上限时，各分区上限、已用内存和说明都按上面第四节第 2 步显示；TARGET 开着 PRO_POOL 但没有 Pro 账户、SOURCE 有 Pro 账户时，说明 Pro 分区开始运行、内存会增加，“现在两台合计”按两边现在的峰值算。
- 按生产上的情况：SOURCE 有 2 个程序载入不了的账户目录。合并、apply 的核对与结束说明、status 都只数载入的账户，并单独说明这 2 个目录（搬到 TARGET 后同样不载入）；回滚后与合并前完全相同。
- crontab 里 SOURCE 的行后面还有用户自己的行：回滚后 crontab 与合并前逐字相同；合并后又加了一行、并在 SOURCE 上执行过 `./start.sh enable` 时，回滚把本目录的行放回原来的位置，新加的行留在最后。
- apply 在移动账户目录时中途停下、之后 SOURCE 被启动：回滚拒绝，并把号池里的账户说成“合并名单里的账户”；合并后在 SOURCE 上新加了账户再启动：说成“不在这次合并名单里的账户”。停下 SOURCE 后回滚，两边回到合并前的状态。
- 开发过程中，还测过中途在每一步出错或被强行结束后继续、各种拒绝情况、各阶段回滚等场景。

在模拟环境里**测不到**的情况：

- 真实的 systemd、宝塔进程守护、开机自启；
- 真实 SSH 的密码输入与连接复用；
- 约 4700 个账户时的实际耗时和内存。

plan 给出的停机时间和容量说明都是估算。
