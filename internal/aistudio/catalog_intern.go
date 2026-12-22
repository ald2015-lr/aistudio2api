package aistudio

import (
	"encoding/binary"
	"hash/maphash"
	"reflect"
	"slices"
	"sync"
)

// 账户池按内容共用的目录切片
//
// 上万个账户通常只有几种 Playground 目录与 Build 目录，原先每次目录同步（后台刷新、管理刷新、验证、读目录、请求路径的现拉）
// 都给每个账户存一份私有深拷贝：1.2 万个账户、60 个模型的目录约 1～1.65 GB，Build 目录另约 0.25～0.42 GB，24 小时过期全量刷新后
// 才全部长出来（重启后的写盘缓存恢复本来就按缓存目录共用一份）。现在 SetCatalog、SetBuildCatalog 与 RestoreCatalogs 都经这里取得
// 按完整内容共用的切片：内容相同（顺序、nil 与空、每个字段都相同，按 reflect.DeepEqual 判断）才共用；目录指纹不够
// （accountCatalogFingerprint 按 ID 排序、不含 ExtraHighThinking、含权益），只按完整内容判断。
//
// 只读约定：账户目录发布后只整体替换、不原地修改（不改元素、不 append、不排序）；对外一律返回深拷贝（含 Channels）。共用切片的
// 子切片容量都裁成长度（slices.Clip），误在结构体拷贝上 append 时总会重新分配，不会写进共用的底层数组。
//
// 表的清理：加入新条目后表里的条目数达到门槛时按账户池当前引用的切片做一次标记清除。门槛为上次清理时仍有账户引用的条目数的两倍
// （至少 catalogInternMinLimit）；自上次清理以来加入或命中过的条目多留一轮：SetCatalog 在锁外取得共用切片，稍后才在 updateRuntime
// 里存到账户上，中间可能隔着一次清理。所以清理后表里只剩当时有账户引用的条目与上次清理以来加入或命中过的条目；后者不计入门槛，
// 留下的条目可以多于新门槛（例如许多账户刚换走的目录），这时下一次加入新条目就再清理，丢掉其间没有再用到的。两次清理之间表里
// 最多 max(门槛 - 1, 上次清理后留下的条目数) 个切片（顺序调用时；另加并发进行中的加入，以及 RestoreCatalogs 一批里的新条目：
// 它整批存到账户上之后才清理）。没有账户引用的条目在最后一次加入或命中之后最多留过一次清理，表里除了账户正在用的目录，
// 只有最近一两轮清理之间用过的。
//
// 锁顺序 p.mu → catalogInterns.mu：intern 只取 catalogInterns.mu；internCatalog 与 sweepCatalogInterns 会取 p.mu，调用方不得持有 p.mu

// catalogInterns 为账户池按内容共用的目录切片表（Playground 与 Build 目录共用一张表），零值可用，受它自己的 mu 保护
type catalogInterns struct {
	mu      sync.Mutex
	buckets map[uint64][]*internedCatalog
	count   int    // 表里的切片数
	limit   int    // 上次清理时仍有账户引用的条目数的两倍；比较时下限 catalogInternMinLimit
	epoch   uint64 // 清理轮次；条目的 epoch 为最近一次加入或命中时的轮次
}

// internedCatalog 为表里的一份共用目录
type internedCatalog struct {
	models []Model // 非空
	epoch  uint64
}

// catalogInternMinLimit 为目录共用表清理门槛的下限（常量，不是配置项）
const catalogInternMinLimit = 64

// catalogIdentity 返回目录切片的身份（首元素地址），空切片为 nil；只用于比较与作键，不经它读写元素
func catalogIdentity(models []Model) *Model {
	if len(models) == 0 {
		return nil
	}
	return &models[0]
}

// catalogInternClone 返回 models 的深拷贝，与 cloneAccountModels(models)（账户池原先存的拷贝）reflect.DeepEqual 相同；
// 子切片的容量裁成长度，误 append 时总是重新分配
func catalogInternClone(models []Model) []Model {
	clone := cloneAccountModels(models)
	for index := range clone {
		model := &clone[index]
		model.Methods = slices.Clip(model.Methods)
		model.AccessModes = slices.Clip(model.AccessModes)
		model.Channels = slices.Clip(model.Channels)
		for key, values := range model.CapabilityOptions {
			model.CapabilityOptions[key] = slices.Clip(values)
		}
	}
	return clone
}

// catalogInternHash 返回目录的查表键：按顺序、带长度前缀散列各模型的 ID、名称、说明、方法、两个 token 上限、访问模式、能力与
// 能力选项的个数、别名，以及 Paid、ExtraHighThinking、BuildUnary 与各子切片、映射是否为 nil，ImageEightK 与 ImageDefaultSize。
// 不分配内存；只影响查表快慢，是否相同由 reflect.DeepEqual 判断
func catalogInternHash(models []Model) uint64 {
	var hash maphash.Hash
	hash.SetSeed(catalogKeySeed)
	var number [8]byte
	writeNumber := func(value uint64) {
		binary.LittleEndian.PutUint64(number[:], value)
		_, _ = hash.Write(number[:])
	}
	writeString := func(value string) {
		writeNumber(uint64(len(value)))
		_, _ = hash.WriteString(value)
	}
	writeNumber(uint64(len(models)))
	for _, model := range models {
		writeString(model.ID)
		writeString(model.Name)
		writeString(model.Description)
		writeNumber(uint64(len(model.Methods)))
		for _, method := range model.Methods {
			writeString(method)
		}
		writeNumber(uint64(model.InputTokenLimit))
		writeNumber(uint64(model.OutputTokenLimit))
		writeNumber(uint64(len(model.AccessModes)))
		for _, mode := range model.AccessModes {
			writeNumber(uint64(mode))
		}
		writeNumber(uint64(len(model.Capabilities)))
		writeNumber(uint64(len(model.CapabilityOptions)))
		aliases := model.CapabilityOptions["aliases"]
		writeNumber(uint64(len(aliases)))
		for _, alias := range aliases {
			writeString(alias)
		}
		var flags byte
		for bit, set := range [...]bool{
			model.Paid, model.ExtraHighThinking, model.BuildUnary,
			model.Methods == nil, model.AccessModes == nil, model.Channels == nil,
			model.Capabilities == nil, model.CapabilityOptions == nil,
		} {
			if set {
				flags |= 1 << bit
			}
		}
		_ = hash.WriteByte(flags)
		// 上面的 flags 已用满 8 位（1 << 8 在 byte 上为 0，第 9 项会被静默丢掉）：NB3 范围的标记另写一个字节
		var imageFlags byte
		if model.ImageEightK {
			imageFlags = 1
		}
		_ = hash.WriteByte(imageFlags)
		writeString(model.ImageDefaultSize)
	}
	return hash.Sum64()
}

// intern 返回与 models 内容相同的共用切片；due 为加入新条目后表已到清理门槛。不取 p.mu，不清理
func (t *catalogInterns) intern(models []Model) (shared []Model, due bool) {
	if len(models) == 0 {
		return []Model{}, false // 与 cloneAccountModels 相同：非 nil（Build 目录非 nil 表示同步过）
	}
	clone := catalogInternClone(models)
	key := catalogInternHash(clone)
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, entry := range t.buckets[key] {
		if reflect.DeepEqual(entry.models, clone) {
			entry.epoch = t.epoch
			return entry.models, false
		}
	}
	if t.buckets == nil {
		t.buckets = make(map[uint64][]*internedCatalog)
	}
	t.buckets[key] = append(t.buckets[key], &internedCatalog{models: clone, epoch: t.epoch})
	t.count++
	return clone, t.count >= max(t.limit, catalogInternMinLimit)
}

// internCatalog 取得与 models 内容相同的共用切片，表到门槛时随即清理；调用方不得持有 p.mu
func (p *AccountPool) internCatalog(models []Model) []Model {
	shared, due := p.catalogInterns.intern(models)
	if due {
		p.sweepCatalogInterns()
	}
	return shared
}

// sweepCatalogInterns 丢掉既没有账户引用、上一轮以来也没有加入或命中过的条目，从不改账户的切片；调用方不得持有 p.mu
func (p *AccountPool) sweepCatalogInterns() {
	p.mu.Lock()
	defer p.mu.Unlock()
	table := &p.catalogInterns
	table.mu.Lock()
	defer table.mu.Unlock()
	if table.count < max(table.limit, catalogInternMinLimit) {
		return // 别的调用方刚清理过
	}
	live := make(map[*Model]struct{})
	for _, account := range p.accounts {
		if account == nil {
			continue
		}
		if first := catalogIdentity(account.Models); first != nil {
			live[first] = struct{}{}
		}
		if first := catalogIdentity(account.buildModels); first != nil {
			live[first] = struct{}{}
		}
	}
	kept, liveKept := 0, 0
	for key, bucket := range table.buckets {
		next := bucket[:0]
		for _, entry := range bucket {
			_, used := live[catalogIdentity(entry.models)]
			if used {
				liveKept++
			}
			if used || entry.epoch == table.epoch {
				next = append(next, entry)
			}
		}
		clear(bucket[len(next):])
		if len(next) == 0 {
			delete(table.buckets, key)
		} else {
			table.buckets[key] = next
		}
		kept += len(next)
	}
	// 门槛只按仍有账户引用的条目算：只在本轮加入、没有账户引用的条目下一轮就丢，不抬高门槛（否则表会无限增长）
	table.count, table.limit = kept, 2*liveKept
	table.epoch++
}
