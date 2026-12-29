package server

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	adminbiz "github.com/go-pantheon/lares/app/notice/internal/admin/biz"
	adminsvc "github.com/go-pantheon/lares/app/notice/internal/admin/service/v1"
	"github.com/go-pantheon/lares/app/notice/internal/conf"
	httpbiz "github.com/go-pantheon/lares/app/notice/internal/http/biz"
	httpsvc "github.com/go-pantheon/lares/app/notice/internal/http/service/v1"
	adminv1 "github.com/go-pantheon/lares/gen/api/server/notice/admin/notice/v1"
	"github.com/go-pantheon/lares/internal/admission"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

const privacyMarker = "synthetic-notice-marker"

type privacyNoticeRepo struct {
	mode string
}

func (r *privacyNoticeRepo) NoticeList(context.Context, time.Time) ([]*httpbiz.Notice, error) {
	switch r.mode {
	case "panic":
		panic(privacyMarker)
	case "error":
		return nil, xerrors.APIDBFailed(privacyMarker).WithMetadata(map[string]string{"dsn": privacyMarker}).WithCause(errors.New(privacyMarker))
	default:
		return []*httpbiz.Notice{{Title: privacyMarker, Content: privacyMarker}}, nil
	}
}

type privacyAdminRepo struct{}

func (privacyAdminRepo) GetList(context.Context, int64, int64) ([]*adminbiz.Notice, error) {
	return nil, xerrors.APIDBFailed(privacyMarker).WithMetadata(map[string]string{"sql": privacyMarker}).WithCause(errors.New(privacyMarker))
}

func (privacyAdminRepo) Count(context.Context) (int64, error) {
	return 0, errors.New(privacyMarker)
}

func (privacyAdminRepo) GetById(_ context.Context, id int64) (*adminbiz.Notice, error) {
	if id == 999 {
		panic(privacyMarker)
	}

	return nil, errors.New(privacyMarker)
}

func (privacyAdminRepo) Insert(_ context.Context, n *adminbiz.Notice) error {
	switch n.Title {
	case "panic-test":
		panic(privacyMarker)
	case "err-test":
		return xerrors.APIDBFailed(privacyMarker).WithCause(errors.New(privacyMarker))
	default:
		return nil
	}
}

func (privacyAdminRepo) UpdateById(_ context.Context, n *adminbiz.Notice) error {
	if n.Title == "panic-test" {
		panic(privacyMarker)
	}

	return xerrors.APINotFound(privacyMarker).WithMetadata(map[string]string{"detail": privacyMarker})
}

func (privacyAdminRepo) DeleteById(_ context.Context, id int64) error {
	if id == 999 {
		panic(privacyMarker)
	}

	return errors.New(privacyMarker)
}

func TestNoticeHTTPPrivacy(t *testing.T) {
	t.Parallel()

	var logs bytes.Buffer

	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	httpRepo := &privacyNoticeRepo{mode: "error"}
	iface := httpsvc.NewNoticeInterface(logger, httpbiz.NewNoticeUseCase(httpRepo, logger))
	adm := adminsvc.NewNoticeAdmin(logger, adminbiz.NewNoticeUseCase(privacyAdminRepo{}, logger))

	a := admission.NewNotice()
	a.Refresh(time.Now(), true)

	srv := NewHTTPServer(&conf.Label{Profile: "dev"}, &conf.Server{Http: &conf.Server_HTTP{}}, logger, iface, adm, a)

	for _, tc := range []struct {
		name, method, path, body, contentType, repoMode string
		status                                          int
		expectLog                                       bool
	}{
		{"public_error", http.MethodGet, "/notices/v1/list", "", "application/json", "error", http.StatusOK, true},
		{"public_panic", http.MethodGet, "/notices/v1/list", "", "application/json", "panic", http.StatusInternalServerError, true},
		{"admin_get_error", http.MethodGet, "/admin/notices/1", "", "application/json", "", http.StatusInternalServerError, true},
		{"admin_get_panic", http.MethodGet, "/admin/notices/999", "", "application/json", "", http.StatusInternalServerError, true},
		{"admin_list_error", http.MethodGet, "/admin/notices/list", "", "application/json", "", http.StatusInternalServerError, true},
		{"admin_create_ok", http.MethodPost, "/admin/notices/create", `{"item":{"title":"` + privacyMarker + `","content":"` + privacyMarker + `","startTime":"10","endTime":"20"}}`, "application/json", "", http.StatusOK, true},
		{"admin_create_error", http.MethodPost, "/admin/notices/create", `{"item":{"title":"err-test","content":"` + privacyMarker + `","startTime":"10","endTime":"20"}}`, "application/json", "", http.StatusInternalServerError, true},
		{"admin_create_panic", http.MethodPost, "/admin/notices/create", `{"item":{"title":"panic-test","content":"` + privacyMarker + `","startTime":"10","endTime":"20"}}`, "application/json", "", http.StatusInternalServerError, true},
		{"admin_update_error", http.MethodPut, "/admin/notices/42", `{"item":{"title":"` + privacyMarker + `","content":"` + privacyMarker + `","startTime":"10","endTime":"20"}}`, "application/json", "", http.StatusNotFound, true},
		{"admin_delete_error", http.MethodDelete, "/admin/notices/42", "", "application/json", "", http.StatusInternalServerError, true},
		{"codec_content_type", http.MethodPost, "/admin/notices/create", `{}`, "application/" + privacyMarker, "", http.StatusBadRequest, false},
		{"codec_bad_json", http.MethodPost, "/admin/notices/create", `{"item":{"title":"` + privacyMarker, "application/json", "", http.StatusBadRequest, false},
		{"codec_bad_path_var", http.MethodGet, "/admin/notices/" + privacyMarker, "", "application/json", "", http.StatusBadRequest, false},
	} {
		logs.Reset()

		httpRepo.mode = tc.repoMode

		req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", tc.contentType)

		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		require.Equal(t, tc.status, rec.Code, tc.name)

		if tc.expectLog && logs.Len() == 0 {
			t.Errorf("%s: missing HTTP log", tc.name)
		}

		bodyHits := strings.Count(rec.Body.String(), privacyMarker)
		logHits := strings.Count(logs.String(), privacyMarker)

		if bodyHits+logHits != 0 {
			t.Errorf("%s: response hits %d, log hits %d", tc.name, bodyHits, logHits)
		}
	}
}

func TestNoticeGRPCPrivacy(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var logs bytes.Buffer

	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	adm := adminsvc.NewNoticeAdmin(logger, adminbiz.NewNoticeUseCase(privacyAdminRepo{}, logger))

	a := admission.NewNotice()
	a.Refresh(time.Now(), true)

	gs := NewGRPCServer(&conf.Server{Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"}}, logger, adm, a)
	gu, err := gs.Endpoint()
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { done <- gs.Start(ctx) }()

	defer func() {
		stop, cancelStop := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelStop()
		require.NoError(t, gs.Stop(stop))
		require.NoError(t, <-done)
	}()

	conn, err := grpc.NewClient("passthrough:///"+gu.Host, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)

	defer func() { require.NoError(t, conn.Close()) }()

	client := adminv1.NewNoticeAdminClient(conn)

	// Success with sensitive payload in request must not leak to gRPC logs.
	_, err = client.Create(ctx, &adminv1.CreateRequest{
		Item: &adminv1.NoticeProto{Title: privacyMarker, Content: privacyMarker, StartTime: 10, EndTime: 20},
	})
	require.NoError(t, err)
	require.NotEmpty(t, logs.String())
	require.NotContains(t, logs.String(), privacyMarker)

	// Error path must not leak marker in gRPC status or logs.
	logs.Reset()

	_, err = client.Create(ctx, &adminv1.CreateRequest{
		Item: &adminv1.NoticeProto{Title: "err-test", Content: privacyMarker, StartTime: 10, EndTime: 20},
	})
	require.Error(t, err)
	require.Equal(t, codes.Internal, status.Code(err))
	require.NotContains(t, err.Error(), privacyMarker)
	require.NotContains(t, logs.String(), privacyMarker)

	// Panic path must not leak panic value or request payload in gRPC status or logs.
	logs.Reset()

	_, err = client.Create(ctx, &adminv1.CreateRequest{
		Item: &adminv1.NoticeProto{Title: "panic-test", Content: privacyMarker, StartTime: 10, EndTime: 20},
	})
	require.Error(t, err)
	require.Equal(t, codes.Internal, status.Code(err))
	require.NotContains(t, err.Error(), privacyMarker)
	require.NotContains(t, logs.String(), privacyMarker)
}
