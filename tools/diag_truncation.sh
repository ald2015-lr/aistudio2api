#!/usr/bin/env bash
# AIStudio2API 抗截断诊断（docs/anti-truncation.md 7.1 的只读命令）：按“模型 × 通道”统计文本生成请求里疑似没写完的回复
# （首事件或交出内容后失败、异常结束、交出后被上游拦截、只有思考、结尾不完整等）、写到长度上限的回复与还没输出就被拦截（按设计如实返回），抗截断第 1 步之后另有
# 请求形态（req_flags）、救援结果（recovery）与“反复中断”（interrupts）的统计，以及自动打开内置工具（AUTO_BUILTIN_TOOLS，docs/auto-tools.md 7.3）
# 的提前打开、兜底打开（即兜底额外发送的次数）、想调没打开与停用的次数；第 1 步之前写入的旧记录（stream、delivered 为 -1）按旧口径统计，
# 新旧记录混在统计窗口里不会错分。结尾不完整的回复另按模型名前缀（long-、full-、full- 的工具包裹）、救援触发码与有无函数调用交叉统计，
# 结尾核对（tail_fence、tail_tag）按 recovery 分号后的结局标志计数，另数带前缀、正常结束、新口径结尾没闭合却没有核对的请求（不核对的原因只在运行日志里：
# grep -h "结尾未闭合，不核对" logs/aistudio2api.log.1 logs/aistudio2api.log | sed 's/.*不核对：//' | sort | uniq -c）；
# 末尾另有带 long-/full- 的请求跨组合计与结尾核对的比率。
# 只读：账本以只读方式打开（服务运行时按只读读者打开，没有 -wal 时加 immutable=1；有 -wal 而没有 -shm 或只读打开失败时复制到系统临时
# 目录再读，用后删除，程序目录不动），运行日志只读；不联网、不访问管理接口、不改任何配置或文件。只输出聚合数字，不输出正文、请求 ID、
# 账号或错误原文；中断记录只取原因码，不取标志里的函数名。
#
# 用法（放在程序目录的 tools/ 下运行，或用 APP_DIR 指定程序目录）：
#   bash tools/diag_truncation.sh                   最近 72 小时
#   HOURS=24 bash tools/diag_truncation.sh          统计窗口（小时，默认 72）
#   DIAG_NOW=2026-12-20T00:00:00Z bash tools/diag_truncation.sh   统计终点（RFC 3339，带 Z 或时差，默认现在）：统计终点之前 HOURS 小时，不含终点
#   APP_DIR=/path/to/app bash tools/diag_truncation.sh   指定程序目录（含 runtime/requests.db 与 logs/ 的目录）
set -u
script_dir="$(cd "$(dirname "$0")" 2>/dev/null && pwd)"
if [ -z "${APP_DIR:-}" ]; then
  for candidate in "$script_dir/.." "$script_dir" "$PWD" /www/wwwroot/Chat2API/build; do
    if [ -f "$candidate/start.sh" ]; then APP_DIR="$(cd "$candidate" && pwd)"; break; fi
  done
fi
APP_DIR="${APP_DIR:-/www/wwwroot/Chat2API/build}"
command -v python3 >/dev/null || { echo "需要 python3：apt install -y python3"; exit 1; }
python3 -I -c 'import sqlite3' 2>/dev/null || { echo "python3 没有 sqlite3 模块（自行编译时缺 sqlite 开发包），读不了用量账本"; exit 1; }
HOURS="${HOURS:-72}"
case "$HOURS" in "" | *[!0-9.]* | *.*.*) echo "HOURS 必须是正数"; exit 1 ;; esac
# 下面的 Python 按程序目录的相对路径读 runtime/requests.db 与 logs/aistudio2api.log（与 7.1 节整段复制运行时相同）
cd "$APP_DIR" 2>/dev/null || { echo "进不了程序目录 $APP_DIR：用 APP_DIR 指定（含 runtime/requests.db 与 logs/ 的目录）"; exit 1; }
export HOURS DIAG_NOW
exec python3 -I - <<'PY'
import atexit, collections, datetime, json, os, re, shutil, sqlite3, sys, tempfile, time, urllib.parse
DB, LOG = "runtime/requests.db", "logs/aistudio2api.log"
HOURS = float(os.environ.get("HOURS", "72"))
NOW = os.environ.get("DIAG_NOW", "").strip()
def parse_now(text):
    # DIAG_NOW：统计终点，RFC 3339，必须带 Z 或时差（2026-12-20T00:00:00Z、2026-12-20T08:00:00+08:00）；窗口为 [终点 - HOURS, 终点)
    match = re.fullmatch(r"(\d{4})-(\d\d)-(\d\d)[Tt ](\d\d):(\d\d):(\d\d)(\.\d+)?([Zz]|[+-]\d\d:\d\d)", text)
    try:
        moment = datetime.datetime(*map(int, match.groups()[:6]), tzinfo=datetime.timezone.utc)
    except (AttributeError, ValueError):
        sys.exit("DIAG_NOW 必须是带 Z 或时差的 RFC 3339 时间，例如 2026-12-20T00:00:00Z")
    zone = match.group(8)
    offset = 0 if zone in ("Z", "z") else (1 if zone[0] == "+" else -1) * (int(zone[1:3]) * 3600 + int(zone[4:6]) * 60)
    return moment.timestamp() + float(match.group(7) or 0) - offset
UNTIL = parse_now(NOW) if NOW else time.time()
try:
    open(DB, "rb").close()
except (FileNotFoundError, NotADirectoryError, IsADirectoryError):
    sys.exit("找不到 runtime/requests.db：请在服务器的程序目录（start.sh 所在目录）运行")
except OSError as error:
    sys.exit("账本读不到（%s）：请用 root 或运行服务的用户执行" % type(error).__name__)
WORK = None
def open_db():
    # 服务运行时 -wal、-shm 都在：按只读读者打开；没有 -wal 时加 immutable=1（不在程序目录新建任何文件）；
    # 有 -wal 而没有 -shm（服务崩溃后）或只读打开失败时，复制到临时目录再读，程序目录不动
    global WORK
    wal = os.path.exists(DB + "-wal")
    why = "有 -wal 而没有 -shm"
    if not wal or os.path.exists(DB + "-shm"):
        try:
            uri = "file:" + urllib.parse.quote(os.path.abspath(DB)) + "?mode=ro" + ("" if wal else "&immutable=1")
            con = sqlite3.connect(uri, uri=True, timeout=15)
            con.execute("PRAGMA query_only = ON")
            con.execute("SELECT 1 FROM requests LIMIT 1").fetchall()
            return con, ""
        except sqlite3.Error as error:
            why = "只读打开失败（%s）" % error
    size = os.path.getsize(DB) + (os.path.getsize(DB + "-wal") if wal else 0)
    WORK = tempfile.mkdtemp(prefix="diag_truncation_")
    atexit.register(shutil.rmtree, WORK, True)       # 中途出错或按 Ctrl+C 中断时同样删除临时副本
    if size >= 4 << 30 or shutil.disk_usage(WORK).free <= size * 2:
        sys.exit("账本读不出：%s；账本 %d MB，临时目录空间不足，不复制" % (why, size >> 20))
    copy = os.path.join(WORK, "requests.db")
    shutil.copyfile(DB, copy)
    if wal:
        shutil.copyfile(DB + "-wal", copy + "-wal")
    return sqlite3.connect(copy, timeout=15), why + "，改读临时副本"
con, note = open_db()
cols = {row[1] for row in con.execute("PRAGMA table_info(requests)")}
# 抗截断第 1 步之后才有的列：没有时按旧口径统计
EXTRA = [c for c in ("finish_reason", "rounds", "recovery", "tail", "stream", "delivered", "out_bytes", "req_flags", "interrupts", "tail_kind")
         if c in cols]
since, until = int((UNTIL - HOURS * 3600) * 1000), int(UNTIL * 1000)
rows = con.execute(
    "SELECT id, model, channel, protocol, path, status, state, first_event_ms, reply_tokens, reasoning_tokens, tool_calls, error"
    + "".join(", " + c for c in EXTRA) + " FROM requests WHERE time >= ? AND time < ? AND state <> 'overload_paused'"
    " AND protocol IN ('openai-chat','openai-responses','anthropic','gemini','interactions')"
    " AND (protocol <> 'gemini' OR path LIKE '%enerateContent%')", (since, until)).fetchall()
NON_TEXT = ("image", "banana", "imagen", "veo", "omni", "tts", "audio", "lyria", "live", "embedding")
rows = [dict(zip(["id", "model", "channel", "protocol", "path", "status", "state", "first", "reply", "reasoning", "tools", "err"] + EXTRA, r))
        for r in rows]
rows = [r for r in rows if not any(k in (r["model"] or "").lower() for k in NON_TEXT)]
want = {r["id"] for r in rows}
# 流式与否：第 1 步之后读 stream 列（第 1 步之前写入的旧记录为 -1，按旧口径）；之前只有 Gemini 原生能从路径看出，
# 其余协议在账本 bodies 表存了请求原文时只取其中的 "stream" 布尔值
streamed = {}
for r in rows:
    if r.get("stream") in (0, 1):
        streamed[r["id"]] = bool(r["stream"])
    elif ":streamGenerateContent" in (r["path"] or ""):
        streamed[r["id"]] = True
    elif ":generateContent" in (r["path"] or ""):
        streamed[r["id"]] = False
lookup = [r["id"] for r in rows if r["id"] not in streamed and r["state"] == "failed" and (r["first"] or 0) > 0]
if lookup and {row[1] for row in con.execute("PRAGMA table_info(bodies)")} >= {"id", "request"}:
    for start in range(0, len(lookup), 500):
        part = lookup[start:start + 500]
        for rid, head in con.execute("SELECT id, substr(request, 1, 65536) FROM bodies WHERE id IN (%s)" % ",".join("?" * len(part)), part):
            match = re.search(r'"stream"\s*:\s*(true|false)', head or "")
            if match:
                streamed[rid] = match.group(1) == "true"
con.close()
if WORK:
    shutil.rmtree(WORK, ignore_errors=True)
finish, maxout, own, clipped = {}, {}, {}, {}
def limit_of(text):
    # parameters.max_output_tokens：数字；被 MIN_OUTPUT_TOKENS 提高时为“300，已提高到 60000”，不带前缀按官网分段时超过总上限为“100000，已封顶到 65536”；
    # 带 long-、full- 的请求总上限固定为 LONG_OUTPUT_MAX_TOKENS，与客户端的值不同时同样写成这两种之一（两种都取后面实际采用的值）；
    # 客户端没给时为“默认”（无法判断）
    text = str(text or "")
    match = re.search(r"已(?:提高|封顶)到\s*(\d+)", text) or re.match(r"\s*(\d+)", text)
    return int(match.group(1)) if match else 0
def own_limit(text):
    # 上限就是客户端给出的值：没给、被提高或被封顶的都不是
    return re.fullmatch(r"\s*0*[1-9]\d*\s*", str(text or "")) is not None
# 客户端的值超过模型单轮上限又不分段时，最大输出一栏仍是客户端的值，另有这一行进度：实际的上限是后一个数，不算客户端给的
CUT_NOTE = re.compile(r"客户端最大输出 (\d+) 超过模型单轮上限 (\d+)")
for path in (LOG + ".1", LOG):                     # 旧文件在前，同一请求以新文件为准
    if not os.path.isfile(path):
        continue
    with open(path, "rb") as handle:
        for line in handle:
            if b'"request.finished"' not in line and "超过模型单轮上限".encode() not in line:
                continue
            try:
                entry = json.loads(line)
                req = entry.get("request") or {}
            except (ValueError, AttributeError):
                continue
            rid = req.get("id") if isinstance(req, dict) else None
            if rid in want and entry.get("event") != "request.finished":
                lowered = CUT_NOTE.match(str(entry.get("msg") or ""))
                if lowered:
                    clipped[rid] = (int(lowered.group(1)), int(lowered.group(2)))
            elif rid in want:
                finish[rid] = str(req.get("finish_reason") or "").lower()
                asked = (req.get("parameters") or {}).get("max_output_tokens")
                maxout[rid], own[rid] = limit_of(asked), own_limit(asked)
for rid, (asked, limit) in clipped.items():
    if own.get(rid) and maxout[rid] == asked:
        maxout[rid], own[rid] = limit, False
HARD = {"prohibited_content", "spii", "blocklist"}
POLICY = {"safety", "recitation", "language"}
SAVABLE = {"other", "unspecified", "malformed_function_call", "unexpected_tool_call"}
TOOLISH = {"unexpected_tool_call", "malformed_function_call"}
AUTO_TOOLS = ("search", "url", "code")              # 自动打开内置工具的标志后缀：auto_*（提前打开）、regen_*（兜底打开）、want_*（想调没打开）
AUTO_FLAGS = {p + t for p in ("auto_", "regen_", "want_") for t in AUTO_TOOLS} | {"auto_off"}
NOCONT = {"too_many_tool_calls", "missing_thought_signature"}   # 判定表第 16a 行：不是拦截理由，第一期不续写、只标“没写完”
# 扣住期间空闲期限：生成服务扣着上游事件时上游卡住（过载功能开启时的非流式请求已有输出、扣着等本次生成结束的也在这里，关闭时同样的情形记为首事件后空闲期限）
CUT = ("stream closed before finish", "协议位置", "首事件后空闲期限", "扣住期间空闲期限", "总时长上限", "等待回复超时")
def classify(r):
    fr = str(r.get("finish_reason") or finish.get(r["id"], "")).lower()
    err, state, reply = r["err"] or "", r["state"], r["reply"] or 0
    if state == "cancelled": return "取消"
    if err.startswith("AI Studio 拒绝当前输入"): return "如实:输入被拦截"
    if fr in HARD or fr in POLICY:                  # 上游拦截：已有正文时是抗截断能接着写的截断（判定表第 16 行），还没输出时没有可续写的，如实
        if reply > 0: return "疑似:交出后被上游拦截(" + fr + ")"
        return "如实:硬性拦截" if fr in HARD else "如实:内容策略或语言(" + fr + ")"
    if "policy_frame" in str(r.get("recovery") or ""): return "如实:策略提示帧嫌疑(不救)"
    rec_codes = {t for t in str(r.get("recovery") or "").split(";")[0].partition(":")[2].split(",") if t}
    for code in sorted(NOCONT):                     # 触发码全是第 16a 行那两种（没发过救援轮）才算；第 2 步之前的旧记录按结束原因认
        if (fr == code and not rec_codes) or (code in rec_codes and rec_codes <= NOCONT):
            return ("疑似:不续写的未完成(%s)" if reply > 0 else "失败:没有输出(%s)") % code
    if str(r.get("recovery") or "").startswith("partial"): return "疑似:救援未救回(保留内容按length)"
    if str(r.get("recovery") or "").startswith("failed"): return "疑似:救援未救回(按配置返回错误)"
    if state == "limited" and reply == 0:
        # 没有正文就写到上限：有函数调用时回复不是空的；不带前缀、上限就是客户端给的（日志已轮转掉、查不到的也算）时，思考与正文合计、写满就结束，
        # 是按设计的结果（官网相同），思考耗尽重发也只对带 long-、full- 的请求做。其余的（带前缀，或模型自己的上限）才是疑似没写完
        if (r["tools"] or 0) > 0: return "上限:写到长度上限(只有函数调用,按设计如实length)"
        if "req_flags" in r and not {"long", "full"} & set(str(r["req_flags"] or "").split(",")) and own.get(r["id"], True):
            return "上限:写到客户端给的上限(没有正文,按设计如实length)"
    if state == "limited": return "上限:写到长度上限(有正文,按设计如实length)" if reply > 0 else "疑似:达到上限(只有思考)"
    if state == "failed":
        if err.startswith("AI Studio 异常结束生成且没有输出"): return "失败:异常结束且没有输出(ABNORMAL_FINISH_ERROR)"
        # 第 1 步之后按 delivered 列（已向客户端交出正文、思考或调用）；之前的旧记录（-1）与没有这一列时只能按“收到过上游首个事件”近似
        known = r.get("delivered") in (0, 1)
        after = bool(r["delivered"]) if known else (r["first"] or 0) > 0
        if after:
            mode = {True: "流式", False: "非流式,内容丢弃"}.get(streamed.get(r["id"]), "流式与否未知")
            return "疑似:%s后失败(%s)" % ("交出内容" if known else "首事件", mode)
        return "失败:没有输出" + ("(断流/期限)" if any(m in err for m in CUT) else "")
    if state == "blocked":
        if fr in SAVABLE: return "疑似:异常结束(" + fr + ")"
        if fr == "malformed_response": return "疑似:异常结束(malformed_response)" if reply > 0 else "失败:没有输出(malformed_response)"
        if not fr: return "待查:上游中止(日志已轮转,原因不明)"
        return "疑似:交出后被上游拦截(" + fr + ")" if reply > 0 else "如实:其他结束(" + fr + ")"
    if reply == 0 and (r["tools"] or 0) == 0: return "疑似:只有思考没有正文" if (r["reasoning"] or 0) > 0 else "疑似:空回复"
    if r.get("tail") in ("open", "fence", "tag"): return "疑似:正常结束但结尾不完整(tail=%s)" % r["tail"]
    return "正常"
groups = collections.defaultdict(collections.Counter)
lengths = collections.defaultdict(list)
capped, unknown_cap, flagged = collections.Counter(), collections.Counter(), collections.defaultdict(collections.Counter)
outcomes, triggered = collections.defaultdict(collections.Counter), collections.defaultdict(collections.Counter)
trial = collections.defaultdict(collections.Counter)
inter, seqs = collections.defaultdict(collections.Counter), collections.defaultdict(collections.Counter)
auto = collections.defaultdict(collections.Counter)
cut_shape, cut_rescue, cut_open = (collections.defaultdict(collections.Counter) for _ in range(3))
cut_kind, shape_shift = collections.defaultdict(collections.Counter), collections.defaultdict(collections.Counter)
STRUCT = ("fence", "fence_tilde", "tag", "tag_head")      # tail_kind（新口径）的结构类；其余取值为 end 与 open 的 19 个细分
cut_all, by_prefix = collections.Counter(), collections.defaultdict(collections.Counter)
# 结尾核对（docs/anti-truncation.md 3.5.5）：触发码与结局标志（每次核对恰好一个内容标志 kept、closed、more、dropped，另可带 failed、unclosed、short、
# merged）；范围内而没核对按前缀计数
TAIL_TRIGGERS = ("tail_fence", "tail_tag")
TAIL_FLAGS = ("kept", "closed", "more", "dropped", "failed", "unclosed", "short", "merged")
tail_checks = collections.defaultdict(lambda: collections.defaultdict(collections.Counter))
unchecked = collections.defaultdict(collections.Counter)
for r in rows:
    key = (r["model"] or "?", r["channel"] or "-")
    kind = classify(r)
    groups[key][kind] += 1
    if kind in ("正常", "上限:写到长度上限(有正文,按设计如实length)"):
        lengths[key].append(r["reply"] or 0)
    flags = [f for f in str(r.get("req_flags") or "").split(",") if f]
    m = maxout.get(r["id"], 0)
    if m:
        # 带 long-、full- 的用量含不计入总上限的白耗部分（救援轮的思考、丢掉的正文、作废的各轮），正常写完的也可能接近或超过总上限：另要求这个请求
        # 确实以写到长度上限结束，不是救援没救回
        full = (r["reply"] or 0) + (r["reasoning"] or 0) >= 0.95 * m
        if "long" in flags or "full" in flags:
            full = full and r["state"] == "limited" and not str(r.get("recovery") or "").startswith(("partial", "failed"))
        capped[key] += full
    else:
        unknown_cap[key] += 1
    # 网关提前打开过内置工具（auto_search、auto_url、auto_code：发出去的请求已带工具）或兜底打开过搜索（regen_search）：“要求联网但没开工具”一项不计
    # 这样的记录（no_tools、ask_search 描述的是客户端的请求）；只兜底打开了读网页或代码执行、只有 auto_used 或 auto_off 时照常计，与日志那一行、管理页标签同一口径
    auto_handled = any(f in flags for f in ("auto_search", "auto_url", "auto_code", "regen_search"))
    if AUTO_FLAGS & set(flags):
        a = auto[key]
        early = any("auto_" + t in flags for t in AUTO_TOOLS)
        a["early"] += early
        a["early_used"] += early and "auto_used" in flags
        a["regen"] += sum("regen_" + t in flags for t in AUTO_TOOLS)   # 每个兜底打开的工具恰好对应一次额外发送
        a["want"] += any("want_" + t in flags for t in AUTO_TOOLS)
        a["off"] += "auto_off" in flags
    for flag in flags:
        flagged[key][flag] += 1
        if kind.startswith("疑似"):
            flagged[key][flag + "且疑似没写完"] += 1
    if "long" in flags or "full" in flags:       # 试用期只有带 long-、full- 的请求会被救：单独计数，便于前后对比
        trial[key]["n"] += 1
        trial[key]["suspect"] += kind.startswith("疑似")
    # 结尾不完整（tail=open/fence/tag）按模型名前缀与救援记录交叉统计。前缀按请求形态标志分桶（账本的模型列不带前缀）：用了工具包裹记 full+wrap，
    # 否则带 full 记 full、带 long 记 long，都没有记“无前缀”；救援记录按触发码：含 marker 记 marker，否则含 more 记 more，否则含结尾核对的
    # tail_fence、tail_tag 记 tail，有别的触发码记“其他”，没有记“无”。带 long-/full- 的请求另计入末尾的合计（键为 None）
    prefix = "full+wrap" if "wrap" in flags else "full" if "full" in flags else "long" if "long" in flags else "无前缀"
    cut = kind.startswith("疑似:正常结束但结尾不完整")
    if prefix != "无前缀":
        by_prefix[prefix]["n"] += 1
        by_prefix[prefix]["suspect"] += kind.startswith("疑似")
        by_prefix[prefix]["cut"] += cut
    if cut:
        tail_codes = {t for t in str(r.get("recovery") or "").split(";")[0].partition(":")[2].split(",") if t}
        rescue = ("marker" if "marker" in tail_codes else "more" if "more" in tail_codes else
                  "tail" if tail_codes & set(TAIL_TRIGGERS) else "其他" if tail_codes else "无")
        for k in ((key, None) if prefix != "无前缀" else (key,)):
            cut_shape[k][prefix + "/" + r["tail"]] += 1
            cut_rescue[k][r["tail"] + "/" + rescue] += 1
            if r["tail"] == "open":
                cut_open[k]["有函数调用" if (r["tools"] or 0) > 0 else "没有"] += 1
                if "tail_kind" in r:                # 有 tail_kind 列时按新口径细分（加列之前写入的记录为空，记“未记”）
                    cut_kind[k][r["tail_kind"] or "未记"] += 1
        if prefix != "无前缀":
            cut_all[prefix + "/" + r["tail"] + "/" + rescue] += 1
    # 结尾形态 v1→v2：只统计 tail 或 tail_kind 是结构类（fence、tag 等）的记录，不论疑似与否；tail_kind 为空（加列之前写入、或没有正文）的不计
    kind_v2 = r.get("tail_kind") or ""
    if kind_v2 and (r.get("tail") in ("fence", "tag") or kind_v2 in STRUCT):
        shift = (r.get("tail") or "空") + "→" + (kind_v2 if kind_v2 in STRUCT + ("end",) else "open:" + kind_v2)
        for k in ((key, None) if prefix != "无前缀" else (key,)):
            shape_shift[k][shift] += 1
    # 结尾核对：recovery 的触发码有 tail_fence 或 tail_tag（每请求最多 1 次）时按分号后的 tail_* 标志计数；没有而新口径结尾（tail_kind）是代码块、
    # 标签或标签头没闭合（不含信息串不是单个语言名的 ~~~，它按设计不核对）、按完成帧正常结束（分类为“正常”或“疑似:正常结束但结尾不完整”）的带前缀
    # 请求记“范围内而没核对”（截断、写到上限、失败、被拦截、取消与救援未救回的请求没有表示写完，本来就不核对；没有 tail_kind 列的账本不计）
    recovery_head, _, recovery_flags = str(r.get("recovery") or "").partition(";")
    checked = [t for t in recovery_head.partition(":")[2].split(",") if t in TAIL_TRIGGERS]
    marks = {f[len("tail_"):] for f in recovery_flags.split(",") if f.startswith("tail_")}
    if checked:
        for k in ((key, None) if prefix != "无前缀" else (key,)):
            c = tail_checks[k][checked[0]]
            c["n"] += 1
            for flag in TAIL_FLAGS:
                c[flag] += flag in marks
            c["more_unclosed"] += {"more", "unclosed"} <= marks
            # 核对没有得到回答：退回核对前的 stop（failed），或什么都没写而整条按没写完、失败结束（能力码 91 的模型核对被拦截等，不记 failed）
            lost = "failed" in marks or "kept" in marks and recovery_head.startswith(("partial", "failed"))
            c["lost"] += lost
            c["kept_ok"] += "kept" in marks and not lost
    elif prefix != "无前缀" and (kind == "正常" or cut) and (r.get("tail_kind") or "") in ("fence", "tag", "tag_head"):
        for k in (key, None):
            unchecked[k][prefix] += 1
    if r.get("recovery"):
        outcome, _, triggers = str(r["recovery"]).split(";")[0].partition(":")   # 去掉“;标志”（preamble、seam_space、same_cause、hint、official_break、wrap_degraded、one_chunk、bypass、block_rewrite、block_skip、rollback、block_switch、break_retry、check_failed、token_lost，不计入这两行；结尾核对的 tail_* 另见上面）
        codes = [t for t in triggers.split(",") if t]
        if "policy_frame" in codes:                 # 策略提示帧嫌疑按设计不救：单列，不算进 partial（未救回率）
            outcome = "如实(policy_frame)"
        elif codes and set(codes) <= NOCONT:        # 判定表第 16a 行：第一期按设计不续写，同样不算进 partial
            outcome = "不续写(" + sorted(NOCONT & set(codes))[0] + ")"
        outcomes[key]["结果=" + outcome] += 1
        for trigger in codes:
            triggered[key]["原因=" + trigger] += 1
    if "interrupts" in r and r.get("delivered") in (0, 1):   # 第 1 步之后写入的记录才有中断记录，旧记录（-1）不算
        items = [i for i in str(r["interrupts"] or "").split(";") if "=" in i]
        causes = [i.split("=", 1)[1].split(",")[0] for i in items]   # 只取原因码，不取标志（d、v<N>、t<N>、hint、bp<k>、rb<N> 等）
        inter[key]["n"] += 1
        inter[key]["中断%d次" % min(len(causes), 3)] += 1
        inter[key]["同因连续"] += any(a == b for a, b in zip(causes, causes[1:]))
        if len(causes) >= 2:
            seqs[key][">".join(causes[:4]) + (">…" if len(causes) > 4 else "")] += 1
        if "no_tools" in flags and "ask_search" in flags and not auto_handled:
            inter[key]["联网"] += 1
            inter[key]["联网且工具类"] += any(c in TOOLISH or ",ghost" in i for c, i in zip(causes, items))
def pct(values, p):
    values = sorted(values)
    return values[min(len(values) - 1, int(round((len(values) - 1) * p)))] if values else "-"
def ranked(counter):
    return "，".join("%s %d" % kv for kv in sorted(counter.items(), key=lambda kv: (-kv[1], kv[0])))
def rate(part, n):
    return "%d（%.1f%%）" % (part, part * 100.0 / n)
def show_cuts(k):
    # 结尾不完整的几行，只在有数据时打印：前缀 × 形态、形态 × 救援记录、tail=open 里有没有函数调用（tool_calls > 0）；有 tail_kind 列时
    # 另打 tail=open 按新口径的细分与结尾形态 v1→v2 的对照；有结尾核对时打各触发码的结局标志，有范围内而没核对的请求时按前缀打它的个数
    if cut_shape[k]:
        print("  结尾不完整（按前缀/形态）：" + ranked(cut_shape[k]))
        print("  结尾不完整与救援记录：" + ranked(cut_rescue[k]))
    if cut_open[k]:
        print("  其中 tail=open：有函数调用 %d，没有 %d" % (cut_open[k]["有函数调用"], cut_open[k]["没有"]))
    if cut_kind[k]:
        print("  其中 tail=open 的细分：" + ranked(cut_kind[k]))
    if shape_shift[k]:
        print("  结尾形态 v1→v2：" + ranked(shape_shift[k]))
    if tail_checks[k]:
        print("  结尾核对：" + "，".join(
            "%s %d（kept %d，closed %d，more %d，dropped %d；failed %d，unclosed %d，short %d，merged %d）"
            % ((code,) + tuple(tail_checks[k][code][f] for f in ("n",) + TAIL_FLAGS)) for code in TAIL_TRIGGERS if code in tail_checks[k]))
    if unchecked[k]:
        print("  范围内而没核对：" + ranked(unchecked[k]))
total = sum(sum(c.values()) for c in groups.values())
window = "截至 %s（不含）的 %g 小时" % (time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(UNTIL)), HOURS) if NOW else "最近 %g 小时" % HOURS
print("统计窗口：%s；文本生成请求 %d 个（不含图片、语音、视频、Omni 模型与过载刹车拒绝）；运行日志里查到结束原因的 %d 个%s"
      % (window, total, len(finish), "" if finish or "finish_reason" in EXTRA else "（运行日志里没有这些请求，异常结束只能按状态粗分）"))
if note:
    print("账本：" + note)
print("账本已有抗截断观测列：" + (", ".join(EXTRA) if EXTRA else "没有（第 1 步之前，按旧口径统计；流式与否只能从 Gemini 路径或已保存的请求原文判断）"))
print("“疑似”= 可能没写完、属于抗截断能处理的类型（含交出后被上游拦截；只有带 long-/full- 的请求会被救）；“如实”= 还没输出就被上游拦截，没有可续写的内容，按设计如实返回；"
      "“上限”= 写到长度上限，按设计如实返回（不带前缀的为客户端给的最大输出，带 long-/full- 的为 LONG_OUTPUT_MAX_TOKENS），不算在“疑似没写完”里；“待查”= 原因不明，不计入“疑似”；“失败:没有输出”不算截断。")
for key, counter in sorted(groups.items(), key=lambda kv: -sum(kv[1].values())):
    n = sum(counter.values())
    suspect = sum(v for k, v in counter.items() if k.startswith("疑似"))
    print("\n%s [%s]  请求=%d  疑似没写完=%d（%.1f%%）" % (key[0], key[1], n, suspect, suspect * 100.0 / n))
    print("  " + "，".join("%s %d" % kv for kv in counter.most_common()))
    v = lengths[key]
    print("  可见正文 token：P50=%s P90=%s P99=%s 最大=%s；输出(正文+思考)顶到上限 95%% 以上=%d（上限无法判断的 %d 个）"
          % (pct(v, .5), pct(v, .9), pct(v, .99), max(v) if v else "-", capped[key], unknown_cap[key]))
    if trial[key]:
        t = trial[key]
        print("  其中带 long-/full- 的请求：请求=%d 疑似没写完=%d（%.1f%%）" % (t["n"], t["suspect"], t["suspect"] * 100.0 / t["n"]))
    if flagged[key]:
        print("  请求形态：" + "，".join("%s %d" % kv for kv in sorted(flagged[key].items())))
    if outcomes[key]:
        print("  抗截断处理（按请求）：" + "，".join("%s %d" % kv for kv in outcomes[key].most_common())
              + ("；触发原因（按次数）：" + "，".join("%s %d" % kv for kv in triggered[key].most_common()) if triggered[key] else ""))
    show_cuts(key)
    if auto[key]:
        a = auto[key]
        print("  自动打开内置工具：提前打开 %d（其中用上 %d），兜底打开 %d（即兜底额外发送 %d 次），想调没打开 %d，因上游报错停用 %d"
              % (a["early"], a["early_used"], a["regen"], a["regen"], a["want"], a["off"]))
    if inter[key]:
        i = inter[key]
        print("  反复中断（第 1 步之后的记录 %d 个）：中断 0 次 %d，1 次 %d，2 次 %d，3 次及以上 %d；同因连续 2 次以上 %d；要求联网但没开工具 %d（其中出现工具类中断 %d）"
              % (i["n"], i["中断0次"], i["中断1次"], i["中断2次"], i["中断3次"], i["同因连续"], i["联网"], i["联网且工具类"])
              + ("；最常见的中断序列：" + "，".join("%s %d" % kv for kv in seqs[key].most_common(3)) if seqs[key] else ""))
# 带 long-/full- 的请求跨组合计：各前缀的请求数、疑似数、结尾不完整数，上面三行的合计，以及结尾不完整按“前缀/形态/救援记录”三项交叉
# （看 full+wrap 而救援记录为空的 fence、tag 有多少）
if by_prefix:
    n, suspect, cut = (sum(c[f] for c in by_prefix.values()) for f in ("n", "suspect", "cut"))
    print("\n合计（带 long-/full- 的请求）：请求=%d 疑似没写完=%d（%.1f%%） 结尾不完整=%d" % (n, suspect, suspect * 100.0 / n, cut))
    for prefix in ("full+wrap", "full", "long"):
        c = by_prefix.get(prefix)
        if c:
            print("  %s：请求=%d 疑似没写完=%d（%.1f%%） 结尾不完整=%d" % (prefix, c["n"], c["suspect"], c["suspect"] * 100.0 / c["n"], c["cut"]))
    show_cuts(None)
    if cut_all:
        print("  结尾不完整（按前缀/形态/救援记录）：" + ranked(cut_all))
    # 结尾核对的比率（N 为核对次数）：结构修好 =（closed + more − 同时 unclosed 的 more）/N，内容确实没写完 = more/N，回复不合要求 = dropped/N，
    # 核对轮失败 = failed，加上 kept 而结果为 partial、failed 的（核对没有得到回答），/N，模型确认原样完整 = 其余的 kept/N
    checks = tail_checks[None].values()
    n = sum(c["n"] for c in checks)
    if n:
        s = lambda flag: sum(c[flag] for c in checks)
        print("  结尾核对的比率（%d 次）：结构修好 %s，内容确实没写完 %s，模型确认原样完整 %s，回复不合要求 %s，核对轮失败 %s"
              % (n, rate(s("closed") + s("more") - s("more_unclosed"), n), rate(s("more"), n), rate(s("kept_ok"), n), rate(s("dropped"), n),
                 rate(s("lost"), n)))
PY
