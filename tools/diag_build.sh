#!/usr/bin/env bash
# AIStudio2API 一键诊断“Build 通道在本机还用不用得上”：本机启用了 Build 通道没有、最近走 Build 的请求怎样、Build 上的失败是不是几乎都是
# 官网停用代理生成（PROXY_GENERATION_DISABLED）、运行日志里最近是不是全局暂停。本服务的 Build 通道是 Build 应用代理（ProxyStreamedCall、
# ProxyUnaryCall，见 docs/build.md）：官网停用代理生成时服务自动暂停 Build、当次请求改走 Playground，10 分钟内 3 个账号遇到即全局暂停，
# 之后约每 30 分钟放一个请求去 Build 试探（internal/app/build_pause.go）。原项目（上游 Mag1cFall/AIStudio2API）v0.3.17 适配的
# “Build 新协议”是 Build 页面右侧的写代码助手（模型名带 -build，AppletGenerationService/StreamRunAgentTask），本服务没有这类模型，
# 与这个脚本无关。现在是否全局暂停以 bash tools/diag_start.sh 状态段的“Build 通道：…”（GET /api/status 的 build_channel）为准，
# 这里只按日志推断。依次输出：
#   1. 配置：.env 里与通道有关的 4 项（UPSTREAM_CHANNELS、STREAM_PLAYGROUND_MODELS、WAA_BACKEND、AISTUDIO_AUTH_STATES）与运行中进程环境里的
#      同名项（与服务一致，非空的进程环境变量优先于 .env），最后写生效的上游通道、是否启用了 Build 通道；.env 读不到（服务写成 0600）
#      而进程环境里也没有 UPSTREAM_CHANNELS 时写“无法判断”，进程环境读不到时注明可能另有覆盖；UPSTREAM_CHANNELS 写了服务不接受的值
#      （空、playground 与 build 以外的值、重复，服务启动或重建生成服务时报错）时写明，不按默认值下结论
#   2. 用量账本 runtime/requests.db 最近 DAYS 天：请求数与按最终通道的分布；最终走 Build 的请求按结果/状态码、失败原文（最多 5 种）；
#      Build 上失败的尝试（含最终失败的那次）次数与涉及的账户数、其中之后在 Playground 完成的请求数、最终错误带 PROXY_GENERATION_DISABLED
#      的请求数，这些尝试按原因（PROXY_GENERATION_DISABLED、429/额度/冷却、403/权限/验证、上游 5xx、超时、协议/流中断、其他）、
#      原文（最多 5 种）与按天；账本最新一条的时间
#   3. 运行日志 logs/aistudio2api.log 与 .1：Build 的暂停（该账号 / 全部账号）、恢复、试探与当次改走 Playground 各几行，最近 5 次暂停、
#      恢复与服务启动（本机时间、来源），以及按日志推断的日志末尾时的状态（全局暂停、只剩试探、启动后已清零、已恢复、个别账号暂停）
#   4. 模型目录缓存 runtime/model-catalogs/：目录缓存里有记录的号池账户数、同步过 Build 目录与 Build 目录非空的账户数；号池引用的
#      Playground 目录里带被迁移标记 [null,null,1,2]（gemini-4 行的 field 79）的有几份、多少账户共用（与 Build 无关，细节见
#      tools/diag_403.sh 第 9 段）
# 只读：不发网络请求，不改任何配置、记录与账户；账本以只读方式打开（只读打开失败、或有 -wal 而没有 -shm 时复制到临时目录再读，程序目录
# 不动），边读边统计；运行日志逐行读、只解析含 Build 的行与服务启动的行；目录缓存只读。临时文件放在 mktemp -d 建的目录里，退出时删除
# （建不了时直接退出）。不输出密码、代理凭据、IP（IPv4 与 IPv6）、API key 与令牌，邮箱打码；进程环境只取上面 4 项的非空值，其他变量
# 一概不读出。
#
# 用法（放在程序目录的 tools/ 下运行，或用 APP 指定程序目录）：
#   bash tools/diag_build.sh                     统计最近 7 天
#   DAYS=14 bash tools/diag_build.sh             账本回看的天数（默认 7；账本只保留约 90 天，超过时照常查，最多只有约 90 天的记录）
#   APP=/path/to/app bash tools/diag_build.sh    指定程序目录（含 start.sh、.env、logs/、runtime/；APP_DIR 同样可用；默认为脚本所在的
#                                                程序目录，找不到时为 /www/wwwroot/Chat2API/build）
#   PYTHON=python3.11 bash tools/diag_build.sh   指定 Python（3.7 及以上）
# 服务由别的用户（如 root）运行时，用 root 或运行服务的用户执行本脚本才读得到它的 .env（0600）、账本与模型目录缓存（只有属主能读）
# 和进程环境（看有没有覆盖 .env）；运行日志一般谁都能读，umask 为 027、077 时 logs/、runtime/ 目录别的用户也进不去。读不到时各段
# 写明（与“不存在”分开写），第 1 段不下结论。脚本只读文件，跑它不需要重启服务；服务刚启动、重启或重建生成服务后暂停状态从头判定，
# 第 3 段要等有请求经过 Build 之后才看得出来。
set -u
script_dir="$(cd "$(dirname "$0")" 2>/dev/null && pwd)"
APP="${APP:-${APP_DIR:-}}"
if [ -z "$APP" ]; then
  # 与其他 diag_*.sh 一样按 start.sh（或程序本身）认程序目录，另要求有 .env 或 .admin-token：别的项目目录（如 new-api 的 docker-compose
  # 目录）里常有 .env，不能只看它
  for candidate in "$script_dir/.." "$script_dir" "$PWD" /www/wwwroot/Chat2API/build; do
    if { [ -f "$candidate/start.sh" ] || [ -f "$candidate/aistudio2api" ]; } &&
      { [ -f "$candidate/.env" ] || [ -f "$candidate/.admin-token" ]; }; then
      APP="$(cd "$candidate" && pwd)"
      break
    fi
  done
fi
APP="${APP:-/www/wwwroot/Chat2API/build}"
DAYS="${DAYS:-7}"
PYTHON="${PYTHON:-python3}"
# 只认正整数：空、带非数字的与全是 0 的（0、00）都不认
case "$DAYS" in "" | *[!0-9]*) echo "DAYS 必须是正整数"; exit 1 ;; esac
case "$DAYS" in *[1-9]*) ;; *) echo "DAYS 必须是正整数"; exit 1 ;; esac
command -v "$PYTHON" >/dev/null 2>&1 || { echo "找不到 Python（$PYTHON）：apt install -y python3，或用 PYTHON=python3.11 指定"; exit 1; }
cd "$APP" 2>/dev/null || { echo "找不到程序目录 $APP（用 APP=/path/to/app 指定）"; exit 1; }
APP="$(pwd)"

# 运行中的服务进程的环境：与服务一致，非空的进程环境变量优先于 .env（internal/config/config.go 的 Load：os.LookupEnv 有值且去掉空白后
# 不为空才覆盖）。按进程名 aistudio2api 找、工作目录是这个程序目录的进程（与 start.sh 的 pid_by_path 相同）；读不到工作目录（别的用户
# 的进程）时按命令行里的程序路径认（start.sh 以绝对路径启动程序，命令行谁都能读）。只取下面 4 个键的非空值，其他变量一概不读出；
# 别的用户（如 root）启动的进程，环境只有 root 读得到，读不到时写明。按行传给下面的 Python：pid=<PID> <键>=<值>，或一行说明
PROC_KEYS='UPSTREAM_CHANNELS|STREAM_PLAYGROUND_MODELS|WAA_BACKEND|AISTUDIO_AUTH_STATES'
app_real="$(pwd -P)"
PROC_ENV=""
for p in $(pgrep -x aistudio2api 2>/dev/null); do
  d="$(readlink "/proc/$p/cwd" 2>/dev/null)"
  if [ -z "$d" ]; then
    exe="$({ tr '\0' '\n' < "/proc/$p/cmdline" | head -n 1; } 2>/dev/null)"
    case "$exe" in
      /*) d="${exe%/*}" ;;
      *)
        # 进程已经退出的不算；还在的认不出属于哪个程序目录
        [ -e "/proc/$p" ] || continue
        PROC_ENV="${PROC_ENV}pid=$p 的工作目录读不到，认不出是不是这个程序目录的进程（换 root 执行才能看）
"
        continue
        ;;
    esac
  fi
  [ "$(readlink -f "$d" 2>/dev/null)" = "$app_real" ] || continue
  if [ -r "/proc/$p/environ" ]; then
    # LC_ALL=C 与 -a：别的变量里有非 UTF-8 字节时 grep 不把整段当二进制
    PROC_ENV="$PROC_ENV$({ tr '\0' '\n' < "/proc/$p/environ"; } 2>/dev/null | LC_ALL=C grep -a -E "^($PROC_KEYS)=.*[^[:space:]]" |
      sed "s/^/pid=$p /")
"
  else
    PROC_ENV="${PROC_ENV}pid=$p 进程环境读不到（换 root 执行才能看进程环境是否覆盖 .env）
"
  fi
done

# mktemp 失败（TMPDIR 不存在、磁盘已满）时 WORK 为空，临时文件会写到根目录且不会清理：直接退出
WORK="$(mktemp -d)" && [ -n "$WORK" ] && [ -d "$WORK" ] || { echo "无法创建临时目录（检查 TMPDIR 与磁盘空间）"; exit 1; }
trap '[ -n "${WORK:-}" ] && [ -d "$WORK" ] && rm -rf -- "$WORK"' EXIT
APP="$APP" DAYS="$DAYS" PROC_ENV="$PROC_ENV" WORK="$WORK" "$PYTHON" -I - <<'PY'
# 只读：不发网络请求，只读 .env、账本、运行日志与模型目录缓存，输出打码。兼容 Python 3.7（不用 3.8 以后的语法）
import collections
import datetime
import functools
import ipaddress
import json
import os
import re
import shutil
import urllib.parse

try:
    import sqlite3
except ImportError:  # 自己编译、没带 sqlite3 模块的 Python：第 2 段不读账本，其余照常
    sqlite3 = None

APP, WORK = os.environ["APP"], os.environ["WORK"]
DAYS = int(os.environ.get("DAYS") or 7)
# 账本保留约 90 天（internal/requestdb/requestdb.go 的 usageRetention，按服务器本地日整日清理）；DAYS 更大时照常查
RETENTION_DAYS = 90
EMAIL = re.compile(r"([A-Za-z0-9._+-]{1,64})(?:@|%40)([A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,})")
# 依次替换（有先后）：AIza、sk-、ya29 开头的 key 与令牌，Bearer/Basic 凭据；带协议的代理地址（账号密码段到这一段里最后一个 @，密码里
# 可能有 / 或 @，主机一起打码）；host:port:用户名:密码；不带协议的 用户名:密码@；IPv4（可带端口）。凭据与代理的几种写法参照 start.sh 的 redact()
SECRETS = [(re.compile(r"AIza[0-9A-Za-z_\-]{16,}"), "AIza***"), (re.compile(r"\bsk-[A-Za-z0-9_\-]{6,}"), "sk-***"),
           (re.compile(r"ya29\.[0-9A-Za-z_\-.]+"), "ya29.***"),
           (re.compile(r"(?i)\b(bearer\s+)[A-Za-z0-9._~+/=\-]{8,}"), r"\1***"), (re.compile(r"(?i)\b(basic\s+)[A-Za-z0-9+/=]{8,}"), r"\1***"),
           (re.compile(r"([A-Za-z][A-Za-z0-9+.\-]*://)[^\s\"']*@[^/\s\"']*"), r"\1***:***@***"),
           (re.compile(r"\b((?:\d{1,3}\.){3}\d{1,3}|[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+):(\d{2,5}):[^\s:\"']+:[^\s\"']+"), r"\1:\2:***:***"),
           (re.compile(r"(^|[^A-Za-z0-9._%+*-])[A-Za-z0-9._%+-]+:[^\s\"'/][^\s\"']*@"), r"\1***:***@"),
           (re.compile(r"\b(?:\d{1,3}\.){3}\d{1,3}(?::\d+)?\b"), "<IP>")]
# IPv6：方括号里的（可带端口，如网络错误里的 [地址]:端口）与不带方括号、前后不连着字母数字的冒号十六进制串，按 ipaddress 认得出才替换，
# 01:40:18 这类时间、generic::invalid_argument 这类内部标记不动
IPV6 = re.compile(r"\[[0-9A-Za-z:.%_-]+\](?::\d+)?|(?<![0-9A-Za-z_.:])[0-9A-Fa-f]{0,4}(?::[0-9A-Fa-f]{0,4}){2,7}(?![0-9A-Za-z_:])")


def ipv6(match):
    text = match.group(0)
    host = text[1:text.index("]")] if text.startswith("[") else text
    try:
        ipaddress.IPv6Address(host.split("%", 1)[0])  # 去掉 %网卡（Python 3.9 之前不认）
    except ValueError:
        return text
    return "<IP>"


def mask(text):
    text = str(text or "")
    for pattern, repl in SECRETS:
        text = pattern.sub(repl, text)
    text = IPV6.sub(ipv6, text)
    return EMAIL.sub(lambda m: m.group(1)[:2] + "***@***", text)


@functools.lru_cache(maxsize=4096)
def short_text(text, limit):
    text = re.sub(r"\s+", " ", mask(text)).strip()
    return text if len(text) <= limit else text[:limit] + "…"


def short(text, limit=150):
    # 第 2 段每次尝试都要打码一次，几十万次尝试的原文大多相同：同样的原文只算一次
    return short_text(text if isinstance(text, str) else str(text or ""), limit)


print("==================== Build 通道只读检查 %s ====================" % datetime.datetime.now().astimezone().strftime("%F %T %z"))
print("程序目录：%s；统计最近 %d 天%s" % (mask(APP), DAYS, "（账本只保留约 %d 天，最多只有约 %d 天的记录）" % (RETENTION_DAYS, RETENTION_DAYS)
                                     if DAYS > RETENTION_DAYS else ""))

# ---------- 1. 配置 ----------
print("\n== 1. 配置（只列与通道有关的非敏感项）")
WANTED = ("UPSTREAM_CHANNELS", "STREAM_PLAYGROUND_MODELS", "WAA_BACKEND", "AISTUDIO_AUTH_STATES")


def env_value(raw):
    """一个值的写法（internal/config/config.go 的 parseEnvValue；raw 已去掉两端空白）：单引号括起时取到下一个单引号为止；双引号括起时
    只把 \\\\ 与 \\" 当转义、取到下一个没转义的双引号为止；没有引号时去掉“ #”（空格加 #）之后的行内注释与两端空白。
    引号没闭合时服务报错，这里按原样取"""
    if raw[:1] == "'":
        end = raw.find("'", 1)
        if end > 0:
            return raw[1:end]
    elif raw[:1] == '"':
        out, index = [], 1
        while index < len(raw):
            char = raw[index]
            if char == "\\" and raw[index + 1:index + 2] in ("\\", '"'):
                out.append(raw[index + 1])
                index += 2
                continue
            if char == '"':
                return "".join(out)
            out.append(char)
            index += 1
    else:
        end = raw.find(" #")
        if end >= 0:
            return raw[:end].strip()
    return raw


def read_env(path, keys):
    """读 .env 里 keys 这几项，与服务读 .env 的写法一致（internal/config/config.go 的 readEnvFile）：去掉文件开头的 BOM；跳过空行与 # 开头的
    注释行；允许 export 前缀（后面跟空格或制表符），键两边可以有空白；值的写法见 env_value；同一个键写了多行时取最后一行。
    与 tools/diag_403.sh 的 env_entry（Python）同口径，只是两处少见的写法也照服务处理：没有引号的值只在“空格加 #”处断开（制表符加 #
    不算注释），双引号里的 \\\\ 与 \\" 按转义；diag_403.sh 的 bash 版 env_file_value 另外不认 BOM 与等号两边的空白。
    服务读到没有等号的行或没闭合的引号会整个 .env 载入失败（启动时报错），这里只跳过那一行或按原样取值"""
    values = {}
    with open(path, encoding="utf-8-sig", errors="replace") as handle:
        for line in handle:
            line = line.strip()
            if not line or line.startswith("#"):
                continue
            if line.startswith(("export ", "export\t")):
                line = line[len("export"):].strip()
            key, sep, raw = line.partition("=")
            key = key.strip()
            if sep and key in keys:
                values[key] = env_value(raw.strip())
    return values


# .env 不存在时服务同样按默认值（internal/config/config.go 的 readEnvFile）；存在却读不到（服务写 .env 用 0600，见同文件的 atomicWrite，
# 用别的用户执行本脚本时）不知道里面写了什么，各项与结论都不能按默认值说
env, env_unreadable = {}, False
try:
    env = read_env(os.path.join(APP, ".env"), WANTED)
except FileNotFoundError:
    print("  没有 .env（服务同样按默认值）")
except OSError as error:
    env_unreadable = True
    print("  .env 读不到（%s）：用 root 或运行服务的用户执行本脚本才看得到" % type(error).__name__)
for key in WANTED:
    shown = env.get(key)
    if shown is not None:
        shown = mask(shown)
    elif env_unreadable:
        shown = "（.env 读不到，未知）"
    else:
        shown = "（.env 没写，按默认值%s）" % ("：playground,build" if key == "UPSTREAM_CHANNELS" else "：camoufox" if key == "WAA_BACKEND" else "")
    print("  %s=%s" % (key, shown))


def parse_channels(value):
    """与服务的 ParseUpstreamChannels（internal/config/config.go）一致：按逗号拆分，去掉两端空白、转小写，跳过空项"""
    return [c.strip().lower() for c in value.split(",") if c.strip()]


def channel_problem(channels):
    """服务对 UPSTREAM_CHANNELS 的校验（internal/config/config.go 的 validateUpstreamChannels，internal/config/invalid.go 里标为 fatal）：
    不成立时整个配置载入失败（启动或重建生成服务时报错），不回落到默认值。返回不成立的原因，成立时为空"""
    if not channels:
        return "至少要有 playground 或 build"
    seen = set()
    for channel in channels:
        if channel not in ("playground", "build"):
            return "只能包含 playground 与 build"
        if channel in seen:
            return "通道 %s 重复" % channel
        seen.add(channel)
    return ""


# 键没写时按默认值；写了就照写的值拆分，空值同样不回落到默认值（服务以 skipEmpty=false 读这个键）。channel_source 为取值来源，
# 空为默认值
channel_source = ".env" if "UPSTREAM_CHANNELS" in env else ""
channels = parse_channels(env["UPSTREAM_CHANNELS"] if channel_source else "playground,build")
# 运行中进程的环境（上面 bash 部分逐行传入，只有 4 个键的非空值）：与服务一致，覆盖 .env；第 4 段的账户目录同样按它。
# 其余的行是“进程环境读不到”“认不出是不是这个程序目录的进程”的说明：这时没有出现的键也可能被进程环境覆盖
proc_env, proc_unknown = {}, False
proc = os.environ.get("PROC_ENV", "").strip()
if proc:
    print("  运行中进程的环境（覆盖 .env）：")
    for line in proc.splitlines():
        if not line.strip():
            continue
        print("    " + mask(line))
        match = re.match(r"pid=\d+ (%s)=(.*)$" % "|".join(WANTED), line)
        if match:
            proc_env[match.group(1)] = match.group(2)
        else:
            proc_unknown = True
    if "UPSTREAM_CHANNELS" in proc_env:
        channel_source = "进程环境"
        channels = parse_channels(proc_env["UPSTREAM_CHANNELS"])
        print("    （UPSTREAM_CHANNELS 来自进程环境：管理页保存的设置写进 .env，改不了它，要改启动环境）")
else:
    print("  （本机没有找到在这个目录运行的 aistudio2api 进程，或进程环境里没有这几项；管理页保存的设置写在 .env 里）")
problem = channel_problem(channels) if channel_source else ""
if env_unreadable and "UPSTREAM_CHANNELS" not in proc_env:
    print("  → 生效的上游通道：读不到 .env，无法判断（用 root 或运行服务的用户执行本脚本）")
elif problem:
    # 手改 .env 才会出现（管理页只保存服务接受的值）：运行中的服务仍按之前载入的值，下次启动或重建生成服务时整个配置载入失败
    print("  → 生效的上游通道：无法判断，%s的 UPSTREAM_CHANNELS 服务不接受（%s），启动或重建生成服务时报错%s；%s%s" % (
        ".env 里" if channel_source == ".env" else "进程环境里", problem,
        "（运行中的服务仍按之前载入的值）" if channel_source == ".env" else "",
        "按 .env 改正" if channel_source == ".env" else "改启动环境",
        "（进程环境读不到，可能另有覆盖）" if proc_unknown and "UPSTREAM_CHANNELS" not in proc_env else ""))
else:
    print("  → 生效的上游通道：%s；%s%s" % (",".join(channels) or "（空）",
          "启用了 Build 应用代理通道" if "build" in channels else "没有启用 Build 通道，Build 的任何变化都影响不到生成",
          "（进程环境读不到，可能另有覆盖）" if proc_unknown and "UPSTREAM_CHANNELS" not in proc_env else ""))

# ---------- 2. 账本 ----------
print("\n== 2. 用量账本 runtime/requests.db（最近 %d 天）" % DAYS)
db = os.path.join(APP, "runtime", "requests.db")


def open_db(path):
    # 先直接打开一次，分清“不存在”与“读不到”：runtime/ 进不去时（umask 为 027、077 时 internal/requestdb/requestdb.go 的 MkdirAll 建出的
    # 目录，或 internal/app/atomic_file.go 以 0700 先建出的 runtime/）os.path.isfile 同样返回 False，不能写成找不到；账本本身是 0600
    try:
        with open(path, "rb"):
            pass
    except (FileNotFoundError, NotADirectoryError, IsADirectoryError):
        return None, "找不到 %s" % mask(path)
    except OSError as error:
        return None, "账本读不到（%s）：用 root 或运行服务的用户执行本脚本才看得到" % type(error).__name__
    if sqlite3 is None:
        return None, "这个 Python 没有 sqlite3 模块，读不了账本（用 PYTHON= 换一个带 sqlite3 的 Python）"
    if os.path.exists(path + "-wal") and not os.path.exists(path + "-shm"):
        # 有 -wal 而没有 -shm（服务没有在运行：运行中两个都在；例如服务崩溃后 -shm 被删、只拷了 .db 与 -wal）：只读打开也会在程序目录里
        # 新建 -shm，直接读临时副本
        first = "有 -wal 而没有 -shm"
    else:
        try:
            # 账本是 WAL 模式：服务运行时 -wal、-shm 都在，按普通只读读者打开（与 tools/diag_busy.sh 相同；-shm 是 SQLite 的共享内存索引、
            # 不是账本数据，只读读者照常在里面记读标记。服务停止后还留着 -wal 与 -shm 时，读的时候 SQLite 可能重建这份索引，-shm 的内容与
            # 修改时间都可能变，账本主文件与 -wal 不变）；没有 -wal 时（服务已停止、已全部合并进主文件）加 immutable=1，不在程序目录里
            # 新建 -wal、-shm
            uri = "file:" + urllib.parse.quote(os.path.abspath(path)) + "?mode=ro"
            if not os.path.exists(path + "-wal"):
                uri += "&immutable=1"
            conn = sqlite3.connect(uri, uri=True, timeout=15)
            conn.execute("PRAGMA query_only = ON")
            conn.execute("SELECT 1 FROM requests LIMIT 1").fetchall()
            return conn, ""
        except Exception as error:
            first = "只读打开失败（%s）" % mask(error)
    # 只读打开失败（例如 -shm 没有读写权限）或有 -wal 而没有 -shm 时复制到临时目录再读，程序目录不动；与 tools/diag_busy.sh 相同，
    # 账本 4 GiB 起或临时目录剩余空间不到账本的两倍时不复制
    try:
        size = os.path.getsize(path) + (os.path.getsize(path + "-wal") if os.path.isfile(path + "-wal") else 0)
        free = shutil.disk_usage(WORK).free
    except OSError as error:
        return None, "账本读不出：%s；%s" % (first, mask(error))
    if size >= 4 << 30 or free <= size * 2:
        return None, "账本读不出：%s；账本 %d MB、临时目录剩余 %d MB，不复制到临时目录" % (first, size >> 20, free >> 20)
    try:
        copy = os.path.join(WORK, "requests.db")
        shutil.copyfile(path, copy)
        if os.path.isfile(path + "-wal"):
            shutil.copyfile(path + "-wal", copy + "-wal")
        conn = sqlite3.connect(copy, timeout=15)
        conn.execute("SELECT 1 FROM requests LIMIT 1").fetchall()
        return conn, "%s，改读临时副本" % first
    except Exception as error:
        return None, "账本读不出：%s；%s" % (first, mask(error))


def category(error):
    text = error or ""
    if "PROXY_GENERATION_DISABLED" in text:
        return "PROXY_GENERATION_DISABLED（官网停用 Build 代理生成）"
    if re.search(r"HTTP 429|RESOURCE_EXHAUSTED|exhausted|quota|额度|冷却", text, re.I):
        return "429/额度/冷却"
    if re.search(r"HTTP 403|PERMISSION_DENIED|permission|verify|验证", text, re.I):
        return "403/权限/验证"
    if re.search(r"HTTP 5\d\d|Internal error|unavailable", text, re.I):
        return "上游 5xx"
    if re.search(r"deadline|timeout|超时", text, re.I):
        return "超时"
    if re.search(r"协议|EOF|没有完成的回复|protocol", text, re.I):
        return "协议/流中断"
    return "其他"


conn, note = open_db(db)
if conn is None:
    print(note)
else:
    if note:
        print(note)
    # requests 表（internal/requestdb/requestdb.go）：time 为完成时间（Unix 毫秒），channel 为最终通道（playground、build，没有选到为空），
    # attempts 为每次失败的上游尝试（JSON 数组，元素含 account、channel、error，见 internal/api/ledger.go 的 RequestAttempt）：失败后、判断
    # 要不要换号重试之前就记下（internal/app/runtime.go 的 failedAttempt），最终失败、没有再换走的那一次也在里面
    since = int((datetime.datetime.now().timestamp() - min(DAYS, 36500) * 86400) * 1000)
    try:
        cursor = conn.execute("SELECT time, channel, status, state, error, attempts FROM requests WHERE time >= ?", (since,))
        total, finals, build_states, failed = 0, collections.Counter(), collections.Counter(), collections.Counter()
        attempt_count, rescued, per_day, accounts, disabled_final = 0, 0, collections.Counter(), set(), 0
        reasons, texts = collections.Counter(), collections.Counter()
        for at, channel, status, state, error, raw_attempts in cursor:  # 边读边统计，不把几天的记录一次读进内存
            if isinstance(error, bytes):
                error = error.decode("utf-8", "replace")
            if isinstance(raw_attempts, bytes):
                raw_attempts = raw_attempts.decode("utf-8", "replace")
            total += 1
            finals[channel or "（未选到通道）"] += 1
            if channel == "build":
                build_states[(state, status)] += 1
                if state != "completed" and error:
                    failed[short(error)] += 1
            if error and "PROXY_GENERATION_DISABLED" in error:
                disabled_final += 1
            if not raw_attempts or "build" not in raw_attempts:
                continue
            try:
                items = json.loads(raw_attempts) or []
            except ValueError:
                items = []
            build_items = [a for a in items if isinstance(a, dict) and a.get("channel") == "build"] if isinstance(items, list) else []
            if build_items and channel == "playground" and state == "completed":
                rescued += 1
            for a in build_items:
                attempt_count += 1
                accounts.add(a.get("account") or "")
                per_day[datetime.datetime.fromtimestamp(at / 1000).strftime("%m-%d")] += 1
                reasons[category(a.get("error"))] += 1
                texts[short(a.get("error"))] += 1
        print("请求 %d 个；按最终通道：%s" % (total, "，".join("%s %d" % kv for kv in finals.most_common()) or "无"))
        if build_states:
            print("最终走 Build 的 %d 个：%s" % (sum(build_states.values()), "，".join("%s/%s %d" % (state, status, n) for (state, status), n in
                  build_states.most_common())))
            for text, n in failed.most_common(5):
                print("  失败 %d 次：%s" % (n, text))
        print("Build 上失败的尝试 %d 次（含最终失败的那次，涉及 %d 个账户）；其中之后在 Playground 完成的请求 %d 个；最终错误带 PROXY_GENERATION_DISABLED 的请求 %d 个" % (
            attempt_count, len([a for a in accounts if a]), rescued, disabled_final))
        if attempt_count:
            for name, n in reasons.most_common():
                print("  按原因：%s %d 次" % (name, n))
            for text, n in texts.most_common(5):
                print("  原文 %d 次：%s" % (n, text))
            print("  按天：%s" % "，".join("%s %d" % kv for kv in sorted(per_day.items())))
        latest = conn.execute("SELECT MAX(time) FROM requests").fetchone()[0]
        if latest:
            print("账本最新一条：%s" % datetime.datetime.fromtimestamp(latest / 1000).astimezone().strftime("%F %T %z"))
    except sqlite3.Error as error:
        print("账本读到一半出错（%s），这一段没有统计完" % mask(error))
    finally:
        conn.close()

# ---------- 3. 运行日志 ----------
print("\n== 3. 运行日志里的 Build 暂停与恢复（logs/aistudio2api.log 与 .1）")
# 文案见 internal/app/build_pause.go（暂停 WARN、恢复 INFO，“范围=该账号/全部账号”）与 internal/app/runtime.go（试探、当次改走 Playground）。
# 暂停与恢复走优先写出的独立队列（logDurable），很少丢；试探与当次改走 Playground 是普通请求日志，控制台队列满时可能丢，次数以第 2 段的账本为准。
# 暂停与恢复只在状态变化时各写一行：已经全局暂停时不再写暂停行（也不写按账号的暂停行）；这里数的试探行（“这次请求作为试探改走 Build”）
# 只在全局暂停中写（约 30 分钟一行，claimProbe 只在全局暂停中认领；按账号暂停到期后在 Build 上的下一次请求也叫试探，但不写这一行），
# 所以全局暂停持续较久时，那一行全局暂停可能已随日志轮转删掉，只剩试探。暂停状态只在进程内：每次装配生成服务（启动、重启、重建生成服务）
# 都写一行“运行时装配 | 1/3”并从头判定（internal/app/runtime.go 的 newRuntime），start.sh 每次拉起程序另写一行“===== 时间 start.sh … =====”
# （本机时间）；这两种行记为“服务启动”，最后一次暂停之后有服务启动时，暂停状态已清零
KEYS = (("官网停用了 Build 通道的生成（PROXY_GENERATION_DISABLED），暂停 Build", "暂停"), ("Build 通道的生成已恢复，解除暂停", "恢复"),
        ("Build 生成暂停中，这次请求作为试探改走 Build", "试探"), ("改走 Playground 重试", "当次改走 Playground"))
STARTUP = "运行时装配 | 1/3"
STARTUP_BYTES = STARTUP.encode("utf-8")
START_SH = re.compile(rb"===== (\d{4}-\d\d-\d\d \d\d:\d\d:\d\d) start\.sh ")


def local_time(text):
    """运行日志的 time 是 UTC（slog JSON，internal/app/admin.go 的 recordLogWith 记 time.Now().UTC()）：换成本机时间，与第 2 段一致；
    认不出时原样取前 19 个字符"""
    match = re.match(r"(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(?:\.\d+)?(Z|[+-]\d\d:\d\d)$", text)
    if match:
        try:
            zone = "+00:00" if match.group(2) == "Z" else match.group(2)
            return datetime.datetime.fromisoformat(match.group(1) + zone).astimezone().strftime("%F %T")
        except ValueError:
            pass
    return text[:19]


# 边读边记：各类行数、最近 5 次暂停、恢复与服务启动（连着的几行服务启动，如 start.sh 的分隔行与随后的装配行，只留最后一行），
# 以及日志末尾时的状态 state：""（还没有暂停记录）、"全局暂停"、"只剩试探"、"该账号暂停"、"恢复"、"启动后清零"
counts, recent, state, seen_files, unreadable = collections.Counter(), collections.deque(maxlen=5), "", 0, 0


def record(at, kind, scope, source):
    global state
    if kind == "当次改走 Playground":
        counts[(kind, scope)] += 1
        return
    if kind == "服务启动":
        if recent and recent[-1][1] == "服务启动":
            recent[-1] = (at, kind, scope, source)
        else:
            recent.append((at, kind, scope, source))
        if state in ("全局暂停", "只剩试探", "该账号暂停"):
            state = "启动后清零"
        return
    counts[(kind, scope)] += 1
    if kind == "试探":
        # 试探行只在全局暂停中写：前面没有全局暂停行（已轮转掉，或之后服务启动过、新的那行没读到）时同样说明日志末尾时是全局暂停
        if state != "全局暂停":
            state = "只剩试探"
        return
    recent.append((at, kind, scope, source))
    if kind == "恢复":
        state = "恢复"  # 恢复一次解除全局与全部账号的暂停
    elif scope == "全部账号":
        state = "全局暂停"
    else:
        state = "该账号暂停"  # 全局暂停中不写按账号的暂停行，出现时说明已不在全局暂停


log_dir = os.path.join(APP, "logs")
for name in ("aistudio2api.log.1", "aistudio2api.log"):  # .1 是轮转前的旧日志，先读
    path = os.path.join(log_dir, name)
    # 直接打开，只把“不存在”当作没有这份日志（.1 只在轮转过之后才有）：logs/ 进不去时（umask 为 027、077 时 start.sh 的 mkdir -p
    # 建出的目录）os.path.isfile 同样返回 False，不能写成“没有运行日志”
    try:
        with open(path, "rb") as handle:
            for raw in handle:
                if b"Build" not in raw and STARTUP_BYTES not in raw:
                    match = START_SH.match(raw)
                    if match:
                        record(match.group(1).decode("ascii"), "服务启动", "", "start.sh")
                    continue
                try:
                    item = json.loads(raw)
                except ValueError:
                    continue
                if not isinstance(item, dict):
                    continue
                message = str(item.get("msg") or "")
                if message.startswith(STARTUP):
                    record(str(item.get("time") or ""), "服务启动", "", mask(item.get("source")))
                    continue
                for key, kind in KEYS:
                    if key in message:
                        scope = "全部账号" if "范围=全部账号" in message else ("该账号" if "范围=该账号" in message else "")
                        record(str(item.get("time") or ""), kind, scope, mask(item.get("source")))
                        break
        seen_files += 1
    except (FileNotFoundError, NotADirectoryError, IsADirectoryError):
        continue
    except OSError as error:
        unreadable += 1
        if not os.access(log_dir, os.X_OK):
            # 目录本身进不去：两份日志都读不到，也看不出有没有 .1，只写一行
            print("logs/ 进不去（%s）：用 root 或运行服务的用户执行本脚本才看得到" % type(error).__name__)
            break
        print("logs/%s 读不出（%s）：用 root 或运行服务的用户执行本脚本才看得到" % (name, type(error).__name__))
if not seen_files:
    if not unreadable:
        print("没有运行日志")
elif unreadable:
    print("（有日志读不出，下面只按读得到的部分）")
if seen_files and not counts:
    print("没有 Build 暂停、恢复与试探的记录（启用了 Build 且没有这些行时，说明这段日志里 Build 没有遇到 PROXY_GENERATION_DISABLED）")
elif seen_files:
    print("、".join("%s%s %d 行" % (kind, "（%s）" % scope if scope else "", n) for (kind, scope), n in sorted(counts.items())))
    for at, kind, scope, source in recent:
        print("  %s %s%s 来源=%s" % (local_time(at), kind, "（%s）" % scope if scope else "", source))
    conclusion = {
        "全局暂停": "日志里最后是全局暂停，之后没有恢复、也没有服务启动：日志末尾时 Build 仍不接生成，Playground 能接的请求都走 Playground"
                "（只能经 Build 调用的模型返回 503，超过 Playground 输入上限的返回 400），约每 30 分钟放一个请求去 Build 试探",
        "只剩试探": "最近有试探，之后没有恢复、也没有服务启动，但这段日志里没有对应的全局暂停行（多半已随日志轮转删掉）："
                "试探行只在全局暂停中写，日志末尾时 Build 仍是全局暂停，Playground 能接的请求都走 Playground",
        "启动后清零": "最后一次暂停之后服务启动过（启动、重启或重建生成服务）：暂停状态只在进程内，启动时已经清零、从头判定，"
                  "之后日志里还没有新的暂停。过十几分钟、有请求经过 Build 之后再跑一次（Build 仍被官网停用时，"
                  "10 分钟内 3 个账号在 Build 上遇到就会重新全局暂停）",
        "恢复": "日志里最后是恢复，之后没有新的暂停：日志末尾时 Build 照常接生成",
        "该账号暂停": "日志里最后是个别账号暂停、没有到全局暂停：其余账号照常走 Build（按账号的暂停约 30 分钟后到期，到期后再走 Build，成功即写恢复行）",
    }.get(state)
    if conclusion:
        print("  → " + conclusion)
        print("  （这是按日志推断：暂停与恢复只在状态变化时各写一行。现在是否全局暂停，以 bash tools/diag_start.sh 状态段的“Build 通道：…”、"
              "管理页“服务配置 → 上游通道”下方或 GET /api/status 的 build_channel 为准）")

# ---------- 4. 模型目录缓存 ----------
print("\n== 4. 模型目录缓存 runtime/model-catalogs/")
# index.json（internal/app/catalog_cache.go）：{"version":1,"accounts":{账户 ID:{"t":权益,"p":Playground 目录的 blob 键,"b":Build 目录的
# blob 键,"bs":同步过 Build 目录,…}}}；blobs/<键>.json 的 raw 为 ListModels 原文，raw[0] 为模型行、行[0] 为模型 ID、行[78] 为 field 79。
# blob 键是解析结果的内容键（internal/aistudio/catalog_restore.go 的 ContentKey），[null,null,1,2] 不改变解析结果，被迁移与未迁移的账户
# 共用一份原文，所以只能按目录看、不能按账户看（tools/diag_403.sh 第 9 段的说明更详细）
cat_dir = os.path.join(APP, "runtime", "model-catalogs")
GEMINI4 = re.compile(r"^(?:models/)?gemini-4(?![0-9])", re.I)
try:
    with open(os.path.join(cat_dir, "index.json"), encoding="utf-8") as handle:
        index = json.load(handle)
    entries = index.get("accounts") if isinstance(index, dict) and index.get("version") == 1 else None
    if not isinstance(entries, dict):
        print("index.json 的版本或格式不认识（version=%s），确认脚本与程序是同一版本" % (index.get("version") if isinstance(index, dict) else "?"))
except (FileNotFoundError, NotADirectoryError):
    entries = None
    print("找不到 runtime/model-catalogs/index.json")
except OSError as error:
    # 目录缓存只有属主能读（目录 0700、文件 0600，见 internal/app/catalog_cache.go）
    entries = None
    print("index.json 读不出（%s）：用 root 或运行服务的用户执行本脚本才看得到" % type(error).__name__)
except ValueError as error:
    entries = None
    print("index.json 读不出（%s）" % type(error).__name__)
if isinstance(entries, dict):
    # 号池账户：AISTUDIO_AUTH_STATES（进程环境优先于 .env，默认 auth）下有 account.json 或 storage-state.json 的子目录，账户 ID 为目录名
    if "AISTUDIO_AUTH_STATES" not in proc_env and env_unreadable:
        print("（.env 读不到，账户目录按默认 auth 猜测）")
    elif "AISTUDIO_AUTH_STATES" not in proc_env and proc_unknown:
        print("（进程环境读不到，账户目录可能另有覆盖）")
    pool = set()
    for root in (proc_env.get("AISTUDIO_AUTH_STATES") or env.get("AISTUDIO_AUTH_STATES") or "auth").split(","):
        root = root.strip()
        path = root if os.path.isabs(root) else os.path.join(APP, root)
        if os.path.isdir(path):
            try:
                for item in os.scandir(path):
                    if item.is_dir() and any(os.path.isfile(os.path.join(item.path, f)) for f in ("account.json", "storage-state.json")):
                        pool.add(item.name)
            except OSError as error:
                print("账户目录 %s 读不出（%s），这个目录里的账户不计入" % (mask(root), type(error).__name__))
    live = {k: v for k, v in entries.items() if not pool or k in pool}
    build_synced = sum(1 for v in live.values() if isinstance(v, dict) and v.get("bs"))
    build_models = sum(1 for v in live.values() if isinstance(v, dict) and v.get("b"))
    print("目录缓存里有记录的号池账户 %d 个（账户目录里共 %d 个）；同步过 Build 目录的 %d 个，其中 Build 目录非空的 %d 个" % (len(live), len(pool), build_synced, build_models))
    blobs = collections.defaultdict(list)
    for account, value in live.items():
        if isinstance(value, dict) and value.get("p"):
            blobs[value["p"]].append(value.get("t"))
    marked, plain, bad = [], [], 0
    for key, tiers in blobs.items():
        try:
            with open(os.path.join(cat_dir, "blobs", key + ".json"), encoding="utf-8") as handle:
                raw = json.load(handle).get("raw")
            rows = raw[0] if isinstance(raw, list) and raw and isinstance(raw[0], list) else None
        except (OSError, ValueError, AttributeError):
            rows = None
        if rows is None:
            bad += 1
            continue
        hit = False
        for row in rows:
            if isinstance(row, list) and row and isinstance(row[0], str) and GEMINI4.match(row[0]):
                f79 = row[78] if len(row) > 78 else None
                if isinstance(f79, list) and len(f79) > 3 and f79[3] == 2 and f79[2] in (1, True):
                    hit = True
        (marked if hit else plain).append((key, tiers))
    names = {0: "Free", 1: "Pro", 2: "Ultra", 3: "Plus"}
    print("号池引用的 Playground 目录 %d 份：带 [null,null,1,2] 的 %d 份（共用它们的账户 %d 个），不带的 %d 份（账户 %d 个），读不出的 %d 份" % (
        len(blobs), len(marked), sum(len(t) for _, t in marked), len(plain), sum(len(t) for _, t in plain), bad))
    for key, tiers in sorted(marked, key=lambda x: -len(x[1]))[:5]:
        print("  带标记 %s…：%d 个账户（%s）" % (key[:8], len(tiers), "、".join("%s %d" % (names.get(t, "未知"), n) for t, n in collections.Counter(tiers).most_common())))
    print("  注：目录按内容共用一份原文，[null,null,1,2] 不改变内容键，带标记只说明号池里出现过被迁移的账户，不能按账户区分；")
    print("      它说的是 Interaction 迁移（gemini-4 等改走 CreateInteraction），与 Build 应用代理通道、原项目 Mag1cFall/AIStudio2API 的 Build 新协议（-build 写代码助手）都不是一回事")
PY
