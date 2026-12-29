package admission

import (
	"context"
	"crypto/rand"
	"net"
	"net/http"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
)

const (
	freshFor   = 3 * time.Second
	drainLimit = 30 * time.Second

	accountService = "lares.account.interface"
	noticeService  = "lares.notice.interface"
)

type Status struct {
	ID          string `json:"id"`
	State       string `json:"state"`
	Inflight    int    `json:"inflight"`
	Connections int    `json:"connections"`
}

// Hooks lets a service attach rejection and timing callbacks without coupling
// shared admission primitives to service metrics packages.
type Hooks struct {
	OnReject        func(time.Duration)
	WrapHTTPContext func(context.Context, time.Time) context.Context
}

// Admission serializes entry, expiry and drain. Health traffic uses its own server.
type Admission struct {
	mu              sync.Mutex
	id              string
	service         string
	unavailableMsg  string
	state           string
	lastProbe       time.Time
	expires         time.Time
	inflight        int
	connections     map[any]struct{}
	stopKeepAlive   func()
	onReject        func(time.Duration)
	wrapHTTPContext func(context.Context, time.Time) context.Context
	done            chan struct{}
	timer           *time.Timer
	firstErr        error
}

var _ stats.Handler = (*Admission)(nil)

func newAdmission(service, unavailableMsg string) *Admission {
	return &Admission{
		id:             rand.Text(),
		service:        service,
		unavailableMsg: unavailableMsg,
		state:          "starting",
		done:           make(chan struct{}),
		connections:    make(map[any]struct{}),
	}
}

func NewAccount() *Admission {
	return newAdmission(accountService, "account unavailable")
}

func NewNotice() *Admission {
	return newAdmission(noticeService, "notice unavailable")
}

func (a *Admission) ID() string { return a.id }

func (a *Admission) SetHooks(h Hooks) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.onReject = h.OnReject
	a.wrapHTTPContext = h.WrapHTTPContext
}

func (a *Admission) SetStopKeepAlive(fn func()) {
	a.mu.Lock()
	a.stopKeepAlive = fn
	closed := a.state == "draining" || a.state == "drained" || a.state == "failed"
	a.mu.Unlock()

	if closed && fn != nil {
		fn()
	}
}

func (a *Admission) Refresh(start time.Time, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()

	switch a.state {
	case "starting", "unavailable", "ready":
		if !a.lastProbe.IsZero() && start.Before(a.lastProbe) {
			return
		}

		a.lastProbe = start
		a.expires = start.Add(freshFor)
		a.state = "unavailable"

		if ok && time.Now().Before(a.expires) {
			a.state = "ready"
		}
	}
}

func (a *Admission) readyLocked() bool {
	if a.state == "ready" && !time.Now().Before(a.expires) {
		a.state = "unavailable"
	}

	return a.state == "ready"
}

func (a *Admission) Status() Status {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.readyLocked()

	return Status{ID: a.id, State: a.state, Inflight: a.inflight, Connections: len(a.connections)}
}

func (a *Admission) Ready(w http.ResponseWriter, _ *http.Request) {
	if a.Status().State != "ready" {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}

	w.WriteHeader(http.StatusOK)
}

func (a *Admission) enter() bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	if !a.readyLocked() {
		return false
	}

	a.inflight++

	return true
}

func (a *Admission) enterHTTP() (bool, func(time.Duration), func(context.Context, time.Time) context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if !a.readyLocked() {
		return false, a.onReject, nil
	}

	a.inflight++

	return true, nil, a.wrapHTTPContext
}

func (a *Admission) enterUnary() (bool, func(time.Duration)) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if !a.readyLocked() {
		return false, a.onReject
	}

	a.inflight++

	return true, nil
}

func (a *Admission) leave() {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.inflight--
	a.finishLocked()
}

func (a *Admission) finishLocked() {
	if a.state != "draining" {
		return
	}

	if !time.Now().Before(a.expires) {
		a.failLocked(context.DeadlineExceeded)
		return
	}

	if a.inflight == 0 && len(a.connections) == 0 {
		a.timer.Stop()
		a.state = "drained"
		close(a.done)
	}
}

func (a *Admission) fail(err error) {
	a.mu.Lock()

	var stopKeepAlive func()
	if a.firstErr == nil {
		stopKeepAlive = a.stopKeepAlive
	}

	a.failLocked(err)
	a.mu.Unlock()

	if stopKeepAlive != nil {
		stopKeepAlive()
	}
}

func (a *Admission) failLocked(err error) {
	if a.firstErr != nil {
		return
	}

	a.firstErr = err
	if a.timer != nil {
		a.timer.Stop()
	}

	if a.state != "drained" {
		close(a.done)
	}

	a.state = "failed"
}

func (a *Admission) Drain(id string) bool {
	a.mu.Lock()

	if id != a.id {
		a.mu.Unlock()
		return false
	}

	switch a.state {
	case "draining", "drained", "failed":
		a.mu.Unlock()
		return true
	}

	a.state = "draining"
	a.expires = time.Now().Add(drainLimit)
	a.timer = time.AfterFunc(drainLimit, func() {
		a.mu.Lock()
		defer a.mu.Unlock()

		a.finishLocked()
	})
	a.finishLocked()
	stopKeepAlive := a.stopKeepAlive
	a.mu.Unlock()

	if stopKeepAlive != nil {
		stopKeepAlive()
	}

	return true
}

func (a *Admission) Stop(ctx context.Context) error {
	a.waitForDrain(ctx)
	return a.stopError()
}

func (a *Admission) waitForDrain(ctx context.Context) {
	a.Drain(a.id)
	select {
	case <-a.done:
	case <-ctx.Done():
		a.mu.Lock()
		if a.state == "draining" {
			a.failLocked(ctx.Err())
		}
		a.mu.Unlock()
	}
}

func (a *Admission) stopError() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.firstErr
}

func (a *Admission) Filter(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ok, onReject, wrapCtx := a.enterHTTP()

		if !ok {
			if onReject != nil {
				onReject(time.Since(start))
			}

			w.Header().Set("Connection", "close")
			w.WriteHeader(http.StatusServiceUnavailable)

			return
		}

		defer a.leave()

		if wrapCtx != nil {
			r = r.WithContext(wrapCtx(r.Context(), start))
		}

		next.ServeHTTP(w, r)
	})
}

func (a *Admission) Unary(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
	start := time.Now()
	ok, onReject := a.enterUnary()

	if !ok {
		if onReject != nil {
			onReject(time.Since(start))
		}

		msg := a.unavailableMsg
		if msg == "" {
			msg = "service unavailable"
		}

		return nil, status.Error(codes.Unavailable, msg)
	}

	defer a.leave()

	return next(ctx, req)
}

// Only transports opened before drain can carry admitted requests. Later
// probes are rejected per request and cannot extend the drain deadline.
func (a *Admission) connection(key any, open bool) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if !open {
		delete(a.connections, key)
		a.finishLocked()

		return
	}

	switch a.state {
	case "starting", "ready", "unavailable":
		a.connections[key] = struct{}{}
	}
}

func (a *Admission) ConnState(conn net.Conn, s http.ConnState) {
	switch s {
	case http.StateNew:
		a.connection(conn, true)
	case http.StateClosed, http.StateHijacked:
		a.connection(conn, false)
	}
}

type connKey struct{}

func (a *Admission) TagConn(ctx context.Context, info *stats.ConnTagInfo) context.Context {
	return context.WithValue(ctx, connKey{}, info)
}

func (a *Admission) HandleConn(ctx context.Context, s stats.ConnStats) {
	switch s.(type) {
	case *stats.ConnBegin:
		a.connection(ctx.Value(connKey{}), true)
	case *stats.ConnEnd:
		a.connection(ctx.Value(connKey{}), false)
	}
}

func (*Admission) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context { return ctx }
func (*Admission) HandleRPC(context.Context, stats.RPCStats)                       {}
