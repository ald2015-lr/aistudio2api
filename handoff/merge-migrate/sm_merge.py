
# =====================================================================================================================
# merge-migrate（合并迁移）的命令：build-merge.sh 把这一部分接在 sm.py 后面（去掉 sm.py 末尾的 main() 调用），
# 生成 merge-migrate.sh 内嵌的 sm.py。split-migrate.sh 不包含这一部分（它内嵌的 sm.py 原样不变）。
# 只用 sm.py 里已有的函数与标准库；不打印任何代理地址、账号密码、API Key、Cookie 或管理令牌。
# =====================================================================================================================

import difflib  # sm.py 没有 import 的标准库模块（cronrestore 用）

SPLIT_ROOT = os.environ.get("SM_SPLIT_ROOT", "")
TARGET_NAME = os.environ.get("SM_TARGET", "")
TGT_APP_NAME = os.environ.get("SM_TGT_APP", "")
CRON_MARKER = "# aistudio2api-autostart"
CRON_START_RE = re.compile(r'"([^"]+)/start\.sh"')
HARD_ENV_RE = re.compile(r"^(PROXY_POOL_[A-Z_]+|AISTUDIO_AUTH_STATES|LISTEN_ADDR|PROXY|CLUSTER_MODE)$")
REDACT_TOKEN_RE = re.compile(r"(admin_token=)[0-9A-Fa-f]+")
REDACT_URL_RE = re.compile(r"([A-Za-z][A-Za-z0-9+.\-]*://)[^/@\s]+@")


def sha16(text):
    return hashlib.sha256((text or "").encode("utf-8")).hexdigest()[:16]


def refuse(msg):
    print("[拒绝] " + msg, file=sys.stderr)


def redact_text(text):
    return REDACT_URL_RE.sub(r"\1***@", REDACT_TOKEN_RE.sub(r"\1<已隐藏>", text or ""))


def head_list(items, n=5):
    items = list(items)
    return ", ".join(str(i) for i in items[:n]) + ("…" if len(items) > n else "")


def mplan():
    return load_json(rpath("mplan.json"), None) or {}


def in_range(port, rng):
    try:
        return rng is not None and int(rng[0]) <= int(port) <= int(rng[1])
    except (TypeError, ValueError):
        return False


def int_or(value, default=0):
    try:
        return int(value)
    except (TypeError, ValueError):
        return default


def time_key(text):
    seconds = parse_time(text or "")
    return seconds if seconds is not None else float("inf")


def zero_time(text):
    return not text or str(text).startswith("0001-01-01")


def read_tsv(path):
    rows = []
    if not os.path.exists(path):
        return rows
    with open(path, encoding="utf-8") as handle:
        for line in handle:
            line = line.rstrip("\n")
            if line:
                rows.append(line.split("\t"))
    return rows


def write_tsv(path, rows):
    temporary = path + ".tmp-%d" % os.getpid()
    fd = os.open(temporary, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as handle:
        for row in rows:
            handle.write("\t".join(str(c) for c in row) + "\n")
    os.rename(temporary, path)


def proc_rss_kb(pid):
    try:
        with open("/proc/%d/status" % pid, encoding="utf-8", errors="replace") as handle:
            for line in handle:
                if line.startswith("VmRSS:"):
                    return int(line.split()[1])
    except (OSError, ValueError, IndexError):
        pass
    return 0


def cfx_stats(app):
    """APP/runtime/camoufox/ 下启动的浏览器进程数与 VmRSS 之和（逻辑路径与物理路径都认，与 start.sh 相同）。"""
    prefixes = {os.path.join(app, "runtime", "camoufox") + "/", os.path.join(os.path.realpath(app), "runtime", "camoufox") + "/"}
    count = rss = 0
    for name in os.listdir("/proc"):
        if not name.isdigit():
            continue
        try:
            arg0 = proc_read(int(name), "cmdline").split(b"\0")[0].decode("utf-8", "replace")
        except OSError:
            continue
        if any(arg0.startswith(p) for p in prefixes):
            count += 1
            rss += proc_rss_kb(int(name))
    return count, rss


def meminfo():
    values = {}
    try:
        with open("/proc/meminfo") as handle:
            for line in handle:
                parts = line.split()
                if len(parts) >= 2 and parts[0] in ("MemTotal:", "MemAvailable:"):
                    values[parts[0][:-1]] = int(parts[1])
    except OSError:
        pass
    return values.get("MemTotal", 0), values.get("MemAvailable", 0)


READY_RE = re.compile(r"协议运行时就绪 \| 账户=(\d+) \| 耗时=([0-9A-Za-zµ.]+)")


def ready_line_of(log_path):
    """日志里最后一行“协议运行时就绪 | 账户=N | 耗时=X”：返回 'N|X'（只有数字与时长）。"""
    try:
        size = os.path.getsize(log_path)
        with open(log_path, "rb") as handle:
            handle.seek(max(0, size - 8 * 1024 * 1024))
            data = handle.read().decode("utf-8", "replace")
    except OSError:
        return ""
    found = ""
    for match in READY_RE.finditer(data):
        found = "%s|%s" % (match.group(1), match.group(2))
    return found


DUR_RE = re.compile(r"(\d+(?:\.\d+)?)(h|ms|µs|us|ns|m|s)")


def go_duration(text):
    """Go 的时长写法（1m2.5s、850ms）→ 秒；认不出时返回 None。"""
    text = (text or "").strip()
    if not text:
        return None
    total, pos = 0.0, 0
    unit = {"h": 3600, "m": 60, "s": 1, "ms": 0.001, "us": 1e-6, "µs": 1e-6, "ns": 1e-9}
    for match in DUR_RE.finditer(text):
        if match.start() != pos:
            return None
        total += float(match.group(1)) * unit[match.group(2)]
        pos = match.end()
    return total if pos == len(text) else None


def account_dirs(roots):
    """每个账户目录里的账户（不含以点开头的目录）：返回 (rows[(id, root)], 问题列表)。"""
    rows, problems, seen = [], [], {}
    for root in roots:
        if os.path.isfile(os.path.join(root, "account.json")) or os.path.isfile(os.path.join(root, "storage-state.json")):
            problems.append("SOURCE 的 AISTUDIO_AUTH_STATES 里的 %s 本身就是一个账户目录，本脚本不处理" % root)
            continue
        try:
            names = sorted(os.listdir(root))
        except OSError:
            continue
        for name in names:
            if name.startswith("."):
                continue
            directory = os.path.join(root, name)
            if not os.path.isdir(directory):
                continue
            if not (os.path.isfile(os.path.join(directory, "account.json")) or os.path.isfile(os.path.join(directory, "storage-state.json"))):
                continue
            if name in seen:
                problems.append("账户目录 %s 同时在 %s 与 %s 里" % (name, seen[name], root))
                continue
            seen[name] = root
            rows.append((name, root))
    return rows, problems


def stash_dirs(roots, prefix):
    """账户目录里以 prefix 开头的隐藏目录：[(路径, 含凭据的账户数)]。"""
    found = []
    for root in roots:
        try:
            names = sorted(n for n in os.listdir(root) if n.startswith(prefix))
        except OSError:
            continue
        for name in names:
            path = os.path.join(root, name)
            held = 0
            try:
                for sub in os.listdir(path):
                    if os.path.isfile(os.path.join(path, sub, "account.json")) or os.path.isfile(os.path.join(path, sub, "storage-state.json")):
                        held += 1
            except OSError:
                pass
            found.append((path, held))
    return found


def cron_is_mine(line, app_dir):
    """与 start.sh cron_line_is_ours 相同：带标记，且执行的是 app_dir 的 start.sh（逻辑路径或物理路径）。"""
    if CRON_MARKER not in line:
        return False
    match = CRON_START_RE.search(line)
    if not match:
        return False
    path = match.group(1)
    app = app_dir.rstrip("/") or "/"
    real = os.path.realpath(app)
    if path in (app, real):
        return True
    return os.path.isdir(path) and os.path.realpath(path) == real


def stdin_lines():
    text = read_stdin_text()
    lines = text.split("\n")
    if lines and lines[-1] == "":
        lines.pop()
    return lines


def cmd_croncheck(which, app_dir):
    for line in stdin_lines():
        if (which == "mine") == cron_is_mine(line, app_dir):
            print(line)


def read_lines(path):
    with open(path, encoding="utf-8", errors="surrogateescape") as handle:
        lines = handle.read().split("\n")
    if lines and lines[-1] == "":
        lines.pop()
    return lines


def cron_restore_order(others, saved, full, mine):
    """把合并前保存的本目录的行（saved，原样）放回 others（现在的 crontab 去掉本目录的行）里它们原来的位置。
    full 是合并前完整的 crontab（没有时为 None），mine(line) 判断是不是本目录的行。
    - 别的行合并后没有变：结果就是合并前完整的 crontab；
    - 别的行变了：每一行跟在合并前它前面最近的、现在还在的那一行后面（前面没有还在的行时放在它后面最近的还在的行前面，
      都不在时放在最后）；
    - full 缺失或与 saved 对不上：放在最后（旧的做法）。"""
    if full is None or [l for l in full if mine(l)] != saved:
        return others + saved
    full_others = [l for l in full if not mine(l)]
    if full_others == others:
        return list(full)
    where = {}
    for tag, i1, i2, j1, _ in difflib.SequenceMatcher(None, full_others, others, autojunk=False).get_opcodes():
        if tag == "equal":
            for k in range(i2 - i1):
                where[i1 + k] = j1 + k
    slots = collections.defaultdict(list)
    k = 0  # full 里这一行前面有几行别的行
    for line in full:
        if not mine(line):
            k += 1
            continue
        before = [where[j] + 1 for j in range(k - 1, -1, -1) if j in where][:1]
        after = [where[j] for j in range(k, len(full_others)) if j in where][:1]
        slots[before[0] if before else (0 if k == 0 else (after[0] if after else len(others)))].append(line)
    result = []
    for pos in range(len(others) + 1):
        result.extend(slots.get(pos, []))
        if pos < len(others):
            result.append(others[pos])
    return result


def cmd_cronrestore(saved_path, app_dir, full_path=""):
    """新 crontab = 现在的 crontab 去掉本目录的行，再把合并前保存的本目录的行（原样）放回原来的位置（按 full_path：合并前完整的
    crontab）。"""
    others = [l for l in stdin_lines() if not cron_is_mine(l, app_dir)]
    saved = read_lines(saved_path)
    full = read_lines(full_path) if full_path and os.path.isfile(full_path) else None
    for line in cron_restore_order(others, saved, full, lambda l: cron_is_mine(l, app_dir)):
        print(line)


# ---------------------------------------------------------------- SOURCE 检查（plan / apply 的检查部分）

def cmd_msrcscan(crontab_path, autostart_path):
    os.environ["ALLOW_SRC_STATE"] = "1"  # 生成服务不是 RUNNING 只记下（rollback 时恢复原状态），不拒绝
    data, problems = collect_source()
    notes = list(data.get("notes") or [])
    cfg = api_ok("GET", "/api/config", what="读取配置")
    url = (cfg.get("proxy_pool") or {}).get("url") or ""
    data["pool_url_sha"] = sha16(url) if url else ""
    data["wwl"] = cfg.get("warm_worker_limit")
    data["maw"] = cfg.get("max_active_workers")
    data["limits"] = worker_limits(cfg, len([a for a in data["accounts"] if a.get("pool") == "pro"]))
    fx = data.get("fixed_status") or {}
    fixed_file = None
    try:
        fixed_file = load_json(os.path.join(APP, "runtime", "proxy-pool-fixed.json"), None)
    except ValueError:
        problems.append("SOURCE 的固定分配表 runtime/proxy-pool-fixed.json 读不出来")
    data["fixed_file"] = None
    loaded_ids = set(a["id"] for a in data["accounts"])
    if fixed_file is not None:
        entries = fixed_file.get("accounts") or {}
        data["fixed_file"] = {"since": fixed_file.get("since"), "port_start": fixed_file.get("port_start"),
                              "port_end": fixed_file.get("port_end"), "entries": len(entries),
                              "stray": len([i for i in entries if i not in loaded_ids]),
                              "excluded": sorted(int(k) for k in (fixed_file.get("excluded") or {}) if str(k).isdigit()),
                              "halted": not zero_time((fixed_file.get("auto") or {}).get("halted_at"))}
    elif data["mode"] == "static" and data["fixed"]:
        problems.append("SOURCE 上没有 runtime/proxy-pool-fixed.json（固定分配表），无法得到每个账户的端口记录")
    start, end = data["port_start"], data["port_end"]
    pooled = [a for a in data["accounts"] if not a["own"]]
    # S2/S3：每个走 IP 池的账户都要有固定端口；不能有正在登录/导入的新账户
    unassigned = [a["id"] for a in pooled if not (start <= a["port"] <= end)]
    if int(fx.get("unassigned") or 0) > 0 or unassigned:
        problems.append("有 %d 个走 IP 池的账户没有固定端口（例如 %s），等它们分到端口（fixed.unassigned=0）后再来" % (
            max(len(unassigned), int(fx.get("unassigned") or 0)), head_list(unassigned, 3) or "-"))
    if int(fx.get("reserved") or 0) > 0:
        problems.append("SOURCE 有 %s 个新账户正在登录/导入（已预留端口），等它们完成后再运行；合并期间不要添加或登录账户" % fx.get("reserved"))
    if int(fx.get("transitional") or 0) > 0:
        notes.append("SOURCE 有 %s 个过渡中的 Worker（此刻不在自己的固定端口上）：合并后它们在 TARGET 上直接用固定端口（与 SOURCE 下次重启相同，不算换 IP）" % fx.get("transitional"))
    # S4：账户目录
    roots = src_roots(data.get("auth_states"))
    rows, dir_problems = account_dirs(roots)
    problems.extend(dir_problems)
    dir_ids = set(r[0] for r in rows)
    missing = sorted(loaded_ids - dir_ids)
    if missing:
        problems.append("SOURCE 号池里有 %d 个账户在账户目录里找不到目录（例如 %s），本脚本无法把它们带走" % (len(missing), head_list(missing, 3)))
    unloaded = sorted(dir_ids - loaded_ids)
    data["dirs"] = [{"id": i, "root": r} for i, r in rows]
    data["unloaded"] = unloaded
    data["missing_dirs"] = missing
    # S5：上次合并留下的暂存目录；拆分留下的暂存目录只是提示
    data["merge_stash"] = [{"path": p, "n": n} for p, n in stash_dirs(roots, ".merge-migrate-")]
    data["split_stash"] = [{"path": p, "n": n} for p, n in stash_dirs(roots, ".split-migrate-")]
    for item in data["merge_stash"]:
        if item["n"]:
            problems.append("SOURCE 账户目录里有上次合并留下的暂存目录 %s（含 %d 个账户的凭据）：先对那次运行 rollback；"
                            "确认是不再需要的旧副本后再移走它" % (item["path"], item["n"]))
        else:
            notes.append("SOURCE 账户目录里有上次合并留下的空暂存目录 %s（不含凭据，可以删除）" % item["path"])
    for item in data["split_stash"]:
        notes.append("SOURCE 账户目录里有拆分迁移留下的暂存目录 %s（%d 个已迁到 TARGET 的账户的旧副本，程序不会载入；合并不动它）" % (
            item["path"], item["n"]))
    # S7：别的自启方式
    cron_lines = []
    try:
        with open(crontab_path, encoding="utf-8", errors="replace") as handle:
            cron_lines = handle.read().split("\n")
    except OSError:
        pass
    mine = [l for l in cron_lines if l.strip() and cron_is_mine(l, APP)]
    real = os.path.realpath(APP)
    others = [l for l in cron_lines if l.strip() and not l.lstrip().startswith("#") and not cron_is_mine(l, APP) and
              (APP in l or real in l or ("aistudio2api" in l and not (CRON_MARKER in l and CRON_START_RE.search(l))))]
    data["cron_mine"] = len(mine)
    data["cron_other"] = [redact_text(l)[:200] for l in others]
    autostart = []
    try:
        with open(autostart_path, encoding="utf-8", errors="replace") as handle:
            autostart = sorted(set(l.strip() for l in handle if l.strip()))
    except OSError:
        pass
    data["autostart_files"] = autostart
    if data["cron_other"] or autostart:
        notes.append("这些可能在 SOURCE 停止后把它拉起：%s；apply 会观察 QUIET_WAIT 秒，被拉起就停下。即使以后被拉起，SOURCE 账户目录已经移走，不会运行任何账户" % (
            "；".join(["crontab：" + l for l in data["cron_other"][:5]] + ["文件：" + f for f in autostart[:10]])))
    # S9：集群状态
    values = env_values(env_read_lines(os.path.join(APP, ".env")))
    penv = proc_env(data["pid"])
    if os.path.exists(os.path.join(APP, "runtime", "cluster")) or values.get("CLUSTER_MODE", "").strip() or penv.get("CLUSTER_MODE", "").strip():
        problems.append("SOURCE 设置了 CLUSTER_MODE 或有 runtime/cluster（多服务器功能的状态）；本脚本只处理没有集群状态的两台服务器")
    # 容量与本机信息
    data["rss_kb"] = proc_rss_kb(data["pid"])
    data["cfx_n"], data["cfx_rss_kb"] = cfx_stats(APP)
    data["memtotal_kb"], data["memavail_kb"] = meminfo()
    data["nproc"] = os.cpu_count() or 0
    try:
        with open("/etc/machine-id") as handle:
            data["machine_id"] = handle.read().strip()
    except OSError:
        data["machine_id"] = ""
    if os.environ.get("MM_TEST_FAKE_MACHINE_ID"):
        data["machine_id"] = os.environ["MM_TEST_FAKE_MACHINE_ID"]  # 测试：模拟两台用同一个系统镜像装的服务器
    try:
        with open("/proc/sys/kernel/random/boot_id") as handle:
            data["boot_id"] = handle.read().strip()
    except OSError:
        data["boot_id"] = ""
    data["app_real"] = real
    key = (penv.get("PROXY_API_KEY") or "").strip() or values.get("PROXY_API_KEY", "")
    data["apikey_sha"] = sha16(key) if key else ""
    data["ready_line"] = ready_line_of(os.path.join(APP, "logs", "aistudio2api.log"))
    data["transfer_bytes"] = dirs_size(rows)
    try:
        with open(os.path.join(APP, "aistudio2api"), "rb") as handle:
            data["binsha"] = hashlib.sha256(handle.read()).hexdigest()[:16]
    except OSError:
        data["binsha"] = ""
    data["notes"] = notes
    data["problems"] = problems
    data["printed_problems"] = list(problems)
    save_json(rpath("src.json"), data)
    say("SOURCE：PID %s，版本 %s，生成服务 %s%s" % (data["pid"], data.get("version") or "?", data.get("state"),
                                              "" if data.get("state") == "RUNNING" else "（记下，rollback 时恢复为这个状态）"))
    say("  出口方式：模式=%s 固定分配=%s 代理主机=%s 端口段=%d-%d 自动换坏 IP 上限=%d" % (
        data["mode"], "开" if data["fixed"] else "关", data["endpoint"] or "-", start, end, data["auto_replace"]))
    if data["mode"] == "static" and data["fixed"]:
        say("  固定分配：参与端口=%s 账户=%s 每端口=%s-%s 不在号池的记录=%s 未分配=%s 预留=%s 过渡中Worker=%s 停用端口=%s 暂停端口=%s" % (
            fx.get("ports"), fx.get("accounts"), fx.get("min_per_port"), fx.get("max_per_port"), fx.get("stray") or 0,
            fx.get("unassigned") or 0, fx.get("reserved") or 0, fx.get("transitional") or 0, fx.get("excluded_total") or 0,
            fx.get("paused_ports") or 0))
    say("  账户目录：%d 个账户（号池载入 %d 个，没有载入 %d 个）；本目录的开机自启/守护 crontab 行：%d 行" % (
        len(rows), len(loaded_ids), len(unloaded), len(mine)))
    for note in notes:
        warn(note)
    if problems:
        for problem in problems:
            refuse(problem)
        sys.exit(3)


def dirs_size(rows):
    total = 0
    for account_id, root in rows:
        for name in WHITELIST:
            try:
                total += os.path.getsize(os.path.join(root, account_id, name))
            except OSError:
                pass
    return total


# ---------------------------------------------------------------- 合并方案

def table_ports(table):
    return collections.Counter(int_or((e or {}).get("port")) for e in ((table or {}).get("accounts") or {}).values())


# 两张分配表里都有的账户按“账户现在在哪一边”分类（在号池里，或在那一边的账户目录里有目录 = 在那一边）：
# t_only：只在 TARGET（SOURCE 表里是旧记录，合并时不带过去，按 TARGET 的端口）；s_only：只在 SOURCE（去掉 TARGET 表里的旧记录）；
# neither：两边都没有（保留 TARGET 的记录）；both：两边都有（拒绝：同一个账户不能同时在两台服务器）
BOTH_CLASSES = ("t_only", "s_only", "neither", "both")


def classify_both(ids, s_live, t_live):
    cls = collections.OrderedDict((k, []) for k in BOTH_CLASSES)
    for account_id in sorted(ids):
        s, t = account_id in s_live, account_id in t_live
        cls["both" if s and t else ("s_only" if s else ("t_only" if t else "neither"))].append(account_id)
    return cls


def dropped_of(cls):
    """合并时去掉的记录：{"source": SOURCE 表里去掉的账户, "target": TARGET 表里去掉的账户}。"""
    return {"source": sorted(cls["t_only"] + cls["neither"]), "target": sorted(cls["s_only"])}


def both_class_notes(cls):
    """两张表里都有的账户（不拒绝的几类）的说明，只给数量。"""
    notes = []
    if cls["t_only"]:
        notes.append("有 %d 个账户两边的固定分配表里都有记录、账户现在在 TARGET 上（SOURCE 的号池与账户目录里都没有它）："
                     "SOURCE 表里的是旧记录，合并时不带过去，这些账户照常按 TARGET 表里现在的端口运行（rollback 时 SOURCE 表里的旧记录原样恢复）" % len(cls["t_only"]))
    if cls["s_only"]:
        notes.append("有 %d 个账户两边的固定分配表里都有记录、账户现在在 SOURCE 上（TARGET 的号池与账户目录里都没有它）："
                     "TARGET 表里的是旧记录，合并时去掉，这些账户按 SOURCE 表里的端口运行（rollback 时 TARGET 表里的旧记录原样恢复）" % len(cls["s_only"]))
    if cls["neither"]:
        notes.append("有 %d 个账户两边的固定分配表里都有记录、两边的号池与账户目录里都没有它：保留 TARGET 表里的记录，SOURCE 表里的不带过去"
                     "（rollback 时原样恢复）" % len(cls["neither"]))
    return notes


def merge_fixed_core(sfix, tfix, s_range, t_range, s_pooled, t_pooled, live=None):
    """两张固定分配表合并成一张（端口段 = 两段之和）。返回 (记录, 问题列表)。
    live = (SOURCE 上的账户, TARGET 上的账户)：两张表里都有的账户按 classify_both 只留一边的记录；不给时一律拒绝。"""
    problems = []
    for name, table in (("SOURCE", sfix), ("TARGET", tfix)):
        if not table or table.get("version") != 1:
            problems.append("%s 的固定分配表读不出来或版本不是 1" % name)
    if problems:
        return None, problems
    s0, s1 = int(s_range[0]), int(s_range[1])
    t0, t1 = int(t_range[0]), int(t_range[1])
    if not (s1 < t0 or t1 < s0):
        problems.append("两边端口段重叠（SOURCE %d-%d，TARGET %d-%d）" % (s0, s1, t0, t1))
    elif s1 + 1 != t0 and t1 + 1 != s0:
        gap = (s1 + 1, t0 - 1) if s1 < t0 else (t1 + 1, s0 - 1)
        problems.append("两边端口段不相邻（SOURCE %d-%d，TARGET %d-%d；中间的 %d-%d 会新加入 TARGET 的端口段）" % (s0, s1, t0, t1, gap[0], gap[1]))
    sacc = sfix.get("accounts") or {}
    tacc = tfix.get("accounts") or {}
    both = sorted(set(sacc) & set(tacc))
    drop = {"source": [], "target": []}
    if live is None:
        if both:
            problems.append("有 %d 个账户同时在两边的固定分配表里（例如 %s）" % (len(both), head_list(both)))
    else:
        cls = classify_both(both, set(live[0]), set(live[1]))
        if cls["both"]:
            problems.append("有 %d 个账户同时在两边的固定分配表里，而且两边都有这个账户（在号池里或有账户目录，例如 %s）："
                            "同一个账户不能同时在两台服务器；先处理掉再来" % (len(cls["both"]), head_list(cls["both"])))
        drop = dropped_of(cls)
        sacc = collections.OrderedDict((k, v) for k, v in sacc.items() if k not in set(drop["source"]))
        tacc = collections.OrderedDict((k, v) for k, v in tacc.items() if k not in set(drop["target"]))
    s_out = sorted("%s→%s" % (i, e.get("port")) for i, e in sacc.items() if not (s0 <= int_or(e.get("port")) <= s1))
    if s_out:
        problems.append("SOURCE 固定分配表里有 %d 条记录的端口不在 SOURCE 端口段 %d-%d（例如 %s）" % (len(s_out), s0, s1, head_list(s_out)))
    t_out = sorted("%s→%s" % (i, e.get("port")) for i, e in tacc.items() if not (t0 <= int_or(e.get("port")) <= t1))
    if t_out:
        problems.append("TARGET 固定分配表里有 %d 条记录的端口不在 TARGET 端口段 %d-%d（例如 %s）" % (len(t_out), t0, t1, head_list(t_out)))
    shared = sorted(set(table_ports({"accounts": sacc})) & set(table_ports({"accounts": tacc})))
    if shared:
        problems.append("端口 %s 在两边的固定分配表里都有账户" % head_list(shared, 10))
    nos = sorted(i for i in s_pooled if i not in sacc)
    if nos:
        problems.append("SOURCE 固定分配表里没有 %d 个走 IP 池的账户的端口（例如 %s）" % (len(nos), head_list(nos)))
    not_ = sorted(i for i in t_pooled if i not in tacc)
    if not_:
        problems.append("TARGET 固定分配表里没有 %d 个走 IP 池的账户的端口（例如 %s）" % (len(not_), head_list(not_)))
    if problems:
        return None, problems
    record = collections.OrderedDict()
    record["version"] = 1
    record["saved_at"] = now_rfc3339()
    sinces = [x for x in (sfix.get("since"), tfix.get("since")) if not zero_time(x)]
    if sinces:
        record["since"] = sorted(sinces, key=time_key)[0]
    record["port_start"] = min(s0, t0)
    record["port_end"] = max(s1, t1)
    accounts = collections.OrderedDict()
    merged = dict(sacc)
    merged.update(tacc)
    for account_id in sorted(merged):
        accounts[account_id] = merged[account_id]
    record["accounts"] = accounts
    excluded = collections.OrderedDict()
    for table, lo, hi in ((sfix, s0, s1), (tfix, t0, t1)):
        for key, at in sorted((table.get("excluded") or {}).items()):
            if str(key).isdigit() and lo <= int(key) <= hi:
                excluded[str(int(key))] = at
    if excluded:
        record["excluded"] = excluded
    auto = merge_auto(sfix.get("auto"), tfix.get("auto"), (s0, s1), (t0, t1), drop)
    if auto:
        record["auto"] = auto
    return record, []


def auto_key_account(field, key):
    """auto.affected 的键是账户；auto.sessions 的键是“账户#会话”。"""
    key = str(key)
    return key[:key.rfind("#")] if field == "sessions" and "#" in key else key


def merge_auto(sa, ta, s_range, t_range, drop=None):
    if not sa and not ta:
        return None
    sa, ta = sa or {}, ta or {}
    drop = drop or {}
    auto = collections.OrderedDict()
    for field in ("ports", "replaced"):
        part = collections.OrderedDict()
        for side, rng in ((sa, s_range), (ta, t_range)):
            for key, value in sorted((side.get(field) or {}).items()):
                if str(key).isdigit() and in_range(key, rng):
                    part[key] = value
        if part:
            auto[field] = part
    for field in ("sessions", "affected"):
        # 去掉了分配表旧记录的那一边，它关于这个账户的自动换记录也不带过去
        part = {k: v for k, v in (sa.get(field) or {}).items() if auto_key_account(field, k) not in set(drop.get("source") or ())}
        part.update({k: v for k, v in (ta.get(field) or {}).items() if auto_key_account(field, k) not in set(drop.get("target") or ())})
        if part:
            auto[field] = collections.OrderedDict(sorted(part.items()))
    chosen = ta if not zero_time(ta.get("halted_at")) else (sa if not zero_time(sa.get("halted_at")) else None)
    if chosen:
        for field in ("halted_at", "halted_count", "halted_reason", "halted_key"):
            if chosen.get(field):
                auto[field] = chosen[field]
    after = sorted(set(sa.get("after_halt") or []) | set(ta.get("after_halt") or []))
    if after:
        auto["after_halt"] = after
    return auto


def same_machine_check(kv, src):
    """T9：TARGET 是不是本机的同一个程序目录。返回 (拒绝原因, 说明)。
    判断依据是 SOURCE 这次在自己的运行目录里写下的随机标记文件：TARGET 上同一路径有同样内容的文件（NONCE_SEEN=1）= 同一个文件系统
    （同一台机器）。/etc/machine-id 相同不能说明是同一台机器：用同一个系统镜像装的服务器 machine-id 相同。"""
    problems, infos = [], []
    same_app = kv.get("APP_REAL") == src.get("app_real")
    same_mid = bool(kv.get("MACHINE_ID")) and kv.get("MACHINE_ID") == src.get("machine_id")
    if "NONCE_SEEN" not in kv:
        # 没有做随机标记检查（不应发生）：按 machine-id 与程序目录都相同拒绝
        if same_mid and same_app:
            problems.append("TARGET 与 SOURCE 是同一台机器上的同一个程序目录")
    elif kv.get("NONCE_SEEN") == "1":
        if same_app:
            problems.append("TARGET 与 SOURCE 是同一台机器上的同一个程序目录（TARGET 上读得到 SOURCE 这次写下的随机标记文件，程序目录都是 %s）" %
                            src.get("app_real"))
        else:
            infos.append("TARGET 与 SOURCE 在同一台机器上（TARGET 上读得到 SOURCE 这次写下的随机标记文件），程序目录不同（SOURCE %s，TARGET %s）：按两个程序处理" % (
                src.get("app_real"), kv.get("APP_REAL")))
    elif same_mid:
        infos.append("两台服务器的 /etc/machine-id 相同，多半是同一个系统镜像装的；已确认是两台不同的机器（TARGET 上读不到 SOURCE 这次写下的随机标记文件）%s" % (
            "；两边的 boot_id 也相同（同一台宿主机上的两个容器？文件系统不同，按两台服务器处理）"
            if kv.get("BOOT_ID") and kv.get("BOOT_ID") == src.get("boot_id") else ""))
    return problems, infos


def cmd_mselect(tprobe_path):
    src = load_json(rpath("src.json"))
    tprobe = load_json(tprobe_path, {}) or {}
    kv = tprobe.get("kv") or {}
    problems = []
    notes = []
    infos = []
    already = set(src.get("printed_problems") or [])
    text = read_stdin_text()
    tcfg = None
    if text.strip():
        try:
            tcfg = json.loads(text)
        except ValueError:
            tcfg = None
    tstatus = load_json(rpath("t-status.json"), None)
    tpp = (tstatus or {}).get("proxy_pool") or {}
    tfx = tpp.get("fixed") or {}
    taccounts = load_accounts(rpath("t-accounts.json"), endpoint_host(tpp.get("endpoint"))) if tstatus else []
    try:
        tfixed = load_json(rpath("plan-tfixed.json"), None)
    except ValueError:
        tfixed = None
    # T1-T5：TARGET 本身
    if kv.get("APP_OK") != "1":
        problems.append("TARGET 上没有程序目录 %s" % TGT_APP_NAME)
    for tool in ("curl", "tar", "sha256sum", "base64", "sed", "grep"):
        if kv.get("HAVE_" + tool) != "1":
            problems.append("TARGET 上没有 %s 命令" % tool)
    if kv.get("HAVE_aistudio2api") != "1":
        problems.append("TARGET 程序目录里没有可执行的 aistudio2api")
    if kv.get("RUNNING") != "1":
        problems.append("TARGET 上的程序没有在运行（合并需要读取它的运行状态）；先在 TARGET 上 cd %s && ./start.sh start" % TGT_APP_NAME)
    elif not tstatus:
        problems.append("TARGET 管理接口没有响应（读不到 /api/status）")
    if tprobe.get("BADROOT"):
        problems.append("TARGET 的 AISTUDIO_AUTH_STATES 包含 %s（旧的 auth-returned/auth-incoming 或程序目录本身），请先改掉" % ",".join(tprobe["BADROOT"]))
    if tprobe.get("ROOTACCOUNT"):
        problems.append("TARGET 的 AISTUDIO_AUTH_STATES 里有路径本身就是一个账户目录（%s），本脚本不处理" % ",".join(tprobe["ROOTACCOUNT"]))
    if tprobe.get("STAGING"):
        problems.append("TARGET 账户目录里有拆分迁移留下的暂存目录 %s：确认没用后移走（split-migrate 的 rollback 会清理它）" % ",".join(tprobe["STAGING"]))
    if int_or(kv.get("MSTAGING_N")) > 0:
        problems.append("TARGET 账户目录里有上次合并留下的暂存目录 %s（%s 个账户凭据的副本，程序不载入）。那次合并还有记录时先运行 rollback；"
                        "已经回滚完（或回滚时用 TARGET_GONE=1 跳过了 TARGET）时：确认这些账户在 SOURCE 上正常运行、不在 TARGET 的账户目录里，"
                        "然后在 TARGET 上把这个目录移出账户目录（例如 mv 到 /root/ 下，确认无用后删除），再运行 plan" % (
                            kv.get("MSTAGING_LIST", ""), kv.get("MSTAGING_N")))
    envkeys = [k for k in (kv.get("ENVKEYS") or "").split(",") if k]
    hard = [k for k in envkeys if HARD_ENV_RE.match(k)]
    if hard:
        problems.append("TARGET 进程环境变量里设置了 %s（优先于 .env，重启后会不同）；去掉这些环境变量、重启 TARGET 后再来" % ",".join(hard))
    elif "AUTO_START" in envkeys:
        notes.append("TARGET 进程环境变量里设置了 AUTO_START（优先于 .env）：合并时 TARGET 重启后生成服务按它决定是否自动启动，脚本会在核对端口后再启动生成服务")
    if kv.get("CLUSTER") == "1":
        problems.append("TARGET 设置了 CLUSTER_MODE 或有 runtime/cluster（多服务器功能的状态）；本脚本只处理没有集群状态的两台服务器")
    # T6：TARGET 运行状态
    s_range = [src["port_start"], src["port_end"]]
    t_range = None
    if tstatus:
        if tpp.get("mode") != "static" or tfx.get("mode") != "static":
            problems.append("TARGET 运行中的 IP 池不是静态固定分配（mode=%s fixed=%s）" % (tpp.get("mode"), tfx.get("mode") or "-"))
        if tpp.get("endpoint") != src.get("endpoint"):
            problems.append("TARGET 的代理主机 %s 与 SOURCE %s 不同" % (tpp.get("endpoint") or "-", src.get("endpoint") or "-"))
        if int(tfx.get("unassigned") or 0):
            problems.append("TARGET 有 %s 个走 IP 池的账户没有固定端口，等它们分到端口后再来" % tfx.get("unassigned"))
        if int(tfx.get("reserved") or 0):
            problems.append("TARGET 有 %s 个新账户正在登录/导入，等它们完成后再运行；合并期间不要在两边添加或登录账户" % tfx.get("reserved"))
    # T7：TARGET 配置（只在内存里比较）
    t_auto = None
    if tcfg is not None:
        tpc = tcfg.get("proxy_pool") or {}
        t_range = [int_or(tpc.get("port_start")), int_or(tpc.get("port_end"))]
        if (tpc.get("mode") or "") != "static" or tcfg.get("proxy_pool_fixed") is not True:
            problems.append("TARGET 不是静态 IP 池 + 固定分配（PROXY_POOL_MODE=static、PROXY_POOL_FIXED=true）")
        if not tpc.get("url") or sha16(tpc.get("url")) != src.get("pool_url_sha"):
            problems.append("TARGET 的 PROXY_POOL_URL 与 SOURCE 不同（内容不显示）")
        if tcfg.get("service_restart_required"):
            problems.append("TARGET 有需要“重启生成服务”才生效的配置改动；先处理（重启 TARGET）后再来")
        t_auto = tcfg.get("proxy_pool_fixed_auto_replace")
        if t_auto is None:
            t_auto = 10
        if t_auto != src.get("auto_replace"):
            notes.append("两边“坏 IP 自动换端口”上限不同（SOURCE %s，TARGET %s）：合并后按 TARGET 的 %s" % (src.get("auto_replace"), t_auto, t_auto))
        if tstatus and (tpp.get("port_start"), tpp.get("port_end")) != tuple(t_range):
            problems.append("TARGET 的 .env 端口段 %d-%d 与运行中的 %s-%s 不同（改了 .env 还没生效）" % (t_range[0], t_range[1], tpp.get("port_start"), tpp.get("port_end")))
    elif kv.get("RUNNING") == "1":
        problems.append("读不到 TARGET 的 /api/config")
    # T9：同一台机器、同一个程序目录
    t9_problems, t9_infos = same_machine_check(kv, src)
    problems.extend(t9_problems)
    infos.extend(t9_infos)
    # B1：端口段
    union = None
    if t_range and t_range[0] and t_range[1]:
        s0, s1 = s_range
        t0, t1 = t_range
        if not (s1 < t0 or t1 < s0):
            problems.append("两边端口段重叠（SOURCE %d-%d，TARGET %d-%d）" % (s0, s1, t0, t1))
        elif s1 + 1 != t0 and t1 + 1 != s0:
            gap = (s1 + 1, t0 - 1) if s1 < t0 else (t1 + 1, s0 - 1)
            problems.append("两边端口段不相邻（SOURCE %d-%d，TARGET %d-%d；中间的 %d-%d 会新加入 TARGET 的端口段）" % (s0, s1, t0, t1, gap[0], gap[1]))
        else:
            union = [min(s0, t0), max(s1, t1)]
    # B2：同一个账户在两边
    s_dir_ids = [d["id"] for d in src.get("dirs") or []]
    t_dir_ids = list(tprobe.get("accounts") or [])
    both_dirs = sorted(set(s_dir_ids) & set(t_dir_ids))
    if both_dirs:
        problems.append("TARGET 上已经有 %d 个与 SOURCE 同名的账户目录（例如 %s），同一个账户不能同时在两台服务器；先处理掉再来" % (len(both_dirs), head_list(both_dirs)))
    both_loaded = sorted(set(a["id"] for a in src["accounts"]) & set(a["id"] for a in taccounts))
    if both_loaded:
        problems.append("有 %d 个账户同时在两边的号池里（例如 %s）" % (len(both_loaded), head_list(both_loaded)))
    # B3：合并固定分配表（预演）。两张表里都有的账户按账户现在在哪一边分类（号池或账户目录）
    merged = None
    s_pooled = [a["id"] for a in src["accounts"] if not a["own"]]
    t_pooled = [a["id"] for a in taccounts if not a["own"]]
    s_live = set(a["id"] for a in src["accounts"]) | set(s_dir_ids)
    t_live = set(a["id"] for a in taccounts) | set(t_dir_ids)
    try:
        sfix = load_json(os.path.join(APP, "runtime", "proxy-pool-fixed.json"), None)
    except ValueError:
        sfix = None
    cls = classify_both(set(((sfix or {}).get("accounts") or {})) & set(((tfixed or {}).get("accounts") or {})), s_live, t_live)
    drop = dropped_of(cls)
    infos.extend(both_class_notes(cls))
    if t_range and t_range[0]:
        merged, fix_problems = merge_fixed_core(sfix, tfixed, s_range, t_range, s_pooled, t_pooled, (s_live, t_live))
        for problem in fix_problems:
            if problem not in problems:
                problems.append(problem)
        if merged is not None:
            save_json(rpath("plan-merged.json"), merged, indent=2)
    # B4：熔断
    if (src.get("fixed_file") or {}).get("halted") or not zero_time(((tfixed or {}).get("auto") or {}).get("halted_at")):
        notes.append("%s的“坏 IP 自动换端口”处于熔断状态：合并后保持熔断，需要时在 TARGET 管理页恢复自动换" % (
            "两边" if (src.get("fixed_file") or {}).get("halted") and not zero_time(((tfixed or {}).get("auto") or {}).get("halted_at"))
            else ("SOURCE " if (src.get("fixed_file") or {}).get("halted") else "TARGET ")))
    # T8：磁盘
    size = int(src.get("transfer_bytes") or 0)
    free = int_or(kv.get("FREE_KB")) * 1024
    if free and free < size * 2 + 200 * 1024 * 1024:
        problems.append("TARGET 账户目录所在磁盘剩余 %d MB，不够放合并过去的账户（约 %d MB，需要留出 2 倍余量再加 200 MB）" % (free // 1048576, size // 1048576))
    # T10：TARGET 的 PROXY 或 TARGET 账户自己的代理指向 SOURCE 段端口
    tconf = sorted(set(p for p in (tprobe.get("own_pool_ports") or []) if in_range(p, s_range)))
    if tconf or in_range(tprobe.get("proxy_pool_port"), s_range):
        notes.append("TARGET 的 PROXY 或 TARGET 账户自己的代理指向 SOURCE 段端口（%s）：合并后它们与这些端口上的账户在同一台服务器上共用 IP（拆分之前也是这样）" % (
            ",".join(str(p) for p in (tconf + ([tprobe["proxy_pool_port"]] if in_range(tprobe.get("proxy_pool_port"), s_range) else [])))))
    # 抽样：SOURCE 段里有账户、不是停用端口的端口（头、中、尾）
    excluded = set((src.get("fixed_file") or {}).get("excluded") or [])
    ports = sorted(set(a["port"] for a in src["accounts"] if not a["own"] and in_range(a["port"], s_range)))
    ports = [p for p in ports if p not in excluded] or ports
    sample = []
    if ports:
        for index in sorted({0, len(ports) // 2, len(ports) - 1}):
            sample.append(ports[index])
    own_groups = collections.OrderedDict()
    for a in sorted(src["accounts"], key=lambda x: x["id"]):
        if a["own"] and a["state"] in USABLE and a.get("own_hash"):
            own_groups.setdefault(a["own_hash"], []).append(a["id"])
    own_samples = [{"hash": h, "n": len(ids), "example": ids[0]} for h, ids in list(own_groups.items())[:3]]
    # 计数
    s_pooled_acc = [a for a in src["accounts"] if not a["own"]]
    t_pooled_acc = [a for a in taccounts if not a["own"]]
    s_loaded_ids = set(a["id"] for a in src["accounts"])
    t_loaded_ids = set(a["id"] for a in taccounts)
    counts = {
        "s_dirs": len(s_dir_ids), "s_loaded": len(src["accounts"]), "s_pooled": len(s_pooled_acc),
        "s_own": len(src["accounts"]) - len(s_pooled_acc), "s_unloaded": len(src.get("unloaded") or []),
        # 不在号池里的记录：只数合并后真正带过去的（两张表里都有、合并时去掉的那一边不算）
        "s_stray": len([i for i in ((sfix or {}).get("accounts") or {}) if i not in s_loaded_ids and i not in set(drop["source"])]),
        "t_dirs": len(t_dir_ids), "t_loaded": len(taccounts), "t_pooled": len(t_pooled_acc),
        "t_own": len(taccounts) - len(t_pooled_acc), "t_unloaded": len(set(t_dir_ids) - t_loaded_ids),
        "t_stray": len([i for i in ((tfixed or {}).get("accounts") or {}) if i not in t_loaded_ids and i not in set(drop["target"])]),
    }
    both_counts = collections.OrderedDict((k, len(v)) for k, v in cls.items())
    # 停机估计：TARGET 上次启动“协议运行时就绪 | 账户=n | 耗时=d”
    downtime = None
    ready = kv.get("READY_LINE") or ""
    if "|" in ready:
        n_text, d_text = ready.split("|", 1)
        seconds = go_duration(d_text)
        if seconds is not None and int_or(n_text) > 0:
            downtime = int(seconds * (int_or(n_text) + counts["s_dirs"]) / int_or(n_text)) + 90 + 30
    plan = {
        "created": now_rfc3339(), "target": TARGET_NAME, "s_range": s_range, "t_range": t_range, "union": union,
        "endpoint": src.get("endpoint"), "s_state": src.get("state"), "t_state": (tstatus or {}).get("state"),
        "s_auto": src.get("auto_replace"), "t_auto": t_auto, "sample_ports": sample, "own_samples": own_samples,
        "own_samples_n": len(own_samples), "counts": counts, "transfer_bytes": size, "downtime_est": downtime,
        "t_primary": kv.get("PRIMARY", ""), "t_wwl": (tcfg or {}).get("warm_worker_limit"), "t_maw": (tcfg or {}).get("max_active_workers"),
        "t_apikey_sha": kv.get("APIKEY_SHA", ""), "notes": notes,
        "t_excluded": sorted(int(k) for k in ((tfixed or {}).get("excluded") or {}) if str(k).isdigit()),
        "s_excluded": sorted(excluded), "both_tables": both_counts, "infos": infos,
        "t_limits": worker_limits(tcfg, len([a for a in taccounts if a.get("pool") == "pro"])), "t_mem": [int_or(kv.get("MEMTOTAL_KB")), int_or(kv.get("MEMAVAIL_KB"))],
    }
    plan["problems"] = list(src.get("problems") or []) + [p for p in problems if p not in already]
    save_json(rpath("mplan.json"), plan, indent=1)
    print_mplan(src, plan, taccounts, tfixed)
    for line in infos:
        info(line)
    for note in notes:
        warn(note)
    new = [p for p in problems if p not in already]
    for problem in new:
        refuse(problem)
    if plan["problems"]:
        sys.exit(3)


def per_port_range(accounts, rng, excluded=()):
    counts = collections.Counter(a["port"] for a in accounts if not a["own"] and in_range(a["port"], rng))
    if not rng:
        return "-"
    values = [counts.get(p, 0) for p in range(int(rng[0]), int(rng[1]) + 1) if p not in set(excluded)]
    return "%d-%d" % (min(values), max(values)) if values else "-"


def print_mplan(src, plan, taccounts, tfixed):
    s_range, t_range, union = plan["s_range"], plan["t_range"], plan["union"]
    say("")
    say("代理主机：%s（只显示协议和主机）" % (plan["endpoint"] or "-"))
    if t_range and union:
        say("SOURCE 端口段 %d-%d（%d 个端口） + TARGET 端口段 %d-%d（%d 个端口） → 合并后 TARGET 端口段 %d-%d（%d 个端口）" % (
            s_range[0], s_range[1], s_range[1] - s_range[0] + 1, t_range[0], t_range[1], t_range[1] - t_range[0] + 1,
            union[0], union[1], union[1] - union[0] + 1))
    elif t_range:
        say("SOURCE 端口段 %d-%d，TARGET 端口段 %d-%d（不能合并，见下面的 [拒绝]）" % (s_range[0], s_range[1], t_range[0], t_range[1]))
    table = collections.OrderedDict()
    for side, accounts in (("s", src["accounts"]), ("t", taccounts)):
        for a in accounts:
            row = table.setdefault(a["pool"], collections.Counter())
            row[side + "_all"] += 1
            if a["state"] in USABLE:
                row[side + "_ok"] += 1
    say("账户（可用 = ready/busy/cooldown/proxy_paused）：")
    say("  %-8s %18s %18s %18s" % ("号池", "SOURCE 可用/全部", "TARGET 可用/全部", "合并后 可用/全部"))
    total = collections.Counter()
    for pool in sorted(table):
        row = table[pool]
        total.update(row)
        say("  %-8s %18s %18s %18s" % (pool, "%d/%d" % (row["s_ok"], row["s_all"]), "%d/%d" % (row["t_ok"], row["t_all"]),
                                       "%d/%d" % (row["s_ok"] + row["t_ok"], row["s_all"] + row["t_all"])))
    say("  %-8s %18s %18s %18s" % ("合计", "%d/%d" % (total["s_ok"], total["s_all"]), "%d/%d" % (total["t_ok"], total["t_all"]),
                                   "%d/%d" % (total["s_ok"] + total["t_ok"], total["s_all"] + total["t_all"])))
    c = plan["counts"]
    say("  SOURCE：走 IP 池 %d 个、自己的代理 %d 个、账户目录里没有载入的 %d 个；固定分配表里不在号池的记录 %d 个（随合并带过去）" % (
        c["s_pooled"], c["s_own"], c["s_unloaded"], c["s_stray"]))
    say("  TARGET：走 IP 池 %d 个、自己的代理 %d 个、账户目录里没有载入的 %d 个；固定分配表里不在号池的记录 %d 个" % (
        c["t_pooled"], c["t_own"], c["t_unloaded"], c["t_stray"]))
    say("  全部 %d 个 SOURCE 账户目录都会搬到 TARGET（包括自己设了代理、没有载入的）" % c["s_dirs"])
    say("每个端口的账户数：SOURCE 段 %s，TARGET 段 %s（合并不改变任何端口上的账户）" % (
        per_port_range(src["accounts"], s_range, plan["s_excluded"]), per_port_range(taccounts, t_range, plan["t_excluded"])))
    say("停用（换 IP）端口：SOURCE %d 个、TARGET %d 个（合并后照旧停用）" % (len(plan["s_excluded"]), len(plan["t_excluded"])))
    say("要传到 TARGET 的账户文件：约 %.1f MB" % (plan.get("transfer_bytes", 0) / 1048576.0))
    say("抽样测试端口：%s" % (",".join(str(p) for p in plan.get("sample_ports") or []) or "-"))
    if plan.get("own_samples"):
        say("账户自己的代理抽样：%s" % "；".join("#%d（%d 个账户，例如 %s）" % (i + 1, s["n"], s["example"])
                                          for i, s in enumerate(plan["own_samples"])))


def mb(kb):
    return int_or(kb) / 1024.0


PARTS = (("normal", "普通"), ("ultra", "Ultra"), ("pro", "Pro"), ("extra", "补充池"))


def worker_limits(cfg, pro_n):
    """各分区生效中的 Worker 上限 {"parts": {分区: [常驻, 峰值]}, "pro_pool", "pro_accounts"}，取自 /api/config（程序按 .env 与默认值
    算好的值）。Pro 分区只在 PRO_POOL=true 时列出、补充池只在 EXTRA_POOL=true 时列出；旧版本没有的项不列出。"""
    cfg = cfg or {}
    parts = collections.OrderedDict()
    for key, prefix in (("normal", ""), ("ultra", "ultra_"), ("pro", "pro_"), ("extra", "extra_")):
        if key == "pro" and not cfg.get("pro_pool"):
            continue
        if key == "extra" and not cfg.get("extra_pool"):
            continue
        w, m = cfg.get(prefix + "warm_worker_limit"), cfg.get(prefix + "max_active_workers")
        if w is not None or m is not None:
            parts[key] = [int_or(w), int_or(m)]
    return {"parts": parts, "pro_pool": bool(cfg.get("pro_pool")), "pro_accounts": int_or(pro_n)}


def counted_parts(limits, pro_accounts=None):
    """计入浏览器上限的分区（与程序的 proxyPoolCapacity 相同：Pro 分区只在 PRO_POOL=true 且有 Pro 账户时计入）。"""
    parts = (limits or {}).get("parts") or {}
    n = (limits or {}).get("pro_accounts", 0) if pro_accounts is None else pro_accounts
    return [k for k, _ in PARTS if k in parts and (k != "pro" or n > 0)]


def limits_text(limits, pro_accounts=None):
    parts = (limits or {}).get("parts") or {}
    if not parts:
        return "读不到", 0
    counted = counted_parts(limits, pro_accounts)
    items = []
    for key, label in PARTS:
        if key in parts:
            items.append("%s %d/%d%s" % (label, parts[key][0], parts[key][1], "" if key in counted else "（没有 Pro 账户，不运行）"))
    peak = sum(parts[k][1] for k in counted)
    return "，".join(items) + "；峰值合计 %d" % peak, peak


def cmd_mcapacity():
    """plan 与 apply 确认前打印：容量说明与停机说明（只用 src.json、tprobe.json、mplan.json）。只是说明，不拒绝。"""
    src = load_json(rpath("src.json")) or {}
    tp = load_json(rpath("tprobe.json"), {}) or {}
    kv = tp.get("kv") or {}
    plan = mplan()
    c = plan.get("counts") or {}
    n_t, n_s = int_or(c.get("t_dirs")), int_or(c.get("s_dirs"))
    t_total, t_avail = int_or(kv.get("MEMTOTAL_KB")), int_or(kv.get("MEMAVAIL_KB"))
    s_total, s_avail = int_or(src.get("memtotal_kb")), int_or(src.get("memavail_kb"))
    t_used = t_total - t_avail if t_total and t_avail else 0
    s_used = s_total - s_avail if s_total and s_avail else 0
    gb = lambda kb: mb(kb) / 1024
    tl, sl = plan.get("t_limits") or {}, src.get("limits") or {}
    say("容量（请判断 TARGET 能否承载全部账户）：")
    say("  TARGET：内存 MemTotal %.1f GB，可用 MemAvailable %.1f GB，已用约 %.1f GB（MemTotal - MemAvailable）；CPU %s 核，负载 %s" % (
        gb(t_total), gb(t_avail), gb(t_used), kv.get("NPROC") or "?", (kv.get("LOADAVG") or "?").replace(" ", "/")))
    say("          程序 RSS %d MB；浏览器进程 %d 个，RSS 相加约 %d MB（每个浏览器有多个进程，相加时共用的内存被重复计算，比实际占用大得多）" % (
        mb(kv.get("RSS_KB")), int_or(kv.get("CFX_N")), mb(kv.get("CFX_RSS_KB"))))
    t_text, t_peak = limits_text(tl)
    say("          Worker 上限（常驻/峰值）：%s" % t_text)
    say("  SOURCE：内存 MemTotal %.1f GB，可用 %.1f GB，已用约 %.1f GB；程序 RSS %d MB；浏览器进程 %d 个，RSS 相加约 %d MB（同样偏大）" % (
        gb(s_total), gb(s_avail), gb(s_used), mb(src.get("rss_kb")), int_or(src.get("cfx_n")), mb(src.get("cfx_rss_kb"))))
    s_text, s_peak = limits_text(sl)
    say("          Worker 上限（常驻/峰值）：%s" % s_text)
    # 合并后 TARGET 有没有 Pro 账户：两边的 Pro 账户都到 TARGET（TARGET 开着 PRO_POOL 时组成 Pro 分区）
    pro_after = int_or(tl.get("pro_accounts")) + int_or(sl.get("pro_accounts"))
    after_text, after_peak = limits_text(tl, pro_after)
    say("  合并后 TARGET 有 %d 个账户（现在 %d 个）。内存主要花在运行中的 Worker 上（每个 Worker 一个浏览器），同时运行的 Worker 数" % (n_t + n_s, n_t))
    say("  由 TARGET 的 Worker 上限决定、与账户数无关（账户多了只让程序 RSS 略有增加）：")
    per_worker = t_used / float(t_peak) if t_used and t_peak else 0.0
    if after_peak > t_peak:
        # TARGET 开着 PRO_POOL、现在没有 Pro 账户：合并过去的 Pro 账户让 Pro 分区开始运行，不改上限也会多出这些 Worker
        extra = after_peak - t_peak
        say("    （合并后 TARGET 有了 Pro 账户，Pro 分区开始运行：峰值合计从 %d 个变为 %d 个）" % (t_peak, after_peak))
        if per_worker:
            more = per_worker * extra
            say("    - 不改 TARGET 的上限：内存也会比现在多，最多多 %d 个 Worker（Pro 分区），按下面每个 Worker 的粗略估计约多 %.1f GB；"
                "TARGET 现在可用 %.1f GB：%s" % (extra, gb(more), gb(t_avail),
                                              "够" if more <= t_avail else "不够（差约 %.1f GB），先在 TARGET 管理页调小 Pro 分区上限，或先加内存" % gb(more - t_avail)))
        else:
            say("    - 不改 TARGET 的上限：内存也会比现在多，最多多 %d 个 Worker（Pro 分区）" % extra)
    elif t_used:
        say("    - 不改 TARGET 的上限：内存大致保持现在的水平（已用约 %.1f GB）" % gb(t_used))
    if after_peak and s_peak:
        # “现在两台合计”是合并前两边各自的峰值之和（TARGET 用现在的 t_peak，不是合并后的 after_peak）
        now_peak = t_peak + s_peak
        pct = int(round(100.0 * after_peak / now_peak))
        say("    - %s两台合计的峰值 Worker 从 %d 个变为 %d 个，%s（不改设置时）" % (
            "但" if after_peak < now_peak else "", now_peak, after_peak,
            "总吞吐大约降到现在两台合计的 %d%%" % pct if after_peak < now_peak else "总吞吐不低于现在两台合计"))
    sums = []
    for key, label in PARTS:
        a, b = ((tl.get("parts") or {}).get(key)), ((sl.get("parts") or {}).get(key))
        if a or b:
            sums.append("%s %d/%d" % (label, (a or [0, 0])[0] + (b or [0, 0])[0], (a or [0, 0])[1] + (b or [0, 0])[1]))
    if sums:
        say("    - 要保持两台合计的吞吐，就在 TARGET 管理页把各分区上限调到两边之和（%s）" % "，".join(sums))
        if s_used and t_avail:
            say("      这样大约还要 SOURCE 现在的已用内存（约 %.1f GB，含 SOURCE 系统与程序本身，实际会少一些）；TARGET 现在可用 %.1f GB：%s" % (
                gb(s_used), gb(t_avail), "够" if s_used <= t_avail else "不够（差约 %.1f GB），只能调到一部分，或先加内存" % gb(s_used - t_avail)))
    if per_worker:
        say("    - 粗略估计：每个 Worker 约 %.1f GB（TARGET 已用内存 ÷ 峰值合计 %d，含程序与系统本身；只是估计）" % (gb(per_worker), t_peak))
    est = plan.get("downtime_est")
    est_text = ("约 %d 分钟" % max(1, (int(est) + 59) // 60)) if est else "几分钟"
    say("停机：")
    say("  TARGET 会重启一次（停止 → 装入合并后的分配表 → 启动并逐个核对端口 → 启动生成服务）：")
    say("    TARGET 上 %d 个账户停机%s（按上次启动耗时 / 账户数估算）" % (n_t, est_text))
    say("  SOURCE 上 %d 个账户从 SOURCE 停止到 TARGET 生成服务启动期间不可用（另加传输约 %d 秒）" % (
        n_s, max(1, int(plan.get("transfer_bytes", 0) / (5 * 1048576.0)) + 5)))
    say("  合并后 SOURCE 保持停止，对外服务只剩 TARGET：调用 SOURCE 的客户端/反向代理要改到 TARGET")
    if plan.get("t_apikey_sha") or src.get("apikey_sha"):
        say("  TARGET 的 API Key 与 SOURCE 的%s（只比较摘要）" % ("相同" if plan.get("t_apikey_sha") == src.get("apikey_sha") else "不同"))
    say("  SOURCE 本机的运行数据不迁移：请求记录/用量统计（runtime/requests.db）、SOURCE 生成的媒体链接（MEDIA_BASE_URL）在 SOURCE 停止后失效")
    say("  合并期间不要在两边添加、登录、删除账户，不要改 IP 池设置")
    if plan.get("s_state") != "RUNNING":
        say("  SOURCE 生成服务现在是 %s（rollback 时恢复为这个状态）" % plan.get("s_state"))
    if plan.get("t_state") != "RUNNING":
        say("  TARGET 生成服务现在是 %s：合并后保持 %s（不会自动启动）" % (plan.get("t_state"), plan.get("t_state")))


def cmd_msaveplan():
    plan = mplan()
    save_json(os.path.join(STATE_ROOT, "plan.last.json"), {
        "created": plan.get("created"), "target": plan.get("target"), "s_range": plan.get("s_range"),
        "t_range": plan.get("t_range"), "union": plan.get("union"),
        "s_count": (plan.get("counts") or {}).get("s_dirs"), "t_count": (plan.get("counts") or {}).get("t_dirs")}, indent=1)


def cmd_mplancmp():
    """apply 重新检查后：端口段与 TARGET 必须与上次 plan 相同。"""
    last = load_json(os.path.join(STATE_ROOT, "plan.last.json"), None) or {}
    plan = mplan()
    differ = [k for k in ("target", "s_range", "t_range") if last.get(k) != plan.get(k)]
    if differ:
        die("与上次 plan 相比 %s 不同（上次 %s，现在 %s），请重新运行 plan 确认" % (
            ",".join(differ), "；".join("%s=%s" % (k, last.get(k)) for k in differ), "；".join("%s=%s" % (k, plan.get(k)) for k in differ)))
    for key, label in (("s_count", "SOURCE"), ("t_count", "TARGET")):
        now = (plan.get("counts") or {}).get("s_dirs" if key == "s_count" else "t_dirs")
        if last.get(key) is not None and now != last.get(key):
            warn("%s 账户目录数与上次 plan 不同（%s → %s），按现在的为准" % (label, last.get(key), now))


def cmd_mfield(key):
    value = mplan()
    for part in key.split("."):
        value = (value or {}).get(part, "") if isinstance(value, dict) else ""
    if isinstance(value, list) and value and isinstance(value[0], dict):
        value = len(value)
    print(field_text(value))


# ---------------------------------------------------------------- 出口测试（账户自己的代理）

def normalize_proxy_url(proxy):
    text = (proxy or "").strip()
    if "://" in text:
        return text
    parts = text.split(":")
    if len(parts) == 4 and not text.startswith("["):
        return "http://%s:%s@%s:%s" % (parts[2], parts[3], parts[0], parts[1])
    return "http://" + text


def cmd_mownproxyconf(index):
    samples = mplan().get("own_samples") or []
    k = int(index) - 1
    if not (0 <= k < len(samples)):
        die("没有第 %s 个抽样" % index)
    want = samples[k]["hash"]
    payload = api_ok("GET", "/api/accounts", timeout=180, what="读取账户")
    for item in (payload or {}).get("accounts") or []:
        proxy = (item.get("proxy") or "").strip()
        if proxy and sha16(proxy) == want:
            escaped = normalize_proxy_url(proxy).replace("\\", "\\\\").replace('"', '\\"')
            sys.stdout.write('proxy = "%s"\n' % escaped)
            return
    die("SOURCE 上找不到抽样的账户代理")


def cmd_mownipcmp(src_path, tgt_path, out_path):
    samples = mplan().get("own_samples") or []
    src, tgt = parse_ip_results(src_path), parse_ip_results(tgt_path)
    allow = os.environ.get("ALLOW_OWN_PROXY_FAIL") == "1"
    ok = True
    rows = []
    say("  %-40s %-22s %-22s %s" % ("账户自己的代理", "从 SOURCE 测到", "从 TARGET 测到", "结论"))
    for index, sample in enumerate(samples, 1):
        a, b = src.get(index, {}), tgt.get(index, {})
        ip_a = a.get("ip", "") if a.get("rc") == "0" and a.get("codes") == "200" and IP_RE.match(a.get("ip", "")) else ""
        ip_b = b.get("ip", "") if b.get("rc") == "0" and b.get("codes") == "200" and IP_RE.match(b.get("ip", "")) else ""
        show_a = ip_a or "失败(rc=%s http=%s)" % (a.get("rc", "-"), a.get("codes", "-"))
        show_b = ip_b or "失败(rc=%s http=%s)" % (b.get("rc", "-"), b.get("codes", "-"))
        label = "#%d（%d 个账户，例如 %s）" % (index, sample["n"], sample["example"])
        if not ip_a:
            verdict = "SOURCE 上也不通（这个代理已经坏了），只提示"
            level = "warn"
        elif not ip_b:
            verdict = "TARGET 走不通这个代理（代理商白名单/防火墙？）"
            level = "bad"
        elif ip_a != ip_b:
            verdict = "IP 不同！"
            level = "bad"
        else:
            verdict = "相同"
            level = "ok"
        if level == "bad":
            if allow:
                verdict += "（按 ALLOW_OWN_PROXY_FAIL=1 继续：这些账户迁过去后可能连不上，但 IP 不会变）"
            else:
                ok = False
        rows.append({"index": index, "hash": sample["hash"], "level": level})
        say("  %-40s %-22s %-22s %s" % (label, show_a, show_b, verdict))
        if level == "warn":
            warn("账户自己的代理 %s 从 SOURCE 也测不通：合并不影响它，但这些账户本来就连不上" % label)
    save_json(out_path, rows)
    if not ok:
        refuse("有账户自己的代理在 SOURCE 能用、从 TARGET 不通或出口 IP 不同；先让代理商放行 TARGET 的公网 IP。"
               "接受这些账户迁过去后连不上（IP 不会变）可加 ALLOW_OWN_PROXY_FAIL=1")
    sys.exit(0 if ok else 4)


# ---------------------------------------------------------------- apply：SOURCE 停止前后

def cmd_msnapacc(out_path, wait):
    """停止 SOURCE 之前：等新账户登录/导入结束（fixed.reserved=0），存下脱敏的账户列表与时间。"""
    deadline = time.time() + int(wait)
    last = None
    while True:
        status = api_ok("GET", "/api/status", what="读取状态")
        fx = (status.get("proxy_pool") or {}).get("fixed") or {}
        reserved = int(fx.get("reserved") or 0)
        if not reserved:
            break
        if reserved != last:
            warn("SOURCE 有 %d 个新账户正在登录/导入，等它们完成" % reserved)
            last = reserved
        if time.time() > deadline:
            die("等了 %s 秒 SOURCE 仍有 %d 个新账户正在登录/导入；等它们完成后再运行 apply（还没有停止 SOURCE）" % (wait, reserved))
        time.sleep(3)
    stamp = time.time()
    pp = status.get("proxy_pool") or {}
    accounts = sanitize_accounts(api_ok("GET", "/api/accounts", timeout=180, what="读取账户"), endpoint_host(pp.get("endpoint")))
    save_json(out_path, {"sanitized": True, "accounts": accounts, "snapshot_time": stamp, "state": status.get("state"),
                         "range": [pp.get("port_start"), pp.get("port_end")]})
    info("SOURCE 停止前的账户记录：%d 个账户（%s）" % (len(accounts), out_path))


def cmd_mstamp(in_path, out_path, stamp):
    data = load_json(in_path) or {}
    data["snapshot_time"] = float(stamp)
    save_json(out_path, data)


def cmd_mreserved(status_path):
    status = load_json(status_path, {}) or {}
    print(int((((status.get("proxy_pool") or {}).get("fixed")) or {}).get("reserved") or 0))


def cmd_mlocate(auth_states):
    """SOURCE 停止后：每个账户目录一行（moved-dirs.tsv：id、根目录；moved.tsv：id、端口、kind）。"""
    roots = src_roots(auth_states)
    pre = load_json(rpath("s-accounts.pre.json"), None)
    if pre:
        accounts, stamp = pre.get("accounts") or [], pre.get("snapshot_time")
    else:
        accounts, stamp = (load_json(rpath("src.json")) or {}).get("accounts") or [], None
    fixed = load_json(rpath("snap/source-fixed.json"), None)
    if not fixed or fixed.get("version") != 1:
        die("SOURCE 固定分配表的快照读不出来或版本不对")
    entries = fixed.get("accounts") or {}
    rows, problems = account_dirs(roots)
    if problems:
        die("；".join(problems))
    loaded = {a["id"]: a for a in accounts}
    dir_ids = set(r[0] for r in rows)
    missing = sorted(i for i in loaded if i not in dir_ids)
    if missing:
        die("SOURCE 号池里有 %d 个账户在账户目录里找不到目录（例如 %s）" % (len(missing), head_list(missing, 3)))
    out, mismatch, noentry = [], [], []
    for account_id, root in sorted(rows):
        account = loaded.get(account_id)
        if account is None:
            kind = "unloaded"
        elif account["own"]:
            kind = "own"
        else:
            kind = "pooled"
        port = int_or((entries.get(account_id) or {}).get("port"))
        if kind == "pooled":
            if not port:
                noentry.append(account_id)
            elif port != account["port"]:
                mismatch.append("%s(%s→%s)" % (account_id, account["port"], port))
        out.append((account_id, port, kind, root))
    if noentry:
        die("SOURCE 固定分配表里没有账户 %s 的端口（共 %d 个）" % (head_list(noentry, 3), len(noentry)))
    if mismatch:
        saved = parse_time(fixed.get("saved_at"))
        if stamp is None or (saved is not None and saved >= stamp):
            warn("SOURCE 停止前后 %d 个账户的端口记录不同，按停止后的分配表为准（停止前刚被自动换过 IP）：%s" % (len(mismatch), head_list(mismatch, 10)))
        else:
            die("SOURCE 停止前后 %d 个账户的端口记录不一致且分配表没有写完（被强制结束？）：%s。运行 rollback 让 SOURCE 重新运行，稍后再试" % (
                len(mismatch), head_list(mismatch, 10)))
    write_tsv(rpath("moved-dirs.tsv"), [(r[0], r[3]) for r in out])
    write_tsv(rpath("moved.tsv"), [(r[0], r[1], r[2]) for r in out])
    kinds = collections.Counter(r[2] for r in out)
    info("合并名单：%d 个账户目录（走 IP 池 %d、自己的代理 %d、没有载入 %d）" % (len(out), kinds["pooled"], kinds["own"], kinds["unloaded"]))


def cmd_mcollide(tprobe_path):
    tprobe = load_json(tprobe_path, {}) or {}
    ids = set(read_ids(rpath("moved-dirs.tsv")))
    both = sorted(ids & set(tprobe.get("accounts") or []))
    if both:
        print("[FAIL] TARGET 上出现了与 SOURCE 同名的账户目录（%d 个，例如 %s）：同一个账户不能同时在两台服务器；"
              "先在 TARGET 上把它们移出账户目录（确认是哪一份有效），再运行 apply 继续" % (len(both), head_list(both)), file=sys.stderr)
        sys.exit(1)
    if (tprobe.get("kv") or {}).get("CLUSTER") == "1":
        print("[FAIL] TARGET 出现了集群状态（CLUSTER_MODE 或 runtime/cluster）", file=sys.stderr)
        sys.exit(1)


def account_proxy(directory):
    """账户目录里 account.json 的 proxy（账户自己设的代理；没有或读不出时为空）。只在内存里用。"""
    try:
        with open(os.path.join(directory, "account.json"), "rb") as handle:
            return (json.loads(handle.read().decode("utf-8")).get("proxy") or "").strip()
    except (OSError, ValueError, AttributeError):
        return ""


def file_sha(path):
    try:
        with open(path, "rb") as handle:
            return hashlib.sha256(handle.read()).hexdigest()[:16]
    except FileNotFoundError:
        return "absent"
    except OSError:
        return "unreadable"


def fixed_ports_sig(table):
    """固定分配表里决定出口 IP 的部分：端口段、每个账户的端口、停用端口。"""
    return sha16(json.dumps({"range": [table.get("port_start"), table.get("port_end")],
                             "ports": {k: int_or((v or {}).get("port")) for k, v in (table.get("accounts") or {}).items()},
                             "excluded": sorted(str(k) for k in (table.get("excluded") or {}))}, sort_keys=True))


FP_LABELS = collections.OrderedDict([
    ("fixed", "固定分配表的端口/停用端口"), ("fixedx", "固定分配表的其他内容"), ("pool", "proxy-pool.json"),
    ("catalog", "模型目录缓存索引"), ("dirs", "账户目录"), ("log", "日志有新内容（程序运行过）"),
    ("mark", "人为停止标记被改写（有人执行过 start/stop）")])
# 各阶段里“快照不能再用”的变化：any = 还没有移动账户目录（任何变化都重新快照）；partial = 移走了一部分；stashed = 全部移走
FP_CRITICAL = {"partial": ("fixed", "fixedx", "dirs", "reg"), "stashed": ("fixed",)}


def src_fingerprint():
    """SOURCE 停止后、快照依赖的内容的指纹（只有摘要、文件大小）。"""
    src = load_json(rpath("src.json"), {}) or {}
    roots = src_roots(src.get("auth_states"))
    fp = collections.OrderedDict()
    try:
        fixed = load_json(os.path.join(APP, "runtime", "proxy-pool-fixed.json"), None)
    except ValueError:
        fixed = "unreadable"
    if fixed is None or fixed == "unreadable":
        fp["fixed"] = fp["fixedx"] = fixed or "absent"
    else:
        fp["fixed"] = fixed_ports_sig(fixed)
        rest = dict(fixed)
        rest.pop("saved_at", None)
        fp["fixedx"] = sha16(json.dumps(rest, sort_keys=True))
    fp["pool"] = file_sha(os.path.join(APP, "runtime", "proxy-pool.json"))
    fp["catalog"] = file_sha(os.path.join(APP, "runtime", "model-catalogs", "index.json"))
    primary = roots[0] if roots else ""
    for name in REGISTRIES:
        fp["reg" + name] = file_sha(os.path.join(primary, name))
    ids = set(r[0] for r in account_dirs(roots)[0])
    ts = ""
    if os.path.exists(rpath("ts")):
        with open(rpath("ts")) as handle:
            ts = handle.read().strip()
    if ts:
        for root in roots:
            stash = os.path.join(root, ".merge-migrate-" + ts)
            try:
                ids |= set(n for n in os.listdir(stash) if os.path.isdir(os.path.join(stash, n)))
            except OSError:
                pass
    fp["dirs"] = sha16("\n".join(sorted(ids)))
    try:
        fp["log"] = str(os.path.getsize(os.path.join(APP, "logs", "aistudio2api.log")))
    except OSError:
        fp["log"] = "absent"
    fp["mark"] = file_sha(os.path.join(APP, "run", "stopped"))
    return fp


def cmd_msrcfp(action, mode="any"):
    """save：记下 SOURCE 的指纹（快照时）；check any|partial|stashed：与快照时比较，
    打印变化说明，退出码 0 = 没变、4 = 有变化但不影响这一阶段、5 = 快照不能再用。"""
    path = rpath("snap/fingerprint.json")
    current = src_fingerprint()
    if action == "save":
        save_json(path, current, indent=1)
        return
    saved = load_json(path, None)
    if saved is None:
        sys.exit(0)  # 没有记过指纹（快照之前）
    changed = [k for k in current if current.get(k) != saved.get(k)] + [k for k in saved if k not in current]
    if not changed:
        sys.exit(0)
    labels = []
    for key in changed:
        label = FP_LABELS.get(key) or ("登记表 " + key[3:] if key.startswith("reg") else key)
        if label not in labels:
            labels.append(label)
    print("、".join(labels))
    critical = FP_CRITICAL.get(mode)
    if critical is None:
        sys.exit(5)
    sys.exit(5 if any(k in critical or (k.startswith("reg") and "reg" in critical) for k in changed) else 4)


def cmd_msrcdirs():
    """SOURCE 账户目录里现在的账户目录（不含合并名单里的：那些由 gsrc 单独报告）。"""
    src = load_json(rpath("src.json"), {}) or {}
    moved = set(read_ids(rpath("moved-dirs.tsv"))) if os.path.exists(rpath("moved-dirs.tsv")) else set()
    for account_id, root in account_dirs(src_roots(src.get("auth_states")))[0]:
        if account_id not in moved:
            print(account_id)


def cmd_mtprobe(out_path, pool_endpoint):
    """tprobe 之外再记下每个自己设了代理的 TARGET 账户的代理摘要（own_hashes：账户 → sha16，不保存代理本身）。"""
    raw = sys.stdin.buffer.read()
    sys.stdin = io.TextIOWrapper(io.BytesIO(raw), encoding="utf-8")
    cmd_tprobe(out_path, pool_endpoint)
    data = load_json(out_path, {}) or {}
    own = {}
    for line in raw.decode("utf-8", "replace").splitlines():
        if not line.startswith("PROXYJSON\t"):
            continue
        parts = line.split("\t", 2)
        if len(parts) < 3:
            continue
        try:
            proxy = (json.loads(base64.b64decode(parts[2]).decode("utf-8")).get("proxy") or "").strip()
        except (ValueError, AttributeError):
            proxy = ""
        if proxy:
            own[parts[1]] = sha16(proxy)
    data["own_hashes"] = own
    save_json(out_path, data)


def cmd_mdirsame(a_path, b_path):
    a = sorted((load_json(a_path, {}) or {}).get("accounts") or [])
    b = sorted((load_json(b_path, {}) or {}).get("accounts") or [])
    sys.exit(0 if a == b else 1)


# ---------------------------------------------------------------- TARGET 文件生成

def cmd_mergefixed(src_path, tgt_path, out_path, dry=""):
    plan = mplan()
    s_range, t_range = plan.get("s_range"), plan.get("t_range")
    try:
        sfix = load_json(src_path, None)
        tfix = load_json(tgt_path, None) if tgt_path and tgt_path != "-" else None
    except ValueError:
        die("固定分配表读不出来")
    if dry == "--dry-run":
        src = load_json(rpath("src.json")) or {}
        taccounts = load_accounts(rpath("t-accounts.json"), "")
        s_pooled = [a["id"] for a in src.get("accounts") or [] if not a["own"]]
        t_pooled = [a["id"] for a in taccounts if not a["own"]]
        s_live = set(a["id"] for a in src.get("accounts") or []) | set(d["id"] for d in src.get("dirs") or [])
        t_live = set(a["id"] for a in taccounts) | set((load_json(rpath("tprobe.json"), {}) or {}).get("accounts") or [])
        record, problems = merge_fixed_core(sfix, tfix, s_range, t_range, s_pooled, t_pooled, (s_live, t_live))
        if problems:
            for problem in problems:
                refuse(problem)
            sys.exit(3)
        save_json(out_path, record, indent=2)
        return
    moved = read_tsv(rpath("moved.tsv"))
    s_pooled = [r[0] for r in moved if len(r) > 2 and r[2] == "pooled"]
    tpre = load_json(rpath("t-accounts.pre.json"), None) or {}
    taccounts = tpre.get("accounts") or []
    t_pooled = [a["id"] for a in taccounts if not a["own"]]
    # TARGET 停止前后的端口记录（规则与 SOURCE 的 mlocate 相同）
    if tfix and tfix.get("version") == 1:
        tentries = tfix.get("accounts") or {}
        mismatch = ["%s(%s→%s)" % (a["id"], a["port"], (tentries.get(a["id"]) or {}).get("port")) for a in taccounts
                    if not a["own"] and a["id"] in tentries and int_or(tentries[a["id"]].get("port")) != a["port"]]
        if mismatch:
            saved, stamp = parse_time(tfix.get("saved_at")), tpre.get("snapshot_time")
            if stamp is None or (saved is not None and saved >= stamp):
                warn("TARGET 停止前后 %d 个账户的端口记录不同，按停止后的分配表为准：%s" % (len(mismatch), head_list(mismatch, 10)))
            else:
                die("TARGET 停止前后 %d 个账户的端口记录不一致且分配表没有写完（被强制结束？）：%s。运行 apply 会重试；或运行 rollback" % (
                    len(mismatch), head_list(mismatch, 10)))
    # 两张表里都有的账户：按停止前的记录与停止后的账户目录判断账户在哪一边（SOURCE 的账户目录都在合并名单里）
    spre = load_json(rpath("s-accounts.pre.json"), None) or load_json(rpath("src.json"), {}) or {}
    tstop = load_json(rpath("tprobe.stop.json"), {}) or {}
    s_live = set(r[0] for r in moved) | set(a["id"] for a in spre.get("accounts") or [])
    t_live = set(a["id"] for a in taccounts) | set(tstop.get("accounts") or [])
    cls = classify_both(set(((sfix or {}).get("accounts") or {})) & set(((tfix or {}).get("accounts") or {})), s_live, t_live)
    record, problems = merge_fixed_core(sfix, tfix, s_range, t_range, s_pooled, t_pooled, (s_live, t_live))
    if problems:
        for problem in problems:
            print("[FAIL] " + problem, file=sys.stderr)
        die("合并固定分配表没有通过（两边都已停止；运行 rollback 恢复）")
    for line in both_class_notes(cls):
        info(line)
    save_json(out_path, record, indent=2)
    # expected.json：合并后每个账户应在的端口
    sby = {a["id"]: a for a in spre.get("accounts") or []}
    tby = {a["id"]: a for a in taccounts}
    entries = record["accounts"]
    expected = {}
    for row in moved:
        account_id, kind = row[0], row[2] if len(row) > 2 else "unloaded"
        a = sby.get(account_id) or {}
        expected[account_id] = {"side": "source", "port": int_or((entries.get(account_id) or {}).get("port")),
                                "own": bool(a.get("own")), "own_hash": a.get("own_hash") or "", "loaded": kind != "unloaded"}
    for account_id in sorted(set(tstop.get("accounts") or []) | set(tby)):
        if account_id in expected:
            die("账户 %s 同时在两边（合并名单与 TARGET）" % account_id)
        a = tby.get(account_id) or {}
        expected[account_id] = {"side": "target", "port": int_or((entries.get(account_id) or {}).get("port")),
                                "own": bool(a.get("own")), "own_hash": a.get("own_hash") or "", "loaded": account_id in tby}
    # fixed_dropped：两张表里都有、合并时去掉的那一边的记录（rollback 按 SOURCE 快照与 TARGET 备份原样放回）
    save_json(rpath("expected.json"), {
        "accounts": expected, "s_range": s_range, "t_range": t_range, "union": [record["port_start"], record["port_end"]],
        "s_count": len(moved), "t_count": len([1 for e in expected.values() if e["side"] == "target"]),
        "fixed_dropped": dropped_of(cls), "both_tables": collections.OrderedDict((k, len(v)) for k, v in cls.items())}, indent=1)
    info("合并后的固定分配表：%d 个账户（SOURCE %d、TARGET %d），端口段 %d-%d，停用端口 %d 个%s" % (
        len(entries), len([i for i in entries if i in expected and expected[i]["side"] == "source"]),
        len([i for i in entries if i not in expected or expected[i]["side"] == "target"]), record["port_start"], record["port_end"],
        len(record.get("excluded") or {}), "，自动换状态已合并" if record.get("auto") else ""))


def pool_ports_in(record, rng):
    return {k: v for k, v in ((record.get("static") or {}).get("ports") or {}).items() if str(k).isdigit() and in_range(k, rng)}


def cmd_mergepool(src_path, tgt_path, out_path):
    """proxy-pool.json：TARGET 的文件，加上 SOURCE 段端口的记录（冷却中的 IP 不会在 TARGET 上马上又被用到）与 SOURCE 账户的记录。"""
    plan = mplan()
    s_range, t_range = plan.get("s_range"), plan.get("t_range")
    try:
        src = load_json(src_path, None) if src_path != "-" else None
        tgt = load_json(tgt_path, None) if tgt_path and tgt_path != "-" else None
    except ValueError:
        src = tgt = None
        warn("proxy-pool.json 读不出来，按 TARGET 原样处理")
    if tgt is None:
        if os.path.exists(out_path):
            os.remove(out_path)
        info("TARGET 没有 proxy-pool.json，不生成（TARGET 启动后会自己建）")
        return
    if src is None or src.get("version") != 1 or tgt.get("version") != 1 or \
            (src.get("static") or {}).get("endpoint_key") != (tgt.get("static") or {}).get("endpoint_key"):
        if src is not None:
            warn("SOURCE 与 TARGET 的 proxy-pool.json 版本或代理账号摘要不同，只沿用 TARGET 的（SOURCE 段端口的冷却记录不带过去）")
        save_json(out_path, tgt, indent=2)
        return
    merged = json.loads(json.dumps(tgt))
    static = merged.setdefault("static", {})
    ports = pool_ports_in(tgt, t_range)
    ports.update(pool_ports_in(src, s_range))
    static["ports"] = collections.OrderedDict(sorted(ports.items(), key=lambda kv: int(kv[0])))
    # 两张分配表里都有、合并时去掉了某一边记录的账户：那一边的账户记录也不带过去（见 mergefixed 的 fixed_dropped）
    dropped = (load_json(rpath("expected.json"), {}) or {}).get("fixed_dropped") or {}
    s_drop, t_drop = set(dropped.get("source") or []), set(dropped.get("target") or [])

    def side_accounts(record, section, drop):
        return {k: v for k, v in ((record.get(section) or {}).get("accounts") or {}).items() if k not in drop}

    accounts = side_accounts(src, "static", s_drop)
    accounts.update(side_accounts(tgt, "static", t_drop))
    if accounts or (static.get("accounts") is not None):
        static["accounts"] = collections.OrderedDict(sorted(accounts.items()))
    dyn = side_accounts(src, "dynamic", s_drop)
    dyn.update(side_accounts(tgt, "dynamic", t_drop))
    if dyn:
        merged.setdefault("dynamic", {})["accounts"] = collections.OrderedDict(sorted(dyn.items()))
    merged["saved_at"] = now_rfc3339()
    save_json(out_path, merged, indent=2)
    info("proxy-pool.json 合并：端口记录 %d 条（其中 SOURCE 段 %d 条），账户记录 %d 条" % (
        len(ports), len(pool_ports_in(src, s_range)), len(accounts)))


def cmd_mbuildenv(tgt_env, out_start, out_final, u0, u1):
    """TARGET 自己的 .env，只把端口段改成合并后的；AUTO_START 保留 TARGET 原来的写法（启动用的版本临时为 false）。"""
    plan = mplan()
    lines = env_read_lines(tgt_env)
    if not lines:
        die("TARGET 的 .env 是空的或读不到")
    try:
        env_check_syntax(lines)
    except ValueError as error:
        die("TARGET 的 .env 有语法错误（%s），先修正" % error)
    values = env_values(lines)
    t_range = plan.get("t_range") or []
    rng = (int_or(values.get("PROXY_POOL_PORT_START")), int_or(values.get("PROXY_POOL_PORT_END")))
    if (values.get("PROXY_POOL_MODE") or "").strip().lower() != "static" or parse_bool(values.get("PROXY_POOL_FIXED")) is not True or \
            list(rng) != list(t_range):
        die("TARGET 的 .env 与 plan 时不同（需要 PROXY_POOL_MODE=static、PROXY_POOL_FIXED=true、端口段 %s）" % "-".join(str(x) for x in t_range))
    lines = env_set_line(lines, "PROXY_POOL_PORT_START", "PROXY_POOL_PORT_START=%d" % int(u0))
    lines = env_set_line(lines, "PROXY_POOL_PORT_END", "PROXY_POOL_PORT_END=%d" % int(u1))
    start_lines = env_set_line(list(lines), "AUTO_START", "AUTO_START=false")
    try:
        env_check_syntax(lines)
        env_check_syntax(start_lines)
    except ValueError as error:
        die("生成的 TARGET .env 有语法错误（%s）" % error)
    check = env_values(lines)
    if (int_or(check.get("PROXY_POOL_PORT_START")), int_or(check.get("PROXY_POOL_PORT_END"))) != (int(u0), int(u1)):
        die("生成的 TARGET .env 端口段读回来不对")
    env_write_lines(out_final, lines)
    env_write_lines(out_start, start_lines)
    info("TARGET .env 已生成：只把端口段 %d-%d 改为 %s-%s（启动用的版本 AUTO_START=false，核对通过后改回 TARGET 原来的写法：%s）" % (
        rng[0], rng[1], u0, u1, "有 AUTO_START 行" if env_last_line(env_read_lines(tgt_env), "AUTO_START") else "没有 AUTO_START 行"))


def cmd_menvrange(in_path, out_path, start, end):
    lines = env_read_lines(in_path)
    lines = env_set_line(lines, "PROXY_POOL_PORT_START", "PROXY_POOL_PORT_START=%d" % int(start))
    lines = env_set_line(lines, "PROXY_POOL_PORT_END", "PROXY_POOL_PORT_END=%d" % int(end))
    try:
        env_check_syntax(lines)
    except ValueError as error:
        die(".env 有语法错误（%s）" % error)
    env_write_lines(out_path, lines)


# ---------------------------------------------------------------- 校验 TARGET（合并后、回滚后）

def ports_tsv(path):
    expected = collections.OrderedDict()
    for row in read_tsv(path):
        expected[row[0]] = (int_or(row[1]), row[2] if len(row) > 2 else "pooled", row[3] if len(row) > 3 else "")
    return expected


def cmd_mverify(stage, status_path, accounts_path, ports_path=""):
    plan = mplan()
    src = load_json(rpath("src.json")) or {}
    tstatus = load_json(status_path, None) or {}
    pp = tstatus.get("proxy_pool") or {}
    fx = pp.get("fixed") or {}
    taccounts = load_accounts(accounts_path, endpoint_host(pp.get("endpoint")))
    by_id = {a["id"]: a for a in taccounts}
    problems, soft, warns = [], [], []
    if stage == "rbtarget":
        want = plan.get("t_range")
    else:
        want = (load_json(rpath("expected.json"), {}) or {}).get("union") or plan.get("union")
    want = [int(want[0]), int(want[1])]
    tcfg = None
    text = read_stdin_text() if stage in ("pre", "rbtarget") else ""
    if text.strip():
        try:
            tcfg = json.loads(text)
        except ValueError:
            problems.append("读不到 TARGET 的 /api/config")
    if stage == "pre" and tcfg is None and not problems:
        problems.append("读不到 TARGET 的 /api/config")
    if tcfg is not None:
        tpc = tcfg.get("proxy_pool") or {}
        if tpc.get("mode") != "static" or tcfg.get("proxy_pool_fixed") is not True:
            problems.append("TARGET 配置不是静态 IP 池 + 固定分配")
        if sha16(tpc.get("url") or "") != src.get("pool_url_sha"):
            problems.append("TARGET 的 PROXY_POOL_URL 与合并前不同（内容不显示）")
        if [int_or(tpc.get("port_start")), int_or(tpc.get("port_end"))] != want:
            problems.append("TARGET 配置的端口段是 %s-%s，应为 %d-%d" % (tpc.get("port_start"), tpc.get("port_end"), want[0], want[1]))
        if plan.get("t_auto") is not None and tcfg.get("proxy_pool_fixed_auto_replace") != plan.get("t_auto"):
            problems.append("TARGET 的自动换坏 IP 上限 %s 不是合并前的 %s" % (tcfg.get("proxy_pool_fixed_auto_replace"), plan.get("t_auto")))
    if pp.get("mode") == "static" and not fx:
        soft.append("TARGET 的固定分配状态还没出来")
    elif pp.get("mode") != "static" or fx.get("mode") != "static":
        problems.append("TARGET 运行中的 IP 池不是静态固定分配（mode=%s fixed=%s）" % (pp.get("mode"), fx.get("mode")))
    if [int_or(pp.get("port_start")), int_or(pp.get("port_end"))] != want:
        problems.append("TARGET 运行中的端口段是 %s-%s，应为 %d-%d" % (pp.get("port_start"), pp.get("port_end"), want[0], want[1]))
    if pp.get("endpoint") != src.get("endpoint"):
        problems.append("TARGET 的代理主机 %s 与合并前 %s 不同" % (pp.get("endpoint"), src.get("endpoint")))
    if fx.get("unassigned"):
        soft.append("TARGET 还有 %s 个账户没分到固定端口" % fx.get("unassigned"))
    # 合并后的核对：SOURCE 必须停着（TARGET 上运行的有 SOURCE 的账户）。回滚时核对 TARGET（rbtarget）不看 SOURCE：TARGET 上只有它原有的账户，
    # 合并过去的账户是否已全部移走由下面单独核对；回滚开始前已经要求 SOURCE 停止（见 cmd_rollback）
    if stage != "rbtarget" and src_pid():
        problems.append("SOURCE 上的程序在运行（同一账户不能在两台服务器同时运行）")
    moved_ids = set(read_ids(rpath("moved.tsv"))) if os.path.exists(rpath("moved.tsv")) else set()
    if stage == "rbtarget":
        expected = ports_tsv(ports_path)
        wrong, missing, notown = [], [], []
        for account_id, (port, kind, own_hash) in expected.items():
            a = by_id.get(account_id)
            if a is None:
                missing.append(account_id)
            elif kind == "own":
                if not a["own"]:
                    notown.append(account_id)
            elif a["own"] or a["port"] != port:
                wrong.append("%s(%s→%s)" % (account_id, port, "自己的代理" if a["own"] else (a["port"] or "无")))
        back = sorted(i for i in by_id if i in moved_ids)
        if back:
            problems.append("TARGET 上还有 %d 个合并过去的账户（例如 %s）" % (len(back), head_list(back)))
        if wrong:
            problems.append("TARGET 上 %d 个账户的端口与合并前不同：%s" % (len(wrong), head_list(wrong, 10)))
        if notown:
            problems.append("TARGET 上 %d 个账户原来是自己的代理，现在不是：%s" % (len(notown), head_list(notown)))
        if missing:
            soft.append("TARGET 还没有载入 %d 个原有账户（例如 %s）" % (len(missing), head_list(missing, 3)))
        say("TARGET：账户 %d 个，端口段 %s-%s，状态 %s" % (len(taccounts), pp.get("port_start"), pp.get("port_end"), tstatus.get("state")))
        return verify_exit(problems, soft, warns,
                           "TARGET 已恢复：端口段 %d-%d，%d 个原有账户的端口与合并前相同，合并过去的账户已全部移走" % (want[0], want[1], len(expected)))
    exp = (load_json(rpath("expected.json"), {}) or {}).get("accounts") or {}
    wrong, missing, own_bad, strangers, newport = [], [], [], [], []
    counts = collections.Counter()
    for account_id, e in exp.items():
        a = by_id.get(account_id)
        if a is None:
            if e.get("loaded"):
                missing.append(account_id)
            continue
        counts[e["side"]] += 1
        if e.get("loaded") and e.get("own"):
            if not a["own"] or a.get("own_hash") != e.get("own_hash"):
                own_bad.append(account_id)
        elif a["own"]:
            if e.get("loaded"):
                own_bad.append(account_id)
        elif e.get("port"):
            if a["port"] != e["port"]:
                wrong.append("%s(%s→%s)" % (account_id, e["port"], a["port"] or "无"))
        elif e.get("loaded"):
            wrong.append("%s(没有端口记录)" % account_id)
        else:
            newport.append("%s→%s" % (account_id, a["port"] or "无"))
    for account_id in by_id:
        if account_id not in exp:
            strangers.append(account_id)
    if strangers:
        problems.append("TARGET 上出现了合并名单以外的账户：%s" % head_list(strangers))
    if wrong:
        problems.append("TARGET 上 %d 个账户的端口与合并前不同：%s" % (len(wrong), head_list(wrong, 10)))
    if own_bad:
        problems.append("TARGET 上 %d 个账户自己的代理与合并前不同：%s" % (len(own_bad), head_list(own_bad)))
    if missing:
        soft.append("TARGET 还没有载入 %d 个合并前在运行的账户（例如 %s）" % (len(missing), head_list(missing, 3)))
    if newport:
        warns.append("%d 个合并前没有载入的账户现在载入了，分到了新端口（新分配）：%s" % (len(newport), head_list(newport, 10)))
    # 只数合并前载入的账户：合并前就没有载入的账户目录（程序跳过的）合并后同样不载入，另外说明，免得看起来少了账户
    loaded = collections.Counter(e["side"] for e in exp.values() if e.get("loaded"))
    unl = collections.Counter(e["side"] for e in exp.values() if not e.get("loaded"))
    say("TARGET：账户 %d 个（来自 SOURCE %d 个、TARGET 原有 %d 个；没载入 %d 个），端口段 %s-%s，状态 %s" % (
        len(taccounts), counts["source"], counts["target"], len(exp) - counts["source"] - counts["target"],
        pp.get("port_start"), pp.get("port_end"), tstatus.get("state")))
    return verify_exit(problems, soft, warns, "校验通过：%d 个合并过来的账户与 %d 个 TARGET 原有账户的端口与合并前完全相同%s；SOURCE 已停止、账户目录已移走" % (
        loaded["source"], loaded["target"],
        "（另有合并前就没有载入的账户目录 %d 个，不算在内：SOURCE %d 个、TARGET %d 个）" % (unl["source"] + unl["target"], unl["source"], unl["target"])
        if unl else ""))


def verify_exit(problems, soft, warns, success):
    for w in warns:
        warn(w)
    if problems or soft:
        final = os.environ.get("SM_FINAL") == "1"
        for problem in problems + (soft if (final or problems) else []):
            print("[不通过] " + problem, file=sys.stderr)
        if not problems and not final:
            say("  还在载入：" + "；".join(soft))
        sys.exit(5 if problems else 6)
    info(success)


def cmd_mverifysrc(ports_path, s0, s1, wait):
    """回滚后核对 SOURCE（本机管理接口）：端口段、每个账户回到原来的端口，自己代理的账户还是自己的代理。"""
    expected = ports_tsv(ports_path)
    want = (int(s0), int(s1))
    deadline = time.time() + int(wait)
    last = None
    while True:
        problems = []
        code, status = api("GET", "/api/status")
        if code != 200:
            problems.append("SOURCE 管理接口还没就绪")
        else:
            pp = status.get("proxy_pool") or {}
            if (pp.get("port_start"), pp.get("port_end")) != want:
                problems.append("SOURCE 端口段 %s-%s（应为 %d-%d）" % (pp.get("port_start"), pp.get("port_end"), want[0], want[1]))
            if pp.get("mode") != "static" or (pp.get("fixed") or {}).get("mode") != "static":
                problems.append("SOURCE 不是静态固定分配")
            code, payload = api("GET", "/api/accounts", timeout=180)
            accounts = {a["id"]: a for a in sanitize_accounts(payload, endpoint_host(pp.get("endpoint")))} if code == 200 else {}
            missing = [i for i in expected if i not in accounts]
            wrong = []
            for account_id, (port, kind, _) in expected.items():
                a = accounts.get(account_id)
                if a is None:
                    continue
                if kind == "own":
                    if not a["own"]:
                        wrong.append("%s(应为自己的代理)" % account_id)
                elif a["own"] or a["port"] != port:
                    wrong.append("%s(%s→%s)" % (account_id, port, a["port"] or "无"))
            if missing:
                problems.append("还有 %d 个账户没载入（例如 %s）" % (len(missing), head_list(missing, 3)))
            if wrong:
                problems.append("%d 个账户端口不对（%s）" % (len(wrong), head_list(wrong, 10)))
        if not problems:
            info("SOURCE 已恢复：端口段 %d-%d，%d 个账户回到合并前的端口" % (want[0], want[1], len(expected)))
            return
        text = "；".join(problems)
        if time.time() > deadline:
            die("SOURCE 恢复后的检查没通过：" + text)
        if text != last:
            say("  等待 SOURCE 载入：" + text)
            last = text
        time.sleep(5)


def cmd_msrcports(out_path):
    """M1-M3 回滚（以及 TARGET_GONE）：合并没有改动过 SOURCE 的文件，SOURCE 按它现在的文件启动，就按现在的文件核对：
    合并前载入过（合并名单里走 IP 池/自己的代理的，或停止前的账户记录）、现在在账户目录里的账户；
    端口按 SOURCE 现在的固定分配表（SOURCE 最后写下的），是不是自己的代理按 account.json。"""
    loaded = collections.OrderedDict()
    if os.path.exists(rpath("moved.tsv")):
        for row in read_tsv(rpath("moved.tsv")):
            if (row[2] if len(row) > 2 else "pooled") in ("pooled", "own"):
                loaded[row[0]] = int_or(row[1])
    pre = load_json(rpath("s-accounts.pre.json"), None) or load_json(rpath("src.json"), {}) or {}
    for a in pre.get("accounts") or []:
        loaded.setdefault(a["id"], 0 if a["own"] else a["port"])
    src = load_json(rpath("src.json"), {}) or {}
    try:
        table = load_json(os.path.join(APP, "runtime", "proxy-pool-fixed.json"), None) or {}
    except ValueError:
        die("SOURCE 的固定分配表 runtime/proxy-pool-fixed.json 读不出来")
    entries = table.get("accounts") or {}
    rows, changed = [], []
    for account_id, root in account_dirs(src_roots(src.get("auth_states")))[0]:
        if account_id not in loaded:
            continue
        proxy = account_proxy(os.path.join(root, account_id))
        if proxy:
            rows.append((account_id, 0, "own", sha16(proxy)))
            continue
        port = int_or((entries.get(account_id) or {}).get("port")) or loaded[account_id]
        if loaded[account_id] and port != loaded[account_id]:
            changed.append("%s(%d→%d)" % (account_id, loaded[account_id], port))
        rows.append((account_id, port, "pooled", ""))
    write_tsv(out_path, sorted(rows))
    info("SOURCE 核对名单：%d 个账户（端口按 SOURCE 现在的固定分配表）" % len(rows))
    if changed:
        warn("%d 个账户的端口与合并开始时记下的不同（SOURCE 在合并停止它之后又运行过？），按 SOURCE 现在的固定分配表核对：%s" % (
            len(changed), head_list(changed, 10)))


def cmd_mtgtports(table_path, out_path, probe_path=""):
    """M2/M3 回滚：TARGET 重新启动后核对的名单：合并前载入过（停止前的账户记录）、现在还有账户目录的 TARGET 原有账户；
    端口按 table_path（M2：TARGET 现在的分配表，合并没有改过它；M3：按备份恢复的分配表），是不是自己的代理按 TARGET 上的 account.json。"""
    pre = load_json(rpath("t-accounts.pre.json"), None) or load_json(rpath("t-accounts.json"), {}) or {}
    try:
        table = load_json(table_path, None) if table_path and table_path != "-" else None
    except ValueError:
        table = None
    entries = (table or {}).get("accounts") or {}
    probe = (load_json(probe_path, None) if probe_path else None) or load_json(rpath("tprobe.stop.json"), None) or \
        load_json(rpath("tprobe.json"), {}) or {}
    dirs = set(probe.get("accounts") or [])
    own = probe.get("own_hashes")
    moved = set(read_ids(rpath("moved.tsv"))) if os.path.exists(rpath("moved.tsv")) else set()
    rows, changed = [], []
    for a in pre.get("accounts") or []:
        if a["id"] in moved or ("accounts" in probe and a["id"] not in dirs):
            continue
        is_own = (a["id"] in own) if own is not None else a["own"]
        if is_own:
            rows.append((a["id"], 0, "own", (own or {}).get(a["id"]) or a.get("own_hash") or ""))
            continue
        port = int_or((entries.get(a["id"]) or {}).get("port")) or a["port"]
        if a["port"] and port != a["port"]:
            changed.append("%s(%d→%d)" % (a["id"], a["port"], port))
        rows.append((a["id"], port, "pooled", ""))
    write_tsv(out_path, sorted(rows))
    if changed:
        warn("%d 个 TARGET 账户的端口与合并停止 TARGET 前记下的不同（TARGET 之后又运行过？），按 TARGET 的分配表核对：%s" % (
            len(changed), head_list(changed, 10)))


# ---------------------------------------------------------------- 回滚：把 TARGET 最后的分配表拆回两边

def side_of_key(key, homes, s_range, t_range):
    """熔断键 p<端口> 按端口段，s<账户#会话> 按账户；认不出时返回 None（两边都给）。"""
    key = str(key or "")
    if key.startswith("p") and key[1:].isdigit():
        port = int(key[1:])
        return "source" if in_range(port, s_range) else ("target" if in_range(port, t_range) else None)
    if key.startswith("s") and len(key) > 1:
        account = key[1:]
        index = account.rfind("#")
        if index >= 0:
            account = account[:index]
        return homes.get(account, "target")
    return None


def cmd_mrbsplit(snap_fixed, tgt_backup_fixed, pulled_fixed, expected_path, s0, s1, t0, t1, outdir, check=""):
    s_range, t_range = (int(s0), int(s1)), (int(t0), int(t1))
    try:
        snap = load_json(snap_fixed, None) or {}
        tbak = load_json(tgt_backup_fixed, None) if tgt_backup_fixed and tgt_backup_fixed != "-" else None
        final = load_json(pulled_fixed, None)
    except ValueError:
        die("固定分配表读不出来")
    tbak = tbak or {}
    if not final or final.get("version") != 1:
        die("TARGET 最后的固定分配表读不出来或版本不对")
    expected_doc = load_json(expected_path, {}) or {}
    expected = expected_doc.get("accounts") or {}
    homes = {i: e["side"] for i, e in expected.items()}
    # 两张表里都有、合并时去掉了一边记录的账户：家在保留记录的那一边；去掉的那条记录回滚时原样放回（见下面）
    dropped = expected_doc.get("fixed_dropped") or {}
    s_drop, t_drop = list(dropped.get("source") or []), list(dropped.get("target") or [])
    for account_id in s_drop:
        homes.setdefault(account_id, "target")
    for account_id in t_drop:
        homes.setdefault(account_id, "source")
    # 合并前两张分配表里的记录（包括没有账户目录的记录，例如被挪出账户目录的账户）各回各的一边；只有两张表里都没有的才是合并期间新加入的
    for account_id in snap.get("accounts") or {}:
        homes.setdefault(account_id, "source")
    for account_id in tbak.get("accounts") or {}:
        homes.setdefault(account_id, "target")
    out = {"source": collections.OrderedDict(), "target": collections.OrderedDict()}
    crossed, newcomers = [], []
    for account_id, entry in sorted((final.get("accounts") or {}).items()):
        home = homes.get(account_id, "target")
        rng = s_range if home == "source" else t_range
        port = int_or(entry.get("port"))
        if in_range(port, rng):
            out[home][account_id] = entry
            if account_id not in homes:
                newcomers.append((account_id, port, "kept"))
            continue
        if account_id in homes:
            pre = (snap if home == "source" else tbak).get("accounts") or {}
            old = pre.get(account_id)
            if old:
                excl = (snap if home == "source" else tbak).get("excluded") or {}
                crossed.append((account_id, home, port, int_or(old.get("port")), "excluded" if str(old.get("port")) in excl else ""))
                out[home][account_id] = old
            else:
                crossed.append((account_id, home, port, 0, "noentry"))
        else:
            newcomers.append((account_id, port, "source-range" if in_range(port, s_range) else "other"))
    deleted = []
    for account_id, e in sorted(expected.items()):
        if e["side"] == "source" and account_id not in (final.get("accounts") or {}):
            old = (snap.get("accounts") or {}).get(account_id)
            if old:
                out["source"][account_id] = old
                deleted.append(account_id)
    # SOURCE 分配表里没有账户目录的记录在 TARGET 上不见了：按合并前放回 SOURCE（它们在合并期间不会运行）
    for account_id, old in sorted((snap.get("accounts") or {}).items()):
        if account_id not in expected and account_id not in (final.get("accounts") or {}) and account_id not in out["source"]:
            out["source"][account_id] = old
    # 合并时去掉的旧记录（两张表里都有的账户只保留了账户所在那一边的）：按 SOURCE 快照与 TARGET 备份原样放回
    restored = 0
    for side, ids, pre in (("source", s_drop, snap), ("target", t_drop, tbak)):
        for account_id in ids:
            old = (pre.get("accounts") or {}).get(account_id)
            if old:
                out[side][account_id] = old
                restored += 1
    if check == "--check":
        bad = [n for n in newcomers if n[2] == "source-range"]
        if bad and os.environ.get("ALLOW_NEWCOMER_REASSIGN") != "1":
            refuse("合并期间 TARGET 新加入了 %d 个账户并分在 SOURCE 段端口（%s，合并前两边的分配表里都没有它们）。回滚后它们会在 TARGET 段"
                   "重新分配端口（换 IP）；接受就加 ALLOW_NEWCOMER_REASSIGN=1 再运行 rollback" % (
                       len(bad), head_list(["%s→%d" % (n[0], n[1]) for n in bad])))
            sys.exit(3)
        if newcomers:
            info("合并期间 TARGET 新加入的账户：%d 个（%s）" % (len(newcomers), head_list(["%s→%d" % (n[0], n[1]) for n in newcomers])))
        return
    auto = final.get("auto") or {}
    for side, rng in (("source", s_range), ("target", t_range)):
        record = collections.OrderedDict()
        record["version"] = 1
        record["saved_at"] = now_rfc3339()
        if not zero_time(final.get("since")):
            record["since"] = final.get("since")
        record["port_start"], record["port_end"] = rng
        record["accounts"] = collections.OrderedDict(sorted(out[side].items()))
        excluded = collections.OrderedDict((k, v) for k, v in sorted((final.get("excluded") or {}).items())
                                           if str(k).isdigit() and in_range(k, rng))
        if excluded:
            record["excluded"] = excluded
        part = collections.OrderedDict()
        for field in ("ports", "replaced"):
            values = collections.OrderedDict((k, v) for k, v in sorted((auto.get(field) or {}).items()) if str(k).isdigit() and in_range(k, rng))
            if values:
                part[field] = values
        drop_ids, pre_auto = (set(s_drop), snap.get("auto") or {}) if side == "source" else (set(t_drop), tbak.get("auto") or {})
        for field in ("affected", "sessions"):
            values = dict((k, v) for k, v in (auto.get(field) or {}).items() if homes.get(auto_key_account(field, k), "target") == side)
            # 合并时没有带过去的那一边关于这些账户的自动换记录，按合并前原样放回
            values.update((k, v) for k, v in (pre_auto.get(field) or {}).items() if auto_key_account(field, k) in drop_ids)
            if values:
                part[field] = collections.OrderedDict(sorted(values.items()))
        if not zero_time(auto.get("halted_at")):
            owner = side_of_key(auto.get("halted_key"), homes, s_range, t_range)
            if owner is None or owner == side:
                for field in ("halted_at", "halted_count", "halted_reason", "halted_key"):
                    if auto.get(field):
                        part[field] = auto[field]
        after = [k for k in auto.get("after_halt") or [] if side_of_key(k, homes, s_range, t_range) in (None, side)]
        if after:
            part["after_halt"] = after
        if part:
            record["auto"] = part
        save_json(os.path.join(outdir, side + "-fixed.json"), record, indent=2)
    save_json(os.path.join(outdir, "homes.json"), homes)
    # 核对名单：SOURCE 按合并名单，TARGET 按取回时还有账户目录的原有账户
    pulled_accounts = os.path.join(outdir, "pulled", "accounts")
    src_rows = []
    for account_id, e in sorted(expected.items()):
        if e["side"] != "source":
            continue
        own, own_hash = e.get("own"), e.get("own_hash") or ""
        try:
            with open(os.path.join(pulled_accounts, account_id, "account.json"), "rb") as handle:
                proxy = (json.loads(handle.read().decode("utf-8")).get("proxy") or "").strip()
            own, own_hash = bool(proxy), (sha16(proxy) if proxy else "")
        except (OSError, ValueError, AttributeError):
            pass
        if not e.get("loaded"):
            continue
        if own:
            src_rows.append((account_id, 0, "own", own_hash))
        elif account_id in out["source"]:
            src_rows.append((account_id, int_or(out["source"][account_id].get("port")), "pooled", ""))
    write_tsv(os.path.join(outdir, "source-ports.tsv"), src_rows)
    dirs_file = os.path.join(outdir, "pulled", "dirs.txt")
    tdirs = set(read_ids(dirs_file)) if os.path.exists(dirs_file) else None
    tgt_rows = []
    for account_id, e in sorted(expected.items()):
        if e["side"] != "target" or not e.get("loaded") or (tdirs is not None and account_id not in tdirs):
            continue
        if e.get("own"):
            tgt_rows.append((account_id, 0, "own", e.get("own_hash") or ""))
        elif account_id in out["target"]:
            tgt_rows.append((account_id, int_or(out["target"][account_id].get("port")), "pooled", ""))
    for n in newcomers:
        if n[0] in out["target"] and (tdirs is None or n[0] in tdirs):
            tgt_rows.append((n[0], n[1], "pooled", ""))
    write_tsv(os.path.join(outdir, "target-ports.tsv"), tgt_rows)
    write_tsv(os.path.join(outdir, "crossed.tsv"), crossed)
    write_tsv(os.path.join(outdir, "newcomers.tsv"), newcomers)
    if crossed:
        warn("%d 个账户在合并期间被自动换到了另一边的端口段，回滚后改回合并前的端口：%s" % (
            len(crossed), head_list(["%s %d→%d%s" % (c[0], c[2], c[3], "（这个端口已停用！）" if c[4] == "excluded" else "") for c in crossed], 10)))
    if deleted:
        warn("%d 个合并过去的账户在 TARGET 上已经没有分配记录（被删除？），按合并前的端口放回 SOURCE：%s" % (len(deleted), head_list(deleted)))
    if [n for n in newcomers if n[2] == "source-range"]:
        warn("按 ALLOW_NEWCOMER_REASSIGN=1：%d 个合并期间新加入、分在 SOURCE 段端口的账户留在 TARGET，重启后重新分配端口（换 IP）：%s" % (
            len([n for n in newcomers if n[2] == "source-range"]), head_list([n[0] for n in newcomers if n[2] == "source-range"])))
    if restored:
        info("两张分配表里都有、合并时没有带过去的 %d 条旧记录，按合并前原样放回（SOURCE %d 条，TARGET %d 条）" % (
            restored, len([i for i in s_drop if i in (snap.get("accounts") or {})]), len([i for i in t_drop if i in (tbak.get("accounts") or {})])))
    info("拆回两边：SOURCE 分配表 %d 条（端口段 %d-%d），TARGET 分配表 %d 条（端口段 %d-%d）" % (
        len(out["source"]), s_range[0], s_range[1], len(out["target"]), t_range[0], t_range[1]))


def cmd_splitpool(pulled_path, side, base_path, out_path):
    """回滚：一边的 proxy-pool.json = 这一边合并前的文件，这一边端口段的端口记录与这一边账户的记录换成 TARGET 最后的。"""
    plan = mplan()
    rng = plan.get("s_range") if side == "source" else plan.get("t_range")
    expected = (load_json(rpath("expected.json"), {}) or {}).get("accounts") or {}
    try:
        pulled = load_json(pulled_path, None) if pulled_path != "-" else None
        base = load_json(base_path, None) if base_path and base_path != "-" else None
    except ValueError:
        pulled = base = None
    if base is None:
        if os.path.exists(out_path):
            os.remove(out_path)
        return
    if pulled is None or pulled.get("version") != 1 or base.get("version") != 1 or \
            (pulled.get("static") or {}).get("endpoint_key") != (base.get("static") or {}).get("endpoint_key"):
        save_json(out_path, base, indent=2)
        return

    homes = load_json(os.path.join(RUN, "rb", "homes.json"), None) or {}

    def home(account_id):
        if account_id in homes:
            return homes[account_id]
        return (expected.get(account_id) or {}).get("side", "target")

    result = json.loads(json.dumps(base))
    static = result.setdefault("static", {})
    ports = {k: v for k, v in ((base.get("static") or {}).get("ports") or {}).items() if not in_range(k, rng)}
    ports.update(pool_ports_in(pulled, rng))
    static["ports"] = collections.OrderedDict(sorted(ports.items(), key=lambda kv: int_or(kv[0])))
    for section in ("static", "dynamic"):
        accounts = {k: v for k, v in ((base.get(section) or {}).get("accounts") or {}).items() if home(k) != side}
        accounts.update({k: v for k, v in ((pulled.get(section) or {}).get("accounts") or {}).items() if home(k) == side})
        if accounts or (result.get(section) or {}).get("accounts"):
            result.setdefault(section, {})["accounts"] = collections.OrderedDict(sorted(accounts.items()))
    result["saved_at"] = now_rfc3339()
    save_json(out_path, result, indent=2)


def cmd_mregrestore(snap_dir, primary, out_dir, ids_path):
    """M1-M3 回滚：放回 SOURCE 的账户（合并期间一直在备份目录里，没有在任何服务器上运行）的登记按快照恢复。
    SOURCE 在部分账户目录移走之后被人启动过时，程序会把不在账户目录里的账户从登记表里去掉；没有差别时什么也不写。"""
    ids = set(read_ids(ids_path)) if os.path.exists(ids_path) else set()
    if os.path.isdir(out_dir):
        shutil.rmtree(out_dir)
    if not ids:
        return

    def view(directory, name):
        try:
            data = load_json(os.path.join(directory, name), None)
        except ValueError:
            return "unreadable"
        extra = {}
        if name == ".onboarding.json" and data:
            for field in ("explicit", "reauth"):
                extra[field] = {k: v for k, v in (data.get(field) or {}).items() if k in ids}
        return json.dumps([_registry_subset(name, data, ids) or {}, extra], sort_keys=True)

    differ = [name for name in REGISTRIES if view(snap_dir, name) != view(primary, name)]
    if not differ:
        return
    merge_registries(snap_dir, primary, out_dir, ids, skip_absent_onboarding=True)
    for name in REGISTRIES:
        if name not in differ and os.path.exists(os.path.join(out_dir, name)):
            os.remove(os.path.join(out_dir, name))
    warn("SOURCE 的登记表里放回账户的记录与快照不同（SOURCE 在部分账户目录移走之后被启动过？）：按快照恢复 %s" % "，".join(differ))


def cmd_mregdrop(regdir, out_dir):
    ids = set(read_ids(rpath("moved.tsv")))
    empty = os.path.join(RUN, "rb", "empty-reg")
    os.makedirs(empty, exist_ok=True)
    written = merge_registries(empty, regdir, out_dir, ids)
    info("TARGET 登记表去掉合并过去的账户：%s" % ("，".join(written) or "没有要改的"))


def cmd_mcatdrop(index_path, out_path):
    ids = set(read_ids(rpath("moved.tsv")))
    try:
        index = load_json(index_path, None)
    except ValueError:
        index = None
    if not index or index.get("version") != 1:
        if os.path.exists(out_path):
            os.remove(out_path)
        return
    accounts = {k: v for k, v in (index.get("accounts") or {}).items() if k not in ids}
    if len(accounts) == len(index.get("accounts") or {}):
        if os.path.exists(out_path):
            os.remove(out_path)
        return
    index["accounts"] = accounts
    save_json(out_path, index)


# ---------------------------------------------------------------- 状态

def count_dirs(roots):
    rows, _ = account_dirs(roots)
    return len(rows)


def unloaded_note(exp, ids, tby, rolling=False):
    """合并前就没有载入的账户目录（expected.json 里 loaded=False：程序跳过的目录）的说明；没有时为空。
    合并名单里的这些目录与别的账户一起搬到 TARGET，在 TARGET 上同样不载入，不算少了账户。"""
    unl = [i for i in ids if not exp[i].get("loaded")]
    if not unl:
        return ""
    if rolling:
        return "；另有 %d 个合并前就没有载入的账户目录（不在号池里，回滚时一起移回）" % len(unl)
    now = [i for i in unl if i in tby]
    moved = exp[unl[0]].get("side") == "source"
    return "；另有 %d 个合并前就没有载入的账户目录%s，同样没有载入 %d 个%s" % (
        len(unl), "（已一起搬到 TARGET）" if moved else "", len(unl) - len(now),
        "（正常）" if not now else "，现在载入了 %d 个（分到了新端口，例如 %s）" % (len(now), head_list(now, 3)))


def loaded_counts(exp, ids, tby, same, same_label):
    """status 的“在 TARGET N 个（端口…N 个）”：只数合并前载入的账户；合并前就没有载入的账户目录另外说明（unloaded_note）。"""
    loaded = [i for i in ids if exp[i].get("loaded")]
    return "%s在 TARGET %d 个（%s %d 个）%s" % (
        "合并前载入的 %d 个，" % len(loaded) if len(loaded) != len(ids) else "", sum(1 for i in loaded if i in tby), same_label,
        sum(1 for i in loaded if same(i)), unloaded_note(exp, ids, tby))


def cmd_mstatus(tstatus_path, taccounts_path):
    """stdin 为 SOURCE 现在的 crontab。"""
    cron = stdin_lines()
    plan = mplan() if RUN and os.path.exists(rpath("mplan.json")) else {}
    exp = (load_json(rpath("expected.json"), {}) or {}).get("accounts") or {} if RUN else {}
    phase = ""
    if RUN and os.path.exists(rpath("state")):
        with open(rpath("state")) as handle:
            phase = handle.read().strip()
    ts = ""
    if RUN and os.path.exists(rpath("ts")):
        with open(rpath("ts")) as handle:
            ts = handle.read().strip()
    src = load_json(rpath("src.json"), {}) or {} if RUN else {}
    auth_states = src.get("auth_states") or env_values(env_read_lines(os.path.join(APP, ".env"))).get("AISTUDIO_AUTH_STATES") or "auth"
    roots = src_roots(auth_states)
    saccounts = []
    pid = src_pid()
    if pid:
        code, status = api("GET", "/api/status")
        if code == 200:
            spp = status.get("proxy_pool") or {}
            code, payload = api("GET", "/api/accounts", timeout=180)
            saccounts = sanitize_accounts(payload, endpoint_host(spp.get("endpoint"))) if code == 200 else []
            run_text = "在运行（PID %d，生成服务 %s，账户 %d 个，端口段 %s-%s）" % (pid, status.get("state"), len(saccounts),
                                                                  spp.get("port_start"), spp.get("port_end"))
        else:
            run_text = "在运行（PID %d，管理接口无响应）" % pid
    else:
        run_text = "已停止"
    mine = [l for l in cron if cron_is_mine(l, APP)]
    saved = None
    if RUN and os.path.exists(rpath("backup/source/crontab.mine")):
        with open(rpath("backup/source/crontab.mine"), encoding="utf-8", errors="replace") as handle:
            saved = len([l for l in handle.read().split("\n") if l])
    stash = []
    if ts:
        for root in roots:
            path = os.path.join(root, ".merge-migrate-" + ts)
            if os.path.isdir(path):
                stash.append("%s（%d 个）" % (path, len([n for n in os.listdir(path) if os.path.isdir(os.path.join(path, n))])))
    rolling = bool(RUN) and os.path.exists(rpath("rb/started"))
    rb_marks = set()
    if rolling:
        rb_marks = set(n[5:] for n in os.listdir(rpath("rb")) if n.startswith("mark."))
    s_mark = os.path.exists(os.path.join(APP, "run", "stopped"))
    say("")
    say("SOURCE：程序%s；本目录的开机自启/守护 crontab 行：%d 行%s" % (
        run_text, len(mine), "（合并前 %d 行，rollback 时恢复）" % saved if saved is not None else ""))
    say("        人为停止标记：%s；说明文件：%s；账户目录里的账户：%d 个；备份目录：%s" % (
        ("有 ！（程序在运行，但守护不会在它崩溃后拉起：执行 ./start.sh start 即可去掉）" if pid else "有") if s_mark else "无",
        "有" if os.path.exists(os.path.join(APP, "MERGED-TO-NEW-SERVER.txt")) else "无",
        count_dirs(roots), "，".join(stash) or "无"))
    if pid and stash and phase != "rolled_back" and not (rolling and "source_restored" in rb_marks):
        # SOURCE 的账户目录在备份目录里，SOURCE 却在运行（空着启动、或被别的自启方式拉起）：rollback 会在改动之前拒绝
        say("        SOURCE 程序在运行 ！（合并后 SOURCE 应保持停止）。rollback 之前必须先停止它：cd %s && ./start.sh stop，然后再运行 rollback" % APP)
    tstatus = load_json(tstatus_path, None) if tstatus_path != "-" else None
    taccounts = []
    t_mark = os.environ.get("SM_T_MARK", "")
    t_staging = os.environ.get("SM_T_STAGING", "")
    if tstatus:
        tpp = tstatus.get("proxy_pool") or {}
        taccounts = load_accounts(taccounts_path, endpoint_host(tpp.get("endpoint")))
        summarize("TARGET", tstatus, taccounts)
        if t_mark == "1":
            say("        TARGET 人为停止标记：有 ！（TARGET 在运行，但守护不会在它崩溃后拉起：在 TARGET 上执行 cd %s && ./start.sh start 即可去掉）" % TGT_APP_NAME)
    else:
        say("TARGET：%s%s" % ("未运行或管理接口无响应" if tstatus_path == "-" else "读不到状态",
                             "（人为停止标记：%s）" % ("有" if t_mark == "1" else "无") if t_mark in ("0", "1") else ""))
    if t_staging:
        say("        TARGET 账户目录里的合并暂存目录：%s（程序不载入）" % t_staging)
    say("")
    say("检查：")
    both = sorted(set(a["id"] for a in saccounts) & set(a["id"] for a in taccounts))
    say("  同时在两边的账户：%d %s（SOURCE 按号池，TARGET 按号池）" % (len(both), "OK" if not both else "！（例如 %s）" % head_list(both, 3)))
    if exp and tstatus:
        tby = {a["id"]: a for a in taccounts}
        s_ids = [i for i, e in exp.items() if e["side"] == "source"]
        t_ids = [i for i, e in exp.items() if e["side"] == "target"]
        same = lambda i: i in tby and ((exp[i].get("own") and tby[i]["own"]) or (not tby[i]["own"] and tby[i]["port"] == exp[i].get("port")))
        if rolling:
            say("  合并名单 %d 个：还在 TARGET 上 %d 个（回滚会把它们全部移回 SOURCE）%s" % (
                len(s_ids), sum(1 for i in s_ids if i in tby), unloaded_note(exp, s_ids, tby, True)))
        else:
            say("  合并名单 %d 个：%s" % (len(s_ids), loaded_counts(exp, s_ids, tby, same, "端口与合并前相同")))
        say("  TARGET 原有账户 %d 个：%s" % (len(t_ids), loaded_counts(exp, t_ids, tby, same, "端口不变")))
    dropped = ((load_json(rpath("expected.json"), {}) or {}).get("fixed_dropped") or {}) if RUN else {}
    if dropped.get("source") or dropped.get("target"):
        say("  两边分配表里都有的账户：SOURCE 表里 %d 条、TARGET 表里 %d 条旧记录没有带到合并后的表（账户按它所在那一边的端口；rollback 时原样恢复）" % (
            len(dropped.get("source") or []), len(dropped.get("target") or [])))
    if tstatus and plan.get("union") and plan.get("t_range"):
        tpp = tstatus.get("proxy_pool") or {}
        early = ("", "new", "backed_up", "split_blocked", "source_stopped", "source_snapshotted", "source_stashed", "transferred",
                 "rolled_back")
        rng_now = [tpp.get("port_start"), tpp.get("port_end")]
        if rolling and not (rb_marks & {"target_files", "target_up"}):
            say("  TARGET 端口段 %s-%s（回滚进行中，TARGET 还没有恢复到 %d-%d）" % (rng_now[0], rng_now[1], plan["t_range"][0], plan["t_range"][1]))
        else:
            want = plan["t_range"] if (rolling or phase in early) else plan["union"]
            say("  TARGET 端口段 %s-%s（应为 %d-%d）%s" % (rng_now[0], rng_now[1], want[0], want[1], " OK" if rng_now == list(want) else " ！"))
    if SPLIT_ROOT:
        link = os.path.join(SPLIT_ROOT, "current")
        blocked = os.path.join(SPLIT_ROOT, "current.merged-" + ts) if ts else ""
        if blocked and os.path.lexists(blocked):
            say("  拆分迁移记录：已屏蔽（%s）" % blocked)
        elif os.path.lexists(link):
            say("  拆分迁移记录：正常（%s → %s）" % (link, os.readlink(link) if os.path.islink(link) else "?"))
        else:
            say("  拆分迁移记录：没有")


def cmd_msrccount(mode=""):
    """SOURCE 号池里的账户数；管理接口无响应时输出 ?。mode=split：输出“总数 其中在合并名单（moved-dirs.tsv）里的数”。"""
    code, payload = api("GET", "/api/accounts", timeout=60)
    if code != 200:
        print("?")
        return
    ids = [a.get("id") for a in (payload or {}).get("accounts") or []]
    if mode != "split":
        print(len(ids))
        return
    listed = set(r[0] for r in read_tsv(rpath("moved-dirs.tsv")) if r) if os.path.exists(rpath("moved-dirs.tsv")) else set()
    print("%d %d" % (len(ids), len([i for i in ids if i in listed])))


def cmd_mmovedcount():
    """合并名单（SOURCE 一边）里合并前载入的账户数与没有载入的账户目录数：“载入 没有载入”。"""
    exp = (load_json(rpath("expected.json"), {}) or {}).get("accounts") or {}
    src = [e for e in exp.values() if e.get("side") == "source"]
    print("%d %d" % (len([1 for e in src if e.get("loaded")]), len([1 for e in src if not e.get("loaded")])))


def cmd_mtimes():
    """apply 结束时：按 times 文件算实际停机时间。"""
    marks = {}
    with open(rpath("times"), encoding="utf-8") as handle:
        for line in handle:
            parts = line.split()
            if len(parts) == 2 and parts[1].isdigit():
                marks.setdefault(parts[0], int(parts[1]))
                if parts[0] == "done":
                    marks["done"] = int(parts[1])
    end = marks.get("done")
    if not end:
        return
    for key, label in (("target_stopping", "TARGET 停机"), ("source_stopping", "SOURCE 账户不可用")):
        if key in marks:
            seconds = end - marks[key]
            say("  %s：约 %d 分 %d 秒" % (label, seconds // 60, seconds % 60))


def merge_main():
    if len(sys.argv) < 2:
        die("缺少子命令")
    command, args = sys.argv[1], sys.argv[2:]
    handlers = {
        "msrcscan": lambda: cmd_msrcscan(args[0], args[1]),
        "mselect": lambda: cmd_mselect(args[0]),
        "mcapacity": lambda: cmd_mcapacity(),
        "msaveplan": lambda: cmd_msaveplan(),
        "mplancmp": lambda: cmd_mplancmp(),
        "mfield": lambda: cmd_mfield(args[0]),
        "mownproxyconf": lambda: cmd_mownproxyconf(args[0]),
        "mownipcmp": lambda: cmd_mownipcmp(args[0], args[1], args[2]),
        "msnapacc": lambda: cmd_msnapacc(args[0], args[1]),
        "mstamp": lambda: cmd_mstamp(args[0], args[1], args[2]),
        "mreserved": lambda: cmd_mreserved(args[0]),
        "mlocate": lambda: cmd_mlocate(args[0]),
        "mcollide": lambda: cmd_mcollide(args[0]),
        "mergefixed": lambda: cmd_mergefixed(args[0], args[1], args[2], args[3] if len(args) > 3 else ""),
        "mergepool": lambda: cmd_mergepool(args[0], args[1], args[2]),
        "mbuildenv": lambda: cmd_mbuildenv(args[0], args[1], args[2], args[3], args[4]),
        "menvrange": lambda: cmd_menvrange(args[0], args[1], args[2], args[3]),
        "mverify": lambda: cmd_mverify(args[0], args[1], args[2], args[3] if len(args) > 3 else ""),
        "mverifysrc": lambda: cmd_mverifysrc(args[0], args[1], args[2], args[3]),
        "msrcports": lambda: cmd_msrcports(args[0]),
        "mtgtports": lambda: cmd_mtgtports(args[0], args[1], args[2] if len(args) > 2 else ""),
        "msrcfp": lambda: cmd_msrcfp(args[0], args[1] if len(args) > 1 else "any"),
        "msrcdirs": lambda: cmd_msrcdirs(),
        "mtprobe": lambda: cmd_mtprobe(args[0], args[1]),
        "mdirsame": lambda: cmd_mdirsame(args[0], args[1]),
        "mrbsplit": lambda: cmd_mrbsplit(*args),
        "splitpool": lambda: cmd_splitpool(args[0], args[1], args[2], args[3]),
        "mregdrop": lambda: cmd_mregdrop(args[0], args[1]),
        "mregrestore": lambda: cmd_mregrestore(args[0], args[1], args[2], args[3]),
        "mcatdrop": lambda: cmd_mcatdrop(args[0], args[1]),
        "croncheck": lambda: cmd_croncheck(args[0], args[1]),
        "cronrestore": lambda: cmd_cronrestore(args[0], args[1], args[2] if len(args) > 2 else ""),
        "mstatus": lambda: cmd_mstatus(args[0], args[1]),
        "mtimes": lambda: cmd_mtimes(),
        "msrccount": lambda: cmd_msrccount(args[0] if args else ""),
        "mmovedcount": lambda: cmd_mmovedcount(),
        "sha16": lambda: print(sha16(args[0])),
    }
    if command in handlers:
        handlers[command]()
    else:
        main()


if __name__ == "__main__":
    merge_main()
