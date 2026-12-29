package admission

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-kratos/kratos/v3/transport"
)

// Kratos v3 returns before canceling on Deregister errors and skips AfterStop
// on transport errors. Keep the business result in Admission and let Run join
// the transports before reporting either kind of failure.
type lifecycle struct {
	registry.Registrar
	admission *Admission
	cancel    context.CancelFunc
	retired   atomic.Bool
	mu        sync.Mutex
	framework error
}

func (a *Admission) Lifecycle(rr registry.Registrar, servers ...transport.Server) []kratos.Option {
	ctx, cancel := context.WithCancel(context.Background())
	l := &lifecycle{Registrar: rr, admission: a, cancel: cancel}

	for i, srv := range servers {
		servers[i] = managedTransport{srv, l}
	}

	return []kratos.Option{
		kratos.Context(ctx), kratos.Server(servers...), kratos.Registrar(l),
		kratos.StopTimeout(5 * time.Second),
		kratos.BeforeStop(func(ctx context.Context) error {
			a.waitForDrain(ctx)
			return nil
		}),
		kratos.AfterStop(func(context.Context) error {
			cancel()

			return errors.Join(a.stopError(), l.framework)
		}),
	}
}

func (l *lifecycle) Register(ctx context.Context, s *registry.ServiceInstance) error {
	if err := l.Registrar.Register(ctx, s); err != nil {
		// A direct error return from Register leaves the started servers running.
		l.admission.fail(err)
		l.cancel()
	}

	return nil
}

func (l *lifecycle) Deregister(ctx context.Context, s *registry.ServiceInstance) error {
	if err := l.Registrar.Deregister(ctx, s); err != nil {
		l.admission.fail(err)
	}

	l.retired.Store(true)

	return nil
}

type managedTransport struct {
	transport.Server
	app *lifecycle
}

func (s managedTransport) Start(ctx context.Context) error {
	s.app.record(s.Server.Start(ctx))

	// Kratos stops listeners only after Deregister. An earlier return, even
	// pure cancellation, must close admission before it cancels the app.
	if !s.app.retired.Load() {
		s.app.admission.fail(errRegistration)
		s.app.cancel()
	}

	return nil
}

func (s managedTransport) Stop(ctx context.Context) error {
	s.app.record(s.Server.Stop(ctx))
	s.app.record(ctx.Err())

	return nil
}

func onlyCancellation(err error) bool {
	var joined interface{ Unwrap() []error }
	if !errors.As(err, &joined) {
		return errors.Is(err, context.Canceled)
	}

	for _, cause := range joined.Unwrap() {
		if !onlyCancellation(cause) {
			return false
		}
	}

	return true
}

func (l *lifecycle) record(err error) {
	if err == nil || onlyCancellation(err) {
		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	l.framework = errors.Join(l.framework, err)
}
