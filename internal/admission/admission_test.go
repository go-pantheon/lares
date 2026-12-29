package admission

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
)

func TestReadiness(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a := NewAccount()
		h := health.NewServer("127.0.0.1:0")
		h.HandleFunc("/readyz", a.Ready)

		check := func(state string, code int) {
			t.Helper()
			require.Equal(t, state, a.Status().State)

			for path, want := range map[string]int{"/health": 200, "/readyz": code} {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
				require.Equal(t, want, rec.Code)
				require.Empty(t, rec.Body.String())
			}
		}
		check("starting", 503)
		a.Refresh(time.Now(), true)
		check("ready", 200)
		time.Sleep(4 * time.Second)
		check("unavailable", 503)
		require.False(t, a.enter())
		a.Refresh(time.Now(), true)
		check("ready", 200)
		a.Refresh(time.Now(), false)
		check("unavailable", 503)
		a.Refresh(time.Now(), true)
		require.False(t, a.Drain("stale"))
		check("ready", 200)
		require.True(t, a.Drain(a.ID()))
		a.Refresh(time.Now(), true)
		check("drained", 503)
	})
}

func TestDrainInFlight(t *testing.T) {
	t.Parallel()

	a := NewAccount()
	entered, resume := make(chan struct{}), make(chan struct{})
	handler := a.Filter(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-resume
		w.WriteHeader(204)
	}))
	request := func() int {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))

		return rec.Code
	}
	require.Equal(t, 503, request())
	a.Refresh(time.Now(), true)

	result := make(chan int, 1)

	go func() { result <- request() }()
	<-entered
	require.True(t, a.Drain(a.ID()))
	require.Equal(t, "draining", a.Status().State)
	require.Equal(t, 1, a.Status().Inflight)

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			a.Refresh(time.Now(), true)

			if !a.Drain(a.ID()) || request() != 503 {
				t.Error("admitted after drain")
			}
		})
	}

	wg.Wait()

	_, err := a.Unary(t.Context(), nil, &grpc.UnaryServerInfo{}, func(context.Context, any) (any, error) {
		t.Fatal("gRPC admitted after drain")
		return nil, nil
	})
	require.Equal(t, codes.Unavailable, status.Code(err))
	close(resume)
	require.Equal(t, 204, <-result)
	require.NoError(t, a.Stop(t.Context()))
	require.Equal(t, "drained", a.Status().State)
	require.Zero(t, a.Status().Inflight)
}

func TestDrainDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a := NewAccount()
		a.Refresh(time.Now(), true)
		require.True(t, a.enter())
		require.True(t, a.Drain(a.ID()))
		time.Sleep(29 * time.Second)
		require.True(t, a.Drain(a.ID()))
		time.Sleep(2 * time.Second)
		a.leave()
		a.Refresh(time.Now(), true)
		a.fail(errors.New("later failure"))
		require.Equal(t, "failed", a.Status().State)
		require.ErrorIs(t, a.Stop(t.Context()), context.DeadlineExceeded)
	})
}

func TestStaleProbeCallbackCannotResurrect(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		newA func() *Admission
		msg  string
	}{
		{"account", NewAccount, "account unavailable"},
		{"notice", NewNotice, "notice unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				a := tc.newA()
				t0 := time.Now()

				// Probe that took longer than freshFor cannot open readiness.
				time.Sleep(4 * time.Second)
				a.Refresh(t0, true)
				require.Equal(t, "unavailable", a.Status().State)
				require.False(t, a.enter())

				// A fresh probe opens readiness.
				t1 := time.Now()
				a.Refresh(t1, true)
				require.Equal(t, "ready", a.Status().State)

				// A newer failure followed by a delayed earlier success must not resurrect readiness.
				time.Sleep(500 * time.Millisecond)

				t2 := time.Now()
				a.Refresh(t2, false)
				require.Equal(t, "unavailable", a.Status().State)

				a.Refresh(t1, true)
				require.Equal(t, "unavailable", a.Status().State)
				require.False(t, a.enter())

				// Recovery via a newer probe works before loss of authority.
				time.Sleep(100 * time.Millisecond)
				a.Refresh(time.Now(), true)
				require.Equal(t, "ready", a.Status().State)

				// Stale generation drain ID is ignored.
				other := tc.newA()
				require.False(t, a.Drain(other.ID()))
				require.Equal(t, "ready", a.Status().State)

				// Loss of authority is permanent; newer Refresh cannot resurrect HTTP or gRPC.
				a.fail(errRegistration)
				a.Refresh(time.Now().Add(time.Second), true)
				require.Equal(t, "failed", a.Status().State)

				rec := httptest.NewRecorder()
				a.Filter(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
					t.Fatal("HTTP admitted after loss of authority")
				})).ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
				require.Equal(t, http.StatusServiceUnavailable, rec.Code)
				require.Equal(t, "close", rec.Header().Get("Connection"))

				_, err := a.Unary(t.Context(), nil, &grpc.UnaryServerInfo{}, func(context.Context, any) (any, error) {
					t.Fatal("gRPC admitted after loss of authority")
					return nil, nil
				})
				require.Equal(t, codes.Unavailable, status.Code(err))
				require.Equal(t, tc.msg, status.Convert(err).Message())
			})
		})
	}
}

func startAdmissionLoadWorkers(t *testing.T, a *Admission, stop <-chan struct{}) *sync.WaitGroup {
	t.Helper()

	handler := a.Filter(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(time.Millisecond)
		w.WriteHeader(http.StatusNoContent)
	}))

	var wg sync.WaitGroup

	for range 6 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}

				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
			}
		})
	}

	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}

				_, _ = a.Unary(t.Context(), nil, &grpc.UnaryServerInfo{}, func(context.Context, any) (any, error) {
					time.Sleep(time.Millisecond)
					return nil, nil
				})
			}
		})
	}

	for range 2 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}

				c1, c2 := net.Pipe()
				a.ConnState(c1, http.StateNew)
				ctx := a.TagConn(t.Context(), &stats.ConnTagInfo{})
				a.HandleConn(ctx, &stats.ConnBegin{})
				a.HandleConn(ctx, &stats.ConnEnd{})
				a.ConnState(c1, http.StateClosed)
				_ = c1.Close()
				_ = c2.Close()
			}
		})
	}

	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}

			a.Refresh(time.Now(), true)
			_ = a.Status()
		}
	})

	return &wg
}

func TestAdmissionDrainAndStopRace(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"drain", "fail"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			a := NewNotice()
			a.Refresh(time.Now(), true)

			var keepAliveStopped atomic.Int32

			a.SetStopKeepAlive(func() { keepAliveStopped.Add(1) })

			stopWorkers := make(chan struct{})
			wg := startAdmissionLoadWorkers(t, a, stopWorkers)

			time.Sleep(15 * time.Millisecond)

			if mode == "drain" {
				require.True(t, a.Drain(a.ID()))
			} else {
				a.fail(errRegistration)
			}

			// Any request initiated after Drain/fail returns must be rejected.
			for range 8 {
				a.Refresh(time.Now(), true)

				rec := httptest.NewRecorder()
				a.Filter(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
					t.Error("HTTP admitted after close")
				})).ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
				require.Equal(t, http.StatusServiceUnavailable, rec.Code)

				_, err := a.Unary(t.Context(), nil, &grpc.UnaryServerInfo{}, func(context.Context, any) (any, error) {
					t.Error("gRPC admitted after close")
					return nil, nil
				})
				require.Equal(t, codes.Unavailable, status.Code(err))
			}

			// Wait for Stop while concurrent workers keep hammering Refresh/Filter/Unary/ConnState.
			stopCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			err := a.Stop(stopCtx)
			if mode == "drain" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, errRegistration)
			}

			close(stopWorkers)
			wg.Wait()

			require.GreaterOrEqual(t, keepAliveStopped.Load(), int32(1))

			final := a.Status()
			require.Zero(t, final.Inflight)
			require.Zero(t, final.Connections)

			if mode == "drain" {
				require.Equal(t, "drained", final.State)
			} else {
				require.Equal(t, "failed", final.State)
			}
		})
	}
}
