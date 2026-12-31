package server

import (
	"context"
	"log/slog"

	"github.com/go-kratos/kratos/contrib/otel/v3/tracing"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/middleware/logging"
	"github.com/go-kratos/kratos/v3/middleware/metadata"
	"github.com/go-kratos/kratos/v3/middleware/recovery"
	"github.com/go-kratos/kratos/v3/transport"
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
	return NewGRPCServerWithCallers(c, logger, v1Admin, admission, nil)
}

func NewWiredGRPCServer(c *conf.Server, logger *slog.Logger,
	v1Admin *v1.AccountAdmin, admission *Admission,
) (*kgrpc.Server, error) {
	callers, err := AdminCallersFromEnv()
	if err != nil {
		return nil, err
	}

	return NewGRPCServerWithCallers(c, logger, v1Admin, admission, callers), nil
}

func NewGRPCServerWithCallers(c *conf.Server, logger *slog.Logger,
	v1Admin *v1.AccountAdmin, admission *Admission, callers *AdminCallers,
) *kgrpc.Server {
	var opts = []kgrpc.ServerOption{
		kgrpc.UnaryInterceptor(admission.Unary),
		kgrpc.Middleware(
			newGRPCMiddlewareWithCallers(admission, newGRPCRequestLogger(logger), newGRPCRecoveryLogger(logger), callers),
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
		grpc.InitialConnWindowSize(1<<20),
		grpc.InitialWindowSize(1<<20),
		grpc.MaxConcurrentStreams(1024),
	))

	srv := kgrpc.NewServer(opts...)
	adminv1.RegisterAccountAdminServer(srv, v1Admin)

	return srv
}

func newGRPCMiddleware(admission *Admission, requestLogger, recoveryLogger *slog.Logger) middleware.Middleware {
	return newGRPCMiddlewareWithCallers(admission, requestLogger, recoveryLogger, allowAllTestCallers())
}

func newGRPCMiddlewareWithCallers(admission *Admission, requestLogger, recoveryLogger *slog.Logger, callers *AdminCallers) middleware.Middleware {
	return middleware.Chain(
		admission.recorder().middleware(),
		recovery.Recovery(recovery.WithLogger(recoveryLogger)),
		metadata.Server(),
		tracing.Server(),
		metrics.Server(),
		logging.Server(requestLogger),
		callers.Unary,
	)
}

func newGRPCRequestLogger(logger *slog.Logger) *slog.Logger {
	if logger == nil {
		logger = slog.Default()
	}

	return slog.New(grpcRequestLogHandler{httpLogHandler{logger.Handler()}})
}

func newGRPCRecoveryLogger(logger *slog.Logger) *slog.Logger {
	if logger == nil {
		logger = slog.Default()
	}

	return slog.New(grpcRecoveryLogHandler{logger.Handler()})
}

func accountAdminOperation(op string) string {
	switch op {
	case adminv1.OperationAccountAdminGetById, adminv1.OperationAccountAdminList:
		return op
	default:
		return "unknown"
	}
}

// grpcRequestLogHandler reuses the HTTP summary allowlist, fixes the message,
// and restricts operation values to registered AccountAdmin operations.
type grpcRequestLogHandler struct{ httpLogHandler }

func (h grpcRequestLogHandler) Handle(ctx context.Context, r slog.Record) error {
	summary := slog.NewRecord(r.Time, r.Level, "server request", r.PC)
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "operation" {
			summary.AddAttrs(slog.String("operation", accountAdminOperation(a.Value.String())))
		} else {
			summary.AddAttrs(a)
		}

		return true
	})

	return h.httpLogHandler.Handle(ctx, summary)
}

func (h grpcRequestLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	filtered := make([]slog.Attr, 0, len(attrs))

	for _, a := range attrs {
		switch a.Key {
		case "kind", "component", "code", "latency":
			filtered = append(filtered, a)
		case "operation":
			filtered = append(filtered, slog.String("operation", accountAdminOperation(a.Value.String())))
		}
	}

	return grpcRequestLogHandler{httpLogHandler{h.Handler.WithAttrs(filtered)}}
}

func (h grpcRequestLogHandler) WithGroup(name string) slog.Handler {
	return grpcRequestLogHandler{httpLogHandler{h.Handler.WithGroup(name)}}
}

// grpcRecoveryLogHandler drops Kratos panic/request/stack attributes while
// preserving fixed identifiable server diagnostics from transport context.
type grpcRecoveryLogHandler struct{ slog.Handler }

func (h grpcRecoveryLogHandler) Handle(ctx context.Context, r slog.Record) error {
	component := "grpc"
	operation := "unknown"

	if info, ok := transport.FromServerContext(ctx); ok {
		if kind := info.Kind().String(); kind != "" {
			component = kind
		}

		operation = accountAdminOperation(info.Operation())
	}

	summary := slog.NewRecord(r.Time, r.Level, "panic recovered", r.PC)
	summary.AddAttrs(
		slog.String("kind", "server"),
		slog.String("component", component),
		slog.String("operation", operation),
		slog.Int64("code", int64(recovery.ErrUnknownRequest.Code)),
	)

	return h.Handler.Handle(ctx, summary)
}

func (h grpcRecoveryLogHandler) WithAttrs([]slog.Attr) slog.Handler {
	return grpcRecoveryLogHandler{h.Handler}
}

func (h grpcRecoveryLogHandler) WithGroup(name string) slog.Handler {
	return grpcRecoveryLogHandler{h.Handler.WithGroup(name)}
}
