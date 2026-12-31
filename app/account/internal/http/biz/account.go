package biz

import (
	"context"
	"log/slog"

	"github.com/go-pantheon/lares/app/account/internal/http/domain"
)

type AccountUseCase struct {
	log *slog.Logger

	accountdo  *domain.AccountDomain
	usernamedo *domain.UsernameDomain
	googledo   *domain.GoogleDomain
	appledo    *domain.AppleDomain
	facebookdo *domain.FacebookDomain
}

func NewAccountUseCase(logger *slog.Logger, acc *domain.AccountDomain,
	name *domain.UsernameDomain,
	gg *domain.GoogleDomain,
	ap *domain.AppleDomain,
	fb *domain.FacebookDomain,
) (uc *AccountUseCase, err error) {
	uc = &AccountUseCase{
		log:        logger.With("module", "account/http/biz/account"),
		accountdo:  acc,
		usernamedo: name,
		googledo:   gg,
		appledo:    ap,
		facebookdo: fb,
	}

	return uc, nil
}

func (uc *AccountUseCase) GetById(ctx context.Context, id int64) (*domain.Account, error) {
	return uc.accountdo.GetById(ctx, id)
}

func (uc *AccountUseCase) RevokeSessions(ctx context.Context, id int64) (bool, error) {
	return uc.accountdo.RevokeSessions(ctx, id)
}
