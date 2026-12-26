package data

import (
	"strings"
	"testing"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/stretchr/testify/require"
)

func TestInitAccountsBatch(t *testing.T) {
	const batch = "0123456789abcdef0123456789abcdef"

	for _, invalid := range []string{"", batch[:31], batch + "0", strings.ToUpper(batch), batch[1:] + "g", batch + "\n"} {
		t.Setenv("PANTHEON_RUN_ID", invalid)
		err := InitAccounts(t.Context(), nil, 7)
		require.ErrorIs(t, err, xerrors.ErrAPIDBFailed)
		require.ErrorContains(t, err, "accounts initialization batch invalid")
	}

	t.Setenv("PANTHEON_RUN_ID", batch)
	require.ErrorContains(t, InitAccounts(t.Context(), nil, 7), "accounts database configuration required")
}
