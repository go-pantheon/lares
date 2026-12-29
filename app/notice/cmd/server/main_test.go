package main

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/lares/app/notice/internal/conf"
	"github.com/go-pantheon/lares/internal/admission"
	"github.com/stretchr/testify/require"
)

func TestControlCommand(t *testing.T) {
	t.Parallel()

	id := admission.NewNotice().ID()
	for _, tc := range []struct {
		args []string
		want string
		err  bool
	}{
		{[]string{"-drain-status"}, "", false}, {[]string{"-drain", id}, id, false},
		{[]string{"-drain", ""}, "", true}, {[]string{"-drain"}, "", true},
		{[]string{"-drain-status", "-drain", id}, "", true}, {[]string{"-drain-status", "/tmp/other"}, "", true},
	} {
		var out bytes.Buffer
		err := controlCommand(tc.args, &out, func(_ context.Context, target string) (admission.Status, error) {
			require.False(t, tc.err)
			require.Equal(t, tc.want, target)

			return admission.Status{ID: id, State: "drained"}, nil
		})
		require.Equal(t, tc.err, err != nil)

		if tc.err {
			require.Empty(t, out.String())
			continue
		}

		require.Equal(t, "{\"id\":\""+id+"\",\"state\":\"drained\",\"inflight\":0,\"connections\":0}\n", out.String())
	}
}

func TestBindConflictBeforeRegistration(t *testing.T) {
	t.Parallel()

	var lc net.ListenConfig

	listener, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	defer func() { require.NoError(t, listener.Close()) }()

	a := admission.NewNotice()
	h := health.NewServer(listener.Addr().String())
	app, _, err := newApp(nil, nil, h, &conf.Label{Service: "lares.notice.interface"}, nil, slog.Default(), a)
	require.Error(t, err)
	require.Nil(t, app)
	require.Equal(t, "starting", a.Status().State)
}

func TestConfigTemplateScans(t *testing.T) {
	t.Parallel()

	tmplDir, err := filepath.Abs("../../configs.tmpl")
	require.NoError(t, err)

	bc, rc, err := loadConfig(tmplDir)
	require.NoError(t, err)

	require.NotNil(t, bc.Label)
	require.Equal(t, "lares.notice.interface", bc.Label.Service)
	require.NotNil(t, bc.Server)
	require.Equal(t, "0.0.0.0:8000", bc.Server.Health)
	require.NotNil(t, bc.Server.Http)
	require.Equal(t, "0.0.0.0:8100", bc.Server.Http.Addr)
	require.NotNil(t, bc.Server.Grpc)
	require.Equal(t, "0.0.0.0:9100", bc.Server.Grpc.Addr)
	require.NotNil(t, bc.Data)
	require.NotNil(t, bc.Data.Postgresql)
	require.Nil(t, bc.Data.Postgresql.DialTimeout)
	require.NotNil(t, bc.Data.Redis)
	require.NotNil(t, rc.Etcd)
	require.Equal(t, []string{"localhost:2379"}, rc.Etcd.Endpoints)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

func TestLoadConfigRestoresDefaultLogger(t *testing.T) {
	t.Parallel()

	if mode := os.Getenv("LARES_NOTICE_LOGGER_CHILD"); mode != "" {
		switch mode {
		case "initial":
			initial := slog.Default()

			_, _, err := loadConfig(filepath.Join(t.TempDir(), "missing"))
			require.Error(t, err)
			require.Same(t, initial, slog.Default())
			slog.Error("initial-logger-restored")
		case "custom":
			buf := &syncBuffer{}

			custom := slog.New(slog.NewTextHandler(buf, nil))
			slog.SetDefault(custom)

			tmplDir, err := filepath.Abs("../../configs.tmpl")
			require.NoError(t, err)

			_, _, err = loadConfig(tmplDir)
			require.NoError(t, err)
			require.Same(t, custom, slog.Default())

			slog.Info("restored-logger-check")
			require.Contains(t, buf.String(), "restored-logger-check")
		}

		return
	}

	exe, err := os.Executable()
	require.NoError(t, err)

	for _, mode := range []string{"initial", "custom"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestLoadConfigRestoresDefaultLogger$")
			cmd.Env = []string{"LARES_NOTICE_LOGGER_CHILD=" + mode, "GOMAXPROCS=2"}

			var stdout, stderr bytes.Buffer

			cmd.Stdout = &stdout
			cmd.Stderr = &stderr

			require.NoError(t, cmd.Run(), stderr.String())

			if mode == "initial" {
				require.Contains(t, stderr.String(), "initial-logger-restored")
			}
		})
	}
}

func TestStartupFailureSanitized(t *testing.T) {
	t.Parallel()

	if os.Getenv("LARES_NOTICE_STARTUP_CHILD") == "1" {
		os.Args = append([]string{"notice"}, os.Args[3:]...)

		main()

		return
	}

	exe, err := os.Executable()
	require.NoError(t, err)

	const secret = "synthetic-notice-cred-marker"

	for _, tc := range []struct {
		name string
		body string
		args []string
	}{
		{"bad_args", "", []string{"-synthetic"}},
		{"missing_conf", "", []string{"-conf", "missing"}},
		{"malformed_yaml", "data:\n  postgresql:\n    source: postgres://u:" + secret + "@localhost/db\n  bad: [", nil},
		{"incomplete_conf", `{"data":{"redis":{"password":"` + secret + `"}}}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			args := tc.args

			if args == nil {
				confDir := filepath.Join(dir, "conf")
				require.NoError(t, os.MkdirAll(confDir, 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(confDir, "config.yaml"), []byte(tc.body), 0o600))
				args = []string{"-conf", confDir}
			}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestStartupFailureSanitized$", "--")
			cmd.Args = append(cmd.Args, args...)
			cmd.Dir = dir
			cmd.Env = []string{"LARES_NOTICE_STARTUP_CHILD=1", "GOMAXPROCS=2"}

			var stdout, stderr bytes.Buffer

			cmd.Stdout = &stdout
			cmd.Stderr = &stderr

			runErr := cmd.Run()
			require.Error(t, runErr)
			require.NotNil(t, cmd.ProcessState)
			require.Equal(t, 1, cmd.ProcessState.ExitCode())
			require.Contains(t, stderr.String(), "notice command failed")
			require.NotContains(t, stdout.String(), secret)
			require.NotContains(t, stderr.String(), secret)
		})
	}
}
