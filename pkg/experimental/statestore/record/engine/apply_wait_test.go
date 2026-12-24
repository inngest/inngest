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

// Under VisibilityCommitOverlay, a read of a committed record in the overlay
// serves immediately without blocking or spinning even while background apply
// is paused.
func TestOverlayReadServesImmediatelyDuringApplyPause(t *testing.T) {
	ctx := context.Background()
	m, id, tailLSN := stagedTailForApplyWaitTest(t, 9160)
	m.eng.Runtime().PauseAndDrainApply()
	m.eng.SetCommittedLSN(tailLSN)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	readCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	md, _, err := engLoadMeta(readCtx, m.eng, id)
	cancel()
	runtime.ReadMemStats(&after)
	require.NoError(t, err)
	require.Equal(t, int64(77), md.AuxVersion)
	mallocs := after.Mallocs - before.Mallocs
	t.Logf("heap allocations for committed overlay read during apply pause: %d", mallocs)
	require.Less(t, mallocs, uint64(5_000), "overlay read must not spin during an apply pause")

	m.eng.Runtime().ResumeApply()
	require.NoError(t, m.eng.FlushPendingReplicatedContext(ctx))

	md, _, err = engLoadMeta(ctx, m.eng, id)
	require.NoError(t, err)
	require.Equal(t, int64(77), md.AuxVersion)
}

// An overlay commit wait that observes a stale ResetGen (as after a truncate
// or reset between sampling ResetGen and entering the wait) returns ErrFenced.
func TestOverlayCommitWaitFailsAfterReset(t *testing.T) {
	ctx := context.Background()
	m, id, tailLSN := stagedTailForApplyWaitTest(t, 9170)
	stale := m.eng.overlayResetGen() + 1
	hint := uint32(m.eng.index.SprigFor(id))
	m.eng.lifecycleMu.RLock(hint)
	defer m.eng.lifecycleMu.RUnlock(hint)
	sp, _, ok := m.eng.index.tryLockSprig(id)
	require.True(t, ok)
	waitCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	err := m.eng.waitOverlayCommittedSinceReset(waitCtx, hint, sp, tailLSN, stale)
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

// TestOverlayCommitWaitDoesNotHangOnConcurrentTruncate proves that a writer
// waiting for an uncommitted overlay conflict returns ErrFenced promptly when
// a concurrent truncate removes the uncommitted suffix instead of hanging.
func TestOverlayCommitWaitDoesNotHangOnConcurrentTruncate(t *testing.T) {
	ctx := context.Background()
	m, id, tailLSN := stagedTailForApplyWaitTest(t, 9180)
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

	errCh := make(chan error, 1)
	go func() {
		waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		// MigrateRecord waits on any uncommitted op (tailLSN) on id.
		errCh <- m.eng.migrateInternal(waitCtx, makeFenceTestCreateState(id, "after-trunc"), migrateIdem{})
	}()

	time.Sleep(10 * time.Millisecond)
	_, _, _, truncErr := m.eng.Fence()
	require.NoError(t, truncErr)
	require.NoError(t, m.eng.TruncateUnappliedSuffix(createLSN, anchorTerm, anchorHash))
	m.eng.Unfence(2)

	err := <-errCh
	require.ErrorIs(t, err, ErrFenced, "overlay commit wait must return ErrFenced on concurrent truncate instead of hanging until deadline")
}

// TestFlushPendingReplicatedDoesNotSleepWhenApplierAlreadyApplied verifies the
// when the background applier finishes applying need right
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

	// keep apply paused while committing so AppliedLSN < CommittedLSN on entry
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
