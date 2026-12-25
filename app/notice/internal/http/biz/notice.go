package biz

import (
	"context"
	"log/slog"
	"time"
)

type Notice struct {
	Title     string
	Content   string
	StartTime time.Time
	EndTime   time.Time
}

type NoticeRepo interface {
	NoticeList(ctx context.Context, now time.Time) ([]*Notice, error)
}

type NoticeUseCase struct {
	log *slog.Logger

	repo NoticeRepo
}

func NewNoticeUseCase(repo NoticeRepo, logger *slog.Logger) *NoticeUseCase {
	return &NoticeUseCase{
		log:  logger.With("module", "account/biz/notice"),
		repo: repo,
	}
}

func (uc *NoticeUseCase) NoticeList(ctx context.Context) ([]*Notice, error) {
	return uc.repo.NoticeList(ctx, time.Now())
}
