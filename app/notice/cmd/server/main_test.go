package main

import (
	"bytes"
	"context"
	"log"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-kit/xlog"
	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/lares/app/notice/internal/conf"
	"github.com/go-pantheon/lares/internal/admission"
	"github.com/go-pantheon/lares/internal/startup"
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

	bc, rc, stage, err := loadConfig(tmplDir)
	require.NoError(t, err)
	require.Empty(t, stage)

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

			_, _, stage, err := loadConfig(filepath.Join(t.TempDir(), "missing"))
			require.Error(t, err)
			require.Equal(t, startup.StageConfigLoad, stage)
			require.Same(t, initial, slog.Default())
			slog.Error("initial-logger-restored")
		case "custom":
			buf := &syncBuffer{}

			custom := slog.New(slog.NewTextHandler(buf, nil))
			slog.SetDefault(custom)
			log.SetOutput(buf)

			tmplDir, err := filepath.Abs("../../configs.tmpl")
			require.NoError(t, err)

			_, _, stage, err := loadConfig(tmplDir)
			require.NoError(t, err)
			require.Empty(t, stage)
			require.Same(t, custom, slog.Default())

			slog.Info("restored-logger-check")
			log.Print("restored-stdlog-check")
			require.Contains(t, buf.String(), "restored-logger-check")
			require.Contains(t, buf.String(), "restored-stdlog-check")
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

	tmplDir, err := filepath.Abs("../../configs.tmpl")
	require.NoError(t, err)

	const secret = "synthetic-notice-cred-marker"

	for _, tc := range []struct {
		name      string
		body      string
		writeFile bool
		args      []string
		env       []string
		wantStage string
	}{
		{name: "bad_args", args: []string{"-synthetic=" + secret}, wantStage: startup.StageArguments},
		{name: "bad_control", args: []string{"-drain-status", secret}, wantStage: startup.StageControl},
		{name: "missing_conf", args: []string{"-conf", "missing-" + secret}, wantStage: startup.StageConfigLoad},
		{name: "malformed_yaml", body: "data:\n  postgresql:\n    source: postgres://u:" + secret + "@localhost/db\n  bad: [", writeFile: true, wantStage: startup.StageConfigLoad},
		{name: "bad_data_type", body: `{"data":"` + secret + `"}`, writeFile: true, wantStage: startup.StageConfigScan},
		{name: "empty_object", body: `{}`, writeFile: true, wantStage: startup.StageConfigRequired},
		{name: "empty_dir", wantStage: startup.StageConfigRequired},
		{name: "incomplete_conf", body: `{"data":{"redis":{"password":"` + secret + `"}}}`, writeFile: true, wantStage: startup.StageConfigRequired},
		{
			name: "dependency_init_after_xlog",
			args: []string{"-conf", tmplDir},
			env: []string{
				"PANTHEON_PROFILE=" + secret + "-profile",
				"PANTHEON_NODE=notice-0",
				"PANTHEON_POSTGRES_SOURCE=postgresql://pantheon:" + secret + "@127.0.0.1:5432/pantheon?sslmode=disable",
				"PANTHEON_REDIS_ADDR=127.0.0.1:6379",
			},
			wantStage: startup.StageDependencyInit,
		},
		{
			name: "bad_redis_addr_without_goredis_stderr_leak",
			args: []string{"-conf", tmplDir},
			env: []string{
				"PANTHEON_PROFILE=" + secret + "-profile",
				"PANTHEON_NODE=notice-0",
				"PANTHEON_POSTGRES_SOURCE=postgresql://pantheon:" + secret + "@127.0.0.1:5432/pantheon?sslmode=disable",
				"PANTHEON_POSTGRES_DATABASE=pantheon",
				"PANTHEON_REDIS_ADDR=127.0.0.1:" + secret + ":6379",
				"PANTHEON_REDIS_DIAL_TIMEOUT=0.1s",
			},
			wantStage: startup.StageDependencyInit,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			args := tc.args

			if args == nil {
				confDir := filepath.Join(dir, "conf")
				require.NoError(t, os.MkdirAll(confDir, 0o700))

				if tc.writeFile {
					require.NoError(t, os.WriteFile(filepath.Join(confDir, "config.yaml"), []byte(tc.body), 0o600))
				}

				args = []string{"-conf", confDir}
			}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestStartupFailureSanitized$", "--")
			cmd.Args = append(cmd.Args, args...)
			cmd.Dir = dir

			cmd.Env = append([]string{"LARES_NOTICE_STARTUP_CHILD=1", "GOMAXPROCS=2"}, tc.env...)

			var stdout, stderr bytes.Buffer

			cmd.Stdout = &stdout
			cmd.Stderr = &stderr

			runErr := cmd.Run()
			require.Error(t, runErr)
			require.NotNil(t, cmd.ProcessState)
			require.Equal(t, 1, cmd.ProcessState.ExitCode())
			require.Empty(t, stdout.String())
			require.Equal(t, "notice command failed stage="+tc.wantStage+"\n", stderr.String())
			require.NotContains(t, stdout.String(), secret)
			require.NotContains(t, stderr.String(), secret)
		})
	}
}

type noticeGateTestRegistrar struct {
	registerFn func(context.Context, *registry.ServiceInstance) error
}

func (r noticeGateTestRegistrar) Register(ctx context.Context, s *registry.ServiceInstance) error {
	if r.registerFn != nil {
		return r.registerFn(ctx, s)
	}

	return nil
}

func (noticeGateTestRegistrar) Deregister(context.Context, *registry.ServiceInstance) error {
	return nil
}

func TestNoticeRuntimeLogGate(t *testing.T) {
	t.Parallel()

	const sentinel = "LARES_R57_SENTINEL"

	if mode := os.Getenv("LARES_NOTICE_GATE_CHILD"); mode != "" {
		startup.InitRedisLogger()

		logState := startup.SilenceLogs()
		a := admission.NewNotice()
		label := &conf.Label{
			Service: "lares.notice.interface",
			Profile: sentinel + "-profile",
			Version: "v0.0.1",
			Color:   "local",
			Zone:    1,
			Node:    sentinel + "-node",
		}

		serviceLogger, gatedLogger, openLogs := startup.NewGatedLogger(func() *slog.Logger {
			return xlog.Init("json", "info", label.Profile, label.Color, label.Service, label.Version, label.Node)
		})

		opened := make(chan struct{})
		disarm := startup.ArmRuntimeLogs(func() {
			openLogs()
			logState.RestoreWithLogger(serviceLogger)
			close(opened)
		})

		var rr registry.Registrar

		switch mode {
		case "register_fail":
			rr = noticeGateTestRegistrar{registerFn: func(context.Context, *registry.ServiceInstance) error {
				return context.DeadlineExceeded
			}}
		case "retire_before_open":
			rr = noticeGateTestRegistrar{registerFn: func(context.Context, *registry.ServiceInstance) error {
				a.Drain(a.ID())

				return nil
			}}
		case "register_ok":
			rr = noticeGateTestRegistrar{}
		}

		const addr = "127.0.0.1:0"

		app, cleanup, err := newAppWithControl(
			http.NewServer(http.Address(addr)),
			grpc.NewServer(grpc.Address(addr)),
			health.NewServer(addr),
			label,
			rr,
			gatedLogger,
			a,
			func() (func(), error) { return func() {}, nil },
		)
		if err != nil {
			disarm()
			exitOnStageError(startup.StageDependencyInit, err)
		}

		stopCh := make(chan struct{})

		if mode == "register_ok" || mode == "retire_before_open" {
			signal.Notify(make(chan os.Signal, 1), syscall.SIGTERM)

			go func() {
				if mode == "register_ok" {
					<-opened
					slog.Info("runtime-default-restored")
					gatedLogger.Info("runtime-gated-restored")
				}

				time.Sleep(30 * time.Millisecond)

				ticker := time.NewTicker(20 * time.Millisecond)
				defer ticker.Stop()

				for {
					select {
					case <-stopCh:
						return
					case <-ticker.C:
						_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
					}
				}
			}()
		}

		runErr := app.Run()

		close(stopCh)
		cleanup()
		disarm()

		if runErr != nil {
			exitOnStageError(startup.StageRun, runErr)
		}

		os.Exit(0)
	}

	exe, err := os.Executable()
	require.NoError(t, err)

	for _, tc := range []struct {
		mode       string
		wantExit   int
		wantStderr string
		wantOpen   bool
	}{
		{mode: "register_fail", wantExit: 1, wantStderr: "notice command failed stage=run\n", wantOpen: false},
		{mode: "retire_before_open", wantExit: 0, wantStderr: "", wantOpen: false},
		{mode: "register_ok", wantExit: 0, wantStderr: "", wantOpen: true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()

			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestNoticeRuntimeLogGate$")
			cmd.Env = []string{"LARES_NOTICE_GATE_CHILD=" + tc.mode, "GOMAXPROCS=2"}

			var stdout, stderr bytes.Buffer

			cmd.Stdout = &stdout
			cmd.Stderr = &stderr

			runErr := cmd.Run()
			require.NotNil(t, cmd.ProcessState)
			require.Equal(t, tc.wantExit, cmd.ProcessState.ExitCode())
			require.Equal(t, tc.wantStderr, stderr.String())

			if tc.wantOpen {
				require.NoError(t, runErr)
				require.Contains(t, stdout.String(), "runtime-default-restored")
				require.Contains(t, stdout.String(), "runtime-gated-restored")
			} else {
				require.Empty(t, stdout.String())
				require.NotContains(t, stdout.String(), sentinel)
				require.NotContains(t, stderr.String(), sentinel)
			}
		})
	}
}
