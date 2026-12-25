package v1

import (
	"context"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/lares/app/account/internal/admin/biz"
	adminv1 "github.com/go-pantheon/lares/gen/api/server/account/admin/account/v1"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
)

type pages struct {
	biz.AccountRepo
	offset, limit int64
}

func (p *pages) GetList(_ context.Context, offset, limit int64, _ *biz.Account) ([]*biz.Account, error) {
	p.offset, p.limit = offset, limit

	return []*biz.Account{{Id: 31, Name: "player"}}, nil
}

func (*pages) Count(context.Context, *biz.Account) (int64, error) {
	return 41, nil
}

func TestListUnfilteredPageHTTP(t *testing.T) {
	t.Parallel()

	repo := new(pages)
	svc := NewAccountAdmin(slog.Default(), biz.NewAccountUseCase(repo, slog.Default()))
	server := khttp.NewServer()
	adminv1.RegisterAccountAdminHTTPServer(server, svc)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/admin/accounts/list?page=3&page_size=15", nil)
	req.Header.Set("Accept", "application/protojson")

	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	out := new(adminv1.ListResponse)
	require.NoError(t, protojson.Unmarshal(rec.Body.Bytes(), out))
	require.EqualValues(t, 41, out.GetTotal())
	require.Len(t, out.GetAccounts(), 1)
	require.EqualValues(t, 31, out.GetAccounts()[0].GetId())
	require.Equal(t, "player", out.GetAccounts()[0].GetName())
	require.EqualValues(t, 30, repo.offset)
	require.EqualValues(t, 15, repo.limit)
}

func TestListOffsetOverflowHTTP(t *testing.T) {
	t.Parallel()

	repo := new(pages)
	svc := NewAccountAdmin(slog.Default(), biz.NewAccountUseCase(repo, slog.Default()))
	server := khttp.NewServer()
	adminv1.RegisterAccountAdminHTTPServer(server, svc)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/admin/accounts/list?page=1152921504606846977&page_size=16", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "PAGE_PARAM_INVALID")
	require.Zero(t, repo.limit)
}

func TestListOffsetBounds(t *testing.T) {
	t.Parallel()

	const lastPage = math.MaxInt64/16 + 1

	for _, tt := range []struct {
		name                      string
		page, size, offset, limit int64
	}{
		{"last valid page", lastPage, 16, math.MaxInt64 - 15, 16},
		{"maximum offset", math.MaxInt64/7 + 1, 7, math.MaxInt64, 7},
		{"minimum page", math.MinInt64, 16, 0, 16},
		{"unit size", math.MaxInt64, 1, math.MaxInt64 - 1, 1},
		{"defaults", 0, 0, 0, profile.DefaultPageSize},
		{"max size", 2, profile.MaxPageSize, profile.MaxPageSize, profile.MaxPageSize},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, offset, limit, err := buildListCond(&adminv1.ListRequest{Page: tt.page, PageSize: tt.size})
			require.NoError(t, err)
			require.Equal(t, tt.offset, offset)
			require.Equal(t, tt.limit, limit)
		})
	}

	for _, req := range []*adminv1.ListRequest{
		{Page: lastPage + 1, PageSize: 16},
		{Page: math.MaxInt64, PageSize: 0},
		{Page: math.MaxInt64, PageSize: -1},
		{Page: 1, PageSize: profile.MaxPageSize + 1},
	} {
		_, _, _, err := buildListCond(req)
		require.Error(t, err, req.String())
	}
}
