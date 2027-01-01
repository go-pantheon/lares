package domain

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-pantheon/fabrica-kit/profile"
	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/idtoken"
	goauth2 "google.golang.org/api/oauth2/v2"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
)

type GoogleDomain struct {
	log  *slog.Logger
	repo AccountRepo

	conf      *conf.Google
	validator *idtoken.Validator
}

func NewGoogleDomain(logger *slog.Logger, label *conf.Label, c *conf.Platform, repo AccountRepo) (do *GoogleDomain, err error) {
	do = &GoogleDomain{
		log:  logger.With("module", "account/interface/domain/google"),
		conf: proto.Clone(c.Google).(*conf.Google),
		repo: repo,
	}

	if profile.IsDevStr(label.Profile) {
		do.log.Info("use mock google login client")

		return do, nil
	}

	if strings.TrimSpace(do.conf.Aud) == "" || (strings.TrimSpace(do.conf.Iss1) == "" && strings.TrimSpace(do.conf.Iss2) == "") {
		return nil, xerrors.APIPlatformAuthFailed("missing required google jwt configuration")
	}

	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        100,
			MaxIdleConnsPerHost: 100,
			IdleConnTimeout:     90 * time.Second,
			TLSHandshakeTimeout: 5 * time.Second,
			DisableKeepAlives:   false,
		},
	})

	jwtConf, err := google.JWTConfigFromJSON([]byte(do.conf.Json), goauth2.OpenIDScope)
	if err != nil {
		return nil, xerrors.APIPlatformAuthFailed("build google jwt config failed")
	}

	val := jwtConf.Client(ctx).Transport.(*oauth2.Transport)
	if _, err = val.Source.Token(); err != nil {
		return nil, xerrors.APIPlatformAuthFailed("get google token failed")
	}

	do.validator, err = idtoken.NewValidator(ctx, option.WithHTTPClient(jwtConf.Client(ctx)))
	if err != nil {
		return nil, xerrors.APIPlatformAuthFailed("build google validator failed")
	}

	return do, nil
}

func googleIssuerAllowed(issuer string, cfg *conf.Google) bool {
	if issuer == "" || cfg == nil {
		return false
	}

	return issuer == cfg.Iss1 || issuer == cfg.Iss2
}

func (do *GoogleDomain) RequestPlatformId(ctx context.Context, token string) (string, error) {
	if profile.IsDev() {
		return "", xerrors.APIPlatformAuthFailed("google token check is disabled in dev mode")
	}

	var info *idtoken.Payload

	info, err := do.validator.Validate(ctx, token, do.conf.Aud)
	if err != nil {
		return "", xerrors.APIPlatformAuthFailed("validate google token failed")
	}

	if info.Audience != do.conf.Aud {
		return "", xerrors.APIPlatformAuthFailed("aud error")
	}

	if !googleIssuerAllowed(info.Issuer, do.conf) {
		return "", xerrors.APIPlatformAuthFailed("iss error")
	}

	if time.Now().Unix() >= info.Expires {
		return "", xerrors.APIPlatformAuthFailed("token expired")
	}

	return info.Subject, nil
}

func (do *GoogleDomain) GetOrCreateAccount(ctx context.Context, id, ip string) (*Account, bool, error) {
	return getOrCreatePlatform(ctx, do.repo, do.repo.GetByGoogle, id, &Account{
		Channel:     int32(ChannelTypeGoogle),
		Google:      id,
		RegisterIp:  ip,
		LastLoginIp: ip,
	})
}

func (do *GoogleDomain) GetAccount(ctx context.Context, googleId string) (*Account, error) {
	return do.repo.GetByGoogle(ctx, googleId)
}
