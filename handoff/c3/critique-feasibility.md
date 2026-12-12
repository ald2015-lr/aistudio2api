# C3 spec critique: feasibility against 85bbd87

Lens: does each commit fit the existing code (types, locks, lock order, generation swap, hot config, router chain, web build)?
Are the fork-today refs accurate? Is the commit order buildable? Is anything missing from handoff §4 items 6–7? Does off-mode
byte-identity hold? The repo at /home/user/wt-c2 was not modified (HEAD 85bbd87, `git status` clean).

**Overall.** The commit order builds. Each commit compiles on top of the previous ones (1 → API types, 2 → stdlib types,
3 → node side, 4/5 → `fleet`, 6 → wiring), with no forward references. I spot-checked about 45 `file:line` refs and they are
accurate apart from findings 18, 19 and 23. Two checks passed as written:
- `go build -mod=readonly golang.org/x/crypto/ssh .../knownhosts` works offline with go.sum unchanged.
- `internal/cluster` is standard-library only today (`go list` shows no dotted imports).

Off-mode byte-identity holds on the server:
- The routes sit behind `clusterControl`'s off pass-through (api/cluster_admin.go:60-63).
- `/internal/` is mounted only on nodes (app.go:338-340).
- Unset cluster keys are omitted by `Config.save` (config.go:679-686).
- The page save builds `cfg` without copying `saved.Cluster`, so values set only in the process environment are never written
  (app/admin.go:1483-1487, :1741).
- The golden already sends `POST /api/cluster/nodes` and `X-Cluster-Node` in off mode (cluster_off_golden_test.go:528-546).

The problems are below: mostly runtime and test feasibility, plus one docs carry-over loss.

---

## Major

**1. Keepalive design stacks requests on x/crypto/ssh's global-request mutex. The synctest keepalive tests would hang, and production leaks goroutines.**
- *Where:* commit 4, `fleet/sshconn.go` keepalive bullet; tests 4.11 `TestSSHKeepaliveSuspect` and 4.12 `TestSSHKeepaliveDuringUpload`;
  M19 and M20.
- *Problem:* the spec sends "every 10 s `SendRequest("keepalive@openssh.com", true, nil)` in a goroutine, wait ≤ 10 s". In
  x/crypto v0.55.0, `mux.SendRequest` holds `globalSentMu` for the whole wait (ssh/mux.go:144-147, then `<-m.globalResponses` at
  :183). When the peer does not answer (`IgnoreKeepalive`), the first keepalive goroutine blocks forever. Every later tick's
  goroutine then blocks on `globalSentMu.Lock()`.
- *Why the tests hang:* under `testing/synctest`, a goroutine blocked on `sync.Mutex` is not durably blocked. The bubble's fake
  clock stops advancing, so the 3rd-timeout and 60 s / 120 s assertions never complete and the test hangs until `-timeout`.
- *Why production leaks:* one goroutine accumulates per 10 s for as long as the peer stays silent. Test 4.12 deliberately keeps
  the connection open while bytes flow, so the pile-up grows (12 goroutines in its 120 s scenario).
- *Fix:* at most one outstanding keepalive per connection. On each tick, if the previous request has not returned, count one
  more failure and do not send. Recovery is the outstanding call returning. Say this explicitly in commit 4 and make M19/M20 still
  bite. Add a test assertion: goroutine count stays flat over N ignored ticks.

**2. The dispatcher's `export LC_ALL=C` (and the session's PAM `LANG`) leaks into `./start.sh start|restart`. Node processes started by the controller ignore `write-launch-env`.**
- *Where:* Appendix A start-up step 1; the `start stop restart …` row; step 9 `write-launch-env`; D25; RM-level env parity.
- *Problem:* start.sh's `launch_env_plan` fills `LANG`/`LC_ALL`/`LC_MESSAGES`/`TZ` from `run/watchdog.conf` only when the process
  environment lacks them (start.sh:1191-1201). If any of `LANG`/`LC_ALL` is set, it also skips the system-LANG fallback.
- *Effect:* the dispatcher exports `LC_ALL=C`, so the node app and its Camoufox children launched through `cluster-ctl start`
  (step 11) and `restart` (restart op, RM12) run in the C locale. A process launched by the cron watchdog (enabled one step
  earlier) gets the controller's values instead, so the result is nondeterministic.
- *Second leak:* even without the export, Ubuntu's sshd PAM stack (`pam_env` with `/etc/default/locale`) puts the node's own
  `LANG` into the forced-command session, which again shadows `watchdog.conf`.
- *Consequences:* the app uses `LC_ALL`/`LC_MESSAGES`/`LANG` for new accounts' default language (start.sh:1213-1216), so this
  defeats the parity goal of step 9. The inherited `umask 077` and the restricted `PATH` also reach the app.
- *Fix:* keep `LC_ALL=C` local to the dispatcher's own commands (`LC_ALL=C grep …`). Invoke start.sh as
  `env -u LANG -u LC_ALL -u LC_MESSAGES -u TZ ./start.sh <verb>` with umask restored to 022/027. Add a dispatcher test: the stub
  start.sh records its environment, and `LC_ALL`/`LANG` must be absent.

**3. Tests rely on PATH stubs that the dispatcher's hard-coded `PATH` defeats.**
- *Where:* Appendix A start-up step 1 (`PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin`).
- *Affected tests:* commit 4 `ctlscript_linux_test.go` ("PATH stubs for `ldd`, `curl`, `dpkg-query`, `fc-list`"):
  - 4.24 needs an `ldd` stub printing `libfoo.so => not found`;
  - 4.27 needs a "curl stub ok";
  - 4.18, plus the commit 6 and commit 10 harnesses, which run the real dispatcher.
- *Problem:* the dispatcher resets `PATH` before running any command, so stubs placed on the test's `PATH` are never found. 4.24
  cannot produce `missing` on a healthy host, and the `curl` stub is ignored.
- *Fix:* add an optional conf key (e.g. `TEST_PATH_PREFIX`, regex-checked absolute path) in the root-owned `cluster-ctl.conf`. The
  dispatcher prepends it to `PATH`. Production never writes it, and the conf is 0644 root:root, so this adds no attack surface.
  Alternatively, drop those stub-based rows and assert only on real binaries.

**4. Root and preflight scripts are fed to `bash -s` on stdin with no stdin isolation. On 22.04, apt/dpkg children (needrestart, debconf, ucf) can eat the rest of the script or block.**
- *Where:* §0.9 item 5; Appendix B (`"${APT[@]}" update|install`, `systemctl …`); Appendix C; `RootSession.Run`.
- *How bash reads the script:* with `bash -s`, bash reads the script from the same fd 0 incrementally (byte by byte on a pipe),
  so it can hand the rest of stdin to the commands it runs.
- *Failure 1:* any command that reads stdin silently swallows the remaining script text. Candidates include maintainer scripts,
  `needrestart`'s apt hook (on by default in 22.04 server images; it prompts unless `NEEDRESTART_MODE=a`) and `ucf`. The step
  then "succeeds" with later `@@STEP` markers missing.
- *Failure 2:* the command waits on the SSH channel and the step hangs.
- *Gap:* `DEBIAN_FRONTEND=noninteractive` alone is not the documented guard for needrestart.
- *Fix:*
  1. Wrap the whole body: `main() { … }; main "$@" </dev/null`. bash must parse the full function before running it, so the
     script is consumed before any child runs, and children get `/dev/null`. In the sudo form the password line is still read
     first.
  2. Export `NEEDRESTART_MODE=a` and `UCF_FORCE_CONFFOLD=1`.
  3. Add a stub-run row in which the stub `apt-get` does `cat >/dev/null`, and assert every `@@STEP` still appears.

**5. The non-root sudo path loses `SSH_CONNECTION`, so preflight's client IP is empty.**
- *Where:* Appendix C `ssh_client_ip` ("first field of `$SSH_CONNECTION`") and `sshd_<key>` via `sshd -T -C …,host=<client ip>,addr=<client ip>`;
  D38 ufw rule (`CONTROLLER_IP`); `RootSession.Run` `sudo -n bash -s` and `sudo -k -S -p '' bash -s`.
- *Problem:* Ubuntu's sudo uses `env_reset`, and `SSH_CONNECTION` is not in the default `env_keep`. Under sudo,
  `ssh_client_ip` is empty. Then:
  - `sshd -T -C …addr=` gets an empty address, so either `sshd_error` is fatal or Match evaluation is wrong;
  - with "防火墙只放行主控" ticked, `ufw allow from ""` fails under `set -e`.
- *Why tests miss it:* sshtest's fake sudo (test 5.11c, 6.17) passes the environment through.
- *Impact:* the user's acceptance logs in as `root`, so it is unaffected. Every sudo user on a real host is affected.
- *Fix:*
  1. Before the sudo session, run a plain (non-sudo) exec that prints the first field of `$SSH_CONNECTION`, validate it as an IP,
     and render it into both scripts as a `q` parameter.
  2. Make the fake sudo clear the environment like `env_reset`.

**6. Handoff carry-overs get dropped: §10 says "§4 item 6 replaced by the C4/C5 carry-overs of §14", but §14 omits most of C2's C4/C5 list and item 7's second half.**
- *Where:* spec §10 (docs/handoff.md bullet) and §14.
- *Missing from §14 but present in handoff.md:176-182:*
  - entry-guard staging of node-owned IDs;
  - `Direct`/`Group` computed before assignment;
  - staged commit/discard, `auth-update`, `owner`;
  - migration out/bundle/in interfaces with `cluster_migrating`;
  - `setClusterPorts` when the first node gets ports;
  - migration journal and `.incoming` recovery; moving out running `unowned` accounts;
  - tombstones;
  - lifting the node-side delete refusal (plan §8.1);
  - the `refreshGateLocked` staging limitation;
  - "a node with no ports writes no per-entry pause lines / do not claim accounts without ports";
  - C5: stale move only on post-restart claims.
- *Also missing:* item 7's "C4 reads the node's per-(partition, model) overload-brake state (`probe_gate` `Snapshot`), later the
  quota-probe gate".
- *Effect:* §0.2 lists some of these as out of scope, but replacing item 6 with §14 loses the rest from the cross-batch memory.
- *Fix:* say "§4 item 6: mark the C3 bullets done; keep the C4/C5 bullets and append §14". Add the item 7 overload-brake/quota-gate
  read to §14's C4 list.

## Minor

**7. `clusterFleetStarts == 0` cannot be asserted in `TestOffModeChildProcess`.**
- *Where:* §0.10 item 5 and the modified-files row for cluster_offchild_linux_test.go.
- *Problem:* the counter is a package global in the *child* process. The parent test only sees HTTP, output and files
  (cluster_offchild_linux_test.go:319-389). `clusterRegistrarStarts` is only ever read in-process (cluster_switch_test.go:555).
- *Fix:* keep the counter assertion in the in-process `TestRunCommandOffNoClusterSideEffects` (cluster_mode_test.go:579). The
  child test asserts the absence of files only.

**8. Test 5.4 contradicts commit 6's test hook.**
- *Where:* test 5.4 `TestRootPrefixOnlyFromTests` ("no assignment to `TestRoot` in non-test files outside setup.go") versus commit
  6 `clusterFleet.rootPrefix` ("只给测试").
- *Problem:* `cluster_provision.go` must set `RootSetupParams{TestRoot: fleet.rootPrefix}`, which is a non-test assignment, so the
  commit 5 test fails as soon as commit 6 lands.
- *Fix:* allow exactly that one field-to-field assignment, or change the rule to "`TestRoot` is assigned only from the
  `rootPrefix` field, and `rootPrefix` is set only in `_test.go`".

**9. The template rules and the template are inconsistent.**
- *Rule versus content:* §0.9 item 5 and test 5.1 allow "only `{{q .Field}}` actions", but Appendix B uses `{{.Dispatcher}}`.
- *Field mismatch:* the template uses `.ExtraFontsList`, `.DisableRootPasswordFlag`, `.UFWFlag` and `{{q .NodePort}}` (an int),
  while `RootSetupParams` has `ExtraFonts []string`, `DisableRootPassword`, `UFWControllerOnly bool` and `shellQuote(string)`.
- *Fix:* specify a derived, all-string view struct for rendering. Let the parse-tree test allow exactly one non-`q` action
  (`.Dispatcher`).

**10. The 64-hex redaction rule collides with parsed hashes.**
- *Where:* §0.9 item 6 ("any standalone 64-hex word"), §0.8 steps 5/11/12/16, D17.
- *Problem:* several values the controller must parse are 64-hex: `binary_sha256` in `status`, the Camoufox and `fonts_hash`
  values in `check-deps`, and the `install-bundle <sha256>` argument.
- *Consequences:*
  - if the implementer redacts before parsing, D17 and `env-parity` break;
  - parity warnings that quote hashes would show `[已打码]`.
- *Fix:* state that parsing uses the raw stdout bytes and that the redactor applies only to stored output, errors and logs. Let
  parity warnings show 12-hex short digests, which the redactor already spares.

**11. An invalid `CLUSTER_MODE` line blocks every partial update and the sync trigger.**
- *Scenario:* the controller is running because of C2's rule "invalid `CLUSTER_MODE` + `state.json` present (not disabled) →
  controller" (handoff Q6), and the file still contains `CLUSTER_MODE=bogus`.
- *Partial updates fail:*
  - `ReadClusterSettingsFile` returns `Mode:"bogus"` (D5).
  - `SaveClusterSettings` validates `Mode` (config/cluster.go:96-98) and rejects it.
  - So `{"browser_nice":7}` fails, through `cluster.Pathless`, as an internal error that names `CLUSTER_MODE`.
- *Sync never fires:* `applyClusterConfigLocked` returns early on an invalid `CLUSTER_MODE` (cluster_switch.go:73-75), so
  `settingsChanged` is never called.
- *Fix:* when `mode` is not in the update, write the raw mode line untouched and skip its validation, or answer a clear 409.
  Call `settingsChanged` before the early return, or from `updateClusterSettings` directly.

**12. Frontend view-switch race, and a saved `servers` tab before the mode is known.**
- *Race:* `switchNodeView` resets state and reopens events. Responses from a `refreshAll` that was already in flight can still
  land afterwards and mix the controller's data into the node view, or the reverse. The `seq` version logic does not separate
  them, because each server has its own seq origin.
- *Saved tab:* `validTabs` gains `servers`, and the saved tab is accepted at load, before `clusterMode` is known (App.vue:129-140).
  In off mode `currentTab='servers'` falls through to the `v-else` `PlaygroundPanel` (App.vue:2054-2063).
- *Fix:* add a view-generation token checked by every response handler. After the summary resolves, reset `currentTab` to `logs`
  if it is not in `visibleTabs`.

**13. Preflight does not check `StrictModes` path ownership.**
- *Where:* Appendix C. `strictmodes` is collected, but there is no check.
- *Problem:* sshd refuses public-key login when any ancestor of `~/.ssh` is neither root- nor user-owned, or is group/world
  writable.
- *Who hits it:* the Q5 (b) path `/www/wwwroot/Chat2API/build` on BT-panel layouts, where ancestors are often owned by `www`.
- *Effect:* `verify-key` fails with a bare auth error after the root script has already run.
- *Fix:* emit the owner and mode of each ancestor of the install dir in preflight. Make it fatal when `strictmodes=yes` and any
  ancestor violates the rule, with a message that names the problem.

**14. `start`/`restart` run through `| sed` and die with the session.**
- *Where:* Appendix A start-family row; `NodeConn.Exec` (cancel → `Signal(KILL)` + close); D27/D28.
- *Problem:* `./start.sh restart 2>&1 | sed …` writes to the SSH channel. A controller restart, hot disable or network drop
  during the up-to-7-minute restart kills the dispatcher (KILL) and then `sed`/`start.sh` (SIGPIPE).
- *Recovery and residual cost:* `restart` deliberately writes no stop mark (start.sh:617-621) and the cron watchdog relaunches,
  so the node recovers. But the op reports failure, and the node is down for a watchdog cycle.
- *Fix:* `trap '' PIPE HUP` in the dispatcher for these verbs. Tee output to `run/cluster-ctl-<verb>.log`. `Exec` must not send
  KILL for start/stop/restart; it only closes the session.

**15. `gates.sh` does not cover `internal/cluster/fleet` offline.**
- *Where:* §0.5 says to run `/home/user/claude-work/gates.sh`.
- *Problem:* its offline loop is `for p in app aistudio api cluster`, and it writes `/tmp/off-$L-$p.test`. Adding `cluster/fleet`
  breaks the path because of the slash.
- *Fix:* the commit 1 implementer updates gates.sh to sanitize `$p` (`${p//\//-}`) and adds `cluster/fleet`.

**16. The fleet's initial parameters can be stale.**
- *Problem:* `startup(ctx, cfg)` receives `manager.generation().config` (cluster_mode.go:365), or `manager.current.config` on hot
  enable (cluster_switch.go:168). That generation config dates from assembly and does not carry later edits to the four keys.
- *Fix:* `fleet.start` seeds its parameters from `config.Load(manager.configPath)` (with `effectiveOverrides()`), the same source
  `settingsChanged(saved)` uses.

**17. A GET can write files.**
- *Where:* commit 6, `ClusterSettingsFull` calls `LoadControllerKey(create=false)`.
- *Problem:* per its own contract that function repairs modes, which is a write on a GET.
- *Fix:* use a read-only variant for GET, and leave the repairs to fleet start (D45).

## Nits

18. **Wrong file ref (D35, §0.6 last X39 row).** The first/middle/last sampler is `proxyPoolSamplePorts` in
    `internal/app/proxy_pool_probe.go:143-155`, not `proxy_probe.go:40-46` (those lines are the constants).
19. **Inaccurate claim (commit 8 "Fork today").** It says `adminAccessMiddleware` accepts the `admin_token` query. For `/api/` it
    accepts only the header or the cookie (admin_auth.go:153-166, 172-189); only `AdminPageMiddleware` reads the query. Stripping
    it is still fine; fix the rationale.
20. **Test address rule (test 1.12).** It uses `RemoteAddr 192.0.2.1:5`, while the hard rule is "example.com and 127.0.0.1 only"
    (there is precedent in 5 existing tests). `RemoteAddr: "example.com:5"` exercises the same branch.
21. **D30 over-redacts.** `config.RedactArgument` turns any value containing `://` that `NormalizeProxy` rejects into `<已隐藏>`
    (config.go:1407-1420), for example `media_base_url` with a path. Test 8.4's "other fields byte-identical" may then fail.
    Redact only the credential-bearing keys (`proxy`, `proxy_pool.url`, `media_base_url` userinfo) plus the key fields.
22. **Bundle contents disagree.** Appendix A accepts `VERSION` in bundles, but D24 never produces it. Align them.
23. **Fork-ref nit (commit 7).** `service_restart_required` comes from `decorateRuntimeConfig` → `sameDataConfig`
    (lifecycle.go:858-864), not from `requiresRebuild` (hot_config.go:195-197).
