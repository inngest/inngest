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

	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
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
func TestFixR11Data_WALLostNeedsCatchupSurvivesRestarts(t *testing.T) {
	ctx := context.Background()
	seed := uint64(11100)
	m := newLeftoverTestEngine(t, seed)
	id := makeFenceTestRunID(seed + 1)
	if _, err := m.eng.Create(ctx, makeFenceTestCreateState(id, "r11-wal-lost")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := m.eng.FlushRun(id.RunID); err != nil {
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
	if _, err := m.eng.LoadState(ctx, id); err == nil {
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
	if err := m.eng.ResetFromColdSnapshot(1, 0, 0); err != nil {
		t.Fatalf("ResetFromColdSnapshot: %v", err)
	}
	requireNeedsCatchupMarker(t, m, false, "after the catchup install")
	m.restart(t)
	requireNeedsCatchupMarker(t, m, false, "open after the catchup install")
}

// the aux spill store has a committed claim and the cold store has no block.
// a normal restart keeps the claim.  when the WAL is lost, the open deletes
// the aux segments and reports NeedsCatchup.
func TestFixR11Data_WALLostWithAuxOnlyNeedsCatchup(t *testing.T) {
	ctx := context.Background()
	seed := uint64(11200)
	m := newLeftoverTestEngine(t, seed)
	md := statev2.Metadata{ID: makeFenceTestRunID(seed + 1)}
	claim, err := m.eng.ClaimFinalization(ctx, md)
	if err != nil || !claim.Claimed() {
		t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
	}
	token := m.claimToken(t, md)
	_, committed, _, _ := m.eng.WALState()
	if err := m.eng.FlushDirtyForSnapshot(ctx, committed, 0); err != nil {
		t.Fatalf("FlushDirtyForSnapshot: %v", err)
	}
	if st := m.eng.cold.Stats(); st.AllocatedColdBlocks != 0 {
		t.Fatalf("cold blocks = %d, want 0", st.AllocatedColdBlocks)
	}

	m.restart(t)
	requireNeedsCatchupMarker(t, m, false, "open with the WAL")
	requireAuxClaimActive(t, m.eng, md, token, "after a restart with the WAL")
	if err := m.eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	m.walFS = sim.NewSimFS(sim.NewRand(seed + 9))
	m.eng = m.open(t, true)
	requireNeedsCatchupMarker(t, m, true, "open after the WAL is lost")
	if st := m.eng.auxSpill.Stats(); st.IdemSegments+st.ClaimSegments != 0 {
		t.Fatalf("aux segments after the open = %d idem, %d claim, want 0", st.IdemSegments, st.ClaimSegments)
	}
}

// setupSecondColdDelete makes a cold run, migrates it with a failed wait,
// commits the Migrate with a write on another run, and flushes the migrated
// run to cold again.  the Migrate cold delete still waits.
func setupSecondColdDelete(t *testing.T, seed uint64) (*markerTestEngine, statev2.ID) {
	t.Helper()
	ctx := context.Background()
	m := newLeftoverTestEngine(t, seed)
	id := makeFenceTestRunID(seed + 1)
	cs := makeFenceTestCreateState(id, "r11-second-cold-delete")
	if _, err := m.eng.Create(ctx, cs); err != nil {
		t.Fatalf("Create: %v", err)
	}
	big, _ := json.Marshal(strings.Repeat("x", 300<<10))
	if _, err := m.eng.SaveStep(ctx, id, "big", big); err != nil {
		t.Fatalf("SaveStep: %v", err)
	}
	if err := m.eng.FlushRun(id.RunID); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}

	m.commit.Store(false)
	requireOutcomeUnknown(t, "Migrate", m.eng.Migrate(ctx, statev2.MigrateState{
		Metadata: cs.Metadata,
		Events:   []json.RawMessage{json.RawMessage(`{"name":"test/migrated","data":{}}`)},
	}))
	m.commit.Store(true)
	if _, err := m.eng.Create(ctx, makeFenceTestCreateState(makeFenceTestRunID(seed+5), "r11-other")); err != nil {
		t.Fatalf("Create other: %v", err)
	}
	if err := m.eng.FlushRun(id.RunID); err != nil {
		t.Fatalf("FlushRun after migrate: %v", err)
	}
	sp, bi, _ := m.eng.index.tryRLockSprig(id.RunID)
	_, ent, found := sp.findLocked(bi, id.RunID)
	loc := cold.ColdLoc(ent.ColdLoc)
	sp.mu.RUnlock()
	if !found || loc.IsZero() {
		t.Fatalf("migrated run is not cold: found=%v", found)
	}
	if n := waitingColdDeletes(m, id); n != 1 {
		t.Fatalf("waiting cold deletes before the Delete = %d, want 1", n)
	}
	return m, id
}

func waitingColdDeletes(m *markerTestEngine, id statev2.ID) int {
	m.eng.tombMu.Lock()
	defer m.eng.tombMu.Unlock()
	return len(m.eng.coldDeletesAwaitingCommit[id.RunID])
}

// a run already has a cold delete that waits for commit.  a Delete with a
// failed wait does not change the cold store, and a rollback of the Delete
// keeps the migrated run after a tombstone flush and a restart.
func TestFixR11Data_SecondUncommittedColdDeleteWaits(t *testing.T) {
	ctx := context.Background()
	seed := uint64(11300)
	m, id := setupSecondColdDelete(t, seed)
	pendingBefore := m.eng.cold.PendingTombstones()
	term, committed, _, hash := m.eng.WALState()

	m.commit.Store(false)
	requireOutcomeUnknown(t, "Delete", m.eng.Delete(ctx, id))
	if n := m.eng.cold.PendingTombstones(); n != pendingBefore {
		t.Fatalf("cold store pending tombstones %d -> %d after an uncommitted Delete", pendingBefore, n)
	}
	if n := waitingColdDeletes(m, id); n != 2 {
		t.Fatalf("waiting cold deletes after the Delete = %d, want 2", n)
	}

	m.rollBackTo(t, term, committed, hash)
	for i := 0; i < 4; i++ {
		if _, err := m.eng.Create(ctx, makeFenceTestCreateState(makeFenceTestRunID(seed+20+uint64(i)), fmt.Sprintf("r11-after-%d", i))); err != nil {
			t.Fatalf("Create after rollback: %v", err)
		}
	}
	if err := m.eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	term2, _, _, _ := m.eng.WALState()
	m.restart(t)
	m.eng.Unfence(term2)
	st, err := m.eng.LoadState(ctx, id)
	if err != nil {
		t.Fatalf("committed migrated run after rollback and restart: %v", err)
	}
	if len(st.Events) != 1 || !strings.Contains(string(st.Events[0]), "test/migrated") {
		t.Fatalf("events = %s, want the migrated event", st.Events)
	}
}

// both waiting cold deletes of a run go to the cold store after the Delete
// commits.  the run stays deleted after a restart.
func TestFixR11Data_SecondColdDeleteRunsAfterCommit(t *testing.T) {
	ctx := context.Background()
	seed := uint64(11400)
	m, id := setupSecondColdDelete(t, seed)

	m.commit.Store(false)
	requireOutcomeUnknown(t, "Delete", m.eng.Delete(ctx, id))
	m.commit.Store(true)
	if _, err := m.eng.Create(ctx, makeFenceTestCreateState(makeFenceTestRunID(seed+6), "r11-commit")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := m.eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	if n := waitingColdDeletes(m, id); n != 0 {
		t.Fatalf("waiting cold deletes after the commit = %d, want 0", n)
	}
	if _, err := m.eng.LoadState(ctx, id); err == nil {
		t.Fatalf("deleted run loads after the commit")
	}
	term, _, _, _ := m.eng.WALState()
	m.restart(t)
	m.eng.Unfence(term)
	if _, err := m.eng.LoadState(ctx, id); err == nil {
		t.Fatalf("deleted run loads after a restart")
	}
}

// the shard WAL has only a RecShardReset at LSN 0 and the cold store has a
// run from the old history.  the open deletes the cold data and reports
// NeedsCatchup.
func TestFixR11Data_WALResetToZeroWithColdNeedsCatchup(t *testing.T) {
	ctx := context.Background()
	seed := uint64(11500)
	m := newLeftoverTestEngine(t, seed)
	id := makeFenceTestRunID(seed + 1)
	if _, err := m.eng.Create(ctx, makeFenceTestCreateState(id, "r11-wal-reset")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := m.eng.FlushRun(id.RunID); err != nil {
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
	if _, err := m.eng.LoadState(ctx, id); err == nil {
		t.Fatalf("run from the old history is still loaded")
	}
}

// with commit tracking, RebuildFromWALAll replays a record above the commit
// point and keeps the old commit point.
func TestFixR11Data_RebuildAllKeepsCommitPoint(t *testing.T) {
	ctx := context.Background()
	seed := uint64(11600)
	m := newLeftoverTestEngine(t, seed)
	id := makeFenceTestRunID(seed + 1)
	if _, err := m.eng.Create(ctx, makeFenceTestCreateState(id, "r11-rebuild-all")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	m.commit.Store(false)
	_, err := m.eng.SaveStep(ctx, id, "s1", []byte(`"v1"`))
	requireOutcomeUnknown(t, "SaveStep", err)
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
func TestFixR11Data_FailedColdDeleteKeepsEarlierPin(t *testing.T) {
	seed := uint64(11700)
	m := newLeftoverTestEngine(t, seed)
	run := makeFenceTestRunID(seed + 1).RunID
	m.eng.recordUnpersistedColdDelete(run, 10, 1)
	m.eng.markQueuedColdDelete(run, 1)
	m.eng.recordUnpersistedColdDelete(run, 20, 2)
	m.eng.clearUnpersistedColdDelete(run, 2, 20)
	if got := m.eng.unpersistedColdDeleteLSN(run); got != 10 {
		t.Fatalf("pin after the failed cold delete = %d, want the earlier pin 10", got)
	}

	other := makeFenceTestRunID(seed + 2).RunID
	m.eng.recordUnpersistedColdDelete(other, 30, 1)
	m.eng.clearUnpersistedColdDelete(other, 1, 30)
	if got := m.eng.unpersistedColdDeleteLSN(other); got != 0 {
		t.Fatalf("pin of a failed cold delete with no earlier pin = %d, want 0", got)
	}
}

// RebuildFromWALAll keeps the commit point after a full WAL reclaim leaves no
// records to replay.
func TestFixR11Data_RebuildAllPreservesCommitAfterFullReclaim(t *testing.T) {
	ctx := context.Background()
	seed := uint64(11800)
	m := newLeftoverTestEngine(t, seed)
	id := makeFenceTestRunID(seed + 1)
	if _, err := m.eng.Create(ctx, makeFenceTestCreateState(id, "r11-reclaim-rebuild")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := m.eng.FlushRun(id.RunID); err != nil {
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
func TestFixR11Data_WALLostWithColdTombstoneOnlyNeedsCatchup(t *testing.T) {
	ctx := context.Background()
	seed := uint64(11900)
	m := newLeftoverTestEngine(t, seed)
	id := makeFenceTestRunID(seed + 1)
	if _, err := m.eng.Create(ctx, makeFenceTestCreateState(id, "r11-cold-tomb-only")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := m.eng.FlushRun(id.RunID); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}
	if err := m.eng.Delete(ctx, id); err != nil {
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
func TestFixR11Data_PartialTombstoneFlushKeepsNewerPin(t *testing.T) {
	seed := uint64(11950)
	m := newLeftoverTestEngine(t, seed)
	run := makeFenceTestRunID(seed + 1).RunID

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
func TestFixR11Data_ColdDeleteUnknownOutcomeAndDeleteRunErrorDoNotWedge(t *testing.T) {
	t.Run("Delete ErrMutationOutcomeUnknown defers until commit then ReclaimWAL advances", func(t *testing.T) {
		ctx := context.Background()
		seed := uint64(11960)
		m := newLeftoverTestEngine(t, seed)
		id := makeFenceTestRunID(seed + 1)
		if _, err := m.eng.Create(ctx, makeFenceTestCreateState(id, "r11-del-unknown")); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := m.eng.FlushRun(id.RunID); err != nil {
			t.Fatalf("FlushRun: %v", err)
		}

		// Install a replication hook that fails Delete with a non-context error
		// so finishWAL wraps it in ErrMutationOutcomeUnknown without committing.
		quorumErr := errors.New("quorum timeout")
		m.eng.SetReplicationHook(fenceTestRepHook(func(_ context.Context, rec wal.Record) error {
			if rec.Type == wal.RecDeleteRun {
				return quorumErr
			}
			m.eng.SetCommittedLSN(rec.LSN)
			return nil
		}))

		err := m.eng.Delete(ctx, id)
		if !errors.Is(err, ErrMutationOutcomeUnknown) || !errors.Is(err, quorumErr) {
			t.Fatalf("Delete err = %v, want ErrMutationOutcomeUnknown wrapping %v", err, quorumErr)
		}
		_, delLSN, _, _ := m.eng.WALState()

		// While delLSN is uncommitted, cold tombstone must not be queued yet, and
		// the WAL pin must stay in place.
		if n := m.eng.cold.PendingTombstones(); n != 0 {
			t.Fatalf("PendingTombstones while uncommitted = %d, want 0", n)
		}
		if got := m.eng.unpersistedColdDeleteLSN(id.RunID); got != delLSN {
			t.Fatalf("unpersistedColdDeleteLSN while uncommitted = %d, want %d", got, delLSN)
		}

		// Once committed, ReclaimWAL must queue and flush the cold tombstone,
		// clear coldTombPending, and advance CheckpointLSN past delLSN.
		m.eng.SetCommittedLSN(delLSN)
		if _, err := m.eng.ReclaimWAL(0); err != nil {
			t.Fatalf("ReclaimWAL after commit: %v", err)
		}
		if got := m.eng.unpersistedColdDeleteLSN(id.RunID); got != 0 {
			t.Fatalf("unpersistedColdDeleteLSN after commit+ReclaimWAL = %d, want 0", got)
		}
		if cp := m.eng.CheckpointLSN(); cp <= delLSN {
			t.Fatalf("CheckpointLSN = %d, want > delLSN %d (coldTombPending must not wedge)", cp, delLSN)
		}
		if m.eng.cold.MaxTombstoneGen(id.RunID) == 0 {
			t.Fatalf("expected cold tombstone to be recorded for deleted run")
		}
	})

	t.Run("Migrate ErrMutationOutcomeUnknown defers until commit then ReclaimWAL advances", func(t *testing.T) {
		ctx := context.Background()
		seed := uint64(11970)
		m := newLeftoverTestEngine(t, seed)
		id := makeFenceTestRunID(seed + 1)
		cs := makeFenceTestCreateState(id, "r11-mig-unknown")
		if _, err := m.eng.Create(ctx, cs); err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := m.eng.FlushRun(id.RunID); err != nil {
			t.Fatalf("FlushRun: %v", err)
		}

		quorumErr := errors.New("quorum timeout")
		m.eng.SetReplicationHook(fenceTestRepHook(func(_ context.Context, rec wal.Record) error {
			if rec.Type == wal.RecMigrateRun {
				return quorumErr
			}
			m.eng.SetCommittedLSN(rec.LSN)
			return nil
		}))

		err := m.eng.Migrate(ctx, statev2.MigrateState{
			Metadata: cs.Metadata,
			Events:   cs.Events,
		})
		if !errors.Is(err, ErrMutationOutcomeUnknown) || !errors.Is(err, quorumErr) {
			t.Fatalf("Migrate err = %v, want ErrMutationOutcomeUnknown wrapping %v", err, quorumErr)
		}
		_, migLSN, _, _ := m.eng.WALState()

		if n := m.eng.cold.PendingTombstones(); n != 0 {
			t.Fatalf("PendingTombstones while uncommitted = %d, want 0", n)
		}
		if got := m.eng.unpersistedColdDeleteLSN(id.RunID); got != migLSN {
			t.Fatalf("unpersistedColdDeleteLSN while uncommitted = %d, want %d", got, migLSN)
		}

		// Commit Migrate, flush the migrated hot run, and reclaim WAL: the old
		// cold copy's tombstone must be recorded and unpersistedColdDeletes cleared.
		m.eng.SetCommittedLSN(migLSN)
		if err := m.eng.FlushRun(id.RunID); err != nil {
			t.Fatalf("FlushRun migrated run: %v", err)
		}
		if _, err := m.eng.ReclaimWAL(0); err != nil {
			t.Fatalf("ReclaimWAL after commit: %v", err)
		}
		if got := m.eng.unpersistedColdDeleteLSN(id.RunID); got != 0 {
			t.Fatalf("unpersistedColdDeleteLSN after commit+ReclaimWAL = %d, want 0", got)
		}
		if cp := m.eng.CheckpointLSN(); cp <= migLSN {
			t.Fatalf("CheckpointLSN = %d, want > migLSN %d", cp, migLSN)
		}
		if m.eng.cold.MaxTombstoneGen(id.RunID) == 0 {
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
				m := newLeftoverTestEngine(t, seed)
				id := makeFenceTestRunID(seed + 1)
				cs := makeFenceTestCreateState(id, "r11-delrun-err-"+name)
				if _, err := m.eng.Create(ctx, cs); err != nil {
					t.Fatalf("Create: %v", err)
				}
				if err := m.eng.FlushRun(id.RunID); err != nil {
					t.Fatalf("FlushRun: %v", err)
				}
				sp, bi, _ := m.eng.index.tryRLockSprig(id.RunID)
				_, ent, found := sp.findLocked(bi, id.RunID)
				oldLoc := cold.ColdLoc(ent.ColdLoc)
				sp.mu.RUnlock()
				if !found || oldLoc.IsZero() {
					t.Fatalf("expected cold run, found=%v loc=%x", found, uint64(oldLoc))
				}

				// Halt the cold store via an injected sync error on
				// SealActiveColdBlock so DeleteRunWithLSN returns ErrColdHalted.
				m.coldFS.InjectSyncError(sim.ErrInjectedIO, 1)
				if err := m.eng.SealActiveColdBlock(); err == nil {
					t.Fatalf("expected SealActiveColdBlock to fail under InjectSyncError")
				}
				if !m.eng.cold.Halted() {
					t.Fatalf("expected cold store to be halted")
				}

				var opErr error
				if isMigrate {
					opErr = m.eng.Migrate(ctx, statev2.MigrateState{
						Metadata: cs.Metadata,
						Events:   cs.Events,
					})
				} else {
					opErr = m.eng.Delete(ctx, id)
				}
				if !errors.Is(opErr, cold.ErrColdHalted) {
					t.Fatalf("%s err = %v, want cold.ErrColdHalted", name, opErr)
				}
				_, opLSN, _, _ := m.eng.WALState()

				// The WAL pin and deferred cold delete must stay retained so
				// recovery/retry queues the tombstone instead of stranding
				// coldTombPending or dropping the tombstone.
				if got := m.eng.unpersistedColdDeleteLSN(id.RunID); got != opLSN {
					t.Fatalf("unpersistedColdDeleteLSN = %d, want %d", got, opLSN)
				}
				if !m.eng.coldDeleteAwaitingCommitFor(id.RunID, oldLoc) {
					t.Fatalf("expected failed DeleteRunWithLSN to retain entry in coldDeletesAwaitingCommit")
				}

				// Swap in a freshly reopened healthy cold store on the same
				// coldFS to simulate recovery of the transient error and verify
				// ReclaimWAL retries queueCommittedColdDeletesLocked cleanly.
				oldCold := m.eng.cold
				_ = oldCold.Close()
				reopenedCold, err := cold.Open(m.coldFS,
					cold.WithSyncIO(true),
					cold.WithDurableLSN(m.eng.coldTombstoneDurableLSN),
				)
				if err != nil {
					t.Fatalf("reopen cold store: %v", err)
				}
				m.eng.cold = reopenedCold

				if isMigrate {
					if err := m.eng.FlushRun(id.RunID); err != nil {
						t.Fatalf("FlushRun after cold recovery: %v", err)
					}
				}
				if _, err := m.eng.ReclaimWAL(0); err != nil {
					t.Fatalf("ReclaimWAL after cold recovery: %v", err)
				}
				if got := m.eng.unpersistedColdDeleteLSN(id.RunID); got != 0 {
					t.Fatalf("unpersistedColdDeleteLSN after recovery+ReclaimWAL = %d, want 0", got)
				}
				if cp := m.eng.CheckpointLSN(); cp <= opLSN {
					t.Fatalf("CheckpointLSN = %d, want > opLSN %d", cp, opLSN)
				}
				if m.eng.cold.MaxTombstoneGen(id.RunID) == 0 {
					t.Fatalf("expected cold tombstone after retry")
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
func TestFixR11Data_FlushDirtyForSnapshotQueuesDeferredColdDeleteAfterWait(t *testing.T) {
	ctx := context.Background()
	seed := uint64(12000)
	m := newLeftoverTestEngine(t, seed)
	id := makeFenceTestRunID(seed + 1)
	if _, err := m.eng.Create(ctx, makeFenceTestCreateState(id, "r11-snap-deferred-del")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := m.eng.FlushRun(id.RunID); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}

	delStaged := make(chan uint64, 1)
	delResume := make(chan struct{})
	m.eng.SetReplicationHook(localSyncRepHookFunc(func(_ context.Context, rec wal.Record, waitLocal func() error) error {
		if rec.Type == wal.RecDeleteRun {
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
		delDone <- m.eng.Delete(ctx, id)
	}()
	delLSN := <-delStaged

	// Commit delLSN while Delete is still paused in finishWAL, then start
	// FlushDirtyForSnapshot(delLSN). It passes its first
	// queueCommittedColdDeletesLocked (empty) and blocks waiting on
	// inFlightColdDeletes == 1.
	m.eng.SetCommittedLSN(delLSN)
	snapDone := make(chan error, 1)
	go func() {
		snapDone <- m.eng.FlushDirtyForSnapshot(ctx, delLSN, 0)
	}()

	// Verify FlushDirtyForSnapshot blocks inside the inFlightColdDeletes wait
	// loop (past its first queueCommittedColdDeletesLocked call).
	select {
	case err := <-snapDone:
		close(delResume)
		t.Fatalf("FlushDirtyForSnapshot returned before in-flight Delete finished: %v (delErr=%v)", err, <-delDone)
	case <-time.After(20 * time.Millisecond):
	}

	// Let Delete defer its cold delete and decrement inFlightColdDeletes -> 0,
	// waking FlushDirtyForSnapshot.
	close(delResume)
	if err := <-delDone; !errors.Is(err, ErrMutationOutcomeUnknown) {
		t.Fatalf("Delete err = %v, want ErrMutationOutcomeUnknown", err)
	}
	if err := <-snapDone; err != nil {
		t.Fatalf("FlushDirtyForSnapshot(%d): %v", delLSN, err)
	}

	// The deferred cold delete MUST have been queued and flushed into the
	// snapshot before FlushDirtyForSnapshot returned.
	if got := m.eng.unpersistedColdDeleteLSN(id.RunID); got != 0 {
		t.Fatalf("unpersistedColdDeleteLSN after FlushDirtyForSnapshot = %d, want 0", got)
	}
	if m.eng.cold.MaxTombstoneGen(id.RunID) == 0 {
		t.Fatalf("expected cold tombstone to be durably flushed by FlushDirtyForSnapshot")
	}
}

// deleteInternal must record unpersistedColdDelete before releasing sp.mu so
// that a concurrent Create reusing the tombstone slot (wiping syncMeta) while
// Delete is still waiting for WAL durability cannot let DefragStep drop the
// old cold record before the Delete WAL record is durable.
func TestFixR11Data_DeleteRecordsUnpersistedPinBeforeReleasingSprig(t *testing.T) {
	ctx := context.Background()
	seed := uint64(12020)
	m := newLeftoverTestEngine(t, seed)

	idTarget := makeFenceTestRunID(seed + 1)
	if _, err := m.eng.Create(ctx, makeFenceTestCreateState(idTarget, "r11-del-pin-target")); err != nil {
		t.Fatalf("Create(target): %v", err)
	}
	if err := m.eng.FlushRun(idTarget.RunID); err != nil {
		t.Fatalf("FlushRun(target): %v", err)
	}

	// Add and delete several filler runs in the same cold block so that once
	// sealed, the block is heavily dead and immediately eligible for DefragStep.
	for i := 0; i < 8; i++ {
		fid := makeFenceTestRunID(seed + 10 + uint64(i))
		if _, err := m.eng.Create(ctx, makeFenceTestCreateState(fid, fmt.Sprintf("r11-del-pin-fill-%d", i))); err != nil {
			t.Fatalf("Create(fill %d): %v", i, err)
		}
		if _, err := m.eng.SaveStep(ctx, fid, "pad", []byte(`"`+strings.Repeat("a", 8192)+`"`)); err != nil {
			t.Fatalf("SaveStep(fill %d): %v", i, err)
		}
		if err := m.eng.FlushRun(fid.RunID); err != nil {
			t.Fatalf("FlushRun(fill %d): %v", i, err)
		}
		if err := m.eng.Delete(ctx, fid); err != nil {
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
	sp, bi, _ := m.eng.index.tryRLockSprig(idTarget.RunID)
	_, ent, found := sp.findLocked(bi, idTarget.RunID)
	origLoc := cold.ColdLoc(ent.ColdLoc)
	sp.mu.RUnlock()
	if !found || origLoc.IsZero() {
		t.Fatalf("target run not in cold: found=%v loc=%x", found, uint64(origLoc))
	}

	// Pause Delete(idTarget) inside finishWAL BEFORE waitLocal() so its WAL
	// record is NOT durable yet (delLSN > shardDurableLSN()).
	delStaged := make(chan uint64, 1)
	delResume := make(chan struct{})
	var holdTargetDel atomic.Bool
	holdTargetDel.Store(true)
	m.eng.SetReplicationHook(localSyncRepHookFunc(func(_ context.Context, rec wal.Record, waitLocal func() error) error {
		if rec.Type == wal.RecDeleteRun && holdTargetDel.CompareAndSwap(true, false) {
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
		delDone <- m.eng.Delete(ctx, idTarget)
	}()
	delLSN := <-delStaged

	// Commit delLSN (while Delete is still paused BEFORE local WAL sync so
	// delLSN > shardDurableLSN()) and Create the same RunID with a new
	// idempotency key so Create reuses the tombstone slot and wipes syncMeta
	// (removing coldTombPending and DeleteLSN from the sprig).
	m.eng.SetCommittedLSN(delLSN)
	m.eng.SetReplicationHook(localSyncRepHookFunc(func(_ context.Context, _ wal.Record, _ func() error) error {
		// Return without calling waitLocal so local WAL durability stays < delLSN.
		return errors.New("skip local sync")
	}))
	_, _ = m.eng.Create(ctx, makeFenceTestCreateState(idTarget, "r11-del-pin-recreate"))

	// Verify Create reused the slot (run is now TierHot with ColdLoc==0, so
	// syncMeta no longer carries coldTombPending or DeleteLSN).
	sp, bi, _ = m.eng.index.tryRLockSprig(idTarget.RunID)
	_, curEnt, curFound := sp.findLocked(bi, idTarget.RunID)
	sp.mu.RUnlock()
	if !curFound || curEnt.TierState != TierHot || curEnt.ColdLoc != 0 {
		close(delResume)
		t.Fatalf("expected Create to reuse tombstone slot as TierHot without ColdLoc, got found=%v tier=%v loc=%x (delErr=%v)", curFound, curEnt.TierState, curEnt.ColdLoc, <-delDone)
	}

	// Even though Create wiped syncMeta on the tombstone slot, the unpersisted
	// cold delete pin recorded under sp.mu MUST still protect delLSN!
	if got := m.eng.unpersistedColdDeleteLSN(idTarget.RunID); got != delLSN {
		close(delResume)
		t.Fatalf("unpersistedColdDeleteLSN after Delete+Create reuse = %d, want %d (delErr=%v)", got, delLSN, <-delDone)
	}

	// Run DefragStep while delLSN is still undurable: DefragStep MUST treat the
	// old cold record as live (either relocating it or aborting with
	// ErrDefragAborted because Create replaced ColdLoc with 0) rather than
	// dropping and recycling the cold block.
	res, err := m.eng.DefragStep()
	if err != nil && !errors.Is(err, cold.ErrDefragAborted) {
		close(delResume)
		t.Fatalf("DefragStep: %v (delErr=%v)", err, <-delDone)
	}
	if !m.eng.cold.HasOnDiskBlocks(idTarget.RunID) {
		close(delResume)
		t.Fatalf("DefragStep dropped idTarget's old cold record before Delete WAL record became durable (res=%+v, err=%v, delErr=%v)", res, err, <-delDone)
	}

	// Unblock Delete and verify cleanup finishes cleanly.
	close(delResume)
	if err := <-delDone; err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := m.eng.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	if got := m.eng.unpersistedColdDeleteLSN(idTarget.RunID); got != 0 {
		t.Fatalf("unpersistedColdDeleteLSN after Delete+FlushTombstones = %d, want 0", got)
	}
}
