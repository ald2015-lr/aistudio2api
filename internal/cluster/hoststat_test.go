package cluster

import (
	"runtime"
	"testing"
)

// TestHostStatParsers /proc 的解析用固定样本：两次 /proc/stat 采样之间忙 0.25（guest 不重复计算）；两次相同（同一时刻读两次）与没有上一次
// 采样时没有 cpu_busy；老内核只有四项；/proc/loadavg（负数、NaN、Inf 报错）；/proc/meminfo 缺 MemAvailable 或 MemTotal 时报错
func TestHostStatParsers(t *testing.T) {
	first, err := parseProcStat([]byte("cpu  100 0 100 700 100 0 0 0 0 0\ncpu0 50 0 50 350 50 0 0 0 0 0\nintr 1 2\n"))
	if err != nil || first != (CPUSample{Total: 1000, Idle: 800}) {
		t.Fatalf("第一次采样 = %+v err=%v", first, err)
	}
	second, err := parseProcStat([]byte("cpu  300 0 150 1350 200 0 0 0 40 0\n"))
	if err != nil || second != (CPUSample{Total: 2000, Idle: 1550}) {
		t.Fatalf("第二次采样 = %+v err=%v", second, err)
	}
	if busy := CPUBusy(&first, second); busy == nil || *busy != 0.25 {
		t.Fatalf("CPUBusy = %v，期望 0.25", busy)
	}
	if busy := CPUBusy(&second, second); busy != nil {
		t.Fatalf("两次采样相同时应没有 cpu_busy：%v", *busy)
	}
	if busy := CPUBusy(nil, second); busy != nil {
		t.Fatal("没有上一次采样时应没有 cpu_busy")
	}
	if busy := CPUBusy(&second, first); busy != nil {
		t.Fatal("计数倒退时应没有 cpu_busy")
	}
	if old, err := parseProcStat([]byte("cpu 1 2 3 4\n")); err != nil || old != (CPUSample{Total: 10, Idle: 4}) {
		t.Fatalf("老内核的四项 = %+v err=%v", old, err)
	}
	for _, bad := range []string{"", "intr 1 2\n", "cpu 1 2 3\n", "cpu a b c d\n", "cpu0 1 2 3 4\n", "cpu 1 2 3 -4\n"} {
		if _, err := parseProcStat([]byte(bad)); err == nil {
			t.Errorf("parseProcStat(%q) 应报错", bad)
		}
	}

	if load, err := parseLoadAvg([]byte("0.52 0.58 0.59 1/389 12345\n")); err != nil || load != 0.52 {
		t.Fatalf("parseLoadAvg = %v err=%v", load, err)
	}
	for _, bad := range []string{"", "\n", "x 1 2", "-1 0 0", "NaN 0.0 0.0 1/2 3\n", "nan 1 2", "Inf 0 0", "+Inf 0 0", "-Inf 0 0", "infinity 1 2"} {
		if _, err := parseLoadAvg([]byte(bad)); err == nil {
			t.Errorf("parseLoadAvg(%q) 应报错", bad)
		}
	}

	meminfo := "MemTotal:       65536000 kB\nMemFree:         1024000 kB\nMemAvailable:   20480000 kB\nBuffers:          102400 kB\n"
	if total, avail, err := parseMemInfo([]byte(meminfo)); err != nil || total != 64000 || avail != 20000 {
		t.Fatalf("parseMemInfo = %d %d err=%v", total, avail, err)
	}
	for _, bad := range []string{
		"MemTotal:       65536000 kB\nMemFree:         1024000 kB\n", "MemAvailable:   20480000 kB\n", "",
		"MemTotal: x kB\nMemAvailable: 1 kB\n", "MemTotal:\nMemAvailable: 1 kB\n",
	} {
		if _, _, err := parseMemInfo([]byte(bad)); err == nil {
			t.Errorf("parseMemInfo(%q) 应报错", bad)
		}
	}
}

// TestReadHostStats 读本机的指标：CPU 数与 runtime.NumCPU 相同；Linux 上内存与磁盘为正、第一次没有 cpu_busy；其他平台其余为零
func TestReadHostStats(t *testing.T) {
	stats, sample, err := ReadHostStats(t.TempDir(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if stats.CPUs != runtime.NumCPU() || stats.CPUBusy != nil || stats.CamoufoxProcs != 0 {
		t.Fatalf("ReadHostStats = %+v", stats)
	}
	if runtime.GOOS != "linux" {
		if stats != (HostStats{CPUs: runtime.NumCPU()}) || sample != (CPUSample{}) {
			t.Fatalf("Linux 以外只报 CPU 数：%+v %+v", stats, sample)
		}
		return
	}
	if stats.MemTotalMB <= 0 || stats.MemAvailMB <= 0 || stats.MemAvailMB > stats.MemTotalMB || stats.DiskFreeMB <= 0 || stats.Load1 < 0 ||
		sample.Total == 0 {
		t.Fatalf("Linux 上的指标不合理：%+v %+v", stats, sample)
	}
	next, _, err := ReadHostStats(t.TempDir(), nil, &sample)
	if err != nil {
		t.Fatal(err)
	}
	if next.CPUBusy != nil && (*next.CPUBusy < 0 || *next.CPUBusy > 1) {
		t.Fatalf("cpu_busy 应在 0 到 1：%v", *next.CPUBusy)
	}
	if _, _, err := ReadHostStats(t.TempDir()+"/missing", nil, nil); err == nil {
		t.Fatal("程序目录不存在时应报错")
	}
}
