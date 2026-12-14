#!/bin/bash
# 预检脚本（规格附录 C）：主控经 SSH 以 root 在节点上 bash -s 执行（stdin），只读：不改任何文件、不装任何东西。由 RenderPreflight
# 渲染：下面的取值都先按白名单校验，再写成单引号字符串。整个脚本是一个函数，最后一行 main </dev/null（D57）。不用 set -e：每一项
# 都要探测到；命令缺失或失败时那一项输出 unknown（列表与可以为空的项另说）。输出在 @@PREFLIGHT 1 与 @@END 之间，每行一个
# 键=值（值里的 CR、LF 去掉），由主控的 ParsePreflight 逐项按正则校验。语言环境固定为 C：apt-cache policy、sudo -l 的输出按英文
# 解析，节点会话的 LANG 等（pam_env 从 /etc/default/locale 读入）会让它们输出译文；GNU gettext 先看 LANGUAGE，也要去掉。
# XDG_CACHE_HOME 也去掉：以 nobody 跑的 fc-list 不能有可写的缓存目录（见下面字体一项）。
# ROOT 与 TESTPATH 只给测试（生产恒为空）
set -uo pipefail
main() {
ROOT={{q .TestRoot}}
TESTPATH={{q .TestPathPrefix}}
PATH="${TESTPATH:+$TESTPATH:}/usr/sbin:/usr/bin:/sbin:/bin"; export PATH
INSTALL_DIR={{q .InstallDir}}
NODE_USER={{q .NodeUser}}
WANT_PORT={{q .WantPort}}
CLIENT_IP={{q .ClientIP}}
SKIP_PORT_CHECK={{q .SkipPortCheck}}
unset -v LANGUAGE XDG_CACHE_HOME
export DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=l UCF_FORCE_CONFFOLD=1 LC_ALL=C
# emit <键> <值>：输出一行（值里的 CR、LF 去掉）
emit() {
  local value="$2"
  value="${value//$'\r'/}"
  value="${value//$'\n'/}"
  printf '%s=%s\n' "$1" "$value"
}
# known <值>：值为空时输出 unknown
known() { if [[ -n "$1" ]]; then printf '%s' "$1"; else printf 'unknown'; fi; }
# join_lines [分隔符]：标准输入的非空行用分隔符（默认逗号）连起来
join_lines() {
  local separator="${1:-,}" out="" line
  while IFS= read -r line; do
    if [[ -n "$line" ]]; then out+="${out:+$separator}$line"; fi
  done
  printf '%s' "$out"
}
local value out line key dir found

printf '@@PREFLIGHT 1\n'
emit arch "$(known "$(uname -m 2>/dev/null)")"
emit os_id "$(known "$(sed -n -E 's/^ID="?([^"]*)"?$/\1/p' "$ROOT/etc/os-release" 2>/dev/null | awk 'NR == 1')")"
emit os_version "$(known "$(sed -n -E 's/^VERSION_ID="?([^"]*)"?$/\1/p' "$ROOT/etc/os-release" 2>/dev/null | awk 'NR == 1')")"
emit nproc "$(known "$(nproc 2>/dev/null)")"
emit mem_total_kb "$(known "$(sed -n -E 's/^MemTotal: *([0-9]+) kB$/\1/p' "$ROOT/proc/meminfo" 2>/dev/null | awk 'NR == 1')")"

# 安装目录所在的磁盘：从安装目录往上找第一个存在的目录
dir="$INSTALL_DIR"
while [[ -n "$dir" && ! -e "$ROOT$dir" ]]; do dir="${dir%/*}"; done
emit disk_free_kb "$(known "$(df -Pk -- "$ROOT${dir:-/}" 2>/dev/null | awk 'NR == 2 { print $4 }')")"

# glibc：ldd --version 第一行的最后一段（取第一行用 awk：它读完全部输入，前面的命令不会收到 SIGPIPE）
value="$(ldd --version 2>/dev/null | awk 'NR == 1')"
emit glibc "$(known "${value##* }")"
emit ntp "$(known "$(timedatectl show -p NTPSynchronized --value 2>/dev/null)")"
if out="$(locale -a 2>/dev/null)"; then emit locales "$(printf '%s\n' "$out" | join_lines)"; else emit locales unknown; fi
# 字体：以 nobody 跑 fc-list（家目录 /nonexistent）。以 root 跑时字体缓存过期就会写 /var/cache/fontconfig 或 root 的 ~/.cache；
# nobody 哪个缓存目录都写不了，只在内存里扫描，列出的字体相同
value=""
if command -v fc-list >/dev/null 2>&1; then
  value="$({ runuser -u nobody -- fc-list 2>/dev/null || true; } | LC_ALL=C sort | sha256sum)"
  value="${value%% *}"
fi
emit fonts_hash "$value"
if out="$(dpkg-query -W -f='${db:Status-Abbrev} ${Package}=${Version}\n' 2>/dev/null)"; then
  emit font_packages "$(printf '%s\n' "$out" | sed -n -E 's/^ii +(fonts-[^ =]+=[^ ]+)$/\1/p' | LC_ALL=C sort -u | join_lines)"
  emit gl_packages "$(printf '%s\n' "$out" |
    sed -n -E 's/^ii +((libgl1-mesa-dri|libegl-mesa0|libglx-mesa0|libgbm1|mesa-[^ =]*)=[^ ]+)$/\1/p' | LC_ALL=C sort -u | join_lines)"
else
  emit font_packages unknown
  emit gl_packages unknown
fi

# 端口：节点要用的端口有没有被监听；被占用时找 2049–2099 里第一个空闲的。重新授权（D63）不查
local port_busy=skipped free_port="" ports p
if [[ "$SKIP_PORT_CHECK" != 1 ]]; then
  if out="$(ss -ltnH 2>/dev/null)"; then
    ports=" $(printf '%s\n' "$out" | awk '{ n = split($4, part, ":"); print part[n] }' | join_lines ' ') "
    port_busy=no
    if [[ "$ports" == *" $WANT_PORT "* ]]; then
      port_busy=yes
      for p in {2049..2099}; do
        if [[ "$ports" != *" $p "* ]]; then free_port="$p"; break; fi
      done
    fi
  else
    port_busy=unknown
  fi
fi
emit port_busy "$port_busy"
emit free_port "$free_port"
emit ssh_client_ip "$CLIENT_IP"

# sshd 对节点用户、来自主控地址的连接的生效配置。失败时再跑一次取标准错误的第一行
local spec="user=$NODE_USER,host=$CLIENT_IP,addr=$CLIENT_IP" sshd_out="" sshd_error=""
if ! sshd_out="$(sshd -T -C "$spec" 2>/dev/null)"; then
  sshd_error="$(known "$(sshd -T -C "$spec" 2>&1 >/dev/null | awk 'NR == 1')")"
  sshd_out=""
fi
for key in allowtcpforwarding disableforwarding permitopen authorizedkeysfile pubkeyauthentication allowusers allowgroups \
  denyusers denygroups strictmodes; do
  emit "sshd_$key" "$(printf '%s\n' "$sshd_out" | sed -n "s/^$key //p" | join_lines ' ')"
done
emit sshd_error "$sshd_error"

# universe：sources.list 与 sources.list.d/*.list 里 deb 行的组件，*.sources 的 Components:（注释不算）
found=no
for value in "$ROOT/etc/apt/sources.list" "$ROOT/etc/apt/sources.list.d"/*.list; do
  if [[ -f "$value" ]] && awk '{ sub(/#.*/, ""); gsub(/\[[^]]*\]/, "") }
      $1 == "deb" { for (i = 4; i <= NF; i++) if ($i == "universe") found = 1 } END { exit !found }' "$value"; then
    found=yes
  fi
done
for value in "$ROOT/etc/apt/sources.list.d"/*.sources; do
  if [[ -f "$value" ]] && awk '{ sub(/#.*/, "") }
      tolower($1) == "components:" { for (i = 2; i <= NF; i++) if ($i == "universe") found = 1 } END { exit !found }' "$value"; then
    found=yes
  fi
done
emit universe "$found"
# 两个 -o 让 apt-cache 只在内存里建软件包缓存：缓存文件不存在或过期时，默认会以 root 重新生成 /var/cache/apt/*pkgcache.bin
emit earlyoom_candidate "$(apt-cache -o Dir::Cache::pkgcache= -o Dir::Cache::srcpkgcache= policy earlyoom 2>/dev/null |
  sed -n 's/^ *Candidate: *//p' | awk 'NR == 1')"
if command -v crontab >/dev/null 2>&1; then emit crontab yes; else emit crontab no; fi
emit cron_active "$(known "$(systemctl is-active cron 2>/dev/null)")"

# 节点用户：是否存在、家目录、shell、uid、除自己的组以外的组、sudo -l 的第一行（D55）
local user_exists=unknown entry="" uid="" groups="" sudo_line="" group
local -a names=()
entry="$(getent passwd -- "$NODE_USER" 2>/dev/null)"
case "$?" in
  0) user_exists=yes ;;
  2) user_exists=no ;;
esac
emit user_exists "$user_exists"
emit user_home "$(printf '%s\n' "$entry" | cut -d: -f6)"
emit user_shell "$(printf '%s\n' "$entry" | cut -d: -f7)"
if [[ "$user_exists" == yes ]]; then
  uid="$(known "$(id -u -- "$NODE_USER" 2>/dev/null)")"
  if out="$(id -nG -- "$NODE_USER" 2>/dev/null)"; then
    read -r -a names < <(printf '%s\n' "$out")
    for group in "${names[@]}"; do
      if [[ "$group" != "$NODE_USER" ]]; then groups+="${groups:+,}$group"; fi
    done
  else
    groups=unknown
  fi
  sudo_line="$(known "$(sudo -l -U "$NODE_USER" 2>/dev/null | awk 'NR == 1')")"
fi
emit user_uid "$uid"
emit user_groups "$groups"
emit user_sudo "$sudo_line"

# sshd 的 AuthorizedKeysFile 的第一项在节点上的路径（%h 为安装目录、%u 为节点用户、%% 为 %，相对路径在家目录下；sshd -T
# 读不出时按默认的 .ssh/authorized_keys）：判定安装目录的状态与读已有的主控密钥都用它
local first ak="" character
first="$(printf '%s\n' "$sshd_out" | sed -n 's/^authorizedkeysfile //p' | awk 'NR == 1')"
first="${first%% *}"
if [[ -z "$first" ]]; then first=".ssh/authorized_keys"; fi
# 只有整项是 none 才是没有密钥文件（%h/.ssh/none、authorized_keys_none 是普通的文件名）
if [[ "$first" == none ]]; then first=""; fi
while [[ -n "$first" ]]; do
  character="${first:0:1}"
  if [[ "$character" == % ]]; then
    case "${first:1:1}" in
      h) ak+="$INSTALL_DIR" ;;
      u) ak+="$NODE_USER" ;;
      %) ak+="%" ;;
      *) ak=""; break ;;
    esac
    first="${first:2}"
  else
    ak+="$character"
    first="${first:1}"
  fi
done
if [[ -n "$ak" && "$ak" != /* ]]; then ak="$INSTALL_DIR/$ak"; fi

# 安装目录：absent（不存在）、empty（空目录）、ours（有 start.sh；或者属主是节点用户、是空的或只有密钥文件所在的顶层目录：root
# 装机脚本建好目录、写了密钥之后在后面的子步骤失败，按 D18 带密码从 login 重来）、foreign（其余）；属主与是不是符号链接另报（D50）
local install="$ROOT$INSTALL_DIR" state=foreign owner="" link=no rel keys_top=""
rel="${ak#"$INSTALL_DIR"/}"
if [[ "$rel" != "$ak" && "$rel" == */* ]]; then keys_top="${rel%%/*}"; fi
if [[ -L "$install" ]]; then link=yes; fi
if [[ -e "$install" || -L "$install" ]]; then owner="$(known "$(stat -c %U -- "$install" 2>/dev/null)")"; fi
if [[ ! -e "$install" && ! -L "$install" ]]; then
  state=absent
elif [[ -d "$install" ]]; then
  if ! out="$(ls -A -- "$install" 2>/dev/null)"; then
    state=unknown
  elif [[ -f "$install/start.sh" ]]; then
    state=ours
  elif [[ "$owner" == "$NODE_USER" && -z "$out" ]]; then
    state=ours
  elif [[ "$owner" == "$NODE_USER" && -n "$keys_top" && "$out" == "$keys_top" && -d "$install/$keys_top" && \
    ! -L "$install/$keys_top" ]]; then
    state=ours
  elif [[ -z "$out" ]]; then
    state=empty
  fi
fi
emit install_dir_state "$state"
emit install_dir_owner "$owner"
emit install_dir_link "$link"

# 上级目录：从 / 到安装目录的上一级，每个一行 <路径>|<属主>|<八进制权限>|<类型>（不跟随最后一段的符号链接；不存在时类型为 absent）
ancestor() {
  local info=""
  if [[ -e "$2" || -L "$2" ]]; then
    info="$(stat -c '%U|%a|%F' -- "$2" 2>/dev/null)" || info=""
    if [[ -z "$info" ]]; then info="||unknown"; fi
  else
    info="||absent"
  fi
  emit ancestor "$1|$info"
}
ancestor "/" "$ROOT/"
local rest="${INSTALL_DIR#/}" path="" segment
rest="${rest%/*}"
while [[ "$INSTALL_DIR" == */*/* && -n "$rest" ]]; do
  segment="${rest%%/*}"
  path+="/$segment"
  ancestor "$path" "$ROOT$path"
  if [[ "$rest" == */* ]]; then rest="${rest#*/}"; else rest=""; fi
done

# 已有的主控密钥行（D51）：以节点用户读上面的密钥文件，只输出最后一个字段为 aistudio2api-controller-c-<16 位十六进制> 的行里
# 的主控 ID（与 root 装机脚本删行用同一个模式）
local ids=""
if [[ "$user_exists" == yes && -n "$ak" ]]; then
  ids="$(runuser -u "$NODE_USER" -- cat -- "$ROOT$ak" 2>/dev/null |
    LC_ALL=C grep -oE -- '[[:space:]]aistudio2api-controller-c-[0-9a-f]{16}[[:space:]]*$' |
    sed -E -e 's/^[[:space:]]*aistudio2api-controller-//' -e 's/[[:space:]]+$//' | LC_ALL=C sort -u | join_lines)"
fi
emit other_controller_keys "$ids"
printf '@@END\n'
}
main </dev/null
