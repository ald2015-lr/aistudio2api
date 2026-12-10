package aistudio

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Set-Cookie 合并照原项目 v0.3.18（RFC 6265）的测试：带 Domain 的 Cookie 补前导点替换原条目（先找规范的 .google.com 条目），
// Max-Age 优先于已过的 Expires，整批先解析再合并（不半写）。原项目的 TestMergeSetCookieHeadersRFC6265 两段并在前两个测试里

// setCookieNow 为本文件的固定时刻（整秒，Expires 按秒解析）
var setCookieNow = time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

// setCookieSource 为固定的来源 URL：host-only Cookie 存为 aistudio.google.com，默认路径为 /x
const setCookieSource = "https://aistudio.google.com/x/y"

func setCookieEntry(name, value, domain string) StateCookie {
	return StateCookie{Name: name, Value: value, Domain: domain, Path: "/", Expires: -1, Secure: true, SameSite: "None"}
}

func setCookieExpires(offset time.Duration) string {
	return setCookieNow.Add(offset).UTC().Format(http.TimeFormat)
}

// TestMergeSetCookieNoDotDomainReplaces Domain=google.com、Domain=.GOOGLE.com、Domain= google.com （前后有空白）都原地替换
// .google.com 条目：下标不变、只有一条、存为 .google.com，CookieValue（签名读的值）为新值，Cookie 头里只有一个值。
// 原先不带点的另存一条，CookieValue 仍取到旧值、请求头带两个值
func TestMergeSetCookieNoDotDomainReplaces(t *testing.T) {
	for _, domain := range []string{"google.com", ".GOOGLE.com", " google.com "} {
		t.Run(domain, func(t *testing.T) {
			state := StorageState{Cookies: []StateCookie{
				setCookieEntry("SID", "sid", ".google.com"),
				setCookieEntry("SAPISID", "old", ".google.com"),
				setCookieEntry("NID", "nid", ".google.com"),
			}}
			header := "SAPISID=new; Domain=" + domain + "; Path=/; Secure; SameSite=None"
			if err := state.MergeSetCookieHeaders([]string{header}, "https://accounts.google.com/RotateCookies", setCookieNow); err != nil {
				t.Fatal(err)
			}
			want := []StateCookie{
				setCookieEntry("SID", "sid", ".google.com"),
				setCookieEntry("SAPISID", "new", ".google.com"),
				setCookieEntry("NID", "nid", ".google.com"),
			}
			if !reflect.DeepEqual(state.Cookies, want) {
				t.Fatalf("合并后\n got %+v\nwant %+v", state.Cookies, want)
			}
			if value, ok := state.CookieValue("SAPISID", aiStudioOrigin+"/", setCookieNow); !ok || value != "new" {
				t.Fatalf("CookieValue(SAPISID) = %q (%v)，应为 new", value, ok)
			}
			if header, _ := state.CookieHeader(aiStudioOrigin+"/", setCookieNow); header != "SID=sid; SAPISID=new; NID=nid" {
				t.Fatalf("Cookie 头 = %q", header)
			}
		})
	}
}

// TestMergeSetCookieRFC6265Upstream 原项目 TestMergeSetCookieHeadersRFC6265：不带点的 Domain 加已过的 Expires 与 Max-Age=3600
// 更新原条目（不留重复旧值、Max-Age 优先）；一批里有非法头时返回错误，前面能解析的头也不写入
func TestMergeSetCookieRFC6265Upstream(t *testing.T) {
	state := StorageState{Cookies: []StateCookie{
		{Name: "__Secure-1PSIDTS", Value: "old-ts", Domain: ".google.com", Path: "/", Expires: float64(setCookieNow.Add(time.Hour).Unix()), HTTPOnly: true, Secure: true},
		{Name: "SIDCC", Value: "old-cc", Domain: ".google.com", Path: "/", Expires: float64(setCookieNow.Add(time.Hour).Unix()), Secure: true},
	}}
	headers := []string{"__Secure-1PSIDTS=new-ts; Domain=google.com; Path=/; Max-Age=3600; Expires=Thu, 01 Jan 1970 00:00:00 GMT; Secure; HttpOnly"}
	if err := state.MergeSetCookieHeaders(headers, "https://accounts.google.com/RotateCookies", setCookieNow); err != nil {
		t.Fatal(err)
	}
	if len(state.Cookies) != 2 || state.Cookies[0].Value != "new-ts" || state.Cookies[0].Domain != ".google.com" {
		t.Fatalf("应原地更新为 .google.com 的 new-ts: %+v", state.Cookies)
	}
	if value, _ := state.CookieValue("__Secure-1PSIDTS", aiStudioOrigin+"/", setCookieNow); value != "new-ts" {
		t.Fatalf("CookieValue = %q，应为 new-ts", value)
	}
	bad := []string{"SIDCC=mutated; Domain=.google.com; Path=/; Max-Age=3600; Secure", "not-a-valid-cookie"}
	if err := state.MergeSetCookieHeaders(bad, "https://accounts.google.com/RotateCookies", setCookieNow); err == nil {
		t.Fatal("非法 Set-Cookie 应返回错误")
	}
	if value, _ := state.CookieValue("SIDCC", aiStudioOrigin+"/", setCookieNow); value != "old-cc" {
		t.Fatalf("合并失败后 SIDCC 被半改写为 %q", value)
	}
}

// TestMergeSetCookieHostOnlyKeepsDomainEntry host-only 与域 Cookie 是两个 Cookie，互不替换（浏览器两个都留、都发）：
//   - 不带 Domain 的（host-only，按来源主机名 aistudio.google.com 存）不碰 .google.com 与 .aistudio.google.com 条目
//     （去掉前导点再找的第二遍只给带 Domain 的头）；
//   - Domain=.aistudio.google.com 或 aistudio.google.com 的头不碰来源主机自己的 host-only 条目 aistudio.google.com，删除同样
//     （第二遍跳过域等于来源主机名的条目）
func TestMergeSetCookieHostOnlyKeepsDomainEntry(t *testing.T) {
	cases := []struct {
		name   string
		state  []StateCookie
		header string
		want   []StateCookie
	}{
		{
			"host-only 头不碰 .google.com",
			[]StateCookie{setCookieEntry("SID", "domain", ".google.com")},
			"SID=host; Path=/; Secure; SameSite=None",
			[]StateCookie{setCookieEntry("SID", "domain", ".google.com"), setCookieEntry("SID", "host", "aistudio.google.com")},
		},
		{
			"host-only 头不碰 .aistudio.google.com",
			[]StateCookie{setCookieEntry("X", "domain", ".aistudio.google.com")},
			"X=host; Path=/; Secure; SameSite=None",
			[]StateCookie{setCookieEntry("X", "domain", ".aistudio.google.com"), setCookieEntry("X", "host", "aistudio.google.com")},
		},
		{
			"Domain=.aistudio.google.com 不碰 host-only 条目",
			[]StateCookie{setCookieEntry("H", "host", "aistudio.google.com")},
			"H=domain; Domain=.aistudio.google.com; Path=/; Secure; SameSite=None",
			[]StateCookie{setCookieEntry("H", "host", "aistudio.google.com"), setCookieEntry("H", "domain", ".aistudio.google.com")},
		},
		{
			"Domain=aistudio.google.com 不碰 host-only 条目",
			[]StateCookie{setCookieEntry("H", "host", "aistudio.google.com")},
			"H=domain; Domain=aistudio.google.com; Path=/; Secure; SameSite=None",
			[]StateCookie{setCookieEntry("H", "host", "aistudio.google.com"), setCookieEntry("H", "domain", ".aistudio.google.com")},
		},
		{
			"删除域 Cookie 不删 host-only 条目",
			[]StateCookie{setCookieEntry("H", "host", "aistudio.google.com"), setCookieEntry("H", "domain", ".aistudio.google.com")},
			"H=; Domain=aistudio.google.com; Path=/; Max-Age=0",
			[]StateCookie{setCookieEntry("H", "host", "aistudio.google.com")},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := StorageState{Cookies: append([]StateCookie(nil), tc.state...)}
			if err := state.MergeSetCookieHeaders([]string{tc.header}, aiStudioOrigin+"/x", setCookieNow); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(state.Cookies, tc.want) {
				t.Fatalf("%s:\n got %+v\nwant %+v", tc.header, state.Cookies, tc.want)
			}
		})
	}
}

// TestMergeSetCookieDeleteRemovesDuplicates 带 Domain 的删除（不论头里带不带点、Max-Age=0 或已过的 Expires）把规范的 .google.com 条目
// 与旧合并留下的不带点 google.com 重复条目一起删，两种顺序都一样：只删一条时剩下的那条照样发给 aistudio.google.com，
// CookieValue（签名读的值）与 Cookie 头取到服务器刚删掉的值，浏览器里这个 Cookie 已经没有了。来源主机自己的 host-only 条目与别的名称不动
func TestMergeSetCookieDeleteRemovesDuplicates(t *testing.T) {
	orders := []struct {
		name  string
		state []StateCookie
	}{
		{"规范条目在前", []StateCookie{
			setCookieEntry("X", "fresh", ".google.com"), setCookieEntry("NID", "nid", ".google.com"),
			setCookieEntry("X", "stale", "google.com"), setCookieEntry("X", "host", "aistudio.google.com"),
		}},
		{"旧条目在前", []StateCookie{
			setCookieEntry("X", "stale", "google.com"), setCookieEntry("NID", "nid", ".google.com"),
			setCookieEntry("X", "fresh", ".google.com"), setCookieEntry("X", "host", "aistudio.google.com"),
		}},
	}
	headers := []string{
		"X=; Domain=google.com; Path=/; Max-Age=0",
		"X=; Domain=.google.com; Path=/; Max-Age=0",
		"X=; Domain=google.com; Path=/; Expires=Thu, 01 Jan 1970 00:00:00 GMT",
	}
	want := []StateCookie{setCookieEntry("NID", "nid", ".google.com"), setCookieEntry("X", "host", "aistudio.google.com")}
	for _, order := range orders {
		for _, header := range headers {
			state := StorageState{Cookies: append([]StateCookie(nil), order.state...)}
			if err := state.MergeSetCookieHeaders([]string{header}, setCookieSource, setCookieNow); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(state.Cookies, want) {
				t.Fatalf("%s，%s:\n got %+v\nwant %+v", order.name, header, state.Cookies, want)
			}
			if value, _ := state.CookieValue("X", aiStudioOrigin+"/", setCookieNow); value != "host" {
				t.Fatalf("%s，%s: CookieValue(X) = %q，应为 host-only 条目的 host", order.name, header, value)
			}
			if cookieHeader, _ := state.CookieHeader(aiStudioOrigin+"/", setCookieNow); cookieHeader != "NID=nid; X=host" {
				t.Fatalf("%s，%s: Cookie 头 = %q", order.name, header, cookieHeader)
			}
		}
	}
}

// TestMergeSetCookieCanonicalPreferred 已有旧合并留下的不带点条目（google.com）时：有规范的 .google.com 条目就更新它（不论头里带不带点），
// 旧条目不动；只有旧条目时原地更新它并改存为 .google.com（头里带点同样如此，否则新值追加在旧值之后，CookieValue 仍取旧值）
func TestMergeSetCookieCanonicalPreferred(t *testing.T) {
	cases := []struct {
		name   string
		state  []StateCookie
		domain string
		want   []StateCookie
	}{
		{
			"旧条目在前、规范条目在后，头里带点",
			[]StateCookie{setCookieEntry("SAPISID", "legacy", "google.com"), setCookieEntry("SAPISID", "canonical", ".google.com")},
			".google.com",
			[]StateCookie{setCookieEntry("SAPISID", "legacy", "google.com"), setCookieEntry("SAPISID", "new", ".google.com")},
		},
		{
			"旧条目在前、规范条目在后，头里不带点",
			[]StateCookie{setCookieEntry("SAPISID", "legacy", "google.com"), setCookieEntry("SAPISID", "canonical", ".google.com")},
			"google.com",
			[]StateCookie{setCookieEntry("SAPISID", "legacy", "google.com"), setCookieEntry("SAPISID", "new", ".google.com")},
		},
		{
			"只有旧条目，头里不带点",
			[]StateCookie{setCookieEntry("SID", "sid", ".google.com"), setCookieEntry("SAPISID", "legacy", "google.com"), setCookieEntry("NID", "nid", ".google.com")},
			"google.com",
			[]StateCookie{setCookieEntry("SID", "sid", ".google.com"), setCookieEntry("SAPISID", "new", ".google.com"), setCookieEntry("NID", "nid", ".google.com")},
		},
		{
			"只有旧条目，头里带点",
			[]StateCookie{setCookieEntry("SID", "sid", ".google.com"), setCookieEntry("SAPISID", "legacy", "google.com"), setCookieEntry("NID", "nid", ".google.com")},
			".google.com",
			[]StateCookie{setCookieEntry("SID", "sid", ".google.com"), setCookieEntry("SAPISID", "new", ".google.com"), setCookieEntry("NID", "nid", ".google.com")},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := StorageState{Cookies: append([]StateCookie(nil), tc.state...)}
			header := "SAPISID=new; Domain=" + tc.domain + "; Path=/; Secure; SameSite=None"
			if err := state.MergeSetCookieHeaders([]string{header}, setCookieSource, setCookieNow); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(state.Cookies, tc.want) {
				t.Fatalf("合并后\n got %+v\nwant %+v", state.Cookies, tc.want)
			}
		})
	}
	// 旧条目在前、规范条目在后时签名读到的是规范条目的新值（同路径按下标取第一条，旧条目先被选中只在只有它时发生）
	state := StorageState{Cookies: []StateCookie{setCookieEntry("SAPISID", "canonical", ".google.com"), setCookieEntry("SAPISID", "legacy", "google.com")}}
	if err := state.MergeSetCookieHeaders([]string{"SAPISID=new; Domain=google.com; Path=/; Secure"}, setCookieSource, setCookieNow); err != nil {
		t.Fatal(err)
	}
	if value, _ := state.CookieValue("SAPISID", aiStudioOrigin+"/", setCookieNow); value != "new" || state.Cookies[1].Value != "legacy" {
		t.Fatalf("规范条目在前时应更新它: CookieValue=%q cookies=%+v", value, state.Cookies)
	}
}

// TestMergeSetCookieKeepsPartitioned 带分区键的条目从不被匹配：同名同路径的 Domain=google.com 头追加一条，分区条目不变
func TestMergeSetCookieKeepsPartitioned(t *testing.T) {
	partitioned := setCookieEntry("SID", "partitioned", ".google.com")
	partitioned.PartitionKey = "https://example.com"
	state := StorageState{Cookies: []StateCookie{partitioned}}
	if err := state.MergeSetCookieHeaders([]string{"SID=new; Domain=google.com; Path=/; Secure; SameSite=None"}, setCookieSource, setCookieNow); err != nil {
		t.Fatal(err)
	}
	want := []StateCookie{partitioned, setCookieEntry("SID", "new", ".google.com")}
	if !reflect.DeepEqual(state.Cookies, want) {
		t.Fatalf("合并后\n got %+v\nwant %+v", state.Cookies, want)
	}
	if err := state.MergeSetCookieHeaders([]string{"SID=; Domain=.google.com; Path=/; Max-Age=0"}, setCookieSource, setCookieNow); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(state.Cookies, []StateCookie{partitioned}) {
		t.Fatalf("删除只应删掉不带分区键的一条: %+v", state.Cookies)
	}
}

// TestMergeSetCookieMaxAgeOverExpires Max-Age>0 时按它算过期时间、忽略 Expires（已过也不删除）；没有 Max-Age 时已过的 Expires 删除、
// 未过的照存；Max-Age=0 与 -1 删除；都没有时为会话 Cookie（-1）。头里的 Domain 带点，只看过期规则（改前只有第一行不同）
func TestMergeSetCookieMaxAgeOverExpires(t *testing.T) {
	maxAge := float64(setCookieNow.Add(time.Hour).UnixNano()) / 1e9
	future := float64(setCookieNow.Add(2*time.Hour).UnixNano()) / 1e9
	cases := []struct {
		name       string
		attributes string
		deleted    bool
		expires    float64
	}{
		{"Max-Age>0 加已过的 Expires", "Max-Age=3600; Expires=" + setCookieExpires(-time.Hour), false, maxAge},
		{"Max-Age>0 加未过的 Expires", "Max-Age=3600; Expires=" + setCookieExpires(2*time.Hour), false, maxAge},
		{"没有 Max-Age、已过的 Expires", "Expires=" + setCookieExpires(-time.Second), true, 0},
		{"没有 Max-Age、正好此刻的 Expires", "Expires=" + setCookieExpires(0), true, 0},
		{"没有 Max-Age、未过的 Expires", "Expires=" + setCookieExpires(2*time.Hour), false, future},
		{"Max-Age=0", "Max-Age=0", true, 0},
		{"Max-Age=-1", "Max-Age=-1", true, 0},
		{"Max-Age=0 加未过的 Expires", "Max-Age=0; Expires=" + setCookieExpires(2*time.Hour), true, 0},
		{"都没有", "", false, -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := StorageState{Cookies: []StateCookie{setCookieEntry("SID", "old", ".google.com"), setCookieEntry("NID", "nid", ".google.com")}}
			header := "SID=new; Domain=.google.com; Path=/; Secure; SameSite=None"
			if tc.attributes != "" {
				header += "; " + tc.attributes
			}
			if err := state.MergeSetCookieHeaders([]string{header}, setCookieSource, setCookieNow); err != nil {
				t.Fatal(err)
			}
			want := []StateCookie{setCookieEntry("NID", "nid", ".google.com")}
			if !tc.deleted {
				replaced := setCookieEntry("SID", "new", ".google.com")
				replaced.Expires = tc.expires
				want = []StateCookie{replaced, setCookieEntry("NID", "nid", ".google.com")}
			}
			if !reflect.DeepEqual(state.Cookies, want) {
				t.Fatalf("%s:\n got %+v\nwant %+v", header, state.Cookies, want)
			}
		})
	}
}

// TestMergeSetCookieBatchAllOrNothing 一批里有非法头时返回错误、状态与之前完全相同（含顺序）；来源 URL 无效时同样
func TestMergeSetCookieBatchAllOrNothing(t *testing.T) {
	original := []StateCookie{
		setCookieEntry("SID", "sid", ".google.com"),
		setCookieEntry("SAPISID", "old", ".google.com"),
		setCookieEntry("X", "host", "aistudio.google.com"),
	}
	batches := [][]string{
		{"SAPISID=new; Domain=google.com; Path=/", "not-a-valid-cookie"},
		{"SID=; Domain=.google.com; Path=/; Max-Age=0", "NEW=x; Path=/", ""},
		{"not-a-valid-cookie", "SAPISID=new; Domain=google.com; Path=/"},
	}
	for index, batch := range batches {
		state := StorageState{Cookies: append([]StateCookie(nil), original...)}
		err := state.MergeSetCookieHeaders(batch, setCookieSource, setCookieNow)
		if err == nil || err.Error() != "Set-Cookie 格式无效" {
			t.Fatalf("第 %d 批应返回 Set-Cookie 格式无效，得到 %v", index, err)
		}
		if !reflect.DeepEqual(state.Cookies, original) {
			t.Fatalf("第 %d 批失败后状态应不变: %+v", index, state.Cookies)
		}
	}
	state := StorageState{Cookies: append([]StateCookie(nil), original...)}
	if err := state.MergeSetCookieHeaders([]string{"SAPISID=new; Domain=google.com; Path=/"}, "not a url", setCookieNow); err == nil ||
		err.Error() != "来源 URL 无效" {
		t.Fatalf("来源 URL 无效应返回错误，得到 %v", err)
	}
	if !reflect.DeepEqual(state.Cookies, original) {
		t.Fatalf("来源 URL 无效时状态应不变: %+v", state.Cookies)
	}
}

// setCookieModelEntry 为对照模型的一条：class 为 domain（任何 google.com 写法）或 host（aistudio.google.com）
type setCookieModelEntry struct {
	name, path, class string
	partitioned       bool
	cookie            StateCookie
}

// TestMergeSetCookieModel 按模型随机检查（固定种子）：名称 {SID, SAPISID, SIDCC, X}、Domain {无, google.com, .google.com, GOOGLE.com,
// 前后有空白}、路径 {/, /x, 无（默认 /x）}、随机的 Max-Age 与 Expires，偶尔夹一个非法头。对照为按 (名称, 路径, 类) 的有序列表，
// 一个头原地替换、删除或追加。每批之后：(a) 每个 (名称, 路径, 类) 最多一条不带分区键的条目、domain 类都存为 .google.com；
// (b) CookieValue 与对照的选择（路径最长、同长取下标最小）相同；(c) 有非法头的一批不改变状态；状态与对照逐条相同
func TestMergeSetCookieModel(t *testing.T) {
	const seed, batches = 20261209, 400
	rng := rand.New(rand.NewPCG(seed, 3))
	names := []string{"SID", "SAPISID", "SIDCC", "X"}
	paths := []string{"/", "/x"}
	makeCookie := func(name, path, class, value string, expires float64) StateCookie {
		domain := ".google.com"
		if class == "host" {
			domain = "aistudio.google.com"
		}
		return StateCookie{Name: name, Value: value, Domain: domain, Path: path, Expires: expires, Secure: true, SameSite: "None"}
	}
	// 初始状态：每个 (名称, 路径, 类) 最多一条，另有两条带分区键的条目
	var model []setCookieModelEntry
	for _, name := range names {
		for _, path := range paths {
			for _, class := range []string{"domain", "host"} {
				if rng.IntN(3) == 0 {
					model = append(model, setCookieModelEntry{name, path, class, false, makeCookie(name, path, class, "init-"+name, -1)})
				}
			}
		}
	}
	for _, name := range []string{"SID", "SIDCC"} {
		cookie := makeCookie(name, "/", "domain", "partitioned-"+name, -1)
		cookie.PartitionKey = "https://example.com"
		model = append(model, setCookieModelEntry{name, "/", "domain", true, cookie})
	}
	rng.Shuffle(len(model), func(i, j int) { model[i], model[j] = model[j], model[i] })
	cookiesOf := func(model []setCookieModelEntry) []StateCookie {
		cookies := make([]StateCookie, 0, len(model))
		for _, entry := range model {
			cookies = append(cookies, entry.cookie)
		}
		return cookies
	}
	state := StorageState{Cookies: cookiesOf(model)}
	var replaced, deleted, appended, rejected int
	for batch := range batches {
		var headers []string
		next := append([]setCookieModelEntry(nil), model...)
		invalid := false
		for op := range 1 + rng.IntN(4) {
			if rng.IntN(12) == 0 {
				headers = append(headers, "not-a-valid-cookie")
				invalid = true
				continue
			}
			name := names[rng.IntN(len(names))]
			value := fmt.Sprintf("v%d-%d", batch, op)
			header := name + "=" + value
			class := "domain"
			switch domain := []string{"", "google.com", ".google.com", "GOOGLE.com", " google.com "}[rng.IntN(5)]; domain {
			case "":
				class = "host"
			default:
				header += "; Domain=" + domain
			}
			path := paths[rng.IntN(len(paths))]
			if rng.IntN(5) == 0 {
				path = "/x" // 不写 Path，按来源 /x/y 取默认路径 /x
			} else {
				header += "; Path=" + path
			}
			header += "; Secure; SameSite=None"
			maxAge := []int{0, 3600, -1, 0, 0}[rng.IntN(5)] // 0 表示不写
			if rng.IntN(8) == 0 {
				header += "; Max-Age=0"
				maxAge = -1
			} else if maxAge != 0 {
				header += fmt.Sprintf("; Max-Age=%d", maxAge)
			}
			var expiresAt time.Time
			switch rng.IntN(4) {
			case 1:
				expiresAt = setCookieNow.Add(-time.Hour)
			case 2:
				expiresAt = setCookieNow.Add(3 * time.Hour)
			}
			if !expiresAt.IsZero() {
				header += "; Expires=" + expiresAt.UTC().Format(http.TimeFormat)
			}
			headers = append(headers, header)
			expired := maxAge < 0 || maxAge == 0 && !expiresAt.IsZero() && !expiresAt.After(setCookieNow)
			expires := float64(-1)
			if maxAge > 0 {
				expires = float64(setCookieNow.Add(time.Duration(maxAge)*time.Second).UnixNano()) / 1e9
			} else if !expiresAt.IsZero() {
				expires = float64(expiresAt.UnixNano()) / 1e9
			}
			index := -1
			for position, entry := range next {
				if !entry.partitioned && entry.name == name && entry.path == path && entry.class == class {
					index = position
					break
				}
			}
			switch {
			case expired && index >= 0:
				next = append(next[:index], next[index+1:]...)
				deleted++
			case expired:
			case index >= 0:
				next[index].cookie = makeCookie(name, path, class, value, expires)
				replaced++
			default:
				next = append(next, setCookieModelEntry{name, path, class, false, makeCookie(name, path, class, value, expires)})
				appended++
			}
		}
		before := append([]StateCookie(nil), state.Cookies...)
		err := state.MergeSetCookieHeaders(headers, setCookieSource, setCookieNow)
		fail := func(format string, args ...any) {
			t.Fatalf("种子 %d 第 %d 批 %q: %s\n合并前 %+v\n合并后 %+v", seed, batch, headers, fmt.Sprintf(format, args...), before, state.Cookies)
		}
		if invalid {
			if err == nil {
				fail("有非法头应返回错误")
			}
			if !reflect.DeepEqual(state.Cookies, before) {
				fail("(c) 有非法头时状态应不变")
			}
			rejected++
			continue
		}
		if err != nil {
			fail("合并失败: %v", err)
		}
		model = next
		if want := cookiesOf(model); !reflect.DeepEqual(state.Cookies, want) {
			fail("与对照不同，对照 %+v", want)
		}
		seen := map[string]bool{}
		for _, cookie := range state.Cookies {
			if cookie.PartitionKey != "" {
				continue
			}
			if strings.TrimPrefix(cookie.Domain, ".") == "google.com" && cookie.Domain != ".google.com" {
				fail("(a) domain 类条目应存为 .google.com: %+v", cookie)
			}
			key := cookie.Name + " " + cookie.Path + " " + cookie.Domain
			if seen[key] {
				fail("(a) %s 有重复条目", key)
			}
			seen[key] = true
		}
		for _, name := range names {
			want, wantOK, longest := "", false, -1
			for _, entry := range model {
				if entry.name == name && len(entry.path) > longest {
					want, wantOK, longest = entry.cookie.Value, true, len(entry.path)
				}
			}
			if got, ok := state.CookieValue(name, setCookieSource, setCookieNow); got != want || ok != wantOK {
				fail("(b) CookieValue(%s) = %q (%v)，对照为 %q (%v)", name, got, ok, want, wantOK)
			}
		}
	}
	t.Logf("对照里替换 %d、删除 %d、追加 %d 次（含被拒的批次），有非法头被拒 %d 批", replaced, deleted, appended, rejected)
	if replaced == 0 || deleted == 0 || appended == 0 || rejected == 0 {
		t.Fatalf("随机序列应覆盖替换、删除、追加与拒绝: %d %d %d %d", replaced, deleted, appended, rejected)
	}
}

// TestLeaseSetCookieNoDotDomain 经账户租约合并 Domain=google.com 的头（synctest 假时钟）：
//   - 轮换 Cookie SIDCC：替换原条目、不新增键，按只有轮换变化处理，30 秒内不写盘、Go 通道读到新值，正好 30 秒时计时器写出
//     （原先另存一条 google.com 的 SIDCC，新增键立即写盘）；
//   - 非轮换的 SAPISID：立即写盘，CookieValue（签名读的值）为新值（原先另存一条，签名仍取旧值）
func TestLeaseSetCookieNoDotDomain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := testPoolWithAccount(t, "alice@example.com")
		lease, err := pool.AcquireFor(context.Background(), AccountSelection{AccountID: "alice@example.com"})
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Release()
		path := lease.Account().StoragePath
		if err := lease.ReplaceCookies(rotatingTestCookies("OLD", "s1")); err != nil {
			t.Fatal(err)
		}
		written, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		// 气泡里写盘得到的修改时间是墙钟时间、晚于假时钟，按刚写过处理，计时器在一个写盘间隔（30 秒）之后写出
		header := "SIDCC=s2; Domain=google.com; Path=/; Secure; SameSite=None; Expires=" + time.Now().Add(2*time.Hour).UTC().Format(http.TimeFormat)
		if err := lease.MergeSetCookieHeaders([]string{header}, aiStudioOrigin+"/", time.Now()); err != nil {
			t.Fatal(err)
		}
		reloaded, err := lease.ReloadStorageState()
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, cookie := range reloaded.Cookies {
			if cookie.Name == "SIDCC" {
				count++
				if cookie.Domain != ".google.com" || cookie.Value != "s2" {
					t.Fatalf("SIDCC 应原地替换为 .google.com 的 s2: %+v", cookie)
				}
			}
		}
		if count != 1 || len(reloaded.Cookies) != len(rotatingTestCookies("OLD", "s1")) {
			t.Fatalf("不应新增键: SIDCC %d 条，共 %d 条", count, len(reloaded.Cookies))
		}
		time.Sleep(rotatingCookieWriteInterval - time.Nanosecond)
		synctest.Wait()
		if current, _ := os.ReadFile(path); string(current) != string(written) {
			t.Fatal("只有轮换 Cookie 变化时 30 秒内不应写盘")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if got := diskCookie(t, path, "SIDCC"); got != "s2" {
			t.Fatalf("正好 30 秒时应写出暂存的 SIDCC，得到 %q", got)
		}
		// 非轮换的 SAPISID：立即写盘，签名读到新值
		if err := lease.MergeSetCookieHeaders([]string{"SAPISID=new; Domain=google.com; Path=/; Secure; SameSite=None"}, aiStudioOrigin+"/", time.Now()); err != nil {
			t.Fatal(err)
		}
		if got := diskCookie(t, path, "SAPISID"); got != "new" {
			t.Fatalf("非轮换 Cookie 应立即写盘，磁盘上 SAPISID=%q", got)
		}
		reloaded, err = lease.ReloadStorageState()
		if err != nil {
			t.Fatal(err)
		}
		if value, _ := reloaded.CookieValue("SAPISID", aiStudioOrigin+"/", time.Now()); value != "new" {
			t.Fatalf("CookieValue(SAPISID) = %q，应为 new", value)
		}
	})
}
