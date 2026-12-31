package v1

import (
	"context"
	"errors"
	"log/slog"
	"time"

	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/fabrica-util/xid"
	"github.com/go-pantheon/lares/app/account/internal/http/biz"
	"github.com/go-pantheon/lares/app/account/internal/http/domain"
	v1 "github.com/go-pantheon/lares/gen/api/server/account/interface/account/v1"
)

const (
	RandLength             = 8
	TokenExpiredDuration   = time.Minute * 10
	SessionExpiredDuration = time.Hour * 24 * 15
)

type AccountInterface struct {
	v1.UnimplementedAccountInterfaceServer

	log   *slog.Logger
	ac    *biz.AccountUseCase
	sid   int64
	color string
}

func NewAccountInterface(logger *slog.Logger, ac *biz.AccountUseCase) *AccountInterface {
	return &AccountInterface{
		log:   logger.With("module", "account/interface/account/v1"),
		ac:    ac,
		sid:   DefaultSID,
		color: defaultAuthorizedColor(),
	}
}

func NewAccountInterfaceWithScope(logger *slog.Logger, ac *biz.AccountUseCase, sid ServerID, color AuthorizedColor) (*AccountInterface, error) {
	if sid <= 0 {
		return nil, ErrInvalidSID
	}

	if !ValidAuthorizedColor(string(color)) {
		return nil, ErrInvalidColor
	}

	return &AccountInterface{
		log:   logger.With("module", "account/interface/account/v1"),
		ac:    ac,
		sid:   int64(sid),
		color: string(color),
	}, nil
}

func (s *AccountInterface) DevPing(ctx context.Context, req *v1.DevPingRequest) (*v1.DevPingResponse, error) {
	return &v1.DevPingResponse{
		Message: req.Message,
		Time:    time.Now().Format(time.RFC3339),
	}, nil
}

func validUID(uid int64) bool {
	id, zone := xid.SplitUID(uid)
	rebuilt, err := xid.BuildUID(id, zone)

	return id > 0 && uint32(zone) == profile.Zone() && err == nil && rebuilt == uid
}

func (s *AccountInterface) sessionAccount(ctx context.Context, encodedID, session string) (*domain.Account, error) {
	uid, err := xid.DecodeID(encodedID)
	if err != nil || !validUID(uid) {
		return nil, xerrors.APIParamInvalid("invalid account id")
	}

	canonical, err := xid.EncodeID(uid)
	if err != nil || canonical != encodedID {
		return nil, xerrors.APIParamInvalid("invalid account id")
	}

	if session == "" {
		return nil, xerrors.APIParamInvalid("session is empty")
	}

	ss, err := unmarshalSession(session)
	if err != nil {
		return nil, xerrors.APIParamInvalid("invalid session")
	}

	if time.Now().Unix() > ss.Timeout {
		return nil, xerrors.APISessionTimeout("session timeout")
	}

	if ss.AccountId != uid {
		return nil, xerrors.APISessionIllegal("session account mismatch")
	}

	account, err := s.ac.GetById(ctx, uid)
	if err != nil {
		return nil, accountError(err)
	}

	if account == nil || account.Id != uid || uint32(account.Zone) != profile.Zone() {
		return nil, xerrors.APISessionIllegal("session account mismatch")
	}

	if account.State != 0 {
		return nil, xerrors.APISessionIllegal("account disabled")
	}

	if ss.SessionVersion != account.SessionVersion {
		return nil, xerrors.APISessionIllegal("session revoked")
	}

	return account, nil
}

func (s *AccountInterface) Refresh(ctx context.Context, req *v1.RefreshRequest) (*v1.RefreshResponse, error) {
	if err := s.validateRequestSID(ctx); err != nil {
		return nil, err
	}

	account, err := s.sessionAccount(ctx, req.GetAccountId(), req.GetSession())
	if err != nil {
		return nil, err
	}

	session, sessionTimeout, err := genSession(account)
	if err != nil {
		return nil, accountError(err)
	}

	s.echoResponseSID(ctx)

	return &v1.RefreshResponse{
		Session:        session,
		SessionTimeout: sessionTimeout,
	}, nil
}

func (s *AccountInterface) Token(ctx context.Context, req *v1.TokenRequest) (*v1.TokenResponse, error) {
	if err := s.validateRequestScope(ctx, req.GetColor()); err != nil {
		return nil, err
	}

	account, err := s.sessionAccount(ctx, req.GetAccountId(), req.GetSession())
	if err != nil {
		return nil, err
	}

	token, tokenTimeout, err := s.genToken(account)
	if err != nil {
		return nil, accountError(err)
	}

	session, sessionTimeout, err := genSession(account)
	if err != nil {
		return nil, accountError(err)
	}

	s.echoResponseSID(ctx)

	return &v1.TokenResponse{
		Token:          token,
		Session:        session,
		TokenTimeout:   tokenTimeout,
		SessionTimeout: sessionTimeout,
	}, nil
}

// Keep public error categories without forwarding provider metadata, input
// values, or underlying causes to the HTTP encoder and tracing middleware.
func accountError(err error) error {
	for _, public := range []*kerrors.Error{
		xerrors.ErrAPIAuthFailed, xerrors.ErrAPIPlatformAuthFailed, xerrors.ErrAPIStatusIllegal,
		xerrors.ErrAPIParamInvalid, xerrors.ErrAPINotFound, xerrors.ErrAPIAlreadyExists,
		xerrors.ErrAPIDBFailed, xerrors.ErrAPICodecFailed,
	} {
		if errors.Is(err, public) {
			return kerrors.New(int(public.Code), public.Reason, "account request failed")
		}
	}

	if errors.Is(err, xerrors.ErrDBRecordNotFound) {
		return xerrors.APINotFound("account not found")
	}

	return kerrors.InternalServer(kerrors.UnknownReason, "account request failed")
}
