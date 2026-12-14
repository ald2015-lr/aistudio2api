#!/bin/bash
# cluster-ctl：多服务器节点上的分发器（规格附录 A）。由装机的 root 脚本装到 /usr/local/lib/aistudio2api/cluster-ctl（root 所有，
# 0755），同目录的 cluster-ctl.conf（root 所有，0644）给出安装目录、端口、主控 ID 与节点用户。它是主控密钥在节点用户
# authorized_keys 里的强制命令：主控经 SSH 发来的命令只在 SSH_ORIGINAL_COMMAND 里，整条先按 ^[a-z-]+( [a-z0-9-]+)?$ 匹配再拆分，
# 再按命令逐个校验参数；不认识的命令、多余的参数、不合规则的参数一律退出 64 并只写一行 stderr，什么也不执行。不用 eval、
# 不 source 任何文件（配置文件逐行按键值的正则读取），除 SSH_ORIGINAL_COMMAND 外不读任何环境变量（客户端经 sshd 的
# AcceptEnv 能送来 LANG、LC_*，一启动就去掉），不 export 任何变量。
#
# 命令：status、start、stop、restart、enable、disable、disk、clean-cache（后七个包装 start.sh）、install-bundle <sha256>、
# rollback、write-env、write-node-json、write-launch-env、read-admin-token、check-deps、wipe、revoke-self <主控 ID>。
# 退出码：64 命令或参数不对，65 数据不对，66 前提不满足，70 内部错误或配置文件不对，77 不是节点用户；start 一族为 start.sh 的。
# stderr 只写中文的一行，只出现安装目录里的相对名称，从不回显 stdin 的内容（其中有代理凭据与节点令牌）。
set -euo pipefail
umask 077
PATH=/usr/bin:/bin:/usr/sbin:/sbin
unset -v LANGUAGE LANG LC_ALL LC_CTYPE LC_COLLATE LC_MESSAGES LC_NUMERIC LC_TIME LC_MONETARY LC_PAPER LC_NAME LC_ADDRESS \
	LC_TELEPHONE LC_MEASUREMENT LC_IDENTIFICATION TZ

# 只有 fail 与 on_error 写 stderr（复制到 fd 3）：各命令与 bash 自己的报错（可能带脚本或文件的绝对路径）一律丢掉，出错时 stderr
# 恰好一行。长期运行的子进程（start.sh）启动时关掉 fd 3，免得它与它拉起的程序占着 SSH 会话
exec 3>&2 2>/dev/null

# fail <退出码> <说明>：写一行 stderr 后退出
fail() {
	printf 'cluster-ctl: %s\n' "$2" >&3
	exit "$1"
}

# on_error：没有预料到的失败（set -e）一律按内部错误 70 退出。子 shell（命令替换、进程替换）里只退出不写，由外层写一次
on_error() {
	if [[ "$BASHPID" == "$$" ]]; then
		printf 'cluster-ctl: 内部错误（第 %s 行）\n' "$1" >&3
	fi
	exit 70
}
set -o errtrace
trap 'on_error "$LINENO"' ERR

# 退出时删掉这次建的临时文件（每个命令建临时文件之前先登记）
TEMP_PATHS=()
cleanup() {
	if ((${#TEMP_PATHS[@]} > 0)); then
		rm -rf -- "${TEMP_PATHS[@]}" 2>/dev/null || true
	fi
}
trap cleanup EXIT

# 配置文件：脚本实际所在目录（解析符号链接）里的 cluster-ctl.conf，不接受任何环境变量覆盖
CONF="$(dirname "$(readlink -f "$0")")/cluster-ctl.conf"
CTL_VERSION=""
INSTALL_DIR=""
NODE_PORT=""
CONTROLLER_ID=""
NODE_USER=""
AUTHORIZED_KEYS=""
MAX_BUNDLE_BYTES=""
TEST_PATH_PREFIX=""
if [[ ! -f "$CONF" || ! -r "$CONF" ]]; then
	fail 70 "没有配置文件 cluster-ctl.conf"
fi
conf_line=0
conf_seen=" "
while IFS= read -r line || [[ -n "$line" ]]; do
	conf_line=$((conf_line + 1))
	if [[ -z "$line" || "$line" == "#"* ]]; then
		continue
	fi
	if [[ ! "$line" =~ ^([A-Z_]+)=(.*)$ ]]; then
		fail 70 "配置文件第 $conf_line 行的写法不对"
	fi
	key="${BASH_REMATCH[1]}"
	value="${BASH_REMATCH[2]}"
	if [[ "$conf_seen" == *" $key "* ]]; then
		fail 70 "配置文件里 $key 重复了"
	fi
	conf_seen+="$key "
	valid=1
	case "$key" in
	CTL_VERSION)
		[[ "$value" =~ ^1$ ]] || valid=0
		CTL_VERSION="$value"
		;;
	INSTALL_DIR)
		[[ "$value" =~ ^/[A-Za-z0-9._/-]+$ && "$value" != *..* && "$value" != */ && "$value/" != */./* && "$value" != *//* ]] ||
			valid=0
		INSTALL_DIR="$value"
		;;
	NODE_PORT)
		[[ "$value" =~ ^[0-9]{1,5}$ ]] && ((10#$value >= 1 && 10#$value <= 65535)) || valid=0
		NODE_PORT="$value"
		;;
	CONTROLLER_ID)
		[[ "$value" =~ ^c-[0-9a-f]{16}$ ]] || valid=0
		CONTROLLER_ID="$value"
		;;
	NODE_USER)
		[[ "$value" =~ ^[a-z_][a-z0-9_-]{0,31}$ ]] || valid=0
		NODE_USER="$value"
		;;
	AUTHORIZED_KEYS)
		[[ "$value" =~ ^/[A-Za-z0-9._/-]+$ && "$value" != *..* && "$value" != */ && "$value/" != */./* && "$value" != *//* ]] ||
			valid=0
		AUTHORIZED_KEYS="$value"
		;;
	MAX_BUNDLE_BYTES)
		[[ "$value" =~ ^[0-9]{1,12}$ ]] || valid=0
		MAX_BUNDLE_BYTES="$value"
		;;
	TEST_PATH_PREFIX)
		[[ "$value" =~ ^/[A-Za-z0-9._/-]+$ ]] || valid=0
		TEST_PATH_PREFIX="$value"
		;;
	*)
		fail 70 "配置文件里有不认识的配置项 $key"
		;;
	esac
	if ((valid == 0)); then
		fail 70 "配置文件里 $key 的值不对"
	fi
done <"$CONF"
for key in CTL_VERSION INSTALL_DIR NODE_PORT CONTROLLER_ID NODE_USER AUTHORIZED_KEYS; do
	if [[ "$conf_seen" != *" $key "* ]]; then
		fail 70 "配置文件缺少 $key"
	fi
done
if [[ "$AUTHORIZED_KEYS" != "$INSTALL_DIR"/* ]]; then
	fail 70 "配置文件里 AUTHORIZED_KEYS 的值不对"
fi
if [[ -z "$MAX_BUNDLE_BYTES" ]]; then
	MAX_BUNDLE_BYTES=536870912
fi
if [[ -n "$TEST_PATH_PREFIX" ]]; then
	PATH="$TEST_PATH_PREFIX:/usr/bin:/bin:/usr/sbin:/sbin"
fi

# 只以节点用户运行
if [[ "$(id -un)" != "$NODE_USER" ]]; then
	fail 77 "只能以 $NODE_USER 身份运行"
fi

# 整条命令先整体匹配（换行、制表符、引号、$、;、反引号、空命令都过不去），再拆成命令与参数
CMD="${SSH_ORIGINAL_COMMAND-}"
if [[ ! "$CMD" =~ ^[a-z-]+( [a-z0-9-]+)?$ ]]; then
	fail 64 "不认识的命令"
fi
VERB="${CMD%% *}"
ARG=""
if [[ "$CMD" == *" "* ]]; then
	ARG="${CMD#* }"
fi
case "$VERB" in
status | start | stop | restart | enable | disable | disk | clean-cache | rollback | write-env | write-node-json | \
	write-launch-env | read-admin-token | check-deps | wipe)
	if [[ -n "$ARG" ]]; then
		fail 64 "命令 $VERB 不带参数"
	fi
	;;
install-bundle)
	if [[ ! "$ARG" =~ ^[0-9a-f]{64}$ ]]; then
		fail 64 "install-bundle 的参数必须是程序包的 sha256（64 位小写十六进制）"
	fi
	;;
revoke-self)
	if [[ ! "$ARG" =~ ^c-[0-9a-f]{16}$ ]]; then
		fail 64 "revoke-self 的参数必须是主控 ID"
	fi
	;;
*)
	fail 64 "不认识的命令"
	;;
esac

if ! cd "$INSTALL_DIR" 2>/dev/null; then
	fail 66 "安装目录不存在"
fi
HERE="$(pwd -P)"
# 实际进到的目录不能是根目录（安装目录是指向 / 的符号链接时，上面的写法检查拦不住）
if ((${#HERE} <= 1)); then
	fail 70 "配置文件里 INSTALL_DIR 的值不对（不能是根目录）"
fi

# 程序包里允许的顶层条目（install-bundle 换上、rollback 换回的就是这几项）。下面的 mv 一律带 -T：目标是目录时报错，
# 而不是把文件挪进那个目录
BUNDLE_ITEMS=(aistudio2api start.sh .env.example tools)

# file_size <相对路径>：文件的字节数
file_size() {
	stat -c %s -- "$1"
}

# json_list <正则>：标准输入每行一项，去重排序后只留整行符合正则的，输出 JSON 数组（各项只含正则允许的字符，不用转义）
json_list() {
	local pattern="$1" item out=""
	while IFS= read -r item; do
		if [[ -n "$item" && "$item" =~ $pattern ]]; then
			out+="${out:+,}\"$item\""
		fi
	done < <(LC_ALL=C sort -u)
	printf '[%s]' "$out"
}

# status：一行 JSON。进程活着 = pid 文件里的进程存在、不是僵尸、程序在安装目录下；starting = 活着但 /health 还没有正常回应
cmd_status() {
	local pid=null alive=false starting=false health=false node_json=false sha="" procs=0 candidate="" state="" exe=""
	if [[ -f run/aistudio2api.pid ]]; then
		IFS= read -r candidate <run/aistudio2api.pid || true
		if [[ "$candidate" =~ ^[1-9][0-9]{0,9}$ ]]; then
			state="$(ps -p "$candidate" -o stat= 2>/dev/null || true)"
			state="${state//[[:space:]]/}"
			if [[ -n "$state" && "$state" != Z* ]]; then
				exe="$(readlink -- "/proc/$candidate/exe" 2>/dev/null || true)"
				if [[ "$exe" == "$HERE"/* ]]; then
					alive=true
					pid="$candidate"
				fi
			fi
		fi
	fi
	if curl -q -fsS -m 3 --noproxy '*' -o /dev/null "http://127.0.0.1:$NODE_PORT/health" 2>/dev/null; then
		health=true
	fi
	if [[ "$alive" == true && "$health" == false ]]; then
		starting=true
	fi
	if [[ -f runtime/cluster/node.json ]]; then
		node_json=true
	fi
	if [[ -f aistudio2api ]]; then
		sha="$(sha256sum -- aistudio2api)"
		sha="${sha%% *}"
		if [[ ! "$sha" =~ ^[0-9a-f]{64}$ ]]; then
			sha=""
		fi
	fi
	procs="$({ pgrep -f -- "^${INSTALL_DIR//./\\.}/runtime/camoufox/" 2>/dev/null || true; } | wc -l)"
	procs="${procs//[[:space:]]/}"
	if [[ ! "$procs" =~ ^[0-9]+$ ]]; then
		procs=0
	fi
	printf '{"ctl_version":1,"pid":%s,"alive":%s,"starting":%s,"health":%s,"node_json":%s,"binary_sha256":"%s","camoufox_procs":%s}\n' \
		"$pid" "$alive" "$starting" "$health" "$node_json" "$sha" "$procs"
}

# start 一族：以 cron 那样的环境（env -i，只有 HOME、LOGNAME、USER、SHELL、PATH；umask 022）在自己的会话里（setsid）跑
# ./start.sh <命令>，输出写进 run/ctl-<命令>.log；SSH 会话断了 start.sh 照样跑完（分发器忽略 HUP、PIPE），之后把打过码的日志
# 输出给主控，退出码为 start.sh 的
cmd_start_family() {
	local verb="$1" log rc=0
	trap '' HUP PIPE
	install -d -m 0700 run
	log="run/ctl-$verb.log"
	: >"$log"
	chmod 600 "$log"
	(
		trap - HUP PIPE
		umask 022
		exec env -i HOME="$INSTALL_DIR" LOGNAME="$NODE_USER" USER="$NODE_USER" SHELL=/bin/bash PATH=/usr/bin:/bin \
			setsid -w ./start.sh "$verb"
	) >"$log" 2>&1 </dev/null 3>&- &
	wait "$!" || rc=$?
	LC_ALL=C sed -E 's/(admin_token=)[0-9A-Fa-f]+/\1[已打码]/g' "$log" || true
	exit "$rc"
}

# install-bundle <sha256>：stdin 为程序包（tar.gz），核对大小、sha256 与每个条目后换上，旧的改名为 .prev
cmd_install_bundle() {
	local want="$1" max archive staging size sum listing line type name item file
	local entry='^(.)[^ ]* [^ ]+ +[^ ]+ [0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2} (.*)$'
	max=$((10#$MAX_BUNDLE_BYTES))
	archive=".bundle.$$.tgz"
	staging=".bundle-staging.$$"
	TEMP_PATHS+=("$archive" "$staging")
	head -c "$((max + 1))" >"$archive"
	size="$(file_size "$archive")"
	if ((size > max)); then
		fail 65 "程序包超过大小上限"
	fi
	sum="$(sha256sum -- "$archive")"
	sum="${sum%% *}"
	if [[ "$sum" != "$want" ]]; then
		fail 65 "程序包的 sha256 与参数不符"
	fi
	if ! listing="$(LC_ALL=C tar -tzvf "$archive" 2>/dev/null)"; then
		fail 65 "程序包不是有效的 tar.gz"
	fi
	if [[ -z "$listing" ]]; then
		fail 65 "程序包是空的"
	fi
	while IFS= read -r line; do
		if [[ ! "$line" =~ $entry ]]; then
			fail 65 "程序包里有读不懂的条目"
		fi
		type="${BASH_REMATCH[1]}"
		name="${BASH_REMATCH[2]}"
		case "$type:$name" in
		-:aistudio2api | -:start.sh | -:.env.example | d:tools/) ;;
		-:tools/*)
			if [[ ! "$name" =~ ^tools/[A-Za-z0-9_.-]+\.(sh|py)$ ]]; then
				fail 65 "程序包里有不允许的条目（tools 下只能有 .sh 与 .py 文件）"
			fi
			;;
		*)
			fail 65 "程序包里有不允许的条目（只能是普通文件 aistudio2api、start.sh、.env.example 与 tools/*.sh、tools/*.py）"
			;;
		esac
	done <<<"$listing"
	mkdir -- "$staging"
	if ! tar -xzf "$archive" -C "$staging" --no-same-owner --no-same-permissions 2>/dev/null; then
		fail 65 "程序包解不开"
	fi
	# chmod 会跟着符号链接走：上面的清单已经不收符号链接，这里再跳过一次（纵深防御），免得改到链接指向的文件
	for item in aistudio2api start.sh; do
		if [[ -f "$staging/$item" && ! -L "$staging/$item" ]]; then
			chmod 0755 "$staging/$item"
		fi
	done
	if [[ -f "$staging/.env.example" && ! -L "$staging/.env.example" ]]; then
		chmod 0644 "$staging/.env.example"
	fi
	if [[ -d "$staging/tools" && ! -L "$staging/tools" ]]; then
		chmod 0755 "$staging/tools"
		for file in "$staging"/tools/* "$staging"/tools/.*; do
			if [[ ! -f "$file" || -L "$file" ]]; then
				continue
			fi
			if [[ "$file" == *.sh ]]; then
				chmod 0755 "$file"
			else
				chmod 0644 "$file"
			fi
		done
	fi
	for item in "${BUNDLE_ITEMS[@]}"; do
		if [[ ! -e "$staging/$item" ]]; then
			continue
		fi
		rm -rf -- "$item.prev"
		if [[ -e "$item" || -L "$item" ]]; then
			mv -T -- "$item" "$item.prev"
		fi
		mv -T -- "$staging/$item" "$item"
	done
}

# rollback：把每个有 .prev 的条目与 .prev 互换（再回退一次就换回来）；一个也没有时为 66。互换用的中间名不登记为临时文件：
# 半路失败时当前版本留在 <条目>.rollback.<pid>，不能被清理掉
cmd_rollback() {
	local item found=0
	for item in "${BUNDLE_ITEMS[@]}"; do
		if [[ ! -e "$item.prev" && ! -L "$item.prev" ]]; then
			continue
		fi
		found=1
		if [[ -e "$item" || -L "$item" ]]; then
			mv -T -- "$item" "$item.rollback.$$"
			mv -T -- "$item.prev" "$item"
			mv -T -- "$item.rollback.$$" "$item.prev"
		else
			mv -T -- "$item.prev" "$item"
		fi
	done
	if ((found == 0)); then
		fail 66 "没有可以回退的上一版（.prev）"
	fi
}

# write-env：stdin 为节点的 .env（≤ 256 KiB）。每个非空行都是 键=值、不含回车，必须有 CLUSTER_MODE=node 与只监听 127.0.0.1 的
# LISTEN_ADDR；临时文件写好、改成 0600 后改名换上。错误只写行号或键名，从不回显取值
cmd_write_env() {
	local tmp=".env.tmp.$$" size n=0 line key mode=0 listen=0
	TEMP_PATHS+=("$tmp")
	head -c 262145 >"$tmp"
	size="$(file_size "$tmp")"
	if ((size > 262144)); then
		fail 65 ".env 超过 256 KiB"
	fi
	while IFS= read -r line || [[ -n "$line" ]]; do
		n=$((n + 1))
		if [[ "$line" == *$'\r'* ]]; then
			fail 65 ".env 第 $n 行含回车或空字符"
		fi
		if [[ -z "$line" ]]; then
			continue
		fi
		if [[ ! "$line" =~ ^([A-Z][A-Z0-9_]*)= ]]; then
			fail 65 ".env 第 $n 行不是 键=值 的写法"
		fi
		key="${BASH_REMATCH[1]}"
		case "$key" in
		CLUSTER_MODE)
			if [[ "$line" != "CLUSTER_MODE=node" ]]; then
				fail 65 ".env 第 $n 行：CLUSTER_MODE 必须是 node"
			fi
			mode=1
			;;
		LISTEN_ADDR)
			if [[ ! "$line" =~ ^LISTEN_ADDR=127\.0\.0\.1:[0-9]{1,5}$ ]]; then
				fail 65 ".env 第 $n 行：LISTEN_ADDR 必须是 127.0.0.1:<端口>"
			fi
			listen=1
			;;
		esac
	done < <(tr '\000' '\r' <"$tmp")
	if ((mode == 0)); then
		fail 65 ".env 缺少 CLUSTER_MODE=node"
	fi
	if ((listen == 0)); then
		fail 65 ".env 缺少 LISTEN_ADDR=127.0.0.1:<端口>"
	fi
	chmod 600 "$tmp"
	mv -fT -- "$tmp" .env
}

# node.json 的校验（python3 -I）：恰好一个 JSON 对象、恰好五个字段且各自合规则；不合时只输出出错的字段名（不输出异常原文）
NODE_JSON_CHECK='
import json, re, sys
def pairs(items):
    keys = [key for key, _ in items]
    if len(keys) != len(set(keys)):
        raise ValueError("duplicate")
    return dict(items)
def bad(field):
    sys.stdout.write(field)
    sys.exit(1)
try:
    data = json.loads(sys.stdin.buffer.read().decode("utf-8"), object_pairs_hook=pairs)
except Exception:
    bad("json")
if not isinstance(data, dict):
    bad("json")
if sorted(data) != ["controller_id", "created_at", "node_id", "node_token", "version"]:
    bad("fields")
if type(data["version"]) is not int or data["version"] != 1:
    bad("version")
if not isinstance(data["node_id"], str) or not re.fullmatch(r"n-[0-9a-f]{4,32}", data["node_id"]):
    bad("node_id")
if data["controller_id"] != sys.argv[1]:
    bad("controller_id")
if not isinstance(data["node_token"], str) or not re.fullmatch(r"[0-9a-f]{64}", data["node_token"]):
    bad("node_token")
if not isinstance(data["created_at"], str):
    bad("created_at")
'

# write-node-json：stdin 为 runtime/cluster/node.json（≤ 64 KiB），用 python3 -I 校验后写进 0700 目录，0600
cmd_write_node_json() {
	local in=".node-json.in.$$" tmp="runtime/cluster/.node.json.tmp.$$" size field="" rc=0
	if ! command -v python3 >/dev/null 2>&1; then
		fail 70 "节点上没有 python3，校验不了 node.json"
	fi
	TEMP_PATHS+=("$in" "$tmp")
	head -c 65537 >"$in"
	size="$(file_size "$in")"
	if ((size > 65536)); then
		fail 65 "node.json 超过 64 KiB"
	fi
	field="$(python3 -I -c "$NODE_JSON_CHECK" "$CONTROLLER_ID" <"$in" 2>/dev/null)" || rc=$?
	if ((rc != 0)); then
		case "$field" in
		json) fail 65 "node.json 不是一个 JSON 对象" ;;
		fields) fail 65 "node.json 的字段必须恰好是 version、node_id、controller_id、node_token、created_at" ;;
		version | node_id | controller_id | node_token | created_at) fail 65 "node.json 的 $field 不对" ;;
		*) fail 70 "校验 node.json 时出错" ;;
		esac
	fi
	install -d -m 0700 runtime/cluster
	cp -- "$in" "$tmp"
	chmod 600 "$tmp"
	mv -fT -- "$tmp" runtime/cluster/node.json
}

# write-launch-env：stdin 只有 LANG、LC_ALL、TZ 三种行（≤ 4 KiB），换掉 run/watchdog.conf 里的这三项（其他行原样保留）
cmd_write_launch_env() {
	local in=".launch-env.in.$$" tmp="run/.watchdog.conf.tmp.$$" size n=0 line key seen=" " rc=0
	TEMP_PATHS+=("$in" "$tmp")
	head -c 4097 >"$in"
	size="$(file_size "$in")"
	if ((size > 4096)); then
		fail 65 "启动环境超过 4 KiB"
	fi
	while IFS= read -r line || [[ -n "$line" ]]; do
		n=$((n + 1))
		if [[ -z "$line" ]]; then
			continue
		fi
		if [[ ! "$line" =~ ^(LANG|LC_ALL|TZ)=[A-Za-z0-9_./+-]{1,64}$ ]]; then
			fail 65 "启动环境第 $n 行只能是 LANG、LC_ALL 或 TZ，值只能用字母、数字与 _./+-"
		fi
		key="${BASH_REMATCH[1]}"
		if [[ "$seen" == *" $key "* ]]; then
			fail 65 "启动环境第 $n 行：$key 重复了"
		fi
		seen+="$key "
	done < <(tr '\000' '\r' <"$in")
	install -d -m 0700 run
	: >"$tmp"
	if [[ -f run/watchdog.conf ]]; then
		LC_ALL=C grep -Ev '^[[:space:]]*(export[[:space:]]+)?(LANG|LC_ALL|TZ)[[:space:]]*=' run/watchdog.conf >"$tmp" || rc=$?
		if ((rc > 1)); then
			fail 70 "读不了 run/watchdog.conf"
		fi
	fi
	LC_ALL=C grep -E '^(LANG|LC_ALL|TZ)=' "$in" >>"$tmp" || true
	chmod 600 "$tmp"
	mv -fT -- "$tmp" run/watchdog.conf
}

# read-admin-token：输出 .admin-token（去掉首尾空白后必须是 32～128 位十六进制）；没有时为 66
cmd_read_admin_token() {
	local size other token
	if [[ ! -f .admin-token ]]; then
		fail 66 "还没有 .admin-token（程序启动后才生成）"
	fi
	size="$(file_size .admin-token)"
	if ((size > 1024)); then
		fail 65 ".admin-token 的内容不对"
	fi
	other="$(LC_ALL=C tr -d '0-9A-Fa-f \t\r\n' <.admin-token | wc -c)"
	other="${other//[[:space:]]/}"
	if [[ "$other" != 0 ]]; then
		fail 65 ".admin-token 的内容不对"
	fi
	token="$(<.admin-token)"
	token="${token#"${token%%[![:space:]]*}"}"
	token="${token%"${token##*[![:space:]]}"}"
	if [[ ! "$token" =~ ^[0-9a-fA-F]{32,128}$ ]]; then
		fail 65 ".admin-token 的内容不对"
	fi
	printf '%s\n' "$token"
}

# check-deps：一行 JSON。Camoufox 缺的系统库与符号版本（与 start.sh 的 check_camoufox_deps 相同：ldd 时把 runtime/camoufox
# 加进库搜索路径），以及与主控比对的环境事实（Camoufox 文件的 sha256、fc-list 排序后的 sha256、fonts-* 与 Mesa/GL 包、语言环境）
cmd_check_deps() {
	local dir="$INSTALL_DIR/runtime/camoufox" file out missing="" versions="" sum camoufox="" fonts="" packages=""
	local font_packages gl_packages locales
	local library='^[A-Za-z0-9._+-]{1,200}$' package='^[a-z0-9][a-z0-9.+-]{0,99}=[A-Za-z0-9.+:~_-]{1,100}$'
	local locale_name='^[A-Za-z0-9._@-]{1,100}$'
	for file in camoufox-bin libxul.so; do
		if [[ ! -f "$dir/$file" ]]; then
			continue
		fi
		if command -v ldd >/dev/null 2>&1; then
			out="$(LD_LIBRARY_PATH="$dir" ldd -- "$dir/$file" 2>&1 || true)"
			missing+="$(printf '%s\n' "$out" | LC_ALL=C sed -nE 's/^[[:space:]]*([^[:space:]]+) => not found.*/\1/p')"$'\n'
			versions+="$(printf '%s\n' "$out" | LC_ALL=C sed -nE 's/.*version .([A-Za-z_]+[0-9.]*). not found.*/\1/p')"$'\n'
		fi
		sum="$(sha256sum -- "$dir/$file")"
		sum="${sum%% *}"
		if [[ "$sum" =~ ^[0-9a-f]{64}$ ]]; then
			camoufox+="${camoufox:+,}\"$file\":\"$sum\""
		fi
	done
	if command -v fc-list >/dev/null 2>&1; then
		fonts="$({ fc-list 2>/dev/null || true; } | LC_ALL=C sort | sha256sum)"
		fonts="${fonts%% *}"
		if [[ ! "$fonts" =~ ^[0-9a-f]{64}$ ]]; then
			fonts=""
		fi
	fi
	if command -v dpkg-query >/dev/null 2>&1; then
		packages="$(dpkg-query -W -f='${db:Status-Abbrev} ${Package}=${Version}\n' 2>/dev/null || true)"
	fi
	missing="$(printf '%s' "$missing" | json_list "$library")"
	versions="$(printf '%s' "$versions" | json_list "$library")"
	font_packages="$(printf '%s\n' "$packages" | LC_ALL=C sed -nE 's/^ii +(fonts-[^ =]+=[^ ]+)$/\1/p' | json_list "$package")"
	gl_packages="$(printf '%s\n' "$packages" |
		LC_ALL=C sed -nE 's/^ii +((libgl1-mesa-dri|libegl-mesa0|libglx-mesa0|libgbm1|mesa-[^ =]*)=[^ ]+)$/\1/p' |
		json_list "$package")"
	locales="$({ locale -a 2>/dev/null || true; } | json_list "$locale_name")"
	printf '{"ctl_version":1,"missing":%s,"versions_missing":%s,"camoufox":{%s},"fonts_hash":"%s","font_packages":%s,"gl_packages":%s,"locales":%s}\n' \
		"$missing" "$versions" "$camoufox" "$fonts" "$font_packages" "$gl_packages" "$locales"
}

# wipe：删掉安装目录里的账户、运行数据、日志、运行状态、.env 与 .admin-token（只删安装目录的直接子项；不碰 .ssh 与程序文件）
cmd_wipe() {
	local name
	for name in auth runtime logs run .env .admin-token; do
		case "$name" in
		"" | . | .. | */*) fail 70 "内部错误（要删的不是安装目录的直接子项）" ;;
		esac
		rm -rf -- "./$name"
	done
}

# revoke-self <主控 ID>：从 AUTHORIZED_KEYS 删掉最后一个字段恰好是 aistudio2api-controller-<主控 ID> 的行（别的行原样保留）
cmd_revoke_self() {
	local comment="aistudio2api-controller-$1" tmp line removed=0
	local -a fields
	if [[ ! -f "$AUTHORIZED_KEYS" ]]; then
		return 0
	fi
	tmp="$(dirname -- "$AUTHORIZED_KEYS")/.authorized_keys.cluster-ctl.$$"
	TEMP_PATHS+=("$tmp")
	while IFS= read -r line || [[ -n "$line" ]]; do
		fields=()
		read -r -a fields <<<"$line" || true
		if ((${#fields[@]} > 0)) && [[ "${fields[${#fields[@]} - 1]}" == "$comment" ]]; then
			removed=$((removed + 1))
			continue
		fi
		printf '%s\n' "$line"
	done <"$AUTHORIZED_KEYS" >"$tmp"
	if ((removed > 0)); then
		chmod 600 "$tmp"
		mv -fT -- "$tmp" "$AUTHORIZED_KEYS"
	fi
}

case "$VERB" in
status) cmd_status ;;
start | stop | restart | enable | disable | disk | clean-cache) cmd_start_family "$VERB" ;;
install-bundle) cmd_install_bundle "$ARG" ;;
rollback) cmd_rollback ;;
write-env) cmd_write_env ;;
write-node-json) cmd_write_node_json ;;
write-launch-env) cmd_write_launch_env ;;
read-admin-token) cmd_read_admin_token ;;
check-deps) cmd_check_deps ;;
wipe) cmd_wipe ;;
revoke-self) cmd_revoke_self "$ARG" ;;
esac
exit 0
