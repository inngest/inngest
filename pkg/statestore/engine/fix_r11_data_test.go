package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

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
