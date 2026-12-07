package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// fakeLedger 记录收到的查询与正文，可指定返回的错误
type fakeLedger struct {
	mu        sync.Mutex
	capture   bool
	bodies    []RequestBody
	usage     []UsageQuery
	records   []UsageRecordQuery
	exportErr error
	exportCSV string
}

func (ledger *fakeLedger) BodyCapture() bool { return ledger.capture }

func (ledger *fakeLedger) SaveBody(body RequestBody) {
	ledger.mu.Lock()
	ledger.bodies = append(ledger.bodies, body)
	ledger.mu.Unlock()
}

func (ledger *fakeLedger) Usage(_ context.Context, query UsageQuery) (UsageReport, error) {
	ledger.mu.Lock()
	ledger.usage = append(ledger.usage, query)
	ledger.mu.Unlock()
	return UsageReport{From: query.From, To: query.To, StackBy: query.Stack}, nil
}

func (ledger *fakeLedger) Records(_ context.Context, query UsageRecordQuery) (UsageRecordPage, error) {
	ledger.mu.Lock()
	ledger.records = append(ledger.records, query)
	ledger.mu.Unlock()
	return UsageRecordPage{Items: []UsageRecord{}}, nil
}

func (ledger *fakeLedger) ExportRecords(_ context.Context, _ UsageRecordQuery, output io.Writer) error {
	if ledger.exportCSV != "" {
		if _, err := io.WriteString(output, ledger.exportCSV); err != nil {
			return err
		}
	}
	return ledger.exportErr
}

func (ledger *fakeLedger) RequestBody(_ context.Context, id string) (RequestBody, error) {
	if id == "known" {
		return RequestBody{ID: id, Request: "in", Response: "out"}, nil
	}
	return RequestBody{}, ErrRequestBodyNotFound
}

// ledgerTestHandler 创建带管理令牌与账本的完整路由
func ledgerTestHandler(ledger RequestLedger) http.Handler {
	return NewHandler(modelListService{}, Config{APIKey: "sk-test", AdminToken: testAdminToken, Ledger: ledger})
}

// adminGet 携带管理令牌请求控制面
func adminGet(handler http.Handler, target string) *httptest.ResponseRecorder {
	request := localRequest(target)
	request.Header.Set("X-Admin-Token", testAdminToken)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// usageRange 返回最近一小时的 from 与 to 参数
func usageRange() string {
	now := time.Now().UTC().Truncate(time.Second)
	return "from=" + url.QueryEscape(now.Add(-time.Hour).Format(time.RFC3339)) + "&to=" + url.QueryEscape(now.Format(time.RFC3339))
}

// TestLedgerRoutesRequireAdminToken 用量接口与其他控制面接口一样需要管理令牌，携带公开 API key 也不行
func TestLedgerRoutesRequireAdminToken(t *testing.T) {
	handler := ledgerTestHandler(&fakeLedger{})
	for _, target := range []string{
		"/api/usage?" + usageRange(), "/api/usage/records?" + usageRange(),
		"/api/usage/records.csv?" + usageRange(), "/api/requests/known/body",
	} {
		request := localRequest(target)
		request.Header.Set("Authorization", "Bearer sk-test")
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("%s 没有管理令牌 status = %d，期望 401", target, recorder.Code)
		}
		if recorder := adminGet(handler, target); recorder.Code != http.StatusOK {
			t.Fatalf("%s 携带管理令牌 status = %d: %s", target, recorder.Code, recorder.Body.String())
		}
	}
}

// TestLedgerRoutesAbsentWithoutLedger 没有账本时不注册用量接口，返回 404 而不是解引用空账本
func TestLedgerRoutesAbsentWithoutLedger(t *testing.T) {
	handler := ledgerTestHandler(nil)
	if recorder := adminGet(handler, "/api/usage?"+usageRange()); recorder.Code != http.StatusNotFound {
		t.Fatalf("没有账本时 status = %d，期望 404", recorder.Code)
	}
}

// TestUsageQueryValidation 校验时间范围、时区、分桶与堆叠维度，筛选值按逗号拆分并去重
func TestUsageQueryValidation(t *testing.T) {
	ledger := &fakeLedger{}
	handler := ledgerTestHandler(ledger)
	now := time.Now().UTC().Truncate(time.Second)
	format := func(value time.Time) string { return url.QueryEscape(value.Format(time.RFC3339)) }
	for _, test := range []struct {
		name  string
		query string
	}{
		{name: "缺少时间", query: ""},
		{name: "先后颠倒", query: "from=" + format(now) + "&to=" + format(now.Add(-time.Hour))},
		{name: "超过 93 天", query: "from=" + format(now.Add(-94*24*time.Hour)) + "&to=" + format(now)},
		{name: "时区无效", query: usageRange() + "&tz=Mars/Base"},
		{name: "分桶无效", query: usageRange() + "&bucket=7"},
		{name: "分桶过多", query: "from=" + format(now.Add(-30*24*time.Hour)) + "&to=" + format(now) + "&bucket=60"},
		{name: "堆叠维度无效", query: usageRange() + "&stack=status"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if recorder := adminGet(handler, "/api/usage?"+test.query); recorder.Code != http.StatusBadRequest {
				t.Fatalf("status = %d，期望 400: %s", recorder.Code, recorder.Body.String())
			}
		})
	}
	if len(ledger.usage) != 0 {
		t.Fatalf("无效查询不应到达账本: %d", len(ledger.usage))
	}
	recorder := adminGet(handler, "/api/usage?"+usageRange()+"&tz=Asia/Shanghai&stack=account&model=a,b,a&model=c&state=failed")
	if recorder.Code != http.StatusOK {
		t.Fatalf("有效查询 status = %d: %s", recorder.Code, recorder.Body.String())
	}
	query := ledger.usage[0]
	if query.Location.String() != "Asia/Shanghai" || query.Stack != "account" || query.Bucket != time.Minute {
		t.Fatalf("查询参数不对: location=%s stack=%s bucket=%s", query.Location, query.Stack, query.Bucket)
	}
	if strings.Join(query.Filters["model"], ",") != "a,b,c" || strings.Join(query.Filters["state"], ",") != "failed" {
		t.Fatalf("筛选值不对: %+v", query.Filters)
	}
}

// TestUsagePairsParams 不带组合参数时与原先相同（带全部组合）；pairs=0 不聚合组合；pairs_account、pairs_model 只读一行的组合，
// 取值可以为空（未分配）且原样使用；取值无效或互相冲突时返回 400，不到达账本
func TestUsagePairsParams(t *testing.T) {
	for _, test := range []struct {
		name  string
		query string
		skip  bool
		of    *UsagePairsOf
	}{
		{name: "不带参数", query: ""},
		{name: "pairs=1", query: "&pairs=1"},
		{name: "pairs=0", query: "&pairs=0", skip: true},
		{name: "按账户", query: "&pairs_account=a%40example.test&account=a%40example.test,b", of: &UsagePairsOf{Dimension: "account", Key: "a@example.test"}},
		{name: "未分配的账户", query: "&pairs_account=", of: &UsagePairsOf{Dimension: "account", Key: ""}},
		{name: "按模型原样取值", query: "&pairs_model=%20x%2Cy", of: &UsagePairsOf{Dimension: "model", Key: " x,y"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ledger := &fakeLedger{}
			recorder := adminGet(ledgerTestHandler(ledger), "/api/usage?"+usageRange()+test.query)
			if recorder.Code != http.StatusOK || len(ledger.usage) != 1 {
				t.Fatalf("status = %d: %s", recorder.Code, recorder.Body.String())
			}
			query := ledger.usage[0]
			if query.SkipPairs != test.skip || !reflect.DeepEqual(query.PairsOf, test.of) {
				t.Fatalf("SkipPairs=%v PairsOf=%+v，期望 %v %+v", query.SkipPairs, query.PairsOf, test.skip, test.of)
			}
		})
	}
	for _, bad := range []string{"&pairs=2", "&pairs=false", "&pairs_account=a&pairs_model=b", "&pairs=0&pairs_model=b", "&pairs=0&pairs_account="} {
		ledger := &fakeLedger{}
		if recorder := adminGet(ledgerTestHandler(ledger), "/api/usage?"+usageRange()+bad); recorder.Code != http.StatusBadRequest || len(ledger.usage) != 0 {
			t.Fatalf("%s status = %d，期望 400 且不到达账本: %s", bad, recorder.Code, recorder.Body.String())
		}
	}
}

// TestUsageRecordQueryParsing 记录查询解析游标、状态码、关键字与每页条数
func TestUsageRecordQueryParsing(t *testing.T) {
	ledger := &fakeLedger{}
	handler := ledgerTestHandler(ledger)
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	cursor := EncodeUsageCursor(UsageCursor{Time: at, ID: "req_1"})
	recorder := adminGet(handler, "/api/usage/records?"+usageRange()+"&cursor="+cursor+"&status=429&q=%20timeout%20&limit=20&account=x")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body.String())
	}
	query := ledger.records[0]
	if query.Before == nil || !query.Before.Time.Equal(at) || query.Before.ID != "req_1" {
		t.Fatalf("游标没有往返: %+v", query.Before)
	}
	if query.Status != 429 || query.Search != "timeout" || query.Limit != 20 || query.Filters["account"][0] != "x" {
		t.Fatalf("查询参数不对: %+v", query)
	}
	for _, bad := range []string{"&cursor=!!", "&status=99", "&limit=500"} {
		if recorder := adminGet(handler, "/api/usage/records?"+usageRange()+bad); recorder.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d，期望 400", bad, recorder.Code)
		}
	}
}

// TestUsageRecordQueryExtra 记录查询只认 extra=1 为“只看由补充池服务”；不带、extra=0 与其他取值都与不带相同（不报 400）
func TestUsageRecordQueryExtra(t *testing.T) {
	for suffix, want := range map[string]bool{"": false, "&extra=1": true, "&extra=0": false, "&extra=yes": false} {
		ledger := &fakeLedger{}
		recorder := adminGet(ledgerTestHandler(ledger), "/api/usage/records?"+usageRange()+suffix)
		if recorder.Code != http.StatusOK || len(ledger.records) != 1 || ledger.records[0].Extra != want {
			t.Fatalf("%q：status=%d、查询 %+v，期望 extra=%t", suffix, recorder.Code, ledger.records, want)
		}
	}
	data, err := json.Marshal(UsageRecord{ID: "r"})
	if err != nil || strings.Contains(string(data), `"extra"`) {
		t.Fatalf("没有由补充池服务的记录不应输出 extra：%s", data)
	}
}

// TestUsageExportErrors 导出在写出之前失败时返回 JSON 错误；写出之后失败只能中断下载
func TestUsageExportErrors(t *testing.T) {
	failing := ledgerTestHandler(&fakeLedger{exportErr: errors.New("磁盘错误")})
	recorder := adminGet(failing, "/api/usage/records.csv?"+usageRange())
	if recorder.Code != http.StatusInternalServerError || !strings.Contains(recorder.Body.String(), "usage_export_failed") {
		t.Fatalf("写出之前失败: status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if strings.Contains(recorder.Header().Get("Content-Type"), "text/csv") {
		t.Fatal("错误响应不应声明为 CSV")
	}
	partial := ledgerTestHandler(&fakeLedger{exportCSV: "time,id\n", exportErr: errors.New("中途失败")})
	recorder = adminGet(partial, "/api/usage/records.csv?"+usageRange())
	if recorder.Code != http.StatusOK || !strings.HasPrefix(recorder.Header().Get("Content-Type"), "text/csv") ||
		!strings.Contains(recorder.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("写出之后失败: status=%d header=%v", recorder.Code, recorder.Header())
	}
	if recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("导出响应应禁止缓存")
	}
}

// TestRequestBodyEndpoint 正文不存在时返回 404
func TestRequestBodyEndpoint(t *testing.T) {
	handler := ledgerTestHandler(&fakeLedger{})
	if recorder := adminGet(handler, "/api/requests/missing/body"); recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d，期望 404", recorder.Code)
	}
	recorder := adminGet(handler, "/api/requests/known/body")
	var body RequestBody
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil || body.Request != "in" || body.Response != "out" {
		t.Fatalf("正文不对: %s err=%v", recorder.Body.String(), err)
	}
}

// bodyEchoService 原样回复一段固定文本
type bodyEchoService struct{ modelListService }

func (bodyEchoService) Generate(context.Context, aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	events := make(chan aistudio.Event, 2)
	events <- aistudio.Event{Kind: aistudio.EventText, Text: "hello"}
	events <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "STOP"}
	close(events)
	return events, nil
}

// TestRequestBodyCapture 正文记录只在开启时保存通过密钥校验的 POST 请求，ID 与请求日志一致；token 计数请求与请求头不保存
func TestRequestBodyCapture(t *testing.T) {
	ledger := &fakeLedger{capture: true}
	admin := &capturingAdmin{}
	handler := NewHandler(bodyEchoService{}, Config{APIKey: "sk-test", AdminToken: testAdminToken, Admin: admin, Ledger: ledger})
	body := `{"model":"gemini-2.5-flash","messages":[{"role":"user","content":"hi"}]}`

	if recorder := postJSON(t, handler, "/v1/chat/completions", body, map[string]string{"Authorization": "Bearer wrong"}); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("错误密钥 status = %d", recorder.Code)
	}
	if len(ledger.bodies) != 0 {
		t.Fatal("未通过密钥校验的请求不应保存正文")
	}
	recorder := postJSON(t, handler, "/v1/chat/completions", body, nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body.String())
	}
	if len(ledger.bodies) != 1 {
		t.Fatalf("保存了 %d 条正文，期望 1", len(ledger.bodies))
	}
	saved := ledger.bodies[0]
	entries := admin.finished()
	if saved.ID == "" || saved.ID != entries[len(entries)-1].RequestID {
		t.Fatalf("正文 ID=%q 与请求日志 ID=%q 不一致", saved.ID, entries[len(entries)-1].RequestID)
	}
	if saved.Request != body || saved.RequestSize != int64(len(body)) || !strings.Contains(saved.Response, "hello") {
		t.Fatalf("正文内容不对: %+v", saved)
	}
	if strings.Contains(saved.Request, "sk-test") || strings.Contains(saved.Response, "sk-test") {
		t.Fatal("正文中不应出现 API key")
	}

	postJSON(t, handler, "/v1/messages/count_tokens", `{"model":"gemini-2.5-flash","messages":[{"role":"user","content":"hi"}]}`, nil)
	if len(ledger.bodies) != 1 {
		t.Fatal("token 计数请求不应保存正文")
	}
	ledger.capture = false
	postJSON(t, handler, "/v1/chat/completions", body, nil)
	if len(ledger.bodies) != 1 {
		t.Fatal("关闭正文记录后不应再保存")
	}
}

// TestBodyCaptureTruncates 正文超过上限时只保存前缀，同时记下原始字节数
func TestBodyCaptureTruncates(t *testing.T) {
	capture := &bodyCapture{}
	capture.add([]byte(strings.Repeat("a", requestBodyLimit-10)))
	capture.add([]byte(strings.Repeat("b", 100)))
	text, size := capture.result()
	if len(text) != requestBodyLimit || size != requestBodyLimit+90 || !strings.HasSuffix(text, "bbbbbbbbbb") {
		t.Fatalf("截断不对: len=%d size=%d", len(text), size)
	}
}

// captureAll 把 body 按 chunk 字节一块交给 bodyCapture（chunk 为 0 时一次交完），返回保存的正文与原始字节数
func captureAll(body []byte, chunk int) (string, int64) {
	capture := &bodyCapture{}
	if chunk <= 0 {
		chunk = len(body) + 1
	}
	for start := 0; start < len(body); start += chunk {
		capture.add(body[start:min(start+chunk, len(body))])
	}
	return capture.result()
}

// TestBodyCaptureExactLimitNotTrimmed 正文正好 64 KiB 时没有截断，原样保存：末尾是完整的汉字照样保存，末尾是客户端发来的半个汉字
// （本来就不合法）也不去掉
func TestBodyCaptureExactLimitNotTrimmed(t *testing.T) {
	for _, body := range []string{
		strings.Repeat("a", requestBodyLimit-3) + "中",
		strings.Repeat("a", requestBodyLimit-2) + "\xe4\xb8",
		strings.Repeat("中", requestBodyLimit/3) + "a",
	} {
		if len(body) != requestBodyLimit {
			t.Fatalf("用例长度 %d", len(body))
		}
		for _, chunk := range []int{0, 1000, 4096} {
			text, size := captureAll([]byte(body), chunk)
			if text != body || size != requestBodyLimit {
				t.Fatalf("正好 64 KiB 不应截短：len=%d size=%d 末尾=%q", len(text), size, text[max(0, len(text)-4):])
			}
		}
	}
}

// TestBodyCaptureTrimsSplitCharacter 正文超过 64 KiB、截断处落在 2 字节、3 字节汉字或 4 字节 emoji 中间（各种错位，一次写入或
// 分块写入、分块边界也落在字符中间）时，去掉末尾半个字符，保存的正文是合法 UTF-8、是原文的前缀；字符完整落在上限之内或刚好在
// 上限之后开始时不去掉；原始字节数不变
func TestBodyCaptureTrimsSplitCharacter(t *testing.T) {
	for _, char := range []string{"é", "中", "😀"} {
		for inside := 0; inside <= len(char); inside++ {
			// 这个字符有 inside 个字节落在上限之内
			body := []byte(strings.Repeat("a", requestBodyLimit-inside) + char + strings.Repeat(char+"尾", 50))
			want := requestBodyLimit
			if inside > 0 && inside < len(char) {
				want = requestBodyLimit - inside
			}
			for _, chunk := range []int{0, 1, 7, 4096, requestBodyLimit - 1} {
				text, size := captureAll(body, chunk)
				if len(text) != want || !utf8.ValidString(text) || !strings.HasPrefix(string(body), text) || size != int64(len(body)) {
					t.Fatalf("%q 有 %d 字节在上限内、分块 %d：len=%d（期望 %d）合法=%v size=%d（期望 %d）",
						char, inside, chunk, len(text), want, utf8.ValidString(text), size, len(body))
				}
			}
		}
	}
	// 成段的中文与 emoji：前面补 0～3 个 ASCII 字节，让上限落在字符的每一个位置
	for pad := range 4 {
		body := []byte(strings.Repeat("a", pad) + strings.Repeat("中文测试😀", requestBodyLimit/14+10))
		text, size := captureAll(body, 4096)
		if !utf8.ValidString(text) || len(text) < requestBodyLimit-3 || len(text) > requestBodyLimit ||
			!strings.HasPrefix(string(body), text) || size != int64(len(body)) {
			t.Fatalf("补 %d 字节：len=%d 合法=%v size=%d", pad, len(text), utf8.ValidString(text), size)
		}
	}
}

// TestBodyCaptureKeepsInvalidUTF8 不是截断造成的非法 UTF-8 原样保存：没有截断的正文（末尾半个汉字、非法字节）一字不改；截断后
// 末尾是非法字节、孤立的续字节或不合法的多字节开头（过长编码、超出 Unicode 范围）时也不去掉；原始字节数不变
func TestBodyCaptureKeepsInvalidUTF8(t *testing.T) {
	for _, body := range []string{"abc\xe4\xb8", "\xff\xfe", "前缀\x80\x80", "x\xf0\x9f\x98"} {
		text, size := captureAll([]byte(body), 0)
		if text != body || size != int64(len(body)) {
			t.Fatalf("没有截断的 %q 被改成 %q（size=%d）", body, text, size)
		}
	}
	for _, tail := range []string{"\xff", "\x80\x80\x80", "a\x80", "\xe0\x80", "\xed\xa0", "\xf4\x90", "\xf5\x80"} {
		body := []byte(strings.Repeat("a", requestBodyLimit-len(tail)) + tail + "后面被截掉的部分")
		text, size := captureAll(body, 0)
		if text != string(body[:requestBodyLimit]) || size != int64(len(body)) {
			t.Fatalf("截断后末尾为 %q：保存了 len=%d 末尾=%q size=%d", tail, len(text), text[max(0, len(text)-4):], size)
		}
	}
}

// longTextService 回复一段给定的文字
type longTextService struct {
	modelListService
	text string
}

func (service longTextService) Generate(context.Context, aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	events := make(chan aistudio.Event, 2)
	events <- aistudio.Event{Kind: aistudio.EventText, Text: service.text}
	events <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "STOP"}
	close(events)
	return events, nil
}

// TestRequestBodyCaptureTrimsSplitCharacter 经正文记录中间件保存：超过 64 KiB 的中文请求与响应，截断处落在汉字中间时保存的正文
// 是合法 UTF-8、是原文的前缀，请求与响应的原始字节数照旧是完整正文的字节数
func TestRequestBodyCaptureTrimsSplitCharacter(t *testing.T) {
	prefix := `{"model":"gemini-2.5-flash","messages":[{"role":"user","content":"`
	splitResponses := 0
	for pad := range 3 {
		ledger := &fakeLedger{capture: true}
		handler := NewHandler(longTextService{text: strings.Repeat("a", pad) + strings.Repeat("回答", 20000)},
			Config{APIKey: "sk-test", AdminToken: testAdminToken, Admin: &capturingAdmin{}, Ledger: ledger})
		// 让上限落在汉字中间：pad 为 0、2 时上限内留下汉字的 1 个字节，为 1 时留下 2 个字节
		fill := (requestBodyLimit-len(prefix)-1)%3 + pad%2*2
		body := prefix + strings.Repeat("a", fill) + strings.Repeat("中文", 20000) + `"}]}`
		if utf8.RuneStart(body[requestBodyLimit]) {
			t.Fatalf("用例没有把上限放在汉字中间（pad=%d）", pad)
		}
		recorder := postJSON(t, handler, "/v1/chat/completions", body, nil)
		if recorder.Code != http.StatusOK || len(ledger.bodies) != 1 {
			t.Fatalf("status = %d，保存了 %d 条正文", recorder.Code, len(ledger.bodies))
		}
		saved := ledger.bodies[0]
		if !utf8.ValidString(saved.Request) || !strings.HasPrefix(body, saved.Request) || len(saved.Request) < requestBodyLimit-2 ||
			saved.RequestSize != int64(len(body)) {
			t.Fatalf("请求正文：len=%d 合法=%v size=%d（期望 %d）", len(saved.Request), utf8.ValidString(saved.Request), saved.RequestSize, len(body))
		}
		response := recorder.Body.String()
		if len(response) <= requestBodyLimit {
			t.Fatalf("响应只有 %d 字节，用例没有超过上限", len(response))
		}
		if !utf8.RuneStart(response[requestBodyLimit]) {
			splitResponses++
		}
		if !utf8.ValidString(saved.Response) || !strings.HasPrefix(response, saved.Response) || len(saved.Response) < requestBodyLimit-2 ||
			saved.ResponseSize != int64(len(response)) {
			t.Fatalf("响应正文：len=%d 合法=%v size=%d（期望 %d）", len(saved.Response), utf8.ValidString(saved.Response), saved.ResponseSize, len(response))
		}
	}
	if splitResponses == 0 {
		t.Fatal("三种错位下响应的截断处都没有落在汉字中间，用例没有覆盖到")
	}
}
