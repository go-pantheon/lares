package admission

import (
	"net"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	EtcdClusterIDEnv = "PANTHEON_ETCD_CLUSTER_ID"
	maxEtcdEndpoints = 16
	preflightTimeout = 3 * time.Second
)

var etcdDNSLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

type RegistryTarget struct {
	Endpoints []string
	ClusterID uint64
}

func ResolveRegistryTarget(endpoints []string) (RegistryTarget, error) {
	raw, ok := os.LookupEnv(EtcdClusterIDEnv)
	return ParseRegistryTarget(endpoints, raw, ok)
}

func ParseRegistryTarget(endpoints []string, clusterID string, clusterSet bool) (RegistryTarget, error) {
	if !clusterSet {
		if len(endpoints) != 1 || endpoints[0] == "" {
			return RegistryTarget{}, errRegistration
		}

		return RegistryTarget{Endpoints: []string{endpoints[0]}}, nil
	}

	id, err := strconv.ParseUint(clusterID, 10, 64)
	if err != nil || id == 0 || strconv.FormatUint(id, 10) != clusterID {
		return RegistryTarget{}, errRegistration
	}

	if len(endpoints) == 0 || len(endpoints) > maxEtcdEndpoints {
		return RegistryTarget{}, errRegistration
	}

	for i, ep := range endpoints {
		if !validEtcdEndpoint(ep) || slices.Contains(endpoints[:i], ep) {
			return RegistryTarget{}, errRegistration
		}
	}

	return RegistryTarget{
		Endpoints: slices.Clone(endpoints),
		ClusterID: id,
	}, nil
}

func validateTarget(target RegistryTarget) (RegistryTarget, error) {
	if target.ClusterID == 0 {
		return ParseRegistryTarget(target.Endpoints, "", false)
	}

	return ParseRegistryTarget(target.Endpoints, strconv.FormatUint(target.ClusterID, 10), true)
}

func validEtcdEndpoint(ep string) bool {
	host, port, err := net.SplitHostPort(ep)
	if err != nil || net.JoinHostPort(host, port) != ep {
		return false
	}

	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 || strconv.FormatUint(n, 10) != port {
		return false
	}

	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.IsGlobalUnicast() && !ip.Is4In6() && ip.Zone() == "" && ip.String() == host
	}

	// Never reinterpret an invalid or disallowed IPv4 literal as a DNS name.
	if len(host) > 253 || strings.Trim(host, "0123456789.") == "" || host == "localhost" {
		return false
	}

	for label := range strings.SplitSeq(host, ".") {
		if !etcdDNSLabel.MatchString(label) {
			return false
		}
	}

	return true
}
