package admission

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/stretchr/testify/require"
	"go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	etcdclient "go.etcd.io/etcd/client/v3"
)

type captureRegistrar struct {
	registry.Registrar
	instance *registry.ServiceInstance
}

func (c *captureRegistrar) Register(_ context.Context, s *registry.ServiceInstance) error {
	c.instance = s
	return errRegistration
}

func serviceInstance(t *testing.T, a *Admission, service, node string) *registry.ServiceInstance {
	t.Helper()

	label := Label{Service: service, Profile: "DEV", Color: "local", Version: "v0.0.1", Node: node}
	opts := a.Registration(label, &url.URL{Scheme: "http", Host: "127.0.0.1:8100"}, &url.URL{Scheme: "grpc", Host: "127.0.0.1:9100"})
	capture := new(captureRegistrar)
	app := kratos.New(append(opts, kratos.Registrar(capture))...)
	require.ErrorIs(t, app.Run(), errRegistration)
	require.NotNil(t, capture.instance)

	return capture.instance
}

func accountInstance(t *testing.T, a *Admission, node string) *registry.ServiceInstance {
	t.Helper()
	return serviceInstance(t, a, accountService, node)
}

func noticeInstance(t *testing.T, a *Admission, node string) *registry.ServiceInstance {
	t.Helper()
	return serviceInstance(t, a, noticeService, node)
}

func TestRegistrationContract(t *testing.T) {
	t.Parallel()

	a := NewAccount()
	s := accountInstance(t, a, "account")
	require.Regexp(t, "^[A-Z2-7]{26}$", s.ID)
	require.Equal(t, a.Status().ID, s.ID)
	require.True(t, validRegistration(s, a.ID(), accountService))
	require.True(t, validRegistration(accountInstance(t, a, "account-2"), a.ID(), accountService))

	raw, err := json.Marshal(s)
	require.NoError(t, err)
	require.JSONEq(t, `{
		"id":"`+s.ID+`","name":"lares.account.interface","version":"v0.0.1",
		"metadata":{"profile":"DEV","color":"local","node":"account","ver":"v0.0.1",
			"svc":"lares.account.interface","pantheon.boot":"`+s.ID+`"},
		"endpoints":["http://127.0.0.1:8100","grpc://127.0.0.1:9100"]
	}`, string(raw))

	for name, change := range map[string]func(*registry.ServiceInstance){
		"wrong generation": func(s *registry.ServiceInstance) { s.ID = NewAccount().ID() },
		"wrong boot":       func(s *registry.ServiceInstance) { s.Metadata["pantheon.boot"] = NewAccount().ID() },
		"legacy":           func(s *registry.ServiceInstance) { s.Metadata["boot"] = s.ID },
		"missing node":     func(s *registry.ServiceInstance) { delete(s.Metadata, "node") },
		"invalid node":     func(s *registry.ServiceInstance) { s.Metadata["node"] = "account/other" },
		"wrong version":    func(s *registry.ServiceInstance) { s.Metadata["ver"] = "v0.0.2" },
		"health":           func(s *registry.ServiceInstance) { s.Endpoints = append(s.Endpoints, "http://127.0.0.1:8000") },
		"wrong port":       func(s *registry.ServiceInstance) { s.Endpoints[0] = "http://127.0.0.1:8000" },
		"noncanonical":     func(s *registry.ServiceInstance) { s.Endpoints[0] = "http://127.0.0.1:08100" },
		"wrong host":       func(s *registry.ServiceInstance) { s.Endpoints[1] = "grpc://127.0.0.2:9100" },
	} {
		bad := accountInstance(t, a, "account")
		change(bad)

		r := registrar{admission: a, dependencies: func(context.Context) bool {
			t.Errorf("%s reached dependency checks", name)
			return false
		}}
		require.ErrorIs(t, r.Register(t.Context(), bad), errRegistration, name)
		require.False(t, a.enter(), name)
	}
}

func TestBidirectionalServiceNameRejection(t *testing.T) {
	t.Parallel()

	acc := NewAccount()
	not := NewNotice()

	accInst := accountInstance(t, acc, "account")
	notInst := noticeInstance(t, not, "notice")

	require.True(t, validRegistration(accInst, acc.ID(), accountService))
	require.True(t, validRegistration(notInst, not.ID(), noticeService))

	// Cross-service registration must be rejected in both directions without touching dependencies.
	accWithNoticeName := serviceInstance(t, acc, noticeService, "account")
	notWithAccountName := serviceInstance(t, not, accountService, "notice")

	for name, tc := range map[string]struct {
		admission *Admission
		instance  *registry.ServiceInstance
	}{
		"account rejects notice name":  {acc, accWithNoticeName},
		"notice rejects account name":  {not, notWithAccountName},
		"account rejects notice boot":  {acc, notInst},
		"notice rejects account boot":  {not, accInst},
		"zero admission rejects valid": {&Admission{}, notInst},
	} {
		r := registrar{admission: tc.admission, dependencies: func(context.Context) bool {
			t.Errorf("%s reached dependency checks", name)
			return false
		}}
		require.ErrorIs(t, r.Register(t.Context(), tc.instance), errRegistration, name)
		require.False(t, tc.admission.enter(), name)
	}

	// Verify live registration and retirement with Notice service identity.
	client, store := registryClient(t, "")
	rr, cleanup, err := NewRegistrar(client.Endpoints(), "", "", func(context.Context) bool { return true }, not)
	require.NoError(t, err)

	defer cleanup()

	require.NoError(t, rr.Register(t.Context(), notInst))
	require.Eventually(t, func() bool { return not.Status().State == "ready" }, 3*time.Second, time.Millisecond)
	require.NoError(t, rr.Deregister(t.Context(), notInst))

	store.mu.Lock()
	defer store.mu.Unlock()
	require.True(t, store.released)
	require.Contains(t, store.items, "/pantheon-local/pending/notice")
}

func TestNewRegistrarValidation(t *testing.T) {
	t.Parallel()

	okDeps := func(context.Context) bool { return true }

	for name, fn := range map[string]func() (registry.Registrar, func(), error){
		"nil admission": func() (registry.Registrar, func(), error) {
			return NewRegistrar([]string{"127.0.0.1:2379"}, "", "", okDeps, nil)
		},
		"uninitialized admission": func() (registry.Registrar, func(), error) {
			return NewRegistrar([]string{"127.0.0.1:2379"}, "", "", okDeps, &Admission{})
		},
		"nil dependencies": func() (registry.Registrar, func(), error) {
			return NewRegistrar([]string{"127.0.0.1:2379"}, "", "", nil, NewNotice())
		},
		"empty endpoints": func() (registry.Registrar, func(), error) {
			return NewRegistrar(nil, "", "", okDeps, NewNotice())
		},
		"multiple endpoints": func() (registry.Registrar, func(), error) {
			return NewRegistrar([]string{"127.0.0.1:2379", "127.0.0.1:2380"}, "", "", okDeps, NewAccount())
		},
	} {
		rr, cleanup, err := fn()
		require.ErrorIs(t, err, errRegistration, name)
		require.Nil(t, rr, name)
		require.Nil(t, cleanup, name)
	}
}

type testRegistry struct {
	etcdclient.KV
	etcdclient.Lease
	items            map[string]*mvccpb.KeyValue
	readErr, keepErr error
	readCluster      uint64
	readHeader       *etcdserverpb.ResponseHeader
	afterRead        func()
	revokeErr        error
	ack              etcdclient.LeaseKeepAliveResponse
	revoked          etcdclient.LeaseID
}

type testRead struct {
	etcdclient.Txn
	source *testRegistry
	ops    []etcdclient.Op
}

func (s *testRegistry) Txn(context.Context) etcdclient.Txn {
	return &testRead{source: s}
}

func (tx *testRead) Then(ops ...etcdclient.Op) etcdclient.Txn {
	tx.ops = ops
	return tx
}

func (tx *testRead) Commit() (*etcdclient.TxnResponse, error) {
	result := &etcdclient.TxnResponse{Succeeded: true, Header: header(7)}
	result.Header.ClusterId = tx.source.readCluster

	for _, op := range tx.ops {
		if !op.IsGet() || len(op.RangeBytes()) != 0 {
			return nil, errors.New("expected exact registration read")
		}

		resp := &etcdserverpb.RangeResponse{Header: tx.source.readHeader}
		if item := tx.source.items[string(op.KeyBytes())]; item != nil {
			resp.Kvs = []*mvccpb.KeyValue{item}
		}

		result.Responses = append(result.Responses, &etcdserverpb.ResponseOp{
			Response: &etcdserverpb.ResponseOp_ResponseRange{ResponseRange: resp},
		})
	}

	if tx.source.afterRead != nil {
		tx.source.afterRead()
	}

	return result, tx.source.readErr
}

func (s *testRegistry) KeepAliveOnce(_ context.Context, id etcdclient.LeaseID) (*etcdclient.LeaseKeepAliveResponse, error) {
	if id != 17 {
		return nil, errors.New("wrong lease")
	}

	return &s.ack, s.keepErr
}

func (s *testRegistry) Revoke(_ context.Context, id etcdclient.LeaseID) (*etcdclient.LeaseRevokeResponse, error) {
	s.revoked = id
	return &etcdclient.LeaseRevokeResponse{}, s.revokeErr
}

func registrationFixture(a *Admission, deps func(context.Context) bool) (*registrar, *testRegistry) {
	source := &testRegistry{items: make(map[string]*mvccpb.KeyValue), readCluster: 91, ack: etcdclient.LeaseKeepAliveResponse{ResponseHeader: header(7), ID: 17, TTL: 15}}
	r := &registrar{client: &etcdclient.Client{KV: source, Lease: source}, admission: a,
		keys:  [3]registrationKey{{"instance", "endpoint", 17}, {"slot", a.ID(), 17}, {"pending", a.ID(), 0}},
		lease: 17, revision: 7, cluster: 91, dependencies: deps}

	for _, item := range r.keys {
		source.items[item.key] = &mvccpb.KeyValue{
			Key: []byte(item.key), Value: []byte(item.value), Lease: int64(item.lease),
			CreateRevision: 7, ModRevision: 7, Version: 1,
		}
	}

	return r, source
}

func TestDeregisterFinalMonitorCheck(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		missing bool
		readErr error
		wantErr error
		state   string
	}{
		{"drained", false, nil, nil, "drained"},
		{"canceled read", false, context.Canceled, nil, "drained"},
		{"lost slot", true, nil, errRegistration, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			a := NewAccount()
			r, source := registrationFixture(a, func(context.Context) bool { return true })
			client, store := registryClient(t, "")
			client.KV = source
			r.client, r.endpoints, r.conn = client, client.Endpoints(), client.ActiveConnection()

			a.Refresh(time.Now(), true)
			require.NoError(t, a.Stop(t.Context()))

			if tc.missing {
				delete(source.items, "slot")
			}

			store.mu.Lock()
			store.items = source.items
			store.keys = []string{"instance", "slot", "pending"}
			store.mu.Unlock()

			// Hold the completed snapshot until Deregister cancels the monitor.
			watch, cancel := context.WithCancel(t.Context())
			defer cancel()

			read := make(chan struct{})
			source.readErr = tc.readErr
			source.afterRead = func() {
				close(read)
				<-watch.Done()
			}
			r.cancel = cancel
			r.wg.Go(func() { r.monitor(watch) })
			<-read
			require.Equal(t, "drained", a.Status().State)

			err := r.Deregister(t.Context(), &registry.ServiceInstance{ID: a.ID()})

			store.mu.Lock()
			defer store.mu.Unlock()
			require.Equal(t, !tc.missing, store.released)
			require.Equal(t, store.txns, store.revokes)
			require.Equal(t, tc.state, a.Status().State)
			require.False(t, a.enter())
			require.ErrorIs(t, err, tc.wantErr)
		})
	}
}

func TestDeregisterDoesNotRevokeAfterFailedDrain(t *testing.T) {
	t.Parallel()

	a := NewAccount()
	r, source := registrationFixture(a, func(context.Context) bool { return true })
	source.revokeErr = errors.New("revoke failed")

	a.Refresh(time.Now(), true)
	require.True(t, a.enter())

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, a.Stop(ctx), context.Canceled)
	a.leave()

	err := r.Deregister(t.Context(), &registry.ServiceInstance{ID: a.ID()})
	require.Zero(t, source.revoked)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, source.revokeErr)
}

func TestRegistrationProof(t *testing.T) {
	t.Parallel()

	for _, lost := range []string{
		"missing", "lease", "endpoint", "revision", "slot", "pending lease", "pending creation",
		"pending revision", "pending version", "pending boot", "lost lease", "wrong ack", "expired", "ack cluster", "read cluster",
		"inner read cluster", "inner read revision",
	} {
		a := NewAccount()
		db := true
		r, source := registrationFixture(a, func(context.Context) bool { return db })

		check := func(want string) {
			t.Helper()
			a.Refresh(time.Now(), r.check(t.Context()))
			require.Equal(t, want, a.Status().State, lost)
		}
		check("ready")
		require.ErrorIs(t, r.Deregister(t.Context(), &registry.ServiceInstance{ID: NewAccount().ID()}), errRegistration)
		require.Zero(t, source.revoked)

		source.readErr = context.DeadlineExceeded

		check("unavailable")

		source.readErr = nil
		source.keepErr = context.DeadlineExceeded

		check("unavailable")

		source.keepErr = nil
		source.ack.TTL = 1

		check("unavailable")

		source.ack.TTL = 15
		db = false

		check("unavailable")

		db = true

		check("ready")

		switch lost {
		case "missing":
			delete(source.items, "instance")
		case "lease":
			source.items["instance"].Lease++
		case "endpoint":
			source.items["instance"].Value = []byte("different")
		case "revision":
			source.items["instance"].ModRevision++
		case "slot":
			source.items["slot"].Lease++
		case "pending lease":
			source.items["pending"].Lease++
		case "pending creation":
			source.items["pending"].CreateRevision--
		case "pending revision":
			source.items["pending"].ModRevision++
		case "pending version":
			source.items["pending"].Version++
		case "pending boot":
			source.items["pending"].Value = []byte("other")
		case "lost lease":
			source.keepErr = rpctypes.ErrLeaseNotFound
		case "wrong ack":
			source.ack.ID++
		case "expired":
			source.ack.TTL = 0
		case "ack cluster":
			source.ack.ClusterId++
		case "read cluster":
			source.readCluster++
		case "inner read cluster":
			source.readHeader = &etcdserverpb.ResponseHeader{ClusterId: source.readCluster + 1}
		case "inner read revision":
			source.readHeader = &etcdserverpb.ResponseHeader{Revision: 8}
		}

		check("failed")
		a.Refresh(time.Now(), true)
		require.False(t, a.enter())
		require.ErrorIs(t, r.Deregister(t.Context(), &registry.ServiceInstance{ID: a.ID()}), errRegistration)
		require.Zero(t, source.revoked)
	}
}

func TestRegistrationRequiresDependencies(t *testing.T) {
	t.Parallel()

	a := NewAccount()
	r := registrar{admission: a, dependencies: func(context.Context) bool { return false }}
	err := r.Register(t.Context(), accountInstance(t, a, "account"))
	require.ErrorIs(t, err, errRegistration)
	require.False(t, a.enter())
}
