package data

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/fabrica-util/data/db/pg"
	"github.com/go-pantheon/fabrica-util/xid"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	"github.com/jackc/pgx/v5"
)

// Only the original QA accounts may occupy 1..1000. Never seed or renumber them.
const firstAccountID = 1001

func accountZone(zone uint32) (uint8, error) {
	if zone > 255 {
		return 0, xerrors.APIDBFailed("account zone out of range")
	}

	return uint8(zone), nil
}

func accountInitPolicy(row interface{ Scan(...any) error }, database, mode string) (bool, error) {
	var (
		actual                string
		target, exists, empty bool
	)

	if err := row.Scan(&actual, &target, &exists, &empty); err != nil || actual != database || !target {
		return false, xerrors.APIDBFailed("accounts database or schema mismatch")
	}

	switch {
	case mode == "verify" && exists:
		return false, nil
	case mode == "init" && !exists && empty:
		return true, nil
	default:
		return false, xerrors.APIDBFailed("accounts missing or initialization not permitted")
	}
}

// PostgreSQL may deparse the bigint limit with a cast and quotes. Newer
// versions also report NOT NULL constraints, verified via attnotnull.
func validAccountConstraints(zone uint8, constraints []string) bool {
	zoneCheck := fmt.Sprintf("(zone = %d)", zone)
	idCheck := fmt.Sprintf("((account_id > 0) AND (account_id <= %d))", xid.MaxGameID)
	idCast := fmt.Sprintf("((account_id > 0) AND (account_id <= %d::bigint))", xid.MaxGameID)
	idQuoted := fmt.Sprintf("((account_id > 0) AND (account_id <= '%d'::bigint))", xid.MaxGameID)

	var primary, zones, ids int

	for _, constraint := range constraints {
		switch constraint {
		case "p":
			primary++
		case "n":
			continue
		case zoneCheck:
			zones++
		case idCheck, idCast, idQuoted:
			ids++
		default:
			return false
		}
	}

	return primary == 1 && zones == 1 && ids == 1
}

// The catalog returns one entry per index, including unusable and non-unique ones.
func validAccountIndexes(indexes []string) bool {
	want := []string{"primary account_id", "identity username", "identity apple", "identity google", "identity facebook"}
	if len(indexes) != len(want) {
		return false
	}

	for _, key := range want {
		if !slices.Contains(indexes, key) {
			return false
		}
	}

	return true
}

func validAccountSequence(high, last int64, called bool) bool {
	if called {
		last++
	}

	return last >= firstAccountID && last > high && last <= xid.MaxGameID
}

// InitAccounts is the one-shot Job entry. It has no Redis, registry or business dependencies.
func InitAccounts(ctx context.Context, cfg *conf.Data, labelZone uint32) error {
	zone, err := accountZone(labelZone)
	if err != nil {
		return err
	}

	config := cfg.GetPostgresql()
	if strings.TrimSpace(config.GetDatabase()) == "" || config.GetSource() == "" {
		return xerrors.APIDBFailed("accounts database configuration required")
	}

	db, closeDB, err := pg.NewDBSimple(config.Source, config.Database)
	if err != nil {
		return xerrors.APIDBFailed("accounts database connection failed")
	}
	defer closeDB()

	d := accountData{db: db, zone: zone}

	return d.ensureAccounts(ctx, config.Database, "init")
}

type schemaPlan struct {
	mode, role, begin string
}

func accountTransaction(mode string) (schemaPlan, error) {
	switch mode {
	case "init":
		// Take the lock before the empty check in a fresh READ COMMITTED snapshot.
		return schemaPlan{mode, "pantheon_init", "SET TRANSACTION ISOLATION LEVEL READ COMMITTED, READ WRITE; " +
			"SELECT pg_advisory_xact_lock(hashtext('lares'), hashtext('public.accounts'))"}, nil
	case "verify":
		return schemaPlan{mode, "pantheon", "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY"}, nil
	default:
		return schemaPlan{}, xerrors.APIDBFailed("invalid accounts schema mode")
	}
}

func (d *accountData) ensureAccounts(ctx context.Context, database, mode string) error {
	if strings.TrimSpace(database) == "" {
		return xerrors.APIDBFailed("accounts database is required")
	}

	plan, err := accountTransaction(mode)
	if err != nil {
		return err
	}

	pool := d.db.GetPool()
	config := pool.Config().ConnConfig

	if config.Database != database || config.User != plan.role {
		return xerrors.APIDBFailed("accounts database configuration mismatch")
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return xerrors.APIDBFailed("accounts initialization transaction failed")
	}

	return d.checkAccounts(ctx, tx, database, plan)
}

func (d *accountData) checkAccounts(ctx context.Context, tx pgx.Tx, database string, plan schemaPlan) error {
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		_ = tx.Rollback(cleanup)
	}()

	if _, err := tx.Exec(ctx, plan.begin); err != nil {
		return xerrors.APIDBFailed("accounts transaction setup failed")
	}

	create, err := accountInitPolicy(tx.QueryRow(ctx, accountTarget, plan.role), database, plan.mode)
	if err != nil {
		return err
	}

	if create {
		if _, err := tx.Exec(ctx, accountDDL(d.zone)); err != nil {
			return xerrors.APIDBFailed("accounts creation failed")
		}
	} else {
		var permitted bool

		if err := tx.QueryRow(ctx, accountPrivileges).Scan(&permitted); err != nil || !permitted {
			return xerrors.APIDBFailed("incompatible accounts runtime permissions")
		}
	}

	var (
		columns, table, sequence bool
		constraints, indexes     []string
	)

	if err := tx.QueryRow(ctx, accountSchema, xid.MaxGameID, firstAccountID).
		Scan(&columns, &table, &constraints, &indexes, &sequence); err != nil {
		return xerrors.APIDBFailed("accounts schema inspection failed")
	}

	switch {
	case !columns:
		return xerrors.APIDBFailed("incompatible accounts columns")
	case !table || !validAccountConstraints(d.zone, constraints):
		return xerrors.APIDBFailed("incompatible accounts constraints")
	case !validAccountIndexes(indexes):
		return xerrors.APIDBFailed("incompatible accounts identity indexes")
	case !sequence:
		return xerrors.APIDBFailed("incompatible accounts sequence")
	}

	var (
		high, last    int64
		valid, called bool
	)

	if err := tx.QueryRow(ctx, accountRows, d.zone, xid.MaxGameID, firstAccountID).
		Scan(&high, &valid, &last, &called); err != nil || !valid {
		return xerrors.APIDBFailed("invalid accounts data or QA ownership")
	}

	if !validAccountSequence(high, last, called) {
		return xerrors.APIDBFailed("unsafe accounts sequence position")
	}

	if err := tx.Commit(ctx); err != nil {
		return xerrors.APIDBFailed("accounts initialization commit unconfirmed")
	}

	return nil
}

const accountTarget = `
SELECT current_database()::text, current_schema() = 'public'
       AND current_user::text = $1 AND session_user = current_user
       AND NOT pg_is_in_recovery()
       AND has_schema_privilege('public', 'USAGE')
       AND has_schema_privilege('public', 'CREATE') = ($1 = 'pantheon_init')
       AND to_regclass('accounts') IS NOT DISTINCT FROM to_regclass('public.accounts'),
       to_regclass('public.accounts') IS NOT NULL,
       NOT EXISTS (
           SELECT FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
           WHERE n.nspname !~ '^pg_' AND n.nspname <> 'information_schema'
       )`

const accountPrivileges = `
SELECT NOT has_database_privilege(current_database(), 'CREATE,TEMP')
   AND NOT EXISTS (SELECT FROM pg_namespace WHERE has_schema_privilege(oid, 'CREATE'))
   AND NOT EXISTS (SELECT FROM pg_auth_members WHERE member = current_user::regrole)
   AND NOT EXISTS (SELECT FROM pg_roles WHERE pg_has_role(oid, 'MEMBER')
                   AND (rolsuper OR rolcreaterole OR rolcreatedb OR rolreplication OR rolbypassrls
                        OR rolname = 'pantheon_init'))
   AND NOT EXISTS (SELECT FROM pg_class WHERE oid IN ('public.accounts'::regclass,
                   'public.accounts_account_id_seq'::regclass) AND pg_has_role(relowner, 'MEMBER'))
   AND has_table_privilege('public.accounts', 'SELECT')
   AND has_table_privilege('public.accounts', 'INSERT')
   AND NOT has_table_privilege('public.accounts', 'DELETE,TRUNCATE,TRIGGER,REFERENCES')
   AND NOT has_sequence_privilege('public.accounts_account_id_seq', 'UPDATE')
   AND has_column_privilege('public.accounts', 'password', 'UPDATE')
   AND has_column_privilege('public.accounts', 'updated_at', 'UPDATE')
   AND has_sequence_privilege('public.accounts_account_id_seq', 'SELECT')`

func accountDDL(zone uint8) string {
	return fmt.Sprintf(`
CREATE TABLE public.accounts (
    account_id bigint GENERATED BY DEFAULT AS IDENTITY (START WITH %[1]d MAXVALUE %[2]d NO CYCLE) PRIMARY KEY,
    zone smallint NOT NULL CHECK (zone = %[3]d),
    device text NOT NULL DEFAULT '',
    apple text NOT NULL DEFAULT '',
    google text NOT NULL DEFAULT '',
    facebook text NOT NULL DEFAULT '',
    username text NOT NULL DEFAULT '',
    password text NOT NULL DEFAULT '',
    register_ip text NOT NULL DEFAULT '',
    last_login_ip text NOT NULL DEFAULT '',
    default_color text NOT NULL DEFAULT '',
    channel integer NOT NULL DEFAULT 0,
    state integer NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CHECK (account_id > 0 AND account_id <= %[2]d)
);
CREATE UNIQUE INDEX accounts_username_uidx ON public.accounts (username) WHERE username <> '';
CREATE UNIQUE INDEX accounts_apple_uidx ON public.accounts (apple) WHERE apple <> '';
CREATE UNIQUE INDEX accounts_google_uidx ON public.accounts (google) WHERE google <> '';
CREATE UNIQUE INDEX accounts_facebook_uidx ON public.accounts (facebook) WHERE facebook <> '';
GRANT SELECT, INSERT, UPDATE (password, updated_at) ON public.accounts TO pantheon;
GRANT SELECT ON SEQUENCE public.accounts_account_id_seq TO pantheon;`, firstAccountID, xid.MaxGameID, zone)
}

// Verify definitions, not object names. A valid, immediate unique index on each
// nonempty identity also proves uniqueness of existing rows.
const accountSchema = `
WITH columns AS (
    SELECT a.attname, a.atttypid, a.attidentity, a.attnotnull, a.attgenerated,
           a.atttypmod, a.attcollation, pg_get_expr(d.adbin, d.adrelid) AS def
    FROM pg_attribute a LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
    WHERE a.attrelid = 'public.accounts'::regclass AND a.attnum > 0 AND NOT a.attisdropped
), keys AS (
    SELECT a.attname, i.indisprimary, pg_get_expr(i.indpred, i.indrelid) AS predicate,
           i.indisunique AND i.indexprs IS NULL AND i.indislive
           AND i.indisvalid AND i.indisready AND i.indimmediate AND i.indnatts = 1
           AND i.indcollation[0] = a.attcollation AND op.opcdefault AS usable
    FROM pg_index i
    LEFT JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = i.indkey[0]
    LEFT JOIN pg_opclass op ON op.oid = i.indclass[0]
    WHERE i.indrelid = 'public.accounts'::regclass
)
SELECT
    (SELECT count(*) = 15 AND count(*) FILTER (WHERE
        attnotnull AND attgenerated = '' AND atttypmod = -1
        AND (attidentity = 'd' AND attname = 'account_id' AND atttypid = 'bigint'::regtype AND def IS NULL
        OR attidentity = '' AND CASE
            WHEN attname = 'zone' THEN atttypid = 'smallint'::regtype AND def IS NULL
            WHEN attname IN ('channel','state') THEN atttypid = 'integer'::regtype AND def = '0'
            WHEN attname IN ('created_at','updated_at') THEN atttypid = 'timestamptz'::regtype AND def = 'CURRENT_TIMESTAMP'
            WHEN attname IN ('device','apple','google','facebook','username','password','register_ip','last_login_ip','default_color')
                THEN atttypid = 'text'::regtype AND attcollation = 'pg_catalog."default"'::regcollation AND def = $def$''::text$def$
            ELSE false END)) = 15 FROM columns),
    EXISTS (SELECT FROM pg_class WHERE oid = 'public.accounts'::regclass
            AND relkind = 'r' AND relpersistence = 'p' AND NOT relrowsecurity AND NOT relhassubclass AND NOT relhasrules)
    AND NOT EXISTS (SELECT FROM pg_trigger WHERE tgrelid = 'public.accounts'::regclass AND NOT tgisinternal),
    ARRAY(SELECT CASE
        WHEN NOT c.convalidated OR to_jsonb(c)->>'conenforced' = 'false' THEN 'invalid'
        WHEN c.contype = 'c' THEN pg_get_expr(c.conbin, c.conrelid)
        ELSE c.contype::text END
        FROM pg_constraint c WHERE c.conrelid = 'public.accounts'::regclass),
    ARRAY(SELECT CASE
        WHEN usable IS NOT TRUE THEN 'invalid'
        WHEN indisprimary AND predicate IS NULL THEN 'primary ' || attname::text
        WHEN NOT indisprimary AND predicate = format('(%I <> %L::text)', attname, '')
            THEN 'identity ' || attname::text
        ELSE 'invalid' END FROM keys),
    EXISTS (SELECT FROM pg_sequence
            WHERE seqrelid = pg_get_serial_sequence('public.accounts','account_id')::regclass
            AND seqrelid = 'public.accounts_account_id_seq'::regclass
            AND seqtypid = 'bigint'::regtype AND seqstart = $2::bigint AND seqmax = $1::bigint
            AND seqincrement = 1 AND seqcache = 1 AND NOT seqcycle)`

const accountRows = `
SELECT coalesce(max(account_id), 0),
       coalesce(bool_and(zone = $1 AND account_id BETWEEN 1 AND $2 AND
           (account_id >= $3 OR (username = 'qa' || account_id::text AND default_color = 'qa'))), true),
       (SELECT last_value FROM public.accounts_account_id_seq),
       (SELECT is_called FROM public.accounts_account_id_seq)
FROM public.accounts`
