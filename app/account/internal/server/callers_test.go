package server

import (
	"context"
	"log/slog"
	"net"
	"net/netip"
	"testing"
	"time"

	admin "github.com/go-pantheon/lares/app/account/internal/admin/service/v1"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	api "github.com/go-pantheon/lares/gen/api/server/account/admin/account/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

func mustLoopbackAdminCallers(t *testing.T) *AdminCallers {
	t.Helper()

	callers, err := NewAdminCallers([]netip.Addr{netip.MustParseAddr("127.0.0.1")})
	require.NoError(t, err)

	return callers
}

func TestParseAdminCallers(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{
		"",
		" ",
		" 127.0.0.1",
		"127.0.0.1 ",
		"127.0.0.1,",
		"127.0.0.1,127.0.0.1",
		"::1",
		"::ffff:127.0.0.1",
		"127.0.0.1%lo0",
		"localhost",
		"127.0.0.1:9100",
	} {
		t.Run("invalid_"+raw, func(t *testing.T) {
			t.Parallel()

			_, err := ParseAdminCallers(raw)
			require.Error(t, err)
		})
	}

	callers, err := ParseAdminCallers("127.0.0.1,192.0.2.10")
	require.NoError(t, err)
	require.True(t, callers.allows(peer.NewContext(t.Context(), &peer.Peer{
		Addr: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 12345},
	})))
	require.False(t, callers.allows(peer.NewContext(t.Context(), &peer.Peer{
		Addr: &net.TCPAddr{IP: net.ParseIP("198.51.100.1"), Port: 12345},
	})))
}

func TestAdminCallersUnsetFailsClosed(t *testing.T) {
	// Not parallel because it modifies process env via t.Setenv.
	t.Setenv(AdminCallersEnv, "")

	_, err := AdminCallersFromEnv()
	require.Error(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	a := NewAdmission()
	a.Refresh(time.Now(), true)

	cfg := &conf.Server{Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"}}
	logger := slog.New(slog.DiscardHandler)
	adm := admin.NewAccountAdmin(logger, nil)
	gs := NewGRPCServer(cfg, logger, adm, a)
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

	_, err = api.NewAccountAdminClient(conn).List(ctx, &api.ListRequest{PageSize: 9999999})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
}
