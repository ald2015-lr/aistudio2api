package app

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// TestMain 把模型目录缓存（含坏号记忆，见 catalogCacheDir、badAccountPath）整个测试进程改到临时目录：默认是相对工作目录的
// runtime/model-catalogs，go test 时就是包目录，.gitignore 只忽略根目录的 /runtime/。没有调 useTempCatalogCacheDir 的测试
// （包括以后其他分支新加的、直接调用 newRuntime 的集成测试）也不会在包目录留下 index、blob 与 bad-accounts.json，
// 不会从上一次 go test 留下的文件“来自磁盘”恢复目录。需要与其他测试隔离的仍用 useTempCatalogCacheDir（每个测试一个目录）。
// 同样，newRuntime 装配的协议客户端的普通 RPC 在整个测试进程里默认接 offlineRPCTransport，不连外网；需要上游应答的测试
// 自己经 newRuntimeHooks 接假上游（见 startAuthRestartGen）。
//
// 设了 AISTUDIO2API_TEST_RUN_APP 与 AISTUDIO2API_TEST_RUN_APP_NONCE（同一个 32 位随机串）时测试二进制当作程序本身运行（Run，见 runAppMode）
func TestMain(m *testing.M) {
	runAppMode()
	dir, err := os.MkdirTemp("", "aistudio2api-app-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "创建测试临时目录:", err)
		os.Exit(1)
	}
	catalogCacheDir = filepath.Join(dir, "model-catalogs")
	var offline aistudio.RPCTransport = offlineRPCTransport{}
	newRuntimeHooks.rpcTransport.Store(&offline)
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// runAppMode 在两个变量都设了、取值相同且为 32 位时把测试二进制当作程序本身运行（多进程测试拉起的子进程，见 startAppChild）：
// 父进程每次生成一个随机 nonce、两个变量都设，开发环境里误导出其中一个不会把测试二进制变成程序。模型目录缓存用生产的相对路径
// （不改 catalogCacheDir），普通 RPC 仍不连外网，每次调用在 stderr 写一行标记，父进程据此断言没有联系上游。不返回
func runAppMode() {
	nonce := os.Getenv(appChildRunEnv)
	if nonce == "" || len(nonce) != appChildNonceLength || os.Getenv(appChildNonceEnv) != nonce {
		return
	}
	var transport aistudio.RPCTransport = markedOfflineRPCTransport{}
	newRuntimeHooks.rpcTransport.Store(&transport)
	os.Exit(Run(os.Args[1:]))
}

// 子进程当作程序运行的两个环境变量与 nonce 的长度（16 个随机字节的十六进制）
const (
	appChildRunEnv      = "AISTUDIO2API_TEST_RUN_APP"
	appChildNonceEnv    = "AISTUDIO2API_TEST_RUN_APP_NONCE"
	appChildNonceLength = 32
	// appChildUpstreamMarker 为子进程每次调用普通 RPC 时写在 stderr 的标记
	appChildUpstreamMarker = "AISTUDIO2API-TEST-UPSTREAM-CALL"
)

// markedOfflineRPCTransport 与 offlineRPCTransport 相同（一律拨号失败），另在 stderr 写一行标记：多进程测试据此断言子进程没有联系上游
type markedOfflineRPCTransport struct{}

func (markedOfflineRPCTransport) Do(ctx context.Context, rpc aistudio.RPCRequest) (*aistudio.RPCResponse, error) {
	fmt.Fprintln(os.Stderr, appChildUpstreamMarker)
	return offlineRPCTransport{}.Do(ctx, rpc)
}

// offlineRPCTransport 为测试进程里 newRuntime 装配的协议客户端默认的普通 RPC 传输：一律返回拨号失败，与没有外网的机器上相同，
// 不连 Google。原先直接用真实的 MakerSuite HTTP 传输：本机解析不了 Google 的域名，按网络错误处理、测试通过；CI 能连外网，
// 拿到真实的 401（测试 Cookie 是假的），同一个测试本机通过、CI 失败
type offlineRPCTransport struct{}

func (offlineRPCTransport) Do(_ context.Context, rpc aistudio.RPCRequest) (*aistudio.RPCResponse, error) {
	return nil, &net.OpError{Op: "dial", Net: "tcp", Err: fmt.Errorf("测试进程不连外网（%s %s）", rpc.Method, rpc.AccountID)}
}
