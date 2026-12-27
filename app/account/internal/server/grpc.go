package server

import (
	"log/slog"
	"math"

	"github.com/go-kratos/kratos/contrib/otel/v3/tracing"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/middleware/logging"
	"github.com/go-kratos/kratos/v3/middleware/metadata"
	"github.com/go-kratos/kratos/v3/middleware/recovery"
	kgrpc "github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-pantheon/fabrica-kit/metrics"
	v1 "github.com/go-pantheon/lares/app/account/internal/admin/service/v1"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	adminv1 "github.com/go-pantheon/lares/gen/api/server/account/admin/account/v1"
	"google.golang.org/grpc"
)

func NewGRPCServer(c *conf.Server, logger *slog.Logger,
	v1Admin *v1.AccountAdmin, admission *Admission,
) *kgrpc.Server {
	var opts = []kgrpc.ServerOption{
		kgrpc.UnaryInterceptor(admission.unary),
		kgrpc.Middleware(
			middleware.Chain(
				admission.recorder().middleware(),
				recovery.Recovery(recovery.WithLogger(logger)),
				metadata.Server(),
				tracing.Server(),
				metrics.Server(),
				logging.Server(logger),
			),
		),
	}

	if c.Grpc.Network != "" {
		opts = append(opts, kgrpc.Network(c.Grpc.Network))
	}

	if c.Grpc.Addr != "" {
		opts = append(opts, kgrpc.Address(c.Grpc.Addr))
	}

	if c.Grpc.Timeout != nil {
		opts = append(opts, kgrpc.Timeout(c.Grpc.Timeout.AsDuration()))
	}

	opts = append(opts, kgrpc.Options(
		grpc.StatsHandler(admission),
		grpc.InitialConnWindowSize(1<<30),
		grpc.InitialWindowSize(1<<30),
		grpc.MaxConcurrentStreams(math.MaxInt32),
	))

	srv := kgrpc.NewServer(opts...)
	adminv1.RegisterAccountAdminServer(srv, v1Admin)

	return srv
}
