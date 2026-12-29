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
	adv1 "github.com/go-pantheon/lares/app/notice/internal/admin/service/v1"
	"github.com/go-pantheon/lares/app/notice/internal/conf"
	ifacev1 "github.com/go-pantheon/lares/app/notice/internal/http/service/v1"
	adminv1 "github.com/go-pantheon/lares/gen/api/server/notice/admin/notice/v1"
	interfacev1 "github.com/go-pantheon/lares/gen/api/server/notice/interface/notice/v1"
	"github.com/go-pantheon/lares/internal/admission"
)

func NewHTTPServer(label *conf.Label, c *conf.Server, logger *slog.Logger,
	noticeIfaceV1 *ifacev1.NoticeInterface,
	noticeAdminV1 *adv1.NoticeAdmin, a *admission.Admission,
) *http.Server {
	if a == nil {
		// Always fail closed if no admission controller is supplied.
		a = admission.NewNotice()
	}

	httpLogger := newTransportLogger(logger)

	var opts = []http.ServerOption{
		protohttp.JSON,
		http.Filter(a.Filter),
		http.ErrorEncoder(func(w http.ResponseWriter, r *http.Request, err error) {
			// Binding happens before the notice service can sanitize errors.
			if kerrors.Reason(err) == "CODEC" {
				err = kerrors.BadRequest("CODEC", "invalid request")
			} else if err != nil {
				if se := kerrors.FromError(err); se.Reason == kerrors.UnknownReason {
					err = kerrors.InternalServer(kerrors.UnknownReason, "notice request failed")
				}
			}

			http.DefaultErrorEncoder(w, r, err)
		}),
		http.Middleware(
			middleware.Chain(
				recovery.Recovery(recovery.WithLogger(httpLogger)),
				metadata.Server(),
				tracing.Server(),
				metrics.Server(),
				logging.Server(httpLogger),
			)),
	}

	if httpCfg := c.GetHttp(); httpCfg != nil {
		if httpCfg.Network != "" {
			opts = append(opts, http.Network(httpCfg.Network))
		}

		if httpCfg.Addr != "" {
			opts = append(opts, http.Address(httpCfg.Addr))
		}

		if httpCfg.Timeout != nil {
			opts = append(opts, http.Timeout(httpCfg.Timeout.AsDuration()))
		}
	}

	s := http.NewServer(opts...)
	s.ConnState = a.ConnState
	a.SetStopKeepAlive(func() { s.SetKeepAlivesEnabled(false) })

	interfacev1.RegisterNoticeInterfaceHTTPServer(s, noticeIfaceV1)

	if label != nil && strings.ToLower(label.Profile) == "dev" {
		adminv1.RegisterNoticeAdminHTTPServer(s, noticeAdminV1)
	}

	return s
}

func newTransportLogger(logger *slog.Logger) *slog.Logger {
	if logger == nil {
		logger = slog.Default()
	}

	return slog.New(transportLogHandler{logger.Handler()})
}

// Both Kratos request logging and recovery attach raw request data. Forward
// only the transport summary, never request, panic, error, or stack values.
type transportLogHandler struct{ slog.Handler }

func (h transportLogHandler) Handle(ctx context.Context, r slog.Record) error {
	summary := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		if allowedTransportLogAttr(a.Key) {
			summary.AddAttrs(a)
		}

		return true
	})

	return h.Handler.Handle(ctx, summary)
}

func (h transportLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	filtered := make([]slog.Attr, 0, len(attrs))

	for _, a := range attrs {
		if allowedTransportLogAttr(a.Key) {
			filtered = append(filtered, a)
		}
	}

	return transportLogHandler{h.Handler.WithAttrs(filtered)}
}

func (h transportLogHandler) WithGroup(name string) slog.Handler {
	return transportLogHandler{h.Handler.WithGroup(name)}
}

func allowedTransportLogAttr(key string) bool {
	switch key {
	case "kind", "component", "operation", "code", "latency":
		return true
	default:
		return false
	}
}
