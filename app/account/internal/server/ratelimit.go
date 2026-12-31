package server

import (
	"context"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/transport"
	khttp "github.com/go-kratos/kratos/v3/transport/http"
	interfacev1 "github.com/go-pantheon/lares/gen/api/server/account/interface/account/v1"
)

const (
	authRateLimitEnv    = "PANTHEON_AUTH_RATE_LIMIT"
	maxRateLimitBuckets = 16384
	defaultAuthBurst    = 30
	defaultAuthRate     = 1.0 // requests per second (60/min)
)

type tokenBucket struct {
	tokens   float64
	lastSeen time.Time
}

// authRateLimiter is a bounded per-IP token bucket limiter for public auth endpoints.
type authRateLimiter struct {
	mu      sync.Mutex
	burst   float64
	rate    float64
	maxSize int
	buckets map[string]*tokenBucket
	now     func() time.Time
}

func newAuthRateLimiter(rate float64, burst int, maxSize int) *authRateLimiter {
	if rate <= 0 {
		rate = defaultAuthRate
	}

	if burst <= 0 {
		burst = defaultAuthBurst
	}

	if maxSize <= 0 {
		maxSize = maxRateLimitBuckets
	}

	return &authRateLimiter{
		burst:   float64(burst),
		rate:    rate,
		maxSize: maxSize,
		buckets: make(map[string]*tokenBucket),
		now:     time.Now,
	}
}

func defaultAuthRateLimiterFromEnv() *authRateLimiter {
	rate := defaultAuthRate
	burst := defaultAuthBurst

	if raw := strings.TrimSpace(os.Getenv(authRateLimitEnv)); raw != "" {
		parts := strings.Split(raw, ":")
		if len(parts) == 2 {
			if r, err := strconv.ParseFloat(parts[0], 64); err == nil && r > 0 {
				rate = r
			}

			if b, err := strconv.Atoi(parts[1]); err == nil && b > 0 {
				burst = b
			}
		}
	}

	return newAuthRateLimiter(rate, burst, maxRateLimitBuckets)
}

func (l *authRateLimiter) allow(key string) bool {
	now := l.now()

	l.mu.Lock()
	defer l.mu.Unlock()

	b, exists := l.buckets[key]
	if !exists {
		if len(l.buckets) >= l.maxSize {
			l.evictOldestLocked()
		}

		l.buckets[key] = &tokenBucket{tokens: l.burst - 1, lastSeen: now}

		return true
	}

	elapsed := now.Sub(b.lastSeen).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * l.rate
		if b.tokens > l.burst {
			b.tokens = l.burst
		}
	}

	b.lastSeen = now
	if b.tokens < 1 {
		return false
	}

	b.tokens--

	return true
}

func (l *authRateLimiter) evictOldestLocked() {
	var (
		oldestKey  string
		oldestTime time.Time
		first      = true
	)

	for k, v := range l.buckets {
		if first || v.lastSeen.Before(oldestTime) {
			oldestKey = k
			oldestTime = v.lastSeen
			first = false
		}
	}

	if oldestKey != "" {
		delete(l.buckets, oldestKey)
	}
}

func isRateLimitedOperation(op string) bool {
	switch op {
	case interfacev1.OperationAccountInterfaceUsernameLogin,
		interfacev1.OperationAccountInterfaceUsernameRegister,
		interfacev1.OperationAccountInterfaceAppleLogin,
		interfacev1.OperationAccountInterfaceGoogleLogin,
		interfacev1.OperationAccountInterfaceFacebookLogin,
		interfacev1.OperationAccountInterfaceRefresh,
		interfacev1.OperationAccountInterfaceToken:
		return true
	default:
		return false
	}
}

func clientIPKey(ctx context.Context) string {
	req, ok := khttp.RequestFromServerContext(ctx)
	if !ok || req == nil || req.RemoteAddr == "" {
		return "unknown"
	}

	if ap, err := netip.ParseAddrPort(req.RemoteAddr); err == nil {
		return ap.Addr().Unmap().String()
	}

	if host, _, err := net.SplitHostPort(req.RemoteAddr); err == nil && host != "" {
		return host
	}

	return req.RemoteAddr
}

func (l *authRateLimiter) middleware() middleware.Middleware {
	return func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			if tr, ok := transport.FromServerContext(ctx); ok && isRateLimitedOperation(tr.Operation()) {
				if !l.allow(clientIPKey(ctx)) {
					return nil, kerrors.New(429, "RATE_LIMITED", "too many requests")
				}
			}

			return next(ctx, req)
		}
	}
}
