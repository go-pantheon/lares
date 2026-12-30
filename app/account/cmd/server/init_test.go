package main

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/require"
)

func TestInitCommand(t *testing.T) {
	t.Parallel()

	if os.Getenv("LARES_INIT_CHILD") == "1" {
		os.Args = append([]string{"account"}, os.Args[3:]...)

		main()

		return
	}

	exe, err := os.Executable()
	require.NoError(t, err)

	const batch = "0123456789abcdef0123456789abcdef"

	const valid = `{
   "label":{"service":"lares.account.interface","profile":"DEV","zone":1,"node":"${NODE}"},
   "server":{"health":"0.0.0.0:8000","http":{"addr":"${POD_IP}:8100","timeout":"5s"}},
   "data":{"redis":{"dial_timeout":"2s"},
     "postgresql":{"database":"pantheon","dial_timeout":"5s",
       "source":"postgresql://pantheon_init@HOSTPORT/pantheon?sslmode=disable"}}
 }`

	for _, tc := range []struct {
		stage, mode, id, body string
		args                  []string
	}{
		{"arguments", "init", batch, "", []string{"-synthetic"}},
		{"mode", "synthetic", batch, "", nil},
		{"config_load", "init", batch, "", []string{"-conf", "missing"}},
		{"config_load", "init", batch, `{"synthetic":`, nil},
		{"config_scan", "init", batch, `{"label":{"zone":"synthetic"}}`, nil},
		{"config_required", "init", batch, `{}`, nil},
		{"zone", "init", batch, `{"label":{"zone":256},"data":{}}`, nil},
		{"batch", "init", "synthetic", `{"label":{"zone":1},"data":{}}`, nil},
		{"database_config", "init", batch, `{"label":{},"data":{}}`, nil},
		{"dsn", "init", batch, `{"label":{},"data":{"postgresql":{"database":"pantheon","source":"postgresql://%xx"}}}`, nil},
		{"network_preflight", "init", batch, strings.Replace(valid, "HOSTPORT", "postgres:5432", 1), nil},
		{"target_connect", "init", batch, valid, nil},
		{"management_connect", "init", batch, valid, nil},
		{"database_identity", "init", batch, valid, nil},
		{"", "verify", batch, `{}`, nil},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			t.Parallel()

			body := tc.body
			if body == valid {
				body = strings.Replace(body, "HOSTPORT", syntheticTarget(t, tc.stage), 1)
			}

			dir := syntheticConfigDir(t, body)

			args := tc.args
			if args == nil {
				args = []string{"-conf", "conf"}
			}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestInitCommand$", "--")
			cmd.Args = append(cmd.Args, args...)
			cmd.Dir = dir
			cmd.Env = []string{
				"LARES_INIT_CHILD=1", "GOMAXPROCS=2",
				"PANTHEON_SCHEMA_MODE=" + tc.mode, "PANTHEON_RUN_ID=" + tc.id,
				"PANTHEON_NODE=account-init", "PANTHEON_POD_IP=127.0.0.1",
			}

			output, err := cmd.CombinedOutput()
			require.Error(t, err)
			require.NotNil(t, cmd.ProcessState)
			require.Equal(t, 1, cmd.ProcessState.ExitCode())

			switch tc.stage {
			case "":
				require.Equal(t, "account command failed stage=config_required\n", string(output))
				require.NotContains(t, string(output), "account init failed")
			case "network_preflight":
				const want = "account init network first=invalid_ip last=invalid_ip attempts=0 driver=none\naccount init failed stage=network_preflight\n"

				require.True(t, string(output) == want, "unexpected network diagnostic")
			default:
				require.True(t, string(output) == "account init failed stage="+tc.stage+"\n", "unexpected diagnostic output")
			}
		})
	}
}

func syntheticConfigDir(t *testing.T, body string) string {
	t.Helper()

	dir := t.TempDir()
	mount := filepath.Join(dir, "conf")
	version := filepath.Join(mount, "..synthetic")
	require.NoError(t, os.MkdirAll(version, 0700))
	require.NoError(t, os.Symlink("..synthetic", filepath.Join(mount, "..data")))
	require.NoError(t, os.Symlink("..data/config.json", filepath.Join(mount, "config.json")))

	file := filepath.Join(version, "config.json")
	require.NoError(t, os.WriteFile(file, []byte(body), 0o400))

	return dir
}

// Accept only synthetic startup messages. No database or SQL execution.
func syntheticTarget(t *testing.T, stage string) string {
	t.Helper()

	var lc net.ListenConfig
	listener, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	done := make(chan struct{})

	t.Cleanup(func() {
		err := listener.Close()

		<-done
		require.NoError(t, err)
	})

	go func() {
		defer close(done)

		for i, db := range []string{"pantheon", "postgres"} {
			conn, err := listener.Accept()
			if err != nil {
				t.Error("missing startup")
				return
			}

			defer func() { _ = conn.Close() }()

			if conn.SetDeadline(time.Now().Add(4*time.Second)) != nil {
				t.Error("deadline failed")
				return
			}

			peer := pgproto3.NewBackend(conn, conn)
			msg, err := peer.ReceiveStartupMessage()
			start, ok := msg.(*pgproto3.StartupMessage)

			if err != nil || !ok || start.Parameters["database"] != db || start.Parameters["user"] != "pantheon_init" {
				t.Error("unexpected startup")
				return
			}

			if stage == "target_connect" || (stage == "management_connect" && i == 1) {
				return
			}

			peer.Send(&pgproto3.AuthenticationOk{})
			peer.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})

			if peer.Flush() != nil {
				t.Error("startup reply failed")
				return
			}
		}
	}()

	return listener.Addr().String()
}
