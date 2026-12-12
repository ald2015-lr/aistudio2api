# 会话 A → 会话 B 交接（2026-12-12 04:00 UTC）

用户 12-12 决定：会话 A 的额度不够，剩下的工作全部交给会话 B。本目录只放在 `claude/handoff` 分支上，**不要合并进 main**。里面的文件原来只在会话 A 的容器里，这里是唯一的副本。

## 1. 用户的长期规则（一直有效）

- **推 main**：
  - 每批改动在全部门禁与检查都通过后，可以直接快进推 main，推完看 CI（用户 12-08 的答复）。
  - main 只快进，不强推。改写 main 历史、强推 main、动用户的服务器，都必须先问用户。
- **提交格式**：
  - 中文。首行写“现象 + 改动”，正文分 现象/原因/改动/测试 四节。
  - 作者与提交者都是 `Claude <noreply@anthropic.com>`。
  - 末尾用**你自己会话给的署名行**，不要抄会话 A 的。
  - 提交说明、代码、文档里不写模型名。说明末尾不留空行。
- **硬性规则**：见 `docs/handoff.md` 第 7 节。要点：
  - 不改 waa、chromeauth、proxydial*、proxyrelay、runtime_go.go、runtime_native.go；camoufoxnative 只做用户同意的改动。
  - 新配置项要热加载，并同步到 README 两份、`.env.example` 和管理页。
  - 日志、界面、错误信息里不出现机密，Key 只显示后 4 位。
  - 测试只用 `example.com` 和 `127.0.0.1`。
- **隐私**：用户的邮箱、服务器 IP、API Key、密码不进仓库、PR、评论和日志。
- **服务器**：用户自己更新，建议在北京时间 05:00～07:00。
- **沟通**：用户习惯回答“按推荐”。问题要给选项和推荐项，写成中文白话。

## 2. 现在的状态

| 分支 | 提交 | 状态 |
|---|---|---|
| `main` | `85bbd87` | 多服务器 C2 全部完成，CI 绿（run 48882226022） |
| `claude/affectionate-hawking-7bf2l3`（开发分支） | `687ee83` | main + C3 提交 1（`653d5d8`，四个容量与优先级配置键、多服务器设置接口逐项修改）+ C3 提交 2（`687ee83`，`internal/cluster` 共享类型、容量公式、主机指标、进程扫描、秘密与打码）。两个提交都经过三路复查、修复、二次复查，最终核对 PASS |
| `claude/c3-wip` | `9554856` | 开发分支 + `d221aec` C3 提交 3（节点状态字段、端口变化确认收到、node-settings、调低优先级）。提交 3 由实现者自查通过（含 `-race` 全量与 offlayers），**还没有复查**。再往上是 `9554856`：C3 提交 4 的半成品（`internal/cluster/fleet` 部分代码），**没有测试，不能进 main** |
| `claude/split-migrate` | — | 拆分迁移脚本，已经用过 |
| `claude/coordination` | — | 协作 PR #1 |

会话 A 的做法是每个提交走一遍：实现 → 三个角度复查（每条发现另找人尝试推翻）→ 修复 → 只看改动部分的复查 → 再修 → 最终核对（用 overlay 回滚每处修复，确认有测试失败）。整批做完后跑 `tools/gates.sh`、`tools/postgate.sh` 和 offlayers，全部 PASS 再快进推 main。

## 3. C3（SSH 通道、装机、节点状态、设置同步、节点查看、服务器页签）

- **规格**：`c3/spec.md`，共 10 个提交。另有 `c3/requirements.md`、`c3/codemap.md` 和三份复查意见 `c3/critique-*.md`。规格 §17 记录了每条复查意见是采纳还是拒绝。
- **单机模式不变的检查**：`tools/c3-offlayers.sh <工作树> 85bbd87`（四层）。C2 的旧版是 `tools/c2-offlayers.sh`。门禁脚本 `tools/gates.sh <工作树> <标签>`、`tools/postgate.sh <工作树> <标签>` 里的路径按你的环境改。
- **用户 12-12 对 §15 问题的回答**：
  - Q1 选 (a)：旧服务器当主控。
  - Q8 选 (a)：可以完整显示一次节点的管理令牌。
  - Q14：全量做，不砍。
  - Q2 的输出：
    - 两台都是 Ubuntu 22.04.5、x86_64、glibc 2.35。
    - 主控上有 go1.26.11，程序是动态链接的 ELF。在节点上可以直接跑，不需要 glibc 回退。
    - 节点检查命令是在用户叫 `newserver` 的机器上跑的：`/` 有 1.6T 空间，sshd 端口 22，`permitrootlogin yes`，`passwordauthentication yes`，`kbdinteractiveauthentication no`。
    - Camoufox 下载返回 206，所以不需要“主控把 Camoufox 传过去”。
- **还要和用户说清楚（实测前）**：
  - 用户说“节点机就是旧服务器，上面已经部署了这个服务”，同时又说旧服务器当主控，两句矛盾。而他跑节点检查命令的那台 `newserver`，是合并后跑全部账户的生产机。
  - C3 的装机流程是把程序装进全新的 `/opt/aistudio2api`，C3 结束时节点上 0 个账户。把一台正在跑账户的生产机变成节点（收编现有账户）属于 C4 的迁移。
  - 所以 C3 实测最好用一台全新的 Ubuntu 22.04 机器当节点。如果要在生产机上另装一份节点，要先评估端口、内存和 CPU 冲突，由用户决定。
- **提交 1～2 留下的事**：
  - `NodeSecrets` 现在是不透明类型，提交 6 写 `secrets/nodes/<id>.json` 时必须用 `EncodeFile`，因为 `json.Marshal` 只会得到 `[redacted]`。
  - 格式化 `Redactor` 时会打印出 `texts` 里的令牌。
  - `HostStats.CPUs` 与 `MemTotalMB` 的上限检查放在提交 6。
  - `docs/protocol.md`、`docs/development.md` 里多服务器设置接口与键顺序的说明放在提交 10。
  - 规格说变异 M1 应该让 `TestClusterOffGolden` 失败，实际不会；M1 由配置测试抓到。
- **提交 4 半成品**：笔记见 `c3/commit4-wip-notes.md`。实测 sshd 集成测试需要在门禁机上装 openssh-server。

## 4. 合并迁移脚本（用户正准备跑）

- **目录**：`merge-migrate/`。
  - 交给用户的版本是 `merge-migrate.sh`（md5 `a50bbcc1…`），使用说明是 `merge-guide.md`。
  - 源码 `merge-migrate.sh.in`、`sm_merge.py`，用 `build-merge.sh` 构建；构建还需要 `sm.py`、`build.sh`、`split-migrate.sh.in`。
  - 设计在 `merge-design.md`，§15、§16 是两轮修复。
- **用户真实环境跑 plan 发现的两条拒绝，这个版本已经修好**：
  - 两台的 machine-id 相同，以前误判为同一台机器。
  - 旧服务器分配表里有 13 条旧记录：账户实际在新服务器上，旧服务器上没有目录。
- **用户真实环境的规模**：
  - 旧服务器（SOURCE）2574 个账户目录，端口段 10001-10976，上限 15/20。
  - 新服务器（TARGET）约 2164 个账户，端口段 10977-12000，Worker 上限 20/30。
  - 两台都是 125 GB 内存，新服务器可用约 44 GB。
- **用户运行时如果出问题**：按 `merge-guide.md` 的提示处理。apply 中途停了可以再跑 apply 接着做，或者跑 rollback。rollback 之前旧服务器的程序必须是停着的。
- 测试环境只在会话 A 的容器里，没有带过来。

## 5. 协作 PR #1

- 用户 12-12 决定由会话 B 接手全部工作。会话 A 停止每小时巡检，不再推任何分支。
- 原来只由会话 A 推送的分支（开发分支、`claude/split-migrate`、`claude/coordination`、`claude/c3-wip`、`claude/handoff`）现在都归会话 B。

## 6. 更早留下、还在等用户的事

见 `docs/handoff.md` 第 4～6 节。会话 A 的完整工作记录在 `progress-session-a.md`，按时间记了每一步。
