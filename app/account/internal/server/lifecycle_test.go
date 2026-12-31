package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-net/http/health"
	admin "github.com/go-pantheon/lares/app/account/internal/admin/service/v1"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	account "github.com/go-pantheon/lares/app/account/internal/http/service/v1"
	api "github.com/go-pantheon/lares/gen/api/server/account/admin/account/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type stubAccountRegistrar struct {
	mu           sync.Mutex
	registered   *registry.ServiceInstance
	registerErr  error
	deregistered atomic.Int32
	onRegister   func()
}

func (r *stubAccountRegistrar) Register(_ context.Context, s *registry.ServiceInstance) error {
	r.mu.Lock()
	r.registered = s
	r.mu.Unlock()

	if r.onRegister != nil {
		r.onRegister()
	}

	return r.registerErr
}

func (r *stubAccountRegistrar) Deregister(_ context.Context, _ *registry.ServiceInstance) error {
	r.deregistered.Add(1)
	return nil
}

func TestAccountLifecycleAdapterStartupDrainAndStop(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()

	a := NewAdmission()
	cfg := &conf.Server{
		Http: &conf.Server_HTTP{Addr: "127.0.0.1:0"},
		Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"},
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	adm := admin.NewAccountAdmin(logger, nil)
	label := &conf.Label{Service: "lares.account.interface", Profile: "DEV", Color: "local", Version: "v0.0.1", Node: "account"}
	hs := NewHTTPServer(label, cfg, logger, account.NewAccountInterface(logger, nil), adm, a)
	gs := NewGRPCServerWithCallers(cfg, logger, adm, a, mustLoopbackAdminCallers(t))
	h := health.NewServer("127.0.0.1:0")
	h.HandleFunc("/readyz", a.Ready)

	healthURL, err := h.Endpoint()
	require.NoError(t, err)

	httpURL, err := hs.Endpoint()
	require.NoError(t, err)

	grpcURL, err := gs.Endpoint()
	require.NoError(t, err)

	registered := make(chan struct{})
	rr := &stubAccountRegistrar{onRegister: func() {
		a.Refresh(time.Now(), true)
		close(registered)
	}}

	opts := a.Registration(label, &url.URL{Scheme: "http", Host: "127.0.0.1:8100"}, &url.URL{Scheme: "grpc", Host: "127.0.0.1:9100"})
	opts = append(opts, a.Lifecycle(rr, h, hs, gs)...)
	app := kratos.New(opts...)

	runErr := make(chan error, 1)

	go func() { runErr <- app.Run() }()

	select {
	case <-registered:
	case <-ctx.Done():
		t.Fatal("account lifecycle did not register")
	}

	rr.mu.Lock()
	require.NotNil(t, rr.registered)
	require.Equal(t, "lares.account.interface", rr.registered.Name)
	require.Equal(t, a.ID(), rr.registered.Metadata["pantheon.boot"])
	rr.mu.Unlock()

	client := &http.Client{Transport: &http.Transport{}}
	defer client.CloseIdleConnections()

	getCode := func(target string) int {
		t.Helper()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		require.NoError(t, err)

		resp, err := client.Do(req)
		require.NoError(t, err)

		_, _ = io.Copy(io.Discard, resp.Body)
		require.NoError(t, resp.Body.Close())

		return resp.StatusCode
	}

	require.Equal(t, http.StatusOK, getCode("http://"+healthURL.Host+"/readyz"))
	require.Equal(t, http.StatusOK, getCode("http://"+httpURL.Host+"/accounts/v1/dev/ping"))

	conn, err := grpc.NewClient("passthrough:///"+grpcURL.Host, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)

	_, err = api.NewAccountAdminClient(conn).List(ctx, &api.ListRequest{PageSize: 9999999})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.NoError(t, conn.Close())

	require.NoError(t, app.Stop())

	select {
	case err := <-runErr:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("account app.Run did not exit after Stop")
	}

	require.Equal(t, int32(1), rr.deregistered.Load())
	require.Equal(t, Status{ID: a.ID(), State: "drained"}, a.Status())
}

func TestAccountLifecycleAdapterRegisterFailureClosesAdmission(t *testing.T) {
	t.Parallel()

	a := NewAdmission()
	cfg := &conf.Server{
		Http: &conf.Server_HTTP{Addr: "127.0.0.1:0"},
		Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"},
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	adm := admin.NewAccountAdmin(logger, nil)
	label := &conf.Label{Service: "lares.account.interface", Profile: "DEV", Color: "local", Version: "v0.0.1", Node: "account"}
	hs := NewHTTPServer(label, cfg, logger, account.NewAccountInterface(logger, nil), adm, a)
	gs := NewGRPCServerWithCallers(cfg, logger, adm, a, mustLoopbackAdminCallers(t))
	h := health.NewServer("127.0.0.1:0")

	regErr := errors.New("registration failed")
	rr := &stubAccountRegistrar{registerErr: regErr}

	opts := a.Registration(label, &url.URL{Scheme: "http", Host: "127.0.0.1:8100"}, &url.URL{Scheme: "grpc", Host: "127.0.0.1:9100"})
	opts = append(opts, a.Lifecycle(rr, h, hs, gs)...)
	app := kratos.New(opts...)

	done := make(chan error, 1)

	go func() { done <- app.Run() }()

	select {
	case err := <-done:
		require.ErrorIs(t, err, regErr)
	case <-time.After(4 * time.Second):
		t.Fatal("account app.Run blocked after Register failure")
	}

	a.Refresh(time.Now(), true)
	require.Equal(t, "failed", a.Status().State)
}
