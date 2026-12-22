#!/usr/bin/env python3
# D8（diag_trial_plan.py）：只读核对 ListModels 第 96 项（下标 95）、“订阅不含此模型”403 与试用档账户的对应关系。
# 用法（在服务目录里，或把服务目录作为第一个参数）：
#   python3 -I tools/diag_trial_plan.py [服务目录] [--model gemini-4-neon] [--since 2026-12-16] [--tz 0] [--now 2026-12-18T12:00:00Z] [--auth 路径] [--logs]
# 只读：不发请求、不加锁、不写任何文件。.env 只取 AISTUDIO_AUTH_STATES 与 ULTRA_ONLY_MODELS 两行。
# 输出只有计数、模型名、权益档与日期，不输出邮箱、账户名、路径与上游原文。
import collections
import datetime
import json
import os
import re
import sys

TIERS = {0: "Free", 1: "Pro", 2: "Ultra", 3: "Plus"}
TIER_ORDER = ["Free", "Pro", "Ultra", "Plus"]
F96_ORDER = ["真", "假", "空", "无此项", "其他值", "目录无此模型", "没有目录"]
KIND_ORDER = ["订阅不含此模型", "通用无权限", "需要验证账号", "其他原文"]
SUB = "订阅不含此模型"
STALE_SECONDS = 72 * 3600  # 与管理页 PERMISSION_DENIED_STALE_HOURS 相同
RECHECK_SECONDS = 7 * 86400  # 设计里的默认复查天数
MIN_ACCOUNTS = 3  # 设计里“渠道受限模型”至少要几个不同账户吃过这句
FORBIDDEN_MODEL_PREFIX = "无权限（模型）: "
FORBIDDEN_PAUSE_SUFFIX = "次返回 403 无权限，自动暂停"
ENV_KEYS = ("AISTUDIO_AUTH_STATES", "ULTRA_ONLY_MODELS")
DEFAULT_ULTRA_ONLY = "gemini-4-carbon"
ERRORS = collections.Counter()  # 读不出的文件，只记种类与个数


def parse_args(argv):
    opts = {"root": ".", "model": "gemini-4-neon", "since": "2026-12-16", "tz": 0.0, "now": None, "auth": None, "logs": False}
    rest = list(argv)
    while rest:
        item = rest.pop(0)
        if item in ("--model", "--since", "--tz", "--now", "--auth") and rest:
            opts[item[2:]] = rest.pop(0)
        elif item == "--logs":
            opts["logs"] = True
        elif not item.startswith("--"):
            opts["root"] = item
        else:
            sys.exit("未知参数（只认 --model --since --tz --now --auth --logs 与服务目录）")
    opts["tz"] = float(opts["tz"])
    opts["model"] = norm_model(opts["model"])
    return opts


def norm_model(name):
    name = str(name or "").strip().lower()
    return name[len("models/"):] if name.startswith("models/") else name


GO_TIME = re.compile(r"^(\d{4})-(\d\d)-(\d\d)[T ](\d\d):(\d\d):(\d\d)(\.\d+)?(Z|[+-]\d\d:?\d\d)?$")


def parse_time(value):
    """Go 的 RFC3339（纳秒、本机时区）或 unix 秒，返回 unix 秒；零值与读不出的为 None"""
    if isinstance(value, (int, float)) and not isinstance(value, bool):
        return float(value) if value > 0 else None
    if not isinstance(value, str):
        return None
    m = GO_TIME.match(value.strip())
    if not m:
        return None
    year, month, day, hh, mm, ss = (int(m.group(i)) for i in range(1, 7))
    if year <= 1:
        return None
    frac = float(m.group(7) or 0)
    zone = m.group(8) or "Z"
    offset = 0
    if zone != "Z":
        sign = -1 if zone[0] == "-" else 1
        digits = zone[1:].replace(":", "")
        offset = sign * (int(digits[:2]) * 3600 + int(digits[2:]) * 60)
    try:
        base = datetime.datetime(year, month, day, hh, mm, ss, tzinfo=datetime.timezone.utc)
    except ValueError:
        return None
    return base.timestamp() + frac - offset


def load_json(path, kind):
    try:
        with open(path, "rb") as f:
            return json.loads(f.read().decode("utf-8"))
    except FileNotFoundError:
        ERRORS[kind + "：文件不存在"] += 1
    except Exception:
        ERRORS[kind + "：读不出"] += 1
    return None


def read_env(root):
    """只取 .env 里 ENV_KEYS 这几行的值；其他行（可能有 Key）不保存、不输出"""
    found = {}
    try:
        with open(os.path.join(root, ".env"), encoding="utf-8") as f:
            for line in f:
                line = line.strip()
                if line.startswith("export "):
                    line = line[len("export "):].strip()
                for key in ENV_KEYS:
                    if line.startswith(key + "="):
                        found[key] = line.split("=", 1)[1].strip().strip('"').strip("'")
    except Exception:
        pass
    return found


def env_auth_paths(root, override, env):
    value = (override or os.environ.get("AISTUDIO_AUTH_STATES") or env.get("AISTUDIO_AUTH_STATES") or "").strip()
    parts = [p.strip() for p in (value or "auth").split(",") if p.strip()]
    return [p if os.path.isabs(p) else os.path.join(root, p) for p in parts]


def ultra_only_models(env):
    """ULTRA_ONLY_MODELS：进程环境变量非空时用它，否则 .env 这一行（空值表示没有规则），都没有时为默认值"""
    value = os.environ.get("ULTRA_ONLY_MODELS") or None
    source = "进程环境变量"
    if value is None and "ULTRA_ONLY_MODELS" in env:
        value, source = env["ULTRA_ONLY_MODELS"], ".env"
    if value is None:
        value, source = DEFAULT_ULTRA_ONLY, "默认值"
    return set(norm_model(p) for p in value.split(",") if p.strip()), source


def account_dirs(paths):
    """与 internal/aistudio 的账户扫描相同：账户 ID 为目录名（多为邮箱，只在内存里用，不输出）；以“.”开头的目录跳过"""
    dirs = {}

    def is_account(d):
        return os.path.isfile(os.path.join(d, "storage-state.json")) or os.path.isfile(os.path.join(d, "account.json"))

    for p in paths:
        if os.path.isfile(p):
            if os.path.basename(p) == "storage-state.json":
                d = os.path.dirname(os.path.abspath(p))
                dirs[os.path.basename(d)] = d
            continue
        if not os.path.isdir(p):
            continue
        if is_account(p):
            dirs[os.path.basename(os.path.abspath(p))] = p
            continue
        try:
            names = os.listdir(p)
        except Exception:
            ERRORS["账户根目录：列不出"] += 1
            continue
        for name in names:
            if name.startswith("."):
                continue
            d = os.path.join(p, name)
            if os.path.isdir(d) and is_account(d):
                dirs[name] = d
    return dirs


def primary_dir(paths):
    if not paths:
        return None
    p = os.path.abspath(paths[0])
    return os.path.dirname(p) if os.path.isfile(p) else p


def f96_of(row):
    if len(row) <= 95:
        return "无此项"
    v = row[95]
    if v is True or (type(v) in (int, float) and v == 1):
        return "真"
    if v is False or (type(v) in (int, float) and v == 0):
        return "假"
    if v is None:
        return "空"
    return "其他值"


def access_of(row):
    if len(row) > 82 and isinstance(row[82], list) and all(type(x) is int for x in row[82]):
        return "[" + ",".join(str(x) for x in sorted(row[82])) + "]"
    return "无"


def access_allows(modes, tier):
    """与 benefit.go 的 modelAllowedByTier 相同：没有访问方式为不限；3 允许 Pro 与 Ultra，4 只允许 Ultra"""
    if modes in ("无", "[]"):
        return True
    values = set(modes.strip("[]").split(","))
    if tier == "Pro":
        return "3" in values
    if tier == "Ultra":
        return "3" in values or "4" in values
    return False


def read_blob(cat, key):
    data = load_json(os.path.join(cat, "blobs", key + ".json"), "目录 blob")
    if not isinstance(data, dict) or data.get("kind") != "playground":
        return None
    raw = data.get("raw")
    if not (isinstance(raw, list) and raw and isinstance(raw[0], list)):
        ERRORS["目录 blob：原文格式不认得"] += 1
        return None
    models, long_rows = {}, 0
    for row in raw[0]:
        if not isinstance(row, list) or not row or not isinstance(row[0], str):
            continue
        if len(row) > 95:
            long_rows += 1
        models[norm_model(row[0])] = (f96_of(row), access_of(row))
    return {"models": models, "long_rows": long_rows}


def message_kind(message):
    lower = str(message or "").lower()
    if "verify-account" in lower or "must be verified" in lower:
        return "需要验证账号"
    if "subscription does not include" in lower:
        return SUB
    if "does not have permission" in lower or "permission_denied" in lower or "permission denied" in lower:
        return "通用无权限"
    return "其他原文"


def tier_row(counter, key_fn=None):
    """按 Free/Pro/Ultra/Plus 排的一行：'a | b | c | d | 合计'"""
    values = [counter[key_fn(t) if key_fn else t] for t in TIER_ORDER]
    return " | ".join(str(v) for v in values) + " | %d" % sum(values)


def main():
    o = parse_args(sys.argv[1:])
    root = o["root"]
    now = parse_time(o["now"]) if o["now"] else datetime.datetime.now(datetime.timezone.utc).timestamp()
    # 只写日期的 --since 按 --tz 的当地零点
    since = parse_time(o["since"]) if "T" in o["since"] else parse_time(o["since"] + "T00:00:00Z")
    if since is not None and "T" not in o["since"]:
        since -= o["tz"] * 3600
    if now is None or since is None:
        sys.exit("--now 或 --since 写法不对（例：2026-12-16 或 2026-12-18T12:00:00Z）")
    tz = datetime.timezone(datetime.timedelta(hours=o["tz"]))
    M = o["model"]
    since_label = datetime.datetime.fromtimestamp(since, tz).strftime("%m-%d")

    def day(ts):
        if ts is None:
            return "无"
        d = datetime.datetime.fromtimestamp(ts, tz).date()
        today = datetime.datetime.fromtimestamp(now, tz).date()
        if (today - d).days > 6:
            return "更早"
        return d.strftime("%m-%d")

    def day_keys(counter):
        return sorted(counter, key=lambda k: ("0" if k == "更早" else "1" + k if k != "无" else "2"))

    env = read_env(root)
    ultra_only, ultra_only_source = ultra_only_models(env)
    cat = os.path.join(root, "runtime", "model-catalogs")
    index = load_json(os.path.join(cat, "index.json"), "目录 index")
    index = index if isinstance(index, dict) else {}
    entries = index.get("accounts") if isinstance(index.get("accounts"), dict) else {}
    paths = env_auth_paths(root, o["auth"], env)
    dirs = account_dirs(paths)
    pdir = primary_dir(paths)

    def registry_file(name, kind):
        data = load_json(os.path.join(pdir, name), kind) if pdir else None
        data = data.get("accounts") if isinstance(data, dict) else None
        return data if isinstance(data, dict) else {}

    registry = registry_file(".permission-denied.json", "403 登记")
    auth_req = registry_file(".auth-required.json", "需要登录登记")
    org_dis = registry_file(".org-disabled.json", "组织停用登记")

    # 目录 blob：每份只读一次；份号按引用账户数排序后编号（不输出内容键）
    blobs = {}
    for e in entries.values():
        k = e.get("p") if isinstance(e, dict) else None
        if k and k not in blobs:
            blobs[k] = read_blob(cat, k)

    # 每个账户的数据（只在内存里用账户 ID）
    accounts = {}
    for aid, d in dirs.items():
        e = entries.get(aid) if isinstance(entries.get(aid), dict) else None
        rt = load_json(os.path.join(d, "runtime-state.json"), "运行态")
        rt = rt if isinstance(rt, dict) else {}
        access = rt.get("model_access") if isinstance(rt.get("model_access"), dict) else {}
        cooldowns = rt.get("cooldowns") if isinstance(rt.get("cooldowns"), dict) else {}
        tier = e.get("t") if e else rt.get("benefit_tier")
        tier = TIERS.get(tier if type(tier) is int else 0, "其他档")
        blob = blobs.get(e.get("p")) if e and e.get("p") else None
        accounts[aid] = {
            "tier": tier, "entry": e, "blob_key": e.get("p") if e else None, "blob": blob,
            "at": parse_time(e.get("at")) if e else None,
            "access": {norm_model(k): v for k, v in access.items() if isinstance(v, dict)},
            "cooldowns": {norm_model(k): v for k, v in cooldowns.items() if isinstance(v, dict)},
            "denied": {},
        }
        reg = registry.get(aid)
        if isinstance(reg, dict) and isinstance(reg.get("models"), dict):
            for mk, mv in reg["models"].items():
                if isinstance(mv, dict) and mv.get("channels"):
                    accounts[aid]["denied"][norm_model(mk)] = mv

    def sub_denied(a, model):
        rec = a["denied"].get(model)
        return rec if rec and message_kind(rec.get("message")) == SUB else None

    def f96_for(a, model):
        if a["blob_key"] is None:
            return "没有目录"
        if a["blob"] is None:
            return "没有目录"
        got = a["blob"]["models"].get(model)
        return got[0] if got else "目录无此模型"

    def verified_times(a, model):
        """这个账户在模型上两个通道的成功时间（unix 秒；没有时间的成功记为 0）"""
        times = []
        for key in (model, "build:" + model):
            acc = a["access"].get(key)
            if acc and acc.get("state") == "verified":
                times.append(parse_time(acc.get("checked_at")) or 0)
        return times

    def cooling403(a):
        for c in a["cooldowns"].values():
            until = parse_time(c.get("until"))
            reason = str(c.get("reason") or "").strip()
            if until and until > now and (reason.startswith(FORBIDDEN_MODEL_PREFIX) or reason.endswith(FORBIDDEN_PAUSE_SUFFIX)):
                return True
        return False

    def ui_bucket(aid, a):
        """近似管理页“出问题(403)”的分类：返回 (类型, 不陈旧的模型列表)；不计入时类型为 None"""
        if not a["denied"]:
            return None, []
        if (auth_req.get(aid) or {}).get("kind") == "login" or aid in org_dis:
            return "排除", []
        if any(message_kind(v.get("message")) == "需要验证账号" for v in a["denied"].values()):
            return "需要验证账号", []
        cooling = cooling403(a)
        fresh = [m for m, v in a["denied"].items()
                 if cooling or (parse_time(v.get("last_at")) or 0) >= now - STALE_SECONDS]
        if not fresh:
            return "全部陈旧", []
        return ("单个模型无权限" if len(fresh) == 1 else "多个模型无权限"), fresh

    OTHER_AFTER = "另一通道之后仍成功、这一通道403"
    OTHER_BEFORE = "另一通道只在之前成功、这一通道403"
    ok_label = since_label + "后成功、无403"
    before_label = "只在" + since_label + "前成功"

    def usage(a, model):
        """账户在这个模型上的调用情况（Playground 键为模型名，Build 键为 build:模型名）。
        有 403 登记时，另一通道的成功要不早于这条 403 的首次时间、也不早于分界，才算“之后仍成功”"""
        rec = a["denied"].get(model)
        denied_channels = set(rec.get("channels") or []) if rec else set()
        first = parse_time(rec.get("first_at")) if rec else None
        cut = max(since, first) if first is not None else since
        verified_any, after, before, verified_on_denied, other_after = False, False, False, False, False
        for channel, key in (("playground", model), ("build", "build:" + model)):
            acc = a["access"].get(key)
            if not acc or acc.get("state") != "verified":
                continue
            verified_any = True
            if channel in denied_channels:
                verified_on_denied = True
                continue
            ts = parse_time(acc.get("checked_at"))
            if ts is not None and ts >= cut:
                other_after = True
            if ts is not None and ts >= since:
                after = True
            else:
                before = True
        if rec:
            if verified_on_denied:
                return "同通道先成功后403"
            if other_after:
                return OTHER_AFTER
            return OTHER_BEFORE if verified_any else "只有403"
        if after:
            return ok_label
        if before:
            return before_label
        return "没有调用记录"

    USAGE_ORDER = ["只有403", "同通道先成功后403", OTHER_AFTER, OTHER_BEFORE, ok_label, before_label, "没有调用记录"]

    # 起点：同权益里这个模型第 MIN_ACCOUNTS 早的“订阅不含此模型”首次时间（不足时取最早的），零星的旧 403 不把起点拉早。
    # 设计里“有把握 / 没把握”和“渠道受限模型”都按它算
    firsts_by = collections.defaultdict(list)
    for a in accounts.values():
        for m, v in a["denied"].items():
            t = parse_time(v.get("first_at"))
            if message_kind(v.get("message")) == SUB and t is not None:
                firsts_by[(a["tier"], m)].append(t)
    first_deny = {k: sorted(v)[min(MIN_ACCOUNTS, len(v)) - 1] for k, v in firsts_by.items()}

    def ok_after_first_deny(a, model):
        """同权益这个模型的起点之后，这个账户成功过（只看还在的成功记录）；起点还没形成（被拒的不足 MIN_ACCOUNTS 个）时看 7 天内"""
        if len(firsts_by.get((a["tier"], model), [])) < MIN_ACCOUNTS:
            return any(ts >= now - RECHECK_SECONDS for ts in verified_times(a, model))
        t0 = first_deny[(a["tier"], model)]
        return any(ts > t0 for ts in verified_times(a, model))

    # ---------------- 段 0 概况
    print("== 0. 概况（日期按 UTC%+g，分界 %s，目标模型 %s）" % (o["tz"], since_label, M))
    tiers_idx = collections.Counter(TIERS.get(e.get("t"), "其他档") for e in entries.values() if isinstance(e, dict))
    print("目录 index：版本 %s，账户 %d（%s），有 Playground 目录 %d，目录份数 %d（读不出 %d）" % (
        index.get("version"), len(entries), " / ".join("%s %d" % (t, tiers_idx[t]) for t in TIER_ORDER if tiers_idx[t]),
        sum(1 for e in entries.values() if isinstance(e, dict) and e.get("p")), len(blobs),
        sum(1 for b in blobs.values() if b is None)))
    print("账户目录 %d（index 里有 %d，没有 %d）；index 里已删除的账户 %d" % (
        len(dirs), sum(1 for a in dirs if a in entries), sum(1 for a in dirs if a not in entries),
        sum(1 for a in entries if a not in dirs)))
    print("403 登记账户 %d（有目标模型 %d）；需要登录登记 login %d / suspect %d；组织停用登记 %d" % (
        len(registry), sum(1 for a in accounts.values() if M in a["denied"]),
        sum(1 for v in auth_req.values() if isinstance(v, dict) and v.get("kind") == "login"),
        sum(1 for v in auth_req.values() if isinstance(v, dict) and v.get("kind") == "suspect"), len(org_dis)))
    print("ULTRA_ONLY_MODELS（%s）：%s" % (ultra_only_source, ", ".join(sorted(ultra_only)) or "没有规则"))
    if ERRORS:
        print("读不出：" + "；".join("%s %d" % kv for kv in sorted(ERRORS.items())))

    # ---------------- 段 1 第 96 项按模型 × 权益档
    paid_models = set()
    for b in blobs.values():
        if b:
            paid_models.update(m for m, (f, _) in b["models"].items() if f == "真")
    paid_models.add(M)
    print("\n== 1. 第 96 项按模型 × 权益档（账户数；只计账户目录还在的）")
    print("模型 | 权益 | 目录有此模型 | 真 | 假 | 空 | 无此项 | 第83项访问方式(账户数)")
    for model in sorted(paid_models):
        for tier in TIER_ORDER:
            states, modes = collections.Counter(), collections.Counter()
            for a in accounts.values():
                if a["tier"] != tier or not a["blob"]:
                    continue
                got = a["blob"]["models"].get(model)
                if got:
                    states[got[0]] += 1
                    modes[got[1]] += 1
            if sum(states.values()):
                print("%s | %s | %d | %d | %d | %d | %d | %s" % (
                    model, tier, sum(states.values()), states["真"], states["假"], states["空"], states["无此项"],
                    " ".join("%s:%d" % kv for kv in sorted(modes.items()))))
    combos = collections.defaultdict(lambda: [0, collections.Counter()])
    for a in accounts.values():
        if a["blob"]:
            key = tuple(sorted(m for m, (f, _) in a["blob"]["models"].items() if f == "真"))
            combos[key][0] += 1
            combos[key][1][a["tier"]] += 1
    print("-- 第 96 项为真的模型组合 | 账户数 | 按权益（最多的一行应接近 D1 的 2658，用来核对脚本读得对不对）")
    for key, (n, by) in sorted(combos.items(), key=lambda kv: -kv[1][0]):
        print("%s | %d | %s" % (", ".join(key) or "（没有）", n, " ".join("%s %d" % (t, by[t]) for t in TIER_ORDER if by[t])))

    # ---------------- 段 2 同一份目录被谁共用
    per_blob = collections.defaultdict(list)
    for aid, a in accounts.items():
        if a["blob"] and M in a["blob"]["models"]:
            per_blob[a["blob_key"]].append(aid)
    ordered = sorted(per_blob.items(), key=lambda kv: -len(kv[1]))
    print("\n== 2. 含 %s 的目录（按内容只存一份；第 96 项不参与内容键，同一份目录的原文来自最先写入它的账户）" % M)
    print("目录 | 第96项 | 第83项 | 账户数 | 按权益 | %s后成功无403 | 有%s的403 | 其中“订阅不含此模型” | 引用账户同步日期(最早~最晚)" % (since_label, M))
    verdict = collections.Counter()
    for i, (k, ids) in enumerate(ordered, 1):
        f96, modes = blobs[k]["models"][M]
        by = collections.Counter(accounts[a]["tier"] for a in ids)
        ok_after = sum(1 for a in ids if usage(accounts[a], M) == ok_label)
        denied = [a for a in ids if M in accounts[a]["denied"]]
        sub = sum(1 for a in denied if sub_denied(accounts[a], M))
        ats = [accounts[a]["at"] for a in ids if accounts[a]["at"]]
        if i <= 20:
            print("目录#%d | %s | %s | %d | %s | %d | %d | %d | %s~%s" % (
                i, f96, modes, len(ids), " ".join("%s %d" % (t, by[t]) for t in TIER_ORDER if by[t]),
                ok_after, len(denied), sub, day(min(ats) if ats else None), day(max(ats) if ats else None)))
        verdict["份数·" + f96] += 1
        verdict["账户·" + f96] += len(ids)
        if set(by) == {"Ultra"}:
            verdict["只被Ultra引用·" + f96] += 1
        if ok_after == len(ids):
            verdict["引用账户全部成功·" + f96] += 1
        if ok_after and denied:
            verdict["成功与403同在·" + f96] += 1
    if len(ordered) > 20:
        print("（另有 %d 份目录未逐行列出，计入下面的汇总）" % (len(ordered) - 20))
    for label in ("份数", "账户", "只被Ultra引用", "引用账户全部成功", "成功与403同在"):
        parts = ["%s %d" % (f, verdict[label + "·" + f]) for f in F96_ORDER if verdict[label + "·" + f]]
        print("汇总·%s：%s" % (label, "，".join(parts) or "0"))

    # ---------------- 段 3 交叉表
    print("\n== 3. 权益 × %s 调用情况 × 自己目录里 %s 的第 96 项（账户数）" % (M, M))
    print("（“之后仍成功”：另一通道的成功不早于这条 403 的首次时间、也不早于分界 %s；早于的算“只在之前成功”）" % since_label)
    print("权益 | 调用情况 | " + " | ".join(F96_ORDER) + " | 合计")
    table = collections.Counter()
    for a in accounts.values():
        table[(a["tier"], usage(a, M), f96_for(a, M))] += 1
    for tier in TIER_ORDER + ["其他档"]:
        for u in USAGE_ORDER:
            row = [table[(tier, u, f)] for f in F96_ORDER]
            if sum(row):
                print("%s | %s | %s | %d" % (tier, u, " | ".join(str(x) for x in row), sum(row)))

    # ---------------- 段 4 同步日期与第 96 项
    print("\n== 4. 目录同步日期（index 的 at）× %s 的第 96 项（账户数）" % M)
    print("同步日期 | 账户数 | " + " | ".join(F96_ORDER[:6]) + " | 目录原文有第96项的行(账户数)")
    by_day = collections.defaultdict(collections.Counter)
    for a in accounts.values():
        if not a["blob"]:
            continue
        d = day(a["at"])
        by_day[d]["账户"] += 1
        by_day[d][f96_for(a, M)] += 1
        if a["blob"]["long_rows"]:
            by_day[d]["有长行"] += 1
    for d in day_keys(by_day):
        c = by_day[d]
        print("%s | %d | %s | %d" % (d, c["账户"], " | ".join(str(c[f]) for f in F96_ORDER[:6]), c["有长行"]))
    print("-- 含 %s 的目录按“引用账户里最早的同步日期”（目录写入不晚于这一天）" % M)
    first_day = collections.defaultdict(collections.Counter)
    for k, ids in ordered:
        ats = [accounts[a]["at"] for a in ids if accounts[a]["at"]]
        first_day[day(min(ats) if ats else None)][blobs[k]["models"][M][0]] += 1
    for d in day_keys(first_day):
        print("%s | %s" % (d, "，".join("%s %d 份" % (f, first_day[d][f]) for f in F96_ORDER if first_day[d][f])))

    # ---------------- 段 5 403 原文、通道与日期
    print("\n== 5. %s 的 403 登记：权益 × 原文类别 × 通道（账户数），以及首次/最近日期" % M)
    kinds, firsts, lasts = collections.Counter(), collections.defaultdict(collections.Counter), collections.defaultdict(collections.Counter)
    for a in accounts.values():
        rec = a["denied"].get(M)
        if not rec:
            continue
        kind = message_kind(rec.get("message"))
        ch = "+".join(sorted(rec.get("channels") or []))
        kinds[(a["tier"], kind, ch)] += 1
        firsts[kind][day(parse_time(rec.get("first_at")))] += 1
        lasts[kind][day(parse_time(rec.get("last_at")))] += 1
    for (tier, kind, ch), n in sorted(kinds.items(), key=lambda kv: (TIER_ORDER.index(kv[0][0]) if kv[0][0] in TIER_ORDER else 9, kv[0][1], kv[0][2])):
        print("%s | %s | %s | %d" % (tier, kind, ch, n))
    for kind in sorted(firsts):
        print("%s 首次：%s；最近：%s" % (
            kind, " ".join("%s:%d" % (d, firsts[kind][d]) for d in day_keys(firsts[kind])),
            " ".join("%s:%d" % (d, lasts[kind][d]) for d in day_keys(lasts[kind]))))

    # ---------------- 段 6 漏斗：目录里 M 第 96 项为真的账户都去哪了；截图里的 747 与升级时的播种预览
    print("\n== 6. 目录里 %s 第 96 项为真的账户，按管理页口径分到哪一类（账户数，自上而下互斥）" % M)
    funnel_order = ["需要登录/组织停用", "403单个模型（就是" + M + "）", "403单个模型（别的模型）", "403多个模型（含" + M + "）",
                    "403多个模型（不含" + M + "）", "需要验证账号", "403全部陈旧", since_label + "后成功无403",
                    "只在" + since_label + "前成功", "没有调用记录"]
    funnel = collections.Counter()
    ui_total = collections.Counter()
    ui_kind = collections.Counter()
    for aid, a in accounts.items():
        bucket, fresh = ui_bucket(aid, a)
        if bucket == "单个模型无权限":
            ui_total[fresh[0]] += 1
            ui_kind[(message_kind(a["denied"][fresh[0]].get("message")), a["tier"])] += 1
        if f96_for(a, M) != "真":
            continue
        if (auth_req.get(aid) or {}).get("kind") == "login" or aid in org_dis:
            cls = "需要登录/组织停用"
        elif bucket == "单个模型无权限":
            cls = "403单个模型（就是" + M + "）" if fresh == [M] else "403单个模型（别的模型）"
        elif bucket == "多个模型无权限":
            cls = "403多个模型（含" + M + "）" if M in fresh else "403多个模型（不含" + M + "）"
        elif bucket == "需要验证账号":
            cls = "需要验证账号"
        elif bucket == "全部陈旧":
            cls = "403全部陈旧"
        else:  # 没有 403 登记
            cls = usage(a, M).replace("、无403", "无403")
        funnel[(a["tier"], cls)] += 1
    print("类别 | " + " | ".join(TIER_ORDER) + " | 合计")
    for cls in funnel_order:
        if sum(funnel[(t, cls)] for t in TIER_ORDER):
            print("%s | %s" % (cls, tier_row(funnel, lambda t: (t, cls))))
    print("-- 管理页“403 单个模型无权限”近似数（全部账户，不论目录）：%d；按模型：%s" % (
        sum(ui_total.values()), " ".join("%s:%d" % kv for kv in ui_total.most_common(12))))
    print("-- 同一格按原文类别 × 权益：类别 | " + " | ".join(TIER_ORDER) + " | 合计")
    for kind in KIND_ORDER:
        if sum(ui_kind[(kind, t)] for t in TIER_ORDER):
            print("%s | %s" % (kind, tier_row(ui_kind, lambda t: (kind, t))))

    # 播种预览：升级时从 403 登记里认出的“订阅不含此模型”（任一模型）
    seed_cls = collections.Counter()
    seed_rec = collections.Counter()
    seed_models = collections.Counter()
    seed_cls_order = ["在“403单个模型无权限”格", "403多个模型", "403全部陈旧（72小时前）", "需要验证账号", "需要登录/组织停用"]
    cls_of = {"单个模型无权限": seed_cls_order[0], "多个模型无权限": seed_cls_order[1], "全部陈旧": seed_cls_order[2],
              "需要验证账号": seed_cls_order[3], "排除": seed_cls_order[4]}
    for aid, a in accounts.items():
        subs = [(m, v) for m, v in a["denied"].items() if message_kind(v.get("message")) == SUB]
        if not subs:
            continue
        bucket, _ = ui_bucket(aid, a)
        seed_cls[(cls_of.get(bucket, "其他"), a["tier"])] += 1
        for m, v in subs:
            last = parse_time(v.get("last_at")) or 0
            count = v.get("count") if type(v.get("count")) is int else 0
            if last < now - RECHECK_SECONDS:
                grade = "7天前被拒（记下、到期待复查）"
            elif count <= 1 and ok_after_first_deny(a, m):
                grade = "只被拒1次且之前成功过（只挡1小时）"
            else:
                grade = "7天内被拒（挡到最近一次+7天）"
            for _ in v.get("channels") or []:
                seed_rec[(grade, a["tier"])] += 1
                seed_models[m] += 1
    print("-- 播种预览：403 登记里有“%s”（任一模型）的账户，按管理页分类 × 权益：类别 | %s | 合计" % (SUB, " | ".join(TIER_ORDER)))
    for cls in seed_cls_order + ["其他"]:
        if sum(seed_cls[(cls, t)] for t in TIER_ORDER):
            print("%s | %s" % (cls, tier_row(seed_cls, lambda t: (cls, t))))
    print("-- 播种预览：会写入的记录（账户×模型×通道），按把握程度 × 权益：类别 | %s | 合计" % " | ".join(TIER_ORDER))
    for grade in ("7天内被拒（挡到最近一次+7天）", "只被拒1次且之前成功过（只挡1小时）", "7天前被拒（记下、到期待复查）"):
        if sum(seed_rec[(grade, t)] for t in TIER_ORDER):
            print("%s | %s" % (grade, tier_row(seed_rec, lambda t: (grade, t))))
    print("-- 播种预览按模型：%s" % (" ".join("%s:%d" % kv for kv in seed_models.most_common(15)) or "没有"))

    # ---------------- 段 7 其他付费限定模型
    models7 = set(paid_models)
    for a in accounts.values():
        models7.update(m for m, v in a["denied"].items() if message_kind(v.get("message")) == SUB)
    print("\n== 7. 各模型：403“%s” / 其他 403 / %s后成功无403 / 其中自己目录第96项为真（账户数，按 Free/Pro/Ultra/Plus）" % (SUB, since_label))
    for model in sorted(models7):
        sub, other, ok, ok96 = collections.Counter(), collections.Counter(), collections.Counter(), collections.Counter()
        for a in accounts.values():
            rec = a["denied"].get(model)
            if rec:
                (sub if message_kind(rec.get("message")) == SUB else other)[a["tier"]] += 1
            elif usage(a, model) == ok_label:
                ok[a["tier"]] += 1
                if f96_for(a, model) == "真":
                    ok96[a["tier"]] += 1
        fmt = lambda c: "/".join(str(c[t]) for t in TIER_ORDER)
        print("%s | %s | %s | %s | %s" % (model, fmt(sub), fmt(other), fmt(ok), fmt(ok96)))

    # 渠道受限模型（设计第五节的新口径）：按权益分开；至少 MIN_ACCOUNTS 个账户吃过这句、同权益里有账户在起点之后成功过，
    # 并且不是 ULTRA_ONLY_MODELS（对 Pro）、目录访问方式本来就允许这个权益
    print("-- 渠道受限模型（新口径，只看 Pro/Ultra）：模型 | 权益 | 吃过这句的账户 | 起点（第%d早的首次） | 起点之后同权益成功且无此403的账户 | 排除原因 | 进集合" % MIN_ACCOUNTS)
    qualifying = collections.defaultdict(set)
    for model in sorted(models7):
        for tier in ("Pro", "Ultra"):
            denied_n = sum(1 for a in accounts.values() if a["tier"] == tier and sub_denied(a, model))
            if not denied_n:
                continue
            t0 = first_deny.get((tier, model))
            ok_n = sum(1 for a in accounts.values()
                       if a["tier"] == tier and not sub_denied(a, model) and ok_after_first_deny(a, model))
            reasons = []
            if tier == "Pro" and model in ultra_only:
                reasons.append("ULTRA_ONLY_MODELS")
            if any(a["tier"] == tier and a["blob"] and model in a["blob"]["models"]
                   and not access_allows(a["blob"]["models"][model][1], tier) for a in accounts.values()):
                reasons.append("目录访问方式不允许")
            if denied_n < MIN_ACCOUNTS:
                reasons.append("不足%d个账户" % MIN_ACCOUNTS)
            if ok_n == 0:
                reasons.append("同权益没人成功")
            if not reasons:
                qualifying[tier].add(model)
            print("%s | %s | %d | %s | %d | %s | %s" % (model, tier, denied_n, day(t0), ok_n, "、".join(reasons) or "无",
                                                       "是" if not reasons else "否"))
    marked = collections.Counter()
    for a in accounts.values():
        if a["tier"] in ("Pro", "Ultra") and any(sub_denied(a, m) for m in a["denied"]):
            hit = any(sub_denied(a, m) for m in qualifying[a["tier"]])
            marked[(a["tier"], "会标为试用档（已实测）" if hit else "只记号×模型、不标")] += 1
    print("-- 播种后 Pro/Ultra 的分类预览：%s" % ("；".join(
        "%s %s %d" % (t, label, marked[(t, label)]) for t in ("Pro", "Ultra")
        for label in ("会标为试用档（已实测）", "只记号×模型、不标") if marked[(t, label)]) or "没有"))

    restricted = [a for a in accounts.values() if a["tier"] in ("Pro", "Ultra") and sub_denied(a, M)]
    print("-- 有 %s“%s”403 的 Pro/Ultra 账户，在别的模型上：吃这句 / 其他 403 / %s后成功无403" % (M, SUB, since_label))
    cascade_rows = []
    for model in sorted(models7 - {M}):
        d = sum(1 for a in restricted if sub_denied(a, model))
        x = sum(1 for a in restricted if model in a["denied"] and not sub_denied(a, model))
        s = sum(1 for a in restricted if usage(a, model) == ok_label)
        if d or x or s:
            print("%s | %d | %d | %d" % (model, d, x, s))
        excluded = any(a["tier"] == "Pro" for a in restricted) and model in ultra_only
        if not excluded:
            cascade_rows.append((model, d, s))
    print("（共 %d 个账户）" % len(restricted))

    # ---------------- 段 8 自动判读（只是把上面的数按规则读一遍，最终以人看为准）
    shared_with_sub = set(k for k, ids in ordered if any(sub_denied(accounts[a], M) for a in ids))
    print("\n== 8. 自动判读（%s）" % M)
    for tier in ("Ultra", "Pro"):
        ok_accounts = [a for a in accounts.values() if a["tier"] == tier and usage(a, M) == ok_label]
        c = collections.Counter(f96_for(a, M) for a in ok_accounts)
        own = collections.Counter(f96_for(a, M) for a in ok_accounts if a["blob_key"] not in shared_with_sub)
        print("%s 且%s的账户 %d 个：自己目录里第 96 项 %s；其中目录不与“%s”403 账户共用的 %d 个：%s" % (
            tier, ok_label, len(ok_accounts), "，".join("%s %d" % (f, c[f]) for f in F96_ORDER if c[f]) or "无",
            SUB, sum(own.values()), "，".join("%s %d" % (f, own[f]) for f in F96_ORDER if own[f]) or "无"))
    c = collections.Counter(f96_for(a, M) for a in restricted)
    print("有“%s”403 的 Pro/Ultra 账户 %d 个：自己目录里第 96 项 %s" % (
        SUB, len(restricted), "，".join("%s %d" % (f, c[f]) for f in F96_ORDER if c[f]) or "无"))
    post = [(k, ids) for k, ids in ordered if min([accounts[a]["at"] or 0 for a in ids]) >= since]
    c = collections.Counter(blobs[k]["models"][M][0] for k, _ in post)
    print("引用账户最早同步也在 %s 之后的含 %s 目录 %d 份：第 96 项 %s" % (
        since_label, M, len(post), "，".join("%s %d 份" % (f, c[f]) for f in F96_ORDER if c[f]) or "无"))

    # 第 96 项：只用“干净”的目录下结论（共用目录的原文来自最先写入的账户，正好会误导）
    sub1 = [k for k, ids in ordered if set(accounts[a]["tier"] for a in ids) == {"Ultra"}]
    sub2 = [k for k, ids in ordered if all(usage(accounts[a], M) == ok_label for a in ids)]
    clean = set(sub1) | set(sub2)
    dirty = [k for k in shared_with_sub if k not in clean]

    def f96_count(keys):
        return collections.Counter(blobs[k]["models"][M][0] for k in keys)

    def show(counter):
        return "，".join("%s %d 份" % (f, counter[f]) for f in F96_ORDER if counter[f]) or "无"

    c1, c2, cd = f96_count(sub1), f96_count(sub2), f96_count(dirty)
    print("干净子集一（只被 Ultra 引用）%d 份：%s；干净子集二（引用账户全部%s）%d 份：%s；与“%s”403 账户共用的其余目录 %d 份：%s" % (
        len(sub1), show(c1), ok_label, len(sub2), show(c2), SUB, len(dirty), show(cd)))
    nonempty = [cc for cc in (c1, c2) if sum(cc.values())]
    if not nonempty:
        print("→ 第 96 项：干净子集为空，不能下结论（照推荐只显示、不挡）。")
    elif all(cc["真"] == sum(cc.values()) for cc in nonempty):
        print("→ 第 96 项：能用 %s 的账户自己的目录里也是真 → 模型属性（“只对付费订阅开放”），不能用来认哪个号是试用档；照推荐只显示、不挡。" % M)
    elif all(cc["真"] == 0 for cc in nonempty) and cd["真"] > 0:
        print("→ 第 96 项：干净目录里不是真，只有和试用档号共用的目录是真 → 更像“这个号不能用”的标记；先做第 3b 步，再用它提前挡。")
    elif all(cc["真"] == 0 for cc in nonempty):
        print("→ 第 96 项：%s 在干净目录与试用档号的目录里都不是真，看不出关系（照推荐只显示、不挡）。" % M)
    else:
        print("→ 第 96 项：干净子集里真假都有，不能自动下结论，请把整段发我。")

    # 通道：有这句 403 的 Pro/Ultra 账户，另一通道之后仍成功的有多少；两个通道都被拒的有多少
    diff = sum(1 for a in restricted if usage(a, M) == OTHER_AFTER)
    both = sum(1 for a in restricted if {"build", "playground"} <= set(a["denied"][M].get("channels") or []))
    print("通道：有这句 403 的 %d 个里，另一通道之后仍成功 %d 个，两个通道都被拒 %d 个" % (len(restricted), diff, both))
    if diff >= MIN_ACCOUNTS:
        print("→ 通道：两个通道的限制可能不同 → 按通道分开记（默认）。")
    elif diff == 0 and both >= 5:
        print("→ 通道：看不出两个通道有区别 → 可以改成一次记两个通道（省掉每个号在另一通道上的一次被拒）。")
    else:
        print("→ 通道：数据不足 → 保持按通道分开记（默认）。")

    # 连带：试用档号在其他模型上是不是也被拒
    calls = sum(d + s for _, d, s in cascade_rows)
    succeeded = [(m, s) for m, _, s in cascade_rows if s]
    if calls < 5:
        print("→ 连带：试用档号在其他模型上的调用只有 %d 次，数据不足 → 不开连带（只按号×模型挡）。" % calls)
    elif succeeded:
        print("→ 连带：试用档号在 %s 上有成功 → 不是一整套，不开连带（只按号×模型挡）。" % "、".join(
            "%s（%d 个）" % ms for ms in succeeded))
    else:
        print("→ 连带：试用档号在 %s 上都被拒、没有成功 → 可以开连带（只对进了集合的模型）。" % "、".join(
            m for m, d, _ in cascade_rows if d))

    if o["logs"]:
        scan_logs(root, day, day_keys)


LOG_TIME = re.compile(r'"time":"([^"]+)"')
LOG_SYSTEMIC = re.compile(r"对模型 (\S+) 返回 403 且没有成功，按号池级 403 处理")
LOG_REVOKE = re.compile(r"撤销 403 无权限账户记录 \| 模型=([^ |\"]+) \| 账户=(\d+)")


def scan_logs(root, day, day_keys):
    """段 9（--logs）：运行日志 logs/aistudio2api.log 与 .1 里的号池级 403 判定、撤销登记与 403 文案，只输出模型、日期与次数"""
    print("\n== 9. 运行日志（logs/aistudio2api.log 与 .1；只计次数）")
    systemic, revoked, revoked_accounts, upstream = (collections.Counter(), collections.Counter(),
                                                     collections.Counter(), collections.Counter())
    files = 0
    for name in ("aistudio2api.log.1", "aistudio2api.log"):
        path = os.path.join(root, "logs", name)
        try:
            f = open(path, "rb")
        except Exception:
            continue
        files += 1
        with f:
            for raw in f:
                if b"403" not in raw:
                    continue
                line = raw.decode("utf-8", "replace")
                t = LOG_TIME.search(line)
                d = day(parse_time(t.group(1))) if t else "无"
                m = LOG_SYSTEMIC.search(line)
                if m:
                    systemic[(norm_model(m.group(1)), d)] += 1
                    continue
                m = LOG_REVOKE.search(line)
                if m:
                    revoked[(norm_model(m.group(1)), d)] += 1
                    revoked_accounts[norm_model(m.group(1))] += int(m.group(2))
                    continue
                if "上游返回 4xx" in line and "HTTP=403" in line:
                    upstream[(message_kind(line), d)] += 1
    if not files:
        print("没有找到日志文件")
        return
    for title, counter in (("号池级 403 判定（不冷却、不登记）", systemic), ("号池级 403 撤销登记", revoked)):
        models = sorted(set(m for m, _ in counter))
        print("-- %s：%s" % (title, "没有" if not models else ""))
        for model in models:
            days = collections.Counter({d: n for (m, d), n in counter.items() if m == model})
            extra = "（撤销账户合计 %d）" % revoked_accounts[model] if counter is revoked else ""
            print("%s | %s%s" % (model, " ".join("%s:%d" % (d, days[d]) for d in day_keys(days)), extra))
    print("-- 上游返回 403 的行（全部模型，按文案类别 × 日期）：%s" % ("没有" if not upstream else ""))
    for kind in sorted(set(k for k, _ in upstream)):
        days = collections.Counter({d: n for (k, d), n in upstream.items() if k == kind})
        print("%s | %s" % (kind, " ".join("%s:%d" % (d, days[d]) for d in day_keys(days))))


if __name__ == "__main__":
    try:
        main()
    except SystemExit:
        raise
    except BaseException as error:  # 不打印异常详情与调用栈：里面可能带账户目录名（邮箱）
        print("脚本出错：%s（不打印详情，免得带出账户名或路径）" % type(error).__name__)
        sys.exit(1)
