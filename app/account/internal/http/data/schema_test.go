package data

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-pantheon/fabrica-util/xid"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	store "github.com/go-pantheon/lares/app/account/internal/data"
)

func TestAccountDatabaseRequired(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"", "   "} {
		cfg := &conf.Data{Postgresql: &conf.Data_Postgresql{Database: name}}
		if _, _, err := store.NewData(cfg); err == nil {
			t.Fatal("missing database must fail before opening any clients")
		}
	}

	if _, err := NewAccountData(&store.Data{}, nil); err == nil {
		t.Fatal("missing database accepted at account startup")
	}
}

func TestAccountSchemaPolicy(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		flag                        string
		exists, empty, create, fail bool
	}{
		{"1", false, true, true, false},
		{"1", false, false, false, true},
		{"1", true, false, false, false},
		{"", true, false, false, false},
		{"", false, true, false, true},
		{"true", false, true, false, true},
		{" 1", false, true, false, true},
	} {
		target := accountRow{values: []any{"expected", true, tc.exists, tc.empty}}

		create, err := accountInitPolicy(target, "expected", tc.flag)
		if create != tc.create || (err != nil) != tc.fail {
			t.Errorf("unexpected initialization decision for %+v", tc)
		}
	}

	if _, err := accountZone(256); err == nil {
		t.Fatal("truncated zone")
	}

	if z, err := accountZone(255); err != nil || z != 255 {
		t.Fatal("rejected last zone")
	}
}

func TestAccountTargetMismatch(t *testing.T) {
	t.Parallel()

	for _, row := range []accountRow{
		{values: []any{"other", true, false, true}},
		{values: []any{"other", true, true, false}},
		{values: []any{"EXPECTED", true, false, true}},
		{values: []any{"expected", false, false, true}},
		{},
	} {
		if create, err := accountInitPolicy(row, "expected", "1"); err == nil || create {
			t.Fatal("wrong or unconfirmed target permitted initialization")
		}
	}
}

func TestAccountConstraints(t *testing.T) {
	t.Parallel()

	const zone = "(zone = 7)"

	id := fmt.Sprintf("((account_id > 0) AND (account_id <= %d))", xid.MaxGameID)

	for _, v := range []string{
		fmt.Sprint(xid.MaxGameID),
		fmt.Sprintf("%d::bigint", xid.MaxGameID),
		fmt.Sprintf("'%d'::bigint", xid.MaxGameID),
	} {
		expr := fmt.Sprintf("((account_id > 0) AND (account_id <= %s))", v)
		for _, constraints := range [][]string{{"p", zone, expr}, {expr, "n", zone, "p", "n"}} {
			if !validAccountConstraints(7, constraints) {
				t.Fatal("rejected standard constraints")
			}
		}
	}

	for _, constraints := range [][]string{
		{"p", zone, id, "(channel > 0)"},
		{"p", zone, id, "f"},
		{"p", zone, id, "x"},
		{"p", zone, id, "u"},
		{"p", zone, id, "invalid"},
		{"p", zone, id, zone},
		{"p", zone, id, id},
		{"p", zone, "(channel > 0)"},
		{"p", "(zone = 8)", id},
		{"p", zone, "invalid"},
		{"p", zone},
		{zone, id},
	} {
		if validAccountConstraints(7, constraints) {
			t.Errorf("accepted incompatible constraints %v", constraints)
		}
	}
}

func TestAccountIndexes(t *testing.T) {
	t.Parallel()

	standard := []string{"identity google", "identity apple", "primary account_id", "identity facebook", "identity username"}
	if !validAccountIndexes(standard) {
		t.Fatal("standard indexes rejected")
	}

	for _, extra := range []string{"invalid", "identity state", "identity apple", "primary account_id"} {
		if validAccountIndexes(append([]string{extra}, standard...)) {
			t.Errorf("accepted extra index %q", extra)
		}
	}

	for _, replacement := range []string{"invalid", "identity google", "identity account_id", "primary username"} {
		if validAccountIndexes([]string{"primary account_id", replacement, "identity apple", "identity google", "identity facebook"}) {
			t.Errorf("accepted replacement for username index %q", replacement)
		}
	}

	if validAccountIndexes(standard[:4]) {
		t.Fatal("accepted incomplete index set")
	}
}

func TestAccountSequence(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		high, last    int64
		called, valid bool
	}{
		{0, 1001, false, true},
		{1000, 1001, false, true},
		{1001, 1001, false, false},
		{1001, 1001, true, true},
		{1002, 1001, true, false},
		{0, 1000, false, false},
		{1001, xid.MaxGameID, false, true},
		{1001, xid.MaxGameID, true, false},
	} {
		if validAccountSequence(tc.high, tc.last, tc.called) != tc.valid {
			t.Errorf("unexpected sequence decision for %+v", tc)
		}
	}
}

func TestAccountDDL(t *testing.T) {
	t.Parallel()

	ddl := accountDDL(255)
	if strings.Contains(ddl, "INSERT") || strings.Contains(ddl, "IF NOT EXISTS") ||
		!strings.Contains(ddl, fmt.Sprintf("START WITH 1001 MAXVALUE %d NO CYCLE", xid.MaxGameID)) ||
		!strings.Contains(ddl, "CHECK (zone = 255)") {
		t.Fatal("unsafe bootstrap or invalid primary key range")
	}

	for _, name := range []string{"username", "apple", "google", "facebook"} {
		if !strings.Contains(ddl, name+" text NOT NULL DEFAULT ''") ||
			!strings.Contains(ddl, "CREATE UNIQUE INDEX accounts_"+name+"_uidx ON public.accounts ("+name+") WHERE "+name+" <> ''") {
			t.Errorf("missing optional identity constraint for %s", name)
		}
	}
}
