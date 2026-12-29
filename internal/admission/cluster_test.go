package admission

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/stretchr/testify/require"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestParseRegistryTarget(t *testing.T) {
	t.Parallel()

	sixteen := make([]string, 16)
	for i := range sixteen {
		sixteen[i] = fmt.Sprintf("etcd-%d.pantheon.local:2379", i)
	}

	seventeen := append(append([]string(nil), sixteen...), "etcd-16.pantheon.local:2379")
	longHost := strings.Repeat("a.", 127) + "a:2379"

	validCases := []struct {
		name       string
		endpoints  []string
		clusterID  string
		clusterSet bool
		wantID     uint64
	}{
		{"legacy loopback", []string{"127.0.0.1:2379"}, "", false, 0},
		{"legacy localhost", []string{"localhost:2379"}, "", false, 0},
		{"legacy dns", []string{"etcd-0.pantheon.local:2379"}, "", false, 0},
		{"explicit single dns", []string{"etcd-0.pantheon.local:2379"}, "42", true, 42},
		{"explicit single ipv4", []string{"192.0.2.10:2379"}, "42", true, 42},
		{"explicit single ipv6", []string{"[2001:db8::10]:2379"}, "42", true, 42},
		{"explicit max uint64", []string{"etcd-0.pantheon.local:2379"}, "18446744073709551615", true, ^uint64(0)},
		{"explicit two dns", []string{"etcd-0.pantheon.local:2379", "etcd-1.pantheon.local:2379"}, "42", true, 42},
		{"explicit sixteen", sixteen, "42", true, 42},
	}

	for _, tc := range validCases {
		t.Run("valid_"+tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := ParseRegistryTarget(tc.endpoints, tc.clusterID, tc.clusterSet)
			require.NoError(t, err)
			require.Equal(t, tc.wantID, got.ClusterID)
			require.Equal(t, tc.endpoints, got.Endpoints)
		})
	}

	invalidCases := []struct {
		name       string
		endpoints  []string
		clusterID  string
		clusterSet bool
	}{
		{"legacy empty slice", nil, "", false},
		{"legacy empty endpoint", []string{""}, "", false},
		{"legacy two loopback", []string{"127.0.0.1:2379", "127.0.0.1:2380"}, "", false},
		{"legacy two compliant", []string{"etcd-0.pantheon.local:2379", "etcd-1.pantheon.local:2379"}, "", false},
		{"explicit empty id", []string{"etcd-0.pantheon.local:2379"}, "", true},
		{"explicit zero id", []string{"etcd-0.pantheon.local:2379"}, "0", true},
		{"explicit leading zero id", []string{"etcd-0.pantheon.local:2379"}, "042", true},
		{"explicit plus id", []string{"etcd-0.pantheon.local:2379"}, "+42", true},
		{"explicit negative id", []string{"etcd-0.pantheon.local:2379"}, "-1", true},
		{"explicit space id", []string{"etcd-0.pantheon.local:2379"}, " 42", true},
		{"explicit alpha id", []string{"etcd-0.pantheon.local:2379"}, "abc", true},
		{"explicit overflow id", []string{"etcd-0.pantheon.local:2379"}, "18446744073709551616", true},
		{"explicit empty endpoints", nil, "42", true},
		{"explicit seventeen endpoints", seventeen, "42", true},
		{"explicit duplicate endpoints", []string{"etcd-0.pantheon.local:2379", "etcd-0.pantheon.local:2379"}, "42", true},
		{"explicit single loopback ipv4", []string{"127.0.0.1:2379"}, "42", true},
		{"explicit single loopback ipv6", []string{"[::1]:2379"}, "42", true},
		{"explicit single localhost", []string{"localhost:2379"}, "42", true},
		{"explicit unspecified ipv4", []string{"0.0.0.0:2379"}, "42", true},
		{"explicit unspecified ipv6", []string{"[::]:2379"}, "42", true},
		{"explicit scheme http", []string{"http://etcd-0.pantheon.local:2379"}, "42", true},
		{"explicit scheme https", []string{"https://etcd-0.pantheon.local:2379"}, "42", true},
		{"explicit uppercase dns", []string{"ETCD-0.pantheon.local:2379"}, "42", true},
		{"explicit leading zero port", []string{"etcd-0.pantheon.local:02379"}, "42", true},
		{"explicit zero port", []string{"etcd-0.pantheon.local:0"}, "42", true},
		{"explicit missing port", []string{"etcd-0.pantheon.local"}, "42", true},
		{"explicit overflow port", []string{"etcd-0.pantheon.local:70000"}, "42", true},
		{"explicit trailing dot", []string{"etcd-0.pantheon.local.:2379"}, "42", true},
		{"explicit invalid ipv4", []string{"999.999.999.999:2379"}, "42", true},
		{"explicit ipv4 in ipv6", []string{"[::ffff:192.0.2.1]:2379"}, "42", true},
		{"explicit ipv6 zone", []string{"[fe80::1%eth0]:2379"}, "42", true},
		{"explicit link local ipv4", []string{"169.254.1.1:2379"}, "42", true},
		{"explicit multicast ipv4", []string{"224.0.0.1:2379"}, "42", true},
		{"explicit host over 253", []string{longHost}, "42", true},
		{"explicit noncanonical ipv6", []string{"[2001:0db8::1]:2379"}, "42", true},
	}

	for _, tc := range invalidCases {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := ParseRegistryTarget(tc.endpoints, tc.clusterID, tc.clusterSet)
			require.ErrorIs(t, err, errRegistration)
			require.Zero(t, got.ClusterID)
			require.Empty(t, got.Endpoints)
		})
	}
}

//nolint:paralleltest // Exercises process-level PANTHEON_ETCD_CLUSTER_ID lookup.
func TestResolveRegistryTargetEnv(t *testing.T) {
	prev, had := os.LookupEnv(EtcdClusterIDEnv)

	t.Cleanup(func() {
		if had {
			_ = os.Setenv(EtcdClusterIDEnv, prev)
		} else {
			_ = os.Unsetenv(EtcdClusterIDEnv)
		}
	})

	require.NoError(t, os.Unsetenv(EtcdClusterIDEnv))

	legacy, err := ResolveRegistryTarget([]string{"127.0.0.1:2379"})
	require.NoError(t, err)
	require.Zero(t, legacy.ClusterID)
	require.Equal(t, []string{"127.0.0.1:2379"}, legacy.Endpoints)

	_, err = ResolveRegistryTarget([]string{"etcd-0.pantheon.local:2379", "etcd-1.pantheon.local:2379"})
	require.ErrorIs(t, err, errRegistration)

	t.Setenv(EtcdClusterIDEnv, "")

	_, err = ResolveRegistryTarget([]string{"etcd-0.pantheon.local:2379"})
	require.ErrorIs(t, err, errRegistration)

	t.Setenv(EtcdClusterIDEnv, "42")

	_, err = ResolveRegistryTarget([]string{"127.0.0.1:2379"})
	require.ErrorIs(t, err, errRegistration)

	single, err := ResolveRegistryTarget([]string{"etcd-0.pantheon.local:2379"})
	require.NoError(t, err)
	require.Equal(t, uint64(42), single.ClusterID)
	require.Equal(t, []string{"etcd-0.pantheon.local:2379"}, single.Endpoints)

	multi, err := ResolveRegistryTarget([]string{"etcd-0.pantheon.local:2379", "etcd-1.pantheon.local:2379"})
	require.NoError(t, err)
	require.Equal(t, uint64(42), multi.ClusterID)
	require.Equal(t, []string{"etcd-0.pantheon.local:2379", "etcd-1.pantheon.local:2379"}, multi.Endpoints)
}

type clusterState struct {
	mu               sync.Mutex
	clusterID        uint64
	grantClusterID   uint64
	writeLostReply   bool
	items            map[string]*mvccpb.KeyValue
	keys             []string
	leaseID          int64
	leaseAlive       bool
	revision         int64
	grants           int
	registers        int
	txns             int
	revokes          int
	renewals         int
	released         bool
	lastActiveMember int
}

func newClusterState(clusterID uint64) *clusterState {
	return &clusterState{
		clusterID:      clusterID,
		grantClusterID: clusterID,
		items:          make(map[string]*mvccpb.KeyValue),
		revision:       5,
	}
}

type clusterMember struct {
	pb.UnimplementedKVServer
	pb.UnimplementedLeaseServer
	pb.UnimplementedMaintenanceServer

	idx          int
	endpoint     string
	addr         string
	clusterID    uint64
	hangStatus   bool
	state        *clusterState
	server       *grpc.Server
	listener     net.Listener
	statusCount  atomic.Int32
	renewalCount atomic.Int32
	stopOnce     sync.Once
}

func (m *clusterMember) stop() {
	m.stopOnce.Do(func() {
		m.server.Stop()
		_ = m.listener.Close()
	})
}

func (m *clusterMember) Status(ctx context.Context, _ *pb.StatusRequest) (*pb.StatusResponse, error) {
	m.statusCount.Add(1)

	if m.hangStatus {
		<-ctx.Done()
		return nil, ctx.Err()
	}

	return &pb.StatusResponse{
		Header: &pb.ResponseHeader{ClusterId: m.clusterID, Revision: 5},
	}, nil
}

func (m *clusterMember) LeaseGrant(_ context.Context, _ *pb.LeaseGrantRequest) (*pb.LeaseGrantResponse, error) {
	s := m.state
	s.mu.Lock()
	defer s.mu.Unlock()

	s.grants++
	s.lastActiveMember = m.idx
	s.revision++
	s.leaseID = 100 + int64(s.grants)
	s.leaseAlive = true

	return &pb.LeaseGrantResponse{
		Header: &pb.ResponseHeader{ClusterId: s.grantClusterID, Revision: s.revision},
		ID:     s.leaseID,
		TTL:    15,
	}, nil
}

func (m *clusterMember) LeaseKeepAlive(stream pb.Lease_LeaseKeepAliveServer) error {
	for {
		req, err := stream.Recv()
		if err != nil {
			return err
		}

		s := m.state
		s.mu.Lock()
		s.lastActiveMember = m.idx

		if !s.leaseAlive || req.ID != s.leaseID {
			s.mu.Unlock()
			return rpctypes.ErrLeaseNotFound
		}

		s.renewals++
		rev := s.revision
		cid := s.clusterID
		s.mu.Unlock()

		m.renewalCount.Add(1)

		if err := stream.Send(&pb.LeaseKeepAliveResponse{
			Header: &pb.ResponseHeader{ClusterId: cid, Revision: rev},
			ID:     req.ID,
			TTL:    15,
		}); err != nil {
			return err
		}
	}
}

func (m *clusterMember) LeaseTimeToLive(_ context.Context, req *pb.LeaseTimeToLiveRequest) (*pb.LeaseTimeToLiveResponse, error) {
	s := m.state
	s.mu.Lock()
	defer s.mu.Unlock()

	s.lastActiveMember = m.idx

	if !s.leaseAlive || req.ID != s.leaseID {
		return &pb.LeaseTimeToLiveResponse{
			Header: &pb.ResponseHeader{ClusterId: s.clusterID, Revision: s.revision},
			ID:     req.ID,
			TTL:    -1,
		}, nil
	}

	resp := &pb.LeaseTimeToLiveResponse{
		Header: &pb.ResponseHeader{ClusterId: s.clusterID, Revision: s.revision},
		ID:     req.ID,
		TTL:    14,
	}

	if req.Keys {
		for k, item := range s.items {
			if item.Lease == req.ID {
				resp.Keys = append(resp.Keys, []byte(k))
			}
		}
	}

	return resp, nil
}

func (m *clusterMember) LeaseRevoke(_ context.Context, req *pb.LeaseRevokeRequest) (*pb.LeaseRevokeResponse, error) {
	s := m.state
	s.mu.Lock()
	defer s.mu.Unlock()

	s.lastActiveMember = m.idx
	s.revokes++

	if !s.leaseAlive || req.ID != s.leaseID {
		return nil, status.Error(codes.NotFound, "lease missing")
	}

	s.leaseAlive = false
	s.released = true
	s.revision++

	return &pb.LeaseRevokeResponse{
		Header: &pb.ResponseHeader{ClusterId: s.clusterID, Revision: s.revision},
	}, nil
}

func (m *clusterMember) Txn(_ context.Context, req *pb.TxnRequest) (*pb.TxnResponse, error) {
	s := m.state
	s.mu.Lock()
	defer s.mu.Unlock()

	s.lastActiveMember = m.idx

	if len(req.Success) == 0 {
		return nil, status.Error(codes.InvalidArgument, "empty txn")
	}

	if req.Success[0].GetRequestPut() != nil {
		return m.txnPutLocked(req)
	}

	if req.Success[0].GetRequestDeleteRange() != nil {
		return m.txnDeleteLocked(req)
	}

	out := &pb.TxnResponse{
		Header:    &pb.ResponseHeader{ClusterId: s.clusterID, Revision: s.revision},
		Succeeded: true,
	}

	for _, op := range req.Success {
		rr := &pb.RangeResponse{Header: &pb.ResponseHeader{ClusterId: s.clusterID, Revision: s.revision}}

		if item := s.items[string(op.GetRequestRange().GetKey())]; item != nil {
			rr.Kvs = []*mvccpb.KeyValue{{
				Key:            append([]byte(nil), item.Key...),
				Value:          append([]byte(nil), item.Value...),
				Lease:          item.Lease,
				Version:        item.Version,
				CreateRevision: item.CreateRevision,
				ModRevision:    item.ModRevision,
			}}
			rr.Count = 1
		}

		out.Responses = append(out.Responses, &pb.ResponseOp{
			Response: &pb.ResponseOp_ResponseRange{ResponseRange: rr},
		})
	}

	return out, nil
}

func (m *clusterMember) txnPutLocked(req *pb.TxnRequest) (*pb.TxnResponse, error) {
	s := m.state
	s.registers++

	for _, c := range req.Compare {
		if c.Target == pb.Compare_CREATE && c.GetCreateRevision() == 0 {
			if s.items[string(c.Key)] != nil {
				return &pb.TxnResponse{
					Header: &pb.ResponseHeader{ClusterId: s.clusterID, Revision: s.revision},
				}, nil
			}
		}
	}

	s.revision++
	rev := s.revision
	out := &pb.TxnResponse{
		Header:    &pb.ResponseHeader{ClusterId: s.clusterID, Revision: rev},
		Succeeded: true,
	}

	for _, op := range req.Success {
		p := op.GetRequestPut()
		key := string(p.Key)
		s.keys = append(s.keys, key)
		s.items[key] = &mvccpb.KeyValue{
			Key:            append([]byte(nil), p.Key...),
			Value:          append([]byte(nil), p.Value...),
			Lease:          p.Lease,
			Version:        1,
			CreateRevision: rev,
			ModRevision:    rev,
		}
		out.Responses = append(out.Responses, &pb.ResponseOp{
			Response: &pb.ResponseOp_ResponsePut{
				ResponsePut: &pb.PutResponse{Header: &pb.ResponseHeader{ClusterId: s.clusterID, Revision: rev}},
			},
		})
	}

	if s.writeLostReply {
		return nil, status.Error(codes.DeadlineExceeded, "reply lost")
	}

	return out, nil
}

func (m *clusterMember) txnDeleteLocked(req *pb.TxnRequest) (*pb.TxnResponse, error) {
	s := m.state
	s.txns++

	for _, c := range req.Compare {
		item := s.items[string(c.Key)]
		if !clusterCompareMatches(c, item) {
			return &pb.TxnResponse{
				Header: &pb.ResponseHeader{ClusterId: s.clusterID, Revision: s.revision},
			}, nil
		}
	}

	s.revision++
	rev := s.revision
	out := &pb.TxnResponse{
		Header:    &pb.ResponseHeader{ClusterId: s.clusterID, Revision: rev},
		Succeeded: true,
	}

	for _, op := range req.Success {
		key := string(op.GetRequestDeleteRange().GetKey())
		delete(s.items, key)
		out.Responses = append(out.Responses, &pb.ResponseOp{
			Response: &pb.ResponseOp_ResponseDeleteRange{
				ResponseDeleteRange: &pb.DeleteRangeResponse{
					Header:  &pb.ResponseHeader{ClusterId: s.clusterID, Revision: rev},
					Deleted: 1,
				},
			},
		})
	}

	return out, nil
}

func clusterCompareMatches(c *pb.Compare, item *mvccpb.KeyValue) bool {
	if item == nil || c.Result != pb.Compare_EQUAL || len(c.RangeEnd) != 0 {
		return false
	}

	switch c.Target {
	case pb.Compare_VERSION:
		return c.GetVersion() == item.Version
	case pb.Compare_CREATE:
		return c.GetCreateRevision() == item.CreateRevision
	case pb.Compare_MOD:
		return c.GetModRevision() == item.ModRevision
	case pb.Compare_VALUE:
		return bytes.Equal(c.GetValue(), item.Value)
	case pb.Compare_LEASE:
		return c.GetLease() == item.Lease && c.TargetUnion != nil
	default:
		return false
	}
}

type clusterHarness struct {
	endpoints []string
	state     *clusterState
	members   []*clusterMember
	dialOpt   grpc.DialOption
}

func startClusterHarness(t *testing.T, memberClusters []uint64) *clusterHarness {
	t.Helper()

	state := newClusterState(42)
	endpoints := make([]string, len(memberClusters))
	members := make([]*clusterMember, len(memberClusters))
	addrMap := make(map[string]string, len(memberClusters))

	var lc net.ListenConfig

	for i, cid := range memberClusters {
		ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)

		ep := fmt.Sprintf("etcd-%d.pantheon.local:2379", i)
		srv := grpc.NewServer()
		m := &clusterMember{
			idx:       i,
			endpoint:  ep,
			addr:      ln.Addr().String(),
			clusterID: cid,
			state:     state,
			server:    srv,
			listener:  ln,
		}
		pb.RegisterKVServer(srv, m)
		pb.RegisterLeaseServer(srv, m)
		pb.RegisterMaintenanceServer(srv, m)
		t.Cleanup(m.stop)

		go func() { _ = srv.Serve(ln) }()

		endpoints[i] = ep
		members[i] = m
		addrMap[ep] = ln.Addr().String()
	}

	dialer := &net.Dialer{}
	dialOpt := grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
		target, ok := addrMap[addr]
		if !ok {
			return nil, errors.New("unknown endpoint")
		}

		return dialer.DialContext(ctx, "tcp", target)
	})

	return &clusterHarness{
		endpoints: endpoints,
		state:     state,
		members:   members,
		dialOpt:   dialOpt,
	}
}

func TestMultiEndpointPreflightRejectsMixedAndUnreachable(t *testing.T) {
	t.Parallel()

	t.Run("mixed_cluster", func(t *testing.T) {
		t.Parallel()

		h := startClusterHarness(t, []uint64{42, 43})
		a := NewAccount()
		target, err := ParseRegistryTarget(h.endpoints, "42", true)
		require.NoError(t, err)

		rr, cleanup, err := NewRegistrarWithTarget(target, "", "", func(context.Context) bool { return true }, a, h.dialOpt)
		require.NoError(t, err)
		t.Cleanup(cleanup)

		inst := accountInstance(t, a, "account-mixed")
		require.ErrorIs(t, rr.Register(t.Context(), inst), errRegistration)
		require.Equal(t, "failed", a.Status().State)

		for _, m := range h.members {
			require.Equal(t, int32(1), m.statusCount.Load())
		}

		h.state.mu.Lock()
		defer h.state.mu.Unlock()
		require.Zero(t, h.state.grants)
		require.Zero(t, h.state.registers)
		require.Empty(t, h.state.items)
	})

	t.Run("unreachable_member", func(t *testing.T) {
		t.Parallel()

		h := startClusterHarness(t, []uint64{42, 42})
		h.members[1].stop()

		a := NewNotice()
		target, err := ParseRegistryTarget(h.endpoints, "42", true)
		require.NoError(t, err)

		rr, cleanup, err := NewRegistrarWithTarget(target, "", "", func(context.Context) bool { return true }, a, h.dialOpt)
		require.NoError(t, err)
		t.Cleanup(cleanup)

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		inst := noticeInstance(t, a, "notice-down")
		require.ErrorIs(t, rr.Register(ctx, inst), errRegistration)
		require.Equal(t, "failed", a.Status().State)
		require.Equal(t, int32(1), h.members[0].statusCount.Load())

		h.state.mu.Lock()
		defer h.state.mu.Unlock()
		require.Zero(t, h.state.grants)
		require.Zero(t, h.state.registers)
		require.Empty(t, h.state.items)
	})

	t.Run("bounded_timeout_member", func(t *testing.T) {
		t.Parallel()

		h := startClusterHarness(t, []uint64{42, 42})
		h.members[1].hangStatus = true

		a := NewAccount()
		target, err := ParseRegistryTarget(h.endpoints, "42", true)
		require.NoError(t, err)

		rr, cleanup, err := NewRegistrarWithTarget(target, "", "", func(context.Context) bool { return true }, a, h.dialOpt)
		require.NoError(t, err)
		t.Cleanup(cleanup)

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		start := time.Now()
		inst := accountInstance(t, a, "account-hang")
		require.ErrorIs(t, rr.Register(ctx, inst), errRegistration)
		require.Less(t, time.Since(start), 5*time.Second)
		require.Equal(t, "failed", a.Status().State)

		h.state.mu.Lock()
		defer h.state.mu.Unlock()
		require.Zero(t, h.state.grants)
		require.Zero(t, h.state.registers)
		require.Empty(t, h.state.items)
	})

	t.Run("grant_wrong_cluster", func(t *testing.T) {
		t.Parallel()

		h := startClusterHarness(t, []uint64{42, 42})
		h.state.grantClusterID = 99

		a := NewAccount()
		target, err := ParseRegistryTarget(h.endpoints, "42", true)
		require.NoError(t, err)

		rr, cleanup, err := NewRegistrarWithTarget(target, "", "", func(context.Context) bool { return true }, a, h.dialOpt)
		require.NoError(t, err)
		t.Cleanup(cleanup)

		inst := accountInstance(t, a, "account-grant")
		require.ErrorIs(t, rr.Register(t.Context(), inst), errRegistration)
		require.Equal(t, "failed", a.Status().State)

		h.state.mu.Lock()
		defer h.state.mu.Unlock()
		require.Equal(t, 1, h.state.grants)
		require.Zero(t, h.state.registers)
		require.Empty(t, h.state.items)
	})
}

func TestMultiEndpointFailoverAndRetirement(t *testing.T) {
	t.Parallel()

	for _, svc := range []struct {
		name  string
		newA  func() *Admission
		build func(*testing.T, *Admission, string) *registry.ServiceInstance
		node  string
	}{
		{"account", NewAccount, accountInstance, "account-ha"},
		{"notice", NewNotice, noticeInstance, "notice-ha"},
	} {
		t.Run(svc.name, func(t *testing.T) {
			t.Parallel()

			h := startClusterHarness(t, []uint64{42, 42})
			a := svc.newA()
			target, err := ParseRegistryTarget(h.endpoints, "42", true)
			require.NoError(t, err)

			rr, cleanup, err := NewRegistrarWithTarget(target, "", "", func(context.Context) bool { return true }, a, h.dialOpt)
			require.NoError(t, err)
			t.Cleanup(cleanup)

			inst := svc.build(t, a, svc.node)
			require.NoError(t, rr.Register(t.Context(), inst))
			require.Eventually(t, func() bool { return a.Status().State == "ready" }, 3*time.Second, 10*time.Millisecond)

			for _, m := range h.members {
				require.Equal(t, int32(1), m.statusCount.Load())
			}

			h.state.mu.Lock()
			active := h.state.lastActiveMember
			h.state.mu.Unlock()

			survivor := 1 - active
			beforeSurvivor := h.members[survivor].renewalCount.Load()

			h.members[active].stop()
			afterActiveStop := h.members[active].renewalCount.Load()

			require.Eventually(t, func() bool {
				return h.members[survivor].renewalCount.Load() >= beforeSurvivor+2 && a.Status().State == "ready"
			}, 8*time.Second, 50*time.Millisecond)

			require.Equal(t, afterActiveStop, h.members[active].renewalCount.Load())
			require.Equal(t, "ready", a.Status().State)

			h.state.mu.Lock()
			require.Equal(t, 1, h.state.grants)
			require.Equal(t, 1, h.state.registers)
			h.state.mu.Unlock()

			require.NoError(t, a.Stop(t.Context()))
			require.NoError(t, rr.Deregister(t.Context(), inst))

			h.state.mu.Lock()
			defer h.state.mu.Unlock()
			require.True(t, h.state.released)
			require.Equal(t, 1, h.state.txns)
			require.Equal(t, 1, h.state.revokes)
			require.Len(t, h.state.items, 1)
			require.Equal(t, inst.ID, string(h.state.items["/pantheon-local/pending/"+svc.node].GetValue()))
		})
	}
}

func TestMultiEndpointDriftOwnershipLossAndNoReplay(t *testing.T) {
	t.Parallel()

	t.Run("endpoint_drift", func(t *testing.T) {
		t.Parallel()

		h := startClusterHarness(t, []uint64{42, 42})
		a := NewAccount()
		target, err := ParseRegistryTarget(h.endpoints, "42", true)
		require.NoError(t, err)

		rr, cleanup, err := NewRegistrarWithTarget(target, "", "", func(context.Context) bool { return true }, a, h.dialOpt)
		require.NoError(t, err)
		t.Cleanup(cleanup)

		inst := accountInstance(t, a, "account-drift")
		require.NoError(t, rr.Register(t.Context(), inst))
		require.Eventually(t, func() bool { return a.Status().State == "ready" }, 3*time.Second, 10*time.Millisecond)

		reg, ok := rr.(*registrar)
		require.True(t, ok)
		reg.client.SetEndpoints(h.endpoints[1])

		require.Eventually(t, func() bool { return a.Status().State == "failed" }, 4*time.Second, 20*time.Millisecond)
		require.ErrorIs(t, rr.Deregister(t.Context(), inst), errRegistration)

		h.state.mu.Lock()
		defer h.state.mu.Unlock()
		require.Zero(t, h.state.txns)
		require.Zero(t, h.state.revokes)
		require.Len(t, h.state.items, 3)
	})

	t.Run("lease_revoked_on_survivor", func(t *testing.T) {
		t.Parallel()

		h := startClusterHarness(t, []uint64{42, 42})
		a := NewNotice()
		target, err := ParseRegistryTarget(h.endpoints, "42", true)
		require.NoError(t, err)

		rr, cleanup, err := NewRegistrarWithTarget(target, "", "", func(context.Context) bool { return true }, a, h.dialOpt)
		require.NoError(t, err)
		t.Cleanup(cleanup)

		inst := noticeInstance(t, a, "notice-loss")
		require.NoError(t, rr.Register(t.Context(), inst))
		require.Eventually(t, func() bool { return a.Status().State == "ready" }, 3*time.Second, 10*time.Millisecond)

		h.state.mu.Lock()
		active := h.state.lastActiveMember
		h.state.mu.Unlock()

		survivor := 1 - active
		before := h.members[survivor].renewalCount.Load()
		h.members[active].stop()

		require.Eventually(t, func() bool {
			return h.members[survivor].renewalCount.Load() >= before+1
		}, 6*time.Second, 50*time.Millisecond)

		h.state.mu.Lock()
		h.state.leaseAlive = false
		h.state.mu.Unlock()

		require.Eventually(t, func() bool { return a.Status().State == "failed" }, 4*time.Second, 20*time.Millisecond)
		require.ErrorIs(t, rr.Deregister(t.Context(), inst), errRegistration)

		h.state.mu.Lock()
		defer h.state.mu.Unlock()
		require.Zero(t, h.state.txns)
		require.Zero(t, h.state.revokes)
	})

	t.Run("altered_slot_on_survivor", func(t *testing.T) {
		t.Parallel()

		h := startClusterHarness(t, []uint64{42, 42})
		a := NewAccount()
		target, err := ParseRegistryTarget(h.endpoints, "42", true)
		require.NoError(t, err)

		rr, cleanup, err := NewRegistrarWithTarget(target, "", "", func(context.Context) bool { return true }, a, h.dialOpt)
		require.NoError(t, err)
		t.Cleanup(cleanup)

		inst := accountInstance(t, a, "account-tamper")
		require.NoError(t, rr.Register(t.Context(), inst))
		require.Eventually(t, func() bool { return a.Status().State == "ready" }, 3*time.Second, 10*time.Millisecond)

		h.state.mu.Lock()
		active := h.state.lastActiveMember
		h.state.mu.Unlock()

		survivor := 1 - active
		before := h.members[survivor].renewalCount.Load()
		h.members[active].stop()

		require.Eventually(t, func() bool {
			return h.members[survivor].renewalCount.Load() >= before+1
		}, 6*time.Second, 50*time.Millisecond)

		h.state.mu.Lock()
		h.state.items["/pantheon-local/slots/account-tamper"].Value = []byte("other-generation")
		h.state.mu.Unlock()

		require.Eventually(t, func() bool { return a.Status().State == "failed" }, 4*time.Second, 20*time.Millisecond)
		require.ErrorIs(t, rr.Deregister(t.Context(), inst), errRegistration)

		h.state.mu.Lock()
		defer h.state.mu.Unlock()
		require.Zero(t, h.state.txns)
		require.Zero(t, h.state.revokes)
	})

	t.Run("write_lost_reply_no_replay", func(t *testing.T) {
		t.Parallel()

		h := startClusterHarness(t, []uint64{42, 42})
		h.state.writeLostReply = true

		a := NewAccount()
		target, err := ParseRegistryTarget(h.endpoints, "42", true)
		require.NoError(t, err)

		rr, cleanup, err := NewRegistrarWithTarget(target, "", "", func(context.Context) bool { return true }, a, h.dialOpt)
		require.NoError(t, err)
		t.Cleanup(cleanup)

		inst := accountInstance(t, a, "account-noreplay")
		require.ErrorIs(t, rr.Register(t.Context(), inst), errRegistration)
		require.Equal(t, "failed", a.Status().State)
		require.ErrorIs(t, rr.Deregister(t.Context(), inst), errRegistration)

		h.state.mu.Lock()
		defer h.state.mu.Unlock()
		require.Equal(t, 1, h.state.grants)
		require.Equal(t, 1, h.state.registers)
		require.Zero(t, h.state.txns)
		require.Zero(t, h.state.revokes)
		require.Len(t, h.state.items, 3)
	})
}
