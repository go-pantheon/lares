package data

import (
	"context"
	"fmt"
)

const (
	NoticeColumns = "id, title, content, sort, start_time, end_time, created_at, updated_at"
	NoticeOrder   = " ORDER BY sort DESC, end_time DESC, start_time DESC, id DESC"
)

func (d *Data) EnsureNotices(ctx context.Context) error {
	d.noticeOnce.Do(func() {
		const create = `CREATE TABLE IF NOT EXISTS notices (
			id BIGSERIAL PRIMARY KEY,
			title TEXT NOT NULL,
			content TEXT NOT NULL,
			sort BIGINT NOT NULL DEFAULT 0,
			start_time TIMESTAMPTZ NOT NULL,
			end_time TIMESTAMPTZ NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`

		if _, err := d.Pdb.ExecContext(ctx, create); err != nil {
			d.noticeErr = fmt.Errorf("create notices: %w", err)
			return
		}

		// IF NOT EXISTS leaves legacy four-column tables unchanged.
		if _, err := d.Pdb.ExecContext(ctx, "SELECT "+NoticeColumns+" FROM notices LIMIT 0"); err != nil {
			d.noticeErr = fmt.Errorf("incompatible notices schema: %w", err)
		}
	})

	return d.noticeErr
}
