package main

import (
	"context"
	"sync"
	"time"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/lares/app/account/internal/http/domain"
)

type memoryRepo struct {
	mu           sync.Mutex
	uid          int64
	zone         uint8
	defaultColor string
	byUID        map[int64]*domain.Account
	byUsername   map[string]*domain.Account
	creates      int
	lookups      int
}

func newMemoryRepo(uid int64, zone uint8, defaultColor string) *memoryRepo {
	return &memoryRepo{
		uid:          uid,
		zone:         zone,
		defaultColor: defaultColor,
		byUID:        make(map[int64]*domain.Account),
		byUsername:   make(map[string]*domain.Account),
	}
}

func (r *memoryRepo) counts() (creates, lookups int) {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.creates, r.lookups
}

func cloneAccount(a *domain.Account) *domain.Account {
	if a == nil {
		return nil
	}

	cp := *a

	return &cp
}

func (r *memoryRepo) Create(_ context.Context, account *domain.Account) (*domain.Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.creates++

	if account == nil || account.Username == "" {
		return nil, xerrors.ErrAPIParamInvalid
	}

	if _, exists := r.byUsername[account.Username]; exists {
		return nil, domain.ErrIdentityConflict
	}

	now := time.Now()
	stored := cloneAccount(account)
	stored.Id = r.uid
	stored.Zone = r.zone

	if stored.DefaultColor == "" {
		stored.DefaultColor = r.defaultColor
	}

	stored.CreatedAt = now
	stored.UpdatedAt = now

	r.byUID[stored.Id] = stored
	r.byUsername[stored.Username] = stored

	return cloneAccount(stored), nil
}

func (r *memoryRepo) GetById(_ context.Context, id int64) (*domain.Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.lookups++

	acc, ok := r.byUID[id]
	if !ok {
		return nil, xerrors.ErrDBRecordNotFound
	}

	return cloneAccount(acc), nil
}

func (r *memoryRepo) GetByUsername(_ context.Context, name string) (*domain.Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.lookups++

	acc, ok := r.byUsername[name]
	if !ok {
		return nil, xerrors.ErrDBRecordNotFound
	}

	return cloneAccount(acc), nil
}

func (r *memoryRepo) GetByApple(_ context.Context, _ string) (*domain.Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.lookups++

	return nil, xerrors.ErrDBRecordNotFound
}

func (r *memoryRepo) GetByGoogle(_ context.Context, _ string) (*domain.Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.lookups++

	return nil, xerrors.ErrDBRecordNotFound
}

func (r *memoryRepo) GetByFacebook(_ context.Context, _ string) (*domain.Account, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.lookups++

	return nil, xerrors.ErrDBRecordNotFound
}

func (r *memoryRepo) UpdatePasswordHash(_ context.Context, id int64, passwordHash string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	acc, ok := r.byUID[id]
	if !ok {
		return false, nil
	}

	acc.PasswordHash = passwordHash
	acc.UpdatedAt = time.Now()

	return true, nil
}

func (r *memoryRepo) RevokeSessions(_ context.Context, id int64) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	acc, ok := r.byUID[id]
	if !ok {
		return false, nil
	}

	acc.SessionVersion++
	acc.UpdatedAt = time.Now()

	return true, nil
}
