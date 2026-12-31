package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/transport"
	kgrpc "github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	adminbiz "github.com/go-pantheon/lares/app/account/internal/admin/biz"
	adminsvc "github.com/go-pantheon/lares/app/account/internal/admin/service/v1"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	adminv1 "github.com/go-pantheon/lares/gen/api/server/account/admin/account/v1"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

const grpcPrivacyMarker = "synthetic-grpc-marker"

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncLogBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.buf.Reset()
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

type grpcPrivacyAdminRepo struct {
	mu      sync.Mutex
	err     error
	panicAt bool
}

func (r *grpcPrivacyAdminRepo) GetList(_ context.Context, _, _ int64, _ *adminbiz.Account) ([]*adminbiz.Account, error) {
	r.mu.Lock()
	err := r.err
	panicAt := r.panicAt
	r.mu.Unlock()

	if panicAt {
		panic(grpcPrivacyMarker)
	}

	if err != nil {
		return nil, err
	}

	return []*adminbiz.Account{{
		Id:        101,
		IdStr:     "101",
		Name:      grpcPrivacyMarker,
		AppleId:   "apple-" + grpcPrivacyMarker,
		GoogleId:  "google-" + grpcPrivacyMarker,
		CreatedAt: time.Unix(1000, 0),
	}}, nil
}

func (r *grpcPrivacyAdminRepo) Count(context.Context, *adminbiz.Account) (int64, error) {
	return 1, nil
}

func (r *grpcPrivacyAdminRepo) GetById(_ context.Context, id int64) (*adminbiz.Account, error) {
	r.mu.Lock()
	err := r.err
	panicAt := r.panicAt
	r.mu.Unlock()

	if panicAt {
		panic(grpcPrivacyMarker)
	}

	if err != nil {
		return nil, err
	}

	return &adminbiz.Account{
		Id:        id,
		IdStr:     "101",
		Name:      grpcPrivacyMarker,
		CreatedAt: time.Unix(1000, 0),
	}, nil
}

func parseJSONLogLines(t *testing.T, raw string) []map[string]any {
	t.Helper()

	var records []map[string]any

	for line := range strings.SplitSeq(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}

		var rec map[string]any

		require.NoError(t, json.Unmarshal([]byte(line), &rec))
		records = append(records, rec)
	}

	return records
}

func assertNoSensitiveKeys(t *testing.T, rec map[string]any) {
	t.Helper()

	for _, forbidden := range []string{"args", "error", "reason", "stack", "panic", "request"} {
		_, exists := rec[forbidden]
		require.False(t, exists, "unexpected sensitive log field %q", forbidden)
	}
}

func TestAccountGRPCPrivacy(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	logs := &syncLogBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	repo := &grpcPrivacyAdminRepo{}
	adm := adminsvc.NewAccountAdmin(logger, adminbiz.NewAccountUseCase(repo, logger))

	reg := prometheus.NewRegistry()
	a := NewAdmission()
	a.sli = newSLIRecorder(reg)

	gs := NewGRPCServerWithCallers(&conf.Server{Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"}}, logger, adm, a, mustLoopbackAdminCallers(t))
	gu, err := gs.Endpoint()
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { done <- gs.Start(ctx) }()

	defer func() {
		stop, cancelStop := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelStop()
		require.NoError(t, gs.Stop(stop))
		require.NoError(t, <-done)
	}()

	conn, err := grpc.NewClient("passthrough:///"+gu.Host, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)

	defer func() { require.NoError(t, conn.Close()) }()

	client := adminv1.NewAccountAdminClient(conn)

	// 1. Admission rejected before ready preserves Unavailable.
	_, err = client.List(ctx, &adminv1.ListRequest{
		Page:      1,
		PageSize:  10,
		Condition: &adminv1.ListCondition{Name: grpcPrivacyMarker},
	})
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.NotContains(t, logs.String(), grpcPrivacyMarker)

	a.Refresh(time.Now(), true)

	// 2. Normal request succeeds with original response and logs summary only.
	logs.Reset()

	resp, err := client.List(ctx, &adminv1.ListRequest{
		Page:     1,
		PageSize: 10,
		Condition: &adminv1.ListCondition{
			Name:     grpcPrivacyMarker,
			AppleId:  "apple-" + grpcPrivacyMarker,
			GoogleId: "google-" + grpcPrivacyMarker,
		},
	})
	require.NoError(t, err)
	require.Len(t, resp.Accounts, 1)
	require.Equal(t, grpcPrivacyMarker, resp.Accounts[0].Name)
	require.NotContains(t, logs.String(), grpcPrivacyMarker)

	records := parseJSONLogLines(t, logs.String())
	require.Len(t, records, 1)
	require.Equal(t, "INFO", records[0]["level"])
	require.Equal(t, "server request", records[0]["msg"])
	require.Equal(t, "server", records[0]["kind"])
	require.Equal(t, "grpc", records[0]["component"])
	require.Equal(t, adminv1.OperationAccountAdminList, records[0]["operation"])
	require.EqualValues(t, 200, records[0]["code"])
	require.Contains(t, records[0], "latency")
	assertNoSensitiveKeys(t, records[0])

	// 3. Business parameter rejection preserves InvalidArgument and logs sanitized summary.
	logs.Reset()

	_, err = client.List(ctx, &adminv1.ListRequest{
		Page:      1,
		PageSize:  9999999,
		Condition: &adminv1.ListCondition{Name: grpcPrivacyMarker},
	})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.NotContains(t, logs.String(), grpcPrivacyMarker)

	records = parseJSONLogLines(t, logs.String())
	require.Len(t, records, 1)
	require.Equal(t, "ERROR", records[0]["level"])
	require.Equal(t, "server request", records[0]["msg"])
	require.Equal(t, "server", records[0]["kind"])
	require.Equal(t, "grpc", records[0]["component"])
	require.Equal(t, adminv1.OperationAccountAdminList, records[0]["operation"])
	require.EqualValues(t, 400, records[0]["code"])
	require.Contains(t, records[0], "latency")
	assertNoSensitiveKeys(t, records[0])

	// 4. Repository error preserves error status and strips raw error/reason/cause/args from logs.
	logs.Reset()

	repo.mu.Lock()
	repo.err = xerrors.APIDBFailed(grpcPrivacyMarker).WithMetadata(map[string]string{"detail": grpcPrivacyMarker}).WithCause(errors.New(grpcPrivacyMarker))
	repo.mu.Unlock()

	_, err = client.GetById(ctx, &adminv1.GetByIdRequest{Id: 101})
	require.Equal(t, codes.Internal, status.Code(err))
	require.NotContains(t, logs.String(), grpcPrivacyMarker)

	records = parseJSONLogLines(t, logs.String())
	require.Len(t, records, 1)
	require.Equal(t, "ERROR", records[0]["level"])
	require.Equal(t, "server request", records[0]["msg"])
	require.Equal(t, "server", records[0]["kind"])
	require.Equal(t, "grpc", records[0]["component"])
	require.Equal(t, adminv1.OperationAccountAdminGetById, records[0]["operation"])
	require.EqualValues(t, 500, records[0]["code"])
	require.Contains(t, records[0], "latency")
	assertNoSensitiveKeys(t, records[0])

	// 5. Panic emits identifiable diagnostic recovery log without panic/request/stack leakage.
	logs.Reset()

	repo.mu.Lock()
	repo.err = nil
	repo.panicAt = true
	repo.mu.Unlock()

	_, err = client.List(ctx, &adminv1.ListRequest{
		Page:      1,
		PageSize:  10,
		Condition: &adminv1.ListCondition{Name: grpcPrivacyMarker},
	})
	require.Equal(t, codes.Internal, status.Code(err))
	require.NotContains(t, err.Error(), grpcPrivacyMarker)
	require.NotContains(t, logs.String(), grpcPrivacyMarker)

	records = parseJSONLogLines(t, logs.String())
	require.Len(t, records, 1)
	require.Equal(t, "ERROR", records[0]["level"])
	require.Equal(t, "panic recovered", records[0]["msg"])
	require.Equal(t, "server", records[0]["kind"])
	require.Equal(t, "grpc", records[0]["component"])
	require.Equal(t, adminv1.OperationAccountAdminList, records[0]["operation"])
	require.EqualValues(t, 500, records[0]["code"])
	assertNoSensitiveKeys(t, records[0])

	// 6. Server recovers cleanly for subsequent requests.
	logs.Reset()

	repo.mu.Lock()
	repo.panicAt = false
	repo.mu.Unlock()

	recovered, err := client.GetById(ctx, &adminv1.GetByIdRequest{Id: 101})
	require.NoError(t, err)
	require.EqualValues(t, 101, recovered.GetAccount().GetId())
	require.NotContains(t, logs.String(), grpcPrivacyMarker)

	records = parseJSONLogLines(t, logs.String())
	require.Len(t, records, 1)
	require.Equal(t, "INFO", records[0]["level"])
	require.Equal(t, adminv1.OperationAccountAdminGetById, records[0]["operation"])
	require.EqualValues(t, 200, records[0]["code"])
	assertNoSensitiveKeys(t, records[0])

	// Verify SLI counters preserved across ok, rejected, db error, and recovered panic.
	families := gatherMetricFamilies(t, reg)
	require.Equal(t, float64(2), counterSum(families["pantheon_service_requests_total"], map[string]string{
		"service": sliServiceName, "op": "admin", "outcome": "ok",
	}))
	require.Equal(t, float64(1), counterSum(families["pantheon_service_requests_total"], map[string]string{
		"service": sliServiceName, "op": "admin", "outcome": "rejected",
	}))
	require.Equal(t, float64(3), counterSum(families["pantheon_service_requests_total"], map[string]string{
		"service": sliServiceName, "op": "admin", "outcome": "error",
	}))
	require.Equal(t, float64(2), counterSum(families["pantheon_service_errors_total"], map[string]string{
		"service": sliServiceName, "op": "admin", "error_class": "internal",
	}))
	require.Equal(t, float64(1), counterSum(families["pantheon_service_errors_total"], map[string]string{
		"service": sliServiceName, "op": "admin", "error_class": "unavailable",
	}))
	require.Equal(t, float64(1), counterSum(families["pantheon_service_rejections_total"], map[string]string{
		"service": sliServiceName, "reason": "admission_closed",
	}))
}

type fakeHeader map[string][]string

func (h fakeHeader) Get(key string) string {
	if vals := h[key]; len(vals) > 0 {
		return vals[0]
	}

	return ""
}
func (h fakeHeader) Set(key, value string) { h[key] = []string{value} }
func (h fakeHeader) Add(key, value string) { h[key] = append(h[key], value) }
func (h fakeHeader) Keys() []string {
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}

	return keys
}
func (h fakeHeader) Values(key string) []string { return h[key] }

type fakeGRPCTransporter struct {
	op    string
	reqH  fakeHeader
	reply fakeHeader
}

func (fakeGRPCTransporter) Kind() transport.Kind              { return transport.KindGRPC }
func (fakeGRPCTransporter) Endpoint() string                  { return "grpc://127.0.0.1:9100" }
func (t fakeGRPCTransporter) Operation() string               { return t.op }
func (t fakeGRPCTransporter) RequestHeader() transport.Header { return t.reqH }
func (t fakeGRPCTransporter) ReplyHeader() transport.Header   { return t.reply }

func TestAccountGRPCPrivacyFailControl(t *testing.T) {
	t.Parallel()

	ctx := transport.NewServerContext(t.Context(), fakeGRPCTransporter{
		op:    adminv1.OperationAccountAdminList,
		reqH:  fakeHeader{},
		reply: fakeHeader{},
	})
	req := &adminv1.ListRequest{
		Page:      1,
		PageSize:  10,
		Condition: &adminv1.ListCondition{Name: grpcPrivacyMarker},
	}

	// Removing request log protection must leak request args and error details.
	t.Run("unprotected_request_leaks", func(t *testing.T) {
		t.Parallel()

		logs := &syncLogBuffer{}
		rawLogger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
		a := NewAdmission()
		a.sli = newSLIRecorder(prometheus.NewRegistry())

		mw := newGRPCMiddleware(a, rawLogger, newGRPCRecoveryLogger(rawLogger))
		_, err := mw(func(context.Context, any) (any, error) {
			return nil, xerrors.APIDBFailed(grpcPrivacyMarker)
		})(ctx, req)
		require.Error(t, err)
		require.Contains(t, logs.String(), grpcPrivacyMarker)
	})

	// Removing recovery log protection must leak panic value and request payload.
	t.Run("unprotected_recovery_leaks", func(t *testing.T) {
		t.Parallel()

		logs := &syncLogBuffer{}
		rawLogger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
		a := NewAdmission()
		a.sli = newSLIRecorder(prometheus.NewRegistry())

		mw := newGRPCMiddleware(a, newGRPCRequestLogger(rawLogger), rawLogger)
		_, err := mw(func(context.Context, any) (any, error) {
			panic(grpcPrivacyMarker)
		})(ctx, req)
		require.Error(t, err)
		require.Contains(t, logs.String(), grpcPrivacyMarker)
	})

	// Unknown operation names are normalized to "unknown" in both request and recovery logs.
	t.Run("unknown_operation_normalized", func(t *testing.T) {
		t.Parallel()

		logs := &syncLogBuffer{}
		rawLogger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
		a := NewAdmission()
		a.sli = newSLIRecorder(prometheus.NewRegistry())

		unknownCtx := transport.NewServerContext(t.Context(), fakeGRPCTransporter{
			op:    "/custom/" + grpcPrivacyMarker,
			reqH:  fakeHeader{},
			reply: fakeHeader{},
		})
		mw := newGRPCMiddleware(a, newGRPCRequestLogger(rawLogger), newGRPCRecoveryLogger(rawLogger))

		_, err := mw(func(context.Context, any) (any, error) {
			return &adminv1.ListResponse{}, nil
		})(unknownCtx, req)
		require.NoError(t, err)
		require.NotContains(t, logs.String(), grpcPrivacyMarker)

		records := parseJSONLogLines(t, logs.String())
		require.Len(t, records, 1)
		require.Equal(t, "unknown", records[0]["operation"])

		logs.Reset()

		_, err = mw(func(context.Context, any) (any, error) {
			panic(grpcPrivacyMarker)
		})(unknownCtx, req)
		require.Error(t, err)
		require.NotContains(t, logs.String(), grpcPrivacyMarker)

		records = parseJSONLogLines(t, logs.String())
		require.Len(t, records, 1)
		require.Equal(t, "panic recovered", records[0]["msg"])
		require.Equal(t, "unknown", records[0]["operation"])
	})

	// Verify gRPC server construction accepts nil logger safely without panicking.
	t.Run("nil_logger_safe", func(t *testing.T) {
		t.Parallel()

		a := NewAdmission()
		srv := NewGRPCServer(&conf.Server{Grpc: &conf.Server_GRPC{}}, nil, adminsvc.NewAccountAdmin(slog.Default(), nil), a)
		require.IsType(t, &kgrpc.Server{}, srv)
	})
}
