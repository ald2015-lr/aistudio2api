#!/usr/bin/env bash
# 把 sm.py（原样，去掉末尾的 main() 调用）+ sm_merge.py（合并迁移的命令）嵌进 merge-migrate.sh.in，
# 生成 merge-migrate.sh 与 merge-paste-block.txt。split-migrate.sh 由 build.sh 生成，不受影响。
set -euo pipefail
cd "$(dirname "$0")"
grep -qx 'SM_PY_EOF' sm.py && { echo "sm.py 里不能有 SM_PY_EOF 行" >&2; exit 1; }
grep -qx 'SM_PY_EOF' sm_merge.py && { echo "sm_merge.py 里不能有 SM_PY_EOF 行" >&2; exit 1; }
python3 - <<'PY'
tpl = open("merge-migrate.sh.in", encoding="utf-8").read()
base = open("sm.py", encoding="utf-8").read().rstrip("\n")
tail = '\n\nif __name__ == "__main__":\n    main()'
assert base.endswith(tail), "sm.py 的结尾不是 main() 调用"
ext = open("sm_merge.py", encoding="utf-8").read().strip("\n")
py = base[:-len(tail)] + "\n\n" + ext
assert tpl.count("@@SM_PY@@") == 1
open("merge-migrate.sh", "w", encoding="utf-8").write(tpl.replace("@@SM_PY@@", py))
open(".merge-sm.py", "w", encoding="utf-8").write(py + "\n")
PY
chmod 755 merge-migrate.sh
grep -qx 'MERGE_MIGRATE_EOF' merge-migrate.sh && { echo "脚本里不能有 MERGE_MIGRATE_EOF 行" >&2; exit 1; }
{
    printf "set +H\n"
    printf "cat > /root/merge-migrate.sh <<'MERGE_MIGRATE_EOF'\n"
    cat merge-migrate.sh
    printf "MERGE_MIGRATE_EOF\n"
    printf "chmod 700 /root/merge-migrate.sh && bash /root/merge-migrate.sh plan\n"
} > merge-paste-block.txt
bash -n merge-migrate.sh
python3 -c "import ast; ast.parse(open('.merge-sm.py').read())"
rm -f .merge-sm.py
echo "built: $(wc -l < merge-migrate.sh) lines"
