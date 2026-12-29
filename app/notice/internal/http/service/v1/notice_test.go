package v1

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/middleware/recovery"
	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/fabrica-net/http/protohttp"
	"github.com/go-pantheon/lares/app/notice/internal/http/biz"
	interfacev1 "github.com/go-pantheon/lares/gen/api/server/notice/interface/notice/v1"
	"github.com/go-pantheon/lares/internal/admission"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type stubNoticeRepo struct {
	list      []*biz.Notice
	err       error
	panicVal  any
	callCount int
}

func (r *stubNoticeRepo) NoticeList(context.Context, time.Time) ([]*biz.Notice, error) {
	r.callCount++

	if r.panicVal != nil {
		panic(r.panicVal)
	}

	return r.list, r.err
}

type noticeLogEntry struct {
	Level        string `json:"level"`
	Msg          string `json:"msg"`
	Module       string `json:"module"`
	NoticeResult string `json:"notice_result"`
}

func parseNoticeResultLogs(t *testing.T, raw string) []noticeLogEntry {
	t.Helper()

	var results []noticeLogEntry

	for line := range strings.SplitSeq(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}

		var entry noticeLogEntry

		require.NoError(t, json.Unmarshal([]byte(line), &entry))

		if entry.NoticeResult != "" {
			results = append(results, entry)
		}
	}

	return results
}

func TestNoticeListObservabilityAndCompatibility(t *testing.T) {
	t.Parallel()

	const secret = "synthetic-notice-secret-marker"

	var logs bytes.Buffer

	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	repo := &stubNoticeRepo{}
	svc := NewNoticeInterface(logger, biz.NewNoticeUseCase(repo, logger))

	// 1. Normal empty result.
	emptyReply, err := svc.NoticeList(t.Context(), &interfacev1.NoticeListRequest{})
	require.NoError(t, err)
	require.Equal(t, interfacev1.NoticeListResponse_CODE_SUCCEEDED, emptyReply.Code)
	require.Empty(t, emptyReply.List)

	entries := parseNoticeResultLogs(t, logs.String())
	require.Len(t, entries, 1)
	require.Equal(t, noticeLogEntry{
		Level:        "INFO",
		Msg:          "notice list",
		Module:       "notice/interface/v1/notice",
		NoticeResult: "empty",
	}, entries[0])

	// 2. Store error returns identical compatible payload and logs store_error at ERROR without raw error.
	logs.Reset()

	repo.err = xerrors.APIDBFailed(secret).WithMetadata(map[string]string{"dsn": secret}).WithCause(errors.New(secret))

	errReply, err := svc.NoticeList(t.Context(), &interfacev1.NoticeListRequest{})
	require.NoError(t, err)
	require.True(t, proto.Equal(emptyReply, errReply))
	require.NotContains(t, logs.String(), secret)

	entries = parseNoticeResultLogs(t, logs.String())
	require.Len(t, entries, 1)
	require.Equal(t, noticeLogEntry{
		Level:        "ERROR",
		Msg:          "notice list failed",
		Module:       "notice/interface/v1/notice",
		NoticeResult: "store_error",
	}, entries[0])

	// 3. Error takes priority even if repo also returns non-empty items.
	logs.Reset()

	repo.list = []*biz.Notice{{Title: secret, Content: secret}}

	errWithListReply, err := svc.NoticeList(t.Context(), &interfacev1.NoticeListRequest{})
	require.NoError(t, err)
	require.True(t, proto.Equal(emptyReply, errWithListReply))
	require.NotContains(t, logs.String(), secret)

	entries = parseNoticeResultLogs(t, logs.String())
	require.Len(t, entries, 1)
	require.Equal(t, noticeLogEntry{
		Level:        "ERROR",
		Msg:          "notice list failed",
		Module:       "notice/interface/v1/notice",
		NoticeResult: "store_error",
	}, entries[0])

	// 4. Recovery to available data logs available at INFO without leaking notice body/title.
	logs.Reset()

	repo.err = nil

	availReply, err := svc.NoticeList(t.Context(), &interfacev1.NoticeListRequest{})
	require.NoError(t, err)
	require.Equal(t, interfacev1.NoticeListResponse_CODE_SUCCEEDED, availReply.Code)
	require.Len(t, availReply.List, 1)
	require.Equal(t, secret, availReply.List[0].Title)
	require.Equal(t, secret, availReply.List[0].Content)
	require.NotContains(t, logs.String(), secret)

	entries = parseNoticeResultLogs(t, logs.String())
	require.Len(t, entries, 1)
	require.Equal(t, noticeLogEntry{
		Level:        "INFO",
		Msg:          "notice list",
		Module:       "notice/interface/v1/notice",
		NoticeResult: "available",
	}, entries[0])
}

func TestNoticeListNoFalseResultOnPanic(t *testing.T) {
	t.Parallel()

	const secret = "synthetic-panic-marker"

	for _, tc := range []struct {
		name string
		repo *stubNoticeRepo
	}{
		{
			name: "repo_panic",
			repo: &stubNoticeRepo{panicVal: secret},
		},
		{
			name: "dto_conversion_panic",
			repo: &stubNoticeRepo{list: []*biz.Notice{nil}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var logs bytes.Buffer

			logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
			svc := NewNoticeInterface(logger, biz.NewNoticeUseCase(tc.repo, logger))

			require.Panics(t, func() {
				_, _ = svc.NoticeList(t.Context(), &interfacev1.NoticeListRequest{})
			})
			require.Empty(t, parseNoticeResultLogs(t, logs.String()))
			require.NotContains(t, logs.String(), secret)
		})
	}
}

func TestNoticeListLogLevelVisibility(t *testing.T) {
	t.Parallel()

	var logs bytes.Buffer

	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	repo := &stubNoticeRepo{}
	svc := NewNoticeInterface(logger, biz.NewNoticeUseCase(repo, logger))

	// Normal empty and available INFO logs are hidden when level is WARN.
	_, err := svc.NoticeList(t.Context(), &interfacev1.NoticeListRequest{})
	require.NoError(t, err)
	require.Empty(t, parseNoticeResultLogs(t, logs.String()))

	repo.list = []*biz.Notice{{Title: "title", Content: "body"}}
	_, err = svc.NoticeList(t.Context(), &interfacev1.NoticeListRequest{})
	require.NoError(t, err)
	require.Empty(t, parseNoticeResultLogs(t, logs.String()))

	// Store error remains visible at ERROR even when INFO is filtered out.
	repo.err = errors.New("synthetic-warn-filter-error")
	_, err = svc.NoticeList(t.Context(), &interfacev1.NoticeListRequest{})
	require.NoError(t, err)

	entries := parseNoticeResultLogs(t, logs.String())
	require.Len(t, entries, 1)
	require.Equal(t, "ERROR", entries[0].Level)
	require.Equal(t, "notice list failed", entries[0].Msg)
	require.Equal(t, "store_error", entries[0].NoticeResult)
}

func TestNoticeListHTTPRejectionRecoveryAndClientIsolation(t *testing.T) {
	t.Parallel()

	const (
		secret       = "synthetic-store-secret"
		clientMarker = "synthetic-client-marker"
	)

	var logs bytes.Buffer

	serviceLogger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	repo := &stubNoticeRepo{}
	svc := NewNoticeInterface(serviceLogger, biz.NewNoticeUseCase(repo, serviceLogger))
	gate := admission.NewNotice()

	srv := khttp.NewServer(
		protohttp.JSON,
		khttp.Filter(gate.Filter),
		khttp.Middleware(middleware.Chain(
			recovery.Recovery(recovery.WithLogger(discardLogger)),
		)),
	)
	interfacev1.RegisterNoticeInterfaceHTTPServer(srv, svc)

	doGet := func() *httptest.ResponseRecorder {
		t.Helper()

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/notices/v1/list?marker="+clientMarker, nil)
		req.Header.Set("X-Client-Marker", clientMarker)

		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		return rec
	}

	// 1. Admission rejected (503): must not emit any business notice_result.
	rec := doGet()
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Zero(t, repo.callCount)
	require.Empty(t, parseNoticeResultLogs(t, logs.String()))

	// 2. Ready + panic recovery (500): must not emit any business notice_result.
	gate.Refresh(time.Now(), true)

	repo.panicVal = secret
	rec = doGet()
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Empty(t, parseNoticeResultLogs(t, logs.String()))
	require.NotContains(t, logs.String(), secret)
	require.NotContains(t, logs.String(), clientMarker)

	// 3. Empty vs store_error produce identical HTTP 200 payload, distinct notice_result, and no leaks.
	repo.panicVal = nil

	logs.Reset()

	emptyRec := doGet()
	require.Equal(t, http.StatusOK, emptyRec.Code)
	emptyLogs := parseNoticeResultLogs(t, logs.String())
	require.Len(t, emptyLogs, 1)
	require.Equal(t, "empty", emptyLogs[0].NoticeResult)
	require.NotContains(t, logs.String(), clientMarker)

	logs.Reset()

	repo.err = errors.New(secret)
	errRec := doGet()
	require.Equal(t, http.StatusOK, errRec.Code)
	require.JSONEq(t, emptyRec.Body.String(), errRec.Body.String())
	errLogs := parseNoticeResultLogs(t, logs.String())
	require.Len(t, errLogs, 1)
	require.Equal(t, "ERROR", errLogs[0].Level)
	require.Equal(t, "notice list failed", errLogs[0].Msg)
	require.Equal(t, "store_error", errLogs[0].NoticeResult)
	require.NotContains(t, logs.String(), secret)
	require.NotContains(t, logs.String(), clientMarker)
	require.NotContains(t, errRec.Body.String(), secret)

	// 4. Recovery to available data.
	logs.Reset()

	repo.err = nil
	repo.list = []*biz.Notice{{Title: secret, Content: secret}}
	availRec := doGet()
	require.Equal(t, http.StatusOK, availRec.Code)
	availLogs := parseNoticeResultLogs(t, logs.String())
	require.Len(t, availLogs, 1)
	require.Equal(t, "INFO", availLogs[0].Level)
	require.Equal(t, "available", availLogs[0].NoticeResult)
	require.NotContains(t, logs.String(), secret)
	require.NotContains(t, logs.String(), clientMarker)
}
