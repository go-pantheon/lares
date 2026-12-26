package data

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/go-pantheon/fabrica-util/xid"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	store "github.com/go-pantheon/lares/app/account/internal/data"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestAccountDatabaseRequired(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"", "   "} {
		cfg := &conf.Data{Postgresql: &conf.Data_Postgresql{Database: name}}
		_, _, err := store.NewData(cfg)
		require.EqualError(t, err, "postgresql database is required")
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
		{"init", false, true, true, false},
		{"init", false, false, false, true},
		{"init", true, false, false, true},
		{"verify", true, false, false, false},
		{"verify", false, true, false, true},
		{"1", false, true, false, true},
		{"1", true, false, false, true},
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

func TestAccountTransaction(t *testing.T) {
	t.Parallel()

	plan, err := accountTransaction("verify")
	if err != nil || plan.role != "pantheon" || !strings.HasSuffix(plan.begin, "READ ONLY") || strings.Contains(plan.begin, "lock") {
		t.Fatal("runtime transaction must be read only and lock free")
	}

	plan, err = accountTransaction("init")
	if err != nil || plan.role != "pantheon_init" || !strings.Contains(plan.begin, "pg_advisory_xact_lock") {
		t.Fatal("initialization must be serialized under the job role")
	}

	if _, err := accountTransaction("1"); err == nil {
		t.Fatal("legacy flag accepted")
	}
}

func TestAccountDatabaseIdentity(t *testing.T) {
	verify, err := accountTransaction("verify")
	require.NoError(t, err)
	job, err := accountTransaction("init")
	require.NoError(t, err)

	source := &pgx.ConnConfig{Config: pgconn.Config{Database: "archived", User: "pantheon"}}

	t.Setenv("PANTHEON_SCHEMA_MODE", "verify")
	require.False(t, verify.matchesDatabase(source, "archived"))

	source.Database = "pantheon"
	require.True(t, verify.matchesDatabase(source, "pantheon"))
	require.False(t, verify.matchesDatabase(source, "archived"))

	require.NoError(t, os.Unsetenv("PANTHEON_SCHEMA_MODE"))

	source.Database = "archived"
	require.True(t, verify.matchesDatabase(source, "archived"))
	require.False(t, verify.matchesDatabase(source, "pantheon"))

	source.User = "pantheon_init"
	require.False(t, verify.matchesDatabase(source, "archived"))
	require.False(t, job.matchesDatabase(source, "archived"))

	source.Database = "pantheon"
	require.True(t, job.matchesDatabase(source, "pantheon"))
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
		if create, err := accountInitPolicy(row, "expected", "init"); err == nil || create {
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
	if strings.Contains(ddl, "INSERT INTO") || strings.Contains(ddl, "IF NOT EXISTS") ||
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

type schemaTx struct {
	pgx.Tx
	existing, permitted, wrongDB, extra, unknown bool
	wrongIndex                                   bool
	role                                         string
	commands                                     []string
	commits, rollbacks                           int
}

func (tx *schemaTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	tx.commands = append(tx.commands, sql)
	return pgconn.CommandTag{}, nil
}

func (tx *schemaTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	switch sql {
	case accountTarget:
		db := "expected"
		if tx.wrongDB {
			db = "different"
		}

		return accountRow{values: []any{db, args[0] == tx.role, tx.existing, !tx.existing}}
	case accountPrivileges:
		return accountRow{values: []any{tx.permitted}}
	case accountSchema:
		constraints := []string{"p", "(zone = 7)", fmt.Sprintf("((account_id > 0) AND (account_id <= %d))", xid.MaxGameID)}
		if tx.extra {
			constraints = append(constraints, "(channel > 0)")
		}

		indexes := []string{"primary account_id", "identity username", "identity apple", "identity google", "identity facebook"}
		if tx.wrongIndex {
			indexes[1] = "identity state"
		}

		return accountRow{values: []any{true, true, constraints, indexes, true}}
	case accountRows:
		return accountRow{values: []any{int64(0), true, int64(1001), false}}
	default:
		return accountRow{err: errors.New("unexpected schema query")}
	}
}

func (tx *schemaTx) Commit(context.Context) error {
	tx.commits++
	if tx.unknown {
		return errors.New("unconfirmed")
	}

	return nil
}

func (tx *schemaTx) Rollback(context.Context) error {
	tx.rollbacks++
	return nil
}

func TestAccountStartupTransaction(t *testing.T) {
	t.Parallel()

	d := accountData{zone: 7}

	for _, tc := range []struct {
		name, mode              string
		tx                      schemaTx
		create, commit, success bool
	}{
		{"authorized", "init", schemaTx{role: "pantheon_init"}, true, true, true},
		{"unknown", "init", schemaTx{role: "pantheon_init", unknown: true}, true, true, false},
		{"retry", "init", schemaTx{role: "pantheon_init", existing: true}, false, false, false},
		{"wrong database", "init", schemaTx{role: "pantheon_init", wrongDB: true}, false, false, false},
		{"app as job", "init", schemaTx{role: "pantheon"}, false, false, false},
		{"job as app", "verify", schemaTx{role: "pantheon_init", existing: true, permitted: true}, false, false, false},
		{"empty", "verify", schemaTx{role: "pantheon", permitted: true}, false, false, false},
		{"insufficient rights", "verify", schemaTx{role: "pantheon", existing: true}, false, false, false},
		{"bad check", "verify", schemaTx{role: "pantheon", existing: true, permitted: true, extra: true}, false, false, false},
		{"bad index", "verify", schemaTx{role: "pantheon", existing: true, permitted: true, wrongIndex: true}, false, false, false},
		{"restart", "verify", schemaTx{role: "pantheon", existing: true, permitted: true}, false, true, true},
	} {
		plan, err := accountTransaction(tc.mode)
		require.NoError(t, err)
		err = d.checkAccounts(t.Context(), &tc.tx, "expected", plan)
		require.Equal(t, tc.success, err == nil, tc.name)

		commands := []string{plan.begin}
		if tc.create {
			commands = append(commands, accountDDL(7))
		}

		require.Equal(t, commands, tc.tx.commands, tc.name)

		if tc.commit {
			require.Equal(t, 1, tc.tx.commits, tc.name)
		} else {
			require.Zero(t, tc.tx.commits, tc.name)
		}

		require.Equal(t, 1, tc.tx.rollbacks, tc.name)
	}
}
