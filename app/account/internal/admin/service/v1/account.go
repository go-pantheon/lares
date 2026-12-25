package v1

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/go-kratos/kratos/v3/errors"
	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/lares/app/account/internal/admin/biz"
	"github.com/go-pantheon/lares/app/internal/pagination"
	adminv1 "github.com/go-pantheon/lares/gen/api/server/account/admin/account/v1"
)

type AccountAdmin struct {
	adminv1.UnimplementedAccountAdminServer

	log *slog.Logger
	ac  *biz.AccountUseCase
}

func NewAccountAdmin(logger *slog.Logger, ac *biz.AccountUseCase) *AccountAdmin {
	return &AccountAdmin{
		log: logger.With("module", "account/admin/account/v1"),
		ac:  ac,
	}
}

func (s *AccountAdmin) List(ctx context.Context, req *adminv1.ListRequest) (reply *adminv1.ListResponse, err error) {
	cond, offset, pageSize, err := buildListCond(req)
	if err != nil {
		return nil, err
	}

	accounts, count, err := s.ac.GetList(ctx, offset, pageSize, cond)
	if err != nil {
		return nil, err
	}

	reply = &adminv1.ListResponse{
		Code:     http.StatusOK,
		Accounts: make([]*adminv1.AccountProto, 0, len(accounts)),
		Total:    count,
	}

	for _, bo := range accounts {
		reply.Accounts = append(reply.Accounts, accountBo2dto(bo))
	}

	return reply, nil
}

func buildListCond(req *adminv1.ListRequest) (cond *biz.Account, start, limit int64, err error) {
	if req.PageSize > profile.MaxPageSize {
		return nil, 0, 0, xerrors.APIPageParamInvalid("page size <= %d", profile.MaxPageSize)
	}

	start, limit, err = pagination.StartLimit(req.Page, req.PageSize)
	if err != nil {
		return nil, 0, 0, err
	}

	cond = &biz.Account{}

	if req.Condition == nil {
		return nil, start, limit, nil
	}

	if len(req.Condition.Name) > 0 {
		cond.Name = req.Condition.Name
	}

	if len(req.Condition.AppleId) > 0 {
		cond.AppleId = req.Condition.AppleId
	}

	if len(req.Condition.GoogleId) > 0 {
		cond.GoogleId = req.Condition.GoogleId
	}

	return cond, start, limit, nil
}

func (s *AccountAdmin) GetById(ctx context.Context, req *adminv1.GetByIdRequest) (*adminv1.GetByIdResponse, error) {
	o, err := s.ac.GetById(ctx, req.Id)
	if errors.IsNotFound(err) {
		return &adminv1.GetByIdResponse{}, nil
	}

	if err != nil {
		return nil, err
	}

	return &adminv1.GetByIdResponse{
		Account: accountBo2dto(o),
	}, nil
}

func accountBo2dto(bo *biz.Account) *adminv1.AccountProto {
	dto := &adminv1.AccountProto{
		Id:          bo.Id,
		IdStr:       bo.IdStr,
		AppleId:     bo.AppleId,
		GoogleId:    bo.GoogleId,
		Name:        bo.Name,
		Channel:     bo.Channel,
		RegisterIp:  bo.RegisterIp,
		LastLoginIp: bo.LastLoginIp,
		CreatedAt:   bo.CreatedAt.Unix(),
	}

	return dto
}
