//go:build linux

package cluster

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeProc 为测试用的假 /proc：procRoot/<pid>/stat、cmdline 与 task/<tid>/stat
type fakeProc struct {
	t    *testing.T
	root string
}

// statLine 返回 /proc/<pid>/stat 的一行：进程名可以含空格与括号，第 4 项为 ppid，第 19 项为 nice
func statLine(pid int, comm string, ppid, nice int) string {
	// 第 5 到 18 项（pgrp … priority）与第 20 项以后随便填
	middle := "10 10 0 -1 4194560 100 0 0 0 5 3 0 0 20"
	return fmt.Sprintf("%d (%s) S %d %s %d 3 0 0 12345 0\n", pid, comm, ppid, middle, nice)
}

// add 写一个进程：argv 以 NUL 分隔；threads 为 tid → nice（没有时只写主线程）
func (proc fakeProc) add(pid int, comm string, ppid int, argv []string, threads map[int]int) {
	proc.t.Helper()
	dir := filepath.Join(proc.root, strconv.Itoa(pid))
	if threads == nil {
		threads = map[int]int{pid: 0}
	}
	for tid, nice := range threads {
		taskDir := filepath.Join(dir, "task", strconv.Itoa(tid))
		if err := os.MkdirAll(taskDir, 0o755); err != nil {
			proc.t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(taskDir, "stat"), []byte(statLine(tid, comm, ppid, nice)), 0o644); err != nil {
			proc.t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(statLine(pid, comm, ppid, threads[pid])), 0o644); err != nil {
		proc.t.Fatal(err)
	}
	cmdline := strings.Join(argv, "\x00")
	if len(argv) > 0 {
		cmdline += "\x00"
	}
	if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(cmdline), 0o644); err != nil {
		proc.t.Fatal(err)
	}
}

// newFakeProcTree 建假的 /proc：10 为本进程 → 11 camoufox-bin → 12、13 内容进程；14 为孤儿 camoufox（父进程为 1）；15 为普通的 sleep；
// 17 为套了一层的 sh → 18 camoufox；另有内核线程、退出了一半的进程、目录前缀相同的别的目录、相对路径与 .. 跳出目录的 argv[0]
func newFakeProcTree(t *testing.T) (procRoot, appDir string) {
	base := t.TempDir()
	procRoot = filepath.Join(base, "proc")
	appDir = filepath.Join(base, "app")
	camoufox := filepath.Join(appDir, "runtime", "camoufox", "camoufox-bin")
	proc := fakeProc{t: t, root: procRoot}
	proc.add(1, "init", 0, []string{"/sbin/init"}, nil)
	proc.add(2, "kthreadd", 0, nil, nil)
	proc.add(10, "aistudio2api", 1, []string{filepath.Join(appDir, "aistudio2api"), "serve"}, nil)
	proc.add(11, "camoufox-bin", 10, []string{camoufox, "-headless"}, map[int]int{11: 0, 20: 0, 21: 9})
	proc.add(12, "Web Content", 11, []string{camoufox, "-contentproc", "1"}, nil)
	proc.add(13, "Isolated Web Co", 11, []string{camoufox, "-contentproc", "2"}, nil)
	proc.add(14, "camoufox-bin", 1, []string{camoufox}, nil)
	proc.add(15, "sleep", 10, []string{"sleep", "60"}, nil)
	proc.add(16, "a) (b", 15, []string{"/usr/bin/true"}, nil)
	proc.add(17, "sh", 10, []string{"/bin/sh", "-c", "x"}, nil)
	proc.add(18, "camoufox-bin", 17, []string{camoufox}, nil)
	proc.add(19, "camoufox-bin", 10, []string{filepath.Join(appDir, "runtime", "camoufox-old", "camoufox-bin")}, nil)
	proc.add(22, "camoufox-bin", 10, []string{"runtime/camoufox/camoufox-bin"}, nil)
	proc.add(23, "camoufox-bin", 10, []string{filepath.Join(appDir, "runtime", "camoufox", "..", "..", "evil")}, nil)
	// 退出了一半：目录还在、stat 已经没有
	if err := os.MkdirAll(filepath.Join(procRoot, "24"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"self", "sys", "0"} {
		if err := os.MkdirAll(filepath.Join(procRoot, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return procRoot, appDir
}

// TestCamoufoxDescendantsFakeProc 假 /proc：子孙里的 Camoufox 为 {11, 12, 13, 18}（隔着别的进程也算，孤儿 14 与目录外的不算）；
// 计数不论父进程（含孤儿，共 5 个）；stat 的进程名含括号与空格；线程列表与每个线程的 nice；目录写法不规范或带结尾的 / 结果相同
func TestCamoufoxDescendantsFakeProc(t *testing.T) {
	procRoot, appDir := newFakeProcTree(t)
	procs, err := ScanProcs(procRoot)
	if err != nil {
		t.Fatal(err)
	}
	pids := make([]int, 0, len(procs))
	for _, proc := range procs {
		pids = append(pids, proc.PID)
	}
	slices.Sort(pids)
	if want := []int{1, 2, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 22, 23}; !slices.Equal(pids, want) {
		t.Fatalf("扫到的进程 = %v，期望 %v", pids, want)
	}
	byPID := make(map[int]ProcInfo)
	for _, proc := range procs {
		byPID[proc.PID] = proc
	}
	if byPID[16].PPID != 15 || byPID[2].Argv0 != "" || byPID[12].Argv0 != filepath.Join(appDir, "runtime", "camoufox", "camoufox-bin") {
		t.Fatalf("解析：16=%+v 2=%+v 12=%+v", byPID[16], byPID[2], byPID[12])
	}
	camoufoxDir := filepath.Join(appDir, "runtime", "camoufox")
	for _, dirs := range [][]string{{camoufoxDir}, {camoufoxDir + "/"}, {appDir + "/runtime/./camoufox"}, {"", "relative/dir", camoufoxDir}} {
		if got := CamoufoxDescendants(procs, 10, dirs); !slices.Equal(got, []int{11, 12, 13, 18}) {
			t.Fatalf("CamoufoxDescendants(%v) = %v", dirs, got)
		}
		if got := CountCamoufox(procs, dirs); got != 5 {
			t.Fatalf("CountCamoufox(%v) = %d", dirs, got)
		}
	}
	if got := CamoufoxDescendants(procs, 11, []string{camoufoxDir}); !slices.Equal(got, []int{12, 13}) {
		t.Fatalf("从 11 往下 = %v", got)
	}
	if got := CamoufoxDescendants(procs, 10, nil); got != nil || CountCamoufox(procs, nil) != 0 {
		t.Fatalf("没有目录时 = %v", got)
	}

	tids, err := ThreadIDs(procRoot, 11)
	if err != nil || !slices.Equal(tids, []int{11, 20, 21}) {
		t.Fatalf("ThreadIDs = %v err=%v", tids, err)
	}
	for tid, want := range map[int]int{11: 0, 20: 0, 21: 9} {
		if nice, err := ThreadNice(procRoot, 11, tid); err != nil || nice != want {
			t.Fatalf("ThreadNice(11, %d) = %d err=%v", tid, nice, err)
		}
	}
	if _, err := ThreadIDs(procRoot, 99); !errors.Is(err, fs.ErrNotExist) || strings.Contains(err.Error(), procRoot) {
		t.Fatalf("不存在的进程：%v", err)
	}
	if _, err := ThreadNice(procRoot, 11, 99); err == nil || strings.Contains(err.Error(), procRoot) {
		t.Fatalf("不存在的线程：%v", err)
	}
	if _, err := ScanProcs(filepath.Join(procRoot, "missing")); err == nil || strings.Contains(err.Error(), procRoot) {
		t.Fatalf("读不出 /proc：%v", err)
	}
	for _, bad := range []string{"", "12 (x S 1", "12 (x) S", "12 (x) S a 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0", "12 (x) S 1 0 0 0 0 0 0 0 0 0 0 0 0 0 0 z 0"} {
		if _, _, err := parsePIDStat([]byte(bad)); err == nil {
			t.Errorf("parsePIDStat(%q) 应报错", bad)
		}
	}

	// 解析符号链接：经链接与经真实路径启动的都认
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(appDir, link); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(camoufoxDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(link, "runtime", "camoufox")
	dirs := CamoufoxMatchDirs([]string{linked, "", linked + "/"})
	if !slices.Equal(dirs, []string{linked, camoufoxDir}) {
		t.Fatalf("CamoufoxMatchDirs = %v", dirs)
	}
	viaLink := append(slices.Clone(procs), ProcInfo{PID: 30, PPID: 10, Argv0: filepath.Join(linked, "camoufox-bin")})
	if got := CamoufoxDescendants(viaLink, 10, dirs); !slices.Equal(got, []int{11, 12, 13, 18, 30}) {
		t.Fatalf("经链接启动的 = %v", got)
	}
}

// TestReadHostStatsFakeProc 用假的 /proc 读指标：CPU 忙的比例、负载、内存、本目录 Camoufox 进程数（含孤儿）；读不出时报错且不带路径
func TestReadHostStatsFakeProc(t *testing.T) {
	procRoot, appDir := newFakeProcTree(t)
	files := map[string]string{
		"stat":    "cpu  300 0 150 1350 200 0 0 0 40 0\n",
		"loadavg": "1.25 0.50 0.25 2/100 999\n",
		"meminfo": "MemTotal:       65536000 kB\nMemAvailable:   20480000 kB\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(procRoot, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	previous := CPUSample{Total: 1000, Idle: 800}
	stats, sample, err := readHostStats(procRoot, t.TempDir(), []string{filepath.Join(appDir, "runtime", "camoufox")}, &previous)
	if err != nil {
		t.Fatal(err)
	}
	if stats.CPUBusy == nil || *stats.CPUBusy != 0.25 || stats.Load1 != 1.25 || stats.MemTotalMB != 64000 || stats.MemAvailMB != 20000 ||
		stats.CamoufoxProcs != 5 || stats.DiskFreeMB <= 0 || sample != (CPUSample{Total: 2000, Idle: 1550}) {
		t.Fatalf("指标 = %+v 采样 %+v", stats, sample)
	}
	for name := range files {
		path := filepath.Join(procRoot, name)
		saved, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if _, _, err := readHostStats(procRoot, t.TempDir(), nil, nil); err == nil || strings.Contains(err.Error(), procRoot) {
			t.Fatalf("没有 %s 时：%v", name, err)
		}
		if err := os.WriteFile(path, saved, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestCamoufoxDescendantsRealProcesses 真实进程：<临时目录>/runtime/camoufox/camoufox-bin（/bin/sh 的副本）作为子进程与孙进程启动，
// 另有经两次 fork 脱离的孤儿与普通的 sleep：只有子进程与孙进程算本进程的子孙 Camoufox；计数含孤儿；ThreadNice 读得出调高的 nice
func TestCamoufoxDescendantsRealProcesses(t *testing.T) {
	shell, err := os.ReadFile("/bin/sh")
	if err != nil {
		t.Skipf("没有 /bin/sh：%v", err)
	}
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skipf("没有 /proc：%v", err)
	}
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		t.Skipf("没有 sleep：%v", err)
	}
	dir := filepath.Join(t.TempDir(), "runtime", "camoufox")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "camoufox-bin")
	if err := os.WriteFile(bin, shell, 0o755); err != nil {
		t.Fatal(err)
	}
	start := func(name string, args ...string) *exec.Cmd {
		t.Helper()
		command := exec.Command(name, args...)
		command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := command.Start(); err != nil {
			if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
				t.Skipf("临时目录不能执行程序（noexec）：%v", err)
			}
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
			_ = command.Wait()
		})
		return command
	}
	// 子进程：后台起一个同样的孙进程，自己再 sleep（; : 让 shell 不把最后一条命令 exec 掉）
	child := start(bin, "-c", `"$0" -c 'sleep 60; :' & sleep 60; :`)
	// 孤儿：中间的 shell 起完后台进程就退出，后台进程改由 init（或上层的收养进程）接管
	intermediate := start(bin, "-c", `"$0" -c 'sleep 60; :' &`)
	if err := intermediate.Wait(); err != nil {
		t.Fatal(err)
	}
	plain := start(sleepPath, "60")
	if err := syscall.Setpriority(syscall.PRIO_PROCESS, plain.Process.Pid, 5); err != nil {
		t.Fatal(err)
	}

	// 等孙进程与孤儿出现（跨进程的就绪轮询，有期限，不作为断言）
	var procs []ProcInfo
	var grandchild int
	deadline := time.Now().Add(10 * time.Second)
	for {
		procs, err = ScanProcs("/proc")
		if err != nil {
			t.Fatal(err)
		}
		grandchild = 0
		ours := 0
		for _, proc := range procs {
			if proc.Argv0 != bin {
				continue
			}
			ours++
			if proc.PPID == child.Process.Pid {
				grandchild = proc.PID
			}
		}
		if grandchild != 0 && ours == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("10 秒内没等到孙进程与孤儿：孙进程 %d，目录下的进程 %d 个", grandchild, ours)
		}
		time.Sleep(10 * time.Millisecond)
	}
	want := []int{child.Process.Pid, grandchild}
	slices.Sort(want)
	if got := CamoufoxDescendants(procs, os.Getpid(), []string{dir}); !slices.Equal(got, want) {
		t.Fatalf("本进程的子孙 Camoufox = %v，期望 %v", got, want)
	}
	if got := CountCamoufox(procs, []string{dir}); got != 3 {
		t.Fatalf("目录下的进程数 = %d，期望 3（含孤儿）", got)
	}
	tids, err := ThreadIDs("/proc", os.Getpid())
	if err != nil || !slices.Contains(tids, os.Getpid()) {
		t.Fatalf("本进程的线程 = %v err=%v", tids, err)
	}
	if nice, err := ThreadNice("/proc", plain.Process.Pid, plain.Process.Pid); err != nil || nice != 5 {
		t.Fatalf("调高之后的 nice = %d err=%v", nice, err)
	}
}
