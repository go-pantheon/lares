package server

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/registry"
	adminbiz "github.com/go-pantheon/lares/app/notice/internal/admin/biz"
	adminsvc "github.com/go-pantheon/lares/app/notice/internal/admin/service/v1"
	"github.com/go-pantheon/lares/app/notice/internal/conf"
	httpbiz "github.com/go-pantheon/lares/app/notice/internal/http/biz"
	httpsvc "github.com/go-pantheon/lares/app/notice/internal/http/service/v1"
	adminv1 "github.com/go-pantheon/lares/gen/api/server/notice/admin/notice/v1"
	"github.com/go-pantheon/lares/internal/admission"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type stubNoticeRepo struct {
	list   []*httpbiz.Notice
	block  chan struct{}
	enter  chan struct{}
	enterO sync.Once
}

func (r *stubNoticeRepo) NoticeList(ctx context.Context, _ time.Time) ([]*httpbiz.Notice, error) {
	if r.enter != nil {
		r.enterO.Do(func() { close(r.enter) })
	}

	if r.block != nil {
		select {
		case <-r.block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	return r.list, nil
}

type stubAdminRepo struct {
	adminbiz.NoticeRepo
	items []*adminbiz.Notice
}

func (r *stubAdminRepo) GetList(context.Context, int64, int64) ([]*adminbiz.Notice, error) {
	return r.items, nil
}

func (r *stubAdminRepo) Count(context.Context) (int64, error) {
	return int64(len(r.items)), nil
}

func TestBusinessListeners(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	a := admission.NewNotice()
	cfg := &conf.Server{Http: &conf.Server_HTTP{Addr: "127.0.0.1:0"}, Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"}}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	iface := httpsvc.NewNoticeInterface(logger, httpbiz.NewNoticeUseCase(&stubNoticeRepo{
		list: []*httpbiz.Notice{{Title: "welcome", Content: "body"}},
	}, logger))
	adm := adminsvc.NewNoticeAdmin(logger, adminbiz.NewNoticeUseCase(&stubAdminRepo{
		items: []*adminbiz.Notice{{Id: 1, Title: "welcome", Content: "body"}},
	}, logger))

	hs := NewHTTPServer(&conf.Label{Profile: "dev"}, cfg, logger, iface, adm, a)
	gs := NewGRPCServer(cfg, logger, adm, a)
	hu, err := hs.Endpoint()
	require.NoError(t, err)
	gu, err := gs.Endpoint()
	require.NoError(t, err)

	done := make(chan error, 2)

	go func() { done <- hs.Start(ctx) }()
	go func() { done <- gs.Start(ctx) }()

	defer func() {
		stop, cancelStop := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelStop()
		require.NoError(t, hs.Stop(stop))
		require.NoError(t, gs.Stop(stop))
		require.NoError(t, <-done)
		require.NoError(t, <-done)
	}()

	client := http.Client{Transport: &http.Transport{}}
	defer client.CloseIdleConnections()

	get := func(path string) int {
		t.Helper()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+hu.Host+path, nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, resp.Body)
		require.NoError(t, resp.Body.Close())
		require.NoError(t, err)

		return resp.StatusCode
	}

	conn, err := grpc.NewClient("passthrough:///"+gu.Host, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)

	rpc := adminv1.NewNoticeAdminClient(conn)
	list := func(pageSize int64) codes.Code {
		_, err := rpc.GetList(ctx, &adminv1.GetListRequest{Page: 1, PageSize: pageSize})
		return status.Code(err)
	}

	const publicPath = "/notices/v1/list"

	require.Equal(t, http.StatusServiceUnavailable, get(publicPath))
	require.Equal(t, http.StatusServiceUnavailable, get("/admin/notices/list"))
	require.Equal(t, codes.Unavailable, list(10))

	a.Refresh(time.Now(), true)

	require.Equal(t, http.StatusOK, get(publicPath))
	require.Equal(t, http.StatusOK, get("/admin/notices/list"))
	require.Equal(t, http.StatusBadRequest, get("/admin/notices/list?pageSize=9999999"))
	require.Equal(t, codes.OK, list(10))
	require.Equal(t, codes.InvalidArgument, list(9999999))
	require.Equal(t, 2, a.Status().Connections)

	// Stale generation cannot drain.
	require.False(t, a.Drain(admission.NewNotice().ID()))
	require.Equal(t, "ready", a.Status().State)

	require.True(t, a.Drain(a.ID()))
	require.Equal(t, "draining", a.Status().State)
	require.Equal(t, http.StatusServiceUnavailable, get(publicPath))
	require.Equal(t, codes.Unavailable, list(10))

	// Delayed probe callbacks after drain cannot revive admission.
	a.Refresh(time.Now(), true)
	require.Equal(t, "draining", a.Status().State)
	require.Equal(t, http.StatusServiceUnavailable, get(publicPath))

	require.NoError(t, conn.Close())
	require.NoError(t, a.Stop(ctx))
	require.Equal(t, admission.Status{ID: a.ID(), State: "drained"}, a.Status())
}

func TestAdminHTTPRouteProfileBoundary(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	iface := httpsvc.NewNoticeInterface(logger, httpbiz.NewNoticeUseCase(&stubNoticeRepo{}, logger))
	adm := adminsvc.NewNoticeAdmin(logger, adminbiz.NewNoticeUseCase(&stubAdminRepo{}, logger))

	for _, tc := range []struct {
		profile   string
		adminCode int
	}{
		{"prod", http.StatusNotFound},
		{"staging", http.StatusNotFound},
		{"dev", http.StatusOK},
		{"DEV", http.StatusOK},
	} {
		t.Run(tc.profile, func(t *testing.T) {
			t.Parallel()

			a := admission.NewNotice()
			a.Refresh(time.Now(), true)
			srv := NewHTTPServer(&conf.Label{Profile: tc.profile}, &conf.Server{Http: &conf.Server_HTTP{}}, logger, iface, adm, a)

			pubReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/notices/v1/list", nil)
			pubRec := httptest.NewRecorder()
			srv.ServeHTTP(pubRec, pubReq)
			require.Equal(t, http.StatusOK, pubRec.Code)

			admReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/admin/notices/list", nil)
			admRec := httptest.NewRecorder()
			srv.ServeHTTP(admRec, admReq)
			require.Equal(t, tc.adminCode, admRec.Code)
		})
	}
}

func TestInflightDrainRaceAndStaleCallback(t *testing.T) {
	t.Parallel()

	a := admission.NewNotice()
	a.Refresh(time.Now(), true)

	repo := &stubNoticeRepo{
		enter: make(chan struct{}),
		block: make(chan struct{}),
		list:  []*httpbiz.Notice{{Title: "ok", Content: "ok"}},
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	iface := httpsvc.NewNoticeInterface(logger, httpbiz.NewNoticeUseCase(repo, logger))
	srv := NewHTTPServer(&conf.Label{Profile: "prod"}, &conf.Server{Http: &conf.Server_HTTP{}}, logger, iface, nil, a)

	inflightDone := make(chan int, 1)

	go func() {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/notices/v1/list", nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		inflightDone <- rec.Code
	}()

	<-repo.enter
	require.Equal(t, 1, a.Status().Inflight)

	var wg sync.WaitGroup

	wg.Go(func() {
		for range 16 {
			a.Refresh(time.Now(), true)
		}
	})

	wg.Go(func() {
		require.True(t, a.Drain(a.ID()))
	})

	wg.Wait()
	require.Equal(t, "draining", a.Status().State)

	// New requests while draining must be rejected immediately.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/notices/v1/list", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)

	close(repo.block)
	require.Equal(t, http.StatusOK, <-inflightDone)
	require.NoError(t, a.Stop(t.Context()))
	require.Equal(t, admission.Status{ID: a.ID(), State: "drained"}, a.Status())

	// Stale probe after drained cannot revive admission.
	a.Refresh(time.Now(), true)
	require.Equal(t, "drained", a.Status().State)
}

type captureRegistrar struct {
	registry.Registrar
	instance *registry.ServiceInstance
}

func (c *captureRegistrar) Register(_ context.Context, s *registry.ServiceInstance) error {
	c.instance = s
	return context.Canceled
}

func TestNoticeRegistrarRejectsAccountServiceName(t *testing.T) {
	t.Parallel()

	a := admission.NewNotice()
	rr, cleanup, err := NewRegistrar(&conf.Registry{
		Etcd: &conf.Etcd{Endpoints: []string{"127.0.0.1:2379"}},
	}, nil, a)
	require.NoError(t, err)

	defer cleanup()

	capture := new(captureRegistrar)
	opts := a.Registration(admission.Label{
		Service: "lares.account.interface",
		Profile: "DEV",
		Version: "v0.0.1",
		Color:   "local",
		Node:    "notice-1",
	}, &url.URL{Scheme: "http", Host: "127.0.0.1:8100"}, &url.URL{Scheme: "grpc", Host: "127.0.0.1:9100"})
	app := kratos.New(append(opts, kratos.Registrar(capture))...)
	require.ErrorIs(t, app.Run(), context.Canceled)
	require.NotNil(t, capture.instance)

	// Notice registrar must reject account service name before contacting etcd or dependencies.
	require.Error(t, rr.Register(t.Context(), capture.instance))
	require.Equal(t, "starting", a.Status().State)

	// Invalid registrar config must fail without panicking.
	badRR, badCleanup, err := NewRegistrar(nil, nil, a)
	require.Error(t, err)
	require.Nil(t, badRR)
	require.Nil(t, badCleanup)
}

func TestNilAdmissionAlwaysRejects(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	iface := httpsvc.NewNoticeInterface(logger, httpbiz.NewNoticeUseCase(&stubNoticeRepo{
		list: []*httpbiz.Notice{{Title: "ok", Content: "ok"}},
	}, logger))
	adm := adminsvc.NewNoticeAdmin(logger, adminbiz.NewNoticeUseCase(&stubAdminRepo{
		items: []*adminbiz.Notice{{Id: 1, Title: "ok", Content: "ok"}},
	}, logger))

	hs := NewHTTPServer(&conf.Label{Profile: "dev"}, &conf.Server{Http: &conf.Server_HTTP{}}, logger, iface, adm, nil)

	for _, path := range []string{"/notices/v1/list", "/admin/notices/list"} {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		hs.ServeHTTP(rec, req)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, path)
	}

	gs := NewGRPCServer(&conf.Server{Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"}}, logger, adm, nil)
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

	_, err = adminv1.NewNoticeAdminClient(conn).GetList(ctx, &adminv1.GetListRequest{Page: 1, PageSize: 10})
	require.Equal(t, codes.Unavailable, status.Code(err))
}
