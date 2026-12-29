package v1

import (
	"context"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/fabrica-net/http/protohttp"
	"github.com/go-pantheon/lares/app/notice/internal/admin/biz"
	adminv1 "github.com/go-pantheon/lares/gen/api/server/notice/admin/notice/v1"
	"github.com/stretchr/testify/require"
)

func TestNoticeListOffsetBounds(t *testing.T) {
	t.Parallel()

	const lastPage = math.MaxInt64/profile.DefaultPageSize + 1

	offset, limit, err := buildGetListCond(&adminv1.GetListRequest{Page: lastPage})
	require.NoError(t, err)
	require.EqualValues(t, (lastPage-1)*profile.DefaultPageSize, offset)
	require.EqualValues(t, profile.DefaultPageSize, limit)

	for _, req := range []*adminv1.GetListRequest{
		{Page: lastPage + 1},
		{Page: 1152921504606846977, PageSize: 16},
		{Page: 1, PageSize: profile.MaxPageSize + 1},
	} {
		_, _, err := buildGetListCond(req)
		require.ErrorIs(t, err, xerrors.ErrAPIPageParamInvalid, req.String())
	}
}

func TestRejectMissingItem(t *testing.T) {
	t.Parallel()

	service := &NoticeAdmin{}
	_, err := service.Create(t.Context(), &adminv1.CreateRequest{})
	require.ErrorIs(t, err, xerrors.ErrAPIParamInvalid)

	_, err = service.Update(t.Context(), &adminv1.UpdateRequest{})
	require.ErrorIs(t, err, xerrors.ErrAPIParamInvalid)
}

type pageRepo struct {
	biz.NoticeRepo
}

func (pageRepo) GetList(context.Context, int64, int64) ([]*biz.Notice, error) {
	return []*biz.Notice{{Id: 42, Sort: 7}}, nil
}

func (pageRepo) Count(context.Context) (int64, error) {
	return 1001, nil
}

func TestNoticeListCapacity(t *testing.T) {
	t.Parallel()

	logger := slog.Default()
	service := NewNoticeAdmin(logger, biz.NewNoticeUseCase(pageRepo{}, logger))
	reply, err := service.GetList(t.Context(), &adminv1.GetListRequest{Page: 101, PageSize: 10})
	require.NoError(t, err)
	require.EqualValues(t, 1001, reply.Total)
	require.Len(t, reply.List, 1)
	require.Equal(t, 1, cap(reply.List))
	require.EqualValues(t, 42, reply.List[0].Id)
	require.EqualValues(t, 7, reply.List[0].Sort)
}

type updateRepo struct {
	biz.NoticeRepo
	ids []int64
}

func (r *updateRepo) UpdateById(_ context.Context, n *biz.Notice) error {
	r.ids = append(r.ids, n.Id)
	return nil
}

func TestUpdateNoticeRoute(t *testing.T) {
	t.Parallel()

	repo := &updateRepo{}
	logger := slog.Default()
	s := khttp.NewServer(protohttp.JSON)
	adminv1.RegisterNoticeAdminHTTPServer(s, NewNoticeAdmin(logger, biz.NewNoticeUseCase(repo, logger)))

	put := func(path, fields string) int {
		body := `{"item":{` + fields + `"title":"title","content":"body","startTime":"10","endTime":"20"}}`
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/admin/notices/"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")

		res := httptest.NewRecorder()
		s.ServeHTTP(res, req)

		return res.Code
	}

	require.Equal(t, http.StatusBadRequest, put("42", `"id":"43",`))
	require.Equal(t, http.StatusBadRequest, put("0", ""))
	require.Empty(t, repo.ids)
	require.Equal(t, http.StatusOK, put("42", ""))
	require.Equal(t, http.StatusOK, put("43", `"id":"43",`))
	require.Equal(t, []int64{42, 43}, repo.ids)
}

type failingAdminRepo struct {
	biz.NoticeRepo
	err error
}

func (r failingAdminRepo) GetById(context.Context, int64) (*biz.Notice, error) {
	return nil, r.err
}

func (r failingAdminRepo) DeleteById(context.Context, int64) error {
	return r.err
}

func TestAdminErrorSanitization(t *testing.T) {
	t.Parallel()

	const marker = "synthetic-admin-error-marker"

	logger := slog.Default()

	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{
			name: "db_failed",
			err:  xerrors.APIDBFailed(marker).WithMetadata(map[string]string{"sql": marker}).WithCause(xerrors.ErrDBRecordNotFound),
			want: xerrors.ErrAPIDBFailed,
		},
		{
			name: "record_not_found",
			err:  xerrors.ErrDBRecordNotFound,
			want: xerrors.ErrAPINotFound,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			svc := NewNoticeAdmin(logger, biz.NewNoticeUseCase(failingAdminRepo{err: tc.err}, logger))
			_, err := svc.GetById(t.Context(), &adminv1.GetByIdRequest{Id: 1})
			require.ErrorIs(t, err, tc.want)
			require.NotContains(t, err.Error(), marker)
		})
	}
}
