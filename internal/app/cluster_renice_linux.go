//go:build linux

package app

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"syscall"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
)

// 节点调整浏览器优先级（D11）：对象为本进程的子孙进程里 argv[0] 在 Camoufox 目录下的（camoufox-bin 与它起的 Web Content 等内容进程，
// 它们是 camoufox-bin 的子进程，不是本进程的直接子进程）；Linux 的 nice 按线程算（setpriority(2) 的 BUGS 一节），只调主线程时已有的
// 工作线程还在 0，所以逐个线程调；只调高（nice 小于目标的调到目标），从不调低：调低要 CAP_SYS_NICE，也不该让浏览器抢过本进程

// reniceLoop 每 30 秒（收到新值时立即，之后从这一次重新数 30 秒）把本进程的 Camoufox 子孙进程的每个线程的 nice 调到已应用的值（只调高；
// 还没收到 node-settings 时什么也不做、不扫进程）。ctx 结束时退出
func (node *clusterNodeRuntime) reniceLoop(ctx context.Context) {
	ticker := time.NewTicker(clusterReniceInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-node.niceKick:
			ticker.Reset(clusterReniceInterval)
		case <-ticker.C:
		}
		if target, ok := node.browserNice(); ok {
			node.renicePass(target)
		}
	}
}

// renicePass 扫一遍（reniceOnce），有失败时写 L51：同一个错误文案每个进程只写一次（权限问题之类每 30 秒都会再来）
func (node *clusterNodeRuntime) renicePass(target int) {
	_, failed, firstErr := node.reniceOnce(target)
	if firstErr == nil {
		return
	}
	reason := firstErr.Error()
	node.reniceMu.Lock()
	_, warned := node.reniceWarned[reason]
	if !warned {
		if node.reniceWarned == nil {
			node.reniceWarned = make(map[string]struct{})
		}
		node.reniceWarned[reason] = struct{}{}
	}
	node.reniceMu.Unlock()
	if !warned {
		node.logLine("WARN", clusterLogNodeReniceFailed(failed, reason))
	}
}

// reniceOnce 扫一遍：cluster.ScanProcs(/proc) → CamoufoxDescendants(本进程, camoufoxDirs) → 每个进程的每个线程（task/<tid>）nice 小于
// target 时 setpriority(PRIO_PROCESS, tid, target)。返回调整了的线程数、有线程没调成的进程数与第一个错误（文案不带进程号、线程号与绝对
// 路径：L51 按文案去重）。扫描与调整之间退出了的进程、线程（ENOENT、ESRCH）不算失败；读不出进程列表时 failed 为 0、返回那个错误
func (node *clusterNodeRuntime) reniceOnce(target int) (changed int, failed int, firstErr error) {
	procRoot := node.procRoot
	if procRoot == "" {
		procRoot = "/proc"
	}
	setpriority := node.setpriority
	if setpriority == nil {
		setpriority = func(tid, nice int) error { return syscall.Setpriority(syscall.PRIO_PROCESS, tid, nice) }
	}
	procs, err := cluster.ScanProcs(procRoot)
	if err != nil {
		return 0, 0, reniceError("读不出进程列表", err)
	}
	for _, pid := range cluster.CamoufoxDescendants(procs, os.Getpid(), node.camoufoxDirs) {
		var processErr error
		tids, err := cluster.ThreadIDs(procRoot, pid)
		if err != nil && !reniceGone(err) {
			processErr = reniceError("读不出线程列表", err)
		}
		for _, tid := range tids {
			nice, err := cluster.ThreadNice(procRoot, pid, tid)
			if err != nil {
				if !reniceGone(err) && processErr == nil {
					processErr = reniceError("读不出线程的 nice", err)
				}
				continue
			}
			if nice >= target {
				continue
			}
			if err := setpriority(tid, target); err != nil {
				if !reniceGone(err) && processErr == nil {
					processErr = reniceError("设置线程的 nice", err)
				}
				continue
			}
			changed++
		}
		if processErr != nil {
			failed++
			if firstErr == nil {
				firstErr = processErr
			}
		}
	}
	return changed, failed, firstErr
}

// reniceGone 判断错误是进程或线程已经退出（扫描与调整之间）
func reniceGone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

// reniceError 返回 L51 的错误：step 加上系统错误的文案（取错误链里的 errno，不带进程号、线程号与路径）；没有 errno 时为 step 加错误本身
// （cluster 的解析错误本来就不带这些）
func reniceError(step string, err error) error {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errors.New(step + "：" + errno.Error())
	}
	return errors.New(step + "：" + err.Error())
}
