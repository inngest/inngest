package ssqueue

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/kvstore"
	stqueue "github.com/inngest/inngest/pkg/statestore/queue"
)

var errNilClusterClient = errors.New("ssqueue: nil cluster client")

// clusterQueueClient adapts a replicated *cluster.Client to both QueueClient
// and ClusterQueueClient so ssqueue.NewCluster drives per-shard ClaimWork loops
// and routes all queue operations over PacificA TCP shards.
type clusterQueueClient struct {
	c *cluster.Client
}

var (
	_ QueueClient        = (*clusterQueueClient)(nil)
	_ ClusterQueueClient = (*clusterQueueClient)(nil)
)

// NewClusterQueueClient adapts a replicated *cluster.Client to ssqueue.QueueClient
// (and ssqueue.ClusterQueueClient). Close is a no-op because the caller owns the
// lifecycle of *cluster.Client (which is typically shared with NewClusterKVBackend).
func NewClusterQueueClient(c *cluster.Client) QueueClient {
	return &clusterQueueClient{c: c}
}

func (q *clusterQueueClient) QueueShardIDs() []uint32 {
	if q.c == nil {
		return nil
	}
	return q.c.QueueShardIDs()
}

func (q *clusterQueueClient) Enqueue(ctx context.Context, req EnqueueReq) (stqueue.EnqueueResp, error) {
	if q.c == nil {
		return stqueue.EnqueueResp{}, errNilClusterClient
	}
	return q.c.QueueEnqueue(ctx, req)
}

func (q *clusterQueueClient) ClaimWork(ctx context.Context, req ClaimWorkReq) (ClaimWorkResp, error) {
	if q.c == nil {
		return ClaimWorkResp{}, errNilClusterClient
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

func (q *clusterQueueClient) ClaimBatch(ctx context.Context, req stqueue.ClaimBatchReq) (stqueue.ClaimBatchResp, error) {
	if q.c == nil {
		return stqueue.ClaimBatchResp{}, errNilClusterClient
	}
	return q.c.QueueClaimBatch(ctx, req)
}

func (q *clusterQueueClient) ConfirmLease(ctx context.Context, req stqueue.ConfirmLeaseReq) (int64, error) {
	if q.c == nil {
		return 0, errNilClusterClient
	}
	return q.c.QueueConfirmLease(ctx, req)
}

func (q *clusterQueueClient) ExtendLease(ctx context.Context, req stqueue.ExtendLeaseReq) (int64, error) {
	if q.c == nil {
		return 0, errNilClusterClient
	}
	return q.c.QueueExtendLease(ctx, req)
}

func (q *clusterQueueClient) AckLease(ctx context.Context, req stqueue.AckLeaseReq) error {
	if q.c == nil {
		return errNilClusterClient
	}
	return q.c.QueueAckLease(ctx, req)
}

func (q *clusterQueueClient) CommitLease(ctx context.Context, req stqueue.CommitLeaseReq) ([]stqueue.EnqueueResp, error) {
	if q.c == nil {
		return nil, errNilClusterClient
	}
	return q.c.QueueCommitLease(ctx, req)
}

func (q *clusterQueueClient) UnclaimAndPark(ctx context.Context, req stqueue.UnclaimAndParkReq) error {
	if q.c == nil {
		return errNilClusterClient
	}
	return q.c.QueueUnclaimAndPark(ctx, req)
}

func (q *clusterQueueClient) Requeue(ctx context.Context, req stqueue.RequeueReq) error {
	if q.c == nil {
		return errNilClusterClient
	}
	return q.c.QueueRequeue(ctx, req)
}

func (q *clusterQueueClient) CancelItem(ctx context.Context, req stqueue.CancelItemReq) error {
	if q.c == nil {
		return errNilClusterClient
	}
	return q.c.QueueCancelItem(ctx, req)
}

func (q *clusterQueueClient) CancelPointer(ctx context.Context, ptr stqueue.PointerKey) error {
	if q.c == nil {
		return errNilClusterClient
	}
	return q.c.QueueCancelPointer(ctx, ptr)
}

func (q *clusterQueueClient) CancelGroup(ctx context.Context, req stqueue.CancelGroupReq) error {
	if q.c == nil {
		return errNilClusterClient
	}
	return q.c.QueueCancelGroup(ctx, req)
}

func (q *clusterQueueClient) BulkCancel(ctx context.Context, req stqueue.BulkCancelReq) error {
	if q.c == nil {
		return errNilClusterClient
	}
	return q.c.QueueBulkCancel(ctx, req)
}

func (q *clusterQueueClient) ParkBucket(ctx context.Context, req stqueue.ParkBucketReq) error {
	if q.c == nil {
		return errNilClusterClient
	}
	return q.c.QueueParkBucket(ctx, req)
}

func (q *clusterQueueClient) WakeGroup(ctx context.Context, req stqueue.WakeGroupReq) error {
	if q.c == nil {
		return errNilClusterClient
	}
	return q.c.QueueWakeGroup(ctx, req)
}

func (q *clusterQueueClient) Scavenge(ctx context.Context, req stqueue.ScavengeReq) (stqueue.ScavengeResp, error) {
	if q.c == nil {
		return stqueue.ScavengeResp{}, errNilClusterClient
	}
	return q.c.QueueScavenge(ctx, req)
}

func (q *clusterQueueClient) ItemsByGroup(ctx context.Context, req stqueue.ItemsByGroupReq) (stqueue.ItemsByGroupResp, error) {
	if q.c == nil {
		return stqueue.ItemsByGroupResp{}, errNilClusterClient
	}
	return q.c.QueueItemsByGroup(ctx, req)
}

func (q *clusterQueueClient) Stats(ctx context.Context) (stqueue.QueueStats, error) {
	if q.c == nil {
		return stqueue.QueueStats{}, errNilClusterClient
	}
	return q.c.QueueStats(ctx)
}

func (q *clusterQueueClient) GroupSketches(ctx context.Context, groupScope [16]byte) (stqueue.GroupSketchesSnapshot, bool, error) {
	if q.c == nil {
		return stqueue.GroupSketchesSnapshot{}, false, errNilClusterClient
	}
	return q.c.QueueGroupSketches(ctx, groupScope)
}

func (q *clusterQueueClient) TelemetrySnapshot(ctx context.Context, nowMS int64, opts stqueue.TopKOptions) (stqueue.TopKSnapshot, error) {
	if q.c == nil {
		return stqueue.TopKSnapshot{}, errNilClusterClient
	}
	return q.c.QueueTelemetrySnapshot(ctx, nowMS, opts)
}

func (q *clusterQueueClient) ClientDeathStats(ctx context.Context) (stqueue.ClientDeathSnapshot, error) {
	if q.c == nil {
		return stqueue.ClientDeathSnapshot{}, errNilClusterClient
	}
	return q.c.QueueClientDeathStats(ctx)
}

func (q *clusterQueueClient) InspectBucket(ctx context.Context, ptr stqueue.PointerKey) (stqueue.BucketInspection, bool, error) {
	if q.c == nil {
		return stqueue.BucketInspection{}, false, errNilClusterClient
	}
	return q.c.QueueInspectBucket(ctx, ptr)
}

func (q *clusterQueueClient) InspectItem(ctx context.Context, req stqueue.InspectItemReq) (stqueue.ItemInspection, error) {
	if q.c == nil {
		return stqueue.ItemInspection{}, errNilClusterClient
	}
	return q.c.QueueInspectItem(ctx, req)
}

func (q *clusterQueueClient) SetScopePriority(ctx context.Context, req stqueue.SetScopePriorityReq) error {
	if q.c == nil {
		return errNilClusterClient
	}
	return q.c.QueueSetScopePriority(ctx, req)
}

func (q *clusterQueueClient) PauseScope(ctx context.Context, req stqueue.PauseScopeReq) error {
	if q.c == nil {
		return errNilClusterClient
	}
	return q.c.QueuePauseScope(ctx, req)
}

func (q *clusterQueueClient) UnpauseScope(ctx context.Context, req stqueue.PauseScopeReq) error {
	if q.c == nil {
		return errNilClusterClient
	}
	return q.c.QueueUnpauseScope(ctx, req)
}

func (q *clusterQueueClient) IsScopePaused(ctx context.Context, level uint8, scopeID [16]byte) (bool, error) {
	if q.c == nil {
		return false, errNilClusterClient
	}
	return q.c.QueueIsScopePaused(ctx, level, scopeID)
}

func (q *clusterQueueClient) GetItem(ctx context.Context, req stqueue.GetItemReq) (stqueue.StoredItem, error) {
	if q.c == nil {
		return stqueue.StoredItem{}, errNilClusterClient
	}
	return q.c.QueueGetItem(ctx, req)
}

func (q *clusterQueueClient) PeekPointer(ctx context.Context, req stqueue.PeekPointerReq) (stqueue.PeekPointerResp, error) {
	if q.c == nil {
		return stqueue.PeekPointerResp{}, errNilClusterClient
	}
	return q.c.QueuePeekPointer(ctx, req)
}

func (q *clusterQueueClient) ScopeStats(ctx context.Context, scope stqueue.ScopePath, level uint8) (stqueue.ScopeStatsResp, error) {
	if q.c == nil {
		return stqueue.ScopeStatsResp{}, errNilClusterClient
	}
	return q.c.QueueScopeStats(ctx, scope, level)
}

func (q *clusterQueueClient) ListPointers(ctx context.Context, scope stqueue.ScopePath, level uint8) ([]stqueue.PointerSummary, error) {
	if q.c == nil {
		return nil, errNilClusterClient
	}
	return q.c.QueueListPointers(ctx, scope, level)
}

func (q *clusterQueueClient) ReadyPointers(ctx context.Context) ([]stqueue.ReadyEvent, error) {
	if q.c == nil {
		return nil, errNilClusterClient
	}
	return q.c.QueueReadyPointers(ctx)
}

func (q *clusterQueueClient) MutateItemByID(ctx context.Context, req stqueue.MutateItemByIDReq) error {
	if q.c == nil {
		return errNilClusterClient
	}
	return q.c.QueueMutateItemByID(ctx, req)
}

// Close is a no-op; the caller owns the underlying *cluster.Client lifecycle.
func (q *clusterQueueClient) Close() error { return nil }

// -----------------------------------------------------------------------------
// ClusterKVBackend: adapter from replicated *cluster.Client KV RPCs to KVBackend.
// -----------------------------------------------------------------------------

type clusterKVBackend struct {
	c *cluster.Client
}

var (
	_ KVBackend     = (*clusterKVBackend)(nil)
	_ KVListBackend = (*clusterKVBackend)(nil)
)

// NewClusterKVBackend adapts a replicated *cluster.Client to ssqueue.KVBackend.
// It uses the same kvStoreKey key encoding and CAS / error semantics as
// NewKVStoreBackend. Close is a no-op because the caller owns *cluster.Client.
func NewClusterKVBackend(c *cluster.Client) KVBackend {
	return &clusterKVBackend{c: c}
}

func (k *clusterKVBackend) Get(ctx context.Context, key string) (KVEntry, bool, error) {
	if k.c == nil {
		return KVEntry{}, false, fmt.Errorf("%w", errNilClusterClient)
	}
	meta, val, err := k.c.KVGet(ctx, kvStoreKey(key))
	if err != nil {
		if errors.Is(err, kvstore.ErrNotFound) {
			return KVEntry{}, false, nil
		}
		return KVEntry{}, false, err
	}
	return KVEntry{
		Value:       val,
		Version:     meta.Version,
		ExpiresAtMS: meta.ExpiresAtMS,
	}, true, nil
}

func (k *clusterKVBackend) Put(ctx context.Context, key string, value []byte, ttl time.Duration, expectedVersion int64) (uint64, error) {
	if k.c == nil {
		return 0, fmt.Errorf("%w", errNilClusterClient)
	}
	req := kvstore.SetReq{
		Key:   kvStoreKey(key),
		Value: value,
		TTL:   ttl,
	}
	if expectedVersion >= 0 {
		ev := uint64(expectedVersion)
		req.Expected = &ev
	}
	meta, err := k.c.KVSet(ctx, req)
	if err != nil {
		if errors.Is(err, kvstore.ErrConflict) {
			return 0, ErrKVConflict
		}
		return 0, err
	}
	return meta.Version, nil
}

func (k *clusterKVBackend) Delete(ctx context.Context, key string, expectedVersion int64) error {
	if k.c == nil {
		return fmt.Errorf("%w", errNilClusterClient)
	}
	req := kvstore.DeleteReq{Key: kvStoreKey(key)}
	if expectedVersion >= 0 {
		ev := uint64(expectedVersion)
		req.Expected = &ev
	}
	err := k.c.KVDelete(ctx, req)
	if errors.Is(err, kvstore.ErrConflict) {
		return ErrKVConflict
	}
	return err
}

func (k *clusterKVBackend) ListPush(ctx context.Context, listKey string, entry []byte) error {
	if k.c == nil {
		return fmt.Errorf("%w", errNilClusterClient)
	}
	_, err := k.c.KVListPush(ctx, kvstore.PushReq{
		Key: kvStoreListKey(listKey),
		Item: kvstore.Item{
			ID:    kvStoreListItemID(entry),
			Value: entry,
		},
	})
	return err
}

func (k *clusterKVBackend) ListPeek(ctx context.Context, listKey string, limit int) ([][]byte, error) {
	if k.c == nil {
		return nil, fmt.Errorf("%w", errNilClusterClient)
	}
	items, err := k.c.KVListPeek(ctx, kvStoreListKey(listKey), limit, kvstore.NoMaxSeq)
	if err != nil {
		return nil, err
	}
	out := make([][]byte, len(items))
	for i := range items {
		out[i] = items[i].Value
	}
	return out, nil
}

func (k *clusterKVBackend) ListRemove(ctx context.Context, listKey string, entry []byte) error {
	if k.c == nil {
		return fmt.Errorf("%w", errNilClusterClient)
	}
	return k.c.KVListRemove(ctx, kvstore.RemoveReq{
		Key: kvStoreListKey(listKey),
		IDs: []string{kvStoreListItemID(entry)},
	})
}

// Close is a no-op; the caller owns the underlying *cluster.Client lifecycle.
func (k *clusterKVBackend) Close() error { return nil }
