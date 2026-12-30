package startup

import (
	"bytes"
	"context"
	"errors"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/go-kratos/kratos/v3/config"
	"github.com/go-kratos/kratos/v3/config/env"
	"github.com/go-kratos/kratos/v3/config/file"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/stretchr/testify/require"
)

type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

type trackingSource struct {
	kvs        []*config.KeyValue
	loadErr    error
	watchCalls int
}

func (s *trackingSource) Load() ([]*config.KeyValue, error) {
	return s.kvs, s.loadErr
}

func (s *trackingSource) Watch() (config.Watcher, error) {
	s.watchCalls++
	return nil, errors.New("underlying watch must not be called")
}

func TestSnapshotSourceDoesNotWatchUnderlying(t *testing.T) {
	t.Parallel()

	underlying := &trackingSource{
		kvs: []*config.KeyValue{{Key: "config.json", Value: []byte(`{"k":"v"}`), Format: "json"}},
	}

	wrapped := SnapshotSource(underlying)

	kvs, err := wrapped.Load()
	require.NoError(t, err)
	require.Len(t, kvs, 1)

	w, err := wrapped.Watch()
	require.NoError(t, err)
	require.Equal(t, 0, underlying.watchCalls)

	nextKVs, err := w.Next()
	require.Nil(t, nextKVs)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, w.Stop())
}

type stubConfig struct {
	loadErr  error
	scanErr  error
	closeErr error
	panicOn  string
}

func (s *stubConfig) Load() error {
	if s.panicOn == "load" {
		panic("secret-load-panic")
	}

	return s.loadErr
}

func (s *stubConfig) Scan(any) error {
	if s.panicOn == "scan" {
		panic("secret-scan-panic")
	}

	return s.scanErr
}

func (*stubConfig) Value(string) config.Value { return nil }

func (*stubConfig) Watch(string, config.Observer) error { return nil }

func (s *stubConfig) Close() error {
	if s.panicOn == "close" {
		panic("secret-close-panic")
	}

	return s.closeErr
}

func TestLoadAndCloseStagesAndLogRestoration(t *testing.T) {
	t.Setenv("LARES_STARTUP_SERIAL", "1")

	buf := &syncBuf{}
	prevLogger := slog.Default()
	prevOut := log.Writer()
	prevFlags := log.Flags()

	custom := slog.New(slog.NewTextHandler(buf, nil))
	slog.SetDefault(custom)
	log.SetOutput(buf)
	log.SetFlags(0)

	defer func() {
		slog.SetDefault(prevLogger)
		log.SetFlags(prevFlags)
		log.SetOutput(prevOut)
	}()

	stage, err := loadAndClose(&stubConfig{loadErr: errors.New("load-secret")}, func(config.Config) error { return nil })
	require.Error(t, err)
	require.Equal(t, StageConfigLoad, stage)
	require.Same(t, custom, slog.Default())

	stage, err = loadAndClose(&stubConfig{scanErr: errors.New("scan-secret")}, func(c config.Config) error { return c.Scan(&struct{}{}) })
	require.Error(t, err)
	require.Equal(t, StageConfigScan, stage)
	require.Same(t, custom, slog.Default())

	stage, err = loadAndClose(&stubConfig{closeErr: errors.New("close-secret")}, func(config.Config) error { return nil })
	require.Error(t, err)
	require.Equal(t, StageConfigClose, stage)
	require.Same(t, custom, slog.Default())

	stage, err = loadAndClose(&stubConfig{panicOn: "scan"}, func(c config.Config) error { return c.Scan(&struct{}{}) })
	require.ErrorIs(t, err, ErrStartupPanic)
	require.Equal(t, StageStartupPanic, stage)
	require.Same(t, custom, slog.Default())
	require.NotContains(t, buf.String(), "secret-scan-panic")

	slog.Info("restored-slog")
	log.Print("restored-stdlog")
	require.Contains(t, buf.String(), "restored-slog")
	require.Contains(t, buf.String(), "restored-stdlog")
}

func TestLoadSnapshotPreservesEnvToFilePriority(t *testing.T) {
	t.Setenv("TEST_STARTUP_HOST", "192.0.2.99")

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("host: \"${HOST:fallback}\"\n"), 0o600))

	var dst struct {
		Host string `json:"host"`
	}

	stage, err := LoadSnapshot([]config.Source{
		env.NewSource("TEST_STARTUP_"),
		file.NewSource(dir),
	}, func(c config.Config) error {
		return c.Scan(&dst)
	})

	require.NoError(t, err)
	require.Empty(t, stage)
	require.Equal(t, "192.0.2.99", dst.Host)
}

func TestNewGatedLoggerSuppressesStartupAndRestoresRuntime(t *testing.T) {
	t.Setenv("LARES_STARTUP_SERIAL", "1")

	state := SilenceLogs()
	defer state.Restore()

	buf := &syncBuf{}
	svcLogger, gatedLogger, open := NewGatedLogger(func() *slog.Logger {
		l := slog.New(slog.NewJSONHandler(buf, nil)).With("profile", "secret-profile", "node", "secret-node")
		slog.SetDefault(l)

		return l
	})

	derived := gatedLogger.With("module", "data").WithGroup("db")
	gatedLogger.Error("startup-secret-direct")
	derived.Error("startup-secret-derived")
	slog.Error("startup-secret-default")
	log.Print("startup-secret-std")
	safeRedisLogger{}.Printf(t.Context(), "bad redis %s", "127.0.0.1:LARES_R57_SENTINEL:6379")
	require.Empty(t, buf.String())

	open()
	state.RestoreWithLogger(svcLogger)

	derived.Info("runtime-business-ok")
	slog.Info("runtime-default-ok")
	safeRedisLogger{}.Printf(t.Context(), "bad redis %s", "127.0.0.1:LARES_R57_SENTINEL:6379")
	require.Contains(t, buf.String(), "runtime-business-ok")
	require.Contains(t, buf.String(), "runtime-default-ok")
	require.Contains(t, buf.String(), "redis client warning")
	require.NotContains(t, buf.String(), "startup-secret")
	require.NotContains(t, buf.String(), "LARES_R57_SENTINEL")
}

type stubRegistrar struct {
	regErr   error
	deregErr error
}

func (r *stubRegistrar) Register(context.Context, *registry.ServiceInstance) error {
	return r.regErr
}

func (r *stubRegistrar) Deregister(context.Context, *registry.ServiceInstance) error {
	return r.deregErr
}

func TestWrapRegistrarAndAdmissionOpenable(t *testing.T) {
	t.Parallel()

	nilRR, nilOK := WrapRegistrar(nil)
	require.Nil(t, nilRR)
	require.False(t, nilOK())

	failRR, failOK := WrapRegistrar(&stubRegistrar{regErr: errors.New("register failed")})
	require.Error(t, failRR.Register(t.Context(), &registry.ServiceInstance{}))
	require.False(t, failOK())

	okRR, ok := WrapRegistrar(&stubRegistrar{})
	require.False(t, ok())
	require.NoError(t, okRR.Register(t.Context(), &registry.ServiceInstance{}))
	require.True(t, ok())
	require.NoError(t, okRR.Deregister(t.Context(), &registry.ServiceInstance{}))
	require.False(t, ok())

	for _, s := range []string{"starting", "ready", "unavailable"} {
		require.True(t, AdmissionOpenable(s), s)
	}

	for _, s := range []string{"failed", "draining", "drained"} {
		require.False(t, AdmissionOpenable(s), s)
	}
}

func TestArmRuntimeLogsAndInitRedisLogger(t *testing.T) {
	t.Setenv("LARES_STARTUP_SERIAL", "1")

	InitRedisLogger()
	InitRedisLogger()

	calls := 0
	disarm := ArmRuntimeLogs(func() { calls++ })

	OpenRuntimeLogs()
	OpenRuntimeLogs()
	disarm()
	require.Equal(t, 1, calls)

	disarm2 := ArmRuntimeLogs(func() { calls++ })
	disarm2()
	OpenRuntimeLogs()
	require.Equal(t, 1, calls)
}

func TestRecoverStartupAndWriteFailure(t *testing.T) {
	t.Parallel()

	stage, err := RecoverStartup(func() (string, error) {
		panic("raw-dsn-secret")
	})
	require.Equal(t, StageStartupPanic, stage)
	require.ErrorIs(t, err, ErrStartupPanic)

	stage, err = RecoverStartup(func() (string, error) {
		return StageDependencyInit, errors.New("boom")
	})
	require.Equal(t, StageDependencyInit, stage)
	require.EqualError(t, err, "boom")

	var out bytes.Buffer

	WriteFailure(&out, "account", StageConfigRequired)
	require.Equal(t, "account command failed stage=config_required\n", out.String())

	out.Reset()
	WriteFailure(&out, "notice", "")
	require.Equal(t, "notice command failed stage=run\n", out.String())
}
