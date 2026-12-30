package v1

import (
	"bytes"
	"context"
	"encoding/base64"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/fabrica-net/http/protohttp"
	"github.com/go-pantheon/fabrica-util/security/aes"
	"github.com/go-pantheon/fabrica-util/xid"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	"github.com/go-pantheon/lares/app/account/internal/http/biz"
	"github.com/go-pantheon/lares/app/account/internal/http/domain"
	"github.com/go-pantheon/lares/app/account/internal/pkg/security"
	api "github.com/go-pantheon/lares/gen/api/server/account/interface/account/v1"
	gate "github.com/go-pantheon/lares/gen/api/server/gate/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestParseAndResolveSID(t *testing.T) {
	t.Parallel()

	sid, err := ResolveSID("", false)
	require.NoError(t, err)
	require.Equal(t, ServerID(1), sid)

	for _, tc := range []struct {
		raw  string
		want int64
	}{
		{"1", 1},
		{"7", 7},
		{strconv.FormatInt(math.MaxInt64, 10), math.MaxInt64},
	} {
		parsed, err := ParseCanonicalSID(tc.raw)
		require.NoError(t, err, tc.raw)
		require.Equal(t, tc.want, parsed, tc.raw)

		resolved, err := ResolveSID(tc.raw, true)
		require.NoError(t, err, tc.raw)
		require.Equal(t, ServerID(tc.want), resolved, tc.raw)
	}

	for _, bad := range []string{
		"", "0", "00", "01", "07", "+1", "+7", "-1", "-7",
		" 1", "1 ", "\t7", "7\n", "7,7", "abc", "9223372036854775808",
	} {
		_, err := ParseCanonicalSID(bad)
		require.ErrorIs(t, err, ErrInvalidSID, bad)

		_, err = ResolveSID(bad, true)
		require.ErrorIs(t, err, ErrInvalidSID, bad)
	}

	_, err = NewAccountInterfaceWithScope(slog.Default(), nil, 0, AuthorizedColor("blue"))
	require.ErrorIs(t, err, ErrInvalidSID)

	_, err = NewAccountInterfaceWithScope(slog.Default(), nil, -7, AuthorizedColor("blue"))
	require.ErrorIs(t, err, ErrInvalidSID)

	for _, okColor := range []string{"local", "blue", "qa", "canary-1", "a" + strings.Repeat("b", 31)} {
		require.True(t, ValidAuthorizedColor(okColor), okColor)

		parsedColor, parseErr := ParseAuthorizedColor(okColor)
		require.NoError(t, parseErr, okColor)
		require.Equal(t, AuthorizedColor(okColor), parsedColor, okColor)
	}

	for _, badColor := range []string{"", " ", " blue", "blue ", "Blue", "1blue", "-blue", "blue_1", strings.Repeat("a", 33)} {
		require.False(t, ValidAuthorizedColor(badColor), badColor)

		_, parseErr := ParseAuthorizedColor(badColor)
		require.ErrorIs(t, parseErr, ErrInvalidColor, badColor)

		_, ctorErr := NewAccountInterfaceWithScope(slog.Default(), nil, ServerID(1), AuthorizedColor(badColor))
		require.ErrorIs(t, ctorErr, ErrInvalidColor, badColor)
	}
}

type sidTrackingRepo struct {
	sessionRepo
	createCalls int
	lookupCalls int
}

func (r *sidTrackingRepo) GetById(ctx context.Context, uid int64) (*domain.Account, error) {
	r.lookupCalls++
	return r.sessionRepo.GetById(ctx, uid)
}

func (r *sidTrackingRepo) GetByUsername(ctx context.Context, name string) (*domain.Account, error) {
	r.lookupCalls++
	return r.sessionRepo.GetByUsername(ctx, name)
}

func (r *sidTrackingRepo) Create(ctx context.Context, account *domain.Account) (*domain.Account, error) {
	r.createCalls++
	return r.sessionRepo.Create(ctx, account)
}

func TestAccountHTTPSIDHeaderEnforcementAndTokenServerID(t *testing.T) {
	t.Parallel()

	cfg := &conf.Secret{
		TokenKey:    strings.Repeat("T", 32),
		SessionKey:  strings.Repeat("S", 32),
		PlatformKey: strings.Repeat("P", 32),
	}
	require.NoError(t, security.Init(cfg))

	cipher, err := aes.NewAESCipher([]byte(cfg.TokenKey))
	require.NoError(t, err)

	repo := &sidTrackingRepo{}
	logger := slog.New(slog.DiscardHandler)
	uc, err := biz.NewAccountUseCase(
		logger,
		domain.NewAccountDomain(logger, repo),
		domain.NewUsernameDomain(logger, repo),
		nil, nil, nil,
	)
	require.NoError(t, err)

	svc, err := NewAccountInterfaceWithScope(logger, uc, ServerID(7), AuthorizedColor("blue"))
	require.NoError(t, err)
	require.Equal(t, int64(7), svc.ServerID())
	require.Equal(t, "blue", svc.AuthorizedColor())

	srv := khttp.NewServer(protohttp.JSON)
	api.RegisterAccountInterfaceHTTPServer(srv, svc)

	doReq := func(path string, body proto.Message, sidHeaders []string) *httptest.ResponseRecorder {
		raw, marshalErr := protojson.Marshal(body)
		require.NoError(t, marshalErr)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")

		for _, v := range sidHeaders {
			req.Header.Add(HeaderSID, v)
		}

		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		return rec
	}

	regReq := &api.UsernameRegisterRequest{
		Username: "sidtester",
		Password: "sidpassword123",
		Color:    "blue",
	}

	// Wrong, multi-value, non-canonical, and empty x-pantheon-sid headers must reject BEFORE any write or lookup.
	for name, headers := range map[string][]string{
		"wrong sid":      {"1"},
		"multi same":     {"7", "7"},
		"multi diff":     {"7", "1"},
		"leading zero":   {"07"},
		"plus sign":      {"+7"},
		"negative":       {"-7"},
		"zero":           {"0"},
		"padded":         {" 7 "},
		"comma list":     {"7,7"},
		"empty value":    {""},
		"non numeric":    {"sentinel-bad-sid"},
		"overflow int64": {"9223372036854775808"},
	} {
		rec := doReq("/accounts/v1/username/register", regReq, headers)
		require.Equal(t, http.StatusBadRequest, rec.Code, name)
		require.Empty(t, rec.Header().Get(HeaderSID), name)
		require.NotContains(t, rec.Body.String(), "sentinel-bad-sid", name)
		require.Zero(t, repo.createCalls, name)
		require.Zero(t, repo.lookupCalls, name)
	}

	// Wrong color on register must reject BEFORE any write or lookup and never leak raw input.
	for _, badColor := range []string{"local", "green", "Blue", "sentinel-bad-color"} {
		rec := doReq("/accounts/v1/username/register", &api.UsernameRegisterRequest{
			Username: regReq.Username,
			Password: regReq.Password,
			Color:    badColor,
		}, []string{"7"})
		require.Equal(t, http.StatusBadRequest, rec.Code, badColor)
		require.Empty(t, rec.Header().Get(HeaderSID), badColor)
		require.NotContains(t, rec.Body.String(), "sentinel-bad-color", badColor)
		require.Zero(t, repo.createCalls, badColor)
		require.Zero(t, repo.lookupCalls, badColor)
	}

	// Matching canonical header registers, echoes x-pantheon-sid, and issues positive ServerId=7 token.
	rec := doReq("/accounts/v1/username/register", regReq, []string{"7"})
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "7", rec.Header().Get(HeaderSID))
	require.Equal(t, 1, repo.createCalls)

	var regResp api.UsernameRegisterResponse

	require.NoError(t, protojson.Unmarshal(rec.Body.Bytes(), &regResp))
	require.True(t, regResp.GetInfo().GetRegister())

	decodeToken := func(tok string) *gate.AuthToken {
		raw, decErr := base64.URLEncoding.DecodeString(tok)
		require.NoError(t, decErr)
		plain, decErr := cipher.Decrypt(raw)
		require.NoError(t, decErr)

		out := new(gate.AuthToken)
		require.NoError(t, proto.Unmarshal(plain, out))

		return out
	}

	regToken := decodeToken(regResp.GetInfo().GetToken())
	require.Equal(t, int64(7), regToken.ServerId)
	require.Equal(t, "blue", regToken.Color)
	require.Equal(t, int32(profile.Zone()), regToken.Location)

	// Omitted optional x-pantheon-sid header succeeds using startup-bound SID=7 on login and token reissue.
	loginReq := &api.UsernameLoginRequest{Username: regReq.Username, Password: regReq.Password, Color: "blue"}
	beforeLookups := repo.lookupCalls
	badLogin := doReq("/accounts/v1/username/login", loginReq, []string{"1"})
	require.Equal(t, http.StatusBadRequest, badLogin.Code)
	require.Equal(t, beforeLookups, repo.lookupCalls)

	okLogin := doReq("/accounts/v1/username/login", loginReq, nil)
	require.Equal(t, http.StatusOK, okLogin.Code)
	require.Equal(t, "7", okLogin.Header().Get(HeaderSID))

	var loginResp api.UsernameLoginResponse

	require.NoError(t, protojson.Unmarshal(okLogin.Body.Bytes(), &loginResp))
	loginToken := decodeToken(loginResp.GetInfo().GetToken())
	require.Equal(t, int64(7), loginToken.ServerId)
	require.Equal(t, "blue", loginToken.Color)

	// Legacy DefaultColor (e.g. "qa" or "default") is preserved untouched while signing deployment's fixed "blue".
	repo.account.DefaultColor = "qa"

	for _, reqColor := range []string{"", "   ", " blue "} {
		okLogin := doReq("/accounts/v1/username/login", &api.UsernameLoginRequest{
			Username: regReq.Username,
			Password: regReq.Password,
			Color:    reqColor,
		}, nil)
		require.Equal(t, http.StatusOK, okLogin.Code, reqColor)
		require.Equal(t, "7", okLogin.Header().Get(HeaderSID), reqColor)

		var lResp api.UsernameLoginResponse

		require.NoError(t, protojson.Unmarshal(okLogin.Body.Bytes(), &lResp))
		lt := decodeToken(lResp.GetInfo().GetToken())
		require.Equal(t, int64(7), lt.ServerId, reqColor)
		require.Equal(t, "blue", lt.Color, reqColor)
		require.Equal(t, "qa", repo.account.DefaultColor, reqColor)
	}

	// Wrong color on login and token reissue rejects BEFORE repo lookup.
	beforeLookups = repo.lookupCalls
	badColorLogin := doReq("/accounts/v1/username/login", &api.UsernameLoginRequest{
		Username: regReq.Username,
		Password: regReq.Password,
		Color:    "qa",
	}, []string{"7"})
	require.Equal(t, http.StatusBadRequest, badColorLogin.Code)
	require.Equal(t, beforeLookups, repo.lookupCalls)

	// Token reissue rejects bad headers and wrong color before lookup, and succeeds with matching, empty, or whitespace color.
	tokReq := &api.TokenRequest{
		AccountId: loginResp.GetInfo().GetAccountId(),
		Session:   loginResp.GetInfo().GetSession(),
		Color:     "blue",
	}
	beforeLookups = repo.lookupCalls
	badTok := doReq("/accounts/v1/token", tokReq, []string{"7", "7"})
	require.Equal(t, http.StatusBadRequest, badTok.Code)
	require.Equal(t, beforeLookups, repo.lookupCalls)

	badColorTok := doReq("/accounts/v1/token", &api.TokenRequest{
		AccountId: loginResp.GetInfo().GetAccountId(),
		Session:   loginResp.GetInfo().GetSession(),
		Color:     "qa",
	}, []string{"7"})
	require.Equal(t, http.StatusBadRequest, badColorTok.Code)
	require.Equal(t, beforeLookups, repo.lookupCalls)

	var tokResp api.TokenResponse

	for _, reqColor := range []string{"", "   ", " blue "} {
		okTok := doReq("/accounts/v1/token", &api.TokenRequest{
			AccountId: loginResp.GetInfo().GetAccountId(),
			Session:   loginResp.GetInfo().GetSession(),
			Color:     reqColor,
		}, []string{"7"})
		require.Equal(t, http.StatusOK, okTok.Code, reqColor)
		require.Equal(t, "7", okTok.Header().Get(HeaderSID), reqColor)

		require.NoError(t, protojson.Unmarshal(okTok.Body.Bytes(), &tokResp))
		reissued := decodeToken(tokResp.GetToken())
		require.Equal(t, int64(7), reissued.ServerId, reqColor)
		require.Equal(t, "blue", reissued.Color, reqColor)
		require.Equal(t, "qa", repo.account.DefaultColor, reqColor)
	}

	// Refresh also rejects wrong header before lookup and echoes SID on success.
	refReq := &api.RefreshRequest{
		AccountId: loginResp.GetInfo().GetAccountId(),
		Session:   tokResp.GetSession(),
	}
	beforeLookups = repo.lookupCalls
	badRef := doReq("/accounts/v1/refresh", refReq, []string{"2"})
	require.Equal(t, http.StatusBadRequest, badRef.Code)
	require.Equal(t, beforeLookups, repo.lookupCalls)

	okRef := doReq("/accounts/v1/refresh", refReq, []string{"7"})
	require.Equal(t, http.StatusOK, okRef.Code)
	require.Equal(t, "7", okRef.Header().Get(HeaderSID))

	// Sanity check decoded account ID matches repo UID.
	decodedUID, err := xid.DecodeID(loginResp.GetInfo().GetAccountId())
	require.NoError(t, err)
	require.Equal(t, repo.account.Id, decodedUID)

	// Apple login rejects wrong SID and wrong color before any account repo or platform call.
	beforeCreates, beforeLookups := repo.createCalls, repo.lookupCalls
	badApple := doReq("/accounts/v1/apple/login", &api.AppleLoginRequest{AppleId: "apple-1", Color: "blue"}, []string{"1"})
	require.Equal(t, http.StatusBadRequest, badApple.Code)
	require.Empty(t, badApple.Header().Get(HeaderSID))

	badAppleColor := doReq("/accounts/v1/apple/login", &api.AppleLoginRequest{AppleId: "apple-1", Color: "green"}, []string{"7"})
	require.Equal(t, http.StatusBadRequest, badAppleColor.Code)
	require.Empty(t, badAppleColor.Header().Get(HeaderSID))

	badCb := doReq("/accounts/v1/apple/login/callback", &api.AppleLoginCallbackRequest{Code: "code-1"}, []string{"1"})
	require.Equal(t, http.StatusSeeOther, badCb.Code)
	require.Equal(t, _callback+"?e=CODE_ERR_PARAM", badCb.Header().Get("Location"))
	require.Equal(t, beforeCreates, repo.createCalls)
	require.Equal(t, beforeLookups, repo.lookupCalls)
}

//nolint:paralleltest // verifies DEV mode disables Google/Facebook before color/SID validation.
func TestAccountDevModePriorityAndLocalVsBlueColorIsolation(t *testing.T) {
	prevService := profile.ServiceName()
	prevProfile := profile.Profile()
	prevColor := profile.Color()
	prevZone := profile.Zone()
	prevVersion := profile.Version()
	prevNode := profile.NodeName()

	t.Cleanup(func() {
		profile.Init(prevService, prevProfile, prevColor, prevZone, prevVersion, prevNode)
	})

	profile.Init("lares.account.interface", profile.ProfileDev, "blue", prevZone, "v0.0.1", "node-0")

	repo := &sidTrackingRepo{}
	logger := slog.New(slog.DiscardHandler)
	uc, err := biz.NewAccountUseCase(
		logger,
		domain.NewAccountDomain(logger, repo),
		domain.NewUsernameDomain(logger, repo),
		nil, nil, nil,
	)
	require.NoError(t, err)

	svc, err := NewAccountInterfaceWithScope(logger, uc, ServerID(7), AuthorizedColor("blue"))
	require.NoError(t, err)

	// DEV disabled check keeps priority over wrong color.
	_, err = svc.GoogleLogin(t.Context(), &api.GoogleLoginRequest{Token: "tok", Color: "wrong"})
	require.ErrorIs(t, err, xerrors.ErrAPIStatusIllegal)

	_, err = svc.FacebookLogin(t.Context(), &api.FacebookLoginRequest{Token: "tok", Color: "wrong"})
	require.ErrorIs(t, err, xerrors.ErrAPIStatusIllegal)

	// Non-DEV Google/Facebook reject wrong color BEFORE any platform/repo call.
	profile.Init("lares.account.interface", profile.ProfileProd, "blue", prevZone, "v0.0.1", "node-0")

	_, err = svc.GoogleLogin(t.Context(), &api.GoogleLoginRequest{Token: "tok", Color: "local"})
	require.ErrorIs(t, err, xerrors.ErrAPIParamInvalid)

	_, err = svc.FacebookLogin(t.Context(), &api.FacebookLoginRequest{Token: "tok", Color: "local"})
	require.ErrorIs(t, err, xerrors.ErrAPIParamInvalid)

	require.Zero(t, repo.createCalls)
	require.Zero(t, repo.lookupCalls)
}
