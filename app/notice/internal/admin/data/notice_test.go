package data

import (
	"errors"
	"testing"
	"time"

	"github.com/go-pantheon/lares/app/notice/internal/admin/biz"
	"github.com/stretchr/testify/require"
)

type testRows struct {
	done bool
	err  error
}

func (r *testRows) Next() bool {
	if r.done {
		return false
	}

	r.done = true

	return true
}

func (r *testRows) Err() error { return r.err }

func (r *testRows) Scan(dest ...any) error {
	*dest[0].(*int64) = 42
	*dest[1].(*string) = "title"
	*dest[2].(*string) = "body"
	*dest[3].(*int64) = 7
	*dest[4].(*time.Time) = time.Unix(10, 0)
	*dest[5].(*time.Time) = time.Unix(20, 0)
	*dest[6].(*time.Time) = time.Unix(1, 0)
	*dest[7].(*time.Time) = time.Unix(2, 0)

	return nil
}

func TestReadNotices(t *testing.T) {
	t.Parallel()

	list, err := readNotices(&testRows{})
	require.NoError(t, err)
	require.Equal(t, []*biz.Notice{{
		Id: 42, Title: "title", Content: "body", Sort: 7,
		StartTime: time.Unix(10, 0), EndTime: time.Unix(20, 0),
		CreatedAt: time.Unix(1, 0), UpdatedAt: time.Unix(2, 0),
	}}, list)

	interrupted := errors.New("iteration interrupted")
	list, err = readNotices(&testRows{err: interrupted})
	require.ErrorIs(t, err, interrupted)
	require.Nil(t, list)
}
