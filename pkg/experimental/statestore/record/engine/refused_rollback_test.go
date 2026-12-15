package engine

import (
	"context"
	"errors"
	"testing"
)

// a refused bounded rebuild whose WAL ends at or below the rollback LSN
// latches needs-catchup in memory and in the install marker file.  a restart
// then still needs catchup, so it cannot load cold or aux data that the WAL
// no longer has.
func TestRefusedRollbackLatchesNeedsCatchupDurably(t *testing.T) {
	ctx := context.Background()
	m := newMarkerTestEngine(t, 9700)
	id := makeFenceTestRunID(9701)
	if _, err := m.eng.CreateRecord(ctx, makeFenceTestCreateState(id, "rollback-latch")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := m.eng.FlushRun(id); err != nil {
		t.Fatalf("FlushRun: %v", err)
	}
	maxLSN := m.eng.shardDurableLSN()
	if maxLSN == 0 {
		t.Fatalf("the WAL has no durable record")
	}

	// Refuse a bounded rebuild below coldMaxFlushedLSN: Runtime.RebuildFromWAL
	// must write install.inprogress, latch NeedsCatchup + Fenced, and return ErrNeedCatchup.
	err := m.eng.RebuildFromWAL(maxLSN - 1)

	if !errors.Is(err, ErrNeedCatchup) {
		t.Fatalf("refuseRollbackLocked = %v, want ErrNeedCatchup", err)
	}
	if !m.eng.NeedsCatchup() {
		t.Fatalf("needs-catchup is not latched in memory after a refused rollback")
	}
	m.eng.Unfence(2)
	if !m.eng.IsFenced() {
		t.Fatal("refused rollback allowed Unfence before snapshot reset")
	}
	if ok, mErr := m.eng.hasInstallMarker(); mErr != nil || !ok {
		t.Fatalf("install marker after a refused rollback: present=%v err=%v", ok, mErr)
	}

	m.restart(t)
	if !m.eng.NeedsCatchup() {
		t.Fatalf("needs-catchup is lost after a restart that follows a refused rollback")
	}
}
