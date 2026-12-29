package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-pantheon/fabrica-net/http/health"
	admin "github.com/go-pantheon/lares/app/account/internal/admin/service/v1"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	account "github.com/go-pantheon/lares/app/account/internal/http/service/v1"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestAccountAdmissionReadinessAndRejectionMetrics(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		reg := prometheus.NewRegistry()
		rec := newSLIRecorder(reg)

		a := NewAdmission()
		a.sli = rec

		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		hs := NewHTTPServer(
			&conf.Label{Profile: "dev"},
			&conf.Server{Http: &conf.Server_HTTP{}},
			logger,
			account.NewAccountInterface(logger, nil),
			admin.NewAccountAdmin(logger, nil),
			a,
		)

		h := health.NewServer("127.0.0.1:0")
		h.HandleFunc("/readyz", a.Ready)

		checkHealth := func(state string, readyCode int) {
			t.Helper()
			require.Equal(t, state, a.Status().State)

			for path, want := range map[string]int{"/health": http.StatusOK, "/readyz": readyCode} {
				rw := httptest.NewRecorder()
				h.ServeHTTP(rw, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
				require.Equal(t, want, rw.Code)
				require.Empty(t, rw.Body.String())
			}
		}

		pingHTTP := func() *httptest.ResponseRecorder {
			rw := httptest.NewRecorder()
			hs.ServeHTTP(rw, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/accounts/v1/dev/ping", nil))

			return rw
		}

		callGRPC := func() error {
			_, err := a.Unary(t.Context(), nil, &grpc.UnaryServerInfo{}, func(context.Context, any) (any, error) {
				return "ok", nil
			})

			return err
		}

		// Starting: /readyz 503, HTTP 503 with Connection: close, gRPC Unavailable with account message.
		checkHealth("starting", http.StatusServiceUnavailable)

		rw := pingHTTP()
		require.Equal(t, http.StatusServiceUnavailable, rw.Code)
		require.Equal(t, "close", rw.Header().Get("Connection"))

		err := callGRPC()
		require.Equal(t, codes.Unavailable, status.Code(err))
		require.Equal(t, "account unavailable", status.Convert(err).Message())

		// Ready: both endpoints admit.
		t1 := time.Now()
		a.Refresh(t1, true)
		checkHealth("ready", http.StatusOK)
		require.Equal(t, http.StatusOK, pingHTTP().Code)
		require.NoError(t, callGRPC())

		// Stale (>3s): expires to unavailable and rejects both HTTP and gRPC.
		time.Sleep(4 * time.Second)
		checkHealth("unavailable", http.StatusServiceUnavailable)
		require.Equal(t, http.StatusServiceUnavailable, pingHTTP().Code)
		require.Equal(t, codes.Unavailable, status.Code(callGRPC()))

		// Delayed older probe cannot resurrect after a newer failure.
		t2 := time.Now()
		a.Refresh(t2, false)
		a.Refresh(t1, true)
		checkHealth("unavailable", http.StatusServiceUnavailable)

		// Fresh probe restores readiness; stale drain ID is ignored; own ID drains permanently.
		a.Refresh(time.Now(), true)
		checkHealth("ready", http.StatusOK)
		require.False(t, a.Drain("stale"))
		checkHealth("ready", http.StatusOK)
		require.True(t, a.Drain(a.ID()))
		a.Refresh(time.Now(), true)
		checkHealth("drained", http.StatusServiceUnavailable)
		require.Equal(t, http.StatusServiceUnavailable, pingHTTP().Code)
		require.Equal(t, codes.Unavailable, status.Code(callGRPC()))

		// Exact 6 admission_closed rejections recorded through account SLI callback.
		fams := gatherMetricFamilies(t, reg)
		require.Equal(t, float64(6), counterSum(fams["pantheon_service_rejections_total"], map[string]string{
			"service": "account",
			"reason":  "admission_closed",
		}))
	})
}

func TestAccountAdmissionDrainInFlightAndDeadline(t *testing.T) {
	t.Parallel()

	t.Run("inflight completes before stop", func(t *testing.T) {
		t.Parallel()

		reg := prometheus.NewRegistry()
		a := NewAdmission()
		a.sli = newSLIRecorder(reg)

		entered, resume := make(chan struct{}), make(chan struct{})
		handler := a.Filter(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(entered)
			<-resume
			w.WriteHeader(http.StatusNoContent)
		}))

		request := func() int {
			rw := httptest.NewRecorder()
			handler.ServeHTTP(rw, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))

			return rw.Code
		}

		require.Equal(t, http.StatusServiceUnavailable, request())
		a.Refresh(time.Now(), true)

		result := make(chan int, 1)

		go func() { result <- request() }()
		<-entered

		require.True(t, a.Drain(a.ID()))
		require.Equal(t, Status{ID: a.ID(), State: "draining", Inflight: 1}, a.Status())

		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				a.Refresh(time.Now(), true)

				if request() != http.StatusServiceUnavailable {
					t.Error("admitted after drain")
				}
			})
		}

		wg.Wait()

		_, grpcErr := a.Unary(t.Context(), nil, &grpc.UnaryServerInfo{}, func(context.Context, any) (any, error) {
			t.Fatal("gRPC admitted after drain")
			return nil, nil
		})
		require.Equal(t, codes.Unavailable, status.Code(grpcErr))

		close(resume)
		require.Equal(t, http.StatusNoContent, <-result)
		require.NoError(t, a.Stop(t.Context()))
		require.Equal(t, Status{ID: a.ID(), State: "drained"}, a.Status())
		require.Zero(t, a.Status().Inflight)

		fams := gatherMetricFamilies(t, reg)
		require.Equal(t, float64(10), counterSum(fams["pantheon_service_rejections_total"], map[string]string{
			"service": "account",
			"reason":  "admission_closed",
		}))
	})

	t.Run("drain deadline fails permanently", func(t *testing.T) {
		t.Parallel()

		a := admissionLifecycleAdapter{Admission: NewAdmission(), t: t}

		synctest.Test(t, func(t *testing.T) {
			a.Refresh(time.Now(), true)

			entered, release := make(chan struct{}), make(chan struct{})
			handler := a.Filter(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				close(entered)
				<-release
				w.WriteHeader(http.StatusOK)
			}))

			done := make(chan struct{})

			go func() {
				defer close(done)

				rw := httptest.NewRecorder()
				handler.ServeHTTP(rw, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
			}()

			<-entered
			require.True(t, a.Drain(a.ID()))
			time.Sleep(29 * time.Second)
			require.True(t, a.Drain(a.ID()))
			time.Sleep(2 * time.Second)
			synctest.Wait()

			close(release)
			<-done
		})

		a.Refresh(time.Now(), true)
		a.fail(errors.New("later failure"))
		require.Equal(t, "failed", a.Status().State)
		require.ErrorIs(t, a.Stop(t.Context()), context.DeadlineExceeded)
	})
}

type admissionLifecycleAdapter struct {
	*Admission
	t *testing.T
}

func (a admissionLifecycleAdapter) fail(err error) {
	a.t.Helper()

	var triggered atomic.Int32

	rr := &stubAccountRegistrar{
		registerErr: err,
		onRegister:  func() { triggered.Add(1) },
	}
	app := kratos.New(a.Lifecycle(rr, deadlineTransport{stopped: make(chan struct{})})...)
	runErr := app.Run()

	require.Equal(a.t, int32(1), triggered.Load())
	require.ErrorIs(a.t, runErr, context.DeadlineExceeded)
	require.NotErrorIs(a.t, runErr, err)
}

type deadlineTransport struct {
	stopped chan struct{}
}

func (s deadlineTransport) Start(context.Context) error {
	<-s.stopped
	return nil
}

func (s deadlineTransport) Stop(context.Context) error {
	close(s.stopped)
	return nil
}
