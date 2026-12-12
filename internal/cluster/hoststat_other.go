//go:build !linux

package cluster

import "runtime"

// ReadHostStats 在 Linux 以外只报 CPU 数（runtime.NumCPU），其余为零，不报错（节点只装在 Linux 上；主控的“本机”一行照样能显示）
func ReadHostStats(_ string, _ []string, _ *CPUSample) (HostStats, CPUSample, error) {
	return HostStats{CPUs: runtime.NumCPU()}, CPUSample{}, nil
}
