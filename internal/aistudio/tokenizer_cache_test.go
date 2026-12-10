package aistudio

import (
	"container/list"
	"encoding/json"
	"fmt"
	"hash/maphash"
	"math/rand/v2"
	"runtime"
	"strings"
	"sync"
	"testing"
	"unsafe"
)

// 本地 Token 数缓存（tokenizer_cache.go）的测试。只有精确性、阈值、EstimatedInputTokens 一致性、上下文规模与基准用真实 tokenizer；
// 其余用各自的实例和假分词函数，不碰全局缓存。改动全局缓存上限的测试用 t.Cleanup 复原

// tokenCacheSeed 是本文件随机测试的 PCG 种子（失败时与操作序号一起打印）
const tokenCacheSeed = 20261210

// resetForTest 在持锁时清空缓存并改上限（不重新赋值全局变量）
func (c *tokenCountCache) resetForTest(limit int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.limit = limit
	c.index = map[uint64]int32{}
	c.slots = nil
	c.head, c.tail = -1, -1
	for _, counter := range []interface{ Store(uint64) }{
		&c.hits, &c.misses, &c.hitBytes, &c.missBytes, &c.small, &c.smallBytes, &c.evictions,
	} {
		counter.Store(0)
	}
}

// tokenCacheChain 持锁返回从最近使用到最久未用的键序列，并检查链表与索引的不变式：
// 链长等于索引条目数，前后链接一致、tail 正确，slots 不超过上限，每个索引条目指向带这个键的记录、链上每条记录都在索引里
func tokenCacheChain(c *tokenCountCache) ([]uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.slots) > c.limit {
		return nil, fmt.Errorf("slots %d 超过上限 %d", len(c.slots), c.limit)
	}
	var keys []uint64
	previous := int32(-1)
	for slot := c.head; slot >= 0; slot = c.slots[slot].next {
		if len(keys) > len(c.slots) {
			return nil, fmt.Errorf("链表有环（已走 %d 条，slots 只有 %d 条）", len(keys), len(c.slots))
		}
		entry := c.slots[slot]
		if entry.prev != previous {
			return nil, fmt.Errorf("第 %d 条（slot %d）的 prev=%d，应为 %d", len(keys), slot, entry.prev, previous)
		}
		if index, ok := c.index[entry.key]; !ok || index != slot {
			return nil, fmt.Errorf("链上 slot %d 的键 %x 在索引里为 %d（存在 %v）", slot, entry.key, index, ok)
		}
		keys = append(keys, entry.key)
		previous = slot
	}
	if c.tail != previous {
		return nil, fmt.Errorf("tail=%d，链表最后一条为 %d", c.tail, previous)
	}
	if len(keys) != len(c.index) {
		return nil, fmt.Errorf("链长 %d 与索引条目数 %d 不同", len(keys), len(c.index))
	}
	for key, slot := range c.index {
		if slot < 0 || int(slot) >= len(c.slots) || c.slots[slot].key != key {
			return nil, fmt.Errorf("索引 %x 指向 slot %d，不带这个键", key, slot)
		}
	}
	return keys, nil
}

// tokenCacheText 生成 size 字节、以 label 开头的 ASCII 文本
func tokenCacheText(label string, size int) string {
	var builder strings.Builder
	builder.WriteString(label)
	for builder.Len() < size {
		builder.WriteString(" filler")
	}
	return builder.String()[:size]
}

// TestTokenCountCacheExact 缓存返回的 Token 数在冷、热和淘汰之后都等于直接分词（真实 tokenizer）：随机文本与 1023/1024/1025 字节、
// 中日韩文字、表情、空白串、控制字符与代码
func TestTokenCountCacheExact(t *testing.T) {
	rng := rand.New(rand.NewPCG(tokenCacheSeed, 1))
	alphabet := []string{"a", "b", "Z", " ", "  ", "\n", "\t", "中", "文字", "テスト", "한국", "😀", "👍🏽", "é", "\x00", "\x1b", "{", "}", "()", ":=", "0", "9"}
	texts := []string{
		tokenCacheText("edge 1023", 1023), tokenCacheText("edge 1024", 1024), tokenCacheText("edge 1025", 1025),
		strings.Repeat("中文分词缓存", 60), strings.Repeat("😀👍🏽 ", 120), strings.Repeat(" \t\n", 400),
		strings.Repeat("\x00\x01\x1b[0m", 260),
		strings.Repeat("func handler(w http.ResponseWriter, r *http.Request) {\n\tif err := run(r); err != nil {\n\t\treturn\n\t}\n}\n", 12),
	}
	count := 14
	if raceEnabled {
		count = 6
	}
	for range count {
		var builder strings.Builder
		size := 1024 + rng.IntN(2048)
		for builder.Len() < size {
			builder.WriteString(alphabet[rng.IntN(len(alphabet))])
		}
		texts = append(texts, builder.String())
	}
	cache := newTokenCountCache(4)
	check := func(phase string) {
		for index, text := range texts {
			want := encodedTextTokens(text)
			if got := cache.count(text, encodedTextTokens); got != want {
				t.Fatalf("%s 第 %d 段（%d 字节，种子 %d）: 缓存 %d，直接分词 %d", phase, index, len(text), tokenCacheSeed, got, want)
			}
			if got := cache.count(text, encodedTextTokens); got != want {
				t.Fatalf("%s 第 %d 段热调用: 缓存 %d，直接分词 %d", phase, index, got, want)
			}
		}
	}
	check("冷")
	if cache.hits.Load() != uint64(len(texts)) || cache.evictions.Load() == 0 {
		t.Fatalf("每段第二次调用应命中、上限 4 应有淘汰: hits=%d evictions=%d", cache.hits.Load(), cache.evictions.Load())
	}
	check("淘汰之后")
	if _, err := tokenCacheChain(cache); err != nil {
		t.Fatal(err)
	}
}

// TestLocalTextTokensThreshold 不足 1 KB（按字节数，多字节字符跨过阈值时同样按字节）的文本直接分词、计入 small；≥1 KB 的经缓存
func TestLocalTextTokensThreshold(t *testing.T) {
	tokenCounts.resetForTest(tokenCountCacheLimit)
	t.Cleanup(func() { tokenCounts.resetForTest(tokenCountCacheLimit) })
	cases := []struct {
		name   string
		text   string
		cached bool
	}{
		{"1023 字节", tokenCacheText("ascii", 1023), false},
		{"1024 字节", tokenCacheText("ascii", 1024), true},
		{"1025 字节", tokenCacheText("ascii", 1025), true},
		{"341 个三字节汉字 1023 字节", strings.Repeat("中", 341), false},
		{"342 个三字节汉字 1026 字节", strings.Repeat("中", 342), true},
		{"1022 字节加两字节字符 1024 字节", tokenCacheText("ascii", 1022) + "é", true},
		{"1020 字节加四字节表情 1024 字节", tokenCacheText("ascii", 1020) + "😀", true},
		{"1019 字节加四字节表情 1023 字节", tokenCacheText("ascii", 1019) + "😀", false},
	}
	for _, tc := range cases {
		before := tokenCounts.stats()
		want := encodedTextTokens(tc.text)
		for round := range 2 {
			if got := localTextTokens(tc.text); got != want {
				t.Fatalf("%s 第 %d 次: %d，直接分词 %d", tc.name, round+1, got, want)
			}
		}
		after := tokenCounts.stats()
		delta := func(key string) uint64 { return after[key].(uint64) - before[key].(uint64) }
		if tc.cached {
			if delta("misses") != 1 || delta("hits") != 1 || delta("small") != 0 || after["entries"].(int) != before["entries"].(int)+1 {
				t.Fatalf("%s（%d 字节）应经缓存: before=%v after=%v", tc.name, len(tc.text), before, after)
			}
		} else if delta("small") != 2 || delta("small_bytes") != uint64(2*len(tc.text)) || delta("misses") != 0 || delta("hits") != 0 ||
			after["entries"] != before["entries"] {
			t.Fatalf("%s（%d 字节）不应经缓存: before=%v after=%v", tc.name, len(tc.text), before, after)
		}
	}
}

// referenceLRU 是对照用的最近最少使用缓存（container/list，与原项目相同的结构）
type referenceLRU struct {
	limit     int
	order     list.List
	entries   map[int]*list.Element
	evictions uint64
}

type referenceEntry struct {
	text  int
	count int64
}

// TestTokenCountCacheMatchesReferenceLRU 上限 8、40 段 ≥1 KB 文本、约 5000 次随机调用：每次的返回值（假分词函数返回调用序号，
// 命中错当未命中时值不同）、分词次数、淘汰数与最近使用顺序都与 container/list 的对照相同，每次之后不变式成立
func TestTokenCountCacheMatchesReferenceLRU(t *testing.T) {
	const limit, keys, ops = 8, 40, 5000
	rng := rand.New(rand.NewPCG(tokenCacheSeed, 2))
	texts := make([]string, keys)
	for index := range texts {
		texts[index] = tokenCacheText(fmt.Sprintf("key %02d", index), 1024+rng.IntN(512))
	}
	cache := newTokenCountCache(limit)
	keyOf := map[uint64]int{}
	for index, text := range texts {
		keyOf[maphash.String(cache.seed, text)] = index
	}
	var calls int64
	encode := func(text string) int64 {
		calls++
		return int64(len(text))*1_000_000 + calls
	}
	reference := &referenceLRU{limit: limit, entries: map[int]*list.Element{}}
	var referenceCalls int64
	var hits, misses uint64
	for op := range ops {
		pick := rng.IntN(keys)
		if rng.IntN(3) == 0 {
			pick = rng.IntN(limit + 2) // 一部分操作集中在少数几段上，让命中与淘汰都常见
		}
		var want int64
		if element, ok := reference.entries[pick]; ok {
			reference.order.MoveToFront(element)
			want = element.Value.(referenceEntry).count
			hits++
		} else {
			referenceCalls++
			want = int64(len(texts[pick]))*1_000_000 + referenceCalls
			misses++
			if reference.order.Len() >= reference.limit {
				oldest := reference.order.Back()
				delete(reference.entries, oldest.Value.(referenceEntry).text)
				reference.order.Remove(oldest)
				reference.evictions++
			}
			reference.entries[pick] = reference.order.PushFront(referenceEntry{text: pick, count: want})
		}
		got := cache.count(texts[pick], encode)
		chain, err := tokenCacheChain(cache)
		var order []int
		for _, key := range chain {
			order = append(order, keyOf[key])
		}
		var referenceOrder []int
		for element := reference.order.Front(); element != nil; element = element.Next() {
			referenceOrder = append(referenceOrder, element.Value.(referenceEntry).text)
		}
		if err != nil || got != want || calls != referenceCalls || cache.evictions.Load() != reference.evictions ||
			cache.hits.Load() != hits || cache.misses.Load() != misses || fmt.Sprint(order) != fmt.Sprint(referenceOrder) {
			t.Fatalf("种子 %d 第 %d 次操作（文本 %d）: 返回 %d 应为 %d，分词 %d 次应为 %d，淘汰 %d 应为 %d，命中 %d/%d 应为 %d/%d；"+
				"缓存顺序 %v，对照顺序 %v；不变式: %v",
				tokenCacheSeed, op, pick, got, want, calls, referenceCalls, cache.evictions.Load(), reference.evictions,
				cache.hits.Load(), cache.misses.Load(), hits, misses, order, referenceOrder, err)
		}
	}
	if hits == 0 || reference.evictions == 0 {
		t.Fatalf("随机序列应同时有命中与淘汰: hits=%d evictions=%d", hits, reference.evictions)
	}
}

// TestTokenCountCacheSizeCollision 键相同、字节数不同算未命中，分词后原地覆盖这一条：只有一条记录，之后按新字节数命中新值
func TestTokenCountCacheSizeCollision(t *testing.T) {
	cache := newTokenCountCache(8)
	text := tokenCacheText("collision", 2048)
	key := maphash.String(cache.seed, text)
	cache.mu.Lock()
	cache.store(key, int64(len(text))+5, 111)
	cache.mu.Unlock()
	encoded := 0
	encode := func(string) int64 { encoded++; return 222 }
	if got := cache.count(text, encode); got != 222 || encoded != 1 {
		t.Fatalf("字节数不同的同键记录应算未命中并分词: got=%d encoded=%d", got, encoded)
	}
	if len(cache.slots) != 1 {
		t.Fatalf("碰撞应原地覆盖，slots=%d", len(cache.slots))
	}
	if _, err := tokenCacheChain(cache); err != nil {
		t.Fatal(err)
	}
	if got := cache.count(text, encode); got != 222 || encoded != 1 {
		t.Fatalf("覆盖后应按新字节数命中新值: got=%d encoded=%d", got, encoded)
	}
	if cache.slots[0].size != int64(len(text)) || cache.misses.Load() != 1 || cache.hits.Load() != 1 {
		t.Fatalf("记录 %+v，misses=%d hits=%d", cache.slots[0], cache.misses.Load(), cache.hits.Load())
	}
}

// TestTokenCountCacheReentrantStore 分词期间同一个键已被存入（分词函数里重入 count，或白盒存入一条同键、字节数不同的记录，
// 模拟并发）时，分词后的存入覆盖那一条、移到最前，不追加第二条：只有一条记录，索引与链表一致，字节数与 Token 数为外层的
func TestTokenCountCacheReentrantStore(t *testing.T) {
	text := tokenCacheText("reentrant", 1500)
	t.Run("分词函数里重入同一文本", func(t *testing.T) {
		cache := newTokenCountCache(8)
		outer := func(value string) int64 {
			if inner := cache.count(value, func(string) int64 { return 111 }); inner != 111 {
				t.Fatalf("内层应未命中并返回 111，得到 %d", inner)
			}
			return 222
		}
		if got := cache.count(text, outer); got != 222 {
			t.Fatalf("外层返回 %d", got)
		}
		checkSingleSlot(t, cache, text, 222)
	})
	t.Run("分词期间存入同键不同字节数的记录", func(t *testing.T) {
		cache := newTokenCountCache(8)
		outer := func(value string) int64 {
			cache.mu.Lock()
			cache.store(maphash.String(cache.seed, value), int64(len(value))+3, 333)
			cache.mu.Unlock()
			return 444
		}
		if got := cache.count(text, outer); got != 444 {
			t.Fatalf("外层返回 %d", got)
		}
		checkSingleSlot(t, cache, text, 444)
	})
}

func checkSingleSlot(t *testing.T, cache *tokenCountCache, text string, count int64) {
	t.Helper()
	chain, err := tokenCacheChain(cache)
	if err != nil {
		t.Fatal(err)
	}
	if len(chain) != 1 || len(cache.slots) != 1 || len(cache.index) != 1 {
		t.Fatalf("应只有一条记录: chain=%d slots=%d index=%d", len(chain), len(cache.slots), len(cache.index))
	}
	slot := cache.slots[cache.index[maphash.String(cache.seed, text)]]
	if slot.size != int64(len(text)) || slot.count != count {
		t.Fatalf("记录应为外层的 size=%d count=%d，得到 %+v", len(text), count, slot)
	}
	if got := cache.count(text, func(string) int64 { t.Fatal("应命中"); return 0 }); got != count {
		t.Fatalf("之后应命中 %d，得到 %d", count, got)
	}
}

// TestTokenCountCacheConcurrent 16 个协程各 2000 次随机调用（上限 64、200 段文本）：返回值都正确，结束后不变式成立
func TestTokenCountCacheConcurrent(t *testing.T) {
	const workers, ops, limit, keys = 16, 2000, 64, 200
	texts := make([]string, keys)
	for index := range texts {
		texts[index] = tokenCacheText(fmt.Sprintf("concurrent %03d", index), 1024+index)
	}
	cache := newTokenCountCache(limit)
	encode := func(value string) int64 { return int64(len(value)) }
	var group sync.WaitGroup
	failures := make(chan string, workers)
	for worker := range workers {
		group.Add(1)
		go func() {
			defer group.Done()
			rng := rand.New(rand.NewPCG(tokenCacheSeed, uint64(100+worker)))
			for op := range ops {
				pick := rng.IntN(keys)
				if got := cache.count(texts[pick], encode); got != int64(len(texts[pick])) {
					failures <- fmt.Sprintf("种子 %d 协程 %d 第 %d 次（文本 %d）: 得到 %d，应为 %d", tokenCacheSeed, worker, op, pick, got, len(texts[pick]))
					return
				}
			}
		}()
	}
	group.Wait()
	close(failures)
	for failure := range failures {
		t.Fatal(failure)
	}
	chain, err := tokenCacheChain(cache)
	if err != nil {
		t.Fatal(err)
	}
	if len(chain) != limit || cache.hits.Load()+cache.misses.Load() != workers*ops {
		t.Fatalf("结束时应满 %d 条且命中加未命中为 %d: chain=%d hits=%d misses=%d", limit, workers*ops, len(chain), cache.hits.Load(), cache.misses.Load())
	}
}

// TestTokenCountCacheStats 一段已知调用之后各项统计的值（含每个键都在）
func TestTokenCountCacheStats(t *testing.T) {
	cache := newTokenCountCache(2)
	a, b, c := tokenCacheText("a", 1100), tokenCacheText("b", 1200), tokenCacheText("c", 1300)
	encode := func(value string) int64 { return int64(len(value) / 4) }
	for _, text := range []string{a, a, b, c, c, b} { // a 未命中、命中，b 未命中，c 未命中（淘汰 a），c、b 命中
		cache.count(text, encode)
	}
	want := map[string]any{
		"limit": 2, "min_bytes": 1024, "entries": 2, "hits": uint64(3), "misses": uint64(3),
		"hit_bytes": uint64(1100 + 1300 + 1200), "miss_bytes": uint64(1100 + 1200 + 1300),
		"small": uint64(0), "small_bytes": uint64(0), "evictions": uint64(1),
	}
	got := cache.stats()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("stats:\n got %v\nwant %v", got, want)
	}
	for key := range want {
		if _, ok := TokenCountCacheStats()[key]; !ok {
			t.Fatalf("TokenCountCacheStats 缺少 %s", key)
		}
	}
}

// TestTokenCountCacheHeap 填满 65536 条（假分词函数）：每条 32 字节、slots 容量正好等于上限，索引加 slots 的堆增量不超过 6 MiB
func TestTokenCountCacheHeap(t *testing.T) {
	if size := unsafe.Sizeof(tokenCountSlot{}); size != 32 {
		t.Fatalf("tokenCountSlot 为 %d 字节，应为 32", size)
	}
	buffer := []byte(tokenCacheText("heap ", 1024))
	var before, after runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&before)
	cache := newTokenCountCache(tokenCountCacheLimit)
	encode := func(value string) int64 { return int64(len(value)) }
	for index := range tokenCountCacheLimit {
		copy(buffer, fmt.Sprintf("%08x", index))
		cache.count(string(buffer), encode)
	}
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&after)
	if len(cache.index) != tokenCountCacheLimit || cache.evictions.Load() != 0 {
		t.Fatalf("应有 %d 条、没有淘汰: entries=%d evictions=%d", tokenCountCacheLimit, len(cache.index), cache.evictions.Load())
	}
	if cap(cache.slots) != cache.limit {
		t.Fatalf("slots 容量 %d 应正好等于上限 %d", cap(cache.slots), cache.limit)
	}
	delta := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("65536 条的堆增量 %.2f MiB", float64(delta)/(1<<20))
	if delta > 6<<20 {
		t.Fatalf("65536 条的堆增量 %.2f MiB 超过 6 MiB", float64(delta)/(1<<20))
	}
	runtime.KeepAlive(cache)
}

// anthropicContextFixture 生成 Anthropic 形状的上下文（确定的随机词与代码）：20 KB 系统提示、40 个工具、turns 轮，
// 每轮 400 字节的用户文本、300 字节的助手文本与一个小的 tool_use、6～7 KB 的 tool_result（四成代码、六成文字）。turns 为 100 时约 20 万 token
func anthropicContextFixture(turns int) GenerateRequest {
	rng := rand.New(rand.NewPCG(tokenCacheSeed, 9))
	words := strings.Fields(`the a of to and in for with on by from into over under after before while when where which that this those
		file files path paths module modules package packages service services request requests response responses value values
		buffer buffers index indexes record records table tables column columns field fields batch batches queue queues
		worker workers server servers client clients handler handlers config configs option options setting settings
		update updates create creates delete deletes return returns check checks parse parses build builds test tests
		error errors result results count counts total totals offset offsets length lengths window windows state states
		read reads write writes open opens close closes start starts stop stops retry retries timeout timeouts cache caches
		small large first last next previous current empty full valid invalid stable recent older newer local remote`)
	sentence := func(size int) string {
		var builder strings.Builder
		for builder.Len() < size {
			count := 6 + rng.IntN(12)
			for index := range count {
				word := words[rng.IntN(len(words))]
				if index == 0 {
					word = strings.ToUpper(word[:1]) + word[1:]
				}
				builder.WriteString(word)
				if index < count-1 {
					builder.WriteByte(' ')
				}
			}
			builder.WriteString(". ")
			if rng.IntN(5) == 0 {
				builder.WriteString("\n\n")
			}
		}
		return builder.String()[:size]
	}
	identifier := func() string {
		return words[rng.IntN(len(words))] + strings.ToUpper(words[rng.IntN(len(words))][:1]) + words[rng.IntN(len(words))][1:]
	}
	code := func(size int) string {
		var builder strings.Builder
		for builder.Len() < size {
			name := identifier()
			fmt.Fprintf(&builder, "func %s(%s string, %s int) (%s, error) {\n", name, identifier(), identifier(), identifier())
			for range 3 + rng.IntN(5) {
				switch rng.IntN(4) {
				case 0:
					fmt.Fprintf(&builder, "\tif %s > %d {\n\t\treturn nil, fmt.Errorf(\"%s: %%w\", err)\n\t}\n", identifier(), rng.IntN(4096), sentence(24))
				case 1:
					fmt.Fprintf(&builder, "\t%s := %s.%s(%s, %d)\n", identifier(), identifier(), identifier(), identifier(), rng.IntN(100))
				case 2:
					fmt.Fprintf(&builder, "\tfor index := range %s {\n\t\t%s[index] += %d\n\t}\n", identifier(), identifier(), rng.IntN(10))
				default:
					fmt.Fprintf(&builder, "\t// %s\n", sentence(40+rng.IntN(40)))
				}
			}
			fmt.Fprintf(&builder, "\treturn %s, nil\n}\n\n", identifier())
		}
		return builder.String()[:size]
	}
	var system strings.Builder
	for system.Len() < 20<<10 {
		system.WriteString(sentence(600 + rng.IntN(600)))
		system.WriteString("\n\n")
		if rng.IntN(3) == 0 {
			system.WriteString("```go\n" + code(400+rng.IntN(400)) + "\n```\n\n")
		}
	}
	request := GenerateRequest{Model: "test-model", System: system.String()[:20<<10]}
	for index := range 40 {
		parameters, _ := json.Marshal(map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":   map[string]any{"type": "string", "description": sentence(80)},
				"limit":  map[string]any{"type": "integer", "description": sentence(60)},
				"filter": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": sentence(60)},
			},
			"required": []string{"path"},
		})
		request.Tools.Functions = append(request.Tools.Functions, FunctionDeclaration{
			Name: fmt.Sprintf("tool_%02d_%s", index, words[rng.IntN(len(words))]), Description: sentence(300 + rng.IntN(300)), Parameters: parameters,
		})
	}
	for turn := range turns {
		tool := request.Tools.Functions[rng.IntN(len(request.Tools.Functions))].Name
		id := fmt.Sprintf("toolu_%04d", turn)
		arguments, _ := json.Marshal(map[string]any{"path": fmt.Sprintf("src/%s/%s.go", identifier(), identifier()), "limit": rng.IntN(500)})
		size := 6<<10 + rng.IntN(1<<10)
		result, _ := json.Marshal(code(size*2/5) + "\n\n" + sentence(size-size*2/5-2))
		request.Contents = append(request.Contents,
			Content{Role: RoleUser, Parts: []Part{{Text: sentence(400)}}},
			Content{Role: RoleAssistant, Parts: []Part{{Text: sentence(300)}, {FunctionCall: &FunctionCall{ID: id, Name: tool, Arguments: arguments}}}},
			Content{Role: RoleUser, Parts: []Part{{FunctionResult: &FunctionResult{ID: id, Name: tool, Content: result}}}},
		)
	}
	return request
}

// referenceInputTokens 不经缓存地按 EstimatedInputTokens 的规则（每轮加 1、系统提示加 1、工具按 JSON）统计夹具的输入 Token 数；
// 夹具只含文本、函数调用与函数结果
func referenceInputTokens(t testing.TB, request GenerateRequest) int64 {
	total := encodedTextTokens(request.System) + 1
	for _, content := range request.Contents {
		total++
		for _, part := range content.Parts {
			switch {
			case part.Text != "":
				total += encodedTextTokens(part.Text)
			case part.FunctionCall != nil:
				total += encodedTextTokens(part.FunctionCall.Name) + encodedTextTokens(string(part.FunctionCall.Arguments))
			case part.FunctionResult != nil:
				total += encodedTextTokens(part.FunctionResult.Name) + encodedTextTokens(string(part.FunctionResult.Content))
			default:
				t.Fatalf("夹具里不应有 %+v", part)
			}
		}
	}
	encoded, err := json.Marshal(request.Tools)
	if err != nil {
		t.Fatal(err)
	}
	return total + encodedTextTokens(string(encoded))
}

// TestEstimatedInputTokensCacheIdentity 约 3 万 token 的上下文（10 轮夹具）冷、热、强制淘汰（上限 4）之后、再一次的估算都相同，且等于不经缓存的分词
func TestEstimatedInputTokensCacheIdentity(t *testing.T) {
	tokenCounts.resetForTest(tokenCountCacheLimit)
	t.Cleanup(func() { tokenCounts.resetForTest(tokenCountCacheLimit) })
	request := anthropicContextFixture(10)
	want := referenceInputTokens(t, request)
	cold := EstimatedInputTokens(request)
	warm := EstimatedInputTokens(request)
	if hits := tokenCounts.hits.Load(); hits == 0 {
		t.Fatal("第二次估算应有命中")
	}
	tokenCounts.resetForTest(4)
	evicted := EstimatedInputTokens(request)
	again := EstimatedInputTokens(request)
	if tokenCounts.evictions.Load() == 0 {
		t.Fatal("上限 4 时应有淘汰")
	}
	if cold != want || warm != want || evicted != want || again != want {
		t.Fatalf("估算应都为 %d: 冷 %d、热 %d、淘汰 %d、再一次 %d", want, cold, warm, evicted, again)
	}
	t.Logf("夹具（10 轮）%d token", want)
}

// TestAnthropicContextFixtureSize 基准用的 100 轮夹具不经缓存为 18 万～22 万 token（-short 时跳过）
func TestAnthropicContextFixtureSize(t *testing.T) {
	if testing.Short() {
		t.Skip("-short")
	}
	request := anthropicContextFixture(100)
	encoded, _ := json.Marshal(request)
	tokens := referenceInputTokens(t, request)
	t.Logf("夹具 %d 字节 JSON，%d token", len(encoded), tokens)
	if tokens < 180_000 || tokens > 220_000 {
		t.Fatalf("夹具 %d token，应为 18 万～22 万", tokens)
	}
}

// BenchmarkEstimatedInputTokensAnthropic200k 约 20 万 token 的 Anthropic 上下文的估算：uncached 每次清空缓存，cached 全部命中，
// next_turn 为热的上下文加一条新的 2 KB 用户消息与 8 KB tool_result（每次不同）
func BenchmarkEstimatedInputTokensAnthropic200k(b *testing.B) {
	b.Cleanup(func() { tokenCounts.resetForTest(tokenCountCacheLimit) })
	request := anthropicContextFixture(100)
	tokenCounts.resetForTest(tokenCountCacheLimit)
	tokens := EstimatedInputTokens(request)
	b.Run("uncached", func(b *testing.B) {
		for b.Loop() {
			b.StopTimer()
			tokenCounts.resetForTest(tokenCountCacheLimit)
			b.StartTimer()
			EstimatedInputTokens(request)
		}
		b.ReportMetric(float64(tokens), "tokens/op")
	})
	b.Run("cached", func(b *testing.B) {
		EstimatedInputTokens(request)
		for b.Loop() {
			EstimatedInputTokens(request)
		}
		b.ReportMetric(float64(tokens), "tokens/op")
	})
	b.Run("next_turn", func(b *testing.B) {
		EstimatedInputTokens(request)
		// 新的一轮取夹具里已有的文字与代码（开头加轮次，内容各不相同）
		user := " " + request.System[len(request.System)-2<<10:]
		var earlier, older string
		json.Unmarshal(request.Contents[2].Parts[0].FunctionResult.Content, &earlier)
		json.Unmarshal(request.Contents[5].Parts[0].FunctionResult.Content, &older)
		result, _ := json.Marshal(" " + (earlier + older)[:8<<10])
		next := request
		iteration := 0
		var last int64
		for b.Loop() {
			iteration++
			prefix := fmt.Sprintf("turn %d", iteration)
			next.Contents = append(request.Contents[:len(request.Contents):len(request.Contents)],
				Content{Role: RoleUser, Parts: []Part{{Text: prefix + user}}},
				Content{Role: RoleUser, Parts: []Part{{FunctionResult: &FunctionResult{ID: prefix, Name: "tool", Content: json.RawMessage(`"` + prefix + string(result[1:]))}}}},
			)
			last = EstimatedInputTokens(next)
		}
		b.ReportMetric(float64(last), "tokens/op")
	})
}
