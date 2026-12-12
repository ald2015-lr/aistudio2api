package cluster

import (
	"math"
	"math/rand/v2"
	"testing"
)

// defaultParams 为三个容量键的默认值（每核 3 个、每个浏览器 0.9 GB、预留 6 GB）
var defaultParams = CapacityParams{PerCore: 3, PerBrowserGB: 0.9, ReserveGB: 6}

// TestCapacityExamples 容量公式的例子（docs/cluster-plan.md）与边界：内存太小、没有核、参数不是正数时为 0；核数或内存大得离谱
// （节点报来的、+Inf）时为 MaxFormulaCapacity，不会变成负数
func TestCapacityExamples(t *testing.T) {
	wide := CapacityParams{PerCore: 16, PerBrowserGB: 0.2, ReserveGB: 0}
	for _, test := range []struct {
		host   HostFacts
		params CapacityParams
		want   int
	}{
		{HostFacts{CPUs: 32, MemTotalGB: 125}, defaultParams, 96},
		{HostFacts{CPUs: 16, MemTotalGB: 64}, defaultParams, 48},
		{HostFacts{CPUs: 8, MemTotalGB: 32}, defaultParams, 23},
		{HostFacts{CPUs: 8, MemTotalGB: 8}, defaultParams, 0},
		{HostFacts{CPUs: 0, MemTotalGB: 64}, defaultParams, 0},
		{HostFacts{CPUs: 8, MemTotalGB: 0}, defaultParams, 0},
		{HostFacts{CPUs: 64, MemTotalGB: 64}, CapacityParams{PerCore: 16, PerBrowserGB: 0.2, ReserveGB: 0}, 272},
		{HostFacts{CPUs: 4, MemTotalGB: 64}, CapacityParams{PerCore: 1, PerBrowserGB: 8, ReserveGB: 64}, 0},
		// 恰好整除：(10 × 0.85 − 4) ÷ 0.9 = 5（浮点误差不让它变成 4）
		{HostFacts{CPUs: 8, MemTotalGB: 10}, CapacityParams{PerCore: 3, PerBrowserGB: 0.9, ReserveGB: 4}, 5},
		{HostFacts{CPUs: 8, MemTotalGB: 64}, CapacityParams{PerCore: 3, PerBrowserGB: 0, ReserveGB: 6}, 0},
		{HostFacts{CPUs: 8, MemTotalGB: 64}, CapacityParams{PerCore: 3, PerBrowserGB: math.NaN(), ReserveGB: 6}, 0},
		{HostFacts{CPUs: 8, MemTotalGB: 64}, CapacityParams{PerCore: 0, PerBrowserGB: 0.9, ReserveGB: 6}, 0},
		{HostFacts{CPUs: 8, MemTotalGB: math.NaN()}, defaultParams, 0},
		{HostFacts{CPUs: 8, MemTotalGB: math.Inf(-1)}, defaultParams, 0},
		// 上限：4095 × 16 = 65520 不受影响，4096 × 16 恰为上限；再大（含 +Inf 与 int 转不下的值）都是上限
		{HostFacts{CPUs: 4095, MemTotalGB: 1e6}, wide, 65520},
		{HostFacts{CPUs: 4096, MemTotalGB: 1e6}, wide, MaxFormulaCapacity},
		{HostFacts{CPUs: math.MaxInt / 2, MemTotalGB: 1e30}, wide, MaxFormulaCapacity},
		{HostFacts{CPUs: math.MaxInt, MemTotalGB: math.Inf(1)}, wide, MaxFormulaCapacity},
		{HostFacts{CPUs: math.MaxInt32, MemTotalGB: float64(math.MaxInt64) / 1024}, wide, MaxFormulaCapacity},
		{HostFacts{CPUs: 8, MemTotalGB: math.Inf(1)}, defaultParams, 24},
	} {
		if got := Capacity(test.host, test.params); got != test.want {
			t.Errorf("Capacity(%+v, %+v) = %d，期望 %d", test.host, test.params, got, test.want)
		}
	}
}

// controllerDefaults 返回主控配置的默认 Worker 上限：普通 5/10、Ultra 2/5、Pro 2/5（PRO_POOL 关）、补充池 40/50（EXTRA_POOL 关）、
// 预热并发 2
func controllerDefaults() WorkerLimits {
	return WorkerLimits{
		Normal: PartitionLimits{Active: true, Warm: 5, Max: 10}, Ultra: PartitionLimits{Active: true, Warm: 2, Max: 5},
		Pro: PartitionLimits{Warm: 2, Max: 5}, Extra: PartitionLimits{Warm: 40, Max: 50}, StartupConcurrency: 2,
	}
}

// TestScaleLimitsTable 缩放的例子：默认配置 C = 48 → 峰值 44（29 + 15，常驻按比例 15 与 6）；C = 5 → 容量太小；Pro 开；
// 补充池开且常驻为 0；放大；不在用的分区保持原值
func TestScaleLimitsTable(t *testing.T) {
	withPro := controllerDefaults()
	withPro.Pro.Active = true
	withExtra := controllerDefaults()
	withExtra.Extra = PartitionLimits{Active: true, Warm: 0, Max: 50}
	tiny := controllerDefaults()
	tiny.Normal, tiny.Ultra = PartitionLimits{Active: true, Warm: 1, Max: 100}, PartitionLimits{Active: true, Warm: 0, Max: 1}
	ultraCold := controllerDefaults()
	ultraCold.Ultra.Warm = 0
	for _, test := range []struct {
		name     string
		base     WorkerLimits
		capacity int
		want     WorkerLimits
		tooSmall bool
	}{
		{"默认 C=48", controllerDefaults(), 48, WorkerLimits{
			Normal: PartitionLimits{Active: true, Warm: 15, Max: 29}, Ultra: PartitionLimits{Active: true, Warm: 6, Max: 15},
			Pro: PartitionLimits{Warm: 2, Max: 5}, Extra: PartitionLimits{Warm: 40, Max: 50}, StartupConcurrency: 2}, false},
		{"默认 C=5 太小", controllerDefaults(), 5, WorkerLimits{
			Normal: PartitionLimits{Active: true, Warm: 1, Max: 1}, Ultra: PartitionLimits{Active: true, Warm: 1, Max: 1},
			Pro: PartitionLimits{Warm: 2, Max: 5}, Extra: PartitionLimits{Warm: 40, Max: 50}, StartupConcurrency: 1}, true},
		{"默认 C=6 恰好够", controllerDefaults(), 6, WorkerLimits{
			Normal: PartitionLimits{Active: true, Warm: 1, Max: 1}, Ultra: PartitionLimits{Active: true, Warm: 1, Max: 1},
			Pro: PartitionLimits{Warm: 2, Max: 5}, Extra: PartitionLimits{Warm: 40, Max: 50}, StartupConcurrency: 1}, false},
		{"Pro 开 C=48", withPro, 48, WorkerLimits{
			Normal: PartitionLimits{Active: true, Warm: 11, Max: 22}, Ultra: PartitionLimits{Active: true, Warm: 4, Max: 11},
			Pro: PartitionLimits{Active: true, Warm: 4, Max: 11}, Extra: PartitionLimits{Warm: 40, Max: 50}, StartupConcurrency: 2}, false},
		{"补充池开、常驻 0，C=48", withExtra, 48, WorkerLimits{
			Normal: PartitionLimits{Active: true, Warm: 4, Max: 7}, Ultra: PartitionLimits{Active: true, Warm: 1, Max: 3},
			Pro: PartitionLimits{Warm: 2, Max: 5}, Extra: PartitionLimits{Active: true, Warm: 0, Max: 34}, StartupConcurrency: 2}, false},
		{"放大 C=94", controllerDefaults(), 94, WorkerLimits{
			Normal: PartitionLimits{Active: true, Warm: 30, Max: 60}, Ultra: PartitionLimits{Active: true, Warm: 12, Max: 30},
			Pro: PartitionLimits{Warm: 2, Max: 5}, Extra: PartitionLimits{Warm: 40, Max: 50}, StartupConcurrency: 2}, false},
		// 101 份里 Ultra 只占 1：按比例为 0，补成 1、多出来的从普通分区减回
		{"补成 1 C=14", tiny, 14, WorkerLimits{
			Normal: PartitionLimits{Active: true, Warm: 1, Max: 9}, Ultra: PartitionLimits{Active: true, Warm: 0, Max: 1},
			Pro: PartitionLimits{Warm: 2, Max: 5}, Extra: PartitionLimits{Warm: 40, Max: 50}, StartupConcurrency: 1}, false},
		// 太小时常驻为 0 的分区（补充池 EXTRA_WARM 0、Ultra 常驻 0）仍为 0：min(1, 主控的 WARM)
		{"补充池开、常驻 0，C=5 太小", withExtra, 5, WorkerLimits{
			Normal: PartitionLimits{Active: true, Warm: 1, Max: 1}, Ultra: PartitionLimits{Active: true, Warm: 1, Max: 1},
			Pro: PartitionLimits{Warm: 2, Max: 5}, Extra: PartitionLimits{Active: true, Warm: 0, Max: 1}, StartupConcurrency: 1}, true},
		{"Ultra 常驻 0，C=5 太小", ultraCold, 5, WorkerLimits{
			Normal: PartitionLimits{Active: true, Warm: 1, Max: 1}, Ultra: PartitionLimits{Active: true, Warm: 0, Max: 1},
			Pro: PartitionLimits{Warm: 2, Max: 5}, Extra: PartitionLimits{Warm: 40, Max: 50}, StartupConcurrency: 1}, true},
		{"C=0", controllerDefaults(), 0, WorkerLimits{
			Normal: PartitionLimits{Active: true, Warm: 1, Max: 1}, Ultra: PartitionLimits{Active: true, Warm: 1, Max: 1},
			Pro: PartitionLimits{Warm: 2, Max: 5}, Extra: PartitionLimits{Warm: 40, Max: 50}, StartupConcurrency: 1}, true},
	} {
		got, tooSmall := ScaleLimits(test.base, test.capacity)
		if got != test.want || tooSmall != test.tooSmall {
			t.Errorf("%s：ScaleLimits = %+v tooSmall=%t\n期望 %+v tooSmall=%t", test.name, got, tooSmall, test.want, test.tooSmall)
		}
		if !test.tooSmall && got.PeakSum() != test.capacity-4 {
			t.Errorf("%s：峰值之和 %d，期望 %d", test.name, got.PeakSum(), test.capacity-4)
		}
	}
	if peak := controllerDefaults().PeakSum(); peak != 15 {
		t.Fatalf("默认配置的峰值之和 = %d", peak)
	}
	var none WorkerLimits
	if got, tooSmall := ScaleLimits(none, 48); got != none || tooSmall {
		t.Fatalf("没有在用分区时不变：%+v %t", got, tooSmall)
	}
}

// TestScaleLimitsProperties 随机的主控配置（固定种子，10000 组）：能缩放时峰值之和恰为 C − 4；MAX ≥ WARM ≥ 下限（普通 1，其余主控 WARM
// 大于 0 时 1）、MAX ≥ 1；不在用的分区不变；预热并发在 [1, 普通分区的 WARM]；太小时每个在用分区 MAX = 1、WARM 恰为下限
func TestScaleLimitsProperties(t *testing.T) {
	random := rand.New(rand.NewPCG(20260304, 3))
	partition := func(active bool, minWarm int) PartitionLimits {
		maximum := 1 + random.IntN(120)
		return PartitionLimits{Active: active, Max: maximum, Warm: minWarm + random.IntN(maximum-minWarm+1)}
	}
	for round := range 10000 {
		base := WorkerLimits{
			Normal: partition(true, 1), Ultra: partition(true, 0), Pro: partition(random.IntN(2) == 0, 0),
			Extra: partition(random.IntN(2) == 0, 0),
		}
		base.StartupConcurrency = 1 + random.IntN(base.Normal.Warm)
		capacity := random.IntN(600)
		got, tooSmall := ScaleLimits(base, capacity)
		baseParts, gotParts := base.partitions(), got.partitions()
		active := 0
		for index := range baseParts {
			if baseParts[index].Active {
				active++
			}
		}
		if tooSmall != (capacity-4 < active) {
			t.Fatalf("第 %d 组：tooSmall=%t，C=%d，在用 %d 个", round, tooSmall, capacity, active)
		}
		if !tooSmall && got.PeakSum() != capacity-4 {
			t.Fatalf("第 %d 组：峰值之和 %d，期望 %d：%+v → %+v", round, got.PeakSum(), capacity-4, base, got)
		}
		for index := range baseParts {
			before, after := *baseParts[index], *gotParts[index]
			if !before.Active {
				if after != before {
					t.Fatalf("第 %d 组：不在用的分区 %d 被改了：%+v → %+v", round, index, before, after)
				}
				continue
			}
			floor := 0
			if index == 0 || before.Warm > 0 {
				floor = 1
			}
			// 太小时 WARM 恰为下限（普通 1，其余 min(1, 主控的 WARM)）
			if after.Max < 1 || after.Warm < floor || after.Warm > after.Max || (tooSmall && (after.Max != 1 || after.Warm != floor)) {
				t.Fatalf("第 %d 组：分区 %d %+v → %+v（C=%d）", round, index, before, after, capacity)
			}
		}
		if got.StartupConcurrency < 1 || got.StartupConcurrency > got.Normal.Warm || got.StartupConcurrency > base.StartupConcurrency {
			t.Fatalf("第 %d 组：预热并发 %d，普通分区 WARM %d", round, got.StartupConcurrency, got.Normal.Warm)
		}
	}
}

// TestScaleLimitsHugeInputs 大得离谱的输入：容量超过 MaxFormulaCapacity 时按 MaxFormulaCapacity（峰值之和 65532，与直接给上限相同）；
// 主控的 MAX 与 WARM 很大时比例照旧（与缩小了同样倍数的配置结果相同），不溢出、不长时间循环
func TestScaleLimitsHugeInputs(t *testing.T) {
	atCap, tooSmall := ScaleLimits(controllerDefaults(), MaxFormulaCapacity)
	if tooSmall || atCap.PeakSum() != MaxFormulaCapacity-4 {
		t.Fatalf("容量为上限时峰值之和 %d，期望 %d", atCap.PeakSum(), MaxFormulaCapacity-4)
	}
	for _, capacity := range []int{MaxFormulaCapacity + 1, math.MaxInt32, math.MaxInt} {
		if got, tooSmall := ScaleLimits(controllerDefaults(), capacity); got != atCap || tooSmall {
			t.Fatalf("C=%d 应按上限缩放：%+v，期望 %+v", capacity, got, atCap)
		}
	}
	// 每个数乘以 factor：MAX 与 WARM 的比例不变，结果的在用分区与预热并发与原来的配置相同
	const factor = math.MaxInt / 64
	for _, base := range []WorkerLimits{controllerDefaults(), func() WorkerLimits {
		limits := controllerDefaults()
		limits.Pro.Active, limits.Extra = true, PartitionLimits{Active: true, Warm: 0, Max: 3}
		return limits
	}()} {
		huge := base
		for _, partition := range huge.partitions() {
			partition.Warm, partition.Max = partition.Warm*factor, partition.Max*factor
		}
		for _, capacity := range []int{6, 48, 94, MaxFormulaCapacity, math.MaxInt} {
			want, wantSmall := ScaleLimits(base, capacity)
			got, gotSmall := ScaleLimits(huge, capacity)
			for index, partition := range got.partitions() {
				if wantPartition := want.partitions()[index]; partition.Active && *partition != *wantPartition {
					t.Fatalf("C=%d 分区 %d：%+v，期望 %+v", capacity, index, *partition, *wantPartition)
				}
			}
			if got.StartupConcurrency != want.StartupConcurrency || gotSmall != wantSmall {
				t.Fatalf("C=%d：预热并发 %d tooSmall=%t，期望 %d %t", capacity, got.StartupConcurrency, gotSmall, want.StartupConcurrency, wantSmall)
			}
		}
	}
	// MAX 超过 maxScaleWeight 时各分区一起右移（原值之和超出 uint64），比例不变：math.MaxInt、math.MaxInt、math.MaxInt/8 按 8:8:1
	// 分 44，20.7、20.7、2.6 取整后余下的 2 个给小数部分大的普通分区与 Ultra；WARM 按原值的比例（1、0、≈0 → 下限 1）
	huge := controllerDefaults()
	huge.Normal, huge.Ultra = PartitionLimits{Active: true, Warm: math.MaxInt, Max: math.MaxInt}, PartitionLimits{Active: true, Max: math.MaxInt}
	huge.Pro = PartitionLimits{Active: true, Warm: 1, Max: math.MaxInt / 8}
	want := huge
	want.Normal, want.Ultra, want.Pro = PartitionLimits{Active: true, Warm: 21, Max: 21}, PartitionLimits{Active: true, Max: 21},
		PartitionLimits{Active: true, Warm: 1, Max: 2}
	if got, tooSmall := ScaleLimits(huge, 48); got != want || tooSmall {
		t.Fatalf("MAX 为 math.MaxInt：%+v，期望 %+v", got, want)
	}
	// 只有一个分区超过 maxScaleWeight 时比例也不变：4:1 分 44 为 35.2、8.8 → 35、9；普通分区 WARM/MAX = 1/4 → round(8.75) = 9
	huge = controllerDefaults()
	huge.Normal, huge.Ultra = PartitionLimits{Active: true, Warm: math.MaxInt / 4, Max: math.MaxInt}, PartitionLimits{Active: true, Warm: 1, Max: math.MaxInt / 4}
	want = huge
	want.Normal, want.Ultra = PartitionLimits{Active: true, Warm: 9, Max: 35}, PartitionLimits{Active: true, Warm: 1, Max: 9}
	if got, tooSmall := ScaleLimits(huge, 48); got != want || tooSmall {
		t.Fatalf("MAX 为 math.MaxInt 与 math.MaxInt/4：%+v，期望 %+v", got, want)
	}
	// WARM 大于 MAX（主控的校验不允许，这里按任何输入）：按 MAX 算，WARM' = MAX'；WARM 大到 math.MaxInt 也不溢出、不 panic
	for _, warm := range []int{4, 1000, math.MaxInt} {
		huge = controllerDefaults()
		huge.Normal, huge.Ultra = PartitionLimits{Active: true, Warm: warm, Max: 1}, PartitionLimits{Active: true, Warm: warm, Max: 3}
		want = huge
		want.Normal, want.Ultra = PartitionLimits{Active: true, Warm: 11, Max: 11}, PartitionLimits{Active: true, Warm: 33, Max: 33}
		if got, tooSmall := ScaleLimits(huge, 48); got != want || tooSmall {
			t.Fatalf("WARM=%d 大于 MAX：%+v，期望 %+v", warm, got, want)
		}
	}
}
