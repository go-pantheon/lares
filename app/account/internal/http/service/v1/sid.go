package v1

import (
	"context"
	"errors"
	"os"
	"strconv"

	"github.com/go-kratos/kratos/v3/transport"
	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"github.com/go-pantheon/fabrica-kit/xerrors"
)

const (
	EnvSID           = "PANTHEON_SID"
	HeaderSID        = "x-pantheon-sid"
	DefaultSID int64 = 1
)

// ServerID is the startup-bound canonical positive server ID wired into AccountInterface.
type ServerID int64

var ErrInvalidSID = errors.New("invalid server id")

// ParseCanonicalSID parses a canonical positive base-10 int64 string without sign,
// whitespace, or leading zero.
func ParseCanonicalSID(raw string) (int64, error) {
	if raw == "" || raw[0] < '1' || raw[0] > '9' {
		return 0, ErrInvalidSID
	}

	sid, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || sid <= 0 || strconv.FormatInt(sid, 10) != raw {
		return 0, ErrInvalidSID
	}

	return sid, nil
}

// ResolveSID validates a startup server ID from an environment value and presence flag.
// When unset, it defaults to 1; any explicitly set value must be a canonical positive int64.
func ResolveSID(raw string, present bool) (ServerID, error) {
	if !present {
		return ServerID(DefaultSID), nil
	}

	sid, err := ParseCanonicalSID(raw)
	if err != nil {
		return 0, err
	}

	return ServerID(sid), nil
}

// ResolveSIDFromEnv resolves PANTHEON_SID from the process environment at startup.
func ResolveSIDFromEnv() (ServerID, error) {
	raw, present := os.LookupEnv(EnvSID)
	return ResolveSID(raw, present)
}

func requestSIDHeaders(ctx context.Context) []string {
	if req, ok := khttp.RequestFromServerContext(ctx); ok && req != nil {
		return req.Header.Values(HeaderSID)
	}

	if tr, ok := transport.FromServerContext(ctx); ok && tr != nil {
		if hdr := tr.RequestHeader(); hdr != nil {
			return hdr.Values(HeaderSID)
		}
	}

	return nil
}

func (s *AccountInterface) ServerID() int64 {
	if s == nil || s.sid <= 0 {
		return DefaultSID
	}

	return s.sid
}

func (s *AccountInterface) validateRequestSID(ctx context.Context) error {
	if s.sid <= 0 {
		return xerrors.APIDBFailed("invalid server id")
	}

	vals := requestSIDHeaders(ctx)
	if len(vals) == 0 {
		return nil
	}

	if len(vals) != 1 {
		return xerrors.APIParamInvalid("invalid server id")
	}

	got, err := ParseCanonicalSID(vals[0])
	if err != nil || got != s.sid {
		return xerrors.APIParamInvalid("invalid server id")
	}

	return nil
}

func (s *AccountInterface) echoResponseSID(ctx context.Context) {
	if s.sid <= 0 {
		return
	}

	sidText := strconv.FormatInt(s.sid, 10)

	if tr, ok := transport.FromServerContext(ctx); ok && tr != nil {
		if hdr := tr.ReplyHeader(); hdr != nil {
			hdr.Set(HeaderSID, sidText)
			return
		}
	}

	if w, ok := khttp.ResponseWriterFromServerContext(ctx); ok && w != nil {
		w.Header().Set(HeaderSID, sidText)
	}
}
