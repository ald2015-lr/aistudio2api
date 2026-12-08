package requestdb

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// stackLimit 是堆叠趋势单独显示的维度取值数，其余合并为其他
const stackLimit = 8

// recentWindow 是当前吞吐的统计窗口
const recentWindow = 5 * time.Minute

// entry 是参与汇总的一条原始记录或一组同键汇总
type entry struct {
	time            int64
	model           string
	account         string
	channel         string
	protocol        string
	state           string
	status          int
	pool            string
	requests        int64
	inputTokens     int64
	reasoningTokens int64
	replyTokens     int64
	totalTokens     int64
	durationMS      int64
	firstEventMS    int64
	firstEvents     int64
	queueMS         int64
	// downgradeChecked 与 downgradeRejected 为经过降级判定、因降级被拒绝的请求数
	downgradeChecked  int64
	downgradeRejected int64
	// replies 为参与重复回复统计的请求数，duplicates 为其中与窗口内某次回复完全相同的请求数
	replies    int64
	duplicates int64
	duration   counts
	firstEvent counts
	lastTime   int64
}

// rowEntry 把一条用量记录转换为汇总条目，duplicate 表示回复与窗口内某次回复相同
func rowEntry(row *Row, duplicate bool) *entry {
	value := &entry{
		time: row.Time.UnixMilli(), model: row.Model, account: row.Account, channel: row.Channel, protocol: row.Protocol,
		state: row.State, status: row.Status, pool: row.Pool, requests: 1, inputTokens: row.InputTokens, reasoningTokens: row.ReasoningTokens,
		replyTokens: row.ReplyTokens, totalTokens: row.TotalTokens, durationMS: row.Duration.Milliseconds(),
		queueMS: row.Queue.Milliseconds(), duration: single(row.Duration.Milliseconds()), lastTime: row.Time.UnixMilli(),
	}
	if first := row.FirstEvent.Milliseconds(); first > 0 {
		value.firstEventMS, value.firstEvents, value.firstEvent = first, 1, single(first)
	}
	value.setQuality(row.Downgrade, row.countedReply(), duplicate)
	return value
}

// setQuality 按单条记录写入降级判定与重复回复计数
func (value *entry) setQuality(downgrade string, counted bool, duplicate bool) {
	value.downgradeChecked, value.downgradeRejected, value.replies, value.duplicates = 0, 0, 0, 0
	if downgrade != "" {
		value.downgradeChecked = 1
	}
	if downgrade == "rejected" {
		value.downgradeRejected = 1
	}
	if counted {
		value.replies = 1
		if duplicate {
			value.duplicates = 1
		}
	}
}

// clone 返回不与扫描缓冲共享分布的副本
func (value *entry) clone() *entry {
	copied := *value
	copied.duration, copied.firstEvent = slices.Clone(value.duration), slices.Clone(value.firstEvent)
	return &copied
}

// combine 把同一汇总键的另一条目累加到当前条目
func (value *entry) combine(other *entry) {
	value.requests += other.requests
	value.inputTokens += other.inputTokens
	value.reasoningTokens += other.reasoningTokens
	value.replyTokens += other.replyTokens
	value.totalTokens += other.totalTokens
	value.durationMS += other.durationMS
	value.firstEventMS += other.firstEventMS
	value.firstEvents += other.firstEvents
	value.queueMS += other.queueMS
	value.downgradeChecked += other.downgradeChecked
	value.downgradeRejected += other.downgradeRejected
	value.replies += other.replies
	value.duplicates += other.duplicates
	value.duration = mergeCounts(value.duration, other.duration)
	value.firstEvent = mergeCounts(value.firstEvent, other.firstEvent)
	value.lastTime = max(value.lastTime, other.lastTime)
}

// dimension 返回条目在指定维度上的取值
func (value *entry) dimension(name string) string {
	switch name {
	case "model":
		return value.model
	case "account":
		return value.account
	case "channel":
		return value.channel
	case "protocol":
		return value.protocol
	case "state":
		return value.state
	case "status":
		return strconv.Itoa(value.status)
	case "pool":
		return poolValue(value.pool)
	}
	return ""
}

// poolValue 把账本中的号池换成用量接口的取值：普通号池的请求保存为空，对外为 normal；经 /ultra、/pro 进入的请求保存为 ultra、pro，
// 原样对外（号池列是自由文本，新增号池不需要迁移）
func poolValue(stored string) string {
	if stored == "" {
		return api.UsagePoolNormal
	}
	return stored
}

// storedPool 把用量接口的号池筛选值换成账本中保存的取值：normal 为空，ultra、pro 原样
func storedPool(value string) string {
	if value == api.UsagePoolNormal {
		return ""
	}
	return value
}

// aggregate 累计一组条目；耗时与首个事件只统计成功请求，工具调用、输出上限与上游终止都计为成功；模型过载刹车拒绝（overload_paused）
// 计入失败，另单独计数
type aggregate struct {
	requests        int64
	succeeded       int64
	failed          int64
	canceled        int64
	overloadPaused  int64
	rateLimited     int64
	inputTokens     int64
	reasoningTokens int64
	replyTokens     int64
	totalTokens     int64
	durationMS      int64
	firstEventMS    int64
	firstEvents     int64
	queueMS         int64
	// 降级判定与重复回复计数覆盖全部结果：被降级拒绝的请求本身就是失败
	downgradeChecked  int64
	downgradeRejected int64
	replies           int64
	duplicates        int64
	duration          dense
	firstEvent        dense
	lastTime          int64
}

// add 累计一个条目
func (total *aggregate) add(value *entry) {
	total.requests += value.requests
	switch value.state {
	case "failed":
		total.failed += value.requests
	case "overload_paused":
		total.failed += value.requests
		total.overloadPaused += value.requests
	case "cancelled":
		total.canceled += value.requests
	default:
		total.succeeded += value.requests
		total.durationMS += value.durationMS
		total.firstEventMS += value.firstEventMS
		total.firstEvents += value.firstEvents
		total.duration.add(value.duration)
		total.firstEvent.add(value.firstEvent)
	}
	if value.status == 429 {
		total.rateLimited += value.requests
	}
	total.inputTokens += value.inputTokens
	total.reasoningTokens += value.reasoningTokens
	total.replyTokens += value.replyTokens
	total.totalTokens += value.totalTokens
	total.queueMS += value.queueMS
	total.downgradeChecked += value.downgradeChecked
	total.downgradeRejected += value.downgradeRejected
	total.replies += value.replies
	total.duplicates += value.duplicates
	total.lastTime = max(total.lastTime, value.lastTime)
}

// stats 生成公开的汇总结构
func (total *aggregate) stats() api.UsageStats {
	stats := api.UsageStats{
		Requests: total.requests, Succeeded: total.succeeded, Failed: total.failed, Canceled: total.canceled,
		OverloadPaused: total.overloadPaused, RateLimited: total.rateLimited, InputTokens: total.inputTokens, ReasoningTokens: total.reasoningTokens,
		ReplyTokens: total.replyTokens, TotalTokens: total.totalTokens,
		DowngradeChecked: total.downgradeChecked, DowngradeRejected: total.downgradeRejected,
		Replies: total.replies, DuplicateReplies: total.duplicates,
	}
	if total.succeeded > 0 {
		stats.Duration = latency(total.durationMS, total.succeeded, &total.duration)
	}
	if total.firstEvents > 0 {
		stats.FirstEvent = latency(total.firstEventMS, total.firstEvents, &total.firstEvent)
	}
	if total.requests > 0 {
		stats.QueueAvgMS = float64(total.queueMS) / float64(total.requests)
	}
	if total.lastTime > 0 {
		last := time.UnixMilli(total.lastTime).UTC()
		stats.LastAt = &last
	}
	return stats
}

// latency 由总和、数量与分布计算平均值与分位数
func latency(sum int64, count int64, distribution *dense) api.UsageLatency {
	values := distribution.quantiles(0.5, 0.95, 0.99)
	return api.UsageLatency{AvgMS: float64(sum) / float64(count), P50MS: values[0], P95MS: values[1], P99MS: values[2]}
}

// source 是统计段的读取来源
type source int

const (
	fromRequests source = iota
	fromHours
	fromDays
)

// table 返回来源的表名与时间列
func (from source) table() (string, string) {
	switch from {
	case fromHours:
		return "hours", "start"
	case fromDays:
		return "days", "start"
	}
	return "requests", "time"
}

// segment 是从同一来源读取的连续时间段
type segment struct {
	from   int64
	to     int64
	source source
}

// localDay 返回包含该时间的服务器本地日起止毫秒；夏令时跳过零点时以 time.Date 归一化后的时刻为界
func localDay(at int64) (int64, int64) {
	year, month, day := time.UnixMilli(at).In(time.Local).Date()
	midnight := func(offset int) int64 { return time.Date(year, month, day+offset, 0, 0, 0, 0, time.Local).UnixMilli() }
	if next := midnight(1); at >= next {
		return next, midnight(2)
	}
	return midnight(0), midnight(1)
}

// bucketStarts 返回覆盖 [from, to) 的对齐分桶起点；按天分桶按时区自然日对齐，其余按查询起点的时区偏移对齐
func bucketStarts(from, to time.Time, size time.Duration, location *time.Location) []int64 {
	var starts []int64
	if size >= 24*time.Hour {
		year, month, day := from.In(location).Date()
		for offset := 0; ; offset++ {
			start := time.Date(year, month, day+offset, 0, 0, 0, 0, location)
			if !start.Before(to) {
				return starts
			}
			starts = append(starts, start.UnixMilli())
		}
	}
	_, offset := from.In(location).Zone()
	step, shift := size.Milliseconds(), int64(offset)*1000
	for at := floorDiv(from.UnixMilli()+shift, step)*step - shift; at < to.UnixMilli(); at += step {
		starts = append(starts, at)
	}
	return starts
}

// bucketIndex 返回时间所在分桶的下标
func bucketIndex(starts []int64, at int64) int {
	return sort.Search(len(starts), func(index int) bool { return starts[index] > at }) - 1
}

// sameBucket 判断 [from, to) 是否落在单个分桶内，没有分桶时视为同一分桶
func sameBucket(starts []int64, from, to int64) bool {
	return starts == nil || bucketIndex(starts, from) == bucketIndex(starts, to-1)
}

// appendSegment 追加一段，与前一段同源且相接时合并
func appendSegment(segments []segment, part segment) []segment {
	if count := len(segments); count > 0 && segments[count-1].source == part.source && segments[count-1].to == part.from {
		segments[count-1].to = part.to
		return segments
	}
	return append(segments, part)
}

// plan 把 [from, to) 切成连续段：完整落在范围与单个分桶内的服务器本地日读取日汇总，其余部分按 planHours 切分
func plan(from, to int64, starts []int64) []segment {
	var segments []segment
	for start, end := localDay(from); start < to; start, end = localDay(end) {
		if start >= from && end <= to && sameBucket(starts, start, end) {
			segments = appendSegment(segments, segment{from: start, to: end, source: fromDays})
			continue
		}
		for _, part := range planHours(max(start, from), min(end, to), starts) {
			segments = appendSegment(segments, part)
		}
	}
	return segments
}

// planHours 把 [from, to) 切成连续段：完整落在范围与单个分桶内的整小时读取小时汇总，其余读取原始记录
func planHours(from, to int64, starts []int64) []segment {
	var segments []segment
	for hour := floorDiv(from, hourMS) * hourMS; hour < to; hour += hourMS {
		end, part := hour+hourMS, segment{from: max(hour, from), to: min(hour+hourMS, to)}
		if hour >= from && end <= to && sameBucket(starts, hour, end) {
			part.source = fromHours
		}
		segments = appendSegment(segments, part)
	}
	return segments
}

// filterSQL 返回维度筛选的 SQL 条件与参数，维度名同时是三张表的列名；号池筛选值 normal 对应保存的空值
func filterSQL(filters api.UsageFilters) (string, []any) {
	var clause strings.Builder
	var args []any
	for _, dimension := range api.UsageDimensions {
		values := filters[dimension]
		if len(values) == 0 {
			continue
		}
		clause.WriteString(" AND " + dimension + " IN (" + strings.TrimSuffix(strings.Repeat("?,", len(values)), ",") + ")")
		for _, value := range values {
			if dimension == "pool" {
				value = storedPool(value)
			}
			args = append(args, value)
		}
	}
	return clause.String(), args
}

// scan 读取一个时间段内符合筛选的条目；visit 收到的条目在返回后会被复用
func (store *Store) scan(ctx context.Context, part segment, filters api.UsageFilters, visit func(*entry)) error {
	clause, filterArgs := filterSQL(filters)
	args := append([]any{part.from, part.to}, filterArgs...)
	table, column := part.source.table()
	value := &entry{}
	if part.source != fromRequests {
		rows, err := store.db.QueryContext(ctx, `SELECT `+rollupKeyFields+`, `+rollupFields+`
 FROM `+table+` WHERE `+column+` >= ? AND `+column+` < ?`+clause, args...)
		if err != nil {
			return err
		}
		var durations, firstEvents []byte
		for rows.Next() {
			if err := rows.Scan(&value.time, &value.model, &value.account, &value.channel, &value.protocol, &value.state,
				&value.status, &value.pool, &value.requests, &value.inputTokens, &value.reasoningTokens, &value.replyTokens, &value.totalTokens,
				&value.durationMS, &value.firstEventMS, &value.firstEvents, &value.queueMS,
				&value.downgradeChecked, &value.downgradeRejected, &value.replies, &value.duplicates,
				&durations, &firstEvents, &value.lastTime); err != nil {
				return errors.Join(err, rows.Close())
			}
			if value.duration, err = decodeCounts(durations); err != nil {
				return errors.Join(err, rows.Close())
			}
			if value.firstEvent, err = decodeCounts(firstEvents); err != nil {
				return errors.Join(err, rows.Close())
			}
			visit(value)
		}
		return errors.Join(rows.Err(), rows.Close())
	}
	rows, err := store.db.QueryContext(ctx, `SELECT time, model, account, channel, protocol, state, status, pool,
 duration_ms, first_event_ms, queue_ms, input_tokens, reasoning_tokens, reply_tokens, total_tokens,
 downgrade, reply_hash, duplicate
 FROM requests WHERE time >= ? AND time < ?`+clause, args...)
	if err != nil {
		return err
	}
	var duration, firstEvent [1]bucketCount
	var downgrade, replyHash string
	var duplicate bool
	value.requests = 1
	for rows.Next() {
		if err := rows.Scan(&value.time, &value.model, &value.account, &value.channel, &value.protocol, &value.state, &value.status,
			&value.pool, &value.durationMS, &value.firstEventMS, &value.queueMS, &value.inputTokens, &value.reasoningTokens, &value.replyTokens,
			&value.totalTokens, &downgrade, &replyHash, &duplicate); err != nil {
			return errors.Join(err, rows.Close())
		}
		value.lastTime = value.time
		reply := Row{ReplyHash: replyHash, ReplyTokens: value.replyTokens}
		value.setQuality(downgrade, reply.countedReply(), duplicate)
		duration[0] = bucketCount{bucket: histogramBucket(value.durationMS), count: 1}
		value.duration, value.firstEvent, value.firstEvents = duration[:], nil, 0
		if value.firstEventMS > 0 {
			firstEvent[0] = bucketCount{bucket: histogramBucket(value.firstEventMS), count: 1}
			value.firstEvent, value.firstEvents = firstEvent[:], 1
		} else {
			value.firstEventMS = 0
		}
		visit(value)
	}
	return errors.Join(rows.Err(), rows.Close())
}

// usageDimensions 是报告分项包含的维度，比筛选维度多出 HTTP 状态码
var usageDimensions = append(slices.Clone(api.UsageDimensions), "status")

// Usage 返回时间范围内的汇总、上一周期、逐桶趋势、堆叠序列、分项与筛选候选
func (store *Store) Usage(ctx context.Context, query api.UsageQuery) (api.UsageReport, error) {
	location := query.Location
	if location == nil {
		location = time.UTC
	}
	now := time.Now()
	from, to := query.From.UnixMilli(), query.To.UnixMilli()
	starts := bucketStarts(query.From, query.To, query.Bucket, location)
	if query.PairsOf != nil {
		return store.usagePairs(ctx, query, plan(from, to, starts), now)
	}
	totals := &aggregate{}
	buckets := make([]*aggregate, len(starts))
	for index := range buckets {
		buckets[index] = &aggregate{}
	}
	groups := map[string]map[string]*aggregate{}
	for _, dimension := range usageDimensions {
		groups[dimension] = map[string]*aggregate{}
	}
	pairs := map[[2]string]*aggregate{}
	stack := map[string][][2]int64{}
	add := func(target map[string]*aggregate, key string, value *entry) {
		if target[key] == nil {
			target[key] = &aggregate{}
		}
		target[key].add(value)
	}
	visit := func(value *entry) {
		index := bucketIndex(starts, value.time)
		totals.add(value)
		buckets[index].add(value)
		for _, dimension := range usageDimensions {
			add(groups[dimension], value.dimension(dimension), value)
		}
		if !query.SkipPairs {
			addPair(pairs, value)
		}
		key := value.dimension(query.Stack)
		if stack[key] == nil {
			stack[key] = make([][2]int64, len(starts))
		}
		stack[key][index][0] += value.requests
		stack[key][index][1] += value.totalTokens
	}
	segments := plan(from, to, starts)
	for _, part := range segments {
		if err := store.scan(ctx, part, query.Filters, visit); err != nil {
			return api.UsageReport{}, err
		}
	}
	previous := &aggregate{}
	for _, part := range plan(from-(to-from), from, nil) {
		if err := store.scan(ctx, part, query.Filters, previous.add); err != nil {
			return api.UsageReport{}, err
		}
	}
	recent := &aggregate{}
	if err := store.scan(ctx, segment{from: now.Add(-recentWindow).UnixMilli(), to: now.UnixMilli() + 1}, query.Filters, recent.add); err != nil {
		return api.UsageReport{}, err
	}
	report := api.UsageReport{
		From: query.From.UTC(), To: query.To.UTC(), BucketSeconds: int64(query.Bucket / time.Second), GeneratedAt: now.UTC(),
		Totals: totals.stats(), Previous: previous.stats(), StackBy: query.Stack,
		Recent:  api.UsageRecent{Minutes: int(recentWindow / time.Minute), Requests: recent.requests, Tokens: recent.totalTokens},
		Buckets: make([]api.UsageBucket, len(starts)), Groups: map[string][]api.UsageGroup{}, Pairs: rankPairs(pairs),
	}
	for index, start := range starts {
		report.Buckets[index] = api.UsageBucket{At: time.UnixMilli(start).UTC(), UsageStats: buckets[index].stats()}
	}
	for _, dimension := range usageDimensions {
		report.Groups[dimension] = rankGroups(groups[dimension])
	}
	report.Series = stackSeries(report.Groups[query.Stack], stack, len(starts))
	var latest sql.NullInt64
	if err := store.db.QueryRowContext(ctx, `SELECT MAX(time) FROM requests`).Scan(&latest); err != nil {
		return api.UsageReport{}, err
	}
	if latest.Valid {
		at := time.UnixMilli(latest.Int64).UTC()
		report.LatestAt = &at
	}
	if clause, _ := filterSQL(query.Filters); clause != "" {
		options, err := store.options(ctx, segments)
		if err != nil {
			return api.UsageReport{}, err
		}
		report.Options = options
		return report, nil
	}
	report.Options = map[string][]string{}
	for _, dimension := range api.UsageDimensions {
		report.Options[dimension] = slices.Sorted(maps.Keys(groups[dimension]))
	}
	return report, nil
}

// addPair 把条目累加到它的账户与模型组合
func addPair(pairs map[[2]string]*aggregate, value *entry) {
	pair := [2]string{value.account, value.model}
	if pairs[pair] == nil {
		pairs[pair] = &aggregate{}
	}
	pairs[pair].add(value)
}

// rankPairs 按请求数降序、账户与模型升序排列组合明细；没有组合时为空数组
func rankPairs(pairs map[[2]string]*aggregate) []api.UsagePair {
	ranked := make([]api.UsagePair, 0, len(pairs))
	for pair, total := range pairs {
		ranked = append(ranked, api.UsagePair{Account: pair[0], Model: pair[1], UsageStats: total.stats()})
	}
	slices.SortFunc(ranked, func(a, b api.UsagePair) int {
		return cmp.Or(cmp.Compare(b.Requests, a.Requests), strings.Compare(a.Account, b.Account), strings.Compare(a.Model, b.Model))
	})
	return ranked
}

// usagePairs 只汇总排行中一行的组合明细（api.UsageQuery.PairsOf）：读取与主报告相同的时间段与筛选，SQL 另按这一行的取值收窄，
// 结果与同一查询的主报告里这一行的组合逐项相同；趋势、分项、上一周期、当前吞吐与筛选候选都不计算，报告里这些字段为空
func (store *Store) usagePairs(ctx context.Context, query api.UsageQuery, segments []segment, now time.Time) (api.UsageReport, error) {
	report := api.UsageReport{
		From: query.From.UTC(), To: query.To.UTC(), BucketSeconds: int64(query.Bucket / time.Second), GeneratedAt: now.UTC(),
		StackBy: query.Stack, Buckets: []api.UsageBucket{}, Series: []api.UsageSeries{}, Groups: map[string][]api.UsageGroup{},
		Pairs: []api.UsagePair{}, Options: map[string][]string{},
	}
	filters, ok := narrowFilters(query.Filters, query.PairsOf.Dimension, query.PairsOf.Key)
	if !ok {
		return report, nil
	}
	pairs := map[[2]string]*aggregate{}
	visit := func(value *entry) { addPair(pairs, value) }
	for _, part := range segments {
		if err := store.scan(ctx, part, filters, visit); err != nil {
			return api.UsageReport{}, err
		}
	}
	report.Pairs = rankPairs(pairs)
	return report, nil
}

// narrowFilters 在筛选上再限定一个维度只取 key（key 可以为空，即未分配；筛选值经查询参数读入时空值被忽略，这里直接写入）。
// 这个维度原本有筛选而不含 key 时，这一行不在主报告的范围内，返回 false
func narrowFilters(filters api.UsageFilters, dimension, key string) (api.UsageFilters, bool) {
	if values := filters[dimension]; len(values) > 0 && !slices.Contains(values, key) {
		return nil, false
	}
	narrowed := maps.Clone(filters)
	if narrowed == nil {
		narrowed = api.UsageFilters{}
	}
	narrowed[dimension] = []string{key}
	return narrowed, true
}

// rankGroups 按请求数降序、取值升序排列维度分项
func rankGroups(values map[string]*aggregate) []api.UsageGroup {
	groups := make([]api.UsageGroup, 0, len(values))
	for key, total := range values {
		groups = append(groups, api.UsageGroup{Key: key, UsageStats: total.stats()})
	}
	slices.SortFunc(groups, func(a, b api.UsageGroup) int {
		return cmp.Or(cmp.Compare(b.Requests, a.Requests), strings.Compare(a.Key, b.Key))
	})
	return groups
}

// stackSeries 取请求数最多的取值生成逐桶序列，其余取值合并为其他
func stackSeries(ranked []api.UsageGroup, values map[string][][2]int64, buckets int) []api.UsageSeries {
	series := []api.UsageSeries{}
	for index, group := range ranked {
		if index < stackLimit {
			series = append(series, api.UsageSeries{Key: group.Key, Requests: make([]int64, buckets), Tokens: make([]int64, buckets)})
		} else if index == stackLimit {
			series = append(series, api.UsageSeries{Other: true, Requests: make([]int64, buckets), Tokens: make([]int64, buckets)})
		}
		target := &series[len(series)-1]
		for bucket, value := range values[group.Key] {
			target.Requests[bucket] += value[0]
			target.Tokens[bucket] += value[1]
		}
	}
	return series
}

// options 返回各段内维度出现过的取值，带筛选的查询用它列出不受筛选影响的候选
func (store *Store) options(ctx context.Context, segments []segment) (map[string][]string, error) {
	seen := map[string]map[string]struct{}{}
	for _, dimension := range api.UsageDimensions {
		seen[dimension] = map[string]struct{}{}
	}
	values := make([]string, len(api.UsageDimensions))
	targets := make([]any, len(values))
	for index := range values {
		targets[index] = &values[index]
	}
	for _, part := range segments {
		table, column := part.source.table()
		rows, err := store.db.QueryContext(ctx, `SELECT DISTINCT `+strings.Join(api.UsageDimensions, ", ")+` FROM `+table+
			` WHERE `+column+` >= ? AND `+column+` < ?`, part.from, part.to)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			if err := rows.Scan(targets...); err != nil {
				return nil, errors.Join(err, rows.Close())
			}
			for index, dimension := range api.UsageDimensions {
				value := values[index]
				if dimension == "pool" {
					value = poolValue(value)
				}
				seen[dimension][value] = struct{}{}
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	options := map[string][]string{}
	for dimension, values := range seen {
		options[dimension] = slices.Sorted(maps.Keys(values))
	}
	return options, nil
}
