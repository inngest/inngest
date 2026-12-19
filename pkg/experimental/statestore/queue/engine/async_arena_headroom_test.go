package engine

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func TestAsyncArenaHeadroom_FollowerContinuousStreamZeroStalls(t *testing.T) {
	ctx := context.Background()
	const arenaCap int64 = 64 << 10
	env := openQueueRuntimeTestEnv(t, queueRuntimeTestOpts{
		shardID:        81,
		seed:           8101,
		commitTracking: true,
		tableOpts: TableOptions{
			ArenaMaxBytes:    arenaCap,
			MaxHotDRAMBytes:  arenaCap,
			MinKHot:          1,
			MaxKHot:          4,
			AllowZeroMinKHot: true,
			AsyncColdSpill:   AsyncColdSpillEnabled,
		},
	})
	// Demote to follower so ReplicaOnly() == true (matching production hot follower).
	_, _, _, fenceErr := env.rt.Fence()
	require.NoError(t, fenceErr)
	require.NoError(t, env.rt.UnfenceFollower(1))
	require.True(t, env.rt.ReplicaOnly())

	var needPersistedCount atomic.Int64
	var syncHeadroomSpillCount atomic.Int64
	env.rt.SetTraceSink(func(ev shard.TraceEvent) {
		switch ev.Action {
		case "ApplyNeedPersistedCommit":
			needPersistedCount.Add(1)
		case "RuntimePersistAndSpill":
			syncHeadroomSpillCount.Add(1)
		}
	})

	tbl := env.adapter.Table()
	require.NotNil(t, tbl.asyncSpill)

	now := env.clk.NowMS()
	payload := bytes.Repeat([]byte("f"), 900) // ~1 KiB packed arena chunk each

	// Stream 20 batches of 10 items across 50 distinct pointers (~200 KiB total,
	// > 3x ArenaMaxBytes). Each AppendReplicated flushes the WAL (piggybacking
	// the prior batch's committed watermark into wal.PersistedCommittedLSN).
	// No manual PersistCommit or NotifyPersistedCommit is called.
	const (
		numBatches   = 20
		batchSize    = 10
		numPointers  = 50
		totalRecords = numBatches * batchSize
	)
	var (
		lsn      uint64
		prevHash uint64
	)
	for b := 0; b < numBatches; b++ {
		recs := make([]wal.Record, 0, batchSize)
		for i := 0; i < batchSize; i++ {
			lsn++
			ptr := makePtr(9, 0, 9000+((lsn-1)%numPointers))
			p := AppendMutations(nil, []Mutation{
				makeTestEnqueueMutation(ptr, fmt.Sprintf("f-item-%04d", lsn), now, now+int64(lsn), lsn, payload),
			})
			rec := makeReplicatedQueueRecord(env.shardID, 1, lsn, prevHash, p)
			prevHash = rec.PrefixHash
			recs = append(recs, rec)
		}
		require.NoError(t, env.rt.AppendReplicated(recs))
		env.rt.AdvanceCommit(lsn)

		// Wait for background runApplier to apply this batch and let
		// asyncSpillWorker process any triggered headroom/pointer spills before
		// the next batch arrives (simulating steady-state replication pacing).
		require.Eventually(t, func() bool {
			return env.rt.AppliedLSN() >= lsn
		}, 5*time.Second, time.Millisecond, "follower failed to apply batch %d (lsn=%d)", b, lsn)
		tbl.DrainAsyncSpills()
	}

	require.NoError(t, env.rt.UnhealthyError())
	require.Equal(t, uint64(totalRecords), env.rt.AppliedLSN())
	require.Equal(t, uint64(totalRecords), tbl.AppliedLSN())

	st := tbl.Stats()
	require.Equal(t, int64(totalRecords), st.BacklogSize, "all replicated items must be accounted for")
	require.Greater(t, st.ColdItemCount, int64(0), "proactive async spills must move items to cold")
	require.Greater(t, st.PersistedCommitLSN, uint64(0), "WAL-piggybacked persisted commit must reach follower Table")
	require.LessOrEqual(t, tbl.ArenaAllocatedBytes(), arenaCap, "Arena must stay within ArenaMaxBytes")
	require.Greater(t, tbl.asyncSpill.headroomSpills.Load(), uint64(0), "proactive background arena-headroom spills must fire")

	// Core Wave 2 A3 invariant: zero synchronous ErrArenaFull / NeedPersistedCommit
	// stalls on runApplier!
	require.Zero(t, needPersistedCount.Load(), "follower runApplier must not stall on NeedPersistedCommit")
	require.Zero(t, syncHeadroomSpillCount.Load(), "follower runApplier must not run synchronous SpillForHeadroom")

	// Confirm durability invariant: every cold item's LSN <= persistedCommitLSN.
	require.LessOrEqual(t, env.cold.MaxPersistedLSN(), st.PersistedCommitLSN)
	_ = ctx
}

func TestAsyncArenaHeadroom_FollowerPerPointerSpillWithoutArenaCap(t *testing.T) {
	const kHot = 8
	hyst := asyncSpillHysteresis(kHot)
	env := openQueueRuntimeTestEnv(t, queueRuntimeTestOpts{
		shardID:        82,
		seed:           8201,
		commitTracking: true,
		tableOpts: TableOptions{
			ArenaMaxBytes:  0, // unbounded arena: isolates follower per-pointer async spill path
			MaxKHot:        kHot,
			MinKHot:        kHot,
			AsyncColdSpill: AsyncColdSpillEnabled,
		},
	})
	_, _, _, fenceErr := env.rt.Fence()
	require.NoError(t, fenceErr)
	require.NoError(t, env.rt.UnfenceFollower(1))
	require.True(t, env.rt.ReplicaOnly())

	tbl := env.adapter.Table()
	ptr := makePtr(9, 0, 9201)
	now := env.clk.NowMS()

	// Replicate 2 batches to the same hot pointer so batch 2 piggybacks batch 1's
	// commit into wal.PersistedCommittedLSN and crosses kHot + hyst during follower apply.
	batch1Count := kHot + hyst
	const batch2Count = 6
	var (
		lsn      uint64
		prevHash uint64
	)
	replicateBatch := func(n int) {
		recs := make([]wal.Record, 0, n)
		for i := 0; i < n; i++ {
			lsn++
			p := AppendMutations(nil, []Mutation{
				makeTestEnqueueMutation(ptr, fmt.Sprintf("hot-ptr-%03d", lsn), now, now+int64(lsn), lsn, []byte("payload")),
			})
			rec := makeReplicatedQueueRecord(env.shardID, 1, lsn, prevHash, p)
			prevHash = rec.PrefixHash
			recs = append(recs, rec)
		}
		require.NoError(t, env.rt.AppendReplicated(recs))
		env.rt.AdvanceCommit(lsn)
		require.Eventually(t, func() bool {
			return env.rt.AppliedLSN() >= lsn
		}, 5*time.Second, time.Millisecond)
		tbl.DrainAsyncSpills()
	}

	replicateBatch(batch1Count)
	replicateBatch(batch2Count)

	st := tbl.Stats()
	require.Equal(t, int64(batch1Count+batch2Count), st.BacklogSize)
	require.Greater(t, tbl.asyncSpill.enqueued.Load(), uint64(0), "follower apply must enqueue hot pointer to asyncSpillWorker")
	require.Greater(t, st.ColdItemCount, int64(0), "follower per-pointer async spill must move excess items to cold")
	// Batch 1 (LSN 1..batch1Count) was persisted by batch 2's WAL flush;
	// excess persisted items above kHot must be spilled.
	require.LessOrEqual(t, st.HotItemCount, int64(kHot+batch2Count))
}

func TestAsyncArenaHeadroom_FreshPersistedCommitPropagationWithoutCkptFsync(t *testing.T) {
	ctx := context.Background()
	env := openQueueRuntimeTestEnv(t, queueRuntimeTestOpts{
		shardID:          83,
		seed:             8301,
		commitTracking:   true,
		disableBgApplier: true,
		tableOpts: TableOptions{
			MaxKHot:        4,
			MinKHot:        1,
			AsyncColdSpill: AsyncColdSpillEnabled,
		},
	})
	_, _, _, fenceErr := env.rt.Fence()
	require.NoError(t, fenceErr)
	require.NoError(t, env.rt.UnfenceFollower(1))

	tbl := env.adapter.Table()
	ptr := makePtr(9, 0, 9301)
	now := env.clk.NowMS()

	var prevHash uint64
	makeBatch := func(startLSN uint64, n int) []wal.Record {
		recs := make([]wal.Record, 0, n)
		for i := 0; i < n; i++ {
			lsn := startLSN + uint64(i)
			p := AppendMutations(nil, []Mutation{
				makeTestEnqueueMutation(ptr, fmt.Sprintf("p-item-%d", lsn), now, now+int64(lsn), lsn, []byte("x")),
			})
			rec := makeReplicatedQueueRecord(env.shardID, 1, lsn, prevHash, p)
			prevHash = rec.PrefixHash
			recs = append(recs, rec)
		}
		return recs
	}

	// Batch 1 (LSN 1..2): AppendReplicated + AdvanceCommit(2). WAL has recorded
	// committed=2 in memory, not yet piggybacked onto a WAL flush.
	require.NoError(t, env.rt.AppendReplicated(makeBatch(1, 2)))
	env.rt.AdvanceCommit(2)
	_, _, err := env.rt.StepApply(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(2), env.rt.AppliedLSN())
	require.Equal(t, uint64(0), env.w.PersistedCommittedLSN(env.shardID))
	require.Equal(t, uint64(0), tbl.Stats().PersistedCommitLSN)

	// Batch 2 (LSN 3..4): AppendReplicated flushes WAL, piggybacking committed=2
	// into wal.PersistedCommittedLSN(sid)=2 with zero wal.ckpt rewrite!
	require.NoError(t, env.rt.AppendReplicated(makeBatch(3, 2)))
	require.Equal(t, uint64(2), env.w.PersistedCommittedLSN(env.shardID), "WAL flush must piggyback commit=2")
	require.Equal(t, uint64(2), tbl.Stats().PersistedCommitLSN, "AppendReplicated must push piggybacked persisted commit to Table")

	// AdvanceCommit(4), then Batch 3 (LSN 5..6) flushes WAL piggybacking committed=4.
	env.rt.AdvanceCommit(4)
	require.NoError(t, env.rt.AppendReplicated(makeBatch(5, 2)))
	require.Equal(t, uint64(4), env.w.PersistedCommittedLSN(env.shardID))
	require.Equal(t, uint64(4), tbl.Stats().PersistedCommitLSN)

	// Also verify StepApply / runApplyLoop syncs persistedCommitLSN when WAL
	// advances independently (e.g. another shard's WAL flush piggybacks our commit).
	env.rt.AdvanceCommit(6)
	require.NoError(t, env.w.Flush())
	// Write a tiny record for an unrelated shard to trigger a WAL flush piggybacking sid's commit=6.
	otherRec := wal.Record{
		Type:    DefaultQueueRecordType,
		ShardID: env.shardID + 100,
		Term:    1,
		LSN:     1,
		Payload: []byte("other"),
	}
	sa, err := env.w.AppendBatchStaged([]wal.Record{otherRec}, true)
	require.NoError(t, err)
	require.NoError(t, env.w.WaitDurable(sa))
	require.Equal(t, uint64(6), env.w.PersistedCommittedLSN(env.shardID))
	// Table has not been notified yet until StepApply runs.
	require.Equal(t, uint64(4), tbl.Stats().PersistedCommitLSN)

	_, _, err = env.rt.StepApply(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(6), env.rt.AppliedLSN())
	require.Equal(t, uint64(6), tbl.Stats().PersistedCommitLSN, "runApplyLoop must propagate WAL-piggybacked persisted commit to Table")
}

// coldGateFairnessColdIndex intercepts WriteSpillBatch calls to observe
// whether coldGateMu is released between individual pointer spills during
// spillForArenaHeadroomAsync.
type coldGateFairnessColdIndex struct {
	*MemColdIndex
	mu          sync.Mutex
	batchCount  int
	pauseOnCall int
	enteredCh   chan struct{}
	releaseCh   chan struct{}
	enteredOnce sync.Once
}

func (c *coldGateFairnessColdIndex) WriteSpillBatch(spillEpoch uint64, batch ColdSpillBatch) error {
	c.mu.Lock()
	c.batchCount++
	n := c.batchCount
	pauseOn := c.pauseOnCall
	c.mu.Unlock()
	if pauseOn > 0 && n == pauseOn {
		c.enteredOnce.Do(func() {
			close(c.enteredCh)
		})
		<-c.releaseCh
	}
	return c.MemColdIndex.WriteSpillBatch(spillEpoch, batch)
}

func TestAsyncArenaHeadroom_ColdGateFairnessAndRestoreGenAndDrain(t *testing.T) {
	ctx := context.Background()
	const arenaCap int64 = 32 << 10
	hookIdx := &coldGateFairnessColdIndex{
		MemColdIndex: NewMemColdIndex(),
		pauseOnCall:  1,
		enteredCh:    make(chan struct{}),
		releaseCh:    make(chan struct{}),
	}
	tbl, log, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		o.ColdIndex = hookIdx
		o.ArenaMaxBytes = arenaCap
		o.MaxHotDRAMBytes = arenaCap
		o.MinKHot = 1
		o.MaxKHot = 4
		o.AllowZeroMinKHot = true
		o.AsyncColdSpill = AsyncColdSpillEnabled
	})
	// Disable LocalLog auto-persist so we control the exact moment
	// persistedCommitLSN enables background headroom spilling.
	log.AutoPersist = false

	now := clk.NowMS()
	payload := bytes.Repeat([]byte("g"), 900) // ~1 KiB chunk each

	// Replicate 28 items across 14 distinct pointers (~28 KiB >= 80% of 32 KiB)
	// while persistedCommitLSN == 0 (nothing can spill yet).
	var lsn uint64
	for p := uint64(1); p <= 14; p++ {
		ptr := makePtr(10, 0, 10000+p)
		for i := 0; i < 2; i++ {
			lsn++
			raw := AppendMutations(nil, []Mutation{
				makeTestEnqueueMutation(ptr, fmt.Sprintf("fair-%d-%d", p, i), now, now+int64(lsn), lsn, payload),
			})
			require.NoError(t, tbl.AddReplicated(lsn, raw))
		}
	}
	tbl.AdvanceCommit(lsn)
	require.GreaterOrEqual(t, tbl.ArenaAllocatedBytes(), arenaAsyncHighWaterBytes(arenaCap))
	require.Zero(t, tbl.Stats().ColdItemCount)

	// Raise persistedCommitLSN: SetPersistedCommitLSN triggers async headroom spill!
	tbl.SetPersistedCommitLSN(lsn)

	// Wait until the first pointer spill enters WriteSpillBatch (holding coldGateMu).
	select {
	case <-hookIdx.enteredCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for async headroom spill to enter WriteSpillBatch")
	}

	// Start a DrainAsyncSpills waiter concurrently: it MUST NOT return while the
	// headroom spill is paused mid-flight.
	drainDone := make(chan struct{})
	go func() {
		tbl.DrainAsyncSpills()
		close(drainDone)
	}()
	select {
	case <-drainDone:
		close(hookIdx.releaseCh)
		t.Fatal("DrainAsyncSpills returned before in-flight headroom spill completed")
	case <-time.After(30 * time.Millisecond):
	}

	// Start a goroutine attempting to acquire coldGateMu concurrently with the
	// multi-pointer headroom spill, then release the pause on pointer 1.
	// Because spillForArenaHeadroomAsync releases coldGateMu between pointers,
	// the contender must acquire coldGateMu BEFORE all pointers finish (or promptly
	// without being blocked across the entire headroom sweep).
	gateAcquired := make(chan int, 1)
	go func() {
		tbl.coldGateMu.Lock()
		hookIdx.mu.Lock()
		seenBatches := hookIdx.batchCount
		hookIdx.mu.Unlock()
		tbl.coldGateMu.Unlock()
		gateAcquired <- seenBatches
	}()
	time.Sleep(15 * time.Millisecond)
	close(hookIdx.releaseCh)

	select {
	case seen := <-gateAcquired:
		require.GreaterOrEqual(t, seen, 1, "contender must acquire coldGateMu after first pointer releases it")
	case <-time.After(3 * time.Second):
		t.Fatal("coldGateMu contender starved during async headroom spill")
	}

	select {
	case <-drainDone:
	case <-time.After(3 * time.Second):
		t.Fatal("DrainAsyncSpills did not complete after releasing headroom spill")
	}

	require.LessOrEqual(t, tbl.ArenaAllocatedBytes(), arenaAsyncLowWaterBytes(arenaCap),
		"async headroom spill must reclaim Arena down to <= low-water mark")
	require.Greater(t, tbl.asyncSpill.headroomSpills.Load(), uint64(0))

	// Verify RestoreFromCheckpoint bumps restoreGen and cleanly invalidates any
	// stale queued headroom spill from the old generation.
	ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, lsn)
	require.NoError(t, err)
	require.True(t, wrote)

	oldGen := tbl.restoreGen.Load()
	require.NoError(t, tbl.RestoreFromCheckpoint(ckpt))
	require.Greater(t, tbl.restoreGen.Load(), oldGen)
	// Stale headroom schedule with oldGen must be rejected.
	require.False(t, tbl.asyncSpill.scheduleHeadroom(oldGen), "stale restoreGen headroom schedule must be ignored")
	tbl.DrainAsyncSpills()
}

func TestAsyncArenaHeadroom_NoProgressSuppressionClearsOnPersistedAdvance(t *testing.T) {
	const arenaCap int64 = 32 << 10
	tbl, log, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		o.ArenaMaxBytes = arenaCap
		o.MaxHotDRAMBytes = arenaCap
		o.MinKHot = 1
		o.MaxKHot = 4
		o.AllowZeroMinKHot = true
		o.AsyncColdSpill = AsyncColdSpillEnabled
	})
	log.AutoPersist = false

	now := clk.NowMS()
	payload := bytes.Repeat([]byte("n"), 900)

	// Replicate item 1 (tiny, persisted), then items 2..29 (unpersisted, filling >= 80%).
	raw1 := AppendMutations(nil, []Mutation{
		makeTestEnqueueMutation(makePtr(11, 0, 11001), "seed-1", now, now, 1, []byte("tiny")),
	})
	require.NoError(t, tbl.AddReplicated(1, raw1))
	tbl.AdvanceCommit(1)
	tbl.SetPersistedCommitLSN(1)
	// Lease item 1 so even at persistedCommitLSN=1, ZERO items are spillable.
	claimed, err := tbl.ClaimBatch(context.Background(), queue.ClaimBatchReq{
		Pointer:  makePtr(11, 0, 11001),
		MaxItems: 1,
	})
	require.NoError(t, err)
	require.Len(t, claimed.Items, 1)

	// Replicate 14 pointers x 2 items (unpersisted, filling >= 80%).
	var lsn uint64 = 1
	for p := uint64(2); p <= 15; p++ {
		ptr := makePtr(11, 0, 11000+p)
		for j := 0; j < 2; j++ {
			lsn++
			raw := AppendMutations(nil, []Mutation{
				makeTestEnqueueMutation(ptr, fmt.Sprintf("unpersisted-%d", lsn), now, now+int64(lsn), lsn, payload),
			})
			require.NoError(t, tbl.AddReplicated(lsn, raw))
			tbl.AdvanceCommit(lsn)
		}
	}
	tbl.DrainAsyncSpills()

	require.GreaterOrEqual(t, tbl.ArenaAllocatedBytes(), arenaAsyncHighWaterBytes(arenaCap))
	require.Equal(t, uint64(1), tbl.asyncSpill.noProgressPersistedLSN.Load(),
		"zero-progress headroom scan must suppress repeated scans at the same persistedCommitLSN")
	enqBefore := tbl.asyncSpill.headroomEnqueued.Load()

	// Additional trigger at the same persistedCommitLSN=1 must be suppressed (no spin).
	tbl.maybeScheduleAsyncArenaHeadroomSpill()
	require.Equal(t, enqBefore, tbl.asyncSpill.headroomEnqueued.Load())

	// Once cooldown elapses and persistedCommitLSN advances, headroom spilling
	// immediately resumes and reclaims Arena down to <= low-water.
	clk.Advance(asyncHeadroomMinCooldown)
	tbl.SetPersistedCommitLSN(lsn)
	tbl.DrainAsyncSpills()

	require.Zero(t, tbl.asyncSpill.noProgressPersistedLSN.Load())
	require.Zero(t, tbl.asyncSpill.headroomCooldownNS.Load())
	require.Greater(t, tbl.asyncSpill.headroomSpills.Load(), uint64(0))
	require.LessOrEqual(t, tbl.ArenaAllocatedBytes(), arenaAsyncLowWaterBytes(arenaCap))
}

// P1-1 Regression: AppendReplicated must use SetPersistedCommitLSNNoDrain so
// replication ACKs never synchronously acquire coldGateMu or drain pendingColdOps.
func TestAsyncArenaHeadroom_AppendReplicatedDoesNotDrainPendingColdOps(t *testing.T) {
	ctx := context.Background()
	env := openQueueRuntimeTestEnv(t, queueRuntimeTestOpts{
		shardID:          85,
		seed:             8501,
		commitTracking:   true,
		disableBgApplier: true,
		tableOpts: TableOptions{
			MaxKHot:        4,
			MinKHot:        1,
			AsyncColdSpill: AsyncColdSpillEnabled,
		},
	})
	_, _, _, fenceErr := env.rt.Fence()
	require.NoError(t, fenceErr)
	require.NoError(t, env.rt.UnfenceFollower(1))

	tbl := env.adapter.Table()
	ptr := makePtr(14, 0, 14001)
	now := env.clk.NowMS()

	// Replicate LSN 1 (OpEnqueue) and LSN 2 (OpCancelPointer) and apply them.
	// Because persistedCommitLSN == 0, OpCancelPointer defers its cold drop into
	// pendingColdOps (hasPendingColdOps == true).
	p1 := AppendMutations(nil, []Mutation{
		makeTestEnqueueMutation(ptr, "pend-1", now, now, 1, []byte("x")),
	})
	rec1 := makeReplicatedQueueRecord(env.shardID, 1, 1, 0, p1)
	p2 := AppendMutations(nil, []Mutation{{
		Op:         OpCancelPointer,
		Pointer:    ptr,
		GroupScope: ptr.Scope.L4,
		NowMS:      now,
	}})
	rec2 := makeReplicatedQueueRecord(env.shardID, 1, 2, rec1.PrefixHash, p2)
	require.NoError(t, env.rt.AppendReplicated([]wal.Record{rec1, rec2}))
	env.rt.AdvanceCommit(2)
	_, _, err := env.rt.StepApply(ctx)
	require.NoError(t, err)
	require.True(t, tbl.hasPendingColdOps.Load(), "precondition: OpCancelPointer must queue a pendingColdOp")

	// Hold coldGateMu across AppendReplicated(rec3). rec3 flushes the WAL and
	// piggybacks commit=2 into wal.PersistedCommittedLSN(sid)=2.
	// AppendReplicated MUST NOT acquire coldGateMu or synchronously drain pendingColdOps!
	p3 := AppendMutations(nil, []Mutation{
		makeTestEnqueueMutation(ptr, "pend-3", now, now+1, 3, []byte("y")),
	})
	rec3 := makeReplicatedQueueRecord(env.shardID, 1, 3, rec2.PrefixHash, p3)

	tbl.coldGateMu.Lock()
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- env.rt.AppendReplicated([]wal.Record{rec3})
	}()
	select {
	case err := <-doneCh:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		tbl.coldGateMu.Unlock()
		t.Fatal("AppendReplicated blocked on coldGateMu (attempted synchronous pendingColdOps drain on ACK path)")
	}
	// PersistedCommitLSN was updated lock-free, while pendingColdOps stayed queued off the ACK path.
	require.Equal(t, uint64(2), tbl.Stats().PersistedCommitLSN)
	require.True(t, tbl.hasPendingColdOps.Load(), "AppendReplicated must not drain pendingColdOps synchronously")
	tbl.coldGateMu.Unlock()

	// Normal off-ACK path (NotifyPersistedCommit / runApplyLoop) drains pendingColdOps cleanly.
	env.rt.NotifyPersistedCommit()
	require.False(t, tbl.hasPendingColdOps.Load(), "NotifyPersistedCommit must drain pendingColdOps off ACK path")
}

// P1-2 Regression: When Arena >= 80% (even >= 92%) is pinned by unspillable
// inProg leases while persistedCommitLSN advances every ~1 ms, exponential
// monotonic cooldown prevents a stripe-scan spin storm.
func TestAsyncArenaHeadroom_InProgPinnedCooldownAvoidsSpinStorm(t *testing.T) {
	ctx := context.Background()
	const arenaCap int64 = 32 << 10
	tbl, log, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		o.ArenaMaxBytes = arenaCap
		o.MaxHotDRAMBytes = arenaCap
		o.MinKHot = 1
		o.MaxKHot = 4
		o.AllowZeroMinKHot = true
		o.AsyncColdSpill = AsyncColdSpillEnabled
	})
	log.AutoPersist = false

	now := clk.NowMS()
	payload := bytes.Repeat([]byte("l"), 900) // ~1 KiB chunk each
	ptr := makePtr(15, 0, 15001)

	// Enqueue and lease 30 items (~30 KiB = 93.75% of 32 KiB, above emergency
	// watermark!) so all arena bytes are pinned in-progress and unspillable.
	var lsn uint64
	for i := 0; i < 30; i++ {
		lsn++
		raw := AppendMutations(nil, []Mutation{
			makeTestEnqueueMutation(ptr, fmt.Sprintf("leased-%02d", i), now, now, lsn, payload),
		})
		require.NoError(t, tbl.AddReplicated(lsn, raw))
	}
	tbl.AdvanceCommit(lsn)
	claimed, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:  ptr,
		MaxItems: 30,
	})
	require.NoError(t, err)
	require.Len(t, claimed.Items, 30)
	require.GreaterOrEqual(t, tbl.ArenaAllocatedBytes(), arenaAsyncEmergencyWaterBytes(arenaCap))

	// Simulate 50 consecutive 1 ms persistedCommitLSN ticks (50 ms total).
	// Exponential cooldown (10ms -> 20ms -> 40ms) must keep passes <= 4 instead of 50!
	for tick := uint64(1); tick <= 50; tick++ {
		tbl.SetPersistedCommitLSN(lsn + tick)
		tbl.DrainAsyncSpills()
		clk.Advance(time.Millisecond)
	}
	passes := tbl.asyncSpill.headroomPasses.Load()
	require.GreaterOrEqual(t, passes, uint64(1))
	require.LessOrEqual(t, passes, uint64(4),
		"expected exponential cooldown to bound zero-progress headroom passes to <= 4 over 50ms, got %d", passes)
	require.GreaterOrEqual(t, tbl.asyncSpill.headroomCooldownNS.Load(), int64(20*time.Millisecond),
		"cooldown should back off exponentially on repeated zero-progress passes")
}

// P1-3 Regression: On a primary with AllowZeroMinKHot=true, MinKHot=0,
// proactive headroom spilling at 80% Arena trims oversized tails (> DefaultMinKHot)
// without zeroing warm active pointers (hw.Len() <= DefaultMinKHot); emergency
// kHot=0 spilling only fires once Arena reaches >= 92%.
func TestAsyncArenaHeadroom_PrimaryGentleAt80PctAndEmergencyAt92Pct(t *testing.T) {
	const arenaCap int64 = 64 << 10
	tbl, log, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		o.ArenaMaxBytes = arenaCap
		o.MaxHotDRAMBytes = arenaCap
		o.MinKHot = 0
		o.MaxKHot = 64
		o.AllowZeroMinKHot = true
		o.AsyncColdSpill = AsyncColdSpillEnabled
	})
	log.AutoPersist = false

	now := clk.NowMS()
	payload := bytes.Repeat([]byte("w"), 900) // ~1 KiB chunk each

	// Populate 4 warm pointers with 13 items each (<= DefaultMinKHot=16):
	// 52 items * 1 KiB = 52 KiB = 81.25% of 64 KiB (>= 80% high-water, < 92% emergency).
	var lsn uint64
	warmPtrs := make([]queue.PointerKey, 4)
	for p := 0; p < 4; p++ {
		warmPtrs[p] = makePtr(16, 0, uint64(16001+p))
		for i := 0; i < 13; i++ {
			lsn++
			raw := AppendMutations(nil, []Mutation{
				makeTestEnqueueMutation(warmPtrs[p], fmt.Sprintf("warm-%d-%02d", p, i), now, now+int64(lsn), lsn, payload),
			})
			require.NoError(t, tbl.AddReplicated(lsn, raw))
		}
	}
	tbl.AdvanceCommit(lsn)
	require.GreaterOrEqual(t, tbl.ArenaAllocatedBytes(), arenaAsyncHighWaterBytes(arenaCap))
	require.Less(t, tbl.ArenaAllocatedBytes(), arenaAsyncEmergencyWaterBytes(arenaCap))

	// Trigger headroom pass at ~81%: gentle tier MUST NOT zero any warm pointer!
	tbl.SetPersistedCommitLSN(lsn)
	tbl.DrainAsyncSpills()

	require.Zero(t, tbl.Stats().ColdItemCount, "gentle 80%% headroom pass must not zero warm pointers (hw.Len() <= DefaultMinKHot)")
	for _, ptr := range warmPtrs {
		st := tbl.stripeOf(ptr)
		st.mu.Lock()
		hwLen := st.ptrs[ptr].hw.Len()
		st.mu.Unlock()
		require.Equal(t, 13, hwLen, "warm pointer must retain its hot HeadWindow below emergency watermark")
	}

	// Now push Arena >= 92% emergency watermark (add 8 more items on a 5th warm pointer -> ~60 KiB = 93.75%).
	// Even though the 81% pass latched gentle-tier backoff on SimClock without advancing clock,
	// crossing >= 92% MUST bypass gentle-tier backoff and reclaim via emergency kHot=0!
	ptr5 := makePtr(16, 0, 16005)
	for i := 0; i < 8; i++ {
		lsn++
		raw := AppendMutations(nil, []Mutation{
			makeTestEnqueueMutation(ptr5, fmt.Sprintf("em-%02d", i), now, now+int64(lsn), lsn, payload),
		})
		require.NoError(t, tbl.AddReplicated(lsn, raw))
	}
	tbl.AdvanceCommit(lsn)
	tbl.SetPersistedCommitLSN(lsn)
	tbl.DrainAsyncSpills()

	require.Greater(t, tbl.Stats().ColdItemCount, int64(0), "emergency >= 92%% headroom pass must spill to prevent ErrArenaFull")
	require.LessOrEqual(t, tbl.ArenaAllocatedBytes(), arenaAsyncLowWaterBytes(arenaCap),
		"emergency headroom pass must bring Arena down to <= low-water mark")
}

func TestAsyncArenaHeadroom_DeterminismPreservedUnderSimClock(t *testing.T) {
	const arenaCap int64 = 32 << 10
	// Default AsyncColdSpillAuto with SimClock MUST NOT start asyncSpillWorker.
	env := openQueueRuntimeTestEnv(t, queueRuntimeTestOpts{
		shardID:          84,
		seed:             8401,
		commitTracking:   true,
		disableBgApplier: true,
		tableOpts: TableOptions{
			ArenaMaxBytes:    arenaCap,
			MaxHotDRAMBytes:  arenaCap,
			MinKHot:          1,
			MaxKHot:          2,
			AllowZeroMinKHot: true,
			// AsyncColdSpill left at default AsyncColdSpillAuto.
		},
	})
	tbl := env.adapter.Table()
	require.Nil(t, tbl.asyncSpill, "SimClock + AsyncColdSpillAuto must not spawn asyncSpillWorker")

	now := env.clk.NowMS()
	bigPayload := bytes.Repeat([]byte("s"), 7000)
	ptr := makePtr(12, 0, 12001)

	var prevHash uint64
	recs := make([]wal.Record, 0, 5)
	for i := uint64(1); i <= 5; i++ {
		p := AppendMutations(nil, []Mutation{
			makeTestEnqueueMutation(ptr, fmt.Sprintf("sim-item-%d", i), now, now+int64(i), i, bigPayload),
		})
		rec := makeReplicatedQueueRecord(env.shardID, 1, i, prevHash, p)
		prevHash = rec.PrefixHash
		recs = append(recs, rec)
	}
	require.NoError(t, env.rt.AppendReplicated(recs))
	env.rt.AdvanceCommit(5)

	// Synchronous fallback ErrArenaFull -> NeedPersistedCommit remains 100% deterministic.
	res := env.adapter.Staging().Apply(5)
	require.ErrorIs(t, res.Err, queue.ErrArenaFull)
	require.Equal(t, uint64(5), res.NeedPersistedCommit)

	require.NoError(t, env.rt.DrainApply(context.Background()))
	require.Equal(t, uint64(5), env.rt.AppliedLSN())
	require.Greater(t, tbl.Stats().ColdItemCount, int64(0))
}

func TestAsyncArenaHeadroom_RaceFollowerApplyHeadroomRestoreAndClose(t *testing.T) {
	ctx := context.Background()
	const arenaCap int64 = 48 << 10
	tbl, log, clk, _, _ := newTestTable(t, func(o *TableOptions) {
		o.Clock = sim.NewSimClock(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
		o.ArenaMaxBytes = arenaCap
		o.MaxHotDRAMBytes = arenaCap
		o.MinKHot = 1
		o.MaxKHot = 4
		o.AllowZeroMinKHot = true
		o.AsyncColdSpill = AsyncColdSpillEnabled
	})
	log.AutoPersist = false

	now := clk.NowMS()
	payload := bytes.Repeat([]byte("r"), 700)

	// Phase 1: Concurrent follower replication + apply + SetPersistedCommitLSN
	// driving simultaneous async pointer & headroom spills under -race.
	var lsn uint64
	for round := 0; round < 20; round++ {
		for i := 0; i < 8; i++ {
			lsn++
			ptr := makePtr(13, 0, 13000+(lsn%24))
			raw := AppendMutations(nil, []Mutation{
				makeTestEnqueueMutation(ptr, fmt.Sprintf("race-%d", lsn), now, now+int64(lsn), lsn, payload),
			})
			require.NoError(t, tbl.AddReplicated(lsn, raw))
		}
		tbl.AdvanceCommit(lsn)
		for tbl.AppliedLSN() < lsn {
			if err := tbl.Apply(lsn); err != nil {
				// If a burst outpaced the async worker, fall back cleanly just like runApplier.
				tbl.SetPersistedCommitLSN(lsn)
				needed := tbl.applyArenaNeeded.Swap(0)
				require.NoError(t, tbl.spillForArenaHeadroomForApply(needed))
			}
		}
		if round > 0 {
			tbl.SetPersistedCommitLSN(lsn - 8)
		}
	}
	tbl.SetPersistedCommitLSN(lsn)
	tbl.DrainAsyncSpills()

	ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, lsn)
	require.NoError(t, err)
	require.True(t, wrote)

	// Phase 2: Trigger async headroom work concurrently with RestoreFromCheckpoint
	// and then Close cleanly without races or hangs.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			tbl.maybeScheduleAsyncArenaHeadroomSpill()
			time.Sleep(time.Millisecond)
		}
	}()
	require.NoError(t, tbl.RestoreFromCheckpoint(ckpt))
	wg.Wait()
	tbl.DrainAsyncSpills()
	require.NoError(t, tbl.Close())
}
