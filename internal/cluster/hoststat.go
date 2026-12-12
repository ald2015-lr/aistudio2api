package cluster

import (
	"bytes"
	"errors"
	"math"
	"strconv"
	"strings"
)

// 机器指标（C3）：/proc/stat、/proc/loadavg、/proc/meminfo 的解析（各平台都能编译，测试用固定的样本）；读取见 hoststat_linux.go，
// 其他平台见 hoststat_other.go（只报 CPU 数）

// CPUSample 为 /proc/stat 第一行的一次采样：Total 为 user 到 steal 八项之和（guest 已算在 user 与 nice 里），Idle 为 idle 加 iowait
type CPUSample struct {
	Total uint64
	Idle  uint64
}

// CPUBusy 返回两次采样之间 CPU 忙的比例（0–1）；没有上一次采样、总量没有增加（同一时刻读两次）或计数倒退时为 nil
func CPUBusy(previous *CPUSample, current CPUSample) *float64 {
	if previous == nil || current.Total <= previous.Total || current.Idle < previous.Idle {
		return nil
	}
	total := float64(current.Total - previous.Total)
	idle := float64(current.Idle - previous.Idle)
	busy := min(1, max(0, 1-idle/total))
	return &busy
}

// parseProcStat 解析 /proc/stat 的第一行（cpu 合计）
func parseProcStat(data []byte) (CPUSample, error) {
	line, _, _ := bytes.Cut(data, []byte("\n"))
	fields := strings.Fields(string(line))
	if len(fields) < 5 || fields[0] != "cpu" {
		return CPUSample{}, errors.New("/proc/stat 的第一行不是 cpu 合计")
	}
	var sample CPUSample
	// user nice system idle iowait irq softirq steal：至少有前四项（iowait 起的项在老内核上可能没有）
	for index, field := range fields[1:min(len(fields), 9)] {
		value, err := strconv.ParseUint(field, 10, 64)
		if err != nil {
			return CPUSample{}, errors.New("/proc/stat 的 cpu 行有不是数字的项")
		}
		sample.Total += value
		if index == 3 || index == 4 {
			sample.Idle += value
		}
	}
	return sample, nil
}

// parseLoadAvg 解析 /proc/loadavg 的第一项（1 分钟平均负载）。负数、NaN 与 Inf（ParseFloat 收 “NaN”“Inf”“infinity”）都报错：
// 它们会让整个节点状态编不成 JSON
func parseLoadAvg(data []byte) (float64, error) {
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0, errors.New("/proc/loadavg 是空的")
	}
	load, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || load < 0 || math.IsNaN(load) || math.IsInf(load, 0) {
		return 0, errors.New("/proc/loadavg 的第一项不是数字")
	}
	return load, nil
}

// parseMemInfo 解析 /proc/meminfo 的 MemTotal 与 MemAvailable（kB），返回 MiB；缺任何一项时报错（MemAvailable 从 Linux 3.14 起有）
func parseMemInfo(data []byte) (totalMB, availMB int64, err error) {
	var total, avail int64 = -1, -1
	for line := range strings.SplitSeq(string(data), "\n") {
		key, rest, ok := strings.Cut(line, ":")
		if !ok || (key != "MemTotal" && key != "MemAvailable") {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return 0, 0, errors.New("/proc/meminfo 的 " + key + " 没有数值")
		}
		value, parseErr := strconv.ParseInt(fields[0], 10, 64)
		if parseErr != nil || value < 0 {
			return 0, 0, errors.New("/proc/meminfo 的 " + key + " 不是数字")
		}
		if key == "MemTotal" {
			total = value
		} else {
			avail = value
		}
	}
	if total < 0 {
		return 0, 0, errors.New("/proc/meminfo 里没有 MemTotal")
	}
	if avail < 0 {
		return 0, 0, errors.New("/proc/meminfo 里没有 MemAvailable")
	}
	return total / 1024, avail / 1024, nil
}
