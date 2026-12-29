package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-kratos/kratos/v3"
	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/lares/internal/admission"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	demoClusterID  = uint64(42)
	demoTimeout    = 20 * time.Second
	successMessage = "LARES_REGISTRY_OK\n"
	failureMessage = "lares registry verification failed\n"
)

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		_, _ = io.WriteString(stderr, failureMessage)
		return 1
	}

	runCtx := ctx
	if _, hasDeadline := runCtx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc

		runCtx, cancel = context.WithTimeout(runCtx, demoTimeout)
		defer cancel()
	}

	if err := verify(runCtx); err != nil {
		_, _ = io.WriteString(stderr, failureMessage)
		return 1
	}

	_, _ = io.WriteString(stdout, successMessage)

	return 0
}

func verify(ctx context.Context) error {
	if err := verifyTargetParsing(); err != nil {
		return err
	}

	if err := verifyMixedClusterZeroWrite(ctx); err != nil {
		return err
	}

	var (
		wg         sync.WaitGroup
		accountErr error
		noticeErr  error
	)

	wg.Go(func() {
		accountErr = verifyServiceFailover(ctx, admission.NewAccount(), "lares.account.interface", "account-demo")
	})
	wg.Go(func() {
		noticeErr = verifyServiceFailover(ctx, admission.NewNotice(), "lares.notice.interface", "notice-demo")
	})
	wg.Wait()

	if accountErr != nil {
		return accountErr
	}

	return noticeErr
}

func verifyTargetParsing() error {
	eps := []string{"etcd-0.pantheon.local:2379", "etcd-1.pantheon.local:2379"}

	if got, err := admission.ParseRegistryTarget([]string{"127.0.0.1:2379"}, "", false); err != nil || got.ClusterID != 0 {
		return errors.New("legacy single endpoint rejected")
	}

	seventeen := make([]string, 17)
	for i := range seventeen {
		seventeen[i] = fmt.Sprintf("etcd-%d.pantheon.local:2379", i)
	}

	rejected := []struct {
		endpoints  []string
		clusterID  string
		clusterSet bool
	}{
		{eps, "", false},
		{eps[:1], "", true},
		{eps[:1], "042", true},
		{[]string{"127.0.0.1:2379"}, "42", true},
		{[]string{eps[0], eps[0]}, "42", true},
		{seventeen, "42", true},
	}

	for _, tc := range rejected {
		if _, err := admission.ParseRegistryTarget(tc.endpoints, tc.clusterID, tc.clusterSet); err == nil {
			return errors.New("invalid target unexpectedly accepted")
		}
	}

	got, err := admission.ParseRegistryTarget(eps, "42", true)
	if err != nil || got.ClusterID != demoClusterID || len(got.Endpoints) != 2 {
		return errors.New("valid multi-endpoint target rejected")
	}

	return nil
}

func verifyMixedClusterZeroWrite(ctx context.Context) error {
	h, err := startDemoCluster(ctx, demoClusterID, []uint64{demoClusterID, demoClusterID + 1})
	if err != nil {
		return err
	}

	defer h.close()

	a := admission.NewAccount()

	inst, err := buildInstance(a, "lares.account.interface", "account-mixed")
	if err != nil {
		return err
	}

	target, err := admission.ParseRegistryTarget(h.endpoints, "42", true)
	if err != nil {
		return err
	}

	rr, cleanup, err := admission.NewRegistrarWithTarget(target, "", "", func(context.Context) bool { return true }, a, h.dialOpt)
	if err != nil {
		return err
	}

	defer cleanup()

	if err := rr.Register(ctx, inst); err == nil {
		return errors.New("mixed cluster unexpectedly registered")
	}

	for _, m := range h.members {
		if m.statusCount.Load() != 1 {
			return errors.New("mixed cluster did not probe all endpoints")
		}
	}

	h.state.mu.Lock()
	defer h.state.mu.Unlock()

	if h.state.grants != 0 || h.state.registers != 0 || len(h.state.items) != 0 {
		return errors.New("mixed cluster wrote state")
	}

	return nil
}

func verifyServiceFailover(ctx context.Context, a *admission.Admission, service, node string) error {
	h, err := startDemoCluster(ctx, demoClusterID, []uint64{demoClusterID, demoClusterID})
	if err != nil {
		return err
	}

	defer h.close()

	inst, err := buildInstance(a, service, node)
	if err != nil {
		return err
	}

	target, err := admission.ParseRegistryTarget(h.endpoints, "42", true)
	if err != nil {
		return err
	}

	rr, cleanup, err := admission.NewRegistrarWithTarget(target, "", "", func(context.Context) bool { return true }, a, h.dialOpt)
	if err != nil {
		return err
	}

	defer cleanup()

	if err := rr.Register(ctx, inst); err != nil {
		return err
	}

	if !waitUntil(ctx, 4*time.Second, func() bool { return a.Status().State == "ready" }) {
		return errors.New("service did not become ready")
	}

	for _, m := range h.members {
		if m.statusCount.Load() != 1 {
			return errors.New("preflight did not probe all endpoints")
		}
	}

	h.state.mu.Lock()
	active := h.state.lastActiveMember
	h.state.mu.Unlock()

	survivor := 1 - active
	before := h.members[survivor].renewalCount.Load()

	h.members[active].stop()
	afterStop := h.members[active].renewalCount.Load()

	if !waitUntil(ctx, 8*time.Second, func() bool {
		return h.members[survivor].renewalCount.Load() >= before+2 && a.Status().State == "ready"
	}) {
		return errors.New("native failover did not sustain lease")
	}

	if h.members[active].renewalCount.Load() != afterStop {
		return errors.New("stopped endpoint unexpectedly served renewal")
	}

	h.state.mu.Lock()
	grants := h.state.grants
	registers := h.state.registers
	h.state.mu.Unlock()

	if grants != 1 || registers != 1 {
		return errors.New("failover triggered re-grant or re-register")
	}

	if err := a.Stop(ctx); err != nil {
		return err
	}

	if err := rr.Deregister(ctx, inst); err != nil {
		return err
	}

	h.state.mu.Lock()
	defer h.state.mu.Unlock()

	pending := h.state.items["/pantheon-local/pending/"+node]
	if !h.state.released || h.state.txns != 1 || h.state.revokes != 1 || len(h.state.items) != 1 ||
		pending == nil || string(pending.Value) != inst.ID {
		return errors.New("retirement over surviving endpoint failed")
	}

	return nil
}

func waitUntil(ctx context.Context, limit time.Duration, check func() bool) bool {
	deadline := time.NewTimer(limit)
	defer deadline.Stop()

	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()

	for {
		if check() {
			return true
		}

		select {
		case <-ctx.Done():
			return false
		case <-deadline.C:
			return false
		case <-ticker.C:
		}
	}
}

type captureRegistrar struct {
	registry.Registrar
	instance *registry.ServiceInstance
}

var errCapture = errors.New("capture instance")

func (c *captureRegistrar) Register(_ context.Context, s *registry.ServiceInstance) error {
	c.instance = s
	return errCapture
}

func buildInstance(a *admission.Admission, service, node string) (*registry.ServiceInstance, error) {
	label := admission.Label{
		Service: service,
		Profile: "DEV",
		Color:   "local",
		Version: "v0.0.1",
		Node:    node,
	}
	opts := a.Registration(
		label,
		&url.URL{Scheme: "http", Host: "127.0.0.1:8100"},
		&url.URL{Scheme: "grpc", Host: "127.0.0.1:9100"},
	)
	capture := new(captureRegistrar)
	app := kratos.New(append(opts, kratos.Registrar(capture))...)

	if err := app.Run(); !errors.Is(err, errCapture) || capture.instance == nil {
		return nil, errors.New("capture service instance failed")
	}

	return capture.instance, nil
}

type demoState struct {
	mu               sync.Mutex
	clusterID        uint64
	items            map[string]*mvccpb.KeyValue
	leaseID          int64
	leaseAlive       bool
	revision         int64
	grants           int
	registers        int
	txns             int
	revokes          int
	released         bool
	lastActiveMember int
}

type demoMember struct {
	pb.UnimplementedKVServer
	pb.UnimplementedLeaseServer
	pb.UnimplementedMaintenanceServer

	idx          int
	clusterID    uint64
	state        *demoState
	server       *grpc.Server
	listener     net.Listener
	statusCount  atomic.Int32
	renewalCount atomic.Int32
	stopOnce     sync.Once
}

func (m *demoMember) stop() {
	m.stopOnce.Do(func() {
		m.server.Stop()
		_ = m.listener.Close()
	})
}

func (m *demoMember) Status(_ context.Context, _ *pb.StatusRequest) (*pb.StatusResponse, error) {
	m.statusCount.Add(1)

	return &pb.StatusResponse{
		Header: &pb.ResponseHeader{ClusterId: m.clusterID, Revision: 5},
	}, nil
}

func (m *demoMember) LeaseGrant(_ context.Context, _ *pb.LeaseGrantRequest) (*pb.LeaseGrantResponse, error) {
	s := m.state
	s.mu.Lock()
	defer s.mu.Unlock()

	s.grants++
	s.lastActiveMember = m.idx
	s.revision++
	s.leaseID = 100 + int64(s.grants)
	s.leaseAlive = true

	return &pb.LeaseGrantResponse{
		Header: &pb.ResponseHeader{ClusterId: s.clusterID, Revision: s.revision},
		ID:     s.leaseID,
		TTL:    15,
	}, nil
}

func (m *demoMember) LeaseKeepAlive(stream pb.Lease_LeaseKeepAliveServer) error {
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

func (m *demoMember) LeaseTimeToLive(_ context.Context, req *pb.LeaseTimeToLiveRequest) (*pb.LeaseTimeToLiveResponse, error) {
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

func (m *demoMember) LeaseRevoke(_ context.Context, req *pb.LeaseRevokeRequest) (*pb.LeaseRevokeResponse, error) {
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

func (m *demoMember) Txn(_ context.Context, req *pb.TxnRequest) (*pb.TxnResponse, error) {
	s := m.state
	s.mu.Lock()
	defer s.mu.Unlock()

	s.lastActiveMember = m.idx

	if len(req.Success) == 0 {
		return nil, status.Error(codes.InvalidArgument, "empty txn")
	}

	if req.Success[0].GetRequestPut() != nil {
		return m.txnPutLocked(req), nil
	}

	if req.Success[0].GetRequestDeleteRange() != nil {
		return m.txnDeleteLocked(req), nil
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

func (m *demoMember) txnPutLocked(req *pb.TxnRequest) *pb.TxnResponse {
	s := m.state
	s.registers++

	for _, c := range req.Compare {
		if c.Target == pb.Compare_CREATE && c.GetCreateRevision() == 0 && s.items[string(c.Key)] != nil {
			return &pb.TxnResponse{
				Header: &pb.ResponseHeader{ClusterId: s.clusterID, Revision: s.revision},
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

	return out
}

func (m *demoMember) txnDeleteLocked(req *pb.TxnRequest) *pb.TxnResponse {
	s := m.state
	s.txns++

	for _, c := range req.Compare {
		if !demoCompareMatches(c, s.items[string(c.Key)]) {
			return &pb.TxnResponse{
				Header: &pb.ResponseHeader{ClusterId: s.clusterID, Revision: s.revision},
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
		delete(s.items, string(op.GetRequestDeleteRange().GetKey()))
		out.Responses = append(out.Responses, &pb.ResponseOp{
			Response: &pb.ResponseOp_ResponseDeleteRange{
				ResponseDeleteRange: &pb.DeleteRangeResponse{
					Header:  &pb.ResponseHeader{ClusterId: s.clusterID, Revision: rev},
					Deleted: 1,
				},
			},
		})
	}

	return out
}

func demoCompareMatches(c *pb.Compare, item *mvccpb.KeyValue) bool {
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

type demoCluster struct {
	endpoints []string
	state     *demoState
	members   []*demoMember
	dialOpt   grpc.DialOption
}

func (c *demoCluster) close() {
	for _, m := range c.members {
		m.stop()
	}
}

func startDemoCluster(ctx context.Context, clusterID uint64, memberClusters []uint64) (*demoCluster, error) {
	state := &demoState{
		clusterID: clusterID,
		items:     make(map[string]*mvccpb.KeyValue),
		revision:  5,
	}
	endpoints := make([]string, len(memberClusters))
	members := make([]*demoMember, len(memberClusters))
	addrMap := make(map[string]string, len(memberClusters))

	var lc net.ListenConfig

	for i, cid := range memberClusters {
		ln, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
		if err != nil {
			for j := range i {
				members[j].stop()
			}

			return nil, err
		}

		ep := fmt.Sprintf("etcd-%d.pantheon.local:2379", i)
		srv := grpc.NewServer()
		m := &demoMember{
			idx:       i,
			clusterID: cid,
			state:     state,
			server:    srv,
			listener:  ln,
		}
		pb.RegisterKVServer(srv, m)
		pb.RegisterLeaseServer(srv, m)
		pb.RegisterMaintenanceServer(srv, m)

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

	return &demoCluster{
		endpoints: endpoints,
		state:     state,
		members:   members,
		dialOpt:   dialOpt,
	}, nil
}
