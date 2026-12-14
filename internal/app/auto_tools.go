package app

import (
	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 自动打开内置工具的设置（AUTO_BUILTIN_TOOLS，docs/auto-tools.md 2.2）：off、fallback、early，可热更新。启动时静默应用（默认 early），保存设置时
// 有变化另写一行（L9）；每个请求在开始时取一份，进行中的请求沿用开始时的那一份（换号、改用其他模型、救援换号都沿用，与 request.AntiTruncation 相同）。
// 与抗截断设置唯一不同：没有应用过设置（指针为 nil）时按 off——直接写 trackedService{…} 字面量、不经启动应用的测试天然是 off，关闭金样在基准与
// 新代码上能用同一个测试文件比对（附录 A17）。判断与打开在 aistudio.Generate 里按这次尝试的模型目录做，这里只取快照

// setAutoBuiltinTools 应用自动打开内置工具的方式（启动时与服务配置页保存后，之后开始的请求立即生效），返回值是否有变化：之前没有应用过设置时
// 与 off 比较（从没有应用过改为 off 不算变化）
func (service *trackedService) setAutoBuiltinTools(mode string) bool {
	mode = config.AutoBuiltinToolsOrDefault(mode)
	previous := service.autoBuiltinTools.Swap(&mode)
	if previous == nil {
		return mode != config.AutoBuiltinToolsOff
	}
	return *previous != mode
}

// autoBuiltinToolsMode 返回当前的自动打开内置工具方式（没有应用过设置时为 off）
func (service *trackedService) autoBuiltinToolsMode() string {
	if mode := service.autoBuiltinTools.Load(); mode != nil {
		return *mode
	}
	return config.AutoBuiltinToolsOff
}

// autoBuiltinToolsSnapshot 返回按当前设置填写的请求参数：off 时为 nil（aistudio 的全部新逻辑都以它不为 nil 为前提）
func (service *trackedService) autoBuiltinToolsSnapshot() *aistudio.AutoToolsOptions {
	switch service.autoBuiltinToolsMode() {
	case config.AutoBuiltinToolsEarly:
		return &aistudio.AutoToolsOptions{Early: true}
	case config.AutoBuiltinToolsFallback:
		return &aistudio.AutoToolsOptions{}
	}
	return nil
}

// prepareAutoTools 在请求开始时取一份自动打开内置工具的设置，存进 request.AutoTools（已经带着时保留：改用其他模型按目标模型重新整理时沿用这一份，
// 协议层不设，测试可以经它直接给出参数）；off 时保持 nil
func (service *trackedService) prepareAutoTools(request *aistudio.GenerateRequest) {
	if request.AutoTools != nil {
		return
	}
	request.AutoTools = service.autoBuiltinToolsSnapshot()
}

// autoBuiltinToolsSummaries 为设置更新日志里每种方式的说明
var autoBuiltinToolsSummaries = map[string]string{
	config.AutoBuiltinToolsEarly:    "提前开 + 失败兜底",
	config.AutoBuiltinToolsFallback: "失败后才开",
	config.AutoBuiltinToolsOff:      "关闭",
}

// autoBuiltinToolsSettingsLine 为保存设置后自动打开内置工具的方式有变化时写的一行（docs/auto-tools.md 7.2 的 L9）
func autoBuiltinToolsSettingsLine(mode string) string {
	return "自动打开内置工具设置已更新并立即生效 | AUTO_BUILTIN_TOOLS=" + mode + "（" + autoBuiltinToolsSummaries[mode] + "）"
}

// autoBuiltinToolsEqual 判断两份配置的自动打开内置工具方式一致（按规范写法比较，空值按默认 early）
func autoBuiltinToolsEqual(saved config.Config, active config.Config) bool {
	return config.AutoBuiltinToolsOrDefault(saved.AutoBuiltinTools) == config.AutoBuiltinToolsOrDefault(active.AutoBuiltinTools)
}
