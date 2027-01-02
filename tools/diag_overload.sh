#!/usr/bin/env bash
# AIStudio2API 模型过载快速失败与刹车的回放诊断：用用量账本里真实的请求与每次上游尝试，按“过载快速失败 + 模型级刹车”的规则
# （app/overload_guard.go 的判定、probe_gate.go 的暂停与试探、overload_run.go 的换号决定）反事实地重放，按 号池（/pro、/ultra、默认地址）
# × 模型 分别估算成功率、刹车段数与解除原因、立即拒绝与快速失败的代价（其中现网本来成功的个数）、失败请求的耗时与首事件前的过载尝试。
# 只读：只以只读方式打开用量账本（SQLite），不联网、不访问管理接口、不改任何配置或文件；只输出聚合数字，不输出账号、请求 ID 与提示词。
# 临时文件放在 mktemp -d 建的目录里，退出时删除（建不了时直接退出）。数字是回放口径，不是现网保证（假设见输出末尾）。
#
# 用法（放在程序目录的 tools/ 下运行，或用 APP_DIR 指定程序目录）：
#   bash tools/diag_overload.sh                      最近 24 小时出现过“协议错误码 14”的全部模型，按 .env 里的 OVERLOAD_RETRY、OVERLOAD_PAUSE
#                                                    （没有写时按默认 1、15s）回放
#   HOURS=72 bash tools/diag_overload.sh             回看的小时数（默认 24）
#   MODELS=gemini-4-neon,gemini-4-argon bash tools/diag_overload.sh   只看这些模型
#   RETRY=2 PAUSE=30s bash tools/diag_overload.sh    按指定设置回放（PAUSE 写时长，整数按秒）；RETRY=0 PAUSE=0 时回放结果与现网逐项相同
#   PROBES=1 PROBE_EARLY=0 bash tools/diag_overload.sh  按旧的试探规则回放（一次只放 1 个试探、不提前判定），与新规则（默认 PROBES=3、
#                                                    PROBE_EARLY=5，与 app/overload_guard.go 相同）对照；PROBES 为 1 到 5 的整数，PROBE_EARLY 为秒数（0 为不提前判定）
#   COMMIT=35 bash tools/diag_overload.sh            假定流式请求开始后多少秒写出响应头（默认 50：带排队上限的请求扣住响应头直到首个事件或 50 秒；
#                                                    回看扣住不到 50 秒的旧版本的账本时写排队上限加 5 秒）。账本 stream=0 的非流式请求不写出响应头、
#                                                    不受它与 50 秒上限约束，加列之前没有流式标记的旧记录按流式算；0 表示全部按非流式算
#   HOURLY=1 bash tools/diag_overload.sh             另按小时（UTC）输出请求数、现网与回放的失败率、其中立即拒绝的个数
#   CHECK=1 bash tools/diag_overload.sh              另以 RETRY=0 PAUSE=0 回放一遍，核对与现网逐项相同（回放本身的自检）
#   SELFTEST=1 bash tools/diag_overload.sh           用合成账本（/pro 与 /ultra 两个号池）跑一遍并做上面的核对，另核对固定的回放场景
#                                                    （提前判定与两种撤回、旧记录的估计、兜底上限、PROBE_EARLY=0 的输出），不读程序目录
#   APP_DIR=/path/to/app bash tools/diag_overload.sh 指定程序目录（含 .env、runtime/ 的目录）；LEDGER_DB=… 指定账本副本
set -u
script_dir="$(cd "$(dirname "$0")" 2>/dev/null && pwd)"
if [ -z "${APP_DIR:-}" ]; then
  for candidate in "$script_dir/.." "$script_dir" "$PWD" /www/wwwroot/Chat2API/build; do
    if [ -f "$candidate/start.sh" ]; then APP_DIR="$(cd "$candidate" && pwd)"; break; fi
  done
fi
APP_DIR="${APP_DIR:-/www/wwwroot/Chat2API/build}"
DB="${LEDGER_DB:-$APP_DIR/runtime/requests.db}"
command -v python3 >/dev/null || { echo "需要 python3：apt install -y python3"; exit 1; }
python3 -I -c 'import sqlite3' 2>/dev/null || { echo "python3 没有 sqlite3 模块（自行编译时缺 sqlite 开发包），读不了用量账本"; exit 1; }
case "${HOURS:-24}" in "" | *[!0-9.]*) echo "HOURS 必须是正数"; exit 1 ;; esac
# .env 里的两项设置（没有写时按默认值；进程环境变量 RETRY、PAUSE 优先）
env_value() { grep -E "^$1=" "$APP_DIR/.env" 2>/dev/null | tail -n 1 | cut -d= -f2- | tr -d '"[:space:]'; }
# mktemp 失败（TMPDIR 不存在、磁盘已满）时 WORK 为空，临时文件会写到根目录且不会清理：直接退出
WORK="$(mktemp -d)" && [ -n "$WORK" ] && [ -d "$WORK" ] || { echo "无法创建临时目录（检查 TMPDIR 与磁盘空间）"; exit 1; }
trap 'rm -rf "$WORK"' EXIT

cat > "$WORK/diag_overload.py" <<'PY'
import collections
import contextlib
import heapq
import io
import json
import math
import os
import random
import re
import shutil
import sqlite3
import sys
import time
import urllib.parse

ENV = os.environ
OVERLOAD = "协议错误码 14"
SUCCESS_STATES = ("completed", "tool_calls", "blocked", "limited")
# 新版本写下的刹车拒绝（state=overload_paused，没有发往上游）与过载快速失败（错误以“模型过载快速失败”开头，之后的尝试被截掉）不是原始行为：
# 跳过并计数。“换号用尽仍过载”保留：它是按原有规则换号用尽后的包装（正常状态，或响应头已写出、RETRY=0 时按原规则继续换号），每次尝试照
# 原有规则发生、逐条记在 attempts 里，只有错误文案不同，仍按过载结束计
NEW_STATE = "overload_paused"
NEW_FASTFAIL = "模型过载快速失败"
POOL_LABELS = {"": "默认地址", "pro": "/pro", "ultra": "/ultra"}

# 判定、刹车与换号决定的常量，与 app/overload_guard.go 的 defaultOverloadParams 相同（不做参数）：样本按尝试开始时刻取整桶都开始于
# 一分钟以前的最近 6 个 10 秒桶（成熟延迟 60s，不取包含 now−60s 的那一桶），不足 40 个时往前补到 40 个、不早于 30 分钟，遇到连续 5 分钟
# 没有任何尝试开始即停（空档以前的样本不再参与）；成立要求样本 ≥40、过载 ≥5、比例 ≥0.9、
# 最近 40 个样本的过载来自 ≥2 个账号与 ≥2 个请求、Wilson 下界（z=2.576）≥0.82（解除后 10 分钟内 0.75），以及按结束时刻最近 60 秒
# 过载比例 ≥0.9；暂停 PAUSE·2^级别（最多 3 级）；到期后同时最多放 probes（3）个试探：一个过载时其余仍在途就先记下、不再放新的，有成功即解除，
# 都过载、其余结束而没有成功或到兜底上限时才翻倍；试探的尝试上游接下后 early（5）秒内既没有过载也没有首个事件即提前判定成功（解除、记一个
# 成功样本），这次尝试随后以过载结束时撤回（兜底时刻之前、期间没有别的成功时按解除时的级别 +1 暂停），以别的错误结束（没有首个事件，
# 429、连接断开等）时留给本请求之后的第一个过载（同样撤回）或成功（按真实的成功），提前判定记的成功样本留在窗口里；第一张票认领后 30 秒
# 没有结论放开（这一轮有过载时从那一刻起翻倍），到期后 10 分钟没有请求解除（级别清掉，之后再成立从第 0 级、按 0.82 起算）；只收紧时闲置
# 10 分钟退出同样不保留 10 分钟内按 0.75 再次进入；流式扣住响应头最多 50 秒，余量 5 秒
RULE = dict(maturity=60.0, window=60.0, max_age=1800.0, gap=300.0, min_samples=40, min_overloads=5, ratio=0.9, z=2.576, l_trip=0.82,
            l_retrip=0.75, level_hold=600.0, max_level=3, hard_cap=30.0, idle_release=600.0, cap=50.0, margin=5.0, probes=3, early=5.0)
# 账本里最早一条尝试记录带 header_ms 的请求的完成时刻（整张表，不只 HOURS 之内：回放结果不随 HOURS 变；Unix 毫秒，升级后的版本才记；没有时为
# None。升级以来没有接下之后才失败的尝试时也没有，这时按升级前的版本估计）：不早于它完成的请求按新版本的记录处理
# （没带 header_ms 的失败尝试不会提前判定），更早的只对以过载结束的尝试按“超过 early 秒才结束的是接下之后才报的（接下耗时按 0）”估计，见
# accept_offset。header_ms 只写在上游接下之后、首个事件之前才失败的尝试上；已有上游输出的失败不写：非流式交出前扣住过的发送（失败是输出
# 中途），以及按上游已响应处理的错误（抗截断救不回、带已写输出的续写状态、工具约束违约，见 app/runtime.go 的 heldOutput）。这两类的
# 排除晚于 header_ms 本身，较早的升级版本写下的记录里它们仍可能带 header_ms：回放与开头的间隔统计把它们当作接下之后、首个事件之前的失败
HEADER_SINCE = [None]


def fail(message):
    print(message)
    sys.exit(1)


def parse_seconds(name, value, default):
    # 时长写法：0、15、15s、1m30s、500ms（整数按秒）
    text = (value or "").strip()
    if text == "":
        return default
    if re.fullmatch(r"\d+(\.\d+)?", text):
        return float(text)
    total, matched = 0.0, ""
    for amount, unit in re.findall(r"(\d+(?:\.\d+)?)(ms|s|m|h)", text):
        total += float(amount) * {"ms": 0.001, "s": 1.0, "m": 60.0, "h": 3600.0}[unit]
        matched += amount + unit
    if matched != text:
        fail("%s 写法无效：%r（例如 15s、1m、0）" % (name, value))
    return total


def parse_retry(value, default):
    text = (value or "").strip()
    if text == "":
        return default
    if not text.isdigit():
        fail("RETRY 必须是 0 到 4 的整数：%r" % value)
    return int(text)


GO_UNITS = {"ns": 1e-9, "us": 1e-6, "\u00b5s": 1e-6, "\u03bcs": 1e-6, "ms": 1e-3, "s": 1.0, "m": 60.0, "h": 3600.0}


def parse_go_duration(value):
    # 与服务读 .env 时相同（config.Load 用 time.ParseDuration）：带单位的数，可以多段（1m30s、1.5s、500ms），或单独的 0；
    # 不带单位的整数（30）不认。返回秒，写法不对时为 None
    text = (value or "").strip()
    if text in ("0", "+0", "-0"):
        return 0.0
    sign = 1.0
    if text[:1] in ("+", "-"):
        sign, text = (-1.0 if text[0] == "-" else 1.0), text[1:]
    total, pos = 0.0, 0
    for matched in re.finditer(r"(\d+(?:\.\d*)?|\.\d+)(ns|us|\u00b5s|\u03bcs|ms|s|m|h)", text):
        if matched.start() != pos:
            return None
        total += float(matched.group(1)) * GO_UNITS[matched.group(2)]
        pos = matched.end()
    if pos == 0 or pos != len(text):
        return None
    return sign * total


def env_retry(value):
    # .env 的 OVERLOAD_RETRY 按服务的规则：0 到 4 的整数（strconv.Atoi）；写法无效或超出范围时服务按默认值 1 运行。返回值与说明（有效时为空）
    text = (value or "").strip()
    if re.fullmatch(r"[+-]?\d+", text) and 0 <= int(text) <= 4:
        return int(text), ""
    return 1, "（.env 的值 %r 无效，服务按默认值 1 运行，这里同样按 1）" % value


def env_pause(value):
    # .env 的 OVERLOAD_PAUSE 按服务的规则：Go 时长写法的 0 或 5s 到 5m；写法无效（例如不带单位的 30）或超出范围时服务按默认值 15s 运行。
    # 返回秒与说明（有效时为空）
    seconds = parse_go_duration(value)
    if seconds is not None and (seconds == 0 or 5 <= seconds <= 300):
        return seconds, ""
    return 15.0, "（.env 的值 %r 无效：服务只认 0 或 5s 到 5m 的时长写法（例如 30s），按默认值 15s 运行，这里同样按 15s）" % value


def settings():
    # RETRY、PAUSE 环境变量优先（显式指定，PAUSE 的整数按秒，写错或超出范围时报错退出），其次 .env 的 OVERLOAD_RETRY、OVERLOAD_PAUSE
    # （ENV_RETRY、ENV_PAUSE，SELFTEST 时不读；按服务读 .env 的规则解析，无效时与服务一样按默认值并在输出里注明），都没有时按默认 1、15s；
    # 返回设置与每项的来源
    retry, retry_source = 1, "默认值"
    if (ENV.get("RETRY") or "").strip():
        retry, retry_source = parse_retry(ENV.get("RETRY"), 1), "环境变量 RETRY"
    elif (ENV.get("ENV_RETRY") or "").strip():
        retry, note = env_retry(ENV.get("ENV_RETRY"))
        retry_source = " .env" + note
    pause, pause_source = 15.0, "默认值"
    if (ENV.get("PAUSE") or "").strip():
        pause, pause_source = parse_seconds("PAUSE", ENV.get("PAUSE"), 15.0), "环境变量 PAUSE"
    elif (ENV.get("ENV_PAUSE") or "").strip():
        pause, note = env_pause(ENV.get("ENV_PAUSE"))
        pause_source = " .env" + note
    probes_text = (ENV.get("PROBES") or "").strip()
    if probes_text and not re.fullmatch(r"[1-5]", probes_text):
        fail("PROBES 必须是 1 到 5 的整数：%r" % probes_text)
    params = dict(retry=retry, pause=pause, commit=parse_seconds("COMMIT", ENV.get("COMMIT"), 50.0),
                  probes=int(probes_text) if probes_text else RULE["probes"], early=parse_seconds("PROBE_EARLY", ENV.get("PROBE_EARLY"), RULE["early"]))
    return params, "OVERLOAD_RETRY 取%s，OVERLOAD_PAUSE 取%s" % (retry_source, pause_source)


def wilson_lower(overloads, total, z):
    if total <= 0:
        return 0.0
    phat = overloads / total
    z2 = z * z
    return (phat + z2 / (2 * total) - z * math.sqrt(phat * (1 - phat) / total + z2 / (4 * total * total))) / (1 + z2 / total)


def backoff(failures):
    # 换号退避（app/runtime.go generateRetryBackoff）：0.2s 起翻倍，最多 2s
    delay = 0.2
    for _ in range(1, failures):
        delay = min(delay * 2, 2.0)
    return min(delay, 2.0)


def attempts_of(raw):
    try:
        items = json.loads(raw or "[]") or []
    except ValueError:
        return []
    return [a for a in items if isinstance(a, dict)] if isinstance(items, list) else []


class Request:
    """账本里的一个请求：按 queue_ms 把每次失败的尝试排开，估算每次尝试的结束时刻"""
    __slots__ = ("arrival", "steps", "success_at", "success_start", "outcome", "latency", "hour", "stream", "broken", "headers")

    def __init__(self, row):
        finished_ms, status, state, error, raw, duration, first_event, queue, stream = row
        # stream 为账本的 stream 列：1 流式、0 非流式、-1 未知（加列之前的旧记录、不经生成服务的请求）
        self.stream = stream if stream in (0, 1) else -1
        duration = max(int(duration or 0), 0) / 1000.0
        first_event = max(int(first_event or 0), 0) / 1000.0
        queue = max(int(queue or 0), 0) / 1000.0
        self.arrival = finished_ms / 1000.0 - duration
        self.hour = time.strftime("%m-%d %H:00", time.gmtime(self.arrival))
        self.latency = duration
        # 这个请求的尝试记录是否由记 header_ms 的版本写的（见 HEADER_SINCE）
        self.headers = HEADER_SINCE[0] is not None and finished_ms >= HEADER_SINCE[0]
        items = attempts_of(raw)
        responded = state in SUCCESS_STATES or first_event > 0
        # 首事件后失败（多为输出中途的上游过载）：过载判定在 app 层交出首个事件时已记成功（app/runtime.go 的 upstreamResponded），之后的错误
        # 原样结束、不进判定，回放同样按首事件记成功；客户端看到的是失败，报告的成功率与失败耗时按失败计。值为 overload（上游原样过载）或 other
        self.broken = ("overload" if OVERLOAD in (error or "") else "other") if state == "failed" and first_event > 0 else ""
        if responded:
            self.outcome = "success"
        elif status == 499 or state == "cancelled":
            self.outcome = "cancelled"
        elif OVERLOAD in (error or "") and not (error or "").startswith("本服务"):
            self.outcome = "overload"
        else:
            self.outcome = "other"
        failed = items if responded else items[:-1]
        last = None if responded or not items else items[-1]
        durations = [max(int(a.get("duration_ms") or 0), 0) / 1000.0 for a in failed]
        hard = 0
        backoffs = []
        for _ in failed:
            hard += 1
            backoffs.append(backoff(hard) if hard < 5 else 0.0)
        gap = max(queue - sum(durations) - sum(backoffs), 0.0)
        share = gap / (len(failed) + 1) if failed else gap

        def kind(a):
            # 借自补充池的尝试属于账号自己的家分区，账本里没有家分区，不计入请求号池的键
            if a.get("extra"):
                return "borrowed"
            return "overload" if OVERLOAD in (a.get("error") or "") else "neutral"
        def header(a):
            # 上游接下这次尝试的秒数（账本 header_ms，升级后的版本才记；没有时为 None）
            value = a.get("header_ms")
            if isinstance(value, (int, float)) and value > 0:
                return value / 1000.0
            return None

        def guess(a):
            # 旧记录（没有 header_ms 的版本）可以估计提前判定的尝试：只有以过载结束的。首事件后失败的请求不另外排除：客户端看到的输出中途
            # 的失败记在 error、不在 attempts 里（attempts 记的是没有交出首个事件就失败的尝试，另有 long- 交出后换号续写时旧账号的那一次，
            # 它不一定是最后一次）
            return kind(a) == "overload"
        # 每一步为（结束时刻、类别、耗时、账号、接下耗时、旧记录可估计提前判定）
        steps = []
        cursor = self.arrival
        for index, a in enumerate(failed):
            cursor += share + durations[index]
            steps.append((cursor, kind(a), durations[index], a.get("account") or "", header(a), guess(a)))
            cursor += backoffs[index]
        if last is not None:
            d = max(int(last.get("duration_ms") or 0), 0) / 1000.0
            steps.append((max(self.arrival + queue + d, cursor), kind(last), d, last.get("account") or "", header(last), guess(last)))
        self.success_at = self.arrival + first_event if responded and first_event > 0 else (self.arrival + duration if responded else None)
        # 成功那次尝试的开始时刻：取得最后一个账号的时刻（queue_ms 的定义）
        self.success_start = self.arrival + queue if responded else None
        self.steps = steps


class Gate:
    """一个“号池×模型”键的窗口判定与刹车状态机（规则同 app/overload_guard.go 与 probe_gate.go）"""

    def __init__(self, params):
        self.params = params
        self.window = collections.deque()      # 按结束时刻最近 60 秒的 (t, 是否过载)
        self.o60 = self.s60 = 0
        self.recent = collections.deque(maxlen=RULE["min_samples"])
        self.starts = {}   # 按尝试开始时刻的 10 秒桶：桶号 → [过载, 成功]
        self.durations = collections.deque(maxlen=20)
        self.state = "normal"
        self.until = self.started = self.claimed_at = 0.0
        self.level = self.saved_level = 0
        self.released_at = -1e18
        # pending 为在途的试探（请求序号）；failed 为这一轮已过载、其余试探仍在途时暂不翻倍的试探数；marker 为最近一次提前判定成功
        # （请求序号、解除时的级别、这一轮的兜底时刻），任何真实的成功清掉它（与 overloadKey.accepted 相同）
        self.pending = set()
        self.failed = 0
        self.marker = None
        self.epoch = 0
        # 只收紧（PAUSE=0）时的过载中：hot_released_at 为最近一次退出（10 分钟内再次进入按 0.75），last_seen 为最近一次观测（闲置 10 分钟即退出）
        self.hot = False
        self.hot_released_at = -1e18
        self.last_seen = -1e18
        self.episodes = self.probes = 0
        self.paused_total = 0.0
        self.releases = collections.Counter()
        self.unknown = 0
        # 试探的统计：暂停中与试探中被拒的请求序号、一轮从第一张票认领到出结论的时长（到兜底上限的按兜底时刻）、暂缓的试探过载、提前判定的
        # 撤回（按处理；carried 为那次尝试以别的错误结束、本请求之后又过载时的撤回，另计）
        self.rejected_paused, self.rejected_probing = [], []
        self.rounds = []
        self.deferred = 0
        self.misjudged = collections.Counter()
        self.carried = collections.Counter()

    def _prune(self, now):
        while self.window and self.window[0][0] < now - RULE["window"]:
            _, overload = self.window.popleft()
            if overload:
                self.o60 -= 1
            else:
                self.s60 -= 1

    def _add(self, now, overload, account, rid, start):
        self._prune(now)
        self.last_seen = now
        self.window.append((now, overload))
        if overload:
            self.o60 += 1
        else:
            self.s60 += 1
        if not account:
            # 账本没有记账号的尝试各算一个账号（只用于计不同账号数，不输出）
            self.unknown += 1
            account = "?%d" % self.unknown
        self.recent.append((now, overload, account, rid))
        slot = self.starts.setdefault(int(start // 10), [0, 0])
        slot[0 if overload else 1] += 1
        if len(self.starts) > 400:
            floor = int((now - RULE["max_age"]) // 10)
            for key in [k for k in self.starts if k < floor]:
                del self.starts[key]

    def condition(self, now, lower=None):
        r = RULE
        self._prune(now)
        n60 = self.o60 + self.s60
        if self.o60 == 0 or self.o60 / max(n60, 1) < r["ratio"]:
            return False
        # 整桶都开始于 now−maturity 之前的最近 window/10 个桶（与 overloadKey.startSample 相同：不取包含 now−maturity 的那一桶），
        # 往前补时遇到连续 gap 没有任何尝试开始即停
        hi = int((now - r["maturity"]) // 10) - 1
        lo = hi - int(r["window"] // 10)
        floor = int((now - r["max_age"]) // 10)
        gap = max(int(r["gap"] // 10), 1) if r["gap"] > 0 else 0
        o = n = empty = 0
        slot = hi
        while slot >= floor and (slot > lo or n < r["min_samples"]):
            counts = self.starts.get(slot)
            if counts and counts[0] + counts[1] > 0:
                o += counts[0]
                n += counts[0] + counts[1]
                empty = 0
            else:
                empty += 1
                if gap and empty >= gap:
                    break
            slot -= 1
        if n < r["min_samples"] or o < r["min_overloads"] or o / n < r["ratio"]:
            return False
        overloads = [e for e in self.recent if e[1]]
        if len({e[2] for e in overloads}) < 2 or len({e[3] for e in overloads}) < 2:
            return False
        if lower is None:
            lower = r["l_retrip"] if now - self.released_at < r["level_hold"] else r["l_trip"]
        return wilson_lower(o, n, r["z"]) >= lower

    def hot_at(self, now):
        # 过载中的键闲置 10 分钟（没有过载或成功）即退出（与 overloadGuard.expireHotLocked 相同）：之后再进入按 0.82，不按退出后 10 分钟内的 0.75
        if self.hot and now - self.last_seen >= RULE["idle_release"]:
            self.hot, self.hot_released_at = False, -1e18
        return self.hot

    def set_hot(self, now, value):
        if self.hot and not value:
            self.hot_released_at = now
        self.hot = value

    def hot_lower(self, now):
        # 过载中复查按 0.75；不在过载中时退出后 10 分钟内再次进入按 0.75，否则 0.82（与 overloadGuard.updateHotLocked 相同）
        if self.hot or now - self.hot_released_at < RULE["level_hold"]:
            return RULE["l_retrip"]
        return RULE["l_trip"]

    def estimate(self):
        if not self.durations:
            return 10.0
        values = sorted(self.durations)
        return values[len(values) // 2]

    def braking(self):
        return self.state != "normal"

    def release(self, now, why, keep=True, round_end=None):
        # keep 为假（到期后 10 分钟没有请求）时级别清掉：之后再成立从第 0 级、按 0.82 起算（与 probe_gate.go 的 overdue 相同）；round_end 为
        # 这一轮出结论的时刻（到兜底上限时为兜底时刻，其余为 now）
        if self.state == "normal":
            return
        self.paused_total += now - self.started
        self._round_end(now if round_end is None else round_end)
        self.state, self.saved_level, self.released_at = "normal", self.level, now
        self.pending, self.failed = set(), 0
        if not keep:
            self.saved_level, self.released_at = 0, -1e18
        self.epoch += 1
        self.releases[why] += 1

    def _round_end(self, now):
        # 这一轮试探出结论（解除或重新暂停）：记从第一张票认领到现在的时长
        if self.state == "probing":
            self.rounds.append(now - self.claimed_at)

    def repause(self, now, level):
        # 这一轮按失败翻倍（或撤回提前判定时升级）：级别改为 level（不超过 3），从现在起重新暂停，在途的试探作废（与 probe_gate.go 的 repauseLocked 相同）
        self._round_end(now)
        self.level = min(max(level, 0), RULE["max_level"])
        self.until, self.state = now + self.params["pause"] * (2 ** self.level), "paused"
        self.pending, self.failed = set(), 0
        self.epoch += 1

    def trip(self, now, level):
        self.state, self.level = "paused", min(max(level, 0), RULE["max_level"])
        self.until, self.started = now + self.params["pause"] * (2 ** self.level), now
        self.pending, self.failed = set(), 0
        self.epoch += 1
        self.episodes += 1

    def tick(self, now):
        # 到时的结论在下一个事件处补做（Go 的 Sweep 按时做）：试探到兜底上限时这一轮有过载即从兜底时刻起翻倍重新暂停（之后到期 10 分钟没有
        # 请求时接着解除），否则放开（解除的时刻照旧按 now、暂停合计不变，一轮的时长按兜底时刻）
        if self.state == "probing":
            deadline = max(self.until, self.claimed_at) + RULE["hard_cap"]
            if now >= deadline:
                if self.failed > 0 and self.params["pause"] > 0:
                    self.repause(deadline, self.level + 1)
                else:
                    self.release(now, "试探超时放开", round_end=deadline)
        if self.state == "paused" and now >= self.until + RULE["idle_release"]:
            self.release(now, "到期后 10 分钟没有请求", keep=False)

    def admit(self, now, rid):
        self.tick(now)
        if self.state == "normal":
            return "pass", None
        if now >= self.until and self.failed == 0 and len(self.pending) < self.params["probes"]:
            if not self.pending:
                self.claimed_at = now
            self.state = "probing"
            self.pending.add(rid)
            self.probes += 1
            return "probe", self.epoch
        (self.rejected_paused if self.state == "paused" else self.rejected_probing).append(rid)
        return "reject", None

    def valid(self, rid, epoch):
        return self.state == "probing" and rid in self.pending and self.epoch == epoch

    def overload(self, now, duration, account, rid):
        self.tick(now)
        self.hot_at(now)
        self._add(now, True, account, rid, now - duration)
        self.durations.append(duration)
        if self.state == "normal":
            cond = self.condition(now)
            if self.params["pause"] > 0 and cond:
                self.trip(now, self.saved_level if now - self.released_at < RULE["level_hold"] else 0)
            elif self.params["pause"] <= 0:
                self.set_hot(now, self.condition(now, self.hot_lower(now)))

    def success(self, now, account, rid, start):
        self.tick(now)
        self.hot_at(now)
        self._add(now, False, account, rid, start)
        self.marker = None
        if self.state != "normal":
            self.release(now, "成功")
        if self.params["pause"] <= 0 and self.hot:
            self.set_hot(now, self.condition(now, RULE["l_retrip"]))

    def probe_failed(self, now, rid):
        # 票仍有效（调用方已核对）：其余试探仍在途时只记下、不再放新的（暂缓），否则级别 +1 重新暂停
        self.pending.discard(rid)
        self.failed += 1
        if self.pending:
            self.deferred += 1
            return
        self.repause(now, self.level + 1)

    def inconclusive(self, now, rid):
        # 试探请求结束而没有过载证据：只交还这一张；最后一张时这一轮有过载即翻倍，否则解除（级别保留）
        self.pending.discard(rid)
        if self.pending:
            return
        if self.failed > 0 and self.params["pause"] > 0:
            self.repause(now, self.level + 1)
        else:
            self.release(now, "试探没有过载证据")

    def accepted(self, now, rid, account, start):
        # 提前判定成功（票仍有效，调用方已核对）：解除（级别保留）、记一个成功样本与撤回用的记录（与 overloadGuard.observeAccepted 相同）
        level, deadline = self.level, max(self.until, self.claimed_at) + RULE["hard_cap"]
        self.release(now, "试探提前判定成功")
        self._add(now, False, account, rid, start)
        self.marker = (rid, level, deadline)

    def confirm(self, now, rid):
        # 提前判定成功的那次尝试收到首个事件：不再记样本；这是真实的成功，与 success 一样清掉撤回用的记录（不论是不是这个请求的，与
        # overloadGuard.confirmAccepted 相同），这期间又成立的暂停按试探成功解除
        self.tick(now)
        self.marker = None
        if self.state != "normal":
            self.release(now, "成功")

    def retract(self, now, rid, carried=False):
        # 提前判定成功的那次尝试随后以过载结束，或它没有收到首个事件就以别的错误结束、这是本请求之后的第一个过载（carried，另计；与
        # overloadRun.retract 相同，都在计入这次过载之前调用）：记录还在、没过兜底时刻时按解除时的级别 +1 暂停
        self.tick(now)
        counts = self.carried if carried else self.misjudged
        marker, self.marker = self.marker, (None if self.marker is not None and self.marker[0] == rid else self.marker)
        if marker is None or marker[0] != rid:
            counts["之后已有请求成功"] += 1
        elif now >= marker[2]:
            counts["已过兜底时刻"] += 1
        else:
            level = min(marker[1] + 1, RULE["max_level"])
            if self.state == "normal":
                self.trip(now, level)
                counts["重新暂停"] += 1
            elif self.level < level:
                self.repause(now, level)
                counts["暂停升级"] += 1
            else:
                counts["已在该级别或以上"] += 1

    def close(self, now):
        if self.state != "normal":
            self.paused_total += now - self.started


def accept_offset(duration, header, early, recorded, guess):
    """试探的一次尝试从开始到提前判定成功的秒数，不会提前判定时为 None：上游接下（header，秒）后 early 秒内这次尝试没有结束。recorded 为
    这个请求由记 header_ms 的版本写（没带它的失败尝试是响应头就是错误、没有接下，或已有上游输出：非流式交出前扣住过的发送、按上游已响应
    处理的错误（抗截断救不回、带已写输出的续写状态、工具约束违约）；这两类的排除晚于 header_ms 本身，较早的升级版本写下的记录里它们仍可能
    带 header_ms，回放照样提前判定，见 HEADER_SINCE）；更早的记录没有 header_ms，只对 guess 为真的尝试（以过载结束，见 Request）估计：
    超过 early 秒才结束的按接下耗时 0 估计（响应头 503 约 1.5 秒就回，不会算进来；真实的接下耗时更长，提前判定的时刻偏早、回放的撤回
    偏多；非流式输出中途过载后丢弃的发送分不出来，同样估计）。其他失败的尝试（429、连接断开、首事件超时等）不估计，它们的提前判定与之后
    的撤回回放不到。成功的尝试账本里没有接下耗时，调用方按 0 传入（偏乐观）"""
    if early <= 0:
        return None
    if header is None:
        if recorded or not guess:
            return None
        header = 0.0
    offset = header + early
    return offset if offset < duration else None


def replay(requests, params):
    """按到达与尝试结束的时刻顺序重放一个键的全部请求；返回每个请求的回放结果（结果类别、耗时）与闸门"""
    enabled = params["retry"] > 0 or params["pause"] > 0
    gate = Gate(params)
    heap, seq = [], 0
    for rid, req in enumerate(requests):
        heapq.heappush(heap, (req.arrival, seq, "arrive", rid, -1))
        seq += 1
    result, state, last_time = {}, {}, 0.0
    while heap:
        now, _, kind, rid, index = heapq.heappop(heap)
        last_time = max(last_time, now)
        req = requests[rid]
        if kind == "arrive":
            decision, epoch = gate.admit(now, rid) if enabled else ("pass", None)
            if decision == "reject":
                result[rid] = ("rejected", 0.0)
                continue
            pinned = decision == "probe" or (gate.hot_at(now) and params["retry"] > 0 and params["pause"] <= 0)
            # accepted 为提前判定成功、还没结束的那一步；carry 为那一步没有收到首个事件就以别的错误结束（见 overloadRun.acceptCarry）
            state[rid] = dict(probe=decision == "probe", epoch=epoch, evidence=False, tight=pinned, pinned=pinned, after=0, hard=0,
                              done=False, accepted=None, carry=False)
            for i, step in enumerate(req.steps):
                heapq.heappush(heap, (step[0], seq, "step", rid, i))
                seq += 1
                # 试探的尝试：上游接下后 early 秒内没有结束即提前判定（借自补充池的不算：试探不借补充池）
                offset = accept_offset(step[2], step[4], params["early"], req.headers, step[5]) if decision == "probe" and step[1] != "borrowed" else None
                if offset is not None:
                    heapq.heappush(heap, (step[0] - step[2] + offset, seq, "early", rid, i))
                    seq += 1
            if decision == "probe" and req.success_at is not None and req.success_start is not None:
                offset = accept_offset(req.success_at - req.success_start, 0.0, params["early"], req.headers, True)
                if offset is not None:
                    heapq.heappush(heap, (req.success_start + offset, seq, "early", rid, len(req.steps)))
                    seq += 1
            end = req.success_at if req.success_at is not None else req.arrival + req.latency
            heapq.heappush(heap, (end, seq, "success" if req.success_at is not None else "end", rid, -1))
            seq += 1
            continue
        st = state.get(rid)
        if st is None or st["done"]:
            continue
        if kind == "early":
            gate.tick(now)
            if st["probe"] and not st["evidence"] and gate.valid(rid, st["epoch"]):
                start = req.success_start if index == len(req.steps) else req.steps[index][0] - req.steps[index][2]
                account = "" if index == len(req.steps) else req.steps[index][3]
                gate.accepted(now, rid, account, start)
                st["evidence"], st["accepted"] = True, index
            continue
        if kind == "success":
            if enabled and st["accepted"] == len(req.steps):
                st["accepted"] = None
                gate.confirm(now, rid)
            elif enabled:
                # 真实的成功：提前判定成功的那一步以别的错误结束之后（carry）同样按试探成功记样本（与 overloadRun.succeeded 相同）
                gate.success(now, "", rid, req.success_start if req.success_start is not None else now)
            st["done"], st["carry"] = True, False
            result[rid] = ("success", now - req.arrival)
            continue
        if kind == "end":
            st["done"] = True
            result[rid] = (req.outcome, req.latency)
            if enabled:
                gate.tick(now)
                if st["probe"] and not st["evidence"] and gate.valid(rid, st["epoch"]):
                    gate.inconclusive(now, rid)
            continue
        step = req.steps[index]
        accepted_here = st["accepted"] == index
        if accepted_here:
            st["accepted"] = None
        if step[1] != "overload" or not enabled:
            if accepted_here and enabled:
                # 提前判定成功的这次尝试没有收到首个事件就以别的错误结束（429、连接断开等）：判定没有被证实，留给本请求之后的第一个过载（撤回）
                # 或成功（真实的成功），提前判定记的成功样本留在窗口里（与 overloadRun.acceptEnd 的 acceptCarry 相同）
                st["carry"] = True
            continue
        st["hard"] += 1
        if accepted_here or st["carry"]:
            # 提前判定成功的这次尝试以过载结束，或它以别的错误结束之后本请求的第一个过载：先撤回，再计入这次过载（与 overloadRun.acceptEnd、
            # overloadedFrom 相同）
            gate.retract(now, rid, carried=not accepted_here)
            st["carry"] = False
        gate.overload(now, step[2], step[3], rid)
        if st["probe"] and not st["evidence"] and gate.valid(rid, st["epoch"]):
            gate.probe_failed(now, rid)
        if st["probe"]:
            st["evidence"] = True
        is_last = index == len(req.steps) - 1 and req.success_at is None
        if is_last:
            continue
        elapsed = now - req.arrival
        # 非流式请求（stream=0）没有响应头可写出：不会“已写出响应头”，也不受 50 秒扣住上限约束；stream 未知的按流式算
        streaming = params["commit"] > 0 and req.stream != 0
        commit = RULE["cap"] if st["pinned"] else params["commit"]
        committed = streaming and elapsed >= commit
        cap_ok = not streaming or RULE["cap"] - elapsed >= gate.estimate() + backoff(st["hard"]) + 0.2 + RULE["margin"]
        stop = False
        if committed:
            stop = False
        elif st["probe"] or st["tight"]:
            stop = (params["retry"] > 0 and st["after"] >= params["retry"]) or not cap_ok
        elif gate.braking():
            stop = params["retry"] > 0 or not cap_ok
            if not stop:
                st["pinned"] = True
        elif gate.hot and params["retry"] > 0 and params["pause"] <= 0:
            st["tight"] = st["pinned"] = True
            stop = st["after"] >= params["retry"] or not cap_ok
        if stop:
            st["done"] = True
            result[rid] = ("fastfail", now - req.arrival)
            continue
        if st["probe"] or st["tight"]:
            st["after"] += 1
    gate.close(last_time)
    return result, gate


def quant(values, q):
    # 分位数（秒）的文字；没有值时为 -
    if not values:
        return "-"
    values = sorted(values)
    return "%.1fs" % values[min(len(values) - 1, int(q * (len(values) - 1) + 0.5))]


def report(label, requests, result, gate, hourly):
    total = len(requests)
    # 客户端看到的成功：回放的 success 按首个事件计（与过载判定的成功相同），首事件后失败的（broken）仍是失败，耗时取现网的整段耗时
    ok = [r.outcome == "success" and not r.broken for r in requests]
    old_success = sum(ok)
    new_success = sum(1 for rid in range(total) if result.get(rid, ("?",))[0] == "success" and ok[rid])
    rejected = [rid for rid, v in result.items() if v[0] == "rejected"]
    fastfail = [rid for rid, v in result.items() if v[0] == "fastfail"]
    lost_rejected = sum(1 for rid in rejected if ok[rid])
    lost_fast = sum(1 for rid in fastfail if ok[rid])
    old_fail = [r.latency for rid, r in enumerate(requests) if not ok[rid]]
    new_fail = [requests[rid].latency if v[0] == "success" else v[1] for rid, v in result.items() if v[0] != "success" or not ok[rid]]
    broken = [rid for rid, r in enumerate(requests) if r.broken]
    old_over = sum(1 for r in requests for s in r.steps if s[1] == "overload")
    new_over = 0
    for rid, v in result.items():
        if v[0] == "rejected":
            continue
        cutoff = requests[rid].arrival + v[1] if v[0] == "fastfail" else float("inf")
        new_over += sum(1 for s in requests[rid].steps if s[1] == "overload" and s[0] <= cutoff + 1e-9)
    print("== %s：%d 个请求" % (label, total))
    print("  成功率：现网 %.2f%% → 回放 %.2f%%（少成功 %d 个：刹车拒绝里现网成功的 %d 个，快速失败里现网后来成功的 %d 个）" % (
        100.0 * old_success / max(total, 1), 100.0 * new_success / max(total, 1), old_success - new_success, lost_rejected, lost_fast))
    releases = "、".join("%s %d" % item for item in gate.releases.most_common()) or "无"
    print("  刹车：%d 段，试探 %d 次，暂停合计 %.1f 分钟，解除（%s）；立即拒绝 %d 个（其中现网本来就失败的 %d 个）；快速失败 %d 个" % (
        gate.episodes, gate.probes, gate.paused_total / 60.0, releases, len(rejected), len(rejected) - lost_rejected, len(fastfail)))
    if gate.probes:
        probing_ok = sum(1 for rid in gate.rejected_probing if ok[rid])
        line = "  试探：立即拒绝里暂停中 %d 个、试探中 %d 个（其中现网成功的 %d 个）；一轮从第一张票认领到出结论 中位 %s / P90 %s / 最长 %s" % (
            len(gate.rejected_paused), len(gate.rejected_probing), probing_ok, quant(gate.rounds, 0.5), quant(gate.rounds, 0.9), quant(gate.rounds, 1.0))
        if gate.params["early"] > 0:
            # 撤回按处理列出；那次尝试没有收到首个事件就以别的错误结束、本请求之后又过载时的撤回另计
            misjudged = "、".join("%s %d" % item for item in gate.misjudged.most_common()) or "无"
            carried = "、".join("%s %d" % item for item in gate.carried.most_common()) or "无"
            line += "；提前判定成功 %d 次，撤回 %d 次（%s），以别的错误结束（没有首个事件）、本请求随后又过载的撤回 %d 次（%s）" % (
                gate.releases.get("试探提前判定成功", 0), sum(gate.misjudged.values()), misjudged, sum(gate.carried.values()), carried)
        print(line + "；暂缓的试探过载 %d 次" % gate.deferred)
    print("  失败请求耗时：现网 中位 %s / P90 %s → 回放 中位 %s / P90 %s（失败 %d → %d 个）" % (
        quant(old_fail, 0.5), quant(old_fail, 0.9), quant(new_fail, 0.5), quant(new_fail, 0.9), len(old_fail), len(new_fail)))
    print("  首事件前的过载尝试：现网 %d 次 → 回放约 %d 次" % (old_over, new_over))
    if broken:
        kept = sum(1 for rid in broken if result.get(rid, ("?",))[0] == "success")
        print("  首事件后失败：%d 个（其中上游原样过载 %d 个，多为输出中途过载；过载判定按首个事件记成功，回放相同；成功率与失败耗时按失败计），"
              "回放里被拒绝或快速失败 %d 个" % (len(broken), sum(1 for rid in broken if requests[rid].broken == "overload"), len(broken) - kept))
    if hourly:
        by_hour = collections.OrderedDict()
        for rid, r in sorted(enumerate(requests), key=lambda x: x[1].arrival):
            h = by_hour.setdefault(r.hour, [0, 0, 0, 0])
            h[0] += 1
            h[1] += r.outcome != "success" or bool(r.broken)
            v = result.get(rid, ("?", 0))
            h[2] += v[0] != "success" or bool(r.broken)
            h[3] += v[0] == "rejected"
        print("  按小时（UTC，请求 / 现网失败率 / 回放失败率 / 其中立即拒绝）：")
        for hour, (n, old_f, new_f, rej) in by_hour.items():
            print("    %s %6d / %5.1f%% / %5.1f%% / %d" % (hour, n, 100.0 * old_f / n, 100.0 * new_f / n, rej))


def identical(requests, result):
    """RETRY=0 PAUSE=0 的回放结果是否与现网逐项相同：每个请求的结果类别一致，失败的耗时一致，成功的首事件时刻一致"""
    for rid, req in enumerate(requests):
        outcome, elapsed = result.get(rid, ("?", 0.0))
        if outcome != req.outcome:
            return False
        expected = (req.success_at - req.arrival) if outcome == "success" else req.latency
        if abs(elapsed - expected) > 1e-6:
            return False
    return True


def open_db(path, work):
    if not path or not os.path.isfile(path):
        fail("找不到用量账本 %s（APP_DIR 指向程序目录，或用 LEDGER_DB 指定账本副本）" % path)
    problems = []
    try:
        # 账本是 WAL 模式：服务运行时 -wal、-shm 都在，按普通只读读者打开；没有 -wal 时加 immutable=1，不在程序目录里新建 -wal、-shm
        uri = "file:" + urllib.parse.quote(os.path.abspath(path)) + "?mode=ro"
        if not os.path.exists(path + "-wal"):
            uri += "&immutable=1"
        connection = sqlite3.connect(uri, uri=True, timeout=15)
        connection.execute("PRAGMA query_only = ON")
        connection.execute("SELECT 1 FROM requests LIMIT 1").fetchall()
        return connection, ""
    except Exception as exc:
        problems.append(str(exc))
    # 只读打开失败（例如 WAL 的共享内存文件没有读权限）时复制到临时目录再读；临时目录空间不够或账本太大时放弃
    size = os.path.getsize(path) + (os.path.getsize(path + "-wal") if os.path.isfile(path + "-wal") else 0)
    if work and size < 4 << 30 and shutil.disk_usage(work).free > size * 2:
        try:
            copy = os.path.join(work, "requests-copy.db")
            shutil.copyfile(path, copy)
            if os.path.isfile(path + "-wal"):
                shutil.copyfile(path + "-wal", copy + "-wal")
            connection = sqlite3.connect(copy, timeout=15)
            connection.execute("SELECT 1 FROM requests LIMIT 1").fetchall()
            return connection, "只读打开失败（%s），改读临时副本" % problems[0]
        except Exception as exc:
            problems.append(str(exc))
    fail("无法读取用量账本：" + "；".join(problems))


def load(connection, hours, models):
    # requests 表（internal/requestdb/requestdb.go）：time 为完成时间（Unix 毫秒），*_ms 为毫秒；attempts 为最终结果之前每次失败的上游尝试
    # （JSON 数组，元素含 account、channel、error、duration_ms，借自补充池的另有 extra，见 api/ledger.go RequestAttempt）；pool 为号池
    # （ultra、pro，默认地址为空）；stream 为客户端要求流式（1、0，加列之前的旧记录为 -1，旧账本没有这一列时同样按 -1）。只读 pool、模型与结果，
    # 账号只用于计不同账号数，不输出
    columns = {row[1] for row in connection.execute("PRAGMA table_info(requests)")}
    pool_column = "pool" if "pool" in columns else "''"
    stream_column = "stream" if "stream" in columns else "-1"
    since = int(time.time() * 1000 - hours * 3600 * 1000)
    if not models:
        models = [m for (m,) in connection.execute(
            "SELECT DISTINCT model FROM requests WHERE time >= ? AND (attempts LIKE ? OR error LIKE ?)",
            (since, "%" + OVERLOAD + "%", "%" + OVERLOAD + "%"))]
    first = connection.execute("SELECT MIN(time) FROM requests WHERE attempts LIKE ?", ('%"header_ms"%',)).fetchone()
    HEADER_SINCE[0] = first[0] if first and first[0] is not None else None
    groups, skipped = collections.defaultdict(list), collections.Counter()
    # 码 14 尝试的次数（overload 为全部，recorded 为不早于 HEADER_SINCE 完成、由记 header_ms 的版本写下的请求里的，即下面比例的分母）、
    # 其中上游接下之后才报的（带 header_ms）与接下到过载的间隔（duration_ms−header_ms，秒）：核对提前判定的等待够不够
    headers = {"overload": 0, "recorded": 0, "gaps": []}
    for model in models:
        for row in connection.execute(
                "SELECT " + pool_column + ", time, status, state, error, attempts, duration_ms, first_event_ms, queue_ms, " + stream_column +
                " FROM requests WHERE model = ? AND time >= ? AND protocol != 'count_tokens'", (model, since)):
            for a in attempts_of(row[5]):
                if OVERLOAD in (a.get("error") or ""):
                    headers["overload"] += 1
                    if HEADER_SINCE[0] is not None and row[1] >= HEADER_SINCE[0]:
                        headers["recorded"] += 1
                    value = a.get("header_ms")
                    if isinstance(value, (int, float)) and value > 0:
                        headers["gaps"].append(max(int(a.get("duration_ms") or 0) - value, 0) / 1000.0)
            if row[3] == NEW_STATE or (row[4] or "").startswith(NEW_FASTFAIL):
                skipped[(row[0] or "", model)] += 1
                continue
            groups[(row[0] or "", model)].append(Request(row[1:]))
    return groups, skipped, headers


def selftest_db(work):
    """合成账本：/pro 1300 个请求、3000 个账号，/ultra 200 个请求、23 个账号；前 9 小时每小时前半小时几乎全过载（p=0.99），其余 p=0.1；
    每 4 个有一个非流式（stream=0），热段里收到首个事件的每 7 个有一个在首事件之后上游才报过载；/pro 第 4 小时起的过载尝试约三成带
    header_ms（升级后的版本、HTTP 200 之后才报的过载），之前的按旧版本没有 header_ms，两种回放口径都走到（另用一个随机数序列，不改变其余数据）；
    /pro 第 5 到 8 小时的热段另有 60 个请求：第一次尝试上游接下后过了 5 秒多才以 429 结束（带 header_ms），换号后过载，之后一半成功，试探遇到
    时提前判定成功、随后在那次过载处撤回（以别的错误结束之后的撤回；同样另用一个随机数序列，只追加行）"""
    rng = random.Random(7)
    headers = random.Random(11)
    carry = random.Random(13)
    path = os.path.join(work, "selftest-requests.db")
    conn = sqlite3.connect(path)
    conn.execute("CREATE TABLE requests (id TEXT, time INTEGER, protocol TEXT, model TEXT, pool TEXT, status INTEGER, state TEXT, "
                 "error TEXT, attempts TEXT, duration_ms INTEGER, first_event_ms INTEGER, queue_ms INTEGER, stream INTEGER)")
    start = time.time() - 20 * 3600
    rows = []
    for pool, count, accounts in (("pro", 1300, 3000), ("ultra", 200, 23)):
        for i in range(count):
            at = start + rng.random() * 18 * 3600
            hot = (at - start) % 3600 < 1800 and (at - start) < 9 * 3600
            p = 0.99 if hot else 0.1
            attempts, t, ok = [], 0.0, False
            for k in range(5):
                t += 0.3
                if rng.random() < p:
                    d = 9.0 * math.exp(rng.gauss(0, 0.6))
                    attempts.append({"account": "a%d" % rng.randrange(accounts), "channel": "playground", "duration_ms": int(d * 1000),
                                     "error": "AI Studio GenerateContent 返回 HTTP 503、协议错误码 14: This model is currently experiencing high demand."})
                    if pool == "pro" and at - start >= 4 * 3600 and headers.random() < 0.3:
                        attempts[-1]["header_ms"] = min(int(headers.uniform(300, 1500)), int(d * 1000))
                    t += d + (backoff(k + 1) if k < 4 else 0)
                else:
                    first = 4.0 * math.exp(rng.gauss(0, 0.5))
                    ok = True
                    # 热段里每 7 个有一个在首事件之后上游才报过载（输出中途过载，状态 failed、首事件时刻照记）
                    midway = hot and i % 7 == 0
                    rows.append(("%s-%d" % (pool, i), int((at + t + first + 20) * 1000), "openai-chat", "selftest-model", pool,
                                 503 if midway else 200, "failed" if midway else "completed",
                                 "AI Studio GenerateContent 返回 HTTP 503、协议错误码 14: This model is currently experiencing high demand." if midway else "",
                                 json.dumps(attempts), int((t + first + 20) * 1000), int((t + first) * 1000), int(t * 1000), 0 if i % 4 == 0 else 1))
                    break
            if not ok:
                last = attempts[-1]
                rows.append(("%s-%d" % (pool, i), int((at + t) * 1000), "openai-chat", "selftest-model", pool, 503, "failed", last["error"],
                             json.dumps(attempts), int(t * 1000), 0, int((t - last["duration_ms"] / 1000.0) * 1000), 0 if i % 4 == 0 else 1))
    # 以别的错误结束之后的撤回：第一次尝试接下（header_ms）后 6 到 15 秒流尾 429，换号后过载，一半随后成功
    overload = "AI Studio GenerateContent 返回 HTTP 503、协议错误码 14: This model is currently experiencing high demand."
    for i in range(60):
        at = start + carry.randrange(5, 9) * 3600 + carry.random() * 1800
        header = carry.uniform(0.3, 1.5)
        d = header + carry.uniform(6.0, 15.0)
        attempts = [{"account": "a%d" % carry.randrange(3000), "channel": "playground", "duration_ms": int(d * 1000), "header_ms": int(header * 1000),
                     "error": "AI Studio GenerateContent 返回 HTTP 429、协议错误码 8: Resource has been exhausted (e.g. check quota)."}]
        t = 0.3 + d + backoff(1) + 0.3
        d = 9.0 * math.exp(carry.gauss(0, 0.6))
        attempts.append({"account": "a%d" % carry.randrange(3000), "channel": "playground", "duration_ms": int(d * 1000), "error": overload})
        t += d
        if i % 2 == 0:
            t += backoff(2) + 0.3
            first = 4.0 * math.exp(carry.gauss(0, 0.5))
            rows.append(("pro-carry-%d" % i, int((at + t + first + 20) * 1000), "openai-chat", "selftest-model", "pro", 200, "completed", "",
                         json.dumps(attempts), int((t + first + 20) * 1000), int((t + first) * 1000), int(t * 1000), 1))
        else:
            rows.append(("pro-carry-%d" % i, int((at + t) * 1000), "openai-chat", "selftest-model", "pro", 503, "failed", overload,
                         json.dumps(attempts), int(t * 1000), 0, int((t - d) * 1000), 1))
    # 新版本写下的刹车拒绝与快速失败行：回放跳过
    rows.append(("pro-new-1", int((start + 3600) * 1000), "openai-chat", "selftest-model", "pro", 503, NEW_STATE,
                 "模型过载刹车中，未发往上游 | 号池=/pro | 模型=selftest-model", "[]", 1, 0, 0, 1))
    rows.append(("pro-new-2", int((start + 3601) * 1000), "openai-chat", "selftest-model", "pro", 503, "failed",
                 NEW_FASTFAIL + " | 号池=/pro | 模型=selftest-model：AI Studio GenerateContent 返回 HTTP 503、协议错误码 14: …", "[]", 9000, 0, 0, 1))
    conn.executemany("INSERT INTO requests VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)", rows)
    conn.commit()
    conn.close()
    return path


def header_lines(headers, early, hours):
    """输出开头按 header_ms 的两行（load 的 headers，含义与较早版本的例外见 HEADER_SINCE）：接下之后才报的过载与接下到过载的间隔、提前
    判定的估计口径；early 为 0 时不写超过几秒的比例与估计口径"""
    lines = []
    gaps = headers["gaps"]
    since_text = time.strftime("%m-%d %H:%M", time.localtime(HEADER_SINCE[0] / 1000.0)) if HEADER_SINCE[0] is not None else ""
    if gaps:
        # 比例的分母只数记 header_ms 的版本写下的请求里的码 14 尝试（更早的记录不会带它）；超过 early 的是提前判定等不到的（不是误判率：
        # 误判率的分母还有 early 内没有首个事件、后来成功的尝试）
        line = ("接下之后才报的过载（尝试记录的 header_ms）：码 14 尝试 %d 次，其中 %s 以后完成的（记 header_ms 的版本写下）%d 次里 HTTP 200 之后才报 %d 次"
                "（%.1f%%）；接下到过载 中位 %s / P90 %s / 最长 %s" % (
                    headers["overload"], since_text, headers["recorded"], len(gaps), 100.0 * len(gaps) / max(headers["recorded"], 1),
                    quant(gaps, 0.5), quant(gaps, 0.9), quant(gaps, 1.0)))
        if early > 0:
            late = sum(1 for g in gaps if g > early)
            line += "，超过 %gs 的 %d 次（%.1f%%：%gs 的等待没有等到、提前判定之后才报，试探遇到时先判成功、随后撤回；不是误判率）" % (
                early, late, 100.0 * late / len(gaps), early)
        lines.append(line)
    if early > 0 and headers["overload"]:
        # 提前判定的估计口径（每个分支各自写全）：旧记录只估计以过载结束的尝试；成功的尝试不论新旧都按接下耗时 0
        guess = ("以过载结束、超过 %gs 的尝试按“上游接下之后才报（接下耗时按 0）”估计提前判定与撤回（偏多；非流式请求输出中途过载后丢弃重发的"
                 "尝试分不出来，同样估计），其他失败的尝试（429、连接断开、首事件超时等）不估计、不提前判定" % early)
        if HEADER_SINCE[0] is None:
            scope = "账本里没有带 header_ms 的尝试记录（升级前的版本没有记，或升级以来没有接下之后才失败的尝试），按升级前的版本处理：" + guess
        elif HEADER_SINCE[0] > int(time.time() * 1000 - hours * 3600 * 1000) + 60000:
            scope = "%s（账本里第一条带 header_ms 的记录）以前完成的请求按升级前的版本处理，其中%s；之后完成的请求按 header_ms" % (since_text, guess)
        else:
            scope = "失败的尝试按 header_ms"
        lines.append("提前判定的估计：%s；成功的尝试账本里没有接下耗时，按 0 估计（偏乐观）" % scope)
    return lines


def scenarios(requests, headers, hours):
    """SELFTEST 的回放自检：一段合成的过载让刹车成立之后放一个试探请求，逐项核对提前判定与两种撤回、旧记录的估计、兜底上限；另按默认的
    试探规则回放合成账本的 /pro（requests，headers 为 load 的统计），核对走到了以别的错误结束之后的撤回、PROBE_EARLY=0 时输出里没有提前
    判定与撤回。返回（核对的项数、不符的项、/pro 以别的错误结束之后的撤回次数）；HEADER_SINCE 事后恢复"""
    overload = "AI Studio GenerateContent 返回 HTTP 503、协议错误码 14: This model is currently experiencing high demand."
    quota = "AI Studio GenerateContent 返回 HTTP 429、协议错误码 8: Resource has been exhausted (e.g. check quota)."
    timeout = "本服务首事件超时"
    base = 1000000.0
    # 默认设置（与 settings 的默认值相同，不受 RETRY、PAUSE、PROBES 等环境变量影响）
    defaults = dict(retry=1, pause=15.0, commit=50.0, probes=RULE["probes"], early=RULE["early"])
    checked, problems = [0], []

    def check(name, ok):
        checked[0] += 1
        if not ok:
            problems.append(name)

    def probe_row(attempts, success):
        # base+400 到达的请求：attempts 为（错误、耗时秒、接下秒或 None、借自补充池），依次失败；success 时之后换号成功（3 秒后首个事件）
        items, t = [], 0.0
        for k, (error, d, header, extra) in enumerate(attempts):
            t += 0.3
            a = {"account": "p%d" % k, "duration_ms": int(d * 1000), "error": error}
            if header is not None:
                a["header_ms"] = int(header * 1000)
            if extra:
                a["extra"] = True
            items.append(a)
            t += d + (backoff(k + 1) if k < len(attempts) - 1 or success else 0)
        arrival = base + 400
        if success:
            t += 0.3
            return (int((arrival + t + 23) * 1000), 200, "completed", "", json.dumps(items), int((t + 23) * 1000), int((t + 3) * 1000),
                    int(t * 1000), 1)
        last = items[-1]
        return (int((arrival + t) * 1000), 503, "failed", last["error"], json.dumps(items), int(t * 1000), 0,
                int((t - last["duration_ms"] / 1000.0) * 1000), 1)

    def run(rows, **changes):
        # 前面 120 个请求每 1.5 秒一个、各一次 2 秒的过载（账号各不相同）让刹车成立，试探请求到达时暂停已到期；返回（试探请求的序号、闸门）
        background = [(int((base + i * 1.5 + 2.3) * 1000), 503, "failed", overload,
                       json.dumps([{"account": "b%d" % i, "duration_ms": 2000, "error": overload}]), 2300, 0, 300, 1) for i in range(120)]
        replayed = sorted([Request(row) for row in background + rows], key=lambda r: r.arrival)
        _, gate = replay(replayed, dict(defaults, **changes))
        return next((rid for rid, r in enumerate(replayed) if abs(r.arrival - (base + 400)) < 0.01), -1), gate

    def offsets(req):
        return [accept_offset(s[2], s[4], RULE["early"], req.headers, s[5]) for s in req.steps]

    saved = HEADER_SINCE[0]
    try:
        HEADER_SINCE[0] = 0
        _, before = run([])
        level = min(before.level + 1, RULE["max_level"])
        # 429（接下后 10 秒才结束）提前判定成功，换号后过载：以别的错误结束之后的撤回，按解除时的级别 +1 重新暂停
        _, gate = run([probe_row([(quota, 10.0, 1.0, False), (overload, 3.0, None, False)], False)])
        check("前提：试探请求按试探放行", gate.probes == before.probes + 1)
        check("429 之后过载：提前判定成功一次", gate.releases.get("试探提前判定成功", 0) == 1)
        check("429 之后过载：另计的撤回、重新暂停", dict(gate.carried) == {"重新暂停": 1} and not gate.misjudged)
        check("429 之后过载：级别 +1、暂停中", gate.state == "paused" and gate.level == level)
        # 撤回之后记录已清掉：同一请求再过载不再撤回
        _, gate = run([probe_row([(quota, 10.0, 1.0, False), (overload, 3.0, None, False), (overload, 3.0, None, False)], False)])
        check("429 之后过载两次：只撤回一次", dict(gate.carried) == {"重新暂停": 1} and not gate.misjudged)
        # 借自补充池的过载不属于这个键：不撤回，之后键内的过载才撤回
        _, gate = run([probe_row([(quota, 10.0, 1.0, False), (overload, 3.0, None, True)], False)])
        check("429 之后借来的过载：不撤回、正常", not gate.carried and not gate.misjudged and gate.state == "normal")
        _, gate = run([probe_row([(quota, 10.0, 1.0, False), (overload, 3.0, None, True), (overload, 3.0, None, False)], False)])
        check("429 之后借来的过载不算、之后键内的过载撤回", dict(gate.carried) == {"重新暂停": 1})
        # 429 之后换号成功：真实的成功，不撤回；提前判定与这次成功各记一个成功样本
        rid, gate = run([probe_row([(quota, 10.0, 1.0, False)], True)])
        check("429 之后成功：不撤回、记录清掉、正常", not gate.carried and not gate.misjudged and gate.marker is None and gate.state == "normal")
        check("429 之后成功：这个请求的成功样本 2 个", sum(1 for e in gate.recent if e[3] == rid and not e[1]) == 2)
        # 429 之后再 429（不是过载，不用掉留给之后的撤回）、之后换号成功：不撤回
        _, gate = run([probe_row([(quota, 10.0, 1.0, False), (quota, 3.0, None, False)], True)])
        check("429 之后再 429、之后成功：不撤回、正常", not gate.carried and not gate.misjudged and gate.state == "normal")
        # 兜底时刻按这一轮第一张票认领起算（不是提前判定的时刻）：提前判定后 30 秒内、认领后 30 秒以外的过载不撤回
        _, gate = run([probe_row([(quota, 10.0, 1.0, False), (timeout, 18.0, None, False), (overload, 3.0, None, False)], False)])
        check("兜底时刻从认领起算：提前判定后 30 秒内、认领后 30 秒以外的过载不撤回", dict(gate.carried) == {"已过兜底时刻": 1})
        # 提前判定成功的那次尝试以过载结束：直接撤回
        _, gate = run([probe_row([(overload, 10.0, 1.0, False)], False)])
        check("提前判定的尝试以过载结束：直接撤回、重新暂停", dict(gate.misjudged) == {"重新暂停": 1} and not gate.carried)
        # 撤回在计入这次过载之前：提前判定之后别的请求又有 8 次过载（按结束时刻最近 60 秒 8 次过载、1 个成功，不成立），计入这次过载才成立；
        # 撤回仍按解除时的级别 +1 重新暂停，不是这次过载先让刹车成立、撤回再升级
        others = [(int((base + 406.6 + 0.3 * k + 1.3) * 1000), 503, "failed", overload,
                   json.dumps([{"account": "e%d" % k, "duration_ms": 1000, "error": overload}]), 1300, 0, 300, 1) for k in range(8)]
        _, gate = run([probe_row([(overload, 10.0, 1.0, False)], False)] + others)
        check("撤回在计入这次过载之前：重新暂停（不是暂停升级）", dict(gate.misjudged) == {"重新暂停": 1} and gate.level == level)
        # 没有提前判定的试探：先过载（试探失败），之后的 429 不留给之后的过载，再过载不撤回
        _, gate = run([probe_row([(overload, 3.0, None, False), (quota, 3.0, None, False), (overload, 3.0, None, False)], False)])
        check("试探先过载、之后 429 再过载：没有提前判定与撤回", gate.releases.get("试探提前判定成功", 0) == 0 and not gate.carried and
              not gate.misjudged)
        # 过了兜底时刻（第一张票认领后 30 秒）的撤回不处理
        _, gate = run([probe_row([(quota, 10.0, 1.0, False), (timeout, 25.0, None, False), (overload, 3.0, None, False)], False)])
        check("过了兜底时刻：不撤回、正常", dict(gate.carried) == {"已过兜底时刻": 1} and gate.state == "normal")
        _, gate = run([probe_row([(quota, 10.0, 1.0, False), (overload, 3.0, None, False)], False)], early=0.0)
        check("PROBE_EARLY=0：没有提前判定与撤回", gate.releases.get("试探提前判定成功", 0) == 0 and not gate.carried and not gate.misjudged)
        # 旧记录（没有 header_ms）只估计以过载结束的尝试，首事件后失败的请求里的也估计；新记录按 header_ms
        HEADER_SINCE[0] = None
        req = Request(probe_row([(timeout, 12.0, None, False), (overload, 12.0, None, False)], False))
        check("旧记录：中性失败不估计、过载按接下耗时 0 估计", offsets(req) == [None, RULE["early"]])
        items = json.dumps([{"account": "x", "duration_ms": 9000, "error": overload}, {"account": "y", "duration_ms": 12000, "error": overload}])
        req = Request((int((base + 80) * 1000), 503, "failed", overload, items, 80000, 40000, 22000, 1))
        check("旧记录：首事件后失败的请求的过载尝试都估计（含最后一次）", req.broken == "overload" and offsets(req) == [RULE["early"]] * 2)
        HEADER_SINCE[0] = 0
        req = Request(probe_row([(quota, 12.0, 1.0, False), (overload, 12.0, None, False)], False))
        check("新记录：带 header_ms 的中性失败提前判定、没带 header_ms 的过载不提前判定", offsets(req) == [1.0 + RULE["early"], None])
        # 兜底上限：这一轮有过载时从兜底时刻起翻倍，之后到期 10 分钟没有请求接着解除；没有过载时放开的时刻照旧、一轮的时长按兜底时刻
        deadline = 17.0 + RULE["hard_cap"]
        gate = Gate(defaults)
        gate.trip(0.0, 0)
        for rid in (1, 2, 3):
            gate.admit(16.0 + rid, rid)
        gate.probe_failed(20.0, 1)
        gate.tick(deadline + 7.0)
        check("兜底上限有过载：从兜底时刻起重新暂停、一轮 30 秒", gate.state == "paused" and gate.level == 1 and
              abs(gate.until - (deadline + 30.0)) < 1e-9 and gate.rounds == [RULE["hard_cap"]])
        gate = Gate(defaults)
        gate.trip(0.0, 0)
        for rid in (1, 2):
            gate.admit(16.0 + rid, rid)
        gate.probe_failed(20.0, 1)
        gate.tick(deadline + 30.0 + RULE["idle_release"] + 5.0)
        check("兜底上限有过载、之后到期 10 分钟没有请求：接着解除、级别清掉", gate.state == "normal" and gate.saved_level == 0 and
              dict(gate.releases) == {"到期后 10 分钟没有请求": 1} and gate.rounds == [RULE["hard_cap"]])
        gate = Gate(defaults)
        gate.trip(0.0, 0)
        gate.admit(17.0, 1)
        gate.tick(deadline + 9.0)
        check("兜底上限没有过载：放开的时刻照旧、一轮按兜底时刻", gate.state == "normal" and abs(gate.paused_total - (deadline + 9.0)) < 1e-9 and
              gate.rounds == [RULE["hard_cap"]])
        # 同一键有更新的提前判定之后，较早的那个请求再过载：记录已不是它的，不撤回，更新的记录留着
        gate = Gate(defaults)
        gate.trip(0.0, 0)
        gate.admit(16.0, 1)
        gate.accepted(21.0, 1, "a", 16.0)
        gate.trip(25.0, 1)
        gate.admit(56.0, 2)
        gate.accepted(61.0, 2, "b", 56.0)
        gate.retract(62.0, 1, carried=True)
        check("更新的提前判定之后较早的请求过载：不撤回、记录留着", dict(gate.carried) == {"之后已有请求成功": 1} and
              gate.state == "normal" and gate.marker is not None and gate.marker[0] == 2)
        # 较早的提前判定收到首个事件（真实的成功）之后，更新的那个提前判定随后过载：记录已清掉，不撤回
        gate = Gate(defaults)
        gate.trip(0.0, 0)
        gate.admit(16.0, 1)
        gate.accepted(21.0, 1, "a", 16.0)
        gate.trip(25.0, 0)
        gate.admit(41.0, 2)
        gate.accepted(46.0, 2, "b", 41.0)
        gate.confirm(47.0, 1)
        gate.retract(48.0, 2)
        check("较早的提前判定收到首个事件之后更新的那个过载：不撤回、正常", dict(gate.misjudged) == {"之后已有请求成功": 1} and
              gate.state == "normal")
    finally:
        HEADER_SINCE[0] = saved
    # 合成账本的 /pro（第 5 到 8 小时的热段有 429 之后过载的请求）按默认的试探规则回放
    _, gate = replay(requests, defaults)
    carried = sum(gate.carried.values())
    check("合成账本 /pro：有提前判定成功与以别的错误结束之后的撤回", gate.releases.get("试探提前判定成功", 0) > 0 and carried > 0)
    result, gate = replay(requests, dict(defaults, probes=1, early=0.0))
    buffer = io.StringIO()
    with contextlib.redirect_stdout(buffer):
        for line in header_lines(headers, 0.0, hours):
            print(line)
        report("", requests, result, gate, False)
    text = buffer.getvalue()
    check("PROBE_EARLY=0：输出没有超过几秒的比例、估计口径与提前判定、撤回次数",
          bool(text) and "提前判定" not in text and "撤回" not in text and "超过" not in text)
    late = sum(1 for g in headers["gaps"] if g > 8.0)
    check("PROBE_EARLY=8：超过几秒按 8 秒数", bool(headers["gaps"]) and any("超过 8s 的 %d 次" % late in line for line in header_lines(headers, 8.0, hours)))
    return checked[0], problems, carried


def main():
    params, origin = settings()
    if params["retry"] > 4:
        fail("RETRY 必须是 0 到 4 的整数：%d" % params["retry"])
    if params["pause"] != 0 and not 5 <= params["pause"] <= 300:
        fail("PAUSE 必须是 0（不刹车）或 5s 到 5m 的时长：%gs" % params["pause"])
    try:
        hours = float(ENV.get("HOURS") or 24)
    except ValueError:
        fail("HOURS 必须是正数")
    work = ENV.get("WORK_DIR") or ""
    selftest = bool(ENV.get("SELFTEST"))
    check = selftest or bool(ENV.get("CHECK"))
    if selftest:
        db = selftest_db(work)
        source = "合成账本（SELFTEST=1）"
    else:
        db = ENV.get("DB_PATH") or ""
        source = db
    connection, note = open_db(db, work)
    models = [m.strip() for m in (ENV.get("MODELS") or "").split(",") if m.strip()]
    groups, skipped, headers = load(connection, hours, models)
    connection.close()
    print("用量账本：%s%s；最近 %g 小时" % (source, "（%s）" % note if note else "", hours))
    print("回放设置：OVERLOAD_RETRY=%d OVERLOAD_PAUSE=%gs（最长 %gs；%s）COMMIT=%gs PROBES=%d PROBE_EARLY=%gs；判定常量与 app/overload_guard.go 相同" % (
        params["retry"], params["pause"], params["pause"] * 8, origin, params["commit"], params["probes"], params["early"]))
    for line in header_lines(headers, params["early"], hours):
        print(line)
    if not groups:
        print("最近 %g 小时没有出现过“%s”的请求（或 MODELS 指定的模型没有请求），没有可回放的内容" % (hours, OVERLOAD))
    failures = []
    zero = dict(params, retry=0, pause=0.0)
    for (pool, model), requests in sorted(groups.items(), key=lambda kv: (["", "pro", "ultra"].index(kv[0][0]) if kv[0][0] in ("", "pro", "ultra") else 3, -len(kv[1]))):
        requests.sort(key=lambda r: r.arrival)
        result, gate = replay(requests, params)
        label = "%s · %s" % (POOL_LABELS.get(pool, pool), model)
        if skipped.get((pool, model)):
            label += "（跳过新版本已写过的刹车拒绝与快速失败 %d 条）" % skipped[(pool, model)]
        report(label, requests, result, gate, bool(ENV.get("HOURLY")))
        if check:
            same, _ = replay(requests, zero)
            if not identical(requests, same):
                failures.append(label)
    if check:
        if failures:
            print("自检：RETRY=0 PAUSE=0 时回放与现网不一致：" + "；".join(failures))
        else:
            print("自检：RETRY=0 PAUSE=0 时回放与现网逐项相同（%d 组）" % len(groups))
    problems = []
    if selftest:
        # 场景按整份合成账本核对（不受 HOURS、MODELS 的筛选影响）
        connection, _ = open_db(db, work)
        full, _, full_headers = load(connection, 24.0, [])
        connection.close()
        pro = sorted(full.get(("pro", "selftest-model"), []), key=lambda r: r.arrival)
        count, problems, carried = scenarios(pro, full_headers, 24.0)
        if problems:
            print("自检：回放场景不符：" + "；".join(problems))
        else:
            print("自检：回放场景 %d 项逐项符合（提前判定与两种撤回、旧记录的估计、兜底上限、PROBE_EARLY=0 的输出；合成账本 /pro 按默认规则"
                  "以别的错误结束之后的撤回 %d 次）" % (count, carried))
    print("说明：被放行请求的每次尝试结果与耗时与现网相同；尝试结束时间按 queue_ms 估算；借自补充池的尝试不计入请求号池的键；被拒绝按 0 秒 503 计；"
          "流式请求 COMMIT 秒后视为已写出响应头（之后按原规则换号；加列之前没有流式标记的旧记录按流式算），非流式请求（账本 stream=0）不写出响应头、"
          "不受 50 秒上限约束；快速失败的请求在那次过载结束时以 503 结束、之后的尝试不发生；首事件后失败的请求（多为输出中途过载）与现网一样按首个事件"
          "记过载判定的成功，成功率与失败耗时按失败计；同账号重发（流尾过载在同账号重新生成）不记在 attempts 里，回放看不到。"
          "新版本功能开启时非流式请求首事件后的过载会丢弃已有输出、重发或换号，换号的那次照现网按过载尝试计，所以 RETRY=0 PAUSE=0 的回放不等于关闭功能。"
          "数字是回放口径，只输出聚合数字（不含账号、请求 ID 与提示词）。")
    if (check and failures) or problems:
        sys.exit(2)


if __name__ == "__main__":
    main()
PY

env_retry=""
env_pause=""
if [ -z "${SELFTEST:-}" ]; then
  env_retry="$(env_value OVERLOAD_RETRY)"
  env_pause="$(env_value OVERLOAD_PAUSE)"
fi
ENV_RETRY="$env_retry" ENV_PAUSE="$env_pause" DB_PATH="$DB" WORK_DIR="$WORK" python3 -I "$WORK/diag_overload.py"
