package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	"github.com/go-pantheon/lares/app/account/internal/data"
	"github.com/google/wire"
	etcdclient "go.etcd.io/etcd/client/v3"
)

var ProviderSet = wire.NewSet(NewAdmission, NewHTTPServer, NewGRPCServer, NewRegistrar)

var errRegistration = errors.New("account registration lost")

// Use the Kratos key and encoding, but never recreate a lost generation or
// delete another lease's key on shutdown.
type registrar struct {
	client       *etcdclient.Client
	admission    *Admission
	dependencies func(context.Context) bool
	key          string
	value        []byte
	lease        etcdclient.LeaseID
	revision     int64
	cancel       context.CancelFunc
	wg           sync.WaitGroup
}

func NewRegistrar(cfg *conf.Registry, store *data.Data, a *Admission) (registry.Registrar, func(), error) {
	if len(cfg.GetEtcd().GetEndpoints()) == 0 {
		return nil, nil, errRegistration
	}

	client, err := etcdclient.New(etcdclient.Config{
		Endpoints:   cfg.Etcd.Endpoints,
		Username:    cfg.Etcd.Username,
		Password:    cfg.Etcd.Password,
		DialTimeout: 3 * time.Second,
	})
	if err != nil {
		return nil, nil, errRegistration
	}

	r := &registrar{client: client, admission: a, dependencies: func(ctx context.Context) bool {
		return store.Pdb.PingContext(ctx) == nil && store.Rdb.Ping(ctx).Err() == nil
	}}

	return r, func() {
		r.stop()

		_ = client.Close()
	}, nil
}

func (r *registrar) Register(ctx context.Context, s *registry.ServiceInstance) error {
	if s.ID != r.admission.ID() || s.Name == "" || !r.dependencies(ctx) {
		return errRegistration
	}

	value, err := json.Marshal(s)
	if err != nil {
		return errRegistration
	}

	grant, err := r.client.Grant(ctx, 15)
	if err != nil {
		return errRegistration
	}

	r.key = "/microservices/" + s.Name + "/" + s.ID
	r.value = value
	r.lease = grant.ID

	result, err := r.client.Txn(ctx).
		If(etcdclient.Compare(etcdclient.CreateRevision(r.key), "=", 0)).
		Then(etcdclient.OpPut(r.key, string(value), etcdclient.WithLease(r.lease))).Commit()
	if err != nil || !result.Succeeded || result.Header == nil {
		return errRegistration
	}

	r.revision = result.Header.Revision

	watch, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	r.wg.Go(func() { r.monitor(watch) })

	return nil
}

func (r *registrar) monitor(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		start := time.Now()
		check, cancel := context.WithTimeout(ctx, 2*time.Second)
		ok := r.check(check)

		cancel()
		r.admission.refresh(start, ok)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *registrar) check(ctx context.Context) bool {
	resp, err := r.client.Get(ctx, r.key)
	if err != nil {
		return false
	}

	if len(resp.Kvs) != 1 || resp.Kvs[0].Lease != int64(r.lease) || resp.Kvs[0].ModRevision != r.revision || !bytes.Equal(resp.Kvs[0].Value, r.value) {
		r.admission.fail(errRegistration)
		return false
	}

	ack, err := r.client.KeepAliveOnce(ctx, r.lease)
	if err != nil || ack.ID != r.lease || ack.TTL <= int64(freshFor/time.Second) {
		return false
	}

	return r.dependencies(ctx) && ctx.Err() == nil
}

func (r *registrar) stop() {
	if r.cancel != nil {
		r.cancel()
		r.wg.Wait()
	}
}

func (r *registrar) Deregister(ctx context.Context, _ *registry.ServiceInstance) error {
	r.stop()
	// Kratos replaces BeforeStop's result with Deregister's result.
	drainErr := r.admission.Stop(ctx)
	_, err := r.client.Revoke(ctx, r.lease)

	if err != nil {
		return errors.Join(drainErr, errRegistration)
	}

	return drainErr
}
