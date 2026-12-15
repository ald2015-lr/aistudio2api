package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
)

// 节点接口的处理函数（cluster_nodes.go）：带密码的请求正文的读法（一个一次分配好的缓冲、用完清零、格式不对时不回显）与请求信息

// fakeNodeCalls 为替身的节点接口记下的调用
type fakeNodeCalls struct {
	mu sync.Mutex
	// passwords 为 ClusterAddNode、ClusterRetryProvision 收到时请求里的密码（测试核对收到的值）；adds、retries 为收到的请求
	passwords []string
	adds      []*ClusterAddNodeInput
	retries   []*ClusterRetryInput
	// take 为真时替身像应用一样拿走密码（请求里的置零）
	take bool
}

var fakeNodes = map[*fakeClusterFleet]*fakeNodeCalls{}
var fakeNodesMu sync.Mutex

// nodeCalls 返回替身的节点调用记录（没有时建一个）
func (fleet *fakeClusterFleet) nodeCalls() *fakeNodeCalls {
	fakeNodesMu.Lock()
	defer fakeNodesMu.Unlock()
	calls := fakeNodes[fleet]
	if calls == nil {
		calls = &fakeNodeCalls{}
		fakeNodes[fleet] = calls
	}
	return calls
}

// secretText 返回 SecretBytes 的原文（测试核对用）
func secretText(secret *cluster.SecretBytes) string {
	var text string
	_ = cluster.SecretString(secret, func(value string) error { text = value; return nil })
	return text
}

func (fleet *fakeClusterFleet) ClusterProbe(context.Context, ClusterProbeInput) (ClusterProbeResult, error) {
	fleet.record("probe")
	return ClusterProbeResult{ProbeID: "p-0123456789abcdef"}, fleet.err
}

func (fleet *fakeClusterFleet) ClusterAddNode(_ context.Context, input *ClusterAddNodeInput, _ ClusterRequestMeta) (ClusterAddNodeResult, error) {
	fleet.record("add")
	calls := fleet.nodeCalls()
	calls.mu.Lock()
	defer calls.mu.Unlock()
	calls.passwords = append(calls.passwords, secretText(&input.Password))
	calls.adds = append(calls.adds, input)
	if calls.take {
		input.Password = cluster.SecretBytes{}
	}
	return ClusterAddNodeResult{NodeID: "n-0a1b2c3d", State: cluster.NodeRecordProvisioning}, fleet.err
}

func (fleet *fakeClusterFleet) ClusterRetryProvision(_ context.Context, _ string, input *ClusterRetryInput, _ ClusterRequestMeta) error {
	fleet.record("retry")
	calls := fleet.nodeCalls()
	calls.mu.Lock()
	defer calls.mu.Unlock()
	calls.passwords = append(calls.passwords, secretText(&input.Password))
	calls.retries = append(calls.retries, input)
	return fleet.err
}

// randomPassword 返回运行时生成的测试密码（带空格、引号、反斜杠与非 ASCII）
func randomPassword(t *testing.T) string {
	t.Helper()
	buffer := make([]byte, 8)
	if _, err := rand.Read(buffer); err != nil {
		t.Fatal(err)
	}
	return `pw "x" \é-` + hex.EncodeToString(buffer)
}

// captureBodyBuffers 换掉读正文的缓冲，返回每次分配的缓冲（测试结束时换回）
func captureBodyBuffers(t *testing.T) func() [][]byte {
	t.Helper()
	var mu sync.Mutex
	var buffers [][]byte
	previous := newClusterBodyBuffer
	newClusterBodyBuffer = func(capacity int) []byte {
		buffer := make([]byte, 0, capacity)
		mu.Lock()
		buffers = append(buffers, buffer)
		mu.Unlock()
		return buffer
	}
	t.Cleanup(func() { newClusterBodyBuffer = previous })
	return func() [][]byte {
		mu.Lock()
		defer mu.Unlock()
		return buffers
	}
}

// expectZeroBuffers 断言读正文的缓冲在处理函数返回之后全是 0（整个容量）
func expectZeroBuffers(t *testing.T, name string, buffers [][]byte) {
	t.Helper()
	if len(buffers) == 0 {
		t.Fatalf("%s：没有经 newClusterBodyBuffer 读正文", name)
	}
	for _, buffer := range buffers {
		for index, b := range buffer[:cap(buffer)] {
			if b != 0 {
				t.Fatalf("%s：读正文的缓冲第 %d 个字节没有清零", name, index)
			}
		}
	}
}

// TestAddBodyReader 带密码的请求正文（规格测试 32）：格式不对（含密码的半截 JSON、密码不是字符串、多余的内容、超过 64 KiB）回 400
// invalid_request“请求格式不对”，回答不含密码；读正文的缓冲在处理函数返回之后全是 0；格式对时密码原样交给应用，应用没有拿走的（重试
// 不需要密码、添加校验不通过）由处理函数清零，拿走的不清零。节点接口只在实现了 ClusterFleet 时注册
func TestAddBodyReader(t *testing.T) {
	control := clusterTestControl()
	newHandler := func() (*fakeClusterFleet, http.Handler) {
		fleet := &fakeClusterFleet{fakeClusterAdmin: &fakeClusterAdmin{mode: "controller"}}
		return fleet, clusterControl(fleet, control)
	}
	password := randomPassword(t)
	quoted := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(password)
	post := func(handler http.Handler, path, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder
	}
	bad := map[string]string{
		"半截 JSON":    `{"probe_id":"p-1","password":"` + quoted + `","user":`,
		"密码不是字符串":    `{"password":` + strings.Repeat("7", 12) + `,"probe_id":"` + quoted + `"}`,
		"多余的内容":      `{"password":"` + quoted + `"} {"x":1}`,
		"超过 64 KiB":  `{"password":"` + quoted + `","name":"` + strings.Repeat("a", clusterSecretBodyLimit) + `"}`,
		"密码里有单独的代理项": `{"password":"` + quoted + `\ud800"}`,
	}
	for _, path := range []string{"/api/cluster/nodes", "/api/cluster/nodes/n-0a1b2c3d/provision/retry"} {
		for name, body := range bad {
			buffers := captureBodyBuffers(t)
			fleet, handler := newHandler()
			recorder := post(handler, path, body)
			if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), `"invalid_request"`) ||
				!strings.Contains(recorder.Body.String(), clusterBadRequestText) {
				t.Fatalf("%s %s：%d %s", path, name, recorder.Code, recorder.Body.String())
			}
			for _, form := range []string{password, quoted, hex.EncodeToString([]byte(password))} {
				if strings.Contains(recorder.Body.String(), form) {
					t.Fatalf("%s %s：回答带了密码", path, name)
				}
			}
			if calls := fleet.called(); len(calls) != 0 {
				t.Fatalf("%s %s：格式不对时不应调用应用：%v", path, name, calls)
			}
			expectZeroBuffers(t, path+" "+name, buffers())
		}
	}

	// 格式对：密码原样交给应用；应用没有拿走的由处理函数清零
	for _, take := range []bool{false, true} {
		buffers := captureBodyBuffers(t)
		fleet, handler := newHandler()
		fleet.nodeCalls().take = take
		recorder := post(handler, "/api/cluster/nodes", `{"probe_id":"p-1","password":"`+quoted+`","user":"root"}`)
		if recorder.Code != http.StatusAccepted || strings.Contains(recorder.Body.String(), password) {
			t.Fatalf("添加：%d %s", recorder.Code, recorder.Body.String())
		}
		calls := fleet.nodeCalls()
		if len(calls.passwords) != 1 || calls.passwords[0] != password {
			t.Fatal("应用收到的密码不对")
		}
		if !calls.adds[0].Password.Empty() {
			t.Fatalf("处理函数返回之后请求里的密码应已清零或被拿走（take=%t）", take)
		}
		expectZeroBuffers(t, "添加", buffers())
	}
	buffers := captureBodyBuffers(t)
	fleet, handler := newHandler()
	recorder := post(handler, "/api/cluster/nodes/n-0a1b2c3d/provision/retry", `{"password":"`+quoted+`"}`)
	if recorder.Code != http.StatusAccepted || recorder.Body.String() != `{"node_id":"n-0a1b2c3d","state":"provisioning"}`+"\n" {
		t.Fatalf("重试：%d %q", recorder.Code, recorder.Body.String())
	}
	if calls := fleet.nodeCalls(); len(calls.passwords) != 1 || calls.passwords[0] != password || !calls.retries[0].Password.Empty() {
		t.Fatal("重试：应用应收到密码，返回之后请求里的密码应已清零")
	}
	expectZeroBuffers(t, "重试", buffers())

	// 没有正文
	_, handler = newHandler()
	if recorder := post(handler, "/api/cluster/nodes", ""); recorder.Code != http.StatusBadRequest {
		t.Fatalf("没有正文：%d", recorder.Code)
	}
	// C2 的替身（没有实现 ClusterFleet）：节点接口没有注册，交给原路由
	c2 := &fakeClusterAdmin{mode: "controller"}
	if recorder := post(clusterControl(c2, control), "/api/cluster/nodes", `{"password":"x"}`); recorder.Code != http.StatusNotFound ||
		len(c2.called()) != 0 {
		t.Fatalf("C2 的替身：%d %v", recorder.Code, c2.called())
	}
}

// TestClusterRequestMetaVia 来源为回环地址（前面有 nginx）时审计另记 X-Real-IP（没有时 X-Forwarded-For 的第一个）里的 IP，不是 IP 的
// 不要；来源不是回环地址时不看这两个头
func TestClusterRequestMetaVia(t *testing.T) {
	for _, test := range []struct {
		remote, realIP, forwarded, via string
	}{
		{"127.0.0.1:5", "10.1.2.3", "10.9.9.9", "10.1.2.3"},
		{"127.0.0.1:5", "", "10.9.9.9, 10.8.8.8", "10.9.9.9"},
		{"127.0.0.1:5", "not-an-ip", "also bad", ""},
		{"[::1]:5", "", "2001:db8::1", "2001:db8::1"},
		{"10.0.0.5:5", "10.1.2.3", "10.9.9.9", ""},
	} {
		request := httptest.NewRequest(http.MethodPost, "/api/cluster/nodes", nil)
		request.RemoteAddr = test.remote
		if test.realIP != "" {
			request.Header.Set("X-Real-IP", test.realIP)
		}
		if test.forwarded != "" {
			request.Header.Set("X-Forwarded-For", test.forwarded)
		}
		if meta := clusterRequestMeta(request); meta.Via != test.via {
			t.Fatalf("%+v：via=%q", test, meta.Via)
		}
	}
}
