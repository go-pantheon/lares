package server

import (
	"context"

	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	etcdclient "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
)

func (r *registrar) sameEndpoint() bool {
	endpoints := r.client.Endpoints()
	return len(endpoints) == 1 && endpoints[0] == r.endpoint
}

func (r *registrar) ownsLease(ctx context.Context) bool {
	if r.cluster == 0 || r.lease == 0 || !r.sameEndpoint() {
		return false
	}

	ttl, err := r.client.TimeToLive(ctx, r.lease)

	return err == nil && ctx.Err() == nil && ttl != nil && ttl.ID == r.lease && ttl.TTL > 0 &&
		ttl.GetClusterId() == r.cluster && r.sameEndpoint()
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
		len(resp.Responses) != 2 {
		return false
	}

	for _, op := range resp.Responses {
		d := op.GetResponseDeleteRange()
		h := d.GetHeader()
		// etcd fills the cluster ID on the outer header only.
		if d.GetDeleted() != 1 || h.GetRevision() != rev || (h.GetClusterId() != 0 && h.GetClusterId() != r.cluster) {
			return false
		}
	}

	return true
}

func (r *registrar) release(ctx context.Context) bool {
	if !r.ownsLease(ctx) {
		return false
	}

	// End each attempt at gRPC completion, before the etcd interceptor can
	// replay a lost response. Keep the parent's cleanup budget independent.
	conn := r.client.ActiveConnection()
	remove, cancel := context.WithCancel(ctx)

	defer cancel()

	resp, err := pb.NewKVClient(conn).Txn(remove, r.retirementTxn(), grpc.OnFinish(func(error) { cancel() }))
	if err != nil || !r.deleted(resp) || !r.ownsLease(ctx) {
		return false
	}

	revoke, stop := context.WithCancel(ctx)
	defer stop()

	ack, err := pb.NewLeaseClient(conn).LeaseRevoke(revoke, &pb.LeaseRevokeRequest{ID: int64(r.lease)},
		grpc.OnFinish(func(error) { stop() }))

	return err == nil && ack.GetHeader().GetClusterId() == r.cluster && r.sameEndpoint() && ctx.Err() == nil
}
