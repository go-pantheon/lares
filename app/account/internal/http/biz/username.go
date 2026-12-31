package biz

import (
	"context"
	"errors"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/lares/app/account/internal/http/domain"
	"github.com/go-pantheon/lares/app/account/internal/pkg/security"
)

func (uc *AccountUseCase) CreateByUsername(ctx context.Context, username, pwd, ip string) (*domain.Account, error) {
	_, err := uc.usernamedo.GetAccountByUsername(ctx, username)
	if err == nil {
		return nil, xerrors.ErrAPIAuthFailed
	}

	if !errors.Is(err, xerrors.ErrDBRecordNotFound) {
		return nil, err
	}

	hashPwd, err := security.HashPasswordContext(ctx, pwd)
	if err != nil {
		return nil, err
	}

	acc, err := uc.accountdo.Create(ctx, &domain.Account{
		Username:     username,
		PasswordHash: hashPwd,
		RegisterIp:   ip,
		LastLoginIp:  ip,
	})
	if errors.Is(err, domain.ErrIdentityConflict) {
		return nil, xerrors.ErrAPIAuthFailed
	}

	return acc, err
}

// Precomputed syntactically valid Argon2id hash (16 zero-byte salt, 32 zero-byte digest)
// matching DefaultArgon2Params to equalize timing when a username does not exist.
const dummyPasswordHash = "$argon2id$v=19$m=19456,t=2,p=1$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" //nolint:gosec // synthetic dummy hash for timing equalization

func (uc *AccountUseCase) GetByUsernameAndPassword(ctx context.Context, name, pwd string) (*domain.Account, error) {
	po, err := uc.usernamedo.GetAccountByUsername(ctx, name)
	if err != nil {
		if errors.Is(err, xerrors.ErrDBRecordNotFound) {
			if _, hashErr := security.VerifyPasswordContext(ctx, pwd, dummyPasswordHash); errors.Is(hashErr, context.Canceled) || errors.Is(hashErr, context.DeadlineExceeded) {
				return nil, hashErr
			}

			return nil, xerrors.ErrAPIAuthFailed
		}

		return nil, err
	}

	valid, err := security.VerifyPasswordContext(ctx, pwd, po.PasswordHash)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}

		return nil, xerrors.ErrAPIAuthFailed
	}

	if !valid {
		return nil, xerrors.ErrAPIAuthFailed
	}

	return po, nil
}
