package server

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/transport"
	adminv1 "github.com/go-pantheon/lares/gen/api/server/account/admin/account/v1"
	interfacev1 "github.com/go-pantheon/lares/gen/api/server/account/interface/account/v1"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const sliServiceName = "account"

type sliOp int

const (
	opRegister sliOp = iota
	opLogin
	opRefresh
	opToken
	opOAuth
	opAdmin
	opOther
	opCount
)

var sliOpNames = [opCount]string{
	opRegister: "register",
	opLogin:    "login",
	opRefresh:  "refresh",
	opToken:    "token",
	opOAuth:    "oauth",
	opAdmin:    "admin",
	opOther:    "other",
}

type sliOutcome int

const (
	outcomeOK sliOutcome = iota
	outcomeRejected
	outcomeError
	outcomeCount
)

var sliOutcomeNames = [outcomeCount]string{
	outcomeOK:       "ok",
	outcomeRejected: "rejected",
	outcomeError:    "error",
}

type sliErrClass int

const (
	errClassInternal sliErrClass = iota
	errClassTimeout
	errClassUnavailable
	errClassOther
	errClassCount
)

var sliErrClassNames = [errClassCount]string{
	errClassInternal:    "internal",
	errClassTimeout:     "timeout",
	errClassUnavailable: "unavailable",
	errClassOther:       "other",
}

type sliReason int

const (
	reasonAdmissionClosed sliReason = iota
	reasonRateLimited
	reasonUnauthorized
	reasonInvalidArgument
	reasonOther
	reasonCount
)

var sliReasonNames = [reasonCount]string{
	reasonAdmissionClosed: "admission_closed",
	reasonRateLimited:     "rate_limited",
	reasonUnauthorized:    "unauthorized",
	reasonInvalidArgument: "invalid_argument",
	reasonOther:           "other",
}

var sliDurationBuckets = []float64{
	0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.0,
}

type sliRecorder struct {
	requests   [opCount][outcomeCount]prometheus.Counter
	errors     [opCount][errClassCount]prometheus.Counter
	durations  [opCount]prometheus.Observer
	rejections [reasonCount]prometheus.Counter
}

var (
	defaultSLIOnce sync.Once
	defaultSLI     *sliRecorder
)

func defaultSLIRecorder() *sliRecorder {
	defaultSLIOnce.Do(func() {
		defaultSLI = newSLIRecorder(prometheus.DefaultRegisterer)
	})

	return defaultSLI
}

func newSLIRecorder(reg prometheus.Registerer) *sliRecorder {
	reqVec := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "pantheon_service_requests_total",
		Help: "Total handled requests partitioned by service, operation, and outcome.",
	}, []string{"service", "op", "outcome"})

	errVec := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "pantheon_service_errors_total",
		Help: "Total server errors partitioned by service, operation, and error class.",
	}, []string{"service", "op", "error_class"})

	durVec := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "pantheon_service_request_duration_seconds",
		Help:    "In-process request handling duration in seconds.",
		Buckets: sliDurationBuckets,
	}, []string{"service", "op"})

	rejVec := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "pantheon_service_rejections_total",
		Help: "Total controlled rejections partitioned by service and finite reason.",
	}, []string{"service", "reason"})

	if reg != nil {
		reg.MustRegister(reqVec, errVec, durVec, rejVec)
	}

	r := &sliRecorder{}

	for op := range opCount {
		opName := sliOpNames[op]
		r.durations[op] = durVec.WithLabelValues(sliServiceName, opName)

		for out := range outcomeCount {
			r.requests[op][out] = reqVec.WithLabelValues(sliServiceName, opName, sliOutcomeNames[out])
		}

		for ec := range errClassCount {
			r.errors[op][ec] = errVec.WithLabelValues(sliServiceName, opName, sliErrClassNames[ec])
		}
	}

	for reason := range reasonCount {
		r.rejections[reason] = rejVec.WithLabelValues(sliServiceName, sliReasonNames[reason])
	}

	return r
}

type sliStateKey struct{}

type sliRequestState struct {
	start    time.Time
	recorded atomic.Bool
}

func withSLIStart(ctx context.Context, start time.Time) context.Context {
	return context.WithValue(ctx, sliStateKey{}, &sliRequestState{start: start})
}

func sliStateFromContext(ctx context.Context) *sliRequestState {
	state, _ := ctx.Value(sliStateKey{}).(*sliRequestState)

	return state
}

func mapAccountOp(operation string) sliOp {
	switch operation {
	case interfacev1.OperationAccountInterfaceUsernameRegister:
		return opRegister
	case interfacev1.OperationAccountInterfaceUsernameLogin:
		return opLogin
	case interfacev1.OperationAccountInterfaceRefresh:
		return opRefresh
	case interfacev1.OperationAccountInterfaceToken:
		return opToken
	case interfacev1.OperationAccountInterfaceAppleLogin,
		interfacev1.OperationAccountInterfaceAppleLoginCallback,
		interfacev1.OperationAccountInterfaceGoogleLogin,
		interfacev1.OperationAccountInterfaceFacebookLogin:
		return opOAuth
	case adminv1.OperationAccountAdminGetById,
		adminv1.OperationAccountAdminList:
		return opAdmin
	default:
		return opOther
	}
}

func (r *sliRecorder) observeOK(op sliOp, dur time.Duration) {
	r.requests[op][outcomeOK].Inc()
	r.durations[op].Observe(dur.Seconds())
}

func (r *sliRecorder) observeRejected(op sliOp, reason sliReason, dur time.Duration) {
	r.requests[op][outcomeRejected].Inc()
	r.rejections[reason].Inc()
	r.durations[op].Observe(dur.Seconds())
}

func (r *sliRecorder) observeError(op sliOp, class sliErrClass, dur time.Duration) {
	r.requests[op][outcomeError].Inc()
	r.errors[op][class].Inc()
	r.durations[op].Observe(dur.Seconds())
}

func (r *sliRecorder) observeOuterCodec(ctx context.Context) {
	start := time.Now()

	if state := sliStateFromContext(ctx); state != nil {
		if !state.recorded.CompareAndSwap(false, true) {
			return
		}

		start = state.start
	}

	r.observeRejected(opOther, reasonInvalidArgument, time.Since(start))
}

func classifyAccountError(err error) (sliOutcome, sliReason, sliErrClass) {
	if errors.Is(err, context.DeadlineExceeded) {
		return outcomeError, reasonOther, errClassTimeout
	}

	if st, ok := status.FromError(err); ok && st.Code() != codes.OK && st.Code() != codes.Unknown {
		switch st.Code() {
		case codes.ResourceExhausted:
			return outcomeRejected, reasonRateLimited, errClassOther
		case codes.Unauthenticated, codes.PermissionDenied:
			return outcomeRejected, reasonUnauthorized, errClassOther
		case codes.InvalidArgument, codes.AlreadyExists, codes.FailedPrecondition:
			return outcomeRejected, reasonInvalidArgument, errClassOther
		case codes.DeadlineExceeded:
			return outcomeError, reasonOther, errClassTimeout
		case codes.Unavailable:
			return outcomeError, reasonOther, errClassUnavailable
		case codes.Internal:
			return outcomeError, reasonOther, errClassInternal
		}
	}

	if ke := kerrors.FromError(err); ke != nil {
		switch ke.Code {
		case 429:
			return outcomeRejected, reasonRateLimited, errClassOther
		case 401, 403:
			return outcomeRejected, reasonUnauthorized, errClassOther
		case 400, 409, 422:
			return outcomeRejected, reasonInvalidArgument, errClassOther
		case 408, 504:
			return outcomeError, reasonOther, errClassTimeout
		case 503:
			return outcomeError, reasonOther, errClassUnavailable
		case 500:
			return outcomeError, reasonOther, errClassInternal
		}
	}

	return outcomeError, reasonOther, errClassOther
}

// middleware records in-process handling outcomes and duration. It must sit
// outside recovery.Recovery so panics converted to 500 are always observed;
// a panic defer also guards direct calls without recovery middleware.
// Unmatched HTTP 404/405 routes never reach Kratos middleware and remain unobserved.
func (r *sliRecorder) middleware() middleware.Middleware {
	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (reply any, err error) {
			start := time.Now()
			op := opOther

			if tr, ok := transport.FromServerContext(ctx); ok {
				op = mapAccountOp(tr.Operation())
			}

			state := sliStateFromContext(ctx)
			panicking := true

			defer func() {
				if !panicking {
					return
				}

				if state != nil && !state.recorded.CompareAndSwap(false, true) {
					return
				}

				r.observeError(op, errClassInternal, time.Since(start))
			}()

			reply, err = handler(ctx, req)
			panicking = false

			if state != nil && !state.recorded.CompareAndSwap(false, true) {
				return reply, err
			}

			dur := time.Since(start)

			if err == nil {
				r.observeOK(op, dur)

				return reply, nil
			}

			outcome, reason, class := classifyAccountError(err)
			if outcome == outcomeRejected {
				r.observeRejected(op, reason, dur)
			} else {
				r.observeError(op, class, dur)
			}

			return reply, err
		}
	}
}
