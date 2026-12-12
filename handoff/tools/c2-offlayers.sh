#!/bin/bash
# usage: offlayers.sh <worktree> <base>
# C2 spec §0.5: off byte-identity, four layers. Fails on the first non-empty or non-zero result.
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
go test -count=1 -run '^(TestClusterMode.*|TestSaveClusterSettings.*|TestUpdateRuntimeConfig.*Cluster.*|TestUpdateRuntimeConfigOffEnvUnchanged)$' ./internal/config ./internal/app || fail "layer3 round trip"
ok "layer3 round trip"
out=$(git diff --name-only "$BASE"...HEAD | grep -E \
 '^internal/(waa|chromeauth|proxyrelay|camoufoxnative|setup)/|proxydial|^internal/aistudio/|^internal/app/(runtime|primary_models|quota_probe)\.go$|^internal/api/admin\.go$|^web/|^internal/app/testdata/')
test -z "$out" || { echo "$out"; fail "layer4 forbidden paths"; }
ok "layer4 forbidden paths"
out=$(git diff "$BASE"...HEAD -- . ':!*.sum' | grep -E '^\+[^+]' | grep -nE '@(gmail|outlook|qq|163)\.com|sk-[A-Za-z0-9]{20,}|AKIA|BEGIN [A-Z ]*PRIVATE KEY|[0-9a-f]{64}|/home/[a-z]|/root/')
test -z "$out" || { echo "$out"; fail "layer4 privacy grep"; }
ok "layer4 privacy grep"
bash -n start.sh || fail "bash -n start.sh"
ok "bash -n start.sh"
echo DONE
