package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/config"
	"github.com/go-kratos/kratos/v3/config/env"
	"github.com/go-kratos/kratos/v3/config/file"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-kit/metrics"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/trace"
	"github.com/go-pantheon/fabrica-kit/xlog"
	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/fabrica-util/xtime"
	"github.com/go-pantheon/lares/app/notice/internal/conf"
	"github.com/go-pantheon/lares/internal/admission"
	"github.com/go-pantheon/lares/internal/startup"
)

func newApp(hs *http.Server, gs *grpc.Server, health *health.Server, label *conf.Label, rr registry.Registrar, logger *slog.Logger, a *admission.Admission) (*kratos.App, func(), error) {
	if a == nil {
		return nil, nil, errors.New("invalid notice application configuration")
	}

	return newAppWithControl(hs, gs, health, label, rr, logger, a, a.ListenControl)
}

func newAppWithControl(hs *http.Server, gs *grpc.Server, health *health.Server, label *conf.Label, rr registry.Registrar, logger *slog.Logger, a *admission.Admission, listenControl func() (func(), error)) (*kratos.App, func(), error) {
	if label == nil || label.Zone > math.MaxUint8 || health == nil || a == nil {
		return nil, nil, errors.New("invalid notice application configuration")
	}

	health.HandleFunc("/readyz", a.Ready)
	// Endpoint binds the actual Kratos listener. Register business endpoints only.
	if _, err := health.Endpoint(); err != nil {
		return nil, nil, err
	}

	if hs == nil || gs == nil {
		return nil, nil, errors.New("notice servers unavailable")
	}

	httpURL, err := hs.Endpoint()
	if err != nil {
		return nil, nil, err
	}

	grpcURL, err := gs.Endpoint()
	if err != nil {
		return nil, nil, err
	}

	if httpURL.Hostname() == "" || grpcURL.Hostname() == "" {
		return nil, nil, errors.New("notice endpoints unavailable")
	}

	profile.SetGRPCEndpoint(grpcURL)

	cleanup, err := listenControl()
	if err != nil {
		return nil, nil, err
	}

	trackedRR, registered := startup.WrapRegistrar(rr)

	opts := a.Registration(admission.Label{
		Service: label.Service,
		Profile: label.Profile,
		Version: label.Version,
		Color:   label.Color,
		Node:    label.Node,
	}, httpURL, grpcURL)
	opts = append(opts, kratos.Logger(logger))
	opts = append(opts, a.Lifecycle(trackedRR, health, hs, gs)...)
	opts = append(opts, kratos.AfterStart(func(ctx context.Context) error {
		if ctx.Err() == nil && registered() && startup.AdmissionOpenable(a.Status().State) {
			startup.OpenRuntimeLogs()
		}

		return nil
	}))

	return kratos.New(opts...), cleanup, nil
}

func main() {
	startup.InitRedisLogger()

	args := os.Args[1:]
	if len(args) > 0 && strings.HasPrefix(args[0], "-drain") {
		exitOnStageError(startup.StageControl, controlCommand(args, os.Stdout, admission.Control))
		return
	}

	logState := startup.SilenceLogs()
	stage, err := runWithLogState(args, logState)
	exitOnStageError(stage, err)
}

func exitOnError(err error) {
	exitOnStageError(startup.StageRun, err)
}

func exitOnStageError(stage string, err error) {
	if err != nil {
		startup.FailExit("notice", stage)
	}
}

func controlCommand(args []string, out io.Writer, query func(context.Context, string) (admission.Status, error)) error {
	var id string

	switch {
	case len(args) == 1 && args[0] == "-drain-status":
	case len(args) == 2 && args[0] == "-drain" && args[1] != "":
		id = args[1]
	default:
		return errors.New("invalid notice control command")
	}

	s, err := query(context.Background(), id)
	if err != nil {
		return err
	}

	return json.NewEncoder(out).Encode(s)
}

func loadConfig(flagConf string) (*conf.Bootstrap, *conf.Registry, string, error) {
	var (
		bc conf.Bootstrap
		rc conf.Registry
	)

	stage, err := startup.LoadSnapshot([]config.Source{
		env.NewSource(profile.OrgPrefix),
		file.NewSource(flagConf),
	}, func(c config.Config) error {
		if err := c.Scan(&bc); err != nil {
			return err
		}

		return c.Scan(&rc)
	})
	if err != nil {
		return nil, nil, stage, err
	}

	return &bc, &rc, "", nil
}

func runWithLogState(args []string, logState startup.LogState) (string, error) {
	flags := flag.NewFlagSet("notice", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	dir := flags.String("conf", "app/notice/configs", "config path")

	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return startup.StageArguments, errors.New("invalid notice arguments")
	}

	flagConf, err := filepath.Abs(*dir)
	if err != nil {
		return startup.StageConfigPath, err
	}

	bc, rc, stage, err := loadConfig(flagConf)
	if err != nil {
		return stage, err
	}

	return serveWithLogState(bc, rc, logState)
}

func serveWithLogState(bc *conf.Bootstrap, rc *conf.Registry, logState startup.LogState) (string, error) {
	var (
		app           *kratos.App
		cleanup       func()
		serviceLogger *slog.Logger
		openLogs      func()
	)

	stage, err := startup.RecoverStartup(func() (string, error) {
		if bc.Label == nil || bc.Data == nil || bc.Server.GetHttp() == nil || bc.Server.GetGrpc() == nil ||
			bc.Server.GetHealth() == "" || bc.Log == nil || bc.Trace == nil {
			return startup.StageConfigRequired, errors.New("incomplete notice service configuration")
		}

		if bc.Label.Zone > math.MaxUint8 {
			return startup.StageConfigRequired, errors.New("invalid notice zone")
		}

		profile.Init(bc.Label.Service, bc.Label.Profile, bc.Label.Color, bc.Label.Zone, bc.Label.Version, bc.Label.Node)

		if err := xtime.InitSimple(bc.Label.Language); err != nil {
			return startup.StageDependencyInit, err
		}

		if err := trace.Init(bc.Trace.Endpoint, bc.Label.Service, bc.Label.Profile, bc.Label.Color); err != nil {
			return startup.StageDependencyInit, err
		}

		metrics.Init(bc.Label.Service)

		var gatedLogger *slog.Logger

		serviceLogger, gatedLogger, openLogs = startup.NewGatedLogger(func() *slog.Logger {
			return xlog.Init(bc.Log.Type, bc.Log.Level, bc.Label.Profile, bc.Label.Color, bc.Label.Service, bc.Label.Version, bc.Label.Node)
		})

		var initErr error

		app, cleanup, initErr = initApp(bc.Server, bc.Label, rc, bc.Data, gatedLogger, health.NewServer(bc.Server.Health))
		if initErr != nil {
			return startup.StageDependencyInit, initErr
		}

		return "", nil
	})
	if err != nil {
		return stage, err
	}

	defer cleanup()

	disarm := startup.ArmRuntimeLogs(func() {
		openLogs()
		logState.RestoreWithLogger(serviceLogger)
	})
	defer disarm()

	if err := app.Run(); err != nil {
		return startup.StageRun, err
	}

	return "", nil
}
