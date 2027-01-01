package domain

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log/slog"
	"testing"

	"github.com/go-pantheon/lares/app/account/internal/conf"
	"github.com/stretchr/testify/require"
)

func testECKeyPEM(t *testing.T) string {
	t.Helper()

	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalECPrivateKey(k)
	require.NoError(t, err)

	return string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}))
}

func TestPlatformConfigNonDevValidation(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ecPEM := testECKeyPEM(t)

	// DEV allows empty platform fields.
	devApple, err := NewAppleDomain(logger, &conf.Label{Profile: "DEV"}, &conf.Platform{Apple: &conf.Apple{}}, nil)
	require.NoError(t, err)
	require.NotNil(t, devApple)

	devGoogle, err := NewGoogleDomain(logger, &conf.Label{Profile: "DEV"}, &conf.Platform{Google: &conf.Google{}}, nil)
	require.NoError(t, err)
	require.NotNil(t, devGoogle)

	// Non-DEV rejects missing AudApp, AudWeb, Iss, or CertsURL even when PEM secret is valid.
	for _, tc := range []struct {
		name string
		cfg  *conf.Apple
	}{
		{"missing_aud_app", &conf.Apple{AudWeb: "web", Iss: "https://appleid.apple.com", AppleSaCertsUrl: "https://appleid.apple.com/auth/keys", Secret: ecPEM}},
		{"missing_aud_web", &conf.Apple{AudApp: "app", Iss: "https://appleid.apple.com", AppleSaCertsUrl: "https://appleid.apple.com/auth/keys", Secret: ecPEM}},
		{"missing_iss", &conf.Apple{AudApp: "app", AudWeb: "web", AppleSaCertsUrl: "https://appleid.apple.com/auth/keys", Secret: ecPEM}},
		{"missing_certs_url", &conf.Apple{AudApp: "app", AudWeb: "web", Iss: "https://appleid.apple.com", Secret: ecPEM}},
	} {
		t.Run("apple_"+tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := NewAppleDomain(logger, &conf.Label{Profile: "PROD"}, &conf.Platform{Apple: tc.cfg}, nil)
			require.Error(t, err)
		})
	}

	// Non-DEV succeeds when all Apple JWT fields and PEM key are present.
	prodApple, err := NewAppleDomain(logger, &conf.Label{Profile: "PROD"}, &conf.Platform{Apple: &conf.Apple{
		AudApp:          "com.example.app",
		AudWeb:          "com.example.web",
		Iss:             "https://appleid.apple.com",
		AppleSaCertsUrl: "https://appleid.apple.com/auth/keys",
		Secret:          ecPEM,
	}}, nil)
	require.NoError(t, err)
	require.NotNil(t, prodApple)

	// Non-DEV rejects missing Google Aud or Iss1+Iss2.
	for _, tc := range []struct {
		name string
		cfg  *conf.Google
	}{
		{"missing_aud", &conf.Google{Iss1: "accounts.google.com"}},
		{"missing_iss", &conf.Google{Aud: "google-aud"}},
	} {
		t.Run("google_"+tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := NewGoogleDomain(logger, &conf.Label{Profile: "PROD"}, &conf.Platform{Google: tc.cfg}, nil)
			require.Error(t, err)
		})
	}

	// Empty issuer is always rejected even when Iss2 is unset.
	cfgOneIss := &conf.Google{Aud: "google-aud", Iss1: "https://accounts.google.com"}
	require.False(t, googleIssuerAllowed("", cfgOneIss))
	require.False(t, googleIssuerAllowed("https://evil.example", cfgOneIss))
	require.True(t, googleIssuerAllowed("https://accounts.google.com", cfgOneIss))
}
