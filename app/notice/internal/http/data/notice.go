package data

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/go-kratos/kratos/v3/errors"
	"github.com/go-pantheon/lares/app/notice/internal/data"
	"github.com/go-pantheon/lares/app/notice/internal/http/biz"
)

var _ biz.NoticeRepo = (*noticeData)(nil)

type noticeData struct {
	data *data.Data
	log  *slog.Logger
}

func NewNoticeData(data *data.Data, logger *slog.Logger) (biz.NoticeRepo, error) {
	if err := data.EnsureNotices(context.Background()); err != nil {
		return nil, err
	}

	return &noticeData{
		data: data,
		log:  logger.With("module", "notice/http/data/notice"),
	}, nil
}

func (d *noticeData) NoticeList(ctx context.Context, now time.Time) ([]*biz.Notice, error) {
	const query = "SELECT title, content, start_time, end_time FROM public.notices WHERE start_time <= $1 AND end_time >= $1" + data.NoticeOrder

	rows, err := d.data.Pdb.QueryContext(ctx, query, now)
	if err != nil {
		return nil, errors.InternalServer("notice.NoticeList", fmt.Sprintf("now<%s>", now)).WithCause(err)
	}
	defer rows.Close()

	list := make([]*biz.Notice, 0)

	for rows.Next() {
		n := &biz.Notice{}
		if err := rows.Scan(&n.Title, &n.Content, &n.StartTime, &n.EndTime); err != nil {
			return nil, errors.InternalServer("notice.NoticeList", fmt.Sprintf("now<%s>", now)).WithCause(err)
		}

		list = append(list, n)
	}

	if err := rows.Err(); err != nil {
		return nil, errors.InternalServer("notice.NoticeList", fmt.Sprintf("now<%s>", now)).WithCause(err)
	}

	return list, nil
}
