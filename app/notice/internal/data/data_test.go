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

	"github.com/go-pantheon/lares/app/notice/internal/conf"
	"github.com/go-pantheon/lares/app/notice/internal/data"
	"github.com/jackc/pgx/v5/pgproto3"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestNewDataMissingConfig(t *testing.T) {
	t.Parallel()

	store, cleanup, err := data.NewData(&conf.Data{Postgresql: &conf.Data_Postgresql{Database: "notices"}})
	require.ErrorContains(t, err, "redis configuration")
	require.Nil(t, store)
	require.Nil(t, cleanup)

	store, cleanup, err = data.NewData(&conf.Data{Redis: &conf.Data_Redis{Addr: "127.0.0.1:6379"}})
	require.ErrorContains(t, err, "postgresql database")
	require.Nil(t, store)
	require.Nil(t, cleanup)
}

func TestNewDataCleanup(t *testing.T) {
	t.Parallel()

	if scenario := os.Getenv("LARES_NOTICE_DATA_CLEANUP"); scenario != "" {
		debug.SetMaxStack(2 << 20)
		checkCleanup(t, scenario)

		return
	}

	exe, err := os.Executable()
	require.NoError(t, err)

	for _, scenario := range []string{"shutdown", "redis-failure", "postgres-failure"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()

			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestNewDataCleanup$")
			cmd.Env = []string{"LARES_NOTICE_DATA_CLEANUP=" + scenario, "GOMAXPROCS=2"}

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
		Postgresql: &conf.Data_Postgresql{Database: "notices"},
	}

	if scenario == "shutdown" {
		cfg.Postgresql.Source = "postgres://test@" + loopback(t, postgresPing) + "/notices?sslmode=disable"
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
	case "shutdown":
		require.NoError(t, err)

		client, ok := store.Rdb.(*goredis.Client)
		require.True(t, ok)
		require.True(t, client.Options().ContextTimeoutEnabled)
	}

	require.Positive(t, store.Pdb.Stats().OpenConnections)
	require.Positive(t, store.Rdb.PoolStats().TotalConns)
	cleanup()
	require.Zero(t, store.Pdb.Stats().OpenConnections)
	require.Zero(t, store.Rdb.PoolStats().TotalConns)
}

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
