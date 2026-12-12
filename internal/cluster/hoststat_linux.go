//go:build linux

package cluster

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
)

// ReadHostStats 读本机的指标：CPU 数（runtime.NumCPU）、/proc/stat 的 CPU 采样（与 previous 比出 CPUBusy）、/proc/loadavg、
// /proc/meminfo 的 MemTotal 与 MemAvailable、dir 所在文件系统的可用空间（statfs 的 Bavail × Bsize）与 argv[0] 在 camoufoxDirs 之一下面的
// 进程数（camoufoxDirs 为空时为 0、不扫描进程）。返回这一次的 CPU 采样，下一次作 previous 传回来。任何一项读不出来时报错（不带绝对路径）
func ReadHostStats(dir string, camoufoxDirs []string, previous *CPUSample) (HostStats, CPUSample, error) {
	return readHostStats("/proc", dir, camoufoxDirs, previous)
}

// readHostStats 为 ReadHostStats，/proc 的位置可换（测试用假的 /proc）
func readHostStats(procRoot, dir string, camoufoxDirs []string, previous *CPUSample) (HostStats, CPUSample, error) {
	stats := HostStats{CPUs: runtime.NumCPU()}
	data, err := os.ReadFile(filepath.Join(procRoot, "stat"))
	if err != nil {
		return HostStats{}, CPUSample{}, Pathless(fmt.Errorf("读取 /proc/stat: %w", err), procRoot)
	}
	sample, err := parseProcStat(data)
	if err != nil {
		return HostStats{}, CPUSample{}, err
	}
	stats.CPUBusy = CPUBusy(previous, sample)
	if data, err = os.ReadFile(filepath.Join(procRoot, "loadavg")); err != nil {
		return HostStats{}, CPUSample{}, Pathless(fmt.Errorf("读取 /proc/loadavg: %w", err), procRoot)
	}
	if stats.Load1, err = parseLoadAvg(data); err != nil {
		return HostStats{}, CPUSample{}, err
	}
	if data, err = os.ReadFile(filepath.Join(procRoot, "meminfo")); err != nil {
		return HostStats{}, CPUSample{}, Pathless(fmt.Errorf("读取 /proc/meminfo: %w", err), procRoot)
	}
	if stats.MemTotalMB, stats.MemAvailMB, err = parseMemInfo(data); err != nil {
		return HostStats{}, CPUSample{}, err
	}
	var filesystem syscall.Statfs_t
	if err := syscall.Statfs(dir, &filesystem); err != nil {
		return HostStats{}, CPUSample{}, fmt.Errorf("读取程序目录所在文件系统的可用空间: %w", err)
	}
	stats.DiskFreeMB = int64(uint64(filesystem.Bavail) * uint64(filesystem.Bsize) >> 20)
	if len(camoufoxDirs) > 0 {
		procs, err := ScanProcs(procRoot)
		if err != nil {
			return HostStats{}, CPUSample{}, err
		}
		stats.CamoufoxProcs = CountCamoufox(procs, camoufoxDirs)
	}
	return stats, sample, nil
}
