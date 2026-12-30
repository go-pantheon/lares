package startup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"

	"github.com/go-kratos/kratos/v3/config"
)

const (
	StageArguments      = "arguments"
	StageMode           = "mode"
	StageControl        = "control"
	StageConfigPath     = "config_path"
	StageConfigLoad     = "config_load"
	StageConfigScan     = "config_scan"
	StageConfigRequired = "config_required"
	StageConfigClose    = "config_close"
	StageDependencyInit = "dependency_init"
	StageStartupPanic   = "startup_panic"
	StageRun            = "run"
)

var ErrStartupPanic = errors.New("startup panic recovered")

// LogState captures default slog and stdlib log settings for restoration.
type LogState struct {
	logger *slog.Logger
	out    io.Writer
	flags  int
	valid  bool
}

// SilenceLogs suppresses default slog and stdlib log output and returns the
// previous state so callers can restore it once startup finishes.
func SilenceLogs() LogState {
	state := LogState{
		logger: slog.Default(),
		out:    log.Writer(),
		flags:  log.Flags(),
		valid:  true,
	}

	slog.SetDefault(slog.New(slog.DiscardHandler))
	log.SetOutput(io.Discard)

	return state
}

// Restore restores the previously captured slog and stdlib log settings.
func (s LogState) Restore() {
	if !s.valid {
		return
	}

	slog.SetDefault(s.logger)
	log.SetFlags(s.flags)
	log.SetOutput(s.out)
}

// RestoreWithLogger installs logger as slog.Default and restores stdlib log
// writer and flags captured before startup silencing.
func (s LogState) RestoreWithLogger(logger *slog.Logger) {
	if logger != nil {
		slog.SetDefault(logger)
	} else if s.valid {
		slog.SetDefault(s.logger)
	}

	if s.valid {
		log.SetFlags(s.flags)
		log.SetOutput(s.out)
	}
}

// SnapshotSource wraps a Kratos config.Source for one-shot snapshot loading
// without starting a real asynchronous watch on the underlying source.
func SnapshotSource(src config.Source) config.Source {
	return snapshotSource{src: src}
}

type snapshotSource struct {
	src config.Source
}

func (s snapshotSource) Load() ([]*config.KeyValue, error) {
	return s.src.Load()
}

func (snapshotSource) Watch() (config.Watcher, error) {
	return &noopWatcher{}, nil
}

type noopWatcher struct{}

func (*noopWatcher) Next() ([]*config.KeyValue, error) {
	return nil, context.Canceled
}

func (*noopWatcher) Stop() error {
	return nil
}

// LoadSnapshot loads, scans, and closes a one-shot Kratos config snapshot while
// keeping default slog and stdlib log silenced and recovering panics.
func LoadSnapshot(sources []config.Source, scan func(config.Config) error) (string, error) {
	wrapped := make([]config.Source, 0, len(sources))
	for _, src := range sources {
		wrapped = append(wrapped, SnapshotSource(src))
	}

	c := config.New(config.WithSource(wrapped...))

	return loadAndClose(c, scan)
}

func loadAndClose(c config.Config, scan func(config.Config) error) (stage string, err error) {
	state := SilenceLogs()
	defer state.Restore()

	return RecoverStartup(func() (string, error) {
		if err := c.Load(); err != nil {
			_ = c.Close()
			return StageConfigLoad, err
		}

		if err := scan(c); err != nil {
			_ = c.Close()
			return StageConfigScan, err
		}

		if err := c.Close(); err != nil {
			return StageConfigClose, err
		}

		return "", nil
	})
}

// RecoverStartup executes fn and converts any panic into StageStartupPanic
// without exposing panic values or stack traces.
func RecoverStartup(fn func() (string, error)) (stage string, err error) {
	defer func() {
		if r := recover(); r != nil {
			stage = StageStartupPanic
			err = ErrStartupPanic
		}
	}()

	return fn()
}

// NewGatedLogger initializes the service logger via initFn, immediately keeps
// default slog and stdlib log silenced, and returns a gated logger whose output
// stays suppressed during dependency initialization until open is called.
func NewGatedLogger(initFn func() *slog.Logger) (serviceLogger, gatedLogger *slog.Logger, open func()) {
	serviceLogger = initFn()

	// xlog.Init installs serviceLogger as slog.Default(). Keep default slog and
	// stdlib log silent until dependency initialization completes so failures and
	// cleanup cannot emit raw errors or xlog config attributes.
	slog.SetDefault(slog.New(slog.DiscardHandler))
	log.SetOutput(io.Discard)

	enabled := &atomic.Bool{}
	gatedLogger = slog.New(gateHandler{
		next: serviceLogger.Handler(),
		open: enabled,
	})

	var once sync.Once

	return serviceLogger, gatedLogger, func() {
		once.Do(func() {
			enabled.Store(true)
		})
	}
}

type gateHandler struct {
	next slog.Handler
	open *atomic.Bool
}

func (g gateHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return g.open.Load() && g.next.Enabled(ctx, level)
}

func (g gateHandler) Handle(ctx context.Context, r slog.Record) error {
	if !g.open.Load() {
		return nil
	}

	return g.next.Handle(ctx, r)
}

func (g gateHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return gateHandler{next: g.next.WithAttrs(attrs), open: g.open}
}

func (g gateHandler) WithGroup(name string) slog.Handler {
	return gateHandler{next: g.next.WithGroup(name), open: g.open}
}

// WriteFailure writes the fixed, sanitized startup/command failure line.
func WriteFailure(w io.Writer, service, stage string) {
	if stage == "" {
		stage = StageRun
	}

	_, _ = fmt.Fprintf(w, "%s command failed stage=%s\n", service, stage)
}

// FailExit writes the fixed failure line to stderr and exits non-zero.
func FailExit(service, stage string) {
	WriteFailure(os.Stderr, service, stage)
	os.Exit(1)
}
