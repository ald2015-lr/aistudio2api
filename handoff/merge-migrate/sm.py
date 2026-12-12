# -*- coding: utf-8 -*-
# split-migrate 的 SOURCE 端辅助程序（只在 SOURCE 上运行，Python 3.6+，只用标准库）。
# 由 split-migrate.sh 写到 STATE_ROOT/lib/sm.py 后用 python3 -I 调用；不打印任何代理地址、账号密码、API Key 或管理令牌。
import base64
import collections
import datetime
import hashlib
import io
import json
import os
import re
import shutil
import sys
import time
import urllib.error
import urllib.request

sys.stdout = io.TextIOWrapper(sys.stdout.buffer, encoding="utf-8", errors="replace", line_buffering=True)
sys.stderr = io.TextIOWrapper(sys.stderr.buffer, encoding="utf-8", errors="replace", line_buffering=True)

APP = os.environ.get("SM_SRC_APP", "")
RUN = os.environ.get("SM_RUN", "")
STATE_ROOT = os.environ.get("SM_STATE_ROOT", "")

CONFIG_KEYS = (
    "AISTUDIO_AUTH_STATES LISTEN_ADDR PROXY_API_KEY PROXY PROXY_POOL_MODE PROXY_POOL_URL PROXY_POOL_PORT_START "
    "PROXY_POOL_PORT_END PROXY_POOL_FIXED PROXY_POOL_FIXED_AUTO_REPLACE INIT_TIMEOUT REQUEST_TIMEOUT FIRST_EVENT_TIMEOUT "
    "STREAM_DATA_HEARTBEAT WARM_WORKER_LIMIT MAX_ACTIVE_WORKERS ULTRA_EXCLUSIVE ULTRA_INCLUDE_PRO PRO_POOL ULTRA_ONLY_MODELS "
    "PAID_ONLY_MODELS ULTRA_WARM_WORKER_LIMIT ULTRA_MAX_ACTIVE_WORKERS PRO_WARM_WORKER_LIMIT PRO_MAX_ACTIVE_WORKERS EXTRA_POOL "
    "EXTRA_POOL_MODE EXTRA_POOL_DEFAULT_PAID EXTRA_POOL_INCLUDE_ULTRA EXTRA_WARM_WORKER_LIMIT EXTRA_MAX_ACTIVE_WORKERS "
    "WARM_STARTUP_CONCURRENCY PER_ACCOUNT_CONCURRENCY ACCOUNT_RPM_LIMIT STUDIO_KEY_DELAY ROUTING_STRATEGY UPSTREAM_CHANNELS "
    "STREAM_PLAYGROUND_MODELS PRIMARY_MODELS PRIMARY_QUEUE_WAIT ULTRA_PRIMARY_MODELS ULTRA_PRIMARY_QUEUE_WAIT OTHER_QUEUE_WAIT "
    "OVERLOAD_RETRY OVERLOAD_PAUSE MODEL_FALLBACKS MODEL_FALLBACK_SCOPE TEMPORARY_CHAT IGNORE_CLIENT_SEED REPEAT_PROMPT_NONCE "
    "ABNORMAL_FINISH_ERROR MIN_OUTPUT_TOKENS LONG_OUTPUT_ENABLED LONG_OUTPUT_MAX_TOKENS DOWNGRADE_GUARD DOWNGRADE_GUARD_MODELS "
    "DOWNGRADE_SPEED_THRESHOLD DOWNGRADE_MIN_TOKENS DOWNGRADE_MIN_WINDOW_MS DOWNGRADE_FUZZY_LOW DOWNGRADE_FUZZY_HIGH "
    "DOWNGRADE_COUNT_TIMEOUT_MS DOWNGRADE_FAST_MODE DOWNGRADE_MAX_HOLD_MS DOWNGRADE_MEMORY_MINUTES DOWNGRADE_REJECT_STATUS "
    "WAA_BACKEND MEDIA_OUTPUT MEDIA_BASE_URL MEDIA_RETENTION MEDIA_MAX_SIZE OMNI_IGNORE_SYSTEM_PROMPT OMNI_IMAGE_BINDING "
    "AUTO_START REQUEST_BODY_LOG ADMIN_PASSWORD"
).split()
POOL_KEYS = ["PROXY_POOL_MODE", "PROXY_POOL_URL", "PROXY_POOL_FIXED", "PROXY_POOL_FIXED_AUTO_REPLACE"]
RANGE_KEYS = ["PROXY_POOL_PORT_START", "PROXY_POOL_PORT_END"]
# TARGET 保留自己的值（本机相关）：监听地址、账户目录、媒体链接地址、管理密码、公开 API Key、默认代理
MACHINE_KEYS = ["LISTEN_ADDR", "AISTUDIO_AUTH_STATES", "MEDIA_BASE_URL", "ADMIN_PASSWORD", "PROXY_API_KEY", "PROXY"]
# TARGET 保留自己的值（与机器配置有关的容量）
SIZING_KEYS = ["WARM_WORKER_LIMIT", "MAX_ACTIVE_WORKERS", "ULTRA_WARM_WORKER_LIMIT", "ULTRA_MAX_ACTIVE_WORKERS",
               "PRO_WARM_WORKER_LIMIT", "PRO_MAX_ACTIVE_WORKERS", "EXTRA_WARM_WORKER_LIMIT", "EXTRA_MAX_ACTIVE_WORKERS",
               "WARM_STARTUP_CONCURRENCY", "MEDIA_RETENTION", "MEDIA_MAX_SIZE", "REQUEST_BODY_LOG"]
USABLE = {"ready", "busy", "cooldown", "proxy_paused"}
REGISTRIES = [".disable-reasons.json", ".auth-required.json", ".permission-denied.json", ".org-disabled.json", ".onboarding.json"]
WHITELIST = ["account.json", "storage-state.json", "camoufox-fingerprint.json", "runtime-state.json", "studio-key.json"]


def say(msg=""):
    print(msg)


def info(msg):
    print("[INFO] " + msg)


def warn(msg):
    print("[WARN] " + msg, file=sys.stderr)


def die(msg, code=1):
    print("[FAIL] " + msg, file=sys.stderr)
    sys.exit(code)


def now_rfc3339():
    return datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


TIME_RE = re.compile(r"^(\d{4})-(\d\d)-(\d\d)T(\d\d):(\d\d):(\d\d)(?:\.\d+)?(Z|[+-]\d\d:\d\d)$")


def parse_time(text):
    """RFC3339 → Unix 秒；解析不了时返回 None（Python 3.6 没有 fromisoformat）。"""
    match = TIME_RE.match((text or "").strip())
    if not match:
        return None
    year, month, day, hour, minute, second = (int(match.group(i)) for i in range(1, 7))
    seconds = (datetime.datetime(year, month, day, hour, minute, second) - datetime.datetime(1970, 1, 1)).total_seconds()
    zone = match.group(7)
    if zone != "Z":
        sign = 1 if zone[0] == "+" else -1
        seconds -= sign * (int(zone[1:3]) * 3600 + int(zone[4:6]) * 60)
    return seconds


def rpath(name):
    return os.path.join(RUN, name)


def load_json(path, default=None):
    try:
        with open(path, "rb") as handle:
            return json.loads(handle.read().decode("utf-8"))
    except FileNotFoundError:
        return default


def save_json(path, value, indent=None):
    directory = os.path.dirname(path) or "."
    os.makedirs(directory, exist_ok=True)
    temporary = path + ".tmp-%d" % os.getpid()
    data = json.dumps(value, ensure_ascii=False, indent=indent, sort_keys=False)
    fd = os.open(temporary, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "wb") as handle:
        handle.write(data.encode("utf-8"))
        if indent:
            handle.write(b"\n")
        handle.flush()
        os.fsync(handle.fileno())
    os.chmod(temporary, 0o600)
    os.rename(temporary, path)


def read_ids(path):
    with open(path, encoding="utf-8") as handle:
        return [line.rstrip("\n").split("\t")[0] for line in handle if line.strip()]


def read_stdin_text():
    return sys.stdin.buffer.read().decode("utf-8", errors="replace")


# ---------------------------------------------------------------- .env（与程序 config.readEnvFile 相同的解析）

def env_read_lines(path):
    if not os.path.exists(path):
        return []
    with open(path, "rb") as handle:
        text = handle.read().decode("utf-8", errors="surrogateescape")
    lines = text.splitlines()
    if lines and lines[0].startswith("\ufeff"):
        lines[0] = lines[0][1:]
    return lines


def env_write_lines(path, lines):
    text = "\n".join(lines) + "\n"
    directory = os.path.dirname(path) or "."
    temporary = os.path.join(directory, ".env-split-migrate-%d.tmp" % os.getpid())
    fd = os.open(temporary, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "wb") as handle:
        handle.write(text.encode("utf-8", errors="surrogateescape"))
        handle.flush()
        os.fsync(handle.fileno())
    os.chmod(temporary, 0o600)
    os.rename(temporary, path)


def env_line_key(line):
    """返回这一行定义的键；空行与注释为 None；没有等号的非注释行为 ''（程序启动会报错）。"""
    text = line.strip()
    if not text or text.startswith("#"):
        return None
    if text.startswith("export") and len(text) > 6 and text[6] in " \t":
        text = text[6:].strip()
    if "=" not in text:
        return ""
    return text.split("=", 1)[0].strip()


def env_parse_value(raw):
    value = raw.strip()
    if not value:
        return ""
    if value[0] == "'":
        closing = value.find("'", 1)
        if closing < 0:
            raise ValueError("单引号未闭合")
        return value[1:closing]
    if value[0] == '"':
        out = []
        index = 1
        while index < len(value):
            char = value[index]
            if char == "\\" and index + 1 < len(value) and value[index + 1] in '\\"':
                out.append(value[index + 1])
                index += 2
                continue
            if char == '"':
                return "".join(out)
            out.append(char)
            index += 1
        raise ValueError("双引号未闭合")
    cut = value.find(" #")
    if cut >= 0:
        value = value[:cut].strip()
    return value


def env_values(lines):
    values = {}
    for line in lines:
        key = env_line_key(line)
        if not key:
            continue
        text = line.strip()
        if text.startswith("export") and len(text) > 6 and text[6] in " \t":
            text = text[6:].strip()
        values[key] = env_parse_value(text.split("=", 1)[1])
    return values


def env_last_line(lines, key):
    found = None
    for line in lines:
        if env_line_key(line) == key:
            found = line
    return found


def env_set_line(lines, key, newline):
    """把 key 的定义换成 newline（第一处原地替换、其余删除，没有时追加）；newline 为 None 时删除全部定义。"""
    result, placed = [], False
    for line in lines:
        if env_line_key(line) == key:
            if newline is not None and not placed:
                result.append(newline)
                placed = True
            continue
        result.append(line)
    if newline is not None and not placed:
        result.append(newline)
    return result


def parse_bool(value):
    """与 Go strconv.ParseBool 相同：返回 True/False，认不出时返回 None。"""
    text = (value or "").strip()
    if text in ("1", "t", "T", "TRUE", "true", "True"):
        return True
    if text in ("0", "f", "F", "FALSE", "false", "False"):
        return False
    return None


def format_env_value(value):
    """与程序 config.formatEnvValue 相同的写法（含空白、#、引号、反斜杠时加双引号并转义）。"""
    value = (value or "").replace("\r", "").replace("\n", "")
    if not value:
        return ""
    if any(c in value for c in " \t#\"'\\"):
        return '"' + value.replace("\\", "\\\\").replace('"', '\\"') + '"'
    return value


def env_check_syntax(lines):
    bad = [index + 1 for index, line in enumerate(lines) if env_line_key(line) == ""]
    if bad:
        raise ValueError("第 %s 行不是 KEY=value（程序启动会报错）" % ",".join(str(b) for b in bad[:5]))
    for line in lines:
        key = env_line_key(line)
        if key in CONFIG_KEYS:
            text = line.strip()
            if text.startswith("export") and len(text) > 6 and text[6] in " \t":
                text = text[6:].strip()
            env_parse_value(text.split("=", 1)[1])


# ---------------------------------------------------------------- SOURCE 进程与管理接口

def proc_read(pid, name):
    with open("/proc/%d/%s" % (pid, name), "rb") as handle:
        return handle.read()


def src_pid():
    real = os.path.realpath(APP)
    candidates = []
    try:
        with open(os.path.join(APP, "run", "aistudio2api.pid")) as handle:
            text = re.sub(r"[^0-9]", "", handle.read())
            if text:
                candidates.append(int(text))
    except OSError:
        pass
    candidates += sorted(int(name) for name in os.listdir("/proc") if name.isdigit())
    for pid in candidates:
        try:
            if proc_read(pid, "comm").decode().strip() != "aistudio2api":
                continue
            if os.path.realpath("/proc/%d/cwd" % pid) != real:
                continue
            return pid
        except OSError:
            continue
    return None


def proc_env(pid):
    result = {}
    try:
        for item in proc_read(pid, "environ").split(b"\0"):
            if b"=" in item:
                key, value = item.split(b"=", 1)
                result[key.decode("utf-8", "replace")] = value.decode("utf-8", "replace")
    except OSError:
        pass
    return result


def proc_args(pid):
    try:
        return [part.decode("utf-8", "replace") for part in proc_read(pid, "cmdline").split(b"\0") if part][1:]
    except OSError:
        return []


def listen_base(addr):
    addr = (addr or "").strip() or "127.0.0.1:2048"
    host, _, port = addr.rpartition(":")
    host = host.strip("[]")
    if host in ("", "0.0.0.0", "::", "localhost") or host.startswith("127."):
        host = "127.0.0.1"
    elif host == "::1":
        host = "[::1]"
    elif ":" in host:
        host = "[%s]" % host
    return "http://%s:%s" % (host, port)


_BASE = None
OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def src_base():
    global _BASE
    if _BASE is None:
        pid = src_pid()
        envs = proc_env(pid) if pid else {}
        addr = envs.get("LISTEN_ADDR", "").strip() or env_values(env_read_lines(os.path.join(APP, ".env"))).get("LISTEN_ADDR", "")
        _BASE = listen_base(addr)
    return _BASE


def src_token():
    with open(os.path.join(APP, ".admin-token")) as handle:
        return re.sub(r"[^0-9a-fA-F]", "", handle.read())


def api(method, path, body=None, timeout=60):
    data = None if body is None else json.dumps(body).encode("utf-8")
    request = urllib.request.Request(src_base() + path, data=data, method=method,
                                     headers={"X-Admin-Token": src_token(), "Content-Type": "application/json"})
    try:
        response = OPENER.open(request, timeout=timeout)
        raw = response.read()
        return response.status, (json.loads(raw.decode("utf-8")) if raw.strip() else None)
    except urllib.error.HTTPError as error:
        raw = error.read()
        try:
            payload = json.loads(raw.decode("utf-8"))
        except ValueError:
            payload = {"error": {"code": "http_%d" % error.code, "message": raw[:200].decode("utf-8", "replace")}}
        return error.code, payload
    except (urllib.error.URLError, OSError) as error:
        return 0, {"error": {"code": "unreachable", "message": str(getattr(error, "reason", error))}}


def api_ok(method, path, body=None, timeout=60, what=""):
    code, payload = api(method, path, body, timeout)
    if code < 200 or code >= 300:
        err = (payload or {}).get("error") or {}
        die("SOURCE 管理接口 %s %s 失败：HTTP %s %s %s%s" % (method, path, code, err.get("code", ""), err.get("message", ""),
                                                        ("（" + what + "）") if what else ""))
    return payload


def err_text(payload):
    err = (payload or {}).get("error") or {}
    return "%s %s" % (err.get("code", ""), err.get("message", ""))


# ---------------------------------------------------------------- 代理地址（只在内存里处理，不打印）

def pool_parts(url):
    scheme, _, rest = url.partition("://")
    at = rest.rfind("@")
    userinfo = rest[:at] if at >= 0 else None
    hostport = rest[at + 1:] if at >= 0 else rest
    hostport = hostport.split("/", 1)[0]
    if hostport.startswith("["):
        host = hostport[1:hostport.find("]")]
    elif ":" in hostport:
        host = hostport.rsplit(":", 1)[0]
    else:
        host = hostport
    return scheme.lower(), userinfo, host


def pool_url_at(url, port):
    scheme, userinfo, host = pool_parts(url)
    hostpart = "[%s]" % host if ":" in host else host
    return "%s://%s%s:%d" % (scheme, (userinfo + "@") if userinfo is not None else "", hostpart, port)


def endpoint_of(url):
    scheme, _, host = pool_parts(url)
    return scheme + "://" + ("[%s]" % host if ":" in host else host)


def endpoint_key(url):
    scheme, userinfo, host = pool_parts(url)
    user = (userinfo or "").split(":", 1)[0]
    return hashlib.sha256((endpoint_of(url) + "\n" + user).encode("utf-8")).hexdigest()[:16]


SCHEME_RE = re.compile(r"^[A-Za-z][A-Za-z0-9+.\-]*$")


def proxy_hostport(value):
    """近似 config.NormalizeProxy：返回 (scheme, host 小写, port)；解析不了时返回 None。"""
    text = (value or "").strip()
    if not text:
        return None
    scheme, rest = "http", text
    index = text.find("://")
    if index >= 0 and SCHEME_RE.match(text[:index]):
        scheme, rest = text[:index].lower(), text[index + 3:]
    if "@" in rest:
        hostport = rest.rsplit("@", 1)[1]
    else:
        parts = rest.split(":")
        hostport = parts[0] + ":" + parts[1] if len(parts) >= 4 and not rest.startswith("[") else rest
    hostport = hostport.split("/", 1)[0].split("?", 1)[0]
    if hostport.startswith("["):
        end = hostport.find("]")
        host, port = hostport[1:end], hostport[end + 2:]
    elif hostport.count(":") == 1:
        host, port = hostport.split(":")
    else:
        host, port = hostport, ""
    if port.isdigit():
        number = int(port)
    else:
        number = {"http": 80, "https": 443}.get(scheme)
    return scheme, host.lower(), number


def endpoint_host(endpoint):
    rest = (endpoint or "").partition("://")[2]
    return rest.strip("[]").lower()


def own_pool_port(proxy, pool_host):
    parsed = proxy_hostport(proxy)
    if parsed and pool_host and parsed[1] == pool_host:
        return parsed[2] or -1
    return None


def load_accounts(path, pool_host):
    """读 sanitize 写出的账户文件（已去掉代理地址）；文件不存在时返回空列表。"""
    data = load_json(path, None)
    if not data:
        return []
    if data.get("sanitized"):
        return data.get("accounts") or []
    return sanitize_accounts(data, pool_host)


def cmd_sanitize(out_path, pool_endpoint):
    """stdin 为 /api/accounts 原始 JSON（含代理地址），只把脱敏后的字段写到 out_path。"""
    try:
        payload = json.loads(read_stdin_text())
    except ValueError:
        die("读不到账户列表 JSON")
    host = endpoint_host(pool_endpoint)
    save_json(out_path, {"sanitized": True, "accounts": sanitize_accounts(payload, host)})


def sanitize_accounts(payload, pool_host):
    result = []
    for item in (payload or {}).get("accounts") or []:
        proxy = (item.get("proxy") or "").strip()
        result.append({
            "id": item.get("id", ""), "pool": item.get("pool") or "normal", "state": item.get("state", ""),
            "enabled": bool(item.get("enabled")), "port": int(item.get("proxy_pool_fixed_port") or 0),
            "slot": item.get("proxy_pool_slot") or "", "pinned": bool(item.get("proxy_pool_pinned")),
            "own": bool(proxy), "own_hash": hashlib.sha256(proxy.encode("utf-8")).hexdigest()[:16] if proxy else "",
            "own_pool_port": own_pool_port(proxy, pool_host) if proxy else None,
        })
    return result


# ---------------------------------------------------------------- 采集 SOURCE

def collect_source():
    """返回 (info, problems)；problems 为拒绝 apply 的原因（中文）。不写文件。"""
    problems, notes = [], []
    pid = src_pid()
    if not pid:
        die("SOURCE 上没有找到运行中的 aistudio2api（目录 %s）。迁移需要 SOURCE 正在运行。" % APP)
    envs = proc_env(pid)
    overridden = sorted(key for key in CONFIG_KEYS if envs.get(key, "").strip())
    args = proc_args(pid)
    bad_args = [a for a in args if re.match(r"^--?(auth|listen|proxy)(=|$)", a)]
    if bad_args:
        problems.append("SOURCE 进程带了命令行参数 %s（覆盖 .env 的账户目录/监听/代理），本脚本不处理这种启动方式" %
                        " ".join(a.split("=")[0] for a in bad_args))
    hard = [k for k in overridden if k.startswith("PROXY_POOL_") or k in ("AISTUDIO_AUTH_STATES", "LISTEN_ADDR", "PROXY")]
    if hard:
        problems.append("SOURCE 进程环境变量里设置了 %s（优先于 .env），改端口段写不进去；请去掉这些环境变量、重启 SOURCE 后再来" % ",".join(hard))
    soft = [k for k in overridden if k not in hard]
    if soft:
        notes.append("SOURCE 进程环境变量里还设置了 %s（优先于 .env；TARGET 不会有这些环境变量；本脚本保存配置后会把 .env 里这些键改回原来的写法）%s" % (
            ",".join(soft), "。注意：AUTO_START 来自环境变量时，在管理页保存一次配置就会把它写进 .env，建议找机会去掉这个环境变量后重启 SOURCE"
            if "AUTO_START" in soft else ""))
    status = api_ok("GET", "/api/status", what="读取状态")
    cfg = api_ok("GET", "/api/config", what="读取配置")
    accounts_raw = api_ok("GET", "/api/accounts", timeout=180, what="读取账户")
    pp = status.get("proxy_pool") or {}
    fx = pp.get("fixed") or {}
    pc = cfg.get("proxy_pool") or {}
    url = pc.get("url") or ""
    mode = (pc.get("mode") or "off").lower()
    live_mode = (pp.get("mode") or "off").lower()
    proxy_set = bool((cfg.get("proxy") or "").strip())
    pool_host = endpoint_host(pp.get("endpoint") or (endpoint_of(url) if url else ""))
    accounts = sanitize_accounts(accounts_raw, pool_host)
    lines = env_read_lines(os.path.join(APP, ".env"))
    values = env_values(lines)
    auto_start = (envs.get("AUTO_START") or values.get("AUTO_START") or "true").strip().lower()
    info_ = {
        "pid": pid, "state": status.get("state"), "version": status.get("version"), "mode": mode, "live_mode": live_mode,
        "fixed": bool(cfg.get("proxy_pool_fixed")), "live_fixed_mode": fx.get("mode") or "",
        "port_start": int(pc.get("port_start") or 0), "port_end": int(pc.get("port_end") or 0),
        "live_start": int(pp.get("port_start") or 0), "live_end": int(pp.get("port_end") or 0),
        "auto_replace": int(cfg.get("proxy_pool_fixed_auto_replace") if cfg.get("proxy_pool_fixed_auto_replace") is not None else 10),
        "endpoint": pp.get("endpoint") or (endpoint_of(url) if url else ""), "pool_host": pool_host,
        "endpoint_key": endpoint_key(url) if url else "", "proxy_set": proxy_set,
        "proxy_pool_port": own_pool_port(cfg.get("proxy") or "", pool_host) if proxy_set else None,
        "proxy_hash": hashlib.sha256((cfg.get("proxy") or "").strip().encode()).hexdigest()[:16] if proxy_set else "",
        "service_restart_required": bool(cfg.get("service_restart_required")),
        "auth_states": cfg.get("auth_states") or "auth", "listen_addr": cfg.get("listen_addr") or "",
        "auto_start": auto_start, "env_overrides": overridden,
        "fixed_status": {k: fx.get(k) for k in ("mode", "since", "ports", "accounts", "min_per_port", "max_per_port", "empty",
                                                 "stray", "unassigned", "reserved", "transitional", "external_ports",
                                                 "excluded_total", "paused_ports", "paused_accounts")},
        "pool_status": {k: pp.get(k) for k in ("total", "in_use", "leases", "stale", "unpooled", "orphaned", "external",
                                                "pinned_default", "cooling", "shared")},
        "assignments": pp.get("assignments") or [],
        "check": pp.get("check"),
        "accounts": accounts,
        "notes": notes,
        "url_present": bool(url),
    }
    # 出口方式能否保证“同一个 IP”
    if mode == "off" or live_mode == "off":
        if proxy_set:
            problems.append("SOURCE 没有开 IP 池（PROXY_POOL_MODE=off），全部账户共用 PROXY 这一个出口 IP。"
                            "TARGET 用同一个 PROXY 就是两台服务器共用一个 IP，用别的代理则 IP 会变，无法满足“同一个 IP、不共用”。"
                            "要按 IP 拆分，先在 SOURCE 管理页“服务配置 → IP 池”改用静态 IP（static）并打开“固定分配”，运行稳定后再运行 plan。")
        else:
            problems.append("SOURCE 没有开 IP 池且 PROXY 为空：所有账户直连，出口就是 SOURCE 服务器自己的 IP，这个 IP 搬不到 TARGET，"
                            "迁过去的账户出口一定会变。要保证不变，先在 SOURCE 改用静态 IP 池（static）+ 固定分配（PROXY_POOL_FIXED=true），"
                            "运行稳定后再运行 plan；或者接受出口变化（本脚本不做这种迁移）。")
    elif mode == "dynamic" or live_mode == "dynamic":
        problems.append("SOURCE 用的是动态 IP（dynamic）：每个账户一个会话号，出口 IP 由代理商按会话临时分配，不能按端口拆成两段，"
                        "也无法保证两台服务器不碰到同一个 IP。本脚本只支持静态 IP 池 + 固定分配（static + PROXY_POOL_FIXED=true）。")
    elif not info_["fixed"] or (fx.get("mode") or "") != "static":
        problems.append("SOURCE 是静态 IP 池但没开“固定分配”（PROXY_POOL_FIXED=false）：账户只是“尽量回到上次的端口”，端口会因占用、冷却而变，"
                        "迁移后不能保证同一个 IP。先在 SOURCE 管理页“服务配置 → IP 池”打开“固定分配”（首次开启会尽量保留每个账户当前常用的端口），"
                        "运行一段时间、确认状态正常后再运行 plan。")
    else:
        if (info_["live_start"], info_["live_end"]) != (info_["port_start"], info_["port_end"]):
            problems.append("SOURCE 的 .env 端口段 %d-%d 与运行中的 %d-%d 不同（改了 .env 还没生效）；先在管理页保存一次或重启 SOURCE 让两者一致" %
                            (info_["port_start"], info_["port_end"], info_["live_start"], info_["live_end"]))
        if endpoint_of(url) != (pp.get("endpoint") or ""):
            problems.append("SOURCE 的 .env 里的 PROXY_POOL_URL 与运行中的代理主机不同（改了 .env 还没生效）；先让两者一致")
        record = load_json(os.path.join(APP, "runtime", "proxy-pool.json"), {}) or {}
        stored_key = ((record.get("static") or {}).get("endpoint_key") or "")
        if stored_key and url and stored_key != info_["endpoint_key"]:
            problems.append("SOURCE 的 .env 里的 PROXY_POOL_URL 账号与运行中记录的不同（改了 .env 还没生效）；先让两者一致")
    if info_["service_restart_required"]:
        problems.append("SOURCE 有需要“重启生成服务”才生效的配置改动（账户目录、PROXY 或 WAA_BACKEND），此时保存配置不会热更新端口段；先处理（重启 SOURCE）后再来")
    if (status.get("state") or "") != "RUNNING" and os.environ.get("ALLOW_SRC_STATE") != "1":
        problems.append("SOURCE 生成服务状态是 %s，不是 RUNNING（确认无妨可加 ALLOW_SRC_STATE=1）" % status.get("state"))
    return info_, problems


def cmd_srcscan(quiet=False):
    """采集 SOURCE 并写 RUN/src.json（无机密）；打印检查结果（quiet 时不打印，由 select 打印）。退出码 0=可以迁移，3=有拒绝原因。"""
    data, problems = collect_source()
    fixed_file = load_json(os.path.join(APP, "runtime", "proxy-pool-fixed.json"), None)
    data["fixed_file"] = None
    if fixed_file is not None:
        data["fixed_file"] = {"since": fixed_file.get("since"), "port_start": fixed_file.get("port_start"),
                              "port_end": fixed_file.get("port_end"), "entries": len(fixed_file.get("accounts") or {}),
                              "excluded": sorted(int(k) for k in (fixed_file.get("excluded") or {}) if str(k).isdigit())}
    elif data["mode"] == "static" and data["fixed"]:
        problems.append("SOURCE 上没有 runtime/proxy-pool-fixed.json（固定分配表），无法得到每个账户的端口记录")
    # 上次 apply 留下的暂存目录（里面的账户程序不会载入）：有凭据文件的必须先处理（回滚或确认后删除）
    for root in src_roots(data.get("auth_states")):
        try:
            names = sorted(n for n in os.listdir(root) if n.startswith(".split-migrate-"))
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
            if held:
                problems.append("SOURCE 账户目录里有上次迁移留下的暂存目录 %s（含 %d 个账户的凭据，程序不会载入它们）："
                                "那次迁移若未回滚完，先对它运行 rollback；确认这些是已迁走账户的旧副本、不再需要后删除这个目录" % (path, held))
            else:
                data["notes"].append("SOURCE 账户目录里有上次迁移留下的空暂存目录 %s（不含凭据，可以删除）" % path)
    try:
        with open(os.path.join(APP, "aistudio2api"), "rb") as handle:
            data["binsha"] = hashlib.sha256(handle.read()).hexdigest()[:16]
    except OSError:
        data["binsha"] = ""
    data["problems"] = problems
    data["printed_problems"] = [] if quiet else problems
    save_json(rpath("src.json"), data)
    if quiet:
        sys.exit(3 if problems else 0)
    fs = data["fixed_status"]
    say("SOURCE：PID %s，版本 %s，生成服务 %s" % (data["pid"], data.get("version") or "?", data.get("state")))
    say("  出口方式：模式=%s 固定分配=%s 代理主机=%s 端口段=%d-%d 自动换坏 IP 上限=%d" % (
        data["mode"], "开" if data["fixed"] else "关", data["endpoint"] or "-", data["port_start"], data["port_end"], data["auto_replace"]))
    if data["mode"] == "static" and data["fixed"]:
        say("  固定分配：参与端口=%s 账户=%s 每端口=%s-%s 不在号池的记录=%s 未分配=%s 预留=%s 过渡中Worker=%s 停用端口=%s 暂停端口=%s" % (
            fs.get("ports"), fs.get("accounts"), fs.get("min_per_port"), fs.get("max_per_port"), fs.get("stray") or 0,
            fs.get("unassigned") or 0, fs.get("reserved") or 0, fs.get("transitional") or 0, fs.get("excluded_total") or 0,
            fs.get("paused_ports") or 0))
    say("  默认代理 PROXY：%s" % ("已设置" if data["proxy_set"] else "空"))
    for note in data["notes"]:
        warn(note)
    if problems:
        for problem in problems:
            print("[拒绝] " + problem, file=sys.stderr)
        sys.exit(3)


# ---------------------------------------------------------------- 选择拆分点

def dup_groups(check, start, end):
    groups = []
    if not check:
        return groups
    for item in check.get("duplicates") or []:
        ports = sorted(p for p in item.get("ports") or [] if start <= p <= end)
        if len(ports) >= 2:
            groups.append(ports)
    return groups


def cmd_select(target_probe_path):
    src = load_json(rpath("src.json"))
    tprobe = load_json(target_probe_path, {}) or {}
    start, end = src["port_start"], src["port_end"]
    accounts = src["accounts"]
    own = [a for a in accounts if a["own"]]
    pooled = [a for a in accounts if not a["own"]]
    problems = list(src.get("problems") or [])
    unassigned = [a["id"] for a in pooled if not (start <= a["port"] <= end)]
    if unassigned:
        problems.append("有 %d 个走 IP 池的账户没有固定端口（例如 %s），等它们分到端口（fixed.unassigned=0）后再来" %
                        (len(unassigned), ", ".join(unassigned[:3])))
    # 必须留在 SOURCE 一侧的端口：账户自己的代理或 PROXY 指向 IP 池主机的端口（在本机端口段内）
    keep_ports = {}
    for a in own:
        p = a.get("own_pool_port")
        if p is not None and start <= p <= end:
            keep_ports.setdefault(p, []).append(a["id"])
    if src.get("proxy_pool_port") is not None and start <= src["proxy_pool_port"] <= end:
        keep_ports.setdefault(src["proxy_pool_port"], []).append("PROXY")
    check = src.get("check")
    groups = dup_groups(check, start, end)
    usable_by_port = collections.Counter(a["port"] for a in pooled if a["state"] in USABLE and start <= a["port"] <= end)
    total_usable = sum(usable_by_port.values())
    accounts_by_port = collections.Counter(a["port"] for a in pooled if start <= a["port"] <= end)
    min_cut = max([start] + list(keep_ports))
    forced = os.environ.get("CUT", "").strip()
    saved = load_json(os.path.join(STATE_ROOT, "plan.last.json"), None) if STATE_ROOT else None

    def valid(cut):
        if cut < min_cut or cut >= end:
            return False
        for group in groups:
            if group[0] <= cut < group[-1]:
                return False
        return sum(n for p, n in accounts_by_port.items() if p > cut) > 0

    cut = None
    reason = ""
    if forced:
        if not forced.isdigit() or not valid(int(forced)):
            die("CUT=%s 不可用：必须在 %d 到 %d 之间、不拆开出口 IP 相同的端口组、并且不小于必须留在 SOURCE 的端口 %d" % (forced, start, end - 1, min_cut))
        cut, reason = int(forced), "按 CUT 环境变量"
    elif saved and saved.get("port_start") == start and saved.get("port_end") == end and valid(int(saved.get("cut", -1))) \
            and os.environ.get("REPLAN", "") != "1":
        cut, reason = int(saved["cut"]), "沿用上次 plan 的拆分点（REPLAN=1 重新计算）"
    else:
        best = None
        running = 0
        for c in range(start, end):
            running += usable_by_port.get(c, 0)
            if not valid(c):
                continue
            score = (abs(2 * running - total_usable), abs(2 * c - (start + end)))
            if best is None or score < best[0]:
                best = (score, c)
        if best is None:
            problems.append("找不到可用的拆分点（必须留在 SOURCE 的端口 %d 太靠后，或出口 IP 相同的端口组跨度太大）" % min_cut)
        else:
            cut, reason = best[1], "按可用账户对半自动计算"
    plan = {"created": now_rfc3339(), "port_start": start, "port_end": end, "cut": cut, "reason": reason,
            "endpoint": src["endpoint"], "auto_replace": src["auto_replace"], "problems": problems}
    if cut is not None:
        moved = sorted((a for a in pooled if cut < a["port"] <= end), key=lambda a: a["id"])
        kept = [a for a in pooled if start <= a["port"] <= cut]
        plan.update({"keep": [start, cut], "move": [cut + 1, end], "moved": {a["id"]: a["port"] for a in moved},
                     "moved_count": len(moved), "kept_count": len(kept), "own_count": len(own)})
        # TARGET 已有账户
        tids = set(tprobe.get("accounts") or [])
        collide = sorted(tids & set(a["id"] for a in accounts))
        if collide:
            problems.append("TARGET 上已经有 %d 个与 SOURCE 同名的账户目录（例如 %s），同一个账户不能同时在两台服务器；先处理掉再来" %
                            (len(collide), ", ".join(collide[:3])))
        tconf = [p for p in (tprobe.get("own_pool_ports") or []) if start <= p <= cut]
        if tconf:
            problems.append("TARGET 上有账户自己的代理指向 SOURCE 保留的端口 %s（同一个 IP 会两台服务器都用）" % ",".join(str(p) for p in sorted(set(tconf))[:10]))
        if tprobe.get("proxy_pool_port") is not None and start <= tprobe["proxy_pool_port"] <= cut:
            problems.append("TARGET 的 PROXY 指向 SOURCE 保留的 IP 池端口 %d（同一个 IP 会两台服务器都用）；先把 TARGET 的 PROXY 清空或改掉" % tprobe["proxy_pool_port"])
        kv = tprobe.get("kv") or {}
        if kv.get("APP_OK") != "1":
            problems.append("TARGET 上没有程序目录 %s" % os.environ.get("SM_TGT_APP", ""))
        for tool in ("curl", "tar", "sha256sum", "base64", "sed", "grep"):
            if kv.get("HAVE_" + tool) != "1":
                problems.append("TARGET 上没有 %s 命令" % tool)
        if kv.get("HAVE_aistudio2api") != "1":
            problems.append("TARGET 程序目录里没有可执行的 aistudio2api")
        if tprobe.get("BADROOT"):
            problems.append("TARGET 的 AISTUDIO_AUTH_STATES 包含 %s（旧的 auth-returned/auth-incoming 或程序目录本身），请先改掉" % ",".join(tprobe["BADROOT"]))
        if tprobe.get("ROOTACCOUNT"):
            problems.append("TARGET 的 AISTUDIO_AUTH_STATES 里有路径本身就是一个账户目录（%s），本脚本不处理" % ",".join(tprobe["ROOTACCOUNT"]))
        if tprobe.get("STAGING") and os.environ.get("SM_ALLOW_STAGING") != "1":
            problems.append("TARGET 账户目录里有上次迁移留下的暂存目录 %s：确认没用后删掉，或先对那次迁移运行 rollback" % ",".join(tprobe["STAGING"]))
        if kv.get("RUNNING") == "1":
            plan["target_running"] = True
        if kv.get("BINSHA") and src.get("binsha") and kv["BINSHA"] != src["binsha"]:
            plan["bin_differs"] = True
        size = moved_size(src, moved)
        plan["transfer_bytes"] = size
        free = int(kv.get("FREE_KB") or 0) * 1024
        if free and free < size * 2 + 200 * 1024 * 1024:
            problems.append("TARGET 账户目录所在磁盘剩余 %d MB，不够放迁过去的账户（约 %d MB，需要留出 2 倍余量）" % (free // 1048576, size // 1048576))
        problems.extend(check_gate(check, start, end, (src.get("fixed_file") or {}).get("excluded") or []))
        # 运行中的浏览器/登录：不能有不迁走的账户占着 TARGET 段端口，迁走的账户必须正在用自己的固定端口
        problems.extend(live_gate(src.get("pool_status") or {}, src.get("fixed_status") or {}, src.get("assignments") or [],
                                  {a["id"]: a["port"] for a in pooled}, set(a["id"] for a in moved), cut, end))
        own_target = len(tids)
        plan["target_own"] = own_target
        if own_target and os.environ.get("TARGET_OWN", "") != "keep":
            problems.append("TARGET 账户目录里已有 %d 个其他账户。迁移后它们也会被分到 TARGET 的端口段（%d-%d）上、和迁过去的账户共用这些 IP，"
                            "原来的出口会变。确认可以就加 TARGET_OWN=keep 再运行；不想这样就先把它们移出 TARGET 的账户目录" %
                            (own_target, cut + 1, end))
        # 抽样测试端口：TARGET 段里有账户的端口，取头、中、尾
        ports = sorted(p for p in accounts_by_port if p > cut)
        excluded = set((src.get("fixed_file") or {}).get("excluded") or [])
        ports = [p for p in ports if p not in excluded] or ports
        sample = []
        if ports:
            for index in sorted({0, len(ports) // 2, len(ports) - 1}):
                sample.append(ports[index])
        plan["sample_ports"] = sample
        plan["keep_ports"] = sorted(keep_ports)
        plan["dup_groups"] = len(groups)
    plan["problems"] = problems
    save_json(rpath("plan.json"), plan, indent=1)
    if cut is not None:
        with open(rpath("moved.tsv"), "w", encoding="utf-8") as handle:
            for account_id, port in sorted(plan["moved"].items()):
                handle.write("%s\t%d\n" % (account_id, port))
    print_plan(src, plan, own, pooled, check)
    if problems:
        already = set(src.get("printed_problems") or [])  # srcscan 已经打印过的不再重复
        for problem in problems:
            if problem not in already:
                print("[拒绝] " + problem, file=sys.stderr)
        sys.exit(3)


def src_roots(auth_states):
    return [os.path.abspath(os.path.join(APP, r.strip())) for r in (auth_states or "auth").split(",") if r.strip()]


def moved_size(src, moved):
    roots = src_roots(src.get("auth_states"))
    total = 0
    for account in moved:
        for root in roots:
            directory = os.path.join(root, account["id"])
            if os.path.isdir(directory):
                for name in WHITELIST:
                    try:
                        total += os.path.getsize(os.path.join(directory, name))
                    except OSError:
                        pass
                break
    return total


def check_gate(check, start, end, excluded=()):
    """“检查全部端口”的结果必须完整、够新，才能确认拆分点两边没有出口 IP 相同的端口。
    测不到 IP 的端口不参与重复分组（程序只把拿到 IP 的端口归组），所以除了已“换 IP”停用的端口，每个端口都必须拿到 IP。"""
    if os.environ.get("SKIP_PORTCHECK") == "1":
        return []
    hint = "（运行 PORTCHECK=1 bash /root/split-migrate.sh plan 会先检查一次，约 5 分钟）"
    if not check:
        return ["还没有“检查全部端口”的结果，无法确认两边没有出口 IP 相同的端口" + hint]
    if check.get("running"):
        return ["“检查全部端口”还在进行，等它结束后再运行 plan"]
    problems = []
    if int(check.get("total") or 0) != end - start + 1 or int(check.get("done") or 0) != int(check.get("total") or 0):
        problems.append("最近一次“检查全部端口”不是对当前端口段 %d-%d 的完整检查（检查了 %s/%s 个）%s" % (
            start, end, check.get("done"), check.get("total"), hint))
    finished = parse_time(check.get("finished_at"))
    max_age = float(os.environ.get("CHECK_MAX_AGE_H") or 24) * 3600
    if finished is None or time.time() - finished > max_age:
        problems.append("最近一次“检查全部端口”太旧或没有完成时间（超过 %s 小时）%s" % (os.environ.get("CHECK_MAX_AGE_H") or 24, hint))
    if len(check.get("duplicates") or []) >= 20 and os.environ.get("ALLOW_DUP_TRUNCATED") != "1":
        problems.append("“检查全部端口”发现至少 20 组出口 IP 相同的端口（程序只列出 20 组），无法确认拆分点两边不共用 IP；"
                        "先在代理商处处理重复 IP，或确认后加 ALLOW_DUP_TRUNCATED=1")
    total, ok = int(check.get("total") or 0), int(check.get("ok") or 0)
    failed_n = max(0, total - ok)
    listed = sorted(int(f.get("port") or 0) for f in (check.get("failed") or []))
    excluded = set(int(p) for p in excluded)
    if failed_n and os.environ.get("ALLOW_FAILED_PORTS") != "1":
        if failed_n > len(listed):
            problems.append("“检查全部端口”有 %d 个端口没拿到出口 IP，程序只列出前 %d 个，无法确认其余端口与另一边不共用 IP%s；"
                            "端口确实坏了、接受这一点可加 ALLOW_FAILED_PORTS=1" % (failed_n, len(listed), hint))
        else:
            bad = [p for p in listed if p not in excluded and start <= p <= end]
            if bad:
                problems.append("“检查全部端口”有 %d 个端口没拿到出口 IP（%s%s），它们的 IP 是否与另一边的端口相同无法确认。"
                                "先重新检查（偶发失败重查一般就好）%s；确认是坏端口、接受这一点可加 ALLOW_FAILED_PORTS=1" % (
                                    len(bad), ",".join(str(p) for p in bad[:15]), "…" if len(bad) > 15 else "", hint))
    return problems


def live_gate(pool_status, fixed_status, assignments, fixed_ports, moved_ids, cut, end):
    """动手之前检查运行中的租约（/api/status proxy_pool.assignments 列出全部池租约：Worker、登录、验证）：
    缩小端口段不会关闭已在用的浏览器（configure 不动现有租约），所以
    - 不迁走的账户（或还没有 ID 的新账户登录）不能占着 TARGET 段端口，否则 TARGET 启动前要一直等它们关闭；
    - 迁走的账户必须正在用自己的固定端口：过渡中的 Worker 在别的端口上，登录/验证会跟随它，出口 IP 与固定端口不同；
    - 不能有改配置前分出的旧租约（stale）或走 PROXY/直连的 Worker（unpooled），这些无法按账户核对；
    - 不能有正在登录/导入的新账户（它们会分到负载最少的端口，可能落在 TARGET 段）。"""
    problems = []
    allow = os.environ.get("ALLOW_TRANSITIONAL") == "1"
    intruders, misplaced = [], []
    for item in assignments or []:
        slot = str(item.get("slot") or "")
        account_id = item.get("account_id") or ""
        kind = item.get("kind") or ""
        port = int(slot) if slot.isdigit() else None
        if account_id and account_id in moved_ids:
            if port != fixed_ports.get(account_id):
                misplaced.append("%s 在 %s（%s，固定端口 %s）" % (account_id, slot or "-", kind, fixed_ports.get(account_id)))
        elif port is not None and cut < port <= end:
            intruders.append("%s 在 %s（%s）" % (account_id or "新账户登录", slot, kind))
    if intruders:
        problems.append("SOURCE 上有 %d 个不迁走的浏览器/登录正在用 TARGET 段端口：%s。缩小端口段不会关闭它们；"
                        "先在管理页重启这些账户的 Worker（它们会回到自己的固定端口）或等登录结束，再运行" % (
                            len(intruders), "，".join(intruders[:5])))
    if misplaced and not allow:
        problems.append("有 %d 个迁走的账户正在用的端口不是它的固定端口（过渡中的 Worker，或跟随它的登录/验证）：%s。"
                        "它此刻的出口 IP 不是固定端口的 IP，迁过去后会改用固定端口。先在管理页重启这些账户的 Worker 让它回到固定端口再运行；"
                        "接受这一点可加 ALLOW_TRANSITIONAL=1" % (len(misplaced), "，".join(misplaced[:5])))
    stale = int(pool_status.get("stale") or 0)
    unpooled = int(pool_status.get("unpooled") or 0)
    if (stale or unpooled) and not allow:
        problems.append("SOURCE 有 %d 个改配置前分出、还没关闭的旧 IP 池租约（stale），%d 个走 PROXY/直连的 Worker（unpooled），"
                        "无法确认其中有没有迁走的账户。等它们关闭（或在管理页停止再启动生成服务）后再运行；接受这一点可加 ALLOW_TRANSITIONAL=1" % (
                            stale, unpooled))
    reserved = int(fixed_status.get("reserved") or 0)
    if reserved:
        problems.append("SOURCE 有 %d 个新账户正在登录/导入（已预留端口），等它们完成后再运行；迁移期间不要添加或登录账户" % reserved)
    return problems


def print_plan(src, plan, own, pooled, check):
    start, end, cut = plan["port_start"], plan["port_end"], plan["cut"]
    say("")
    say("代理主机：%s（只显示协议和主机）" % (plan["endpoint"] or "-"))
    say("SOURCE 现在的端口段：%d-%d（%d 个端口）" % (start, end, end - start + 1))
    if cut is None:
        return
    say("拆分点：%d（%s）" % (cut, plan["reason"]))
    say("  迁移后 SOURCE 端口段：%d-%d（%d 个端口）" % (start, cut, cut - start + 1))
    say("  迁移后 TARGET 端口段：%d-%d（%d 个端口）  —— 这一段端口上的账户全部迁到 TARGET，端口（出口 IP）不变" % (cut + 1, end, end - cut))
    moved_ids = set(plan["moved"])
    table = collections.OrderedDict()
    for a in pooled:
        side = "move" if a["id"] in moved_ids else "keep"
        row = table.setdefault(a["pool"], collections.Counter())
        row[side + "_all"] += 1
        if a["state"] in USABLE:
            row[side + "_ok"] += 1
    say("")
    say("走 IP 池的账户（可用 = ready/busy/cooldown/proxy_paused）：")
    say("  %-8s %18s %18s" % ("号池", "留在 SOURCE 可用/全部", "迁到 TARGET 可用/全部"))
    total = collections.Counter()
    for pool in sorted(table):
        row = table[pool]
        total.update(row)
        say("  %-8s %18s %18s" % (pool, "%d/%d" % (row["keep_ok"], row["keep_all"]), "%d/%d" % (row["move_ok"], row["move_all"])))
    say("  %-8s %18s %18s" % ("合计", "%d/%d" % (total["keep_ok"], total["keep_all"]), "%d/%d" % (total["move_ok"], total["move_all"])))
    states = collections.Counter(a["state"] for a in pooled if a["id"] in moved_ids)
    say("  迁走账户按状态：" + "，".join("%s=%d" % (k, v) for k, v in sorted(states.items())))
    say("自己设了代理的账户：%d 个（不走 IP 池，全部留在 SOURCE）" % len(own))
    if plan.get("keep_ports"):
        say("  其中指向 IP 池主机、必须留在 SOURCE 一侧的端口：%s" % ",".join(str(p) for p in plan["keep_ports"][:20]))
    if check:
        say("最近一次“检查全部端口”：检查 %s/%s，拿到 IP %s，不同 IP %s，IP 相同的端口组 %d 组%s" % (
            check.get("done"), check.get("total"), check.get("ok"), check.get("distinct_ips"),
            len(check.get("duplicates") or []), "（列表最多 20 组，可能不全）" if len(check.get("duplicates") or []) >= 20 else ""))
    else:
        say("还没有“检查全部端口”的结果（PORTCHECK=1 运行 plan 会先检查一次）")
    say("TARGET 账户目录里已有的其他账户：%d 个" % plan.get("target_own", 0))
    say("要传到 TARGET 的账户文件：约 %.1f MB" % (plan.get("transfer_bytes", 0) / 1048576.0))
    if plan.get("target_running"):
        warn("TARGET 上的程序正在运行；apply 要求它是停止状态（apply 会拒绝）")
    if plan.get("bin_differs"):
        warn("TARGET 与 SOURCE 的 aistudio2api 可执行文件不同（版本可能不同）；apply 启动 TARGET 后会逐个核对端口，不一致会停下")
    say("抽样测试端口：%s" % ",".join(str(p) for p in plan.get("sample_ports") or []))


def cmd_saveplan():
    plan = load_json(rpath("plan.json"))
    save_json(os.path.join(STATE_ROOT, "plan.last.json"), {k: plan.get(k) for k in ("created", "port_start", "port_end", "cut")}, indent=1)


# ---------------------------------------------------------------- 出口测试

def cmd_proxyconf(port):
    cfg = api_ok("GET", "/api/config", what="读取 IP 池地址")
    url = (cfg.get("proxy_pool") or {}).get("url") or ""
    if not url:
        die("SOURCE 的 PROXY_POOL_URL 为空")
    full = pool_url_at(url, int(port))
    escaped = full.replace("\\", "\\\\").replace('"', '\\"')
    sys.stdout.write('proxy = "%s"\n' % escaped)


def parse_ip_results(path):
    result = {}
    if not os.path.exists(path):
        return result
    with open(path, encoding="utf-8", errors="replace") as handle:
        for line in handle:
            parts = line.rstrip("\n").split("|")
            if len(parts) >= 4 and parts[0].isdigit():
                result[int(parts[0])] = {"rc": parts[1], "codes": parts[2], "ip": parts[3].strip()[:64]}
    return result


IP_RE = re.compile(r"^[0-9a-fA-F:.]{3,45}$")


def cmd_ipcmp(src_path, tgt_path, out_path):
    src, tgt = parse_ip_results(src_path), parse_ip_results(tgt_path)
    ok = True
    rows = []
    endpoint = (load_json(rpath("src.json")) or {}).get("endpoint", "")
    host = endpoint.partition("://")[2]
    say("  %-28s %-22s %-22s %s" % ("代理 主机:端口", "从 SOURCE 测到", "从 TARGET 测到", "结论"))
    for port in sorted(set(src) | set(tgt)):
        a, b = src.get(port, {}), tgt.get(port, {})
        ip_a = a.get("ip", "") if a.get("rc") == "0" and a.get("codes") == "200" and IP_RE.match(a.get("ip", "")) else ""
        ip_b = b.get("ip", "") if b.get("rc") == "0" and b.get("codes") == "200" and IP_RE.match(b.get("ip", "")) else ""
        show_a = ip_a or "失败(rc=%s http=%s)" % (a.get("rc", "-"), a.get("codes", "-"))
        show_b = ip_b or "失败(rc=%s http=%s)" % (b.get("rc", "-"), b.get("codes", "-"))
        if not ip_b:
            verdict = "TARGET 走不通这个端口（代理商白名单/防火墙？）"
            ok = False
        elif not ip_a:
            verdict = "SOURCE 测试失败，无法对比"
            ok = False
        elif ip_a != ip_b:
            verdict = "IP 不同！"
            ok = False
        else:
            verdict = "相同"
        rows.append({"port": port, "source": ip_a, "target": ip_b, "same": bool(ip_a and ip_a == ip_b)})
        say("  %-28s %-22s %-22s %s" % ("%s:%d" % (host, port), show_a, show_b, verdict))
    save_json(out_path, rows)
    if not rows:
        ok = False
        say("  （没有测试结果）")
    sys.exit(0 if ok else 4)


# ---------------------------------------------------------------- SOURCE 配置保存（热更新）

NONCONFIG_COMMENT = "# split-migrate：服务配置保存时程序会去掉不认识的键，以下原样补回"


def reappend_nonconfig(backup_path):
    """管理接口保存配置会整份重写 .env、去掉程序不认识的键（例如 WATCHDOG_*）：从备份里补回。"""
    env_path = os.path.join(APP, ".env")
    backup = env_read_lines(backup_path)
    current = env_read_lines(env_path)
    have = set(k for k in (env_line_key(l) for l in current) if k)
    missing = []
    for line in backup:
        key = env_line_key(line)
        if key and key not in CONFIG_KEYS and key not in have:
            missing.append(line)
            have.add(key)
    if missing:
        if NONCONFIG_COMMENT not in current:
            current.append(NONCONFIG_COMMENT)
        env_write_lines(env_path, current + missing)
        info("已把 %d 个非程序配置项（如 WATCHDOG_*）补回 SOURCE 的 .env" % len(missing))


PUT_KEYS = RANGE_KEYS + ["PROXY_POOL_FIXED_AUTO_REPLACE"]


def src_env_overrides():
    """SOURCE 进程环境变量里设置了（非空）的程序配置键：保存配置时程序会把它们的值写进 .env。"""
    pid = src_pid()
    envs = proc_env(pid) if pid else {}
    return set(k for k in CONFIG_KEYS if envs.get(k, "").strip())


def env_merge(backup_path):
    """保存配置后程序整份重写了 .env（去掉注释与它不认识的键）：改成“备份的 .env + 只改端口段/自动换上限这几行”，
    两者的配置值完全相同时才这样写，否则保留程序写的版本并补回不认识的键。
    进程环境变量覆盖的键（例如 AUTO_START）不算不同，并且一律改回备份里的写法：程序保存时会把环境变量的值写进 .env，
    不改回的话下次重启（没有这个环境变量）就会沿用它。"""
    env_path = os.path.join(APP, ".env")
    current, backup = env_read_lines(env_path), env_read_lines(backup_path)
    overridden = src_env_overrides()
    composed = list(backup)
    for key in PUT_KEYS:
        composed = env_set_line(composed, key, env_last_line(current, key))
    composed = [l for l in composed if l != NONCONFIG_COMMENT]
    # 程序会把备份里没写的项按生效值（默认值）全部写出来，这些不算不同；备份里写了的项必须与程序写的值相同
    now_values, composed_values = env_values(current), env_values(composed)
    differ = [k for k in CONFIG_KEYS if k in composed_values and composed_values[k] != now_values.get(k) and k not in overridden]
    if differ:
        warn("保存配置后 .env 与备份相比还有别的配置项写法不同（%s），保留程序写的 .env、只补回非程序配置项" % ",".join(differ[:8]))
        if overridden:
            lines = current
            for key in sorted(overridden):
                if key not in PUT_KEYS:
                    lines = env_set_line(lines, key, env_last_line(backup, key))
            env_check_syntax(lines)
            env_write_lines(env_path, lines)
            info("进程环境变量覆盖的 %s 已改回备份里的写法（不让环境变量的值留在 .env 里）" % ",".join(sorted(overridden)))
        reappend_nonconfig(backup_path)
        return
    env_write_lines(env_path, composed)
    info("SOURCE .env 已恢复原来的注释与排列，只改动了：" + (", ".join(k for k in PUT_KEYS if env_last_line(backup, k) != env_last_line(composed, k)) or "无"))


def cmd_envrestore(backup_path, after_path):
    """回滚：apply 之后没人改过 SOURCE .env 时原样恢复备份；改过时只把端口段与自动换上限改回备份里的写法（其他行不动）。"""
    env_path = os.path.join(APP, ".env")
    try:
        with open(env_path, "rb") as a, open(after_path, "rb") as b:
            untouched = a.read() == b.read()
    except OSError:
        untouched = False
    if untouched:
        shutil.copy2(backup_path, env_path)
        os.chmod(env_path, 0o600)
        info("SOURCE .env 已原样恢复为 apply 之前的备份")
        return
    current, backup = env_read_lines(env_path), env_read_lines(backup_path)
    for key in PUT_KEYS:
        current = env_set_line(current, key, env_last_line(backup, key))
    env_check_syntax(current)
    env_write_lines(env_path, current)
    info("SOURCE .env 在 apply 之后被改动过：只把端口段与自动换上限改回 apply 之前的值，其他改动保留")


def cmd_envcheck(env_path, stage="apply"):
    """启动 TARGET 之前：生成的 .env 的 IP 池设置必须与 SOURCE 运行中的完全相同（端口段除外），端口段不与 SOURCE 重叠。
    stage=plan 时 SOURCE 还没缩小端口段：只按计划的 SOURCE 段（起始..拆分点）检查重叠。"""
    plan = load_json(rpath("plan.json"))
    values = env_values(env_read_lines(env_path))
    cfg = api_ok("GET", "/api/config", what="读取 SOURCE 配置")
    pc = cfg.get("proxy_pool") or {}
    status = api_ok("GET", "/api/status")
    pp = status.get("proxy_pool") or {}
    problems = []
    if (values.get("PROXY_POOL_MODE") or "").lower() != pc.get("mode") or pc.get("mode") != "static":
        problems.append("IP 池模式不同")
    if (values.get("PROXY_POOL_URL") or "") != (pc.get("url") or "") or not pc.get("url"):
        problems.append("PROXY_POOL_URL 不同（内容不显示）")
    if parse_bool(values.get("PROXY_POOL_FIXED")) is not True or cfg.get("proxy_pool_fixed") is not True:
        problems.append("固定分配不是两边都开")
    auto = values.get("PROXY_POOL_FIXED_AUTO_REPLACE", "")
    want_auto = (load_json(rpath("src.json")) or {}).get("auto_replace")
    if (int(auto) if auto.strip().isdigit() else 10) != want_auto:
        problems.append("自动换坏 IP 上限不同")
    if stage != "plan" and cfg.get("proxy_pool_fixed_auto_replace") != want_auto:
        problems.append("SOURCE 运行中的自动换坏 IP 上限 %s 不是迁移前的 %s" % (cfg.get("proxy_pool_fixed_auto_replace"), want_auto))
    t_range = (int(values.get("PROXY_POOL_PORT_START") or 0), int(values.get("PROXY_POOL_PORT_END") or 0))
    if t_range != (plan["cut"] + 1, plan["port_end"]):
        problems.append("TARGET 端口段 %d-%d 不是 %d-%d" % (t_range + (plan["cut"] + 1, plan["port_end"])))
    if stage == "plan":
        if (pp.get("port_start"), pp.get("port_end")) != (plan["port_start"], plan["port_end"]):
            problems.append("SOURCE 运行中的端口段 %s-%s 已经不是 plan 计算时的 %d-%d" % (
                pp.get("port_start"), pp.get("port_end"), plan["port_start"], plan["port_end"]))
        s_range = (plan["port_start"], plan["cut"])
    else:
        s_range = (pp.get("port_start"), pp.get("port_end"))
        if s_range != (plan["port_start"], plan["cut"]) or (pc.get("port_start"), pc.get("port_end")) != s_range:
            problems.append("SOURCE 端口段 %s-%s 不是 %d-%d" % (s_range + (plan["port_start"], plan["cut"])))
    if not (t_range[0] > (s_range[1] or 0) or t_range[1] < (s_range[0] or 0)):
        problems.append("两边端口段重叠")
    if values.get("PROXY", "").strip():
        port = own_pool_port(values["PROXY"], endpoint_host(pp.get("endpoint")))
        if port is not None and plan["port_start"] <= port <= plan["cut"]:
            problems.append("TARGET 的 PROXY 指向 SOURCE 段的端口")
    if problems:
        for problem in problems:
            print("[不通过] " + problem, file=sys.stderr)
        sys.exit(5)
    info("TARGET .env 检查通过：IP 池地址、模式、固定分配、自动换上限与 SOURCE 相同；端口段 %d-%d 与 SOURCE %s%d-%d 不重叠" % (
        t_range + ("（迁移后）" if stage == "plan" else "", s_range[0], s_range[1])))


def cmd_putconfig(args):
    """putconfig [--range S E] [--auto-replace N] --backup PATH：GET 全部配置、改动后 PUT，确认热更新生效。"""
    rng, auto, backup = None, None, None
    index = 0
    while index < len(args):
        if args[index] == "--range":
            rng = (int(args[index + 1]), int(args[index + 2]))
            index += 3
        elif args[index] == "--auto-replace":
            auto = int(args[index + 1])
            index += 2
        elif args[index] == "--backup":
            backup = args[index + 1]
            index += 2
        else:
            die("putconfig 参数不对")
    cfg = api_ok("GET", "/api/config", what="读取配置")
    pc = cfg.get("proxy_pool") or {}
    if (pc.get("mode") or "") != "static" or cfg.get("proxy_pool_fixed") is not True:
        die("SOURCE 当前不是静态 IP 池 + 固定分配，停止")
    if cfg.get("service_restart_required"):
        die("SOURCE 有需要重启生成服务才生效的配置改动，保存配置不会热更新；停止")
    changed = []
    if rng is not None and (pc.get("port_start"), pc.get("port_end")) != rng:
        pc["port_start"], pc["port_end"] = rng
        changed.append("端口段 → %d-%d" % rng)
    if auto is not None and cfg.get("proxy_pool_fixed_auto_replace") != auto:
        cfg["proxy_pool_fixed_auto_replace"] = auto
        changed.append("自动换坏 IP 上限 → %d" % auto)
    if not changed:
        info("SOURCE 配置已是目标值，不用保存")
    else:
        code, out = api("PUT", "/api/config", cfg, timeout=300)
        if code != 200:
            die("保存 SOURCE 配置失败：HTTP %s %s" % (code, err_text(out)))
        if (out or {}).get("service_restart_required"):
            die("SOURCE 配置已保存，但程序提示需要重启生成服务才生效（端口段可能没有热更新）；请运行 status 检查")
        info("SOURCE 配置已保存并热更新：" + "，".join(changed))
        if backup:
            env_merge(backup)
    # 确认生效
    deadline = time.time() + 30
    while True:
        status = api_ok("GET", "/api/status")
        pp = status.get("proxy_pool") or {}
        now_cfg = api_ok("GET", "/api/config")
        good = True
        if rng is not None and (pp.get("port_start"), pp.get("port_end")) != rng:
            good = False
        if auto is not None and now_cfg.get("proxy_pool_fixed_auto_replace") != auto:
            good = False
        if good:
            break
        if time.time() > deadline:
            die("SOURCE 保存后运行中的设置不是目标值（端口段 %s-%s）；可能有进程环境变量覆盖了 .env" % (pp.get("port_start"), pp.get("port_end")))
        time.sleep(2)


# ---------------------------------------------------------------- 快照与核对

def cmd_snapcheck(live_path, snapshot_path):
    """核对快照：迁走的账户在固定表文件里的端口与运行中一致；按冻结的拆分点重新确定迁走名单（写 moved.tsv）。"""
    plan = load_json(rpath("plan.json"))
    start, end, cut = plan["port_start"], plan["port_end"], plan["cut"]
    gate = []
    for attempt in range(45):
        shutil.copy2(live_path, snapshot_path)
        os.chmod(snapshot_path, 0o600)
        snapshot = load_json(snapshot_path)
        if not snapshot or snapshot.get("version") != 1:
            die("固定分配表快照读不出来或版本不对")
        entries = snapshot.get("accounts") or {}
        status = api_ok("GET", "/api/status")
        pp = status.get("proxy_pool") or {}
        if (pp.get("port_start"), pp.get("port_end")) != (start, end):
            die("SOURCE 端口段已经不是 plan 时的 %d-%d，请重新运行 plan" % (start, end))
        accounts = sanitize_accounts(api_ok("GET", "/api/accounts", timeout=180), endpoint_host(pp.get("endpoint")))
        pooled = [a for a in accounts if not a["own"]]
        bad = [a["id"] for a in pooled if not (start <= a["port"] <= end)]
        moved = {a["id"]: a["port"] for a in pooled if cut < a["port"] <= end}
        mismatch = [i for i, p in moved.items() if (entries.get(i) or {}).get("port") != p]
        gate = live_gate(pp, pp.get("fixed") or {}, pp.get("assignments") or [], {a["id"]: a["port"] for a in pooled},
                         set(moved), cut, end)
        if not bad and not mismatch and not gate:
            break
        time.sleep(2)
    else:
        if bad:
            die("有 %d 个走 IP 池的账户没有固定端口（例如 %s）" % (len(bad), ", ".join(bad[:3])))
        if mismatch:
            die("固定分配表文件与运行中的端口不一致（%d 个，例如 %s），稍后再试" % (len(mismatch), ", ".join(mismatch[:3])))
        for problem in gate:
            print("[拒绝] " + problem, file=sys.stderr)
        die("SOURCE 运行中的浏览器/登录不满足迁移条件（见上面；还没有移动任何账户，处理后再运行 apply 会从这一步继续）")
    old = set(plan.get("moved") or {})
    added, removed = sorted(set(moved) - old), sorted(old - set(moved))
    if added or removed:
        warn("与 plan 时相比，TARGET 段上的账户有变化：新增 %d 个，减少 %d 个（按现在的为准）" % (len(added), len(removed)))
    plan["moved"] = moved
    plan["moved_count"] = len(moved)
    save_json(rpath("plan.json"), plan, indent=1)
    with open(rpath("moved.tsv"), "w", encoding="utf-8") as handle:
        for account_id, port in sorted(moved.items()):
            handle.write("%s\t%d\n" % (account_id, port))
    info("迁走名单已确定：%d 个账户，端口 %d-%d" % (len(moved), cut + 1, end))


def cmd_locate(roots_text):
    """按 AISTUDIO_AUTH_STATES 找到每个迁走账户的目录，写 moved-dirs.tsv（id\\t根目录绝对路径）。"""
    roots = [r.strip() for r in roots_text.split(",") if r.strip()]
    absroots = [os.path.abspath(os.path.join(APP, r)) for r in roots]
    plan = load_json(rpath("plan.json"))
    rows, missing, weird = [], [], []
    for account_id in sorted(plan["moved"]):
        found = None
        for root in absroots:
            if os.path.isfile(root) or os.path.exists(os.path.join(root, "storage-state.json")) or os.path.exists(os.path.join(root, "account.json")):
                if os.path.basename(root.rstrip("/")) == account_id:
                    weird.append(account_id)
                continue
            directory = os.path.join(root, account_id)
            if os.path.isdir(directory) and (os.path.exists(os.path.join(directory, "account.json")) or
                                             os.path.exists(os.path.join(directory, "storage-state.json"))):
                found = root
                break
        if found:
            rows.append((account_id, found))
        else:
            missing.append(account_id)
    if weird:
        die("有账户直接以 AISTUDIO_AUTH_STATES 里的路径本身为账户目录（%s），本脚本不处理" % ", ".join(weird[:3]))
    if missing:
        die("在 SOURCE 账户目录里找不到 %d 个迁走账户的目录（例如 %s）" % (len(missing), ", ".join(missing[:3])))
    with open(rpath("moved-dirs.tsv"), "w", encoding="utf-8") as handle:
        for account_id, root in rows:
            handle.write("%s\t%s\n" % (account_id, root))


# ---------------------------------------------------------------- 从 SOURCE 号池删除（目录已移走）

def cmd_bulkdelete(busy_wait):
    moved = read_ids(rpath("moved.tsv"))
    wanted = set(moved)
    deadline = time.time() + int(busy_wait)
    round_no = 0
    while True:
        accounts = (api_ok("GET", "/api/accounts", timeout=180) or {}).get("accounts") or []
        todo = [a["id"] for a in accounts if a.get("id") in wanted]
        if not todo:
            break
        round_no += 1
        if time.time() > deadline:
            die("等了 %s 秒仍有 %d 个账户没能从 SOURCE 号池删除（正在处理长请求？）：%s" % (busy_wait, len(todo), ", ".join(todo[:10])))
        deleted = missing = http_errors = 0
        failures = collections.Counter()
        examples = {}
        for index in range(0, len(todo), 400):
            chunk = todo[index:index + 400]
            code, out = api("POST", "/api/accounts/bulk-delete", {"account_ids": chunk}, timeout=900)
            if code != 200:
                http_errors += 1
                warn("bulk-delete 返回 HTTP %s %s，稍后重试" % (code, err_text(out)))
                continue
            deleted += out.get("deleted", 0)
            missing += out.get("missing", 0)
            for failure in out.get("failed") or []:
                failures[failure.get("code") or "error"] += 1
                examples.setdefault(failure.get("code") or "error", "%s：%s" % (failure.get("id"), failure.get("message", "")[:120]))
        info("第 %d 轮：从 SOURCE 号池删除 %d 个，已不在号池 %d 个，未删 %s" % (
            round_no, deleted, missing, "，".join("%s=%d" % kv for kv in failures.items()) or "0"))
        for code_, example in examples.items():
            if code_ != "account_busy":
                warn("删除失败示例（%s）：%s" % (code_, example))
        if failures or http_errors:
            time.sleep(5)
    info("SOURCE 号池里已经没有这 %d 个账户" % len(moved))


def cmd_preshrink(cut, end, wait):
    """缩小端口段之前（迁走的账户已从 SOURCE 号池删除）：删除释放了 TARGET 段端口，负载变成 0，
    这期间新登录/导入的账户会被分到这些端口。缩小时它们会被挪到 SOURCE 段（IP 变），而它们用过的 IP 之后归 TARGET。
    这里在保存配置前检查：有这种账户时停下（ALLOW_NEW_ON_TARGET_PORTS=1 时继续并记下）；有登录进行中或浏览器占着 TARGET 段端口时等待。"""
    cut, end, wait = int(cut), int(end), int(wait)
    moved = set(read_ids(rpath("moved.tsv")))
    allow = os.environ.get("ALLOW_NEW_ON_TARGET_PORTS") == "1"
    deadline = time.time() + wait
    last = None
    while True:
        status = api_ok("GET", "/api/status")
        pp = status.get("proxy_pool") or {}
        fx = pp.get("fixed") or {}
        if (pp.get("port_start"), pp.get("port_end")) != (int(load_json(rpath("plan.json"))["port_start"]), end):
            if pp.get("port_end") == cut:
                info("SOURCE 端口段已经缩小过（%s-%s）" % (pp.get("port_start"), pp.get("port_end")))
                return
            die("SOURCE 运行中的端口段是 %s-%s，与 plan 不同，停止" % (pp.get("port_start"), pp.get("port_end")))
        accounts = sanitize_accounts(api_ok("GET", "/api/accounts", timeout=180), endpoint_host(pp.get("endpoint")))
        present = [a["id"] for a in accounts if a["id"] in moved]
        if present:
            die("迁走的账户仍在 SOURCE 号池：%d 个（例如 %s）" % (len(present), ", ".join(present[:3])))
        newcomers = {a["id"]: a["port"] for a in accounts if not a["own"] and cut < a["port"] <= end}
        if newcomers and not allow:
            die("迁移期间 SOURCE 新加入了 %d 个账户，并被分到了 TARGET 段端口（%s）。继续的话缩小端口段时它们会被换到 SOURCE 段端口（出口 IP 变），"
                "而它们刚用过的 IP 之后归 TARGET。可以：运行 bash /root/split-migrate.sh rollback 恢复到迁移前；"
                "或接受这一点，加 ALLOW_NEW_ON_TARGET_PORTS=1 再运行 apply 继续" % (
                    len(newcomers), "，".join("%s→%d" % kv for kv in sorted(newcomers.items())[:5])))
        holders = []
        for item in pp.get("assignments") or []:
            slot = str(item.get("slot") or "")
            if slot.isdigit() and cut < int(slot) <= end and (item.get("account_id") or "") not in newcomers:
                holders.append("%s 在 %s（%s）" % (item.get("account_id") or "新账户登录", slot, item.get("kind")))
        reserved = int(fx.get("reserved") or 0)
        problems = []
        if holders:
            problems.append("%d 个浏览器/登录占着 TARGET 段端口：%s" % (len(holders), "，".join(holders[:5])))
        if reserved:
            problems.append("%d 个新账户正在登录/导入（会分到负载最少的端口，可能落在 TARGET 段）" % reserved)
        if not problems:
            break
        text = "；".join(problems)
        if text != last:
            warn("缩小端口段之前等待：" + text)
            last = text
        if time.time() > deadline:
            die("等了 %d 秒仍不能缩小端口段：%s。处理后再运行 apply 继续，或运行 rollback" % (wait, text))
        time.sleep(5)
    if newcomers:
        with open(rpath("newcomers.tsv"), "w", encoding="utf-8") as handle:
            for account_id, port in sorted(newcomers.items()):
                handle.write("%s\t%d\n" % (account_id, port))
        warn("按 ALLOW_NEW_ON_TARGET_PORTS=1 继续：%d 个迁移期间新加入的账户会在缩小端口段时换到 SOURCE 段端口（名单在 %s）" % (
            len(newcomers), rpath("newcomers.tsv")))
    info("缩小端口段前检查通过：没有不迁走的账户或登录在用 TARGET 段端口")


def cmd_srcgate(cut, end, wait):
    """缩小端口段之后：SOURCE 不能再有任何账户或浏览器用 TARGET 段的端口，迁走的账户不在号池、没有租约。"""
    cut, end, wait = int(cut), int(end), int(wait)
    moved = set(read_ids(rpath("moved.tsv")))
    deadline = time.time() + wait
    last = None
    while True:
        status = api_ok("GET", "/api/status")
        pp = status.get("proxy_pool") or {}
        fx = pp.get("fixed") or {}
        accounts = (api_ok("GET", "/api/accounts", timeout=180) or {}).get("accounts") or []
        problems = []
        if pp.get("port_end") != cut:
            problems.append("SOURCE 运行中的端口段结束端口是 %s，不是 %d" % (pp.get("port_end"), cut))
        present = [a["id"] for a in accounts if a.get("id") in moved]
        if present:
            problems.append("迁走的账户仍在 SOURCE 号池：%d 个（例如 %s）" % (len(present), ", ".join(present[:3])))
        on_target = [a["id"] for a in accounts if cut < int(a.get("proxy_pool_fixed_port") or 0) <= end]
        if on_target:
            problems.append("SOURCE 仍有 %d 个账户的固定端口在 TARGET 段（例如 %s）" % (len(on_target), ", ".join(on_target[:3])))
        holders = []
        for item in pp.get("assignments") or []:
            slot = str(item.get("slot") or "")
            if (slot.isdigit() and cut < int(slot) <= end) or item.get("account_id") in moved:
                holders.append("%s@%s(%s)" % (item.get("account_id") or "新账户登录", slot, item.get("kind")))
        if holders:
            problems.append("SOURCE 仍有 %d 个浏览器/登录占着 TARGET 段端口或属于迁走账户：%s" % (len(holders), ", ".join(holders[:5])))
        if fx.get("unassigned"):
            problems.append("SOURCE fixed.unassigned=%s" % fx.get("unassigned"))
        if not problems:
            info("SOURCE 检查通过：端口段 %s-%s，没有账户、浏览器或登录使用 %d-%d" % (pp.get("port_start"), pp.get("port_end"), cut + 1, end))
            if os.path.exists(rpath("newcomers.tsv")):
                now_port = {a.get("id"): int(a.get("proxy_pool_fixed_port") or 0) for a in accounts}
                for line in open(rpath("newcomers.tsv"), encoding="utf-8"):
                    account_id, old_port = line.rstrip("\n").split("\t")
                    warn("迁移期间新加入的账户 %s：端口 %s → %s" % (account_id, old_port, now_port.get(account_id) or "无"))
            return
        text = "；".join(problems)
        if text != last:
            warn("等待 SOURCE 清空 TARGET 段：" + text)
            last = text
        if time.time() > deadline:
            die("等了 %d 秒 SOURCE 仍未清空 TARGET 段：%s" % (wait, text))
        time.sleep(5)


# ---------------------------------------------------------------- TARGET 文件生成

def cmd_seedfixed(snapshot_path, out_path):
    plan = load_json(rpath("plan.json"))
    cut, end = plan["cut"], plan["port_end"]
    snapshot = load_json(snapshot_path)
    entries = snapshot.get("accounts") or {}
    accounts = {}
    for account_id, port in sorted(plan["moved"].items()):
        entry = entries.get(account_id)
        if not entry or entry.get("port") != port:
            die("快照里账户 %s 的端口与名单不一致" % account_id)
        accounts[account_id] = {"port": port, "at": entry.get("at") or now_rfc3339()}
        if entry.get("source"):
            accounts[account_id]["source"] = entry["source"]
    excluded = {}
    for key, at in (snapshot.get("excluded") or {}).items():
        if str(key).isdigit() and cut < int(key) <= end:
            excluded[str(int(key))] = at
    record = collections.OrderedDict()
    record["version"] = 1
    record["saved_at"] = now_rfc3339()
    record["since"] = snapshot.get("since") or now_rfc3339()
    record["port_start"] = cut + 1
    record["port_end"] = end
    record["accounts"] = accounts
    if excluded:
        record["excluded"] = excluded
    save_json(out_path, record, indent=2)
    info("TARGET 固定分配表：%d 个账户，端口段 %d-%d，停用端口 %d 个" % (len(accounts), cut + 1, end, len(excluded)))


def cmd_buildenv(src_env, tgt_env, out_env, final_auto_out):
    plan = load_json(rpath("plan.json"))
    cut, end = plan["cut"], plan["port_end"]
    mode = os.environ.get("TARGET_ENV", "copy")
    src_lines, tgt_lines = env_read_lines(src_env), env_read_lines(tgt_env)
    if mode == "keep":
        lines = list(tgt_lines)
        for key in POOL_KEYS:
            lines = env_set_line(lines, key, env_last_line(src_lines, key))
        final_auto = env_last_line(tgt_lines, "AUTO_START")
    else:
        lines = list(src_lines)
        keep = MACHINE_KEYS + SIZING_KEYS
        for line in src_lines + tgt_lines:
            key = env_line_key(line)
            if key and key not in CONFIG_KEYS and key not in keep:
                keep.append(key)
        for key in keep:
            lines = env_set_line(lines, key, env_last_line(tgt_lines, key))
        final_auto = env_last_line(src_lines, "AUTO_START")
    lines = [l for l in lines if l != NONCONFIG_COMMENT]
    # IP 池几项一律按 SOURCE 运行中的生效值写（地址取 /api/config 的规范写法），不照抄 .env 原文：
    # .env 里允许 host:port:user:pass、大写协议、FIXED=1 等写法，照抄后与规范值比较会误判不同
    cfg = api_ok("GET", "/api/config", what="读取 SOURCE IP 池设置")
    pc = cfg.get("proxy_pool") or {}
    url = pc.get("url") or ""
    if (pc.get("mode") or "") != "static" or cfg.get("proxy_pool_fixed") is not True or not url:
        die("SOURCE 当前不是静态 IP 池 + 固定分配（或地址为空），不生成 TARGET .env")
    auto = (load_json(rpath("src.json")) or {}).get("auto_replace")
    if auto is None:
        die("缺少 SOURCE 的自动换坏 IP 上限")
    lines = env_set_line(lines, "PROXY_POOL_MODE", "PROXY_POOL_MODE=static")
    lines = env_set_line(lines, "PROXY_POOL_URL", "PROXY_POOL_URL=" + format_env_value(url))
    lines = env_set_line(lines, "PROXY_POOL_FIXED", "PROXY_POOL_FIXED=true")
    lines = env_set_line(lines, "PROXY_POOL_FIXED_AUTO_REPLACE", "PROXY_POOL_FIXED_AUTO_REPLACE=%d" % int(auto))
    lines = env_set_line(lines, "PROXY_POOL_PORT_START", "PROXY_POOL_PORT_START=%d" % (cut + 1))
    lines = env_set_line(lines, "PROXY_POOL_PORT_END", "PROXY_POOL_PORT_END=%d" % end)
    lines = env_set_line(lines, "AUTO_START", "AUTO_START=false")
    try:
        env_check_syntax(lines)
    except ValueError as error:
        die("生成的 TARGET .env 有语法错误（%s；来自 SOURCE 或 TARGET 原来的 .env），先修正" % error)
    values = env_values(lines)
    if values.get("PROXY_POOL_URL") != url:
        die("生成的 TARGET .env 里的 PROXY_POOL_URL 读回来与 SOURCE 不同（内容不显示）")
    env_write_lines(out_env, lines)
    with open(final_auto_out, "w", encoding="utf-8") as handle:
        handle.write((final_auto or "") + "\n")
    differ = sorted(k for k in CONFIG_KEYS if env_values(tgt_lines).get(k) != values.get(k))
    secret = {"PROXY_API_KEY", "PROXY", "PROXY_POOL_URL", "ADMIN_PASSWORD"}
    info("TARGET .env 已生成（方式=%s）；与 TARGET 原 .env 不同的键：%s" % (
        "复制 SOURCE、保留 TARGET 本机项" if mode != "keep" else "保留 TARGET、只改 IP 池",
        ", ".join(k + ("(机密)" if k in secret else "") for k in differ) or "无"))
    tv = env_values(tgt_lines)
    if not tv.get("PROXY_API_KEY"):
        warn("TARGET 没有设置 PROXY_API_KEY（用默认密钥）；对外提供服务前请在 TARGET 管理页设置")


def _registry_subset(name, data, ids):
    if data is None:
        return None
    if name == ".disable-reasons.json":
        return {k: v for k, v in data.items() if k in ids}
    accounts = data.get("accounts") or {}
    return {k: v for k, v in accounts.items() if k in ids}


def merge_registries(src_dir, tgt_dir, out_dir, ids, skip_absent_onboarding=True):
    """把 src_dir 里迁走账户的登记合并进 tgt_dir 的同名文件，写到 out_dir。返回写出的文件名。"""
    written = []
    os.makedirs(out_dir, exist_ok=True)
    for name in REGISTRIES:
        try:
            src = load_json(os.path.join(src_dir, name), None)
        except ValueError:
            warn("%s 读不出来，跳过" % name)
            continue
        subset = _registry_subset(name, src, ids)
        tgt_path = os.path.join(tgt_dir, name)
        try:
            tgt = load_json(tgt_path, None)
        except ValueError:
            die("目标的 %s 读不出来（损坏），先处理这个文件" % name)
        extra = {}
        if name == ".onboarding.json" and src:
            for field in ("explicit", "reauth"):
                part = {k: v for k, v in (src.get(field) or {}).items() if k in ids}
                if part:
                    extra[field] = part
        stale = 0
        if tgt is not None:
            if name == ".disable-reasons.json":
                stale = len([k for k in tgt if k in ids])
            else:
                stale = len([k for k in (tgt.get("accounts") or {}) if k in ids])
                for field in ("explicit", "reauth"):
                    stale += len([k for k in (tgt.get(field) or {}) if k in ids])
        if not subset and not extra and not stale:
            continue
        if name == ".onboarding.json" and tgt is None and skip_absent_onboarding:
            continue  # 没有处理记录文件时程序把载入的账户全部记为基线，不再验证
        if name == ".disable-reasons.json":
            merged = {k: v for k, v in (tgt or {}).items() if k not in ids}
            merged.update(subset or {})
        else:
            merged = dict(tgt) if tgt is not None else {k: v for k, v in (src or {}).items() if k not in ("accounts", "explicit", "reauth")}
            accounts = {k: v for k, v in (merged.get("accounts") or {}).items() if k not in ids}
            accounts.update(subset or {})
            merged["accounts"] = accounts
            for field in ("explicit", "reauth"):
                if field in merged or field in extra:
                    values = {k: v for k, v in (merged.get(field) or {}).items() if k not in ids}
                    values.update(extra.get(field) or {})
                    merged[field] = values
        save_json(os.path.join(out_dir, name), merged, indent=2)
        written.append("%s(%d)" % (name, len(subset or {})))
    return written


def cmd_mergereg(src_dir, tgt_dir, out_dir):
    ids = set(read_ids(rpath("moved.tsv")))
    written = merge_registries(src_dir, tgt_dir, out_dir, ids)
    info("账户登记表合并：%s" % ("，".join(written) or "迁走的账户没有登记记录"))


def cmd_mergecat(src_index, tgt_index, out_dir, blobs_src):
    """模型目录缓存：把迁走账户的 index 条目合并进 TARGET 的 index，列出要带过去的 blob。"""
    ids = set(read_ids(rpath("moved.tsv")))
    try:
        src = load_json(src_index, None)
        tgt = load_json(tgt_index, None)
    except ValueError:
        warn("模型目录缓存 index 读不出来，跳过（TARGET 启动后会自己同步目录）")
        return
    if not src or src.get("version") != 1:
        info("SOURCE 没有可用的模型目录缓存，跳过")
        return
    if tgt is not None and tgt.get("version") != 1:
        warn("TARGET 的模型目录缓存版本不同，跳过")
        return
    entries = {k: v for k, v in (src.get("accounts") or {}).items() if k in ids}
    if not entries and not any(k in ids for k in ((tgt or {}).get("accounts") or {})):
        return
    merged = dict(tgt) if tgt is not None else {"version": 1, "saved_at": now_rfc3339(), "accounts": {}}
    if tgt is None and src.get("auth_records"):
        merged["auth_records"] = src["auth_records"]
    accounts = {k: v for k, v in (merged.get("accounts") or {}).items() if k not in ids}
    keys = set()
    for account_id, entry in entries.items():
        for field in ("p", "b"):
            if entry.get(field):
                keys.add(entry[field])
    present = set(k for k in keys if os.path.exists(os.path.join(blobs_src, k + ".json")))
    for account_id, entry in entries.items():
        if all((not entry.get(f)) or entry[f] in present for f in ("p", "b")):
            accounts[account_id] = entry
    merged["accounts"] = accounts
    os.makedirs(os.path.join(out_dir, "blobs"), exist_ok=True)
    save_json(os.path.join(out_dir, "index.json"), merged)
    with open(os.path.join(out_dir, "blobs.list"), "w", encoding="utf-8") as handle:
        for key in sorted(present):
            handle.write(key + ".json\n")
    info("模型目录缓存：带过去 %d 个账户的目录，%d 个 blob" % (len([a for a in entries if a in accounts]), len(present)))


def cmd_tprobe(out_path, pool_endpoint):
    """解析 TARGET 探测输出（stdin）：账户代理只在内存里解析，不落盘、不打印。"""
    pool_host = endpoint_host(pool_endpoint)
    data = {"accounts": [], "own_proxy": 0, "own_pool_ports": [], "kv": {}, "proxy_pool_port": None,
            "ROOT": [], "BADROOT": [], "ROOTACCOUNT": [], "STAGING": []}
    for line in read_stdin_text().splitlines():
        if line.startswith("ACC\t"):
            data["accounts"].append(line.split("\t", 2)[2])
        elif line.startswith("PROXYJSON\t"):
            _, _, b64 = line.split("\t", 2)
            try:
                proxy = (json.loads(base64.b64decode(b64).decode("utf-8")).get("proxy") or "").strip()
            except (ValueError, AttributeError):
                proxy = ""
            if proxy:
                data["own_proxy"] += 1
                port = own_pool_port(proxy, pool_host)
                if port is not None:
                    data["own_pool_ports"].append(port)
        elif line.startswith("PROXYVAL\t"):
            proxy = line.split("\t", 1)[1].strip()
            if proxy:
                data["proxy_pool_port"] = own_pool_port(proxy, pool_host)
                data["kv"]["PROXY_SET"] = "1"
        elif "=" in line and not line.startswith(("ACC", "PROXY")):
            key, value = line.split("=", 1)
            key, value = key.strip(), value.strip()
            if key in ("ROOT", "BADROOT", "ROOTACCOUNT", "STAGING"):
                data[key].append(value)
            else:
                data["kv"][key] = value
    save_json(out_path, data)


# ---------------------------------------------------------------- 校验 TARGET

def cmd_verifytarget(status_path, accounts_path, phase):
    """phase=pre（生成服务启动前）或 post（启动后）。TARGET 的 /api/config 从 stdin 读入，只做比较、不保存。"""
    plan = load_json(rpath("plan.json"))
    src = load_json(rpath("src.json"))
    cut, end = plan["cut"], plan["port_end"]
    tstatus = load_json(status_path)
    problems = []
    tcfg = None
    if phase == "pre":
        try:
            tcfg = json.loads(read_stdin_text())
        except ValueError:
            problems.append("读不到 TARGET 的 /api/config")
    if tcfg is not None:
        scfg = api_ok("GET", "/api/config")
        tp, sp = tcfg.get("proxy_pool") or {}, scfg.get("proxy_pool") or {}
        if tp.get("mode") != "static" or tp.get("mode") != sp.get("mode"):
            problems.append("TARGET 的 IP 池模式是 %s" % tp.get("mode"))
        if (tp.get("url") or "") != (sp.get("url") or "") or not tp.get("url"):
            problems.append("TARGET 的 PROXY_POOL_URL 与 SOURCE 不同（内容不显示）")
        if (tp.get("port_start"), tp.get("port_end")) != (cut + 1, end):
            problems.append("TARGET 配置的端口段是 %s-%s，应为 %d-%d" % (tp.get("port_start"), tp.get("port_end"), cut + 1, end))
        if tcfg.get("proxy_pool_fixed") is not True:
            problems.append("TARGET 没有开固定分配")
        if tcfg.get("proxy_pool_fixed_auto_replace") != scfg.get("proxy_pool_fixed_auto_replace"):
            problems.append("TARGET 的自动换坏 IP 上限 %s 与 SOURCE %s 不同" % (tcfg.get("proxy_pool_fixed_auto_replace"), scfg.get("proxy_pool_fixed_auto_replace")))
        if (sp.get("port_start"), sp.get("port_end")) != (plan["port_start"], cut):
            problems.append("SOURCE 配置的端口段是 %s-%s，应为 %d-%d" % (sp.get("port_start"), sp.get("port_end"), plan["port_start"], cut))
    pp = (tstatus or {}).get("proxy_pool") or {}
    fx = pp.get("fixed") or {}
    soft = []
    if pp.get("mode") == "static" and not fx:
        soft.append("TARGET 的固定分配状态还没出来")
    elif pp.get("mode") != "static" or fx.get("mode") != "static":
        problems.append("TARGET 运行中的 IP 池不是静态固定分配（mode=%s fixed=%s）" % (pp.get("mode"), fx.get("mode")))
    if (pp.get("port_start"), pp.get("port_end")) != (cut + 1, end):
        problems.append("TARGET 运行中的端口段是 %s-%s，应为 %d-%d" % (pp.get("port_start"), pp.get("port_end"), cut + 1, end))
    if pp.get("endpoint") != src.get("endpoint"):
        problems.append("TARGET 的代理主机 %s 与 SOURCE %s 不同" % (pp.get("endpoint"), src.get("endpoint")))
    if fx.get("unassigned"):
        soft.append("TARGET 还有 %s 个账户没分到固定端口" % fx.get("unassigned"))
    taccounts = load_accounts(accounts_path, endpoint_host(pp.get("endpoint")))
    by_id = {a["id"]: a for a in taccounts}
    wrong, missing, own = [], [], []
    for account_id, port in plan["moved"].items():
        account = by_id.get(account_id)
        if account is None:
            missing.append(account_id)
        elif account["own"]:
            own.append(account_id)
        elif account["port"] != port:
            wrong.append("%s(%s→%s)" % (account_id, port, account["port"] or "无"))
    if missing:
        soft.append("TARGET 没有载入 %d 个迁过去的账户（例如 %s）" % (len(missing), ", ".join(missing[:3])))
    if own:
        problems.append("TARGET 上 %d 个迁过去的账户带了自己的代理（例如 %s）" % (len(own), ", ".join(own[:3])))
    if wrong:
        problems.append("TARGET 上 %d 个账户的端口与 SOURCE 不同：%s" % (len(wrong), ", ".join(wrong[:10])))
    others = [a for a in taccounts if a["id"] not in plan["moved"]]
    bad_others = [a["id"] for a in others if a["own"] and a.get("own_pool_port") is not None and plan["port_start"] <= a["own_pool_port"] <= cut]
    if bad_others:
        problems.append("TARGET 原有账户自己的代理指向 SOURCE 段端口：%s" % ", ".join(bad_others[:5]))
    off_range = [a["id"] for a in others if not a["own"] and not (cut < a["port"] <= end)]
    if off_range:
        problems.append("TARGET 原有账户没有分到 TARGET 段端口：%s" % ", ".join(off_range[:5]))
    saccounts = (api_ok("GET", "/api/accounts", timeout=180) or {}).get("accounts") or []
    both = sorted(set(a["id"] for a in taccounts) & set(a.get("id") for a in saccounts))
    if both:
        problems.append("有 %d 个账户同时在 SOURCE 与 TARGET 号池（例如 %s）" % (len(both), ", ".join(both[:3])))
    sstatus = api_ok("GET", "/api/status")
    spp = sstatus.get("proxy_pool") or {}
    if not (spp.get("port_end") == cut and spp.get("port_start") == plan["port_start"]):
        problems.append("SOURCE 运行中的端口段是 %s-%s，与 TARGET 段可能重叠" % (spp.get("port_start"), spp.get("port_end")))
    for item in spp.get("assignments") or []:
        slot = str(item.get("slot") or "")
        if slot.isdigit() and cut < int(slot) <= end:
            problems.append("SOURCE 上仍有浏览器占用 TARGET 段端口 %s" % slot)
            break
    say("TARGET：账户 %d 个（迁过去 %d 个，原有 %d 个），端口段 %s-%s，状态 %s" % (
        len(taccounts), len(plan["moved"]) - len(missing), len(others), pp.get("port_start"), pp.get("port_end"),
        (tstatus or {}).get("state")))
    if problems or soft:
        final = os.environ.get("SM_FINAL") == "1"
        for problem in problems + (soft if (final or problems) else []):
            print("[不通过] " + problem, file=sys.stderr)
        if not problems and not final:
            say("  还在载入：" + "；".join(soft))
        sys.exit(5 if problems else 6)
    info("校验通过：%d 个迁过去的账户在 TARGET 上的端口与在 SOURCE 上完全相同；两边端口段不重叠；没有账户同时在两边" % len(plan["moved"]))


# ---------------------------------------------------------------- 回滚

def cmd_rollbackfixed(current_path, snapshot_path, target_fixed_path, out_path, use_target):
    plan = load_json(rpath("plan.json"))
    start, end, cut = plan["port_start"], plan["port_end"], plan["cut"]
    current = load_json(current_path)
    snapshot = load_json(snapshot_path)
    target = load_json(target_fixed_path, None) if use_target == "1" and target_fixed_path != "-" else None
    if not current or current.get("version") != 1:
        current = {"version": 1, "since": snapshot.get("since"), "accounts": {}}
    accounts = dict(current.get("accounts") or {})
    excluded = dict(current.get("excluded") or {})
    restored = from_target = 0
    tentries = (target or {}).get("accounts") or {}
    moved = set(plan["moved"])
    for account_id, entry in (snapshot.get("accounts") or {}).items():
        if not (cut < int(entry.get("port") or 0) <= end):
            continue
        chosen = entry
        t = tentries.get(account_id)
        if account_id in moved and t and cut < int(t.get("port") or 0) <= end:
            if t.get("port") != entry.get("port"):
                from_target += 1
            chosen = t
        accounts[account_id] = chosen
        restored += 1
    for key, at in (snapshot.get("excluded") or {}).items():
        if str(key).isdigit() and cut < int(key) <= end:
            excluded[str(int(key))] = at
    for key, at in ((target or {}).get("excluded") or {}).items():
        if str(key).isdigit() and cut < int(key) <= end:
            excluded[str(int(key))] = at
    current["accounts"] = accounts
    if excluded:
        current["excluded"] = excluded
    current["port_start"], current["port_end"] = start, end
    current["saved_at"] = now_rfc3339()
    current["version"] = 1
    save_json(out_path, current, indent=2)
    with open(rpath("rollback-ports.tsv"), "w", encoding="utf-8") as handle:
        for account_id in sorted(moved):
            entry = accounts.get(account_id)
            if entry:
                handle.write("%s\t%d\n" % (account_id, entry["port"]))
    info("SOURCE 固定分配表已恢复：%d 条恢复到 %d-%d 段（其中 %d 个账户在 TARGET 上被自动换过 IP，按 TARGET 最后的端口恢复），端口段 %d-%d" % (
        restored, cut + 1, end, from_target, start, end))


def cmd_mergeback(snap_dir, pulled_dir, primary, out_dir):
    """回滚：把迁走账户的登记合并回 SOURCE 的登记表（SOURCE 已停止）。TARGET 运行过时用它的登记（更新），
    处理记录（.onboarding.json）总是用快照（一次性的结果）。"""
    ids = set(read_ids(rpath("moved.tsv")))
    chosen = os.path.join(RUN, "rb", "reg-src")
    if os.path.isdir(chosen):
        shutil.rmtree(chosen)
    os.makedirs(chosen)
    for name in REGISTRIES:
        source = os.path.join(snap_dir, name)
        if pulled_dir != "-" and name != ".onboarding.json" and os.path.exists(os.path.join(pulled_dir, name)):
            source = os.path.join(pulled_dir, name)
        if os.path.exists(source):
            shutil.copy2(source, os.path.join(chosen, name))
    written = merge_registries(chosen, primary, out_dir, ids, skip_absent_onboarding=True)
    info("SOURCE 登记表合并回：%s" % ("，".join(written) or "无"))


def cmd_verifyrestored(wait):
    plan = load_json(rpath("plan.json"))
    expected = {}
    with open(rpath("rollback-ports.tsv"), encoding="utf-8") as handle:
        for line in handle:
            account_id, port = line.rstrip("\n").split("\t")
            expected[account_id] = int(port)
    deadline = time.time() + int(wait)
    while True:
        status_code, status = api("GET", "/api/status")
        problems = []
        if status_code != 200:
            problems.append("SOURCE 管理接口还没就绪")
        else:
            pp = status.get("proxy_pool") or {}
            if (pp.get("port_start"), pp.get("port_end")) != (plan["port_start"], plan["port_end"]):
                problems.append("SOURCE 端口段 %s-%s" % (pp.get("port_start"), pp.get("port_end")))
            code, payload = api("GET", "/api/accounts", timeout=180)
            accounts = {a["id"]: a for a in sanitize_accounts(payload, endpoint_host(pp.get("endpoint")))} if code == 200 else {}
            missing = [i for i in expected if i not in accounts]
            wrong = [i for i, p in expected.items() if i in accounts and accounts[i]["port"] != p]
            if missing:
                problems.append("还有 %d 个账户没载入（例如 %s）" % (len(missing), ", ".join(missing[:3])))
            if wrong:
                problems.append("%d 个账户端口不对（例如 %s）" % (len(wrong), ", ".join(wrong[:3])))
        if not problems:
            info("SOURCE 已恢复：端口段 %d-%d，%d 个账户回到原来的端口" % (plan["port_start"], plan["port_end"], len(expected)))
            return
        if time.time() > deadline:
            die("SOURCE 恢复后的检查没通过：" + "；".join(problems))
        time.sleep(5)


# ---------------------------------------------------------------- 状态

def cmd_status(tstatus_path, taccounts_path):
    plan = load_json(rpath("plan.json"), None) if RUN else None
    code, status = api("GET", "/api/status")
    if code != 200:
        say("SOURCE：管理接口无响应（%s）" % err_text(status))
        saccounts = []
        spp = {}
    else:
        spp = status.get("proxy_pool") or {}
        saccounts = sanitize_accounts(api_ok("GET", "/api/accounts", timeout=180), endpoint_host(spp.get("endpoint")))
        summarize("SOURCE", status, saccounts)
    tstatus = load_json(tstatus_path, None) if tstatus_path != "-" else None
    taccounts = []
    if tstatus:
        tpp = tstatus.get("proxy_pool") or {}
        taccounts = load_accounts(taccounts_path, endpoint_host(tpp.get("endpoint")))
        summarize("TARGET", tstatus, taccounts)
    else:
        say("TARGET：未运行或管理接口无响应")
    say("")
    say("检查：")
    both = sorted(set(a["id"] for a in saccounts) & set(a["id"] for a in taccounts))
    say("  同时在两边号池的账户：%d %s" % (len(both), "OK" if not both else "（例如 %s）" % ", ".join(both[:3])))
    if tstatus:
        tpp = tstatus.get("proxy_pool") or {}
        a, b = (spp.get("port_start") or 0, spp.get("port_end") or 0), (tpp.get("port_start") or 0, tpp.get("port_end") or 0)
        overlap = a[0] and b[0] and not (a[1] < b[0] or b[1] < a[0])
        say("  端口段：SOURCE %s-%s，TARGET %s-%s %s" % (a[0], a[1], b[0], b[1], "重叠！" if overlap else "OK（不重叠）"))
        if spp.get("endpoint") != tpp.get("endpoint"):
            say("  代理主机不同：SOURCE %s，TARGET %s" % (spp.get("endpoint"), tpp.get("endpoint")))
    if plan and plan.get("moved"):
        tby = {a["id"]: a for a in taccounts}
        sby = {a["id"]: a for a in saccounts}
        on_t = sum(1 for i in plan["moved"] if i in tby)
        right = sum(1 for i, p in plan["moved"].items() if i in tby and tby[i]["port"] == p)
        on_s = sum(1 for i in plan["moved"] if i in sby)
        say("  本次迁移名单 %d 个：在 TARGET %d 个（端口不变 %d 个），在 SOURCE %d 个" % (len(plan["moved"]), on_t, right, on_s))
        cut, end = plan["cut"], plan["port_end"]
        stray = [a["id"] for a in saccounts if cut < a["port"] <= end]
        holders = [x for x in spp.get("assignments") or [] if str(x.get("slot") or "").isdigit() and cut < int(x["slot"]) <= end]
        say("  SOURCE 使用 TARGET 段端口的账户/浏览器：%d/%d %s" % (len(stray), len(holders), "OK" if not stray and not holders else "！"))


def summarize(name, status, accounts):
    pp = status.get("proxy_pool") or {}
    fx = pp.get("fixed") or {}
    say("")
    say("%s：生成服务 %s，版本 %s" % (name, status.get("state"), status.get("version") or "?"))
    say("  IP 池：模式=%s 主机=%s 端口段=%s-%s 固定分配=%s 每端口=%s-%s 未分配=%s 不在号池记录=%s 暂停端口=%s 浏览器租约=%s" % (
        pp.get("mode") or "off", pp.get("endpoint") or "-", pp.get("port_start"), pp.get("port_end"), fx.get("mode") or "关",
        fx.get("min_per_port"), fx.get("max_per_port"), fx.get("unassigned") or 0, fx.get("stray") or 0,
        fx.get("paused_ports") or 0, pp.get("leases")))
    table = collections.OrderedDict()
    for a in accounts:
        row = table.setdefault(a["pool"], collections.Counter())
        row["all"] += 1
        if a["state"] in USABLE:
            row["ok"] += 1
    say("  账户：" + "，".join("%s 可用 %d/%d" % (p, table[p]["ok"], table[p]["all"]) for p in sorted(table)) +
        "；自己代理 %d 个" % sum(1 for a in accounts if a["own"]))


def field_text(value):
    if isinstance(value, list):
        return " ".join(str(v) for v in value)
    if isinstance(value, bool):
        return "1" if value else "0"
    if value is None:
        return ""
    return str(value)


def cmd_ensurerunning(wait):
    """SOURCE 生成服务不是 RUNNING 时启动它，等到 RUNNING。"""
    code, status = api("GET", "/api/status")
    if code == 200 and status.get("state") == "RUNNING":
        info("SOURCE 生成服务已是 RUNNING")
        return
    deadline = time.time() + int(wait)
    if code == 200 and status.get("state") not in ("STOPPED", "FAILED", "ERROR"):
        info("SOURCE 生成服务正在启动（%s），等它进入 RUNNING" % status.get("state"))
        code, out = 200, None
    else:
        code, out = api("POST", "/api/control/start", {}, timeout=max(30, int(wait)))
    if code == 0:
        warn("启动生成服务的请求没有在 %s 秒内返回，继续等它的状态" % wait)
        deadline = time.time() + 120
    elif code != 200:
        die("启动 SOURCE 生成服务失败：HTTP %s %s" % (code, err_text(out)))
    while time.time() < deadline:
        code, status = api("GET", "/api/status")
        if code == 200 and status.get("state") == "RUNNING":
            info("SOURCE 生成服务已启动（RUNNING）")
            return
        time.sleep(3)
    die("等待 SOURCE 生成服务进入 RUNNING 超时")


def main():
    if len(sys.argv) < 2:
        die("缺少子命令")
    command, args = sys.argv[1], sys.argv[2:]
    handlers = {
        "srcscan": lambda: cmd_srcscan(bool(args) and args[0] == "quiet"),
        "select": lambda: cmd_select(args[0]),
        "saveplan": lambda: cmd_saveplan(),
        "proxyconf": lambda: cmd_proxyconf(args[0]),
        "ipcmp": lambda: cmd_ipcmp(args[0], args[1], args[2]),
        "putconfig": lambda: cmd_putconfig(args),
        "reappend": lambda: reappend_nonconfig(args[0]),
        "snapcheck": lambda: cmd_snapcheck(args[0], args[1]),
        "locate": lambda: cmd_locate(args[0]),
        "bulkdelete": lambda: cmd_bulkdelete(args[0]),
        "srcgate": lambda: cmd_srcgate(args[0], args[1], args[2]),
        "preshrink": lambda: cmd_preshrink(args[0], args[1], args[2]),
        "seedfixed": lambda: cmd_seedfixed(args[0], args[1]),
        "buildenv": lambda: cmd_buildenv(args[0], args[1], args[2], args[3]),
        "mergereg": lambda: cmd_mergereg(args[0], args[1], args[2]),
        "mergecat": lambda: cmd_mergecat(args[0], args[1], args[2], args[3]),
        "tprobe": lambda: cmd_tprobe(args[0], args[1]),
        "verifytarget": lambda: cmd_verifytarget(args[0], args[1], args[2]),
        "rollbackfixed": lambda: cmd_rollbackfixed(args[0], args[1], args[2], args[3], args[4]),
        "mergeback": lambda: cmd_mergeback(args[0], args[1], args[2], args[3]),
        "envmerge": lambda: env_merge(args[0]),
        "envrestore": lambda: cmd_envrestore(args[0], args[1]),
        "envcheck": lambda: cmd_envcheck(args[0], args[1] if len(args) > 1 else "apply"),
        "srcroots": lambda: print("\n".join(src_roots(args[0] if args else (load_json(rpath("src.json")) or {}).get("auth_states")))),
        "verifyrestored": lambda: cmd_verifyrestored(args[0]),
        "status": lambda: cmd_status(args[0], args[1]),
        "sanitize": lambda: cmd_sanitize(args[0], args[1]),
        "envget": lambda: print(env_values(env_read_lines(args[0])).get(args[1], "")),
        "envline": lambda: print(env_last_line(env_read_lines(args[0]), args[1]) or ""),
        "envset": lambda: env_write_lines(args[0], env_set_line(env_read_lines(args[0]), args[1], args[2] if len(args) > 2 and args[2] != "-" else None)),
        "srcfield": lambda: print(field_text((load_json(rpath("src.json")) or {}).get(args[0], ""))),
        "planfield": lambda: print(field_text((load_json(rpath("plan.json")) or {}).get(args[0], ""))),
        "pportcheck": lambda: cmd_portcheck(args[0]),
        "ensurerunning": lambda: cmd_ensurerunning(args[0]),
    }
    if command not in handlers:
        die("未知子命令 " + command)
    handlers[command]()


def cmd_portcheck(wait):
    """在 SOURCE 上运行一次“检查全部端口”（只读：每个端口经代理访问一次出口 IP 服务），等它结束。"""
    code, out = api("POST", "/api/proxy/pool/check", {}, timeout=60)
    if code not in (200, 202):
        die("开始检查全部端口失败：HTTP %s %s" % (code, err_text(out)))
    info("SOURCE 正在检查全部端口（每个端口经代理访问一次出口 IP 服务，最长约 5 分钟）……")
    deadline = time.time() + int(wait)
    time.sleep(3)
    while True:
        status = api_ok("GET", "/api/status")
        check = (status.get("proxy_pool") or {}).get("check") or {}
        if check and not check.get("running"):
            info("检查完成：%s/%s 个端口拿到 IP %s 个，不同 IP %s 个，IP 相同的端口组 %d 组，失败 %d 个" % (
                check.get("done"), check.get("total"), check.get("ok"), check.get("distinct_ips"),
                len(check.get("duplicates") or []), len(check.get("failed") or [])))
            return
        if time.time() > deadline:
            die("检查全部端口超时")
        time.sleep(5)


if __name__ == "__main__":
    main()
