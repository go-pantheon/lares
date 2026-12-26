package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	"github.com/go-pantheon/lares/app/account/internal/data"
	"github.com/google/wire"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	etcdclient "go.etcd.io/etcd/client/v3"
)

var ProviderSet = wire.NewSet(NewAdmission, NewHTTPServer, NewGRPCServer, NewRegistrar)

var errRegistration = errors.New("account registration lost")

var nodeName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Registration excludes the health listener from Kratos discovery.
func (a *Admission) Registration(label *conf.Label, httpURL, grpcURL *url.URL) []kratos.Option {
	return []kratos.Option{
		kratos.ID(a.ID()), kratos.Name(label.Service), kratos.Version(label.Version),
		kratos.Metadata(map[string]string{
			profile.ServiceKey: label.Service,
			profile.ProfileKey: label.Profile,
			profile.VersionKey: label.Version,
			profile.ColorKey:   label.Color,
			profile.NodeKey:    label.Node,
			"pantheon.boot":    a.ID(),
		}),
		kratos.Endpoint(httpURL, grpcURL),
	}
}

func validRegistration(s *registry.ServiceInstance, id string) bool {
	if s == nil || !validID(id) || s.ID != id || s.Name != "lares.account.interface" || s.Version == "" || len(s.Endpoints) != 2 {
		return false
	}

	md := s.Metadata
	if len(md) != 6 || md["pantheon.boot"] != id || !nodeName.MatchString(md[profile.NodeKey]) ||
		md[profile.ServiceKey] != s.Name || md[profile.VersionKey] != s.Version || md[profile.ProfileKey] == "" || md[profile.ColorKey] == "" {
		return false
	}

	address, ok := strings.CutPrefix(s.Endpoints[0], "http://")
	httpAddr, err := netip.ParseAddrPort(address)

	return ok && err == nil && address == httpAddr.String() && httpAddr.Port() == 8100 && !httpAddr.Addr().IsUnspecified() &&
		s.Endpoints[1] == "grpc://"+netip.AddrPortFrom(httpAddr.Addr(), 9100).String()
}

type registrationKey struct {
	key, value string
	lease      etcdclient.LeaseID
}

// Use the Kratos key and encoding, but never recreate a lost generation or
// delete another lease's key on shutdown.
type registrar struct {
	client       *etcdclient.Client
	admission    *Admission
	dependencies func(context.Context) bool
	mu           sync.Mutex
	keys         [3]registrationKey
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
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.cancel != nil || r.admission.Status().State != "starting" || !validRegistration(s, r.admission.ID()) || !r.dependencies(ctx) {
		return errRegistration
	}

	value, err := json.Marshal(s)
	if err != nil {
		return errRegistration
	}

	grant, err := r.client.Grant(ctx, 15)
	if err != nil || grant == nil || grant.ID == etcdclient.NoLease {
		return errRegistration
	}

	node := s.Metadata[profile.NodeKey]
	keys := [3]registrationKey{
		{"/microservices/" + s.Name + "/" + s.ID, string(value), grant.ID},
		{"/pantheon-local/slots/" + node, s.ID, grant.ID},
		// Only the controller can clear pending after reconciling this generation.
		{"/pantheon-local/pending/" + node, s.ID, etcdclient.NoLease},
	}

	var (
		absent [len(keys)]etcdclient.Cmp
		puts   [len(keys)]etcdclient.Op
	)

	for i, item := range keys {
		absent[i] = etcdclient.Compare(etcdclient.CreateRevision(item.key), "=", 0)
		puts[i] = etcdclient.OpPut(item.key, item.value, etcdclient.WithLease(item.lease))
	}

	result, err := r.client.Txn(ctx).If(absent[:]...).Then(puts[:]...).Commit()
	if err != nil || result == nil || !result.Succeeded || result.Header.GetRevision() <= 0 {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()

		_, _ = r.client.Revoke(cleanup, grant.ID)

		return errRegistration
	}

	r.keys = keys
	r.lease = grant.ID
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

		if r.admission.Status().State == "failed" {
			return
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *registrar) check(ctx context.Context) bool {
	var reads [len(r.keys)]etcdclient.Op

	for i, item := range r.keys {
		reads[i] = etcdclient.OpGet(item.key)
	}

	// A single snapshot prevents mixing evidence from different revisions.
	resp, err := r.client.Txn(ctx).Then(reads[:]...).Commit()
	if err != nil {
		return false
	}

	if resp == nil || !resp.Succeeded || len(resp.Responses) != len(r.keys) {
		r.admission.fail(errRegistration)
		return false
	}

	for i, want := range r.keys {
		items := resp.Responses[i].GetResponseRange().GetKvs()
		if len(items) != 1 || items[0] == nil || items[0].Version != 1 ||
			string(items[0].Key) != want.key || string(items[0].Value) != want.value ||
			items[0].Lease != int64(want.lease) || items[0].CreateRevision != r.revision || items[0].ModRevision != r.revision {
			r.admission.fail(errRegistration)
			return false
		}
	}

	ack, err := r.client.KeepAliveOnce(ctx, r.lease)
	if errors.Is(err, rpctypes.ErrLeaseNotFound) || (err == nil && (ack == nil || ack.ID != r.lease || ack.TTL <= 0)) {
		r.admission.fail(errRegistration)
		return false
	}

	return err == nil && ack.TTL > int64(freshFor/time.Second) && r.dependencies(ctx) && ctx.Err() == nil
}

func (r *registrar) stop() {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.cancel != nil {
		r.cancel()
		r.wg.Wait()
	}
}

func (r *registrar) Deregister(ctx context.Context, s *registry.ServiceInstance) error {
	if s == nil || s.ID != r.admission.ID() {
		return errRegistration
	}

	r.admission.waitForDrain(ctx)
	r.stop()

	// Kratos uses this result even if the last monitor check failed after BeforeStop.
	drainErr := r.admission.stopError()
	if r.lease == etcdclient.NoLease {
		return drainErr
	}

	_, err := r.client.Revoke(ctx, r.lease)
	if err != nil {
		return errors.Join(drainErr, errRegistration)
	}

	return drainErr
}
