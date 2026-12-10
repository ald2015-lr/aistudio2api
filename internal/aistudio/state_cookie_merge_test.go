package aistudio

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// 认证文件写回（mergeStateCookies）对不带点条目的处理：WAA_BACKEND=go 下 Go 运行时把只有不带点条目的 Cookie 原地改存为
// .google.com 后，写回时丢掉没有导出的不带点旧条目；浏览器导出带着 host-only 条目时两条都留、按原位置替换，不多写盘

// stateCookieMergeNow 为本文件的固定时刻（整秒，过期按秒比较）
var stateCookieMergeNow = time.Unix(2_000_000_000, 0)

func stateCookieAt(name, value, domain, cookiePath string) StateCookie {
	return StateCookie{Name: name, Value: value, Domain: domain, Path: cookiePath, Expires: -1, Secure: true, SameSite: "None"}
}

// browserExportOrder 按 Worker.StorageCookies 的顺序（domain、name、path）排出浏览器导出：.google.com 排在 google.com 之前
func browserExportOrder(cookies []StateCookie) []StateCookie {
	sorted := append([]StateCookie(nil), cookies...)
	sort.SliceStable(sorted, func(left, right int) bool {
		if sorted[left].Domain != sorted[right].Domain {
			return sorted[left].Domain < sorted[right].Domain
		}
		if sorted[left].Name != sorted[right].Name {
			return sorted[left].Name < sorted[right].Name
		}
		return sorted[left].Path < sorted[right].Path
	})
	return sorted
}

// TestMergeStateCookiesNoDotEntries 写回时不带点旧条目的处理（表驱动，每行再合并一次结果不变）：
//   - go 运行时改存：没有导出的 google.com 旧条目在导出了同名同路径的 .google.com 时丢掉（域不分大小写），带点的追加在后；
//   - 浏览器导出 host-only 与域 Cookie 两条：两条都留、原位置替换，导出与磁盘相同时结果与输入完全相同（含顺序）；
//   - 名称、路径或域不同，带分区键，或反方向（带点的旧条目没导出、导出了不带点的）：照旧保留；
//   - 过期规则不变：没有导出、Expires>0 且早于此刻的丢掉，-1 与正好此刻的保留，导出了的照样替换
func TestMergeStateCookiesNoDotEntries(t *testing.T) {
	now := stateCookieMergeNow
	expiresAt := func(cookie StateCookie, at time.Time) StateCookie {
		cookie.Expires = float64(at.Unix())
		return cookie
	}
	partitioned := stateCookieAt("X", "part", "google.com", "/")
	partitioned.PartitionKey = "https://example.com"
	browserBoth := []StateCookie{
		stateCookieAt("NID", "n", ".google.com", "/"),
		stateCookieAt("X", "host", "google.com", "/"),
		stateCookieAt("Y", "y", ".google.com", "/"),
		stateCookieAt("X", "domain", ".google.com", "/"),
		stateCookieAt("Z", "z", "aistudio.google.com", "/"),
	}
	browserDomainFirst := []StateCookie{
		stateCookieAt("NID", "n", ".google.com", "/"),
		stateCookieAt("X", "domain", ".google.com", "/"),
		stateCookieAt("Y", "y", ".google.com", "/"),
		stateCookieAt("X", "host", "google.com", "/"),
		stateCookieAt("Z", "z", "aistudio.google.com", "/"),
	}
	cases := []struct {
		name     string
		previous []StateCookie
		fresh    []StateCookie
		want     []StateCookie
	}{
		{
			"go 运行时把不带点的改存为 .google.com：丢掉没导出的不带点旧条目，带点的追加在后",
			[]StateCookie{stateCookieAt("NID", "n", ".google.com", "/"), stateCookieAt("X", "old", "google.com", "/"), stateCookieAt("Y", "y", ".google.com", "/")},
			[]StateCookie{stateCookieAt("NID", "n", ".google.com", "/"), stateCookieAt("X", "new", ".google.com", "/"), stateCookieAt("Y", "y", ".google.com", "/")},
			[]StateCookie{stateCookieAt("NID", "n", ".google.com", "/"), stateCookieAt("Y", "y", ".google.com", "/"), stateCookieAt("X", "new", ".google.com", "/")},
		},
		{"浏览器导出两条（不带点在前），按浏览器导出顺序", browserBoth, browserExportOrder(browserBoth), browserBoth},
		{"浏览器导出两条（不带点在前），按磁盘顺序", browserBoth, browserBoth, browserBoth},
		{"浏览器导出两条（带点在前），按浏览器导出顺序", browserDomainFirst, browserExportOrder(browserDomainFirst), browserDomainFirst},
		{"浏览器导出两条（带点在前），按磁盘顺序", browserDomainFirst, browserDomainFirst, browserDomainFirst},
		{
			"浏览器导出两条、值都轮换：各自原位置替换",
			browserBoth,
			browserExportOrder([]StateCookie{
				stateCookieAt("NID", "n", ".google.com", "/"),
				stateCookieAt("X", "host2", "google.com", "/"),
				stateCookieAt("Y", "y", ".google.com", "/"),
				stateCookieAt("X", "domain2", ".google.com", "/"),
				stateCookieAt("Z", "z", "aistudio.google.com", "/"),
			}),
			[]StateCookie{
				stateCookieAt("NID", "n", ".google.com", "/"),
				stateCookieAt("X", "host2", "google.com", "/"),
				stateCookieAt("Y", "y", ".google.com", "/"),
				stateCookieAt("X", "domain2", ".google.com", "/"),
				stateCookieAt("Z", "z", "aistudio.google.com", "/"),
			},
		},
		{
			"浏览器里只有不带点的、服务器又建了带点的：导出两条，不带点的照样留",
			[]StateCookie{stateCookieAt("X", "host", "google.com", "/"), stateCookieAt("NID", "n", ".google.com", "/")},
			browserExportOrder([]StateCookie{stateCookieAt("X", "host", "google.com", "/"), stateCookieAt("NID", "n", ".google.com", "/"), stateCookieAt("X", "domain", ".google.com", "/")}),
			[]StateCookie{stateCookieAt("X", "host", "google.com", "/"), stateCookieAt("NID", "n", ".google.com", "/"), stateCookieAt("X", "domain", ".google.com", "/")},
		},
		{
			"不带点旧条目路径不同：保留",
			[]StateCookie{stateCookieAt("X", "old", "google.com", "/x")},
			[]StateCookie{stateCookieAt("X", "new", ".google.com", "/")},
			[]StateCookie{stateCookieAt("X", "old", "google.com", "/x"), stateCookieAt("X", "new", ".google.com", "/")},
		},
		{
			"不带点旧条目名称不同：保留",
			[]StateCookie{stateCookieAt("W", "old", "google.com", "/")},
			[]StateCookie{stateCookieAt("X", "new", ".google.com", "/")},
			[]StateCookie{stateCookieAt("W", "old", "google.com", "/"), stateCookieAt("X", "new", ".google.com", "/")},
		},
		{
			"域不同（host-only 的 aistudio.google.com 与 .google.com、google.com 与 .aistudio.google.com）：保留",
			[]StateCookie{stateCookieAt("X", "host", "aistudio.google.com", "/"), stateCookieAt("V", "old", "google.com", "/")},
			[]StateCookie{stateCookieAt("X", "new", ".google.com", "/"), stateCookieAt("V", "sub", ".aistudio.google.com", "/")},
			[]StateCookie{
				stateCookieAt("X", "host", "aistudio.google.com", "/"), stateCookieAt("V", "old", "google.com", "/"),
				stateCookieAt("X", "new", ".google.com", "/"), stateCookieAt("V", "sub", ".aistudio.google.com", "/"),
			},
		},
		{
			// 浏览器后端下 Go 通道（transport_http.go）把认证文件里只有不带点的条目改存为 .google.com 后，浏览器导出的仍是原来的
			// host-only 条目：Go 通道的新值要留在前面
			"反方向：带点的旧条目没导出、导出了不带点的，保留",
			[]StateCookie{stateCookieAt("X", "domain", ".google.com", "/"), stateCookieAt("NID", "n", ".google.com", "/")},
			[]StateCookie{stateCookieAt("NID", "n", ".google.com", "/"), stateCookieAt("X", "host", "google.com", "/")},
			[]StateCookie{stateCookieAt("X", "domain", ".google.com", "/"), stateCookieAt("NID", "n", ".google.com", "/"), stateCookieAt("X", "host", "google.com", "/")},
		},
		{
			"旧条目域为 GOOGLE.com、导出 .google.com：不分大小写，丢掉",
			[]StateCookie{stateCookieAt("X", "old", "GOOGLE.com", "/"), stateCookieAt("NID", "n", ".google.com", "/")},
			[]StateCookie{stateCookieAt("NID", "n", ".google.com", "/"), stateCookieAt("X", "new", ".google.com", "/")},
			[]StateCookie{stateCookieAt("NID", "n", ".google.com", "/"), stateCookieAt("X", "new", ".google.com", "/")},
		},
		{
			"旧条目 google.com、导出 .GOOGLE.COM：不分大小写，丢掉",
			[]StateCookie{stateCookieAt("X", "old", "google.com", "/")},
			[]StateCookie{stateCookieAt("X", "new", ".GOOGLE.COM", "/")},
			[]StateCookie{stateCookieAt("X", "new", ".GOOGLE.COM", "/")},
		},
		{
			"带分区键的不带点旧条目：保留",
			[]StateCookie{partitioned},
			[]StateCookie{stateCookieAt("X", "new", ".google.com", "/")},
			[]StateCookie{partitioned, stateCookieAt("X", "new", ".google.com", "/")},
		},
		{
			"过期规则不变",
			[]StateCookie{
				expiresAt(stateCookieAt("A", "gone", ".google.com", "/"), now.Add(-time.Second)),
				expiresAt(stateCookieAt("B", "gone", "google.com", "/"), now.Add(-time.Hour)),
				stateCookieAt("C", "session", "google.com", "/"),
				expiresAt(stateCookieAt("D", "edge", "google.com", "/"), now),
				expiresAt(stateCookieAt("E", "later", "google.com", "/"), now.Add(time.Hour)),
				expiresAt(stateCookieAt("X", "gone", "google.com", "/"), now.Add(-time.Hour)),
				expiresAt(stateCookieAt("F", "stale", ".google.com", "/"), now.Add(-time.Hour)),
			},
			[]StateCookie{stateCookieAt("X", "new", ".google.com", "/"), stateCookieAt("F", "fresh", ".google.com", "/")},
			[]StateCookie{
				stateCookieAt("C", "session", "google.com", "/"),
				expiresAt(stateCookieAt("D", "edge", "google.com", "/"), now),
				expiresAt(stateCookieAt("E", "later", "google.com", "/"), now.Add(time.Hour)),
				stateCookieAt("F", "fresh", ".google.com", "/"),
				stateCookieAt("X", "new", ".google.com", "/"),
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			previous := append([]StateCookie(nil), tc.previous...)
			got := mergeStateCookies(previous, tc.fresh, now)
			if !reflect.DeepEqual(previous, tc.previous) {
				t.Fatalf("不应改动传入的旧状态: %+v", previous)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("合并结果\n got %+v\nwant %+v", got, tc.want)
			}
			if again := mergeStateCookies(got, tc.fresh, now); !reflect.DeepEqual(again, got) {
				t.Fatalf("同一份导出再合并一次应不变\n got %+v\nwant %+v", again, got)
			}
		})
	}
}

// goRuntimeTestState 为 go 模式端到端测试的起始认证文件：登录签名 Cookie 与 NID 都是 .google.com，name 只存了不带点的
// google.com 条目（旧合并留下的，或 Chrome 导入的 host-only Cookie）
func goRuntimeTestState(name string) StorageState {
	state := testStorageState("OLD")
	state.Cookies = append(state.Cookies, stateCookieAt("NID", "n", ".google.com", "/"))
	for index := range state.Cookies {
		if state.Cookies[index].Name == name {
			state.Cookies[index].Domain, state.Cookies[index].Value = "google.com", "old"
			return state
		}
	}
	state.Cookies = append(state.Cookies, stateCookieAt(name, "old", "google.com", "/"))
	return state
}

// testPoolWithStorage 与 testPoolWithAccount 相同，只是账户的认证文件为 state
func testPoolWithStorage(t *testing.T, id string, state StorageState) *AccountPool {
	t.Helper()
	store := NewAccountStore(t.TempDir())
	pool := NewAccountPool(nil, 2)
	t.Cleanup(pool.WaitBackground)
	account, publish, err := store.Create(DefaultAccountConfig(id), state)
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.Add(account); err != nil {
		t.Fatal(err)
	}
	if err := publish.Release(); err != nil {
		t.Fatal(err)
	}
	return pool
}

// TestReplaceCookiesGoRuntimeNoDotRewrite WAA_BACKEND=go 端到端（synctest 假时钟）：认证文件里 name 只有不带点的 google.com 条目，
// Go 运行时（runtime_go.go：启动时从认证文件载入、自己保留一份，响应 Set-Cookie 原地合并）收到 Domain=google.com 或 Domain=.google.com
// 的轮换后把它改存为 .google.com，受保护请求之后按 service.go 的做法把运行时的 Cookie 经 ReplaceCookies 写回。每一步之后认证文件
// （ReloadStorageState，含暂存）里 name 只有一条 .google.com 的最新值、Cookie 总数不变，CookieValue、Cookie 头与签名都取到最新值：
// 第一次轮换写回、Go 通道合并不带点的头、运行时第二次轮换写回、写盘后 Worker 重启（运行时重新从认证文件载入）再轮换写回。
// 没有这条写回规则时会保留不带点的旧条目、把带点的追加在后，签名与 Cookie 头从第一次轮换起一直取到 old。
// SIDCC 是轮换 Cookie：第一次写回换了键（google.com 换成 .google.com）、立即写盘，之后只有轮换值变化，30 秒后由计时器写出
func TestReplaceCookiesGoRuntimeNoDotRewrite(t *testing.T) {
	cases := []struct {
		name   string
		cookie string
		domain string
	}{
		{"SAPISID 头里不带点", "SAPISID", "google.com"},
		{"SAPISID 头里带点", "SAPISID", ".google.com"},
		{"SIDCC 头里不带点", "SIDCC", "google.com"},
		{"SIDCC 头里带点", "SIDCC", ".google.com"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := goRuntimeTestState(tc.cookie)
				pool := testPoolWithStorage(t, "go-runtime@example.com", start)
				lease, err := pool.AcquireFor(context.Background(), AccountSelection{AccountID: "go-runtime@example.com"})
				if err != nil {
					t.Fatal(err)
				}
				defer lease.Release()
				path := lease.Account().StoragePath
				runtime, err := LoadStorageState(path)
				if err != nil {
					t.Fatal(err)
				}
				rotate := func(value string) {
					t.Helper()
					header := tc.cookie + "=" + value + "; Domain=" + tc.domain + "; Path=/; Secure; SameSite=None; Max-Age=3600"
					if err := runtime.MergeSetCookieHeaders([]string{header}, aiStudioOrigin+"/prompts/new_chat", time.Now()); err != nil {
						t.Fatal(err)
					}
					if err := lease.ReplaceCookies(append([]StateCookie(nil), runtime.Cookies...)); err != nil {
						t.Fatal(err)
					}
				}
				check := func(stage string, value string) StorageState {
					t.Helper()
					state, err := lease.ReloadStorageState()
					if err != nil {
						t.Fatal(err)
					}
					var entries []StateCookie
					for _, cookie := range state.Cookies {
						if cookie.Name == tc.cookie {
							entries = append(entries, cookie)
						}
					}
					if len(entries) != 1 || entries[0].Domain != ".google.com" || entries[0].Value != value || len(state.Cookies) != len(start.Cookies) {
						t.Fatalf("%s: %s 应只有一条 .google.com 的 %s、共 %d 条，得到 %+v", stage, tc.cookie, value, len(start.Cookies), state.Cookies)
					}
					if got, _ := state.CookieValue(tc.cookie, aiStudioOrigin+"/", time.Now()); got != value {
						t.Fatalf("%s: CookieValue(%s) = %q，应为 %q", stage, tc.cookie, got, value)
					}
					header, err := state.CookieHeader(aiStudioOrigin+"/", time.Now())
					if err != nil {
						t.Fatal(err)
					}
					var pairs []string
					for _, pair := range strings.Split(header, "; ") {
						if strings.HasPrefix(pair, tc.cookie+"=") {
							pairs = append(pairs, pair)
						}
					}
					if len(pairs) != 1 || pairs[0] != tc.cookie+"="+value {
						t.Fatalf("%s: Cookie 头里的 %s 应只有 %s，得到 %q", stage, tc.cookie, value, header)
					}
					// 签名只读三个登录签名 Cookie：与只留这一条最新值的状态签出来相同
					expected := []StateCookie{stateCookieAt(tc.cookie, value, ".google.com", "/")}
					for _, cookie := range state.Cookies {
						if cookie.Name != tc.cookie {
							expected = append(expected, cookie)
						}
					}
					timestamp := time.Now().Unix()
					signed, err := SignAuthorization(state.Cookies, aiStudioOrigin, timestamp)
					if err != nil {
						t.Fatal(err)
					}
					if want, _ := SignAuthorization(expected, aiStudioOrigin, timestamp); signed != want {
						t.Fatalf("%s: 签名应取到 %s 的最新值 %s", stage, tc.cookie, value)
					}
					return state
				}
				flush := func(stage string) {
					t.Helper()
					// 只有轮换 Cookie 变化的写回暂存 30 秒（Worker 冷启动前也会先写盘）；之后磁盘与读到的状态相同
					time.Sleep(rotatingCookieWriteInterval)
					synctest.Wait()
					state, err := lease.ReloadStorageState()
					if err != nil {
						t.Fatal(err)
					}
					disk, err := LoadStorageState(path)
					if err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(disk.Cookies, state.Cookies) {
						t.Fatalf("%s: 写盘后磁盘应与读到的状态相同\ndisk  %+v\nstate %+v", stage, disk.Cookies, state.Cookies)
					}
				}

				rotate("new")
				written := check("第一次轮换写回", "new")
				if last := written.Cookies[len(written.Cookies)-1]; last.Name != tc.cookie {
					t.Fatalf("带点的条目应追加在末尾（与浏览器里新建的域 Cookie 相同）: %+v", written.Cookies)
				}
				if disk := diskCookie(t, path, tc.cookie); disk != "new" {
					t.Fatalf("第一次写回换了键，应立即写盘，磁盘上 %s=%q", tc.cookie, disk)
				}
				if err := lease.MergeSetCookieHeaders([]string{tc.cookie + "=newer; Domain=google.com; Path=/; Secure; SameSite=None"}, aiStudioOrigin+"/", time.Now()); err != nil {
					t.Fatal(err)
				}
				check("Go 通道合并不带点的头", "newer")
				rotate("r2")
				check("运行时第二次轮换写回", "r2")
				flush("第二次轮换")
				runtime, err = LoadStorageState(path)
				if err != nil {
					t.Fatal(err)
				}
				rotate("r3")
				check("重新载入后轮换写回", "r3")
				flush("重新载入后轮换")
			})
		})
	}
}

// TestReplaceCookiesBrowserNoDotNoChurn 浏览器后端：认证文件里同名同路径的 google.com（installCookies 装成 host-only）与 .google.com
// 两条都在时，浏览器导出两条（按 domain 排序），ReplaceCookies 与 MergeBrowserCookies 反复写回都不改写认证文件（内容与修改时间不变），
// 读到的状态与原来完全相同（含顺序）；轮换 Cookie 与普通 Cookie、两种顺序都一样
func TestReplaceCookiesBrowserNoDotNoChurn(t *testing.T) {
	cases := []struct {
		name      string
		cookie    string
		hostFirst bool
	}{
		{"SIDCC 不带点在前", "SIDCC", true},
		{"SIDCC 带点在前", "SIDCC", false},
		{"X 不带点在前", "X", true},
		{"X 带点在前", "X", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := testStorageState("OLD")
			host, domain := stateCookieAt(tc.cookie, "host", "google.com", "/"), stateCookieAt(tc.cookie, "domain", ".google.com", "/")
			first, second := domain, host
			if tc.hostFirst {
				first, second = host, domain
			}
			// 两条之间与之后各有别的 Cookie：任何一条被挪到末尾都看得出来
			state.Cookies = append(state.Cookies, first, stateCookieAt("NID", "n", ".google.com", "/"), second, stateCookieAt("Z", "z", "aistudio.google.com", "/"))
			pool := testPoolWithStorage(t, "browser@example.com", state)
			lease, err := pool.AcquireFor(context.Background(), AccountSelection{AccountID: "browser@example.com"})
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Release()
			path := lease.Account().StoragePath
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			beforeInfo, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			export := browserExportOrder(state.Cookies)
			for round := range 3 {
				if err := lease.ReplaceCookies(append([]StateCookie(nil), export...)); err != nil {
					t.Fatal(err)
				}
				written, err := pool.MergeBrowserCookies("browser@example.com", pool.AuthGeneration("browser@example.com"), append([]StateCookie(nil), export...))
				if err != nil || written {
					t.Fatalf("第 %d 轮: 导出与磁盘相同时 MergeBrowserCookies 不应写: written=%t err=%v", round, written, err)
				}
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			afterInfo, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != string(before) || !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
				t.Fatalf("导出与磁盘相同时不应改写认证文件\nbefore %s\nafter  %s", before, after)
			}
			reloaded, err := lease.ReloadStorageState()
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(reloaded.Cookies, state.Cookies) {
				t.Fatalf("两条都应保留、顺序不变\n got %+v\nwant %+v", reloaded.Cookies, state.Cookies)
			}
		})
	}
}

// TestReplaceCookiesGoRuntimeReverseDirection WAA_BACKEND=go 下写回规则管不到的反方向（synctest 假时钟，记下现在的行为）：认证文件里
// name 只有不带点的 google.com 条目时，(1) Go 通道（lease.MergeSetCookieHeaders）先于运行时轮换，把认证文件里的条目改存为 .google.com，
// 运行时那一份仍是 google.com 旧值；(2) 同一 Worker 并发的受保护请求里，运行时改存之前取的导出晚于之后的导出写回。两种都是带点的条目
// 没有导出、导出了不带点的，写回两条都留、不带点的旧值追加在后：签名取到新值，Cookie 头里旧值排在第二。重启（写盘后运行时重新从认证
// 文件载入）之前，运行时那一份已有带点的条目时（(1) 要等运行时自己轮换，(2) 下一次写回就是）按写回规则丢掉旧条目、只剩一条；先重启时
// 运行时载入两条，之后的轮换都先找到 .google.com，旧条目一直留在后面（同旧合并留下的规范条目在前的重复条目，见 L6），直到服务器删除这个
// Cookie 或旧条目自己过期。头里写 Domain=google.com 与 Domain=.google.com 都一样
func TestReplaceCookiesGoRuntimeReverseDirection(t *testing.T) {
	type step struct {
		action  string // gc（Go 通道合并）、rt（运行时轮换并写回）、wb（运行时这一份写回）、stale（第一次轮换前的导出写回）、restart
		value   string
		entries []string // 之后认证文件里 name 的各条（domain=value，按保存顺序），Cookie 头里 name 的值依次相同，签名取第一条
	}
	scenarios := []struct {
		name  string
		steps []step
	}{
		{"Go 通道先轮换，运行时在重启前轮换：只剩一条", []step{
			{"gc", "g1", []string{".google.com=g1"}},
			{"wb", "", []string{".google.com=g1", "google.com=old"}},
			{"wb", "", []string{".google.com=g1", "google.com=old"}},
			{"rt", "r1", []string{".google.com=r1"}},
			{"restart", "", []string{".google.com=r1"}},
			{"rt", "r2", []string{".google.com=r2"}},
		}},
		{"Go 通道先轮换，运行时轮换前重启：旧值一直留在后面", []step{
			{"gc", "g1", []string{".google.com=g1"}},
			{"wb", "", []string{".google.com=g1", "google.com=old"}},
			{"restart", "", []string{".google.com=g1", "google.com=old"}},
			{"rt", "r1", []string{".google.com=r1", "google.com=old"}},
			{"gc", "g2", []string{".google.com=g2", "google.com=old"}},
			{"restart", "", []string{".google.com=g2", "google.com=old"}},
			{"rt", "r2", []string{".google.com=r2", "google.com=old"}},
		}},
		{"旧导出晚于新导出写回，下一次写回：只剩一条", []step{
			{"rt", "new", []string{".google.com=new"}},
			{"stale", "", []string{".google.com=new", "google.com=old"}},
			{"wb", "", []string{".google.com=new"}},
			{"restart", "", []string{".google.com=new"}},
			{"rt", "r2", []string{".google.com=r2"}},
		}},
		{"旧导出晚于新导出写回，之后先重启：旧值一直留在后面", []step{
			{"rt", "new", []string{".google.com=new"}},
			{"stale", "", []string{".google.com=new", "google.com=old"}},
			{"restart", "", []string{".google.com=new", "google.com=old"}},
			{"rt", "r2", []string{".google.com=r2", "google.com=old"}},
			{"restart", "", []string{".google.com=r2", "google.com=old"}},
			{"rt", "r3", []string{".google.com=r3", "google.com=old"}},
		}},
	}
	for _, cookieName := range []string{"SAPISID", "SIDCC"} {
		for _, headerDomain := range []string{"google.com", ".google.com"} {
			for _, scenario := range scenarios {
				t.Run(cookieName+" Domain="+headerDomain+" "+scenario.name, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						start := goRuntimeTestState(cookieName)
						pool := testPoolWithStorage(t, "go-reverse@example.com", start)
						lease, err := pool.AcquireFor(context.Background(), AccountSelection{AccountID: "go-reverse@example.com"})
						if err != nil {
							t.Fatal(err)
						}
						defer lease.Release()
						path := lease.Account().StoragePath
						runtime, err := LoadStorageState(path)
						if err != nil {
							t.Fatal(err)
						}
						staleExport := append([]StateCookie(nil), runtime.Cookies...)
						setCookie := func(value string) string {
							return cookieName + "=" + value + "; Domain=" + headerDomain + "; Path=/; Secure; SameSite=None; Max-Age=3600"
						}
						writeBack := func(cookies []StateCookie) {
							t.Helper()
							if err := lease.ReplaceCookies(append([]StateCookie(nil), cookies...)); err != nil {
								t.Fatal(err)
							}
						}
						for index, current := range scenario.steps {
							switch current.action {
							case "gc":
								if err := lease.MergeSetCookieHeaders([]string{setCookie(current.value)}, MakerSuiteRPCBase+"GenerateAccessToken", time.Now()); err != nil {
									t.Fatal(err)
								}
							case "rt":
								if err := runtime.MergeSetCookieHeaders([]string{setCookie(current.value)}, aiStudioOrigin+"/prompts/new_chat", time.Now()); err != nil {
									t.Fatal(err)
								}
								writeBack(runtime.Cookies)
							case "wb":
								writeBack(runtime.Cookies)
							case "stale":
								writeBack(staleExport)
							case "restart":
								// app/runtime.go 冷启动前先写盘，runtime_go.go 启动时从认证文件载入
								if err := pool.FlushDeferredStorage(lease.Account().ID); err != nil {
									t.Fatal(err)
								}
								if runtime, err = LoadStorageState(path); err != nil {
									t.Fatal(err)
								}
							}
							stage := fmt.Sprintf("第 %d 步 %s %s", index+1, current.action, current.value)
							state, err := lease.ReloadStorageState()
							if err != nil {
								t.Fatal(err)
							}
							var entries, values []string
							for _, cookie := range state.Cookies {
								if cookie.Name == cookieName {
									entries = append(entries, cookie.Domain+"="+cookie.Value)
									values = append(values, cookie.Value)
								}
							}
							if !reflect.DeepEqual(entries, current.entries) || len(state.Cookies) != len(start.Cookies)+len(current.entries)-1 {
								t.Fatalf("%s: %s 应为 %v、共 %d 条，得到 %+v", stage, cookieName, current.entries, len(start.Cookies)+len(current.entries)-1, state.Cookies)
							}
							if got, _ := state.CookieValue(cookieName, aiStudioOrigin+"/", time.Now()); got != values[0] {
								t.Fatalf("%s: CookieValue(%s) = %q，应为 %q", stage, cookieName, got, values[0])
							}
							for _, target := range []string{aiStudioOrigin + "/", MakerSuiteRPCBase + "GenerateAccessToken"} {
								header, err := state.CookieHeader(target, time.Now())
								if err != nil {
									t.Fatal(err)
								}
								var sent []string
								for _, pair := range strings.Split(header, "; ") {
									if value, ok := strings.CutPrefix(pair, cookieName+"="); ok {
										sent = append(sent, value)
									}
								}
								if !reflect.DeepEqual(sent, values) {
									t.Fatalf("%s: 发往 %s 的 Cookie 头里 %s 应依次为 %v，得到 %q", stage, target, cookieName, values, header)
								}
							}
							expected := []StateCookie{stateCookieAt(cookieName, values[0], ".google.com", "/")}
							for _, cookie := range state.Cookies {
								if cookie.Name != cookieName {
									expected = append(expected, cookie)
								}
							}
							timestamp := time.Now().Unix()
							signed, err := SignAuthorization(state.Cookies, aiStudioOrigin, timestamp)
							if err != nil {
								t.Fatal(err)
							}
							if want, _ := SignAuthorization(expected, aiStudioOrigin, timestamp); signed != want {
								t.Fatalf("%s: 签名应取到 %s 的 %s", stage, cookieName, values[0])
							}
						}
						if err := pool.FlushDeferredStorage(lease.Account().ID); err != nil {
							t.Fatal(err)
						}
						disk, err := LoadStorageState(path)
						if err != nil {
							t.Fatal(err)
						}
						state, err := lease.ReloadStorageState()
						if err != nil {
							t.Fatal(err)
						}
						if !reflect.DeepEqual(disk.Cookies, state.Cookies) {
							t.Fatalf("写盘后磁盘应与读到的状态相同\ndisk  %+v\nstate %+v", disk.Cookies, state.Cookies)
						}
					})
				})
			}
		}
	}
}
