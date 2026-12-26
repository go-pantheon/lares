package server

import (
	"context"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	"github.com/stretchr/testify/require"
)

type accountListener struct {
	stopped chan struct{}
	stopErr error
}

type canceledListener struct {
	accountListener
	registry.Registrar
}

func (canceledListener) Register(context.Context, *registry.ServiceInstance) error {
	return nil
}

func (canceledListener) Start(context.Context) error {
	return context.Canceled
}

func TestCancellationBeforeRetirement(t *testing.T) {
	t.Parallel()

	a := NewAdmission()
	srv := canceledListener{accountListener: accountListener{stopped: make(chan struct{})}}
	app := kratos.New(a.Lifecycle(srv, srv)...)
	done := make(chan error, 1)

	go func() { done <- app.Run() }()

	select {
	case err := <-done:
		require.ErrorIs(t, err, errRegistration)
	case <-time.After(4 * time.Second):
		t.Fatal("Kratos Run blocked")
	}
}

func (s accountListener) Start(context.Context) error {
	<-s.stopped
	return nil
}

func (s accountListener) Stop(context.Context) error {
	close(s.stopped)
	return s.stopErr
}

func startAccount(t *testing.T, r *registrar, stopErr error) (*kratos.App, <-chan error, <-chan struct{}) {
	t.Helper()

	transport := accountListener{make(chan struct{}), stopErr}
	a := r.admission
	label := &conf.Label{Service: "lares.account.interface", Profile: "DEV", Color: "local", Version: "v0.0.1", Node: "account"}
	options := a.Registration(label, &url.URL{Scheme: "http", Host: "127.0.0.1:8100"}, &url.URL{Scheme: "grpc", Host: "127.0.0.1:9100"})
	app := kratos.New(append(options, a.Lifecycle(r, transport)...)...)
	done := make(chan error, 1)

	go func() { done <- app.Run() }()

	return app, done, transport.stopped
}

func stopAccount(t *testing.T, app *kratos.App) {
	t.Helper()

	results := make(chan error, 4)
	for range cap(results) {
		go func() { results <- app.Stop() }()
	}

	timeout := time.After(4 * time.Second)

	for range cap(results) {
		select {
		case err := <-results:
			require.NoError(t, err)
		case <-timeout:
			t.Fatal("Kratos Stop blocked")
		}
	}
}

func TestAccountKratosExit(t *testing.T) {
	t.Parallel()

	transportErr := errors.New("transport failed")

	for _, tc := range []struct {
		name, fault  string
		stopErr      error
		drainFailure bool
		want         error
	}{
		{"normal", "", nil, false, nil},
		{"pure cancel", "", context.Canceled, false, nil},
		{"joined cancel", "", errors.Join(context.Canceled, context.Canceled), false, nil},
		{"mixed cancel", "", errors.Join(context.Canceled, transportErr), false, transportErr},
		{"registration unknown", "register lost reply", transportErr, false, errRegistration},
		{"last second rewrite", "slot rewrite", nil, false, errRegistration},
		{"revoke unknown", "revoke lost reply", errors.Join(context.Canceled, transportErr), false, errRegistration},
		{"failed drain", "", transportErr, true, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, _, s := liveRegistrar(t, tc.fault)
			app, done, stopped := startAccount(t, r, tc.stopErr)

			if tc.fault != "register lost reply" {
				require.Eventually(t, func() bool { return r.admission.Status().State == "ready" }, 3*time.Second, time.Millisecond)

				if tc.drainFailure {
					require.True(t, r.admission.enter())
					ctx, cancel := context.WithCancel(t.Context())
					cancel()
					require.ErrorIs(t, r.admission.Stop(ctx), context.Canceled)
					r.admission.leave()
				}

				stopAccount(t, app)
			}
			select {
			case err := <-done:
				require.ErrorIs(t, err, tc.want)

				if errors.Is(tc.stopErr, transportErr) {
					require.ErrorIs(t, err, transportErr)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("Kratos Run blocked")
			}
			select {
			case <-stopped:
			default:
				t.Fatal("listener still running")
			}
			s.mu.Lock()
			defer s.mu.Unlock()

			if tc.drainFailure || tc.fault == "register lost reply" {
				require.Zero(t, s.ttl)
				require.Zero(t, s.txns)
				require.Zero(t, s.revokes)

				return
			}

			require.Equal(t, 1, s.txns)

			if tc.fault == "slot rewrite" {
				require.Zero(t, s.revokes)
			} else {
				require.Equal(t, 1, s.revokes)
			}
		})
	}
}

func TestRenewalUntilDrained(t *testing.T) {
	t.Parallel()
	r, _, s := liveRegistrar(t, "")
	app, done, _ := startAccount(t, r, nil)
	require.Eventually(t, func() bool { return r.admission.enter() }, 3*time.Second, time.Millisecond)

	stop := make(chan error, 1)

	go func() { stop <- app.Stop() }()
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()

		return r.admission.Status().State == "draining" && s.renewals >= 2 && s.ttl == 0
	}, 3*time.Second, time.Millisecond)
	r.admission.leave()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(4 * time.Second):
		t.Fatal("Kratos Run blocked")
	}
	select {
	case err := <-stop:
		require.NoError(t, err)
	case <-time.After(4 * time.Second):
		t.Fatal("Kratos Stop blocked")
	}
}
