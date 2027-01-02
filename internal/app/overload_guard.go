package app

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 模型过载（上游 503、协议错误码 14，识别见 aistudio/overload.go）的判定与刹车。
//
// 键为（租约账号的家分区，模型）：分区只有普通、Ultra 与 Pro（aistudio.AccountPool.PoolOf），补充池借来的账号记在它自己的家分区。
// 上游很可能按权益分配容量，同一模型在不同分区的过载程度可以不同，分开后 Free 账号的过载不会挡住 Ultra、Pro 本来能接的请求。
//
// 观测（只在功能开启时记）：
//   - 过载：每次首事件之前以码 14 失败的尝试（app 层），以及同账号重发之前被放弃的那几次（aistudio 层经 OverloadPolicy.ObserveResend，
//     最后一次由 app 层记，不重复）；成功：收到首个上游事件（upstreamResponded）。429、403、网络错误、超时、取消与其他 5xx 都不计入：
//     比例的含义是“请求到了模型那一层时被过载拒绝的概率”
//   - 每个观测带尝试的开始与结束时刻、账号与请求：样本按开始时刻进 10 秒桶（保留 sampleMaxAge），另按结束时刻计最近一个窗口的过载与成功，
//     并留最近 minSamples 个样本（账号、请求）与最近 20 次过载的耗时（估计下一次尝试要多久）
//
// 判定（每记一次过载检查一次，见 overloadKey.condition）：取整桶都开始于 now−maturity 之前的最近 window/bucket 个桶（即开始于约
// (now−maturity−window−bucket, now−maturity) 的尝试，不取包含 now−maturity 的那一桶），不足 minSamples 个时往前补整桶到够数（不早于
// sampleMaxAge，遇到连续 sampleGap 没有任何尝试开始即停），仍不够即不成立；成立要求同时满足：样本数 ≥ minSamples、过载 ≥ minOverloads、
// 过载比例 ≥ ratio、按结束时刻最近一个窗口里有过载且过载比例 ≥ ratio（刚出现的成功立即挡住）、最近 minSamples 个样本里的过载来自
// ≥ minAccounts 个账号与 ≥ minRequests 个请求、Wilson 下界（z=wilsonZ）≥ 下界（首次 lowerTrip，解除后 levelHold 内 lowerRetrip）。
//   - 按开始时刻取样并等 maturity：过载往往比成功的首事件回得快，进程刚启动、两项设置先关再开或流量突增时，按结束时刻计的窗口里先到的
//     几乎都是过载，会误判；只用整桶都开始于一分钟以前的尝试，它们的结果基本都已回来。代价是真过载要晚约一分钟成立。成功首事件比
//     maturity 还慢的那部分仍没回来，样本仍偏向过载：过载 1.5s 回、成功首事件中位 40s 这种极端耗时下，每分钟 5 个请求、p=0.75 每小时约 1%
//     误成立（首事件中位 20s 时约 0.1%，常规耗时 0），是已知边界（见 docs/development.md）
//   - 任何时候都要求 minSamples 个样本（含成功）：低流量的键（/ultra 每分钟约 5 个请求）在部分过载（p≈0.75）时，几次连续过载就能把
//     小样本的比例推过 0.9；Wilson 下界再挡住样本刚够数时的偶然波动。空窗口（进程启动、两项先关再开、ClearAll）同样适用
//   - ≥2 个账号与 ≥2 个请求：挡住固定账号的客户端反复重试同一个号、单个请求的换号链这类不代表模型整体的情况
//   - 解除不清空窗口：清空后低流量键要重新攒 minSamples 个样本（期间全部按旧规则失败）；保留时一次成功解除后，下一次过载按 lowerRetrip
//     立即再次成立并沿用上一段级别，翻倍不形同虚设
//   - 往前补遇到长空档即停（sampleGap）：一段过载之后客户端停了十几分钟、上游已经减轻，恢复调用后的第一次过载不能靠空档以前的旧样本
//     再次成立（最近 60 秒的检查在稀疏流量下只有一两次观测、挡不住）；空档以前的样本不再参与，要按恢复后的样本重新攒够数。先 15 分钟
//     p=0.95、再安静 11～20 分钟、再 p=0.5 的请求级模拟（各 200 次）：/ultra 型（每分钟 5 个请求）与 /pro 型（35 个）都是 0 次再次成立
//     （不看空档、只让空闲解除不保留级别时分别为 15～50 次与 9～29 次）。代价：每分钟 1 个请求时相邻两个请求隔 5 分钟以上的概率约 0.7%，
//     neon 型 1000 次模拟 p=0.99 成立中位 10.7 分钟不变、P90 16.4→16.7 分钟；暂停本身长于 sampleGap（OVERLOAD_PAUSE≥40s 升到第 3 级等，
//     默认 15s 最长 2 分钟不会）时暂停期间同样没有尝试，解除后要按解除后的样本重新攒够数才再次成立（levelHold 内级别照旧沿用）；只收紧时
//     过载中的键遇到这样的空档，下一次观测按样本不够退出
//
// 刹车（OVERLOAD_PAUSE>0，闸门见 probe_gate.go）：条件成立即暂停新请求 PAUSE·2^级别（级别 0～maxLevel），到期后的请求领票试探（同时最多
// probeConcurrency 个）：有成功即解除；一个过载时其余仍在途就先记下、不再发票，都过载、其余都没有过载证据就结束或认领后 probeHardCap 仍没有
// 结论时，这一轮有过载即翻倍、没有即解除不翻倍；试探这次发送上游接下后 probeAcceptGrace 内没有报过载即提前判定成功（observeAccepted），
// 之后在首个事件之前过载时撤回（retractAccepted）。到期后 idleRelease 没有请求即解除（级别清掉，之后再成立从第 0 级、按 lowerTrip 起算）；
// 任何成功立即解除。
// 只收紧（OVERLOAD_PAUSE=0、OVERLOAD_RETRY>0）：条件成立时键进入“过载中”（hot），不拒绝请求，只让请求过载后最多再换 OVERLOAD_RETRY 个账号；
// 之后任一观测后条件（下界 lowerRetrip）不成立即退出，idleRelease 内没有任何观测（客户端因持续失败停止调用等）也退出（之后再进入按 lowerTrip，
// 与刹车的空闲解除相同），不一直停在过载中。
// 两项都为 0 时整个功能关闭：不观测、不判定，与旧版逐字节一致。
//
// 入口（admit）：请求号池所含的分区（去掉该模型没有账号能生成的分区）全部在刹车中才拒绝或试探；进行中的请求遇到过载时按租约账号所在分区
// 与请求号池里最宽松分区的状态决定（见 decideAfterOverload 与 effectiveState）。
//
// 运行日志（logDurable，队列满也不丢）只在状态变化时写，同一键两行至少隔 logInterval：期间的变化只记最后状态与次数，到时由 sweep 补写
// 最后状态那一行（附合并了几次变化），日志不会停在旧状态；刹车每一段暂停的解除结论行不受限频、立即写出（积压的那一段的成立或延长行先补写
// 在它前面），每一段都有自己的结论行。进程内状态，不持久化

// overloadParams 为判定、刹车与日志的常量（见 defaultOverloadParams）；生产不做配置，测试可以整份替换为小值
type overloadParams struct {
	// window 为样本窗口与按结束时刻计数的宽度，bucket 为桶宽
	window time.Duration
	bucket time.Duration
	// maturity 为成熟延迟：只用开始于 now−maturity 之前的尝试
	maturity time.Duration
	// minSamples 为最少样本数（过载 + 成功），也是“最近 N 个样本”的 N
	minSamples int
	// sampleMaxAge 为样本不够数时往前补的最早时刻（按开始时刻的桶保留这么久）
	sampleMaxAge time.Duration
	// sampleGap 为往前补时遇到连续这么久没有任何尝试开始即停（更早的样本已陈旧）；不大于 0 时不看空档
	sampleGap time.Duration
	// minOverloads、minAccounts、minRequests 为过载次数、过载来自的不同账号数与不同请求数的下限
	minOverloads int
	minAccounts  int
	minRequests  int
	// ratio 为过载比例的下限
	ratio float64
	// wilsonZ 为 Wilson 下界的 z 值
	wilsonZ float64
	// lowerTrip 为首次成立的下界，lowerRetrip 为解除后 levelHold 内再次成立（以及过载中保持）的下界
	lowerTrip   float64
	lowerRetrip float64
	// levelHold 为解除后保留级别的时长
	levelHold time.Duration
	// maxLevel 为最高级别（最长暂停 PAUSE·2^maxLevel）
	maxLevel int
	// probeHardCap 为试探的兜底上限（自 max(暂停到期, 认领) 起），idleRelease 为到期后没有请求认领试探时解除的时长，
	// 也是只收紧时过载中的键没有任何观测即退出的时长
	probeHardCap time.Duration
	idleRelease  time.Duration
	// probeConcurrency 为暂停到期后同时在途的试探数上限（闸门的 maxProbes）；probeAcceptGrace 为试探提前判定成功的等待：上游接下这次发送
	// （HTTP 200）后这么久既没有报过载、也还没有首个事件即按成功出结论（见 overloadRun.acceptGrace），不大于 0 时不提前判定
	probeConcurrency int
	probeAcceptGrace time.Duration
	// holdMargin 为流式请求距 API 层扣住上限的余量（与 primaryStreamStartGrace 相同）
	holdMargin time.Duration
	// estimateDefault 为键没有过载耗时样本时估计的下一次尝试耗时
	estimateDefault time.Duration
	// retryHintExhausted、retryHintHot、retryHintProbing 为换号用尽仍过载、过载中与试探进行中的建议重试间隔
	retryHintExhausted time.Duration
	retryHintHot       time.Duration
	retryHintProbing   time.Duration
	// upstreamRetryCap 为上游 RetryDelay 参与建议重试时刻的上限
	upstreamRetryCap time.Duration
	// logInterval 为同一键两行运行日志的最小间隔
	logInterval time.Duration
	// keyIdleTTL 为没有观测的正常键的清理时长
	keyIdleTTL time.Duration
	// statusKeysMax 为状态接口最多列出的键数
	statusKeysMax int
}

// defaultOverloadParams 返回生产常量（取值理由见规格附录 B：5 次/分钟、p=0.75 持续一小时 1000 次模拟 0 次成立，neon 型 p≥0.95 全部成立）
func defaultOverloadParams() overloadParams {
	return overloadParams{
		window: time.Minute, bucket: 10 * time.Second, maturity: time.Minute,
		minSamples: 40, sampleMaxAge: 30 * time.Minute, sampleGap: 5 * time.Minute,
		minOverloads: 5, minAccounts: 2, minRequests: 2,
		ratio: 0.9, wilsonZ: 2.576, lowerTrip: 0.82, lowerRetrip: 0.75,
		levelHold: 10 * time.Minute, maxLevel: 3,
		probeHardCap: 30 * time.Second, idleRelease: 10 * time.Minute, probeConcurrency: 3, probeAcceptGrace: 5 * time.Second,
		holdMargin: primaryStreamStartGrace, estimateDefault: 10 * time.Second,
		retryHintExhausted: 5 * time.Second, retryHintHot: 15 * time.Second, retryHintProbing: 5 * time.Second,
		upstreamRetryCap: time.Minute, logInterval: 10 * time.Second,
		keyIdleTTL: 30 * time.Minute, statusKeysMax: 20,
	}
}

// overloadEstimateSamples 为估计尝试耗时用的最近过载次数
const overloadEstimateSamples = 20

// overloadSettingsOffWhy 为设置关闭时解除的原因
const overloadSettingsOffWhy = "设置关闭"

// wilsonLower 返回 total 次里 overloads 次过载的比例的 Wilson 下界（z 为置信水平对应的分位数）；total 为 0 时为 0
func wilsonLower(overloads, total int, z float64) float64 {
	if total <= 0 {
		return 0
	}
	n := float64(total)
	phat := float64(overloads) / n
	z2 := z * z
	center := phat + z2/(2*n)
	margin := z * math.Sqrt(phat*(1-phat)/n+z2/(4*n*n))
	return (center - margin) / (1 + z2/n)
}

// overloadKeyState 为键在请求路径上的状态（normal < hot < braking，越大越严）
type overloadKeyState uint8

const (
	// overloadNormal 为正常：照旧换号
	overloadNormal overloadKeyState = iota
	// overloadHot 为过载中（OVERLOAD_PAUSE=0 时条件成立）：只收紧换号
	overloadHot
	// overloadBraking 为刹车中（暂停、到期待试探或试探中）
	overloadBraking
)

// overloadOrigin 为成功观测的来源，决定解除的原因
type overloadOrigin uint8

const (
	// overloadOriginInflight 为不是试探的普通请求（暂停前已在路上的请求，或请求号池还有正常分区时放行、租到这个分区账号的请求）
	overloadOriginInflight overloadOrigin = iota
	// overloadOriginProbe 为试探请求在票所属分区的第一个证据
	overloadOriginProbe
	// overloadOriginProbeRetry 为试探请求的第一个过载已让暂停翻倍之后，按收紧规则再换的账号在票所属分区成功（级别照旧保留）
	overloadOriginProbeRetry
	// overloadOriginTrace 为排查请求或指定账号的请求（不受刹车拦截）
	overloadOriginTrace
)

// overloadReleaseWhy 返回成功解除的原因
func overloadReleaseWhy(origin overloadOrigin) string {
	switch origin {
	case overloadOriginProbe:
		return "试探成功"
	case overloadOriginProbeRetry:
		return "试探请求换号后成功"
	case overloadOriginTrace:
		return "排查请求成功"
	default:
		return "进行中的请求成功"
	}
}

// overloadSlot 为一个 10 秒桶：index 为桶序号（UnixNano / bucket），0 为空
type overloadSlot struct {
	index     int64
	overloads int
	successes int
}

// overloadSample 为一次观测：结束时刻、是否过载、账号与请求
type overloadSample struct {
	end      time.Time
	overload bool
	account  string
	request  string
}

// overloadKey 为一个（分区，模型）键的窗口与过载中状态，受 overloadGuard.mu 保护
type overloadKey struct {
	// starts 为按尝试开始时刻的桶环（保留 sampleMaxAge），ends 为按结束时刻的桶环（保留一个窗口）
	starts []overloadSlot
	ends   []overloadSlot
	// recent 为最近 minSamples 个样本的环，recentNext 为下一次写入的位置，recentCount 为已有个数
	recent      []overloadSample
	recentNext  int
	recentCount int
	// durations 为最近 overloadEstimateSamples 次过载的耗时
	durations     [overloadEstimateSamples]time.Duration
	durationNext  int
	durationCount int
	// lastSeen 为最近一次观测的时刻（清理用）
	lastSeen time.Time
	// hot 为过载中（只收紧），hotSince 为进入时刻，hotReleasedAt 为最近一次退出的时刻（levelHold 内再次进入用 lowerRetrip）
	hot           bool
	hotSince      time.Time
	hotReleasedAt time.Time
	// tripSample、tripUpstream 为最近一次由本键发起 Trip 时的样本摘要与上游信息，闸门通知里写进成立日志（写后清空）；
	// tripInherited 为沿用了上一段的级别
	tripSample    string
	tripUpstream  string
	tripInherited bool
	// accepted 为最近一次提前判定成功、闸门因它解除的试探票号（0 为没有），acceptedLevel 为那次解除时的级别，acceptedDeadline 为那一轮试探的
	// 兜底时刻（零值为不设）：那次发送随后在首个事件之前过载时按 acceptedLevel+1 撤回（见 retractAccepted）；任何一次真实的成功清掉它。
	// successes 为真实成功的次数（observeSuccess 与 confirmAccepted 递增，在它们调用闸门的 Succeeded 之前）：提前判定与撤回在闸门的锁内核对它，期间有真实的成功
	// （它的 Succeeded 可能还没轮到）时不记撤回用的记录、不撤回
	accepted         uint64
	acceptedLevel    int
	acceptedDeadline time.Time
	successes        uint64
}

// overloadBucketIndex 返回 at 所在的桶序号
func overloadBucketIndex(at time.Time, bucket time.Duration) int64 {
	return at.UnixNano() / int64(bucket)
}

// overloadRing 返回桶序号在长度为 size 的环里的位置
func overloadRing(index int64, size int) int {
	return int(((index % int64(size)) + int64(size)) % int64(size))
}

func newOverloadKey(params *overloadParams) *overloadKey {
	bucket := max(params.bucket, time.Millisecond)
	startSlots := int(params.sampleMaxAge/bucket) + 2
	endSlots := int(params.window/bucket) + 1
	return &overloadKey{
		starts: make([]overloadSlot, max(startSlots, 2)),
		ends:   make([]overloadSlot, max(endSlots, 2)),
		recent: make([]overloadSample, max(params.minSamples, 1)),
	}
}

// slotFor 返回桶环里 index 的桶：桶里是更早的序号时清空改用，是更晚的序号时（样本比环保留的还早）返回 nil
func slotFor(slots []overloadSlot, index int64) *overloadSlot {
	slot := &slots[overloadRing(index, len(slots))]
	switch {
	case slot.index == index:
	case slot.index < index:
		*slot = overloadSlot{index: index}
	default:
		return nil
	}
	return slot
}

// add 记一次观测：started 为尝试开始时刻，end 为结束时刻（观测时刻）
func (key *overloadKey) add(params *overloadParams, started time.Time, end time.Time, overload bool, account string, request string) {
	key.addSample(params, started, end, overload, false, account, request)
}

// addSample 同 add；midOutput 为输出中途的过载（非流式交出前扣住后丢弃，见 aistudio/reply_hold.go）：照常计入比例，不计入过载耗时的估计
// （estimate 给流式请求判断扣住响应头的时间够不够再试一次，输出中途的过载耗时是整段生成的时长，与它无关）
func (key *overloadKey) addSample(params *overloadParams, started time.Time, end time.Time, overload bool, midOutput bool, account string,
	request string,
) {
	bucket := max(params.bucket, time.Millisecond)
	for _, slot := range []*overloadSlot{slotFor(key.starts, overloadBucketIndex(started, bucket)), slotFor(key.ends, overloadBucketIndex(end, bucket))} {
		switch {
		case slot == nil:
		case overload:
			slot.overloads++
		default:
			slot.successes++
		}
	}
	key.recent[key.recentNext] = overloadSample{end: end, overload: overload, account: account, request: request}
	key.recentNext = (key.recentNext + 1) % len(key.recent)
	key.recentCount = min(key.recentCount+1, len(key.recent))
	if overload && !midOutput {
		key.durations[key.durationNext] = max(end.Sub(started), 0)
		key.durationNext = (key.durationNext + 1) % len(key.durations)
		key.durationCount = min(key.durationCount+1, len(key.durations))
	}
	key.lastSeen = end
}

// endCounts 返回按结束时刻最近一个窗口（含当前桶共 window/bucket 个桶）的过载与成功数
func (key *overloadKey) endCounts(params *overloadParams, now time.Time) (overloads int, successes int) {
	bucket := max(params.bucket, time.Millisecond)
	current := overloadBucketIndex(now, bucket)
	width := max(int64(params.window/bucket), 1)
	for index := range key.ends {
		slot := &key.ends[index]
		if slot.index > current-width && slot.index <= current {
			overloads += slot.overloads
			successes += slot.successes
		}
	}
	return overloads, successes
}

// startSample 返回判定用的样本：整桶都开始于 now−maturity 之前的最近 window/bucket 个桶（每次尝试至少已开始 maturity，最多再早一个桶宽），
// 不足 minSamples 个时往前补整桶（不早于 now−sampleMaxAge）。不取包含 now−maturity 的那一桶：它里面有开始于 now−maturity 之后（最多晚一个桶宽）
// 的尝试，成熟延迟实际只有 maturity−bucket，过载回得快、成功首事件慢时样本偏向过载。maturity 为 0（测试的小常量，不等成熟）时含当前桶。
// 从最近的桶往前数，遇到连续 sampleGap 的桶都没有尝试开始即停：空档以前的样本已陈旧（客户端停了一阵，上游可能早已恢复），不参与判定
func (key *overloadKey) startSample(params *overloadParams, now time.Time) (overloads int, total int) {
	bucket := max(params.bucket, time.Millisecond)
	hi := overloadBucketIndex(now, bucket)
	if params.maturity > 0 {
		hi = overloadBucketIndex(now.Add(-params.maturity), bucket) - 1
	}
	lo := hi - max(int64(params.window/bucket), 1)
	floor := overloadBucketIndex(now.Add(-params.sampleMaxAge), bucket)
	gap := int64(0)
	if params.sampleGap > 0 {
		gap = max(int64(params.sampleGap/bucket), 1)
	}
	empty := int64(0)
	for index := hi; index >= floor && (index > lo || total < params.minSamples); index-- {
		slot := &key.starts[overloadRing(index, len(key.starts))]
		if slot.index == index && slot.overloads+slot.successes > 0 {
			overloads += slot.overloads
			total += slot.overloads + slot.successes
			empty = 0
			continue
		}
		if empty++; gap > 0 && empty >= gap {
			break
		}
	}
	return overloads, total
}

// overloadSources 返回最近样本里的过载来自的不同账号数与不同请求数
func (key *overloadKey) overloadSources() (accounts int, requests int) {
	samples := key.recent[:key.recentCount]
	for index, sample := range samples {
		if !sample.overload {
			continue
		}
		newAccount, newRequest := true, true
		for _, earlier := range samples[:index] {
			if !earlier.overload {
				continue
			}
			newAccount = newAccount && earlier.account != sample.account
			newRequest = newRequest && earlier.request != sample.request
		}
		if newAccount {
			accounts++
		}
		if newRequest {
			requests++
		}
	}
	return accounts, requests
}

// overloadCondition 为一次判定的结果与依据（写进成立日志）
type overloadCondition struct {
	holds      bool
	samples    int
	overloads  int
	lowerBound float64
	accounts   int
	requests   int
}

// condition 按 now 判定（规则见文件开头），lower 为 Wilson 下界的门槛
func (key *overloadKey) condition(params *overloadParams, now time.Time, lower float64) overloadCondition {
	var result overloadCondition
	result.overloads, result.samples = key.startSample(params, now)
	if result.samples <= 0 || result.samples < params.minSamples {
		return result
	}
	recentOverloads, recentSuccesses := key.endCounts(params, now)
	if recentOverloads == 0 || float64(recentOverloads)/float64(recentOverloads+recentSuccesses) < params.ratio {
		return result
	}
	if result.overloads < params.minOverloads || float64(result.overloads)/float64(result.samples) < params.ratio {
		return result
	}
	result.accounts, result.requests = key.overloadSources()
	if result.accounts < params.minAccounts || result.requests < params.minRequests {
		return result
	}
	result.lowerBound = wilsonLower(result.overloads, result.samples, params.wilsonZ)
	result.holds = result.lowerBound >= lower
	return result
}

// estimate 返回最近过载尝试耗时的中位数；没有样本时为 estimateDefault
func (key *overloadKey) estimate(params *overloadParams) time.Duration {
	if key == nil || key.durationCount == 0 {
		return params.estimateDefault
	}
	values := slices.Clone(key.durations[:key.durationCount])
	slices.Sort(values)
	return values[len(values)/2]
}

// sampleText 返回成立日志里的样本摘要：样本数、过载与成功、下界、账号与请求数
func (result overloadCondition) sampleText() string {
	return fmt.Sprintf("样本=%d（过载 %d、成功 %d，下界 %.2f）| 账号=%d | 请求=%d",
		result.samples, result.overloads, result.samples-result.overloads, result.lowerBound, result.accounts, result.requests)
}

// overloadChange 为运行日志行对应的变化种类（合并计数用）
type overloadChange uint8

const (
	overloadChangeTrip overloadChange = iota + 1
	overloadChangeExtend
	overloadChangeRelease
)

// overloadLogLine 为一行运行日志：conclusion 为不受同键限频的行（见 limitLocked）：刹车一段暂停的解除结论行，以及撤回提前判定成功进入或
// 延长的暂停（闸门事件带 escalated，紧接着写“模型过载试探提前判定有误”，两行的先后与原因要对得上）
type overloadLogLine struct {
	level      string
	message    string
	change     overloadChange
	conclusion bool
}

// overloadLogBatch 为一次状态变化要写的运行日志：writes 为释放 mu 之后立即写出的行，due 为限频补写的最早时刻（零值为没有）
type overloadLogBatch struct {
	writes []overloadLogLine
	due    time.Time
}

// overloadLogState 为一个键的日志限频状态：lastAt 为上一次写出的时刻；pending 为限频期间最后的状态行，trips、extends、releases 为期间合并的变化
type overloadLogState struct {
	lastAt   time.Time
	pending  *overloadLogLine
	trips    int
	extends  int
	releases int
}

// overloadMinute 为一分钟的计数
type overloadMinute struct {
	minute     int64
	trips      int
	rejected   int
	fastFailed int
	exhausted  int
}

// overloadHourCounts 为最近一小时的计数：成立段数（含过载中）、刹车拒绝（以刹车拒绝的 503 结束的请求，与账本 overload_paused 同口径）、
// 快速失败与换号用尽仍过载
type overloadHourCounts struct {
	trips      int
	rejected   int
	fastFailed int
	exhausted  int
}

// overloadKeyStatus 为状态接口里的一个键：state 为 paused（暂停中，含到期待试探）、probing 或 hot
type overloadKeyStatus struct {
	partition aistudio.PoolScope
	model     string
	state     string
	since     time.Time
	until     time.Time
	level     int
	rejected  int
	probes    int
}

// overloadStatus 为状态接口的内部结构（两项设置都为 0 时不提供）
type overloadStatus struct {
	retry    int
	pause    time.Duration
	maxPause time.Duration
	keys     []overloadKeyStatus
	hour     overloadHourCounts
}

// overloadGuard 为模型过载的判定与刹车（规则见文件开头）。锁顺序：调用闸门的方法时不持有 mu（闸门的通知会再取 mu）；
// 先在 mu 内算条件，放锁后再 Trip（Trip 幂等）
type overloadGuard struct {
	lifecycle context.Context
	pool      *aistudio.AccountPool
	requests  *requestRegistry
	params    overloadParams
	// now、afterFunc 与 logf 只给测试替换：时钟、定时器（返回停止函数）与运行日志
	now       func() time.Time
	afterFunc func(time.Duration, func()) func() bool
	logf      func(level string, message string)

	// retry、pause 为 OVERLOAD_RETRY 与 OVERLOAD_PAUSE（热更新），enabled 为两者不全为 0；hotKeys 为过载中的键数（为 0 时请求路径不加锁）
	retry   atomic.Int64
	pause   atomic.Int64
	enabled atomic.Bool
	hotKeys atomic.Int64
	// settingsMu 串行化设置变化
	settingsMu sync.Mutex
	// clears 为 OVERLOAD_PAUSE 改为 0（闸门 ClearAll）的次数，在 ClearAll 之后递增：提前判定成功时记下它，撤回时不同即不撤回（刹车设置改过，
	// 那一段的级别已清掉，见 retractAccepted）
	clears atomic.Uint64

	gate *probeGate

	mu   sync.Mutex
	keys map[gateKey]*overloadKey
	logs map[gateKey]*overloadLogState
	hour [60]overloadMinute

	timerMu   sync.Mutex
	timerAt   time.Time
	timerStop func() bool
	timerGen  uint64
}

// newOverloadGuard 创建过载判定（两项设置都为 0，即关闭，启动时与保存设置后经 setSettings 应用）
func newOverloadGuard(lifecycle context.Context, pool *aistudio.AccountPool, requests *requestRegistry) *overloadGuard {
	guard := &overloadGuard{
		lifecycle: lifecycle, pool: pool, requests: requests, params: defaultOverloadParams(),
		keys: make(map[gateKey]*overloadKey), logs: make(map[gateKey]*overloadLogState),
	}
	guard.gate = newProbeGate("模型过载刹车", guard.gateParams, guard.clock, guard.onGateEvents)
	return guard
}

// overloadGuard 返回生成服务的模型过载判定；测试直接构造的 trackedService 在第一次使用时建立（零值设置，即关闭）
func (service *trackedService) overloadGuard() *overloadGuard {
	service.overloadOnce.Do(func() {
		if service.overload == nil {
			service.overload = newOverloadGuard(service.lifecycle, service.pool, service.requests)
		}
	})
	return service.overload
}

// setOverloadSettings 应用 OVERLOAD_RETRY 与 OVERLOAD_PAUSE（启动时与服务配置页保存后，立即生效），返回设置是否变化与随之解除的暂停数
func (service *trackedService) setOverloadSettings(retry int, pause time.Duration) (changed bool, released int) {
	return service.overloadGuard().setSettings(retry, pause)
}

func (guard *overloadGuard) clock() time.Time {
	if guard.now != nil {
		return guard.now()
	}
	return time.Now()
}

func (guard *overloadGuard) retryValue() int {
	return int(guard.retry.Load())
}

func (guard *overloadGuard) pauseValue() time.Duration {
	return time.Duration(guard.pause.Load())
}

// gateParams 为闸门的参数：起始暂停为 OVERLOAD_PAUSE（每次读取，热更新）
func (guard *overloadGuard) gateParams() gateParams {
	return gateParams{
		base: guard.pauseValue(), maxLevel: guard.params.maxLevel, hardCap: guard.params.probeHardCap,
		levelHold: guard.params.levelHold, idleRelease: guard.params.idleRelease, probeRetry: guard.params.retryHintProbing,
		maxProbes: guard.params.probeConcurrency,
	}
}

// probeAcceptWhy 返回试探提前判定成功的解除原因
func (guard *overloadGuard) probeAcceptWhy() string {
	return "试探提前判定成功（上游已接下，" + gateSpanText(guard.params.probeAcceptGrace) + "内没有报过载）"
}

// successCount 返回键的真实成功次数（见 overloadKey.successes；没有键时为 0）：提前判定计时开始时记下，提前判定时核对
func (guard *overloadGuard) successCount(gk gateKey) uint64 {
	if guard == nil {
		return 0
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	if key := guard.keys[gk]; key != nil {
		return key.successes
	}
	return 0
}

// observeAccepted 记试探提前判定成功（上游接下这次发送后 probeAcceptGrace 内既没有报过载、也还没有首个事件，见 overloadRun.accepted）：
// 票仍有效时闸门解除（级别保留），与解除一起（在闸门的锁内）把这次发送的成功计入样本（结束时刻为现在；收到首个事件时不再重复记，见
// confirmAccepted），并在计时开始以来（base 为那时的 successCount）没有真实的成功时记下撤回用的记录；返回解除时的 clears（撤回时核对）与
// 是否解除了。票已作废（这一段已由别的结论解除或重新暂停）时什么都不记，返回假
func (guard *overloadGuard) observeAccepted(account string, request string, started time.Time, ticket *gateTicket, base uint64) (uint64, bool) {
	if guard == nil || !guard.enabled.Load() || ticket == nil {
		return 0, false
	}
	// 先读 clears：读到之后才 ClearAll 的，撤回时次数不同；ClearAll 在读之前的，票已作废
	clears := guard.clears.Load()
	_, _, ok := guard.gate.ProbeAccepted(ticket, guard.probeAcceptWhy(), func(level int, deadline time.Time) {
		now := guard.clock()
		guard.mu.Lock()
		key := guard.keyLocked(ticket.key, now)
		key.add(&guard.params, started, now, false, account, request)
		if key.successes == base {
			key.accepted, key.acceptedLevel, key.acceptedDeadline = ticket.id, level, deadline
		}
		guard.mu.Unlock()
	})
	return clears, ok
}

// confirmAccepted 记提前判定成功的那次发送收到首个上游事件（或被非流式交出前扣住）：样本已在提前判定时记过，不再记；这是一次真实的成功，
// 与 observeSuccess 一样清掉撤回用的记录（不论是不是这张票的：同一键更新的提前判定也不再撤回）、递增 successes（撤回在闸门里的核对看得到），
// 再按试探成功让闸门处理（这期间又成立的暂停随之解除）
func (guard *overloadGuard) confirmAccepted(ticket *gateTicket) {
	if guard == nil || !guard.enabled.Load() || ticket == nil {
		return
	}
	guard.mu.Lock()
	if key := guard.keys[ticket.key]; key != nil {
		key.accepted = 0
		key.successes++
	}
	guard.mu.Unlock()
	guard.gate.Succeeded(ticket.key, overloadReleaseWhy(overloadOriginProbe))
}

// retractAccepted 撤回一次提前判定成功：那次发送随后在首个事件之前以过载结束，或它没有收到首个事件就以别的错误结束、本请求之后在票所属
// 分区的第一个过载（after 为那次发送上游接下到这次过载的时长；clears 为提前判定时 observeAccepted 返回的）。刹车设置没有改过（clears 相同）、
// 记录仍在（之后没有真实的成功、没有更新的提前判定）且没过那一轮试探的兜底时刻时，按解除时的级别 +1 暂停（键正常时进入新的一段，已因窗口
// 再次成立、级别更低时升上去，见 probeGate.Escalate；在闸门的锁内再核对一次期间没有真实的成功、刹车设置没有改过），一轮只有这一张票时与
// 它没有提前判定、按试探失败翻倍的结果相同（多张票时的不同见 docs/development.md 的“刹车”）；否则不处理。写一行运行日志（logDurable），
// 返回处理的说法与是否暂停了
func (guard *overloadGuard) retractAccepted(ticket *gateTicket, request string, after time.Duration, clears uint64) (string, bool) {
	if guard == nil || !guard.enabled.Load() || ticket == nil {
		return "", false
	}
	now := guard.clock()
	outcome, level, base := "", 0, uint64(0)
	guard.mu.Lock()
	key := guard.keys[ticket.key]
	switch {
	case guard.clears.Load() != clears:
		outcome = "不处理（刹车设置改过）"
	case key == nil || key.accepted != ticket.id:
		outcome = "不处理（之后已有请求成功）"
	case !key.acceptedDeadline.IsZero() && !now.Before(key.acceptedDeadline):
		outcome = "不处理（已过兜底时刻）"
	default:
		level, base = min(key.acceptedLevel+1, guard.params.maxLevel), key.successes
	}
	if key != nil && key.accepted == ticket.id {
		key.accepted = 0
	}
	guard.mu.Unlock()
	paused := false
	if outcome == "" {
		why := fmt.Sprintf("试探提前判定有误（上游接下后 %s 报过载）", overloadSpan(after))
		// 在闸门里核对（与暂停不可分）：期间有真实的成功、或刹车设置改过（两次保存都落在上面的核对与这里之间）时不暂停
		still := func() bool {
			guard.mu.Lock()
			defer guard.mu.Unlock()
			key := guard.keys[ticket.key]
			return key != nil && key.successes == base && guard.clears.Load() == clears
		}
		switch guard.gate.Escalate(ticket.key, level, why, still) {
		case gateEscalateTripped:
			outcome, paused = fmt.Sprintf("重新暂停（级别 %d）", level), true
		case gateEscalateRaised:
			outcome, paused = fmt.Sprintf("暂停升到级别 %d", level), true
		case gateEscalateAlready:
			outcome = fmt.Sprintf("不处理（已在级别 %d 或以上）", level)
		case gateEscalateSuperseded:
			outcome = "不处理（之后已有请求成功）"
			if guard.clears.Load() != clears {
				outcome = "不处理（刹车设置改过）"
			}
		default:
			outcome = "不处理（设置关闭）"
		}
	}
	guard.emitLog("WARN", fmt.Sprintf("模型过载试探提前判定有误 | %s | 接下后=%s | 处理=%s | 请求=%s",
		keyText(ticket.key), overloadSpan(after), outcome, request))
	return outcome, paused
}

// overloadModelKey 返回键里的模型：目录模型 ID（去掉 models/、小写）
func overloadModelKey(model string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(model), "models/"))
}

// overloadPartitionOrder 为分区的固定顺序
var overloadPartitionOrder = [...]aistudio.PoolScope{aistudio.PoolScopeNormal, aistudio.PoolScopeUltra, aistudio.PoolScopePro}

// overloadPartitions 返回请求号池包含的分区（普通、Ultra、Pro 的顺序）
func overloadPartitions(scope aistudio.PoolScope) []aistudio.PoolScope {
	partitions := make([]aistudio.PoolScope, 0, len(overloadPartitionOrder))
	for _, partition := range overloadPartitionOrder {
		if scope.Contains(partition) {
			partitions = append(partitions, partition)
		}
	}
	return partitions
}

// overloadPartitionOf 把账号的分区规范为普通、Ultra 或 Pro（不认识的取值按普通）
func overloadPartitionOf(partition aistudio.PoolScope) aistudio.PoolScope {
	if partition.IsPartition() {
		return partition
	}
	return aistudio.PoolScopeNormal
}

// overloadPartitionLabel 返回日志里的分区名
func overloadPartitionLabel(partition aistudio.PoolScope) string {
	switch partition {
	case aistudio.PoolScopeUltra:
		return "Ultra"
	case aistudio.PoolScopePro:
		return "Pro"
	default:
		return "普通"
	}
}

// overloadPoolLabel 返回日志里的请求号池：/pro、/ultra，其余为默认
func overloadPoolLabel(scope aistudio.PoolScope) string {
	switch scope {
	case aistudio.PoolScopePro:
		return "/pro"
	case aistudio.PoolScopeUltra:
		return "/ultra"
	default:
		return "默认"
	}
}

// overloadClockText 返回日志里的时刻（本地时间的时分秒）
func overloadClockText(at time.Time) string {
	return at.Local().Format("15:04:05")
}

// overloadSpan 返回日志里的时长：一秒以上按秒取整，不到一秒按毫秒（测试的小常量）
func overloadSpan(span time.Duration) time.Duration {
	if span >= time.Second || span <= -time.Second {
		return span.Round(time.Second)
	}
	return span.Round(time.Millisecond)
}

// keyText 返回日志里的键：分区与模型
func keyText(key gateKey) string {
	return "分区=" + overloadPartitionLabel(key.partition) + " | 模型=" + key.model
}

// setSettings 应用两项设置（不校验范围：配置载入与管理页保存时校验，测试可以直接设小值），返回是否变化与随之解除的暂停数：
// OVERLOAD_PAUSE 改为 0 时立即解除全部暂停（级别清零）；OVERLOAD_PAUSE 改为非 0 时过载中（只收紧）的键退出；两项都为 0 时另清空全部窗口
// （再开启即从空窗口开始）。改为其他非 0 值时进行中的暂停不变，下一次按新值
func (guard *overloadGuard) setSettings(retry int, pause time.Duration) (changed bool, released int) {
	retry, pause = max(retry, 0), max(pause, 0)
	guard.settingsMu.Lock()
	defer guard.settingsMu.Unlock()
	oldRetry := int(guard.retry.Swap(int64(retry)))
	oldPause := time.Duration(guard.pause.Swap(int64(pause)))
	changed = oldRetry != retry || oldPause != pause
	enabled := retry > 0 || pause > 0
	guard.enabled.Store(enabled)
	if pause <= 0 {
		released = guard.gate.ClearAll(overloadSettingsOffWhy)
		// ClearAll 之后：之前的提前判定不再撤回（见 observeAccepted 读它的先后）
		guard.clears.Add(1)
	}
	switch {
	case !enabled:
		guard.clearHot(overloadSettingsOffWhy)
	case pause > 0:
		guard.clearHot("改为刹车（OVERLOAD_PAUSE>0）")
	}
	if !enabled {
		// 关闭前已在路上的观测可能又让某个键进入过载中：与清空一起在 mu 内把计数归零（进入过载中也在 mu 内计数）
		guard.mu.Lock()
		clear(guard.keys)
		guard.hotKeys.Store(0)
		guard.hour = [len(guard.hour)]overloadMinute{}
		guard.mu.Unlock()
	}
	return changed, released
}

// settingsLine 返回设置更新的运行日志（hot_config 在设置变化时写）；pauseCleared 为这次把 OVERLOAD_PAUSE 改成了 0，released 为随之解除的暂停数
func (guard *overloadGuard) settingsLine(retry int, pause time.Duration, pauseCleared bool, released int) string {
	line := fmt.Sprintf("模型过载快速失败设置已更新并立即生效 | OVERLOAD_RETRY=%d | OVERLOAD_PAUSE=%s", retry, pause)
	if pause > 0 {
		line += fmt.Sprintf("（最长 %s）", pause<<max(guard.params.maxLevel, 0))
	}
	if pauseCleared {
		line += fmt.Sprintf(" | 解除 %d 个暂停", released)
	}
	if retry <= 0 && pause <= 0 {
		line += " | 已关闭（与旧版相同）"
	}
	return line
}

// clearHot 让全部过载中的键退出（设置变化时），各写一行收紧解除
func (guard *overloadGuard) clearHot(why string) {
	if guard.hotKeys.Load() == 0 {
		return
	}
	now := guard.clock()
	var batch overloadLogBatch
	guard.mu.Lock()
	for gk, key := range guard.keys {
		if !key.hot {
			continue
		}
		guard.limitLocked(gk, now, guard.exitHotLocked(gk, key, now, why), &batch)
	}
	guard.mu.Unlock()
	guard.finishLines(batch, true)
}

// keyLocked 返回键的窗口，没有时建立（同时清理长时间没有观测的键）。调用方持有 mu
func (guard *overloadGuard) keyLocked(gk gateKey, now time.Time) *overloadKey {
	key := guard.keys[gk]
	if key == nil {
		guard.cleanupKeysLocked(now)
		key = newOverloadKey(&guard.params)
		guard.keys[gk] = key
	}
	return key
}

// cleanupKeysLocked 删除 keyIdleTTL 内没有观测、也不在过载中的键。调用方持有 mu
func (guard *overloadGuard) cleanupKeysLocked(now time.Time) {
	for gk, key := range guard.keys {
		if !key.hot && now.Sub(key.lastSeen) >= guard.params.keyIdleTTL {
			delete(guard.keys, gk)
		}
	}
}

// observeOverload 记一次过载（partition 为租约账号的家分区，started 为尝试开始时刻，rpc 为上游错误，写成立日志用），并检查条件：
// 刹车开启（OVERLOAD_PAUSE>0）且键不在刹车中时条件成立即 Trip（解除后 levelHold 内沿用上一段级别、下界用 lowerRetrip）；
// 只收紧（OVERLOAD_PAUSE=0）时更新过载中状态
func (guard *overloadGuard) observeOverload(partition aistudio.PoolScope, model string, account string, request string,
	started time.Time, rpc *aistudio.RPCError,
) {
	guard.observeOverloadFrom(partition, model, account, request, started, rpc, false)
}

// observeOverloadFrom 同 observeOverload；midOutput 为输出中途的过载（只计入比例，不计入过载耗时的估计，见 overloadKey.addSample）
func (guard *overloadGuard) observeOverloadFrom(partition aistudio.PoolScope, model string, account string, request string,
	started time.Time, rpc *aistudio.RPCError, midOutput bool,
) {
	if guard == nil || !guard.enabled.Load() {
		return
	}
	gk := gateKey{partition: overloadPartitionOf(partition), model: overloadModelKey(model)}
	pausing := guard.pauseValue() > 0
	// 刹车中的键只记样本（读状态在取 mu 之前：调用闸门的方法时不持有 mu）
	checkTrip := pausing && guard.gate.State(gk) == gateNormal
	now := guard.clock()
	params := &guard.params
	var batch overloadLogBatch
	guard.mu.Lock()
	key := guard.keyLocked(gk, now)
	// 过载中、却已闲置 idleRelease 的键先按闲置退出（之前的状态已陈旧），再按这次观测重新判定
	hotChanged := guard.expireHotLocked(gk, key, now, &batch)
	key.addSample(params, started, now, true, midOutput, account, request)
	var result overloadCondition
	if checkTrip {
		// 先按较宽的下界算一次：多数观测到这里就不成立，不必再读闸门的解除记录
		result = key.condition(params, now, params.lowerRetrip)
	} else if !pausing && guard.updateHotLocked(gk, key, now, true, &batch) {
		hotChanged = true
	}
	guard.mu.Unlock()
	if hotChanged {
		guard.finishLines(batch, true)
	}
	if !checkTrip || !result.holds {
		return
	}
	level0, inherited := 0, false
	if level, _, ok := guard.gate.LastRelease(gk); ok {
		level0, inherited = level, true
	} else if result.lowerBound < params.lowerTrip {
		return
	}
	guard.mu.Lock()
	key.tripSample, key.tripUpstream, key.tripInherited = result.sampleText(), overloadUpstreamText(rpc), inherited
	guard.mu.Unlock()
	if _, tripped := guard.gate.Trip(gk, level0); !tripped {
		// 别的观测已经先让它进入暂停（它的成立日志已写）：清掉这次的摘要，不留给以后
		guard.mu.Lock()
		key.tripSample, key.tripUpstream, key.tripInherited = "", "", false
		guard.mu.Unlock()
	}
}

// overloadUpstreamText 返回成立日志里的上游信息：文案变体与 RetryInfo
func overloadUpstreamText(rpc *aistudio.RPCError) string {
	variant, retryInfo := "", "无"
	if rpc != nil {
		variant = aistudio.ModelOverloadVariant(rpc)
		if rpc.RetryDelay > 0 {
			retryInfo = rpc.RetryDelay.String()
		}
	}
	if variant == "" {
		variant = "unknown"
	}
	return "上游=" + variant + "，RetryInfo=" + retryInfo
}

// observeSuccess 记一次成功（收到首个上游事件）：该键在刹车中即解除（原因按 origin）；过载中时复查条件
func (guard *overloadGuard) observeSuccess(partition aistudio.PoolScope, model string, account string, request string,
	started time.Time, origin overloadOrigin,
) {
	if guard == nil || !guard.enabled.Load() {
		return
	}
	gk := gateKey{partition: overloadPartitionOf(partition), model: overloadModelKey(model)}
	now := guard.clock()
	var batch overloadLogBatch
	guard.mu.Lock()
	key := guard.keyLocked(gk, now)
	hotChanged := guard.expireHotLocked(gk, key, now, &batch)
	key.add(&guard.params, started, now, false, account, request)
	// 真实的成功：之前的提前判定不再撤回（见 retractAccepted）；计数在调用闸门的 Succeeded 之前递增（见 overloadKey.successes）
	key.accepted = 0
	key.successes++
	if key.hot && guard.updateHotLocked(gk, key, now, false, &batch) {
		hotChanged = true
	}
	guard.mu.Unlock()
	if hotChanged {
		guard.finishLines(batch, true)
	}
	guard.gate.Succeeded(gk, overloadReleaseWhy(origin))
}

// updateHotLocked 按观测更新过载中状态（只在 OVERLOAD_PAUSE=0 时）：不在过载中时由过载观测触发判定（首次 lowerTrip，退出后 levelHold 内
// lowerRetrip），过载中时任一观测后按 lowerRetrip 复查、不成立即退出；状态变化时把日志行交给同键限频（batch）并返回真。进入过载中时
// 另为闲置退出排定 sweep（idleRelease 内没有任何观测即退出，见 expireHotLocked）。调用方持有 mu
func (guard *overloadGuard) updateHotLocked(gk gateKey, key *overloadKey, now time.Time, overload bool, batch *overloadLogBatch) bool {
	params := &guard.params
	if key.hot {
		if key.condition(params, now, params.lowerRetrip).holds {
			return false
		}
		guard.limitLocked(gk, now, guard.exitHotLocked(gk, key, now, ""), batch)
		return true
	}
	if !overload || guard.retryValue() <= 0 {
		return false
	}
	lower := params.lowerTrip
	if !key.hotReleasedAt.IsZero() && now.Sub(key.hotReleasedAt) < params.levelHold {
		lower = params.lowerRetrip
	}
	result := key.condition(params, now, lower)
	if !result.holds {
		return false
	}
	key.hot, key.hotSince = true, now
	guard.hotKeys.Add(1)
	guard.minuteLocked(now).trips++
	guard.limitLocked(gk, now, overloadLogLine{level: "WARN", change: overloadChangeTrip, message: fmt.Sprintf(
		"模型过载比例高，收紧换号 | %s | %s | 过载后最多再换 %d 个账号", keyText(gk), result.sampleText(), guard.retryValue())}, batch)
	if params.idleRelease > 0 {
		batch.due = earliestTime(batch.due, now.Add(params.idleRelease))
	}
	return true
}

// hotIdleLocked 判断过载中的键已闲置：idleRelease 内没有任何观测（过载或成功）。只收紧时没有暂停到期这样的时刻，状态只在观测时复查，
// 客户端因持续失败停止调用后会一直停在过载中：闲置即退出，与刹车“到期后 idleRelease 没有请求即解除”对称。调用方持有 mu
func (guard *overloadGuard) hotIdleLocked(key *overloadKey, now time.Time) bool {
	idle := guard.params.idleRelease
	return key != nil && key.hot && idle > 0 && !now.Before(key.lastSeen.Add(idle))
}

// expireHotLocked 让闲置的过载中键退出（收紧解除行交给同键限频，原因为闲置），返回是否退出了：sweep 到时做，请求路径读状态、记观测时
// 也先做（不依赖定时器准时）。退出时刻按闲置满 idleRelease 的那一刻记（共收紧算到那时），不按发现的时刻；不保留 levelHold 内再次进入的
// 宽下界（与刹车的到期后空闲解除清掉级别相同：这段时间没有任何观测，之后再进入按 lowerTrip）。调用方持有 mu
func (guard *overloadGuard) expireHotLocked(gk gateKey, key *overloadKey, now time.Time, batch *overloadLogBatch) bool {
	if !guard.hotIdleLocked(key, now) {
		return false
	}
	idle := guard.params.idleRelease
	exitAt := key.lastSeen.Add(idle)
	if exitAt.Before(key.hotSince) || exitAt.After(now) {
		exitAt = now
	}
	guard.limitLocked(gk, now, guard.exitHotLocked(gk, key, exitAt, gateSpanText(idle)+"没有过载或成功的尝试"), batch)
	key.hotReleasedAt = time.Time{}
	return true
}

// exitHotLocked 让键在 at 退出过载中，返回收紧解除的日志行（why 不为空时写原因）；记下退出时刻，levelHold 内再次进入按 lowerRetrip。调用方持有 mu
func (guard *overloadGuard) exitHotLocked(gk gateKey, key *overloadKey, at time.Time, why string) overloadLogLine {
	held := overloadSpan(at.Sub(key.hotSince))
	key.hot, key.hotSince, key.hotReleasedAt = false, time.Time{}, at
	guard.hotKeys.Add(-1)
	message := fmt.Sprintf("模型过载收紧解除 | %s | 共收紧=%s", keyText(gk), held)
	if why != "" {
		message += " | 原因=" + why
	}
	return overloadLogLine{level: "INFO", change: overloadChangeRelease, message: message}
}

// keyState 返回键在请求路径上的状态
func (guard *overloadGuard) keyState(partition aistudio.PoolScope, model string) overloadKeyState {
	if guard == nil || !guard.enabled.Load() {
		return overloadNormal
	}
	gk := gateKey{partition: overloadPartitionOf(partition), model: overloadModelKey(model)}
	if guard.gate.State(gk) != gateNormal {
		return overloadBraking
	}
	if guard.hotKeys.Load() > 0 && guard.pauseValue() <= 0 {
		now := guard.clock()
		var batch overloadLogBatch
		guard.mu.Lock()
		key := guard.keys[gk]
		expired := guard.expireHotLocked(gk, key, now, &batch)
		hot := key != nil && key.hot
		guard.mu.Unlock()
		if expired {
			guard.finishLines(batch, true)
		}
		if hot {
			return overloadHot
		}
	}
	return overloadNormal
}

// effectiveState 返回进行中的请求遇到过载时按哪种状态决定：租约账号所在分区的状态与请求号池里最宽松分区的状态取较宽松的一个
// （normal < hot < braking）。租约分区不在刹车中按旧规则；请求号池还有正常的分区（例如 /pro 借来的 Free 号所在分区在刹车中）同样按旧规则，
// 不让一个分区的刹车截停本可由别的分区服务的请求
func (guard *overloadGuard) effectiveState(partitions []aistudio.PoolScope, lease aistudio.PoolScope, model string) overloadKeyState {
	state := guard.keyState(lease, model)
	if state == overloadNormal || len(partitions) == 0 {
		return state
	}
	loosest := overloadBraking
	for _, partition := range partitions {
		loosest = min(loosest, guard.keyState(partition, model))
		if loosest == overloadNormal {
			break
		}
	}
	return min(state, loosest)
}

// estimate 返回键最近过载尝试耗时的中位数（流式请求判断扣住上限的剩余时间够不够再试一次）
func (guard *overloadGuard) estimate(partition aistudio.PoolScope, model string) time.Duration {
	gk := gateKey{partition: overloadPartitionOf(partition), model: overloadModelKey(model)}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	return guard.keys[gk].estimate(&guard.params)
}

// retryAt 返回请求以模型过载结束时的建议重试时刻（partitions 为本请求号池能用到的分区，partition 为租约账号的家分区），以及它是否为刹车给出的
// 恢复时刻（braking：重试也会被刹车拒绝；按 MODEL_FALLBACKS 改用的目标模型以过载结束时只有这样的时刻参与 Retry-After，见
// aistudio.ModelOverloadedError.Braking）：
//   - 刹车拒绝：各分区的恢复时刻中最早的（暂停到期；试探中为 now+retryHintProbing），与入口判断相同
//   - 快速失败与换号用尽仍过载：重试也会被刹车拒绝时（按 effectiveState，租约分区与号池里其余分区都在刹车中）同样按各分区最早的恢复时刻，
//     不让客户端几秒后重试又被拒绝（换号用尽时刹车中的情形：响应头已写出、按原规则换号的流，或 OVERLOAD_RETRY=0 时的进行中请求与试探）；
//     快速失败时租约分区在过载中为 now+retryHintHot；其余为 now+retryHintExhausted
//   - bypass（排查与指定账号的请求）：重试不受刹车拦截，不看刹车与过载中，为 now+retryHintExhausted
//
// 上游给了 RetryDelay 时取较晚者（RetryDelay 不超过 upstreamRetryCap）
func (guard *overloadGuard) retryAt(kind aistudio.ModelOverloadKind, partitions []aistudio.PoolScope, partition aistudio.PoolScope,
	model string, rpc *aistudio.RPCError, bypass bool,
) (time.Time, bool) {
	now := guard.clock()
	params := &guard.params
	partition, model = overloadPartitionOf(partition), overloadModelKey(model)
	if len(partitions) == 0 {
		partitions = []aistudio.PoolScope{partition}
	}
	var at time.Time
	braking := false
	switch {
	case bypass:
	case kind == aistudio.ModelOverloadKindPaused:
		at = guard.brakingRetryAt(partitions, model)
		braking = !at.IsZero()
	default:
		switch guard.effectiveState(partitions, partition, model) {
		case overloadBraking:
			at = guard.brakingRetryAt(partitions, model)
			braking = !at.IsZero()
		case overloadHot:
			if kind == aistudio.ModelOverloadKindFastFail {
				at = now.Add(params.retryHintHot)
			}
		}
	}
	if at.IsZero() {
		at = now.Add(params.retryHintExhausted)
	}
	if rpc != nil && rpc.RetryDelay > 0 {
		if upstream := now.Add(min(rpc.RetryDelay, params.upstreamRetryCap)); upstream.After(at) {
			at = upstream
		}
	}
	return at, braking
}

// brakingRetryAt 返回各分区里刹车中的键最早的建议重试时刻（闸门的 RetryAt：暂停中为到期，试探中为 now+probeRetry，到期未认领为 now）；
// 都不在刹车中时为零值
func (guard *overloadGuard) brakingRetryAt(partitions []aistudio.PoolScope, model string) time.Time {
	var at time.Time
	for _, partition := range partitions {
		at = earliestTime(at, guard.gate.RetryAt(gateKey{partition: overloadPartitionOf(partition), model: model}))
	}
	return at
}

// noteEnd 记一个以模型过载结束的请求（最近一小时计数）：三种情形都在请求最终以它结束时记（generateForModel 的最终出口，刹车拒绝与账本的
// overload_paused 同口径）。改用其他模型时目标模型以过载结束（入口被刹车挡下、快速失败或换号用尽）的记为目标“不可用”，请求按源模型的错误
// 结束，都不算；一个请求最多记一次
func (guard *overloadGuard) noteEnd(kind aistudio.ModelOverloadKind) {
	if guard == nil || !guard.enabled.Load() {
		return
	}
	now := guard.clock()
	guard.mu.Lock()
	minute := guard.minuteLocked(now)
	switch kind {
	case aistudio.ModelOverloadKindPaused:
		minute.rejected++
	case aistudio.ModelOverloadKindFastFail:
		minute.fastFailed++
	case aistudio.ModelOverloadKindExhausted:
		minute.exhausted++
	}
	guard.mu.Unlock()
}

// minuteLocked 返回 now 所在分钟的计数（过期的先清空）。调用方持有 mu
func (guard *overloadGuard) minuteLocked(now time.Time) *overloadMinute {
	minute := now.Unix() / 60
	slot := &guard.hour[overloadRing(minute, len(guard.hour))]
	if slot.minute != minute {
		*slot = overloadMinute{minute: minute}
	}
	return slot
}

// hourCountsLocked 返回最近一小时（含当前分钟共 60 个分钟桶）的计数。调用方持有 mu
func (guard *overloadGuard) hourCountsLocked(now time.Time) overloadHourCounts {
	current := now.Unix() / 60
	var counts overloadHourCounts
	for index := range guard.hour {
		slot := &guard.hour[index]
		if slot.minute > current-int64(len(guard.hour)) && slot.minute <= current {
			counts.trips += slot.trips
			counts.rejected += slot.rejected
			counts.fastFailed += slot.fastFailed
			counts.exhausted += slot.exhausted
		}
	}
	return counts
}

// snapshot 返回状态接口的内部结构；两项设置都为 0 时 ok 为假（状态接口省略）
func (guard *overloadGuard) snapshot() (overloadStatus, bool) {
	if guard == nil || !guard.enabled.Load() {
		return overloadStatus{}, false
	}
	pause := guard.pauseValue()
	status := overloadStatus{retry: guard.retryValue(), pause: pause}
	if pause > 0 {
		status.maxPause = pause << max(guard.params.maxLevel, 0)
	}
	for _, entry := range guard.gate.Snapshot() {
		state := "paused"
		if entry.state == gateProbing {
			state = "probing"
		}
		status.keys = append(status.keys, overloadKeyStatus{partition: entry.key.partition, model: entry.key.model, state: state,
			since: entry.since, until: entry.until, level: entry.level, rejected: entry.rejected, probes: entry.probes})
	}
	now := guard.clock()
	guard.mu.Lock()
	if pause <= 0 {
		for gk, key := range guard.keys {
			// 只读：已闲置的过载中键不列出（sweep 马上会让它退出），与闸门快照不列已到解除时刻的键相同
			if key.hot && !guard.hotIdleLocked(key, now) {
				status.keys = append(status.keys, overloadKeyStatus{partition: gk.partition, model: gk.model, state: "hot", since: key.hotSince})
			}
		}
	}
	status.hour = guard.hourCountsLocked(now)
	guard.mu.Unlock()
	slices.SortFunc(status.keys, func(a, b overloadKeyStatus) int {
		return cmp.Or(a.since.Compare(b.since), cmp.Compare(a.partition, b.partition), cmp.Compare(a.model, b.model))
	})
	if limit := guard.params.statusKeysMax; limit > 0 && len(status.keys) > limit {
		status.keys = status.keys[:limit]
	}
	return status, true
}

// onGateEvents 接收闸门的状态变化：写运行日志（同键限频）、计数、通知管理页状态、为到时的解除排定 sweep
func (guard *overloadGuard) onGateEvents(events []gateEvent) {
	now := guard.clock()
	params := &guard.params
	var batch overloadLogBatch
	guard.mu.Lock()
	for _, event := range events {
		switch event.kind {
		case gateTripped:
			guard.minuteLocked(now).trips++
			batch.due = earliestTime(batch.due, event.until.Add(params.idleRelease))
		case gateProbeClaimed:
			deadline := event.until
			if event.at.After(deadline) {
				deadline = event.at
			}
			batch.due = earliestTime(batch.due, deadline.Add(params.probeHardCap))
		case gateProbeFailed:
			batch.due = earliestTime(batch.due, event.until.Add(params.idleRelease))
		}
		if line, ok := guard.gateEventLineLocked(event); ok {
			guard.limitLocked(event.key, now, line, &batch)
		}
	}
	guard.mu.Unlock()
	guard.finishLines(batch, true)
}

// gateEventLineLocked 返回闸门事件对应的运行日志行（领到试探票不写运行日志，写在请求时间线里）。调用方持有 mu
func (guard *overloadGuard) gateEventLineLocked(event gateEvent) (overloadLogLine, bool) {
	pause := overloadSpan(event.until.Sub(event.at))
	switch event.kind {
	case gateTripped:
		sample, upstream, inherited := "", "", false
		if key := guard.keys[event.key]; key != nil {
			sample, upstream, inherited = key.tripSample, key.tripUpstream, key.tripInherited
			key.tripSample, key.tripUpstream, key.tripInherited = "", "", false
		}
		if event.why != "" {
			// 撤回提前判定成功进入的暂停（见 retractAccepted）：写撤回的缘由，不写样本、上游与沿用
			sample, upstream, inherited = event.why, "", false
		}
		levelNote := ""
		if inherited {
			levelNote = fmt.Sprintf("，%s内再次成立沿用", gateSpanText(guard.params.levelHold))
		}
		message := "模型过载，暂停新请求 | " + keyText(event.key)
		if sample != "" {
			message += " | " + sample
		}
		message += fmt.Sprintf(" | 级别=%d（暂停 %s%s）| 恢复=%s", event.level, pause, levelNote, overloadClockText(event.until))
		if upstream != "" {
			message += " | " + upstream
		}
		return overloadLogLine{level: "WARN", change: overloadChangeTrip, message: message, conclusion: event.escalated}, true
	case gateProbeFailed:
		message := fmt.Sprintf("模型过载试探失败，暂停延长 | %s | 级别=%d（暂停 %s）| 恢复=%s | 本段已拒绝=%d | 试探=%d",
			keyText(event.key), event.level, pause, overloadClockText(event.until), event.rejected, event.probes)
		if event.why != "" {
			// 多张票时按失败翻倍的缘由（兜底上限、其余票没有结论），或撤回提前判定成功（见 retractAccepted）；单张票的普通失败没有这一项
			message += " | 原因=" + event.why
		}
		return overloadLogLine{level: "WARN", change: overloadChangeExtend, message: message, conclusion: event.escalated}, true
	case gateReleased:
		probes := fmt.Sprintf("%d 次", event.probes)
		if event.failed > 0 {
			// 多张票同时在途：最后一轮（上次进入或重新暂停以后）已过载的票没有让暂停翻倍（其余票有成功）；试探次数是整段的
			probes += fmt.Sprintf("（最后一轮 %d 次过载）", event.failed)
		}
		message := fmt.Sprintf("模型过载暂停解除 | %s | 原因=%s | 共暂停=%s | 试探=%s | 拒绝=%d 个请求 | 级别=%d",
			keyText(event.key), event.why, overloadSpan(event.at.Sub(event.since)), probes, event.rejected, event.level)
		// 设置关闭与到期后空闲解除不保留级别，不写沿用
		if event.level > 0 && event.levelKept {
			message += fmt.Sprintf("（%s内再次成立沿用）", gateSpanText(guard.params.levelHold))
		}
		return overloadLogLine{level: "INFO", change: overloadChangeRelease, message: message, conclusion: true}, true
	}
	return overloadLogLine{}, false
}

// limitLocked 按同键限频处理一行日志：要立即写出的行追加到 batch.writes，补写的时刻并入 batch.due。调用方持有 mu。
//   - 刹车一段暂停的解除结论行（conclusion）不受限频，立即写出：每一段暂停都有自己的结论行（原因、共暂停、试探数、拒绝数），高流量下反复
//     成立、解除时也不会只剩合并计数；限频期间积压的那一段的成立或延长行先补写在它前面（附合并说明），日志不会在解除之后又出现旧状态。
//     撤回提前判定成功的成立或延长行同样按 conclusion 处理（很少出现；提前判定的解除行刚写过，按限频它会推迟到误判行之后）
//   - 其他行（成立、延长、只收紧的收紧与收紧解除）距上一次写出已有 logInterval 且没有积压时立即写出，否则只记为最后状态并计数，
//     到时由 sweep 补写最后状态那一行
func (guard *overloadGuard) limitLocked(gk gateKey, now time.Time, line overloadLogLine, batch *overloadLogBatch) {
	state := guard.logs[gk]
	if state == nil {
		state = &overloadLogState{}
		guard.logs[gk] = state
	}
	if line.conclusion {
		if state.pending != nil {
			pending := *state.pending
			pending.message += guard.mergedText(state)
			batch.writes = append(batch.writes, pending)
			state.pending, state.trips, state.extends, state.releases = nil, 0, 0, 0
		}
		state.lastAt = now
		batch.writes = append(batch.writes, line)
		return
	}
	if state.pending == nil && (state.lastAt.IsZero() || !now.Before(state.lastAt.Add(guard.params.logInterval))) {
		state.lastAt = now
		batch.writes = append(batch.writes, line)
		return
	}
	state.pending = &line
	switch line.change {
	case overloadChangeTrip:
		state.trips++
	case overloadChangeExtend:
		state.extends++
	case overloadChangeRelease:
		state.releases++
	}
	batch.due = earliestTime(batch.due, state.lastAt.Add(guard.params.logInterval))
}

// mergedText 返回补写行末尾的合并说明
func (guard *overloadGuard) mergedText(state *overloadLogState) string {
	interval := guard.params.logInterval
	span := interval.String() + " "
	if interval >= time.Second && interval%time.Second == 0 {
		span = fmt.Sprintf("%d 秒", interval/time.Second)
	}
	return fmt.Sprintf(" | %s内合并 %d 次变化（成立 %d、延长 %d、解除 %d）",
		span, state.trips+state.extends+state.releases, state.trips, state.extends, state.releases)
}

// finishLines 在释放 mu 之后写出日志行、通知管理页状态（feed 为真时）并为补写与到时的处理排定 sweep
func (guard *overloadGuard) finishLines(batch overloadLogBatch, feed bool) {
	for _, line := range batch.writes {
		guard.emitLog(line.level, line.message)
	}
	if feed && guard.requests != nil {
		guard.requests.noteAdminFeed(feedStatus)
	}
	guard.scheduleSweep(batch.due)
}

// emitLog 写一行运行日志（logDurable：很少出现又必须留下）
func (guard *overloadGuard) emitLog(level string, message string) {
	if guard.logf != nil {
		guard.logf(level, message)
		return
	}
	if guard.requests != nil {
		guard.requests.logDurable("service", level, message)
	}
}

// earliestTime 返回两者中较早的非零时刻
func earliestTime(current time.Time, at time.Time) time.Time {
	if at.IsZero() || !current.IsZero() && !at.Before(current) {
		return current
	}
	return at
}

// sweep 做闸门到时的解除、过载中闲置的退出、补写到时的限频日志、清理长时间没有观测的键，并为下一次排定定时器（测试直接调用）
func (guard *overloadGuard) sweep() {
	batch := overloadLogBatch{due: guard.gate.Sweep()}
	now := guard.clock()
	params := &guard.params
	interval := params.logInterval
	expired := false
	guard.mu.Lock()
	for gk, key := range guard.keys {
		switch {
		case !key.hot:
		case guard.expireHotLocked(gk, key, now, &batch):
			expired = true
		case params.idleRelease > 0:
			batch.due = earliestTime(batch.due, key.lastSeen.Add(params.idleRelease))
		}
	}
	for gk, state := range guard.logs {
		if state.pending != nil {
			if due := state.lastAt.Add(interval); now.Before(due) {
				batch.due = earliestTime(batch.due, due)
				continue
			}
			line := *state.pending
			line.message += guard.mergedText(state)
			batch.writes = append(batch.writes, line)
			state.pending, state.trips, state.extends, state.releases = nil, 0, 0, 0
			state.lastAt = now
			continue
		}
		if !now.Before(state.lastAt.Add(interval)) {
			delete(guard.logs, gk)
		}
	}
	guard.cleanupKeysLocked(now)
	guard.mu.Unlock()
	// 补写只是日志，不改状态；过载中的键闲置退出时另通知管理页状态
	guard.finishLines(batch, expired)
}

// scheduleSweep 排定在 at 做一次 sweep（零值不排定）；已有更早或同时的定时器时不变
func (guard *overloadGuard) scheduleSweep(at time.Time) {
	if at.IsZero() {
		return
	}
	guard.timerMu.Lock()
	defer guard.timerMu.Unlock()
	if guard.timerStop != nil && !guard.timerAt.After(at) {
		return
	}
	if guard.timerStop != nil {
		guard.timerStop()
	}
	after := guard.afterFunc
	if after == nil {
		after = func(delay time.Duration, run func()) func() bool { return time.AfterFunc(delay, run).Stop }
	}
	guard.timerGen++
	generation := guard.timerGen
	guard.timerAt = at
	guard.timerStop = after(max(at.Sub(guard.clock()), 0), func() { guard.onTimer(generation) })
}

// onTimer 为定时器回调：生成服务实例已结束时什么也不做
func (guard *overloadGuard) onTimer(generation uint64) {
	guard.timerMu.Lock()
	if guard.timerGen == generation {
		guard.timerStop, guard.timerAt = nil, time.Time{}
	}
	guard.timerMu.Unlock()
	if guard.lifecycle != nil && guard.lifecycle.Err() != nil {
		return
	}
	guard.sweep()
}

// overloadStopReason 为请求遇到过载后不再换号的原因
type overloadStopReason uint8

const (
	overloadStopNone overloadStopReason = iota
	// overloadStopBraking 为刹车中遇过载即停（OVERLOAD_RETRY>0）
	overloadStopBraking
	// overloadStopRetried 为试探或收紧中已再换了 OVERLOAD_RETRY 个账号
	overloadStopRetried
	// overloadStopHoldCap 为流式请求距 API 层扣住上限剩余的时间不够再试一次
	overloadStopHoldCap
)

// overloadStopText 返回不再换号的原因（写进快速失败的文案与请求时间线）
func overloadStopText(reason overloadStopReason, retry int, capRemaining time.Duration) string {
	switch reason {
	case overloadStopBraking:
		return "刹车中遇过载即停"
	case overloadStopRetried:
		return fmt.Sprintf("已再换 %d 个账号", retry)
	case overloadStopHoldCap:
		return fmt.Sprintf("距写出响应头只剩 %s、不够再试一次", max(capRemaining, 0).Round(time.Second))
	default:
		return ""
	}
}

// overloadDecisionInput 为请求遇到过载后的决定输入：retry 为 OVERLOAD_RETRY，effective 见 effectiveState，probe 为本请求是试探，
// tightened 为本请求已在收紧中，bypass 为排查或指定账号的请求，streaming 为流式请求且有扣住上限，committed 为响应头已经写出；
// after 为收紧后已再换的账号数，capRemaining 为距扣住上限的剩余，estimate 为估计的下一次尝试耗时，backoff 为这次换号的退避
type overloadDecisionInput struct {
	retry     int
	effective overloadKeyState
	probe     bool
	tightened bool
	bypass    bool
	streaming bool
	committed bool
	after     int
	// capRemaining、estimate、backoff 只在 streaming 时使用
	capRemaining time.Duration
	estimate     time.Duration
	backoff      time.Duration
}

// decideAfterOverload 决定请求遇到过载后是否不再换号（stop 与原因）、是否扣住响应头（pin）、是否按收紧规则计数（tighten，调用方把 after 加一）；
// 不停时交给原有规则（连续失败上限、每请求换号上限等照常生效，取更严的）：
//  1. 排查或指定账号的请求、响应头已写出的请求：原有规则（已是 200 流，截停只会变成流内错误）
//  2. 试探或已在收紧中：OVERLOAD_RETRY>0 且已再换够数即停；流式请求距扣住上限的剩余不够“估计耗时 + 退避 + 余量”即停；否则继续、扣住、收紧计数
//  3. 刹车中：OVERLOAD_RETRY>0 即停；流式请求剩余不够即停；否则原有规则并扣住（OVERLOAD_RETRY=0 为不收紧）
//  4. 过载中：同 2（进入收紧）
//  5. 正常：原有规则
func decideAfterOverload(in overloadDecisionInput, params overloadParams) (stop bool, reason overloadStopReason, pin bool, tighten bool) {
	if in.bypass || in.committed {
		return false, overloadStopNone, false, false
	}
	short := in.streaming && in.capRemaining < in.estimate+in.backoff+params.holdMargin
	tightening := func() (bool, overloadStopReason, bool, bool) {
		switch {
		case in.retry > 0 && in.after >= in.retry:
			return true, overloadStopRetried, false, false
		case short:
			return true, overloadStopHoldCap, false, false
		default:
			return false, overloadStopNone, true, in.retry > 0
		}
	}
	switch {
	case in.probe || in.tightened:
		return tightening()
	case in.effective == overloadBraking:
		switch {
		case in.retry > 0:
			return true, overloadStopBraking, false, false
		case short:
			return true, overloadStopHoldCap, false, false
		default:
			return false, overloadStopNone, true, false
		}
	case in.effective == overloadHot:
		return tightening()
	default:
		return false, overloadStopNone, false, false
	}
}

// admit 为请求入口判断（generateForModel 选号之前；目标模型的那次运行另判断一次）：功能关闭时返回 nil；bypass（排查请求、指定账号）只观测；
// 分区集合为请求号池所含的分区，闸门有刹车（或有键在过载中）且多于一个分区时去掉该模型没有账号能生成的分区（全都去掉时保留原集合）；
// 全部在刹车中时拒绝或领试探票（见 probeGate.AdmitAny）；OVERLOAD_PAUSE=0 时各分区都在过载中则放行并标记收紧
func (guard *overloadGuard) admit(scope aistudio.PoolScope, model string, requestID string, bypass bool) *overloadRun {
	if guard == nil || !guard.enabled.Load() {
		return nil
	}
	model = overloadModelKey(model)
	partitions := overloadPartitions(scope)
	if model == "" || len(partitions) == 0 {
		return nil
	}
	run := &overloadRun{guard: guard, model: model, scope: scope, partitions: partitions, requestID: requestID, bypass: bypass}
	if bypass {
		return run
	}
	if guard.gate.engaged.Load() {
		run.partitions, run.filtered = guard.servablePartitions(partitions, model), true
		keys := make([]gateKey, len(run.partitions))
		for index, partition := range run.partitions {
			keys[index] = gateKey{partition: partition, model: model}
		}
		decision := guard.gate.AdmitAny(keys)
		run.decision = decision
		switch {
		case decision.ticket != nil:
			run.ticket = decision.ticket
		case !decision.pass:
			// 最近一小时的刹车拒绝在请求最终以它结束时计（noteEnd）：改用其他模型时目标模型在这里被挡下的不算
			run.rejected = guard.rejectionError(scope, model, decision)
		}
		return run
	}
	if guard.hotKeys.Load() > 0 && guard.pauseValue() <= 0 && guard.retryValue() > 0 {
		run.partitions, run.filtered = guard.servablePartitions(partitions, model), true
		run.tightened = guard.allHot(run.partitions, model)
	}
	return run
}

// servablePartitions 去掉该模型没有账号能生成的分区（只在多于一个分区时查；全都去掉时保留原集合，与单分区不查的行为一致）
func (guard *overloadGuard) servablePartitions(partitions []aistudio.PoolScope, model string) []aistudio.PoolScope {
	if len(partitions) <= 1 || guard.pool == nil {
		return partitions
	}
	kept := make([]aistudio.PoolScope, 0, len(partitions))
	for _, partition := range partitions {
		if guard.pool.ModelGenerationServableIn(partition, model) {
			kept = append(kept, partition)
		}
	}
	if len(kept) == 0 {
		return partitions
	}
	return kept
}

// allHot 判断各分区都在过载中（已闲置的先按闲置退出，不算）
func (guard *overloadGuard) allHot(partitions []aistudio.PoolScope, model string) bool {
	now := guard.clock()
	var batch overloadLogBatch
	all, expired := len(partitions) > 0, false
	guard.mu.Lock()
	for _, partition := range partitions {
		gk := gateKey{partition: partition, model: model}
		key := guard.keys[gk]
		if guard.expireHotLocked(gk, key, now, &batch) {
			expired = true
		}
		if key == nil || !key.hot {
			all = false
		}
	}
	guard.mu.Unlock()
	if expired {
		guard.finishLines(batch, true)
	}
	return all
}

// rejectionError 返回刹车拒绝的错误（没有发往上游）：分区为最早可以恢复的分区，Until 为它的建议重试时刻
func (guard *overloadGuard) rejectionError(scope aistudio.PoolScope, model string, decision gateDecision) *aistudio.ModelOverloadedError {
	state := fmt.Sprintf("恢复 %s，级别 %d", overloadClockText(decision.until), decision.level)
	if decision.state == gateProbing {
		state = fmt.Sprintf("试探中，级别 %d", decision.level)
	}
	return &aistudio.ModelOverloadedError{
		Kind: aistudio.ModelOverloadKindPaused, Model: model, Pool: scope, Partition: decision.key.partition, Until: decision.until, Braking: true,
		Detail: fmt.Sprintf("号池=%s | 模型=%s | 分区=%s（%s）| 本段已拒绝=%d",
			overloadPoolLabel(scope), model, overloadPartitionLabel(decision.key.partition), state, decision.rejected),
	}
}
