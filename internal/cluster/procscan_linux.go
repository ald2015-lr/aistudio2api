//go:build linux

package cluster

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
)

// ScanProcs 列出 procRoot（生产为 /proc）下的全部进程：PID、父进程 PID（stat 第 4 项）与 argv[0]（cmdline 第一个 NUL 之前）。
// 扫描中途退出了的进程跳过；只有读不出 procRoot 本身时报错（不带绝对路径）
func ScanProcs(procRoot string) ([]ProcInfo, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, Pathless(fmt.Errorf("读取进程列表: %w", err), procRoot)
	}
	procs := make([]ProcInfo, 0, len(entries))
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		dir := filepath.Join(procRoot, entry.Name())
		stat, err := os.ReadFile(filepath.Join(dir, "stat"))
		if err != nil {
			// 进程已经退出（ENOENT、ESRCH）或别的读不出来：跳过这一个
			continue
		}
		ppid, _, err := parsePIDStat(stat)
		if err != nil {
			continue
		}
		cmdline, err := os.ReadFile(filepath.Join(dir, "cmdline"))
		if err != nil {
			continue
		}
		procs = append(procs, ProcInfo{PID: pid, PPID: ppid, Argv0: parseCmdlineArgv0(cmdline)})
	}
	return procs, nil
}

// ThreadIDs 列出进程 pid 的全部线程（procRoot/<pid>/task/ 下的 TID，升序）。进程已经退出时返回 fs.ErrNotExist
func ThreadIDs(procRoot string, pid int) ([]int, error) {
	entries, err := os.ReadDir(filepath.Join(procRoot, strconv.Itoa(pid), "task"))
	if err != nil {
		if errors.Is(err, syscall.ESRCH) {
			err = fs.ErrNotExist
		}
		return nil, Pathless(fmt.Errorf("读取进程 %d 的线程: %w", pid, err), procRoot)
	}
	tids := make([]int, 0, len(entries))
	for _, entry := range entries {
		if tid, err := strconv.Atoi(entry.Name()); err == nil && tid > 0 {
			tids = append(tids, tid)
		}
	}
	slices.Sort(tids)
	return tids, nil
}

// ThreadNice 返回线程的 nice（procRoot/<pid>/task/<tid>/stat 第 19 项；Linux 的 nice 按线程算）
func ThreadNice(procRoot string, pid, tid int) (int, error) {
	data, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "task", strconv.Itoa(tid), "stat"))
	if err != nil {
		return 0, Pathless(fmt.Errorf("读取线程 %d 的 nice: %w", tid, err), procRoot)
	}
	_, nice, err := parsePIDStat(data)
	return nice, err
}
