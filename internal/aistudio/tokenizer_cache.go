package aistudio

import (
	"hash/maphash"
	"sync"
	"sync/atomic"
)

// tokenCountCacheMinBytes 是按内容缓存本地 Token 数的最短文本字节数（照原项目 v0.2.17 起的 1024）：更短的文本分词很快，
// 每次直接分词
const tokenCountCacheMinBytes = 1024

// tokenCountCacheLimit 是本地 Token 数缓存的条目上限（原项目为 4096），满时淘汰最久未用的条目。
// 每条 32 字节、不含指针，加上索引共约 4.3 MiB
const tokenCountCacheLimit = 1 << 16

// tokenCountSlot 是缓存的一条记录：key 为文本的 maphash，size 为文本字节数（与 key 同时相等才算命中），count 为 Token 数；
// prev、next 为最近使用链表里前后两条的下标（-1 表示没有）。不保存文本本身，也不含指针，GC 不扫描
type tokenCountSlot struct {
	key         uint64
	size, count int64
	prev, next  int32
}

// tokenCountCache 按文本内容缓存 ≥1 KB 文本的本地 Token 数（Anthropic 流式请求发上游前要估算整段上下文，历史消息逐轮不变）。
// 语义与原项目 v0.3.10 起相同：maphash 作键、最近最少使用淘汰、在锁外分词、分词后加锁再存（期间别人已存则覆盖并移到最前）。
// 布局改为下标链表：slots 按需增长到 limit（容量不超过 limit），head 为最近使用、tail 为最久未用，空时为 -1
type tokenCountCache struct {
	mu    sync.Mutex
	seed  maphash.Seed
	limit int
	index map[uint64]int32
	slots []tokenCountSlot
	head  int32
	tail  int32

	hits, misses, hitBytes, missBytes, small, smallBytes, evictions atomic.Uint64
}

// tokenCounts 是进程内唯一的本地 Token 数缓存（不重新赋值；seed 每个进程随机，不写盘）
var tokenCounts = newTokenCountCache(tokenCountCacheLimit)

func newTokenCountCache(limit int) *tokenCountCache {
	return &tokenCountCache{seed: maphash.MakeSeed(), limit: limit, index: map[uint64]int32{}, head: -1, tail: -1}
}

// count 返回 value 的 Token 数：键与字节数都相同时取缓存，否则在锁外调用 encode 再存入
func (c *tokenCountCache) count(value string, encode func(string) int64) int64 {
	key := maphash.String(c.seed, value)
	size := int64(len(value))
	c.mu.Lock()
	if slot, ok := c.index[key]; ok && c.slots[slot].size == size {
		count := c.slots[slot].count
		c.moveToFront(slot)
		c.mu.Unlock()
		c.hits.Add(1)
		c.hitBytes.Add(uint64(size))
		return count
	}
	c.mu.Unlock()
	count := encode(value)
	c.misses.Add(1)
	c.missBytes.Add(uint64(size))
	c.mu.Lock()
	c.store(key, size, count)
	c.mu.Unlock()
	return count
}

// store 在持有 mu 时存入一条：键已存在（并发或重入的同一文本，或字节数不同的碰撞）时覆盖并移到最前；
// 未满时追加；满时复用最久未用的一条并删掉它原来的键
func (c *tokenCountCache) store(key uint64, size, count int64) {
	if slot, ok := c.index[key]; ok {
		c.slots[slot].size, c.slots[slot].count = size, count
		c.moveToFront(slot)
		return
	}
	var slot int32
	if len(c.slots) < c.limit {
		if len(c.slots) == cap(c.slots) {
			grown := make([]tokenCountSlot, len(c.slots), min(max(2*cap(c.slots), 16), c.limit))
			copy(grown, c.slots)
			c.slots = grown
		}
		slot = int32(len(c.slots))
		c.slots = append(c.slots, tokenCountSlot{prev: -1, next: -1})
	} else {
		slot = c.tail
		delete(c.index, c.slots[slot].key)
		c.unlink(slot)
		c.evictions.Add(1)
	}
	c.slots[slot].key, c.slots[slot].size, c.slots[slot].count = key, size, count
	c.index[key] = slot
	c.pushFront(slot)
}

// moveToFront 把已在链表里的一条移到最前
func (c *tokenCountCache) moveToFront(slot int32) {
	if c.head == slot {
		return
	}
	c.unlink(slot)
	c.pushFront(slot)
}

// unlink 把一条从链表里摘下
func (c *tokenCountCache) unlink(slot int32) {
	entry := &c.slots[slot]
	if entry.prev >= 0 {
		c.slots[entry.prev].next = entry.next
	} else {
		c.head = entry.next
	}
	if entry.next >= 0 {
		c.slots[entry.next].prev = entry.prev
	} else {
		c.tail = entry.prev
	}
	entry.prev, entry.next = -1, -1
}

// pushFront 把一条不在链表里的记录放到最前
func (c *tokenCountCache) pushFront(slot int32) {
	entry := &c.slots[slot]
	entry.prev, entry.next = -1, c.head
	if c.head >= 0 {
		c.slots[c.head].prev = slot
	}
	c.head = slot
	if c.tail < 0 {
		c.tail = slot
	}
}

// stats 返回缓存的累计统计（见 TokenCountCacheStats）
func (c *tokenCountCache) stats() map[string]any {
	c.mu.Lock()
	limit, entries := c.limit, len(c.index)
	c.mu.Unlock()
	return map[string]any{
		"limit": limit, "min_bytes": tokenCountCacheMinBytes, "entries": entries,
		"hits": c.hits.Load(), "misses": c.misses.Load(), "hit_bytes": c.hitBytes.Load(), "miss_bytes": c.missBytes.Load(),
		"small": c.small.Load(), "small_bytes": c.smallBytes.Load(), "evictions": c.evictions.Load(),
	}
}

// TokenCountCacheStats 返回本地 Token 数缓存自启动以来的统计（管理接口 GET /api/debug/perf 的 token_cache）：
// hits、misses 及 hit_bytes、miss_bytes 为 ≥1 KB 文本的命中与未命中次数和字节数，small、small_bytes 为不足 1 KB、
// 不经缓存的文本，entries 为当前条目数，evictions 为满后淘汰的条目数
func TokenCountCacheStats() map[string]any {
	return tokenCounts.stats()
}
