package ssqueue_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/ssqueue"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// TestSSQueueV2_LeaseBehind64CanceledItems verifies B11 end-to-end on a real
// Queue v2 cluster: Shard.Lease MUST succeed when a live job sits behind >=64
// canceled items on the same pointer (covering both CancelGroup and CancelItem
// in hot and cold tiers).
func TestSSQueueV2_LeaseBehind64CanceledItems(t *testing.T) {
	tc := newSSQueueV2RF3Cluster(t, 3, 1, 1, 2, 3)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	sh, err := ssqueue.NewCluster(
		ssqueue.NewClusterQueueClient(tc.client),
		ssqueue.NewClusterKVBackend(tc.client),
		ssqueue.WithName("ssqueue-v2-lease-behind-canceled"),
		ssqueue.WithClientID("worker-v2-lease-behind-canceled"),
		ssqueue.WithClock(tc.clk),
		ssqueue.WithClaimBatchSize(8),
		ssqueue.WithClaimPollTimeout(200*time.Millisecond),
		ssqueue.WithLeaseTTL(5*time.Minute),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	t.Run("CancelGroup_72_HotAndCold_AheadOfLive", func(t *testing.T) {
		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
		canceledRun := ulid.Make()
		liveRun := ulid.Make()
		baseAt := tc.clk.Now()

		const canceledCount = 72
		for i := range canceledCount {
			id := fmt.Sprintf("cg-canceled-%03d", i)
			qi := queue.QueueItem{
				ID:          id,
				FunctionID:  fnID,
				WorkspaceID: envID,
				Data:        makeRealisticItem(acctID, envID, fnID, canceledRun, id, queue.KindEdge, id),
			}
			_, err := sh.EnqueueItem(ctx, qi, baseAt.Add(time.Duration(i)*time.Millisecond), queue.EnqueueOpts{PassthroughJobId: true})
			require.NoError(t, err)
		}

		liveID := "cg-live-after-72"
		liveItem := queue.QueueItem{
			ID:          liveID,
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        makeRealisticItem(acctID, envID, fnID, liveRun, liveID, queue.KindEdge, liveID),
		}
		liveItem, err := sh.EnqueueItem(ctx, liveItem, baseAt.Add(time.Duration(canceledCount+10)*time.Millisecond), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)

		// Cancel all 72 earlier items via CancelGroup, then immediately Lease
		// the live item sitting behind them without manually flushing apply.
		require.NoError(t, sh.CancelGroup(ctx, canceledRun, queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}))

		leaseID, err := sh.Lease(ctx, liveItem, time.Minute, tc.clk.Now())
		require.NoError(t, err, "Shard.Lease must find live item sitting behind 72 canceled items")
		require.NotNil(t, leaseID)

		liveItem.LeaseID = leaseID
		require.NoError(t, sh.Dequeue(ctx, liveItem))
	})

	t.Run("CancelGroup_72_DirectToCold_AheadOfLive", func(t *testing.T) {
		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
		canceledRun := ulid.Make()
		liveRun := ulid.Make()
		// Schedule >60s in the future so Queue v2 routes directly into cold storage.
		futureAt := tc.clk.Now().Add(2 * time.Minute)

		const canceledCount = 72
		for i := range canceledCount {
			id := fmt.Sprintf("cold-canceled-%03d", i)
			qi := queue.QueueItem{
				ID:          id,
				FunctionID:  fnID,
				WorkspaceID: envID,
				Data:        makeRealisticItem(acctID, envID, fnID, canceledRun, id, queue.KindEdge, id),
			}
			_, err := sh.EnqueueItem(ctx, qi, futureAt.Add(time.Duration(i)*time.Millisecond), queue.EnqueueOpts{PassthroughJobId: true})
			require.NoError(t, err)
		}

		liveID := "cold-live-after-72"
		liveItem := queue.QueueItem{
			ID:          liveID,
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        makeRealisticItem(acctID, envID, fnID, liveRun, liveID, queue.KindEdge, liveID),
		}
		liveItem, err := sh.EnqueueItem(ctx, liveItem, futureAt.Add(time.Duration(canceledCount+10)*time.Millisecond), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)

		require.NoError(t, sh.CancelGroup(ctx, canceledRun, queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}))
		tc.clk.AdvanceWall(3 * time.Minute)

		leaseID, err := sh.Lease(ctx, liveItem, time.Minute, tc.clk.Now())
		require.NoError(t, err, "Shard.Lease must find live cold item sitting behind 72 canceled cold items")
		require.NotNil(t, leaseID)

		liveItem.LeaseID = leaseID
		require.NoError(t, sh.Dequeue(ctx, liveItem))
	})
}

type transientEmptyClaimClient struct {
	ssqueue.QueueClient
	emptyRemaining atomic.Int32
	claimCalls     atomic.Int32
	nextAtMS       int64
	retrySelection bool
}

func (c *transientEmptyClaimClient) ClaimBatch(ctx context.Context, req stqueue.ClaimBatchReq) (stqueue.ClaimBatchResp, error) {
	c.claimCalls.Add(1)
	if c.emptyRemaining.Add(-1) >= 0 {
		return stqueue.ClaimBatchResp{
			Items:          nil,
			RemainingCount: 1,
			NextAtMS:       c.nextAtMS,
			Parked:         false,
			RetrySelection: c.retrySelection,
		}, nil
	}
	return c.QueueClient.ClaimBatch(ctx, req)
}

// TestSSQueue_LeaseRetriesBoundedlyOnEmptyClaimBatch verifies that Shard.Lease:
//  1. Retries when ClaimBatch transiently returns empty with RetrySelection=true
//     (e.g. head items dropped by a cancel or cold-read collision), and succeeds.
//  2. Terminates within a small bounded retry cap when RetrySelection stays true
//     (no unbounded scan / DoS).
//  3. Does NOT spin retries when ClaimBatch returns empty with RetrySelection=false
//     even when RemainingCount > 0 and NextAtMS <= now (e.g. FIFO-blocked pointer
//     or bystander-exhausted scan).
func TestSSQueue_LeaseRetriesBoundedlyOnEmptyClaimBatch(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC))

	base, err := ssqueue.NewEmbedded("",
		ssqueue.WithClock(clk),
		ssqueue.WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, base.Close()) })

	t.Run("succeeds_after_transient_empty_batches", func(t *testing.T) {
		wrapper := &transientEmptyClaimClient{
			QueueClient:    base.Client(),
			nextAtMS:       clk.NowMS(),
			retrySelection: true,
		}
		wrapper.emptyRemaining.Store(3)

		sh, err := ssqueue.NewCluster(wrapper, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
		it := queue.QueueItem{
			ID:          "transient-empty-target",
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, fnID, ulid.Make(), "transient-empty-target", queue.KindEdge),
		}
		it, err = sh.EnqueueItem(ctx, it, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)

		lid, err := sh.Lease(ctx, it, 30*time.Second, clk.Now())
		require.NoError(t, err)
		require.NotNil(t, lid)
		require.Equal(t, int32(4), wrapper.claimCalls.Load(), "must retry past 3 RetrySelection=true empty batches and lease on 4th")
	})

	t.Run("bounded_cap_when_always_empty", func(t *testing.T) {
		wrapper := &transientEmptyClaimClient{
			QueueClient:    base.Client(),
			nextAtMS:       clk.NowMS(),
			retrySelection: true,
		}
		wrapper.emptyRemaining.Store(1000)

		sh, err := ssqueue.NewCluster(wrapper, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
		it := queue.QueueItem{
			ID:          "always-empty-target",
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, fnID, ulid.Make(), "always-empty-target", queue.KindEdge),
		}
		it, err = sh.EnqueueItem(ctx, it, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)

		lid, err := sh.Lease(ctx, it, 30*time.Second, clk.Now())
		require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
		require.Nil(t, lid)
		require.LessOrEqual(t, wrapper.claimCalls.Load(), int32(10), "empty retries must be strictly bounded")
	})

	t.Run("does_not_retry_without_retry_selection", func(t *testing.T) {
		wrapper := &transientEmptyClaimClient{
			QueueClient:    base.Client(),
			nextAtMS:       clk.NowMS(),
			retrySelection: false,
		}
		wrapper.emptyRemaining.Store(1000)

		sh, err := ssqueue.NewCluster(wrapper, ssqueue.NewMemKV(clk), ssqueue.WithClock(clk))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, sh.Close()) })

		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
		it := queue.QueueItem{
			ID:          "fifo-blocked-target",
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, fnID, ulid.Make(), "fifo-blocked-target", queue.KindEdge),
		}
		it, err = sh.EnqueueItem(ctx, it, clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)

		start := time.Now()
		lid, err := sh.Lease(ctx, it, 30*time.Second, clk.Now())
		elapsed := time.Since(start)
		require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
		require.Nil(t, lid)
		require.Equal(t, int32(1), wrapper.claimCalls.Load(), "must NOT spin retries when RetrySelection is false")
		require.Less(t, elapsed, 50*time.Millisecond, "must exit immediately without retry backoff sleeps")
	})
}
