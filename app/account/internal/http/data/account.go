package data

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/go-pantheon/fabrica-util/xid"
	"github.com/go-pantheon/lares/app/account/internal/data"
	"github.com/go-pantheon/lares/app/account/internal/http/domain"
)

const (
	accountFields  = "zone, device, apple, google, facebook, username, password, register_ip, last_login_ip, default_color, channel, state"
	accountColumns = "account_id, " + accountFields + ", created_at, updated_at"
	selectAccount  = "SELECT " + accountColumns + " FROM public.accounts WHERE zone = $2 AND "
	insertAccount  = "INSERT INTO public.accounts (" + accountFields + ") VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12) ON CONFLICT "
	returnAccount  = " DO NOTHING RETURNING " + accountColumns
)

type accountData struct {
	db   *pg.DB
	zone uint8
}

func NewAccountData(store *data.Data, _ *slog.Logger) (domain.AccountRepo, error) {
	zone, err := accountZone(profile.Zone())
	if err != nil {
		return nil, err
	}

	d := &accountData{db: store.Pdb, zone: zone}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := d.ensureAccounts(ctx, store.Database, os.Getenv("LARES_INIT_ACCOUNTS")); err != nil {
		return nil, err
	}

	return d, nil
}

func (d *accountData) scanAccount(row interface{ Scan(...any) error }, noRows error) (*domain.Account, error) {
	var (
		id int64
		a  domain.Account
	)

	err := row.Scan(&id, &a.Zone, &a.Device, &a.Apple, &a.Google, &a.Facebook, &a.Username,
		&a.PasswordHash, &a.RegisterIp, &a.LastLoginIp, &a.DefaultColor, &a.Channel, &a.State,
		&a.CreatedAt, &a.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, noRows
	}

	if err != nil {
		return nil, xerrors.APIDBFailed("account query failed")
	}

	if a.Zone != d.zone || id <= 0 || id > xid.MaxGameID {
		return nil, xerrors.APIDBFailed("invalid account key")
	}

	a.Id, err = xid.BuildUID(id, a.Zone)
	if err != nil {
		return nil, xerrors.APIDBFailed("invalid account uid")
	}

	return &a, nil
}

func (d *accountData) accountID(uid int64) (int64, error) {
	id, zone := xid.SplitUID(uid)
	if id <= 0 || id > xid.MaxGameID || zone != d.zone {
		return 0, xerrors.ErrAPIParamInvalid
	}

	canonical, err := xid.BuildUID(id, zone)
	if err != nil || canonical != uid {
		return 0, xerrors.ErrAPIParamInvalid
	}

	return id, nil
}

func (d *accountData) GetById(ctx context.Context, uid int64) (*domain.Account, error) {
	id, err := d.accountID(uid)
	if err != nil {
		return nil, err
	}

	row := d.db.QueryRowContext(ctx, selectAccount+"account_id = $1", id, d.zone)

	return d.scanAccount(row, xerrors.ErrDBRecordNotFound)
}

func (d *accountData) lookup(ctx context.Context, query, key string) (*domain.Account, error) {
	if key == "" {
		return nil, xerrors.ErrAPIParamInvalid
	}

	return d.scanAccount(d.db.QueryRowContext(ctx, query, key, d.zone), xerrors.ErrDBRecordNotFound)
}

// Target only the supplied identity. Other constraints must still fail the insert.
func (d *accountData) accountInsert(a *domain.Account) (string, error) {
	if a == nil || a.Id != 0 || (a.Zone != 0 && a.Zone != d.zone) {
		return "", xerrors.ErrAPIParamInvalid
	}

	var query string

	for _, identity := range [...]struct{ value, sql string }{
		{a.Username, insertAccount + "(username) WHERE username <> ''" + returnAccount},
		{a.Apple, insertAccount + "(apple) WHERE apple <> ''" + returnAccount},
		{a.Google, insertAccount + "(google) WHERE google <> ''" + returnAccount},
		{a.Facebook, insertAccount + "(facebook) WHERE facebook <> ''" + returnAccount},
	} {
		if identity.value == "" {
			continue
		}

		if query != "" {
			return "", xerrors.ErrAPIParamInvalid
		}

		query = identity.sql
	}

	if query == "" {
		return "", xerrors.ErrAPIParamInvalid
	}

	return query, nil
}

func (d *accountData) Create(ctx context.Context, a *domain.Account) (*domain.Account, error) {
	query, err := d.accountInsert(a)
	if err != nil {
		return nil, err
	}

	row := d.db.QueryRowContext(ctx, query, d.zone, a.Device, a.Apple, a.Google, a.Facebook, a.Username,
		a.PasswordHash, a.RegisterIp, a.LastLoginIp, a.DefaultColor, a.Channel, a.State)

	return d.scanAccount(row, domain.ErrIdentityConflict)
}
