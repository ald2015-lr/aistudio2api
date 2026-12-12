# C3 requirements: SSH channel, dispatcher, Ubuntu 22.04 install, status, capacity, settings sync, node view, servers tab

Base: `main` = `85bbd87` (worktree `/home/user/wt-c2`, read-only). This file is the requirements input for the C3 spec; it
does not decide the commit split. Every line number below is at `85bbd87`.

Short forms: **P** = docs/cluster-plan.md, **D** = docs/cluster.md, **H** = docs/handoff.md, **DEV** = docs/development.md,
**PR** = docs/protocol.md, **T** = the task text of this run (user facts and hard rules). Code paths are relative to the repo
root. `RM` says whether a real machine is needed to accept the requirement: **no** (automated tests are enough),
**yes** (only the user's fresh Ubuntu 22.04 server can show it), **both** (automated test plus a real-machine check).

## 0. Source map

| What | Where |
| --- | --- |
| C3 in the overview | P:44 (§0), P:182 (§3 table row), D:608 (§14 row) |
| C3 section | P:708-1004 (§7.1 scope P:710-724, files P:726-757, signatures P:759-865, persistence P:867-877, admin API and whitelist P:879-913, page P:915-929, keys P:931-940, tests P:942-975, acceptance P:977-990, risks P:992-1000, effort P:1002-1004) |
| Gates and off byte-identity | P:196-242 (§4); H:107-147 (§3.2-3.4); `/home/user/claude-work/c2/offlayers.sh` |
| Corrections table | P:103-128. C3-relevant: N5 (P:111), N6 (P:112), N7 (P:113), N14 (P:120), N15 (P:121), N16 (P:122), N17 (P:123), N19 (P:125), N20 (P:126). Done in C1/C2: N1-N4, N8-N12. C4: N13 (P:119) |
| Security chapter | P:1310-1323 (§10) |
| Install command sequence | P:1327-1453 (§11: preflight P:1329-1346, root script P:1348-1426, key session P:1428-1441, cron vs systemd P:1443-1453) |
| Node internal API (C3 row `node-settings`) | P:1457-1489 (App. A; P:1471) |
| Dispatcher verbs | P:1491-1505 (App. B); D:657-672 |
| New log lines | P:1507-1516 (App. C) |
| Design: channel, credentials, install, capacity, sync, node view, files, security, failure modes, tests | D:102-144 (§3), D:148-204 (§4), D:270-278 (§6.2), D:449-476 (§9), D:499-527 (§11), D:531-565 (§12), D:569-588 (§13), D:625-653 (§15) |
| C2 reality | DEV:923-986 (C2 section, limits DEV:970-985, "留到以后" DEV:986); PR:1888-1969 |
| Carry-overs | H:176-181 (§4 item 6), H:182 (§4 item 7), H:229 (§5 item 8) |
| Hard rules | H:274-311 (§7); T |

The task names "§3.1 (install steps)". P has no §3.1: the N-table rows that cite "§3.1 第 N 步" (N6, N7, N15, N17, N19) refer
to the design source `final_design.md` (P:33), which is not in the repo. In the repo the install steps are D §4.1 (D:150-167)
and P §11 (P:1327-1453); this file uses those (see X29).

---

## 1. Requirements

### 1.1 Global (G)

**G1 Scope.** C3 delivers exactly: controller SSH key, two-step host-key confirmation and known_hosts, control connection plus
API pool with keepalive, the `cluster-ctl` dispatcher, Ubuntu 22.04 install (D steps 0-10), node status polling with host
metrics, capacity computation and push, settings sync, the whitelisted node view, the servers tab v1 and the audit log.
- Source: P:44, P:182, P:710-724, D:608.
- Acceptance: every requirement below; nothing from C4 is implemented (forwarding, fast-fail, assignment, migration,
  `accounts/detach|bundle|attach|staged/*|auth-update`, `owner`, `models?pool=`, new `X-Cluster-Retryable` values,
  `cluster_migrating`). The node internal API keeps answering 404 `not_found` for those paths (PR:1930).
- RM: no.

**G2 Nodes hold 0 accounts at the end of C3; C3 never moves an account.**
- Source: P:44, P:182, T ("C3 must not move accounts"; the move back to the old server is C4).
- Acceptance: after the two-process end-to-end test every record in the controller's `accounts.json` has `owner=local`;
  any claim C3 sends (see X1) carries `accounts: []`, `owned_ports: []`, `spare_ports: []`; the controller's
  `local_accounts` (summary) is the same before and after adding a node.
- RM: yes (after acceptance: node `accounts.total == 0`, controller account count unchanged).

**G3 "Auto-assign after install" is recorded, never acted on.**
- Source: P:839, P:922 ("C3 显示为 C4 起生效"), D:156 (default ticked), D:167.
- Acceptance: the flag is stored in the node record and shown with the "C4 起生效" label; no code path reads it in C3.
- RM: no.

**G4 Platforms.** Controller and node features are Linux-only (C2 D10, DEV:940); the binary still builds for Windows and
macOS (`hoststat_other.go`, renice behind Linux build tags).
- Source: P:743, H:113-115.
- Acceptance: `GOOS=windows GOARCH=amd64` and `GOOS=darwin GOARCH=arm64` builds pass; `GOTOOLCHAIN=go1.25.0` vet and build
  pass.
- RM: no.

**G5 Forbidden zones.** No change to `internal/waa`, `internal/chromeauth`, `internal/proxydial*`, `internal/proxyrelay`,
`internal/aistudio/runtime_go.go`, `runtime_native.go`; `internal/camoufoxnative` untouched (C3 needs nothing there:
renice via `/proc` plus `unix.Setpriority`, dependency check via `ldd` in bash, parity via files and packages).
- Source: H:276-278, T, P:747, N15 (P:121).
- Acceptance: the layer-4 path check is empty (see OFF4).
- RM: no.

**G6 Error and text conventions.** New admin and internal endpoints answer `{"error":{"code","message"}}` with snake_case
codes, Chinese messages, no absolute server paths (`cluster.Pathless`), no secrets. C3 adds no public-API text;
`official_errors.go` is untouched; no new-api auto-disable keywords anywhere.
- Source: P:27 (D12), PR:1900-1914, H:280, T.
- Acceptance: each new error path has a test asserting code, message and the absence of absolute paths and secrets.
- RM: no.

**G7 Gates per commit.** Everything in H §3.2-3.4 (gofmt, vet, `-mod=readonly` build, Windows/macOS builds, go1.25.0 minimum,
`go test -race -timeout 20m`, offline `unshare -n` runs for `internal/app`, `internal/aistudio`, `internal/api` and
`internal/cluster`, web `lint`/`test`/`build`, `bash -n tools/*.sh`) plus `bash -n` on the new dispatcher script, plus the
extended `offlayers.sh` (OFF4).
- Source: P:198-209, H:107-147, T.
- RM: no.

### 1.2 Configuration keys (CFG)

**CFG1 Four new controller keys.** `CLUSTER_BROWSERS_PER_CORE` (default 3, range 1-16), `CLUSTER_BROWSER_MEM_GB` (0.9,
0.2-8), `CLUSTER_MEM_RESERVE_GB` (6, 0-64), `CLUSTER_BROWSER_NICE` (5, 0-19). An invalid value is recorded in the invalid
list and the default applies (not fatal); the reason text follows the `CLUSTER_MODE` pattern (file vs. process environment,
internal/config/cluster.go:76-88).
- Source: P:750, P:931-940, D:270-278.
- Acceptance: table-driven load tests for every bound, below/above range, non-numeric, whitespace, env-vs-file reason.
- RM: no.

**CFG2 Unset keys are never written (off byte-identity).** The keys are appended to `configKeys` and
`ClusterConfigKeys`; an unset key is stored as "unset" so that `Config.save` omits it (the omission works only for an empty
value, internal/config/config.go:679-686); defaults come from accessor methods, never from the stored value (X5). Fields
stay simple kinds for `TestSameServiceConfigFields` (internal/config/cluster.go:17-18).
- Source: P:53, N4 (P:110), D:92-98, H:173.
- Acceptance: layer 3 (`TestUpdateRuntimeConfigOffEnvUnchanged`, `TestClusterMode*`, `TestSaveClusterSettings*`) passes
  unchanged; a `.env` without the keys saved twice from the admin page is byte-identical; a `.env` with the keys keeps its
  lines after a page save; `clusterOffConfigKeys` in `cluster_off_golden_test.go:58` lists the four keys (test code only).
- RM: no.

**CFG3 Hot reload.** Changing a key through `PUT /api/cluster/settings` (writes only the cluster lines via
`SaveClusterSettings`, under `envSaveMu`) or by editing `.env` and saving any setting (the `applyClusterConfig` path, N16)
takes effect immediately: capacity is recomputed and pushed to every node (CAP3) and the nice value is pushed (NODE6).
- Source: P:893, P:931-938, N16 (P:122), H:279.
- Acceptance: test for each path; no restart needed.
- RM: no.

**CFG4 Process-environment keys.** A key set in the process environment cannot be changed by `PUT /api/cluster/settings`
(409, same pattern as `cluster_mode_from_environment`, PR:1908).
- Source: C2 behaviour (PR:1908).
- RM: no.

**CFG5 Documentation and admin page.** Rows in the README.md and README_en.md configuration tables, commented lines in
`.env.example` (`# CLUSTER_BROWSERS_PER_CORE=3` …), and edit controls in the servers tab (the "admin page" of the hard rule;
SettingsPanel is not the place, see X18). The `CLUSTER_BROWSER_NICE` row says that a non-root process cannot lower a nice it
has raised, so lowering the value only affects browsers started later.
- Source: P:757, P:938, H:279, T.
- RM: no.

### 1.3 Controller key (KEY)

**KEY1 ed25519 key in OpenSSH format.** `runtime/cluster/secrets/controller_ed25519` (0600) and `.pub`; `secrets/` 0700.
Startup verifies modes when the files exist; a wider mode is fixed and logged (documented WARN line). Recommended: generate
lazily at the first probe or add, so a controller that never adds a node has no `secrets/` directory.
- Source: P:713, P:731, P:871, P:1315, D:139, P:136 (probe: `ssh.MarshalPrivateKey` round-trips).
- Acceptance: mode tests (fresh, too wide, repaired); key round-trips through `ssh.ParsePrivateKey`; tests never contain the
  PEM header literal (X25).
- RM: yes (`ls -l`: key 0600, `secrets/` 0700).

**KEY2 Only the public key and fingerprint are shown; no export.**
- Source: P:1315, D:139.
- Acceptance: no endpoint returns the private key; servers tab shows the `.pub` line and `SHA256:` fingerprint.
- RM: no.

**KEY3 Key comment** `aistudio2api-controller-<controller_id>` (used by `revoke-self`).
- Source: P:1412, D:128, P:1504.
- RM: no.

**KEY4 Key rotation is not in C3** (no dispatcher verb can add a key line, see X16).
- Source: P:1315 vs. P:1491-1505.
- RM: no.

### 1.4 Host key (HK)

**HK1 Probe does key exchange only.** The host-key callback records the key and aborts with a sentinel error; no credential
is sent.
- Source: P:784-785, P:1316, D:116-121, P:134 (probe: 0 auth callbacks).
- Acceptance: in-process SSH server counts password, keyboard-interactive and public-key callbacks: 0 during probe.
- RM: no.

**HK2 Probe record.** `probe_id` `p-<random>`, normalised `host:port`, key type, `SHA256:` fingerprint, `known`, `changed`,
expiry 600 s; kept in memory only.
- Source: P:775-783, P:885.
- RM: no.

**HK3 Confirmation before the password.** `POST /api/cluster/nodes` requires `fingerprint_confirmed` equal to the probed
fingerprint; a non-empty `expected_fingerprint` must also match; mismatch or expired probe → 409.
- Source: P:831-833, P:886, P:948, D:119-120.
- RM: no.

**HK4 The login connection is pinned to the confirmed key.** The host-key callback of the password login accepts only the
confirmed key (no second trust-on-first-use between probe and login).
- Source: derived from P:1316 ("之后严格比对").
- Acceptance: test server changes its host key between probe and login → refused before any auth callback runs.
- RM: no.

**HK5 known_hosts.** `runtime/cluster/known_hosts` (OpenSSH format, `[host]:port` for non-22 ports, 0600), pinned when the
node is registered; every later connection is strict; a changed key is refused (`KeyError` with non-empty `Want`, P:137),
the node shows a host-key-changed error and re-provisioning needs a new confirmation and the password.
- Source: P:786-788, P:872, D:121, D:585.
- RM: no.

### 1.5 SSH channel (SSH)

**SSH1 Connections.** One control connection per node (dispatcher verbs, uploads); an API pool of 2 connections, one more when
a connection carries more than 400 in-flight channels, at most 8; `http.Transport` with `DialContext` →
`client.Dial("tcp","127.0.0.1:<node_port>")`, HTTP/1.1 only, `MaxIdleConnsPerHost` 256. Pool connections are opened one
after another (sshd `MaxStartups`).
- Source: P:715, P:792-811, D:104-109, P:1453.
- Acceptance: pool test (adds a connection above 400 channels, caps at 8, reconnects after a drop).
- RM: both (C3 real machine only shows it works; the 2000-channel load test is C4, P:1199).

**SSH2 Keepalive and suspect.** `keepalive@openssh.com` with want-reply every 10 s; any reply counts as alive (OpenSSH answers
it with REQUEST_FAILURE, which `SendRequest` returns as `ok=false, err=nil`); three consecutive timeouts → suspect, WARN
`集群：节点 <名称> 疑似失联 | 保活连续 3 次失败` (P:1515); close and reconnect only when no byte has moved for 60 s and keepalive
is failing; a large upload never triggers a disconnect.
- Source: P:716, D:111-114, P:974.
- Acceptance: byte-counting `net.Conn` wrapper test; "keepalive fails during upload → suspect, not closed" test.
- RM: both (OpenSSH 8.9 reply behaviour).

**SSH3 Reconnect and restart.** Reconnect with backoff, host key pinned; after a controller restart every registered node is
reconnected (D:494).
- RM: both.

**SSH4 Lifecycle follows the mode.** SSH, polling and provisioning goroutines exist only in controller mode: started at
controller startup or hot enable, stopped on hot disable (X35, X36); never in off or node mode; nothing is created on disk in
off mode.
- Source: D:81-84, DEV:959.
- Acceptance: off-mode test: no goroutines, no files; disable/enable test: connections closed and re-opened.
- RM: no.

**SSH5 Users.** Routine connections log in as `aistudio` with the controller key only; the password is used only by the root
(or sudo) session.
- Source: P:796, D:535, P:1314.
- RM: no.

### 1.6 Dispatcher `cluster-ctl` (CTL)

**CTL1 Install.** The bash script is embedded (`//go:embed`) and installed by the root session to
`/usr/local/lib/aistudio2api/cluster-ctl` (root:root 0755) with `cluster-ctl.conf` (root-owned, 0644: `INSTALL_DIR`,
`NODE_PORT`, `CONTROLLER_ID`, `NODE_USER`); every path comes from that file.
- Source: P:717, P:737, P:1399-1408, P:1491, D:527.
- RM: yes (ownership and modes on the node).

**CTL2 Parsing.** `set -euo pipefail`, no `eval`; verb and arguments come from `SSH_ORIGINAL_COMMAND`, split on whitespace,
each argument matched against the verb's regex; unknown verb, extra argument or regex mismatch → exit 64, one stderr line,
nothing executed. Recommended extra: refuse to run as any user other than `NODE_USER`.
- Source: P:1491, P:1505, P:952.
- Acceptance: table tests run the real script with bash.
- RM: yes (`ssh -i <主控私钥> aistudio@<节点> 'bash -c id'` is refused, P:983).

**CTL3 Verbs** (P:1493-1505, D:661-670):
`status` (JSON: pid, alive, binary sha256, `/health`, `node.json` present, Camoufox processes of this install);
`start`/`stop`/`restart`/`enable`/`disable`/`disk`/`clean-cache` → `./start.sh <verb>` as `aistudio` in `INSTALL_DIR`;
`install-bundle <sha256>` (`^[0-9a-f]{64}$`; stdin ≤ 512 MB to a temp file → sha check → extract into staging, only the
binary, `start.sh`, `tools/*.sh`, `tools/*.py`, `.env.example`, `VERSION`; refuse `..`, absolute paths, links → current
files renamed `.prev` → atomic swap; never touches `.env`, `auth/`, `runtime/`); `rollback`; `write-env`,
`write-node-json`, `write-launch-env` (stdin ≤ 256 KB, umask 077, temp file, chmod 600, mv; `write-node-json` writes
`runtime/cluster/node.json` in a 0700 directory; `write-launch-env` accepts only `LANG`, `LC_ALL`, `TZ` with value regexes);
`read-admin-token` (only `.admin-token`); `check-deps` (`ldd` on `runtime/camoufox/camoufox-bin` and `libxul.so`); `wipe`
(`auth/`, `runtime/`, `.env`, `logs/`; not `.ssh/`, see X17); `revoke-self <c-[0-9a-f]{16}>` (removes only lines ending in
`aistudio2api-controller-<ID>`). `pull-account` is C5 (P:1236-1239); recommended: do not ship it in C3.
- Acceptance: P:951-957 (sha mismatch, `../` and absolute paths in the bundle, `.prev`, umask/tmp/mv, revoke-self line
  selection).
- RM: both.

**CTL4 Controller-side validation mirrors the dispatcher** (`ValidateArgs`: sha256 64 lowercase hex, controller ID
`^c-[0-9a-f]{16}$`, account ID rules without `/` and `..`).
- Source: P:823-825.
- RM: no.

### 1.7 Provisioning (PRV)

**PRV1 State machine and progress file.** `runtime/cluster/nodes/<id>/provision.json`
`{"version":1,"steps":[…],"updated":"…"}`; each step `name`, `state` (pending|running|done|failed|skipped), `started`,
`finished`, `error` (category plus redacted text), `output` (last 200 redacted lines), `need_root`. Every step is idempotent;
retry resumes at the failed step.
- Source: P:718, P:844-853, P:873, D:152.
- RM: no.

**PRV2 Asynchronous.** `POST /api/cluster/nodes` returns 202 `{"node_id","state":"provisioning"}`; progress via
`GET /api/cluster/nodes/{id}` and `cluster` events on the controller's `/api/events`.
- Source: P:854, P:886-888, P:895.
- RM: no.

**PRV3 Steps (D numbering 0-10; D step 11 "assign" is C4, X13).** 0 form; 1 probe; 2 login + preflight; 3 root script +
verify-key (password wiped); 4 bundle; 5 write-env + write-node-json + write-launch-env; 6 enable; 7 start + check-deps;
8 connect (status, read-admin-token, clock, RTT); 9 proxy check; 10 environment parity. Step names must cover
write-launch-env, check-deps and read-admin-token (X14).
- Source: D:154-167, P:845-846, P:1428-1441.
- RM: yes (whole flow on the fresh server).

**PRV4 Login.** Password first, keyboard-interactive (password as the answer) when refused. Non-root user: `sudo -n true`
succeeds → `sudo -n bash -s` with only the script on stdin; otherwise `sudo -k -S -p '' bash -s` with the password line
first (N19).
- Source: P:135, N19 (P:125), D:158, D:200-204, P:834.
- Acceptance: in-process server tests for password, keyboard-interactive, NOPASSWD sudo and password sudo; sentinel never
  leaks (SEC2).
- RM: yes for the root path on 22.04 (`PasswordAuthentication` and `KbdInteractiveAuthentication` as the image ships them).

**PRV5 Preflight (read-only, an embedded script on stdin, never concatenated).** Architecture equal to the controller's
(x86_64); `/etc/os-release` (22.04; other releases warn, see X44); `nproc`, `MemTotal`; free space on the install parent
(at least 10 GB in C3: the planned account count of P:1335 is unknown before C4); `ldd --version` vs. the controller binary's
highest `GLIBC_x.y`; `timedatectl show -p NTPSynchronized`; `locale -a`, `fc-list | sort | sha256sum`, installed `fonts-*`;
node port free (`ss -ltnH 'sport = :2048'`, else another free loopback port, and `permitopen` follows); per-user sshd
config (`sshd -T -C user=aistudio,host=…,addr=…`: `allowtcpforwarding`, `disableforwarding`, `permitopen`,
`authorizedkeysfile`, `pubkeyauthentication`, `allow/deny users/groups`, `strictmodes`) — stop with a clear message, never
edit sshd config (N7); earlyoom availability (N17, see X30); `crontab` present and cron active. The controller measures RTT
(median of 10, warn above 50 ms) and bandwidth (X15).
- Source: P:1329-1346, D:158, N7 (P:113), N17 (P:123).
- Acceptance: parser tests on captured 22.04 outputs (built in tests, no real hosts); stop messages per failing item.
- RM: yes (real `sshd -T -C` output on OpenSSH 8.9, apt state of a fresh image).

**PRV6 glibc.** `debug/elf` finds the highest `GLIBC_x.y` the controller binary needs; compared with the node's; incompatible
→ the decision in X42.
- Source: P:740, P:962, D:169-174.
- Acceptance: tests on dynamic `/bin/ls` (skip if absent) and a `CGO_ENABLED=0` program built in the test.
- RM: both (the user's controller binary, see Q2).

**PRV7 Root script.** Embedded template; variables whitelisted and `printf %q`-escaped; fed to `bash -s` on stdin; `set -euo
pipefail`, `umask 022`, `@@STEP <name>` markers; apt with `DPkg::Lock::Timeout=600`, confdef/confold,
`--no-install-recommends`, the exact package list of P:1370-1373 (includes `python3 fontconfig iproute2 earlyoom sysstat`
and the Camoufox libraries, matching start.sh:302); `systemctl enable --now cron`; locale (controller `LANG`, skipped if
present); `/etc/default/earlyoom` byte-identical to D:188 (N5), enable and restart earlyoom; sysstat `ENABLED="true"` and
enable; user (`useradd --system --user-group --home-dir <安装目录> --no-create-home --shell /bin/bash aistudio`,
`usermod -p '*' aistudio`, N6); install dir 0750 and `.ssh` 0700 owned by aistudio; dispatcher install; authorized key line
replaced by comment (path from `sshd -T` when non-default); the two optional steps only when ticked (`sshd -t` then
`systemctl reload ssh`, never restart; ufw rule only, never enable ufw).
- Source: P:1348-1426, D:159, D:183-192, N5, N6, P:994.
- Acceptance: template unit tests (every variable escaped), `bash -n`, PATH-stub run with `__ROOT` prefix comparing the
  command sequence and file contents (P:958-961).
- RM: yes (earlyoom thresholds 8%/50% in `systemctl status earlyoom`; `sar -r` has data; process names with `ps -eo comm`;
  user shell and password field; X31 if the root-password option is ticked).

**PRV8 Restricted key line, aistudio only.**
`command="/usr/local/lib/aistudio2api/cluster-ctl",restrict,port-forwarding,permitopen="127.0.0.1:<端口>" ssh-ed25519 …
aistudio2api-controller-<主控ID>`; nothing is added to root's keys.
- Source: P:1317, P:1412, D:123-133.
- RM: yes (forward to `127.0.0.1:<端口>` works; to `127.0.0.1:22` "administratively prohibited", P:984).

**PRV9 verify-key, then wipe the password.** A new connection as aistudio with the key runs `cluster-ctl status`; on success
the in-memory password is wiped; from here the controller holds no root credential.
- Source: D:159, P:1314, P:1431.
- RM: both.

**PRV10 Program bundle.** tar.gz of the running binary (`os.Executable()`), `start.sh`, `tools/*.sh`, `tools/*.py`,
`.env.example`, taken from the binary's directory (on the user's servers `/www/wwwroot/Chat2API/build`, T), never from the
working directory; cached as `bundles/<sha256>.tar.gz`, last 3 kept; sent with `install-bundle <sha256>`.
- Source: P:741, P:874, D:160, P:1432.
- RM: both.

**PRV11 Node `.env`.** Produced by the config package's writer with a strict renderer that rejects CR/LF (X4):
`CLUSTER_MODE=node`, `LISTEN_ADDR=127.0.0.1:<端口>`, random `PROXY_API_KEY`, `AUTO_START=true`, `REQUEST_BODY_LOG=false`, the
controller's global settings (proxy credentials included, over SSH stdin only), the computed worker limits; 0600.
- Source: D:161, P:1433-1434, P:1319.
- RM: yes (mode 0600).

**PRV12 `node.json`.** `{"version":1,"node_id":"n-<4-32 hex>","controller_id","node_token":"<64 hex>","created_at"}`,
validated with `cluster.NodeIdentity.Validate` before sending; 0600 in 0700.
- Source: H:177, internal/cluster/identity.go:31-80, P:641-642.
- RM: yes (mode 0600).

**PRV13 Launch environment.** `LANG` and `TZ` (the controller's) into `run/watchdog.conf` via `write-launch-env`.
- Source: D:161, P:1436, start.sh:27-31.
- RM: no.

**PRV14 Enable and start.** `cluster-ctl enable` (aistudio's crontab) then `cluster-ctl start` (inert instance; Camoufox
downloaded from GitHub and SHA-checked by the existing code during the inert assembly); `check-deps` after Camoufox exists. A
download that outlasts `START_WAIT` (start.sh returns 0 after a timeout, start.sh:493-497) or fails (initial assembly fails,
the process exits, internal/app/lifecycle.go:226-229 and app.go:77-83) must surface as a clear step result (X3).
- Source: D:162-163, P:1438-1440, P:1443-1453.
- RM: yes (GitHub reachability from the node, Q4).

**PRV15 Connect.** Control connection and API pool; the first status must be `state=inert`, `inert_reason=unclaimed`, the
right `controller_id`, protocol major 1; read the admin token after the first start (X2) into
`secrets/nodes/<id>.json`; clock skew from `NodeStatus.time` (RTT-corrected): above 2 s warn, above 30 s mark "do not
assign" (no effect in C3).
- Source: D:164, D:587, PR:1965.
- RM: both.

**PRV16 Proxy check.** The node's own `POST /api/proxy/test` through the tunnel on 3 ports from the controller's segment; all
must pass; failure is a failed step with a redacted reason; a provider IP whitelist missing the node's egress is the
expected failure mode.
- Source: D:165, D:586, P:989, internal/api/proxy_probe.go:12-17.
- RM: yes (username/password proxies, the user's provider whitelist; which ports: X39).

**PRV17 Environment parity (system level only, N15).** Font packages and the `fc-list` hash, Camoufox file hashes, Mesa/GL
package versions; a mismatch is a warning with the packages to add; no browser-level check (manual, C5 P:1296).
- Source: D:166, D:564, N15 (P:121).
- RM: yes (fonts and `fc-list` hash equal the controller's, P:988; depends on the controller OS, Q2).

**PRV18 Retry and restart during provisioning.** `POST /api/cluster/nodes/{id}/provision/retry` asks for the password only
when the failed step has `need_root` (steps before verify-key). A controller restart or hot disable during provisioning marks
the running step failed (`need_root` if before verify-key).
- Source: P:853, P:889.
- RM: no.

**PRV19 Form defaults and validation.** User `root`; install dir `/opt/aistudio2api` (`^/[A-Za-z0-9._/-]+$`, no `..`; see
Q5); name; capacity override 0; auto-assign recorded only (G3); disable root password login and ufw off by default;
`plaintext_ack` required when the page is neither HTTPS nor loopback (X8).
- Source: P:830-843, D:156.
- RM: no.

**PRV20 Time budget.** Ready within 15 minutes excluding the Camoufox download.
- Source: P:981.
- RM: yes.

### 1.8 Secrets and injection (SEC)

**SEC1 `SecretBytes`.** The password is decoded from the controller's own copy of the request body (not the streaming
`decodeJSON`, internal/api/errors.go:27-37), JSON string only; `String`, `MarshalJSON`, `LogValue`, `Format` print
`[redacted]`; `withString` is the only exit (to x/crypto/ssh auth callbacks); wiped after verify-key or on failure; the body
buffer is zeroed; no endpoint returns it; errors say "认证失败". Go string copies are best effort (documented).
- Source: P:762-771, P:1314, D:194-198.
- RM: no.

**SEC2 Sentinel test.** A full provisioning run with `sentinel-PW-…`, including a server that echoes it to stderr, one auth
failure and a NOPASSWD sudo run; then every file under the temp root (`provision.json`, `audit.jsonl`, logs, event stream,
error bodies, the `runtime/cluster/` tree) contains 0 occurrences.
- Source: P:949, D:648.
- RM: yes (grep the sentinel password on node and controller: 0 hits, P:982).

**SEC3 Output redaction before storage.** Exact replacement of known secrets (password, node token, API key, admin token,
proxy credentials and their URL-encoded forms), then generic `user:pass@` (`config.RedactProxy`), then auth headers
(`Authorization:`, `X-Admin-Token:`, `X-Cluster-Token:`).
- Source: P:1320, D:545-550.
- RM: no.

**SEC4 No remote command concatenation.** Routine operations only through dispatcher verbs; the root session only runs
embedded templates; credentials never on a command line (always stdin).
- Source: P:1319, D:539-543.
- RM: no.

**SEC5 Injection table.** Install dir with `;`, `$(`, backtick, `..`, newline, space; account ID with `/`; name with quotes;
fingerprint with a newline; `.env` value with a newline → rejected before any SSH; the dispatcher rejects the same inputs when
called directly with bash.
- Source: P:950, D:649.
- RM: no.

**SEC6 Files.** `secrets/` 0700; `secrets/nodes/<id>.json` `{"node_token","api_key","admin_token"}` 0600; `state.json` node
records hold no secret.
- Source: P:870-871, D:508, H:281.
- RM: yes (`ls -l`).

**SEC7 UI.** Keys show the last 4 characters only; the node token is never shown; the one deliberate exception is
reveal-admin (X40).
- Source: H:281, T, P:892.
- RM: no.

**SEC8 Node listens on loopback only.** `LISTEN_ADDR=127.0.0.1:<端口>`; the node refuses to change it (C2 409
`cluster_node_key_managed`, PR:1914); a node listening elsewhere logs WARN (C2) and the servers tab shows an alert (NODE4).
- Source: P:1318, D:552-555, H:177.
- RM: yes (`ss -ltn` on the node).

**SEC9 Documented boundary.** The controller key equals arbitrary code execution as aistudio on every node (install-bundle),
not root; the dispatcher narrows, audits and prevents mistakes, it does not stop a key holder.
- Source: P:1317, D:533-537, P:757.
- RM: no.

**SEC10 Audit.** `runtime/cluster/audit.jsonl` `{"at","from","action","node","result","code"}` for node.add,
node.provision, node.retry, node.delete, node.reveal-admin, settings.sync, node.restart; no secrets; rotated above 5 MB
(one old file). `from` is `RemoteAddr` (127.0.0.1 behind nginx, documented).
- Source: P:724, P:745, P:875, D:513.
- RM: no.

### 1.9 Node-side additions (NODE)

**NODE1 Host metrics in `NodeStatus`.** `host`: `cpus`, `load1`, `cpu_busy` (delta between two `/proc/stat` samples),
`mem_total_mb`, `mem_avail_mb`, `disk_free_mb` (statfs on the install dir), `camoufox_procs` (this install only).
Additive fields (protocol minor bump or not: decide in the spec).
- Source: P:719, P:743, P:1482, H:177.
- RM: yes (values plausible on the real node).

**NODE2 Account and worker counts.** `accounts` (`total`, `ready`, `free`, `pro`, `ultra`), `workers` (`warm`, `busy`,
`limit`), `inflight` — needed by the table and the 0-account delete check (X12).
- Source: H:178, P:887, P:1483-1484.
- RM: no.

**NODE3 `excluded_new` and `auto_moves` with acknowledgement.** The node keeps them until the controller acknowledges receipt
(mechanism to be specified, e.g. a sequence number echoed in the next status POST); status reads stay non-destructive.
- Source: H:177, DEV:974, PR:1967.
- Acceptance: test-only in C3 (nodes have no ports).
- RM: no.

**NODE4 Loopback flag.** Status or summary carries whether the listen address is loopback, for the alert of SEC8.
- Source: H:177, DEV:986.
- RM: no.

**NODE5 Renice loop.** Every 30 s, raise the nice of this install's Camoufox processes to the delivered value; never lower;
Linux only; target set = every descendant of this process whose executable is under `<install>/runtime/camoufox/` (X9).
- Source: P:720, P:747, P:938, D:278.
- Acceptance: test with a spawned process tree under a temp `runtime/camoufox/`.
- RM: yes (`ps -o ni,comm` of content processes once a browser runs; in C3 that needs a manual browser start or waits for C4).

**NODE6 Delivery of the nice value (and capacity).** One channel, chosen in the spec (X10): claim `browser_nice` (C2 validates
only, internal/cluster/proto.go:49-50) and/or `POST /internal/cluster/v1/node-settings` `{"browser_nice":5,"capacity":{…}}`
(P:1471); re-sent whenever the node restarted (lower `boot_ms`) or reconnected.
- Source: P:720, P:1471, H:177.
- RM: no.

**NODE7 Node page banner.** The node's own admin page (opened via `ssh -L`) shows
"本机是集群节点 n1，由主控管理；节点专属设置不可修改", fed by `GET /api/cluster/summary` (node), not by `RuntimeConfig`.
- Source: P:929, internal/api/cluster_admin.go:39-46.
- RM: yes (open via reveal-admin + `ssh -L`).

**NODE8 Internal API auth order unchanged** for any new path: loopback 403, token 401 (constant time), then route; C4 paths
stay 404.
- Source: PR:1918-1930.
- RM: no.

### 1.10 Status and node states (ST)

**ST1 Polling.** Every 5 s `POST /internal/cluster/v1/status` with `controller_id` and `cluster_proto`; staleness and
hysteresis in one place (`status.go`); a protocol-major mismatch marks the node incompatible.
- Source: P:719, P:742, D:495.
- RM: both.

**ST2 State machine.** provisioning, ready (0 accounts), waiting-claim, running, suspect, lost; transitions and the "lost"
threshold must be written down (the plan gives none; suspect = 3 keepalive timeouts).
- Source: P:719, P:918, D:113.
- RM: both (stop the node process: suspect then lost; restart it: back to ready).

**ST3 Version comparison.** Mark a node red when it does not run what the controller shipped (X23).
- Source: P:887, P:919.
- RM: no.

**ST4 Claim handling, if C3 claims at all (X1).** A claim with an empty assignment; client timeout covers assembly, a Camoufox
download and the AUTO_START start (DEV:975); 409 `node_busy` is retried; a status whose `assign_version`/`assign_digest`
differ from `Tables.Digest(nodeID)` triggers a re-claim.
- Source: H:178, DEV:965-966, DEV:975, PR:1940-1953.
- RM: both.

**ST5 `cluster` events.** The controller's own event stream gets `cluster` events (node state, provisioning progress) in
controller mode only.
- Source: P:895.
- RM: no.

**ST6 Controller row.** The "本机" row uses the same host metrics read on the controller.
- Source: P:887, P:918.
- RM: yes.

### 1.11 Capacity (CAP)

**CAP1 Formula.** `C = min(cpus × perCore, ⌊(memGB × 0.85 − reserve) / perBrowser⌋)`, never below 0.
- Source: P:857-861, D:272-276.
- Acceptance: 32 cores/125 GB → 96; 16/64 → 48; 8/32 → 23 (P:963).
- RM: no.

**CAP2 Scaling.** The controller's pool limits (`WARM_WORKER_LIMIT`/`MAX_ACTIVE_WORKERS`, `ULTRA_*`, `PRO_*`, `EXTRA_*`) are
scaled so the peak sum is `C − 4`; `MAX ≥ WARM ≥ 0`; each at least 1 unless the controller's is 0; the result passes
`config.Validate`; a rule for `C ≤ 4` (small hosts) is specified (the plan has none).
- Source: P:862-864, D:277.
- RM: no.

**CAP3 Push.** Capacity keys (and `warm_startup_concurrency`) go to the node through its `PUT /api/config` at install (in
`.env`), after any change of the four keys, after a controller save and after an override change; per-node override honoured
(shape: X22).
- Source: P:720, P:893, P:935-937, D:277, D:456.
- RM: both.

### 1.12 Settings sync (SYNC)

**SYNC1 JSON-level merge (N20).** Take the controller's `GET /api/config` object; drop node-specific fields (`auth_states`,
`listen_addr`, `proxy_api_key`), read-only fields (`active_listen_addr`, `active_proxy_api_key`,
`management_restart_required`, `service_restart_required`, `tier_rule_hints`, `invalid_config`) and the capacity fields;
per node: GET → overlay → PUT. Unknown fields are sent as they are (`decodeJSON` does not reject unknown fields,
internal/api/errors.go:27-37).
- Source: N20 (P:126), D:451-460, P:721, internal/api/admin.go:802-916.
- Acceptance: P:964-967.
- RM: no.

**SYNC2 Triggers.** After every successful controller save (asynchronously, after `clusterSwitchMu`/`envSaveMu` are released)
and on `POST /api/cluster/settings/sync` → `{"nodes":[{"id","ok","restart_required","error"}]}`.
- Source: P:721, P:894.
- RM: no.

**SYNC3 Restart-required items** come from the node's PUT answer (`service_restart_required`, `management_restart_required`);
the page offers per-node restart.
- Source: P:721, D:459.
- RM: both.

**SYNC4 Logging.** Sync logs carry key names only; proxy credentials travel only through the tunnel.
- Source: D:460.
- RM: no.

**SYNC5 Decide whether `OVERLOAD_RETRY`, `OVERLOAD_PAUSE` (and `QUOTA_PROBE_LIMIT`) are synced** (Q7).
- Source: H:178, H:182.
- RM: no.

**SYNC6 Unreachable node.** The result carries the error; the node is re-synced when it reconnects or restarts.
- Source: derived.
- RM: both.

### 1.13 Node view (VIEW)

**VIEW1 Selection.** Header `X-Cluster-Node: <id>` (missing or `local` = local); the event stream and plain links (CSV export)
use `?cluster_node=<id>` (X7).
- Source: P:722, P:756, P:895, P:897.
- RM: no.

**VIEW2 Whitelist.** The matrix of P:901-911, completed for the routes added since it was written (X6); every row tested
(forward, rewrite or refuse); anything else 404.
- Source: P:897-911, N14 (P:120).
- RM: no.

**VIEW3 Header hygiene.** Remove `Cookie`, `Origin`, `Referer`, `Authorization`, `X-Admin-Token` (recommended also
`Sec-Fetch-*`, `X-Forwarded-*`, `X-Cluster-*`); add the node's admin token; pass back only `Content-Type`, `Cache-Control`,
`Content-Disposition`, `Retry-After`.
- Source: P:913, D:465.
- RM: no.

**VIEW4 `GET /api/config` redaction on the controller.** `proxy_api_key` and `active_proxy_api_key` (last 4), `proxy`,
credentials in `proxy_pool.url`, any string that parses as a URL with userinfo → `config.RedactProxy`.
- Source: P:902, P:1321, P:970.
- RM: no.

**VIEW5 `PUT /api/config` accepts capacity changes only** (X20): stored as this node's override, then pushed; redacted values
are never sent back to the node.
- Source: P:908, D:473.
- RM: no.

**VIEW6 C4 operations** (`POST /api/accounts`, `GET/POST /api/accounts/import/chrome`, `DELETE /api/accounts/{id}`,
`POST /api/accounts/bulk-delete`) → 409 `cluster_feature_pending` at the controller, not forwarded (X21).
- Source: P:909.
- RM: no.

**VIEW7 Never proxied:** `/api/vault*`, `/api/cluster/*`.
- Source: P:910, P:973.
- RM: no.

**VIEW8 SSE.** Pass-through; the browser closing cancels the upstream; reconnect behaviour defined.
- Source: P:972.
- RM: both.

**VIEW9 Errors.** Unknown node → 404 (code to name); node not connected or suspect → admin error (503 with a code); studio-key
reveal/export keep `no-store`.
- Source: P:905, derived.
- RM: no.

### 1.14 Admin endpoints (API)

All under `/api/cluster/`, controller mode only, same auth chain as other `/api/` routes; in node mode only the C2 summary;
in off mode every path behaves like an unregistered route (internal/api/cluster_admin.go:54-74).

| ID | Endpoint | Source | Acceptance (besides P:885-895) |
| --- | --- | --- | --- |
| API1 | `POST /api/cluster/nodes/probe` | P:885 | no credential sent (HK1) |
| API2 | `POST /api/cluster/nodes` | P:886 | 400 plaintext without ack (X8); 409 fingerprint mismatch / expired probe; password never echoed |
| API3 | `GET /api/cluster/nodes` | P:887 | controller row + nodes + alerts; no secrets |
| API4 | `GET /api/cluster/nodes/{id}` | P:888 | includes `provision.steps` |
| API5 | `POST …/{id}/provision/retry` | P:889 | password only when `need_root` |
| API6 | `POST …/{id}/restart` | P:890, H:177 | process restart via `cluster-ctl restart`; re-claim only if C3 claims (X1) |
| API7 | `DELETE …/{id}?wipe=1` (`force=1`) | P:891, P:998 | 0-account check (X33); order stop → disable → wipe → revoke-self → local secrets, known_hosts line, record, audit; `force=1` deletes local records only and warns that credentials remain on the node |
| API8 | `POST …/{id}/reveal-admin` | P:892 | `no-store`, audit; returns `local_url` and `ssh_hint` with the real `node_port` (X40) |
| API9 | `GET/PUT /api/cluster/settings` | P:893 | new fields; partial updates (X27); recompute and push on save |
| API10 | `POST /api/cluster/settings/sync` | P:894 | per-node result |
| API11 | `GET /api/events` `cluster` events | P:895 | controller only |

**API12 Concurrency.** One provisioning per node; delete and retry refused while provisioning runs (409); hot disable while
provisioning: X35.
- Source: derived.
- RM: no.

RM for API1-API11: yes for API2, API7, API8 (the acceptance run uses them); no for the rest.

### 1.15 Persistence (PER)

**PER1 Node records in `state.json`.** Value type of `nodes` (today `map[string]json.RawMessage`,
internal/cluster/identity.go:133) becomes a typed record: `name`, `host`, `ssh_port`, `user`, `install_dir`, `node_port`,
`fingerprint`, `state`, `added_at`, `capacity_override`, `auto_assign`, `arch`, `glibc`; no secrets; written under
`controller.mu` from the in-memory copy (the same copy `markDisabled` rewrites, internal/app/cluster_controller.go:592-603);
survives hot disable and re-enable; `summary.nodes` keeps counting it.
- Source: P:869-870, H:177, D:60.
- RM: no.

**PER2 Controller files.** `secrets/…`, `known_hosts`, `nodes/<id>/provision.json`, `bundles/` (keep 3), `audit.jsonl`
(5 MB rotation); directory 0700, files 0600, atomic writes.
- Source: P:867-875, D:501-513.
- RM: yes (modes).

**PER3 Node files.** `runtime/cluster/node.json`, `.env` 0600, `run/watchdog.conf`, install dir 0750 owned by aistudio,
`.admin-token` 0600.
- Source: P:877, D:515-527.
- RM: yes.

### 1.16 Web (WEB)

**WEB1 Servers tab** visible only in controller mode (from `GET /api/cluster/summary`; 404 → hidden).
- Source: P:755, P:917.
- RM: no.

**WEB2 Table.** First row "本机"; states as ST2; columns version (red on mismatch), CPU%, load per core, memory, disk,
browsers/capacity, accounts (Free/Pro/Ultra), ports, RTT, last error.
- Source: P:918-919.
- RM: yes (real values).

**WEB3 Add-server wizard.** (1) IP + SSH port → "获取指纹" shows `ED25519 SHA256:…`, optional expected fingerprint compared;
(2) after confirmation, user (default root), password, install dir, name, capacity override, auto-assign ("C4 起生效"), disable
root password login (off), firewall controller-only (off); (3) red plaintext warning and mandatory ack when not HTTPS and not
loopback; (4) step-by-step progress with retry (password again when needed).
- Source: P:920-924, D:156.
- RM: yes.

**WEB4 Node selector.** "查看：本机 / n1 …" in the top bar; switching resets per-view caches and reopens the event stream;
`requestJSON`/`requestCommand` add the header, events and CSV links add the query (X7); vault (profiles and family) tab hidden
in node view; logs, accounts, cooldowns and requests, usage, models and settings show the node (settings read-only except
capacity, X18); the playground keeps using the controller's own config and API key (App.vue:2059 reads
`config?.proxy_api_key`, which would be the redacted node key) and its label tells the truth for C3 (X19).
- Source: P:756, P:925-928.
- RM: yes.

**WEB5 Alerts.** Controller warnings (summary `warnings`), node listening off-loopback (NODE4), host-key changed, clock skew,
version mismatch, protocol mismatch; "controller hand-switched to off" (X28).
- Source: H:177, DEV:986.
- RM: no.

**WEB6 i18n.** New strings in `web/src/i18n-cluster.ts` (zh-CN and en; `TranslationKey` typing forces both,
web/src/i18n.ts:2147-2149); two spread lines in `i18n.ts`.
- Source: P:752.
- RM: no.

**WEB7 Off and node pages.** In off mode the page looks and behaves as before (no tab, no selector, no banner, no console
error from the 404 summary probe); the node's own page shows NODE7's banner.
- Source: T, P:929.
- Acceptance: vitest for header injection, query for SSE/CSV, off detection.
- RM: no.

**WEB8 Settings form** for the four keys and controller → off (`PUT /api/cluster/settings {"mode":"off"}`); shows the
controller public key and fingerprint.
- Source: P:893, KEY2.
- RM: no.

### 1.17 Off byte-identity and gate extension (OFF)

**OFF1 Off mode is byte-identical** to `85bbd87`: no new files or directories, no goroutines, no log lines, same `.env`
bytes, every new route behaves as unregistered, the internal `node-settings` route is not registered, `X-Cluster-Node` and
`?cluster_node=` are ignored.
- Source: P:48-52, P:211-242, D:7-9, T.
- RM: no.

**OFF2 The six goldens pass unchanged** and `git diff --exit-code 85bbd87 -- internal/app/testdata` is empty
(`offlayers.sh` layers 1-3).
- Source: P:213-217, H:136-141, offlayers.sh:11-17.
- RM: no.

**OFF3 Equivalence tests for C3 surfaces** that the golden does not cover (`/api/cluster/nodes/probe`, `GET /api/cluster/nodes`,
`/api/cluster/nodes/{id}/…`, `/api/cluster/settings/sync`, `/internal/cluster/v1/node-settings`, `X-Cluster-Node` on GET and
PUT `/api/config` and on a POST, `/api/usage/records.csv?cluster_node=`): in off mode each response equals that of a known
unregistered path or of the same request without the selector, without regenerating testdata (X26).
- Source: D:631, internal/app/cluster_off_golden_test.go:526-547.
- RM: no.

**OFF4 Extend `offlayers.sh` for C3.** `web/` is now an intended change (drop it from the forbidden list); keep forbidding
`internal/aistudio/`, `internal/api/admin.go`, `internal/app/{runtime,primary_models,quota_probe}.go`, testdata and the
forbidden packages; run the privacy grep over web and the dispatcher script too; tests never contain the PEM header literal or
a 64-hex literal (X25); `bash -n` on `internal/cluster/ctlscript/*.sh`.
- Source: T ("extend them"), offlayers.sh:19-27.
- RM: no.

**OFF5 C2 controller and node behaviour unchanged** where C3 does not extend it (all C2 tests pass, including the three
cross-process groups).
- Source: DEV:969.
- RM: no.

### 1.18 Documentation (DOC)

**DOC1 READMEs "多服务器（预览）".** Adding servers, prerequisites (Ubuntu 22.04, root password used once, provider whitelist
for the node's egress IP, GitHub reachability for Camoufox), the restricted key and its boundary, residual risks (browser-level
fingerprint check is manual; the controller key equals code execution as aistudio), the four keys, deletion leftovers (X17),
backups of `runtime/` (Q10).
- Source: P:757, D:562-565.
- RM: no.

**DOC2 `.env.example`** commented lines for the four keys.
- Source: P:757, H:279.

**DOC3 `docs/logging.md` "多服务器"** gets every new line (P:1515 and the C3 ones) and `TestClusterLogLinesDocumented` gains the
assertion that the section's template count equals the checked templates.
- Source: P:1507-1516, H:179.

**DOC4 `docs/protocol.md`**: the new admin endpoints, errors, the node-view rules, `node-settings`, `NodeStatus` additions,
dispatcher verbs.
- Source: PR:1888-1969.

**DOC5 `docs/development.md`** C3 section (code locations, lock order, limits); `docs/cluster.md` status line and deviations;
`docs/cluster-plan.md` progress note; `docs/handoff.md`.
- Source: DEV:923-986 pattern, P:19-30 pattern.

DOC2-DOC5: RM no.

### 1.19 Carry-overs from H §4 items 6-7

| Carry-over (source) | Covered by |
| --- | --- |
| 409 `cluster_unclaimed` before a claim (H:177) | ST2, VIEW2 (`/api/control/start` row), API6 |
| Restarting an inert node is a process restart (H:177) | API6 |
| `node.json` format and validation (H:177) | PRV12 |
| `state.json` `nodes` value type is C3's to define (H:177) | PER1 |
| Claim accepts `browser_nice` (validate only) and `settings_digest` (ignored) (H:177) | NODE6, X1, X10 |
| `NodeStatus` host metrics; acknowledged `excluded_new`, `auto_moves` (H:177, DEV:974) | NODE1, NODE3 |
| Page hints for "controller hand-switched off" (L25) and "node not on loopback" (L10) (H:177) | WEB5, NODE4, X28 |
| `accounts`, `workers` in `NodeStatus` (H:178) | NODE2 |
| Digest convention, re-claim on mismatch (H:178) | ST4 |
| `node_busy` retry; synchronous claim timeouts (H:178, DEV:975) | ST4 |
| `X-Cluster-Retryable` stays `unclaimed`/`inert` (H:178) | G1 (no change) |
| Sync `OVERLOAD_RETRY`/`OVERLOAD_PAUSE` or not (H:178, H:182) | SYNC5, Q7 |
| `TestClusterLogLinesDocumented` count assertion (H:179) | DOC3 |
| C4 list (H:180), C5 list (H:181), probe-gate reading (H:182) | not C3 (G1) |

### 1.20 Real-machine acceptance (RM list for the user's fresh Ubuntu 22.04)

| # | Check | Source |
| --- | --- | --- |
| RM1 | Page-driven install finishes; ready within 15 min excluding the Camoufox download | P:981 |
| RM2 | Sentinel password: 0 hits on node and controller (full-disk grep of the install dirs, logs, `/tmp`) | P:982 |
| RM3 | `ssh -i <key> aistudio@<node> 'bash -c id'` refused by the dispatcher | P:983 |
| RM4 | Forward to `127.0.0.1:<node_port>` works; to `127.0.0.1:22` "administratively prohibited" | P:984 |
| RM5 | Modes: key 0600, `secrets/` 0700, node `.env`, `node.json`, `.admin-token` 0600, install dir 0750 aistudio | P:985, D:525-527 |
| RM6 | earlyoom thresholds 8%/50% in its start log; process names `Web Content`, `Isolated Web Co`, `camoufox-bin` (needs a running browser) | P:986 |
| RM7 | `sar -r` has data after ~10 min | P:987 |
| RM8 | Font packages and `fc-list` hash equal the controller's (or the parity step reports exactly what differs) | P:988 |
| RM9 | Proxy check passes on 3 ports with username/password proxies | P:989 |
| RM10 | Delete: controller key line gone from `authorized_keys`; `auth/`, `runtime/`, `.env` gone | P:990 |
| RM11 | Node listens on 127.0.0.1 only; `crontab -l -u aistudio` has the three lines; cron active | D:552-555, D:181 |
| RM12 | Restart the node process from the page: node returns to ready, status resumes | API6, ST2 |
| RM13 | Restart the controller: it reconnects without asking for anything | SSH3, D:494 |
| RM14 | Reveal-admin + `ssh -L` opens the node page with the banner | API8, NODE7 |
| RM15 | Settings sync: change one global setting on the controller; the node shows it; a restart-required item is flagged | SYNC1-3 |
| RM16 | `sshd -T -C …` preflight parses on OpenSSH 8.9; `apt-cache policy earlyoom` behaves as X30 expects | PRV5 |
| RM17 | Optional: with "disable root password login" ticked, `sshd -T` afterwards shows `permitrootlogin prohibit-password` (X31) | P:1418-1420 |

---

## 2. Contradictions and gaps (plan vs. design vs. C2 reality at 85bbd87)

**X1 Does C3 claim nodes?** P:719 and P:918 list "等待认领" and "运行", P:720 sends renice "随认领下发", H:178 asks for claim
timeouts and `node_busy` retries — all assume C3 claims. But the node `.env` has `AUTO_START=true` (D:161), and a claimed node
with 0 accounts starts the real instance, `StartService` fails with `account_required` (internal/app/admin.go:1220-1227), and
the supervisor retries forever with a 5-minute cap, writing `生成服务未在运行，自动重新启动`, `生成服务启动失败 … 没有可用账户` and
`自动重新启动失败` each time (internal/app/supervisor.go:76-96, autostart.go:19-28), rebuilding the instance on each attempt.
Options: (a) C3 never claims — the node stays `inert/unclaimed`, shown as "就绪（0 个账户）", nice and capacity go through
`node-settings`/`PUT /api/config`, the first claim happens in C4; (b) C3 claims with an empty assignment and accepts the log
noise; (c) change the node so a claimed 0-account instance does not set "intent running" (C2 code change). Recommended: (a).
→ Q6.

**X2 Admin-token order.** P:1437 runs `read-admin-token` before `enable` and `start` (P:1438-1439), but `.admin-token` is
created by the process at start-up (internal/app/app.go:229-230, internal/app/admin_token.go:23). D:164 has it at step 8
(after start), which is correct.

**X3 Camoufox download during `start`.** D:163 and P:1439 are right that the first run downloads Camoufox: the inert assembly
calls `prepareWAABackend` → `FindExecutable` → `installCamoufox` (internal/app/runtime.go:68, waa_backend.go:21-24,
internal/camoufoxnative/executable.go:42). Gaps: a failed download fails the initial assembly and the process exits
(lifecycle.go:226-229, app.go:77-83), so the watchdog crash-loops; a slow download outlasts `START_WAIT=300` and start.sh
still returns 0 (start.sh:493-497). The start/connect steps need their own deadline and must read the redacted log tail.

**X4 Newlines in `.env` values.** P:1319, P:950 and D:161 say the config writer rejects a newline; `formatEnvValue` silently
strips CR/LF (internal/config/config.go:1716-1722). C3 needs a strict render path for the node `.env`.

**X5 New keys and off identity.** P:931-938 gives defaults 3/0.9/6/5, but `Config.save` omits a cluster key only when its value
is empty (config.go:679-686). Storing defaults in `ClusterSettings` would write four new lines into every off user's `.env`
on the next page save and break layer 3. The keys must store "unset".

**X6 Whitelist matrix is stale.** P:901-911 was written at `b19c2bc`. At `85bbd87` the admin API also has
`GET /api/accounts/auth-records`, `POST /api/accounts/auth-records/clear` (internal/api/admin.go:1154-1155) and
`GET /api/quota/overview` (internal/api/quota_overview.go:52), used by the accounts page and the usage card
(web/src/api.ts:381-386, :570). Under "其他 → 404" those pages break in node view. Proposed: read-only rows for the two GETs,
account-operation row for the clear.

**X7 Header-only selection cannot cover links.** P:722/P:756 put the node in a header (SSE excepted), but the usage CSV export
is a plain link (web/src/api.ts:575-576, web/src/components/usage/RecordsTable.vue:176) that cannot carry headers. It needs
`?cluster_node=` like SSE; the off golden already checks `?cluster_node=` only on `/api/events`.

**X8 "Not HTTPS and not loopback" is not observable from `RemoteAddr`.** P:842, P:886, P:923. Behind the BT panel's nginx
every request reaches Go from 127.0.0.1 with `r.TLS == nil`, whatever the browser used; `X-Forwarded-Proto` is trusted only
for media links (internal/api/media_output.go:66-82) and is spoofable when the port is reachable. Proposed rule: use the
browser's `Origin` (scheme and host; it is already checked against `Host` by `sameOriginMiddleware`,
internal/api/middleware.go:1028-1047): `https:` or a loopback host → no ack needed; otherwise ack required. → Q3.

**X9 Renice targets.** P:747 limits renice to processes "父进程是自己的进程"; D:278 says "Camoufox 子进程". Content processes
(`Web Content`, `Isolated Web Co`, P:986) are children of `camoufox-bin`, not of aistudio2api, and nice is inherited only at
fork, so renicing direct children after start misses the processes that use the CPU. Target the whole descendant tree under
`runtime/camoufox/`.

**X10 Three channels for nice and capacity.** Claim `browser_nice` (P:720, P:1464), `POST /internal/cluster/v1/node-settings`
`{"browser_nice","capacity"}` (P:1471, marked C3), and the node's `PUT /api/config` for capacity (P:720, D:277). Pick one per
value; with X1 (a) the claim is not available in C3.

**X11 Nice range.** The claim accepts −20…19 (internal/cluster/proto.go:19-20, :83-85); the key allows 0-19 (P:938); a non-root
node cannot apply a negative value. Keep the key range; the node ignores values below its current nice.

**X12 Who adds account and worker counts.** internal/cluster/proto.go:224 says "accounts/workers/models（C4）"; H:178 puts
`accounts` and `workers` in C3 (needed by the table and by the 0-account delete check). Follow H; update the comment.

**X13 Step numbering.** P:718 says "第 0～11 步（第 12 步“分配”留到 C4）"; D:154-167 numbers 0-11 with step 11 = assign. C3
covers D steps 0-10; P:975 ("第 5～10 步") already uses D's numbering.

**X14 Step names miss three operations.** `ProvisionStep.Name` (P:845-846) lists 13 names but not `write-launch-env`,
`check-deps` or `read-admin-token`, which D §4.1 and P §11.3 require.

**X15 Bandwidth measurement has no channel.** P:1346 uploads 20 MB "经通道", but the dispatcher accepts only its fixed verbs
(P:1505). Measure the `install-bundle` upload instead, or drop the bandwidth figure.

**X16 Key rotation has no verb.** P:1315 promises rotation (add the new key to every node, then remove the old line); App. B
has `revoke-self` but no way to add a line. Not C3.

**X17 Delete leaves files and accounts behind.** `wipe` covers `auth/`, `runtime/`, `.env`, `logs/` (P:1503); `.admin-token`
and `run/` stay, and the aistudio user, the dispatcher, `/etc/default/earlyoom` and sysstat need root to remove. P:990 checks
only `auth/`, `runtime/`, `.env`. Add `.admin-token` and `run/` to `wipe`; document the root-owned leftovers. → Q12.

**X18 Read-only settings in node view vs. "SettingsPanel.vue 不改".** P:926 wants the settings page read-only except capacity;
P:54 and P:160 forbid touching `SettingsPanel.vue` to avoid conflicts with P1/P2. P2 and P3 are merged (H:10-11), so the
reason is gone; either allow a minimal `readonly` prop in SettingsPanel or render a separate capacity form in node view.

**X19 Playground in node view.** P:928's label "经主控分发，测的是整个集群" is false in C3: nothing is forwarded until C4
(P:1012-1013); the playground posts to the controller's own `/v1` (web/src/api.ts:1213). It also reads the API key from the
current config (web/src/App.vue:2059), which in node view would be the node's redacted key. The playground must keep the
controller's config, and the C3 label must say it tests the controller.

**X20 "PUT /api/config only accepts capacity keys" vs. how the page saves.** P:908 says a body with global keys gets 409, but
the settings page always sends the whole `ServiceConfig` (web/src/api.ts:497-501). The rule has to be "changed global keys
→ 409" (diff against the node's current config), or the node view must send a capacity-only body; redacted values must never
reach the node.

**X21 Two refusal codes for the same C4 operations.** P:909 answers 409 `cluster_feature_pending` at the controller; the node
itself already answers 409 `cluster_node_managed` (internal/app/cluster_node.go:65-67, lifecycle.go:614-667; PR:1913).
Answer at the controller without forwarding.

**X22 Capacity override shape.** `ProvisionRequest.CapacityOverride int` (P:838) and `state.json` `capacity_override` (P:870)
are one number C; the node-view `PUT /api/config` stores per-key WARM/MAX overrides (P:908); C5 adds
`PUT /api/cluster/nodes/{id}/capacity {"override":40}` and the override UI (P:1243, P:1275). C3 needs one shape now that C5
extends.

**X23 Version "mismatch" by sha256.** P:887/P:919 mark a node red when its version differs from the controller's; the
version is the executable's sha256 plus VCS revision (internal/app/cluster_claim.go:483-500). A static rebuild for an old glibc
(D:172) has the same revision and a different sha → false red. Compare against the bundle sha the controller shipped to that
node, or revision + modified.

**X24 `internal/cluster` dependency policy.** DEV:915 says the package uses only the standard library and x/sys; P:731-745 puts
x/crypto/ssh (and a `config`-dependent `capacity.go`) into it. No import cycle today (`internal/config` does not import
`internal/cluster`), but either update DEV:915 or put SSH code in a subpackage.

**X25 Gate script vs. C3 content.** `offlayers.sh` forbids any change under `web/` and greps added lines for
`BEGIN [A-Z ]*PRIVATE KEY` and `[0-9a-f]{64}` (offlayers.sh:19-25). C3 must change `web/`; key tests must check the PEM block
type (`OPENSSH PRIVATE KEY`) without the `BEGIN` literal, and bundle hashes must be computed at run time.

**X26 "The golden covers every new surface" vs. "testdata never changes".** D:631 says `cluster_off_golden` covers all cluster
surfaces; testdata must stay byte-identical to the base (offlayers.sh:13-16, H:173). C3 surfaces beyond those already recorded
(internal/app/cluster_off_golden_test.go:526-547) need equivalence tests (OFF3), not a regenerated golden.

**X27 `PUT /api/cluster/settings` body.** C2 requires `mode` (empty or unknown → 400 `invalid_config`, PR:1905;
internal/config/cluster.go:52-59); C3 adds four fields (P:893). Partial updates (absent field = unchanged) are needed so the
page can save one key; the C2 answers for existing requests stay as they are.

**X28 "Controller hand-switched to off" page hint.** H:177 and DEV:986 assign it to the servers tab, but the tab exists only in
controller mode (P:917) and off mode must be byte-identical (`/api/cluster/*` is 404 there,
internal/api/cluster_admin.go:60-62; the only allowed off-mode trace is the L25 log line). Either keep it log-only or accept a
non-identical off mode for machines that have a `state.json`. → Q11.

**X29 "§3.1" references.** See §0: the in-repo install steps are D §4.1 and P §11.

**X30 earlyoom preflight.** `apt-cache policy earlyoom | grep -q Candidate` (P:1342) also matches `Candidate: (none)`, and on
a fresh image before `apt-get update` the package may be unknown. Check the configured components (universe) instead, and
confirm after `apt-get update` in the root script.

**X31 Root-password drop-in order.** P:1419 writes `/etc/ssh/sshd_config.d/60-aistudio2api.conf`; sshd keeps the first value
it reads, and 22.04 cloud images can ship an earlier `50-cloud-init.conf`. Verify with `sshd -T` after the reload and report
when the setting did not take (or use a lower-sorting file name).

**X32 Auto-assign default.** D:156 ticks it by default; P:922 shows it as "C4 起生效" without a default. Decide the C3 default
(recommended: unticked and disabled in C3).

**X33 What "0 accounts" means for delete.** P:891 allows delete only for 0-account nodes. Sources: `accounts.json` records owned
by the node, `NodeStatus.accounts.total`, and staged directories the node reports (`staged`, internal/app/cluster_claim.go:432).
Proposed: refuse when any of the three is non-empty, unless `force=1` on an unreachable node.

**X34 No new fields in `RuntimeConfig`/`AdminStatus`.** P:157 forbids changing these DTOs; the banner, the loopback alert and
the node name therefore come from `/api/cluster/summary` (internal/api/cluster_admin.go:39-46), which is the right place.

**X35 Hot disable while nodes exist or provisioning runs.** A new `clusterControllerRuntime` is built on every hot enable
(internal/app/cluster_controller.go:110-157) and `markDisabled` rewrites `state.json` from its copy (:592-603). C3's node
registry, SSH pool and provisioning must live with that runtime: close everything on disable, resume on enable. Disable while
a provisioning runs is unspecified: refuse (409) or cancel and mark the step failed.

**X36 Off with registered nodes is allowed.** `nodesHoldAccounts` checks only the tables (cluster_controller.go:581-589; D:84),
so a controller with 0-account nodes can switch to off; the nodes keep running inert. Document it; the page should warn that
nodes stay installed.

**X37 Test addresses.** P:870, P:875, P:885, P:1358 use 203.0.113.10 and 198.51.100.7 in examples; tests use 127.0.0.1 and
example.com only (T, H:282). Hostname inputs in validation tests (e.g. `node1.example.com`) must never be dialled.

**X38 `write-launch-env` replaces `run/watchdog.conf`.** That file also holds `WATCHDOG_*` and other launch keys
(start.sh:27-31, :63, :73). Fine at install; any later rewrite must merge.

**X39 Which three ports for the proxy check.** D:165 says "将要分给它的" ports; C3 assigns none. Proposed: three ports from the
controller's segment chosen at random, or the ports the user names in the wizard.

**X40 Reveal-admin vs. "keys last 4 only".** P:892 returns the node's full admin token in `local_url`; H:281 and T say keys show
the last 4 only. There is precedent for an explicit, audited reveal (`POST /api/studio-keys/{id}/reveal`,
internal/api/admin.go:1127; vault reveal, internal/api/vault.go:40). → Q8.

**X41 Install directory.** Default `/opt/aistudio2api` (P:837, D:156) vs. the user's BT layout `/www/wwwroot/Chat2API/build`
(T). → Q5.

**X42 glibc fallback build.** D:172 has the controller run `CGO_ENABLED=0 go build -trimpath` itself. The user's controller is a
git checkout built by `./start.sh build` without `CGO_ENABLED=0` (start.sh:422); building from inside the server process needs
the Go toolchain (and maybe a toolchain download, H:291) and minutes of CPU on the production controller. → Q9.

**X43 `cluster-ctl status` and `/health`.** Fine as specified; noted only because `/health` is unreachable while the inert
assembly downloads Camoufox (management listener starts after assembly), so `status` must report "starting", not "dead".

**X44 Other Ubuntu releases.** P:1333 warns only; the package list (`libasound2`, P:1372) fails on 24.04 (`libasound2t64`,
start.sh:303). Refuse other releases in C3, or warn and expect apt to fail.

---

## 3. Questions for the user (中文)

1. **C3 真机验收时哪台当主控？** 新的 Ubuntu 22.04 服务器当节点，还需要一台主控。可选：(a) 老服务器（生产机）更新到 C3 并开启主控模式——不迁账户，单机服务照常，但会在它上面生成一把 SSH 私钥，并且要提前更新生产机（你 12-08 定的是这一轮做完再统一更新）；(b) 临时用另一台机器当主控做验收，C4 前再换成老服务器。推荐 (b)，验收只为验证装机流程。
2. **老服务器的系统与程序是怎么编的？** 请在老服务器上跑这几条，把输出发回（不含密码）：`cat /etc/os-release | head -3; ldd --version | head -1; file /www/wwwroot/Chat2API/build/aistudio2api; command -v dpkg fc-list`。这决定能不能把主控的程序原样发给 22.04 节点、字体能不能和主控比对。
3. **管理页是怎么打开的？** 是经宝塔的 nginx 用 https 域名打开，还是 http + IP、或者 `ssh -L`？添加服务器时要在页面上输入 root 密码；我们打算按浏览器地址栏是不是 https（或 127.0.0.1）来判断要不要你勾选“已知密码明文经过网络”。
4. **新服务器能直接访问 GitHub 吗？** 节点第一次启动要从 GitHub 下载 Camoufox（几百 MB）。不能的话，改成由主控经 SSH 把它本机已有的 Camoufox 传过去（要多做一点）。
5. **节点装在哪个目录？** 默认 `/opt/aistudio2api`；如果你希望和现有服务器一样用 `/www/wwwroot/Chat2API/build`，告诉我们。
6. **C3 要不要让主控“认领”节点？** 节点上 0 个账户时认领了也没事可做，反而会每 5 分钟写几行“没有可用账户、自动重试”的日志。推荐：C3 不认领，节点显示“就绪（0 个账户）”，等 C4 第一次分账户时再认领。
7. **设置同步要不要包括 `OVERLOAD_RETRY`、`OVERLOAD_PAUSE`、`QUOTA_PROBE_LIMIT`？** 推荐同步（各节点与主控一致），以后要分开调再说。
8. **“显示节点直连管理地址”会在页面上完整显示节点的管理令牌**（和现在 Studio Key 的“显示”一样，要点一下才显示，并记审计）。可以接受吗？
9. **节点系统库比主控旧、主控的程序在节点上跑不了时怎么办？** (a) 主控自己现场用 `CGO_ENABLED=0` 再编一份（要求主控机上有 Go，编译占几分钟 CPU）；(b) 页面提示你在主控上执行一条命令编好静态版本，再点重试。推荐 (b)。
10. **宝塔的“网站备份”或计划任务会不会备份整个 `/www/wwwroot/Chat2API`？** 主控的 SSH 私钥会放在 `runtime/cluster/secrets/`，建议备份排除 `runtime/` 目录。
11. **主控被手动改回单机后，要不要在管理页提示？** 现在只写一行启动日志。若要在页面提示，单机模式的接口就和以前不完全一样了。推荐只保留日志。
12. **删除节点后的残留可以接受吗？** 删除会清掉账户、配置、日志与主控公钥，但 aistudio 用户、分发器、earlyoom/sysstat 设置和程序文件要 root 才能删，会留在机器上（页面会写明）。推荐接受；要彻底清理就重装系统。
13. **需要你提前做的事（不是问题）**：在代理商后台把新服务器的出口 IP 加进白名单，否则装机第 9 步“抽测代理”会失败。

---

## 4. Counts

- Requirements: G 7, CFG 5, KEY 4, HK 5, SSH 5, CTL 4, PRV 20, SEC 10, NODE 8, ST 6, CAP 3, SYNC 6, VIEW 9, API 12, PER 3,
  WEB 8, OFF 5, DOC 5 = 125; plus 17 real-machine checks (RM1-RM17) and 14 carry-over mappings.
- Needing the real machine (RM yes or both): KEY1, SSH1-3, CTL1-3, PRV3-5, PRV6-12, PRV14-17, PRV20, SEC2, SEC6, SEC8,
  NODE1, NODE5, NODE7, ST1-2, ST4, ST6, CAP3, SYNC3, SYNC6, VIEW8, API2/7/8, PER2-3, WEB2-4.
- Contradictions and gaps: X1-X44. Blocking the spec until answered: X1 (Q6), X8 (Q3), X40 (Q8), X41 (Q5), X42 (Q9), and Q1/Q2/Q4
  for the acceptance setup.
