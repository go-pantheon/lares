package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log"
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
)

func newApp(hs *http.Server, gs *grpc.Server, health *health.Server, label *conf.Label, rr registry.Registrar, logger *slog.Logger, a *admission.Admission) (*kratos.App, func(), error) {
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

	cleanup, err := a.ListenControl()
	if err != nil {
		return nil, nil, err
	}

	opts := a.Registration(admission.Label{
		Service: label.Service,
		Profile: label.Profile,
		Version: label.Version,
		Color:   label.Color,
		Node:    label.Node,
	}, httpURL, grpcURL)
	opts = append(opts, kratos.Logger(logger))
	opts = append(opts, a.Lifecycle(rr, health, hs, gs)...)

	return kratos.New(opts...), cleanup, nil
}

func main() {
	args := os.Args[1:]
	if len(args) > 0 && strings.HasPrefix(args[0], "-drain") {
		exitOnError(controlCommand(args, os.Stdout, admission.Control))
		return
	}

	exitOnError(run(args))
}

func exitOnError(err error) {
	if err != nil {
		// Configuration, transport and database errors may include credentials.
		slog.Error("notice command failed")
		os.Exit(1)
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

func loadConfig(flagConf string) (*conf.Bootstrap, *conf.Registry, error) {
	var (
		bc conf.Bootstrap
		rc conf.Registry
	)

	// Kratos logs raw config on decode failure. Silence default slog while
	// loading and closing the config source, then restore the caller's logger
	// and stdlib log writer/flags intact.
	prevLogger := slog.Default()
	prevOut := log.Writer()
	prevFlags := log.Flags()

	slog.SetDefault(slog.New(slog.DiscardHandler))

	defer func() {
		slog.SetDefault(prevLogger)
		log.SetFlags(prevFlags)
		log.SetOutput(prevOut)
	}()

	c := config.New(
		config.WithSource(
			env.NewSource(profile.OrgPrefix),
			file.NewSource(flagConf),
		),
	)
	defer func() { _ = c.Close() }()

	if err := c.Load(); err != nil {
		return nil, nil, err
	}

	if err := c.Scan(&bc); err != nil {
		return nil, nil, err
	}

	if err := c.Scan(&rc); err != nil {
		return nil, nil, err
	}

	return &bc, &rc, nil
}

func run(args []string) error {
	flags := flag.NewFlagSet("notice", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	dir := flags.String("conf", "app/notice/configs", "config path")

	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return errors.New("invalid notice arguments")
	}

	flagConf, err := filepath.Abs(*dir)
	if err != nil {
		return err
	}

	bc, rc, err := loadConfig(flagConf)
	if err != nil {
		return err
	}

	return serve(bc, rc)
}

func serve(bc *conf.Bootstrap, rc *conf.Registry) error {
	if bc.Label == nil || bc.Data == nil || bc.Server.GetHttp() == nil || bc.Server.GetGrpc() == nil ||
		bc.Server.GetHealth() == "" || bc.Log == nil || bc.Trace == nil {
		return errors.New("incomplete notice service configuration")
	}

	if bc.Label.Zone > math.MaxUint8 {
		return errors.New("invalid notice zone")
	}

	profile.Init(bc.Label.Service, bc.Label.Profile, bc.Label.Color, bc.Label.Zone, bc.Label.Version, bc.Label.Node)

	if err := xtime.InitSimple(bc.Label.Language); err != nil {
		return err
	}

	if err := trace.Init(bc.Trace.Endpoint, bc.Label.Service, bc.Label.Profile, bc.Label.Color); err != nil {
		return err
	}

	metrics.Init(bc.Label.Service)

	logger := xlog.Init(bc.Log.Type, bc.Log.Level, bc.Label.Profile, bc.Label.Color, bc.Label.Service, bc.Label.Version, bc.Label.Node)

	app, cleanup, err := initApp(bc.Server, bc.Label, rc, bc.Data, logger, health.NewServer(bc.Server.Health))
	if err != nil {
		return err
	}
	defer cleanup()

	return app.Run()
}
