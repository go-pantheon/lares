package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/go-pantheon/fabrica-util/security/aes"
	"github.com/go-pantheon/fabrica-util/xid"
	ifacev1 "github.com/go-pantheon/lares/app/account/internal/http/service/v1"
	gatev1 "github.com/go-pantheon/lares/gen/api/server/gate/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

var testHexKey32 = strings.Repeat("01ab", 8)

func TestReadAESKeyLineStrictFormat(t *testing.T) {
	t.Parallel()

	got, err := readAESKeyLine(strings.NewReader(testHexKey32 + "\n"))
	require.NoError(t, err)
	require.Equal(t, testHexKey32, got)
	require.Len(t, []byte(got), 32)

	for name, raw := range map[string]string{
		"empty":          "",
		"missing lf":     testHexKey32,
		"crlf":           testHexKey32 + "\r\n",
		"uppercase hex":  strings.ToUpper(testHexKey32) + "\n",
		"non hex":        testHexKey32[:31] + "g\n",
		"too short":      testHexKey32[:31] + "\n",
		"too long":       testHexKey32 + "a\n",
		"extra line":     testHexKey32 + "\nextra\n",
		"leading space":  " " + testHexKey32[:31] + "\n",
		"trailing space": testHexKey32 + " \n",
	} {
		out, err := readAESKeyLine(strings.NewReader(raw))
		require.Error(t, err, name)
		require.Empty(t, out, name)

		if raw != "" {
			require.NotContains(t, err.Error(), strings.TrimSpace(raw), name)
		}
	}
}

//nolint:paralleltest // mutates process-wide PANTHEON_SID, profile, and security keys.
func TestAccountDemoSIDFlowAndJSONContract(t *testing.T) {
	wantUID, err := xid.BuildUID(17, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1114368), wantUID)

	t.Setenv(ifacev1.EnvSID, "7")

	var stdout bytes.Buffer
	err = run(t.Context(), []string{"--sid"}, strings.NewReader(testHexKey32+"\n"), &stdout)
	require.NoError(t, err)

	rawOut := stdout.String()
	require.True(t, strings.HasSuffix(rawOut, "\n"))
	require.Equal(t, 1, strings.Count(rawOut, "\n"), "stdout must be exactly one JSON line plus LF")
	require.NotContains(t, rawOut, testHexKey32)

	var out sidOutput

	require.NoError(t, json.Unmarshal([]byte(strings.TrimSuffix(rawOut, "\n")), &out))
	require.Equal(t, int64(1114368), out.UID)
	require.Equal(t, "blue", out.Color)
	require.Equal(t, int64(7), out.SID)
	require.NotEmpty(t, out.LoginToken)
	require.NotEmpty(t, out.ReissuedToken)
	require.NotEqual(t, out.LoginToken, out.ReissuedToken)

	// Verify both tokens decrypt with raw 32-byte ASCII AES key (not hex-decoded).
	cipher, err := aes.NewAESCipher([]byte(testHexKey32))
	require.NoError(t, err)

	for _, tok := range []string{out.LoginToken, out.ReissuedToken} {
		enc, err := base64.URLEncoding.DecodeString(tok)
		require.NoError(t, err)
		plain, err := cipher.Decrypt(enc)
		require.NoError(t, err)

		var auth gatev1.AuthToken

		require.NoError(t, proto.Unmarshal(plain, &auth))
		require.Equal(t, int64(1114368), auth.AccountId)
		require.Equal(t, "blue", auth.Color)
		require.Equal(t, int64(7), auth.ServerId)
		require.Equal(t, int32(1), auth.Location)
		require.Equal(t, gatev1.OnlineStatus_ONLINE_STATUS_GATE, auth.Status)
	}
}

//nolint:paralleltest // mutates process-wide PANTHEON_SID.
func TestAccountDemoRejectsInvalidArgsAndSID(t *testing.T) {
	for name, args := range map[string][]string{
		"no args":      nil,
		"unknown flag": {"--other"},
		"extra arg":    {"--sid", testHexKey32},
	} {
		var stdout bytes.Buffer
		err := run(t.Context(), args, strings.NewReader(testHexKey32+"\n"), &stdout)
		require.Error(t, err, name)
		require.Empty(t, stdout.String(), name)
		require.NotContains(t, err.Error(), testHexKey32, name)
	}

	for _, badSID := range []string{"", "0", "07", "-1", "+7", " 7", "abc"} {
		t.Setenv(ifacev1.EnvSID, badSID)

		var stdout bytes.Buffer

		err := run(t.Context(), []string{"--sid"}, strings.NewReader(testHexKey32+"\n"), &stdout)
		require.Error(t, err, badSID)
		require.Empty(t, stdout.String(), badSID)
	}
}
