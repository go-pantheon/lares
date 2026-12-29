package server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/go-pantheon/lares/internal/admission"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/stats"
)

func TestAccountControlAdapterContract(t *testing.T) {
	t.Parallel()

	// server.Status must remain type-identical and wire-compatible with admission.Status.
	a1 := NewAdmission()
	a2 := NewAdmission()
	require.NotEqual(t, a1.ID(), a2.ID())
	require.Regexp(t, "^[A-Z2-7]{26}$", a1.ID())

	require.Equal(t, admission.Status{ID: a1.ID(), State: "starting"}, a1.Status())

	raw, err := json.Marshal(a1.Status())
	require.NoError(t, err)
	require.JSONEq(t, `{"id":"`+a1.ID()+`","state":"starting","inflight":0,"connections":0}`, string(raw))

	// Invalid control IDs and canceled contexts must fail closed with generic errors.
	_, err = Control(t.Context(), "invalid-generation-id")
	require.Error(t, err)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	_, err = Control(canceled, "")
	require.Error(t, err)

	// Drain only accepts the matching generation ID and tracks live HTTP/gRPC connections.
	a1.Refresh(time.Now(), true)

	c1, c2 := net.Pipe()
	defer func() {
		_ = c1.Close()
		_ = c2.Close()
	}()

	a1.ConnState(c1, http.StateNew)
	rpcCtx := a1.TagConn(t.Context(), &stats.ConnTagInfo{})
	a1.HandleConn(rpcCtx, &stats.ConnBegin{})

	require.Equal(t, Status{ID: a1.ID(), State: "ready", Connections: 2}, a1.Status())
	require.False(t, a1.Drain(a2.ID()))
	require.Equal(t, "ready", a1.Status().State)

	var keepAliveDisabled bool

	a1.SetStopKeepAlive(func() { keepAliveDisabled = true })
	require.True(t, a1.Drain(a1.ID()))
	require.True(t, keepAliveDisabled)
	require.Equal(t, Status{ID: a1.ID(), State: "draining", Connections: 2}, a1.Status())

	a1.ConnState(c1, http.StateClosed)
	require.Equal(t, Status{ID: a1.ID(), State: "draining", Connections: 1}, a1.Status())

	a1.HandleConn(rpcCtx, &stats.ConnEnd{})
	require.NoError(t, a1.Stop(t.Context()))
	require.Equal(t, Status{ID: a1.ID(), State: "drained"}, a1.Status())
}
