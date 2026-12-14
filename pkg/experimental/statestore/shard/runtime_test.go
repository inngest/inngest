package shard

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

type testRuntimeEnv struct {
	clk    *sim.SimClock
	walFS  *sim.SimFS
	engFS  *sim.SimFS
	w      *wal.WAL
	coord  *wal.NodeWALCoordinator
	dirty  *DirtySet
	eng    *mapEngine
	rt     *Runtime
	shardID uint32
}

func newTestRuntimeEnv(t *testing.T, shardID uint32, engCfg mapEngineConfig, mutCfg func(*RuntimeConfig)) *testRuntimeEnv {
	t.Helper()
	clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(101))
	engFS := engCfg.FS
	if engFS == nil {
		engFS = sim.NewSimFS(sim.NewRand(202))
		engCfg.FS = engFS
	}
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	dirty := NewDirtySet()
	eng := newMapEngine(engCfg)

	cfg := RuntimeConfig{
		ShardID:                   shardID,
		RecordType:                wal.RecKVOp,
		VisibilityMode:            engCfg.Mode,
		ApplyNeedsPersistedCommit: engCfg.Mode == VisibilityCommitOverlay,
		Engine:                    eng,
		WAL:                       w,
		WALCoord:                  coord,
		Clock:                     clk,
		DirtySet:                  dirty,
		Term:                      1,
		CommitTracking:            true,
	}
	if mutCfg != nil {
		mutCfg(&cfg)
	}
	rt, err := OpenRuntime(context.Background(), cfg)
	require.NoError(t, err)

	env := &testRuntimeEnv{
		clk:     clk,
		walFS:   walFS,
		engFS:   engFS,
		w:       w,
		coord:   coord,
		dirty:   dirty,
		eng:     eng,
		rt:      rt,
		shardID: shardID,
	}
	t.Cleanup(func() {
		if env.rt != nil && !env.rt.Closed() {
			_ = env.rt.Close()
		}
		if env.w != nil {
			_ = env.w.Close()
		}
	})
	return env
}

// 1. KV mode: VisibilityCommitOverlay + ApplyNeedsPersistedCommit.
func TestRuntimePrimaryKVVisibilityAndPersistedApply(t *testing.T) {
	env := newTestRuntimeEnv(t, 1, mapEngineConfig{Mode: VisibilityCommitOverlay}, func(c *RuntimeConfig) {
		c.DisableBackgroundApplier = true
		c.CommitTracking = true
	})

	// Stage write without committing yet.
	st, err := env.eng.StageOnly(env.rt, mapOp{Key: "k1", Val: "v1"})
	require.NoError(t, err)
	require.Equal(t, uint64(1), st.ID.LSN)
	require.Equal(t, uint64(1), st.ID.Term)
	require.Equal(t, uint64(0), st.ID.StageGen)

	// Uncommitted write must NOT be visible to reads.
	_, ok := env.eng.Get("k1")
	require.False(t, ok, "uncommitted write must not be visible")

	// Wait local durability so D covers LSN 1.
	require.NoError(t, env.w.WaitDurable(st.Append))

	// AdvanceCommit publishes C without running synchronous Apply.
	env.rt.AdvanceCommit(1)
	require.Equal(t, uint64(1), env.rt.CommittedLSN())
	require.Equal(t, uint64(0), env.rt.AppliedLSN(), "AdvanceCommit must not run synchronous Apply")
	require.Equal(t, uint64(0), env.rt.PersistedCommittedLSN(), "AdvanceCommit must perform zero disk I/O")

	// DirtySet must be marked.
	dirtyIDs := env.dirty.TakeDirty(nil)
	require.Contains(t, dirtyIDs, uint32(1))

	// KV Finish succeeds as soon as C covers LSN (even while A == 0).
	require.NoError(t, env.rt.Finish(context.Background(), st))
	val, ok := env.eng.Get("k1")
	require.True(t, ok, "KV committed overlay must make committed write visible before Apply")
	require.Equal(t, "v1", val)

	// StepApply in KV mode persists commit P first so A <= P always holds.
	progressed, needRetry, err := env.rt.StepApply(context.Background())
	require.NoError(t, err)
	require.True(t, progressed)
	require.False(t, needRetry)
	require.Equal(t, uint64(1), env.rt.PersistedCommittedLSN())
	require.Equal(t, uint64(1), env.rt.AppliedLSN())
	require.NoError(t, env.rt.Watermarks().CheckLSNOrder())
}

// 2. Queue mode: VisibilityApplied + AutoPersistInWAL.
func TestRuntimePrimaryQueueVisibilityAppliedAndAutoPersistInWAL(t *testing.T) {
	env := newTestRuntimeEnv(t, 2, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.CommitTracking = false
		c.AutoPersistInWAL = true
		c.ApplyNeedsPersistedCommit = false
	})

	// Block engine Apply to prove Finish NEVER acks before A covers LSN.
	blockCh := make(chan struct{})
	var closeBlockOnce sync.Once
	unblockApply := func() { closeBlockOnce.Do(func() { close(blockCh) }) }
	defer unblockApply()
	startedCh := make(chan struct{}, 1)
	env.eng.mu.Lock()
	env.eng.blockApplyCh = blockCh
	env.eng.applyStartedCh = startedCh
	env.eng.mu.Unlock()

	doneCh := make(chan error, 1)
	go func() {
		_, err := env.eng.Put(context.Background(), env.rt, mapOp{Key: "q1", Val: "job1"})
		doneCh <- err
	}()

	// Wait until Apply has started; C is already >= 1, A is still 0.
	<-startedCh
	require.Equal(t, uint64(1), env.rt.CommittedLSN())
	require.Equal(t, uint64(0), env.rt.AppliedLSN())

	// Queue read must NOT see uncommitted/unapplied write; Finish must NOT have returned.
	_, visible := env.eng.Get("q1")
	require.False(t, visible, "VisibilityApplied must not expose unapplied write")
	select {
	case err := <-doneCh:
		unblockApply()
		t.Fatalf("Finish acked before VisibilityApplied A covered LSN (err=%v)", err)
	case <-time.After(15 * time.Millisecond):
	}

	// Unblock Apply -> Finish acks, write is visible, and AutoPersistInWAL persisted P.
	unblockApply()
	require.NoError(t, <-doneCh)
	require.Equal(t, uint64(1), env.rt.AppliedLSN())
	require.Equal(t, uint64(1), env.rt.PersistedCommittedLSN(), "AutoPersistInWAL must persist commit in WAL batch")
	val, visible := env.eng.Get("q1")
	require.True(t, visible)
	require.Equal(t, "job1", val)
	require.NoError(t, env.rt.Watermarks().CheckLSNOrder())
}

// 3. Reversed ordering: Fence before vs after Commit, and Truncate + LSN reuse identity.
func TestRuntimeOutcomeKnownAndFenceVsCommitOrdering(t *testing.T) {
	t.Run("FenceBeforeCommitReturnsUnknownAndKeepsStaged", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 3, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.CommitTracking = true
		})

		st, err := env.eng.StageOnly(env.rt, mapOp{Key: "a", Val: "1"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st.Append))

		// Fence BEFORE commit.
		term, lastLSN, _, fErr := env.rt.Fence()
		require.NoError(t, fErr)
		require.Equal(t, uint64(1), term)
		require.Equal(t, uint64(1), lastLSN)
		require.Equal(t, uint64(1), env.rt.StageGen(), "Fence must bump stageGen")
		require.Equal(t, uint64(0), env.rt.ResetGen(), "Fence must NOT bump resetGen")
		require.Equal(t, 1, env.eng.StagedCount(), "Fence must keep staged records")

		// Finish returns ErrMutationOutcomeUnknown wrapping ErrFenced.
		finErr := env.rt.Finish(context.Background(), st)
		require.ErrorIs(t, finErr, ErrMutationOutcomeUnknown)
		require.ErrorIs(t, finErr, ErrFenced)
	})

	t.Run("FenceAfterCommitAndVisibleReturnsSuccessViaOutcomeKnown", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.CommitTracking = true
		})

		st, err := env.eng.StageOnly(env.rt, mapOp{Key: "a", Val: "2"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st.Append))

		// Commit and drain apply BEFORE Fence.
		env.rt.AdvanceCommit(1)
		require.NoError(t, env.rt.DrainApply(context.Background()))
		require.Equal(t, uint64(1), env.rt.AppliedLSN())

		// Fence now bumps stageGen (NOT resetGen).
		_, _, _, fErr := env.rt.Fence()
		require.NoError(t, fErr)

		// Finish recognizes outcomeKnown and returns nil!
		require.NoError(t, env.rt.Finish(context.Background(), st))
	})

	t.Run("TruncateAndLSNReuseNeverMatchesOldRecordID", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 5, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.CommitTracking = true
		})

		stOld, err := env.eng.StageOnly(env.rt, mapOp{Key: "k", Val: "old"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(stOld.Append))

		_, _, _, fErr := env.rt.Fence()
		require.NoError(t, fErr)

		// Truncate uncommitted LSN 1 back to anchor 0 in term 2.
		require.NoError(t, env.rt.Truncate(2, 0, 0))
		require.Equal(t, uint64(1), env.rt.ResetGen(), "Truncate must bump resetGen")
		require.Equal(t, uint64(2), env.rt.StageGen(), "Truncate must bump stageGen")
		require.Equal(t, 0, env.eng.StagedCount(), "Truncate must drop uncommitted staged records")

		// Unfence in term 2 and stage a new write at the SAME LSN 1.
		require.NoError(t, env.rt.Unfence(2))
		stNew, err := env.eng.StageOnly(env.rt, mapOp{Key: "k", Val: "new"})
		require.NoError(t, err)
		require.Equal(t, uint64(1), stNew.ID.LSN)
		require.Equal(t, uint64(2), stNew.ID.Term)
		require.NotEqual(t, stOld.ID, stNew.ID)

		require.NoError(t, env.w.WaitDurable(stNew.Append))
		env.rt.AdvanceCommit(1)
		require.NoError(t, env.rt.DrainApply(context.Background()))

		// New record finishes cleanly; old RecordID MUST NOT match the reused LSN 1!
		require.NoError(t, env.rt.Finish(context.Background(), stNew))
		oldErr := env.rt.Finish(context.Background(), stOld)
		require.ErrorIs(t, oldErr, ErrMutationOutcomeUnknown)
		delivered, _ := env.eng.OutcomeFor(stOld.ID)
		require.False(t, delivered, "old RecordID must never receive outcome from reused LSN")
	})
}

// 4. Follower path: AppendReplicated, mixed control/engine Admit, budget reject, PrefixHash, AdvanceCommit.
func TestRuntimeFollowerAppendReplicatedAndBudgetReject(t *testing.T) {
	var pressureCalls atomic.Int32
	p1 := encodeMapOps(mapOp{Key: "k1", Val: "v1"})
	p2 := encodeMapOps(mapOp{Key: "k2", Val: "v2"})

	// Budget holds exactly 1 record (len(p1) + 4 bytes).
	env := newTestRuntimeEnv(t, 6, mapEngineConfig{
		Mode:        VisibilityApplied,
		BudgetBytes: int64(len(p1) + 4),
	}, func(c *RuntimeConfig) {
		c.StartFenced = true
		c.DisableBackgroundApplier = true
		c.OnStagingPressure = func() { pressureCalls.Add(1) }
	})
	require.NoError(t, env.rt.UnfenceFollower(1))
	require.True(t, env.rt.ReplicaOnly())
	require.False(t, env.rt.Fenced())

	// Primary writes on follower must be rejected with ErrNotPrimary.
	_, err := env.rt.Stage(p1)
	require.ErrorIs(t, err, ErrNotPrimary)

	// Replicated record missing PrefixHash must be rejected before WAL append.
	err = env.rt.AppendReplicated([]wal.Record{{
		Type:    wal.RecKVOp,
		ShardID: 6,
		Term:    1,
		LSN:     1,
		Payload: p1,
	}})
	require.ErrorIs(t, err, wal.ErrPrefixHashMismatch)
	require.Equal(t, uint64(0), env.rt.DurableLSN())

	// Produce real prefix hashes from a primary WAL.
	pWALFS := sim.NewSimFS(sim.NewRand(999))
	pWAL, err := wal.Open(pWALFS, wal.WithClock(env.clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer pWAL.Close()

	sa1, err := pWAL.AppendStagedSync(wal.Record{Type: wal.RecKVOp, ShardID: 6, Term: 1, Payload: p1}, true)
	require.NoError(t, err)
	require.NoError(t, pWAL.WaitDurable(sa1))
	sa2, err := pWAL.AppendStagedSync(wal.Record{Type: wal.RecKVOp, ShardID: 6, Term: 1, Payload: p2}, true)
	require.NoError(t, err)
	require.NoError(t, pWAL.WaitDurable(sa2))

	rec1 := wal.Record{Type: wal.RecKVOp, ShardID: 6, Term: 1, LSN: sa1.LSN, PrefixHash: sa1.PrefixHash, Payload: p1}
	rec2 := wal.Record{Type: wal.RecKVOp, ShardID: 6, Term: 1, LSN: sa2.LSN, PrefixHash: sa2.PrefixHash, Payload: p2}

	// Admit rec1 succeeds and NEVER advances C.
	require.NoError(t, env.rt.AppendReplicated([]wal.Record{rec1}))
	require.Equal(t, uint64(1), env.rt.DurableLSN())
	require.Equal(t, uint64(0), env.rt.CommittedLSN(), "AppendReplicated must NEVER advance C")
	require.Equal(t, 1, env.eng.StagedCount())

	// Appending rec2 exceeds staging budget -> typed *OverloadError, WAL & C untouched, pressure woken.
	err = env.rt.AppendReplicated([]wal.Record{rec2})
	oe, ok := IsOverload(err)
	require.True(t, ok, "expected typed *OverloadError, got %v", err)
	require.Equal(t, OverloadOverlayBudget, oe.Reason)
	require.Equal(t, uint64(1), env.rt.DurableLSN(), "budget reject must not touch WAL")
	require.Equal(t, uint64(0), env.rt.CommittedLSN(), "budget reject must not advance C")
	require.GreaterOrEqual(t, pressureCalls.Load(), int32(1))

	// Mixed control/engine batch: Truncate to 0 frees rec1 in-batch so rec1' fits budget!
	mixedBatch := []wal.Record{
		{Type: wal.RecShardTruncate, ShardID: 6, Term: 2, LSN: 0, PrefixHash: 0},
		{Type: wal.RecKVOp, ShardID: 6, Term: 2, LSN: 1, PrefixHash: sa1.PrefixHash, Payload: p1},
	}
	admitted, admitErr := env.eng.Admit([]AdmitItem{
		{Kind: AdmitShardTruncate, LSN: 0, AnchorLSN: 0},
		{Kind: AdmitEngineRecord, LSN: 1, Payload: p1},
	})
	require.NoError(t, admitErr)
	require.True(t, admitted, "in-batch truncate must free dropped records from budget")
	_ = mixedBatch

	// AdvanceCommit caps strictly at DurableLSN (never > D) and does zero sync apply.
	env.rt.AdvanceCommit(99)
	require.Equal(t, uint64(1), env.rt.CommittedLSN(), "AdvanceCommit must cap at DurableLSN")
	require.Equal(t, uint64(0), env.rt.AppliedLSN())

	// Also prove AdvanceCommit never commits StagedLSN > DurableLSN when WAL is not flushed.
	env2 := newTestRuntimeEnv(t, 7, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.DisableBackgroundApplier = true
		c.CommitTracking = true
	})
	// Open a WAL with non-zero delay and non-autoSync so S > D briefly.
	env2.w.SetWALDelay(5 * time.Second)
	env2.coord.SetShardAutoSync(7, false)
	stUnflushed, err := env2.eng.StageOnly(env2.rt, mapOp{Key: "x", Val: "y"})
	require.NoError(t, err)
	require.Equal(t, uint64(1), env2.rt.StagedLSN())
	require.Equal(t, uint64(0), env2.rt.DurableLSN())
	env2.rt.AdvanceCommit(stUnflushed.ID.LSN)
	require.Equal(t, uint64(0), env2.rt.CommittedLSN(), "AdvanceCommit must cap at DurableLSN, never StagedLSN")
	require.NoError(t, env2.rt.Watermarks().CheckLSNOrder())
}

// 5. Truncate legality and reversed ordering with PartialApply.
func TestRuntimeTruncateOrderingsAndPartialApply(t *testing.T) {
	env := newTestRuntimeEnv(t, 8, mapEngineConfig{
		Mode:              VisibilityApplied,
		PartialApplyLimit: 1,
	}, func(c *RuntimeConfig) {
		c.DisableBackgroundApplier = true
		c.CommitTracking = true
	})

	// Stage 2 records: LSN 1 has 2 ops (will partially apply), LSN 2 uncommitted.
	st1, err := env.eng.StageOnly(env.rt, mapOp{Key: "k1", Val: "a"}, mapOp{Key: "k2", Val: "b"})
	require.NoError(t, err)
	require.NoError(t, env.w.WaitDurable(st1.Append))
	st2, err := env.eng.StageOnly(env.rt, mapOp{Key: "k3", Val: "c"})
	require.NoError(t, err)
	require.NoError(t, env.w.WaitDurable(st2.Append))

	// Truncate on unfenced primary must fail.
	err = env.rt.Truncate(1, 0, 0)
	require.ErrorIs(t, err, ErrFenced)

	// Commit LSN 1 only, then start partial apply on LSN 1.
	env.rt.AdvanceCommit(1)
	progressed, needRetry, err := env.rt.StepApply(context.Background())
	require.NoError(t, err)
	require.False(t, progressed)
	require.False(t, needRetry)
	require.Equal(t, uint64(0), env.rt.AppliedLSN(), "A must not advance past partial record")
	require.Equal(t, uint64(1), env.eng.PartialApplyLSN())

	// Fence primary before truncating.
	_, _, _, err = env.rt.Fence()
	require.NoError(t, err)

	// Truncate below C / partialApplyLSN (anchor 0 < 1) MUST be rejected.
	err = env.rt.Truncate(2, 0, 0)
	require.ErrorIs(t, err, wal.ErrTruncateBelowCommitted)
	require.Equal(t, uint64(1), env.eng.PartialApplyLSN(), "rejected truncate must preserve partial state")

	// Truncate below Staging.MinNonTruncatableLSN() (e.g. spilledThroughLSN=2 > WAL C=1)
	// MUST be rejected by Runtime.Truncate's minNonTruncatableLSN guard even though
	// WAL itself only knows C=1!
	env.eng.mu.Lock()
	env.eng.spilledThroughLSN = 2
	env.eng.mu.Unlock()
	err = env.rt.Truncate(2, 1, st1.Record.PrefixHash)
	require.ErrorIs(t, err, wal.ErrTruncateBelowCommitted, "Truncate must enforce Staging.MinNonTruncatableLSN()")
	env.eng.mu.Lock()
	env.eng.spilledThroughLSN = 0
	env.eng.mu.Unlock()

	// Truncate at legal anchor 1 (keeping LSN 1, dropping uncommitted LSN 2) succeeds!
	prevStageGen := env.rt.StageGen()
	prevResetGen := env.rt.ResetGen()
	require.NoError(t, env.rt.Truncate(2, 1, st1.Record.PrefixHash))
	require.Equal(t, prevStageGen+1, env.rt.StageGen())
	require.Equal(t, prevResetGen+1, env.rt.ResetGen())
	require.Equal(t, 1, env.eng.StagedCount(), "LSN 2 dropped, LSN 1 kept")
	require.Equal(t, uint64(1), env.rt.CommittedLSN())

	// Finish partial apply on LSN 1 -> both ops visible atomically.
	progressed, needRetry, err = env.rt.StepApply(context.Background())
	require.NoError(t, err)
	require.True(t, progressed)
	require.False(t, needRetry)
	require.Equal(t, uint64(1), env.rt.AppliedLSN())
	require.Equal(t, uint64(0), env.eng.PartialApplyLSN())
	v1, ok1 := env.eng.Get("k1")
	v2, ok2 := env.eng.Get("k2")
	require.True(t, ok1 && ok2)
	require.Equal(t, "a", v1)
	require.Equal(t, "b", v2)
}

// 6. All 5 engine behaviors: partial apply + checkpoint defer, NeedPersistedCommit + spill, multi-LSN batch coalescing.
func TestRuntimeApplyFiveBehaviors(t *testing.T) {
	t.Run("PartialApplyDefersCheckpointWithoutHealthLatch", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 10, mapEngineConfig{
			Mode:              VisibilityApplied,
			PartialApplyLimit: 1,
		}, func(c *RuntimeConfig) {
			c.DisableBackgroundApplier = true
		})

		st, err := env.eng.StageOnly(env.rt, mapOp{Key: "p1", Val: "v1"}, mapOp{Key: "p2", Val: "v2"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st.Append))
		env.rt.AdvanceCommit(1)

		// First step partially applies LSN 1.
		_, _, err = env.rt.StepApply(context.Background())
		require.NoError(t, err)
		require.Equal(t, uint64(0), env.rt.AppliedLSN())
		require.Equal(t, uint64(1), env.eng.PartialApplyLSN())

		// ReclaimWAL encounters CheckpointResult.Deferred -> returns nil, no health latch, F stays 1.
		require.NoError(t, env.rt.ReclaimWAL(context.Background()))
		require.NoError(t, env.rt.UnhealthyError())
		require.Equal(t, uint64(0), env.rt.CheckpointLSN())
		require.Equal(t, uint64(1), env.rt.ReclaimFloor())

		// Second step finishes LSN 1 -> now ReclaimWAL advances K=1, F=2.
		_, _, err = env.rt.StepApply(context.Background())
		require.NoError(t, err)
		require.Equal(t, uint64(1), env.rt.AppliedLSN())
		require.NoError(t, env.rt.ReclaimWAL(context.Background()))
		require.Equal(t, uint64(1), env.rt.CheckpointLSN())
		require.Equal(t, uint64(2), env.rt.ReclaimFloor())
	})

	t.Run("NeedPersistedCommitPersistsSpillsAndRetriesWithoutPoppingHead", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 11, mapEngineConfig{
			Mode:        VisibilityApplied,
			ArenaMaxOps: 1,
		}, func(c *RuntimeConfig) {
			c.DisableBackgroundApplier = true
		})

		st1, err := env.eng.StageOnly(env.rt, mapOp{Key: "k1", Val: "1"})
		require.NoError(t, err)
		st2, err := env.eng.StageOnly(env.rt, mapOp{Key: "k2", Val: "2"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st2.Append))
		_ = st1

		env.rt.AdvanceCommit(2)

		// First step applies LSN 1 (fills arenaHotOps=1).
		progressed, needRetry, err := env.rt.StepApply(context.Background())
		require.NoError(t, err)
		require.True(t, progressed)
		require.False(t, needRetry)
		require.Equal(t, uint64(1), env.rt.AppliedLSN())
		require.Equal(t, uint64(0), env.rt.PersistedCommittedLSN())

		// Second step hits ArenaMaxOps -> NeedPersistedCommit -> persists P=2 ->
		// SetPersistedCommitLSN -> SpillForHeadroom -> retries without popping head -> applies LSN 2!
		progressed, needRetry, err = env.rt.StepApply(context.Background())
		require.NoError(t, err)
		require.True(t, progressed)
		require.False(t, needRetry)
		require.Equal(t, uint64(2), env.rt.PersistedCommittedLSN())
		require.Equal(t, uint64(2), env.rt.AppliedLSN())
		require.Equal(t, 1, env.eng.spillCount)
		v2, ok := env.eng.Get("k2")
		require.True(t, ok)
		require.Equal(t, "2", v2)
	})

	t.Run("MultiLSNBatchApplyCoalescesSameKeyWrites", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 12, mapEngineConfig{
			Mode:         VisibilityApplied,
			BatchMaxLSNs: 4,
		}, func(c *RuntimeConfig) {
			c.DisableBackgroundApplier = true
		})

		s1, err := env.eng.StageOnly(env.rt, mapOp{Key: "hot", Val: "v1"})
		require.NoError(t, err)
		s2, err := env.eng.StageOnly(env.rt, mapOp{Key: "hot", Val: "v2"})
		require.NoError(t, err)
		s3, err := env.eng.StageOnly(env.rt, mapOp{Key: "hot", Val: "v3"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(s3.Append))

		env.rt.AdvanceCommit(3)
		progressed, needRetry, err := env.rt.StepApply(context.Background())
		require.NoError(t, err)
		require.True(t, progressed)
		require.False(t, needRetry)
		require.Equal(t, uint64(3), env.rt.AppliedLSN())
		require.Equal(t, 1, env.eng.applyBatchCount, "all 3 LSNs must apply in a single batch")
		require.Equal(t, 2, env.eng.applyCoalescedWrites, "3 writes to same key must coalesce 2 overwrites")

		val, ok := env.eng.Get("hot")
		require.True(t, ok)
		require.Equal(t, "v3", val)

		// All 3 RecordIDs must have published outcomes.
		for _, s := range []Staged{s1, s2, s3} {
			delivered, outErr := env.eng.OutcomeFor(s.ID)
			require.True(t, delivered, "outcome must be delivered for %s", s.ID)
			require.NoError(t, outErr)
		}
	})
}

// 7. Error classification, transient retry without health latch, fatal stops apply & reclaim.
func TestRuntimeErrorClassificationAndHealthLatch(t *testing.T) {
	t.Run("TransientRetriesWithSimClockNeverLatchesHealthAndClearsStall", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 20, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.ApplierMinBackoff = 10 * time.Millisecond
			c.ApplierMaxBackoff = 40 * time.Millisecond
			c.StalledThreshold = 3
		})

		// Queue 60 transient apply failures!
		env.eng.mu.Lock()
		for range 60 {
			env.eng.applyErrQueue = append(env.eng.applyErrQueue, errMapTransient)
		}
		env.eng.mu.Unlock()

		st, err := env.eng.StageOnly(env.rt, mapOp{Key: "t1", Val: "ok"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st.Append))
		env.rt.AdvanceCommit(1)

		// Drive SimClock until ApplyStalled latches during the transient burst.
		sawStalled := false
		for i := 0; i < 120; i++ {
			env.clk.Advance(50 * time.Millisecond)
			time.Sleep(1 * time.Millisecond)
			if env.rt.ApplyStalled() {
				sawStalled = true
			}
			require.NoError(t, env.rt.UnhealthyError(), "transient errors must NEVER latch UnhealthyError")
			if env.rt.AppliedLSN() == 1 {
				break
			}
		}
		require.True(t, sawStalled, "ApplyStalled must report true during sustained transient errors")
		require.Equal(t, uint64(1), env.rt.AppliedLSN(), "applier must succeed once transient errors clear")
		require.False(t, env.rt.ApplyStalled(), "ApplyStalled must clear once apply succeeds")
		require.NoError(t, env.rt.UnhealthyError())
	})

	t.Run("ValidationAndDeferredNeverLatchHealth", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 21, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.DisableBackgroundApplier = true
		})

		// Read validation error never latches health.
		require.Equal(t, ClassCallerValidation, env.rt.RecordReadError(errMapValidation))
		require.NoError(t, env.rt.UnhealthyError())

		// Unclassified read error defaults to ClassCallerValidation (never latches health).
		require.Equal(t, ClassCallerValidation, env.rt.RecordReadError(errors.New("unclassified read err")))
		require.NoError(t, env.rt.UnhealthyError())

		// Explicit fatal read error DOES latch health.
		require.Equal(t, ClassFatalStorage, env.rt.RecordReadError(errMapFatalStorage))
		require.ErrorIs(t, env.rt.UnhealthyError(), errMapFatalStorage)
	})

	t.Run("FatalApplyLatchesHealthStopsApplyAndReclaimNeverClearsHealth", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 22, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.DisableBackgroundApplier = true
		})

		st1, err := env.eng.StageOnly(env.rt, mapOp{Key: "f1", Val: "v1"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st1.Append))
		env.rt.AdvanceCommit(1)

		// Inject one fatal error on Apply.
		env.eng.mu.Lock()
		env.eng.applyErrQueue = []error{errMapFatalStorage}
		env.eng.mu.Unlock()

		_, needRetry, applyErr := env.rt.StepApply(context.Background())
		require.ErrorIs(t, applyErr, errMapFatalStorage)
		require.False(t, needRetry, "fatal error must never be retried")
		require.ErrorIs(t, env.rt.UnhealthyError(), errMapFatalStorage)
		require.Equal(t, uint64(0), env.rt.AppliedLSN())

		// Subsequent StepApply MUST NOT invoke engine Apply (FatalStopsApply).
		_, _, err2 := env.rt.StepApply(context.Background())
		require.ErrorIs(t, err2, errMapFatalStorage)
		require.Equal(t, uint64(0), env.rt.AppliedLSN(), "Apply must remain stopped permanently after fatal error")

		// ReclaimWAL MUST refuse to run and NEVER clear healthErr.
		recErr := env.rt.ReclaimWAL(context.Background())
		require.ErrorIs(t, recErr, errMapFatalStorage)
		require.ErrorIs(t, env.rt.UnhealthyError(), errMapFatalStorage)

		// Stage MUST also reject writes when unhealthy.
		_, stageErr := env.rt.Stage(encodeMapOps(mapOp{Key: "f2", Val: "v2"}))
		require.ErrorIs(t, stageErr, errMapFatalStorage)
	})
}

// 8. Fence / Unfence / UnfenceFollower / EscalateStuckFenced / WipeForInstall races & reversed orderings.
func TestRuntimeFenceUnfenceEscalateAndWipeRaces(t *testing.T) {
	t.Run("UnfenceFollowerNeverOpensPrimaryStageWindow", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 30, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.StartFenced = true
		})

		var stop atomic.Bool
		var slipped atomic.Int32
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			payload := encodeMapOps(mapOp{Key: "race", Val: "bad"})
			for !stop.Load() {
				if _, err := env.rt.Stage(payload); err == nil {
					slipped.Add(1)
				}
			}
		}()

		for term := uint64(2); term <= 20; term++ {
			require.NoError(t, env.rt.UnfenceFollower(term))
			_, _, _, err := env.rt.Fence()
			require.NoError(t, err)
		}
		stop.Store(true)
		wg.Wait()
		require.Equal(t, int32(0), slipped.Load(), "primary Stage must never slip through UnfenceFollower")
	})

	t.Run("EscalateStuckFencedRunsOffUnfenceMuAndBlocksConcurrentUnfenceAndBarrier", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 31, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.DisableBackgroundApplier = true
		})

		// Commit, apply, persist, and checkpoint so P > 0 and R > 0 on disk!
		st, err := env.eng.StageOnly(env.rt, mapOp{Key: "k", Val: "v"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st.Append))
		env.rt.AdvanceCommit(1)
		require.NoError(t, env.rt.DrainApply(context.Background()))
		require.NoError(t, env.rt.PersistCommit(1))
		require.NoError(t, env.rt.ReclaimWAL(context.Background()))
		_, err = env.coord.Reclaim(0)
		require.NoError(t, err)

		preP := env.rt.PersistedCommittedLSN()
		preR := env.rt.ReplayStartLSN()
		require.Equal(t, uint64(1), preP)
		require.Equal(t, uint64(2), preR)

		_, _, _, err = env.rt.Fence()
		require.NoError(t, err)

		// Pause inside WriteInstallMarker to verify Unfence / UnfenceFollower / AppendTermBarrier
		// block cleanly off unfenceMu and observe NeedsCatchup once escalation completes!
		inMarker := make(chan struct{})
		releaseMarker := make(chan struct{})
		env.eng.mu.Lock()
		env.eng.onWriteMarkerHook = func() {
			close(inMarker)
			<-releaseMarker
		}
		env.eng.mu.Unlock()

		escDone := make(chan bool, 1)
		go func() {
			ok, escErr := env.rt.EscalateStuckFenced()
			require.NoError(t, escErr)
			escDone <- ok
		}()

		<-inMarker

		// Launch concurrent Unfence, UnfenceFollower, and AppendTermBarrier while marker write is in flight.
		unfenceErrCh := make(chan error, 1)
		followerErrCh := make(chan error, 1)
		barrierErrCh := make(chan error, 1)
		go func() { unfenceErrCh <- env.rt.Unfence(2) }()
		go func() { followerErrCh <- env.rt.UnfenceFollower(2) }()
		go func() { _, bErr := env.rt.AppendTermBarrier(2); barrierErrCh <- bErr }()

		// Give goroutines a moment to enter waitEscalationLocked.
		time.Sleep(10 * time.Millisecond)
		close(releaseMarker)

		require.True(t, <-escDone)
		require.ErrorIs(t, <-unfenceErrCh, ErrNeedsCatchup)
		require.ErrorIs(t, <-followerErrCh, ErrNeedsCatchup)
		require.ErrorIs(t, <-barrierErrCh, ErrNeedsCatchup)

		// Verify ForgetShard cleared ONLY F=0 and WALRegistered=false while PRESERVING P and R!
		w := env.rt.Watermarks()
		require.False(t, w.WALRegistered)
		require.Equal(t, uint64(0), w.F)
		require.Equal(t, preP, w.P, "ForgetShard must preserve on-disk P")
		require.Equal(t, preR, w.R, "ForgetShard must preserve on-disk R")
		require.NoError(t, w.CheckLSNOrder())

		hasMarker, mErr := env.eng.HasInstallMarker()
		require.NoError(t, mErr)
		require.True(t, hasMarker, "install marker must be durable before ForgetShard")
	})

	t.Run("EscalateStuckFencedIndeterminateLatchesCatchupWithoutForgetShard", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 32, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.StartFenced = true
		})

		env.eng.mu.Lock()
		env.eng.writeMarkerErr = ErrInstallMarkerIndeterminate
		env.eng.mu.Unlock()

		escalated, err := env.rt.EscalateStuckFenced()
		require.ErrorIs(t, err, ErrInstallMarkerIndeterminate)
		require.False(t, escalated)
		require.True(t, env.rt.NeedsCatchup(), "indeterminate marker must latch NeedsCatchup")
		require.True(t, env.rt.Fenced(), "indeterminate marker must keep shard fenced")
		require.True(t, env.rt.WALRegistered(), "indeterminate marker must NEVER call ForgetShard")
		require.NotEqual(t, uint64(0), env.rt.ReclaimFloor())
		require.ErrorIs(t, env.rt.Unfence(2), ErrNeedsCatchup)
	})

	t.Run("WipeForInstallRacingWithUnfenceAndIndeterminateMarker", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 33, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.StartFenced = true
		})

		// Indeterminate marker error in WipeForInstall MUST still latch needsCatchup + fence.
		env.eng.mu.Lock()
		env.eng.writeMarkerErr = ErrInstallMarkerIndeterminate
		env.eng.mu.Unlock()

		err := env.rt.WipeForInstall()
		require.ErrorIs(t, err, ErrInstallMarkerIndeterminate)
		require.True(t, env.rt.NeedsCatchup())
		require.True(t, env.rt.Fenced())
		require.False(t, env.rt.Installing())
		require.ErrorIs(t, env.rt.Unfence(2), ErrNeedsCatchup)
	})
}

// 9. ReclaimWAL guards (Fence/Truncate race mid-checkpoint) and live WAL pins.
func TestRuntimeReclaimGuardsAndPins(t *testing.T) {
	env := newTestRuntimeEnv(t, 40, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.DisableBackgroundApplier = true
	})

	st1, err := env.eng.StageOnly(env.rt, mapOp{Key: "a", Val: "1"})
	require.NoError(t, err)
	st2, err := env.eng.StageOnly(env.rt, mapOp{Key: "b", Val: "2"})
	require.NoError(t, err)
	require.NoError(t, env.w.WaitDurable(st2.Append))
	_ = st1

	env.rt.AdvanceCommit(2)
	require.NoError(t, env.rt.DrainApply(context.Background()))

	// Pin WAL at LSN 1 -> ReclaimWAL advances K=2 but F must stay bounded by pin (F <= 1)!
	unpin := env.rt.PinWAL(1)
	require.NoError(t, env.rt.ReclaimWAL(context.Background()))
	require.Equal(t, uint64(2), env.rt.CheckpointLSN())
	require.Equal(t, uint64(1), env.rt.ReclaimFloor(), "live pin must hold F <= pinLSN")
	unpin()

	// Without pin, ReclaimWAL advances F to K + 1 = 3.
	require.NoError(t, env.rt.ReclaimWAL(context.Background()))
	require.Equal(t, uint64(3), env.rt.ReclaimFloor())

	// Stage+commit+apply LSN 3, then inject a Fence inside Engine.Checkpoint -> ReclaimWAL must abort stale without advancing F!
	st3, err := env.eng.StageOnly(env.rt, mapOp{Key: "c", Val: "3"})
	require.NoError(t, err)
	require.NoError(t, env.w.WaitDurable(st3.Append))
	env.rt.AdvanceCommit(3)
	require.NoError(t, env.rt.DrainApply(context.Background()))

	env.eng.mu.Lock()
	env.eng.onCheckpointHook = func() {
		_, _, _, _ = env.rt.Fence()
	}
	env.eng.mu.Unlock()

	require.NoError(t, env.rt.ReclaimWAL(context.Background()))
	require.Equal(t, uint64(3), env.rt.ReclaimFloor(), "ReclaimWAL must NOT advance F after concurrent Fence")
}

// 10. Recovery coverage checks in exact order, uncommitted suffix staged, initial F = R / K+1.
func TestRuntimeRecoveryCoverageAndInitialFloor(t *testing.T) {
	t.Run("InitialFloorMatchesKPlus1WhenR0AndRWhenRPositive", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		walFS := sim.NewSimFS(sim.NewRand(501))
		engFS := sim.NewSimFS(sim.NewRand(502))

		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		eng := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})

		rt, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:                  50,
			Engine:                   eng,
			WAL:                      w,
			WALCoord:                 coord,
			Clock:                    clk,
			CommitTracking:           true,
			DisableBackgroundApplier: true,
		})
		require.NoError(t, err)
		// Fresh open: K=0, R=0 -> F MUST be K+1 = 1 (never 0!).
		require.Equal(t, uint64(1), rt.ReclaimFloor())
		safe, reg := coord.EffectiveSafeLSN(50)
		require.True(t, reg)
		require.Equal(t, uint64(1), safe)

		// Stage 2 records: commit & persist LSN 1, leave LSN 2 uncommitted!
		s1, err := eng.StageOnly(rt, mapOp{Key: "committed", Val: "yes"})
		require.NoError(t, err)
		s2, err := eng.StageOnly(rt, mapOp{Key: "uncommitted", Val: "no"})
		require.NoError(t, err)
		require.NoError(t, w.WaitDurable(s2.Append))
		_ = s1
		rt.AdvanceCommit(1)
		require.NoError(t, rt.DrainApply(context.Background()))
		require.NoError(t, rt.PersistCommit(1))
		require.NoError(t, rt.ReclaimWAL(context.Background()))
		_, err = coord.Reclaim(0) // persists R = 2 into wal.ckpt
		require.NoError(t, err)

		require.NoError(t, rt.Close())
		require.NoError(t, w.Close())

		// Reopen: K=1, P=1, R=2, D=2 -> C=1, A=1, LSN 2 stays staged & unapplied, F=R=2!
		w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer w2.Close()
		coord2 := wal.NewNodeWALCoordinator(w2, clk)
		eng2 := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})
		rt2, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:                  50,
			Engine:                   eng2,
			WAL:                      w2,
			WALCoord:                 coord2,
			Clock:                    clk,
			CommitTracking:           true,
			DisableBackgroundApplier: true,
		})
		require.NoError(t, err)
		defer rt2.Close()

		require.Equal(t, uint64(1), rt2.CheckpointLSN())
		require.Equal(t, uint64(1), rt2.CommittedLSN())
		require.Equal(t, uint64(1), rt2.AppliedLSN(), "uncommitted suffix (C, D] must NOT be applied on recovery")
		require.Equal(t, uint64(2), rt2.DurableLSN())
		require.Equal(t, uint64(2), rt2.ReplayStartLSN())
		require.Equal(t, uint64(2), rt2.ReclaimFloor(), "F must equal R when R > 0")
		require.Equal(t, 1, eng2.StagedCount(), "uncommitted LSN 2 must remain staged")
		_, hasUncommitted := eng2.Get("uncommitted")
		require.False(t, hasUncommitted)
		require.NoError(t, rt2.Watermarks().CheckLSNOrder())

		// Also verify InitialFloor(K > 0, R == 0) == K + 1 (NOT 1) on real reopen!
		walFS3 := sim.NewSimFS(sim.NewRand(503))
		engFS3 := sim.NewSimFS(sim.NewRand(504))
		w3, err := wal.Open(walFS3, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord3 := wal.NewNodeWALCoordinator(w3, clk)
		eng3 := newMapEngine(mapEngineConfig{FS: engFS3, Mode: VisibilityApplied})
		rt3, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:                  51,
			Engine:                   eng3,
			WAL:                      w3,
			WALCoord:                 coord3,
			Clock:                    clk,
			CommitTracking:           false,
			AutoPersist:              true,
			DisableBackgroundApplier: true,
		})
		require.NoError(t, err)
		for i := 1; i <= 2; i++ {
			st, sErr := eng3.StageOnly(rt3, mapOp{Key: fmt.Sprintf("k%d", i), Val: "v"})
			require.NoError(t, sErr)
			require.NoError(t, w3.WaitDurable(st.Append))
			rt3.AdvanceCommit(st.ID.LSN)
			require.NoError(t, rt3.PersistCommit(st.ID.LSN))
			require.NoError(t, rt3.DrainApply(context.Background()))
		}
		// Checkpoint engine to K=2 WITHOUT running coord.Reclaim (so R stays 0 on disk!).
		kCkpt, err := rt3.Checkpoint(context.Background(), true)
		require.NoError(t, err)
		require.Equal(t, uint64(2), kCkpt)
		require.Equal(t, uint64(0), w3.Checkpoint(51))
		require.NoError(t, rt3.Close())
		require.NoError(t, w3.Close())

		w4, err := wal.Open(walFS3, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer w4.Close()
		coord4 := wal.NewNodeWALCoordinator(w4, clk)
		eng4 := newMapEngine(mapEngineConfig{FS: engFS3, Mode: VisibilityApplied})
		rt4, err := OpenRuntime(context.Background(), RuntimeConfig{
			ShardID:                  51,
			Engine:                   eng4,
			WAL:                      w4,
			WALCoord:                 coord4,
			Clock:                    clk,
			CommitTracking:           true,
			DisableBackgroundApplier: true,
		})
		require.NoError(t, err)
		defer rt4.Close()
		require.Equal(t, uint64(2), rt4.CheckpointLSN())
		require.Equal(t, uint64(0), rt4.ReplayStartLSN())
		require.Equal(t, uint64(3), rt4.ReclaimFloor(), "F must be K+1=3 when K=2 and R=0 (never 1)")
	})

	t.Run("QuarantineWhenKAheadOfDOrWALEmptyWithData", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			ckptLSN  uint64
			walCount int
		}{
			{name: "KAheadOfD", ckptLSN: 5, walCount: 2},
			{name: "WALEmptyWithLocalData", ckptLSN: 3, walCount: 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
				walFS := sim.NewSimFS(sim.NewRand(601))
				engFS := sim.NewSimFS(sim.NewRand(602))

				// Write durable checkpoint at ckptLSN directly on engFS.
				require.NoError(t, writeJSONAtomic(engFS, mapCkptFileName, mapCkptTmpName, mapCkptFile{
					CoveredLSN: tc.ckptLSN,
					Data:       map[string]string{"k": "v"},
				}))

				w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
				require.NoError(t, err)
				defer w.Close()
				for i := 0; i < tc.walCount; i++ {
					sa, aErr := w.AppendStagedSync(wal.Record{
						Type:    wal.RecKVOp,
						ShardID: 51,
						Term:    1,
						Payload: encodeMapOps(mapOp{Key: "k", Val: "v"}),
					}, true)
					require.NoError(t, aErr)
					require.NoError(t, w.WaitDurable(sa))
				}

				coord := wal.NewNodeWALCoordinator(w, clk)
				eng := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})
				rt, err := OpenRuntime(context.Background(), RuntimeConfig{
					ShardID:                  51,
					Engine:                   eng,
					WAL:                      w,
					WALCoord:                 coord,
					Clock:                    clk,
					DisableBackgroundApplier: true,
				})
				require.NoError(t, err)
				defer rt.Close()

				require.True(t, rt.NeedsCatchup(), "quarantine must latch NeedsCatchup")
				require.True(t, rt.Fenced())
				require.False(t, rt.WALRegistered())
				require.Equal(t, uint64(0), rt.ReclaimFloor())
				require.Equal(t, 1, eng.quarantineCount, "QuarantineLocal must have run")
				hasIM, _ := eng.HasInstallMarker()
				require.True(t, hasIM)
			})
		}
	})

	t.Run("MissingWALPrefixWipesAndLatchesNeedsCatchup", func(t *testing.T) {
		// Case A: R > K + 1 (WAL checkpoint at 5 while engine K=1, D=5).
		t.Run("ReplayStartExceedsKPlus1", func(t *testing.T) {
			clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
			walFS := sim.NewSimFS(sim.NewRand(701))
			engFS := sim.NewSimFS(sim.NewRand(702))

			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			defer w.Close()
			for i := 1; i <= 5; i++ {
				sa, aErr := w.AppendStagedSync(wal.Record{
					Type:    wal.RecKVOp,
					ShardID: 52,
					Term:    1,
					Payload: encodeMapOps(mapOp{Key: "k", Val: fmt.Sprintf("v%d", i)}),
				}, true)
				require.NoError(t, aErr)
				require.NoError(t, w.WaitDurable(sa))
			}
			require.NoError(t, w.PersistCommittedLSN(52, 5))
			require.NoError(t, w.SetCheckpoint(52, 5)) // R = 5

			// Engine checkpoint only at K = 1 (< R-1 = 4).
			require.NoError(t, writeJSONAtomic(engFS, mapCkptFileName, mapCkptTmpName, mapCkptFile{
				CoveredLSN: 1,
				Data:       map[string]string{"k": "v1"},
			}))

			coord := wal.NewNodeWALCoordinator(w, clk)
			eng := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})
			rt, err := OpenRuntime(context.Background(), RuntimeConfig{
				ShardID:                  52,
				Engine:                   eng,
				WAL:                      w,
				WALCoord:                 coord,
				Clock:                    clk,
				DisableBackgroundApplier: true,
			})
			require.NoError(t, err)
			defer rt.Close()

			require.True(t, rt.NeedsCatchup(), "R > K+1 must latch NeedsCatchup")
			require.True(t, rt.Fenced())
			require.Equal(t, uint64(0), rt.AppliedLSN())
			require.Equal(t, 0, eng.quarantineCount, "missing prefix wipes without quarantining")
		})

		// Case B: resetAnchor > K.
		t.Run("ResetAnchorExceedsK", func(t *testing.T) {
			clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
			walFS := sim.NewSimFS(sim.NewRand(703))
			engFS := sim.NewSimFS(sim.NewRand(704))

			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			defer w.Close()
			require.NoError(t, w.AppendShardReset(53, 1, 4, 12345))

			coord := wal.NewNodeWALCoordinator(w, clk)
			eng := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})
			rt, err := OpenRuntime(context.Background(), RuntimeConfig{
				ShardID:                  53,
				Engine:                   eng,
				WAL:                      w,
				WALCoord:                 coord,
				Clock:                    clk,
				DisableBackgroundApplier: true,
			})
			require.NoError(t, err)
			defer rt.Close()

			require.True(t, rt.NeedsCatchup(), "resetAnchor > K must latch NeedsCatchup")
			require.True(t, rt.Fenced())
		})
	})
}

// 11. Snapshot install lifecycle & health clearing (including shared-WAL halt preservation).
func TestRuntimeSnapshotInstallAndHealthClearing(t *testing.T) {
	t.Run("HealthClearsOnlyAtInstallCompleteAfterCutVerifyAndMarkerRemoval", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 60, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.DisableBackgroundApplier = true
		})

		// Latch shard-local fatal health error.
		env.eng.mu.Lock()
		env.eng.applyErrQueue = []error{errMapFatalStorage}
		env.eng.mu.Unlock()
		st, err := env.eng.StageOnly(env.rt, mapOp{Key: "x", Val: "1"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st.Append))
		env.rt.AdvanceCommit(1)
		_, _, err = env.rt.StepApply(context.Background())
		require.ErrorIs(t, err, errMapFatalStorage)
		require.ErrorIs(t, env.rt.UnhealthyError(), errMapFatalStorage)

		// WipeForInstall MUST NOT clear healthErr!
		require.NoError(t, env.rt.WipeForInstall())
		require.True(t, env.rt.NeedsCatchup())
		require.True(t, env.rt.Installing())
		require.ErrorIs(t, env.rt.UnhealthyError(), errMapFatalStorage, "WipeForInstall must NOT clear healthErr")
		hasIM, _ := env.eng.HasInstallMarker()
		require.True(t, hasIM)

		// Bad cut MUST fail ResetFromSnapshot while keeping marker, needsCatchup, and healthErr intact!
		require.NoError(t, env.eng.StageSnapshotFiles(5, map[string]string{"snap": "ok"}, false))
		err = env.rt.ResetFromSnapshot(context.Background(), 2, 5, 777)
		require.ErrorIs(t, err, errMapBadCut)
		require.True(t, env.rt.NeedsCatchup())
		require.ErrorIs(t, env.rt.UnhealthyError(), errMapFatalStorage, "failed cut verify must keep healthErr latched")
		hasIM, _ = env.eng.HasInstallMarker()
		require.True(t, hasIM, "install marker must outlive failed cut verification")

		// Mismatched LSN MUST fail ResetFromSnapshot while keeping marker and healthErr intact!
		require.NoError(t, env.eng.StageSnapshotFiles(4, map[string]string{"snap": "wrong"}, true))
		err = env.rt.ResetFromSnapshot(context.Background(), 2, 5, 777)
		require.Error(t, err)
		require.True(t, env.rt.NeedsCatchup())
		require.ErrorIs(t, env.rt.UnhealthyError(), errMapFatalStorage)
		hasIM, _ = env.eng.HasInstallMarker()
		require.True(t, hasIM)

		// Valid snapshot install completes -> marker removed, WAL registered at F=6, healthErr cleared!
		require.NoError(t, env.eng.StageSnapshotFiles(5, map[string]string{"snap": "good"}, true))
		require.NoError(t, env.rt.ResetFromSnapshot(context.Background(), 2, 5, 777))
		require.NoError(t, env.rt.UnhealthyError(), "completed install must clear shard-local healthErr")
		require.False(t, env.rt.NeedsCatchup())
		require.False(t, env.rt.Installing())
		require.True(t, env.rt.WALRegistered())
		require.Equal(t, uint64(5), env.rt.CheckpointLSN())
		require.Equal(t, uint64(5), env.rt.AppliedLSN())
		require.Equal(t, uint64(5), env.rt.CommittedLSN())
		require.Equal(t, uint64(6), env.rt.ReclaimFloor())
		hasIM, _ = env.eng.HasInstallMarker()
		require.False(t, hasIM)
		val, ok := env.eng.Get("snap")
		require.True(t, ok)
		require.Equal(t, "good", val)
		require.NoError(t, env.rt.Watermarks().CheckLSNOrder())
	})

	t.Run("SharedWALHaltNeverClearedByShardInstall", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 61, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.DisableBackgroundApplier = true
		})

		// Inject a disk write error to halt the shared WAL.
		env.walFS.InjectWriteError(sim.ErrInjectedIO, 100)
		_, err := env.rt.Stage(encodeMapOps(mapOp{Key: "a", Val: "1"}))
		if err == nil {
			_ = env.rt.FlushWAL()
		}
		// Ensure WAL is halted.
		if !env.w.Halted() {
			_, _ = env.w.AppendSync(wal.Record{Type: wal.RecKVOp, ShardID: 61, Term: 1, Payload: encodeMapOps(mapOp{Key: "a", Val: "2"})})
		}
		require.True(t, env.w.Halted(), "shared WAL must be halted")
		require.ErrorIs(t, env.rt.UnhealthyError(), ErrWALHalted)

		// Even if we attempt WipeForInstall + ResetFromSnapshot (or even after clearHealthErrOnInstallComplete),
		// shared-WAL halt MUST remain unhealthy!
		env.rt.clearHealthErrOnInstallComplete()
		require.ErrorIs(t, env.rt.UnhealthyError(), ErrWALHalted, "shared-WAL halt must NEVER be cleared by one shard")
	})
}

// 12. Close while applier, transient retry, ReclaimWAL, and WithEngine are active.
func TestRuntimeCloseWhileActive(t *testing.T) {
	env := newTestRuntimeEnv(t, 70, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.ApplierMinBackoff = 5 * time.Millisecond
		c.ApplierMaxBackoff = 20 * time.Millisecond
	})

	// Queue transient errors so background applier is actively retrying.
	env.eng.mu.Lock()
	for range 20 {
		env.eng.applyErrQueue = append(env.eng.applyErrQueue, errMapTransient)
	}
	env.eng.mu.Unlock()

	st, err := env.eng.StageOnly(env.rt, mapOp{Key: "k", Val: "v"})
	require.NoError(t, err)
	require.NoError(t, env.w.WaitDurable(st.Append))
	env.rt.AdvanceCommit(1)

	// Hold an active WithEngine call briefly while Close starts.
	inOp := make(chan struct{})
	releaseOp := make(chan struct{})
	opDone := make(chan error, 1)
	go func() {
		opDone <- env.rt.WithEngine(func(_ Engine) error {
			close(inOp)
			<-releaseOp
			return nil
		})
	}()
	<-inOp

	// Launch Close concurrently with active WithEngine and background applier retries.
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- env.rt.Close()
	}()

	time.Sleep(10 * time.Millisecond)
	close(releaseOp)

	require.NoError(t, <-opDone)
	require.NoError(t, <-closeDone)
	require.True(t, env.rt.Closed())
	require.Equal(t, 0, env.eng.applyCallsAfterClose, "Apply must never run after Engine.Close()")
}

// 13. Crash at every hit sim.BuggifyYield("shard.*") point + reopen matches committed WAL prefix.
func TestRuntimeCrashAtEveryBuggifyPoint(t *testing.T) {
	for _, mode := range []VisibilityMode{VisibilityCommitOverlay, VisibilityApplied} {
		t.Run(mode.String(), func(t *testing.T) {
			runWorkload := func(crashAtPoint string) (points []string, walFS *sim.SimFS, engFS *sim.SimFS, clk *sim.SimClock) {
				clk = sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
				walFS = sim.NewSimFS(sim.NewRand(801))
				engFS = sim.NewSimFS(sim.NewRand(802))

				var (
					mu      sync.Mutex
					seen    = make(map[string]struct{})
					crashed atomic.Bool
				)
				sim.SetPointHook(func(point string) {
					mu.Lock()
					if _, ok := seen[point]; !ok {
						seen[point] = struct{}{}
						points = append(points, point)
					}
					mu.Unlock()
					if crashAtPoint != "" && point == crashAtPoint && crashed.CompareAndSwap(false, true) {
						walFS.Crash(sim.PowerLossDropAll)
						engFS.Crash(sim.PowerLossDropAll)
					}
				})
				defer sim.SetPointHook(nil)

				w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
				require.NoError(t, err)
				coord := wal.NewNodeWALCoordinator(w, clk)
				eng := newMapEngine(mapEngineConfig{FS: engFS, Mode: mode})
				rt, err := OpenRuntime(context.Background(), RuntimeConfig{
					ShardID:                   80,
					Engine:                    eng,
					WAL:                       w,
					WALCoord:                  coord,
					Clock:                     clk,
					VisibilityMode:            mode,
					ApplyNeedsPersistedCommit: mode == VisibilityCommitOverlay,
					CommitTracking:            false,
					AutoPersist:               true,
					DisableBackgroundApplier:  true,
				})
				if err != nil {
					_ = w.Close()
					return points, walFS, engFS, clk
				}

				for i := 1; i <= 3; i++ {
					st, sErr := eng.StageOnly(rt, mapOp{Key: fmt.Sprintf("k%d", i), Val: fmt.Sprintf("v%d", i)})
					if sErr != nil {
						break
					}
					if wErr := w.WaitDurable(st.Append); wErr != nil {
						break
					}
					rt.AdvanceCommit(st.ID.LSN)
					if pErr := rt.PersistCommit(st.ID.LSN); pErr != nil {
						break
					}
					if dErr := rt.DrainApply(context.Background()); dErr != nil {
						break
					}
					if i == 2 {
						_ = rt.ReclaimWAL(context.Background())
						_, _ = coord.Reclaim(0)
					}
				}
				_ = rt.Close()
				_ = w.Close()
				return points, walFS, engFS, clk
			}

			// First pass: collect every BuggifyYield point hit by the workload.
			hitPoints, _, _, _ := runWorkload("")
			require.NotEmpty(t, hitPoints, "workload must hit shard.* BuggifyYield points")

			// Crash at every single hit point and verify reopened state == committed WAL prefix!
			for _, pt := range hitPoints {
				_, walFS, engFS, clk := runWorkload(pt)

				w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
				require.NoError(t, err, "reopen WAL after crash at %s", pt)
				coord2 := wal.NewNodeWALCoordinator(w2, clk)
				eng2 := newMapEngine(mapEngineConfig{FS: engFS, Mode: mode})
				rt2, err := OpenRuntime(context.Background(), RuntimeConfig{
					ShardID:                   80,
					Engine:                    eng2,
					WAL:                       w2,
					WALCoord:                  coord2,
					Clock:                     clk,
					VisibilityMode:            mode,
					ApplyNeedsPersistedCommit: mode == VisibilityCommitOverlay,
					CommitTracking:            true,
					DisableBackgroundApplier:  true,
				})
				require.NoError(t, err, "reopen Runtime after crash at %s", pt)

				// Compute ground-truth committed prefix directly from durable WAL.
				wmarks := rt2.Watermarks()
				require.NoError(t, wmarks.CheckLSNOrder(), "LSNOrder violated after crash at %s", pt)
				if !rt2.NeedsCatchup() {
					expected := make(map[string]string)
					if wmarks.C > 0 {
						require.NoError(t, w2.ReplayShardRange(80, 1, wmarks.C, func(rec wal.Record) error {
							if rec.Type != wal.RecKVOp {
								return nil
							}
							ops, decErr := decodeMapOps(rec.Payload)
							if decErr != nil {
								return decErr
							}
							for _, op := range ops {
								expected[op.Key] = op.Val
							}
							return nil
						}))
					}
					require.Equal(t, expected, eng2.SnapshotAppliedMap(),
						"recovered engine state diverged from committed WAL prefix after crash at %s (C=%d A=%d K=%d D=%d)",
						pt, wmarks.C, wmarks.A, wmarks.K, wmarks.D)
				}
				_ = rt2.Close()
				_ = w2.Close()
			}
		})
	}
}

// -----------------------------------------------------------------------------
// Phase 2G regression tests (P0/P1 #1, P1 #3, P1 #4, P1 #5, P2 #7–#10, and
// mutant-killing ordering guards)
// -----------------------------------------------------------------------------

type noOutcomeStaging struct {
	inner Staging
}

func (s noOutcomeStaging) Admit(items []AdmitItem) (bool, error) { return s.inner.Admit(items) }
func (s noOutcomeStaging) Add(lsn uint64, payload []byte) error  { return s.inner.Add(lsn, payload) }
func (s noOutcomeStaging) SetLastLSN(lsn uint64)                 { s.inner.SetLastLSN(lsn) }
func (s noOutcomeStaging) SetPersistedCommitLSN(lsn uint64)      { s.inner.SetPersistedCommitLSN(lsn) }
func (s noOutcomeStaging) MinNonTruncatableLSN() uint64          { return s.inner.MinNonTruncatableLSN() }
func (s noOutcomeStaging) AdvanceCommit(lsn uint64)              { s.inner.AdvanceCommit(lsn) }
func (s noOutcomeStaging) Apply(upTo uint64) ApplyResult         { return s.inner.Apply(upTo) }
func (s noOutcomeStaging) Truncate(lsn uint64)                   { s.inner.Truncate(lsn) }
func (s noOutcomeStaging) Bytes() int64                          { return s.inner.Bytes() }

type noOutcomeMapEngine struct {
	*mapEngine
}

func (e *noOutcomeMapEngine) Staging() Staging {
	return noOutcomeStaging{inner: e.mapEngine}
}

type noopReplicationHook struct{}

func (noopReplicationHook) OnMutation(context.Context, wal.Record) error { return nil }

type replayStallEngine struct {
	*mapEngine
	stallCount int
}

func (e *replayStallEngine) Staging() Staging { return e }

func (e *replayStallEngine) Apply(upTo uint64) ApplyResult {
	if e.stallCount > 0 {
		e.stallCount--
		return ApplyResult{Stalled: true}
	}
	return e.mapEngine.Apply(upTo)
}

type persistentHeadroomEngine struct {
	*mapEngine
}

func (e *persistentHeadroomEngine) Staging() Staging { return e }

func (e *persistentHeadroomEngine) Apply(upTo uint64) ApplyResult {
	return ApplyResult{NeedPersistedCommit: upTo}
}

func (e *persistentHeadroomEngine) SpillForHeadroom(context.Context, uint64) error { return nil }

// Regression for P0/P1 #1: WipeForInstall must block concurrent Unfence,
// UnfenceFollower, and AppendTermBarrier across WriteInstallMarker(), bump
// stageGen + drain stagers before wiping, and keep Watermarks().CheckLSNOrder()
// valid immediately after WipeForInstall() even on a checkpointed shard (K > 0).
func TestRuntimeWipeForInstallGatesConcurrentOpsAndKeepsLSNOrderValid(t *testing.T) {
	ctx := context.Background()
	env := newTestRuntimeEnv(t, 2001, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.CommitTracking = false
		c.AutoPersist = true
		c.ApplyNeedsPersistedCommit = true
		c.DisableBackgroundApplier = true
	})

	// Write, apply, and checkpoint LSN 1 so K=1, A=1, C=1, P=1, D=1, R=2, F=2, WALRegistered=true.
	st1, err := env.eng.StageOnly(env.rt, mapOp{Key: "k1", Val: "v1"})
	require.NoError(t, err)
	require.NoError(t, env.w.WaitDurable(st1.Append))
	env.rt.AdvanceCommit(1)
	require.NoError(t, env.rt.PersistCommit(1))
	require.NoError(t, env.rt.DrainApply(ctx))
	require.NoError(t, env.rt.ReclaimWAL(ctx))
	require.Equal(t, uint64(1), env.rt.CheckpointLSN())
	require.Equal(t, uint64(2), env.rt.ReclaimFloor())

	_, _, _, err = env.rt.Fence()
	require.NoError(t, err)
	stageBefore := env.rt.StageGen()

	markerEntered := make(chan struct{})
	markerRelease := make(chan struct{})
	env.eng.mu.Lock()
	env.eng.onWriteMarkerHook = func() {
		close(markerEntered)
		<-markerRelease
	}
	env.eng.mu.Unlock()

	wipeDone := make(chan error, 1)
	go func() {
		wipeDone <- env.rt.WipeForInstall()
	}()
	<-markerEntered

	// Launch concurrent Unfence, UnfenceFollower, and AppendTermBarrier while
	// WriteInstallMarker is in flight; NONE may return before markerRelease!
	unfenceDone := make(chan error, 1)
	go func() { unfenceDone <- env.rt.Unfence(2) }()

	unfenceFollowerDone := make(chan error, 1)
	go func() { unfenceFollowerDone <- env.rt.UnfenceFollower(2) }()

	barrierDone := make(chan error, 1)
	go func() {
		_, bErr := env.rt.AppendTermBarrier(2)
		barrierDone <- bErr
	}()

	select {
	case err := <-unfenceDone:
		t.Fatalf("Unfence slipped through during WriteInstallMarker: %v", err)
	case err := <-unfenceFollowerDone:
		t.Fatalf("UnfenceFollower slipped through during WriteInstallMarker: %v", err)
	case err := <-barrierDone:
		t.Fatalf("AppendTermBarrier slipped through during WriteInstallMarker: %v", err)
	case <-time.After(30 * time.Millisecond):
	}

	close(markerRelease)
	require.NoError(t, <-wipeDone)
	require.ErrorIs(t, <-unfenceDone, ErrNeedsCatchup)
	require.ErrorIs(t, <-unfenceFollowerDone, ErrNeedsCatchup)
	require.ErrorIs(t, <-barrierDone, ErrNeedsCatchup)

	require.True(t, env.rt.Fenced())
	require.True(t, env.rt.NeedsCatchup())
	require.True(t, env.rt.Installing())
	require.Greater(t, env.rt.StageGen(), stageBefore, "WipeForInstall must bump stageGen even when already fenced")

	// Watermarks().CheckLSNOrder() MUST be valid immediately after WipeForInstall()!
	wm := env.rt.Watermarks()
	require.NoError(t, wm.CheckLSNOrder(), "LSNOrder violated immediately after WipeForInstall: %+v", wm)
	require.False(t, wm.WALRegistered, "checkpointed shard must be forgotten after durable install marker")
	require.Equal(t, uint64(0), wm.F)
}

// Regression for P1 #3: PersistCommit and NotifyPersistedCommit racing with
// WipeForInstall (both orderings) must never violate LSNOrder or leak stale P.
func TestRuntimePersistCommitRaceWithWipeForInstall(t *testing.T) {
	ctx := context.Background()

	t.Run("WipeRunsWhilePersistCommitPausedBeforeWAL", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 2002, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.CommitTracking = true
			c.ApplyNeedsPersistedCommit = true
			c.DisableBackgroundApplier = true
		})

		st1, err := env.eng.StageOnly(env.rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st1.Append))
		env.rt.AdvanceCommit(1)

		paused := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		sim.SetPointHook(func(point string) {
			if point == "shard.persist_commit.before_wal" {
				once.Do(func() {
					close(paused)
					<-release
				})
			}
		})
		defer sim.SetPointHook(nil)

		persistDone := make(chan error, 1)
		go func() {
			persistDone <- env.rt.PersistCommit(1)
		}()
		<-paused

		require.NoError(t, env.rt.WipeForInstall())
		close(release)

		require.ErrorIs(t, <-persistDone, ErrNeedsCatchup)
		wm := env.rt.Watermarks()
		require.NoError(t, wm.CheckLSNOrder())
		require.Equal(t, uint64(0), wm.P)
		env.rt.NotifyPersistedCommit()
		require.NoError(t, env.rt.Watermarks().CheckLSNOrder())
		require.Equal(t, uint64(0), env.rt.PersistedCommittedLSN())
	})

	t.Run("PersistCommitCompletesBeforeWipeForInstall", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 2003, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.CommitTracking = true
			c.ApplyNeedsPersistedCommit = true
			c.DisableBackgroundApplier = true
		})

		st1, err := env.eng.StageOnly(env.rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st1.Append))
		env.rt.AdvanceCommit(1)
		require.NoError(t, env.rt.PersistCommit(1))
		require.Equal(t, uint64(1), env.rt.PersistedCommittedLSN())
		require.NoError(t, env.rt.DrainApply(ctx))

		require.NoError(t, env.rt.WipeForInstall())
		require.NoError(t, env.rt.Watermarks().CheckLSNOrder())
		require.Equal(t, uint64(0), env.rt.PersistedCommittedLSN())
	})
}

// Regression for P1 #4: Finish MUST NOT return nil while CommittedLSN < stagedLSN
// even when CommitTracking == true, hook != nil, readWaiter == nil, and Staging
// does not implement OutcomeProvider.
func TestRuntimeFinishNeverAcksUncommittedWithHookAndNoReadWaiter(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	wfs := sim.NewSimFS(sim.NewRand(2004))
	efs := sim.NewSimFS(sim.NewRand(2005))
	w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer w.Close()
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer coord.Close()

	base := newMapEngine(mapEngineConfig{FS: efs, Mode: VisibilityCommitOverlay})
	eng := &noOutcomeMapEngine{mapEngine: base}
	_, isOP := eng.Staging().(OutcomeProvider)
	require.False(t, isOP, "test staging must not implement OutcomeProvider")

	rt, err := OpenRuntime(context.Background(), RuntimeConfig{
		ShardID:                  204,
		Engine:                   eng,
		WAL:                      w,
		WALCoord:                 coord,
		Clock:                    clk,
		VisibilityMode:           VisibilityCommitOverlay,
		CommitTracking:           true,
		DisableBackgroundApplier: true,
	})
	require.NoError(t, err)
	defer rt.Close()

	rt.SetReplicationHook(noopReplicationHook{})
	require.Nil(t, rt.getReadCommitWaiter())

	st1, err := base.StageOnly(rt, mapOp{Key: "k1", Val: "v1"})
	require.NoError(t, err)

	// Without AdvanceCommit, Finish MUST block until ctx expires and wrap in ErrMutationOutcomeUnknown!
	shortCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	err = rt.Finish(shortCtx, st1)
	require.Error(t, err, "Finish must NEVER return nil while CommittedLSN < stagedLSN")
	require.ErrorIs(t, err, ErrMutationOutcomeUnknown)
	require.Equal(t, uint64(0), rt.CommittedLSN())

	// Once AdvanceCommit publishes C >= st1.ID.LSN, Finish succeeds cleanly.
	finDone := make(chan error, 1)
	go func() {
		finDone <- rt.Finish(context.Background(), st1)
	}()
	select {
	case fErr := <-finDone:
		t.Fatalf("Finish returned before AdvanceCommit: %v", fErr)
	case <-time.After(20 * time.Millisecond):
	}
	rt.AdvanceCommit(st1.ID.LSN)
	require.NoError(t, <-finDone)
}

// Regression for P1 #5: waitVisible must wait across a recoverable ClassTransient
// apply error and return nil once runApplier's SimClock backoff retry succeeds.
func TestRuntimeFinishWaitVisibleSurvivesTransientApplyError(t *testing.T) {
	ctx := context.Background()
	env := newTestRuntimeEnv(t, 2006, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.CommitTracking = false
		c.AutoPersist = true
		c.DisableBackgroundApplier = false
		c.ApplierMinBackoff = 10 * time.Millisecond
		c.ApplierMaxBackoff = 40 * time.Millisecond
	})

	var applyAttempts atomic.Int32
	firstDone := make(chan struct{})
	var once sync.Once
	env.rt.afterBackgroundApply = func() {
		if applyAttempts.Add(1) == 1 {
			once.Do(func() { close(firstDone) })
		}
	}

	// Inject 1 recoverable (non-stalled) ClassTransient apply error before Put.
	env.eng.mu.Lock()
	env.eng.applyErrQueue = []error{WrapClass(ClassTransient, errors.New("recoverable transient apply error"))}
	env.eng.mu.Unlock()

	putDone := make(chan error, 1)
	go func() {
		_, pErr := env.eng.Put(ctx, env.rt, mapOp{Key: "transient", Val: "ok"})
		putDone <- pErr
	}()

	<-firstDone
	// Must NOT have aborted immediately on the single transient error, and must
	// NOT spin-retry before SimClock advances past ApplierMinBackoff!
	select {
	case err := <-putDone:
		t.Fatalf("Finish aborted prematurely on transient apply error: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	require.Equal(t, int32(1), applyAttempts.Load(), "waitVisible must respect backoff timer without spinning WakeApplier")
	require.NoError(t, env.rt.UnhealthyError(), "transient apply error must never latch health")

	// Advance SimClock past backoff -> retry succeeds -> Finish returns nil!
	env.clk.Advance(15 * time.Millisecond)
	require.NoError(t, <-putDone)
	v, ok := env.eng.Get("transient")
	require.True(t, ok)
	require.Equal(t, "ok", v)
}

// Regression for P2 #7: applyReplayCommittedLocked must NOT silently advance A
// past a committed record when Staging.Apply returns Stalled: true.
func TestRuntimeRecoveryFailsOnStalledReplayApply(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	wfs := sim.NewSimFS(sim.NewRand(2007))
	efs := sim.NewSimFS(sim.NewRand(2008))

	w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	p1 := encodeMapOps(mapOp{Key: "k1", Val: "v1"})
	sa, err := w.AppendStagedSync(wal.Record{Type: wal.RecKVOp, ShardID: 207, Term: 1, Payload: p1}, true)
	require.NoError(t, err)
	require.NoError(t, w.WaitDurable(sa))
	require.NoError(t, w.PersistCommittedLSN(207, 1))
	require.NoError(t, w.Close())

	w2, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer w2.Close()
	coord := wal.NewNodeWALCoordinator(w2, clk)
	defer coord.Close()

	base := newMapEngine(mapEngineConfig{FS: efs, Mode: VisibilityApplied})
	stallEng := &replayStallEngine{mapEngine: base, stallCount: 1}
	rt, err := OpenRuntime(ctx, RuntimeConfig{
		ShardID:                  207,
		Engine:                   stallEng,
		WAL:                      w2,
		WALCoord:                 coord,
		Clock:                    clk,
		VisibilityMode:           VisibilityApplied,
		CommitTracking:           true,
		DisableBackgroundApplier: true,
	})
	require.Error(t, err, "OpenRuntime must return error when replay apply stalls instead of silently advancing A")
	require.Nil(t, rt)
	_, ok := base.Get("k1")
	require.False(t, ok)
}

// Regression for P2 #8: repeated NeedPersistedCommit headroom retries making no
// progress must increment transientRetries so ApplyStalled() reports true.
func TestRuntimeHeadroomRetryNoProgressSetsApplyStalled(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	wfs := sim.NewSimFS(sim.NewRand(2009))
	efs := sim.NewSimFS(sim.NewRand(2010))
	w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer w.Close()
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer coord.Close()

	base := newMapEngine(mapEngineConfig{FS: efs, Mode: VisibilityApplied})
	eng := &persistentHeadroomEngine{mapEngine: base}
	rt, err := OpenRuntime(ctx, RuntimeConfig{
		ShardID:                  208,
		Engine:                   eng,
		WAL:                      w,
		WALCoord:                 coord,
		Clock:                    clk,
		VisibilityMode:           VisibilityApplied,
		CommitTracking:           true,
		DisableBackgroundApplier: true,
		StalledThreshold:         1,
	})
	require.NoError(t, err)
	defer rt.Close()

	st1, err := base.StageOnly(rt, mapOp{Key: "k1", Val: "v1"})
	require.NoError(t, err)
	require.NoError(t, w.WaitDurable(st1.Append))
	rt.AdvanceCommit(1)

	prog, needRetry, err := rt.StepApply(ctx)
	require.NoError(t, err)
	require.False(t, prog)
	require.True(t, needRetry)
	require.True(t, rt.ApplyStalled(), "no-progress NeedPersistedCommit retry must mark ApplyStalled")
}

// Regression for P2 #9: ResetFromSnapshot failing at RemoveInstallMarker must
// keep CheckLSNOrder() valid, keep healthErr latched, keep NeedsCatchup true,
// and never leave the failed shard registered in WALCoord.
func TestRuntimeResetFromSnapshotRemoveMarkerFailureRollsBackCleanly(t *testing.T) {
	ctx := context.Background()
	env := newTestRuntimeEnv(t, 2011, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.CommitTracking = true
		c.DisableBackgroundApplier = true
	})

	env.rt.RecordReadError(errMapFatalStorage)
	require.ErrorIs(t, env.rt.UnhealthyError(), errMapFatalStorage)

	_, _, _, err := env.rt.Fence()
	require.NoError(t, err)
	require.NoError(t, env.rt.WipeForInstall())
	require.NoError(t, env.eng.StageSnapshotFiles(4, map[string]string{"snap": "val"}, true))

	removeErr := errors.New("injected remove install marker failure")
	env.eng.mu.Lock()
	env.eng.removeMarkerErr = removeErr
	env.eng.mu.Unlock()

	err = env.rt.ResetFromSnapshot(ctx, 2, 4, 0x9999)
	require.ErrorIs(t, err, removeErr)

	wm := env.rt.Watermarks()
	require.NoError(t, wm.CheckLSNOrder(), "CheckLSNOrder must hold after RemoveInstallMarker failure: %+v", wm)
	require.False(t, env.rt.WALRegistered(), "failed install must not leave shard registered in WALCoord")
	require.Equal(t, uint64(0), env.rt.ReclaimFloor())
	require.ErrorIs(t, env.rt.UnhealthyError(), errMapFatalStorage, "healthErr must NOT clear before RemoveInstallMarker succeeds")
	require.True(t, env.rt.NeedsCatchup())
	require.True(t, env.rt.Installing())
}

// Regression for P2 #10: concurrent PinWAL during ReclaimWAL must never be
// overwritten by a higher effFloor in reclaimFloor or standalone wal.ckpt.
func TestRuntimeReclaimWALNeverOverwritesConcurrentPinWAL(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	wfs := sim.NewSimFS(sim.NewRand(2012))
	efs := sim.NewSimFS(sim.NewRand(2013))
	w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer w.Close()

	eng := newMapEngine(mapEngineConfig{FS: efs, Mode: VisibilityApplied})
	rt, err := OpenRuntime(ctx, RuntimeConfig{
		ShardID:                  210,
		Engine:                   eng,
		WAL:                      w,
		Clock:                    clk, // standalone WAL (walCoord == nil)
		VisibilityMode:           VisibilityApplied,
		CommitTracking:           false,
		AutoPersist:              true,
		DisableBackgroundApplier: true,
	})
	require.NoError(t, err)
	defer rt.Close()

	for i := 1; i <= 3; i++ {
		st, sErr := eng.StageOnly(rt, mapOp{Key: fmt.Sprintf("k%d", i), Val: "v"})
		require.NoError(t, sErr)
		require.NoError(t, w.WaitDurable(st.Append))
		rt.AdvanceCommit(st.ID.LSN)
		require.NoError(t, rt.PersistCommit(st.ID.LSN))
		require.NoError(t, rt.DrainApply(ctx))
	}

	var unpin func()
	eng.mu.Lock()
	eng.onCheckpointHook = func() {
		// Pin WAL at LSN 2 right during Checkpoint before ReclaimWAL publishes floor 4.
		unpin = rt.PinWAL(2)
	}
	eng.mu.Unlock()

	require.NoError(t, rt.ReclaimWAL(ctx))
	require.NotNil(t, unpin)
	defer unpin()

	require.LessOrEqual(t, rt.ReclaimFloor(), uint64(2), "ReclaimWAL must clamp reclaimFloor to active PinWAL")
	require.LessOrEqual(t, w.Checkpoint(210), uint64(2), "standalone wal.ckpt must clamp to active PinWAL")
}

// Mutant-killing guard for BugUnfenceFollowerBeforeReplicaOnly: verifies that
// UnfenceFollower sets replicaOnly=true strictly BEFORE clearing fenced=false.
func TestRuntimeUnfenceFollowerSetsReplicaOnlyBeforeClearingFenced(t *testing.T) {
	env := newTestRuntimeEnv(t, 2014, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.StartFenced = true
		c.CommitTracking = true
		c.DisableBackgroundApplier = true
	})

	var sawHook, badOrder atomic.Bool
	sim.SetPointHook(func(point string) {
		if point == "shard.unfence.follower_before_clear_fence" {
			sawHook.Store(true)
			if !env.rt.replicaOnly.Load() || !env.rt.fenced.Load() {
				badOrder.Store(true)
			}
		}
	})
	defer sim.SetPointHook(nil)

	stop := make(chan struct{})
	var sawUnprotectedWindow atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				// Mirror Stage's exact lockless check order: fenced then replicaOnly.
				if !env.rt.fenced.Load() && !env.rt.replicaOnly.Load() {
					sawUnprotectedWindow.Store(true)
					return
				}
			}
		}
	}()

	for i := range 50 {
		env.rt.SetFenced(true)
		env.rt.replicaOnly.Store(false)
		require.NoError(t, env.rt.UnfenceFollower(uint64(i+1)))
		if sawUnprotectedWindow.Load() || badOrder.Load() {
			break
		}
	}
	close(stop)
	wg.Wait()
	require.True(t, sawHook.Load(), "expected UnfenceFollower ordering hook to fire")
	require.False(t, badOrder.Load(), "UnfenceFollower must set replicaOnly=true strictly BEFORE clearing fenced=false")
	require.False(t, sawUnprotectedWindow.Load(), "UnfenceFollower must never expose !fenced && !replicaOnly window")
}

// Mutant-killing guard for BugCloseLocksBeforeStopWorkers: proves Close stops
// background applier workers BEFORE acquiring reclaimMu/applyMu.
func TestRuntimeCloseStopsWorkersBeforeAcquiringLifecycleLocks(t *testing.T) {
	env := newTestRuntimeEnv(t, 2015, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.CommitTracking = false
		c.AutoPersist = true
		c.DisableBackgroundApplier = false
	})

	inWorker := make(chan struct{})
	releaseWorker := make(chan struct{})
	var once sync.Once
	env.rt.beforeBackgroundApply = func() {
		once.Do(func() {
			close(inWorker)
			<-releaseWorker
		})
	}

	st1, err := env.eng.StageOnly(env.rt, mapOp{Key: "k1", Val: "v1"})
	require.NoError(t, err)
	require.NoError(t, env.w.WaitDurable(st1.Append))
	env.rt.AdvanceCommit(1)
	<-inWorker

	// Start Close while the background applier is paused in beforeBackgroundApply.
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- env.rt.Close()
	}()

	// Wait until Close has closed applyStopCh (meaning it is waiting on applyDoneCh).
	require.Eventually(t, func() bool {
		select {
		case <-env.rt.applyStopCh:
			return true
		default:
			return false
		}
	}, 2*time.Second, time.Millisecond)

	// While Close is waiting for the background worker to exit, reclaimMu MUST
	// NOT be held (otherwise a worker needing reclaimMu/applyMu would deadlock!).
	reclaimAcquired := make(chan struct{})
	go func() {
		_ = env.rt.WithReclaim(func() error {
			close(reclaimAcquired)
			return nil
		})
	}()

	var heldEarly bool
	select {
	case <-reclaimAcquired:
	case <-time.After(150 * time.Millisecond):
		heldEarly = true
	}

	close(releaseWorker)
	require.NoError(t, <-closeDone)
	<-reclaimAcquired
	require.False(t, heldEarly, "Close MUST stop background workers BEFORE acquiring reclaimMu/applyMu")
}

// TestRuntimeAdvanceCommitDoesNotBlockBehindApply verifies that publishing a
// commit point via AdvanceCommit / SetCommittedLSN never blocks behind an
// in-flight Apply holding applyMu (Plan 011: "Commit does not wait for apply").
func TestRuntimeAdvanceCommitDoesNotBlockBehindApply(t *testing.T) {
	env := newTestRuntimeEnv(t, 2016, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.CommitTracking = true
		c.DisableBackgroundApplier = true
	})

	st1, err := env.eng.StageOnly(env.rt, mapOp{Key: "k1", Val: "v1"})
	require.NoError(t, err)
	require.NoError(t, env.w.WaitDurable(st1.Append))
	st2, err := env.eng.StageOnly(env.rt, mapOp{Key: "k2", Val: "v2"})
	require.NoError(t, err)
	require.NoError(t, env.w.WaitDurable(st2.Append))

	env.rt.AdvanceCommit(1)

	inApply := make(chan struct{})
	releaseApply := make(chan struct{})
	var once sync.Once
	sim.SetPointHook(func(point string) {
		if point == "shard.apply.before_step" {
			once.Do(func() {
				close(inApply)
				<-releaseApply
			})
		}
	})
	defer sim.SetPointHook(nil)

	applyDone := make(chan error, 1)
	go func() {
		_, _, aErr := env.rt.StepApply(context.Background())
		applyDone <- aErr
	}()

	select {
	case <-inApply:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for StepApply to enter applyMu")
	}

	// While StepApply holds applyMu, AdvanceCommit(2) MUST complete immediately
	// and publish C = 2 while A stays at 0.
	advDone := make(chan struct{})
	go func() {
		env.rt.AdvanceCommit(2)
		close(advDone)
	}()

	var blocked bool
	select {
	case <-advDone:
	case <-time.After(150 * time.Millisecond):
		blocked = true
	}

	if !blocked {
		require.Equal(t, uint64(2), env.rt.CommittedLSN(), "C must advance to 2 while Apply is blocked")
		require.Equal(t, uint64(0), env.rt.AppliedLSN(), "A must remain at 0 while Apply is blocked")
	}

	close(releaseApply)
	require.NoError(t, <-applyDone)
	<-advDone
	require.False(t, blocked, "AdvanceCommit must not block behind in-flight Apply holding applyMu")

	require.NoError(t, env.rt.DrainApply(context.Background()))
	require.Equal(t, uint64(2), env.rt.AppliedLSN())
}

type blockingCkptSyncFS struct {
	sys.FileStore
	onCkptSync func()
}

func (fs *blockingCkptSyncFS) Open(name string) (sys.File, error) {
	f, err := fs.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	if name == "wal.ckpt.tmp" {
		return &blockingCkptSyncFile{File: f, onSync: fs.onCkptSync}, nil
	}
	return f, nil
}

type blockingCkptSyncFile struct {
	sys.File
	onSync func()
}

func (f *blockingCkptSyncFile) Fdatasync() error {
	if f.onSync != nil {
		f.onSync()
	}
	return f.File.Fdatasync()
}

// TestRuntimeAdvanceCommitDoesNotBlockBehindPersistCommittedAll verifies that
// AdvanceCommit and StepApply never block on WAL.ckptMu while a concurrent
// PersistCommittedAll fsyncs wal.ckpt (regression test for AssertLSNOrder
// eagerly evaluating Watermarks -> ReplayStartLSN -> wal.Checkpoint).
func TestRuntimeAdvanceCommitDoesNotBlockBehindPersistCommittedAll(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_769_000_000, 0))
	baseFS := sim.NewSimFS(sim.NewRand(2017))
	inSync := make(chan struct{})
	releaseSync := make(chan struct{})
	var syncOnce sync.Once
	fs := &blockingCkptSyncFS{
		FileStore: baseFS,
		onCkptSync: func() {
			syncOnce.Do(func() {
				close(inSync)
				<-releaseSync
			})
		},
	}

	w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })

	eng := newMapEngine(mapEngineConfig{Mode: VisibilityApplied, FS: sim.NewSimFS(sim.NewRand(2018))})
	rt, err := OpenRuntime(context.Background(), RuntimeConfig{
		ShardID:                  2017,
		RecordType:               wal.RecKVOp,
		VisibilityMode:           VisibilityApplied,
		Engine:                   eng,
		WAL:                      w,
		Clock:                    clk,
		CommitTracking:           true,
		DisableBackgroundApplier: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	st1, err := eng.StageOnly(rt, mapOp{Key: "k1", Val: "v1"})
	require.NoError(t, err)
	require.NoError(t, w.WaitDurable(st1.Append))
	st2, err := eng.StageOnly(rt, mapOp{Key: "k2", Val: "v2"})
	require.NoError(t, err)
	require.NoError(t, w.WaitDurable(st2.Append))

	// Raise C=1 so PersistCommittedAll has dirty commit work to flush to wal.ckpt.
	rt.AdvanceCommit(1)
	require.Equal(t, uint64(1), rt.CommittedLSN())

	persistDone := make(chan error, 1)
	go func() {
		persistDone <- w.PersistCommittedAll()
	}()

	select {
	case <-inSync:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for PersistCommittedAll to enter wal.ckpt.tmp Fdatasync")
	}

	// While PersistCommittedAll holds wal.ckptMu across Fdatasync, AdvanceCommit(2)
	// and StepApply MUST both complete without waiting for wal.ckpt.
	advDone := make(chan struct{})
	go func() {
		rt.AdvanceCommit(2)
		close(advDone)
	}()

	var advBlocked bool
	select {
	case <-advDone:
	case <-time.After(150 * time.Millisecond):
		advBlocked = true
	}

	var applyBlocked bool
	var applyErr error
	if !advBlocked {
		applyDone := make(chan error, 1)
		go func() {
			_, _, aErr := rt.StepApply(context.Background())
			applyDone <- aErr
		}()
		select {
		case applyErr = <-applyDone:
		case <-time.After(150 * time.Millisecond):
			applyBlocked = true
		}
		if applyBlocked {
			close(releaseSync)
			applyErr = <-applyDone
			releaseSync = nil
		}
	}

	if releaseSync != nil {
		close(releaseSync)
	}
	require.NoError(t, <-persistDone)
	<-advDone

	require.False(t, advBlocked, "AdvanceCommit must not block behind PersistCommittedAll holding wal.ckptMu")
	require.False(t, applyBlocked, "StepApply must not block behind PersistCommittedAll holding wal.ckptMu")
	require.NoError(t, applyErr)
	require.Equal(t, uint64(2), rt.CommittedLSN())
	require.GreaterOrEqual(t, rt.AppliedLSN(), uint64(1))
	require.NoError(t, rt.DrainApply(context.Background()))
	require.Equal(t, uint64(2), rt.AppliedLSN())
}

// -----------------------------------------------------------------------------
// Stage 2 Track A adversarial regression tests
// -----------------------------------------------------------------------------

func TestRuntimeTrackA_BufferedPrimaryWALAndDepositionAndStandaloneAndAutoPersist(t *testing.T) {
	t.Run("BufferedPrimaryPersistCommittedAllNeverExceedsD", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
		walFS := sim.NewSimFS(sim.NewRand(4001))
		engFS := sim.NewSimFS(sim.NewRand(4002))

		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithWALDelay(50*time.Millisecond))
		require.NoError(t, err)
		defer w.Close()
		coord := wal.NewNodeWALCoordinator(w, clk)
		eng := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityCommitOverlay})

		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID:                   4001,
			RecordType:                wal.RecKVOp,
			VisibilityMode:            VisibilityCommitOverlay,
			ApplyNeedsPersistedCommit: true,
			CommitTracking:            true,
			DisableBackgroundApplier:  true,
			Engine:                    eng,
			WAL:                       w,
			WALCoord:                  coord,
			Clock:                     clk,
			Term:                      1,
		})
		require.NoError(t, err)
		defer rt.Close()
		rt.SetReplicationHook(noopReplicationHook{})

		st1, err := eng.StageOnly(rt, mapOp{Key: "bp", Val: "v1"})
		require.NoError(t, err)
		require.Equal(t, uint64(1), st1.ID.LSN)
		require.Equal(t, uint64(0), rt.DurableLSN(), "precondition: buffered primary D=0")
		require.Equal(t, uint64(1), rt.StagedLSN(), "precondition: buffered primary S=1")

		// Quorum commits LSN 1 while local WAL is still buffered (C=1 > D=0).
		rt.AdvanceCommit(1)
		require.Equal(t, uint64(1), rt.CommittedLSN())

		// PersistCommittedAll, NotifyPersistedCommit, and StepApply MUST keep P=0 <= D=0 and A=0 <= D=0.
		require.NoError(t, w.PersistCommittedAll())
		rt.NotifyPersistedCommit()
		_, _, err = rt.StepApply(ctx)
		require.NoError(t, err)

		wm := rt.Watermarks()
		require.True(t, wm.BufferedPrimaryWAL)
		require.Equal(t, uint64(0), wm.D)
		require.Equal(t, uint64(0), wm.P, "P must NEVER exceed D on buffered primary")
		require.Equal(t, uint64(0), wm.A, "A must NEVER exceed D when ApplyNeedsPersistedCommit")
		require.NoError(t, wm.CheckLSNOrder())

		// Once WAL flushes (D=1), commit watermark piggybacks and persists cleanly.
		require.NoError(t, rt.FlushWAL())
		rt.NotifyPersistedCommit()
		require.NoError(t, w.PersistCommittedAll())
		rt.NotifyPersistedCommit()
		require.Equal(t, uint64(1), rt.DurableLSN())
		require.Equal(t, uint64(1), rt.PersistedCommittedLSN())
		require.NoError(t, rt.DrainApply(ctx))
		require.Equal(t, uint64(1), rt.AppliedLSN())
		require.NoError(t, rt.Watermarks().CheckLSNOrder())
	})

	t.Run("BufferedPrimaryDepositionNeverFailsCheckLSNOrder", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
		walFS := sim.NewSimFS(sim.NewRand(4003))
		engFS := sim.NewSimFS(sim.NewRand(4004))

		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithWALDelay(50*time.Millisecond))
		require.NoError(t, err)
		defer w.Close()
		coord := wal.NewNodeWALCoordinator(w, clk)
		eng := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityCommitOverlay})

		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID:                  4002,
			RecordType:               wal.RecKVOp,
			VisibilityMode:           VisibilityCommitOverlay,
			CommitTracking:           true,
			DisableBackgroundApplier: true,
			Engine:                   eng,
			WAL:                      w,
			WALCoord:                 coord,
			Clock:                    clk,
			Term:                     1,
		})
		require.NoError(t, err)
		defer rt.Close()
		rt.SetReplicationHook(noopReplicationHook{})

		st1, err := eng.StageOnly(rt, mapOp{Key: "dep", Val: "v1"})
		require.NoError(t, err)
		require.Equal(t, uint64(1), st1.ID.LSN)
		rt.AdvanceCommit(1)
		require.Equal(t, uint64(1), rt.CommittedLSN())
		require.Equal(t, uint64(0), rt.DurableLSN())

		// Deposition clears replication hook while C=1 > D=0: must flush before
		// leaving BufferedPrimaryWAL so CheckLSNOrder NEVER fails.
		rt.SetReplicationHook(nil)
		wm := rt.Watermarks()
		require.False(t, wm.BufferedPrimaryWAL)
		require.Equal(t, uint64(1), wm.D, "SetReplicationHook(nil) must flush WAL when C > D")
		require.Equal(t, uint64(1), wm.C)
		require.NoError(t, wm.CheckLSNOrder())
	})

	t.Run("StandaloneBufferedWriteCrashDurability", func(t *testing.T) {
		for _, autoPersistInWAL := range []bool{false, true} {
			name := "auto_persist"
			if autoPersistInWAL {
				name = "auto_persist_in_wal"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				clk := sim.NewSimClock(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
				walFS := sim.NewSimFS(sim.NewRand(4005))
				engFS := sim.NewSimFS(sim.NewRand(4006))

				w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithWALDelay(50*time.Millisecond))
				require.NoError(t, err)
				coord := wal.NewNodeWALCoordinator(w, clk)
				eng := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})

				rt, err := OpenRuntime(ctx, RuntimeConfig{
					ShardID:                  4003,
					RecordType:               wal.RecKVOp,
					VisibilityMode:           VisibilityApplied,
					CommitTracking:           false,
					AutoPersist:              !autoPersistInWAL,
					AutoPersistInWAL:         autoPersistInWAL,
					DisableBackgroundApplier: true,
					Engine:                   eng,
					WAL:                      w,
					WALCoord:                 coord,
					Clock:                    clk,
					Term:                     1,
				})
				require.NoError(t, err)

				// Standalone write (no replication hook, WALDelay > 0, !IsAutoSync):
				// Finish MUST fsync locally before acknowledging so immediate power loss never loses it.
				st, err := eng.Put(ctx, rt, mapOp{Key: "solo", Val: "durable"})
				require.NoError(t, err)
				require.Equal(t, uint64(1), st.ID.LSN)
				require.Equal(t, uint64(1), rt.DurableLSN(), "standalone buffered write must be locally durable before ack")

				walSnap := walFS.DurableSnapshot()
				engSnap := engFS.DurableSnapshot()
				_ = rt.Close()
				_ = w.Close()

				reopenWALFS := materializeCrashFS(t, walSnap, 4007)
				reopenEngFS := materializeCrashFS(t, engSnap, 4008)
				w2, err := wal.Open(reopenWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
				require.NoError(t, err)
				defer w2.Close()
				eng2 := newMapEngine(mapEngineConfig{FS: reopenEngFS, Mode: VisibilityApplied})
				rt2, err := OpenRuntime(ctx, RuntimeConfig{
					ShardID:                  4003,
					RecordType:               wal.RecKVOp,
					VisibilityMode:           VisibilityApplied,
					CommitTracking:           true,
					DisableBackgroundApplier: true,
					Engine:                   eng2,
					WAL:                      w2,
					WALCoord:                 wal.NewNodeWALCoordinator(w2, clk),
					Clock:                    clk,
				})
				require.NoError(t, err)
				defer rt2.Close()

				require.Equal(t, uint64(1), rt2.DurableLSN())
				require.Equal(t, uint64(1), rt2.CommittedLSN())
				got, ok := eng2.Get("solo")
				require.True(t, ok, "acknowledged standalone buffered write lost on power loss")
				require.Equal(t, "durable", got)
				require.NoError(t, rt2.Watermarks().CheckLSNOrder())
			})
		}
	})

	t.Run("AutoPersistInWALNeverViolatesPLessOrEqualC", func(t *testing.T) {
		ctx := context.Background()
		env := newTestRuntimeEnv(t, 4004, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.CommitTracking = false
			c.AutoPersistInWAL = true
			c.DisableBackgroundApplier = true
		})

		// Stage two records BEFORE flushing so both land in one synced WAL batch
		// with embedded batchCommits = [shard: 2].
		st1, err := env.eng.StageOnly(env.rt, mapOp{Key: "a1", Val: "v1"})
		require.NoError(t, err)
		st2, err := env.eng.StageOnly(env.rt, mapOp{Key: "a2", Val: "v2"})
		require.NoError(t, err)
		require.Equal(t, uint64(1), st1.ID.LSN)
		require.Equal(t, uint64(2), st2.ID.LSN)

		// Flush both records via WaitDurable(st2) BEFORE either Finish publishes C.
		require.NoError(t, env.w.WaitDurable(st2.Append))
		require.Equal(t, uint64(2), env.w.PersistedCommittedLSN(4004), "precondition: WAL batch persisted commit=2")

		// CheckLSNOrder MUST hold before Finish publishes C!
		require.NoError(t, env.rt.Watermarks().CheckLSNOrder(), "P must not exceed C before Finish commits")

		// Finishing st1 first raises C=1 while WAL already has persistedCommitted=2;
		// assertLSNOrder inside AdvanceCommit MUST NOT panic with P=2 > C=1!
		require.NoError(t, env.rt.Finish(ctx, st1))
		require.NoError(t, env.rt.Watermarks().CheckLSNOrder())

		require.NoError(t, env.rt.Finish(ctx, st2))
		require.Equal(t, uint64(2), env.rt.PersistedCommittedLSN())
		require.Equal(t, uint64(2), env.rt.CommittedLSN())
		require.Equal(t, uint64(2), env.rt.AppliedLSN())
		require.NoError(t, env.rt.Watermarks().CheckLSNOrder())
	})
}

func TestRuntimeTrackA_ResetFromSnapshotPinnedAgainstReclaimAndWipeDeadlock(t *testing.T) {
	t.Run("ResetFromSnapshotPinsFreshAnchorAgainstConcurrentReclaim", func(t *testing.T) {
		ctx := context.Background()
		env := newTestRuntimeEnv(t, 4010, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.CommitTracking = false
			c.AutoPersist = true
			c.DisableBackgroundApplier = true
		})

		// Seed, checkpoint (K=1, F=2), and WipeForInstall (forgets shard 4010).
		_, err := env.eng.Put(ctx, env.rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		require.NoError(t, env.rt.ReclaimWAL(ctx))
		require.Equal(t, uint64(1), env.rt.CheckpointLSN())
		require.NoError(t, env.rt.WipeForInstall())
		require.False(t, env.rt.WALRegistered())
		require.True(t, env.w.IsShardForgotten(4010))

		// Stage snapshot at LSN 5 and pause ResetFromSnapshot right before RemoveInstallMarker
		// (AFTER Step 2 AppendShardReset and Step 3 ResetShardCheckpoint).
		require.NoError(t, env.eng.StageSnapshotFiles(5, map[string]string{"snap": "v5"}, true))

		paused := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		unblockReset := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblockReset()
		var once sync.Once
		sim.SetPointHook(func(point string) {
			if point == "shard.install.before_remove_marker" {
				once.Do(func() {
					close(paused)
					<-release
				})
			}
		})
		defer sim.SetPointHook(nil)

		resetDone := make(chan error, 1)
		go func() {
			resetDone <- env.rt.ResetFromSnapshot(ctx, 2, 5, 0xabc)
		}()

		select {
		case <-paused:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for shard.install.before_remove_marker")
		}

		// Seal active segment (holding the fresh RecShardReset anchor) and write
		// a record for another shard in the next segment, then run coord.Reclaim(0)!
		require.NoError(t, env.w.SealActiveSegment())
		_, err = env.w.Append(wal.Record{
			Type:    wal.RecKVOp,
			ShardID: 9999,
			Term:    1,
			Payload: encodeMapOps(mapOp{Key: "other", Val: "1"}),
		})
		require.NoError(t, err)
		env.coord.RegisterShard(9999)
		env.coord.UpdateCheckpoint(9999, 2)

		reclaimed, err := env.coord.Reclaim(0)
		unblockReset()
		require.NoError(t, err)
		require.Equal(t, 0, reclaimed, "concurrent Reclaim MUST NOT delete segment containing fresh RecShardReset anchor")
		require.NoError(t, <-resetDone)

		// Verify RecShardReset anchor is still durable on disk after reopen!
		anc, hasReset := env.w.ShardResetAnchor(4010)
		require.True(t, hasReset)
		require.Equal(t, uint64(5), anc.LSN)
		require.NoError(t, env.rt.Watermarks().CheckLSNOrder())
	})

	t.Run("DirectWipeForInstallDoesNotDeadlockActiveWithEngineOp", func(t *testing.T) {
		ctx := context.Background()
		env := newTestRuntimeEnv(t, 4011, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.CommitTracking = true
			c.DisableBackgroundApplier = true
		})

		inFinish := make(chan struct{})
		opDone := make(chan error, 1)
		go func() {
			opDone <- env.rt.WithEngine(func(_ Engine) error {
				st, sErr := env.eng.StageOnly(env.rt, mapOp{Key: "block", Val: "1"})
				if sErr != nil {
					return sErr
				}
				close(inFinish)
				// Blocks in waitCommittedWithGen because CommitTracking=true and nobody commits.
				return env.rt.Finish(ctx, st)
			})
		}()

		<-inFinish
		// Give Finish a brief moment to enter waitCommittedWithGen.
		time.Sleep(15 * time.Millisecond)

		wipeDone := make(chan error, 1)
		go func() {
			wipeDone <- env.rt.WipeForInstall()
		}()

		select {
		case err := <-wipeDone:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("direct WipeForInstall deadlocked waiting on active WithEngine op blocked in Finish")
		}

		select {
		case err := <-opDone:
			require.ErrorIs(t, err, ErrMutationOutcomeUnknown)
		case <-time.After(2 * time.Second):
			t.Fatal("WithEngine op blocked in Finish did not unblock on WipeForInstall")
		}
		require.True(t, env.rt.NeedsCatchup())
		require.True(t, env.rt.Fenced())
		require.NoError(t, env.rt.Watermarks().CheckLSNOrder())
	})
}

func TestRuntimeTrackA_FollowerResetTruncateRollbackUnfenceAndUnhealthyReclaim(t *testing.T) {
	ctx := context.Background()

	t.Run("AppendShardResetKeepsFLessOrEqualKPlus1", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4020, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.CommitTracking = false
			c.AutoPersist = true
			c.DisableBackgroundApplier = true
		})

		_, err := env.eng.Put(ctx, env.rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		_, err = env.eng.Put(ctx, env.rt, mapOp{Key: "k2", Val: "v2"})
		require.NoError(t, err)
		require.Equal(t, uint64(0), env.rt.CheckpointLSN(), "precondition: K=0")
		term, lsn, _, hash := env.rt.WALState()
		require.Equal(t, uint64(2), lsn)

		require.NoError(t, env.rt.AppendShardReset(term, lsn, hash))
		wm := env.rt.Watermarks()
		require.LessOrEqual(t, wm.F, wm.K+1, "AppendShardReset must keep F <= K+1: %+v", wm)
		require.NoError(t, wm.CheckLSNOrder())
	})

	t.Run("AppendReplicatedRecShardResetDoesNotAdvanceCOrDoubleBumpStageGenOrViolateF", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4021, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.StartFenced = true
			c.CommitTracking = true
			c.DisableBackgroundApplier = true
		})
		require.NoError(t, env.rt.UnfenceFollower(1))
		stageBefore := env.rt.StageGen()

		err := env.rt.AppendReplicated([]wal.Record{
			{Type: wal.RecShardReset, ShardID: 4021, Term: 2, LSN: 5, PrefixHash: 0x5555},
		})
		require.NoError(t, err)

		require.Equal(t, stageBefore+1, env.rt.StageGen(), "AppendReplicated(RecShardReset) must bump stageGen exactly once")
		require.Equal(t, uint64(0), env.rt.CommittedLSN(), "AppendReplicated(RecShardReset) must NOT advance C unverified")
		wm := env.rt.Watermarks()
		require.LessOrEqual(t, wm.F, wm.K+1, "AppendReplicated(RecShardReset) must keep F <= K+1: %+v", wm)
		require.NoError(t, wm.CheckLSNOrder())
	})

	t.Run("RollbackOverlayOrCatchupBumpsBothGensAndRefusesBelowP", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4022, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.CommitTracking = true
			c.DisableBackgroundApplier = true
		})

		st1, err := env.eng.StageOnly(env.rt, mapOp{Key: "r1", Val: "1"})
		require.NoError(t, err)
		st2, err := env.eng.StageOnly(env.rt, mapOp{Key: "r2", Val: "2"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st2.Append))
		_ = st1
		env.rt.AdvanceCommit(1)
		require.NoError(t, env.rt.PersistCommit(1))

		// Rollback to LSN 1 (== P, >= A=0): must succeed and bump BOTH stageGen and resetGen.
		sgBefore := env.rt.StageGen()
		rgBefore := env.rt.ResetGen()
		require.NoError(t, env.rt.RollbackOverlayOrCatchup(1))
		require.Greater(t, env.rt.StageGen(), sgBefore, "RollbackOverlayOrCatchup must bump stageGen")
		require.Greater(t, env.rt.ResetGen(), rgBefore, "RollbackOverlayOrCatchup must bump resetGen")
		require.NoError(t, env.rt.Watermarks().CheckLSNOrder())

		// Rollback to LSN 0 (< P=1, even while A=0): must refuse with ErrNeedsCatchup and never lower C < P!
		err = env.rt.RollbackOverlayOrCatchup(0)
		require.ErrorIs(t, err, ErrNeedsCatchup, "RollbackOverlayOrCatchup must refuse lowering C below P")
		require.True(t, env.rt.NeedsCatchup())
		require.NoError(t, env.rt.Watermarks().CheckLSNOrder())
	})

	t.Run("UnfenceFollowerWhenAlreadyUnfencedSetsReplicaOnlyAndTerm", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4023, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.StartFenced = false
			c.Term = 1
			c.DisableBackgroundApplier = true
		})
		require.False(t, env.rt.Fenced())
		require.False(t, env.rt.ReplicaOnly())

		require.NoError(t, env.rt.UnfenceFollower(3))
		require.True(t, env.rt.ReplicaOnly(), "UnfenceFollower must set replicaOnly=true even when already unfenced")
		require.Equal(t, uint64(3), env.rt.Term(), "UnfenceFollower must update term even when already unfenced")
	})

	t.Run("ReclaimWALReleasesFloorWhenUnhealthyAndNeedsCatchup", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4024, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.CommitTracking = true
			c.DisableBackgroundApplier = true
		})
		// Shard starts registered with F=1.
		require.True(t, env.rt.WALRegistered())

		// Latch fatal health error, then WipeForInstall (with F=1 so WALRegistered stays true, NeedsCatchup=true).
		env.rt.RecordReadError(errMapFatalStorage)
		require.ErrorIs(t, env.rt.UnhealthyError(), errMapFatalStorage)
		require.NoError(t, env.rt.WipeForInstall())
		require.True(t, env.rt.NeedsCatchup())
		require.True(t, env.rt.WALRegistered(), "precondition: K=0 WipeForInstall kept WALRegistered=true")

		// ReclaimWAL MUST release the WAL floor even while UnhealthyError != nil!
		require.NoError(t, env.rt.ReclaimWAL(ctx))
		require.False(t, env.rt.WALRegistered(), "ReclaimWAL must forget needsCatchup shard even when unhealthy")
		require.Equal(t, uint64(0), env.rt.ReclaimFloor())
		require.ErrorIs(t, env.rt.UnhealthyError(), errMapFatalStorage, "ReclaimWAL must NOT clear healthErr")
	})

	t.Run("RecoverInitialFloorUsesRWhenRLessThanKPlus1", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
		walFS := sim.NewSimFS(sim.NewRand(4025))
		engFS := sim.NewSimFS(sim.NewRand(4026))
		const sid uint32 = 4025

		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		eng := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})
		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID:                  sid,
			RecordType:               wal.RecKVOp,
			VisibilityMode:           VisibilityApplied,
			CommitTracking:           false,
			AutoPersist:              true,
			DisableBackgroundApplier: true,
			Engine:                   eng,
			WAL:                      w,
			WALCoord:                 wal.NewNodeWALCoordinator(w, clk),
			Clock:                    clk,
			Term:                     1,
		})
		require.NoError(t, err)

		for i := 1; i <= 5; i++ {
			_, err = eng.Put(ctx, rt, mapOp{Key: fmt.Sprintf("k%d", i), Val: "v"})
			require.NoError(t, err)
		}
		// Advance engine checkpoint K=5, while WAL durable checkpoint R=3 (< K+1 = 6).
		_, err = rt.Checkpoint(ctx, true)
		require.NoError(t, err)
		require.Equal(t, uint64(5), rt.CheckpointLSN())
		require.NoError(t, w.SetCheckpoint(sid, 3))
		require.Equal(t, uint64(3), w.Checkpoint(sid))
		require.NoError(t, rt.Close())
		require.NoError(t, w.Close())

		// Reopen: K=5, R=3 -> InitialFloor MUST be R=3 (NOT K+1 = 6)!
		w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer w2.Close()
		coord2 := wal.NewNodeWALCoordinator(w2, clk)
		eng2 := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})
		rt2, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID:                  sid,
			RecordType:               wal.RecKVOp,
			VisibilityMode:           VisibilityApplied,
			CommitTracking:           true,
			DisableBackgroundApplier: true,
			Engine:                   eng2,
			WAL:                      w2,
			WALCoord:                 coord2,
			Clock:                    clk,
		})
		require.NoError(t, err)
		defer rt2.Close()

		wm := rt2.Watermarks()
		require.Equal(t, uint64(5), wm.K)
		require.Equal(t, uint64(3), wm.R)
		require.Equal(t, uint64(3), wm.F, "InitialFloor(K=5, R=3) must be R=3, NOT K+1=6")
		require.Equal(t, uint64(3), rt2.replayStart.Load(), "recoverOnOpen must populate replayStart with real R")
		require.NoError(t, wm.CheckLSNOrder())
	})

	t.Run("EnterCatchupEmptyResetsTermAndBumpsBothGens", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
		walFS := sim.NewSimFS(sim.NewRand(4027))
		engFS := sim.NewSimFS(sim.NewRand(4028))

		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer w.Close()
		eng := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})
		require.NoError(t, eng.WriteInstallMarker())

		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID:                  4026,
			RecordType:               wal.RecKVOp,
			VisibilityMode:           VisibilityApplied,
			DisableBackgroundApplier: true,
			Engine:                   eng,
			WAL:                      w,
			WALCoord:                 wal.NewNodeWALCoordinator(w, clk),
			Clock:                    clk,
			Term:                     7,
		})
		require.NoError(t, err)
		defer rt.Close()

		require.True(t, rt.NeedsCatchup())
		require.True(t, rt.Fenced())
		require.Equal(t, uint64(0), rt.Term(), "enterCatchupEmptyLocked must reset term to 0")
		require.Greater(t, rt.StageGen(), uint64(0), "enterCatchupEmptyLocked must bump stageGen")
		require.Greater(t, rt.ResetGen(), uint64(0), "enterCatchupEmptyLocked must bump resetGen")
	})
}

func TestRuntimeTrackA_CallerValidationDoesNotSpinOrWedgeAndWaitVisibleNoMissedWakeup(t *testing.T) {
	t.Run("CallerValidationDoesNotSpinDrainApplyOrPermanentlyWedge", func(t *testing.T) {
		ctx := context.Background()
		env := newTestRuntimeEnv(t, 4030, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.CommitTracking = true
			c.DisableBackgroundApplier = true
		})

		st1, err := env.eng.StageOnly(env.rt, mapOp{Key: "v1", Val: "ok1"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st1.Append))
		env.rt.AdvanceCommit(1)

		// Inject one CallerValidation error on Apply.
		env.eng.mu.Lock()
		env.eng.applyErrQueue = []error{errMapValidation}
		env.eng.mu.Unlock()

		drainCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		defer cancel()
		err = env.rt.DrainApply(drainCtx)
		require.ErrorIs(t, err, errMapValidation, "DrainApply must return CallerValidation promptly without spinning until timeout")
		require.NoError(t, env.rt.UnhealthyError())
		require.False(t, env.rt.ApplyStalled())

		// A subsequent valid committed write must NOT be permanently wedged!
		st2, err := env.eng.StageOnly(env.rt, mapOp{Key: "v2", Val: "ok2"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st2.Append))
		env.rt.AdvanceCommit(2)

		drainCtx2, cancel2 := context.WithTimeout(ctx, time.Second)
		defer cancel2()
		require.NoError(t, env.rt.DrainApply(drainCtx2), "subsequent valid write must not be permanently wedged after CallerValidation")
		require.Equal(t, uint64(2), env.rt.AppliedLSN())
		val, ok := env.eng.Get("v2")
		require.True(t, ok)
		require.Equal(t, "ok2", val)
	})

	t.Run("WaitVisibleNeverMissesWakeupStress", func(t *testing.T) {
		for trial := 0; trial < 150; trial++ {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			env := newTestRuntimeEnv(t, uint32(4100+trial), mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
				c.CommitTracking = true
				c.ApplyNeedsPersistedCommit = true
				c.ExternalCommitPersist = true // background applier cannot apply until P advances
				c.DisableBackgroundApplier = false
			})

			st, err := env.eng.StageOnly(env.rt, mapOp{Key: "w", Val: "1"})
			require.NoError(t, err)
			require.NoError(t, env.w.WaitDurable(st.Append))
			env.rt.AdvanceCommit(1)

			// Race waitVisible against latching fatal health / WipeForInstall.
			startCh := make(chan struct{})
			finDone := make(chan error, 1)
			go func() {
				<-startCh
				finDone <- env.rt.Finish(ctx, st)
			}()
			go func() {
				<-startCh
				if trial%2 == 0 {
					env.rt.RecordReadError(errMapFatalStorage)
				} else {
					_ = env.rt.WipeForInstall()
				}
			}()
			close(startCh)

			select {
			case finErr := <-finDone:
				require.ErrorIs(t, finErr, ErrMutationOutcomeUnknown)
			case <-ctx.Done():
				cancel()
				t.Fatalf("trial %d: waitVisible missed wakeup and hung until timeout", trial)
			}
			cancel()
		}
	})
}

type recordingLocalSyncHook struct {
	mu      sync.Mutex
	records []wal.Record
}

func (h *recordingLocalSyncHook) OnMutation(ctx context.Context, rec wal.Record) error {
	h.mu.Lock()
	h.records = append(h.records, rec)
	h.mu.Unlock()
	return ctx.Err()
}

func (h *recordingLocalSyncHook) OnMutationWithLocalSync(ctx context.Context, rec wal.Record, waitLocal func() error) error {
	h.mu.Lock()
	h.records = append(h.records, rec)
	h.mu.Unlock()
	if waitLocal != nil {
		if err := waitLocal(); err != nil {
			return err
		}
	}
	return ctx.Err()
}

type recordingTailPublisher struct {
	mu      sync.Mutex
	records []wal.Record
}

func (p *recordingTailPublisher) Publish(rec wal.Record) {
	p.mu.Lock()
	p.records = append(p.records, rec)
	p.mu.Unlock()
}

// TestRuntimeFinishCanceledContextStillDeliversToHookAndTail verifies that a
// context canceled after Stage but before Finish still hands the staged record
// to the ReplicationHook (and TailPublisher when no hook is installed) so the
// replication Tail never gets an LSN gap that stalls unrelated writes.
func TestRuntimeFinishCanceledContextStillDeliversToHookAndTail(t *testing.T) {
	t.Run("LocalSyncHookReceivesCanceledRecord", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 2051, mapEngineConfig{Mode: VisibilityCommitOverlay}, func(c *RuntimeConfig) {
			c.CommitTracking = true
		})
		hook := &recordingLocalSyncHook{}
		env.rt.SetReplicationHook(hook)

		st, err := env.eng.StageOnly(env.rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		require.Equal(t, uint64(1), st.ID.LSN)

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		err = env.rt.Finish(canceledCtx, st)
		require.ErrorIs(t, err, ErrMutationOutcomeUnknown)
		require.ErrorIs(t, err, context.Canceled)

		hook.mu.Lock()
		got := append([]wal.Record(nil), hook.records...)
		hook.mu.Unlock()
		require.Len(t, got, 1, "canceled Finish must still hand staged record to LocalSyncReplicationHook")
		require.Equal(t, uint64(1), got[0].LSN)
	})

	t.Run("StandaloneTailReceivesCanceledRecord", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 2052, mapEngineConfig{Mode: VisibilityCommitOverlay}, func(c *RuntimeConfig) {
			c.CommitTracking = false
		})
		tail := &recordingTailPublisher{}
		env.rt.SetTail(tail)

		st, err := env.eng.StageOnly(env.rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		err = env.rt.Finish(canceledCtx, st)
		require.ErrorIs(t, err, ErrMutationOutcomeUnknown)
		require.ErrorIs(t, err, context.Canceled)

		tail.mu.Lock()
		got := append([]wal.Record(nil), tail.records...)
		tail.mu.Unlock()
		require.Len(t, got, 1, "canceled Finish must still publish staged record to TailPublisher")
		require.Equal(t, uint64(1), got[0].LSN)
	})
}

