#!/bin/bash
# usage: offlayers.sh <worktree> <base>   — C3 spec §0.5: off byte-identity, four layers plus the C3 import and script checks
set -u
W=$1; BASE=$2
export GOCACHE=${GOCACHE:-/home/user/.gocache-gates} GOFLAGS=
cd "$W" || exit 1
fail() { echo "FAIL $1"; exit 1; }
ok() { echo "PASS $1"; }

go test -race -count=1 -run '^(TestClusterOffGolden|TestProxyPoolOffGolden|TestProxyPoolFixedOnGolden|TestProxyPoolFixedOnGoldenAutoReplace|TestExtraOffGolden|TestProxyPoolFixedDormantNoEffect)$' ./internal/app || fail "layer1-2 goldens"
ok "layer1-2 goldens"
git diff --exit-code "$BASE" -- internal/app/testdata || fail "testdata diff vs $BASE"
ok "testdata diff vs $BASE"
test -z "$(git status --porcelain -- internal/app/testdata)" || fail "testdata untracked/modified"
ok "testdata status"
# C3: layer 3 gains TestClusterSettingsKeys.* (commit 1) and the off-surface equivalence test (commit 6+)
go test -count=1 -run '^(TestClusterMode.*|TestSaveClusterSettings.*|TestUpdateRuntimeConfig.*Cluster.*|TestUpdateRuntimeConfigOffEnvUnchanged|TestClusterSettingsKeys.*|TestClusterOffC3Surfaces)$' ./internal/config ./internal/app || fail "layer3 round trip"
ok "layer3 round trip"
# C3: ^web/ is no longer forbidden (servers tab); SettingsPanel.vue, start.sh and tools/ are
out=$(git diff --name-only "$BASE"...HEAD | grep -E \
 '^internal/(waa|chromeauth|proxyrelay|camoufoxnative|setup)/|proxydial|^internal/aistudio/|^internal/app/(runtime|primary_models|quota_probe|admin|lifecycle)\.go$|^internal/api/admin\.go$|^internal/app/testdata/|^web/src/components/SettingsPanel\.vue$|^start\.sh$|^tools/')
test -z "$out" || { echo "$out"; fail "layer4 forbidden paths"; }
ok "layer4 forbidden paths"
out=$(git diff "$BASE"...HEAD -- . ':!*.sum' ':!web/package-lock.json' | grep -E '^\+[^+]' | grep -nE '@(gmail|outlook|qq|163)\.com|sk-[A-Za-z0-9]{20,}|AKIA|BEGIN [A-Z ]*PRIVATE KEY|[0-9a-f]{64}|/home/[a-z]|/root/|(^|[^0-9.])(203\.0\.113|198\.51\.100)\.')
test -z "$out" || { echo "$out"; fail "layer4 privacy grep"; }
ok "layer4 privacy grep"
# C3: internal/cluster stays standard-library only (doc.go); fleet may import x/crypto/ssh but not app/api/config
out=$(go list -f '{{join .Imports "\n"}}' ./internal/cluster | grep '\.' )
test -z "$out" || { echo "$out"; fail "internal/cluster imports non-stdlib"; }
if [ -d internal/cluster/fleet ]; then   # C3: the package exists from commit 4
out=$(go list -f '{{join .Imports "\n"}}' ./internal/cluster/fleet | grep -E 'internal/(app|api|config|aistudio)')
test -z "$out" || { echo "$out"; fail "fleet imports app/api/config/aistudio"; }
fi
ok "import rules"
bash -n start.sh || fail "bash -n start.sh"
for f in internal/cluster/fleet/ctlscript/*.sh; do [ -e "$f" ] || continue; bash -n "$f" || fail "bash -n $f"; done   # C3
ok "bash -n scripts"
echo DONE
