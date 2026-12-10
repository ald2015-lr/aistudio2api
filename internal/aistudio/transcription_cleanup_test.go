package aistudio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

// 转录与上传回滚清理临时 Drive 文件时 DriveDelete 返回 404（文件已经不在）按已删除处理（v0.3.18/v0.3.19 评估的第 6 项，照原项目 v0.3.18）的测试

// cleanupLog 把默认 slog 换成写进缓冲区的 JSON 日志，测试结束时换回
type cleanupLog struct {
	buffer bytes.Buffer
}

func captureCleanupLog(t *testing.T) *cleanupLog {
	t.Helper()
	log := &cleanupLog{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log.buffer, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return log
}

// warnings 返回账户 accountID 的消息为 message 的 WARN 日志条数
func (log *cleanupLog) warnings(message string, accountID string) int {
	count := 0
	for _, line := range strings.Split(log.buffer.String(), "\n") {
		var entry map[string]any
		if json.Unmarshal([]byte(line), &entry) == nil && entry["level"] == "WARN" && entry["msg"] == message && entry["account"] == accountID {
			count++
		}
	}
	return count
}

// transcriptionCleanupService 返回一个账户的号池服务：上传、删除走 driveTokenTransport，GenerateContent 由 generate 返回
func transcriptionCleanupService(t *testing.T, accountID string, generate func() (*RPCResponse, error)) (*PooledService, *driveTokenTransport) {
	t.Helper()
	service, transport := driveTestService(t, accountID)
	model := Model{ID: ceilingModel, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true, "transcription_output": true}}
	service.client.catalogs[accountID] = modelCatalog{
		models: []Model{model}, entries: map[string]modelEntry{model.ID: {model: model, defaults: GenerationDefaults{MaxOutputTokens: 8192}}},
	}
	service.client.protected = ProtectedTransportFunc(func(context.Context, GenerateRequest, RPCRequest) (*RPCResponse, error) {
		return generate()
	})
	return service, transport
}

func transcribeOnce(service *PooledService) (TranscriptionResult, error) {
	audio := []byte("RIFF0000WAVE")
	return service.Transcribe(context.Background(), TranscriptionRequest{
		Model: ceilingModel, Name: "a.wav", MIME: "audio/wav", Size: int64(len(audio)), Reader: bytes.NewReader(audio),
	})
}

// transcriptionModelVerified 返回账户的运行态里 ceilingModel 是否已记为可用（后台写入，WaitBackground 之后读）
func transcriptionModelVerified(t *testing.T, service *PooledService, accountID string) bool {
	t.Helper()
	service.pool.WaitBackground()
	service.pool.mu.Lock()
	runtimePath := service.pool.byID[accountID].RuntimePath
	service.pool.mu.Unlock()
	state, err := readRuntime(runtimePath)
	if err != nil {
		t.Fatal(err)
	}
	return state.ModelAccess[ceilingModel].State == ModelAccessVerified
}

// TestTranscribeCleanupDriveNotFound 生成成功、清理临时文件时 DriveDelete 返回 404：返回转录结果、没有错误，模型记为可用，不写回收失败；
// 返回 500 时照旧以 cleanup 阶段的错误结束（不换号），模型不记为可用
func TestTranscribeCleanupDriveNotFound(t *testing.T) {
	log := captureCleanupLog(t)
	for _, test := range []struct {
		name      string
		deleteErr error
		wantErr   bool
	}{
		{name: "404", deleteErr: &RPCError{Method: "DriveDelete", StatusCode: http.StatusNotFound, Message: "File not found"}},
		{name: "500", deleteErr: &RPCError{Method: "DriveDelete", StatusCode: http.StatusInternalServerError}, wantErr: true},
		{name: "别的方法的 404", deleteErr: &RPCError{Method: "DriveDownload", StatusCode: http.StatusNotFound}, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			accountID := "cleanup-" + strings.ReplaceAll(test.name, " ", "-") + "@example.com"
			service, transport := transcriptionCleanupService(t, accountID, streamResponse(regenStream("", regenTextFrame, regenStopFrame)))
			transport.deleteErr = test.deleteErr
			result, err := transcribeOnce(service)
			if result.Text != "hi" || transport.deletes != 1 {
				t.Fatalf("转录结果 %q、删除 %d 次，期望 \"hi\"、1 次", result.Text, transport.deletes)
			}
			var stageError *transcriptionStageError
			if test.wantErr {
				if !errors.As(err, &stageError) || stageError.stage != "cleanup" {
					t.Fatalf("应以 cleanup 阶段的错误结束，实际 %v", err)
				}
				if transcriptionModelVerified(t, service, accountID) {
					t.Fatal("清理失败时不应记模型可用")
				}
				return
			}
			if err != nil {
				t.Fatalf("404 应按已删除处理，实际 %v", err)
			}
			if !transcriptionModelVerified(t, service, accountID) {
				t.Fatal("转录成功后应记模型可用")
			}
			if count := log.warnings("转录临时文件回收失败", accountID); count != 0 {
				t.Fatalf("不应写回收失败，实际 %d 条", count)
			}
		})
	}
}

// TestTranscribeGenerateFailureCleanupNotFound 生成失败、清理时 DriveDelete 返回 404：返回生成的错误，不写“转录临时文件回收失败”；
// 返回 500 时照旧写一条
func TestTranscribeGenerateFailureCleanupNotFound(t *testing.T) {
	log := captureCleanupLog(t)
	generateErr := errors.New("upstream generate failed")
	for _, test := range []struct {
		name      string
		deleteErr error
		warnings  int
	}{
		{name: "404", deleteErr: &RPCError{Method: "DriveDelete", StatusCode: http.StatusNotFound}},
		{name: "500", deleteErr: &RPCError{Method: "DriveDelete", StatusCode: http.StatusInternalServerError}, warnings: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			accountID := "generate-fail-" + test.name + "@example.com"
			service, transport := transcriptionCleanupService(t, accountID, func() (*RPCResponse, error) { return nil, generateErr })
			transport.deleteErr = test.deleteErr
			_, err := transcribeOnce(service)
			var stageError *transcriptionStageError
			if !errors.Is(err, generateErr) || !errors.As(err, &stageError) || stageError.stage != "generate" {
				t.Fatalf("应返回生成的错误，实际 %v", err)
			}
			if transport.deletes != 1 {
				t.Fatalf("删除 %d 次，期望 1 次", transport.deletes)
			}
			if count := log.warnings("转录临时文件回收失败", accountID); count != test.warnings {
				t.Fatalf("回收失败日志 %d 条，期望 %d 条", count, test.warnings)
			}
		})
	}
}

// TestUploadRollbackCleanupNotFound 上传成功但绑定资源失败时回滚删除 Drive 文件：DriveDelete 返回 404 不写“Drive 文件回收失败”，
// 返回 500 照旧写一条；上传的错误都是绑定失败
func TestUploadRollbackCleanupNotFound(t *testing.T) {
	log := captureCleanupLog(t)
	for _, test := range []struct {
		name      string
		deleteErr error
		warnings  int
	}{
		{name: "404", deleteErr: &RPCError{Method: "DriveDelete", StatusCode: http.StatusNotFound}},
		{name: "500", deleteErr: &RPCError{Method: "DriveDelete", StatusCode: http.StatusInternalServerError}, warnings: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			owner, uploader := "owner-"+test.name+"@example.com", "uploader-"+test.name+"@example.com"
			service, transport := driveTestService(t, owner, uploader)
			transport.deleteErr = test.deleteErr
			// 上游给出的第一个文件 ID 已绑定在另一个账户上：绑定资源失败，上传回滚删除这个文件
			lease, err := service.pool.AcquireFor(context.Background(), AccountSelection{AccountID: owner})
			if err != nil {
				t.Fatal(err)
			}
			bindErr := lease.BindFileResource(context.Background(), FileRef{ID: "drive-file-1", Name: "a.txt", MIME: "text/plain"}, 3, "user_data")
			if releaseErr := lease.Release(); bindErr != nil || releaseErr != nil {
				t.Fatal(bindErr, releaseErr)
			}
			_, err = service.UploadFile(context.Background(), UploadRequest{
				AccountID: uploader, Name: "b.txt", MIME: "text/plain", Size: 3, Reader: strings.NewReader("abc"), Purpose: "user_data",
			})
			if err == nil || !strings.Contains(err.Error(), "已绑定账户") {
				t.Fatalf("应以绑定失败结束，实际 %v", err)
			}
			if transport.deletes != 1 {
				t.Fatalf("删除 %d 次，期望回滚删除 1 次", transport.deletes)
			}
			if count := log.warnings("Drive 文件回收失败", uploader); count != test.warnings {
				t.Fatalf("回收失败日志 %d 条，期望 %d 条", count, test.warnings)
			}
		})
	}
}
