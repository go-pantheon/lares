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
	v1 "github.com/go-pantheon/lares/app/notice/internal/admin/service/v1"
	"github.com/go-pantheon/lares/app/notice/internal/conf"
	adminv1 "github.com/go-pantheon/lares/gen/api/server/notice/admin/notice/v1"
	"github.com/go-pantheon/lares/internal/admission"
	"google.golang.org/grpc"
)

func NewGRPCServer(c *conf.Server, logger *slog.Logger,
	noticeAdminV1 *v1.NoticeAdmin, a *admission.Admission,
) *kgrpc.Server {
	if a == nil {
		// Always fail closed if no admission controller is supplied.
		a = admission.NewNotice()
	}

	grpcLogger := newTransportLogger(logger)

	var opts = []kgrpc.ServerOption{
		kgrpc.UnaryInterceptor(a.Unary),
		kgrpc.Middleware(
			middleware.Chain(
				recovery.Recovery(recovery.WithLogger(grpcLogger)),
				metadata.Server(),
				tracing.Server(),
				metrics.Server(),
				logging.Server(grpcLogger),
			),
		),
	}

	if grpcCfg := c.GetGrpc(); grpcCfg != nil {
		if grpcCfg.Network != "" {
			opts = append(opts, kgrpc.Network(grpcCfg.Network))
		}

		if grpcCfg.Addr != "" {
			opts = append(opts, kgrpc.Address(grpcCfg.Addr))
		}

		if grpcCfg.Timeout != nil {
			opts = append(opts, kgrpc.Timeout(grpcCfg.Timeout.AsDuration()))
		}
	}

	opts = append(opts, kgrpc.Options(
		grpc.StatsHandler(a),
		grpc.InitialConnWindowSize(1<<30),
		grpc.InitialWindowSize(1<<30),
		grpc.MaxConcurrentStreams(math.MaxInt32),
	))

	srv := kgrpc.NewServer(opts...)
	adminv1.RegisterNoticeAdminServer(srv, noticeAdminV1)

	return srv
}
