//go:build !race

package aistudio

// raceEnabled 表示测试在竞争检测（go test -race）下运行，见 race_enabled_test.go
const raceEnabled = false
