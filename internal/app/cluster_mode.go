package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 多服务器（主控 + 节点，CLUSTER_MODE）的模式：启动时按 runtime/cluster 下的身份文件与 CLUSTER_MODE 判定（docs/cluster.md 2.2 节，
// 见 resolveClusterMode），装配每一个生成服务实例时按模式选入口守卫（gateFor）。判定为集群模式关闭（没有 node.json，CLUSTER_MODE
// 没有设置、为 off，或取值无效而 state.json 不按主控）时启动只尝试读 node.json 与 state.json（只读：不建目录、不改权限），入口守卫
// 恒为 nil，管理接口与公开 API 的钩子都是字面的 nil 或纯透传，其余与加入多服务器之前逐字节相同。有 node.json 时不论 CLUSTER_MODE
// 是什么都按节点（不是关闭），读它的 ReadNodeIdentity 会把宽于 0600 的权限改为 0600。主控见 cluster_controller.go，保存设置时单机与主控
// 之间的热切换与多服务器设置接口见 cluster_switch.go，节点（惰性启动、启动闸门与节点上的限制）见 cluster_node.go

// clusterMode 为多服务器的运行模式
type clusterMode int32

const (
	clusterOff clusterMode = iota
	clusterController
	clusterNode
)

// String 返回模式在 CLUSTER_MODE 里的写法：off、controller 或 node
func (mode clusterMode) String() string {
	switch mode {
	case clusterController:
		return config.ClusterModeController
	case clusterNode:
		return config.ClusterModeNode
	default:
		return config.ClusterModeOff
	}
}

// label 返回模式的中文名（用于提示与错误）：单机、主控或节点
func (mode clusterMode) label() string {
	switch mode {
	case clusterController:
		return "主控"
	case clusterNode:
		return "节点"
	default:
		return "单机"
	}
}

// 节点保持惰性的原因（clusterDecision.inert）：unclaimed 等主控认领，其余为永久惰性（不会被认领，要在主控重新装机或改正配置）
const (
	clusterInertUnclaimed       = "unclaimed"
	clusterInertModeMismatch    = "mode_mismatch"
	clusterInertIdentityMissing = "identity_missing"
	clusterInertIdentityInvalid = "identity_invalid"
)

// clusterGOOS 为判定“集群模式只支持 Linux”用的系统名，只给测试改
var clusterGOOS = runtime.GOOS

// clusterDecision 为启动时的模式判定（docs/cluster.md 2.2 节）
type clusterDecision struct {
	mode clusterMode
	// inert 只用于节点：unclaimed、mode_mismatch、identity_missing 或 identity_invalid
	inert string
	// identity 只在 inert 为 unclaimed 或 mode_mismatch 时有效
	identity cluster.NodeIdentity
	// stateExists 为判定时读过 state.json 且它存在（CLUSTER_MODE 没有设置、为 off 或取值无效时才读）
	stateExists bool
	// authRoot 为主控与节点的账户目录（clusterAuthRoot(cfg.AuthStates)，绝对路径）
	authRoot string
	// raw 为 CLUSTER_MODE 的原值（取值无效时为 .env 里写的值，没有设置时为 <空>），只用于提示与错误
	raw string
	// warnings 为判定留下的提示（L2、L3、L4、L25、L26 与身份文件的权限修正提示），管理器建好之后由 startCluster 写出
	warnings []string
}

// resolveClusterMode 判定启动时的集群模式。dir 为 <.env 所在目录>/runtime/cluster；cfg 为命令行覆盖之后的配置（--auth 生效）。
// 规则（按顺序）：有 node.json 的一律按节点——读不出来或校验不过为 identity_invalid，CLUSTER_MODE=node 为 unclaimed，其余为 mode_mismatch；
// 没有 node.json 时 CLUSTER_MODE=node 为 identity_missing，controller 为主控（state.json 由主控启动时读取并修正权限）；取值无效时
// 只有 state.json 读得出来且没有关闭主控模式（disabled_at 为 null）才按主控，读不出来按单机并提示 L25；没有设置或为 off 时按单机，
// state.json 在、没有关闭或读不出来时提示 L25。判定为单机（没有 node.json）时这里只尝试读两个文件，不改权限、不建任何目录；
// 有 node.json 时 ReadNodeIdentity 先把宽于 0600 的权限改为 0600（提示进 warnings），判定一律为节点。
// 判定为主控或节点时还要求是 Linux、账户目录是单个目录（clusterAuthRoot 的错误原样返回）
func resolveClusterMode(cfg config.Config, dir string) (clusterDecision, error) {
	invalidAt := slices.IndexFunc(cfg.Invalid, func(item config.InvalidValue) bool { return item.Key == "CLUSTER_MODE" })
	invalid := invalidAt >= 0
	raw := cfg.Cluster.Mode
	if invalid {
		raw = cfg.Invalid[invalidAt].Value
	}
	if raw == "" {
		raw = clusterEmptyValue
	}
	identity, present, notes, identityErr := cluster.ReadNodeIdentity(filepath.Join(dir, cluster.NodeIdentityFile))
	decision := clusterDecision{raw: raw, warnings: notes}
	// readState 只读主控身份（不修正权限、不写提示），最多读一次
	readState := func() (cluster.ControllerState, bool, error) {
		state, exists, err := cluster.ReadControllerState(filepath.Join(dir, cluster.ControllerStateFile))
		decision.stateExists = exists
		return state, exists, err
	}
	mode := cfg.Cluster.EffectiveMode()
	switch {
	case present && identityErr != nil:
		decision.mode, decision.inert = clusterNode, clusterInertIdentityInvalid
		reason := strings.TrimSpace(cluster.Pathless(identityErr, dir).Error())
		decision.warnings = append(decision.warnings, clusterLogNodeIdentityInvalid(reason))
	case present && mode == config.ClusterModeNode && !invalid:
		decision.mode, decision.inert, decision.identity = clusterNode, clusterInertUnclaimed, identity
	case present:
		decision.mode, decision.inert, decision.identity = clusterNode, clusterInertModeMismatch, identity
		decision.warnings = append(decision.warnings, clusterLogNodeModeMismatch(raw))
	case mode == config.ClusterModeNode && !invalid:
		decision.mode, decision.inert = clusterNode, clusterInertIdentityMissing
		decision.warnings = append(decision.warnings, clusterLogNodeIdentityMissing())
	case mode == config.ClusterModeController && !invalid:
		decision.mode = clusterController
	case invalid:
		// 取值无效：主控身份读得出来且主控模式开着才按主控；关闭过（disabled_at 有值）是有意改回单机，读不出来时按单机（不拒绝启动）
		state, exists, err := readState()
		switch {
		case !exists:
		case err != nil:
			decision.warnings = append(decision.warnings, clusterLogFormerController(""))
		case state.DisabledAt == nil:
			decision.mode = clusterController
			decision.warnings = append(decision.warnings, clusterLogInvalidModeController(raw))
		}
	default:
		if state, exists, err := readState(); exists && (err != nil || state.DisabledAt == nil) {
			controllerID := ""
			if err == nil {
				controllerID = state.ControllerID
			}
			decision.warnings = append(decision.warnings, clusterLogFormerController(controllerID))
		}
	}
	if decision.mode == clusterOff {
		return decision, nil
	}
	if clusterGOOS != "linux" {
		return clusterDecision{}, fmt.Errorf("集群模式只支持 Linux（CLUSTER_MODE=%s，或存在 runtime/cluster/node.json）", raw)
	}
	root, err := clusterAuthRoot(cfg.AuthStates)
	if err != nil {
		return clusterDecision{}, err
	}
	decision.authRoot = root
	return decision, nil
}

// clusterDirFor 返回多服务器的文件目录：配置文件所在目录下的 runtime/cluster（生产上为工作目录下的 runtime/cluster）
func clusterDirFor(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "runtime", "cluster")
}

// clusterStartup 为启动时准备好的多服务器状态，交给 newRuntimeManagerWith
type clusterStartup struct {
	mode clusterMode
	// dir 为 runtime/cluster（集群模式关闭时不存在也不创建）
	dir string
	// warnings 为判定留下的提示，startCluster 写出（主控另有 state.json 与归属表的权限修正提示）
	warnings []string
	// controller 只用于主控：打开好的主控文件与登记协程（还没有启动，见 startCluster）
	controller *clusterControllerRuntime
	// node 只用于节点：节点身份、惰性实例的账户目录与内核（见 prepareClusterNode）
	node *clusterNodeRuntime
	// nodeModeAtStart 只用于节点：进程启动时的 CLUSTER_MODE（规范后的写法，没有设置时为空串；取值无效时为 nil）。保存设置时 .env 里还是
	// 这个值不算“修改”，不写 L11（启动时已有判定的提示，如 L2）
	nodeModeAtStart *string
}

// prepareClusterStartup 在装配初始生成服务之前判定集群模式（runCommand 在 parseFlags 之后调用，cfg 带命令行覆盖）。集群模式关闭时
// 除了 resolveClusterMode 尝试读两个身份文件之外不碰磁盘。主控打开 state.json 与归属表（openClusterController，now 为收编时刻与
// 归属表记录的时刻），读不出来或写不进去时拒绝启动（判定与权限修正的提示接在错误后面，见 clusterRefusalWithHints）。节点不论哪种状态
// 都照常启动（prepareClusterNode：惰性实例的账户目录、暂存认证文件状态记录、可认领时打开内核），不因节点的问题拒绝启动
func prepareClusterStartup(configPath string, cfg config.Config, now func() time.Time) (clusterStartup, error) {
	dir := clusterDirFor(configPath)
	decision, err := resolveClusterMode(cfg, dir)
	if err != nil {
		return clusterStartup{}, err
	}
	switch decision.mode {
	case clusterOff:
		return clusterStartup{mode: clusterOff, dir: dir, warnings: decision.warnings}, nil
	case clusterController:
		controller, notes, err := openClusterController(dir, decision.authRoot, now)
		warnings := append(slices.Clone(decision.warnings), notes...)
		if err != nil {
			return clusterStartup{}, clusterRefusalWithHints(err, warnings)
		}
		return clusterStartup{mode: clusterController, dir: dir, warnings: warnings, controller: controller}, nil
	default:
		node, warnings := prepareClusterNode(dir, decision, now)
		startup := clusterStartup{mode: clusterNode, dir: dir, warnings: warnings, node: node}
		if !slices.ContainsFunc(cfg.Invalid, func(item config.InvalidValue) bool { return item.Key == "CLUSTER_MODE" }) {
			mode := cfg.Cluster.Mode
			startup.nodeModeAtStart = &mode
		}
		return startup, nil
	}
}

// clusterRefusalWithHints 为以主控启动被拒绝的错误：判定留下的提示（L26）与权限修正提示（state.json 或归属表读不出来之前，过宽的权限
// 可能已经改掉了）接在“；判定提示：”之后，进程不启动时这些提示没有别处可写；没有提示时原样返回
func clusterRefusalWithHints(err error, hints []string) error {
	if len(hints) == 0 {
		return err
	}
	return fmt.Errorf("%w；判定提示：%s", err, strings.Join(hints, "；"))
}

// runtime 返回管理器的多服务器运行状态
func (setup clusterStartup) runtime() *clusterRuntime {
	state := &clusterRuntime{dir: setup.dir, startupWarnings: setup.warnings, node: setup.node}
	if setup.controller != nil {
		setup.controller.badIDWarned = &state.invalidIDWarned
	}
	if setup.nodeModeAtStart != nil {
		// 节点启动时的取值记为已提示：L11 只对与它不同的取值写
		state.nodeModeNoted = map[string]struct{}{*setup.nodeModeAtStart: {}}
	}
	state.state.Store(&clusterModeState{mode: setup.mode, controller: setup.controller})
	return state
}

// clusterModeState 为某一刻的多服务器模式：不可变的快照，整体原子替换（读取方只读一次指针，不会看到半新半旧的组合；热切换在 manager.mu
// 内替换，见 cluster_switch.go）。controller 只在主控模式非 nil
type clusterModeState struct {
	mode       clusterMode
	controller *clusterControllerRuntime
}

// clusterRuntime 为管理器的多服务器运行状态（runtimeManager.cluster）：newRuntimeManagerWith 总会设置，测试直接构造的管理器为 nil。
// 方法对 nil 接收者安全，按集群模式关闭处理
type clusterRuntime struct {
	// state 为当前模式的快照
	state atomic.Pointer[clusterModeState]
	// dir 为 runtime/cluster
	dir string
	// startupWarnings 为启动判定留下的提示（startCluster 写出）
	startupWarnings []string
	// nodeRequests 为已经写过 L23 的当前模式（.env 里写了 node，每个进程按模式只提示一次）：由 manager.clusterSwitchMu 保护
	nodeRequests map[clusterMode]struct{}
	// enableHook 只给测试：热开启主控模式时打开了主控的文件之后、换上快照之前调用，参数为新的主控（生产为 nil）
	enableHook func(controller *clusterControllerRuntime)
	// invalidIDWarned 为这个进程已经写过 L31（账户目录名不能登记进归属表）：以主控启动的主控与之后每次热开启的主控共用，每个进程只写一次
	invalidIDWarned atomic.Bool
	// node 只在节点模式非 nil（节点的模式在进程里不变，不随快照切换）
	node *clusterNodeRuntime
	// nodeModeNoted 为节点上已经写过 L11 的 CLUSTER_MODE 取值（每个进程按取值只写一次；启动时的取值一开始就在里面）：由
	// manager.clusterSwitchMu 保护
	nodeModeNoted map[string]struct{}
}

// snapshot 返回当前模式的快照；nil 接收者与没有设置时为关闭
func (state *clusterRuntime) snapshot() clusterModeState {
	if state == nil {
		return clusterModeState{mode: clusterOff}
	}
	if current := state.state.Load(); current != nil {
		return *current
	}
	return clusterModeState{mode: clusterOff}
}

// currentMode 返回当前模式
func (state *clusterRuntime) currentMode() clusterMode {
	return state.snapshot().mode
}

// autoStartAtBoot 判断 AUTO_START 能否在进程启动时自动启动生成服务：只有节点不能（节点等主控认领之后才按 AUTO_START 启动）
func (state *clusterRuntime) autoStartAtBoot() bool {
	return state.currentMode() != clusterNode
}

// gateFor 返回按 cfg 装配的生成服务实例的入口守卫（每次装配读一次模式快照）。集群模式关闭时返回字面的 nil 接口值：
// 不能是包着 nil 指针的接口，prepareAuthRoot 按 gate == nil 判断关闭，非 nil 时会扫描并暂存账户目录。主控为这次的账户目录
// （clusterAuthRoot(cfg.AuthStates)）建一个 controllerEntryGate，账户目录不是单个目录时返回错误、不装配。节点见 clusterNodeRuntime.gateFor
func (state *clusterRuntime) gateFor(cfg config.Config) (clusterEntryGate, error) {
	snapshot := state.snapshot()
	switch snapshot.mode {
	case clusterOff:
		return nil, nil
	case clusterController:
		if snapshot.controller == nil {
			return nil, errors.New("集群主控：主控状态缺失，不能装配生成服务")
		}
		root, err := clusterAuthRoot(cfg.AuthStates)
		if err != nil {
			return nil, err
		}
		return controllerEntryGate{controller: snapshot.controller, root: root}, nil
	default:
		if state.node == nil {
			return nil, errors.New("集群节点：节点状态缺失，不能装配生成服务")
		}
		return state.node.gateFor(cfg)
	}
}

// startGate 为启动生成服务的闸门（startServiceWith 的第一步）：只有节点可能拒绝（见 clusterNodeRuntime.startGate），集群模式关闭、主控与
// 测试直接构造的管理器为 nil
func (state *clusterRuntime) startGate() error {
	if state == nil || state.node == nil {
		return nil
	}
	return state.node.startGate()
}

// nodeManaged 为添加、导入、删除账户之前的检查：节点上回 409 cluster_node_managed（账户由主控分配），其余为 nil
func (state *clusterRuntime) nodeManaged() error {
	if state == nil || state.node == nil {
		return nil
	}
	return errClusterNodeManaged
}

// attachManager 让主控与节点接上管理器（newRuntimeManagerWith 在装配初始生成服务之前调用）；集群模式关闭时什么也不做
func (state *clusterRuntime) attachManager(manager *runtimeManager) {
	if controller := state.snapshot().controller; controller != nil {
		controller.attach(manager)
	}
	if state != nil && state.node != nil {
		state.node.attach(manager)
	}
}

// kickController 唤醒主控的登记协程（添加与导入账户之后：flush 对照账户池登记新账户）；不是主控时什么也不做、不读任何文件
func (state *clusterRuntime) kickController() {
	if controller := state.snapshot().controller; controller != nil {
		controller.kickRegistrar()
	}
}

// stopController 停止主控的登记协程并等最后一次 flush 写完（runtimeManager.Close 在关闭生成服务之前调用）；不是主控时什么也不做
func (state *clusterRuntime) stopController() {
	if controller := state.snapshot().controller; controller != nil {
		controller.stop()
	}
}

// startCluster 写出启动判定留下的提示（runCommand 在逐项写完无效配置项之后调用；集群模式关闭时最多一行 L25）。主控接着同步登记一次
// 归属表、写主控的启动日志，再随 lifecycle（运行时生命周期）启动登记协程（见 clusterControllerRuntime.startup）；节点写 L1、L10，
// 清理一次过期目录并启动每天一次的清理（见 clusterNodeRuntime.startNode）
func (manager *runtimeManager) startCluster(lifecycle context.Context) {
	if manager.cluster == nil {
		return
	}
	for _, warning := range manager.cluster.startupWarnings {
		manager.requests.logDurable("service", "WARN", warning)
	}
	if controller := manager.cluster.snapshot().controller; controller != nil {
		controller.startup(lifecycle, manager.generation().config)
	}
	if node := manager.cluster.node; node != nil {
		node.startNode(lifecycle, manager.activeManagement.ListenAddr)
	}
}

// clusterCheckRuntimeConfig 为管理页保存设置之前的多服务器检查：主控要求账户目录是单个目录（400 invalid_config，文件不改）；节点不能改
// 监听地址、公开 API 密钥与账户目录（409 cluster_node_key_managed，按 .env 读出的值比较；.env 读不出来时放行，由保存本身回
// config_unreadable）。集群模式关闭与测试直接构造的管理器什么也不做、不读任何文件
func (manager *runtimeManager) clusterCheckRuntimeConfig(value api.RuntimeConfig) error {
	switch manager.cluster.currentMode() {
	case clusterController:
		if _, err := clusterAuthRoot(value.AuthStates); err != nil {
			return invalidConfigError(err)
		}
	case clusterNode:
		saved, err := config.Load(manager.configPath)
		if err != nil {
			return nil
		}
		if nodeKeysChanged(value, saved) {
			return errClusterNodeKeyManaged
		}
	}
	return nil
}

// clusterAdmin 返回交给 API 路由的多服务器管理接口：测试直接构造的管理器（cluster 为 nil）返回字面的 nil 接口值，路由不装包装器；
// 其余返回 clusterAdminService（集群模式关闭时路由的包装器纯透传）
func (manager *runtimeManager) clusterAdmin() api.ClusterAdmin {
	if manager.cluster == nil {
		return nil
	}
	return clusterAdminService{manager: manager}
}

// clusterPublicUnavailable 返回公开 API 的惰性节点判定：只有节点模式非 nil（clusterNodeRuntime.publicUnavailable），其余返回字面的 nil 函数值，
// 公开 API 的处理链不多一层
func (manager *runtimeManager) clusterPublicUnavailable() func() string {
	if manager.cluster == nil || manager.cluster.node == nil {
		return nil
	}
	return manager.cluster.node.publicUnavailable
}

// clusterInternalHandler 返回节点内部接口（/internal/cluster/v1/：状态与认领，见 cluster_claim.go 与 api.ClusterInternalHandler）的
// 处理器：只有节点身份有效的节点（可认领、模式不是 node、epoch 表读不出来）非 nil，按节点令牌认证；身份缺失或无效的节点没有令牌、集群
// 模式关闭、主控与测试直接构造的管理器返回字面的 nil 接口值，不注册这个前缀（请求照旧落到管理页）
func (manager *runtimeManager) clusterInternalHandler() http.Handler {
	if manager.cluster == nil || manager.cluster.node == nil {
		return nil
	}
	node := manager.cluster.node
	switch node.inert {
	case clusterInertIdentityMissing, clusterInertIdentityInvalid:
		return nil
	}
	token := node.identity.NodeToken
	return api.ClusterInternalHandler(clusterNodeService{manager: manager}, func() string { return token }, node.warnTokenRejected)
}

// clusterAdminService 为多服务器管理接口的实现（api.ClusterAdmin）
type clusterAdminService struct {
	manager *runtimeManager
}

// errClusterOff 为集群模式关闭时调用多服务器管理接口的错误：路由的包装器在关闭时纯透传，走不到这里
var errClusterOff = &adminOperationError{status: http.StatusNotFound, code: "cluster_off", message: "集群模式没有开启"}

// ClusterMode 返回当前模式：off、controller 或 node
func (service clusterAdminService) ClusterMode() string {
	return service.manager.cluster.currentMode().String()
}

// ClusterSummary 返回服务器页的摘要：主控为 api.ClusterControllerSummary，节点为 api.ClusterNodeSummary
func (service clusterAdminService) ClusterSummary(context.Context) (any, error) {
	if controller := service.manager.cluster.snapshot().controller; controller != nil {
		return controller.summary(), nil
	}
	if node := service.manager.cluster.node; node != nil {
		return node.summary(), nil
	}
	return nil, errClusterOff
}

// ClusterSettings 返回多服务器设置（C2 的 {"mode"}；路由用 ClusterSettingsFull，见 api.ClusterFleet）
func (service clusterAdminService) ClusterSettings(context.Context) (api.ClusterSettingsDTO, error) {
	return api.ClusterSettingsDTO{Mode: service.ClusterMode()}, nil
}

// UpdateClusterSettings 修改多服务器设置（C2 的只改模式；路由用 UpdateClusterSettingsPartial），回答只有模式
func (service clusterAdminService) UpdateClusterSettings(ctx context.Context, value api.ClusterSettingsDTO) (api.ClusterSettingsDTO, error) {
	result, err := service.UpdateClusterSettingsPartial(ctx, api.ClusterSettingsUpdate{Mode: &value.Mode}, api.ClusterRequestMeta{})
	if err != nil {
		return api.ClusterSettingsDTO{}, err
	}
	switch value := result.(type) {
	case api.ClusterSettingsDTO:
		return value, nil
	case api.ClusterSettingsFull:
		return api.ClusterSettingsDTO{Mode: value.Mode}, nil
	}
	return api.ClusterSettingsDTO{Mode: service.ClusterMode()}, nil
}

// ClusterSettingsFull 返回主控的全部多服务器设置（api.ClusterFleet；见 cluster_switch.go 的 clusterSettingsFull）
func (service clusterAdminService) ClusterSettingsFull(context.Context) (api.ClusterSettingsFull, error) {
	if service.manager.cluster.snapshot().controller == nil {
		return api.ClusterSettingsFull{}, errClusterOff
	}
	return service.manager.clusterSettingsFull()
}

// UpdateClusterSettingsPartial 逐项修改多服务器设置（api.ClusterFleet）：主控可以改四个容量键、关闭主控模式（见 cluster_switch.go 的
// updateClusterSettings）
func (service clusterAdminService) UpdateClusterSettingsPartial(_ context.Context, update api.ClusterSettingsUpdate,
	meta api.ClusterRequestMeta) (any, error) {
	return service.manager.updateClusterSettings(update, meta)
}
