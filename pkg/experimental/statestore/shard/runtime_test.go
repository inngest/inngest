package shard

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

type testRuntimeEnv struct {
	clk     *sim.SimClock
	walFS   *sim.SimFS
	engFS   *sim.SimFS
	w       *wal.WAL
	coord   *wal.NodeWALCoordinator
	dirty   *DirtySet
	eng     *mapEngine
	rt      *Runtime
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
		c.ApplyMode = ApplyModeManual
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

	// StepApply in KV mode persists commit P first so A <= P remains true.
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
		c.LocalCommitPolicy = LocalCommitInWAL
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

type countingPersistedEngine struct {
	*mapEngine
	reads atomic.Int32
}

func (e *countingPersistedEngine) MaxPersistedLSN() uint64 {
	e.reads.Add(1)
	return e.mapEngine.MaxPersistedLSN()
}

func TestRuntimeFollowerTruncationFloor(t *testing.T) {
	const id = 6
	var eng countingPersistedEngine
	env := newTestRuntimeEnv(t, id, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		eng.mapEngine = c.Engine.(*mapEngine)
		c.Engine = &eng
		c.StartFenced = true
		c.ApplyMode = ApplyModeManual
	})
	require.NoError(t, env.rt.UnfenceFollower(1))
	payload := encodeMapOps(mapOp{Key: "k", Val: "v"})
	eng.reads.Store(0)
	require.NoError(t, env.rt.AppendReplicated([]wal.Record{{
		Type: wal.RecKVOp, ShardID: id, Term: 1, LSN: 1, Payload: payload,
		PrefixHash: wal.NextPrefixHash(0, 1, 1, wal.RecKVOp, payload),
	}}))
	require.Zero(t, eng.reads.Load())
	env.rt.AdvanceCommit(1)
	require.Equal(t, uint64(1), env.rt.CommittedLSN())

	reset := wal.Record{Type: wal.RecShardReset, ShardID: id, Term: 2}
	truncate := wal.Record{Type: wal.RecShardTruncate, ShardID: id, Term: 2}
	eng.reads.Store(0)
	require.ErrorIs(t, env.rt.AppendReplicated([]wal.Record{truncate, reset}), wal.ErrTruncateBelowCommitted)
	require.Equal(t, int32(1), eng.reads.Load())

	eng.reads.Store(0)
	require.NoError(t, env.rt.AppendReplicated([]wal.Record{reset, truncate}))
	require.Equal(t, int32(1), eng.reads.Load())
}

// 4. Follower path: AppendReplicated, mixed control/engine Admit, budget reject, PrefixHash, AdvanceCommit.
func TestRuntimeFollowerAppendReplicatedAndBudgetReject(t *testing.T) {
	var pressureCalls atomic.Int32
	p1 := encodeMapOps(mapOp{Key: "k1", Val: "v1"})
	p2 := encodeMapOps(mapOp{Key: "k2", Val: "v2"})

	// Budget contains exactly 1 record (len(p1) + 4 bytes).
	env := newTestRuntimeEnv(t, 6, mapEngineConfig{
		Mode:        VisibilityApplied,
		BudgetBytes: int64(len(p1) + 4),
	}, func(c *RuntimeConfig) {
		c.StartFenced = true
		c.ApplyMode = ApplyModeManual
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
		c.ApplyMode = ApplyModeManual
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
		c.ApplyMode = ApplyModeManual
		c.CommitTracking = true
	})

	// stage two records: LSN 1 has 2 ops (will partially apply), LSN 2 uncommitted.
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
			c.ApplyMode = ApplyModeManual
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
			c.ApplyMode = ApplyModeManual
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
			c.ApplyMode = ApplyModeManual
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
			c.ApplyMode = ApplyModeManual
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
			c.ApplyMode = ApplyModeManual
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
			c.ApplyMode = ApplyModeManual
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
		c.ApplyMode = ApplyModeManual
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
	require.Equal(t, uint64(1), env.rt.ReclaimFloor(), "live pin must keep F <= pinLSN")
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

// TestRuntimeReclaimWhileFenced checks ReclaimWAL on a fenced shard.  a
// follower in catchup has applied only committed records, so it checkpoints
// and moves its WAL floor.  without that the shared WAL keeps every segment
// from the fence on.  a former primary with applied records above the commit
// point does not checkpoint, because a truncate can remove those records.
func TestRuntimeReclaimWhileFenced(t *testing.T) {
	ctx := context.Background()
	t.Run("committed", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 44, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.ApplyMode = ApplyModeManual
		})
		for i := 1; i <= 2; i++ {
			st, err := env.eng.StageOnly(env.rt, mapOp{Key: fmt.Sprintf("k%d", i), Val: "v"})
			require.NoError(t, err)
			require.NoError(t, env.w.WaitDurable(st.Append))
		}
		env.rt.AdvanceCommit(2)
		require.NoError(t, env.rt.DrainApply(ctx))
		_, _, _, err := env.rt.Fence()
		require.NoError(t, err)
		require.NoError(t, env.rt.ReclaimWAL(ctx))
		require.Equal(t, uint64(2), env.rt.CheckpointLSN())
		require.Equal(t, uint64(3), env.rt.ReclaimFloor())
	})
	t.Run("applied_above_commit", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 45, mapEngineConfig{Mode: VisibilityPrimaryPreCommit}, func(c *RuntimeConfig) {
			c.RecordType = wal.RecRunOp
			c.VisibilityMode = VisibilityPrimaryPreCommit
			c.AllowPrimaryApplyBeforeCommit = true
			c.CommitTracking = true
			c.ApplyMode = ApplyModeManual
		})
		for i := 1; i <= 3; i++ {
			st, err := env.rt.StageWithHook(encodeMapOps(mapOp{Key: fmt.Sprintf("k%d", i), Val: "v"}), func(id RecordID) error {
				env.rt.AdvancePrimaryAppliedLSN(id.LSN)
				return nil
			})
			require.NoError(t, err)
			require.NoError(t, env.w.WaitDurable(st.Append))
		}
		env.rt.AdvanceCommit(1)
		_, _, _, err := env.rt.Fence()
		require.NoError(t, err)
		require.Greater(t, env.rt.AppliedLSN(), env.rt.CommittedLSN())
		checkpoints := 0
		env.eng.mu.Lock()
		env.eng.onCheckpointHook = func() { checkpoints++ }
		env.eng.mu.Unlock()
		require.NoError(t, env.rt.ReclaimWAL(ctx))
		require.Zero(t, checkpoints, "a fenced shard with applied records above the commit point must not checkpoint")
		require.Zero(t, env.rt.CheckpointLSN())
	})
	t.Run("applied_above_commit_during_pass", func(t *testing.T) {
		// a primary write that passed the fence check before Fence can apply
		// its record above the commit point while a reclaim pass runs.  the
		// pass read the applied LSN before that, so it must not publish a floor.
		env := newTestRuntimeEnv(t, 47, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.AllowPrimaryApplyBeforeCommit = true
			c.ApplyMode = ApplyModeManual
		})
		for i := 1; i <= 2; i++ {
			st, err := env.eng.StageOnly(env.rt, mapOp{Key: fmt.Sprintf("k%d", i), Val: "v"})
			require.NoError(t, err)
			require.NoError(t, env.w.WaitDurable(st.Append))
		}
		env.rt.AdvanceCommit(1)
		require.NoError(t, env.rt.DrainApply(ctx))
		_, _, _, err := env.rt.Fence()
		require.NoError(t, err)
		floor := env.rt.ReclaimFloor()
		env.eng.mu.Lock()
		env.eng.onCheckpointHook = func() { env.rt.AdvancePrimaryAppliedLSN(2) }
		env.eng.mu.Unlock()
		require.NoError(t, env.rt.ReclaimWAL(ctx))
		require.Equal(t, uint64(1), env.rt.CheckpointLSN(), "the pass must checkpoint the committed record")
		require.Greater(t, env.rt.AppliedLSN(), env.rt.CommittedLSN())
		require.Equal(t, floor, env.rt.ReclaimFloor(), "a pass that missed a record above the commit point must not publish a floor")
	})
	t.Run("set_fenced_during_pass", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 46, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.ApplyMode = ApplyModeManual
		})
		st, err := env.eng.StageOnly(env.rt, mapOp{Key: "k", Val: "v"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st.Append))
		env.rt.AdvanceCommit(1)
		require.NoError(t, env.rt.DrainApply(ctx))
		env.eng.mu.Lock()
		env.eng.onCheckpointHook = func() { env.rt.SetFenced(true) }
		env.eng.mu.Unlock()
		floor := env.rt.ReclaimFloor()
		require.NoError(t, env.rt.ReclaimWAL(ctx))
		require.True(t, env.rt.Fenced())
		require.Equal(t, floor, env.rt.ReclaimFloor(), "a fence during the pass must stop the floor publication")
	})
}

func TestRuntimeReclaimDuringReplicatedReset(t *testing.T) {
	env := newTestRuntimeEnv(t, 41, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.ApplyMode = ApplyModeManual
	})
	st, err := env.eng.StageOnly(env.rt, mapOp{Key: "a", Val: "1"})
	require.NoError(t, err)
	require.NoError(t, env.w.WaitDurable(st.Append))
	env.rt.AdvanceCommit(1)
	require.NoError(t, env.rt.DrainApply(context.Background()))
	require.Zero(t, env.rt.CheckpointLSN())
	reset := make(chan struct{})
	resume := make(chan struct{})
	sim.SetPointHook(func(point string) {
		if point == "shard.follower.before_apply_reset" {
			close(reset)
			<-resume
		}
	})
	defer sim.SetPointHook(nil)
	done := make(chan error, 1)
	go func() {
		done <- env.rt.AppendReplicated([]wal.Record{{Type: wal.RecShardReset, ShardID: env.shardID, Term: 2}})
	}()
	select {
	case <-reset:
	case err := <-done:
		t.Fatalf("reset stopped before applying its WAL record, err %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	err = env.rt.ReclaimWAL(ctx)
	safe, _ := env.coord.EffectiveSafeLSN(env.shardID)
	close(resume)
	require.NoError(t, <-done)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Zero(t, safe)
	require.Zero(t, env.rt.CheckpointLSN())
}

func TestRuntimeReclaimExcludesReplicatedReset(t *testing.T) {
	for _, point := range []string{"shard.reclaim.before_start", "shard.reclaim.before_publish_floor"} {
		t.Run(point, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const id = 41
				env := newTestRuntimeEnv(t, id, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
					c.ApplyMode = ApplyModeManual
					c.StartFenced = true
				})
				require.NoError(t, env.rt.UnfenceFollower(1))
				record := func(term uint64, value string) wal.Record {
					p := encodeMapOps(mapOp{Key: "k", Val: value})
					return wal.Record{Type: wal.RecKVOp, ShardID: id, Term: term, LSN: 1,
						Payload: p, PrefixHash: wal.NextPrefixHash(0, term, 1, wal.RecKVOp, p)}
				}
				require.NoError(t, env.rt.AppendReplicated([]wal.Record{record(1, "old")}))
				env.rt.AdvanceCommit(1)
				require.NoError(t, env.rt.DrainApply(t.Context()))
				done := make(chan error, 1)
				var started bool
				sim.SetPointHook(func(name string) {
					if name == point {
						started = true
						go func() {
							done <- env.rt.AppendReplicated([]wal.Record{
								{Type: wal.RecShardReset, ShardID: id, Term: 2},
								record(2, "uncommitted"),
							})
						}()
						synctest.Wait()
						require.Empty(t, done)
					}
				})
				defer sim.SetPointHook(nil)
				if point == "shard.reclaim.before_start" {
					env.eng.deferNextCheckpoints = 1
				}
				require.NoError(t, env.rt.ReclaimWAL(t.Context()))
				require.True(t, started)
				resetErr := <-done
				sim.SetPointHook(nil)
				if point == "shard.reclaim.before_start" {
					require.NoError(t, resetErr)
					require.Zero(t, env.rt.CheckpointLSN())
					require.Zero(t, env.rt.ReclaimFloor())
					require.Zero(t, env.w.PersistedCommittedLSN(id))
				} else {
					require.ErrorIs(t, resetErr, ErrNeedsCatchup)
					_, reset := env.w.ShardResetAnchor(id)
					require.False(t, reset)
				}

				env.walFS.Crash(sim.PowerLossDropAll)
				env.engFS.Crash(sim.PowerLossDropAll)
				w, err := wal.Open(env.walFS, wal.WithClock(env.clk), wal.WithPerShardLSN(true))
				require.NoError(t, err)
				defer w.Close()
				eng := newMapEngine(mapEngineConfig{FS: env.engFS, Mode: VisibilityApplied})
				rt, err := OpenRuntime(t.Context(), RuntimeConfig{
					ShardID: id, RecordType: wal.RecKVOp, Engine: eng, Clock: env.clk,
					WAL: w, WALCoord: wal.NewNodeWALCoordinator(w, env.clk),
					VisibilityMode: VisibilityApplied, CommitTracking: true,
					ApplyMode: ApplyModeManual, StartFenced: true,
				})
				require.NoError(t, err)
				defer rt.Close()
				require.Equal(t, uint64(1), rt.DurableLSN())
				value, ok := eng.Get("k")
				if resetErr == nil {
					require.Zero(t, rt.CommittedLSN())
					require.Zero(t, rt.AppliedLSN())
					require.False(t, ok)
				} else {
					require.Equal(t, uint64(1), rt.CommittedLSN())
					require.True(t, ok)
					require.Equal(t, "old", value)
				}
			})
		})
	}
}

func TestRuntimeReclaimResetDuringCheckpoint(t *testing.T) {
	env := newTestRuntimeEnv(t, 41, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.ApplyMode = ApplyModeManual
	})
	st, err := env.eng.StageOnly(env.rt, mapOp{Key: "a", Val: "1"})
	require.NoError(t, err)
	require.NoError(t, env.w.WaitDurable(st.Append))
	env.rt.AdvanceCommit(1)
	require.NoError(t, env.rt.DrainApply(context.Background()))
	env.eng.onCheckpointHook = func() {
		env.dirty.TakeDirty(nil)
		env.coord.ResetShardCheckpoint(env.shardID, 1)
	}
	require.NoError(t, env.rt.ReclaimWAL(context.Background()))
	require.Zero(t, env.rt.CheckpointLSN())
	require.Equal(t, uint64(1), env.rt.ReclaimFloor())
	require.Equal(t, []uint32{env.shardID}, env.dirty.TakeDirty(nil))

	env.eng.onCheckpointHook = nil
	require.NoError(t, env.rt.ReclaimWAL(context.Background()))
	safe, registered := env.coord.EffectiveSafeLSN(env.shardID)
	require.True(t, registered)
	require.Equal(t, uint64(2), safe)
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
			ShardID:        50,
			Engine:         eng,
			WAL:            w,
			WALCoord:       coord,
			Clock:          clk,
			CommitTracking: true,
			ApplyMode:      ApplyModeManual,
		})
		require.NoError(t, err)
		// Fresh open: K=0, R=0 -> F MUST be K+1 = 1 (never 0!).
		require.Equal(t, uint64(1), rt.ReclaimFloor())
		safe, reg := coord.EffectiveSafeLSN(50)
		require.True(t, reg)
		require.Equal(t, uint64(1), safe)

		// stage two records: commit & persist LSN 1, leave LSN 2 uncommitted!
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
			ShardID:        50,
			Engine:         eng2,
			WAL:            w2,
			WALCoord:       coord2,
			Clock:          clk,
			CommitTracking: true,
			ApplyMode:      ApplyModeManual,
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
			ShardID:           51,
			Engine:            eng3,
			WAL:               w3,
			WALCoord:          coord3,
			Clock:             clk,
			CommitTracking:    false,
			LocalCommitPolicy: LocalCommitPersist,
			ApplyMode:         ApplyModeManual,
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
			ShardID:        51,
			Engine:         eng4,
			WAL:            w4,
			WALCoord:       coord4,
			Clock:          clk,
			CommitTracking: true,
			ApplyMode:      ApplyModeManual,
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
					ShardID:   51,
					Engine:    eng,
					WAL:       w,
					WALCoord:  coord,
					Clock:     clk,
					ApplyMode: ApplyModeManual,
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
				ShardID:   52,
				Engine:    eng,
				WAL:       w,
				WALCoord:  coord,
				Clock:     clk,
				ApplyMode: ApplyModeManual,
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
				ShardID:   53,
				Engine:    eng,
				WAL:       w,
				WALCoord:  coord,
				Clock:     clk,
				ApplyMode: ApplyModeManual,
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
			c.ApplyMode = ApplyModeManual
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
			c.ApplyMode = ApplyModeManual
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

	// keep a WithEngine call active while Close starts.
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
					LocalCommitPolicy:         LocalCommitPersist,
					ApplyMode:                 ApplyModeManual,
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
					ApplyMode:                 ApplyModeManual,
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

// WipeForInstall must block concurrent Unfence,
// UnfenceFollower, and AppendTermBarrier across WriteInstallMarker(), bump
// stageGen + drain stagers before wiping, and keep Watermarks().CheckLSNOrder()
// valid immediately after WipeForInstall() even on a checkpointed shard (K > 0).
func TestRuntimeWipeForInstallGatesConcurrentOpsAndKeepsLSNOrderValid(t *testing.T) {
	ctx := context.Background()
	env := newTestRuntimeEnv(t, 2001, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.CommitTracking = false
		c.LocalCommitPolicy = LocalCommitPersist
		c.ApplyNeedsPersistedCommit = true
		c.ApplyMode = ApplyModeManual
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

// PersistCommit and NotifyPersistedCommit racing with
// WipeForInstall (both orderings) must never violate LSNOrder or leak stale P.
func TestRuntimePersistCommitRaceWithWipeForInstall(t *testing.T) {
	ctx := context.Background()

	t.Run("WipeRunsWhilePersistCommitPausedBeforeWAL", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 2002, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.CommitTracking = true
			c.ApplyNeedsPersistedCommit = true
			c.ApplyMode = ApplyModeManual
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
			c.ApplyMode = ApplyModeManual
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

// finish MUST NOT return nil while CommittedLSN < stagedLSN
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
		ShardID:        204,
		Engine:         eng,
		WAL:            w,
		WALCoord:       coord,
		Clock:          clk,
		VisibilityMode: VisibilityCommitOverlay,
		CommitTracking: true,
		ApplyMode:      ApplyModeManual,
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

// waitVisible must wait across a recoverable ClassTransient
// apply error and return nil once runApplier's SimClock backoff retry succeeds.
func TestRuntimeFinishWaitVisibleSurvivesTransientApplyError(t *testing.T) {
	ctx := context.Background()
	env := newTestRuntimeEnv(t, 2006, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.CommitTracking = false
		c.LocalCommitPolicy = LocalCommitPersist
		c.ApplyMode = ApplyModeBackground
		c.ApplierMinBackoff = 10 * time.Millisecond
		c.ApplierMaxBackoff = 40 * time.Millisecond
	})

	var applyAttempts atomic.Int32
	firstDone := make(chan struct{})
	var once sync.Once
	env.rt.SetBackgroundApplyProbes(nil, func() {
		if applyAttempts.Add(1) == 1 {
			once.Do(func() { close(firstDone) })
		}
	})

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

// applyReplayCommittedLocked must NOT silently advance A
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
		ShardID:        207,
		Engine:         stallEng,
		WAL:            w2,
		WALCoord:       coord,
		Clock:          clk,
		VisibilityMode: VisibilityApplied,
		CommitTracking: true,
		ApplyMode:      ApplyModeManual,
	})
	require.Error(t, err, "OpenRuntime must return error when replay apply stalls instead of silently advancing A")
	require.Nil(t, rt)
	_, ok := base.Get("k1")
	require.False(t, ok)
}

// repeated NeedPersistedCommit headroom retries making no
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
		ShardID:          208,
		Engine:           eng,
		WAL:              w,
		WALCoord:         coord,
		Clock:            clk,
		VisibilityMode:   VisibilityApplied,
		CommitTracking:   true,
		ApplyMode:        ApplyModeManual,
		StalledThreshold: 1,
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

// ResetFromSnapshot failing at RemoveInstallMarker must
// keep CheckLSNOrder() valid, keep healthErr latched, keep NeedsCatchup true,
// and never leave the failed shard registered in WALCoord.
func TestRuntimeResetFromSnapshotRemoveMarkerFailureRollsBackCleanly(t *testing.T) {
	ctx := context.Background()
	env := newTestRuntimeEnv(t, 2011, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.CommitTracking = true
		c.ApplyMode = ApplyModeManual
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
	require.NoError(t, wm.CheckLSNOrder(), "CheckLSNOrder must pass after RemoveInstallMarker failure: %+v", wm)
	require.False(t, env.rt.WALRegistered(), "failed install must not leave shard registered in WALCoord")
	require.Equal(t, uint64(0), env.rt.ReclaimFloor())
	require.ErrorIs(t, env.rt.UnhealthyError(), errMapFatalStorage, "healthErr must NOT clear before RemoveInstallMarker succeeds")
	require.True(t, env.rt.NeedsCatchup())
	require.True(t, env.rt.Installing())
}

// concurrent PinWAL during ReclaimWAL must never be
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
		ShardID:           210,
		Engine:            eng,
		WAL:               w,
		Clock:             clk, // standalone WAL (walCoord == nil)
		VisibilityMode:    VisibilityApplied,
		CommitTracking:    false,
		LocalCommitPolicy: LocalCommitPersist,
		ApplyMode:         ApplyModeManual,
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
		c.ApplyMode = ApplyModeManual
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
		c.LocalCommitPolicy = LocalCommitPersist
		c.ApplyMode = ApplyModeBackground
	})

	inWorker := make(chan struct{})
	releaseWorker := make(chan struct{})
	var once sync.Once
	env.rt.SetBackgroundApplyProbes(func() {
		once.Do(func() {
			close(inWorker)
			<-releaseWorker
		})
	}, nil)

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
// in-flight Apply owning applyMu.
func TestRuntimeAdvanceCommitDoesNotBlockBehindApply(t *testing.T) {
	env := newTestRuntimeEnv(t, 2016, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.CommitTracking = true
		c.ApplyMode = ApplyModeManual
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

	// while StepApply owns applyMu, AdvanceCommit(2) MUST complete immediately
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
	require.False(t, blocked, "AdvanceCommit must not block behind in-flight Apply owning applyMu")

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
		ShardID:        2017,
		RecordType:     wal.RecKVOp,
		VisibilityMode: VisibilityApplied,
		Engine:         eng,
		WAL:            w,
		Clock:          clk,
		CommitTracking: true,
		ApplyMode:      ApplyModeManual,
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

	// while PersistCommittedAll owns wal.ckptMu across Fdatasync, AdvanceCommit(2)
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

	require.False(t, advBlocked, "AdvanceCommit must not block behind PersistCommittedAll owning wal.ckptMu")
	require.False(t, applyBlocked, "StepApply must not block behind PersistCommittedAll owning wal.ckptMu")
	require.NoError(t, applyErr)
	require.Equal(t, uint64(2), rt.CommittedLSN())
	require.GreaterOrEqual(t, rt.AppliedLSN(), uint64(1))
	require.NoError(t, rt.DrainApply(context.Background()))
	require.Equal(t, uint64(2), rt.AppliedLSN())
}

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
			ApplyMode:                 ApplyModeManual,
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
			ShardID:        4002,
			RecordType:     wal.RecKVOp,
			VisibilityMode: VisibilityCommitOverlay,
			CommitTracking: true,
			ApplyMode:      ApplyModeManual,
			Engine:         eng,
			WAL:            w,
			WALCoord:       coord,
			Clock:          clk,
			Term:           1,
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

				localCommit := LocalCommitPersist
				if autoPersistInWAL {
					localCommit = LocalCommitInWAL
				}
				rt, err := OpenRuntime(ctx, RuntimeConfig{
					ShardID:           4003,
					RecordType:        wal.RecKVOp,
					VisibilityMode:    VisibilityApplied,
					CommitTracking:    false,
					LocalCommitPolicy: localCommit,
					ApplyMode:         ApplyModeManual,
					Engine:            eng,
					WAL:               w,
					WALCoord:          coord,
					Clock:             clk,
					Term:              1,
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
					ShardID:        4003,
					RecordType:     wal.RecKVOp,
					VisibilityMode: VisibilityApplied,
					CommitTracking: true,
					ApplyMode:      ApplyModeManual,
					Engine:         eng2,
					WAL:            w2,
					WALCoord:       wal.NewNodeWALCoordinator(w2, clk),
					Clock:          clk,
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
			c.LocalCommitPolicy = LocalCommitInWAL
			c.ApplyMode = ApplyModeManual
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

		// CheckLSNOrder must pass before Finish publishes C!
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
			c.LocalCommitPolicy = LocalCommitPersist
			c.ApplyMode = ApplyModeManual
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

		// seal active segment (containing the fresh RecShardReset anchor) and write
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
			c.ApplyMode = ApplyModeManual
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
			c.LocalCommitPolicy = LocalCommitPersist
			c.ApplyMode = ApplyModeManual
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
			c.ApplyMode = ApplyModeManual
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
			c.ApplyMode = ApplyModeManual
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
			c.ApplyMode = ApplyModeManual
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
			c.ApplyMode = ApplyModeManual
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
			ShardID:           sid,
			RecordType:        wal.RecKVOp,
			VisibilityMode:    VisibilityApplied,
			CommitTracking:    false,
			LocalCommitPolicy: LocalCommitPersist,
			ApplyMode:         ApplyModeManual,
			Engine:            eng,
			WAL:               w,
			WALCoord:          wal.NewNodeWALCoordinator(w, clk),
			Clock:             clk,
			Term:              1,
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
			ShardID:        sid,
			RecordType:     wal.RecKVOp,
			VisibilityMode: VisibilityApplied,
			CommitTracking: true,
			ApplyMode:      ApplyModeManual,
			Engine:         eng2,
			WAL:            w2,
			WALCoord:       coord2,
			Clock:          clk,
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
			ShardID:        4026,
			RecordType:     wal.RecKVOp,
			VisibilityMode: VisibilityApplied,
			ApplyMode:      ApplyModeManual,
			Engine:         eng,
			WAL:            w,
			WALCoord:       wal.NewNodeWALCoordinator(w, clk),
			Clock:          clk,
			Term:           7,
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
			c.ApplyMode = ApplyModeManual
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
		require.True(t, env.rt.ApplyStalled(), "CallerValidation blocking apply must set ApplyStalled() == true")

		// A subsequent valid committed write must NOT be permanently wedged!
		st2, err := env.eng.StageOnly(env.rt, mapOp{Key: "v2", Val: "ok2"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st2.Append))
		env.rt.AdvanceCommit(2)

		drainCtx2, cancel2 := context.WithTimeout(ctx, time.Second)
		defer cancel2()
		require.NoError(t, env.rt.DrainApply(drainCtx2), "subsequent valid write must not be permanently wedged after CallerValidation")
		require.Equal(t, uint64(2), env.rt.AppliedLSN())
		require.False(t, env.rt.ApplyStalled(), "ApplyStalled must clear once apply advances")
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
				c.ApplyMode = ApplyModeExternalPersist // background applier cannot apply until P advances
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
		require.Equal(t, uint64(1), env.rt.CommittedLSN(), "standalone Finish must advance CommittedLSN even when ctx is canceled after local WAL sync")

		tail.mu.Lock()
		got := append([]wal.Record(nil), tail.records...)
		tail.mu.Unlock()
		require.Len(t, got, 1, "canceled Finish must still publish staged record to TailPublisher")
		require.Equal(t, uint64(1), got[0].LSN)
	})
}

type cutVerifyingMapEngine struct {
	*mapEngine
	mu          sync.Mutex
	events      []string
	onVerifyCut func(manifest SnapshotCutManifest, opened any)
	failCutErr  error
}

var _ SnapshotCutVerifier = (*cutVerifyingMapEngine)(nil)

func (e *cutVerifyingMapEngine) OpenInstalledSnapshot(_ context.Context, manifest SnapshotCutManifest) (any, error) {
	e.mu.Lock()
	e.events = append(e.events, "open")
	e.mu.Unlock()
	return manifest, nil
}

func (e *cutVerifyingMapEngine) VerifyCut(ctx context.Context, manifest SnapshotCutManifest, opened any) (uint64, error) {
	e.mu.Lock()
	e.events = append(e.events, "verify_cut")
	hook := e.onVerifyCut
	failErr := e.failCutErr
	e.mu.Unlock()
	if hook != nil {
		hook(manifest, opened)
	}
	if failErr != nil {
		return 0, failErr
	}
	return e.mapEngine.VerifyInstalledSnapshot(ctx, manifest.SnapLSN)
}

func TestRuntimeSnapshotCutVerifierAndPrefixHash(t *testing.T) {
	ctx := context.Background()

	t.Run("VerifyCutFailureAbortsBeforeResetAndKeepsMarker", func(t *testing.T) {
		var cvEng *cutVerifyingMapEngine
		env := newTestRuntimeEnv(t, 4101, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.CommitTracking = true
			c.ApplyMode = ApplyModeManual
			cvEng = &cutVerifyingMapEngine{mapEngine: c.Engine.(*mapEngine)}
			c.Engine = cvEng
		})

		env.rt.latchHealthErr(errMapFatalStorage)
		require.NoError(t, env.rt.WipeForInstall())
		require.NoError(t, env.eng.StageSnapshotFiles(5, map[string]string{"k": "v"}, true))

		cvEng.mu.Lock()
		cvEng.failCutErr = errMapBadCut
		cvEng.mu.Unlock()

		err := env.rt.ResetFromSnapshot(ctx, 2, 5, 0x5555)
		require.ErrorIs(t, err, errMapBadCut)

		// VerifyCut ran after OpenInstalledSnapshot and stopped install strictly before WAL reset or marker removal.
		cvEng.mu.Lock()
		require.Equal(t, []string{"open", "verify_cut"}, cvEng.events)
		cvEng.mu.Unlock()

		_, hasReset := env.w.ShardResetAnchor(env.shardID)
		require.False(t, hasReset, "RecShardReset must NOT be appended when VerifyCut fails")
		marked, mErr := env.eng.HasInstallMarker()
		require.NoError(t, mErr)
		require.True(t, marked, "install marker must stay on disk when VerifyCut fails")
		require.True(t, env.rt.NeedsCatchup(), "needsCatchup must stay true when VerifyCut fails")
		require.True(t, env.rt.Fenced(), "fenced must stay true when VerifyCut fails")
		require.ErrorIs(t, env.rt.UnhealthyError(), errMapFatalStorage, "health latch must NOT clear when VerifyCut fails")
	})

	t.Run("VerifyCutRunsStrictlyBeforeWALReset", func(t *testing.T) {
		var cvEng *cutVerifyingMapEngine
		env := newTestRuntimeEnv(t, 4102, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.CommitTracking = true
			c.ApplyMode = ApplyModeManual
			cvEng = &cutVerifyingMapEngine{mapEngine: c.Engine.(*mapEngine)}
			c.Engine = cvEng
		})

		env.rt.latchHealthErr(errMapFatalStorage)
		require.NoError(t, env.rt.WipeForInstall())
		require.NoError(t, env.eng.StageSnapshotFiles(5, map[string]string{"k": "v"}, true))

		verifyCutSawCleanPreReset := false
		cvEng.mu.Lock()
		cvEng.onVerifyCut = func(manifest SnapshotCutManifest, _ any) {
			require.Equal(t, uint64(5), manifest.SnapLSN)
			require.Equal(t, uint64(0x6666), manifest.PrefixHash)
			_, hasReset := env.w.ShardResetAnchor(env.shardID)
			require.False(t, hasReset, "VerifyCut must execute BEFORE RecShardReset is appended")
			marked, mErr := env.eng.HasInstallMarker()
			require.NoError(t, mErr)
			require.True(t, marked, "VerifyCut must execute BEFORE install marker is removed")
			require.ErrorIs(t, env.rt.UnhealthyError(), errMapFatalStorage, "VerifyCut must execute BEFORE health latch clears")
			verifyCutSawCleanPreReset = true
		}
		cvEng.mu.Unlock()

		require.NoError(t, env.rt.ResetFromSnapshot(ctx, 2, 5, 0x6666))
		require.True(t, verifyCutSawCleanPreReset, "VerifyCut hook must have executed")

		anc, hasReset := env.w.ShardResetAnchor(env.shardID)
		require.True(t, hasReset)
		require.Equal(t, uint64(5), anc.LSN)
		require.Equal(t, uint64(0x6666), anc.PrefixHash)
		marked, mErr := env.eng.HasInstallMarker()
		require.NoError(t, mErr)
		require.False(t, marked)
		require.False(t, env.rt.NeedsCatchup())
		require.NoError(t, env.rt.UnhealthyError())
	})

	t.Run("ZeroPrefixHashAtPositiveSnapLSNRejectedBeforeReset", func(t *testing.T) {
		var cvEng *cutVerifyingMapEngine
		env := newTestRuntimeEnv(t, 4103, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.CommitTracking = true
			c.ApplyMode = ApplyModeManual
			cvEng = &cutVerifyingMapEngine{mapEngine: c.Engine.(*mapEngine)}
			c.Engine = cvEng
		})

		env.rt.latchHealthErr(errMapFatalStorage)
		require.NoError(t, env.rt.WipeForInstall())
		require.NoError(t, env.eng.StageSnapshotFiles(5, map[string]string{"k": "v"}, true))

		err := env.rt.ResetFromSnapshot(ctx, 2, 5, 0)
		require.ErrorIs(t, err, wal.ErrPrefixHashMismatch)

		cvEng.mu.Lock()
		require.Empty(t, cvEng.events, "zero prefixHash at snapLSN > 0 must fail before opening snapshot")
		cvEng.mu.Unlock()

		_, hasReset := env.w.ShardResetAnchor(env.shardID)
		require.False(t, hasReset)
		marked, mErr := env.eng.HasInstallMarker()
		require.NoError(t, mErr)
		require.True(t, marked)
		require.True(t, env.rt.NeedsCatchup())
		require.True(t, env.rt.Fenced())
		require.ErrorIs(t, env.rt.UnhealthyError(), errMapFatalStorage)

		// Empty snapshot (snapLSN == 0, prefixHash == 0) remains valid.
		require.NoError(t, env.eng.StageSnapshotFiles(0, nil, true))
		require.NoError(t, env.rt.ResetFromSnapshot(ctx, 2, 0, 0))
		require.False(t, env.rt.NeedsCatchup())
	})
}

func TestRuntimeWipeForInstallFastFailsConcurrentReads(t *testing.T) {
	env := newTestRuntimeEnv(t, 4104, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.CommitTracking = true
		c.ApplyMode = ApplyModeManual
	})

	wipeEntered := make(chan struct{})
	releaseWipe := make(chan struct{})
	var enteredOnce sync.Once
	sim.SetPointHook(func(name string) {
		if name == "shard.install.before_marker" {
			enteredOnce.Do(func() {
				close(wipeEntered)
				<-releaseWipe
			})
		}
	})
	defer sim.SetPointHook(nil)

	wipeDone := make(chan error, 1)
	go func() {
		wipeDone <- env.rt.WipeForInstall()
	}()

	select {
	case <-wipeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WipeForInstall to reach shard.install.before_marker")
	}

	require.True(t, env.rt.Wiping(), "Wiping() must be true while WipeForInstall is active")

	// Concurrent reads MUST fail immediately with transient ErrFenced without waiting for WipeForInstall.
	readErrCh := make(chan error, 8)
	for range 8 {
		go func() {
			readErrCh <- env.rt.WithEngine(func(_ Engine) error {
				return nil
			})
		}()
	}
	for range 8 {
		select {
		case err := <-readErrCh:
			require.ErrorIs(t, err, ErrFenced, "read during WipeForInstall must fast-fail with ErrFenced")
		case <-time.After(500 * time.Millisecond):
			close(releaseWipe)
			t.Fatal("read blocked waiting for WipeForInstall")
		}
	}

	// Non-waiting WithEnginePinned(false, ...) must also fast-fail during WipeForInstall.
	pinErr := env.rt.WithEnginePinned(false, func(_ Engine) error {
		return nil
	})
	require.ErrorIs(t, pinErr, ErrFenced, "WithEnginePinned(false) during WipeForInstall must fast-fail with ErrFenced")

	close(releaseWipe)
	require.NoError(t, <-wipeDone)
	require.False(t, env.rt.Wiping(), "Wiping() must clear after WipeForInstall returns")
}

func TestRuntimeHealthChPinWALAfterCloseAndMarkerAlias(t *testing.T) {
	// ErrInstallMarkerIndeterminate must alias installmarker.ErrIndeterminate directly.
	require.Equal(t, installmarker.ErrIndeterminate, ErrInstallMarkerIndeterminate)
	require.ErrorIs(t, ErrInstallMarkerIndeterminate, installmarker.ErrIndeterminate)

	env := newTestRuntimeEnv(t, 4105, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.CommitTracking = true
		c.ApplyMode = ApplyModeManual
	})

	// HealthCh starts open, closes on fatal error, and reopens ONLY on install complete.
	hch1 := env.rt.HealthCh()
	select {
	case <-hch1:
		t.Fatal("HealthCh must be open when healthy")
	default:
	}

	fatalErr := WrapClass(ClassFatalStorage, errors.New("boom-fatal"))
	env.rt.RecordEngineOpError(fatalErr)
	select {
	case <-hch1:
	case <-time.After(time.Second):
		t.Fatal("HealthCh did not close after latching fatal error")
	}

	// WipeForInstall + AbortSnapshotInstall must keep HealthCh closed.
	require.NoError(t, env.rt.WipeForInstall())
	require.NoError(t, env.rt.AbortSnapshotInstall())
	select {
	case <-env.rt.HealthCh():
	default:
		t.Fatal("HealthCh must stay closed after aborted install")
	}

	// Completed ResetFromSnapshot clears health error and installs a fresh open HealthCh.
	require.NoError(t, env.rt.WipeForInstall())
	require.NoError(t, env.eng.StageSnapshotFiles(0, nil, true))
	require.NoError(t, env.rt.ResetFromSnapshot(context.Background(), 1, 0, 0))
	hch2 := env.rt.HealthCh()
	select {
	case <-hch2:
		t.Fatal("HealthCh must be open after completed snapshot install")
	default:
	}

	// WaitReadVisible consults installed ReadCommitWaiter even when lsn <= CommittedLSN.
	require.NoError(t, env.rt.Unfence(1))
	waiterErr := errors.New("lease-lost")
	var waitedLSN atomic.Uint64
	env.rt.SetReadCommitWaiter(ReadCommitWaiterFunc(func(_ context.Context, lsn uint64) error {
		waitedLSN.Store(lsn)
		return waiterErr
	}))
	err := env.rt.WaitReadVisible(context.Background(), 0)
	require.ErrorIs(t, err, waiterErr)

	// Close closes HealthCh, and PinWAL after Close must NOT leak a coordinator pin.
	require.NoError(t, env.rt.Close())
	select {
	case <-hch2:
	case <-time.After(time.Second):
		t.Fatal("HealthCh must close on Runtime.Close")
	}

	unpin := env.rt.PinWAL(1)
	require.Equal(t, uint64(0), env.rt.MinActivePinLSN(), "PinWAL after Close must not register a pin")
	_, pinned := env.coord.EffectiveSafeLSN(env.shardID)
	require.False(t, pinned, "PinWAL after Close must not leave a leaked pin in NodeWALCoordinator")
	unpin()
}

// advanceCommitGuarded must raise C before calling
// wal.RecordCommittedLSN so a concurrent PersistCommittedAll can never observe
// the WAL commit and advance P past C.
func TestRuntimeAdvanceCommitRaisesCBeforeWALRecordCommit(t *testing.T) {
	env := newTestRuntimeEnv(t, 4201, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.CommitTracking = true
		c.ApplyMode = ApplyModeManual
	})

	// stage exactly 1000 durable records in a single batch so AdvanceCommit can step
	// through 1000 commit raises with minimal setup time.
	const total = 1000
	p := encodeMapOps(mapOp{Key: "k", Val: "v"})
	recs := make([]wal.Record, 0, total)
	var h uint64
	for i := uint64(1); i <= total; i++ {
		h = wal.NextPrefixHash(h, 1, i, wal.RecKVOp, p)
		recs = append(recs, wal.Record{
			Type:       wal.RecKVOp,
			ShardID:    env.shardID,
			Term:       1,
			LSN:        i,
			PrefixHash: h,
			Payload:    p,
		})
	}
	require.NoError(t, env.rt.AppendReplicated(recs))
	require.Equal(t, uint64(total), env.rt.DurableLSN())

	var (
		done      atomic.Bool
		violation atomic.Pointer[string]
		readyWG   sync.WaitGroup
		wg        sync.WaitGroup
	)

	// Readers spin on wal.CommittedLSN FIRST, then Runtime.CommittedLSN.
	// Because advanceCommittedLSN happens-before wal.RecordCommittedLSN,
	// Runtime.CommittedLSN must ALWAYS be >= wal.CommittedLSN.
	for range 4 {
		readyWG.Add(1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			readyWG.Done()
			for !done.Load() {
				wc := env.w.CommittedLSN(env.shardID)
				c := env.rt.CommittedLSN()
				if wc > c {
					msg := fmt.Sprintf("WAL recorded committed LSN %d before Runtime raised C=%d", wc, c)
					violation.CompareAndSwap(nil, &msg)
					return
				}
			}
		}()
	}

	// Concurrent PersistCommittedAll driver checks P <= C and LSNOrder.
	readyWG.Add(1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		readyWG.Done()
		for !done.Load() {
			if env.w.CommittedLSN(env.shardID) > env.w.PersistedCommittedLSN(env.shardID) {
				_ = env.w.PersistCommittedAll()
				wm := env.rt.Watermarks()
				if wm.P > wm.C {
					msg := fmt.Sprintf("P=%d passed C=%d during concurrent PersistCommittedAll", wm.P, wm.C)
					violation.CompareAndSwap(nil, &msg)
					return
				}
				if err := wm.CheckLSNOrder(); err != nil {
					msg := err.Error()
					violation.CompareAndSwap(nil, &msg)
					return
				}
			}
		}
	}()

	readyWG.Wait()
	for i := uint64(1); i <= total; i++ {
		env.rt.AdvanceCommit(i)
		if violation.Load() != nil {
			break
		}
	}
	done.Store(true)
	wg.Wait()

	if v := violation.Load(); v != nil {
		t.Fatal(*v)
	}
}

type countingBgErrEngine struct {
	*mapEngine
	bgCalls   atomic.Int64
	onFirstBg func()
	firstOnce sync.Once
}

func (e *countingBgErrEngine) BackgroundError() error {
	e.bgCalls.Add(1)
	if e.onFirstBg != nil {
		e.firstOnce.Do(e.onFirstBg)
	}
	return nil
}

// waitCommittedWithGen must return nil for an
// already-committed LSN even when unhealthy, wake promptly via HealthCh for an
// uncommitted LSN when unhealthy is latched, and call UnhealthyError at most
// once per wait-loop iteration.
func TestRuntimeWaitCommittedAlreadyCommittedWhenUnhealthyAndSingleHealthCheck(t *testing.T) {
	ctx := context.Background()

	// 1. Already-committed LSN returns nil even after fatal storage error is latched.
	env := newTestRuntimeEnv(t, 4202, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.CommitTracking = true
		c.ApplyMode = ApplyModeManual
	})
	st1, err := env.eng.StageOnly(env.rt, mapOp{Key: "k1", Val: "v1"})
	require.NoError(t, err)
	require.NoError(t, env.w.WaitDurable(st1.Append))
	env.rt.AdvanceCommit(1)
	require.Equal(t, uint64(1), env.rt.CommittedLSN())

	env.rt.RecordReadError(errMapFatalStorage)
	require.ErrorIs(t, env.rt.UnhealthyError(), errMapFatalStorage)

	require.NoError(t, env.rt.WaitCommitted(ctx, 1),
		"already-committed LSN must return nil from WaitCommitted even when shard is unhealthy")

	// 2. Uncommitted LSN wakes promptly on HealthCh and calls UnhealthyError at most once per loop iteration.
	clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(4203))
	engFS := sim.NewSimFS(sim.NewRand(4204))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer w.Close()
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer coord.Close()

	enteredLoop := make(chan struct{})
	baseEng := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})
	eng := &countingBgErrEngine{
		mapEngine: baseEng,
		onFirstBg: func() { close(enteredLoop) },
	}
	rt, err := OpenRuntime(ctx, RuntimeConfig{
		ShardID:        4203,
		RecordType:     wal.RecKVOp,
		VisibilityMode: VisibilityApplied,
		Engine:         eng,
		WAL:            w,
		WALCoord:       coord,
		Clock:          clk,
		CommitTracking: true,
		ApplyMode:      ApplyModeManual,
		Term:           1,
	})
	require.NoError(t, err)
	defer rt.Close()

	waitErrCh := make(chan error, 1)
	go func() {
		waitErrCh <- rt.WaitCommitted(ctx, 5)
	}()

	select {
	case <-enteredLoop:
	case <-time.After(time.Second):
		t.Fatal("WaitCommitted did not enter wait loop")
	}
	// First loop iteration checked UnhealthyError exactly ONCE before blocking on select.
	require.Equal(t, int64(1), eng.bgCalls.Load(), "WaitCommitted must call UnhealthyError at most once per loop iteration")

	// Latch fatal error -> WaitCommitted must wake immediately on HealthCh and return the error.
	rt.RecordReadError(errMapFatalStorage)
	select {
	case wErr := <-waitErrCh:
		require.ErrorIs(t, wErr, errMapFatalStorage)
	case <-time.After(time.Second):
		t.Fatal("WaitCommitted did not wake promptly after fatal error was latched")
	}
	// Note: once healthErr is latched, UnhealthyError short-circuits before BackgroundError(),
	// so total BackgroundError calls across the whole wait remains 1.
	require.LessOrEqual(t, eng.bgCalls.Load(), int64(2))
}

type countingValidationStaging struct {
	Staging
	applyCalls atomic.Int64
	failActive atomic.Bool
	failErr    error
}

func (s *countingValidationStaging) Apply(upToLSN uint64) ApplyResult {
	s.applyCalls.Add(1)
	if s.failActive.Load() {
		return ApplyResult{Err: s.failErr}
	}
	return s.Staging.Apply(upToLSN)
}

type countingValidationEngine struct {
	*mapEngine
	st *countingValidationStaging
}

func (e *countingValidationEngine) Staging() Staging { return e.st }

// persistent ClassCallerValidation errors on apply must
// set ApplyStalled() == true without latching health or spinning, and must clear
// ApplyStalled() == false once apply advances.
func TestRuntimePersistentCallerValidationReportsApplyStalledWithoutSpinning(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(4205))
	engFS := sim.NewSimFS(sim.NewRand(4206))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer w.Close()
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer coord.Close()

	baseEng := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})
	stWrap := &countingValidationStaging{
		Staging: baseEng,
		failErr: errMapValidation,
	}
	stWrap.failActive.Store(true)
	eng := &countingValidationEngine{mapEngine: baseEng, st: stWrap}

	rt, err := OpenRuntime(ctx, RuntimeConfig{
		ShardID:        4205,
		RecordType:     wal.RecKVOp,
		VisibilityMode: VisibilityApplied,
		Engine:         eng,
		WAL:            w,
		WALCoord:       coord,
		Clock:          clk,
		CommitTracking: true,
		ApplyMode:      ApplyModeBackground,
		Term:           1,
	})
	require.NoError(t, err)
	defer rt.Close()

	st1, err := baseEng.StageOnly(rt, mapOp{Key: "k1", Val: "v1"})
	require.NoError(t, err)
	require.NoError(t, w.WaitDurable(st1.Append))
	rt.AdvanceCommit(1)

	require.Eventually(t, func() bool {
		return rt.ApplyStalled()
	}, 2*time.Second, time.Millisecond, "persistent ClassCallerValidation must report ApplyStalled() == true")
	require.NoError(t, rt.UnhealthyError(), "ClassCallerValidation must never latch health")
	require.Equal(t, uint64(0), rt.AppliedLSN())

	// Repeated wakes/DrainApply at the same C must NOT spin Apply.
	callsAtStall := stWrap.applyCalls.Load()
	require.ErrorIs(t, rt.DrainApply(ctx), errMapValidation)
	rt.WakeApplier()
	time.Sleep(15 * time.Millisecond)
	require.Equal(t, callsAtStall, stWrap.applyCalls.Load(), "applier must not spin on cached CallerValidation")
	require.True(t, rt.ApplyStalled())

	// Commit LSN 2 while validation failure is still persistent: retries once, stays stalled without spinning.
	st2, err := baseEng.StageOnly(rt, mapOp{Key: "k2", Val: "v2"})
	require.NoError(t, err)
	require.NoError(t, w.WaitDurable(st2.Append))
	rt.AdvanceCommit(2)
	require.Eventually(t, func() bool {
		return stWrap.applyCalls.Load() == callsAtStall+1
	}, 2*time.Second, time.Millisecond)
	time.Sleep(15 * time.Millisecond)
	require.Equal(t, callsAtStall+1, stWrap.applyCalls.Load())
	require.True(t, rt.ApplyStalled(), "ApplyStalled must remain true while persistent validation blocks apply")
	require.NoError(t, rt.UnhealthyError())

	// Clear validation error and commit LSN 3 -> apply advances and ApplyStalled clears.
	stWrap.failActive.Store(false)
	st3, err := baseEng.StageOnly(rt, mapOp{Key: "k3", Val: "v3"})
	require.NoError(t, err)
	require.NoError(t, w.WaitDurable(st3.Append))
	rt.AdvanceCommit(3)

	require.Eventually(t, func() bool {
		return rt.AppliedLSN() == 3 && !rt.ApplyStalled()
	}, 2*time.Second, time.Millisecond, "ApplyStalled must clear once apply advances")
}

// AdvanceCommit must wake the applier strictly BEFORE
// broadcasting commit waiters.
func TestRuntimeAdvanceCommitWakesApplierBeforeCommitWaiters(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	engFS := sim.NewSimFS(sim.NewRand(4207))
	eng := newMapEngine(mapEngineConfig{FS: engFS, Mode: VisibilityApplied})

	applierParked := make(chan struct{})
	applierRelease := make(chan struct{})
	var parkOnce sync.Once

	rt, err := OpenRuntime(ctx, RuntimeConfig{
		ShardID:        4207,
		RecordType:     wal.RecKVOp,
		VisibilityMode: VisibilityApplied,
		Engine:         eng,
		Clock:          clk,
		CommitTracking: true,
		ApplyMode:      ApplyModeBackground,
		Term:           1,
		OnRuntimeCreated: func(r *Runtime) {
			r.SetBackgroundApplyProbes(func() {
				parkOnce.Do(func() {
					close(applierParked)
					<-applierRelease
				})
			}, nil)
		},
	})
	require.NoError(t, err)
	defer func() {
		close(applierRelease)
		require.NoError(t, rt.Close())
	}()

	// Park the background applier goroutine inside BeforeBackgroundApply so it
	// cannot consume tokens from rt.applyWakeCh during our ordering check.
	rt.WakeApplier()
	select {
	case <-applierParked:
	case <-time.After(time.Second):
		t.Fatal("background applier did not park")
	}

	st, sErr := eng.StageOnly(rt, mapOp{Key: "k1", Val: "v"})
	require.NoError(t, sErr)
	require.Equal(t, uint64(1), st.ID.LSN)

	// Ensure applyWakeCh is empty before AdvanceCommit.
	select {
	case <-rt.applyWakeCh:
	default:
	}

	// mark a commit waiter present and lock commitWaitMu so
	// broadcastCommitWaiters blocks on entering its lock.
	// Because WakeApplier must execute strictly BEFORE broadcastCommitWaiters,
	// applyWakeCh MUST receive a wake token while commitWaitMu is still held.
	rt.commitWaitTaken.Store(true)
	rt.commitWaitMu.Lock()
	advDone := make(chan struct{})
	go func() {
		defer close(advDone)
		rt.AdvanceCommit(1)
	}()

	select {
	case <-rt.applyWakeCh:
		rt.commitWaitMu.Unlock()
		<-advDone
	case <-time.After(150 * time.Millisecond):
		rt.commitWaitMu.Unlock()
		<-advDone
		t.Fatal("AdvanceCommit attempted broadcastCommitWaiters before WakeApplier")
	}
}

// AbortSnapshotInstall must bump resetGen (and stageGen)
// so any pre-abort apply/visibility generation is invalidated.
func TestRuntimeAbortSnapshotInstallBumpsResetGen(t *testing.T) {
	ctx := context.Background()
	env := newTestRuntimeEnv(t, 4208, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.CommitTracking = true
		c.ApplyMode = ApplyModeManual
	})

	require.NoError(t, env.rt.WipeForInstall())
	beforeStageGen := env.rt.StageGen()
	beforeResetGen := env.rt.ResetGen()

	require.NoError(t, env.rt.AbortSnapshotInstall())

	require.Greater(t, env.rt.StageGen(), beforeStageGen, "AbortSnapshotInstall must bump stageGen")
	require.Greater(t, env.rt.ResetGen(), beforeResetGen, "AbortSnapshotInstall must bump resetGen")

	// Pre-abort resetGen must be rejected as stale by StepApplyUpToWithGen.
	prog, retry, err := env.rt.StepApplyUpToWithGen(ctx, 1, beforeResetGen)
	require.NoError(t, err)
	require.False(t, prog)
	require.False(t, retry)
}

// ResetFromSnapshot must run coordinator reset BEFORE
// PersistCommittedLSN, and must raise K before publishing R so R <= K+1 remains true
// at every intermediate instant and in every emitted trace event.
func TestRuntimeInstallTailOrderAndRNeverExceedsKPlus1(t *testing.T) {
	ctx := context.Background()
	env := newTestRuntimeEnv(t, 4209, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.CommitTracking = true
		c.ApplyMode = ApplyModeManual
	})

	require.NoError(t, env.rt.WipeForInstall())
	require.NoError(t, env.eng.StageSnapshotFiles(5, map[string]string{"a": "b"}, true))

	coordGenBefore := env.coord.ShardResetGen(env.shardID)
	var (
		mu                     sync.Mutex
		persistedAtBeforeCoord uint64
		sawBeforeCoord         bool
		events                 []TraceEvent
		persistedAtWALReset    uint64
		persistedAtCoordReset  uint64
		coordGenAtCoordReset   uint64
	)

	sim.SetPointHook(func(name string) {
		if name == "shard.install.before_coord_reset" {
			mu.Lock()
			sawBeforeCoord = true
			persistedAtBeforeCoord = env.w.PersistedCommittedLSN(env.shardID)
			mu.Unlock()
		}
	})
	defer sim.SetPointHook(nil)

	env.rt.SetTraceSink(func(ev TraceEvent) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, ev)
		switch ev.Action {
		case "InstallAppendWALReset":
			persistedAtWALReset = env.w.PersistedCommittedLSN(env.shardID)
		case "InstallResetCoordinator":
			persistedAtCoordReset = env.w.PersistedCommittedLSN(env.shardID)
			coordGenAtCoordReset = env.coord.ShardResetGen(env.shardID)
		}
	})

	require.NoError(t, env.rt.ResetFromSnapshot(ctx, 2, 5, 0x9999))

	mu.Lock()
	defer mu.Unlock()
	require.True(t, sawBeforeCoord)
	require.Equal(t, uint64(0), persistedAtWALReset,
		"PersistCommittedLSN must NOT run before coordinator reset (InstallAppendWALReset)")
	require.Equal(t, uint64(0), persistedAtBeforeCoord,
		"PersistCommittedLSN must NOT run before shard.install.before_coord_reset")
	require.Greater(t, coordGenAtCoordReset, coordGenBefore,
		"coordinator reset must complete by InstallResetCoordinator")
	require.Equal(t, uint64(5), persistedAtCoordReset,
		"PersistCommittedLSN must complete after coordinator reset")

	for _, ev := range events {
		wm := ev.Watermarks
		if wm.R > 0 {
			require.LessOrEqual(t, wm.R-1, wm.K,
				"emitted trace event %q violated R <= K+1 (R=%d, K=%d)", ev.Action, wm.R, wm.K)
		}
	}
}

// verify HasQ (C <= Q <= D), WAL-less S tracking
// (never silently masking D > S), and assertLSNOrder on P/K raises.
func TestRuntimeLSNOrderQuorumWALlessAndPersistAssert(t *testing.T) {
	ctx := context.Background()

	t.Run("HasQVerifiedOnPrimary", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4210, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.CommitTracking = true
			c.ApplyMode = ApplyModeManual
		})

		st1, err := env.eng.StageOnly(env.rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st1.Append))
		st2, err := env.eng.StageOnly(env.rt, mapOp{Key: "k2", Val: "v2"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st2.Append))

		env.rt.AdvanceCommit(1)
		wm := env.rt.Watermarks()
		require.True(t, wm.HasQ, "CommitTracking primary must report HasQ=true")
		require.Equal(t, uint64(1), wm.Q)
		require.NoError(t, wm.CheckLSNOrder())

		// Setting Q=2 while D=2 and C=1 is valid (C <= Q <= D).
		env.rt.SetQuorumLSN(2)
		wm = env.rt.Watermarks()
		require.Equal(t, uint64(2), wm.Q)
		require.NoError(t, wm.CheckLSNOrder())

		// Setting Q=3 while D=2 on non-buffered primary violates Q <= D.
		env.rt.SetQuorumLSN(3)
		wm = env.rt.Watermarks()
		err = wm.CheckLSNOrder()
		require.Error(t, err)
		require.Contains(t, err.Error(), "Q=3 > D=2")

		// Lowering Q below C violates C <= Q.
		env.rt.quorumLSN.Store(0)
		wm = env.rt.Watermarks()
		err = wm.CheckLSNOrder()
		require.Error(t, err)
		require.Contains(t, err.Error(), "C=1 > Q=0")
		env.rt.quorumLSN.Store(1) // restore valid state before Close
	})

	t.Run("WALlessStagedLSNNotHiddenByD", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		eng := newMapEngine(mapEngineConfig{FS: sim.NewSimFS(sim.NewRand(4211)), Mode: VisibilityApplied})
		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID:        4211,
			RecordType:     wal.RecKVOp,
			VisibilityMode: VisibilityApplied,
			Engine:         eng,
			Clock:          clk,
			ApplyMode:      ApplyModeManual,
			Term:           1,
		})
		require.NoError(t, err)
		defer rt.Close()

		_, err = eng.StageOnly(rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		wm := rt.Watermarks()
		require.Equal(t, uint64(1), wm.S)
		require.Equal(t, uint64(1), wm.D)
		require.NoError(t, wm.CheckLSNOrder())

		// Inject D > S in WAL-less mode: Watermarks must NOT silently raise S to D.
		rt.walLastLSN.Store(2)
		wm = rt.Watermarks()
		require.Equal(t, uint64(2), wm.D)
		require.Equal(t, uint64(1), wm.S)
		err = wm.CheckLSNOrder()
		require.Error(t, err)
		require.Contains(t, err.Error(), "D=2 > S=1")
		rt.walLastLSN.Store(1)
	})

	t.Run("PersistRaiseAssertsLSNOrder", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4212, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.CommitTracking = true
			c.ApplyMode = ApplyModeManual
		})
		st1, err := env.eng.StageOnly(env.rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st1.Append))
		env.rt.AdvanceCommit(1)

		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			env.rt.advancePersistedLSN(99)
		}()
		if InvariantsEnabled {
			require.True(t, panicked, "advancePersistedLSN raising P > C must panic under -tags invariants")
		}
		env.rt.persistedLSN.Store(0)
	})
}

type captureHook struct {
	mu  sync.Mutex
	rec wal.Record
}

func (h *captureHook) OnMutation(_ context.Context, rec wal.Record) error {
	h.mu.Lock()
	h.rec = rec
	h.mu.Unlock()
	return nil
}

// finish must clone s.Record.Payload at most once
// even when both a ReplicationHook and a TailPublisher are attached.
func TestRuntimeFinishClonesPayloadAtMostOnce(t *testing.T) {
	ctx := context.Background()
	env := newTestRuntimeEnv(t, 4213, mapEngineConfig{Mode: VisibilityCommitOverlay}, func(c *RuntimeConfig) {
		c.CommitTracking = false
		c.ApplyMode = ApplyModeManual
	})

	hook := &captureHook{}
	tail := &recordingTailPublisher{}
	env.rt.SetReplicationHook(hook)
	env.rt.SetTail(tail)

	st, err := env.eng.StageOnly(env.rt, mapOp{Key: "k1", Val: "v1"})
	require.NoError(t, err)
	origBuf := st.Record.Payload
	expectedCopy := append([]byte(nil), origBuf...)
	require.NoError(t, env.rt.Finish(ctx, st))

	// Mutating the caller's reusable buffer after Finish must not corrupt hook or tail.
	origBuf[0] ^= 0xff

	hook.mu.Lock()
	hookPayload := hook.rec.Payload
	hook.mu.Unlock()

	tail.mu.Lock()
	require.Len(t, tail.records, 1)
	tailPayload := tail.records[0].Payload
	tail.mu.Unlock()

	require.Equal(t, expectedCopy, hookPayload)
	require.Equal(t, expectedCopy, tailPayload)
	require.NotSame(t, &origBuf[0], &hookPayload[0], "hook must receive a detached clone")
	require.Same(t, &hookPayload[0], &tailPayload[0], "hook and tail must share the single cloned payload")
}

type warnCaptureHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *warnCaptureHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelWarn
}

func (h *warnCaptureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.records = append(h.records, r.Clone())
	h.mu.Unlock()
	return nil
}

func (h *warnCaptureHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *warnCaptureHandler) WithGroup(_ string) slog.Handler      { return h }

func (h *warnCaptureHandler) countWithShardAndErr(shardID uint32) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.records {
		if r.Level != slog.LevelWarn {
			continue
		}
		var hasShard, hasErr bool
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "shard_id" && a.Value.Uint64() == uint64(shardID) {
				hasShard = true
			}
			if a.Key == "err" && a.Value.Any() != nil {
				hasErr = true
			}
			return true
		})
		if hasShard && hasErr {
			n++
		}
	}
	return n
}

// failed WriteInstallMarker and RemoveInstallMarker
// calls must always emit slog.Warn with shard_id and err (never silently dropped).
func TestRuntimeInstallMarkerFailureLogsWarning(t *testing.T) {
	ctx := context.Background()
	handler := &warnCaptureHandler{}
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(handler))
	defer slog.SetDefault(prevLogger)

	env := newTestRuntimeEnv(t, 4214, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.CommitTracking = true
		c.ApplyMode = ApplyModeManual
	})

	// 1. Failing WriteInstallMarker inside releaseWALForNeedsCatchupLocked (via ReclaimWAL).
	env.rt.needsCatchup.Store(true)
	env.eng.mu.Lock()
	env.eng.writeMarkerErr = errors.New("disk-full-marker-write")
	env.eng.mu.Unlock()

	require.NoError(t, env.rt.ReclaimWAL(ctx))
	require.GreaterOrEqual(t, handler.countWithShardAndErr(env.shardID), 1,
		"failed WriteInstallMarker in releaseWALForNeedsCatchupLocked must emit slog.Warn")

	// 2. Failing RemoveInstallMarker inside ResetFromSnapshot.
	beforeCount := handler.countWithShardAndErr(env.shardID)
	env.eng.mu.Lock()
	env.eng.writeMarkerErr = nil
	env.eng.mu.Unlock()
	require.NoError(t, env.rt.WipeForInstall())
	require.NoError(t, env.eng.StageSnapshotFiles(2, map[string]string{"k": "v"}, true))
	removeErr := errors.New("disk-io-marker-remove")
	env.eng.mu.Lock()
	env.eng.removeMarkerErr = removeErr
	env.eng.mu.Unlock()

	err := env.rt.ResetFromSnapshot(ctx, 2, 2, 0x4242)
	require.ErrorIs(t, err, removeErr)
	require.Greater(t, handler.countWithShardAndErr(env.shardID), beforeCount,
		"failed RemoveInstallMarker in ResetFromSnapshot must emit slog.Warn")
}

func TestRuntimePreCommitWatermarkContract(t *testing.T) {
	// 1. Primary with PrimaryPreCommit=true allows A > C up to A <= S.
	validPrimary := Watermarks{
		K: 2, P: 3, C: 4, Q: 4, D: 6, S: 8, A: 8,
		R: 3, F: 3,
		HasQ: true, Primary: true, WALRegistered: true, PrimaryPreCommit: true,
	}
	require.NoError(t, validPrimary.CheckLSNOrder())

	validBufferedPrimary := Watermarks{
		K: 2, P: 3, D: 5, C: 7, Q: 7, S: 9, A: 9,
		R: 3, F: 3,
		HasQ: true, Primary: true, WALRegistered: true, BufferedPrimaryWAL: true, PrimaryPreCommit: true,
	}
	require.NoError(t, validBufferedPrimary.CheckLSNOrder())

	// 2. Follower (Primary=false) MUST STILL reject A > C even when PrimaryPreCommit=true!
	followerViolation := Watermarks{
		K: 2, P: 3, C: 4, D: 6, S: 8, A: 5,
		R: 3, F: 3,
		Primary: false, WALRegistered: true, PrimaryPreCommit: true,
	}
	err := followerViolation.CheckLSNOrder()
	require.Error(t, err)
	require.Contains(t, err.Error(), "A=5 > C=4")

	// 3. All other watermark inequalities remain strictly enforced on PrimaryPreCommit primaries.
	invalidPrimaryCases := []struct {
		name    string
		mutate  func(*Watermarks)
		wantSub string
	}{
		{"A_gt_S", func(w *Watermarks) { w.A = 9 }, "A=9 > S=8"},
		{"K_gt_P", func(w *Watermarks) { w.K = 4; w.R = 4; w.F = 4 }, "K=4 > P=3"},
		{"P_gt_C", func(w *Watermarks) { w.P = 5 }, "P=5 > C=4"},
		{"C_gt_D", func(w *Watermarks) { w.C = 7; w.Q = 7 }, "C=7 > D=6"},
		{"D_gt_S", func(w *Watermarks) { w.D = 9; w.A = 9 }, "D=9 > S=8"},
		{"K_gt_A", func(w *Watermarks) { w.A = 1 }, "K=2 > A=1"},
		{"R_gt_K_plus_1", func(w *Watermarks) { w.R = 4 }, "R=4 > K+1"},
		{"F_gt_K_plus_1", func(w *Watermarks) { w.F = 4 }, "F=4 > K+1"},
	}
	for _, tc := range invalidPrimaryCases {
		t.Run("primary_strict/"+tc.name, func(t *testing.T) {
			w := validPrimary
			tc.mutate(&w)
			wErr := w.CheckLSNOrder()
			require.Error(t, wErr)
			require.Contains(t, wErr.Error(), tc.wantSub)
		})
	}

	// 4. Live Runtime with AllowPrimaryApplyBeforeCommit: primary advances A > C (A <= S),
	//    while follower always has Watermarks().PrimaryPreCommit == false and rejects A > C.
	env := newTestRuntimeEnv(t, 4301, mapEngineConfig{Mode: VisibilityPrimaryPreCommit}, func(c *RuntimeConfig) {
		c.RecordType = wal.RecRunOp
		c.VisibilityMode = VisibilityPrimaryPreCommit
		c.AllowPrimaryApplyBeforeCommit = true
		c.CommitTracking = true
		c.ApplyMode = ApplyModeManual
	})
	require.True(t, env.rt.AllowPrimaryApplyBeforeCommit())
	require.True(t, env.rt.Watermarks().Primary)
	require.True(t, env.rt.Watermarks().PrimaryPreCommit)

	p1 := encodeMapOps(mapOp{Key: "r1", Val: "v1"})
	st1, sErr := env.rt.StageWithHook(p1, func(id RecordID) error {
		env.rt.AdvancePrimaryAppliedLSN(id.LSN)
		return nil
	})
	require.NoError(t, sErr)
	require.NoError(t, env.w.WaitDurable(st1.Append))
	require.Equal(t, uint64(1), env.rt.AppliedLSN())
	require.Equal(t, uint64(0), env.rt.CommittedLSN())
	require.NoError(t, env.rt.Watermarks().CheckLSNOrder())

	// Commit LSN 1 so demotion to follower starts cleanly at A == C == 1.
	env.rt.AdvanceCommit(1)
	require.Equal(t, uint64(1), env.rt.CommittedLSN())

	_, _, _, fErr := env.rt.Fence()
	require.NoError(t, fErr)
	require.NoError(t, env.rt.UnfenceFollower(2))

	wmFol := env.rt.Watermarks()
	require.False(t, wmFol.Primary)
	require.False(t, wmFol.PrimaryPreCommit, "follower Watermarks must never expose PrimaryPreCommit=true")
	require.NoError(t, wmFol.CheckLSNOrder())

	// On follower, AdvancePrimaryAppliedLSN must be rejected (panics under -tags invariants).
	if InvariantsEnabled {
		require.Panics(t, func() {
			env.rt.AdvancePrimaryAppliedLSN(2)
		})
	} else {
		env.rt.AdvancePrimaryAppliedLSN(2)
		require.Equal(t, uint64(1), env.rt.AppliedLSN())
	}
}

func TestRuntimeFinishWaitsForPrimaryCommit(t *testing.T) {
	ctx := context.Background()
	require.Equal(t, "PrimaryPreCommit", VisibilityPrimaryPreCommit.String())

	env := newTestRuntimeEnv(t, 4302, mapEngineConfig{Mode: VisibilityPrimaryPreCommit}, func(c *RuntimeConfig) {
		c.RecordType = wal.RecRunOp
		c.VisibilityMode = VisibilityPrimaryPreCommit
		c.AllowPrimaryApplyBeforeCommit = true
		c.CommitTracking = true
		c.ApplyMode = ApplyModeManual
	})

	// Primary mutates hot slabs before Stage without queueing into follower Staging,
	// advances primary applied LSN, and Finish returns nil as soon as committed.
	p1 := encodeMapOps(mapOp{Key: "run1", Val: "ok"})
	st1, err := env.rt.StageWithHook(p1, func(id RecordID) error {
		env.rt.AdvancePrimaryAppliedLSN(id.LSN)
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, env.w.WaitDurable(st1.Append))

	done := make(chan error, 1)
	go func() {
		done <- env.rt.Finish(ctx, st1)
	}()

	env.rt.AdvanceCommit(st1.ID.LSN)
	select {
	case finErr := <-done:
		require.NoError(t, finErr)
	case <-time.After(2 * time.Second):
		t.Fatal("Finish with VisibilityPrimaryPreCommit blocked waiting for applier")
	}

	// Verify waitVisible still respects fenced, resetGen, term, UnhealthyError, and closed.
	require.NoError(t, env.rt.waitVisible(ctx, st1.ID, st1.ResetGen))
	require.ErrorIs(t, env.rt.waitVisible(ctx, st1.ID, st1.ResetGen+1), ErrFenced)
	wrongTerm := st1.ID
	wrongTerm.Term++
	require.ErrorIs(t, env.rt.waitVisible(ctx, wrongTerm, st1.ResetGen), ErrFenced)

	_, _, _, fErr := env.rt.Fence()
	require.NoError(t, fErr)
	require.ErrorIs(t, env.rt.waitVisible(ctx, st1.ID, st1.ResetGen), ErrFenced)
	require.NoError(t, env.rt.Unfence(1))

	// Stage a fresh record after Unfence, commit it, then latch fatal storage error:
	// waitVisible must return it and Finish must not mask it as success.
	st2, err := env.rt.StageWithHook(encodeMapOps(mapOp{Key: "run2", Val: "ok"}), func(id RecordID) error {
		env.rt.AdvancePrimaryAppliedLSN(id.LSN)
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, env.w.WaitDurable(st2.Append))
	env.rt.AdvanceCommit(st2.ID.LSN)

	env.rt.latchHealthErr(errMapFatalStorage)
	require.ErrorIs(t, env.rt.waitVisible(ctx, st2.ID, st2.ResetGen), errMapFatalStorage)
	finHealthErr := env.rt.Finish(ctx, st2)
	require.ErrorIs(t, finHealthErr, errMapFatalStorage)

	require.NoError(t, env.rt.Close())
	require.ErrorIs(t, env.rt.waitVisible(ctx, st2.ID, st2.ResetGen), ErrClosed)
}

func TestRuntimePreCommitTruncateAndRebuildFromWAL(t *testing.T) {
	ctx := context.Background()

	t.Run("TruncateReturnsErrSuffixAlreadyAppliedOnDemotedPrimary", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4310, mapEngineConfig{Mode: VisibilityPrimaryPreCommit}, func(c *RuntimeConfig) {
			c.RecordType = wal.RecRunOp
			c.VisibilityMode = VisibilityPrimaryPreCommit
			c.AllowPrimaryApplyBeforeCommit = true
			c.CommitTracking = true
			c.ApplyMode = ApplyModeManual
		})

		var staged []Staged
		for i := 1; i <= 4; i++ {
			payload := encodeMapOps(mapOp{Key: fmt.Sprintf("k%d", i), Val: fmt.Sprintf("v%d", i)})
			st, err := env.rt.StageWithHook(payload, func(id RecordID) error {
				env.rt.AdvancePrimaryAppliedLSN(id.LSN)
				return nil
			})
			require.NoError(t, err)
			require.NoError(t, env.w.WaitDurable(st.Append))
			staged = append(staged, st)
		}

		// Commit and persist through LSN 2; LSNs 3..4 are pre-applied uncommitted primary writes.
		env.rt.AdvanceCommit(2)
		require.NoError(t, env.rt.PersistCommit(2))
		require.Equal(t, uint64(4), env.rt.AppliedLSN())
		require.Equal(t, uint64(2), env.rt.CommittedLSN())
		require.Equal(t, uint64(2), env.rt.PersistedCommittedLSN())

		// Fence on demotion: UnfenceFollower must refuse while A=4 > C=2 (staying fenced).
		_, _, _, fErr := env.rt.Fence()
		require.NoError(t, fErr)
		require.ErrorIs(t, env.rt.UnfenceFollower(2), ErrSuffixAlreadyApplied)
		require.True(t, env.rt.Fenced(), "refused UnfenceFollower must keep shard fenced")
		require.False(t, env.rt.ReplicaOnly(), "refused UnfenceFollower must not flip ReplicaOnly while A > C")
		require.NoError(t, env.rt.Watermarks().CheckLSNOrder())

		// Truncate to anchor 1 (below persisted commit 2) must return wal.ErrTruncateBelowCommitted.
		errBelow := env.rt.Truncate(staged[0].Record.Term, 1, staged[0].Record.PrefixHash)
		require.ErrorIs(t, errBelow, wal.ErrTruncateBelowCommitted)
		require.False(t, errors.Is(errBelow, ErrSuffixAlreadyApplied))

		// Truncate to anchor 2 (at persisted commit 2, below pre-applied 4) must return ErrSuffixAlreadyApplied.
		prevStageGen := env.rt.StageGen()
		prevResetGen := env.rt.ResetGen()
		errApplied := env.rt.Truncate(staged[1].Record.Term, 2, staged[1].Record.PrefixHash)
		require.ErrorIs(t, errApplied, ErrSuffixAlreadyApplied)
		require.False(t, errors.Is(errApplied, wal.ErrTruncateBelowCommitted))
		require.Equal(t, prevStageGen, env.rt.StageGen(), "ErrSuffixAlreadyApplied must not bump stageGen")
		require.Equal(t, prevResetGen, env.rt.ResetGen(), "ErrSuffixAlreadyApplied must not bump resetGen")
		require.Equal(t, uint64(4), env.rt.DurableLSN(), "ErrSuffixAlreadyApplied must not truncate WAL")

		// Fallback path: Fence -> TruncateWAL -> RebuildFromWAL(2).
		_, _, _, fErr = env.rt.Fence()
		require.NoError(t, fErr)
		require.NoError(t, env.rt.TruncateWAL(staged[1].Record.Term, 2, staged[1].Record.PrefixHash))
		require.Equal(t, uint64(2), env.rt.DurableLSN())

		var replayedLSNs []uint64
		var gotTarget uint64
		beforeStage := env.rt.StageGen()
		beforeReset := env.rt.ResetGen()
		require.NoError(t, env.rt.RebuildFromWAL(ctx, 2, func(recs []wal.Record, targetLSN uint64) error {
			gotTarget = targetLSN
			for _, rec := range recs {
				replayedLSNs = append(replayedLSNs, rec.LSN)
			}
			return nil
		}))
		require.Equal(t, uint64(2), gotTarget)
		require.Equal(t, []uint64{1, 2}, replayedLSNs)
		require.Greater(t, env.rt.StageGen(), beforeStage)
		require.Greater(t, env.rt.ResetGen(), beforeReset)
		require.Equal(t, uint64(2), env.rt.AppliedLSN())
		require.Equal(t, uint64(2), env.rt.CommittedLSN())
		require.Equal(t, uint64(2), env.rt.DurableLSN())
		require.NoError(t, env.rt.Watermarks().CheckLSNOrder())

		// Once reconciled to A == C == 2, UnfenceFollower succeeds and follower AppendReplicated works.
		require.NoError(t, env.rt.UnfenceFollower(2))
		require.False(t, env.rt.Fenced())
		require.True(t, env.rt.ReplicaOnly())
		require.NoError(t, env.rt.Watermarks().CheckLSNOrder())

		p3 := encodeMapOps(mapOp{Key: "k3-new", Val: "v3-new"})
		h3 := wal.NextPrefixHash(staged[1].Record.PrefixHash, 2, 3, wal.RecRunOp, p3)
		require.NoError(t, env.rt.AppendReplicated([]wal.Record{{
			Type:       wal.RecRunOp,
			ShardID:    env.shardID,
			Term:       2,
			LSN:        3,
			PrefixHash: h3,
			Payload:    p3,
		}}))
		require.NoError(t, env.rt.Watermarks().CheckLSNOrder())
	})

	t.Run("RebuildFromWALDirectTruncatesReplaysAndRebuildAll", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4311, mapEngineConfig{Mode: VisibilityPrimaryPreCommit}, func(c *RuntimeConfig) {
			c.RecordType = wal.RecRunOp
			c.VisibilityMode = VisibilityPrimaryPreCommit
			c.AllowPrimaryApplyBeforeCommit = true
			c.CommitTracking = true
			c.ApplyMode = ApplyModeManual
		})

		for i := 1; i <= 4; i++ {
			payload := encodeMapOps(mapOp{Key: fmt.Sprintf("d%d", i), Val: fmt.Sprintf("v%d", i)})
			st, err := env.rt.StageWithHook(payload, func(id RecordID) error {
				env.rt.AdvancePrimaryAppliedLSN(id.LSN)
				return nil
			})
			require.NoError(t, err)
			require.NoError(t, env.w.WaitDurable(st.Append))
		}
		env.rt.AdvanceCommit(2)
		require.NoError(t, env.rt.PersistCommit(2))

		_, _, _, fErr := env.rt.Fence()
		require.NoError(t, fErr)

		// Direct RebuildFromWAL(2) without prior TruncateWAL reads [1..2], truncates WAL to 2,
		// bumps stageGen+resetGen, and resets watermarks cleanly.
		beforeStage := env.rt.StageGen()
		beforeReset := env.rt.ResetGen()
		var replayed []uint64
		require.NoError(t, env.rt.RebuildFromWAL(ctx, 2, func(recs []wal.Record, targetLSN uint64) error {
			require.Equal(t, uint64(2), targetLSN)
			for _, rec := range recs {
				replayed = append(replayed, rec.LSN)
			}
			env.rt.SetPrimaryAppliedLSN(targetLSN)
			return nil
		}))
		require.Equal(t, []uint64{1, 2}, replayed)
		require.Greater(t, env.rt.StageGen(), beforeStage)
		require.Greater(t, env.rt.ResetGen(), beforeReset)
		require.Equal(t, uint64(2), env.rt.DurableLSN())
		require.Equal(t, uint64(2), env.rt.AppliedLSN())
		require.Equal(t, uint64(2), env.rt.CommittedLSN())
		require.NoError(t, env.rt.Watermarks().CheckLSNOrder())

		// RebuildFromWALAll replays all remaining retained records [1..2].
		var allReplayed []uint64
		require.NoError(t, env.rt.RebuildFromWALAll(ctx, func(recs []wal.Record, targetLSN uint64) error {
			require.Equal(t, uint64(2), targetLSN)
			for _, rec := range recs {
				allReplayed = append(allReplayed, rec.LSN)
			}
			return nil
		}))
		require.Equal(t, []uint64{1, 2}, allReplayed)
		require.NoError(t, env.rt.Watermarks().CheckLSNOrder())
	})

	t.Run("RebuildFromWALRefusesBelowPersistedWritesMarkerAndForgetsShard", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4312, mapEngineConfig{Mode: VisibilityPrimaryPreCommit}, func(c *RuntimeConfig) {
			c.RecordType = wal.RecRunOp
			c.VisibilityMode = VisibilityPrimaryPreCommit
			c.AllowPrimaryApplyBeforeCommit = true
			c.CommitTracking = true
			c.ApplyMode = ApplyModeManual
		})

		for i := 1; i <= 3; i++ {
			payload := encodeMapOps(mapOp{Key: fmt.Sprintf("p%d", i), Val: fmt.Sprintf("v%d", i)})
			st, err := env.rt.StageWithHook(payload, func(id RecordID) error {
				env.rt.AdvancePrimaryAppliedLSN(id.LSN)
				return nil
			})
			require.NoError(t, err)
			require.NoError(t, env.w.WaitDurable(st.Append))
		}
		env.rt.AdvanceCommit(3)
		require.NoError(t, env.rt.PersistCommit(3))
		require.True(t, env.rt.WALRegistered())

		callbackInvoked := false
		err := env.rt.RebuildFromWAL(ctx, 2, func([]wal.Record, uint64) error {
			callbackInvoked = true
			return nil
		})
		require.ErrorIs(t, err, ErrNeedsCatchup)
		require.False(t, callbackInvoked, "below-floor rollback must refuse before invoking replayFn")
		require.True(t, env.rt.NeedsCatchup())
		require.True(t, env.rt.Fenced())
		hasMarker, mErr := env.eng.HasInstallMarker()
		require.NoError(t, mErr)
		require.True(t, hasMarker, "refused rollback must write install.inprogress marker")
		require.False(t, env.rt.WALRegistered(), "refused rollback with durable marker must forget shard")
		require.Equal(t, uint64(0), env.rt.ReclaimFloor())
	})

	t.Run("RebuildFromWALRefusalKeepsWALPinnedOnMarkerWriteError", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4313, mapEngineConfig{Mode: VisibilityPrimaryPreCommit}, func(c *RuntimeConfig) {
			c.RecordType = wal.RecRunOp
			c.VisibilityMode = VisibilityPrimaryPreCommit
			c.AllowPrimaryApplyBeforeCommit = true
			c.CommitTracking = true
			c.ApplyMode = ApplyModeManual
		})

		payload := encodeMapOps(mapOp{Key: "p1", Val: "v1"})
		st, err := env.rt.StageWithHook(payload, func(id RecordID) error {
			env.rt.AdvancePrimaryAppliedLSN(id.LSN)
			return nil
		})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st.Append))
		env.rt.AdvanceCommit(1)
		require.NoError(t, env.rt.PersistCommit(1))

		markerErr := errors.New("marker-io-fail")
		env.eng.mu.Lock()
		env.eng.writeMarkerErr = markerErr
		env.eng.mu.Unlock()

		err = env.rt.RebuildFromWAL(ctx, 0, nil)
		require.ErrorIs(t, err, ErrNeedsCatchup)
		require.ErrorIs(t, err, markerErr)
		require.True(t, env.rt.NeedsCatchup())
		require.True(t, env.rt.WALRegistered(), "must NOT forget shard when install marker write fails")
	})
}

func TestRuntimeWALQueryHelpers(t *testing.T) {
	ctx := context.Background()

	// 1. Nil-WAL safety.
	engNoWAL := newMapEngine(mapEngineConfig{Mode: VisibilityPrimaryPreCommit})
	rtNoWAL, err := OpenRuntime(ctx, RuntimeConfig{
		ShardID:                       4320,
		RecordType:                    wal.RecRunOp,
		VisibilityMode:                VisibilityPrimaryPreCommit,
		AllowPrimaryApplyBeforeCommit: true,
		Engine:                        engNoWAL,
		ApplyMode:                     ApplyModeManual,
	})
	require.NoError(t, err)
	defer func() { _ = rtNoWAL.Close() }()

	require.False(t, rtNoWAL.HasWAL())
	require.False(t, rtNoWAL.WALPerShardLSN())
	require.Equal(t, wal.Stats{}, rtNoWAL.WALStats())
	require.Equal(t, uint64(0), rtNoWAL.WALExcessSealedMaxLSN(1024))
	require.Equal(t, int64(0), rtNoWAL.WALRetainedBytes())
	require.NoError(t, rtNoWAL.WALSealActiveSegment())
	require.Equal(t, 0, rtNoWAL.WALPinnedSegments())

	// 2. WAL-backed queries and SealActiveSegment.
	env := newTestRuntimeEnv(t, 4321, mapEngineConfig{Mode: VisibilityPrimaryPreCommit}, func(c *RuntimeConfig) {
		c.RecordType = wal.RecRunOp
		c.VisibilityMode = VisibilityPrimaryPreCommit
		c.AllowPrimaryApplyBeforeCommit = true
		c.CommitTracking = false
		c.ApplyMode = ApplyModeManual
	})
	require.True(t, env.rt.HasWAL())
	require.True(t, env.rt.WALPerShardLSN())

	for i := 1; i <= 3; i++ {
		st, sErr := env.rt.StageWithHook(encodeMapOps(mapOp{Key: fmt.Sprintf("w%d", i), Val: strings.Repeat("x", 128)}), func(id RecordID) error {
			env.rt.AdvancePrimaryAppliedLSN(id.LSN)
			return nil
		})
		require.NoError(t, sErr)
		require.NoError(t, env.rt.Finish(ctx, st))
	}
	require.Positive(t, env.rt.WALRetainedBytes())
	require.NoError(t, env.rt.WALSealActiveSegment())
	st := env.rt.WALStats()
	require.GreaterOrEqual(t, st.SealedSegments, 1)
	require.Equal(t, uint64(3), env.rt.WALExcessSealedMaxLSN(1))
	require.GreaterOrEqual(t, env.rt.WALPinnedSegments(), 0)
}

type rollbackObserverMapEngine struct {
	*mapEngine
	rollbackCalls atomic.Int32
}

func (e *rollbackObserverMapEngine) OnInstallRollback() {
	e.rollbackCalls.Add(1)
}

type listBackedPreCommitEngine struct {
	mu      sync.Mutex
	dram    map[string]string
	staging *ListStaging
	ckptLSN uint64
	lastLSN uint64
}

func newListBackedPreCommitEngine() *listBackedPreCommitEngine {
	e := &listBackedPreCommitEngine{
		dram: make(map[string]string),
	}
	e.staging = NewListStaging(ListStagingConfig{
		ApplyBatch: func(entries []ListEntry) ListApplyResult {
			e.mu.Lock()
			defer e.mu.Unlock()
			var applied uint64
			for _, ent := range entries {
				ops, err := decodeMapOps(ent.Payload)
				if err != nil {
					return ListApplyResult{AppliedThrough: applied, Err: err}
				}
				for _, op := range ops {
					e.dram[op.Key] = op.Val
				}
				applied = ent.LSN
				if ent.LSN > e.lastLSN {
					e.lastLSN = ent.LSN
				}
			}
			return ListApplyResult{AppliedThrough: applied}
		},
	})
	return e
}

func (e *listBackedPreCommitEngine) Staging() Staging                               { return e.staging }
func (e *listBackedPreCommitEngine) SpillForHeadroom(context.Context, uint64) error { return nil }
func (e *listBackedPreCommitEngine) Checkpoint(context.Context, uint64, func(uint64) (uint64, error)) CheckpointResult {
	e.mu.Lock()
	defer e.mu.Unlock()
	return CheckpointResult{CoveredLSN: e.ckptLSN}
}
func (e *listBackedPreCommitEngine) Recover(context.Context) (uint64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ckptLSN, nil
}
func (e *listBackedPreCommitEngine) WipeLocal() error {
	e.mu.Lock()
	clear(e.dram)
	e.ckptLSN = 0
	e.mu.Unlock()
	return nil
}
func (e *listBackedPreCommitEngine) ClassifyError(error) (ErrorClass, bool) { return ClassNone, false }
func (e *listBackedPreCommitEngine) Close() error                           { return nil }

func (e *listBackedPreCommitEngine) resetAndReplay(recs []wal.Record) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	clear(e.dram)
	for _, rec := range recs {
		if rec.Type != wal.RecRunOp {
			continue
		}
		ops, err := decodeMapOps(rec.Payload)
		if err != nil {
			return err
		}
		for _, op := range ops {
			e.dram[op.Key] = op.Val
		}
	}
	return nil
}

func (e *listBackedPreCommitEngine) getDRAM(key string) (string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	v, ok := e.dram[key]
	return v, ok
}

type localSyncHookFunc func(ctx context.Context, rec wal.Record, waitLocal func() error) error

func (f localSyncHookFunc) OnMutation(ctx context.Context, rec wal.Record) error {
	return f(ctx, rec, func() error { return nil })
}

func (f localSyncHookFunc) OnMutationWithLocalSync(ctx context.Context, rec wal.Record, waitLocal func() error) error {
	return f(ctx, rec, waitLocal)
}

// UnfenceFollower must refuse to flip a
// run primary to follower mode while uncommitted pre-applied writes remain
// in DRAM (A > C), keeping the shard fenced until reconciled.
func TestRuntimePreCommitUnfenceFollowerRefusesAppliedAheadOfCommitted(t *testing.T) {
	ctx := context.Background()
	env := newTestRuntimeEnv(t, 4501, mapEngineConfig{Mode: VisibilityPrimaryPreCommit}, func(c *RuntimeConfig) {
		c.RecordType = wal.RecRunOp
		c.VisibilityMode = VisibilityPrimaryPreCommit
		c.AllowPrimaryApplyBeforeCommit = true
		c.CommitTracking = true
		c.ApplyMode = ApplyModeManual
	})

	var staged []Staged
	for i := 1; i <= 4; i++ {
		payload := encodeMapOps(mapOp{Key: fmt.Sprintf("k%d", i), Val: fmt.Sprintf("v%d", i)})
		st, err := env.rt.StageWithHook(payload, func(id RecordID) error {
			env.rt.AdvancePrimaryAppliedLSN(id.LSN)
			return nil
		})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st.Append))
		staged = append(staged, st)
	}
	env.rt.AdvanceCommit(2)
	require.NoError(t, env.rt.PersistCommit(2))
	require.Equal(t, uint64(4), env.rt.AppliedLSN())
	require.Equal(t, uint64(2), env.rt.CommittedLSN())

	_, _, _, err := env.rt.Fence()
	require.NoError(t, err)

	// UnfenceFollower while A=4 > C=2 must fail closed with ErrSuffixAlreadyApplied.
	err = env.rt.UnfenceFollower(2)
	require.ErrorIs(t, err, ErrSuffixAlreadyApplied)
	require.True(t, env.rt.Fenced(), "refused UnfenceFollower must keep shard fenced")
	require.False(t, env.rt.ReplicaOnly(), "refused UnfenceFollower must not set replicaOnly while A > C")
	require.NoError(t, env.rt.Watermarks().CheckLSNOrder())

	// Reconcile DRAM to C=2 while keeping WAL intact (A=2 == C=2 <= D=4) via BeginFollowerDemotionRebuild + RebuildFromWALAll.
	endDemote := env.rt.BeginFollowerDemotionRebuild()
	var replayed []uint64
	err = env.rt.RebuildFromWALAll(ctx, func(recs []wal.Record, targetLSN uint64) error {
		require.Equal(t, uint64(2), targetLSN)
		for _, rec := range recs {
			replayed = append(replayed, rec.LSN)
		}
		return nil
	})
	endDemote()
	require.NoError(t, err)
	require.Equal(t, []uint64{1, 2}, replayed)
	require.Equal(t, uint64(2), env.rt.AppliedLSN())
	require.Equal(t, uint64(2), env.rt.CommittedLSN())
	require.Equal(t, uint64(4), env.rt.DurableLSN(), "demotion rebuild must preserve durable WAL intact")

	// Now UnfenceFollower succeeds and subsequent AppendReplicated + AdvanceCommit work without panicking.
	require.NoError(t, env.rt.UnfenceFollower(2))
	require.False(t, env.rt.Fenced())
	require.True(t, env.rt.ReplicaOnly())
	require.NoError(t, env.rt.Watermarks().CheckLSNOrder())

	p5 := encodeMapOps(mapOp{Key: "k5", Val: "v5"})
	h5 := wal.NextPrefixHash(staged[3].Record.PrefixHash, 2, 5, wal.RecRunOp, p5)
	require.NoError(t, env.rt.AppendReplicated([]wal.Record{{
		Type:       wal.RecRunOp,
		ShardID:    env.shardID,
		Term:       2,
		LSN:        5,
		PrefixHash: h5,
		Payload:    p5,
	}}))
	require.NoError(t, env.rt.Watermarks().CheckLSNOrder())
}

// RebuildFromWAL on a follower with maxLSN > C must
// replay ONLY committed records [fromLSN..C] into DRAM and re-stage uncommitted
// records (C..effectiveCap] in ListStaging.
func TestRuntimeFollowerRebuildFromWALPreservesUncommittedStaging(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_300_000, 0))
	wfs := sim.NewSimFS(sim.NewRand(4502))
	w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = w.Close() }()

	eng := newListBackedPreCommitEngine()
	rt, err := OpenRuntime(ctx, RuntimeConfig{
		ShardID:                       4502,
		RecordType:                    wal.RecRunOp,
		VisibilityMode:                VisibilityPrimaryPreCommit,
		AllowPrimaryApplyBeforeCommit: true,
		Engine:                        eng,
		WAL:                           w,
		Clock:                         clk,
		CommitTracking:                true,
		StartFenced:                   true,
		ApplyMode:                     ApplyModeManual,
	})
	require.NoError(t, err)
	defer func() { _ = rt.Close() }()
	require.NoError(t, rt.UnfenceFollower(1))

	p1 := encodeMapOps(mapOp{Key: "k1", Val: "v1"})
	p2 := encodeMapOps(mapOp{Key: "k2", Val: "v2"})
	h1 := wal.NextPrefixHash(0, 1, 1, wal.RecRunOp, p1)
	h2 := wal.NextPrefixHash(h1, 1, 2, wal.RecRunOp, p2)
	require.NoError(t, rt.AppendReplicated([]wal.Record{
		{Type: wal.RecRunOp, ShardID: 4502, Term: 1, LSN: 1, PrefixHash: h1, Payload: p1},
		{Type: wal.RecRunOp, ShardID: 4502, Term: 1, LSN: 2, PrefixHash: h2, Payload: p2},
	}))
	rt.AdvanceCommit(1)
	_, _, err = rt.StepApplyUpTo(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, uint64(1), rt.AppliedLSN())
	require.Equal(t, uint64(1), rt.CommittedLSN())
	require.Equal(t, uint64(2), rt.DurableLSN())
	require.Greater(t, eng.staging.Bytes(), int64(0), "LSN 2 must be in ListStaging before rebuild")

	// Rebuild follower up to maxLSN=2 while C=1.
	var replayedLSNs []uint64
	var gotTarget uint64
	require.NoError(t, rt.RebuildFromWAL(ctx, 2, func(recs []wal.Record, targetLSN uint64) error {
		gotTarget = targetLSN
		for _, rec := range recs {
			replayedLSNs = append(replayedLSNs, rec.LSN)
		}
		return eng.resetAndReplay(recs)
	}))

	require.Equal(t, uint64(1), gotTarget, "follower rebuild must pass targetLSN == C")
	require.Equal(t, []uint64{1}, replayedLSNs, "follower rebuild must replay ONLY committed LSNs <= C into DRAM")
	v1, ok1 := eng.getDRAM("k1")
	require.True(t, ok1)
	require.Equal(t, "v1", v1)
	_, ok2 := eng.getDRAM("k2")
	require.False(t, ok2, "uncommitted LSN 2 must NOT be applied into follower DRAM during RebuildFromWAL")
	require.Greater(t, eng.staging.Bytes(), int64(0), "uncommitted LSN 2 must be re-staged into ListStaging")
	require.Equal(t, uint64(1), rt.AppliedLSN())
	require.Equal(t, uint64(1), rt.CommittedLSN())
	require.Equal(t, uint64(2), rt.DurableLSN())
	require.Equal(t, uint64(2), rt.StagedLSN())
	require.NoError(t, rt.Watermarks().CheckLSNOrder())

	// Truncate(1) must cleanly drop uncommitted LSN 2 from WAL and ListStaging without ErrSuffixAlreadyApplied.
	require.NoError(t, rt.Truncate(1, 1, h1))
	require.Equal(t, int64(0), eng.staging.Bytes(), "Truncate(1) must drop re-staged LSN 2 from ListStaging")
	require.Equal(t, uint64(1), rt.DurableLSN())
	require.Equal(t, uint64(1), rt.AppliedLSN())
	_, ok2 = eng.getDRAM("k2")
	require.False(t, ok2, "LSN 2 must remain absent from DRAM after Truncate(1)")
	require.NoError(t, rt.Watermarks().CheckLSNOrder())

	// Re-append LSN 2b, rebuild to 2 while C=1, then commit LSN 2b and verify ListStaging applies it!
	p2b := encodeMapOps(mapOp{Key: "k2", Val: "v2b"})
	h2b := wal.NextPrefixHash(h1, 2, 2, wal.RecRunOp, p2b)
	require.NoError(t, rt.AppendReplicated([]wal.Record{
		{Type: wal.RecRunOp, ShardID: 4502, Term: 2, LSN: 2, PrefixHash: h2b, Payload: p2b},
	}))
	require.NoError(t, rt.RebuildFromWAL(ctx, 2, func(recs []wal.Record, _ uint64) error {
		return eng.resetAndReplay(recs)
	}))
	rt.AdvanceCommit(2)
	_, _, err = rt.StepApplyUpTo(ctx, 2)
	require.NoError(t, err)
	v2b, ok2b := eng.getDRAM("k2")
	require.True(t, ok2b, "re-staged uncommitted record must apply into DRAM once committed")
	require.Equal(t, "v2b", v2b)
	require.Equal(t, uint64(2), rt.AppliedLSN())
	require.Equal(t, int64(0), eng.staging.Bytes())
}

// RebuildFromWAL must block concurrent Stage, Unfence,
// and UnfenceFollower across the entire replay window and recompute live WAL
// truncation needs under stageMu.
func TestRuntimeRebuildFromWALBlocksConcurrentUnfenceAndStage(t *testing.T) {
	ctx := context.Background()
	env := newTestRuntimeEnv(t, 4503, mapEngineConfig{Mode: VisibilityPrimaryPreCommit}, func(c *RuntimeConfig) {
		c.RecordType = wal.RecRunOp
		c.VisibilityMode = VisibilityPrimaryPreCommit
		c.AllowPrimaryApplyBeforeCommit = true
		c.CommitTracking = true
		c.ApplyMode = ApplyModeManual
	})

	for i := 1; i <= 2; i++ {
		st, err := env.rt.StageWithHook(encodeMapOps(mapOp{Key: fmt.Sprintf("r%d", i), Val: "v"}), func(id RecordID) error {
			env.rt.AdvancePrimaryAppliedLSN(id.LSN)
			return nil
		})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st.Append))
	}
	env.rt.AdvanceCommit(1)
	require.NoError(t, env.rt.PersistCommit(1))

	_, _, _, err := env.rt.Fence()
	require.NoError(t, err)

	inReplay := make(chan struct{})
	releaseReplay := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseReplay) }) }
	defer release()
	rebuildDone := make(chan error, 1)
	go func() {
		rebuildDone <- env.rt.RebuildFromWAL(ctx, 1, func(recs []wal.Record, targetLSN uint64) error {
			close(inReplay)
			<-releaseReplay
			return nil
		})
	}()

	<-inReplay

	unfenceDone := make(chan error, 1)
	go func() { unfenceDone <- env.rt.Unfence(2) }()
	unfenceFollowerDone := make(chan error, 1)
	go func() { unfenceFollowerDone <- env.rt.UnfenceFollower(2) }()

	select {
	case uErr := <-unfenceDone:
		t.Fatalf("Unfence completed concurrently during RebuildFromWAL: %v", uErr)
	case fErr := <-unfenceFollowerDone:
		t.Fatalf("UnfenceFollower completed concurrently during RebuildFromWAL: %v", fErr)
	case <-time.After(30 * time.Millisecond):
	}

	_, stageErr := env.rt.Stage(encodeMapOps(mapOp{Key: "slip", Val: "bad"}))
	require.ErrorIs(t, stageErr, ErrFenced, "Stage must be blocked while RebuildFromWAL is running")

	release()
	require.NoError(t, <-rebuildDone)
	require.NoError(t, <-unfenceDone)
	require.NoError(t, <-unfenceFollowerDone)

	// Even when invoked on an unfenced standalone shard, Stage must be blocked during replay.
	require.NoError(t, env.rt.Unfence(3))
	inReplay2 := make(chan struct{})
	releaseReplay2 := make(chan struct{})
	var releaseOnce2 sync.Once
	release2 := func() { releaseOnce2.Do(func() { close(releaseReplay2) }) }
	defer release2()
	rebuildDone2 := make(chan error, 1)
	go func() {
		rebuildDone2 <- env.rt.RebuildFromWALAll(ctx, func([]wal.Record, uint64) error {
			close(inReplay2)
			<-releaseReplay2
			return nil
		})
	}()
	<-inReplay2
	_, stageErr2 := env.rt.Stage(encodeMapOps(mapOp{Key: "slip2", Val: "bad"}))
	require.ErrorIs(t, stageErr2, ErrFenced, "Stage must be rejected with ErrFenced while RebuildFromWALAll is active")
	release2()
	require.NoError(t, <-rebuildDone2)
}

// follower WaitCommitted must succeed across term bumps
// without spurious ErrFenced, SetTerm must wake commit waiters promptly, and
// primary WaitCommitted must wake with ErrFenced across Fence+Truncate+Unfence.
func TestRuntimeWaitCommittedFollowerTermBumpAndPrimaryTruncate(t *testing.T) {
	ctx := context.Background()

	t.Run("FollowerWaitCommittedSucceedsAcrossTermBump", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4504, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.CommitTracking = true
			c.ApplyMode = ApplyModeManual
			c.StartFenced = true
		})
		require.NoError(t, env.rt.UnfenceFollower(1))

		p1 := encodeMapOps(mapOp{Key: "k1", Val: "v1"})
		h1 := wal.NextPrefixHash(0, 1, 1, wal.RecKVOp, p1)
		require.NoError(t, env.rt.AppendReplicated([]wal.Record{
			{Type: wal.RecKVOp, ShardID: env.shardID, Term: 1, LSN: 1, PrefixHash: h1, Payload: p1},
		}))

		waitDone := make(chan error, 1)
		go func() {
			waitDone <- env.rt.WaitCommitted(ctx, 1)
		}()
		time.Sleep(15 * time.Millisecond)

		// Leader changes term 1 -> 2 and replicates LSN 2 in term 2 without truncating LSN 1.
		p2 := encodeMapOps(mapOp{Key: "k2", Val: "v2"})
		h2 := wal.NextPrefixHash(h1, 2, 2, wal.RecKVOp, p2)
		require.NoError(t, env.rt.AppendReplicated([]wal.Record{
			{Type: wal.RecKVOp, ShardID: env.shardID, Term: 2, LSN: 2, PrefixHash: h2, Payload: p2},
		}))
		env.rt.SetTerm(3)

		// Must NOT fail with spurious ErrFenced on follower term advance.
		select {
		case wErr := <-waitDone:
			t.Fatalf("follower WaitCommitted(1) returned prematurely on term bump: %v", wErr)
		case <-time.After(20 * time.Millisecond):
		}

		// Committing LSN 1 must complete WaitCommitted(1) cleanly.
		env.rt.AdvanceCommit(1)
		select {
		case wErr := <-waitDone:
			require.NoError(t, wErr)
		case <-time.After(2 * time.Second):
			t.Fatal("follower WaitCommitted(1) did not wake on AdvanceCommit")
		}
	})

	t.Run("SetTermWakesFinishCommitWaiterPromptly", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4505, mapEngineConfig{Mode: VisibilityCommitOverlay}, func(c *RuntimeConfig) {
			c.CommitTracking = true
			c.ApplyMode = ApplyModeManual
		})
		st, err := env.eng.StageOnly(env.rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st.Append))

		waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		finDone := make(chan error, 1)
		go func() {
			finDone <- env.rt.Finish(waitCtx, st)
		}()
		time.Sleep(15 * time.Millisecond)

		// Advancing term via SetTerm without Fence must wake Finish promptly (not stall until ctx timeout).
		env.rt.SetTerm(2)
		select {
		case fErr := <-finDone:
			require.ErrorIs(t, fErr, ErrMutationOutcomeUnknown)
			require.ErrorIs(t, fErr, ErrFenced)
		case <-time.After(500 * time.Millisecond):
			t.Fatal("SetTerm did not wake commit waiter in Finish")
		}
	})

	t.Run("PrimaryWaitCommittedWakesWithErrFencedOnFenceTruncateUnfence", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4506, mapEngineConfig{Mode: VisibilityCommitOverlay}, func(c *RuntimeConfig) {
			c.CommitTracking = true
			c.ApplyMode = ApplyModeManual
		})
		st, err := env.eng.StageOnly(env.rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st.Append))

		waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		waitDone := make(chan error, 1)
		go func() {
			waitDone <- env.rt.WaitCommitted(waitCtx, st.ID.LSN)
		}()
		time.Sleep(15 * time.Millisecond)

		_, _, _, err = env.rt.Fence()
		require.NoError(t, err)
		require.NoError(t, env.rt.Truncate(1, 0, 0))
		require.NoError(t, env.rt.Unfence(2))

		select {
		case wErr := <-waitDone:
			require.ErrorIs(t, wErr, ErrFenced)
		case <-time.After(500 * time.Millisecond):
			t.Fatal("WaitCommitted did not wake with ErrFenced after Fence+Truncate+Unfence")
		}
	})
}

// Runtime.Finish with VisibilityPrimaryPreCommit and
// CommitTracking must never return nil when CommittedLSN < s.ID.LSN under
// hookDetaching or WALCoord/buffered WAL.
func TestRuntimePrimaryPreCommitFinishNeverAcksUncommittedOnHookDetachOrBuffered(t *testing.T) {
	ctx := context.Background()

	t.Run("HookDetachingClampsAdvanceCommit", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_310_000, 0))
		wfs := sim.NewSimFS(sim.NewRand(4507))
		efs := sim.NewSimFS(sim.NewRand(4508))
		w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithWALDelay(10*time.Second))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()
		coord := wal.NewNodeWALCoordinator(w, clk)

		eng := newMapEngine(mapEngineConfig{FS: efs, Mode: VisibilityPrimaryPreCommit})
		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID:                       4507,
			RecordType:                    wal.RecRunOp,
			VisibilityMode:                VisibilityPrimaryPreCommit,
			AllowPrimaryApplyBeforeCommit: true,
			Engine:                        eng,
			WALCoord:                      coord,
			Clock:                         clk,
			CommitTracking:                true,
			ApplyMode:                     ApplyModeManual,
		})
		require.NoError(t, err)
		defer func() { _ = rt.Close() }()
		coord.SetShardAutoSync(4507, false)

		detachDone := make(chan struct{})
		rt.SetReplicationHook(localSyncHookFunc(func(_ context.Context, rec wal.Record, _ func() error) error {
			// Concurrent SetReplicationHook(nil) sets hookDetaching=true before AdvanceCommit,
			// so AdvanceCommit clamps to DurableLSN (0 < rec.LSN).
			rt.SetReplicationHook(nil)
			close(detachDone)
			rt.AdvanceCommit(rec.LSN)
			return nil
		}))

		st, err := rt.StageWithHook(encodeMapOps(mapOp{Key: "k1", Val: "v1"}), func(id RecordID) error {
			rt.AdvancePrimaryAppliedLSN(id.LSN)
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, uint64(0), rt.DurableLSN())

		finCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		err = rt.Finish(finCtx, st)
		<-detachDone
		require.Error(t, err, "Finish must never ACK an uncommitted pre-commit write after hookDetaching clamped AdvanceCommit")
		require.ErrorIs(t, err, ErrMutationOutcomeUnknown)
		require.Equal(t, uint64(0), rt.CommittedLSN())
	})

	t.Run("WALCoordHookReturningNilWithoutCommitWaitsAndFailsClosed", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_766_310_100, 0))
		wfs := sim.NewSimFS(sim.NewRand(4509))
		efs := sim.NewSimFS(sim.NewRand(4510))
		w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()
		coord := wal.NewNodeWALCoordinator(w, clk)

		eng := newMapEngine(mapEngineConfig{FS: efs, Mode: VisibilityPrimaryPreCommit})
		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID:                       4509,
			RecordType:                    wal.RecRunOp,
			VisibilityMode:                VisibilityPrimaryPreCommit,
			AllowPrimaryApplyBeforeCommit: true,
			Engine:                        eng,
			WALCoord:                      coord,
			Clock:                         clk,
			CommitTracking:                true,
			ApplyMode:                     ApplyModeManual,
		})
		require.NoError(t, err)
		defer func() { _ = rt.Close() }()

		rt.SetReplicationHook(noopReplicationHook{})
		st, err := rt.StageWithHook(encodeMapOps(mapOp{Key: "k2", Val: "v2"}), func(id RecordID) error {
			rt.AdvancePrimaryAppliedLSN(id.LSN)
			return nil
		})
		require.NoError(t, err)

		finCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
		defer cancel()
		err = rt.Finish(finCtx, st)
		require.Error(t, err, "Finish under WALCoord + CommitTracking must not ACK while CommittedLSN < staged LSN")
		require.ErrorIs(t, err, ErrMutationOutcomeUnknown)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})

	// without a hook nothing replicates the record, so Finish must not ack the
	// record on local durability alone.
	t.Run("NoHookNeverAcks", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4515, mapEngineConfig{Mode: VisibilityPrimaryPreCommit}, func(c *RuntimeConfig) {
			c.RecordType = wal.RecRunOp
			c.VisibilityMode = VisibilityPrimaryPreCommit
			c.AllowPrimaryApplyBeforeCommit = true
			c.CommitTracking = true
			c.ApplyMode = ApplyModeManual
			c.WALCoord = nil
		})
		st, err := env.rt.StageWithHook(encodeMapOps(mapOp{Key: "k4", Val: "v4"}), func(id RecordID) error {
			env.rt.AdvancePrimaryAppliedLSN(id.LSN)
			return nil
		})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st.Append))

		finCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
		defer cancel()
		err = env.rt.Finish(finCtx, st)
		require.ErrorIs(t, err, ErrMutationOutcomeUnknown)
		require.ErrorIs(t, err, ErrFenced, "Finish without a hook must fail as fenced, because no hook can commit the record")
		require.Equal(t, uint64(0), env.rt.CommittedLSN())
	})

	// the replication hook must publish the commit before it returns nil.
	// a hook that returns nil below the commit leaves the outcome unknown, so
	// Finish must not ack a record that a new primary can discard.
	t.Run("HookReturningNilWithoutCommitIsOutcomeUnknown", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4517, mapEngineConfig{Mode: VisibilityPrimaryPreCommit}, func(c *RuntimeConfig) {
			c.RecordType = wal.RecRunOp
			c.VisibilityMode = VisibilityPrimaryPreCommit
			c.AllowPrimaryApplyBeforeCommit = true
			c.CommitTracking = true
			c.ApplyMode = ApplyModeManual
			c.WALCoord = nil
		})
		env.rt.SetReplicationHook(noopReplicationHook{})
		st, err := env.rt.StageWithHook(encodeMapOps(mapOp{Key: "k6", Val: "v6"}), func(id RecordID) error {
			env.rt.AdvancePrimaryAppliedLSN(id.LSN)
			return nil
		})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st.Append))

		err = env.rt.Finish(ctx, st)
		require.ErrorIs(t, err, ErrMutationOutcomeUnknown)
		require.Equal(t, uint64(0), env.rt.CommittedLSN())
	})

	// a fence before the commit leaves the outcome unknown.  the record is in
	// the WAL above C, so a later truncate can drop it.
	t.Run("FenceBeforeCommitIsOutcomeUnknown", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4516, mapEngineConfig{Mode: VisibilityPrimaryPreCommit}, func(c *RuntimeConfig) {
			c.RecordType = wal.RecRunOp
			c.VisibilityMode = VisibilityPrimaryPreCommit
			c.AllowPrimaryApplyBeforeCommit = true
			c.CommitTracking = true
			c.ApplyMode = ApplyModeManual
		})
		st, err := env.rt.StageWithHook(encodeMapOps(mapOp{Key: "k5", Val: "v5"}), func(id RecordID) error {
			env.rt.AdvancePrimaryAppliedLSN(id.LSN)
			return nil
		})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st.Append))
		_, _, _, err = env.rt.Fence()
		require.NoError(t, err)
		err = env.rt.Finish(ctx, st)
		require.ErrorIs(t, err, ErrMutationOutcomeUnknown)
		require.ErrorIs(t, err, ErrFenced)
	})
}

// rollbackInstall inside ResetFromSnapshot must invoke
// optional OnInstallRollback() on the engine.
func TestRuntimeResetFromSnapshotInvokesOnInstallRollback(t *testing.T) {
	ctx := context.Background()
	var obsEng *rollbackObserverMapEngine
	env := newTestRuntimeEnv(t, 4511, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.CommitTracking = true
		c.ApplyMode = ApplyModeManual
		obsEng = &rollbackObserverMapEngine{mapEngine: c.Engine.(*mapEngine)}
		c.Engine = obsEng
	})

	require.NoError(t, env.rt.WipeForInstall())
	require.NoError(t, env.eng.StageSnapshotFiles(4, map[string]string{"snap": "v"}, true))

	removeErr := errors.New("injected-remove-marker-fail")
	env.eng.mu.Lock()
	env.eng.removeMarkerErr = removeErr
	env.eng.mu.Unlock()

	err := env.rt.ResetFromSnapshot(ctx, 2, 4, 0x9999)
	require.ErrorIs(t, err, removeErr)
	require.Equal(t, int32(1), obsEng.rollbackCalls.Load(),
		"ResetFromSnapshot rollbackInstall must invoke engine OnInstallRollback() exactly once")
}

// recoverOnOpen must reject unexpected non-control WAL
// record types with wal.ErrInvalidRecord instead of silently dropping them.
func TestRuntimeRecoverOnOpenRejectsUnexpectedRecordType(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_320_000, 0))
	wfs := sim.NewSimFS(sim.NewRand(4512))
	efs := sim.NewSimFS(sim.NewRand(4513))
	w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = w.Close() }()

	// Write a mismatched non-control record type (RecKVOp) to a shard that will be opened as RecRunOp.
	sa, err := w.AppendStagedSync(wal.Record{
		Type:    wal.RecKVOp,
		ShardID: 4512,
		Term:    1,
		Payload: encodeMapOps(mapOp{Key: "legacy", Val: "data"}),
	}, true)
	require.NoError(t, err)
	require.NoError(t, w.WaitDurable(sa))

	eng := newMapEngine(mapEngineConfig{FS: efs, Mode: VisibilityPrimaryPreCommit})
	_, err = OpenRuntime(ctx, RuntimeConfig{
		ShardID:                       4512,
		RecordType:                    wal.RecRunOp,
		VisibilityMode:                VisibilityPrimaryPreCommit,
		AllowPrimaryApplyBeforeCommit: true,
		Engine:                        eng,
		WAL:                           w,
		Clock:                         clk,
		ApplyMode:                     ApplyModeManual,
	})
	require.ErrorIs(t, err, wal.ErrInvalidRecord,
		"recoverOnOpen must reject unexpected non-control WAL record type with wal.ErrInvalidRecord")
}

// without a WAL, a failed stage hook leaves no record at its LSN.  D must
// stay at the last staged record, because Fence reports D as the last LSN
// that a peer must receive.
func TestRuntimeNoWALFailedStageHookKeepsDurableLSN(t *testing.T) {
	ctx := context.Background()
	eng := newMapEngine(mapEngineConfig{Mode: VisibilityPrimaryPreCommit})
	rt, err := OpenRuntime(ctx, RuntimeConfig{
		ShardID:                       4517,
		RecordType:                    wal.RecRunOp,
		VisibilityMode:                VisibilityPrimaryPreCommit,
		AllowPrimaryApplyBeforeCommit: true,
		Engine:                        eng,
		ApplyMode:                     ApplyModeManual,
	})
	require.NoError(t, err)
	defer func() { _ = rt.Close() }()

	_, err = rt.StageWithHook(encodeMapOps(mapOp{Key: "a", Val: "1"}), func(id RecordID) error {
		rt.AdvancePrimaryAppliedLSN(id.LSN)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, uint64(1), rt.DurableLSN())

	hookErr := errors.New("injected stage hook failure")
	_, err = rt.StageWithHook(encodeMapOps(mapOp{Key: "b", Val: "2"}), func(RecordID) error {
		return hookErr
	})
	require.ErrorIs(t, err, hookErr)
	require.Equal(t, uint64(1), rt.DurableLSN(), "a failed hook must not move D to an LSN with no record")

	_, lastLSN, _, err := rt.Fence()
	require.NoError(t, err)
	require.Equal(t, uint64(1), lastLSN)
}

// a run primary moves A to the LSN of each new write.  a record that the
// node got as a follower and that is still only in staging must reach memory
// before the first write after Unfence.  otherwise A passes it and the applier
// never applies it.
func TestRuntimePreCommitUnfenceWaitsForStagedReplicatedTail(t *testing.T) {
	ctx := context.Background()
	env := newTestRuntimeEnv(t, 4518, mapEngineConfig{Mode: VisibilityPrimaryPreCommit}, func(c *RuntimeConfig) {
		c.RecordType = wal.RecRunOp
		c.VisibilityMode = VisibilityPrimaryPreCommit
		c.AllowPrimaryApplyBeforeCommit = true
		c.CommitTracking = true
		c.ApplyMode = ApplyModeManual
		c.StartFenced = true
	})
	require.NoError(t, env.rt.UnfenceFollower(1))

	p1 := encodeMapOps(mapOp{Key: "f1", Val: "1"})
	h1 := wal.NextPrefixHash(0, 1, 1, wal.RecRunOp, p1)
	p2 := encodeMapOps(mapOp{Key: "f2", Val: "2"})
	h2 := wal.NextPrefixHash(h1, 1, 2, wal.RecRunOp, p2)
	require.NoError(t, env.rt.AppendReplicated([]wal.Record{
		{
			Type:       wal.RecRunOp,
			ShardID:    env.shardID,
			Term:       1,
			LSN:        1,
			PrefixHash: h1,
			Payload:    p1,
		},
		{
			Type:       wal.RecRunOp,
			ShardID:    env.shardID,
			Term:       1,
			LSN:        2,
			PrefixHash: h2,
			Payload:    p2,
		},
	}))
	env.rt.AdvanceCommit(1)
	require.NoError(t, env.rt.DrainApply(ctx))
	require.Equal(t, uint64(1), env.rt.AppliedLSN())

	_, _, _, err := env.rt.Fence()
	require.NoError(t, err)
	require.NoError(t, env.rt.Unfence(1))

	stage := func(key string) (Staged, error) {
		return env.rt.StageWithHook(encodeMapOps(mapOp{Key: key, Val: "p"}), func(id RecordID) error {
			env.rt.AdvancePrimaryAppliedLSN(id.LSN)
			return nil
		})
	}
	_, err = stage("p3")
	require.ErrorIs(t, err, ErrFenced, "a write must wait until LSN 2 is in memory")
	require.Equal(t, uint64(1), env.rt.AppliedLSN())

	env.rt.AdvanceCommit(2)
	require.NoError(t, env.rt.DrainApply(ctx))
	_, ok := env.eng.Get("f2")
	require.True(t, ok)
	st, err := stage("p3")
	require.NoError(t, err)
	require.Equal(t, uint64(3), st.ID.LSN)
}

// a runtime that does not own its WAL must not delete WAL segments.  the
// other shards on that WAL still need their records for recovery.
func TestRuntimeReclaimWithKeepReplaySkipsSharedWAL(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_330_000, 0))
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(4519)), wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(512))
	require.NoError(t, err)
	defer func() { _ = w.Close() }()

	open := func(shardID uint32) (*Runtime, *mapEngine) {
		eng := newMapEngine(mapEngineConfig{
			FS:   sim.NewSimFS(sim.NewRand(uint64(shardID))),
			Mode: VisibilityApplied,
		})
		rt, oErr := OpenRuntime(ctx, RuntimeConfig{
			ShardID:        shardID,
			RecordType:     wal.RecKVOp,
			VisibilityMode: VisibilityApplied,
			Engine:         eng,
			WAL:            w,
			Clock:          clk,
			Term:           1,
		})
		require.NoError(t, oErr)
		t.Cleanup(func() { _ = rt.Close() })
		return rt, eng
	}
	rtA, engA := open(4519)
	rtB, engB := open(4520)

	big := strings.Repeat("x", 200)
	for i := range 4 {
		_, err = engB.Put(ctx, rtB, mapOp{Key: fmt.Sprintf("b%d", i), Val: big})
		require.NoError(t, err)
		_, err = engA.Put(ctx, rtA, mapOp{Key: fmt.Sprintf("a%d", i), Val: big})
		require.NoError(t, err)
	}
	require.NoError(t, w.SealActiveSegment())
	_, err = rtA.Checkpoint(ctx, true)
	require.NoError(t, err)

	_, err = rtA.ReclaimWALWithKeepReplay(ctx, 0)
	require.NoError(t, err)

	var got []uint64
	require.NoError(t, w.ReplayShardRange(4520, 1, 0, func(rec wal.Record) error {
		got = append(got, rec.LSN)
		return nil
	}))
	require.Equal(t, []uint64{1, 2, 3, 4}, got, "shard 4520 lost WAL records to another shard's reclaim")
}

// stagingOrderSpy wraps a Staging implementation and observes r.stagedLSN at
// the moment Truncate or Reset runs so tests can verify stagedLSN lowering
// happens under stageMu BEFORE stageMu.Unlock() and before staging cleanup.
type stagingOrderSpy struct {
	Staging
	onTruncate func(afterLSN uint64)
	onReset    func(lsn uint64)
}

func (s *stagingOrderSpy) Truncate(afterLSN uint64) {
	if s.onTruncate != nil {
		s.onTruncate(afterLSN)
	}
	s.Staging.Truncate(afterLSN)
}

func (s *stagingOrderSpy) Reset(lsn uint64) {
	if s.onReset != nil {
		s.onReset(lsn)
	}
	if r, ok := s.Staging.(StagingResetter); ok {
		r.Reset(lsn)
		return
	}
	s.Staging.Truncate(lsn)
}

type stagingOrderSpyEngine struct {
	*mapEngine
	spy *stagingOrderSpy
}

func (e *stagingOrderSpyEngine) Staging() Staging { return e.spy }

// TestRuntimeBufferedPrimaryCommitCapAndStageMuLowering verifies:
//  1. On a buffered primary WAL, AdvanceCommit allows committing through
//     stagedLSN even when DurableLSN is lower, strictly caps commit at
//     stagedLSN when target > stagedLSN, and records min(target, durable) in
//     the WAL when CommitTracking is enabled.
//  2. Truncate, TruncateWAL, AppendShardReset, and AppendReplicated lower
//     r.stagedLSN under stageMu.Lock() strictly before releasing stageMu /
//     mutating staging so concurrent AdvanceCommit cannot see a stale higher
//     stagedLSN bound.
func TestRuntimeBufferedPrimaryCommitCapAndStageMuLowering(t *testing.T) {
	t.Run("BufferedCommitCapAndRecordDurableCommit", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_767_500_000, 0))
		wfs := sim.NewSimFS(sim.NewRand(4601))
		w, err := wal.Open(wfs,
			wal.WithClock(clk),
			wal.WithPerShardLSN(true),
			wal.WithWALDelay(time.Hour),
		)
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		coord := wal.NewNodeWALCoordinator(w, clk)
		eng := newMapEngine(mapEngineConfig{
			FS:   sim.NewSimFS(sim.NewRand(4602)),
			Mode: VisibilityPrimaryPreCommit,
		})
		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID:                       4601,
			RecordType:                    wal.RecRunOp,
			VisibilityMode:                VisibilityPrimaryPreCommit,
			AllowPrimaryApplyBeforeCommit: true,
			Engine:                        eng,
			WALCoord:                      coord,
			Clock:                         clk,
			Term:                          1,
			CommitTracking:                true,
			ApplyMode:                     ApplyModeManual,
		})
		require.NoError(t, err)
		defer func() { _ = rt.Close() }()

		rt.SetReplicationHook(noopReplicationHook{})
		require.True(t, rt.isBufferedPrimaryWAL(), "expected buffered primary WAL mode")

		// Stage LSN 1 without syncing the WAL (D=0, S=1).
		st1, err := rt.Stage(encodeMapOps(mapOp{Key: "k1", Val: "v1"}))
		require.NoError(t, err)
		require.Equal(t, uint64(1), st1.ID.LSN)
		require.Equal(t, uint64(0), rt.DurableLSN())
		require.Equal(t, uint64(1), rt.StagedLSN())

		// AdvanceCommit above S=1 must cap strictly at S=1 (not 5).
		rt.AdvanceCommit(5)
		require.Equal(t, uint64(1), rt.CommittedLSN(), "buffered primary AdvanceCommit must cap at stagedLSN")
		require.Equal(t, uint64(0), w.CommittedLSN(4601), "WAL recorded commit must stay capped at DurableLSN=0")

		// Stage LSN 2, then flush the WAL directly (without calling
		// recordDurableCommitInWAL) so D=2 while w.CommittedLSN is still 0.
		// AdvanceCommit(2) takes the lock-free fast path (target <= stagedLSN)
		// and must still read DurableLSN and record min(target, durable) = 2 in
		// the WAL.
		st2, err := rt.Stage(encodeMapOps(mapOp{Key: "k2", Val: "v2"}))
		require.NoError(t, err)
		require.Equal(t, uint64(2), st2.ID.LSN)
		require.NoError(t, w.Flush())
		require.Equal(t, uint64(2), rt.DurableLSN())
		require.Equal(t, uint64(0), w.CommittedLSN(4601))

		rt.AdvanceCommit(2)
		require.Equal(t, uint64(2), rt.CommittedLSN())
		require.Equal(t, uint64(2), w.CommittedLSN(4601), "buffered primary AdvanceCommit must record durable commit in WAL")

		// AdvanceCommit(99) must remain capped at S=2.
		rt.AdvanceCommit(99)
		require.Equal(t, uint64(2), rt.CommittedLSN(), "buffered primary AdvanceCommit must not exceed stagedLSN")
	})

	t.Run("StagedLSNLoweringOccursBeforeStageMuUnlock", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_767_501_000, 0))
		wfs := sim.NewSimFS(sim.NewRand(4603))
		w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		baseEng := newMapEngine(mapEngineConfig{
			FS:   sim.NewSimFS(sim.NewRand(4604)),
			Mode: VisibilityPrimaryPreCommit,
		})
		spy := &stagingOrderSpy{Staging: baseEng.Staging()}
		eng := &stagingOrderSpyEngine{mapEngine: baseEng, spy: spy}

		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID:                       4602,
			RecordType:                    wal.RecRunOp,
			VisibilityMode:                VisibilityPrimaryPreCommit,
			AllowPrimaryApplyBeforeCommit: true,
			Engine:                        eng,
			WAL:                           w,
			Clock:                         clk,
			Term:                          1,
			CommitTracking:                true,
			ApplyMode:                     ApplyModeManual,
		})
		require.NoError(t, err)
		defer func() { _ = rt.Close() }()

		// stage two durable records (LSN 1 and LSN 2), commit only LSN 1, and apply LSN 1.
		st1, err := rt.StageWithHook(encodeMapOps(mapOp{Key: "k1", Val: "v1"}), func(id RecordID) error {
			rt.AdvancePrimaryAppliedLSN(id.LSN)
			return nil
		})
		require.NoError(t, err)
		require.NoError(t, w.WaitDurable(st1.Append))
		st2, err := rt.Stage(encodeMapOps(mapOp{Key: "k2", Val: "v2"}))
		require.NoError(t, err)
		require.NoError(t, w.WaitDurable(st2.Append))
		rt.AdvanceCommit(1)
		require.Equal(t, uint64(2), rt.stagedLSN.Load())

		_, _, _, err = rt.Fence()
		require.NoError(t, err)

		// 1. Truncate must lower r.stagedLSN under stageMu before calling staging.Truncate.
		var observedAtTruncate uint64
		spy.onTruncate = func(_ uint64) {
			observedAtTruncate = rt.stagedLSN.Load()
		}
		require.NoError(t, rt.Truncate(1, 1, st1.Record.PrefixHash))
		spy.onTruncate = nil
		require.Equal(t, uint64(1), observedAtTruncate, "Truncate must lower stagedLSN before releasing stageMu / truncating staging")

		// Re-open primary, stage LSN 2 again and pre-apply it, then test TruncateWAL.
		require.NoError(t, rt.Unfence(2))
		st2b, err := rt.StageWithHook(encodeMapOps(mapOp{Key: "k2b", Val: "v2b"}), func(id RecordID) error {
			rt.AdvancePrimaryAppliedLSN(id.LSN)
			return nil
		})
		require.NoError(t, err)
		require.NoError(t, w.WaitDurable(st2b.Append))
		require.Equal(t, uint64(2), rt.stagedLSN.Load())

		_, _, _, err = rt.Fence()
		require.NoError(t, err)

		var observedAtTruncateWAL uint64
		spy.onTruncate = func(_ uint64) {
			observedAtTruncateWAL = rt.stagedLSN.Load()
		}
		require.NoError(t, rt.TruncateWAL(2, 1, st1.Record.PrefixHash))
		spy.onTruncate = nil
		require.Equal(t, uint64(1), observedAtTruncateWAL, "TruncateWAL must lower stagedLSN before releasing stageMu / truncating staging")

		// 3. AppendShardReset must lower r.stagedLSN under stageMu before calling staging.Reset.
		rt.appliedLSN.Store(1)
		require.NoError(t, rt.Unfence(3))
		st2c, err := rt.Stage(encodeMapOps(mapOp{Key: "k2c", Val: "v2c"}))
		require.NoError(t, err)
		require.NoError(t, w.WaitDurable(st2c.Append))
		require.Equal(t, uint64(2), rt.stagedLSN.Load())
		_, _, _, err = rt.Fence()
		require.NoError(t, err)

		var observedAtReset uint64
		spy.onReset = func(_ uint64) {
			observedAtReset = rt.stagedLSN.Load()
		}
		spy.onTruncate = func(_ uint64) {
			observedAtReset = rt.stagedLSN.Load()
		}
		require.NoError(t, rt.AppendShardReset(3, 1, st1.Record.PrefixHash))
		spy.onReset = nil
		spy.onTruncate = nil
		require.Equal(t, uint64(1), observedAtReset, "AppendShardReset must lower stagedLSN before releasing stageMu / resetting staging")
	})
}

type unfenceGuardEngine struct {
	*mapEngine
	minWALLSN atomic.Uint64
	guardErr  error
}

func (e *unfenceGuardEngine) CanUnfencePrimary(walLastLSN uint64) error {
	if walLastLSN < e.minWALLSN.Load() {
		return e.guardErr
	}
	return nil
}

// TestRuntimeUnfenceGuardOrderingAndTermWakeups verifies:
//  1. Unfence consults optional primaryUnfenceGuard.CanUnfencePrimary(walLastLSN)
//     under unfenceMu before mutating role/term/floor/fence, and rejects unfence
//     when cold data exceeds WAL while keeping shard fenced/follower.
//  2. Unfence stores term and unfenceFloor strictly BEFORE clearing replicaOnly
//     and fenced so concurrent readers/writers never observe open primary with
//     stale term or stale unfenceFloor.
//  3. Both Unfence and UnfenceFollower wake term-bound commit and apply waiters
//     when newTerm > 0 && newTerm != prevTerm.
func TestRuntimeUnfenceGuardOrderingAndTermWakeups(t *testing.T) {
	t.Run("PrimaryUnfenceGuardRejectsUntilWALCatchesUp", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_767_502_000, 0))
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(4610)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		errColdAhead := errors.New("cold max LSN exceeds WAL tip")
		eng := &unfenceGuardEngine{
			mapEngine: newMapEngine(mapEngineConfig{
				FS:   sim.NewSimFS(sim.NewRand(4611)),
				Mode: VisibilityPrimaryPreCommit,
			}),
			guardErr: errColdAhead,
		}
		eng.minWALLSN.Store(2)

		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID:                       4610,
			RecordType:                    wal.RecRunOp,
			VisibilityMode:                VisibilityPrimaryPreCommit,
			AllowPrimaryApplyBeforeCommit: true,
			Engine:                        eng,
			WAL:                           w,
			Clock:                         clk,
			Term:                          1,
			StartFenced:                   true,
			CommitTracking:                true,
			ApplyMode:                     ApplyModeManual,
		})
		require.NoError(t, err)
		defer func() { _ = rt.Close() }()

		// Unfence as follower first so we can replicate LSN 1 (< minWALLSN=2).
		require.NoError(t, rt.UnfenceFollower(1))
		p1 := encodeMapOps(mapOp{Key: "k1", Val: "v1"})
		h1 := wal.NextPrefixHash(0, 1, 1, wal.RecRunOp, p1)
		require.NoError(t, rt.AppendReplicated([]wal.Record{{
			Type:       wal.RecRunOp,
			ShardID:    4610,
			Term:       1,
			LSN:        1,
			PrefixHash: h1,
			Payload:    p1,
		}}))

		// Attempt to promote to primary while walLastLSN=1 < coldMax=2.
		err = rt.Unfence(2)
		require.ErrorIs(t, err, errColdAhead, "CanUnfencePrimary must reject unfence when coldMax > walLastLSN")
		require.True(t, rt.ReplicaOnly(), "rejected Unfence must keep shard in follower mode")
		require.Equal(t, uint64(1), rt.Term(), "rejected Unfence must not mutate term")
		require.Equal(t, uint64(0), rt.unfenceFloor.Load(), "rejected Unfence must not mutate unfenceFloor")

		// Also verify fenced shard remains fenced on rejection.
		_, _, _, err = rt.Fence()
		require.NoError(t, err)
		err = rt.Unfence(3)
		require.ErrorIs(t, err, errColdAhead)
		require.True(t, rt.Fenced(), "rejected Unfence must keep fenced shard fenced")
		require.Equal(t, uint64(1), rt.Term(), "rejected Unfence must not mutate term when fenced")

		// Once WAL catches up to LSN 2, Unfence succeeds.
		require.NoError(t, rt.UnfenceFollower(1))
		p2 := encodeMapOps(mapOp{Key: "k2", Val: "v2"})
		h2 := wal.NextPrefixHash(h1, 1, 2, wal.RecRunOp, p2)
		require.NoError(t, rt.AppendReplicated([]wal.Record{{
			Type:       wal.RecRunOp,
			ShardID:    4610,
			Term:       1,
			LSN:        2,
			PrefixHash: h2,
			Payload:    p2,
		}}))
		require.NoError(t, rt.Unfence(2))
		require.False(t, rt.Fenced())
		require.False(t, rt.ReplicaOnly())
		require.Equal(t, uint64(2), rt.Term())
	})

	t.Run("UnfenceStoresTermAndFloorBeforeClearingReplicaOnly", func(t *testing.T) {
		ctx := context.Background()
		env := newTestRuntimeEnv(t, 4612, mapEngineConfig{Mode: VisibilityPrimaryPreCommit}, func(c *RuntimeConfig) {
			c.RecordType = wal.RecRunOp
			c.VisibilityMode = VisibilityPrimaryPreCommit
			c.AllowPrimaryApplyBeforeCommit = true
			c.CommitTracking = true
			c.ApplyMode = ApplyModeManual
			c.StartFenced = true
		})
		require.NoError(t, env.rt.UnfenceFollower(1))

		p1 := encodeMapOps(mapOp{Key: "k1", Val: "v1"})
		h1 := wal.NextPrefixHash(0, 1, 1, wal.RecRunOp, p1)
		p2 := encodeMapOps(mapOp{Key: "k2", Val: "v2"})
		h2 := wal.NextPrefixHash(h1, 1, 2, wal.RecRunOp, p2)
		require.NoError(t, env.rt.AppendReplicated([]wal.Record{
			{Type: wal.RecRunOp, ShardID: env.shardID, Term: 1, LSN: 1, PrefixHash: h1, Payload: p1},
			{Type: wal.RecRunOp, ShardID: env.shardID, Term: 1, LSN: 2, PrefixHash: h2, Payload: p2},
		}))
		env.rt.AdvanceCommit(1)
		require.NoError(t, env.rt.DrainApply(ctx))

		var sawHook, badOrder atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "shard.unfence.primary_before_clear_role" {
				sawHook.Store(true)
				// At this point, term and unfenceFloor must ALREADY be updated,
				// while replicaOnly must STILL be true so no writer can slip in.
				if !env.rt.replicaOnly.Load() || env.rt.term.Load() != 2 || env.rt.unfenceFloor.Load() < 2 {
					badOrder.Store(true)
				}
			}
		})
		defer sim.SetPointHook(nil)

		require.NoError(t, env.rt.Unfence(2))
		require.True(t, sawHook.Load(), "expected Unfence ordering point hook to fire")
		require.False(t, badOrder.Load(), "Unfence must store term and unfenceFloor strictly BEFORE clearing replicaOnly")
	})

	t.Run("UnfenceAndUnfenceFollowerWakeTermWaitersOnTermBump", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// Case 1: Unfence bumps term 1 -> 2 and wakes both commit and apply waiters.
		env := newTestRuntimeEnv(t, 4613, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.CommitTracking = true
		})
		rt := env.rt
		rt.PauseAndDrainApply()
		defer rt.ResumeApply()

		st, err := env.eng.StageOnly(rt, mapOp{Key: "u1", Val: "v1"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st.Append))

		commitDone := make(chan error, 1)
		go func() {
			commitDone <- rt.waitCommittedWithGen(ctx, st.ID.LSN, true, st.ID.StageGen, st.ID.Term)
		}()
		applyDone := make(chan error, 1)
		go func() {
			applyDone <- rt.waitVisible(ctx, st.ID, st.ResetGen)
		}()
		require.Eventually(t, rt.hasCommitWaiters, 2*time.Second, time.Millisecond)
		require.Eventually(t, rt.hasApplyWaiters, 2*time.Second, time.Millisecond)

		require.NoError(t, rt.Unfence(st.ID.Term+1))
		select {
		case err := <-commitDone:
			require.ErrorIs(t, err, ErrFenced)
		case <-time.After(time.Second):
			t.Fatal("Unfence term bump did not wake commit waiter")
		}
		select {
		case err := <-applyDone:
			require.ErrorIs(t, err, ErrFenced)
		case <-time.After(time.Second):
			t.Fatal("Unfence term bump did not wake apply waiter")
		}

		// Case 2: UnfenceFollower bumps term 2 -> 3 and wakes both commit and apply waiters.
		curTerm := rt.Term()
		curGen := rt.StageGen()
		curReset := rt.ResetGen()
		commitDone2 := make(chan error, 1)
		go func() {
			commitDone2 <- rt.waitCommittedWithGen(ctx, st.ID.LSN, true, curGen, curTerm)
		}()
		applyDone2 := make(chan error, 1)
		go func() {
			applyDone2 <- rt.waitVisible(ctx, RecordID{Term: curTerm, LSN: st.ID.LSN, StageGen: curGen}, curReset)
		}()
		require.Eventually(t, rt.hasCommitWaiters, 2*time.Second, time.Millisecond)
		require.Eventually(t, rt.hasApplyWaiters, 2*time.Second, time.Millisecond)

		require.NoError(t, rt.UnfenceFollower(curTerm+1))
		select {
		case err := <-commitDone2:
			require.ErrorIs(t, err, ErrFenced)
		case <-time.After(time.Second):
			t.Fatal("UnfenceFollower term bump did not wake commit waiter")
		}
		select {
		case err := <-applyDone2:
			require.ErrorIs(t, err, ErrFenced)
		case <-time.After(time.Second):
			t.Fatal("UnfenceFollower term bump did not wake apply waiter")
		}
	})
}

type funcReadCommitWaiter func(ctx context.Context, lsn uint64) error

func (f funcReadCommitWaiter) WaitCommitted(ctx context.Context, lsn uint64) error {
	return f(ctx, lsn)
}

// TestRuntimeFinishPrimaryPreCommitWithHookAndReadCommitWaiter verifies that a
// standalone VisibilityPrimaryPreCommit runtime with both a ReplicationHook and
// a ReadCommitWaiter consults ReadCommitWaiter during Finish instead of
// immediately failing with ErrMutationOutcomeUnknown when the hook returns nil
// before committing.
func TestRuntimeFinishPrimaryPreCommitWithHookAndReadCommitWaiter(t *testing.T) {
	ctx := context.Background()
	env := newTestRuntimeEnv(t, 4614, mapEngineConfig{Mode: VisibilityPrimaryPreCommit}, func(c *RuntimeConfig) {
		c.RecordType = wal.RecRunOp
		c.VisibilityMode = VisibilityPrimaryPreCommit
		c.AllowPrimaryApplyBeforeCommit = true
		c.CommitTracking = true
		c.ApplyMode = ApplyModeManual
		c.WALCoord = nil
	})

	// Hook returns nil without calling AdvanceCommit; ReadCommitWaiter owns commit wait.
	env.rt.SetReplicationHook(noopReplicationHook{})
	var waiterCalled atomic.Bool
	env.rt.SetReadCommitWaiter(funcReadCommitWaiter(func(_ context.Context, lsn uint64) error {
		waiterCalled.Store(true)
		env.rt.AdvanceCommit(lsn)
		return nil
	}))

	st, err := env.rt.StageWithHook(encodeMapOps(mapOp{Key: "rcw", Val: "ok"}), func(id RecordID) error {
		env.rt.AdvancePrimaryAppliedLSN(id.LSN)
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, env.rt.Finish(ctx, st))
	require.True(t, waiterCalled.Load(), "Finish must consult ReadCommitWaiter when installed alongside a hook")
	require.Equal(t, st.ID.LSN, env.rt.CommittedLSN())
}

// TestRuntimeFinishWaitLocalBuggifyYieldOnBufferedPrimary verifies that
// finishWaitLocal still observes local durability and fires
// shard.finish.after_local_fsync on a buffered primary when Buggify is enabled
// even without a trace sink.
func TestRuntimeFinishWaitLocalBuggifyYieldOnBufferedPrimary(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_503_000, 0))
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(4615)),
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithWALDelay(time.Hour),
	)
	require.NoError(t, err)
	defer func() { _ = w.Close() }()

	eng := newMapEngine(mapEngineConfig{
		FS:   sim.NewSimFS(sim.NewRand(4616)),
		Mode: VisibilityPrimaryPreCommit,
	})
	rt, err := OpenRuntime(ctx, RuntimeConfig{
		ShardID:                       4615,
		RecordType:                    wal.RecRunOp,
		VisibilityMode:                VisibilityPrimaryPreCommit,
		AllowPrimaryApplyBeforeCommit: true,
		LocalCommitPolicy:             LocalCommitInWAL,
		Engine:                        eng,
		WAL:                           w,
		Clock:                         clk,
		Term:                          1,
		CommitTracking:                false,
		ApplyMode:                     ApplyModeManual,
	})
	require.NoError(t, err)
	defer func() { _ = rt.Close() }()
	require.True(t, rt.isBufferedPrimaryWAL())
	require.Nil(t, rt.getTraceSink())

	cleanupBuggify := sim.EnableBuggify(4615)
	defer cleanupBuggify()

	var sawAfterLocalFsync atomic.Bool
	sim.SetPointHook(func(point string) {
		if point == "shard.finish.after_local_fsync" {
			sawAfterLocalFsync.Store(true)
		}
	})
	defer sim.SetPointHook(nil)

	st, err := rt.Stage(encodeMapOps(mapOp{Key: "b1", Val: "v1"}))
	require.NoError(t, err)
	require.NoError(t, rt.finishWaitLocal(st))
	require.True(t, sawAfterLocalFsync.Load(), "finishWaitLocal must still fire shard.finish.after_local_fsync when Buggify is enabled on buffered primary")
}

// TestRuntimeTermUpdateWakesApplyWaiterAcrossPaths verifies that term updates
// via AppendReplicated, AppendTermBarrier (WAL and no-WAL), and
// ApplyLocalWALRecords all wake parked apply waiters.
func TestRuntimeTermUpdateWakesApplyWaiterAcrossPaths(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	waitApplyParked := func(rt *Runtime) {
		require.Eventually(t, rt.hasApplyWaiters, 2*time.Second, time.Millisecond, "apply waiter did not park")
	}

	t.Run("AppendTermBarrierWithWAL", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4620, mapEngineConfig{Mode: VisibilityApplied}, nil)
		rt := env.rt
		rt.PauseAndDrainApply()
		defer rt.ResumeApply()

		st, err := env.eng.StageOnly(rt, mapOp{Key: "k", Val: "v"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st.Append))
		rt.AdvanceCommit(st.ID.LSN)

		done := make(chan error, 1)
		go func() { done <- rt.waitVisible(ctx, st.ID, st.ResetGen) }()
		waitApplyParked(rt)

		_, err = rt.AppendTermBarrier(st.ID.Term + 1)
		require.NoError(t, err)
		select {
		case err := <-done:
			require.ErrorIs(t, err, ErrFenced)
		case <-time.After(time.Second):
			t.Fatal("AppendTermBarrier did not wake apply waiter")
		}
	})

	t.Run("AppendTermBarrierNoWAL", func(t *testing.T) {
		eng := newMapEngine(mapEngineConfig{
			FS:   sim.NewSimFS(sim.NewRand(4621)),
			Mode: VisibilityApplied,
		})
		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID:        4621,
			RecordType:     wal.RecKVOp,
			VisibilityMode: VisibilityApplied,
			Engine:         eng,
			Clock:          sim.NewSimClock(time.Unix(1_767_504_000, 0)),
			Term:           1,
		})
		require.NoError(t, err)
		defer func() { _ = rt.Close() }()
		rt.PauseAndDrainApply()
		defer rt.ResumeApply()

		st, err := eng.StageOnly(rt, mapOp{Key: "k", Val: "v"})
		require.NoError(t, err)
		rt.AdvanceCommit(st.ID.LSN)

		done := make(chan error, 1)
		go func() { done <- rt.waitVisible(ctx, st.ID, st.ResetGen) }()
		waitApplyParked(rt)

		_, err = rt.AppendTermBarrier(st.ID.Term + 1)
		require.NoError(t, err)
		select {
		case err := <-done:
			require.ErrorIs(t, err, ErrFenced)
		case <-time.After(time.Second):
			t.Fatal("AppendTermBarrier (no WAL) did not wake apply waiter")
		}
	})

	t.Run("AppendReplicatedTermBump", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4622, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.CommitTracking = true
		})
		rt := env.rt
		rt.PauseAndDrainApply()
		defer rt.ResumeApply()

		st, err := env.eng.StageOnly(rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st.Append))
		rt.AdvanceCommit(st.ID.LSN)

		done := make(chan error, 1)
		go func() { done <- rt.waitVisible(ctx, st.ID, st.ResetGen) }()
		waitApplyParked(rt)

		p2 := encodeMapOps(mapOp{Key: "k2", Val: "v2"})
		h2 := wal.NextPrefixHash(st.Record.PrefixHash, st.ID.Term+1, 2, wal.RecKVOp, p2)
		require.NoError(t, rt.AppendReplicated([]wal.Record{{
			Type:       wal.RecKVOp,
			ShardID:    env.shardID,
			Term:       st.ID.Term + 1,
			LSN:        2,
			PrefixHash: h2,
			Payload:    p2,
		}}))
		select {
		case err := <-done:
			require.ErrorIs(t, err, ErrFenced)
		case <-time.After(time.Second):
			t.Fatal("AppendReplicated term bump did not wake apply waiter")
		}
	})

	t.Run("ApplyLocalWALRecordsTermBump", func(t *testing.T) {
		env := newTestRuntimeEnv(t, 4623, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
			c.CommitTracking = true
		})
		rt := env.rt
		rt.PauseAndDrainApply()
		defer rt.ResumeApply()

		st, err := env.eng.StageOnly(rt, mapOp{Key: "k1", Val: "v1"})
		require.NoError(t, err)
		require.NoError(t, env.w.WaitDurable(st.Append))
		rt.AdvanceCommit(st.ID.LSN)

		done := make(chan error, 1)
		go func() { done <- rt.waitVisible(ctx, st.ID, st.ResetGen) }()
		waitApplyParked(rt)

		p2 := encodeMapOps(mapOp{Key: "k2", Val: "v2"})
		require.NoError(t, rt.ApplyLocalWALRecords([]wal.Record{{
			Type:    wal.RecKVOp,
			ShardID: env.shardID,
			Term:    st.ID.Term + 1,
			LSN:     2,
			Payload: p2,
		}}))
		select {
		case err := <-done:
			require.ErrorIs(t, err, ErrFenced)
		case <-time.After(time.Second):
			t.Fatal("ApplyLocalWALRecords term bump did not wake apply waiter")
		}
	})
}

// TestWALDelayDropTransientFlushFailureRetry verifies that a Flush failure
// during SetWALDelay(0) keeps walDelayDropping latched while C > D (preserving
// CheckLSNOrder) and that a subsequent SetWALDelay(0) retry clears
// walDelayDropping once Flush catches DurableLSN up to CommittedLSN.
func TestWALDelayDropTransientFlushFailureRetry(t *testing.T) {
	ctx := context.Background()

	t.Run("FailedFlushKeepsWalDelayDroppingLatched", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_767_504_000, 0))
		fs := sim.NewSimFS(sim.NewRand(4625))
		w, err := wal.Open(fs,
			wal.WithClock(clk),
			wal.WithPerShardLSN(true),
			wal.WithWALDelay(time.Hour),
		)
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		eng := newMapEngine(mapEngineConfig{
			FS:   sim.NewSimFS(sim.NewRand(4626)),
			Mode: VisibilityCommitOverlay,
		})
		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID:                       4625,
			RecordType:                    wal.RecRunOp,
			VisibilityMode:                VisibilityCommitOverlay,
			AllowPrimaryApplyBeforeCommit: false,
			LocalCommitPolicy:             LocalCommitDeferred,
			Engine:                        eng,
			WAL:                           w,
			Clock:                         clk,
			Term:                          1,
			CommitTracking:                false,
			ApplyMode:                     ApplyModeManual,
		})
		require.NoError(t, err)
		defer func() { _ = rt.Close() }()

		require.True(t, rt.isBufferedPrimaryWAL())
		st, err := rt.Stage(encodeMapOps(mapOp{Key: "k1", Val: "v1"}))
		require.NoError(t, err)
		rt.AdvanceCommit(st.ID.LSN)
		require.Greater(t, rt.CommittedLSN(), rt.DurableLSN(), "expected C > D before flush")

		fs.InjectSyncError(errors.New("simulated EIO"), 1)
		rt.SetWALDelay(0)
		require.Equal(t, time.Duration(0), w.WALDelay())
		require.True(t, rt.walDelayDropping.Load(), "walDelayDropping must stay latched while C > D")
		require.True(t, rt.isBufferedPrimaryWAL(), "isBufferedPrimaryWAL must remain true while C > D")
		rt.assertLSNOrder()
	})

	t.Run("RetrySetWALDelayZeroClearsWalDelayDropping", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_767_504_100, 0))
		fs := sim.NewSimFS(sim.NewRand(4627))
		w, err := wal.Open(fs,
			wal.WithClock(clk),
			wal.WithPerShardLSN(true),
			wal.WithWALDelay(time.Hour),
		)
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		eng := newMapEngine(mapEngineConfig{
			FS:   sim.NewSimFS(sim.NewRand(4628)),
			Mode: VisibilityCommitOverlay,
		})
		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID:                       4627,
			RecordType:                    wal.RecRunOp,
			VisibilityMode:                VisibilityCommitOverlay,
			AllowPrimaryApplyBeforeCommit: false,
			LocalCommitPolicy:             LocalCommitDeferred,
			Engine:                        eng,
			WAL:                           w,
			Clock:                         clk,
			Term:                          1,
			CommitTracking:                false,
			ApplyMode:                     ApplyModeManual,
		})
		require.NoError(t, err)
		defer func() { _ = rt.Close() }()

		st, err := rt.Stage(encodeMapOps(mapOp{Key: "k1", Val: "v1"}))
		require.NoError(t, err)
		rt.AdvanceCommit(st.ID.LSN)
		require.Greater(t, rt.CommittedLSN(), rt.DurableLSN())

		// Simulate exact state left after a transient Flush error during
		// SetWALDelay(0): WALDelay is already 0, C > D, and walDelayDropping == true.
		rt.walDelayDropping.Store(true)
		w.SetWALDelay(0)
		require.True(t, rt.isBufferedPrimaryWAL())
		rt.assertLSNOrder()

		// Retrying SetWALDelay(0) must still recognize walDelayDropping, flush
		// buffered records to catch D up to C, and clear walDelayDropping.
		rt.SetWALDelay(0)
		require.GreaterOrEqual(t, rt.DurableLSN(), rt.CommittedLSN())
		require.False(t, rt.walDelayDropping.Load(), "retry SetWALDelay(0) must clear walDelayDropping once D >= C")
		require.False(t, rt.isBufferedPrimaryWAL())
		rt.assertLSNOrder()
	})
}
