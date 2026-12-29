package server

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"testing"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	"github.com/go-pantheon/lares/internal/admission"
	"github.com/stretchr/testify/require"
)

var errCaptureRegister = errors.New("capture account registration")

type accountCaptureRegistrar struct {
	registry.Registrar
	instance *registry.ServiceInstance
}

func (c *accountCaptureRegistrar) Register(_ context.Context, s *registry.ServiceInstance) error {
	c.instance = s
	return errCaptureRegister
}

func captureAccountInstance(t *testing.T, a *Admission, service string) *registry.ServiceInstance {
	t.Helper()

	label := &conf.Label{Service: service, Profile: "DEV", Color: "local", Version: "v0.0.1", Node: "account"}
	opts := a.Registration(label, &url.URL{Scheme: "http", Host: "127.0.0.1:8100"}, &url.URL{Scheme: "grpc", Host: "127.0.0.1:9100"})
	capture := new(accountCaptureRegistrar)
	app := kratos.New(append(opts, kratos.Registrar(capture))...)
	require.ErrorIs(t, app.Run(), errCaptureRegister)
	require.NotNil(t, capture.instance)

	return capture.instance
}

func unusedLoopbackAddr(t *testing.T) string {
	t.Helper()

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	return addr
}

func TestAccountRegistrationAdapterContract(t *testing.T) {
	t.Parallel()

	a := NewAdmission()
	inst := captureAccountInstance(t, a, "lares.account.interface")
	require.Equal(t, a.ID(), inst.ID)

	raw, err := json.Marshal(inst)
	require.NoError(t, err)
	require.JSONEq(t, `{
		"id":"`+inst.ID+`","name":"lares.account.interface","version":"v0.0.1",
		"metadata":{"profile":"DEV","color":"local","node":"account","ver":"v0.0.1",
			"svc":"lares.account.interface","pantheon.boot":"`+inst.ID+`"},
		"endpoints":["http://127.0.0.1:8100","grpc://127.0.0.1:9100"]
	}`, string(raw))

	// Account admission must permanently reject notice service registration without invoking dependencies.
	noticeInst := captureAccountInstance(t, a, "lares.notice.interface")
	rr, cleanup, err := admission.NewRegistrar([]string{unusedLoopbackAddr(t)}, "", "", func(context.Context) bool {
		t.Error("cross-service registration reached dependency check")
		return false
	}, a.Admission)
	require.NoError(t, err)

	defer cleanup()

	require.Error(t, rr.Register(t.Context(), noticeInst))
	require.Equal(t, "starting", a.Status().State)
}

func TestAccountNewRegistrarConfigValidation(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		cfg *conf.Registry
		a   *Admission
	}{
		"nil registry config": {nil, NewAdmission()},
		"empty endpoints":     {&conf.Registry{Etcd: &conf.Etcd{}}, NewAdmission()},
		"multiple endpoints":  {&conf.Registry{Etcd: &conf.Etcd{Endpoints: []string{"127.0.0.1:2379", "127.0.0.1:2380"}}}, NewAdmission()},
		"nil admission":       {&conf.Registry{Etcd: &conf.Etcd{Endpoints: []string{"127.0.0.1:2379"}}}, nil},
		"zero admission":      {&conf.Registry{Etcd: &conf.Etcd{Endpoints: []string{"127.0.0.1:2379"}}}, &Admission{}},
	} {
		rr, cleanup, err := NewRegistrar(tc.cfg, nil, tc.a)
		require.Error(t, err, name)
		require.Nil(t, rr, name)
		require.Nil(t, cleanup, name)
		require.NotContains(t, err.Error(), "127.0.0.1", name)
	}

	rr, cleanup, err := NewRegistrar(&conf.Registry{
		Etcd: &conf.Etcd{Endpoints: []string{unusedLoopbackAddr(t)}},
	}, nil, NewAdmission())
	require.NoError(t, err)
	require.NotNil(t, rr)
	require.NotNil(t, cleanup)
	cleanup()
}

//nolint:paralleltest // Exercises process-level PANTHEON_ETCD_CLUSTER_ID lookup.
func TestAccountNewRegistrarClusterEnv(t *testing.T) {
	prev, had := os.LookupEnv(admission.EtcdClusterIDEnv)

	t.Cleanup(func() {
		if had {
			_ = os.Setenv(admission.EtcdClusterIDEnv, prev)
		} else {
			_ = os.Unsetenv(admission.EtcdClusterIDEnv)
		}
	})

	require.NoError(t, os.Unsetenv(admission.EtcdClusterIDEnv))

	_, _, err := NewRegistrar(&conf.Registry{
		Etcd: &conf.Etcd{Endpoints: []string{"etcd-0.pantheon.local:2379", "etcd-1.pantheon.local:2379"}},
	}, nil, NewAdmission())
	require.Error(t, err)
	require.NotContains(t, err.Error(), "etcd-0")

	t.Setenv(admission.EtcdClusterIDEnv, "")

	_, _, err = NewRegistrar(&conf.Registry{
		Etcd: &conf.Etcd{Endpoints: []string{"etcd-0.pantheon.local:2379"}},
	}, nil, NewAdmission())
	require.Error(t, err)

	t.Setenv(admission.EtcdClusterIDEnv, "42")

	for name, endpoints := range map[string][]string{
		"single loopback rejected": {"127.0.0.1:2379"},
		"duplicate rejected":       {"etcd-0.pantheon.local:2379", "etcd-0.pantheon.local:2379"},
	} {
		rr, cleanup, err := NewRegistrar(&conf.Registry{
			Etcd: &conf.Etcd{Endpoints: endpoints},
		}, nil, NewAdmission())
		require.Error(t, err, name)
		require.Nil(t, rr, name)
		require.Nil(t, cleanup, name)
		require.NotContains(t, err.Error(), "127.0.0.1", name)
		require.NotContains(t, err.Error(), "42", name)
	}

	for name, endpoints := range map[string][]string{
		"single compliant": {"etcd-0.pantheon.local:2379"},
		"multi compliant":  {"etcd-0.pantheon.local:2379", "etcd-1.pantheon.local:2379"},
	} {
		rr, cleanup, err := NewRegistrar(&conf.Registry{
			Etcd: &conf.Etcd{Endpoints: endpoints},
		}, nil, NewAdmission())
		require.NoError(t, err, name)
		require.NotNil(t, rr, name)
		require.NotNil(t, cleanup, name)
		cleanup()
	}
}
