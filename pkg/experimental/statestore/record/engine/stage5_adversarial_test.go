package engine

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// countingColdFS counts Open/WriteAt/Sync calls on cold storage so retry tests
// verify zero extra storage calls after a fatal health latch.
type countingColdFS struct {
	sys.FileStore
	opens  atomic.Int64
	writes atomic.Int64
	syncs  atomic.Int64
}

type countingColdFile struct {
	sys.File
	parent *countingColdFS
}

func (c *countingColdFS) Open(name string) (sys.File, error) {
	c.opens.Add(1)
	f, err := c.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &countingColdFile{File: f, parent: c}, nil
}

func (f *countingColdFile) Pwrite(p []byte, off int64) (int, error) {
	f.parent.writes.Add(1)
	return f.File.Pwrite(p, off)
}

func (f *countingColdFile) Fdatasync() error {
	f.parent.syncs.Add(1)
	return f.File.Fdatasync()
}

// gatingColdFS wraps a sys.FileStore and pauses the first Remove matching
// cold block files so tests can deterministically hold cold.WipeForInstall()
// open without global hooks.
type gatingColdFS struct {
	sys.FileStore
	mu      sync.Mutex
	armed   bool
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newGatingColdFS(inner sys.FileStore) *gatingColdFS {
	return &gatingColdFS{
		FileStore: inner,
		entered:   make(chan struct{}),
		release:   make(chan struct{}),
	}
}

func (g *gatingColdFS) arm() {
	g.mu.Lock()
	g.armed = true
	g.mu.Unlock()
}

func (g *gatingColdFS) Remove(name string) error {
	g.mu.Lock()
	armed := g.armed
	g.mu.Unlock()
	if armed {
		g.once.Do(func() {
			close(g.entered)
			<-g.release
		})
	}
	return g.FileStore.Remove(name)
}

// TestStage5FatalColdReadLatchesHealthUntilInstall verifies:
//  1. A fatal cold read error (syscall.EIO) latches UnhealthyError().
//  2. While latched, subsequent primary writes, follower applies, FlushRun, and
//     ReclaimWAL fail fast without retrying or clearing the latch.
//  3. WipeColdAndAuxForInstall and AbortSnapshotInstall do NOT clear the latch;
//     only a completed ResetFromColdSnapshot clears a local fatal error.
//  4. A shared-WAL halt is NEVER cleared by a completed snapshot install.
func TestStage5FatalColdReadLatchesHealthUntilInstall(t *testing.T) {
	t.Run("LocalColdReadErrorLatchesUntilCompletedInstall", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_100_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(5101))
		coldFS := sim.NewSimFS(sim.NewRand(5102))

		eng, err := New(
			WithShardID(51),
			WithClock(clk),
			WithWALStore(walFS),
			WithColdStore(coldFS),
			WithKeyTTL(time.Hour),
			WithArenaBytes(4<<20),
		)
		require.NoError(t, err)
		defer func() { _ = eng.Close() }()

		runID := makeFenceTestRunID(51)
		_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(runID, "cold-read-run"))
		require.NoError(t, err)
		dur := eng.DurableLSN()
		require.Greater(t, dur, uint64(0))
		require.NoError(t, eng.FlushRun(runID))
		require.NoError(t, eng.SealActiveColdBlock())
		require.NoError(t, eng.UnhealthyError())

		// Inject a fatal storage error on cold read.
		coldFS.InjectPermanentReadError(syscall.EIO)
		_, err = eng.LoadSections(ctx, runID, record.SectionMeta)
		require.ErrorIs(t, err, syscall.EIO)
		require.ErrorIs(t, eng.UnhealthyError(), syscall.EIO)

		// Even after the underlying disk fault clears, the fatal health latch
		// remains sticky and stops primary writes, FlushRun, and ReclaimWAL.
		coldFS.ClearFaults()

		run2 := makeFenceTestRunID(5102)
		_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(run2, "blocked-write"))
		require.ErrorIs(t, err, syscall.EIO)
		exists, err := eng.RecordExists(ctx, run2)
		require.NoError(t, err)
		require.False(t, exists, "latched primary write must not mutate DRAM")

		err = eng.FlushRun(runID)
		require.ErrorIs(t, err, syscall.EIO)
		_, err = eng.ReclaimWAL(0)
		require.ErrorIs(t, err, syscall.EIO)
		require.ErrorIs(t, eng.UnhealthyError(), syscall.EIO, "ReclaimWAL must never clear health latch")

		// Follower apply also fails fast while latched.
		_, _, _, err = eng.Fence()
		require.NoError(t, err)
		eng.UnfenceFollower(2)
		err = eng.ApplyReplicatedWithCommit(nil, dur)
		require.ErrorIs(t, err, syscall.EIO)

		// Wipe and AbortSnapshotInstall must NOT clear the health latch.
		_, _, _, err = eng.Fence()
		require.NoError(t, err)
		require.NoError(t, eng.WipeColdAndAuxForInstall())
		require.ErrorIs(t, eng.UnhealthyError(), syscall.EIO, "WipeForInstall must not clear health latch")
		eng.AbortSnapshotInstall()
		require.ErrorIs(t, eng.UnhealthyError(), syscall.EIO, "AbortSnapshotInstall must not clear health latch")

		// A completed cold snapshot install clears a local (non-shared-WAL) latch.
		require.NoError(t, eng.WipeColdAndAuxForInstall())
		eng.WriteRunCutForTest(t, dur+10, 0)
		require.NoError(t, eng.ResetFromColdSnapshot(2, dur+10, 0x51a051a0))
		require.NoError(t, eng.UnhealthyError(), "completed snapshot install must clear local fatal health latch")
	})

	t.Run("SharedWALHaltNeverClearedBySnapshotInstall", func(t *testing.T) {
		// another shard halts the shared WAL after this shard's install removed
		// install.inprogress and before the install completes.  the completed
		// install clears the shard's own errors, so only the halted WAL keeps
		// UnhealthyError set and stops writes from the next primary term.
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_100_100, 0))
		walFS := sim.NewSimFS(sim.NewRand(5111))
		coldFS := sim.NewSimFS(sim.NewRand(5112))
		otherColdFS := sim.NewSimFS(sim.NewRand(5113))

		sharedWAL, err := wal.Open(walFS,
			wal.WithClock(clk),
			wal.WithPerShardLSN(true),
			wal.WithSegmentBytes(1<<20),
		)
		require.NoError(t, err)
		defer func() { _ = sharedWAL.Close() }()
		coord := wal.NewNodeWALCoordinator(sharedWAL, clk)

		openShard := func(shardID uint32, fs sys.FileStore) *Engine {
			eng, err := New(
				WithShardID(shardID),
				WithClock(clk),
				WithSharedWAL(coord),
				WithColdStore(fs),
				WithKeyTTL(time.Hour),
				WithArenaBytes(4<<20),
			)
			require.NoError(t, err)
			return eng
		}
		eng := openShard(511, coldFS)
		defer func() { _ = eng.Close() }()
		other := openShard(512, otherColdFS)
		defer func() { _ = other.Close() }()

		_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(makeFenceTestRunID(511), "shared-wal-run"))
		require.NoError(t, err)
		_, err = other.CreateRecord(ctx, makeFenceTestCreateState(makeFenceTestRunID(512), "other-shard-run"))
		require.NoError(t, err)

		_, _, _, err = eng.Fence()
		require.NoError(t, err)
		require.NoError(t, eng.WipeColdAndAuxForInstall())

		var otherErr error
		eng.rt.SetTraceSink(func(ev shard.TraceEvent) {
			if ev.Action != "InstallRemoveMarker" {
				return
			}
			walFS.InjectPermanentWriteError(syscall.EIO)
			walFS.InjectPermanentSyncError(syscall.EIO)
			done := make(chan error, 1)
			go func() {
				_, err := other.CreateRecord(ctx, makeFenceTestCreateState(makeFenceTestRunID(5113), "halt-shared-wal"))
				done <- err
			}()
			otherErr = <-done
		})
		eng.WriteRunCutForTest(t, 0, 0)
		err = eng.ResetFromColdSnapshot(2, 0, 0)
		eng.rt.SetTraceSink(nil)
		require.NoError(t, err)
		require.Error(t, otherErr, "a write on the other shard must fail on the halted WAL")
		require.True(t, sharedWAL.Halted(), "shared WAL must be halted after fatal I/O")
		require.False(t, eng.NeedsCatchup(), "the snapshot install must complete")

		walFS.ClearFaults()
		require.ErrorIs(t, eng.UnhealthyError(), wal.ErrWALHalted, "shared-WAL halt must never be cleared by snapshot install")
		eng.Unfence(3)
		_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(makeFenceTestRunID(5114), "after-install"))
		require.Error(t, err, "a write must fail while the shared WAL is halted")
	})
}

// TestStage5FatalCheckpointAndReclaimLatchHealthNoRetry verifies that a fatal
// cold-storage write error on FlushRun latches UnhealthyError and prevents any
// subsequent FlushRun or ReclaimWAL calls from retrying storage I/O.
func TestStage5FatalCheckpointAndReclaimLatchHealthNoRetry(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_200_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(5201))
	baseColdFS := sim.NewSimFS(sim.NewRand(5202))
	coldFS := &countingColdFS{FileStore: baseColdFS}

	eng, err := New(
		WithShardID(52),
		WithClock(clk),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	defer func() { _ = eng.Close() }()

	runID := makeFenceTestRunID(52)
	_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(runID, "flush-fatal-run"))
	require.NoError(t, err)

	// Inject permanent write error on cold storage and trigger FlushRun.
	baseColdFS.InjectPermanentWriteError(syscall.EIO)
	err = eng.FlushRun(runID)
	require.ErrorIs(t, err, cold.ErrColdHalted)
	require.ErrorIs(t, eng.UnhealthyError(), cold.ErrColdHalted)

	writesAfterFirst := coldFS.writes.Load()
	syncsAfterFirst := coldFS.syncs.Load()

	// Subsequent FlushRun and ReclaimWAL calls must short-circuit on the
	// latched health error with zero additional cold storage writes or syncs.
	for range 3 {
		require.ErrorIs(t, eng.FlushRun(runID), cold.ErrColdHalted)
		_, rErr := eng.ReclaimWAL(0)
		require.ErrorIs(t, rErr, cold.ErrColdHalted)
	}
	require.Equal(t, writesAfterFirst, coldFS.writes.Load(),
		"latched FlushRun/ReclaimWAL must perform zero retry writes")
	require.Equal(t, syncsAfterFirst, coldFS.syncs.Load(),
		"latched FlushRun/ReclaimWAL must perform zero retry syncs")

	// Clear underlying FS fault and complete a snapshot install: local cold halt
	// MUST be cleared by OnInstallComplete so subsequent cold flushes succeed.
	baseColdFS.ClearFaults()
	_, _, _, err = eng.Fence()
	require.NoError(t, err)
	require.NoError(t, eng.WipeColdAndAuxForInstall())
	eng.WriteRunCutForTest(t, eng.DurableLSN()+10, 0)
	require.NoError(t, eng.ResetFromColdSnapshot(2, eng.DurableLSN()+10, 0x52525252))
	eng.Unfence(2)
	require.NoError(t, eng.UnhealthyError())
	run2 := makeFenceTestRunID(5202)
	_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(run2, "post-install-flush"))
	require.NoError(t, err)
	require.NoError(t, eng.FlushRun(run2), "cold store halt must clear after completed snapshot install")
}

// TestStage5FollowerListStagingEnforcesALessOrEqualC verifies that a Run
// follower stages replicated wal.RecRunOp records in ListStaging and NEVER
// applies records past leaderCommittedLSN (strict A <= C invariant on follower),
// and that TruncateUnappliedSuffix cleanly drops uncommitted staged records.
func TestStage5FollowerListStagingEnforcesALessOrEqualC(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_300_000, 0))
	pWALFS := sim.NewSimFS(sim.NewRand(5301))
	fWALFS := sim.NewSimFS(sim.NewRand(5302))

	var mu sync.Mutex
	var captured []wal.Record

	primary, err := New(
		WithShardID(53),
		WithClock(clk),
		WithWALStore(pWALFS),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
		WithMutationObserver(func(rec wal.Record, waitLocal func() error) error {
			if err := waitLocal(); err != nil {
				return err
			}
			mu.Lock()
			captured = append(captured, rec)
			mu.Unlock()
			return nil
		}),
	)
	require.NoError(t, err)
	defer func() { _ = primary.Close() }()

	follower, err := New(
		WithShardID(53),
		WithClock(clk),
		WithWALStore(fWALFS),
		WithCommitTracking(true),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	defer func() { _ = follower.Close() }()
	_, _, _, err = follower.Fence()
	require.NoError(t, err)
	follower.UnfenceFollower(1)

	run1 := makeFenceTestRunID(5301)
	run2 := makeFenceTestRunID(5302)
	run3 := makeFenceTestRunID(5303)
	for _, item := range []struct {
		id  ulid.ULID
		key string
	}{
		{run1, "r1"},
		{run2, "r2"},
		{run3, "r3"},
	} {
		_, err = primary.CreateRecord(ctx, makeFenceTestCreateState(item.id, item.key))
		require.NoError(t, err)
	}

	mu.Lock()
	recs := append([]wal.Record(nil), captured...)
	mu.Unlock()
	require.Len(t, recs, 3)
	for _, rec := range recs {
		require.Equal(t, wal.RecRunOp, rec.Type, "Run WAL records must use consolidated wal.RecRunOp")
	}

	// Replicate all 3 records to follower with leaderCommittedLSN == 1.
	require.NoError(t, follower.ApplyReplicatedWithCommit(recs, recs[0].LSN))

	// Follower MUST strictly enforce A <= C == 1 and keep LSNs 2..3 in ListStaging.
	require.Equal(t, recs[0].LSN, follower.CommittedLSN())
	require.Equal(t, recs[0].LSN, follower.AppliedLSN())
	require.LessOrEqual(t, follower.AppliedLSN(), follower.CommittedLSN())
	require.Greater(t, follower.StagedBytes(), int64(0), "uncommitted follower records must remain in ListStaging")

	ok1, err := follower.RecordExists(ctx, run1)
	require.NoError(t, err)
	require.True(t, ok1, "committed run 1 must be applied on follower")
	ok2, err := follower.RecordExists(ctx, run2)
	require.NoError(t, err)
	require.False(t, ok2, "uncommitted run 2 must NOT be applied on follower")
	ok3, err := follower.RecordExists(ctx, run3)
	require.NoError(t, err)
	require.False(t, ok3, "uncommitted run 3 must NOT be applied on follower")

	// TruncateUnappliedSuffix at anchor LSN 1 drops uncommitted staged tail.
	require.NoError(t, follower.TruncateUnappliedSuffix(recs[0].LSN, recs[0].Term, recs[0].PrefixHash))
	require.Equal(t, int64(0), follower.StagedBytes())
	require.Equal(t, recs[0].LSN, follower.AppliedLSN())
	require.Equal(t, recs[0].LSN, follower.CommittedLSN())
	ok1, err = follower.RecordExists(ctx, run1)
	require.NoError(t, err)
	require.True(t, ok1)
}

// TestStage5DemotedPrimaryTruncateAndRebuild verifies Path B demoted-primary
// rollback semantics:
//  1. TruncateUnappliedSuffix below AppliedLSN returns ErrSuffixAlreadyApplied.
//  2. TruncateWAL + RebuildFromWAL(C) restores exact [1..C] DRAM state.
//  3. RebuildFromWAL below persisted commit/cold writes install.inprogress,
//     latches NeedsCatchup, and returns ErrNeedCatchup.
func TestStage5DemotedPrimaryTruncateAndRebuild(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_400_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(5401))
	coldFS := sim.NewSimFS(sim.NewRand(5402))

	// the observer commits each record, as the cluster replicator does,
	// until noCommit is set.
	var (
		mu       sync.Mutex
		captured []wal.Record
		noCommit atomic.Bool
		eng      *Engine
		err      error
	)

	eng, err = New(
		WithShardID(54),
		WithClock(clk),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithCommitTracking(true),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
		WithMutationObserver(func(rec wal.Record, waitLocal func() error) error {
			if err := waitLocal(); err != nil {
				return err
			}
			mu.Lock()
			captured = append(captured, rec)
			mu.Unlock()
			if !noCommit.Load() {
				eng.SetCommittedLSN(rec.LSN)
			}
			return nil
		}),
	)
	require.NoError(t, err)
	defer func() { _ = eng.Close() }()
	eng.Unfence(1)

	run1 := makeFenceTestRunID(5401)
	run2 := makeFenceTestRunID(5402)
	run3 := makeFenceTestRunID(5403)

	_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(run1, "committed-run"))
	require.NoError(t, err)
	mu.Lock()
	rec1 := captured[0]
	mu.Unlock()

	// Commit run 1 and persist commit point + cold block so persisted floor >= rec1.LSN.
	eng.SetCommittedLSN(rec1.LSN)
	require.NoError(t, eng.FlushRun(run1))
	require.NoError(t, eng.SealActiveColdBlock())
	_, err = eng.ReclaimWAL(0)
	require.NoError(t, err)

	// Apply runs 2 & 3 on Path B primary WITHOUT advancing commit (A == 3 > C == 1).
	// each write returns ErrMutationOutcomeUnknown and leaves its record in
	// the WAL.
	noCommit.Store(true)
	_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(run2, "uncommitted-2"))
	require.ErrorIs(t, err, ErrMutationOutcomeUnknown)
	_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(run3, "uncommitted-3"))
	require.ErrorIs(t, err, ErrMutationOutcomeUnknown)
	require.Equal(t, rec1.LSN, eng.CommittedLSN())
	require.Greater(t, eng.AppliedLSN(), rec1.LSN)

	// Demote primary (fence). TruncateUnappliedSuffix must return ErrSuffixAlreadyApplied.
	_, _, _, err = eng.Fence()
	require.NoError(t, err)
	err = eng.TruncateUnappliedSuffix(rec1.LSN, rec1.Term, rec1.PrefixHash)
	require.ErrorIs(t, err, ErrSuffixAlreadyApplied)
	require.ErrorIs(t, err, shard.ErrSuffixAlreadyApplied)

	// TruncateWAL + RebuildFromWAL(rec1.LSN) restores exact [1..rec1.LSN] state.
	require.NoError(t, eng.TruncateWAL(rec1.Term, rec1.LSN, rec1.PrefixHash))
	require.NoError(t, eng.RebuildFromWAL(rec1.LSN))
	require.Equal(t, rec1.LSN, eng.AppliedLSN())
	require.Equal(t, rec1.LSN, eng.DurableLSN())

	eng.UnfenceFollower(2)
	ok1, err := eng.RecordExists(ctx, run1)
	require.NoError(t, err)
	require.True(t, ok1)
	ok2, err := eng.RecordExists(ctx, run2)
	require.NoError(t, err)
	require.False(t, ok2)
	ok3, err := eng.RecordExists(ctx, run3)
	require.NoError(t, err)
	require.False(t, ok3)

	// Attempting RebuildFromWAL below persisted commit/cold floor refuses,
	// writes install.inprogress, and latches NeedsCatchup.
	_, _, _, err = eng.Fence()
	require.NoError(t, err)
	err = eng.RebuildFromWAL(0)
	require.ErrorIs(t, err, ErrNeedCatchup)
	require.True(t, eng.NeedsCatchup())
	hasMarker, markerErr := installmarker.Has(coldFS)
	require.NoError(t, markerErr)
	require.True(t, hasMarker, "refused rollback below persisted floor must write install.inprogress")
}

// TestStage5WipeForInstallFastFailsConcurrentReads verifies that
// WipeColdAndAuxForInstall fast-fails concurrent reads with ErrFenced and
// releases lifecycleMu before blocking on disk cold.WipeForInstall().
func TestStage5WipeForInstallFastFailsConcurrentReads(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_500_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(5501))
	baseColdFS := sim.NewSimFS(sim.NewRand(5502))
	coldFS := newGatingColdFS(baseColdFS)

	eng, err := New(
		WithShardID(55),
		WithClock(clk),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	defer func() { _ = eng.Close() }()

	runID := makeFenceTestRunID(55)
	_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(runID, "wipe-fastfail-run"))
	require.NoError(t, err)
	require.NoError(t, eng.FlushRun(runID))
	require.NoError(t, eng.SealActiveColdBlock())

	_, _, _, err = eng.Fence()
	require.NoError(t, err)
	coldFS.arm()
	var releaseOnce sync.Once
	releaseWipe := func() {
		releaseOnce.Do(func() { close(coldFS.release) })
	}
	defer releaseWipe()

	wipeDone := make(chan error, 1)
	go func() {
		wipeDone <- eng.WipeColdAndAuxForInstall()
	}()

	select {
	case <-coldFS.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cold.WipeForInstall() to enter Remove")
	}
	require.True(t, eng.Wiping())

	// Concurrent read must fast-fail with ErrFenced without waiting for disk wipe.
	readDone := make(chan error, 1)
	go func() {
		_, rErr := eng.LoadSections(ctx, runID, record.SectionAll)
		readDone <- rErr
	}()
	select {
	case rErr := <-readDone:
		require.ErrorIs(t, rErr, ErrFenced)
	case <-time.After(500 * time.Millisecond):
		t.Fatal("LoadSections blocked on cold.WipeForInstall()")
	}

	// Concurrent lifecycleMu reader (FlushRun) must also NOT block on
	// lifecycleMu.LockAll() while cold.WipeForInstall() is running disk I/O.
	flushDone := make(chan error, 1)
	go func() {
		flushDone <- eng.FlushRun(runID)
	}()
	select {
	case fErr := <-flushDone:
		require.NoError(t, fErr, "FlushRun during wipe should see persistencePaused and return nil immediately")
	case <-time.After(500 * time.Millisecond):
		t.Fatal("FlushRun blocked on lifecycleMu held across cold.WipeForInstall()")
	}

	releaseWipe()
	require.NoError(t, <-wipeDone)
	require.False(t, eng.Wiping())
}

// TestStage5VerifyCutAndPrefixHashRejectBeforeResetOrMarkerRemoval verifies
// that VerifyCut rejects a missing PrefixHash or an unsealed/corrupt cold block
// strictly BEFORE appending RecShardReset or removing install.inprogress.
func TestStage5VerifyCutAndPrefixHashRejectBeforeResetOrMarkerRemoval(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_600_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(5601))
	coldFS := sim.NewSimFS(sim.NewRand(5602))

	eng, err := New(
		WithShardID(56),
		WithClock(clk),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	defer func() { _ = eng.Close() }()

	_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(makeFenceTestRunID(5601), "pre-install"))
	require.NoError(t, err)
	origDur := eng.DurableLSN()
	require.Equal(t, uint64(1), origDur)

	_, _, _, err = eng.Fence()
	require.NoError(t, err)
	require.NoError(t, eng.WipeColdAndAuxForInstall())
	hasMarker, err := installmarker.Has(coldFS)
	require.NoError(t, err)
	require.True(t, hasMarker)

	// Case A: snapLSN > 0 with PrefixHash == 0 must reject BEFORE RecShardReset
	// and BEFORE removing install.inprogress.
	err = eng.ResetFromColdSnapshot(2, 20, 0)
	require.ErrorIs(t, err, wal.ErrPrefixHashMismatch)
	hasMarker, err = installmarker.Has(coldFS)
	require.NoError(t, err)
	require.True(t, hasMarker, "install.inprogress must remain on disk after VerifyCut rejection")
	require.True(t, eng.NeedsCatchup(), "NeedsCatchup must remain latched after VerifyCut rejection")
	require.Equal(t, origDur, eng.DurableLSN(), "RecShardReset must NOT be appended on VerifyCut rejection")

	// Also verify verifyColdSnapshotCutLocked directly via adapter.VerifyCut
	// (defense-in-depth independent of Runtime.ResetFromSnapshot's pre-check).
	openedZeroHash, oErr := eng.adapter.OpenInstalledSnapshot(ctx, shard.SnapshotCutManifest{Term: 2, SnapLSN: 20, PrefixHash: 0})
	require.NoError(t, oErr)
	_, vcErr := eng.adapter.VerifyCut(ctx, shard.SnapshotCutManifest{Term: 2, SnapLSN: 20, PrefixHash: 0}, openedZeroHash)
	require.ErrorIs(t, vcErr, wal.ErrPrefixHashMismatch, "verifyColdSnapshotCutLocked must independently reject zero PrefixHash when snapLSN > 0")

	// Case B: write a bogus unsealed/corrupt cold block file and retry with a
	// non-zero PrefixHash. OpenInstalledSnapshot/VerifyCut must reject BEFORE
	// RecShardReset or removing install.inprogress.
	f, err := coldFS.Open("blk-000001.dat")
	require.NoError(t, err)
	_, err = f.Pwrite([]byte("not-a-valid-cold-block-header"), 0)
	require.NoError(t, err)
	require.NoError(t, f.Fdatasync())
	require.NoError(t, f.Close())
	// a valid run.cut makes the damaged block the only reason to reject.
	eng.WriteRunCutForTest(t, 20, 20)

	err = eng.ResetFromColdSnapshot(2, 20, 0xabcdef01)
	require.Error(t, err)
	hasMarker, err = installmarker.Has(coldFS)
	require.NoError(t, err)
	require.True(t, hasMarker, "install.inprogress must remain after corrupt cold snapshot rejection")
	require.True(t, eng.NeedsCatchup())
	require.Equal(t, origDur, eng.DurableLSN(), "RecShardReset must NOT be appended on corrupt snapshot")
}

// TestStage5DeleteReclaimHookAcrossRebuildNoCorruption verifies Code P0-1:
// if RebuildFromWAL replaces e.alloc while DeleteRecord or migrateInternal
// (CreateRecord with ReplaceIfExists) is paused in finishWAL, invokeReclaimHook
// must NOT bind the stale oldHandle to the new live SlabAllocator (which would
// free a live run's handle in the new allocator and corrupt DRAM).
func TestStage5DeleteReclaimHookAcrossRebuildNoCorruption(t *testing.T) {
	runCase := func(t *testing.T, op string) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_700_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(5701))

		var (
			reclaimMu sync.Mutex
			releases  []func()
			hookMu    sync.Mutex
			rec1      wal.Record
			eng       *Engine
		)

		var err error
		eng, err = New(
			WithShardID(57),
			WithClock(clk),
			WithWALStore(walFS),
			WithCommitTracking(true),
			WithKeyTTL(time.Hour),
			WithArenaBytes(4<<20),
			WithReclaimHookWithLSN(func(_ ulid.ULID, _ uint32, _ uint64, release func()) {
				reclaimMu.Lock()
				releases = append(releases, release)
				reclaimMu.Unlock()
			}),
			WithMutationObserver(func(rec wal.Record, waitLocal func() error) error {
				if err := waitLocal(); err != nil {
					return err
				}
				hookMu.Lock()
				first := rec1.LSN == 0
				if first {
					rec1 = rec
				}
				r1 := rec1
				hookMu.Unlock()
				if first {
					eng.SetCommittedLSN(rec.LSN)
					return nil
				}
				// Second mutation (DeleteRecord or ReplaceIfExists) is paused
				// inside finishWAL with lifecycleMu released. Replace e.alloc
				// via Fence + TruncateWAL + RebuildFromWAL back to LSN 1 so
				// run1 is replayed into a brand-new SlabAllocator at the exact
				// same SlabHandle offset as in the destroyed allocator.
				_, _, _, fErr := eng.Fence()
				require.NoError(t, fErr)
				require.NoError(t, eng.TruncateWAL(r1.Term, r1.LSN, r1.PrefixHash))
				require.NoError(t, eng.RebuildFromWAL(r1.LSN))
				return ErrFenced
			}),
		)
		require.NoError(t, err)
		defer func() { _ = eng.Close() }()
		eng.Unfence(1)

		run1 := makeFenceTestRunID(5701)
		req1 := makeFenceTestCreateState(run1, "live-run-1")
		const wantBody = "run1-live-body-must-stay-intact"
		req1.Meta.Body = []byte(wantBody)
		_, err = eng.CreateRecord(ctx, req1)
		require.NoError(t, err)
		require.Equal(t, uint64(1), eng.CommittedLSN())

		// Trigger DeleteRecord or migrateInternal (ReplaceIfExists).
		switch op {
		case "delete":
			err = eng.DeleteRecord(ctx, record.DeleteRecordReq{ID: run1})
		case "migrate":
			repl := makeFenceTestCreateState(run1, "replaced-run-1")
			repl.Meta.Body = []byte("migrated-body")
			repl.ReplaceIfExists = true
			_, err = eng.CreateRecord(ctx, repl)
		default:
			t.Fatalf("unknown op %q", op)
		}
		require.Error(t, err)

		// Unfence and inspect live run1 in the newly rebuilt allocator BEFORE
		// invoking any leaked reclaim callback.
		eng.Unfence(2)
		chunksBefore := eng.SlabStats().AllocatedChunks
		require.Greater(t, chunksBefore, int64(0), "rebuilt allocator must hold live chunks for run1")

		// Execute any captured release() callbacks. With the P0-1 bug, a stale
		// reclaim hook bound to the NEW allocator frees run1's live handle!
		reclaimMu.Lock()
		gotReleases := append([]func(){}, releases...)
		reclaimMu.Unlock()
		for _, rel := range gotReleases {
			rel()
		}
		require.Equal(t, chunksBefore, eng.SlabStats().AllocatedChunks,
			"invoking reclaim callbacks must not free live chunks in the new allocator")
		require.Empty(t, gotReleases, "stale generation %s must NOT invoke reclaim hook on replaced allocator", op)

		// Allocate a new run into the rebuilt allocator: if run1's handle was
		// erroneously freed, run2 reuses its slot and corrupts run1's bytes.
		eng.SetMutationObserver(func(rec wal.Record, waitLocal func() error) error {
			if err := waitLocal(); err != nil {
				return err
			}
			eng.SetCommittedLSN(rec.LSN)
			return nil
		})
		run2 := makeFenceTestRunID(5702)
		req2 := makeFenceTestCreateState(run2, "new-run-2")
		req2.Meta.Body = []byte("CLOBBERED-BY-RUN2-OVERWRITE-DATA")
		_, err = eng.CreateRecord(ctx, req2)
		require.NoError(t, err)

		// Independent check: run1 must still load cleanly with exact original bytes.
		sec, err := eng.LoadSections(ctx, run1, record.SectionAll)
		require.NoError(t, err, "run1 must remain readable and uncorrupted after rebuild")
		require.Equal(t, wantBody, string(sec.Meta.Body), "run1 body must not be corrupted by stale handle free")
	}

	t.Run("DeleteRecord", func(t *testing.T) { runCase(t, "delete") })
	t.Run("MigrateReplaceIfExists", func(t *testing.T) { runCase(t, "migrate") })
}

// TestStage5UncommittedColdDeleteDeferredInDeleteAndMigrate verifies Code P1-1:
// when commit tracking is enabled and a primary DeleteRecord or migrateInternal
// finishes with waitErr == nil while delLSN > CommittedLSN(), the cold delete
// MUST be deferred to coldDeletesAwaitingCommit and NOT written to e.cold.
func TestStage5UncommittedColdDeleteDeferredInDeleteAndMigrate(t *testing.T) {
	runCase := func(t *testing.T, op string) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_800_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(5801))
		coldFS := sim.NewSimFS(sim.NewRand(5802))

		var (
			commitNext atomic.Bool
			eng        *Engine
			err        error
		)
		commitNext.Store(true)

		eng, err = New(
			WithShardID(58),
			WithClock(clk),
			WithWALStore(walFS),
			WithColdStore(coldFS),
			WithCommitTracking(true),
			WithKeyTTL(time.Hour),
			WithArenaBytes(4<<20),
			WithMutationObserver(func(rec wal.Record, waitLocal func() error) error {
				if err := waitLocal(); err != nil {
					return err
				}
				if commitNext.Load() {
					eng.SetCommittedLSN(rec.LSN)
				}
				return nil
			}),
		)
		require.NoError(t, err)
		defer func() { _ = eng.Close() }()
		eng.Unfence(1)

		run1 := makeFenceTestRunID(5801)
		req1 := makeFenceTestCreateState(run1, "cold-del-run")
		req1.Meta.Body = []byte("cold-del-body")
		_, err = eng.CreateRecord(ctx, req1)
		require.NoError(t, err)
		lsn1 := eng.CommittedLSN()
		require.Equal(t, uint64(1), lsn1)

		// Flush run1 to cold and seal so it has a durable on-disk ColdLoc.
		require.NoError(t, eng.FlushRun(run1))
		require.NoError(t, eng.SealActiveColdBlock())

		// the next mutation does not advance the commit, so delLSN (2) >
		// CommittedLSN() (1).  the write returns ErrMutationOutcomeUnknown.
		commitNext.Store(false)
		switch op {
		case "delete":
			err = eng.DeleteRecord(ctx, record.DeleteRecordReq{ID: run1})
		case "migrate":
			repl := makeFenceTestCreateState(run1, "cold-migrated-run")
			repl.Meta.Body = []byte("migrated-body")
			repl.ReplaceIfExists = true
			_, err = eng.CreateRecord(ctx, repl)
		default:
			t.Fatalf("unknown op %q", op)
		}
		require.ErrorIs(t, err, ErrMutationOutcomeUnknown)
		require.Equal(t, lsn1, eng.CommittedLSN(), "delete/migrate must still be uncommitted")
		require.Greater(t, eng.DurableLSN(), lsn1)

		// Cold delete MUST be deferred to coldDeletesAwaitingCommit and NOT
		// written/queued into e.cold while uncommitted.
		eng.tombMu.Lock()
		deferred := len(eng.coldDeletesAwaitingCommit[run1])
		eng.tombMu.Unlock()
		require.Equal(t, 1, deferred, "uncommitted %s cold delete must be deferred to coldDeletesAwaitingCommit", op)
		require.Equal(t, 0, eng.cold.PendingTombstones(), "uncommitted %s must NOT write tombstone to cold store", op)

		// Once commit advances, checkpoint/tombstone flush drains the deferred delete.
		eng.SetCommittedLSN(eng.DurableLSN())
		_, err = eng.ReclaimWAL(0)
		require.NoError(t, err)
		eng.tombMu.Lock()
		deferredAfter := len(eng.coldDeletesAwaitingCommit[run1])
		eng.tombMu.Unlock()
		require.Equal(t, 0, deferredAfter, "deferred cold delete must drain once committed")
	}

	t.Run("DeleteRecord", func(t *testing.T) { runCase(t, "delete") })
	t.Run("MigrateReplaceIfExists", func(t *testing.T) { runCase(t, "migrate") })
}

// TestStage5SecondUncommittedColdDeleteStaysDeferred checks that a cold delete
// waits for its WAL record to commit also when an earlier cold delete of the
// same run still waits in coldDeletesAwaitingCommit.  without this the cold
// store gets a tombstone that a truncate of the Delete record cannot undo.
func TestStage5SecondUncommittedColdDeleteStaysDeferred(t *testing.T) {
	ctx := context.Background()
	m := newMarkerTestEngine(t, 5910)
	id := makeFenceTestRunID(5911)
	cs := makeFenceTestCreateState(id, "two-cold-deletes")
	_, err := m.eng.CreateRecord(ctx, cs)
	require.NoError(t, err)
	require.NoError(t, m.eng.FlushRun(id))
	require.NoError(t, m.eng.SealActiveColdBlock())

	// the Migrate replaces the first cold record.  its cold delete waits.
	m.commit.Store(false)
	mig := cs
	mig.ReplaceIfExists = true
	_, err = m.eng.CreateRecord(ctx, mig)
	requireOutcomeUnknown(t, "Migrate", err)
	_, migLSN, _, _ := m.eng.WALState()

	// the Migrate commits.  nothing drains coldDeletesAwaitingCommit yet, so
	// the first cold delete is still in the map when the second one starts.
	m.eng.SetCommittedLSN(migLSN)
	require.NoError(t, m.eng.FlushRun(id))
	m.eng.tombMu.Lock()
	deferred := len(m.eng.coldDeletesAwaitingCommit[id])
	m.eng.tombMu.Unlock()
	require.Equal(t, 1, deferred, "the committed Migrate cold delete must still wait in coldDeletesAwaitingCommit")
	require.Equal(t, 0, m.eng.cold.PendingTombstones())

	requireOutcomeUnknown(t, "Delete", engDelete(ctx, m.eng, id))
	_, delLSN, _, _ := m.eng.WALState()
	require.Greater(t, delLSN, m.eng.CommittedLSN())

	m.eng.tombMu.Lock()
	deferred = len(m.eng.coldDeletesAwaitingCommit[id])
	m.eng.tombMu.Unlock()
	require.Equal(t, 2, deferred, "both cold deletes must wait in coldDeletesAwaitingCommit")
	require.Equal(t, 0, m.eng.cold.PendingTombstones(), "an uncommitted Delete must not queue a cold tombstone")

	m.eng.SetCommittedLSN(delLSN)
	require.NoError(t, m.eng.FlushTombstones())
	m.eng.tombMu.Lock()
	deferred = len(m.eng.coldDeletesAwaitingCommit[id])
	m.eng.tombMu.Unlock()
	require.Equal(t, 0, deferred, "committed cold deletes must drain")
	require.Equal(t, uint64(0), m.eng.unpersistedColdDeleteLSN(id))
}

// TestStage5RebuiltUncommittedSuffixBlocksReads checks that a primary
// RebuildFromWAL that replays a record above the commit point into DRAM marks
// the run in flight.  a read of the run then waits until that record commits,
// and does not return state that a later truncate can remove.
func TestStage5RebuiltUncommittedSuffixBlocksReads(t *testing.T) {
	ctx := context.Background()
	m := newMarkerTestEngine(t, 5920)
	id := makeFenceTestRunID(5921)
	_, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "rebuild-in-flight"))
	require.NoError(t, err)
	createLSN := m.eng.CommittedLSN()

	m.commit.Store(false)
	requireOutcomeUnknown(t, "UpdateRecordMeta", m.eng.UpdateRecordMeta(ctx, id, testMetaPatch(77, time.Unix(1_700_000_000, 0).UTC(), false, false)))
	_, tailLSN, _, _ := m.eng.WALState()
	require.Greater(t, tailLSN, createLSN)

	_, _, _, err = m.eng.Fence()
	require.NoError(t, err)
	require.NoError(t, m.eng.RebuildFromWAL(tailLSN))
	require.Equal(t, createLSN, m.eng.CommittedLSN())
	require.Equal(t, tailLSN, m.eng.AppliedLSN(), "a primary rebuild replays the uncommitted suffix into DRAM")
	m.eng.Unfence(1)

	readCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	md, _, err := engLoadMeta(readCtx, m.eng, id)
	cancel()
	require.ErrorIs(t, err, context.DeadlineExceeded,
		"LoadMeta before LSN %d commits returned AuxVersion=%d, want a wait", tailLSN, md.AuxVersion)

	m.eng.SetCommittedLSN(tailLSN)
	md, _, err = engLoadMeta(ctx, m.eng, id)
	require.NoError(t, err)
	require.Equal(t, int64(77), md.AuxVersion)
}

// TestStage5InstallMarkerSurvivesSecondCrash checks that a restart with
// install.inprogress in the cold directory keeps the marker.  a second crash
// before a snapshot install completes must open the shard empty and in
// catchup again, and not as a shard that has lost its data.
func TestStage5InstallMarkerSurvivesSecondCrash(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(5901))
	coldFS := sim.NewSimFS(sim.NewRand(5902))
	open := func() *Engine {
		eng, err := New(
			WithShardID(59),
			WithClock(clk),
			WithWALStore(walFS),
			WithColdStore(coldFS),
			WithKeyTTL(time.Hour),
			WithArenaBytes(4<<20),
		)
		require.NoError(t, err)
		return eng
	}
	crash := func(eng *Engine) {
		eng.AbandonAfterCrash()
		walFS.Crash(sim.PowerLossDropAll)
		coldFS.Crash(sim.PowerLossDropAll)
	}

	eng := open()
	runID := makeFenceTestRunID(5901)
	_, err := eng.CreateRecord(ctx, makeFenceTestCreateState(runID, "marker-run"))
	require.NoError(t, err)
	require.NoError(t, eng.FlushRun(runID))
	require.NoError(t, eng.SealActiveColdBlock())
	_, _, _, err = eng.Fence()
	require.NoError(t, err)
	require.NoError(t, eng.WipeColdAndAuxForInstall())
	crash(eng)

	for restart := 1; restart <= 2; restart++ {
		eng = open()
		require.True(t, eng.NeedsCatchup(), "restart %d must need a snapshot install", restart)
		hasMarker, err := installmarker.Has(coldFS)
		require.NoError(t, err)
		require.True(t, hasMarker, "restart %d must keep install.inprogress", restart)
		_, dur, _, _ := eng.WALState()
		require.Equal(t, uint64(0), dur, "restart %d must reset the WAL", restart)
		crash(eng)
	}
}

// TestStage5PromotedFollowerDrainsStagedTailBeforePrimaryWrite verifies Code P1-2:
// when a follower stages records in ListStaging after startup (recoveryStagedMaxLSN == 0)
// and is promoted via Fence()+Unfence(), primary writes must NOT bypass
// waitStagedTailApplied and advance AppliedLSN past unapplied ListStaging entries.
func TestStage5PromotedFollowerDrainsStagedTailBeforePrimaryWrite(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
	pWALFS := sim.NewSimFS(sim.NewRand(5901))
	fWALFS := sim.NewSimFS(sim.NewRand(5902))

	var (
		mu       sync.Mutex
		captured []wal.Record
	)
	primary, err := New(
		WithShardID(59),
		WithClock(clk),
		WithWALStore(pWALFS),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
		WithMutationObserver(func(rec wal.Record, waitLocal func() error) error {
			if err := waitLocal(); err != nil {
				return err
			}
			mu.Lock()
			captured = append(captured, rec)
			mu.Unlock()
			return nil
		}),
	)
	require.NoError(t, err)
	defer func() { _ = primary.Close() }()

	follower, err := New(
		WithShardID(59),
		WithClock(clk),
		WithWALStore(fWALFS),
		WithCommitTracking(true),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	defer func() { _ = follower.Close() }()
	_, _, _, err = follower.Fence()
	require.NoError(t, err)
	follower.UnfenceFollower(1)

	run1 := makeFenceTestRunID(5901)
	run2 := makeFenceTestRunID(5902)
	run3 := makeFenceTestRunID(5903)
	req1 := makeFenceTestCreateState(run1, "prom-r1")
	req1.Meta.Body = []byte("body-1")
	req2 := makeFenceTestCreateState(run2, "prom-r2")
	req2.Meta.Body = []byte("body-2")
	_, err = primary.CreateRecord(ctx, req1)
	require.NoError(t, err)
	_, err = primary.CreateRecord(ctx, req2)
	require.NoError(t, err)

	mu.Lock()
	recs := append([]wal.Record(nil), captured...)
	mu.Unlock()
	require.Len(t, recs, 2)

	// Replicate [LSN 1, LSN 2] with leaderCommittedLSN == 1: LSN 1 applies,
	// LSN 2 stays staged in ListStaging (StagedBytes() > 0).
	require.NoError(t, follower.ApplyReplicatedWithCommit(recs, recs[0].LSN))
	require.Equal(t, recs[0].LSN, follower.AppliedLSN())
	require.Equal(t, recs[0].LSN, follower.CommittedLSN())
	require.Greater(t, follower.StagedBytes(), int64(0))

	// Promote follower to primary in term 2 with a replication observer that
	// commits newly written primary mutations.
	_, _, _, err = follower.Fence()
	require.NoError(t, err)
	follower.SetMutationObserver(func(rec wal.Record, waitLocal func() error) error {
		if err := waitLocal(); err != nil {
			return err
		}
		follower.SetCommittedLSN(rec.LSN)
		return nil
	})
	follower.Unfence(2)

	// Issue primary CreateRecord(run3) while LSN 2 is still uncommitted in
	// ListStaging. It MUST wait for LSN 2 to commit and apply rather than
	// advancing AppliedLSN to 3 and stranding run2.
	writeDone := make(chan error, 1)
	req3 := makeFenceTestCreateState(run3, "prom-r3")
	req3.Meta.Body = []byte("body-3")
	go func() {
		_, wErr := follower.CreateRecord(ctx, req3)
		writeDone <- wErr
	}()

	select {
	case wErr := <-writeDone:
		t.Fatalf("CreateRecord(run3) completed prematurely before staged LSN 2 committed (err=%v, applied=%d, stagedBytes=%d)",
			wErr, follower.AppliedLSN(), follower.StagedBytes())
	case <-time.After(30 * time.Millisecond):
	}

	// Now advance commit to LSN 2: CreateRecord(run3) must drain LSN 2 first
	// and then succeed.
	follower.SetCommittedLSN(recs[1].LSN)
	select {
	case wErr := <-writeDone:
		require.NoError(t, wErr)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for CreateRecord(run3) after committing staged LSN 2")
	}

	require.Equal(t, int64(0), follower.StagedBytes(), "promoted follower must drain all staged records")
	require.GreaterOrEqual(t, follower.AppliedLSN(), uint64(3))

	for _, tc := range []struct {
		id   ulid.ULID
		body string
	}{
		{run1, "body-1"},
		{run2, "body-2"},
		{run3, "body-3"},
	} {
		sec, lErr := follower.LoadSections(ctx, tc.id, record.SectionMeta)
		require.NoError(t, lErr, "run %s must be applied and readable", tc.id)
		require.Equal(t, tc.body, string(sec.Meta.Body))
	}
}

// TestStage5ColdFatalErrorsLatchHealthAndRejectSnapshotDrain verifies Code P1-3:
// fatal cold-store errors in reportMaintErr, ReadSnapshotChunkForPin, and
// deleteInternal latch Runtime health, and unhealthy shards are rejected by
// FlushDirtyForSnapshot, PinCatchupSnapshotUpTo, and DrainBufferedHotRuns.
func TestStage5ColdFatalErrorsLatchHealthAndRejectSnapshotDrain(t *testing.T) {
	t.Run("ReportMaintErrLatchesHealthAndRejectsSnapshotDrain", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_950_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(5951))
		coldFS := sim.NewSimFS(sim.NewRand(5952))

		eng, err := New(
			WithShardID(595),
			WithClock(clk),
			WithWALStore(walFS),
			WithColdStore(coldFS),
			WithKeyTTL(time.Hour),
			WithArenaBytes(4<<20),
		)
		require.NoError(t, err)
		defer func() { _ = eng.Close() }()

		run1 := makeFenceTestRunID(5951)
		_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(run1, "maint-err-run"))
		require.NoError(t, err)
		dur := eng.DurableLSN()

		eng.reportMaintErr(MaintStageDefrag, fmt.Errorf("injected cold io: %w", syscall.EIO))
		require.ErrorIs(t, eng.UnhealthyError(), syscall.EIO, "fatal reportMaintErr must latch Runtime health")

		require.ErrorIs(t, eng.FlushDirtyForSnapshot(ctx, dur, 0), syscall.EIO,
			"FlushDirtyForSnapshot must reject unhealthy shard")
		_, err = eng.PinCatchupSnapshotUpTo(dur)
		require.ErrorIs(t, err, syscall.EIO,
			"PinCatchupSnapshotUpTo must reject unhealthy shard")
		_, err = eng.DrainBufferedHotRuns(ctx, nil)
		require.ErrorIs(t, err, syscall.EIO,
			"DrainBufferedHotRuns must reject unhealthy shard")
	})

	t.Run("ReadSnapshotChunkForPinFatalLatchesHealth", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_960_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(5961))
		coldFS := sim.NewSimFS(sim.NewRand(5962))

		eng, err := New(
			WithShardID(596),
			WithClock(clk),
			WithWALStore(walFS),
			WithColdStore(coldFS),
			WithKeyTTL(time.Hour),
			WithArenaBytes(4<<20),
		)
		require.NoError(t, err)
		defer func() { _ = eng.Close() }()

		run1 := makeFenceTestRunID(5961)
		_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(run1, "snap-read-run"))
		require.NoError(t, err)
		require.NoError(t, eng.FlushRun(run1))
		require.NoError(t, eng.SealActiveColdBlock())

		snap, err := eng.PinCatchupSnapshotUpTo(eng.DurableLSN())
		require.NoError(t, err)
		defer snap.Unpin()
		require.NotEmpty(t, snap.ColdBlocks)

		coldFS.InjectPermanentReadError(syscall.EIO)
		buf := make([]byte, 64)
		_, err = eng.ReadSnapshotChunkForPin(snap.PinID, snap.ColdBlocks[0].Filename, 0, buf)
		require.ErrorIs(t, err, syscall.EIO)
		require.ErrorIs(t, eng.UnhealthyError(), syscall.EIO,
			"fatal ReadSnapshotChunkForPin error must latch Runtime health")
	})

	t.Run("FlushDirtyForSnapshotFatalLatchesHealthImmediately", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_965_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(5965))
		coldFS := sim.NewSimFS(sim.NewRand(5966))

		eng, err := New(
			WithShardID(5965),
			WithClock(clk),
			WithWALStore(walFS),
			WithColdStore(coldFS),
			WithKeyTTL(time.Hour),
			WithArenaBytes(4<<20),
		)
		require.NoError(t, err)
		defer func() { _ = eng.Close() }()

		run1 := makeFenceTestRunID(5965)
		_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(run1, "flush-snap-fatal"))
		require.NoError(t, err)
		require.NoError(t, eng.FlushRun(run1))
		// Active cold block is unsealed; inject permanent write/sync error so
		// FlushDirtyForSnapshot's SealActiveBlockUpTo hits a fatal cold error.
		healthCh := eng.Runtime().HealthCh()
		coldFS.InjectPermanentWriteError(syscall.EIO)
		coldFS.InjectPermanentSyncError(syscall.EIO)

		err = eng.FlushDirtyForSnapshot(ctx, eng.DurableLSN(), 0)
		require.Error(t, err)
		select {
		case <-healthCh:
		default:
			t.Fatal("FlushDirtyForSnapshot fatal cold error must immediately latch Runtime health (closing HealthCh)")
		}
		require.ErrorIs(t, eng.UnhealthyError(), cold.ErrColdHalted)
	})
}

// TestStage5InstallRollbackAndVerifiedButUncommittedGuards verifies Code P2-1:
// while verifiedButUncommitted is true (after VerifyCut and before
// OnInstallComplete), HasLocalData and MaxPersistedLSN do not leak uncommitted
// snapshot state, and OnInstallRollback cleans up verifiedButUncommitted,
// pendingSnapLSN, in-memory state, and coldMaxFlushedLSN.
func TestStage5InstallRollbackAndVerifiedButUncommittedGuards(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_980_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(5981))
	coldFS := sim.NewSimFS(sim.NewRand(5982))

	eng, err := New(
		WithShardID(598),
		WithClock(clk),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	defer func() { _ = eng.Close() }()

	run1 := makeFenceTestRunID(5981)
	_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(run1, "rollback-snap-run"))
	require.NoError(t, err)
	snapLSN := eng.DurableLSN()
	require.NoError(t, eng.FlushRun(run1))
	require.NoError(t, eng.SealActiveColdBlock())

	// Open and verify snapshot cut directly through runShardAdapter (simulating
	// Runtime.ResetFromSnapshot between VerifyCut and AppendShardReset).
	// Write run.cut directly onto coldFS because this unit test invokes the
	// internal adapter hooks without running WipeForInstall (which would wipe
	// the local cold block).
	manifest := shard.SnapshotCutManifest{Term: 2, SnapLSN: snapLSN, PrefixHash: 0x59859859}
	nBlocks, err := countColdBlockFiles(coldFS)
	require.NoError(t, err)
	cutBytes := encodeRunSnapshotCut(runSnapshotCut{
		ShardID:       eng.shardID,
		SnapLSN:       snapLSN,
		MaxFlushedLSN: snapLSN,
		BlockCount:    uint32(nBlocks),
	})
	cutFile, err := coldFS.Open(RunCutFileName)
	require.NoError(t, err)
	_, err = cutFile.Pwrite(cutBytes, 0)
	require.NoError(t, err)
	require.NoError(t, cutFile.Fdatasync())
	require.NoError(t, cutFile.Close())
	require.NoError(t, coldFS.SyncDir())
	opened, err := eng.adapter.OpenInstalledSnapshot(ctx, manifest)
	require.NoError(t, err)
	covered, err := eng.adapter.VerifyCut(ctx, manifest, opened)
	require.NoError(t, err)
	require.Equal(t, snapLSN, covered)
	require.True(t, eng.adapter.verifiedButUncommitted.Load())

	// While verifiedButUncommitted is true, HasLocalData and MaxPersistedLSN
	// must NOT expose uncommitted snapshot state.
	hasLocal, err := eng.adapter.HasLocalData()
	require.NoError(t, err)
	require.False(t, hasLocal, "HasLocalData must be false while verifiedButUncommitted is true")
	require.Equal(t, uint64(0), eng.adapter.MaxPersistedLSN(),
		"MaxPersistedLSN must be 0 while verifiedButUncommitted is true")

	// OnInstallRollback must clear verifiedButUncommitted, pendingSnapLSN,
	// in-memory index, and coldMaxFlushedLSN.
	eng.adapter.OnInstallRollback()
	require.False(t, eng.adapter.verifiedButUncommitted.Load())
	require.Equal(t, uint64(0), eng.adapter.pendingSnapLSN.Load())
	require.Equal(t, uint64(0), eng.coldMaxFlushedLSN.Load())
	exists, err := eng.RecordExists(ctx, run1)
	require.NoError(t, err)
	require.False(t, exists, "OnInstallRollback must reset in-memory index")
}

// TestStage5PinCatchupSnapshotPinsWAL verifies that PinCatchupSnapshotUpTo pins
// the WAL via Runtime.PinWAL so WAL reclamation cannot drop segments needed for
// post-snapshot catchup replay until Unpin is called.
func TestStage5PinCatchupSnapshotPinsWAL(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_970_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(5971))
	coldFS := sim.NewSimFS(sim.NewRand(5972))

	sharedWAL, err := wal.Open(walFS,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(4096),
	)
	require.NoError(t, err)
	defer func() { _ = sharedWAL.Close() }()
	coord := wal.NewNodeWALCoordinator(sharedWAL, clk)

	eng, err := New(
		WithShardID(597),
		WithClock(clk),
		WithSharedWAL(coord),
		WithColdStore(coldFS),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	defer func() { _ = eng.Close() }()

	run1 := makeFenceTestRunID(5971)
	_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(run1, "pin-run-1"))
	require.NoError(t, err)
	snapLSN := eng.DurableLSN()
	require.NoError(t, eng.FlushRun(run1))
	require.NoError(t, eng.SealActiveColdBlock())

	snap, err := eng.PinCatchupSnapshotUpTo(snapLSN)
	require.NoError(t, err)
	require.Equal(t, snapLSN+1, eng.Runtime().MinActivePinLSN(),
		"PinCatchupSnapshotUpTo must register a Runtime WAL pin at snapLSN+1")

	// Write enough records to roll WAL segments, flush them to cold, and run reclaim.
	for i := 0; i < 32; i++ {
		rid := makeFenceTestRunID(uint64(5980 + i))
		req := makeFenceTestCreateState(rid, fmt.Sprintf("pin-pad-%d", i))
		req.Meta.Body = make([]byte, 512)
		_, err = eng.CreateRecord(ctx, req)
		require.NoError(t, err)
		require.NoError(t, eng.FlushRun(rid))
	}
	require.NoError(t, eng.SealActiveColdBlock())
	_, err = eng.ReclaimWAL(0)
	require.NoError(t, err)
	_, err = coord.Reclaim(0)
	require.NoError(t, err)

	// Record at snapLSN+1 MUST still be readable from WAL while pin is active.
	var sawPinLSN bool
	err = sharedWAL.Replay(0, func(rec wal.Record) error {
		if rec.ShardID == 597 && rec.LSN == snapLSN+1 {
			sawPinLSN = true
		}
		return nil
	})
	require.NoError(t, err)
	require.True(t, sawPinLSN, "pinned WAL record at snapLSN+1 must survive Reclaim while snapshot pin is held")

	snap.Unpin()
	require.Equal(t, uint64(0), eng.Runtime().MinActivePinLSN(),
		"Unpin must release the Runtime WAL pin")
}

// TestStage5RestartAfterFuzzyInstallKeepsColdInsideCut checks a restart after
// an install whose cold blocks contain runs flushed above the snapshot LSN.
// the WAL ends at the RecShardReset record because the catchup tail has not
// arrived.  run.cut bounds the blocks, so the restart keeps them and serves
// the runs without a second snapshot.
func TestStage5RestartAfterFuzzyInstallKeepsColdInsideCut(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_100_000, 0))
	const (
		shardID = 63
		snapLSN = 1
	)
	seeds := []uint64{6301, 6302, 6303}
	srcCold := writeFlushedRunsForCutTest(t, clk, shardID, seeds)
	walFS := sim.NewSimFS(sim.NewRand(6311))
	coldFS := sim.NewSimFS(sim.NewRand(6312))

	eng := newCutTestEngine(t, clk, shardID, walFS, coldFS)
	_, _, _, err := eng.Fence()
	require.NoError(t, err)
	require.NoError(t, eng.WipeColdAndAuxForInstall())
	copyColdBlocksForCutTest(t, srcCold, eng)
	eng.WriteRunCutForTest(t, snapLSN, uint64(len(seeds)))
	require.NoError(t, eng.ResetFromColdSnapshot(1, snapLSN, 0x6301))
	require.Equal(t, uint64(snapLSN), eng.DurableLSN())
	require.Greater(t, eng.coldMaxFlushedLSN.Load(), uint64(snapLSN))
	eng.AbandonAfterCrash()
	walFS.Crash(sim.PowerLossDropAll)
	coldFS.Crash(sim.PowerLossDropAll)

	re := newCutTestEngine(t, clk, shardID, walFS, coldFS)
	defer func() { _ = re.Close() }()
	require.False(t, re.NeedsCatchup(), "restart quarantined cold blocks inside the run.cut bound")
	require.Equal(t, uint64(snapLSN), re.DurableLSN())
	for _, s := range seeds {
		ok, err := re.RecordExists(ctx, makeFenceTestRunID(s))
		require.NoError(t, err)
		require.True(t, ok, "run %d of the installed blocks is missing after restart", s)
	}
}

// crashAfterColdWipeFS keeps the durable files of the WAL and cold
// directories at the first cold directory sync after a block file is removed.
// these are the disks that a crash right after the cold wipe leaves.
type crashAfterColdWipeFS struct {
	*sim.SimFS
	walFS *sim.SimFS

	mu       sync.Mutex
	removed  bool
	walDisk  map[string][]byte
	coldDisk map[string][]byte
}

func (f *crashAfterColdWipeFS) Remove(name string) error {
	err := f.SimFS.Remove(name)
	if strings.HasPrefix(name, "blk-") {
		f.mu.Lock()
		f.removed = true
		f.mu.Unlock()
	}
	return err
}

func (f *crashAfterColdWipeFS) SyncDir() error {
	err := f.SimFS.SyncDir()
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil && f.removed && f.coldDisk == nil {
		f.walDisk = f.walFS.DurableSnapshot()
		f.coldDisk = f.SimFS.DurableSnapshot()
	}
	return err
}

func simFSFromDiskForTest(t *testing.T, disk map[string][]byte, seed uint64) *sim.SimFS {
	t.Helper()
	fs := sim.NewSimFS(sim.NewRand(seed))
	for name, data := range disk {
		if strings.HasSuffix(name, ".lock") {
			continue
		}
		f, err := fs.Open(name)
		require.NoError(t, err)
		_, err = f.Pwrite(data, 0)
		require.NoError(t, err)
		require.NoError(t, f.Fdatasync())
		require.NoError(t, f.Close())
	}
	require.NoError(t, fs.SyncDir())
	return fs
}

// TestStage5QuarantineCrashAfterColdWipeKeepsInstallMarker checks the order of
// the quarantine at startup.  install.inprogress must be durable before the
// cold blocks are removed.  a crash right after the wipe must restart the
// shard in catchup, and not as an empty shard that has lost its runs.
func TestStage5QuarantineCrashAfterColdWipeKeepsInstallMarker(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_200_000, 0))
	const shardID = 64
	walFS := sim.NewSimFS(sim.NewRand(6401))
	coldFS := sim.NewSimFS(sim.NewRand(6402))
	eng := newCutTestEngine(t, clk, shardID, walFS, coldFS)
	runID := makeFenceTestRunID(6401)
	_, err := eng.CreateRecord(ctx, makeFenceTestCreateState(runID, "quarantine-run"))
	require.NoError(t, err)
	require.NoError(t, eng.FlushRun(runID))
	require.NoError(t, eng.SealActiveColdBlock())
	require.NoError(t, eng.Close())

	// the WAL is lost.  startup finds cold blocks and no WAL, so it
	// quarantines the shard.
	lostWAL := sim.NewSimFS(sim.NewRand(6403))
	cold := &crashAfterColdWipeFS{
		SimFS: coldFS,
		walFS: lostWAL,
	}
	q, err := New(
		WithShardID(shardID),
		WithClock(clk),
		WithWALStore(lostWAL),
		WithColdStore(cold),
		WithKeyTTL(time.Hour),
		WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	require.True(t, q.NeedsCatchup())
	q.AbandonAfterCrash()
	cold.mu.Lock()
	walDisk, coldDisk := cold.walDisk, cold.coldDisk
	cold.mu.Unlock()
	require.NotNil(t, coldDisk, "startup did not remove the cold blocks")

	re := newCutTestEngine(t, clk, shardID, simFSFromDiskForTest(t, walDisk, 6404), simFSFromDiskForTest(t, coldDisk, 6405))
	defer func() { _ = re.Close() }()
	require.True(t, re.NeedsCatchup(), "restart after the cold wipe opened the shard without its runs")
	ok, _ := re.RecordExists(ctx, runID)
	require.False(t, ok)
}

// countingErrCtx counts ctx.Err() polls so wait loops can be tested for busy
// spinning deterministically without depending on allocation counts or CPU
// timing.
type countingErrCtx struct {
	context.Context
	polls atomic.Int64
}

func (c *countingErrCtx) Err() error {
	c.polls.Add(1)
	return c.Context.Err()
}

// TestStage5WaitStagedTailAppliedDoesNotSpinDuringApplyPause verifies that
// waitStagedTailApplied sleeps between idle passes via waitApplyRetry during an
// apply pause instead of busy-spinning.
func TestStage5WaitStagedTailAppliedDoesNotSpinDuringApplyPause(t *testing.T) {
	ctx := context.Background()
	m, _, tailLSN := stagedTailForApplyWaitTest(t, 9260)
	m.eng.Runtime().PauseAndDrainApply()
	m.eng.SetCommittedLSN(tailLSN)

	baseCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	cctx := &countingErrCtx{Context: baseCtx}

	err := m.eng.waitStagedTailApplied(cctx)
	m.eng.Runtime().ResumeApply()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, cctx.polls.Load(), int64(500),
		"waitStagedTailApplied must sleep via waitApplyRetry during an apply pause instead of spinning (polls=%d)", cctx.polls.Load())

	require.NoError(t, m.eng.waitStagedTailApplied(ctx))
	require.Equal(t, int64(0), m.eng.StagedBytes())
}

// TestStage5FlushPendingReplicatedDoesNotSpinDuringApplyPause verifies that
// FlushPendingReplicatedContext sleeps via waitApplyRetry during an apply pause
// instead of busy-spinning on StepApplyUpTo.
func TestStage5FlushPendingReplicatedDoesNotSpinDuringApplyPause(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_210_000, 0))
	var recs []wal.Record
	prim, err := New(
		WithShardID(65),
		WithClock(clk),
		WithWALStore(sim.NewSimFS(sim.NewRand(6501))),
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

	id := makeFenceTestRunID(6502)
	_, err = prim.CreateRecord(ctx, makeFenceTestCreateState(id, "flush-no-spin"))
	require.NoError(t, err)
	require.Len(t, recs, 1)

	foll, err := New(
		WithShardID(65),
		WithClock(clk),
		WithWALStore(sim.NewSimFS(sim.NewRand(6503))),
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

	baseCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	cctx := &countingErrCtx{Context: baseCtx}

	err = foll.FlushPendingReplicatedContext(cctx)
	foll.Runtime().ResumeApply()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, cctx.polls.Load(), int64(500),
		"FlushPendingReplicatedContext must sleep via waitApplyRetry during an apply pause instead of spinning (polls=%d)", cctx.polls.Load())

	require.NoError(t, foll.FlushPendingReplicatedContext(ctx))
	require.Equal(t, recs[0].LSN, foll.AppliedLSN())
}

// TestStage5InstallChunkWriteRejectsHaltedWAL verifies that cold block install
// chunk writes/finalizations fail with shard.ErrWALHalted when the underlying
// WAL has permanently halted, even while Installing() is true.
func TestStage5InstallChunkWriteRejectsHaltedWAL(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_220_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(6601))
	coldFS := sim.NewSimFS(sim.NewRand(6602))
	eng := newCutTestEngine(t, clk, 66, walFS, coldFS)
	defer func() { _ = eng.Close() }()

	_, _, _, err := eng.Fence()
	require.NoError(t, err)
	require.NoError(t, eng.WipeColdAndAuxForInstall())
	require.True(t, eng.Runtime().Installing())

	// Halt the WAL via permanent write+sync errors on a valid WAL append.
	walFS.InjectPermanentWriteError(syscall.EIO)
	walFS.InjectPermanentSyncError(syscall.EIO)
	prev, _ := eng.Runtime().WAL().ShardState(66)
	_, err = eng.Runtime().WAL().AppendTermBarrier(66, prev.LastTerm+1, prev.LastTerm, prev.DurableLSN)
	require.Error(t, err)
	require.True(t, eng.Runtime().WALHalted(), "expected WAL to be permanently halted")

	require.ErrorIs(t, eng.WriteColdBlockChunk("blk-000001.dat", 0, []byte("x")), shard.ErrWALHalted)
	require.ErrorIs(t, eng.FinalizeColdBlock("blk-000001.dat"), shard.ErrWALHalted)
	require.ErrorIs(t, eng.FinalizeColdBlockWithChecksum("blk-000001.dat", 0), shard.ErrWALHalted)
	_ = ctx
}

// TestStage5PinSnapshotAtLSNZeroWritesZeroMaxFlushedInCut verifies that
// PinCatchupSnapshotUpTo(0) records MaxFlushedLSN == 0 in run.cut even when the
// primary has already flushed runs at higher LSNs.
func TestStage5PinSnapshotAtLSNZeroWritesZeroMaxFlushedInCut(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_230_000, 0))
	prim := newCutTestEngine(t, clk, 67, sim.NewSimFS(sim.NewRand(6701)), sim.NewSimFS(sim.NewRand(6702)))
	defer func() { _ = prim.Close() }()

	id := makeFenceTestRunID(6703)
	_, err := prim.CreateRecord(ctx, makeFenceTestCreateState(id, "cut-zero"))
	require.NoError(t, err)
	require.NoError(t, prim.FlushRun(id))
	require.NoError(t, prim.SealActiveColdBlock())
	require.Greater(t, prim.coldMaxFlushedLSN.Load(), uint64(0))

	snap, err := prim.PinCatchupSnapshotUpTo(0)
	require.NoError(t, err)
	defer snap.Unpin()
	require.Empty(t, snap.ColdBlocks)

	cut, err := decodeRunSnapshotCut(snap.Cut)
	require.NoError(t, err)
	require.Equal(t, uint64(0), cut.SnapLSN)
	require.Equal(t, uint32(0), cut.BlockCount)
	require.Equal(t, uint64(0), cut.MaxFlushedLSN, "snapLSN 0 cut must record MaxFlushedLSN=0")
}
