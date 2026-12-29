package admission

import (
	"context"
	"slices"

	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	etcdclient "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
)

func (r *registrar) sameTarget() bool {
	if r.client == nil || len(r.endpoints) == 0 {
		return false
	}

	return slices.Equal(r.client.Endpoints(), r.endpoints) &&
		(r.conn == nil || r.client.ActiveConnection() == r.conn)
}

func (r *registrar) ownsLease(ctx context.Context, requireEmpty bool) bool {
	if r.cluster == 0 || r.lease == 0 || !r.sameTarget() {
		return false
	}

	var opts []etcdclient.LeaseOption
	if requireEmpty {
		opts = append(opts, etcdclient.WithAttachedKeys())
	}

	ttl, err := r.client.TimeToLive(ctx, r.lease, opts...)

	return err == nil && ctx.Err() == nil && ttl != nil && ttl.ID == r.lease && ttl.TTL > 0 &&
		ttl.GetClusterId() == r.cluster && (!requireEmpty || len(ttl.Keys) == 0) && r.sameTarget()
}

// Subresponses can omit header fields, but cannot contradict the transaction.
func (r *registrar) consistent(h *pb.ResponseHeader, revision int64) bool {
	return (h.GetClusterId() == 0 || h.GetClusterId() == r.cluster) &&
		(h.GetRevision() == 0 || h.GetRevision() == revision)
}

func (r *registrar) retirementTxn() *pb.TxnRequest {
	tx := &pb.TxnRequest{}

	for _, item := range r.keys {
		key := item.key
		proof := []etcdclient.Cmp{
			etcdclient.Compare(etcdclient.Value(key), "=", item.value),
			etcdclient.Compare(etcdclient.Version(key), "=", 1),
			etcdclient.Compare(etcdclient.CreateRevision(key), "=", r.revision),
			etcdclient.Compare(etcdclient.ModRevision(key), "=", r.revision),
			etcdclient.Compare(etcdclient.LeaseValue(key), "=", item.lease),
		}

		for i := range proof {
			tx.Compare = append(tx.Compare, proof[i].GetCompare())
		}
	}

	// The unleased pending key is evidence for the controller, never a delete target.
	for _, item := range r.keys[:2] {
		tx.Success = append(tx.Success, &pb.RequestOp{Request: &pb.RequestOp_RequestDeleteRange{
			RequestDeleteRange: &pb.DeleteRangeRequest{Key: []byte(item.key)},
		}})
	}

	return tx
}

func (r *registrar) deleted(resp *pb.TxnResponse) bool {
	rev := resp.GetHeader().GetRevision()
	if !resp.GetSucceeded() || resp.GetHeader().GetClusterId() != r.cluster || rev <= r.revision ||
		len(resp.Responses) != 2 || !r.sameTarget() {
		return false
	}

	for _, op := range resp.Responses {
		d := op.GetResponseDeleteRange()
		if d.GetDeleted() != 1 || !r.consistent(d.GetHeader(), rev) {
			return false
		}
	}

	return true
}

func (r *registrar) release(ctx context.Context) bool {
	if !r.ownsLease(ctx, false) {
		return false
	}

	// End each attempt at gRPC completion, before the etcd interceptor can
	// replay a lost response. Keep the parent's cleanup budget independent.
	conn := r.conn
	if conn == nil {
		conn = r.client.ActiveConnection()
	}

	remove, cancel := context.WithCancel(ctx)

	defer cancel()

	resp, err := pb.NewKVClient(conn).Txn(remove, r.retirementTxn(), grpc.OnFinish(func(error) { cancel() }))
	// Revoke affects every attached key. Stop if the lease is no longer private.
	if err != nil || !r.deleted(resp) || !r.ownsLease(ctx, true) {
		return false
	}

	revoke, stop := context.WithCancel(ctx)
	defer stop()

	ack, err := pb.NewLeaseClient(conn).LeaseRevoke(revoke, &pb.LeaseRevokeRequest{ID: int64(r.lease)},
		grpc.OnFinish(func(error) { stop() }))

	return err == nil && ack.GetHeader().GetClusterId() == r.cluster && r.sameTarget() && ctx.Err() == nil
}
