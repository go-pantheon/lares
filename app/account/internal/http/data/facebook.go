package data

import (
	"context"

	"github.com/go-pantheon/lares/app/account/internal/http/domain"
)

func (d *accountData) GetByFacebook(ctx context.Context, id string) (*domain.Account, error) {
	return d.lookup(ctx, selectAccount+"facebook = $1", id)
}
