#!/usr/bin/env bash
# 把 sm.py 嵌进 split-migrate.sh.in，生成 split-migrate.sh 与 paste-block.txt
set -euo pipefail
cd "$(dirname "$0")"
grep -qx 'SM_PY_EOF' sm.py && { echo "sm.py 里不能有 SM_PY_EOF 行" >&2; exit 1; }
python3 - <<'PY'
tpl = open("split-migrate.sh.in", encoding="utf-8").read()
py = open("sm.py", encoding="utf-8").read().rstrip("\n")
assert tpl.count("@@SM_PY@@") == 1
open("split-migrate.sh", "w", encoding="utf-8").write(tpl.replace("@@SM_PY@@", py))
PY
chmod 755 split-migrate.sh
grep -qx 'SPLIT_MIGRATE_EOF' split-migrate.sh && { echo "脚本里不能有 SPLIT_MIGRATE_EOF 行" >&2; exit 1; }
{
    printf "set +H\n"
    printf "cat > /root/split-migrate.sh <<'SPLIT_MIGRATE_EOF'\n"
    cat split-migrate.sh
    printf "SPLIT_MIGRATE_EOF\n"
    printf "chmod 700 /root/split-migrate.sh && bash /root/split-migrate.sh plan\n"
} > paste-block.txt
bash -n split-migrate.sh
python3 -c "import ast; ast.parse(open('sm.py').read())"
echo "built: $(wc -l < split-migrate.sh) lines"
