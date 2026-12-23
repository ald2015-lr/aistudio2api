package app

import (
	"errors"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 多服务器模式的热切换（单机 ↔ 主控）与多服务器设置接口（PUT /api/cluster/settings）。管理页保存设置与设置接口写好 .env 之后都调用
// applyClusterConfig，按 .env 里的 CLUSTER_MODE 切换：
//   - 单机 → 主控：开启主控模式（enableController，与以主控启动相同地打开 state.json 与归属表、收编或补登记，接上入口守卫与登记协程）；
//   - 主控 → 单机：关闭主控模式（disableController：去掉入口守卫，登记协程最后写一次，state.json 记下关闭的时刻）；有属于节点的账户时不关；
//   - 主控 → 主控：唤醒登记协程（端口段、固定分配改了时 ports.json 跟着改），节点管理换上新的设置并在 2 秒后同步到各节点（提交 7，
//     settingsChanged；.env 里的模式写错了、改成 node、或因节点持有账户不能关闭而主控照常运行时同样）；
//   - 改成 node：不切换（节点只能由主控装机写入），每个进程按当前模式只提示一次；
//   - 节点：不切换（节点的模式在进程里不变），.env 里改成别的值（不是 node、也不是启动时的值）时每个进程按取值只提示一次（L11）；
//   - 单机 → 单机：除了读一次 .env 什么也不做（集群模式关闭时与加入多服务器之前逐字节相同）。
//
// 一致性（模式快照、两把锁与换上实例时的守卫）：
//   - 模式与主控在一个不可变的快照里整体替换（clusterRuntime.state），装配时 gateFor 只读一次，不会读到“主控模式、主控为空”；
//   - 整个热切换在 clusterSwitchMu 内进行（读 .env、判定、开启或关闭）：两次保存并发时只会开启一个主控、一个登记协程；管理页保存设置的
//     主控检查（账户目录是单个目录）与写 .env 也在它内一起做完，另一次保存的热开启不会落在检查与写入之间；
//   - 开启与关闭在 manager.mu 内换快照、给当前实例接上或去掉守卫、清掉启动时记下的初始实例（boot：模式变了，AUTO_START 的那一次启动
//     要重新装配，新实例按新模式选守卫）；换上实例时（installGeneration，同样在 manager.mu 内）refreshGateLocked 按换上这一刻的模式
//     重新接守卫：装配在热切换之前开始、之后才换上的实例不会没有守卫（开启）或留着旧守卫（关闭）。
//
// 锁序：clusterSwitchMu → mu；clusterSwitchMu → envSaveMu（管理页保存设置）；持有 envSaveMu 时不取 clusterSwitchMu 与 startMu（管理页
// 保存设置与设置接口都在放开 envSaveMu、clusterSwitchMu 之后才热切换）

// 多服务器设置接口的错误（管理接口的约定：409 与 400，中文文案）
var (
	errClusterNodeModeManaged = &adminOperationError{
		status: http.StatusConflict, code: "cluster_node_mode_managed", message: "节点模式只能由主控装机写入",
	}
	errClusterNodesHoldAccounts = &adminOperationError{
		status: http.StatusConflict, code: "cluster_nodes_hold_accounts", message: "还有节点持有账户，不能关闭主控模式",
	}
	errClusterModeFromEnvironment = &adminOperationError{
		status: http.StatusConflict, code: "cluster_mode_from_environment", message: "CLUSTER_MODE 由进程环境变量设置，要在启动环境里修改",
	}
	// errClusterModeInvalidInFile 为 .env 里的 CLUSTER_MODE 写错了（主控按 state.json 照常运行）而请求没写 mode：只改容量键会把写错的
	// 模式原样写回、写回时校验失败，所以不写，要求连同模式一起提交
	errClusterModeInvalidInFile = &adminOperationError{
		status: http.StatusConflict, code: "cluster_mode_invalid_in_file",
		message: ".env 里的 CLUSTER_MODE 写错了：请同时选择模式一起保存，或先改正 .env",
	}
)

// clusterModeInvalidMessage 为设置接口的模式无效（400 invalid_config）：与 config 校验 CLUSTER_MODE 的文案相同；空值同样按无效（要写明模式）
const clusterModeInvalidMessage = "CLUSTER_MODE 必须是 off、controller 或 node"

// clusterEnableUnsupported 为不是 Linux 时不能开启主控模式的原因（L24）
const clusterEnableUnsupported = "集群模式只支持 Linux"

// applyClusterConfig 按 .env（与进程环境变量）里的 CLUSTER_MODE 热切换多服务器模式（见本文件开头）：管理页保存设置与多服务器设置接口
// 写好 .env 之后调用。全程持有 clusterSwitchMu，当前模式在锁内读。读不出 .env、CLUSTER_MODE 取值无效（管理页顶部的无效配置提示列出，
// 重启时按启动规则判定）时什么也不做；测试直接构造的管理器（cluster 为 nil）什么也不做、不读文件
func (manager *runtimeManager) applyClusterConfig() {
	if manager.cluster == nil {
		return
	}
	manager.clusterSwitchMu.Lock()
	defer manager.clusterSwitchMu.Unlock()
	manager.applyClusterConfigLocked()
}

// applyClusterConfigLocked 为 applyClusterConfig 的实现（调用方持有 clusterSwitchMu，cluster 不为 nil）
func (manager *runtimeManager) applyClusterConfigLocked() {
	saved, err := config.Load(manager.configPath)
	if err != nil {
		return
	}
	snapshot := manager.cluster.snapshot()
	if slices.ContainsFunc(saved.Invalid, func(item config.InvalidValue) bool { return item.Key == "CLUSTER_MODE" }) {
		// 模式写错了不切换；主控因 state.json 照常运行时保存的设置照样同步到节点（模式本身不动）
		if snapshot.mode == clusterController {
			snapshot.controller.settingsChanged(saved)
		}
		return
	}
	want := saved.Cluster.EffectiveMode()
	switch {
	case snapshot.mode == clusterNode:
		// 节点的模式不随 .env 改变：改成别的值时每个进程按取值提示一次（L11；启动时的值不算修改，见 clusterStartup.nodeModeAtStart）
		if want != config.ClusterModeNode {
			manager.cluster.noteNodeModeChange(manager.requests, saved.Cluster.Mode)
		}
	case want == config.ClusterModeNode:
		manager.cluster.noteNodeRequest(manager.requests, snapshot.mode)
		if snapshot.mode == clusterController {
			// 不切换：主控照常运行，保存的设置照样同步到节点
			snapshot.controller.settingsChanged(saved)
		}
	case snapshot.mode == clusterOff && want == config.ClusterModeController:
		manager.effectiveOverrides().Apply(&saved)
		manager.enableController(saved)
	case snapshot.mode == clusterController && want == config.ClusterModeOff:
		if snapshot.controller.nodesHoldAccounts() {
			manager.requests.logDurable("service", "WARN", clusterLogNodesHoldAccounts())
			snapshot.controller.settingsChanged(saved)
			return
		}
		manager.disableController(snapshot.controller)
	case snapshot.mode == clusterController:
		// 主控保存设置：端口段、固定分配改了时登记协程照抄进 ports.json；节点管理换上新的设置（四个容量与 nice 的键热生效），2 秒后同步到
		// 各节点（settingsChanged：只记下与安排，不做 I/O）
		manager.cluster.kickController()
		snapshot.controller.settingsChanged(saved)
	}
}

// noteNodeRequest 写 L23：.env 里写了 CLUSTER_MODE=node，单机或主控不切换（节点只能由主控装机写入）；每个进程按当前模式只写一次。
// 调用方持有 manager.clusterSwitchMu
func (state *clusterRuntime) noteNodeRequest(requests *requestRegistry, mode clusterMode) {
	if state.nodeRequests == nil {
		state.nodeRequests = make(map[clusterMode]struct{})
	}
	if _, logged := state.nodeRequests[mode]; logged {
		return
	}
	state.nodeRequests[mode] = struct{}{}
	requests.logDurable("service", "WARN", clusterLogNodeModeRequested(mode))
}

// noteNodeModeChange 写 L11：节点上保存设置时 .env 里的 CLUSTER_MODE 不是 node（value 为原值，没有设置时为空），模式不变；每个进程
// 按取值只写一次，进程启动时的取值不写（nodeModeNoted 一开始就有它：模式不是 node 的永久惰性节点启动时已写 L2，保存设置没有改它）。
// 调用方持有 manager.clusterSwitchMu
func (state *clusterRuntime) noteNodeModeChange(requests *requestRegistry, value string) {
	if state.nodeModeNoted == nil {
		state.nodeModeNoted = make(map[string]struct{})
	}
	if _, logged := state.nodeModeNoted[value]; logged {
		return
	}
	state.nodeModeNoted[value] = struct{}{}
	requests.logDurable("service", "WARN", clusterLogNodeModeIgnored(value))
}

// enableController 开启主控模式（单机运行时保存设置，.env 里改成了 controller；调用方持有 clusterSwitchMu）。不是 Linux、当前实例或
// 保存的配置（saved，已叠加命令行覆盖）的账户目录不是单个目录、主控的文件读不出来或写不进去时写 L24、保持单机：前两种不碰磁盘，
// 后者与以主控启动相同（openClusterController），state.json 只在归属表打开之后才写，读不出来之前已经改掉的过宽权限先写权限修正提示。
// 开启时在 manager.mu 内换上主控的快照、给当前实例接上入口守卫、清掉启动时记下的初始实例；之后与以主控启动相同：写权限修正提示，
// 登记一次归属表（收编写 L15，否则 L17、L16），检查 IP 池的出口形态（L22），启动登记协程
func (manager *runtimeManager) enableController(saved config.Config) {
	state := manager.cluster
	// 当前实例的配置在 manager.mu 内读（保存设置的热更新在锁内改写它）
	manager.mu.RLock()
	active := manager.current.config
	manager.mu.RUnlock()
	root, reason := clusterEnableRoot(active, saved)
	if reason != "" {
		manager.requests.logDurable("service", "WARN", clusterLogEnableRefused(reason))
		return
	}
	controller, notes, err := openClusterController(state.dir, root, time.Now)
	if err != nil {
		// 读不出来之前已经改掉的过宽权限照样写出（与开启成功时一样，写在 L24 之前）
		for _, note := range notes {
			manager.requests.logDurable("service", "WARN", note)
		}
		reason := clusterErrorText(err, state.dir, root)
		var fileErr *clusterFileError
		if errors.As(err, &fileErr) {
			reason = fileErr.reason()
		}
		manager.requests.logDurable("service", "WARN", clusterLogEnableRefused(reason))
		return
	}
	controller.attach(manager)
	controller.badIDWarned = &state.invalidIDWarned
	if hook := state.enableHook; hook != nil {
		hook(controller)
	}
	manager.mu.Lock()
	state.state.Store(&clusterModeState{mode: clusterController, controller: controller})
	warning := state.refreshGateLocked(manager.current)
	// 模式变了：AUTO_START 的那一次启动不再直接启动按单机装配的初始实例，重新装配时按主控选守卫
	manager.boot = nil
	cfg := manager.current.config
	manager.mu.Unlock()
	if warning != "" {
		manager.requests.logDurable("service", "WARN", warning)
	}
	for _, note := range notes {
		manager.requests.logDurable("service", "WARN", note)
	}
	controller.startup(manager.lifecycle, cfg)
}

// clusterEnableRoot 返回开启主控模式用的账户目录（当前实例的，绝对路径）；不能开启时 reason 为 L24 的原因：不是 Linux，或当前实例、
// 保存的配置的账户目录不是单个目录（保存的那个不合格时，下一次启动生成服务按主控装配会失败，重启进程会拒绝启动）
func clusterEnableRoot(active, saved config.Config) (root, reason string) {
	if clusterGOOS != "linux" {
		return "", clusterEnableUnsupported
	}
	root, err := clusterAuthRoot(active.AuthStates)
	if err == nil {
		_, err = clusterAuthRoot(saved.AuthStates)
	}
	if err != nil {
		return "", clusterErrorText(err)
	}
	return root, ""
}

// disableController 关闭主控模式（主控运行时保存设置或设置接口，.env 里改成了 off；调用方持有 clusterSwitchMu，已确认没有属于节点的账户）：
// 在 manager.mu 内换上单机的快照、去掉当前实例的入口守卫、清掉启动时记下的初始实例；之后停止登记协程（最后写一次归属表），在 state.json
// 记下关闭的时刻（写不进去时 L28），写 L20。runtime/cluster 下的文件留着：再开启时沿用原来的主控 ID 与记录（重新收编）
func (manager *runtimeManager) disableController(controller *clusterControllerRuntime) {
	manager.mu.Lock()
	manager.cluster.state.Store(&clusterModeState{mode: clusterOff})
	if admin, ok := manager.current.admin.(*runtimeAdmin); ok {
		admin.clearClusterGate()
	}
	manager.boot = nil
	manager.mu.Unlock()
	controller.stop()
	if err := controller.markDisabled(); err != nil {
		manager.requests.logDurable("service", "WARN", clusterLogStateWriteFailed(err.Error()))
	}
	manager.requests.logDurable("service", "INFO", clusterLogControllerDisabled(controller.controllerID()))
}

// refreshGateLocked 换上生成服务实例时（installGeneration 与开启主控模式，调用方持有 manager.mu）按当前模式重新接入口守卫：next 在热切换
// 之前按另一个模式装配时，主控给它接上这个主控的守卫（账户目录不是单个目录时去掉守卫，返回 L30，调用方解锁之后写），单机去掉主控的守卫；
// 节点不动（节点的守卫只在认领时换）。集群模式关闭、守卫为空时什么也不做、不读任何文件；nil 接收者与不是 runtimeAdmin 的实例（测试替身）
// 同样什么也不做。返回要写的 L30（没有时为空）。
// 限制（留给 C4）：按单机装配、换上时才接上主控守卫的实例没有经过装配前预处理（prepareAuthRoot）的暂存；C2 没有属于节点的记录，不受影响
func (state *clusterRuntime) refreshGateLocked(next *runtimeGeneration) string {
	if state == nil || next == nil {
		return ""
	}
	admin, ok := next.admin.(*runtimeAdmin)
	if !ok {
		return ""
	}
	snapshot := state.snapshot()
	gate := admin.clusterGate()
	switch snapshot.mode {
	case clusterController:
		if current, ok := gate.(controllerEntryGate); ok && current.controller == snapshot.controller {
			return ""
		}
		root, err := clusterAuthRoot(next.config.AuthStates)
		if err != nil {
			admin.clearClusterGate()
			return clusterLogGateMissing(clusterErrorText(err))
		}
		admin.setClusterGate(controllerEntryGate{controller: snapshot.controller, root: root})
	case clusterOff:
		if _, ok := gate.(controllerEntryGate); ok {
			admin.clearClusterGate()
		}
	}
	return ""
}

// clusterSettingChange 为设置接口要改的一个容量键：value 为规范的原文（config.NormalizeClusterSetting）
type clusterSettingChange struct {
	key, value string
}

// updateClusterSettings 为多服务器设置接口（PUT /api/cluster/settings，只有主控；C3 起逐项修改，没写的字段不改）：
//  1. 五个字段都没写，或 mode 写错、为空时 400 invalid_config（C2 的文案）；mode 为 node 时 409（节点只能由主控装机写入）；
//  2. 容量键按 config.NormalizeClusterSetting 校验（400 invalid_config，文案写明键与范围），再查进程环境变量：设了的键 409
//     cluster_setting_from_environment；
//  3. mode 为 off 时按 C2 的顺序检查：CLUSTER_MODE 来自进程环境变量、有属于节点的账户 409；现有 .env 读不出来时 409 config_unreadable
//     （不论改什么都不写）；
//  4. 在 envSaveMu 内读 .env 里的多服务器设置（原文），只改要改的字段整体写回（config.SaveClusterSettings：其余行按文件原样，不并入进程
//     环境变量、不补默认值）。文件里的 CLUSTER_MODE 写错了而请求没写 mode 时 409 cluster_mode_invalid_in_file、不写（写回会因模式无效
//     失败）；请求写了 controller 时把它写进文件。取值与文件相同、模式不用改时不写文件；
//  5. 写了文件时：每个改了的容量键一行 L49（按键的顺序），写了模式时再写 L27；放开 envSaveMu 之后热切换（关闭主控模式时 L20）。
//
// 返回热切换之后的设置：已关闭主控模式时为 C2 的 {"mode":"off"}，否则为全部设置（clusterSettingsFull）。写了文件时在热切换之前审计
// settings.update（meta 为请求来源，D39；写不进去时 L48，照常保存）
func (manager *runtimeManager) updateClusterSettings(update api.ClusterSettingsUpdate, meta api.ClusterRequestMeta) (any, error) {
	controller := manager.cluster.snapshot().controller
	if controller == nil {
		return nil, errClusterOff
	}
	if update.Mode == nil && update.BrowsersPerCore == nil && update.BrowserMemGB == nil && update.MemReserveGB == nil &&
		update.BrowserNice == nil {
		return nil, invalidConfigError(errors.New(clusterModeInvalidMessage))
	}
	mode := ""
	if update.Mode != nil {
		normalized, err := config.NormalizeClusterMode(*update.Mode)
		if err != nil || normalized == "" {
			return nil, invalidConfigError(errors.New(clusterModeInvalidMessage))
		}
		if normalized == config.ClusterModeNode {
			return nil, errClusterNodeModeManaged
		}
		mode = normalized
	}
	changes, err := clusterSettingChanges(update)
	if err != nil {
		return nil, err
	}
	if mode == config.ClusterModeOff {
		if value, ok := os.LookupEnv("CLUSTER_MODE"); ok && strings.TrimSpace(value) != "" {
			return nil, errClusterModeFromEnvironment
		}
		if controller.nodesHoldAccounts() {
			return nil, errClusterNodesHoldAccounts
		}
	}
	if _, err := config.Load(manager.configPath); err != nil {
		return nil, &adminOperationError{
			status: http.StatusConflict, code: "config_unreadable",
			message: "现有配置文件读取失败，未保存（请先修正 .env）: " + clusterErrorText(err),
		}
	}
	var changed []clusterSettingChange
	modeWritten := ""
	err = manager.withEnvSave(func() error {
		current, err := config.ReadClusterSettingsFile(manager.configPath)
		if err != nil {
			return err
		}
		_, modeErr := config.NormalizeClusterMode(current.Mode)
		switch {
		case modeErr != nil && mode == "":
			return errClusterModeInvalidInFile
		case mode == config.ClusterModeOff, modeErr != nil:
			current.Mode, modeWritten = mode, mode
		}
		for _, change := range changes {
			if field := clusterSettingField(&current, change.key); *field != change.value {
				*field = change.value
				changed = append(changed, change)
			}
		}
		if modeWritten == "" && len(changed) == 0 {
			return nil
		}
		return config.SaveClusterSettings(manager.configPath, current)
	})
	if err != nil {
		var operationErr *adminOperationError
		if errors.As(err, &operationErr) {
			return nil, err
		}
		return nil, cluster.Pathless(err)
	}
	if modeWritten != "" || len(changed) > 0 {
		for _, change := range changed {
			manager.requests.logDurable("service", "INFO", clusterLogSettingsKeySaved(change.key, change.value))
		}
		if modeWritten != "" {
			manager.requests.logDurable("service", "INFO", clusterLogSettingsSaved(modeWritten))
		}
		if controller.fleet != nil {
			controller.fleet.auditRequest(meta, "settings.update", "", "", fleet.Entry{})
		}
		manager.applyClusterConfig()
	}
	if manager.cluster.currentMode() == clusterOff {
		return api.ClusterSettingsDTO{Mode: config.ClusterModeOff}, nil
	}
	return manager.clusterSettingsFull()
}

// clusterSettingChanges 校验请求里的容量键（按 ClusterConfigKeys 的顺序）：取值无效时 400 invalid_config（第一个无效的键，文案写明键与
// 范围）；都有效时再查进程环境变量，设了的键 409 cluster_setting_from_environment（改 .env 不起作用）
func clusterSettingChanges(update api.ClusterSettingsUpdate) ([]clusterSettingChange, error) {
	var texts []clusterSettingChange
	if update.BrowsersPerCore != nil {
		texts = append(texts, clusterSettingChange{key: "CLUSTER_BROWSERS_PER_CORE", value: strconv.Itoa(*update.BrowsersPerCore)})
	}
	if update.BrowserMemGB != nil {
		texts = append(texts, clusterSettingChange{key: "CLUSTER_BROWSER_MEM_GB", value: strconv.FormatFloat(*update.BrowserMemGB, 'f', -1, 64)})
	}
	if update.MemReserveGB != nil {
		texts = append(texts, clusterSettingChange{key: "CLUSTER_MEM_RESERVE_GB", value: strconv.FormatFloat(*update.MemReserveGB, 'f', -1, 64)})
	}
	if update.BrowserNice != nil {
		texts = append(texts, clusterSettingChange{key: "CLUSTER_BROWSER_NICE", value: strconv.Itoa(*update.BrowserNice)})
	}
	changes := make([]clusterSettingChange, 0, len(texts))
	for _, text := range texts {
		value, err := config.NormalizeClusterSetting(text.key, text.value)
		if err != nil {
			return nil, invalidConfigError(err)
		}
		changes = append(changes, clusterSettingChange{key: text.key, value: value})
	}
	for _, change := range changes {
		if value, ok := os.LookupEnv(change.key); ok && strings.TrimSpace(value) != "" {
			return nil, &adminOperationError{
				status: http.StatusConflict, code: "cluster_setting_from_environment",
				message: change.key + " 由进程环境变量设置，要在启动环境里修改",
			}
		}
	}
	return changes, nil
}

// clusterSettingField 返回 settings 里容量键 key 的字段
func clusterSettingField(settings *config.ClusterSettings, key string) *string {
	switch key {
	case "CLUSTER_BROWSERS_PER_CORE":
		return &settings.BrowsersPerCore
	case "CLUSTER_BROWSER_MEM_GB":
		return &settings.BrowserMemGB
	case "CLUSTER_MEM_RESERVE_GB":
		return &settings.MemReserveGB
	}
	return &settings.BrowserNice
}

// clusterSettingsFull 返回主控的全部多服务器设置（GET 与 PUT /api/cluster/settings 的回答）：模式为当前模式；四个容量键为生效值
// （.env 与进程环境变量，没有设置或写错的按默认值）；from_environment 为进程环境变量里设了（去空白后非空）的多服务器键（按名字排序）；
// mode_invalid_in_file 为 .env 里的 CLUSTER_MODE 写错了；public_key 与 fingerprint 为主控公钥行与指纹（第一次添加节点之后才有；只读
// secrets/controller_ed25519.pub，不建目录、不改权限，权限的修正只在节点管理启动时做，D45）。现有 .env 读不出来时 409 config_unreadable
func (manager *runtimeManager) clusterSettingsFull() (api.ClusterSettingsFull, error) {
	saved, err := config.Load(manager.configPath)
	var file config.ClusterSettings
	if err == nil {
		file, err = config.ReadClusterSettingsFile(manager.configPath)
	}
	if err != nil {
		return api.ClusterSettingsFull{}, &adminOperationError{
			status: http.StatusConflict, code: "config_unreadable",
			message: "现有配置文件读取失败（请先修正 .env）: " + clusterErrorText(err),
		}
	}
	fromEnvironment := []string{}
	for _, key := range config.ClusterConfigKeys {
		if value, ok := os.LookupEnv(key); ok && strings.TrimSpace(value) != "" {
			fromEnvironment = append(fromEnvironment, key)
		}
	}
	slices.Sort(fromEnvironment)
	_, modeErr := config.NormalizeClusterMode(file.Mode)
	full := api.ClusterSettingsFull{
		Mode:              manager.cluster.currentMode().String(),
		BrowsersPerCore:   saved.Cluster.BrowsersPerCoreValue(),
		BrowserMemGB:      saved.Cluster.BrowserMemGBValue(),
		MemReserveGB:      saved.Cluster.MemReserveGBValue(),
		BrowserNice:       saved.Cluster.BrowserNiceValue(),
		FromEnvironment:   fromEnvironment,
		ModeInvalidInFile: modeErr != nil,
	}
	if controller := manager.cluster.snapshot().controller; controller != nil && controller.fleet != nil {
		full.PublicKey, full.Fingerprint = controller.fleet.publicKey()
	}
	return full, nil
}
