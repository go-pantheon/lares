package server

import (
	"context"
	"log/slog"
	"strings"

	"github.com/go-kratos/kratos/contrib/otel/v3/tracing"
	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/middleware/logging"
	"github.com/go-kratos/kratos/v3/middleware/metadata"
	"github.com/go-kratos/kratos/v3/middleware/recovery"
	"github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-kit/metrics"
	"github.com/go-pantheon/fabrica-net/http/protohttp"
	adv1 "github.com/go-pantheon/lares/app/account/internal/admin/service/v1"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	ifacev1 "github.com/go-pantheon/lares/app/account/internal/http/service/v1"
	adminv1 "github.com/go-pantheon/lares/gen/api/server/account/admin/account/v1"
	interfacev1 "github.com/go-pantheon/lares/gen/api/server/account/interface/account/v1"
)

func NewHTTPServer(label *conf.Label, c *conf.Server, logger *slog.Logger,
	v1Iface *ifacev1.AccountInterface,
	v1Admin *adv1.AccountAdmin, admission *Admission,
) *http.Server {
	if logger == nil {
		logger = slog.Default()
	}

	httpLogger := slog.New(httpLogHandler{logger.Handler()})

	var opts = []http.ServerOption{
		protohttp.JSON,
		http.Filter(admission.Filter),
		http.ErrorEncoder(func(w http.ResponseWriter, r *http.Request, err error) {
			// Binding happens before the account service can sanitize errors.
			if kerrors.Reason(err) == "CODEC" {
				admission.recorder().observeOuterCodec(r.Context())
				err = kerrors.BadRequest("CODEC", "invalid request")
			}
			http.DefaultErrorEncoder(w, r, err)
		}),
		http.Middleware(
			middleware.Chain(
				admission.recorder().middleware(),
				recovery.Recovery(recovery.WithLogger(httpLogger)),
				metadata.Server(),
				tracing.Server(),
				metrics.Server(),
				logging.Server(httpLogger),
				defaultAuthRateLimiterFromEnv().middleware(),
			)),
	}

	if c.Http.Network != "" {
		opts = append(opts, http.Network(c.Http.Network))
	}

	if c.Http.Addr != "" {
		opts = append(opts, http.Address(c.Http.Addr))
	}

	if c.Http.Timeout != nil {
		opts = append(opts, http.Timeout(c.Http.Timeout.AsDuration()))
	}

	s := http.NewServer(opts...)
	s.ConnState = admission.ConnState
	admission.SetStopKeepAlive(func() { s.SetKeepAlivesEnabled(false) })

	interfacev1.RegisterAccountInterfaceHTTPServer(s, v1Iface)

	if strings.ToLower(label.Profile) == "dev" {
		adminv1.RegisterAccountAdminHTTPServer(s, v1Admin)
	}

	return s
}

// Both Kratos request logging and recovery attach raw request data. Forward
// only the transport summary, never request, panic, error, or stack values.
type httpLogHandler struct{ slog.Handler }

func (h httpLogHandler) Handle(ctx context.Context, r slog.Record) error {
	summary := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "kind", "component", "operation", "code", "latency":
			summary.AddAttrs(a)
		}

		return true
	})

	return h.Handler.Handle(ctx, summary)
}
