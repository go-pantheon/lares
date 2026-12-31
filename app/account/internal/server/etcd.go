package server

import (
	"context"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	"github.com/go-pantheon/lares/app/account/internal/data"
	"github.com/go-pantheon/lares/internal/admission"
	"github.com/google/wire"
)

var ProviderSet = wire.NewSet(NewAdmission, NewHTTPServer, NewWiredGRPCServer, NewRegistrar)

func NewRegistrar(cfg *conf.Registry, store *data.Data, a *Admission) (registry.Registrar, func(), error) {
	var inner *admission.Admission
	if a != nil {
		inner = a.Admission
	}

	return admission.NewRegistrar(
		cfg.GetEtcd().GetEndpoints(),
		cfg.GetEtcd().GetUsername(),
		cfg.GetEtcd().GetPassword(),
		func(ctx context.Context) bool {
			return store.Pdb.PingContext(ctx) == nil && store.Rdb.Ping(ctx).Err() == nil
		},
		inner,
	)
}
