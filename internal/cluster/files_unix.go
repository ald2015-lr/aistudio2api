//go:build unix

package cluster

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// permissionsEnforced 为本系统是否按权限位校验与修正（0700/0600）
const permissionsEnforced = true

// SyncDir 同步目录本身（改名、新建与删除的目录项落盘）。文件系统不支持对目录 fsync（EINVAL）时当作已同步。错误文案不带服务器上的
// 绝对路径（见 Pathless）
func SyncDir(path string) (err error) {
	defer func() { err = Pathless(err) }()
	directory, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("打开目录以同步: %w", err)
	}
	defer directory.Close()
	if err := directory.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) {
		return fmt.Errorf("同步目录: %w", err)
	}
	return nil
}

// isCrossDevice 判断改名失败是否因为源与目标不在同一个文件系统（EXDEV）
func isCrossDevice(err error) bool {
	return errors.Is(err, syscall.EXDEV)
}
