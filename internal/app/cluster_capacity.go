package app

import (
	"errors"
	"net"
	"strconv"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 主控按节点算容量与节点的 Worker 上限（C3，D9、D33、D34）：配置与 cluster.WorkerLimits 之间的换算、容量公式的参数（主控的
// CLUSTER_BROWSERS_PER_CORE 等三个键）、一台节点的容量 C（覆盖值优先，否则按机器信息与公式）、装机时写进节点 .env 的配置

// clusterNodeAuthStates 为节点的账户目录（程序目录下的 auth，D9）
const clusterNodeAuthStates = "auth"

// clusterCapacityParams 为算节点容量与缩放 Worker 上限用的主控参数：容量公式的三个参数与主控自己的 Worker 上限（缩放的基准）
type clusterCapacityParams struct {
	formula cluster.CapacityParams
	limits  cluster.WorkerLimits
}

// workerLimitsOf 返回配置里各分区的 Worker 上限：普通与 Ultra 分区总在用，Pro 分区随 PRO_POOL、补充池随 EXTRA_POOL
func workerLimitsOf(cfg config.Config) cluster.WorkerLimits {
	return cluster.WorkerLimits{
		Normal:             cluster.PartitionLimits{Active: true, Warm: cfg.WarmWorkerLimit, Max: cfg.MaxActiveWorkers},
		Ultra:              cluster.PartitionLimits{Active: true, Warm: cfg.UltraWarmWorkerLimit, Max: cfg.UltraMaxActiveWorkers},
		Pro:                cluster.PartitionLimits{Active: cfg.ProPool, Warm: cfg.ProWarmWorkerLimit, Max: cfg.ProMaxActiveWorkers},
		Extra:              cluster.PartitionLimits{Active: cfg.ExtraPool, Warm: cfg.ExtraWarmWorkerLimit, Max: cfg.ExtraMaxActiveWorkers},
		StartupConcurrency: cfg.WarmStartupConcurrency,
	}
}

// applyWorkerLimits 把各分区的 Worker 上限与预热并发写回配置（不改 PRO_POOL、EXTRA_POOL：分区在不在用由主控的配置决定）
func applyWorkerLimits(cfg *config.Config, limits cluster.WorkerLimits) {
	cfg.WarmWorkerLimit, cfg.MaxActiveWorkers = limits.Normal.Warm, limits.Normal.Max
	cfg.UltraWarmWorkerLimit, cfg.UltraMaxActiveWorkers = limits.Ultra.Warm, limits.Ultra.Max
	cfg.ProWarmWorkerLimit, cfg.ProMaxActiveWorkers = limits.Pro.Warm, limits.Pro.Max
	cfg.ExtraWarmWorkerLimit, cfg.ExtraMaxActiveWorkers = limits.Extra.Warm, limits.Extra.Max
	cfg.WarmStartupConcurrency = limits.StartupConcurrency
}

// capacityParamsOf 返回主控配置里的容量参数：公式的三个参数（没有设置或取值无效时为默认值）与主控的 Worker 上限
func capacityParamsOf(cfg config.Config) clusterCapacityParams {
	return clusterCapacityParams{
		formula: cluster.CapacityParams{
			PerCore:      cfg.Cluster.BrowsersPerCoreValue(),
			PerBrowserGB: cfg.Cluster.BrowserMemGBValue(),
			ReserveGB:    cfg.Cluster.MemReserveGBValue(),
		},
		limits: workerLimitsOf(cfg),
	}
}

// nodeCapacity 返回一台节点的容量 C 与“容量太小”（缩放到 C − 4 时不够每个在用分区一个，D34）：记录里有容量覆盖值（1 到 512）时为
// 覆盖值，否则按机器信息与公式算——host 为节点最近报的机器指标（没有时按预检读到的核数与内存）。机器信息还不知道时为 0（太小）
func nodeCapacity(record cluster.NodeRecord, host *cluster.HostStats, params clusterCapacityParams) (capacity int, tooSmall bool) {
	capacity = record.CapacityOverride
	if capacity <= 0 {
		facts := cluster.HostFacts{CPUs: record.CPUs, MemTotalGB: float64(record.MemTotalMB) / 1024}
		if host != nil && host.CPUs > 0 && host.MemTotalMB > 0 {
			facts = cluster.HostFacts{CPUs: host.CPUs, MemTotalGB: float64(host.MemTotalMB) / 1024}
		}
		capacity = cluster.Capacity(facts, params.formula)
	}
	_, tooSmall = cluster.ScaleLimits(params.limits, capacity)
	return capacity, tooSmall
}

// nodeConfigFor 返回装机时写进节点 .env 的配置（D9）：主控的配置（config.Load 读到的 .env 与进程环境变量，不含命令行覆盖；取值无效的
// 已是默认值）换掉节点自己的几项——CLUSTER_MODE=node、LISTEN_ADDR=127.0.0.1:<节点端口>、PROXY_API_KEY=<节点的 API Key>、
// AUTO_START=true、REQUEST_BODY_LOG=false、AISTUDIO_AUTH_STATES=auth、ADMIN_PASSWORD 为空，四个容量与优先级的键不写，各分区的 Worker
// 上限按节点的容量缩放（D34）。结果要能通过配置校验（之后由 Config.RenderEnv 写成 .env）。错误不带秘密
func nodeConfigFor(controller config.Config, record cluster.NodeRecord, secrets cluster.NodeSecrets) (config.Config, error) {
	if record.NodePort < 1 || record.NodePort > 65535 {
		return config.Config{}, errors.New("节点管理端口还没有选定")
	}
	if secrets.APIKey() == "" {
		return config.Config{}, errors.New("节点的 API Key 缺失")
	}
	params := capacityParamsOf(controller)
	capacity, _ := nodeCapacity(record, nil, params)
	scaled, _ := cluster.ScaleLimits(params.limits, capacity)

	cfg := controller
	cfg.Cluster = config.ClusterSettings{Mode: config.ClusterModeNode}
	cfg.ListenAddr = net.JoinHostPort("127.0.0.1", strconv.Itoa(record.NodePort))
	cfg.ProxyAPIKey = secrets.APIKey()
	cfg.AutoStart = true
	cfg.RequestBodyLog = false
	cfg.AuthStates = clusterNodeAuthStates
	cfg.AdminPassword = ""
	cfg.Invalid = nil
	applyWorkerLimits(&cfg, scaled)
	if err := cfg.Validate(); err != nil {
		return config.Config{}, err
	}
	return cfg, nil
}
