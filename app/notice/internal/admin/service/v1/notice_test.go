package v1

import (
	"math"
	"testing"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xerrors"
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
