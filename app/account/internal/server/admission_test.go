package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestReadiness(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a := NewAdmission()
		h := health.NewServer("127.0.0.1:0")
		h.HandleFunc("/readyz", a.Ready)

		check := func(state string, code int) {
			t.Helper()
			require.Equal(t, state, a.Status().State)

			for path, want := range map[string]int{"/health": 200, "/readyz": code} {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", path, nil))
				require.Equal(t, want, rec.Code)
				require.Empty(t, rec.Body.String())
			}
		}
		check("starting", 503)
		a.refresh(time.Now(), true)
		check("ready", 200)
		time.Sleep(4 * time.Second)
		check("unavailable", 503)
		require.False(t, a.enter())
		a.refresh(time.Now(), true)
		check("ready", 200)
		a.refresh(time.Now(), false)
		check("unavailable", 503)
		a.refresh(time.Now(), true)
		require.False(t, a.drain("stale"))
		check("ready", 200)
		require.True(t, a.drain(a.ID()))
		a.refresh(time.Now(), true)
		check("drained", 503)
	})
}

func TestDrainInFlight(t *testing.T) {
	t.Parallel()

	a := NewAdmission()
	entered, resume := make(chan struct{}), make(chan struct{})
	handler := a.filter(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-resume
		w.WriteHeader(204)
	}))
	request := func() int {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/", nil))

		return rec.Code
	}
	require.Equal(t, 503, request())
	a.refresh(time.Now(), true)

	result := make(chan int, 1)

	go func() { result <- request() }()
	<-entered
	require.True(t, a.drain(a.ID()))
	require.Equal(t, "draining", a.Status().State)
	require.Equal(t, 1, a.Status().Inflight)

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			a.refresh(time.Now(), true)

			if !a.drain(a.ID()) || request() != 503 {
				t.Error("admitted after drain")
			}
		})
	}

	wg.Wait()

	_, err := a.unary(t.Context(), nil, &grpc.UnaryServerInfo{}, func(context.Context, any) (any, error) {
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
		a := NewAdmission()
		a.refresh(time.Now(), true)
		require.True(t, a.enter())
		require.True(t, a.drain(a.ID()))
		time.Sleep(29 * time.Second)
		require.True(t, a.drain(a.ID()))
		time.Sleep(2 * time.Second)
		a.leave()
		a.refresh(time.Now(), true)
		a.fail(errors.New("later failure"))
		require.Equal(t, "failed", a.Status().State)
		require.ErrorIs(t, a.Stop(t.Context()), context.DeadlineExceeded)
	})
}
