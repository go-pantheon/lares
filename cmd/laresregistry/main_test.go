package main

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCLISuccess(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer

	code := run(t.Context(), nil, &stdout, &stderr)
	require.Equal(t, 0, code)
	require.Equal(t, "LARES_REGISTRY_OK\n", stdout.String())
	require.Empty(t, stderr.String())
}

func TestCLIRejectsArgs(t *testing.T) {
	t.Parallel()

	for name, args := range map[string][]string{
		"positional": {"extra"},
		"short_help": {"-h"},
		"long_help":  {"--help"},
		"empty_arg":  {""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var stdout, stderr bytes.Buffer

			code := run(t.Context(), args, &stdout, &stderr)
			require.Equal(t, 1, code)
			require.Empty(t, stdout.String())
			require.Equal(t, failureMessage, stderr.String())
		})
	}
}
