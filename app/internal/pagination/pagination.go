package pagination

import (
	"math"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xerrors"
)

func StartLimit(page, size int64) (int64, int64, error) {
	if size <= 0 {
		size = profile.DefaultPageSize
	}

	if page > profile.FirstPage && page-1 > math.MaxInt64/size {
		return 0, 0, xerrors.APIPageParamInvalid("page offset too large")
	}

	start, limit := profile.PageStartLimit(page, size)

	return start, limit, nil
}
