package app

import (
	"context"
	"errors"
	"strings"
)

// runAutoStart 在管理监听就绪后发起一次启动（进程启动时装配的实例没启动过、配置没变时直接启动它，见 boot_start.go）；失败后的重试由 superviseService 负责
func runAutoStart(ctx context.Context, manager *runtimeManager) {
	manager.requests.log("service", "INFO", "自动启动生成服务 | AUTO_START=true")
	_, err := manager.autoStartService(ctx)
	if err == nil || ctx.Err() != nil {
		return
	}
	logAutoStartFailure(manager, err)
}

// logAutoStartFailure 写自动启动没有成功的那一行（进程启动时的自动启动与节点认领之后按 AUTO_START 的启动共用）：没有可用账户时为
// start.sh 识别的固定文案，其余带错误
func logAutoStartFailure(manager *runtimeManager, err error) {
	var operationErr *adminOperationError
	if errors.As(err, &operationErr) && operationErr.code == "account_required" {
		// start.sh 通过"没有可用账户"识别这种情况并给出排查信息
		manager.requests.log("service", "WARN", "自动启动未成功 | 没有可用账户 | 稍后自动重试")
		return
	}
	manager.requests.log("service", "WARN", "自动启动未成功，稍后自动重试 | 错误="+strings.TrimSpace(err.Error()))
}
