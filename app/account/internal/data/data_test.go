package data_test

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/lares/app/account/internal/conf"
	"github.com/go-pantheon/lares/app/account/internal/data"
	httpdata "github.com/go-pantheon/lares/app/account/internal/http/data"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestNewDataMissingRedis(t *testing.T) {
	t.Parallel()

	cfg := &conf.Data{Postgresql: &conf.Data_Postgresql{Database: "accounts"}}
	store, cleanup, err := data.NewData(cfg)
	require.ErrorContains(t, err, "redis configuration")
	require.Nil(t, store)
	require.Nil(t, cleanup)
}

// A recursive cleanup is a fatal runtime error. Bound its stack and lifetime
// in a separate test process without inherited database settings.
func TestNewDataCleanup(t *testing.T) {
	t.Parallel()

	if scenario := os.Getenv("LARES_TEST_DATA_CLEANUP"); scenario != "" {
		debug.SetMaxStack(2 << 20)
		checkCleanup(t, scenario)

		return
	}

	exe, err := os.Executable()
	require.NoError(t, err)

	for _, scenario := range []string{"shutdown", "downstream", "redis-failure", "postgres-failure"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()

			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestNewDataCleanup$")
			cmd.Env = []string{"LARES_TEST_DATA_CLEANUP=" + scenario, "GOMAXPROCS=2"}

			output, err := cmd.CombinedOutput()
			if bytes.Contains(output, []byte("stack overflow")) {
				t.Fatal("NewData cleanup overflowed the subprocess stack")
			}

			if err != nil {
				t.Fatalf("cleanup subprocess failed: %v\n%s", err, output)
			}
		})
	}
}

func checkCleanup(t *testing.T, scenario string) {
	t.Helper()

	redisAddr := loopback(t, func(conn net.Conn) error {
		return redisPing(conn, scenario == "redis-failure")
	})
	cfg := &conf.Data{
		Redis:      &conf.Data_Redis{Addr: redisAddr, DialTimeout: durationpb.New(2 * time.Second)},
		Postgresql: &conf.Data_Postgresql{Database: "accounts"},
	}

	if scenario == "shutdown" || scenario == "downstream" {
		cfg.Postgresql.Source = "postgres://test@" + loopback(t, postgresPing) + "/accounts?sslmode=disable"
	}

	if scenario == "downstream" {
		cfg.Postgresql.Database = "other"
	}

	store, cleanup, err := data.NewData(cfg)

	switch scenario {
	case "redis-failure", "postgres-failure":
		require.Nil(t, store)
		require.Nil(t, cleanup)

		if scenario == "redis-failure" {
			require.ErrorContains(t, err, "synthetic ping failure")
		} else {
			require.ErrorContains(t, err, "dsn is empty")
		}

		return
	case "downstream":
		require.NoError(t, err)
		_, err := httpdata.NewAccountData(store, nil)
		require.ErrorContains(t, err, "accounts database configuration mismatch")
	case "shutdown":
		require.NoError(t, err)
	}

	require.Positive(t, store.Pdb.Stats().OpenConnections)
	require.Positive(t, store.Rdb.PoolStats().TotalConns)
	cleanup()
	require.Zero(t, store.Pdb.Stats().OpenConnections)
	require.Zero(t, store.Rdb.PoolStats().TotalConns)
}

// The peers keep every accepted socket open until the client closes it.
// A read deadline exposes leaked clients even when NewData returns no handle.
func loopback(t *testing.T, serve func(net.Conn) error) string {
	t.Helper()

	var lc net.ListenConfig

	listener, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	var wg sync.WaitGroup

	wg.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			wg.Go(func() {
				defer func() { _ = conn.Close() }()

				if err := conn.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
					t.Error(err)
					return
				}

				if err := serve(conn); err != nil {
					t.Errorf("loopback client did not close cleanly: %v", err)
				}
			})
		}
	})
	t.Cleanup(func() {
		_ = listener.Close()

		wg.Wait()
	})

	return listener.Addr().String()
}

func redisPing(conn net.Conn, reject bool) error {
	scan := bufio.NewScanner(conn)
	for scan.Scan() {
		var reply string

		switch strings.ToLower(scan.Text()) {
		case "hello":
			reply = "-ERR unknown command\r\n"
		case "client":
			reply = "+OK\r\n"
		case "ping":
			reply = "+PONG\r\n"
			if reject {
				reply = "-ERR synthetic ping failure\r\n"
			}
		default:
			continue
		}

		if _, err := io.WriteString(conn, reply); err != nil {
			return err
		}
	}

	return scan.Err()
}

func postgresPing(conn net.Conn) error {
	server := pgproto3.NewBackend(conn, conn)
	if _, err := server.ReceiveStartupMessage(); err != nil {
		return err
	}

	server.Send(&pgproto3.AuthenticationOk{})

	for {
		server.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})

		if err := server.Flush(); err != nil {
			return err
		}

		msg, err := server.Receive()
		if err != nil {
			return err
		}

		if _, ok := msg.(*pgproto3.Terminate); ok {
			return nil
		}

		server.Send(&pgproto3.EmptyQueryResponse{})
	}
}
