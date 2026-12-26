//go:build integration && d2lab

package server

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/stretchr/testify/require"
	"go.etcd.io/etcd/api/v3/mvccpb"
	etcdclient "go.etcd.io/etcd/client/v3"
)

func TestAccountRegistrationLab(t *testing.T) {
	t.Parallel()

	token := os.Getenv("D2_LAB_ID")
	addr, err := netip.ParseAddrPort(os.Getenv("D2_ETCD_ENDPOINT"))

	if os.Getenv("D2_LAB") != "1" || !regexp.MustCompile("^[0-9a-f]{32}$").MatchString(token) ||
		err != nil || addr.Addr() != netip.MustParseAddr("127.0.0.1") || addr.Port() < 1024 || addr.Port() == 2379 {
		t.Fatal("requires isolated D2 loopback lab")
	}

	client, err := etcdclient.New(etcdclient.Config{Endpoints: []string{addr.String()}, DialTimeout: 3 * time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })

	ctx, cancel := context.WithTimeout(t.Context(), 55*time.Second)
	defer cancel()

	newProcess := func(node string) (*registrar, *registry.ServiceInstance) {
		a := NewAdmission()
		r := &registrar{client: client, admission: a, dependencies: func(context.Context) bool { return true }}
		t.Cleanup(r.stop)

		return r, accountInstance(t, a, node)
	}
	read := func(key string) *mvccpb.KeyValue {
		t.Helper()

		got, err := client.Get(ctx, key)
		require.NoError(t, err)

		if len(got.Kvs) == 0 {
			return nil
		}

		return got.Kvs[0]
	}
	wait := func(r *registrar, state string) {
		t.Helper()
		require.Eventually(t, func() bool { return r.admission.Status().State == state }, 5*time.Second, 20*time.Millisecond)
	}

	const prefix = "/microservices/lares.account.interface/"

	blocked := func(node string) {
		t.Helper()

		r, s := newProcess(node)
		require.ErrorIs(t, r.Register(ctx, s), errRegistration)
		require.False(t, r.admission.enter())
		require.Nil(t, read(prefix+s.ID))
	}

	node := "account-" + token
	slot, pending := "/pantheon-local/slots/"+node, "/pantheon-local/pending/"+node
	left, a := newProcess(node)
	right, b := newProcess(node)

	var first, second error

	var wg sync.WaitGroup

	wg.Go(func() { first = left.Register(ctx, a) })
	wg.Go(func() { second = right.Register(ctx, b) })
	wg.Wait()
	require.NotEqual(t, first == nil, second == nil, "exactly one process may register a slot")

	if first != nil {
		left, right, a, b, second = right, left, b, a, first
	}

	require.ErrorIs(t, second, errRegistration)
	require.False(t, right.admission.enter())
	require.Nil(t, read(prefix+b.ID))
	wait(left, "ready")

	record := read(prefix + a.ID)
	require.NotNil(t, record)

	want, err := json.Marshal(a)
	require.NoError(t, err)
	require.Equal(t, want, record.Value)
	require.NotZero(t, record.Lease)

	for key, lease := range map[string]int64{prefix + a.ID: record.Lease, slot: record.Lease, pending: 0} {
		item := read(key)
		require.NotNil(t, item)
		require.Equal(t, lease, item.Lease)
		require.Equal(t, record.CreateRevision, item.CreateRevision)
		require.Equal(t, item.CreateRevision, item.ModRevision)
		require.EqualValues(t, 1, item.Version)

		if key != prefix+a.ID {
			require.Equal(t, a.ID, string(item.Value))
		}
	}

	// Stop renewing a second slot during failed drain. Its lease must expire
	// while the first slot stays live beyond the original grant.
	crashed, old := newProcess(node + "-crash")
	require.NoError(t, crashed.Register(ctx, old))
	wait(crashed, "ready")
	require.True(t, crashed.admission.enter())

	abort, stop := context.WithCancel(ctx)
	stop()
	require.ErrorIs(t, crashed.admission.Stop(abort), context.Canceled)
	crashed.stop()
	blocked(node + "-crash")
	require.Eventually(t, func() bool {
		got, err := client.Get(ctx, slot+"-crash")
		return err == nil && len(got.Kvs) == 0
	}, 25*time.Second, 200*time.Millisecond)
	require.Nil(t, read(prefix+old.ID))
	require.Equal(t, old.ID, string(read(pending+"-crash").Value))
	blocked(node + "-crash")
	require.Equal(t, record.Lease, read(slot).Lease)
	require.Equal(t, record.ModRevision, read(prefix+a.ID).ModRevision)
	require.Equal(t, "ready", left.admission.Status().State)

	require.NoError(t, left.Deregister(ctx, a))
	require.Nil(t, read(prefix+a.ID))
	require.Nil(t, read(slot))
	require.Equal(t, record.CreateRevision, read(pending).ModRevision)
	blocked(node)
	require.Nil(t, read(slot))

	// Each occupied key alone must abort the whole transaction.
	_, err = client.Put(ctx, slot+"-busy", "occupied")
	require.NoError(t, err)
	blocked(node + "-busy")
	require.Nil(t, read(pending+"-busy"))
	require.Equal(t, "occupied", string(read(slot+"-busy").Value))

	collision, existing := newProcess(node + "-collision")
	_, err = client.Put(ctx, prefix+existing.ID, "occupied")
	require.NoError(t, err)
	require.ErrorIs(t, collision.Register(ctx, existing), errRegistration)
	require.Equal(t, "occupied", string(read(prefix+existing.ID).Value))
	require.Nil(t, read(slot+"-collision"))
	require.Nil(t, read(pending+"-collision"))

	for _, loss := range []string{"lease", "instance", "slot", "pending"} {
		other := node + "-" + loss
		r, s := newProcess(other)
		require.NoError(t, r.Register(ctx, s))
		wait(r, "ready")

		switch loss {
		case "lease":
			_, err = client.Revoke(ctx, r.lease)
		case "instance":
			_, err = client.Put(ctx, prefix+s.ID, "replacement")
		case "slot":
			_, err = client.Put(ctx, "/pantheon-local/slots/"+other, "replacement")
		case "pending":
			_, err = client.Put(ctx, "/pantheon-local/pending/"+other, s.ID)
		}

		require.NoError(t, err)
		wait(r, "failed")
		require.False(t, r.admission.enter())
		require.ErrorIs(t, r.Deregister(ctx, s), errRegistration)
		require.Equal(t, s.ID, string(read("/pantheon-local/pending/"+other).Value))

		if loss == "slot" {
			require.Equal(t, "replacement", string(read("/pantheon-local/slots/"+other).Value))
		}

		if loss == "instance" {
			require.Equal(t, "replacement", string(read(prefix+s.ID).Value))
		}

		blocked(other)
	}
}
