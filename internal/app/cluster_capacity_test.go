package app

import (
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 主控按节点算容量与装机时节点的配置（cluster_capacity.go，D9、D33、D34）

// TestWorkerLimitsRoundTrip 配置与 cluster.WorkerLimits 来回换算不丢东西：Pro 分区随 PRO_POOL、补充池随 EXTRA_POOL 在用
func TestWorkerLimitsRoundTrip(t *testing.T) {
	cfg := config.Default()
	cfg.WarmWorkerLimit, cfg.MaxActiveWorkers = 3, 7
	cfg.UltraWarmWorkerLimit, cfg.UltraMaxActiveWorkers = 1, 4
	cfg.ProPool, cfg.ProWarmWorkerLimit, cfg.ProMaxActiveWorkers = false, 2, 6
	cfg.ExtraPool, cfg.ExtraWarmWorkerLimit, cfg.ExtraMaxActiveWorkers = true, 0, 9
	cfg.WarmStartupConcurrency = 2
	limits := workerLimitsOf(cfg)
	if !limits.Normal.Active || !limits.Ultra.Active || limits.Pro.Active || !limits.Extra.Active || limits.PeakSum() != 7+4+9 {
		t.Fatalf("在用分区不对：%+v", limits)
	}
	if limits.PeakSum() != clusterWorkerPeak(cfg) {
		t.Fatalf("峰值之和应与节点状态里的 limit 相同：%d %d", limits.PeakSum(), clusterWorkerPeak(cfg))
	}
	copied := config.Default()
	copied.ProPool, copied.ExtraPool = cfg.ProPool, cfg.ExtraPool
	applyWorkerLimits(&copied, limits)
	if workerLimitsOf(copied) != limits {
		t.Fatalf("写回之后应相同：%+v %+v", workerLimitsOf(copied), limits)
	}
}

// TestNodeCapacity 节点的容量：覆盖值优先；否则按节点最近报的机器指标，没有时按预检读到的核数与内存；不知道机器信息时为 0（太小）
func TestNodeCapacity(t *testing.T) {
	params := capacityParamsOf(config.Default())
	record := cluster.NodeRecord{CPUs: 8, MemTotalMB: 32 << 10}
	// 默认参数：min(8×3, ⌊(32×0.85 − 6) ÷ 0.9⌋) = min(24, 23) = 23
	if capacity, tooSmall := nodeCapacity(record, nil, params); capacity != 23 || tooSmall {
		t.Fatalf("按预检：%d %t", capacity, tooSmall)
	}
	if capacity, _ := nodeCapacity(record, &cluster.HostStats{CPUs: 2, MemTotalMB: 32 << 10}, params); capacity != 6 {
		t.Fatalf("按最近的机器指标：%d", capacity)
	}
	record.CapacityOverride = 40
	if capacity, _ := nodeCapacity(record, &cluster.HostStats{CPUs: 2, MemTotalMB: 4 << 10}, params); capacity != 40 {
		t.Fatalf("覆盖值优先：%d", capacity)
	}
	if capacity, tooSmall := nodeCapacity(cluster.NodeRecord{}, nil, params); capacity != 0 || !tooSmall {
		t.Fatalf("不知道机器信息时为 0、太小：%d %t", capacity, tooSmall)
	}
	if _, tooSmall := nodeCapacity(cluster.NodeRecord{CapacityOverride: 5}, nil, params); !tooSmall {
		t.Fatal("容量 5（峰值 1）不够两个在用分区各一个，应为太小")
	}
}

// TestNodeConfigFor 装机时节点的配置（D9）：主控的配置换掉节点自己的几项，四个容量与优先级的键不写，Worker 上限按节点的容量缩放；
// RenderEnv 写出的 .env 没有 ADMIN_PASSWORD 的值、没有 CLUSTER_BROWSER 开头的行，监听 127.0.0.1:<节点端口>。端口没选、API Key 缺失时报错
func TestNodeConfigFor(t *testing.T) {
	controller := config.Default()
	controller.ListenAddr = "0.0.0.0:2048"
	controller.AuthStates = "accounts"
	controller.AdminPassword = "controller-" + randomHexForTest(t, 8)
	controller.AutoStart, controller.RequestBodyLog = false, true
	controller.Cluster = config.ClusterSettings{Mode: config.ClusterModeController, BrowsersPerCore: "4", BrowserNice: "7", MemReserveGB: "6"}
	apiKey := randomHexForTest(t, 32)
	secrets := cluster.NewNodeSecrets(randomHexForTest(t, 32), apiKey, "")
	record := cluster.NodeRecord{NodePort: 2048, CPUs: 8, MemTotalMB: 32 << 10}
	cfg, err := nodeConfigFor(controller, record, secrets)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Cluster != (config.ClusterSettings{Mode: config.ClusterModeNode}) || cfg.ListenAddr != "127.0.0.1:2048" ||
		cfg.ProxyAPIKey != apiKey || !cfg.AutoStart || cfg.RequestBodyLog || cfg.AuthStates != "auth" || cfg.AdminPassword != "" {
		t.Fatalf("节点自己的几项不对：%+v", cfg)
	}
	// 容量 min(8×4, 23) = 23，峰值之和缩放到 19
	if peak := workerLimitsOf(cfg).PeakSum(); peak != 19 {
		t.Fatalf("Worker 上限应缩放到 19：%d %+v", peak, workerLimitsOf(cfg))
	}
	data, err := cfg.RenderEnv()
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		switch {
		case strings.HasPrefix(line, "CLUSTER_BROWSER"), strings.HasPrefix(line, "CLUSTER_MEM"):
			t.Fatalf("节点的 .env 不应写容量与优先级的键：%q", line)
		case strings.HasPrefix(line, "ADMIN_PASSWORD=") && line != "ADMIN_PASSWORD=":
			t.Fatalf("节点的 .env 不应带管理密码：%q", line)
		}
	}
	for _, want := range []string{"\nCLUSTER_MODE=node\n", "\nLISTEN_ADDR=127.0.0.1:2048\n", "\nAUTO_START=true\n", "\nAISTUDIO_AUTH_STATES=auth\n"} {
		if !strings.Contains("\n"+string(data), want) {
			t.Fatalf("节点的 .env 应有 %q", strings.TrimSpace(want))
		}
	}
	if strings.Contains(string(data), controller.AdminPassword) {
		t.Fatal("节点的 .env 带了主控的管理密码")
	}
	if _, err := nodeConfigFor(controller, cluster.NodeRecord{CPUs: 8, MemTotalMB: 32 << 10}, secrets); err == nil {
		t.Fatal("节点端口没选时应报错")
	}
	if _, err := nodeConfigFor(controller, record, cluster.NewNodeSecrets("x", "", "")); err == nil {
		t.Fatal("API Key 缺失时应报错")
	}
}

// TestNodeConfigForScaledLimitsValidate 缩放之后的 Worker 上限总能通过配置校验（D34）：主控的各分区上限与节点的容量取一张固定种子的
// 随机表
func TestNodeConfigForScaledLimitsValidate(t *testing.T) {
	random := rand.New(rand.NewPCG(3, 34))
	secrets := cluster.NewNodeSecrets("token", randomHexForTest(t, 32), "")
	for round := range 2000 {
		controller := config.Default()
		controller.ProPool, controller.ExtraPool = random.IntN(2) == 0, random.IntN(2) == 0
		pick := func(warmMin int) (warm, peak int) {
			peak = 1 + random.IntN(60)
			warm = warmMin + random.IntN(peak-warmMin+1)
			return warm, peak
		}
		controller.WarmWorkerLimit, controller.MaxActiveWorkers = pick(1)
		controller.UltraWarmWorkerLimit, controller.UltraMaxActiveWorkers = pick(0)
		controller.ProWarmWorkerLimit, controller.ProMaxActiveWorkers = pick(0)
		controller.ExtraWarmWorkerLimit, controller.ExtraMaxActiveWorkers = pick(0)
		controller.WarmStartupConcurrency = 1 + random.IntN(controller.WarmWorkerLimit)
		if err := controller.Validate(); err != nil {
			t.Fatalf("第 %d 轮：主控的配置本身不合法：%v", round, err)
		}
		record := cluster.NodeRecord{NodePort: 2048, CapacityOverride: random.IntN(cluster.MaxCapacityOverride + 1)}
		if record.CapacityOverride == 0 {
			record.CPUs, record.MemTotalMB = 1+random.IntN(64), int64(512+random.IntN(256<<10))
		}
		cfg, err := nodeConfigFor(controller, record, secrets)
		if err != nil {
			t.Fatalf("第 %d 轮：缩放之后的配置通不过校验：%v（主控 %+v，记录 %+v）", round, err, workerLimitsOf(controller), record)
		}
		capacity, tooSmall := nodeCapacity(record, nil, capacityParamsOf(controller))
		limits := workerLimitsOf(cfg)
		if !tooSmall && limits.PeakSum() != capacity-4 {
			t.Fatalf("第 %d 轮：峰值之和应为容量减 4：%d %d", round, limits.PeakSum(), capacity)
		}
	}
}
