package data_test

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-util/data/db/pg"
	adminbiz "github.com/go-pantheon/lares/app/notice/internal/admin/biz"
	admindata "github.com/go-pantheon/lares/app/notice/internal/admin/data"
	"github.com/go-pantheon/lares/app/notice/internal/data"
	httpdata "github.com/go-pantheon/lares/app/notice/internal/http/data"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

type localPGCluster struct {
	socketDir string
}

func startLocalPG(t *testing.T) *localPGCluster {
	t.Helper()

	initdbPath, pgCtlPath := findPGTools(t)

	// Keep the socket path short to stay well under macOS sun_path limits.
	root, err := os.MkdirTemp("/tmp", "lns-pg-*")
	require.NoError(t, err)

	pgData := filepath.Join(root, "d")
	sockDir := filepath.Join(root, "s")
	logFile := filepath.Join(root, "pg.log")

	require.NoError(t, os.MkdirAll(sockDir, 0o700))

	cleanEnv := sanitizedPGEnv()

	rootDir, err := os.OpenRoot(root)
	if err != nil {
		_ = os.RemoveAll(root)

		t.Fatalf("open temp root: %v", err)
	}

	defer func() { _ = rootDir.Close() }()

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	//nolint:gosec // Test helper executes local PostgreSQL initdb in an isolated temporary directory.
	initCmd := exec.CommandContext(ctx, initdbPath,
		"-D", pgData,
		"-U", "postgres",
		"--auth=trust",
		"--encoding=UTF8",
		"--locale=C",
		"--no-sync",
	)
	initCmd.Env = cleanEnv

	if out, err := initCmd.CombinedOutput(); err != nil {
		_ = os.RemoveAll(root)

		t.Fatalf("initdb failed: %v\n%s", err, out)
	}

	conf := fmt.Sprintf(
		"listen_addresses = ''\n"+
			"unix_socket_directories = '%s'\n"+
			"unix_socket_permissions = 0700\n"+
			"port = 5432\n"+
			"fsync = off\n"+
			"synchronous_commit = off\n"+
			"full_page_writes = off\n"+
			"logging_collector = off\n",
		sockDir,
	)

	confFile, err := rootDir.OpenFile("d/postgresql.conf", os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		_ = os.RemoveAll(root)

		t.Fatalf("open postgresql.conf: %v", err)
	}

	_, writeErr := confFile.WriteString(conf)
	closeErr := confFile.Close()

	if writeErr != nil || closeErr != nil {
		_ = os.RemoveAll(root)

		t.Fatalf("write postgresql.conf: %v / %v", writeErr, closeErr)
	}

	//nolint:gosec // Test helper starts isolated local PostgreSQL over a private Unix socket.
	startCmd := exec.CommandContext(ctx, pgCtlPath,
		"-D", pgData,
		"-l", logFile,
		"-w",
		"-t", "15",
		"start",
	)
	startCmd.Env = cleanEnv

	if out, err := startCmd.CombinedOutput(); err != nil {
		logBytes, _ := rootDir.ReadFile("pg.log")
		_ = os.RemoveAll(root)

		t.Fatalf("pg_ctl start failed: %v\n%s\n%s", err, out, logBytes)
	}

	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer stopCancel()

		//nolint:gosec // Test helper stops isolated local PostgreSQL cluster during cleanup.
		stopCmd := exec.CommandContext(stopCtx, pgCtlPath, "-D", pgData, "-m", "immediate", "-w", "-t", "10", "stop")
		stopCmd.Env = cleanEnv
		_ = stopCmd.Run()
		_ = os.RemoveAll(root)
	})

	return &localPGCluster{socketDir: sockDir}
}

func findPGTools(t *testing.T) (string, string) {
	t.Helper()

	candidates := []string{
		"",
		"/opt/homebrew/opt/postgresql@19/bin",
		"/usr/local/opt/postgresql@19/bin",
	}

	for _, dir := range candidates {
		var (
			initdb string
			pgCtl  string
			err1   error
			err2   error
		)

		if dir == "" {
			initdb, err1 = exec.LookPath("initdb")
			pgCtl, err2 = exec.LookPath("pg_ctl")
		} else {
			initdb = filepath.Join(dir, "initdb")
			pgCtl = filepath.Join(dir, "pg_ctl")
			_, err1 = os.Stat(initdb)
			_, err2 = os.Stat(pgCtl)
		}

		if err1 == nil && err2 == nil {
			return initdb, pgCtl
		}
	}

	t.Fatalf("local PostgreSQL binaries (initdb/pg_ctl) not found")

	return "", ""
}

func sanitizedPGEnv() []string {
	env := make([]string, 0, len(os.Environ()))

	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "PG") {
			continue
		}

		env = append(env, kv)
	}

	return env
}

func (c *localPGCluster) dsn(user, dbName string, extraParams ...string) string {
	q := url.Values{}
	q.Set("host", c.socketDir)
	q.Set("port", "5432")
	q.Set("user", user)

	for i := 0; i+1 < len(extraParams); i += 2 {
		q.Set(extraParams[i], extraParams[i+1])
	}

	u := &url.URL{
		Scheme:   "postgres",
		Path:     "/" + dbName,
		RawQuery: q.Encode(),
	}

	return u.String()
}

func (c *localPGCluster) connect(t *testing.T, user, dbName string, extraParams ...string) *pgx.Conn {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	conn, err := pgx.Connect(ctx, c.dsn(user, dbName, extraParams...))
	require.NoError(t, err)

	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer closeCancel()

		_ = conn.Close(closeCtx)
	})

	return conn
}

func (c *localPGCluster) createIsolatedDB(t *testing.T, dbName string) {
	t.Helper()

	admin := c.connect(t, "postgres", "postgres")

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	_, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{dbName}.Sanitize())
	require.NoError(t, err)
}

func (c *localPGCluster) setupRoles(t *testing.T, dbName, initRole, appRole string) {
	t.Helper()

	admin := c.connect(t, "postgres", dbName)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	stmts := []string{
		"CREATE ROLE " + pgx.Identifier{initRole}.Sanitize() + " LOGIN",
		"CREATE ROLE " + pgx.Identifier{appRole}.Sanitize() + " LOGIN",
		"REVOKE ALL ON SCHEMA public FROM PUBLIC",
		"REVOKE CREATE ON DATABASE " + pgx.Identifier{dbName}.Sanitize() + " FROM PUBLIC",
		"GRANT CONNECT ON DATABASE " + pgx.Identifier{dbName}.Sanitize() + " TO " + pgx.Identifier{initRole}.Sanitize() + ", " + pgx.Identifier{appRole}.Sanitize(),
		"GRANT USAGE, CREATE ON SCHEMA public TO " + pgx.Identifier{initRole}.Sanitize(),
		"GRANT USAGE ON SCHEMA public TO " + pgx.Identifier{appRole}.Sanitize(),
	}

	for _, stmt := range stmts {
		_, err := admin.Exec(ctx, stmt)
		require.NoError(t, err, stmt)
	}
}

func (c *localPGCluster) grantAppCRUD(t *testing.T, dbName, appRole string) {
	t.Helper()

	admin := c.connect(t, "postgres", dbName)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	_, err := admin.Exec(ctx, "GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.notices TO "+pgx.Identifier{appRole}.Sanitize())
	require.NoError(t, err)

	_, err = admin.Exec(ctx, "GRANT USAGE ON SEQUENCE public.notices_id_seq TO "+pgx.Identifier{appRole}.Sanitize())
	require.NoError(t, err)
}

func TestNoticeSchemaNilGuards(t *testing.T) {
	t.Parallel()

	var nilData *data.Data

	require.Error(t, nilData.EnsureNotices(t.Context()))
	require.Error(t, (&data.Data{}).EnsureNotices(t.Context()))
	require.Error(t, data.InitNoticeSchema(t.Context(), nil))
	require.Error(t, data.VerifyNoticeSchema(t.Context(), nil))
}

func TestNoticeSchemaLifecycleAndRestrictedRepos(t *testing.T) {
	t.Parallel()

	cluster := startLocalPG(t)
	ctx := t.Context()

	t.Run("missing_init_repeat_verify_repos_and_revocations", func(t *testing.T) {
		t.Parallel()

		const (
			dbName   = "notice_lifecycle"
			initRole = "notice_init_lc"
			appRole  = "notice_app_lc"
		)

		cluster.createIsolatedDB(t, dbName)
		cluster.setupRoles(t, dbName, initRole, appRole)

		// Missing table: verify fails, restricted repos fail startup and create no table.
		appConn := cluster.connect(t, appRole, dbName)
		require.Error(t, data.VerifyNoticeSchema(ctx, appConn))

		pdbMissing, cleanupMissing, err := pg.NewDBSimple(cluster.dsn(appRole, dbName), dbName)
		require.NoError(t, err)
		defer cleanupMissing()

		missingStore := &data.Data{Pdb: pdbMissing}
		_, err = httpdata.NewNoticeData(missingStore, slog.New(slog.DiscardHandler))
		require.Error(t, err)
		_, err = admindata.NewNoticeData(missingStore, slog.New(slog.DiscardHandler))
		require.Error(t, err)

		// Confirm startup failure did not create public.notices.
		superConn := cluster.connect(t, "postgres", dbName)

		var exists bool

		require.NoError(t, superConn.QueryRow(ctx, "SELECT to_regclass('public.notices') IS NOT NULL").Scan(&exists))
		require.False(t, exists)

		// Restricted role cannot init when missing.
		require.Error(t, data.InitNoticeSchema(ctx, appConn))

		// Explicit init by initRole succeeds.
		initConn := cluster.connect(t, initRole, dbName)
		require.NoError(t, data.InitNoticeSchema(ctx, initConn))

		// Grant only runtime CRUD + sequence USAGE (no CREATE).
		cluster.grantAppCRUD(t, dbName, appRole)

		// Verify does not consume sequence values.
		var (
			lastVal  int64
			isCalled bool
		)

		require.NoError(t, superConn.QueryRow(ctx, "SELECT last_value, is_called FROM public.notices_id_seq").Scan(&lastVal, &isCalled))
		require.Equal(t, int64(1), lastVal)
		require.False(t, isCalled)

		for range 5 {
			require.NoError(t, data.VerifyNoticeSchema(ctx, appConn))
		}

		require.NoError(t, superConn.QueryRow(ctx, "SELECT last_value, is_called FROM public.notices_id_seq").Scan(&lastVal, &isCalled))
		require.Equal(t, int64(1), lastVal)
		require.False(t, isCalled)

		// Verify works even with empty search_path.
		emptyPathConn := cluster.connect(t, appRole, dbName, "search_path", "")
		require.NoError(t, data.VerifyNoticeSchema(ctx, emptyPathConn))

		// Restricted role still cannot CREATE TABLE in public.
		_, err = appConn.Exec(ctx, "CREATE TABLE public.forbidden_table (id INT)")
		require.Error(t, err)
		require.Error(t, data.InitNoticeSchema(ctx, appConn))

		// Both repositories share the same read-only verify and perform full CRUD
		// with sequence generation, even when search_path points to another schema.
		_, err = superConn.Exec(ctx, "CREATE SCHEMA shadow_schema; GRANT USAGE ON SCHEMA shadow_schema TO "+appRole)
		require.NoError(t, err)

		pdbApp, cleanupApp, err := pg.NewDBSimple(cluster.dsn(appRole, dbName, "search_path", "shadow_schema"), dbName)
		require.NoError(t, err)
		defer cleanupApp()

		store := &data.Data{Pdb: pdbApp}
		httpRepo, err := httpdata.NewNoticeData(store, slog.New(slog.DiscardHandler))
		require.NoError(t, err)
		adminRepo, err := admindata.NewNoticeData(store, slog.New(slog.DiscardHandler))
		require.NoError(t, err)

		now := time.Now().UTC().Truncate(time.Microsecond)
		item := &adminbiz.Notice{
			Title:     "first-notice",
			Content:   "hello-public-notices",
			Sort:      10,
			StartTime: now.Add(-time.Hour),
			EndTime:   now.Add(time.Hour),
		}
		require.NoError(t, adminRepo.Insert(ctx, item))
		require.Equal(t, int64(1), item.Id)

		// Repeated init preserves existing data.
		require.NoError(t, data.InitNoticeSchema(ctx, initConn))

		got, err := adminRepo.GetById(ctx, item.Id)
		require.NoError(t, err)
		require.Equal(t, "first-notice", got.Title)

		list, err := adminRepo.GetList(ctx, 0, 10)
		require.NoError(t, err)
		require.Len(t, list, 1)

		count, err := adminRepo.Count(ctx)
		require.NoError(t, err)
		require.Equal(t, int64(1), count)

		pubList, err := httpRepo.NoticeList(ctx, now)
		require.NoError(t, err)
		require.Len(t, pubList, 1)
		require.Equal(t, "first-notice", pubList[0].Title)

		item.Title = "updated-notice"
		require.NoError(t, adminRepo.UpdateById(ctx, item))

		got, err = adminRepo.GetById(ctx, item.Id)
		require.NoError(t, err)
		require.Equal(t, "updated-notice", got.Title)

		require.NoError(t, adminRepo.DeleteById(ctx, item.Id))

		count, err = adminRepo.Count(ctx)
		require.NoError(t, err)
		require.Zero(t, count)

		// Per-privilege revocation checks.
		revocations := []struct {
			name   string
			revoke string
			grant  string
		}{
			{
				name:   "select",
				revoke: "REVOKE SELECT ON TABLE public.notices FROM " + appRole,
				grant:  "GRANT SELECT ON TABLE public.notices TO " + appRole,
			},
			{
				name:   "insert",
				revoke: "REVOKE INSERT ON TABLE public.notices FROM " + appRole,
				grant:  "GRANT INSERT ON TABLE public.notices TO " + appRole,
			},
			{
				name:   "update",
				revoke: "REVOKE UPDATE ON TABLE public.notices FROM " + appRole,
				grant:  "GRANT UPDATE ON TABLE public.notices TO " + appRole,
			},
			{
				name:   "delete",
				revoke: "REVOKE DELETE ON TABLE public.notices FROM " + appRole,
				grant:  "GRANT DELETE ON TABLE public.notices TO " + appRole,
			},
			{
				name:   "sequence_usage",
				revoke: "REVOKE USAGE ON SEQUENCE public.notices_id_seq FROM " + appRole,
				grant:  "GRANT USAGE ON SEQUENCE public.notices_id_seq TO " + appRole,
			},
			{
				name:   "schema_usage",
				revoke: "REVOKE USAGE ON SCHEMA public FROM " + appRole,
				grant:  "GRANT USAGE ON SCHEMA public TO " + appRole,
			},
		}

		for _, tc := range revocations {
			_, err = superConn.Exec(ctx, tc.revoke)
			require.NoError(t, err, tc.name)
			require.Error(t, data.VerifyNoticeSchema(ctx, appConn), "expected verify failure when revoking %s", tc.name)

			_, err = superConn.Exec(ctx, tc.grant)
			require.NoError(t, err, tc.name)
			require.NoError(t, data.VerifyNoticeSchema(ctx, appConn), "expected verify success after restoring %s", tc.name)
		}
	})

	t.Run("concurrent_init", func(t *testing.T) {
		t.Parallel()

		const (
			dbName   = "notice_concurrent"
			initRole = "notice_init_cc"
			appRole  = "notice_app_cc"
		)

		cluster.createIsolatedDB(t, dbName)
		cluster.setupRoles(t, dbName, initRole, appRole)

		const workers = 6

		start := make(chan struct{})
		errs := make(chan error, workers)

		var wg sync.WaitGroup

		for range workers {
			conn := cluster.connect(t, initRole, dbName)

			wg.Go(func() {
				<-start
				errs <- data.InitNoticeSchema(ctx, conn)
			})
		}

		close(start)
		wg.Wait()
		close(errs)

		for err := range errs {
			require.NoError(t, err)
		}

		cluster.grantAppCRUD(t, dbName, appRole)
		appConn := cluster.connect(t, appRole, dbName)
		require.NoError(t, data.VerifyNoticeSchema(ctx, appConn))
	})

	t.Run("compatible_extra_optional_column_and_custom_sequence", func(t *testing.T) {
		t.Parallel()

		const (
			dbName   = "notice_custom_seq"
			initRole = "notice_init_cs"
			appRole  = "notice_app_cs"
		)

		cluster.createIsolatedDB(t, dbName)
		cluster.setupRoles(t, dbName, initRole, appRole)

		superConn := cluster.connect(t, "postgres", dbName)
		_, err := superConn.Exec(ctx, `
			CREATE SEQUENCE public.custom_notice_id_seq AS BIGINT;
			CREATE SEQUENCE public.notices_id_seq AS BIGINT;
			CREATE TABLE public.notices (
				id BIGINT PRIMARY KEY DEFAULT nextval('public.custom_notice_id_seq'::regclass),
				title TEXT NOT NULL,
				content TEXT NOT NULL,
				sort BIGINT NOT NULL DEFAULT 0,
				start_time TIMESTAMPTZ NOT NULL,
				end_time TIMESTAMPTZ NOT NULL,
				created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
				updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
				legacy_optional TEXT,
				legacy_defaulted TEXT NOT NULL DEFAULT 'ok'
			);
			INSERT INTO public.notices (title, content, sort, start_time, end_time)
			VALUES ('existing', 'preserved', 1, NOW(), NOW());
		`)
		require.NoError(t, err)

		// Init accepts compatible table without touching existing data.
		initConn := cluster.connect(t, initRole, dbName)
		require.NoError(t, data.InitNoticeSchema(ctx, initConn))

		// Grant CRUD and USAGE only on unrelated notices_id_seq -> verify MUST FAIL!
		cluster.grantAppCRUD(t, dbName, appRole)
		appConn := cluster.connect(t, appRole, dbName)
		require.Error(t, data.VerifyNoticeSchema(ctx, appConn))

		// Grant USAGE on the actual associated sequence -> verify MUST PASS!
		_, err = superConn.Exec(ctx, "GRANT USAGE ON SEQUENCE public.custom_notice_id_seq TO "+appRole)
		require.NoError(t, err)
		require.NoError(t, data.VerifyNoticeSchema(ctx, appConn))

		// Verify existing row is still intact.
		var title string

		require.NoError(t, superConn.QueryRow(ctx, "SELECT title FROM public.notices WHERE id = 1").Scan(&title))
		require.Equal(t, "existing", title)
	})

	t.Run("compatible_identity_column", func(t *testing.T) {
		t.Parallel()

		const (
			dbName   = "notice_identity"
			initRole = "notice_init_id"
			appRole  = "notice_app_id"
		)

		cluster.createIsolatedDB(t, dbName)
		cluster.setupRoles(t, dbName, initRole, appRole)

		superConn := cluster.connect(t, "postgres", dbName)
		_, err := superConn.Exec(ctx, `
			CREATE TABLE public.notices (
				id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
				title TEXT NOT NULL,
				content TEXT NOT NULL,
				sort BIGINT NOT NULL DEFAULT 0,
				start_time TIMESTAMPTZ NOT NULL,
				end_time TIMESTAMPTZ NOT NULL,
				created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
				updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
			);
		`)
		require.NoError(t, err)

		initConn := cluster.connect(t, initRole, dbName)
		require.NoError(t, data.InitNoticeSchema(ctx, initConn))

		_, err = superConn.Exec(ctx, "GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.notices TO "+appRole)
		require.NoError(t, err)

		appConn := cluster.connect(t, appRole, dbName)
		require.Error(t, data.VerifyNoticeSchema(ctx, appConn))

		_, err = superConn.Exec(ctx, "GRANT USAGE ON SEQUENCE public.notices_id_seq TO "+appRole)
		require.NoError(t, err)
		require.NoError(t, data.VerifyNoticeSchema(ctx, appConn))
	})

	t.Run("incompatible_legacy_tables_rejected_and_preserved", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name      string
			setupSQL  string
			checkSQL  string
			wantValue string
		}{
			{
				name: "legacy_four_columns",
				setupSQL: `
					CREATE TABLE public.notices (
						title TEXT NOT NULL,
						content TEXT NOT NULL,
						start_time TIMESTAMPTZ NOT NULL,
						end_time TIMESTAMPTZ NOT NULL
					);
					INSERT INTO public.notices VALUES ('old-title', 'old-body', NOW(), NOW());
				`,
				checkSQL:  "SELECT title FROM public.notices",
				wantValue: "old-title",
			},
			{
				name: "view_instead_of_table",
				setupSQL: `
					CREATE TABLE public.backing_notices (
						id BIGINT,
						title TEXT
					);
					INSERT INTO public.backing_notices VALUES (1, 'view-sentinel');
					CREATE VIEW public.notices AS SELECT id, title FROM public.backing_notices;
				`,
				checkSQL:  "SELECT title FROM public.notices",
				wantValue: "view-sentinel",
			},
			{
				name: "wrong_column_type",
				setupSQL: `
					CREATE TABLE public.notices (
						id BIGSERIAL PRIMARY KEY,
						title TEXT NOT NULL,
						content TEXT NOT NULL,
						sort INTEGER NOT NULL DEFAULT 0,
						start_time TIMESTAMPTZ NOT NULL,
						end_time TIMESTAMPTZ NOT NULL,
						created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
						updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
					);
					INSERT INTO public.notices (title, content, start_time, end_time) VALUES ('wrong-type', 'body', NOW(), NOW());
				`,
				checkSQL:  "SELECT title FROM public.notices",
				wantValue: "wrong-type",
			},
			{
				name: "nullable_required_column",
				setupSQL: `
					CREATE TABLE public.notices (
						id BIGSERIAL PRIMARY KEY,
						title TEXT,
						content TEXT NOT NULL,
						sort BIGINT NOT NULL DEFAULT 0,
						start_time TIMESTAMPTZ NOT NULL,
						end_time TIMESTAMPTZ NOT NULL,
						created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
						updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
					);
					INSERT INTO public.notices (title, content, start_time, end_time) VALUES ('nullable-col', 'body', NOW(), NOW());
				`,
				checkSQL:  "SELECT title FROM public.notices",
				wantValue: "nullable-col",
			},
			{
				name: "missing_primary_key",
				setupSQL: `
					CREATE TABLE public.notices (
						id BIGSERIAL NOT NULL,
						title TEXT NOT NULL,
						content TEXT NOT NULL,
						sort BIGINT NOT NULL DEFAULT 0,
						start_time TIMESTAMPTZ NOT NULL,
						end_time TIMESTAMPTZ NOT NULL,
						created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
						updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
					);
					INSERT INTO public.notices (title, content, start_time, end_time) VALUES ('no-pk', 'body', NOW(), NOW());
				`,
				checkSQL:  "SELECT title FROM public.notices",
				wantValue: "no-pk",
			},
			{
				name: "composite_primary_key",
				setupSQL: `
					CREATE TABLE public.notices (
						id BIGSERIAL NOT NULL,
						title TEXT NOT NULL,
						content TEXT NOT NULL,
						sort BIGINT NOT NULL DEFAULT 0,
						start_time TIMESTAMPTZ NOT NULL,
						end_time TIMESTAMPTZ NOT NULL,
						created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
						updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
						PRIMARY KEY (id, title)
					);
					INSERT INTO public.notices (title, content, start_time, end_time) VALUES ('comp-pk', 'body', NOW(), NOW());
				`,
				checkSQL:  "SELECT title FROM public.notices",
				wantValue: "comp-pk",
			},
			{
				name: "id_missing_default",
				setupSQL: `
					CREATE TABLE public.notices (
						id BIGINT PRIMARY KEY,
						title TEXT NOT NULL,
						content TEXT NOT NULL,
						sort BIGINT NOT NULL DEFAULT 0,
						start_time TIMESTAMPTZ NOT NULL,
						end_time TIMESTAMPTZ NOT NULL,
						created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
						updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
					);
					INSERT INTO public.notices (id, title, content, start_time, end_time) VALUES (9, 'no-default', 'body', NOW(), NOW());
				`,
				checkSQL:  "SELECT title FROM public.notices",
				wantValue: "no-default",
			},
			{
				name: "id_static_default_despite_owned_sequence",
				setupSQL: `
					CREATE TABLE public.notices (
						id BIGSERIAL PRIMARY KEY,
						title TEXT NOT NULL,
						content TEXT NOT NULL,
						sort BIGINT NOT NULL DEFAULT 0,
						start_time TIMESTAMPTZ NOT NULL,
						end_time TIMESTAMPTZ NOT NULL,
						created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
						updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
					);
					ALTER TABLE public.notices ALTER COLUMN id SET DEFAULT 1;
					INSERT INTO public.notices (id, title, content, start_time, end_time) VALUES (7, 'static-def', 'body', NOW(), NOW());
				`,
				checkSQL:  "SELECT title FROM public.notices",
				wantValue: "static-def",
			},
			{
				name: "extra_required_column_without_default",
				setupSQL: `
					CREATE TABLE public.notices (
						id BIGSERIAL PRIMARY KEY,
						title TEXT NOT NULL,
						content TEXT NOT NULL,
						sort BIGINT NOT NULL DEFAULT 0,
						start_time TIMESTAMPTZ NOT NULL,
						end_time TIMESTAMPTZ NOT NULL,
						created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
						updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
						extra_required TEXT NOT NULL
					);
					INSERT INTO public.notices (title, content, start_time, end_time, extra_required)
					VALUES ('extra-req', 'body', NOW(), NOW(), 'must-keep');
				`,
				checkSQL:  "SELECT title FROM public.notices",
				wantValue: "extra-req",
			},
			{
				name: "extra_required_column_null_default",
				setupSQL: `
					CREATE TABLE public.notices (
						id BIGSERIAL PRIMARY KEY,
						title TEXT NOT NULL,
						content TEXT NOT NULL,
						sort BIGINT NOT NULL DEFAULT 0,
						start_time TIMESTAMPTZ NOT NULL,
						end_time TIMESTAMPTZ NOT NULL,
						created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
						updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
						extra_required TEXT NOT NULL DEFAULT NULL
					);
					INSERT INTO public.notices (title, content, start_time, end_time, extra_required)
					VALUES ('extra-null-def', 'body', NOW(), NOW(), 'must-keep');
				`,
				checkSQL:  "SELECT title FROM public.notices",
				wantValue: "extra-null-def",
			},
			{
				name: "extra_required_domain_without_default",
				setupSQL: `
					CREATE DOMAIN public.required_text AS TEXT NOT NULL;
					CREATE TABLE public.notices (
						id BIGSERIAL PRIMARY KEY,
						title TEXT NOT NULL,
						content TEXT NOT NULL,
						sort BIGINT NOT NULL DEFAULT 0,
						start_time TIMESTAMPTZ NOT NULL,
						end_time TIMESTAMPTZ NOT NULL,
						created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
						updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
						extra_dom public.required_text
					);
					INSERT INTO public.notices (title, content, start_time, end_time, extra_dom)
					VALUES ('extra-dom', 'body', NOW(), NOW(), 'must-keep');
				`,
				checkSQL:  "SELECT title FROM public.notices",
				wantValue: "extra-dom",
			},
			{
				name: "extra_nested_required_domain_without_default",
				setupSQL: `
					CREATE DOMAIN public.base_required_text AS TEXT NOT NULL;
					CREATE DOMAIN public.nested_required_text AS public.base_required_text;
					CREATE TABLE public.notices (
						id BIGSERIAL PRIMARY KEY,
						title TEXT NOT NULL,
						content TEXT NOT NULL,
						sort BIGINT NOT NULL DEFAULT 0,
						start_time TIMESTAMPTZ NOT NULL,
						end_time TIMESTAMPTZ NOT NULL,
						created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
						updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
						extra_nested public.nested_required_text
					);
					INSERT INTO public.notices (title, content, start_time, end_time, extra_nested)
					VALUES ('extra-nested-dom', 'body', NOW(), NOW(), 'must-keep');
				`,
				checkSQL:  "SELECT title FROM public.notices",
				wantValue: "extra-nested-dom",
			},
			{
				name: "extra_nested_domain_null_default_override",
				setupSQL: `
					CREATE DOMAIN public.base_default_text AS TEXT NOT NULL DEFAULT 'base-ok';
					CREATE DOMAIN public.nested_null_text AS public.base_default_text DEFAULT NULL;
					CREATE TABLE public.notices (
						id BIGSERIAL PRIMARY KEY,
						title TEXT NOT NULL,
						content TEXT NOT NULL,
						sort BIGINT NOT NULL DEFAULT 0,
						start_time TIMESTAMPTZ NOT NULL,
						end_time TIMESTAMPTZ NOT NULL,
						created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
						updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
						extra_nested public.nested_null_text
					);
					INSERT INTO public.notices (title, content, start_time, end_time, extra_nested)
					VALUES ('extra-nested-null', 'body', NOW(), NOW(), 'must-keep');
				`,
				checkSQL:  "SELECT title FROM public.notices",
				wantValue: "extra-nested-null",
			},
			{
				name: "extra_domain_check_without_default",
				setupSQL: `
					CREATE DOMAIN public.reqcheck AS TEXT CHECK (VALUE IS NOT NULL);
					CREATE TABLE public.notices (
						id BIGSERIAL PRIMARY KEY,
						title TEXT NOT NULL,
						content TEXT NOT NULL,
						sort BIGINT NOT NULL DEFAULT 0,
						start_time TIMESTAMPTZ NOT NULL,
						end_time TIMESTAMPTZ NOT NULL,
						created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
						updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
						extra_dom_check public.reqcheck
					);
					INSERT INTO public.notices (title, content, start_time, end_time, extra_dom_check)
					VALUES ('extra-dom-check', 'body', NOW(), NOW(), 'must-keep');
				`,
				checkSQL:  "SELECT title FROM public.notices",
				wantValue: "extra-dom-check",
			},
			{
				name: "extra_column_check_without_default",
				setupSQL: `
					CREATE TABLE public.notices (
						id BIGSERIAL PRIMARY KEY,
						title TEXT NOT NULL,
						content TEXT NOT NULL,
						sort BIGINT NOT NULL DEFAULT 0,
						start_time TIMESTAMPTZ NOT NULL,
						end_time TIMESTAMPTZ NOT NULL,
						created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
						updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
						extra_col_check TEXT CHECK (extra_col_check IS NOT NULL)
					);
					INSERT INTO public.notices (title, content, start_time, end_time, extra_col_check)
					VALUES ('extra-col-check', 'body', NOW(), NOW(), 'must-keep');
				`,
				checkSQL:  "SELECT title FROM public.notices",
				wantValue: "extra-col-check",
			},
		}

		for i, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				dbName := fmt.Sprintf("notice_bad_%d", i)
				initRole := fmt.Sprintf("notice_init_b%d", i)
				appRole := fmt.Sprintf("notice_app_b%d", i)

				cluster.createIsolatedDB(t, dbName)
				cluster.setupRoles(t, dbName, initRole, appRole)

				superConn := cluster.connect(t, "postgres", dbName)
				_, err := superConn.Exec(ctx, tc.setupSQL)
				require.NoError(t, err)

				// Both init and verify must reject the incompatible public.notices table.
				initConn := cluster.connect(t, initRole, dbName)
				require.Error(t, data.InitNoticeSchema(ctx, initConn))
				require.Error(t, data.VerifyNoticeSchema(ctx, superConn))

				// Existing legacy rows remain completely intact.
				var got string

				require.NoError(t, superConn.QueryRow(ctx, tc.checkSQL).Scan(&got))
				require.Equal(t, tc.wantValue, got)
			})
		}
	})

	t.Run("non_public_schema_table_not_accepted_by_verify", func(t *testing.T) {
		t.Parallel()

		const (
			dbName   = "notice_non_public"
			initRole = "notice_init_np"
			appRole  = "notice_app_np"
		)

		cluster.createIsolatedDB(t, dbName)
		cluster.setupRoles(t, dbName, initRole, appRole)

		superConn := cluster.connect(t, "postgres", dbName)
		_, err := superConn.Exec(ctx, `
			CREATE SCHEMA other_ns;
			CREATE TABLE other_ns.notices (
				id BIGSERIAL PRIMARY KEY,
				title TEXT NOT NULL,
				content TEXT NOT NULL,
				sort BIGINT NOT NULL DEFAULT 0,
				start_time TIMESTAMPTZ NOT NULL,
				end_time TIMESTAMPTZ NOT NULL,
				created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
				updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
			);
			INSERT INTO other_ns.notices (title, content, start_time, end_time)
			VALUES ('other-only', 'body', NOW(), NOW());
			GRANT USAGE ON SCHEMA other_ns TO `+appRole+`;
			GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE other_ns.notices TO `+appRole+`;
			GRANT USAGE ON SEQUENCE other_ns.notices_id_seq TO `+appRole+`;
		`)
		require.NoError(t, err)

		// Even when search_path points at other_ns, verify rejects because public.notices is missing.
		appConn := cluster.connect(t, appRole, dbName, "search_path", "other_ns")
		require.Error(t, data.VerifyNoticeSchema(ctx, appConn))

		var title string

		require.NoError(t, superConn.QueryRow(ctx, "SELECT title FROM other_ns.notices").Scan(&title))
		require.Equal(t, "other-only", title)
	})

	t.Run("extra_domain_columns_recovery_and_compatibility", func(t *testing.T) {
		t.Parallel()

		const (
			dbName   = "notice_domain_recovery"
			initRole = "notice_init_dr"
			appRole  = "notice_app_dr"
		)

		cluster.createIsolatedDB(t, dbName)
		cluster.setupRoles(t, dbName, initRole, appRole)

		superConn := cluster.connect(t, "postgres", dbName)
		_, err := superConn.Exec(ctx, `
			CREATE DOMAIN public.required_text AS TEXT NOT NULL;
			CREATE DOMAIN public.base_nested_text AS TEXT NOT NULL;
			CREATE DOMAIN public.nested_required_text AS public.base_nested_text;
			CREATE DOMAIN public.base_inherited_text AS TEXT NOT NULL DEFAULT 'inherited-default';
			CREATE DOMAIN public.nested_inherited_text AS public.base_inherited_text;
			CREATE TABLE public.notices (
				id BIGSERIAL PRIMARY KEY,
				title TEXT NOT NULL,
				content TEXT NOT NULL,
				sort BIGINT NOT NULL DEFAULT 0,
				start_time TIMESTAMPTZ NOT NULL,
				end_time TIMESTAMPTZ NOT NULL,
				created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
				updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
				extra_dom public.required_text,
				extra_nested public.nested_required_text,
				extra_inherited public.nested_inherited_text
			);
		`)
		require.NoError(t, err)

		cluster.grantAppCRUD(t, dbName, appRole)

		initConn := cluster.connect(t, initRole, dbName)
		appConn := cluster.connect(t, appRole, dbName)

		// Without defaults on required domains, init, verify, and both repos must reject.
		require.Error(t, data.InitNoticeSchema(ctx, initConn))
		require.Error(t, data.VerifyNoticeSchema(ctx, appConn))

		pdbFail, cleanupFail, err := pg.NewDBSimple(cluster.dsn(appRole, dbName), dbName)
		require.NoError(t, err)
		defer cleanupFail()

		failStore := &data.Data{Pdb: pdbFail}
		_, err = httpdata.NewNoticeData(failStore, slog.New(slog.DiscardHandler))
		require.Error(t, err)
		_, err = admindata.NewNoticeData(failStore, slog.New(slog.DiscardHandler))
		require.Error(t, err)

		// Setting only one domain default still rejects because nested_required_text has no default.
		_, err = superConn.Exec(ctx, "ALTER DOMAIN public.required_text SET DEFAULT 'dom-default'")
		require.NoError(t, err)
		require.Error(t, data.InitNoticeSchema(ctx, initConn))
		require.Error(t, data.VerifyNoticeSchema(ctx, appConn))

		// Adding a default to base_nested_text AFTER nested_required_text was created does
		// not populate nested_required_text's own default in PostgreSQL, so it must still reject.
		_, err = superConn.Exec(ctx, "ALTER DOMAIN public.base_nested_text SET DEFAULT 'late-base-default'")
		require.NoError(t, err)
		require.Error(t, data.InitNoticeSchema(ctx, initConn))
		require.Error(t, data.VerifyNoticeSchema(ctx, appConn))

		// Recovery via nested domain's own default makes all domain columns valid for real CRUD,
		// alongside nested_inherited_text which inherited its default at CREATE DOMAIN time.
		_, err = superConn.Exec(ctx, "ALTER DOMAIN public.nested_required_text SET DEFAULT 'nested-default'")
		require.NoError(t, err)
		require.NoError(t, data.InitNoticeSchema(ctx, initConn))
		require.NoError(t, data.VerifyNoticeSchema(ctx, appConn))

		pdbOK, cleanupOK, err := pg.NewDBSimple(cluster.dsn(appRole, dbName), dbName)
		require.NoError(t, err)
		defer cleanupOK()

		okStore := &data.Data{Pdb: pdbOK}
		httpRepo, err := httpdata.NewNoticeData(okStore, slog.New(slog.DiscardHandler))
		require.NoError(t, err)
		adminRepo, err := admindata.NewNoticeData(okStore, slog.New(slog.DiscardHandler))
		require.NoError(t, err)

		now := time.Now().UTC().Truncate(time.Microsecond)
		first := &adminbiz.Notice{
			Title:     "domain-default-insert",
			Content:   "body",
			Sort:      1,
			StartTime: now.Add(-time.Hour),
			EndTime:   now.Add(time.Hour),
		}
		require.NoError(t, adminRepo.Insert(ctx, first))

		var gotDom, gotNested, gotInherited string

		require.NoError(t, superConn.QueryRow(
			ctx,
			"SELECT extra_dom, extra_nested, extra_inherited FROM public.notices WHERE id = $1",
			first.Id,
		).Scan(&gotDom, &gotNested, &gotInherited))
		require.Equal(t, "dom-default", gotDom)
		require.Equal(t, "nested-default", gotNested)
		require.Equal(t, "inherited-default", gotInherited)

		pubList, err := httpRepo.NoticeList(ctx, now)
		require.NoError(t, err)
		require.Len(t, pubList, 1)

		// Overriding the nested domain default with NULL must be rejected again.
		_, err = superConn.Exec(ctx, "ALTER DOMAIN public.nested_required_text SET DEFAULT NULL")
		require.NoError(t, err)
		require.Error(t, data.InitNoticeSchema(ctx, initConn))
		require.Error(t, data.VerifyNoticeSchema(ctx, appConn))

		// Recovering with a non-null column default overrides domain NULL default,
		// and a literal string 'NULL' default on domain is accepted as a valid non-null constant.
		_, err = superConn.Exec(ctx, "ALTER DOMAIN public.required_text SET DEFAULT 'NULL'")
		require.NoError(t, err)
		_, err = superConn.Exec(ctx, "ALTER TABLE public.notices ALTER COLUMN extra_nested SET DEFAULT 'col-default'")
		require.NoError(t, err)
		require.NoError(t, data.InitNoticeSchema(ctx, initConn))
		require.NoError(t, data.VerifyNoticeSchema(ctx, appConn))

		second := &adminbiz.Notice{
			Title:     "column-default-insert",
			Content:   "body2",
			Sort:      2,
			StartTime: now.Add(-time.Hour),
			EndTime:   now.Add(time.Hour),
		}
		require.NoError(t, adminRepo.Insert(ctx, second))

		require.NoError(t, superConn.QueryRow(
			ctx,
			"SELECT extra_dom, extra_nested, extra_inherited FROM public.notices WHERE id = $1",
			second.Id,
		).Scan(&gotDom, &gotNested, &gotInherited))
		require.Equal(t, "NULL", gotDom)
		require.Equal(t, "col-default", gotNested)
		require.Equal(t, "inherited-default", gotInherited)

		// Extra columns constrained by a domain CHECK or column CHECK without a default
		// are conservatively rejected and recover once a usable non-null default is added.
		_, err = superConn.Exec(ctx, `
			CREATE DOMAIN public.reqcheck AS TEXT CHECK (VALUE IS NOT NULL);
			ALTER TABLE public.notices ADD COLUMN extra_dom_check public.reqcheck DEFAULT 'backfill';
			ALTER TABLE public.notices ALTER COLUMN extra_dom_check DROP DEFAULT;
			ALTER TABLE public.notices ADD COLUMN extra_col_check TEXT CHECK (extra_col_check IS NOT NULL) DEFAULT 'backfill';
			ALTER TABLE public.notices ALTER COLUMN extra_col_check DROP DEFAULT;
		`)
		require.NoError(t, err)
		require.Error(t, data.InitNoticeSchema(ctx, initConn))
		require.Error(t, data.VerifyNoticeSchema(ctx, appConn))

		// Restoring only the domain CHECK default still fails because extra_col_check has no default.
		_, err = superConn.Exec(ctx, "ALTER DOMAIN public.reqcheck SET DEFAULT 'dom-check-default'")
		require.NoError(t, err)
		require.Error(t, data.InitNoticeSchema(ctx, initConn))
		require.Error(t, data.VerifyNoticeSchema(ctx, appConn))

		// Restoring extra_col_check default recovers init, verify, and real restricted-role CRUD.
		_, err = superConn.Exec(ctx, "ALTER TABLE public.notices ALTER COLUMN extra_col_check SET DEFAULT 'col-check-default'")
		require.NoError(t, err)
		require.NoError(t, data.InitNoticeSchema(ctx, initConn))
		require.NoError(t, data.VerifyNoticeSchema(ctx, appConn))

		third := &adminbiz.Notice{
			Title:     "check-default-insert",
			Content:   "body3",
			Sort:      3,
			StartTime: now.Add(-time.Hour),
			EndTime:   now.Add(time.Hour),
		}
		require.NoError(t, adminRepo.Insert(ctx, third))

		var gotDomCheck, gotColCheck string

		require.NoError(t, superConn.QueryRow(
			ctx,
			"SELECT extra_dom_check, extra_col_check FROM public.notices WHERE id = $1",
			third.Id,
		).Scan(&gotDomCheck, &gotColCheck))
		require.Equal(t, "dom-check-default", gotDomCheck)
		require.Equal(t, "col-check-default", gotColCheck)
	})
}
