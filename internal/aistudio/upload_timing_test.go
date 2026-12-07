package aistudio

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

// slowDriveTransport 在 driveTokenTransport 上让换 token（GenerateAccessToken）与每个 Drive 上传各多等一段时间，用来核对分项耗时
type slowDriveTransport struct {
	*driveTokenTransport
	tokenDelay  time.Duration
	uploadDelay time.Duration
}

func (transport *slowDriveTransport) Do(ctx context.Context, request RPCRequest) (*RPCResponse, error) {
	time.Sleep(transport.tokenDelay)
	return transport.driveTokenTransport.Do(ctx, request)
}

func (transport *slowDriveTransport) UploadDrive(ctx context.Context, accountID string, token string, request UploadRequest) (FileRef, error) {
	time.Sleep(transport.uploadDelay)
	return transport.driveTokenTransport.UploadDrive(ctx, accountID, token, request)
}

// TestInlineMediaTimingRecordedOnUpload 附件上传成功、改写为 Drive 文件引用时，挂在 context 上的记录写入换 token、上传与绑定的分项耗时
// 与附件数；context 上没有记录时照常上传
func TestInlineMediaTimingRecordedOnUpload(t *testing.T) {
	const accountID = "timing@example.com"
	const tokenDelay, uploadDelay = 30 * time.Millisecond, 50 * time.Millisecond
	service, tokens := driveTestService(t, accountID)
	service.client.transport = &slowDriveTransport{driveTokenTransport: tokens, tokenDelay: tokenDelay, uploadDelay: uploadDelay}
	lease, err := service.pool.AcquireFor(context.Background(), AccountSelection{AccountID: accountID})
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()

	var timing InlineMediaTiming
	rewritten, temporary, err := service.UploadInlineMediaToLease(
		ContextWithInlineMediaTiming(context.Background(), &timing), lease, twoInlineImages(), nil,
	)
	if err != nil {
		t.Fatalf("内联附件处理返回错误: %v", err)
	}
	if part := rewritten[0].Parts[1]; part.InlineData != nil || part.File == nil {
		t.Fatalf("附件应改写为 Drive 文件引用，实际 %+v", part)
	}
	if err := temporary.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if timing.Uploaded != 2 {
		t.Fatalf("Uploaded = %d，期望 2", timing.Uploaded)
	}
	if timing.Token < tokenDelay {
		t.Fatalf("换 token 耗时 %s，应不少于换 token 的等待 %s", timing.Token, tokenDelay)
	}
	if timing.Upload < uploadDelay {
		t.Fatalf("上传耗时 %s，应不少于上传的等待 %s", timing.Upload, uploadDelay)
	}
	if timing.Bind <= 0 {
		t.Fatalf("绑定耗时 %s，应已写入", timing.Bind)
	}

	// context 上没有记录：照常上传，不出错
	rewritten, temporary, err = service.UploadInlineMediaToLease(context.Background(), lease, twoInlineImages(), nil)
	if err != nil || rewritten[0].Parts[2].File == nil {
		t.Fatalf("没有记录时应照常上传：err=%v 内容=%+v", err, rewritten)
	}
	if err := temporary.Cleanup(); err != nil {
		t.Fatal(err)
	}
}

// TestInlineMediaTimingNotRecordedWithoutUpload 没有真的上传时不写分项耗时（Uploaded 保持 0）：Build 通道直接携带附件、Drive 未授权（401）、
// 记着 Drive 不可用（记忆命中，不换 token）、存储空间已满、上传失败
func TestInlineMediaTimingNotRecordedWithoutUpload(t *testing.T) {
	ctx := context.Background()
	expectNone := func(t *testing.T, step string, timing InlineMediaTiming) {
		t.Helper()
		if timing != (InlineMediaTiming{}) {
			t.Fatalf("%s：不应写分项耗时，实际 %+v", step, timing)
		}
	}

	t.Run("Build 通道", func(t *testing.T) {
		const accountID = "timing-build@example.com"
		service, transport := driveTestService(t, accountID)
		lease, err := service.pool.AcquireFor(ctx, AccountSelection{AccountID: accountID})
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Release()
		lease.channel = ChannelBuild
		defer func() { lease.channel = "" }()
		var timing InlineMediaTiming
		contents, blob := inlineImageContents()
		rewritten, _, err := service.UploadInlineMediaToLease(ContextWithInlineMediaTiming(ctx, &timing), lease, contents, nil)
		if err != nil || rewritten[0].Parts[1].InlineData != blob {
			t.Fatalf("Build 通道应原样返回：err=%v 内容=%+v", err, rewritten)
		}
		if calls := transport.tokenCalls(accountID); calls != 0 {
			t.Fatalf("Build 通道不应换 token，实际 %d 次", calls)
		}
		expectNone(t, "Build 通道", timing)
	})

	t.Run("Drive 未授权与记忆命中", func(t *testing.T) {
		const accountID = "timing-denied@example.com"
		service, transport := driveTestService(t, accountID)
		transport.deny(accountID, driveMissingCredential)
		lease, err := service.pool.AcquireFor(ctx, AccountSelection{AccountID: accountID})
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Release()
		for index, step := range []string{"Drive 未授权（401）", "记着 Drive 不可用（记忆命中）"} {
			var timing InlineMediaTiming
			contents, blob := inlineImageContents()
			rewritten, _, err := service.UploadInlineMediaToLease(ContextWithInlineMediaTiming(ctx, &timing), lease, contents, nil)
			if err != nil || rewritten[0].Parts[1].InlineData != blob {
				t.Fatalf("%s：应保留 inline data：err=%v 内容=%+v", step, err, rewritten)
			}
			if calls := transport.tokenCalls(accountID); calls != 1 {
				t.Fatalf("%s：GenerateAccessToken 累计 %d 次，期望 1 次（第 %d 次调用）", step, calls, index+1)
			}
			expectNone(t, step, timing)
		}
	})

	t.Run("存储空间已满与上传失败", func(t *testing.T) {
		for _, item := range []struct {
			name    string
			err     error
			wantErr bool
		}{
			{"存储空间已满", &RPCError{Method: "DriveUpload", StatusCode: http.StatusForbidden, Message: driveStorageFullBody}, false},
			{"上传失败", &RPCError{Method: "DriveUpload", StatusCode: http.StatusInternalServerError, Message: "backend error"}, true},
		} {
			t.Run(item.name, func(t *testing.T) {
				const accountID = "timing-full@example.com"
				service, transport := driveFullTestService(t, accountID)
				transport.fail("inline-media-2", item.err)
				lease, err := service.pool.AcquireFor(ctx, AccountSelection{AccountID: accountID})
				if err != nil {
					t.Fatal(err)
				}
				defer lease.Release()
				var timing InlineMediaTiming
				_, temporary, err := service.UploadInlineMediaToLease(ContextWithInlineMediaTiming(ctx, &timing), lease, twoInlineImages(), nil)
				if (err != nil) != item.wantErr {
					t.Fatalf("返回错误 %v，期望有错误=%t", err, item.wantErr)
				}
				if err == nil {
					if cleanupErr := temporary.Cleanup(); cleanupErr != nil {
						t.Fatal(cleanupErr)
					}
				} else if !errors.As(err, new(*RPCError)) {
					t.Fatalf("错误应带上传的 RPC 错误：%v", err)
				}
				if transport.uploadAttempts() != 2 {
					t.Fatalf("两份附件都应尝试上传，实际 %d 次", transport.uploadAttempts())
				}
				expectNone(t, item.name, timing)
			})
		}
	})
}
