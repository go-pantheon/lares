package main

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-kratos/kratos/v3/transport/grpc"
	"github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-kit/xlog"
	"github.com/go-pantheon/fabrica-net/http/health"
	"github.com/go-pantheon/fabrica-util/security/aes"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	ifacev1 "github.com/go-pantheon/lares/app/account/internal/http/service/v1"
	"github.com/go-pantheon/lares/app/account/internal/server"
	"github.com/go-pantheon/lares/internal/admission"
	"github.com/go-pantheon/lares/internal/startup"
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
		"PANTHEON_SID",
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

	bc, rc, sc, stage, err := loadConfig(tmplDir, true)
	require.NoError(t, err)
	require.Empty(t, stage)

	return bc, rc, sc
}

func captureRegistrationInstance(t *testing.T, a *server.Admission, bc *conf.Bootstrap, httpURL, grpcURL *url.URL) *registry.ServiceInstance {
	t.Helper()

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

func checkRegistrationAdmission(t *testing.T, a *server.Admission, inst *registry.ServiceInstance, rc *conf.Registry) (bool, error) {
	t.Helper()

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

	t.Run("valid_defaults_and_real_kratos_endpoints", func(t *testing.T) {
		clearAccountTemplateEnv(t)

		for k, v := range baseAccountTemplateEnv() {
			t.Setenv(k, v)
		}

		t.Setenv("PANTHEON_POD_IP", "127.0.0.1")

		bc, rc, sc := loadAccountTemplate(t, tmplDir)

		require.Equal(t, "lares.account.interface", bc.Label.Service)
		require.Equal(t, "DEV", bc.Label.Profile)
		require.Equal(t, "v0.0.1", bc.Label.Version)
		require.Equal(t, "local", bc.Label.Color)
		require.Equal(t, uint32(1), bc.Label.Zone)
		require.Equal(t, "account-0", bc.Label.Node)
		require.Equal(t, "en", bc.Label.Language)

		require.Equal(t, "0.0.0.0:8000", bc.Server.Health)
		require.Equal(t, "127.0.0.1:8100", bc.Server.Http.Addr)
		require.Equal(t, "127.0.0.1:9100", bc.Server.Grpc.Addr)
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

		require.NoError(t, validateAccountEndpoints(bc.Server.Http.Addr, bc.Server.Grpc.Addr))

		var lc net.ListenConfig

		httpLis, err := lc.Listen(t.Context(), "tcp", bc.Server.Http.Addr)
		require.NoError(t, err)

		defer func() { require.NoError(t, httpLis.Close()) }()

		grpcLis, err := lc.Listen(t.Context(), "tcp", bc.Server.Grpc.Addr)
		require.NoError(t, err)

		defer func() { require.NoError(t, grpcLis.Close()) }()

		hs := http.NewServer(http.Address(bc.Server.Http.Addr), http.Listener(httpLis))
		gs := grpc.NewServer(grpc.Address(bc.Server.Grpc.Addr), grpc.Listener(grpcLis))

		httpURL, err := hs.Endpoint()
		require.NoError(t, err)

		grpcURL, err := gs.Endpoint()
		require.NoError(t, err)

		a := server.NewAdmission()
		inst := captureRegistrationInstance(t, a, bc, httpURL, grpcURL)
		require.Equal(t, []string{"http://127.0.0.1:8100", "grpc://127.0.0.1:9100"}, inst.Endpoints)

		accepted, err := checkRegistrationAdmission(t, a, inst, rc)
		require.NoError(t, err)
		require.True(t, accepted)
	})

	for _, tc := range []struct {
		name     string
		podIP    string
		wantHTTP string
		wantGRPC string
	}{
		{name: "ipv4_unicast", podIP: "192.0.2.10", wantHTTP: "192.0.2.10:8100", wantGRPC: "192.0.2.10:9100"},
		{name: "ipv6_loopback", podIP: "[::1]", wantHTTP: "[::1]:8100", wantGRPC: "[::1]:9100"},
		{name: "ipv6_unicast", podIP: "[2001:db8::1]", wantHTTP: "[2001:db8::1]:8100", wantGRPC: "[2001:db8::1]:9100"},
	} {
		t.Run("valid_neighbor_"+tc.name, func(t *testing.T) {
			clearAccountTemplateEnv(t)

			for k, v := range baseAccountTemplateEnv() {
				t.Setenv(k, v)
			}

			t.Setenv("PANTHEON_POD_IP", tc.podIP)

			bc, rc, _ := loadAccountTemplate(t, tmplDir)
			require.Equal(t, tc.wantHTTP, bc.Server.Http.Addr)
			require.Equal(t, tc.wantGRPC, bc.Server.Grpc.Addr)
			require.NoError(t, validateAccountEndpoints(bc.Server.Http.Addr, bc.Server.Grpc.Addr))

			httpURL, err := url.Parse("http://" + bc.Server.Http.Addr)
			require.NoError(t, err)

			grpcURL, err := url.Parse("grpc://" + bc.Server.Grpc.Addr)
			require.NoError(t, err)

			a := server.NewAdmission()
			inst := captureRegistrationInstance(t, a, bc, httpURL, grpcURL)

			accepted, err := checkRegistrationAdmission(t, a, inst, rc)
			require.NoError(t, err)
			require.True(t, accepted)
		})
	}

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
}

func TestAccountTemplateRejectsInvalidConfig(t *testing.T) {
	tmplDir, err := filepath.Abs("../../configs.tmpl")
	require.NoError(t, err)

	for _, tc := range []struct {
		name     string
		unset    string
		override map[string]string
		wantErr  string
	}{
		{name: "missing_pod_ip", unset: "PANTHEON_POD_IP", wantErr: "invalid account endpoints"},
		{name: "unspecified_pod_ip", override: map[string]string{"PANTHEON_POD_IP": "0.0.0.0"}, wantErr: "invalid account endpoints"},
		{name: "unspecified_ipv6_pod_ip", override: map[string]string{"PANTHEON_POD_IP": "[::]"}, wantErr: "invalid account endpoints"},
		{name: "ipv4_in_ipv6_pod_ip", override: map[string]string{"PANTHEON_POD_IP": "[::ffff:127.0.0.1]"}, wantErr: "invalid account endpoints"},
		{name: "hostname_pod_ip", override: map[string]string{"PANTHEON_POD_IP": "localhost"}, wantErr: "invalid account endpoints"},
		{name: "missing_redis_addr", unset: "PANTHEON_REDIS_ADDR", wantErr: "redis address is required"},
		{name: "whitespace_redis_addr", override: map[string]string{"PANTHEON_REDIS_ADDR": "   "}, wantErr: "redis address is required"},
	} {
		t.Run("serve_rejects_template_"+tc.name, func(t *testing.T) {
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

			bc, _, _ := loadAccountTemplate(t, tmplDir)
			stage, serveErr := serve(bc, nil, nil)
			require.Equal(t, startup.StageConfigRequired, stage)
			require.EqualError(t, serveErr, tc.wantErr)
		})
	}

	for _, tc := range []struct {
		name      string
		unset     string
		override  map[string]string
		expectErr bool
	}{
		{name: "missing_node", unset: "PANTHEON_NODE"},
		{name: "invalid_node", override: map[string]string{"PANTHEON_NODE": "Account_0"}},
		{name: "wrong_service_name", override: map[string]string{"PANTHEON_SERVICE": "lares.notice.interface"}},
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

			httpURL, err := url.Parse("http://" + bc.Server.Http.Addr)
			require.NoError(t, err)

			grpcURL, err := url.Parse("grpc://" + bc.Server.Grpc.Addr)
			require.NoError(t, err)

			a := server.NewAdmission()
			inst := captureRegistrationInstance(t, a, bc, httpURL, grpcURL)

			accepted, err := checkRegistrationAdmission(t, a, inst, rc)
			if tc.expectErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			require.False(t, accepted)
		})
	}
}

func TestServeRejectsInvalidBootstrap(t *testing.T) {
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
		name    string
		alter   func(*conf.Bootstrap)
		wantErr string
	}{
		{name: "missing_health", alter: func(b *conf.Bootstrap) { b.Server.Health = "" }, wantErr: "incomplete account service configuration"},
		{name: "missing_http", alter: func(b *conf.Bootstrap) { b.Server.Http = nil }, wantErr: "incomplete account service configuration"},
		{name: "missing_grpc", alter: func(b *conf.Bootstrap) { b.Server.Grpc = nil }, wantErr: "incomplete account service configuration"},
		{name: "missing_log", alter: func(b *conf.Bootstrap) { b.Log = nil }, wantErr: "incomplete account service configuration"},
		{name: "missing_trace", alter: func(b *conf.Bootstrap) { b.Trace = nil }, wantErr: "incomplete account service configuration"},
		{name: "missing_platform", alter: func(b *conf.Bootstrap) { b.Platform = nil }, wantErr: "incomplete account service configuration"},
		{name: "empty_http_addr", alter: func(b *conf.Bootstrap) { b.Server.Http.Addr = "" }, wantErr: "invalid account endpoints"},
		{name: "missing_host_http_addr", alter: func(b *conf.Bootstrap) { b.Server.Http.Addr = ":8100" }, wantErr: "invalid account endpoints"},
		{name: "unspecified_http_grpc_addr", alter: func(b *conf.Bootstrap) {
			b.Server.Http.Addr = "0.0.0.0:8100"
			b.Server.Grpc.Addr = "0.0.0.0:9100"
		}, wantErr: "invalid account endpoints"},
		{name: "legacy_ports_8001_9001", alter: func(b *conf.Bootstrap) {
			b.Server.Http.Addr = "192.0.2.10:8001"
			b.Server.Grpc.Addr = "192.0.2.10:9001"
		}, wantErr: "invalid account endpoints"},
		{name: "mismatched_http_grpc_ip", alter: func(b *conf.Bootstrap) {
			b.Server.Grpc.Addr = "192.0.2.11:9100"
		}, wantErr: "invalid account endpoints"},
		{name: "non_canonical_ipv6", alter: func(b *conf.Bootstrap) {
			b.Server.Http.Addr = "[2001:0db8::1]:8100"
			b.Server.Grpc.Addr = "[2001:0db8::1]:9100"
		}, wantErr: "invalid account endpoints"},
		{name: "ipv6_with_zone", alter: func(b *conf.Bootstrap) {
			b.Server.Http.Addr = "[fe80::1%eth0]:8100"
			b.Server.Grpc.Addr = "[fe80::1%eth0]:9100"
		}, wantErr: "invalid account endpoints"},
		{name: "nil_redis", alter: func(b *conf.Bootstrap) { b.Data.Redis = nil }, wantErr: "redis address is required"},
		{name: "empty_redis_addr", alter: func(b *conf.Bootstrap) { b.Data.Redis.Addr = "" }, wantErr: "redis address is required"},
		{name: "whitespace_redis_addr", alter: func(b *conf.Bootstrap) { b.Data.Redis.Addr = " \t " }, wantErr: "redis address is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			bc := makeComplete()
			tc.alter(bc)
			stage, err := serve(bc, nil, nil)
			require.Equal(t, startup.StageConfigRequired, stage)
			require.EqualError(t, err, tc.wantErr)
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

	const sentinel = "synthetic-account-sentinel-marker"

	validEnv := func(omit string, overrides map[string]string) []string {
		envMap := map[string]string{
			"LARES_ACCOUNT_TMPL_CHILD":   "1",
			"GOMAXPROCS":                 "2",
			"PANTHEON_PROFILE":           sentinel + "-profile",
			"PANTHEON_NODE":              "account-0",
			"PANTHEON_POD_IP":            "192.0.2.10",
			"PANTHEON_POSTGRES_SOURCE":   "postgresql://pantheon:" + sentinel + "@127.0.0.1:5432/pantheon?sslmode=disable",
			"PANTHEON_POSTGRES_DATABASE": "pantheon",
			"PANTHEON_REDIS_ADDR":        "127.0.0.1:6379",
			"PANTHEON_TOKEN_KEY":         strings.Repeat("a", 32),
			"PANTHEON_SESSION_KEY":       strings.Repeat("b", 32),
			"PANTHEON_PLATFORM_KEY":      strings.Repeat("c", 32),
		}

		delete(envMap, omit)

		for k, v := range overrides {
			envMap[k] = v
		}

		out := make([]string, 0, len(envMap))
		for k, v := range envMap {
			out = append(out, k+"="+v)
		}

		return out
	}

	for _, tc := range []struct {
		name      string
		omit      string
		overrides map[string]string
		wantStage string
	}{
		{name: "verify_rejects_missing_pod_ip", omit: "PANTHEON_POD_IP", wantStage: startup.StageConfigRequired},
		{name: "verify_rejects_unspecified_pod_ip", overrides: map[string]string{"PANTHEON_POD_IP": "0.0.0.0"}, wantStage: startup.StageConfigRequired},
		{name: "verify_rejects_missing_redis_addr", omit: "PANTHEON_REDIS_ADDR", wantStage: startup.StageConfigRequired},
		{name: "verify_rejects_whitespace_redis_addr", overrides: map[string]string{"PANTHEON_REDIS_ADDR": "   "}, wantStage: startup.StageConfigRequired},
		{name: "verify_rejects_missing_secrets_without_leaking", omit: "PANTHEON_TOKEN_KEY", wantStage: startup.StageDependencyInit},
		{name: "verify_rejects_missing_postgres_database", omit: "PANTHEON_POSTGRES_DATABASE", wantStage: startup.StageDependencyInit},
		{
			name: "verify_rejects_bad_redis_addr_without_goredis_stderr_leak",
			overrides: map[string]string{
				"PANTHEON_REDIS_ADDR":         "127.0.0.1:" + sentinel + ":6379",
				"PANTHEON_REDIS_DIAL_TIMEOUT": "0.1s",
			},
			wantStage: startup.StageDependencyInit,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestAccountTemplateSubprocessBehavior$", "--")
			cmd.Args = append(cmd.Args, "-conf", tmplDir)
			cmd.Env = validEnv(tc.omit, tc.overrides)

			var stdout, stderr bytes.Buffer

			cmd.Stdout = &stdout
			cmd.Stderr = &stderr

			runErr := cmd.Run()
			require.Error(t, runErr)
			require.NotNil(t, cmd.ProcessState)
			require.Equal(t, 1, cmd.ProcessState.ExitCode())
			require.Empty(t, stdout.String())
			require.Equal(t, "account command failed stage="+tc.wantStage+"\n", stderr.String())
			require.NotContains(t, stderr.String(), sentinel)
		})
	}

	for _, tc := range []struct {
		name      string
		body      string
		writeFile bool
		args      []string
		wantStage string
	}{
		{name: "bad_args", args: []string{"-bad=" + sentinel}, wantStage: startup.StageArguments},
		{name: "bad_control", args: []string{"-drain-status", sentinel}, wantStage: startup.StageControl},
		{name: "missing_conf", args: []string{"-conf", "missing-" + sentinel}, wantStage: startup.StageConfigLoad},
		{name: "malformed_yaml", body: "data:\n  postgresql:\n    source: postgres://u:" + sentinel + "@localhost/db\n  bad: [", writeFile: true, wantStage: startup.StageConfigLoad},
		{name: "bad_data_type", body: `{"data":"` + sentinel + `"}`, writeFile: true, wantStage: startup.StageConfigScan},
		{name: "empty_object", body: `{}`, writeFile: true, wantStage: startup.StageConfigRequired},
		{name: "empty_dir", wantStage: startup.StageConfigRequired},
	} {
		t.Run("startup_stage_"+tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			args := tc.args

			if args == nil {
				confDir := filepath.Join(dir, "conf")
				require.NoError(t, os.MkdirAll(confDir, 0o700))

				if tc.writeFile {
					require.NoError(t, os.WriteFile(filepath.Join(confDir, "config.yaml"), []byte(tc.body), 0o600))
				}

				args = []string{"-conf", confDir}
			}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestAccountTemplateSubprocessBehavior$", "--")
			cmd.Args = append(cmd.Args, args...)
			cmd.Dir = dir
			cmd.Env = []string{"LARES_ACCOUNT_TMPL_CHILD=1", "GOMAXPROCS=2"}

			var stdout, stderr bytes.Buffer

			cmd.Stdout = &stdout
			cmd.Stderr = &stderr

			runErr := cmd.Run()
			require.Error(t, runErr)
			require.NotNil(t, cmd.ProcessState)
			require.Equal(t, 1, cmd.ProcessState.ExitCode())
			require.Empty(t, stdout.String())
			require.Equal(t, "account command failed stage="+tc.wantStage+"\n", stderr.String())
			require.NotContains(t, stderr.String(), sentinel)
		})
	}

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

type gateTestRegistrar struct {
	registerFn func(context.Context, *registry.ServiceInstance) error
}

func (r gateTestRegistrar) Register(ctx context.Context, s *registry.ServiceInstance) error {
	if r.registerFn != nil {
		return r.registerFn(ctx, s)
	}

	return nil
}

func (gateTestRegistrar) Deregister(context.Context, *registry.ServiceInstance) error {
	return nil
}

func TestAccountRuntimeLogGate(t *testing.T) {
	t.Parallel()

	const sentinel = "LARES_R57_SENTINEL"

	if mode := os.Getenv("LARES_ACCOUNT_GATE_CHILD"); mode != "" {
		startup.InitRedisLogger()

		logState := startup.SilenceLogs()
		a := server.NewAdmission()
		label := &conf.Label{
			Service: "lares.account.interface",
			Profile: sentinel + "-profile",
			Version: "v0.0.1",
			Color:   "local",
			Zone:    1,
			Node:    sentinel + "-node",
		}

		serviceLogger, gatedLogger, openLogs := startup.NewGatedLogger(func() *slog.Logger {
			return xlog.Init("json", "info", label.Profile, label.Color, label.Service, label.Version, label.Node)
		})

		opened := make(chan struct{})
		disarm := startup.ArmRuntimeLogs(func() {
			openLogs()
			logState.RestoreWithLogger(serviceLogger)
			close(opened)
		})

		var rr registry.Registrar

		switch mode {
		case "register_fail":
			rr = gateTestRegistrar{registerFn: func(context.Context, *registry.ServiceInstance) error {
				return context.DeadlineExceeded
			}}
		case "retire_before_open":
			rr = gateTestRegistrar{registerFn: func(context.Context, *registry.ServiceInstance) error {
				a.Drain(a.ID())

				return nil
			}}
		case "register_ok":
			rr = gateTestRegistrar{}
		}

		const addr = "127.0.0.1:0"

		app, cleanup, err := newAppWithControl(
			http.NewServer(http.Address(addr)),
			grpc.NewServer(grpc.Address(addr)),
			health.NewServer(addr),
			label,
			rr,
			gatedLogger,
			a,
			func() (func(), error) { return func() {}, nil },
		)
		if err != nil {
			disarm()
			exitOnStageError(startup.StageDependencyInit, err)
		}

		stopCh := make(chan struct{})

		if mode == "register_ok" || mode == "retire_before_open" {
			signal.Notify(make(chan os.Signal, 1), syscall.SIGTERM)

			go func() {
				if mode == "register_ok" {
					<-opened
					slog.Info("runtime-default-restored")
					gatedLogger.Info("runtime-gated-restored")
				}

				time.Sleep(30 * time.Millisecond)

				ticker := time.NewTicker(20 * time.Millisecond)
				defer ticker.Stop()

				for {
					select {
					case <-stopCh:
						return
					case <-ticker.C:
						_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
					}
				}
			}()
		}

		runErr := app.Run()

		close(stopCh)
		cleanup()
		disarm()

		if runErr != nil {
			exitOnStageError(startup.StageRun, runErr)
		}

		os.Exit(0)
	}

	exe, err := os.Executable()
	require.NoError(t, err)

	for _, tc := range []struct {
		mode       string
		wantExit   int
		wantStderr string
		wantOpen   bool
	}{
		{mode: "register_fail", wantExit: 1, wantStderr: "account command failed stage=run\n", wantOpen: false},
		{mode: "retire_before_open", wantExit: 0, wantStderr: "", wantOpen: false},
		{mode: "register_ok", wantExit: 0, wantStderr: "", wantOpen: true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()

			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestAccountRuntimeLogGate$")
			cmd.Env = []string{"LARES_ACCOUNT_GATE_CHILD=" + tc.mode, "GOMAXPROCS=2"}

			var stdout, stderr bytes.Buffer

			cmd.Stdout = &stdout
			cmd.Stderr = &stderr

			runErr := cmd.Run()
			require.NotNil(t, cmd.ProcessState)
			require.Equal(t, tc.wantExit, cmd.ProcessState.ExitCode())
			require.Equal(t, tc.wantStderr, stderr.String())

			if tc.wantOpen {
				require.NoError(t, runErr)
				require.Contains(t, stdout.String(), "runtime-default-restored")
				require.Contains(t, stdout.String(), "runtime-gated-restored")
			} else {
				require.Empty(t, stdout.String())
				require.NotContains(t, stdout.String(), sentinel)
				require.NotContains(t, stderr.String(), sentinel)
			}
		})
	}
}

//nolint:paralleltest // mutates process-wide PANTHEON_* env vars.
func TestServeSIDStartupValidation(t *testing.T) {
	tmplDir, err := filepath.Abs("../../configs.tmpl")
	require.NoError(t, err)

	clearAccountTemplateEnv(t)

	sid, err := ifacev1.ResolveSIDFromEnv()
	require.NoError(t, err)
	require.Equal(t, ifacev1.ServerID(1), sid)

	for _, valid := range []struct {
		raw  string
		want ifacev1.ServerID
	}{
		{"1", 1},
		{"7", 7},
	} {
		t.Setenv(ifacev1.EnvSID, valid.raw)
		got, resolveErr := ifacev1.ResolveSIDFromEnv()
		require.NoError(t, resolveErr, valid.raw)
		require.Equal(t, valid.want, got, valid.raw)
	}

	for _, bad := range []string{"", "0", "01", "07", "+1", "-1", " 7", "7 ", "bad-sid-sentinel", "9223372036854775808"} {
		clearAccountTemplateEnv(t)

		for k, v := range baseAccountTemplateEnv() {
			t.Setenv(k, v)
		}

		t.Setenv(ifacev1.EnvSID, bad)

		bc, rc, sc := loadAccountTemplate(t, tmplDir)
		stage, serveErr := serve(bc, rc, sc)
		require.Error(t, serveErr, bad)
		require.Equal(t, startup.StageConfigRequired, stage, bad)
		require.NotContains(t, serveErr.Error(), "bad-sid-sentinel", bad)
	}

	for _, badColor := range []string{"", " ", " blue", "blue ", "Blue", "1blue", "-blue", "blue_1", "bad-COLOR-sentinel", strings.Repeat("a", 33)} {
		clearAccountTemplateEnv(t)

		for k, v := range baseAccountTemplateEnv() {
			t.Setenv(k, v)
		}

		t.Setenv("PANTHEON_COLOR", badColor)

		bc, rc, sc := loadAccountTemplate(t, tmplDir)
		stage, serveErr := serve(bc, rc, sc)
		require.Error(t, serveErr, badColor)
		require.Equal(t, startup.StageConfigRequired, stage, badColor)
		require.NotContains(t, serveErr.Error(), "bad-COLOR-sentinel", badColor)
	}
}
