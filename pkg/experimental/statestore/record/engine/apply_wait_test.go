package engine

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// stagedTailForApplyWaitTest returns a primary whose WAL tail record for the
// returned run is replayed into ListStaging and is not committed.
func stagedTailForApplyWaitTest(t *testing.T, seed uint64) (*markerTestEngine, ulid.ULID, uint64) {
	t.Helper()
	ctx := context.Background()
	m := newMarkerTestEngine(t, seed)
	id := makeFenceTestRunID(seed + 1)
	_, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "apply-wait"))
	require.NoError(t, err)
	createLSN := m.eng.CommittedLSN()
	m.commit.Store(false)
	requireOutcomeUnknown(t, "UpdateRecordMeta", m.eng.UpdateRecordMeta(ctx, id, testMetaPatch(77, time.Unix(1_700_000_000, 0).UTC(), false, false)))
	_, tailLSN, _, _ := m.eng.WALState()
	require.NoError(t, m.eng.Close())

	m.eng = m.open(t, true)
	m.eng.SetCommittedLSN(createLSN)
	require.Less(t, m.eng.CommittedLSN(), tailLSN)
	m.eng.Unfence(1)
	require.Greater(t, m.eng.StagedBytes(), int64(0))
	return m, id, tailLSN
}

// a read that waits for a committed staged tail during an apply pause does not
// spin.  each pass of the wait copies the staged entries, so the number of
// heap allocations counts the passes.
func TestStagedTailWaitDoesNotSpinDuringApplyPause(t *testing.T) {
	ctx := context.Background()
	m, id, tailLSN := stagedTailForApplyWaitTest(t, 9160)
	m.eng.Runtime().PauseAndDrainApply()
	m.eng.SetCommittedLSN(tailLSN)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	readCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	_, _, err := engLoadMeta(readCtx, m.eng, id)
	cancel()
	runtime.ReadMemStats(&after)
	m.eng.Runtime().ResumeApply()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	mallocs := after.Mallocs - before.Mallocs
	t.Logf("heap allocations during a 100ms apply pause: %d", mallocs)
	require.Less(t, mallocs, uint64(5_000), "the staged tail wait spins during an apply pause")

	md, _, err := engLoadMeta(ctx, m.eng, id)
	require.NoError(t, err)
	require.Equal(t, int64(77), md.AuxVersion)
}

// a staged tail wait that started before a truncate or reset of the shard
// returns ErrFenced.  the LSN it waits for can name a record that only a later
// write commits.
func TestStagedTailWaitFailsAfterReset(t *testing.T) {
	ctx := context.Background()
	m, _, tailLSN := stagedTailForApplyWaitTest(t, 9170)
	// the wait gets a ResetGen that is not the current one, as after a reset
	// between the read of ResetGen and the wait.
	stale := m.eng.Runtime().ResetGen() + 1
	waitCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	err := m.eng.waitStagedTailLSNApplied(waitCtx, tailLSN, stale)
	require.ErrorIs(t, err, ErrFenced)
}

// FlushPendingReplicatedContext returns only after the records committed on
// entry are applied, and it returns when ctx ends.  a follower that reports a
// flush before the apply serves reads without those records.
func TestFlushPendingReplicatedWaitsForApplyPause(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_920_000, 0))
	var recs []wal.Record
	prim, err := New(
		WithShardID(77),
		WithClock(clk),
		WithWALStore(sim.NewSimFS(sim.NewRand(7441))),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
		WithMutationObserver(func(rec wal.Record, waitLocal func() error) error {
			if err := waitLocal(); err != nil {
				return err
			}
			recs = append(recs, rec)
			return nil
		}),
	)
	require.NoError(t, err)
	defer func() { _ = prim.Close() }()
	id := makeFenceTestRunID(7442)
	_, err = prim.CreateRecord(ctx, makeFenceTestCreateState(id, "flush-wait"))
	require.NoError(t, err)
	require.Len(t, recs, 1)

	foll, err := New(
		WithShardID(77),
		WithClock(clk),
		WithWALStore(sim.NewSimFS(sim.NewRand(7443))),
		WithCommitTracking(true),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	defer func() { _ = foll.Close() }()
	_, _, _, err = foll.Fence()
	require.NoError(t, err)
	foll.UnfenceFollower(1)

	foll.Runtime().PauseAndDrainApply()
	require.NoError(t, foll.ApplyReplicatedWithCommit(recs, recs[0].LSN))
	require.Equal(t, recs[0].LSN, foll.CommittedLSN())
	require.Less(t, foll.AppliedLSN(), recs[0].LSN)

	cancelCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	err = foll.FlushPendingReplicatedContext(cancelCtx)
	cancel()
	require.ErrorIs(t, err, context.DeadlineExceeded)

	done := make(chan error, 1)
	go func() {
		done <- foll.FlushPendingReplicatedContext(ctx)
	}()
	select {
	case err := <-done:
		t.Fatalf("flush returned %v during an apply pause with AppliedLSN %d < CommittedLSN %d", err, foll.AppliedLSN(), foll.CommittedLSN())
	case <-time.After(20 * time.Millisecond):
	}
	foll.Runtime().ResumeApply()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("flush did not return after the apply pause ended")
	}
	require.Equal(t, recs[0].LSN, foll.AppliedLSN())
}

// TestWaitStagedTailAppliedDoesNotHangOnConcurrentTruncate proves that
// waitStagedTailApplied captures resetGen before reading PendingEntries and
// passes it into waitSlotLSNCommitted so a concurrent truncate deleting the
// staged target LSN returns ErrFenced promptly instead of hanging forever.
func TestWaitStagedTailAppliedDoesNotHangOnConcurrentTruncate(t *testing.T) {
	ctx := context.Background()
	m, _, tailLSN := stagedTailForApplyWaitTest(t, 9180)
	createLSN := m.eng.CommittedLSN()
	require.Less(t, createLSN, tailLSN)

	// Capture anchor metadata for createLSN from the WAL so we can truncate
	// the uncommitted staged tail record at tailLSN.
	var anchorTerm, anchorHash uint64
	require.NoError(t, m.eng.Runtime().WAL().Replay(0, func(rec wal.Record) error {
		if rec.ShardID == m.eng.shardID && rec.LSN == createLSN {
			anchorTerm = rec.Term
			anchorHash = rec.PrefixHash
		}
		return nil
	}))
	require.NotZero(t, anchorHash)

	var truncErr error
	var truncated bool
	hook := func() {
		if truncated {
			return
		}
		truncated = true
		_, _, _, truncErr = m.eng.Fence()
		if truncErr == nil {
			truncErr = m.eng.TruncateUnappliedSuffix(createLSN, anchorTerm, anchorHash)
		}
		if truncErr == nil {
			m.eng.Unfence(2)
		}
	}
	m.eng.beforeWaitStagedTailCommitForTest.Store(&hook)
	defer m.eng.beforeWaitStagedTailCommitForTest.Store(nil)

	waitCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	err := m.eng.waitStagedTailApplied(waitCtx)
	require.NoError(t, truncErr)
	require.True(t, truncated)
	require.ErrorIs(t, err, ErrFenced, "waitStagedTailApplied must return ErrFenced on concurrent truncate instead of hanging until deadline")
}

// TestFlushPendingReplicatedDoesNotSleepWhenApplierAlreadyApplied verifies the
// cross-track P1 fix: when the background applier finishes applying need right
// before StepApplyUpTo runs (so StepApplyUpTo returns progressed=false, err=nil
// while AppliedLSN >= need), FlushPendingReplicatedContext returns immediately
// instead of sleeping waitApplyRetry.
func TestFlushPendingReplicatedDoesNotSleepWhenApplierAlreadyApplied(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_930_000, 0))
	primary, recs := newCapturingPrimary(t, 78, clk, 7801, 4<<20)
	foll, err := New(
		WithShardID(78),
		WithClock(clk),
		WithWALStore(sim.NewSimFS(sim.NewRand(7802))),
		WithCommitTracking(true),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	defer func() { _ = foll.Close() }()
	_, _, _, err = foll.Fence()
	require.NoError(t, err)
	foll.UnfenceFollower(1)

	id := makeFenceTestRunID(7803)
	_, err = primary.CreateRecord(ctx, makeFenceTestCreateState(id, "no-sleep"))
	require.NoError(t, err)
	all := recs()
	require.Len(t, all, 1)

	// Hold apply paused while committing so AppliedLSN < CommittedLSN on entry
	// to FlushPendingReplicatedContext, then let StepApply race with the
	// background applier by resuming right before StepApply runs.
	foll.Runtime().PauseAndDrainApply()
	require.NoError(t, foll.ApplyReplicatedWithCommit(all, all[0].LSN))
	require.Equal(t, uint64(0), foll.AppliedLSN())
	foll.Runtime().ResumeApply()

	// Wait until background applier applies all[0], then call
	// FlushPendingReplicatedContext and verify it returns immediately.
	require.Eventually(t, func() bool {
		return foll.AppliedLSN() == all[0].LSN
	}, time.Second, time.Millisecond)

	start := time.Now()
	require.NoError(t, foll.FlushPendingReplicatedContext(ctx))
	require.Less(t, time.Since(start), 5*time.Millisecond)
}

