package server

import (
	"context"
	"strconv"
	"testing"
	"time"

	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/transport"
	interfacev1 "github.com/go-pantheon/lares/gen/api/server/account/interface/account/v1"
	"github.com/stretchr/testify/require"
)

func TestAuthRateLimiterBurstRefillAndBound(t *testing.T) {
	t.Parallel()

	now := time.Unix(1000, 0)
	lim := newAuthRateLimiter(1.0, 2, 3)
	lim.now = func() time.Time { return now }

	require.True(t, lim.allow("192.0.2.1"))
	require.True(t, lim.allow("192.0.2.1"))
	require.False(t, lim.allow("192.0.2.1"))

	// Refills 1 token after 1s.
	now = now.Add(time.Second)

	require.True(t, lim.allow("192.0.2.1"))
	require.False(t, lim.allow("192.0.2.1"))

	// Evicts oldest entry when bucket count reaches maxSize.
	for i := range 5 {
		now = now.Add(10 * time.Millisecond)

		require.True(t, lim.allow("192.0.2."+strconv.Itoa(i+10)))
	}

	require.LessOrEqual(t, len(lim.buckets), 3)
}

func TestAuthRateLimiterMiddleware(t *testing.T) {
	t.Parallel()

	lim := newAuthRateLimiter(0.01, 1, 16)
	mw := lim.middleware()

	handler := mw(func(context.Context, any) (any, error) { return "ok", nil })

	loginCtx := transport.NewServerContext(t.Context(), fakeGRPCTransporter{
		op: interfacev1.OperationAccountInterfaceUsernameLogin,
	})
	_, err := handler(loginCtx, nil)
	require.NoError(t, err)

	_, err = handler(loginCtx, nil)
	require.Error(t, err)
	require.EqualValues(t, 429, kerrors.FromError(err).Code)

	// Non-auth endpoint (DevPing) is exempt.
	pingCtx := transport.NewServerContext(t.Context(), fakeGRPCTransporter{
		op: interfacev1.OperationAccountInterfaceDevPing,
	})
	_, err = handler(pingCtx, nil)
	require.NoError(t, err)
}
