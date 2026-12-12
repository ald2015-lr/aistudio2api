#!/bin/bash
# usage: gates.sh <worktree> <label>
W=$1; L=$2; S=${GATES_LOG_DIR:-/home/user/claude-work/logs}; mkdir -p $S; LOG=$S/gates-$L.log
export GOCACHE=/home/user/.gocache-gates GOFLAGS=
step(){ local name=$1; shift; if grep -qx "PASS $name" $S/gates-$L.summary 2>/dev/null; then echo "=== [$L] $name : skip (passed earlier)" >>$LOG; return; fi; echo "=== [$L] $name : $(date -u +%T)" >>$LOG; local x=$(mktemp -d); if (cd $W && XDG_CACHE_HOME=$x "$@") >>$LOG 2>&1; then echo "PASS $name" | tee -a $LOG >>$S/gates-$L.summary; else echo "FAIL $name (exit $?)" | tee -a $LOG >>$S/gates-$L.summary; fi; rm -rf $x; }
[ "${RESUME:-0}" = 1 ] || { : >$LOG; : >$S/gates-$L.summary; }; sed -i "/^DONE$/d" $S/gates-$L.summary 2>/dev/null || true
step gofmt bash -c 'out=$(gofmt -l $(git ls-files "*.go")); echo "$out"; test -z "$out"'
step vet go vet ./...
step build-linux go build -mod=readonly -o /tmp/aistudio2api-$L ./cmd/aistudio2api
step build-windows env GOOS=windows GOARCH=amd64 go build -o /dev/null ./cmd/aistudio2api
step build-darwin env GOOS=darwin GOARCH=arm64 go build -o /dev/null ./cmd/aistudio2api
grep -q '^toolchain ' $W/go.mod && step min-go-1.25.0 bash -c 'v=$(sed -n "s/^go \\([0-9.]*\\)$/\\1/p" go.mod); GOTOOLCHAIN=go$v go env GOVERSION && GOTOOLCHAIN=go$v go vet ./... && GOTOOLCHAIN=go$v go build -mod=readonly -o /dev/null ./cmd/aistudio2api'
step go-version bash -c 'go version'
step bash-n bash -c 'for f in tools/*.sh; do bash -n "$f" || exit 1; done'
step web bash -c 'cd web && npm ci --no-audit --no-fund >/dev/null && npm run lint && npm test && npm run build'
step gotest-race go test -mod=readonly -race -timeout 20m ./cmd/... ./internal/...
for p in app aistudio api cluster; do
  [ -d $W/internal/$p ] || continue
  step "offline-build-$p" go test -c -race -o /tmp/off-$L-$p.test ./internal/$p
  step "offline-run-$p" unshare -n sh -c "ip link set lo up; cd internal/$p && /tmp/off-$L-$p.test -test.timeout 20m"
done
echo "=== [$L] DONE $(date -u +%T)" >>$LOG; echo DONE >>$S/gates-$L.summary
