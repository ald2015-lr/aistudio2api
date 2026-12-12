//go:build !linux

package cluster

import "errors"

// errProcUnsupported 为 Linux 以外读不了 /proc（节点只装在 Linux 上；调整优先级在其他平台什么也不做）
var errProcUnsupported = errors.New("只有 Linux 能读取进程列表")

// ScanProcs 在 Linux 以外不支持
func ScanProcs(string) ([]ProcInfo, error) { return nil, errProcUnsupported }

// ThreadIDs 在 Linux 以外不支持
func ThreadIDs(string, int) ([]int, error) { return nil, errProcUnsupported }

// ThreadNice 在 Linux 以外不支持
func ThreadNice(string, int, int) (int, error) { return 0, errProcUnsupported }
