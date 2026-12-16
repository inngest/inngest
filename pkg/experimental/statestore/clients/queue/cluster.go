// Package queueclient provides local and cluster clients for the queue.
package queueclient

import (
	"context"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storeerr"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// ClusterClient routes queue operations to the queue shards of a cluster.
type ClusterClient struct {
	c *cluster.Client
}

// NewCluster wraps the shared cluster client for use by queue callers.
// the caller closes the cluster client after all of its users finish.
func NewCluster(c *cluster.Client) *ClusterClient {
	return &ClusterClient{c: c}
}

func (q *ClusterClient) QueueShardIDs() []uint32 {
	if q.c == nil {
		return nil
	}
	return q.c.QueueShardIDs()
}

func (q *ClusterClient) QueuePrimaryNodeIDs() []string {
	if q.c == nil {
		return nil
	}
	return q.c.QueuePrimaryNodeIDs()
}

func (q *ClusterClient) RefreshQueuePrimaryNodeIDs(ctx context.Context) ([]string, error) {
	if q.c == nil {
		return nil, storeerr.ErrNilClusterClient
	}
	return q.c.RefreshQueuePrimaryNodeIDs(ctx)
}

func (q *ClusterClient) Enqueue(ctx context.Context, req stqueue.EnqueueReq) (stqueue.EnqueueResp, error) {
	if q.c == nil {
		return stqueue.EnqueueResp{}, storeerr.ErrNilClusterClient
	}
	return q.c.QueueEnqueue(ctx, req)
}

func (q *ClusterClient) ClaimWork(ctx context.Context, req ClaimWorkReq) (ClaimWorkResp, error) {
	if q.c == nil {
		return ClaimWorkResp{}, storeerr.ErrNilClusterClient
	}
	stResp, err := q.c.QueueClaimWork(ctx, req.ShardID, stqueue.ClaimWorkReq{
		OwnerID:     req.OwnerID,
		Seq:         req.Seq,
		ClientID:    req.ClientID,
		MaxItems:    req.MaxItems,
		LeaseTTLMS:  req.LeaseTTLMS,
		Provisional: req.Provisional,
		LookaheadMS: req.LookaheadMS,
		MaxWait:     req.Timeout,
		ShardID:     req.ShardID,
	})
	if err != nil {
		return ClaimWorkResp{}, err
	}
	return ClaimWorkResp{
		Pointer:        stResp.Pointer,
		Items:          stResp.Items,
		RemainingCount: stResp.RemainingCount,
		NextAtMS:       stResp.NextAtMS,
		Priority:       stResp.Priority,
	}, nil
}

func (q *ClusterClient) ClaimWorkNode(ctx context.Context, req ClaimWorkNodeReq) (ClaimWorkNodeResp, error) {
	if q.c == nil {
		return ClaimWorkNodeResp{}, storeerr.ErrNilClusterClient
	}
	stResp, err := q.c.QueueClaimWorkNode(ctx, req.NodeID, stqueue.ClaimWorkNodeReq{
		OwnerID:     req.OwnerID,
		Seq:         req.Seq,
		ClientID:    req.ClientID,
		MaxItems:    req.MaxItems,
		LeaseTTLMS:  req.LeaseTTLMS,
		Provisional: req.Provisional,
		LookaheadMS: req.LookaheadMS,
		MaxWait:     req.Timeout,
		ShardIDs:    req.ShardIDs,
	})
	if err != nil {
		return ClaimWorkNodeResp{}, err
	}
	return ClaimWorkNodeResp{
		ShardID: stResp.ShardID,
		ClaimWorkResp: ClaimWorkResp{
			Pointer:        stResp.Resp.Pointer,
			Items:          stResp.Resp.Items,
			RemainingCount: stResp.Resp.RemainingCount,
			NextAtMS:       stResp.Resp.NextAtMS,
			Priority:       stResp.Resp.Priority,
		},
		NextWakeMS:        stResp.NextWakeMS,
		PrimaryShardCount: stResp.PrimaryShardCount,
	}, nil
}

func (q *ClusterClient) ClaimBatch(ctx context.Context, req stqueue.ClaimBatchReq) (stqueue.ClaimBatchResp, error) {
	if q.c == nil {
		return stqueue.ClaimBatchResp{}, storeerr.ErrNilClusterClient
	}
	return q.c.QueueClaimBatch(ctx, req)
}

func (q *ClusterClient) ConfirmLease(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error) {
	if q.c == nil {
		return 0, storeerr.ErrNilClusterClient
	}
	return q.c.QueueConfirmLease(ctx, req)
}

func (q *ClusterClient) ConfirmLeaseBatch(ctx context.Context, req stqueue.ConfirmLeaseBatchReq) (stqueue.ConfirmLeaseBatchResp, error) {
	if q.c == nil {
		return stqueue.ConfirmLeaseBatchResp{}, storeerr.ErrNilClusterClient
	}
	return q.c.QueueConfirmLeaseBatch(ctx, req)
}

func (q *ClusterClient) ExtendLease(ctx context.Context, req stqueue.ExtendLeaseReq) (int64, error) {
	if q.c == nil {
		return 0, storeerr.ErrNilClusterClient
	}
	return q.c.QueueExtendLease(ctx, req)
}

func (q *ClusterClient) AckLease(ctx context.Context, req stqueue.AckLeaseReq) error {
	if q.c == nil {
		return storeerr.ErrNilClusterClient
	}
	return q.c.QueueAckLease(ctx, req)
}

func (q *ClusterClient) AckLeaseBatch(ctx context.Context, req stqueue.AckLeaseBatchReq) (stqueue.AckLeaseBatchResp, error) {
	if q.c == nil {
		return stqueue.AckLeaseBatchResp{}, storeerr.ErrNilClusterClient
	}
	return q.c.QueueAckLeaseBatch(ctx, req)
}

func (q *ClusterClient) CommitLease(ctx context.Context, req stqueue.CommitLeaseReq) ([]stqueue.EnqueueResp, error) {
	if q.c == nil {
		return nil, storeerr.ErrNilClusterClient
	}
	return q.c.QueueCommitLease(ctx, req)
}

func (q *ClusterClient) UnclaimAndPark(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
	if q.c == nil {
		return storeerr.ErrNilClusterClient
	}
	return q.c.QueueUnclaimAndPark(ctx, req)
}

func (q *ClusterClient) Requeue(ctx context.Context, req stqueue.RequeueReq) error {
	if q.c == nil {
		return storeerr.ErrNilClusterClient
	}
	return q.c.QueueRequeue(ctx, req)
}

func (q *ClusterClient) CancelItem(ctx context.Context, req stqueue.CancelItemReq) error {
	if q.c == nil {
		return storeerr.ErrNilClusterClient
	}
	return q.c.QueueCancelItem(ctx, req)
}

func (q *ClusterClient) CancelPointer(ctx context.Context, ptr stqueue.PointerKey) error {
	if q.c == nil {
		return storeerr.ErrNilClusterClient
	}
	return q.c.QueueCancelPointer(ctx, ptr)
}

func (q *ClusterClient) CancelGroup(ctx context.Context, req stqueue.CancelGroupReq) error {
	if q.c == nil {
		return storeerr.ErrNilClusterClient
	}
	return q.c.QueueCancelGroup(ctx, req)
}

func (q *ClusterClient) BulkCancel(ctx context.Context, req stqueue.BulkCancelReq) error {
	if q.c == nil {
		return storeerr.ErrNilClusterClient
	}
	return q.c.QueueBulkCancel(ctx, req)
}

func (q *ClusterClient) ParkBucket(ctx context.Context, req stqueue.ParkBucketReq) error {
	if q.c == nil {
		return storeerr.ErrNilClusterClient
	}
	return q.c.QueueParkBucket(ctx, req)
}

func (q *ClusterClient) WakeGroup(ctx context.Context, req stqueue.WakeGroupReq) error {
	if q.c == nil {
		return storeerr.ErrNilClusterClient
	}
	return q.c.QueueWakeGroup(ctx, req)
}

func (q *ClusterClient) Scavenge(ctx context.Context, req stqueue.ScavengeReq) (stqueue.ScavengeResp, error) {
	if q.c == nil {
		return stqueue.ScavengeResp{}, storeerr.ErrNilClusterClient
	}
	return q.c.QueueScavenge(ctx, req)
}

func (q *ClusterClient) ItemsByGroup(ctx context.Context, req stqueue.ItemsByGroupReq) (stqueue.ItemsByGroupResp, error) {
	if q.c == nil {
		return stqueue.ItemsByGroupResp{}, storeerr.ErrNilClusterClient
	}
	return q.c.QueueItemsByGroup(ctx, req)
}

func (q *ClusterClient) Stats(ctx context.Context) (stqueue.QueueStats, error) {
	if q.c == nil {
		return stqueue.QueueStats{}, storeerr.ErrNilClusterClient
	}
	return q.c.QueueStats(ctx)
}

func (q *ClusterClient) GroupSketches(ctx context.Context, groupScope [16]byte) (stqueue.GroupSketchesSnapshot, bool, error) {
	if q.c == nil {
		return stqueue.GroupSketchesSnapshot{}, false, storeerr.ErrNilClusterClient
	}
	return q.c.QueueGroupSketches(ctx, groupScope)
}

func (q *ClusterClient) TelemetrySnapshot(ctx context.Context, nowMS int64, opts stqueue.TopKOptions) (stqueue.TopKSnapshot, error) {
	if q.c == nil {
		return stqueue.TopKSnapshot{}, storeerr.ErrNilClusterClient
	}
	return q.c.QueueTelemetrySnapshot(ctx, nowMS, opts)
}

func (q *ClusterClient) ClientDeathStats(ctx context.Context) (stqueue.ClientDeathSnapshot, error) {
	if q.c == nil {
		return stqueue.ClientDeathSnapshot{}, storeerr.ErrNilClusterClient
	}
	return q.c.QueueClientDeathStats(ctx)
}

func (q *ClusterClient) InspectBucket(ctx context.Context, ptr stqueue.PointerKey) (stqueue.BucketInspection, bool, error) {
	if q.c == nil {
		return stqueue.BucketInspection{}, false, storeerr.ErrNilClusterClient
	}
	return q.c.QueueInspectBucket(ctx, ptr)
}

func (q *ClusterClient) InspectItem(ctx context.Context, req stqueue.InspectItemReq) (stqueue.ItemInspection, error) {
	if q.c == nil {
		return stqueue.ItemInspection{}, storeerr.ErrNilClusterClient
	}
	return q.c.QueueInspectItem(ctx, req)
}

func (q *ClusterClient) SetScopePriority(ctx context.Context, req stqueue.SetScopePriorityReq) error {
	if q.c == nil {
		return storeerr.ErrNilClusterClient
	}
	return q.c.QueueSetScopePriority(ctx, req)
}

func (q *ClusterClient) PauseScope(ctx context.Context, req stqueue.PauseScopeReq) error {
	if q.c == nil {
		return storeerr.ErrNilClusterClient
	}
	return q.c.QueuePauseScope(ctx, req)
}

func (q *ClusterClient) UnpauseScope(ctx context.Context, req stqueue.PauseScopeReq) error {
	if q.c == nil {
		return storeerr.ErrNilClusterClient
	}
	return q.c.QueueUnpauseScope(ctx, req)
}

func (q *ClusterClient) IsScopePaused(ctx context.Context, level uint8, scopeID [16]byte) (bool, error) {
	if q.c == nil {
		return false, storeerr.ErrNilClusterClient
	}
	return q.c.QueueIsScopePaused(ctx, level, scopeID)
}

func (q *ClusterClient) GetItem(ctx context.Context, req stqueue.GetItemReq) (stqueue.StoredItem, error) {
	if q.c == nil {
		return stqueue.StoredItem{}, storeerr.ErrNilClusterClient
	}
	return q.c.QueueGetItem(ctx, req)
}

func (q *ClusterClient) PeekPointer(ctx context.Context, req stqueue.PeekPointerReq) (stqueue.PeekPointerResp, error) {
	if q.c == nil {
		return stqueue.PeekPointerResp{}, storeerr.ErrNilClusterClient
	}
	return q.c.QueuePeekPointer(ctx, req)
}

func (q *ClusterClient) ScopeStats(ctx context.Context, scope stqueue.ScopePath, level uint8) (stqueue.ScopeStatsResp, error) {
	if q.c == nil {
		return stqueue.ScopeStatsResp{}, storeerr.ErrNilClusterClient
	}
	return q.c.QueueScopeStats(ctx, scope, level)
}

func (q *ClusterClient) ListPointers(ctx context.Context, scope stqueue.ScopePath, level uint8) ([]stqueue.PointerSummary, error) {
	if q.c == nil {
		return nil, storeerr.ErrNilClusterClient
	}
	return q.c.QueueListPointers(ctx, scope, level)
}

func (q *ClusterClient) ReadyPointers(ctx context.Context) ([]stqueue.ReadyEvent, error) {
	if q.c == nil {
		return nil, storeerr.ErrNilClusterClient
	}
	return q.c.QueueReadyPointers(ctx)
}

func (q *ClusterClient) MutateItemByID(ctx context.Context, req stqueue.MutateItemByIDReq) error {
	if q.c == nil {
		return storeerr.ErrNilClusterClient
	}
	return q.c.QueueMutateItemByID(ctx, req)
}

func (q *ClusterClient) GetSingleton(ctx context.Context, scopeL4, keyHash [16]byte) ([16]byte, bool, error) {
	if q.c == nil {
		return [16]byte{}, false, storeerr.ErrNilClusterClient
	}
	return q.c.QueueGetSingleton(ctx, scopeL4, keyHash)
}

func (q *ClusterClient) ReleaseSingleton(ctx context.Context, req stqueue.ReleaseSingletonReq) ([16]byte, bool, error) {
	if q.c == nil {
		return [16]byte{}, false, storeerr.ErrNilClusterClient
	}
	return q.c.QueueReleaseSingleton(ctx, req)
}

func (q *ClusterClient) InspectRun(ctx context.Context, scopeL4, groupID [16]byte) (stqueue.InspectRunResp, error) {
	if q.c == nil {
		return stqueue.InspectRunResp{}, storeerr.ErrNilClusterClient
	}
	return q.c.QueueInspectRun(ctx, scopeL4, groupID)
}

// Close leaves the shared cluster client open for its owner to close.
func (q *ClusterClient) Close() error { return nil }
