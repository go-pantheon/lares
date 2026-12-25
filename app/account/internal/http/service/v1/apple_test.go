package v1

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-kratos/kratos/v3/middleware"
	khttp "github.com/go-kratos/kratos/v3/transport/http"
	accountv1 "github.com/go-pantheon/lares/gen/api/server/account/interface/account/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestAppleCallbackRejectionAfterContextWrapping(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body string
		code string
	}{
		{name: "provider rejection", body: `{"error":"access_denied"}`, code: "CODE_ERR_APPLE"},
		{name: "missing code", body: `{}`, code: "CODE_ERR_PARAM"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			server := khttp.NewServer(khttp.Middleware(func(next middleware.Handler) middleware.Handler {
				return func(ctx context.Context, req any) (any, error) {
					ctx, cancel := context.WithCancel(ctx)
					defer cancel()

					return next(ctx, req)
				}
			}))
			accountv1.RegisterAccountInterfaceHTTPServer(server, NewAccountInterface(logger, nil))

			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/accounts/v1/apple/login/callback", strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")

			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)

			require.Equal(t, http.StatusSeeOther, rec.Code)
			require.Equal(t, _callback+"?e="+tt.code, rec.Header().Get("Location"))

			out := new(accountv1.AppleLoginCallbackResponse)
			require.NoError(t, protojson.Unmarshal(rec.Body.Bytes(), out))
			require.Equal(t, tt.code, out.GetCode().String())
			require.Contains(t, logs.String(), `"code":"`+tt.code+`"`)
		})
	}
}
