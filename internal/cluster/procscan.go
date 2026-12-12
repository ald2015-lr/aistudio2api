package cluster

import (
	"bytes"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// 进程扫描（C3）：找本机 Camoufox 的进程（argv[0] 在 <程序目录>/runtime/camoufox/ 下，与 start.sh 的 kill_orphan_camoufox 相同的认法）。
// 解析与筛选在各平台都能编译；读 /proc 只在 Linux（procscan_linux.go）

// ProcInfo 为一个进程：PID、父进程 PID 与 argv[0]（/proc/<pid>/cmdline 第一个 NUL 之前的部分）
type ProcInfo struct {
	PID   int
	PPID  int
	Argv0 string
}

// parsePIDStat 解析 /proc/<pid>/stat（或 task/<tid>/stat）：返回第 4 项（父进程 PID）与第 19 项（nice）。进程名（第 2 项）可以含空格与括号，
// 所以从最后一个 ) 之后开始数
func parsePIDStat(data []byte) (ppid, nice int, err error) {
	end := bytes.LastIndexByte(data, ')')
	if end < 0 {
		return 0, 0, errors.New("进程的 stat 写法不对")
	}
	fields := strings.Fields(string(data[end+1:]))
	// 最后一个 ) 之后：第 3 项（状态）为 fields[0]，第 4 项为 fields[1]，第 19 项为 fields[16]
	if len(fields) < 17 {
		return 0, 0, errors.New("进程的 stat 项数不够")
	}
	if ppid, err = strconv.Atoi(fields[1]); err != nil {
		return 0, 0, errors.New("进程的 stat 第 4 项不是数字")
	}
	if nice, err = strconv.Atoi(fields[16]); err != nil {
		return 0, 0, errors.New("进程的 stat 第 19 项不是数字")
	}
	return ppid, nice, nil
}

// parseCmdlineArgv0 返回 /proc/<pid>/cmdline 第一个 NUL 之前的部分（内核线程的 cmdline 为空，argv[0] 也为空）
func parseCmdlineArgv0(data []byte) string {
	argv0, _, _ := bytes.Cut(data, []byte{0})
	return string(argv0)
}

// underDirs 判断 path（绝对路径，先规范化）在 dirs 之一（已规范化的绝对路径）下面（不含目录本身）
func underDirs(path string, dirs []string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	path = filepath.Clean(path)
	for _, dir := range dirs {
		prefix := dir
		if !strings.HasSuffix(prefix, string(filepath.Separator)) {
			prefix += string(filepath.Separator)
		}
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// cleanDirs 返回规范化之后的绝对路径（相对路径与空串丢弃）
func cleanDirs(dirs []string) []string {
	cleaned := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		if dir != "" && filepath.IsAbs(dir) {
			cleaned = append(cleaned, filepath.Clean(dir))
		}
	}
	return cleaned
}

// CamoufoxMatchDirs 返回认 Camoufox 进程用的目录：每个目录规范化之后的绝对路径，加上解析符号链接之后的路径（与 start.sh 的 APP_DIR 与
// APP_DIR_P 两种写法都认相同）。去重，保持顺序；解析失败的只留规范化的写法
func CamoufoxMatchDirs(dirs []string) []string {
	var matched []string
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		absolute, err := filepath.Abs(dir)
		if err != nil {
			continue
		}
		candidates := []string{absolute}
		if resolved, err := filepath.EvalSymlinks(absolute); err == nil {
			candidates = append(candidates, resolved)
		}
		for _, candidate := range candidates {
			if !slices.Contains(matched, candidate) {
				matched = append(matched, candidate)
			}
		}
	}
	return matched
}

// CamoufoxDescendants 返回 root 的子孙进程里 argv[0] 在 dirs 之一下面的 PID（升序）：沿父子关系逐层往下找（中间隔着别的进程也算），
// 不含 root 本身；与 root 没有父子关系的（如已经脱离、被 init 接管的孤儿）不算
func CamoufoxDescendants(procs []ProcInfo, root int, dirs []string) []int {
	dirs = cleanDirs(dirs)
	children := make(map[int][]ProcInfo, len(procs))
	for _, proc := range procs {
		if proc.PID != proc.PPID {
			children[proc.PPID] = append(children[proc.PPID], proc)
		}
	}
	var found []int
	seen := map[int]bool{root: true}
	queue := []int{root}
	for len(queue) > 0 {
		parent := queue[0]
		queue = queue[1:]
		for _, child := range children[parent] {
			if seen[child.PID] {
				continue
			}
			seen[child.PID] = true
			queue = append(queue, child.PID)
			if underDirs(child.Argv0, dirs) {
				found = append(found, child.PID)
			}
		}
	}
	slices.Sort(found)
	return found
}

// CountCamoufox 返回 argv[0] 在 dirs 之一下面的进程数（不论父进程是谁）
func CountCamoufox(procs []ProcInfo, dirs []string) int {
	dirs = cleanDirs(dirs)
	count := 0
	for _, proc := range procs {
		if underDirs(proc.Argv0, dirs) {
			count++
		}
	}
	return count
}
