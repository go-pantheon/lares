package v1

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/fabrica-util/xid"
	"github.com/go-pantheon/fabrica-util/xrand"
	"github.com/go-pantheon/lares/app/account/internal/http/domain"
	"github.com/go-pantheon/lares/app/account/internal/pkg/security"
	v1 "github.com/go-pantheon/lares/gen/api/server/account/interface/account/v1"
	gatev1 "github.com/go-pantheon/lares/gen/api/server/gate/intra/v1"
	"github.com/pkg/errors"
	"google.golang.org/protobuf/proto"
)

func (s *AccountInterface) genLoginInfo(ctx context.Context, account *domain.Account, isRegister bool, state string) (info *v1.LoginInfo, err error) {
	if account == nil || !validUID(account.Id) || uint32(account.Zone) != profile.Zone() {
		return nil, xerrors.APIDBFailed("invalid account identity")
	}

	info = &v1.LoginInfo{
		Register: isRegister,
		State:    state,
	}

	if info.AccountId, err = xid.EncodeID(account.Id); err != nil {
		return nil, accountError(err)
	}

	if info.Session, info.SessionTimeout, err = genSession(account); err != nil {
		return nil, accountError(err)
	}

	if info.Token, info.TokenTimeout, err = s.genToken(account); err != nil {
		return nil, accountError(err)
	}

	s.echoResponseSID(ctx)

	return
}

func (s *AccountInterface) genToken(account *domain.Account) (token string, expiredTime int64, err error) {
	if s.sid <= 0 || !ValidAuthorizedColor(s.color) {
		return "", 0, xerrors.APIDBFailed("invalid auth domain")
	}

	rand, err := xrand.RandAlphaNumString(RandLength)
	if err != nil {
		return "", 0, errors.Wrapf(err, "rand string failed")
	}

	expiredTime = time.Now().Add(TokenExpiredDuration).Unix()

	auth := &gatev1.AuthToken{
		AccountId: account.Id,
		Timeout:   expiredTime,
		Rand:      rand,
		ServerId:  s.sid,
		Location:  int32(profile.Zone()),
		Color:     s.color,
		Status:    gatev1.OnlineStatus_ONLINE_STATUS_GATE,
	}

	bytes, err := proto.Marshal(auth)
	if err != nil {
		return "", 0, errors.Wrapf(err, "token encode failed")
	}

	token, err = security.EncryptToken(bytes)
	if err != nil {
		return "", 0, errors.Wrapf(err, "token encrypt failed")
	}

	return token, expiredTime, nil
}

var sessionV2Prefix = []byte("PSV2:")

type sessionToken struct {
	AccountId      int64  `json:"account_id"`
	Timeout        int64  `json:"timeout"`
	Key            string `json:"key"`
	SessionVersion int64  `json:"session_version"`
}

func genSession(account *domain.Account) (session string, expiredTime int64, err error) {
	rand, err := xrand.RandAlphaNumString(RandLength)
	if err != nil {
		return "", 0, errors.Wrapf(err, "rand string failed")
	}

	expiredTime = time.Now().Add(SessionExpiredDuration).Unix()

	p := &sessionToken{
		AccountId:      account.Id,
		Timeout:        expiredTime,
		Key:            rand,
		SessionVersion: account.SessionVersion,
	}

	payload, err := json.Marshal(p)
	if err != nil {
		return "", 0, errors.Wrapf(err, "session encode failed")
	}

	raw := make([]byte, len(sessionV2Prefix)+len(payload))
	copy(raw, sessionV2Prefix)
	copy(raw[len(sessionV2Prefix):], payload)

	session, err = security.EncryptSession(raw)
	if err != nil {
		return "", 0, errors.Wrapf(err, "session encrypt failed")
	}

	return session, expiredTime, nil
}

func unmarshalSession(secret string) (session *sessionToken, err error) {
	org, err := security.DecryptSession(secret)
	if err != nil {
		return nil, errors.Wrapf(err, "session decrypt failed")
	}

	if bytes.HasPrefix(org, sessionV2Prefix) {
		session = &sessionToken{}
		if err = json.Unmarshal(org[len(sessionV2Prefix):], session); err != nil {
			return nil, errors.Wrapf(err, "session decode failed")
		}

		return session, nil
	}

	// Backward compatibility with unexpired legacy protobuf v1.Session tokens (SessionVersion == 0).
	legacy := &v1.Session{}
	if err = proto.Unmarshal(org, legacy); err != nil {
		return nil, errors.Wrapf(err, "session decode failed")
	}

	return &sessionToken{
		AccountId:      legacy.AccountId,
		Timeout:        legacy.Timeout,
		Key:            legacy.Key,
		SessionVersion: 0,
	}, nil
}
