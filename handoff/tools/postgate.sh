#!/bin/bash
# usage: postgate.sh <worktree> <label> : golden layer 1 + new tests under load (spec §6.3/§6.4)
W=$1; L=$2; S=/home/user/claude-work/logs; OUT=$S/postgate-$L.summary; LOG=$S/postgate-$L.log; : >$OUT; : >$LOG
export GOCACHE=/home/user/.gocache-gates GOFLAGS=
cd $W || exit 1
r(){ local n=$1; shift; echo "=== $n $(date -u +%T)" >>$LOG; if "$@" >>$LOG 2>&1; then echo "PASS $n" >>$OUT; else echo "FAIL $n" >>$OUT; fi; }
r golden go test -race -count=1 -run '^(TestClusterOffGolden|TestProxyPoolOffGolden|TestProxyPoolFixedOnGolden|TestProxyPoolFixedOnGoldenAutoReplace|TestExtraOffGolden)$' ./internal/app
r golden-diff git diff --exit-code -- internal/app/testdata
r build-app-test go test -c -race -o /tmp/pg-$L-app.test ./internal/app
taskset -c 0 nice -n 10 yes >/dev/null & Y=$!
r load-boot-200 bash -c "cd internal/app && GOMAXPROCS=8 taskset -c 0 nice -n 10 /tmp/pg-$L-app.test -test.run '^(TestAutoStart|TestBootCleared|TestSameServiceConfig|TestNewRuntimeManagerAutoStart|TestBootRecordsReupload|TestControllerBootRecorded|TestControllerHotSwitchBoot|TestNodeStartGate|TestSwitchGeneration)' -test.count=200 -test.timeout 30m"
r load-flake-100 bash -c "cd internal/app && GOMAXPROCS=8 taskset -c 0 nice -n 10 /tmp/pg-$L-app.test -test.run '^(TestRateLimitEscalatesUntilRetired|TestRateLimitStrikeResetBySuccess|TestRateLimitSystemicDoesNotEscalate|TestRateLimitAfterOutputDoesNotEscalate|TestProxyPortCooledRelaxesLadder|TestProxyPortCooledPardonsBadAccount|TestGenerateCoolingWaitSharedAcrossAttempts|TestAcquireLeaseCoolingCumulative|TestPrimaryCoolingKeepsQueueing|TestPrimaryCapacityWaitWritesNoQueueLine|TestVerifyPauseLiftedDropsRelease|TestUltraPrimaryAllCoolingFailsFast|TestOtherQueueWaitCoolingNotCounted)$' -test.count=100 -test.timeout 30m"
kill $Y; rm -f /tmp/pg-$L-app.test
grep -cE '^(--- FAIL|WARNING: DATA RACE|panic:)' $LOG >>$OUT
echo DONE >>$OUT
