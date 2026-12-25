package domain

import (
	"context"
	"log/slog"
)

type UsernameDomain struct {
	log  *slog.Logger
	repo AccountRepo
}

func NewUsernameDomain(logger *slog.Logger, repo AccountRepo) (do *UsernameDomain) {
	do = &UsernameDomain{
		log:  logger.With("module", "account/http/domain/username"),
		repo: repo,
	}

	return do
}

func (do *UsernameDomain) GetAccountByUsername(ctx context.Context, name string) (*Account, error) {
	return do.repo.GetByUsername(ctx, name)
}

func (do *UsernameDomain) UpdatePasswordHash(ctx context.Context, id int64, password string) (bool, error) {
	return do.repo.UpdatePasswordHash(ctx, id, password)
}
