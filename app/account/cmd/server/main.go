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
	"github.com/go-pantheon/lares/app/account/internal/pkg/security"
	"github.com/go-pantheon/lares/app/account/internal/server"
)

func newApp(hs *http.Server, gs *grpc.Server, health *health.Server, label *conf.Label, rr registry.Registrar, logger *slog.Logger, admission *server.Admission) (*kratos.App, func(), error) {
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

	cleanup, err := admission.ListenControl()
	if err != nil {
		return nil, nil, err
	}

	opts := admission.Registration(label, httpURL, grpcURL)
	opts = append(opts, kratos.Logger(logger))
	opts = append(opts, admission.Lifecycle(rr, health, hs, gs)...)

	return kratos.New(opts...), cleanup, nil
}

func main() {
	args := os.Args[1:]
	if len(args) > 0 && strings.HasPrefix(args[0], "-drain") {
		exitOnError(controlCommand(args, os.Stdout, server.Control))
		return
	}

	raw, present := os.LookupEnv("PANTHEON_SCHEMA_MODE")
	diagnostic := raw == "init" || (os.Getenv("PANTHEON_NODE") == "account-init" && present && raw != "verify")

	if diagnostic {
		// Kratos logs raw config on decode failure. Keep watchers silent until process exit.
		slog.SetDefault(slog.New(slog.DiscardHandler))
	}

	stage, err := run(args, raw, present)
	if diagnostic && err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "account init failed stage="+stage)
		os.Exit(1)
	}

	exitOnError(err)
}

func exitOnError(err error) {
	if err != nil {
		// Configuration, transport and database errors may include credentials.
		slog.Error("account command failed")
		os.Exit(1)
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

func run(args []string, rawMode string, present bool) (string, error) {
	flags := flag.NewFlagSet("account", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	dir := flags.String("conf", "app/account/configs", "config path")

	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return "arguments", errors.New("invalid account arguments")
	}

	mode, err := schemaMode(rawMode, present)
	if err != nil {
		return "mode", err
	}

	flagConf, err := filepath.Abs(*dir)
	if err != nil {
		return "config_path", err
	}

	c := config.New(
		config.WithSource(
			env.NewSource(profile.OrgPrefix),
			file.NewSource(flagConf),
		),
	)
	defer func() { _ = c.Close() }()

	if err := c.Load(); err != nil {
		return "config_load", err
	}

	var bc conf.Bootstrap
	if err := c.Scan(&bc); err != nil {
		return "config_scan", err
	}

	if bc.Label == nil || bc.Data == nil {
		return "config_required", errors.New("missing account configuration")
	}

	if mode == "init" {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		err := accountdata.InitAccounts(ctx, bc.Data, bc.Label.Zone)

		return accountdata.InitFailureStage(err), err
	}

	return "", serve(c, &bc)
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

func serve(c config.Config, bc *conf.Bootstrap) error {
	if bc.Server.GetHttp() == nil || bc.Server.GetGrpc() == nil || bc.Server.Health == "" || bc.Log == nil || bc.Trace == nil || bc.Platform == nil {
		return errors.New("incomplete account service configuration")
	}

	if err := validateAccountEndpoints(bc.Server.Http.Addr, bc.Server.Grpc.Addr); err != nil {
		return err
	}

	if strings.TrimSpace(bc.Data.GetRedis().GetAddr()) == "" {
		return errors.New("redis address is required")
	}

	profile.Init(bc.Label.Service, bc.Label.Profile, bc.Label.Color, bc.Label.Zone, bc.Label.Version, bc.Label.Node)

	if err := xtime.InitSimple(bc.Label.Language); err != nil {
		return err
	}

	var rc conf.Registry
	if err := c.Scan(&rc); err != nil {
		return err
	}

	var sc conf.Secret
	if err := c.Scan(&sc); err != nil {
		return err
	}

	if err := security.Init(&sc); err != nil {
		return err
	}

	if err := trace.Init(bc.Trace.Endpoint, bc.Label.Service, bc.Label.Profile, bc.Label.Color); err != nil {
		return err
	}

	metrics.Init(bc.Label.Service)
	logger := xlog.Init(bc.Log.Type, bc.Log.Level, bc.Label.Profile, bc.Label.Color, bc.Label.Service, bc.Label.Version, bc.Label.Node)

	app, cleanup, err := initApp(bc.Server, bc.Label, &rc, bc.Data, bc.Platform, logger, health.NewServer(bc.Server.Health))
	if err != nil {
		return err
	}
	defer cleanup()

	return app.Run()
}
