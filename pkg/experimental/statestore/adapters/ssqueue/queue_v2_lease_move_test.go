package ssqueue_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/ssqueue"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/util"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// TestSSQueueV2LeaseSurvivesPartitionMove gives jobs to workers, moves their
// partition to another shard, and then completes the jobs with the lease IDs
// from before the move.
func TestSSQueueV2LeaseSurvivesPartitionMove(t *testing.T) {
	tc := newSSQueueV2RF3Cluster(t, 3, 1, 2, 2, 3)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	sh, err := ssqueue.NewCluster(
		ssqueue.NewClusterQueueClient(tc.client),
		ssqueue.NewClusterKVBackend(tc.client),
		ssqueue.WithName("ssqueue-v2-lease-move"),
		ssqueue.WithClientID("worker-v2-lease-move"),
		ssqueue.WithClock(tc.clk),
		ssqueue.WithClaimBatchSize(8),
		ssqueue.WithClaimPollTimeout(200*time.Millisecond),
		ssqueue.WithLeaseTTL(5*time.Minute),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sh.Close()) })

	tbl := tc.coord.Table()
	srcGroup, dstGroup := tbl.QueueShardIDs[0], tbl.QueueShardIDs[1]
	part := tbl.PartitionsForGroup(srcGroup)[0]
	health := cluster.NewControllerPartitionHealth(tc.ctrl)
	waitClusterCond(t, 10*time.Second, "both groups healthy", func() bool {
		cur := tc.coord.Table()
		return health.IsGroupHealthyTarget(cur, srcGroup) && health.IsGroupHealthyTarget(cur, dstGroup)
	})

	acctID, envID := uuid.New(), uuid.New()
	fnID := findUUIDForQueueShard(t, tbl, srcGroup, 0x3301)
	newItem := func(i int) queue.QueueItem {
		id := fmt.Sprintf("lease-move-%02d", i)
		return queue.QueueItem{
			ID:          id,
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        makeRealisticItem(acctID, envID, fnID, ulid.Make(), id, queue.KindEdge, id),
		}
	}

	// the scanner claims, confirms and dispatches these jobs.
	const scanned = 8
	for i := range scanned {
		_, err := sh.EnqueueItem(ctx, newItem(i), tc.clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)
	}
	var mu sync.Mutex
	var running []queue.QueueItem
	scanCtx, stopScan := context.WithCancel(ctx)
	defer stopScan()
	scanDone := make(chan error, 1)
	go func() {
		scanDone <- sh.Run(scanCtx, queue.QueueScannerRuntime{
			WorkerSemaphore: util.NewTrackingSemaphore(64),
			Dispatch: func(_ context.Context, item queue.ProcessItem) (queue.DispatchedItem, error) {
				mu.Lock()
				defer mu.Unlock()
				running = append(running, item.I)
				var none queue.DispatchedItem
				return none, nil
			},
		})
	}()
	waitClusterCond(t, 20*time.Second, "all jobs dispatched", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(running) == scanned
	})
	stopScan()
	require.NoError(t, <-scanDone)

	// this job is leased directly.
	direct := newItem(scanned)
	_, err = sh.EnqueueItem(ctx, direct, tc.clk.Now(), queue.EnqueueOpts{PassthroughJobId: true})
	require.NoError(t, err)
	direct.LeaseID, err = sh.Lease(ctx, direct, 5*time.Minute, tc.clk.Now())
	require.NoError(t, err)
	running = append(running, direct)

	orch := cluster.NewPartitionMoveOrchestrator(
		tc.coord,
		cluster.NewTransportPartitionMoveClient(tc.coord.Table, tc.clientTr),
		health,
		cluster.PartitionMoveConfig{
			SnapChunkBytes: 32 << 10,
			TailFetchBytes: 64 << 10,
		},
	)
	// the partition also returns to a group that still stores the reclaim of
	// its earlier copy.
	for _, target := range []uint32{dstGroup, srcGroup, dstGroup} {
		waitClusterCond(t, 20*time.Second, "move accepted", func() bool {
			row, _ := tc.coord.Table().Partition(part.PartitionID)
			_, err := tc.coord.Propose(ctx, cluster.Command{
				Type:                   cluster.CmdPartitionStartMigration,
				PartitionID:            part.PartitionID,
				ExpectedOwnershipEpoch: row.OwnershipEpoch,
				TargetGroupID:          target,
			})
			return err == nil
		})
		moved := false
		for step := 0; step < 200 && !moved; step++ {
			var stepErr error
			moved, stepErr = orch.StepPartitionMove(ctx, uint64(step+1), tc.coord.Table(), part.PartitionID)
			if stepErr != nil {
				time.Sleep(25 * time.Millisecond)
			}
		}
		require.True(t, moved)
	}

	for i := range running {
		loaded, err := sh.LoadQueueItem(ctx, running[i].ID)
		require.NoError(t, err)
		require.Equal(t, running[i].LeaseID, loaded.LeaseID, "a stored job must report the lease ID of its worker")
		running[i].LeaseID, err = sh.ExtendLease(ctx, running[i], *running[i].LeaseID, 10*time.Minute)
		require.NoError(t, err, "extend %s", running[i].ID)
	}

	requeued := running[0]
	require.NoError(t, sh.Requeue(ctx, requeued, tc.clk.Now().Add(time.Hour), queue.RequeueMatchItemLease()))
	var wg sync.WaitGroup
	errs := make([]error, len(running))
	for i := 1; i < len(running); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = sh.Dequeue(ctx, running[i], queue.DequeueMatchItemLease())
		}()
	}
	wg.Wait()
	for i := 1; i < len(running); i++ {
		require.NoError(t, errs[i], "ack %s", running[i].ID)
		_, err := sh.LoadQueueItem(ctx, running[i].ID)
		require.ErrorIs(t, err, queue.ErrQueueItemNotFound)
	}
	left, err := sh.LoadQueueItem(ctx, requeued.ID)
	require.NoError(t, err)
	require.Nil(t, left.LeaseID)
}
