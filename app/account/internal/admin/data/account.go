package data

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"github.com/go-kratos/kratos/v3/errors"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/fabrica-util/xid"
	"github.com/go-pantheon/lares/app/account/internal/admin/biz"
	"github.com/go-pantheon/lares/app/account/internal/data"
)

const (
	minQaAccountId = 1
	maxQaAccountId = 1000

	accountSelect  = "SELECT account_id, username, apple, google, register_ip, last_login_ip, channel, state, created_at, updated_at FROM accounts"
	accountByIDSQL = accountSelect + " WHERE account_id = $1"
)

type Account struct {
	Id          int64
	Name        string
	Apple       string
	Google      string
	RegisterIp  string
	LastLoginIp string
	Channel     int32
	State       int32
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

func accountPo2bo(in *Account) (out *biz.Account, err error) {
	out = &biz.Account{
		Id:          in.Id,
		Name:        in.Name,
		AppleId:     in.Apple,
		GoogleId:    in.Google,
		RegisterIp:  in.RegisterIp,
		LastLoginIp: in.LastLoginIp,
		Channel:     in.Channel,
		CreatedAt:   in.CreatedAt,
		UpdatedAt:   in.UpdatedAt,
	}

	if out.IdStr, err = xid.EncodeID(out.Id); err != nil {
		return nil, xerrors.APICodecFailed("encode id=%d", out.Id)
	}

	return out, nil
}

var _ biz.AccountRepo = (*accountData)(nil)

type accountData struct {
	data *data.Data
	log  *slog.Logger
}

func NewAccountData(data *data.Data, logger *slog.Logger) biz.AccountRepo {
	return &accountData{
		data: data,
		log:  logger.With("module", "account/admin/data/account"),
	}
}

func (po *Account) scanTargets() []any {
	return []any{
		&po.Id, &po.Name, &po.Apple, &po.Google, &po.RegisterIp, &po.LastLoginIp,
		&po.Channel, &po.State, &po.CreatedAt, &po.UpdatedAt,
	}
}

func (d *accountData) GetById(ctx context.Context, id int64) (*biz.Account, error) {
	var po Account

	row := d.data.Pdb.QueryRowContext(ctx, accountByIDSQL, id)
	if err := row.Scan(po.scanTargets()...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, xerrors.APINotFound("id=%d", id)
		}

		return nil, xerrors.APIDBFailed("id=%d", id).WithCause(err)
	}

	return accountPo2bo(&po)
}

func (d *accountData) GetList(ctx context.Context, index, size int64, cond *biz.Account) ([]*biz.Account, error) {
	query, args := accountListSQL(index, size, cond)

	rows, err := d.data.Pdb.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, xerrors.APIDBFailed("cond=%+v", cond).WithCause(err)
	}

	defer rows.Close()

	var bos []*biz.Account

	for rows.Next() {
		po := &Account{}
		if err := rows.Scan(po.scanTargets()...); err != nil {
			return nil, xerrors.APIDBFailed("cond=%+v", cond).WithCause(err)
		}

		bo, err := accountPo2bo(po)
		if err != nil {
			return nil, err
		}

		bos = append(bos, bo)
	}

	if err := rows.Err(); err != nil {
		return nil, xerrors.APIDBFailed("cond=%+v", cond).WithCause(err)
	}

	return bos, nil
}

func (d *accountData) Count(ctx context.Context, cond *biz.Account) (count int64, err error) {
	query, args := accountCountSQL(cond)

	row := d.data.Pdb.QueryRowContext(ctx, query, args...)
	if err := row.Scan(&count); err != nil {
		return 0, xerrors.APIDBFailed("cond=%+v", cond).WithCause(err)
	}

	return count, nil
}

func accountListSQL(index, size int64, cond *biz.Account) (string, []any) {
	where, args := accountWhere(cond)
	page := fmt.Sprintf(" ORDER BY account_id LIMIT $%d OFFSET $%d", len(args)+1, len(args)+2)

	return accountSelect + where + page, append(args, size, index)
}

func accountCountSQL(cond *biz.Account) (string, []any) {
	where, args := accountWhere(cond)

	return "SELECT COUNT(*) FROM accounts" + where, args
}

func accountWhere(cond *biz.Account) (string, []any) {
	where := " WHERE (account_id < $1 OR account_id > $2)"
	args := []any{minQaAccountId, maxQaAccountId}

	if cond == nil {
		return where, args
	}

	if cond.AppleId != "" {
		args = append(args, cond.AppleId)
		where += fmt.Sprintf(" AND apple = $%d", len(args))
	}

	if cond.GoogleId != "" {
		args = append(args, cond.GoogleId)
		where += fmt.Sprintf(" AND google = $%d", len(args))
	}

	if cond.Name != "" {
		args = append(args, cond.Name)
		where += fmt.Sprintf(" AND username LIKE $%d", len(args))
	}

	return where, args
}
