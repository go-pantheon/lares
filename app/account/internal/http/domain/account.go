package domain

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/go-pantheon/fabrica-kit/xerrors"
)

type ChannelType int32

const (
	ChannelTypeDefault ChannelType = iota
	ChannelTypeApple
	ChannelTypeGoogle
	ChannelTypeFacebook
)

type Account struct {
	Id             int64
	Zone           uint8
	IdStr          string
	Apple          string
	Google         string
	Facebook       string
	Username       string
	PasswordHash   string
	Salt           string
	RegisterIp     string
	LastLoginIp    string
	DefaultColor   string
	Channel        int32
	State          int32
	SessionVersion int64
	Device         string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

var ErrIdentityConflict = errors.New("account identity already exists")

type AccountRepo interface {
	Create(ctx context.Context, account *Account) (*Account, error)
	GetById(ctx context.Context, id int64) (*Account, error)
	GetByApple(ctx context.Context, apple string) (*Account, error)
	GetByGoogle(ctx context.Context, google string) (*Account, error)
	GetByFacebook(ctx context.Context, facebook string) (*Account, error)
	GetByUsername(ctx context.Context, name string) (*Account, error)
	UpdatePasswordHash(ctx context.Context, id int64, passwordHash string) (bool, error)
	RevokeSessions(ctx context.Context, id int64) (bool, error)
}

type AccountDomain struct {
	log  *slog.Logger
	repo AccountRepo
}

func NewAccountDomain(logger *slog.Logger, repo AccountRepo) (do *AccountDomain) {
	do = &AccountDomain{
		log:  logger.With("module", "account/http/domain/account"),
		repo: repo,
	}

	return do
}

func (do *AccountDomain) GetById(ctx context.Context, id int64) (*Account, error) {
	return do.repo.GetById(ctx, id)
}

func (do *AccountDomain) Create(ctx context.Context, acc *Account) (*Account, error) {
	return do.repo.Create(ctx, acc)
}

func (do *AccountDomain) RevokeSessions(ctx context.Context, id int64) (bool, error) {
	return do.repo.RevokeSessions(ctx, id)
}

func getOrCreatePlatform(ctx context.Context, repo AccountRepo,
	lookup func(context.Context, string) (*Account, error), id string, candidate *Account,
) (*Account, bool, error) {
	if id == "" {
		return nil, false, xerrors.ErrAPIPlatformAuthFailed
	}

	acc, err := lookup(ctx, id)
	if !errors.Is(err, xerrors.ErrDBRecordNotFound) {
		return acc, false, err
	}

	acc, err = repo.Create(ctx, candidate)
	if !errors.Is(err, ErrIdentityConflict) {
		return acc, err == nil, err
	}

	// Only an exact identity conflict confirms that a competing insert won.
	acc, err = lookup(ctx, id)
	if errors.Is(err, xerrors.ErrDBRecordNotFound) || (err == nil && acc == nil) {
		return nil, false, xerrors.APIDBFailed("account conflict unresolved")
	}

	return acc, false, err
}
