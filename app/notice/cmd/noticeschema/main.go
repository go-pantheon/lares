package main

import (
	"context"
	"errors"
	"io"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/go-pantheon/lares/app/notice/internal/data"
	"github.com/jackc/pgx/v5"
)

const (
	maxDSNBytes    = 8192
	commandTimeout = 15 * time.Second
	closeTimeout   = 3 * time.Second
)

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	mode, ok := parseCommand(args)
	if !ok {
		_, _ = io.WriteString(stderr, "notice schema command failed\n")
		return 1
	}

	dsn, err := readDSN(stdin)
	if err != nil {
		_, _ = io.WriteString(stderr, failureMessage(mode))
		return 1
	}

	cfg, err := parseDSNConfig(dsn)
	if err != nil {
		_, _ = io.WriteString(stderr, failureMessage(mode))
		return 1
	}

	if err := execute(ctx, mode, cfg); err != nil {
		_, _ = io.WriteString(stderr, failureMessage(mode))
		return 1
	}

	_, _ = io.WriteString(stdout, successMessage(mode))

	return 0
}

func parseCommand(args []string) (string, bool) {
	if len(args) != 1 {
		return "", false
	}

	switch args[0] {
	case "init", "verify":
		return args[0], true
	default:
		return "", false
	}
}

func successMessage(mode string) string {
	if mode == "init" {
		return "notice schema initialized\n"
	}

	return "notice schema verified\n"
}

func failureMessage(mode string) string {
	if mode == "init" {
		return "notice schema init failed\n"
	}

	return "notice schema verify failed\n"
}

func readDSN(r io.Reader) (string, error) {
	if r == nil {
		return "", errors.New("missing stdin")
	}

	raw, err := io.ReadAll(io.LimitReader(r, maxDSNBytes+1))
	if err != nil {
		return "", errors.New("read dsn failed")
	}

	if len(raw) > maxDSNBytes {
		return "", errors.New("dsn too large")
	}

	line := string(raw)
	if strings.HasSuffix(line, "\n") {
		line = line[:len(line)-1]
		line = strings.TrimSuffix(line, "\r")
	}

	if strings.ContainsAny(line, "\r\n\x00") {
		return "", errors.New("dsn must be single line")
	}

	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return "", errors.New("dsn is empty")
	}

	return trimmed, nil
}

func parseDSNConfig(dsn string) (*pgx.ConnConfig, error) {
	explicitDB, err := extractExplicitDBName(dsn)
	if err != nil {
		return nil, err
	}

	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, errors.New("invalid dsn")
	}

	if cfg.Database == "" || cfg.Database != explicitDB {
		return nil, errors.New("explicit dbname mismatch")
	}

	if cfg.ConnectTimeout == 0 || cfg.ConnectTimeout > commandTimeout {
		cfg.ConnectTimeout = commandTimeout
	}

	return cfg, nil
}

func extractExplicitDBName(dsn string) (string, error) {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		return extractURIDBName(dsn)
	}

	return extractKeywordDBName(dsn)
}

func extractURIDBName(dsn string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", errors.New("invalid dsn uri")
	}

	pathDB := strings.TrimPrefix(u.Path, "/")
	if strings.Contains(pathDB, "/") {
		return "", errors.New("invalid dsn uri path")
	}

	q := u.Query()
	qVals := q["dbname"]

	if len(qVals) > 1 {
		return "", errors.New("duplicate dbname")
	}

	var queryDB string

	if len(qVals) == 1 {
		if strings.TrimSpace(qVals[0]) == "" {
			return "", errors.New("empty dbname")
		}

		queryDB = qVals[0]
	}

	if pathDB != "" && queryDB != "" && pathDB != queryDB {
		return "", errors.New("conflicting dbname")
	}

	dbName := queryDB
	if dbName == "" {
		dbName = pathDB
	}

	if strings.TrimSpace(dbName) == "" {
		return "", errors.New("missing explicit dbname")
	}

	return dbName, nil
}

func extractKeywordDBName(dsn string) (string, error) {
	var (
		dbName string
		found  bool
	)

	for i := 0; i < len(dsn); {
		i = skipSpaces(dsn, i)
		if i >= len(dsn) {
			break
		}

		key, val, next, err := parseKeywordPair(dsn, i)
		if err != nil {
			return "", err
		}

		i = next

		if key != "dbname" {
			continue
		}

		if found || strings.TrimSpace(val) == "" {
			return "", errors.New("invalid explicit dbname")
		}

		dbName = val
		found = true
	}

	if !found {
		return "", errors.New("missing explicit dbname")
	}

	return dbName, nil
}

func skipSpaces(s string, i int) int {
	for i < len(s) && unicode.IsSpace(rune(s[i])) {
		i++
	}

	return i
}

func parseKeywordPair(dsn string, start int) (string, string, int, error) {
	i := start

	for i < len(dsn) && dsn[i] != '=' && !unicode.IsSpace(rune(dsn[i])) {
		i++
	}

	key := dsn[start:i]
	if key == "" {
		return "", "", 0, errors.New("invalid dsn keyword")
	}

	i = skipSpaces(dsn, i)
	if i >= len(dsn) || dsn[i] != '=' {
		return "", "", 0, errors.New("missing dsn equals")
	}

	i = skipSpaces(dsn, i+1)

	val, next, err := parseKeywordValue(dsn, i)
	if err != nil {
		return "", "", 0, err
	}

	if next < len(dsn) && !unicode.IsSpace(rune(dsn[next])) {
		return "", "", 0, errors.New("invalid dsn delimiter")
	}

	return key, val, next, nil
}

func parseKeywordValue(dsn string, start int) (string, int, error) {
	n := len(dsn)
	if start >= n {
		return "", n, nil
	}

	if dsn[start] != '\'' {
		end := start
		for end < n && !unicode.IsSpace(rune(dsn[end])) {
			end++
		}

		return dsn[start:end], end, nil
	}

	var b strings.Builder

	for i := start + 1; i < n; i++ {
		if dsn[i] == '\\' {
			if i+1 >= n {
				return "", 0, errors.New("unterminated escape")
			}

			i++
			b.WriteByte(dsn[i])

			continue
		}

		if dsn[i] == '\'' {
			return b.String(), i + 1, nil
		}

		b.WriteByte(dsn[i])
	}

	return "", 0, errors.New("unterminated quote")
}

func execute(ctx context.Context, mode string, cfg *pgx.ConnConfig) error {
	runCtx := ctx
	if _, hasDeadline := runCtx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc

		runCtx, cancel = context.WithTimeout(runCtx, commandTimeout)
		defer cancel()
	}

	conn, err := pgx.ConnectConfig(runCtx, cfg)
	if err != nil {
		return errors.New("connect failed")
	}

	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()

		_ = conn.Close(closeCtx)
	}()

	if mode == "init" {
		return data.InitNoticeSchema(runCtx, conn)
	}

	return data.VerifyNoticeSchema(runCtx, conn)
}
