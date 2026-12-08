package app

import (
	"context"
	"reflect"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 进程启动时运行时只装配一遍：newRuntimeManager 装配初始实例并换上（STOPPED，管理页照常管理账户），AUTO_START=true 时管理监听就绪后
// 自动启动一次。原先自动启动与用户启动一样经 StartService：当前实例是 STOPPED 就一律当成已停止的旧实例，先停止、重读 .env、再装配
// 一遍、换上新实例、取消并关闭初始实例，每次进程启动都装配两遍（4700 个账户多约 5 秒，持久日志成对出现，两代交接时停服期间重新
// 上传的处理记录只经 2 秒的合并保存交给新实例，可能丢失）。现在 newRuntimeManager 记下初始实例与装配它的配置（runtimeManager.boot），
// 只有 autoStartService 会用掉它：初始实例还没启动或停止过、按启动规则重新读取的配置与装配时相同（不比较 --listen）时直接启动它；
// 其余情况（用户启动、停止后再启动、应用配置的重启、监督器的重启、配置变了、读配置失败）照旧停止并重新装配，日志逐字节不变

// bootGeneration 为进程启动时装配的初始实例（见 runtimeManager.boot）。config 即 newRuntimeManager 的 cfg：
// 配置里的切片只会被整体替换（hot_config.go 的 applyLiveFields），不会原地修改
type bootGeneration struct {
	generation *runtimeGeneration
	config     config.Config
}

// autoStartService 为 AUTO_START 的那一次自动启动（runAutoStart）：与 StartService 相同，只是 newRuntimeManager 装配的初始实例
// 还没启动或停止过、重新读取的配置与装配时相同（不比较 --listen）时直接启动它，不再停止、重新装配、换实例
func (manager *runtimeManager) autoStartService(ctx context.Context) (api.AdminStatus, error) {
	return manager.startServiceWith(ctx, true, true)
}

// reloadForBoot 在自动启动、初始实例还在时按启动规则读一次配置；其余情况不读文件（I/O 与原先相同）
func (manager *runtimeManager) reloadForBoot(adoptBoot bool) (config.Config, bool) {
	if !adoptBoot {
		return config.Config{}, false
	}
	manager.mu.RLock()
	pending := manager.boot != nil
	manager.mu.RUnlock()
	if !pending {
		return config.Config{}, false
	}
	cfg, err := manager.loadServiceConfig()
	return cfg, err == nil
}

// adoptable 判断初始实例能否直接启动（调用方持有 manager.mu）：它仍是当前实例，且重新读取的配置与装配它的配置、
// 与它现在的配置（保存设置的热更新会改写，见 applyLiveFields）都相同
func (boot *bootGeneration) adoptable(current *runtimeGeneration, reloaded config.Config) bool {
	return boot != nil && boot.generation == current &&
		sameServiceConfig(reloaded, boot.config) && sameServiceConfig(reloaded, current.config)
}

// sameServiceConfig 判断两份配置对装配生成服务是否相同：逐字段比较，只不比 ListenAddr（--listen 只在 parseFlags 里套用，
// 重新读取的配置不套用，生成服务也不读它）。以后新增的字段自动参与比较；比不出相同（含 nil 与空切片、NaN）时退回重建，方向安全
func sameServiceConfig(a, b config.Config) bool {
	a.ListenAddr, b.ListenAddr = "", ""
	return reflect.DeepEqual(a, b)
}

// startBootGeneration 直接启动初始实例：与 startService 换上新实例之后的写法相同（launchCtx 已记为 startCancel，StopService 与
// beginShutdown 照样能取消这次启动），只是没有新实例要换上、没有旧实例要取消与关闭。进程级设置（Ultra 独占、数据型心跳、
// 视频模型忽略系统提示、媒体设置）与 /pro 开关不再按读到的配置应用：newRuntimeManager 已按同一份配置设好（构造时与
// installGeneration），之后只有保存设置的热更新会改它们，那时读到的 .env 更新，不能被这里较早读到的配置盖回
func (manager *runtimeManager) startBootGeneration(ctx context.Context, current *runtimeGeneration,
	launchCtx context.Context, launchCancel context.CancelFunc) (api.AdminStatus, error) {
	if launchCtx.Err() != nil {
		// 与重建路径装配之后的检查相同：期间按了停止或进程开始退出
		manager.finishStart(launchCancel)
		return manager.Status(ctx)
	}
	status, err := current.admin.StartService(launchCtx)
	manager.finishStart(launchCancel)
	return status, err
}
