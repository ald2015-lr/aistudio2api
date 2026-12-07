//go:build race

package aistudio

// raceEnabled 表示测试在竞争检测（go test -race）下运行：检测让纯计算慢一个数量级，耗时长的随机对照测试据此减少组数
const raceEnabled = true
