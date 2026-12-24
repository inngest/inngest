package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// requireNeedsCatchupMarker checks NeedsCatchup and the install.inprogress
// file in the cold store directory.
func requireNeedsCatchupMarker(t *testing.T, m *markerTestEngine, want bool, when string) {
	t.Helper()
	if got := m.eng.NeedsCatchup(); got != want {
		_, dur, _, _ := m.eng.WALState()
		t.Fatalf("%s: NeedsCatchup = %v, want %v (durable LSN %d)", when, got, want, dur)
	}
	names, err := m.coldFS.List()
	if err != nil {
		t.Fatalf("%s: list cold dir: %v", when, err)
	}
	if got := slices.Contains(names, installInProgressMarker); got != want {
		t.Fatalf("%s: install marker present = %v, want %v", when, got, want)
	}
}

// the WAL directory is lost.  each open before a full catchup install reports
// NeedsCatchup, also after a crash in the middle of that install.  only a
// completed install clears it.
func TestWALLostNeedsCatchupSurvivesRestarts(t *testing.T) {
	ctx := context.Background()
	seed := uint64(11100)
	m := newFencedMarkerTestEngine(t, seed)
	id := makeFenceTestRunID(seed + 1)
	if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "wal-lost")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := m.eng.FlushRun(id); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}
	if err := m.eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	m.walFS = sim.NewSimFS(sim.NewRand(seed + 9))
	m.eng = m.open(t, true)
	requireNeedsCatchupMarker(t, m, true, "first open after the WAL is lost")
	m.restart(t)
	requireNeedsCatchupMarker(t, m, true, "second open before a catchup")
	m.restart(t)
	requireNeedsCatchupMarker(t, m, true, "third open before a catchup")
	if _, err := engLoadAll(ctx, m.eng, id); err == nil {
		t.Fatalf("run from the lost history is still loaded")
	}

	// the node crashes in the middle of a catchup install.
	if err := m.eng.WipeColdAndAuxForInstall(); err != nil {
		t.Fatalf("WipeColdAndAuxForInstall: %v", err)
	}
	m.restart(t)
	requireNeedsCatchupMarker(t, m, true, "open after a crash during the install")
	m.restart(t)
	requireNeedsCatchupMarker(t, m, true, "second open after a crash during the install")

	if err := m.eng.WipeColdAndAuxForInstall(); err != nil {
		t.Fatalf("WipeColdAndAuxForInstall: %v", err)
	}
	m.eng.WriteRunCutForTest(t, 0, 0)
	if err := m.eng.ResetFromColdSnapshot(1, 0, 0); err != nil {
		t.Fatalf("ResetFromColdSnapshot: %v", err)
	}
	requireNeedsCatchupMarker(t, m, false, "after the catchup install")
	m.restart(t)
	requireNeedsCatchupMarker(t, m, false, "open after the catchup install")
}

// setupSecondColdDelete makes a cold run, migrates it with a failed wait,
// commits the Migrate with a write on another run, and flushes the migrated
// run to cold again.  the Migrate cold delete still waits.
func setupSecondColdDelete(t *testing.T, seed uint64) (*markerTestEngine, ulid.ULID) {
	t.Helper()
	ctx := context.Background()
	m := newFencedMarkerTestEngine(t, seed)
	id := makeFenceTestRunID(seed + 1)
	cs := makeFenceTestCreateState(id, "second-cold-delete")
	if _, err := m.eng.CreateRecord(ctx, cs); err != nil {
		t.Fatalf("Create: %v", err)
	}
	big, _ := json.Marshal(strings.Repeat("x", 300<<10))
	if _, err := engAppendItem(ctx, m.eng, id, "big", big, 0); err != nil {
		t.Fatalf("AppendItem: %v", err)
	}
	if err := m.eng.FlushRun(id); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}

	m.commit.Store(false)
	mig := cs
	mig.Events = [][]byte{[]byte(`{"name":"test/migrated","data":{}}`)}
	mig.ReplaceIfExists = true
	_, migErr := m.eng.CreateRecord(ctx, mig)
	requireOutcomeUnknown(t, "Migrate", migErr)
	m.commit.Store(true)
	if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(makeFenceTestRunID(seed+5), "other")); err != nil {
		t.Fatalf("Create other: %v", err)
	}
	if err := m.eng.FlushRun(id); err != nil {
		t.Fatalf("FlushRun after migrate: %v", err)
	}
	sp, bi, _ := m.eng.index.tryRLockSprig(id)
	_, ent, found := sp.findLocked(bi, id)
	loc := cold.ColdLoc(ent.ColdLoc())
	sp.mu.RUnlock()
	if !found || loc.IsZero() {
		t.Fatalf("migrated run is not cold: found=%v", found)
	}
	return m, id
}

// a cold run already has an unpersisted cold delete from an earlier Migrate.
// an uncommitted Delete stays in the overlay, does not change the cold store,
// and a rollback of the Delete keeps the migrated run after a tombstone flush
// and a restart.
func TestSecondUncommittedColdDeleteWaits(t *testing.T) {
	ctx := context.Background()
	seed := uint64(11300)
	m, id := setupSecondColdDelete(t, seed)
	pendingBefore := m.eng.cold.PendingTombstones()
	term, committed, _, hash := m.eng.WALState()

	m.commit.Store(false)
	requireOutcomeUnknown(t, "Delete", engDelete(ctx, m.eng, id))
	if n := m.eng.cold.PendingTombstones(); n != pendingBefore {
		t.Fatalf("cold store pending tombstones %d -> %d after an uncommitted Delete", pendingBefore, n)
	}
	if !m.eng.HasPendingOverlay() {
		t.Fatalf("expected uncommitted Delete to remain in overlay")
	}

	m.rollBackTo(t, term, committed, hash)
	for i := 0; i < 4; i++ {
		if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(makeFenceTestRunID(seed+20+uint64(i)), fmt.Sprintf("after-%d", i))); err != nil {
			t.Fatalf("Create after rollback: %v", err)
		}
	}
	if err := m.eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	term2, _, _, _ := m.eng.WALState()
	m.restart(t)
	m.eng.Unfence(term2)
	st, err := engLoadAll(ctx, m.eng, id)
	if err != nil {
		t.Fatalf("committed migrated run after rollback and restart: %v", err)
	}
	if len(st.Events) != 1 || !strings.Contains(string(st.Events[0]), "test/migrated") {
		t.Fatalf("events = %s, want the migrated event", st.Events)
	}
}

// both waiting cold deletes of a run go to the cold store after the Delete
// commits.  the run stays deleted after a restart.
func TestSecondColdDeleteRunsAfterCommit(t *testing.T) {
	ctx := context.Background()
	seed := uint64(11400)
	m, id := setupSecondColdDelete(t, seed)

	m.commit.Store(false)
	requireOutcomeUnknown(t, "Delete", engDelete(ctx, m.eng, id))
	m.commit.Store(true)
	if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(makeFenceTestRunID(seed+6), "commit")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := m.eng.FlushPendingReplicatedContext(ctx); err != nil {
		t.Fatalf("FlushPendingReplicatedContext: %v", err)
	}
	if err := m.eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	if m.eng.HasPendingOverlay() {
		t.Fatalf("expected overlay to drain after commit+apply")
	}
	if got := m.eng.unpersistedColdDeleteLSN(id); got != 0 {
		t.Fatalf("unpersistedColdDeleteLSN after commit+FlushTombstones = %d, want 0", got)
	}
	if _, err := engLoadAll(ctx, m.eng, id); err == nil {
		t.Fatalf("deleted run loads after the commit")
	}
	term, _, _, _ := m.eng.WALState()
	m.restart(t)
	m.eng.Unfence(term)
	if _, err := engLoadAll(ctx, m.eng, id); err == nil {
		t.Fatalf("deleted run loads after a restart")
	}
}

// the shard WAL has only a RecShardReset at LSN 0 and the cold store has a
// run from the old history.  the open deletes the cold data and reports
// NeedsCatchup.
func TestWALResetToZeroWithColdNeedsCatchup(t *testing.T) {
	ctx := context.Background()
	seed := uint64(11500)
	m := newFencedMarkerTestEngine(t, seed)
	id := makeFenceTestRunID(seed + 1)
	if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "wal-reset")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := m.eng.FlushRun(id); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}
	if err := m.eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	w, err := wal.Open(m.walFS, wal.WithClock(m.clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(512))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	if err := w.AppendShardReset(1, 0, 0, 0); err != nil {
		t.Fatalf("AppendShardReset: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("wal Close: %v", err)
	}

	m.eng = m.open(t, true)
	requireNeedsCatchupMarker(t, m, true, "open after a WAL reset to LSN 0")
	if _, err := engLoadAll(ctx, m.eng, id); err == nil {
		t.Fatalf("run from the old history is still loaded")
	}
}

// with commit tracking, RebuildFromWALAll replays a record above the commit
// point and keeps the old commit point.
func TestRebuildAllKeepsCommitPoint(t *testing.T) {
	ctx := context.Background()
	seed := uint64(11600)
	m := newFencedMarkerTestEngine(t, seed)
	id := makeFenceTestRunID(seed + 1)
	if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "rebuild-all")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	m.commit.Store(false)
	_, err := engAppendItem(ctx, m.eng, id, "s1", []byte(`"v1"`), 0)
	requireOutcomeUnknown(t, "AppendItem", err)
	committed := m.eng.CommittedLSN()
	if _, dur, _, _ := m.eng.WALState(); dur <= committed {
		t.Fatalf("durable LSN %d, want above the commit point %d", dur, committed)
	}

	if _, _, _, err := m.eng.Fence(); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	if err := m.eng.RebuildFromWALAll(); err != nil {
		t.Fatalf("RebuildFromWALAll: %v", err)
	}
	if got := m.eng.CommittedLSN(); got != committed {
		t.Fatalf("commit point after RebuildFromWALAll = %d, want %d", got, committed)
	}
}

// a cold delete fails while an earlier Delete or Migrate of the same run has
// a pin at a lower LSN.  only the pin of the failed call goes.
func TestFailedColdDeleteKeepsEarlierPin(t *testing.T) {
	seed := uint64(11700)
	m := newFencedMarkerTestEngine(t, seed)
	run := makeFenceTestRunID(seed + 1)
	m.eng.recordUnpersistedColdDelete(run, 10, 1)
	m.eng.markQueuedColdDelete(run, 1)
	m.eng.recordUnpersistedColdDelete(run, 20, 2)
	m.eng.clearUnpersistedColdDelete(run, 2, 20)
	if got := m.eng.unpersistedColdDeleteLSN(run); got != 10 {
		t.Fatalf("pin after the failed cold delete = %d, want the earlier pin 10", got)
	}

	other := makeFenceTestRunID(seed + 2)
	m.eng.recordUnpersistedColdDelete(other, 30, 1)
	m.eng.clearUnpersistedColdDelete(other, 1, 30)
	if got := m.eng.unpersistedColdDeleteLSN(other); got != 0 {
		t.Fatalf("pin of a failed cold delete with no earlier pin = %d, want 0", got)
	}
}

// RebuildFromWALAll keeps the commit point after a full WAL reclaim leaves no
// records to replay.
func TestRebuildAllPreservesCommitAfterFullReclaim(t *testing.T) {
	ctx := context.Background()
	seed := uint64(11800)
	m := newFencedMarkerTestEngine(t, seed)
	id := makeFenceTestRunID(seed + 1)
	if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "reclaim-rebuild")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := m.eng.FlushRun(id); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}
	m.fillCommittedWAL(t, ctx, seed+2)
	if _, err := m.eng.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}
	committed := m.eng.CommittedLSN()
	if committed == 0 {
		t.Fatalf("CommittedLSN before RebuildFromWALAll = 0, want > 0")
	}
	if got := m.eng.CheckpointLSN(); got <= committed {
		t.Fatalf("CheckpointLSN = %d, want > committed %d so WAL replay yields 0 records", got, committed)
	}

	if _, _, _, err := m.eng.Fence(); err != nil {
		t.Fatalf("Fence: %v", err)
	}
	if err := m.eng.RebuildFromWALAll(); err != nil {
		t.Fatalf("RebuildFromWALAll: %v", err)
	}
	if got := m.eng.CommittedLSN(); got != committed {
		t.Fatalf("CommittedLSN after RebuildFromWALAll = %d, want %d", got, committed)
	}
}

// A cold store containing only tombstones (coldMaxFlushedLSN == 0) still
// triggers NeedsCatchup when the WAL is lost.
func TestWALLostWithColdTombstoneOnlyNeedsCatchup(t *testing.T) {
	ctx := context.Background()
	seed := uint64(11900)
	m := newFencedMarkerTestEngine(t, seed)
	id := makeFenceTestRunID(seed + 1)
	if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "cold-tomb-only")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := m.eng.FlushRun(id); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}
	if err := engDelete(ctx, m.eng, id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := m.eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	if err := m.eng.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock: %v", err)
	}
	// Defrag drops the dead run record while retaining the sealed cold tombstone
	// block (so coldMaxFlushedLSN on reopen is 0, while cold blocks / tombstones
	// remain on disk).
	_, _ = m.eng.DefragStep()
	if err := m.eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	m.walFS = sim.NewSimFS(sim.NewRand(seed + 9))
	m.eng = m.open(t, true)
	requireNeedsCatchupMarker(t, m, true, "open after WAL loss with cold tombstones")
}

// Flushing an older queued cold tombstone must not clear the WAL pin for a
// newer cold delete of the same run at a higher generation and LSN.
func TestPartialTombstoneFlushKeepsNewerPin(t *testing.T) {
	seed := uint64(11950)
	m := newFencedMarkerTestEngine(t, seed)
	run := makeFenceTestRunID(seed + 1)

	m.eng.recordUnpersistedColdDelete(run, 10, 1)
	m.eng.markQueuedColdDelete(run, 1)
	m.eng.recordUnpersistedColdDelete(run, 20, 2)
	m.eng.markQueuedColdDelete(run, 2)

	if got := m.eng.unpersistedColdDeleteLSN(run); got != 10 {
		t.Fatalf("earliest pin before flush = %d, want 10", got)
	}
	if got := m.eng.maxUnpersistedColdDeleteLSN(run); got != 20 {
		t.Fatalf("latest pin before flush = %d, want 20", got)
	}

	m.eng.clearFlushedColdDeletes([]cold.TombstoneEntry{{
		RunID:      run,
		Generation: 1,
		WALlsn:     10,
	}})

	if got := m.eng.unpersistedColdDeleteLSN(run); got != 20 {
		t.Fatalf("pin after flushing gen=1 = %d, want newer pin 20 preserved", got)
	}
	if !m.eng.hasUnpersistedColdDeletes() {
		t.Fatalf("hasUnpersistedColdDeletes = false, want true while gen=2 is unpersisted")
	}
}

// Verify that an ambiguous finishWAL error (ErrMutationOutcomeUnknown) or a
// cold.DeleteRunWithLSN failure in Delete or Migrate keeps the cold delete
// recoverable via coldDeletesAwaitingCommit instead of wedging coldTombPending
// or omitting the cold tombstone once committed / recovered.
func TestColdDeleteUnknownOutcomeAndDeleteRunErrorDoNotWedge(t *testing.T) {
	t.Run("Delete ErrMutationOutcomeUnknown defers until commit then ReclaimWAL advances", func(t *testing.T) {
		ctx := context.Background()
		seed := uint64(11960)
		m := newFencedMarkerTestEngine(t, seed)
		id := makeFenceTestRunID(seed + 1)
		if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "del-unknown")); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := m.eng.FlushRun(id); err != nil {
			t.Fatalf("FlushRun: %v", err)
		}

		// Install a replication hook that fails Delete with a non-context error
		// so finishWAL wraps it in ErrMutationOutcomeUnknown without committing.
		quorumErr := errors.New("quorum timeout")
		m.eng.SetReplicationHook(fenceTestRepHook(func(_ context.Context, rec wal.Record) error {
			if runWALOpOf(rec) == runWALOpDeleteRun {
				return quorumErr
			}
			m.eng.SetCommittedLSN(rec.LSN)
			return nil
		}))

		err := engDelete(ctx, m.eng, id)
		if !errors.Is(err, ErrMutationOutcomeUnknown) || !errors.Is(err, quorumErr) {
			t.Fatalf("Delete err = %v, want ErrMutationOutcomeUnknown wrapping %v", err, quorumErr)
		}
		_, delLSN, _, _ := m.eng.WALState()

		// Under VisibilityCommitOverlay, while delLSN is uncommitted it stays in
		// runOverlay (cold tombstone is not queued until Apply after commit).
		if n := m.eng.cold.PendingTombstones(); n != 0 {
			t.Fatalf("PendingTombstones while uncommitted = %d, want 0", n)
		}
		if !m.eng.HasPendingOverlay() {
			t.Fatalf("expected uncommitted Delete to remain pending in runOverlay")
		}

		// Once committed, ReclaimWAL must queue and flush the cold tombstone,
		// clear coldTombPending, and advance CheckpointLSN past delLSN.
		m.eng.SetCommittedLSN(delLSN)
		if _, err := m.eng.ReclaimWAL(0); err != nil {
			t.Fatalf("ReclaimWAL after commit: %v", err)
		}
		if got := m.eng.unpersistedColdDeleteLSN(id); got != 0 {
			t.Fatalf("unpersistedColdDeleteLSN after commit+ReclaimWAL = %d, want 0", got)
		}
		if cp := m.eng.CheckpointLSN(); cp <= delLSN {
			t.Fatalf("CheckpointLSN = %d, want > delLSN %d (coldTombPending must not wedge)", cp, delLSN)
		}
		if m.eng.cold.MaxTombstoneGen(id) == 0 {
			t.Fatalf("expected cold tombstone to be recorded for deleted run")
		}
	})

	t.Run("Migrate ErrMutationOutcomeUnknown defers until commit then ReclaimWAL advances", func(t *testing.T) {
		ctx := context.Background()
		seed := uint64(11970)
		m := newFencedMarkerTestEngine(t, seed)
		id := makeFenceTestRunID(seed + 1)
		cs := makeFenceTestCreateState(id, "mig-unknown")
		if _, err := m.eng.CreateRecord(ctx, cs); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := m.eng.FlushRun(id); err != nil {
			t.Fatalf("FlushRun: %v", err)
		}

		quorumErr := errors.New("quorum timeout")
		m.eng.SetReplicationHook(fenceTestRepHook(func(_ context.Context, rec wal.Record) error {
			if runWALOpOf(rec) == runWALOpMigrateRun {
				return quorumErr
			}
			m.eng.SetCommittedLSN(rec.LSN)
			return nil
		}))

		mig := cs
		mig.ReplaceIfExists = true
		_, err := m.eng.CreateRecord(ctx, mig)
		if !errors.Is(err, ErrMutationOutcomeUnknown) || !errors.Is(err, quorumErr) {
			t.Fatalf("Migrate err = %v, want ErrMutationOutcomeUnknown wrapping %v", err, quorumErr)
		}
		_, migLSN, _, _ := m.eng.WALState()

		if n := m.eng.cold.PendingTombstones(); n != 0 {
			t.Fatalf("PendingTombstones while uncommitted = %d, want 0", n)
		}
		if !m.eng.HasPendingOverlay() {
			t.Fatalf("expected uncommitted Migrate to remain pending in runOverlay")
		}

		// Commit Migrate, flush the migrated hot run, and reclaim WAL: the old
		// cold copy's tombstone must be recorded and unpersistedColdDeletes cleared.
		m.eng.SetCommittedLSN(migLSN)
		if err := m.eng.FlushRun(id); err != nil {
			t.Fatalf("FlushRun migrated run: %v", err)
		}
		if _, err := m.eng.ReclaimWAL(0); err != nil {
			t.Fatalf("ReclaimWAL after commit: %v", err)
		}
		if got := m.eng.unpersistedColdDeleteLSN(id); got != 0 {
			t.Fatalf("unpersistedColdDeleteLSN after commit+ReclaimWAL = %d, want 0", got)
		}
		if cp := m.eng.CheckpointLSN(); cp <= migLSN {
			t.Fatalf("CheckpointLSN = %d, want > migLSN %d", cp, migLSN)
		}
		if m.eng.cold.MaxTombstoneGen(id) == 0 {
			t.Fatalf("expected cold tombstone to be recorded for migrated run's old cold copy")
		}
	})

	t.Run("DeleteRunWithLSN error keeps delete deferred and recoverable", func(t *testing.T) {
		ctx := context.Background()
		for _, isMigrate := range []bool{false, true} {
			name := "Delete"
			if isMigrate {
				name = "Migrate"
			}
			t.Run(name, func(t *testing.T) {
				seed := uint64(11980)
				if isMigrate {
					seed += 10
				}
				m := newFencedMarkerTestEngine(t, seed)
				id := makeFenceTestRunID(seed + 1)
				cs := makeFenceTestCreateState(id, "delrun-err-"+name)
				if _, err := m.eng.CreateRecord(ctx, cs); err != nil {
					t.Fatalf("Create: %v", err)
				}
				if err := m.eng.FlushRun(id); err != nil {
					t.Fatalf("FlushRun: %v", err)
				}
				sp, bi, _ := m.eng.index.tryRLockSprig(id)
				_, ent, found := sp.findLocked(bi, id)
				oldLoc := cold.ColdLoc(ent.ColdLoc())
				sp.mu.RUnlock()
				if !found || oldLoc.IsZero() {
					t.Fatalf("expected cold run, found=%v loc=%x", found, uint64(oldLoc))
				}

				// Halt the cold store inside ApplyHook right before applyOverlayRec
				// executes Delete/Migrate so the write passes healthy entry checks
				// and Apply deterministically hits cold.ErrColdHalted inside DeleteRunWithLSN.
				m.eng.SetReplicationHook(localSyncRepHookFunc(func(_ context.Context, rec wal.Record, waitLocal func() error) error {
					if err := waitLocal(); err != nil {
						return err
					}
					m.eng.SetCommittedLSN(rec.LSN)
					return nil
				}))
				m.eng.SetApplyHookForTest(func(rec wal.Record) error {
					if op := runWALOpOf(rec); op == runWALOpDeleteRun || op == runWALOpMigrateRun {
						m.coldFS.InjectSyncError(sim.ErrInjectedIO, 1)
						if err := m.eng.cold.SealActiveBlock(); err == nil {
							t.Errorf("expected cold SealActiveBlock to fail under InjectSyncError")
						}
					}
					return nil
				})

				var opErr error
				if isMigrate {
					mig := cs
					mig.ReplaceIfExists = true
					_, opErr = m.eng.CreateRecord(ctx, mig)
				} else {
					opErr = engDelete(ctx, m.eng, id)
				}
				if opErr != nil && !errors.Is(opErr, cold.ErrColdHalted) {
					t.Fatalf("%s err = %v, want nil or cold.ErrColdHalted", name, opErr)
				}
				// Under VisibilityCommitOverlay, DeleteRunWithLSN runs inside Apply.
				// Drain Apply so the halted cold store error is observed and latched.
				applyErr := m.eng.FlushPendingReplicatedContext(ctx)
				if opErr == nil && !errors.Is(applyErr, cold.ErrColdHalted) {
					t.Fatalf("%s Apply err = %v, want cold.ErrColdHalted", name, applyErr)
				}
				if !m.eng.cold.Halted() {
					t.Fatalf("expected cold store to be halted")
				}
				if !errors.Is(m.eng.UnhealthyError(), cold.ErrColdHalted) {
					t.Fatalf("expected UnhealthyError to latch cold.ErrColdHalted, got %v", m.eng.UnhealthyError())
				}
				_, opLSN, _, _ := m.eng.WALState()

				// The WAL pin and unqueued cold delete must stay retained so
				// recovery replays the committed delete/migrate cleanly instead
				// of stranding coldTombPending or dropping the tombstone.
				if got := m.eng.unpersistedColdDeleteLSN(id); got != opLSN {
					t.Fatalf("unpersistedColdDeleteLSN = %d, want %d", got, opLSN)
				}
				m.eng.tombMu.Lock()
				var retained bool
				for _, entry := range m.eng.unpersistedColdDeletes[id] {
					if entry.loc == oldLoc && !entry.queued {
						retained = true
						break
					}
				}
				m.eng.tombMu.Unlock()
				if !retained {
					t.Fatalf("expected failed DeleteRunWithLSN to retain unqueued entry in unpersistedColdDeletes")
				}

				// Persist commit point and restart cleanly on healthy disk to
				// verify recovery + ReclaimWAL flushes the retained cold delete.
				if err := m.eng.rt.WAL().PersistCommittedLSN(m.eng.shardID, opLSN); err != nil {
					t.Fatalf("PersistCommittedLSN: %v", err)
				}
				termBefore, _, _, _ := m.eng.WALState()
				m.restart(t)
				m.eng.SetCommittedLSN(opLSN)
				m.eng.Unfence(termBefore)

				if isMigrate {
					if err := m.eng.FlushRun(id); err != nil {
						t.Fatalf("FlushRun after cold recovery: %v", err)
					}
				}
				if _, err := m.eng.ReclaimWAL(0); err != nil {
					t.Fatalf("ReclaimWAL after cold recovery: %v", err)
				}
				if got := m.eng.unpersistedColdDeleteLSN(id); got != 0 {
					t.Fatalf("unpersistedColdDeleteLSN after recovery+ReclaimWAL = %d, want 0", got)
				}
				if cp := m.eng.CheckpointLSN(); cp <= opLSN {
					t.Fatalf("CheckpointLSN = %d, want > opLSN %d", cp, opLSN)
				}
				if m.eng.cold.MaxTombstoneGen(id) == 0 {
					t.Fatalf("expected cold tombstone after recovery")
				}
			})
		}
	})
}

type localSyncRepHookFunc func(ctx context.Context, rec wal.Record, waitLocal func() error) error

func (f localSyncRepHookFunc) OnMutation(ctx context.Context, rec wal.Record) error {
	return f(ctx, rec, func() error { return nil })
}

func (f localSyncRepHookFunc) OnMutationWithLocalSync(ctx context.Context, rec wal.Record, waitLocal func() error) error {
	return f(ctx, rec, waitLocal)
}

// FlushDirtyForSnapshot must call queueCommittedColdDeletesLocked again after
// waiting on inFlightColdDeletes so a cold delete deferred while waiting is
// flushed before FlushTombstonesUpTo(snapLSN) seals the snapshot.
func TestFlushDirtyForSnapshotQueuesDeferredColdDeleteAfterWait(t *testing.T) {
	ctx := context.Background()
	seed := uint64(12000)
	m := newFencedMarkerTestEngine(t, seed)
	id := makeFenceTestRunID(seed + 1)
	if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "snap-deferred-del")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := m.eng.FlushRun(id); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}

	delStaged := make(chan uint64, 1)
	delResume := make(chan struct{})
	m.eng.SetReplicationHook(localSyncRepHookFunc(func(_ context.Context, rec wal.Record, waitLocal func() error) error {
		if runWALOpOf(rec) == runWALOpDeleteRun {
			delStaged <- rec.LSN
			<-delResume
			// Return an ambiguous error BEFORE waitLocal() so delLSN >
			// shardDurableLSN(), forcing deleteInternal to defer via
			// deferColdDeleteUntilCommit and decrement inFlightColdDeletes.
			return errors.New("transient hook timeout")
		}
		if err := waitLocal(); err != nil {
			return err
		}
		m.eng.SetCommittedLSN(rec.LSN)
		return nil
	}))

	delDone := make(chan error, 1)
	go func() {
		delDone <- engDelete(ctx, m.eng, id)
	}()
	delLSN := <-delStaged

	// Start FlushDirtyForSnapshot(delLSN) while Delete is paused in finishWAL
	// (before waitLocal), so FlushDirtyForSnapshot blocks until Delete defers
	// and WAL durability/commit catches up to delLSN.
	snapDone := make(chan error, 1)
	go func() {
		snapDone <- m.eng.FlushDirtyForSnapshot(ctx, delLSN, 0)
	}()

	// Verify FlushDirtyForSnapshot blocks before in-flight Delete finishes.
	select {
	case err := <-snapDone:
		close(delResume)
		t.Fatalf("FlushDirtyForSnapshot returned before in-flight Delete finished: %v (delErr=%v)", err, <-delDone)
	case <-time.After(20 * time.Millisecond):
	}

	// Let Delete defer its cold delete (delLSN > shardDurableLSN()) and
	// decrement inFlightColdDeletes -> 0, then flush WAL and commit delLSN so
	// FlushDirtyForSnapshot queues and flushes the deferred cold tombstone.
	close(delResume)
	if err := <-delDone; !errors.Is(err, ErrMutationOutcomeUnknown) {
		t.Fatalf("Delete err = %v, want ErrMutationOutcomeUnknown", err)
	}
	if err := m.eng.FlushWAL(); err != nil {
		t.Fatalf("FlushWAL: %v", err)
	}
	m.eng.SetCommittedLSN(delLSN)
	if err := <-snapDone; err != nil {
		t.Fatalf("FlushDirtyForSnapshot(%d): %v", delLSN, err)
	}

	// The deferred cold delete MUST have been queued and flushed into the
	// snapshot before FlushDirtyForSnapshot returned.
	if got := m.eng.unpersistedColdDeleteLSN(id); got != 0 {
		t.Fatalf("unpersistedColdDeleteLSN after FlushDirtyForSnapshot = %d, want 0", got)
	}
	if m.eng.cold.MaxTombstoneGen(id) == 0 {
		t.Fatalf("expected cold tombstone to be durably flushed by FlushDirtyForSnapshot")
	}
}

// deleteInternal must record unpersistedColdDelete before releasing sp.mu so
// that a concurrent Create reusing the tombstone slot (wiping syncMeta) while
// Delete is still waiting for WAL durability cannot let DefragStep drop the
// old cold record before the Delete WAL record is durable.
func TestDeleteRecordsUnpersistedPinBeforeReleasingSprig(t *testing.T) {
	ctx := context.Background()
	seed := uint64(12020)
	m := newFencedMarkerTestEngine(t, seed)

	idTarget := makeFenceTestRunID(seed + 1)
	if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(idTarget, "del-pin-target")); err != nil {
		t.Fatalf("Create(target): %v", err)
	}
	if err := m.eng.FlushRun(idTarget); err != nil {
		t.Fatalf("FlushRun(target): %v", err)
	}

	// Add and delete several filler runs in the same cold block so that once
	// sealed, the block is heavily dead and immediately eligible for DefragStep.
	for i := 0; i < 8; i++ {
		fid := makeFenceTestRunID(seed + 10 + uint64(i))
		if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(fid, fmt.Sprintf("del-pin-fill-%d", i))); err != nil {
			t.Fatalf("Create(fill %d): %v", i, err)
		}
		if _, err := engAppendItem(ctx, m.eng, fid, "pad", []byte(`"`+strings.Repeat("a", 8192)+`"`), 0); err != nil {
			t.Fatalf("AppendItem(fill %d): %v", i, err)
		}
		if err := m.eng.FlushRun(fid); err != nil {
			t.Fatalf("FlushRun(fill %d): %v", i, err)
		}
		if err := engDelete(ctx, m.eng, fid); err != nil {
			t.Fatalf("Delete(fill %d): %v", i, err)
		}
	}
	if err := m.eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	if err := m.eng.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock: %v", err)
	}

	// Record target's cold block location before Delete.
	sp, bi, _ := m.eng.index.tryRLockSprig(idTarget)
	_, ent, found := sp.findLocked(bi, idTarget)
	origLoc := cold.ColdLoc(ent.ColdLoc())
	sp.mu.RUnlock()
	if !found || origLoc.IsZero() {
		t.Fatalf("target run not in cold: found=%v loc=%x", found, uint64(origLoc))
	}

	// Pause Delete(idTarget) inside finishWAL BEFORE waitLocal() so its WAL
	// record is NOT durable yet (delLSN > shardDurableLSN()).
	delStaged := make(chan uint64, 1)
	delResume := make(chan struct{})
	var pauseTargetDelete atomic.Bool
	pauseTargetDelete.Store(true)
	m.eng.SetReplicationHook(localSyncRepHookFunc(func(_ context.Context, rec wal.Record, waitLocal func() error) error {
		if runWALOpOf(rec) == runWALOpDeleteRun && pauseTargetDelete.CompareAndSwap(true, false) {
			delStaged <- rec.LSN
			<-delResume
			if err := waitLocal(); err != nil {
				return err
			}
			m.eng.SetCommittedLSN(rec.LSN)
			return nil
		}
		if err := waitLocal(); err != nil {
			return err
		}
		m.eng.SetCommittedLSN(rec.LSN)
		return nil
	}))

	delDone := make(chan error, 1)
	go func() {
		delDone <- engDelete(ctx, m.eng, idTarget)
	}()
	delLSN := <-delStaged

	// Under VisibilityCommitOverlay, a concurrent ReplaceIfExists Create on
	// idTarget waits on uncommitted delLSN (it cannot overtake Delete or wipe
	// its tombstone before Delete commits). Once Delete resumes and commits,
	// Delete records its unpersistedColdDeletes pin under sp.mu before releasing
	// the sprig, and Create then reuses the tombstone slot while the pin remains!
	recreateDone := make(chan error, 1)
	recreateReq := makeFenceTestCreateState(idTarget, "del-pin-recreate")
	recreateReq.ReplaceIfExists = true
	go func() {
		_, err := m.eng.CreateRecord(ctx, recreateReq)
		recreateDone <- err
	}()
	select {
	case err := <-recreateDone:
		close(delResume)
		t.Fatalf("Create(ReplaceIfExists) overtook uncommitted Delete: err=%v", err)
	case <-time.After(30 * time.Millisecond):
	}

	close(delResume)
	if err := <-delDone; err != nil {
		t.Fatalf("Delete(idTarget): %v", err)
	}
	if err := <-recreateDone; err != nil {
		t.Fatalf("Create(ReplaceIfExists): %v", err)
	}
	if err := m.eng.FlushPendingReplicatedContext(ctx); err != nil {
		t.Fatalf("FlushPendingReplicatedContext: %v", err)
	}

	// Verify Create reused the slot (run is now TierHot with ColdLoc==0, so
	// tombMeta no longer carries coldTombPending or DeleteLSN).
	sp, bi, _ = m.eng.index.tryRLockSprig(idTarget)
	_, curEnt, curFound := sp.findLocked(bi, idTarget)
	sp.mu.RUnlock()
	if !curFound || curEnt.TierState() != TierHot || curEnt.ColdLoc() != 0 {
		t.Fatalf("expected Create to reuse tombstone slot as TierHot without ColdLoc, got found=%v tier=%v loc=%x", curFound, curEnt.TierState(), curEnt.ColdLoc())
	}

	// Even though Create wiped tombMeta on the tombstone slot, the unpersisted
	// cold delete pin recorded under sp.mu MUST still protect delLSN until
	// FlushTombstones durably persists the tombstone!
	if got := m.eng.unpersistedColdDeleteLSN(idTarget); got != delLSN {
		t.Fatalf("unpersistedColdDeleteLSN after Delete+Create reuse = %d, want %d", got, delLSN)
	}

	if err := m.eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	if got := m.eng.unpersistedColdDeleteLSN(idTarget); got != 0 {
		t.Fatalf("unpersistedColdDeleteLSN after Delete+FlushTombstones = %d, want 0", got)
	}
}
