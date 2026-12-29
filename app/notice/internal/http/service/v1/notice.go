package v1

import (
	"context"
	"log/slog"

	"github.com/go-pantheon/lares/app/notice/internal/http/biz"
	v1 "github.com/go-pantheon/lares/gen/api/server/notice/interface/notice/v1"
)

const (
	noticeResultAttr      = "notice_result"
	noticeResultEmpty     = "empty"
	noticeResultStoreErr  = "store_error"
	noticeResultAvailable = "available"
)

type NoticeInterface struct {
	v1.UnimplementedNoticeInterfaceServer

	log *slog.Logger
	uc  *biz.NoticeUseCase
}

func NewNoticeInterface(logger *slog.Logger, uc *biz.NoticeUseCase) *NoticeInterface {
	if logger == nil {
		logger = slog.Default()
	}

	return &NoticeInterface{
		log: logger.With("module", "notice/interface/v1/notice"),
		uc:  uc,
	}
}

func (s *NoticeInterface) NoticeList(ctx context.Context, _ *v1.NoticeListRequest) (*v1.NoticeListResponse, error) {
	reply := &v1.NoticeListResponse{
		Code: v1.NoticeListResponse_CODE_SUCCEEDED,
		List: make([]*v1.Notice, 0),
	}

	list, err := s.uc.NoticeList(ctx)
	if err != nil {
		if s.log != nil {
			s.log.ErrorContext(ctx, "notice list failed", noticeResultAttr, noticeResultStoreErr)
		}

		return reply, nil
	}

	if len(list) == 0 {
		if s.log != nil {
			s.log.InfoContext(ctx, "notice list", noticeResultAttr, noticeResultEmpty)
		}

		return reply, nil
	}

	reply.List = make([]*v1.Notice, 0, len(list))
	for _, v := range list {
		reply.List = append(reply.List, po2dto(v))
	}

	if s.log != nil {
		s.log.InfoContext(ctx, "notice list", noticeResultAttr, noticeResultAvailable)
	}

	return reply, nil
}

func po2dto(po *biz.Notice) *v1.Notice {
	return &v1.Notice{
		Title:   po.Title,
		Content: po.Content,
	}
}
