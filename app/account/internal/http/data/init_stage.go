package data

import (
	"errors"

	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-pantheon/fabrica-kit/xerrors"
)

// InitFailureStage maps only the existing public DB errors. Never format an
// error, its cause, or metadata into the Job's diagnostic.
func InitFailureStage(err error) string {
	var failure *kerrors.Error
	if !errors.As(err, &failure) || failure == nil || !failure.Is(xerrors.ErrAPIDBFailed) {
		return "unknown"
	}

	switch failure.Message {
	case "accounts network preflight failed":
		return "network_preflight"
	case "account zone out of range":
		return "zone"
	case "accounts initialization batch invalid":
		return "batch"
	case "accounts database configuration required":
		return "database_config"
	case "invalid accounts schema mode":
		return "mode"
	case "accounts database configuration mismatch":
		return "dsn"
	case "accounts database connection failed":
		return "target_connect"
	case "accounts management connection failed":
		return "management_connect"
	case "accounts database identity unconfirmed":
		return "database_identity"
	case "accounts initialization claim unconfirmed":
		return "claim"
	case "accounts initialization transaction failed":
		return "begin"
	case "accounts transaction setup failed":
		return "transaction_setup"
	case "accounts database or schema mismatch":
		return "target"
	case "accounts missing or initialization not permitted":
		return "policy"
	case "accounts creation failed":
		return "ddl"
	case "accounts schema inspection failed", "incompatible accounts columns",
		"incompatible accounts constraints", "incompatible accounts identity indexes",
		"incompatible accounts sequence":
		return "schema_check"
	case "invalid accounts data or QA ownership", "unsafe accounts sequence position":
		return "data_check"
	case "accounts initialization commit unconfirmed":
		return "commit"
	case "accounts initialization completion unconfirmed":
		return "complete"
	default:
		return "unknown"
	}
}
