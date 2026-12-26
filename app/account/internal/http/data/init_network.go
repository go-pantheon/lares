package data

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type initNetwork struct {
	lookup              pgconn.LookupFunc
	dial                pgconn.DialFunc
	first, last, driver string
	attempts            int
}

func (n *initNetwork) report(w io.Writer) {
	_, _ = fmt.Fprintf(w, "account init network first=%s last=%s attempts=%d driver=%s\n", n.first, n.last, n.attempts, n.driver)
}

func validServiceIP(value string) bool {
	ip, err := netip.ParseAddr(value)
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() {
		return false
	}

	first := ip.As4()[0]

	return first != 0 && first < 240
}

func serviceDSN(raw string) bool {
	u, err := url.Parse(raw)

	return err == nil && (u.Scheme == "postgresql" || u.Scheme == "postgres") &&
		u.Host == "postgres:5432" && u.User.Username() == "pantheon_init" &&
		u.Path == "/pantheon" && u.RawQuery == "sslmode=disable" && u.Fragment == ""
}

func deployedInit() bool {
	_, kube := os.LookupEnv("KUBERNETES_SERVICE_HOST")
	pod, _ := netip.ParseAddr(os.Getenv("PANTHEON_POD_IP"))

	return kube || (os.Getenv("PANTHEON_NODE") == "account-init" && !pod.IsLoopback())
}

func safeInitHosts(source *pgx.ConnConfig, bound bool) bool {
	if bound {
		return source.Host == "postgres" && source.Port == 5432 && len(source.Fallbacks) == 0 &&
			source.TLSConfig == nil && source.ValidateConnect == nil && len(source.RuntimeParams) == 0
	}

	for _, fallback := range source.Fallbacks {
		if requiresBinding(fallback.Host) {
			return false
		}
	}

	return true
}

func requiresBinding(host string) bool {
	if strings.EqualFold(strings.TrimSuffix(host, "."), "postgres") {
		return true
	}

	if os.Getenv("PANTHEON_NODE") != "account-init" {
		return false
	}

	ip, _ := netip.ParseAddr(host)

	return !ip.IsLoopback() && host != "localhost"
}

// Finalize the attempt before publishing either end of its diagnostic.
func (n *initNetwork) recordProbe(ctx context.Context, result string) {
	if result == "ready" && ctx.Err() != nil {
		result = "tcp_timeout"
	}

	n.attempts++
	n.last = result

	if n.attempts == 1 {
		n.first = result
	}
}

func (n *initNetwork) prepare(parent context.Context, ip string) bool {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()

	for {
		attempt, stop := context.WithTimeout(ctx, time.Second)
		result := n.probe(attempt, ip)

		stop()
		n.recordProbe(ctx, result)

		switch n.last {
		case "ready":
			return true
		case "dns_temporary", "dns_timeout", "tcp_timeout", "tcp_refused", "tcp_reset":
			select {
			case <-ctx.Done():
				return false
			case <-time.After(200 * time.Millisecond):
				if ctx.Err() != nil {
					return false
				}
			}
		default:
			return false
		}
	}
}

func (n *initNetwork) probe(ctx context.Context, ip string) string {
	ips, err := n.lookup(ctx, "postgres")
	if len(ips) > 0 && (len(ips) != 1 || ips[0] != ip) {
		return "dns_mismatch"
	}

	if err != nil {
		var dns *net.DNSError

		switch {
		case timedOut(err):
			return "dns_timeout"
		case errors.As(err, &dns) && dns.IsNotFound:
			return "dns_not_found"
		case dns != nil && dns.IsTemporary:
			return "dns_temporary"
		default:
			return "unknown"
		}
	}

	if len(ips) == 0 {
		return "dns_empty"
	}

	c, err := n.dial(ctx, "tcp4", ip+":5432")
	if err != nil {
		switch driverClass(err) {
		case "timeout":
			return "tcp_timeout"
		case "refused":
			return "tcp_refused"
		case "reset":
			return "tcp_reset"
		default:
			return "unknown"
		}
	}

	if c.Close() != nil {
		return "unknown"
	}

	if ctx.Err() != nil {
		return "tcp_timeout"
	}

	return "ready"
}

// Each session gets its own single-use dialer, including the copy from target.Config().
func (n *initNetwork) pin(cfg *pgx.ConnConfig, ip string) {
	cfg.LookupFunc = func(_ context.Context, host string) ([]string, error) {
		if host != "postgres" {
			return nil, errors.New("unexpected host")
		}

		return []string{ip}, nil
	}

	var used atomic.Bool

	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if network != "tcp" || addr != ip+":5432" || used.Swap(true) {
			return nil, errors.New("unexpected dial")
		}

		return n.dial(ctx, "tcp4", addr)
	}
}

func timedOut(err error) bool {
	var e net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &e) && e.Timeout()
}

func driverClass(err error) string {
	var (
		pg     *pgconn.PgError
		record tls.RecordHeaderError
		cert   *tls.CertificateVerificationError
		alert  tls.AlertError
	)

	switch {
	case errors.As(err, &pg):
		switch pg.Code {
		case "28P01":
			return "password"
		case "28000":
			return "authorization"
		case "3D000":
			return "database"
		case "53300":
			return "capacity"
		}
	case timedOut(err):
		return "timeout"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, syscall.ECONNRESET):
		return "reset"
	case errors.As(err, &record), errors.As(err, &cert), errors.As(err, &alert):
		return "tls"
	}

	return "unknown"
}
