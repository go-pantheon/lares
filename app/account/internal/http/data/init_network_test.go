package data

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/go-pantheon/lares/app/account/internal/conf"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/require"
)

const serviceIP = "192.0.2.1"

func TestProbe(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		ips  []string
		want string
	}{
		{[]string{"192.0.2.2"}, "dns_mismatch"},
		{[]string{serviceIP, "::1"}, "dns_mismatch"},
		{nil, "dns_empty"},
	} {
		n := initNetwork{lookup: func(context.Context, string) ([]string, error) { return tc.ips, nil }}
		require.False(t, n.prepare(t.Context(), serviceIP))
		require.Equal(t, tc.want, n.last)
		require.Equal(t, 1, n.attempts)
	}
}

func TestTransientProbe(t *testing.T) {
	t.Parallel()

	calls := 0
	n := initNetwork{
		lookup: func(ctx context.Context, host string) ([]string, error) {
			require.Equal(t, "postgres", host)
			deadline, ok := ctx.Deadline()
			require.True(t, ok && time.Until(deadline) <= time.Second)
			calls++
			if calls == 1 {
				return nil, &net.DNSError{IsTemporary: true}
			}
			return []string{serviceIP}, nil
		},
		dial: func(_ context.Context, network, addr string) (net.Conn, error) {
			require.Equal(t, "tcp4", network)
			require.Equal(t, serviceIP+":5432", addr)
			if calls == 2 {
				return nil, syscall.ECONNREFUSED
			}
			a, b := net.Pipe()
			t.Cleanup(func() { require.NoError(t, b.Close()) })
			return a, nil
		},
	}
	require.True(t, n.prepare(t.Context(), serviceIP))
	require.Equal(t, "dns_temporary", n.first)
	require.Equal(t, "ready", n.last)
	require.Equal(t, 3, n.attempts)
}

func TestDriverClass(t *testing.T) {
	t.Parallel()

	for err, want := range map[error]string{
		context.DeadlineExceeded:       "timeout",
		syscall.ECONNREFUSED:           "refused",
		syscall.ECONNRESET:             "reset",
		tls.RecordHeaderError{}:        "tls",
		&pgconn.PgError{Code: "28P01"}: "password",
		&pgconn.PgError{Code: "28000"}: "authorization",
		&pgconn.PgError{Code: "3D000"}: "database",
		&pgconn.PgError{Code: "53300"}: "capacity",
		&pgconn.PgError{Code: "XXXXX"}: "unknown",
		errors.New("28P01"):            "unknown",
	} {
		require.Equal(t, want, driverClass(err))
	}
}

const serviceSource = "postgresql://pantheon_init@postgres:5432/pantheon?sslmode=disable"

func TestBinding(t *testing.T) {
	t.Parallel()

	for _, ip := range []string{"", "::1", "::ffff:192.0.2.1", "0.0.0.0", "0.1.2.3", "127.0.0.1",
		"169.254.1.1", "224.0.0.1", "240.0.0.1", "255.255.255.255", "192.0.2.1:5432"} {
		require.False(t, validServiceIP(ip))
	}

	require.True(t, validServiceIP(serviceIP))

	for _, host := range []string{"postgres", "postgres:5433", "other:5432", "postgres:5432,other:5432"} {
		require.False(t, serviceDSN(strings.Replace(serviceSource, "postgres:5432", host, 1)))
	}

	for _, suffix := range []string{"&host=other", "&options=role%3Dother", "&user=other", "&sslmode=prefer", "&target_session_attrs=prefer-standby"} {
		require.False(t, serviceDSN(serviceSource+suffix))
	}
}

func TestInitBound(t *testing.T) {
	t.Setenv("PANTHEON_RUN_ID", strings.Repeat("a", 32))
	t.Setenv("ACCOUNT_INIT_POSTGRES_IP", serviceIP)

	cfg := &conf.Data{Postgresql: &conf.Data_Postgresql{Source: serviceSource, Database: "pantheon"}}

	for _, tc := range []struct {
		stage, log string
		calls      int
	}{
		{"network_preflight", "first=dns_mismatch last=dns_mismatch attempts=1 driver=none", 0},
		{"target_connect", "first=ready last=ready attempts=1 driver=password", 2},
		{"management_connect", "first=ready last=ready attempts=1 driver=password", 3},
	} {
		calls, lookups := 0, 0

		var wg sync.WaitGroup

		n := initNetwork{
			lookup: func(_ context.Context, host string) ([]string, error) {
				lookups++
				require.Equal(t, "postgres", host)
				if tc.calls == 0 {
					return []string{"192.0.2.2"}, nil
				}
				return []string{serviceIP}, nil
			},
			dial: func(_ context.Context, network, addr string) (net.Conn, error) {
				calls++
				require.LessOrEqual(t, calls, tc.calls)
				require.Equal(t, "tcp4", network)
				require.Equal(t, serviceIP+":5432", addr)
				a, b := net.Pipe()
				require.NoError(t, b.SetDeadline(time.Now().Add(2*time.Second)))
				index := calls
				wg.Go(func() { rejectStartup(t, b, index, index == tc.calls) })
				return a, nil
			},
		}

		var out strings.Builder

		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		err := n.initialize(ctx, cfg, 1, &out)

		cancel()
		wg.Wait()
		require.Equal(t, tc.stage, InitFailureStage(err))
		require.Equal(t, 1, lookups)
		require.Equal(t, tc.calls, calls)
		require.True(t, out.String() == "account init network "+tc.log+"\n", "unexpected network output")
	}
}

func rejectStartup(t *testing.T, c net.Conn, index int, reject bool) {
	t.Helper()

	defer func() { _ = c.Close() }()

	if index == 1 {
		var buf [1]byte
		if n, err := c.Read(buf[:]); n != 0 || !errors.Is(err, io.EOF) {
			t.Error("probe wrote data or remained open")
		}

		return
	}

	peer := pgproto3.NewBackend(c, c)
	msg, err := peer.ReceiveStartupMessage()
	start, ok := msg.(*pgproto3.StartupMessage)

	if err != nil || !ok || start.Parameters["database"] != []string{"pantheon", "postgres"}[index-2] {
		t.Error("startup")
		return
	}

	if reject {
		peer.Send(&pgproto3.ErrorResponse{Severity: "FATAL", Code: "28P01", Message: "synthetic sensitive message"})
	} else {
		peer.Send(&pgproto3.AuthenticationOk{})
		peer.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	}

	if peer.Flush() != nil {
		t.Error("startup reply")
		return
	}

	rest, err := io.ReadAll(c)

	if err != nil || (len(rest) != 0 && string(rest) != "X\x00\x00\x00\x04") {
		t.Error("unexpected SQL or failure to close")
	}
}

func TestPreflightErrors(t *testing.T) {
	t.Parallel()

	for err, want := range map[error]string{syscall.ECONNREFUSED: "tcp_refused", syscall.ECONNRESET: "tcp_reset", context.DeadlineExceeded: "tcp_timeout", errors.New("synthetic"): "unknown"} {
		n := initNetwork{lookup: func(context.Context, string) ([]string, error) { return []string{serviceIP}, nil }, dial: func(context.Context, string, string) (net.Conn, error) { return nil, err }}
		require.Equal(t, want, n.probe(t.Context(), serviceIP))
	}

	for err, want := range map[error]string{context.DeadlineExceeded: "dns_timeout", &net.DNSError{IsNotFound: true}: "dns_not_found", errors.New("synthetic"): "unknown"} {
		n := initNetwork{lookup: func(context.Context, string) ([]string, error) { return nil, err }}
		require.Equal(t, want, n.probe(t.Context(), serviceIP))
	}
}

func TestCancellationAfterProbe(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	n := initNetwork{driver: "none"}

	cancel()
	n.recordProbe(ctx, "ready")

	var out strings.Builder

	n.report(&out)
	require.Equal(t, "account init network first=tcp_timeout last=tcp_timeout attempts=1 driver=none\n", out.String())

	previous := initNetwork{}
	previous.recordProbe(t.Context(), "dns_temporary")
	previous.recordProbe(ctx, "ready")
	require.Equal(t, "dns_temporary", previous.first)
	require.Equal(t, "tcp_timeout", previous.last)
	require.Equal(t, 2, previous.attempts)
}

func TestProbeBudget(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)

	defer cancel()

	n := initNetwork{lookup: func(ctx context.Context, _ string) ([]string, error) { <-ctx.Done(); return nil, ctx.Err() }}
	require.False(t, n.prepare(ctx, serviceIP))
	require.Equal(t, 1, n.attempts)
	require.Equal(t, "dns_timeout", n.last)
}

func TestInitBindingRejectedBeforeLookup(t *testing.T) {
	t.Setenv("PANTHEON_RUN_ID", strings.Repeat("a", 32))
	t.Setenv("PANTHEON_NODE", "account-init")
	t.Setenv("PANTHEON_POD_IP", "192.0.2.10")
	require.True(t, deployedInit())

	for _, tc := range []struct{ ip, source, stage string }{
		{"", serviceSource, "network_preflight"},
		{"::1", serviceSource, "network_preflight"},
		{serviceIP, strings.Replace(serviceSource, "postgres:5432", "postgres:5432,other:5432", 1), "dsn"},
		{serviceIP, serviceSource + "&options=role%3Dother", "dsn"},
		{serviceIP, strings.Replace(serviceSource, "postgres:5432", "127.0.0.1:5432", 1), "dsn"},
	} {
		t.Setenv("ACCOUNT_INIT_POSTGRES_IP", tc.ip)

		cfg := &conf.Data{Postgresql: &conf.Data_Postgresql{Source: tc.source, Database: "pantheon"}}
		n := initNetwork{}
		err := n.initialize(t.Context(), cfg, 1, io.Discard)
		require.Equal(t, tc.stage, InitFailureStage(err))
		require.Zero(t, n.attempts)
	}
}

func TestSingleDial(t *testing.T) {
	t.Parallel()

	calls := 0
	n := initNetwork{dial: func(context.Context, string, string) (net.Conn, error) {
		calls++

		return nil, syscall.ECONNREFUSED
	}}
	cfg := &pgx.ConnConfig{}
	n.pin(cfg, serviceIP)

	_, err := cfg.LookupFunc(t.Context(), "other")
	require.Error(t, err)

	for _, addr := range []string{"other:5432", serviceIP + ":5433", serviceIP + ":5432", serviceIP + ":5432"} {
		_, err = cfg.DialFunc(t.Context(), "tcp", addr)
		require.Error(t, err)
	}

	require.Equal(t, 1, calls)
}
