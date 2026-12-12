#!/usr/bin/env bash
# =====================================================================================================
# merge-migrate.sh —— 把 SOURCE（本机，旧服务器）的全部账户合并迁移到 TARGET（新服务器），统一在 TARGET 运行；
# SOURCE 停止并取消开机自启。每个账户的端口（= 出口 IP）不变：TARGET 的端口段扩大为两边端口段之和，两张固定分配表原样合并。
#
# 在 SOURCE 上以 root 运行：
#   bash /root/merge-migrate.sh plan       只读：检查两边、给出合并方案、容量说明、从两边经代理测试出口 IP
#   bash /root/merge-migrate.sh apply      执行合并；任何一步出错立即停止；再次运行从停下的那一步继续
#   bash /root/merge-migrate.sh rollback   恢复到合并之前（账户回到 SOURCE 并运行；TARGET 恢复原来的账户/端口段/分配表并运行）
#   bash /root/merge-migrate.sh status     查看两边状态与检查项
#   apply/rollback 要运行几分钟，建议在 screen/tmux 里运行；SSH 断开时也会继续运行，输出记在运行目录的 apply.log / rollback.log
#
# 只支持两边都是“静态 IP 池 + 固定分配”（PROXY_POOL_MODE=static、PROXY_POOL_FIXED=true）、代理地址相同、端口段相邻
# （拆分迁移之后就是这样）。合并时 TARGET 会重启一次（几分钟）。
#
# 可选环境变量（一般不用设）：
#   TARGET=root@<新服务器IP>（默认用拆分迁移记下的 /root/split-migrate/target，之后记在 /root/merge-migrate/target）
#   TARGET_SSH_PORT=22  SRC_APP=/www/wwwroot/Chat2API/build  TGT_APP=（同 SRC_APP）
#   IP_URL=https://api.ipify.org   出口 IP 测试用的服务（它本身不可用时换一个）
#   YES=1            不再询问确认（要求输入服务器地址的确认不受影响）
#   以下几项会放宽安全检查，只在看懂提示、确认后才用：
#   ALLOW_OWN_PROXY_FAIL=1     账户自己设的代理在 SOURCE 能用、从 TARGET 不通时仍继续（这些账户迁过去后连不上，但 IP 不会变）
#   ALLOW_NEWCOMER_REASSIGN=1  rollback 时：合并期间在 TARGET 新加入、分在 SOURCE 段端口的账户留在 TARGET 并重新分配端口（换 IP）
#   TARGET_GONE=1              rollback 时 TARGET 已关机/永久连不上：跳过 TARGET 上的步骤（需要输入 TARGET 地址确认）
# =====================================================================================================
# 中文提示里的“”是全角引号；A && B || die 是有意的写法（任何一步失败都停下）
# shellcheck disable=SC1111,SC2015,SC2016
set -o pipefail
umask 077

SRC_APP="${SRC_APP:-/www/wwwroot/Chat2API/build}"
TGT_APP="${TGT_APP:-/www/wwwroot/Chat2API/build}"
TARGET="${TARGET:-}"
TARGET_SSH_PORT="${TARGET_SSH_PORT:-22}"
STATE_ROOT="${MERGE_STATE_ROOT:-/root/merge-migrate}"
SPLIT_STATE_ROOT="${SPLIT_STATE_ROOT:-/root/split-migrate}"
IP_URL="${IP_URL:-https://api.ipify.org}"
HOLDER_WAIT="${HOLDER_WAIT:-300}"
START_WAIT="${START_WAIT:-900}"
STOP_WAIT="${STOP_WAIT:-150}"
QUIET_WAIT="${QUIET_WAIT:-75}"
SM_SSH="${SM_SSH:-ssh}"
LIB="$STATE_ROOT/lib/sm.py"
SELF="$(readlink -f "$0" 2>/dev/null || printf '%s' "$0")"
RUN=""
TS=""
BKDIR=""
CLEAN_RUN=""
SPLIT_LOCK_HELD=""
REGISTRY_FILES=(.disable-reasons.json .auth-required.json .permission-denied.json .org-disabled.json .onboarding.json)
WHITELIST_FILES=(account.json storage-state.json camoufox-fingerprint.json runtime-state.json studio-key.json)

PHASES=(new backed_up split_blocked source_stopped source_snapshotted source_stashed transferred target_stopped target_prepared
    target_started target_verified "done")

if [[ -t 1 ]]; then
    C_B=$'\033[1;36m' C_G=$'\033[32m' C_Y=$'\033[33m' C_R=$'\033[31m' C_0=$'\033[0m'
else
    C_B="" C_G="" C_Y="" C_R="" C_0=""
fi
STEP_NO=0
step() { STEP_NO=$((STEP_NO + 1)); printf '\n%s[步骤 %d] %s%s\n' "$C_B" "$STEP_NO" "$*" "$C_0"; }
info() { printf '[INFO] %s\n' "$*"; }
ok() { printf '%s[ OK ]%s %s\n' "$C_G" "$C_0" "$*"; }
warn() { printf '%s[WARN]%s %s\n' "$C_Y" "$C_0" "$*" >&2; }
refuse() { printf '%s[拒绝]%s %s\n' "$C_R" "$C_0" "$*" >&2; }
# DIE_HINT=@phase：出错时按当时的实际状态（阶段、SOURCE/TARGET 是否在运行）给出提示，见 phase_hint_text
die() {
    local hint="${DIE_HINT:-}"
    printf '%s[FAIL]%s %s\n' "$C_R" "$C_0" "$*" >&2
    [[ "$hint" == @phase ]] && hint="$(phase_hint_text 2>/dev/null)"
    [[ -n "$hint" ]] && printf '%s[提示]%s %s\n' "$C_Y" "$C_0" "$hint" >&2
    [[ -n "$LOG_FILE" ]] && printf '[INFO] 这次的输出记在 %s\n' "$LOG_FILE" >&2
    exit 1
}

# apply/rollback 的输出同时记到运行目录里的日志（终端断开后也能查看）。tee 忽略断线信号、不持有锁
LOG_PID=""
LOG_FILE=""
start_log() {
    local fifo
    [[ -z "$LOG_PID" && -z "${MM_NO_LOG:-}" ]] || return 0
    command -v mkfifo >/dev/null 2>&1 && command -v tee >/dev/null 2>&1 || return 0
    fifo="$STATE_ROOT/.log-fifo.$$"
    rm -f "$fifo"
    mkfifo -m 600 "$fifo" 2>/dev/null || return 0
    if ! { : >>"$1" && chmod 600 "$1"; } 2>/dev/null; then
        rm -f "$fifo"
        return 0
    fi
    tee -a "$1" <"$fifo" 9>&- 8>&- &
    LOG_PID=$!
    exec >"$fifo" 2>&1
    rm -f "$fifo"
    LOG_FILE="$1"
}
stop_log() {
    local i
    [[ -n "$LOG_PID" ]] || return 0
    exec >&- 2>&-
    for ((i = 0; i < 100; i++)); do
        kill -0 "$LOG_PID" 2>/dev/null || break
        sleep 0.05
    done
    LOG_PID=""
}
# apply 在确认之前失败或取消时，删掉这次新建的运行目录（没有做任何改动）
on_exit() {
    [[ -n "$CLEAN_RUN" ]] && rm -rf "$CLEAN_RUN"
    stop_log
}
trap on_exit EXIT
# 输出里去掉管理令牌与代理地址里的账号密码（start.sh 与日志会打印带令牌的管理地址）
redact() { sed -r 's/(admin_token=)[0-9A-Fa-f]+/\1<已隐藏>/g; s#([A-Za-z][A-Za-z0-9+.-]*://)[^/@[:space:]]+@#\1***@#g'; }

confirm() {
    [[ "${YES:-}" == 1 ]] && return 0
    local answer=""
    printf '%s%s%s 输入 yes 继续，其他任意输入取消：' "$C_Y" "$1" "$C_0"
    read -r answer </dev/tty || answer=""
    [[ "$answer" == yes ]]
}
# confirm_word 提示 词：必须原样输入“词”（YES=1 也不跳过）
confirm_word() {
    local answer=""
    printf '%s%s%s\n请输入 %s 确认，其他任意输入取消：' "$C_Y" "$1" "$C_0" "$2"
    read -r answer </dev/tty || answer=""
    [[ "$answer" == "$2" ]]
}

# python 不继承锁（文件描述符 9、8）：本脚本被强行结束时，还在等待的 python 子进程不会继续占着锁
py() {
    SM_SRC_APP="$SRC_APP" SM_TGT_APP="$TGT_APP" SM_RUN="$RUN" SM_STATE_ROOT="$STATE_ROOT" SM_SPLIT_ROOT="$SPLIT_STATE_ROOT" \
        SM_TARGET="$TARGET" python3 -I "$LIB" "$@" 9>&- 8>&-
}

# lock_holders 锁文件：打开着这个锁文件的其他进程（PID 与命令，最多 5 个；不含本进程）
lock_holders() {
    python3 -I - "$1" "$$" 9>&- 8>&- 2>/dev/null <<'PY'
import os, sys
target, me = os.path.realpath(sys.argv[1]), {sys.argv[2], str(os.getpid()), str(os.getppid())}
out = []
for p in sorted((p for p in os.listdir("/proc") if p.isdigit()), key=int):
    if p in me:
        continue
    try:
        fds = os.listdir("/proc/%s/fd" % p)
    except OSError:
        continue
    for fd in fds:
        try:
            if os.readlink("/proc/%s/fd/%s" % (p, fd)) != target:
                continue
            with open("/proc/%s/cmdline" % p, "rb") as handle:
                cmd = handle.read().replace(b"\0", b" ").decode("utf-8", "replace").strip()
            out.append("%s（%s）" % (p, cmd[:80]))
            break
        except OSError:
            pass
print("；".join(out[:5]) + ("…" if len(out) > 5 else ""))
PY
}

# lock_busy_die 描述 锁文件
lock_busy_die() {
    local holders
    holders="$(lock_holders "$2")"
    DIE_HINT="不要删除锁文件（删掉也释放不了别的进程占着的锁，只会让两个实例同时改动）。如果原来那次运行已经被中断（终端断开、被强行结束），上面这些是它留下的子进程，最多 ${START_WAIT} 秒内会自己退出；确认后也可以先结束它们（kill PID）再运行"
    die "$1正在运行（持锁进程：${holders:-未知}）；等它结束后再运行"
}

# ------------------------------------------------------------------------------------------- SSH（只输一次密码）
SSH_OPTS=(-p "$TARGET_SSH_PORT" -o "ControlPath=/root/.ssh/mm-%r@%h-%p" -o ControlMaster=auto -o ControlPersist=14400
    -o ServerAliveInterval=20 -o ServerAliveCountMax=6 -o ConnectTimeout=20)

# 文件描述符 9 是本脚本的运行锁、8 是 split-migrate 的锁：后台常驻的进程（ssh 复用连接、start.sh 拉起的程序）不能继承它们
ssh_open() {
    local soft="${1:-}"
    mkdir -p /root/.ssh && chmod 700 /root/.ssh
    if "$SM_SSH" "${SSH_OPTS[@]}" -O check "$TARGET" >/dev/null 2>&1 9>&- 8>&-; then
        return 0
    fi
    info "连接 TARGET $TARGET（只在这里输入一次 root 密码；连接保持 4 小时，之后的操作都复用这条连接）"
    # 常驻的复用连接不能拿着本脚本的输出（日志管道）：标准输出丢弃，错误信息先记到临时文件，失败时再显示
    local err
    err="$(mktemp)" || err=/dev/null
    if ! "$SM_SSH" "${SSH_OPTS[@]}" -o ControlMaster=yes -fN "$TARGET" >/dev/null 2>"$err" 9>&- 8>&- ||
        ! "$SM_SSH" "${SSH_OPTS[@]}" -O check "$TARGET" >/dev/null 2>&1 9>&- 8>&-; then
        [[ "$err" != /dev/null ]] && { redact <"$err" | head -n 5 | sed 's/^/  ssh：/' >&2; rm -f "$err"; }
        [[ "$soft" == soft ]] && { warn "SSH 连接 TARGET 失败"; return 1; }
        die "SSH 连接 TARGET 失败"
    fi
    [[ "$err" != /dev/null ]] && rm -f "$err"
    return 0
}
# tgt_run_state：TARGET 程序是否在运行（1/0）；只用已有的复用连接，连不上时输出 ?（出错提示里用，不会要求输入密码）
tgt_run_state() {
    [[ -n "$TARGET" ]] || { printf '?'; return 0; }
    if "$SM_SSH" "${SSH_OPTS[@]}" -O check "$TARGET" >/dev/null 2>&1 9>&- 8>&-; then
        if rx 'tpid >/dev/null'; then printf 1; else printf 0; fi
    else
        printf '?'
    fi
}

# TARGET 上的函数库（只用 bash/sed/grep/curl/tar；不打印任何机密）
read -r -d '' RLIB <<'RLIB_EOF'
set -o pipefail
umask 077
cd "$T_APP" 2>/dev/null || { echo "TARGET 上没有程序目录 $T_APP" >&2; exit 90; }
T_APP_P="$(pwd -P)"
trim() { local s="$1"; s="${s#"${s%%[![:space:]]*}"}"; s="${s%"${s##*[![:space:]]}"}"; printf '%s' "$s"; }
# dv KEY：.env 里的值（与 start.sh dotenv_value 相同：最后一处为准，允许 export、BOM、引号、行内注释）
dv() {
    local key="$1" file="${2:-$T_APP/.env}" value="" line quote rest
    [[ -f "$file" ]] || return 0
    line="$(sed '1s/^\xEF\xBB\xBF//' "$file" 2>/dev/null | grep -E "^[[:space:]]*(export[[:space:]]+)?${key}[[:space:]]*=" | tail -n 1 | tr -d '\r')"
    if [[ -n "$line" ]]; then
        value="$(trim "${line#*=}")"
        quote="${value:0:1}"
        if [[ "$quote" == '"' || "$quote" == "'" ]]; then
            rest="${value:1}"
            value="${rest%%"$quote"*}"
        else
            value="$(trim "${value%% #*}")"
        fi
    fi
    printf '%s' "$value"
}
listen() { local a; a="$(dv LISTEN_ADDR)"; [[ -n "$a" ]] || a="127.0.0.1:2048"; printf '%s' "$a"; }
base() {
    local a h p
    a="$(listen)"; p="${a##*:}"; h="${a%:*}"; h="${h#[}"; h="${h%]}"
    case "$h" in
        "" | 0.0.0.0 | :: | localhost | 127.*) h=127.0.0.1 ;;
        ::1) h='[::1]' ;;
        *:*) h="[$h]" ;;
    esac
    printf 'http://%s:%s' "$h" "$p"
}
tok() { [[ -f "$T_APP/.admin-token" ]] && tr -cd '0-9a-fA-F' <"$T_APP/.admin-token"; }
# api METHOD PATH [BODY]：响应体写到标准输出，2xx 时返回 0；令牌经 curl -K - 从标准输入传入，不出现在命令行
api() {
    local m="$1" p="$2" body="${3:-}" t code
    t="$(mktemp)" || return 1
    if [[ -n "$body" ]]; then
        code="$(printf 'header = "X-Admin-Token: %s"\n' "$(tok)" | curl -sS --noproxy '*' -m "${API_TIMEOUT:-180}" -K - -X "$m" \
            -H 'Content-Type: application/json' --data-binary "$body" -o "$t" -w '%{http_code}' "$(base)$p" 2>/dev/null)"
    else
        code="$(printf 'header = "X-Admin-Token: %s"\n' "$(tok)" | curl -sS --noproxy '*' -m "${API_TIMEOUT:-180}" -K - -X "$m" \
            -o "$t" -w '%{http_code}' "$(base)$p" 2>/dev/null)"
    fi
    cat "$t"
    rm -f "$t"
    [[ "$code" == 2?? ]]
}
tpid() {
    local pid c cwd
    if [[ -f run/aistudio2api.pid ]]; then pid="$(tr -cd '0-9' <run/aistudio2api.pid)"; fi
    for c in $pid $(ls /proc 2>/dev/null | grep -E '^[0-9]+$'); do
        [[ "$(cat "/proc/$c/comm" 2>/dev/null)" == aistudio2api ]] || continue
        cwd="$(readlink "/proc/$c/cwd" 2>/dev/null)"
        if [[ "$cwd" == "$T_APP_P" || "$cwd" == "$T_APP" ]]; then printf '%s' "$c"; return 0; fi
    done
    return 1
}
roots() {
    local v r
    v="$(dv AISTUDIO_AUTH_STATES)"
    [[ -n "$v" ]] || v=auth
    IFS=',' read -r -a _rs <<<"$v"
    for r in "${_rs[@]}"; do
        r="$(trim "$r")"
        [[ -n "$r" ]] || continue
        [[ "$r" == /* ]] || r="$T_APP/$r"
        while [[ "$r" == */ && "$r" != / ]]; do r="${r%/}"; done
        r="${r//\/.\//\/}"
        printf '%s\n' "$r"
    done
}
primary() { roots | head -n 1; }
redact() { sed -r 's/(admin_token=)[0-9A-Fa-f]+/\1<已隐藏>/g; s#([A-Za-z][A-Za-z0-9+.-]*://)[^/@[:space:]]+@#\1***@#g'; }
RLIB_EOF

# 合并用的 TARGET 目录：备份与新文件在 merge-migrate-backup-TS/，回滚时移出的账户在 merge-migrate-returned-TS/
read -r -d '' MLIB <<'RLIB_EOF'
BK="$T_APP/merge-migrate-backup-$TS"
install_file() { mkdir -p "$(dirname "$2")" && cp "$1" "$2.sm-tmp" && chmod 600 "$2.sm-tmp" && mv -f "$2.sm-tmp" "$2"; }
RLIB_EOF

# curl_ip PORT：代理设置（proxy = "..."）从标准输入读，只输出 端口|退出码|HTTP 码|出口 IP（两边共用）
read -r -d '' R_CURLIP <<'RLIB_EOF'
curl_ip() {
    local t code rc ip
    t="$(mktemp)" || return 1
    code="$(curl -sS -m 25 -K - -o "$t" -w '%{http_code}' "$IP_URL" 2>/dev/null)"
    rc=$?
    ip="$(head -c 64 "$t" | tr -cd '0-9a-fA-F:.')"
    rm -f "$t"
    printf '%s|%s|%s|%s\n' "$1" "$rc" "$code" "$ip"
}
RLIB_EOF
eval "$R_CURLIP"

# rx SNIPPET [参数...]：在 TARGET 上运行（标准输入不传）；rxi：标准输入传给 TARGET
rx() { rxi "$@" </dev/null; }
rxi() {
    local snippet="$1" payload args="" a head
    shift
    head="T_APP=$(printf '%q' "$TGT_APP"); IP_URL=$(printf '%q' "$IP_URL"); TS=$(printf '%q' "$TS")"
    payload="$(printf '%s\n%s\n%s\n%s\n%s\n' "$head" "$RLIB" "$MLIB" "$R_CURLIP" "$snippet" | base64 | tr -d '\n')"
    for a in "$@"; do args+=" $(printf '%q' "$a")"; done
    "$SM_SSH" "${SSH_OPTS[@]}" "$TARGET" \
        "f=\$(mktemp /tmp/mm.XXXXXX) || exit 97; printf %s '$payload' | base64 -d >\"\$f\" || exit 97; bash \"\$f\"$args; r=\$?; rm -f \"\$f\"; exit \$r" 9>&- 8>&-
}

# ------------------------------------------------------------------------------------------- 状态文件
phase_index() {
    local i
    for i in "${!PHASES[@]}"; do
        [[ "${PHASES[$i]}" == "$1" ]] && { printf '%s' "$i"; return 0; }
    done
    printf '%s' -1
}
phase() { cat "$RUN/state" 2>/dev/null; }
at_least() { (($(phase_index "$(phase)") >= $(phase_index "$1"))); }
set_phase() {
    printf '%s\n' "$1" >"$RUN/state.tmp" && mv -f "$RUN/state.tmp" "$RUN/state" || die "写状态文件失败"
    printf '%s %s\n' "$1" "$(date +%s)" >>"$RUN/times"
    [[ -n "${MM_TEST_STOP_AFTER:-}" && "$MM_TEST_STOP_AFTER" == "$1" ]] && { warn "测试：在阶段 $1 之后停下"; exit 7; }
}
mark_once() { [[ -f "$RUN/$1" ]] || { : >"$RUN/$1" && printf '%s %s\n' "$1" "$(date +%s)" >>"$RUN/times"; } || die "写状态文件失败"; }

write_lib() {
    mkdir -p "$STATE_ROOT/lib" "$STATE_ROOT/runs" || die "无法创建 $STATE_ROOT"
    chmod 700 "$STATE_ROOT"
    cat >"$LIB.tmp" <<'SM_PY_EOF'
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
SM_PY_EOF
    mv -f "$LIB.tmp" "$LIB" && chmod 600 "$LIB"
}

need_tools() {
    local t missing=""
    for t in python3 curl tar sha256sum base64 sed grep flock "$SM_SSH"; do
        command -v "$t" >/dev/null 2>&1 || missing+=" $t"
    done
    [[ -z "$missing" ]] || die "SOURCE 上缺少命令：$missing"
    python3 -c 'import sys; sys.exit(0 if sys.version_info >= (3, 6) else 1)' || die "SOURCE 的 python3 版本低于 3.6"
    [[ -d "$SRC_APP" && -f "$SRC_APP/.env" ]] || die "SOURCE 程序目录 $SRC_APP 或其中的 .env 不存在"
    [[ $EUID -eq 0 ]] || die "请用 root 运行"
}

src_primary() { py srcroots | head -n 1; }
src_pid() {
    local c cwd real
    real="$(cd "$SRC_APP" && pwd -P)"
    for c in /proc/[0-9]*; do
        c="${c#/proc/}"
        [[ "$(cat "/proc/$c/comm" 2>/dev/null)" == aistudio2api ]] || continue
        cwd="$(readlink "/proc/$c/cwd" 2>/dev/null)"
        [[ "$cwd" == "$real" || "$cwd" == "$SRC_APP" ]] && { printf '%s' "$c"; return 0; }
    done
    return 1
}
src_running() { src_pid >/dev/null; }
# src_cfx_count：SOURCE 程序目录里启动的浏览器（Camoufox）进程数（逻辑路径与物理路径都认，与 start.sh 相同）
src_cfx_count() {
    local real
    real="$(cd "$SRC_APP" && pwd -P)"
    command -v pgrep >/dev/null 2>&1 || { printf '0'; return 0; }
    { pgrep -f -- "^$SRC_APP/runtime/camoufox/" 2>/dev/null; pgrep -f -- "^$real/runtime/camoufox/" 2>/dev/null; } | sort -u | wc -l | tr -d ' '
}
src_crontab() { command -v crontab >/dev/null 2>&1 && crontab -l 2>/dev/null; return 0; }

# gsrc：SOURCE 已经完全放开全部账户（门 G-SRC）。不满足时打印原因、返回 1
gsrc() {
    local probs=() n id root
    src_running && probs+=("SOURCE 进程在运行")
    n="$(src_cfx_count)"
    ((n > 0)) && probs+=("SOURCE 还有 $n 个浏览器进程")
    [[ -f "$SRC_APP/run/stopped" ]] || probs+=("SOURCE 没有人为停止标记 run/stopped（守护会拉起它）")
    [[ -z "$(src_crontab | py croncheck mine "$SRC_APP")" ]] || probs+=("SOURCE 的 crontab 里又有本目录的开机自启/守护行")
    if at_least source_stashed && [[ -f "$RUN/moved-dirs.tsv" ]]; then
        while IFS=$'\t' read -r id root; do
            [[ -e "$root/$id" ]] && { probs+=("账户 $id 又出现在 SOURCE 账户目录里（$root/$id）"); break; }
        done <"$RUN/moved-dirs.tsv"
        # 账户目录移走之后 SOURCE 账户目录里不能再有任何账户（新加的账户不在这次合并里，会被留在 SOURCE）
        n="$(py msrcdirs | head -n 5 | paste -sd, -)"
        [[ -z "$n" ]] || probs+=("SOURCE 账户目录里又有账户目录：$n（不在这次合并的名单里，或被放回了）。先把它们移出账户目录（例如移到 /root/ 下），或运行 bash $SELF rollback 撤销合并后重新 plan/apply")
    fi
    ((${#probs[@]} == 0)) && return 0
    for n in "${probs[@]}"; do refuse "$n"; done
    return 1
}

# ------------------------------------------------------------------------------------------- TARGET 探测（只读）
read -r -d '' R_PROBE <<'EOF_R'
echo "APP_OK=1"
if p="$(tpid)"; then echo "RUNNING=1"; else echo "RUNNING=0"; fi
[[ -f .env ]] && echo "ENV=1" || echo "ENV=0"
[[ -x aistudio2api ]] && echo "HAVE_aistudio2api=1" && echo "BINSHA=$(sha256sum aistudio2api | cut -c1-16)"
for t in curl tar gzip sha256sum base64 sed grep; do command -v "$t" >/dev/null 2>&1 && echo "HAVE_$t=1" || echo "HAVE_$t=0"; done
echo "PRIMARY=$(primary)"
d="$(primary)"; while [[ ! -d "$d" && "$d" != / ]]; do d="$(dirname "$d")"; done
echo "FREE_KB=$(df -Pk "$d" 2>/dev/null | awk 'NR==2{print $4}')"
while read -r r; do
    echo "ROOT=$r"
    case "$(basename "$r")" in auth-returned* | auth-incoming* | split-migrate*) echo "BADROOT=$r" ;; esac
    if [[ "$r" == "$T_APP" || "$r" == "$T_APP_P" || "$r" == / ]]; then echo "BADROOT=$r"; fi
    [[ -d "$r" ]] || continue
    if [[ -f "$r/storage-state.json" || -f "$r/account.json" ]]; then echo "ROOTACCOUNT=$r"; continue; fi
    for d in "$r"/*/; do
        d="${d%/}"; n="${d##*/}"
        [[ -d "$d" && "$n" != .* ]] || continue
        [[ -f "$d/storage-state.json" || -f "$d/account.json" ]] || continue
        printf 'ACC\t%s\t%s\n' "$r" "$n"
        if [[ -f "$d/account.json" ]] && grep -q '"proxy"[[:space:]]*:[[:space:]]*"[^"]' "$d/account.json"; then
            printf 'PROXYJSON\t%s\t%s\n' "$n" "$(base64 <"$d/account.json" | tr -d '\n')"
        fi
    done
    for d in "$r"/.split-migrate-*; do [[ -e "$d" ]] && echo "STAGING=$d"; done
done < <(roots)
printf 'PROXYVAL\t%s\n' "$(dv PROXY)"
EOF_R

# 合并另外要的探测项（键名不能以 ACC 或 PROXY 开头；只输出数字、键名、路径与摘要）
read -r -d '' R_MPROBE_X <<'EOF_R'
echo "MEMTOTAL_KB=$(awk '/^MemTotal:/{print $2}' /proc/meminfo 2>/dev/null)"
echo "MEMAVAIL_KB=$(awk '/^MemAvailable:/{print $2}' /proc/meminfo 2>/dev/null)"
echo "NPROC=$(nproc 2>/dev/null || grep -c '^processor' /proc/cpuinfo)"
echo "LOADAVG=$(cut -d' ' -f1-3 /proc/loadavg 2>/dev/null)"
rss=0; envkeys=""
if p="$(tpid)"; then
    rss="$(awk '/^VmRSS:/{print $2}' "/proc/$p/status" 2>/dev/null)"
    envkeys="$(tr '\0' '\n' <"/proc/$p/environ" 2>/dev/null | sed -n 's/^\([A-Za-z_][A-Za-z0-9_]*\)=.\{1,\}$/\1/p' |
        grep -E '^(PROXY_POOL_[A-Z_]+|AISTUDIO_AUTH_STATES|LISTEN_ADDR|PROXY|AUTO_START|CLUSTER_MODE)$' | sort -u | paste -sd, -)"
fi
echo "RSS_KB=${rss:-0}"
echo "ENVKEYS=$envkeys"
cn=0; ck=0
if command -v pgrep >/dev/null 2>&1; then
    for c in $({ pgrep -f -- "^$T_APP/runtime/camoufox/"; pgrep -f -- "^$T_APP_P/runtime/camoufox/"; } 2>/dev/null | sort -u); do
        cn=$((cn + 1)); r="$(awk '/^VmRSS:/{print $2}' "/proc/$c/status" 2>/dev/null)"; ck=$((ck + ${r:-0}))
    done
fi
echo "CFX_N=$cn"
echo "CFX_RSS_KB=$ck"
if [[ -e runtime/cluster || -n "$(dv CLUSTER_MODE)" ]]; then echo "CLUSTER=1"; else echo "CLUSTER=0"; fi
mn=0; ml=""
while read -r r; do
    for d in "$r"/.merge-migrate-*; do
        [[ -d "$d" ]] || continue
        h=0
        for a in "$d"/*/; do [[ -f "$a/account.json" || -f "$a/storage-state.json" ]] && h=$((h + 1)); done
        ((h > 0)) && { mn=$((mn + h)); ml+="${ml:+,}$d"; }
    done
done < <(roots)
echo "MSTAGING_N=$mn"
echo "MSTAGING_LIST=$ml"
# 同一台机器的判断：参数 1、2 是 SOURCE 这次写在它自己运行目录里的随机标记文件的路径与 sha256；TARGET 上同一路径有同样内容的文件 =
# 同一个文件系统。参数 3 只在测试时有（MM_TEST_FAKE_MACHINE_ID：模拟两台用同一个系统镜像装的服务器）
mid="$(tr -cd '0-9a-fA-F' </etc/machine-id 2>/dev/null)"
[[ -n "${3:-}" ]] && mid="$3"
echo "MACHINE_ID=$mid"
echo "BOOT_ID=$(tr -cd '0-9a-fA-F-' </proc/sys/kernel/random/boot_id 2>/dev/null)"
if [[ -n "${1:-}" ]]; then
    if [[ -f "$1" && "$(sha256sum <"$1" 2>/dev/null | cut -c1-64)" == "$2" ]]; then echo "NONCE_SEEN=1"; else echo "NONCE_SEEN=0"; fi
fi
echo "APP_REAL=$T_APP_P"
k="$(dv PROXY_API_KEY)"
if [[ -n "$k" ]]; then echo "APIKEY_SHA=$(printf '%s' "$k" | sha256sum | cut -c1-16)"; else echo "APIKEY_SHA="; fi
echo "READY_LINE=$(grep -a '协议运行时就绪' logs/aistudio2api.log 2>/dev/null | tail -n 1 | sed -n 's/.*账户=\([0-9]*\) | 耗时=\([0-9a-zA-Z.]*\).*/\1|\2/p')"
EOF_R

# target_probe OUT [随机标记文件]：探测 TARGET，解析结果（账户代理只在内存里解析）。给了随机标记文件时 TARGET 报告它能不能读到同一个文件（NONCE_SEEN）
target_probe() {
    local out="$1" nf="${2:-}" raw args=()
    if [[ -n "$nf" ]]; then
        # 测试：MM_TEST_FAKE_MACHINE_ID 让两边报告同一个 machine-id，并让 TARGET 去找另一个路径（模拟两台用同一个系统镜像装的服务器）
        args=("$nf${MM_TEST_FAKE_MACHINE_ID:+.other-machine}" "$(sha256sum <"$nf" | cut -c1-64)" "${MM_TEST_FAKE_MACHINE_ID:-}")
    fi
    raw="$(rx "$R_PROBE"$'\n'"$R_MPROBE_X" "${args[@]}")" || die "探测 TARGET 失败（程序目录 $TGT_APP 是否存在？）"
    printf '%s\n' "$raw" | py mtprobe "$out" "$(py srcfield endpoint)" || die "解析 TARGET 探测结果失败"
    grep -q '"APP_OK": "1"' "$out" || die "TARGET 上没有程序目录 $TGT_APP"
}
# tkv KEY [探测结果文件]
tkv() { python3 -I -c 'import json,sys; print((json.load(open(sys.argv[1])).get("kv") or {}).get(sys.argv[2], ""))' "${2:-$RUN/tprobe.json}" "$1"; }

# fetch_target 目录：把 TARGET 的状态与账户（脱敏后）存到 目录/t-status.json、目录/t-accounts.json
fetch_target() {
    local dir="$1" endpoint
    mkdir -p "$dir" || return 1
    rx 'api GET /api/status' >"$dir/t-status.json" || return 1
    endpoint="$(python3 -I -c 'import json,sys; print((json.load(open(sys.argv[1])).get("proxy_pool") or {}).get("endpoint") or "")' "$dir/t-status.json")"
    rx 'api GET /api/accounts' | py sanitize "$dir/t-accounts.json" "$endpoint" || return 1
}

# ------------------------------------------------------------------------------------------- 出口 IP 测试
read -r -d '' R_IPTEST <<'EOF_R'
curl_ip "$1"
EOF_R

ip_test() {
    local port ports
    ports="$(py mfield sample_ports)"
    [[ -n "$ports" ]] || { warn "SOURCE 段没有可测试的端口"; return 1; }
    : >"$RUN/ip-src.txt"
    : >"$RUN/ip-tgt.txt"
    for port in $ports; do
        # 代理地址（含账号密码）只经管道传给 curl，不落盘、不进命令行
        py proxyconf "$port" | curl_ip "$port" >>"$RUN/ip-src.txt"
        py proxyconf "$port" | rxi "$R_IPTEST" "$port" >>"$RUN/ip-tgt.txt"
    done
    py ipcmp "$RUN/ip-src.txt" "$RUN/ip-tgt.txt" "$RUN/ip-result.json"
}

own_test() {
    local k n
    n="$(py mfield own_samples_n)"
    [[ "$n" =~ ^[0-9]+$ ]] && ((n > 0)) || { info "没有可用状态的账户设了自己的代理，不用测试"; return 0; }
    : >"$RUN/own-src.txt"
    : >"$RUN/own-tgt.txt"
    for ((k = 1; k <= n; k++)); do
        py mownproxyconf "$k" | curl_ip "$k" >>"$RUN/own-src.txt"
        py mownproxyconf "$k" | rxi "$R_IPTEST" "$k" >>"$RUN/own-tgt.txt"
    done
    py mownipcmp "$RUN/own-src.txt" "$RUN/own-tgt.txt" "$RUN/own-result.json"
}

# ------------------------------------------------------------------------------------------- 检查与方案（plan 与 apply 共用）
# autostart_scan：可能在 SOURCE 停止后把它拉起的其他自启配置（只列文件路径，不读内容）
autostart_scan() {
    local real d
    real="$(cd "$SRC_APP" && pwd -P)"
    for d in /etc/systemd/system /usr/lib/systemd/system /lib/systemd/system /etc/supervisor /etc/supervisord.d \
        /etc/supervisord.conf /www/server/panel/plugin/supervisor /etc/init.d /etc/rc.local; do
        [[ -e "$d" ]] || continue
        timeout 10 grep -rlsF -e "$SRC_APP" -e "$real" -- "$d" 2>/dev/null
    done | sort -u
}

split_lock_busy() {
    [[ -n "$SPLIT_LOCK_HELD" ]] && return 1 # apply/rollback 自己已经占着
    [[ -d "$SPLIT_STATE_ROOT" ]] || return 1
    ! flock -n "$SPLIT_STATE_ROOT/.lock" true 9>&- 8>&-
}

split_check() {
    local sp
    if split_lock_busy; then
        refuse "split-migrate 正在运行（plan/apply/rollback），等它结束后再运行"
        return 1
    fi
    if [[ -L "$SPLIT_STATE_ROOT/current" ]]; then
        sp="$(cat "$SPLIT_STATE_ROOT/current/state" 2>/dev/null)"
        if [[ "$sp" == "done" ]]; then
            ok "拆分迁移记录 $(readlink "$SPLIT_STATE_ROOT/current")（已完成）：apply 时屏蔽（改名为 current.merged-时间），合并 rollback 时改回"
        else
            refuse "拆分迁移还没完成（阶段：${sp:-未知}）：先完成（split-migrate.sh apply）或回滚（split-migrate.sh rollback）它"
            return 1
        fi
    elif [[ -e "$SPLIT_STATE_ROOT/current" ]]; then
        refuse "$SPLIT_STATE_ROOT/current 不是符号链接，请人工检查"
        return 1
    else
        info "没有拆分迁移记录（或已回滚），不需要屏蔽"
    fi
}

# plan_env_check：取 TARGET 现在的 .env（含机密，只放在 0600 文件里、用完即删），按 apply 的方法生成新 .env 并核对
plan_env_check() {
    local tenv="$RUN/tenv.plan" r=0 u
    u="$(py mfield union)"
    [[ -n "$u" ]] || { warn "没有合并后的端口段，跳过"; return 1; }
    rx 'if [[ -f .env ]]; then cat .env; fi' >"$tenv" || { rm -f "$tenv"; warn "读取 TARGET 的 .env 失败"; return 1; }
    # shellcheck disable=SC2086
    py mbuildenv "$tenv" "$RUN/tenv.start" "$RUN/tenv.final" $u || r=1
    rm -f "$tenv" "$RUN/tenv.start" "$RUN/tenv.final"
    return "$r"
}

# survey：检查 SOURCE、拆分记录、TARGET，计算合并方案，测试出口；返回 0=可以合并，3=有拒绝原因
survey() {
    local rc=0 r
    step "检查 SOURCE（$SRC_APP）"
    src_crontab >"$RUN/crontab.txt"
    autostart_scan >"$RUN/autostart.txt"
    py msrcscan "$RUN/crontab.txt" "$RUN/autostart.txt"
    r=$?
    rm -f "$RUN/crontab.txt"
    if ((r != 0)); then
        ((r == 3)) || die "SOURCE 检查出错"
        rc=3
        [[ "$(py srcfield mode)" == static && "$(py srcfield fixed)" == 1 ]] || return 3
    fi
    step "检查拆分迁移记录（$SPLIT_STATE_ROOT）"
    split_check || rc=3
    step "连接 TARGET（$TARGET:$TGT_APP，只读）"
    ssh_open
    # 随机标记文件（只在本机这次的运行目录里）：TARGET 读得到同一个文件 = TARGET 就是本机（用来拒绝“TARGET 指向本机同一个程序目录”）
    head -c 32 /dev/urandom | sha256sum | cut -c1-32 >"$RUN/same-machine-nonce" || die "写随机标记文件失败"
    target_probe "$RUN/tprobe.json" "$RUN/same-machine-nonce"
    rm -f "$RUN/same-machine-nonce"
    rm -f "$RUN/t-status.json" "$RUN/t-accounts.json"
    if [[ "$(tkv RUNNING)" == 1 ]]; then
        fetch_target "$RUN" || warn "读取 TARGET 状态失败"
    fi
    rx 'if [[ -f runtime/proxy-pool-fixed.json ]]; then cat runtime/proxy-pool-fixed.json; fi' >"$RUN/plan-tfixed.json" || rm -f "$RUN/plan-tfixed.json"
    ok "TARGET 已连接"
    step "计算合并方案"
    rx 'api GET /api/config' 2>/dev/null | py mselect "$RUN/tprobe.json"
    r=$?
    ((r == 0 || r == 3)) || die "计算合并方案出错"
    ((r == 0)) || rc=3
    step "预演 TARGET 的 .env（在本机生成并核对，不写到 TARGET）"
    if plan_env_check; then
        ok "TARGET .env 预演通过"
    else
        warn "TARGET .env 预演没通过（见上面）：apply 会在动手之前拒绝"
        rc=3
    fi
    step "从 SOURCE 与 TARGET 分别经代理测试出口 IP（$IP_URL，只显示状态码与 IP）"
    if ip_test; then
        ok "抽样端口从两台服务器出去的 IP 相同"
    else
        refuse "出口 IP 测试没通过：TARGET 经同一端口拿到的 IP 必须与 SOURCE 相同（检查代理商的 IP 白名单是否包含 TARGET 的公网 IP；出口 IP 服务本身不可用时用 IP_URL= 换一个）"
        rc=3
    fi
    own_test || rc=3
    step "容量与停机说明"
    py mcapacity
    return "$rc"
}

current_guard() {
    local p
    [[ -L "$STATE_ROOT/current" ]] || return 0
    RUN="$(readlink -f "$STATE_ROOT/current")"
    p="$(phase)"
    if [[ -f "$RUN/rb/started" ]]; then
        info "合并记录 $RUN 正在回滚（$(rb_progress)）；运行 bash $SELF rollback 把回滚做完"
    elif [[ "$p" == "done" ]]; then
        info "合并已完成（$RUN）；要撤销：bash $SELF rollback"
    else
        info "有进行中的 apply（$RUN，阶段：$p）；运行 bash $SELF apply 继续，或 bash $SELF rollback"
    fi
    return 1
}

cmd_plan() {
    current_guard || return 1
    RUN="$STATE_ROOT/plan"
    rm -rf "$RUN" && mkdir -p "$RUN" || die "无法创建 $RUN"
    local rc
    survey
    rc=$?
    echo
    if ((rc == 0)); then
        py msaveplan
        ok "plan 检查全部通过。apply 会按这个方案执行：bash $SELF apply"
        info "提醒：apply 时 TARGET 会重启一次（见上面的停机说明），SOURCE 停止后保持停止"
        info "提醒：apply/rollback 要运行几分钟，建议在 screen 或 tmux 里运行（例如 tmux new -s merge，断开后 tmux attach -t merge 回来）；即使 SSH 断开，脚本也会继续运行，输出同时记在运行目录的 apply.log / rollback.log"
    else
        warn "plan 有未通过的项目（见上面的 [拒绝] / [WARN]），apply 会拒绝执行。处理后重新运行 plan"
        return 1
    fi
}

# ------------------------------------------------------------------------------------------- apply 各步骤
# hint_for_phase：之后出错时按出错那一刻的实际状态给提示（见 die）
hint_for_phase() { DIE_HINT=@phase; }

# phase_hint_text：apply 停下时的说明（哪台服务器在运行、账户在哪、下一步）；按阶段标记与 SOURCE/TARGET 的实际进程判断
phase_hint_text() {
    local s_run=0 t_run t="" nohand
    src_running && s_run=1
    nohand="不要手动启动停着的服务器（./start.sh start）：要恢复运行请用 bash $SELF rollback；如果已经启动了，先运行 bash $SELF status 看清楚，再运行 apply（会重新检查、重新记录）或 rollback"
    if at_least target_started || [[ -f "$RUN/target_start_attempted" ]]; then
        t="SOURCE 已停止；TARGET 已装入合并后的文件。查明原因后运行 bash $SELF apply 继续；或运行 bash $SELF rollback 恢复到合并前（两边重新运行）"
    elif at_least target_stopped; then
        t="SOURCE 与 TARGET 都已停止（两边的账户此刻都不在运行）。运行 bash $SELF apply 继续（会启动 TARGET），或 bash $SELF rollback（两边恢复原样并重新运行）。$nohand"
    elif [[ -f "$RUN/target_stopping" ]]; then
        t_run="$(tgt_run_state)"
        if [[ "$t_run" == 1 ]]; then
            t="SOURCE 已停止（它的账户此刻不在任何服务器上运行）；TARGET 还在运行（它原有的账户照常运行）。处理上面的问题后运行 bash $SELF apply 继续，或 bash $SELF rollback（SOURCE 重新启动）"
        elif [[ "$t_run" == 0 ]]; then
            t="SOURCE 与 TARGET 都已停止（两边的账户此刻都不在运行）。运行 bash $SELF apply 继续（会启动 TARGET），或 bash $SELF rollback（两边恢复原样并重新运行）。$nohand"
        else
            t="SOURCE 已停止；TARGET 连不上，不确定它是否在运行。TARGET 能连上后运行 bash $SELF status 查看，再运行 apply 继续或 rollback"
        fi
    elif at_least source_stopped || [[ -f "$RUN/source_stopping" ]]; then
        if ((s_run)); then
            t="SOURCE 还在运行（账户在 SOURCE 上，TARGET 照常运行），但它的开机自启与守护可能已经取消。处理上面的问题后运行 bash $SELF apply 继续；或运行 bash $SELF rollback（恢复开机自启）"
        else
            t="SOURCE 已停止、开机自启已取消（SOURCE 的账户此刻不在任何服务器上运行），TARGET 照常运行。运行 bash $SELF apply 继续，或 bash $SELF rollback（SOURCE 重新启动、恢复开机自启）。$nohand"
        fi
    else
        t="还没有停止任何服务。修好原因后运行 bash $SELF apply 从停下的地方继续；或运行 bash $SELF rollback 撤销"
    fi
    if ((s_run)) && at_least source_stopped; then
        t="注意：SOURCE 现在在运行（合并停止它之后又被启动了）。$t"
    fi
    printf '%s' "$t"
}

# rewind_phase 阶段：把进度退回到某个阶段（下次从它之后的那一步重新做；不触发测试用的 MM_TEST_STOP_AFTER）
rewind_phase() {
    printf '%s\n' "$1" >"$RUN/state.tmp" && mv -f "$RUN/state.tmp" "$RUN/state" || die "写状态文件失败"
    printf 'rewind:%s %s\n' "$1" "$(date +%s)" >>"$RUN/times"
}

# stash_count：合并名单里已经移到 SOURCE 备份目录 .merge-migrate-TS/ 的账户目录数
stash_count() {
    local id root n=0
    [[ -f "$RUN/moved-dirs.tsv" ]] || { printf 0; return 0; }
    while IFS=$'\t' read -r id root; do
        [[ -d "$root/.merge-migrate-$TS/$id" ]] && n=$((n + 1))
    done <"$RUN/moved-dirs.tsv"
    printf '%s' "$n"
}

# src_snap_check any|partial|stashed：SOURCE 快照之后 SOURCE 的文件有没有变（SNAP_DIFF 是变化说明）。
# 返回 0 = 没变；4 = 有变化但不影响这一阶段；5 = 影响这一阶段（快照不能再用）
SNAP_DIFF=""
src_snap_check() {
    local rc
    SNAP_DIFF="$(py msrcfp check "$1")"
    rc=$?
    case "$rc" in 0 | 4 | 5) return "$rc" ;; esac
    die "检查 SOURCE 快照失败"
}

# resume_source_check：继续 apply 时，SOURCE 在“停止之后、移走账户目录之前”又被启动过：重新停止并重新快照
resume_source_check() {
    at_least source_stopped || return 0
    at_least source_stashed && return 0
    [[ "$(stash_count)" == 0 ]] || return 0 # 已经移走了一部分：由移动那一步检查
    if src_running; then
        warn "SOURCE 在合并停止它之后又被启动了（进程 $(src_pid)；SOURCE 的账户此刻在 SOURCE 上运行，账户目录还没有移走）"
        info "继续合并会重新执行“停止 SOURCE”：重新记录 SOURCE 的账户与端口、取消开机自启、停止并观察 ${QUIET_WAIT} 秒，然后重新快照"
        if ! confirm "重新停止 SOURCE 并继续合并？"; then
            DIE_HINT=""
            info "已取消：SOURCE 保持运行。要撤销合并（恢复 SOURCE 的开机自启与拆分记录）：bash $SELF rollback"
            exit 1
        fi
        rm -f "$RUN/s-accounts.pre.json"
        rewind_phase split_blocked
    elif at_least source_snapshotted; then
        src_snap_check any && return 0
        warn "SOURCE 在快照之后有变化（$SNAP_DIFF）：快照作废，重新快照（账户目录还没有移走）"
        rewind_phase source_stopped
    fi
}

do_backup() {
    hint_for_phase
    step "备份 SOURCE 的 crontab 与 .env，记下拆分迁移记录"
    mkdir -p "$RUN/backup/source" || die "无法创建备份目录"
    # 只写一次：之后的步骤会改 crontab
    if [[ ! -f "$RUN/backup/source/crontab.full" ]]; then
        src_crontab >"$RUN/backup/source/crontab.full.tmp" || die "读取 crontab 失败"
        py croncheck mine "$SRC_APP" <"$RUN/backup/source/crontab.full.tmp" >"$RUN/backup/source/crontab.mine" || die "解析 crontab 失败"
        mv -f "$RUN/backup/source/crontab.full.tmp" "$RUN/backup/source/crontab.full" || die "保存 crontab 失败"
    fi
    [[ -f "$RUN/backup/source/env" ]] || cp -p "$SRC_APP/.env" "$RUN/backup/source/env" || die "备份 SOURCE .env 失败"
    if [[ ! -f "$RUN/split-current" ]]; then
        if [[ -L "$SPLIT_STATE_ROOT/current" ]]; then
            printf '%s\t%s\n' "$(readlink "$SPLIT_STATE_ROOT/current")" "$(cat "$SPLIT_STATE_ROOT/current/state" 2>/dev/null)" >"$RUN/split-current.tmp"
        else
            : >"$RUN/split-current.tmp"
        fi
        mv -f "$RUN/split-current.tmp" "$RUN/split-current" || die "写状态文件失败"
    fi
    chmod -R go-rwx "$RUN"
    info "SOURCE 备份：$RUN/backup/source/（crontab 全部 $(wc -l <"$RUN/backup/source/crontab.full") 行，其中本目录的开机自启/守护 $(wc -l <"$RUN/backup/source/crontab.mine") 行；.env）"
    set_phase backed_up
}

do_split_block() {
    hint_for_phase
    step "屏蔽旧的拆分迁移记录（合并之后 split-migrate.sh rollback 不能再动那次拆分）"
    local rec cur
    rec="$(cut -f1 "$RUN/split-current")"
    if [[ -z "$rec" ]]; then
        info "没有拆分迁移记录，不需要屏蔽"
    elif [[ -L "$SPLIT_STATE_ROOT/current" ]]; then
        cur="$(readlink "$SPLIT_STATE_ROOT/current")"
        [[ -e "$SPLIT_STATE_ROOT/current.merged-$TS" || -L "$SPLIT_STATE_ROOT/current.merged-$TS" ]] &&
            die "拆分记录 current 又出现了（有人新做了拆分？），请人工检查 $SPLIT_STATE_ROOT"
        [[ "$cur" == "$rec" ]] || die "拆分记录 current 现在指向 $cur，不是检查时的 $rec（有人新做了拆分？），请人工检查"
        mv -T "$SPLIT_STATE_ROOT/current" "$SPLIT_STATE_ROOT/current.merged-$TS" || die "改名拆分记录失败"
    elif [[ -L "$SPLIT_STATE_ROOT/current.merged-$TS" ]]; then
        info "拆分记录上次已经屏蔽"
    else
        die "拆分迁移记录 $SPLIT_STATE_ROOT/current 不见了（有人回滚了拆分？），请人工检查"
    fi
    [[ -n "$rec" ]] && ok "拆分迁移记录已屏蔽：$SPLIT_STATE_ROOT/current → current.merged-$TS（合并 rollback 时改回）"
    set_phase split_blocked
}

# write_stop_mark：start.sh 的人为停止标记第一行写上说明（./start.sh status 会显示）
write_stop_mark() {
    local mark="$SRC_APP/run/stopped" line
    line="$(date '+%F %T') merge-migrate：全部账户已迁到新服务器 TARGET（$TARGET），本机保持停止（说明：$SRC_APP/MERGED-TO-NEW-SERVER.txt）"
    mkdir -p "$SRC_APP/run" || die "无法创建 $SRC_APP/run"
    { printf '%s\n' "$line"; [[ -f "$mark" ]] && tail -n +2 "$mark"; } >"$mark.mm-tmp" && mv -f "$mark.mm-tmp" "$mark" || die "写 $mark 失败"
}

# write_notice progress|final：SOURCE 程序目录里的说明文件
write_notice() {
    local f="$SRC_APP/MERGED-TO-NEW-SERVER.txt" stash="" n=0 root
    if [[ -f "$RUN/moved-dirs.tsv" ]]; then
        n="$(wc -l <"$RUN/moved-dirs.tsv")"
        while read -r root; do stash+="${stash:+、}$root/.merge-migrate-$TS/"; done < <(cut -f2 "$RUN/moved-dirs.tsv" | sort -u)
    else
        stash="账户目录下的 .merge-migrate-$TS/"
    fi
    {
        if [[ "$1" == final ]]; then
            printf '本机（SOURCE）的全部账户已于 %s 合并迁移到新服务器 %s（merge-migrate，记录 %s）。\n' "$(date '+%F %T')" "$TARGET" "$RUN"
        else
            printf '合并进行中（%s）：本机（SOURCE）的全部账户正在合并迁移到新服务器 %s（merge-migrate，记录 %s）。不要启动本机程序。\n' \
                "$(date '+%F %T')" "$TARGET" "$RUN"
        fi
        printf -- '- 本机程序已停止，并取消了开机自启与守护（等于执行了 ./start.sh disable；原来的 crontab 行保存在\n'
        printf -- '  %s/backup/source/crontab.mine）。\n' "$RUN"
        if at_least source_stashed; then
            printf -- '- 合并前的账户目录原样保存在：%s（%s 个账户；以点开头的目录程序不会载入）。\n' "$stash" "$n"
            printf -- '  这些是合并前的旧副本，账户现在在新服务器上运行：不要手动放回，否则同一账户会在两台服务器同时运行。\n'
            printf -- '- 本机账户目录里已经没有账户：即使有人执行 ./start.sh start，本机也不会运行任何账户。\n'
        else
            printf -- '- 账户目录接下来会移到：%s（备份，不删除；以点开头的目录程序不会载入）。\n' "$stash"
        fi
        printf -- '- 撤销合并（账户回到本机、本机重新运行、新服务器恢复原来的账户与端口段）：bash %s rollback\n' "$SELF"
        printf -- '- 查看状态：bash %s status\n' "$SELF"
    } >"$f.mm-tmp" && chmod 644 "$f.mm-tmp" && mv -f "$f.mm-tmp" "$f" || die "写 $f 失败"
}

# revived 说明：SOURCE 停止后又被别的方式拉起（列出 plan 时找到的自启候选）
revived() {
    local cand
    cand="$(py srcfield autostart_files) $(py srcfield cron_other)"
    cand="${cand## }"
    cand="${cand%% }"
    [[ -n "$cand" ]] || cand="plan 时没有找到候选；检查 systemd、supervisor、宝塔“进程守护”、别的脚本里的 ./start.sh start"
    die "SOURCE 停止后又被拉起（$1；不是本机 crontab 的守护）：$cand。先停用它，再运行 bash $SELF apply 继续（或 rollback）"
}

do_source_stop() {
    hint_for_phase
    step "停止 SOURCE 并取消它的开机自启与守护（SOURCE 停机开始）"
    local i n pid="" now
    # 停止前的账户记录必须是停止之前那一刻的：SOURCE 在运行时每次都重新记（上次停止没有成功、或停止后又被启动过）
    if src_running; then
        py msnapacc "$RUN/s-accounts.pre.json" "$HOLDER_WAIT" || die "记录 SOURCE 账户失败（还没有停止 SOURCE）"
    elif [[ ! -f "$RUN/s-accounts.pre.json" ]]; then
        warn "SOURCE 已经停止，用检查时的账户记录"
    fi
    mark_once source_stopping
    hint_for_phase
    (cd "$SRC_APP" && bash ./start.sh disable 2>&1 | redact | sed 's/^/  /') 9>&- 8>&-
    [[ -z "$(src_crontab | py croncheck mine "$SRC_APP")" ]] ||
        die "SOURCE 的 crontab 里仍有本目录的开机自启/守护行（./start.sh disable 没有生效）"
    ok "已取消 SOURCE 的开机自启、日志轮转与守护（原来的 $(wc -l <"$RUN/backup/source/crontab.mine") 行保存在 $RUN/backup/source/crontab.mine，rollback 时原样恢复）"
    pid="$(src_pid)"
    (cd "$SRC_APP" && bash ./start.sh stop 2>&1 | redact | sed 's/^/  /') 9>&- 8>&-
    for ((i = 0; i < STOP_WAIT; i++)); do
        now="$(src_pid)" || break
        [[ -n "$pid" && "$now" != "$pid" ]] && revived "新进程 $now"
        sleep 1
    done
    src_running && die "SOURCE 进程没有停止（等了 ${STOP_WAIT} 秒），查看 $SRC_APP/logs/aistudio2api.log"
    n=0
    for ((i = 0; i < 30; i++)); do
        n="$(src_cfx_count)"
        ((n == 0)) && break
        sleep 1
    done
    ((n == 0)) || die "SOURCE 还有 $n 个浏览器进程（$SRC_APP/runtime/camoufox/）没有退出"
    write_stop_mark
    ok "SOURCE 已停止（人为停止标记 $SRC_APP/run/stopped 已写上合并说明）"
    step "观察 ${QUIET_WAIT} 秒，确认 SOURCE 没有被别的方式拉起"
    for ((i = 0; i <= QUIET_WAIT; i += 5)); do
        if src_running || (($(src_cfx_count) > 0)); then
            revived "进程 $(src_pid)"
        fi
        ((i < QUIET_WAIT)) && sleep 5
    done
    write_notice progress
    set_phase source_stopped
    ok "SOURCE 保持停止（说明文件 $SRC_APP/MERGED-TO-NEW-SERVER.txt）"
}

do_source_snapshot() {
    hint_for_phase
    step "快照 SOURCE 停止后的固定分配表、proxy-pool.json、登记表、模型目录缓存索引，确定合并名单"
    gsrc || die "SOURCE 没有完全停止（见上面），不继续"
    local primary f
    mkdir -p "$RUN/snap/registries" "$RUN/snap/catalog" || die "无法创建快照目录"
    cp -p "$SRC_APP/runtime/proxy-pool-fixed.json" "$RUN/snap/source-fixed.json" || die "快照固定分配表失败"
    rm -f "$RUN/snap/source-pool.json"
    if [[ -f "$SRC_APP/runtime/proxy-pool.json" ]]; then cp -p "$SRC_APP/runtime/proxy-pool.json" "$RUN/snap/source-pool.json" || die "快照 proxy-pool.json 失败"; fi
    primary="$(src_primary)"
    for f in "${REGISTRY_FILES[@]}"; do
        rm -f "$RUN/snap/registries/$f"
        if [[ -f "$primary/$f" ]]; then cp -p "$primary/$f" "$RUN/snap/registries/$f" || die "快照 $f 失败"; fi
    done
    rm -f "$RUN/snap/catalog/index.json"
    if [[ -f "$SRC_APP/runtime/model-catalogs/index.json" ]]; then
        cp -p "$SRC_APP/runtime/model-catalogs/index.json" "$RUN/snap/catalog/index.json" || die "快照模型目录缓存索引失败"
    fi
    py mlocate "$(py srcfield auth_states)" || die "确定合并名单失败"
    # 人为停止标记被别人改写过（有人执行过 start/stop）时重新写上合并说明；然后记下 SOURCE 的指纹，之后每一步都核对快照还能不能用
    head -n 1 "$SRC_APP/run/stopped" 2>/dev/null | grep -q 'merge-migrate' || write_stop_mark
    py msrcfp save || die "记录 SOURCE 指纹失败"
    set_phase source_snapshotted
    ok "合并名单：$(wc -l <"$RUN/moved-dirs.tsv") 个账户目录（$RUN/moved.tsv：账户 ID、端口、类型）"
}

# refresh_snap_minor：快照之后只有不影响合并的变化（日志、人为停止标记、proxy-pool.json 等）：仍用快照，重新写上合并说明、重新记录指纹
refresh_snap_minor() {
    head -n 1 "$SRC_APP/run/stopped" 2>/dev/null | grep -q 'merge-migrate' || write_stop_mark
    py msrcfp save || die "记录 SOURCE 指纹失败"
}

# src_snap_guard：账户目录全部移走之后，核对 SOURCE 的固定分配表与快照相同（SOURCE 被启动过也没有账户可运行）
src_snap_guard() {
    local rc
    at_least source_snapshotted || return 0
    src_snap_check stashed
    rc=$?
    if ((rc == 5)); then
        DIE_HINT="SOURCE 的固定分配表在快照之后变了，不能确定每个账户最后用的端口。请人工检查（bash $SELF status）；要撤销合并运行 bash $SELF rollback"
        die "SOURCE 在快照之后有变化（$SNAP_DIFF）"
    elif ((rc == 4)); then
        warn "SOURCE 在账户目录移走之后被启动或改动过（$SNAP_DIFF）；它没有账户可运行，固定分配表没有变化：继续（仍用快照）"
        refresh_snap_minor
    fi
}

do_source_stash() {
    hint_for_phase
    step "把 SOURCE 全部账户目录移到账户目录下的 .merge-migrate-$TS/（备份，不删除；同一磁盘内改名，程序不会载入）"
    gsrc || die "SOURCE 没有完全停止（见上面），不移动账户目录"
    local id root n=0 moved rc
    moved="$(stash_count)"
    if ((moved == 0)); then
        src_snap_check any
        rc=$?
        if ((rc != 0)); then
            warn "SOURCE 在快照之后有变化（$SNAP_DIFF）：快照作废，重新快照（账户目录还没有移走）"
            do_source_snapshot
            step "把 SOURCE 全部账户目录移到账户目录下的 .merge-migrate-$TS/"
        fi
    else
        src_snap_check partial
        rc=$?
        if ((rc == 5)); then
            DIE_HINT="SOURCE 的部分账户在快照之后又在 SOURCE 上运行过，固定分配表/登记表/账户有变化，这次合并的快照不能再用。运行 bash $SELF rollback（已移走的账户目录放回 SOURCE，SOURCE 按它现在的分配表重新运行并核对端口），之后重新运行 plan 与 apply"
            die "SOURCE 在部分账户目录（$moved 个）移走之后又被启动或改动过（$SNAP_DIFF）"
        elif ((rc == 4)); then
            warn "SOURCE 在快照之后被启动或改动过（$SNAP_DIFF），固定分配表、登记表、账户目录没有变化：继续（仍用快照）"
            refresh_snap_minor
        fi
    fi
    : >"$RUN/stashing" || die "写状态文件失败"
    while IFS=$'\t' read -r id root; do
        mkdir -p "$root/.merge-migrate-$TS" || die "无法创建 $root/.merge-migrate-$TS"
        if [[ -d "$root/.merge-migrate-$TS/$id" ]]; then
            [[ -e "$root/$id" ]] && die "账户 $id 同时在原位置和备份目录里，请人工检查"
            continue
        fi
        [[ -d "$root/$id" ]] || die "账户目录不见了：$root/$id"
        mv "$root/$id" "$root/.merge-migrate-$TS/$id" || die "移动 $root/$id 失败"
        n=$((n + 1))
        [[ -n "${MM_TEST_DIE_STASH:-}" ]] && ((n >= MM_TEST_DIE_STASH)) && die "测试：移动 $n 个账户目录后停下"
    done <"$RUN/moved-dirs.tsv"
    set_phase source_stashed
    gsrc || die "移动后检查没通过"
    write_notice progress
    ok "已移动 $n 个账户目录（共 $(wc -l <"$RUN/moved-dirs.tsv") 个）；SOURCE 账户目录里已经没有账户"
}

read -r -d '' R_MSTAGE_PREP <<'EOF_R'
# 参数：暂存目录；清空后重建（重新传输时）。TARGET 可以在运行：暂存目录以点开头，程序不会载入
case "$1" in */.merge-migrate-*) ;; *) echo "暂存目录名不对" >&2; exit 1 ;; esac
rm -rf "$1" && mkdir -p "$1"
EOF_R

read -r -d '' R_UNTAR <<'EOF_R'
# 参数：目标目录 是否gzip；标准输入为 tar
mkdir -p "$1" && cd "$1" || exit 1
if [[ "$2" == 1 ]]; then gzip -dc | tar -xpf -; else tar -xpf -; fi
EOF_R

read -r -d '' R_SHACHECK <<'EOF_R'
cd "$1" || exit 1
sha256sum -c --quiet - || { echo "TARGET 上的文件校验不一致" >&2; exit 1; }
EOF_R

tstage_path() {
    if [[ -f "$RUN/tstage" ]]; then cat "$RUN/tstage"; else printf '%s/.merge-migrate-%s' "$(tkv PRIMARY)" "$TS"; fi
}

do_transfer() {
    hint_for_phase
    local tprimary tstage gz=0 root list id r2 f files=0
    gsrc || die "SOURCE 没有完全停止（见上面），不把账户传到 TARGET"
    src_snap_guard
    ssh_open
    target_probe "$RUN/tprobe.xfer.json"
    py mcollide "$RUN/tprobe.xfer.json" || die "TARGET 检查没通过（TARGET 没有改动）"
    tprimary="$(tkv PRIMARY "$RUN/tprobe.xfer.json")"
    [[ -n "$tprimary" && "$tprimary" == "$(tkv PRIMARY)" ]] || die "TARGET 的账户目录与检查时不同（$(tkv PRIMARY) → $tprimary），TARGET 没有改动"
    tstage="$tprimary/.merge-migrate-$TS"
    printf '%s\n' "$tstage" >"$RUN/tstage"
    step "把 SOURCE 全部账户的凭据文件传到 TARGET 的暂存目录（$tstage；TARGET 照常运行，程序不会载入以点开头的目录）"
    [[ "$(tkv HAVE_gzip)" == 1 ]] && command -v gzip >/dev/null 2>&1 && gz=1
    rx "$R_MSTAGE_PREP" "$tstage" || die "TARGET 暂存目录准备失败"
    rm -f "$RUN/xfer-"*.list
    : >"$RUN/xfer.sha256"
    while read -r root; do
        list="$RUN/xfer-$(printf '%s' "$root" | sha256sum | cut -c1-8).list"
        : >"$list"
        while IFS=$'\t' read -r id r2; do
            [[ "$r2" == "$root" ]] || continue
            for f in "${WHITELIST_FILES[@]}"; do
                [[ -f "$root/.merge-migrate-$TS/$id/$f" ]] && printf '%s/%s\n' "$id" "$f" >>"$list"
            done
        done <"$RUN/moved-dirs.tsv"
        [[ -s "$list" ]] || continue
        (cd "$root/.merge-migrate-$TS" && xargs -d '\n' sha256sum <"$list") >>"$RUN/xfer.sha256" || die "计算校验和失败"
        if ((gz)); then
            tar -C "$root/.merge-migrate-$TS" -cf - -T "$list" | gzip -1 | rxi "$R_UNTAR" "$tstage" 1 || die "传输失败"
        else
            tar -C "$root/.merge-migrate-$TS" -cf - -T "$list" | rxi "$R_UNTAR" "$tstage" 0 || die "传输失败"
        fi
        files=$((files + $(wc -l <"$list")))
    done < <(cut -f2 "$RUN/moved-dirs.tsv" | sort -u)
    rxi "$R_SHACHECK" "$tstage" <"$RUN/xfer.sha256" || die "TARGET 上的文件与 SOURCE 不一致"
    # 模型目录缓存的 blob（按内容命名，只增不改）
    rm -rf "$RUN/tgt/catalog-pre" && mkdir -p "$RUN/tgt/catalog-pre" || die "无法创建目录"
    if [[ -f "$RUN/snap/catalog/index.json" ]]; then
        py mergecat "$RUN/snap/catalog/index.json" /nonexistent "$RUN/tgt/catalog-pre" "$SRC_APP/runtime/model-catalogs/blobs" >/dev/null ||
            die "整理模型目录缓存失败"
    fi
    if [[ -s "$RUN/tgt/catalog-pre/blobs.list" ]]; then
        tar -C "$SRC_APP/runtime/model-catalogs/blobs" -cf - -T "$RUN/tgt/catalog-pre/blobs.list" |
            rxi "$R_UNTAR" "$tstage/.catalog-blobs" 0 || die "传输模型目录缓存失败"
    fi
    set_phase transferred
    ok "已传输 $files 个文件，TARGET 上逐个校验 sha256 一致"
}

read -r -d '' R_MBACKUP <<'EOF_R'
# 备份 TARGET 上会被改动的文件到 merge-migrate-backup-TS/（只写一次），index.tsv 记录每个文件原来是否存在；打包输出到标准输出
b="$BK"
[[ -z "$(tpid)" ]] || [[ -f "$b/index.tsv" ]] || { echo "TARGET 上的程序正在运行，不备份" >&2; exit 1; }
if [[ ! -f "$b/index.tsv" ]]; then
    mkdir -p "$b/files" || exit 1
    p="$(primary)"
    i=0
    : >"$b/index.tsv.tmp"
    for f in "$T_APP/.env" "$T_APP/runtime/proxy-pool-fixed.json" "$T_APP/runtime/proxy-pool.json" \
        "$T_APP/runtime/model-catalogs/index.json" "$p/.disable-reasons.json" "$p/.auth-required.json" \
        "$p/.permission-denied.json" "$p/.org-disabled.json" "$p/.onboarding.json"; do
        i=$((i + 1))
        if [[ -f "$f" ]]; then
            cp -p "$f" "$b/files/$i" || exit 1
            printf '%s\tpresent\t%s\n' "$f" "$i" >>"$b/index.tsv.tmp"
        else
            printf '%s\tabsent\t%s\n' "$f" "$i" >>"$b/index.tsv.tmp"
        fi
    done
    # 记下备份时日志的大小与人为停止标记的摘要：之后据此判断 TARGET 在备份之后有没有被启动过
    if [[ -f logs/aistudio2api.log ]]; then stat -c %s logs/aistudio2api.log >"$b/log.size"; else echo 0 >"$b/log.size"; fi
    if [[ -f run/stopped ]]; then sha256sum <run/stopped | cut -c1-64 >"$b/stopped.sha"; else echo none >"$b/stopped.sha"; fi
    mv "$b/index.tsv.tmp" "$b/index.tsv" || exit 1
    chmod -R go-rwx "$b"
fi
tar -C "$b" -cf - index.tsv files
EOF_R

read -r -d '' R_MBKCHECK <<'EOF_R'
# 装入合并文件之前：TARGET 的文件与备份是否相同、备份之后有没有被启动过（只输出键名与 TARGET 上的路径）
b="$BK"
if tpid >/dev/null; then echo "RUNNING=1"; else echo "RUNNING=0"; fi
[[ -f "$b/install-started" ]] && { echo "INSTALLING=1"; exit 0; }
[[ -f "$b/index.tsv" ]] || { echo "NOBACKUP=1"; exit 0; }
while IFS=$'\t' read -r f state n; do
    if [[ "$state" == present ]]; then
        if [[ ! -f "$f" ]]; then
            echo "CHANGED=$f"
        elif [[ "$(sha256sum <"$f" | cut -c1-64)" != "$(sha256sum <"$b/files/$n" | cut -c1-64)" ]]; then
            echo "CHANGED=$f"
        fi
    elif [[ -e "$f" ]]; then
        echo "CHANGED=$f"
    fi
done <"$b/index.tsv"
if [[ -f "$b/log.size" ]]; then
    cur=0
    [[ -f logs/aistudio2api.log ]] && cur="$(stat -c %s logs/aistudio2api.log)"
    [[ "$cur" == "$(cat "$b/log.size")" ]] || echo "LOG=changed"
fi
if [[ -f "$b/stopped.sha" ]]; then
    cur=none
    [[ -f run/stopped ]] && cur="$(sha256sum <run/stopped | cut -c1-64)"
    [[ "$cur" == "$(cat "$b/stopped.sha")" ]] || echo "MARK=changed"
fi
EOF_R

read -r -d '' R_MRESTORE <<'EOF_R'
# 按备份恢复 TARGET 文件（原来没有的删掉）
b="$BK"
[[ -z "$(tpid)" ]] || { echo "TARGET 上的程序正在运行" >&2; exit 1; }
[[ -f "$b/index.tsv" ]] || { echo "TARGET 上没有备份 $b" >&2; exit 1; }
while IFS=$'\t' read -r f state n; do
    if [[ "$state" == present ]]; then
        mkdir -p "$(dirname "$f")" && cp -p "$b/files/$n" "$f.sm-tmp" && mv -f "$f.sm-tmp" "$f" || exit 1
    else
        rm -f "$f"
    fi
done <"$b/index.tsv"
echo "TARGET 文件已按备份恢复（.env、固定分配表、proxy-pool.json、登记表、模型目录缓存索引）"
EOF_R

read -r -d '' R_STOP <<'EOF_R'
if tpid >/dev/null; then bash ./start.sh stop 2>&1 | redact; fi
for ((i = 0; i < 60; i++)); do tpid >/dev/null || { echo "TARGET 已停止"; exit 0; }; sleep 1; done
echo "TARGET 进程仍在运行" >&2
exit 1
EOF_R

# tgt_backup_file 原路径：TARGET 备份里这个文件在本机的拷贝（原来不存在时输出空）
tgt_backup_file() {
    awk -F '\t' -v f="$1" '$1 == f && $2 == "present" { print $3 }' "$RUN/backup/target/index.tsv" |
        while read -r n; do printf '%s' "$RUN/backup/target/files/$n"; done
}

# target_fresh_or_redo：装入合并文件之前（TARGET 的文件还是它自己的），TARGET 在被合并停止之后又被启动过、文件或账户目录有变化时，
# 备份与停止前的账户记录都作废：重新记录、重新停止、重新备份（TARGET 在运行时先确认）
target_fresh_or_redo() {
    local out line running=0 changed=()
    out="$(rx "$R_MBKCHECK")" || die "检查 TARGET 失败（还没有装入任何合并文件）"
    grep -qx 'INSTALLING=1' <<<"$out" && return 0
    grep -qx 'RUNNING=1' <<<"$out" && running=1
    grep -qx 'NOBACKUP=1' <<<"$out" && changed+=("TARGET 上没有备份")
    while IFS= read -r line; do [[ -n "$line" ]] && changed+=("$line 与备份不同"); done < <(sed -n 's/^CHANGED=//p' <<<"$out")
    grep -qx 'LOG=changed' <<<"$out" && changed+=("日志有新内容（程序运行过）")
    grep -qx 'MARK=changed' <<<"$out" && changed+=("人为停止标记被改写（有人执行过 start/stop）")
    if ((running == 0)); then
        target_probe "$RUN/tprobe.recheck.json"
        py mdirsame "$RUN/tprobe.stop.json" "$RUN/tprobe.recheck.json" || changed+=("账户目录有增减")
    fi
    ((running == 0 && ${#changed[@]} == 0)) && return 0
    if ((running)); then
        warn "TARGET 在合并停止它之后又被启动了（TARGET 原有的账户此刻在 TARGET 上运行；合并文件还没有装入）"
        info "继续合并会重新执行“停止 TARGET”：重新记录 TARGET 的账户与端口、停止、重新备份，然后再装入（TARGET 再停机一次）"
        if ! confirm "重新停止 TARGET 并继续合并？"; then
            DIE_HINT=""
            info "已取消：TARGET 保持运行，SOURCE 保持停止。运行 bash $SELF apply 继续，或 bash $SELF rollback 撤销合并（SOURCE 重新运行）"
            exit 1
        fi
        rm -f "$RUN/t-accounts.pre.json" "$RUN/t-status.pre.json"
    else
        warn "TARGET 在合并停止它之后有变化：$(printf '%s；' "${changed[@]}" | sed 's/；$//')"
        info "合并文件还没有装入：备份作废，重新记录 TARGET 的账户目录与文件、重新备份，再生成合并文件"
    fi
    rx 'rm -rf "$BK/index.tsv" "$BK/files" "$BK/log.size" "$BK/stopped.sha" "$BK/new" "$BK/placing.list"' || die "清理 TARGET 上作废的备份失败"
    rm -rf "$RUN/backup/target" "$RUN/backup/target.tar" "$RUN/installing" "$RUN/tgt/new"
    do_target_stop
}

do_target_stop() {
    hint_for_phase
    local stamp i
    gsrc || die "SOURCE 没有完全停止（见上面），不停止 TARGET"
    src_snap_guard
    ssh_open
    # 停止前的账户记录必须是停止之前那一刻的：TARGET 在运行时每次都重新记
    if rx 'tpid >/dev/null'; then
        step "记下 TARGET 停止前的账户与端口（先等 TARGET 上没有正在登录/导入的新账户）"
        for ((i = 0; ; i += 3)); do
            fetch_target "$RUN/tpre" || die "读取 TARGET 状态失败（TARGET 还没有停止）"
            [[ "$(py mreserved "$RUN/tpre/t-status.json")" == 0 ]] && break
            ((i < HOLDER_WAIT)) || die "等了 ${HOLDER_WAIT} 秒 TARGET 仍有新账户正在登录/导入（TARGET 还没有停止）"
            sleep 3
        done
        stamp="$(date +%s)"
        fetch_target "$RUN/tpre" || die "读取 TARGET 状态失败（TARGET 还没有停止）"
        cp -p "$RUN/tpre/t-status.json" "$RUN/t-status.pre.json" &&
            py mstamp "$RUN/tpre/t-accounts.json" "$RUN/t-accounts.pre.json" "$stamp" || die "保存 TARGET 账户记录失败"
    elif [[ ! -f "$RUN/t-accounts.pre.json" ]]; then
        warn "TARGET 已经停止，用检查时的账户记录"
        py mstamp "$RUN/t-accounts.json" "$RUN/t-accounts.pre.json" 0 || die "保存 TARGET 账户记录失败"
    fi
    target_probe "$RUN/tprobe.prestop.json"
    py mcollide "$RUN/tprobe.prestop.json" || die "TARGET 检查没通过（TARGET 还没有停止）"
    mark_once target_stopping
    hint_for_phase
    step "停止 TARGET（TARGET 停机开始；从这里到 TARGET 启动，两台服务器都停着）"
    rx "$R_STOP" || die "停止 TARGET 失败，请手动在 TARGET 上执行 cd $TGT_APP && ./start.sh stop 后再运行 apply"
    target_probe "$RUN/tprobe.stop.json"
    py mcollide "$RUN/tprobe.stop.json" || die "TARGET 检查没通过"
    [[ "$(tkv RUNNING "$RUN/tprobe.stop.json")" == 0 ]] || die "TARGET 停止后又被拉起"
    mkdir -p "$RUN/backup" || die "无法创建备份目录"
    rx "$R_MBACKUP" >"$RUN/backup/target.tar" || die "备份 TARGET 文件失败"
    rm -rf "$RUN/backup/target" && mkdir -p "$RUN/backup/target" && tar -C "$RUN/backup/target" -xf "$RUN/backup/target.tar" ||
        die "解开 TARGET 备份失败"
    info "TARGET 备份：TARGET 上 $BKDIR/，并拷了一份到本机 $RUN/backup/target/"
    set_phase target_stopped
    ok "TARGET 已停止并备份"
}

read -r -d '' R_MINSTALL <<'EOF_R'
# 参数：暂存目录 新文件目录 [测试：放入几个后停下]。装好 .env、固定分配表、proxy-pool.json、登记表、模型目录缓存，最后把账户目录放进账户目录。
# 可以重复运行：placing.list 记下要放的账户；已经放进账户目录的跳过
stage="$1"; new="$2"; die_after="${3:-}"; p="$(primary)"; done_mark="$BK/installed"; list="$BK/placing.list"
[[ -z "$(tpid)" ]] || { echo "TARGET 上的程序正在运行，停止" >&2; exit 1; }
[[ -f "$new/env.start" && -f "$new/proxy-pool-fixed.json" && -f "$new/count" ]] || { echo "TARGET 上缺少合并文件" >&2; exit 1; }
install_all() {
    install_file "$new/env.start" "$T_APP/.env" || return 1
    install_file "$new/proxy-pool-fixed.json" "$T_APP/runtime/proxy-pool-fixed.json" || return 1
    if [[ -f "$new/proxy-pool.json" ]]; then install_file "$new/proxy-pool.json" "$T_APP/runtime/proxy-pool.json" || return 1; fi
    for f in "$new"/reg/.[a-z]*.json; do
        [[ -f "$f" ]] || continue
        install_file "$f" "$p/$(basename "$f")" || return 1
    done
    if [[ -f "$new/catalog/index.json" ]]; then
        mkdir -p "$T_APP/runtime/model-catalogs/blobs" || return 1
        if [[ -d "$stage/.catalog-blobs" ]]; then
            for f in "$stage"/.catalog-blobs/*.json; do
                [[ -f "$f" ]] || continue
                [[ -e "$T_APP/runtime/model-catalogs/blobs/$(basename "$f")" ]] || cp -p "$f" "$T_APP/runtime/model-catalogs/blobs/" || return 1
            done
        fi
        install_file "$new/catalog/index.json" "$T_APP/runtime/model-catalogs/index.json" || return 1
    fi
}
if [[ -f "$done_mark" && ! -d "$stage" ]]; then
    install_all || exit 1
    echo "TARGET：账户目录上次已经放好；.env、固定分配表、登记表已重新装好"
    exit 0
fi
[[ -d "$stage" ]] || { echo "TARGET 上没有暂存目录 $stage" >&2; exit 1; }
if [[ ! -f "$list" ]]; then
    for d in "$stage"/*/; do
        d="${d%/}"; n="${d##*/}"
        [[ -d "$d" && "$n" != .* ]] && printf '%s\n' "$n"
    done >"$list.tmp"
    want="$(tr -cd '0-9' <"$new/count")"; got="$(wc -l <"$list.tmp" | tr -d ' ')"
    [[ "$got" == "$want" ]] || { echo "TARGET 暂存目录里有 $got 个账户目录，应为 $want 个" >&2; rm -f "$list.tmp"; exit 1; }
    mv "$list.tmp" "$list" || exit 1
fi
while read -r id; do
    if [[ -d "$stage/$id" ]]; then
        while read -r r; do
            if [[ -e "$r/$id" ]]; then echo "TARGET 上已经有账户目录 $r/$id（同一个账户不能同时在两台服务器）" >&2; exit 1; fi
        done < <(roots)
    elif [[ ! -d "$p/$id" ]]; then
        echo "账户 $id 既不在暂存目录也不在 TARGET 账户目录里" >&2
        exit 1
    fi
done <"$list"
# 从这里开始 TARGET 的文件被改动（回滚按备份恢复；在这之前 TARGET 的文件还是它自己的）
[[ -f "$BK/install-started" ]] || : >"$BK/install-started" || exit 1
install_all || exit 1
mkdir -p "$p" || exit 1
n=0
while read -r id; do
    [[ -d "$stage/$id" ]] || continue
    mv "$stage/$id" "$p/$id" || exit 1
    n=$((n + 1))
    if [[ -n "$die_after" ]] && ((n >= die_after)); then echo "测试：放入 $n 个账户目录后停下" >&2; exit 1; fi
done <"$list"
: >"$done_mark" || exit 1
rm -rf "$stage/.catalog-blobs"
rmdir "$stage" 2>/dev/null
echo "TARGET：已装好 .env（AUTO_START 暂时为 false）、合并后的固定分配表、proxy-pool.json、登记表；这次放入 $n 个账户目录到 $p（合并名单共 $(wc -l <"$list" | tr -d ' ') 个）"
EOF_R

do_target_prepare() {
    hint_for_phase
    local tprimary tstage newdir b f u u0 u1 tenv
    gsrc || die "SOURCE 没有完全停止（见上面），不装入 TARGET"
    src_snap_guard
    ssh_open
    target_fresh_or_redo
    u="$(py mfield union)"
    read -r u0 u1 <<<"$u"
    step "生成 TARGET 合并后的文件：固定分配表（两边原样合并，端口段 $u0-$u1）、proxy-pool.json、登记表、模型目录缓存索引、.env（只改端口段）"
    tprimary="$(tkv PRIMARY "$RUN/tprobe.stop.json")"
    tstage="$(tstage_path)"
    newdir="$BKDIR/new"
    rm -rf "$RUN/tgt/new" "$RUN/tgt/regbase" && mkdir -p "$RUN/tgt/new/reg" "$RUN/tgt/new/catalog" "$RUN/tgt/regbase" || die "无法创建目录"
    b="$(tgt_backup_file "$TGT_APP/runtime/proxy-pool-fixed.json")"
    py mergefixed "$RUN/snap/source-fixed.json" "${b:--}" "$RUN/tgt/new/proxy-pool-fixed.json" || die "生成合并后的固定分配表失败"
    b="$(tgt_backup_file "$TGT_APP/runtime/proxy-pool.json")"
    f="$RUN/snap/source-pool.json"
    [[ -f "$f" ]] || f="-"
    py mergepool "$f" "${b:--}" "$RUN/tgt/new/proxy-pool.json" || die "合并 proxy-pool.json 失败"
    for f in "${REGISTRY_FILES[@]}"; do
        b="$(tgt_backup_file "$tprimary/$f")"
        if [[ -n "$b" ]]; then cp -p "$b" "$RUN/tgt/regbase/$f" || die "复制登记表失败"; fi
    done
    py mergereg "$RUN/snap/registries" "$RUN/tgt/regbase" "$RUN/tgt/new/reg" || die "合并登记表失败"
    if [[ -f "$RUN/snap/catalog/index.json" ]]; then
        py mergecat "$RUN/snap/catalog/index.json" "$(tgt_backup_file "$TGT_APP/runtime/model-catalogs/index.json")" \
            "$RUN/tgt/new/catalog" "$SRC_APP/runtime/model-catalogs/blobs" || die "合并模型目录缓存失败"
    fi
    rm -rf "$RUN/tgt/new/catalog/blobs" "$RUN/tgt/new/catalog/blobs.list"
    tenv="$(tgt_backup_file "$TGT_APP/.env")"
    [[ -n "$tenv" ]] || die "TARGET 没有 .env"
    py mbuildenv "$tenv" "$RUN/tgt/new/env.start" "$RUN/tgt/new/env.final" "$u0" "$u1" || die "生成 TARGET .env 失败"
    wc -l <"$RUN/moved-dirs.tsv" | tr -d ' ' >"$RUN/tgt/new/count"
    gsrc || die "SOURCE 没有完全停止（见上面），不装入 TARGET"
    tar -C "$RUN/tgt/new" -cf - . | rxi 'rm -rf "$1" && mkdir -p "$1" && tar -C "$1" -xpf - && chmod -R go-rwx "$1"' "$newdir" ||
        die "传输 TARGET 合并文件失败"
    : >"$RUN/installing" || die "写状态文件失败"
    step "装入 TARGET：.env（端口段 $u0-$u1，AUTO_START 暂时为 false）、合并后的分配表与登记表，最后把 $(cat "$RUN/tgt/new/count") 个账户目录放进 TARGET 账户目录"
    rx "$R_MINSTALL" "$tstage" "$newdir" ${MM_TEST_DIE_PLACE:+"$MM_TEST_DIE_PLACE"} || die "TARGET 安装失败"
    set_phase target_prepared
    ok "TARGET 已装好（.env 的 AUTO_START 暂时为 false：先启动进程、逐个核对端口，核对通过才启动生成服务）"
}

read -r -d '' R_MSTART <<'EOF_R'
# 参数：等待秒数 日志位置文件
of="${2:-$BK/log.offset}"
mkdir -p "$(dirname "$of")" || exit 1
if [[ -f logs/aistudio2api.log ]]; then stat -c %s logs/aistudio2api.log >"$of"; else echo 0 >"$of"; fi
bash ./start.sh start 2>&1 | redact
p="$(tpid)" || { echo "TARGET 进程没有起来" >&2; exit 1; }
for ((i = 0; i < ${1:-600}; i += 2)); do
    if api GET /api/status >/dev/null; then echo "TARGET 管理接口已就绪（进程 $p）"; exit 0; fi
    tpid >/dev/null || { echo "TARGET 进程已退出" >&2; exit 1; }
    sleep 2
done
echo "等待 TARGET 管理接口超时" >&2
exit 1
EOF_R

read -r -d '' R_CLEARMARK <<'EOF_R'
# TARGET 在运行时去掉人为停止标记 run/stopped：start.sh 拉起进程后才删它，中途被打断会留下，之后守护就不会在 TARGET 崩溃时拉起它
tpid >/dev/null || { echo "TARGET 没有在运行" >&2; exit 1; }
if [[ -f run/stopped ]]; then
    rm -f run/stopped || exit 1
    echo "TARGET：去掉了遗留的人为停止标记 run/stopped（守护恢复照看）"
fi
exit 0
EOF_R

read -r -d '' R_MLOG <<'EOF_R'
of="${1:-$BK/log.offset}"
o="$(cat "$of" 2>/dev/null || echo 0)"
[[ -f logs/aistudio2api.log ]] || exit 0
tail -c +$((o + 1)) logs/aistudio2api.log | grep -aE 'IP 池固定分配已开启|原因=端口段变化|IP 池端口段变化|固定分配记录读取失败' | redact | cut -c1-400 | head -n 20
EOF_R

read -r -d '' R_AUTOSTART <<'EOF_R'
# 参数：AUTO_START 最终那一行（空 = 删掉这一行）；只改这一行，改完读回核对
f="$T_APP/.env"
grep -vE '^[[:space:]]*(export[[:space:]]+)?AUTO_START[[:space:]]*=' "$f" >"$f.sm-tmp"
[[ -n "$1" ]] && printf '%s\n' "$1" >>"$f.sm-tmp"
chmod 600 "$f.sm-tmp" && mv -f "$f.sm-tmp" "$f" || exit 1
n="$(grep -cE '^[[:space:]]*(export[[:space:]]+)?AUTO_START[[:space:]]*=' "$f")"
if [[ -n "$1" ]]; then
    [[ "$n" == 1 ]] && grep -qxF -- "$1" "$f" || { echo "TARGET .env 的 AUTO_START 读回来不对" >&2; exit 1; }
else
    [[ "$n" == 0 ]] || { echo "TARGET .env 里还有 AUTO_START" >&2; exit 1; }
fi
echo "TARGET .env 的 AUTO_START 已改为：${1:-（删除这一行，按默认 true）}"
EOF_R

read -r -d '' R_MENVFINAL <<'EOF_R'
# 参数：最终 .env 文件 启动用 .env 的 sha256：TARGET 的 .env 还是启动用的版本时整份换成最终版本；已经是最终版本时不动；
# 被别人改过时返回 3（调用方只改 AUTO_START 这一行）
cur="$(sha256sum .env 2>/dev/null | cut -c1-64)"
fin="$(sha256sum "$1" 2>/dev/null | cut -c1-64)"
[[ -n "$fin" ]] || { echo "TARGET 上没有 $1" >&2; exit 1; }
[[ "$cur" == "$fin" ]] && { echo "TARGET .env 已经是最终版本"; exit 0; }
[[ "$cur" == "$2" ]] || exit 3
install_file "$1" "$T_APP/.env" || exit 1
echo "TARGET .env 已换成最终版本（AUTO_START 恢复为原来的写法）"
EOF_R

# verify_target pre|post|rbtarget [核对名单]：核对 TARGET；软失败（还在载入）时重试
verify_target() {
    local stage="$1" ports="${2:-}" deadline=$((SECONDS + START_WAIT)) rc final dir="$RUN/verify"
    while :; do
        final=""
        ((SECONDS >= deadline)) && final=1
        if fetch_target "$dir"; then
            if [[ "$stage" == post ]]; then
                SM_FINAL="$final" py mverify post "$dir/t-status.json" "$dir/t-accounts.json" </dev/null
            else
                rx 'api GET /api/config' | SM_FINAL="$final" py mverify "$stage" "$dir/t-status.json" "$dir/t-accounts.json" "$ports"
            fi
            rc=$?
            ((rc == 0)) && return 0
            ((rc == 6)) || return 1
        fi
        ((SECONDS < deadline)) || return 1
        sleep 5
    done
}

target_fail() {
    warn "$1"
    warn "正在停止 TARGET（保证账户不会用错端口）"
    rx "$R_STOP" || warn "停止 TARGET 失败，请立即手动在 TARGET 上执行 cd $TGT_APP && ./start.sh stop"
    DIE_HINT="TARGET 已停止（保证账户不会用错端口）。SOURCE 也是停止状态。运行 bash $SELF rollback 恢复到合并前（两边重新运行）；或查明原因后运行 bash $SELF apply 继续"
    die "TARGET 核对没有通过"
}

gen_fail() {
    DIE_HINT="TARGET 进程在运行、生成服务停止，账户端口已逐个核对无误（不会用错 IP）。查看 TARGET 的 $TGT_APP/logs/aistudio2api.log，修好后运行 bash $SELF apply 继续；或运行 bash $SELF rollback"
    die "$1"
}

# log_check_m [日志位置文件] [端口段]：TARGET 这次启动的日志里固定分配的汇总行
log_check_m() {
    local lines of="${1:-$BKDIR/log.offset}" rng="${2:-}" fail="${3:-target_fail}" last
    [[ -n "$rng" ]] || rng="$(py mfield union | tr ' ' '-')"
    lines="$(rx "$R_MLOG" "$of")"
    [[ -n "$lines" ]] && printf '%s\n' "$lines" | sed 's/^/  日志：/'
    if printf '%s' "$lines" | grep -q '固定分配记录读取失败'; then
        "$fail" "TARGET 读不出装入的固定分配表（日志“IP 池固定分配记录读取失败”），账户会被重新分配端口"
    fi
    if printf '%s' "$lines" | grep -q '原因=端口段变化'; then
        "$fail" "TARGET 日志里有账户因端口段变化被换了端口"
    fi
    if printf '%s' "$lines" | grep -q 'IP 池端口段变化'; then
        "$fail" "TARGET 日志显示端口段发生了变化（分配表的端口段与配置不同）"
    fi
    if printf '%s' "$lines" | grep 'IP 池固定分配已开启' | grep -vq '沿用分配表'; then
        "$fail" "TARGET 没有沿用装入的固定分配表（日志是首次分配“IP 池固定分配已开启 | 端口=…”）"
    fi
    last="$(printf '%s\n' "$lines" | grep '沿用分配表' | tail -n 1)"
    if [[ -z "$last" ]]; then
        warn "TARGET 日志里没有找到“IP 池固定分配已开启（沿用分配表）”（日志可能刚轮转过；上面已逐个核对端口）"
        return 0
    fi
    printf '%s' "$last" | grep -q "端口=$rng（" || "$fail" "TARGET 沿用分配表时的端口段不是 $rng"
    printf '%s' "$last" | grep -q '段外重分=0 ' || "$fail" "TARGET 日志显示有账户被重新分配到别的端口（段外重分不为 0）"
    printf '%s' "$last" | grep -q '新分配=0 ' || warn "TARGET 日志显示有账户新分配了端口（$(printf '%s' "$last" | grep -o '新分配=[0-9]*')，是合并前没有载入、也没有分配记录的账户）"
}

tgt_clear_mark() { rx "$R_CLEARMARK" || die "去掉 TARGET 的人为停止标记 run/stopped 失败"; }
# src_clear_mark：SOURCE 在运行时去掉人为停止标记（回滚后 SOURCE 应该由守护照看）
src_clear_mark() {
    src_running || die "SOURCE 没有在运行"
    if [[ -f "$SRC_APP/run/stopped" ]]; then
        rm -f "$SRC_APP/run/stopped" || die "去掉 SOURCE 的人为停止标记 $SRC_APP/run/stopped 失败"
        info "SOURCE：去掉了人为停止标记 run/stopped（守护恢复照看）"
    fi
}

tstate() { rx 'api GET /api/status' | python3 -I -c 'import json,sys; print(json.load(sys.stdin).get("state",""))' 2>/dev/null; }

# start_generation 失败处理函数：启动 TARGET 生成服务并等它进入 RUNNING
start_generation() {
    local fail="$1" state deadline
    state="$(tstate)"
    if [[ "$state" == RUNNING ]]; then
        info "TARGET 生成服务已经是 RUNNING"
        return 0
    fi
    # 整条管道不继承锁（文件描述符 9、8）：本脚本被强行结束时，还在等 TARGET 返回的管道不会继续占着锁
    (rx 'API_TIMEOUT="$1" api POST /api/control/start "{}"' "$START_WAIT" | head -c 300 | redact | sed 's/^/  TARGET 返回：/') 9>&- 8>&-
    echo
    deadline=$((SECONDS + 180))
    while ((SECONDS < deadline)); do
        state="$(tstate)"
        [[ "$state" == RUNNING || "$state" == STOPPED || "$state" == FAILED ]] && break
        sleep 3
    done
    [[ "$state" == RUNNING || -n "${MM_TEST_FAKE_RUNNING:-}" ]] || "$fail" "TARGET 生成服务没有进入 RUNNING（现在是 ${state:-未知}）"
}

do_target_start() {
    hint_for_phase
    step "启动 TARGET 进程（生成服务保持停止），然后逐个核对端口"
    gsrc || die "SOURCE 没有完全停止（见上面），不启动 TARGET"
    : >"$RUN/target_start_attempted" || die "写状态文件失败"
    hint_for_phase
    if rx 'tpid >/dev/null'; then
        info "TARGET 进程已在运行"
    else
        rx "$R_MSTART" "$START_WAIT" "$BKDIR/log.offset" || target_fail "TARGET 启动失败"
    fi
    tgt_clear_mark
    set_phase target_started
}

do_target_verify() {
    hint_for_phase
    step "核对 TARGET：配置、端口段 $(py mfield union | tr ' ' '-')、每个账户的端口与合并前相同"
    gsrc || die "SOURCE 没有完全停止（见上面）"
    if ! rx 'tpid >/dev/null'; then
        info "TARGET 进程没有在运行，先启动（生成服务保持停止）"
        rx "$R_MSTART" "$START_WAIT" "$BKDIR/log.offset" || target_fail "TARGET 启动失败"
    fi
    tgt_clear_mark
    verify_target pre || target_fail "TARGET 上的配置或端口与合并前不一致"
    log_check_m
    set_phase target_verified
    ok "TARGET 核对通过"
}

do_done() {
    hint_for_phase
    step "启动 TARGET 生成服务，再核对一次；.env 的 AUTO_START 改回 TARGET 原来的写法"
    gsrc || die "SOURCE 没有完全停止（见上面）"
    local ts rc want
    if ! rx 'tpid >/dev/null'; then
        info "TARGET 进程没有在运行，先启动进程（生成服务保持停止）并重新核对端口"
        rx "$R_MSTART" "$START_WAIT" "$BKDIR/log.offset" || target_fail "TARGET 启动失败"
        verify_target pre || target_fail "TARGET 上的配置或端口与合并前不一致"
        log_check_m
    fi
    tgt_clear_mark
    ts="$(py mfield t_state)"
    if [[ "$ts" == RUNNING || -n "${MM_TEST_FAKE_RUNNING:-}" ]]; then
        start_generation gen_fail
    else
        warn "合并前 TARGET 生成服务是 ${ts:-未知}（不是 RUNNING），保持停止；需要时在 TARGET 管理页启动"
    fi
    verify_target post || target_fail "TARGET 生成服务启动后核对没有通过"
    want="$(sha256sum <"$RUN/tgt/new/env.start" | cut -c1-64)"
    rx "$R_MENVFINAL" "$BKDIR/new/env.final" "$want"
    rc=$?
    if ((rc == 3)); then
        warn "TARGET 的 .env 在合并后被改动过（有人在管理页保存了配置？）：只把 AUTO_START 这一行改回合并前的写法"
        rx "$R_AUTOSTART" "$(py envline "$RUN/tgt/new/env.final" AUTO_START)" ||
            die "恢复 TARGET .env 的 AUTO_START 失败（TARGET 在运行、端口已核对）。再运行 bash $SELF apply 会重试这一步"
    elif ((rc != 0)); then
        die "恢复 TARGET .env 失败（TARGET 在运行、端口已核对）。再运行 bash $SELF apply 会重试这一步"
    fi
    rx 'sha256sum .env | cut -c1-64' >"$RUN/tgt/env.final.sha" || die "读取 TARGET .env 摘要失败"
    tgt_clear_mark
    rx '[[ ! -e run/stopped ]]' || die "TARGET 在运行，但人为停止标记 run/stopped 还在（守护不会在崩溃后拉起它）"
    write_notice final
    set_phase "done"
    ok "TARGET 合并完成；.env 的 AUTO_START 已改回原来的写法"
}

cmd_apply() {
    local p
    if [[ -L "$STATE_ROOT/current" ]]; then
        RUN="$(readlink -f "$STATE_ROOT/current")"
        TS="$(cat "$RUN/ts")"
        BKDIR="$TGT_APP/merge-migrate-backup-$TS"
        p="$(phase)"
        [[ -f "$RUN/rb/started" ]] && die "这次合并已经开始回滚（$(rb_progress)），不能再 apply；运行 bash $SELF rollback 把回滚做完"
        if [[ "$p" == "done" ]]; then
            info "合并已完成（$RUN）；要撤销：bash $SELF rollback"
            return 1
        fi
        start_log "$RUN/apply.log"
        info "继续上一次没有完成的 apply（$RUN，已完成的阶段：$p；输出同时记在 $RUN/apply.log）"
        [[ -f "$RUN/tprobe.json" && -f "$RUN/mplan.json" ]] || die "运行目录不完整"
        hint_for_phase
        resume_source_check
    else
        [[ -f "$STATE_ROOT/plan.last.json" ]] || die "请先运行 bash $SELF plan 并确认方案"
        TS="$(date +%Y%m%d-%H%M%S)"
        RUN="$STATE_ROOT/runs/$TS"
        BKDIR="$TGT_APP/merge-migrate-backup-$TS"
        [[ -e "$RUN" ]] && die "$RUN 已经存在，稍后再试"
        mkdir -p "$RUN" && printf '%s\n' "$TS" >"$RUN/ts" && printf 'new\n' >"$RUN/state" || die "无法创建 $RUN"
        CLEAN_RUN="$RUN"
        start_log "$RUN/apply.log"
        if ! survey; then
            die "检查没有通过（见上面），没有做任何改动"
        fi
        py mplancmp || die "没有做任何改动"
        echo
        local u n_s n_t
        u="$(py mfield union | tr ' ' '-')"
        n_s="$(py mfield counts.s_dirs)"
        n_t="$(py mfield counts.t_dirs)"
        printf '%s将要执行：%s\n' "$C_B" "$C_0"
        printf '  1. 屏蔽旧的拆分迁移记录（%s/current 改名为 current.merged-%s；rollback 时改回）\n' "$SPLIT_STATE_ROOT" "$TS"
        printf '  2. 取消 SOURCE 的开机自启与守护（./start.sh disable，原 crontab 行已保存），停止 SOURCE（./start.sh stop），观察 %s 秒确认没有被拉起\n' "$QUIET_WAIT"
        printf '  3. SOURCE 全部 %s 个账户目录移到 SOURCE 账户目录下的 .merge-migrate-%s/（备份，不删除，程序不载入）\n' "$n_s" "$TS"
        printf '  4. 账户文件传到 TARGET（这期间 TARGET 照常运行）\n'
        printf '  5. TARGET 停止 → 装入合并后的固定分配表与 .env（端口段 %s）→ 启动并逐个核对端口 → 启动生成服务\n' "$u"
        printf '%s  TARGET 会重启一次：TARGET 上 %s 个账户停机几分钟（见上面的停机说明）；SOURCE 的 %s 个账户从 SOURCE 停止到 TARGET 启动完成期间不可用%s\n' \
            "$C_Y" "$n_t" "$n_s" "$C_0"
        printf '  建议在 screen 或 tmux 里运行（SSH 断开也不影响）；即使终端断开，脚本也会继续运行，输出同时记在 %s/apply.log\n' "$RUN"
        if ! confirm "确认合并？"; then
            info "已取消，没有做任何改动"
            return 1
        fi
        ln -sfn "$RUN" "$STATE_ROOT/current" || die "无法写 $STATE_ROOT/current"
        CLEAN_RUN=""
    fi
    hint_for_phase
    at_least backed_up || do_backup
    at_least split_blocked || do_split_block
    at_least source_stopped || do_source_stop
    at_least source_snapshotted || do_source_snapshot
    at_least source_stashed || do_source_stash
    at_least transferred || do_transfer
    ssh_open
    at_least target_stopped || do_target_stop
    at_least target_prepared || do_target_prepare
    at_least target_started || do_target_start
    at_least target_verified || do_target_verify
    at_least "done" || do_done
    DIE_HINT=""
    echo
    cmd_status_inner
    echo
    info "实际停机时间："
    py mtimes
    local mc=()
    read -r -a mc < <(py mmovedcount)
    ok "合并完成：TARGET 端口段 $(py mfield union | tr ' ' '-')，${mc[0]:-?} 个 SOURCE 账户$( [[ "${mc[1]:-0}" != 0 ]] && printf '（另有 %s 个合并前就没有载入的账户目录，已一起搬到 TARGET，同样不载入）' "${mc[1]}")与 TARGET 原有账户在 TARGET 上按原端口运行；SOURCE 已停止并取消开机自启"
    info "SOURCE 账户目录备份：$(cut -f2 "$RUN/moved-dirs.tsv" | sort -u | sed "s#\$#/.merge-migrate-$TS/#" | paste -sd' ' -)（$(wc -l <"$RUN/moved-dirs.tsv") 个账户目录，合并前的旧副本，不要手动放回）"
    [[ -s "$RUN/split-current" ]] && info "旧的拆分迁移记录已屏蔽（current → current.merged-$TS），split-migrate.sh rollback 不会再动这次拆分"
    warn "不要在 TARGET 上点“重新平均分配”（账户会换端口 = 换 IP）"
    info "SOURCE 的说明：$SRC_APP/MERGED-TO-NEW-SERVER.txt；要撤销：bash $SELF rollback"
}

# ------------------------------------------------------------------------------------------- rollback
read -r -d '' R_MPULL <<'EOF_R'
# 参数：暂存目录。标准输入为账户 ID 列表；输出这些账户的凭据文件、TARGET 的固定分配表、proxy-pool.json、登记表、模型目录缓存索引、
# .env 的摘要与账户目录名单（tar）
[[ -z "$(tpid)" ]] || { echo "TARGET 上的程序正在运行" >&2; exit 1; }
p="$(primary)"; stg="$1"; out="$(mktemp -d)" || exit 1
mkdir -p "$out/accounts" "$out/reg"
while read -r id; do
    [[ -n "$id" ]] || continue
    for d in "$p/$id" "$stg/$id"; do
        [[ -d "$d" ]] || continue
        mkdir -p "$out/accounts/$id"
        for f in account.json storage-state.json camoufox-fingerprint.json runtime-state.json studio-key.json; do
            [[ -f "$d/$f" ]] && cp -p "$d/$f" "$out/accounts/$id/"
        done
        break
    done
done
[[ -f runtime/proxy-pool-fixed.json ]] && cp -p runtime/proxy-pool-fixed.json "$out/fixed.json"
[[ -f runtime/proxy-pool.json ]] && cp -p runtime/proxy-pool.json "$out/pool.json"
[[ -f runtime/model-catalogs/index.json ]] && cp -p runtime/model-catalogs/index.json "$out/catalog-index.json"
for f in .disable-reasons.json .auth-required.json .permission-denied.json .org-disabled.json .onboarding.json; do
    [[ -f "$p/$f" ]] && cp -p "$p/$f" "$out/reg/"
done
[[ -f .env ]] && sha256sum .env | cut -c1-64 >"$out/env.sha"
while read -r r; do
    for d in "$r"/*/; do
        d="${d%/}"; n="${d##*/}"
        [[ -d "$d" && "$n" != .* ]] || continue
        [[ -f "$d/storage-state.json" || -f "$d/account.json" ]] && printf '%s\n' "$n"
    done
done < <(roots) >"$out/dirs.txt"
tar -C "$out" -cf - . ; rc=$?
rm -rf "$out"
exit $rc
EOF_R

read -r -d '' R_MCLEAN <<'EOF_R'
# 参数：stopped|staging-only 暂存目录。标准输入为账户 ID 列表：把它们从 TARGET 账户目录与暂存目录挪到 merge-migrate-returned-TS/（不删除），
# 清掉暂存目录。staging-only 只动暂存目录（TARGET 可以在运行）
mode="$1"; stg="$2"
if [[ "$mode" != staging-only ]]; then [[ -z "$(tpid)" ]] || { echo "TARGET 上的程序正在运行" >&2; exit 1; }; fi
p="$(primary)"; ret="$T_APP/merge-migrate-returned-$TS"; n=0
mkdir -p "$ret" || exit 1
while read -r id; do
    [[ -n "$id" ]] || continue
    for d in "$stg/$id" "$p/$id"; do
        [[ "$mode" == staging-only && "$d" == "$p/$id" ]] && continue
        [[ -d "$d" ]] || continue
        t="$ret/$id"
        [[ -e "$t" ]] && t="$ret/$id.$(date +%s)-$n"
        mv "$d" "$t" || exit 1
        n=$((n + 1))
    done
done
case "$stg" in */.merge-migrate-*) rm -rf "$stg" ;; esac
rmdir "$ret" 2>/dev/null
echo "TARGET：这次移出 $n 个账户目录$( [[ -d "$ret" ]] && printf '（保存在 %s，确认无用后可删除）' "$ret")"
EOF_R

read -r -d '' R_MRBINSTALL <<'EOF_R'
# 参数：回滚文件目录。TARGET 停止时装入 env.start（AUTO_START=false）、固定分配表、proxy-pool.json、登记表、模型目录缓存索引（有哪个装哪个）
[[ -z "$(tpid)" ]] || { echo "TARGET 上的程序正在运行" >&2; exit 1; }
d="$1"; p="$(primary)"
[[ -f "$d/env.start" ]] || { echo "TARGET 上缺少回滚文件" >&2; exit 1; }
install_file "$d/env.start" "$T_APP/.env" || exit 1
if [[ -f "$d/proxy-pool-fixed.json" ]]; then install_file "$d/proxy-pool-fixed.json" "$T_APP/runtime/proxy-pool-fixed.json" || exit 1; fi
if [[ -f "$d/proxy-pool.json" ]]; then install_file "$d/proxy-pool.json" "$T_APP/runtime/proxy-pool.json" || exit 1; fi
for f in "$d"/reg/.[a-z]*.json; do
    [[ -f "$f" ]] || continue
    install_file "$f" "$p/$(basename "$f")" || exit 1
done
if [[ -f "$d/catalog-index.json" ]]; then install_file "$d/catalog-index.json" "$T_APP/runtime/model-catalogs/index.json" || exit 1; fi
echo "TARGET：回滚文件已装好（.env 的 AUTO_START 暂时为 false）"
EOF_R

rb_done() { [[ -f "$RUN/rb/mark.$1" ]]; }
rb_mark() {
    : >"$RUN/rb/mark.$1" || die "写回滚标记失败"
    [[ -n "${MM_TEST_RB_STOP_AFTER:-}" && "$MM_TEST_RB_STOP_AFTER" == "$1" ]] && { warn "测试：回滚在 $1 之后停下"; exit 7; }
}
rb_mode() {
    if [[ -f "$RUN/rb/mode" ]]; then
        cat "$RUN/rb/mode"
    elif [[ -f "$RUN/target_start_attempted" ]]; then
        echo M4
    elif [[ -f "$RUN/installing" ]]; then
        echo M3
    elif at_least target_stopped || [[ -f "$RUN/target_stopping" ]]; then
        echo M2
    elif at_least source_stopped || [[ -f "$RUN/source_stopping" ]]; then
        echo M1
    else
        echo M0
    fi
}
tgt_skipped() { [[ -f "$RUN/rb/target_skipped" ]]; }

# rb_precheck：回滚前检查 SOURCE 上的账户目录（不改动任何东西）
rb_precheck() {
    local id root conflict=() back=()
    [[ -e "$SRC_APP/runtime/cluster" ]] && die "SOURCE 有 runtime/cluster（多服务器功能的状态），本次合并不能自动回滚"
    [[ -f "$RUN/moved-dirs.tsv" ]] || return 0
    while IFS=$'\t' read -r id root; do
        if [[ -e "$root/$id" && -e "$root/.merge-migrate-$TS/$id" ]]; then
            conflict+=("$id")
        elif [[ -e "$root/$id" ]] && at_least source_stashed && [[ ! -f "$RUN/rb/source_restoring" ]]; then
            back+=("$id")
        fi
    done <"$RUN/moved-dirs.tsv"
    ((${#conflict[@]} == 0)) || die "账户 ${conflict[*]:0:5} 同时在 SOURCE 账户目录和备份目录 .merge-migrate-$TS/ 里，请人工检查（确认哪一份有效）"
    ((${#back[@]} == 0)) || die "账户 ${back[*]:0:5} 已经在 SOURCE 账户目录里（被人放回或已被多服务器功能迁回？），本次合并不能自动回滚"
}

# rb_source_guard 方式：SOURCE 的账户目录在备份目录里（或 TARGET 已被合并停止、装入过）时，回滚要把账户放回 SOURCE、再由回滚启动并核对它，
# SOURCE 必须停着。SOURCE 在运行（合并后空着启动过、或被别的自启方式拉起）时，在改动任何东西之前拒绝，并给出停止它的命令
rb_source_guard() {
    local mode="$1" pid cnt="" listed=0 c=()
    rb_done source_restored && return 0
    pid="$(src_pid)" || return 0
    [[ "$mode" == M2 || "$mode" == M3 || "$mode" == M4 ]] || (($(stash_count) > 0)) || return 0
    # 号池里的账户分两类说明：合并名单里的（账户目录还在 SOURCE 账户目录里，例如移到一半停下后 SOURCE 被启动）与不在名单里的
    read -r -a c < <(py msrccount split)
    if [[ "${c[0]:-}" =~ ^[0-9]+$ && "${c[1]:-}" =~ ^[0-9]+$ ]]; then
        cnt="${c[0]}" listed="${c[1]}"
        ((listed > 0)) &&
            warn "SOURCE 号池里现在有 $listed 个合并名单里的账户（账户目录还在 SOURCE 账户目录里，没有移到备份目录）：停止 SOURCE 时它们也会停下，回滚做完后随 SOURCE 恢复运行"
        ((cnt > listed)) &&
            warn "SOURCE 号池里现在有 $((cnt - listed)) 个不在这次合并名单里的账户（合并后在 SOURCE 上新加的？）：停止 SOURCE 时它们也会停下"
    fi
    DIE_HINT="回滚$( [[ -f "$RUN/rb/started" ]] && printf '（上次停在：%s）' "$(rb_progress)")这次没有改动任何东西。先在 SOURCE 上执行：cd $SRC_APP && ./start.sh stop，然后重新运行 bash $SELF rollback"
    die "SOURCE 上的程序在运行（进程 $pid，号池里 ${cnt:-?} 个账户）：回滚要把账户目录放回 SOURCE、再由回滚启动并核对端口，必须先停止 SOURCE"
}

rb_explain() {
    local mode="$1" n=0 t
    [[ -f "$RUN/moved-dirs.tsv" ]] && n="$(wc -l <"$RUN/moved-dirs.tsv")"
    t="$(py mfield t_range | tr ' ' '-')"
    echo
    case "$mode" in
        M0) info "apply 还没有停止任何服务：回滚只把拆分迁移记录改回 current（如果已经屏蔽），然后关闭这次记录" ;;
        M1) info "回滚会：SOURCE 放回 $n 个账户目录（如已移动）、重新启动并核对端口、恢复开机自启（原 crontab 行）；TARGET 只删掉暂存目录（不停止）；拆分迁移记录改回 current" ;;
        M2) info "回滚会：TARGET（被合并停止的）用原来的文件重新启动并核对端口；SOURCE 放回 $n 个账户、重新启动并核对端口、恢复开机自启（原 crontab 行）；拆分迁移记录改回 current" ;;
        M3) info "回滚会：TARGET 移出 $n 个合并过去的账户、文件按备份恢复（端口段 $t）并重新启动；SOURCE 放回 $n 个账户、重新启动并核对端口、恢复开机自启（原 crontab 行）；拆分迁移记录改回 current" ;;
        M4) info "回滚会：TARGET 停止并移出 $n 个合并过去的账户、恢复端口段 $t 与分配表并重新启动（TARGET 原有账户停机几分钟）；SOURCE 放回 $n 个账户（用 TARGET 上更新过的凭据文件）、重新启动并核对端口、恢复开机自启（原 crontab 行）；拆分迁移记录改回 current" ;;
    esac
}

# rb_progress：回滚进度（方式与已完成的步骤）
rb_progress() {
    local m done_steps="" k
    m="$(cat "$RUN/rb/mode" 2>/dev/null)"
    for k in target_stopped pulled target_cleaned target_files target_up source_restored source_up cron_restored notice_removed split_unblocked; do
        [[ -f "$RUN/rb/mark.$k" ]] && done_steps+="${done_steps:+,}$k"
    done
    printf '回滚方式 %s，已完成：%s' "${m:-?}" "${done_steps:-还没有}"
}

# R1（以及 M4 的 R2：取回 TARGET 最后的文件、拆回两边）
rb_target_stop() {
    local mode="$1" s0 s1 t0 t1
    if ! rb_done target_stopped; then
        if ! ssh_open soft || ! rx 'true'; then
            # 连不上 TARGET（密码输错、网络问题、TARGET 关机）时不静默跳过：默认停下，TARGET 能连上后再运行 rollback 就能做完
            if [[ "${TARGET_GONE:-}" != 1 ]]; then
                case "$mode" in
                    M1) DIE_HINT="回滚还没有改动任何东西（SOURCE 保持停止，它的账户此刻不在任何服务器上运行；TARGET 照常运行）。TARGET 能连上后再运行 bash $SELF rollback。TARGET 已关机/永久连不上时，加 TARGET_GONE=1 再运行（只恢复 SOURCE，TARGET 上的暂存目录留着）" ;;
                    M2) DIE_HINT="回滚还没有改动任何东西。TARGET 是被合并停止的（它原有的账户此刻也不在运行）：TARGET 能连上后再运行 bash $SELF rollback，会把它重新启动并核对。TARGET 已关机/永久连不上时，加 TARGET_GONE=1 再运行（只恢复 SOURCE）" ;;
                    *) DIE_HINT="TARGET 上已经装入了合并过去的账户，不能跳过它：TARGET 能连上后再运行 bash $SELF rollback；TARGET 已关机/永久连不上时，加 TARGET_GONE=1 再运行" ;;
                esac
                die "连不上 TARGET（SSH 连接失败：可能是密码输错、网络问题或 TARGET 已关机）"
            fi
            case "$mode" in
                M1 | M2)
                    warn "按 TARGET_GONE=1 跳过 TARGET：只恢复 SOURCE。TARGET 上的暂存目录 $(tstage_path)（SOURCE 账户凭据的副本，程序不载入）留着"
                    [[ "$mode" == M2 ]] && warn "TARGET 是被合并停止的、文件没有被合并改过：TARGET 以后上线时，在 TARGET 上执行 cd $TGT_APP && ./start.sh start 启动它"
                    ;;
                *)
                    warn "按 TARGET_GONE=1 跳过 TARGET：不停止、不清理、不恢复 TARGET，也取不回 TARGET 上更新过的凭据（SOURCE 用合并前的副本）"
                    warn "只能在 TARGET 已关机或永久连不上时这样做。TARGET 以后再上线前，必须先停止程序并把这些账户目录移出账户目录，否则同一账户会在两台服务器同时运行"
                    ;;
            esac
            if [[ "$mode" == M1 || "$mode" == M2 ]]; then
                confirm_word "确认 TARGET 已经关机/永久连不上。" "${TARGET#*@}" || { DIE_HINT=""; info "已取消"; exit 1; }
            else
                confirm_word "确认 TARGET 已经关机/永久连不上、不会再自动启动这些账户。" "${TARGET#*@}" || { DIE_HINT=""; info "已取消"; exit 1; }
            fi
            : >"$RUN/rb/target_skipped"
            : >"$RUN/rb/target_gone"
            rb_mark target_stopped
            return 0
        fi
        target_probe "$RUN/rb/tprobe.json"
        [[ "$(tkv CLUSTER "$RUN/rb/tprobe.json")" == 1 ]] && die "TARGET 出现了集群状态（CLUSTER_MODE 或 runtime/cluster），本次合并不能自动回滚"
        if [[ "$mode" == M4 ]] && at_least target_verified; then
            # 停止 TARGET 之前先检查合并期间新加入的账户（TARGET 在不在运行都按它磁盘上的分配表；不改动任何东西）
            read -r s0 s1 t0 t1 <<<"$(py mfield s_range) $(py mfield t_range)"
            rx 'cat runtime/proxy-pool-fixed.json' >"$RUN/rb/precheck-fixed.json" || die "读取 TARGET 固定分配表失败"
            if ! py mrbsplit "$RUN/snap/source-fixed.json" "$(tgt_backup_file "$TGT_APP/runtime/proxy-pool-fixed.json")" \
                "$RUN/rb/precheck-fixed.json" "$RUN/expected.json" "$s0" "$s1" "$t0" "$t1" "$RUN/rb" --check; then
                DIE_HINT="回滚还没有改动任何东西（两边保持原状：TARGET $( [[ "$(tgt_run_state)" == 1 ]] && printf '在运行' || printf '没有在运行')，SOURCE 停止）"
                die "回滚前检查没通过"
            fi
        fi
        if [[ "$mode" != M1 ]]; then
            step "停止 TARGET"
            rx "$R_STOP" || die "停止 TARGET 失败，请手动在 TARGET 上执行 cd $TGT_APP && ./start.sh stop 后再运行 rollback"
        fi
        rb_mark target_stopped
    fi
    tgt_skipped && return 0
    ssh_open
    [[ "$mode" == M4 ]] || return 0
    rb_done pulled && return 0
    step "从 TARGET 取回合并过去账户的最新凭据文件，以及 TARGET 最后的固定分配表、proxy-pool.json、登记表"
    rm -rf "$RUN/rb/pulled" && mkdir -p "$RUN/rb/pulled" || die "无法创建目录"
    { [[ ! -f "$RUN/moved.tsv" ]] || cut -f1 "$RUN/moved.tsv"; } | rxi "$R_MPULL" "$(tstage_path)" | tar -C "$RUN/rb/pulled" -xpf - ||
        die "从 TARGET 取回文件失败"
    chmod -R go-rwx "$RUN/rb/pulled"
    ok "已取回 $(find "$RUN/rb/pulled/accounts" -mindepth 1 -maxdepth 1 -type d | wc -l) 个账户的文件"
    rb_prepare_m4
    rb_mark pulled
}

# rb_prepare_m4：把 TARGET 最后的分配表、proxy-pool.json、登记表、模型目录缓存索引拆回两边（只在本机生成文件）
rb_prepare_m4() {
    local s0 s1 t0 t1 pack="$RUN/rb/tgt-pack" b tmp sha_start sha_final tbak final="$RUN/rb/pulled/fixed.json"
    read -r s0 s1 t0 t1 <<<"$(py mfield s_range) $(py mfield t_range)"
    if ! at_least target_verified; then
        # TARGET 没有通过核对（没有正常运行过）：它的分配表不可信，按合并时装入的分配表（= 两边合并前的端口）拆回去
        final="$RUN/tgt/new/proxy-pool-fixed.json"
        info "TARGET 合并后没有通过核对：按合并时装入的分配表恢复两边的端口（不用 TARGET 现在的分配表）"
    fi
    [[ -f "$final" ]] || die "没有可用的固定分配表（$final）"
    tbak="$(tgt_backup_file "$TGT_APP/runtime/proxy-pool-fixed.json")"
    if ! py mrbsplit "$RUN/snap/source-fixed.json" "${tbak:--}" "$final" "$RUN/expected.json" "$s0" "$s1" "$t0" "$t1" "$RUN/rb" --check; then
        DIE_HINT="TARGET 已经被回滚停止，SOURCE 也停止（两边的账户此刻都不在运行）；TARGET 的文件还没有改动。按上面的说明处理后再运行 bash $SELF rollback"
        die "回滚检查没通过"
    fi
    py mrbsplit "$RUN/snap/source-fixed.json" "${tbak:--}" "$final" "$RUN/expected.json" "$s0" "$s1" "$t0" "$t1" \
        "$RUN/rb" || die "拆分固定分配表失败"
    rm -rf "$pack" && mkdir -p "$pack/reg" || die "无法创建目录"
    cp -p "$RUN/rb/target-fixed.json" "$pack/proxy-pool-fixed.json" || die "打包失败"
    b="$(tgt_backup_file "$TGT_APP/runtime/proxy-pool.json")"
    if [[ -f "$RUN/rb/pulled/pool.json" ]]; then
        py splitpool "$RUN/rb/pulled/pool.json" target "${b:--}" "$pack/proxy-pool.json" || die "拆分 proxy-pool.json 失败"
        py splitpool "$RUN/rb/pulled/pool.json" source "$( [[ -f "$RUN/snap/source-pool.json" ]] && printf '%s' "$RUN/snap/source-pool.json" || printf -- -)" \
            "$RUN/rb/source-pool.json" || die "拆分 proxy-pool.json 失败"
    else
        rm -f "$RUN/rb/source-pool.json"
        if [[ -n "$b" ]]; then cp -p "$b" "$pack/proxy-pool.json" || die "打包失败"; fi
    fi
    py mregdrop "$RUN/rb/pulled/reg" "$pack/reg" || die "处理 TARGET 登记表失败"
    if [[ -f "$RUN/rb/pulled/catalog-index.json" ]]; then
        py mcatdrop "$RUN/rb/pulled/catalog-index.json" "$pack/catalog-index.json" || die "处理 TARGET 模型目录缓存索引失败"
    fi
    # .env：合并后没人改过时恢复为合并前的原样；改过时只把端口段改回去
    sha_start="$(sha256sum <"$RUN/tgt/new/env.start" 2>/dev/null | cut -c1-64)"
    sha_final="$(sha256sum <"$RUN/tgt/new/env.final" 2>/dev/null | cut -c1-64)"
    b="$(tgt_backup_file "$TGT_APP/.env")"
    [[ -n "$b" ]] || die "本机没有 TARGET .env 的备份"
    if [[ "$(cat "$RUN/rb/pulled/env.sha" 2>/dev/null)" == "$sha_start" || "$(cat "$RUN/rb/pulled/env.sha" 2>/dev/null)" == "$sha_final" ||
        "$(cat "$RUN/rb/pulled/env.sha" 2>/dev/null)" == "$(cat "$RUN/tgt/env.final.sha" 2>/dev/null)" ]]; then
        cp -p "$b" "$RUN/rb/env.final" || die "准备 .env 失败"
    else
        warn "TARGET 的 .env 在合并后被改动过：只把端口段改回 $t0-$t1，其他改动（包括 AUTO_START）保留"
        tmp="$RUN/rb/env.pulled"
        rx 'cat .env' >"$tmp" || { rm -f "$tmp"; die "读取 TARGET .env 失败"; }
        py menvrange "$tmp" "$RUN/rb/env.final" "$t0" "$t1" || { rm -f "$tmp"; die "生成 TARGET .env 失败"; }
        rm -f "$tmp"
    fi
}

# R3
rb_target_clean() {
    local mode="$1" cmode=stopped
    rb_done target_cleaned && return 0
    tgt_skipped && return 0
    [[ "$mode" == M1 ]] && cmode=staging-only
    step "把合并过去的账户目录移出 TARGET（移到 $TGT_APP/merge-migrate-returned-$TS/，不删除），删掉暂存目录"
    { [[ ! -f "$RUN/moved.tsv" ]] || cut -f1 "$RUN/moved.tsv"; } | rxi "$R_MCLEAN" "$cmode" "$(tstage_path)" || die "清理 TARGET 失败"
    rb_mark target_cleaned
}

# R4
rb_target_files() {
    local mode="$1" pack="$RUN/rb/tgt-pack" b
    rb_done target_files && return 0
    tgt_skipped && return 0
    if [[ "$mode" == M1 ]]; then rb_mark target_files; return 0; fi
    if [[ "$mode" == M2 ]]; then
        step "准备重新启动 TARGET（合并没有改过 TARGET 的文件，按它现在的 .env 与分配表启动；.env 的 AUTO_START 暂时为 false）"
    else
        step "恢复 TARGET 的文件（端口段 $(py mfield t_range | tr ' ' '-')、原来的分配表与登记表；.env 的 AUTO_START 暂时为 false）"
    fi
    if [[ "$mode" == M2 ]]; then
        # 合并没有改动过 TARGET 的文件：TARGET 按它现在的 .env 与分配表重新启动（它在合并停止之后可能运行过，备份不一定是最新的）。
        # 只在第一次记下（之后重新运行回滚时沿用，不会把回滚临时装入的 AUTO_START=false 当成原来的写法）
        if [[ ! -f "$RUN/rb/env.final" ]]; then
            rx 'cat .env' >"$RUN/rb/env.final.tmp" && [[ -s "$RUN/rb/env.final.tmp" ]] && mv -f "$RUN/rb/env.final.tmp" "$RUN/rb/env.final" ||
                { rm -f "$RUN/rb/env.final.tmp"; die "读取 TARGET 的 .env 失败"; }
        fi
        if [[ ! -f "$RUN/rb/tgt-current-fixed.json" ]]; then
            rx 'if [[ -f runtime/proxy-pool-fixed.json ]]; then cat runtime/proxy-pool-fixed.json; fi' >"$RUN/rb/tgt-current-fixed.json.tmp" &&
                mv -f "$RUN/rb/tgt-current-fixed.json.tmp" "$RUN/rb/tgt-current-fixed.json" || die "读取 TARGET 固定分配表失败"
        fi
        rm -rf "$pack" && mkdir -p "$pack" || die "无法创建目录"
    elif [[ "$mode" == M3 ]]; then
        mkdir -p "$RUN/backup" || die "无法创建目录"
        rx "$R_MBACKUP" >"$RUN/rb/target-backup.tar" || die "读取 TARGET 备份失败"
        if [[ ! -f "$RUN/backup/target/index.tsv" ]]; then
            rm -rf "$RUN/backup/target" && mkdir -p "$RUN/backup/target" && tar -C "$RUN/backup/target" -xf "$RUN/rb/target-backup.tar" ||
                die "解开 TARGET 备份失败"
        fi
        rx "$R_MRESTORE" || die "按备份恢复 TARGET 文件失败"
        rm -rf "$pack" && mkdir -p "$pack" || die "无法创建目录"
        b="$(tgt_backup_file "$TGT_APP/.env")"
        [[ -n "$b" ]] || die "TARGET 备份里没有 .env"
        cp -p "$b" "$RUN/rb/env.final" || die "准备 .env 失败"
    fi
    cp -p "$RUN/rb/env.final" "$pack/env.final" && cp -p "$RUN/rb/env.final" "$pack/env.start" &&
        py envset "$pack/env.start" AUTO_START "AUTO_START=false" || die "准备 .env 失败"
    tar -C "$pack" -cf - . | rxi 'rm -rf "$1" && mkdir -p "$1" && tar -C "$1" -xpf - && chmod -R go-rwx "$1"' "$BKDIR/rb/pack" ||
        die "传输回滚文件失败"
    rx "$R_MRBINSTALL" "$BKDIR/rb/pack" || die "装入 TARGET 回滚文件失败"
    rb_mark target_files
}

# R5
rb_target_up() {
    local mode="$1" t ports="$RUN/rb/target-ports.tsv" rc want ts
    tgt_skipped && return 0
    if [[ "$mode" == M1 ]]; then
        if ! rb_done target_up; then
            rx 'tpid >/dev/null' || warn "TARGET 没有在运行（合并没有停止过它，可能是别人停的），不处理"
            rb_mark target_up
        fi
        return 0
    fi
    if rb_done target_up; then
        rx 'tpid >/dev/null' && return 0
        warn "TARGET 上次回滚时已经启动过，现在没有在运行：重新启动并核对"
    fi
    t="$(py mfield t_range | tr ' ' '-')"
    step "启动 TARGET（端口段 $t、原有账户、原来的分配表），核对端口"
    if [[ "$mode" == M2 ]]; then
        # M2：TARGET 按它自己现在的分配表启动（合并没有改过它）
        py mtgtports "$RUN/rb/tgt-current-fixed.json" "$ports" "$RUN/rb/tprobe.json" || die "生成 TARGET 核对名单失败"
    elif [[ "$mode" == M3 ]]; then
        py mtgtports "$(tgt_backup_file "$TGT_APP/runtime/proxy-pool-fixed.json")" "$ports" "$RUN/rb/tprobe.json" || die "生成 TARGET 核对名单失败"
    fi
    if ! rx 'tpid >/dev/null'; then
        rx "$R_MSTART" "$START_WAIT" "$BKDIR/rb/log.offset" ||
            die "TARGET 启动失败（TARGET 的文件已恢复、合并过去的账户已移出；.env 的 AUTO_START 暂时为 false）。查看 TARGET 的 $TGT_APP/logs/aistudio2api.log，修好后再运行 bash $SELF rollback"
    fi
    tgt_clear_mark
    verify_target rbtarget "$ports" || {
        rx "$R_STOP" >/dev/null 2>&1
        die "TARGET 回滚后的核对没通过（已停止 TARGET，保证账户不会用错端口）。查明原因后再运行 bash $SELF rollback"
    }
    log_check_m "$BKDIR/rb/log.offset" "$t" rb_log_fail
    ts="$(py mfield t_state)"
    if [[ "$ts" == RUNNING || -n "${MM_TEST_FAKE_RUNNING:-}" ]]; then
        start_generation rb_gen_fail
    else
        warn "合并前 TARGET 生成服务是 ${ts:-未知}，保持停止"
    fi
    want="$(sha256sum <"$RUN/rb/tgt-pack/env.start" | cut -c1-64)"
    rx "$R_MENVFINAL" "$BKDIR/rb/pack/env.final" "$want"
    rc=$?
    if ((rc == 3)); then
        rx "$R_AUTOSTART" "$(py envline "$RUN/rb/env.final" AUTO_START)" || die "恢复 TARGET .env 的 AUTO_START 失败；再运行 rollback 会重试"
    elif ((rc != 0)); then
        die "恢复 TARGET .env 失败；再运行 rollback 会重试"
    fi
    rb_mark target_up
    ok "TARGET 已恢复并运行（端口段 $t）"
}
rb_log_fail() {
    rx "$R_STOP" >/dev/null 2>&1
    die "$1（已停止 TARGET）。查明原因后再运行 bash $SELF rollback"
}
rb_gen_fail() { die "$1（TARGET 进程在运行、端口已核对）。查看 TARGET 日志，修好后再运行 bash $SELF rollback"; }

# R6
rb_source_restore() {
    local mode="$1" need=0 pulled=0 id root n=0 rec=0 ov=0 cnt i primary f stash
    rb_done source_restored && return 0
    [[ "$mode" == M4 ]] && rb_done pulled && pulled=1
    ((pulled)) && need=1
    if [[ -f "$RUN/moved-dirs.tsv" ]]; then
        while IFS=$'\t' read -r id root; do
            [[ -d "$root/.merge-migrate-$TS/$id" ]] && { need=1; break; }
        done <"$RUN/moved-dirs.tsv"
    fi
    if ((need == 0)); then
        info "SOURCE 的账户目录与文件没有改过，不用放回"
        rb_mark source_restored
        return 0
    fi
    if src_running; then
        cnt="$(py msrccount)"
        [[ "$cnt" == 0 ]] || die "SOURCE 正在运行并载入了 ${cnt:-?} 个账户，不能放回账户目录；请人工检查（停止 SOURCE 后再运行 rollback）"
        warn "SOURCE 在运行（没有账户，可能被别的自启方式拉起），先停止它"
        (cd "$SRC_APP" && bash ./start.sh stop 2>&1 | redact | sed 's/^/  /') 9>&- 8>&-
        for ((i = 0; i < STOP_WAIT; i++)); do src_running || break; sleep 1; done
        src_running && die "SOURCE 进程没有停止"
    fi
    : >"$RUN/rb/source_restoring" || die "写回滚标记失败"
    step "把账户目录放回 SOURCE 账户目录$( ((pulled)) && printf '（用 TARGET 上更新过的凭据文件覆盖），恢复 SOURCE 的固定分配表与登记表')"
    while IFS=$'\t' read -r id root; do
        stash="$root/.merge-migrate-$TS/$id"
        if [[ -d "$stash" ]]; then
            [[ -e "$root/$id" ]] && die "账户 $id 同时在原位置和备份目录里，请人工处理"
            printf '%s\n' "$id" >>"$RUN/rb/restored-ids" || die "写回滚记录失败"
            mv "$stash" "$root/$id" || die "放回 $id 失败"
            n=$((n + 1))
        elif [[ ! -d "$root/$id" ]]; then
            if ((pulled)) && [[ -d "$RUN/rb/pulled/accounts/$id" ]]; then
                mkdir -p "$root/$id" || die "创建 $root/$id 失败"
                rec=$((rec + 1))
            else
                warn "账户 $id 找不到（备份目录与 TARGET 上都没有）"
                continue
            fi
        fi
        if ((pulled)) && [[ -d "$RUN/rb/pulled/accounts/$id" ]]; then
            cp -p "$RUN/rb/pulled/accounts/$id/"* "$root/$id/" 2>/dev/null || die "用 TARGET 上的最新文件覆盖 $id 失败"
            ov=$((ov + 1))
        fi
    done <"$RUN/moved-dirs.tsv"
    if ((pulled)); then
        cp -p "$SRC_APP/runtime/proxy-pool-fixed.json" "$RUN/rb/fixed.before-rollback.json" 2>/dev/null
        cp "$RUN/rb/source-fixed.json" "$SRC_APP/runtime/proxy-pool-fixed.json.sm-tmp" && chmod 600 "$SRC_APP/runtime/proxy-pool-fixed.json.sm-tmp" &&
            mv -f "$SRC_APP/runtime/proxy-pool-fixed.json.sm-tmp" "$SRC_APP/runtime/proxy-pool-fixed.json" || die "写 SOURCE 固定分配表失败"
        if [[ -f "$RUN/rb/source-pool.json" ]]; then
            cp "$RUN/rb/source-pool.json" "$SRC_APP/runtime/proxy-pool.json.sm-tmp" && chmod 600 "$SRC_APP/runtime/proxy-pool.json.sm-tmp" &&
                mv -f "$SRC_APP/runtime/proxy-pool.json.sm-tmp" "$SRC_APP/runtime/proxy-pool.json" || die "写 SOURCE proxy-pool.json 失败"
        fi
        primary="$(src_primary)"
        rm -rf "$RUN/rb/reg" && mkdir -p "$RUN/rb/reg" || die "无法创建目录"
        py mergeback "$RUN/snap/registries" "$RUN/rb/pulled/reg" "$primary" "$RUN/rb/reg" || die "合并登记表失败"
        for f in "$RUN/rb/reg/".[a-z]*.json; do
            [[ -f "$f" ]] || continue
            cp "$f" "$primary/$(basename "$f").sm-tmp" && chmod 600 "$primary/$(basename "$f").sm-tmp" &&
                mv -f "$primary/$(basename "$f").sm-tmp" "$primary/$(basename "$f")" || die "写登记表失败"
        done
        if [[ -f "$SRC_APP/runtime/model-catalogs/auth-files.json" ]]; then
            mv "$SRC_APP/runtime/model-catalogs/auth-files.json" "$RUN/rb/auth-files.json.$(date +%s)" ||
                die "挪开 SOURCE 的 runtime/model-catalogs/auth-files.json 失败"
        fi
    fi
    if ((pulled == 0)) && [[ -s "$RUN/rb/restored-ids" && -d "$RUN/snap/registries" ]]; then
        # 合并没有改过 SOURCE 的登记表；放回的账户一直没有运行，登记以快照为准（SOURCE 在部分账户移走后被启动过时会去掉它们的记录）
        primary="$(src_primary)"
        py mregrestore "$RUN/snap/registries" "$primary" "$RUN/rb/reg-restore" "$RUN/rb/restored-ids" || die "恢复 SOURCE 登记表失败"
        for f in "$RUN/rb/reg-restore/".[a-z]*.json; do
            [[ -f "$f" ]] || continue
            cp "$f" "$primary/$(basename "$f").sm-tmp" && chmod 600 "$primary/$(basename "$f").sm-tmp" &&
                mv -f "$primary/$(basename "$f").sm-tmp" "$primary/$(basename "$f")" || die "写登记表失败"
        done
    fi
    while read -r root; do rmdir "$root/.merge-migrate-$TS" 2>/dev/null; done < <(cut -f2 "$RUN/moved-dirs.tsv" | sort -u)
    rb_mark source_restored
    ok "已放回 $n 个账户目录$( ((rec)) && printf '，从 TARGET 取回的文件重建 %d 个' "$rec")$( ((ov)) && printf '（%d 个用了 TARGET 上更新过的凭据文件）' "$ov")"
}

# restore_autostart_line：rollback 启动 SOURCE 时临时写进 .env 的 AUTO_START=false 改回去（没人动过 .env 时整份原样恢复）
restore_autostart_line() {
    local line=""
    [[ -f "$RUN/rb/env.restored" ]] || return 0
    if [[ -f "$RUN/rb/env.autostart-false" ]] && cmp -s "$SRC_APP/.env" "$RUN/rb/env.autostart-false"; then
        cp -p "$RUN/rb/env.restored" "$SRC_APP/.env.sm-tmp" && chmod 600 "$SRC_APP/.env.sm-tmp" &&
            mv -f "$SRC_APP/.env.sm-tmp" "$SRC_APP/.env" || die "改回 SOURCE .env 的 AUTO_START 失败"
    else
        line="$(py envline "$RUN/rb/env.restored" AUTO_START)"
        py envset "$SRC_APP/.env" AUTO_START "${line:--}" || die "改回 SOURCE .env 的 AUTO_START 失败"
    fi
    rm -f "$RUN/rb/env.autostart-false"
    info "SOURCE .env 的 AUTO_START 已改回回滚前的写法（${line:-原样恢复}）"
}

# R7
rb_source_up() {
    local mode="$1" ports="$RUN/rb/source-ports.tsv" s ss
    if rb_done source_up; then
        src_running && return 0
        warn "SOURCE 上次回滚时已经启动过，现在没有在运行：重新启动并核对"
    fi
    read -r -a s <<<"$(py mfield s_range)"
    step "启动 SOURCE（端口段 ${s[0]}-${s[1]}，生成服务先保持停止），核对每个账户回到合并前的端口后再恢复生成服务"
    if src_running; then
        info "SOURCE 进程已在运行"
    else
        # 不用进程环境变量传 AUTO_START（会一直留在进程里，之后在管理页保存配置就会写进 .env）：临时改 .env 这一行，核对完改回
        [[ -f "$RUN/rb/env.restored" ]] || cp -p "$SRC_APP/.env" "$RUN/rb/env.restored" || die "保存 SOURCE .env 副本失败"
        py envset "$SRC_APP/.env" AUTO_START "AUTO_START=false" && cp -p "$SRC_APP/.env" "$RUN/rb/env.autostart-false" ||
            die "临时设置 SOURCE .env 的 AUTO_START=false 失败"
        (cd "$SRC_APP" && bash ./start.sh start 2>&1 | redact | sed 's/^/  /') 9>&- 8>&-
    fi
    src_running || die "SOURCE 进程没有起来，查看 $SRC_APP/logs/aistudio2api.log（.env 的 AUTO_START 暂时为 false，再次运行 rollback 通过后会改回）"
    src_clear_mark
    if ! { [[ "$mode" == M4 ]] && rb_done pulled; }; then
        py msrcports "$ports" || die "生成 SOURCE 核对名单失败"
    fi
    py mverifysrc "$ports" "${s[0]}" "${s[1]}" "$START_WAIT" ||
        die "SOURCE 恢复后核对没有通过（生成服务保持停止；.env 的 AUTO_START 暂时为 false）。查明原因后再次运行 bash $SELF rollback"
    ss="$(python3 -I -c 'import json,sys; print((json.load(open(sys.argv[1])) or {}).get("state") or "")' "$RUN/s-accounts.pre.json" 2>/dev/null)"
    [[ -n "$ss" ]] || ss="$(py mfield s_state)"
    if [[ -n "${MM_TEST_FAKE_RUNNING:-}" ]]; then
        warn "测试：跳过启动 SOURCE 生成服务（合并前是 $ss）"
    elif [[ "$ss" == RUNNING ]]; then
        py ensurerunning "$START_WAIT" ||
            die "SOURCE 生成服务没有进入 RUNNING（进程在运行、账户与端口已恢复；.env 的 AUTO_START 暂时为 false）。请在管理页查看原因，之后再次运行 bash $SELF rollback"
    else
        warn "合并前 SOURCE 生成服务是 ${ss:-未知}，保持停止"
    fi
    restore_autostart_line
    rb_mark source_up
}

# R8
rb_cron() {
    rb_done cron_restored && return 0
    local saved="$RUN/backup/source/crontab.mine" now
    if [[ ! -s "$saved" ]]; then
        info "合并前 SOURCE 的 crontab 里没有本目录的开机自启/守护行，不用恢复"
    else
        command -v crontab >/dev/null 2>&1 || die "SOURCE 上没有 crontab 命令，无法恢复开机自启（原来的行在 $saved）"
        step "恢复 SOURCE 的开机自启与守护（crontab 里本目录原来的 $(wc -l <"$saved") 行，原样放回原来的位置）"
        # 按合并前完整的 crontab（crontab.full）放回原来的位置；合并后别的行被改过时，按前后相邻的行定位
        src_crontab | py cronrestore "$saved" "$SRC_APP" "$RUN/backup/source/crontab.full" | crontab - || die "写 crontab 失败"
        now="$(src_crontab | py croncheck mine "$SRC_APP")"
        [[ "$now" == "$(cat "$saved")" ]] || die "恢复后 crontab 里本目录的行与合并前不同"
        ok "已恢复 SOURCE 的开机自启、日志轮转与守护"
    fi
    rb_mark cron_restored
}

# R10
rb_split_unblock() {
    rb_done split_unblocked && return 0
    if [[ -L "$SPLIT_STATE_ROOT/current.merged-$TS" ]]; then
        if [[ -e "$SPLIT_STATE_ROOT/current" || -L "$SPLIT_STATE_ROOT/current" ]]; then
            warn "拆分迁移记录 $SPLIT_STATE_ROOT/current 已经存在（有人新做了拆分？）：$SPLIT_STATE_ROOT/current.merged-$TS 留着不动，请人工检查"
        else
            mv -T "$SPLIT_STATE_ROOT/current.merged-$TS" "$SPLIT_STATE_ROOT/current" || die "改回拆分迁移记录失败"
            ok "拆分迁移记录已改回：$SPLIT_STATE_ROOT/current（split-migrate.sh rollback 可以照常使用）"
        fi
    fi
    rb_mark split_unblocked
}

cmd_rollback() {
    [[ -L "$STATE_ROOT/current" ]] || die "没有可回滚的合并记录（$STATE_ROOT/current 不存在）"
    RUN="$(readlink -f "$STATE_ROOT/current")"
    TS="$(cat "$RUN/ts")"
    BKDIR="$TGT_APP/merge-migrate-backup-$TS"
    local p mode stg
    start_log "$RUN/rollback.log"
    p="$(phase)"
    mode="$(rb_mode)"
    if [[ "$mode" == M3 && ! -f "$RUN/rb/mode" ]]; then
        # 装入的步骤在改动 TARGET 的文件之前就停下了（例如 TARGET 在运行被拒绝）：TARGET 的文件还是它自己的，按 M2 回滚
        if ssh_open soft && [[ "$(rx 'if [[ -f "$BK/install-started" ]]; then echo yes; else echo no; fi')" == no ]]; then
            info "TARGET 还没有装入任何合并文件（文件还是它自己的）：按方式 M2 回滚"
            mode=M2
        fi
    fi
    info "回滚 $RUN（apply 已完成的阶段：$p；回滚方式 $mode；输出同时记在 $RUN/rollback.log）"
    [[ -f "$RUN/rb/started" ]] && info "继续上一次没有做完的回滚（$(rb_progress)）"
    rb_precheck
    rb_source_guard "$mode"
    rb_explain "$mode"
    confirm "确认回滚？" || { info "已取消"; return 1; }
    mkdir -p "$RUN/rb" || die "无法创建 $RUN/rb"
    [[ -f "$RUN/rb/mode" ]] || printf '%s\n' "$mode" >"$RUN/rb/mode"
    : >"$RUN/rb/started"
    DIE_HINT="修好原因后再次运行 bash $SELF rollback（每一步都可以重复执行，从停下的那一步继续）"
    if [[ "$mode" != M0 ]]; then
        rb_target_stop "$mode"
        rb_target_clean "$mode"
        rb_target_files "$mode"
        rb_target_up "$mode"
        rb_source_restore "$mode"
        rb_source_up "$mode"
        rb_cron
    fi
    rm -f "$SRC_APP/MERGED-TO-NEW-SERVER.txt"
    rb_mark notice_removed
    rb_split_unblock
    printf 'rolled_back\n' >"$RUN/state"
    rm -f "$STATE_ROOT/current"
    DIE_HINT=""
    echo
    if [[ -f "$RUN/rb/target_gone" ]]; then
        ok "回滚完成（记录保留在 $RUN）。SOURCE 已恢复并运行；TARGET 没有处理（TARGET_GONE=1）"
        stg="$(tstage_path)"
        case "$mode" in
            M1)
                warn "TARGET 以后再上线时：在 TARGET 上删除合并留下的暂存目录 $stg（SOURCE 账户凭据的副本，程序不载入），例如 rm -rf '$stg'；否则以后的 plan 会拒绝"
                ;;
            M2)
                warn "TARGET 以后再上线时：在 TARGET 上执行 cd $TGT_APP && ./start.sh start 启动它（它是被合并停止的，文件没有被合并改过），并删除合并留下的暂存目录 $stg（例如 rm -rf '$stg'）"
                ;;
            *)
                warn "TARGET 以后再上线前，务必先在 TARGET 上停止程序（./start.sh stop）并把合并过去的账户目录（$RUN/moved.tsv 里的账户）移出账户目录，否则同一账户会在两台服务器同时运行"
                ;;
        esac
    else
        ok "回滚完成（记录保留在 $RUN）。SOURCE 端口段与账户已恢复并运行；TARGET 已恢复原来的账户与端口段"
        [[ "$mode" == M0 || "$mode" == M1 ]] || info "TARGET 上保留了 $BKDIR/（合并前文件的备份）与 $TGT_APP/merge-migrate-returned-$TS/（移出的账户目录，如果有），确认无用后可删除"
    fi
}

# ------------------------------------------------------------------------------------------- status
cmd_status_inner() {
    local tst="-" tacc="-" tdir="$STATE_ROOT/status" tmark="" tstg=""
    if rx 'tpid >/dev/null'; then
        if fetch_target "$tdir" 2>/dev/null; then
            tst="$tdir/t-status.json"
            tacc="$tdir/t-accounts.json"
        fi
    fi
    tmark="$(rx 'if [[ -f run/stopped ]]; then echo 1; else echo 0; fi' 2>/dev/null)"
    tstg="$(rx 'while read -r r; do for d in "$r"/.merge-migrate-*; do [[ -d "$d" ]] && printf "%s\n" "$d"; done; done < <(roots)' 2>/dev/null | paste -sd, -)"
    src_crontab | SM_T_MARK="$tmark" SM_T_STAGING="$tstg" py mstatus "$tst" "$tacc"
}

cmd_status() {
    local tok=0
    RUN=""
    if [[ -L "$STATE_ROOT/current" ]]; then
        RUN="$(readlink -f "$STATE_ROOT/current")"
        TS="$(cat "$RUN/ts")"
        BKDIR="$TGT_APP/merge-migrate-backup-$TS"
    fi
    ssh_open soft && tok=1
    if [[ -n "$RUN" ]]; then
        info "当前合并记录：$RUN（阶段：$(phase)）"
        if [[ -f "$RUN/rb/started" ]]; then
            warn "回滚进行中（$(rb_progress)）：运行 bash $SELF rollback 把回滚做完（每一步都可以重复执行）"
        elif [[ "$(phase)" != "done" ]]; then
            warn "apply 没有完成：$(phase_hint_text)"
        fi
    else
        info "没有进行中或已完成的合并记录"
    fi
    if ((tok)); then
        cmd_status_inner
    else
        warn "连不上 TARGET，只显示 SOURCE"
        src_crontab | py mstatus - -
    fi
}

# ------------------------------------------------------------------------------------------- main
main() {
    local cmd="${1:-}"
    case "$cmd" in
        plan | apply | rollback | status) ;;
        *)
            sed -n '2,24p' "$0" | sed 's/^# \{0,1\}//'
            return 2
            ;;
    esac
    need_tools
    mkdir -p "$STATE_ROOT" && chmod 700 "$STATE_ROOT" || die "无法创建 $STATE_ROOT"
    # 新服务器地址：默认用拆分迁移记下的；第一次运行时记下，之后不用再写。已记下的与这次指定的不同时拒绝（防止合并中途换了目标）
    local saved_target="" split_target=""
    [[ -f "$STATE_ROOT/target" ]] && saved_target="$(<"$STATE_ROOT/target")"
    [[ -f "$SPLIT_STATE_ROOT/target" ]] && split_target="$(<"$SPLIT_STATE_ROOT/target")"
    if [[ -z "$TARGET" ]]; then
        TARGET="${saved_target:-$split_target}"
    elif [[ -n "$saved_target" && "$TARGET" != "$saved_target" ]]; then
        die "已记下的新服务器是 $saved_target，这次指定的是 $TARGET。确实要换，先确认没有进行中的合并（status），再删除 $STATE_ROOT/target 后重新运行 plan"
    fi
    [[ -n "$TARGET" ]] || die "没有找到新服务器地址（$SPLIT_STATE_ROOT/target 不存在）：请指定，例如 TARGET=root@<新服务器IP> bash $SELF plan"
    [[ "$TARGET" =~ ^[A-Za-z0-9._-]+@[A-Za-z0-9.:_-]+$ ]] || die "TARGET 格式不对：$TARGET（应为 root@IP）"
    [[ -n "$split_target" && "$TARGET" != "$split_target" ]] && warn "这次的 TARGET（$TARGET）与拆分迁移记下的 $split_target 不同"
    [[ -n "$saved_target" ]] || { printf '%s\n' "$TARGET" >"$STATE_ROOT/target" && chmod 600 "$STATE_ROOT/target"; } || die "无法记下 TARGET"
    if [[ "$cmd" != status ]]; then
        # 同一时间只允许一个 plan/apply/rollback（文件描述符 9 持锁；后台常驻进程启动时都关掉它）
        exec 9>>"$STATE_ROOT/.lock" || die "无法打开锁文件 $STATE_ROOT/.lock"
        flock -n 9 || lock_busy_die "另一个 merge-migrate（plan/apply/rollback）" "$STATE_ROOT/.lock"
    fi
    if [[ "$cmd" == apply || "$cmd" == rollback ]]; then
        # apply/rollback 要运行几分钟：终端断开（SSH 掉线）时不中断，继续做完（输出同时记在运行目录的日志里）
        trap '' HUP
    fi
    if [[ "$cmd" == apply || "$cmd" == rollback ]] && [[ -d "$SPLIT_STATE_ROOT" ]]; then
        # apply/rollback 期间也占住 split-migrate 的锁（文件描述符 8），两个脚本不会同时改动
        exec 8>>"$SPLIT_STATE_ROOT/.lock" || die "无法打开锁文件 $SPLIT_STATE_ROOT/.lock"
        flock -n 8 || lock_busy_die "split-migrate（plan/apply/rollback）" "$SPLIT_STATE_ROOT/.lock"
        SPLIT_LOCK_HELD=1
    fi
    write_lib
    "cmd_$cmd"
}

main "$@"
