package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/stretchr/testify/require"
	"go.etcd.io/etcd/api/v3/mvccpb"
	etcdclient "go.etcd.io/etcd/client/v3"
)

type testRegistry struct {
	etcdclient.KV
	etcdclient.Lease
	response *etcdclient.GetResponse
	readErr  error
	ttl      int64
	revoked  etcdclient.LeaseID
}

func (s *testRegistry) Get(_ context.Context, key string, _ ...etcdclient.OpOption) (*etcdclient.GetResponse, error) {
	if key != "/microservices/account/self" {
		return nil, errors.New("wrong registration key")
	}

	return s.response, s.readErr
}

func (s *testRegistry) KeepAliveOnce(_ context.Context, id etcdclient.LeaseID) (*etcdclient.LeaseKeepAliveResponse, error) {
	return &etcdclient.LeaseKeepAliveResponse{ID: id, TTL: s.ttl}, nil
}

func (s *testRegistry) Revoke(_ context.Context, id etcdclient.LeaseID) (*etcdclient.LeaseRevokeResponse, error) {
	s.revoked = id
	return &etcdclient.LeaseRevokeResponse{}, nil
}

func TestRegistrationProof(t *testing.T) {
	t.Parallel()

	for _, lost := range []string{"missing", "lease", "endpoint", "revision"} {
		a := NewAdmission()
		item := &mvccpb.KeyValue{Lease: 17, ModRevision: 7, Value: []byte("endpoint")}
		source := &testRegistry{response: &etcdclient.GetResponse{Kvs: []*mvccpb.KeyValue{item}}, ttl: 15}
		db := true
		r := &registrar{client: &etcdclient.Client{KV: source, Lease: source}, admission: a,
			key: "/microservices/account/self", lease: 17, revision: 7, value: []byte("endpoint"), dependencies: func(context.Context) bool { return db }}
		check := func(want string) {
			t.Helper()
			a.refresh(time.Now(), r.check(t.Context()))
			require.Equal(t, want, a.Status().State, lost)
		}
		check("ready")

		source.readErr = context.DeadlineExceeded

		check("unavailable")

		source.readErr = nil
		source.ttl = 1

		check("unavailable")

		source.ttl = 15
		db = false

		check("unavailable")

		db = true

		check("ready")

		switch lost {
		case "missing":
			source.response.Kvs = nil
		case "lease":
			item.Lease++
		case "endpoint":
			item.Value = []byte("different")
		case "revision":
			item.ModRevision++
		}

		check("failed")
		a.refresh(time.Now(), true)
		require.False(t, a.enter())
		require.ErrorIs(t, r.Deregister(t.Context(), &registry.ServiceInstance{}), errRegistration)
		require.Equal(t, etcdclient.LeaseID(17), source.revoked)
	}
}

func TestRegistrationRequiresDependencies(t *testing.T) {
	t.Parallel()

	a := NewAdmission()
	r := registrar{admission: a, dependencies: func(context.Context) bool { return false }}
	err := r.Register(t.Context(), &registry.ServiceInstance{ID: a.ID(), Name: "account"})
	require.ErrorIs(t, err, errRegistration)
	require.False(t, a.enter())
}
