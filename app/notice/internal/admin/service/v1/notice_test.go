package v1

import (
	"context"
	"log/slog"
	"math"
	"testing"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xerrors"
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
