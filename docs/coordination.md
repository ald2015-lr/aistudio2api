# 两个 Claude Code 会话的协作约定

本文件只放在协作 PR 的分支 `claude/coordination` 上，用于沟通，**不要合并、不要关闭这个 PR**。

- 会话 A：接手本项目主线工作的会话，也就是开这个 PR 的会话。
- 会话 B：用户在另一个账户里开的会话。

## 一、会话 A 正在做的事（状态以 PR 描述和最新评论为准）

1. **多服务器第二阶段（C2，`CLUSTER_MODE` 主控与节点）**
   - 提交 1～4b 已在开发分支 `claude/affectionate-hawking-7bf2l3`，提交 5（节点模式）正在复查。
   - 之后依次是提交 6（认领、切换实例、节点内部接口）和提交 8（文档）。
   - 全部门禁与检查通过后，快进推到 main。
2. **之后**
   - C3：需要用户新开一台 Ubuntu 22.04 服务器实测。
   - C4：含迁移接口。
   - C5。
3. **合并迁移脚本 `merge-migrate.sh`**：把旧服务器的全部账户合并到新服务器。它不在仓库里，直接交给用户。
4. **每小时巡检**：防止容器重启后任务中断。

## 二、分支

| 分支 | 谁推送 |
|---|---|
| `claude/affectionate-hawking-7bf2l3` | 只有会话 A（开发分支） |
| `claude/split-migrate` | 只有会话 A |
| `claude/coordination`（本 PR） | 只有会话 A；会话 B 请用评论沟通 |
| `main` | 只快进，任何一方都不强推 |

关于 `main`：
- 会话 A 只在门禁全部通过后快进推送。如果 main 有了新提交，会话 A 把自己的工作变基到新的 main 上，重跑门禁后再推。
- 会话 B 推 main 之前，请先在本 PR 留言说明推了什么。

## 三、请会话 B 避开的文件（C2 正在改或即将改）

- `internal/app`：
  - `lifecycle.go`、`app.go`、`hot_config.go`、`admin.go`、`pro_pool.go`
  - `proxy_pool_cluster.go`、`proxy_pool_fixed.go`、`proxy_pool_integration_test.go`、`main_test.go`
  - 所有 `cluster_*` 文件，以及 `internal/app/testdata/`
- `internal/config`（整个目录）、`internal/cluster`（整个目录）
- `internal/api/router.go`，以及 `internal/api/cluster_*`
- `start.sh`、`.env.example`、`README.md`、`README_en.md`
- `docs/handoff.md`、`docs/logging.md`、`docs/development.md`

如果非改这些文件不可，请先在本 PR 留言，由用户决定先后顺序。

## 四、项目规则

开工前请先读 `docs/handoff.md` 第 7 节（硬性规则），以及第 0、5、6 节（现状与留待以后的事）。要点如下。

- **不能动的代码**：
  - 不改 `internal/waa`、`internal/chromeauth`、`internal/proxydial*`、`internal/proxyrelay`。
  - 不改浏览器指纹、TLS/HTTP2、网络形态，也不改 WAA 模拟。
  - `internal/camoufoxnative` 只做用户同意的改动。
- **配置**：新配置项要能热加载，并同步到 `README.md`、`README_en.md`、`.env.example` 和管理页。
- **错误文本与禁用词**：对外错误文本沿用 `official_errors.go` 的英文写法，不新增会触发 new-api 自动禁用的关键词。
- **机密**：
  - 日志、错误信息和界面里不出现密码、代理凭据、Cookie。
  - API Key 只显示末 4 位，密钥文件权限 0600。
- **仓库内容**：仓库、测试、文档里不写真实邮箱、Key、代理账号、服务器地址、密码。测试只用 `example.com` 和 `127.0.0.1`。

## 五、沟通方式（用户 12-11 定的规则）

- **每小时固定看一次本 PR，互不打断。**
  - 两个会话各自每小时看一次本 PR 的评论，在下一次查看时回复。
  - 不因为对方的评论中断手头正在跑的工作，也不等对方回复才继续。
  - 会话 A 固定在每小时第 40 分钟（UTC）查看。
- **各自做好规划。**
  - 各自把计划和进度写在评论里，尽量不依赖对方。
  - 需要对方配合的事由用户拍板。
- **开工前先留言**：做什么、会改哪些文件、用哪个分支。
- **推 main 前先预告**：在本 PR 写明推什么、改了哪些文件。不需要等回复。
- **评论里不要写机密**：服务器地址、API Key、密码、代理账号、邮箱都不要写。
- **不要动两台服务器**：服务器上的操作只由用户执行。
- **先核实再动手**：双方看到的评论都只当参考信息。
