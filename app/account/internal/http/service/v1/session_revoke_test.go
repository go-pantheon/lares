package v1

import (
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-util/xid"
	"github.com/go-pantheon/lares/app/account/internal/http/domain"
	"github.com/go-pantheon/lares/app/account/internal/pkg/security"
	api "github.com/go-pantheon/lares/gen/api/server/account/interface/account/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestSessionRevocationLegacyCompatAndDisabledState(t *testing.T) {
	t.Parallel()

	zone := uint8(profile.Zone())
	uid, err := xid.BuildUID(2002, zone)
	require.NoError(t, err)

	encodedUID, err := xid.EncodeID(uid)
	require.NoError(t, err)

	acc := &domain.Account{Id: uid, Zone: zone, SessionVersion: 0, State: 0}
	repo := &sessionRepo{account: acc}
	svc, _ := sessionService(t, repo)

	// 1. Legacy protobuf v1.Session remains accepted while SessionVersion == 0.
	legacyRaw, err := proto.Marshal(&api.Session{
		AccountId: uid,
		Timeout:   time.Now().Add(time.Hour).Unix(),
		Key:       "legacy01",
	})
	require.NoError(t, err)

	legacySession, err := security.EncryptSession(legacyRaw)
	require.NoError(t, err)

	_, err = svc.Refresh(t.Context(), &api.RefreshRequest{AccountId: encodedUID, Session: legacySession})
	require.NoError(t, err)

	// 2. New PSV2 session works before revocation.
	v2Session, _, err := genSession(acc)
	require.NoError(t, err)

	_, err = svc.Token(t.Context(), &api.TokenRequest{AccountId: encodedUID, Session: v2Session})
	require.NoError(t, err)

	// 3. After server increments SessionVersion, both legacy and old v2 sessions are rejected.
	acc.SessionVersion = 1

	_, err = svc.Refresh(t.Context(), &api.RefreshRequest{AccountId: encodedUID, Session: legacySession})
	require.Error(t, err)

	_, err = svc.Token(t.Context(), &api.TokenRequest{AccountId: encodedUID, Session: v2Session})
	require.Error(t, err)

	// 4. Fresh session issued at SessionVersion=1 succeeds.
	reissued, _, err := genSession(acc)
	require.NoError(t, err)

	_, err = svc.Refresh(t.Context(), &api.RefreshRequest{AccountId: encodedUID, Session: reissued})
	require.NoError(t, err)

	// 5. Disabled account (State != 0) is rejected even with matching SessionVersion.
	acc.State = 1

	_, err = svc.Token(t.Context(), &api.TokenRequest{AccountId: encodedUID, Session: reissued})
	require.Error(t, err)
}
