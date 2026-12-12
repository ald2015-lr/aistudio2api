# C3 code map at main 85bbd87 (read-only survey)

Worktree `/home/user/wt-c2`, HEAD `85bbd87`, `git status` clean. All `file:line` refs are at 85bbd87. "P" = docs/cluster-plan.md,
"H" = docs/handoff.md, "D" = docs/cluster.md, "Dev" = docs/development.md. Nothing in the repo was changed; the only scratch
artifact is an SSH build probe under `/tmp/claude-0/s/525252593072/scratchpad/c3/sshprobe/` (§1).

---

## 1. go.mod / go.sum: golang.org/x/crypto

| Fact | Value |
|---|---|
| go directive / toolchain | `go 1.25.0`, `toolchain go1.26.11` (go.mod:3-5). Local `go version` = go1.26.11 |
| x/crypto in go.mod | **indirect**: `golang.org/x/crypto v0.55.0 // indirect` in the second `require` block (go.mod:39) |
| go.sum | `golang.org/x/crypto v0.55.0 h1:+KWH…` and `/go.mod h1:uq0V…` (go.sum:65-66) |
| why it is there | `internal/aistudio` → `github.com/bogdanfinn/utls` → `golang.org/x/crypto/chacha20poly1305`; build graph already contains `x/crypto/cryptobyte`, `chacha20`, `internal/alias` |
| `x/crypto/ssh` used today? | No. No file imports `golang.org/x/crypto/ssh` (or `ssh/knownhosts`, `ssh/agent`) |
| module cache | `$GOMODCACHE/golang.org/x/crypto@v0.55.0/ssh/{knownhosts,agent,...}` present |
| x/sys | direct `golang.org/x/sys v0.47.0` (go.mod:20); only used in `_windows.go` files today (`internal/cluster/files_windows.go:9` etc.). `unix.Setpriority` is available; `syscall.Setpriority` also exists on linux |
| x/term | only a go.mod line in go.sum (go.sum:78); not needed |

Probe (scratch copy of go.mod/go.sum, module renamed, `GOPROXY=off GOFLAGS=-mod=mod go build`), importing `x/crypto/ssh` and
`x/crypto/ssh/knownhosts`, calling `ssh.MarshalPrivateKey`, `ssh.NewSignerFromKey`, `ssh.FingerprintSHA256`, `knownhosts.Normalize`:
builds offline; **go.sum unchanged**; go mod moved x/crypto to a direct requirement (no `// indirect`). Output sample:
`OPENSSH PRIVATE KEY <nil> <nil> SHA256:… 203.0.113.10` (note `knownhosts.Normalize("203.0.113.10:22")` drops `:22`).
So C3 = move `golang.org/x/crypto v0.55.0` from the indirect block to the direct block; go.sum byte-identical; `-mod=readonly` passes.

---

## 2. internal/cluster (stdlib only today)

`go list` imports of `internal/cluster` and `internal/config`: standard library only. `internal/api` imports `internal/cluster`
(cluster_internal.go:12). **doc.go:4** states the package "只依赖标准库，不依赖 app 与 aistudio"; adding `x/crypto/ssh` (sshpool,
hostkey, keys) or `internal/config` (P's `ScaleWorkerLimits(controller config.Config, …)`) breaks that sentence → either a
sub-package (e.g. `internal/cluster/sshx`) or update doc.go. `internal/config` must not import `internal/cluster` (no cycle today).

### 2.1 identity.go (269 lines)
- File names: `NodeIdentityFile = "node.json"`, `ControllerStateFile = "state.json"` (:25-28).
- ID/token formats (:31-38): node `n-` + 4–32 lower hex, controller `c-` + 16 lower hex, token 64 lower hex (32 bytes).
- `NodeIdentity{Version, NodeID, ControllerID, NodeToken, CreatedAt}` (:42-53); `Validate` (:56-73, errors name the field, never the value);
  `TokenMatches` constant-time (:76-81).
- `ReadNodeIdentity(path)` (:86-111): repairs >0600 to 0600 (note), `exists` false only on ErrNotExist, errors pathless.
- `WriteNodeIdentity(path, identity)` (:114-119) — "C2 只有测试调用，C3 起由主控的分发器写入". On the node, C3's
  `write-node-json` verb receives JSON on stdin; the controller should build/validate with `NodeIdentity.Validate` + `encodeIndented`
  equivalent (`encodeIndented` is unexported, files.go:294).
- `ControllerState{Version, ControllerID, CreatedAt, AdoptedAt, DisabledAt *time.Time, Nodes map[string]json.RawMessage}` (:122-134).
  **`Nodes` value type is decided by C3** (H §4.6). `NewControllerState` (:137-146) seeds `Nodes: {}`.
- `ReadControllerState` (:171-196) read-only (no chmod); `WriteControllerState` (:201-209) validates, writes `{}` for nil Nodes,
  **re-encodes the whole file** (raw node bytes not preserved, `<>&` escaped) — compare node records by value.
- `ValidControllerID` (:224-229), `ValidNodeID` (:232-237), `NewNodeToken` (:240-246, "C3 起由主控装机时生成"), `randomHex` (:249), `lowerHex` (:258).

### 2.2 proto.go (250 lines)
- `NodeStateInert="inert"`, `NodeStateClaimed="claimed"` (:24-27). `minBrowserNice=-20`, `maxBrowserNice=19` (:18-20).
- `StatusRequest{ControllerID, ClusterProto}` (:30-33).
- `Claim{ControllerID, ClusterProto, AssignVersion, Accounts, OwnedPorts, SparePorts, BrowserNice *int, SettingsDigest}` (:42-53):
  `browser_nice` validated -20..19 only (:83-85), "C3 起应用"; `settings_digest` ignored ("C3 起使用").
  Note P §7.7 range for `CLUSTER_BROWSER_NICE` is 0–19; proto accepts -20..19.
- `ClaimResult` (:149-171) + `MarshalJSON` (lists → `[]`).
- `NodeVersion{SHA256, Revision, Modified}` (:193-197); `NodePorts{Owned, Releasing, Counts map[string]int}` (:200-204).
- `NodeStatus` (:207-225): `node_id, cluster_proto, version, state, inert_reason, service, assign_version, assign_digest, ports,
  staged, time, boot_ms`. Comment at :224: "host（C3）、accounts/workers/models（C4）、excluded_new/auto_moves（C3，需要确认收到的机制）以后追加".
  H §4.6 moves `accounts`, `workers` counts into C3 (JSON-only additions). `normalize`/`MarshalJSON` (:228-242) — new list fields must
  be added to `normalize` to keep the "no null" rule.
- `emptyIfNil` (:245).

### 2.3 registry.go (371 lines)
- `OwnerLocal="local"`, account states, port roles (:23-36); `AccountRecord{Owner,Epoch,State,Group,Direct,Updated}` (:47-54);
  `PortRecord` (:57-61); `PortSegment` (:64-67); `TablesChange` (:70-74); `Tables` (:91-101).
- `OpenTables(dir)` (:104), `AssignVersion` (:223), `Torn` (:230), `Account` (:237), `Accounts` (:245), `Ports` (:252),
  `Commit` (:261-327), `Digest(owner)` (:331-347), `AssignmentDigest` (:351-371).
- C3 does not change ownership (0 accounts on nodes). `Tables.Accounts()` is how "节点持有账户" / "只限 0 账户删除" is decided on the
  controller (see `nodesHoldAccounts`, cluster_controller.go:581-588).

### 2.4 files.go / files_unix.go / files_windows.go
- `dirMode 0700`, `fileMode 0600` (files.go:19-22).
- `Pathless(err, roots...)` (:90-130), `ShortPath` (:168), `EnsureDir` (:181-200, repairs >0700 → `repaired=true`), `makeDirSynced` (:203),
  `CheckFileMode` (:226-243, repairs >0600, rejects non-regular), `WriteFileAtomic` (:246-275, tmp+fsync+rename+fsync dir, 0600),
  `ReadJSON` (:278-291), `encodeIndented` (:294, unexported), `MoveDir` (:307) etc.
- `permissionsEnforced` true on unix (files_unix.go:13), false on windows (files_windows.go:13); `SyncDir` (files_unix.go:17).
- These are the natural building blocks for `secrets/`, `known_hosts`, `nodes/<id>/provision.json`, `bundles/`, `audit.jsonl`.

### 2.5 doc.go
- `ProtoMajor=1`, `ProtoMinor=0`, `BundleFormat=1` (:21-25); `ProtoVersion` (:31), `ProtoCompatible` (:36), `ValidAccountID` (:66-83).

### 2.6 bundle.go / epochs.go / journal.go
Account-bundle, epoch table and migration journal (C1). C3 does not use them (no account moves). Program bundle (P `program.go`)
is a different thing (binary + start.sh + tools/ + .env.example).

### 2.7 What does not exist yet (P §7.2 new files)
`keys.go`, `hostkey.go`, `sshpool.go`, `secret.go`, `redact.go`, `ctl.go`, `ctlscript/cluster-ctl.sh`, `setup.go`, `provision.go`,
`glibc.go`, `program.go`, `status.go`, `hoststat_linux.go`/`hoststat_other.go`, `capacity.go`, `audit.go` — none exist.
No `debug/elf`, `/proc` reader, `statfs`, `Setpriority`, `runtime.NumCPU` use anywhere in `internal/` today.

---

## 3. internal/app cluster_* (C2)

### 3.1 cluster_mode.go (459 lines) — mode, runtime holder, hooks
- `clusterMode` off/controller/node (:28-35), `String` (:37), `label` (:49); inert reasons (:61-66); `clusterGOOS` (:69, tests only).
- `clusterDecision` (:72-89); `resolveClusterMode(cfg, dir)` (:95-161); `clusterDirFor(configPath)` = `<dir(.env)>/runtime/cluster` (:164-166).
- `clusterStartup` (:169-182); `prepareClusterStartup` (:188-214); `clusterRefusalWithHints` (:217).
- `clusterStartup.runtime()` (:225-237) builds `clusterRuntime`.
- `clusterModeState{mode, controller}` immutable snapshot (:240-243); `clusterRuntime` (:247-265) fields: `state atomic.Pointer`,
  `dir`, `startupWarnings`, `nodeRequests`, `enableHook`, `invalidIDWarned`, `node`, `nodeModeNoted`.
- `snapshot` (:268), `currentMode` (:279), `autoStartAtBoot` (:284), `gateFor` (:291-312), `startGate` (:315-320),
  `nodeManaged` (:323), `attachManager` (:331-338), `kickController` (:341), `stopController` (:348-352).
- `startCluster(lifecycle)` (:357-370): writes startup warnings, `controller.startup(...)`, `node.startNode(...)`. **C3 hook point**
  for starting controller-side pollers/SSH pools (needs `lifecycle`).
- `clusterCheckRuntimeConfig(value)` (:375-391): controller → single auth dir (400); node → `nodeKeysChanged` (409).
- `clusterAdmin()` (:395-400) returns `clusterAdminService{manager}` (nil only for test-built managers).
- `clusterPublicUnavailable()` (:404-409), `clusterInternalHandler()` (:414-425: only nodes with a valid identity; token from
  `node.identity.NodeToken`).
- `clusterAdminService` (:428-430); `errClusterOff` 404 `cluster_off` (:433); `ClusterMode` (:436), `ClusterSummary` (:441-449),
  `ClusterSettings` (:452-454: returns `{Mode}` only), `UpdateClusterSettings` (:457-459 → cluster_switch.go).

### 3.2 cluster_controller.go (665 lines) — controller runtime (no nodes yet)
- Constants `clusterRegistrarDebounce=1s`, `clusterRegistrarTick=1m` (:31-36).
- `clusterControllerRuntime` (:40-84): `dir, tables, now, commit, debounce, tick, accountIDs, segment, log, manager, mu, state,
  adopt, warnings, pendingMu, added, removed, kick, flushMu, lastErr, badIDWarned, runMu, cancel, done`.
  **`state cluster.ControllerState` (incl. `Nodes`) lives here under `mu`**.
- `openClusterController(dir, authRoot, now)` (:110-153): CheckFileMode state.json → Read → new/adopt → `repairTableModes` →
  `OpenTables` → write state.json only on adopt.
- `repairTableModes` (:161), error types `clusterFileError` (:189-205), `clusterStateUnreadableError` (:208), `…UnwritableError` (:215),
  `clusterErrorText` (:220).
- `attach(manager)` (:226), `poolAccountIDs` (:234), `poolSegment` (:251), `logLine` (:259), `noteAdded` (:266), `noteRemoved` (:274),
  `kickRegistrar` (:282), `flush` (:319-405), `portChange` (:408), `finishAdoption` (:445), `localCounts` (:459), `addWarning` (:475).
- `startup(ctx, cfg)` (:486-503) → flush, L15/L17/L16, `checkEgress` (:506, L22), `start` (:515-525) registrar goroutine,
  `run` (:531-559), `stop` (:562-571), `controllerID` (:574), `nodesHoldAccounts` (:581-588), `markDisabled` (:592-602).
- `summary()` (:605-613) → `api.ClusterControllerSummary{Mode, ControllerID, Nodes: len(state.Nodes), LocalAccounts, Warnings}`.
- `controllerEntryGate` (:617-…) + `clusterDeleteObserver` (:624).
- **Only two state.json writers today**: adopt in `openClusterController` (:148) and `markDisabled` (:598). C3 adds a third writer
  (node registry: add/provision/delete) — must serialise with `markDisabled` (both under `controller.mu` snapshot + write) and keep
  the "write after tables open" rule. No secrets in state.json (P §7.4).
- Controller keeps `proxyPool.cluster == nil` (D2); C4 calls `setClusterPorts`.

### 3.3 cluster_node.go (362 lines) — node runtime
- Constants `clusterEmptyAuthDir="empty-auth"`, `clusterInertEpochsInvalid`, `clusterPruneInterval=24h`, `clusterTokenWarnInterval=1m`,
  `authFileStampsHoldSuffix`, `clusterRetryableUnclaimed/Inert` (:35-49); `clusterInertLabels` (:52-58).
- 409 errors `cluster_unclaimed`, `cluster_node_managed`, `cluster_node_key_managed` (:61-72); `clusterNodeInertError` (:75-80).
- `clusterNodeRuntime` (:83-116): `identity, inert, kernel, dir, emptyAuth, realAuth, claimed, mu (claim TryLock), assign, lastUnowned,
  started, claimHook, now, prune, log, tokenWarn`.
- `prepareClusterNode` (:127-167), `sweepEmptyAuth` (:171), `holdAuthFileStamps` (:200), `restoreAuthFileStamps` (:217),
  `attach` (:232), `logLine` (:239), `reason` (:246), `startGate` (:255-264), `publicUnavailable` (:268), `gateFor` (:282),
  `summary` (:293-298 → `api.ClusterNodeSummary`), `startPruning` (:301), `pruneLoop` (:317), `warnTokenRejected` (:332, L14),
  `startNode(lifecycle, listenAddr)` (:346-354: L1, L10 non-loopback WARN, pruning) — **C3 renice scanner (every 30 s) starts here**.
- `nodeKeysChanged(value, saved)` (:358-362): compares `ListenAddr`, `EffectiveProxyAPIKey(APIKey)`, `AuthStates` with `.env`.
  Settings sync must therefore PUT the node's own values for these three (GET → overwrite → PUT keeps them).

### 3.4 cluster_claim.go (508 lines) — claim + status on the node
- 409s `node_busy`, `controller_mismatch`, `assign_version_older` (:38-50); `proto_mismatch` (:53), `node_inert` (:60),
  `invalid_request` 400 (:67), `claim_failed` 500 (:72).
- `clusterNodeService{manager}` implements `api.ClusterNodeService` (:79-91).
- `clusterCheckPeer` (:95-103); `handleClaim` (:108-130, TryLock → `node_busy`); `firstClaim` (:135); `reclaim` (:180);
  `switchGeneration(stops, claimed)` (:243-328, synchronous; AUTO_START start inside `startMu`).
- **`nodeStatus`** (:332-360): builds `NodeStatus` from `nodeVersion()`, `node.reason()`, `manager.serviceState()` (supervisor.go:101),
  `proxyPool.clusterPortCounts()`, `assign`, `nodeAssignDigest`, `listStaged`. C3 adds host metrics / accounts / workers here.
- `nodeAssignDigest` (:365), `clusterPresentAccounts` (:375), `clusterHeldAccounts` (:390), `nodeRuntime()` (:401), `listStaged` (:432).
- `nodeVersion()` (:483-508): sha256 of `os.Executable()` + `vcs.revision`/`vcs.modified`, computed once. Controller's "version match"
  column compares this; if C3 ships a `CGO_ENABLED=0` rebuild for glibc reasons, the node sha differs from the controller's own
  binary → compare with the shipped bundle's binary sha, not `nodeVersion()` of the controller.
- The `Claim.BrowserNice` value is only validated; nothing stores or applies it.

### 3.5 cluster_switch.go (286 lines) — hot off↔controller, settings API
- Errors `cluster_node_mode_managed`, `cluster_nodes_hold_accounts`, `cluster_mode_from_environment` (:37-48);
  `clusterModeInvalidMessage` (:50), `clusterEnableUnsupported` (:53).
- `applyClusterConfig()` (:58-65, takes `clusterSwitchMu`), `applyClusterConfigLocked()` (:68-98): loads `.env`, ignores invalid
  `CLUSTER_MODE`, switches on mode; **controller→controller just `kickController()` (:96)** — C3's "save settings → sync to nodes"
  and "CLUSTER_* changed → recompute capacity" hook here (runs after every admin-page save and after `PUT /api/cluster/settings`).
- `noteNodeRequest` (:103, L23), `noteNodeModeChange` (:117, L11), `enableController` (:133-178), `clusterEnableRoot` (:181),
  `disableController` (:198-212), `refreshGateLocked` (:218-247).
- `updateClusterSettings(value)` (:251-286): only `Mode`; `controller` → returns current without writing; `off` → env check,
  `nodesHoldAccounts`, `config.Load`, `withEnvSave(SaveClusterSettings)`, L27, `applyClusterConfig`. C3 extends with the four
  capacity keys (write `.env` only via `SaveClusterSettings`, hot-apply, recompute + push).
- Lock order: `clusterSwitchMu → envSaveMu → mu`; holding `envSaveMu` never takes `clusterSwitchMu`/`startMu` (:31-32, lifecycle.go:145-154).

### 3.6 cluster_log.go (206 lines) — one function per log line
- `clusterEmptyValue="<空>"` (:9). Functions L2 (:12), L3 (:17), L4 (:22), L25 (:28), L26 (:36), file/dir mode repaired (:42, :47),
  L15 (:53), L16 (:58), L17 (:63), L18 (:68), L19 (:73), L22 (:78), L31 (:84), L20 (:90), L21 (:95), L23 (:101), L24 (:107), L27 (:112),
  L28 (:117), L30 (:123), L1 (:128), L6 (:134), L7 (:140), L8 (:146), L9 (:151), L5 (:156), L10 (:161), L11 (:167), L12 (:176, :182),
  node dir failed (:188), L13 (:193), L14 (:198), L29 (:204).
- Every new C3 log line needs a function here + a template in docs/logging.md "## 多服务器" (logging.md:656-755) +
  `TestClusterLogLinesDocumented` (cluster_docs_test.go:45). **H §4.6 carry-over**: add the assertion that the number of template
  lines in that logging.md section equals the number of templates the test checks (C2 left it out).

### 3.7 cluster_entry_guard.go (250 lines)
- `entryDecision` (:29-36), `clusterEntryGate` interface (:39-48), slot (:51), `clusterGate`/`setClusterGate`/`clearClusterGate`
  (:56-80), `admitClusterDirectory` (:84), `stageDirectory` (:138), `prepareAuthRoot` (:177-214), `clusterAuthRoot` (:217-250).
- Untouched by C3 (no ownership moves). `clusterAuthRoot` is the "single directory" rule nodes also obey.

### 3.8 Related non-cluster_* app code C3 touches
- **lifecycle.go**: `dataConfigOverrides` (:49-63), `effectiveOverrides` (:68-75), `runtimeManager` struct (:78-155; `cluster` :141,
  `clusterAuth` :144, `envSaveMu` :148, `clusterSwitchMu` :154), `withEnvSave` (:158-165), `newRuntimeManagerWith` (:181-…;
  `attachManager` :199, gateFor per assembly :204, node branches :216-237, `boot` only when not node :237),
  `startServiceWith` (:299; `startGate` first :300), `loadServiceConfig` (:379), `beginShutdown` (:393), `Close` (:445,
  `stopController` first :446 — **C3 must stop SSH pools/pollers here too**), `Status` (:593), `RuntimeConfig` (:690),
  `UpdateRuntimeConfig` (:702-717: save → `applyAPIKey` → `applyLiveConfig` → **`applyClusterConfig`**), `saveRuntimeConfig`
  (:723-735), `Events` (:811), `decorateRuntimeConfig` (:858-864: `ManagementRestartRequired`, `ServiceRestartRequired`).
- **hot_config.go**: `requiresRebuild` (:195-197: `AuthStates`, `Proxy`, `WAABackend` → service restart), `liveFieldsEqual`
  (:200-230, includes `OverloadRetry`, `OverloadPause` (:223) and `QuotaProbeLimit`), `applyLiveConfig` (:233), `applyLiveFields` (:275).
  These define which synced keys need a node restart (`service_restart_required` comes back from the node's own `PUT /api/config`).
- **admin.go (app)**: `adminOperationError` (:114-…), `RuntimeConfig` (:1444), `adminUneditedConfigKeys = AUTO_START, REQUEST_BODY_LOG,
  ADMIN_PASSWORD` (:1455), `invalidConfigError` (:1470), `UpdateRuntimeConfig` (:1474-1752; `keep := append(uneditedInvalidConfigKeys(…),
  config.ClusterConfigKeys...)` :1741; `SaveKeepingUnset` :1742), `openAdminEvents` (:1791), `requestRegistry.log` (:1977),
  `logDurable` (:1984), `runtimeConfigDTO` (:2348).
- **app.go**: `runCommand` (:49-104; `prepareClusterStartup(".env", …)` :68; `startCluster(lifecycle)` :90), `publicAPIConfig`
  (:198-208; `Cluster: manager.clusterAdmin()`, `ClusterUnavailable`), `serverHandler` (:211-214), `runServer` (:222-…; admin token
  `loadAdminToken(adminTokenPath(.env))`), `rootHandlerWith` (:328-344: `/internal/cluster/v1/` only when `internal != nil`),
  `loopbackListenAddr` (:358).
- **proxy_pool_cluster.go**: `proxyPoolCluster{owned, releasing, excludedNew, autoMoves}` (:56-61), `clusterExcludedPort` (:64),
  `clusterAutoMove` (:71), `clusterPortReport` (:79-85), `setClusterPorts` (:136), `noteClusterExcludedLocked` (:314),
  `noteClusterAutoMoveLocked` (:326), `takeClusterPortReport` (:339-355, **take-and-clear**), `clusterPortCounts` (:357-368, read-only,
  says the ack mechanism is C3), `fixedSegmentSnapshot` (:390). `excluded_new`/`auto_moves` need a sequence/ack design (status must not
  clear them; H §4.6).
- **admin_token.go**: `.admin-token` next to `.env` (:13-18), `loadAdminToken` (:24-41, ≥32 hex accepted, `validAdminToken` :43),
  0600 atomic write (:50-…). The node generates its own token at first `runServer`; C3 either reads it (`read-admin-token`) or
  pre-writes one via the dispatcher.
- **supervisor.go:101** `serviceState()`.

---

## 4. internal/api

### 4.1 router.go (156 lines)
- `Config` (:14-52): `Cluster ClusterAdmin` (:48), `ClusterUnavailable func() string` (:51).
- Public chain (:131-136): `bodyLimit → browserOrigin → auth → clusterNodeGate → proPoolGate → traceCapture → requestBody → …`
  — `requestBodyMiddleware` only here (:133); admin `/api/` never records request bodies (P §10 cites "router.go:128", now :133).
- Control mux `control` (:108-121): status/models/debug + `registerAdmin` + `registerLedger`.
- **Cluster wrapper insertion point** (:144-148): `controlHandler = clusterControl(config.Cluster, control)` when `Cluster != nil`.
- `/api/` chain (:150): `sameOriginMiddleware → adminAccessMiddleware(password, token) → controlPlaneMiddleware → controlHandler`.
  So anything inside `clusterControl` already passed same-origin + admin auth, has `Cache-Control: no-store` and an 8 MiB body cap.
  Node-view forwarding (`X-Cluster-Node`, `?cluster_node=`) naturally lives inside this wrapper (P's `cluster_nodeview.go`).

### 4.2 cluster_admin.go (121 lines)
- `ClusterAdmin` interface (:11-20): `ClusterMode`, `ClusterSummary`, `ClusterSettings`, `UpdateClusterSettings` — C3 extends it
  (nodes CRUD, probe, retry, restart, reveal-admin, settings/sync, node-view forwarder).
- `ClusterSettingsDTO{Mode}` (:23-26) — C3 adds `browsers_per_core`, `browser_mem_gb`, `mem_reserve_gb`, `browser_nice` (P §7.5).
- `ClusterControllerSummary` (:29-37), `ClusterNodeSummary` (:40-47).
- `clusterControl(admin, control)` (:54-73): off → pure pass-through to `control` (golden relies on it); node → only
  `/api/cluster/summary`; controller → `routes` mux for summary/settings; unmatched/method mismatch → `control` (404).
- Handlers (:76-121) use `writeAdminUpstreamError`, `decodeJSON`, `writeAdminError(…, "invalid_request", err.Error())` (:112 —
  note: a custom `SecretBytes.UnmarshalJSON` error must not echo input).

### 4.3 cluster_public.go (40 lines)
`ClusterRetryableHeader = "X-Cluster-Retryable"` (:8); `clusterNodeGate` (:18-40). Untouched by C3.

### 4.4 cluster_internal.go (119 lines)
- `ClusterNodeService{ClusterStatus, ClusterClaim}` (:16-21); `clusterInternalPrefix="/internal/cluster/v1/"`,
  `ClusterTokenHeader="X-Cluster-Token"`, body limits 64 KiB / 16 MiB (:23-31).
- `ClusterInternalHandler(service, token, rejected)` (:39-76): loopback `RemoteAddr` check → 403 `cluster_loopback_only`; token
  constant-time → 401 `cluster_token_invalid`; GET/POST status, POST claim; `Cache-Control: no-store`; no access log.
  Through an SSH `direct-tcpip` channel sshd connects from 127.0.0.1, so the loopback check passes.

### 4.5 admin_auth.go (244 lines) — the admin auth middleware
- Password limiter (:13-102), `requestRemoteIP` (:108-114, peer address only; comment :104-107: behind nginx every request is loopback).
- `checkAdminPassword` Basic auth (:120-139).
- `AdminTokenCookie="aistudio2api_admin"`, header `X-Admin-Token`, query `admin_token`, cookie max-age 400 d (:144-150).
- `hasAdminToken` (:153-167), `adminAccessMiddleware(password, token, next)` (:174-189), `AdminPageMiddleware` (:195-222; sets
  `Secure: r.TLS != nil` :201), login page (:225-244).
- Implications: (a) the node-view forwarder must drop `Cookie`, `Authorization`, `X-Admin-Token` and inject the node's token as
  `X-Admin-Token`; (b) "page is HTTPS or loopback" (P §7.5 `plaintext_ack`) **cannot be judged from `r.TLS`/`RemoteAddr` behind the
  BT-panel nginx** (TLS terminated by nginx, peer is 127.0.0.1) — needs `Origin`/`Host`/client-side `location.protocol`, and the audit
  `from` field will read 127.0.0.1 behind nginx.

### 4.6 middleware.go / errors.go
- `sameOriginMiddleware` (middleware.go:1028-1047), `maxControlBodyBytes = 8<<20` (:1050), `controlPlaneMiddleware` (:1053-1061),
  `authMiddleware` (:1063), `apiKeyHeaders` (:1082).
- errors.go: `httpStatusError` (:15), `decodeJSON` (:27-37, one JSON value), `writeJSON` (:39), `codeFromError` (:202),
  `writeAdminError` (:291-296, `{"error":{"code","message"}}`).
- trace.go:36-39 hidden headers (`Authorization`, `Cookie`, `Proxy-Authorization` + api key headers); adding `X-Cluster-Token` is C4 (H §4.6).

### 4.7 admin.go route inventory vs P §7.5 whitelist matrix
Registered admin routes: router.go:109-115 (status, models, debug traces/duplicates/perf), admin.go:1114-1161 (`registerAdmin`, ends with `registerEgress`/`registerQuotaOverview` :1159-1160),
egress.go:22-23, ledger.go:271-274, quota_overview.go:52, vault.go:36-46.
- Present in code but **missing from P's matrix** (would fall to "其他 → 404" in node view): `GET /api/quota/overview`
  (quota_overview.go:52, added by P3), `GET /api/accounts/auth-records` and `POST /api/accounts/auth-records/clear` (admin.go:1154-1155).
- `GET /api/accounts/import/chrome` is in P's "C4 才开放" row (fine). Every other matrix path exists.
- `api.AdminService` (admin.go:14-38), `AdminStatus` (:41-…; `Accounts`, `Workers`, `UltraAccounts`, `UltraWorkers`, `ProAccounts`,
  `ProWorkers`) — source for C3's `accounts`/`workers` in `NodeStatus` (pool-membership counts, not tier counts: "Free/Pro/Ultra"
  column needs a decision). `RuntimeConfig` DTO (:802-916): node-only/read-only JSON fields are `auth_states`, `listen_addr`,
  `proxy_api_key`, `active_listen_addr`, `active_proxy_api_key`, `management_restart_required`, `service_restart_required`,
  `tier_rule_hints`, `invalid_config`; capacity fields `warm_worker_limit`, `max_active_workers`, `warm_startup_concurrency`,
  `ultra_warm_worker_limit`, `ultra_max_active_workers`, `pro_warm_worker_limit`, `pro_max_active_workers`,
  `extra_warm_worker_limit`, `extra_max_active_workers`; `overload_retry`/`overload_pause` (:890-891, H §4.7 decision);
  `proxy` and `proxy_pool` carry credentials (redact in node view with `config.RedactProxy`).
- `handleRuntimeConfig` (:1319), `handleUpdateRuntimeConfig` (:1328), `handleAdminEvents` (:1488-1523, SSE; ends on `Stopping`),
  `AdminEvent{Type, Seq, Data, Encoded}` (:1061-1069), `writeAdminUpstreamError` (:1525).
- C2's offlayers forbade `internal/api/admin.go`; C3 should not need it either (banner uses `/api/cluster/summary`).

---

## 5. internal/config

### 5.1 cluster.go (122 lines)
- Mode constants (:10-14). `ClusterSettings{Mode string}` (:18-21) — comment: fields only string/bool/int/uint/float/slices
  (`TestSameServiceConfigFields`, boot_start_test.go:570). Float is allowed (`CLUSTER_BROWSER_MEM_GB=0.9`).
- **`ClusterConfigKeys = []string{"CLUSTER_MODE"}` (:25)** — "C3、C4 追加". Used by: `UpdateRuntimeConfig` keep list (app/admin.go:1741),
  `Config.save` omit-if-empty-unless-kept (config.go:679-686), `SaveClusterSettings` (:95-122).
- `errInvalidClusterMode` (:28), file-sourced reason (:32), `DefaultClusterSettings` (:35), `EffectiveMode` (:40), `Equal` (:48),
  `validate` (:53), `envValues` (:62-64, returns only `CLUSTER_MODE`), `NormalizeClusterMode` (:67), `loadClusterSettings` (:78-90,
  via `loader.field(key, skipEmpty, fn)` — invalid → recorded in `Invalid`, default kept), `SaveClusterSettings(path, settings)` (:95-122:
  only cluster keys from `settings`, every other key from the file; **cluster keys with empty value are omitted** → new numeric keys
  need an "unset" representation (pointer or "") so unset stays unwritten and off-mode `.env` bytes stay identical).

### 5.2 config.go
- `configKeys` (:85-164), `CLUSTER_MODE` last (:163). New `CLUSTER_*` keys go here (order = `.env` order), and into
  `clusterOffConfigKeys` (cluster_off_golden_test.go:58-…).
- `Config.Cluster ClusterSettings` (:346-347). `Load` (:424-632; env vars override `.env` for every `configKeys` entry :430-437;
  `loadClusterSettings` :625; `loader.settle` cross-checks :627).
- `Save` (:635), `SaveKeeping` (:642), `SaveKeepingUnset` (:648-669), `save` (:674-688), `saveValues` (:691-…, cluster values :756),
  `renderEnv` (:769-781, unexported), `Validate` (:784).
- `Config.MarshalJSON` (:869-…; `cluster_mode,omitempty` :942) / `UnmarshalJSON` (`cluster_mode` :1067).
- `RedactProxy(value)` (:1389-1404) → `scheme://host:port`; `RedactArgument` (:1409).
- `KeyConfigured` (:1596), `readEnvFile` (:1607-1653, unknown keys ignored, comments dropped), `isConfigKey` (:1655).
- **`formatEnvValue` (:1716-1729) silently strips `\n`/`\r`** — P §7.8 wants the node `.env` writer to *reject* values with a newline;
  needs a rejecting path (and an exported "render to bytes" API for `write-env` stdin; `renderEnv`/`saveValues` are unexported).
- `atomicWrite` (:1809).

### 5.3 invalid.go
- `secretConfigKeys = {PROXY_API_KEY, ADMIN_PASSWORD, PROXY, PROXY_POOL_URL, MEDIA_BASE_URL}` (:35-37): no original value in the
  invalid summary. None of the four new `CLUSTER_*` keys is a credential (P §7.7 "凭据类的值不进无效项摘要").

---

## 6. How the admin page saves settings (end to end)

1. web `SettingsPanel.vue` builds a `ServiceConfig` and calls `api.saveConfig` (api.ts:497-501 → `PUT /api/config`; retries once
   on `invalid_config` at SettingsPanel.vue:1055-1072), emits `saved` (:1151), shows `service_restart_required` /
   `management_restart_required` / `invalid_config` (:1373-1403).
2. api `handleUpdateRuntimeConfig` (admin.go:1328) → `runtimeManager.UpdateRuntimeConfig` (lifecycle.go:702):
   `saveRuntimeConfig` (`clusterSwitchMu` → `clusterCheckRuntimeConfig` → `withEnvSave(envSaveMu)` → `runtimeAdmin.UpdateRuntimeConfig`
   (app/admin.go:1474: `config.Load` → merge with “旧版页面沿用现值” pointers → `cfg.Validate` → unset list → `SaveKeepingUnset(path,
   keep=unedited-invalid+ClusterConfigKeys, unset)` → reload `Invalid`)), then `applyAPIKey`, `applyLiveConfig` (hot fields; rebuild-only
   keys flagged), **`applyClusterConfig`** (mode switch / controller kick), `TierRuleHints`, `decorateCurrent`.
3. `PUT /api/cluster/settings` → `updateClusterSettings` → `withEnvSave(SaveClusterSettings)` → `applyClusterConfig`.
For C3: "主控保存设置后自动触发一次同步" = after step 2 on a controller; the node side receives the same `PUT /api/config` over the
tunnel (node rules: `nodeKeysChanged` 409 if listen/api key/auth dir differ).

---

## 7. Secrets store, audit logging, admin auth — what exists

| Need | Exists today | Where |
|---|---|---|
| Generic secrets store | **No.** Closest patterns: `.admin-token` (0600, atomic, app/admin_token.go), Studio Key file per account (0600, `writeExistingDirFileAtomic`, app/studio_key.go:164-175; list shows `Last4`, reveal/export no-store, api/studio_key.go:12-31,177), vault (`internal/vault`, 0700/0600, `.bak`, snapshots, flock, reveal/export only; doc.go:1-20) | — |
| `[redacted]` secret type | Yes, precedent: `internal/vault/redact.go:9-20` (`String`/`GoString`/`Format`/`LogValue` → `[redacted]`), totp.go:41-42, parse.go:92-93 | model for `SecretBytes` |
| Cluster file primitives | `EnsureDir`/`CheckFileMode`/`WriteFileAtomic`/`Pathless` (internal/cluster/files.go) | §2.4 |
| Audit log | **No audit log anywhere** (`grep -i audit` empty). Runtime log only: `requestRegistry.log`/`logDurable` (app/admin.go:1977/1984). No Go-side size rotation helper (start.sh has `rotate_log` 50 MB and `wd_rotate_log` 5 MB) | new `audit.go` |
| Admin auth | `adminAccessMiddleware` token/Basic (api/admin_auth.go:174), page cookie (:195), same-origin (middleware.go:1028), no-store + 8 MiB (middleware.go:1053) | §4.5-4.6 |
| Output redaction helpers | `config.RedactProxy`, `config.RedactArgument`; tools/report.sh python redactor (report.sh:124 admin_token, :160 proxy) | no Go "redact known secrets in text" helper yet |

---

## 8. start.sh (1729 lines) — node-side behaviour the dispatcher wraps

- Header/usage (:1-31): commands `start stop restart status log build rotate enable disable watchdog disk clean-cache diag report trace`;
  `run/watchdog.conf` documented (:27-31).
- Paths (:35-71): `APP_DIR` = script dir (cd's into it, :36-37), `BIN=$APP_DIR/aistudio2api` (:42), `RUN_DIR`, `LOG_DIR`, `PID_FILE`,
  `LOG_FILE`, `CRON_MARKER="# aistudio2api-autostart"` (:51), `STOP_MARK` (:54), `WD_CONF=$RUN_DIR/watchdog.conf` (:63).
- `LAUNCH_ENV_KEYS=(CAMOUFOX_PATH SHUTDOWN_GRACE LANG LC_ALL LC_MESSAGES TZ http_proxy … NO_PROXY)` (:73-74) — `write-launch-env`
  must stay within P's `LANG`/`LC_ALL`/`TZ`.
- `dotenv_value` (:105), `env_value` (:123), `listen_addr` default `127.0.0.1:2048` (:134), `admin_token` (:173), `http_get` (:178),
  `service_state` (:184).
- **`cluster_node_state`** (:193-206): reads `/api/cluster/summary` when `runtime/cluster/node.json` exists or `CLUSTER_MODE=node`.
- `pid_by_path` (:214), `find_pid` (:248), `kill_orphan_camoufox` (:272-284: Camoufox = cmdline `^$APP_DIR/runtime/camoufox/`, not owned
  by a live aistudio2api) — same rule for "本目录 Camoufox 进程数" and the renice scan.
- `check_camoufox_deps` (:286-309, ldd on `runtime/camoufox/camoufox-bin`/`libxul.so`, prints the Ubuntu apt list) — basis of `check-deps`.
- `check_api_key` (:311), `rotate_log` (:322), `admin_hint` (:341-355: **prints the full admin-token URL** — dispatcher output of
  `start`/`status` must be redacted before it reaches provision.json/logs).
- `build` (:357-431: `go build -trimpath` with default CGO → may be dynamically linked; requires go/node/npm, nodes do not build).
- `wait_ready` (:433-498; node branch :473-477), `launch_app` (:535-572; `ulimit -n "$(ulimit -Hn)"` :548 — P §11.4 cites start.sh:507;
  `nohup setsid` :554), `start` (:574-615; builds if no binary :583-586; copies `.env.example` → `.env` if missing :587-591),
  `stop` (:617-663), `status_detail` (:665-687, node lines :679-685), `status` (:689-700).
- `disk_usage` (:705), `clean_cache` (:721), lock (:758-850), watchdog (:851-1560), `env_drift` (:1216), `cron_line_is_ours` (:1567),
  `cron_lines` (:1575), `watchdog_in_cron`, `watchdog_status`, **`enable_boot`** (:1625-1682: per-user crontab `@reboot`, rotate, watchdog;
  warns when cron not running), **`disable_boot`** (:1684-1694), `usage` (:1696), dispatch `case` (:1700-1729).
- `start.sh enable` writes the *current user's* crontab → as `aistudio` via the dispatcher (D §4.3; P §11.4).
- Node install dir = `aistudio` home (P §11.2 `useradd --home-dir "$INSTALL_DIR"`; `.ssh/` lives inside the install dir) → bundle
  install and `wipe` must not touch `$INSTALL_DIR/.ssh` (revoke-self runs after wipe).

## 9. tools/

`diag_403.sh diag_build.sh diag_busy.sh diag_cancel.sh diag_capacity.sh diag_overload.sh diag_profile.sh diag_regen.sh diag_slow.sh
diag_start.sh quarantine_disabled.sh report.sh slow_requests.sh test_downgrade.py trace_pack.sh` (12,385 lines). Part of the program
bundle (P §7.2 `program.go`). `report.sh` (213 lines) reads `.env` (redacts `PROXY_API_KEY`, `ADMIN_PASSWORD` :58) and `.admin-token`
(:12), python redactor for `admin_token=`/`X-Admin-Token` (:124) and proxy credentials (:160-199); it does **not** pack `runtime/`
(so `runtime/cluster/secrets/` stays out). Nothing in tools/ is cluster-aware.

---

## 10. web/src

### 10.1 Toolchain and tests
- package.json scripts: `build = vue-tsc --noEmit && vite build`, `lint = eslint . --max-warnings=0`,
  **`test = node --experimental-strip-types --test src/*.test.ts`** (pure TS modules at `src/` root only; no component tests).
  Existing tests: `adminFeed.test.ts`, `overloadStatus.test.ts`, `quotaOverview.test.ts`, `quotaProbe.test.ts` (node:test + assert/strict).
- CI (.github/workflows/build.yml:85-88) runs `npm ci; npm run lint; npm test; npm run build`. **P §4.1's gate omits `npm test`**
  (the C2 spec §0.5 already added it).
- tsconfig: strict, `noUncheckedIndexedAccess`, `exactOptionalPropertyTypes`, `noUnused*`, `allowImportingTsExtensions` (tests import
  `./x.ts`). vite: build → `../internal/webui/dist` (embedded), dev proxy `/api` etc. → 127.0.0.1:2048.

### 10.2 App.vue (2146 lines) — how a tab/page is added
1. `TabID` union in types.ts:3-11.
2. `validTabs` (App.vue:129-138) + persisted `TAB_STORAGE_KEY` (:128, :139-143).
3. `navigation` array `{id, label: TranslationKey, icon: IconName}` (:175-184); rendered at :1481-1505 (`v-for`, `navBadge` :1071).
4. Panel branch inside `<KeepAlive include="PlaygroundPanel">` (:1993-2071): `v-if`/`v-else-if="currentTab === '…'"`; last is
   `PlaygroundPanel v-else`. Heavy panels lazy-load with `defineAsyncComponent` (UsagePanel :78, VaultPanel via helper :94-116).
5. i18n keys `nav.<id>` in zhCN and en (i18n.ts:27-33 / :2170-2176; vault added later at :1727 / :3969).
- Mode-dependent nav ("servers only in controller", "hide vault in node view") needs a `computed` navigation (today a const array).
- Status polling `pollStatus` every 3 s (:1147, :1413), `refreshAll` (:1281), `loadConfig` (:1269), `handleAdminEvent` (:1362),
  `onMounted` opens the SSE `openAdminEvents(...)` (:1411-1432), `onUnmounted` closes (:1439-1444). Switching node view = close +
  reopen SSE with `?cluster_node=`, then `refreshAll`.
- Nothing in web/ calls `/api/cluster/*` today (C2 Q3: no frontend change).
- `SettingsPanel` props (SettingsPanel.vue:39-55) have no read-only mode (node view "设置只读、只能改容量" needs one).
- Icons: `IconName` = legacy icons + a few (components/UiIcon.vue:5-23).

### 10.3 api.ts (1255 lines)
- `ApiError` (:131), `adminResponseError` (:239), **`requestJSON(path, init, withCode)` (:246-258)** and **`requestCommand` (:261-272)** —
  module-private helpers, plain `fetch(path, {...init, headers})`; P: read a module-level "current node" and add `X-Cluster-Node`.
- `vaultRequest`/`vaultPost` (:287-310, `cache:'no-store'`) — must never get `X-Cluster-Node` (vault never proxied).
- `parseAdminEvent` (:313-347): **drops unknown event types** — a new `cluster` SSE event type must be whitelisted here and added to
  the `AdminEvent` union (types.ts:1413-1421).
- `api` object (:349-613): `status` :350, `config` :389, `saveConfig` :497-501, `exportStudioKeys` :475, **`usageExportURL` :576
  (`/api/usage/records.csv?…` used as a link href in components/usage/RecordsTable.vue:176 — a plain navigation cannot carry
  `X-Cluster-Node`; node view needs `cluster_node=` on that URL or a fetch+blob download).
- `adminEventsURL` (:623-626: `/api/events?delta=1` unless storage flag), `openAdminEvents` (:628-652, `EventSource`).
- Playground (`runPlayground` :1199) talks to the public API, never proxied (P: label "经主控分发，测的是整个集群").
- No other `fetch('/api/…')` outside api.ts (only assetRecovery.ts:116 refetches the page).

### 10.4 i18n.ts (4570 lines)
- `const zhCN = { … } as const` (:6-2145); `export type TranslationKey = keyof typeof zhCN` (:2147); `const en: Record<TranslationKey,
  string>` (:2149-4450); `legacyKeyMap` (:4452-4495, other locales fall back to `en`); `useI18n()` (:4543-4570: `t`, `tf` with `{name}`,
  `errorText`). P's `i18n-cluster.ts` + "two spread lines" = `...clusterZhCN` inside zhCN and `...clusterEn` inside en (works with
  `as const`; key type flows through). No split-out i18n file exists today.

### 10.5 types.ts (1992 lines)
`Locale` (:1), `TabID` (:3-11), `ServiceStatus` (:502), `ServiceConfig` (:1224-…, mirrors `api.RuntimeConfig`), `AdminEvent` (:1413-1421).
No cluster types yet (P: new `cluster.ts`).

---

## 11. Guards and tests C3 must keep green / extend

- **Golden** `TestClusterOffGolden` (cluster_off_golden_test.go:611; probes at :526-547: `GET /api/cluster/summary`, `PUT
  /api/cluster/settings`, **`POST /api/cluster/nodes`**, `/internal/cluster/v1/status|claim` ±token, `/v1/models` with `X-Cluster-Hop`/
  `X-Cluster-Token`, **`/api/accounts` with `X-Cluster-Node: n1`**, **`/api/events?cluster_node=n1`**). Off mode must stay a pure
  pass-through for all new routes/headers. `clusterOffConfigKeys` (:58-…) must list every new `CLUSTER_*` key. Never `-update` in a
  cluster tree (P §4.2, H §4.3).
- Other goldens: `TestProxyPoolOffGolden`, `TestProxyPoolFixedOnGolden`, `TestProxyPoolFixedOnGoldenAutoReplace`, `TestExtraOffGolden`,
  `TestProxyPoolFixedDormantNoEffect` (offlayers.sh list).
- Layer 3: `TestClusterMode.*`, `TestSaveClusterSettings.*`, `TestUpdateRuntimeConfig.*Cluster.*`, `TestUpdateRuntimeConfigOffEnvUnchanged`
  (internal/config/cluster_test.go, internal/app/cluster_config_save_test.go).
- `TestClusterLogLinesDocumented` (cluster_docs_test.go:45) + the missing section-count assertion (H §4.6).
- `TestSameServiceConfigFields` (boot_start_test.go:570) reflects over `Config` (limits field kinds in `ClusterSettings`).
- Child-process harnesses to reuse: `startAppChild`/`appChildEnv`/`freeLoopbackPort`/`appChildRequest` (cluster_offchild_linux_test.go:89-266),
  `nodeChild` + `writeNodeChildFixture` + `TestClusterNodeTwoProcess` (cluster_node_linux_test.go:45-345), `newStartShEnv`/`startShStart`/
  `TestStartShInertNode` (cluster_startsh_linux_test.go:102-353, start.sh with stubs) — basis for "real cluster-ctl under bash" and the
  two-process provisioning test.
- **offlayers.sh** (`/home/user/claude-work/c2/offlayers.sh`, 28 lines): layer-4 forbidden-path regex includes `^web/`,
  `^internal/api/admin\.go$`, `^internal/aistudio/`, `internal/setup` → **C3 must drop `^web/`** (servers tab) and keep the rest.
  Privacy grep on added lines: `BEGIN [A-Z ]*PRIVATE KEY` (redact.go/keys tests must not contain that literal — build it at runtime or
  match `PRIVATE KEY-----` differently), `[0-9a-f]{64}` (sha256/token literals in tests and docs: compute at runtime, write
  `sha256:<sha256>`), `/home/[a-z]` and `/root/` (install scripts/tests must not hard-code these; `aistudio` home = install dir, but e.g.
  `/root/.ssh` or `/home/…` in templates would trip it).
- Gates (C2 spec §0.5): gofmt, vet, build, windows/darwin cross-build, go1.25.0 vet/build, `-race` with 20 m, web `npm ci/lint/test/build`,
  `bash -n tools/*.sh start.sh`, offline `unshare -n` run for app/aistudio/api/cluster (add new SSH tests: 127.0.0.1 only).

---

## 12. Discrepancies and gotchas for the C3 spec (plan/handoff vs code)

1. **internal/cluster "stdlib only"** (doc.go:4) vs P's SSH files and `ScaleWorkerLimits(config.Config)` in `internal/cluster`.
2. **x/crypto**: indirect today; moving it to direct is the only go.mod change; go.sum unchanged (probe §1).
3. **`ControllerState.Nodes` value type** is open (identity.go:133); only two state.json writers exist (cluster_controller.go:148, :598).
4. **`NodeStatus`** has no `host`, `accounts`, `workers`, `excluded_new`, `auto_moves` (proto.go:224); `takeClusterPortReport` clears on
   read (proxy_pool_cluster.go:339) — ack design needed; `AdminStatus` gives pool-membership counts, not Free/Pro/Ultra tier counts.
5. **`Claim.BrowserNice`** range is -20..19 (proto.go:18-20, :83) but `CLUSTER_BROWSER_NICE` is 0–19 (P §7.7); nothing applies it yet.
   Renice "parent is self" (P §7.2) only matches `camoufox-bin`; content processes (`Web Content`, `Isolated Web Co`, forkserver, rdd,
   utility — H §7 B1 lists them) are children of camoufox-bin/forkserver, so a 30 s scan by ppid==self misses them unless it walks the
   subtree (`kill_orphan_camoufox` identifies them by cmdline prefix `$APP_DIR/runtime/camoufox/`, start.sh:276).
6. **Node `.env` writer**: `formatEnvValue` strips newlines silently (config.go:1716-1729); P wants rejection. `renderEnv`/`saveValues`
   unexported; need an exported bytes renderer.
7. **New `CLUSTER_*` keys** must be "unset → not written" (`Config.save` :679-686, `SaveClusterSettings` :106-113) to keep off-mode `.env`
   byte-identical, must hot-reload (today `applyClusterConfigLocked` only handles mode, cluster_switch.go:68-98) and need README,
   README_en, .env.example and admin-page controls (servers tab); add to `clusterOffConfigKeys`.
8. **Whitelist matrix gaps**: `/api/quota/overview`, `/api/accounts/auth-records`, `/api/accounts/auth-records/clear` exist but are not in
   P §7.5 (§4.7).
9. **CSV export link** (`usageExportURL`, RecordsTable.vue:176) and the SSE `EventSource` cannot carry headers → query parameter or blob.
10. **`parseAdminEvent` drops unknown types** (api.ts:336-345) → new `cluster` event must be whitelisted.
11. **Plaintext/loopback detection behind nginx** (admin_auth.go:104-107, :201) — server can't tell HTTPS from the request; audit `from`
    will be 127.0.0.1 behind the BT-panel nginx.
12. **Settings sync node-only keys**: D §9.1 lists `ADMIN_PASSWORD`, `AUTO_START`, `REQUEST_BODY_LOG` as node-only — these are not in
    `RuntimeConfig` at all (app/admin.go:1455, preserved from the node's own `.env` on save). JSON-level merge must drop
    `auth_states`, `listen_addr`, `proxy_api_key` and read-only fields; `overload_retry`/`overload_pause` decision (H §4.7).
13. **Synchronous claim** (Dev C2 limit 5; cluster_claim.go:243-328): not used by C3 (0 accounts), but `restart` of an inert node =
    process restart (H §4.6) and the first `start` downloads Camoufox (camoufoxnative/download.go:132 `runtime/camoufox`).
14. **Version match**: `nodeVersion()` hashes the running executable (cluster_claim.go:483-508); with a glibc-driven `CGO_ENABLED=0`
    rebuild the node sha ≠ controller sha by design.
15. **start.sh prints the admin token URL** (`admin_hint`, start.sh:341-355) on `start`/`status`; dispatcher output must be redacted with
    the node's admin token as a known secret.
16. **Install dir is the `aistudio` home** (P §11.2) → `.ssh/authorized_keys` inside it; bundle install / `wipe` must skip `.ssh`.
17. **P line refs that moved**: router.go:128 → :133; start.sh:507 → :548; admin.go `UpdateRuntimeConfig` → app/admin.go:1474-1752.
18. **Audit and secret store do not exist**; `internal/vault/redact.go` is the redaction-type precedent; no Go log-rotation helper.

## 13. Docs that C3 updates (current anchors)

- README.md: config table row `CLUSTER_MODE` (:908), invalid-values paragraph (:910), files table `runtime/cluster/` (:1336),
  `### 多服务器（预览）` (:1346-1356), 503 row (:1619).
- README_en.md: `CLUSTER_MODE` row (:831), invalid-values (:833), files (:1284), Multiple servers section (:1300-1308).
- .env.example: cluster block (:388-394).
- docs/logging.md `## 多服务器` (:656-755); docs/protocol.md `### 多服务器：管理接口与节点内部接口` (:1888-1970) and the admin route
  table rows (:1342, :1377-1378, :1642); docs/development.md `### 多服务器模式与认领闸门（C2）` (:923-…, 15 known limits at its end);
  docs/cluster.md §3-§4, §9, §11; docs/cluster-plan.md progress header (:3-37) and §7; docs/handoff.md §4 item 6/7, §5 item 8.
