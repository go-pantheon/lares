package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/lares/app/account/internal/server"
	"github.com/stretchr/testify/require"
)

type signalRegistrar struct{ fail bool }

func (signalRegistrar) Register(context.Context, *registry.ServiceInstance) error {
	return nil
}

func (r signalRegistrar) Deregister(context.Context, *registry.ServiceInstance) error {
	slog.Info("test deregister")

	if r.fail {
		return errors.Join(context.Canceled, errors.New("synthetic-retirement-marker"))
	}

	return nil
}

// Kratos installs its signal handler after AfterStart. Guard that interval in
// the isolated child and signal only this child until Kratos cancels the app.
func signalChild(ctx context.Context) error {
	signal.Notify(make(chan os.Signal, 1), syscall.SIGTERM)

	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
					return
				}
			}
		}
	}()

	return nil
}

func TestAccountSignalExit(t *testing.T) {
	t.Parallel()

	if mode := os.Getenv("LARES_TEST_SIGNAL_CHILD"); mode != "" {
		const addr = "127.0.0.1:0"

		a := server.NewAdmission()
		opts := a.Lifecycle(signalRegistrar{mode == "failed"}, health.NewServer(addr),
			http.NewServer(http.Address(addr)), grpc.NewServer(grpc.Address(addr)))
		logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
		app := kratos.New(append(opts, kratos.Logger(logger), kratos.AfterStart(signalChild))...)
		exitOnError(app.Run())

		return
	}

	executable, err := os.Executable()
	require.NoError(t, err)

	for _, mode := range []string{"normal", "failed"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()

			cmd := exec.CommandContext(ctx, executable, "-test.run=^TestAccountSignalExit$")
			cmd.Env = []string{"LARES_TEST_SIGNAL_CHILD=" + mode, "GOMAXPROCS=2"}
			output, runErr := cmd.CombinedOutput()
			require.NotNil(t, cmd.ProcessState)
			require.Equal(t, 1, strings.Count(string(output), "test deregister"))
			require.NotContains(t, string(output), "synthetic-retirement-marker")

			if mode == "normal" {
				require.NoError(t, runErr)
				require.NotContains(t, string(output), "account command failed")
			} else {
				require.Equal(t, 1, cmd.ProcessState.ExitCode())
				require.Contains(t, string(output), "account command failed")
			}
		})
	}
}
