//go:build linux

package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 调整浏览器优先级（cluster_renice_linux.go，D11）：真实的进程树（/bin/sh 的副本冒充 camoufox-bin）与假的 /proc（假的设置函数）

// renicePassLogger 收集节点的运行日志（并发安全）
type renicePassLogger struct {
	mu    sync.Mutex
	lines []string
}

func (logger *renicePassLogger) log(level, message string) {
	logger.mu.Lock()
	defer logger.mu.Unlock()
	logger.lines = append(logger.lines, level+" "+message)
}

func (logger *renicePassLogger) snapshot() []string {
	logger.mu.Lock()
	defer logger.mu.Unlock()
	return slices.Clone(logger.lines)
}

// processThreadNices 返回进程每个线程的 nice（/proc/<pid>/task/*/stat）
func processThreadNices(t *testing.T, pid int) map[int]int {
	t.Helper()
	tids, err := cluster.ThreadIDs("/proc", pid)
	if err != nil {
		t.Fatal(err)
	}
	nices := make(map[int]int, len(tids))
	for _, tid := range tids {
		nice, err := cluster.ThreadNice("/proc", pid, tid)
		if err != nil {
			t.Fatal(err)
		}
		nices[tid] = nice
	}
	return nices
}

// allNice 判断每个线程的 nice 都是 want
func allNice(nices map[int]int, want int) bool {
	for _, nice := range nices {
		if nice != want {
			return false
		}
	}
	return len(nices) > 0
}

// TestReniceOnceRealTree 真实进程：<临时目录>/runtime/camoufox/camoufox-bin（/bin/sh 的副本）作为子进程与孙进程启动，另有普通的 sleep 子进程
// 与经两次 fork 脱离的 Camoufox 孤儿。reniceOnce(本进程 nice + 7) 之后两个 Camoufox 子孙进程的每个线程都是这个值，其余不变；再扫一遍
// 什么也不调；目标改小（+3）时什么也不调低。Camoufox 的 shell 用内建的 read 阻塞在测试持有的管道上（fd 3），不 fork 别的程序：fork 之后、
// exec 之前的进程 argv[0] 仍是 camoufox-bin、父进程仍是那个 shell，起 sleep 会在 CPU 有竞争时被就绪轮询当成孙进程或孤儿（exec 之后又不是
// Camoufox 了）；这样 argv[0] 为 camoufox-bin 的只有子进程、孙进程与孤儿三个，分类是确定的
func TestReniceOnceRealTree(t *testing.T) {
	shell, err := os.ReadFile("/bin/sh")
	if err != nil {
		t.Skipf("没有 /bin/sh：%v", err)
	}
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		t.Skipf("没有 sleep：%v", err)
	}
	base, err := cluster.ThreadNice("/proc", os.Getpid(), os.Getpid())
	if err != nil {
		t.Skipf("读不出本进程的 nice：%v", err)
	}
	if base > 12 {
		t.Skipf("本进程的 nice 已是 %d，没有调高 7 的余地", base)
	}
	target, lower := base+7, base+3
	dir := filepath.Join(t.TempDir(), "runtime", "camoufox")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "camoufox-bin")
	if err := os.WriteFile(bin, shell, 0o755); err != nil {
		t.Fatal(err)
	}
	// Camoufox 的 shell 读 fd 3（管道的读端）阻塞到被杀掉为止；写端只在测试里（os.Pipe 的两端都带 close-on-exec，只有交给 ExtraFiles 的读端
	// 进子进程）
	block, unblock, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		block.Close()
		unblock.Close()
	})
	start := func(name string, args ...string) *exec.Cmd {
		t.Helper()
		command := exec.Command(name, args...)
		command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		command.ExtraFiles = []*os.File{block}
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
	// 子进程起一个同样的孙进程（read 为内建命令，; : 让 shell 不把最后一条命令 exec 掉）；孤儿的中间 shell 起完后台进程就退出
	child := start(bin, "-c", `"$0" -c 'read x <&3; :' & read x <&3; :`)
	intermediate := start(bin, "-c", `"$0" -c 'read x <&3; :' &`)
	if err := intermediate.Wait(); err != nil {
		t.Fatal(err)
	}
	plain := start(sleepPath, "60")

	// 等孙进程与孤儿出现（跨进程的就绪轮询，有期限，不作为断言）
	var grandchild, orphan int
	for deadline := time.Now().Add(10 * time.Second); grandchild == 0 || orphan == 0; {
		procs, err := cluster.ScanProcs("/proc")
		if err != nil {
			t.Fatal(err)
		}
		grandchild, orphan = 0, 0
		for _, proc := range procs {
			switch {
			case proc.Argv0 != bin || proc.PID == child.Process.Pid:
			case proc.PPID == child.Process.Pid:
				grandchild = proc.PID
			default:
				orphan = proc.PID
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("10 秒内没等到孙进程与孤儿：%d %d", grandchild, orphan)
		}
		if grandchild == 0 || orphan == 0 {
			time.Sleep(10 * time.Millisecond)
		}
	}
	others := map[string]int{"plain": plain.Process.Pid, "orphan": orphan}
	before := make(map[string]map[int]int)
	for name, pid := range others {
		before[name] = processThreadNices(t, pid)
	}

	node := &clusterNodeRuntime{camoufoxDirs: cluster.CamoufoxMatchDirs([]string{dir})}
	changed, failed, firstErr := node.reniceOnce(target)
	if changed < 2 || failed != 0 || firstErr != nil {
		t.Fatalf("第一遍：调了 %d 个线程，失败 %d，%v", changed, failed, firstErr)
	}
	for _, pid := range []int{child.Process.Pid, grandchild} {
		if nices := processThreadNices(t, pid); !allNice(nices, target) {
			t.Fatalf("Camoufox 进程 %d 的线程应都是 %d：%v", pid, target, nices)
		}
	}
	for name, pid := range others {
		if after := processThreadNices(t, pid); !maps.Equal(after, before[name]) {
			t.Fatalf("%s 不应调整：%v → %v", name, before[name], after)
		}
	}
	if changed, failed, firstErr := node.reniceOnce(target); changed != 0 || failed != 0 || firstErr != nil {
		t.Fatalf("第二遍应什么也不调：%d %d %v", changed, failed, firstErr)
	}
	if changed, failed, firstErr := node.reniceOnce(lower); changed != 0 || failed != 0 || firstErr != nil {
		t.Fatalf("目标改小时不应调低：%d %d %v", changed, failed, firstErr)
	}
	for _, pid := range []int{child.Process.Pid, grandchild} {
		if nices := processThreadNices(t, pid); !allNice(nices, target) {
			t.Fatalf("目标改小之后进程 %d 仍应是 %d：%v", pid, target, nices)
		}
	}
}

// fakeReniceProc 为假的 /proc：本进程的子进程与孙进程按 argv[0] 与线程的 nice 写进去
type fakeReniceProc struct {
	t    *testing.T
	root string
	dir  string
}

// newFakeReniceProc 建假的 /proc 与 Camoufox 目录（都在 t.TempDir() 里）
func newFakeReniceProc(t *testing.T) *fakeReniceProc {
	t.Helper()
	base := t.TempDir()
	proc := &fakeReniceProc{t: t, root: filepath.Join(base, "proc"), dir: filepath.Join(base, "app", "runtime", "camoufox")}
	if err := os.MkdirAll(proc.root, 0o755); err != nil {
		t.Fatal(err)
	}
	return proc
}

// add 写一个进程：pid、父进程、argv[0] 与各线程（tid → nice；第一个线程的 nice 也写进进程的 stat）
func (proc *fakeReniceProc) add(pid, ppid int, argv0 string, threads map[int]int) {
	proc.t.Helper()
	stat := func(id, nice int) []byte {
		return fmt.Appendf(nil, "%d (camoufox-bin) S %d 0 0 0 -1 0 0 0 0 0 0 0 0 0 20 %d 1 0 0\n", id, ppid, nice)
	}
	dir := filepath.Join(proc.root, strconv.Itoa(pid))
	if err := os.MkdirAll(filepath.Join(dir, "task"), 0o755); err != nil {
		proc.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "stat"), stat(pid, threads[pid]), 0o644); err != nil {
		proc.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(argv0+"\x00-contentproc\x00"), 0o644); err != nil {
		proc.t.Fatal(err)
	}
	for tid, nice := range threads {
		task := filepath.Join(dir, "task", strconv.Itoa(tid))
		if err := os.MkdirAll(task, 0o755); err != nil {
			proc.t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(task, "stat"), stat(tid, nice), 0o644); err != nil {
			proc.t.Fatal(err)
		}
	}
}

// node 返回读这个假 /proc 的节点：设置函数记下 (tid, nice)，err 不为 nil 时返回它（按 tid 取，没有的返回 nil）
func (proc *fakeReniceProc) node(errs map[int]error) (*clusterNodeRuntime, func() map[int]int) {
	var mu sync.Mutex
	calls := make(map[int]int)
	node := &clusterNodeRuntime{
		procRoot: proc.root, camoufoxDirs: []string{proc.dir}, niceKick: make(chan struct{}, 1), now: time.Now,
		setpriority: func(tid, nice int) error {
			mu.Lock()
			defer mu.Unlock()
			if err := errs[tid]; err != nil {
				return err
			}
			calls[tid] = nice
			return nil
		},
	}
	return node, func() map[int]int {
		mu.Lock()
		defer mu.Unlock()
		return maps.Clone(calls)
	}
}

// TestReniceAllThreads 每个线程都调（Linux 的 nice 按线程算）：Camoufox 子进程的 3 个线程 nice 为 0、0、9 → 只调两个 0 的（含 tid 不等于
// pid 的工作线程），9 的不动（只调高）；隔着普通进程的 Camoufox 孙进程也调；普通子进程与父进程不是本进程的 Camoufox 孤儿不调；扫描与调整
// 之间退出的线程（ESRCH）不算失败
func TestReniceAllThreads(t *testing.T) {
	self := os.Getpid()
	proc := newFakeReniceProc(t)
	camoufox := filepath.Join(proc.dir, "camoufox-bin")
	proc.add(900001, self, camoufox, map[int]int{900001: 0, 900002: 0, 900003: 9})
	proc.add(900010, self, "/bin/sh", map[int]int{900010: 0})
	proc.add(900011, 900010, camoufox, map[int]int{900011: 0, 900012: 3})
	proc.add(900020, 1, camoufox, map[int]int{900020: 0})
	proc.add(900030, self, camoufox, map[int]int{900030: 0, 900031: 0})

	node, calls := proc.node(map[int]error{900031: syscall.ESRCH})
	changed, failed, firstErr := node.reniceOnce(7)
	want := map[int]int{900001: 7, 900002: 7, 900011: 7, 900012: 7, 900030: 7}
	if changed != len(want) || failed != 0 || firstErr != nil || !maps.Equal(calls(), want) {
		t.Fatalf("调了 %d 个线程（失败 %d，%v）：%v，应为 %v", changed, failed, firstErr, calls(), want)
	}
}

// TestReniceLoopKickAndTick 调整优先级的协程（synctest：节点、假的 /proc 与设置函数都在气泡里建）：还没收到值时过多少个周期都不扫（假的
// 线程 nice 为 -5，扫一遍就会调用设置函数）；收到
// 值并唤醒时立即扫一遍；之后从这一遍起每 30 秒一遍（不到 30 秒不扫）；ctx 结束后协程退出、不再扫
func TestReniceLoopKickAndTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		proc := newFakeReniceProc(t)
		// 线程的 nice 为 -5：还没收到值时按任何目标（含 0）扫一遍都会调它，这里没有调用就是没有扫
		proc.add(900001, os.Getpid(), filepath.Join(proc.dir, "camoufox-bin"), map[int]int{900001: -5})
		var mu sync.Mutex
		passes := 0
		node, _ := proc.node(nil)
		node.setpriority = func(int, int) error {
			mu.Lock()
			defer mu.Unlock()
			passes++
			return nil
		}
		count := func() int {
			mu.Lock()
			defer mu.Unlock()
			return passes
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			node.reniceLoop(ctx)
			close(done)
		}()

		time.Sleep(3 * clusterReniceInterval)
		synctest.Wait()
		if count() != 0 {
			t.Fatalf("还没收到值时不应扫：%d", count())
		}
		time.Sleep(clusterReniceInterval / 2)
		node.setBrowserNice(7)
		node.kickRenice()
		synctest.Wait()
		if count() != 1 {
			t.Fatalf("唤醒时应立即扫一遍：%d", count())
		}
		time.Sleep(clusterReniceInterval - time.Second)
		synctest.Wait()
		if count() != 1 {
			t.Fatalf("唤醒之后不到 30 秒不应再扫：%d", count())
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if count() != 2 {
			t.Fatalf("唤醒之后 30 秒应再扫一遍：%d", count())
		}
		time.Sleep(clusterReniceInterval)
		synctest.Wait()
		if count() != 3 {
			t.Fatalf("之后每 30 秒一遍：%d", count())
		}
		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("ctx 结束后协程应退出")
		}
		time.Sleep(3 * clusterReniceInterval)
		synctest.Wait()
		if count() != 3 {
			t.Fatalf("ctx 结束后不应再扫：%d", count())
		}
	})
}

// TestReniceFailureLoggedOnce 调不成时写 L51：一个 Camoufox 进程的两个线程都 EPERM → 一行“进程=1”（按进程数，不按线程数），错误不带
// 进程号与线程号；同一个错误再来不再写；另一种错误再写一行；读不出进程列表时“进程=0”
func TestReniceFailureLoggedOnce(t *testing.T) {
	proc := newFakeReniceProc(t)
	proc.add(900001, os.Getpid(), filepath.Join(proc.dir, "camoufox-bin"), map[int]int{900001: 0, 900002: 0})
	logger := &renicePassLogger{}
	errs := map[int]error{900001: syscall.EPERM, 900002: syscall.EPERM}
	node, _ := proc.node(errs)
	node.log = logger.log

	if changed, failed, firstErr := node.reniceOnce(7); changed != 0 || failed != 1 || firstErr == nil {
		t.Fatalf("两个线程都 EPERM：%d %d %v", changed, failed, firstErr)
	}
	node.renicePass(7)
	node.renicePass(7)
	eperm := "WARN " + clusterLogNodeReniceFailed(1, "设置线程的 nice：operation not permitted")
	if lines := logger.snapshot(); !slices.Equal(lines, []string{eperm}) {
		t.Fatalf("同一个错误只写一行：%q", lines)
	}
	errs[900001], errs[900002] = syscall.EACCES, nil
	node.renicePass(7)
	node.renicePass(7)
	eacces := "WARN " + clusterLogNodeReniceFailed(1, "设置线程的 nice：permission denied")
	if lines := logger.snapshot(); !slices.Equal(lines, []string{eperm, eacces}) {
		t.Fatalf("另一种错误再写一行：%q", lines)
	}
	node.procRoot = filepath.Join(proc.root, "missing")
	node.renicePass(7)
	if lines := logger.snapshot(); len(lines) != 3 || lines[2] != "WARN "+clusterLogNodeReniceFailed(0, "读不出进程列表：no such file or directory") {
		t.Fatalf("读不出进程列表：%q", lines)
	}
	for _, line := range logger.snapshot() {
		if slices.ContainsFunc([]string{"900001", "900002", proc.root}, func(fragment string) bool { return strings.Contains(line, fragment) }) {
			t.Fatalf("L51 不应带进程号、线程号或路径：%q", line)
		}
	}
}

// TestNodeSettingsKicksRenice 真实的接线（newNodeTestEnv，经 serverHandler）：节点启动时已启动调整优先级的协程（startNode），node-settings
// 收到 7 时立即按假的 /proc 扫一遍，把 Camoufox 子进程的线程调到 7（不等 30 秒的周期）。期限为周期的三分之一：协程的周期在节点启动时
// 就开始数，期限与周期相同时没有唤醒也会被周期那一遍救回来（唤醒本身另由 TestNodeSettingsKick 确定地检查）
func TestNodeSettingsKicksRenice(t *testing.T) {
	env := newNodeTestEnv(t, nodeTestOptions{mode: config.ClusterModeNode, identity: true})
	proc := newFakeReniceProc(t)
	proc.add(900001, os.Getpid(), filepath.Join(proc.dir, "camoufox-bin"), map[int]int{900001: 0})
	type call struct{ tid, nice int }
	calls := make(chan call, 8)
	// 收到 node-settings 之前协程不读这几个字段（还没有值时不扫）；唤醒经通道，写在唤醒之前
	env.node.procRoot, env.node.camoufoxDirs = proc.root, []string{proc.dir}
	env.node.setpriority = func(tid, nice int) error {
		calls <- call{tid, nice}
		return nil
	}
	recorder := nodeInternalRaw(env.handler, http.MethodPost, "/internal/cluster/v1/node-settings", clusterModeTestIdentity().NodeToken, `{"browser_nice":7}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("node-settings：%d %s", recorder.Code, recorder.Body.String())
	}
	select {
	case got := <-calls:
		if got != (call{900001, 7}) {
			t.Fatalf("应把 900001 调到 7：%+v", got)
		}
	case <-time.After(clusterReniceInterval / 3):
		t.Fatalf("收到 node-settings 之后 %s 内没有调整", clusterReniceInterval/3)
	}
}
