# merge-migrate.sh — design

Merge every account from SOURCE (old server, where the script runs as root) into TARGET (new server), run everything
on TARGET, and leave SOURCE stopped with autostart disabled. Every account keeps its fixed IP-pool port (= exit IP).
Built from `merge-migrate.sh.in` plus the shared `sm.py`, in the same style as `split-migrate.sh`.

Reference points this design was checked against:
- `split-migrate.sh.in` (1169 lines), `sm.py` (2010 lines), `build.sh` in `/home/user/claude-work/split-migrate/`.
- The app at main `6893ec9`. `start.sh` and `internal/app/proxy_pool*.go` have not changed since the split binary
  (`d37684c`).
  - `/api/status`, `/api/config` and `/api/accounts` gained fields only (`quota_probe`, `quota_probe_limit`,
    `unreachable_1h`).
  - `.env` has a new key, `QUOTA_PROBE_LIMIT`. sm.py `CONFIG_KEYS` does not know it. That doesn't matter, because merge
    only edits the range and `AUTO_START` lines (see §10).
- The harness `/tmp/claude-0/s/525252593072/scratchpad/smh`: fake ssh, fake proxy on 31001-31024, and
  `src/` and `tgt/` app dirs. Its final state is rolled back: all 61 accounts on SOURCE, TARGET stopped and empty.
  Notes:
  - `tgt/runtime/proxy-pool-fixed.json` is a leftover junk table (range 1-2).
  - There is no `crontab` binary in this container.

---------------------------------------------------------------------------------------------------------------------

## 0. Invariants (each one is enforced by a named check below)

| # | Invariant | Enforced by |
|---|-----------|-------------|
| I1 | Every account keeps its fixed port. SOURCE accounts use the port from SOURCE's final fixed table; TARGET accounts use the port from TARGET's final fixed table. "Final" means the file read after that side has stopped. | `mergefixed` builds the union table. `mverify pre` and `mverify post` compare every account. The log check requires `段外重分=0`. |
| I2 | An account never runs on two servers at the same time. | Gate **G-SRC** runs before any account dir is placed on TARGET, before TARGET starts, and before the generation service starts. In rollback, moved dirs are removed from TARGET (R_MCLEAN) before SOURCE restarts. `TARGET_GONE` needs a typed confirmation. |
| I3 | After the merge, TARGET's range is the union of the two adjacent ranges. There is no gap, no overlap, and no port appears in both fixed tables. | `mselect` (plan and apply), `mergefixed` (post-stop). |
| I4 | No account is present on both servers. | `mselect` (dirs and loaded IDs), re-probe in `transferred` and `target_stopped`, R_MINSTALL collision check, `mergefixed` (table IDs). |
| I5 | Every step can be resumed. | Phases, plus markers inside phases (§6). |
| I6 | Full rollback. Accounts go back to SOURCE and SOURCE runs with its old range. TARGET goes back to its own accounts, range and table, and runs again. The split run is unblocked. Cron lines are restored exactly. | §8 |
| I7 | During the merge, the old split run cannot be rolled back. After a merge rollback it is rolled back normally. | §11 |
| I8 | SOURCE account files are kept on SOURCE. Nothing is deleted on either side. Rollback moves TARGET copies to a `returned` dir. | §6 and §8 |
| I9 | No secret is printed. Covered: proxy URL credentials, admin token, API keys, cookies, `.env` content. | `redact` on every start.sh and log output. Python prints only IDs, ports, counts and hashes. `.env` copies are 0600 and the plan copy is deleted after use. |
| I10 | Until TARGET has passed port verification, its generation service cannot start, even if TARGET reboots or its watchdog fires. | The installed `.env` has `AUTO_START=false` until `done`. `start.sh stop` writes `run/stopped`, so the watchdog does not revive TARGET. |

---------------------------------------------------------------------------------------------------------------------

## 1. Deliverables and build

New files in `/home/user/claude-work/split-migrate/`:

| File | What it is |
|------|-----------|
| `merge-migrate.sh.in` | The template. Contains `@@SM_PY@@` exactly once. The shared bash pieces are copied from `split-migrate.sh.in` and kept textually identical where possible: colors, `step/info/ok/warn/die`, `redact`, `confirm`, `confirm_word`, `py`, `ssh_open`, RLIB, R_CURLIP, `rx/rxi`, phase helpers, R_START, R_STOP, R_LOG, R_AUTOSTART. `split-migrate.sh.in` is **not modified**. |
| `build-merge.sh` | Same structure as `build.sh`, which stays untouched. Checks: `SM_PY_EOF` is not a line in sm.py, `@@SM_PY@@` appears once, and `MERGE_MIGRATE_EOF` is not a line in the output. Writes `merge-migrate.sh` (mode 755) and `merge-paste-block.txt`. Then runs `bash -n` and a python `ast.parse` of sm.py, and prints the line count. |
| `merge-paste-block.txt` | `set +H`; `cat > /root/merge-migrate.sh <<'MERGE_MIGRATE_EOF'` … `MERGE_MIGRATE_EOF`; `chmod 700 /root/merge-migrate.sh && bash /root/merge-migrate.sh plan` |
| `sm.py` (extended) | **Additions only.** New functions plus new entries in `main()`'s `handlers` dict. No existing line is edited, including docstrings. |

Split compatibility gate (implementer must run it):
1. `cp split-migrate.sh /tmp/.../split-migrate.sh.before` before touching sm.py.
2. After the changes: `bash build.sh`, then `diff split-migrate.sh.before split-migrate.sh`.
   - The diff must contain only `>` lines.
   - Every added line must fall inside the embedded sm.py region (between `cat >"$LIB.tmp" <<'SM_PY_EOF'` and `SM_PY_EOF`).
   - Apply the same check to `paste-block.txt`.
3. The harness setup (§13.1) runs the rebuilt `split-migrate.sh` plan+apply. That is the functional regression test.

Python stays 3.6-compatible: stdlib only, no walrus, no `dict |`, no `fromisoformat`. Every new command prints Chinese and
reads paths from argv. `SM_RUN`, `SM_SRC_APP` and `SM_STATE_ROOT` keep their meaning, and `py()` in the template sets them
exactly as split does.

---------------------------------------------------------------------------------------------------------------------

## 2. CLI and UX

```
bash /root/merge-migrate.sh plan       只读：检查两边、给出合并方案、容量说明、从两边经代理测试出口 IP
bash /root/merge-migrate.sh apply      执行合并；任何一步出错立即停止；再次运行从停下的那一步继续
bash /root/merge-migrate.sh rollback   恢复到合并之前（账户回到 SOURCE 并运行；TARGET 恢复原来的账户/端口段/分配表并运行）
bash /root/merge-migrate.sh status     查看两边状态与检查项
```

Environment (header comment, in the same layout as split's):
- `TARGET=root@<新服务器IP>`
  - If unset, the default comes from `$MERGE_STATE_ROOT/target`, then from `$SPLIT_STATE_ROOT/target`.
  - It is saved to `$MERGE_STATE_ROOT/target` on first use.
  - If a saved value exists and the given value differs, refuse (same rule as split).
  - If it differs from split's saved target, print a WARN only.
- `TARGET_SSH_PORT=22`, `SRC_APP=/www/wwwroot/Chat2API/build`, `TGT_APP=`(same as SRC_APP).
- `MERGE_STATE_ROOT=/root/merge-migrate` (variable `STATE_ROOT` inside the script) and `SPLIT_STATE_ROOT=/root/split-migrate`.
  - **Do not read `STATE_ROOT`**: the harness's env.sh exports it for split.
- `IP_URL=https://api.ipify.org`, `START_WAIT=900`, `HOLDER_WAIT=300`, `STOP_WAIT=150`, `QUIET_WAIT=75`, `SM_SSH=ssh`.
- `YES=1` skips yes/no confirmations. It never skips a `confirm_word`.

Relaxing switches. Each one is justified, and there are no others:
- `ALLOW_OWN_PROXY_FAIL=1` (plan and apply)
  - Effect: continue when an account's *own* proxy works from SOURCE but not from TARGET.
  - Justification: own proxies are user-managed and outside the pool. The failure mode is "account can't connect", not
    "account changes IP", so the user may knowingly accept it.
- `ALLOW_NEWCOMER_REASSIGN=1` (rollback only)
  - Effect: accounts added to TARGET during the merged period that sit on SOURCE-range ports stay on TARGET and get a new
    TARGET-range port at restart.
  - Justification: without it, rollback refuses, because the alternative silently changes their IP.
- `TARGET_GONE=1` (rollback only)
  - Effect: skip TARGET when it is permanently unreachable.
  - Guard: needs `confirm_word` with the TARGET host, same as split.

Test-only hooks. They are inert unless set, are not documented in the header, and each is a single guarded line:
- `MM_TEST_STOP_AFTER=<phase>`: in `set_phase`, after the state file is written, `exit 7`.
- `MM_TEST_RB_STOP_AFTER=<marker>`: in `rb_mark`, after the marker is written, `exit 7`.
- `MM_TEST_DIE_STASH=N`: in the stash loop, `die` after N directories have moved.
- `MM_TEST_DIE_PLACE=N`: passed as a 3rd argument to R_MINSTALL, which exits 1 after placing N dirs.
- `MM_TEST_FAKE_RUNNING=1`:
  - Pre-merge generation state is treated as RUNNING on both sides, so the start paths run.
  - After `POST /api/control/start`, a STOPPED or FAILED result is accepted.
  - In rollback, `ensurerunning` is skipped.
  - Reason: the harness has no upstream, so the generation service can never reach RUNNING.
- `MM_TEST_FAKE_MACHINE_ID=<hex>` (round 3): both sides report this machine-id and the TARGET probe looks for the nonce
  under another name, so the one-machine harness looks like two servers installed from one image (§16 F10).

Locks, SSH and output conventions:
- `plan`, `apply` and `rollback` hold fd 9 on `$STATE_ROOT/.lock` (`flock -n`).
- `apply` and `rollback` also hold fd 8 on `$SPLIT_STATE_ROOT/.lock` (`flock -n`) if that directory exists. If the split
  lock is busy, refuse: `split-migrate 正在运行（plan/apply/rollback），等它结束后再运行`.
- `plan` only tests the split lock (`flock -n 8` then release) and reports.
- Every background or child process must close **both** fds (`9>&- 8>&-`): the ssh master, start.sh, and `rx`.
- SSH uses a control master as in split, with `ControlPath=/root/.ssh/mm-%r@%h-%p`.
- Output style: `[步骤 n]`, `[INFO]`, `[ OK ]`, `[WARN]`, `[拒绝]`, `[FAIL]`, `[提示]`, colors only on a tty, Chinese
  full-width quotes. Every `die` that leaves a service down sets `DIE_HINT` to say which service is down and what the
  two options are (apply again, or rollback).
- `plan` and `apply` refuse when a merge run already exists:
  - phase `done`: print `合并已完成（$RUN）；要撤销：bash $0 rollback`.
  - phase not `done`: `plan` says `有进行中的 apply（阶段：X）；运行 apply 继续或 rollback`, and `apply` resumes.

---------------------------------------------------------------------------------------------------------------------

## 3. State layout

```
/root/merge-migrate/                    (0700)
  .lock  target  lib/sm.py  plan/  plan.last.json  status/
  current -> runs/<TS>
  runs/<TS>/                            (0700, all files 0600)
    ts  state  times                    (times: "<phase> <unix>" lines, used to print real downtime at the end)
    src.json                            msrcscan output (no secrets; includes pool_url_sha, s_state, accounts sanitized, dirs)
    tprobe.json  t-status.json  t-accounts.json   survey snapshot of TARGET (sanitized)
    mplan.json                          mselect output (ranges, union, counts, sample ports, own samples, t_state, t_auto ...)
    ip-src.txt ip-tgt.txt ip-result.json own-src.txt own-tgt.txt own-result.json
    split-current                       "<link-name>\t<link-target>" or empty if there was no split current
    backup/source/crontab.full crontab.mine env   (SOURCE .env copy, for AUTO_START restore in rollback)
    s-accounts.pre.json                 SOURCE /api/accounts (sanitized) + snapshot unix time, taken right before stop
    snap/source-fixed.json source-pool.json registries/ catalog/index.json   SOURCE files after stop
    moved-dirs.tsv                      id \t root           (every SOURCE account dir)
    moved.tsv                           id \t port \t kind    (kind: pooled|own|unloaded; port 0 if none) — col 1 = id
    stashing                            marker: stash loop started
    xfer-*.list xfer.sha256  tgt/catalog-pre/blobs.list
    t-accounts.pre.json                 TARGET /api/accounts (sanitized) + time, taken right before TARGET stop
    backup/target/index.tsv files/      local copy of the TARGET backup (taken after TARGET stop)
    tgt/regbase/ tgt/new/{env.start,env.final,proxy-pool-fixed.json,proxy-pool.json,reg/,catalog/}  tgt/env.final.sha
    expected.json                       id -> {side, port, own, own_hash, loaded}; plus ranges, counts
    installing                          marker: R_MINSTALL may have run
    target_start_attempted              marker: R_START was called at least once
    rb/                                 rollback work dir and markers (§8)
TARGET:
  $TGT_APP/merge-migrate-backup-<TS>/   index.tsv files/ new/ rb/ log.offset placing.list installed  (0700)
  <tprimary>/.merge-migrate-<TS>/       staging (hidden, the app ignores dot dirs)
  $TGT_APP/merge-migrate-returned-<TS>/ only after rollback: moved accounts' dirs taken off TARGET
SOURCE:
  <root>/.merge-migrate-<TS>/<id>       stash = the backup directory of SOURCE's account dirs (rename, same fs)
  $SRC_APP/MERGED-TO-NEW-SERVER.txt     human-readable notice (Chinese) — removed by rollback
  $SRC_APP/run/stopped                  start.sh stop mark; first line rewritten by us (§10)
  $SPLIT_STATE_ROOT/current.merged-<TS> renamed split `current` symlink (§11)
```

Notes on the layout:
- Use `$STATE_ROOT/plan/` as RUN for `plan`. `apply` creates `runs/<TS>` and runs the survey inside it, as split does.
- The SOURCE stash is hidden inside each auth root, not in a visible dir. This is deliberate:
  - The rename stays on the same filesystem, so each move is atomic.
  - The app never loads it.
  - It is the proven split mechanism.

  It is made understandable by the notice file, the `run/stopped` first line, and `status`, all of which print the exact path.

---------------------------------------------------------------------------------------------------------------------

## 4. plan (and the survey that apply re-runs)

Steps:

**[步骤 1] 检查 SOURCE**
- Run `py msrcscan "$RUN/crontab.txt" "$RUN/autostart.txt"`.
- The bash side first writes these input files:
  - `crontab -l 2>/dev/null` output.
  - The result of an autostart-candidate scan: `grep -rlsF -- "$SRC_APP"` plus the physical path, over:
    - `/etc/systemd/system /usr/lib/systemd/system /lib/systemd/system`
    - `/etc/supervisor /etc/supervisord.d /etc/supervisord.conf`
    - `/www/server/panel/plugin/supervisor`
    - `/etc/init.d /etc/rc.local`
    - with `timeout 10`.
  - Only paths are listed, never file content.

**[步骤 2] 检查拆分迁移记录** (`$SPLIT_STATE_ROOT`)
- current present and phase `done` → OK. It will be blocked at apply.
- current present and phase not `done` → [拒绝]
  `拆分迁移还没完成（阶段：X）：先完成（split apply）或回滚（split rollback）它`.
- No current → info `没有拆分迁移记录（或已回滚），不需要屏蔽`.
- Split lock busy → [拒绝].

**[步骤 3] 连接 TARGET（只读）**
- `ssh_open`, then `rx "$R_MPROBE" | py tprobe "$RUN/tprobe.json" <endpoint>`. Reuse `tprobe` unchanged.
- `fetch_target` to `t-status.json` and `t-accounts.json` (sanitized).
- `rx 'cat runtime/proxy-pool-fixed.json'` to `$RUN/plan-tfixed.json` (no secrets).
- R_MPROBE is R_PROBE plus these key lines. Never start a key with `ACC` or `PROXY`, because tprobe treats those
  prefixes specially.
  - `MEMTOTAL_KB=`, `MEMAVAIL_KB=`, `NPROC=`, `LOADAVG=`
  - `RSS_KB=` (app VmRSS), `CFX_N=` and `CFX_RSS_KB=` (sum of VmRSS over `pgrep -f "^$T_APP/runtime/camoufox/"`, both the
    logical and physical path)
  - `ENVKEYS=` comma-separated **names only** from `/proc/<tpid>/environ`, filtered to
    `^(PROXY_POOL_[A-Z_]+|AISTUDIO_AUTH_STATES|LISTEN_ADDR|PROXY|AUTO_START|CLUSTER_MODE)$`
  - `CLUSTER=1` if `runtime/cluster` exists or `dv CLUSTER_MODE` is non-empty
  - `MSTAGING_N=` and `MSTAGING_LIST=` for `<root>/.merge-migrate-*` dirs that hold credentials
  - `MACHINE_ID=` from `/etc/machine-id`, `BOOT_ID=`, `NONCE_SEEN=0|1` (only when the nonce path is passed, §16 F10), `APP_REAL=` (`pwd -P`)
  - `APIKEY_SHA=` (`dv PROXY_API_KEY | sha256sum | cut -c1-16`; empty if unset)
  - `WWL=` and `MAW=` (`dv WARM_WORKER_LIMIT`, `dv MAX_ACTIVE_WORKERS`)
  - `READY_LINE=` (from the last `协议运行时就绪 | 账户=N | 耗时=X` log line, digits and duration only, via `redact`)

**[步骤 4] 计算合并方案**
- Run `rx 'api GET /api/config' | py mselect "$RUN/tprobe.json"`. TARGET's config is read from stdin and compared in
  memory only.
- Outputs: `mplan.json`, `plan-merged.json` (a dry run of `mergefixed` on the live SOURCE file plus `plan-tfixed.json`),
  and a printed plan. Exit code 3 if there are refusals.

**[步骤 5] 预演 TARGET .env**
- Same pattern as split's `plan_env_check`:
  1. `rx 'cat .env'` into a 0600 temp file.
  2. `py mbuildenv <tmp> <out.start> <out.final> <ustart> <uend>`.
  3. Delete all temp files.

**[步骤 6] 出口 IP 测试**
- Pool sample ports: up to 3 ports from the **SOURCE range** that have accounts and are not excluded (head, middle, tail).
  For each:
  - Locally: `py proxyconf P | curl_ip P >> ip-src.txt`.
  - On TARGET: `py proxyconf P | rxi "$R_IPTEST" P >> ip-tgt.txt`.
  - Then `py ipcmp` (reused). Any failure → [拒绝]. There is no skip switch; use `IP_URL=` if the echo service is the
    problem.
- Own-proxy samples: up to 3 distinct `own_hash` values among own-proxy accounts in a USABLE state. For each:
  - `py mownproxyconf <hash>` prints `proxy = "<url>"` from SOURCE `/api/accounts`, in memory only.
  - Pipe it to `curl_ip` locally and to `rxi` on TARGET.
  - `py mownipcmp own-src.txt own-tgt.txt own-result.json` applies these rules:
    - SOURCE fails → WARN only (the proxy is already dead on SOURCE).
    - SOURCE ok and TARGET fails or differs → [拒绝] unless `ALLOW_OWN_PROXY_FAIL=1`.
  - Display label: `账户自己的代理 #k（n 个账户，例如 accX）`. Never show the host or credentials.

**[步骤 7] 容量与停机说明**
- Printed by `mselect` from `src.json` and `tprobe.json`.

### 4.1 Checks in `msrcscan` and `mselect`

Every item is a `[拒绝]` unless marked WARN or note.

**SOURCE**
- S1. Call `collect_source()` with `os.environ["ALLOW_SRC_STATE"]="1"` set in-process, so a non-RUNNING generation state
  is info, not a refusal. Every other problem it returns is a refusal. That includes: pool not static+fixed, `.env`
  range or URL differs from live, hard env overrides (`PROXY_POOL_*`, `AISTUDIO_AUTH_STATES`, `LISTEN_ADDR`, `PROXY`),
  `--auth/--listen/--proxy` arguments, and `service_restart_required`.
  - Do **not** call `cmd_srcscan`. Its `.split-migrate-*` stash refusal is wrong for merge, because the split's SOURCE
    stash is an expected leftover. Report it as a note with its account count instead.
- S2. `fixed.unassigned > 0` → refuse: `有 N 个走 IP 池的账户没有固定端口`.
- S3. `fixed.reserved > 0` → refuse: `SOURCE 有新账户正在登录/导入`.
- S4. A loaded account with no directory in any auth root → refuse. An auth root that is itself an account → refuse.
  The same account dir name in two roots → refuse.
- S5. A `<root>/.merge-migrate-*` dir that holds credentials → refuse: `上次合并留下的暂存目录…，先对那次运行 rollback`.
  If empty → note.
- S6. `fixed.transitional > 0` → note only: `过渡中的 Worker 会在 TARGET 上直接用固定端口（与 SOURCE 下次重启相同）`.
  Split refused here. For merge the fixed port is unchanged, so this is not an IP change.
- S7. Other autostart candidates → WARN with the list: crontab lines not ours that mention the path or `aistudio2api`,
  printed via `redact` and cut to 200 chars, plus the systemd/supervisor/BT files found. The message:
  `这些可能在 SOURCE 停止后把它拉起；apply 会观察 QUIET_WAIT 秒，被拉起就停下。即使以后被拉起，SOURCE 账户目录已经移走，不会运行任何账户`.
- S8. Generation state not RUNNING → info. It is recorded as `s_state`, and rollback restores it.
- S9. `CLUSTER_MODE` set or `runtime/cluster` present on SOURCE → refuse (forward safety).

**TARGET**
- T1. `APP_OK`, the tools (`curl tar sha256sum base64 sed grep`), and an executable `aistudio2api` → refuse if any is missing.
- T2. `RUNNING=1` is required: `TARGET 上的程序没有在运行（合并需要读取它的运行状态）`.
- T3. `BADROOT`, `ROOTACCOUNT`, split `STAGING` (`.split-migrate-*` in a TARGET root), and `MSTAGING_N > 0` → refuse.
- T4. `ENVKEYS` contains a hard key (`PROXY_POOL_*`, `AISTUDIO_AUTH_STATES`, `LISTEN_ADDR`, `PROXY`, `CLUSTER_MODE`) →
  refuse: `TARGET 进程环境变量里设置了 X（优先于 .env，重启后会不同）`. If only `AUTO_START` → WARN.
- T5. `CLUSTER=1` → refuse.
- T6. TARGET `/api/status` checks:
  - `proxy_pool.mode == static` and `fixed.mode == static`.
  - `endpoint` equals SOURCE's.
  - `fixed.unassigned == 0` and `fixed.reserved == 0`.
  - Live range equals config range.
- T7. TARGET `/api/config` checks:
  - Pool mode `static` and `proxy_pool_fixed is True`.
  - `url == SOURCE url` (compared in memory; message `PROXY_POOL_URL 不同（内容不显示）`).
  - `service_restart_required` is false.
  - `proxy_pool_fixed_auto_replace` differs from SOURCE → WARN: `合并后按 TARGET 的 N`.
- T8. Free disk under the TARGET primary must be at least `2 × transfer bytes + 200 MB`.
- T9. Same machine (changed in round 3, see §16): survey writes a random nonce file into its own run directory and the
  probe reports `NONCE_SEEN=1` when TARGET reads the same content at the same path. `NONCE_SEEN=1` **and** `APP_REAL`
  equal to SOURCE's `realpath(SRC_APP)` → refuse. `NONCE_SEEN=1` with another path → INFO (the harness case). Equal
  `MACHINE_ID` without the nonce → INFO only (servers installed from one image share a machine-id).
- T10. TARGET's `PROXY`, or own proxies of TARGET accounts, point at a pool port in the SOURCE range → note: after the
  merge they share an IP on the same server, which was the pre-split situation.

**Both**
- B1. Ranges: `S=[s0,s1]`, `T=[t0,t1]` taken from live config.
  - Overlap → refuse `两边端口段重叠`.
  - Not adjacent (`s1+1 != t0` and `t1+1 != s0`) → refuse: `两边端口段不相邻（中间的 X-Y 会新加入 TARGET 的端口段）`.
  - Union `U=[min, max]`.
- B2. Account dir names on both sides (the SOURCE dirs list against the TARGET `ACC` list) → refuse, listing up to 5.
  Loaded IDs on both sides → refuse.
- B3. Dry run of `mergefixed` on the SOURCE live file and TARGET's file. Any refusal from it (account live on both sides
  with an entry in both tables, entry outside its side's range, port in both) → refuse with its message. Entries in both
  tables are classified first (§16, F11); only the "both live" class refuses, the others are INFO counts.
- B4. Halted auto-replace on either side (`auto.halted_at`) → WARN: `合并后保持熔断，需要时在 TARGET 管理页恢复自动换`.
- B5. Pool-port IP sample and own-proxy sample, as in step 6.

### 4.2 Plan output: plan text, capacity note, downtime

Printed by `mselect`, then by bash at the end.

```
代理主机：http://x.x.x.x（只显示协议和主机）
SOURCE 端口段 s0-s1（a 个端口） + TARGET 端口段 t0-t1（b 个端口） → 合并后 TARGET 端口段 U0-U1（a+b 个端口）
账户（可用 = ready/busy/cooldown/proxy_paused）：
  号池     SOURCE 可用/全部   TARGET 可用/全部   合并后 可用/全部
  normal   …
  合计     …
  SOURCE：走 IP 池 p 个、自己的代理 o 个、账户目录里没有载入的 u 个；固定分配表里不在号池的记录 k 个（随合并带过去）
  TARGET：走 IP 池 … 自己的代理 … ；固定分配表不在号池的记录 …
每个端口的账户数：SOURCE 段 min-max，TARGET 段 min-max（合并不改变任何端口上的账户）
停用（换 IP）端口：SOURCE x 个、TARGET y 个（合并后照旧停用）

容量（请判断 TARGET 能否承载全部账户）：            （round 3 text, §16 F13; informational only, no WARN）
  TARGET：内存 MemTotal X GB，可用 MemAvailable Y GB，已用约 U GB（MemTotal - MemAvailable）；CPU N 核，负载 l1/l5/l15
          程序 RSS r MB；浏览器进程 k 个，RSS 相加约 c MB（每个浏览器有多个进程，相加时共用的内存被重复计算，比实际占用大得多）
          Worker 上限（常驻/峰值）：普通 w/m，Ultra …，Pro …[（没有 Pro 账户，不运行）]，补充池 …；峰值合计 P
  SOURCE：内存 …，已用约 U' GB；程序 RSS …；浏览器进程 …（同样偏大）
          Worker 上限（常驻/峰值）：…；峰值合计 P'
  合并后 TARGET 有 N 个账户（现在 n 个）。内存主要花在运行中的 Worker 上（每个 Worker 一个浏览器），同时运行的 Worker 数
  由 TARGET 的 Worker 上限决定、与账户数无关（账户多了只让程序 RSS 略有增加）：
    - 不改 TARGET 的上限：内存大致保持现在的水平（已用约 U GB）
    - 但两台合计的峰值 Worker 从 P+P' 个变为 P 个，总吞吐大约降到现在两台合计的 P/(P+P')（不改设置时）
    - 要保持两台合计的吞吐，就在 TARGET 管理页把各分区上限调到两边之和（…）
      这样大约还要 SOURCE 现在的已用内存（约 U' GB …）；TARGET 现在可用 Y GB：够 / 不够（差约 … GB）
    - 粗略估计：每个 Worker 约 U/P GB（TARGET 已用内存 ÷ 峰值合计 P，含程序与系统本身；只是估计）
停机：
  TARGET 会重启一次（停止 → 装入合并后的分配表 → 启动并逐个核对端口 → 启动生成服务）：
    TARGET 上 n 个账户停机约 X 分钟（按上次启动耗时 / 账户数估算；没有记录时写“几分钟”）
  SOURCE 上 N 个账户从 SOURCE 停止到 TARGET 生成服务启动期间不可用（另加传输约 t 秒）
  合并后 SOURCE 保持停止，对外服务只剩 TARGET：调用 SOURCE 的客户端/反向代理要改到 TARGET
  TARGET 的 API Key 与 SOURCE 的【相同/不同】（只比较摘要）
  SOURCE 本机的运行数据不迁移：请求记录/用量统计（runtime/requests.db）、SOURCE 生成的媒体链接（MEDIA_BASE_URL）在 SOURCE 停止后失效
  合并期间不要在两边添加、登录、删除账户，不要改 IP 池设置
抽样测试端口：…   账户自己的代理抽样：…
```

Downtime estimate: `READY_LINE` gives TARGET's `耗时 d` for `账户=n`, so the estimate is `d × (n+N)/n + 90 s stop + 30 s`.
Round up to whole minutes. If parsing fails, print `几分钟`.

When there are no refusals, `msaveplan` writes `plan.last.json` with `{created, target, s_range, t_range, union, s_count,
t_count}`. Then: `ok "plan 检查全部通过。apply 会按这个方案执行：bash $0 apply"`.

---------------------------------------------------------------------------------------------------------------------

## 5. apply: start

1. If `current` exists, resume (§6). Re-open SSH. Skip the survey.
2. Otherwise:
   1. Require `plan.last.json`.
   2. Create `runs/<TS>` (`state=new`).
   3. Run `survey` (all of §4, including the IP tests).
   4. If the survey fails → `rm -rf RUN` and die `检查没有通过，没有做任何改动`.
   5. If `s_range`, `t_range` or `target` differ from `plan.last.json` → `rm -rf RUN` and die `请重新运行 plan`.
   6. Print the action list:
      ```
      将要执行：
        1. 屏蔽旧的拆分迁移记录（$SPLIT_STATE_ROOT/current 改名为 current.merged-TS；rollback 时改回）
        2. 取消 SOURCE 的开机自启与守护（./start.sh disable，原 crontab 行已保存），停止 SOURCE（./start.sh stop），
           观察 QUIET_WAIT 秒确认没有被拉起
        3. SOURCE 全部 N 个账户目录移到 SOURCE 账户目录下的 .merge-migrate-TS/（备份，不删除，程序不载入）
        4. 账户文件传到 TARGET（这期间 TARGET 照常运行）
        5. TARGET 停止 → 装入合并后的固定分配表与 .env（端口段 U0-U1）→ 启动并逐个核对端口 → 启动生成服务
      停机：…（same lines as the plan）
      ```
   7. `confirm "确认合并？"` (YES=1 skips). If cancelled → `rm -rf RUN`.
   8. `ln -sfn RUN current`.
3. Set `DIE_HINT` and run the phases in order: `at_least X || do_X`.

---------------------------------------------------------------------------------------------------------------------

## 6. apply phases

`PHASES=(new backed_up split_blocked source_stopped source_snapshotted source_stashed transferred target_stopped target_prepared target_started target_verified "done")`

Each phase function writes its phase **last**, via `set_phase`, and appends `"<phase> $(date +%s)"` to `times`.

**Gate G-SRC** (bash, local) is named here because several phases call it. It returns a list of problems:
1. `src_running` is false.
2. No camoufox processes match `pgrep -f "^$SRC_APP/runtime/camoufox/"`, for either the logical or physical path.
3. `$SRC_APP/run/stopped` exists.
4. `crontab -l | py croncheck mine "$SRC_APP"` prints nothing.
5. After `source_stashed`: none of the IDs in `moved-dirs.tsv` exist as `<root>/<id>`.

| Phase reached | SOURCE | TARGET | Resume / idempotency | If it dies here (what is down, hint) |
|---|---|---|---|---|
| `backed_up` | Save `crontab -l` to `backup/source/crontab.full`. Save `croncheck mine` to `crontab.mine`. Copy `.env` to `backup/source/env`. Each file is written **only if absent**, because a rerun after the cron change would otherwise record nothing. Record the split current: `readlink` of `$SPLIT_STATE_ROOT/current` and its phase go to `split-current` (empty if none). | – | Read-only. Re-run writes nothing new. | Nothing has changed. Rollback just closes the run. |
| `split_blocked` | If `split-current` is non-empty and `$SPLIT_STATE_ROOT/current` is a symlink: `mv -T current current.merged-$TS`. | – | If `current` is absent and `current.merged-$TS` exists → already done. If both exist → die `拆分记录 current 又出现了（有人新做了拆分？），请人工检查`. | Split blocked. Rollback renames it back. |
| `source_stopped` | (a) If `s-accounts.pre.json` is absent and SOURCE is running: `py msnapacc s-accounts.pre.json "$HOLDER_WAIT"`. This waits until `fixed.reserved == 0` (else die), then saves the sanitized `/api/accounts` and the time. (b) `bash ./start.sh disable 9>&- 8>&- \| redact`, then verify with `croncheck mine` = empty (else die). (c) `bash ./start.sh stop \| redact`, wait up to `STOP_WAIT` for `!src_running`, then check that no SOURCE camoufox remains (else die `SOURCE 进程没有停止` / `SOURCE 还有浏览器进程…`). (d) If `run/stopped` is missing, create it. Replace its first line with `<date> merge-migrate：全部账户已迁到新服务器 TARGET，本机保持停止（说明：$SRC_APP/MERGED-TO-NEW-SERVER.txt）`. (e) Quiet period: poll every 5 s for `QUIET_WAIT` s. If SOURCE is running again or a camoufox appears → die `SOURCE 停止后又被拉起（不是本机 crontab 的守护）：…列出 S7 的候选…；先停用它，再运行 apply 继续`. (f) Write `MERGED-TO-NEW-SERVER.txt`, the "in progress" version (§10). | – | Every sub-step is idempotent: disable twice is fine; stop when stopped prints 未在运行. If SOURCE is stopped and `s-accounts.pre.json` is absent, fall back to `src.json` accounts from the survey with a WARN. | SOURCE is down and TARGET is untouched. Hint: `SOURCE 已停止、开机自启已取消；运行 apply 继续，或 rollback（SOURCE 重新启动、恢复开机自启）`. |
| `source_snapshotted` | Require G-SRC items 1-4. Copy `runtime/proxy-pool-fixed.json` to `snap/source-fixed.json`, `runtime/proxy-pool.json` to `snap/source-pool.json`, the primary registries to `snap/registries/`, and `runtime/model-catalogs/index.json` to `snap/catalog/`. Then `py mlocate "<auth_states>"`, which writes `moved-dirs.tsv` and `moved.tsv` (details below). | – | Re-copies (SOURCE is stopped, so the files are static). | SOURCE down. Same hint. |
| `source_stashed` | Require G-SRC items 1-4. `: > stashing`. For each row of `moved-dirs.tsv`: `mkdir -p <root>/.merge-migrate-$TS`. If the stash already has the id and the root does not → skip. If both have it → die. Else `mv <root>/<id> <stash>/<id>`. Then require G-SRC item 5. Update the notice. | – | Same as split's `do_move_dirs`. `MM_TEST_DIE_STASH` hooks here. | SOURCE down, accounts in the stash. |
| `transferred` | Require full G-SRC. Group by root as split does and build `xfer-*.list` with the WHITELIST files (`account.json storage-state.json camoufox-fingerprint.json runtime-state.json studio-key.json`) found in the stash. `sha256sum` them into `xfer.sha256`. `tar` (with gzip if both sides have it) through `rxi R_UNTAR <tstage>`, then `rxi R_SHACHECK`. Catalog blobs: `py mergecat snap/catalog/index.json /nonexistent tgt/catalog-pre $SRC_APP/runtime/model-catalogs/blobs` is a pre-pass whose only purpose is `blobs.list`. Send those blobs to `<tstage>/.catalog-blobs`. | Re-probe (`R_MPROBE` → `tprobe`) and `py mcollide`: any moved ID present as a TARGET account dir → die `TARGET 上出现了与 SOURCE 同名的账户目录…`. `R_MSTAGE_PREP <tstage>` is split's version without the "TARGET running" refusal: TARGET keeps running and the staging dir is hidden. It removes and recreates the staging dir. | The whole phase re-runs: staging is wiped and re-sent. | SOURCE down. TARGET running, with a hidden staging dir. |
| `target_stopped` | Require full G-SRC. | (a) If `t-accounts.pre.json` is absent and TARGET is running: wait up to `HOLDER_WAIT` for TARGET `fixed.reserved == 0` (else die). Then fetch the sanitized `/api/accounts` and time into `t-accounts.pre.json`, and `/api/status` into `t-status.pre.json`. (b) Re-probe and `mcollide` again. (c) `step "停止 TARGET（TARGET 停机开始）"`, `rx R_STOP`, and verify that `tpid` is gone. (d) `rx R_MBACKUP > backup/target.tar` and extract it to `backup/target/`. R_MBACKUP is split's R_BACKUP with dir `merge-migrate-backup-$TS`, written only if `index.tsv` is absent. Its file list is the same: `.env`, fixed, `proxy-pool.json`, catalog index, and the 5 registries in the primary. | Stop is idempotent. The backup is never overwritten, which is critical because later reruns see modified files. If TARGET is already stopped and `t-accounts.pre.json` is absent, fall back to the survey's `t-accounts.json` with a WARN. | **Both down.** Hint: `SOURCE 与 TARGET 都已停止。运行 apply 继续（会启动 TARGET），或 rollback（两边恢复原样并重新运行）`. |
| `target_prepared` | (a) `py mergefixed snap/source-fixed.json <tgt fixed backup> tgt/new/proxy-pool-fixed.json` also writes `expected.json`. (b) `py mergepool snap/source-pool.json <tgt pool backup> tgt/new/proxy-pool.json`. (c) Build `tgt/regbase` from the backup (split's `tgt_backup_file` logic), then `py mergereg snap/registries tgt/regbase tgt/new/reg` (reused unchanged; ids from `moved.tsv` col 1). (d) `py mergecat snap/catalog/index.json <tgt index backup> tgt/new/catalog $SRC_APP/runtime/model-catalogs/blobs` (reused unchanged). (e) `py mbuildenv <tgt env backup> tgt/new/env.start tgt/new/env.final U0 U1`. (f) Full G-SRC. (g) Pack `tgt/new` and send it through `rxi` into `$TGT_APP/merge-migrate-backup-$TS/new/`. (h) `: > installing`. (i) `rx R_MINSTALL <tstage> <newdir> [${MM_TEST_DIE_PLACE}]`. | R_MINSTALL (§9) installs `.env` (= `env.start`, which has `AUTO_START=false`), the fixed table, `proxy-pool.json`, registries and catalog, then places the dirs. | Steps (a)-(g) are pure functions of frozen inputs. R_MINSTALL is resumable after a partial placement (`placing.list`). | Both down. TARGET files are merged but TARGET is not started. |
| `target_started` | Full G-SRC. `: > target_start_attempted`. | `rx R_START $START_WAIT`. This writes `log.offset` into the merge backup dir, runs `start.sh start`, and waits for `/api/status`. On failure → `target_fail "TARGET 启动失败"`. | If TARGET is already running, skip the start. | TARGET process up with generation STOPPED. No account is running workers. |
| `target_verified` | – | `verify_target pre`: `rx 'api GET /api/config' \| SM_FINAL=… py mverify pre t-status.json t-accounts.json`, retried on exit 6 until `START_WAIT`. Then `log_check_m` (§7). On a problem → `target_fail`: stop TARGET and die. | Rerunning after `target_started` re-verifies, starting TARGET first if it is not running (same as split). | – |
| `done` | Full G-SRC. Write the final notice. | (a) If `t_state` (TARGET pre-merge, from the survey) is RUNNING, or `MM_TEST_FAKE_RUNNING` is set: `POST /api/control/start` and wait (same as split's `do_run_target`). Otherwise keep STOPPED and WARN. (b) `verify_target post`. (c) Final `.env`: `rx 'sha256sum .env'`. If it equals `sha(env.start)`, install `env.final` byte-exact from `new/`. Otherwise (the app or the user rewrote `.env`) fall back to `R_AUTOSTART "$(py envline env.final AUTO_START)"`. Then record `rx 'sha256sum .env'` into `tgt/env.final.sha`. | Each sub-step is idempotent. If generation is already RUNNING, skip (a). | TARGET running and verified. If the generation start fails → `gen_fail` (TARGET process up, ports verified). |

### 6.1 `mlocate`

- Enumerate every non-hidden dir in each SOURCE auth root that contains `account.json` or `storage-state.json`. Exclude
  names starting with `.`.
- The same name in two roots → die.
- `kind` for `moved.tsv`:
  - `pooled`: loaded in `s-accounts.pre`, not own.
  - `own`: loaded and own.
  - `unloaded`: not loaded.
- Port = SOURCE fixed-file entry (0 if none).
- A pooled loaded account with no file entry → die `SOURCE 固定分配表里没有账户 X 的端口`.
- Port mismatch between the file and `s-accounts.pre`:
  - If `file.saved_at >= pre.snapshot_time`: the file wins, and WARN with the list.
  - Otherwise die: `SOURCE 停止前后 N 个账户的端口记录不一致且分配表没有写完（被强制结束？）：…。运行 rollback 让 SOURCE 重新运行，稍后再试`.
  - The same rule applies to TARGET inside `mergefixed`, comparing `t-accounts.pre` against TARGET's backup file.

### 6.2 `target_fail` and gen-fail hints

- `target_fail`: `TARGET 已停止（保证账户不会用错端口）。SOURCE 也是停止状态。运行 bash $0 rollback 恢复到合并前（两边重新运行）；或查明原因后运行 bash $0 apply 继续`.
- `gen_fail`: `TARGET 进程在运行、生成服务停止，账户端口已逐个核对无误（不会用错 IP）。查看 TARGET 的 logs/aistudio2api.log，修好后运行 apply 继续；或运行 rollback`.

### 6.3 End of apply

1. `mstatus`.
2. Real downtime from `times`: TARGET from `target_stopped` to `done`, SOURCE accounts from `source_stopped` to `done`.
3. Then:
   ```
   [ OK ] 合并完成：TARGET 端口段 U0-U1，N+n 个账户在 TARGET 上按原端口运行；SOURCE 已停止并取消开机自启
   [INFO] SOURCE 账户目录备份：<root>/.merge-migrate-TS/（N 个账户，合并前的旧副本，不要手动放回）
   [INFO] 旧的拆分迁移记录已屏蔽（current → current.merged-TS），split-migrate.sh rollback 不会再动这次拆分
   [WARN] 不要在 TARGET 上点“重新平均分配”（账户会换端口 = 换 IP）
   [INFO] 要撤销：bash $0 rollback
   ```

---------------------------------------------------------------------------------------------------------------------

## 7. Verification after the TARGET restart

### 7.1 `mverify pre|post <t-status.json> <t-accounts.json>`

In `pre`, `/api/config` is read from stdin.

Hard problems (exit 5):
- `pre` only, config checks:
  - `proxy_pool.mode == static` and `proxy_pool_fixed is True`.
  - `sha16(url) == src.json.pool_url_sha`, where the SOURCE URL hash was taken live at the survey.
  - Range == U.
  - `auto_replace == mplan.t_auto` (TARGET's own pre-merge value).
- Status checks:
  - `mode == static` and `fixed.mode == static`.
  - Live range == U.
  - `endpoint == src.endpoint`.
- Per account. `expected.json` holds every account dir from both sides: `side`, `port` (the final-table port), `own`,
  `own_hash`, and `loaded` (was loaded pre-stop).
  - For each `loaded` id:
    - pooled: must be present with port == expected.
    - own: must be present, own, with the same `own_hash`.
  - Present, not previously loaded, with a table entry → port must equal it.
  - Present and absent from `expected.json` → hard problem `TARGET 上出现了合并名单以外的账户`.
- Gate (local): G-SRC must pass. TARGET's view alone cannot prove that SOURCE released.

Soft problems (exit 6, retried until `START_WAIT`, then hard):
- Fixed status not yet available.
- `fixed.unassigned > 0`.
- Expected loaded accounts missing.

WARN only:
- Previously unloaded accounts that now load without a table entry (they get a new port, reported as `新分配`).
- Count summary.

Success output:
```
TARGET：账户 X 个（来自 SOURCE a 个、TARGET 原有 b 个；没载入 c 个），端口段 U0-U1，状态 S
[INFO] 校验通过：a 个合并过来的账户与 b 个 TARGET 原有账户的端口与合并前完全相同；SOURCE 已停止、账户目录已移走
```
(a and b count loaded accounts only; unloaded dirs are named in a suffix, §17 R4-1.)

### 7.2 `log_check_m`

Read the log from `log.offset` (R_LOG with the merge dir) and require:
- At least one line containing `IP 池固定分配已开启（沿用分配表）` with `端口=U0-U1`, `段外重分=0`, and `新分配=<n>`, where n is
  the number of expected `unloaded`-and-no-entry accounts that are now loaded. That is normally 0; a mismatch is a WARN only.
- No `原因=端口段变化`.
- No `IP 池端口段变化`.
- No `固定分配记录读取失败`.
- A first-migration line (`IP 池固定分配已开启 | 端口=` without `沿用分配表`) → fail.

Anything that fails → `target_fail`.

---------------------------------------------------------------------------------------------------------------------

## 8. rollback

**Preconditions:**
- `current` exists. Otherwise die `没有可回滚的合并记录`.
- The lock and the split lock are free.
- SOURCE is not running whenever the rollback has to put dirs back (mode M2-M4, or anything in the stash), unless
  `source_restored` is already done. Otherwise die before any change with `cd <app> && ./start.sh stop` (round 3, §16 F12).
- For every `moved-dirs.tsv` row, if the file exists:
  - An id in both `<root>/<id>` and the stash → die. This is a conflict that needs a person to look at it.
  - If phase ≥ `source_stashed`, no id may exist as `<root>/<id>`. Otherwise die
    `账户 X 已经在 SOURCE 账户目录里（被人放回或已被多服务器功能迁回？），本次合并不能自动回滚`.
  - Before that phase, a root-only dir is just a not-yet-stashed account and is fine.

**Modes**, determined from markers:
- **M0**: phase < `source_stopped` and SOURCE was never stopped. Only unblock the split and close the run.
- **M1**: SOURCE touched, TARGET untouched. There is no `installing` marker and phase < `target_stopped`.
  - TARGET only has the hidden staging dir, or nothing.
- **M2**: TARGET stopped by us, but files not installed. Phase ≥ `target_stopped`, and there is no `installing` marker.
- **M3**: TARGET files installed, never started. The `installing` marker exists; there is no `target_start_attempted`.
- **M4**: TARGET started merged. `target_start_attempted` exists (this includes `done`).

**Confirmation:** print exactly what will happen, then `confirm`:
```
回滚会：TARGET【停止并】移出 N 个合并过去的账户、恢复端口段 t0-t1 与分配表并重新启动（TARGET 上 n 个账户停机约 X 分钟）；
SOURCE 放回 N 个账户、重新启动并核对端口、恢复开机自启（原 crontab 行）；拆分迁移记录改回 current
```

### 8.1 Rollback steps

Each step writes marker `rb/<name>` when it completes; `MM_TEST_RB_STOP_AFTER` hooks into `rb_mark`.

**R1 `target_stopped`** (M1 with staging, M2-M4)
- `ssh_open`.
- If TARGET is unreachable (all modes, changed in the review-fix round, see §15):
  - Without `TARGET_GONE=1`: die before any change; the run stays open, so `rollback` finishes TARGET once it is reachable.
  - With `TARGET_GONE=1` + `confirm_word` with the host: skip to R6.
    - M1/M2: the final message says to delete the TARGET staging dir (and, for M2, to `./start.sh start` TARGET) when TARGET is back.
  - M3/M4: the same warning as split applies:
    `TARGET 以后再上线前，必须先停止程序并把这些账户目录移出账户目录`.
- M2-M4: `rx R_STOP`.

**R2 `pulled`** (M4 only)
- `cut -f1 moved.tsv | rxi R_MPULL | tar -C rb/pulled -xpf -`. The tar contains:
  - `accounts/<id>/` WHITELIST files, from the primary or the staging dir.
  - `fixed.json`, `pool.json`, `reg/*`, `catalog-index.json` (TARGET's current files).
  - `env.sha` (`sha256sum .env`).
- Then `chmod -R go-rwx`.

**R3 `target_cleaned`** (M1-M4, TARGET reachable)
- `cut -f1 moved.tsv | rxi R_MCLEAN`.
  - Requires TARGET stopped, except in M1, where TARGET is running and only the staging dir is removed.
  - Moves `<primary>/<id>` and `<tstage>/<id>` to `$TGT_APP/merge-migrate-returned-$TS/<id>`. Nothing is deleted.
  - Removes the staging dir.

**R4 `target_files`** (M2: nothing to do, the files were never changed; M3, M4)
- M3: `rx R_MRESTORE`, a verbatim restore from `index.tsv`. Then set `rb/env.final` = the backup `.env` and
  `rb/env.start` = the backup `.env` with `AUTO_START=false`.
- M4: run `py mrbsplit` (§10). Inputs:
  - `snap/source-fixed.json`
  - TARGET backup fixed table
  - `rb/pulled/fixed.json`
  - `expected.json`
  - SOURCE and TARGET pre-merge ranges

  Outputs:
  - `rb/source-fixed.json`, `rb/target-fixed.json`
  - `rb/source-ports.tsv`, `rb/target-ports.tsv` (the verification expectations)
  - `rb/newcomers.tsv`
  - `rb/crossed.tsv` (accounts whose final port lay outside their home range, which therefore get their pre-merge port;
    printed as WARN, and flagged when that port is excluded)

  Then:
  - If there are newcomers on SOURCE-range ports and `ALLOW_NEWCOMER_REASSIGN` is not set → die before changing anything:
    `合并期间 TARGET 新加入了 k 个账户并分在 SOURCE 段端口（…）。回滚后它们会在 TARGET 段重新分配端口（换 IP）；接受就加 ALLOW_NEWCOMER_REASSIGN=1`.
  - `py splitpool rb/pulled/pool.json target <tgt pool backup> rb/target-pool.json` and `py splitpool rb/pulled/pool.json source snap/source-pool.json rb/source-pool.json`.
  - `py mregdrop rb/pulled/reg rb/target-reg` (merge_registries with an empty src dir, ids = moved).
  - `py mcatdrop rb/pulled/catalog-index.json rb/target-catalog-index.json`.
  - `.env`:
    - If `rb/pulled/env.sha == tgt/env.final.sha` (nobody edited it): `rb/env.final` = the backup `.env`.
    - Otherwise: pull `.env` into a 0600 temp file, run `py menvrange <tmp> rb/env.final t0 t1` (only the range lines are
      set back; everything else, including `AUTO_START`, stays as the user left it), and delete the temp file.
  - `rb/env.start` = `rb/env.final` with `AUTO_START=false`.
  - Send everything and run `rx R_MRBINSTALL`, which installs `env.start`, fixed, pool, reg and catalog index while TARGET
    is stopped.

**R5 `target_up`** (M2-M4 only. In M1 TARGET was never stopped by us; if it is not running, that was someone else's
choice, so leave it and only WARN.)
- M2: the files are original, so temporarily set `AUTO_START=false` with R_AUTOSTART.
- `rx R_START`, then `py mverify rbtarget`:
  - TARGET range == `t0-t1`.
  - `rb/target-ports.tsv` matches. In M2/M3 this is built from `t-accounts.pre` and the backup table.
  - None of the moved IDs are present.
  - Log: no `段外重分≠0` unless newcomers were dropped.
- Generation start if `t_state` was RUNNING.
- Install `env.final` byte-exact (M2: restore the backup `.env` verbatim) when the current sha equals `env.start`'s;
  otherwise use the R_AUTOSTART line.

**R6 `source_restored`**
- SOURCE must be stopped. If it is running with zero accounts (someone started it), stop it.
- For each `moved-dirs.tsv` row: move `<stash>/<id>` back to `<root>/<id>`. If both exist → die. If neither:
  - M4 with pulled files: recreate the dir from the pulled files.
  - Otherwise WARN `账户 X 找不到（备份目录与 TARGET 上都没有）`.
- M4 extras:
  - Overlay `rb/pulled/accounts/<id>/*` onto `<root>/<id>/`. These are fresher cookies; this is split's overlay.
  - Write `rb/source-fixed.json` to `runtime/proxy-pool-fixed.json` and `rb/source-pool.json` to `runtime/proxy-pool.json`.
  - `py mergeback snap/registries rb/pulled/reg <primary> rb/reg` (reused), then write the registries.
  - Move `runtime/model-catalogs/auth-files.json` into `rb/`; it is not deleted. Its stamps would mismatch every overlaid
    account; without it the app behaves exactly as after a forced stop.
- M1-M3: the SOURCE files were never changed; only move the dirs back.
- `rmdir` the stash dirs.

**R7 `source_up`**
- Temporarily set `AUTO_START=false`:
  - Keep `rb/env.restored` = the current `.env`.
  - `py envset .env AUTO_START AUTO_START=false` and copy the result to `rb/env.autostart-false`.
- `start.sh start`. This also removes `run/stopped`.
- `py mverifysrc <ports.tsv> s0 s1 $START_WAIT`:
  - M4: `rb/source-ports.tsv`.
  - M1-M3: built from `moved.tsv` pooled rows. If `moved.tsv` does not exist yet (rollback before
    `source_snapshotted`), build it from `s-accounts.pre.json`, else `src.json`. The SOURCE files are untouched, so the
    pre-stop ports are the expected ports.
  - Requires: range `s0-s1`, every expected account loaded on its port, own accounts own.
- `py ensurerunning` if `s_state` was RUNNING (skipped under `MM_TEST_FAKE_RUNNING`).
- Restore the `AUTO_START` line, reusing split's `restore_autostart_line` logic (byte-exact restore if untouched).

**R8 `cron_restored`**
- `crontab -l | py cronrestore backup/source/crontab.mine "$SRC_APP" backup/source/crontab.full | crontab -`. The current
  crontab minus any of our lines, with the saved lines put back at their pre-merge positions (§17 R4-3; appended only
  when `crontab.full` is missing or does not match).
- Verify `croncheck mine` == saved. If saved is empty, there is nothing to do.
- If the `crontab` command is missing and saved is empty → OK.

**R9 `notice_removed`**
- `rm -f $SRC_APP/MERGED-TO-NEW-SERVER.txt`.

**R10 `split_unblocked`**
- If `current.merged-$TS` exists and `current` does not: `mv -T current.merged-$TS current`.
- If both exist: WARN and leave them. Never overwrite.

**R11**
- `state=rolled_back`, `rm current`. Print where everything is:
  - SOURCE restored.
  - TARGET `merge-migrate-returned-TS` and `merge-migrate-backup-TS` (`确认无用后可删除`).
- With `TARGET_GONE`: print the split-style warning.

### 8.2 Order and safety

- TARGET is cleaned (R3) before SOURCE starts (R7). That gives I2.
- TARGET restarts (R5) before SOURCE so that its downtime ends sooner. TARGET no longer has the moved dirs at that point.
- Every step is idempotent and guarded by its marker. A rerun continues at the first missing marker.
- R5 and R7 re-verify even if their marker exists but the process is down.

### 8.3 What each phase's rollback undoes

| apply phase reached | Mode | Undone by |
|---|---|---|
| new, backed_up | M0 | Nothing to undo (close the run). |
| split_blocked | M0 | R10 |
| source_stopped, source_snapshotted | M1 | R7 (restart SOURCE; files untouched), R8, R9, R10 |
| source_stashed (or the `stashing` marker / partial stash) | M1 | R6 moves dirs back, then R7-R10 |
| transferred | M1 | R3 removes TARGET staging (TARGET keeps running), then R6-R10 |
| target_stopped | M2 | R1 (already stopped), R3, R5 (restart TARGET with its original files; expected ports from the backup table plus `t-accounts.pre`), R6-R10 |
| target_prepared (or `installing`) | M3 | R1, R3, R4 (verbatim restore), R5, R6-R10 |
| target_started, target_verified, done | M4 | R1-R10 with pull, split back and overlay |

---------------------------------------------------------------------------------------------------------------------

## 9. TARGET-side snippets

All snippets are prefixed with RLIB, exactly as split does. Names: `BK="$T_APP/merge-migrate-backup-$TS"`,
`STG="$(primary)/.merge-migrate-$TS"`.

| Snippet | Behavior |
|---|---|
| R_MPROBE | R_PROBE plus the keys in §4 step 3. |
| R_MSTAGE_PREP `<tstage>` | The name must match `*/.merge-migrate-*`. `rm -rf` and `mkdir -p`. TARGET may be running. |
| R_UNTAR, R_SHACHECK, R_IPTEST, R_STOP, R_LOG, R_AUTOSTART | Reused verbatim. R_LOG and R_START are parameterized by `$BK` instead of `split-migrate-backup-$TS`. |
| R_MBACKUP | Split's R_BACKUP with `$BK` (write once, then tar to stdout). |
| R_MRESTORE | Split's R_RESTORE with `$BK`. |
| R_MINSTALL `<stage> <newdir> [dieAfter]` | 1. Refuse if `tpid`. 2. If `$BK/installed` exists and the stage is gone → reinstall the files only and exit 0. 3. Otherwise build `placing.list` (once) from the stage dir names; it must equal the moved count passed in `newdir/count`. 4. For each id in the list: in stage and in any root → `echo "TARGET 上已经有账户目录 …"; exit 1`. Not in stage and in primary → already placed. Neither → `exit 1` (lost). 5. `install_file` `env.start` to `.env`, the fixed table, `proxy-pool.json`, registries, and the catalog (blobs copied only if absent, then `index.json`), as split does. 6. Place the remaining stage dirs into the primary (`mv`), exiting 1 after dieAfter dirs if that argument is set. 7. `: > $BK/installed`, then remove the `.catalog-blobs` dir and `rmdir` the stage. 8. Print counts. |
| R_MPULL | stdin = ids. TARGET must be stopped. Outputs a tar of: the WHITELIST files of the account dirs (from the primary or stage), `fixed.json`, `pool.json`, `reg/`, `catalog-index.json`, `env.sha`. |
| R_MCLEAN `<mode>` | stdin = ids. Requires TARGET stopped, unless `<mode>`=`staging-only`. Moves each id from the primary or stage into `$T_APP/merge-migrate-returned-$TS/`, then `rm -rf` the stage. |
| R_MRBINSTALL `<rbdir>` | Requires TARGET stopped. Installs `env.start`, the fixed table, pool, registries and catalog index from `rbdir`. |

---------------------------------------------------------------------------------------------------------------------

## 10. sm.py additions (new commands; existing commands unchanged)

**Reused unchanged:** `tprobe`, `sanitize`, `proxyconf`, `ipcmp`, `mergereg`, `mergecat`, `mergeback`, `ensurerunning`,
`envline`, `envset`, `envget`, `srcfield`, `srcroots`. Also the helpers `collect_source`, `sanitize_accounts`,
`env_*`, `merge_registries`, `endpoint_*`, `pool_url_at`, `save_json` and `load_json`.

**Not reusable as-is, and why:**
- `buildenv` is tied to split's `plan.json` cut and copies SOURCE's `.env`. Merge must keep TARGET's own `.env` and only
  widen the range. Its helpers are reused in `mbuildenv`.
- `seedfixed` builds a table from SOURCE only for the split cut. `mergefixed` replaces it for the union.
- `verifytarget`, `verifyrestored`, `status`, `srcscan` and `select` depend on `plan.json` and split semantics. Their
  merge counterparts are new.

New commands. Each gets a `handlers` entry:

| Command | Inputs → outputs | Notes |
|---|---|---|
| `msrcscan <crontab.txt> <autostart.txt>` | → `src.json` (collect_source output plus: `dirs` [{id, root}], `unloaded`, `missing_dirs`, `merge_stash` [{path, n}], `split_stash` [{path, n}], `cron_mine` (count), `cron_other` (redacted, truncated), `autostart_files`, `rss_kb`, `cfx_n`, `cfx_rss_kb`, `memtotal_kb`, `memavail_kb`, `nproc`, `machine_id`, `app_real`, `apikey_sha`, `pool_url_sha` (sha256(url)[:16]), `wwl`, `maw`, `ready_line`, `split` {current, phase, lock_busy}) | Prints the S-checks. Exit 3 on refusal. |
| `mselect <tprobe.json>` (stdin: TARGET `/api/config`) | reads `src.json`, `t-status.json`, `t-accounts.json`, `plan-tfixed.json` → `mplan.json` {created, target, s_range, t_range, union, endpoint, s_state, t_state, s_auto, t_auto, sample_ports, own_samples, counts, transfer_bytes, downtime_est, problems}; `plan-merged.json` (dry-run merged table) | Prints §4.2. Exit 3 on refusal. Never stores the URL. |
| `msaveplan` | → `$STATE_ROOT/plan.last.json` | |
| `mfield KEY` | prints `mplan.json[KEY]` (`field_text`) | Like `planfield`. |
| `mownproxyconf <own_hash>` | prints `proxy = "…"` from SOURCE `/api/accounts` (in memory) | Like `proxyconf`. |
| `mownipcmp <src> <tgt> <out>` | → result rows (hash only). Exit 4 per the rules in §4 step 6. | Honors `ALLOW_OWN_PROXY_FAIL`. |
| `msnapacc <out> <wait>` | waits for SOURCE `fixed.reserved == 0` → sanitized accounts plus `snapshot_time` | Also records SOURCE `/api/status` state. |
| `mcollide <tprobe.json>` | exit 1 and list if any `moved-dirs` id is in the TARGET `accounts` | |
| `mlocate <auth_states>` | → `moved-dirs.tsv`, `moved.tsv` | §6.1 |
| `mergefixed <src_fixed> <tgt_fixed> <out> [--dry-run]` | → merged table, `expected.json` (not in dry-run) | Rules below. |
| `mergepool <src_pool> <tgt_pool> <out>` | → merged `proxy-pool.json` | Rules below. |
| `mbuildenv <tgt_env> <out_start> <out_final> <U0> <U1>` | → `.env` files | Rules below. |
| `mverify pre\|post\|rbtarget <status> <accounts> [ports.tsv]` | exit 0/5/6 | §7, §8 |
| `mverifysrc <ports.tsv> <s0> <s1> <wait>` | SOURCE local API | Parameterized form of `verifyrestored`. |
| `mrbsplit …` | → `rb/*` tables and tsvs | Rules below. |
| `splitpool <pulled> source\|target <base> <out>` | → `proxy-pool.json` for one side | Rules below. |
| `mregdrop <regdir> <out>` | `merge_registries(empty_dir, regdir, out, moved_ids)` | Removes moved IDs. |
| `mcatdrop <index> <out>` | Drops moved ids from `accounts`. A missing or unversioned index is skipped. | |
| `menvrange <in> <out> <start> <end>` | sets the two range lines (`env_set_line`, `env_check_syntax`) | |
| `croncheck mine\|others <app_dir>` (stdin crontab) | prints the matching lines | "Mine" = contains `# aistudio2api-autostart` AND `"<p>/start.sh"` with `realpath(p) == realpath(app_dir)` or `p == app_dir`. This mirrors `start.sh` `cron_line_is_ours`. |
| `cronrestore <saved_mine> <app_dir> [<full>]` (stdin crontab) | prints the new crontab: others with saved put back at their positions in `full` | Without `full`: others, then saved (§17 R4-3). |
| `mstatus <tstatus or -> <taccounts or ->` | prints the status (§12) | Works with SOURCE down. |

### 10.1 `mergefixed` rules

**Refusals** (exit 3, Chinese message listing up to 10):
- Version ≠ 1.
- An ID in both tables whose account is live on both sides (round 3: the other classes keep one side's entry, §16 F11).
- A SOURCE entry outside `s_range`, or a TARGET entry outside `t_range`.
- Any port used by entries on both sides.
- Ranges not adjacent, or overlapping.
- A moved `pooled` id with no SOURCE entry.
- The port-mismatch rule of §6.1 for TARGET (using `t-accounts.pre`).

**Output:**
- `version` = 1.
- `saved_at` = now.
- `since` = the earliest non-empty value of the two.
- `port_start`/`port_end` = U. This equals the config range, so the app sees no range change and evacuates nothing.
- `accounts` = the union, entries copied verbatim (`port`, `at`, `source`).
- `excluded` = SOURCE-range keys from SOURCE plus TARGET-range keys from TARGET.

**`auto`**, written only if either side has one:
- `ports`, `replaced`: union of the side-owned port keys.
- `affected`: union, keyed by account.
- `sessions`: union.
- `after_halt`: union, sorted.
- Halted state:
  - Exactly one side halted → copy its `halted_*` fields.
  - Both halted → take TARGET's.
  - Halted state is never dropped, because the breaker survives restarts by design.

**`--dry-run`** (used by plan):
- The pooled set comes from `src.json` and `t-accounts.json`, not from `moved.tsv` and `*.pre.json`.
- The §6.1 saved_at/mismatch rule is skipped.
- Only the merged table is written, as `plan-merged.json`. No `expected.json`.

**`expected.json`:**
- For every `moved.tsv` row: side `source`, the port from the merged table, `own` and `own_hash` from `s-accounts.pre`,
  and `loaded`.
- For every TARGET account dir (the tprobe `accounts` list at `target_stopped`) and every entry in `t-accounts.pre`: side
  `target`, with the same fields.
- Also stored: ranges, union, and counts.

### 10.2 `mergepool` and `splitpool` rules

`mergepool` (proxy-pool.json):
- If either side's version ≠ 1, or the `static.endpoint_key` values differ → output TARGET's file unchanged, with a WARN.
- Otherwise:
  - `static.ports` = TARGET's port records inside `t_range` plus SOURCE's inside `s_range`. This carries SOURCE's cooldowns
    so TARGET does not immediately re-hit a rate-limited IP.
  - `static.accounts` = union, where TARGET wins on a duplicate (impossible after I4).
  - `dynamic.accounts` = union.
  - `saved_at` = now.

`splitpool` (rollback, the inverse):
- The side's base file, with that side's range ports replaced by the pulled records.
- Affinity for that side's home accounts is taken from the pulled file.

### 10.3 `mbuildenv` rules

- `lines` = TARGET `.env` lines.
- Require that these values parsed from the file are true:
  - `PROXY_POOL_MODE` is `static`.
  - `parse_bool(PROXY_POOL_FIXED)`.
  - The range equals `mplan.t_range`.
  
  Otherwise die `TARGET 的 .env 与 plan 时不同`.
- Set `PROXY_POOL_PORT_START=U0` and `PROXY_POOL_PORT_END=U1` (`env_set_line`, in place).
- `env.final` = the result, keeping TARGET's own `AUTO_START` line as written.
- `env.start` = `env.final` with `AUTO_START=false`.
- `env_check_syntax` both. Never print values.

### 10.4 `mrbsplit` rules (M4)

For each entry in the pulled final table:
- `home` = `expected.side`. If the id is not in `expected.json` it is a newcomer, and its home is target.
- If the final port is in the home range → keep it.
- Else: if the id is in `expected.json`, use the pre-merge port from the snapshot or backup table and add a `crossed`
  row; if it is a newcomer, drop the entry.

Expected moved accounts that are absent from the final table (deleted on TARGET) get their snapshot port and a WARN.

Other fields:
- `excluded`, `auto.ports` and `auto.replaced` split by range.
- `auto.affected` split by home.
- `halted` goes to the side owning `halted_key` (`p<port>` → by range; `s…` → by account). If that can't be parsed →
  both sides.
- `since` is kept on both. Ranges: SOURCE gets `s0-s1`, TARGET gets `t0-t1`.

### 10.5 SOURCE notice file and stop mark

`MERGED-TO-NEW-SERVER.txt` (Chinese; the "in progress" variant says 合并进行中):
```
本机（SOURCE）的全部账户已于 <时间> 合并迁移到新服务器 <TARGET>（merge-migrate，记录 /root/merge-migrate/runs/<TS>）。
- 本机程序已停止，并取消了开机自启与守护（等于执行了 ./start.sh disable；原来的 crontab 行保存在
  /root/merge-migrate/runs/<TS>/backup/source/crontab.mine）。
- 合并前的账户目录原样保存在：<root>/.merge-migrate-<TS>/（N 个账户；以点开头的目录程序不会载入）。
  这些是合并前的旧副本，账户现在在新服务器上运行：不要手动放回，否则同一账户会在两台服务器同时运行。
- 本机账户目录里已经没有账户：即使有人执行 ./start.sh start，本机也不会运行任何账户。
- 撤销合并（账户回到本机、本机重新运行、新服务器恢复原来的账户与端口段）：bash /root/merge-migrate.sh rollback
- 查看状态：bash /root/merge-migrate.sh status
```

The stop mark is the first line of `run/stopped` (§6, `source_stopped` (d)). It shows up in `./start.sh status` as
`人为停止中（…merge-migrate…）`.

---------------------------------------------------------------------------------------------------------------------

## 11. Blocking the split run

- **Block** (phase `split_blocked`, before anything is stopped): `mv -T $SPLIT_STATE_ROOT/current $SPLIT_STATE_ROOT/current.merged-$TS`.
  The link name and target are recorded in `split-current`.
  - After this, `split-migrate.sh rollback` dies with `没有可回滚的 apply 记录`.
  - `split-migrate.sh plan/apply` die harmlessly at `srcscan` because SOURCE is not running.
  - Merge also holds the split lock during its own apply and rollback.
- **Unblock** (rollback R10): rename it back only if `current` is absent.
- If there is no split current, there is nothing to do; this is recorded as empty.
- `split-migrate.sh` itself is unchanged.

---------------------------------------------------------------------------------------------------------------------

## 12. status

No lock. Output:

```
当前合并记录：RUN（阶段：X）  或  没有进行中或已完成的合并记录
SOURCE：程序【已停止/在运行（账户 k 个）】；本目录的开机自启/守护 crontab 行：0 行（合并前 3 行，rollback 时恢复）；
        人为停止标记：有；说明文件：有；账户目录里的账户：0 个；备份目录：<root>/.merge-migrate-TS（N 个）
TARGET：summarize(...)  或  未运行或管理接口无响应 / 连不上 TARGET
检查：
  同时在两边的账户：0 OK（SOURCE 按账户目录与号池，TARGET 按号池）
  合并名单 N 个：在 TARGET n1 个（端口与合并前相同 n2 个）      （有没载入的目录时见 §17 R4-1）
  TARGET 原有账户 M 个：在 TARGET m1 个（端口不变 m2 个）
  TARGET 端口段 a-b（应为 U0-U1）
  拆分迁移记录：已屏蔽（current.merged-TS）/ 正常 / 没有
```

---------------------------------------------------------------------------------------------------------------------

## 13. Forward compatibility (SOURCE later becomes the controller)

- Nothing on SOURCE is deleted or reconfigured: binary, `.env`, admin token, `runtime/` and registries stay.
- `moved.tsv` and `expected.json` record which accounts came from SOURCE and their ports.
- Refuse when either side has cluster state, at plan, apply, and rollback (the R-precondition).
- Rollback refuses if a moved account dir has reappeared on SOURCE outside the stash, which is what a future cluster
  move-back would produce.
- The notice file and the end-of-apply message say the SOURCE stash is a stale pre-merge copy. A later move-back must use
  TARGET's current files.
- Nothing is written under `runtime/cluster/` and no `CLUSTER_MODE` is set.

---------------------------------------------------------------------------------------------------------------------

## 14. Tests

### 14.1 Harness `mmh` (one-time setup; do not touch `smh`)

1. `cp -a smh mmh`.
2. Remove leftovers:
   - `mmh/tgt/split-migrate-*`
   - `mmh/tgt/runtime/proxy-pool-fixed.json*` (the junk table)
   - `mmh/state/runs/*`, `state/current`, `state/plan*`
   - `mmh/*.txt` logs
   - the old `sm-*.sh` copies
3. `mmh/env.sh`:
   ```
   H=…/mmh
   export SM_SSH=$H/fakessh TARGET=fake@host SRC_APP=$H/src TGT_APP=$H/tgt
   export STATE_ROOT=$H/state SPLIT_STATE_ROOT=$H/state MERGE_STATE_ROOT=$H/mstate
   export IP_URL=http://ip.test/ YES=1 ALLOW_SRC_STATE=1 START_WAIT=120 HOLDER_WAIT=60 BUSY_WAIT=120 QUIET_WAIT=10 STOP_WAIT=60
   export PATH=$H/bin:$PATH
   ```
4. `mmh/bin/crontab` is a fake. The container has no crontab. It supports `-l` (cat `$H/crontab.txt`, exit 1 if the file
   is missing) and `-` (stdin → file).
   - Seed it with this directory's three `start.sh enable` lines for `$H/src` (run `cd src && ./start.sh enable` with the
     fake on PATH), one line for `$H/tgt`, and one unrelated user line.
   - Rollback must restore the SOURCE lines exactly and keep the others.
5. Variants:
   - `fakessh-down`: `exit 255`.
   - `fakessh-badip`: runs commands with `PATH=$H/badcurl:$PATH`, where `badcurl/curl` writes `10.99.0.1` to the `-o`
     file and prints `200` when `-K -` is used, and otherwise execs the real curl.
6. Start `proxy.py` in the background (ports 31001-31024).
7. Build the post-split state using the **rebuilt** `split-migrate.sh`, plus a test copy with two sed patches: the
   `SM_TEST_FAKE_RUNNING` RUNNING acceptance and `ensurerunning → true`, as in `smh/sm-fake.sh`.
   - `cd src && ./start.sh start`
   - `SKIP_PORTCHECK=1 bash sm-fake.sh plan` (CUT=31010)
   - `SKIP_PORTCHECK=1 SM_TEST_FAKE_RUNNING=1 bash sm-fake.sh apply`
   - Expected result:
     - SOURCE 31001-31010: 33 accounts (31 pooled plus `acc058` and `acc059` with their own proxy), running.
     - TARGET 31011-31024: 28 accounts, running with generation STOPPED.
     - Split `current` with phase `done`.
8. Add TARGET-native accounts: copy two account dirs as `tgt/auth/tnew01` and `tgt/auth/tnew02` with changed labels.
   Restart TARGET or wait for the dir scan; they get TARGET-range ports.
9. Optional:
   - `POST /api/proxy/pool/fixed/ports/31004/reassign` on SOURCE and one TARGET port, so each side has an excluded port.
   - A stray table entry on SOURCE: stop SOURCE, move one account dir out, start, stop, move it back, start.
10. Snapshot: stop both apps, then `tar --exclude=runtime/camoufox -cf $H/poststate.tar src tgt state crontab.txt`.
    `reset.sh` stops apps (by PID, only the harness apps), restores the tar, starts SOURCE and TARGET, and waits for the
    admin APIs.
11. `sig.py` (the test oracle) prints normalized JSON for each side:
    - running, generation state
    - live range
    - sorted `id → port` (pooled) and own `id → own_hash` from `/api/accounts`
    - account dir list per root
    - fixed-file entries, excluded and range (`saved_at` and `at` ignored)
    - `.env` sha
    - registries, as parsed JSON with timestamps stripped
    - SOURCE cron "mine" lines
    - `run/stopped` present or absent
    - split `current` link target

    "Equal to pre-merge" means equal signatures except for these allowed diffs: TARGET `merge-migrate-backup-*` and
    `merge-migrate-returned-*` dirs, logs, `requests.db`, catalog blobs, and `auth-files.json`.
12. Secret scan, applied to every captured stdout and stderr and to every file under `mstate` not mode 0600:
    `grep -E 'se%cret|se%25cret|testkey-|<admin tokens of src and tgt>'` must find nothing.

### 14.2 Matrix

Run sequentially: one app pair at a time, 4 shared cores. Each E2E test starts with `reset.sh`.

| ID | Scenario | Steps | Expected |
|---|---|---|---|
| B0 | Build and split compatibility | §1 gate; `bash -n` both scripts; build twice | Split diff has added lines only, inside the sm.py block. Both builds succeed. `merge-paste-block.txt` has exactly 1 heredoc marker and ends with the `plan` line. |
| U1 | `mergefixed` unit | Crafted JSON in a temp `SM_RUN`: happy path; ID on both; SOURCE entry in T range; shared port; gap; overlap; excluded union; auto union; halted S-only, T-only, both; `since` min; port-mismatch with old and new `saved_at` | Exact outputs and refusal messages. |
| U2 | `mergepool` / `splitpool` | Equal and different `endpoint_key`; range filtering; round trip | merge → split gives back each side's records. |
| U3 | `mrbsplit` | In-range kept; crossed → pre-merge port and `crossed.tsv`; newcomer in S range dropped and listed; deleted-on-TARGET → snapshot port | |
| U4 | `croncheck` / `cronrestore` | Logical and physical path; other dirs' marker lines; user lines; empty crontab | Mine lines restored exactly; others untouched. |
| U5 | `mbuildenv` / `menvrange` | `AUTO_START` present or absent; quoted values; bad syntax; range mismatch → die | |
| T1 | Happy path (split-time binary) | `plan`, then `apply` (with `MM_TEST_FAKE_RUNNING=1` so the generation start path runs) | Phase `done`. TARGET range 31001-31024. 63 accounts on TARGET with signature ports equal to pre-merge for all; `acc058`/`acc059` own with same hash. Log shows `沿用分配表`, `端口=31001-31024`, `段外重分=0`, `新分配=0`. SOURCE: not running, `run/stopped` with merge text, cron mine = 0 and other lines kept, notice exists, stash has 33 dirs, auth root has 0 account dirs. TARGET `.env` differs from pre-merge only in the 2 range lines; `AUTO_START` is as before. Split `current` renamed; `split-migrate.sh rollback` prints `没有可回滚的 apply 记录`; `split-migrate.sh plan` fails at SOURCE-not-running. `status` is clean. Plan output contains the capacity note (MemTotal, MemAvailable, RSS), the IP sample table, `TARGET 会重启一次` and the downtime lines. Secret scan clean. |
| T1b | Rollback from `done` | `rollback` after T1 | Signature equals pre-merge. Split `current` restored; cron lines restored exactly; TARGET `merge-migrate-returned-TS` has 33 dirs. |
| T2 | Interrupt after each phase, then resume | For each P in {backed_up, split_blocked, source_stopped, source_snapshotted, source_stashed, transferred, target_stopped, target_prepared, target_started, target_verified}: `MM_TEST_STOP_AFTER=P apply` (exit 7), `status`, then `apply` | Reaches `done` and passes the T1 checks. Plus `MM_TEST_DIE_STASH=5` and `MM_TEST_DIE_PLACE=5`, then resume → `done`. |
| T3 | Rollback from each phase | Same P list (and both partial dies) → `rollback` | Signature equals pre-merge; markers as in §8.3. Plus `MM_TEST_RB_STOP_AFTER` ∈ {target_stopped, pulled, target_cleaned, target_files, target_up, source_restored, source_up} from `done`, then `rollback` again → complete. |
| T4 | Port collision / ranges | (a) TARGET `.env` start=31009 and restart TARGET (overlap). (b) TARGET start=31012 (gap). (c) Covered by U1. | `plan` → `[拒绝]` with the overlap or gap message. `apply` refuses with `没有做任何改动` (no RUN, no `current`, signature unchanged). |
| T5 | Account on both sides | (a) Copy `src/auth/acc001` to `tgt/auth/acc001` and wait for the TARGET scan. (b) `MM_TEST_STOP_AFTER=source_stashed`, then copy one stashed dir into `tgt/auth`, then `apply`. | (a) `plan` and `apply` refuse with no change. (b) `apply` dies in `transferred` with the collision message, TARGET untouched and running. Then remove the dup and `rollback` → signature equals pre-merge. |
| T6 | TARGET unreachable | (a) `plan` with `fakessh-down`. (b) `apply` with down. (c) `STOP_AFTER=source_stashed`, then down: `apply` dies, then `rollback` (M1). (d) `STOP_AFTER=target_prepared`, then down: `rollback` refuses; `TARGET_GONE=1` with the typed host via `printf 'host\n' \| script -qec "bash merge-migrate.sh rollback" /dev/null` | (a) Refuses at `连接 TARGET`. (b) Refuses with no change. (c) SOURCE restored without TARGET, with a staging-dir WARN. (d) Refused without `TARGET_GONE`. With it: SOURCE restored and the warning printed. Then reset. |
| T7 | SOURCE fails to stop | (a) Background revive loop (`while sleep 2; do (cd src && ./start.sh start); done`), then `apply`. (b) `src/start.sh` copy whose `stop` does nothing. | (a) Dies in `source_stopped` with `又被拉起`; kill the loop; `apply` → `done`. (b) Dies `SOURCE 进程没有停止`; restore `start.sh`; `rollback` → signature equals pre-merge (cron restored). |
| T8 | TARGET fails to start | `STOP_AFTER=target_prepared`, then replace `tgt/aistudio2api` with `#!/bin/sh\nexit 1`. (a) `apply`, then restore the binary, then `apply`. (b) Stub, then `rollback` (fails), then restore, then `rollback`. | (a) Dies `TARGET 启动失败` with TARGET not running; after restoring, `apply` → `done`. (b) First rollback dies at R5 with a hint; the second completes; signature equals pre-merge. |
| T9 | Verification mismatch | `STOP_AFTER=target_prepared`, then edit `tgt/runtime/proxy-pool-fixed.json` to change one SOURCE account's port to another in-range port, then `apply`. Variant: set the installed `.env` range back to 31011-31024, then `apply`. | Dies in verification listing the account (variant: range and `段外重分`); TARGET stopped. `rollback` → signature equals pre-merge, with the account on its original port on SOURCE. |
| T10 | Main 6893ec9 binary | Build: `cd /home/user/wt-b5 && GOCACHE=/home/user/.gocache-gates go build -o $H/bin-main/aistudio2api ./cmd/aistudio2api` (toolchain 1.26.11 is in the module cache). (a) Both binaries main: swap after reset, restart, then T1 and T1b. (b) SOURCE old, TARGET main: T1. (c) SOURCE main, TARGET old: T1. | Same as T1 and T1b. Log lines are unchanged. The `QUOTA_PROBE_LIMIT` key, if written by main, is preserved. |
| T11 | IP checks | (a) `plan` with `fakessh-badip`. (b) Check the own-proxy samples in T1's plan output. | (a) `[拒绝]` with IP mismatch. (b) `acc058` same; `acc059` WARN only (fails from SOURCE too). |
| T12 | Split compatibility round trip | T1, then merge `rollback`, then `split-migrate.sh rollback` | Back to the pre-split state: 61 accounts on SOURCE 31001-31024, TARGET stopped without them. |
| T13 | Locks | (a) `flock $H/state/.lock sleep 60 &`, then `apply`. (b) Two merge applies at once. | Both refuse cleanly. |
| T14 | Rerun guards | `plan`/`apply` after `done`; `plan` during an interrupted run | The messages of §2. |

Cleanup at the end:
- Delete `mmh/bin-main/aistudio2api` and any other built binaries.
- Stop the harness apps and `proxy.py` by PID.
- Keep `mmh`, including `poststate.tar`.

---------------------------------------------------------------------------------------------------------------------

## 15. Decisions and assumptions

1. **Transfer timing.** Transfer happens after SOURCE stops, because credentials rotate while SOURCE runs. TARGET keeps
   serving during the transfer, so TARGET's downtime is only stop + install + start + verify.
2. **TARGET `.env`.** It is TARGET's own file, with only the range widened. It is not copied from SOURCE, because the
   user may have tuned TARGET since the split. The plan's capacity note covers worker limits.
3. **Own-proxy accounts.** They are moved too ("ALL accounts"), and their own proxies are sampled from both sides.
4. **Cooldowns.** They are carried across through `proxy-pool.json` (`mergepool`) to avoid re-hitting rate-limited IPs.
   The split did not do this; for merge, ban risk makes it worth it.
5. **`auth-files.json`.** It is not merged, because it is per-process. In an M4 rollback it is moved aside on SOURCE.
6. **Merge hooks in production code.** Merge has 5 inert `MM_TEST_*` hooks. Split used sed-patched copies instead, which
   are fragile for a phase-by-phase matrix.
7. **SOURCE autostart.** It is disabled with the app's own `./start.sh disable`, and undone in rollback by restoring the
   saved lines exactly. Other mechanisms (systemd, supervisor, BT panel) are detected and warned about, and a quiet period
   catches them. If they still start SOURCE later, it starts with no accounts.
8. **Inherited known limits.**
   - Catalog `auth_records` comes from SOURCE only when TARGET has no index; it is a format marker, not per-account data.
   - The `onboarding` merge relies on SOURCE's `.onboarding.json`, which always exists after a run.

## 15. Review fixes (12-11)

- SOURCE snapshot freshness: `msrcfp save` fingerprints SOURCE after the snapshot (fixed-table ports/excluded, rest of the
  fixed table, proxy-pool.json, catalog index, registries, account-dir set incl. stashed ids, log size, stop mark).
  Resume with SOURCE running and nothing stashed: confirm, then redo the stop step (fresh `msnapacc`). Nothing stashed and
  SOURCE changed: redo the snapshot. Partly stashed: fixed/registry/dir changes refuse (rollback); others continue.
  Fully stashed: only a fixed-table port/excluded change refuses. `gsrc` also refuses any account dir left in SOURCE
  after the stash.
- Pre-stop account records (`s-accounts.pre.json`, `t-accounts.pre.json`) are re-taken whenever the stop step runs with
  that side still running (a failed earlier stop attempt, or a side started again before the redo).
- TARGET backup freshness: R_MBACKUP records log size and stop-mark sha; R_MINSTALL writes `$BK/install-started` before
  the first change. Before the install (no marker), R_MBKCHECK + a re-probe compare files/log/mark/dirs with the backup;
  on any change (or TARGET running, after confirm) the backup is discarded and the stop step is redone.
- Rollback M3 without `install-started` on TARGET runs as M2. M2 uses TARGET's current .env and fixed table (fetched once),
  verified with `mtgtports` (current table, probe dirs and own-proxy hashes). M1-M3 SOURCE verification (`msrcports`)
  uses SOURCE's current fixed table and account.json; `mregrestore` puts back snapshot registry entries of restored
  accounts if SOURCE pruned them.
- `mrbsplit` seeds homes from both pre-merge tables (stray entries go back to their own side; only ids in neither table
  are newcomers); `--check` exits 3 and the caller states the context; the newcomer check runs before stopping TARGET
  whether or not TARGET is running. `splitpool` uses `rb/homes.json`.
- Stop marks: TARGET's `run/stopped` is removed whenever the merge (or rollback) has TARGET running; SOURCE's on rollback.
  `status` flags a stop mark on a running side.
- DIE_HINT is computed at die time from the real state (`phase_hint_text`); status prints it for an unfinished apply and
  the rollback progress for an unfinished rollback; plan/apply say "rolling back" when `rb/started` exists.
- Locks: python and long pipelines do not inherit fds 9/8; a busy lock lists the holder PIDs and no longer advises
  deleting the lock file.
- apply/rollback ignore SIGHUP and tee their output to `$RUN/apply.log` / `$RUN/rollback.log`; plan and the apply
  confirmation recommend screen/tmux.

## 16. Review fixes, round 3 (12-11: the production plan was refused)

The user's plan on the real SOURCE was refused for "同一台机器上的同一个程序目录" and for 13 IDs in both fixed tables.

- **F10 same-machine check.** Two production servers installed from one image share `/etc/machine-id` and the app
  path, so "machine-id and path equal" was a false positive. Now `survey` writes `$RUN/same-machine-nonce` (32 random
  hex chars) before the TARGET probe and passes its path and sha256 to the probe (arguments 1-2 of R_MPROBE_X), which
  prints `NONCE_SEEN=0|1`. The file is removed right after the probe. Both sides are read-only.
  `same_machine_check`: nonce seen + same `APP_REAL` → refuse; nonce seen + other path → INFO (harness); nonce not seen +
  equal machine-id → INFO `两台服务器的 /etc/machine-id 相同，多半是同一个系统镜像装的；已确认是两台不同的机器` (plus a
  note when `BOOT_ID` is equal too: two containers on one host). Without `NONCE_SEEN` (cannot happen from `survey`) the
  old rule applies. Test hook `MM_TEST_FAKE_MACHINE_ID=<hex>`: both sides report that machine-id and the probe looks for
  `<nonce>.other-machine`, i.e. the harness looks like two machines from one image.
- **F11 IDs in both fixed tables.** `classify_both(ids, s_live, t_live)`; `s_live` = in the SOURCE pool or an account dir
  in a SOURCE auth root (loaded or not), `t_live` the same for TARGET.

  | class | meaning | merged table | rollback |
  |---|---|---|---|
  | `t_only` | the account runs on TARGET; SOURCE's entry is stale | TARGET's entry (SOURCE's dropped) | SOURCE's entry back from `snap/source-fixed.json` |
  | `s_only` | the account runs on SOURCE; TARGET's entry is stale | SOURCE's entry (TARGET's dropped) | TARGET's entry back from the TARGET backup table |
  | `neither` | no pool entry or dir on either side | TARGET's entry | SOURCE's entry back from the snapshot |
  | `both` | live on both sides | refuse (with the B2 dir/pool refusals) | – |

  Callers: `mselect` (src.json pool + dirs, t-accounts.json + tprobe dirs), `mergefixed --dry-run` (same), `mergefixed`
  at apply (moved.tsv + `s-accounts.pre`, `t-accounts.pre` + `tprobe.stop`). Dropped entries do not take part in the
  range/shared-port checks, and the dropped side's `auto.affected`/`auto.sessions` records for those IDs are not merged.
  `mergefixed` writes `expected.json.fixed_dropped = {source: [...], target: [...]}` and `both_tables` counts; expected
  ports therefore are TARGET's for `t_only` (mverify checks them on TARGET's port). `mergepool` skips the dropped side's
  account records. Plan prints the per-class counts as INFO without ID lists, and the "固定分配表里不在号池的记录 N 个"
  counts exclude dropped entries. `mrbsplit` reads `fixed_dropped`: the kept side is the home (so no newcomer/crossed
  rows), and the dropped entries (plus the dropped side's auto records for them) go back verbatim. `status` prints one
  line with the dropped counts. The classification is a pure function of the frozen pre-stop records, so a resumed
  `target_prepared` recomputes the same table and `expected.json`; rollback uses the persisted lists, not a recomputation.
- **F12 rollback with SOURCE running.** `rb_source_guard` runs after `rb_precheck`, before the explanation/confirmation and
  before any change: when SOURCE runs and `source_restored` is not done and (mode M2-M4 or any dir is in the stash), die
  with `cd $SRC_APP && ./start.sh stop` and "rerun rollback". It does not refuse M0, or M1 with nothing stashed (SOURCE then
  runs its own accounts, e.g. T7b). `mverify rbtarget` no longer has the SOURCE-running gate (TARGET only holds its own
  accounts there; moved IDs are checked separately), so a SOURCE started mid-rollback cannot take TARGET down again.
  `status` prints `SOURCE 程序在运行 ！…cd <app> && ./start.sh stop` when SOURCE runs while the stash holds the accounts.
- **F13 capacity text.** `worker_limits(cfg, pro_n)` reads each side's effective limits from `/api/config` (normal
  WARM/MAX, ULTRA_*, PRO_* when `pro_pool`, EXTRA_* when `extra_pool`; missing keys on old versions are skipped) and
  counts partitions like the app's `proxyPoolCapacity` (Pro only with Pro accounts, extra only when enabled). The text
  shows used memory (MemTotal - MemAvailable) on both sides, labels the summed browser RSS as an overestimate (shared
  memory counted per process; it is a process count, not a browser count), and replaces the WARN with: memory follows
  running workers which TARGET's limits cap; unchanged limits keep memory near today's level but throughput drops to
  about TARGET's share of the combined peak; raising to the per-partition sums needs about SOURCE's used memory versus
  TARGET's MemAvailable; a rough per-worker estimate = TARGET used / TARGET peak sum. Informational only.

Tests: unit U9 (classification, core, mergefixed/expected, mergepool, mrbsplit both directions), U10 (same-machine
rules), U11 (limits and capacity text); E2E T25a (13 stale SOURCE entries, apply + rollback EQUAL), T25b (rollback from
`target_verified`/`target_prepared` with stale entries), T25c (`s_only` + `neither`), T26a/b (fake equal machine-id
passes with the note; self-target refused, apply makes no change), T27a/b (rollback refused up front with SOURCE
running empty after `done` and at `transferred`; then completes), T28 (capacity with Ultra/Pro/extra limits); T1 and
T5a gained checks for the INFO line and the both-live refusal.

## 17. Review fixes, round 4 (12-11)

- **R4-1 unloaded dirs in the counts.** `expected.json` keeps account dirs the app skips as `loaded=False` (production:
  2 SOURCE dirs). `mverify` already ignored them for the port checks, but its success text, apply's final `ok` line and
  `status` counted them as merged accounts, so a correct merge read as "38 merged, 36 on TARGET". Now:
  - `mverify` success: `校验通过：<loaded SOURCE> 个合并过来的账户与 <loaded TARGET> 个 TARGET 原有账户…`, plus
    `（另有合并前就没有载入的账户目录 N 个，不算在内：SOURCE a 个、TARGET b 个）` when N > 0.
  - apply's final line uses `py mmovedcount` (prints `loaded unloaded` for the SOURCE side of `expected.json`):
    `<loaded> 个 SOURCE 账户（另有 N 个合并前就没有载入的账户目录，已一起搬到 TARGET，同样不载入）与 TARGET 原有账户…`;
    the backup line says `个账户目录`.
  - `status` (`loaded_counts` / `unloaded_note`): without unloaded entries the lines are unchanged
    (`合并名单 N 个：在 TARGET N 个（端口与合并前相同 N 个）`); with them:
    `合并名单 38 个：合并前载入的 36 个，在 TARGET 36 个（端口与合并前相同 36 个）；另有 2 个合并前就没有载入的账户目录（已一起搬到 TARGET），同样没有载入 2 个（正常）`.
    An unloaded entry that TARGET now loads is named (`现在载入了 1 个（分到了新端口，例如 …）`); the same applies to the
    TARGET line; during rollback the merged-list line adds the unloaded count.
- **R4-2 capacity totals.** "Today's two-server peak" is `t_peak + s_peak` (it was `after_peak + s_peak`); the
  percentage is `after_peak / (t_peak + s_peak)`, and when it is not below 100 % the line says `总吞吐不低于现在两台合计`.
  When `after_peak > t_peak` (TARGET has `PRO_POOL` on and no Pro accounts, SOURCE has Pro accounts) the "memory stays
  near today's level" bullet is replaced by: up to `after_peak - t_peak` more Workers (the Pro partition) run even with
  unchanged limits, estimated with the per-Worker figure (TARGET used / `t_peak`) and compared with MemAvailable.
- **R4-3 crontab order on rollback.** `cronrestore saved app full`: the saved own lines go back at their pre-merge
  positions using `backup/source/crontab.full`. If the other lines are unchanged the result is exactly the pre-merge
  crontab; otherwise each own line follows the nearest preceding pre-merge line that still exists (a `difflib`
  alignment of the other lines), else precedes the nearest following one, else goes last. Without `crontab.full`, or
  if its own lines differ from `crontab.mine`, the lines are appended (the old behaviour). The R8 check is unchanged.
- **R4-5 `rb_source_guard` wording.** `msrccount split` prints `total listed`, where `listed` counts loaded SOURCE IDs
  in `moved-dirs.tsv`. Listed ones are described as merge-list accounts whose dirs are still in SOURCE's auth dir (the
  partial-stash recovery path) and that run again with SOURCE after rollback; only the others are "不在这次合并名单里".
  The refusal itself is unchanged.

Tests: unit U12 (cron order: unchanged → exact, re-enabled lines, removed anchor, top/only lines, following anchor,
duplicate anchors, fallbacks), U13 (`loaded_counts`/`unloaded_note`, `mmovedcount`), U14 (Pro partition starts on
TARGET: totals, percentage, memory bullet enough/not enough; TARGET already has Pro; no throughput drop). E2E T29
(2 unloaded SOURCE dirs: apply/verify/status/final lines, both dirs on TARGET unloaded, rollback EQUAL), T30 (user line
after SOURCE's cron lines: rollback crontab byte-identical; after a second apply plus a user line and `./start.sh
enable`, rollback puts the lines back in place and keeps the new line last), T31 (partial stash + SOURCE started:
merge-list wording, no "not in list"; rollback EQUAL), T31b (new account on SOURCE after `done`: "not in list" wording),
T32 (TARGET `PRO_POOL` with no Pro accounts, SOURCE Pro accounts: consistent totals and the memory bullet).
