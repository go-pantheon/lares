package data

import (
	"context"
	"io"
	"net"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	"github.com/jackc/pgx/v5"
)

var accountBatch = regexp.MustCompile("^[0-9a-f]{32}$")

// InitAccounts runs only in the one-shot Job. Never retry an unconfirmed step.
func InitAccounts(ctx context.Context, cfg *conf.Data, labelZone uint32) error {
	resolver := net.Resolver{PreferGo: true, StrictErrors: true}
	n := initNetwork{lookup: resolver.LookupHost, dial: (&net.Dialer{}).DialContext}

	return n.initialize(ctx, cfg, labelZone, os.Stderr)
}

func (n *initNetwork) initialize(ctx context.Context, cfg *conf.Data, labelZone uint32, out io.Writer) error {
	zone, err := accountZone(labelZone)
	if err != nil {
		return err
	}

	batch := os.Getenv("PANTHEON_RUN_ID")
	if !accountBatch.MatchString(batch) {
		return xerrors.APIDBFailed("accounts initialization batch invalid")
	}

	config := cfg.GetPostgresql()
	if strings.TrimSpace(config.GetDatabase()) == "" || config.GetSource() == "" {
		return xerrors.APIDBFailed("accounts database configuration required")
	}

	plan, err := accountTransaction("init")
	if err != nil {
		return err
	}

	ip, bound := os.LookupEnv("ACCOUNT_INIT_POSTGRES_IP")
	strict := bound || deployedInit()

	if strict && !serviceDSN(config.Source) {
		return xerrors.APIDBFailed("accounts database configuration mismatch")
	}

	source, err := pgx.ParseConfig(config.Source)
	if err != nil || !plan.matchesDatabase(source, config.Database) {
		return xerrors.APIDBFailed("accounts database configuration mismatch")
	}

	if !safeInitHosts(source, bound) {
		return xerrors.APIDBFailed("accounts database configuration mismatch")
	}

	if strict || requiresBinding(source.Host) {
		n.driver = "none"
		defer n.report(out)

		if !validServiceIP(ip) {
			n.first, n.last = "invalid_ip", "invalid_ip"

			return xerrors.APIDBFailed("accounts network preflight failed")
		}

		if !n.prepare(ctx, ip) {
			return xerrors.APIDBFailed("accounts network preflight failed")
		}

		n.pin(source, ip)
	}

	target, err := pgx.ConnectConfig(ctx, source)
	if err != nil {
		n.driver = driverClass(err)
		return xerrors.APIDBFailed("accounts database connection failed")
	}

	defer func() { _ = target.Close(ctx) }()

	management := target.Config()
	management.Database = "postgres"

	if bound {
		n.pin(management, ip)
	}

	control, err := pgx.ConnectConfig(ctx, management)
	if err != nil {
		n.driver = driverClass(err)
		return xerrors.APIDBFailed("accounts management connection failed")
	}

	defer func() { _ = control.Close(ctx) }()

	// Match the live business backend in the management session. Database
	// OIDs alone can coincide on two different PostgreSQL clusters.
	var (
		oid     uint32
		started time.Time
	)

	if err := target.QueryRow(ctx, accountBackend, config.Database).Scan(&oid, &started); err != nil || oid == 0 {
		return xerrors.APIDBFailed("accounts database identity unconfirmed")
	}

	// The two control statements autocommit on the same physical session.
	// A failed business transaction must leave the first claim intact.
	var claimed bool
	if err := control.QueryRow(ctx, claimAccount, batch, oid, target.PgConn().PID(), started).Scan(&claimed); err != nil || !claimed {
		return xerrors.APIDBFailed("accounts initialization claim unconfirmed")
	}

	tx, err := target.Begin(ctx)
	if err != nil {
		return xerrors.APIDBFailed("accounts initialization transaction failed")
	}

	d := accountData{zone: zone}
	if err := d.checkAccounts(ctx, tx, config.Database, plan); err != nil {
		return err
	}

	var completed bool
	if err := control.QueryRow(ctx, completeAccount, batch, oid).Scan(&completed); err != nil || !completed {
		return xerrors.APIDBFailed("accounts initialization completion unconfirmed")
	}

	return nil
}

const accountBackend = `
SELECT datid, backend_start FROM pg_catalog.pg_stat_activity
WHERE pid = pg_catalog.pg_backend_pid() AND datname = $1
  AND usename = current_user AND session_user = current_user`

const claimAccount = `
SELECT public.claim_schema($1, 'account', $2)
FROM pg_catalog.pg_stat_activity
WHERE datid = $2 AND pid = $3 AND backend_start = $4
  AND usename = session_user AND current_user = session_user
  AND pg_catalog.current_database() = 'postgres'`

const completeAccount = "SELECT public.complete_schema($1, 'account', $2, '', '')"
