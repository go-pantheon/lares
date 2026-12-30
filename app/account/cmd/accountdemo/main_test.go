package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/go-pantheon/fabrica-util/security/aes"
	"github.com/go-pantheon/fabrica-util/xid"
	ifacev1 "github.com/go-pantheon/lares/app/account/internal/http/service/v1"
	interfacev1 "github.com/go-pantheon/lares/gen/api/server/account/interface/account/v1"
	gatev1 "github.com/go-pantheon/lares/gen/api/server/gate/intra/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

var testHexKey32 = strings.Repeat("01ab", 8)

type handlerRoundTripper struct {
	handler http.Handler
}

func (rt handlerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	rt.handler.ServeHTTP(rec, req)

	return rec.Result(), nil
}

func unsetEnvForTest(t *testing.T, key string) {
	t.Helper()

	prev, had := os.LookupEnv(key)
	require.NoError(t, os.Unsetenv(key))
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(key, prev)
			return
		}

		_ = os.Unsetenv(key)
	})
}

func assertDecryptedTokenClaims(t *testing.T, cipher *aes.Cipher, encoded string, wantSID int64) {
	t.Helper()

	enc, err := base64.URLEncoding.DecodeString(encoded)
	require.NoError(t, err)
	plain, err := cipher.Decrypt(enc)
	require.NoError(t, err)

	var auth gatev1.AuthToken

	require.NoError(t, proto.Unmarshal(plain, &auth))
	require.Equal(t, int64(1114368), auth.AccountId)
	require.Equal(t, "blue", auth.Color)
	require.Equal(t, wantSID, auth.ServerId)
	require.Equal(t, int32(1), auth.Location)
	require.Equal(t, gatev1.OnlineStatus_ONLINE_STATUS_GATE, auth.Status)
}

func assertMultiSIDStdoutContract(t *testing.T, rawOut string) {
	t.Helper()

	require.True(t, strings.HasSuffix(rawOut, "\n"))
	require.Equal(t, 2, strings.Count(rawOut, "\n"), "stdout must be exactly two JSON lines plus LF")
	require.NotContains(t, rawOut, testHexKey32)

	lines := strings.Split(strings.TrimSuffix(rawOut, "\n"), "\n")
	require.Len(t, lines, 2)

	cipher, err := aes.NewAESCipher([]byte(testHexKey32))
	require.NoError(t, err)

	wantSIDs := []int64{1, 7}
	allTokens := make(map[string]struct{}, 4)

	for i, wantSID := range wantSIDs {
		var out sidOutput

		require.NoError(t, json.Unmarshal([]byte(lines[i]), &out))
		require.Equal(t, int64(1114368), out.UID)
		require.Equal(t, "blue", out.Color)
		require.Equal(t, wantSID, out.SID)
		require.NotEmpty(t, out.LoginToken)
		require.NotEmpty(t, out.ReissuedToken)
		require.NotEqual(t, out.LoginToken, out.ReissuedToken)

		assertDecryptedTokenClaims(t, cipher, out.LoginToken, wantSID)
		assertDecryptedTokenClaims(t, cipher, out.ReissuedToken, wantSID)

		allTokens[out.LoginToken] = struct{}{}
		allTokens[out.ReissuedToken] = struct{}{}
	}

	require.Len(t, allTokens, 4, "all four login/reissue tokens across SID 1 and 7 must be distinct")
}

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

	assertDecryptedTokenClaims(t, cipher, out.LoginToken, 7)
	assertDecryptedTokenClaims(t, cipher, out.ReissuedToken, 7)
}

//nolint:paralleltest // mutates process-wide PANTHEON_SID, profile, and security keys.
func TestAccountDemoMultiSIDFlowAndJSONContract(t *testing.T) {
	unsetEnvForTest(t, ifacev1.EnvSID)

	var stdout bytes.Buffer

	err := run(t.Context(), []string{"--multi-sid"}, strings.NewReader(testHexKey32+"\n"), &stdout)
	require.NoError(t, err)

	assertMultiSIDStdoutContract(t, stdout.String())
}

//nolint:paralleltest // mutates process-wide profile and security keys.
func TestAccountDemoMultiSIDInProcessSharedRepoFlow(t *testing.T) {
	shared, err := newSharedDemoEnv(testHexKey32)
	require.NoError(t, err)

	hs1, err := newHTTPServerForSID(shared, multiSIDFirst)
	require.NoError(t, err)

	hs7, err := newHTTPServerForSID(shared, multiSIDSecond)
	require.NoError(t, err)

	h1 := &demoHarness{
		sid:        int64(multiSIDFirst),
		uid:        shared.uid,
		repo:       shared.repo,
		logs:       shared.logs,
		hs:         hs1,
		baseURL:    "http://accountdemo-s1.local",
		httpClient: &http.Client{Transport: handlerRoundTripper{handler: hs1}},
	}
	h7 := &demoHarness{
		sid:        int64(multiSIDSecond),
		uid:        shared.uid,
		repo:       shared.repo,
		logs:       shared.logs,
		hs:         hs7,
		baseURL:    "http://accountdemo-s7.local",
		httpClient: &http.Client{Transport: handlerRoundTripper{handler: hs7}},
	}

	results, err := executeMultiSIDFlow(t.Context(), shared, testHexKey32, h1, h7)
	require.NoError(t, err)

	creates, lookups := shared.repo.counts()
	require.Equal(t, 1, creates, "shared memoryRepo must register the account strictly once")
	require.Greater(t, lookups, 0)

	var stdout bytes.Buffer

	require.NoError(t, writeSIDOutputs(&stdout, results[0], results[1]))
	assertMultiSIDStdoutContract(t, stdout.String())

	// Verify duplicate register on SID 7 does not create a second account on the shared repo.
	dupCode, _, _, err := h7.postJSON(t.Context(), "/accounts/v1/username/register", &interfacev1.UsernameRegisterRequest{
		Username: demoUsername,
		Password: demoPassword,
		Color:    demoColor,
	}, []string{"7"})
	require.NoError(t, err)
	require.NotEqual(t, http.StatusOK, dupCode)

	// Verify cross-server guard rejects wrong target order and unshared repos.
	_, err = executeMultiSIDFlow(t.Context(), shared, testHexKey32, h7, h1)
	require.Error(t, err)

	otherRepo := newMemoryRepo(shared.uid, demoZone, demoColor)
	h7WrongRepo := *h7
	h7WrongRepo.repo = otherRepo

	_, err = executeMultiSIDFlow(t.Context(), shared, testHexKey32, h1, &h7WrongRepo)
	require.Error(t, err)
}

//nolint:paralleltest // mutates process-wide PANTHEON_SID.
func TestAccountDemoRejectsInvalidArgsAndSID(t *testing.T) {
	unsetEnvForTest(t, ifacev1.EnvSID)

	for name, args := range map[string][]string{
		"no args":                nil,
		"unknown flag":           {"--other"},
		"extra arg":              {"--sid", testHexKey32},
		"sid and multi-sid":      {"--sid", "--multi-sid"},
		"multi-sid and sid":      {"--multi-sid", "--sid"},
		"duplicate multi-sid":    {"--multi-sid", "--multi-sid"},
		"multi-sid extra arg":    {"--multi-sid", "extra"},
		"multi-sid with key arg": {"--multi-sid", testHexKey32},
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

	for _, explicitSID := range []string{"", "1", "7", "0", "07", "-1", "secret-sid-val"} {
		t.Setenv(ifacev1.EnvSID, explicitSID)

		var stdout bytes.Buffer

		err := run(t.Context(), []string{"--multi-sid"}, strings.NewReader(testHexKey32+"\n"), &stdout)
		require.Error(t, err, explicitSID)
		require.Empty(t, stdout.String(), explicitSID)
		require.NotContains(t, err.Error(), testHexKey32, explicitSID)

		if len(explicitSID) > 2 {
			require.NotContains(t, err.Error(), explicitSID, explicitSID)
		}
	}

	unsetEnvForTest(t, ifacev1.EnvSID)

	for name, rawKey := range map[string]string{
		"empty key":     "",
		"missing lf":    testHexKey32,
		"uppercase key": strings.ToUpper(testHexKey32) + "\n",
		"extra line":    testHexKey32 + "\nextra\n",
	} {
		var stdout bytes.Buffer

		err := run(t.Context(), []string{"--multi-sid"}, strings.NewReader(rawKey), &stdout)
		require.Error(t, err, name)
		require.Empty(t, stdout.String(), name)

		if rawKey != "" {
			require.NotContains(t, err.Error(), strings.TrimSpace(rawKey), name)
		}
	}
}
