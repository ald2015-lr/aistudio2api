package api

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// 管理页登录 Cookie 的名字（Config.AdminCookieName，C3 D60）：集群模式关闭与主控为空名字，与加入多服务器之前逐字节相同；多服务器的节点
// 用 aistudio2api_admin_<节点 ID>，只认这个名字

// testNodeCookieName 为节点的登录 Cookie 名
const testNodeCookieName = AdminTokenCookie + "_n-0a1b"

// pageLogin 带令牌参数打开一次管理页，返回响应
func pageLogin(handler http.Handler) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, localRequest("/?admin_token="+testAdminToken+"&tab=logs"))
	return recorder
}

// withCookie 返回带一个 Cookie 的回环请求
func withCookie(target, name, value string) *http.Request {
	request := localRequest(target)
	request.AddCookie(&http.Cookie{Name: name, Value: value})
	return request
}

// TestAdminCookieNameOff 空名字与 C2 逐字节相同：AdminPageMiddleware 与 AdminPageMiddlewareNamed("") 的跳转与 Set-Cookie 完全一样（名字为
// aistudio2api_admin），控制面与管理页（空名字）认 aistudio2api_admin，不认节点的名字
func TestAdminCookieNameOff(t *testing.T) {
	c2 := pageLogin(AdminPageMiddleware("", testAdminToken, okHandler()))
	named := pageLogin(AdminPageMiddlewareNamed("", "", testAdminToken, okHandler()))
	want := AdminTokenCookie + "=" + testAdminToken + "; Path=/; Max-Age=34560000; HttpOnly; SameSite=Strict"
	if c2.Code != http.StatusSeeOther || named.Code != c2.Code || named.Header().Get("Location") != c2.Header().Get("Location") ||
		!slices.Equal(c2.Header().Values("Set-Cookie"), []string{want}) ||
		!slices.Equal(named.Header().Values("Set-Cookie"), c2.Header().Values("Set-Cookie")) {
		t.Fatalf("空名字应与 C2 相同：C2 %d %v / 空名字 %d %v", c2.Code, c2.Header(), named.Code, named.Header())
	}
	for _, handler := range []http.Handler{
		adminAccessMiddleware("", testAdminToken, "", okHandler()), AdminPageMiddlewareNamed("", "", testAdminToken, okHandler()),
	} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, withCookie("/api/status", AdminTokenCookie, testAdminToken))
		if recorder.Code != http.StatusNoContent {
			t.Fatalf("空名字应认 %s：%d", AdminTokenCookie, recorder.Code)
		}
		recorder = httptest.NewRecorder()
		handler.ServeHTTP(recorder, withCookie("/api/status", testNodeCookieName, testAdminToken))
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("空名字不应认节点的 Cookie 名：%d", recorder.Code)
		}
	}
}

// TestAdminCookieNamed 节点的名字：带令牌打开管理页写 aistudio2api_admin_n-0a1b（其余属性与 C2 相同）；控制面与管理页只认这个名字
// （C2 的名字 401），X-Admin-Token 请求头照常；令牌不对的 Cookie 不认
func TestAdminCookieNamed(t *testing.T) {
	login := pageLogin(AdminPageMiddlewareNamed(testNodeCookieName, "", testAdminToken, okHandler()))
	want := testNodeCookieName + "=" + testAdminToken + "; Path=/; Max-Age=34560000; HttpOnly; SameSite=Strict"
	if login.Code != http.StatusSeeOther || login.Header().Get("Location") != "/?tab=logs" ||
		!slices.Equal(login.Header().Values("Set-Cookie"), []string{want}) {
		t.Fatalf("节点的登录 Cookie：%d %v", login.Code, login.Header())
	}
	for name, handler := range map[string]http.Handler{
		"控制面": adminAccessMiddleware("", testAdminToken, testNodeCookieName, okHandler()),
		"管理页": AdminPageMiddlewareNamed(testNodeCookieName, "", testAdminToken, okHandler()),
	} {
		for _, test := range []struct {
			request *http.Request
			want    int
		}{
			{withCookie("/api/status", testNodeCookieName, testAdminToken), http.StatusNoContent},
			{withCookie("/api/status", AdminTokenCookie, testAdminToken), http.StatusUnauthorized},
			{withCookie("/api/status", testNodeCookieName, strings.Repeat("0", len(testAdminToken))), http.StatusUnauthorized},
		} {
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, test.request)
			if recorder.Code != test.want {
				t.Fatalf("%s：Cookie %v → %d，应为 %d", name, test.request.Cookies(), recorder.Code, test.want)
			}
		}
		header := localRequest("/api/status")
		header.Header.Set("X-Admin-Token", testAdminToken)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, header)
		if recorder.Code != http.StatusNoContent {
			t.Fatalf("%s：X-Admin-Token 请求头应照常：%d", name, recorder.Code)
		}
	}
}
