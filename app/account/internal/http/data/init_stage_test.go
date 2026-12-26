package data

import (
	"context"
	"errors"
	"testing"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestInitFailureStage(t *testing.T) {
	t.Parallel()

	for message, want := range map[string]string{
		"account zone out of range":                        "zone",
		"accounts initialization batch invalid":            "batch",
		"accounts database configuration required":         "database_config",
		"invalid accounts schema mode":                     "mode",
		"accounts database configuration mismatch":         "dsn",
		"accounts database connection failed":              "target_connect",
		"accounts management connection failed":            "management_connect",
		"accounts database identity unconfirmed":           "database_identity",
		"accounts initialization claim unconfirmed":        "claim",
		"accounts initialization transaction failed":       "begin",
		"accounts transaction setup failed":                "transaction_setup",
		"accounts database or schema mismatch":             "target",
		"accounts missing or initialization not permitted": "policy",
		"accounts creation failed":                         "ddl",
		"accounts schema inspection failed":                "schema_check",
		"incompatible accounts columns":                    "schema_check",
		"incompatible accounts constraints":                "schema_check",
		"incompatible accounts identity indexes":           "schema_check",
		"incompatible accounts sequence":                   "schema_check",
		"invalid accounts data or QA ownership":            "data_check",
		"unsafe accounts sequence position":                "data_check",
		"accounts initialization commit unconfirmed":       "commit",
		"accounts initialization completion unconfirmed":   "complete",
		"accounts creation failed: synthetic":              "unknown",
	} {
		err := xerrors.APIDBFailed(message).WithCause(errors.New("synthetic"))
		require.Equal(t, want, InitFailureStage(err))
		require.ErrorIs(t, err, xerrors.ErrAPIDBFailed)
	}

	for _, err := range []error{nil, errors.New("accounts creation failed"), xerrors.APIParamInvalid("accounts creation failed")} {
		require.Equal(t, "unknown", InitFailureStage(err))
	}
}

type ddlFailureTx struct{ *schemaTx }

func (tx ddlFailureTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if sql == accountDDL(7) {
		return pgconn.CommandTag{}, errors.New("synthetic")
	}

	return tx.schemaTx.Exec(ctx, sql, args...)
}

func TestInitTransactionStages(t *testing.T) {
	t.Parallel()

	plan, err := accountTransaction("init")
	require.NoError(t, err)

	d := accountData{zone: 7}

	for stage, tx := range map[string]*schemaTx{
		"target":       {role: plan.role, wrongDB: true},
		"policy":       {role: plan.role, existing: true},
		"ddl":          {role: plan.role},
		"schema_check": {role: plan.role, wrongIndex: true},
		"commit":       {role: plan.role, unknown: true},
	} {
		var failure error

		if stage == "ddl" {
			failure = d.checkAccounts(t.Context(), ddlFailureTx{tx}, "expected", plan)
		} else {
			failure = d.checkAccounts(t.Context(), tx, "expected", plan)
		}

		require.ErrorIs(t, failure, xerrors.ErrAPIDBFailed)
		require.Equal(t, stage, InitFailureStage(failure))
		require.Equal(t, 1, tx.rollbacks)
	}
}
