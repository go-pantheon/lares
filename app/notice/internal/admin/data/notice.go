package data

import (
	"context"
	"log/slog"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/lares/app/notice/internal/admin/biz"
	"github.com/go-pantheon/lares/app/notice/internal/data"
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

	r := &noticeData{
		data: data,
		log:  logger.With("module", "notice/admin/data/notice"),
	}

	return r, nil
}

const selectNotices = "SELECT " + data.NoticeColumns + " FROM public.notices"

func scanNotice(row interface{ Scan(...any) error }) (*biz.Notice, error) {
	n := &biz.Notice{}
	if err := row.Scan(&n.Id, &n.Title, &n.Content, &n.Sort, &n.StartTime, &n.EndTime, &n.CreatedAt, &n.UpdatedAt); err != nil {
		return nil, err
	}

	return n, nil
}

func (d *noticeData) GetList(ctx context.Context, index, size int64) ([]*biz.Notice, error) {
	const query = selectNotices + data.NoticeOrder + " LIMIT $1 OFFSET $2"

	rows, err := d.data.Pdb.QueryContext(ctx, query, size, index)
	if err != nil {
		return nil, xerrors.APIDBFailed("index=%d, size=%d", index, size).WithCause(err)
	}
	defer rows.Close()

	list, err := readNotices(rows)
	if err != nil {
		return nil, xerrors.APIDBFailed("index=%d, size=%d", index, size).WithCause(err)
	}

	return list, nil
}

type noticeRows interface {
	Next() bool
	Scan(...any) error
	Err() error
}

func readNotices(rows noticeRows) ([]*biz.Notice, error) {
	list := make([]*biz.Notice, 0)

	for rows.Next() {
		n, err := scanNotice(rows)
		if err != nil {
			return nil, err
		}

		list = append(list, n)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return list, nil
}

func (d *noticeData) GetById(ctx context.Context, id int64) (*biz.Notice, error) {
	n, err := scanNotice(d.data.Pdb.QueryRowContext(ctx, selectNotices+" WHERE id=$1", id))
	if err != nil {
		return nil, xerrors.APIDBFailed("id=%d", id).WithCause(err)
	}

	return n, nil
}

func (d *noticeData) UpdateById(ctx context.Context, bo *biz.Notice) error {
	const query = `UPDATE public.notices SET title=$2, content=$3, sort=$4, start_time=$5, end_time=$6,
		updated_at=NOW() WHERE id=$1`

	result, err := d.data.Pdb.ExecContext(ctx, query, bo.Id, bo.Title, bo.Content, bo.Sort, bo.StartTime, bo.EndTime)
	if err != nil {
		return xerrors.APIDBFailed("id=%d", bo.Id).WithCause(err)
	}

	row, err := result.RowsAffected()
	if err != nil {
		return xerrors.APIDBFailed("id=%d", bo.Id).WithCause(err)
	}

	if row != 1 {
		return xerrors.APINotFound("id=%d", bo.Id)
	}

	return nil
}

func (d *noticeData) Insert(ctx context.Context, bo *biz.Notice) error {
	const query = `INSERT INTO public.notices (title, content, sort, start_time, end_time, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, NOW(), NOW()) RETURNING id, created_at, updated_at`

	row := d.data.Pdb.QueryRowContext(ctx, query, bo.Title, bo.Content, bo.Sort, bo.StartTime, bo.EndTime)
	if err := row.Scan(&bo.Id, &bo.CreatedAt, &bo.UpdatedAt); err != nil {
		return xerrors.APIDBFailed("insert notice failed").WithCause(err)
	}

	return nil
}

func (d *noticeData) DeleteById(ctx context.Context, id int64) error {
	sqlStr := "DELETE FROM public.notices WHERE id=$1"

	result, err := d.data.Pdb.ExecContext(ctx, sqlStr, id)
	if err != nil {
		return xerrors.APIDBFailed("id=%d", id).WithCause(err)
	}

	row, err := result.RowsAffected()
	if err != nil {
		return xerrors.APIDBFailed("id=%d", id).WithCause(err)
	}

	if row != 1 {
		return xerrors.APINotFound("id=%d", id)
	}

	return nil
}

func (d *noticeData) Count(ctx context.Context) (count int64, err error) {
	sqlStr := "SELECT COUNT(*) FROM public.notices"

	row := d.data.Pdb.QueryRowContext(ctx, sqlStr)
	if err := row.Scan(&count); err != nil {
		return 0, xerrors.APIDBFailed("count failed").WithCause(err)
	}

	return count, nil
}
