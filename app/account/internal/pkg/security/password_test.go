package security

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/argon2"
)

func TestHashPassword(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		password string
		wantErr  bool
	}{
		{
			name:     "normal password",
			password: "normal_password",
			wantErr:  false,
		},
		{
			name:     "empty password",
			password: "",
			wantErr:  false,
		},
		{
			name:     "long password",
			password: strings.Repeat("a", 1000),
			wantErr:  false,
		},
		{
			name:     "special character password",
			password: "p@$$w0rd!@#$%^&*()",
			wantErr:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			hash, err := HashPassword(tt.password)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}

			assert.NotEqual(t, hash, tt.password)
			assert.True(t, strings.HasPrefix(hash, "$argon2id$"))

			_, _, _, err = decodeArgon2idHash(hash)
			assert.NoError(t, err)
		})
	}
}

func TestVerifyPassword(t *testing.T) {
	t.Parallel()

	password := "test_password"

	hash, err := HashPassword(password)
	require.NoError(t, err)

	tests := []struct {
		name       string
		password   string
		storedHash string
		verified   bool
		wantErr    bool
	}{
		{
			name:       "correct password",
			password:   password,
			storedHash: hash,
			verified:   true,
			wantErr:    false,
		},
		{
			name:       "wrong password",
			password:   "wrong_password",
			storedHash: hash,
			verified:   false,
			wantErr:    false,
		},
		{
			name:       "empty password",
			password:   "",
			storedHash: hash,
			verified:   false,
			wantErr:    false,
		},
		{
			name:       "invalid hash format",
			password:   password,
			storedHash: "invalid_hash",
			verified:   false,
			wantErr:    true,
		},
		{
			name:       "non-Argon2id hash",
			password:   password,
			storedHash: "$bcrypt$notvalid",
			verified:   false,
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			verifed, err := VerifyPassword(tt.password, tt.storedHash)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)
			assert.Equal(t, tt.verified, verifed)
		})
	}
}

func TestDecodeArgon2idHash(t *testing.T) {
	t.Parallel()

	// Generate a valid hash for testing
	password := "test_password"

	validHash, err := HashPassword(password)
	require.NoError(t, err)

	tests := []struct {
		name        string
		encodedHash string
		wantErr     bool
	}{
		{
			name:        "valid hash",
			encodedHash: validHash,
			wantErr:     false,
		},
		{
			name:        "empty hash",
			encodedHash: "",
			wantErr:     true,
		},
		{
			name:        "invalid format",
			encodedHash: "invalid_format",
			wantErr:     true,
		},
		{
			name:        "partial format",
			encodedHash: "$argon2id$v=19",
			wantErr:     true,
		},
		{
			name:        "non-Argon2id algorithm",
			encodedHash: "$bcrypt$v=19$m=65536,t=3,p=4$salt$hash",
			wantErr:     true,
		},
		{
			name:        "version format error",
			encodedHash: "$argon2id$version=19$m=65536,t=3,p=4$salt$hash",
			wantErr:     true,
		},
		{
			name:        "parameter format error",
			encodedHash: "$argon2id$v=19$memory=65536,time=3,parallel=4$salt$hash",
			wantErr:     true,
		},
		{
			name:        "invalid Base64 salt",
			encodedHash: "$argon2id$v=19$m=65536,t=3,p=4$invalid_base64$hash",
			wantErr:     true,
		},
		{
			name:        "invalid Base64 hash",
			encodedHash: "$argon2id$v=19$m=65536,t=3,p=4$c2FsdA$invalid_base64",
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			params, salt, hash, err := decodeArgon2idHash(tt.encodedHash)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}

			assert.Equal(t, uint32(19*1024), params.Memory)
			assert.Equal(t, uint32(2), params.Time)
			assert.Equal(t, uint8(1), params.Threads)
			assert.Equal(t, uint32(32), params.KeyLength)
			assert.Equal(t, 16, params.SaltLength)
			assert.NotEmpty(t, salt)
			assert.NotEmpty(t, hash)
		})
	}
}

func TestUpdateHashIfNeeded(t *testing.T) {
	t.Parallel()

	// Generate a standard hash for testing
	password := "test_password"

	standardHash, err := HashPassword(password)
	require.NoError(t, err)

	// Create an old format hash (non-Argon2id)
	oldFormatHash := "$bcrypt$somehash"

	// Create an invalid format hash
	invalidHash := "invalid_hash"

	tests := []struct {
		name       string
		password   string
		storedHash string
		wantUpdate bool
		wantErr    bool
	}{
		{
			name:       "standard hash no need to update",
			password:   password,
			storedHash: standardHash,
			wantUpdate: false,
			wantErr:    false,
		},
		{
			name:       "old format hash need to update",
			password:   password,
			storedHash: oldFormatHash,
			wantUpdate: true,
			wantErr:    false,
		},
		{
			name:       "invalid hash need to update",
			password:   password,
			storedHash: invalidHash,
			wantUpdate: true,
			wantErr:    false,
		},
		{
			name:       "empty hash need to update",
			password:   password,
			storedHash: "",
			wantUpdate: true,
			wantErr:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			newHash, updated, err := UpdateHashIfNeeded(tt.password, tt.storedHash)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}

			assert.Equal(t, tt.wantUpdate, updated)
			assert.True(t, strings.HasPrefix(newHash, "$argon2id$"))
		})
	}
}

func TestNeedsRehash(t *testing.T) {
	t.Parallel()

	// Generate a standard hash for testing
	password := "test_password"

	standardHash, err := HashPassword(password)
	require.NoError(t, err)

	tests := []struct {
		name      string
		hashValue string
		want      bool
	}{
		{
			name:      "standard hash no need to rehash",
			hashValue: standardHash,
			want:      false,
		},
		{
			name:      "empty hash need to rehash",
			hashValue: "",
			want:      true,
		},
		{
			name:      "non-Argon2id hash need to rehash",
			hashValue: "$bcrypt$somehash",
			want:      true,
		},
		{
			name:      "invalid format need to rehash",
			hashValue: "invalid_hash",
			want:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tt.want, needsRehash(tt.hashValue))
		})
	}
}

func TestDefaultArgon2Params(t *testing.T) {
	t.Parallel()

	params := DefaultArgon2Params()
	require.NotNil(t, params)

	// Verify if the parameter values are as expected
	assert.Equal(t, uint32(19*1024), params.Memory)
	assert.Equal(t, uint32(2), params.Time)
	assert.Equal(t, uint8(1), params.Threads)
	assert.Equal(t, uint32(32), params.KeyLength)
	assert.Equal(t, 16, params.SaltLength)
}

func TestVerifyLegacyArgon2idHash(t *testing.T) {
	t.Parallel()

	password := "legacy_password"
	salt := make([]byte, 16)
	_, err := rand.Read(salt)
	require.NoError(t, err)

	rawHash := argon2.IDKey([]byte(password), salt, 3, 64*1024, 4, 32)
	legacyHash := fmt.Sprintf("$argon2id$v=%d$m=65536,t=3,p=4$%s$%s",
		argon2.Version,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(rawHash),
	)

	ok, err := VerifyPassword(password, legacyHash)
	require.NoError(t, err)
	assert.True(t, ok)

	ok, err = VerifyPassword("wrong_password", legacyHash)
	require.NoError(t, err)
	assert.False(t, ok)
	assert.False(t, needsRehash(legacyHash))
}

//nolint:paralleltest // Acquires all slots in package-level hashLimiter.
func TestHashPasswordBoundedConcurrency(t *testing.T) {
	for range maxHashConcurrency {
		hashLimiter <- struct{}{}
	}

	released := false
	defer func() {
		if !released {
			for range maxHashConcurrency {
				<-hashLimiter
			}
		}
	}()

	done := make(chan string, 1)
	errCh := make(chan error, 1)

	go func() {
		h, err := HashPassword("bounded_password")
		errCh <- err
		done <- h
	}()

	select {
	case <-done:
		t.Fatal("HashPassword bypassed maxHashConcurrency limiter")
	case <-time.After(30 * time.Millisecond):
	}

	<-hashLimiter
	select {
	case err := <-errCh:
		require.NoError(t, err)

		hash := <-done

		ok, vErr := VerifyPassword("bounded_password", hash)
		require.NoError(t, vErr)
		assert.True(t, ok)
	case <-time.After(5 * time.Second):
		t.Fatal("HashPassword stayed blocked after releasing limiter slot")
	}

	for range maxHashConcurrency - 1 {
		<-hashLimiter
	}

	released = true

	var wg sync.WaitGroup

	errs := make(chan error, 12)

	for range 12 {
		wg.Add(1)

		go func() {
			defer wg.Done()

			h, err := HashPassword("concurrent_password")
			if err != nil {
				errs <- err
				return
			}

			ok, err := VerifyPassword("concurrent_password", h)
			if err != nil {
				errs <- err
				return
			}

			if !ok {
				errs <- fmt.Errorf("verification failed")
			}
		}()
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		require.NoError(t, err)
	}
}

//nolint:paralleltest // Acquires all slots in package-level hashLimiter.
func TestPasswordContextCancellationWhileLimiterFull(t *testing.T) {
	storedHash, err := HashPassword("secret_password")
	require.NoError(t, err)

	for range maxHashConcurrency {
		hashLimiter <- struct{}{}
	}

	defer func() {
		for range maxHashConcurrency {
			<-hashLimiter
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err = HashPasswordContext(ctx, "secret_password")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 500*time.Millisecond)

	cCtx, cCancel := context.WithCancel(context.Background())
	cCancel()

	ok, err := VerifyPasswordContext(cCtx, "secret_password", storedHash)
	require.False(t, ok)
	require.ErrorIs(t, err, context.Canceled)
}

// Benchmark tests

func BenchmarkHashPassword(b *testing.B) {
	password := "benchmark_password"

	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, _ = HashPassword(password)
		}
	})
}

func BenchmarkVerifyPassword(b *testing.B) {
	password := "benchmark_password"

	hash, err := HashPassword(password)
	require.NoError(b, err)

	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, _ = VerifyPassword(password, hash)
		}
	})
}

func BenchmarkDecodeArgon2idHash(b *testing.B) {
	password := "benchmark_password"

	hash, err := HashPassword(password)
	require.NoError(b, err)

	b.ResetTimer()

	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, _, _, _ = decodeArgon2idHash(hash)
		}
	})
}

func BenchmarkUpdateHashIfNeeded(b *testing.B) {
	password := "benchmark_password"

	hash, err := HashPassword(password)
	require.NoError(b, err)

	b.Run("NoUpdate", func(b *testing.B) {
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				_, _, _ = UpdateHashIfNeeded(password, hash)
			}
		})
	})

	b.Run("NeedsUpdate", func(b *testing.B) {
		oldHash := "$bcrypt$somehash"

		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				_, _, _ = UpdateHashIfNeeded(password, oldHash)
			}
		})
	})
}
