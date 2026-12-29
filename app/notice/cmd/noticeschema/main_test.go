package main

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func TestCLIRejectsBadArgsAndStdinAndRedactsSecrets(t *testing.T) {
	t.Parallel()

	const (
		credMarker = "synthetic-notice-pw-marker"
		userMarker = "synthetic-notice-user-marker"
		dbMarker   = "synthetic-notice-db-marker"
		hostMarker = "synthetic-notice-host-marker"
	)

	badArgsCases := []struct {
		name string
		args []string
	}{
		{"empty", nil},
		{"extra_arg", []string{"init", "extra"}},
		{"mixed_commands", []string{"init", "verify"}},
		{"flag_help", []string{"-h"}},
		{"flag_long_help", []string{"--help"}},
		{"mixed_flag", []string{"verify", "-v"}},
		{"flag_prefix", []string{"-init"}},
		{"double_dash", []string{"--", "init"}},
		{"unknown_cmd", []string{"migrate"}},
		{"uppercase_cmd", []string{"INIT"}},
	}

	for _, tc := range badArgsCases {
		t.Run("args_"+tc.name, func(t *testing.T) {
			t.Parallel()

			var stdout, stderr bytes.Buffer

			dsn := fmt.Sprintf("postgres://%s:%s@%s:5432/%s\n", userMarker, credMarker, hostMarker, dbMarker)
			code := run(t.Context(), tc.args, strings.NewReader(dsn), &stdout, &stderr)
			require.Equal(t, 1, code)
			require.Empty(t, stdout.String())
			require.Equal(t, "notice schema command failed\n", stderr.String())
			assertNoSecrets(t, stdout.String(), stderr.String(), credMarker, userMarker, dbMarker, hostMarker)
		})
	}

	oversized := "postgres://" + userMarker + ":" + credMarker + "@localhost:5432/" + dbMarker + "?" + strings.Repeat("a", maxDSNBytes)

	badDSNCases := []struct {
		name  string
		stdin string
	}{
		{"empty", ""},
		{"newline_only", "\n"},
		{"whitespace_only", "   \n"},
		{"multiline_two_dsns", "postgres://" + userMarker + ":" + credMarker + "@localhost/db\npostgres://u@localhost/db\n"},
		{"trailing_blank_line", "postgres://" + userMarker + ":" + credMarker + "@localhost/db\n\n"},
		{"cr_separated", "postgres://" + userMarker + ":" + credMarker + "@localhost/db\rpostgres://u@localhost/db"},
		{"nul_byte", "postgres://" + userMarker + ":" + credMarker + "@localhost/db\x00"},
		{"oversized", oversized},
		{"uri_missing_dbname", "postgres://" + userMarker + ":" + credMarker + "@" + hostMarker + ":5432"},
		{"uri_empty_path", "postgres://" + userMarker + ":" + credMarker + "@" + hostMarker + ":5432/"},
		{"uri_empty_query_dbname", "postgres://" + userMarker + ":" + credMarker + "@" + hostMarker + ":5432/?dbname="},
		{"uri_conflicting_dbname", "postgres://" + userMarker + ":" + credMarker + "@" + hostMarker + ":5432/" + dbMarker + "?dbname=other"},
		{"uri_nested_path", "postgres://" + userMarker + ":" + credMarker + "@" + hostMarker + ":5432/" + dbMarker + "/extra"},
		{"kv_missing_dbname", "host=/tmp/" + hostMarker + " user=" + userMarker + " password=" + credMarker},
		{"kv_empty_dbname", "host=/tmp/" + hostMarker + " user=" + userMarker + " dbname=''"},
		{"kv_duplicate_dbname", "host=/tmp/" + hostMarker + " dbname=" + dbMarker + " dbname=other"},
		{"kv_unterminated_quote", "host=/tmp/" + hostMarker + " dbname='" + dbMarker},
		{"kv_bad_delimiter", "host=/tmp/" + hostMarker + " dbname='" + dbMarker + "'user=" + userMarker},
		{"connect_missing_socket", "postgres://" + userMarker + ":" + credMarker + "@/" + dbMarker + "?host=/tmp/nonexistent-" + hostMarker},
	}

	for _, tc := range badDSNCases {
		t.Run("dsn_"+tc.name, func(t *testing.T) {
			t.Parallel()

			for _, mode := range []string{"init", "verify"} {
				var stdout, stderr bytes.Buffer

				code := run(t.Context(), []string{mode}, strings.NewReader(tc.stdin), &stdout, &stderr)
				require.Equal(t, 1, code, mode)
				require.Empty(t, stdout.String(), mode)
				require.Equal(t, failureMessage(mode), stderr.String(), mode)
				assertNoSecrets(t, stdout.String(), stderr.String(), credMarker, userMarker, dbMarker, hostMarker)
			}
		})
	}
}

func TestCLIRequiresExplicitDBNameEvenWithPGDATABASE(t *testing.T) {
	t.Parallel()

	if os.Getenv("LARES_NOTICESCHEMA_CHILD") == "1" {
		os.Args = append([]string{"lares-notice-schema"}, os.Args[3:]...)

		main()

		return
	}

	exe, err := os.Executable()
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	//nolint:gosec // Re-executes the compiled test binary to exercise main() in isolation.
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestCLIRequiresExplicitDBNameEvenWithPGDATABASE$", "--", "verify")
	cmd.Env = []string{
		"LARES_NOTICESCHEMA_CHILD=1",
		"PGDATABASE=env_secret_db",
		"GOMAXPROCS=2",
	}
	cmd.Stdin = strings.NewReader("host=/tmp/nonexistent-sock user=secret-user password=secret-pass\n")

	var stdout, stderr bytes.Buffer

	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err = cmd.Run()
	require.Error(t, err)
	require.NotNil(t, cmd.ProcessState)
	require.Equal(t, 1, cmd.ProcessState.ExitCode())
	require.Empty(t, stdout.String())
	require.Equal(t, "notice schema verify failed\n", stderr.String())
	assertNoSecrets(t, stdout.String(), stderr.String(), "env_secret_db", "secret-user", "secret-pass", "nonexistent-sock")
}

func TestCLIEndToEndWithLocalPG(t *testing.T) {
	t.Parallel()

	sockDir := startCLIPG(t)
	ctx := t.Context()

	adminConn, err := pgx.Connect(ctx, cliURIDSN(sockDir, "postgres", "postgres"))
	require.NoError(t, err)

	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		_ = adminConn.Close(closeCtx)
	})

	const (
		dbName   = "cli_notice_db"
		initRole = "cli_notice_init"
		appRole  = "cli_notice_app"
	)

	_, err = adminConn.Exec(ctx, "CREATE DATABASE "+dbName)
	require.NoError(t, err)

	dbSuper, err := pgx.Connect(ctx, cliURIDSN(sockDir, "postgres", dbName))
	require.NoError(t, err)

	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		_ = dbSuper.Close(closeCtx)
	})

	for _, stmt := range []string{
		"CREATE ROLE " + initRole + " LOGIN",
		"CREATE ROLE " + appRole + " LOGIN",
		"REVOKE CREATE ON SCHEMA public FROM PUBLIC",
		"REVOKE CREATE ON DATABASE " + dbName + " FROM PUBLIC",
		"GRANT CONNECT ON DATABASE " + dbName + " TO " + initRole + ", " + appRole,
		"GRANT USAGE, CREATE ON SCHEMA public TO " + initRole,
		"GRANT USAGE ON SCHEMA public TO " + appRole,
	} {
		_, err = dbSuper.Exec(ctx, stmt)
		require.NoError(t, err, stmt)
	}

	initURI := cliURIDSN(sockDir, initRole, dbName)
	appURI := cliURIDSN(sockDir, appRole, dbName)
	appKV := fmt.Sprintf("host='%s' port=5432 user=%s dbname=%s", sockDir, appRole, dbName)

	// Missing table -> verify fails with fixed message.
	var stdout, stderr bytes.Buffer

	code := run(ctx, []string{"verify"}, strings.NewReader(appURI+"\n"), &stdout, &stderr)
	require.Equal(t, 1, code)
	require.Empty(t, stdout.String())
	require.Equal(t, "notice schema verify failed\n", stderr.String())

	// Init as initRole succeeds.
	stdout.Reset()
	stderr.Reset()

	code = run(ctx, []string{"init"}, strings.NewReader(initURI+"\n"), &stdout, &stderr)
	require.Equal(t, 0, code)
	require.NotEmpty(t, stdout.String())
	require.Empty(t, stderr.String())

	// Repeated init succeeds.
	stdout.Reset()
	stderr.Reset()

	code = run(ctx, []string{"init"}, strings.NewReader(initURI), &stdout, &stderr)
	require.Equal(t, 0, code)
	require.Empty(t, stderr.String())

	// Before grants, appRole verify fails.
	stdout.Reset()
	stderr.Reset()

	code = run(ctx, []string{"verify"}, strings.NewReader(appURI+"\n"), &stdout, &stderr)
	require.Equal(t, 1, code)
	require.Equal(t, "notice schema verify failed\n", stderr.String())

	// Grant runtime privileges (no CREATE).
	_, err = dbSuper.Exec(ctx, "GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.notices TO "+appRole)
	require.NoError(t, err)
	_, err = dbSuper.Exec(ctx, "GRANT USAGE ON SEQUENCE public.notices_id_seq TO "+appRole)
	require.NoError(t, err)

	// Verify passes for both URI and keyword/value stdin DSNs.
	for _, dsn := range []string{appURI + "\n", appKV + "\r\n"} {
		stdout.Reset()
		stderr.Reset()

		code = run(ctx, []string{"verify"}, strings.NewReader(dsn), &stdout, &stderr)
		require.Equal(t, 0, code)
		require.NotEmpty(t, stdout.String())
		require.Empty(t, stderr.String())
	}

	// Restricted appRole cannot run init.
	stdout.Reset()
	stderr.Reset()

	code = run(ctx, []string{"init"}, strings.NewReader(appURI+"\n"), &stdout, &stderr)
	require.Equal(t, 1, code)
	require.Empty(t, stdout.String())
	require.Equal(t, "notice schema init failed\n", stderr.String())

	// Revoking DELETE causes verify to fail without echoing details.
	_, err = dbSuper.Exec(ctx, "REVOKE DELETE ON TABLE public.notices FROM "+appRole)
	require.NoError(t, err)

	stdout.Reset()
	stderr.Reset()

	code = run(ctx, []string{"verify"}, strings.NewReader(appURI+"\n"), &stdout, &stderr)
	require.Equal(t, 1, code)
	require.Empty(t, stdout.String())
	require.Equal(t, "notice schema verify failed\n", stderr.String())
	assertNoSecrets(t, stdout.String(), stderr.String(), sockDir, appRole, dbName)

	// Incompatible legacy table in an isolated DB is rejected by CLI init and left intact.
	const badDB = "cli_notice_bad"

	_, err = adminConn.Exec(ctx, "CREATE DATABASE "+badDB)
	require.NoError(t, err)

	badSuper, err := pgx.Connect(ctx, cliURIDSN(sockDir, "postgres", badDB))
	require.NoError(t, err)

	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		_ = badSuper.Close(closeCtx)
	})

	for _, stmt := range []string{
		"GRANT CONNECT ON DATABASE " + badDB + " TO " + initRole,
		"GRANT USAGE, CREATE ON SCHEMA public TO " + initRole,
		`CREATE TABLE public.notices (title TEXT NOT NULL, content TEXT NOT NULL, start_time TIMESTAMPTZ NOT NULL, end_time TIMESTAMPTZ NOT NULL)`,
		`INSERT INTO public.notices VALUES ('legacy-keep', 'body', NOW(), NOW())`,
	} {
		_, err = badSuper.Exec(ctx, stmt)
		require.NoError(t, err, stmt)
	}

	badInitURI := cliURIDSN(sockDir, initRole, badDB)

	stdout.Reset()
	stderr.Reset()

	code = run(ctx, []string{"init"}, strings.NewReader(badInitURI+"\n"), &stdout, &stderr)
	require.Equal(t, 1, code)
	require.Empty(t, stdout.String())
	require.Equal(t, "notice schema init failed\n", stderr.String())
	assertNoSecrets(t, stdout.String(), stderr.String(), sockDir, initRole, badDB, "legacy-keep")

	var keptTitle string

	require.NoError(t, badSuper.QueryRow(ctx, "SELECT title FROM public.notices").Scan(&keptTitle))
	require.Equal(t, "legacy-keep", keptTitle)
}

func assertNoSecrets(t *testing.T, stdout, stderr string, markers ...string) {
	t.Helper()

	for _, marker := range markers {
		require.NotContains(t, stdout, marker)
		require.NotContains(t, stderr, marker)
	}
}

func cliURIDSN(sockDir, user, dbName string) string {
	q := url.Values{}
	q.Set("host", sockDir)
	q.Set("port", "5432")
	q.Set("user", user)

	u := &url.URL{
		Scheme:   "postgres",
		Path:     "/" + dbName,
		RawQuery: q.Encode(),
	}

	return u.String()
}

func startCLIPG(t *testing.T) string {
	t.Helper()

	initdbPath, pgCtlPath := findCLIPGTools(t)

	root, err := os.MkdirTemp("/tmp", "lns-cli-*")
	require.NoError(t, err)

	pgData := filepath.Join(root, "d")
	sockDir := filepath.Join(root, "s")
	logFile := filepath.Join(root, "pg.log")

	require.NoError(t, os.MkdirAll(sockDir, 0o700))

	env := make([]string, 0, len(os.Environ()))

	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PG") {
			env = append(env, kv)
		}
	}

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
	initCmd.Env = env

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

	f, err := rootDir.OpenFile("d/postgresql.conf", os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		_ = os.RemoveAll(root)

		t.Fatalf("open postgresql.conf: %v", err)
	}

	_, wErr := f.WriteString(conf)
	cErr := f.Close()

	if wErr != nil || cErr != nil {
		_ = os.RemoveAll(root)

		t.Fatalf("write postgresql.conf: %v / %v", wErr, cErr)
	}

	//nolint:gosec // Test helper starts isolated local PostgreSQL over a private Unix socket.
	startCmd := exec.CommandContext(ctx, pgCtlPath, "-D", pgData, "-l", logFile, "-w", "-t", "15", "start")
	startCmd.Env = env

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
		stopCmd.Env = env
		_ = stopCmd.Run()
		_ = os.RemoveAll(root)
	})

	return sockDir
}

func findCLIPGTools(t *testing.T) (string, string) {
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
