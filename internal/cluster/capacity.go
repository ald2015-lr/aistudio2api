package cluster

import (
	"math"
	"math/bits"
	"sort"
)

// 节点容量（C3）：每台节点的浏览器数上限 C 与各号池 Worker 上限按比例缩放到峰值总和 C − 4（docs/cluster.md 第 7 节）

// capacityMemFraction 为容量公式里可用于浏览器的内存比例；capacityHeadroom 为缩放时留给峰值之外的浏览器数（预热、换号等）
const (
	capacityMemFraction = 0.85
	capacityHeadroom    = 4
)

// MaxFormulaCapacity 为容量 C 的上限（远大于任何真实机器）：Capacity 的结果与 ScaleLimits 收到的容量都不超过它。节点报来的核数
// 与内存（D53 按可能被攻破的节点对待）再大，算出的 C 也有界，缩放不会溢出或长时间循环
const MaxFormulaCapacity = 1 << 16

// maxScaleWeight 为缩放时一个分区的权重（主控的 MAX）不用缩小的上限：四个分区之和不超过 math.MaxInt。任何一个在用分区的 MAX
// 超过它时，各分区的权重一起右移 scaleWeightShift 位（比例不变，只丢掉低位），乘以 T 用 128 位，不会溢出
const (
	maxScaleWeight   = math.MaxInt / 4
	scaleWeightShift = 2
)

// HostFacts 为算容量用的机器信息：CPU 核数与内存总量（GB）
type HostFacts struct {
	CPUs       int
	MemTotalGB float64
}

// CapacityParams 为容量公式的参数（主控的 CLUSTER_BROWSERS_PER_CORE、CLUSTER_BROWSER_MEM_GB、CLUSTER_MEM_RESERVE_GB）
type CapacityParams struct {
	PerCore      int
	PerBrowserGB float64
	ReserveGB    float64
}

// Capacity 返回节点的浏览器数上限 C = min(核数 × PerCore, ⌊(内存GB × 0.85 − ReserveGB) ÷ PerBrowserGB⌋)，在 [0, MaxFormulaCapacity]
// 之内。参数不是正数（PerBrowserGB ≤ 0、NaN 等）时为 0；核数或内存大得离谱（含 +Inf）时为 MaxFormulaCapacity
func Capacity(host HostFacts, params CapacityParams) int {
	if host.CPUs <= 0 || params.PerCore <= 0 || !(params.PerBrowserGB > 0) || math.IsInf(params.PerBrowserGB, 0) {
		return 0
	}
	byMemory := (host.MemTotalGB*capacityMemFraction - params.ReserveGB) / params.PerBrowserGB
	if !(byMemory > 0) {
		return 0
	}
	// 加一点余量再取整：0.9 这类小数的浮点误差不让整数结果少 1
	memoryLimit := math.Floor(byMemory + 1e-9)
	cpuLimit := float64(host.CPUs) * float64(params.PerCore)
	return int(max(0, min(cpuLimit, memoryLimit, MaxFormulaCapacity)))
}

// PartitionLimits 为一个 Worker 分区的常驻数（WARM）与峰值（MAX）；Active 为这个分区在用（普通与 Ultra 总在用，Pro 为 PRO_POOL、
// 补充池为 EXTRA_POOL）
type PartitionLimits struct {
	Active bool
	Warm   int
	Max    int
}

// WorkerLimits 为各分区的 Worker 上限与预热并发（WARM_STARTUP_CONCURRENCY）
type WorkerLimits struct {
	Normal             PartitionLimits
	Ultra              PartitionLimits
	Pro                PartitionLimits
	Extra              PartitionLimits
	StartupConcurrency int
}

// partitions 按普通、Ultra、Pro、补充池的顺序返回各分区的指针（缩放时平局按这个顺序）
func (limits *WorkerLimits) partitions() []*PartitionLimits {
	return []*PartitionLimits{&limits.Normal, &limits.Ultra, &limits.Pro, &limits.Extra}
}

// PeakSum 返回在用分区的峰值之和（节点上同时最多的浏览器数）
func (limits WorkerLimits) PeakSum() int {
	sum := 0
	for _, partition := range limits.partitions() {
		if partition.Active {
			sum += partition.Max
		}
	}
	return sum
}

// ScaleLimits 把主控的 Worker 上限按比例缩放到峰值总和 T = capacity − 4（D34），第二个返回值为容量太小（T 小于在用分区数）：
//   - 容量太小：每个在用分区 MAX = 1，普通分区 WARM = 1，其余在用分区 WARM = min(1, 主控的 WARM)；
//   - 否则：MAX'ᵢ 按 MAXᵢ·T/S 分配（S 为在用分区的 MAX 之和）：先取整数部分，余下的按小数部分从大到小各加 1（平局按普通、Ultra、Pro、
//     补充池），再把 0 补成 1，补出来的多余部分从最大的（大于 1 的）MAX' 里减回（平局先减补充池、Pro、Ultra、普通），总和恰为 T；
//   - WARM'ᵢ = clamp(round(WARMᵢ·MAX'ᵢ/MAXᵢ), 下限, MAX'ᵢ)，下限：普通分区为 1，其余在主控的 WARM 大于 0 时为 1、否则为 0；
//   - 不在用的分区保持主控的值；WARM_STARTUP_CONCURRENCY' = clamp(主控的值, 1, 普通分区的 WARM')。
//
// capacity 大于 MaxFormulaCapacity 时按 MaxFormulaCapacity；任何一个在用分区的 MAX 大于 maxScaleWeight 时，各分区的 MAX 一起右移
// 2 位再算比例（四个之和才不超出 uint64）；WARM 的比例按原值算，WARM 大于 MAX 时按 MAX。乘积用 128 位，任何输入都不溢出、比例
// 都成立，循环次数不超过分区数。结果满足 MAX ≥ WARM ≥ 下限、在用分区 MAX ≥ 1，按主控配置的取值范围（MAX ≥ 1、普通 WARM ≥ 1）
// 能通过校验
func ScaleLimits(base WorkerLimits, capacity int) (WorkerLimits, bool) {
	scaled := base
	bases := base.partitions()
	outs := scaled.partitions()
	var active []int
	for index, partition := range bases {
		if partition.Active {
			active = append(active, index)
		}
	}
	if len(active) == 0 {
		return scaled, false
	}
	target := min(capacity, MaxFormulaCapacity) - capacityHeadroom
	warmFloor := func(index int) int {
		if index == 0 || bases[index].Warm > 0 {
			return 1
		}
		return 0
	}
	if target < len(active) {
		for _, index := range active {
			outs[index].Max = 1
			outs[index].Warm = min(1, warmFloor(index))
		}
		scaled.StartupConcurrency = clampInt(base.StartupConcurrency, 1, scaled.Normal.Warm)
		return scaled, true
	}

	var shift uint
	for _, index := range active {
		if bases[index].Max > maxScaleWeight {
			shift = scaleWeightShift
		}
	}
	weight := func(index int) uint64 { return nonNegative(bases[index].Max) >> shift }
	var sum uint64
	for _, index := range active {
		sum += weight(index)
	}
	type share struct {
		index     int
		remainder uint64
	}
	shares := make([]share, 0, len(active))
	assigned := 0
	for _, index := range active {
		quotient, remainder := uint64(target/len(active)), uint64(0)
		if sum > 0 {
			quotient, remainder = mulDiv(weight(index), uint64(target), sum)
		}
		outs[index].Max = int(quotient)
		assigned += int(quotient)
		shares = append(shares, share{index: index, remainder: remainder})
	}
	// 余下的按小数部分（余数）从大到小各加 1；平局保持分区顺序
	sort.SliceStable(shares, func(left, right int) bool { return shares[left].remainder > shares[right].remainder })
	for position := 0; assigned < target; position = (position + 1) % len(shares) {
		outs[shares[position].index].Max++
		assigned++
	}
	// 把 0 补成 1，多出来的从最大的（大于 1 的）减回；平局先减排在后面的分区
	for _, index := range active {
		if outs[index].Max < 1 {
			outs[index].Max = 1
			assigned++
		}
	}
	for assigned > target {
		largest := -1
		for _, index := range active {
			if outs[index].Max > 1 && (largest < 0 || outs[index].Max >= outs[largest].Max) {
				largest = index
			}
		}
		if largest < 0 {
			break
		}
		outs[largest].Max--
		assigned--
	}

	for _, index := range active {
		warm := outs[index].Max
		if baseMax := nonNegative(bases[index].Max); baseMax > 0 {
			// round(WARM·MAX'/MAX)：WARM 先夹到 MAX 以内（比例超过 1 的结果反正夹到 MAX'；不夹时商超出 64 位、Div64 会 panic），
			// 商不超过 MAX'
			quotient, remainder := mulDiv(min(nonNegative(bases[index].Warm), baseMax), uint64(outs[index].Max), baseMax)
			if remainder >= baseMax-remainder {
				quotient++
			}
			warm = int(quotient)
		}
		outs[index].Warm = clampInt(warm, warmFloor(index), outs[index].Max)
	}
	scaled.StartupConcurrency = clampInt(base.StartupConcurrency, 1, max(1, scaled.Normal.Warm))
	return scaled, false
}

// nonNegative 返回 value 的 uint64（负数按 0）
func nonNegative(value int) uint64 {
	return uint64(max(0, value))
}

// mulDiv 返回 a·b ÷ c 的商与余数，乘积用 128 位（调用方保证 a ≤ c、c > 0，商不超过 b）
func mulDiv(a, b, c uint64) (quotient, remainder uint64) {
	high, low := bits.Mul64(a, b)
	return bits.Div64(high, low, c)
}

// clampInt 把 value 限制在 [low, high]（high < low 时为 low）
func clampInt(value, low, high int) int {
	return max(low, min(value, high))
}
