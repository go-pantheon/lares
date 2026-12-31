package data

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/fabrica-util/xid"
	"github.com/go-pantheon/lares/app/account/internal/http/domain"
)

type accountRow struct {
	values []any
	err    error
}

func (r accountRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}

	if len(dest) != len(r.values) {
		return errors.New("unexpected projection")
	}

	for i, value := range r.values {
		reflect.ValueOf(dest[i]).Elem().Set(reflect.ValueOf(value))
	}

	return nil
}

func TestAccountRowAndUID(t *testing.T) {
	t.Parallel()

	now := time.Unix(100, 0)

	for _, zone := range []uint8{0, 255} {
		d := accountData{zone: zone}

		for _, id := range []int64{1, 1000, 1001, xid.MaxGameID} {
			row := accountRow{values: []any{id, zone, "device", "a", "g", "f", "u", "hash", "first", "last", "color", int32(2), int32(3), int64(4), now, now.Add(time.Second)}}

			uid, err := xid.BuildUID(id, zone)
			if err != nil {
				t.Fatal("valid id rejected")
			}

			want := domain.Account{Id: uid, Zone: zone, Device: "device", Apple: "a", Google: "g", Facebook: "f", Username: "u",
				PasswordHash: "hash", RegisterIp: "first", LastLoginIp: "last", DefaultColor: "color", Channel: 2, State: 3, SessionVersion: 4, CreatedAt: now, UpdatedAt: now.Add(time.Second)}

			got, err := d.scanAccount(row, xerrors.ErrDBRecordNotFound)
			if err != nil || got == nil || *got != want {
				t.Fatal("incomplete persisted account")
			}

			if raw, err := d.accountID(uid); err != nil || raw != id {
				t.Fatal("non-reversible uid")
			}

			row.values[1] = ^zone
			if a, err := d.scanAccount(row, xerrors.ErrDBRecordNotFound); err == nil || a != nil {
				t.Fatal("foreign row accepted")
			}

			row.values[1] = zone

			for _, bad := range []int64{0, -1, xid.MaxGameID + 1} {
				row.values[0] = bad
				if a, err := d.scanAccount(row, xerrors.ErrDBRecordNotFound); err == nil || a != nil {
					t.Fatal("invalid primary key accepted")
				}
			}
		}
	}
}

func TestAccountInvalidUID(t *testing.T) {
	t.Parallel()

	d := accountData{zone: 7}

	local, err := xid.BuildUID(1001, 7)
	if err != nil {
		t.Fatal(err)
	}

	foreign, err := xid.BuildUID(1001, 6)
	if err != nil {
		t.Fatal(err)
	}

	for _, uid := range []int64{-1, 0, foreign, local | 1} {
		if a, err := d.GetById(t.Context(), uid); err == nil || a != nil {
			t.Fatal("invalid read")
		}

		if ok, err := d.UpdatePasswordHash(t.Context(), uid, "hash"); err == nil || ok {
			t.Fatal("invalid write")
		}
	}
}

func TestAccountErrors(t *testing.T) {
	t.Parallel()

	d := accountData{}

	for _, miss := range []error{xerrors.ErrDBRecordNotFound, domain.ErrIdentityConflict} {
		if a, err := d.scanAccount(accountRow{err: sql.ErrNoRows}, miss); a != nil || !errors.Is(err, miss) {
			t.Fatal("unexpected no-row classification")
		}

		const marker = "scan-input-marker"

		if a, err := d.scanAccount(accountRow{err: errors.New(marker)}, miss); a != nil || !errors.Is(err, xerrors.ErrAPIDBFailed) || strings.Contains(err.Error(), marker) {
			t.Fatal("unexpected database error classification or disclosure")
		}
	}
}

func TestAccountIdentity(t *testing.T) {
	t.Parallel()

	d := accountData{zone: 3}

	for name, a := range map[string]*domain.Account{
		"apple": {Apple: "marker"}, "google": {Google: "marker"},
		"facebook": {Facebook: "marker"}, "username": {Username: "marker"},
	} {
		query, err := d.accountInsert(a)
		if err != nil || strings.Contains(query, "marker") || !strings.Contains(query, "ON CONFLICT ("+name+") WHERE "+name+" <> '' DO NOTHING RETURNING "+accountColumns) {
			t.Fatalf("incorrect conflict target for %s", name)
		}
	}

	for _, a := range []*domain.Account{nil, {}, {Username: "a", Google: "a"}, {Id: 1, Apple: "a"}, {Zone: 4, Apple: "a"}} {
		if got, err := d.Create(t.Context(), a); err == nil || got != nil {
			t.Fatal("invalid create accepted")
		}
	}

	for _, lookup := range []func(context.Context, string) (*domain.Account, error){d.GetByUsername, d.GetByApple, d.GetByGoogle, d.GetByFacebook} {
		if got, err := lookup(t.Context(), ""); err == nil || errors.Is(err, xerrors.ErrDBRecordNotFound) || got != nil {
			t.Fatal("empty lookup must not match unbound accounts")
		}
	}
}
