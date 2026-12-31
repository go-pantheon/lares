package server

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"

	"github.com/go-kratos/kratos/v3/middleware"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// AdminCallersEnv configures the comma-separated allowlist of direct IPv4 peers
// permitted to invoke AccountAdmin gRPC methods.
const AdminCallersEnv = "PANTHEON_ADMIN_CALLERS"

// AdminCallers restricts direct peers on an isolated network for AccountAdmin gRPC.
type AdminCallers struct {
	allowed  map[netip.Addr]struct{}
	allowAll bool
}

// AdminCallersFromEnv reads PANTHEON_ADMIN_CALLERS.
// Unset returns an empty fail-closed allowlist (service starts, admin RPCs denied).
// Explicit empty, blank, duplicate, or non-canonical IPv4 values fail startup.
func AdminCallersFromEnv() (*AdminCallers, error) {
	raw, ok := os.LookupEnv(AdminCallersEnv)
	if !ok {
		return &AdminCallers{}, nil
	}

	return ParseAdminCallers(raw)
}

// ParseAdminCallers parses a comma-separated list of unique canonical IPv4 addresses.
func ParseAdminCallers(raw string) (*AdminCallers, error) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return nil, fmt.Errorf("invalid %s: empty or padded value", AdminCallersEnv)
	}

	parts := strings.Split(raw, ",")
	addrs := make([]netip.Addr, 0, len(parts))

	for i, item := range parts {
		if item == "" || strings.TrimSpace(item) != item {
			return nil, fmt.Errorf("invalid %s[%d]", AdminCallersEnv, i)
		}

		addr, err := netip.ParseAddr(item)
		if err != nil || !addr.Is4() || addr.Is4In6() || addr.Zone() != "" || addr.String() != item {
			return nil, fmt.Errorf("invalid %s[%d]", AdminCallersEnv, i)
		}

		addrs = append(addrs, addr)
	}

	return NewAdminCallers(addrs)
}

// NewAdminCallers constructs an AdminCallers allowlist from explicit canonical IPv4 addresses.
func NewAdminCallers(addrs []netip.Addr) (*AdminCallers, error) {
	if len(addrs) == 0 {
		return &AdminCallers{}, nil
	}

	allowed := make(map[netip.Addr]struct{}, len(addrs))

	for i, addr := range addrs {
		if !addr.IsValid() || !addr.Is4() || addr.Is4In6() || addr.Zone() != "" {
			return nil, fmt.Errorf("invalid admin caller[%d]", i)
		}

		if _, dup := allowed[addr]; dup {
			return nil, fmt.Errorf("duplicate admin caller[%d]", i)
		}

		allowed[addr] = struct{}{}
	}

	return &AdminCallers{allowed: allowed}, nil
}

func allowAllTestCallers() *AdminCallers {
	return &AdminCallers{allowAll: true}
}

func (c *AdminCallers) allows(ctx context.Context) bool {
	if c == nil {
		return false
	}

	if c.allowAll {
		return true
	}

	if len(c.allowed) == 0 {
		return false
	}

	p, ok := peer.FromContext(ctx)
	if !ok || p == nil || p.Addr == nil {
		return false
	}

	tcpAddr, ok := p.Addr.(*net.TCPAddr)
	if !ok {
		return false
	}

	addr := tcpAddr.AddrPort().Addr().Unmap()
	if !addr.IsValid() || !addr.Is4() || addr.Zone() != "" {
		return false
	}

	_, allowed := c.allowed[addr]

	return allowed
}

// Unary rejects unauthorized direct peers before invoking AccountAdmin handlers.
func (c *AdminCallers) Unary(next middleware.Handler) middleware.Handler {
	return func(ctx context.Context, req any) (any, error) {
		if !c.allows(ctx) {
			return nil, status.Error(codes.PermissionDenied, "admin caller rejected")
		}

		return next(ctx, req)
	}
}
