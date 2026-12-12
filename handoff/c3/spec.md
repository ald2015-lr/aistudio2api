# C3 implementation spec: SSH channel, dispatcher, Ubuntu 22.04 install, status, capacity, settings sync, node view, servers tab

Base: `main` = `85bbd87` (worktree `/home/user/wt-c2`, read-only for the spec writer; `git status` clean). Inputs:
`/home/user/claude-work/c3/requirements.md` (requirements G1–DOC5, real-machine checks RM1–RM17, gaps X1–X44, questions Q1–Q13;
cited as **R**), `/home/user/claude-work/c3/codemap.md` (**CM**), the C2 spec `/home/user/claude-work/c2/spec.md` (**S2**, format and
depth model). Short forms as in R: **P** = docs/cluster-plan.md, **D** = docs/cluster.md, **H** = docs/handoff.md, **DEV** =
docs/development.md, **PR** = docs/protocol.md. Every `file:line` is at `85bbd87` unless marked otherwise.

"MUST" items are not optional. Decisions this spec takes are D1–D63 (§0.7); several differ from P, D or H, and each says why.
The questions for the user are in §15 (Chinese). **The spec is written against the recommended answer of every question**; the
row of each question names what changes if the user answers otherwise. [rev] Four questions remain (Q1, Q2, Q8, Q14); Q8
changes code, Q14 may trim commits, Q1 and Q2 only change the acceptance setup. The former Q3, Q5–Q7 and Q9–Q13 are decided by
the spec (§15.B; Q4 is folded into Q2).

[rev] This revision applies the three critiques (`critique-security.md`, `critique-feasibility.md`, `critique-testability.md`
in this directory). Revised or added text is marked **[rev]**; every finding and its disposition is in §17. The unrevised spec is
kept at `/tmp/claude-0/s/525252593072/scratchpad/c3/spec.pre-revision.md`.

Ten commits. Commits 1–5 add parts that are inert on their own (keys, shared types, node side, SSH and provisioning libraries);
commit 6 makes "add a server" reachable through the admin API; 7 adds capacity, settings sync and nice delivery; 8 the node view;
9 the servers tab; 10 the two-process end-to-end test and the protocol/development docs. At the end of C3 every node holds 0
accounts and is never claimed (D1).

---

## 0. Scope and global rules

### 0.1 In scope

1. **Config keys** `CLUSTER_BROWSERS_PER_CORE`, `CLUSTER_BROWSER_MEM_GB`, `CLUSTER_MEM_RESERVE_GB`, `CLUSTER_BROWSER_NICE` on the
   controller: unset is never written (off `.env` byte-identity), invalid values recorded and defaulted, hot reload, partial
   updates through `PUT /api/cluster/settings`, process-environment lock (commit 1; effect from commit 7).
2. **Shared, stdlib-only additions to `internal/cluster`**: `NodeStatus` fields (host metrics, account and worker counts,
   in-flight, applied nice, loopback flag, acknowledged port reports), `StatusRequest.ack_seq`, `NodeSettings`, `NodeRecord` and
   `NodeSecrets`, node input validation, `SecretBytes`, output `Redactor`, the capacity formula and limit scaling, `/proc` host
   metrics and the Camoufox process scan, the node state derivation (commit 2).
3. **Node side**: the new status fields, acknowledged port reports (sequence numbers on the IP pool's existing lists), `POST /internal/cluster/v1/node-settings`,
   the 30 s renice loop over the whole Camoufox descendant tree; [rev] in node mode only, the login-address log line without the
   token and a node-specific admin cookie name (D60) (commit 3).
4. **SSH layer** in the new package `internal/cluster/fleet`: controller ed25519 key, host-key probe (key exchange only) and
   strict `known_hosts`, control connection plus API pool (2–8) with keepalive/suspect/reconnect, dispatcher client with argument
   validation; the bash dispatcher `cluster-ctl` (embedded); an in-process SSH test server `fleet/sshtest` with a buffered
   in-bubble pipe [rev] (commit 4).
5. **Provisioning library**: root-setup, preflight and parity scripts (embedded templates), preflight parser and checks, glibc
   check, program bundle with cache, provisioning state machine and `provision.json`, audit log with rotation (commit 5).
6. **Controller wiring**: node registry in `state.json`, node secrets, add/probe/retry/restart/delete/reveal-admin/capacity
   endpoints, asynchronous provisioning of D steps 0–10, status polling every 5 s with the node state machine, alerts, `cluster`
   events, audit, log lines L32–L42, L45–L48, L52, [rev] L53 and L55 (commit 6); [rev] re-authorization (D63), `from=` (D52).
7. **Capacity, settings sync, nice delivery**: limit scaling pushed through the node's `PUT /api/config` as part of the JSON-level
   settings sync (N20), sync after every controller save and on node boot/reconnect, manual sync endpoint, nice through
   `node-settings` until echoed (commit 7).
8. **Node view**: `X-Cluster-Node` / `?cluster_node=` selection inside `clusterControl`, the full whitelist matrix (Appendix D),
   header allowlists, `GET /api/config` redaction, SSE pass-through (commit 8).
9. **Servers tab v1** in `web/`: table with the "本机" row, add-server wizard, progress and retry, restart, delete, reveal-admin,
   capacity override, the four keys and the controller public key, top-bar node selector, node-view settings (read-only plus
   capacity), node page banner, i18n in a separate file, `node --test` tests (commit 9).
10. **Docs and end-to-end**: two-process provisioning end-to-end over the in-process SSH server (D steps 5–10 with a real node
    child process), docs/protocol.md, docs/development.md, docs/cluster.md, docs/cluster-plan.md, docs/handoff.md (commit 10).
    README.md, README_en.md, .env.example and docs/logging.md are updated by the commit that makes each behaviour reachable.

### 0.2 Out of scope (deferred, do not implement)

| Item | Batch |
|---|---|
| Any claim from the controller (claim client, `node_busy` retry, synchronous-claim timeouts, re-claim on digest mismatch, `browser_nice`/`settings_digest` in the claim) — D1 | C4 |
| Request forwarding, fast-fail, new `X-Cluster-Retryable` values, assignment ("装完自动分配" is recorded only), migration, `accounts/detach\|bundle\|attach\|staged/*\|auth-update`, `owner`, `models?pool=`, `cluster_migrating`, consuming `excluded_new`/`auto_moves` | C4 |
| Node-view account create/import/delete (answered 409 `cluster_feature_pending`), playground through the cluster | C4 |
| `X-Cluster-Token` in the trace header blacklist (`internal/api/trace.go:36-39`) | C4 |
| Single-node update and rollback (`install-bundle` on a running node, `rollback` from the page), force evacuation, detach from cluster, per-key capacity overrides, key rotation, `pull-account` | C5 |
| Free/Pro/Ultra *tier* counts in `NodeStatus` (C3 reports pool-membership counts, D13) | C4 |
| Ubuntu releases other than 22.04, other Linux distributions, non-matching architectures (D36) | later |
| Transferring Camoufox from the controller when the node cannot reach GitHub ([rev] Q2's `curl` is not `206`) | C4 if needed |
| 2000-channel SSH load test (P:1199) | C4 |

### 0.3 Files

New files:

| Package | File | Commit |
|---|---|---|
| internal/config | `cluster_keys_test.go` | 1 |
| internal/app | `cluster_settings_test.go` (settings API partial updates, environment lock, hot reload of the four keys) | 1 |
| internal/cluster | `nodes.go`, `nodes_test.go` (`NodeRecord`, `NodeSecrets`, input validation), `secret.go`, `secret_test.go`, `redact.go`, `redact_test.go`, `capacity.go`, `capacity_test.go`, `status.go`, `status_test.go` (state derivation), `hoststat.go`, `hoststat_linux.go`, `hoststat_other.go`, `hoststat_test.go`, `procscan.go`, `procscan_linux.go`, `procscan_other.go`, `procscan_linux_test.go` | 2 |
| internal/app | `cluster_node_settings.go` (node-settings handler, nice state, CPU sampler), `cluster_renice_linux.go`, `cluster_renice_other.go`, `cluster_node_settings_test.go`, `cluster_renice_linux_test.go` | 3 |
| internal/api | [rev] `admin_cookie_test.go` (`TestAdminCookieNameOff`, named-cookie rows; the C2 cases in admin_auth_test.go:78-98 stay unchanged) | 3 |
| internal/cluster/fleet | `doc.go`, `keys.go`, `hostkey.go`, `sshconn.go`, `ctl.go`, `ctlscript/cluster-ctl.sh`, `scripts.go` (`//go:embed ctlscript/*`), `keys_test.go`, `hostkey_test.go`, `sshconn_test.go`, `ctl_test.go`, `ctlscript_linux_test.go` | 4 |
| internal/cluster/fleet/sshtest | `server.go`, `pipe.go` [rev] (buffered in-bubble duplex, D59), `bash.go` [rev] (runs a script under bash, de-privileged when euid 0 for root-setup/preflight runs, §0.4), `server_test.go` (in-process SSH server; imported by tests only) | 4 |
| internal/cluster/fleet | `realsshd_linux_test.go` [rev] (`TestRealSSHDIntegration`, skipped without `/usr/sbin/sshd`) | 4 |
| internal/cluster/fleet | `setup.go`, `ctlscript/root-setup.sh.tmpl`, `ctlscript/preflight.sh`, `ctlscript/parity.sh`, `preflight.go`, `rootsession.go`, `glibc.go`, `program.go`, `provision.go`, `audit.go`, `setup_test.go`, `setup_linux_test.go`, `preflight_test.go`, `rootsession_test.go`, `glibc_test.go`, `program_test.go`, `provision_test.go`, `audit_test.go` | 5 |
| internal/app | `cluster_fleet.go`, `cluster_provision.go`, `cluster_poll.go`, `cluster_nodes_api.go`, `cluster_fleet_test.go`, `cluster_provision_linux_test.go`, `cluster_poll_test.go`, `cluster_nodes_api_test.go`, `cluster_off_c3_test.go` | 6 |
| internal/api | `cluster_nodes.go` (handlers for `/api/cluster/nodes*`, settings sync, the add body reader), `cluster_nodes_test.go` | 6 |
| internal/app | `cluster_capacity.go`, `cluster_capacity_test.go` (config ↔ `cluster.WorkerLimits`, node config for install) | 6 |
| internal/app | `cluster_sync.go`, `cluster_sync_test.go` (settings sync, capacity push, nice delivery, hot reload) | 7 |
| internal/api | `cluster_nodeview.go`, `cluster_nodeview_test.go` | 8 |
| internal/app | `cluster_nodeview_test.go` (target provider, admin-token refresh) | 8 |
| web/src | `cluster.ts`, `clusterView.ts`, `adminWire.ts` [rev] (pure: `parseAdminEvent`, `adminEventsURL`, `usageExportURL` moved out of api.ts, relative imports only), `i18n-cluster.ts`, `cluster.test.ts`, `clusterView.test.ts`, `adminWire.test.ts` [rev]; `components/ServersPanel.vue`, `components/AddServerWizard.vue`, `components/NodeDetail.vue`, `components/ClusterSettingsCard.vue`, `components/NodeSelector.vue`, `components/NodeSettingsPanel.vue`, `components/ClusterBanner.vue` | 9 |
| internal/app | `cluster_provision_e2e_linux_test.go` (`TestClusterProvisionTwoProcess`; [rev] helper `startNodeViaStub`, §10) | 10 |

Modified files (and nothing else):

| File | What | Commit |
|---|---|---|
| internal/config/cluster.go | four `string` fields, `ClusterConfigKeys` +4, accessors, loaders, `ReadClusterSettingsFile`, `NormalizeCluster*` | 1 |
| internal/config/config.go | `configKeys` +4 after `CLUSTER_MODE` (:163); `Config.RenderEnv` (strict, exported) | 1 |
| internal/config/invalid.go | four `configChecks` entries and `resetKey` cases | 1 |
| internal/app/cluster_switch.go | `updateClusterSettings` → partial update (D5, D6); `applyClusterConfigLocked` controller branch calls `controller.settingsChanged(saved)` (commit 7) | 1, 7 |
| internal/app/cluster_mode.go | `clusterAdminService` implements `api.ClusterFleet`; full settings DTO | 1, 6, 8 |
| internal/app/cluster_log.go | formatters L32–L52, [rev] L53–L55 | 1, 3, 6, 7 |
| internal/app/cluster_docs_test.go | new templates; the section-count assertion (H §4 item 6) | 1, 3, 6, 7 |
| internal/app/cluster_off_golden_test.go | `clusterOffConfigKeys` +4 keys (test code; testdata unchanged) | 1 |
| internal/app/cluster_controller_test.go:1356-1357, cluster_switch_test.go:407-408 | expected body of `GET`/`PUT /api/cluster/settings` in controller mode (full settings object, D6) — the only C2 expectations C3 changes | 1 |
| internal/cluster/proto.go | `NodeStatus`, `NodePorts`, `StatusRequest` additions (all omitted when empty); comment :224 | 2 |
| internal/cluster/doc.go | package doc: stdlib-only restated, `fleet` named as the place for SSH | 2 |
| internal/app/cluster_claim.go | `nodeStatus` (:332-360) fills the new fields; `ack_seq` | 3 |
| internal/app/proxy_pool_cluster.go | `Seq` on `clusterExcludedPort`/`clusterAutoMove`, `reportSeq`, `clusterPortReportView()`, `ackClusterPortReport(seq)` (D14; cluster branch only) | 3 |
| internal/app/cluster_node.go | runtime fields (nice, CPU sampler, Camoufox dirs); `startNode` (:346) starts the renice loop | 3 |
| internal/api/cluster_internal.go | route `POST node-settings`; optional interface `ClusterNodeSettingsService` | 3 |
| internal/app/app.go [rev] | node mode only: the login-address line :279 without the token (L54) and `api.Config.AdminCookieName` / `AdminPageMiddleware` cookie name `aistudio2api_admin_<node_id>` (:341); off and controller unchanged (D60) | 3 |
| internal/api/admin_auth.go, internal/api/router.go [rev] | cookie name taken from `Config.AdminCookieName` (empty = `AdminTokenCookie`) in `hasAdminToken`, `adminAccessMiddleware` (router.go:150) and a new `AdminPageMiddlewareNamed`; `AdminPageMiddleware` keeps its signature and bytes (D60) | 3 |
| go.mod | `golang.org/x/crypto v0.55.0` from the indirect block (:39) to the direct block; go.sum unchanged | 4 |
| internal/app/cluster_controller.go | `fleet *clusterFleet`; `startup` (:486) and `stop` (:562) start/stop it; `stateWriteMu` around the runtime's `state.json` writes (`markDisabled` :592-602, node records) | 6 |
| internal/api/cluster_admin.go | optional interface `ClusterFleet`, `ClusterSettingsUpdate`, routes; node-view hook (commit 8) | 1, 6, 8 |
| internal/app/cluster_offchild_linux_test.go | off child: no `secrets/`, `known_hosts`, `bundles/`, `audit.jsonl`; fleet start counter 0 | 6 |
| web/src/App.vue, web/src/api.ts, web/src/types.ts, web/src/i18n.ts (two spread lines) | servers tab, selector, node view, banner; [rev] api.ts imports the three helpers from `adminWire.ts` | 9 |
| `/home/user/claude-work/gates.sh`, `/home/user/claude-work/postgate.sh` [rev] (outside the repo) | offline loop gains `cluster/fleet` with a slash-safe temp name; `bash -n` of `ctlscript/*.sh`; postgate gains `load-fleet-100` and `load-e2e-5` (§0.5) | 4, 6, 10 |
| README.md, README_en.md | "多服务器（预览）" and the configuration table | 6, 7, 8, 9 |
| .env.example | commented lines for the four keys in the cluster block (:388-394) | 7 |
| docs/logging.md | "多服务器" rows for each new line | 1, 3, 6, 7 |
| docs/protocol.md, docs/development.md, docs/cluster.md, docs/cluster-plan.md, docs/handoff.md | docs | 10 |

Not touched (verified by layer 4, §0.5): `internal/waa`, `internal/chromeauth`, `internal/proxydial*`, `internal/proxyrelay`,
`internal/camoufoxnative`, everything under `internal/aistudio/`, `internal/setup`, `internal/app/{runtime,primary_models,quota_probe}.go`,
`internal/api/admin.go` (`RuntimeConfig`, `AdminStatus`), `internal/app/admin.go`, `internal/app/lifecycle.go` (the existing
`Close` → `stopController` → `controller.stop()` chain already reaches the fleet), anything under `internal/app/testdata`,
`web/src/components/SettingsPanel.vue`, `start.sh`, `tools/*`.

### 0.4 Hard rules (H §7, task text)

- Forbidden zones above; no change to browser fingerprint, TLS/HTTP2, network shape or WAA simulation. C3 needs nothing in
  `internal/camoufoxnative` (renice is `/proc` + `syscall.Setpriority`, dependency check is `ldd` in bash, parity is files and
  packages).
- `CLUSTER_MODE=off` (or unset) is byte-for-byte identical to `85bbd87` on the server: same HTTP bodies and headers for every
  request (new routes, `X-Cluster-Node`, `?cluster_node=` all behave as before), same `.env` bytes after any save, same log
  lines, no new files or directories, no new goroutines. The admin page bundle changes (commit 9): in off mode it makes one
  extra `GET /api/cluster/summary` at load, answered 404 exactly as today, and renders nothing new (D41). §0.10 has the plan.
- New config keys hot-reload and are synced to README.md, README_en.md, .env.example (commit 7) and the admin page (servers tab,
  commit 9; D31).
- External (public API) error text is unchanged: C3 adds no public-API text, `official_errors.go` is untouched, no new-api
  auto-disable keywords anywhere. Admin and internal cluster errors follow C2's `{"error":{"code","message"}}` with snake_case
  codes and Chinese messages (S2 D12).
- No secrets in logs, errors, events, `provision.json`, `audit.jsonl` or UI: root/sudo password, node token, node API key, node
  admin token, controller private key, proxy credentials. Keys show the last 4 characters only; the one deliberate exception is
  reveal-admin (D22, Q8). Secret files 0600 in 0700 directories. Every error and every `<原因>` placeholder goes through
  `cluster.Pathless(err, dir, …)` and the output `Redactor` (§0.9).
- Tests use `example.com` names and `127.0.0.1` only. Hostname inputs in validation tests (`node1.example.com`) are never dialled.
  No external network (offline `unshare -n` run, §0.5). Timing through `testing/synctest` (S2 §0.4 bubble rule: everything a
  bubbled goroutine blocks on is created inside the bubble) or injected clocks; cross-process waits are
  deadline-bounded readiness polls. [rev] SSH inside a bubble runs over `sshtest.Pipe()` (D59): **never `net.Pipe`** (both
  x/crypto/ssh peers write their version line before reading, x/crypto@v0.55.0 ssh/transport.go:310-325, so an unbuffered pipe
  deadlocks; x/crypto's own handshake_test.go:39-40 says so) and never a loopback socket (network I/O is not durably blocking, so
  the bubble clock would stop). `sshtest.Pipe` reports `*net.TCPAddr{127.0.0.1:<port>}` addresses because the strict knownhosts
  callback calls `net.SplitHostPort(remote.String())` (knownhosts.go:348); production code never gets a test bypass of the strict
  callback. No test asserts a wall-clock duration (durations are logged only). [rev] Scripts that emulate root work
  (`root-setup.sh`, `preflight.sh` under `setup_linux_test.go`/`preflight_test.go`) never run bash as root: when the test process
  has euid 0 they run through `sshtest.Bash`, which chowns the temp tree to 65534 and executes `setpriv --reuid=65534
  --regid=65534 --clear-groups --inh-caps=-all -- bash …` (skip with a message when `setpriv` is missing). Dispatcher tests run as
  the current user (the dispatcher only touches its temp install dir; test 4.28 checks that every path it writes is
  `INSTALL_DIR`-relative or comes from the conf). Tokens, keys, digests and sha256 values in tests are computed at run time; docs write
  `<sha256>`, `<令牌>`. Never a 64-hex literal, never the PEM `BEGIN` header literal, never `/root/` or `/home/<x>` literals in
  added lines (build such strings at run time, e.g. `"/" + "root" + "/x"`).
- Commit messages in Chinese: first line = symptom + fix; body sections 现象、原因、改动、测试; end with exactly the two attribution
  lines the session prescribes; no assistant model name anywhere else.

### 0.5 Gates (every commit; CI-equivalent) and the C3 off-layer script

Run `/home/user/claude-work/gates.sh <worktree> <label>`, `/home/user/claude-work/postgate.sh`, then
`/home/user/claude-work/c3/offlayers.sh <worktree> 85bbd87` (below). Manually equivalent:

```bash
export GOCACHE=/home/user/.gocache-gates
gofmt -l $(git ls-files '*.go')                                   # empty
XDG_CACHE_HOME=$(mktemp -d) go vet ./...
XDG_CACHE_HOME=$(mktemp -d) go build -mod=readonly -o /tmp/aistudio2api-c3 ./cmd/aistudio2api && rm -f /tmp/aistudio2api-c3
GOOS=windows GOARCH=amd64 go build -o /dev/null ./cmd/aistudio2api
GOOS=darwin  GOARCH=arm64 go build -o /dev/null ./cmd/aistudio2api
GOTOOLCHAIN=go1.25.0 go vet ./... && GOTOOLCHAIN=go1.25.0 go build -mod=readonly -o /dev/null ./cmd/aistudio2api
CGO_ENABLED=1 go test -mod=readonly -race -timeout 20m ./cmd/... ./internal/...
(cd web && npm ci && npm run lint && npm test && npm run build)
bash -n tools/*.sh && bash -n start.sh && bash -n internal/cluster/fleet/ctlscript/*.sh
# root-setup.sh.tmpl is checked rendered (setup_test.go renders it and runs bash -n on the result)
for p in app aistudio api cluster cluster/fleet; do go test -c -race -o /tmp/p.test ./internal/$p; \
  sudo unshare -n sh -c "ip link set lo up; cd internal/$p && /tmp/p.test -test.timeout 20m"; rm -f /tmp/p.test; done
```

`/home/user/claude-work/c3/offlayers.sh` (written by the implementer of commit 1 from the C2 script; outside the repo; its output
goes into each commit's gate notes). Differences from `/home/user/claude-work/c2/offlayers.sh` are marked `# C3`:

```bash
#!/bin/bash
# usage: offlayers.sh <worktree> <base>   — C3 spec §0.5: off byte-identity, four layers plus the C3 import and script checks
set -u
W=$1; BASE=$2
export GOCACHE=${GOCACHE:-/home/user/.gocache-gates} GOFLAGS=
cd "$W" || exit 1
fail() { echo "FAIL $1"; exit 1; }
ok() { echo "PASS $1"; }

go test -race -count=1 -run '^(TestClusterOffGolden|TestProxyPoolOffGolden|TestProxyPoolFixedOnGolden|TestProxyPoolFixedOnGoldenAutoReplace|TestExtraOffGolden|TestProxyPoolFixedDormantNoEffect)$' ./internal/app || fail "layer1-2 goldens"
ok "layer1-2 goldens"
git diff --exit-code "$BASE" -- internal/app/testdata || fail "testdata diff vs $BASE"
ok "testdata diff vs $BASE"
test -z "$(git status --porcelain -- internal/app/testdata)" || fail "testdata untracked/modified"
ok "testdata status"
# C3: layer 3 gains TestClusterSettingsKeys.* (commit 1) and the off-surface equivalence test (commit 6+)
go test -count=1 -run '^(TestClusterMode.*|TestSaveClusterSettings.*|TestUpdateRuntimeConfig.*Cluster.*|TestUpdateRuntimeConfigOffEnvUnchanged|TestClusterSettingsKeys.*|TestClusterOffC3Surfaces)$' ./internal/config ./internal/app || fail "layer3 round trip"
ok "layer3 round trip"
# C3: ^web/ is no longer forbidden (servers tab); SettingsPanel.vue, start.sh and tools/ are
out=$(git diff --name-only "$BASE"...HEAD | grep -E \
 '^internal/(waa|chromeauth|proxyrelay|camoufoxnative|setup)/|proxydial|^internal/aistudio/|^internal/app/(runtime|primary_models|quota_probe|admin|lifecycle)\.go$|^internal/api/admin\.go$|^internal/app/testdata/|^web/src/components/SettingsPanel\.vue$|^start\.sh$|^tools/')
test -z "$out" || { echo "$out"; fail "layer4 forbidden paths"; }
ok "layer4 forbidden paths"
out=$(git diff "$BASE"...HEAD -- . ':!*.sum' ':!web/package-lock.json' | grep -E '^\+[^+]' | grep -nE '@(gmail|outlook|qq|163)\.com|sk-[A-Za-z0-9]{20,}|AKIA|BEGIN [A-Z ]*PRIVATE KEY|[0-9a-f]{64}|/home/[a-z]|/root/|(^|[^0-9.])(203\.0\.113|198\.51\.100)\.')
test -z "$out" || { echo "$out"; fail "layer4 privacy grep"; }
ok "layer4 privacy grep"
# C3: internal/cluster stays standard-library only (doc.go); fleet may import x/crypto/ssh but not app/api/config
out=$(go list -f '{{join .Imports "\n"}}' ./internal/cluster | grep '\.' )
test -z "$out" || { echo "$out"; fail "internal/cluster imports non-stdlib"; }
out=$(go list -f '{{join .Imports "\n"}}' ./internal/cluster/fleet | grep -E 'internal/(app|api|config|aistudio)')
test -z "$out" || { echo "$out"; fail "fleet imports app/api/config/aistudio"; }
ok "import rules"
bash -n start.sh || fail "bash -n start.sh"
for f in internal/cluster/fleet/ctlscript/*.sh; do [ -e "$f" ] || continue; bash -n "$f" || fail "bash -n $f"; done   # C3
ok "bash -n scripts"
echo DONE
```

The privacy grep adds the two documentation address ranges (X37): P's examples use them, tests and docs must not. The
`internal/app/admin.go` and `lifecycle.go` entries are new forbidden paths for C3 (nothing in C3 needs them; a change there would
be off-mode risk). `npm test` is part of the gates (CM §12 item 13; the plan's §4.1 list omits it).

[rev] **Gate scripts** (outside the repo; the commit 4 implementer edits them, the diff goes into the gate notes):
- `gates.sh`: the offline loop becomes `for p in app aistudio api cluster cluster/fleet` with the temp binary named
  `/tmp/off-$L-${p//\//-}.test` (today's `/tmp/off-$L-$p.test` breaks on the slash, gates.sh:17-21); the `bash-n` step also checks
  `start.sh` and `internal/cluster/fleet/ctlscript/*.sh` when the directory exists.
- `postgate.sh`: a `build-fleet-test` step and a `load-fleet-100` step (same pinned-core load as `load-flake-100`) for the fleet
  tests below; a separate `load-e2e-5` step (`-test.count=5 -test.timeout 30m`) for `TestClusterProvisionTwoProcess`.
- Gate notes record the user that ran the tests (`id -un`): root on this box, `runner` on CI (§0.4 de-privileging rule).
- `TestRealSSHDIntegration` needs `/usr/sbin/sshd`, which this box does not have today: the commit 4 implementer installs
  `openssh-server` with apt (package registries are reachable) and masks the service (`systemctl mask ssh` or no systemd), so the
  test runs in the gates; the gate notes say "ran" or "skipped".

Load rerun (postgate.sh): add `TestSSHKeepaliveSuspect` and `TestSSHKeepaliveDuringUpload` (`./internal/cluster/fleet`, commit 4)
to `load-fleet-100` [rev], `TestStatusPollerTransitions` and `TestProvisionHappyPath` (`./internal/app`, commit 6) to
`load-flake-100`, and [rev] `TestClusterProvisionTwoProcess` (commit 10) to `load-e2e-5` only: it ships the real test binary
(§10), and 100 runs on one pinned core cannot finish inside the 30-minute timeout (testability critique #5 measured 67.5 s of
gzip alone at the default level under `-race`; D24 now uses no compression in tests). Mutation runs of the keepalive tests use
`-timeout 2m`, so a reintroduced pile-up fails instead of hanging.

### 0.6 Corrected references (plan, handoff and requirements → code at 85bbd87)

| Source says | Code now / this spec |
|---|---|
| P §10 "router.go:128" (`requestBody` only on public API) | router.go:133 (`requestBodyMiddleware` in `publicHandler` :131-133); `/api/` chain :150 never records bodies |
| P §11.4 "start.sh:507" (`ulimit -n`) | start.sh:548 inside `launch_app` (:535-572) |
| P §7.2 "admin.go UpdateRuntimeConfig" | `internal/app/admin.go:1474-1752`; keep list :1741; `SaveKeepingUnset` :1742 |
| P §7.2 renice "父进程是自己的进程" | content processes are children of `camoufox-bin`; target the whole descendant tree (X9, D11) |
| P §7.5 whitelist matrix | three routes added since `b19c2bc`: `GET /api/quota/overview` (quota_overview.go:52), `GET /api/accounts/auth-records`, `POST /api/accounts/auth-records/clear` (admin.go:1154-1155) (X6, Appendix D) |
| P §11.3 `read-admin-token` before `enable`/`start` | `.admin-token` is created at process start (app.go:229-230, admin_token.go:23); read after `start` (X2, D18) |
| P §11.1 `apt-cache policy earlyoom \| grep -q Candidate` | also matches `Candidate: (none)`; check the `universe` component, confirm after `apt-get update` (X30, D37) |
| P §11.2 drop-in `60-aistudio2api.conf` | sshd keeps the first value; use `00-aistudio2api.conf` and verify with `sshd -T` (X31, D38) |
| P §7.3 `ProvisionStep.Name` (13 names) | 16 names incl. `write-launch-env`, `check-deps`, `read-admin-token` (X14, §0.8) |
| P §7.1 "第 0～11 步（第 12 步分配）" | D §4.1 numbering 0–11 with 11 = assign; C3 = D steps 0–10 (X13) |
| P §11.1 bandwidth "经通道上传 20 MB" | no such verb; measured from the `install-bundle` upload (X15, D24) |
| P App. A `node-settings {"browser_nice","capacity"}` | `{"browser_nice"}` only; capacity goes through the node's `PUT /api/config` (D10) |
| P App. B `pull-account` | not shipped in C3 (C5) |
| DEV:915, internal/cluster/doc.go:4 "只依赖标准库" | kept: SSH code goes to `internal/cluster/fleet` (D2) |
| internal/cluster/proto.go:224 "accounts/workers/models（C4）" | `accounts`/`workers` in C3 (H §4 item 6, X12); `models` stays C4 |
| internal/cluster/proto.go:18-20 nice −20…19 | claim keeps −20…19 (C2, validate only); `node-settings` and the key accept 0…19 (X11) |
| internal/config/config.go:1716-1722 "rejects a newline" (P:1319, D:161) | `formatEnvValue` strips; C3 adds a strict `Config.RenderEnv` for the node `.env` (X4, D8) |
| internal/cluster/identity.go:133 `Nodes map[string]json.RawMessage` | type kept; typed accessors in `nodes.go` (D15) |
| R X39 "which three ports" | the node's own pool sampling: `POST /api/proxy/test {"pool":…,"samples":3}` samples first, middle and last port ([rev] `proxyPoolSamplePorts`, internal/app/proxy_pool_probe.go:143-155; default 3 at proxy_probe.go:44; D35) |
| H §4 item 6 `TestClusterLogLinesDocumented` count assertion | added in commit 3 (first commit with node lines) and kept by later commits |
| [rev] R HK5 "re-provisioning needs a new confirmation and the password" | kept (the first draft dropped it): re-pin needs a probe of the record's own address, an expected fingerprint pasted from outside the connection, and the password (D63) |
| [rev] commit 8 fork note "`adminAccessMiddleware` accepts the `admin_token` query" | it accepts only `X-Admin-Token` and the cookie for `/api/` (admin_auth.go:153-189); only `AdminPageMiddleware` reads the query (:195-210). Stripping the query in node view stays (defence in depth) |
| [rev] commit 7 fork note "`service_restart_required` from `requiresRebuild`" | it comes from `decorateRuntimeConfig` → `!sameDataConfig` (lifecycle.go:857-864); hot-applied fields (timeouts) are equal after a save, so only rebuild fields (auth dir, `PROXY`, `WAA_BACKEND`, hot_config.go:195-197) leave it true |
| [rev] "`/api/` responses have no `nosniff`" (security critique #9) | every response gets `X-Content-Type-Options: nosniff` and `Content-Security-Policy: frame-ancestors 'none'` from `securityHeaders` (app.go:346-355); the node-view problem is the declared `Content-Type`, not sniffing (D29) |
| [rev] `admin_token=` in node logs | app.go:278-280 logs `管理页面登录地址（…）\| http://<addr>/?admin_token=<令牌>` in every mode and the registry publishes it (app/admin.go:1977-2000); node mode changes the line (D60) |

### 0.7 Decisions taken by this spec

| # | Decision | Why |
|---|---|---|
| D1 | **C3 never claims a node.** A provisioned node stays inert with `inert_reason=unclaimed` and is shown as "就绪（0 个账户）". Nice goes through `node-settings` (D10), capacity through the settings sync (D9). The claim client, `node_busy` retry, the synchronous-claim timeouts and digest re-claims are C4. The states `waiting_claim` and `running` exist in the derivation (D16) but no C3 code path reaches them. ([rev] B30, former Q6) | A claimed node with 0 accounts and `AUTO_START=true` starts the real instance, `StartService` fails with `account_required` (internal/app/admin.go:1220-1227) and the supervisor retries forever with a 5-minute cap, writing three WARN/ERROR lines and rebuilding the instance each time (supervisor.go:76-96, autostart.go:19-28) (X1). Nothing in C3 needs a claim; C2's claim stays tested by C2's tests. |
| D2 | Package layout: `internal/cluster` stays standard-library only and gains only shared, pure pieces (types, validation, `SecretBytes`, `Redactor`, capacity, `/proc` reading, state derivation). Controller-side SSH, dispatcher client, scripts, bundle, provisioning and audit go to the new package `internal/cluster/fleet` (imports `internal/cluster`, `golang.org/x/crypto/ssh`, `.../ssh/knownhosts` and the standard library; never `app`, `api`, `config`, `aistudio`). The in-process SSH server for tests is `internal/cluster/fleet/sshtest`. `offlayers.sh` enforces both import rules. | doc.go:4 and DEV:915 promise a stdlib-only shared format package used by both sides (X24, CM §12 item 1). `api` needs `SecretBytes` and input validation without pulling SSH in; `fleet` must not depend on `config` so that it stays a library (the app maps config to fleet parameters). |
| D3 | go.mod: move `golang.org/x/crypto v0.55.0` from the indirect block to the direct block; go.sum byte-identical. | Probe (CM §1): builds offline, go.sum unchanged, `-mod=readonly` passes. |
| D4 | The four keys are `string` fields in `config.ClusterSettings` holding the trimmed text as written (`""` = unset). Accessors (`BrowsersPerCoreValue() int`, `BrowserMemGBValue() float64`, `MemReserveGBValue() float64`, `BrowserNiceValue() int`) return the effective value (default when unset). `Load` validates each key separately; an invalid value is recorded in `Invalid` (not fatal) and the field is reset to `""`. `Config.save` already omits an empty cluster key that is not kept (config.go:679-686), so an off user's `.env` never gains these lines. | X5: storing defaults would write four lines into every off `.env` at the next page save. Simple field kinds keep `TestSameServiceConfigFields` (boot_start_test.go:570) working; strings keep the raw text so a partial update can preserve an invalid line of another key. |
| D5 | `config.SaveClusterSettings(path, settings)` keeps its C2 signature and semantics (writes every `ClusterConfigKeys` entry from `settings`, every other key from the file). Callers build `settings` from the new `config.ReadClusterSettingsFile(path)` (file values only, raw, no process environment) and change only the fields being updated. C2's `{"mode":"off"}` path is rewritten this way so that turning the controller off keeps the user's `CLUSTER_BROWSER_*` lines. `SaveClusterSettings` still validates only `Mode` (other fields are written as read). | C2's layer-3 tests (`TestSaveClusterSettings*`) pass unchanged; a write of one key never drops or "fixes" another. |
| D6 | `PUT /api/cluster/settings` accepts partial updates (`ClusterSettingsUpdate` with pointer fields: absent = unchanged). A body with none of the five known fields keeps C2's answer (400 `invalid_config`, `CLUSTER_MODE 必须是 off、controller 或 node`), and `{"mode":""}` likewise. In controller mode `GET` and `PUT` return the full settings object (§6 of commit 1); when the result is off, `PUT` returns `{"mode":"off"}` exactly as C2. Two C2 expectations change (controller mode only): cluster_controller_test.go:1356-1357 and cluster_switch_test.go:407-408. | X27. C2 requests keep C2 bytes where off is involved; the controller page needs the values. |
| D7 | A key set in the process environment cannot be changed through the API: 409 `cluster_setting_from_environment` (`<键> 由进程环境变量设置，要在启动环境里修改`); `from_environment` lists such keys in `GET`. | CFG4; same rule as C2's `cluster_mode_from_environment` (cluster_switch.go:42-44). |
| D8 | Strict renderer `func (c Config) RenderEnv() ([]byte, error)`: `Validate`, `saveValues(nil)`, cluster keys with `""` omitted, then any value containing `\r`, `\n` or `\x00` → error `配置项 <键> 的值含换行或控制字符，不能写进节点的 .env` (names the key, never the value), else `renderEnv`. `formatEnvValue` (config.go:1716-1729) is unchanged, so page saves behave as before. | X4: the node `.env` must reject, not silently strip. |
| D9 | The node `.env` at install is rendered from the controller's `config.Load(<.env>)` (file + process environment, no command-line overrides) with the node-only keys replaced: `CLUSTER_MODE=node`, `LISTEN_ADDR=127.0.0.1:<node_port>`, `PROXY_API_KEY=<random 32-byte hex>`, `AUTO_START=true`, `REQUEST_BODY_LOG=false`, `AISTUDIO_AUTH_STATES=auth`, `ADMIN_PASSWORD=` (empty), the four `CLUSTER_BROWSER*`/`CLUSTER_MEM*` keys unset, and the scaled worker limits (D34). Later changes go through the JSON-level sync (N20, D §9.1). The first sync after install is a no-op (tested). Invalid controller values arrive on the node as their defaults. | The node must run the controller's effective `WAA_BACKEND`, proxy and pool settings from its first start (Camoufox is downloaded during the inert assembly only when the backend needs it). One writer (config's) for the file; one merge rule afterwards. |
| D10 | Nice is delivered only through `POST /internal/cluster/v1/node-settings {"browser_nice":N}` (0–19). The node keeps it in memory and echoes the applied value in `NodeStatus.browser_nice` (absent until set). The controller sends it after connect and whenever the echo differs from the desired value (boot, restart, key change). Capacity is not part of `node-settings`; it is written into the node's `.env` by the settings sync (`PUT /api/config`) and persists. | X10: one channel per value. With D1 there is no claim to carry nice. Echo-based reconciliation needs no node-side persistence and self-heals after a node restart within one poll. |
| D11 | Renice every 30 s on Linux: the target set is every **descendant** of the node process whose `argv[0]` (from `/proc/<pid>/cmdline`, world-readable, same rule as start.sh:276) is under `<dir of .env>/runtime/camoufox/`. For each target, every thread in `/proc/<pid>/task/*` whose nice is below the target is raised with `syscall.Setpriority(PRIO_PROCESS, tid, n)`; nice is never lowered. Linux nice is per thread (setpriority(2) BUGS); renicing only the main thread leaves existing worker threads at 0. Non-Linux: no-op. | X9; P:747 would miss `Web Content`/`Isolated Web Co`, which are children of `camoufox-bin`. |
| D12 | Cluster protocol stays `1.0`. Every C3 field in `NodeStatus`/`StatusRequest` is omitted when empty (pointer or `omitempty`), so C2's exact-JSON tests (proto_test.go:226) still pass; the new route answers 404 on C2 nodes, which never exist in the field. The controller treats a missing `host` as "node too old" (alert, no metrics). | Bumping the minor version changes C2 tests and the account bundle manifest (bundle_test.go:89) for no benefit: C3 is the first release with real nodes. |
| D13 | `NodeStatus.accounts` = `{total, ready, pro, ultra}` from `AdminStatus` (`Accounts.Total`, `Accounts.Ready`, `ProAccounts.Total`, `UltraAccounts.Total`: pool membership, not tier). `workers` = `{warm, busy, limit}`: Σ `Warm` and Σ `Occupied` over the normal, Ultra and Pro partitions (and Extra when present), `limit` = the configured peak sum (`MAX_ACTIVE_WORKERS` + `ULTRA_MAX_ACTIVE_WORKERS` + `PRO_MAX_ACTIVE_WORKERS` if `PRO_POOL` + `EXTRA_MAX_ACTIVE_WORKERS` if `EXTRA_POOL`). `inflight` = `AdminStatus.ActiveRequests`. The page column reads "账户（Pro 池/Ultra 池）". | CM §12 item 4: no tier counts exist without new aistudio code; pool counts are what the admin page already shows. Free/Pro/Ultra tier counts are a C4 carry-over. |
| D14 | Port-report acknowledgement: the IP pool's existing lists (`proxyPoolCluster.excludedNew`/`autoMoves`, proxy_pool_cluster.go:56-61, capped at `clusterReportLimit` = 1024, :36) get a sequence number per entry (`reportSeq`, assigned in `noteClusterExcludedLocked`/`noteClusterAutoMoveLocked`, :314/:326). New `clusterPortReportView()` reads them without clearing; new `ackClusterPortReport(seq)` drops entries with `Seq ≤ seq`. A status request with `ack_seq > 0` acknowledges first, then reads; the answer carries the rest and `ports.report_seq` (highest seq). The controller echoes `report_seq` as `ack_seq` in its next status request after recording the entries (C3 keeps them in memory per node and shows the count; C4 consumes them). `takeClusterPortReport` (:339, used by C1 tests) is unchanged. | H §4 item 6, DEV:974. Status stays non-destructive (C2's `TestNodeStatus` assertion at cluster_claim_test.go:1467-1469 keeps passing: a status without `ack_seq` drops nothing). Off mode: `pool.cluster == nil`, no change. Test-only in C3 (nodes own no ports). |
| D15 | Node identity on the controller: node ID `n-` + 8 random lowercase hex (C2 accepts 4–32). Record type `cluster.NodeRecord` stored as JSON in `ControllerState.Nodes` (the C2 `map[string]json.RawMessage` type is kept; typed accessors `NodeRecords()`, `SetNodeRecord`, `DeleteNodeRecord` marshal/unmarshal). Name: `^[\p{Han}A-Za-z0-9._-]{1,32}$`, unique; default `n<k>` (smallest free k ≥ 1). | C2's `TestControllerStatePreservesNodes` keeps passing; names appear in log lines, so no `\|`, quotes or spaces. |
| D16 | Node state = persistent record state (`provisioning`, `provision_failed`, `ready`, `deleting`) + runtime facts (connection, last status, keepalive, failures) → derived state by one pure function `cluster.DeriveNodeState` (status.go): `provisioning`, `provision_failed`, `host_key_changed`, `connecting`, `suspect`, `lost`, `incompatible`, `inert` (permanent inert reason), `ready`, `waiting_claim`, `running`, `deleting`, [rev] `restarting`. Thresholds: suspect = 3 consecutive keepalive timeouts on the control connection **or** 3 consecutive status failures **or** the control connection dropped; lost = no successful status for 90 s; back to ready only after 2 consecutive successful statuses (hysteresis). [rev] While a `restart` op runs, the derived state is `restarting` (重启中): failures are not counted and L36/L37 are not written until the op ends or times out (D61). | ST2: the plan names states but gives no transitions or thresholds. One place for staleness and hysteresis (P:742). [rev] A planned restart must not raise loss alerts (testability #13). |
| D17 | Version check (X23): each record stores `binary_sha256` of the binary it shipped. Red (`version_mismatch`) when `NodeStatus.version.sha256` ≠ `binary_sha256`. When the controller's own binary differs from the shipped one, the row shows an info line "主控程序已更新，节点还是装机时的版本" (not red; update is C5). | A static rebuild for glibc (D23) has the same revision and a different sha; comparing with the controller's own sha would always be red. |
| D18 | Provisioning steps (§0.8 table) run asynchronously; `POST /api/cluster/nodes` and `…/provision/retry` answer 202. Steps `probe`…`verify-key` have `need_root`. Retry: when the failed step has `need_root`, the body must carry the password (409 `cluster_password_required` otherwise) and the run restarts at `login` (every root step is idempotent); otherwise it resumes at the failed step. A step left `running` by a controller restart or a hot disable is marked failed with category `interrupted` (with its `need_root`). The password is wiped when `verify-key` succeeds, on any failure, and on cancellation; it never outlives one run. [rev] A password sent with a retry that does not need it is wiped by the handler before it answers. `read-admin-token` runs after `start` (X2). [rev] `login` also captures the controller's address as the node sees it (first field of `$SSH_CONNECTION`, printed by a plain `bash -s` as the login user before any sudo, validated as an IP literal; D58). [rev] `start` deadline 35 min (the Camoufox client timeout is 30 min, camoufoxnative/download.go:55), early failure after 3 consecutive "not alive" polls; the error names the download when the start log shows it. | P:844-854, D §4.1, X2, X13, X14. [rev] sudo's `env_reset` drops `SSH_CONNECTION` (feasibility #5, testability #4); a 20-minute deadline could fail a download that would finish (testability #14). |
| D19 | Host-key probe uses `HostKeyAlgorithms` = ed25519, ecdsa-sha2-nistp256/384/521, rsa-sha2-512, rsa-sha2-256 (that order), so the page shows `ED25519 SHA256:…` when the server has one. The record stores the key type; every later connection sets `HostKeyAlgorithms` to the algorithms of that type only. | Without pinning the algorithm the server may present another key type later, which the knownhosts callback reports exactly like a changed key (`KeyError` with non-empty `Want`). |
| D20 | `known_hosts` is pinned when the add request is accepted (fingerprint confirmed, before the password login), in OpenSSH format via `knownhosts.Line(knownhosts.Normalize(addr))`. Every connection, the password login included, uses the strict `knownhosts` callback (HK4). A changed key → derived state `host_key_changed`, L39, alert; [rev] recovery is the re-pin of D63 (expected fingerprint from outside the connection + password), never "probe and click". | HK3–HK5, D §3.3. |
| D21 | "Not HTTPS and not loopback" (`plaintext_ack` required) is judged from the browser's `Origin`: secure when its scheme is `https` or its host is `127.0.0.1`, `::1` or `localhost`; without `Origin` (non-browser client): secure when `r.TLS != nil` or `RemoteAddr` is loopback. Otherwise 400 `cluster_plaintext_ack_required` unless `plaintext_ack` is true. The page applies the same rule to `location`. ([rev] B29, former Q3) | X8: behind the BT-panel nginx every request reaches Go from 127.0.0.1 without TLS. `Origin` is already checked against `Host` (middleware.go:1028-1047); a non-browser client controls its own transport. |
| D22 | `POST /api/cluster/nodes/{id}/reveal-admin` returns the node's full admin token in `local_url` (`no-store`, audited, never stored by the page, shown once with a copy button). (Q8) [rev] The URL uses a host name of its own so the browser never mixes the controller's and the node's cookies: `local_url` = `http://<node_id>.localhost:<local_port>/?admin_token=<令牌>` and `ssh_hint` = `ssh -N -L <local_port>:127.0.0.1:<node_port> -p <ssh_port> <install_user>@<host>` with `local_port = 20000 + node_port % 10000` (2048 → 22048). The dialog says: open the node only through this address, never on the same host name and port as the controller page; Chrome, Edge and Firefox resolve `*.localhost` to the local machine; Safari users add a hosts line or use another browser. | X40; precedent: `POST /api/studio-keys/{id}/reveal` (internal/api/admin.go:1127) and the vault reveal. [rev] Cookies are not isolated by port (RFC 6265 §8.5) and both processes used the host-only cookie `aistudio2api_admin` with `Path=/` (admin_auth.go:145, :197-200): opening the node at `127.0.0.1` sent the controller's admin token to the node (security #3). |
| D23 | glibc fallback ([rev] B31, former Q9 option b): when the node's glibc is older than the highest `GLIBC_x.y` the controller binary needs, `preflight` fails with a message telling the user to run, in the controller's program directory, `CGO_ENABLED=0 go build -trimpath -o aistudio2api-node ./cmd/aistudio2api` and press retry. The bundle builder uses `<exe dir>/aistudio2api-node` instead of the running binary when that file exists, is static (no `GLIBC_` versions), and has the same `vcs.revision` as the running binary (`debug/buildinfo.ReadFile`) [rev] and `vcs.modified=false`; otherwise it ignores it with a warning in the step output. [rev] The step output prints the sha256 of the binary shipped; docs state that `aistudio2api-node` is trusted exactly like the running binary (build info is data, not an integrity check). The controller never runs `go build`. | X42: the production controller is built by `./start.sh build` with default CGO (start.sh:422); building inside the server process needs a toolchain and minutes of CPU on a production machine. The codebase has no cgo (`modernc.org/sqlite`, no `import "C"`), so the static build is complete. `./start.sh build` compiles on the server, so the Go toolchain the instruction needs is already there. |
| D24 | Program bundle: tar.gz built from `filepath.Dir(os.Executable())` after `EvalSymlinks` (on the user's servers `/www/wwwroot/Chat2API/build`), never from the working directory: the binary (as `aistudio2api`, D23), `start.sh`, `tools/*.sh`, `tools/*.py`, `.env.example`; deterministic (sorted names, uid/gid 0, mode 0755 for the binary/`*.sh`, 0644 otherwise, every mtime = the binary's mtime); cached as `runtime/cluster/bundles/<sha256>.tar.gz`, the three most recently used kept. Upload throughput of `install-bundle` is recorded as the node's bandwidth (X15). [rev] `BundleOptions{GzipLevel}`: production uses `gzip.DefaultCompression`; tests set `gzip.NoCompression` (still deterministic). Every test except the e2e ships a tiny binary (a copy of `/bin/sleep`). `VERSION` is neither produced nor accepted (dispatcher allow-list aligned). | P:741, D:160. Deterministic bytes make the cache hit for an unchanged binary. [rev] Default gzip of the 112 MiB race test binary took 67.5 s under `-race`, `NoCompression` 0.25 s (testability #5). |
| D25 | Dispatcher: conf path = directory of the resolved `$0` + `/cluster-ctl.conf` (root-owned dir; no environment override); refuses to run as any user but `NODE_USER` (exit 77); `pull-account` not shipped; `wipe` also removes `.admin-token` and `run/` (X17) and never `.ssh/`; `check-deps` prints the parity facts as well (one JSON object); `install-bundle` size limit and conf come from the conf file (default 512 MiB; tests set a small limit). [rev] The dispatcher reads no environment variable except `SSH_ORIGINAL_COMMAND` (sshd's `AcceptEnv LANG LC_*` and aistudio's own `~/.bashrc` are client- or aistudio-controlled). Optional conf key `TEST_PATH_PREFIX` (absolute path, regex-checked) is prepended to the dispatcher's fixed `PATH`; root-setup never writes it (static test). `LC_ALL=C` applies only to the dispatcher's own text commands, never exported. The start-family verbs run start.sh with a cron-equivalent environment (`env -i HOME=<install dir> LOGNAME=<user> USER=<user> SHELL=/bin/bash PATH=/usr/bin:/bin`, umask 022) in its own session (`setsid -w`), with output to `run/ctl-<verb>.log`, `HUP`/`PIPE` ignored, then print the redacted log (D57). | CTL1–CTL3; X17; parity needs Camoufox hashes and packages from the node after `start`. [rev] start.sh fills `LANG`/`LC_ALL`/`LC_MESSAGES`/`TZ` from `run/watchdog.conf` only when the process environment lacks them (start.sh:1183-1206); an inherited `LC_ALL=C` or PAM `LANG` made controller-started nodes ignore `write-launch-env` while cron-started ones honoured it (security #27, feasibility #2). A session that dies mid-restart no longer kills start.sh (feasibility #14). Tests need stubs the fixed `PATH` would hide (feasibility #3, testability #3). |
| D26 | Delete (async, 202): refused while any op runs (409 `cluster_node_busy`) and when the node holds accounts — any of: `Tables` records owned by the node, last `NodeStatus.accounts.total > 0`, non-empty `staged` (409 `cluster_node_has_accounts`; X33). Remote cleanup (`stop` → `disable` → `wipe` (default on) → `revoke-self`) is attempted when [rev] the record has `key_installed` (set when the root script's `@@STEP` marker after `authorized-key` was seen, even if a later root sub-step failed); if it fails the op fails with 409-style `last_error` and the page offers `force=1`. No `key_installed` → local-only delete without `force`. Local removal: close connections, `secrets/nodes/<id>.json`, the `known_hosts` line, `nodes/<id>/`, the record, audit, L45 (L46 when forced; L45's `节点上清理` text follows `key_installed`). | P:891, P:998, X17, X33, [rev] B32 (former Q12). [rev] `root_setup_done` was false when `sshd -t` or ufw failed after the key line was written, so delete skipped revocation and logged "no key installed" (security #12). |
| D27 | Long operations are asynchronous with a per-node operation lock (`TryLock`; 409 `cluster_node_busy` `集群：节点 <名称> 正在<操作>，稍后再试`): add/provision, retry, restart, delete. Their progress is in the node row (`op`) and `cluster` events. `POST /api/cluster/settings/sync` is synchronous (30 s per node, nodes in parallel). Probe and reveal-admin are synchronous. [rev] A restart is finished when the node's boot instant (`status.time − boot_ms`) moved forward by more than 2 s (D61); `Exec` never sends `KILL` for start-family verbs, it only closes the session. | A process restart through start.sh takes up to ~7 minutes (STOP_TIMEOUT 90 + START_WAIT 300); nginx in front of the page may cut a long request. |
| D28 | The fleet (registry, connections, pollers, provisioners, probe store, audit) is owned by `clusterControllerRuntime`: `startup()` starts it, `stop()` stops it (hot disable and `runtimeManager.Close`, which already call `stop`, lifecycle.go:446). Hot disable is allowed while nodes exist (X36: `nodesHoldAccounts` counts only table records) and cancels running provisioning (step → `interrupted`). Records stay in `state.json`; re-enable reconnects. | X35, X36, SSH4. No new lock or hook in lifecycle.go. |
| D29 | Node view lives in `api.clusterControl` (controller mode only): selector = `X-Cluster-Node`, else query `cluster_node`; `""`/`local` = local; anything else must be a registered node ID (404 `cluster_node_unknown`). Paths under `/api/cluster/` and `/api/vault` are always local. Matrix in Appendix D (adds X6 rows). Forwarding with `httputil.ReverseProxy` (`Rewrite`, no `X-Forwarded-*`), request header **allowlist** (`Content-Type`, `Accept`, `Last-Event-ID`) plus `X-Admin-Token: <node token>`; query params `cluster_node` and `admin_token` removed; response header allowlist (`Content-Type`, `Content-Disposition`, `Retry-After`; `Cache-Control: no-store` comes from the controller's own middleware). Node 401/403 → 502 `cluster_node_auth` and one asynchronous `read-admin-token` refresh. `PUT /api/config` → 409 `cluster_node_view_readonly` (capacity is edited through `PUT /api/cluster/nodes/{id}/capacity`, D33; X20). C4 rows → 409 `cluster_feature_pending` without forwarding (X21). Unlisted → 404 `cluster_node_view_unsupported`. [rev] Response hardening on every node-view answer: the node's `Content-Type` is mapped to one of `application/json`, `text/event-stream`, `text/csv`, `text/plain` (charset kept), anything else → `application/octet-stream`; `Content-Disposition` is forced to `attachment` (with the node's filename when it matches `^[A-Za-z0-9._-]{1,128}$`) on `/api/usage/records.csv` and dropped elsewhere; `Content-Security-Policy: sandbox; default-src 'none'` replaces the controller's CSP on these answers (nosniff and the rest of `securityHeaders` stay). Forwarded JSON and SSE bodies have `admin_token=[0-9A-Fa-f]+` masked (second layer behind D60). Every non-GET node-view request writes audit `nodeview.<method>` with the route pattern, node and status (D39). Bodies from the node are capped (D53). | P §7.5, VIEW1–VIEW9. An allowlist is stricter than P's removal list and covers `Sec-Fetch-*`, `X-Forwarded-*`, `X-Cluster-*`. Passing a node 401 through would make the page think its own session expired. Stripping `admin_token` keeps the controller's token from reaching the node. [rev] A compromised node could otherwise answer `text/html` and run script in the controller's origin if the user navigates to a node-view URL (security #9). |
| D30 | `GET /api/config` in node view is redacted on the controller: `proxy_api_key` and `active_proxy_api_key` → `****` + last 4; [rev] only the credential-bearing fields are rewritten: `proxy`, `proxy_pool.url` (and any proxy string inside account-proxy maps the DTO carries) through `config.RedactProxy` after `NormalizeProxy` (host:port:user:pass and URL forms with credentials → `scheme://host:port`; unparsable → `<已隐藏>`), `media_base_url` with userinfo → userinfo removed. Every other field is passed through unchanged. | VIEW4, P:902. [rev] `RedactArgument` on every string would turn any `://` value that `NormalizeProxy` rejects into `<已隐藏>` (config.go:1407-1420), e.g. a `media_base_url` with a path (feasibility #21). |
| D31 | The four keys, the controller public key/fingerprint and "关闭主控模式" are edited in the servers tab (`ClusterSettingsCard.vue`), which is the "admin page" of the hard rule. `SettingsPanel.vue` is not touched; in node view the settings tab renders the new `NodeSettingsPanel.vue` (read-only redacted values + capacity override). | X18: SettingsPanel has auto-saving fields (`proxy_pool_fixed` …) whose read-only mode would be a large, risky change. |
| D32 | The playground tab is hidden in node view (like the vault tab); switching to node view while on it goes to "日志". ([rev] B33, former Q13) | X19: in C3 the playground would post to the controller's own `/v1` with the node's redacted key and the node's model list; any label would be misleading. C4 shows it again with the "经主控分发" label. |
| D33 | Capacity override = one number C per node (`capacity_override`, 0 = formula), set at add and by `PUT /api/cluster/nodes/{id}/capacity {"override":N}` (0–512). This is P:1243's C5 route pulled forward; C5 adds per-key overrides if wanted. | X22: one shape now, extended later. |
| D34 | Scaling (pure, `cluster.ScaleLimits`): active partitions = normal, Ultra, Pro (if `PRO_POOL`), Extra (if `EXTRA_POOL`). Target T = C − 4. If T < number of active partitions: every active MAX = 1, WARM = 1 for normal and `min(1, controller WARM)` for others, alert `capacity_too_small`. Else MAX'ᵢ = max(1, ⌊MAXᵢ·T/S⌋) (S = Σ active MAXᵢ), leftover distributed by largest remainder (ties: normal, Ultra, Pro, Extra), excess from the `max(1,…)` floors taken back from the largest MAX' above 1; WARM'ᵢ = clamp(round(WARMᵢ·MAX'ᵢ/MAXᵢ), floorᵢ, MAX'ᵢ) with floor 1 for normal and 1 for others whose controller WARM > 0, else 0; inactive partitions keep the controller's values; `WARM_STARTUP_CONCURRENCY'` = clamp(controller value, 1, WARM'normal). The result passes `config.Validate` (tested over a seeded random table). | CAP2: the plan gives no rule for small hosts or rounding. Scaling both ways keeps the controller's ratios. |
| D35 | Proxy check (D step 9): when the controller has an IP pool, `POST /api/proxy/test {"pool":<controller proxy_pool>,"samples":3}` on the node (its own sampler takes the first, middle and last port, proxy_probe.go:40-46); else when `PROXY` is set, `{"proxy":<PROXY>}`; else the step is `skipped` with a note. Pass = every sample has both a browser-path and a direct-path IP. Failure (typically the provider whitelist) fails the step with the redacted per-sample errors. | X39; reuses existing code; no Camoufox needed (browser path via the relay). |
| D36 | Preflight refuses any system other than `ID=ubuntu VERSION_ID=22.04` and any architecture other than the controller's (`runtime.GOARCH` amd64→x86_64, arm64→aarch64). | X44: the package list is 22.04-specific (`libasound2`). |
| D37 | earlyoom: preflight checks that the `universe` component is configured (`/etc/apt/sources.list` and `/etc/apt/sources.list.d/*.list` and `*.sources`), stops with `earlyoom 在 universe 仓库：请先执行 add-apt-repository universe 再重试` otherwise; the root script confirms `apt-cache policy earlyoom` has a real candidate after `apt-get update` and fails the step otherwise. `/etc/default/earlyoom` is byte-identical to D:188 (N5). | X30, N17. |
| D38 | "装完关闭 root 密码登录" writes `/etc/ssh/sshd_config.d/00-aistudio2api.conf` (`PermitRootLogin prohibit-password`), `sshd -t`, `systemctl reload ssh`, then `sshd -T -C user=root,host=localhost,addr=127.0.0.1` must print `permitrootlogin without-password` or `prohibit-password`; otherwise the file is removed, sshd reloaded, and the step reports a warning "设置没有生效（有更早的配置覆盖），已撤回". ufw: only `ufw allow from <controller IP> to any port <ssh port> proto tcp` [rev] (the IP captured at `login`, D58); never `ufw enable`. | X31: sshd keeps the first value; 22.04 includes `sshd_config.d/*.conf` at the top of `sshd_config`, and cloud images ship `50-cloud-init.conf`. OpenSSH 8.9 prints the alias `without-password`. |
| D39 | Audit `runtime/cluster/audit.jsonl`: `{"at","from","action","node","result","code"}`; actions `node.add`, `node.provision` (run finished: ok/error), `node.retry`, `node.restart`, `node.delete`, `node.reveal-admin`, `node.capacity`, `settings.update`, `settings.sync` (manual only), [rev] `node.repin` (old and new fingerprint, D63), `node.fingerprint-unverified` (add without an expected fingerprint), `nodeview.<method>` (`"route"` = the matched Appendix D pattern, `"status"`); `from` = IP of `RemoteAddr` (127.0.0.1 behind nginx, documented); [rev] when `RemoteAddr` is loopback, `"via"` = the first IP literal of `X-Real-IP`, else of `X-Forwarded-For` (anything else dropped), documented as client-supplied and untrusted; rotation above 5 MiB to `audit.jsonl.1` (one old file); write failure → L48 once per distinct error, the action still proceeds. | P:875, SEC10. [rev] Behind BT nginx every `from` is 127.0.0.1, and node-view Studio-key reveal/export and control calls left no record anywhere (security #15). |
| D40 | `cluster` admin event: `{"type":"cluster","data":{"node_id":"n-…","kind":"state\|provision\|op\|removed"}}`, published through `manager.requests.publish` in controller mode only; the page refetches `GET /api/cluster/nodes` (throttled to 1/s). | No secrets or large payloads in the event stream; one source of truth for the row. |
| D41 | Off mode and the page: the page calls `GET /api/cluster/summary` once at load; 404 (off, as today) → no servers tab, no selector, no banner, no further cluster calls, no `console.error`. That request is the only off-mode difference, and it is client-side. [rev] Browsers still list the 404 as a red network line in devtools; README's off-mode note says it is expected. | The server cannot advertise the mode in any existing DTO without changing off bytes (`RuntimeConfig`/`AdminStatus` are golden-covered, X34). |
| D42 | The "本机" row shows the controller's host metrics and its formula capacity as a reference only; C3 never changes the controller's own limits and does not renice the controller's browsers. | Scope: D:278 applies renice to nodes. |
| D43 | The node page banner shows the node ID (`本机是集群节点 n-…，由主控管理；节点专属设置不可修改`), from the node-mode `GET /api/cluster/summary`; the controller-side name is not pushed to the node. | Keeps `node-settings` to one value; the ID is what the servers tab shows next to the name. |
| D44 | Log lines name nodes by name and ID only, never by address. | The host is visible in the servers tab; logs travel in diagnostic reports. |
| D45 | The controller key is generated lazily at the first accepted add (L32); a controller that never adds a node has no `secrets/`. At fleet start, existing `secrets/`, `secrets/nodes/`, key files, `known_hosts`, `nodes/*/provision.json`, `bundles/`, `audit.jsonl*` are checked with `cluster.EnsureDir`/`CheckFileMode`; a wider mode is repaired and reported with the existing C1 notes (`集群目录权限过宽，已改为 0700 \| 目录=<名字>`, `集群文件权限过宽，已改为 0600 \| 文件=<名字>`) in the log and the summary warnings. | KEY1. No new log template for repairs. |
| D46 | Clock skew = node `time` − (controller send time + RTT/2). Above 2 s: alert `clock_skew` and L41 (once per crossing); above 30 s: alert flagged "不分配" (no effect in C3). | D:587, PRV15. |
| D47 | "装完自动分配" is shown unticked and disabled with the label "C4 起生效"; the stored flag is what the user leaves (false). No code reads it in C3. | G3, X32. |
| D48 | Settings sync and nice delivery skip nodes whose record is `provisioning` (they get both at `connect`) and nodes not connected (they get both at reconnect). Automatic syncs are debounced 2 s after a controller save and run at most once per 30 s per node on boot/reconnect. | SYNC2, SYNC6; avoids a sync storm after several quick saves. |
| D49 [rev] | **Root never writes below the install directory.** Root creates `INSTALL_DIR` only when preflight saw it `absent` (or chowns it when `empty` and root-owned, D50), checks with `stat -c %F/%U` that it is a directory, not a symlink, owned by `NODE_USER` after that; every operation inside it (`.ssh/`, `authorized_keys`, removing other controllers' lines) runs as the node user: `runuser -u "$NODE_USER" -- bash -c '<fixed script>' aistudio2api-ak <dir>` with the controller ID, the relative key path and the key line on stdin (Appendix B), `umask 077`, a `mktemp` file in `.ssh` for the rewrite, refusing when `.ssh` or the keys file is a symlink or not a directory/regular file. Root-owned paths (`/usr/local/lib/aistudio2api/`, `/etc/default/earlyoom`, the sshd drop-in) are written by root as before. | Root following an aistudio-planted symlink (`.ssh/authorized_keys.new → /etc/shadow`) made aistudio root, which breaks the boundary "the key equals aistudio, not root" (§0.9 item 2, SEC9). Root-setup reruns on every root retry and on re-authorization, so the attack is reachable (security #1). |
| D50 [rev] | **Install directory allow-list.** `ValidateInstallDir`: `^/(opt\|srv\|data)/[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$` or `^/www/wwwroot/[A-Za-z0-9._-]+(/…)*$`, at most 200 bytes, no `.`/`..` component (default `/opt/aistudio2api`). Preflight reports owner and mode of every ancestor and the directory itself; fatal unless every ancestor is a root-owned directory (not a symlink) without group/other write (this is also what sshd `StrictModes` needs for the key file); state `empty` is accepted only when the directory is `root:root` and not a symlink (root then chowns it), `ours` only when owned by `NODE_USER` (never chowned), `foreign` is fatal. | A deny-list let `/usr/local/sbin` (empty on 22.04, first on root's `PATH`) become aistudio-owned (security #6); `StrictModes` refuses the key when an ancestor is not root-owned, which surfaced only as an auth failure at `verify-key` (feasibility #13, e.g. BT's `www`-owned `/www/wwwroot`). |
| D51 [rev] | **One controller per node.** The authorized-key sub-step (as the node user) removes every line whose last field matches `^aistudio2api-controller-c-[0-9a-f]{16}$`, then appends the current line; removed controller IDs come back as `@@NOTE`. Preflight reports `other_controller_keys` (IDs only, read as the node user) and the wizard shows `这台服务器之前由主控 <ID> 管理，继续会删掉它的密钥`. The "关闭主控模式" confirmation says the controller key stays authorized on the nodes until they are deleted. | A temporary controller's key stayed authorized on a node later used by production (security #7; relevant to Q1). |
| D52 [rev] | **Key bound to the controller's address.** `RestrictedKeyLine` adds `from="<controller IP>"` (the IP captured at `login`, D58) and `permitlisten="127.0.0.1:1"` (remote forwarding can only ask for port 1, which sshd refuses to a non-root user): `command="…/cluster-ctl",restrict,port-forwarding,permitopen="127.0.0.1:<node_port>",permitlisten="127.0.0.1:1",from="<ip>" ssh-ed25519 …`. The wizard has "主控的公网 IP 会变（不限制来源）", unticked by default; ticking it omits `from=` and is audited. When the node refuses the key (controller IP changed, key line removed) the derived state is `key_refused` and recovery is re-authorization with the password (D63). | BT site backups of `/www/wwwroot/Chat2API` include `runtime/cluster/secrets/controller_ed25519`; without `from=` that file opens every node from anywhere (security #8). `restrict,port-forwarding` re-enables `-R` too; `permitopen` limits only `-L` (security #17). |
| D53 [rev] | **Limits on data from nodes.** `Exec` output kept for parsing (`status`, `check-deps`, `read-admin-token`, preflight, client-IP capture) is read through a 64 KiB limit (more → category `dispatcher`, `节点返回的内容过长`); other verbs stream only into the 200-line ring. Status bodies ≤ 1 MiB, node config bodies ≤ 4 MiB, node-view redacted bodies ≤ 4 MiB (others stream through). The admin token from `read-admin-token` must match `^[0-9a-fA-F]{32,128}$` with even length (what `validAdminToken` accepts, admin_token.go:40-46). Strings from the node that reach logs, alerts or the page are validated first: `cluster_proto` `^[0-9]{1,3}\.[0-9]{1,3}$`, `version.revision` `^[0-9a-f]{7,64}$` or empty, sha256 `^[0-9a-f]{64}$`, `inert_reason` one of C2's five values else shown as `未知`; anything else → alert `node_bad_status` and the field is not used. | A node compromised at aistudio level could exhaust the controller's memory (and take the production service down) or forge log lines with `\n`/`\|` (security #10, #21). |
| D54 [rev] | **Redaction order.** The controller parses raw bytes (status, `check-deps`, preflight) and redacts only what it stores or shows: step output, step errors, log lines from remote text, node-view error texts. Output is assembled into whole lines first (a carry of `max secret length − 1` bytes across writes), redacted, then cut to 1000 characters per line and 200 lines. Forms replaced for every known secret: raw, `url.QueryEscape`, `url.PathEscape`, JSON-escaped with and without HTML escaping, shell single-quoted (`'\''` splits), base64 (std and URL). Parity warnings show 12-hex short digests. | Exact replacement missed JSON- and shell-escaped forms and secrets split across writes or the line cut; redacting before parsing would break the 64-hex values D17 and `env-parity` read (security #11, feasibility #10). |
| D55 [rev] | **Pre-existing node user.** Preflight emits `user_uid`, `user_groups` and the first line of `sudo -l -U <user>`; fatal when the user exists and has uid 0, any supplementary group, or any sudo grant (`这台服务器上的 aistudio 用户在其他组里或能用 sudo：controller 的密钥会等于 root，请先处理`). | Membership in `sudo`, `docker`, `lxd`, `disk` … turns the restricted key into root (security #13). |
| D56 [rev] | **sudo never feeds the password to bash.** Detection uses the command shape that runs later: `sudo -n -- bash -c 'exit 0'` (no password needed) else password mode, checked with the wrapper below and an empty script. Password mode runs `sudo -k -S -p '' -- bash -c '<w>' '<nonce>'` where `<w>` = `IFS= read -r l \|\| exit 97; if [ "$l" != "$0" ]; then IFS= read -r l \|\| exit 97; [ "$l" = "$0" ] \|\| exit 97; fi; unset l; exec bash -s` and stdin = password line, nonce line, script. The nonce is 16 random lowercase hex per run (not secret). If sudo consumed the password, bash's first line is the nonce; if sudo did not ask (a sudoers rule allows that bash command line without a password), the password is read into a variable and dropped. With this detection a plain "bash without a password" rule takes the no-password path and no password line is sent at all; the wrapper guards rules that differ by arguments. Root sessions never request a PTY (a PTY would echo the password line); sshtest counts `pty-req` and the tests assert 0. | `sudo -k -S -p '' bash -s` let root bash execute the password line as a command when sudoers allows bash without a password but not `true`; `;`, `$(…)` in the password then ran as root and `command not found` fragments escaped the redactor (security #4, #22). |
| D57 [rev] | **Scripts on stdin are isolated.** `root-setup.sh` and `preflight.sh` wrap their whole body in `main() { … }` and end with `main </dev/null`, so bash has read the whole script before any child runs and no child can read the rest of it or wait on the SSH channel. Root-setup exports `DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=l UCF_FORCE_CONFFOLD=1` and sets `PATH=/usr/sbin:/usr/bin:/sbin:/bin` (plus a test-only prefix, D49 rule for test fields). | With `bash -s` the script and the children share fd 0; needrestart, debconf or ucf could swallow the rest of the script or block (feasibility #4). |
| D58 [rev] | **Client IP from the login user.** Right after login and before any sudo, `login` runs `bash -s` with the one-line script `printf '%s\n' "${SSH_CONNECTION%% *}"` as the login user; the value must parse as an IP literal, else `login` fails (`读不出主控在节点看到的地址`). It is rendered into preflight (`sshd -T -C user=…,host=<ip>,addr=<ip>`), the ufw rule and the key's `from=`; stored in the record (`controller_ip`; not secret, never logged, D44). | Ubuntu's sudo `env_reset` drops `SSH_CONNECTION`, so preflight failed on every sudo install and the ufw source was empty; the fake sudo hid it (feasibility #5, testability #4). |
| D59 [rev] | **Keepalive single flight.** Each connection has at most one keepalive request outstanding. Every 10 s tick: if the previous request has not returned, count one failure and send nothing; otherwise send `keepalive@openssh.com` (want-reply) in one goroutine and wait ≤ 10 s. Recovery = the outstanding request returning (any reply, `REQUEST_FAILURE` included). The pending goroutine ends with the reply or the connection. Tests run SSH inside a bubble over `sshtest.Pipe()` (§0.4). | x/crypto's `mux.SendRequest` holds `globalSentMu` until the reply (ssh/mux.go:144-147, :183): a goroutine per tick piled up behind a silent peer, leaked in production, and hung the synctest tests because a mutex wait is not durably blocking (feasibility #1, testability #1, #2). |
| D60 [rev] | **Node-mode admin login.** In node mode only: app.go logs `管理页面登录地址：在主控的服务器页用“显示直连管理地址”获取（令牌保存在 <路径>）` (L54) instead of the URL with the token, and the admin cookie is named `aistudio2api_admin_<node_id>` (`api.Config.AdminCookieName`; `AdminPageMiddlewareNamed`); off and controller keep today's line and cookie byte for byte. Node view also masks `admin_token=` in forwarded bodies (D29). | The node's log line carried the full admin token into node view's 日志 tab with no audit, so reveal-admin was not the single audited exception (security #5); a node `Set-Cookie` under the shared name overwrote the controller's login (security #3). |
| D61 [rev] | **Restarts.** Restart detection compares the node's boot instant `status.time − boot_ms`: a move forward of more than 2 s is a restart (op done; boot-triggered sync). During a `restart` op the derived state is `restarting`; the poller still polls but counts no failure until the op ends or its 10-minute limit passes. | Comparing raw `boot_ms` missed a restart when the last status before it came early after boot (testability #12); a planned restart produced L36/L37 (testability #13). |
| D62 [rev] | **Probe targets.** Probe and add refuse loopback, unspecified and link-local addresses and every address of the controller's own interfaces (`net.InterfaceAddrs`; a host name is checked after resolution) with 400 `cluster_target_local` (`不能把主控自己添加为节点`); a test-only fleet field allows 127.0.0.1. The probe answer carries `same_key_as` (the name of another node whose pinned key equals this one) and the page warns `这台的主机密钥与节点 <名称> 相同（可能是同一镜像克隆的），确认是不同的机器再继续`. | Adding the controller to itself would run root-setup on the production machine; cloned images share host keys (security #24). |
| D63 [rev] | **Fingerprint confirmation and re-authorization (HK5).** Add: the body carries `expected_fingerprint` (from the provider's console, `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub`) or `fingerprint_unverified_ack: true` (checkbox "无法核对指纹，接受风险", audited `node.fingerprint-unverified`), else 400 `cluster_fingerprint_unverified`. Re-authorization = `POST /api/cluster/nodes/{id}/provision/retry` on a node whose derived state is `host_key_changed` or `key_refused` (no failed step needed): the password is always required (409 `cluster_password_required`); for `host_key_changed` also a new `probe_id` for the record's own `host:port` (409 `cluster_probe_wrong_host`), `fingerprint_confirmed` and a non-empty matching `expected_fingerprint` (409 `cluster_expected_fingerprint_required`); never the unverified checkbox. The run re-pins, executes `login`, `preflight` (port check skipped, the record's node port kept), `root-setup`, `verify-key`, then every later step that is not `done` (a ready node: `connect` only). Audit `node.repin` (old and new fingerprint) or `node.reauthorize`; L53 on re-pin. | The first draft let a changed key be re-pinned with "probe and click": an on-path attacker's key would then receive the node token, the admin token, proxy credentials and, with a pending root step, the root password (security #2). R HK5 asks for a new confirmation and the password. |

### 0.8 Shared vocabulary

**Derived node states** (`cluster.NodeState*`, status.go; Chinese labels in `i18n-cluster.ts`):

| State | Label | Condition (first match wins) |
|---|---|---|
| `deleting` | 删除中 | record state `deleting` |
| `provisioning` | 装机中 | record `provisioning` |
| `provision_failed` | 装机失败（第 N 步） | record `provision_failed` and no successful status since the failure (after `connect` succeeded once, status-derived states below win and the row keeps a "装机未完成" badge) |
| `host_key_changed` | 主机密钥变了 | last (re)connect refused by `known_hosts` with a non-empty `Want` |
| `key_refused` [rev] | 主控密钥被拒绝 | last (re)connect failed at public-key authentication (controller IP outside `from=`, key line removed); D52, D63 |
| `restarting` [rev] | 重启中 | a `restart` op is running (D61) |
| `connecting` | 连接中 | no successful status since fleet start or reconnect, fewer than 3 failures |
| `lost` | 失联 | no successful status for ≥ 90 s |
| `suspect` | 疑似失联 | 3 consecutive keepalive timeouts on the control connection, or 3 consecutive status failures, or control connection closed; until 2 consecutive successes |
| `incompatible` | 协议不兼容 | last status `cluster_proto` major ≠ 1 |
| `inert` | 惰性（原因） | last status `state=inert`, `inert_reason ≠ unclaimed` |
| `running` | 运行 | last status `state=claimed` (C4) |
| `waiting_claim` | 等待认领 | inert/unclaimed and `Tables` has records owned by the node (C4) |
| `ready` | 就绪（0 个账户） | inert/unclaimed |

**Provisioning steps** (`fleet.Steps`; D numbering of D §4.1 in the second column; `need_root` in the third):

| # | Name | D | root | What |
|---|---|---|---|---|
| 1 | `probe` | 1 | ✓ | recorded at add: probe ID consumed, fingerprint pinned (D20) |
| 2 | `login` | 2 | ✓ | password login (keyboard-interactive fallback) as the given user; [rev] client IP captured as the login user (D58); sudo detection for non-root (`sudo -n -- bash -c 'exit 0'`, D56) |
| 3 | `preflight` | 2 | ✓ | embedded `preflight.sh` on stdin as root; parse + checks (Appendix C); RTT (10 keepalive round trips, median) |
| 4 | `root-setup` | 3 | ✓ | rendered `root-setup.sh` on stdin as root (Appendix B); [rev] record `key_installed` when the `@@STEP` after `authorized-key` appears (D26) |
| 5 | `verify-key` | 3 | ✓ | new connection as `aistudio` with the controller key, `cluster-ctl status`; then the password is wiped |
| 6 | `bundle` | 4 | | build/reuse bundle; `install-bundle <sha256>` (stdin); throughput recorded |
| 7 | `write-env` | 5 | | `Config.RenderEnv` of the node config (D9) → `write-env` (stdin) |
| 8 | `write-node-json` | 5 | | `cluster.NodeIdentity` validated → `write-node-json` (stdin) |
| 9 | `write-launch-env` | 5 | | `LANG`, `LC_ALL`, `TZ` of the controller process when set → `write-launch-env` (stdin) |
| 10 | `enable` | 6 | | `cluster-ctl enable` (aistudio's crontab) |
| 11 | `start` | 7 | | `cluster-ctl start`, then `cluster-ctl status` every 5 s until alive + `/health` + `node.json` ([rev] 35 min deadline, D18; 3 consecutive "not alive" → fail early) |
| 12 | `check-deps` | 7 | | `cluster-ctl check-deps`; missing libraries fail; skipped when the node's `WAA_BACKEND` is `go` |
| 13 | `read-admin-token` | 8 | | `cluster-ctl read-admin-token` → `secrets/nodes/<id>.json` |
| 14 | `connect` | 8 | | API pool; first status (inert/unclaimed, right controller ID, proto major 1); clock skew; `node-settings`; settings sync (warnings only) |
| 15 | `proxy-check` | 9 | | D35 |
| 16 | `env-parity` | 10 | | fonts packages, `fc-list` hash, Camoufox file hashes, Mesa/GL packages vs the controller (`parity.sh` run locally); mismatches are step warnings, never a failure |

Error categories (`ProvisionStep.Category`): `auth_failed`, `host_key_changed`, `host_key_unknown`, `network`, `preflight`,
`root_script`, `dispatcher`, `bundle`, `env_render`, `start_timeout`, `start_failed`, `deps_missing`, `node_status`,
`proxy_check`, `interrupted`, `internal`, [rev] `key_refused`. `Error` is a Chinese sentence, redacted and pathless, never containing `|`.

[rev] `NodeRecord` gains (no secret): `controller_ip` (D58), `key_installed` (D26), `restrict_from` (bool, D52),
`fingerprint_verified` (bool: an expected fingerprint matched at add or re-pin, D63).

**Controller files** (`<dir of .env>/runtime/cluster/`, directories 0700, files 0600, atomic writes via `cluster.WriteFileAtomic`):
`state.json` (C2, gains node records), `secrets/controller_ed25519`, `secrets/controller_ed25519.pub`,
`secrets/nodes/<id>.json` (`{"version":1,"node_token","api_key","admin_token"}`), `known_hosts`, `nodes/<id>/provision.json`,
`bundles/<sha256>.tar.gz`, `audit.jsonl` (+ `audit.jsonl.1`). **Node files** (install dir, owned by `aistudio`): `.env` (0600),
`runtime/cluster/node.json` (0600 in 0700), `run/watchdog.conf`, `.admin-token` (0600, created by the process), `.ssh/` (0700),
`.ssh/authorized_keys` (0600). Root-owned: `/usr/local/lib/aistudio2api/cluster-ctl` (0755), `cluster-ctl.conf` (0644),
`/etc/default/earlyoom`, optionally `/etc/ssh/sshd_config.d/00-aistudio2api.conf`.

**Log lines** (exact text; `<…>` are values; source `service`; one formatter each in `internal/app/cluster_log.go`; each goes into
docs/logging.md "多服务器" in the commit that makes it reachable; L1–L31 are C2's and unchanged):

| ID | Level | Template | When | Commit |
|---|---|---|---|---|
| L32 | INFO | `集群主控：已生成主控密钥 \| 指纹=<指纹>` | first accepted add on a controller without a key | 6 |
| L33 | INFO | `集群主控：开始装机 \| 节点=<名称>（<节点 ID>）` | add accepted, retry started | 6 |
| L34 | WARN | `集群主控：装机失败 \| 节点=<名称> \| 步骤=<步骤> \| 原因=<原因>` | a step failed (incl. `interrupted`) | 6 |
| L35 | INFO | `集群主控：装机完成，节点就绪 \| 节点=<名称> \| 用时=<N>s \| 容量=<C>` | last step done | 6 |
| L36 | WARN | `集群：节点 <名称> 疑似失联 \| <原因>` | entering `suspect`; 原因 ∈ `保活连续 3 次失败`, `状态查询连续 3 次失败`, `连接断开` (the first is P:1515's text) | 6 |
| L37 | WARN | `集群：节点 <名称> 失联 \| 已 <N> 秒没有回应` | entering `lost` | 6 |
| L38 | INFO | `集群：节点 <名称> 恢复连接` | `suspect`/`lost` → `ready`/`inert`/`running` | 6 |
| L39 | WARN | `集群：节点 <名称> 的主机密钥与登记的不同，已拒绝连接 \| 要在服务器页重新确认指纹` | strict callback refused a changed key (once per transition) | 6 |
| L40 | WARN | `集群：节点 <名称> 协议主版本不同，不再对接 \| 节点=<版本> \| 主控=<版本>` | entering `incompatible` | 6 |
| L41 | WARN | `集群：节点 <名称> 时钟偏差 <N> 秒` | skew crosses 2 s upward (once per crossing) | 6 |
| L42 | WARN | `集群：节点 <名称> 运行的程序与下发的不同 \| 节点=<前 12 位> \| 下发=<前 12 位>` | entering `version_mismatch` alert | 6 |
| L43 | INFO | `集群：设置已同步到节点 \| 成功=<N> \| 失败=<N> \| 需要重启=<N>` | after each sync run that touched ≥ 1 node | 7 |
| L44 | WARN | `集群：节点 <名称> 设置同步失败 \| 原因=<原因>` | per node failure in a sync run | 7 |
| L45 | INFO | `集群：已删除节点 \| 节点=<名称>（<节点 ID>） \| 节点上清理=<已清理\|装机没有装上密钥，未清理>` | delete finished | 6 |
| L46 | WARN | `集群：强制删除了连不上的节点，节点上可能仍有主控公钥与账户数据 \| 节点=<名称>（<节点 ID>）` | delete with `force=1` | 6 |
| L47 | INFO | `集群：已重启节点进程 \| 节点=<名称>` | restart op finished | 6 |
| L48 | WARN | `集群：审计日志写入失败 \| 错误=<错误>` | audit append failed (once per distinct error) | 6 |
| L49 | INFO | `多服务器设置已保存 \| <键>=<值>` | `PUT /api/cluster/settings` wrote a non-mode key (one line per changed key). L27 (`… \| CLUSTER_MODE=<值>`) becomes an instance of this template: docs/logging.md keeps one generalized row for both (the docs test finds templates by prefix, cluster_docs_test.go:45-80) | 1 |
| L50 | INFO | `集群节点：浏览器优先级已更新 \| nice=<N>` | node-settings changed the value | 3 |
| L51 | WARN | `集群节点：调整浏览器优先级失败 \| 进程=<N> \| 错误=<错误>` | renice pass failed for N threads (once per distinct error per process) | 3 |
| L52 | WARN | `集群：节点 <名称> 处于惰性，不能接管账户 \| 原因=<中文原因>` | entering `inert` | 6 |
| L53 [rev] | WARN | `集群：节点 <名称> 的主机密钥已重新确认 \| 旧=<指纹> \| 新=<指纹>` | re-pin accepted (D63); fingerprints are public | 6 |
| L54 [rev] | INFO | `管理页面登录地址：在主控的服务器页用“显示直连管理地址”获取（令牌保存在 <路径>）` | node mode only, at listener start, instead of the C2 line with the token (D60) | 3 |
| L55 [rev] | WARN | `集群：节点 <名称> 拒绝了主控密钥 \| 主控的 IP 变了或密钥被删，请在服务器页重新授权` | entering `key_refused` (once per transition) | 6 |

Existing C1 permission notes are reused for mode repairs (D45). Node names never contain `|` (D15).

**Admin error codes** (`{"error":{"code","message"}}`, `adminOperationError`):

| Status | Code | Message | Where |
|---|---|---|---|
| 400 | `invalid_request` | JSON error (never echoing a password; the add reader writes `请求格式不对`) | all new POST/PUT |
| 400 | `invalid_config` | per key, e.g. `CLUSTER_BROWSER_NICE 必须是 0 到 19 的整数` | `PUT /api/cluster/settings` |
| 400 | `cluster_node_input` | names the field: `安装目录只能用字母、数字与 ._/-，不能含 ..` etc. (never echoing the value) | probe/add/retry/capacity validation |
| 400 | `cluster_plaintext_ack_required` | `管理页不是经 HTTPS 或本机打开的：密码会明文经过网络，请勾选确认后再提交` | add/retry with password (D21) |
| 404 | `cluster_node_unknown` | `集群：没有这个节点` | `{id}` routes, node view |
| 404 | `cluster_node_view_unsupported` | `集群：查看节点时不支持这个接口` | node view, unlisted path |
| 409 | `cluster_probe_expired` | `指纹已过期或不存在，请重新获取指纹` | add/retry |
| 409 | `cluster_fingerprint_mismatch` | `确认的指纹与获取到的不一致，请重新获取` | add/retry |
| 409 | `cluster_expected_fingerprint_mismatch` | `获取到的指纹与填写的预期指纹不一致，可能连到了别的机器` | add/retry |
| 400 | `cluster_fingerprint_unverified` [rev] | `没有填写预期指纹：请从服务商控制台核对后填写，或勾选“无法核对指纹，接受风险”` | add (D63) |
| 409 | `cluster_expected_fingerprint_required` [rev] | `主机密钥变了：要粘贴从服务商控制台看到的指纹才能重新确认` | re-pin (D63) |
| 409 | `cluster_probe_wrong_host` [rev] | `获取的指纹不是这台节点的地址，请对这台节点重新获取` | re-pin (D63) |
| 400 | `cluster_target_local` [rev] | `不能把主控自己添加为节点` | probe/add (D62) |
| 409 | `cluster_mode_invalid_in_file` [rev] | `.env 里的 CLUSTER_MODE 写错了：请同时选择模式一起保存，或先改正 .env` | `PUT /api/cluster/settings` without `mode` while the file's mode is invalid (commit 1) |
| 409 | `cluster_node_exists` | `这台服务器已经添加过（<名称>）` | add with an existing host:port |
| 409 | `cluster_node_busy` | `集群：节点 <名称> 正在<装机\|重启\|删除>，稍后再试` | D27 |
| 409 | `cluster_password_required` | `这一步要用 root 密码，请重新输入` | retry of a `need_root` step |
| 409 | `cluster_retry_not_failed` | `这台节点没有失败的装机步骤` | retry ([rev] not answered for `host_key_changed`/`key_refused`, which take re-authorization, D63) |
| 409 | `cluster_host_key_changed` | `节点的主机密钥变了：请重新获取并核对指纹` | retry without a new probe while `host_key_changed` |
| 409 | `cluster_node_not_ready` | `节点还没有装好（读不到管理令牌）` | reveal-admin before `read-admin-token` |
| 409 | `cluster_node_has_accounts` | `节点上还有账户，C3 只能删除没有账户的节点` | delete (D26) |
| 409 | `cluster_setting_from_environment` | `<键> 由进程环境变量设置，要在启动环境里修改` | `PUT /api/cluster/settings` (D7) |
| 409 | `cluster_feature_pending` | `集群：这个操作在之后的版本开放（节点上的账户由主控分配）` | node view C4 rows |
| 409 | `cluster_node_view_readonly` | `集群：节点的设置由主控同步，请在本机修改；容量在服务器页修改` | node view `PUT /api/config` |
| 500 | `cluster_key_failed` | `集群：生成主控密钥失败：<原因>` | add |
| 502 | `cluster_node_auth` | `集群：节点的管理令牌不符，已重新读取，请重试` | node view (D29) |
| 502 | `cluster_node_bad_gateway` | `集群：节点没有回应：<原因>` | node view transport error |
| 503 | `cluster_node_unreachable` | `集群：节点 <名称> 现在连不上` | node view, sync, reveal (needs no connection: not used there) |

**Internal (node) additions**: `POST /internal/cluster/v1/node-settings` (64 KiB): 200 `{"applied":true,"browser_nice":N}`; 400
`invalid_request` (`browser_nice 必须是 0 到 19 的整数`); same loopback/token order as C2 (PR:1918-1930). `POST status` body may
carry `ack_seq` (uint64).

**Admin endpoints** (controller mode, under the existing `/api/` chain; JSON shapes in commit 6–8):
`POST /api/cluster/nodes/probe`, `POST /api/cluster/nodes`, `GET /api/cluster/nodes`, `GET /api/cluster/nodes/{id}`,
`POST /api/cluster/nodes/{id}/provision/retry`, `POST /api/cluster/nodes/{id}/restart`, `DELETE /api/cluster/nodes/{id}`
(`?wipe=1` default, `?force=1`), `POST /api/cluster/nodes/{id}/reveal-admin`, `PUT /api/cluster/nodes/{id}/capacity`,
`GET|PUT /api/cluster/settings` (extended), `POST /api/cluster/settings/sync`; `cluster` events on `/api/events`.

### 0.9 Security model

1. **Password handling (best-effort wipe).** The add/retry handler reads the body itself (`http.MaxBytesReader` 64 KiB into one
   pre-sized buffer, never `decodeJSON`), `json.Unmarshal`s it into a struct whose `password` field is `cluster.SecretBytes`,
   then zeroes the buffer. `SecretBytes.UnmarshalJSON` accepts only a JSON string and unquotes it with its own byte-level decoder
   (escapes incl. `\uXXXX` and surrogate pairs) into a fresh `[]byte`; errors say `请求格式不对` and never echo input. `String`,
   `GoString`, `Format`, `MarshalJSON`, `LogValue` print `[redacted]`. The only exits are `cluster.SecretString(s, fn)` (into the
   x/crypto/ssh `PasswordCallback` and keyboard-interactive answers) and `cluster.WriteSecretLine(s, w)` (the sudo password line on
   the session's stdin, from the bytes). `Wipe` zeroes and drops the slice; the provisioning goroutine owns the secret and `defer`s `Wipe`; it is wiped right
   after `verify-key` succeeds, on any failure, and on cancellation. No endpoint returns it; auth errors say `认证失败`
   (`服务器不接受密码登录` when the server offered neither method). Limits (documented): Go strings created inside `withString`
   and by x/crypto/ssh's password packet, and the HTTP server's read buffers, cannot be zeroed.
   [rev] Edge cases: `UnmarshalJSON` wipes any previous value first (a duplicate `"password"` key calls it twice) and wipes the
   partial result on a decode error; the handler `defer`s `Wipe` on the decoded struct, so a password the request does not need
   (a retry of a non-root step) is wiped before the answer; keyboard-interactive answers only one round, and only prompts that
   match `(?i)password|密码` with echo off (anything else → `服务器不接受密码登录`). The page sends the password from an input with
   `autocomplete="new-password"` that is not inside a `<form>` submit (the user field `autocomplete="off"`), and clears it after
   every response, 202 or error.
2. **Restricted key.** One ed25519 key per controller (`secrets/controller_ed25519`, OpenSSH format, 0600; `.pub`; directory 0700;
   comment `aistudio2api-controller-<controller_id>`). Installed only for `aistudio`, never for root:
   `command="/usr/local/lib/aistudio2api/cluster-ctl",restrict,port-forwarding,permitopen="127.0.0.1:<node_port>",permitlisten="127.0.0.1:1",from="<controller IP>" ssh-ed25519 … aistudio2api-controller-<id>`
   [rev] (`from=` omitted only when the user ticks "主控的公网 IP 会变", D52).
   The page shows only the public line and `SHA256:` fingerprint; no export. Boundary (README, D §12.1): the key equals arbitrary
   code execution as `aistudio` on every node (`install-bundle` installs any binary), with access to that node's cookies and proxy
   credentials, but not root. [rev] The boundary holds only because root never follows aistudio-owned paths (D49), the install
   directory cannot sit on root's `PATH` or under a non-root-owned ancestor (D50), and a pre-existing `aistudio` with groups or
   sudo rights is refused (D55). Exactly one controller's key line is kept per node (D51).
3. **Forced command.** Every session of that key runs the root-owned dispatcher; verbs and arguments come only from
   `SSH_ORIGINAL_COMMAND`, matched as a whole against `^[a-z-]+( [a-z0-9-]+)?$` before splitting (no newline, no shell
   metacharacters reach the split), then per verb; unknown verb, extra argument or regex mismatch → exit 64 and one stderr line,
   nothing executed; no `eval`, no `source` (the conf is parsed line by line with a key/value regex). Port forwarding is limited to
   `127.0.0.1:<node_port>` by `permitopen` for `-L`; a forward to `127.0.0.1:22` is "administratively prohibited". [rev] Remote
   forwarding (`-R`) is limited by `permitlisten="127.0.0.1:1"` to a privileged port sshd will not bind for a non-root user; `restrict`
   keeps PTY, agent and X11 forwarding off; an `sftp` subsystem request reaches the dispatcher as a path and exits 64. The
   dispatcher reads no environment variable except `SSH_ORIGINAL_COMMAND` (D25).
4. **Fingerprint confirmation in two steps.** Probe = key exchange only: the host-key callback records the key and returns a
   sentinel error, so no credential is ever sent (the test server counts 0 password, keyboard-interactive and public-key
   callbacks). The add request must carry `fingerprint_confirmed` equal to the probed fingerprint (and match a non-empty
   `expected_fingerprint`); the key is then pinned in `known_hosts` before the password login, and every connection, the password
   login included, is strict (D20). Probe records live 600 s in memory, one use, at most 32 at a time. [rev] The expected
   fingerprint is the normal path; without it the user must tick "无法核对指纹，接受风险" (audited). A changed key is re-pinned only
   with an expected fingerprint, a probe of the record's own address and the password (D63). Loopback and the controller's own
   addresses are refused (D62).
5. **No remote command concatenation.** Root sessions run only [rev] `bash -s` (also for the client-IP capture as the login
   user, D58), `sudo -n -- bash -c 'exit 0'`, `sudo -n bash -s`, or the password wrapper of D56 with an embedded, rendered
   script on stdin; the password never reaches bash, and no root session requests a PTY. Scripts run as `main </dev/null` (D57).
   Template variables are whitelisted by regex and single-quote escaped (`shellQuote`) through an all-string render view (§5);
   the template may use only `{{q .Field}}` actions plus exactly one `{{.Dispatcher}}` inside its quoted heredoc (parse-tree test).
   Routine operations use dispatcher verbs; credentials and file contents always travel on stdin, never in arguments. [rev]
   `write-env`/`write-node-json` errors name a line number or key, never echo stdin (which carries proxy credentials and the node
   token).
6. **Output redaction before storage.** `cluster.Redactor`: exact replacement of known secrets (password bytes, node token, node
   API key, node admin token, proxy credentials of the controller's config) and [rev] their encoded forms (D54); then
   `scheme://user:pass@` userinfo; `host:port:user:pass` pool URLs; `Authorization:`, `Proxy-Authorization:`, `X-Admin-Token:`,
   `X-Cluster-Token:` header values; `admin_token=<hex>`; any standalone 64-hex word. Applied to every step output ([rev] whole
   lines first, then cut to 1000 characters and 200 lines), every step error, every log line built from remote text, and
   node-view error texts; [rev] never before parsing (D54). The dispatcher also filters `admin_token=…` from
   `start`/`restart`/`status` output (start.sh:341-355 prints the token URL).
7. **Injection table** (SEC5) runs on both sides: inputs rejected before any dial (sshtest counters stay 0) and the same strings
   given to the dispatcher directly with bash (exit 64).
8. **Files and UI.** Secrets only in `secrets/` (0700/0600); `state.json` records hold no secret; keys in the UI show the last
   4 characters; the node token is never shown; reveal-admin is the single, audited exception (D22). [rev] That holds only with
   D60: in node mode the login-address line no longer carries the token, and node view masks `admin_token=` in forwarded bodies.
9. **Sentinel test** (`TestProvisionSentinelNeverPersisted`, commit 6): a full provisioning run with password
   [rev] `sentinel PW;$(x)'"\é<&>%-<random>` (space, `;`, `$(`, both quotes, backslash, non-ASCII, `<&>`, `%`) through five
   scenarios — root with a server that echoes stdin to stderr; one wrong password then a retry; non-root with NOPASSWD sudo;
   non-root with password sudo; [rev] non-root whose sudoers allows bash without a password but not other commands (sshtest
   sudo mode `nopasswd-bash-only`) — then a walk of the entire temp tree (controller `runtime/`, `logs/`, `.env`, the fake node
   install dir, the fake root prefix, the sshtest recordings), every captured log line, every recorded event and every HTTP
   response body: 0 occurrences of the sentinel in every D54 form, and the sshtest counter "password line executed by bash" is 0.
10. **Node listens on loopback only.** `LISTEN_ADDR=127.0.0.1:<port>` in the node `.env`; the node refuses to change it (C2 409
    `cluster_node_key_managed`); `NodeStatus.listen_loopback=false` raises the alert `listen_not_loopback` (C2's L10 on the node).
11. [rev] **Root and the node user.** Root-setup never writes below the install directory as root (D49); the install directory
    is allow-listed and its ancestors are root-owned (D50); a pre-existing `aistudio` with groups or sudo rights is refused (D55).
12. [rev] **Node view cannot run script in the controller's origin.** Content-Type allowlist, forced `attachment` on the CSV
    route, `CSP: sandbox; default-src 'none'` on node-view answers (D29).
13. [rev] **Node data is bounded and validated** before the controller stores, logs or shows it (D53).
14. [rev] **Admin cookie per process.** Node mode names its cookie `aistudio2api_admin_<node_id>` and reveal-admin opens the node
    under `<node_id>.localhost`, so the browser never sends the controller's cookie to a node (D22, D60).

### 0.10 Off-mode byte-identity plan

What C3 adds and why off cannot see it:

| C3 surface | Off mode |
|---|---|
| `CLUSTER_BROWSER*`/`CLUSTER_MEM_RESERVE_GB` keys | unset → omitted by `Config.save` (config.go:679-686); page save keeps file lines verbatim (`ClusterConfigKeys` in keep, app/admin.go:1741); `SaveClusterSettings` is only reached in controller mode |
| `/api/cluster/nodes*`, `/settings/sync`, extended `/settings` | `clusterControl` passes everything to `control` in off (cluster_admin.go:60-62) → 404 as unregistered |
| `X-Cluster-Node`, `?cluster_node=` | handled only on the controller branch of `clusterControl`; off passes through unchanged |
| `/internal/cluster/v1/node-settings` | the internal handler is mounted only on nodes (app.go:338-340) |
| fleet goroutines, SSH, files under `runtime/cluster/` | created only by `clusterControllerRuntime.startup` (controller mode) |
| renice loop, `node-settings`, report sequence numbers | node runtime only; the pool's report lists exist only when `pool.cluster != nil` |
| [rev] login-address line L54, admin cookie name (D60) | chosen only when the startup mode is node; off and controller pass `AdminCookieName: ""` and keep the C2 line; `AdminPageMiddleware` keeps its signature and body |
| web bundle | one `GET /api/cluster/summary` per page load, answered 404 as today; nothing rendered (D41). [rev] Browsers still show that 404 as a red network line in devtools; README's off-mode note says it is expected |

Layers (`offlayers.sh`, §0.5):

1. **Layers 1–2, goldens**: the six tests pass unchanged; `git diff --exit-code 85bbd87 -- internal/app/testdata` empty; never
   `-update` in a cluster tree (H §4 item 3). The only golden-adjacent change is `clusterOffConfigKeys` +4 (test code, commit 1).
2. **Layer 3, `.env` round trip**: C2's tests unchanged plus `TestClusterSettingsKeys*` (commit 1): `Default().Save` has no
   `CLUSTER_` line; a page save of a file without the keys is byte-identical (`renderEnv` comparison as S2 test 1.9); a file with
   valid and invalid key lines keeps them verbatim; env-only values are not persisted.
3. **Layer 4**: forbidden paths without `^web/` (plus `internal/app/admin.go`, `lifecycle.go`, `SettingsPanel.vue`, `start.sh`,
   `tools/`), privacy grep (plus the two documentation address ranges), `internal/cluster` stdlib-only and `fleet` import rules,
   `bash -n` on the scripts.
4. **Equivalence tests for surfaces the golden does not record** (X26; `TestClusterOffC3Surfaces`, created in commit 6 and
   extended in 7 and 8; uses `newClusterOffEnv`): in off mode each of `POST /api/cluster/nodes/probe`, `GET /api/cluster/nodes`,
   `GET /api/cluster/nodes/n-0a1b`, `POST …/provision/retry`, `POST …/restart`, `DELETE …?wipe=1`, `POST …/reveal-admin`,
   `PUT …/capacity`, `POST /api/cluster/settings/sync`, `GET /api/cluster/settings` answers exactly like
   `GET /api/cluster/does-not-exist` (status, body, headers); `/internal/cluster/v1/node-settings` (with and without a token)
   exactly like `/internal/cluster/v1/does-not-exist`; `GET /api/config`, `PUT /api/config` (same values), `POST /api/proxy/test` (body `{}`: 400 `proxy_required`,
   no network) with `X-Cluster-Node: n-0a1b` exactly like without; `GET /api/usage/records.csv?cluster_node=n-0a1b` exactly like without the
   parameter; and the temp tree has no `runtime/cluster/` afterwards.
5. **Process level**: `TestOffModeChildProcess` (C2) gains [rev] file assertions only: no `runtime/cluster/` at all, and the
   child's log has the C2 login-address line with `admin_token=` (off is unchanged). The counter `clusterFleetStarts == 0` (new,
   like `clusterRegistrarStarts`, cluster_controller.go:527-528) is asserted in the in-process
   `TestRunCommandOffNoClusterSideEffects` (cluster_mode_test.go:579): a package global of the child cannot be read by the parent
   (feasibility #7).
6. **Web**: `clusterView.test.ts` asserts that an off summary (404) yields no servers tab, no selector, no header injection, no
   `cluster_node` query, and unchanged URLs for `/api/events?delta=1` and the CSV link; [rev] `adminWire.test.ts` asserts the
   same through the real `adminEventsURL`/`usageExportURL`, and that a saved tab `servers` falls back to `logs` once the summary
   says off.
7. [rev] **Off cookie and login line**: `TestAdminCookieNameOff` (internal/api) — `AdminPageMiddleware` and
   `AdminPageMiddlewareNamed("", …)` set the same `Set-Cookie` bytes as C2, and `adminAccessMiddleware` with an empty name accepts
   the C2 cookie.

---

## 1. Commit 1 — the four capacity/nice keys and partial `PUT /api/cluster/settings`

First line: `多服务器的容量与浏览器优先级没有配置项：加 CLUSTER_BROWSERS_PER_CORE 等四个键（没写就不写进 .env），多服务器设置接口可以逐项修改`

### Fork today
- `config.ClusterSettings{Mode}` (internal/config/cluster.go:18-21); `ClusterConfigKeys = {"CLUSTER_MODE"}` (:25); `envValues` (:62-64);
  `loadClusterSettings` with `loader.field(key, true, fn)` (:78-90); `SaveClusterSettings` (:95-122) writes every cluster key from
  `settings`, `""` omitted, other keys from the file.
- `configKeys` (config.go:85-164, `CLUSTER_MODE` last :163); `Config.save` omits empty, non-kept cluster keys (:674-688);
  `saveValues` (:691); `renderEnv` (:769-781, unexported); `formatEnvValue` strips CR/LF (:1716-1729); `Config.MarshalJSON`
  `cluster_mode,omitempty` (:942), `UnmarshalJSON` (:1067).
- invalid.go: `configChecks` + `resetKey` must be paired (S2 §1 fork note).
- Page save keeps every `ClusterConfigKeys` line from the file (app/admin.go:1741) — extending the slice extends the keep list.
- `PUT /api/cluster/settings` → `handleUpdateClusterSettings` (api/cluster_admin.go:109-121, `decodeJSON` into `ClusterSettingsDTO`)
  → `updateClusterSettings` (app/cluster_switch.go:251-286; `{"mode":"off"}` writes `SaveClusterSettings(path, ClusterSettings{Mode: mode})`,
  which would drop any other cluster line).
- `GET /api/cluster/settings` → `{Mode}` (cluster_mode.go:452-454).

### Change

`internal/config/cluster.go`:

```go
type ClusterSettings struct {
	Mode string `json:"mode,omitempty"`
	// 以下四项为主控的容量参数与浏览器优先级（C3）：保存去掉首尾空白后的原文，空为没有设置（按默认值）；取值用 …Value 方法。
	// 只用 string：TestSameServiceConfigFields 的反射只支持简单种类，原文也让只改一项的保存不改动别的项（取值无效的原行照旧）
	BrowsersPerCore string `json:"browsers_per_core,omitempty"` // CLUSTER_BROWSERS_PER_CORE：1–16 的整数，默认 3
	BrowserMemGB    string `json:"browser_mem_gb,omitempty"`    // CLUSTER_BROWSER_MEM_GB：0.2–8，默认 0.9
	MemReserveGB    string `json:"mem_reserve_gb,omitempty"`    // CLUSTER_MEM_RESERVE_GB：0–64，默认 6
	BrowserNice     string `json:"browser_nice,omitempty"`      // CLUSTER_BROWSER_NICE：0–19 的整数，默认 5
}

var ClusterConfigKeys = []string{"CLUSTER_MODE", "CLUSTER_BROWSERS_PER_CORE", "CLUSTER_BROWSER_MEM_GB", "CLUSTER_MEM_RESERVE_GB", "CLUSTER_BROWSER_NICE"}

const (
	DefaultClusterBrowsersPerCore = 3
	DefaultClusterBrowserMemGB    = 0.9
	DefaultClusterMemReserveGB    = 6.0
	DefaultClusterBrowserNice     = 5
)

func (s ClusterSettings) BrowsersPerCoreValue() int     // "" or unparsable → default
func (s ClusterSettings) BrowserMemGBValue() float64
func (s ClusterSettings) MemReserveGBValue() float64
func (s ClusterSettings) BrowserNiceValue() int
// NormalizeClusterSetting 规范一个容量键的写法：去掉首尾空白，按键解析与校验范围，返回规范的原文（整数 strconv.Itoa，小数
// strconv.FormatFloat(v,'f',-1,64)）；空值表示没有设置。NaN、Inf、超出范围与整数键的小数都报错（错误只写键与范围，不写原值）
func NormalizeClusterSetting(key, value string) (string, error)
// ReadClusterSettingsFile 只读 .env 文件里的多服务器设置（不并入进程环境变量、不校验）：Mode 去空白转小写，其余为去空白的原文
func ReadClusterSettingsFile(path string) (ClusterSettings, error)
```

- `envValues` returns all five keys (empty values allowed; `save` decides).
- `loadClusterSettings`: four more `loader.field(key, true, …)` calls after `CLUSTER_MODE`; each stores the normalized text; an
  invalid value records the key with the reason below and leaves the field `""`. Reasons (D4/CFG1): from `.env`
  `<键> 必须是 1 到 16 的整数（在服务器页的“多服务器设置”里改正，或改 .env）` etc.; from the process environment the short form
  `CLUSTER_BROWSERS_PER_CORE 必须是 1 到 16 的整数` (same split as `errInvalidClusterMode`/`errInvalidClusterModeFile`, :28-32).
- `SaveClusterSettings` unchanged in signature and behaviour (D5); its doc comment adds that callers pass
  `ReadClusterSettingsFile(path)` with their changes so other cluster lines survive.

`internal/config/config.go`:
- `configKeys`: the four keys after `"CLUSTER_MODE"`, in the order above (the order of `.env`).
- `Config.MarshalJSON`/`UnmarshalJSON`: `cluster_browsers_per_core`, `cluster_browser_mem_gb`, `cluster_mem_reserve_gb`,
  `cluster_browser_nice`, all `omitempty` strings (absent → `""`).
- New, exported:

```go
// RenderEnv 按 configKeys 的顺序生成整份 .env（与 Save 相同的取值与写法），但任何值含 \r、\n 或 \x00 时报错而不是去掉
// （错误只写键名）；多服务器的键为空时不写。主控装机写节点的 .env 用它（经分发器的 write-env 从 stdin 写入），D8
func (c Config) RenderEnv() ([]byte, error)
```

`internal/config/invalid.go`: four `configChecks` entries `{keys: []string{key}, check: …}` (not fatal, not secret) and four
`resetKey` cases setting the field to `""`.

`internal/api/cluster_admin.go` (additions; C2 types unchanged):

```go
// ClusterSettingsUpdate 为 PUT /api/cluster/settings 的请求（C3 起逐项修改）：没写的字段不改
type ClusterSettingsUpdate struct {
	Mode            *string  `json:"mode,omitempty"`
	BrowsersPerCore *int     `json:"browsers_per_core,omitempty"`
	BrowserMemGB    *float64 `json:"browser_mem_gb,omitempty"`
	MemReserveGB    *float64 `json:"mem_reserve_gb,omitempty"`
	BrowserNice     *int     `json:"browser_nice,omitempty"`
}
// ClusterSettingsFull 为主控的多服务器设置（GET 与 PUT 的回答）：生效值（.env 与进程环境变量，写错的按默认值）
type ClusterSettingsFull struct {
	Mode            string   `json:"mode"`
	BrowsersPerCore int      `json:"browsers_per_core"`
	BrowserMemGB    float64  `json:"browser_mem_gb"`
	MemReserveGB    float64  `json:"mem_reserve_gb"`
	BrowserNice     int      `json:"browser_nice"`
	FromEnvironment []string `json:"from_environment"` // 由进程环境变量设置、不能在线修改的键（没有时 []）
	PublicKey       string   `json:"public_key"`       // 主控公钥行（还没生成时为空，提交 6 起填写）
	Fingerprint     string   `json:"fingerprint"`      // SHA256:…（同上）
	// [rev] ModeInvalidInFile 为 .env 里的 CLUSTER_MODE 写错了（主控因 state.json 照常运行）：页面保存时连同 mode 一起提交
	ModeInvalidInFile bool `json:"mode_invalid_in_file"`
}
// ClusterFleet 为主控服务器页的接口（C3）：ClusterAdmin 的实现另外实现它时，GET/PUT /api/cluster/settings 用下面两个方法，
// 并注册 /api/cluster/nodes* 等路由（提交 6、8 追加方法）。测试里只实现 ClusterAdmin 的替身照旧是 C2 的行为
type ClusterFleet interface {
	ClusterSettingsFull(ctx context.Context) (ClusterSettingsFull, error)
	// UpdateClusterSettingsPartial 返回 ClusterSettingsFull，关闭主控模式之后返回 ClusterSettingsDTO{Mode:"off"}（与 C2 相同）
	UpdateClusterSettingsPartial(ctx context.Context, update ClusterSettingsUpdate, meta ClusterRequestMeta) (any, error)
}
// ClusterRequestMeta 为写审计与判断明文用的请求信息（D21、D39）
type ClusterRequestMeta struct {
	From   string // RemoteAddr 的 IP
	Secure bool   // 按 Origin（没有时按 TLS 与回环来源）判断页面是 HTTPS 或本机打开（D21）
}
```

`handleClusterSettings`/`handleUpdateClusterSettings` (:96-121): when `admin.(ClusterFleet)` succeeds, GET answers
`ClusterSettingsFull` and PUT decodes `ClusterSettingsUpdate` (`decodeJSON`) and calls the partial method; otherwise C2's code
path. `clusterRequestMeta(r)` builds the meta (D21 rule, unit-tested here because commit 6 relies on it).

`internal/app/cluster_mode.go`: `clusterAdminService` implements `ClusterFleet` (the two methods). `ClusterSettingsFull` =
`config.Load(manager.configPath)` → effective values via the accessors, `from_environment` = the five keys for which
`os.LookupEnv` is non-empty after trimming, sorted.

`internal/app/cluster_switch.go`, `updateClusterSettings(update, meta)` replaces the C2 body (C2 answers kept, D6):

1. No controller → `errClusterOff` (unreachable through the wrapper).
2. None of the five fields present → 400 `invalid_config` `CLUSTER_MODE 必须是 off、controller 或 node` (C2 text).
3. `Mode` present: `NormalizeClusterMode`; `""`/invalid → the same 400; `node` → 409 `cluster_node_mode_managed`; `controller` →
   no mode change.
4. Each numeric field present: `config.NormalizeClusterSetting(key, text)` (text from the JSON number: `strconv.Itoa` /
   `FormatFloat`) → 400 `invalid_config` with that key's message; then process-environment lock → 409
   `cluster_setting_from_environment` (D7).
5. `Mode == off`: C2 checks in C2 order (environment → `nodesHoldAccounts` → `config.Load`, cluster_switch.go:269-279).
6. Nothing to write (only `{"mode":"controller"}`) → return `ClusterSettingsFull` without touching `.env` (C2 test
   cluster_switch_test.go:407-408 now expects the full object). [rev] Exception: when the file's `CLUSTER_MODE` is invalid,
   `{"mode":"controller"}` writes `CLUSTER_MODE=controller` (the user chose it).
7. `withEnvSave`: `current := config.ReadClusterSettingsFile(path)`; [rev] when `current.Mode` is not a valid mode and the update
   has no `mode` → 409 `cluster_mode_invalid_in_file` and nothing is written (`SaveClusterSettings` validates `Mode`,
   config/cluster.go:96-98, and would otherwise fail with an internal error naming the key; feasibility #11); apply the changes;
   `config.SaveClusterSettings(path, current)`. Errors pathless.
8. Logs after the write: L49 per changed numeric key (in key order), then L27 when the mode was written (C2).
9. `applyClusterConfig()` (C2 hot switch; from commit 7 the controller branch also recomputes capacity and nice).
10. Answer: `{"mode":"off"}` (`ClusterSettingsDTO`) when the mode is now off, else `ClusterSettingsFull`.

Commit 6 adds the audit entry `settings.update` here; commit 6 fills `public_key`/`fingerprint`.

### Tests

`internal/config/cluster_keys_test.go`:
1. `TestClusterSettingsKeysPosition`: the last five `configKeys` are `ClusterConfigKeys` in order; `CLUSTER_MODE` directly after
   `ADMIN_PASSWORD`.
2. `TestClusterSettingsKeysDefaults`: `Default().Cluster == ClusterSettings{}`; accessors 3, 0.9, 6, 5.
3. `TestClusterSettingsKeysLoad` (table, every bound): per core `1`, `16`, ` 4 ` → ok (`"4"`); `0`, `17`, `3.0`, `abc` → invalid;
   mem `0.2`, `8`, `0.90` → `"0.9"`; `0.19`, `8.01`, `NaN`, `Inf`, `1e3` → invalid; reserve `0`, `64`; `-1`, `64.5` → invalid; nice
   `0`, `19`; `-1`, `20`, `5.5` → invalid; empty → `""`, not invalid. Invalid rows assert `requireInvalidKey`
   (invalid_helpers_test.go:9), `Value` = raw text, the `.env` reason; the field is `""`.
4. `TestClusterSettingsKeysEnvironment`: env beats file; invalid env value → `Environment: true`, short reason.
5. `TestClusterSettingsKeysOmittedWhenUnset` (layer 3): `Default().Save` bytes contain no `CLUSTER_`; a config with only
   `BrowserNice: "7"` ends with `CLUSTER_BROWSER_NICE=7` and round-trips through `Load`.
6. `TestClusterSettingsKeysKeptOnPageSave` (layer 3): file lines `CLUSTER_BROWSER_NICE=7`, `CLUSTER_MEM_RESERVE_GB=abc`,
   `CLUSTER_BROWSERS_PER_CORE=` → `SaveKeepingUnset(path, ClusterConfigKeys, nil)` from a `Default()`-based config writes the same
   three lines (same rule as S2 test 1.8 for `CLUSTER_MODE=`).
7. `TestClusterSettingsKeysSaveIdenticalWithoutKeys` (layer 3; S2 test 1.9 pattern): for Default, fixed pool on, and every page
   field non-default, `Save` and `SaveKeepingUnset(path, ClusterConfigKeys, nil)` from a file without `CLUSTER_*` equal
   `renderEnv(keysWithout, cfg.saveValues(nil), nil)` with `keysWithout = configKeys − ClusterConfigKeys`.
8. `TestClusterSettingsKeysReadFileRaw`: raw text including invalid values; process environment ignored.
9. `TestSaveClusterSettingsKeepsOtherClusterLines` (layer 3 by name): file `CLUSTER_MODE=controller`, `CLUSTER_BROWSER_NICE=7`,
   `CLUSTER_MEM_RESERVE_GB=abc` → `ReadClusterSettingsFile` + `Mode="off"` → `SaveClusterSettings` → mode `off`, the other two lines
   byte-identical.
10. `TestRenderEnvStrict`: `Default().RenderEnv()` equals `Default().Save` bytes; a config with `ProxyAPIKey` containing `\n`,
    `\r`, or `\x00` (set in code) → error naming `PROXY_API_KEY` and not containing the value; empty cluster keys omitted;
    `Mode:"node"` written.
11. `TestClusterSettingsKeysJSONRoundTrip`; `TestClusterSettingsKeysValidateReset` (`Validate` error per key; `resetKey` clears).

`internal/api/cluster_admin_test.go` (extended): 12. `TestClusterRequestMetaSecure` (table: `Origin: https://example.com` →
secure; `http://127.0.0.1:2048`, `http://[::1]:2048`, `http://localhost:2048` → secure; `http://example.com` → not; no Origin
+ `RemoteAddr 127.0.0.1:5` → secure; no Origin + [rev] `RemoteAddr example.com:5` → not (hard rule: example.com and 127.0.0.1
only)); 13. `TestClusterSettingsFleetOptional`: a fake that does not implement `ClusterFleet` keeps C2 bytes for GET/PUT.

`internal/app/cluster_settings_test.go` (real manager in controller mode, the C2 switch harness `cluster_switch_test.go:24-120`):
14. `TestClusterSettingsGetFull`: defaults, `from_environment` `[]`, empty key fields.
15. `TestClusterSettingsPartialUpdate`: `{"browser_nice":7}` → 200 full object with 7; `.env` = old bytes plus the one line in key
    order; L49 `多服务器设置已保存 | CLUSTER_BROWSER_NICE=7`; no L27.
16. `TestClusterSettingsInvalidValues` (table) → 400 with the key's message; `.env` bytes unchanged.
17. `TestClusterSettingsFromEnvironment`: `CLUSTER_BROWSER_NICE=3` in the environment → 409; GET lists it.
18. `TestClusterSettingsC2Shapes`: `{}`, `{"mode":""}`, `{"mode":"x"}` → C2 400 text; `{"mode":"node"}` → 409; `{"mode":"off"}` →
    body `{"mode":"off"}` and L20.
19. `TestClusterSettingsModeOffKeepsKeys`: file with nice 7 → off → `CLUSTER_MODE=off` and `CLUSTER_BROWSER_NICE=7` both present.
20. `TestClusterSettingsCombined`: `{"mode":"off","browser_nice":7}` → one write; L49 then L27, then L20.
21. `TestUpdateRuntimeConfigKeepsClusterSettingsKeys` (layer 3 by name): page save keeps the four lines verbatim (valid and
    invalid); with the keys only in the process environment nothing is written.
21a. [rev] `TestClusterSettingsInvalidModeInFile`: controller running from `state.json` with `CLUSTER_MODE=bogus` in `.env` →
    GET `mode_invalid_in_file=true`; `{"browser_nice":7}` → 409 `cluster_mode_invalid_in_file`, `.env` bytes unchanged;
    `{"mode":"controller","browser_nice":7}` → both lines written, L49 and L27.
C2 expectations updated: cluster_controller_test.go:1356-1357 and cluster_switch_test.go:407-408 compare against the full object
(built in the test from the defaults).

### Mutations (overlay; each must fail the named tests, then revert)
- M1 `Load` stores the default text when unset → 5, 7, `TestClusterOffGolden` (page save writes the line).
- M2 the four keys left out of `ClusterConfigKeys` (kept in `configKeys`) → 6, 21.
- M3 the off path writes `ClusterSettings{Mode:"off"}` (C2 code) → 19.
- M4 `RenderEnv` strips instead of rejecting → 10.
- M5 no environment lock → 17.
- M6 `{}` answered 200 → 18.
- M6a [rev] the invalid-mode check removed → 21a (internal error instead of 409).

### Docs
docs/logging.md: the L27 row becomes the generalized template `多服务器设置已保存 | <键>=<值>` with both examples;
`TestClusterLogLinesDocumented` checks `clusterLogSettingsSaved("off")` and `clusterLogSettingsKeySaved("CLUSTER_BROWSER_NICE", "7")`
under that prefix. README/.env.example rows come with commit 7, where the keys take effect (H §7 rule as applied in C2).

---

## 2. Commit 2 — shared types, capacity, host metrics, process scan, secrets and redaction in `internal/cluster`

First line: `主控与节点之间还没有主机指标、节点登记与容量公式的格式：在 internal/cluster 加状态字段、节点记录、容量公式、/proc 读取与秘密类型`

### Fork today
- `NodeStatus` (proto.go:207-225) has no host/accounts/workers/report fields (comment :224); `normalize`/`MarshalJSON` (:228-242);
  `StatusRequest` (:30-33). C2's `TestNodeStatusJSON` compares exact JSON (proto_test.go:226).
- `ControllerState.Nodes map[string]json.RawMessage` (identity.go:122-134); `WriteControllerState` re-encodes (:201-209).
- File helpers `EnsureDir`, `CheckFileMode`, `WriteFileAtomic`, `ReadJSON`, `Pathless` (files.go:90-291).
- No `SecretBytes`, no redaction helper (`internal/vault/redact.go:9-20` is the `[redacted]` precedent), no `/proc` reader, no
  `statfs`, no capacity code anywhere (CM §2.7).

### Change
All files standard-library only (`syscall` for `Statfs` on Linux).

`proto.go` (every new field omitted when empty, D12):

```go
type StatusRequest struct {
	ControllerID string `json:"controller_id,omitempty"`
	ClusterProto string `json:"cluster_proto,omitempty"`
	// AckSeq 为主控已经记下的端口变化的最大序号（NodePorts.ReportSeq）：节点删掉序号不大于它的条目（D14）
	AckSeq uint64 `json:"ack_seq,omitempty"`
}
type HostStats struct {
	CPUs          int      `json:"cpus"`
	Load1         float64  `json:"load1"`
	CPUBusy       *float64 `json:"cpu_busy,omitempty"` // 0–1，两次采样之间（第一次采样时没有）
	MemTotalMB    int64    `json:"mem_total_mb"`
	MemAvailMB    int64    `json:"mem_avail_mb"`
	DiskFreeMB    int64    `json:"disk_free_mb"`       // 程序目录所在文件系统
	CamoufoxProcs int      `json:"camoufox_procs"`     // argv[0] 在 <程序目录>/runtime/camoufox/ 下的进程数
}
type AccountCounts struct{ Total, Ready, Pro, Ultra int }        // json: total, ready, pro, ultra（号池成员数，D13）
type WorkerCounts struct{ Warm, Busy, Limit int }                // json: warm, busy, limit
type PortExcluded struct { Seq uint64 `json:"seq"`; Port int `json:"port"`; At time.Time `json:"at"`; Auto bool `json:"auto,omitempty"` }
type PortAutoMove struct { Seq uint64 `json:"seq"`; Account string `json:"account"`; From int `json:"from"`; To int `json:"to"`; At time.Time `json:"at"` }
// NodePorts 追加（C3）：
//	ReportSeq   uint64         `json:"report_seq,omitempty"`
//	ExcludedNew []PortExcluded `json:"excluded_new,omitempty"`
//	AutoMoves   []PortAutoMove `json:"auto_moves,omitempty"`
// NodeStatus 追加（C3）：
//	Host           *HostStats     `json:"host,omitempty"`
//	Accounts       *AccountCounts `json:"accounts,omitempty"`
//	Workers        *WorkerCounts  `json:"workers,omitempty"`
//	Inflight       *int           `json:"inflight,omitempty"`
//	BrowserNice    *int           `json:"browser_nice,omitempty"`    // 已应用的浏览器 nice（还没收到 node-settings 时没有）
//	ListenLoopback *bool          `json:"listen_loopback,omitempty"` // 管理监听是否在回环地址
type NodeSettings struct { BrowserNice *int `json:"browser_nice,omitempty"` } // Validate：至少一项；0–19
type NodeSettingsResult struct { Applied bool `json:"applied"`; BrowserNice *int `json:"browser_nice,omitempty"` }
```

The comment at :224 becomes `models（C4）以后追加；C3 的字段都在没有值时省略，与 C2 的编码相同`.

`nodes.go`: `NodeRecord` (D15; JSON in §0.8 files; `State` ∈ `provisioning|provision_failed|ready|deleting`; no secret),
`NodeSecrets{Version, NodeToken, APIKey, AdminToken}` with `String`/`Format`/`MarshalText`-free `GoString` printing `[redacted]`
(the JSON file is written with an explicit encoder, never `%v`), `(ControllerState) NodeRecords() (map[string]NodeRecord, error)`,
`(*ControllerState) SetNodeRecord(id, NodeRecord) error`, `DeleteNodeRecord(id)`, `NewNodeID() (string, error)` (`n-` + 8 hex),
validators returning field-naming errors that never echo the value: `ValidateNodeHost` (IP literal, or hostname labels
`[A-Za-z0-9-]{1,63}` up to 253 bytes), `ValidateSSHPort` (1–65535), `ValidateLoginUser` (`^[a-z_][a-z0-9_-]{0,31}$`),
[rev] `ValidateInstallDir` (allow-list of D50: under `/opt/`, `/srv/`, `/data/` or `/www/wwwroot/`, components
`[A-Za-z0-9._-]+`, no `.`/`..`/empty component, ≤ 200 bytes), `ValidateNodeName` (D15), `NormalizeFingerprint` (trim, optional
`SHA256:` prefix, strip `=` padding, `^SHA256:[A-Za-z0-9+/]{43}$`). [rev] `NodeRecord` gains `ControllerIP`, `KeyInstalled`,
`RestrictFrom`, `FingerprintVerified` (§0.8).

[rev] `status.go` also gets `ValidateNodeStatusStrings(*NodeStatus) []string` (D53: proto, revision, sha256, inert reason);
the controller drops invalid fields before use and raises `node_bad_status`.

`secret.go` (§0.9 item 1): `SecretBytes{b []byte}`, `UnmarshalJSON`, `Wipe`, `Empty`, `String`/`GoString`/`Format`/
`MarshalJSON`/`LogValue` → `[redacted]`, unexported `withString(func(string) error) error` and `writeLine(io.Writer) error` exposed
to `fleet` through two exported functions documented "只给 fleet 的认证回调与 sudo 用": `SecretString(s *SecretBytes, fn)` and
`WriteSecretLine(s *SecretBytes, w)`; `ZeroBytes(b []byte)` for request buffers.

`redact.go` (§0.9 item 6): `Redactor` with `AddSecret(*SecretBytes)` (reference, no copy), `AddText(string)` (tokens, keys,
credentials), `Redact([]byte) string`, `RedactString(string) string`; rules applied in the §0.9 order; replacement text `[已打码]`.
[rev] Every known secret is matched in the D54 forms (raw, `QueryEscape`, `PathEscape`, JSON-escaped with and without HTML
escaping, shell single-quoted, base64 std/URL); `LineWriter` (an `io.Writer` that assembles whole lines with a carry of
`maxSecretLen − 1` bytes, redacts each complete line, then hands it to the ring that cuts at 1000 characters).

[rev] `SecretBytes.UnmarshalJSON` wipes the previous value before decoding and the partial value on error (§0.9 item 1).

`capacity.go`: `HostFacts{CPUs int; MemTotalGB float64}`, `CapacityParams{PerCore int; PerBrowserGB, ReserveGB float64}`,
`Capacity(h, p) int` = `max(0, min(CPUs·PerCore, ⌊(MemTotalGB·0.85 − ReserveGB)/PerBrowserGB⌋))`; `PartitionLimits{Active bool;
Warm, Max int}`, `WorkerLimits{Normal, Ultra, Pro, Extra PartitionLimits; StartupConcurrency int}`, `PeakSum()`,
`ScaleLimits(base WorkerLimits, capacity int) (WorkerLimits, bool /*tooSmall*/)` per D34.

`status.go`: `const SuspectFailures = 3; LostAfter = 90 * time.Second; RecoverSuccesses = 2`; `NodeStateInput{Previous, Record
string; Connected, HostKeyChanged bool; KeepaliveFailures, StatusFailures, Successes int; LastSuccess, Now time.Time; Status
*NodeStatus; HoldsAccounts bool}` [rev] plus `KeyRefused, Restarting bool`; `DeriveNodeState(NodeStateInput) string` per §0.8
(hysteresis: from `suspect`/`lost`, a status-derived healthy state needs `Successes ≥ 2`); [rev] `BootInstant(s *NodeStatus)
time.Time` (= `s.Time − s.BootMS`) and `Restarted(prev, cur time.Time) bool` (> 2 s forward, D61).

`hoststat.go` / `hoststat_linux.go` / `hoststat_other.go`: `CPUSample{Total, Idle uint64}`; `parseProcStat`, `parseLoadAvg`,
`parseMemInfo` (pure, every OS); Linux `ReadHostStats(dir string, camoufoxDirs []string, prev *CPUSample) (HostStats, CPUSample,
error)` (`/proc/stat` first line, idle = idle + iowait; `/proc/loadavg`; `MemTotal`, `MemAvailable`; `syscall.Statfs(dir)` Bavail ×
Bsize; Camoufox count via procscan); other OS: `CPUs = runtime.NumCPU()`, the rest zero, no error. [rev] `CPUBusy` is absent when
there is no previous sample or Δtotal = 0 (two reads in the same tick).

`procscan.go` / `procscan_linux.go` / `procscan_other.go`: `ProcInfo{PID, PPID int; Argv0 string}`; Linux `ScanProcs(procRoot
string) ([]ProcInfo, error)` (`stat` field 4 for PPID, parsed after the last `)`; `cmdline` up to the first NUL; vanished
processes skipped); pure `CamoufoxDescendants(procs, root int, dirs []string) []int` (BFS over children of `root`, keep those
whose `Argv0` has one of the `dirs` + `/` as prefix, cleaned and symlink-resolved like start.sh's `APP_DIR_P`);
`CountCamoufox(procs, dirs) int`; `ThreadIDs(procRoot, pid)`, `ThreadNice(procRoot, pid, tid)` (`task/<tid>/stat` field 19).

`doc.go`: the package comment states the standard-library rule and that controller-side SSH and provisioning live in
`internal/cluster/fleet`.

### Tests
- `proto_test.go`: C2 tests unchanged (`TestNodeStatusJSON` still exact); `TestNodeStatusC3FieldsOmitted` (zero values → the C2
  bytes); `TestNodeStatusC3JSON` (every new field, exact key names as §0.8 / P App. A); `TestStatusRequestAckSeq`;
  `TestNodeSettingsValidate` (absent, −1, 20, 0, 19).
- `nodes_test.go`: `TestNodeRecordRoundTrip` (through `SetNodeRecord` → `WriteControllerState` → `ReadControllerState` →
  `NodeRecords`); `TestNodeInputValidation` — the injection table of SEC5: install dir with `;`, `$(`, backtick, `..`, newline,
  space, `/`, `/etc/x`, the root home built at run time, 201 bytes; name with quotes, `|`, space, 33 runes; user `Root`, `a b`;
  host `node1.example.com` ok, `a..b`, `-x`, 254 bytes; port 0/65536; fingerprint with a newline, without prefix (normalized),
  with padding (normalized), 42 characters — every error text is checked not to contain the input; [rev] install dir rows of
  D50: `/opt/aistudio2api`, `/srv/a/b`, `/www/wwwroot/x` ok; `/usr/local/sbin`, `/usr/local/bin`, `/usr/local/lib/aistudio2api`,
  `/tmp/x`, `/var/tmp/x`, `/dev/shm/x`, `/var/spool/x`, `/home/` + "ubuntu" + `/x` (built at run time), `/opt` alone, `/opt/./x`
  → refused; `TestNewNodeID` (regex, 100 unique); `TestNodeSecretsNeverFormatted` (`%v`, `%+v`, `%#v`, `fmt.Sprint`, slog →
  `[redacted]`).
- `secret_test.go`: `TestSecretBytesUnmarshal` (plain, `\"`, `\\`, `\/`, `\b\f\n\r\t`, `é`, surrogate pair `😀`,
  lone surrogate → error, number/null/object → error, error text never containing input); `TestSecretBytesNeverPrinted`
  (`fmt` verbs, `json.Marshal` of a struct holding it, slog JSON handler); `TestSecretBytesWipe` (keeps a reference to the backing
  array before `Wipe` and checks it is all zero); `TestZeroBytes`; [rev] `TestSecretBytesDuplicateKey` (`{"password":"a","password":"b"}`
  → the first backing array is zero after decode); `TestSecretBytesWipeOnError` (truncated escape → partial bytes zero).
- `redact_test.go`: one row per rule; URL-encoded and path-encoded password; longest-first for overlapping secrets; a password
  that is a substring of a hostname is still replaced (documented: exact replacement wins); idempotent; leaves `SHA256:` base64
  fingerprints and 12-hex short digests alone; 64-hex word replaced; [rev] the D54 forms for a secret containing a space, `'`,
  `"`, `\`, `<&>`, `$`, `%` and `é`; `TestLineWriterSplitWrites` (the secret written one byte per `Write`, and straddling the
  1000-character cut) → never present.
- [rev] `status_test.go` also: `TestValidateNodeStatusStrings` (proto `1.0` ok, `1.0\n|x` refused; revision with `|`; sha of 63
  characters; unknown inert reason → `未知`); `TestRestarted` (boot instant moved 3 s → true; raw `boot_ms` larger but instant
  moved → true; same instant ± 1 s jitter → false).
- `capacity_test.go`: `TestCapacityExamples` (32 cores/125 GB → 96; 16/64 → 48; 8/32 → 23; P:963) and edge cases (8 GB → 0, 0
  cores → 0); `TestScaleLimitsTable` (controller defaults 5/10 + 2/5 Ultra, Pro off, Extra off, C = 48 → peak 44 with the ratios;
  C = 5 → too small; Pro on; Extra on with WARM 0); `TestScaleLimitsProperties` (seeded `math/rand/v2` 10 000 cases: peak sum ==
  C−4 when feasible, MAX ≥ WARM ≥ floor, inactive partitions untouched, startup concurrency in [1, WARM normal]).
- `status_test.go`: `TestDeriveNodeState` (table covering every row of §0.8 and every transition: connecting → ready; ready →
  suspect at the 3rd failure, not the 2nd; suspect → lost at 90 s; lost → ready only at the 2nd success; host key changed wins
  over connection facts; record states win over everything; claimed → running).
- `hoststat_test.go`: parsers on fixtures (two `/proc/stat` samples → busy 0.25; [rev] identical samples → `CPUBusy` nil;
  missing `MemAvailable` → error); Linux: `ReadHostStats(t.TempDir(), …)` plausible (`CPUs == runtime.NumCPU()`,
  `MemTotalMB > 0`, `DiskFreeMB > 0`).
- [rev] Real-process tests (procscan, renice) skip with a message when exec from `t.TempDir()` fails with `EACCES` (`noexec`
  TMPDIR).
- `procscan_linux_test.go`: fake `/proc` tree in `t.TempDir()` (pid 10 self → 11 camoufox-bin → 12, 13 content; 14 orphan
  camoufox; 15 plain sleep child) → descendants {11, 12, 13}; `ThreadIDs` lists `task/`; real processes: a copy of `/bin/sh` at
  `<tmp>/runtime/camoufox/camoufox-bin` started as child and grandchild (`"$0" -c 'sleep 60; :'` so the shell does not `exec`)
  plus a double-forked orphan and a plain `sleep` → only child and grandchild found; skip when `/bin/sh` or `/proc` is absent.

### Mutations
- M7 `ScaleLimits` floors without largest-remainder → `TestScaleLimitsProperties` (sum).
- M8 `DeriveNodeState` recovers after 1 success → `TestDeriveNodeState` (hysteresis rows).
- M9 `Redactor` without URL-encoded forms → `redact_test.go` encoded rows.
- M10 `CamoufoxDescendants` keeps only direct children → `procscan_linux_test.go` grandchild rows.
- M11 `SecretBytes.Format` removed → `TestSecretBytesNeverPrinted`.
- M12 `ack_seq` without `omitempty` → `TestNodeStatusC3FieldsOmitted`/C2 `TestStatusRequest…` bytes.
- M12a [rev] `LineWriter` redacts per `Write` instead of per line → `TestLineWriterSplitWrites`.
- M12b [rev] `ValidateInstallDir` back to a deny-list → install-dir rows (`/usr/local/sbin`).
- M12c [rev] `UnmarshalJSON` does not wipe the previous value → `TestSecretBytesDuplicateKey`.

### Docs
None (no behaviour yet).

---

## 3. Commit 3 — node side: status fields, port-report acknowledgement, `node-settings`, renice

First line: `节点不报主机指标与账户计数、也收不到浏览器优先级：状态加这些字段与端口变化的确认收到，加 node-settings 接口，每 30 秒给本目录的 Camoufox 调低优先级`

### Fork today
- `nodeStatus` (cluster_claim.go:332-360) builds C2's fields; does not take `node.mu`.
- `clusterNodeRuntime` (cluster_node.go:83-116); `startNode` (:346-354: L1, L10, pruning) — the hook for long-running node loops.
- `takeClusterPortReport` (proxy_pool_cluster.go:339-355) is take-and-clear and used only by C1 tests; `clusterPortCounts` (:357)
  is the non-draining read used by status; C2's `TestNodeStatus` asserts that status does not take pending port changes
  (cluster_claim_test.go:1467-1469).
- `ClusterInternalHandler` (api/cluster_internal.go:39-76): loopback → token → `status` GET/POST, `claim`; else 404.
- `manager.Status(ctx)` (lifecycle.go:593) → `AdminStatus` (`Accounts`, `ProAccounts`, `UltraAccounts`, worker partitions,
  `ActiveRequests`; api/admin.go:41-103, :379-391, :591-602).

### Change
`internal/app/cluster_node_settings.go`:

```go
// clusterNodeRuntime 追加（cluster_node.go）：
//	nice     atomic.Int32          // 已应用的浏览器 nice：-1 为还没收到 node-settings（状态里不写）
//	niceKick chan struct{}         // 容量 1：收到新值时立即扫一遍
//	cpu      clusterCPUSampler     // 两次 /proc/stat 采样之间的 CPU 占用
//	camoufoxDirs []string          // <程序目录>/runtime/camoufox（CAMOUFOX_PATH 设了时另加它的目录），见 D11
// proxy_pool_cluster.go 追加（D14）：clusterExcludedPort、clusterAutoMove 加 Seq；proxyPoolCluster 加 reportSeq
// clusterPortReportView 与 clusterPortCounts 相同，另带新停用的端口、自动换的搬动（各自带序号）与最大序号；不清空。方法对 nil 安全
func (pool *proxyPool) clusterPortReportView() (report clusterPortReport, seq uint64)
// ackClusterPortReport 删掉序号不大于 seq 的端口变化（主控已记下）
func (pool *proxyPool) ackClusterPortReport(seq uint64)
// ClusterNodeSettings 为节点内部接口 node-settings：校验 0–19，记下并立即扫一遍；值变了写 L50
func (service clusterNodeService) ClusterNodeSettings(ctx context.Context, settings cluster.NodeSettings) (cluster.NodeSettingsResult, error)
```

`nodeStatus` additions, in this order, after the C2 fields (status still never takes `node.mu`):
1. `probe.AckSeq > 0` → `manager.proxyPool.ackClusterPortReport(probe.AckSeq)` first; then `clusterPortReportView()` replaces the
   `clusterPortCounts()` call: `Owned`/`Releasing`/`Counts` as before, plus `Ports.ExcludedNew`, `Ports.AutoMoves`, `Ports.ReportSeq`
   (only when non-empty/non-zero).
2. `Host`: `cluster.ReadHostStats(<dir of .env>, node.camoufoxDirs, prev)` through `node.cpu` (keeps the previous sample; `CPUBusy`
   only when the previous sample is ≥ 1 s old by `node.now`); on error `Host` is absent.
3. `Accounts`, `Workers`, `Inflight` from `manager.Status(ctx)` (D13); on error absent. `Workers.Limit` from the current
   generation's config (peak sum).
4. `BrowserNice` when `node.nice ≥ 0`; `ListenLoopback = loopbackListenAddr(manager.activeManagement.ListenAddr)`.

`internal/api/cluster_internal.go`: optional interface

```go
// ClusterNodeSettingsService 为节点内部接口 node-settings（C3）：ClusterNodeService 的实现另外实现它时才有这个路由
type ClusterNodeSettingsService interface {
	ClusterNodeSettings(ctx context.Context, settings cluster.NodeSettings) (cluster.NodeSettingsResult, error)
}
```

and the route `POST /internal/cluster/v1/node-settings` (64 KiB, `readClusterInternalBody`, not optional) after the token check;
when the service does not implement it the path stays 404 `not_found`. `GET node-settings` → 404 (method mismatch, as C2).

Renice (`cluster_renice_linux.go`; `cluster_renice_other.go` = no-op functions):

```go
// reniceLoop 每 30 秒（收到新值时立即）把本进程的 Camoufox 子孙进程的每个线程的 nice 调到 node.nice（只调高；-1 时什么也不做）
func (node *clusterNodeRuntime) reniceLoop(ctx context.Context)
// reniceOnce 扫一遍：cluster.ScanProcs("/proc") → CamoufoxDescendants(os.Getpid(), camoufoxDirs) → 每个线程 ThreadNice < 目标时
// syscall.Setpriority(syscall.PRIO_PROCESS, tid, 目标)。返回调整的线程数与失败（数目与第一个错误）
func (node *clusterNodeRuntime) reniceOnce(target int) (changed int, failed int, firstErr error)
```

`startNode` starts `reniceLoop` (with `lifecycle`) for every node state; the loop is idle until a value arrives. Failures write
L51 once per distinct error text per process. Tests replace `/proc` root and the setter through two fields (`procRoot`,
`setpriority`) set only in tests.

[rev] Node-mode admin login (D60):
- `internal/api`: `Config.AdminCookieName string` (empty = `AdminTokenCookie`); `hasAdminToken(r, token, name)` and
  `adminAccessMiddleware(password, token, name, next)` read that cookie (router.go:150 passes `config.AdminCookieName`);
  `AdminPageMiddlewareNamed(name, password, token, next)` sets it; `AdminPageMiddleware(password, token, next)` keeps its signature
  and calls the named variant with `""`.
- `internal/app/app.go`: when the startup cluster mode is node and the identity is valid, `api.Config.AdminCookieName =
  "aistudio2api_admin_" + nodeID` and :341 uses `AdminPageMiddlewareNamed`; the login line :279 is replaced by L54 (no URL, no
  token). With an invalid identity (permanent inert) the name stays the C2 one and L54 is still used. Off and controller: the C2
  name and line.

### Tests
`cluster_node_settings_test.go` (hand-built node manager as in C2's claim tests):
1. `TestNodeStatusHostFields` (Linux): present, plausible; `cpu_busy` absent in the first status, present in a second one ≥ 1 s
   later on the injected clock.
2. `TestNodeStatusAccountsWorkers`: fake admin `Status` (accounts 3/2, Pro 1, Ultra 1, partitions warm/occupied) → fields; peak
   sum with `PRO_POOL=false` excludes Pro; inert real generation → zeros.
3. `TestNodeStatusListenLoopback`: `127.0.0.1:2048` → true, `0.0.0.0:2048` → false.
4. `TestNodeStatusPortReportsAck`: cluster ports set, `noteClusterExcludedLocked` and `noteClusterAutoMoveLocked` called → status
   returns seq 1 and 2, `report_seq` 2; again without ack → same (and C2's `takeClusterPortReport` check still sees them); `ack_seq=1`
   → only seq 2; `ack_seq=2` → none; new events get 3…; cap 1024 drops the oldest; off pool (`cluster == nil`) → empty view, ack is a
   no-op.
5. `TestNodeStatusC2Fields`: the C2 fields are byte-identical to `clusterPortCounts()`-based values (owned/releasing/counts).
6. `TestNodeSettingsRoute`: wrong token 401 before body parse; `browser_nice` 20 → 400; 7 → 200 `{"applied":true,"browser_nice":7}`,
   L50 once; same value again → no second L50; status echoes 7; off/controller managers do not register the route (C2 handler is
   nil there).
`cluster_renice_linux_test.go` (Linux):
7. `TestReniceOnceRealTree`: child and grandchild copies of `/bin/sh` under `<tmp>/runtime/camoufox/` (procscan pattern) plus a
   non-Camoufox child and a double-forked orphan → after `reniceOnce(7)` the two Camoufox processes have nice 7 in every
   `/proc/<pid>/task/*/stat`, the others unchanged; a second pass changes 0; target 3 after 7 → nothing lowered.
8. `TestReniceAllThreads` (fake `/proc`, fake setter): a process with 3 tasks at nice 0, 0, 9 → the setter is called for the two
   at 0 only.
9. `TestReniceLoopKickAndTick` (synctest; fake setter and fake proc root created inside the bubble): no calls before a value;
   kick → one pass at once; then one pass per 30 s; context cancel ends the loop.
10. `TestReniceFailureLoggedOnce`: setter returns `EPERM` twice → one L51 with `进程=1`.
10a. [rev] `TestNodeLoginLineWithoutToken` (node-mode manager started through `runWithOptions` on 127.0.0.1): the request log
    and the published events contain L54 and no `admin_token=`; the token from `.admin-token` appears nowhere in `logs/`.
10b. [rev] `TestNodeAdminCookieName`: node mode → `GET /?admin_token=<令牌>` sets `aistudio2api_admin_<node_id>`; a request with
    only the C2 cookie name gets 401 on `/api/status`; `TestAdminCookieNameOff` (§0.10 item 7) for off and controller.

### Mutations
- M13 status uses `takeClusterPortReport` (take-and-clear) → 4 and C2's `TestNodeStatus`.
- M14 renice only the thread whose TID equals the PID → 8 (test 7 cannot see it: `sh` and `sleep` are single-threaded).
- M15 renice lowers nice → 7 (target 3 row).
- M16 `node-settings` route registered on the controller → 6.
- M16a [rev] node mode keeps the C2 login line → 10a.
- M16b [rev] the named cookie also set in off mode → `TestAdminCookieNameOff`.

### Docs
docs/logging.md rows L50, L51 (with the 30 s loop and the "only raises" rule), [rev] L54 (node mode replaces the login line). `TestClusterLogLinesDocumented` gains them and the
missing assertion from H §4 item 6: the number of template rows in the "## 多服务器" section equals the number of distinct
templates the test checks (C2 formatters, C1 captured lines, C3 formatters); a stale or extra row fails it. The test's comment
lists which lines it covers, like C2's (cluster_docs_test.go:40-44).

---

## 4. Commit 4 — SSH layer and the dispatcher (`internal/cluster/fleet`)

First line: `主控还连不上节点：加 SSH 通道（主控密钥、指纹两步确认与 known_hosts、控制连接与 API 连接池、保活）与分发器 cluster-ctl`

### Fork today
- `golang.org/x/crypto v0.55.0 // indirect` (go.mod:39); nothing imports `x/crypto/ssh`; module cache has `ssh/knownhosts`. Probe (CM
  §1): `ssh.MarshalPrivateKey`, `NewSignerFromKey`, `FingerprintSHA256`, `knownhosts.Normalize` build offline with go.sum unchanged;
  `knownhosts.Normalize("<ip>:22")` drops `:22`.
- File helpers in `internal/cluster/files.go` (EnsureDir :181, CheckFileMode :226, WriteFileAtomic :246, Pathless :90).
- Through an SSH `direct-tcpip` channel sshd connects from 127.0.0.1, so the node's internal API loopback check passes
  (api/cluster_internal.go:46-50).
- start.sh verbs the dispatcher wraps: `start stop restart enable disable disk clean-cache` (start.sh:1700-1729); `admin_hint`
  prints the token URL (:341-355); `check_camoufox_deps` (:286-309); Camoufox processes are identified by the cmdline prefix
  `$APP_DIR/runtime/camoufox/` (:276); `run/watchdog.conf` and `LAUNCH_ENV_KEYS` (:63, :73-74); `PID_FILE=run/aistudio2api.pid` (:45).

### Change
go.mod: D3.

`fleet/doc.go`: package comment — controller side only; never imported by node code paths; never logs secrets; every error
pathless.

`fleet/keys.go`:

```go
const ControllerKeyFile = "controller_ed25519" // 与 .pub 一起在 runtime/cluster/secrets/
type ControllerKey struct {
	Signer         ssh.Signer
	AuthorizedLine string // "ssh-ed25519 AAAA… aistudio2api-controller-<主控 ID>"
	Fingerprint    string // SHA256:…
}
// LoadControllerKey 读主控密钥；create 为真且没有时生成（ed25519，crypto/rand；ssh.MarshalPrivateKey 带注释 → PEM，0600；
// .pub 0600；目录 0700）。权限过宽时改回并返回 C1 的提示（notes）。create 为假且没有时返回 nil、不建目录
func LoadControllerKey(secretsDir, controllerID string, create bool) (key *ControllerKey, created bool, notes []string, err error)
func KeyComment(controllerID string) string                    // aistudio2api-controller-<id>
// [rev] fromIP 为空时不写 from=（用户勾选“主控的公网 IP 会变”，D52）；permitlisten="127.0.0.1:1" 总是写
func RestrictedKeyLine(key *ControllerKey, nodePort int, fromIP string) string // §0.9 item 2
// [rev] ReadControllerPublic 只读公钥与指纹（GET 设置用）：不建目录、不改权限（feasibility #17）
func ReadControllerPublic(secretsDir string) (line, fingerprint string, ok bool, err error)
```

`fleet/hostkey.go`:

```go
type Dialer interface { DialContext(ctx context.Context, network, addr string) (net.Conn, error) } // net.Dialer；[rev] 气泡里的测试注入 sshtest.Pipe（不能用 net.Pipe，§0.4）
type HostKeyProbe struct { Addr, KeyType, Fingerprint string; Key ssh.PublicKey }
// ProbeHostKey 只做密钥交换（D19 的算法顺序；ClientConfig 没有任何认证方法；HostKeyCallback 记下密钥后返回哨兵错误）
func ProbeHostKey(ctx context.Context, dialer Dialer, addr string, timeout time.Duration) (HostKeyProbe, error)
func HostKeyAlgorithmsFor(keyType string) []string
var ErrHostKeyChanged = errors.New("主机密钥与登记的不同")
var ErrHostKeyUnknown = errors.New("主机密钥没有登记")
type KnownHosts struct { /* path, mu */ }
func OpenKnownHosts(path string) *KnownHosts
func (k *KnownHosts) Pin(addr string, key ssh.PublicKey) error   // 去掉这台的旧行，追加 knownhosts.Line，原子写 0600
func (k *KnownHosts) Remove(addr string) error
func (k *KnownHosts) Lookup(addr string, key ssh.PublicKey) (known, changed bool, err error)
func (k *KnownHosts) Callback() (ssh.HostKeyCallback, error)    // knownhosts.New；KeyError 有 Want → ErrHostKeyChanged，没有 → ErrHostKeyUnknown
```

`fleet/sshconn.go`:

```go
type ConnOptions struct {
	Addr              string
	User              string              // 日常连接固定为 aistudio
	Signer            ssh.Signer
	HostKeys          ssh.HostKeyCallback // 严格（KnownHosts.Callback）
	HostKeyAlgorithms []string            // HostKeyAlgorithmsFor(登记的类型)
	NodePort          int                 // permitopen 的目标 127.0.0.1:<端口>
	PoolMin, PoolMax  int                 // 2、8
	PerConnChannels   int                 // 400
	KeepaliveInterval time.Duration       // 10s（等回应的上限同为 10s）
	SuspectAfter      int                 // 3
	IdleClose         time.Duration       // 60s：保活失败且这么久没有字节流动才关闭重连
	Dialer            Dialer
	Events            func(ConnEvent)     // suspect、recovered、control_closed、reconnected、host_key_changed
}
type NodeConn struct{ /* control *ssh.Client, pool []*pooledConn, counters, maintainer */ }
func Dial(ctx context.Context, opts ConnOptions) (*NodeConn, error) // 控制连接先建好（严格比对主机密钥）；连接池逐条建（sshd MaxStartups）
func (c *NodeConn) Transport() *http.Transport
func (c *NodeConn) Exec(ctx context.Context, verb Verb, args []string, stdin io.Reader, stdout, stderr io.Writer) (exit int, err error)
func (c *NodeConn) KeepaliveRTT(ctx context.Context, n int) (time.Duration, error) // n 次往返的中位数
func (c *NodeConn) Health() ConnHealth // {Connected bool; Suspect bool; KeepaliveFailures int; PoolSize int; InFlight int}
func (c *NodeConn) Close() error
```

- Keepalive (per connection), [rev] single flight (D59): every 10 s tick, if the previous request is still outstanding, count
  one failure and send nothing; else `SendRequest("keepalive@openssh.com", true, nil)` in one goroutine and wait ≤ 10 s (a
  timeout counts one failure and leaves the request outstanding). Any reply, `ok=false` included (OpenSSH answers
  `REQUEST_FAILURE`), is alive and resets the count. At most one keepalive goroutine per connection exists at any time (a test
  hook counts them). The control connection's consecutive failures drive `Suspect` (≥ 3) and the `suspect`/`recovered` events.
  A connection is closed and redialled only when its keepalive has failed ≥ 3 times **and** its byte-counting `net.Conn`
  wrapper saw no byte in either direction for 60 s (a long upload never triggers a disconnect, SSH2).
- Pool: `Transport().DialContext` picks the pooled connection with the fewest in-flight channels; when all have ≥ 400 and the pool
  is below 8, one more connection is opened (one opener at a time; others use the least loaded meanwhile). In-flight count: +1 on a
  successful `client.Dial("tcp", "127.0.0.1:<NodePort>")`, −1 when the returned `net.Conn` closes. Transport: HTTP/1.1 only
  (`TLSNextProto` empty map, `ForceAttemptHTTP2` false), `MaxIdleConnsPerHost` 256, `IdleConnTimeout` 90 s, no proxy.
- Reconnect: a maintainer goroutine keeps the control connection and ≥ `PoolMin` pool connections; backoff 1, 2, 4 … 30 s;
  every redial is strict; `ErrHostKeyChanged` stops redialling and emits `host_key_changed` (D20: recovery is a re-confirmation).
- `Exec`: `CommandLine(verb, args)` (validated) → new session on the control connection (never a PTY) → `session.Run(line)`;
  stdout/stderr streamed to the caller's writers; exit status from `*ssh.ExitError`; context cancel → `session.Signal(KILL)` +
  close, [rev] except for `start`/`stop`/`restart`, where cancel only closes the session (start.sh runs in its own session on
  the node and finishes, D25). [rev] `ExecCapture(ctx, verb, args, stdin, limit)` reads stdout through `io.LimitReader(limit+1)`
  for parsed verbs (64 KiB; more → error category `dispatcher`, D53).

`fleet/ctl.go`:

```go
type Verb string
const ( VerbStatus Verb = "status"; VerbStart = "start"; VerbStop = "stop"; VerbRestart = "restart"; VerbEnable = "enable"
	VerbDisable = "disable"; VerbDisk = "disk"; VerbCleanCache = "clean-cache"; VerbInstallBundle = "install-bundle"
	VerbRollback = "rollback"; VerbWriteEnv = "write-env"; VerbWriteNodeJSON = "write-node-json"; VerbWriteLaunchEnv = "write-launch-env"
	VerbReadAdminToken = "read-admin-token"; VerbCheckDeps = "check-deps"; VerbWipe = "wipe"; VerbRevokeSelf = "revoke-self" )
// ValidateArgs 与分发器同一套规则（附录 A）：install-bundle 一个参数 ^[0-9a-f]{64}$，revoke-self 一个参数 ^c-[0-9a-f]{16}$，其余没有参数
func ValidateArgs(verb Verb, args []string) error
func CommandLine(verb Verb, args []string) (string, error)
const ( ExitUsage = 64; ExitData = 65; ExitPrecondition = 66; ExitInternal = 70; ExitWrongUser = 77 )
const CtlVersion = 1
type CtlStatus struct { CtlVersion int; PID *int; Alive, Starting, Health, NodeJSON bool; BinarySHA256 string; CamoufoxProcs int }
type CheckDeps struct { Missing, VersionsMissing []string; Camoufox map[string]string; FontsHash string; FontPackages, GLPackages, Locales []string }
func ParseCtlStatus(out []byte) (CtlStatus, error)
func ParseCheckDeps(out []byte) (CheckDeps, error)
```

`fleet/scripts.go`: `//go:embed ctlscript/cluster-ctl.sh` (`DispatcherScript []byte`); commit 5 adds the other scripts.

`fleet/ctlscript/cluster-ctl.sh`: behaviour in Appendix A.

`fleet/sshtest/server.go` (test helper; not imported by production code; compiles everywhere; tests that exec bash skip where bash
is absent):

```go
type User struct {
	Password      string                                      // 密码与键盘交互都认它；空为不允许
	AuthorizedKey ssh.PublicKey                               // 公钥登录：会话一律交给 Forced
	Sudo          string                                      // "" 不能 sudo，"nopasswd"，"password"
}
type Options struct {
	HostKeys       []ssh.Signer                                // 默认一把 ed25519；可以再加 rsa
	Users          map[string]User
	Forced         func(s *Session, original string) int       // 公钥会话（如用 bash 跑真实分发器，设好 SSH_ORIGINAL_COMMAND）
	Shell          func(s *Session, command string) int        // 密码会话的 exec（root：bash -s；非 root：模拟 sudo）
	ForwardTarget  string                                      // direct-tcpip 只放行这一个 host:port，其余 Prohibited
	EchoStdinToStderr bool                                     // 把会话的 stdin 原样写进 stderr（哨兵测试）
	IgnoreKeepalive   atomic.Bool                              // 不回应 keepalive（保活测试）
	// [rev] OriginalAddr 为会话里 SSH_CONNECTION 的第一段（默认 127.0.0.1；测试客户端 IP 的捕获）
	OriginalAddr   string
}
type Server struct { Addr string; Counters struct{ None, Password, Keyboard, PublicKey, PtyReq, PasswordLineExecuted atomic.Int64 }; Commands []string /* 收到的 exec */ … }
func Start(t testing.TB, opts Options) *Server // 127.0.0.1:0，t.Cleanup 关闭
func (s *Server) ServeConn(conn net.Conn)        // [rev] synctest 里经 Pipe
func (s *Server) RotateHostKey()
func (s *Server) DropConnections()
// [rev] Pipe 返回一对带缓冲的内存连接（每个方向 64 KiB，用气泡里建的通道实现，阻塞在通道上对 synctest 是持久阻塞）：
// SetDeadline 用气泡的计时器，LocalAddr/RemoteAddr 为 *net.TCPAddr{127.0.0.1:<端口>}（严格的 knownhosts 回调要能拆出端口）
func Pipe(port int) (client, server net.Conn)
// [rev] Bash 用 bash 跑脚本；euid 为 0 且 deprivilege 为真时把临时目录交给 65534、经 setpriv 降权执行（§0.4），没有 setpriv 时 t.Skip
func Bash(t testing.TB, script []byte, env []string, dir string, deprivilege bool) (stdout, stderr []byte, exit int)
```

`sshtest` imports only `x/crypto/ssh` and the standard library, so `fleet`'s own tests can use it without a cycle. Its fake
`sudo` mirrors real sudo for the N19 case: with `Sudo: "nopasswd"`, `sudo -k -S -p '' bash -s` does **not** read a
password line, so a password line on stdin reaches bash (and the server's recorder counts "password line executed by bash").
[rev] More fake-sudo modes and rules: `"nopasswd-bash-only"` (no password asked for `bash …`, asked for anything else, D56);
`env_reset` applied (only `PATH`, `HOME`, `USER`, `LOGNAME`, `SHELL`, `TERM`, `SUDO_*` survive, so `SSH_CONNECTION` is gone as
on Ubuntu). Documented as **not** modelled: the first-use lecture on stderr, `secure_path`, `requiretty`, `passwd_tries` other
than 3, PAM, `sudo -l` output beyond the D55 first line. Those are checked only on the real machine (§11).

### Tests
`keys_test.go`: 1. `TestControllerKeyCreate` (files 0600, directory 0700, `pem.Decode` block type equals `"OPENSSH PRIVATE KEY"`,
`ssh.ParsePrivateKey` round trip, comment, fingerprint format); 2. `TestControllerKeyModesRepaired` (0644 key and 0755 directory →
repaired, C1 notes; skipped when permissions are not enforced); 3. `TestControllerKeyNoCreate` (no directory created);
4. `TestRestrictedKeyLine` (exact text, [rev] with and without `from=`; `permitlisten="127.0.0.1:1"` always present);
4a. [rev] `TestReadControllerPublicReadOnly` (0644 key file and 0755 directory stay as they are; no directory created).
`hostkey_test.go` (sshtest on 127.0.0.1): 5. `TestProbeSendsNoCredentials` (all four counters 0, `None` included; fingerprint equals
`ssh.FingerprintSHA256` of the server's ed25519 key when the server also has rsa); 6. `TestProbeTimeout` (synctest, [rev]
`sshtest.Pipe` whose peer never speaks → error after the timeout); 7. `TestKnownHostsStrict` (pin → accepted; `RotateHostKey` → `ErrHostKeyChanged`
before any auth counter moves; unknown host → `ErrHostKeyUnknown`; non-22 port written `[127.0.0.1]:<port>`; `Pin` replaces;
`Remove`; mode 0600); 8. `TestHostKeyAlgorithmsPinned` (known_hosts has ed25519, client offering only rsa algorithms → treated as
changed: the reason for D19).
`sshconn_test.go`: 9. `TestSSHConnPoolGrowth` (`PerConnChannels: 2`, `PoolMax: 3`, hold 7 forwarded connections to an echo server
on 127.0.0.1 → pool 3, never 4; closing them drops in-flight to 0); 10. `TestSSHConnReconnect` (`DropConnections` → control and
pool redialled, strict); 11. `TestSSHKeepaliveSuspect` (synctest, [rev] `sshtest.Pipe`: `IgnoreKeepalive` → suspect exactly at
the 3rd timeout, event once; [rev] during 60 s of ignored keepalives at most one keepalive goroutine exists (hook); replies
resume → recovered; a `REQUEST_FAILURE` reply counts as alive); 12. `TestSSHKeepaliveDuringUpload` (synctest, [rev]
`sshtest.Pipe`: bytes flow every second while keepalive is ignored → suspect, not closed after 120 s, one keepalive goroutine;
bytes stop → closed and redialled 60 s later); 13. `TestSSHForwardRestricted` (allowed target serves HTTP through `Transport()`;
another target → open-channel error `Prohibited`); 14. `TestSSHTransportHTTP1`; 14a. [rev] `TestExecCaptureLimit` (a forced
command printing 65 KiB to `status` → `dispatcher` error, nothing parsed; `ExecCapture` never holds more than limit + 1 bytes);
14b. [rev] `TestExecNoPty` (`PtyReq` counter 0 after every verb); 14c. [rev] `TestExecCancelStartFamily` (cancel during
`restart` → session closed, no `signal` request recorded; during `status` → `KILL` recorded).
`ctl_test.go`: 15. `TestValidateArgs` (every verb; sha of 63/65 characters or uppercase; `c-` with 15 hex; extra arguments;
`;id`, `$(id)`, a newline; `pull-account` unknown); 16. `TestParseCtlStatus`, `TestParseCheckDeps` (fixtures, unknown fields
ignored, missing `ctl_version` → error).
`ctlscript_linux_test.go` (real script under bash; temp install dir; temp conf next to a copy of the script with
`NODE_USER=<current user>` [rev] and `TEST_PATH_PREFIX=<stub dir>` (D25) for stubs of `ldd`, `dpkg-query`, `fc-list`; a stub
`start.sh` that records its argument [rev], its environment (`env -0`) and its umask, and prints an `admin_token=<hex>` line;
[rev] fixtures: `status` alive = a copy of `/bin/sleep` installed as `<install>/aistudio2api` and started by the test (so
`/proc/<pid>/exe` is under `INSTALL_DIR`); health = the real `curl` against an `httptest` server bound to `127.0.0.1:<NODE_PORT>`;
tests needing `python3` skip with a message when it is absent): 17. `TestDispatcherRejects` (unknown verb, empty command, extra
argument, bad sha, newline, `install-bundle $(id)`, `revoke-self c-0123;id` → exit 64, exactly one stderr line, no stub call, no
new file; conf `NODE_USER` mismatch → 77; [rev] `SSH_ORIGINAL_COMMAND=internal-sftp` and `/usr/lib/openssh/sftp-server` → 64);
18. `TestDispatcherStartPassThrough` (each wrapped verb calls the stub once with that verb in the install dir; output has
`admin_token=[已打码]`; [rev] the stub's recorded environment has no `LANG`, `LC_*`, `TZ`, `SSH_*`, even when the dispatcher was
started with `LANG=C.UTF-8 LC_ALL=C TZ=UTC`, and its umask is 0022; the stub runs in a session of its own (its `sid` ≠ the
dispatcher's); `run/ctl-<verb>.log` exists, 0600); 18a. [rev] `TestDispatcherRestartSurvivesHangup` (the dispatcher is killed
with `HUP` while the stub sleeps 2 s → the stub still finishes and writes its marker file); 19. `TestDispatcherInstallBundle`
(good bundle → files swapped, `.prev` kept; `.env`, `auth/`, `runtime/`, `.ssh/` untouched; sha mismatch, `../x`, `/abs`,
symlink, hardlink, top-level `evil.sh`, [rev] `VERSION`, `tools/sub/x.sh`, conf `MAX_BUNDLE_BYTES=1024` exceeded → 65 with
nothing swapped; `rollback` restores; `rollback` without `.prev` → 66); 20. `TestDispatcherWriteEnv` (0600, inode changed, no
temp left; CR, missing `CLUSTER_MODE=node`, non-loopback `LISTEN_ADDR`, > 256 KiB → 65; [rev] the stderr line of every 65 names a
line number or key and contains none of the input's values); 21. `TestDispatcherWriteNodeJSON` (0600 in 0700; bad fields → 65,
[rev] stderr without the token; skipped without `python3`); 22. `TestDispatcherWriteLaunchEnv` (only `LANG`, `LC_ALL`, `TZ`; bad
value → 65; existing `WATCHDOG_*` lines kept); 23. `TestDispatcherReadAdminToken` (prints; non-hex → 65; [rev] 130 hex → 65;
missing → 66); 24. `TestDispatcherCheckDeps` (ldd stub `libfoo.so => not found` → JSON `missing`; parity keys present);
25. `TestDispatcherWipe` (removes `auth runtime logs run .env .admin-token`; keeps `.ssh`, program files); 26.
`TestDispatcherRevokeSelf` (two lines of this controller removed; another controller's line, a user key, and a user key whose
comment contains the controller ID in the middle are kept; 0600 kept); 27. `TestDispatcherStatus` (pid file with a live pid +
health server ok → `alive`/`health` true; no pid → false; alive without health → `starting`); 28. `TestDispatcherStatic` (first
command `set -euo pipefail`; no `eval`; no `source` or `.` of a file; `bash -n`; [rev] no `export LC_ALL`; the only `PATH`
assignment is the fixed one with the optional conf prefix; no `$` reference to an environment variable other than
`SSH_ORIGINAL_COMMAND` and the script's own variables; every written path is `INSTALL_DIR`-relative or from the conf).
`sshtest/server_test.go`: 29. counters, forward allowlist, fake sudo behaviour ([rev] all three sudo modes and `env_reset`),
host-key rotation; 29a. [rev] `TestPipeHandshakeInBubble` (one handshake, one exec and the strict knownhosts callback inside
`synctest.Test` over `Pipe`; `synctest.Wait` returns; a deadline fires on the bubble clock).
`realsshd_linux_test.go`: 30. [rev] `TestRealSSHDIntegration` (skipped without `/usr/sbin/sshd`, or when euid is 0 and
`/run/sshd` is missing): start `sshd -D -e -f <tmp>/sshd_config -o UsePAM=no -o StrictModes=no -o PidFile=<tmp>/pid
-p <free port> -o ListenAddress=127.0.0.1` with a temporary host key and `AuthorizedKeysFile <tmp>/ak` holding
`RestrictedKeyLine(key, port, "127.0.0.1")`; the forced command is the real dispatcher copy. Asserts: `status` works through
`Exec`; `bash -c id` → 64; `-L` to `NODE_PORT` reaches an `httptest` server; `-L` to `:22` → `Prohibited`; a `tcpip-forward`
request for any port → refused; a `pty-req` → refused; the same key with `from="example.com"` (sshd runs with `UseDNS no`, the client connects from
127.0.0.1, so the pattern cannot match; no other address is used, §0.4) → auth refused; `sshd -T -C user=<me>,host=127.0.0.1,addr=127.0.0.1 -f <tmp>/sshd_config` output parses with
`ParsePreflight`'s sshd parser.

### Mutations
- M17 probe callback returns nil → 5 (`None` counter 1).
- M18 known_hosts callback ignores `Want` → 7.
- M19 keepalive treats `ok=false` as failure → 11.
- M19b [rev] a new `SendRequest` goroutine per tick (no single flight) → 11 fails by its goroutine-count row (run under
  `-timeout 2m`, never a hang).
- M20 close on keepalive failure without the idle check → 12.
- M21 dispatcher splits before matching the whole command → 17 (newline row).
- M22 `install-bundle` allows symlinks → 19.
- M23 `write-env` writes in place → 20 (inode row).
- M24 `revoke-self` matches the comment anywhere in the line → 26.
- M24a [rev] start.sh run with the dispatcher's environment (no `env -i`) → 18 (environment row).
- M24b [rev] `permitlisten` dropped from `RestrictedKeyLine` → 4 and 30 (`tcpip-forward` row, where sshd is present).

### Docs
None (library; README text arrives with commit 6). docs/development.md (commit 10) describes the package split.

---

## 5. Commit 5 — provisioning library: scripts, preflight, glibc, program bundle, state machine, audit

First line: `主控还不会装机：加 root 装机脚本与预检脚本的模板、glibc 检查、程序包、装机进度与审计日志`

### Fork today
- Nothing exists (CM §2.7). P §11.1–11.3 give the command sequences (corrected by X2, X30, X31); D:188 the earlyoom line (N5);
  start.sh:302-303 the Camoufox library list (`libasound2` on 22.04).
- `cluster.WriteFileAtomic`, `EnsureDir`, `CheckFileMode` (files.go) for `provision.json`, `bundles/`, `audit.jsonl`.

### Change
`fleet/setup.go`:

```go
type RootSetupParams struct {
	InstallDir, NodeUser string    // cluster.ValidateInstallDir（D50 白名单）；aistudio
	InstallDirState      string    // [rev] 预检结果：absent | empty | ours（D50；foreign 已在预检拦下）
	NodePort, SSHPort    int
	ControllerID         string    // ^c-[0-9a-f]{16}$
	KeyLine              string    // RestrictedKeyLine：^command="/usr/local/lib/aistudio2api/cluster-ctl",restrict,port-forwarding,permitopen="127\.0\.0\.1:[0-9]+",permitlisten="127\.0\.0\.1:1"(,from="[0-9a-fA-F.:]+")? ssh-ed25519 [A-Za-z0-9+/=]+ aistudio2api-controller-c-[0-9a-f]{16}$
	AuthorizedKeysPath   string    // 预检的 sshd -T 结果（%h、%u 已替换）；默认 <安装目录>/.ssh/authorized_keys
	WantLocale           string    // ^([A-Za-z]{2,3}_[A-Z]{2}|C)\.(UTF-8|utf8)$ 或空
	ExtraFonts           []string  // ^fonts-[a-z0-9][a-z0-9.+-]*$，最多 50 个
	DisableRootPassword, UFWControllerOnly bool
	ControllerIP         string    // [rev] login 时以登录用户捕获的 SSH 客户端 IP（D58）：防火墙规则用
	Test                 TestHooks // [rev] 只给测试（见下）；生产恒为零值
}
// [rev] TestHooks 为渲染脚本的测试钩子：Root 为文件操作的前缀，PathPrefix 加在脚本固定 PATH 之前（放桩命令）。
// 规则（测试 5.4）：非测试代码里只有 cluster_provision.go 从 clusterFleet.testHooks 原样赋值；testHooks 只在 _test.go 里设置
type TestHooks struct{ Root, PathPrefix string }
// [rev] RenderRootSetup 逐项校验后生成全是字符串的渲染视图 rootSetupView（NodePort、SSHPort 用 strconv.Itoa，ExtraFonts 用空格连接，
// 两个开关为 "1"/"0"），模板只用 {{q .X}}，外加唯一一个 {{.Dispatcher}}（引号 heredoc 里，常量），见附录 B
func RenderRootSetup(p RootSetupParams) ([]byte, error)
type PreflightParams struct { InstallDir, NodeUser string; WantPort int; ClientIP string; SkipPortCheck bool; Test TestHooks } // [rev] ClientIP（D58）、SkipPortCheck（重新授权，D63）
func RenderPreflight(p PreflightParams) ([]byte, error)  // 附录 C
func ParityScript() []byte                                // ctlscript/parity.sh：主控本机用 bash -s 跑，输出与 check-deps 的一致部分相同
func shellQuote(s string) string                          // 单引号，内部 ' → '\''
```

`fleet/preflight.go`: `Preflight` struct and `ParsePreflight(out []byte) (Preflight, error)` (format in Appendix C; every value
regex-checked, anything else → `unknown`); `PreflightPolicy{ControllerArch, RequiredGLIBC string; Static bool; MinDiskGB int;
InstallDir, NodeUser string}`; `(Preflight) Check(PreflightPolicy) (fatal, warnings []string)` with the Chinese messages of
Appendix C.

`fleet/rootsession.go` (the password side of SSH stays in `fleet`, D2):

```go
type SudoMode int // SudoNone（root 登录）、SudoNoPassword、SudoPassword
type RootSession struct { /* *ssh.Client, user, mode, secret */ }
// DialRoot 用密码（键盘交互作为退路：只答一轮、只答不回显且像“密码”的提示）登录，主机密钥严格比对（KnownHosts.Callback 与登记的算法）；
// [rev] 登录后先以登录用户跑 bash -s 读出 SSH_CONNECTION 的第一段（ClientIP，须是 IP，D58）；非 root 再试 sudo -n -- bash -c 'exit 0'，
// 不行再用 D56 的包装（空脚本）验证密码。认证失败的错误只写“认证失败”或“服务器不接受密码登录”
func DialRoot(ctx context.Context, dialer Dialer, addr, user string, secret *cluster.SecretBytes, hostKeys ssh.HostKeyCallback, algorithms []string) (*RootSession, error)
func (s *RootSession) ClientIP() string // [rev]
// Run 以 root 执行脚本（stdin）：root 为 bash -s；免密 sudo 为 sudo -n bash -s；[rev] 要密码的为 D56 的包装
// sudo -k -S -p '' -- bash -c '<读掉一行或两行直到等于 $0>; exec bash -s' <随机串>，stdin 依次为密码行、随机串行、脚本。从不请求 PTY
func (s *RootSession) Run(ctx context.Context, script []byte, stdout, stderr io.Writer) (exit int, err error)
func (s *RootSession) KeepaliveRTT(ctx context.Context, n int) (time.Duration, error)
func (s *RootSession) Close() error
// VerifyKey 另开一条连接、以 aistudio 与主控密钥登录（严格比对主机密钥），执行分发器的 status 并解析（装机第 5 步）
func VerifyKey(ctx context.Context, dialer Dialer, addr string, key *ControllerKey, hostKeys ssh.HostKeyCallback, algorithms []string) (CtlStatus, error)
```

`fleet/glibc.go`: `RequiredGLIBC(path) (version string, static bool, err error)` (`debug/elf`, `DynamicSymbols()` and
`ImportedSymbols()` versions `GLIBC_x.y[.z]`, highest; no `.dynamic` section → static); `ParseLddVersion(firstLine string)
(string, error)` (last field `x.y`; musl → error `不是 glibc`); `CompareGLIBC(a, b string) int`.

`fleet/program.go`:

```go
type BundleSource struct { Dir, Binary string }
// DefaultBundleSource：os.Executable → EvalSymlinks → 目录；D23 的 aistudio2api-node 判定（静态、vcs.revision 相同、[rev] vcs.modified=false）；
// 目录里没有 start.sh 时报错“程序目录里没有 start.sh，主控要从 ./start.sh build 编出的程序目录运行才能装机”
func DefaultBundleSource() (BundleSource, []string, error)
type Bundle struct { Path, SHA256, BinarySHA256 string; Size int64 }
type BundleOptions struct { GzipLevel int } // [rev] 生产 gzip.DefaultCompression；测试 gzip.NoCompression（D24）
// BuildBundle 按 D24 生成（或复用缓存里同一 sha256 的），缓存只留最近用过的 3 个（用到时更新 mtime）
func BuildBundle(src BundleSource, cacheDir string, opts BundleOptions, now func() time.Time) (Bundle, error)
```

`fleet/provision.go`:

```go
const ProgressVersion = 1
type Step struct {
	Name     string    `json:"name"`
	State    string    `json:"state"`    // pending | running | done | failed | skipped
	Category string    `json:"category,omitempty"`
	Error    string    `json:"error,omitempty"`    // 中文，已打码、不带绝对路径
	Started  time.Time `json:"started,omitzero"`
	Finished time.Time `json:"finished,omitzero"`
	Output   []string  `json:"output,omitempty"`   // 打码后 stdout/stderr 末尾 200 行，每行至多 1000 字符（[rev] 先整行打码再截断，D54）
	Warnings []string  `json:"warnings,omitempty"`
	Note     string    `json:"note,omitempty"`     // skipped 的原因等
	NeedRoot bool      `json:"need_root,omitempty"`
}
type Progress struct { Version int `json:"version"`; Steps []Step `json:"steps"`; Updated time.Time `json:"updated"` }
func NewProgress() Progress                     // §0.8 的 16 步
func ReadProgress(path string) (Progress, bool, error)
func (p *Progress) MarkInterrupted(now time.Time) bool
func (p Progress) FirstFailed() (int, Step, bool)
func (p Progress) ResumeFrom() int              // D18：need_root 的失败从 login 起，其余从失败的那一步起
type StepError struct { Category, Text string } // Text 由调用方打码；Runner 再打码一次
type StepContext struct { Output *OutputBuffer; Warn func(string); Note func(string) }
type StepFunc func(ctx context.Context, sc *StepContext) error
type Runner struct {
	Path     string                        // nodes/<id>/provision.json
	Redactor *cluster.Redactor
	Now      func() time.Time
	OnChange func(Progress)                // 发 cluster 事件
	Steps    map[string]StepFunc
	Roots    []string                      // Pathless 的根
}
func (r *Runner) Run(ctx context.Context, p *Progress, from int) error // 每次状态变化都原子写 provision.json（0600）
type OutputBuffer struct{ /* ring */ }
```

`fleet/audit.go`: `Audit{Path string; MaxBytes int64 (5 MiB); Now func() time.Time}`; `Entry{At time.Time; From, Action, Node,
Result, Code string}`; `Append(Entry) error` (mutex; `O_APPEND`, 0600; above the limit rename to `audit.jsonl.1`, replacing it).

Scripts: `ctlscript/root-setup.sh.tmpl` (Appendix B), `ctlscript/preflight.sh` (Appendix C; rendered with `q` too: install dir,
user, port, [rev] client IP, skip-port flag, test hooks), `ctlscript/parity.sh` (prints the `check-deps` parity keys for the local
machine: `fonts_hash`, `font_packages`, `gl_packages`, `camoufox` hashes of `<program dir>/runtime/camoufox/{camoufox-bin,libxul.so}`,
`locales`). [rev] Both rendered scripts follow D57 (`main() { … }; main </dev/null`).

### Tests
`setup_test.go`: 1. `TestRenderRootSetupQuoting` (every `NAME='…'` assignment line; every field validated — hostile values
rejected with field-naming errors; template parse tree contains only `{{q .Field}}` actions [rev] over the all-string view, plain
text and exactly one `{{.Dispatcher}}` node inside the `AISTUDIO2API_CTL_EOF` heredoc);
2. `TestRenderRootSetupBashSyntax` (`bash -n` of the four option combinations); 3. `TestRootSetupEarlyoomLine` (rendered output
contains exactly `EARLYOOM_ARGS="-m 8 -s 50 -r 3600 --prefer ^(Web.Content|camoufox-bin|Isolated.Web.Co)$ --avoid ^(aistudio2api|sshd|systemd|systemd-journal|nginx)$"`
as one line, D:188); 4. [rev] `TestTestHooksOnlyFromTests` (scans non-test Go files under `internal/`: the only assignments to a
`TestHooks` value or its fields are setup.go's declaration and `cluster_provision.go`'s `Test: fleet.testHooks`; the field
`testHooks` of `clusterFleet` is assigned only in `_test.go` files; feasibility #8); 5. `TestDispatcherHeredocSafe` (the
dispatcher has no line equal to the heredoc delimiter `AISTUDIO2API_CTL_EOF`); 5a. [rev] `TestScriptsRootPrefixed` (static: every
absolute path literal in `root-setup.sh.tmpl` and `preflight.sh` outside the `PATH=` line, the heredoc bodies and `/dev/null` is
written `"$ROOT/…"`; every command that changes system state is in the stub list below); 5b. [rev] `TestScriptsIsolated` (both
rendered scripts end with `main </dev/null`, have no command outside `main` except assignments, and export
`NEEDRESTART_MODE=l`, `UCF_FORCE_CONFFOLD=1`, `DEBIAN_FRONTEND=noninteractive`).
`setup_linux_test.go` (PATH stubs [rev] via `Test.PathPrefix` recording argv for `apt-get apt-cache systemctl locale-gen locale
useradd usermod id install chown sshd ufw runuser stat sudo`; `runuser` stub execs its command as the current user; `Test.Root` =
temp dir with `etc/default/sysstat` seeded; [rev] run through `sshtest.Bash(…, deprivilege=true)`, never as root, §0.4):
6. `TestRootSetupStubRun` — exact command sequence (Appendix B order, apt flags and the package list), files (earlyoom
byte-identical; sysstat `ENABLED="true"`; dispatcher bytes equal the embedded script; conf content [rev] without
`TEST_PATH_PREFIX`; authorized_keys with the restricted line once, a pre-existing user line kept, an old line of this controller
replaced, [rev] another controller's line removed with an `@@NOTE` naming its ID, 0600), `@@STEP` markers in order, optional steps
only when ticked; [rev] every file operation below the install dir went through the `runuser` stub; a second run is idempotent
(`useradd` not called when `id` succeeds; same files; [rev] `install -d` of the install dir not called for state `ours`);
6a. [rev] `TestRootSetupSymlinkSafe` (plant `.ssh/authorized_keys.new → <sentinel file outside the tree>`, then
`.ssh → <outside dir>`, then `authorized_keys → <sentinel>` → the sentinel's content, owner and mode are unchanged in every case;
the step fails with `root_script` for the `.ssh` and keys-file symlinks); 6b. [rev] `TestRootSetupStdinIsolated` (the `apt-get`
stub runs `cat >/dev/null` → every later `@@STEP` still appears); 7. `TestRootSetupEarlyoomNoCandidate` (`apt-cache` prints
`Candidate: (none)` → exit non-zero after `@@STEP earlyoom`, nothing later ran); 8. `TestRootSetupRootPasswordRevert` (`sshd -T`
stub prints `permitrootlogin yes` → drop-in removed, two reloads, `@@NOTE`); 8a. [rev] `TestRootSetupKeyInstalledMarker` (`sshd -t`
stub fails with the drop-in ticked → exit 21 after the `@@STEP` that marks the key as installed).
`preflight_test.go`: 9. `TestParsePreflight` (a 22.04 output built in the test, incl. a real-looking `sshd -T` subset);
10. `TestPreflightChecks` (table: architecture mismatch; 24.04; 9 GB free; glibc older → the D23 instruction; NTP no → warning;
2048 busy → `free_port` used; [rev] 2048 busy with `SkipPortCheck` → no change; no free port; `allowtcpforwarding no`;
`disableforwarding yes`; `permitopen` restricted without the port; `allowusers` without aistudio; `denyusers aistudio`;
`pubkeyauthentication no`; no universe (D37 text); foreign non-empty install dir; aistudio exists with another home; [rev] an
ancestor owned by another user or group-writable (D50); `empty` dir not root-owned; `ours` dir not owned by aistudio; aistudio
with uid 0, with group `sudo`, with a sudo grant (D55); `other_controller_keys` present → warning text of D51; empty client IP
→ fatal); 11. `TestPreflightScriptStubRun` (Linux; [rev] de-privileged; every key emitted; missing `timedatectl` → `ntp=unknown`;
the fake root's file mtimes unchanged — read-only).
`rootsession_test.go` (sshtest): 11a. `TestDialRootPassword` and `TestDialRootKeyboardInteractive` (server offers only that method;
[rev] a second keyboard-interactive round or a prompt that is not a password prompt → `服务器不接受密码登录`); 11b.
`TestDialRootWrongPassword` (`认证失败`, error without the password); 11c. `TestRootSessionSudoModes` (NOPASSWD → `sudo -n bash -s`
and the fake sudo's "password line executed by bash" counter stays 0; password sudo → [rev] the D56 wrapper with the line
consumed by sudo; `nopasswd-bash-only` → detection picks no-password mode, no password line is ever sent, counter 0, the script
runs; wrong sudo password → error); 11c'. [rev] `TestSudoWrapperDropsUnconsumedPassword` (real bash, no sudo: stdin = a
password line made of `touch <tmp>/pwned;` + the nonce line + a script that prints a marker → the marker is printed, `pwned` does
not exist; stdin = nonce line + script → the marker is printed; stdin = two wrong lines → exit 97, script not run); 11d. `TestDialRootStrictHostKey` (rotated key → `ErrHostKeyChanged`, 0 auth attempts); 11e. [rev]
`TestDialRootClientIP` (root and sudo users with `OriginalAddr` set → `ClientIP()` equals it although the fake sudo applies
`env_reset`; a non-IP value → `login` error); 11f. [rev] `TestRootSessionNoPty` (`PtyReq` counter 0).
`glibc_test.go`: 12. `TestRequiredGLIBCDynamic` (`/bin/ls`, skipped if absent); 13. `TestRequiredGLIBCStatic` (tiny program built
with `CGO_ENABLED=0 go build` in `t.TempDir()`, offline); 14. `TestParseLddVersion`, `TestCompareGLIBC`.
`program_test.go`: 15. `TestBuildBundleDeterministic` (same sha twice [rev] at `NoCompression` and at the default level; sorted
names, modes, uid/gid 0, mtime; `tools/notes.txt` excluded; cache hit; four builds → three kept); 16. `TestBundleAlternativeBinary`
(revision reader injected: static + same revision [rev] + `vcs.modified=false` → used, sha256 in the warnings/output; other
revision, `vcs.modified=true` or dynamic → ignored with warning); 17. `TestBundleNeedsStartSh` (pathless error).
`provision_test.go`: 18. `TestProgressPlan` (16 names, order, `need_root`); 19. `TestResumeFrom` (non-root failure → that step;
root failure → `login`); 20. `TestMarkInterrupted`; 21. `TestRunnerRedacts` (a step writes the secret, a node token and an
absolute temp path into output and error → `provision.json` has `[已打码]` and no path); 22. `TestOutputRing` (250 lines → 200;
1500-character line cut to 1000); 23. `TestRunnerSavesEachTransition` (`OnChange` count; file 0600, atomic); 24. `TestRunnerCancel`
(cancel during a step → `interrupted`).
`audit_test.go`: 25. `TestAuditAppendRotate` (JSON lines, rotation keeps one old file, 0600, concurrent appends under `-race`).

### Mutations
- M25 one template field without `q` → 1.
- M26 earlyoom args quoted → 3.
- M27 `ResumeFrom` returns the failed root step → 19.
- M28 `Runner` stores raw output → 21.
- M29 preflight accepts any `VERSION_ID` → 10.
- M30 bundle takes every file in `tools/` → 15.
- M30a [rev] the `runuser` wrapper removed from the authorized-key sub-step → 6a.
- M30b [rev] the sudo wrapper replaced by plain `sudo -k -S -p '' bash -s` → 11c' (`pwned` exists).
- M30c [rev] `main </dev/null` removed → 6b.
- M30d [rev] client IP read inside the sudo session → 11e.

### Docs
None (library).

---

## 6. Commit 6 — controller: node registry, provisioning, status polling, admin endpoints

First line: `服务器页没有添加服务器的接口：主控登记节点、按步骤装机（指纹两步确认、密码只用一次）、每 5 秒查询节点状态，加重试、重启、删除与显示直连管理地址`

### Fork today
- `clusterControllerRuntime` (cluster_controller.go:40-84; `mu` protects `state`); `startup` (:486-503) is called at controller
  startup (cluster_mode.go:365) and hot enable (cluster_switch.go:176); `stop` (:562-571) from `stopController` (cluster_mode.go:348,
  via `runtimeManager.Close`, lifecycle.go:446) and `disableController` (cluster_switch.go:204); `markDisabled` (:592-602) writes the
  in-memory state; `summary` counts `len(state.Nodes)` (:605-613). Two `state.json` writers today (:148, :598) with no common lock.
- `clusterAdminService` (cluster_mode.go:428-459); `clusterControl` routes (api/cluster_admin.go:54-73).
- `requests.publish` (app/admin.go:2334) feeds `/api/events`; `api.AdminEvent{Type, Data}` (api/admin.go:1061-1069).
- `Tables.Accounts()` (registry.go:245) for node-owned records; `NodeIdentity.Validate` (identity.go:56-73).

### Change
`internal/app/cluster_controller.go`:
- New field `fleet *clusterFleet` (created in `newClusterControllerRuntime`, started by `startup` after the registrar, stopped by
  `stop` **before** the registrar so that no provisioning step writes `state.json` after `markDisabled`).
- New `stateWriteMu sync.Mutex`: `markDisabled` and the node-record writers take it around "snapshot under `mu` →
  `WriteControllerState`" (the adoption write at :148 runs before the runtime exists and stays as it is). Lock order:
  `stateWriteMu → controller.mu`.
- `updateNodeRecord(id string, fn func(*cluster.NodeRecord) bool) error`, `addNodeRecord`, `removeNodeRecord` (errors → L28, C2).

`internal/app/cluster_fleet.go` (D28):

```go
type clusterFleet struct {
	controller *clusterControllerRuntime
	dir        string            // runtime/cluster
	now        func() time.Time
	audit      *fleet.Audit
	knownHosts *fleet.KnownHosts
	probes     clusterProbeStore // p-<16 hex> → {addr, key, fingerprint, expires}；600 s；至多 32；用一次
	keyMu      sync.Mutex
	key        *fleet.ControllerKey
	mu         sync.Mutex        // 叶子锁：nodes；不跨 I/O、不跨别的锁
	nodes      map[string]*fleetNode
	local      clusterLocalSampler // “本机”一行的主机指标
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	// 只给测试：dialer、bundleSource、bundleOptions、testHooks（fleet.TestHooks：Root、PathPrefix）、allowLocalTargets（D62）、parityLocal、pollInterval [rev]
}
type fleetNode struct {
	id   string
	op   sync.Mutex             // TryLock：装机、重试、重启、删除互斥（D27）
	opState atomic.Pointer[clusterNodeOp]
	conn atomic.Pointer[fleet.NodeConn]
	live clusterNodeLive        // 自己的锁：最近状态、失败与成功计数、派生状态、告警、RTT、时钟偏差、端口变化、nice 回显
}
var clusterFleetStarts atomic.Int64 // 只给测试
```

- `start(ctx, cfg)`: `clusterFleetStarts.Add(1)`; mode checks of D45 (notes → log + `controller.addWarning`); [rev] the
  capacity/nice parameters are seeded from `config.Load(manager.configPath)` with `effectiveOverrides()` (the same source as
  `settingsChanged`), not from the generation config `startup` receives, which predates later edits of the four keys
  (cluster_mode.go:365, cluster_switch.go:168; feasibility #16); for every record:
  read `provision.json`, `MarkInterrupted` (record `provisioning` → `provision_failed`, L34 with `原因=中断：主控重启或关闭了主控模式`);
  every record with `root_setup_done` and secrets starts a connect-and-poll goroutine; the local sampler starts.
- `stop()`: cancel, close every `NodeConn`, `wg.Wait()` (provisioning goroutines mark their step `interrupted` and wipe the password
  on the way out).

`internal/app/cluster_capacity.go`: `workerLimitsOf(cfg config.Config) cluster.WorkerLimits`, `applyWorkerLimits(cfg *config.Config,
l cluster.WorkerLimits)`, `capacityParamsOf(cfg)`, `nodeCapacity(record, live, params) (c int, tooSmall bool)`, and
`nodeConfigFor(controller config.Config, record, secrets) (config.Config, error)` (D9; the scaled limits per D34; validated).

`internal/app/cluster_provision.go`: one `provisionRun` per add/retry (owns the `SecretBytes`, a `cluster.Redactor` loaded with the
password, node token, API key, admin token and the controller's proxy credentials, the `*fleet.RootSession` while it is open (sudo mode inside),
 the parsed preflight, the bundle). Step functions per §0.8, with these specifics:

- `login`: `fleet.DialRoot` (password, keyboard-interactive fallback [rev] answering one round of password-like non-echo prompts,
  strict host key with the pinned algorithms, 15 s timeout; [rev] client IP captured as the login user (D58) and stored as
  `controller_ip`; non-root: sudo detection, D56) — failure → `auth_failed` (`认证失败`, `服务器不接受密码登录`
  or `sudo 密码不对或这个用户不能用 sudo`).
- `preflight`: `RenderPreflight` → root exec → `ParsePreflight` → `Check` with the controller's architecture and
  `RequiredGLIBC(<bundle binary>)`; RTT = `RootSession.KeepaliveRTT(ctx, 10)` (warn > 50 ms); the record gains
  arch, OS, glibc, CPUs, memory, node port, authorized-keys path; capacity computed (warning `capacity_too_small`).
- `root-setup`: `RenderRootSetup` (`ExtraFonts` = the controller's `fonts-*` packages from `ParityScript` run locally minus the node's;
  `WantLocale` = controller `LANG` when valid; [rev] `KeyLine` = `RestrictedKeyLine(key, port, controller_ip unless the user ticked
  "主控的公网 IP 会变")`, `InstallDirState` from preflight, `Test: fleet.testHooks`); root exec; `@@STEP`/`@@NOTE` parsed (notes →
  warnings); [rev] the record gets `key_installed=true` as soon as the `@@STEP` after `authorized-key` is read, even if a later
  sub-step fails (D26); non-zero exit → `root_script`, `root 装机脚本在“<子步骤>”失败（退出码 N）`; record `root_setup_done=true`;
  the root connection is closed.
- `verify-key`: `fleet.VerifyKey(ctx, dialer, addr, key, hostKeys, algorithms)` (a new connection as `aistudio` with the controller
  key, strict; runs `status`; requires `ctl_version == 1`); then `Wipe`.
- `bundle` … `env-parity`: §0.8. From `bundle` on, one `fleet.NodeConn` (control + pool) is kept in `fleetNode.conn`.
- `connect` (commit 6 part): first status (`POST status` with controller ID and proto) through the pool with `X-Cluster-Token`;
  checks `state=inert`, `inert_reason=unclaimed`, controller ID, major 1; clock skew (D46); starts the poller. Commit 7 adds
  `node-settings` and the first sync here.
- `proxy-check`: D35 through the node's admin API (`X-Admin-Token`).
- Completion: record `ready`, L35 (`用时` = wall time of the run, `容量` = C), audit `node.provision ok`, event.
- Failure: record `provision_failed`, L34, audit `node.provision error <category>`, event, password wiped.

`internal/app/cluster_poll.go`: per node: dial (`fleet.Dial` with backoff; `ErrHostKeyChanged` → `host_key_changed`, L39, wait for a
re-pin signal; [rev] public-key authentication refused → `key_refused`, L55, wait for re-authorization (D63)); every 5 s
`POST /internal/cluster/v1/status` (`controller_id`, `cluster_proto`, `ack_seq` = last recorded `report_seq`) with a 5 s timeout
[rev] and a 1 MiB body limit; [rev] `cluster.ValidateNodeStatusStrings` before anything else reads the status (D53); update
`live`; `cluster.DeriveNodeState` ([rev] `Restarting` while a restart op runs, D61); transitions write L36–L42, L52, [rev] L55,
update alerts, publish `cluster` events. Version check (D17), skew (D46), proto (L40), permanent inert (L52), `listen_loopback=false`
→ alert, missing `host` → alert `node_too_old`, [rev] invalid strings → alert `node_bad_status`; [rev] node restarts are detected
by the boot instant (`cluster.Restarted`, D61). `NodeConn` events: `suspect` → L36 (`保活连续 3 次失败`), control closed → L36
(`连接断开`) ([rev] neither while `restarting`). The local sampler reads the controller's own `ReadHostStats` and `manager.Status`
every 5 s for the "本机" row.

`internal/app/cluster_nodes_api.go` — `clusterAdminService` gains (part of `api.ClusterFleet`):

```go
ClusterProbe(ctx, api.ClusterProbeInput) (api.ClusterProbeResult, error)
ClusterAddNode(ctx, *api.ClusterAddNodeInput, api.ClusterRequestMeta) (api.ClusterAddNodeResult, error) // pointer: the app owns the only SecretBytes
ClusterNodes(ctx) (api.ClusterNodesDTO, error)
ClusterNode(ctx, id string) (api.ClusterNodeDetail, error)
ClusterRetryProvision(ctx, id string, *api.ClusterRetryInput, api.ClusterRequestMeta) error
ClusterRestartNode(ctx, id string, api.ClusterRequestMeta) error
ClusterDeleteNode(ctx, id string, api.ClusterDeleteOptions, api.ClusterRequestMeta) error
ClusterRevealAdmin(ctx, id string, api.ClusterRequestMeta) (api.ClusterRevealResult, error)
ClusterSetCapacity(ctx, id string, override int, api.ClusterRequestMeta) (api.ClusterNodeRow, error)
```

Probe [rev]: validate → D62 target check (400 `cluster_target_local` unless the test-only `allowLocalTargets`) → `ProbeHostKey` →
answer with `known`, `changed`, `known_node` and `same_key_as` (another node whose pinned key equals this one).
Add (§0.9 items 1, 4): validate (400 `cluster_node_input`) → [rev] D62 target check → D21 (400) → probe lookup/consume (409
expired, mismatch, expected mismatch) → [rev] D63: no `expected_fingerprint` and no `fingerprint_unverified_ack` → 400
`cluster_fingerprint_unverified` → duplicate `host:port` (409) → `LoadControllerKey(create=true)` (L32 when created; 500
`cluster_key_failed`) → `NewNodeID`, name, secrets (`node_token` = `cluster.NewNodeToken()`, `api_key` = 32 random bytes hex) →
`known_hosts` pin → record `provisioning` (with `capacity_override`, `auto_assign` as sent — the page sends false, D47; [rev]
`restrict_from`, `fingerprint_verified`) → `provision.json` → `op` lock → audit `node.add` [rev] (+ `node.fingerprint-unverified`
when acknowledged) → L33 → event → provisioning goroutine (owns the secret) → 202 `{"node_id","state":"provisioning"}`.
Retry: `op` lock (409 busy) → [rev] derived state `host_key_changed` or `key_refused` → re-authorization (D63: password, and for
a changed key a probe of the record's own `host:port`, `fingerprint_confirmed` and a matching `expected_fingerprint`; 409
`cluster_password_required`, `cluster_probe_wrong_host`, `cluster_expected_fingerprint_required`), re-pin, audit `node.repin`
(L53) or `node.reauthorize`, run from `login` with `connect` reset to pending → 202; otherwise `FirstFailed` (409
`cluster_retry_not_failed`) → `need_root` needs the password (409 `cluster_password_required`) and D21 → audit `node.retry` → L33 →
goroutine from `ResumeFrom()` → 202. [rev] A password in a retry that does not need it is wiped by the handler.
Restart (D27): `op` lock (409 busy) → 202 `{"node_id","op":"restart"}` at once; in the background the `restart` verb, then wait
until [rev] the boot instant moved forward (`cluster.Restarted`, D61; 10 min), derived state `restarting` meanwhile → L47, audit,
event; failure → `op.Error`.
Delete (D26): `op` lock → accounts check (409 `cluster_node_has_accounts`, synchronous) → 202 `{"node_id","op":"delete"}`; in the
background record `deleting` → remote cleanup (when [rev] `key_installed`) → local removal → L45/L46, audit, event `removed`; a
failed remote cleanup puts the record back to its previous state with `op.Error` (the page then offers `force=1`).
Reveal-admin (D22): `secrets.AdminToken` empty → 409 `cluster_node_not_ready`; answer [rev]
`{"local_url":"http://<node_id>.localhost:<local_port>/?admin_token=<令牌>","ssh_hint":"ssh -N -L <local_port>:127.0.0.1:<node_port> -p <ssh_port> <install_user>@<host>","local_port":<local_port>}`
with `local_port = 20000 + node_port % 10000`; audit `node.reveal-admin`; no log line.
Capacity: 0–512 (400 otherwise); record; audit `node.capacity`; the push is commit 7.
[rev] `read-admin-token` (step 13 and the node-view refresh) validates the token (D53) before storing it in `secrets/`.

`ClusterSettingsFull` now fills `public_key`/`fingerprint` ([rev] `fleet.ReadControllerPublic`, read-only: a GET never repairs
modes or creates directories; repairs stay with fleet start, D45); `updateClusterSettings` writes audit `settings.update`.

`internal/api/cluster_nodes.go`: handlers and routes (registered in `clusterControl`'s `routes` mux only when the admin implements
`ClusterFleet`); `readClusterSecretBody(w, r, target)` (64 KiB, one buffer, `json.Unmarshal`, `cluster.ZeroBytes`; malformed →
400 `invalid_request` `请求格式不对`); `clusterRequestMeta(r)` (commit 1). DTOs (all JSON snake_case):

```go
type ClusterProbeInput struct { Host string `json:"host"`; SSHPort int `json:"ssh_port"` }
type ClusterProbeResult struct { ProbeID, Addr, KeyType, Fingerprint string; Known, Changed bool; KnownNode, SameKeyAs string; ExpiresIn int } // [rev] SameKeyAs（D62）
type ClusterAddNodeInput struct { ProbeID, FingerprintConfirmed, ExpectedFingerprint, User string; Password cluster.SecretBytes
	Name, InstallDir string; CapacityOverride int; AutoAssign, DisableRootPasswordLogin, UFWControllerOnly, PlaintextAck bool
	FingerprintUnverifiedAck, ControllerIPChanges bool } // [rev] D63、D52
type ClusterAddNodeResult struct { NodeID, State string }
type ClusterRetryInput struct { Password cluster.SecretBytes; ProbeID, FingerprintConfirmed, ExpectedFingerprint string; PlaintextAck bool }
type ClusterDeleteOptions struct { Wipe, Force bool }                 // ?wipe=1（默认）&force=1
type ClusterRevealResult struct { LocalURL, SSHHint string; LocalPort int } // [rev] D22
type ClusterAlert struct { Code, Node, Message string }
type ClusterNodeOp struct { Name, State, Error string; Started time.Time }   // restart|delete|provision；running|done|failed
type ClusterNodeVersion struct { SHA256, Revision string; Modified bool; ShippedSHA256 string; Match, ControllerNewer bool }
type ClusterNodeRow struct {
	ID, Name, Host string; SSHPort int; State, InstallDir string; NodePort int; KeyType, Fingerprint string
	Version *ClusterNodeVersion; HostStats *cluster.HostStats; Accounts *cluster.AccountCounts; Workers *cluster.WorkerCounts
	Capacity, CapacityOverride int; RTTMS, ClockSkewMS, BrowserNice *int; LastError string
	Provision struct{ State, Step, FailedStep string; NeedRoot bool }; Op *ClusterNodeOp; Alerts []ClusterAlert
	AutoAssign bool; PortReports int
}
type ClusterControllerRow struct { ControllerID string; Version cluster.NodeVersion; HostStats *cluster.HostStats
	Accounts *cluster.AccountCounts; Workers *cluster.WorkerCounts; Capacity int }
type ClusterNodesDTO struct { Controller ClusterControllerRow; Nodes []ClusterNodeRow; Alerts []ClusterAlert; PublicKey, Fingerprint string }
type ClusterNodeDetail struct { ClusterNodeRow; Provision ClusterProvisionDetail; Preflight *ClusterPreflightSummary; Parity []string } // commit 7 adds LastSync
```

Alert codes: `controller_warning` (summary warnings), `host_key_changed`, `clock_skew`, `clock_skew_no_assign`, `version_mismatch`,
`controller_newer` (info), `proto_mismatch`, `node_inert`, `listen_not_loopback`, `capacity_too_small`, `env_parity`,
`node_too_old`, `provision_incomplete`, [rev] `key_refused`, `node_bad_status`, `fingerprint_unverified` (info, the node was added
without an expected fingerprint), `other_controller_removed` (info, D51). Lists are `[]`, never `null`.

### Tests
`cluster_fleet_test.go`: 1. `TestFleetLifecycleFollowsMode` (off: counter 0, no `runtime/cluster`; hot enable → 1; a seeded record
→ disable stops every goroutine (wg) and the record stays; re-enable reconnects — sshtest connection count grows);
2. `TestFleetStartRepairsModes` (D45); 3. `TestFleetMarksInterruptedAtStart`; 4. `TestStateWritersSerialized` (`-race`: concurrent
`updateNodeRecord` and `markDisabled` → final file has both); 5. `TestControllerRestartReconnects` (a new manager on the same dir
connects without a password, state `ready`).
`cluster_provision_linux_test.go` (sshtest on 127.0.0.1 with `root` password user, key user `aistudio` forced to the real dispatcher
copied with a temp conf ([rev] `TEST_PATH_PREFIX` for stubs), [rev] `testHooks` (root prefix, path prefix), `allowLocalTargets`,
`bundleOptions{NoCompression}` and a bundle source whose binary is a copy of `/bin/sleep`; the root script runs through
`sshtest.Bash(…, deprivilege=true)`; a fake node HTTP server on 127.0.0.1 as the forward target serving
`/health`, `/internal/cluster/v1/status`, `/api/config`, `/api/proxy/test`, with the stub start.sh writing the pid file and
`.admin-token`; the add bodies carry an `expected_fingerprint` computed from the sshtest key unless a row says otherwise):
6. `TestProvisionHappyPath` (202; all 16 steps `done` or `skipped` with notes; record `ready`; secrets 0600 in
0700; known_hosts pinned; dispatcher calls in order `status install-bundle write-env write-node-json write-launch-env enable start
status… check-deps read-admin-token check-deps`; the node `.env` equals `nodeConfigFor(...).RenderEnv()` and has no
`ADMIN_PASSWORD` value, no `CLUSTER_BROWSER*` line, `LISTEN_ADDR=127.0.0.1:<port>`; the secret's backing array is zero as soon as
`verify-key` is done (test hook); L33, L35; audit; events; [rev] `controller_ip` = 127.0.0.1 stored and present in the
installed key line's `from=`; `key_installed` true); 7. `TestProvisionRetryResumes` (stub `start` fails once → retry without
password resumes at `start` [rev] and a password sent anyway is wiped by the handler (hook); stub `apt-get` fails → retry without
password 409, with password reruns from `login`);
8. `TestProvisionInterruptedByDisable` (hook blocks `root-setup`; `PUT /api/cluster/settings {"mode":"off"}` → step `interrupted`,
password wiped, no goroutine left); 9. `TestProvisionSentinelNeverPersisted` (§0.9 item 9; [rev] the five scenarios with the
special-character sentinel; "password line executed by bash" counter 0);
10. `TestProvisionInjectionRejected` (SEC5 table through HTTP → 400 before any dial, counters 0, no record, no file);
11. `TestProbeAPI` (counters 0; `known`/`changed`; 601 s later on the injected clock → add 409 expired; store cap 32; [rev]
`127.0.0.1` without `allowLocalTargets` → 400 `cluster_target_local`; a second node with the same host key → `same_key_as`);
12. `TestAddFingerprintChecks` ([rev] no expected fingerprint and no ack → 400 `cluster_fingerprint_unverified`; ack → 202, audit
`node.fingerprint-unverified`, alert `fingerprint_unverified`); 13. `TestAddHostKeyChangedBeforeLogin` (rotate between probe and
add → `login` failed `host_key_changed`, 0 auth attempts); 14. `TestHostKeyChangedAfterPin` (rotate on a ready node →
`host_key_changed`, L39 once; [rev] retry without probe 409; with a new probe and confirmation but no expected fingerprint → 409
`cluster_expected_fingerprint_required`; with a probe of another address → 409 `cluster_probe_wrong_host`; without the password
→ 409 `cluster_password_required`; with all of them → re-pinned, root steps rerun, `connect` done, L53, audit `node.repin`);
14a. [rev] `TestKeyRefusedReauthorize` (the sshtest key user's authorized key replaced → `key_refused`, L55 once; retry with the
password → root steps rerun with the new key line, state `ready`, audit `node.reauthorize`); 14b. [rev] `TestFromRestriction`
(default `OriginalAddr` 127.0.0.1 → the installed line has `from="127.0.0.1"` and the record `controller_ip` 127.0.0.1;
`OriginalAddr` = `example.com` → `login` fails, nothing installed; `ControllerIPChanges: true` → no `from=`, audit row); 15. `TestPlaintextAckRule`; 16. `TestPreflightFailure` (stub `sshd -T` → `allowtcpforwarding no` → `preflight` failed with
the message, `root-setup` never ran); 17. `TestNonRootSudoModes` (NOPASSWD → `sudo -n bash -s` and no password line reached bash;
password sudo → [rev] the D56 wrapper; `nopasswd-bash-only` → counter 0 and the run succeeds; [rev] preflight with the sudo user
passes and the `sshd -T` stub records `addr=127.0.0.1` although the fake sudo applies `env_reset`; wrong sudo password →
`auth_failed`); 17a. [rev] `TestDeleteAfterPartialRootSetup` (`sshd -t` stub fails after the key line → `root-setup` failed,
`key_installed` true; delete runs `revoke-self`, L45 `已清理`).
`cluster_poll_test.go` (synctest; fake transport and fake `NodeConn` health): 18. `TestStatusPollerTransitions` (ready → suspect at
the 3rd failure with L36 once → lost at 90 s with L37 → ready only after the 2nd success with L38; [rev] a restart op holds
`restarting` with no L36/L37 for 120 s of failures; a restart observed at a larger raw `boot_ms` but a later boot instant ends the
op); 19. `TestStatusAlerts` (version mismatch L42; skew > 2 s L41 once per crossing, > 30 s flag; proto L40; permanent inert L52;
listen not loopback; no host → `node_too_old`; [rev] `cluster_proto` `1.0\n|x` and an unknown inert reason → `node_bad_status`,
no log line carries the raw string); 20. `TestStatusAcksPortReports` (`ack_seq` of the next request equals the previous
`report_seq`); 21. `TestKeepaliveSuspectFromConn`; 21a. [rev] `TestStatusBodyLimit` (a 2 MiB status body → failure counted,
nothing parsed).
`cluster_nodes_api_test.go`: 22. `TestNodesListShape` (keys; `[]` lists; body contains none of the node token, API key, admin
token); 23. `TestDeleteNode` (verbs `stop disable wipe revoke-self`; files and known_hosts line gone; L45; audit; summary count;
`wipe=0` skips `wipe`); 24. `TestDeleteRefusedWithAccounts` (table record, status accounts, staged → 409);
25. `TestDeleteUnreachableNeedsForce` (op failed with `last_error`; `force=1` → local removal, L46); 26. `TestDeleteNeverKeyed`
(local only, L45 `装机没有装上密钥，未清理`); 27. `TestRevealAdmin` (`no-store`; full token in this response only, [rev] `local_url`
host `<node_id>.localhost`, `local_port` 22048 for node port 2048; audit; token absent from logs and events); 27a. [rev]
`TestReadAdminTokenValidated` (dispatcher stub prints 31 hex, or a line with `|` → step fails, nothing stored);
28. `TestRestartNode` (verb; op; [rev] state `restarting` during the op; L47; second restart 409 busy);
29. `TestCapacityOverrideStored`; 30. `TestClusterEventsControllerOnly`; 30a. [rev] `TestClusterSettingsGetReadOnly` (GET with a
0644 key file → the mode is unchanged and no directory is created).
`cluster_off_c3_test.go`: 31. `TestClusterOffC3Surfaces` (§0.10 item 4, the commit-6 routes).
`internal/api/cluster_nodes_test.go`: 32. `TestAddBodyReader` (malformed JSON with the password in it → 400 without echo; the
buffer is zero after the handler — test hook); 33. `TestClusterNodesRoutesNeedFleet` (C2 fake → 404 pass-through);
34. `TestClusterNodesNoStore`.
`TestOffModeChildProcess` and `TestRunCommandOffNoClusterSideEffects` gain the §0.10 item 5 assertions.

### Mutations
- M31 password wiped only at the end of the run → 6 (hook after `verify-key`).
- M32 `known_hosts` pinned after the login → 13 (auth attempts > 0).
- M33 suspect after 2 failures → 18.
- M34 delete without the account check → 24.
- M35 a secret field added to `NodeRecord` → 22 and 9.
- M36 retry ignores `need_root` → 7.
- M37 D21 judged from `RemoteAddr` only → 15 (`Origin: http://example.com` from loopback must require the ack).
- M38 fleet started without the controller-mode check → 1 and 31.
- M39 add accepts a mismatching `fingerprint_confirmed` → 12.
- M40 fleet stopped after the registrar (state written after `markDisabled`) → 8 (`state.json` has `disabled_at` and a later
  record write — the test reads the file after disable and requires `disabled_at` to be present).
- M40a [rev] re-pin accepted without `expected_fingerprint` → 14.
- M40b [rev] delete keyed on `root_setup_done` instead of `key_installed` → 17a.
- M40c [rev] restart detected by raw `boot_ms` → 18 (larger-`boot_ms` row).
- M40d [rev] failures counted while `restarting` → 18.
- M40e [rev] the D62 target check removed → 11.

### Docs
docs/logging.md rows L32–L42, L45–L48, L52, [rev] L53, L55 with a text example of one install. README.md and README_en.md "多服务器（预览）":
adding a server (prerequisites: fresh Ubuntu 22.04 x86_64 matching the controller, root or sudo password used once and never
stored, GitHub reachable from the node for Camoufox, the node's egress IP on the proxy provider's whitelist; [rev] SSH reachable
from the controller's IP, and either root password login allowed or a sudo user; the two-step fingerprint check with the
expected fingerprint from the provider's console (or the audited "cannot verify" tick); what the root script installs; install
dir default and the allow-list; `aistudio` user and the restricted key with its boundary, `from=` and what to do when the
controller's IP changes (re-authorize with the password); one controller per node; files and modes; delete and its leftovers;
residual risks: browser-level fingerprint check is manual, the controller key equals code execution as `aistudio`; back up
`runtime/cluster/` like a secret or exclude it from BT site backups (former Q10, now a recommendation)). The admin page arrives
in commit 9; until then the API is documented. `TestClusterLogLinesDocumented` extended.

---

## 7. Commit 7 — capacity push, settings sync, nice delivery, hot reload of the four keys

First line: `节点的 Worker 上限与设置不随主控：按容量公式缩放各号池上限并下发，主控保存设置后在 JSON 层同步到各节点，下发浏览器优先级`

### Fork today
- `applyClusterConfigLocked` controller → controller only kicks the registrar (cluster_switch.go:95-97); it runs after every page
  save (lifecycle.go:702-717 → `applyClusterConfig`) and after `PUT /api/cluster/settings`.
- The controller's own `GET /api/config` object: `manager.RuntimeConfig(ctx)` (lifecycle.go:690) decorated with restart flags
  (:858-864). Node-only/read-only JSON fields and capacity fields: CM §4.7 (api/admin.go:802-916).
- The node's `PUT /api/config`: `clusterCheckRuntimeConfig` → `nodeKeysChanged` (cluster_node.go:358-362) compares listen address,
  API key and auth dir with `.env`; `UpdateRuntimeConfig` keeps `ClusterConfigKeys` lines (app/admin.go:1741); the answer carries
  `service_restart_required` ([rev] `decorateRuntimeConfig` → `!sameDataConfig`, lifecycle.go:857-864; after a save only the
  rebuild fields — auth dir, `PROXY`, `WAA_BACKEND`, hot_config.go:195-197 — leave it true, hot fields are applied first) and
  `management_restart_required`.
- [rev] `applyClusterConfigLocked` returns early when `CLUSTER_MODE` is recorded invalid (cluster_switch.go:73-75), before the
  controller branch.
- Commit 6: capacity computed for install; `node-settings` exists on nodes (commit 3); the poller sees `browser_nice` and `boot_ms`.

### Change
`internal/app/cluster_switch.go`: the controller → controller branch calls `snapshot.controller.settingsChanged(saved)` after the
kick (non-blocking: it stores parameters and schedules work; it never does I/O under `clusterSwitchMu`). [rev] When the
`CLUSTER_MODE` line is invalid but a controller runtime is running (C2: kept alive by `state.json`), `settingsChanged(saved)` is
called before the early return, so page saves still sync to nodes (feasibility #11); the mode itself is not touched.

`internal/app/cluster_sync.go`:

```go
// clusterParams 为主控的多服务器参数：容量参数、浏览器 nice、主控的各号池上限（缩放的基数）与生效配置的 RuntimeConfig（同步的来源）
type clusterParams struct { capacity cluster.CapacityParams; nice int; base cluster.WorkerLimits }
func (controller *clusterControllerRuntime) settingsChanged(saved config.Config) // 存参数；nice 变了标记各节点要下发；2 s 后同步一次（D48）
// overlaySettings 在 JSON 层合并（N20）：节点对象去掉只读字段，主控对象去掉节点专属与只读字段、去掉容量字段，覆盖到节点对象上，
// 再写入算好的容量字段；返回要 PUT 的对象与变了的键名（只有键名）
func overlaySettings(controller, node map[string]any, capacity map[string]int) (body map[string]any, changed []string)
var syncNodeOnlyKeys = []string{"auth_states", "listen_addr", "proxy_api_key"}
var syncReadOnlyKeys = []string{"active_listen_addr", "active_proxy_api_key", "management_restart_required",
	"service_restart_required", "tier_rule_hints", "invalid_config"}
var syncCapacityKeys = []string{"warm_worker_limit", "max_active_workers", "warm_startup_concurrency", "ultra_warm_worker_limit",
	"ultra_max_active_workers", "pro_warm_worker_limit", "pro_max_active_workers", "extra_warm_worker_limit", "extra_max_active_workers"}
func (fleet *clusterFleet) syncNode(ctx context.Context, node *fleetNode, reason string) clusterSyncNode
func (fleet *clusterFleet) syncAll(ctx context.Context, reason string) []clusterSyncNode // 并行，每台 30 s；L43、每台失败 L44
func (fleet *clusterFleet) deliverNice(ctx context.Context, node *fleetNode)           // 回显 ≠ 期望时发 node-settings（D10）
```

- Both objects are decoded with `json.Decoder.UseNumber()`; equality per key with `reflect.DeepEqual`; the PUT happens only when
  `changed` is non-empty (no `.env` rewrite for nothing). Unknown controller fields are sent as they are (the node's `decodeJSON`
  ignores unknown fields, errors.go:27-37); unknown node fields are kept.
- `GET`/`PUT /api/config` on the node through the pool with `X-Admin-Token` ([rev] response bodies ≤ 4 MiB, D53); a 401/403 →
  `read-admin-token` once ([rev] validated), store, retry once.
- `restart_required` = the node's `service_restart_required || management_restart_required` after the PUT.
- Capacity per node: host facts from the last status `host` (`cpus`, `mem_total_mb`), else the record's preflight facts; override
  wins (D33); `capacity_too_small` alert from `ScaleLimits`.
- Triggers (D48): controller save (debounced 2 s); `PUT /api/cluster/settings` of a capacity key (via `settingsChanged`);
  `PUT /api/cluster/nodes/{id}/capacity` (that node, at once); `connect` step (first sync, warnings only); node boot (`boot_ms`
  smaller than the last seen) and reconnect (≤ 1 per 30 s per node); `POST /api/cluster/settings/sync` (all, synchronous).
- Nice: `connect`, every status whose `browser_nice` ≠ desired (≤ 1 send per poll), key change.
- Logs carry key names only (SYNC4); proxy credentials travel only inside the tunnel.

`internal/api/cluster_nodes.go`: route `POST /api/cluster/settings/sync` (method `ClusterSyncSettings(ctx, meta)
(ClusterSyncResult, error)` added to `ClusterFleet`) → 200 `{"nodes":[{"id","name","ok","restart_required","changed":[…],"error"}]}`;
audit `settings.sync`.
`ClusterNodeDetail` gains `LastSync *ClusterSyncNode` (time, ok, changed keys, restart required, error) and `ClusterNodeRow` gains
`RestartRequired bool` (the last sync asked for a restart and none happened since), shown as the per-node restart prompt (SYNC3).

### Tests
`cluster_sync_test.go`:
1. `TestOverlaySettings` (pure table: global overwritten; node-only kept; read-only dropped; capacity replaced; unknown controller
   key passed; unknown node key kept; `changed` holds names only; numbers compared exactly via `json.Number`).
2. `TestSettingsSyncAfterInstallIsNoop`: a real node-mode `runtimeManager` in-process (C2 node harness) whose `.env` is
   `nodeConfigFor(controller cfg).RenderEnv()`, reached through an injected HTTP transport → overlay finds no change, 0 PUTs.
3. `TestSettingsSyncPropagates`: controller save of `REQUEST_TIMEOUT` → after the debounce the node's `.env` has it and
   `restart_required=false`; `WAA_BACKEND` change → `restart_required=true`.
4. `TestSettingsSyncKeepsNodeKeys`: the node's listen address, API key and auth dir unchanged; no 409.
5. `TestSettingsSyncLogsKeyNamesOnly`: a `PROXY` with credentials changes → L43/L44 and results mention `proxy` only; every log line
   and result free of the credentials.
6. `TestSettingsSyncTriggers` (synctest): 3 quick saves → one sync 2 s after the last; capacity key → new limits pushed; capacity
   override → that node only; boot → one sync per 30 s; reconnect → sync; `provisioning` nodes skipped; disconnected nodes get
   `cluster_node_unreachable` in the manual result.
7. `TestNiceDeliveredUntilEchoed`: echo absent → send; echo 5, desired 7 → send; echo 7 → none.
8. `TestSyncEndpoint` (shape, audit, synchronous result).
9. `TestSyncIncludesOverloadKeys`: `overload_retry`, `overload_pause`, `quota_probe_limit` reach the node ([rev] B27, former Q7).
10. `TestCapacityIntoNodeEnv`: host 16 cores/64 GB with controller defaults → peak 44 in the rendered `.env`, `Validate` passes.
11. `TestSyncNodeAuthRefresh`: node 401 → one `read-admin-token`, one retry, ok.
11a. [rev] `TestSyncWithInvalidModeLine`: controller kept by `state.json` with `CLUSTER_MODE=bogus` → a page save of
    `REQUEST_TIMEOUT` still reaches the node after the debounce.
11b. [rev] `TestFleetSeedsFromSavedConfig`: `.env` edited to `CLUSTER_BROWSER_NICE=9` after the generation was assembled, then hot
    enable → the first nice delivered is 9.
`cluster_off_c3_test.go`: 12. `TestClusterOffC3Surfaces` adds `POST /api/cluster/settings/sync`.

### Mutations
- M41 overlay copies `listen_addr` → 4.
- M42 no debounce → 6.
- M43 changed values logged → 5.
- M44 nice sent on every poll → 7.
- M45 unscaled controller limits written into the node `.env` → 10.

### Docs
README.md and README_en.md configuration table rows (D4 defaults and ranges; hot reload; `CLUSTER_BROWSER_NICE`: a non-root
process cannot lower a nice it has raised, so lowering the value affects only browsers started later; renice covers every thread
of this install's Camoufox processes on nodes) and a "容量与设置同步" paragraph in "多服务器（预览）" (formula with the three
examples, C − 4, small-host rule, override, what is synced and what stays node-only, restart prompts). `.env.example`: after the
`CLUSTER_MODE` block

```text
# 主控的容量参数与浏览器优先级（多服务器，见 README“多服务器（预览）”；在服务器页修改即生效）：每台节点的浏览器数上限
# C = min(核数 × CLUSTER_BROWSERS_PER_CORE, ⌊(内存GB × 0.85 − CLUSTER_MEM_RESERVE_GB) ÷ CLUSTER_BROWSER_MEM_GB⌋)，各号池 Worker 上限
# 按主控的比例缩放到合计 C − 4；CLUSTER_BROWSER_NICE 为节点上 Camoufox 的 nice（只调高，调小只对之后启动的浏览器生效）
# CLUSTER_BROWSERS_PER_CORE=3
# CLUSTER_BROWSER_MEM_GB=0.9
# CLUSTER_MEM_RESERVE_GB=6
# CLUSTER_BROWSER_NICE=5
```

docs/logging.md L43, L44.

---

## 8. Commit 8 — node view (whitelisted proxy)

First line: `主控看不到节点的日志、账户与设置：加节点查看（按白名单经隧道转发、换成节点的管理令牌、设置打码，事件流透传）`

### Fork today
- `clusterControl` (api/cluster_admin.go:54-73): off → `control`; node → only `/api/cluster/summary`; controller → `routes` for
  `/api/cluster/*`, everything else → `control`. Requests reaching it passed same-origin, admin auth, `no-store` and the 8 MiB cap
  (router.go:150, middleware.go:1028-1061).
- Admin routes: router.go:109-115, api/admin.go:1114-1161, egress.go:22-23, ledger.go:271-274, quota_overview.go:52, vault.go:36-46.
- [rev] `adminAccessMiddleware` accepts the token from `X-Admin-Token` and the cookie only (admin_auth.go:153-189); the
  `admin_token` query is read only by `AdminPageMiddleware` (:195-210) for page loads. The node view still strips the query
  (defence in depth).
- `config.RedactArgument` (config.go:1407-1420) [rev] is not used for the config body (D30); `config.NormalizeProxy`,
  `ProxyHasCredentials`, `RedactProxy` are.
- [rev] Every response already carries `X-Content-Type-Options: nosniff` and `Content-Security-Policy: frame-ancestors 'none'`
  from `securityHeaders` (app.go:346-355), set on the `ResponseWriter` before the handler runs.

### Change
`internal/api/cluster_nodeview.go`:

```go
// ClusterNodeTarget 为查看节点时转发的目标（主控经这台节点的 API 连接池访问它的 127.0.0.1:<端口>）
type ClusterNodeTarget struct {
	Name          string
	BaseURL       *url.URL          // http://127.0.0.1:<node_port>
	Transport     http.RoundTripper // NodeConn.Transport()
	AdminToken    string
	OnAuthFailure func()            // 节点回 401/403：主控异步重读一次管理令牌
}
// ClusterFleet 追加：ClusterNodeViewTarget(id string) (ClusterNodeTarget, error) — 404 cluster_node_unknown，503 cluster_node_unreachable
func nodeViewSelector(r *http.Request) (id string, ok bool)   // X-Cluster-Node，否则 ?cluster_node=；""/local 为本机
type nodeViewRule int                                         // forward, forwardRedactConfig, readonlySettings, featurePending, local, unsupported
func nodeViewRuleFor(r *http.Request) nodeViewRule            // 附录 D：用一个只做匹配的 http.ServeMux
func serveNodeView(target ClusterNodeTarget, rule nodeViewRule, w http.ResponseWriter, r *http.Request)
func redactNodeConfig(body []byte) ([]byte, error)            // D30
```

`clusterControl` controller branch, before the `/api/cluster/` routing: `/api/cluster/*` and `/api/vault*` → local (selector
ignored); otherwise if `nodeViewSelector` finds a node → `nodeViewRuleFor` → refuse (409/404) or `ClusterNodeViewTarget` →
`serveNodeView`. Off and node branches unchanged.

`serveNodeView`: `httputil.ReverseProxy{Rewrite, Transport, ModifyResponse, ErrorHandler, FlushInterval: 0}` (Go flushes
`text/event-stream` immediately):
- `Rewrite`: `SetURL(BaseURL)`; `Out.Header` reset to the allowlist (`Content-Type`, `Accept`, `Last-Event-ID`) + `X-Admin-Token`;
  query without `cluster_node` and `admin_token`; no `X-Forwarded-*` (`SetXForwarded` not called).
- `ModifyResponse`: 401/403 → call `OnAuthFailure`, replace with 502 `cluster_node_auth`; for the redact rule, read ≤ 4 MiB, redact,
  reset `Content-Length`; then drop every header except `Content-Type`, `Content-Disposition`, `Retry-After`; [rev] map
  `Content-Type` to the D29 allowlist (else `application/octet-stream`); `Content-Disposition` → `attachment` (filename kept when it
  matches `^[A-Za-z0-9._-]{1,128}$`) on `/api/usage/records.csv`, dropped on every other route; set
  `Content-Security-Policy: sandbox; default-src 'none'` on the outgoing header (replacing the controller's `frame-ancestors`
  value for this answer); wrap JSON and `text/event-stream` bodies in a streaming filter that masks `admin_token=[0-9A-Fa-f]+`
  (line-buffered for SSE, so events still flush one by one).
- `ErrorHandler`: request context cancelled → nothing written; else 502 `cluster_node_bad_gateway` with a redacted, pathless reason.
- The browser closing an SSE stream cancels the request context, which closes the forwarded channel (VIEW8).
- [rev] Audit: every non-GET request that was forwarded or refused writes `nodeview.<method>` (route pattern of Appendix D, node,
  response status) through the fleet's audit (D39); GET requests are not audited.

`internal/app/cluster_nodes_api.go`: `ClusterNodeViewTarget` (record `ready` or `provision_failed` after `connect`; a live
`NodeConn`; admin token from secrets; `OnAuthFailure` schedules `read-admin-token` at most once per minute per node).

### Tests
`internal/api/cluster_nodeview_test.go` (fake `ClusterFleet`; target = `httptest` server on 127.0.0.1 that records requests):
1. `TestNodeViewMatrix`: one row per Appendix D route (method + concrete path): forward, forward-redact, refuse with the code, or
   local; the recorded upstream request has the right method, path and body.
2. `TestNodeViewMatrixCoversAllRoutes`: scans `internal/api/*.go` (non-test) for `HandleFunc("<METHOD> /api/…"` and requires every
   pattern to be classified in the matrix table (new routes must be classified consciously).
3. `TestNodeViewHeaderHygiene`: request with `Cookie`, `Origin`, `Referer`, `Authorization`, `X-Admin-Token`, `Sec-Fetch-Site`,
   `X-Forwarded-For`, `X-Cluster-Token`, `X-Cluster-Node`, `?admin_token=…&cluster_node=n-0a1b&x=1` → upstream sees only the
   allowlist, the node token and `?x=1`; response headers `Set-Cookie`, `X-Cluster-Retryable`, `Content-Length` of the node not
   passed; `Cache-Control: no-store` present (controller middleware); [rev] node `Content-Type: text/html` + `Content-Disposition:
   inline` on `/api/requests/{id}/body` → `application/octet-stream`, no `Content-Disposition`, `CSP: sandbox; default-src 'none'`,
   `nosniff`; on `/api/usage/records.csv` → `text/csv`, `attachment; filename=…`.
3a. [rev] `TestNodeViewMasksAdminToken`: an SSE event and a JSON log body containing `admin_token=<hex>` arrive with
   `admin_token=[已打码]`; the SSE events still arrive one by one.
3b. [rev] `TestNodeViewAudit`: `POST /api/studio-keys/{id}/export` and a refused `PUT /api/config` write `nodeview.POST` and
   `nodeview.PUT` rows with the route pattern and status; a GET writes none.
4. `TestNodeViewConfigRedacted`: node config with `proxy_api_key`, `active_proxy_api_key`, `proxy` with credentials, `proxy_pool.url`
   `isp.example.com:10000:u:p`, `media_base_url` with userinfo → masked (last 4) or `scheme://host:port`; no credential substring
   left; other fields byte-identical after re-encoding, [rev] including a `media_base_url` with a path and no userinfo and every
   other string field containing `://`.
5. `TestNodeViewSSE`: upstream SSE writes 3 events with flushes → the client receives each before the next is written; client
   cancel → upstream request context cancelled within the test deadline.
6. `TestNodeViewNodeAuthFailure`: upstream 401 → 502 `cluster_node_auth`, `OnAuthFailure` called once, body without the node token.
7. `TestNodeViewRefusals`: `PUT /api/config` → 409 readonly; C4 rows → 409 `cluster_feature_pending`, nothing forwarded; unlisted →
   404 unsupported; `/api/vault`, `/api/cluster/nodes` with the header → served locally; unknown node → 404; unreachable → 503;
   `X-Cluster-Node: local` → local.
8. `TestNodeViewOffAndNode`: in off and node modes the header and query change nothing (wrapper pass-through).
`internal/app/cluster_nodeview_test.go`: 9. `TestNodeViewTargetStates` (provisioning → 503; ready → target); 10.
`TestNodeViewAdminTokenRefresh` (rate limit 1/min). `cluster_off_c3_test.go`: 11. the header/query rows of §0.10 item 4.

### Mutations
- M46 `admin_token` query kept → 3.
- M47 `Cookie` forwarded → 3.
- M48 node 401 passed through → 6.
- M49 config not redacted → 4.
- M50 the vault served through the node → 7.
- M51 a new route left out of the matrix → 2 (add a dummy `HandleFunc("GET /api/x", …)` in the overlay).
- M51a [rev] node `Content-Type` passed through unchanged → 3 (`text/html` row).
- M51b [rev] `RedactArgument` applied to every string again → 4 (`media_base_url` with a path).
- M51c [rev] the `admin_token=` body filter removed → 3a.

### Docs
README.md and README_en.md: "查看节点" paragraph (selector, what works, what is read-only, what is refused until C4, that the
playground is hidden, that `/media/` links in a node's request bodies are not proxied, [rev] that node-view answers are served
as data only (no HTML), and that non-GET node-view actions are audited).

---

## 9. Commit 9 — servers tab v1, node selector, node page banner (web/)

First line: `管理页没有服务器页签：加服务器表（含本机一行）、添加服务器向导与装机进度、顶栏节点切换，节点自己的管理页显示横幅`

### Fork today
- Tabs: `TabID` (types.ts:3-11), `validTabs` (App.vue:129-138), `navigation` const (:175-184), panel branches in the `KeepAlive`
  (:1993-2071), `PlaygroundPanel` gets `config?.proxy_api_key` (:2059), `refreshAll` (:1281), events opened in `onMounted`
  (:1411-1432), closed in `onUnmounted` (:1439-1444).
- `requestJSON`/`requestCommand` (api.ts:246-272) build headers per request; `vaultRequest` (:287-310) separate; `parseAdminEvent`
  (:313-347) drops unknown types; `usageExportURL` (:576) used as a link (components/usage/RecordsTable.vue:176); `adminEventsURL`
  (:623-626), `openAdminEvents` (:628-652).
- i18n: `zhCN` `as const` (i18n.ts:6-2145), `TranslationKey` (:2147), `en: Record<TranslationKey, string>` (:2149); a spread of
  another `as const` object keeps the key type (CM §10.4).
- Tests: `node --experimental-strip-types --test src/*.test.ts`, pure TS modules (package.json).

### Change (frontend plan)
New pure modules (importable by `node --test`, no Vue, no DOM):
- `web/src/clusterView.ts`: the current node-view selection (`getClusterNode()`, `setClusterNode(id)`, `onClusterNodeChange(fn)`);
  `clusterHeaders(path): Record<string, string>` (no header when local, for `/api/cluster/…` and `/api/vault…`);
  `withClusterNode(url: string): string` (appends `cluster_node=<id>` when a node is selected); `visibleTabs(mode, nodeView)`
  (`servers` only in controller mode; `vault` and `playground` hidden in node view, D32); `parseSummary(status, body)` → `off |
  controller | node` (404 → off, any error → off without logging); `needsPlaintextAck(protocol, hostname)` (D21);
  `normalizeFingerprint`, `validInstallDir`, `validNodeName`, `validHost` (mirror `internal/cluster/nodes.go`);
  `stateTone(state)` and `stateLabelKey(state)` for every §0.8 state; `wizardReducer(state, event)` for the four wizard steps;
  `formatCapacity`, `formatHostStats`.
- `web/src/cluster.ts`: types mirroring §0.8/commit 6 DTOs and the client `clusterApi` (`summary`, `nodes`, `node`, `probe`, `add`,
  `retry`, `restart`, `remove`, `reveal`, `setCapacity`, `settings`, `saveSettings`, `sync`) using its own small fetch helper that
  never adds `X-Cluster-Node` and uses `cache: 'no-store'` for `add`, `retry` and `reveal`; the password is passed straight from the
  input to `JSON.stringify` and the field is cleared right after the request (not stored in any reactive state beyond the input).
  [rev] The client keeps no reference to the request body after `fetch` returns (tested with a fetch stub).
- [rev] `web/src/adminWire.ts` (pure, relative imports only, so `node --test` can load it; api.ts:59 imports `@/storage` at run
  time and cannot be loaded): `parseAdminEvent` (moved from api.ts:313, now exported; accepts `cluster`), `adminEventsURL(delta,
  node)` and `usageExportURL(query, node)` (moved; they call `withClusterNode`). api.ts imports them; behaviour for the local view
  is byte-identical.
- [rev] `clusterView.ts` also exports a view epoch: `viewEpoch()` (incremented by `setClusterNode`) and `isCurrentView(epoch)`.
  Every response handler in App.vue that applies data captures the epoch before the request and drops the result when it is no
  longer current (the per-server `seq` cannot tell two servers apart).
- [rev] New TS modules use erasable syntax only (no `enum`, `namespace`, parameter properties): `--experimental-strip-types`
  rejects the rest.
- `web/src/i18n-cluster.ts`: `export const clusterZhCN = {…} as const` and `export const clusterEn: Record<keyof typeof clusterZhCN,
  string>`; i18n.ts gains `...clusterZhCN,` inside `zhCN` and `...clusterEn,` inside `en` (two lines; other locales fall back to
  English as today). Keys under `cluster.*`, `servers.*`, `nodeView.*`, `nav.servers`.

Components:
- `ServersPanel.vue`: the table (first row "本机" from `controller`; columns: name/ID, state badge, version (red on mismatch, info
  when the controller is newer), CPU %, load per core, memory, disk, browsers/capacity (`camoufox_procs` / capacity, override
  marker), accounts (total, Pro 池/Ultra 池), ports (C3: 0), RTT, clock skew, last error); alerts block (all codes of commit 6,
  including controller warnings and `listen_not_loopback`); buttons per row: 详情, 重试装机 (failed), 重启, 删除 (confirm dialog
  with the `wipe` checkbox default on and the leftover list; `force` offered after a failed delete), 显示直连管理地址 (confirm,
  shows `local_url` and `ssh_hint` once with copy buttons, never persisted; [rev] the dialog text of D22: open it only at this
  `…localhost` address, never on the controller page's host and port; Safari needs a hosts line; clipboard managers keep a
  history), 容量覆盖; "添加服务器"; refreshes every 5 s while visible and on `cluster` events (throttled 1/s). [rev] States
  `restarting` (重启中) and `key_refused` (主控密钥被拒绝, with a 重新授权 button) have labels and tones.
- `AddServerWizard.vue`: (1) IP + SSH port → 获取指纹 → shows `ED25519 SHA256:…`, `known`/`changed` notes, [rev] the `same_key_as`
  warning (D62), and 预期指纹 as the normal path: the field with live comparison and the console hint
  `在服务商控制台（网页终端）里执行 ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub`; without it the checkbox
  "无法核对指纹，接受风险" is required (D63); (2) "我已核对指纹" → user (default `root`), password ([rev] `autocomplete="new-password"`,
  not inside a `<form>` submit; user field `autocomplete="off"`; cleared after every response), install dir (default
  `/opt/aistudio2api`, B28; [rev] validated against the D50 allow-list), name, capacity override, "装完自动分配" unticked + disabled
  + "C4 起生效" (D47), "装完关闭 root 密码登录" (off; help text: only if you log in with an SSH key), "防火墙只放行主控" (off; help
  text: adds a rule only, never enables ufw), [rev] "主控的公网 IP 会变（不限制来源）" (off; help text: the key then works from any
  address; D52); (3) when `needsPlaintextAck` is true, red text "密码会明文经过网络，建议先给 nginx 配 HTTPS 或用 ssh -L" and a
  required checkbox; (4) progress: the 16 steps with state, duration, warnings (incl. [rev] the D51 note about another controller's
  key), the redacted output on demand, retry (asks for the password when the failed step needs root); [rev] 重新授权 for
  `host_key_changed` (new probe, the expected fingerprint is required, password; red text explaining that a changed key can mean an
  attack) and `key_refused` (password only; text: the controller's IP may have changed).
- `NodeDetail.vue`: provision steps, preflight summary (OS, arch, glibc, CPUs, memory, NTP, RTT, bandwidth), parity warnings, last
  sync result (changed keys, restart required with a per-node "重启节点进程" button), nice desired/echoed, port-report count.
- `ClusterSettingsCard.vue` (in the servers tab): the four keys (inputs with the server ranges; environment-locked keys disabled
  with the reason), save (`PUT /api/cluster/settings` with only the changed fields), the controller public key line and
  fingerprint with a copy button, "同步设置到全部节点" (`POST /api/cluster/settings/sync`, per-node result), "关闭主控模式"
  (confirm; text says registered nodes stay installed and keep running inert, X36).
- `NodeSelector.vue` (top bar, controller mode only): "查看：本机 / <name> …" (nodes whose row has a connection); switching calls
  App's `switchNodeView(id)`.
- `NodeSettingsPanel.vue` (settings tab in node view, D31): the node's redacted config as a read-only grouped list, the capacity
  override field (calls `setCapacity`), and the text "全局设置在本机修改，保存后自动同步到节点".
- `ClusterBanner.vue`: node mode → `本机是集群节点 <node_id>，由主控管理；节点专属设置不可修改` (D43); node view on the controller →
  `正在查看节点 <name>（只读的项已锁定）` with "回到本机".

`App.vue`: `clusterMode` ref (`'off'` until the summary answers; D41), `nodeView` ref; `navigation` becomes a `computed` over
`visibleTabs`; `validTabs` adds `servers`; the servers panel branch; the settings branch renders `NodeSettingsPanel` in node view;
`switchNodeView(id)`: close the event connection, `setClusterNode(id)` ([rev] which bumps the view epoch), reset
logs/requests/list versions (as the existing `onOpen` callback does), move off `vault`/`playground`, `refreshAll()`, reopen
events; [rev] every handler that applies a response checks `isCurrentView(epoch)` first. [rev] A saved tab is accepted at load
as today, but once the summary resolves, a `currentTab` not in `visibleTabs(mode, nodeView)` becomes `logs` (a saved `servers`
tab in off mode otherwise fell through to the `v-else` playground branch, App.vue:2054-2063). The playground branch is
unreachable in node view (D32), so its `api-key` prop always comes from the controller's own config.
`api.ts`: `requestJSON`/`requestCommand` merge `clusterHeaders(path)`; [rev] `adminEventsURL()`, `usageExportURL()` and
`parseAdminEvent` come from `adminWire.ts` (`withClusterNode` applied there; `cluster` events accepted with a string `node_id`);
`vaultRequest` unchanged. `types.ts`: `TabID` adds `'servers'`; `AdminEvent` adds `{ type: 'cluster'; data: { node_id: string;
kind: string } }`.

### Tests (`npm test`)
`web/src/clusterView.test.ts`:
1. Off: `parseSummary(404)` → off; `visibleTabs('off', '')` equals today's tab list; `clusterHeaders` empty; `withClusterNode` returns
   `/api/events?delta=1` and the CSV URL unchanged.
2. Controller local: servers tab visible, no header.
3. Node view: header `X-Cluster-Node: n-0a1b` on `/api/status`, none on `/api/cluster/nodes` and `/api/vault`; `withClusterNode`
   adds `cluster_node=n-0a1b` to `/api/events?delta=1` and `/api/usage/records.csv?from=…` (existing parameters kept); vault and
   playground hidden.
4. Node mode (the node's own page): no servers tab, banner key.
5. `needsPlaintextAck`: `https:` any host → false; `http:` with `127.0.0.1`, `[::1]`, `localhost` → false; `http:` other → true.
6. Validators mirror the server tables (shared fixture list with the Go tests' rows, copied as literals without addresses).
7. `stateTone`/`stateLabelKey` cover every §0.8 state; unknown state → neutral.
8. `wizardReducer`: probe → confirm → form → submit; fingerprint mismatch blocks confirm; expected fingerprint compare; plaintext ack
   required blocks submit; retry with `need_root` asks for the password; host-key-changed retry asks for a new probe; [rev] no
   expected fingerprint and no "无法核对" tick blocks submit; host-key-changed re-authorization cannot be submitted without an
   expected fingerprint (the tick is not offered); `key_refused` re-authorization asks for the password only; an install dir
   outside the allow-list blocks submit.
8a. [rev] View epoch: a response captured at epoch n is dropped after `setClusterNode` moved to n+1; a response at the current
   epoch is applied.
8b. [rev] `visibleTabs` fallback: saved tab `servers` with mode `off` → `logs`; `vault` in node view → `logs`.
`web/src/cluster.test.ts`: 9. the client never sets `X-Cluster-Node` (fetch stub) and uses `no-store` for add/retry/reveal; [rev]
the client keeps no reference to the request body after `add` resolves: the stub captures the body, and the test checks that
`clusterApi` holds no module-level state after the call (component state is not visible to `node --test` and is not claimed).
`web/src/adminWire.test.ts`: 9a. [rev] `parseAdminEvent` accepts `cluster` with a string `node_id`, drops it with a number;
`adminEventsURL(true, '')` and `usageExportURL(q, '')` equal today's strings (literals copied from api.ts at 85bbd87);
with node `n-0a1b` both carry `cluster_node=n-0a1b` and keep existing parameters.
Plus: `npm run lint` and `vue-tsc` (`npm run build`) clean; `TranslationKey` typing forces every `clusterZhCN` key into `clusterEn`.

### Mutations
- M52 header added for `/api/vault` → 3.
- M53 `withClusterNode` drops existing parameters → 3 and 9a.
- M54 the servers tab shown when the summary probe fails → 1.
- M55 `parseAdminEvent` still drops `cluster` → 9a ([rev] now runnable: the helper lives in `adminWire.ts`).
- M55a [rev] the epoch check removed from `isCurrentView` (always true) → 8a.

### Docs
README.md and README_en.md: "服务器页" paragraph (table columns, add-server wizard with the two-step fingerprint and the plaintext
warning, retry, restart, delete with leftovers, reveal-admin with `ssh -L`, the settings card, the selector and node view, the
banner on the node's own page).

---

## 10. Commit 10 — two-process end-to-end and the protocol/development docs

First line: `多服务器 C3 缺端到端测试与接口、设计文档：加两进程装机端到端测试（经进程内 SSH 服务端），补 protocol.md、开发文档与设计、计划、交接的状态`

### Change
`internal/app/cluster_provision_e2e_linux_test.go` — `TestClusterProvisionTwoProcess` (skip under `-short`; Linux; S2 §6
two-process rules where they apply: env nonce, `SHUTDOWN_GRACE=2s`, 60 s deadline-bounded readiness polls, no fixed sleeps, no
wall-clock duration assertion (the run's duration is logged); [rev] the child is **not** started with `startAppChild`
(cluster_offchild_linux_test.go:106-140 execs the binary itself and reads its pipes and exit code; here the child is started by
the stub `start.sh` run by the real dispatcher run by sshtest, so it is daemonized). New helper `startNodeViaStub` defines the
child's lifecycle:
  - the stub `start.sh` (written by the test, nonce and paths baked in) runs `setsid ./aistudio2api -open-ui=false
    >logs/child.log 2>&1 </dev/null &` from the node dir with `GORACE=halt_on_error=1 log_path=<testdir>/race`, writes the pid to
    `run/aistudio2api.pid` and to `<testdir>/child.pids` (outside `INSTALL_DIR`, so `wipe` cannot remove it); before launching
    it exports `LANG`, `LC_ALL`, `TZ` from `run/watchdog.conf` only when absent from its own environment (start.sh's
    `launch_env_plan` rule, start.sh:1183-1206), so a leaked dispatcher variable would show up in the child; `stop` sends
    `TERM` and waits; `restart` = stop + start;
  - `t.Cleanup` sends `KILL` to the process group of every pid in `<testdir>/child.pids`, then asserts that no process whose
    `/proc/<pid>/environ` carries the nonce remains (bounded poll);
  - assertions read `logs/child.log` (copied out before `wipe`) and require that no `<testdir>/race.*` file exists.)
- Controller: in-process `runtimeManager` in controller mode (temp dir, `CLUSTER_MODE=controller`, example.com accounts disabled by
  notes) served by `serverHandler` on 127.0.0.1.
- sshtest: `aistudio` key user whose forced command runs the real dispatcher (copied with a temp conf: `INSTALL_DIR`=temp node dir,
  `NODE_PORT`=free port, `NODE_USER`=current user); `ForwardTarget` = `127.0.0.1:<NODE_PORT>`. The node dir's `start.sh` is the
  `startNodeViaStub` stub.
- Seed (= D steps 0–4 done): record with `root_setup_done`, [rev] `key_installed`, `controller_ip` 127.0.0.1, secrets,
  `known_hosts` pinned to the sshtest key, `provision.json` with steps 1–5 `done` and step 6 `failed` (`interrupted`);
  `WAA_BACKEND=go` on the controller (no Camoufox download; `check-deps` skipped by D18), no proxy (proxy check skipped); [rev]
  `LANG=zh_CN.UTF-8` and `TZ=Asia/Shanghai` in the controller process environment so `write-launch-env` has values. The bundle
  source = the test binary + a stub `start.sh` + `.env.example`, [rev] built with `BundleOptions{GzipLevel: gzip.NoCompression}`
  (the real ~112 MiB race test binary; it must be the shipped binary so the version check matches).
- Run: `POST …/provision/retry` (no password) → steps 6–16 run through the production code: `install-bundle`, `write-env`,
  `write-node-json`, `write-launch-env`, `enable`, `start` (child starts inert), `read-admin-token`, `connect`, sync, nice.
- Assertions: record `ready`; derived state `ready`; [rev] the row has no alert (the shipped binary is the running one, so the
  version matches); `NodeStatus` from the child has `host`, `accounts.total == 0`, `browser_nice` = 5, `listen_loopback=true`;
  [rev] the child's `/proc/<pid>/environ` has `LANG=zh_CN.UTF-8`, `TZ=Asia/Shanghai` and no `LC_ALL` (D25: `env -i` plus
  `watchdog.conf`); the child's output has L1, L50 [rev] and L54, no `admin_token=`, no `自动启动`, no `没有可用账户`, no
  `DATA RACE`, no upstream-call marker; the controller's `accounts.json` records are all `owner=local` and `local_accounts`
  unchanged (G2); a controller save of `REQUEST_TIMEOUT` reaches the child's `.env` (sync); node view `GET /api/status` with
  `X-Cluster-Node` answers the child's status, `GET /api/config` shows no node API key, `/api/vault` stays local, [rev] `/api/events`
  carries no `admin_token=`; restart through `POST …/restart` → state `restarting`, child restarted (new pid), state back to
  `ready` with a later boot instant (D61), nice re-delivered; delete → `stop`, `disable`, `wipe`, `revoke-self` (the temp
  authorized_keys loses the line), record and secrets gone. A final walk of the temp tree [rev] including the child's `logs/`
  finds no node token outside `secrets/nodes/` and the child's `runtime/cluster/node.json`, no API key outside the two
  `.env`-related places, no admin token outside `.admin-token` and `secrets/`.

Docs:
- **docs/protocol.md** "多服务器：管理接口与节点内部接口": the C3 admin endpoints with request/response JSON and every error code of
  §0.8; the node-view rules (selector, matrix summary, header allowlists, redaction, refusals); `node-settings`; the `NodeStatus` and
  `StatusRequest` additions and the acknowledgement rule; the dispatcher verbs and exit codes; the `cluster` admin event.
- **docs/development.md**: new section "多服务器 SSH 通道、装机与节点查看（C3）" — code locations (`internal/cluster` additions,
  `internal/cluster/fleet`, `fleet/sshtest`, the app files), the package rule (D2), lock order (`clusterSwitchMu → envSaveMu → mu`
  unchanged; `stateWriteMu → controller.mu`; `fleet.mu` leaf; `fleetNode.op` (TryLock) → `stateWriteMu`; the fleet stops before the
  registrar), the password lifetime, redaction, the state machine and thresholds, sync triggers and debounce, renice rules
  (per-thread, only raises, autogroup note: the browsers share the node process's autogroup, so nice orders them below the node
  process; other sessions such as sshd are separate autogroups and keep their share), the off byte-identity guards (four layers,
  `TestClusterOffC3Surfaces`, the child test), the known limits (§12), and the deviations from P/D (D-list short form).
- **docs/cluster.md**: status line; §3.3 (algorithm pinning, pin before login), §4.1 (16 steps, read-admin-token after start, X30,
  X31, glibc fallback), §6.2 (scaling rule), §9.1 (nice via `node-settings`, capacity via sync), §9.2 (matrix additions, readonly
  settings, playground hidden in C3), §11 (file list).
- **docs/cluster-plan.md**: progress note "C3 已完成" with the deviations (D1, D2, D9–D11, D21–D24, D26, D29–D33, [rev] D49–D63,
  X6) and App. A/B status.
- **docs/handoff.md**: §0/§2 status; [rev] §4 item 6: mark the C3 bullets done (each with the D-number that did it), **keep** every
  C4 and C5 bullet already there (handoff.md:180-181: entry-guard staging, `Direct`/`Group`, staged commit/discard, `auth-update`,
  `owner`, migration out/bundle/in with `cluster_migrating`, `setClusterPorts`, migration journal and `.incoming` recovery, moving
  out running `unowned` accounts, tombstones, lifting the node-side delete refusal, the `refreshGateLocked` staging limitation, no
  per-entry pause lines for port-less nodes, C5 stale move after restart and `auth-files.json.cluster-hold`), and append the new
  items of §14; item 7 keeps its second half (the overload-brake and quota-gate read), which §14 now also lists; §5 next step C4;
  the real-machine checklist results once the user has run §11.
- Final cross-check of README.md, README_en.md, .env.example, docs/logging.md (count assertion green).
- [rev] **Hand-back (outside the repo)**: `/home/user/claude-work/c3/acceptance-guide.md`, the Chinese paste guide made from §11
  (one variable block, then numbered steps with exact commands, the expected output, and a "发回给我" line per step: step number,
  ✓/✗ and the step's error text; never `provision.json`, which holds IP addresses).

### Tests
`TestClusterLogLinesDocumented` final count; `TestClusterProvisionTwoProcess`.

---

## 11. Real-machine acceptance on the user's fresh Ubuntu 22.04 server [rev]

[rev] Rewritten after the testability critique (#7–#9, #15–#17, #22) and security #14. Run after all ten commits pass the gates and
`offlayers.sh`. The user gets this section as a Chinese paste guide (`/home/user/claude-work/c3/acceptance-guide.md`, commit 10
hand-back); the commands below are the ones it contains. Rules for the guide: one variable block at the top, every later command
uses only `"$C"`, `"$D"`, `"$NODE_IP"`, `"$SSH_PORT"`, `"$NODE_PORT"`, `"$CPORT"` (no `<…>` placeholders, which bash reads as
redirections); passwords are read with `read -rs` and only ever passed through a pipe, never as an argument; each step ends with
what to send back (step number, ✓ or ✗, the step's error text). Never send `provision.json`, logs or the server's address.

Machines (Q1, recommended (a)): the **controller** is the old server once the merge has run and its rollback is no longer needed
(idle, 0 accounts, same BT layout `/www/wwwroot/Chat2API/build`, Camoufox backend); the **node** is the fresh Ubuntu 22.04
server; the **production** server (the one serving all accounts after the merge) is only read with `ps` in step 16 and is never
changed. Under Q1 (b) a temporary controller needs the same `.env` proxy settings as production (or steps 8 and 19 cannot pass),
and the node is deleted on it (step 33) before the temporary machine is discarded (D51).

```bash
# 主控上（以运行程序的用户）
C=/www/wwwroot/Chat2API/build                     # 主控程序目录
CPORT=$(sed -n 's/^LISTEN_ADDR=.*:\([0-9]*\)$/\1/p' "$C/.env"); CPORT=${CPORT:-2048}
NODE_IP=…                                         # 新服务器的 IP（只填在这里，不要发给任何人）
SSH_PORT=22
# 新服务器上（root）
D=/opt/aistudio2api                               # 安装目录（向导里的默认值）
NODE_PORT=2048                                    # 装好后服务器页显示的节点端口
```

**Preparation**
0. Provider: take a snapshot of the fresh server (one-click clean rerun). In the security group / firewall allow TCP
   `$SSH_PORT` from the controller's public IP.
1. Node pre-check (provider web console or SSH as root):
   ```bash
   head -3 /etc/os-release; uname -m; df -h /opt | tail -1
   sshd -T 2>/dev/null | grep -E '^(port|permitrootlogin|passwordauthentication|kbdinteractiveauthentication) '
   cloud-init status --wait 2>/dev/null; while pgrep -x apt-get >/dev/null || pgrep -x dpkg >/dev/null || pgrep -f unattended-upgr >/dev/null; do sleep 10; done; echo apt空闲
   curl -sSL -r 0-1023 -o /dev/null -w '%{http_code}\n' https://github.com/daijro/camoufox/releases/download/v152.0.4-beta.29/camoufox-152.0.4-beta.29-lin.x86_64.zip
   ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub   # 记下 SHA256:… 这一段，第 6 步要粘贴
   ```
   Expected: Ubuntu 22.04, the controller's architecture, ≥ 10 GB free, `apt空闲`, `206`. If `permitrootlogin` is not `yes` or
   both `passwordauthentication` and `kbdinteractiveauthentication` are `no`, use a sudo user with a password in step 7 (create
   one with `adduser deploy && usermod -aG sudo deploy` and allow password login for it only if needed); do not enable root
   password login just for this. If the curl prints anything but `206`, stop and report it (Camoufox download, §14 C4 item).
2. Controller: reachability and update to the C3 build.
   ```bash
   timeout 5 bash -c "</dev/tcp/$NODE_IP/$SSH_PORT" && echo SSH可达
   cd "$C" && cp -a .env ".env.bak-c3-$(date +%F)" && { [ -d runtime/cluster ] && tar czf "$HOME/cluster-bak-$(date +%F).tgz" runtime/cluster || true; }
   git fetch https://github.com/ald2015-lr/aistudio2api.git main && git reset --hard FETCH_HEAD -- && ./start.sh build && ./start.sh restart   # H §7 (handoff.md:288)
   ```
   (The backup archive contains the controller key once it exists: keep it like a password.)
3. Controller mode on (off-mode pages have no servers tab and `/api/cluster/*` answers 404, so this is a file edit):
   ```bash
   cd "$C" && { grep -q '^CLUSTER_MODE=' .env && sed -i 's/^CLUSTER_MODE=.*/CLUSTER_MODE=controller/' .env || echo 'CLUSTER_MODE=controller' >>.env; } && ./start.sh restart
   curl -s --noproxy '*' -H "X-Admin-Token: $(cat .admin-token)" "http://127.0.0.1:$CPORT/api/cluster/summary"; echo
   ```
   Expected: `"mode":"controller"`; note `local_accounts` (must be the same in step 32). [rev] An idle controller with 0 accounts
   and `AUTO_START=true` retries its own service start every few minutes with an `account_required` warning (the X1 behaviour of
   D1, here on the controller); set `AUTO_START=false` in its `.env` first (before step 2's restart), and put it back when
   accounts return in C4.
4. Proxy provider: add the node's egress IP to the whitelist.
5. If the controller page is opened through plain `http://<IP>`, either open it through HTTPS or `ssh -L` for this run, or tick
   the plaintext acknowledgement in step 7.

**Install (RM1, RM16)**
6. Servers tab → 添加服务器 → `$NODE_IP`, `$SSH_PORT` → 获取指纹 → paste the `SHA256:…` from step 1 into 预期指纹 → it must say
   一致 → 我已核对指纹.
7. User `root` (or the sudo user of step 1), password, install dir `/opt/aistudio2api`, name; leave "装完关闭 root 密码登录",
   "防火墙只放行主控" and "主控的公网 IP 会变" unticked.
8. Watch the 16 steps. Expected: all `done`; `check-deps` done (Camoufox backend); `proxy-check` done with 3 samples; `env-parity`
   done with or without warnings; time from submit to `connect` done ≤ 15 min excluding the Camoufox download (the page shows
   per-step durations; the controller log has L35 with `用时=`). Node detail → 预检 lists the parsed `sshd -T` values (RM16); on the
   node `dpkg -l earlyoom | tail -1` starts with `ii`. A failure: read the step's error and output, fix (whitelist, universe,
   disk …), press 重试 (password again only for root steps); send back the step number and its error text.

**Security checks**
9. Sentinel (RM2). Node (root), then controller (program user):
   ```bash
   read -rsp '输入刚才用过的密码（不显示）: ' PW; echo
   grep -rlaF -f <(printf '%s\n' "$PW") "$D" /usr/local/lib/aistudio2api /etc/default /etc/ssh /var/log /tmp 2>/dev/null; echo "grep 退出码=$?"
   journalctl --since -2d 2>/dev/null | grep -cF -f <(printf '%s\n' "$PW")
   unset PW
   ```
   ```bash
   read -rsp '输入刚才用过的密码（不显示）: ' PW; echo
   grep -rlaF -f <(printf '%s\n' "$PW") "$C/runtime" "$C/logs" "$C/.env" /tmp /www/wwwlogs 2>/dev/null; echo "grep 退出码=$?"
   unset PW
   ```
   Expected: no file listed; exit code 1 (or 2 when only unreadable or vanished files were skipped and nothing is listed); count
   `0`. Then change the node user's password (`passwd`): it travelled once.
10. Dispatcher refuses a shell (RM3), controller:
    ```bash
    cd "$C"; K=runtime/cluster/secrets/controller_ed25519; KH=runtime/cluster/known_hosts
    O=(-i "$K" -o IdentitiesOnly=yes -o UserKnownHostsFile="$KH" -o StrictHostKeyChecking=yes -p "$SSH_PORT")
    ssh "${O[@]}" aistudio@"$NODE_IP" 'bash -c id'; echo "退出码=$?"
    ssh "${O[@]}" -t aistudio@"$NODE_IP" status; echo "退出码=$?"
    ssh "${O[@]}" -s aistudio@"$NODE_IP" sftp; echo "退出码=$?"
    ```
    Expected: `退出码=64` for `bash -c id` and for sftp; the `-t` line prints `PTY allocation request failed` and then the status
    JSON (exit 0).
11. Forwarding limits (RM4), same shell:
    ```bash
    ssh "${O[@]}" -f -o ExitOnForwardFailure=yes -N -L 18080:127.0.0.1:$NODE_PORT aistudio@"$NODE_IP" && curl -s --noproxy '*' --max-time 5 http://127.0.0.1:18080/health; echo; pkill -f 'L 18080:127.0.0.1'
    ssh "${O[@]}" -o ExitOnForwardFailure=yes -N -L 18022:127.0.0.1:22 aistudio@"$NODE_IP" & sleep 5; curl -s --noproxy '*' --max-time 3 telnet://127.0.0.1:18022 </dev/null; pkill -f 'L 18022:127.0.0.1'
    ssh "${O[@]}" -o ExitOnForwardFailure=yes -N -R 18081:127.0.0.1:22 aistudio@"$NODE_IP"; echo "退出码=$?"
    ```
    Expected: `{"status":"ok"}`; for port 22 the ssh client prints `administratively prohibited`; the `-R` line prints
    `remote port forwarding failed` and a non-zero exit code.
12. Key line (D52), node: `grep aistudio2api-controller "$D/.ssh/authorized_keys" | grep -o 'from="[^"]*"'` → exactly one line
    with the controller's public IP.
13. Modes (RM5): controller `cd "$C"; stat -c '%a %U %n' runtime/cluster runtime/cluster/secrets runtime/cluster/secrets/* runtime/cluster/secrets/nodes/* runtime/cluster/known_hosts runtime/cluster/audit.jsonl`
    → directories `700`, files `600`. Node: `stat -c '%a %U %n' "$D" "$D/.env" "$D/.admin-token" "$D/runtime/cluster" "$D/runtime/cluster/node.json" "$D/.ssh" "$D/.ssh/authorized_keys" /usr/local/lib/aistudio2api/cluster-ctl`
    → `750 aistudio`, `600`, `600`, `700`, `600`, `700`, `600`, `755 root`; `id aistudio` shows only the `aistudio` group.
14. Loopback and cron (RM11), node: `ss -ltnp | grep aistudio2api` shows only `127.0.0.1:$NODE_PORT`; `crontab -l -u aistudio`
    has the three lines ending in `# aistudio2api-autostart`; `systemctl is-active cron` → `active`.

**System setup**
15. earlyoom (RM6), node: `systemctl status earlyoom --no-pager -l | head -20` contains `mem <= 8.00%` and `swap <= 50.00%`;
    `cat /etc/default/earlyoom` is the single `EARLYOOM_ARGS=…` line.
16. Process names (RM6, needs running browsers): on the **production** server, read-only:
    `ps -eo comm | grep -E '^(Web Content|Isolated Web Co|camoufox-bin)$' | sort | uniq -c` lists those names.
17. sysstat (RM7): ≥ 10 minutes after install, node `sar -r | tail -3` shows data rows.
18. Parity (RM8): node detail → 环境一致性 has no warning, or lists exactly the differing packages; optional manual check
    `fc-list | sort | sha256sum` on both machines.
19. Proxy (RM9): node detail → 抽测代理 shows 3 ports, each with both paths OK.
20. Host metrics: node `nproc; free -m | sed -n 2p; df -m "$D" | tail -1` against the row's CPU, memory and disk (same values
    within rounding).
21. Capacity push: node `grep -E '^(MAX_ACTIVE_WORKERS|WARM_WORKER_LIMIT|WARM_STARTUP_CONCURRENCY|ULTRA_|PRO_|EXTRA_)' "$D/.env"` —
    the MAX values add up to the row's capacity − 4; set 容量覆盖 to 20 → within ~10 s the MAX values add up to 16; set it back to 0.
22. Launch environment: node `tr '\0' '\n' </proc/$(cat "$D/run/aistudio2api.pid")/environ | grep -E '^(LANG|LC_ALL|TZ)='`
    against the controller's `tr '\0' '\n' </proc/$(cat "$C/run/aistudio2api.pid")/environ | grep -E '^(LANG|LC_ALL|TZ)='` (same
    values; no `LC_ALL=C` on the node).

**Operation**
23. Node view: top bar 查看 → the node. 日志 shows `集群节点：等待主控分配`, the L54 login line without a token, and after step 27
    `集群节点：浏览器优先级已更新`; no line contains `admin_token=`; 账户 is empty; 设置 is read-only with the API key masked; the
    playground and 资料与家庭组 tabs are hidden; 用量 → CSV download works. Back to 本机.
24. Settings sync (RM15, first half): controller settings → change 请求超时 (`REQUEST_TIMEOUT`) → save; within ~5 s node view →
    设置 shows the new value. Change it back.
25. Restart-required flag (RM15, second half; only on an idle controller, Q1 (a)/(b)): change `WAA_BACKEND` from camoufox to go →
    save → the node row shows 需要重启 and node detail lists `waa_backend`; change it back to camoufox → save → the flag clears.
26. Restart (RM12): servers tab → 重启 → state 重启中 → 就绪 within ~2 minutes, no 疑似失联/失联 alert.
27. Nice: servers tab → 多服务器设置 → `CLUSTER_BROWSER_NICE` 7 → save; node detail shows nice 7 (节点已确认).
28. Controller restart (RM13): `cd "$C" && ./start.sh restart` → the row returns to 就绪 within 30 s, nothing asks for a password,
    the controller log has no `主机密钥与登记的不同`.
29. Node reboot: node `reboot` → within 5 minutes the row returns to 就绪 without a password (cron `@reboot` works).
30. Optional (X36): 多服务器设置 → 关闭主控模式 → the node keeps running (node `ss -ltn | grep ":$NODE_PORT "`); turn controller mode
    back on as in step 3 → the row returns to 就绪.
31. Reveal-admin (RM14): 显示直连管理地址 → on your own computer run the shown `ssh -N -L 22048:127.0.0.1:…` (your own SSH login to
    the node) and open the shown `http://n-….localhost:22048/?admin_token=…` → the node's page with the banner `本机是集群节点 n-…`.
    Then reload the controller page in the same browser: it is still logged in (D22/D60). Close the tunnel.
32. No accounts moved (G2): node row accounts 0; step 3's `curl` shows the same `local_accounts`.

**Optional (RM17)** — only if you log in to the node with an SSH key, never with the root password only: delete the node
(step 33), re-add it with "装完关闭 root 密码登录" ticked, then node `sshd -T -C user=root,host=localhost,addr=127.0.0.1 | grep permitrootlogin`
→ `permitrootlogin without-password`.

**Delete (RM10)**
33. 删除 (wipe ticked). Node: `grep -c aistudio2api-controller "$D/.ssh/authorized_keys"` → 0; `ls -A "$D"` has no `auth`,
    `runtime`, `.env`, `.admin-token`, `logs`, `run`. Leftovers (root-owned, B32): user `aistudio`, `/usr/local/lib/aistudio2api/`,
    the program files in `$D`, packages, `/etc/default/earlyoom`, sysstat enabled. Under Q1 (a), add the node again afterwards
    (the second install exercises the `ours` path and keeps the node for C4); under Q1 (b) leave it deleted.

**Rollback** [rev]
- Order: delete every node from the servers tab first (`force=1` when unreachable) — a C2 binary cannot delete nodes, and nodes
  left behind keep running under cron with the controller key installed; then turn controller mode off; then deploy the previous
  commit on the controller: `cd "$C" && git reset --hard <上一个版本的提交> && ./start.sh build && ./start.sh restart`.
- Full removal on the node, as root, only if wanted (or restore the step 0 snapshot):
  ```bash
  D=/opt/aistudio2api; SSH_PORT=22
  [ -f "$D/start.sh" ] && id aistudio >/dev/null 2>&1 || { echo 不是安装目录或没有 aistudio 用户; exit 1; }
  sudo -u aistudio "$D/start.sh" stop; sudo -u aistudio "$D/start.sh" disable
  pkill -u aistudio; sleep 2; pkill -9 -u aistudio; crontab -r -u aistudio 2>/dev/null
  userdel aistudio && rm -rf -- "$D" /usr/local/lib/aistudio2api
  [ -f /etc/ssh/sshd_config.d/00-aistudio2api.conf ] && rm -f /etc/ssh/sshd_config.d/00-aistudio2api.conf && systemctl reload ssh
  command -v ufw >/dev/null && ufw status numbered | grep -q "$SSH_PORT/tcp" && echo '如勾选过“防火墙只放行主控”，用 ufw delete 删掉那条规则'
  ```
- Controller: `.env.bak-c3-*` from step 2 restores the settings; `runtime/cluster/` may stay or be removed after the nodes are
  deleted.

## 12. Known limits (state them in docs/development.md)

1. No node is claimed in C3 (D1): nodes run inert with 0 accounts; capacity limits sit in the node `.env` unused; renice has nothing
   to act on until C4 starts browsers on nodes; RM6's process names are checked [rev] read-only on the production server.
2. The password wipe is best effort: Go strings inside the SSH library and the HTTP server's buffers cannot be zeroed.
3. The controller key equals code execution as `aistudio` on every node; no key rotation (X16; C5). [rev] `from=` (D52) limits
   where it can be used; a copy of the key used from the controller's own address still works.
4. Plaintext detection relies on the browser's `Origin`; behind nginx the audit `from` is always 127.0.0.1 [rev] and `via` is
   whatever nginx forwarded (client-supplied, untrusted).
5. Ubuntu 22.04 only, same architecture only (D36); preflight refuses everything else. [rev] Install directories only under
   `/opt`, `/srv`, `/data`, `/www/wwwroot` with root-owned ancestors (D50).
6. Delete leaves root-owned items behind (B32); a node [rev] without `key_installed` is deleted locally only and may keep what the
   root script already did.
7. Bandwidth is measured from the bundle upload only; RTT from SSH keepalive round trips.
8. Parity is system level; the browser-level fingerprint comparison stays manual (N15).
9. glibc fallback is manual (D23).
10. `NodeStatus.accounts` counts pool membership, not Free/Pro/Ultra tiers (D13).
11. Unacknowledged port reports and the applied nice live in the node's memory; a node restart loses the reports (empty in C3) and
    the nice until the next poll re-sends it.
12. Status calls `AdminStatus` every 5 s on each node (cheap with 0 accounts; C4 must re-measure).
13. Node view: no `/media/` links, playground hidden, settings read-only, account create/import/delete refused until C4; [rev]
    answers are data only (no HTML from a node is ever rendered in the controller's origin).
14. The off-mode page makes one extra 404 request (D41); [rev] browsers show it as a red network line in devtools.
15. A process restart through `cluster-ctl restart` holds the control connection's session up to ~7 minutes (start.sh waits);
    [rev] if the session dies, start.sh still finishes (own session, D25) and the op reports the failure.
16. Hot disable is allowed while nodes exist; they keep running inert and unmanaged until the controller is re-enabled or they are
    deleted (X36; the settings card warns).
17. The "本机" row capacity is a reference; the controller's own limits are never changed (D42).
18. The 2000-channel load test of the API pool and sshd fd limits are C4.
19. Nice ordering works inside the node process's autogroup (browsers inherit it); it does not change the share between that
    autogroup and other sessions.
20. The page shows the node ID, not the name, on the node's own banner (D43).
21. Camoufox is downloaded by the node from GitHub's release CDN; a node without access fails at `start` ([rev] checked before the
    run by Q2's `curl`, expected `206`).
22. [rev] Cross-process tests (provisioning e2e, sentinel, dispatcher) are Linux-only. The e2e ships the ~112 MiB race test binary
    uncompressed and runs only in `load-e2e-5`, not in `load-flake-100`; every other provisioning test ships a copy of
    `/bin/sleep`. The measured cost of the `internal/app` and `fleet` `-race` runs is restated in docs/development.md after commit
    10 (estimate before measuring: + 1–2 min for `internal/app`, ~1–2 min for `fleet`).
23. [rev] When the controller's public IP changes, every node shows 主控密钥被拒绝 until it is re-authorized with its password
    (D52, D63); ticking "主控的公网 IP 会变" at add avoids this at the cost of `from=`.
24. [rev] Re-pinning a changed host key needs the fingerprint from the provider's console (D63); there is no "accept anyway" path.
25. [rev] reveal-admin's address `n-….localhost` needs a browser that resolves `*.localhost` (Chrome, Edge, Firefox); Safari needs a
    hosts line (D22).
26. [rev] The fakes (sshtest, fake sudo, stubs) do not model everything (§4 list); `TestRealSSHDIntegration` covers the key line,
    forced command and forwarding where `/usr/sbin/sshd` exists, and the rest is checked only in §11.

## 13. Risks and rollback

| Risk | Mitigation |
|---|---|
| Off-mode drift (new routes, headers, keys, goroutines, files) | four layers (§0.10), `TestClusterOffC3Surfaces`, child test file checks, the in-process counter, import rules, `clusterControl` off pass-through untouched, [rev] `TestAdminCookieNameOff` |
| Password leak | `SecretBytes`, own body reader, redaction before storage ([rev] whole lines, encoded forms, D54), sentinel full-tree test ([rev] special characters, five scenarios), no endpoint returns it, wiped after `verify-key`, [rev] never fed to bash (D56), no PTY |
| Wrong host (MITM at first contact) | two-step fingerprint; [rev] expected fingerprint from the console as the normal path, audited "cannot verify" tick; pin before login; strict thereafter; re-pin only with the console fingerprint and the password (D63) |
| [rev] aistudio → root on the node | root never writes below the install dir (D49), allow-listed install dir with root-owned ancestors (D50), pre-existing user without groups or sudo (D55); `TestRootSetupSymlinkSafe` |
| [rev] Node → controller (cookie, script, memory) | `<node_id>.localhost` and per-node cookie name (D22, D60); node-view Content-Type allowlist and CSP sandbox (D29); bounded and validated node data (D53) |
| [rev] Stolen controller key (BT backups) | `from=` (D52); one controller per node (D51); README: exclude `runtime/` from backups |
| Locking the user out of the server | both sshd/ufw options default off; `sshd -t` before reload, verify with `sshd -T`, revert when ineffective; ufw never enabled; sshd never restarted |
| Remote command injection | dispatcher whole-string regex, verb regexes on both sides, templates with `q` only, stdin for every payload; injection tables on both sides |
| A long apt run or a slow mirror | `DPkg::Lock::Timeout=600`; every step idempotent; retry resumes; [rev] §11 step 1 waits for cloud-init and apt first |
| [rev] apt children eating the script (needrestart, debconf, ucf) | `main </dev/null`, `NEEDRESTART_MODE=l`, `UCF_FORCE_CONFFOLD=1` (D57); test 5.6b |
| [rev] Provider SSH defaults (no root password login, password auth off, security group) | §11 step 0/1 checks and the sudo branch; sudo path tested with `env_reset` (D58) |
| Camoufox download failing or slow | [rev] `start` deadline 35 min, early failure after 3 dead polls, redacted start output with the log tail; Q2 checks the release asset (`206`) before the run |
| The controller binary not runnable on the node (glibc) | preflight check with the D23 instruction |
| Sync overwriting node-only keys | node-only keys dropped from the overlay; the node refuses them anyway (409); tests 7.4 |
| Lost provisioning state on restart | `provision.json` after every transition; `interrupted` marking at fleet start |
| Two writers of `state.json` | `stateWriteMu`; fleet stops before the registrar and `markDisabled` |
| Unbounded goroutines on disable | fleet `wg`, test 6.1; [rev] keepalive single flight (D59) |
| [rev] Locale drift of controller-started nodes | `env -i` + own session for start.sh (D25); e2e checks the child's `LANG`/`TZ`; §11 step 22 |
| [rev] Fakes drifting from OpenSSH/sudo | `TestRealSSHDIntegration`; fake-sudo modes and `env_reset`; documented gaps (§4) |
| [rev] synctest incompatibilities with x/crypto | `sshtest.Pipe`, single-flight keepalive, `TestPipeHandshakeInBubble`; mutation runs with `-timeout 2m` |
| [rev] CI and load-rerun time | no compression in tests, tiny binary except the e2e, e2e only in `load-e2e-5` |
| [rev] A failed acceptance leaving a half-configured server | provider snapshot (§11 step 0); guarded removal block (§11 Rollback) |

Rollback: §11 "Rollback" [rev] (delete nodes first, then controller mode off, then the previous build).

## 14. Carry-overs for C4/C5 (copy into handoff §4)

[rev] These are **appended** to handoff §4 item 6; its existing C4/C5 bullets (handoff.md:180-181) stay (commit 10 docs).

- **C4 must**: the claim client (empty → first real assignment; 409 `node_busy` retry; timeouts covering assembly, Camoufox download
  and the AUTO_START start; re-claim when `assign_digest` ≠ `Tables.Digest`); `browser_nice` in the claim (keep `node-settings` as
  the channel between claims); `settings_digest` use or removal; the `waiting_claim`/`running` states become reachable; consume and
  acknowledge `excluded_new`/`auto_moves` (D14; today the controller only records them in memory and acknowledges); "装完自动分配" acts;
  node-view account create/import/delete become cluster flows (lift 409 `cluster_feature_pending`); the playground in node view
  with the "经主控分发" label; Free/Pro/Ultra tier counts if the servers table needs them; re-measure the status cost
  (`AdminStatus` per 5 s per node); the 2000-channel API pool load test and sshd fd limits; `X-Cluster-Token` in the trace
  blacklist; forwarding, fast-fail and new `X-Cluster-Retryable` values; whether the controller renices its own browsers;
  Camoufox transfer from the controller if nodes cannot reach GitHub (Q2's `curl`); [rev] read the node's per-(partition, model)
  overload-brake state (`probe_gate` `Snapshot`), later the quota-probe gate (handoff §4 item 7); [rev] no account is assigned to a
  node in `host_key_changed`, `key_refused`, `restarting` or with `node_bad_status`; [rev] account cookies travel only to nodes
  whose `fingerprint_verified` is true or whose unverified state the user re-confirmed; [rev] node-view and claim actions that
  move accounts are audited like D39.
- **C5**: single-node update and rollback through `install-bundle`/`rollback` on a running node; key rotation (a dispatcher verb
  to add a key line); `pull-account`; per-key capacity overrides on top of D33's single number; detach from cluster and the
  `auth-files.json.cluster-hold` restore; force evacuation; [rev] an update must keep `from=`, `permitlisten` and D49's rule.
- **Later**: Ubuntu 24.04 (`libasound2t64`) and other distributions; a browser-level parity check.

## 15. Questions for the user (中文) [rev]

[rev] 修订后只留 4 个问题（编号沿用原来的 Q1、Q2、Q8、Q14；原来的 Q3、Q5～Q7、Q9～Q13 由规格直接定，见 §15.B；Q4 并进 Q2）。
每个问题都可以回答“按推荐”。标 ★ 的会改代码。

**Q1 这次验收用哪台机器当主控？**（新开的 Ubuntu 22.04 服务器当节点，下面叫“节点机”）
先确认一件事：把老服务器的账户全部搬到现在那台生产机的合并脚本跑完了吗？老服务器现在是不是空着、也不需要再回滚？
- (a) 老服务器（合并已完成、不再回滚时）：它本来就是以后的主控，目录、后端都和生产一样，验收结果最可信；生产机只读看一次进程名，不改动。
- (b) 临时找一台机器当主控：要装好程序、配上和生产一样的代理设置；验收完在它上面删掉节点再丢弃；C4 时用老服务器重新添加节点（再输一次密码）。
- (c) 现在跑全部账户的生产机：不推荐（要重启生产服务，还会在生产机上生成 SSH 密钥）。

**推荐 (a)**；合并还没跑或还要留着回滚，就选 (b)。

**Q2 请在两台机器上各粘贴一段命令，把输出发回给我**（输出里没有密码；节点机的 IP 不用发）
主控（老服务器）：
```bash
cd /www/wwwroot/Chat2API/build
head -3 /etc/os-release; uname -m; ldd --version | head -1; go version
command -v file >/dev/null && file aistudio2api; command -v dpkg fc-list
```
节点机（root）：
```bash
head -3 /etc/os-release; uname -m; df -h /opt | tail -1
sshd -T | grep -E '^(port|permitrootlogin|passwordauthentication|kbdinteractiveauthentication) '
curl -sSL -r 0-1023 -o /dev/null -w '%{http_code}\n' https://github.com/daijro/camoufox/releases/download/v152.0.4-beta.29/camoufox-152.0.4-beta.29-lin.x86_64.zip
```
用来判断：主控的程序能不能直接在节点机上跑；节点机能不能用 root 加密码登录（不能就改用一个带 sudo 的用户）；节点机能不能下载 Camoufox（最后一行应是 `206`，不是的话要加“主控把 Camoufox 传过去”，约多 6～8 小时）。没有推荐，请发输出。

**Q8 ★ “显示节点直连管理地址”会在页面上完整显示节点的管理令牌，可以吗？**
要点一下才显示、只显示这一次、记审计；地址用 `n-….localhost`，不会和主控的登录混在一起。这是“密钥只显示后 4 位”规则的唯一例外。
- (a) 可以；(b) 不显示令牌，只给 `ssh -L` 命令，令牌你自己到节点上看 `.admin-token`。

**推荐 (a)**。选 (b) 只改提交 6、9 各一处。

**Q14 工作量：修订后估约 205～255 小时（约 26～32 人日；门禁跑机器的时间另算在日历时间里），计划写的是 5～6 人日。全量做还是砍？**
三份复查加进来的安全修改（root 不碰 aistudio 的目录、sudo 不让密码进 bash、主机密钥变了要核对控制台指纹、密钥只认主控的 IP 等）不能砍。可以砍的：
- (a) “查看节点”挪到 C4：约少 24～30 小时；
- (b) 浏览器优先级（renice 与 node-settings）挪到 C4：约少 11～13 小时（C3 的节点上还没有浏览器）；
- (c) 端口变化的“确认收到”挪到 C4：约少 4～5 小时。

**推荐全量做**。

**需要你提前做的事（不是问题）**
1. 代理商后台把节点机的出口 IP 加进白名单（否则装机第 15 步“抽测代理”失败）。
2. 云服务商的安全组放行：主控的公网 IP → 节点机的 SSH 端口。
3. 准备好在服务商控制台（网页终端）里看节点机的指纹：`ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub`，添加时要粘贴。
4. 节点机开好后先拍一个快照，验收出问题可以一键恢复重来。
5. 宝塔的网站备份或计划任务如果备份整个 `/www/wwwroot/Chat2API`，请排除 `build/runtime/`，或者把备份当密码保管（主控的 SSH 私钥在里面）。
6. 验收结束后改一次节点机上用过的密码。

[rev] Old question numbers used in the body other than Q1, Q2, Q8 and Q14 point to their §15.B row (B27–B35).

### 15.B Recommended defaults (no user input needed; reviewers may challenge)

| # | Default |
|---|---|
| B1 | D2 package split and import rules. |
| B2 | D4/D5/D6 storage and partial-update rules for the four keys; C2 shapes keep C2 answers. |
| B3 | D8 strict renderer only for the node `.env`; page saves unchanged. |
| B4 | D10 nice only through `node-settings`, echo-based. |
| B5 | D11 renice per thread, descendants only, only raises. |
| B6 | D12 protocol stays 1.0, additive fields omitted when empty. |
| B7 | D14 sequence numbers on the pool's report lists, `ack_seq` in the status request. |
| B8 | D16 thresholds: 3 failures → suspect, 90 s → lost, 2 successes to recover; [rev] `restarting` during a restart op. |
| B9 | D17 version compared with the shipped binary. |
| B10 | D18 step list, retry from `login` for root steps, `interrupted` on restart/disable. |
| B11 | D19/D20 algorithm pinning and pin-before-login. |
| B12 | D24 deterministic bundle, cache of 3, bandwidth from the upload. |
| B13 | D25 dispatcher details (`$0`-relative conf, user check, `wipe` scope, no `pull-account`, [rev] clean start.sh environment). |
| B14 | D26/D27 async ops with one lock per node; delete rules. |
| B15 | D29/D30 node-view allowlists, refusals and redaction. |
| B16 | D31 servers tab hosts the keys; `SettingsPanel.vue` untouched. |
| B17 | D33 one-number capacity override through `PUT …/capacity`. |
| B18 | D34 scaling and the small-host rule. |
| B19 | D35 proxy check through the node's own sampler. |
| B20 | D36 Ubuntu 22.04 only. |
| B21 | D37/D38 earlyoom universe check; `00-` drop-in with verification and revert. |
| B22 | D39 audit actions and rotation. |
| B23 | D41 the off page's single probe. |
| B24 | D44 no addresses in log lines. |
| B25 | D47 auto-assign unticked and disabled. |
| B26 | D48 sync debounce 2 s, ≤ 1 boot/reconnect sync per 30 s. |
| B27 [rev] | former Q7: the settings sync includes `OVERLOAD_RETRY`, `OVERLOAD_PAUSE`, `QUOTA_PROBE_LIMIT` (one value for the cluster; split later if needed). |
| B28 [rev] | former Q5: default install dir `/opt/aistudio2api` (the wizard lets the user change it within D50's allow-list). |
| B29 [rev] | former Q3: D21 (secure = `https` or a loopback host in the browser's address; otherwise the plaintext tick). |
| B30 [rev] | former Q6: D1, no claim in C3 (the task says nodes carry 0 accounts at the end of C3). |
| B31 [rev] | former Q9: D23, manual `aistudio2api-node` build; the controller already has Go because `./start.sh build` compiles there. |
| B32 [rev] | former Q12: delete leaves root-owned items; the page and README list them; §11 has the guarded removal block. |
| B33 [rev] | former Q13: D32, the playground tab hidden in node view until C4. |
| B34 [rev] | former Q11: a hand-switched-off controller only logs (L25); no page hint in C3. |
| B35 [rev] | former Q10: README recommends excluding `runtime/` from BT backups; also listed under "需要你提前做的事". |
| B36 [rev] | D63: re-pin needs the console fingerprint and the password (R HK5); the security critique's suggested question is not asked because the requirement already says so. |
| B37 [rev] | D52: `from=` on by default with an opt-out tick; the suggested question is not asked because the opt-out covers a controller behind a changing address. |
| B38 [rev] | D49–D51, D53–D62 as written (each is a fix of a verified finding, §17). |

## 16. Effort (hours, including each commit's tests and docs) [rev]

| Commit | Hours (first draft → revised) |
|---|---|
| 1 keys, partial settings API, strict renderer, [rev] invalid-mode handling | 7–9 → 8–10 |
| 2 shared types, capacity, hoststat, procscan, secrets, redaction, state derivation, [rev] allow-list, encoded forms, status validation | 9–11 → 10–13 |
| 3 node side: status fields, report acknowledgement, node-settings, renice, [rev] node login line and cookie name | 8–10 → 10–12 |
| 4 SSH layer, dispatcher (bash) and its tests, sshtest, [rev] Pipe, single-flight keepalive, clean start.sh environment, real-sshd test, gate scripts | 20–24 → 26–31 |
| 5 scripts, preflight, glibc, bundle, provisioning state machine, audit, [rev] `runuser`, sudo wrapper, stdin isolation, ancestors/groups checks | 15–19 → 19–24 |
| 6 controller registry, provisioning steps, poller, endpoints, sentinel and injection tests, [rev] re-authorization, `from=`, `restarting`, limits | 26–32 → 31–37 |
| 7 capacity push, settings sync, nice delivery, hot reload | 9–11 → 9–11 |
| 8 node view, [rev] response hardening, body masking, audit | 10–13 → 12–15 |
| 9 servers tab, wizard, selector, node settings view, banner, i18n, tests, [rev] `adminWire.ts`, view epoch, new wizard paths | 22–28 → 24–30 |
| 10 two-process e2e, protocol/development/design/plan/handoff docs, [rev] `startNodeViaStub`, Chinese acceptance guide | 10–13 → 12–15 |
| Three review rounds and fixes, gate runs and load reruns (person time; [rev] gate machine time ~12.5–15 h more in calendar time: ~25–30 min per full run × 10 commits × 3 rounds) | 22–28 → 32–40 |
| Supporting the user's real-machine run (§11) and the fixes it finds ([rev] each finding is a fix, a full gate run, a redeploy and a re-run) | 4–8 → 10–18 |
| **Total** | **≈ 162–206 h → [rev] ≈ 205–255 h** (≈ 26–32 person-days); with all three trims of Q14: **≈ 165–210 h** |

The plan's 5–6 days (P:1002-1004) did not budget the in-process SSH server, the bash dispatcher tests, the sentinel and injection
tests on both sides, the e2e child process, the frontend tests, or review rounds (C2 came in at ~2.5–3× its plan, and needed extra
fixer rounds and a third fix round after a failed final, progress.md:225-230). [rev] Q14 trims: (a) node view to C4 −24–30 h;
(b) renice/`node-settings` to C4 −11–13 h; (c) report acknowledgement to C4 −4–5 h.

## 17. Critic dispositions [rev]

Every finding of `critique-security.md` (S), `critique-feasibility.md` (F) and `critique-testability.md` (T), checked against the
code at 85bbd87 (repo untouched). "Accepted" = applied as proposed; "Partly" = applied with the change named; "Rejected" = not
applied, with the reason. Verified evidence is cited where the critic's claim needed checking.

| # | Sev. | Finding | Disposition | Where / reason |
|---|---|---|---|---|
| S1 | major | Root writes into aistudio-owned dirs (symlink → root) | Accepted | D49; Appendix B (`runuser`, `mktemp`, symlink refusal); tests 5.6, 5.6a; M30a |
| S2 | major | Re-pin after host-key change is one click; HK5 dropped | Accepted | D63 (console fingerprint + own-address probe + password, never the unverified tick), D20, §0.6 row, L53, audit `node.repin`; tests 6.12, 6.14; M40a. Suggested question not asked: R HK5 already requires it (B36) |
| S3 | major | reveal-admin on 127.0.0.1 shares the controller's cookie | Accepted | Verified admin_auth.go:145, :197-200. D22 (`<node_id>.localhost`, local port 20000+), D60 (node-mode cookie name); tests 3.10b, 6.27, §0.10 item 7; §11 step 31 |
| S4 | major | Password can reach root bash on the sudo path | Accepted | D56 nonce wrapper and detection with the real command shape; sshtest `nopasswd-bash-only`; special-character sentinel (§0.9 item 9); tests 5.11c, 6.9, 6.17; M30b |
| S5 | major | Node logs carry the full admin token (node view 日志) | Accepted | Verified app.go:278-280. D60 (L54 in node mode only), D29 body masking; tests 3.10a, 8.3a; e2e walks `logs/` |
| S6 | minor | Install-dir deny-list (PATH dirs, /tmp, other homes) | Partly | D50 allow-list + root-owned ancestors. Change: an `empty` dir is still adopted when it is `root:root` and not a symlink (chowning an empty root-owned dir under a root-owned parent is safe); `ours` is never chowned |
| S7 | minor | Other controllers' key lines never removed | Accepted | D51; Appendix B/C; §11 machines note and step 33; test 5.6 |
| S8 | minor | No `from=` on the controller key | Accepted | D52 (default on, audited opt-out), `key_refused` state, L55, re-authorization (D63); tests 6.14a, 6.14b, 4.30. Suggested question not asked: the opt-out covers a changing controller address (B37) |
| S9 | minor | Node-view answers can run script in the controller origin | Partly | Evidence corrected: `nosniff` and `frame-ancestors` are already set on every response (app.go:346-355, §0.6). The real gap (declared `text/html`, `inline`) is fixed as proposed: D29 Content-Type allowlist, `CSP: sandbox`, CSV `attachment`; test 8.3; M51a |
| S10 | minor | No size limits on node data | Partly | D53 caps as proposed. Change: the admin token is validated as 32–128 even-length hex (what `validAdminToken` accepts, admin_token.go:40-46), not only 64 hex |
| S11 | minor | Redactor forms and ordering | Accepted | D54, `LineWriter`; tests 2 (redact rows, `TestLineWriterSplitWrites`), 6.9; M12a |
| S12 | minor | Delete skips revocation after a partial root-setup | Accepted | D26 `key_installed`, `key-installed` marker; tests 5.8a, 6.17a; M40b |
| S13 | minor | Pre-existing `aistudio` groups/sudo unchecked | Partly | D55; stricter than proposed: any supplementary group, uid 0 or any sudo grant is fatal (simpler than a group list) |
| S14 | minor | §11 grep puts the password on a command line | Accepted | §11 step 9 uses `grep -f <(printf …)` |
| S15 | minor | Audit cannot attribute; node-view actions unaudited | Accepted | D39 `via` (untrusted) and `nodeview.<method>`; test 8.3b |
| S16 | minor | Offline gate runs script tests as root | Partly | §0.4: root-setup/preflight script tests run de-privileged through `setpriv` (65534) plus the static `$ROOT` test 5.5a. Dispatcher tests stay as the current user: they only touch the temp install dir, which test 4.28 checks statically; a private mount namespace was not chosen (harder to keep portable to CI) |
| S17 | nit | `-R` re-enabled by `port-forwarding` | Accepted | D52 `permitlisten="127.0.0.1:1"`, §0.9 item 3; tests 4.4, 4.30; §11 steps 10–11 (`-R`, `-t`, sftp) |
| S18 | nit | Fixed PATH vs PATH stubs | Accepted | D25 `TEST_PATH_PREFIX` in the root-owned conf; "reads no environment variable" rule; test 4.28 (merged with F3/T3) |
| S19 | nit | `SecretBytes` edge cases | Accepted | §0.9 item 1; tests 2 (`DuplicateKey`, `WipeOnError`), 5.11a, 6.7; M12c |
| S20 | nit | `write-env`/`write-node-json` errors must not echo stdin | Accepted | Appendix A rows; tests 4.20, 4.21 |
| S21 | nit | Node strings reach logs unchecked | Accepted | D53, `ValidateNodeStatusStrings`, alert `node_bad_status`; tests 2, 6.19 |
| S22 | nit | Root sessions must never request a PTY | Accepted | D56, §0.9 item 5; `PtyReq` counter; tests 4.14b, 5.11f |
| S23 | nit | Browser handling of the password and revealed token | Accepted | §0.9 item 1, commit 9 wizard and reveal dialog |
| S24 | nit | Probe: duplicate host key, loopback/own addresses | Accepted | D62 with a test-only `allowLocalTargets` (tests dial 127.0.0.1); test 6.11; M40e |
| S25 | nit | D23 revision check is not integrity | Accepted | D23 (`vcs.modified=false`, sha256 printed, trust statement); test 5.16 |
| S26 | nit | knownhosts fails on `net.Pipe` ("pipe") | Accepted | Verified knownhosts.go:348. `sshtest.Pipe` reports `*net.TCPAddr`; no production bypass (§0.4); test 4.29a |
| S27 | — | Dispatcher `LC_ALL=C` leaks into start.sh (locale) | Accepted | Verified start.sh:1183-1206. D25 `env -i` cron-equivalent environment; tests 4.18, e2e environ check; §11 step 22; M24a |
| F1 | major | Keepalive stacks on `globalSentMu` | Accepted | Verified x/crypto mux.go:144-147, :183. D59 single flight; tests 4.11, 4.12; M19b |
| F2 | major | Locale leak into start.sh (PAM `LANG` too) | Accepted | Same fix as S27 (`env -i` clears PAM/AcceptEnv variables as well), umask 022 |
| F3 | major | PATH stubs cannot reach the dispatcher | Accepted | D25 `TEST_PATH_PREFIX`; Appendix A start-up; fixtures in commit 4 tests |
| F4 | major | `bash -s` scripts share stdin with apt children | Partly | D57 `main </dev/null`, `UCF_FORCE_CONFFOLD=1`; test 5.6b; M30c. Change: `NEEDRESTART_MODE=l` (list only) instead of `a`, so the root session never restarts the user's services (T20 suggests `l` too) |
| F5 | major | sudo `env_reset` drops `SSH_CONNECTION` | Accepted | D58 capture as the login user; fake sudo applies `env_reset`; tests 5.11e, 6.17; M30d |
| F6 | major | Handoff carry-overs would be lost | Accepted | Verified handoff.md:176-182. Commit 10 handoff bullet keeps every C4/C5 bullet; §14 appends and adds item 7's overload-brake/quota-gate read |
| F7 | minor | Counter not readable in the child test | Accepted | §0.10 item 5: counter asserted in-process, child test checks files |
| F8 | minor | Test 5.4 contradicts the `rootPrefix` hook | Accepted | `TestHooks` rule and test 5.4 rewritten |
| F9 | minor | Template rules vs template content | Accepted | All-string render view; one allowed `{{.Dispatcher}}`; Appendix B; test 5.1 |
| F10 | minor | 64-hex redaction vs parsed hashes | Accepted | D54: parse raw, redact only stored/shown text; 12-hex digests in parity warnings |
| F11 | minor | Invalid `CLUSTER_MODE` line blocks partial updates and sync | Partly | Verified config/cluster.go:96-98, cluster_switch.go:73-75. Change: 409 `cluster_mode_invalid_in_file` instead of writing the raw mode line (D5: a write never fixes or drops another key); `settingsChanged` called before the early return; tests 1.21a, 7.11a; M6a |
| F12 | minor | View-switch race; saved `servers` tab | Accepted | View epoch in `clusterView.ts`, tab fallback; tests 9.8a, 9.8b; M55a |
| F13 | minor | No StrictModes ancestor check | Accepted | D50 ancestor check in preflight (Appendix C) |
| F14 | minor | start/restart die with the session | Partly | D25: start.sh runs in its own session (`setsid -w`) with output to `run/ctl-<verb>.log`, `HUP`/`PIPE` ignored; `Exec` closes without `KILL` for these verbs; tests 4.14c, 4.18a. A tee to the channel was not kept (the pipe was the problem) |
| F15 | minor | gates.sh misses `cluster/fleet` | Accepted | §0.5 gate script changes |
| F16 | minor | Fleet seeded from a stale generation config | Accepted | Commit 6 `start`; test 7.11b |
| F17 | minor | GET repairs modes (writes) | Accepted | `ReadControllerPublic`; tests 4.4a, 6.30a |
| F18 | nit | Wrong sampler file ref | Accepted | §0.6 row (proxy_pool_probe.go:143-155, verified) |
| F19 | nit | `admin_token` query not accepted by `adminAccessMiddleware` | Accepted | Verified admin_auth.go:153-189; commit 8 fork note and §0.6 |
| F20 | nit | Test 1.12 uses 192.0.2.1 | Accepted | Test 1.12 uses `example.com:5` |
| F21 | nit | D30 over-redacts via `RedactArgument` | Accepted | Verified config.go:1407-1420. D30 rewrites only credential fields; test 8.4; M51b |
| F22 | nit | `VERSION` accepted but never shipped | Accepted | D24, Appendix A, test 4.19 |
| F23 | nit | `service_restart_required` source | Accepted | Verified lifecycle.go:857-864; §0.6 row and commit 7 fork note |
| T1 | major | `net.Pipe` deadlocks the SSH version exchange | Accepted | Verified transport.go:310-325. `sshtest.Pipe`, §0.4, test 4.29a |
| T2 | major | Keepalive hangs synctest tests | Accepted | Same as F1; goroutine-count rows; mutation runs under `-timeout 2m` |
| T3 | major | PATH-stub tests cannot work | Accepted | Same as F3, plus the exact fixtures (sleep copy, real curl, python3 skip) |
| T4 | major | `$SSH_CONNECTION` under sudo; fake sudo hides it | Accepted | Same as F5; fake sudo `env_reset`; tests 5.11e, 6.17 |
| T5 | major | Default gzip under `-race`; load plan cannot finish | Partly | D24 `GzipLevel`, tiny binary except the e2e, e2e only in `load-e2e-5`, §12 item 22 restated after measuring. Not adopted: a hard "< 120 s" assertion (no wall-clock assertions, §0.4; the duration is logged) |
| T6 | major | e2e child cannot use `startAppChild` | Accepted | Verified cluster_offchild_linux_test.go:106-140. `startNodeViaStub` (§10) |
| T7 | major | Q1's premise (old server = production) is wrong | Accepted | Verified progress.md:219, :243. Q1 rewritten (merge status first; (a) idle old server recommended); §11 machines note |
| T8 | major | Checklist assumes root password SSH and reachability | Partly | §11 steps 0–2 (provider defaults, cloud-init/apt wait, `/dev/tcp` check, sudo branch); "需要你提前做的事" items 2–4. The provider/login-user question is folded into Q2's paste block instead of a new question |
| T9 | major | Rollback cannot be followed | Accepted | §11 Rollback (nodes first, deploy command of H §7, guarded removal block, snapshot) |
| T10 | minor | Gate scripts miss `fleet` | Accepted | §0.5 (with F15) |
| T11 | minor | Real sshd only meets the code on the user's server | Accepted | Test 4.30 `TestRealSSHDIntegration`; gate box installs openssh-server (service masked) |
| T12 | minor | Raw `boot_ms` comparison | Accepted | D61 boot instant; tests 2 (`TestRestarted`), 6.18; M40c |
| T13 | minor | Planned restarts raise loss alerts | Accepted | D16/D61 `restarting`; tests 6.18, 6.28; §11 step 26; M40d |
| T14 | minor | `start` deadline shorter than the download timeout | Partly | Verified camoufoxnative/download.go:55. Fixed 35 min (D18). "No progress for 10 min" not adopted: it needs a new progress field in `status`; the fixed deadline already covers the 30-minute client timeout |
| T15 | minor | Checklist misses scope items | Accepted | §11 steps 20–22, 25, 29, 30 |
| T16 | minor | Checklist hard to paste | Partly | §11 variable block, exact commands, fixed cross-references, "what to send back". The spec body stays English (task rule); the Chinese paste guide is delivered at the commit 10 hand-back |
| T17 | minor | Sentinel commands false alarms | Accepted | §11 step 9 (exit 2 accepted when nothing listed, `--since -2d`) |
| T18 | minor | Web tests reach only pure modules | Accepted | Verified api.ts:59, :313. `adminWire.ts`, view epoch, test 9 restated, erasable syntax note |
| T19 | minor | Effort too low | Partly | §16 raised review/gates and real-machine rows as proposed; the total is higher than the critic's (205–255 h, not 185–245 h) because the accepted security fixes add work to commits 3–6, 8, 9 |
| T20 | minor | Risk list misses the likeliest blockers | Accepted | §13 new rows (needrestart handled by D57 with `l`) |
| T21 | minor | `cpu_busy` Δ=0; `noexec` TMPDIR | Accepted | Commit 2 `CPUBusy` rule and skip rule; tests 2 |
| T22 | minor | Q2/Q4 ask the wrong facts | Accepted | Q2 rewritten with both paste blocks and the real asset URL (verified download.go:19, :53); Q4 merged into Q2 |
| T23 | nit | Q5, Q7, Q11, Q13 do not need the user | Accepted | Moved to §15.B (B27–B35); Q3, Q6, Q9, Q10, Q12 moved as well; four questions remain |
| T24 | nit | Off-mode 404 shows in devtools | Accepted | D41, §0.10, README note |
| T25 | nit | e2e misses no-alert and `LANG`/`TZ` checks | Accepted | §10 assertions |
| T26 | nit | Fake sudo models only part of sudo | Accepted | Commit 4 sshtest paragraph lists what it does and does not model; §12 item 26 |

Totals: 76 findings (S 27, F 23, T 26); 63 accepted, 13 partly accepted (S6, S9, S10, S13, S16, F4, F11, F14, T5, T8, T14,
T16, T19), 0 rejected outright. Two suggested user questions (S2, S8) were not asked: the spec decides them (B36, B37).

---

## Appendix A — dispatcher `cluster-ctl` (bash; `fleet/ctlscript/cluster-ctl.sh`)

Installed by the root script at `/usr/local/lib/aistudio2api/cluster-ctl` (root:root 0755) with `cluster-ctl.conf` (root:root
0644) in the same directory. Runs as the forced command of the controller key (user `aistudio`).

**Start-up** (in this order; any failure → one stderr line, the exit code, nothing executed):
1. `set -euo pipefail`; `umask 077`; [rev] `PATH=/usr/bin:/bin:/usr/sbin:/sbin` (no `/usr/local`), prefixed with the conf's
   `TEST_PATH_PREFIX` once the conf is read; no `export` of any variable; `LC_ALL=C` only as a per-command prefix of the
   dispatcher's own `grep`/`sed`/`sort`; the dispatcher reads no environment variable except `SSH_ORIGINAL_COMMAND` (D25).
2. `CONF="$(dirname "$(readlink -f "$0")")/cluster-ctl.conf"`; parse line by line: `^([A-Z_]+)=(.*)$`, accepted keys `CTL_VERSION`
   (`^1$`), `INSTALL_DIR` (`^/[A-Za-z0-9._/-]+$`, no `..`, not `/`), `NODE_PORT` (`^[0-9]{1,5}$`), `CONTROLLER_ID`
   (`^c-[0-9a-f]{16}$`), `NODE_USER` (`^[a-z_][a-z0-9_-]{0,31}$`), `AUTHORIZED_KEYS` (absolute, under `INSTALL_DIR`),
   `MAX_BUNDLE_BYTES` (optional, digits, default 536870912), [rev] `TEST_PATH_PREFIX` (optional, `^/[A-Za-z0-9._/-]+$`; tests
   only, root-setup never writes it). Unknown key or bad value → 70. No `source`, no `eval`.
3. `[[ "$(id -un)" == "$NODE_USER" ]]` else 77 (`cluster-ctl: 只能以 <用户> 身份运行`).
4. `CMD="${SSH_ORIGINAL_COMMAND-}"`; must match `^[a-z-]+( [a-z0-9-]+)?$` as a whole (rejects newline, tabs, quotes, `$`, `;`,
   backticks, empty) else 64 (`cluster-ctl: 不认识的命令`); then `VERB="${CMD%% *}"`, `ARG` = the rest or empty.
5. Per verb: argument count and regex (below) else 64.
6. `cd "$INSTALL_DIR"`.

| Verb | Argument | Behaviour | Exit |
|---|---|---|---|
| `status` | — | JSON on one line: `{"ctl_version":1,"pid":N\|null,"alive":bool,"starting":bool,"health":bool,"node_json":bool,"binary_sha256":"<hex>"\|"","camoufox_procs":N}`; pid from `run/aistudio2api.pid` and `ps -p <pid> -o stat=` (not zombie) with `/proc/<pid>/exe` under `INSTALL_DIR`; health = `curl -fsS -m 3 --noproxy '*' http://127.0.0.1:$NODE_PORT/health`; `starting` = alive and not healthy (X43); Camoufox count = `pgrep -f -- "^$INSTALL_DIR/runtime/camoufox/"` lines | 0 |
| `start` `stop` `restart` `enable` `disable` `disk` `clean-cache` | — | [rev] `trap '' HUP PIPE`; `install -d -m 0700 run`; `log=run/ctl-<verb>.log` (truncated, 0600); `( umask 022; exec env -i HOME="$INSTALL_DIR" LOGNAME="$NODE_USER" USER="$NODE_USER" SHELL=/bin/bash PATH=/usr/bin:/bin setsid -w ./start.sh <verb> ) >"$log" 2>&1 </dev/null & rc=0; wait $! \|\| rc=$?`; then `LC_ALL=C sed -E 's/(admin_token=)[0-9A-Fa-f]+/\1[已打码]/g' "$log" \|\| true`; exit `rc`. start.sh thus gets the environment cron gives it (so `run/watchdog.conf` decides `LANG`/`LC_ALL`/`TZ`, start.sh:1183-1206), umask 022, and its own session: a dying SSH session neither signals it nor breaks its output | start.sh's |
| `install-bundle` | `^[0-9a-f]{64}$` | `head -c $((MAX+1))` of stdin into `$INSTALL_DIR/.bundle.<pid>.tgz`; size > MAX → 65; `sha256sum` ≠ arg → 65; `tar -tzvf` listing: every entry type `-` (or `d` for `tools/`), names only `aistudio2api`, `start.sh`, `.env.example`, `tools/` ([rev] no `VERSION`, D24), `tools/<[A-Za-z0-9_.-]+>.sh`, `tools/<…>.py` (no `..`, no leading `/`) else 65; extract into `.bundle-staging.<pid>/` with `--no-same-owner --no-same-permissions`; `chmod 0755` the binary, `start.sh`, `tools/*.sh`, others 0644; for each present item: remove old `<item>.prev`, `mv <item> <item>.prev`, `mv staging/<item> <item>`; never touches `.env`, `auth/`, `runtime/`, `.ssh/`, `.admin-token`; cleanup temp files on every exit (`trap`) | 0 / 65 |
| `rollback` | — | for each `<item>.prev`: swap back; none → 66 | 0 / 66 |
| `write-env` | — | stdin ≤ 256 KiB to `.env.tmp.<pid>` (umask 077); every non-empty line `^[A-Z][A-Z0-9_]*=` without CR; must contain `^CLUSTER_MODE=node$` and `^LISTEN_ADDR=127\.0\.0\.1:[0-9]{1,5}$`; `chmod 600`; `mv -f` to `.env`; [rev] error lines name the line number or the key only, never a value | 0 / 65 |
| `write-node-json` | — | stdin ≤ 64 KiB; `python3 -I` validates one JSON object with exactly `version` (1), `node_id` (`^n-[0-9a-f]{4,32}$`), `controller_id` (= conf `CONTROLLER_ID`), `node_token` (`^[0-9a-f]{64}$`), `created_at` (string); `install -d -m 0700 runtime/cluster`; tmp + `chmod 600` + `mv` to `runtime/cluster/node.json`; [rev] error lines name the field only (Python's exception text is never printed) | 0 / 65 |
| `write-launch-env` | — | stdin ≤ 4 KiB; lines `^(LANG\|LC_ALL\|TZ)=[A-Za-z0-9_./+-]{1,64}$` only; merged into `run/watchdog.conf` (other keys of an existing file kept, these three replaced); `install -d -m 0700 run`; tmp + `chmod 600` + `mv` | 0 / 65 |
| `read-admin-token` | — | `.admin-token` content trimmed must be `^[0-9a-fA-F]{32,128}$` [rev] (upper bound; the controller re-validates, D53) → printed; missing → 66; else 65 | 0 / 65 / 66 |
| `check-deps` | — | JSON on one line: `{"ctl_version":1,"missing":[…],"versions_missing":[…],"camoufox":{"camoufox-bin":"<sha256>","libxul.so":"<sha256>"},"fonts_hash":"<sha256>","font_packages":[…],"gl_packages":["pkg=ver",…],"locales":[…]}`; `ldd` with `LD_LIBRARY_PATH=runtime/camoufox` as start.sh:286-309; files absent → empty fields | 0 |
| `wipe` | — | `rm -rf -- auth runtime logs run .env .admin-token` inside `INSTALL_DIR` (each path checked to be a direct child); never `.ssh` or program files | 0 |
| `revoke-self` | `^c-[0-9a-f]{16}$` | removes from `AUTHORIZED_KEYS` only lines whose **last field** is exactly `aistudio2api-controller-<arg>`; tmp + `chmod 600` + `mv` | 0 |
| anything else | — | one stderr line, nothing executed | 64 |

Exit codes: 64 usage, 65 bad data, 66 precondition, 70 internal/conf, 77 wrong user. Output is never longer than needed; stderr
lines are Chinese and contain no path outside `INSTALL_DIR`-relative names.

## Appendix B — root-setup template (`fleet/ctlscript/root-setup.sh.tmpl`) [rev]

Rendered by `RenderRootSetup` from the all-string view (every `{{q …}}` value validated, then single-quote escaped). The only other
action is `{{.Dispatcher}}` (the embedded dispatcher bytes, a constant of the binary) inside a quoted heredoc whose delimiter does
not occur in it (test 5.5). `$ROOT` and `$TESTPATH` are empty in production (`TestHooks`, test 5.4). [rev] Changes from the first
draft: the body is one function run as `main </dev/null` (D57); a fixed `PATH`; `NEEDRESTART_MODE=l UCF_FORCE_CONFFOLD=1`; the
install directory is created or adopted by state (D50); everything below it runs as the node user through `runuser` (D49);
other controllers' key lines are removed (D51); the `key-installed` marker (D26); the ufw source is the IP captured at `login`
(D58).

```bash
set -euo pipefail
main() {
umask 022
ROOT={{q .TestRoot}}
TESTPATH={{q .TestPathPrefix}}
PATH="${TESTPATH:+$TESTPATH:}/usr/sbin:/usr/bin:/sbin:/bin"; export PATH
INSTALL_DIR={{q .InstallDir}}
INSTALL_DIR_STATE={{q .InstallDirState}}
NODE_USER={{q .NodeUser}}
NODE_PORT={{q .NodePort}}
SSH_PORT={{q .SSHPort}}
CONTROLLER_ID={{q .ControllerID}}
KEYLINE={{q .KeyLine}}
AK={{q .AuthorizedKeysPath}}
WANT_LOCALE={{q .WantLocale}}
EXTRA_FONTS={{q .ExtraFonts}}
DISABLE_ROOT_PASSWORD={{q .DisableRootPassword}}
UFW_CONTROLLER_ONLY={{q .UFWControllerOnly}}
CONTROLLER_IP={{q .ControllerIP}}
export DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=l UCF_FORCE_CONFFOLD=1
APT=(apt-get -y -q -o DPkg::Lock::Timeout=600 -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold)
step() { printf '@@STEP %s\n' "$1"; }
note() { printf '@@NOTE %s\n' "$1"; }

step apt-update
"${APT[@]}" update

step earlyoom-candidate                                   # X30, D37
cand="$(apt-cache policy earlyoom 2>/dev/null | sed -n 's/^ *Candidate: *//p')"
if [[ -z "$cand" || "$cand" == "(none)" ]]; then echo 'earlyoom 没有可安装的版本：请启用 universe 仓库' >&2; exit 20; fi

step apt-install
read -r -a fonts <<<"$EXTRA_FONTS"
"${APT[@]}" install --no-install-recommends \
  ca-certificates curl tar gzip cron util-linux procps iproute2 locales fontconfig python3 sqlite3 earlyoom sysstat \
  libgtk-3-0 libasound2 libnss3 libdbus-glib-1-2 libxtst6 libxrandr2 libgbm1 libxkbcommon0 libpango-1.0-0 \
  libcairo2 libxcomposite1 libxdamage1 libxfixes3 fonts-liberation "${fonts[@]}"
systemctl enable --now cron

step locale
if [[ -n "$WANT_LOCALE" ]]; then
  want="$(printf '%s' "$WANT_LOCALE" | tr 'A-Z' 'a-z' | sed 's/utf-8/utf8/')"
  locale -a | tr 'A-Z' 'a-z' | grep -qxF -- "$want" || locale-gen "$WANT_LOCALE"
fi

step earlyoom                                             # N5: byte-identical to D:188
install -d -m 0755 "$ROOT/etc/default"
cat >"$ROOT/etc/default/earlyoom" <<'AISTUDIO2API_EARLYOOM_EOF'
EARLYOOM_ARGS="-m 8 -s 50 -r 3600 --prefer ^(Web.Content|camoufox-bin|Isolated.Web.Co)$ --avoid ^(aistudio2api|sshd|systemd|systemd-journal|nginx)$"
AISTUDIO2API_EARLYOOM_EOF
systemctl enable earlyoom
systemctl restart earlyoom

step sysstat
[[ -f "$ROOT/etc/default/sysstat" ]] && sed -i 's/^ENABLED=.*/ENABLED="true"/' "$ROOT/etc/default/sysstat"
systemctl enable --now sysstat

step user                                                 # N6: bash shell, password field '*'; D49/D50
id -u "$NODE_USER" >/dev/null 2>&1 || \
  useradd --system --user-group --home-dir "$INSTALL_DIR" --no-create-home --shell /bin/bash "$NODE_USER"
usermod -p '*' -s /bin/bash "$NODE_USER"
dir="$ROOT$INSTALL_DIR"
case "$INSTALL_DIR_STATE" in
  absent) [[ ! -e "$dir" && ! -L "$dir" ]] || { echo '安装目录在预检之后被别人建了，请重试' >&2; exit 22; }
          install -d -o "$NODE_USER" -g "$NODE_USER" -m 0750 "$dir" ;;      # missing parents: root:root 0755
  empty)  [[ -d "$dir" && ! -L "$dir" && "$(stat -c %U "$dir")" == root && -z "$(ls -A -- "$dir")" ]] || \
            { echo '安装目录在预检之后变了，请重试' >&2; exit 22; }
          chown "$NODE_USER:$NODE_USER" "$dir"; chmod 0750 "$dir" ;;
  ours)   [[ -d "$dir" && ! -L "$dir" && "$(stat -c %U "$dir")" == "$NODE_USER" ]] || \
            { echo '安装目录的属主不对，请重试' >&2; exit 22; } ;;
  *)      echo '安装目录状态不对' >&2; exit 22 ;;
esac

step dispatcher                                           # root-owned; aistudio cannot change it
install -d -o root -g root -m 0755 "$ROOT/usr/local/lib/aistudio2api"
cat >"$ROOT/usr/local/lib/aistudio2api/cluster-ctl.new" <<'AISTUDIO2API_CTL_EOF'
{{.Dispatcher}}
AISTUDIO2API_CTL_EOF
install -o root -g root -m 0755 "$ROOT/usr/local/lib/aistudio2api/cluster-ctl.new" "$ROOT/usr/local/lib/aistudio2api/cluster-ctl"
rm -f "$ROOT/usr/local/lib/aistudio2api/cluster-ctl.new"
conf="$ROOT/usr/local/lib/aistudio2api/cluster-ctl.conf"
printf 'CTL_VERSION=1\nINSTALL_DIR=%s\nNODE_PORT=%s\nCONTROLLER_ID=%s\nNODE_USER=%s\nAUTHORIZED_KEYS=%s\n' \
  "$INSTALL_DIR" "$NODE_PORT" "$CONTROLLER_ID" "$NODE_USER" "$AK" >"$conf.new"
chown root:root "$conf.new"; chmod 0644 "$conf.new"; mv -f "$conf.new" "$conf"

step authorized-key                                       # AK is under INSTALL_DIR (preflight); D49: as the node user only
printf '%s\n%s\n%s\n' "$CONTROLLER_ID" "${AK#"$INSTALL_DIR"/}" "$KEYLINE" | runuser -u "$NODE_USER" -- bash -c '
  set -euo pipefail; umask 077; cd -- "$1"
  IFS= read -r cid; IFS= read -r rel; IFS= read -r line
  d=$(dirname -- "$rel")
  [[ ! -L "$d" ]] || { echo "密钥目录是符号链接，拒绝写入" >&2; exit 23; }
  mkdir -p -- "$d"; chmod 0700 -- "$d"
  if [[ -L "$rel" ]] || { [[ -e "$rel" ]] && [[ ! -f "$rel" ]]; }; then echo "密钥文件不是普通文件，拒绝写入" >&2; exit 23; fi
  touch -- "$rel"
  tmp=$(mktemp -- "$d/.ak.XXXXXX")
  others=$(LC_ALL=C grep -oE " aistudio2api-controller-c-[0-9a-f]{16}\$" -- "$rel" | sed "s/^ aistudio2api-controller-//" | grep -vxF -- "$cid" | sort -u | tr "\n" " " || true)
  { LC_ALL=C grep -vE " aistudio2api-controller-c-[0-9a-f]{16}\$" -- "$rel" || true; printf "%s\n" "$line"; } >"$tmp"
  chmod 0600 -- "$tmp"; mv -f -- "$tmp" "$rel"
  [[ -z "$others" ]] || printf "@@NOTE 已删除其他主控的密钥 %s\n" "$others"
' aistudio2api-ak "$dir"
step key-installed                                        # D26: the controller sets key_installed when it reads this line

if [[ "$DISABLE_ROOT_PASSWORD" == 1 ]]; then              # D38
  step disable-root-password
  dropin="$ROOT/etc/ssh/sshd_config.d/00-aistudio2api.conf"
  printf 'PermitRootLogin prohibit-password\n' >"$dropin"
  if ! sshd -t; then rm -f "$dropin"; echo 'sshd 配置校验失败，已撤回' >&2; exit 21; fi
  systemctl reload ssh
  if ! sshd -T -C user=root,host=localhost,addr=127.0.0.1 | grep -qiE '^permitrootlogin (without-password|prohibit-password)$'; then
    rm -f "$dropin"; systemctl reload ssh; note '关闭 root 密码登录没有生效（有更早的配置覆盖），已撤回'
  fi
fi
if [[ "$UFW_CONTROLLER_ONLY" == 1 ]]; then
  step ufw-controller-only
  if command -v ufw >/dev/null 2>&1; then
    ufw allow from "$CONTROLLER_IP" to any port "$SSH_PORT" proto tcp
    ufw status | grep -q 'Status: active' || note 'ufw 没有启用：只添加了规则，没有启用防火墙'
  else
    note '没有 ufw：没有添加防火墙规则'
  fi
fi
step done
}
main </dev/null
```

Test stubs ([rev] reached through `TestPathPrefix`) record argv and perform the file effect of `install`/`chown` without
changing ownership; `runuser` execs its command as the current user; `stat -c %U` answers from a table the test seeds;
`systemctl`, `apt-get`, `locale-gen`, `useradd`, `usermod`, `sshd`, `ufw` only record (and print canned output where read:
`apt-cache policy`, `locale -a`, `id`, `sshd -T`). The run is de-privileged when the test process is root (§0.4).

## Appendix C — preflight (`fleet/ctlscript/preflight.sh`) and checks

Read-only, run as root on stdin, `set -uo pipefail` (no `-e`: every probe runs), [rev] whole body in `main() { … }; main </dev/null`
(D57), fixed `PATH` like Appendix B. Output between `@@PREFLIGHT 1` and `@@END`, one `key=value` per line, values with CR/LF
removed:

| Key | Source | Parsed as |
|---|---|---|
| `arch` | `uname -m` | `x86_64`/`aarch64`/other |
| `os_id`, `os_version` | `/etc/os-release` `ID`, `VERSION_ID` | strings |
| `nproc` | `nproc` | int |
| `mem_total_kb` | `/proc/meminfo` | int |
| `disk_free_kb` | `df -Pk` on the nearest existing ancestor of the install dir | int |
| `glibc` | `ldd --version \| head -n1`, last field | `x.y` or empty |
| `ntp` | `timedatectl show -p NTPSynchronized --value` | `yes`/`no`/`unknown` |
| `locales` | `locale -a` | comma list |
| `fonts_hash` | `fc-list \| sort \| sha256sum` (empty without fontconfig) | hex or empty |
| `font_packages`, `gl_packages` | `dpkg-query -W -f='${db:Status-Abbrev} ${Package}=${Version}\n'` filtered to `ii` (`fonts-*`; `libgl1-mesa-dri libegl-mesa0 libglx-mesa0 libgbm1 mesa-*`) | comma lists |
| `port_busy`, `free_port` | `ss -ltnH "sport = :<wanted>"`; first free in 2049–2099 ([rev] not run when `SkipPortCheck`, D63) | yes/no, int |
| `ssh_client_ip` | [rev] the rendered `ClientIP` (captured as the login user, D58), echoed back for the parser | IP |
| `sshd_<key>` for `allowtcpforwarding disableforwarding permitopen authorizedkeysfile pubkeyauthentication allowusers allowgroups denyusers denygroups strictmodes` | `sshd -T -C user=<NODE_USER>,host=<client ip>,addr=<client ip>` ([rev] rendered IP) | strings |
| `sshd_error` | first stderr line of `sshd -T` when it fails | string |
| `universe` | any non-comment `universe` component in `/etc/apt/sources.list`, `sources.list.d/*.list`, `*.sources` (`Components:`) | yes/no |
| `earlyoom_candidate` | `apt-cache policy earlyoom` candidate (may be empty before `apt-get update`) | string |
| `crontab`, `cron_active` | `command -v crontab`; `systemctl is-active cron` | yes/no; string |
| `user_exists`, `user_home`, `user_shell` | `id -u`, `getent passwd` | |
| [rev] `user_uid`, `user_groups`, `user_sudo` | `id -u`, `id -nG` minus the user's own group, first line of `sudo -l -U <user>` (D55) | int; comma list; string |
| `install_dir_state` | `absent` / `empty` / `ours` (contains `start.sh` and is owned by `NODE_USER`) / `foreign` | |
| [rev] `install_dir_owner`, `install_dir_link` | `stat -c %U`, `[[ -L ]]` of the directory | string; yes/no |
| [rev] `ancestor` (repeated, one per ancestor from `/` down to the parent) | `<path>\|<owner>\|<octal mode>\|<type>` from `stat -c '%U\|%a\|%F'` (no symlink follow for the last component) | parsed per D50 |
| [rev] `other_controller_keys` | IDs from lines ending in ` aistudio2api-controller-c-<16 hex>` other than this controller's, read as the node user (`runuser -u <user> -- cat` when the user exists) | comma list of IDs only |

Checks (`Preflight.Check`), fatal unless marked warning; messages are shown in the step error (joined with `；`):

| Condition | Message |
|---|---|
| `arch` ≠ controller's | `节点的架构是 <x>，主控是 <y>：C3 只支持相同架构` |
| not `ubuntu` `22.04` | `C3 只支持 Ubuntu 22.04（这台是 <ID> <版本>）` |
| `disk_free_kb` < 10 GiB | `安装目录所在磁盘只剩 <N> GB，至少要 10 GB` |
| node glibc < required (dynamic controller binary) | `主控的程序需要 GLIBC_<x>，节点只有 <y>：请在主控程序目录执行 CGO_ENABLED=0 go build -trimpath -o aistudio2api-node ./cmd/aistudio2api，再点重试` |
| `ntp` ≠ yes | warning `节点没有开启时间同步（NTP），时钟偏差会被告警` |
| `port_busy` and no `free_port` | `端口 2048–2099 都被占用` (else the record's node port = `free_port`, warning) |
| `sshd_error` non-empty | `读不出 sshd 的生效配置：<首行>` |
| `allowtcpforwarding` ∉ {yes, all, local} or `disableforwarding` = yes | `sshd 不允许端口转发（AllowTcpForwarding/DisableForwarding），主控连不上节点；请先改 sshd 配置` |
| `permitopen` ≠ `any` and does not contain `127.0.0.1:<port>` | `sshd 的 PermitOpen 不允许转发到 127.0.0.1:<端口>` |
| `pubkeyauthentication` ≠ yes | `sshd 关闭了公钥登录` |
| `allowusers`/`allowgroups` set and `aistudio` (or its group) not matched; `denyusers`/`denygroups` matching | `sshd 的 AllowUsers/DenyUsers 不允许 aistudio 登录` |
| `authorizedkeysfile` first entry not under the user's home | `sshd 的 AuthorizedKeysFile 不在用户家目录里，C3 不支持` |
| `universe` = no | `earlyoom 在 universe 仓库：请先执行 add-apt-repository universe 再重试` |
| `install_dir_state` = `foreign` | `安装目录已存在且不是空的` |
| `user_exists` and `user_home` ≠ install dir | `aistudio 用户已存在，家目录不是安装目录` |
| [rev] any `ancestor` not a root-owned directory, or with group/other write | `安装目录的上级目录 <路径> 不是 root 所有或别人可写：sshd 会拒绝密钥，root 也不能安全地建目录；请换目录（/opt 下）` |
| [rev] `install_dir_state` = `empty` and owner ≠ root, or `ours` and owner ≠ aistudio, or `install_dir_link` = yes | `安装目录的属主不对或是符号链接` |
| [rev] `user_uid` = 0, `user_groups` non-empty, or `user_sudo` not "… is not allowed to run sudo …" | `这台服务器上的 aistudio 用户在其他组里或能用 sudo：主控的密钥会等于 root，请先处理` (D55) |
| [rev] `other_controller_keys` non-empty | warning `这台服务器之前由主控 <ID> 管理，继续会删掉它的密钥` (D51) |
| [rev] `ssh_client_ip` empty or not an IP | `读不出主控在节点看到的地址` |
| capacity C ≤ 4 (computed by the app from nproc/memory) | warning `这台的容量只有 <C>（核数 <n>、内存 <m> GB），各号池只留 1 个 Worker` |
| RTT median > 50 ms (app) | warning `主控到节点的往返 <N> ms，超过 50 ms` |

## Appendix D — node-view whitelist matrix (`X-Cluster-Node: <id>` or `?cluster_node=<id>`)

| Category | Method and path | Handling |
|---|---|---|
| Read-only | GET `/api/status`, `/api/models`, `/api/accounts`, `/api/accounts/permission-denied`, `/api/accounts/auth-records` (X6), `/api/studio-keys`, `/api/onboarding`, `/api/cooldowns`, `/api/requests`, `/api/requests/{id}/body`, `/api/usage`, `/api/usage/records`, `/api/usage/records.csv`, `/api/quota/overview` (X6), `/api/events` (SSE), `/api/debug/perf`, `/api/debug/duplicates`, `/api/debug/traces`, `/api/debug/traces/{name}`, `/api/debug/goroutines` | forward |
| Read-only, redacted | GET `/api/config` | forward + D30 |
| Account operations | PUT `/api/accounts/{id}`; POST `/api/accounts/{id}/login`, `/api/accounts/{id}/verify`, `/api/accounts/bulk-enable`, `/api/accounts/permission-denied/clear`, `/api/accounts/org-disabled/clear`, `/api/accounts/auth-records/clear` (X6), `/api/accounts/proxy/follow-default`; PUT `/api/onboarding`; POST `/api/onboarding/queue-disabled`; POST `/api/requests/{id}/cancel`; DELETE `/api/logs`; POST `/api/egress/{id}/withdraw`, `/api/egress/{id}/resume`; POST `/api/proxy/test`, `/api/proxy/pool/check` | forward |
| IP pool | POST `/api/proxy/pool/fixed/rebalance`, `/api/proxy/pool/fixed/ports/{port}/reassign`, `/…/ports/{port}/restore`, `/api/proxy/pool/fixed/auto/resume`, `/api/proxy/pool/fixed/accounts/{id}/rotate` | forward (the node acts only on owned ports, C1) |
| Studio Key | POST `/api/studio-keys/fetch`, `/stop`, `/clear`, `/{id}/reveal`, `/export` | forward (`no-store` from the controller) |
| Control | POST `/api/control/start`, `/stop`, `/restart` | forward (an unclaimed node answers start with 409 `cluster_unclaimed`) |
| Debug | DELETE `/api/debug/traces` | forward |
| Settings | PUT `/api/config` | 409 `cluster_node_view_readonly` (D29, X20) |
| C4 | POST `/api/accounts`; GET and POST `/api/accounts/import/chrome`; DELETE `/api/accounts/{id}`; POST `/api/accounts/bulk-delete` | 409 `cluster_feature_pending`, not forwarded (X21) |
| Never proxied | `/api/vault*`, `/api/cluster/*` | served by the controller (selector ignored) |
| Other | anything else | 404 `cluster_node_view_unsupported` |

`TestNodeViewMatrixCoversAllRoutes` fails when a route registered under `/api/` is missing from this table. [rev] Every forwarded
answer gets the D29 hardening (Content-Type allowlist, `CSP: sandbox; default-src 'none'`, `Content-Disposition` forced to
`attachment` on `/api/usage/records.csv` and dropped elsewhere, `admin_token=` masked in JSON and SSE bodies); every non-GET row
is audited as `nodeview.<method>`.

## Appendix E — requirement coverage (R §1)

| Requirements | Commit(s) | Main tests |
|---|---|---|
| G1–G3 scope, 0 accounts, auto-assign recorded | 6, 9, 10 | 10 e2e (owner=local, accounts 0), D47 UI |
| G4 platforms | 2, 3, 4 | cross builds; `_other.go` files |
| G5 forbidden zones, G7 gates | all | `offlayers.sh` layer 4 |
| G6 errors and texts | 1, 3, 6, 8 | per-route error tests; Pathless assertions |
| CFG1–CFG5 | 1, 7, 9 | 1.1–1.21, 7.6, web 9 |
| KEY1–KEY4 | 4, 6 | 4.1–4.4, 6.2; RM5 |
| HK1–HK5 | 4, 6 | 4.5–4.8, 6.11–6.14 |
| SSH1–SSH5 | 4, 6 | 4.9–4.14, 6.1, 6.5 |
| CTL1–CTL4 | 4, 5 | 4.15–4.28, 5.6; RM3 |
| PRV1–PRV20 | 5, 6, 7, 10 | 5.*, 6.6–6.17, 7.10, 10 e2e; §11 |
| SEC1–SEC10 | 2, 4, 5, 6 | 2 secret/redact tests, 6.9 sentinel, 6.10 injection, 4.17; RM2 |
| NODE1–NODE8 | 3 | 3.1–3.10 |
| ST1–ST6 | 2, 6 | 2 status table, 6.18–6.21 (ST4 claim handling: D1, carried to C4) |
| CAP1–CAP3 | 2, 6, 7 | 2 capacity tests, 7.6, 7.10 |
| SYNC1–SYNC6 | 7 | 7.1–7.11 |
| VIEW1–VIEW9 | 8 | 8.1–8.11 |
| API1–API12 | 6, 7, 8 | 6.11–6.30, 7.8 |
| PER1–PER3 | 2, 6 | 2 record round trip, 6.4, 6.6; RM5 |
| WEB1–WEB8 | 9 | web 1–9 |
| OFF1–OFF5 | 1, 6, 7, 8, 9 | §0.10 layers, `TestClusterOffC3Surfaces`, web 1 |
| DOC1–DOC5 | 1, 3, 6–10 | `TestClusterLogLinesDocumented` with the count assertion |
| Carry-overs H §4 items 6–7 (R §1.19) | 3 (status fields, ack, docs count), 6 (alerts incl. non-loopback), 7 (OVERLOAD keys, [rev] B27) | claim-related items → C4 (D1, §14); L25 page hint → [rev] B34 (log only) |
| RM1–RM17 | — | §11 steps 6–33 [rev] |
| [rev] Critique findings (security 1–27, feasibility 1–23, testability 1–26) | all | §17 |

## Appendix F — disposition of the gaps X1–X44 (R §2)

| Gap | Disposition |
|---|---|
| X1 claim with 0 accounts | D1: no claim in C3 ([rev] B30) |
| X2 admin-token order | D18: `read-admin-token` after `start` |
| X3 Camoufox download during `start` | `start` step: [rev] 35 min deadline (client timeout 30 min), early failure after 3 dead polls, redacted start output |
| X4 newlines stripped | D8 `Config.RenderEnv` rejects |
| X5 new keys and off identity | D4 unset strings, layer-3 tests |
| X6 stale whitelist | Appendix D rows + `TestNodeViewMatrixCoversAllRoutes` |
| X7 CSV link | `withClusterNode` on `usageExportURL` |
| X8 HTTPS/loopback behind nginx | D21 from `Origin` ([rev] B29) |
| X9 renice targets | D11 descendants, every thread |
| X10 three channels | D10 nice via `node-settings`, capacity via sync |
| X11 nice range | key and `node-settings` 0–19; claim range unchanged |
| X12 accounts/workers owner | D13, commit 3 |
| X13, X14 step numbering and names | §0.8 16 steps on D's numbering |
| X15 bandwidth | D24 from the bundle upload |
| X16 key rotation | C5 (§14) |
| X17 delete leftovers | D25 `wipe` scope, D26, [rev] B32 |
| X18 settings read-only | D31 `NodeSettingsPanel.vue`, `SettingsPanel.vue` untouched |
| X19 playground label | D32 hidden in node view ([rev] B33) |
| X20 capacity-only PUT | D29 409 read-only + D33 capacity endpoint |
| X21 refusal codes | D29 `cluster_feature_pending` at the controller |
| X22 override shape | D33 one number |
| X23 version by sha | D17 shipped binary sha |
| X24 package policy | D2 `fleet` subpackage, import checks |
| X25 gate script | §0.5 C3 `offlayers.sh` |
| X26 golden vs new surfaces | §0.10 item 4 equivalence test |
| X27 settings body | D6 partial updates, C2 answers kept |
| X28 hand-switched-off hint | [rev] B34: log only (L25) |
| X29 "§3.1" | §0.6 |
| X30 earlyoom preflight | D37 |
| X31 drop-in order | D38 |
| X32 auto-assign default | D47 |
| X33 "0 accounts" | D26 three sources |
| X34 no DTO changes | banner and alerts from `/api/cluster/*` only (D41, D43) |
| X35 hot disable during provisioning | D28 cancel → `interrupted` |
| X36 off with nodes | D28, limit 16, settings-card warning |
| X37 test addresses | §0.4, `offlayers.sh` grep |
| X38 `write-launch-env` merge | Appendix A merges |
| X39 which proxy ports | D35 |
| X40 reveal-admin | D22 (Q8); [rev] `<node_id>.localhost` address and the node-mode cookie name (D60) |
| X41 install dir | [rev] B28 (default `/opt/aistudio2api`), D50 allow-list |
| X42 glibc fallback build | D23 ([rev] B31) |
| X43 `status` while downloading | `starting` field |
| X44 other releases | D36 |
