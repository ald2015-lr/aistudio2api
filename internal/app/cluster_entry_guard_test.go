package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
)

// 多服务器入口守卫的钩子：守卫为 nil（集群模式关闭）时目录扫描与装配前预处理与原来相同；节点侧守卫（按本机 epoch 表）在扫描与装配前
// 把不归本机的目录移进 .staging、正在迁入的跳过、已提交的按迁入补完；集群模式要求账户目录是单个目录（N18）

// TestClusterEntryGateNilScan 守卫为 nil：新目录照常按通用导入载入（“自动导入账户”），不建 .staging；装配前预处理什么也不做、不读不建目录
func TestClusterEntryGateNilScan(t *testing.T) {
	notes := isolateDisableNotes(t)
	node := newClusterTestNode(t, "n-a", nil)
	if node.admin.clusterGate() != nil {
		t.Fatal("测试前提：没有守卫")
	}
	const imported = "nil-gate@example.com"
	notes.set(imported, "通过管理页或管理接口停用", false)
	ageAccountFiles(t, writeEnableTestAccount(t, node.root, imported, false), 10*time.Second)
	newTestWatcher(node.admin).scan(context.Background())
	if !node.inPool(imported) || logCount(node.admin.requests, "自动导入账户 | 账户="+imported+" | 账户是手动停用的，保持停用") != 1 {
		t.Fatalf("没有守卫时应照常导入：%v", serviceLogMessages(node.admin.requests))
	}
	if pathExists(t, filepath.Join(node.root, clusterStagingDir)) {
		t.Fatal("没有守卫时不应建暂存目录")
	}
	missing := filepath.Join(t.TempDir(), "not-created")
	logged := false
	if err := prepareAuthRoot(missing+",other", nil, func(string, string) { logged = true }); err != nil || logged || pathExists(t, missing) {
		t.Fatalf("守卫为 nil 时装配前预处理什么也不做：%v %v", err, logged)
	}
	node.admin.setClusterGate(nil)
	if node.admin.clusterGate() != nil {
		t.Fatal("设置 nil 守卫应什么也不做")
	}
}

// TestClusterEntryGateScan 节点侧守卫的目录扫描：不归本机的新目录移进 .staging/<目录名>.<UTC 时间>/（写 WARN，不载入）；正在迁入的本轮跳过；
// epoch 表里 active 却不在账户池的按迁入补完（不按重新导入清除、写“账户已迁入”）
func TestClusterEntryGateScan(t *testing.T) {
	notes := isolateDisableNotes(t)
	node := newClusterTestNode(t, "n-a", []int{})
	node.admin.setClusterGate(node.kernel)
	const foreign, skipping, assigned = "foreign@example.com", "skipping@example.com", "assigned@example.com"
	for _, accountID := range []string{foreign, skipping} {
		ageAccountFiles(t, writeEnableTestAccount(t, node.root, accountID, true), 10*time.Second)
	}
	// 手动停用：补完载入后不在后台同步模型目录（测试里不留后台协程）
	notes.set(assigned, "通过管理页或管理接口停用", false)
	ageAccountFiles(t, writeEnableTestAccount(t, node.root, assigned, false), 10*time.Second)
	node.kernel.attaching.Store(skipping, &clusterAttaching{stage: attachLoading, epoch: 1})
	setEpochs(t, node.kernel, map[string]cluster.EpochEntry{assigned: {Epoch: 4, State: cluster.EpochActive}})
	node.admin.service.permissionDenied.record(assigned, testRuntimeModel, clusterTestChannel, "denied", "", time.Now())
	newTestWatcher(node.admin).scan(context.Background())

	entries, err := os.ReadDir(filepath.Join(node.root, clusterStagingDir))
	if err != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), foreign+".") || !strings.HasSuffix(entries[0].Name(), "Z") {
		t.Fatalf("不归本机的目录应移进暂存：%v %v", entries, err)
	}
	if node.inPool(foreign) || pathExists(t, filepath.Join(node.root, foreign)) {
		t.Fatal("暂存的目录不应载入")
	}
	if logCount(node.admin.requests, "集群：账户目录未分配给本机，已暂存 | 账户="+foreign+" | 目录=auth/.staging/"+entries[0].Name()) != 1 {
		t.Fatalf("应写暂存日志：%v", serviceLogMessages(node.admin.requests))
	}
	if node.inPool(skipping) || !clusterAccountComplete(filepath.Join(node.root, skipping)) {
		t.Fatal("正在迁入的本轮应跳过（不载入、不暂存）")
	}
	if !node.inPool(assigned) || logCount(node.admin.requests, "账户已迁入 | 账户="+assigned+" | 来源=未知 | epoch=4 | 账户是手动停用的，保持停用") != 1 {
		t.Fatalf("epoch 表里 active 的应按迁入补完：%v", serviceLogMessages(node.admin.requests))
	}
	if _, listed := node.admin.service.permissionDenied.identityOf(assigned); !listed || hasLogContaining(node.admin.requests, "自动导入账户") {
		t.Fatal("补完不按重新导入清除登记、不走通用导入")
	}
}

// TestPrepareAuthRoot 装配前预处理：守卫判为暂存的账户目录移进 .staging、写 WARN，归本机的与点开头的不动；账户目录与守卫管辖的不一致、
// 不是单个目录时报错
func TestPrepareAuthRoot(t *testing.T) {
	kernel := newTestKernel(t)
	root := kernel.authRoot
	writeEnableTestAccount(t, root, "keep@example.com", true)
	writeEnableTestAccount(t, root, "drop@example.com", true)
	writeEnableTestAccount(t, root, ".hidden@example.com", true)
	setEpochs(t, kernel, map[string]cluster.EpochEntry{"keep@example.com": {Epoch: 1, State: cluster.EpochActive}})
	log, lines := collectLogs()
	if err := prepareAuthRoot(root, kernel, log); err != nil {
		t.Fatal(err)
	}
	if !clusterAccountComplete(filepath.Join(root, "keep@example.com")) || !clusterAccountComplete(filepath.Join(root, ".hidden@example.com")) {
		t.Fatal("归本机的与点开头的不应动")
	}
	if pathExists(t, filepath.Join(root, "drop@example.com")) {
		t.Fatal("不归本机的应移进暂存")
	}
	entries, err := os.ReadDir(filepath.Join(root, clusterStagingDir))
	if err != nil || len(entries) != 1 {
		t.Fatalf("暂存目录 %v %v", entries, err)
	}
	if info, err := os.Stat(filepath.Join(root, clusterStagingDir)); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("暂存目录应为 0700：%v", err)
	}
	if got := lines(); len(got) != 1 || got[0] != "WARN 集群：账户目录未分配给本机，已暂存 | 账户=drop@example.com | 目录=auth/.staging/"+entries[0].Name() {
		t.Fatalf("日志 %v", got)
	}
	if err := prepareAuthRoot(t.TempDir(), kernel, log); err == nil {
		t.Fatal("账户目录与守卫管辖的不一致应报错")
	}
	if err := prepareAuthRoot(root+","+root, kernel, log); err == nil {
		t.Fatal("多个路径应报错")
	}
}

// TestClusterAuthRoot 集群模式的账户目录（N18）：必须是单个目录，不能是逗号分隔的多个路径、单个认证文件或本身就是账户目录；不存在时照样返回
func TestClusterAuthRoot(t *testing.T) {
	dir := t.TempDir()
	if root, err := clusterAuthRoot(" " + dir + " ,"); err != nil || root != dir {
		t.Fatalf("单个目录 %q %v", root, err)
	}
	if root, err := clusterAuthRoot(filepath.Join(dir, "later")); err != nil || root != filepath.Join(dir, "later") {
		t.Fatalf("还不存在的目录 %q %v", root, err)
	}
	account := writeEnableTestAccount(t, dir, "self@example.com", true)
	for _, value := range []string{"", " , ", dir + "," + t.TempDir(), filepath.Join(account, "storage-state.json"), account} {
		if _, err := clusterAuthRoot(value); err == nil {
			t.Fatalf("%q 应报错", value)
		}
	}
	if _, _, err := newClusterKernel(filepath.Join(dir, "runtime", "cluster"), account, "n-1"); err == nil {
		t.Fatal("内核同样要求单个账户目录")
	}
}

// TestRemoveAccountWithDeletePath 删除路径与原来相同：Worker 停止的起因是“删除”、写“账户已删除”、没有迁出的日志；需要登录记录随账户删除并只置
// 管理页集中推送的标记（状态与账户列表）；目录删除、移出号池
func TestRemoveAccountWithDeletePath(t *testing.T) {
	isolateDisableNotes(t)
	const x = "delete-x@example.com"
	node := newClusterTestNode(t, "n-a", nil, x, "delete-keep@example.com")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := node.admin.workers.promote(ctx, x, testRuntimeModel); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	node.admin.service.authRequired.accounts[x] = &authRequiredEntry{
		Kind: authKindLogin, Basis: authBasisLoginPage, Evidence: authEvidenceBrowserName, Source: "启动", FirstAt: now, At: now, Count: 1,
	}
	feed := node.admin.requests.adminFeed()
	for kind := range adminFeedKindCount {
		feed.dirty[kind].Store(0)
	}
	removed, err := node.admin.removeAccount(func(deleteDirectory func(*aistudio.Account) error) (*aistudio.Account, error) {
		return node.admin.pool.Remove(x, deleteDirectory)
	})
	if err != nil || removed == nil || removed.ID != x {
		t.Fatalf("删除 %v %v", removed, err)
	}
	var lines []string
	for _, message := range serviceLogMessages(node.admin.requests) {
		if strings.Contains(message, "WAA Worker 停止") || strings.Contains(message, "WAA Worker 已停止") || strings.HasPrefix(message, "账户已") {
			lines = append(lines, clusterOffDuration.ReplaceAllString(message, "<时长>"))
		}
	}
	want := []string{"WAA Worker 停止 | PID=0 | 起因=删除", "WAA Worker 已停止 | PID=0 | 耗时=<时长> | 起因=删除", "账户已删除 | 账户=" + x}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("删除路径的日志：\n%s\n应为：\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	if node.admin.service.authRequired.has(x) {
		t.Fatal("需要登录记录应随账户删除")
	}
	if feed.dirty[adminFeedStatus].Load() == 0 || feed.dirty[adminFeedAccounts].Load() == 0 {
		t.Fatal("清除需要登录记录应标记集中推送的状态与账户列表")
	}
	if node.inPool(x) || pathExists(t, filepath.Join(node.root, x)) || !node.inPool("delete-keep@example.com") {
		t.Fatal("删除的账户应移出号池、目录删除，别的账户不动")
	}
	if pathExists(t, filepath.Join(node.dir, "runtime", "cluster", clusterDetachedDir)) {
		t.Fatal("删除不应写迁出目录")
	}
}
