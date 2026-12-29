package admission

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
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	etcdclient "go.etcd.io/etcd/client/v3"
	"go.uber.org/zap"
	"google.golang.org/grpc"
)

var errRegistration = errors.New("registration lost")

var nodeName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

type Label struct {
	Service string
	Profile string
	Version string
	Color   string
	Node    string
}

// Registration excludes the health listener from Kratos discovery.
func (a *Admission) Registration(label Label, httpURL, grpcURL *url.URL) []kratos.Option {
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

func validRegistration(s *registry.ServiceInstance, id, expectedService string) bool {
	if s == nil || expectedService == "" || !validID(id) || s.ID != id || s.Name != expectedService || s.Version == "" || len(s.Endpoints) != 2 {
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
	cluster      uint64
	endpoint     string
	revision     int64
	cancel       context.CancelFunc
	wg           sync.WaitGroup
	retire       sync.Once
	retireErr    error
}

func registrationClient(endpoints []string, username, password string) (*etcdclient.Client, error) {
	if len(endpoints) != 1 || endpoints[0] == "" {
		return nil, errRegistration
	}

	return etcdclient.New(etcdclient.Config{
		Endpoints:   []string{endpoints[0]},
		Username:    username,
		Password:    password,
		DialTimeout: 3 * time.Second,
		// v3.7 counts the initial attempt. Zero would restore the retry default.
		MaxUnaryRetries: 1,
		DialOptions:     []grpc.DialOption{grpc.WithDisableRetry()},
		Logger:          zap.NewNop(),
	})
}

func NewRegistrar(endpoints []string, username, password string, dependencies func(context.Context) bool, a *Admission) (registry.Registrar, func(), error) {
	if a == nil || (a.service != accountService && a.service != noticeService) || !validID(a.id) || dependencies == nil {
		return nil, nil, errRegistration
	}

	client, err := registrationClient(endpoints, username, password)
	if err != nil {
		return nil, nil, errRegistration
	}

	r := &registrar{client: client, admission: a, dependencies: dependencies}

	return r, func() {
		r.stop()

		_ = client.Close()
	}, nil
}

func (r *registrar) Register(ctx context.Context, s *registry.ServiceInstance) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.cancel != nil || r.admission == nil || r.admission.Status().State != "starting" ||
		!validRegistration(s, r.admission.ID(), r.admission.service) || r.dependencies == nil || !r.dependencies(ctx) {
		return errRegistration
	}

	value, err := json.Marshal(s)
	if err != nil {
		return errRegistration
	}

	endpoints := r.client.Endpoints()
	if len(endpoints) != 1 || endpoints[0] == "" {
		return errRegistration
	}

	grant, err := r.client.Grant(ctx, 15)
	if err != nil || grant == nil || grant.ID == etcdclient.NoLease || grant.GetClusterId() == 0 || grant.TTL <= 0 || grant.Error != "" {
		r.admission.fail(errRegistration)
		return errRegistration
	}

	r.endpoint, r.cluster = endpoints[0], grant.GetClusterId()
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

	if !r.sameEndpoint() {
		r.admission.fail(errRegistration)
		return errRegistration
	}

	result, err := r.client.Txn(ctx).If(absent[:]...).Then(puts[:]...).Commit()
	if err != nil || !r.registered(result, grant.GetRevision()) {
		// The transaction may have committed. Never clear evidence on a failed start.
		r.admission.fail(errRegistration)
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

func (r *registrar) registered(tx *etcdclient.TxnResponse, prior int64) bool {
	if tx == nil || !tx.Succeeded || prior < 0 || tx.Header.GetClusterId() != r.cluster ||
		tx.Header.GetRevision() <= prior || len(tx.Responses) != len(r.keys) || !r.sameEndpoint() {
		return false
	}

	for _, op := range tx.Responses {
		put := op.GetResponsePut()
		if put == nil || !r.consistent(put.GetHeader(), tx.Header.GetRevision()) {
			return false
		}
	}

	return true
}

func (r *registrar) monitor(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		if !r.sameEndpoint() {
			r.admission.fail(errRegistration)
			return
		}

		start := time.Now()
		check, cancel := context.WithTimeout(ctx, 2*time.Second)
		ok := r.check(check)

		cancel()
		r.admission.Refresh(start, ok)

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

	if resp == nil || !resp.Succeeded || resp.Header.GetClusterId() != r.cluster ||
		resp.Header.GetRevision() < r.revision || len(resp.Responses) != len(r.keys) {
		r.admission.fail(errRegistration)
		return false
	}

	for i, want := range r.keys {
		row := resp.Responses[i].GetResponseRange()
		items := row.GetKvs()

		if !r.consistent(row.GetHeader(), resp.Header.GetRevision()) {
			r.admission.fail(errRegistration)
			return false
		}

		if row.GetMore() || len(items) != 1 || items[0] == nil || items[0].Version != 1 ||
			string(items[0].Key) != want.key || string(items[0].Value) != want.value ||
			items[0].Lease != int64(want.lease) || items[0].CreateRevision != r.revision || items[0].ModRevision != r.revision {
			r.admission.fail(errRegistration)
			return false
		}
	}

	ack, err := r.client.KeepAliveOnce(ctx, r.lease)
	if errors.Is(err, rpctypes.ErrLeaseNotFound) || (err == nil && (ack == nil || ack.ID != r.lease ||
		ack.GetClusterId() != r.cluster || ack.TTL <= 0)) {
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

	r.retire.Do(func() {
		r.admission.waitForDrain(ctx)
		r.stop()

		if r.retireErr = r.admission.stopError(); r.retireErr != nil {
			return
		}

		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()

		if !r.release(cleanup) {
			r.admission.fail(errRegistration)
		}

		// Later local shutdown failures still reach Run through Admission.
		r.retireErr = r.admission.stopError()
	})

	return r.retireErr
}
