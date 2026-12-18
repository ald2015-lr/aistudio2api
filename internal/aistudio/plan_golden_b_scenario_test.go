package aistudio

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

// 试用档金样 B（设计第八节）：权益请求与目录请求的方法、路径、请求头、请求体在改动前后逐字节相同，不新增请求类型。只用改动前就有的接口，
// 原样放进改动前的代码树里运行（PLAN_GOLDEN_WRITE=1）生成 testdata/plan_golden_b.json；记录在认证传输层（RPCTransport）的请求上，
// 之下的 HTTP 发送（transport_http.go）这一步没有改动。权益回答分别为 [1]、[1,null,true]、[1,null,false]、[2,null,0]、[null,null,0]，
// 目录一行带第 96 项（下标 95）为真

// planGoldenBenefitAnswers 为金样 B 的权益回答
var planGoldenBenefitAnswers = []string{"[1]", "[1,null,true]", "[1,null,false]", "[2,null,0]", "[null,null,0]"}

// planGoldenBTransport 记下每个请求，权益请求回 benefit，目录请求回 catalog，其他回 [5]
type planGoldenBTransport struct {
	mu       sync.Mutex
	benefit  string
	catalog  string
	requests []string
}

func (transport *planGoldenBTransport) Do(_ context.Context, rpc RPCRequest) (*RPCResponse, error) {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	names := make([]string, 0, len(rpc.Header))
	for name := range rpc.Header {
		names = append(names, name)
	}
	sort.Strings(names)
	headers := make([]string, 0, len(names))
	for _, name := range names {
		headers = append(headers, name+"="+strings.Join(rpc.Header[name], ","))
	}
	transport.requests = append(transport.requests, strings.Join([]string{
		rpc.Method, strings.TrimPrefix(rpc.URL, MakerSuiteRPCBase), strings.Join(headers, ";"), string(rpc.Body),
	}, " | "))
	body := "[5]"
	switch rpc.Method {
	case "GetAiStudioBenefitTier":
		body = transport.benefit
	case "ListModels":
		body = transport.catalog
	}
	return &RPCResponse{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {JSONProtobufContentType}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}, nil
}

// planGoldenBCatalog 返回目录回答：一行普通模型，一行 neon 带访问方式 [1,3] 与第 96 项为真
func planGoldenBCatalog(t *testing.T) string {
	t.Helper()
	plain := catalogTestRow("gemini-flash-latest", 0)
	neon := make([]any, 100)
	copy(neon, catalogTestRow("gemini-4-neon", 0))
	neon[82] = []int{1, 3}
	neon[95] = true
	return catalogTestRaw(t, plain, neon)
}

// takePlanGoldenB 对每种权益回答同步两次目录（第二次带上权益请求头），返回各自记下的请求
func takePlanGoldenB(t *testing.T) map[string][]string {
	t.Helper()
	result := make(map[string][]string, len(planGoldenBenefitAnswers))
	for _, answer := range planGoldenBenefitAnswers {
		transport := &planGoldenBTransport{benefit: answer, catalog: planGoldenBCatalog(t)}
		const accountID = "plan-golden-b@example.com"
		pool := catalogTestPool(t, accountID)
		service, err := NewPooledService(pool, catalogTestClient(t, transport))
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := service.RefreshAccountModels(context.Background(), accountID); err != nil {
				t.Fatalf("权益回答 %s：%v", answer, err)
			}
		}
		transport.mu.Lock()
		result[answer] = append([]string(nil), transport.requests...)
		transport.mu.Unlock()
	}
	return result
}

// planGoldenBPath 为金样 B 的文件
var planGoldenBPath = filepath.Join("testdata", "plan_golden_b.json")

// TestPlanGoldenBWrite 只在 PLAN_GOLDEN_WRITE=1 时运行：在改动前的代码树里生成金样 B
func TestPlanGoldenBWrite(t *testing.T) {
	if os.Getenv("PLAN_GOLDEN_WRITE") != "1" {
		t.Skip("只在生成金样时运行")
	}
	data, err := json.MarshalIndent(takePlanGoldenB(t), "", " ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(planGoldenBPath, append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}
