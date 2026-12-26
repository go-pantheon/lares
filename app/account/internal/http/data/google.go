package data

import (
	"context"

	"github.com/go-pantheon/lares/app/account/internal/http/domain"
)

func (d *accountData) GetByGoogle(ctx context.Context, id string) (*domain.Account, error) {
	return d.lookup(ctx, selectAccount+"google = $1", id)
}
