package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"testing"
	"time"

	interfacev1 "github.com/go-pantheon/lares/gen/api/server/notice/interface/notice/v1"
	"github.com/stretchr/testify/require"
)

func TestNoticeDemo(t *testing.T) {
	t.Parallel()

	var badOut bytes.Buffer

	require.Error(t, run(t.Context(), []string{"unexpected"}, &badOut))
	require.Empty(t, badOut.String())

	var out bytes.Buffer

	require.NoError(t, run(t.Context(), nil, &out))

	text := out.String()
	require.Contains(t, text, "未就绪时 HTTP 公告查询与 gRPC 管理读均被拒绝")
	require.Contains(t, text, "健康探测恢复后 HTTP 公告查询与 gRPC 管理读均成功")
	require.Contains(t, text, "日志脱敏核对通过")
	require.Contains(t, text, "公告空表、查询失败与恢复核对通过\n")
	require.Contains(t, text, "关闭连接后状态为 drained")
	require.True(t, bytes.HasSuffix(out.Bytes(), []byte("NOTICE_OK\n")))
}

func TestCheckSanitizedLogs(t *testing.T) {
	t.Parallel()

	require.Error(t, checkSanitizedLogs("", demoPayloadMarker))
	require.Error(t, checkSanitizedLogs("   \n", demoPayloadMarker))
	require.Error(t, checkSanitizedLogs(`{"msg":"err","detail":"`+demoHTTPRawMarker+`"}`, demoPayloadMarker, demoHTTPRawMarker))
	require.NoError(t, checkSanitizedLogs(`{"kind":"server","operation":"/notices/v1/list","code":200}`, demoPayloadMarker, demoHTTPRawMarker))
	require.Error(t, checkSanitizedText("HTTP 错误响应", `{"message":"`+demoHTTPPanicMarker+`"}`, demoHTTPPanicMarker))
	require.NoError(t, checkSanitizedText("HTTP 错误响应", `{"message":"notice request failed"}`, demoHTTPPanicMarker))
}

func TestNoticeResultLogAssertions(t *testing.T) {
	t.Parallel()

	emptyLine := `{"level":"INFO","msg":"notice list","module":"notice/interface/v1/notice","notice_result":"empty"}`
	errLine := `{"level":"ERROR","msg":"notice list failed","module":"notice/interface/v1/notice","notice_result":"store_error"}`
	availLine := `{"level":"INFO","msg":"notice list","module":"notice/interface/v1/notice","notice_result":"available"}`

	require.NoError(t, expectSingleNoticeResult(emptyLine, "INFO", "empty", ""))
	require.NoError(t, expectSingleNoticeResult(errLine, "ERROR", "store_error", "notice list failed"))
	require.NoError(t, expectSingleNoticeResult(availLine, "INFO", "available", ""))
	require.NoError(t, expectNoNoticeResult(`{"level":"INFO","msg":"server request","code":503}`))

	require.Error(t, expectSingleNoticeResult("", "INFO", "empty", ""))
	require.Error(t, expectSingleNoticeResult(emptyLine+"\n"+availLine, "INFO", "empty", ""))
	require.Error(t, expectSingleNoticeResult(emptyLine, "ERROR", "store_error", "notice list failed"))
	require.Error(t, expectSingleNoticeResult(`{"level":"INFO","msg":"notice list failed","module":"notice/interface/v1/notice","notice_result":"store_error"}`, "ERROR", "store_error", "notice list failed"))
	require.Error(t, expectSingleNoticeResult(`{"level":"ERROR","msg":"wrong msg","module":"notice/interface/v1/notice","notice_result":"store_error"}`, "ERROR", "store_error", "notice list failed"))
	require.Error(t, expectNoNoticeResult(errLine))
}

func TestNoticeListWarnLevelHidesInfoKeepsStoreError(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	h, err := startHarnessWithLevel(ctx, slog.LevelWarn)
	require.NoError(t, err)

	defer func() {
		require.NoError(t, h.close())
	}()

	h.gate.Refresh(time.Now(), true)

	// Empty normal query: INFO is filtered out at WARN level.
	h.repo.setNotices()
	offset := h.logs.len()
	reply, body, err := h.getNoticeList(ctx, "/notices/v1/list?token="+demoQueryMarker)
	require.NoError(t, err)
	require.Equal(t, interfacev1.NoticeListResponse_CODE_SUCCEEDED, reply.Code)
	require.Empty(t, reply.List)
	require.NoError(t, checkSanitizedText("HTTP 空表响应", string(body), demoClientMarker, demoQueryMarker))
	require.NoError(t, expectNoNoticeResult(h.logs.since(offset)))

	// Available normal query: INFO is still filtered out at WARN level.
	h.repo.setNotices(defaultDemoNotice())
	offset = h.logs.len()
	reply, _, err = h.getNoticeList(ctx, "/notices/v1/list")
	require.NoError(t, err)
	require.Equal(t, interfacev1.NoticeListResponse_CODE_SUCCEEDED, reply.Code)
	require.Len(t, reply.List, 1)
	require.NoError(t, expectNoNoticeResult(h.logs.since(offset)))

	// Store error: compatible 200 empty response, ERROR log still visible at WARN level.
	h.repo.setErrors(errors.New("warn-level: "+demoStoreErrMarker), nil)
	offset = h.logs.len()
	reply, body, err = h.getNoticeList(ctx, "/notices/v1/list")
	require.NoError(t, err)
	require.Equal(t, interfacev1.NoticeListResponse_CODE_SUCCEEDED, reply.Code)
	require.Empty(t, reply.List)
	require.NoError(t, checkSanitizedText("HTTP 存储失败响应", string(body), demoStoreErrMarker, demoPayloadMarker, demoClientMarker))

	delta := h.logs.since(offset)
	require.NoError(t, expectSingleNoticeResult(delta, "ERROR", "store_error", "notice list failed"))
	require.NoError(t, checkSanitizedText("WARN 级别错误日志", delta, demoStoreErrMarker, demoPayloadMarker, demoClientMarker))

	// Admission rejection (503) still emits no notice_result.
	h.gate.Refresh(time.Now(), false)
	offset = h.logs.len()
	code, _, err := h.httpGetWithHeader(ctx, h.httpClient, "/notices/v1/list", demoClientMarker)
	require.NoError(t, err)
	require.Equal(t, http.StatusServiceUnavailable, code)
	require.NoError(t, expectNoNoticeResult(h.logs.since(offset)))
}

func TestNoticeDemoDrainCancelFails(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	h, err := startHarness(ctx)
	require.NoError(t, err)

	defer func() {
		require.NoError(t, h.close())
	}()

	h.gate.Refresh(time.Now(), true)
	require.NoError(t, h.expectHealthyReads(ctx, "/notices/v1/list"))
	require.GreaterOrEqual(t, h.gate.Status().Connections, 2)

	stopCtx, stopCancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer stopCancel()

	// Connections stay open, so Stop must fail non-nil when the deadline expires.
	require.Error(t, h.gate.Stop(stopCtx))
	require.Equal(t, "failed", h.gate.Status().State)
}
