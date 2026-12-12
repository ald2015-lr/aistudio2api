# C3 spec critique: testability and operations

Lens: can every requirement be tested deterministically in CI, is the real-machine checklist complete and safe for a user who
pastes commands on a fresh Ubuntu 22.04, are the effort and risk list realistic, and are the questions clear and really for the
user. Spec: `/home/user/claude-work/c3/spec.md` (2436 lines, read in full). Code at `85bbd87` (`/home/user/wt-c2`, not
modified). Where a point overlaps `critique-security.md`, this file says so and covers only the testability side.

Measurements in this review were made in scratch (`/tmp/claude-0/s/525252593072/scratchpad/c3/`) on this 4-core box:
- `go test -c -race ./internal/app` at 85bbd87 produces a **112 MiB** binary (117 228 872 bytes). Without a cache, building it
  took 1 min 25 s.
- tar plus gzip plus sha256 of that binary in a `-race` build of a small Go program, by gzip level:

  | Level | Time |
  |---|---|
  | default | **67.5 s** |
  | `BestSpeed` | 12.9 s |
  | `NoCompression` | 0.25 s |
  | default, built without `-race` | 4.5 s |

Severity counts: 9 major, 13 minor, 4 nit.

---

## Major

### 1. [major] "SSH over `net.Pipe`" in synctest deadlocks in the version exchange

- **Where:** §0.4 (spec.md:144-146: "SSH over `net.Pipe`"), `fleet/hostkey.go` `Dialer` comment (:1001), `sshtest.ServeConn`
  (:1100), tests 4.6, 4.11 and 4.12 (:1115, :1121-1125), and the 6.18 synctest set where it uses SSH.
- **Problem:** Both x/crypto/ssh peers write their version line before they read. `net.Pipe` has no buffer, so the two
  writes block each other forever.
- **Evidence:**
  - `golang.org/x/crypto@v0.55.0/ssh/transport.go:310-325` (`exchangeVersions`) does `rw.Write(...)` and then
    `readVersion(rw)`. Client and server both call it.
  - x/crypto's own tests say so (`ssh/handshake_test.go:39-40`): "netPipe is analogous to net.Pipe, but it uses a real
    net.Conn, and therefore is buffered (net.Pipe deadlocks if both sides start with a write.)".
  - A real loopback TCP socket does not help: network I/O is not "durably blocking" in synctest, so the fake clock never
    advances.
  - Security #26 adds a second problem with `net.Pipe`: the knownhosts callback fails on its `"pipe"` address.
- **Fix:**
  - Add a helper `sshtest.Pipe() (net.Conn, net.Conn)`: a buffered in-memory duplex built on channels that are created
    inside the bubble.
  - Its `SetDeadline` uses bubble timers, and `RemoteAddr`/`LocalAddr` return `*net.TCPAddr{127.0.0.1:port}`.
  - Replace "net.Pipe" with this helper in §0.4, :1001 and :1100.
  - Add `TestPipeHandshakeInBubble` to `sshtest/server_test.go`: one handshake plus one exec inside `synctest.Test`, and
    `synctest.Wait` returns.

### 2. [major] The keepalive design hangs the synctest keepalive tests and stacks goroutines

- **Where:** keepalive design at spec.md:1043-1047 (a new `SendRequest` goroutine every 10 s, wait ≤ 10 s). Tests 4.11
  `TestSSHKeepaliveSuspect` and 4.12 `TestSSHKeepaliveDuringUpload` (:1121-1125), which are also in the load rerun set
  (:219).
- **Problem:**
  - `mux.SendRequest` with `wantReply` holds `globalSentMu` until the reply arrives.
  - With `IgnoreKeepalive`, the first keepalive never gets a reply. Every later tick's goroutine blocks in
    `globalSentMu.Lock()`.
  - A goroutine blocked on `sync.Mutex` is **not durably blocked** in synctest. The bubble's clock stops, so the test hangs
    until `-timeout` (20 min in the gates).
  - In production the same pattern stacks one goroutine per 10 s for as long as replies are delayed: SSH2's long upload over
    a slow link, where the keepalive request queues behind the data.
- **Evidence:** `ssh/mux.go:145-147`: `m.globalSentMu.Lock(); defer m.globalSentMu.Unlock()`, then later
  `msg, ok := <-m.globalResponses`. The testing/synctest docs say "sync.Mutex is not durably blocking".
- **Fix:**
  - Allow one keepalive in flight per connection. A tick that finds the previous request still pending counts as a failure
    and sends nothing new. The pending goroutine ends with the reply or with the connection.
  - State this in the `ConnOptions` comment.
  - Add a row to 4.11: during 60 s of ignored keepalives, at most one keepalive goroutine exists (counter hook).
  - Add mutation M19b: "a new `SendRequest` per tick" must make 4.11 fail by deadline instead of hanging. Run the test under
    `-timeout 2m` in the mutation script.

### 3. [major] The dispatcher resets PATH, so the PATH-stub dispatcher tests cannot be written as specified

- **Where:**
  - Appendix A step 1 (spec.md:2154: `PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin`).
  - `ctlscript_linux_test.go` (:1130-1146: "PATH stubs for `ldd`, `curl`, `dpkg-query`, `fc-list`"), tests 4.18, 4.24, 4.27.
  - The provisioning tests 6.6-6.17 and the e2e (§10), which run the real dispatcher.
- **Problem:** Once the script assigns PATH, none of the test's stubs are seen.
  - 4.24 "ldd stub `libfoo.so => not found`" is impossible. The real `ldd` runs on whatever fake `camoufox-bin` the test
    wrote, and the output depends on the host.
  - 4.27 "curl stub ok" only works with a real curl and a real server on `NODE_PORT`.
  - `check-deps` in 6.6 runs the host's real `dpkg-query`/`fc-list`. The JSON content then differs between this box and CI
    (`ubuntu-24.04`).
  - Security #18 notes the conflict as a nit. Here it blocks four specified tests and leaves the rest
    host-dependent, so it is major for CI determinism.
- **Fix:**
  - Pick one mechanism and write it into Appendix A. Preferred: an optional key `TEST_PATH_PREFIX` in the **root-owned
    conf** (never an environment variable, per security #18).
  - `RenderRootSetup` never writes that key, and a static test asserts this. 4.28 asserts that the only PATH assignment is
    the fixed one plus the conf prefix.
  - Specify the fixtures exactly:
    - for `status` alive: a copy of `/bin/sleep` installed as `<install>/aistudio2api`, so `/proc/<pid>/exe` is under
      `INSTALL_DIR`;
    - real `curl` against an `httptest` server on `NODE_PORT`;
    - `python3` required, or skip with a message, in 4.21, 6.6 and the e2e.

### 4. [major] Preflight and the ufw rule read `$SSH_CONNECTION` under `sudo`, and the fake sudo hides it

- **Where:**
  - Appendix C (spec.md:2313-2314: `ssh_client_ip` = first field of `$SSH_CONNECTION`, then
    `sshd -T -C user=…,host=<client ip>,addr=<client ip>`).
  - `ControllerIP` for ufw (:1186, :2282).
  - The fake sudo (:1105-1107) and tests 5.11c and 6.17 (:1300-1303, :1511-1512).
- **Problem:**
  - On the non-root path, preflight runs as `sudo -n bash -s` or `sudo -k -S -p '' bash -s`. Ubuntu 22.04's default sudoers
    has `Defaults env_reset`, and `SSH_CONNECTION` is not kept.
  - So `ssh_client_ip` is empty and `sshd -T -C …host=,addr=` fails. `sshd_error` is set, and preflight fails as fatal
    ("读不出 sshd 的生效配置") on every sudo install. With "防火墙只放行主控" ticked, the ufw rule also gets an empty source.
  - The sshtest fake sudo passes the environment through, so CI stays green.
  - The recommended acceptance run uses root (§11 step 6), so the real machine does not exercise this path either.
  - The sudo path is not marginal. Stock 22.04 defaults to `PermitRootLogin prohibit-password`, and several providers
    disable root password login. For those users the sudo path is the only one (see finding 8).
- **Fix:**
  - Before any sudo, run one `bash -s` as the login user (an allowed form, §0.9 item 5) that prints `$SSH_CONNECTION`.
  - Validate the result as an IP and pass it into preflight and root-setup as a `{{q .ClientIP}}` template variable.
  - Make the fake sudo apply `env_reset`: keep only `PATH`, `HOME`, `USER`, `LOGNAME`, `SHELL`, `TERM`, `SUDO_*`.
  - Add a 6.17 row: a sudo user, password and NOPASSWD, with preflight passing and `sshd -T` called with the real client IP.
  - Add an optional §11 step that reinstalls with a sudo user (finding 8).

### 5. [major] The e2e and the provisioning tests build a bundle at default gzip under `-race`; the load-rerun plan cannot finish

- **Where:**
  - D24 (spec.md:275, tar.gz at default compression).
  - §10 e2e (:1852-1874: the bundle source is "the test binary").
  - §0.5 load rerun (:219-221: `TestProvisionHappyPath` and `TestClusterProvisionTwoProcess` join `load-flake-100`).
  - §12 item 22 (:2032-2033: "roughly 30–60 s").
  - §16 (:2143).
- **Problem:**
  - The e2e has to ship the `internal/app` race test binary as `aistudio2api`. It is measured at 112 MiB and grows with C3.
  - Compressing it with default gzip in the race-instrumented `BuildBundle` takes about 67 s on this box, before the upload
    and the dispatcher's two decompressions. Each test run has a fresh cache, so this cost is paid every time.
  - `postgate.sh`'s `load-flake-100` runs the set 100× on **one pinned core** next to a competing `yes`, under
    `-test.timeout 30m` for the whole set (`/home/user/claude-work/postgate.sh:12`). 100 × (≥ 70 s + child start and restart)
    is over 2 hours. The step times out every time.
  - The sentinel test (four full provisioning runs) and 6.6 have no stated bundle size. If they reuse the test binary, the
    plain `-race` run also gains minutes.
  - The CI note in `build.yml` already puts `internal/app` at 7–8 min of the 20 min limit.
- **Fix:**
  - Add a test-only `BundleOptions{GzipLevel}`. Tests use `gzip.NoCompression`, which stays deterministic and measures
    0.25 s; production keeps the default level.
  - Every test except the e2e ships a tiny fake binary (a copy of `/bin/sleep`).
  - Keep `TestClusterProvisionTwoProcess` out of `load-flake-100`, or run it ×5 in its own postgate step with its own
    timeout.
  - Restate §12 item 22 with measured numbers after commit 10, and add a mutation-free assertion that the e2e finishes in
    < 120 s under the gate.

### 6. [major] The e2e child cannot be started with `startAppChild`; lifecycle, output and race detection are unspecified

- **Where:** §10 (spec.md:1852-1874): "S2 §6 two-process rules: `startAppChild` env nonce, `GORACE=halt_on_error=1`, …,
  `t.Cleanup` kills leftovers"; "the child's output has L1 and L50 … no `DATA RACE`".
- **Problem:**
  - `startAppChild` (`internal/app/cluster_offchild_linux_test.go:106-140`) execs the test binary itself, captures
    stdout/stderr through pipes, and gets race failures from `cmd.Wait` (exit 66).
  - In C3 the child is started by the stub `start.sh`, run by the real dispatcher, run by sshtest's forced command. The child
    is daemonized and reparented to PID 1, so none of that works.
    - The nonce must travel through the sshtest session environment and the dispatcher, or be baked into the stub.
    - Output goes to a file.
    - The exit code is not observable.
  - The delete phase runs `wipe`, which removes `run/` and with it the pid file the cleanup would use. A failure between
    `start` and `stop` leaves an inert child running with a bound port. Under `-count` it accumulates.
- **Fix:**
  - Specify a new helper `startNodeViaStub`:
    - the stub `start.sh` runs `setsid ./aistudio2api -open-ui=false >logs/child.log 2>&1 &`;
    - it writes the pid both to `run/aistudio2api.pid` and to a test-owned file outside `INSTALL_DIR`;
    - the environment gets `GORACE=halt_on_error=1 log_path=<testdir>/race`.
  - `t.Cleanup` SIGKILLs the process group from the test-owned file.
  - Assertions read `logs/child.log` and require no `<testdir>/race.*` file.
  - Assert the cleanup: no process with the nonce in `/proc/*/environ` after the test.

### 7. [major] Q1 rests on a premise the project notes contradict, and the trade-offs of option (b) are not stated

- **Where:** §15 Q1 (spec.md:2076); §11 steps 1, 2, 7, 13 and 24.
- **Problem:**
  - Q1 calls the old server "老服务器（生产机）" and recommends a temporary controller.
  - The orchestrator's notes say otherwise: on 12-11 the user asked to move every account to the new server and **stop the
    old one**, and to make the old server the controller later (`/home/user/claude-work/progress.md:219`). The merge script
    was delivered (`:243`). The task text agrees: "old server = controller and accounts migrated back (C4)".
  - If the merge ran, the old server is idle. It is then the natural acceptance controller: same BT layout, Camoufox backend,
    real glibc and fonts for parity, and the controller C4 will use anyway. No production risk.
  - Option (b) has unstated costs:
    - the user must install, build and configure a whole controller, including the proxy pool with credentials, or step 7's
      3-sample proxy check and step 13's Camoufox process names cannot pass;
    - glibc, parity and fonts are then checked against a machine that never runs in production;
    - the node must be deleted and re-provisioned from the real controller in C4 (root password again; security #7: the
      temporary controller's key line stays unless deleted first).
- **Fix:** Rewrite Q1:
  - First ask whether the merge has been run and whether its rollback is still needed. Using the old server as a controller
    writes `runtime/cluster/` there.
  - (a) The old server, idle after the merge. Recommended when the merge is done and its rollback is no longer needed.
  - (b) A temporary machine, with the list of extra work above.
  - (c) The production machine, not recommended.
  - Make §11 branch on the answer: what to copy to a temporary controller, and that the node is deleted at the end under (b).

### 8. [major] The checklist assumes root password SSH works and that the controller can reach the node; nothing checks either first

- **Where:** §11 "Preparation" (spec.md:1908-1915), step 6 (:1920), §15 (no question about it), and the "需要你提前做的事" row
  (:2090).
- **Problem:** The whole flow starts with a password login (`login`, D18).
  - Stock Ubuntu 22.04 defaults to `PermitRootLogin prohibit-password`.
  - Cloud images often add `/etc/ssh/sshd_config.d/50-cloud-init.conf` with `PasswordAuthentication no`.
  - Some providers give an `ubuntu` user with sudo and no root login.
  - The provider's security group may not allow SSH from the controller's IP.
  - R line 276 already says "RM: yes for the root path … as the image ships them", but §11 never checks it. A user who pastes
    through the wizard meets `认证失败`, `服务器不接受密码登录` or a probe timeout, with no guidance. The sudo fallback is
    broken (finding 4).
  - First boot of a fresh cloud VM also runs cloud-init and unattended-upgrades. These hold the dpkg lock, often for more than
    the 600 s `DPkg::Lock::Timeout` (Appendix B), so `root-setup` fails on the first try.
- **Fix:**
  - Add step 0 on the node (paste block):
    - `sshd -T | grep -E '^(permitrootlogin|passwordauthentication|kbdinteractiveauthentication|port) '`;
    - `cloud-init status --wait 2>/dev/null; while pgrep -f 'apt|dpkg|unattended-upgr' >/dev/null; do sleep 10; done`.
  - Add on the controller: `nc -vz -w 5 "$NODE_IP" "$SSH_PORT"` or `timeout 5 bash -c "</dev/tcp/$NODE_IP/$SSH_PORT"`.
  - Branch: root plus password allowed → root; otherwise a sudo user (needs finding 4 fixed).
  - Add a question: which provider, which login user, and whether the security group allows SSH from the controller.
  - Add "open SSH from the controller's IP in the security group" to "需要你提前做的事".

### 9. [major] The rollback section cannot be followed on the user's servers

- **Where:** §11 "Rollback" (spec.md:1997-2002), §13 (:2052).
- **Problem:**
  - **Code:** "`git revert` of commits 10..1" is a repository operation. The servers are deployed with
    `git fetch … && git reset --hard FETCH_HEAD && ./start.sh build && ./start.sh restart` (step 1). The user needs the
    deploy-side command and the commit to go back to.
  - **Nodes:** A C2 binary cannot delete nodes. After a code rollback, every installed node keeps running inert under cron
    `@reboot`, with the controller key installed, until someone cleans it by hand. The section never says "delete the nodes
    before rolling back the controller".
  - **Manual node removal fails or is unsafe:**
    - `userdel aistudio` refuses while the node process runs as `aistudio` ("user aistudio is currently used by process N").
      The next `rm -rf <安装目录>` then deletes files under a live process.
    - The ufw rule (if ticked) and `/etc/default/earlyoom` stay.
    - `<安装目录>` must be typed by hand into an `rm -rf`.
- **Fix:**
  - Controller code rollback: delete or force-delete every node, then turn off controller mode, then deploy the previous
    commit (`git reset --hard <previous commit> && ./start.sh build && ./start.sh restart`).
  - Node full removal as one guarded block:
    ```bash
    D=/opt/aistudio2api
    [ -f "$D/start.sh" ] || { echo 不是安装目录; exit 1; }
    sudo -u aistudio "$D/start.sh" stop
    sudo -u aistudio "$D/start.sh" disable
    pkill -u aistudio
    sleep 2
    userdel aistudio
    rm -rf -- "$D" /usr/local/lib/aistudio2api
    ```
    Add the drop-in and ufw lines, guarded by `[ -f … ]` and `ufw status`.
  - Recommend a provider snapshot of the fresh server before step 5, so a clean re-run is one click.

---

## Minor

### 10. [minor] The gate scripts the spec relies on do not cover `internal/cluster/fleet`

- **Where:** §0.5 (spec.md:154-171, :219-221); `/home/user/claude-work/gates.sh:17-21`; `postgate.sh:9-12`.
- **Problem:**
  - `gates.sh`'s offline `unshare -n` loop is `app aistudio api cluster`. The spec's manual list adds `cluster/fleet`, but
    nothing updates the script. `fleet` is exactly where a stray external dial would hide.
  - `postgate.sh` builds only `./internal/app`. The two `fleet` keepalive tests the spec adds to "the load set of their
    package" have no load step.
  - Both scripts run as root on this box, so the dispatcher and root-setup tests run as root locally (`NODE_USER=root`) but
    as `runner` on CI. Security #16 covers the safety side.
- **Fix:**
  - State in §0.5 that commit 4 extends `gates.sh` (offline loop plus `cluster/fleet`; `bash-n` step plus
    `internal/cluster/fleet/ctlscript/*.sh` and `start.sh`).
  - State that it extends `postgate.sh` with a `load-fleet-100` step that builds `./internal/cluster/fleet`.
  - Record in the gate notes which user ran the tests.

### 11. [minor] The restricted key line, forced command and `sshd -T` parsing meet real sshd only on the user's server

- **Where:** commit 4 tests (spec.md:1109-1147), commit 5 tests 9-11 (:1293-1298), RM3, RM4, RM16.
- **Problem:**
  - sshtest simulates `command=`, `restrict` and `permitopen` (`ForwardTarget`), and `sshd -T` output is a fixture.
  - A wrong `authorized_keys` option string makes real sshd ignore the line: "bad options", which shows up as `verify-key`
    auth failure. The first time such a mistake can surface is the user's real run, with a turnaround of hours.
- **Fix:** Add `TestRealSSHDIntegration`, skipped unless `/usr/sbin/sshd` exists:
  - start `sshd -D -f <tmp>/sshd_config -o UsePAM=no -o StrictModes=no -p <free port>` as the current user on 127.0.0.1,
    with a temporary host key;
  - install `RestrictedKeyLine` into a temporary `AuthorizedKeysFile`;
  - assert: the dispatcher runs as the forced command, `bash -c id` gets 64, `-L` to `NODE_PORT` works, `-L` to `:22` is
    prohibited, and `sshd -T -C …` output parses with `ParsePreflight`.

  It runs wherever openssh-server is installed and makes RM3, RM4 and RM16 a confirmation instead of a first contact.

### 12. [minor] Restart detection compares raw `boot_ms`; the e2e restart assertion can flake

- **Where:** commit 6 restart (spec.md:1443-1444, "a status with a smaller `boot_ms`"); commit 7 boot trigger (:1601-1602);
  §10 e2e (:1870-1871).
- **Problem:**
  - `boot_ms` is milliseconds since process start (`internal/cluster/proto.go:222-223`).
  - Suppose the last status before a restart was taken shortly after boot (for example 4 s), and the first good status after
    the restart lands later than that (6 s after the new start). The new value is larger, so the restart is missed.
  - That stalls the restart op for its 10 min, skips the boot-triggered sync, and fails the e2e under load.
- **Fix:**
  - Compare the node's boot instant, `status.time − boot_ms` (or controller receive time − `boot_ms`). A restart is "boot
    instant moved forward by > 2 s".
  - Add a `TestStatusPollerTransitions` row with a restart observed at a larger `boot_ms`.

### 13. [minor] Step 19's expected states do not follow D16, and planned restarts raise loss alerts

- **Where:** §11 step 19 (spec.md:1979: "state 连接中 → 就绪 within ~2 minutes"); D16 (:267); restart op (:1443-1444).
- **Problem:**
  - A restart keeps the SSH connection. `connecting` needs "no successful status since fleet start or reconnect", so the
    row never shows 连接中.
  - If the restart takes ≥ 15 s (three 5 s polls), it goes `suspect` with L36 WARN and an alert. Past 90 s it goes `lost`
    with L37.
  - The user will report a mismatch. In C4, with thousands of accounts to assemble, every planned restart (and C5 update)
    will log loss warnings.
- **Fix:**
  - While a `restart` op runs, hold the derived state at a new display state `restarting` (重启中). Count no failures and
    write no L36/L37 until the op finishes or times out.
  - Add a 6.28 row.
  - Change step 19's expectation to "重启中 → 就绪".

### 14. [minor] The `start` deadline (20 min) is shorter than the Camoufox download timeout (30 min)

- **Where:** §0.8 step 11 (spec.md:334); risk table (:2045); Appendix F X3.
- **Evidence:** `internal/camoufoxnative/download.go:55`: `client := &http.Client{Timeout: 30 * time.Minute}`. Assembly,
  including the download, runs before the listener (`internal/app/app.go:77` then `:224`), so `/health` only answers after
  the download.
- **Problem:** On a slow GitHub link, `start` fails at 20 min while the download continues and may succeed at minute 25. The
  retry then races a process that is still starting.
- **Fix:**
  - Make the deadline 35 min, or "no progress for 10 min". Progress = the size of
    `runtime/camoufox*` temp files grows; `cluster-ctl status` can report it.
  - The error text names the download.

### 15. [minor] The checklist misses checks for scope items it is meant to accept

- **Where:** §11 (spec.md:1901-2002) against the C3 scope and R §1.20.
- **Missing:**
  - **Capacity push.** No step checks that the node `.env` got the scaled limits, or that a capacity override reaches the
    node. Add:
    - `grep -E '^(MAX_ACTIVE_WORKERS|WARM_WORKER_LIMIT|WARM_STARTUP_CONCURRENCY|ULTRA_|PRO_|EXTRA_)' <安装目录>/.env`,
      compared with the capacity shown in the row;
    - set an override of 20 and confirm the sum becomes 16.
  - **Host metrics.** No step compares the row's CPU, memory and disk with `nproc; free -m; df -m <安装目录>` on the node.
  - **RM15, second half.** "A restart-required item is flagged" is never exercised; step 18 changes only `REQUEST_TIMEOUT`.
    A restart-required key (`PROXY`, `WAA_BACKEND`) is unsafe to change on a production controller. That is one more reason
    for finding 7's branch: on an idle or temporary controller, toggle one and check the per-node 重启 prompt.
  - **Launch environment.** Security #27 shows the node may run with `LC_ALL=C`, and locale/timezone feed the browser
    fingerprint. Add:
    `tr '\0' '\n' </proc/$(cat <安装目录>/run/aistudio2api.pid)/environ | grep -E '^(LANG|LC_ALL|TZ)='` against the
    controller's values.
  - **Node reboot.** RM11 checks that the cron lines exist, not that they work. Add: `reboot` the node; within 5 min the row
    returns to 就绪 without a password.
  - **Hot disable with a node present (X36).** Add an optional step: turn off controller mode, see the node keep running
    inert, turn it back on, see it reconnect.

### 16. [minor] The checklist is hard to paste safely

- **Where:** §11 throughout (spec.md:1903-2002).
- **Problems:**
  - Commands contain `<安装目录>`, `<主控目录>`, `<节点IP>` placeholders, which bash reads as redirections if the user
    misses one.
  - No `cd` into the program directory.
  - Step 2 says "`CLUSTER_MODE=controller` in `.env`" with no command, and checks `local_accounts` "in the servers tab
    header", which commit 9's UI does not define. No `curl` command is given either.
  - Step 1 says "Back up" with no command.
  - Step 10:
    - uses `sleep 2` (short on a high-RTT link);
    - uses `kill %1` twice (fragile when pasted);
    - its `curl` can pick up a `http_proxy` from the shell; use `--noproxy '*'`.
  - Step 3 cites Q13 (the playground) for the whitelist.
  - RM17 is placed before step 24 but uses it.
  - Step 16 says "测试代理 is not available" while Appendix D forwards `POST /api/proxy/test`.
  - The section is in English. The user works in Chinese and pastes.
- **Fix:**
  - Ship §11 as a Chinese paste guide (commit 10 or the hand-back), opening with one variable block:
    ```bash
    C=/www/wwwroot/Chat2API/build
    D=/opt/aistudio2api
    NODE_IP=…
    SSH_PORT=22
    NODE_PORT=2048
    ```
    Use only `"$D"`-style references afterwards.
  - Give:
    - `cp -a .env .env.bak-c3 && tar czf /root/cluster-bak-$(date +%F).tgz runtime/cluster` (and say the archive is
      secret);
    - `curl -s -H "X-Admin-Token: $(cat .admin-token)" http://127.0.0.1:<port>/api/cluster/summary` for `local_accounts`;
    - `ssh -f -o ExitOnForwardFailure=yes …` plus `pkill -f 'L 18080'` for step 10.
  - Fix the cross-references.
  - Add a "what to send back" line: step number, ✓ or ✗, and the step error text. Not `provision.json`, which contains the
    node IP and the controller's IP from `sshd -T` and preflight.

### 17. [minor] The sentinel commands give a false alarm

- **Where:** §11 step 8 (spec.md:1929-1942). Security #14 covers the password on the command line; use its `-f <(…)` fix.
- **Problem:**
  - `grep -r` over `/var/log` and `/tmp` often exits 2: files vanish or rotate during the scan. The user then sees
    `grep 退出码=2` against "Expected … `grep 退出码=1`" with nothing listed.
  - `journalctl --since today` misses an install done yesterday in the node's timezone.
- **Fix:**
  - Expected: "no file listed (exit code 1, or 2 when only unreadable files were skipped)".
  - Use `journalctl --since -2d`.

### 18. [minor] Web tests reach only pure modules; the risky App.vue logic and two helpers in `api.ts` stay untested

- **Where:** commit 9 tests (spec.md:1816-1838); App.vue changes (:1807-1811); M55 (:1837).
- **Evidence:**
  - `npm test` is `node --experimental-strip-types --test src/*.test.ts` (`web/package.json`). Tested modules import only
    types from `@/…`.
  - `web/src/api.ts:59` has a runtime `import { readStorage } from '@/storage'`, which plain node cannot resolve.
  - `parseAdminEvent` is a non-exported function in `api.ts:313`.
- **Problems:**
  - M55 ("parse test row … exported helper") cannot run unless `parseAdminEvent` moves into a module node can import.
  - The `withClusterNode` wiring inside `adminEventsURL`/`usageExportURL` and the `clusterHeaders` merge inside
    `requestJSON` are untested.
  - `switchNodeView` (close events, reset, refetch, reopen) has no test. In-flight responses from the previous view can land
    after the switch and mix controller data into node view, or the other way round.
  - Test 9's "the input model is cleared" is component state, which `node --test` cannot see.
- **Fix:**
  - Move `parseAdminEvent` and the two URL builders into a pure module (relative imports only).
  - Add a view epoch to `clusterView.ts` (`viewEpoch()` captured before each request; `isCurrent(epoch)` checked before
    applying the result), and test that a response from epoch n is dropped after switching to n+1.
  - Restate test 9 as "the client keeps no reference to the body".
  - Note that new TS modules must use erasable syntax only: no `enum` or `namespace`, since strip-types rejects them.

### 19. [minor] The effort is low where C2's own history says it runs over

- **Where:** §16 (spec.md:2123-2144), Q14.
- **Evidence:**
  - C2 budgeted 15–19 h of review and gates for 9 smaller commits (C2 spec §13).
  - C2's run then needed:
    - extra fixer rounds (c5 fixer 2, c6 fixer 2, c8 fixer);
    - a FAILed final on 4a/4b that took a third fix round (`progress.md:225-230`);
    - a merge-migration bash script that needed fixer, fixer 2 and F10–F13 rounds, and a fix workflow after the user's first real run (`progress.md:228-243`).
  - C3 adds three bash scripts that run as root on real systems, a Vue tab, and an SSH stack.
  - Gate machine time alone is 25–30 min × 10 commits × 3 rounds ≈ 12.5–15 h, against a 22–28 h row.
  - "Supporting the real-machine run 4–8 h": each real-machine finding is a fix commit, a full gate run (~30 min), a
    redeploy and a user re-run across time zones. Findings 4, 7, 8 and 14 alone are likely first-run findings.
  - Findings 1, 2, 5 and 6 add about 6–10 h to commits 4 and 10.
- **Fix:**
  - Raise "review, fixes, gates" to 35–45 h, real-machine support to 10–20 h, and commit 4 to 24–30 h. The total becomes
    roughly **185–245 h (23–31 person-days)**.
  - Say that gate machine time is part of wall time, not person time.
  - Recompute the Q14 trims accordingly.

### 20. [minor] The risk list misses the risks most likely to stop the acceptance and the test infrastructure

- **Where:** §13 (spec.md:2035-2050).
- **Missing rows (mitigation in the finding named):**

  | Risk | Mitigation in |
  |---|---|
  | Provider SSH defaults: root login, password auth, security group | 8 |
  | sudo `env_reset` | 4 |
  | First-boot apt lock | 8 |
  | GitHub reachable but the release CDN (`objects.githubusercontent.com` / `release-assets.githubusercontent.com`) not | 22 |
  | needrestart on 22.04 restarting services during `apt-get install` (observe in the real run; set `NEEDRESTART_MODE=l` in root-setup) | this row |
  | Fakes drifting from OpenSSH/sudo behaviour | 11 |
  | synctest incompatibilities in x/crypto | 1, 2 |
  | CI and load-rerun time | 5 |
  | A failed acceptance leaving a half-configured server | snapshot, 9 |

- **Fix:** Add these rows.

### 21. [minor] Two test expectations are host-dependent or undefined

- **Where:**
  - test 3.1 (spec.md:924-925, `cpu_busy` present "≥ 1 s later on the injected clock");
  - `hoststat` (:796-799);
  - the procscan and renice real-process tests (:836-839, :938-940).
- **Problem:**
  - With an injected clock and real `/proc/stat`, two reads in the same tick give Δtotal = 0, and busy = 0/0. The spec never
    says what happens then.
  - The real-process tests exec a copy of `/bin/sh` from `t.TempDir()`. They fail rather than skip when `TMPDIR` is `noexec`.
- **Fix:**
  - Define Δtotal = 0 → `cpu_busy` absent, and test it.
  - Skip with a message on `EACCES` from exec.

### 22. [minor] Q2 and Q4 ask for the wrong facts or check the wrong host

- **Where:** §15 Q2, Q4 (spec.md:2077, :2079); §11 step 4 (:1914).
- **Q2 problem:** The command lacks:
  - `cd` into the program directory;
  - `uname -m`, which D36 needs to match;
  - `go version`, which D23's fallback needs;
  - any check on the **new** server.
  `file` may be absent on minimal images.
- **Q2 fix:** Two paste blocks.
  - Controller:
    ```bash
    cd /www/wwwroot/Chat2API/build
    head -3 /etc/os-release; uname -m; ldd --version | head -1; go version
    command -v file >/dev/null && file aistudio2api; command -v dpkg fc-list
    ```
  - New server:
    ```bash
    head -3 /etc/os-release; uname -m
    sshd -T | grep -E '^(permitrootlogin|passwordauthentication|port) '
    df -h /opt
    ```
- **Q4 problem:** `curl -sI https://github.com` proves nothing about the release asset. The download
  (`internal/camoufoxnative/download.go:53`) redirects to a GitHub CDN host, which is often filtered separately.
- **Q4 fix:**
  ```bash
  curl -sSL -r 0-1023 -o /dev/null -w '%{http_code} %{url_effective} %{speed_download}\n' https://github.com/daijro/camoufox/releases/download/v152.0.4-beta.29/camoufox-152.0.4-beta.29-lin.x86_64.zip
  ```
  Expect `206`.

---

## Nit

### 23. [nit] Four questions do not need the user

- **Where:** Q5, Q7, Q11, Q13 (spec.md:2080, :2082, :2086, :2088).
- **Problem:**
  - Q5 only sets a default that the wizard lets the user edit.
  - Q7, Q11 and Q13 are product defaults the user has no basis to judge.
  - Q9 is moot unless Q2 shows a controller glibc newer than 2.35.
- **Fix:** Move Q5, Q7, Q11 and Q13 to §15.B. Make Q9 conditional on Q2's answer. A shorter list gets better answers.

### 24. [nit] Off mode still shows a red 404 in the browser console

- **Where:** D41 (spec.md:292), §0.10 web row (:483).
- **Problem:** D41 says "no `console.error`", but browsers log the failed `GET /api/cluster/summary` (404) as a red network
  line on every off-mode page load. Users who open devtools may report it.
- **Fix:** Say so in the README "多服务器（预览）" off-mode note and in D41, so a user who reports it can be told it is
  expected.

### 25. [nit] The e2e misses two cheap assertions

- **Where:** §10 (spec.md:1866-1874).
- **Problem:** The e2e does not assert that the row has no alerts (the version matches, since the shipped binary is the test
  binary). It also does not check the node process's `LANG`/`TZ` against `write-launch-env` (security #27).
- **Fix:** Add both.

### 26. [nit] The fake sudo models only part of real sudo

- **Where:** fake sudo (spec.md:1105-1107).
- **Problem:** The fake does not model the first-use lecture on stderr, `secure_path`, or `env_reset` (finding 4).
- **Fix:** List what it models and what it does not. A reviewer can then see which real-sudo behaviours only the real machine
  checks.

---

## Checked and sound (no finding)

- The off-mode surfaces: `TestClusterOffC3Surfaces`, layers 1–4, the child counters and the web off test. They test what the
  golden cannot see.
- The `/health`-before-download question: assembly, including the Camoufox download, runs before `net.Listen`
  (`internal/app/lifecycle.go:181-237`, `app.go:77`/`:224`). So `start` does cover the download and `check-deps` runs on
  real files.
- `TestNodeViewMatrixCoversAllRoutes`: every `/api/` route in `internal/api` is registered with
  `HandleFunc("<METHOD> /api/…")` (71 patterns, no `Handle("GET /api…")`), so a source scan is reliable.
- Pure functions (capacity, `ScaleLimits`, `DeriveNodeState`, overlay, redactor, `SecretBytes`, the preflight parser) are
  table- and property-tested. The mutation list hits each with a named test.
- Inert node start: the L1 line `集群节点：等待主控分配 | 节点=…` exists (`internal/app/cluster_log.go:129`), so step 17's
  log expectation holds.
