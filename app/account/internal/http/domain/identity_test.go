package domain

import (
	"context"
	"errors"
	"testing"

	"github.com/go-pantheon/fabrica-kit/xerrors"
)

type platformRepo struct {
	AccountRepo
	stored, winner     *Account
	readErr, createErr error
	channel            ChannelType
	key                string
	reads, writes      int
}

func (r *platformRepo) get(channel ChannelType, key string) (*Account, error) {
	r.reads++
	r.channel, r.key = channel, key

	if r.readErr != nil {
		return nil, r.readErr
	}

	if r.stored == nil {
		return nil, xerrors.ErrDBRecordNotFound
	}

	return r.stored, nil
}

func (r *platformRepo) GetByApple(_ context.Context, key string) (*Account, error) {
	return r.get(ChannelTypeApple, key)
}

func (r *platformRepo) GetByGoogle(_ context.Context, key string) (*Account, error) {
	return r.get(ChannelTypeGoogle, key)
}

func (r *platformRepo) GetByFacebook(_ context.Context, key string) (*Account, error) {
	return r.get(ChannelTypeFacebook, key)
}

func (r *platformRepo) Create(_ context.Context, a *Account) (*Account, error) {
	r.writes++

	if r.createErr != nil {
		r.stored = r.winner

		return nil, r.createErr
	}

	r.stored = a

	return a, nil
}

func TestPlatformFirstAndRepeat(t *testing.T) {
	t.Parallel()

	for _, channel := range []ChannelType{ChannelTypeApple, ChannelTypeGoogle, ChannelTypeFacebook} {
		r := &platformRepo{}
		lookup := platformLookup(r, channel)

		first, created, err := lookup(t.Context(), "subject", "local")
		if err != nil || !created || first == nil || first.Channel != int32(channel) {
			t.Fatalf("channel %d failed initial lookup", channel)
		}

		identities := [...]string{first.Username, first.Apple, first.Google, first.Facebook}
		if identities[channel] != "subject" || first.Apple+first.Google+first.Facebook != "subject" || first.Username != "" {
			t.Fatal("incorrect identity")
		}

		second, created, err := lookup(t.Context(), "subject", "local")
		if err != nil || created || first != second || r.writes != 1 {
			t.Fatal("duplicate platform registration")
		}
	}
}

func platformLookup(r AccountRepo, channel ChannelType) func(context.Context, string, string) (*Account, bool, error) {
	switch channel {
	case ChannelTypeApple:
		return (&AppleDomain{repo: r}).GetOrCreateAccount
	case ChannelTypeGoogle:
		return (&GoogleDomain{repo: r}).GetOrCreateAccount
	default:
		return (&FacebookDomain{repo: r}).GetOrCreateAccount
	}
}

func TestPlatformAmbiguousCreate(t *testing.T) {
	t.Parallel()

	r := &platformRepo{createErr: context.DeadlineExceeded}

	got, created, err := platformLookup(r, ChannelTypeGoogle)(t.Context(), "subject", "local")
	if !errors.Is(err, context.DeadlineExceeded) || got != nil || created || r.writes != 1 || r.reads != 1 {
		t.Fatal("ambiguous result must not retry or authenticate")
	}
}

func TestPlatformConcurrentFirstLogin(t *testing.T) {
	t.Parallel()

	for _, channel := range []ChannelType{ChannelTypeApple, ChannelTypeGoogle, ChannelTypeFacebook} {
		for _, winner := range []*Account{nil, {Id: 42}} {
			r := &platformRepo{winner: winner, createErr: ErrIdentityConflict}
			got, created, err := platformLookup(r, channel)(t.Context(), "subject", "local")

			if r.channel != channel || r.key != "subject" {
				t.Fatal("conflict resolved against another identity")
			}

			if got != winner || (err != nil) != (winner == nil) || created || r.writes != 1 || r.reads != 2 {
				t.Fatalf("channel %d must resolve only a confirmed duplicate once", channel)
			}
		}
	}
}

func TestPlatformReadFailure(t *testing.T) {
	t.Parallel()

	r := &platformRepo{readErr: context.DeadlineExceeded}
	lookup := platformLookup(r, ChannelTypeApple)

	if got, created, err := lookup(t.Context(), "", "local"); got != nil || created || err == nil || r.reads != 0 {
		t.Fatal("empty subject must not reach the repository")
	}

	got, created, err := lookup(t.Context(), "subject", "local")
	if got != nil || created || !errors.Is(err, context.DeadlineExceeded) || r.reads != 1 || r.writes != 0 {
		t.Fatal("a failed lookup must not create an account")
	}
}
