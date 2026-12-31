package biz

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/lares/app/account/internal/http/domain"
)

type usernameRepo struct {
	domain.AccountRepo
	found   bool
	readErr error
}

func (r usernameRepo) GetByUsername(context.Context, string) (*domain.Account, error) {
	if r.readErr != nil {
		return nil, r.readErr
	}

	if !r.found {
		return nil, xerrors.ErrDBRecordNotFound
	}

	return &domain.Account{}, nil
}

func TestUsernameRejectionsDoNotEchoIdentity(t *testing.T) {
	t.Parallel()

	const marker = "identity-marker"

	for _, found := range []bool{false, true} {
		uc := AccountUseCase{usernamedo: domain.NewUsernameDomain(slog.Default(), usernameRepo{found: found})}

		var err error

		if found {
			_, err = uc.CreateByUsername(t.Context(), marker, "", "")
		} else {
			_, err = uc.GetByUsernameAndPassword(t.Context(), marker, "")
		}

		if !errors.Is(err, xerrors.ErrAPIAuthFailed) || strings.Contains(err.Error(), marker) {
			t.Fatal("expected anonymous authentication refusal")
		}
	}
}

func (r usernameRepo) Create(context.Context, *domain.Account) (*domain.Account, error) {
	return nil, domain.ErrIdentityConflict
}

func TestUsernameConcurrentRegistrationRejected(t *testing.T) {
	t.Parallel()

	r := usernameRepo{}
	uc := AccountUseCase{
		usernamedo: domain.NewUsernameDomain(slog.Default(), r),
		accountdo:  domain.NewAccountDomain(slog.Default(), r),
	}

	got, err := uc.CreateByUsername(t.Context(), "subject", "", "")
	if got != nil || !errors.Is(err, xerrors.ErrAPIAuthFailed) {
		t.Fatal("a competing registration must not authorize the caller")
	}
}

func TestUsernameReadFailure(t *testing.T) {
	t.Parallel()

	r := usernameRepo{readErr: context.DeadlineExceeded}
	uc := AccountUseCase{usernamedo: domain.NewUsernameDomain(slog.Default(), r)}

	if acc, err := uc.CreateByUsername(t.Context(), "subject", "", ""); acc != nil || !errors.Is(err, r.readErr) {
		t.Fatal("registration followed a failed lookup")
	}

	if acc, err := uc.GetByUsernameAndPassword(t.Context(), "subject", ""); acc != nil || !errors.Is(err, r.readErr) {
		t.Fatal("login misclassified a failed lookup")
	}
}

func TestUsernameMissingHonorsCanceledContext(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	uc := AccountUseCase{usernamedo: domain.NewUsernameDomain(slog.Default(), usernameRepo{found: false})}
	if _, err := uc.GetByUsernameAndPassword(ctx, "missing", "secret"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from dummy hash path, got %v", err)
	}
}
