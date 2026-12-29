package server

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	admin "github.com/go-pantheon/lares/app/account/internal/admin/service/v1"
	"github.com/go-pantheon/lares/app/account/internal/conf"
	account "github.com/go-pantheon/lares/app/account/internal/http/service/v1"
	"github.com/go-pantheon/lares/internal/admission"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeAccountEtcd struct {
	pb.UnimplementedKVServer
	pb.UnimplementedLeaseServer

	mu       sync.Mutex
	items    map[string]*mvccpb.KeyValue
	keys     []string
	revokes  int
	released bool
}

func newFakeAccountEtcd(t *testing.T) (string, *fakeAccountEtcd) {
	t.Helper()

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	s := &fakeAccountEtcd{items: make(map[string]*mvccpb.KeyValue)}
	g := grpc.NewServer()
	pb.RegisterKVServer(g, s)
	pb.RegisterLeaseServer(g, s)
	t.Cleanup(g.Stop)

	go func() { _ = g.Serve(ln) }()

	return ln.Addr().String(), s
}

func accountHeader(rev int64) *pb.ResponseHeader {
	return &pb.ResponseHeader{ClusterId: 91, Revision: rev}
}

func (s *fakeAccountEtcd) LeaseGrant(context.Context, *pb.LeaseGrantRequest) (*pb.LeaseGrantResponse, error) {
	return &pb.LeaseGrantResponse{Header: accountHeader(6), ID: 17, TTL: 15}, nil
}

func (s *fakeAccountEtcd) LeaseKeepAlive(stream pb.Lease_LeaseKeepAliveServer) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}

	return stream.Send(&pb.LeaseKeepAliveResponse{Header: accountHeader(7), ID: req.ID, TTL: 15})
}

func (s *fakeAccountEtcd) LeaseTimeToLive(_ context.Context, req *pb.LeaseTimeToLiveRequest) (*pb.LeaseTimeToLiveResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	resp := &pb.LeaseTimeToLiveResponse{Header: accountHeader(7), ID: req.ID, TTL: 14}
	if req.Keys {
		resp.Header.Revision = 8

		for key, item := range s.items {
			if item.Lease == req.ID {
				resp.Keys = append(resp.Keys, []byte(key))
			}
		}
	}

	return resp, nil
}

func (s *fakeAccountEtcd) LeaseRevoke(_ context.Context, _ *pb.LeaseRevokeRequest) (*pb.LeaseRevokeResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.revokes++
	s.released = true

	return &pb.LeaseRevokeResponse{Header: accountHeader(8)}, nil
}

func compareMatches(c *pb.Compare, item *mvccpb.KeyValue) bool {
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

func (s *fakeAccountEtcd) Txn(_ context.Context, req *pb.TxnRequest) (*pb.TxnResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(req.Success) == 0 {
		return nil, status.Error(codes.InvalidArgument, "empty txn")
	}

	if req.Success[0].GetRequestDeleteRange() != nil {
		for _, c := range req.Compare {
			if !compareMatches(c, s.items[string(c.Key)]) {
				return &pb.TxnResponse{Header: accountHeader(7)}, nil
			}
		}

		out := &pb.TxnResponse{Header: accountHeader(8), Succeeded: true}

		for _, op := range req.Success {
			key := string(op.GetRequestDeleteRange().Key)
			delete(s.items, key)

			ack := &pb.ResponseOp{
				Response: &pb.ResponseOp_ResponseDeleteRange{
					ResponseDeleteRange: &pb.DeleteRangeResponse{Header: &pb.ResponseHeader{Revision: 8}, Deleted: 1},
				},
			}
			out.Responses = append(out.Responses, ack)
		}

		return out, nil
	}

	out := &pb.TxnResponse{Header: accountHeader(7), Succeeded: true}

	if req.Success[0].GetRequestPut() != nil {
		for _, op := range req.Success {
			p := op.GetRequestPut()
			key := string(p.Key)
			s.keys = append(s.keys, key)
			s.items[key] = &mvccpb.KeyValue{
				Key: p.Key, Value: p.Value, Lease: p.Lease,
				Version: 1, CreateRevision: 7, ModRevision: 7,
			}

			ack := &pb.ResponseOp{
				Response: &pb.ResponseOp_ResponsePut{ResponsePut: &pb.PutResponse{Header: &pb.ResponseHeader{Revision: 7}}},
			}
			out.Responses = append(out.Responses, ack)
		}

		return out, nil
	}

	for _, op := range req.Success {
		var kvs []*mvccpb.KeyValue
		if row := s.items[string(op.GetRequestRange().Key)]; row != nil {
			kvs = []*mvccpb.KeyValue{row}
		}

		out.Responses = append(out.Responses, &pb.ResponseOp{
			Response: &pb.ResponseOp_ResponseRange{ResponseRange: &pb.RangeResponse{Kvs: kvs}},
		})
	}

	return out, nil
}

func TestAccountRetirementAndLossOfAuthority(t *testing.T) {
	t.Parallel()

	t.Run("clean retirement preserves pending and revokes lease", func(t *testing.T) {
		t.Parallel()

		endpoint, store := newFakeAccountEtcd(t)
		a := NewAdmission()
		inst := captureAccountInstance(t, a, "lares.account.interface")

		rr, cleanup, err := admission.NewRegistrar([]string{endpoint}, "", "", func(context.Context) bool { return true }, a.Admission)
		require.NoError(t, err)

		defer cleanup()

		require.NoError(t, rr.Register(t.Context(), inst))
		require.Eventually(t, func() bool { return a.Status().State == "ready" }, 3*time.Second, time.Millisecond)

		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		hs := NewHTTPServer(&conf.Label{Profile: "dev"}, &conf.Server{Http: &conf.Server_HTTP{}}, logger, account.NewAccountInterface(logger, nil), admin.NewAccountAdmin(logger, nil), a)

		rw := httptest.NewRecorder()
		hs.ServeHTTP(rw, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/accounts/v1/dev/ping", nil))
		require.Equal(t, http.StatusOK, rw.Code)

		require.NoError(t, rr.Deregister(t.Context(), inst))
		require.Equal(t, "drained", a.Status().State)

		store.mu.Lock()
		defer store.mu.Unlock()

		require.True(t, store.released)
		require.Equal(t, 1, store.revokes)
		require.Len(t, store.items, 1)
		require.Contains(t, store.items, "/pantheon-local/pending/account")
	})

	t.Run("slot loss permanently closes account admission and records SLI", func(t *testing.T) {
		t.Parallel()

		endpoint, store := newFakeAccountEtcd(t)
		reg := prometheus.NewRegistry()
		a := NewAdmission()
		a.sli = newSLIRecorder(reg)
		inst := captureAccountInstance(t, a, "lares.account.interface")

		rr, cleanup, err := admission.NewRegistrar([]string{endpoint}, "", "", func(context.Context) bool { return true }, a.Admission)
		require.NoError(t, err)

		defer cleanup()

		require.NoError(t, rr.Register(t.Context(), inst))
		require.Eventually(t, func() bool { return a.Status().State == "ready" }, 3*time.Second, time.Millisecond)

		// Steal the account slot out from under the running generation.
		store.mu.Lock()
		store.items["/pantheon-local/slots/account"].Value = []byte("other-generation")
		store.items["/pantheon-local/slots/account"].ModRevision++
		store.mu.Unlock()

		require.Eventually(t, func() bool { return a.Status().State == "failed" }, 3*time.Second, 10*time.Millisecond)

		// Refresh cannot resurrect; HTTP and gRPC reject and record account SLI admission_closed.
		a.Refresh(time.Now(), true)
		require.Equal(t, "failed", a.Status().State)

		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		hs := NewHTTPServer(&conf.Label{Profile: "dev"}, &conf.Server{Http: &conf.Server_HTTP{}}, logger, account.NewAccountInterface(logger, nil), admin.NewAccountAdmin(logger, nil), a)

		rw := httptest.NewRecorder()
		hs.ServeHTTP(rw, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/accounts/v1/dev/ping", nil))
		require.Equal(t, http.StatusServiceUnavailable, rw.Code)

		_, grpcErr := a.Unary(t.Context(), nil, &grpc.UnaryServerInfo{}, func(context.Context, any) (any, error) {
			t.Fatal("gRPC admitted after slot loss")
			return nil, nil
		})
		require.Equal(t, codes.Unavailable, status.Code(grpcErr))
		require.Equal(t, "account unavailable", status.Convert(grpcErr).Message())

		// Deregister must fail closed without revoking the lease or deleting stolen slot.
		require.Error(t, rr.Deregister(t.Context(), inst))

		store.mu.Lock()
		require.Zero(t, store.revokes)
		require.Equal(t, "other-generation", string(store.items["/pantheon-local/slots/account"].Value))
		store.mu.Unlock()

		fams := gatherMetricFamilies(t, reg)
		require.Equal(t, float64(2), counterSum(fams["pantheon_service_rejections_total"], map[string]string{
			"service": "account",
			"reason":  "admission_closed",
		}))
	})
}
