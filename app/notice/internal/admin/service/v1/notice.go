package v1

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	kerrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/fabrica-util/xtime"
	"github.com/go-pantheon/lares/app/internal/pagination"
	"github.com/go-pantheon/lares/app/notice/internal/admin/biz"
	adminv1 "github.com/go-pantheon/lares/gen/api/server/notice/admin/notice/v1"
)

type NoticeAdmin struct {
	adminv1.UnimplementedNoticeAdminServer

	log *slog.Logger
	uc  *biz.NoticeUseCase
}

func NewNoticeAdmin(logger *slog.Logger, uc *biz.NoticeUseCase) *NoticeAdmin {
	if logger == nil {
		logger = slog.Default()
	}

	return &NoticeAdmin{
		log: logger.With("module", "notice/admin/notice/v1"),
		uc:  uc,
	}
}

func (s *NoticeAdmin) GetById(ctx context.Context, req *adminv1.GetByIdRequest) (*adminv1.GetByIdResponse, error) {
	item, err := s.uc.GetById(ctx, req.GetId())
	if err != nil {
		return nil, noticeError(err)
	}

	reply := &adminv1.GetByIdResponse{
		Code: http.StatusOK,
		Item: noticeBo2dto(item),
	}

	return reply, nil
}

func (s *NoticeAdmin) GetList(ctx context.Context, req *adminv1.GetListRequest) (*adminv1.GetListResponse, error) {
	start, limit, err := buildGetListCond(req)
	if err != nil {
		return nil, err
	}

	bos, count, err := s.uc.GetList(ctx, start, limit)
	if err != nil {
		return nil, noticeError(err)
	}

	reply := &adminv1.GetListResponse{
		Code:  http.StatusOK,
		List:  make([]*adminv1.NoticeProto, 0, len(bos)),
		Total: count,
	}

	for _, bo := range bos {
		reply.List = append(reply.List, noticeBo2dto(bo))
	}

	return reply, nil
}

func (s *NoticeAdmin) Create(ctx context.Context, req *adminv1.CreateRequest) (*adminv1.CreateResponse, error) {
	if err := checkParam(req.GetItem()); err != nil {
		return nil, err
	}

	if err := s.uc.Create(ctx, noticeDto2Bo(req.GetItem())); err != nil {
		return nil, noticeError(err)
	}

	return &adminv1.CreateResponse{
		Code: http.StatusOK,
	}, nil
}

func (s *NoticeAdmin) Update(ctx context.Context, req *adminv1.UpdateRequest) (*adminv1.UpdateResponse, error) {
	dto := req.GetItem()
	if err := checkParam(dto); err != nil {
		return nil, err
	}

	if req.GetId() <= 0 || (dto.Id != 0 && dto.Id != req.GetId()) {
		return nil, xerrors.APIParamInvalid("invalid notice id")
	}

	item := noticeDto2Bo(dto)
	item.Id = req.GetId()

	if err := s.uc.Update(ctx, item); err != nil {
		return nil, noticeError(err)
	}

	return &adminv1.UpdateResponse{
		Code: http.StatusOK,
	}, nil
}

func (s *NoticeAdmin) Delete(ctx context.Context, req *adminv1.DeleteRequest) (*adminv1.DeleteResponse, error) {
	if err := s.uc.Delete(ctx, req.GetId()); err != nil {
		return nil, noticeError(err)
	}

	return &adminv1.DeleteResponse{
		Code: http.StatusOK,
	}, nil
}

// Keep public error categories without forwarding metadata, input values, or
// underlying causes to transport encoders and tracing middleware.
func noticeError(err error) error {
	for _, public := range []*kerrors.Error{
		xerrors.ErrAPIAuthFailed, xerrors.ErrAPIStatusIllegal,
		xerrors.ErrAPIParamInvalid, xerrors.ErrAPIPageParamInvalid,
		xerrors.ErrAPINotFound, xerrors.ErrAPIAlreadyExists,
		xerrors.ErrAPIDBFailed, xerrors.ErrAPICodecFailed,
	} {
		if errors.Is(err, public) {
			return kerrors.New(int(public.Code), public.Reason, "notice request failed")
		}
	}

	if errors.Is(err, xerrors.ErrDBRecordNotFound) {
		return xerrors.APINotFound("notice not found")
	}

	return kerrors.InternalServer(kerrors.UnknownReason, "notice request failed")
}

func buildGetListCond(req *adminv1.GetListRequest) (start, limit int64, err error) {
	if req.GetPageSize() > profile.MaxPageSize {
		return 0, 0, xerrors.APIPageParamInvalid("page size too large")
	}

	return pagination.StartLimit(req.GetPage(), req.GetPageSize())
}

func noticeBo2dto(bo *biz.Notice) *adminv1.NoticeProto {
	dto := &adminv1.NoticeProto{
		Id:          bo.Id,
		Title:       bo.Title,
		Content:     bo.Content,
		Sort:        bo.Sort,
		StartTime:   bo.StartTime.Unix(),
		EndTime:     bo.EndTime.Unix(),
		CreatedTime: bo.CreatedAt.Unix(),
		UpdatedTime: bo.UpdatedAt.Unix(),
	}

	return dto
}

func noticeDto2Bo(dto *adminv1.NoticeProto) *biz.Notice {
	o := &biz.Notice{
		Id:        dto.Id,
		Title:     dto.Title,
		Content:   dto.Content,
		Sort:      dto.Sort,
		StartTime: xtime.Time(dto.StartTime),
		EndTime:   xtime.Time(dto.EndTime),
		CreatedAt: xtime.Time(dto.CreatedTime),
		UpdatedAt: xtime.Time(dto.UpdatedTime),
	}

	return o
}

func checkParam(dto *adminv1.NoticeProto) error {
	if dto == nil {
		return xerrors.APIParamInvalid("item is required")
	}

	if dto.Title == "" {
		return xerrors.APIParamInvalid("title is empty")
	}

	if dto.Content == "" {
		return xerrors.APIParamInvalid("content is empty")
	}

	if dto.StartTime >= dto.EndTime {
		return xerrors.APIParamInvalid("time invalid")
	}

	return nil
}
