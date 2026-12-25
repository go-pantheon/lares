package v1

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	khttp "github.com/go-kratos/kratos/v3/transport/http"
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
