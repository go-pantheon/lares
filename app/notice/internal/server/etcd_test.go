package server

import (
	"net"
	"os"
	"testing"

	"github.com/go-pantheon/lares/app/notice/internal/conf"
	"github.com/go-pantheon/lares/internal/admission"
	"github.com/stretchr/testify/require"
)

func unusedLoopbackAddr(t *testing.T) string {
	t.Helper()

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	return addr
}

func TestNoticeNewRegistrarConfigValidation(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		cfg *conf.Registry
		a   *admission.Admission
	}{
		"nil registry config": {nil, admission.NewNotice()},
		"empty endpoints":     {&conf.Registry{Etcd: &conf.Etcd{}}, admission.NewNotice()},
		"multiple endpoints":  {&conf.Registry{Etcd: &conf.Etcd{Endpoints: []string{"127.0.0.1:2379", "127.0.0.1:2380"}}}, admission.NewNotice()},
		"nil admission":       {&conf.Registry{Etcd: &conf.Etcd{Endpoints: []string{"127.0.0.1:2379"}}}, nil},
		"zero admission":      {&conf.Registry{Etcd: &conf.Etcd{Endpoints: []string{"127.0.0.1:2379"}}}, &admission.Admission{}},
	} {
		rr, cleanup, err := NewRegistrar(tc.cfg, nil, tc.a)
		require.Error(t, err, name)
		require.Nil(t, rr, name)
		require.Nil(t, cleanup, name)
		require.NotContains(t, err.Error(), "127.0.0.1", name)
	}

	rr, cleanup, err := NewRegistrar(&conf.Registry{
		Etcd: &conf.Etcd{Endpoints: []string{unusedLoopbackAddr(t)}},
	}, nil, admission.NewNotice())
	require.NoError(t, err)
	require.NotNil(t, rr)
	require.NotNil(t, cleanup)
	cleanup()
}

//nolint:paralleltest // Exercises process-level PANTHEON_ETCD_CLUSTER_ID lookup.
func TestNoticeNewRegistrarClusterEnv(t *testing.T) {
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
	}, nil, admission.NewNotice())
	require.Error(t, err)
	require.NotContains(t, err.Error(), "etcd-0")

	t.Setenv(admission.EtcdClusterIDEnv, "")

	_, _, err = NewRegistrar(&conf.Registry{
		Etcd: &conf.Etcd{Endpoints: []string{"etcd-0.pantheon.local:2379"}},
	}, nil, admission.NewNotice())
	require.Error(t, err)

	t.Setenv(admission.EtcdClusterIDEnv, "42")

	for name, endpoints := range map[string][]string{
		"single loopback rejected": {"127.0.0.1:2379"},
		"duplicate rejected":       {"etcd-0.pantheon.local:2379", "etcd-0.pantheon.local:2379"},
	} {
		rr, cleanup, err := NewRegistrar(&conf.Registry{
			Etcd: &conf.Etcd{Endpoints: endpoints},
		}, nil, admission.NewNotice())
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
		}, nil, admission.NewNotice())
		require.NoError(t, err, name)
		require.NotNil(t, rr, name)
		require.NotNil(t, cleanup, name)
		cleanup()
	}
}
