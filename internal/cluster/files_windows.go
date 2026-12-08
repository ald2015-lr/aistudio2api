//go:build windows

package cluster

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

// permissionsEnforced 为本系统是否按权限位校验与修正：Windows 上权限位没有意义（集群模式只支持 Linux，这里只保证能编译、能跑测试）
const permissionsEnforced = false

// SyncDir 在 Windows 上为空操作：不能对目录句柄 fsync，改名本身由文件系统日志保证
func SyncDir(string) error {
	return nil
}

// isCrossDevice 判断改名失败是否因为源与目标不在同一个卷（ERROR_NOT_SAME_DEVICE；EXDEV 只在测试模拟时出现）
func isCrossDevice(err error) bool {
	return errors.Is(err, windows.ERROR_NOT_SAME_DEVICE) || errors.Is(err, syscall.EXDEV)
}
