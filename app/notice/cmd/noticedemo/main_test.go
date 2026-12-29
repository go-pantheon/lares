package main

import (
	"bytes"
	"context"
	"testing"
	"time"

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
