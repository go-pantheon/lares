package server

import (
	"log/slog"
	"strings"

	"github.com/go-kratos/kratos/contrib/otel/v3/tracing"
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
	v1Admin *adv1.AccountAdmin,
) *http.Server {
	var opts = []http.ServerOption{
		protohttp.JSON,
		http.Middleware(
			middleware.Chain(
				recovery.Recovery(recovery.WithLogger(logger)),
				metadata.Server(),
				tracing.Server(),
				metrics.Server(),
				logging.Server(logger),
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

	interfacev1.RegisterAccountInterfaceHTTPServer(s, v1Iface)

	if strings.ToLower(label.Profile) == "dev" {
		adminv1.RegisterAccountAdminHTTPServer(s, v1Admin)
	}

	return s
}
