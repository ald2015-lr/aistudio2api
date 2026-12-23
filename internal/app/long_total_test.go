package app

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// long-、full- 请求的输出总上限（LONG_OUTPUT_MAX_TOKENS，默认 65536；所有者 12-23）在生成服务这一侧的测试：客户端给出的最大输出不改变它，也不让回复提前截断；
// 日志与访问日志写明实际的总上限（计算规则与白耗的输出见 aistudio 包 output_budget_test.go）

// longTotalModel 把请求体里的测试模型换成带前缀的写法（Gemini 的模型名在路径里）
func longTotalModel(text, prefix string) string {
	return strings.Replace(text, plainOfficialModelID, prefix+plainOfficialModelID, 1)
}

// TestLongTotalEndpoints 默认配置下五种入口 × 流式与非流式的 long-、full- 请求，客户端的最大输出为 16、100000：照官网分段（目录有能力码 91）写到 65536，
// 与没给时发同样的请求；返回 200、完整的正文、65536 个输出 token 与长度类结束原因，访问日志的最大输出写“已提高到”或“已封顶到”65536，请求日志写明客户端的值
// 不改变总上限；抗截断关闭的 long- 相同
func TestLongTotalEndpoints(t *testing.T) {
	want := []plainOfficialSent{{max: 32768.0, field46: 1.0}, {max: 65536.0, field46: 1.0, token: "tok-1"}}
	for _, endpoint := range plainOfficialEndpoints {
		for _, test := range []struct {
			prefix string
			off    bool
		}{{prefix: "long-"}, {prefix: "full-"}, {prefix: "long-", off: true}} {
			for limit, logged := range map[string]string{"16": "16，已提高到 65536", "100000": "100000，已封顶到 65536", "65536": "65536"} {
				t.Run(fmt.Sprintf("%s/%s/抗截断关闭=%v/%s", endpoint.name, test.prefix, test.off, limit), func(t *testing.T) {
					upstream := &longRuntimeUpstream{streams: []string{
						plainOfficialFrames("第一段的正文，", 2, "tok-1", 32768), plainOfficialFrames("第二段写到上限", 2, "tok-2", 32768), "不应再发",
					}}
					service := plainOfficialService(t, upstream)
					defaults := config.Default()
					service.setLongOutput(defaults.LongOutputEnabled, defaults.LongOutputMaxTokens)
					service.minOutputTokens.Store(int64(defaults.MinOutputTokens))
					service.setAntiTruncation(antiTruncationSettings{enabled: !test.off, maxRounds: aistudio.AntiTruncationDefaultRounds, wrap: true})
					body := endpoint.body(fmt.Sprintf(`,%q:%s`, endpoint.key, limit))
					path := longTotalModel(endpoint.path, test.prefix)
					status, reply, entry := plainOfficialPost(t, service, path, longTotalModel(body, test.prefix))
					if status != http.StatusOK {
						t.Fatalf("状态 %d: %s", status, reply)
					}
					if sends := plainOfficialSends(t, upstream); !samePlainOfficialSends(sends, want) {
						t.Fatalf("上游 %+v，期望 %+v", sends, want)
					}
					checkPlainOfficialReply(t, endpoint.name, reply, "第一段的正文，第二段写到上限", 65536)
					if entry.MaxOutputTokens != logged || entry.Rounds != 2 {
						t.Fatalf("访问日志 最大输出=%q 轮数=%d，期望 %q、2", entry.MaxOutputTokens, entry.Rounds, logged)
					}
					keeps := "（不改变总上限）"
					if test.off {
						keeps = "（不改变总上限，经 Build 发送时除外）"
					}
					if note := "前缀已识别，发送时按模型目录决定是否自动续写 | 客户端输出上限=" + limit + keeps + " | LONG_OUTPUT_MAX_TOKENS=65536"; progressCount(service, note) != 1 {
						t.Fatalf("应写一行 %q: %v", note, serviceLogMessages(service.requests))
					}
					if lines := progressMessages(service, "客户端最大输出"); len(lines) != 0 {
						t.Fatalf("不应写截断或封顶的说明：%q", lines)
					}
				})
			}
		}
	}
}

// TestLongTotalExplicitOld .env 里明确写着原来的默认值 262144（在管理页保存过设置的都有）时照旧按它：客户端给 60000 也写到 262144；保存成 65536 之后下一个请求
// 立即按新值
func TestLongTotalExplicitOld(t *testing.T) {
	segments := func(count int) []string {
		var streams []string
		for index := range count {
			streams = append(streams, plainOfficialFrames("一段，", 2, fmt.Sprintf("tok-%d", index+1), 32768))
		}
		return streams
	}
	for total, count := range map[int]int{262144: 8, 65536: 2} {
		upstream := &longRuntimeUpstream{streams: append(segments(count), "不应再发")}
		service := plainOfficialService(t, upstream)
		service.setLongOutput(true, 262144)
		service.setLongOutput(true, total)
		body := longTotalModel(plainOfficialEndpoints[0].body(`,"max_tokens":60000`), "long-")
		status, reply, _ := plainOfficialPost(t, service, plainOfficialEndpoints[0].path, body)
		sends := plainOfficialSends(t, upstream)
		if status != http.StatusOK || len(sends) != count || sends[count-1].max != float64(total) {
			t.Fatalf("总上限 %d：状态 %d，上游 %d 次 %+v", total, status, len(sends), sends)
		}
		checkPlainOfficialReply(t, "chat", reply, strings.Repeat("一段，", count), int64(total))
	}
}

// TestLongTotalUncountedLog 每轮进度、失败与换号的几行写明累计输出里有多少不计入总上限；没有时写法与原先相同
func TestLongTotalUncountedLog(t *testing.T) {
	progress := aistudio.ContinuationProgress{
		Round: 2, Mode: aistudio.ContinuationRescueBreak, RoundFinish: "stop", RoundInput: 10, RoundOutput: 5, Output: 42310, Total: 65536, Stop: "上游结束",
	}
	for uncounted, want := range map[int64]string{
		0: " | 累计输出=42310 | 总上限=65536", 40000: " | 累计输出=42310（其中 40000 不计入总上限） | 总上限=65536",
	} {
		progress.Uncounted = uncounted
		blocked := progress
		blocked.Err = &aistudio.BlockedSwitchError{Reason: "safety"}
		lines := []string{continuationRoundMessage(progress), continuationSwitchingMessage(progress), continuationSwitchingMessage(blocked)}
		if slices.ContainsFunc(lines, func(line string) bool { return !strings.Contains(line, want) }) {
			t.Fatalf("不计入 %d：%q，期望都含 %q", uncounted, lines, want)
		}
	}
}
