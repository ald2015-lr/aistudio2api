package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 403 无权限账户登记：生成请求返回 HTTP 403 PERMISSION_DENIED（The caller does not have permission，协议错误码 7）的账户
// 按模型记下通道、首次与最近一次的时间、次数、上游原文与最近一次的请求来源（见 permissionDeniedRequest），管理页账户列表上方单独列出。这类账户多半是没有同意 Google 的政策，
// 冷却到期后仍然 403，只有重新获取认证文件上传才能恢复；冷却列表按模型汇总、到期即消失，看不出是哪些账户。
// 认证文件更新（外部更新、浏览器登录、重新导入，以及服务停止期间替换了认证文件，见 reconcilePermissionDenied）时清除该账户的登记，
// 并清除它的 403 冷却与暂停，让它立即重新参与调度；之后在某个模型的某个通道上成功时清除该模型这个通道的登记。
// 号池级 403（见 forbiddenSystemicAccounts）不是账户的问题，不登记，判定成立前登记的也撤销（见 dropSystemic）。登记不会过期；管理页可以
// 按账户或全部清除（见 ClearPermissionDenied，冷却只解除需要验证账号的暂停：整户暂停与单个模型需要验证）。启动时按登记整理需要验证账号的
// 暂停：一个模型的只暂停这个模型，两个及以上模型的整户暂停（见 reconcileVerifyRequiredPauses）。
// 保存在账户目录下的 .permission-denied.json，不写入各账户的 account.json 与 runtime-state.json
const (
	permissionDeniedFileName  = ".permission-denied.json"
	permissionDeniedSaveDelay = 3 * time.Second
	// permissionDeniedMessageLimit 为保存的上游原文的最大字符数
	permissionDeniedMessageLimit = 300
)

// permissionDeniedModel 为账户在一个模型上的 403 记录；Channels 为返回过 403、之后还没有成功过的通道
type permissionDeniedModel struct {
	Channels []string  `json:"channels"`
	FirstAt  time.Time `json:"first_at"`
	LastAt   time.Time `json:"last_at"`
	Count    int       `json:"count"`
	Message  string    `json:"message,omitempty"`
	// LastRequest 为最近一次 403 的请求来源（见 permissionDeniedRequest）；旧版本保存的文件里没有，照常读入。每次登记都换成这一次的，
	// 这一次拿不到时清空，不留下更早那次的来源
	LastRequest *permissionDeniedRequest `json:"last_request,omitempty"`
	// Levels 为各通道（键为通道名）单模型 403 冷却的递增档位（见 permissionDeniedLevel）：启动时种回 forbiddenTracker，重启后冷却到期
	// 再 403 时接着升档。旧版本保存的文件里没有，照常读入（从第 1 档起）；本分叉的旧版本重写文件时丢掉它，回退后同样从第 1 档起
	Levels map[string]permissionDeniedLevel `json:"levels,omitempty"`
}

// permissionDeniedLevel 为单模型 403 冷却在一个通道上的档位（见 forbiddenTracker.recordModel）：Level 为档位（1 起），At 为最近一次 403
// 的时间，Until 为本档冷却的到期时间。原先档位只在内存，重启（含进程内重建生成服务）后冷却到期再 403 从第 1 档（30 分钟）重新计，
// 每次重启每个账户、通道与模型最多多试两次
type permissionDeniedLevel struct {
	Level int       `json:"level"`
	At    time.Time `json:"at"`
	Until time.Time `json:"until"`
}

// permissionDeniedRequest 为一个模型最近一次 403 的请求来源：管理员没有调用过这个模型却看到它的 403 时，据此看出是谁、从哪个接口、
// 以什么形态调用的（new-api 渠道测试、下游带图请求、目录别名、直连 interactions 等，见 tools/diag_403.sh）。不记 API 密钥、IP、
// User-Agent 与提示词。ID 为请求 ID（与请求日志、用量账本相同）；Path 为请求日志记下的接口路径（带 /ultra、/trace 前缀）；
// RequestedModel 为 request.started 记下的模型名（客户端请求的名字：协议层已解析名称后缀，号池目录里的别名还没换成正式 ID），
// 与登记的模型相同时省略；Messages、Images、Files 按生成服务收到的请求（协议转换之后、换号与上传 Drive 之前）计：消息条数、
// 内联图片数（image/* 的内联数据）与文件引用数（Drive、文件接口的引用），为 0 时省略。不经公开 API 的调用没有 Path 与 RequestedModel
type permissionDeniedRequest struct {
	ID             string `json:"id,omitempty"`
	Path           string `json:"path,omitempty"`
	RequestedModel string `json:"requested_model,omitempty"`
	Messages       int    `json:"messages,omitempty"`
	Images         int    `json:"images,omitempty"`
	Files          int    `json:"files,omitempty"`
}

// permissionDeniedRequestOf 按生成请求与请求日志取得这次 403 的请求来源（见 permissionDeniedRequest）；modelID 为登记的模型
func permissionDeniedRequestOf(ctx context.Context, request aistudio.GenerateRequest, modelID string) *permissionDeniedRequest {
	last := &permissionDeniedRequest{ID: strings.TrimSpace(request.ID), Messages: len(request.Contents)}
	path, requested := api.AccessLogRequestInfo(ctx)
	last.Path = path
	if requested = strings.TrimPrefix(strings.TrimSpace(requested), "models/"); requested != modelID {
		last.RequestedModel = requested
	}
	for _, content := range request.Contents {
		for _, part := range content.Parts {
			if part.InlineData != nil && strings.HasPrefix(strings.ToLower(part.InlineData.MIME), "image/") {
				last.Images++
			}
			if part.File != nil {
				last.Files++
			}
		}
	}
	return last
}

type permissionDeniedAccount struct {
	// Identity 为最近一次登记时账户登录签名 Cookie 的指纹（aistudio.LoginIdentity）。服务停止期间按说明重新获取并覆盖了认证文件时，
	// 启动后内存里的指纹与它不同，按认证文件更新清除；旧版本保存的文件里没有，不比较
	Identity string                            `json:"identity,omitempty"`
	Models   map[string]*permissionDeniedModel `json:"models"`
}

type permissionDeniedFile struct {
	Accounts map[string]*permissionDeniedAccount `json:"accounts"`
}

// permissionDeniedRegistry 为 403 无权限账户的登记表。变化在几秒内合并后原子写入一次，生成服务关闭时立即写入（flush）
type permissionDeniedRegistry struct {
	// mu 为读写锁：每个成功的请求都要查一次表（succeeded），没有这个账户的登记时只取读锁，成功的请求之间不争用；
	// 写文件时只在锁内复制一份快照，编码与写盘在锁外进行
	mu       sync.RWMutex
	path     string
	requests *requestRegistry
	accounts map[string]*permissionDeniedAccount
	// created 为各模型新建登记的累计次数，revoked 为号池级 403 撤销登记时（按号池与模型）看到的次数与起点：号池级 403 期间
	// 每个 403 都会要求撤销一次，之后没有新建登记、起点也没有提前时不再扫描整个登记表
	created   map[string]uint64
	revoked   map[permissionDeniedRevokeKey]permissionDeniedRevoke
	dirty     bool
	saveTimer *time.Timer
	// saveMu 让写文件按快照的先后进行：定时写入与关闭时的写入同时发生时，较旧的快照不会最后落盘
	saveMu sync.Mutex
	// encode 编码要写入文件的登记，为空时用 json.MarshalIndent（测试替换它来检查编码时没有持有锁）
	encode func(permissionDeniedFile) ([]byte, error)
}

type permissionDeniedRevokeKey struct {
	pool    aistudio.PoolScope
	modelID string
}

type permissionDeniedRevoke struct {
	created uint64
	since   time.Time
}

// permissionDeniedRegistries 按文件路径共用登记表：重启生成服务时新实例先装配、旧实例后关闭，各自读写同一个文件时，
// 新实例读到的是旧实例还没写入的旧内容，旧实例最后几秒登记的账户会丢失，刚清除的登记也会重新出现
var permissionDeniedRegistries = struct {
	mu     sync.Mutex
	byPath map[string]*permissionDeniedRegistry
}{byPath: make(map[string]*permissionDeniedRegistry)}

// openPermissionDeniedRegistry 返回账户目录对应的登记表，同一进程内同一目录只读取一次文件
func openPermissionDeniedRegistry(directory string, requests *requestRegistry) *permissionDeniedRegistry {
	if strings.TrimSpace(directory) == "" {
		return newPermissionDeniedRegistry("", requests)
	}
	path := filepath.Join(directory, permissionDeniedFileName)
	permissionDeniedRegistries.mu.Lock()
	defer permissionDeniedRegistries.mu.Unlock()
	if registry := permissionDeniedRegistries.byPath[path]; registry != nil {
		return registry
	}
	registry := newPermissionDeniedRegistry(directory, requests)
	permissionDeniedRegistries.byPath[path] = registry
	return registry
}

// newPermissionDeniedRegistry 创建登记表并读取账户目录下保存的记录；directory 为空时只保存在内存中
func newPermissionDeniedRegistry(directory string, requests *requestRegistry) *permissionDeniedRegistry {
	registry := &permissionDeniedRegistry{
		requests: requests, accounts: make(map[string]*permissionDeniedAccount),
		created: make(map[string]uint64), revoked: make(map[permissionDeniedRevokeKey]permissionDeniedRevoke),
	}
	if strings.TrimSpace(directory) == "" {
		return registry
	}
	registry.path = filepath.Join(directory, permissionDeniedFileName)
	if err := registry.load(); err != nil && requests != nil {
		requests.log("service", "WARN", fmt.Sprintf("403 无权限账户记录读取失败，重新开始记录 | 错误=%v", err))
	}
	return registry
}

func (registry *permissionDeniedRegistry) load() error {
	data, err := os.ReadFile(registry.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var stored permissionDeniedFile
	if err := json.Unmarshal(data, &stored); err != nil {
		return err
	}
	for accountID, account := range stored.Accounts {
		if account == nil {
			continue
		}
		for modelID, model := range account.Models {
			if model == nil || len(model.Channels) == 0 {
				delete(account.Models, modelID)
				continue
			}
			// 重启前刚登记的条目在号池级 403 判定成立后同样要能撤销
			registry.created[modelID]++
		}
		if len(account.Models) > 0 {
			registry.accounts[accountID] = account
		}
	}
	return nil
}

// record 登记一次 403 无权限：账户在该模型该通道上返回了 403。identity 为账户当前登录签名 Cookie 的指纹（见 permissionDeniedAccount.Identity），
// 为空时保留之前记下的。不带请求来源（见 recordRequest）
func (registry *permissionDeniedRegistry) record(
	accountID string, modelID string, channel aistudio.Channel, message string, identity string, now time.Time,
) {
	registry.recordRequest(accountID, modelID, channel, message, identity, now, nil)
}

// recordRequest 与 record 相同，另记下这次 403 的请求来源（last 为空时清空之前记下的）
func (registry *permissionDeniedRegistry) recordRequest(
	accountID string, modelID string, channel aistudio.Channel, message string, identity string, now time.Time,
	last *permissionDeniedRequest,
) {
	if registry == nil || accountID == "" || modelID == "" {
		return
	}
	message = strings.TrimSpace(message)
	if runes := []rune(message); len(runes) > permissionDeniedMessageLimit {
		message = string(runes[:permissionDeniedMessageLimit]) + "…"
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	account := registry.accounts[accountID]
	if account == nil {
		account = &permissionDeniedAccount{Models: make(map[string]*permissionDeniedModel)}
		registry.accounts[accountID] = account
	}
	if identity != "" {
		account.Identity = identity
	}
	model := account.Models[modelID]
	if model == nil {
		model = &permissionDeniedModel{FirstAt: now}
		account.Models[modelID] = model
		registry.created[modelID]++
	}
	if !slices.Contains(model.Channels, string(channel)) {
		model.Channels = append(model.Channels, string(channel))
		slices.Sort(model.Channels)
	}
	model.LastAt = now
	model.Count++
	model.Message = message
	model.LastRequest = last
	registry.scheduleSaveLocked()
}

// succeeded 与 succeededAt 相同，成功的租约取得时刻为现在（测试与没有租约的调用）
func (registry *permissionDeniedRegistry) succeeded(accountID string, modelID string, channel aistudio.Channel) bool {
	return registry.succeededAt(accountID, modelID, channel, time.Now())
}

// succeededAt 账户在该模型该通道上请求成功（checkedAt 为这次成功的租约取得的时刻）：清除这个通道的登记，模型的通道都清除后清除该模型。
// 账户的登记里有账户级的 403（需要验证账号，见 accountLevelPermissionDenied）时按 verifyModelsLocked 分两种：
//   - 账户已通过验证：需要验证的模型有 verifyAccountWideModels 个及以上（整户）时任一模型成功，只有一个模型时这个模型本身成功，
//     而且这次成功的租约取得得比最近一次需要验证账号的 403 晚——清除全部登记并返回 true（调用方清除它全部 403 冷却与暂停）；
//   - 其余情况（只有一个模型时别的模型成功：那个模型仍需验证；租约在最近一次需要验证账号的 403 之前就取得了：较晚的 403 为准）
//     只按通道清除这次成功的模型的普通 403 登记，需要验证账号的条目不动，返回 false。
//
// 原先只要有账户级条目，任一模型成功（含 403 之前就已发出、之后才结束的请求）都清除全部登记与暂停：只在一个模型上要求验证的账户
// 被别的模型的成功解除，又被调度、再 403、再释放 Worker。在每个成功的请求上调用：先在读锁下判断这次成功要不要改登记，
// 什么都不改时（没有登记；单个模型需要验证的账户在别的模型上成功、这个通道没有普通 403 条目——这类账户照常服务其他模型，
// 是最常见的情况）只走读锁，不与其他成功的请求争用；要改时再取写锁重新核对。
// 这个模型这个通道保存的冷却档位（见 permissionDeniedLevel）随成功一并删掉，与内存里的档位同时清零（forbiddenTracker.resetModel）
func (registry *permissionDeniedRegistry) succeededAt(accountID string, modelID string, channel aistudio.Channel, checkedAt time.Time) bool {
	if registry == nil {
		return false
	}
	registry.mu.RLock()
	verified, index, removable := registry.successChangeLocked(accountID, modelID, channel, checkedAt)
	leveled := registry.levelListedLocked(accountID, modelID, channel)
	registry.mu.RUnlock()
	if !verified && !removable && !leveled {
		return false
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	// 释放读锁后可能已被其他请求改过，重新判断
	if verified, index, removable = registry.successChangeLocked(accountID, modelID, channel, checkedAt); verified {
		delete(registry.accounts, accountID)
		registry.scheduleSaveLocked()
		return true
	}
	// 需要验证账号的条目（不按通道清除）同样删掉这个通道的档位：内存里的档位在每次成功时都清零
	if leveled = registry.forgetLevelLocked(accountID, modelID, channel); leveled && !removable {
		registry.scheduleSaveLocked()
	}
	if !removable {
		return false
	}
	account := registry.accounts[accountID]
	model := account.Models[modelID]
	model.Channels = slices.Delete(model.Channels, index, index+1)
	if len(model.Channels) == 0 {
		delete(account.Models, modelID)
	}
	if len(account.Models) == 0 {
		delete(registry.accounts, accountID)
	}
	registry.scheduleSaveLocked()
	return false
}

// successChangeLocked 判断账户在该模型该通道上的这次成功要怎样改登记（规则见 succeededAt）：verified 为账户已通过验证、清除全部登记；
// 否则 removable 为这个通道有普通 403 条目（不是需要验证账号的）、按通道清除，index 为它在 Channels 里的位置。
// 这个模型要求验证账号、这次成功却不足以说明已经验证（只有一个模型时别的模型成功，或租约早于最近一次需要验证账号的 403）时
// 保留它的登记。调用方持有 mu（读锁即可）
func (registry *permissionDeniedRegistry) successChangeLocked(
	accountID string, modelID string, channel aistudio.Channel, checkedAt time.Time,
) (verified bool, index int, removable bool) {
	index, listed := registry.channelIndexLocked(accountID, modelID, channel)
	if registry.accountLevelLocked(accountID) {
		if models, lastAt := registry.verifyModelsLocked(accountID); len(models) > 0 && checkedAt.After(lastAt) &&
			(len(models) >= verifyAccountWideModels || slices.Contains(models, normalizeGuardModel(modelID))) {
			return true, 0, false
		}
	}
	if !listed || accountLevelPermissionDenied(registry.accounts[accountID].Models[modelID].Message) {
		return false, 0, false
	}
	return false, index, true
}

// levelListedLocked 判断账户在该模型该通道上保存了冷却档位；调用方持有 mu（读锁即可）
func (registry *permissionDeniedRegistry) levelListedLocked(accountID string, modelID string, channel aistudio.Channel) bool {
	account := registry.accounts[accountID]
	if account == nil {
		return false
	}
	model := account.Models[modelID]
	if model == nil {
		return false
	}
	_, exists := model.Levels[string(channel)]
	return exists
}

// forgetLevelLocked 删掉账户在该模型该通道上保存的冷却档位，返回是否删了；调用方持有 mu（写锁）
func (registry *permissionDeniedRegistry) forgetLevelLocked(accountID string, modelID string, channel aistudio.Channel) bool {
	if !registry.levelListedLocked(accountID, modelID, channel) {
		return false
	}
	model := registry.accounts[accountID].Models[modelID]
	delete(model.Levels, string(channel))
	if len(model.Levels) == 0 {
		model.Levels = nil
	}
	return true
}

// setLevel 记下账户在该模型该通道上单模型 403 冷却的档位（level，at 为这次 403 的时间，until 为本档冷却的到期时间），随登记写盘、
// 启动时种回（见 seedForbiddenLevels）。只在已登记这个模型时记（生成路径在 forbiddenTracker.recordModel 之前已经登记过这次 403）
func (registry *permissionDeniedRegistry) setLevel(
	accountID string, modelID string, channel aistudio.Channel, level int, at time.Time, until time.Time,
) {
	if registry == nil || accountID == "" || modelID == "" || level <= 0 {
		return
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	account := registry.accounts[accountID]
	if account == nil {
		return
	}
	model := account.Models[modelID]
	if model == nil {
		return
	}
	if model.Levels == nil {
		model.Levels = make(map[string]permissionDeniedLevel, 1)
	}
	model.Levels[string(channel)] = permissionDeniedLevel{Level: level, At: at, Until: until}
	registry.scheduleSaveLocked()
}

// permissionDeniedLevelEntry 为登记里保存的一个冷却档位（见 levelEntries）
type permissionDeniedLevelEntry struct {
	accountID string
	modelID   string
	channel   aistudio.Channel
	level     permissionDeniedLevel
}

// levelEntries 返回登记里保存的全部冷却档位（启动时种回 forbiddenTracker，见 seedForbiddenLevels），按账户、模型、通道排序
func (registry *permissionDeniedRegistry) levelEntries() []permissionDeniedLevelEntry {
	if registry == nil {
		return nil
	}
	registry.mu.RLock()
	var entries []permissionDeniedLevelEntry
	for accountID, account := range registry.accounts {
		for modelID, model := range account.Models {
			if model == nil {
				continue
			}
			for channel, level := range model.Levels {
				entries = append(entries, permissionDeniedLevelEntry{
					accountID: accountID, modelID: modelID, channel: aistudio.Channel(channel), level: level,
				})
			}
		}
	}
	registry.mu.RUnlock()
	slices.SortFunc(entries, func(left, right permissionDeniedLevelEntry) int {
		if order := strings.Compare(left.accountID, right.accountID); order != 0 {
			return order
		}
		if order := strings.Compare(left.modelID, right.modelID); order != 0 {
			return order
		}
		return strings.Compare(string(left.channel), string(right.channel))
	})
	return entries
}

// accountLevelPermissionDenied 判断 403 原文是否说明是账户级的问题（需要验证账号：Your account must be verified …
// verify-account）：与具体模型无关，账户验证通过后任一模型都能成功
func accountLevelPermissionDenied(message string) bool {
	lower := strings.ToLower(message)
	return strings.Contains(lower, "verify-account") || strings.Contains(lower, "must be verified")
}

// planLimitedDenied 判断 403 原文是试用档的“订阅不含此模型”（Your Google AI subscription does not include access to this model.，
// 见 plan_limits.go）：不分大小写，含 subscription does not include access 即算。Google 换了措辞或语言时认不出，照旧走阶梯冷却
func planLimitedDenied(message string) bool {
	return strings.Contains(strings.ToLower(message), "subscription does not include access")
}

// verifyModels 返回账户登记里返回过账户级 403（需要验证账号，见 accountLevelPermissionDenied）的模型：按 normalizeGuardModel 归一、
// 去重、排序。登记按模型一条，同一模型的 Playground 与 Build 在同一条的 Channels 里，只算一个；不看条目新旧（登记不过期，
// 旧记录里在多个模型上要求验证的账户本来就是整户的）
func (registry *permissionDeniedRegistry) verifyModels(accountID string) []string {
	if registry == nil {
		return nil
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	models, _ := registry.verifyModelsLocked(accountID)
	return models
}

// verifyModelsLocked 与 verifyModels 相同，另外返回这些条目里最近一次 403 的时间；调用方持有 mu（读锁即可）
func (registry *permissionDeniedRegistry) verifyModelsLocked(accountID string) ([]string, time.Time) {
	account := registry.accounts[accountID]
	if account == nil {
		return nil, time.Time{}
	}
	var models []string
	var lastAt time.Time
	for modelID, model := range account.Models {
		if model == nil || !accountLevelPermissionDenied(model.Message) {
			continue
		}
		if normalized := normalizeGuardModel(modelID); !slices.Contains(models, normalized) {
			models = append(models, normalized)
		}
		if model.LastAt.After(lastAt) {
			lastAt = model.LastAt
		}
	}
	slices.Sort(models)
	return models, lastAt
}

// verifyEntries 返回登记里有账户级 403 的账户：每个账户的需要验证模型（原样的登记键，按 normalizeGuardModel 去重）与各自最近一次 403 的时间
func (registry *permissionDeniedRegistry) verifyEntries() map[string]map[string]time.Time {
	if registry == nil {
		return nil
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	result := make(map[string]map[string]time.Time)
	for accountID, account := range registry.accounts {
		if account == nil {
			continue
		}
		seen := make(map[string]string)
		for modelID, model := range account.Models {
			if model == nil || !accountLevelPermissionDenied(model.Message) {
				continue
			}
			entries := result[accountID]
			if entries == nil {
				entries = make(map[string]time.Time)
				result[accountID] = entries
			}
			normalized := normalizeGuardModel(modelID)
			if previous, duplicate := seen[normalized]; duplicate {
				// 同一模型的不同写法（大小写、models/ 前缀）只算一个，保留较晚的一次（同时的取字典序在前的写法，每次结果一样）
				if model.LastAt.After(entries[previous]) || model.LastAt.Equal(entries[previous]) && modelID < previous {
					delete(entries, previous)
					entries[modelID] = model.LastAt
					seen[normalized] = modelID
				}
				continue
			}
			seen[normalized] = modelID
			entries[modelID] = model.LastAt
		}
	}
	return result
}

// accountLevelLocked 判断账户的登记里有没有账户级的 403；调用方持有 mu（读锁即可）
func (registry *permissionDeniedRegistry) accountLevelLocked(accountID string) bool {
	account := registry.accounts[accountID]
	if account == nil {
		return false
	}
	for _, model := range account.Models {
		if model != nil && accountLevelPermissionDenied(model.Message) {
			return true
		}
	}
	return false
}

// channelIndexLocked 返回账户在该模型上登记的通道下标；调用方持有 mu（读锁即可）
func (registry *permissionDeniedRegistry) channelIndexLocked(accountID string, modelID string, channel aistudio.Channel) (int, bool) {
	account := registry.accounts[accountID]
	if account == nil {
		return 0, false
	}
	model := account.Models[modelID]
	if model == nil {
		return 0, false
	}
	index := slices.Index(model.Channels, string(channel))
	return index, index >= 0
}

// dropSystemic 号池级 403 判定成立后撤销号池 scope 里该模型首次登记不早于 since 的全部条目，返回撤销的账户数：这些 403 是号池一侧的
// 问题，不是账户没有权限。原先只撤销号池级判定记着的最多 5 个账户：故障紧接着成功开始时，判定要等号池 forbiddenWindow 内没有成功
// 才成立，这之前每个 403 都按账户级登记，判定成立后列表里仍留下大批正常账户。更早就登记过的保留；账户是否属于号池按当前成员判断
// （权益与 ULTRA_INCLUDE_PRO 共同决定；一次取得 Ultra 号池成员的只读快照，只在需要扫描时取）
func (registry *permissionDeniedRegistry) dropSystemic(
	pool *aistudio.AccountPool, scope aistudio.PoolScope, modelID string, since time.Time,
) int {
	if registry == nil {
		return 0
	}
	key := permissionDeniedRevokeKey{pool: scope, modelID: modelID}
	registry.mu.RLock()
	created := registry.created[modelID]
	previous, revoked := registry.revoked[key]
	registry.mu.RUnlock()
	if created == 0 || revoked && previous.created == created && !since.Before(previous.since) {
		return 0
	}
	inPool := poolMembership(pool, scope)
	registry.mu.Lock()
	defer registry.mu.Unlock()
	dropped := 0
	for accountID, account := range registry.accounts {
		model := account.Models[modelID]
		// 需要验证账号的条目不撤销：号池级判定本来就不计它们（见 runtime 的 verifyRequired），撤销只会留下没有登记的长期暂停；
		// 订阅不含此模型（试用档）的条目在 TRIAL_PLAN_MODE 不是 off 时同样不撤销：它是账号自己的订阅，不参与号池级判定（见 plan_limits.go）；
		// off 时它照旧参与判定，与改动前一样撤销
		if model == nil || model.FirstAt.Before(since) || inPool != nil && !inPool(accountID) || accountLevelPermissionDenied(model.Message) ||
			planLimitedDenied(model.Message) && pool.PlanLimitsActive() {
			continue
		}
		delete(account.Models, modelID)
		if len(account.Models) == 0 {
			delete(registry.accounts, accountID)
		}
		dropped++
	}
	registry.revoked[key] = permissionDeniedRevoke{created: registry.created[modelID], since: since}
	if dropped > 0 {
		registry.scheduleSaveLocked()
	}
	return dropped
}

// poolMembership 返回判断账户当前是否属于号池的函数；不限号池或没有账户池时为空（不限）。
// 按账户所在分区是否在号池内判断：/pro 的号池级 403 只撤销 Pro 账户的登记，普通号池与 Ultra 号池（PRO_POOL=true、
// ULTRA_EXCLUSIVE=false 时的普通路径）不含 Pro 账户
func poolMembership(pool *aistudio.AccountPool, scope aistudio.PoolScope) func(string) bool {
	if pool == nil || scope == aistudio.PoolScopeAll {
		return nil
	}
	members := pool.PartitionMembers()
	return func(accountID string) bool {
		return scope.Contains(members.Of(accountID))
	}
}

// identityOf 返回账户登记时记下的登录签名指纹，以及账户是否在登记表里
func (registry *permissionDeniedRegistry) identityOf(accountID string) (string, bool) {
	if registry == nil {
		return "", false
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	account := registry.accounts[accountID]
	if account == nil {
		return "", false
	}
	return account.Identity, true
}

// setIdentity 更新账户记下的登录签名指纹（本服务自己续签换掉了登录签名 Cookie）；账户不在登记表里时什么都不做
func (registry *permissionDeniedRegistry) setIdentity(accountID string, identity string) {
	if registry == nil || identity == "" {
		return
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	account := registry.accounts[accountID]
	if account == nil || account.Identity == identity {
		return
	}
	account.Identity = identity
	registry.scheduleSaveLocked()
}

// identities 返回登记表里的全部账户与登记时记下的登录签名指纹
func (registry *permissionDeniedRegistry) identities() map[string]string {
	if registry == nil {
		return nil
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	identities := make(map[string]string, len(registry.accounts))
	for accountID, account := range registry.accounts {
		identities[accountID] = account.Identity
	}
	return identities
}

// accountLevelLastAt 返回登记里有账户级 403（需要验证账号，见 accountLevelPermissionDenied）的账户，以及其中账户级条目最近一次 403 的时间
func (registry *permissionDeniedRegistry) accountLevelLastAt() map[string]time.Time {
	if registry == nil {
		return nil
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	result := make(map[string]time.Time)
	for accountID, account := range registry.accounts {
		if account == nil {
			continue
		}
		for _, model := range account.Models {
			if model == nil || !accountLevelPermissionDenied(model.Message) {
				continue
			}
			if last, seen := result[accountID]; !seen || model.LastAt.After(last) {
				result[accountID] = model.LastAt
			}
		}
	}
	return result
}

// latestSince 返回账户登记里 since 之后最近一次 403 的原文；没有时 ok 为假
func (registry *permissionDeniedRegistry) latestSince(accountID string, since time.Time) (string, bool) {
	if registry == nil {
		return "", false
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	account := registry.accounts[accountID]
	if account == nil {
		return "", false
	}
	var latest *permissionDeniedModel
	for _, model := range account.Models {
		if model != nil && model.LastAt.After(since) && (latest == nil || model.LastAt.After(latest.LastAt)) {
			latest = model
		}
	}
	if latest == nil {
		return "", false
	}
	return latest.Message, true
}

// clearAccount 清除账户的全部登记，返回清除的模型数
func (registry *permissionDeniedRegistry) clearAccount(accountID string) int {
	if registry == nil {
		return 0
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	account := registry.accounts[accountID]
	if account == nil {
		return 0
	}
	delete(registry.accounts, accountID)
	registry.scheduleSaveLocked()
	return len(account.Models)
}

// clear 清除指定账户（all 为真时为全部账户）的登记，返回清除的账户 ID（登记表里的写法，即账户池的账户 ID）。账户 ID 不区分大小写：
// 从磁盘导入的账户以目录名为 ID，不一定是小写，按原样精确匹配不到时再与登记表里的 ID 逐个按 strings.EqualFold 比较
func (registry *permissionDeniedRegistry) clear(accountIDs []string, all bool) []string {
	if registry == nil {
		return nil
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	var cleared []string
	if all {
		cleared = make([]string, 0, len(registry.accounts))
		for accountID := range registry.accounts {
			cleared = append(cleared, accountID)
		}
		clear(registry.accounts)
	} else {
		unmatched := make([]string, 0)
		for _, accountID := range accountIDs {
			if _, exists := registry.accounts[accountID]; exists {
				delete(registry.accounts, accountID)
				cleared = append(cleared, accountID)
			} else {
				unmatched = append(unmatched, accountID)
			}
		}
		if len(unmatched) > 0 {
			for accountID := range registry.accounts {
				if slices.ContainsFunc(unmatched, func(requested string) bool { return strings.EqualFold(requested, accountID) }) {
					delete(registry.accounts, accountID)
					cleared = append(cleared, accountID)
				}
			}
		}
	}
	if len(cleared) > 0 {
		registry.scheduleSaveLocked()
	}
	sort.Strings(cleared)
	return cleared
}

// permissionDeniedEntry 为列表中的一个账户；Models 按最近一次 403 从新到旧排列
type permissionDeniedEntry struct {
	accountID string
	models    []permissionDeniedModelEntry
	count     int
	firstAt   time.Time
	lastAt    time.Time
}

type permissionDeniedModelEntry struct {
	modelID string
	model   permissionDeniedModel
}

// list 返回全部登记，按最近一次 403 从新到旧排列
func (registry *permissionDeniedRegistry) list() []permissionDeniedEntry {
	if registry == nil {
		return nil
	}
	registry.mu.RLock()
	entries := make([]permissionDeniedEntry, 0, len(registry.accounts))
	for accountID, account := range registry.accounts {
		entry := permissionDeniedEntry{accountID: accountID, models: make([]permissionDeniedModelEntry, 0, len(account.Models))}
		for modelID, model := range account.Models {
			copied := *model
			copied.Channels = slices.Clone(model.Channels)
			copied.Levels = maps.Clone(model.Levels)
			entry.models = append(entry.models, permissionDeniedModelEntry{modelID: modelID, model: copied})
			entry.count += model.Count
			if entry.firstAt.IsZero() || model.FirstAt.Before(entry.firstAt) {
				entry.firstAt = model.FirstAt
			}
			if model.LastAt.After(entry.lastAt) {
				entry.lastAt = model.LastAt
			}
		}
		entries = append(entries, entry)
	}
	registry.mu.RUnlock()
	for _, entry := range entries {
		sort.Slice(entry.models, func(left int, right int) bool {
			if !entry.models[left].model.LastAt.Equal(entry.models[right].model.LastAt) {
				return entry.models[left].model.LastAt.After(entry.models[right].model.LastAt)
			}
			return entry.models[left].modelID < entry.models[right].modelID
		})
	}
	sort.Slice(entries, func(left int, right int) bool {
		if !entries[left].lastAt.Equal(entries[right].lastAt) {
			return entries[left].lastAt.After(entries[right].lastAt)
		}
		return entries[left].accountID < entries[right].accountID
	})
	return entries
}

func (registry *permissionDeniedRegistry) scheduleSaveLocked() {
	registry.dirty = true
	if registry.path == "" || registry.saveTimer != nil {
		return
	}
	registry.saveTimer = time.AfterFunc(permissionDeniedSaveDelay, registry.save)
}

// save 合并几秒内的多次变化后写一次文件。锁内只复制一份快照（复制在读锁下进行，成功请求的查表不必等它），编码与写盘在锁外：
// 登记表可能有上万个账户，原先在锁内编码整张表，每次写文件都让所有成功的请求等上百毫秒
func (registry *permissionDeniedRegistry) save() {
	_ = registry.saveErr()
}

// saveErr 为 save 的实现，另外返回写盘的错误（没有待写的变化时为 nil；失败时照样记 WARN、保留待写标记）
func (registry *permissionDeniedRegistry) saveErr() error {
	registry.saveMu.Lock()
	defer registry.saveMu.Unlock()
	registry.mu.Lock()
	registry.saveTimer = nil
	if !registry.dirty || registry.path == "" {
		registry.mu.Unlock()
		return nil
	}
	// 先清除标记再复制：两步之间的变化会被这份快照带上，并重新标记、稍后再写一次，不会丢失
	registry.dirty = false
	path := registry.path
	encode := registry.encode
	registry.mu.Unlock()
	registry.mu.RLock()
	snapshot := registry.snapshotLocked()
	registry.mu.RUnlock()
	if encode == nil {
		encode = func(file permissionDeniedFile) ([]byte, error) { return json.MarshalIndent(file, "", "  ") }
	}
	data, err := encode(permissionDeniedFile{Accounts: snapshot})
	if err == nil {
		err = writeFileAtomic(path, append(data, '\n'), 0o600)
	}
	if err == nil {
		return nil
	}
	// 没写成：变化仍在内存，重新标记，下一次变化或停止服务、关闭时的 flush 再写（原先标记已清除，关闭时不再写，这批登记重启后丢失）
	registry.mu.Lock()
	registry.dirty = true
	registry.mu.Unlock()
	if registry.requests != nil {
		registry.requests.log("service", "WARN", fmt.Sprintf("403 无权限账户记录保存失败 | 错误=%v", err))
	}
	return err
}

// snapshotLocked 复制全部登记；调用方持有 mu（读锁即可）
func (registry *permissionDeniedRegistry) snapshotLocked() map[string]*permissionDeniedAccount {
	snapshot := make(map[string]*permissionDeniedAccount, len(registry.accounts))
	for accountID, account := range registry.accounts {
		copied := &permissionDeniedAccount{Identity: account.Identity, Models: make(map[string]*permissionDeniedModel, len(account.Models))}
		for modelID, model := range account.Models {
			modelCopy := *model
			modelCopy.Channels = slices.Clone(model.Channels)
			// 档位表在锁外编码：深拷贝，之后的 setLevel 不与编码同时读写同一个 map
			modelCopy.Levels = maps.Clone(model.Levels)
			copied.Models[modelID] = &modelCopy
		}
		snapshot[accountID] = copied
	}
	return snapshot
}

// flush 立即写入还没保存的变化（生成服务关闭时调用）
func (registry *permissionDeniedRegistry) flush() {
	_ = registry.flushErr()
}

// flushErr 同 flush，另外返回写盘的错误（多服务器迁入时这份登记必须落盘，见 cluster_bundle.go）
func (registry *permissionDeniedRegistry) flushErr() error {
	if registry == nil {
		return nil
	}
	registry.mu.Lock()
	if registry.saveTimer != nil {
		registry.saveTimer.Stop()
		registry.saveTimer = nil
	}
	registry.mu.Unlock()
	return registry.saveErr()
}

// forgetPermissionDenied 认证文件更新（外部更新、浏览器登录、重新导入）后清除账户的 403 无权限状态：登记表里的条目、
// 单模型 403 冷却与多模型 403 暂停（按冷却原因识别，额度等其他冷却不动）、冷却档位与连续 403 计数。没有同意 Google 政策的账户
// 重新获取认证文件上传后立即重新参与调度，不必等冷却到期（第三档要到太平洋时间次日零点）；新的认证文件仍然 403 时会重新登记
func (service *trackedService) forgetPermissionDenied(accountID string, source string) {
	if service == nil {
		return
	}
	// 新的认证文件同样可能是组织重新开放了 AI Studio 之后（或换了号）重新获取的：一并清除组织停用状态（见 org_disabled.go）
	service.forgetOrgDisabled(accountID, source)
	service.clearPermissionDeniedState(accountID, source)
}

// clearPermissionDeniedState 清除账户的 403 无权限登记、冷却与暂停（不动组织停用）：认证文件更新与手动验证通过时调用。
// 返回清除的冷却条数；清掉了冷却时账户列表与冷却列表随下一次合并推送更新（见 publishModelAccess、publishCooldowns），
// 管理页上的手动操作要立即看到的另调 publishCooldownsNow
func (service *trackedService) clearPermissionDeniedState(accountID string, source string) int {
	if service == nil {
		return 0
	}
	models := service.permissionDenied.clearAccount(accountID)
	service.forbidden.forgetAccount(accountID)
	cooldowns := 0
	if service.pool != nil {
		cleared, err := service.pool.ClearCooldownsMatching(accountID, forbiddenCooldown)
		if err != nil && service.requests != nil {
			service.requests.log(accountID, "WARN", fmt.Sprintf("清除 403 无权限冷却失败 | 来源=%s | 错误=%s", source, strings.TrimSpace(err.Error())))
		}
		cooldowns = cleared
	}
	if models == 0 && cooldowns == 0 {
		return 0
	}
	if service.requests != nil {
		head := "认证文件已更新"
		if source == "账户验证" {
			head = "账户验证通过"
		}
		service.requests.log(accountID, "INFO", fmt.Sprintf(
			"%s，清除 403 无权限记录与冷却 | 来源=%s | 记录模型=%d | 冷却=%d", head, source, models, cooldowns,
		))
	}
	if cooldowns > 0 {
		service.publishCooldowns()
	}
	return cooldowns
}

// permissionDeniedSucceeded 账户在该模型该通道上请求成功（checkedAt 为这次成功的租约取得的时刻）：清除对应的 403 登记；账户已通过验证
// （见 permissionDeniedRegistry.succeededAt：整户时任一模型、单个模型时这个模型本身，租约晚于最近一次需要验证账号的 403）时清除全部登记，
// 并清除它全部 403 冷却与暂停，账户已在官网完成验证后立即重新参与这些模型的调度。只在一个模型上要求验证的账户，别的模型成功不解除它
func (service *trackedService) permissionDeniedSucceeded(accountID string, modelID string, channel aistudio.Channel, checkedAt time.Time) {
	if service == nil {
		return
	}
	// 试用档记录（订阅不含此模型）：这一格成功即清（见 plan_limits.go）
	service.planLimitSucceeded(accountID, modelID, channel, checkedAt)
	if !service.permissionDenied.succeededAt(accountID, modelID, channel, checkedAt) {
		return
	}
	service.forbidden.forgetAccount(accountID)
	cooldowns := 0
	if service.pool != nil {
		cooldowns, _ = service.pool.ClearCooldownsMatching(accountID, forbiddenCooldown)
	}
	if service.requests != nil {
		service.requests.log(accountID, "INFO", fmt.Sprintf(
			"账户已通过验证（请求成功），清除需要验证账号的 403 记录与冷却 | 模型=%s | 冷却=%d", modelID, cooldowns,
		))
	}
	if cooldowns > 0 {
		service.publishModelAccess()
	}
}

// recordPermissionDenied 登记账户在该模型该通道上的一次 403 无权限，同时记下账户当前登录签名 Cookie 的指纹与这次的请求来源
// （last，见 permissionDeniedRequestOf；为空时不记）。账户最近一次重新上传认证文件后验证通过（已恢复）时，把那次的结果改记为
// 仍需验证或仍有 403（见 accountOnboarder.noteForbidden）
func (service *trackedService) recordPermissionDenied(
	accountID string, modelID string, channel aistudio.Channel, message string, now time.Time, last *permissionDeniedRequest,
) {
	if service == nil || service.permissionDenied == nil {
		return
	}
	identity := ""
	if service.pool != nil {
		identity, _ = service.pool.LoginIdentity(accountID)
	}
	service.permissionDenied.recordRequest(accountID, modelID, channel, message, identity, now, last)
	service.reauthOnboard.Load().noteForbidden(accountID, message, now)
}

// reauthForbiddenSince 返回账户在 since（重新上传认证文件、清除旧判定的时间）之后是否又返回过 403：登记表里有 since 之后的 403 时
// 按最近一次的原文，需要验证账号（账户级）为仍需验证、其余为仍有 403；登记表没有、冷却里却有生效的需要验证账号暂停或 403 冷却时
// （重新上传时已全部清除，有就是之后写的）按冷却原因。都没有时返回空
func (service *trackedService) reauthForbiddenSince(accountID string, since time.Time) (string, string) {
	if service == nil {
		return "", ""
	}
	if message, ok := service.permissionDenied.latestSince(accountID, since); ok {
		if accountLevelPermissionDenied(message) {
			return reauthVerifyRequired, authRequiredCauseSummary(errors.New(message))
		}
		return reauthForbidden, authRequiredCauseSummary(errors.New(message))
	}
	if service.pool == nil {
		return "", ""
	}
	status, ok := service.pool.StatusOf(accountID)
	if !ok {
		return "", ""
	}
	now := time.Now()
	outcome, reason := "", ""
	for scope, cooldown := range status.Cooldowns {
		if !cooldown.Active(now) || !forbiddenCooldown(scope, cooldown) {
			continue
		}
		if verifyCooldown(scope, cooldown) {
			return reauthVerifyRequired, cooldown.Reason
		}
		outcome, reason = reauthForbidden, cooldown.Reason
	}
	return outcome, reason
}

// dropSystemicPermissionDenied 号池级 403 判定成立后撤销号池里该模型的登记：起点为号池里该模型最近一次成功的时间
// （见 forbiddenTracker.systemicSince），之后登记的账户都没有别的成功能证明是它自己没有权限
func (service *trackedService) dropSystemicPermissionDenied(scope aistudio.PoolScope, modelID string, now time.Time) {
	if service == nil || service.permissionDenied == nil {
		return
	}
	since := service.forbidden.systemicSince(scope, modelID, now)
	if dropped := service.permissionDenied.dropSystemic(service.pool, scope, modelID, since); dropped > 0 && service.requests != nil {
		service.requests.log("service", "INFO", fmt.Sprintf(
			"号池级 403 判定成立，撤销 403 无权限账户记录 | 模型=%s | 账户=%d | 起点=%s", modelID, dropped, since.Format(time.RFC3339),
		))
	}
}

// reconcilePermissionDenied 在启动时（账户池与登记表都已载入后）对照登记表与账户池。认证文件更新原先只由运行中的账户目录扫描发现，
// 扫描第一次看到的文件只记作基准：服务停止期间按说明覆盖了认证文件，启动后账户仍然列着、403 冷却（会持久化，第三档到太平洋时间
// 次日零点）也还在。这里把登录签名 Cookie 的指纹与登记时不同的账户按认证文件更新处理（清除登记、403 冷却与暂停），返回这些账户
// （新账户自动处理队列建好后加入验证，见 reconcileAuthFiles）；不在账户池里的账户（服务停止期间删除了目录）的登记直接清除
func (service *trackedService) reconcilePermissionDenied() []string {
	if service == nil || service.pool == nil || service.permissionDenied == nil {
		return nil
	}
	missing := 0
	var updated []string
	for accountID, identity := range service.permissionDenied.identities() {
		current, exists := service.pool.LoginIdentity(accountID)
		switch {
		case !exists:
			if service.permissionDenied.clearAccount(accountID) > 0 {
				missing++
			}
		case identity != "" && current != identity:
			service.forgetPermissionDenied(accountID, "启动时发现认证文件已更新")
			updated = append(updated, accountID)
		}
	}
	if missing > 0 && service.requests != nil {
		service.requests.log("service", "INFO", fmt.Sprintf("清除已不在账户池中的账户的 403 无权限记录 | 账户=%d", missing))
	}
	return updated
}

// forbiddenSeedCounts 为启动时种回 403 冷却档位的计数（见 seedForbiddenLevels）：scopes 为种回的作用域（账户、通道与模型）数，
// second、third 为其中第 2 档与第 3 档及以上的个数
type forbiddenSeedCounts struct {
	scopes, second, third int
}

// seedForbiddenLevels 在启动时（reconcilePermissionDenied 之后：登录签名变了、账户已删除的登记已经清除）把 403 登记里保存的单模型冷却档位
// （见 permissionDeniedLevel）种回 forbiddenTracker：最近一次 403 在 forbiddenModelWindow（24 小时）内或本档冷却还没到期的才种回，
// 更早的本来就从第 1 档重新计（见 recordModel）。随后按服务停止期间重新上传清除登记的账户（reconcileAuthFiles → forgetPermissionDenied）
// 档位一并清零。进程内重建生成服务时登记表在进程内共用，新一代同样种回。有种回时写一行汇总（持久）
func (service *trackedService) seedForbiddenLevels(now time.Time) forbiddenSeedCounts {
	var counts forbiddenSeedCounts
	if service == nil || service.permissionDenied == nil || service.forbidden == nil {
		return counts
	}
	for _, entry := range service.permissionDenied.levelEntries() {
		level := entry.level
		if now.Sub(level.At) > forbiddenModelWindow && !now.Before(level.Until) {
			continue
		}
		scope := aistudio.ChannelCooldownScope(entry.channel, entry.modelID)
		if !service.forbidden.seed(entry.accountID, scope, level.Level, level.At, level.Until) {
			continue
		}
		counts.scopes++
		switch {
		case level.Level >= 3:
			counts.third++
		case level.Level == 2:
			counts.second++
		}
	}
	if counts.scopes > 0 && service.requests != nil {
		// 持久行：启动时控制台队列可能还没有消费者
		service.requests.logDurable("service", "INFO", fmt.Sprintf(
			"启动时恢复 403 冷却档位 | 作用域=%d | 第 2 档=%d | 第 3 档及以上=%d", counts.scopes, counts.second, counts.third,
		))
	}
	return counts
}

// verifyReconcileCounts 为启动时整理需要验证账号的暂停的各项计数（见 reconcileVerifyRequiredPauses），汇总行只写计数、不写账户
type verifyReconcileCounts struct {
	moved, kept, accountWritten, modelWritten, modelExisting, orphan, expired, stale, failed int
}

// reconcileVerifyRequiredPauses 在启动时（reconcilePermissionDenied 之后、首次预热之前）按登记整理需要验证账号的暂停，返回计数：
// 登记里账户级 403（需要验证账号）只在一个模型上的账户只暂停这个模型，两个及以上模型的整户暂停（与生成路径同一规则，见 verifyAccountWideModels）。
//   - 两个及以上模型：整户暂停生效的保留；没有生效的补写整户暂停（期限从这些条目最近一次 403 的时间起算 verifyRequiredPause，
//     已到期的不补，超过 now+verifyRequiredPause 的截到它；检查时间用最近一次 403 的时间、晚于 now 时截到 now，之后全局作用域
//     有更晚的记录时不补写，与原先的补写规则相同）；
//   - 只有一个模型 M：整户暂停生效的改为 M 上的单个模型需要验证（MoveVerifyPauseToModel：恢复时间沿用原暂停，同一次写盘先写后删）；
//     没有整户暂停、M 上已有生效的单个模型冷却的不动；都没有的按同样的期限与检查时间规则补写 M 的单个模型冷却；
//   - 登记里没有账户级条目、整户暂停却生效（旧版本点过“清除记录”留下的、其他进程写入的）：不动，计入“没有登记的整户暂停”。
//
// 只按内存判断（VerifyRequiredPaused、ModelVerifyCooled），只对要改的账户写盘。已知的不精确：每个模型只存最后一条原文，
// 旧版本撤销号池级 403 时也删过 verify 条目，原本在多个模型上要求验证的账户可能只剩一个模型的条目、被改成单个模型——
// 代价是在另一个模型上白试一次，随即重新整户暂停并释放 Worker
func (service *trackedService) reconcileVerifyRequiredPauses(now time.Time) verifyReconcileCounts {
	var counts verifyReconcileCounts
	if service == nil || service.pool == nil || service.permissionDenied == nil {
		return counts
	}
	entries := service.permissionDenied.verifyEntries()
	accountIDs := make([]string, 0, len(entries))
	for accountID := range entries {
		accountIDs = append(accountIDs, accountID)
	}
	slices.Sort(accountIDs)
	limit := now.Add(verifyRequiredPause)
	window := func(last time.Time) (time.Time, time.Time, bool) {
		until := last.Add(verifyRequiredPause)
		if last.IsZero() || !until.After(now) {
			return time.Time{}, time.Time{}, false
		}
		if until.After(limit) {
			until = limit
		}
		checkedAt := last
		if checkedAt.After(now) {
			checkedAt = now
		}
		return until, checkedAt, true
	}
	fail := func(accountID string, err error) {
		counts.failed++
		if service.requests != nil {
			service.requests.log(accountID, "WARN", "启动时整理需要验证账号的暂停失败 | 错误="+strings.TrimSpace(err.Error()))
		}
	}
	for _, accountID := range accountIDs {
		models := entries[accountID]
		paused := service.pool.VerifyRequiredPaused(accountID)
		if len(models) >= verifyAccountWideModels {
			if paused {
				counts.kept++
				continue
			}
			var last time.Time
			for _, at := range models {
				if at.After(last) {
					last = at
				}
			}
			until, checkedAt, ok := window(last)
			if !ok {
				counts.expired++
				continue
			}
			write, err := service.pool.TryMarkCooldownIfGeneration(
				accountID, "", service.pool.ModelAccessGeneration(accountID), checkedAt, until, verifyRequiredPauseReason,
			)
			switch {
			case errors.Is(err, aistudio.ErrAccountNotFound):
			case err != nil:
				fail(accountID, err)
			case write == aistudio.CooldownWritten || write == aistudio.CooldownKeptLater:
				counts.accountWritten++
			default:
				counts.stale++
			}
			continue
		}
		var modelID string
		var last time.Time
		for id, at := range models {
			modelID, last = id, at
		}
		if paused {
			moved, err := service.pool.MoveVerifyPauseToModel(accountID, modelID, now)
			switch {
			case errors.Is(err, aistudio.ErrAccountNotFound):
			case err != nil:
				fail(accountID, err)
			case moved:
				counts.moved++
			}
			continue
		}
		if _, cooled := service.pool.ModelVerifyCooled(accountID, modelID); cooled {
			counts.modelExisting++
			continue
		}
		until, checkedAt, ok := window(last)
		if !ok {
			counts.expired++
			continue
		}
		written, _, err := service.pool.MarkModelVerifyCooldownIfGeneration(
			accountID, modelID, service.pool.ModelAccessGeneration(accountID), checkedAt, until,
		)
		switch {
		case errors.Is(err, aistudio.ErrAccountNotFound):
		case err != nil:
			fail(accountID, err)
		case written > 0:
			counts.modelWritten++
		default:
			counts.stale++
		}
	}
	for _, accountID := range service.pool.AccountIDs() {
		if _, listed := entries[accountID]; !listed && service.pool.VerifyRequiredPaused(accountID) {
			counts.orphan++
		}
	}
	if counts.moved+counts.accountWritten+counts.modelWritten+counts.expired+counts.stale+counts.failed > 0 && service.requests != nil {
		// 持久行：启动时控制台队列可能还没有消费者
		service.requests.logDurable("service", "INFO", fmt.Sprintf(
			"启动时整理需要验证账号的暂停 | 整户暂停改为单个模型=%d | 整户暂停保留=%d | 补写整户暂停=%d | 补写单个模型=%d | 已有单个模型=%d"+
				" | 没有登记的整户暂停=%d | 最近一次 403 超过 %d 天=%d | 之后有更新的记录=%d | 失败=%d",
			counts.moved, counts.kept, counts.accountWritten, counts.modelWritten, counts.modelExisting,
			counts.orphan, int(verifyRequiredPause/(24*time.Hour)), counts.expired, counts.stale, counts.failed,
		))
	}
	if counts.moved+counts.accountWritten+counts.modelWritten > 0 {
		service.publishModelAccess()
	}
	return counts
}

// markModelVerifyRequired 处理生成请求只在一个模型上返回需要验证账号（已登记，见 recordPermissionDenied）：在 modelID 的 Playground 键与
// Build 键上写 verifyRequiredPause 的单个模型需要验证冷却（检查时间取现在：403 之前就取得、之后才成功的租约清不掉它，见
// aistudio.MarkModelVerifyCooldownIfGeneration），不写阶梯 403 冷却、不暂停整个账户、不释放也不淘汰 Worker（它还在服务其他模型）。
// 写入时写“账号冷却 | 类型=单个模型需要验证”，没有写入（目录代际变了、两个键都有更晚的记录）时写“账号冷却未写入”，调用方照样按已冷却换号
func (service *trackedService) markModelVerifyRequired(lease *aistudio.AccountLease, accountLabel string, modelID string) error {
	now := time.Now()
	until := now.Add(verifyRequiredPause)
	accountID := lease.Account().ID
	written, write, err := service.pool.MarkModelVerifyCooldownIfGeneration(accountID, modelID, lease.ModelAccessGeneration(), now, until)
	if err != nil {
		return err
	}
	if written == 0 {
		service.requests.log(accountLabel, "INFO", fmt.Sprintf(
			"账号冷却未写入 | 类型=单个模型需要验证 | 范围=%s | 原因=%s", modelID, write,
		))
		return nil
	}
	service.requests.log(accountLabel, "WARN", fmt.Sprintf(
		"账号冷却 | 类型=单个模型需要验证 | 范围=%s | 通道=playground、build | 恢复=验证通过、认证文件更新或清除 403 记录（最迟 %s）",
		modelID, until.Format(time.RFC3339),
	))
	service.publishModelAccess()
	return nil
}

// rotatingCookies 为 Google 用 Set-Cookie 定期轮换的会话 Cookie：同一登录会话里一直在变，每个进程都会把它们回写到认证文件
// （AccountLease.MergeSetCookieHeaders）
var rotatingCookies = map[string]struct{}{
	"__Secure-1PSIDTS": {}, "__Secure-3PSIDTS": {},
	"SIDCC": {}, "__Secure-1PSIDCC": {}, "__Secure-3PSIDCC": {},
}

// storageStateDigest 返回登录状态内容（Cookie、本地存储与扩展字段）的摘要，不计 rotatingCookies 与 aistudio.google.com 的 localStorage
// （aistudio.BrowserLocalStorageOrigin）。同一登录会话里重新导出认证文件时登录签名 Cookie 不变，只能按内容判断；本服务写回认证文件时
// 同时更新内存，磁盘上的内容与内存不同才是外部更新。这两项都是本服务自己会写回、在进程之间会变的内容，不计入：多个进程共用一个
// 账户目录时，另一个进程回写它们后磁盘与本进程内存不同，原先按重新上传处理，清除登记与 403 冷却、冷却档位从头计，每次回写都这样，
// 列表在进程之间来回出现。轮换 Cookie 由 MergeSetCookieHeaders 回写；AI Studio 的 localStorage 由 Worker 启动成功后回写
// （MergeBrowserLocalStorage，部署后第一次启动几乎每个账号都会改，之后页面改值时也会改）。只有这两项不同的重新导出因此发现不了。
// Cookie 按名称、域、路径（再按其余字段）排序后再摘要：内容相同、只是顺序不同的认证文件（换了导出工具、本服务合并 Set-Cookie 时
// 把更新的 Cookie 挪到末尾）不算变化；只影响摘要，不改文件
func storageStateDigest(state aistudio.StorageState) string {
	cookies := make([]aistudio.StateCookie, 0, len(state.Cookies))
	for _, cookie := range state.Cookies {
		if _, rotating := rotatingCookies[cookie.Name]; !rotating {
			cookies = append(cookies, cookie)
		}
	}
	slices.SortStableFunc(cookies, compareDigestCookies)
	state.Cookies = cookies
	origins := make([]aistudio.StorageOrigin, 0, len(state.Origins))
	for _, origin := range state.Origins {
		if origin.Origin != aistudio.BrowserLocalStorageOrigin {
			origins = append(origins, origin)
		}
	}
	state.Origins = origins
	data, err := json.Marshal(state)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}

// compareDigestCookies 为摘要排序 Cookie：先按名称、域（不分大小写）、路径，再按值与其余字段，相同内容不同顺序得到同一个摘要
func compareDigestCookies(left, right aistudio.StateCookie) int {
	if order := strings.Compare(left.Name, right.Name); order != 0 {
		return order
	}
	if order := strings.Compare(strings.ToLower(left.Domain), strings.ToLower(right.Domain)); order != 0 {
		return order
	}
	if order := strings.Compare(left.Path, right.Path); order != 0 {
		return order
	}
	return strings.Compare(fmt.Sprintf("%#v", left), fmt.Sprintf("%#v", right))
}

// PermissionDenied 返回 403 无权限账户列表，按最近一次 403 从新到旧排列
func (admin *runtimeAdmin) PermissionDenied(context.Context) ([]api.AdminPermissionDenied, error) {
	entries := admin.service.permissionDeniedEntries()
	result := make([]api.AdminPermissionDenied, 0, len(entries))
	// 一次加锁取得全部账户的显示名称：原先每个账户调用一次 StatusOf（每次都抢账户池的锁并构建完整状态），登记表有上万个账户时
	// 每次刷新列表都要抢上万次锁
	var labels map[string]string
	if admin.pool != nil && len(entries) > 0 {
		accountIDs := make([]string, 0, len(entries))
		for _, entry := range entries {
			accountIDs = append(accountIDs, entry.accountID)
		}
		labels = admin.pool.Labels(accountIDs)
	}
	for _, entry := range entries {
		label := entry.accountID
		if value := labels[entry.accountID]; value != "" {
			label = value
		}
		models := make([]api.AdminPermissionDeniedModel, 0, len(entry.models))
		for _, model := range entry.models {
			item := api.AdminPermissionDeniedModel{
				Model: model.modelID, Channels: model.model.Channels, Count: model.model.Count,
				FirstAt: model.model.FirstAt, LastAt: model.model.LastAt, Message: model.model.Message,
			}
			if last := model.model.LastRequest; last != nil {
				item.LastRequest = &api.AdminPermissionDeniedRequest{
					ID: last.ID, Path: last.Path, RequestedModel: last.RequestedModel,
					Messages: last.Messages, Images: last.Images, Files: last.Files,
				}
			}
			models = append(models, item)
		}
		result = append(result, api.AdminPermissionDenied{
			ID: entry.accountID, Label: label, Models: models, Count: entry.count,
			FirstAt: entry.firstAt, LastAt: entry.lastAt,
		})
	}
	return result, nil
}

// ClearPermissionDenied 按管理页的操作清除 403 无权限账户的登记，返回清除了登记的账户数与解除需要验证账号暂停的账户数。
// 冷却只解除需要验证账号的两种：指定的账户（all 时为号池里的全部账户）的整户暂停与单个模型需要验证（见 liftVerifyRequiredPauses），
// 登记表里没有它们时同样解除；单模型 403 阶梯冷却与多模型连续 403 的自动暂停不变。账户 ID 只去掉首尾空白，不转小写（与其他管理接口一致；从磁盘导入的
// 账户 ID 是目录名，可能带大写），匹配时不区分大小写（见 permissionDeniedRegistry.clear 与 matchPoolAccountIDs）
func (admin *runtimeAdmin) ClearPermissionDenied(
	ctx context.Context, input api.PermissionDeniedClearInput,
) (api.PermissionDeniedClearResult, error) {
	accountIDs := make([]string, 0, len(input.AccountIDs))
	for _, accountID := range input.AccountIDs {
		if accountID = strings.TrimSpace(accountID); accountID != "" {
			accountIDs = append(accountIDs, accountID)
		}
	}
	if !input.All && len(accountIDs) == 0 {
		return api.PermissionDeniedClearResult{}, &adminOperationError{status: http.StatusBadRequest, code: "invalid_request", message: "需要 account_ids 或 all"}
	}
	var registry *permissionDeniedRegistry
	if admin.service != nil {
		registry = admin.service.permissionDenied
	}
	// 订阅不含此模型（试用档）的条目：同时清这些账户这些模型的试用档记录（见 plan_limits.go），在清登记之前取出
	planModels := registry.planModels(accountIDs, input.All)
	cleared := registry.clear(accountIDs, input.All)
	if len(cleared) > 0 {
		admin.requests.log("auth", "INFO", fmt.Sprintf("已清除 403 无权限账户记录 | 账户=%d", len(cleared)))
	}
	for _, accountID := range cleared {
		if models := planModels[accountID]; len(models) > 0 {
			admin.service.clearPlanLimitsOf(accountID, models, "管理页清除 403 记录")
		}
	}
	// 按账户清除时解除指定的账户：登记表里清到的（登记表的写法），以及登记表里没有、暂停还在的（管理页“解除暂停”传入的账户）
	lifted := admin.service.liftVerifyRequiredPauses(append(cleared, accountIDs...), input.All, time.Now())
	if lifted > 0 {
		// 冷却列表只在请求结束后推送：立即推送一次，管理页的冷却概况与“出问题”马上不再显示这些暂停
		admin.service.publishCooldownsNow()
	}
	return api.PermissionDeniedClearResult{Cleared: len(cleared), Lifted: lifted}, nil
}

// liftVerifyRequiredPauses 管理页清除 403 记录时解除需要验证账号的暂停：整户暂停（原因等于 verifyRequiredPauseReason）与单个模型需要验证
// （原因等于 modelVerifyRequiredReason，Playground 键与 Build 键），都只解除此刻仍生效的（见 verifyCooldown），返回解除了任一种的账户数。
// 原先只清列表：账户从 403 列表与“出问题”里消失，暂停却留着（最长 verifyRequiredPause），管理员看不出它为什么不参与调度。
// accountIDs 为要解除的账户（按号池的账户 ID 不区分大小写匹配，号池里没有的跳过）；all 时对号池里的全部账户清，覆盖登记已经清空、
// 暂停还在的账户（旧版本点过“清除记录”留下的）。只清这两种：单模型 403 阶梯冷却与多模型连续 403 的自动暂停保持不变（与管理页确认框的
// 说明一致）。now 之前已经到期的暂停（运行态里到期的冷却不会自动删除）不算解除：不计数、不写日志。账户仍未验证时下一次请求会重新暂停。
// 两种各写一行：整户的“解除需要验证账号的整户暂停”保留原文（诊断脚本按它判断整户暂停已解除），单个模型的另写“解除单个模型需要验证的暂停”
func (service *trackedService) liftVerifyRequiredPauses(accountIDs []string, all bool, now time.Time) int {
	if service == nil || service.pool == nil {
		return 0
	}
	if all {
		accountIDs = service.pool.AccountIDs()
	} else {
		accountIDs = matchPoolAccountIDs(service.pool.AccountIDs(), accountIDs)
	}
	accountPause := func(scope string, cooldown aistudio.CooldownState) bool {
		return verifyRequiredPauseCooldown(scope, cooldown) && cooldown.Active(now)
	}
	modelPause := func(scope string, cooldown aistudio.CooldownState) bool {
		return verifyCooldown(scope, cooldown) && !verifyRequiredPauseCooldown(scope, cooldown) && cooldown.Active(now)
	}
	lifted := 0
	for _, accountID := range accountIDs {
		liftedAccount := false
		for _, kind := range []struct {
			match   func(string, aistudio.CooldownState) bool
			message string
		}{
			{accountPause, "已清除 403 记录，解除需要验证账号的整户暂停，账户重新参与调度 | 来源=管理页清除 403 记录 | 单模型 403 冷却不变（仍未验证时下一次请求会重新暂停）"},
			{modelPause, "已清除 403 记录，解除单个模型需要验证的暂停，该模型重新参与调度 | 来源=管理页清除 403 记录 | 单模型 403 冷却不变（仍未验证时下一次请求会重新暂停）"},
		} {
			// 取号池账户列表之后被删除的账户返回 ErrAccountNotFound，跳过
			cleared, err := service.pool.ClearCooldownsMatching(accountID, kind.match)
			if err != nil && !errors.Is(err, aistudio.ErrAccountNotFound) && service.requests != nil {
				service.requests.log(accountID, "WARN", "解除需要验证账号的暂停失败 | 错误="+strings.TrimSpace(err.Error()))
			}
			if err != nil || cleared == 0 {
				continue
			}
			liftedAccount = true
			if service.requests != nil {
				service.requests.log(accountID, "INFO", kind.message)
			}
		}
		if liftedAccount {
			lifted++
		}
	}
	if lifted > 0 {
		service.publishModelAccess()
	}
	return lifted
}

// matchPoolAccountIDs 把要解除的账户 ID 换成号池里的写法（去重、按号池顺序）：原样相同的直接取，其余按 strings.EqualFold 比较
// （从磁盘导入的账户以目录名为 ID，不一定是小写）；号池里没有的丢掉
func matchPoolAccountIDs(poolIDs []string, requested []string) []string {
	if len(requested) == 0 {
		return nil
	}
	matched := make([]string, 0, len(requested))
	for _, poolID := range poolIDs {
		if slices.ContainsFunc(requested, func(accountID string) bool {
			return accountID == poolID || strings.EqualFold(accountID, poolID)
		}) {
			matched = append(matched, poolID)
		}
	}
	return matched
}

// permissionDeniedIdentity 返回账户登记时记下的登录签名指纹，以及账户是否列为 403 无权限账户；没有登记表时为否
func (service *trackedService) permissionDeniedIdentity(accountID string) (string, bool) {
	if service == nil {
		return "", false
	}
	return service.permissionDenied.identityOf(accountID)
}

// permissionDeniedEntries 返回登记表的列表；没有登记表时为空
func (service *trackedService) permissionDeniedEntries() []permissionDeniedEntry {
	if service == nil {
		return nil
	}
	return service.permissionDenied.list()
}

// ---- 集群迁移：按账户导出与导入（见 cluster_bundle.go） ----

// exportAccount 返回账户的 403 登记编码后的条目（整个账户条目原样深拷贝，含各通道单模型 403 冷却的档位 Levels）；没有登记时为 nil。
// 迁出回调里调用（账户已独占：排空期间才结束的请求写下的 403 与档位都已在表里）。只读
func (registry *permissionDeniedRegistry) exportAccount(accountID string) (json.RawMessage, error) {
	if registry == nil {
		return nil, nil
	}
	registry.mu.RLock()
	copied := clonePermissionDeniedAccount(registry.accounts[accountID])
	registry.mu.RUnlock()
	if copied == nil {
		return nil, nil
	}
	return json.Marshal(copied)
}

// clonePermissionDeniedAccount 深拷贝一个账户的登记（通道、档位与请求来源都复制；nil 时为 nil）
func clonePermissionDeniedAccount(account *permissionDeniedAccount) *permissionDeniedAccount {
	if account == nil {
		return nil
	}
	copied := &permissionDeniedAccount{Identity: account.Identity, Models: make(map[string]*permissionDeniedModel, len(account.Models))}
	for modelID, model := range account.Models {
		if model == nil {
			continue
		}
		modelCopy := *model
		modelCopy.Channels = slices.Clone(model.Channels)
		modelCopy.Levels = maps.Clone(model.Levels)
		if model.LastRequest != nil {
			last := *model.LastRequest
			modelCopy.LastRequest = &last
		}
		copied.Models[modelID] = &modelCopy
	}
	return copied
}

// importAccount 迁入账户的 403 登记并立即写盘（stageAccount 之后 flushErr；写不进去时返回 registryWriteError，内存里的改动由调用方撤销）。
// 返回写入的条目副本（没有时为 nil）
func (registry *permissionDeniedRegistry) importAccount(accountID string, raw json.RawMessage) (*permissionDeniedAccount, error) {
	copied, err := registry.stageAccount(accountID, raw)
	if err != nil {
		return nil, err
	}
	if err := registry.flushErr(); err != nil {
		return nil, &registryWriteError{err: err}
	}
	return copied, nil
}

// stageAccount 为 importAccount 的内存部分（rename 之前调用，包为准、整体替换）：raw 为空时删除本地同 ID 的条目（旧驻留留下的不复活）；
// 否则按载入时的规则整理（没有通道的模型丢掉）后替换，每个模型计一次新建登记（号池级 403 判定成立后照常能撤销），合并几秒后写盘（多服务器
// 整批迁入时由调用方在提交之前整批写一次，见 persistImportedRegistries）。返回写入的条目副本（进号池后种回档位、核对登录签名用；没有时为 nil）
func (registry *permissionDeniedRegistry) stageAccount(accountID string, raw json.RawMessage) (*permissionDeniedAccount, error) {
	if registry == nil {
		return nil, nil
	}
	var account *permissionDeniedAccount
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &account); err != nil {
			return nil, fmt.Errorf("403 无权限登记无法解析: %w", err)
		}
	}
	if account != nil {
		for modelID, model := range account.Models {
			if model == nil || len(model.Channels) == 0 {
				delete(account.Models, modelID)
			}
		}
		if len(account.Models) == 0 {
			account = nil
		}
	}
	registry.mu.Lock()
	if account == nil {
		if _, had := registry.accounts[accountID]; had {
			delete(registry.accounts, accountID)
			registry.scheduleSaveLocked()
		}
	} else {
		registry.accounts[accountID] = account
		for modelID := range account.Models {
			registry.created[modelID]++
		}
		registry.scheduleSaveLocked()
	}
	copied := clonePermissionDeniedAccount(account)
	registry.mu.Unlock()
	return copied, nil
}

// planRegistryEntry 为 403 登记里一个原文是“订阅不含此模型”的模型条目（启动播种用，见 plan_limits.go）
type planRegistryEntry struct {
	modelID  string
	channels []string
	firstAt  time.Time
	lastAt   time.Time
	count    int
}

// planEntries 返回登记里原文是“订阅不含此模型”的条目（按账户，每个账户按模型排序）
func (registry *permissionDeniedRegistry) planEntries() map[string][]planRegistryEntry {
	if registry == nil {
		return nil
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	entries := make(map[string][]planRegistryEntry)
	for accountID, account := range registry.accounts {
		for modelID, model := range account.Models {
			if model == nil || len(model.Channels) == 0 || !planLimitedDenied(model.Message) {
				continue
			}
			entries[accountID] = append(entries[accountID], planRegistryEntry{
				modelID: modelID, channels: slices.Clone(model.Channels), firstAt: model.FirstAt, lastAt: model.LastAt, count: model.Count,
			})
		}
	}
	for _, list := range entries {
		slices.SortFunc(list, func(a, b planRegistryEntry) int { return strings.Compare(a.modelID, b.modelID) })
	}
	return entries
}

// planModels 返回指定账户（all 时为全部）登记里原文是“订阅不含此模型”的模型，键为登记表里的账户 ID（匹配规则同 clear）
func (registry *permissionDeniedRegistry) planModels(accountIDs []string, all bool) map[string][]string {
	if registry == nil {
		return nil
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	models := make(map[string][]string)
	for accountID, account := range registry.accounts {
		if !all && !slices.ContainsFunc(accountIDs, func(requested string) bool {
			return requested == accountID || strings.EqualFold(requested, accountID)
		}) {
			continue
		}
		for modelID, model := range account.Models {
			if model != nil && planLimitedDenied(model.Message) {
				models[accountID] = append(models[accountID], modelID)
			}
		}
		slices.Sort(models[accountID])
	}
	return models
}

// dropPlanEntries 删掉账户登记里原文是“订阅不含此模型”的条目（管理页清除试用档记录时连同 403 登记一起清），返回删掉的模型数
func (registry *permissionDeniedRegistry) dropPlanEntries(accountID string) int {
	if registry == nil {
		return 0
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	account := registry.accounts[accountID]
	if account == nil {
		return 0
	}
	dropped := 0
	for modelID, model := range account.Models {
		if model != nil && planLimitedDenied(model.Message) {
			delete(account.Models, modelID)
			dropped++
		}
	}
	if len(account.Models) == 0 {
		delete(registry.accounts, accountID)
	}
	if dropped > 0 {
		registry.scheduleSaveLocked()
	}
	return dropped
}

// levelEntriesOf 返回账户在登记里保存的冷却档位（同 levelEntries，只取这个账户）
func (registry *permissionDeniedRegistry) levelEntriesOf(accountID string) []permissionDeniedLevelEntry {
	if registry == nil {
		return nil
	}
	registry.mu.RLock()
	var entries []permissionDeniedLevelEntry
	if account := registry.accounts[accountID]; account != nil {
		for modelID, model := range account.Models {
			if model == nil {
				continue
			}
			for channel, level := range model.Levels {
				entries = append(entries, permissionDeniedLevelEntry{
					accountID: accountID, modelID: modelID, channel: aistudio.Channel(channel), level: level,
				})
			}
		}
	}
	registry.mu.RUnlock()
	slices.SortFunc(entries, func(left, right permissionDeniedLevelEntry) int {
		if order := strings.Compare(left.modelID, right.modelID); order != 0 {
			return order
		}
		return strings.Compare(string(left.channel), string(right.channel))
	})
	return entries
}

// seedForbiddenLevelsOf 把迁入账户登记里保存的单模型 403 冷却档位种回 forbiddenTracker（规则同启动时的 seedForbiddenLevels：最近一次 403
// 在 24 小时内或本档冷却还没到期的才种回），之后冷却到期再 403 时接着升档、不从第 1 档重新计。不写汇总行（档位数并进迁入的日志），
// 返回种回的作用域数。冷却本身在 runtime-state.json 里，随账户目录载入即生效
func (service *trackedService) seedForbiddenLevelsOf(accountID string, now time.Time) int {
	if service == nil || service.permissionDenied == nil || service.forbidden == nil {
		return 0
	}
	seeded := 0
	for _, entry := range service.permissionDenied.levelEntriesOf(accountID) {
		level := entry.level
		if now.Sub(level.At) > forbiddenModelWindow && !now.Before(level.Until) {
			continue
		}
		if service.forbidden.seed(entry.accountID, aistudio.ChannelCooldownScope(entry.channel, entry.modelID), level.Level, level.At, level.Until) {
			seeded++
		}
	}
	return seeded
}
