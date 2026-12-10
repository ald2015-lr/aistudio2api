package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 集群迁移的登记表按账户导出与导入（registries.json）：编码与版本、每个登记表的往返逐字段相同、导入时“包为准、整体替换”（包里没有的删除
// 本地旧驻留留下的，今日发送数同一额度日取较大的）、导入不动别的账户、进号池之后按启动对账的规则施加、签名对不上时按认证文件更新清除、
// 必须项出错时撤销、迁入失败回滚

const (
	bundleTestModel   = "gemini-test-model"
	bundleTestChannel = aistudio.ChannelPlayground
)

// TestAccountRegistriesCodec registries.json：版本写成当前版本、没有条目的项省略、未知字段忽略、版本不符与坏 JSON 报错
func TestAccountRegistriesCodec(t *testing.T) {
	entries := accountRegistries{
		PermissionDenied: json.RawMessage(`{"models":{}}`),
		Egress:           &bundleEgress{Mode: bundleEgressFixed, Port: 10001},
	}
	data, err := encodeAccountRegistries(entries)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(data), `{"version":1,"permission_denied":{"models":{}},"egress":{"mode":"fixed","port":10001}}`) {
		t.Fatalf("编码 %s", data)
	}
	decoded, err := decodeAccountRegistries(append([]byte(`{"future":true,`), data[1:]...))
	if err != nil || decoded.Egress == nil || decoded.Egress.Port != 10001 || string(decoded.PermissionDenied) != `{"models":{}}` {
		t.Fatalf("解码 %+v %v", decoded, err)
	}
	if _, err := decodeAccountRegistries([]byte(`{"version":2}`)); !errors.Is(err, errRegistriesVersion) {
		t.Fatalf("版本不符应报错：%v", err)
	}
	if _, err := decodeAccountRegistries([]byte(`{"version":`)); err == nil {
		t.Fatal("坏 JSON 应报错")
	}
}

// bundleJSON 返回值的 JSON（比较逐字段相同用）
func bundleJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestPermissionDeniedAccountRoundTrip 403 登记（含冷却档位与请求来源）往返逐字段相同、立即写盘、计一次新建登记；导入替换旧驻留的条目，
// 包里没有时删除；别的账户不动
func TestPermissionDeniedAccountRoundTrip(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	source := newPermissionDeniedRegistry(t.TempDir(), nil)
	// 合并写盘的定时器（permissionDeniedSaveDelay）在测试结束之后才触发会把已删除的临时目录重新建出来：清理时先写出、停掉定时器
	t.Cleanup(source.flush)
	source.recordRequest("x@example.com", bundleTestModel, bundleTestChannel, "The caller does not have permission", "id-x", now,
		&permissionDeniedRequest{ID: "r1", Path: "/v1/chat/completions", Messages: 2})
	source.setLevel("x@example.com", bundleTestModel, bundleTestChannel, 2, now, now.Add(time.Hour))
	raw, err := source.exportAccount("x@example.com")
	if err != nil || raw == nil || !strings.Contains(string(raw), `"levels"`) {
		t.Fatalf("导出 %s %v", raw, err)
	}
	if none, _ := source.exportAccount("none@example.com"); none != nil {
		t.Fatal("没有登记时不应导出")
	}

	dir := t.TempDir()
	target := newPermissionDeniedRegistry(dir, nil)
	target.record("x@example.com", "stale-model", bundleTestChannel, "旧驻留", "id-old", now.Add(-time.Hour))
	target.record("y@example.com", bundleTestModel, bundleTestChannel, "别的账户", "id-y", now)
	before := bundleJSON(t, target.snapshotLocked()["y@example.com"])
	imported, err := target.importAccount("x@example.com", raw)
	if err != nil || imported == nil {
		t.Fatal(err)
	}
	if got, want := bundleJSON(t, target.snapshotLocked()["x@example.com"]), bundleJSON(t, source.snapshotLocked()["x@example.com"]); got != want {
		t.Fatalf("往返不同：\n%s\n%s", got, want)
	}
	if bundleJSON(t, imported) != bundleJSON(t, source.snapshotLocked()["x@example.com"]) {
		t.Fatalf("返回的副本 %s", bundleJSON(t, imported))
	}
	if after := bundleJSON(t, target.snapshotLocked()["y@example.com"]); after != before {
		t.Fatalf("别的账户被改：%s → %s", before, after)
	}
	if target.created[bundleTestModel] != 2 {
		t.Fatalf("迁入的模型应计一次新建登记：%v", target.created)
	}
	reloaded := newPermissionDeniedRegistry(dir, nil)
	if entries := reloaded.levelEntriesOf("x@example.com"); len(entries) != 1 || entries[0].level.Level != 2 {
		t.Fatalf("应立即写盘（含档位）：%+v", entries)
	}
	if _, listed := reloaded.identityOf("x@example.com"); !listed {
		t.Fatal("写盘的登记里没有迁入的账户")
	}
	if imported, err := target.importAccount("x@example.com", nil); err != nil || imported != nil {
		t.Fatalf("包里没有时 %v %v", imported, err)
	}
	if _, listed := newPermissionDeniedRegistry(dir, nil).identityOf("x@example.com"); listed {
		t.Fatal("包里没有时应删除本地条目并写盘")
	}
	if _, err := target.importAccount("x@example.com", json.RawMessage(`[`)); err == nil {
		t.Fatal("坏条目应报错")
	}
}

// TestOrgAndAuthAccountRoundTrip 组织停用与需要登录记录往返逐字段相同、立即写盘、包里没有时删除；需要登录记录的导入把 horizon 推到 now
// 并写盘（文件的 saved_at 不早于 now，K5），种类不认识的按没有处理
func TestOrgAndAuthAccountRoundTrip(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	orgSource := newOrgDisabledRegistry(t.TempDir(), nil)
	// 合并写盘的定时器（orgDisabledSaveDelay）在测试结束之后才触发会把已删除的临时目录重新建出来：清理时先写出、停掉定时器
	t.Cleanup(orgSource.flush)
	orgSource.record("x@example.com", "启动", "app is disabled", "id-x", aistudio.RestrictionService, now)
	raw, err := orgSource.exportAccount("x@example.com")
	if err != nil || raw == nil {
		t.Fatal(err)
	}
	orgDir := t.TempDir()
	orgTarget := newOrgDisabledRegistry(orgDir, nil)
	orgTarget.record("y@example.com", "请求", "other", "id-y", aistudio.RestrictionOrgDisabled, now)
	if _, err := orgTarget.importAccount("x@example.com", raw); err != nil {
		t.Fatal(err)
	}
	want, _ := orgSource.entryOf("x@example.com")
	if got, listed := newOrgDisabledRegistry(orgDir, nil).entryOf("x@example.com"); !listed || !reflect.DeepEqual(got, want) {
		t.Fatalf("组织停用往返 %+v ≠ %+v", got, want)
	}
	if _, listed := orgTarget.entryOf("y@example.com"); !listed {
		t.Fatal("别的账户被删")
	}
	if _, err := orgTarget.importAccount("x@example.com", nil); err != nil {
		t.Fatal(err)
	}
	if _, listed := newOrgDisabledRegistry(orgDir, nil).entryOf("x@example.com"); listed {
		t.Fatal("包里没有时应删除并写盘")
	}

	authSource := newAuthRequiredRegistry(t.TempDir(), nil)
	authSource.accounts["x@example.com"] = &authRequiredEntry{
		Kind: authKindLogin, Basis: authBasisLoginPage, Evidence: authEvidenceBrowserName, Source: "启动", Page: "accounts.google.com/signin",
		Egress: "e1", Identity: "id-x", FirstAt: now.Add(-time.Hour), At: now, Count: 3, Message: "停在登录页", ReviewAt: now.Add(time.Hour),
		Reviews: 1, ReviewFailures: 2,
	}
	raw, err = authSource.exportAccount("x@example.com")
	if err != nil || raw == nil {
		t.Fatal(err)
	}
	authDir := t.TempDir()
	authTarget := newAuthRequiredRegistry(authDir, nil)
	importAt := time.Now()
	if _, err := authTarget.importAccount("x@example.com", raw, importAt); err != nil {
		t.Fatal(err)
	}
	reloaded := newAuthRequiredRegistry(authDir, nil)
	if got, exists := reloaded.entryOf("x@example.com"); !exists || !reflect.DeepEqual(got, *authSource.accounts["x@example.com"]) {
		t.Fatalf("需要登录记录往返 %+v", got)
	}
	if reloaded.horizon.Before(importAt) {
		t.Fatalf("horizon 应不早于迁入时刻：%v < %v", reloaded.horizon, importAt)
	}
	// 包里没有：删除，同样推 horizon 并写盘；种类不认识的按没有处理
	emptyDir := t.TempDir()
	fresh := newAuthRequiredRegistry(emptyDir, nil)
	if imported, err := fresh.importAccount("z@example.com", json.RawMessage(`{"kind":"other"}`), importAt); err != nil || imported != nil {
		t.Fatalf("种类不认识 %v %v", imported, err)
	}
	if again := newAuthRequiredRegistry(emptyDir, nil); again.horizon.Before(importAt) || again.has("z@example.com") {
		t.Fatalf("没有记录时也应写盘推进 horizon：%v", again.horizon)
	}
}

// TestDisableNoteAndOnboardRoundTrip 停用原因（手动停用立即写盘、原样保留时间）与新账户处理记录（重新上传后已恢复的同时恢复 restored，
// 在源端队列里的进号池后才放进队列）往返；包里没有时删除本地旧记录
func TestDisableNoteAndOnboardRoundTrip(t *testing.T) {
	at := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	source := &disableNotes{notes: map[string]disableNote{"x@example.com": {Reason: "管理页停用", At: at}}}
	raw, err := source.exportAccount("x@example.com")
	if err != nil || raw == nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	target := &disableNotes{notes: make(map[string]disableNote)}
	target.load(dir, nil)
	// 包里没有时删除的记录合并几秒才写盘（disableNotesSaveDelay）：清理时先写出，等待中的定时保存到时已没有变化，不会在临时目录删除后再写
	t.Cleanup(target.flush)
	if err := target.importAccount("x@example.com", raw); err != nil {
		t.Fatal(err)
	}
	reloaded := &disableNotes{notes: make(map[string]disableNote)}
	reloaded.load(dir, nil)
	if note := reloaded.notes["x@example.com"]; !note.At.Equal(at) || note.Reason != "管理页停用" || note.Auto || !reloaded.manual("x@example.com") {
		t.Fatalf("手动停用应立即写盘、原样保留：%+v", note)
	}
	if err := target.importAccount("x@example.com", nil); err != nil || target.manual("x@example.com") {
		t.Fatalf("包里没有时应删除：%v", err)
	}

	now := time.Now()
	record := onboardRecord{Result: onboardVerified, At: now.Add(-time.Hour).UTC().Truncate(time.Second), Source: onboardSourceReauth, Outcome: reauthRestored}
	newOnboarder := func(path string) *accountOnboarder {
		return &accountOnboarder{
			path: path, policy: defaultOnboardingPolicy(), records: make(map[string]onboardRecord),
			pending: make(map[string]*onboardPending), processing: make(map[string]*onboardPending), wake: make(chan struct{}, 1),
		}
	}
	sourceOnboard := newOnboarder(filepath.Join(t.TempDir(), onboardingFileName))
	sourceOnboard.records["x@example.com"] = record
	sourceOnboard.pending["x@example.com"] = &onboardPending{queuedAt: now, reauthAt: now.Add(-time.Minute)}
	sourceOnboard.pending["new@example.com"] = &onboardPending{queuedAt: now}
	rawX, err := sourceOnboard.exportAccount("x@example.com")
	if err != nil || rawX == nil {
		t.Fatal(err)
	}
	rawNew, _ := sourceOnboard.exportAccount("new@example.com")
	if none, _ := sourceOnboard.exportAccount("none@example.com"); none != nil {
		t.Fatal("没有记录也不在队列里时不应导出")
	}
	path := filepath.Join(t.TempDir(), onboardingFileName)
	targetOnboard := newOnboarder(path)
	targetOnboard.records["new@example.com"] = onboardRecord{Result: onboardBaseline, At: now.Add(-48 * time.Hour)}
	importedX, err := targetOnboard.importAccount("x@example.com", rawX, now)
	if err != nil || !importedX.pending || importedX.reauthAt.IsZero() {
		t.Fatalf("导入 %+v %v", importedX, err)
	}
	importedNew, err := targetOnboard.importAccount("new@example.com", rawNew, now)
	if err != nil || !importedNew.pending {
		t.Fatalf("在源端队列里的新账户 %+v %v", importedNew, err)
	}
	if _, stale := targetOnboard.records["new@example.com"]; stale {
		t.Fatal("包里没有处理记录时应删除旧驻留的记录")
	}
	if len(targetOnboard.pending) != 0 {
		t.Fatal("rename 之前不放进队列")
	}
	if at, ok := targetOnboard.restored.Load("x@example.com"); !ok || !at.(time.Time).Equal(record.At) {
		t.Fatal("重新上传后已恢复的应同时恢复 restored")
	}
	var saved onboardFile
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, &saved)
	}
	if got := saved.Accounts["x@example.com"]; err != nil || got.Result != record.Result || !got.At.Equal(record.At) ||
		got.Source != record.Source || got.Outcome != record.Outcome {
		t.Fatalf("处理记录应立即写盘：%+v %v", saved, err)
	}
	targetOnboard.requeueImported("x@example.com", importedX, now)
	if item := targetOnboard.pending["x@example.com"]; item == nil || !item.reauthAt.Equal(importedX.reauthAt) {
		t.Fatalf("进号池后应放进队列：%+v", item)
	}
}

// TestCatalogAccountRoundTrip 模型目录往返：ar/am 清零、两个 blob 原文随包走，导入后盖过磁盘上旧驻留的条目（at 更新也不复活）、别的账户不动，
// 重开缓存后照常恢复；包里没有目录时删除磁盘上的旧条目；blob 与键对不上时拒绝、什么也不改
func TestCatalogAccountRoundTrip(t *testing.T) {
	const accountID = "x@example.com"
	sourceDir := filepath.Join(t.TempDir(), "model-catalogs")
	source := openCatalogCache(sourceDir, nil)
	data := catalogTestData(t, "alpha", "beta")
	build := []aistudio.Model{{ID: "build-only", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}}}
	syncedAt := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	source.put(accountID, aistudio.CatalogSnapshot{Tier: aistudio.BenefitTierPro, Playground: data, Build: build, BuildSynced: true}, syncedAt)
	source.noteAuthRequired(accountID, time.Now(), time.Now())
	raw, err := source.exportAccount(accountID)
	if err != nil || raw == nil {
		t.Fatal(err)
	}
	var bundle catalogBundleEntry
	if err := json.Unmarshal(raw, &bundle); err != nil || bundle.Entry.AuthRequiredAt != 0 || bundle.Entry.AuthModTime != 0 ||
		bundle.Entry.Playground != data.ContentKey() || len(bundle.Build) == 0 {
		t.Fatalf("导出 %+v %v", bundle.Entry, err)
	}

	targetDir := filepath.Join(t.TempDir(), "model-catalogs")
	stale := openCatalogCache(targetDir, nil)
	// 旧驻留留下的条目 at 更新（时钟差）：迁入后照样以包为准
	stale.put(accountID, aistudio.CatalogSnapshot{Playground: catalogTestData(t, "stale")}, time.Now())
	stale.put("y@example.com", aistudio.CatalogSnapshot{Playground: catalogTestData(t, "other")}, time.Now())
	if err := stale.flush(); err != nil {
		t.Fatal(err)
	}
	target := openCatalogCache(targetDir, nil)
	if imported, err := target.importAccount(accountID, raw); err != nil || !imported {
		t.Fatalf("导入 %v %v", imported, err)
	}
	index := readCatalogIndex(t, targetDir)
	want := bundle.Entry
	if got := index.Accounts[accountID]; got != want {
		t.Fatalf("磁盘上的条目 %+v，应为包里的 %+v", got, want)
	}
	if _, ok := index.Accounts["y@example.com"]; !ok {
		t.Fatal("别的账户被删")
	}
	reopened := openCatalogCache(targetDir, nil)
	if entry, ok := reopened.entryOf(accountID); !ok || entry != want {
		t.Fatalf("重开后 %+v", entry)
	}
	if blob := reopened.blobData(want.Playground, catalogBlobPlayground); blob == nil {
		t.Fatal("Playground blob 应写盘")
	}
	if blob := reopened.blobData(want.Build, catalogBlobBuild); blob == nil {
		t.Fatal("Build blob 应写盘")
	}
	// 包里没有目录：删除磁盘上的旧条目
	if imported, err := reopened.importAccount(accountID, nil); err != nil || imported {
		t.Fatalf("包里没有 %v %v", imported, err)
	}
	if err := reopened.flush(); err != nil {
		t.Fatal(err)
	}
	if _, ok := readCatalogIndex(t, targetDir).Accounts[accountID]; ok {
		t.Fatal("包里没有目录时应删除磁盘上的旧条目")
	}
	// blob 与键对不上：拒绝
	bundle.Playground = json.RawMessage(`{"version":1,"kind":"playground","raw":[[]]}`)
	tampered, _ := json.Marshal(bundle)
	if _, err := reopened.importAccount(accountID, tampered); err == nil {
		t.Fatal("内容与键不符应拒绝")
	}
	if _, ok := reopened.entryOf(accountID); ok {
		t.Fatal("被拒的导入不应写条目")
	}
}

// TestCatalogRestoreAccount 迁入的账户进号池之后按账户恢复目录（账户池与 Client 侧），与启动恢复的结果相同，不发请求：
// 启动时缓存里还没有这个账户（restore 只记下 Client），迁入时导入包里的目录，进号池后 restoreAccount
func TestCatalogRestoreAccount(t *testing.T) {
	root := t.TempDir()
	const accountID = "x@example.com"
	catalogTestAccounts(t, root, accountID)
	generation := newCatalogGeneration(t, root, nil)
	cache := openCatalogCache(filepath.Join(t.TempDir(), "model-catalogs"), nil)
	if summary := cache.restore(generation.pool, generation.client, true); summary.FromDisk != 0 {
		t.Fatalf("启动时没有这个账户的目录：%+v", summary)
	}
	source := openCatalogCache(filepath.Join(t.TempDir(), "model-catalogs"), nil)
	source.put(accountID, aistudio.CatalogSnapshot{Playground: catalogTestData(t, "alpha", "beta")}, time.Now())
	raw, err := source.exportAccount(accountID)
	if err != nil || raw == nil {
		t.Fatal(err)
	}
	if imported, err := cache.importAccount(accountID, raw); err != nil || !imported {
		t.Fatalf("导入 %v %v", imported, err)
	}
	if !cache.restoreAccount(generation.pool, accountID) {
		t.Fatal("应按账户恢复")
	}
	if status, _ := generation.pool.StatusOf(accountID); len(status.Models) != 2 {
		t.Fatalf("账户池状态 %+v", status)
	}
	if data, tier, ok := generation.client.AccountCatalog(accountID); !ok || tier != aistudio.BenefitTierFree || data.Len() != 2 {
		t.Fatal("Client 侧的目录与权益应恢复")
	}
	if calls := generation.transport.count("ListModels") + generation.transport.count("GetAiStudioBenefitTier"); calls != 0 {
		t.Fatalf("恢复不应发请求：%d", calls)
	}
	if cache.restoreAccount(generation.pool, accountID) {
		t.Fatal("已有目录的账户不再覆盖（与启动恢复相同）")
	}
	if cache.restoreAccount(generation.pool, "none@example.com") {
		t.Fatal("没有目录的账户不应恢复")
	}
}

// TestCacheRegistriesRoundTrip 坏号、Drive 与今日发送数：往返相同、过期的不带、包里没有时删除；今日发送数同一额度日取较大的，不是同一天的丢弃
func TestCacheRegistriesRoundTrip(t *testing.T) {
	// 今日发送数按太平洋时间额度日计：在气泡里跑，额度日不随墙钟跨零点（见 requireBubbleQuotaDay）
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		source := openBadAccountMemory("", nil)
		source.entries["x@example.com"] = badAccountEntry{Until: now.Add(time.Hour).Unix(), Success: now.Add(-time.Hour).Unix()}
		source.entries["old@example.com"] = badAccountEntry{Until: now.Add(-time.Hour).Unix()}
		raw, err := source.exportAccount("x@example.com", now)
		if err != nil || raw == nil {
			t.Fatal(err)
		}
		if expired, _ := source.exportAccount("old@example.com", now); expired != nil {
			t.Fatal("过期的坏号不应导出")
		}
		target := openBadAccountMemory("", nil)
		target.streaks["x@example.com"] = 1
		target.entries["y@example.com"] = badAccountEntry{Until: now.Add(time.Hour).Unix()}
		if err := target.importAccount("x@example.com", raw, now); err != nil {
			t.Fatal(err)
		}
		if target.entries["x@example.com"] != source.entries["x@example.com"] || target.streaks["x@example.com"] != 0 || !target.bad("y@example.com") {
			t.Fatalf("坏号往返 %+v", target.entries)
		}
		if err := target.importAccount("x@example.com", nil, now); err != nil || target.bad("x@example.com") {
			t.Fatalf("包里没有时应删除：%v", err)
		}

		driveSource := openDriveStateMemory("", nil)
		driveSource.entries["x@example.com"] = driveStateEntry{State: "a", At: now.Add(-time.Minute).Unix(), Identity: "id-x"}
		raw, err = driveSource.exportAccount("x@example.com", now)
		if err != nil || raw == nil {
			t.Fatal(err)
		}
		driveTarget := openDriveStateMemory("", nil)
		if imported, err := driveTarget.importAccount("x@example.com", raw, now); err != nil || !imported ||
			driveTarget.entries["x@example.com"] != driveSource.entries["x@example.com"] {
			t.Fatalf("Drive 往返 %v %v %+v", imported, err, driveTarget.entries)
		}
		if imported, err := driveTarget.importAccount("x@example.com", json.RawMessage(`{"s":"a","at":1,"id":"id-x"}`), now); err != nil || imported {
			t.Fatalf("过期的记录按没有处理：%v %v", imported, err)
		}
		if _, has := driveTarget.entries["x@example.com"]; has {
			t.Fatal("包里的记录过期时应删除本地的")
		}

		pool, _ := testAccountPool(t, "x@example.com")
		snapshot := pool.QuotaDayUsage()
		pool.SeedQuotaDayUsage(snapshot.DayKey, map[string]uint32{"x@example.com": 7})
		raw, err = exportQuotaUsage(pool, "x@example.com")
		if err != nil || raw == nil {
			t.Fatal(err)
		}
		if none, _ := exportQuotaUsage(pool, "y@example.com"); none != nil {
			t.Fatal("今天没有发送过的不应导出")
		}
		entry, err := decodeQuotaUsage(raw)
		if err != nil || entry.Count != 7 || entry.DayKey != snapshot.DayKey {
			t.Fatalf("今日发送数 %+v %v", entry, err)
		}
		peer, _ := testAccountPool(t, "x@example.com")
		peer.SeedQuotaDayUsage(snapshot.DayKey, map[string]uint32{"x@example.com": 9})
		seedImportedQuotaUsage(peer, "x@example.com", entry)
		if count := peer.QuotaDayUsage().Counts["x@example.com"]; count != 9 {
			t.Fatalf("同一额度日应取较大的：%d", count)
		}
		other, _ := testAccountPool(t, "x@example.com")
		stale := *entry
		stale.DayKey--
		if seedImportedQuotaUsage(other, "x@example.com", &stale) || other.QuotaDayUsage().Counts["x@example.com"] != 0 {
			t.Fatal("不是同一个额度日时应丢弃")
		}
	})
}

// bundleTestAdmin 为导出导入测试的管理器：账户池（ids，登录签名都相同）、各登记表在 dir 下、模型目录缓存在 dir/model-catalogs、
// 新账户处理记录与坏号、Drive 记录；停用原因换成测试专用的（调用方负责）
func bundleTestAdmin(t *testing.T, ids ...string) (*runtimeAdmin, string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	manager, pool, requests := partitionTestManager(t, ids, nil, 1, 2, 0, 1)
	service := unschedulableTestService(ctx, manager, pool, requests)
	dir := t.TempDir()
	service.permissionDenied = newPermissionDeniedRegistry(dir, requests)
	service.orgDisabled = newOrgDisabledRegistry(dir, requests)
	service.authRequired = newAuthRequiredRegistry(dir, requests)
	service.catalogSync = newCatalogSyncer(service)
	service.catalogSync.attach(openCatalogCache(filepath.Join(dir, "model-catalogs"), requests), catalogRestoreSummary{})
	service.driveStates = openDriveStateMemory(filepath.Join(dir, "drive-accounts.json"), requests)
	manager.badAccounts.Store(openBadAccountMemory(filepath.Join(dir, "bad-accounts.json"), requests))
	t.Cleanup(func() {
		_ = service.driveStates.close()
		_ = manager.badAccountMemory().close()
		_ = service.catalogSync.cache.close()
		service.permissionDenied.flush()
		service.orgDisabled.flush()
		service.authRequired.flush()
	})
	admin := &runtimeAdmin{service: service, pool: pool, requests: requests, workers: manager}
	admin.onboard = &accountOnboarder{
		admin: admin, path: filepath.Join(dir, onboardingFileName), policy: defaultOnboardingPolicy(),
		records: make(map[string]onboardRecord), pending: make(map[string]*onboardPending),
		processing: make(map[string]*onboardPending), wake: make(chan struct{}, 1),
	}
	t.Cleanup(admin.onboard.flush)
	return admin, dir
}

// TestAccountRegistriesExportImportApply 管理器层面的往返：源端各登记表记下 x（403 与档位、服务受限、需要重新登录、停用原因、处理记录、
// 模型目录、坏号、Drive、今日发送数）与 y（停放的疑似），导出编码解码后导入到另一个实例：导入不动别的账户；进号池之后施加——档位种回、
// 按种类标记受限、需要登录挂保持、停放的排复核、今日发送数并回、在源端队列里的放进队列；签名对不上的按认证文件更新清除并排队验证；
// 必须项出错时撤销已写的；迁入失败回滚删掉各登记表里的条目
func TestAccountRegistriesExportImportApply(t *testing.T) {
	// 今日发送数按太平洋时间额度日计：在气泡里跑，额度日不随墙钟跨零点（见 requireBubbleQuotaDay）
	synctest.Test(t, func(t *testing.T) {
		notes := isolateDisableNotes(t)
		ids := []string{"x@example.com", "y@example.com", "w@example.com"}
		source, _ := bundleTestAdmin(t, ids...)
		identity, ok := source.pool.LoginIdentity("x@example.com")
		if !ok || identity == "" {
			t.Fatal("测试账户没有登录签名")
		}
		now := time.Now()
		sourceService := source.service
		sourceService.permissionDenied.record("x@example.com", bundleTestModel, bundleTestChannel, "The caller does not have permission", identity, now)
		sourceService.permissionDenied.setLevel("x@example.com", bundleTestModel, bundleTestChannel, 2, now, now.Add(time.Hour))
		sourceService.orgDisabled.record("x@example.com", "启动", "servicerestricted", identity, aistudio.RestrictionService, now)
		sourceService.authRequired.accounts["x@example.com"] = &authRequiredEntry{
			Kind: authKindLogin, Basis: authBasisLoginPage, Evidence: authEvidenceBrowserName, Source: "启动", Identity: identity,
			FirstAt: now, At: now, Count: 1, ReviewAt: now.Add(time.Hour),
		}
		sourceService.authRequired.accounts["y@example.com"] = &authRequiredEntry{
			Kind: authKindSuspect, Basis: authBasisAPI, Evidence: authEvidenceAPIName, Source: "请求", Identity: identity, FirstAt: now, At: now, Count: 1,
		}
		// w：登记时的登录签名与迁入方载入的不同（兜底的签名对账）
		sourceService.permissionDenied.record("w@example.com", bundleTestModel, bundleTestChannel, "denied", "id-other", now)
		sourceService.authRequired.accounts["w@example.com"] = &authRequiredEntry{
			Kind: authKindLogin, Basis: authBasisLoginPage, Evidence: authEvidenceBrowserName, Source: "启动", Identity: "id-other", FirstAt: now, At: now, Count: 1,
		}
		notes.notes["x@example.com"] = disableNote{Reason: "管理页停用", At: now.Add(-time.Hour)}
		source.onboard.records["x@example.com"] = onboardRecord{Result: onboardVerified, At: now.Add(-time.Hour)}
		source.onboard.pending["y@example.com"] = &onboardPending{queuedAt: now, explicitAt: now.Add(-time.Minute)}
		source.catalogCache().put("x@example.com", aistudio.CatalogSnapshot{Playground: catalogTestData(t, "alpha")}, now)
		source.workers.badAccountMemory().entries["x@example.com"] = badAccountEntry{Until: now.Add(time.Hour).Unix()}
		sourceService.driveStates.entries["x@example.com"] = driveStateEntry{State: "a", At: now.Add(-time.Minute).Unix(), Identity: identity}
		day := source.pool.QuotaDayUsage().DayKey
		source.pool.SeedQuotaDayUsage(day, map[string]uint32{"x@example.com": 5})

		packages := make(map[string][]byte)
		for _, accountID := range ids {
			entries, err := source.exportAccountRegistries(accountID, now)
			if err != nil {
				t.Fatal(err)
			}
			data, err := encodeAccountRegistries(entries)
			if err != nil {
				t.Fatal(err)
			}
			packages[accountID] = data
		}
		if text := string(packages["x@example.com"]); strings.Contains(text, "SAPISID") || strings.Contains(text, `"test"`) {
			t.Fatalf("登记表里不应出现 Cookie：%s", text)
		}

		// 迁入方：换一份停用原因；有一个不相干的账户 other 的登记
		targetNotes := isolateDisableNotes(t)
		target, _ := bundleTestAdmin(t, append(ids, "other@example.com")...)
		target.service.permissionDenied.record("other@example.com", bundleTestModel, bundleTestChannel, "other", identity, now)
		imports := make(map[string]registryImport)
		for _, accountID := range ids {
			entries, err := decodeAccountRegistries(packages[accountID])
			if err != nil {
				t.Fatal(err)
			}
			imported, err := target.importAccountRegistries(accountID, entries, now)
			if err != nil || len(imported.warnings) != 0 {
				t.Fatalf("%s 导入 %v %v", accountID, err, imported.warnings)
			}
			imports[accountID] = imported
		}
		if _, listed := target.service.permissionDenied.identityOf("other@example.com"); !listed {
			t.Fatal("导入不应动别的账户")
		}
		if !targetNotes.manual("x@example.com") || len(target.onboard.pending) != 0 {
			t.Fatalf("停用原因应在载入之前导入，队列应在进号池之后才放：%v %v", targetNotes.notes, target.onboard.pending)
		}

		if !imports["x@example.com"].catalog || !imports["x@example.com"].drive {
			t.Fatalf("x 的缓存项应导入：%+v", imports["x@example.com"])
		}
		// 今日发送数在导入时就并回账户池（进号池之前：载入失败、号池外再迁出时照样随包导出）
		if count := target.pool.QuotaDayUsage().Counts["x@example.com"]; count != 5 {
			t.Fatalf("今日发送数应在导入时并回：%d", count)
		}
		// 测试账户池里的账户已经同步过目录（启动恢复同样不覆盖），按账户恢复目录见 TestCatalogRestoreAccount。迁入方在源端判定之后才启动：
		// 需要登录的原因按“重启前已判定”显示（与管理页的标记、一键解除的范围同一个判断，相反的情形见 TestClusterMigrationRoundTrip）
		target.service.authRestoreAt = now.Add(time.Second)
		applied := target.applyImportedAccount("x@example.com", imports["x@example.com"], now)
		if applied.Levels != 1 || applied.Relogin {
			t.Fatalf("x 施加的结果 %+v", applied)
		}
		key := forbiddenModelKey{accountID: "x@example.com", scope: aistudio.ChannelCooldownScope(bundleTestChannel, bundleTestModel)}
		target.service.forbidden.mu.Lock()
		strike := target.service.forbidden.models[key]
		target.service.forbidden.mu.Unlock()
		if strike.level != 2 {
			t.Fatalf("403 档位应种回：%+v", strike)
		}
		status := testStatus(t, target.pool, "x@example.com")
		if status.State != aistudio.AccountOrgDisabled || status.Restriction != aistudio.RestrictionService {
			t.Fatalf("应按种类恢复受限：%+v", status)
		}
		if count := target.pool.QuotaDayUsage().Counts["x@example.com"]; count != 5 {
			t.Fatalf("今日发送数应并回：%d", count)
		}
		if target.onboard.records["x@example.com"].Result != onboardVerified {
			t.Fatal("处理记录应迁入")
		}

		if applied := target.applyImportedAccount("y@example.com", imports["y@example.com"], now); applied.Relogin {
			t.Fatalf("y 不应按换了登录处理：%+v", applied)
		}
		if entry, _ := target.service.authRequired.entryOf("y@example.com"); !entry.ReviewAt.After(now) {
			t.Fatalf("停放的疑似应排复核：%+v", entry)
		}
		if parked := target.service.workers.parked.Load(); parked == nil || (*parked)["y@example.com"].basis != authBasisAPI {
			t.Fatal("停放集合应包含 y")
		}
		if item := target.onboard.pending["y@example.com"]; item == nil || item.explicitAt.IsZero() {
			t.Fatalf("在源端队列里的应放进队列：%+v", item)
		}

		appliedW := target.applyImportedAccount("w@example.com", imports["w@example.com"], now)
		if !appliedW.Relogin {
			t.Fatal("w 的登记签名对不上，应按认证文件更新处理")
		}
		if _, listed := target.service.permissionDenied.identityOf("w@example.com"); listed || target.service.authRequired.has("w@example.com") {
			t.Fatal("签名对不上的登记应清除")
		}
		if status := testStatus(t, target.pool, "w@example.com"); status.State == aistudio.AccountAuthRequired {
			t.Fatalf("签名对不上的需要登录记录不应挂保持：%+v", status)
		}

		// x 的需要重新登录：账户受限时保持记下，不改受限状态；把受限清掉后推导为需要登录（原因写“重启前已判定”）
		target.service.forgetOrgDisabled("x@example.com", "测试")
		if status := testStatus(t, target.pool, "x@example.com"); status.State != aistudio.AccountAuthRequired || !strings.Contains(status.Message, "重启前已判定") {
			t.Fatalf("需要重新登录应挂保持：%+v", status)
		}

		// 回滚：各登记表里 x 的条目都删掉
		target.dropAccountRegistries("x@example.com")
		if target.service.authRequired.has("x@example.com") || targetNotes.manual("x@example.com") {
			t.Fatal("回滚应删除需要登录记录与停用原因")
		}
		if _, has := target.onboard.records["x@example.com"]; has {
			t.Fatal("回滚应删除处理记录")
		}
		if _, has := target.catalogCache().entryOf("x@example.com"); has {
			t.Fatal("回滚应删除模型目录条目")
		}
		if target.workers.badAccountMemory().bad("x@example.com") {
			t.Fatal("回滚应删除坏号记忆")
		}

		// 必须项出错：撤销这次已写进去的（403 已写、组织停用解析失败）
		broken := accountRegistries{
			Version: accountRegistriesVersion, PermissionDenied: json.RawMessage(packagesField(t, packages["x@example.com"], "permission_denied")),
			OrgDisabled: json.RawMessage(`[`),
		}
		var importErr *registryImportError
		if _, err := target.importAccountRegistries("x@example.com", broken, now); !errors.As(err, &importErr) || importErr.Registry != "org_disabled" {
			t.Fatalf("必须项出错 %v", err)
		}
		if _, listed := target.service.permissionDenied.identityOf("x@example.com"); listed {
			t.Fatal("出错时应撤销已写的 403 登记")
		}
		if _, err := target.importAccountRegistries("x@example.com", accountRegistries{Version: 9}, now); !errors.As(err, &importErr) ||
			!errors.Is(err, errRegistriesVersion) {
			t.Fatalf("版本不符 %v", err)
		}
	})
}

// packagesField 取 registries.json 里某一项的原文
func packagesField(t *testing.T, data []byte, name string) []byte {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	return fields[name]
}
