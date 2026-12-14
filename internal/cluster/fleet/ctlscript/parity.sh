#!/bin/bash
# parity.sh：主控本机的环境事实，供装机最后一步（env-parity）与节点比对。主控以运行程序的用户在本机用 bash -s 执行（stdin），
# 第一个参数为程序目录（缺省为当前目录）。取法与写法与节点上 cluster-ctl check-deps 里比对的部分完全相同（规格附录 A）：
# <程序目录>/runtime/camoufox 下 camoufox-bin 与 libxul.so 的 sha256、fc-list 按字节排序后的 sha256、装好的 fonts-* 与 Mesa/GL
# 包（包名=版本）、locale -a。输出一行 JSON（ctl_version 为 1，可以用 ParseCheckDeps 解析；没有 missing 与 versions_missing）。
# 只读：不写任何文件。语言环境变量先去掉（与分发器相同），fc-list 等的输出才与节点上的可比
set -uo pipefail
main() {
	unset -v LANGUAGE LANG LC_ALL LC_CTYPE LC_COLLATE LC_MESSAGES LC_NUMERIC LC_TIME LC_MONETARY LC_PAPER LC_NAME LC_ADDRESS \
		LC_TELEPHONE LC_MEASUREMENT LC_IDENTIFICATION
	local dir="${1:-.}/runtime/camoufox" file sum camoufox="" fonts="" packages="" font_packages gl_packages locales
	local package='^[a-z0-9][a-z0-9.+-]{0,99}=[A-Za-z0-9.+:~_-]{1,100}$' locale_name='^[A-Za-z0-9._@-]{1,100}$'
	# json_list <正则>：标准输入每行一项，去重排序后只留整行符合正则的，输出 JSON 数组（与分发器的同名函数相同）
	json_list() {
		local pattern="$1" item out=""
		while IFS= read -r item; do
			if [[ -n "$item" && "$item" =~ $pattern ]]; then
				out+="${out:+,}\"$item\""
			fi
		done < <(LC_ALL=C sort -u)
		printf '[%s]' "$out"
	}
	for file in camoufox-bin libxul.so; do
		if [[ ! -f "$dir/$file" ]]; then
			continue
		fi
		sum="$(sha256sum -- "$dir/$file" 2>/dev/null)"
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
	font_packages="$(printf '%s\n' "$packages" | LC_ALL=C sed -nE 's/^ii +(fonts-[^ =]+=[^ ]+)$/\1/p' | json_list "$package")"
	gl_packages="$(printf '%s\n' "$packages" |
		LC_ALL=C sed -nE 's/^ii +((libgl1-mesa-dri|libegl-mesa0|libglx-mesa0|libgbm1|mesa-[^ =]*)=[^ ]+)$/\1/p' |
		json_list "$package")"
	locales="$({ locale -a 2>/dev/null || true; } | json_list "$locale_name")"
	printf '{"ctl_version":1,"camoufox":{%s},"fonts_hash":"%s","font_packages":%s,"gl_packages":%s,"locales":%s}\n' \
		"$camoufox" "$fonts" "$font_packages" "$gl_packages" "$locales"
}
main "$@" </dev/null
