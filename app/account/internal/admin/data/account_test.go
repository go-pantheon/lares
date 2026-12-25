package data

import (
	"fmt"
	"slices"
	"testing"

	"github.com/go-pantheon/lares/app/account/internal/admin/biz"
)

const wantAccountSelect = "SELECT account_id, username, apple, google, register_ip, last_login_ip, channel, state, created_at, updated_at FROM accounts"

func TestAccountByIDSQLAndScanTargets(t *testing.T) {
	t.Parallel()

	if want := wantAccountSelect + " WHERE account_id = $1"; accountByIDSQL != want {
		t.Fatalf("GetById SQL = %q, want %q", accountByIDSQL, want)
	}

	var po Account

	want := []any{
		&po.Id, &po.Name, &po.Apple, &po.Google, &po.RegisterIp, &po.LastLoginIp,
		&po.Channel, &po.State, &po.CreatedAt, &po.UpdatedAt,
	}
	if !slices.Equal(po.scanTargets(), want) {
		t.Fatal("scan targets do not match the SELECT column order")
	}
}

func TestAccountListAndCountSQL(t *testing.T) {
	t.Parallel()

	const (
		offset  int64 = 30
		size    int64 = 15
		base          = " WHERE (account_id < $1 OR account_id > $2)"
		pattern       = "O'Neil_%"
	)

	tests := []struct {
		name   string
		cond   *biz.Account
		filter string
		args   []any
	}{
		{"nil", nil, "", []any{1, 1000}},
		{"empty", &biz.Account{}, "", []any{1, 1000}},
		{"apple", &biz.Account{AppleId: "a"}, " AND apple = $3", []any{1, 1000, "a"}},
		{"google", &biz.Account{GoogleId: "g"}, " AND google = $3", []any{1, 1000, "g"}},
		{"name", &biz.Account{Name: pattern}, " AND username LIKE $3", []any{1, 1000, pattern}},
		{"apple_google", &biz.Account{AppleId: "a", GoogleId: "g"},
			" AND apple = $3 AND google = $4", []any{1, 1000, "a", "g"}},
		{"apple_name", &biz.Account{AppleId: "a", Name: "alice"},
			" AND apple = $3 AND username LIKE $4", []any{1, 1000, "a", "alice"}},
		{"google_name", &biz.Account{GoogleId: "g", Name: pattern},
			" AND google = $3 AND username LIKE $4", []any{1, 1000, "g", pattern}},
		{"all", &biz.Account{AppleId: "a", GoogleId: "g", Name: pattern},
			" AND apple = $3 AND google = $4 AND username LIKE $5", []any{1, 1000, "a", "g", pattern}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			count, countArgs := accountCountSQL(tc.cond)
			wantCount := "SELECT COUNT(*) FROM accounts" + base + tc.filter

			if count != wantCount || !slices.Equal(countArgs, tc.args) {
				t.Errorf("Count = %q %v, want %q %v", count, countArgs, wantCount, tc.args)
			}

			list, listArgs := accountListSQL(offset, size, tc.cond)
			page := fmt.Sprintf(" ORDER BY account_id LIMIT $%d OFFSET $%d", len(tc.args)+1, len(tc.args)+2)
			wantList := wantAccountSelect + base + tc.filter + page
			wantArgs := slices.Concat(tc.args, []any{size, offset})

			if list != wantList || !slices.Equal(listArgs, wantArgs) {
				t.Errorf("GetList = %q %v, want %q %v", list, listArgs, wantList, wantArgs)
			}
		})
	}
}
