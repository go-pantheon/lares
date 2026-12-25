package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-net/http/protohttp"
	ifacev1 "github.com/go-pantheon/lares/app/account/internal/http/service/v1"
	api "github.com/go-pantheon/lares/gen/api/server/account/interface/account/v1"
	"github.com/stretchr/testify/require"
)

type jsonAccount struct {
	api.UnimplementedAccountInterfaceServer
}

func (jsonAccount) Refresh(_ context.Context, req *api.RefreshRequest) (*api.RefreshResponse, error) {
	return &api.RefreshResponse{Session: req.AccountId, SessionTimeout: 9007199254740993}, nil
}

func (jsonAccount) Token(_ context.Context, req *api.TokenRequest) (*api.TokenResponse, error) {
	return &api.TokenResponse{Token: req.AccountId, TokenTimeout: 9007199254740993}, nil
}

func TestAccountJSON(t *testing.T) {
	t.Parallel()

	s := khttp.NewServer(protohttp.JSON)
	api.RegisterAccountInterfaceHTTPServer(s, jsonAccount{})

	for _, tc := range []struct{ op, want string }{
		{"token", `{"token":"account-17","tokenTimeout":"9007199254740993","session":"","sessionTimeout":"0"}`},
		{"refresh", `{"session":"account-17","sessionTimeout":"9007199254740993"}`},
	} {
		t.Run(tc.op, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/accounts/v1/"+tc.op+"?accountId=wrong", strings.NewReader(`{"accountId":"account-17","session":"test"}`))
			req.Header.Set("Content-Type", "application/json; charset=utf-8")

			res := httptest.NewRecorder()
			s.ServeHTTP(res, req)

			require.Equal(t, http.StatusOK, res.Code)
			require.JSONEq(t, tc.want, res.Body.String())
		})
	}
}

func TestAccountDevPing(t *testing.T) {
	t.Parallel()

	s := khttp.NewServer(protohttp.JSON)
	api.RegisterAccountInterfaceHTTPServer(s, ifacev1.NewAccountInterface(slog.Default(), nil))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/accounts/v1/dev/ping?message=ping-42", nil)
	res := httptest.NewRecorder()
	s.ServeHTTP(res, req)

	require.Equal(t, http.StatusOK, res.Code)

	var reply api.DevPingResponse

	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &reply))
	require.Equal(t, "ping-42", reply.GetMessage())
	_, err := time.Parse(time.RFC3339, reply.GetTime())
	require.NoError(t, err)
}
