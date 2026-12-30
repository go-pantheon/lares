package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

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
	"github.com/go-pantheon/lares/app/account/internal/conf"
	accountdata "github.com/go-pantheon/lares/app/account/internal/http/data"
	ifacev1 "github.com/go-pantheon/lares/app/account/internal/http/service/v1"
	"github.com/go-pantheon/lares/app/account/internal/pkg/security"
	"github.com/go-pantheon/lares/app/account/internal/server"
	"github.com/go-pantheon/lares/internal/startup"
)

func newApp(hs *http.Server, gs *grpc.Server, health *health.Server, label *conf.Label, rr registry.Registrar, logger *slog.Logger, admission *server.Admission) (*kratos.App, func(), error) {
	return newAppWithControl(hs, gs, health, label, rr, logger, admission, admission.ListenControl)
}

func newAppWithControl(hs *http.Server, gs *grpc.Server, health *health.Server, label *conf.Label, rr registry.Registrar, logger *slog.Logger, admission *server.Admission, listenControl func() (func(), error)) (*kratos.App, func(), error) {
	health.HandleFunc("/readyz", admission.Ready)
	// Endpoint binds the actual Kratos listener. Register business endpoints only.
	if _, err := health.Endpoint(); err != nil {
		return nil, nil, err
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
		return nil, nil, errors.New("account endpoints unavailable")
	}

	profile.SetGRPCEndpoint(grpcURL)

	cleanup, err := listenControl()
	if err != nil {
		return nil, nil, err
	}

	trackedRR, registered := startup.WrapRegistrar(rr)

	opts := admission.Registration(label, httpURL, grpcURL)
	opts = append(opts, kratos.Logger(logger))
	opts = append(opts, admission.Lifecycle(trackedRR, health, hs, gs)...)
	opts = append(opts, kratos.AfterStart(func(ctx context.Context) error {
		if ctx.Err() == nil && registered() && startup.AdmissionOpenable(admission.Status().State) {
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
		exitOnStageError(startup.StageControl, controlCommand(args, os.Stdout, server.Control))
		return
	}

	raw, present := os.LookupEnv("PANTHEON_SCHEMA_MODE")
	diagnostic := raw == "init" || (os.Getenv("PANTHEON_NODE") == "account-init" && present && raw != "verify")

	// Keep default slog and stdlib log silenced throughout startup until
	// registration and AfterStart succeed, avoiding raw config/DSN leaks.
	logState := startup.SilenceLogs()

	stage, err := runWithLogState(args, raw, present, logState)
	if diagnostic && err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "account init failed stage="+stage)
		os.Exit(1)
	}

	exitOnStageError(stage, err)
}

func exitOnError(err error) {
	exitOnStageError(startup.StageRun, err)
}

func exitOnStageError(stage string, err error) {
	if err != nil {
		startup.FailExit("account", stage)
	}
}

func controlCommand(args []string, out io.Writer, query func(context.Context, string) (server.Status, error)) error {
	var id string

	switch {
	case len(args) == 1 && args[0] == "-drain-status":
	case len(args) == 2 && args[0] == "-drain" && args[1] != "":
		id = args[1]
	default:
		return errors.New("invalid account control command")
	}

	s, err := query(context.Background(), id)
	if err != nil {
		return err
	}

	return json.NewEncoder(out).Encode(s)
}

func schemaMode(value string, present bool) (string, error) {
	if !present {
		return "verify", nil
	}

	if value != "init" && value != "verify" {
		return "", errors.New("invalid schema mode")
	}

	return value, nil
}

func loadConfig(flagConf string, includeService bool) (*conf.Bootstrap, *conf.Registry, *conf.Secret, string, error) {
	var (
		bc conf.Bootstrap
		rc conf.Registry
		sc conf.Secret
	)

	stage, err := startup.LoadSnapshot([]config.Source{
		env.NewSource(profile.OrgPrefix),
		file.NewSource(flagConf),
	}, func(c config.Config) error {
		if err := c.Scan(&bc); err != nil {
			return err
		}

		if !includeService {
			return nil
		}

		if err := c.Scan(&rc); err != nil {
			return err
		}

		return c.Scan(&sc)
	})
	if err != nil {
		return nil, nil, nil, stage, err
	}

	return &bc, &rc, &sc, "", nil
}

func runWithLogState(args []string, rawMode string, present bool, logState startup.LogState) (string, error) {
	flags := flag.NewFlagSet("account", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	dir := flags.String("conf", "app/account/configs", "config path")

	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return startup.StageArguments, errors.New("invalid account arguments")
	}

	mode, err := schemaMode(rawMode, present)
	if err != nil {
		return startup.StageMode, err
	}

	flagConf, err := filepath.Abs(*dir)
	if err != nil {
		return startup.StageConfigPath, err
	}

	bc, rc, sc, stage, err := loadConfig(flagConf, mode != "init")
	if err != nil {
		return stage, err
	}

	if bc.Label == nil || bc.Data == nil {
		return startup.StageConfigRequired, errors.New("missing account configuration")
	}

	if mode == "init" {
		return startup.RecoverStartup(func() (string, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			err := accountdata.InitAccounts(ctx, bc.Data, bc.Label.Zone)

			return accountdata.InitFailureStage(err), err
		})
	}

	return serveWithLogState(bc, rc, sc, logState)
}

func validateAccountEndpoints(httpAddr, grpcAddr string) error {
	ap, err := netip.ParseAddrPort(httpAddr)
	if err != nil || httpAddr != ap.String() || ap.Port() != 8100 ||
		ap.Addr().IsUnspecified() || ap.Addr().Is4In6() || ap.Addr().Zone() != "" ||
		grpcAddr != netip.AddrPortFrom(ap.Addr(), 9100).String() {
		return errors.New("invalid account endpoints")
	}

	return nil
}

func serve(bc *conf.Bootstrap, rc *conf.Registry, sc *conf.Secret) (string, error) {
	logState := startup.SilenceLogs()
	defer logState.Restore()

	return serveWithLogState(bc, rc, sc, logState)
}

func serveWithLogState(bc *conf.Bootstrap, rc *conf.Registry, sc *conf.Secret, logState startup.LogState) (string, error) {
	var (
		app           *kratos.App
		cleanup       func()
		serviceLogger *slog.Logger
		openLogs      func()
	)

	stage, err := startup.RecoverStartup(func() (string, error) {
		if bc.Label == nil || bc.Data == nil || bc.Server.GetHttp() == nil || bc.Server.GetGrpc() == nil ||
			bc.Server.Health == "" || bc.Log == nil || bc.Trace == nil || bc.Platform == nil {
			return startup.StageConfigRequired, errors.New("incomplete account service configuration")
		}

		if err := validateAccountEndpoints(bc.Server.Http.Addr, bc.Server.Grpc.Addr); err != nil {
			return startup.StageConfigRequired, err
		}

		sid, err := ifacev1.ResolveSIDFromEnv()
		if err != nil {
			return startup.StageConfigRequired, err
		}

		if strings.TrimSpace(bc.Data.GetRedis().GetAddr()) == "" {
			return startup.StageConfigRequired, errors.New("redis address is required")
		}

		authColor, err := ifacev1.ParseAuthorizedColor(bc.Label.Color)
		if err != nil {
			return startup.StageConfigRequired, err
		}

		profile.Init(bc.Label.Service, bc.Label.Profile, bc.Label.Color, bc.Label.Zone, bc.Label.Version, bc.Label.Node)

		if err := xtime.InitSimple(bc.Label.Language); err != nil {
			return startup.StageDependencyInit, err
		}

		if err := security.Init(sc); err != nil {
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

		app, cleanup, initErr = initApp(bc.Server, bc.Label, rc, bc.Data, bc.Platform, sid, authColor, gatedLogger, health.NewServer(bc.Server.Health))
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
