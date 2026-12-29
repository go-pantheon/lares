package server

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/fabrica-util/xid"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	"github.com/go-pantheon/lares/app/account/internal/http/biz"
	"github.com/go-pantheon/lares/app/account/internal/http/domain"
	ifacev1 "github.com/go-pantheon/lares/app/account/internal/http/service/v1"
	"github.com/go-pantheon/lares/app/account/internal/pkg/security"
	api "github.com/go-pantheon/lares/gen/api/server/account/interface/account/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const privacyMarker = "synthetic-http-marker"

type privacyRepo struct{ domain.AccountRepo }

func (privacyRepo) GetById(_ context.Context, uid int64) (*domain.Account, error) {
	return &domain.Account{Id: uid, Zone: uint8(profile.Zone())}, nil
}

func (privacyRepo) GetByUsername(_ context.Context, name string) (*domain.Account, error) {
	if name == "panic-test" {
		panic(privacyMarker)
	}

	return nil, xerrors.APIAuthFailed(privacyMarker).WithMetadata(map[string]string{"detail": privacyMarker}).WithCause(errors.New(privacyMarker))
}

func TestAccountHTTPPrivacy(t *testing.T) {
	t.Parallel()

	var logs bytes.Buffer

	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	repo := privacyRepo{}
	uc, err := biz.NewAccountUseCase(logger, domain.NewAccountDomain(logger, repo), domain.NewUsernameDomain(logger, repo), nil, nil, nil)
	require.NoError(t, err)

	admission := NewAdmission()
	admission.Refresh(time.Now(), true)

	srv := NewHTTPServer(&conf.Label{Profile: "dev"}, &conf.Server{Http: &conf.Server_HTTP{}}, logger, ifacev1.NewAccountInterface(logger, uc), nil, admission)

	uid, err := xid.BuildUID(1001, uint8(profile.Zone()))
	require.NoError(t, err)

	id, err := xid.EncodeID(uid)
	require.NoError(t, err)

	require.NoError(t, security.Init(&conf.Secret{
		TokenKey: strings.Repeat("T", 32), SessionKey: strings.Repeat("S", 32), PlatformKey: strings.Repeat("P", 32),
	}))

	for _, tc := range []struct {
		name, path, body string
		status           int
	}{
		{"register", "username/register", `{"username":"test-name","password":"` + strings.Repeat(privacyMarker, 2) + `"}`, 400},
		{"login", "username/login", `{"username":"login-test","password":"` + privacyMarker + `"}`, 401},
		{"panic", "username/login", `{"username":"panic-test","password":"` + privacyMarker + `"}`, 500},
		{"refresh", "refresh", `{"accountId":"` + id + `","session":"` + privacyMarker + `"}`, 400},
		{"token", "token", `{"accountId":"` + id + `","session":"` + privacyMarker + `"}`, 400},
		{"invalid id", "token", `{"accountId":"-bad-` + privacyMarker + `"}`, 400},
		{"callback", "apple/login/callback", `{"error":"` + privacyMarker + `"}`, 303},
		{"codec", "token", `{}`, 400},
	} {
		logs.Reset()

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/accounts/v1/"+tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")

		if tc.name == "codec" {
			req.Header.Set("Content-Type", "application/"+privacyMarker)
		}

		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		require.Equal(t, tc.status, rec.Code, tc.name)

		if tc.name != "codec" && logs.Len() == 0 {
			t.Errorf("%s: missing HTTP log", tc.name)
		}

		bodyHits := strings.Count(rec.Body.String(), privacyMarker) + strings.Count(rec.Header().Get("Location"), privacyMarker)
		logHits := strings.Count(logs.String(), privacyMarker)

		if bodyHits+logHits != 0 {
			t.Errorf("%s: response hits %d, log hits %d", tc.name, bodyHits, logHits)
		}
	}

	logs.Reset()

	data, err := proto.Marshal(&api.Session{AccountId: uid, Timeout: time.Now().Unix() + 60, Key: "test-key"})
	require.NoError(t, err)

	session, err := security.EncryptSession(data)
	require.NoError(t, err)

	body, err := protojson.Marshal(&api.TokenRequest{AccountId: id, Session: session})
	require.NoError(t, err)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/accounts/v1/token", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var issued api.TokenResponse

	require.NoError(t, protojson.Unmarshal(rec.Body.Bytes(), &issued))
	require.True(t, strings.Contains(logs.String(), api.OperationAccountInterfaceToken))

	for _, value := range []string{session, issued.Session, issued.Token} {
		if value == "" || strings.Contains(logs.String(), value) {
			t.Fatal("missing credential or credential found in HTTP log")
		}
	}
}
