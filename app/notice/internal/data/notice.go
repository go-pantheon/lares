package data

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	NoticeColumns = "id, title, content, sort, start_time, end_time, created_at, updated_at"
	NoticeOrder   = " ORDER BY sort DESC, end_time DESC, start_time DESC, id DESC"

	noticeSchemaTimeout = 10 * time.Second
	noticeRollbackLimit = 3 * time.Second
	noticeLockNamespace = "lares"
	noticeLockKey       = "public.notices"
)

const (
	lockNoticeSchemaSQL = `SELECT pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtext($1), pg_catalog.hashtext($2))`

	createNoticesTableSQL = `CREATE TABLE IF NOT EXISTS public.notices (
		id BIGSERIAL PRIMARY KEY,
		title TEXT NOT NULL,
		content TEXT NOT NULL,
		sort BIGINT NOT NULL DEFAULT 0,
		start_time TIMESTAMPTZ NOT NULL,
		end_time TIMESTAMPTZ NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`

	findNoticesTableSQL = `SELECT c.oid, n.oid
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public'
		  AND c.relname = 'notices'
		  AND c.relkind = 'r'
		  AND c.relpersistence = 'p'`

	inspectNoticesStructureSQL = `WITH RECURSIVE cols AS (
		SELECT a.attnum, a.attname, a.atttypid, a.atttypmod, a.attnotnull,
		       a.atthasdef, a.attidentity, a.attgenerated
		FROM pg_catalog.pg_attribute a
		WHERE a.attrelid = $1::oid
		  AND a.attnum > 0
		  AND NOT a.attisdropped
	), extra_cols AS (
		SELECT c.attnum, c.atttypid, c.attnotnull, c.atthasdef,
		       pg_catalog.pg_get_expr(d.adbin, d.adrelid) AS col_default
		FROM cols c
		LEFT JOIN pg_catalog.pg_attrdef d ON d.adrelid = $1::oid AND d.adnum = c.attnum
		WHERE c.attname NOT IN ('id', 'title', 'content', 'sort', 'start_time', 'end_time', 'created_at', 'updated_at')
		  AND c.attidentity = ''
		  AND c.attgenerated = ''
	), extra_type_chain AS (
		SELECT ec.attnum,
		       t.oid AS type_oid,
		       t.typtype,
		       t.typbasetype,
		       t.typnotnull
		FROM extra_cols ec
		JOIN pg_catalog.pg_type t ON t.oid = ec.atttypid
		UNION ALL
		SELECT etc.attnum,
		       bt.oid,
		       bt.typtype,
		       bt.typbasetype,
		       bt.typnotnull
		FROM extra_type_chain etc
		JOIN pg_catalog.pg_type bt ON bt.oid = etc.typbasetype
		WHERE etc.typtype = 'd'
		  AND etc.typbasetype <> 0
	), extra_col_effective AS (
		SELECT ec.attnum,
		       (ec.attnotnull
		        OR EXISTS (
		            SELECT 1
		            FROM pg_catalog.pg_constraint tc
		            WHERE tc.conrelid = $1::oid
		              AND tc.contype = 'c'
		              AND ec.attnum = ANY(tc.conkey)
		        )
		        OR COALESCE((
		            SELECT bool_or(c.typnotnull OR EXISTS (
		                SELECT 1
		                FROM pg_catalog.pg_constraint dc
		                WHERE dc.contypid = c.type_oid
		                  AND dc.contype IN ('n', 'c')
		            ))
		            FROM extra_type_chain c
		            WHERE c.attnum = ec.attnum
		              AND c.typtype = 'd'
		        ), false)) AS effective_not_null,
		       CASE
		           WHEN ec.atthasdef THEN ec.col_default
		           ELSE (
		               SELECT pg_catalog.pg_get_expr(t.typdefaultbin, 0)
		               FROM pg_catalog.pg_type t
		               WHERE t.oid = ec.atttypid
		                 AND t.typtype = 'd'
		                 AND t.typdefaultbin IS NOT NULL
		           )
		       END AS effective_default
		FROM extra_cols ec
	), id_col AS (
		SELECT attnum, atthasdef, attidentity
		FROM cols
		WHERE attname = 'id'
	), attrdef_seqs AS (
		SELECT seq.oid AS seq_oid, seq.relnamespace AS seq_schema_oid,
		       pg_catalog.pg_get_expr(d.adbin, d.adrelid) =
		           pg_catalog.format('nextval(%L::regclass)', seq.oid::regclass::text) AS exact_nextval
		FROM id_col idc
		JOIN pg_catalog.pg_attrdef d ON d.adrelid = $1::oid AND d.adnum = idc.attnum
		JOIN pg_catalog.pg_depend dep ON dep.classid = 'pg_catalog.pg_attrdef'::regclass
		                             AND dep.objid = d.oid
		                             AND dep.refclassid = 'pg_catalog.pg_class'::regclass
		JOIN pg_catalog.pg_class seq ON seq.oid = dep.refobjid AND seq.relkind = 'S'
		JOIN pg_catalog.pg_sequence s ON s.seqrelid = seq.oid AND s.seqtypid = 'bigint'::regtype
		WHERE idc.attidentity = '' AND idc.atthasdef
	), identity_seqs AS (
		SELECT seq.oid AS seq_oid, seq.relnamespace AS seq_schema_oid
		FROM id_col idc
		JOIN pg_catalog.pg_depend dep ON dep.classid = 'pg_catalog.pg_class'::regclass
		                             AND dep.refclassid = 'pg_catalog.pg_class'::regclass
		                             AND dep.refobjid = $1::oid
		                             AND dep.refobjsubid = idc.attnum
		                             AND dep.deptype = 'i'
		JOIN pg_catalog.pg_class seq ON seq.oid = dep.objid AND seq.relkind = 'S'
		JOIN pg_catalog.pg_sequence s ON s.seqrelid = seq.oid AND s.seqtypid = 'bigint'::regtype
		WHERE idc.attidentity IN ('a', 'd')
	), resolved_seq AS (
		SELECT seq_oid, seq_schema_oid
		FROM attrdef_seqs
		WHERE exact_nextval
		  AND (SELECT count(*) FROM attrdef_seqs) = 1
		UNION ALL
		SELECT seq_oid, seq_schema_oid
		FROM identity_seqs
		WHERE (SELECT count(*) FROM identity_seqs) = 1
	)
	SELECT
		(SELECT count(*) = 8 FROM cols WHERE
			attnotnull AND attgenerated = '' AND atttypmod = -1 AND (
				(attname = 'id' AND atttypid = 'bigint'::regtype AND attidentity IN ('', 'a', 'd'))
				OR (attname IN ('title', 'content') AND atttypid = 'text'::regtype AND attidentity = '')
				OR (attname = 'sort' AND atttypid = 'bigint'::regtype AND attidentity = '')
				OR (attname IN ('start_time', 'end_time', 'created_at', 'updated_at')
					AND atttypid = 'timestamptz'::regtype AND attidentity = '')
			)),
		NOT EXISTS (
			SELECT 1 FROM extra_col_effective
			WHERE effective_not_null
			  AND (
			      effective_default IS NULL
			      OR btrim(effective_default) ~ '^\(*NULL(::[^)]+)?\)*(::.+)?$'
			  )
		),
		EXISTS (
			SELECT 1
			FROM pg_catalog.pg_constraint con
			JOIN pg_catalog.pg_index idx ON idx.indexrelid = con.conindid
			JOIN id_col idc ON true
			WHERE con.conrelid = $1::oid
			  AND con.contype = 'p'
			  AND con.convalidated
			  AND con.conkey = ARRAY[idc.attnum]
			  AND idx.indisprimary
			  AND idx.indisvalid
			  AND idx.indisready
			  AND idx.indislive
			  AND idx.indnatts = 1
			  AND idx.indkey[0] = idc.attnum
		),
		(SELECT count(*) = 1 FROM resolved_seq),
		COALESCE((SELECT seq_oid FROM resolved_seq LIMIT 1), 0::oid),
		COALESCE((SELECT seq_schema_oid FROM resolved_seq LIMIT 1), 0::oid)`

	inspectNoticesPrivilegesSQL = `SELECT
		pg_catalog.has_schema_privilege($1::oid, 'USAGE'),
		pg_catalog.has_schema_privilege($2::oid, 'USAGE'),
		pg_catalog.has_table_privilege($3::oid, 'SELECT'),
		pg_catalog.has_table_privilege($3::oid, 'INSERT'),
		pg_catalog.has_table_privilege($3::oid, 'UPDATE'),
		pg_catalog.has_table_privilege($3::oid, 'DELETE'),
		pg_catalog.has_sequence_privilege($4::oid, 'USAGE')`
)

// TxBeginner is satisfied by *pg.DB and *pgx.Conn.
type TxBeginner interface {
	BeginTx(ctx context.Context, txOptions pgx.TxOptions) (pgx.Tx, error)
}

type noticeObjects struct {
	tableOID       uint32
	tableSchemaOID uint32
	seqOID         uint32
	seqSchemaOID   uint32
}

// EnsureNotices performs read-only verification of public.notices once per Data
// instance so both admin and public repositories share the same startup check
// without executing runtime DDL.
func (d *Data) EnsureNotices(ctx context.Context) error {
	if d == nil || d.Pdb == nil {
		return errors.New("notices database is unavailable")
	}

	d.noticeOnce.Do(func() {
		verifyCtx := ctx
		if _, hasDeadline := verifyCtx.Deadline(); !hasDeadline {
			var cancel context.CancelFunc

			verifyCtx, cancel = context.WithTimeout(verifyCtx, noticeSchemaTimeout)
			defer cancel()
		}

		d.noticeErr = VerifyNoticeSchema(verifyCtx, d.Pdb)
	})

	return d.noticeErr
}

// InitNoticeSchema explicitly creates public.notices if missing under a
// transaction-scoped advisory lock and verifies that the resulting or existing
// table matches the required schema without altering legacy tables or roles.
func InitNoticeSchema(ctx context.Context, db TxBeginner) error {
	if db == nil {
		return errors.New("notices database is unavailable")
	}

	tx, err := db.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.ReadCommitted,
		AccessMode: pgx.ReadWrite,
	})
	if err != nil {
		return errors.New("begin notices schema init transaction failed")
	}
	defer rollbackNoticeTx(tx)

	if _, err := tx.Exec(ctx, lockNoticeSchemaSQL, noticeLockNamespace, noticeLockKey); err != nil {
		return errors.New("lock notices schema failed")
	}

	if _, err := tx.Exec(ctx, createNoticesTableSQL); err != nil {
		return errors.New("create public.notices failed")
	}

	if _, err := verifyNoticeStructure(ctx, tx); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return errors.New("commit notices schema init failed")
	}

	return nil
}

// VerifyNoticeSchema runs a strictly read-only check of public.notices
// structure, its associated id sequence, and the caller's CRUD and sequence
// USAGE privileges without requiring CREATE or consuming sequence values.
func VerifyNoticeSchema(ctx context.Context, db TxBeginner) error {
	if db == nil {
		return errors.New("notices database is unavailable")
	}

	tx, err := db.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return errors.New("begin notices schema verify transaction failed")
	}
	defer rollbackNoticeTx(tx)

	objs, err := verifyNoticeStructure(ctx, tx)
	if err != nil {
		return err
	}

	if err := verifyNoticePrivileges(ctx, tx, objs); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return errors.New("commit notices schema verify failed")
	}

	return nil
}

func rollbackNoticeTx(tx pgx.Tx) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), noticeRollbackLimit)
	defer cancel()

	_ = tx.Rollback(cleanupCtx)
}

func verifyNoticeStructure(ctx context.Context, tx pgx.Tx) (noticeObjects, error) {
	var objs noticeObjects

	if err := tx.QueryRow(ctx, findNoticesTableSQL).Scan(&objs.tableOID, &objs.tableSchemaOID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return noticeObjects{}, errors.New("public.notices table missing or invalid")
		}

		return noticeObjects{}, errors.New("inspect public.notices table failed")
	}

	var requiredOK, extraOK, pkOK, seqOK bool

	if err := tx.QueryRow(ctx, inspectNoticesStructureSQL, objs.tableOID).Scan(
		&requiredOK, &extraOK, &pkOK, &seqOK, &objs.seqOID, &objs.seqSchemaOID,
	); err != nil {
		return noticeObjects{}, errors.New("inspect public.notices schema failed")
	}

	switch {
	case !requiredOK:
		return noticeObjects{}, errors.New("incompatible public.notices columns")
	case !extraOK:
		return noticeObjects{}, errors.New("incompatible public.notices extra required columns")
	case !pkOK:
		return noticeObjects{}, errors.New("incompatible public.notices primary key")
	case !seqOK || objs.seqOID == 0 || objs.seqSchemaOID == 0:
		return noticeObjects{}, errors.New("incompatible public.notices id default or sequence")
	}

	return objs, nil
}

func verifyNoticePrivileges(ctx context.Context, tx pgx.Tx, objs noticeObjects) error {
	var tableSchemaUsage, seqSchemaUsage, canSelect, canInsert, canUpdate, canDelete, seqUsage bool

	if err := tx.QueryRow(
		ctx,
		inspectNoticesPrivilegesSQL,
		objs.tableSchemaOID,
		objs.seqSchemaOID,
		objs.tableOID,
		objs.seqOID,
	).Scan(
		&tableSchemaUsage,
		&seqSchemaUsage,
		&canSelect,
		&canInsert,
		&canUpdate,
		&canDelete,
		&seqUsage,
	); err != nil {
		return errors.New("inspect public.notices privileges failed")
	}

	if !tableSchemaUsage || !seqSchemaUsage || !canSelect || !canInsert || !canUpdate || !canDelete || !seqUsage {
		return errors.New("insufficient public.notices privileges")
	}

	return nil
}
