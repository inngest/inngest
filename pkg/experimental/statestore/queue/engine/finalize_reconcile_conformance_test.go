package engine

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const finReconcileConformCfg = "QueueSemantics_FinalizeReconcileConformance.cfg"

// TestQueueFinalizeReconcileConformance checks a real OpReconcileRun record and
// OpTrackerDigest records against TrkReconcile in QueueSemantics.tla.  the
// trace puts back a scavenged job in the tracker, which is the state that
// BugFinalizeRemovalSkipsTracker leaves, and the reconcile pass must remove it
// the way TrkReconcile does.  a digest record changes no FinSpec state.
func TestQueueFinalizeReconcileConformance(t *testing.T) {
	everystateBin := lookupQueueEverystateBinary(t)
	ctx := context.Background()

	h := newFinHarness(t, 9121, finReconcileConformCfg)
	defer h.close()
	h.observe("", nil)
	h.startFOE(ctx)
	h.enqueue(ctx, "a2", false, [16]byte{})

	for i := 1; ; i++ {
		h.clk.Advance(time.Duration(qsLeaseTTLMS+1) * time.Millisecond)
		resp, err := h.tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 8})
		if err != nil {
			t.Fatalf("Scavenge: %v", err)
		}
		if resp.ScavengeDropped > 0 {
			break
		}
		if i > ScavengeDropLimit {
			t.Fatalf("a1 was not dropped after %d scavenges", i)
		}
		h.observe("TrkScavengeRequeue", map[string]any{"j": "a1"})
		h.claim(ctx, "a1", false)
	}
	if !h.tbl.AddPhantomRunTrackerJobForTest(h.runIDs["r1"], h.slots["a1"].key, h.ptrs["p1"].PointerHash()) {
		t.Fatalf("a1 must be counted again under r1 after its scavenge drop")
	}
	h.trackerLags = true
	h.observe("TrkScavengeDrop", map[string]any{"j": "a1"})
	if err := h.tbl.CheckRunTrackerAgainstTable(ctx); err == nil {
		t.Fatalf("the tracker counts a1, which is gone from the table, so the table check must fail")
	}

	stats, err := h.tbl.ReconcileRunTrackerTick(ctx, h.clk.NowMS())
	if err != nil {
		t.Fatalf("ReconcileRunTrackerTick: %v", err)
	}
	if stats.Staged[ReconcileKindDropMissing] != 1 || stats.TotalStaged() != 1 {
		t.Fatalf("the reconcile pass must stage one drop record, got %+v", stats.Staged)
	}
	if err := h.tbl.CheckRunTrackerAgainstTable(ctx); err != nil {
		t.Fatalf("CheckRunTrackerAgainstTable after the reconcile record: %v", err)
	}
	h.trackerLags = false
	h.observe("TrkReconcile", map[string]any{"r": "r1"})

	// the tick staged the first digest record.  the second one carries the
	// digest at the first record's LSN, so this replica checks it.
	if err := h.tbl.StageTrackerDigest(ctx); err != nil {
		t.Fatalf("StageTrackerDigest: %v", err)
	}
	if st := h.tbl.RunTrackerStats(); st.DigestChecks != 1 || st.DigestMismatches != 0 {
		t.Fatalf("digest checks=%d mismatches=%d, want 1 and 0", st.DigestChecks, st.DigestMismatches)
	}
	h.observe("", nil)

	h.claim(ctx, "a2", false)
	h.ack(ctx, "a2")
	h.finLifecycle(ctx, "r1")
	if ins := h.tbl.InspectRun(h.ptrs["p1"].Scope.L4, h.runIDs["r1"]); ins.Tracked {
		t.Fatalf("r1 must be untracked after F's ack, got %+v", ins)
	}
	h.requireConform(everystateBin)
}
