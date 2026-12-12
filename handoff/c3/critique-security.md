# C3 spec — security critique

Scope: /home/user/claude-work/c3/spec.md, read in full and checked against the code at 85bbd87 (repo unchanged; nothing
written outside /home/user/claude-work/c3/). Lens: SSH auth and host keys, the root password lifecycle, the restricted key
and forced-command dispatcher, sudo, file modes, secret leaks (logs, UI, errors, audit, tests), the node-view whitelist, and
the tokens passed between controller and node. Each finding names an exploit or leak path. Order: 5 major, 11 minor, 10 nit,
then 1 note outside the lens.

---

## Major

### 1. [major] The root-setup script writes as root into directories aistudio owns (symlink attack), so aistudio becomes root

- **Where:** Appendix B steps `user` and `authorized-key` (spec.md:2243-2267). These run again on every retry of a root step
  (D18, "restarts at login") and on every re-add of an existing node (preflight `install_dir_state=ours`; §11 step 24 says
  "add it again").
- **Problem:** As root, the script runs `install -d -o aistudio … "$INSTALL_DIR/.ssh"`, `touch "$akf"`,
  `grep -v … "$akf" >"$akf.new"`, `chown "$NODE_USER:$NODE_USER" "$akf.new"`, `chmod 0600 "$akf.new"` and `mv -f`. All of
  these paths are inside `$INSTALL_DIR` and `.ssh`, which aistudio owns. A shell `>` redirection, `touch`, `grep`, `chmod`
  and `chown` without `-h` all follow symlinks. `fs.protected_symlinks` does not help, because it covers only sticky
  world-writable directories.
- **Exploit:** Code running as aistudio runs `ln -s /etc/shadow "$INSTALL_DIR/.ssh/authorized_keys.new"`. Spec §0.9 item 2
  says a holder of the controller key has exactly that power, and so does a compromised Camoufox once C4 runs browsers on
  nodes. On the next root-setup, root truncates `/etc/shadow`, writes the aistudio-controlled authorized_keys lines into
  it, then chowns it to aistudio with mode 0600. aistudio then writes a root password hash and runs `su -`: it is now
  root. A second variant, `authorized_keys -> /etc/shadow`, makes root copy shadow's contents into a file that aistudio
  owns. Either way, the documented boundary "the key equals aistudio, not root" (§0.9 item 2, SEC9) does not hold.
- **Fix:**
  - Do every file operation below `$INSTALL_DIR` with the node user's privileges, passing the key line on stdin. For
    example: `runuser -u "$NODE_USER" -- sh -c 'umask 077; mkdir -p .ssh; …'`, or
    `setpriv --reuid=… --regid=… --init-groups`.
  - Root creates only `$INSTALL_DIR` itself, and only when the path is absent. Its parent is root-owned (see finding 6).
  - As a further check, refuse when `.ssh` or the AK path is a symlink or not a regular file or directory
    (`stat -c %F`, `find -P`).
  - Test: add `TestRootSetupSymlinkSafe` (setup_linux_test.go). Plant `.ssh/authorized_keys.new` and `.ssh` symlinks that
    point at a sentinel file outside the install dir; the sentinel must stay unchanged in content, owner and mode.
  - Mutation: remove the `runuser` wrapper; the test must then fail.

### 2. [major] Re-pinning after a host-key change takes one click; the "two-step confirmation" checks nothing unless the optional expected fingerprint is given

- **Where:** D20 (spec.md:271), §0.9 item 4, commit 6 Retry (spec.md:1440-1442), test 6.14, wizard step (4) "asks for a new
  fingerprint when the host key changed". This quietly drops R HK5 ("re-provisioning needs a new confirmation and the
  password"), and the D-list does not list it as a deviation.
- **Problem:** The page copies `fingerprint_confirmed` from the probe answer, and the server only checks that it equals the
  probe it recorded itself. That binding stops a key swap between probe and add, but nobody compares the fingerprint with
  anything outside the connection. A changed key on a node that was ready is the classic MITM signal, yet recovery is
  "probe + click".
- **Exploit:**
  1. An on-path attacker (hosting network, hijacked route, or DNS for a node added by hostname) presents its own host key.
  2. The node shows `host_key_changed`. The admin probes again, sees a plausible `ED25519 SHA256:…`, and clicks. The key
     is now pinned to the attacker.
  3. The controller logs in with its key (the attacker's sshd accepts any key) and opens `direct-tcpip`.
  4. Over that channel it sends `X-Cluster-Token` (the node token) every 5 s. On reconnect the settings sync runs
     `GET`/`PUT /api/config` with `X-Admin-Token` and the controller's full config, including `proxy` and `proxy_pool`
     credentials (commit 7).
  5. If a root step is pending, the retry sends the root password to the attacker, who then has root on the real node.
  6. From C4 on, the claim would push account cookies to the attacker.
- **Fix:**
  - Re-pin after `host_key_changed` or `host_key_unknown` requires a non-empty `expected_fingerprint` that the user pastes
    from an outside source (provider console: `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub`). Otherwise answer
    409 `cluster_expected_fingerprint_required`. Show a red warning and the console instructions.
  - The retry's probe must be for the record's own `host:port`, or 409.
  - Add audit action `node.repin` (old and new fingerprint) and a WARN log line.
  - Initial add: make pasting the expected fingerprint the normal path. Replace the silently optional field with an
    explicit, audited checkbox "无法核对指纹，接受风险".
  - Record the HK5 deviation in §0.7.
  - Tests: retry with only probe + confirm → 409; with a matching expected fingerprint → re-pinned; with a probe for
    another host → 409.
  - Mutation: drop the requirement → test fails.
  - If the user should decide this, suggested question: "主机密钥变了以后，要求必须粘贴从服务商控制台看到的指纹才能重新确认，可以吗？（推荐：可以）"

### 3. [major] reveal-admin's 127.0.0.1 URL makes the browser send the controller's admin cookie to the node

- **Where:** D22, commit 6 Reveal-admin (`local_url`, `ssh_hint`, spec.md:1448), §11 step 22. The wizard's plaintext
  warning tells users to use `ssh -L` (spec.md:1791), and D21 counts 127.0.0.1 as secure.
- **Evidence:** Controller and node use the same cookie: `aistudio2api_admin`, host-only, `Path=/`
  (internal/api/admin_auth.go:146, :197-200). Cookies are not isolated by port (RFC 6265 §8.5), and SameSite=Strict counts
  every port on 127.0.0.1 as the same site.
- **Leak path:**
  - The admin reaches the controller through `ssh -L` at `http://127.0.0.1:<p>`, the secure path the spec recommends.
  - The admin then opens the node's `local_url` `http://127.0.0.1:<node_port>/?admin_token=…`. The browser sends
    `Cookie: aistudio2api_admin=<controller token>` to the node process.
  - The node's `Set-Cookie` then overwrites the controller's cookie. The admin is logged out of the controller, and the
    next controller visit sends the node token to the controller.
  - If the node process is compromised at aistudio level (C4 runs Camoufox on nodes), it reads the controller's admin
    token from the Cookie header. That token controls the whole controller: reveal-admin of every node, proxy
    credentials, the vault. This escalates from node to controller, against the intended trust direction.
- **Fix:**
  - Give the node URL a different cookie host, for example `local_url = http://n-<id>.localhost:<local_port>/?admin_token=…`
    (Chrome, Firefox and Edge resolve `*.localhost` to loopback). The `ssh_hint` uses a local port other than 2048.
  - Add UI text: never open a node and the controller on the same host name.
  - In node mode only, name the cookie `aistudio2api_admin_<node_id>`, so that a node's `Set-Cookie` cannot overwrite the
    controller's. Off-mode bytes are unchanged.
  - Tests: a web test for the URL form; an RM step 22 check that the controller page is still logged in after opening
    the node page.

### 4. [major] On the password-sudo path the password can reach root bash as a command line

- **Where:** §0.9 item 5 (N19), `fleet/rootsession.go` `DialRoot`/`Run` (spec.md:1201-1215), tests 5.11c and 6.17, the
  sshtest fake sudo.
- **Problem:**
  - Detection: `sudo -n true` fails, so the code checks the password with `sudo -k -S -p '' true`, then runs
    `sudo -k -S -p '' bash -s` with stdin = password line + script.
  - Some sudoers configs let the user run bash without a password but not `true`. Examples: `user ALL=(ALL) NOPASSWD:
    /usr/bin/bash`, a per-command `!authenticate`, a Cmnd_Alias. Then sudo does not read stdin, and root bash executes the
    password line.
- **Leak/exploit:**
  - Root runs the password as a command line: `;`, `|`, `$(…)` and backticks inside it run as root, and `>x`
    creates or truncates files.
  - bash prints `bash: line 1: <word>: command not found` with word-split or `$'…'`-quoted fragments. The exact-match
    Redactor misses these, so they are stored in `provision.json`, shown in the UI and written into L34.
  - The sentinel test cannot see this: `sentinel-PW-<random>` is one word with no special characters, and the fake sudo
    has no "NOPASSWD for bash only" mode.
- **Fix:** Never let the password reach bash.
  - Run `sudo -k -S -p '' -- bash -c 'IFS= read -r l; [ "$l" = "$0" ] || { IFS= read -r l; [ "$l" = "$0" ] || exit 97; }; exec bash -s' <nonce>`
    with stdin = password line, nonce line, script. The nonce is per-run, random, not secret, from a fixed alphabet.
  - If sudo consumed the password, bash's first line is the nonce. If not, the password is read into a variable and
    thrown away.
  - Add sshtest sudo mode `nopasswd-bash-only`.
  - Add a sentinel scenario whose password contains a space, `;`, `$(`, `'`, `"`, `\` and non-ASCII. Assert that the
    "password line executed by bash" counter stays 0.

### 5. [major] Node view shows the node's full admin token in its logs, so reveal-admin is not "the single audited exception"

- **Where:** D22, §0.9 item 8, SEC7, Q8. Appendix D forwards `/api/events` (the log stream behind the 日志 tab). E2E final
  walk at spec.md:1872-1874.
- **Evidence:** In every mode, `internal/app/app.go:278-280` logs
  `管理页面登录地址（…）| http://<addr>/?admin_token=<token>`. The request registry keeps that line and publishes it
  unredacted (internal/app/admin.go:1977-2000). Nothing under `internal/api` redacts `admin_token=` in logs.
- **Leak:** Node view → 日志 shows the full node admin token. There is no audit entry and no "click to show, show once".
  The token also ends up in screenshots and copied diagnostics. If the user answers Q8 (b) "不显示令牌", the answer has no
  effect.
- **Consequence for the spec's own test:** The e2e walk "no admin token outside `.admin-token` and `secrets/`" will fail on
  the child's `logs/`. Otherwise the implementer will exclude `logs/` and hide the leak.
- **Fix:**
  - In node mode, log the login line without the token, e.g. `管理页面登录地址：在主控服务器页用“显示直连管理地址”获取`.
    This is node-mode only, so off bytes are unchanged.
  - Keep the dispatcher's `start` filter.
  - As a second layer, node view masks `admin_token=[0-9A-Fa-f]+` in forwarded SSE and JSON bodies.
  - Tests: the node child's log and events contain no token; the e2e walk includes `logs/`.

---

## Minor

### 6. [minor] Install-dir validation allows directories on root's PATH and other sensitive places, and root chowns an existing empty directory

- **Where:** `ValidateInstallDir` (spec.md:773-775); preflight `install_dir_state=empty` is accepted; Appendix B runs
  `install -d -o aistudio -m 0750 "$INSTALL_DIR"`.
- **Problem:** The deny-list misses:
  - `/usr/local/sbin` and `/usr/local/bin`: empty on a fresh 22.04, first on root's PATH, and on the dispatcher's own PATH.
  - `/usr/local/lib/aistudio2api` (the dispatcher's directory).
  - `/tmp`, `/var/tmp`, `/dev/shm`, `/var/spool/*`, `/var/log`, `/var/cache`, `/var/backups`, `/snap`.
  - Paths inside another user's home (`/home/ubuntu/x`): that user can swap parent components between preflight and
    root-setup.
- **Exploit:** With install dir `/usr/local/sbin` (empty, so accepted), aistudio owns a directory on root's PATH. It plants
  `/usr/local/sbin/systemctl` or `apt-get`, which root runs on the next root-setup or in any admin shell: aistudio becomes
  root.
- **Fix:**
  - Replace the deny-list with an allow-list of roots: `/opt/<name>[/…]`, `/srv/<name>`, `/www/wwwroot/<name>[/…]`,
    `/data/<name>`.
  - Refuse any path that is, contains, or lies inside a directory on root's default PATH, or `/usr/local/lib/aistudio2api`.
  - Preflight checks that every ancestor up to `/` is root-owned and not group- or world-writable.
  - Root-setup creates the directory only when it is `absent`; it accepts `ours` but never chowns a pre-existing
    `empty` directory.
  - Add rows to `TestNodeInputValidation` and `TestPreflightChecks`.

### 7. [minor] Other controllers' keys are never removed (relevant right away with Q1 (b), the temporary acceptance controller)

- **Where:** Appendix B `authorized-key` deletes only the lines of `$CONTROLLER_ID`; D26; Q1 recommends a temporary
  controller; §11 step 24 "add it again"; limit 16 (hot disable keeps nodes).
- **Leak path:** A node is provisioned by the temporary controller and later (C4) added to the production controller. The
  temporary controller's restricted line stays in authorized_keys. Its private key, on a throwaway VM or in a snapshot or
  backup, keeps `install-bundle` access, i.e. code execution as aistudio on a production node that holds accounts from C4
  on. Decommissioning a controller without deleting its nodes has the same effect.
- **Fix:**
  - Root-setup keeps exactly one `aistudio2api-controller-*` line, the current one, and reports removed lines as `@@NOTE`.
  - Preflight reports `other_controller_keys=<ids>`, and the wizard warns "这台之前由主控 c-… 管理".
  - Q1 and §11 text: delete the node on the temporary controller (wipe ticked) before throwing that controller away. The
    "关闭主控模式" confirmation says the key stays authorized on the nodes.
  - Add a row to `TestRootSetupStubRun`.

### 8. [minor] The controller key is not bound to the controller's address (`from=`): a stolen key opens every node

- **Where:** §0.9 item 2 (key line); Q10.
- **Leak path:** BT-panel site backups of `/www/wwwroot/Chat2API`, often shipped to cloud storage, include
  `build/runtime/cluster/secrets/controller_ed25519`. From anywhere, `ssh -i key aistudio@<node> install-bundle <sha>`
  gives code execution on every node: proxy credentials now, account cookies from C4.
- **Fix:**
  - Add `from="<preflight ssh_client_ip>"` to the restricted line by default, with a wizard option to leave it out for a
    controller behind changing NAT.
  - Document recovery: a retry with the password re-runs root-setup with the new IP.
  - RM step: the same `ssh` from another host is refused.
  - Optionally keep the private key outside the site directory.
  - Suggested question: "主控的 SSH 密钥只允许从主控当前的公网 IP 登录节点（主控换 IP 后要输一次 root 密码重新装机这一步），可以吗？（推荐：可以）"

### 9. [minor] Node-view responses can run script in the controller's origin

- **Where:** D29: the response-header allowlist passes the node's `Content-Type` and `Content-Disposition` through
  unchanged. `/api/` responses carry no `nosniff` or CSP; a grep finds only internal/api/media_output.go:222.
- **Leak path:** A compromised node answers `/api/usage/records.csv` or `/api/requests/{id}/body` with
  `Content-Type: text/html` and `Content-Disposition: inline` plus a script. Any navigation to a node-view URL then runs
  JavaScript same-origin with the controller's admin cookie, which allows reveal-admin of every node and access to
  settings and the vault. Ways to navigate there: the CSV link, guarded today only by the `download` attribute
  (web/src/components/usage/RecordsTable.vue:177), whose behaviour with `inline` varies by browser; a user opening the URL
  in a tab; future links.
- **Fix:**
  - Set `X-Content-Type-Options: nosniff` and `Content-Security-Policy: sandbox; default-src 'none'` on every node-view
    response.
  - Map `Content-Type` to `application/json`, `text/event-stream`, `text/csv` or `text/plain`; anything else becomes
    `application/octet-stream`.
  - Force `attachment` on the CSV route.
  - Add a row to `TestNodeViewHeaderHygiene`.

### 10. [minor] Data coming from nodes has no size limits on the controller

- **Where:** `NodeConn.Exec` (streams to the caller's writers), `ParseCtlStatus(out []byte)`, `ParseCheckDeps`, the
  `read-admin-token` value stored in `secrets/`, status bodies (cluster_poll.go) and config bodies (cluster_sync.go).
- **DoS/leak path:** A node compromised at aistudio level (or through `~/.bashrc`, which Debian's bash sources for commands
  sshd runs, and which aistudio owns) can:
  - stream gigabytes on `status` or `check-deps`, or return a huge status JSON every 5 s. The controller runs out of
    memory, and the production service with every account goes down.
  - return a crafted `read-admin-token` value, which the controller stores and replays in headers.
- **Fix:**
  - Cap output collection for parsed verbs at 64 KiB (`io.LimitReader`; fail with category `dispatcher`).
  - Cap status bodies at 1 MiB and config bodies at 4 MiB.
  - Validate the admin token on the controller against `^[0-9a-f]{64}$` (what admin_token.go:30-33 writes).
  - Test with an oversized fake node.

### 11. [minor] The redactor and the sentinel test cover too few encodings and do not define ordering

- **Where:** §0.9 items 6 and 9; `OutputBuffer` (lines cut at 1000 characters); `TestProvisionSentinelNeverPersisted`.
- **Problem:**
  - Exact replacement covers only the raw and URL-encoded forms. It misses JSON-escaped forms (`\"`, `\\`, and
    `<`/`&` from Go's HTML-safe encoder), shell-quoted forms (`'…'\''…'`, `$'…'`), and secrets split across
    `Write` calls or across the 1000-character cut.
  - The spec does not say that redaction happens on whole lines before truncation.
  - `sentinel-PW-<random>` contains no character that any encoder changes, so the test cannot see these gaps.
- **Fix:**
  - Redact whole assembled lines before truncating, carrying `len(secret)−1` bytes across writes.
  - Add JSON-escaped forms (HTML escaping on and off), `PathEscape`/`QueryEscape` and base64 forms.
  - Use a sentinel containing a space, `'`, `"`, `\`, `<&>`, `$`, `%` and non-ASCII, and assert that every form is absent.

### 12. [minor] Delete reports "no key installed" and skips revocation when root-setup failed after it installed the key

- **Where:** D26 ("never reached root-setup → local-only delete"); L45 `装机没有装上密钥，未清理`; Appendix B order: the
  `authorized-key` step runs before `disable-root-password` and `ufw`, which can `exit 21`.
- **Leak path:** `sshd -t` fails after the key line is written. Then `root_setup_done=false`, so delete is local-only and
  logs that no key was installed, while the controller key stays authorized on the node.
- **Fix:**
  - Record `key_installed` once the `@@STEP` marker after `authorized-key` is seen.
  - Delete tries `revoke-self` whenever `key_installed` is set.
  - Choose the L45 text from that flag.
  - Add a test.

### 13. [minor] The groups of a pre-existing `aistudio` user are not checked

- **Where:** Appendix C checks only `user_home`; root-setup's `usermod -p '*' -s /bin/bash` keeps supplementary groups.
- **Leak path:** On a reused node where `aistudio` is already in `sudo`, `admin`, `docker`, `lxd` or `disk`, or has sudoers
  rules, the controller key equals root, against §0.9 item 2.
- **Fix:**
  - Preflight emits `user_groups` and `sudo -l -U <user>`.
  - Membership in `sudo admin wheel root adm docker lxd disk shadow`, or any sudoers grant, is fatal.
  - Add test rows.

### 14. [minor] §11 step 8 puts the root password on a command line

- **Where:** spec.md:1931-1940: `grep -rlaF -- "$PW" …` and `journalctl … | grep -cF -- "$PW"`.
- **Leak:** While these scans run (seconds to minutes over `/var/log` and `/www/wwwlogs`), the password sits in
  `/proc/<pid>/cmdline`, which every local user can read on Ubuntu (no `hidepid`). On the BT controller, other sites and
  users (e.g. PHP running as `www`) can capture it; auditd or process accounting may log it.
- **Fix:** Pass the pattern through a pipe: `grep -rlaF -f <(printf '%s\n' "$PW") …` and
  `… | grep -cF -f <(printf '%s\n' "$PW")`.

### 15. [minor] The audit log cannot tell who acted and does not record node-view actions

- **Where:** D39 (`from` = RemoteAddr, always 127.0.0.1 behind BT nginx). D29 forwards
  `POST /api/studio-keys/{id}/reveal`, `/export`, `/api/control/*`, `DELETE /api/logs` and others with no controller audit
  entry.
- **Leak path:** Node Studio API keys can be revealed or exported through the controller with no record anywhere; the node
  does not audit admin calls either.
- **Fix:**
  - When RemoteAddr is loopback, also record `X-Real-IP`/`X-Forwarded-For` as `via`, marked untrusted.
  - Audit every non-GET node-view request (`nodeview.<method>`, route pattern, node, status) and the studio-key export.

### 16. [minor] Script tests run as root in the offline gate and can change the host

- **Where:** §0.5 runs `/tmp/p.test` for `app` and `cluster/fleet` via `sudo unshare -n`. `setup_linux_test.go` runs the
  rendered root script with real `cat`, `sed -i`, `touch`, `mv`, `rm` and `chmod`. Dispatcher tests use
  `NODE_USER` = current user, which is root in that run.
- **Risk:** If a template line is missing `$ROOT`, or a stub is missing from PATH, the gate modifies the host's `/etc`,
  `/usr/local/lib`, sshd configuration or users.
- **Fix:**
  - Skip these tests when `os.Geteuid()==0`, unless they run in a private mount namespace (`unshare -m` with tmpfs over
    `/etc`, `/usr/local`, `/home`, `/root`, `/var`), or re-exec them as an unprivileged user.
  - Add a static test: every absolute path in `root-setup.sh.tmpl` and `preflight.sh` is `$ROOT`-prefixed.

---

## Nit

17. **[nit] `restrict,port-forwarding` turns remote forwarding (`-R`) back on; `permitopen` limits only `-L`.**
    §0.9 item 3 says "Port forwarding is limited to 127.0.0.1:<node_port>", which is wrong for `-R`. A key holder can
    listen on any unprivileged loopback port of the node. For example, it can hold `<node_port>` during `restart` and
    receive the controller's `X-Cluster-Token`, `X-Admin-Token` and settings payload. Little is gained beyond aistudio's
    own access, but the stated property is false.
    - Fix: add `permitlisten="127.0.0.1:1"`. OpenSSH's key option has no `none`, and aistudio cannot bind a privileged
      port. Verify on 22.04 / OpenSSH 8.9.
    - RM step: `ssh -N -R 18081:127.0.0.1:22 …` prints "remote port forwarding failed". Also check `ssh -t` (no pty) and
      `sftp` (exit 64).

18. **[nit] The dispatcher fixes PATH, but its tests rely on PATH stubs (spec.md:1130-1131 vs :2154).**
    - Resolve it with a key in the root-owned conf, never with an environment variable. Ubuntu's sshd passes
      client-chosen `LANG`/`LC_*` (`AcceptEnv`), and aistudio's `~/.bashrc` runs before the forced command.
    - State: "the dispatcher reads no environment variable other than `SSH_ORIGINAL_COMMAND`".

19. **[nit] SecretBytes edge cases.**
    - A duplicate `"password"` key makes encoding/json call `UnmarshalJSON` twice, leaving the first slice unwiped.
    - A decode error midway leaves partially decoded bytes.
    - A retry body may carry a password that the retry does not need.
    - Keyboard-interactive answers "every non-echo question", for any number of rounds.
    - Fix: `UnmarshalJSON` wipes any previous value and wipes on error; the handler always `defer`s `Wipe`;
      keyboard-interactive answers one round, and only prompts matching `/password|密码/i`.

20. **[nit] Error messages of `write-env` and `write-node-json` must never echo stdin.** The lines carry
    `PROXY`/`PROXY_API_KEY` and the node token, and stderr is stored as step output. Report the line number or key name
    only, and add a test.

21. **[nit] Strings from the node go into log lines unchecked.** `cluster_proto`, `version.revision`, `inert_reason` and
    `binary_sha256` feed L40, L42, L52 and the alerts, and `internal/cluster/proto.go` has no validation, so `\n` or `|`
    can forge log lines. Validate formats first (proto `^\d+\.\d+$`, hex digests), and map unknown inert reasons to
    "未知".

22. **[nit] Root sessions must never request a PTY.** With a PTY, the terminal echoes the password line on stdin into
    stdout. State the rule, and assert that sshtest's `pty-req` counter stays 0.

23. **[nit] Browser handling of the root password and the revealed token.**
    - Put `autocomplete="new-password"` on the password field and `autocomplete="off"` on the user field, outside a
      `<form>` submit, so browsers do not offer to save and sync the node root password under the controller's origin.
    - Clear the field after every response, not only after 202.
    - For reveal-admin's copy button, note that clipboard managers keep history.

24. **[nit] Probe warnings.**
    - Warn when the probed host key is already pinned for a different address: cloned images share host keys, so one
      node could impersonate another.
    - By default, refuse probing loopback or the controller's own addresses: adding the controller to itself would run
      root-setup on the production machine.

25. **[nit] D23's "same `vcs.revision`" is not an integrity check.** Build info is plain data that whoever can write the
    program directory controls. Document that `aistudio2api-node` is trusted like the running binary, print its sha256
    in the step output, and require `vcs.modified=false`.

26. **[nit] The strict knownhosts callback fails on `net.Pipe`.** x/crypto/ssh/knownhosts/knownhosts.go:348 calls
    `SplitHostPort(remote.String())` on `"pipe"`. The synctest tests 4.11, 4.12 and 6.18 therefore need a conn wrapper
    that reports a `*net.TCPAddr`. Say so in the spec, so that nobody adds a test bypass of the strict callback to
    production code.

---

## Outside the lens (flagged because it affects the fingerprint)

27. **The node process inherits the dispatcher's `export LC_ALL=C`.**
    - Appendix A step 1 sets it, and the `start`/`restart` verbs run `./start.sh` with that environment.
    - start.sh fills its launch variables from `run/watchdog.conf` only when they are absent (start.sh:72-74,
      :1183-1206). So the node process and Camoufox run with `LC_ALL=C` and ignore `write-launch-env`.
    - Cron-watchdog restarts use `watchdog.conf`, so the locale changes between restarts.
    - Fix: run start.sh with `env -u LC_ALL -u LC_MESSAGES -u LANG` (or save and restore the caller's environment).
      Assert the node process's locale in the e2e test.

---

## Checked and sound (no finding)

- The probe uses key exchange only: no auth methods, sentinel error, all four counters are tested at 0.
- The key is pinned before login, the algorithm is pinned, and there is no TOFU fallback on `ErrHostKeyUnknown`.
- The dispatcher matches the whole command before splitting with `LC_ALL=C`; it uses no `eval`/`source`; its conf is
  root-owned and found relative to `$0`; it checks the user.
- `install-bundle` checks the listing (type `-`/`d`, name allow-list), and `fs.protected_hardlinks` blocks hardlinks.
- `wipe` keeps `.ssh`, and `revoke-self` matches only the last field.
- Secrets travel only on stdin.
- The request-header allowlist drops Cookie, Origin, Sec-Fetch and forwarding headers; `admin_token` and `cluster_node`
  queries are stripped; the node's 401 becomes 502.
- `/api/vault*` and `/api/cluster/*` are never proxied; the target is a fixed `127.0.0.1:<port>` through `permitopen`,
  with no proxy.
- `RuntimeConfig` has no `admin_password`, so settings sync cannot copy `ADMIN_PASSWORD` to nodes, and D9 blanks it in
  the node `.env`.
- The admin token and node token are 64 hex characters, so the redactor's 64-hex rule also catches them in step output.
- The secrets layout (0700/0600, no secret in `state.json`, M35) and the off-mode surfaces in §0.10 are sound.
