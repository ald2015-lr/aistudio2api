package fleet

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
)

// AuditFile 为审计日志的文件名（在 runtime/cluster/ 下；超过上限时改名为 audit.jsonl.1，只留一个旧文件）
const AuditFile = "audit.jsonl"

// DefaultAuditMaxBytes 为审计日志的大小上限（5 MiB）
const DefaultAuditMaxBytes = 5 << 20

// Audit 为主控的审计日志（D39）：每次操作一行 JSON，追加写（O_APPEND，0600）；再写一行就超过 MaxBytes 时先把现在的文件改名为
// <文件名>.1（替换掉更早的那个）。可以并发使用；不要复制
type Audit struct {
	// Path 为 runtime/cluster/audit.jsonl
	Path string
	// MaxBytes 为大小上限（0 为 DefaultAuditMaxBytes）
	MaxBytes int64
	// Now 为 Entry.At 为零时用的时钟（nil 为 time.Now）
	Now func() time.Time

	mu sync.Mutex
}

// Entry 为审计日志的一行（不含任何秘密：密码、令牌、Key 都不写进来）。字段按 D39：前六个每一行都有（空的 from、node、code
// 不写）；via、route、status 与新旧指纹只有相应的动作才带，空值不写
type Entry struct {
	At time.Time `json:"at"`
	// From 为请求的来源 IP（RemoteAddr；经宝塔的 nginx 时为 127.0.0.1），装机这类后台动作为空
	From string `json:"from,omitempty"`
	// Action 为 node.add、node.provision、node.delete、node.repin、settings.update、nodeview.<method> 等（不常见的方法为 nodeview.OTHER）
	Action string `json:"action"`
	// Node 为节点 ID（与节点无关的动作为空）
	Node string `json:"node,omitempty"`
	// Result 为 ok 或 error
	Result string `json:"result"`
	// Code 为失败时的错误码（C2 的 snake_case 码或装机错误类别）
	Code string `json:"code,omitempty"`
	// Via 为 From 是回环地址（前面有 nginx）时请求头 X-Real-IP 里的 IP，没有时取 X-Forwarded-For 的第一个 IP（不是 IP 的丢掉）。
	// 这是客户端自己带的头，不可信，只供参考（D39）
	Via string `json:"via,omitempty"`
	// Route 为 nodeview.<method> 匹配到的附录 D 路由模式（例如 POST /api/studio-keys/{id}/reveal；没有列出的接口为空）
	Route string `json:"route,omitempty"`
	// Status 为 nodeview.<method> 的响应状态码（转发的与拒绝的都写；请求在回答之前断开的与其余动作为 0，不写）
	Status int `json:"status,omitempty"`
	// OldFingerprint、NewFingerprint 为 node.repin 换掉的与换上的主机密钥指纹（SHA256:…，D63）
	OldFingerprint string `json:"old_fingerprint,omitempty"`
	NewFingerprint string `json:"new_fingerprint,omitempty"`
}

// Append 追加一行（At 为零时取 Now()）。写失败时返回不带绝对路径的错误（调用方写 L48，操作照常进行）
func (a *Audit) Append(entry Entry) (err error) {
	defer func() { err = cluster.Pathless(err, filepath.Dir(a.Path)) }()
	if entry.At.IsZero() {
		if a.Now != nil {
			entry.At = a.Now()
		} else {
			entry.At = time.Now()
		}
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("编码审计日志: %w", err)
	}
	line = append(line, '\n')
	limit := a.MaxBytes
	if limit <= 0 {
		limit = DefaultAuditMaxBytes
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	info, err := os.Lstat(a.Path)
	switch {
	case err == nil && info.Size() > 0 && info.Size()+int64(len(line)) > limit:
		if err := os.Rename(a.Path, a.Path+".1"); err != nil {
			return fmt.Errorf("轮换审计日志: %w", err)
		}
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("读取审计日志: %w", err)
	}
	file, err := os.OpenFile(a.Path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("打开审计日志: %w", err)
	}
	if _, err := file.Write(line); err != nil {
		file.Close()
		return fmt.Errorf("写入审计日志: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("写入审计日志: %w", err)
	}
	return nil
}
