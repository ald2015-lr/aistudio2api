package app

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// timedDriveUpstream 在 driveInlineUpstream 上像 aistudio.PooledService 一样写分项耗时（见 aistudio.InlineMediaTiming）：Build 通道原样返回、
// 不写；Playground 通道上 Drive 可用、附件改写为 Drive 文件引用时写入 timing；Drive 不可用（附件改为内联）时不写
type timedDriveUpstream struct {
	*driveInlineUpstream
	timing aistudio.InlineMediaTiming
}

func (upstream *timedDriveUpstream) UploadInlineMediaToLease(
	ctx context.Context, lease *aistudio.AccountLease, contents []aistudio.Content, temporary *aistudio.TemporaryFileCopies,
) ([]aistudio.Content, *aistudio.TemporaryFileCopies, error) {
	if lease.Channel() == aistudio.ChannelBuild {
		return contents, temporary, nil
	}
	upstream.driveMu.Lock()
	driveOK := upstream.driveOK
	upstream.driveMu.Unlock()
	rewritten, copies, err := upstream.driveInlineUpstream.UploadInlineMediaToLease(ctx, lease, contents, temporary)
	if err == nil && driveOK {
		if timing := aistudio.InlineMediaTimingFromContext(ctx); timing != nil {
			*timing = upstream.timing
		}
	}
	return rewritten, copies, err
}

// inlineDoneLogs 返回 account 来源、以“内联附件处理完成”开头的日志
func inlineDoneLogs(requests *requestRegistry, account string) []string {
	requests.mu.Lock()
	defer requests.mu.Unlock()
	var messages []string
	for _, entry := range requests.logs {
		if entry.Source == account && strings.HasPrefix(entry.Message, "内联附件处理完成") {
			messages = append(messages, entry.Message)
		}
	}
	return messages
}

// TestInlineMediaTimingLogFields 附件真的上传过时，“内联附件处理完成”末尾追加 ` | 换token=… | 上传=… | 绑定=…`（精确到毫秒）；
// 附件改为内联（Drive 未授权）时只写“Drive 未授权，附件改为内联”，不带这三项；Build 通道直接携带附件，照旧写“内联附件处理完成”、
// 不带这三项（Drive 可用也一样）
func TestInlineMediaTimingLogFields(t *testing.T) {
	timing := aistudio.InlineMediaTiming{Token: 12 * time.Millisecond, Upload: 345 * time.Millisecond, Bind: 6400 * time.Microsecond, Uploaded: 1}
	uploaded := regexp.MustCompile(`^内联附件处理完成 \| 附件=1 \| 原始=3B \| 耗时=\S+ \| 换token=12ms \| 上传=345ms \| 绑定=6ms$`)
	plain := regexp.MustCompile(`^内联附件处理完成 \| 附件=1 \| 原始=3B \| 耗时=\S+$`)
	newUpstream := func() *timedDriveUpstream {
		return &timedDriveUpstream{
			driveInlineUpstream: &driveInlineUpstream{bareRateUpstream: &bareRateUpstream{limited: map[string]bool{}}},
			timing:              timing,
		}
	}

	t.Run("Playground", func(t *testing.T) {
		const account = "timing-playground@example.com"
		upstream := newUpstream()
		service, _ := firstEventTestService(t, upstream, 0, account)
		if text, err := runInlineImageRequest(t, service, "req-timing-inline", account); err != nil || text != "hello" {
			t.Fatalf("Drive 未授权时：text=%q err=%v", text, err)
		}
		if got := countSourceLogs(service.requests, account, "Drive 未授权，附件改为内联"); got != 1 {
			t.Fatalf("应写 1 条“Drive 未授权，附件改为内联”，实际 %d 条：%v", got, serviceLogMessages(service.requests))
		}
		if got := countSourceLogs(service.requests, "", "换token="); got != 0 {
			t.Fatalf("附件改为内联时不应写分项耗时：%v", serviceLogMessages(service.requests))
		}
		upstream.driveMu.Lock()
		upstream.driveOK = true
		upstream.driveMu.Unlock()
		if text, err := runInlineImageRequest(t, service, "req-timing-upload", account); err != nil || text != "hello" {
			t.Fatalf("Drive 可用时：text=%q err=%v", text, err)
		}
		if logs := inlineDoneLogs(service.requests, account); len(logs) != 1 || !uploaded.MatchString(logs[0]) {
			t.Fatalf("“内联附件处理完成” = %q，期望 1 条、末尾带换token、上传、绑定三项", logs)
		}
	})

	t.Run("Build 通道", func(t *testing.T) {
		const account = "timing-build@example.com"
		upstream := newUpstream()
		upstream.driveOK = true
		service, pool := firstEventTestService(t, upstream, 0, account)
		pool.SetUpstreamChannels([]aistudio.Channel{aistudio.ChannelBuild})
		// testAccountPool 的目录带 transcription_output，这样的模型不走 Build：改成普通对话模型（同 TestDriveInlineBuildChannelNoNote）
		chat := aistudio.Model{ID: testRuntimeModel, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}}
		if err := pool.SetCatalog(account, aistudio.BenefitTierFree, []aistudio.Model{chat}); err != nil {
			t.Fatal(err)
		}
		if err := pool.SetBuildCatalog(account, []aistudio.Model{chat}); err != nil {
			t.Fatal(err)
		}
		if text, err := runInlineImageRequest(t, service, "req-timing-build", account); err != nil || text != "hello" {
			t.Fatalf("Build 通道：text=%q err=%v", text, err)
		}
		if calls := upstream.called(); len(calls) != 1 || calls[0] != account+"/"+string(aistudio.ChannelBuild) {
			t.Fatalf("上游生成调用 = %v，期望在 Build 通道", calls)
		}
		if logs := inlineDoneLogs(service.requests, account); len(logs) != 1 || !plain.MatchString(logs[0]) {
			t.Fatalf("“内联附件处理完成” = %q，期望 1 条、不带分项耗时", logs)
		}
	})
}

// TestInlineMediaTimingFields 分项耗时的写法：没有上传（Uploaded 为 0）时为空；各项按毫秒取整，不到 0.5ms 写 0s
func TestInlineMediaTimingFields(t *testing.T) {
	if got := inlineMediaTimingFields(aistudio.InlineMediaTiming{Token: time.Second}); got != "" {
		t.Fatalf("没有上传时应为空，实际 %q", got)
	}
	got := inlineMediaTimingFields(aistudio.InlineMediaTiming{
		Token: 1500 * time.Microsecond, Upload: 2*time.Second + 340*time.Millisecond, Bind: 400 * time.Microsecond, Uploaded: 3,
	})
	if want := " | 换token=2ms | 上传=2.34s | 绑定=0s"; got != want {
		t.Fatalf("分项耗时 = %q，期望 %q", got, want)
	}
}
