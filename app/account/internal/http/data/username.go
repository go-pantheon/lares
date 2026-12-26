package data

import (
	"context"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/lares/app/account/internal/http/domain"
)

func (d *accountData) GetByUsername(ctx context.Context, id string) (*domain.Account, error) {
	return d.lookup(ctx, selectAccount+"username = $1", id)
}

func (d *accountData) UpdatePasswordHash(ctx context.Context, uid int64, passwordHash string) (bool, error) {
	id, err := d.accountID(uid)
	if err != nil {
		return false, err
	}

	const update = "UPDATE public.accounts SET password = $3, updated_at = CURRENT_TIMESTAMP WHERE account_id = $1 AND zone = $2"

	result, err := d.db.ExecContext(ctx, update, id, d.zone, passwordHash)
	if err != nil {
		return false, xerrors.APIDBFailed("account update failed")
	}

	rows, err := result.RowsAffected()
	if err != nil || rows < 0 || rows > 1 {
		return false, xerrors.APIDBFailed("unexpected account update result")
	}

	if rows == 0 {
		return false, xerrors.ErrDBRecordNotFound
	}

	return true, nil
}
