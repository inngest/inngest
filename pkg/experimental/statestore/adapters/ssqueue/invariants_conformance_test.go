package ssqueue

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/execution/state"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/inngest"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func invMakeItem(acctID, envID, fnID uuid.UUID, runID ulid.ULID, jobID string, kind string) queue.Item {
	id := jobID
	maxAtts := 3
	return queue.Item{
		JobID:       &id,
		WorkspaceID: envID,
		Kind:        kind,
		MaxAttempts: &maxAtts,
		Identifier: state.Identifier{
			AccountID:   acctID,
			WorkspaceID: envID,
			AppID:       envID,
			WorkflowID:  fnID,
			RunID:       runID,
		},
		Payload: queue.PayloadEdge{
			Edge: inngest.Edge{Incoming: "step-a", Outgoing: "step-b"},
		},
	}
}

// TestInvariant_NoDroppedWork_NonReadyPointersSurviveRestart checks
// InvAllLiveWorkDiscoverable.  after a checkpoint, close and reopen, Peek,
// ItemsByPartition, PartitionPeek and AccountPeek still return all live work on
// L0-future, parked, paused and sequential-busy pointers.
func TestInvariant_NoDroppedWork_NonReadyPointersSurviveRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	baseTime := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)

	acctID, envID := uuid.New(), uuid.New()
	fnFuture := uuid.New()
	fnParked := uuid.New()
	fnPaused := uuid.New()
	fnSeq := uuid.New()

	seqOpt := WithFIFOFunc(func(qi queue.QueueItem) bool {
		return qi.FunctionID == fnSeq
	})

	shard, err := NewEmbedded(dir, WithClock(clk), seqOpt, WithMaintenanceInterval(time.Hour))
	require.NoError(t, err)

	mkQI := func(fnID uuid.UUID, jobID string, at time.Time) queue.QueueItem {
		runID := ulid.Make()
		it := invMakeItem(acctID, envID, fnID, runID, jobID, queue.KindStart)
		return queue.QueueItem{
			ID:          jobID,
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        it,
			AtMS:        at.UnixMilli(),
			WallTimeMS:  at.UnixMilli(),
		}
	}

	// 1. L0-future item (AtMS = now + 5m > L0ImmediateHorizonMS = 10s).
	futureAt := baseTime.Add(5 * time.Minute)
	qiFuture, err := shard.EnqueueItem(ctx, mkQI(fnFuture, "nonready-future-1", futureAt), futureAt, queue.EnqueueOpts{})
	require.NoError(t, err)

	// 2. Parked pointer (enqueued due, then explicitly parked via ParkBucket).
	qiParked, err := shard.EnqueueItem(ctx, mkQI(fnParked, "nonready-parked-1", baseTime), baseTime, queue.EnqueueOpts{})
	require.NoError(t, err)
	parkedPtr, _ := shard.pointerKeyForItem(ctx, qiParked)
	require.NoError(t, shard.Client().ParkBucket(ctx, stqueue.ParkBucketReq{
		Pointer: parkedPtr,
		TTLMS:   int64((2 * time.Minute).Milliseconds()),
	}))
	stBefore, err := shard.Client().Stats(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1), stBefore.ParkedPointerCount, "fnParked pointer must be parked before checkpoint")

	// 3. Paused scope (enqueued due, then L4 scope paused).
	qiPaused, err := shard.EnqueueItem(ctx, mkQI(fnPaused, "nonready-paused-1", baseTime), baseTime, queue.EnqueueOpts{})
	require.NoError(t, err)
	require.NoError(t, shard.PauseScope(ctx, stqueue.PauseScopeReq{
		Level:   stqueue.ScopeLevelL4,
		ScopeID: fnPaused,
	}))

	// 4. Sequential-busy pointer (2 due items; lease item 1 so item 2 is queued
	// behind an active sequential lease -> pointer not ready).
	qiSeq1, err := shard.EnqueueItem(ctx, mkQI(fnSeq, "nonready-seq-1", baseTime), baseTime, queue.EnqueueOpts{})
	require.NoError(t, err)
	qiSeq2, err := shard.EnqueueItem(ctx, mkQI(fnSeq, "nonready-seq-2", baseTime.Add(time.Millisecond)), baseTime.Add(time.Millisecond), queue.EnqueueOpts{})
	require.NoError(t, err)
	leaseID, err := shard.Lease(ctx, qiSeq1, 30*time.Second, baseTime)
	require.NoError(t, err)
	require.NotNil(t, leaseID)

	// Confirm 0 due ready pointers remain before checkpoint + restart (fnParked,
	// fnPaused, and fnSeq are excluded; fnFuture is only due in +5m).
	readyBefore, err := shard.Client().ReadyPointers(ctx)
	require.NoError(t, err)
	for _, ev := range readyBefore {
		require.Greater(t, ev.MinAtMS, baseTime.UnixMilli(), "no pointer should be due before checkpoint (got %+v)", ev)
		require.Equal(t, [16]byte(fnFuture), ev.Pointer.Scope.L4, "only fnFuture may appear as future-scheduled")
	}

	// Checkpoint, close, and reopen from disk so in-memory liveByID starts empty.
	_, err = shard.FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	require.NoError(t, shard.Close())

	shard2, err := NewEmbedded(dir, WithClock(clk), seqOpt, WithMaintenanceInterval(time.Hour))
	require.NoError(t, err)
	defer func() { _ = shard2.Close() }()

	until := baseTime.Add(10 * time.Minute)

	cases := []struct {
		name     string
		fnID     uuid.UUID
		wantItem queue.QueueItem
	}{
		{name: "l0_future", fnID: fnFuture, wantItem: qiFuture},
		{name: "parked", fnID: fnParked, wantItem: qiParked},
		{name: "paused", fnID: fnPaused, wantItem: qiPaused},
		{name: "sequential_busy", fnID: fnSeq, wantItem: qiSeq2},
	}

	// Verify Peek and ItemsByPartition discover 100% of non-ready live items.
	for _, tc := range cases {
		t.Run("peek_and_iter_"+tc.name, func(t *testing.T) {
			part := queue.ItemPartition(ctx, tc.wantItem)
			peeked, err := shard2.Peek(ctx, &part, until, 100)
			require.NoError(t, err)
			foundPeek := false
			for _, it := range peeked {
				if it.ID == tc.wantItem.ID {
					foundPeek = true
					break
				}
			}
			if !foundPeek {
				t.Errorf("InvAllLiveWorkDiscoverable violated: Peek(%s) dropped/hid live item %q after restart (got %d items)",
					tc.name, tc.wantItem.ID, len(peeked))
			}

			scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: tc.fnID}
			seq, err := shard2.ItemsByPartition(ctx, scope, tc.fnID.String(), time.Time{}, until)
			require.NoError(t, err)
			foundIter := false
			iterCount := 0
			for it := range seq {
				iterCount++
				if it.ID == tc.wantItem.ID {
					foundIter = true
				}
			}
			if !foundIter {
				t.Errorf("InvAllLiveWorkDiscoverable violated: ItemsByPartition(%s) dropped/hid live item %q after restart (got %d items)",
					tc.name, tc.wantItem.ID, iterCount)
			}
		})
	}

	// Verify PartitionPeek discovers ALL 4 non-ready partitions.
	t.Run("partition_peek_all_nonready", func(t *testing.T) {
		parts, err := shard2.PartitionPeek(ctx, false, until, 100)
		require.NoError(t, err)
		gotIDs := make(map[string]bool, len(parts))
		for _, p := range parts {
			gotIDs[p.Queue()] = true
		}
		for _, tc := range cases {
			if !gotIDs[tc.fnID.String()] {
				t.Errorf("InvAllLiveWorkDiscoverable violated: PartitionPeek hid non-ready partition %s (%s) after restart (got %d partitions)",
					tc.name, tc.fnID, len(parts))
			}
		}
	})

	// Verify AccountPeek discovers the account even when ALL its pointers are non-ready.
	t.Run("account_peek_all_nonready", func(t *testing.T) {
		accts, err := shard2.AccountPeek(ctx, false, until, queue.AccountPeekMax)
		require.NoError(t, err)
		foundAcct := false
		for _, a := range accts {
			if a == acctID {
				foundAcct = true
				break
			}
		}
		if !foundAcct {
			t.Errorf("InvAllLiveWorkDiscoverable violated: AccountPeek hid account %s with 4 live non-ready pointers after restart (got %d accounts)",
				acctID, len(accts))
		}
	})
}

// TestInvariant_UnleasedDeleteIdempotencySurvivesRestart checks
// InvIdempotencySurvivesCrash.  after an unleased DequeueByJobID with the
// default 30m TTL and a checkpoint, close and reopen, a second enqueue of the
// same job ID within the TTL fails with queue.ErrQueueItemExists.  a delete of
// a job ID that does not exist does not block a later enqueue of that ID.
func TestInvariant_UnleasedDeleteIdempotencySurvivesRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	baseTime := time.Date(2026, 12, 5, 11, 0, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()

	mkQI := func(jobID string) queue.QueueItem {
		runID := ulid.Make()
		it := invMakeItem(acctID, envID, fnID, runID, jobID, queue.KindStart)
		return queue.QueueItem{
			ID:          jobID,
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        it,
			AtMS:        baseTime.UnixMilli(),
			WallTimeMS:  baseTime.UnixMilli(),
		}
	}

	t.Run("unleased_dequeue_by_job_id_survives_restart", func(t *testing.T) {
		shard, err := NewEmbedded(dir, WithClock(clk))
		require.NoError(t, err)

		qi, err := shard.EnqueueItem(ctx, mkQI("unleased-idem-1"), baseTime, queue.EnqueueOpts{})
		require.NoError(t, err)

		// Unleased delete via DequeueByJobID (default 30m idempotency TTL).
		require.NoError(t, shard.DequeueByJobID(ctx, qi.ID))

		// Checkpoint, close, and reopen from disk.
		_, err = shard.FlushAndCheckpoint(ctx)
		require.NoError(t, err)
		require.NoError(t, shard.Close())

		shard2, err := NewEmbedded(dir, WithClock(clk))
		require.NoError(t, err)
		defer func() { _ = shard2.Close() }()

		// Advance 5 minutes (still well within 30m default TTL).
		clk.Advance(5 * time.Minute)
		_, reErr := shard2.EnqueueItem(ctx, mkQI("unleased-idem-1"), clk.Now(), queue.EnqueueOpts{})
		if !errors.Is(reErr, queue.ErrQueueItemExists) {
			t.Fatalf("InvIdempotencySurvivesCrash violated: duplicate re-enqueue after unleased DequeueByJobID + restart succeeded (err=%v, want queue.ErrQueueItemExists)!", reErr)
		}
	})

	t.Run("deleting_nonexistent_id_does_not_poison_idempotency", func(t *testing.T) {
		shard, err := NewEmbedded("", WithClock(clk))
		require.NoError(t, err)
		defer func() { _ = shard.Close() }()

		// Dequeue an item ID that was NEVER enqueued (unleased).
		ghost := mkQI("never-enqueued-id")
		ghost.SetID(ctx, "never-enqueued-id")
		_ = shard.Dequeue(ctx, ghost)

		// Enqueuing that ID for the first time MUST succeed (NOT poisoned!).
		_, err = shard.EnqueueItem(ctx, mkQI("never-enqueued-id"), clk.Now(), queue.EnqueueOpts{})
		if err != nil {
			t.Fatalf("InvIdempotencySurvivesCrash violated: deleting nonexistent ID poisoned idempotency and blocked first real EnqueueItem (err=%v)!", err)
		}
	})
}

// TestInvariant_ProvisionalLeaseNeverLeaksOnScavengeOrDelete checks
// InvProvisionalLeaseConservation.  when MutateItemByID(Delete) or Scavenge
// removes a provisional lease, the provisional lease count in provByPtr goes
// down.  if the count leaks, ClaimWork on the same pointer stops for the 5s
// provisional TTL and does not claim the remaining ready work within 200ms.
func TestInvariant_ProvisionalLeaseNeverLeaksOnScavengeOrDelete(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	setupPointerWith3Items := func(t *testing.T, clk *sim.SimClock) (*Shard, stqueue.PointerKey, []stqueue.EnqueueResp) {
		t.Helper()
		shard, err := NewEmbedded("",
			WithClock(clk),
			WithMaintenanceInterval(time.Hour),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = shard.Close() })

		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
		ptr := stqueue.PointerKey{
			Scope: stqueue.ScopePath{L1: acctID, L2: envID, L4: fnID},
		}
		var resps []stqueue.EnqueueResp
		for i := 0; i < 3; i++ {
			r, err := shard.Client().Enqueue(ctx, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("prov-item-" + ulid.Make().String()),
				GroupID: ulid.Make(),
				AtMS:    clk.NowMS() + int64(i),
				Payload: []byte("payload"),
			})
			require.NoError(t, err)
			resps = append(resps, r)
		}
		return shard, ptr, resps
	}

	t.Run("leak_on_mutate_delete", func(t *testing.T) {
		clk := sim.NewSimClock(baseTime)
		shard, ptr, _ := setupPointerWith3Items(t, clk)
		cli := shard.Client()

		c1, err := cli.ClaimWork(ctx, ClaimWorkReq{
			MaxItems:    1,
			Provisional: true,
			LeaseTTLMS:  5000,
			ClientID:    "w1",
			Timeout:     200 * time.Millisecond,
		})
		require.NoError(t, err)
		require.Len(t, c1.Items, 1)

		require.NoError(t, cli.MutateItemByID(ctx, stqueue.MutateItemByIDReq{
			ItemIDHash: c1.Items[0].ItemIDHash,
			Delete:     true,
		}))
		clk.Advance(6 * time.Second)

		c2, err := cli.ClaimWork(ctx, ClaimWorkReq{
			MaxItems:    1,
			Provisional: true,
			LeaseTTLMS:  5000,
			ClientID:    "w1",
			Timeout:     200 * time.Millisecond,
		})
		require.NoError(t, err)
		require.Len(t, c2.Items, 1)
		_, err = cli.ConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash: c2.Items[0].ItemIDHash,
			LeaseToken: c2.Items[0].LeaseToken,
			LeaseTTLMS: 30_000,
			ClientID:   "w1",
		})
		require.NoError(t, err)

		c3, err := cli.ClaimWork(ctx, ClaimWorkReq{
			MaxItems:   1,
			LeaseTTLMS: 30_000,
			ClientID:   "w1",
			Timeout:    200 * time.Millisecond,
		})
		require.NoError(t, err)
		if len(c3.Items) != 1 {
			t.Fatalf("InvProvisionalLeaseConservation violated (MutateDelete leak): pointer %+v frozen after ConfirmLease; ClaimWork returned %d items (want 1)",
				ptr, len(c3.Items))
		}
	})

	t.Run("leak_on_scavenge", func(t *testing.T) {
		clk := sim.NewSimClock(baseTime)
		shard, ptr, _ := setupPointerWith3Items(t, clk)
		cli := shard.Client()

		c1, err := cli.ClaimWork(ctx, ClaimWorkReq{
			MaxItems:    1,
			Provisional: true,
			LeaseTTLMS:  1000,
			ClientID:    "w1",
			Timeout:     200 * time.Millisecond,
		})
		require.NoError(t, err)
		require.Len(t, c1.Items, 1)

		clk.Advance(2 * time.Second)
		scav, err := cli.Scavenge(ctx, stqueue.ScavengeReq{MaxItems: 10})
		require.NoError(t, err)
		require.Equal(t, 1, scav.ProvisionalRequeued)

		c2, err := cli.ClaimWork(ctx, ClaimWorkReq{
			MaxItems:    1,
			Provisional: true,
			LeaseTTLMS:  5000,
			ClientID:    "w1",
			Timeout:     200 * time.Millisecond,
		})
		require.NoError(t, err)
		require.Len(t, c2.Items, 1)
		_, err = cli.ConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash: c2.Items[0].ItemIDHash,
			LeaseToken: c2.Items[0].LeaseToken,
			LeaseTTLMS: 30_000,
			ClientID:   "w1",
		})
		require.NoError(t, err)

		c3, err := cli.ClaimWork(ctx, ClaimWorkReq{
			MaxItems:   1,
			LeaseTTLMS: 30_000,
			ClientID:   "w1",
			Timeout:    200 * time.Millisecond,
		})
		require.NoError(t, err)
		if len(c3.Items) != 1 {
			t.Fatalf("InvProvisionalLeaseConservation violated (Scavenge leak): pointer %+v frozen after ConfirmLease; ClaimWork returned %d items (want 1)",
				ptr, len(c3.Items))
		}
	})
}

// hubSelectCount returns how many times ReadyHub.SelectNext returned a
// pointer.  ClaimWork sends one ClaimBatch for each of those passes, so the
// count is the number of ClaimBatch calls on the pointer.
func hubSelectCount(h *queueengine.ReadyHub) uint64 {
	return h.SelectSeq()
}

// TestInvariant_ClaimWorkNeverSpinsOnUnclaimablePointer checks InvDispatchNoSpin
// in QueueSemantics.tla.  a stale readyHub entry for a pointer that ClaimBatch
// cannot claim from gets at most one ClaimBatch per transient wait.  the sim
// clock does not move during a ClaimWork call, so a transient wait ends only
// when the test advances the clock past it.
func TestInvariant_ClaimWorkNeverSpinsOnUnclaimablePointer(t *testing.T) {
	baseTime := time.Date(2026, 12, 5, 13, 0, 0, 0, time.UTC)

	// claimPasses runs one ClaimWork call and returns the number of ClaimBatch
	// calls it made.  the 250 ms context stops a call that never returns.
	claimPasses := func(t *testing.T, cli QueueClient, lb *LocalBackend, clientID string) uint64 {
		t.Helper()
		callCtx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		before := hubSelectCount(lb.ReadyHub())
		resp, err := cli.ClaimWork(callCtx, ClaimWorkReq{
			MaxItems:   1,
			LeaseTTLMS: 5000,
			ClientID:   clientID,
			Timeout:    50 * time.Millisecond,
		})
		require.NoError(t, err)
		require.Empty(t, resp.Items)
		return hubSelectCount(lb.ReadyHub()) - before
	}

	t.Run("l0_only_pointer_in_ready_hub", func(t *testing.T) {
		clk := sim.NewSimClock(baseTime)
		shard, err := NewEmbedded("",
			WithClock(clk),
			WithMaintenanceInterval(time.Hour),
		)
		require.NoError(t, err)
		defer func() { _ = shard.Close() }()

		cli := shard.Client()
		lb := shard.LocalBackend()
		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
		ptr := stqueue.PointerKey{
			Scope: stqueue.ScopePath{L1: acctID, L2: envID, L4: fnID},
		}

		// the item is 5 minutes in the future, so it stays in L0.  the
		// OnPointerReady call puts a stale entry in readyHub, as an out-of-order
		// ready event does.
		_, err = cli.Enqueue(context.Background(), stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("spin-l0-item-1"),
			GroupID: ulid.Make(),
			AtMS:    baseTime.Add(5 * time.Minute).UnixMilli(),
			Payload: []byte("p"),
		})
		require.NoError(t, err)
		lb.ReadyHub().OnPointerReady(ptr, baseTime.UnixMilli(), 1)

		// the first call evicts the stale entry.  later calls find no entry.
		require.Equal(t, uint64(1), claimPasses(t, cli, lb, "w1"),
			"InvDispatchNoSpin violated: ClaimWork did not evict the L0-only pointer after one empty ClaimBatch")
		for period := 0; period < 3; period++ {
			clk.Advance(20 * time.Millisecond)
			require.Equal(t, uint64(0), claimPasses(t, cli, lb, "w1"),
				"InvDispatchNoSpin violated: ClaimWork selected the evicted L0-only pointer again (period %d)", period)
		}
	})

	t.Run("sequential_pointer_busy_with_second_due_item", func(t *testing.T) {
		clk := sim.NewSimClock(baseTime)
		shard, err := NewEmbedded("",
			WithClock(clk),
			WithMaintenanceInterval(time.Hour),
		)
		require.NoError(t, err)
		defer func() { _ = shard.Close() }()

		cli := shard.Client()
		lb := shard.LocalBackend()
		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
		ptr := stqueue.PointerKey{
			Scope: stqueue.ScopePath{L1: acctID, L2: envID, L4: fnID},
		}

		// two due sequential items.  the lease on item 1 makes item 2
		// unclaimable until item 1 is acked.
		for i := 0; i < 2; i++ {
			_, err := cli.Enqueue(context.Background(), stqueue.EnqueueReq{
				Pointer:    ptr,
				ItemID:     []byte("spin-seq-" + ulid.Make().String()),
				GroupID:    ulid.Make(),
				AtMS:       baseTime.UnixMilli(),
				Sequential: true,
				Payload:    []byte("p"),
			})
			require.NoError(t, err)
		}
		c1, err := cli.ClaimWork(context.Background(), ClaimWorkReq{
			MaxItems:   1,
			LeaseTTLMS: 30_000,
			ClientID:   "w1",
			Timeout:    100 * time.Millisecond,
		})
		require.NoError(t, err)
		require.Len(t, c1.Items, 1)

		// the OnPointerReady call puts a stale entry in readyHub, as a ready event
		// that arrives after the empty event from the claim does.
		lb.ReadyHub().OnPointerReady(ptr, baseTime.UnixMilli(), 1)

		// The first ClaimWork pass evicts the stale entry for the sequential-busy
		// pointer so subsequent calls do zero wasted ClaimBatch passes while item 1
		// holds the sequential lease, and acking item 1 immediately delivers item 2.
		require.Equal(t, uint64(1), claimPasses(t, cli, lb, "w2"),
			"InvDispatchNoSpin violated: ClaimWork did not evict the stale sequential-busy pointer in one pass")
		for period := 0; period < 3; period++ {
			clk.Advance(11 * time.Millisecond)
			require.Equal(t, uint64(0), claimPasses(t, cli, lb, "w2"),
				"InvDispatchNoSpin violated: ClaimWork spun on the evicted sequential-busy pointer (period %d)", period)
		}
		require.NoError(t, cli.AckLease(context.Background(), stqueue.AckLeaseReq{
			ItemIDHash:   c1.Items[0].ItemIDHash,
			LeaseToken:   c1.Items[0].LeaseToken,
			LogicalToken: c1.Items[0].LogicalToken,
			ClientID:     "w1",
		}))
		c2, err := cli.ClaimWork(context.Background(), ClaimWorkReq{
			MaxItems:   1,
			LeaseTTLMS: 30_000,
			ClientID:   "w2",
			Timeout:    100 * time.Millisecond,
		})
		require.NoError(t, err)
		require.Len(t, c2.Items, 1, "item 2 must become immediately claimable after item 1 is acked")
	})
}

// TestInvariant_StaleClaimWorkNeverStrandsReadyPointer checks that a stale
// empty, paused or parked ClaimBatchResp does not evict or park a pointer that
// Enqueue, UnpauseScope or WakeGroup made ready again at the same time.  the
// readyHub version checks in EvictIfVersion, ParkIfVersion,
// UpdateMinAtIfVersion and DeferTransientIfVersion stop the stale result.  it
// also checks that WaitForReady wakes at once for items due within LookaheadMS.
func TestInvariant_StaleClaimWorkNeverStrandsReadyPointer(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)

	newShardAndPtr := func(t *testing.T) (*Shard, *LocalBackend, *sim.SimClock, stqueue.PointerKey) {
		t.Helper()
		clk := sim.NewSimClock(baseTime)
		shard, err := NewEmbedded("", WithClock(clk), WithMaintenanceInterval(time.Hour))
		require.NoError(t, err)
		t.Cleanup(func() { _ = shard.Close() })
		acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
		ptr := stqueue.PointerKey{
			Scope: stqueue.ScopePath{L1: acctID, L2: envID, L4: fnID},
		}
		return shard, shard.LocalBackend(), clk, ptr
	}

	t.Run("stale_empty_racing_with_enqueue", func(t *testing.T) {
		_, lb, clk, ptr := newShardAndPtr(t)

		// Enqueue item 1 -> readyHub inserts ptr at snapVer.
		enq1, err := lb.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("stale-evict-1"),
			GroupID: ulid.Make(),
			AtMS:    clk.NowMS(),
			Payload: []byte("p1"),
		})
		require.NoError(t, err)

		gotPtr, _, _, snapVer, ok := lb.ReadyHub().SelectNext(clk.NowMS(), 0)
		require.True(t, ok)
		require.Equal(t, ptr, gotPtr)

		// Race: item 1 is canceled, then a concurrent Enqueue(P, T) arrives and
		// emits edge-triggered ReadyEventReady (bumping version > snapVer).
		require.NoError(t, lb.MutateItemByID(ctx, stqueue.MutateItemByIDReq{
			ItemIDHash: enq1.ItemIDHash,
			Delete:     true,
		}))
		_, err = lb.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("stale-evict-2"),
			GroupID: ulid.Make(),
			AtMS:    clk.NowMS(),
			Payload: []byte("p2"),
		})
		require.NoError(t, err)

		// Stale ClaimWork applies EvictIfVersion with old snapVer -> MUST be a no-op!
		require.False(t, lb.ReadyHub().EvictIfVersion(ptr, snapVer), "stale EvictIfVersion must not evict concurrently re-enqueued pointer")

		// ClaimWork MUST immediately claim the newly enqueued item (not stranded).
		resp, err := lb.ClaimWork(ctx, ClaimWorkReq{
			MaxItems:   1,
			LeaseTTLMS: 5000,
			ClientID:   "w1",
			Timeout:    200 * time.Millisecond,
		})
		require.NoError(t, err)
		require.Len(t, resp.Items, 1)
		require.Equal(t, "stale-evict-2", string(resp.Items[0].ItemID))
	})

	t.Run("stale_paused_racing_with_unpause_scope", func(t *testing.T) {
		_, lb, clk, ptr := newShardAndPtr(t)

		_, err := lb.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("stale-pause-1"),
			GroupID: ulid.Make(),
			AtMS:    clk.NowMS(),
			Payload: []byte("p1"),
		})
		require.NoError(t, err)

		gotPtr, _, _, snapVer, ok := lb.ReadyHub().SelectNext(clk.NowMS(), 0)
		require.True(t, ok)
		require.Equal(t, ptr, gotPtr)

		// Simulate ClaimWork observing paused scope, then UnpauseScope racing
		// before ClaimWork applies ParkIfVersion(ptr, 0, snapVer).
		require.NoError(t, lb.PauseScope(ctx, stqueue.PauseScopeReq{
			Level:   stqueue.ScopeLevelL4,
			ScopeID: ptr.Scope.L4,
		}))
		require.NoError(t, lb.UnpauseScope(ctx, stqueue.PauseScopeReq{
			Level:   stqueue.ScopeLevelL4,
			ScopeID: ptr.Scope.L4,
		}))

		require.False(t, lb.ReadyHub().ParkIfVersion(ptr, 0, snapVer), "stale ParkIfVersion must not park concurrently unpaused pointer")

		resp, err := lb.ClaimWork(ctx, ClaimWorkReq{
			MaxItems:   1,
			LeaseTTLMS: 5000,
			ClientID:   "w1",
			Timeout:    200 * time.Millisecond,
		})
		require.NoError(t, err)
		require.Len(t, resp.Items, 1)
		require.Equal(t, "stale-pause-1", string(resp.Items[0].ItemID))
	})

	t.Run("stale_parked_racing_with_wake_group", func(t *testing.T) {
		_, lb, clk, ptr := newShardAndPtr(t)

		_, err := lb.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("stale-wake-1"),
			GroupID: ulid.Make(),
			AtMS:    clk.NowMS(),
			Payload: []byte("p1"),
		})
		require.NoError(t, err)

		gotPtr, _, _, snapVer, ok := lb.ReadyHub().SelectNext(clk.NowMS(), 0)
		require.True(t, ok)
		require.Equal(t, ptr, gotPtr)

		wakeAt := clk.NowMS() + 60_000
		require.NoError(t, lb.ParkBucket(ctx, stqueue.ParkBucketReq{
			Pointer:  ptr,
			WakeAtMS: wakeAt,
		}))
		require.NoError(t, lb.WakeGroup(ctx, stqueue.WakeGroupReq{
			GroupScope: ptr.Scope.L4,
		}))

		require.False(t, lb.ReadyHub().ParkIfVersion(ptr, wakeAt, snapVer), "stale ParkIfVersion must not park concurrently woken pointer")

		resp, err := lb.ClaimWork(ctx, ClaimWorkReq{
			MaxItems:   1,
			LeaseTTLMS: 5000,
			ClientID:   "w1",
			Timeout:    200 * time.Millisecond,
		})
		require.NoError(t, err)
		require.Len(t, resp.Items, 1)
		require.Equal(t, "stale-wake-1", string(resp.Items[0].ItemID))
	})

	t.Run("wait_for_ready_honors_lookahead", func(t *testing.T) {
		_, lb, clk, ptr := newShardAndPtr(t)

		// Enqueue an item 500ms in the future (within 1000ms lookahead).
		_, err := lb.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("lookahead-item-1"),
			GroupID: ulid.Make(),
			AtMS:    clk.NowMS() + 500,
			Payload: []byte("p"),
		})
		require.NoError(t, err)

		// WaitForReady with lookaheadMS=1000 MUST return immediately (nil), not block!
		err = lb.ReadyHub().WaitForReady(ctx, 1000, clk.NowMS()+5000, 5*time.Second)
		require.NoError(t, err)

		resp, err := lb.ClaimWork(ctx, ClaimWorkReq{
			MaxItems:    1,
			LookaheadMS: 1000,
			LeaseTTLMS:  5000,
			ClientID:    "w1",
			Timeout:     100 * time.Millisecond,
		})
		require.NoError(t, err)
		require.Len(t, resp.Items, 1)
		require.Equal(t, "lookahead-item-1", string(resp.Items[0].ItemID))
	})
}

// TestSSQueue_LeaseUsesProvisionalAndUnclaimFallback checks that Shard.Lease
// claims the other items it scans provisionally and confirms only the target
// item.  the other items stay unleased with Attempt 0 and ScavengeCount 0, and
// the target gets the full lease duration.  when one item in a batch fails
// with ErrInvalidLease, unclaimItemsBestEffort unclaims each item with
// UnclaimAndPark and ParkBucket, so the other leases do not leak.
func TestSSQueue_LeaseUsesProvisionalAndUnclaimFallback(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 5, 14, 30, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)

	shard, err := NewEmbedded("",
		WithClock(clk),
		WithProvisionalLeaseTTL(2*time.Second),
		WithMaintenanceInterval(time.Hour),
	)
	require.NoError(t, err)
	defer func() { _ = shard.Close() }()

	acctID, envID, fnID := uuid.New(), uuid.New(), uuid.New()
	enq := func(jobID string, offset time.Duration) queue.QueueItem {
		at := baseTime.Add(offset)
		qi, err := shard.EnqueueItem(ctx, queue.QueueItem{
			ID:          jobID,
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        invMakeItem(acctID, envID, fnID, ulid.Make(), jobID, queue.KindEdge),
		}, at, queue.EnqueueOpts{})
		require.NoError(t, err)
		return qi
	}

	qi0 := enq("prov-lease-0", 0)
	qi1 := enq("prov-lease-1", time.Millisecond)
	qi2 := enq("prov-lease-2", 2*time.Millisecond)

	// Lease qi2 (scanning qi0 and qi1 as provisional bystanders) for 30s (> 2s provisional TTL).
	lid, err := shard.Lease(ctx, qi2, 30*time.Second, clk.Now())
	require.NoError(t, err)
	require.NotNil(t, lid)

	// Target lease expiry must reflect the full confirmed 30s leaseDuration (not 2s provisional TTL).
	expMS, _, tok := DecodeLeaseID(*lid)
	require.NotZero(t, tok)
	require.Equal(t, baseTime.Add(30*time.Second).UnixMilli(), expMS)

	// Target item is confirmed (not provisional) and bystanders have Attempt==0, ScavengeCount==0, unleased.
	storedTarget, err := shard.Client().GetItem(ctx, stqueue.GetItemReq{ItemIDHash: ItemIDHash(qi2.ID)})
	require.NoError(t, err)
	require.True(t, storedTarget.InProgress)
	require.False(t, storedTarget.Provisional)

	for _, b := range []queue.QueueItem{qi0, qi1} {
		st, err := shard.Client().GetItem(ctx, stqueue.GetItemReq{ItemIDHash: ItemIDHash(b.ID)})
		require.NoError(t, err)
		require.False(t, st.InProgress)
		require.Equal(t, uint32(0), st.Attempt)
		require.Equal(t, uint32(0), st.ScavengeCount)
	}

	// Dequeue qi2, then test unclaimItemsBestEffort fallback when 1 item in a
	// batch has an invalid/canceled lease token.
	qi2.LeaseID = lid
	require.NoError(t, shard.Dequeue(ctx, qi2))

	qi3 := enq("prov-lease-3", 3*time.Millisecond)
	_ = qi3
	ptr, _ := shard.pointerKeyForItem(ctx, qi0)

	clk.Advance(10 * time.Millisecond)
	claimResp, err := shard.Client().ClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    3,
		LeaseTTLMS:  5000,
		Provisional: true,
		ClientID:    shard.opts.clientID,
	})
	require.NoError(t, err)
	require.Len(t, claimResp.Items, 3)

	// Cancel middle item out-of-band so batch UnclaimAndPark returns ErrInvalidLease.
	require.NoError(t, shard.Client().MutateItemByID(ctx, stqueue.MutateItemByIDReq{
		ItemIDHash: claimResp.Items[1].ItemIDHash,
		Delete:     true,
	}))

	reqs := make([]stqueue.AckLeaseReq, len(claimResp.Items))
	for i, ci := range claimResp.Items {
		reqs[i] = stqueue.AckLeaseReq{
			ItemIDHash: ci.ItemIDHash,
			LeaseToken: ci.LeaseToken,
			ClientID:   shard.opts.clientID,
		}
	}
	parkWake := clk.Now().Add(3 * time.Second).UnixMilli()
	shard.unclaimItemsBestEffort(ctx, ptr, reqs, parkWake, 0)

	// Both healthy siblings MUST be returned to the queue (0 leaked in-progress leases)
	// and the bucket MUST be parked until parkWake.
	stAfter, err := shard.Client().Stats(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), stAfter.InProgCount, "healthy siblings must not leak in-progress leases")
	require.Equal(t, int64(2), stAfter.BacklogSize)
	insp, ok, err := shard.Client().InspectBucket(ctx, ptr)
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, insp.Parked)
	require.Equal(t, parkWake, insp.ParkWakeAtMS)
}

// TestInvariant_ClaimWorkSecondWaiterWakesOnRemainingDueWork reproduces the
// 2-waiter / 2-item-same-AtMS long-poll race:
//   - Two non-provisional ClaimWork waiters sleep with a 2s timeout.
//   - Item 1 (AtMS=T) wakes waiter 1 via ReadyEventReady.
//   - Item 2 (AtMS=T) lands on the same pointer (no edge change in Table).
//   - Waiter 1 claims Item 1 (MaxItems=1, RemainingCount=1) and MUST wake
//     waiter 2 immediately so waiter 2 claims Item 2 well under 200ms instead
//     of sleeping the full 2s timeout.
func TestInvariant_ClaimWorkSecondWaiterWakesOnRemainingDueWork(t *testing.T) {
	ctx := context.Background()
	shard, err := NewEmbedded("", WithName("two-waiters-same-at"))
	require.NoError(t, err)
	defer func() { _ = shard.Close() }()

	lb := shard.local
	require.NotNil(t, lb)

	type claimRes struct {
		resp    ClaimWorkResp
		err     error
		elapsed time.Duration
	}
	resCh := make(chan claimRes, 2)

	// Start two long-polling ClaimWork waiters with a 2s timeout.
	for i := 0; i < 2; i++ {
		clientID := fmt.Sprintf("waiter-%d", i)
		go func() {
			start := time.Now()
			resp, cerr := lb.ClaimWork(ctx, ClaimWorkReq{
				MaxItems:    1,
				LeaseTTLMS:  30_000,
				Provisional: false,
				ClientID:    clientID,
				Timeout:     2 * time.Second,
			})
			resCh <- claimRes{resp: resp, err: cerr, elapsed: time.Since(start)}
		}()
	}

	// Wait until both goroutines are parked in ReadyHub waiters.
	require.Eventually(t, func() bool {
		return lb.ReadyHub().WaiterCount() == 2
	}, time.Second, 2*time.Millisecond)

	// Enqueue two items with the exact same AtMS on the same pointer.
	now := time.Now().Truncate(time.Millisecond)
	fnID := uuid.New()
	ptr := stqueue.PointerKey{
		Scope:    stqueue.ScopePath{L1: uuid.New(), L2: uuid.New(), L4: fnID},
		BucketID: 1,
	}
	for i := 0; i < 2; i++ {
		_, err := lb.Enqueue(ctx, EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("same-at-item-%d", i)),
			GroupID: ulid.Make(),
			AtMS:    now.UnixMilli(),
			Payload: []byte("payload"),
		})
		require.NoError(t, err)
	}

	// Both waiters MUST receive 1 distinct item well before the 2s timeout.
	got := make(map[string]struct{}, 2)
	for i := 0; i < 2; i++ {
		select {
		case r := <-resCh:
			require.NoError(t, r.err)
			require.Len(t, r.resp.Items, 1, "waiter %d returned empty after %v while work was ready", i, r.elapsed)
			require.Less(t, r.elapsed, 500*time.Millisecond, "waiter %d slept too long (%v)", i, r.elapsed)
			got[string(r.resp.Items[0].ItemID)] = struct{}{}
		case <-time.After(1 * time.Second):
			t.Fatalf("timed out waiting for waiter %d to claim remaining ready work", i)
		}
	}
	require.Len(t, got, 2)
}
