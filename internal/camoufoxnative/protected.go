package camoufoxnative

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ProtectedResponse 表示由固定指纹浏览器流式返回的 MakerSuite 响应
type ProtectedResponse struct {
	StatusCode int
	Header     http.Header
	Body       io.ReadCloser
}

type protectedResponseMetadata struct {
	Status  int         `json:"status"`
	Headers [][2]string `json:"headers"`
	Error   string      `json:"error"`
}

// protectedChunk 为一次正文轮询的回复。页面给每个响应块编号（从 0 起），Base 为 Data[0] 的编号；Data 为页面里全部还没被 Go 确认的块，
// 所以 Done 时 Data 一定带着到结尾为止的全部数据。Missing 为页面里找不到这个请求的状态（页面已刷新或导航），与原先一样按流结束处理
type protectedChunk struct {
	Base    int64    `json:"base"`
	Data    []string `json:"data"`
	Done    bool     `json:"done"`
	Error   string   `json:"error"`
	Missing bool     `json:"missing"`
}

// SendProtected 通过固定指纹 Camoufox 页面发送请求，保留原生 TLS、HTTP/2、请求头、Cookie 和页面指纹
func (worker *Worker) SendProtected(ctx context.Context, rawURL string, headers http.Header, body []byte) (*ProtectedResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	worker.mu.Lock()
	if worker.closed {
		worker.mu.Unlock()
		return nil, errors.New("Camoufox runtime 已关闭")
	}
	client := worker.client
	contextID := worker.contextID
	worker.mu.Unlock()

	encodedURL, _ := json.Marshal(rawURL)
	encodedHeaders, err := json.Marshal(browserRequestHeaders(headers))
	if err != nil {
		return nil, fmt.Errorf("编码浏览器请求头: %w", err)
	}
	encodedBody, _ := json.Marshal(string(body))
	requestID := rand.Text()
	encodedID, _ := json.Marshal(requestID)
	expression := fmt.Sprintf(`(() => {
  const id = %s;
  const requests = window.__aistudioProtectedRequests ||= new Map();
  const state = {controller: new AbortController(), status: 0, headers: [], chunks: [], base: 0, done: false, error: "", waiters: new Set()};
  const notify = () => { for (const wake of [...state.waiters]) wake(); };
  requests.set(id, state);
  (async () => {
    try {
      const response = await fetch(%s, {
        method: "POST",
        headers: %s,
        body: %s,
        credentials: "include",
        signal: state.controller.signal
      });
      state.status = response.status;
      state.headers = [...response.headers.entries()];
      notify();
      if (!response.body) return;
      const reader = response.body.getReader();
      for (;;) {
        const {value, done} = await reader.read();
        while (state.chunks.length >= %d) {
          if (state.controller.signal.aborted) throw new DOMException("Aborted", "AbortError");
          await new Promise(resolve => setTimeout(resolve, 5));
        }
        if (done) break;
        let binary = "";
        for (let offset = 0; offset < value.length; offset += 32768) {
          binary += String.fromCharCode(...value.subarray(offset, offset + 32768));
        }
        state.chunks.push(btoa(binary));
        notify();
      }
    } catch (error) {
      state.error = String(error);
    } finally {
      state.done = true;
      notify();
    }
  })();
  return true;
})()`, encodedID, encodedURL, encodedHeaders, encodedBody, protectedPageChunkLimit)
	startCtx, cancelStart := context.WithTimeout(context.Background(), protectedStartTimeout)
	_, err = client.evaluateBool(startCtx, contextID, expression)
	cancelStart()
	if err != nil {
		// 这条命令只是让页面发起一次 fetch，正常会立即返回；超时说明浏览器已卡死，标记为不可用以便重建
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil && client.broken() == nil {
			worker.markStalled(fmt.Errorf("浏览器 %s 内没有回应发起请求的命令: %w", protectedStartTimeout, err))
		}
		return nil, errors.Join(fmt.Errorf("浏览器发送受保护请求: %w", err), worker.cancelProtectedRequest(requestID))
	}
	metadata, err := worker.waitProtectedHeaders(ctx, requestID)
	if err != nil {
		return nil, errors.Join(err, worker.cancelProtectedRequest(requestID))
	}
	responseHeaders := make(http.Header, len(metadata.Headers)+1)
	for _, pair := range metadata.Headers {
		responseHeaders.Add(pair[0], pair[1])
	}
	if responseHeaders.Get("Content-Type") == "" {
		responseHeaders.Set("Content-Type", "application/json+protobuf")
	}
	bodyCtx, cancelBody := context.WithCancel(ctx)
	return &ProtectedResponse{
		StatusCode: metadata.Status,
		Header:     responseHeaders,
		Body: &protectedResponseBody{
			ctx: bodyCtx, cancel: cancelBody, worker: worker, requestID: requestID,
		},
	}, nil
}

// waitProtectedHeaders 通过短命令读取异步请求的响应头
func (worker *Worker) waitProtectedHeaders(ctx context.Context, requestID string) (protectedResponseMetadata, error) {
	encodedID, _ := json.Marshal(requestID)
	// 长轮询：响应头还没到时在页面里等到响应头、出错或超时才返回，Go 端不必每 10～100ms 空轮询一次
	expression := fmt.Sprintf(`(async () => {
  const state = window.__aistudioProtectedRequests.get(%s);
  if (state && state.status === 0 && !state.error && !state.done) {
    await new Promise((resolve) => {
      const wake = () => { clearTimeout(timer); state.waiters.delete(wake); resolve(); };
      const timer = setTimeout(wake, %d);
      state.waiters.add(wake);
    });
  }
  return JSON.stringify({status: state.status, headers: state.headers, error: state.error});
})()`, encodedID, protectedLongPollWait.Milliseconds())
	lastProgress := time.Now()
	interval := protectedPollMin
	for {
		if err := ctx.Err(); err != nil {
			return protectedResponseMetadata{}, err
		}
		pollCtx, cancel := context.WithTimeout(context.Background(), protectedPollTimeout)
		value, err := worker.client.evaluateString(pollCtx, worker.contextID, expression)
		cancel()
		protectedStats.headerPolls.Add(1)
		if err != nil {
			if worker.transientPollFailure(err, lastProgress) {
				continue
			}
			return protectedResponseMetadata{}, err
		}
		lastProgress = time.Now()
		var metadata protectedResponseMetadata
		if err := json.Unmarshal([]byte(value), &metadata); err != nil {
			return metadata, fmt.Errorf("解析浏览器响应元数据: %w", err)
		}
		if metadata.Status > 0 {
			return metadata, nil
		}
		if metadata.Error != "" {
			return metadata, errors.New(metadata.Error)
		}
		if err := waitContext(ctx, interval); err != nil {
			return metadata, err
		}
		interval = nextPollInterval(interval)
	}
}

// nextPollInterval 返回下一次空轮询前的等待时间：连续没有新数据时逐步加倍到上限。
// 固定 10ms 轮询时，请求在等待上游思考的几秒里会向浏览器发出数百条空命令；
// 高并发时这些命令占用大量 CPU（浏览器执行脚本、双方编解码 JSON）
func nextPollInterval(current time.Duration) time.Duration {
	return min(current*2, protectedPollMax)
}

func browserRequestHeaders(headers http.Header) [][2]string {
	order := []string{
		"X-AIStudio-G1-Tier",
		"X-AIStudio-Visit-Id",
		"X-Goog-Ext-519733851-bin",
		"X-Goog-Api-Key",
		"X-Goog-AuthUser",
		"Authorization",
		"Content-Type",
		"X-User-Agent",
	}
	result := make([][2]string, 0, len(order))
	for _, name := range order {
		if value := strings.TrimSpace(headers.Get(name)); value != "" {
			result = append(result, [2]string{name, value})
		}
	}
	return result
}

// StorageCookies 导出当前固定指纹浏览器 Cookie，供账户状态签名和持久化
func (worker *Worker) StorageCookies(ctx context.Context) ([]byte, error) {
	worker.mu.Lock()
	if worker.closed {
		worker.mu.Unlock()
		return nil, errors.New("Camoufox runtime 已关闭")
	}
	client := worker.client
	worker.mu.Unlock()
	result, err := client.command(ctx, "storage.getCookies", map[string]any{})
	if err != nil {
		return nil, fmt.Errorf("导出浏览器 Cookie: %w", err)
	}
	items, _ := result["cookies"].([]any)
	cookies := make([]storageCookie, 0, len(items))
	for _, raw := range items {
		value, _ := raw.(map[string]any)
		if cookie, ok := decodeStorageCookie(value); ok {
			cookies = append(cookies, cookie)
		}
	}
	sort.SliceStable(cookies, func(left, right int) bool {
		if cookies[left].Domain != cookies[right].Domain {
			return cookies[left].Domain < cookies[right].Domain
		}
		if cookies[left].Name != cookies[right].Name {
			return cookies[left].Name < cookies[right].Name
		}
		return cookies[left].Path < cookies[right].Path
	})
	return json.Marshal(cookies)
}

// localStorageExportExpression 只读地导出当前页面 origin 的全部 localStorage（按键名排序）：
// 用 key(i) 枚举，键名与 Storage 自带属性同名时也不会漏掉；不写入、不删除，不触发 storage 事件
const localStorageExportExpression = `(() => {
  const items = [];
  for (let index = 0; index < localStorage.length; index++) {
    const name = localStorage.key(index);
    if (name !== null) items.push({name, value: localStorage.getItem(name) ?? ''});
  }
  items.sort((left, right) => (left.name < right.name ? -1 : left.name > right.name ? 1 : 0));
  return JSON.stringify({origin: location.origin, localStorage: items});
})()`

// StorageLocalStorage 导出当前 AI Studio 页面 origin 的 localStorage（格式与 storage state 的一个 origin 相同），
// 供 Worker 就绪后写回账户持久状态；页面当前不在 AI Studio 时返回错误。错误文案不含 localStorage 的值
func (worker *Worker) StorageLocalStorage(ctx context.Context) ([]byte, error) {
	worker.mu.Lock()
	if worker.closed {
		worker.mu.Unlock()
		return nil, errors.New("Camoufox runtime 已关闭")
	}
	client := worker.client
	contextID := worker.contextID
	worker.mu.Unlock()
	return client.exportAIStudioLocalStorage(ctx, contextID)
}

// exportAIStudioLocalStorage 导出页面当前 origin 的 localStorage（见 Worker.StorageLocalStorage）：只接受 AI Studio 的 origin，错误文案不含值
func (client *bidiClient) exportAIStudioLocalStorage(ctx context.Context, contextID string) ([]byte, error) {
	encoded, err := client.evaluateString(ctx, contextID, localStorageExportExpression)
	if err != nil {
		return nil, fmt.Errorf("导出浏览器 localStorage: %w", err)
	}
	var origin storageOrigin
	if err := json.Unmarshal([]byte(encoded), &origin); err != nil {
		return nil, errors.New("导出浏览器 localStorage: 页面返回的结果无法解析")
	}
	if origin.Origin != aiStudioOrigin {
		return nil, fmt.Errorf("导出浏览器 localStorage: 页面 origin 不是 AI Studio（%s）", origin.Origin)
	}
	if origin.LocalStorage == nil {
		origin.LocalStorage = []localStorageItem{}
	}
	return json.Marshal(origin)
}

type protectedResponseBody struct {
	ctx       context.Context
	cancel    context.CancelFunc
	worker    *Worker
	requestID string

	mu     sync.Mutex
	buffer []byte
	done   bool
	closed bool
	// next 为已收下的响应块数，也就是下一块的编号：每次轮询把它带给页面，页面只删编号小于它的块（已确认），
	// 被放弃的轮询（5 秒没等到回复，迟到的回复被丢弃）带走的块下一次轮询会原样再拿到
	next int64
	// lastProgress 为最近一次成功轮询的时间，用于判断浏览器是否长时间无响应
	lastProgress time.Time
	// pollInterval 为空轮询后的等待时间，收到数据时恢复到下限
	pollInterval time.Duration
}

func (body *protectedResponseBody) Read(target []byte) (int, error) {
	body.mu.Lock()
	defer body.mu.Unlock()
	if body.closed {
		return 0, io.ErrClosedPipe
	}
	for len(body.buffer) == 0 && !body.done {
		if err := body.ctx.Err(); err != nil {
			return 0, err
		}
		if body.lastProgress.IsZero() {
			body.lastProgress = time.Now()
		}
		chunk, err := body.worker.readProtectedChunk(body.requestID, body.next)
		if err != nil {
			if body.worker.transientPollFailure(err, body.lastProgress) {
				continue
			}
			body.done = true
			return 0, errors.Join(err, body.worker.cancelProtectedRequest(body.requestID))
		}
		body.lastProgress = time.Now()
		if chunk.Missing {
			// 页面里找不到请求状态（页面已刷新或导航，状态随旧文档一起没了）：与原先一样按流结束处理，缓冲里已收下的数据照常交出
			body.done = true
			break
		}
		if chunk.Error != "" {
			// 页面读流报错：与原先一样不交出同一次带回的数据、直接报错（首字前同账号重新生成的判定不变），并取消、删除页面里的请求
			body.done = true
			return 0, errors.Join(errors.New(chunk.Error), body.worker.cancelProtectedRequest(body.requestID))
		}
		// 页面只删 Go 确认过的块，回复总是从 next 开始；编号更小的是已收下的重发块（跳过），更大说明中间缺了块（不应出现），
		// 出现就报错结束，不静默丢掉
		if chunk.Base > body.next {
			body.done = true
			return 0, errors.Join(fmt.Errorf("浏览器响应块编号不连续：期望 %d，收到从 %d 开始", body.next, chunk.Base),
				body.worker.cancelProtectedRequest(body.requestID))
		}
		for index, data := range chunk.Data {
			if chunk.Base+int64(index) < body.next {
				continue
			}
			body.buffer, err = base64.StdEncoding.AppendDecode(body.buffer, []byte(data))
			if err != nil {
				// 解不开的块没有收下，下一次轮询还会原样交回，接着读会把这次已解码的部分再交出一遍：直接结束并取消页面里的请求，
				// 这次带回的数据一律不交出（进入循环时缓冲是空的，里面只有这次带回的数据）
				body.buffer = nil
				body.done = true
				return 0, errors.Join(fmt.Errorf("解码浏览器响应块: %w", err), body.worker.cancelProtectedRequest(body.requestID))
			}
			body.next++
		}
		if chunk.Done {
			// 页面读流已正常结束，这次回复带着到结尾为止的全部数据：在后台删除页面里的请求状态，不在这里等回复，
			// 免得浏览器忙时拖慢结束（Close 此时直接返回）
			body.done = true
			go body.worker.releaseProtectedRequest(body.requestID)
			break
		}
		if len(chunk.Data) > 0 || body.pollInterval == 0 {
			body.pollInterval = protectedPollMin
		}
		if len(body.buffer) == 0 && !body.done {
			timer := time.NewTimer(body.pollInterval)
			select {
			case <-body.ctx.Done():
				timer.Stop()
				return 0, body.ctx.Err()
			case <-timer.C:
			}
			body.pollInterval = nextPollInterval(body.pollInterval)
		}
	}
	if len(body.buffer) == 0 {
		return 0, io.EOF
	}
	n := copy(target, body.buffer)
	body.buffer = body.buffer[n:]
	return n, nil
}

func (body *protectedResponseBody) Close() error {
	body.cancel()
	body.mu.Lock()
	if body.closed {
		body.mu.Unlock()
		return nil
	}
	body.closed = true
	done := body.done
	body.mu.Unlock()
	if done {
		return nil
	}
	return body.worker.cancelProtectedRequest(body.requestID)
}

// readProtectedChunk 取页面里还没被确认的响应块。ack 为 Go 已收下的块数：页面先删掉编号小于 ack 的块，再返回其余全部；
// 这次的回复丢了（命令超时被放弃）也不要紧，下一次带同样的 ack 会再拿到。页面不在这里删除请求状态：正常结束时
// Go 收齐最后一块后由 releaseProtectedRequest 删除，读流报错、出错或取消时由 cancelProtectedRequest 删除
func (worker *Worker) readProtectedChunk(requestID string, ack int64) (protectedChunk, error) {
	encodedID, _ := json.Marshal(requestID)
	// 长轮询：没有新数据时在页面里等到有数据、结束或超时才返回。原先每个进行中的请求
	// 每 10～100ms 向浏览器发一条空命令，并发高时这些命令占满浏览器与本程序的 CPU，新请求生成 proof 也要排队
	expression := fmt.Sprintf(`(async () => {
  const state = window.__aistudioProtectedRequests?.get(%s);
  if (!state) return JSON.stringify({missing: true});
  const drop = Math.min(Math.max(%d - state.base, 0), state.chunks.length);
  if (drop > 0) { state.chunks.splice(0, drop); state.base += drop; }
  if (state.chunks.length === 0 && !state.done) {
    await new Promise((resolve) => {
      const wake = () => { clearTimeout(timer); state.waiters.delete(wake); resolve(); };
      const timer = setTimeout(wake, %d);
      state.waiters.add(wake);
    });
  }
  return JSON.stringify({base: state.base, data: state.chunks, done: state.done, error: state.error});
})()`, encodedID, ack, protectedLongPollWait.Milliseconds())
	ctx, cancel := context.WithTimeout(context.Background(), protectedPollTimeout)
	defer cancel()
	value, err := worker.client.evaluateString(ctx, worker.contextID, expression)
	if err != nil {
		return protectedChunk{}, err
	}
	var chunk protectedChunk
	if err := json.Unmarshal([]byte(value), &chunk); err != nil {
		return protectedChunk{}, fmt.Errorf("解析浏览器响应块: %w", err)
	}
	protectedStats.chunkPolls.Add(1)
	if len(chunk.Data) > 0 {
		protectedStats.chunkPollsWithData.Add(1)
	}
	return chunk, nil
}

func (worker *Worker) cancelProtectedRequest(requestID string) error {
	encodedID, _ := json.Marshal(requestID)
	expression := fmt.Sprintf(`(() => {
  const state = window.__aistudioProtectedRequests?.get(%s);
  if (!state) return true;
  state.controller.abort();
  window.__aistudioProtectedRequests.delete(%s);
  return true;
})()`, encodedID, encodedID)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := worker.client.evaluateBool(ctx, worker.contextID, expression)
	return err
}

// releaseProtectedRequest 在 Go 收齐最后一块（页面读流正常结束）之后删除页面里的请求状态，复用 cancelProtectedRequest 的命令
// （fetch 已结束，abort 不起作用），在后台执行、期限 2 秒。浏览器忙、2 秒没等到回复时命令仍会在页面执行；
// 控制连接断开或页面换了文档时请求状态本来就随之没了。原先在带结束标记的那次轮询里删除，那次回复一丢，最后的数据就跟着丢了
func (worker *Worker) releaseProtectedRequest(requestID string) {
	_ = worker.cancelProtectedRequest(requestID)
}

const (
	// protectedPageChunkLimit 为页面里还没被 Go 确认的响应块上限（含已经交出、等下一次轮询确认的）：到达上限时页面暂停读取，
	// 由 HTTP/2 流控让上游等待。原先只数还没交出的块、上限 8；确认要晚一次轮询，上限翻倍，单位时间能交出的块数与原来相同
	protectedPageChunkLimit = 16
	// protectedStartTimeout 为让页面发起受保护请求的命令期限
	protectedStartTimeout = 15 * time.Second
	// protectedPollMin 与 protectedPollMax 为轮询间隔的下限与上限：有新数据时 10ms，连续空轮询逐步放宽到 100ms
	protectedPollMin = 10 * time.Millisecond
	protectedPollMax = 100 * time.Millisecond
	// protectedStallLimit 为连续轮询失败的容忍时长：浏览器在这段时间内一直没有回应才判定请求失败
	protectedStallLimit = 60 * time.Second
)

// protectedPollTimeout 与 protectedLongPollWait 为变量只是为了测试里调小（见 protected_ack_test.go），运行时不改
var (
	// protectedPollTimeout 为单次轮询命令的期限
	protectedPollTimeout = 5 * time.Second
	// protectedLongPollWait 为页面内长轮询的最长等待：有数据会立即返回，必须小于 protectedPollTimeout
	protectedLongPollWait = time.Second
)

// transientPollFailure 判断轮询失败是否只是浏览器暂时繁忙：命令超时、控制连接仍然正常，
// 且距上次成功轮询未超过容忍时长。此时继续轮询即可，不必让请求失败
func (worker *Worker) transientPollFailure(err error, lastProgress time.Time) bool {
	if !errors.Is(err, context.DeadlineExceeded) || worker.client.broken() != nil {
		return false
	}
	if time.Since(lastProgress) < protectedStallLimit {
		return true
	}
	// 浏览器长时间不回应（进程还在但卡死）：标记为不可用，让 Worker 被重建，后续请求不再分给它
	worker.markStalled(fmt.Errorf("浏览器超过 %s 没有回应: %w", protectedStallLimit, err))
	return false
}

// protectedStats 统计读取受保护请求响应头与响应块的轮询次数
var protectedStats struct {
	headerPolls        atomic.Int64
	chunkPolls         atomic.Int64
	chunkPollsWithData atomic.Int64
}
