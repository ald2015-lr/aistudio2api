package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// 账户包里的 registries.json（多服务器迁移，见 docs/cluster.md §5、docs/cluster-plan.md §5）：一个账户在各登记表里的条目。各登记表自己决定条目的
// JSON 形状（按自身版本，见各文件末尾的 exportAccount / importAccount），这里只汇总与搬运：
//   - 导出只在迁出回调里进行（账户已独占、Worker 已关、轮换 Cookie 已写盘、账户仍在号池：排空期间才结束的请求写下的 403、档位、
//     组织停用与需要登录记录都在表里，登录签名与包里的认证文件一致，K2）；
//   - 导入在 rename 之前，分两步：stageAccountRegistries 只改内存（包为准、整体替换：包里没有某一项就删除本地同 ID 的条目，旧驻留留下的
//     不复活；今日发送数例外，同一额度日取较大的，导入时就并回账户池），persistImportedRegistries 在提交（epoch 表记 active）之前整批写一次：
//     403、组织停用、需要登录、停用原因与新账户处理记录必须落盘（写不进去时整批撤销、按本机写入失败拒绝：registryWriteError），模型目录缓存、
//     固定表与会话记录尽力写。一个账户逐个写会让耗时随“账户数 × 登记表大小”增长（账户上千时整表重写以分钟计、全程持有内核的锁）；
//     importAccountRegistries 为单个账户的两步合一；
//   - 进号池之后（registerExistingAccount 之后）由 applyImportedAccount 施加只在启动装配时才施加的状态（保持与停放、组织停用标记、403 档位、
//     模型目录与 Drive、在源端队列里的新账户处理，K4），规则与启动对账相同，迁入等于一次原地重启；内存里的 403 档位与连续 403
//     计数也以包为准（种回之前先清掉本机旧驻留留下的）；
//   - 迁入失败时 dropAccountRegistries 删掉这个账户在各登记表里的条目并立即写盘；迁出的清理用 forgetAccountRegistries（同一组，不立即写），
//     整批结束后 flushAccountRegistries 各表写一次。
//
// 有意不进包的（docs/cluster-plan.md §5 的“不进包”表）：auth-files.json（N12：迁入只在运行中进行，载入时记下的认证文件状态在下次正常关闭时
// 写进新记录）、.quota-sharing.json（按模型学习）、Build 暂停、内存里的复核与判定窗口、静态池的亲和与端口冷却、vault 资料（密码与 2FA）、
// 账户文件锁、账本、媒体与续接状态。registries.json 与 manifest 里没有密码、代理账号密码、Cookie 与 API Key 原文；账户文件
// （storage-state.json 的 Cookie、account.json 里账户自带代理的账号密码、studio-key.json 的 AI Studio API Key）随包原样走

// accountRegistriesVersion 为 registries.json 的格式版本：不符时拒绝解包（未知字段忽略）
const accountRegistriesVersion = 1

// accountRegistries 为账户包里各登记表按账户导出的条目（registries.json）：没有条目的项省略
type accountRegistries struct {
	Version          int             `json:"version"`
	PermissionDenied json.RawMessage `json:"permission_denied,omitempty"`
	OrgDisabled      json.RawMessage `json:"org_disabled,omitempty"`
	AuthRequired     json.RawMessage `json:"auth_required,omitempty"`
	DisableNote      json.RawMessage `json:"disable_note,omitempty"`
	Onboarding       json.RawMessage `json:"onboarding,omitempty"`
	Catalog          json.RawMessage `json:"catalog,omitempty"`
	BadAccount       json.RawMessage `json:"bad_account,omitempty"`
	Drive            json.RawMessage `json:"drive,omitempty"`
	QuotaUsage       json.RawMessage `json:"quota_usage,omitempty"`
	Egress           *bundleEgress   `json:"egress,omitempty"`
}

// errRegistriesVersion 为 registries.json 的格式版本不认识
var errRegistriesVersion = errors.New("账户包的登记表格式版本不认识")

// registryImportError 为导入某一项登记表失败（Registry 为 registries.json 里的键）：迁入按它拒绝这个账户（出口状态不符时按 egress，
// 其余按 bad_bundle，见 errors.Is 认出的 errClusterPortNotOwned、errClusterEgressMismatch）
type registryImportError struct {
	Registry string
	Err      error
}

func (err *registryImportError) Error() string {
	return fmt.Sprintf("导入登记表 %s 失败: %v", err.Registry, err.Err)
}

func (err *registryImportError) Unwrap() error {
	return err.Err
}

// registryWriteError 为导入时必须落盘的登记表（403、组织停用、需要登录、手动停用原因、新账户处理记录）写不进去：磁盘满、I/O 错误、
// 权限等本机问题，不是账户包的问题。迁入撤销已导入的条目，按 disk_full 或 internal 拒绝这个账户（在写 epoch 表与改名之前）
type registryWriteError struct{ err error }

func (err *registryWriteError) Error() string {
	return "写盘失败: " + err.err.Error()
}

func (err *registryWriteError) Unwrap() error {
	return err.err
}

// encodeAccountRegistries 编码 registries.json（版本写成当前版本，紧凑 JSON 加换行）
func encodeAccountRegistries(entries accountRegistries) ([]byte, error) {
	entries.Version = accountRegistriesVersion
	data, err := json.Marshal(entries)
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// decodeAccountRegistries 解码 registries.json：版本不符报错，未知字段忽略（次版本新增的项旧节点不认识也能迁入）
func decodeAccountRegistries(data []byte) (accountRegistries, error) {
	var entries accountRegistries
	if err := json.Unmarshal(data, &entries); err != nil {
		return accountRegistries{}, fmt.Errorf("账户包的登记表无法解析: %w", err)
	}
	if entries.Version != accountRegistriesVersion {
		return accountRegistries{}, fmt.Errorf("%w: %d", errRegistriesVersion, entries.Version)
	}
	return entries, nil
}

// exportAccountRegistries 导出账户在各登记表里的条目与出口状态（只在迁出回调里调用：账户已独占，见 K2）。锁序为账户的 runtimeMu（回调
// 持有）→ 各登记表的叶子锁 / proxyPool.mu → 账户池 mu，与删除路径里 ResetFor 已有的顺序相同。now 为过滤缓存条目（坏号、Drive）的时刻
func (admin *runtimeAdmin) exportAccountRegistries(accountID string, now time.Time) (accountRegistries, error) {
	entries := accountRegistries{Version: accountRegistriesVersion}
	if accountID == "" {
		return entries, errors.New("账户 ID 为空")
	}
	service := admin.service
	exports := []struct {
		name   string
		target *json.RawMessage
		export func() (json.RawMessage, error)
	}{
		{"permission_denied", &entries.PermissionDenied, func() (json.RawMessage, error) {
			if service == nil {
				return nil, nil
			}
			return service.permissionDenied.exportAccount(accountID)
		}},
		{"org_disabled", &entries.OrgDisabled, func() (json.RawMessage, error) {
			if service == nil {
				return nil, nil
			}
			return service.orgDisabled.exportAccount(accountID)
		}},
		{"auth_required", &entries.AuthRequired, func() (json.RawMessage, error) {
			if service == nil {
				return nil, nil
			}
			return service.authRequired.exportAccount(accountID)
		}},
		{"disable_note", &entries.DisableNote, func() (json.RawMessage, error) {
			return accountDisableNotes.exportAccount(accountID)
		}},
		{"onboarding", &entries.Onboarding, func() (json.RawMessage, error) {
			return admin.onboard.exportAccount(accountID)
		}},
		{"catalog", &entries.Catalog, func() (json.RawMessage, error) {
			return admin.catalogCache().exportAccount(accountID)
		}},
		{"bad_account", &entries.BadAccount, func() (json.RawMessage, error) {
			return admin.workers.badAccountMemory().exportAccount(accountID, now)
		}},
		{"drive", &entries.Drive, func() (json.RawMessage, error) {
			if service == nil {
				return nil, nil
			}
			return service.driveStates.exportAccount(accountID, now)
		}},
		{"quota_usage", &entries.QuotaUsage, func() (json.RawMessage, error) {
			return exportQuotaUsage(admin.pool, accountID)
		}},
	}
	for _, item := range exports {
		raw, err := item.export()
		if err != nil {
			return accountRegistries{}, fmt.Errorf("导出登记表 %s 失败: %w", item.name, err)
		}
		*item.target = raw
	}
	if egress, ok := admin.ipPool().exportAccountEgress(accountID); ok {
		entries.Egress = &egress
	}
	return entries, nil
}

// catalogCache 返回当前生成服务的模型目录写盘缓存（测试构造的服务没有时为 nil，方法都 nil 安全）
func (admin *runtimeAdmin) catalogCache() *catalogCache {
	if admin.service == nil || admin.service.catalogSync == nil {
		return nil
	}
	return admin.service.catalogSync.cache
}

// registryImport 为 stageAccountRegistries 写进各登记表的内容中，账户进号池之后还要施加的部分（见 applyImportedAccount）
type registryImport struct {
	permissionDenied *permissionDeniedAccount
	orgDisabled      *orgDisabledEntry
	authRequired     *authRequiredEntry
	onboarding       onboardImport
	catalog          bool
	drive            bool
	// warnings 为尽力导入的缓存项（模型目录、坏号、Drive、今日发送数）失败的说明：不挡迁入，由调用方写进日志
	warnings []string
}

// importAccountRegistries 为单个账户在 rename 之前把包里的条目写进各登记表并立即写盘：stageAccountRegistries 之后 persistImportedRegistries，
// 必须项写不进去时撤销这次写进去的（dropAccountRegistries）并返回它的错误。多服务器迁入整批进行时分开调用两步（见 attachBatch）
func (admin *runtimeAdmin) importAccountRegistries(accountID string, entries accountRegistries, now time.Time) (registryImport, error) {
	imported, err := admin.stageAccountRegistries(accountID, entries, now)
	if err != nil {
		return registryImport{}, err
	}
	warnings, err := admin.persistImportedRegistries()
	if err != nil {
		admin.dropAccountRegistries(accountID)
		return registryImport{}, err
	}
	imported.warnings = append(imported.warnings, warnings...)
	return imported, nil
}

// stageAccountRegistries 在 rename 之前把包里的条目写进各登记表的内存（包为准、整体替换），出口状态最先（不符时什么也没写就返回，按 egress
// 拒绝）；403、组织停用、需要登录（horizon 推到 now，K5）、停用原因（K7）、新账户处理记录（K6）、模型目录、坏号与 Drive 都只标记待写，
// 今日发送数并回账户池（按 ID 存，账户还不在池里也行：载入失败、号池外再迁出时照样随包导出）。必须项解析不了时撤销这次已经改的
// （forgetAccountRegistries）并返回 registryImportError；缓存项出错只记进 warnings。写盘由调用方在提交之前调用 persistImportedRegistries
// （整批一次）。返回账户进号池之后要施加的内容
func (admin *runtimeAdmin) stageAccountRegistries(accountID string, entries accountRegistries, now time.Time) (registryImport, error) {
	var imported registryImport
	if accountID == "" {
		return imported, &registryImportError{Registry: "account", Err: errors.New("账户 ID 为空")}
	}
	if entries.Version != accountRegistriesVersion {
		return imported, &registryImportError{Registry: "version", Err: errRegistriesVersion}
	}
	if _, _, err := admin.ipPool().stageAccountEgress(accountID, entries.Egress, now); err != nil {
		return imported, &registryImportError{Registry: "egress", Err: err}
	}
	service := admin.service
	required := []struct {
		name string
		run  func() error
	}{
		{"permission_denied", func() (err error) {
			if service != nil {
				imported.permissionDenied, err = service.permissionDenied.stageAccount(accountID, entries.PermissionDenied)
			}
			return err
		}},
		{"org_disabled", func() (err error) {
			if service != nil {
				imported.orgDisabled, err = service.orgDisabled.stageAccount(accountID, entries.OrgDisabled)
			}
			return err
		}},
		{"auth_required", func() (err error) {
			if service != nil {
				imported.authRequired, err = service.authRequired.stageAccount(accountID, entries.AuthRequired, now)
			}
			return err
		}},
		{"disable_note", func() error {
			_, err := accountDisableNotes.stageAccount(accountID, entries.DisableNote)
			return err
		}},
		{"onboarding", func() (err error) {
			imported.onboarding, err = admin.onboard.stageAccount(accountID, entries.Onboarding, now)
			return err
		}},
	}
	for _, item := range required {
		if err := item.run(); err != nil {
			admin.forgetAccountRegistries(accountID)
			return registryImport{}, &registryImportError{Registry: item.name, Err: err}
		}
	}
	var err error
	if imported.catalog, err = admin.catalogCache().stageAccount(accountID, entries.Catalog); err != nil {
		imported.warnings = append(imported.warnings, "模型目录："+err.Error())
	}
	if err = admin.workers.badAccountMemory().importAccount(accountID, entries.BadAccount, now); err != nil {
		imported.warnings = append(imported.warnings, "坏号记忆："+err.Error())
	}
	if service != nil {
		if imported.drive, err = service.driveStates.importAccount(accountID, entries.Drive, now); err != nil {
			imported.warnings = append(imported.warnings, "Drive 授权状态："+err.Error())
		}
	}
	quota, err := decodeQuotaUsage(entries.QuotaUsage)
	if err != nil {
		imported.warnings = append(imported.warnings, err.Error())
	}
	seedImportedQuotaUsage(admin.pool, accountID, quota)
	return imported, nil
}

// persistImportedRegistries 立即写出各登记表待写的变化（stageAccountRegistries 之后、提交之前调用，整批迁入只调用一次）：必须落盘的 403、
// 组织停用、需要登录、停用原因与新账户处理记录逐个写，第一个写不进去的返回 registryImportError（Registry 为 registries.json 里的键，Err 为
// registryWriteError：磁盘满、I/O 错误等本机问题，由调用方撤销、按 disk_full 或 internal 拒绝）；模型目录缓存与 IP 池记录、固定表尽力写
// （没写成的下次照常重试，说明在 warnings 里）。各表没有待写的变化时什么也不写
func (admin *runtimeAdmin) persistImportedRegistries() ([]string, error) {
	service := admin.service
	required := []struct {
		name  string
		flush func() error
	}{
		{"permission_denied", func() error {
			if service == nil {
				return nil
			}
			return service.permissionDenied.flushErr()
		}},
		{"org_disabled", func() error {
			if service == nil {
				return nil
			}
			return service.orgDisabled.flushErr()
		}},
		{"auth_required", func() error {
			if service == nil {
				return nil
			}
			return service.authRequired.flushErr()
		}},
		{"disable_note", accountDisableNotes.flushErr},
		{"onboarding", admin.onboard.flushErr},
	}
	for _, item := range required {
		if err := item.flush(); err != nil {
			return nil, &registryImportError{Registry: item.name, Err: &registryWriteError{err: err}}
		}
	}
	var warnings []string
	if err := admin.catalogCache().flush(); err != nil {
		warnings = append(warnings, "模型目录缓存写盘失败，之后重试："+err.Error())
	}
	// IP 池记录与固定表写不进去时 IP 池自己记 WARN，之后有变化再写
	admin.ipPool().flush()
	return warnings, nil
}

// importApplied 为 applyImportedAccount 的结果（写进“账户已迁入”那一行）：Levels 为种回的 403 档位数，CatalogRestored 为恢复了模型目录
// （没有时按启动的规则排后台同步，见 queueAttachedCatalogs），Relogin 为登录签名与登记对不上、按认证文件更新清除了登记并排队验证
type importApplied struct {
	Levels          int
	CatalogRestored bool
	Relogin         bool
}

// applyImportedAccount 在迁入的账户进号池之后（registerExistingAccount 之后）施加只在启动装配时才施加的状态（K4），规则与启动对账相同：
//  1. 登录签名对账（兜底；导出在独占之后，正常不会对不上）：403 或组织停用登记的签名与当前不同时按认证文件更新清除两者
//     （forgetPermissionDenied），需要登录记录的签名不同时直接删除，之后排队验证一次（queueReauthIfEnabled）；
//  2. 403 档位种回 forbiddenTracker（先清掉内存里这个账户的旧档位与连续 403 计数，包为准；冷却与暂停在 runtime-state.json 里，载入即生效）；
//  3. 组织停用（与服务受限等）按登记的种类标记、模型目录改排长间隔复查；
//  4. 需要登录记录：需要重新登录挂保持、接口定期复核跳过，停放的疑似排复核、重建停放集合；
//  5. 模型目录恢复进账户池与 Client（K8），Drive 状态恢复进生成服务的记忆（今日发送数在导入时已并回）；
//  6. 在源端队列里的新账户处理放进队列。
//
// 停用原因在载入之前已经导入（enableUnmarkedAccounts 由调用方在载入之后、Add 之前调用）。账户不在号池时什么也不做
func (admin *runtimeAdmin) applyImportedAccount(accountID string, imported registryImport, now time.Time) importApplied {
	var applied importApplied
	service := admin.service
	if service == nil || admin.pool == nil {
		return applied
	}
	identity, exists := admin.pool.LoginIdentity(accountID)
	if !exists {
		return applied
	}
	// 403 档位与连续 403 计数以包为准：本机旧驻留留下的（迁出时没有清掉的，或 A→B→A 往返时 A 上迁出前的）先清掉，包里有的再种回，
	// 没有的从第 1 档重新计
	service.forbidden.forgetAccount(accountID)
	forbiddenStale := imported.permissionDenied != nil && imported.permissionDenied.Identity != "" && imported.permissionDenied.Identity != identity ||
		imported.orgDisabled != nil && imported.orgDisabled.Identity != "" && imported.orgDisabled.Identity != identity
	authStale := imported.authRequired != nil && imported.authRequired.Identity != "" && imported.authRequired.Identity != identity
	if forbiddenStale {
		service.forgetPermissionDenied(accountID, "迁入时发现认证文件已更新")
	}
	if authStale {
		service.dropAuthRecord(accountID)
	}
	applied.Relogin = forbiddenStale || authStale
	if !forbiddenStale {
		applied.Levels = service.seedForbiddenLevelsOf(accountID, now)
		service.restoreOrgDisabledOf(accountID, now)
		// 试用档记录随账户目录的运行态迁来；登记里有、运行态里还没有的格同样补种（与启动时相同，见 plan_limits.go）
		service.seedPlanLimits(now, accountID)
	}
	if !authStale {
		service.restoreAuthRequiredOf(accountID, now)
	}
	if imported.catalog {
		applied.CatalogRestored = admin.catalogCache().restoreAccount(admin.pool, accountID)
	}
	if imported.drive {
		if store, ok := service.service.(driveRecordStore); ok {
			service.driveStates.restoreAccount(store, accountID)
		}
	}
	admin.onboard.requeueImported(accountID, imported.onboarding, now)
	if applied.Relogin {
		admin.queueReauthIfEnabled(accountID, "迁入时发现认证文件已更新")
	}
	return applied
}

// dropAccountRegistries 删掉账户在各登记表里的条目并立即写盘（迁入失败回滚：不留下指向不在本机的账户的条目，尤其是固定表）：
// forgetAccountRegistries 之后 flushAccountRegistries
func (admin *runtimeAdmin) dropAccountRegistries(accountID string) {
	if accountID == "" {
		return
	}
	admin.forgetAccountRegistries(accountID)
	admin.flushAccountRegistries()
}

// forgetAccountRegistries 删掉账户在各登记表里的条目（迁出清理、迁入撤销，与 dropAccountRegistries 同一组），不立即写盘（各表合并几秒后写，
// 需要时由调用方整批调用一次 flushAccountRegistries）：固定条目与会话记录、403（含内存里的档位与连续 403 计数）、组织停用、需要登录记录、
// 停用原因、新账户处理记录（含迁入后还没进账户池的排队状态）、模型目录（磁盘上的一并删除）、坏号与 Drive 记录、模型目录重试与 Build 暂停
func (admin *runtimeAdmin) forgetAccountRegistries(accountID string) {
	if accountID == "" {
		return
	}
	_, _, _ = admin.ipPool().stageAccountEgress(accountID, nil, time.Now())
	if service := admin.service; service != nil {
		service.permissionDenied.clearAccount(accountID)
		service.forbidden.forgetAccount(accountID)
		service.orgDisabled.clearAccount(accountID)
		service.dropAuthRecord(accountID)
		service.driveStates.forget(accountID)
		service.removeAccountModelRetry(accountID)
		service.buildPauses().forget(accountID)
	}
	accountDisableNotes.clear(accountID)
	admin.onboard.forgetDeferred(accountID)
	admin.catalogCache().forgetAccount(accountID)
	admin.workers.badAccountMemory().forget(accountID)
}

// flushAccountRegistries 立即写出各登记表待写的变化（403、组织停用、需要登录、停用原因、新账户处理记录、模型目录缓存、IP 池记录与固定表；
// 坏号与 Drive 合并写）：迁入回滚之后，与迁出整批结束后各调用一次。写不进去的各表自己记 WARN、保留待写，之后重试
func (admin *runtimeAdmin) flushAccountRegistries() {
	if service := admin.service; service != nil {
		service.permissionDenied.flush()
		service.orgDisabled.flush()
		service.authRequired.flush()
	}
	accountDisableNotes.flush()
	admin.onboard.flush()
	if err := admin.catalogCache().flush(); err != nil && admin.requests != nil {
		admin.requests.log("service", "WARN", "模型目录缓存写入失败 | 错误="+err.Error())
	}
	admin.ipPool().flush()
}
