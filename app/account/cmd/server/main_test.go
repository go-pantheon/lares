package main

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"testing"

	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	"github.com/go-pantheon/lares/app/account/internal/server"
	"github.com/stretchr/testify/require"
)

func TestSchemaMode(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		value   string
		present bool
		want    string
	}{
		{"", false, "verify"}, {"verify", true, "verify"}, {"init", true, "init"}, {"", true, ""}, {"1", true, ""}, {" init", true, ""}, {"INIT", true, ""},
	} {
		mode, err := schemaMode(tc.value, tc.present)
		require.Equal(t, tc.want, mode)
		require.Equal(t, tc.want == "", err != nil)
	}
}

func TestControlCommand(t *testing.T) {
	t.Parallel()

	id := server.NewAdmission().ID()
	for _, tc := range []struct {
		args []string
		want string
		err  bool
	}{
		{[]string{"-drain-status"}, "", false}, {[]string{"-drain", id}, id, false},
		{[]string{"-drain", ""}, "", true}, {[]string{"-drain"}, "", true},
		{[]string{"-drain-status", "-drain", id}, "", true}, {[]string{"-drain-status", "/tmp/other"}, "", true},
	} {
		var out bytes.Buffer
		err := controlCommand(tc.args, &out, func(_ context.Context, target string) (server.Status, error) {
			require.False(t, tc.err)
			require.Equal(t, tc.want, target)

			return server.Status{ID: id, State: "drained"}, nil
		})
		require.Equal(t, tc.err, err != nil)

		if tc.err {
			require.Empty(t, out.String())
			continue
		}

		require.Equal(t, "{\"id\":\""+id+"\",\"state\":\"drained\",\"inflight\":0,\"connections\":0}\n", out.String())
	}
}

func TestBindConflictBeforeRegistration(t *testing.T) {
	t.Parallel()

	var lc net.ListenConfig

	listener, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	defer func() { require.NoError(t, listener.Close()) }()

	a := server.NewAdmission()
	h := health.NewServer(listener.Addr().String())
	app, _, err := newApp(nil, nil, h, &conf.Label{Service: "account"}, nil, slog.Default(), a)
	require.Error(t, err)
	require.Nil(t, app)
	require.Equal(t, "starting", a.Status().State)
}
