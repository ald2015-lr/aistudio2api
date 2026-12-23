package config

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// 抗截断文档与代码逐字一致的核对（只在测试里跑，不联网、不改文件）：.env.example、README.md、README_en.md 与 docs/logging.md 里写的配置键、
// 默认值与日志行要与代码一致（docs/anti-truncation.md 4.2 第 8 步）。默认值取自 Default() 写进 .env 的写法，日志行取自各包源码里的原文

// repoFile 读仓库根目录下的文件（测试在 internal/config 里运行）
func repoFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(path)))
	if err != nil {
		t.Fatalf("读取 %s: %v", path, err)
	}
	return string(data)
}

// antiTruncationDocKeys 为文档里要写明默认值的配置键：抗截断的 7 项与第 8 步改了说明的 LONG_OUTPUT_ENABLED、LONG_OUTPUT_MAX_TOKENS
var antiTruncationDocKeys = []string{
	"LONG_OUTPUT_ENABLED",
	"LONG_OUTPUT_MAX_TOKENS",
	"ANTI_TRUNCATION_ENABLED",
	"ANTI_TRUNCATION_MAX_ROUNDS",
	"ANTI_TRUNCATION_NONSTREAM_FAILURE",
	"ANTI_TRUNCATION_BLOCK_RETRIES",
	"ANTI_TRUNCATION_BLOCK_SWITCH",
	"ANTI_TRUNCATION_TAIL_CHECK",
	"FULL_OUTPUT_WRAP",
}

// TestAntiTruncationDocsDefaults 核对 .env.example 与两份 README 的配置表里 7 个抗截断配置与两个自动续写配置的键名与默认值：.env.example
// 有一行 KEY=默认值（与 Default() 保存进 .env 的写法相同，键的先后与 configKeys 相同），README 的配置表有一行 | `KEY` | `默认值` |
func TestAntiTruncationDocsDefaults(t *testing.T) {
	values := Default().saveValues(nil)
	example := repoFile(t, ".env.example")
	readmes := map[string]string{"README.md": repoFile(t, "README.md"), "README_en.md": repoFile(t, "README_en.md")}
	previous := -1
	for _, key := range antiTruncationDocKeys {
		value, ok := values[key]
		if !ok {
			t.Fatalf("Default().saveValues 没有 %s", key)
		}
		if !slices.Contains(configKeys[:], key) {
			t.Fatalf("configKeys 没有 %s", key)
		}
		line := key + "=" + value
		matches := regexp.MustCompile(`(?m)^`+regexp.QuoteMeta(key)+`=.*$`).FindAllStringIndex(example, -1)
		if len(matches) != 1 || example[matches[0][0]:matches[0][1]] != line {
			t.Errorf(".env.example 应只有一行 %q", line)
			continue
		}
		if matches[0][0] < previous {
			t.Errorf(".env.example 里 %s 的位置与 configKeys 的先后不一致", key)
		}
		previous = matches[0][0]
		for name, readme := range readmes {
			row := "| `" + key + "` | `" + value + "` |"
			if strings.Count(readme, row) != 1 {
				t.Errorf("%s 的配置表应只有一行以 %q 开头", name, row)
			}
		}
	}
	// 默认值本身（方案 3.2.3）：开启、5 轮、partial、换写法 3 种、拦截不换号、结尾核对 fence,tag、包裹
	want := map[string]string{
		"ANTI_TRUNCATION_ENABLED": "true", "ANTI_TRUNCATION_MAX_ROUNDS": "5", "ANTI_TRUNCATION_NONSTREAM_FAILURE": "partial",
		"ANTI_TRUNCATION_BLOCK_RETRIES": "3", "ANTI_TRUNCATION_BLOCK_SWITCH": "false", "ANTI_TRUNCATION_TAIL_CHECK": "fence,tag",
		"FULL_OUTPUT_WRAP": "true", "LONG_OUTPUT_ENABLED": "true", "LONG_OUTPUT_MAX_TOKENS": "65536",
	}
	for key, value := range want {
		if values[key] != value {
			t.Errorf("%s 的默认值为 %q，文档写的是 %q", key, values[key], value)
		}
	}
	// 轮数范围与写出方式的取值在两份 README 与 .env.example 里写明
	for name, text := range map[string]string{".env.example": example, "README.md": readmes["README.md"], "README_en.md": readmes["README_en.md"]} {
		if !strings.Contains(text, "0 到 8") && !strings.Contains(text, "0 to 8") {
			t.Errorf("%s 没有写明 ANTI_TRUNCATION_MAX_ROUNDS 的范围 0 到 8", name)
		}
		if maxAntiTruncationMaxRounds != 8 || defaultAntiTruncationMaxRounds != 5 {
			t.Fatalf("轮数上限或默认值变了，同步文档：%d、%d", maxAntiTruncationMaxRounds, defaultAntiTruncationMaxRounds)
		}
		// 换写法种数的范围（3.14.6）：三处都写明 0 到 3
		if !strings.Contains(text, "0 到 3") && !strings.Contains(text, "0 to 3") {
			t.Errorf("%s 没有写明 ANTI_TRUNCATION_BLOCK_RETRIES 的范围 0 到 3", name)
		}
		if maxAntiTruncationBlockRetries != 3 || defaultAntiTruncationBlockRetries != 3 {
			t.Fatalf("换写法种数的上限或默认值变了，同步文档：%d、%d", maxAntiTruncationBlockRetries, defaultAntiTruncationBlockRetries)
		}
		for _, mode := range []string{AntiTruncationFailurePartial, AntiTruncationFailureError} {
			if !regexp.MustCompile(`(^|[^A-Za-z_])` + mode + `([^A-Za-z_]|$)`).MatchString(text) {
				t.Errorf("%s 没有写明 ANTI_TRUNCATION_NONSTREAM_FAILURE 的取值 %s", name, mode)
			}
		}
		// 结尾核对的取值（3.5.5）：三处都写明 off 与 fence、tag 两个类别
		for _, mode := range []string{"`" + AntiTruncationTailCheckOff + "`", "`" + AntiTruncationTailCheckFence + "`", "`" + AntiTruncationTailCheckTag + "`"} {
			if name == ".env.example" {
				mode = strings.Trim(mode, "`")
			}
			if !strings.Contains(text, mode) {
				t.Errorf("%s 没有写明 ANTI_TRUNCATION_TAIL_CHECK 的取值 %s", name, mode)
			}
		}
	}
}

// antiTruncationLogLines 为 docs/logging.md 登记的抗截断日志行里的原文片段与写出它的源文件（相对 internal/）：片段在源文件与文档里都要逐字出现
// （文档表格里转义的 \| 按 | 比较）。格式串里 %d、%s 的位置在文档里写成 <N>、<原因> 等，所以只取不含占位符的片段
var antiTruncationLogLines = []struct{ fragment, source string }{
	// 识别与开关（docs/anti-truncation.md 3.2.2、3.2.3、3.17 第 15 条与 at8a 的开关说明）
	{"模型名带 long- 前缀，但自动续写已关闭（LONG_OUTPUT_ENABLED=false），按普通请求处理", "app/long_output.go"},
	{"模型名带 full- 前缀，但抗截断已关闭（ANTI_TRUNCATION_ENABLED=false），按普通请求处理", "app/long_output.go"},
	{"模型名带 long- 与 full- 前缀，但自动续写与抗截断都已关闭（LONG_OUTPUT_ENABLED=false、ANTI_TRUNCATION_ENABLED=false），按普通请求处理", "app/long_output.go"},
	{"模型名带 long- 与 full- 前缀，但自动续写已关闭（LONG_OUTPUT_ENABLED=false）：去掉 long-，按 full- 处理（总时长不按 long- 重新计算）", "app/long_output.go"},
	{"模型名带 long- 与 full- 前缀，但抗截断已关闭（ANTI_TRUNCATION_ENABLED=false）：去掉 full-，long- 只在写到单轮上限时续写", "app/long_output.go"},
	{"模型名带 long- 与 full- 前缀，但自动续写已关闭（LONG_OUTPUT_ENABLED=false）：去掉 long-，按 full- 处理", "app/long_output.go"},
	{"（Interactions 入口的流式请求边写边发，按 long- 抗截断）", "app/long_output.go"},
	{"同时带 long- 与 full-：一次性交付，总时长按 long-", "app/long_output.go"},
	{"full- 一次性交付：扣住输出直到写完", "app/long_output.go"},
	{"前缀，本次经 Build 通道发送：自动续写与抗截断照常进行（各轮按 Gemini API 格式发送）", "app/long_output.go"},
	{"模型名带 long- 前缀，但本次经 Build 通道发送：自动续写只在 Playground 通道进行，按普通请求处理", "app/long_output.go"},
	{"前缀已识别，发送时按模型目录决定是否自动续写 | 客户端输出上限=", "app/long_output.go"},
	{"（不改变总上限）", "app/long_output.go"},
	{"（不改变总上限，经 Build 发送时除外）", "app/long_output.go"},
	{" 不计入总上限）", "app/long_output.go"},
	{" 前缀，但该模型经 Interaction 通道生成：自动续写只在 Playground GenerateContent 进行，按普通请求处理", "app/long_output.go"},
	{"，仍扣住输出、写完一次性交付", "app/long_output.go"},
	{"模型名带 full- 前缀，但 Interactions 入口的流式请求改为边写边发（按 long- 抗截断）：", "api/model_alias.go"},
	{"这种格式等待期间的保活信号会被中转丢掉，整篇扣住容易被前面的代理按读超时断开", "api/model_alias.go"},
	{" 不是能经 Playground 调用的文本对话模型，不自动续写，按普通请求处理", "api/model_alias.go"},
	{"抗截断设置已更新并立即生效 | ", "app/hot_config.go"},
	{" | ANTI_TRUNCATION_MAX_ROUNDS=", "app/long_output.go"},
	{" | ANTI_TRUNCATION_NONSTREAM_FAILURE=", "app/long_output.go"},
	{" | FULL_OUTPUT_WRAP=", "app/long_output.go"},
	{" | ANTI_TRUNCATION_BLOCK_RETRIES=", "app/long_output.go"},
	{" | ANTI_TRUNCATION_BLOCK_SWITCH=", "app/long_output.go"},
	{" | ANTI_TRUNCATION_TAIL_CHECK=", "app/long_output.go"},
	// 结尾核对（3.5.5，LT1–LT4、LT6）：方式、不核对的原因、收口检查丢弃、不续写的原因、触发的中文原因、收口检查的接缝规则
	{"结尾核对", "aistudio/rescue.go"},
	{"抗截断 | 结尾未闭合，不核对：", "aistudio/tail_check.go"},
	{"标签没有成对写法", "aistudio/tail_check.go"},
	{"裸 ~~~ 栅栏", "aistudio/tail_check.go"},
	{"闭合写法无法点名", "aistudio/tail_check.go"},
	{"抗截断 | 结尾核对轮的回复没有收住结构，已丢弃（", "aistudio/tail_check.go"},
	{"结尾核对后仍没闭合", "aistudio/tail_check.go"},
	{"结尾核对轮的回复没有收住结构，已丢弃，按核对前的 stop 结束", "aistudio/tail_check.go"},
	{"结尾核对轮从头重写，已丢弃，按核对前的 stop 结束", "aistudio/tail_check.go"},
	{"，按核对前的 stop 结束", "aistudio/tail_check.go"},
	{"结尾代码块没闭合", "aistudio/tail_check.go"},
	{"结尾标签没闭合", "aistudio/tail_check.go"},
	{"结尾停在标签中间", "aistudio/tail_check.go"},
	{"去掉前言", "aistudio/tail_check.go"},
	// 官网续写模型（能力码 91）的核对没问成（3.5.3、3.5.5）
	{"核对轮被上游拦截，不再续写", "aistudio/rescue.go"},
	{"标记核对轮", "aistudio/rescue.go"},
	{"，按核对前的 stop 结束", "aistudio/rescue.go"},
	{"从头重写，已丢弃", "aistudio/rescue.go"},
	{"换号没有成功（", "aistudio/resume.go"},
	// 上游内容拦截救援阶梯（3.14.6，L1、L3）
	{"抗截断 | 上游拦截后换写法续写 | 第 ", "aistudio/continuation.go"},
	{" 轮 | 写法=", "aistudio/continuation.go"},
	{" | 同一断点第 ", "aistudio/continuation.go"},
	{"概括写法", "aistudio/continuation.go"},
	{"只写概要", "aistudio/continuation.go"},
	{"略过这一段", "aistudio/continuation.go"},
	{"，换号", "aistudio/continuation.go"},
	{" 次（换写法已用完）", "aistudio/rescue.go"},
	// 拦截后的回退（3.9.1，L2）
	{"抗截断 | 第 ", "aistudio/continuation.go"},
	{" 轮被上游拦截，退回到上一个完整句子 | 丢掉未交出的 ", "aistudio/continuation.go"},
	// 结束标记与工具包裹（3.17 第 1、2、9、14、23 条，at3c 的暂停与降级）
	{"抗截断 | 已加结束标记 [[END]] | 历史补标记=", "aistudio/end_marker.go"},
	{"抗截断 | 不加结束标记：", "aistudio/end_marker.go"},
	{"抗截断 | 正文中间出现结束标记，原样保留", "aistudio/end_marker.go"},
	{"抗截断 | 结束标记写在没闭合的代码块里，已按结尾删除", "aistudio/end_marker.go"},
	{"ANTI_TRUNCATION_MAX_ROUNDS=0（不发核对轮）", "aistudio/end_marker.go"},
	{"工具包裹 | 已启用 | 声明=", "aistudio/wrap.go"},
	{"工具包裹 | 不包裹：", "aistudio/wrap.go"},
	{"工具包裹 | 降级：", "aistudio/wrap.go"},
	{"轮丢弃与已送达的某一段完全相同的段 | 字数=", "aistudio/wrap.go"},
	{" | 段数=", "aistudio/wrap.go"},
	{" | 各段字数=", "aistudio/wrap.go"},
	{" | 段间最长间隔=", "aistudio/wrap.go"},
	{" 字节 | 通道冲突丢弃=", "aistudio/wrap.go"},
	{" 字节 | 幽灵调用=", "aistudio/wrap.go"},
	{"FULL_OUTPUT_WRAP 已关闭", "aistudio/wrap.go"},
	{"tool_choice=none（客户端明确不要工具）", "aistudio/wrap.go"},
	{"历史以模型轮结尾（客户端预填充或“继续”）", "aistudio/wrap.go"},
	{"有官网续写能力的模型", "aistudio/wrap.go"},
	{"模型目录没有 function_declarations 能力", "aistudio/wrap.go"},
	{"发一段就停（疑似在等回执）", "aistudio/wrap.go"},
	{"包裹轮因上游静默被判断流连续第 2 次", "aistudio/wrap.go"},
	{"工具类中断第 2 次（", "aistudio/continuation.go"},
	{"本模型近期连续 ", "aistudio/wrap_pause.go"},
	{" 次发一段就停，暂停包裹至 ", "aistudio/wrap_pause.go"},
	{"包裹核对后仍未表态", "aistudio/wrap.go"},
	{"包裹核对后仍是绕过", "aistudio/wrap.go"},
	{"ANTI_TRUNCATION_MAX_ROUNDS=0，不核对", "aistudio/wrap.go"},
	// 每轮进度、接缝、静默、官网续写中断、准备换号与失败（3.17 第 3、4、5、10、17 条，3.12.6）
	{"自动续写 | 第 ", "app/long_output.go"},
	{" 轮结束 | 方式=", "app/long_output.go"},
	{" | 本轮结束原因=", "app/long_output.go"},
	{" | 本轮输入=", "app/long_output.go"},
	{" 轮正文开始后上游静默 ", "app/long_output.go"},
	{"，结束这一轮改为断点续写", "app/long_output.go"},
	{" 轮因账号失败准备换号接着写 | 方式=", "app/long_output.go"},
	// 拦截救援阶梯第 4 级的拦截换号（3.12.6、3.14.6，L4、L5）
	{" 轮被上游拦截，准备换号接着写 | 方式=", "app/long_output.go"},
	{"上游拦截（", "aistudio/resume.go"},
	{"自动续写失败后写回账号状态失败 | 原因=", "app/long_output.go"},
	{"自动续写失败后写回账号冷却失败 | 原因=", "app/long_output.go"},
	{"自动续写 | 官网续写第 ", "aistudio/continuation.go"},
	{" 轮中途断开，之后改用模拟续写 | 已写=", "aistudio/continuation.go"},
	{" 轮写到上限却没有续写凭证，之后改用模拟续写", "aistudio/continuation.go"},
	{" 轮接缝处理 | 规则=", "aistudio/continuation.go"},
	{"栅栏换行", "aistudio/seam.go"},
	{" 轮开头疑似前言（未删除）", "aistudio/continuation.go"},
	{"模拟续写（官网续写中断后）", "aistudio/continuation.go"},
	{"上游不接受以模型轮结尾的请求，改回在末尾补用户消息重试一次 | 模型=", "aistudio/prefill.go"},
	{"轮等待", "app/long_output.go"},
	{"账号每分钟窗口", "aistudio/resend_admission.go"},
	{"账号短冷却结束", "aistudio/resend_admission.go"},
	{"按 max_tokens 结束（已输出的内容完整返回）", "aistudio/continuation.go"},
	{"续写后的输入超过账号输入上限，不再续写，", "aistudio/continuation.go"},
	{"完成帧 stop 之后流尾报错，", "aistudio/continuation.go"},
	{"full- 一次性交付：输出中断，", "aistudio/full_output.go"},
	{"full- 一次性交付：第 1 轮被本服务结束（", "aistudio/full_output.go"},
	{"按 max_tokens 结束（已写内容完整返回）", "aistudio/full_output.go"},
	{"轮输出中断，按 max_tokens 结束（已输出的内容完整返回）", "aistudio/legacy_long.go"},
	{"轮发送失败，按 max_tokens 结束（已输出的内容完整返回）", "aistudio/legacy_long.go"},
	{"续写后的输入超过账号输入上限，不再续写，按 max_tokens 结束", "aistudio/legacy_long.go"},
	{"本服务正文开始后上游静默 ", "app/generate_context.go"},
	// 抗截断关闭的 long-（legacy）：建不出计划的原因、每轮进度的停止原因与安全边界的唯一例外
	{" 不超过官网续写的单轮上限 ", "aistudio/legacy_long.go"},
	{"结构化输出（JSON Schema 或 JSON 模式）不能模拟续写", "aistudio/legacy_long.go"},
	{"请求带 Google 内置工具（联网搜索、URL Context、地图、代码执行），来源与引用位置按单轮给出，不能模拟续写", "aistudio/legacy_long.go"},
	{"LONG_OUTPUT_MAX_TOKENS=0（不延长）", "aistudio/legacy_long.go"},
	{" 不超过模型单轮上限 ", "aistudio/legacy_long.go"},
	{"本轮有工具调用，不续写", "aistudio/legacy_long.go"},
	{"本轮有代码执行或媒体输出，不续写", "aistudio/legacy_long.go"},
	{"本轮有搜索来源（groundingMetadata），不续写", "aistudio/legacy_long.go"},
	{"本轮最后一个带内容的帧形态异常（策略提示帧嫌疑），不续写", "aistudio/legacy_long.go"},
	{"本服务总时长上限 %s 到期（full- 一次性交付扣住输出）", "app/generate_context.go"},
	// 最终结果与不续写的原因（3.17 第 6 条）
	{"抗截断 | 已救回 | 轮数=", "app/long_output.go"},
	{"抗截断 | 未救回，按 max_tokens 返回已写内容 | 轮数=", "app/long_output.go"},
	{"抗截断 | 未救回，按配置返回错误（ANTI_TRUNCATION_NONSTREAM_FAILURE=error） | 轮数=", "app/long_output.go"},
	{"抗截断 | 救援轮结束原因读不出，如实返回 | 结束原因=", "app/long_output.go"},
	{"抗截断 | 不续写：", "app/long_output.go"},
	{" | 停止原因=", "app/long_output.go"},
	{" | 最后错误=", "app/long_output.go"},
	{"本轮最后一个带内容的帧形态异常（策略提示帧嫌疑）", "aistudio/rescue.go"},
	{"无进展（救援轮没有新的正文）", "aistudio/rescue.go"},
	{" 轮没有写出正文（", "aistudio/continuation.go"},
	{"），同一轮再发一次 | 连续第 ", "aistudio/continuation.go"},
	{"malformed_response 已续写过一次", "aistudio/rescue.go"},
	{"思考耗尽重发已用过一次", "aistudio/rescue.go"},
	{"浏览器无回应已续写过一次", "aistudio/rescue.go"},
	{"过载收紧中不在同账号重发", "aistudio/rescue.go"},
	{"缺结束标记，malformed_response 之后不核对", "aistudio/end_marker.go"},
	{"官网续写中途断开，之前的轮次已交出函数调用或媒体输出，不改用模拟续写", "aistudio/continuation.go"},
	{"完成帧 stop 之后流尾报错，不在同一账号上续写", "aistudio/wrap.go"},
	{"包裹轮写到单轮上限、被切断的那段连续整段丢失，不再延长", "aistudio/wrap.go"},
	// 只写在每轮进度“下一步=结束（<原因>）”里的原因
	{"本轮有工具调用或媒体输出，不续写", "aistudio/rescue.go"},
	{"标记核对通过", "aistudio/rescue.go"},
	{"上游要求续写但没有续写 token，按 max_tokens 结束", "aistudio/continuation.go"},
	{"本轮没有新的正文（思考占满单轮上限），不续写", "aistudio/continuation.go"},
	{"未救回，按 max_tokens 返回已写内容", "aistudio/continuation.go"},
	{"more=false（写完了）", "aistudio/wrap.go"},
	{"包裹核对：malformed_response 之后不核对", "aistudio/wrap.go"},
	{"完成帧 stop 之后流尾报错，不核对", "aistudio/wrap.go"},
	// 交出前的重新生成与工具说明（3.17 第 7、12 条）
	{"结束原因=空回复（", "aistudio/regenerate.go"},
	{" 且没有任何输出）", "aistudio/regenerate.go"},
	{"结束原因=只有思考（", "aistudio/regenerate.go"},
	{"，正文为空）", "aistudio/regenerate.go"},
	{"客户端还没收到内容，已加工具说明重新生成后仍是 ", "aistudio/generate.go"},
	{"，同因重复，不再重新生成 | ", "aistudio/generate.go"},
	// 交出前被上游内容拦截（3.14.6 的第 0 轮，L7）
	{"（交出前被上游拦截）", "aistudio/regenerate.go"},
	{"客户端还没收到内容，被上游拦截而思考已是最低，不重新生成（拦截不换随机后缀）", "aistudio/regenerate.go"},
	{"抗截断 | 已加工具说明 | 原因=上一次 ", "aistudio/tool_unavailable_hint.go"},
	{"抗截断 | 提示里要求联网搜索，但请求没有开启搜索工具（模型名加 -online 可开启）| 依据=联网/搜索类词语 | 本请求在抗截断范围内：截断后的重试会加工具说明", "aistudio/tool_unavailable_hint.go"},
	{"只能用声明的工具", "aistudio/tool_unavailable_hint.go"},
	{"只有 final 可用", "aistudio/tool_unavailable_hint.go"},
	// 中断记录与帧形态（3.17 第 11、13 条）
	{"本次正文=", "aistudio/interrupt_record.go"},
	{"工具调用片段=", "aistudio/interrupt_record.go"},
	{"函数调用 Part=", "aistudio/interrupt_record.go"},
	{"中间帧续写凭证=", "aistudio/interrupt_record.go"},
	{"同因连续=", "aistudio/interrupt_record.go"},
	{"未声明的函数调用=", "aistudio/interrupt_record.go"},
	{"帧形态异常 | 阶段=", "aistudio/interrupt_record.go"},
	{" | 本轮结束=", "aistudio/interrupt_record.go"},
	{"结束说明里的调用 ", "aistudio/interrupt_record.go"},
	{"断流前最后一帧：角色=", "aistudio/frame_shape.go"},
	// 救援换号（3.12.5、3.12.6、at7b）
	{"救援换号 | 第 ", "app/resume_switch.go"},
	{" | 原账号=", "app/resume_switch.go"},
	{" 字节 | 新账号=", "app/resume_switch.go"},
	{"救援换号 | 未换成：", "app/resume_switch.go"},
	{"额度用完（429）", "aistudio/resume.go"},
	{"登录失效（401）", "aistudio/resume.go"},
	{"账号额度冷却（由 429 写入）", "aistudio/resume.go"},
	{"换号没有成功（", "aistudio/resume.go"},
	{"救援换号换不成，按失败方式结束", "app/primary_models.go"},
	{"模型过载刹车中，救援换号不发往上游，交出已写内容", "app/overload_run.go"},
	{"救援换号前释放原账号租约失败 | 原因=", "app/runtime.go"},
	{"救援换号前写回账号状态失败 | 原因=", "app/runtime.go"},
	{"救援换号前原账号的上游事件流未及时结束", "app/runtime.go"},
	{"救援换号的新账号没有交出首个事件 | 原因=", "app/runtime.go"},
	{"救援换号的新账号空闲到期后上游事件流未及时结束", "app/runtime.go"},
	// 回答已完整之后（判定表第 15 行，Build 第 4 步）
	{"回答已完整（完成帧 stop），之后流尾报错", "app/runtime.go"},
	{"回答已完整之后上游流尾报错，写回账号状态失败 | 原因=", "app/runtime.go"},
	{"回答已完整后上游流尾报错（已按正常完成交给客户端）: ", "app/request_logging.go"},
	{"回答已完整，之后读流中断，按正常完成", "aistudio/stream_break.go"},
	// 不分段、不延长的请求被截到单轮上限（docs/logging.md “API 请求”一节）
	{"（官网分段只在 Playground、能力码 91 的模型上进行）", "aistudio/output_limit.go"},
	// 不带前缀按官网分段的请求被封顶到总上限；要求调用工具的请求写到客户端给出的最大输出仍没有调用
	{" 超过普通请求的总上限 ", "aistudio/output_limit.go"},
	{" 分段发送", "aistudio/output_limit.go"},
	{"，回复写到客户端给出的最大输出 ", "aistudio/tool_guard.go"},
	{" 仍没有调用，按 max_tokens 结束，不重新生成", "aistudio/tool_guard.go"},
	// 用量账本的加列
	{"请求账本已加入抗截断观测列 | 列=", "requestdb/migrate.go"},
}

// TestAntiTruncationLogLinesDocumented 核对 docs/logging.md 登记的抗截断日志行与代码逐字一致：每个片段在写出它的源文件与文档里都出现
func TestAntiTruncationLogLinesDocumented(t *testing.T) {
	doc := strings.ReplaceAll(repoFile(t, "docs/logging.md"), `\|`, "|")
	sources := map[string]string{}
	for _, line := range antiTruncationLogLines {
		source, ok := sources[line.source]
		if !ok {
			source = repoFile(t, "internal/"+line.source)
			sources[line.source] = source
		}
		if !strings.Contains(source, line.fragment) {
			t.Errorf("%s 里没有 %q（代码改了措辞，同步 docs/logging.md 与这张表）", line.source, line.fragment)
		}
		fragment := strings.ReplaceAll(line.fragment, "%s", "<DURATION>")
		if !strings.Contains(doc, fragment) {
			t.Errorf("docs/logging.md 没有登记 %q（来自 %s）", fragment, line.source)
		}
	}
}

// TestAntiTruncationResultLinesDocumented 核对最终结果三行与“不续写”一行的写法与代码一致：
//   - “已救回 / 未救回”的 原因= 是各次触发的中文原因（app/long_output.go 拼的是 progress.Triggers，aistudio 交出的是 run.labels，
//     断流写“流中断（…）”），不是 recovery 里的触发码；时间线示例里“第 1 轮结束”先于“中断记录”（续写循环先报告进度、再写中断记录的下一步）；
//   - “不续写：<原因>”只列真会写进这一行的原因（体面结束、如实结束与 noteStop），照上游结束（actionEnd）的原因只写在每轮进度里
func TestAntiTruncationResultLinesDocumented(t *testing.T) {
	doc := strings.ReplaceAll(repoFile(t, "docs/logging.md"), `\|`, "|")
	// 代码片段按正则核对：map 字面量的对齐空格随 gofmt 变化，用 \s+ 匹配
	for _, check := range []struct{ source, pattern string }{
		{"app/long_output.go", regexp.QuoteMeta(`reasons := strings.Join(progress.Triggers, ",")`)},
		{"aistudio/continuation.go", regexp.QuoteMeta("Triggers: slices.Clone(run.labels)")},
		{"aistudio/rescue.go", regexp.QuoteMeta(`return "流中断（" + label + "）"`)},
		{"aistudio/interrupt_record.go", `"no_finish_frame":\s+"流结束前没有完成帧"`},
	} {
		if !regexp.MustCompile(check.pattern).MatchString(repoFile(t, "internal/"+check.source)) {
			t.Fatalf("%s 里没有匹配 %q 的写法：最终结果行的原因写法变了，同步 docs/logging.md 与这个测试", check.source, check.pattern)
		}
	}
	if strings.Contains(doc, "原因=<触发码") {
		t.Error("docs/logging.md 把最终结果行的 原因= 写成了触发码，代码写的是各次触发的中文原因")
	}
	if strings.Count(doc, "| 原因=<各次触发的中文原因,…> |") != 3 {
		t.Error("docs/logging.md 的最终结果三行（已救回、未救回按 max_tokens、未救回按配置返回错误）应写 原因=<各次触发的中文原因,…>")
	}
	example := "抗截断 | 已救回 | 轮数=2 | 原因=流中断（流结束前没有完成帧） | 最终结束原因=stop"
	end := strings.Index(doc, example)
	if end < 0 {
		t.Fatalf("docs/logging.md 的时间线示例没有 %q", example)
	}
	block := doc[strings.LastIndex(doc[:end], "```text"):end]
	roundEnd := strings.Index(block, "自动续写 | 第 1 轮结束 |")
	record := strings.Index(block, "中断记录 | 第 1 次 | 阶段=首轮 | 原因=流结束前没有完成帧")
	if roundEnd < 0 || record < 0 || roundEnd > record {
		t.Errorf("时间线示例里“第 1 轮结束”应在“中断记录”之前（第 1 轮结束 %d、中断记录 %d）", roundEnd, record)
	}
	const rowStart = "| `抗截断 | 不续写：<原因>` |"
	start := strings.Index(doc, rowStart)
	if start < 0 {
		t.Fatalf("docs/logging.md 没有 %q 一行", rowStart)
	}
	row := doc[start : start+strings.Index(doc[start:], "\n")]
	for _, endOnly := range []string{
		"`本轮有工具调用或媒体输出，不续写`", "`缺结束标记，malformed_response 之后不核对`", "`完成帧 stop 之后流尾报错，不核对`",
		"`标记核对通过`", "`more=false（写完了）`", "`包裹核对：malformed_response 之后不核对`",
	} {
		if strings.Contains(row, endOnly) {
			t.Errorf("“不续写”一行不应列 %s：它照上游结束（actionEnd），只写在每轮进度里", endOnly)
		}
	}
	for _, graceful := range []string{
		"`结构化输出`", "`官网续写中途断开，之前的轮次已交出函数调用或媒体输出，不改用模拟续写`", "`完成帧 stop 之后流尾报错，不在同一账号上续写`",
		"`包裹轮写到单轮上限、被切断的那段连续整段丢失，不再延长`", "`核对后仍缺标记`", "`包裹核对后仍未表态`",
		// 结尾核对（docs/anti-truncation.md 3.5.5）的不续写原因：照上游结束时改写的停止原因与失败退回，都经 noteStop 写进这一行
		"`结尾核对后仍没闭合`", "`结尾核对轮的回复没有收住结构，已丢弃，按核对前的 stop 结束`", "`结尾核对轮从头重写，已丢弃，按核对前的 stop 结束`",
		"`结尾核对轮<原因>，按核对前的 stop 结束`", "`标记核对轮<原因>，按核对前的 stop 结束`",
	} {
		if !strings.Contains(row, graceful) {
			t.Errorf("“不续写”一行应列 %s", graceful)
		}
	}
}

// TestAntiTruncationDocsWording 核对几处容易写偏的说法与代码一致：
//   - 救不回而前面的轮次已交出函数调用、最后一轮以错误中断时，客户端看到 stop、不附 provider_finish_reason（aistudio/trailing.go 的
//     finishAfterCall），logging.md“未救回，按 max_tokens”一行写明这个例外；
//   - 失败方式 error 由 ANTI_TRUNCATION_NONSTREAM_FAILURE 打开，对全部 full- 与客户端要求非流式的 long- 生效（aistudio/rescue.go），
//     protocol.md 不再写“还没有对应的配置项”；
//   - MALFORMED_RESPONSE 第二次出现按“没写完”交出（同因护栏体面结束，provider_finish_reason=malformed_response），README 两份不写“如实结束”
func TestAntiTruncationDocsWording(t *testing.T) {
	for _, check := range []struct{ source, fragment string }{
		{"aistudio/trailing.go", "case finish.ContinuationErr != nil:"},
		{"aistudio/rescue.go", "run.failureError = options.FailureError && (!request.Stream || request.FullOutput)"},
		{"aistudio/rescue.go", `return "malformed_response 已续写过一次"`},
	} {
		if !strings.Contains(repoFile(t, "internal/"+check.source), check.fragment) {
			t.Fatalf("%s 里没有 %q：代码变了，同步文档与这个测试", check.source, check.fragment)
		}
	}
	logging := strings.ReplaceAll(repoFile(t, "docs/logging.md"), `\|`, "|")
	const partialRow = "| `抗截断 | 未救回，按 max_tokens 返回已写内容 |"
	start := strings.Index(logging, partialRow)
	if start < 0 {
		t.Fatalf("docs/logging.md 没有 %q 一行", partialRow)
	}
	row := logging[start : start+strings.Index(logging[start:], "\n")]
	for _, want := range []string{"已交出函数调用", "客户端看到 `stop`、不附 `provider_finish_reason`", "`换号没有成功（<原因>）`"} {
		if !strings.Contains(row, want) {
			t.Errorf("docs/logging.md“未救回，按 max_tokens”一行没有写明 %q", want)
		}
	}
	protocol := repoFile(t, "docs/protocol.md")
	if strings.Contains(protocol, "还没有对应的配置项") {
		t.Error("docs/protocol.md 仍写失败方式“还没有对应的配置项”，at8a 起由 ANTI_TRUNCATION_NONSTREAM_FAILURE 配置")
	}
	if !strings.Contains(protocol, "由 `ANTI_TRUNCATION_NONSTREAM_FAILURE=error` 打开") {
		t.Error("docs/protocol.md 的抗截断状态映射应写明失败方式由 ANTI_TRUNCATION_NONSTREAM_FAILURE=error 打开")
	}
	for _, readme := range []struct{ path, wrong, want string }{
		{"README.md", "再出现就如实结束", "再出现就按“没写完”交出，`provider_finish_reason=malformed_response`"},
		{"README_en.md", "if it happens again the reply ends as it is",
			"if it happens again the reply is returned as unfinished with `provider_finish_reason=malformed_response`"},
	} {
		text := repoFile(t, readme.path)
		if strings.Contains(text, readme.wrong) || !strings.Contains(text, readme.want) {
			t.Errorf("%s 里 MALFORMED_RESPONSE 第二次出现的说法应为 %q", readme.path, readme.want)
		}
	}
}

// TestAntiTruncationDiagScriptDocumented 核对两份 README 里 tools/diag_truncation.sh 的用法与脚本一致：脚本存在，README 写的环境变量（HOURS、APP_DIR）
// 脚本都认
func TestAntiTruncationDiagScriptDocumented(t *testing.T) {
	script := repoFile(t, "tools/diag_truncation.sh")
	for _, variable := range []string{"HOURS", "APP_DIR"} {
		if !strings.Contains(script, "${"+variable) {
			t.Errorf("tools/diag_truncation.sh 不认 %s", variable)
		}
	}
	for _, name := range []string{"README.md", "README_en.md"} {
		readme := repoFile(t, name)
		for _, usage := range []string{"bash tools/diag_truncation.sh", "HOURS=24 bash tools/diag_truncation.sh", "APP_DIR=/path/to/app bash tools/diag_truncation.sh"} {
			if !strings.Contains(readme, usage) {
				t.Errorf("%s 没有写 %q", name, usage)
			}
		}
	}
}
