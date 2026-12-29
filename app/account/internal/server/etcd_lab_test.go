//go:build integration && d2lab

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	"github.com/go-pantheon/lares/internal/admission"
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

	type accountProc struct {
		admission *Admission
		registrar registry.Registrar
		cleanup   func()
		instance  *registry.ServiceInstance
	}

	newProcess := func(node string) accountProc {
		a := NewAdmission()
		rr, cleanup, err := admission.NewRegistrar([]string{addr.String()}, "", "", func(context.Context) bool { return true }, a.Admission)
		require.NoError(t, err)
		t.Cleanup(cleanup)

		label := &conf.Label{Service: "lares.account.interface", Profile: "DEV", Color: "local", Version: "v0.0.1", Node: node}
		opts := a.Registration(label, &url.URL{Scheme: "http", Host: "127.0.0.1:8100"}, &url.URL{Scheme: "grpc", Host: "127.0.0.1:9100"})
		capture := new(accountCaptureRegistrar)
		app := kratos.New(append(opts, kratos.Registrar(capture))...)
		require.ErrorIs(t, app.Run(), errCaptureRegister)
		require.NotNil(t, capture.instance)

		return accountProc{admission: a, registrar: rr, cleanup: cleanup, instance: capture.instance}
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

	wait := func(p accountProc, state string) {
		t.Helper()
		require.Eventually(t, func() bool { return p.admission.Status().State == state }, 5*time.Second, 20*time.Millisecond)
	}

	admitsHTTP := func(a *Admission) bool {
		rw := httptest.NewRecorder()
		a.Filter(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})).ServeHTTP(rw, httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil))

		return rw.Code == http.StatusOK
	}

	const prefix = "/microservices/lares.account.interface/"

	blocked := func(node string) {
		t.Helper()

		p := newProcess(node)
		require.Error(t, p.registrar.Register(ctx, p.instance))
		require.False(t, admitsHTTP(p.admission))
		require.Nil(t, read(prefix+p.instance.ID))
	}

	node := "account-" + token
	slot, pending := "/pantheon-local/slots/"+node, "/pantheon-local/pending/"+node
	left := newProcess(node)
	right := newProcess(node)

	var first, second error

	var wg sync.WaitGroup

	wg.Go(func() { first = left.registrar.Register(ctx, left.instance) })
	wg.Go(func() { second = right.registrar.Register(ctx, right.instance) })
	wg.Wait()
	require.NotEqual(t, first == nil, second == nil, "exactly one process may register a slot")

	if first != nil {
		left, right, second = right, left, first
	}

	require.Error(t, second)
	require.False(t, admitsHTTP(right.admission))
	require.Nil(t, read(prefix+right.instance.ID))
	wait(left, "ready")

	record := read(prefix + left.instance.ID)
	require.NotNil(t, record)

	want, err := json.Marshal(left.instance)
	require.NoError(t, err)
	require.Equal(t, want, record.Value)
	require.NotZero(t, record.Lease)

	for key, lease := range map[string]int64{prefix + left.instance.ID: record.Lease, slot: record.Lease, pending: 0} {
		item := read(key)
		require.NotNil(t, item)
		require.Equal(t, lease, item.Lease)
		require.Equal(t, record.CreateRevision, item.CreateRevision)
		require.Equal(t, item.CreateRevision, item.ModRevision)
		require.EqualValues(t, 1, item.Version)

		if key != prefix+left.instance.ID {
			require.Equal(t, left.instance.ID, string(item.Value))
		}
	}

	// Stop renewing a second slot during failed drain. Its lease must expire
	// while the first slot stays live beyond the original grant.
	crashed := newProcess(node + "-crash")
	require.NoError(t, crashed.registrar.Register(ctx, crashed.instance))
	wait(crashed, "ready")

	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)

		rw := httptest.NewRecorder()
		crashed.admission.Filter(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(entered)
			<-release
			w.WriteHeader(http.StatusOK)
		})).ServeHTTP(rw, httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil))
	}()

	<-entered

	abort, stop := context.WithCancel(ctx)
	stop()
	require.ErrorIs(t, crashed.admission.Stop(abort), context.Canceled)
	close(release)
	<-done

	crashed.cleanup()
	blocked(node + "-crash")
	require.Eventually(t, func() bool {
		got, err := client.Get(ctx, slot+"-crash")
		return err == nil && len(got.Kvs) == 0
	}, 25*time.Second, 200*time.Millisecond)
	require.Nil(t, read(prefix+crashed.instance.ID))
	require.Equal(t, crashed.instance.ID, string(read(pending+"-crash").Value))
	blocked(node + "-crash")
	require.Equal(t, record.Lease, read(slot).Lease)
	require.Equal(t, record.ModRevision, read(prefix+left.instance.ID).ModRevision)
	require.Equal(t, "ready", left.admission.Status().State)

	require.NoError(t, left.registrar.Deregister(ctx, left.instance))
	require.Nil(t, read(prefix+left.instance.ID))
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

	collision := newProcess(node + "-collision")
	_, err = client.Put(ctx, prefix+collision.instance.ID, "occupied")
	require.NoError(t, err)
	require.Error(t, collision.registrar.Register(ctx, collision.instance))
	require.Equal(t, "occupied", string(read(prefix+collision.instance.ID).Value))
	require.Nil(t, read(slot+"-collision"))
	require.Nil(t, read(pending+"-collision"))

	for _, loss := range []string{"lease", "instance", "slot", "pending"} {
		other := node + "-" + loss
		p := newProcess(other)
		require.NoError(t, p.registrar.Register(ctx, p.instance))
		wait(p, "ready")

		instKV := read(prefix + p.instance.ID)
		require.NotNil(t, instKV)

		switch loss {
		case "lease":
			_, err = client.Revoke(ctx, etcdclient.LeaseID(instKV.Lease))
		case "instance":
			_, err = client.Put(ctx, prefix+p.instance.ID, "replacement")
		case "slot":
			_, err = client.Put(ctx, "/pantheon-local/slots/"+other, "replacement")
		case "pending":
			_, err = client.Put(ctx, "/pantheon-local/pending/"+other, p.instance.ID)
		}

		require.NoError(t, err)
		wait(p, "failed")
		require.False(t, admitsHTTP(p.admission))
		require.Error(t, p.registrar.Deregister(ctx, p.instance))
		require.Equal(t, p.instance.ID, string(read("/pantheon-local/pending/"+other).Value))

		if loss == "slot" {
			require.Equal(t, "replacement", string(read("/pantheon-local/slots/"+other).Value))
		}

		if loss == "instance" {
			require.Equal(t, "replacement", string(read(prefix+p.instance.ID).Value))
		}

		blocked(other)
	}
}
