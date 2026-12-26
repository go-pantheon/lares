package server

import (
	"bytes"
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v3/registry"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	"github.com/stretchr/testify/require"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	etcdclient "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Count attempts after both the etcd and gRPC retry layers. The first TTL
// read occurs after the monitor joined, so faults there cannot be caught by it.
type registryRPC struct {
	pb.UnimplementedKVServer
	pb.UnimplementedLeaseServer

	mu                                     sync.Mutex
	conn                                   net.Conn
	items                                  map[string]*mvccpb.KeyValue
	keys                                   []string
	fault                                  string
	register, ttl, txns, revokes, renewals int
	released, disconnected                 bool
}

// Cut the active socket after applying a write. Keep accepting connections
// so a transparent retry would reach the server and increment the count.
type registryListener struct {
	net.Listener
	store *registryRPC
}

func (l registryListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		l.store.mu.Lock()
		l.store.conn = conn
		l.store.mu.Unlock()
	}

	return conn, err
}

func registryClient(t *testing.T, fault string) (*etcdclient.Client, *registryRPC) {
	t.Helper()

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	s := &registryRPC{fault: fault, items: make(map[string]*mvccpb.KeyValue)}
	g := grpc.NewServer()
	pb.RegisterKVServer(g, s)
	pb.RegisterLeaseServer(g, s)
	t.Cleanup(g.Stop)

	go func() { _ = g.Serve(registryListener{ln, s}) }()

	client, err := registrationClient(&conf.Registry{Etcd: &conf.Etcd{Endpoints: []string{ln.Addr().String()}}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })

	return client, s
}

func header(rev int64) *pb.ResponseHeader {
	return &pb.ResponseHeader{ClusterId: 91, Revision: rev}
}

func (s *registryRPC) LeaseGrant(context.Context, *pb.LeaseGrantRequest) (*pb.LeaseGrantResponse, error) {
	h := header(6)
	if s.fault == "grant cluster" {
		h.ClusterId = 0
	}

	return &pb.LeaseGrantResponse{Header: h, ID: 17, TTL: 15}, nil
}

func (s *registryRPC) LeaseKeepAlive(stream pb.Lease_LeaseKeepAliveServer) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}

	s.mu.Lock()
	s.renewals++
	s.mu.Unlock()

	return stream.Send(&pb.LeaseKeepAliveResponse{Header: header(7), ID: req.ID, TTL: 15})
}

func (s *registryRPC) LeaseTimeToLive(_ context.Context, req *pb.LeaseTimeToLiveRequest) (*pb.LeaseTimeToLiveResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.ttl++
	resp := &pb.LeaseTimeToLiveResponse{Header: header(7), ID: 17, TTL: 14}

	if req.ID != 17 {
		return nil, status.Error(codes.NotFound, "wrong lease")
	}

	if s.ttl == 2 {
		resp.Header.Revision = 8

		if !req.Keys {
			return nil, status.Error(codes.InvalidArgument, "attached keys not requested")
		}

		for key, item := range s.items {
			if item.Lease == req.ID {
				resp.Keys = append(resp.Keys, []byte(key))
			}
		}

		if s.fault == "switched before revoke" {
			resp.Header.ClusterId++
		}

		return resp, nil
	}

	switch s.fault {
	case "shared lease":
		key := "/pantheon-local/slots/other"
		s.items[key] = &mvccpb.KeyValue{Key: []byte(key), Lease: req.ID, Value: []byte("another-generation")}
	case "ttl cluster":
		resp.Header.ClusterId++
	case "lease lost":
		resp.TTL = -1
	case "other lease":
		resp.ID++
	case "slot rewrite":
		row := s.items[s.keys[1]]
		row.ModRevision++
		row.Version++
	case "missing slot":
		delete(s.items, s.keys[1])
	case "wrong generation":
		s.items[s.keys[0]].Value = []byte("other")
	case "slot lease":
		s.items[s.keys[1]].Lease++
	case "pending lease":
		s.items[s.keys[2]].Lease++
	case "pending recreated":
		s.items[s.keys[2]].CreateRevision++
	case "pending rewrite":
		s.items[s.keys[2]].ModRevision++
	case "registration version":
		s.items[s.keys[0]].Version++
	}

	return resp, nil
}

func (s *registryRPC) LeaseRevoke(ctx context.Context, req *pb.LeaseRevokeRequest) (*pb.LeaseRevokeResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.revokes++

	if req.ID != 17 || s.ttl != 2 || len(s.items) != 1 {
		return nil, status.Error(codes.FailedPrecondition, "bad release order")
	}

	h := header(8)

	switch s.fault {
	case "revoke denied":
		return nil, status.Error(codes.PermissionDenied, "private")
	case "revoke unavailable":
		return nil, status.Error(codes.Unavailable, "private")
	case "revoke timeout":
		<-ctx.Done()
		return nil, ctx.Err()
	case "revoke cluster":
		h.ClusterId++
	}

	s.released = true

	if s.fault == "revoke disconnect" {
		s.disconnected = s.conn.Close() == nil
	}

	if s.fault == "revoke lost reply" {
		return nil, status.Error(codes.DeadlineExceeded, "private")
	}

	return &pb.LeaseRevokeResponse{Header: h}, nil
}

func (s *registryRPC) Txn(ctx context.Context, req *pb.TxnRequest) (*pb.TxnResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(req.Success) == 0 {
		return nil, status.Error(codes.InvalidArgument, "empty txn")
	}

	if req.Success[0].GetRequestDeleteRange() != nil {
		return s.remove(ctx, req)
	}

	out := &pb.TxnResponse{Header: header(7), Succeeded: true}

	if req.Success[0].GetRequestPut() != nil {
		s.register++
		if s.fault == "register occupied" {
			return &pb.TxnResponse{Header: header(7)}, nil
		}

		for _, op := range req.Success {
			p := op.GetRequestPut()
			key := string(p.Key)
			s.keys = append(s.keys, key)
			s.items[key] = &mvccpb.KeyValue{Key: p.Key, Value: p.Value, Lease: p.Lease, Version: 1, CreateRevision: 7, ModRevision: 7}

			out.Responses = append(out.Responses, &pb.ResponseOp{Response: &pb.ResponseOp_ResponsePut{ResponsePut: &pb.PutResponse{Header: &pb.ResponseHeader{Revision: 7}}}})
		}

		switch s.fault {
		case "register cluster":
			out.Header.ClusterId++
		case "put cluster":
			out.Responses[0].GetResponsePut().Header.ClusterId = out.Header.ClusterId + 1
		case "put revision":
			out.Responses[1].GetResponsePut().Header.Revision++
		case "omitted headers":
			out.Responses[2].GetResponsePut().Header = nil
		}

		if s.fault == "register lost reply" {
			return nil, status.Error(codes.DeadlineExceeded, "private")
		}

		return out, nil
	}

	for _, op := range req.Success {
		row := s.items[string(op.GetRequestRange().Key)]
		out.Responses = append(out.Responses, &pb.ResponseOp{Response: &pb.ResponseOp_ResponseRange{ResponseRange: &pb.RangeResponse{Kvs: []*mvccpb.KeyValue{row}}}})
	}

	return out, nil
}

func matches(c *pb.Compare, item *mvccpb.KeyValue) bool {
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

func (s *registryRPC) remove(ctx context.Context, req *pb.TxnRequest) (*pb.TxnResponse, error) {
	s.txns++
	if s.ttl != 1 || len(req.Success) != 2 || len(req.Compare) != 15 || len(req.Failure) != 0 {
		return nil, status.Error(codes.InvalidArgument, "missing proof")
	}

	seen := map[string]map[pb.Compare_CompareTarget]bool{}

	for _, c := range req.Compare {
		k := string(c.Key)
		if seen[k] == nil {
			seen[k] = map[pb.Compare_CompareTarget]bool{}
		}

		if seen[k][c.Target] || !matches(c, s.items[k]) {
			return &pb.TxnResponse{Header: header(7)}, nil
		}

		seen[k][c.Target] = true
	}

	switch s.fault {
	case "txn timeout":
		<-ctx.Done()
		return nil, ctx.Err()
	case "txn unavailable":
		return nil, status.Error(codes.Unavailable, "private")
	case "txn denied":
		return nil, status.Error(codes.PermissionDenied, "private")
	}

	out := &pb.TxnResponse{Header: header(8), Succeeded: true}

	for i, op := range req.Success {
		d := op.GetRequestDeleteRange()
		if d == nil || string(d.Key) != s.keys[i] || len(d.RangeEnd) != 0 {
			return nil, status.Error(codes.InvalidArgument, "not exact")
		}

		delete(s.items, s.keys[i])

		ack := &pb.DeleteRangeResponse{Header: &pb.ResponseHeader{Revision: 8}, Deleted: 1}
		out.Responses = append(out.Responses, &pb.ResponseOp{Response: &pb.ResponseOp_ResponseDeleteRange{ResponseDeleteRange: ack}})
	}

	switch s.fault {
	case "txn disconnect":
		s.disconnected = s.conn.Close() == nil
	case "txn lost reply":
		return nil, status.Error(codes.DeadlineExceeded, "private")
	case "txn cluster":
		out.Header.ClusterId++
	case "txn revision":
		out.Header.Revision = 7
	case "delete revision":
		out.Responses[0].GetResponseDeleteRange().Header.Revision--
	case "delete cluster":
		out.Responses[1].GetResponseDeleteRange().Header.ClusterId = out.Header.ClusterId + 1
	case "omitted headers":
		out.Responses[1].GetResponseDeleteRange().Header = nil
	case "short reply":
		out.Responses = out.Responses[:1]
	case "short delete":
		out.Responses[1].GetResponseDeleteRange().Deleted = 0
	}

	return out, nil
}

func liveRegistrar(t *testing.T, fault string) (*registrar, *registry.ServiceInstance, *registryRPC) {
	t.Helper()
	client, store := registryClient(t, fault)
	a := NewAdmission()
	r := &registrar{client: client, admission: a, dependencies: func(context.Context) bool { return true }}
	t.Cleanup(r.stop)

	return r, accountInstance(t, a, "account"), store
}

func TestRetirementRPC(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		fault              string
		ttl, txns, revokes int
		keysLeft           int
		released           bool
	}{
		{"normal", 2, 1, 1, 1, true},
		{"omitted headers", 2, 1, 1, 1, true},
		{"shared lease", 2, 1, 0, 2, false},
		{"delete cluster", 1, 1, 0, 1, false},
		{"slot rewrite", 1, 1, 0, 3, false},
		{"missing slot", 1, 1, 0, 2, false},
		{"wrong generation", 1, 1, 0, 3, false},
		{"slot lease", 1, 1, 0, 3, false},
		{"registration version", 1, 1, 0, 3, false},
		{"pending recreated", 1, 1, 0, 3, false},
		{"pending rewrite", 1, 1, 0, 3, false},
		{"pending lease", 1, 1, 0, 3, false},
		{"lease lost", 1, 0, 0, 3, false},
		{"other lease", 1, 0, 0, 3, false},
		{"ttl cluster", 1, 0, 0, 3, false},
		{"switched before revoke", 2, 1, 0, 1, false},
		{"txn unavailable", 1, 1, 0, 3, false},
		{"txn denied", 1, 1, 0, 3, false},
		{"txn timeout", 1, 1, 0, 3, false},
		{"txn lost reply", 1, 1, 0, 1, false},
		{"txn disconnect", 1, 1, 0, 1, false},
		{"txn cluster", 1, 1, 0, 1, false},
		{"txn revision", 1, 1, 0, 1, false},
		{"delete revision", 1, 1, 0, 1, false},
		{"short reply", 1, 1, 0, 1, false},
		{"short delete", 1, 1, 0, 1, false},
		{"revoke denied", 2, 1, 1, 1, false},
		{"revoke unavailable", 2, 1, 1, 1, false},
		{"revoke timeout", 2, 1, 1, 1, false},
		{"revoke disconnect", 2, 1, 1, 1, true},
		{"revoke lost reply", 2, 1, 1, 1, true},
		{"revoke cluster", 2, 1, 1, 1, true},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			t.Parallel()

			r, instance, s := liveRegistrar(t, tc.fault)
			require.NoError(t, r.Register(t.Context(), instance))
			require.Eventually(t, func() bool { return r.admission.Status().State == "ready" }, 3*time.Second, time.Millisecond)
			require.NoError(t, r.admission.Stop(t.Context()))

			// The final proof uses the registered bytes, not a fresh serialization.
			instance.Metadata["node"] = "changed"
			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			results := make(chan error, 8)

			for range cap(results) {
				go func() { results <- r.Deregister(ctx, instance) }()
			}

			for range cap(results) {
				select {
				case err := <-results:
					if tc.fault == "normal" || tc.fault == "omitted headers" {
						require.NoError(t, err)
					} else {
						require.ErrorIs(t, err, errRegistration)
						require.NotContains(t, err.Error(), "private")
					}
				case <-time.After(4 * time.Second):
					t.Fatal("deregistration did not finish")
				}
			}

			if tc.fault == "normal" {
				r.admission.fail(errControl)
				require.NoError(t, r.Deregister(ctx, instance))
				require.ErrorIs(t, r.admission.stopError(), errControl)
			}

			s.mu.Lock()
			defer s.mu.Unlock()

			require.Equal(t, 1, s.register)
			require.Equal(t, tc.txns, s.txns)
			require.Equal(t, tc.revokes, s.revokes)
			require.Equal(t, tc.ttl, s.ttl)
			require.Equal(t, tc.fault == "txn disconnect" || tc.fault == "revoke disconnect", s.disconnected)
			require.Equal(t, tc.released, s.released)
			require.Len(t, s.items, tc.keysLeft)

			pending := s.items["/pantheon-local/pending/account"]
			require.NotNil(t, pending)
			require.Equal(t, instance.ID, string(pending.Value))
		})
	}
}

func TestRegistrationUnknownNeverRetires(t *testing.T) {
	t.Parallel()

	for _, fault := range []string{"grant cluster", "register cluster", "put cluster", "put revision", "register occupied", "register lost reply"} {
		r, instance, s := liveRegistrar(t, fault)
		require.ErrorIs(t, r.Register(t.Context(), instance), errRegistration)
		require.ErrorIs(t, r.Register(t.Context(), instance), errRegistration)
		require.ErrorIs(t, r.Deregister(t.Context(), instance), errRegistration)
		s.mu.Lock()
		require.Zero(t, s.txns)
		require.Zero(t, s.revokes)

		switch fault {
		case "grant cluster":
			require.Zero(t, s.register)
		case "register occupied":
			require.Equal(t, 1, s.register)
			require.Empty(t, s.items)
		default:
			require.Equal(t, 1, s.register)
			require.Len(t, s.items, 3)
		}
		s.mu.Unlock()
	}
}

func TestRetirementEndpoint(t *testing.T) {
	t.Parallel()

	r, instance, s := liveRegistrar(t, "")
	endpoint := r.client.Endpoints()[0]
	client, err := registrationClient(&conf.Registry{Etcd: &conf.Etcd{Endpoints: []string{endpoint, endpoint}}})
	require.ErrorIs(t, err, errRegistration)
	require.Nil(t, client)

	require.NoError(t, r.Register(t.Context(), instance))
	require.Eventually(t, func() bool { return r.admission.Status().State == "ready" }, 3*time.Second, time.Millisecond)
	r.stop()
	r.endpoint = "different"
	require.ErrorIs(t, r.Deregister(t.Context(), instance), errRegistration)

	s.mu.Lock()
	defer s.mu.Unlock()

	require.Zero(t, s.ttl)
	require.Zero(t, s.txns)
	require.Zero(t, s.revokes)
	require.Len(t, s.items, 3)
}
