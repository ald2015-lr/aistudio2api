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
// 自己经 newRuntimeHooks 接假上游（见 startAuthRestartGen）
func TestMain(m *testing.M) {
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

// offlineRPCTransport 为测试进程里 newRuntime 装配的协议客户端默认的普通 RPC 传输：一律返回拨号失败，与没有外网的机器上相同，
// 不连 Google。原先直接用真实的 MakerSuite HTTP 传输：本机解析不了 Google 的域名，按网络错误处理、测试通过；CI 能连外网，
// 拿到真实的 401（测试 Cookie 是假的），同一个测试本机通过、CI 失败
type offlineRPCTransport struct{}

func (offlineRPCTransport) Do(_ context.Context, rpc aistudio.RPCRequest) (*aistudio.RPCResponse, error) {
	return nil, &net.OpError{Op: "dial", Net: "tcp", Err: fmt.Errorf("测试进程不连外网（%s %s）", rpc.Method, rpc.AccountID)}
}
