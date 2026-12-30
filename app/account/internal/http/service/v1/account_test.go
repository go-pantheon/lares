package v1

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/fabrica-util/security/aes"
	"github.com/go-pantheon/fabrica-util/xid"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	"github.com/go-pantheon/lares/app/account/internal/http/biz"
	"github.com/go-pantheon/lares/app/account/internal/http/domain"
	"github.com/go-pantheon/lares/app/account/internal/pkg/security"
	api "github.com/go-pantheon/lares/gen/api/server/account/interface/account/v1"
	gate "github.com/go-pantheon/lares/gen/api/server/gate/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type sessionRepo struct {
	domain.AccountRepo
	account *domain.Account
	err     error
	ids     []int64
}

func (r *sessionRepo) GetById(_ context.Context, uid int64) (*domain.Account, error) {
	r.ids = append(r.ids, uid)
	return r.account, r.err
}

func sessionService(t *testing.T, repo *sessionRepo) (*AccountInterface, *aes.Cipher) {
	t.Helper()

	return sessionServiceWithScope(t, repo, ServerID(DefaultSID), AuthorizedColor(profile.ColorLocal))
}

func sessionServiceWithScope(t *testing.T, repo *sessionRepo, sid ServerID, color AuthorizedColor) (*AccountInterface, *aes.Cipher) {
	t.Helper()

	cfg := &conf.Secret{TokenKey: strings.Repeat("T", 32), SessionKey: strings.Repeat("S", 32), PlatformKey: strings.Repeat("P", 32)}
	require.NoError(t, security.Init(cfg))

	cipher, err := aes.NewAESCipher([]byte(cfg.TokenKey))
	require.NoError(t, err)

	logger := slog.Default()
	ac, err := biz.NewAccountUseCase(logger, domain.NewAccountDomain(logger, repo), domain.NewUsernameDomain(logger, repo), nil, nil, nil)
	require.NoError(t, err)

	svc, err := NewAccountInterfaceWithScope(logger, ac, sid, color)
	require.NoError(t, err)

	return svc, cipher
}

func (r *sessionRepo) GetByUsername(_ context.Context, name string) (*domain.Account, error) {
	if r.account == nil || r.account.Username != name {
		return nil, xerrors.ErrDBRecordNotFound
	}

	return r.account, nil
}

func (r *sessionRepo) Create(_ context.Context, account *domain.Account) (*domain.Account, error) {
	zone := uint8(profile.Zone())

	uid, err := xid.BuildUID(1001, zone)
	if err != nil {
		return nil, err
	}

	account.Id, account.Zone = uid, zone
	r.account = account

	return account, nil
}

func TestUsernameRegistrationFlag(t *testing.T) {
	t.Parallel()

	svc, _ := sessionService(t, new(sessionRepo))
	req := &api.UsernameRegisterRequest{Username: "synthetic", Password: strings.Repeat("x", 10)}

	registered, err := svc.UsernameRegister(t.Context(), req)
	require.NoError(t, err)
	require.True(t, registered.GetInfo().GetRegister())
	require.NotEmpty(t, registered.GetInfo().GetAccountId())

	duplicate, err := svc.UsernameRegister(t.Context(), req)
	require.ErrorIs(t, err, xerrors.ErrAPIAuthFailed)
	require.True(t, duplicate == nil)

	login, err := svc.UsernameLogin(t.Context(), &api.UsernameLoginRequest{Username: req.Username, Password: req.Password})
	require.NoError(t, err)
	require.False(t, login.GetInfo().GetRegister())
	require.Equal(t, registered.Info.AccountId, login.GetInfo().GetAccountId())
}

func TestAccountSessionExchange(t *testing.T) {
	t.Parallel()

	repo := new(sessionRepo)
	localSvc, _ := sessionServiceWithScope(t, repo, ServerID(DefaultSID), AuthorizedColor(profile.ColorLocal))
	svc, cipher := sessionServiceWithScope(t, repo, ServerID(DefaultSID), AuthorizedColor("blue"))
	ctx := t.Context()
	zone := uint8(profile.Zone())

	for _, id := range []int64{1001, xid.MaxGameID} {
		uid, err := xid.BuildUID(id, zone)
		require.NoError(t, err)

		repo.account = &domain.Account{Id: uid, Zone: zone, DefaultColor: "default"}
		login, err := svc.genLoginInfo(ctx, repo.account, false, "")
		require.NoError(t, err)

		decoded, err := xid.DecodeID(login.AccountId)
		require.NoError(t, err)
		require.Equal(t, uid, decoded)

		// On a "local" deployment, requesting " blue " on a legacy "default" account
		// must fail before any repository lookup.
		repo.ids = nil
		rejected, err := localSvc.Token(ctx, &api.TokenRequest{AccountId: login.AccountId, Session: login.Session, Color: " blue "})
		require.ErrorIs(t, err, xerrors.ErrAPIParamInvalid)
		require.Nil(t, rejected)
		require.Empty(t, repo.ids)

		start := time.Now()
		refreshed, err := svc.Refresh(ctx, &api.RefreshRequest{AccountId: login.AccountId, Session: login.Session})
		require.NoError(t, err)

		issued, err := svc.Token(ctx, &api.TokenRequest{AccountId: login.AccountId, Session: refreshed.Session, Color: " blue "})
		require.NoError(t, err)
		require.Equal(t, "default", repo.account.DefaultColor)

		for _, ss := range []struct {
			value   string
			timeout int64
		}{{refreshed.Session, refreshed.SessionTimeout}, {issued.Session, issued.SessionTimeout}} {
			session, err := unmarshalSession(ss.value)
			require.NoError(t, err)
			require.Equal(t, uid, session.AccountId)
			require.Equal(t, ss.timeout, session.Timeout)
			require.GreaterOrEqual(t, ss.timeout, start.Add(SessionExpiredDuration).Unix())
			require.LessOrEqual(t, ss.timeout, time.Now().Add(SessionExpiredDuration).Unix())
		}

		encrypted, err := base64.URLEncoding.DecodeString(issued.Token)
		require.NoError(t, err)

		data, err := cipher.Decrypt(encrypted)
		require.NoError(t, err)

		token := new(gate.AuthToken)
		require.NoError(t, proto.Unmarshal(data, token))
		require.Equal(t, uid, token.AccountId)
		require.Equal(t, DefaultSID, token.ServerId)
		require.Equal(t, int32(zone), token.Location)
		require.Equal(t, "blue", token.Color)
		require.Equal(t, gate.OnlineStatus_ONLINE_STATUS_GATE, token.Status)
		require.Equal(t, issued.TokenTimeout, token.Timeout)
		require.GreaterOrEqual(t, token.Timeout, start.Add(TokenExpiredDuration).Unix())
		require.LessOrEqual(t, token.Timeout, time.Now().Add(TokenExpiredDuration).Unix())
		require.Equal(t, []int64{uid, uid}, repo.ids)

		repo.ids = nil
	}
}

func TestAccountSessionRejected(t *testing.T) {
	t.Parallel()

	repo := new(sessionRepo)
	svc, _ := sessionService(t, repo)
	zone := uint8(profile.Zone())
	uid, err := xid.BuildUID(1001, zone)
	require.NoError(t, err)

	other, err := xid.BuildUID(1002, zone)
	require.NoError(t, err)

	foreign, err := xid.BuildUID(1001, zone^1)
	require.NoError(t, err)

	now := time.Now().Unix()

	const marker = "synthetic-session-marker"

	for _, tc := range []struct {
		name               string
		id, owner, timeout int64
		account            *domain.Account
		failure, want      error
	}{
		{"expired", uid, uid, now - 1, nil, nil, xerrors.ErrAPISessionTimeout},
		{"cross account", uid, other, now + 60, nil, nil, xerrors.ErrAPISessionIllegal},
		{"wrong zone", foreign, foreign, now + 60, nil, nil, xerrors.ErrAPIParamInvalid},
		{"reserved bits", uid + 1, uid + 1, now + 60, nil, nil, xerrors.ErrAPIParamInvalid},
		{"no primary key", 0, 0, now + 60, nil, nil, xerrors.ErrAPIParamInvalid},
		{"lookup mismatch", uid, uid, now + 60, &domain.Account{Id: other, Zone: zone}, nil, xerrors.ErrAPISessionIllegal},
		{"row zone mismatch", uid, uid, now + 60, &domain.Account{Id: uid, Zone: zone ^ 1}, nil, xerrors.ErrAPISessionIllegal},
		{"missing", uid, uid, now + 60, nil, xerrors.ErrDBRecordNotFound, xerrors.ErrAPINotFound},
		{"lookup failed", uid, uid, now + 60, nil, xerrors.APIDBFailed(marker).WithCause(errors.New(marker)), xerrors.ErrAPIDBFailed},
	} {
		id, err := xid.EncodeID(tc.id)
		require.NoError(t, err)

		raw, err := proto.Marshal(&api.Session{AccountId: tc.owner, Timeout: tc.timeout, Key: "test-key"})
		require.NoError(t, err)

		ss, err := security.EncryptSession(raw)
		require.NoError(t, err)

		repo.account, repo.err = tc.account, tc.failure

		if tc.account == nil && tc.failure == nil {
			repo.err = errors.New("unexpected lookup")
		}

		for _, op := range []string{"refresh", "token"} {
			repo.ids = nil

			var returned bool

			if op == "refresh" {
				var reply *api.RefreshResponse

				reply, err = svc.Refresh(t.Context(), &api.RefreshRequest{AccountId: id, Session: ss})
				returned = reply != nil
			} else {
				var reply *api.TokenResponse

				reply, err = svc.Token(t.Context(), &api.TokenRequest{AccountId: id, Session: ss})
				returned = reply != nil
			}

			if returned || !errors.Is(err, tc.want) {
				t.Errorf("%s %s: wrong rejection or issued credentials", op, tc.name)
			}

			if err != nil && (strings.Contains(err.Error(), ss) || strings.Contains(err.Error(), marker)) {
				t.Errorf("%s %s: sensitive error", op, tc.name)
			}

			if tc.account == nil && tc.failure == nil {
				if len(repo.ids) > 0 {
					t.Errorf("%s %s: unexpected lookup", op, tc.name)
				}
			} else {
				require.Equal(t, []int64{uid}, repo.ids, tc.name)
			}
		}
	}
}
