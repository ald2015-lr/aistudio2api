//go:build !linux

package app

import "context"

// reniceLoop 在 Linux 以外什么也不做（集群模式只支持 Linux，见 resolveClusterMode；这里只为能编译）
func (node *clusterNodeRuntime) reniceLoop(context.Context) {}

// reniceOnce 在 Linux 以外什么也不做
func (node *clusterNodeRuntime) reniceOnce(int) (changed int, failed int, firstErr error) {
	return 0, 0, nil
}
