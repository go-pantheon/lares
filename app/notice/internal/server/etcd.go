package server

import (
	"context"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/lares/app/notice/internal/conf"
	"github.com/go-pantheon/lares/app/notice/internal/data"
	"github.com/go-pantheon/lares/internal/admission"
	"github.com/google/wire"
)

var ProviderSet = wire.NewSet(admission.NewNotice, NewHTTPServer, NewGRPCServer, NewRegistrar)

func NewRegistrar(cfg *conf.Registry, store *data.Data, a *admission.Admission) (registry.Registrar, func(), error) {
	var (
		endpoints          []string
		username, password string
	)

	if etcdCfg := cfg.GetEtcd(); etcdCfg != nil {
		endpoints = etcdCfg.GetEndpoints()
		username = etcdCfg.GetUsername()
		password = etcdCfg.GetPassword()
	}

	return admission.NewRegistrar(endpoints, username, password, func(ctx context.Context) bool {
		return store != nil && store.Pdb != nil && store.Rdb != nil &&
			store.Pdb.PingContext(ctx) == nil && store.Rdb.Ping(ctx).Err() == nil
	}, a)
}
