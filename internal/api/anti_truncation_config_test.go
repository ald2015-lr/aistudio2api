package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// 抗截断的 7 个配置在管理接口上的写法（docs/anti-truncation.md 3.2.3，第 8 步；ANTI_TRUNCATION_TAIL_CHECK 见 3.5.5）：GET /api/config 总是返回，PUT /api/config 不带这些字段（旧版页面）时
// 交给管理服务的是空指针（由管理服务沿用现值），带了时原样交出（false 与 0 都是有效值）

// runtimeConfigAdmin 记下 PUT /api/config 收到的设置，GET 返回 current
type runtimeConfigAdmin struct {
	AdminService
	mu       sync.Mutex
	current  RuntimeConfig
	received []RuntimeConfig
}

func (admin *runtimeConfigAdmin) RuntimeConfig(context.Context) (RuntimeConfig, error) {
	return admin.current, nil
}

func (admin *runtimeConfigAdmin) UpdateRuntimeConfig(_ context.Context, value RuntimeConfig) (RuntimeConfig, error) {
	admin.mu.Lock()
	defer admin.mu.Unlock()
	admin.received = append(admin.received, value)
	return value, nil
}

// TestRuntimeConfigAntiTruncationFields GET 带 7 个字段；PUT 不带这些字段（旧版页面）时交给管理服务的指针为 nil（沿用现值由管理服务处理），
// 带了时原样交出：关闭、0 轮、error、0 种换写法、拦截不换号、结尾核对 off、不包裹都不被当成缺省；结尾核对的写法原样交给管理服务（规范写法与校验
// 在管理服务里，见 app 的 UpdateRuntimeConfig）
func TestRuntimeConfigAntiTruncationFields(t *testing.T) {
	enabled, rounds, failure, retries, blockSwitch, tailCheck, wrap := true, 5, "partial", 3, true, "fence,tag", true
	admin := &runtimeConfigAdmin{current: RuntimeConfig{
		AntiTruncationEnabled: &enabled, AntiTruncationMaxRounds: &rounds, AntiTruncationNonstreamFailure: &failure, AntiTruncationBlockRetries: &retries,
		AntiTruncationBlockSwitch: &blockSwitch, AntiTruncationTailCheck: &tailCheck, FullOutputWrap: &wrap,
	}}
	handler := NewHandler(modelListService{}, Config{APIKey: "sk-test", AdminToken: testAdminToken, Admin: admin})
	recorder := adminRequest(handler, http.MethodGet, "/api/config", "")
	body := recorder.Body.String()
	for _, field := range []string{
		`"anti_truncation_enabled":true`, `"anti_truncation_max_rounds":5`, `"anti_truncation_nonstream_failure":"partial"`,
		`"anti_truncation_block_retries":3`, `"anti_truncation_block_switch":true`, `"anti_truncation_tail_check":"fence,tag"`, `"full_output_wrap":true`,
	} {
		if recorder.Code != http.StatusOK || !strings.Contains(body, field) {
			t.Fatalf("GET /api/config 应带 %s：%d %s", field, recorder.Code, body)
		}
	}

	legacy := `{"init_timeout":"2m0s","request_timeout":"5m0s","long_output_enabled":true}`
	if recorder := adminRequest(handler, http.MethodPut, "/api/config", legacy); recorder.Code != http.StatusOK {
		t.Fatalf("PUT 旧版页面：%d %s", recorder.Code, recorder.Body.String())
	}
	changed := `{"init_timeout":"2m0s","request_timeout":"5m0s","anti_truncation_enabled":false,"anti_truncation_max_rounds":0,` +
		`"anti_truncation_nonstream_failure":"error","anti_truncation_block_retries":0,"anti_truncation_block_switch":false,` +
		`"anti_truncation_tail_check":"OFF","full_output_wrap":false}`
	if recorder := adminRequest(handler, http.MethodPut, "/api/config", changed); recorder.Code != http.StatusOK {
		t.Fatalf("PUT 新版页面：%d %s", recorder.Code, recorder.Body.String())
	}
	admin.mu.Lock()
	received := append([]RuntimeConfig(nil), admin.received...)
	admin.mu.Unlock()
	if len(received) != 2 {
		t.Fatalf("管理服务收到 %d 次保存", len(received))
	}
	if old := received[0]; old.AntiTruncationEnabled != nil || old.AntiTruncationMaxRounds != nil || old.AntiTruncationNonstreamFailure != nil ||
		old.AntiTruncationBlockRetries != nil || old.AntiTruncationBlockSwitch != nil || old.AntiTruncationTailCheck != nil || old.FullOutputWrap != nil {
		t.Fatalf("旧版页面不带这些字段时应为 nil（沿用现值）：%+v", old)
	}
	if got := received[1]; got.AntiTruncationEnabled == nil || *got.AntiTruncationEnabled || got.AntiTruncationMaxRounds == nil ||
		*got.AntiTruncationMaxRounds != 0 || got.AntiTruncationNonstreamFailure == nil || *got.AntiTruncationNonstreamFailure != "error" ||
		got.AntiTruncationBlockRetries == nil || *got.AntiTruncationBlockRetries != 0 || got.AntiTruncationBlockSwitch == nil || *got.AntiTruncationBlockSwitch ||
		got.AntiTruncationTailCheck == nil || *got.AntiTruncationTailCheck != "OFF" || got.FullOutputWrap == nil || *got.FullOutputWrap {
		t.Fatalf("新版页面的值应原样交出：%+v", got)
	}
	// 缺省时不输出（omitempty），旧版页面原样回存不会多出这些字段
	if data, err := json.Marshal(RuntimeConfig{}); err != nil || strings.Contains(string(data), "anti_truncation") || strings.Contains(string(data), "full_output_wrap") {
		t.Fatalf("缺省时不应输出：%s (%v)", data, err)
	}
}
