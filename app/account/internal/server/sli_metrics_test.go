package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/transport"
	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	"github.com/go-pantheon/lares/app/account/internal/http/biz"
	"github.com/go-pantheon/lares/app/account/internal/http/domain"
	ifacev1 "github.com/go-pantheon/lares/app/account/internal/http/service/v1"
	api "github.com/go-pantheon/lares/gen/api/server/account/interface/account/v1"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type sliTestTransport struct {
	transport.Transporter
	op string
}

func (t sliTestTransport) Kind() transport.Kind { return transport.KindHTTP }
func (t sliTestTransport) Operation() string    { return t.op }

func gatherMetricFamilies(t *testing.T, reg prometheus.Gatherer) map[string]*dto.MetricFamily {
	t.Helper()

	families, err := reg.Gather()
	require.NoError(t, err)

	out := make(map[string]*dto.MetricFamily, len(families))
	for _, mf := range families {
		out[mf.GetName()] = mf
	}

	return out
}

func counterSum(mf *dto.MetricFamily, match map[string]string) float64 {
	if mf == nil {
		return 0
	}

	var total float64

	for _, m := range mf.GetMetric() {
		if !labelsMatch(m.GetLabel(), match) {
			continue
		}

		total += m.GetCounter().GetValue()
	}

	return total
}

func histogramCount(mf *dto.MetricFamily, match map[string]string) uint64 {
	if mf == nil {
		return 0
	}

	var total uint64

	for _, m := range mf.GetMetric() {
		if !labelsMatch(m.GetLabel(), match) {
			continue
		}

		total += m.GetHistogram().GetSampleCount()
	}

	return total
}

func labelsMatch(pairs []*dto.LabelPair, want map[string]string) bool {
	for k, v := range want {
		found := false

		for _, lp := range pairs {
			if lp.GetName() == k && lp.GetValue() == v {
				found = true
				break
			}
		}

		if !found {
			return false
		}
	}

	return true
}

func TestAccountSLIMetricsSemanticsAndConservation(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	rec := newSLIRecorder(reg)
	mw := rec.middleware()

	ctxFor := func(op string) context.Context {
		return transport.NewServerContext(t.Context(), sliTestTransport{op: op})
	}

	// 1. ok
	_, err := mw(func(context.Context, any) (any, error) { return "ok", nil })(ctxFor(api.OperationAccountInterfaceUsernameLogin), nil)
	require.NoError(t, err)

	// 2. rejected: rate_limited (429), unauthorized (401), invalid_argument (400)
	_, err = mw(func(context.Context, any) (any, error) { return nil, kerrors.New(429, "RATE_LIMIT", "busy") })(ctxFor(api.OperationAccountInterfaceUsernameRegister), nil)
	require.Error(t, err)
	_, err = mw(func(context.Context, any) (any, error) { return nil, kerrors.Unauthorized("AUTH", "bad") })(ctxFor(api.OperationAccountInterfaceUsernameLogin), nil)
	require.Error(t, err)
	_, err = mw(func(context.Context, any) (any, error) { return nil, kerrors.BadRequest("BAD", "bad") })(ctxFor(api.OperationAccountInterfaceToken), nil)
	require.Error(t, err)

	// 3. error: timeout (504), unavailable (503), internal (500)
	_, err = mw(func(context.Context, any) (any, error) { return nil, kerrors.GatewayTimeout("TIMEOUT", "slow") })(ctxFor(api.OperationAccountInterfaceRefresh), nil)
	require.Error(t, err)
	_, err = mw(func(context.Context, any) (any, error) { return nil, status.Error(codes.Unavailable, "db down") })(ctxFor(api.OperationAccountInterfaceAppleLogin), nil)
	require.Error(t, err)
	_, err = mw(func(context.Context, any) (any, error) { return nil, errors.New("boom") })(ctxFor("/unknown/dynamic/uid=99999"), nil)
	require.Error(t, err)

	// 4. panic inside handler without recovery middleware must still be counted as internal error and re-panicked.
	require.Panics(t, func() {
		_, _ = mw(func(context.Context, any) (any, error) { panic("synthetic-panic-secret") })(ctxFor(api.OperationAccountInterfaceUsernameLogin), nil)
	})

	fams := gatherMetricFamilies(t, reg)
	reqs := fams["pantheon_service_requests_total"]
	errs := fams["pantheon_service_errors_total"]
	rejs := fams["pantheon_service_rejections_total"]
	durs := fams["pantheon_service_request_duration_seconds"]

	require.Equal(t, float64(1), counterSum(reqs, map[string]string{"service": "account", "op": "login", "outcome": "ok"}))
	require.Equal(t, float64(1), counterSum(reqs, map[string]string{"service": "account", "op": "login", "outcome": "rejected"}))
	require.Equal(t, float64(1), counterSum(reqs, map[string]string{"service": "account", "op": "login", "outcome": "error"}))
	require.Equal(t, float64(1), counterSum(reqs, map[string]string{"service": "account", "op": "register", "outcome": "rejected"}))
	require.Equal(t, float64(1), counterSum(reqs, map[string]string{"service": "account", "op": "token", "outcome": "rejected"}))
	require.Equal(t, float64(1), counterSum(reqs, map[string]string{"service": "account", "op": "refresh", "outcome": "error"}))
	require.Equal(t, float64(1), counterSum(reqs, map[string]string{"service": "account", "op": "oauth", "outcome": "error"}))
	require.Equal(t, float64(1), counterSum(reqs, map[string]string{"service": "account", "op": "other", "outcome": "error"}))

	// Strict conservation in quiescent state.
	totalReqs := counterSum(reqs, map[string]string{"service": "account"})
	totalRej := counterSum(reqs, map[string]string{"service": "account", "outcome": "rejected"})
	totalErr := counterSum(reqs, map[string]string{"service": "account", "outcome": "error"})

	require.Equal(t, float64(8), totalReqs)
	require.Equal(t, totalRej, counterSum(rejs, map[string]string{"service": "account"}))
	require.Equal(t, totalErr, counterSum(errs, map[string]string{"service": "account"}))
	require.Equal(t, uint64(totalReqs), histogramCount(durs, map[string]string{"service": "account"}))

	// Exact rejection and error classes.
	require.Equal(t, float64(1), counterSum(rejs, map[string]string{"reason": "rate_limited"}))
	require.Equal(t, float64(1), counterSum(rejs, map[string]string{"reason": "unauthorized"}))
	require.Equal(t, float64(1), counterSum(rejs, map[string]string{"reason": "invalid_argument"}))
	require.Equal(t, float64(1), counterSum(errs, map[string]string{"op": "refresh", "error_class": "timeout"}))
	require.Equal(t, float64(1), counterSum(errs, map[string]string{"op": "oauth", "error_class": "unavailable"}))
	require.Equal(t, float64(1), counterSum(errs, map[string]string{"op": "login", "error_class": "internal"}))
}

func TestAccountSLIMetricsOuterLayersNoDoubleCountAndPrivacy(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	rec := newSLIRecorder(reg)

	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	repo := privacyRepo{}
	uc, err := biz.NewAccountUseCase(logger, domain.NewAccountDomain(logger, repo), domain.NewUsernameDomain(logger, repo), nil, nil, nil)
	require.NoError(t, err)

	admission := NewAdmission()
	admission.sli = rec

	srv := NewHTTPServer(&conf.Label{Profile: "dev"}, &conf.Server{Http: &conf.Server_HTTP{}}, logger, ifacev1.NewAccountInterface(logger, uc), nil, admission)

	// 1. Admission closed BEFORE ready: HTTP filter and gRPC unary must record admission_closed once each.
	reqClosed := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/accounts/v1/token", strings.NewReader(`{}`))
	reqClosed.Header.Set("Content-Type", "application/json")

	recHTTP := httptest.NewRecorder()
	srv.ServeHTTP(recHTTP, reqClosed)
	require.Equal(t, http.StatusServiceUnavailable, recHTTP.Code)

	_, grpcErr := admission.Unary(t.Context(), nil, &grpc.UnaryServerInfo{FullMethod: "/account.admin.account.v1.AccountAdmin/List"}, func(context.Context, any) (any, error) {
		t.Fatal("should not reach handler while closed")
		return nil, nil
	})
	require.Equal(t, codes.Unavailable, status.Code(grpcErr))

	// 2. Ready: CODEC error (outer ErrorEncoder), panic (caught by recovery), normal auth rejection, and 404 (unobserved).
	admission.Refresh(time.Now(), true)

	reqCodec := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/accounts/v1/token", strings.NewReader(`{}`))
	reqCodec.Header.Set("Content-Type", "application/"+privacyMarker)

	recCodec := httptest.NewRecorder()
	srv.ServeHTTP(recCodec, reqCodec)
	require.Equal(t, http.StatusBadRequest, recCodec.Code)

	reqPanic := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/accounts/v1/username/login", strings.NewReader(`{"username":"panic-test","password":"`+privacyMarker+`"}`))
	reqPanic.Header.Set("Content-Type", "application/json")

	recPanic := httptest.NewRecorder()
	srv.ServeHTTP(recPanic, reqPanic)
	require.Equal(t, http.StatusInternalServerError, recPanic.Code)

	reqAuth := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/accounts/v1/username/login", strings.NewReader(`{"username":"login-test","password":"`+privacyMarker+`"}`))
	reqAuth.Header.Set("Content-Type", "application/json")

	recAuth := httptest.NewRecorder()
	srv.ServeHTTP(recAuth, reqAuth)
	require.Equal(t, http.StatusUnauthorized, recAuth.Code)

	// Unmatched 404 route does not enter Kratos middleware (unobserved branch).
	req404 := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/not-found/"+privacyMarker, nil)
	rec404 := httptest.NewRecorder()
	srv.ServeHTTP(rec404, req404)
	require.Equal(t, http.StatusNotFound, rec404.Code)

	fams := gatherMetricFamilies(t, reg)
	reqs := fams["pantheon_service_requests_total"]
	errs := fams["pantheon_service_errors_total"]
	rejs := fams["pantheon_service_rejections_total"]
	durs := fams["pantheon_service_request_duration_seconds"]

	// Exactly 5 observed requests (2 admission_closed + 1 CODEC + 1 panic + 1 auth reject); no double counting!
	require.Equal(t, float64(5), counterSum(reqs, map[string]string{"service": "account"}))
	require.Equal(t, uint64(5), histogramCount(durs, map[string]string{"service": "account"}))
	require.Equal(t, float64(2), counterSum(rejs, map[string]string{"reason": "admission_closed"}))
	require.Equal(t, float64(1), counterSum(rejs, map[string]string{"reason": "invalid_argument"}))
	require.Equal(t, float64(1), counterSum(rejs, map[string]string{"reason": "unauthorized"}))
	require.Equal(t, float64(1), counterSum(errs, map[string]string{"op": "login", "error_class": "internal"}))

	// High-cardinality & privacy check on scraped Prometheus text.
	scrapeRec := httptest.NewRecorder()
	promhttp.HandlerFor(reg, promhttp.HandlerOpts{}).ServeHTTP(scrapeRec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	require.Equal(t, http.StatusOK, scrapeRec.Code)

	text := scrapeRec.Body.String()
	require.NotContains(t, text, privacyMarker)

	for _, forbidden := range []string{"uid=", "oid=", "room_id=", "session=", "conn_id=", "boot_id=", "ip="} {
		require.NotContains(t, text, forbidden)
	}

	// Series bound: total pantheon_service_* time series <= 166.
	var series int

	for name, mf := range fams {
		if !strings.HasPrefix(name, "pantheon_service_") {
			continue
		}

		if mf.GetType() == dto.MetricType_HISTOGRAM {
			for _, m := range mf.GetMetric() {
				series += len(m.GetHistogram().GetBucket()) + 3 // buckets + +Inf + sum + count
			}
		} else {
			series += len(mf.GetMetric())
		}
	}

	require.LessOrEqual(t, series, 166)
}

func TestAccountSLIMetricsDefaultEndpointExposureAndConcurrency(t *testing.T) {
	t.Parallel()

	// Multiple server constructions must NEVER panic on default registry.
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	a1 := NewAdmission()
	a2 := NewAdmission()
	_ = NewHTTPServer(&conf.Label{Profile: "prod"}, &conf.Server{Http: &conf.Server_HTTP{}}, logger, nil, nil, a1)
	_ = NewHTTPServer(&conf.Label{Profile: "prod"}, &conf.Server{Http: &conf.Server_HTTP{}}, logger, nil, nil, a2)

	// Trigger one admission_closed through default recorder and verify real health.NewServer /metrics endpoint exposes it.
	recHTTP := httptest.NewRecorder()
	a1.Filter(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})).ServeHTTP(
		recHTTP,
		httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/accounts/v1/token", nil),
	)
	require.Equal(t, http.StatusServiceUnavailable, recHTTP.Code)

	h := health.NewServer("127.0.0.1:0")
	scrapeRec := httptest.NewRecorder()
	h.ServeHTTP(scrapeRec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	require.Equal(t, http.StatusOK, scrapeRec.Code)

	body := scrapeRec.Body.String()
	require.Contains(t, body, "pantheon_service_requests_total")
	require.Contains(t, body, "pantheon_service_rejections_total")
	require.Contains(t, body, "pantheon_service_request_duration_seconds_bucket")

	// Race test on isolated recorder.
	reg := prometheus.NewRegistry()
	rec := newSLIRecorder(reg)
	mw := rec.middleware()
	ctx := transport.NewServerContext(t.Context(), sliTestTransport{op: api.OperationAccountInterfaceToken})

	var wg sync.WaitGroup

	for range 8 {
		wg.Go(func() {
			for range 100 {
				_, _ = mw(func(context.Context, any) (any, error) { return nil, nil })(ctx, nil)
			}
		})
	}

	wg.Wait()

	fams := gatherMetricFamilies(t, reg)
	require.Equal(t, float64(800), counterSum(fams["pantheon_service_requests_total"], map[string]string{"op": "token", "outcome": "ok"}))
	require.Equal(t, uint64(800), histogramCount(fams["pantheon_service_request_duration_seconds"], map[string]string{"op": "token"}))
}

// BenchmarkSLIMetrics measures pure middleware() hot path only (0 allocs/op).
// Do NOT extrapolate this to full HTTP filter + handler requests; see BenchmarkSLIHTTPFilterAndMiddleware.
func BenchmarkSLIMetrics(b *testing.B) {
	reg := prometheus.NewRegistry()
	rec := newSLIRecorder(reg)
	mw := rec.middleware()
	ctx := transport.NewServerContext(b.Context(), sliTestTransport{op: api.OperationAccountInterfaceToken})
	handler := mw(func(context.Context, any) (any, error) { return nil, nil })

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, _ = handler(ctx, nil)
		}
	})
}

// BenchmarkSLIHTTPFilterAndMiddleware measures admission.filter + middleware() together,
// including real per-request http.Request.WithContext and sliRequestState allocations.
func BenchmarkSLIHTTPFilterAndMiddleware(b *testing.B) {
	reg := prometheus.NewRegistry()
	rec := newSLIRecorder(reg)

	admission := NewAdmission()
	admission.sli = rec
	admission.Refresh(time.Now(), true)

	mw := rec.middleware()
	inner := mw(func(context.Context, any) (any, error) { return nil, nil })
	filtered := admission.Filter(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		ctx := transport.NewServerContext(r.Context(), sliTestTransport{op: api.OperationAccountInterfaceToken})
		_, _ = inner(ctx, nil)
	}))

	baseReq := httptest.NewRequestWithContext(b.Context(), http.MethodPost, "/accounts/v1/token", nil)
	rw := httptest.NewRecorder()

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		filtered.ServeHTTP(rw, baseReq)
	}
}
