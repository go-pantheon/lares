package main

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/config"
	"github.com/go-kratos/kratos/v3/config/env"
	"github.com/go-kratos/kratos/v3/config/file"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/fabrica-util/security/aes"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	"github.com/go-pantheon/lares/app/account/internal/server"
	"github.com/go-pantheon/lares/internal/admission"
	"github.com/stretchr/testify/require"
)

func TestSchemaMode(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		value   string
		present bool
		want    string
	}{
		{"", false, "verify"}, {"verify", true, "verify"}, {"init", true, "init"}, {"", true, ""}, {"1", true, ""}, {" init", true, ""}, {"INIT", true, ""},
	} {
		mode, err := schemaMode(tc.value, tc.present)
		require.Equal(t, tc.want, mode)
		require.Equal(t, tc.want == "", err != nil)
	}
}

func TestControlCommand(t *testing.T) {
	t.Parallel()

	id := server.NewAdmission().ID()
	for _, tc := range []struct {
		args []string
		want string
		err  bool
	}{
		{[]string{"-drain-status"}, "", false}, {[]string{"-drain", id}, id, false},
		{[]string{"-drain", ""}, "", true}, {[]string{"-drain"}, "", true},
		{[]string{"-drain-status", "-drain", id}, "", true}, {[]string{"-drain-status", "/tmp/other"}, "", true},
	} {
		var out bytes.Buffer
		err := controlCommand(tc.args, &out, func(_ context.Context, target string) (server.Status, error) {
			require.False(t, tc.err)
			require.Equal(t, tc.want, target)

			return server.Status{ID: id, State: "drained"}, nil
		})
		require.Equal(t, tc.err, err != nil)

		if tc.err {
			require.Empty(t, out.String())
			continue
		}

		require.Equal(t, "{\"id\":\""+id+"\",\"state\":\"drained\",\"inflight\":0,\"connections\":0}\n", out.String())
	}
}

func TestBindConflictBeforeRegistration(t *testing.T) {
	t.Parallel()

	var lc net.ListenConfig

	listener, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	defer func() { require.NoError(t, listener.Close()) }()

	a := server.NewAdmission()
	h := health.NewServer(listener.Addr().String())
	app, _, err := newApp(nil, nil, h, &conf.Label{Service: "account"}, nil, slog.Default(), a)
	require.Error(t, err)
	require.Nil(t, app)
	require.Equal(t, "starting", a.Status().State)
}

type captureRegistrar struct {
	got *registry.ServiceInstance
}

func (r *captureRegistrar) Register(_ context.Context, s *registry.ServiceInstance) error {
	r.got = s
	return nil
}

func (*captureRegistrar) Deregister(context.Context, *registry.ServiceInstance) error {
	return nil
}

func baseAccountTemplateEnv() map[string]string {
	return map[string]string{
		"PANTHEON_NODE":              "account-0",
		"PANTHEON_POD_IP":            "192.0.2.10",
		"PANTHEON_POSTGRES_SOURCE":   "postgresql://pantheon@127.0.0.1:5432/pantheon?sslmode=disable",
		"PANTHEON_POSTGRES_DATABASE": "pantheon",
		"PANTHEON_REDIS_ADDR":        "127.0.0.1:6379",
		"PANTHEON_TOKEN_KEY":         strings.Repeat("a", 32),
		"PANTHEON_SESSION_KEY":       strings.Repeat("b", 32),
		"PANTHEON_PLATFORM_KEY":      strings.Repeat("c", 32),
	}
}

func clearAccountTemplateEnv(t *testing.T) {
	t.Helper()

	for _, key := range []string{
		"PANTHEON_SERVICE", "PANTHEON_PROFILE", "PANTHEON_VERSION", "PANTHEON_COLOR",
		"PANTHEON_NODE", "PANTHEON_LANGUAGE", "PANTHEON_TRACE_ENDPOINT", "PANTHEON_POD_IP",
		"PANTHEON_POSTGRES_SOURCE", "PANTHEON_POSTGRES_DATABASE",
		"PANTHEON_REDIS_ADDR", "PANTHEON_REDIS_PASSWORD", "PANTHEON_REDIS_DIAL_TIMEOUT",
		"PANTHEON_REDIS_READ_TIMEOUT", "PANTHEON_REDIS_WRITE_TIMEOUT",
		"PANTHEON_ETCD_ENDPOINT", "PANTHEON_ETCD_USERNAME", "PANTHEON_ETCD_PASSWORD",
		"PANTHEON_ETCD_CLUSTER_ID",
		"PANTHEON_TOKEN_KEY", "PANTHEON_SESSION_KEY", "PANTHEON_PLATFORM_KEY",
		"PANTHEON_APPLE_AUD_APP", "PANTHEON_APPLE_AUD_WEB", "PANTHEON_APPLE_ISS",
		"PANTHEON_APPLE_KEY_ID", "PANTHEON_APPLE_TEAM_ID", "PANTHEON_APPLE_CLIENT_ID",
		"PANTHEON_APPLE_VALIDATOR", "PANTHEON_APPLE_SECRET", "PANTHEON_APPLE_REDIRECT_URI",
		"PANTHEON_APPLE_SA_CERTS_URL", "PANTHEON_APPLE_AUTH_TOKEN_URL",
		"PANTHEON_GOOGLE_AUD", "PANTHEON_GOOGLE_ISS1", "PANTHEON_GOOGLE_ISS2", "PANTHEON_GOOGLE_JSON",
		"PANTHEON_FACEBOOK_APP_ID", "PANTHEON_FACEBOOK_APP_SECRET",
	} {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}
}

func loadAccountTemplate(t *testing.T, tmplDir string) (*conf.Bootstrap, *conf.Registry, *conf.Secret) {
	t.Helper()

	c := config.New(
		config.WithSource(
			env.NewSource(profile.OrgPrefix),
			file.NewSource(tmplDir),
		),
	)
	defer func() { _ = c.Close() }()

	require.NoError(t, c.Load())

	var (
		bc conf.Bootstrap
		rc conf.Registry
		sc conf.Secret
	)

	require.NoError(t, c.Scan(&bc))
	require.NoError(t, c.Scan(&rc))
	require.NoError(t, c.Scan(&sc))

	return &bc, &rc, &sc
}

func buildAccountRegistrationInstance(t *testing.T, a *server.Admission, bc *conf.Bootstrap) *registry.ServiceInstance {
	t.Helper()

	httpURL, err := url.Parse("http://" + bc.GetServer().GetHttp().GetAddr())
	require.NoError(t, err)

	grpcURL, err := url.Parse("grpc://" + bc.GetServer().GetGrpc().GetAddr())
	require.NoError(t, err)

	capReg := &captureRegistrar{}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	opts := a.Registration(bc.Label, httpURL, grpcURL)
	opts = append(opts,
		kratos.Context(ctx),
		kratos.Registrar(capReg),
		kratos.AfterStart(func(context.Context) error {
			cancel()
			return nil
		}),
	)

	app := kratos.New(opts...)
	require.NoError(t, app.Run())
	require.NotNil(t, capReg.got)

	return capReg.got
}

func checkRegistrationAdmission(t *testing.T, bc *conf.Bootstrap, rc *conf.Registry) (bool, error) {
	t.Helper()

	a := server.NewAdmission()
	inst := buildAccountRegistrationInstance(t, a, bc)

	depCalled := false
	reg, cleanup, err := admission.NewRegistrar(
		rc.GetEtcd().GetEndpoints(),
		rc.GetEtcd().GetUsername(),
		rc.GetEtcd().GetPassword(),
		func(context.Context) bool {
			depCalled = true
			return false
		},
		a.Admission,
	)

	if err != nil {
		return false, err
	}

	defer cleanup()

	// dependencies returns false so Register stops immediately after validRegistration without touching etcd.
	_ = reg.Register(t.Context(), inst)

	return depCalled, nil
}

func TestAccountTemplateScanAndRegistrationContract(t *testing.T) {
	tmplDir, err := filepath.Abs("../../configs.tmpl")
	require.NoError(t, err)

	t.Run("valid_defaults_and_real_registration_contract", func(t *testing.T) {
		clearAccountTemplateEnv(t)

		for k, v := range baseAccountTemplateEnv() {
			t.Setenv(k, v)
		}

		bc, rc, sc := loadAccountTemplate(t, tmplDir)

		require.Equal(t, "lares.account.interface", bc.Label.Service)
		require.Equal(t, "DEV", bc.Label.Profile)
		require.Equal(t, "v0.0.1", bc.Label.Version)
		require.Equal(t, "local", bc.Label.Color)
		require.Equal(t, uint32(1), bc.Label.Zone)
		require.Equal(t, "account-0", bc.Label.Node)
		require.Equal(t, "en", bc.Label.Language)

		require.Equal(t, "0.0.0.0:8000", bc.Server.Health)
		require.Equal(t, "192.0.2.10:8100", bc.Server.Http.Addr)
		require.Equal(t, "192.0.2.10:9100", bc.Server.Grpc.Addr)
		require.Equal(t, 5*time.Second, bc.Server.Http.Timeout.AsDuration())
		require.Equal(t, 5*time.Second, bc.Server.Grpc.Timeout.AsDuration())

		require.Nil(t, bc.Data.Postgresql.DialTimeout)
		require.Equal(t, "pantheon", bc.Data.Postgresql.Database)
		require.Equal(t, "127.0.0.1:6379", bc.Data.Redis.Addr)
		require.False(t, bc.Data.Redis.Cluster)
		require.Equal(t, time.Second, bc.Data.Redis.DialTimeout.AsDuration())
		require.Equal(t, 500*time.Millisecond, bc.Data.Redis.ReadTimeout.AsDuration())
		require.Equal(t, 500*time.Millisecond, bc.Data.Redis.WriteTimeout.AsDuration())

		require.NotNil(t, bc.Platform.Apple)
		require.NotNil(t, bc.Platform.Google)
		require.NotNil(t, bc.Platform.Facebook)
		require.Empty(t, bc.Platform.Apple.AudApp)
		require.Empty(t, bc.Platform.Apple.AudWeb)
		require.Empty(t, bc.Platform.Google.Aud)
		require.Empty(t, bc.Platform.Facebook.AppId)

		require.Equal(t, []string{"localhost:2379"}, rc.GetEtcd().GetEndpoints())

		_, err := aes.NewAESCipher([]byte(sc.TokenKey))
		require.NoError(t, err)
		_, err = aes.NewAESCipher([]byte(sc.SessionKey))
		require.NoError(t, err)
		_, err = aes.NewAESCipher([]byte(sc.PlatformKey))
		require.NoError(t, err)

		accepted, err := checkRegistrationAdmission(t, bc, rc)
		require.NoError(t, err)
		require.True(t, accepted)
	})

	t.Run("platform_placeholders_expand", func(t *testing.T) {
		clearAccountTemplateEnv(t)

		for k, v := range baseAccountTemplateEnv() {
			t.Setenv(k, v)
		}

		t.Setenv("PANTHEON_APPLE_AUD_APP", "com.example.app")
		t.Setenv("PANTHEON_APPLE_AUD_WEB", "com.example.web")
		t.Setenv("PANTHEON_APPLE_ISS", "https://appleid.apple.com")
		t.Setenv("PANTHEON_APPLE_KEY_ID", "KEY123")
		t.Setenv("PANTHEON_APPLE_TEAM_ID", "TEAM123")
		t.Setenv("PANTHEON_APPLE_CLIENT_ID", "client-1")
		t.Setenv("PANTHEON_APPLE_VALIDATOR", "validator-1")
		t.Setenv("PANTHEON_APPLE_"+"SECRET", "apple-placeholder")
		t.Setenv("PANTHEON_APPLE_REDIRECT_URI", "https://example.invalid/cb")
		t.Setenv("PANTHEON_APPLE_SA_CERTS_URL", "https://appleid.apple.com/auth/keys")
		t.Setenv("PANTHEON_APPLE_AUTH_TOKEN_URL", "https://appleid.apple.com/auth/token")
		t.Setenv("PANTHEON_GOOGLE_AUD", "google-aud")
		t.Setenv("PANTHEON_GOOGLE_ISS1", "accounts.google.com")
		t.Setenv("PANTHEON_GOOGLE_ISS2", "https://accounts.google.com")
		t.Setenv("PANTHEON_GOOGLE_JSON", "{}")
		t.Setenv("PANTHEON_FACEBOOK_APP_ID", "fb-app")
		t.Setenv("PANTHEON_FACEBOOK_APP_"+"SECRET", "fb-placeholder")

		bc, _, _ := loadAccountTemplate(t, tmplDir)
		require.Equal(t, "com.example.app", bc.Platform.Apple.AudApp)
		require.Equal(t, "com.example.web", bc.Platform.Apple.AudWeb)
		require.Equal(t, "apple-placeholder", bc.Platform.Apple.Secret)
		require.Equal(t, "https://appleid.apple.com/auth/keys", bc.Platform.Apple.AppleSaCertsUrl)
		require.Equal(t, "https://appleid.apple.com/auth/token", bc.Platform.Apple.AppleAuthTokenUrl)
		require.Equal(t, "google-aud", bc.Platform.Google.Aud)
		require.Equal(t, "{}", bc.Platform.Google.Json)
		require.Equal(t, "fb-app", bc.Platform.Facebook.AppId)
		require.Equal(t, "fb-placeholder", bc.Platform.Facebook.AppSecret)
	})

	for _, tc := range []struct {
		name      string
		unset     string
		override  map[string]string
		alter     func(*conf.Bootstrap)
		expectErr bool
	}{
		{name: "missing_node", unset: "PANTHEON_NODE"},
		{name: "invalid_node", override: map[string]string{"PANTHEON_NODE": "Account_0"}},
		{name: "missing_pod_ip", unset: "PANTHEON_POD_IP"},
		{name: "unspecified_pod_ip", override: map[string]string{"PANTHEON_POD_IP": "0.0.0.0"}},
		{name: "wrong_service_name", override: map[string]string{"PANTHEON_SERVICE": "lares.notice.interface"}},
		{name: "legacy_ports_8001_9001", alter: func(b *conf.Bootstrap) {
			b.Server.Http.Addr = "192.0.2.10:8001"
			b.Server.Grpc.Addr = "192.0.2.10:9001"
		}},
		{name: "mismatched_http_grpc_ip", alter: func(b *conf.Bootstrap) {
			b.Server.Grpc.Addr = "192.0.2.11:9100"
		}},
		{name: "empty_etcd_endpoint", override: map[string]string{"PANTHEON_ETCD_ENDPOINT": ""}, expectErr: true},
		{name: "invalid_cluster_id", override: map[string]string{"PANTHEON_ETCD_CLUSTER_ID": "not-a-uint64"}, expectErr: true},
	} {
		t.Run("registration_rejects_"+tc.name, func(t *testing.T) {
			clearAccountTemplateEnv(t)

			for k, v := range baseAccountTemplateEnv() {
				if k == tc.unset {
					continue
				}

				t.Setenv(k, v)
			}

			for k, v := range tc.override {
				t.Setenv(k, v)
			}

			bc, rc, _ := loadAccountTemplate(t, tmplDir)
			if tc.alter != nil {
				tc.alter(bc)
			}

			accepted, err := checkRegistrationAdmission(t, bc, rc)
			if tc.expectErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			require.False(t, accepted)
		})
	}
}

func TestServeRejectsMissingRequiredSections(t *testing.T) {
	t.Parallel()

	makeComplete := func() *conf.Bootstrap {
		return &conf.Bootstrap{
			Label:    &conf.Label{Service: "lares.account.interface", Language: "en"},
			Log:      &conf.Log{Type: "zap", Level: "debug"},
			Trace:    &conf.Trace{Endpoint: "http://localhost:14268/api/traces"},
			Platform: &conf.Platform{Apple: &conf.Apple{}, Google: &conf.Google{}, Facebook: &conf.Facebook{}},
			Server: &conf.Server{
				Health: "0.0.0.0:8000",
				Http:   &conf.Server_HTTP{Addr: "192.0.2.10:8100"},
				Grpc:   &conf.Server_GRPC{Addr: "192.0.2.10:9100"},
			},
			Data: &conf.Data{
				Postgresql: &conf.Data_Postgresql{Database: "pantheon"},
				Redis:      &conf.Data_Redis{Addr: "127.0.0.1:6379"},
			},
		}
	}

	for _, tc := range []struct {
		name  string
		alter func(*conf.Bootstrap)
	}{
		{name: "missing_health", alter: func(b *conf.Bootstrap) { b.Server.Health = "" }},
		{name: "missing_http", alter: func(b *conf.Bootstrap) { b.Server.Http = nil }},
		{name: "missing_grpc", alter: func(b *conf.Bootstrap) { b.Server.Grpc = nil }},
		{name: "missing_log", alter: func(b *conf.Bootstrap) { b.Log = nil }},
		{name: "missing_trace", alter: func(b *conf.Bootstrap) { b.Trace = nil }},
		{name: "missing_platform", alter: func(b *conf.Bootstrap) { b.Platform = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			bc := makeComplete()
			tc.alter(bc)
			err := serve(nil, bc)
			require.EqualError(t, err, "incomplete account service configuration")
		})
	}
}

func TestAccountTemplateSubprocessBehavior(t *testing.T) {
	t.Parallel()

	if os.Getenv("LARES_ACCOUNT_TMPL_CHILD") == "1" {
		os.Args = append([]string{"account"}, os.Args[3:]...)

		main()

		return
	}

	exe, err := os.Executable()
	require.NoError(t, err)

	tmplDir, err := filepath.Abs("../../configs.tmpl")
	require.NoError(t, err)

	t.Run("verify_rejects_missing_secrets_without_leaking", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestAccountTemplateSubprocessBehavior$", "--")
		cmd.Args = append(cmd.Args, "-conf", tmplDir)
		cmd.Env = []string{
			"LARES_ACCOUNT_TMPL_CHILD=1",
			"GOMAXPROCS=2",
			"PANTHEON_POSTGRES_SOURCE=postgresql://pantheon:" + "synthetic-marker@127.0.0.1:5432/pantheon?sslmode=disable",
		}

		output, runErr := cmd.CombinedOutput()
		require.Error(t, runErr)
		require.NotNil(t, cmd.ProcessState)
		require.Equal(t, 1, cmd.ProcessState.ExitCode())
		require.Contains(t, string(output), "account command failed")
		require.NotContains(t, string(output), "synthetic-marker")
	})

	t.Run("verify_rejects_missing_postgres_database", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestAccountTemplateSubprocessBehavior$", "--")
		cmd.Args = append(cmd.Args, "-conf", tmplDir)
		cmd.Env = []string{
			"LARES_ACCOUNT_TMPL_CHILD=1",
			"GOMAXPROCS=2",
			"PANTHEON_NODE=account-0",
			"PANTHEON_POD_IP=192.0.2.10",
			"PANTHEON_POSTGRES_SOURCE=postgresql://pantheon:" + "synthetic-marker@127.0.0.1:5432/pantheon?sslmode=disable",
			"PANTHEON_REDIS_ADDR=127.0.0.1:6379",
			"PANTHEON_TOKEN_KEY=" + strings.Repeat("a", 32),
			"PANTHEON_SESSION_KEY=" + strings.Repeat("b", 32),
			"PANTHEON_PLATFORM_KEY=" + strings.Repeat("c", 32),
		}

		output, runErr := cmd.CombinedOutput()
		require.Error(t, runErr)
		require.NotNil(t, cmd.ProcessState)
		require.Equal(t, 1, cmd.ProcessState.ExitCode())
		require.Contains(t, string(output), "account command failed")
		require.NotContains(t, string(output), "synthetic-marker")
	})

	t.Run("init_branch_unchanged_with_template", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestAccountTemplateSubprocessBehavior$", "--")
		cmd.Args = append(cmd.Args, "-conf", tmplDir)
		cmd.Env = []string{
			"LARES_ACCOUNT_TMPL_CHILD=1",
			"GOMAXPROCS=2",
			"PANTHEON_SCHEMA_MODE=init",
			"PANTHEON_RUN_ID=invalid-batch",
		}

		output, runErr := cmd.CombinedOutput()
		require.Error(t, runErr)
		require.NotNil(t, cmd.ProcessState)
		require.Equal(t, 1, cmd.ProcessState.ExitCode())
		require.Equal(t, "account init failed stage=batch\n", string(output))
	})
}
