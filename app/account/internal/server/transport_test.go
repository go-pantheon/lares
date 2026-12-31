package server

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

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

func TestBusinessListeners(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	a := NewAdmission()
	cfg := &conf.Server{Http: &conf.Server_HTTP{Addr: "127.0.0.1:0"}, Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"}}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	adm := admin.NewAccountAdmin(logger, nil)
	hs := NewHTTPServer(&conf.Label{Profile: "dev"}, cfg, logger, account.NewAccountInterface(logger, nil), adm, a)
	gs := NewGRPCServerWithCallers(cfg, logger, adm, a, mustLoopbackAdminCallers(t))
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

	rpc := api.NewAccountAdminClient(conn)
	list := func() codes.Code {
		_, err := rpc.List(ctx, &api.ListRequest{PageSize: 9999999})
		return status.Code(err)
	}

	const ping = "/accounts/v1/dev/ping"

	require.Equal(t, 503, get(ping))
	require.Equal(t, codes.Unavailable, list())
	a.Refresh(time.Now(), true)
	require.Equal(t, 200, get(ping))
	require.Equal(t, 400, get("/admin/accounts/list?pageSize=9999999"))
	require.Equal(t, codes.InvalidArgument, list())
	require.Equal(t, 2, a.Status().Connections)
	require.True(t, a.Drain(a.ID()))
	require.Equal(t, "draining", a.Status().State)
	require.Equal(t, 503, get(ping))
	require.Equal(t, codes.Unavailable, list())
	require.NoError(t, conn.Close())
	require.NoError(t, a.Stop(ctx))
	require.Equal(t, Status{ID: a.ID(), State: "drained"}, a.Status())
}
