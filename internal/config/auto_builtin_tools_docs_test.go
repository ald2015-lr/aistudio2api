package config

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode"
)

// 自动打开内置工具（AUTO_BUILTIN_TOOLS，docs/auto-tools.md 10.K）文档与代码一致的核对（只在测试里跑，不联网、不改文件）：README.md、README_en.md、
// .env.example 写明键名、三个取值与默认 early、升级后默认开启、读网页由 Google 访问链接、搜索额度的 429，不再出现“不额外多发”；docs/logging.md 登记
// L1–L10 与 app 层扣住说法的固定写法（与源码逐字一致）和 11 个请求标志；docs/anti-truncation.md 3.14.3 不再写“不自动给这类请求打开 Google 搜索”。
// 日志行取自各包源码里的原文（repoFile 见 anti_truncation_docs_test.go）

// autoToolsDocs 读两份 README 与 .env.example
func autoToolsDocs(t *testing.T) map[string]string {
	t.Helper()
	return map[string]string{
		"README.md":    repoFile(t, "README.md"),
		"README_en.md": repoFile(t, "README_en.md"),
		".env.example": repoFile(t, ".env.example"),
	}
}

// TestAutoBuiltinToolsDocs 核对两份 README 与 .env.example：键名与默认值（.env.example 一行 AUTO_BUILTIN_TOOLS=early，位置与 configKeys 的先后一致；
// README 配置表一行 | `AUTO_BUILTIN_TOOLS` | `early` |）、三个取值、升级后默认开启、读网页由 Google 访问链接、搜索额度的 429，没有“不额外多发”
func TestAutoBuiltinToolsDocs(t *testing.T) {
	values := Default().saveValues(nil)
	if values["AUTO_BUILTIN_TOOLS"] != AutoBuiltinToolsEarly || AutoBuiltinToolsOrDefault("") != AutoBuiltinToolsEarly {
		t.Fatalf("AUTO_BUILTIN_TOOLS 的默认值变了（%q），同步 README、.env.example 与这个测试", values["AUTO_BUILTIN_TOOLS"])
	}
	key := slices.Index(configKeys[:], "AUTO_BUILTIN_TOOLS")
	if key < 0 || key <= slices.Index(configKeys[:], "FULL_OUTPUT_WRAP") {
		t.Fatalf("configKeys 里 AUTO_BUILTIN_TOOLS 应排在 FULL_OUTPUT_WRAP 之后（%d）", key)
	}
	docs := autoToolsDocs(t)
	example := docs[".env.example"]
	matches := regexp.MustCompile(`(?m)^AUTO_BUILTIN_TOOLS=.*$`).FindAllStringIndex(example, -1)
	if len(matches) != 1 || example[matches[0][0]:matches[0][1]] != "AUTO_BUILTIN_TOOLS=early" {
		t.Errorf(".env.example 应只有一行 AUTO_BUILTIN_TOOLS=early：%v", matches)
	} else if wrap := strings.Index(example, "\nFULL_OUTPUT_WRAP="); wrap < 0 || matches[0][0] < wrap {
		t.Error(".env.example 里 AUTO_BUILTIN_TOOLS 应排在 FULL_OUTPUT_WRAP 之后（与 configKeys、保存 .env 的顺序相同）")
	}
	for _, name := range []string{"README.md", "README_en.md"} {
		if row := "| `AUTO_BUILTIN_TOOLS` | `early` |"; strings.Count(docs[name], row) != 1 {
			t.Errorf("%s 的配置表应只有一行以 %q 开头", name, row)
		}
	}
	// 每份文档都要写明的要点（中文两份、英文一份各自的写法）
	required := map[string][]string{
		"README.md": {
			"升级后默认开启", "读网页由 Google 访问链接", "由 Google 服务器去访问消息里的链接", "能认出是搜索额度的", "429",
			"每请求上限不变", "多发 1–2 次", "new-api 默认按搜索次数计费", "`google_search` 设为 0",
			// 带额度指标、不是搜索额度的 429 与工具无关（auto_tools.go 的 autoUpstreamError 返回 autoErrorUnrelated，不停用）
			"带额度指标、但不是搜索额度的 429（模型或项目的额度）与工具无关，照原规则冷却、换号，不停用自动工具",
			// want_url 也记提前开要读链接、请求里却有敏感链接的情形（L2，模型没调用任何工具）
			"`want_url` 也记最后一条消息要求读链接、但因请求里有带凭据或一次性参数的链接而没打开的",
		},
		".env.example": {
			"升级后默认开启", "读网页由 Google 服务器访问消息里的链接", "能认出是搜索额度的", "返回 429", "每请求上限不变", "多发 1-2 次",
		},
		"README_en.md": {
			"On by default after upgrading", "URL context lets Google fetch links", "Google's servers fetch the links",
			"recognized as the search quota", "429", "the per-request limit is unchanged", "1–2 more sends",
			"new-api bills per search by default", "`google_search` tool price",
			"a 429 with quota metrics that are not the search quota (a model or project quota) has nothing to do with the tools and is handled by the existing rules (cool-down, switching accounts) without disabling them",
			"`want_url` also records a link the last message asked to read that stayed off because the request has a link carrying credentials or one-time parameters",
		},
	}
	for name, fragments := range required {
		text := docs[name]
		if !strings.Contains(text, "AUTO_BUILTIN_TOOLS") {
			t.Errorf("%s 没有写键名 AUTO_BUILTIN_TOOLS", name)
		}
		for _, fragment := range fragments {
			if !strings.Contains(text, fragment) {
				t.Errorf("%s 没有写明 %q", name, fragment)
			}
		}
		// 第一轮复查第 16 条：兜底会让先思考再调工具的请求多发 1–2 次，文档不能再写“不额外多发”
		for _, wrong := range []string{"不额外多发", "no extra send"} {
			if strings.Contains(text, wrong) {
				t.Errorf("%s 不应写 %q", name, wrong)
			}
		}
	}
	// .env.example 的默认值说明与默认值一致
	if !strings.Contains(example, "# 自动打开内置工具（默认 early，升级后默认开启") {
		t.Error(".env.example 的说明应以“自动打开内置工具（默认 early，升级后默认开启”开头")
	}
	// 第二轮复查：README 的“代价”一条不再把所有认不出的 429 都说成本请求停用
	for _, name := range []string{"README.md", "README_en.md"} {
		for _, wrong := range []string{"认不出的照原规则让账号进入冷却并换号（本请求之后不再自动打开）", "by the existing rules (and the rest of the request gets no auto-enabled tools)"} {
			if strings.Contains(docs[name], wrong) {
				t.Errorf("%s 不应写 %q（带额度指标的模型额度 429 不停用自动工具）", name, wrong)
			}
		}
	}
}

// TestAutoBuiltinToolsSearchQuotaDocs 核对搜索额度 429 的前提（第二轮复查）：auto_tools.go 的 autoUpstreamError 只在这次发送带自动打开的 google_search 时
// 把 searchQuotaError 算成情形二（去掉自动工具同账号重发、不冷却），只自动打开了 url_context 或 code_execution 时按分不清原因处理（冷却、换号、L10、
// auto_off）。两份 README、.env.example、docs/logging.md 的 L7 与 L10、docs/development.md 的退路一条都要写明这个前提
func TestAutoBuiltinToolsSearchQuotaDocs(t *testing.T) {
	source := repoFile(t, "internal/aistudio/auto_tools.go")
	if !regexp.MustCompile(`if searchQuotaError\(err\) \{\s*if slices\.Contains\(sent, autoToolSearch\) \{\s*return autoErrorSearchQuota, status\s*\}\s*return autoErrorUnclear, status`).MatchString(source) {
		t.Fatal("aistudio/auto_tools.go 的 autoUpstreamError 不再只在带 google_search 时把搜索额度 429 算情形二（同步 README、.env.example、docs/logging.md、docs/development.md 与这个测试）")
	}
	tableRow := func(doc, label string) string {
		t.Helper()
		start := strings.Index(doc, "\n| "+label+" | ")
		if start < 0 {
			t.Fatalf("docs/logging.md 找不到 %s 一行", label)
		}
		row := doc[start+1:]
		return row[:strings.Index(row, "\n")]
	}
	logging := repoFile(t, "docs/logging.md")
	for _, check := range []struct{ name, text, want string }{
		{"README.md", repoFile(t, "README.md"), "能认出是搜索额度的（额度指标含 search 或 grounding，或错误说明含 grounding）、而且这次发送带自动打开的 `google_search` 时，去掉自动工具在同账号重发一次、不让账号冷却"},
		{"README.md", repoFile(t, "README.md"), "只自动打开了读网页或代码执行时遇到这类 429，按认不出的处理"},
		{"README_en.md", repoFile(t, "README_en.md"), "when the send carried an auto-enabled `google_search`, is resent once on the same account without the auto-enabled tools and does not cool the account down"},
		{"README_en.md", repoFile(t, "README_en.md"), "such a 429 on a send that auto-enabled only URL context or code execution is handled as unrecognized"},
		{".env.example", repoFile(t, ".env.example"), "能认出是搜索额度的（这次带自动打开的搜索时）去掉自动工具"},
		{".env.example", repoFile(t, ".env.example"), "认不出的（含只自动打开了读网页或代码执行时的搜索额度 429）照原规则让账号进入冷却并换号"},
		{"docs/logging.md 的 L7", tableRow(logging, "L7"), "或这次发送带 `google_search` 时遇到能认出是搜索额度的 429"},
		{"docs/logging.md 的 L10", tableRow(logging, "L10"), "这次发送没带 `google_search` 时的搜索额度 429"},
		{"docs/development.md", repoFile(t, "docs/development.md"), "`autoUpstreamError` 只在这次发送带自动 `google_search` 时把它算情形二，否则按分不清原因处理"},
	} {
		if !strings.Contains(check.text, check.want) {
			t.Errorf("%s 没有写明搜索额度 429 的前提 %q", check.name, check.want)
		}
	}
}

// TestAutoToolsDesignStatus 核对 docs/auto-tools.md 开头的状态行：写明已实现与三个后端提交号，并登记第 2 段对外文案相对 0.6、2.4–2.6 原文的出入
// （第二轮复查：原文的扣住思考举例与“代价”一条与代码不符，照原文读的人会得到与 README 相反的结论）
func TestAutoToolsDesignStatus(t *testing.T) {
	doc := repoFile(t, "docs/auto-tools.md")
	start := strings.Index(doc, "\n> 状态：")
	if start < 0 {
		t.Fatal("docs/auto-tools.md 开头没有状态行")
	}
	status := doc[start+1:]
	status = status[:strings.Index(status, "\n")]
	for _, want := range []string{
		"> 状态：**已实现**", "第 1a 段 `30b45a3`", "第 1b 段 `8e2cc24`", "第 1c 段 `1df54d4`",
		"第 2 段的对外文案按代码写，以 README、`.env.example` 与管理页为准，与 0.6 第 5 条、2.4–2.6 原文有两处出入",
		"（单独的“查”“最新”“链接”不命中）",
		"能认出的搜索额度 429 只在这次发送带自动打开的 `google_search` 时去掉自动工具同账号重发一次、不冷却",
		"只自动打开了读网页或代码执行时按认不出的处理",
		"带额度指标的模型或项目额度 429 与工具无关、不停用",
	} {
		if !strings.Contains(status, want) {
			t.Errorf("docs/auto-tools.md 的状态行没有写 %q", want)
		}
	}
}

// TestAutoToolsDevelopmentQuickRun 核对 docs/development.md 自动打开内置工具一节“跑法”给的 internal/app 快速命令：它的 -run 正则要选中关闭金样两个文件
// 里的全部测试函数（关闭金样、显式 off、区分度、客户端声明过工具时 early 与 off 相同）与集群关闭金样（第二轮复查：原先的 ^…$ 精确匹配漏了三个）
func TestAutoToolsDevelopmentQuickRun(t *testing.T) {
	doc := repoFile(t, "docs/development.md")
	match := regexp.MustCompile("internal/app 较慢，可先跑 `go test -run '([^']+)' ./internal/app`").FindStringSubmatch(doc)
	if match == nil {
		t.Fatal("docs/development.md 的自动打开内置工具一节没有 internal/app 的快速命令")
	}
	pattern, err := regexp.Compile(match[1])
	if err != nil {
		t.Fatalf("docs/development.md 快速命令的 -run 正则 %q 无效：%v", match[1], err)
	}
	declaration := regexp.MustCompile(`(?m)^func (Test\w+)\(t \*testing\.T\)`)
	var names []string
	for _, path := range []string{"internal/app/auto_tools_off_golden_test.go", "internal/app/auto_tools_off_golden_sensitivity_test.go"} {
		for _, found := range declaration.FindAllStringSubmatch(repoFile(t, path), -1) {
			names = append(names, found[1])
		}
	}
	if len(names) < 5 {
		t.Fatalf("关闭金样两个文件里只找到 %d 个测试函数：%v", len(names), names)
	}
	if !strings.Contains(repoFile(t, "internal/app/cluster_off_golden_test.go"), "\nfunc TestClusterOffGolden(t *testing.T) {") {
		t.Fatal("internal/app/cluster_off_golden_test.go 里没有 TestClusterOffGolden（同步 docs/development.md 与这个测试）")
	}
	for _, name := range append(names, "TestClusterOffGolden") {
		if !pattern.MatchString(name) {
			t.Errorf("docs/development.md 快速命令的 -run %q 没有选中 %s", match[1], name)
		}
	}
}

// markdownSection 返回 text 里以 heading 为标题的一节（从标题行到下一个任意级别的标题之前）
func markdownSection(t *testing.T, text, heading string) string {
	t.Helper()
	start := strings.Index(text, "\n"+heading+"\n")
	if start < 0 {
		t.Fatalf("找不到标题 %q", heading)
	}
	section := text[start+1:]
	if next := regexp.MustCompile(`\n#{1,6} `).FindStringIndex(section); next != nil {
		section = section[:next[0]+1]
	}
	return section
}

// TestAutoBuiltinToolsModesDocumented 在这项配置自己的范围里核对三个取值（全文找 off、fallback、early 不起作用：这三个词在其他配置的说明里本来就有）：
// 两份 README 的“自动打开内置工具”小节的取值表恰好各有 early（默认）、fallback、off 一行，配置表 AUTO_BUILTIN_TOOLS 一行的说明写到三个取值；
// .env.example 的这一段（从“# 自动打开内置工具（默认 early”到 AUTO_BUILTIN_TOOLS=early）恰好各有一行三个取值的说明
func TestAutoBuiltinToolsModesDocumented(t *testing.T) {
	for _, readme := range []struct {
		path, heading string
		rows          []string
		modes         []string
	}{
		{"README.md", "#### 自动打开内置工具（搜索 / 读网页 / 代码执行）",
			[]string{"| `early`（默认） | 提前开 + 失败兜底：", "| `fallback` | 失败后才开：", "| `off` | 关闭，"},
			[]string{"`early` 提前开 + 失败兜底", "`fallback` 失败后才开", "`off` 关闭"}},
		{"README_en.md", "#### Auto-enabled built-in tools (Search / URL context / Code execution)",
			[]string{"| `early` (default) | Early + fallback:", "| `fallback` | Only after a failed call:", "| `off` | Off:"},
			[]string{"`early` is early + fallback", "`fallback` enables a tool only after a failed call", "`off` turns it off"}},
	} {
		text := repoFile(t, readme.path)
		section := markdownSection(t, text, readme.heading)
		for _, row := range readme.rows {
			if count := strings.Count(section, "\n"+row); count != 1 {
				t.Errorf("%s 的“自动打开内置工具”小节应恰好有一行以 %q 开头（%d 行）", readme.path, row, count)
			}
		}
		const prefix = "| `AUTO_BUILTIN_TOOLS` | `early` |"
		start := strings.Index(text, "\n"+prefix)
		if start < 0 {
			t.Errorf("%s 的配置表没有 AUTO_BUILTIN_TOOLS 一行", readme.path)
			continue
		}
		row := text[start+1+len(prefix):]
		row = row[:strings.Index(row, "\n")]
		for _, mode := range readme.modes {
			if !strings.Contains(row, mode) {
				t.Errorf("%s 配置表的 AUTO_BUILTIN_TOOLS 一行没有写明 %q", readme.path, mode)
			}
		}
	}
	example := repoFile(t, ".env.example")
	const head = "# 自动打开内置工具（默认 early"
	start := strings.Index(example, head)
	end := strings.Index(example, "\nAUTO_BUILTIN_TOOLS=early\n")
	if start < 0 || end < start {
		t.Fatalf(".env.example 找不到从 %q 到 AUTO_BUILTIN_TOOLS=early 的一段", head)
	}
	segment := example[start:end]
	for _, line := range []string{"#   early     提前开 + 失败兜底：", "#   fallback  失败后才开：", "#   off       关闭，"} {
		if count := strings.Count(segment, "\n"+line); count != 1 {
			t.Errorf(".env.example 的 AUTO_BUILTIN_TOOLS 一段应恰好有一行以 %q 开头（%d 行）", line, count)
		}
	}
}

// TestDiagTruncationScriptMatchesDoc 核对 docs/anti-truncation.md 7.1 节整段复制运行的 Python 与 tools/diag_truncation.sh 包装的 Python 逐字相同
// （脚本开头注释写明它就是 7.1 的只读命令；两边分叉时，照文档复制运行的人与跑脚本的人会从同一份账本算出不同的数）
func TestDiagTruncationScriptMatchesDoc(t *testing.T) {
	heredoc := func(path, opener string) string {
		t.Helper()
		text := repoFile(t, path)
		start := strings.Index(text, "\n"+opener+"\n")
		if start < 0 {
			t.Fatalf("%s 里找不到 %q", path, opener)
		}
		body := text[start+len(opener)+2:]
		end := strings.Index(body, "\nPY\n")
		if end < 0 {
			t.Fatalf("%s 里 %q 之后没有结束的 PY", path, opener)
		}
		return body[:end+1]
	}
	doc := heredoc("docs/anti-truncation.md", "HOURS=72 python3 -I - <<'PY'")
	script := heredoc("tools/diag_truncation.sh", "exec python3 -I - <<'PY'")
	// 7.1 只看 long-/full- 的写法是用 sed 在这一行之后插一行过滤：它必须逐字不动、在脚本里只出现一次（两份副本一起改了这一行时，逐字比对
	// 发现不了，sed 却会匹配不到或插两次）
	const anchor = `rows = [r for r in rows if not any(k in (r["model"] or "").lower() for k in NON_TEXT)]`
	count := 0
	for _, line := range strings.Split(script, "\n") {
		if line == anchor {
			count++
		}
	}
	if count != 1 {
		t.Errorf("tools/diag_truncation.sh 里与 sed 锚点逐字相同的行有 %d 行，期望恰好 1 行：%s", count, anchor)
	}
	if doc == script {
		return
	}
	docLines, scriptLines := strings.Split(doc, "\n"), strings.Split(script, "\n")
	for index := 0; index < len(docLines) || index < len(scriptLines); index++ {
		var left, right string
		if index < len(docLines) {
			left = docLines[index]
		}
		if index < len(scriptLines) {
			right = scriptLines[index]
		}
		if left != right {
			t.Fatalf("docs/anti-truncation.md 7.1 的 Python 与 tools/diag_truncation.sh 不一致（第 %d 行，文档 %d 行、脚本 %d 行）：\n文档：%s\n脚本：%s",
				index+1, len(docLines), len(scriptLines), left, right)
		}
	}
}

// githubAnchor 按 GitHub 生成标题锚点的规则算出锚点：转小写，去掉字母、数字、空格、连字符与下划线以外的字符，空格换成连字符
func githubAnchor(heading string) string {
	var builder strings.Builder
	for _, r := range strings.ToLower(heading) {
		switch {
		case r == ' ':
			builder.WriteRune('-')
		case r == '-' || r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r):
			builder.WriteRune(r)
		}
	}
	return builder.String()
}

// TestAutoBuiltinToolsReadmeLinks 核对两份 README 的“自动打开内置工具”小节：标题在模型后缀表之后、“自动续写与抗截断”之前，配置表、-online 一行与
// 故障排除里指向它的链接锚点与标题一致；-online 一行写明 AUTO_BUILTIN_TOOLS 也会自动打开
func TestAutoBuiltinToolsReadmeLinks(t *testing.T) {
	for _, readme := range []struct{ path, heading, next, online string }{
		{"README.md", "自动打开内置工具（搜索 / 读网页 / 代码执行）", "#### 自动续写与抗截断（long- / full-）", "| `-online` | 开启 Google 搜索（模型支持时）。`AUTO_BUILTIN_TOOLS` 默认在提示明确要求联网时也会自动打开"},
		{"README_en.md", "Auto-enabled built-in tools (Search / URL context / Code execution)", "#### Automatic continuation and anti-truncation (long- / full-)",
			"| `-online` | Enables Google Search when the model supports it. By default `AUTO_BUILTIN_TOOLS` also enables it automatically"},
	} {
		text := repoFile(t, readme.path)
		heading := strings.Index(text, "\n#### "+readme.heading+"\n")
		next := strings.Index(text, "\n"+readme.next+"\n")
		online := strings.Index(text, readme.online)
		if heading < 0 || next < heading || online < 0 || online > heading {
			t.Errorf("%s：小节标题应在 -online 一行之后、%q 之前（标题 %d、下一节 %d、-online %d）", readme.path, readme.next, heading, next, online)
			continue
		}
		link := "](#" + githubAnchor(readme.heading) + ")"
		// -online 一行、新小节之外的配置表一行与故障排除一段都链到小节
		if count := strings.Count(text, link); count < 3 {
			t.Errorf("%s 里指向 %q 的链接只有 %d 处（-online 一行、配置表、故障排除各一处）", readme.path, link, count)
		}
		for _, match := range regexp.MustCompile(`\]\(#([^)]*built-in-tools[^)]*|自动打开内置工具[^)]*)\)`).FindAllStringSubmatch(text, -1) {
			if "#"+match[1] != "#"+githubAnchor(readme.heading) {
				t.Errorf("%s 的链接 #%s 与小节标题的锚点 #%s 不一致", readme.path, match[1], githubAnchor(readme.heading))
			}
		}
	}
	// 诊断脚本输出的那一行与 README、docs/logging.md 引用的写法一致（%d 依次为 N、M、K、K、J、E）
	script := repoFile(t, "tools/diag_truncation.sh")
	format := regexp.MustCompile(`"  (自动打开内置工具：提前打开 %d[^"]*)"`).FindStringSubmatch(script)
	if format == nil {
		t.Fatal("tools/diag_truncation.sh 没有“自动打开内置工具：提前打开 …”一行")
	}
	line := format[1]
	for _, letter := range []string{"N", "M", "K", "K", "J", "E"} {
		line = strings.Replace(line, "%d", letter, 1)
	}
	if line != "自动打开内置工具：提前打开 N（其中用上 M），兜底打开 K（即兜底额外发送 K 次），想调没打开 J，因上游报错停用 E" {
		t.Fatalf("诊断脚本的统计行变了：%q（同步 README、docs/logging.md 与这个测试）", line)
	}
	for _, path := range []string{"README.md", "README_en.md", "docs/logging.md"} {
		if !strings.Contains(repoFile(t, path), line) {
			t.Errorf("%s 没有写诊断脚本的统计行 %q", path, line)
		}
	}
}

// autoToolsLogLines 为 docs/logging.md 登记的自动打开内置工具日志行里的原文片段与写出它的源文件（相对 internal/）。prefixed 为真时片段在 L1–L10 的固定前缀
// “自动打开内置工具 | ”之后紧接着出现（源码里前缀是常量 autoToolsLogPrefix，文档里要写成前缀加片段）；为假时片段在文档里出现即可。格式串里的 %s
// 在文档里写成 <DURATION>
var autoToolsLogLines = []struct {
	fragment, source string
	prefixed         bool
}{
	// L1–L10（docs/auto-tools.md 7.2）
	{"提前打开 ", "aistudio/auto_tools.go", true},
	{"客户端没声明工具（AUTO_BUILTIN_TOOLS=early）", "aistudio/auto_tools.go", false},
	{"不提前打开 ", "aistudio/auto_tools.go", true},
	{"客户端还没收到内容，模型去调没开的 ", "aistudio/auto_tools.go", true},
	{"：同账号打开它重新生成 | 第 ", "aistudio/auto_tools.go", false},
	{"模型去调 ", "aistudio/auto_tools.go", true},
	{"，按原有规则处理 | 迹象=", "aistudio/auto_tools.go", false},
	{"思考先扣住，等正文开始或本次生成结束再交出（模型若去调没开的内置工具，可同账号打开它重新生成） | 首个上游事件=", "aistudio/auto_tools.go", true},
	{"思考已扣住 ", "aistudio/auto_tools.go", true},
	{"，先交出；这次生成之后不再因模型调内置工具而重新生成", "aistudio/auto_tools.go", false},
	{"上游拒绝了带自动工具的请求（", "aistudio/auto_tools.go", true},
	{"HTTP 400", "aistudio/generate.go", false},
	{"搜索额度 HTTP 429", "aistudio/generate.go", false},
	{" 原样重发", "aistudio/auto_tools.go", false},
	{"，按原规则返回错误", "aistudio/auto_tools.go", false},
	{"，不在本账号马上重发，交给生成服务再试（不冷却账号，之后的尝试不带自动工具）", "aistudio/auto_tools.go", false},
	{"去掉自动工具后上游接受：", "aistudio/auto_tools.go", true},
	{"暂不自动打开内置工具（至 ", "aistudio/auto_tools.go", false},
	{"自动打开内置工具设置已更新并立即生效 | AUTO_BUILTIN_TOOLS=", "app/auto_tools.go", false},
	{"提前开 + 失败兜底", "app/auto_tools.go", false},
	{"失败后才开", "app/auto_tools.go", false},
	{"带自动工具的发送遇到 ", "aistudio/auto_tools.go", true},
	{"首事件超时", "aistudio/auto_tools.go", false},
	{"（分不清是否由自动工具引起）：照原规则处理，本请求之后不再自动打开内置工具", "aistudio/auto_tools.go", false},
	// L2、L4 的原因、L1 的依据、L3 的迹象与输入
	{"联网/搜索类词语", "aistudio/auto_tools.go", false},
	{"时效信息类词语", "aistudio/auto_tools.go", false},
	{"网页链接", "aistudio/auto_tools.go", false},
	{"运行代码/计算类词语", "aistudio/auto_tools.go", false},
	{"不是纯文本请求", "aistudio/auto_tools.go", false},
	{"历史里有函数调用或函数结果", "aistudio/auto_tools.go", false},
	{"请求里有带凭据或一次性参数的链接", "aistudio/auto_tools.go", false},
	{"抗截断关闭的 long- 只做失败兜底", "aistudio/auto_tools.go", false},
	{"编码前校验不通过，已去掉自动工具", "aistudio/auto_tools.go", false},
	{"这次的模型不支持兜底打开过的 ", "aistudio/auto_tools.go", false},
	{"上暂不自动打开（上游拒绝过，至 ", "aistudio/auto_tools.go", false},
	{"模型目录没有 ", "aistudio/auto_tools.go", false},
	{"客户端已收到内容（不改工具，救援轮的工具与第一轮逐字节相同）", "aistudio/auto_tools.go", false},
	{"流式请求没有查资料类字眼，思考未扣住", "aistudio/auto_tools.go", false},
	{"思考已扣住满 ", "aistudio/auto_tools.go", false},
	{"本请求已打开过 ", "aistudio/auto_tools.go", false},
	{"请求已结束", "aistudio/auto_tools.go", false},
	{"续写循环没有交回第一轮", "aistudio/auto_tools.go", false},
	{"本请求已重发过一次", "aistudio/auto_tools.go", false},
	{"幽灵函数调用 ", "aistudio/auto_tools.go", false},
	{"代码执行片段", "aistudio/auto_tools.go", false},
	{"包裹轮里的调用 ", "aistudio/auto_tools.go", false},
	{"，结束说明里的调用 ", "aistudio/auto_tools.go", false},
	{"已打开 ", "aistudio/generate.go", false},
	{"已去掉工具包裹（改用结束标记）", "aistudio/generate.go", false},
	{"已换随机后缀", "aistudio/generate.go", false},
	{"已去掉自动工具", "aistudio/generate.go", false},
	{"去掉自动工具重发", "aistudio/auto_tools.go", false},
	// app 层扣住期间的说法与期限错误（第 1b 段）
	{"自动打开内置工具：思考先扣住，等正文开始或本次生成结束再交出", "app/auto_tools.go", false},
	{"自动打开内置工具：扣住的上游事件已交出", "app/auto_tools.go", false},
	{"本服务扣住期间空闲期限 %s 到期（自动打开内置工具扣住思考，上游没有动静）", "app/generate_context.go", false},
	{"本服务总时长上限 %s 到期（自动打开内置工具扣住思考）", "app/generate_context.go", false},
	// 第 13 节合并后整体复查第 4 条：上游拒绝了带自动工具的请求、本账号不能马上去掉工具重发时生成服务写的换号再试
	{"自动打开内置工具：上游拒绝了带自动工具的请求，本账号不能马上去掉工具重发（", "app/runtime.go", false},
	{"再试，之后的尝试不带自动工具 | 第 ", "app/runtime.go", false},
}

// TestAutoBuiltinToolsLogLinesDocumented 核对 docs/logging.md 登记的自动打开内置工具日志行与代码逐字一致：L1–L10 的固定前缀是源码里的常量，每个片段在
// 写出它的源文件与文档里都出现（带前缀的在文档里写成前缀加片段）；“自动打开内置工具”一节写 L1–L10 十行
func TestAutoBuiltinToolsLogLinesDocumented(t *testing.T) {
	const prefix = "自动打开内置工具 | "
	if !strings.Contains(repoFile(t, "internal/aistudio/auto_tools.go"), `autoToolsLogPrefix = "`+prefix+`"`) {
		t.Fatalf("aistudio/auto_tools.go 的固定前缀不是 %q（同步 docs/logging.md 与这个测试）", prefix)
	}
	doc := strings.ReplaceAll(repoFile(t, "docs/logging.md"), `\|`, "|")
	sources := map[string]string{}
	for _, line := range autoToolsLogLines {
		source, ok := sources[line.source]
		if !ok {
			source = repoFile(t, "internal/"+line.source)
			sources[line.source] = source
		}
		if !strings.Contains(source, line.fragment) {
			t.Errorf("%s 里没有 %q（代码改了措辞，同步 docs/logging.md 与这张表）", line.source, line.fragment)
		}
		fragment := strings.ReplaceAll(line.fragment, "%s", "<DURATION>")
		if line.prefixed {
			fragment = prefix + fragment
		}
		if !strings.Contains(doc, fragment) {
			t.Errorf("docs/logging.md 没有登记 %q（来自 %s）", fragment, line.source)
		}
	}
	start := strings.Index(doc, "\n### 自动打开内置工具\n")
	if start < 0 {
		t.Fatal("docs/logging.md 没有“自动打开内置工具”一节")
	}
	if previous := strings.Index(doc, "\n### 自动续写与抗截断（long- / full-）\n"); previous < 0 || previous > start {
		t.Error("docs/logging.md 的“自动打开内置工具”一节应在“自动续写与抗截断”之后")
	}
	section := doc[start:]
	if end := strings.Index(section[1:], "\n### "); end >= 0 {
		section = section[:end+1]
	}
	for number := 1; number <= 10; number++ {
		if row := fmt.Sprintf("| L%d | `", number); strings.Count(section, row) != 1 {
			t.Errorf("“自动打开内置工具”一节应有一行 %q", row)
		}
	}
	// L9 由 app/hot_config.go 写在运行日志（来源 service），前缀与 L1–L8、L10 不同；拒绝记忆期内出现兜底信号时写的是 L4（auto_tools_watch.go 的 blocker）
	for _, want := range []string{
		"L1–L8、L10 写在请求时间线",
		"L9 是保存设置、这一项有变化时写在运行日志（来源 `service`）的一行，以 `自动打开内置工具设置已更新并立即生效 | ` 开头，不进请求时间线",
		"记忆期内的请求：提前开的词表命中时写 L2；出现兜底信号时写 L4 并补 `want_*`",
	} {
		if !strings.Contains(section, want) {
			t.Errorf("“自动打开内置工具”一节没有写 %q", want)
		}
	}
	if strings.Contains(section, "这些行都以固定前缀") {
		t.Error("“自动打开内置工具”一节不应写“这些行都以固定前缀”（L9 的前缀不同）")
	}
}

// TestAutoBuiltinToolsFlagsDocumented 核对 docs/logging.md 的 req_flags 一行按 requestFlagOrder 的顺序登记自动打开内置工具在末尾追加的 11 个标志，
// 以及它们前面按客户端的请求算出的标志（取自 aistudio/request_flags.go 的原文）
func TestAutoBuiltinToolsFlagsDocumented(t *testing.T) {
	source := repoFile(t, "internal/aistudio/request_flags.go")
	declaration := regexp.MustCompile(`(?s)var requestFlagOrder = \[\]string\{(.*?)\}`).FindStringSubmatch(source)
	if declaration == nil {
		t.Fatal("aistudio/request_flags.go 里找不到 requestFlagOrder")
	}
	var order []string
	for _, match := range regexp.MustCompile(`"(\w+)"`).FindAllStringSubmatch(declaration[1], -1) {
		order = append(order, match[1])
	}
	want := []string{"auto_search", "auto_url", "auto_code", "regen_search", "regen_url", "regen_code", "want_search", "want_url", "want_code",
		"auto_used", "auto_off"}
	if len(order) < len(want) || !slices.Equal(order[len(order)-len(want):], want) || slices.Index(order, "tool_history") != len(order)-len(want)-1 {
		t.Fatalf("requestFlagOrder 末尾应是 tool_history 之后的 11 个自动工具标志：%v", order)
	}
	doc := repoFile(t, "docs/logging.md")
	start := strings.Index(doc, "| `req_flags` | 请求形态标志")
	if start < 0 {
		t.Fatal("docs/logging.md 没有 req_flags 一行")
	}
	row := doc[start : start+strings.Index(doc[start:], "\n")]
	for _, flags := range [][]string{order[:len(order)-len(want)], want} {
		listed := "`" + strings.Join(flags, "`、`") + "`"
		if !strings.Contains(row, "按 "+listed+" 的顺序") {
			t.Errorf("docs/logging.md 的 req_flags 一行应写“按 %s 的顺序”", listed)
		}
	}
	if !strings.Contains(row, "`no_tools`、`google`、`ask_search`、`ask_url` 仍按客户端的请求算") {
		t.Error("docs/logging.md 的 req_flags 一行应写明 no_tools 等仍按客户端的请求算")
	}
}

// TestAutoBuiltinToolsAntiTruncationDoc 核对 docs/anti-truncation.md：3.14.3 不再写“不自动给这类请求打开 Google 搜索”（所有者 12-14 改为要做），改为指向
// docs/auto-tools.md；3.14.4 与第 5 节安全必测第 7 条补自动工具
func TestAutoBuiltinToolsAntiTruncationDoc(t *testing.T) {
	doc := repoFile(t, "docs/anti-truncation.md")
	section := func(head, next string) string {
		t.Helper()
		start := strings.Index(doc, head)
		end := strings.Index(doc[start+1:], next)
		if start < 0 || end < 0 {
			t.Fatalf("docs/anti-truncation.md 找不到 %q 到 %q 的一节", head, next)
		}
		return doc[start : start+1+end]
	}
	if strings.Contains(doc, "不自动给这类请求打开 Google 搜索") {
		t.Error("docs/anti-truncation.md 仍写“不自动给这类请求打开 Google 搜索”，所有者 12-14 已改为要做（docs/auto-tools.md）")
	}
	for _, check := range []struct{ head, next, want string }{
		{"#### 3.14.3", "#### 3.14.4", "[auto-tools.md](auto-tools.md)"},
		{"#### 3.14.3", "#### 3.14.4", "`AUTO_BUILTIN_TOOLS`"},
		{"#### 3.14.4", "#### 3.14.5", "[auto-tools.md](auto-tools.md)"},
		{"\n7. 救援轮、核对轮、思考耗尽重发、换号后的续写轮", "\n8. 工具说明", "自动打开内置工具"},
		{"\n7. 救援轮、核对轮、思考耗尽重发、换号后的续写轮", "\n8. 工具说明", "`AUTO_BUILTIN_TOOLS=early` 与 `off` 下各跑一遍"},
	} {
		if !strings.Contains(section(check.head, check.next), check.want) {
			t.Errorf("docs/anti-truncation.md 的 %q 一节没有写 %q", strings.TrimSpace(check.head), check.want)
		}
	}
}
