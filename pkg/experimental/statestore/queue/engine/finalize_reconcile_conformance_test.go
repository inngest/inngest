package engine

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const finReconcileConformCfg = "QueueSemantics_FinalizeReconcileConformance.cfg"

// finReconcileHiddenSteps is the largest number of unlogged FinSpec steps
// before one observation.  ReconcileRunTrackerTick runs the three sections of
// reconcileDropMissing and the WAL append before the apply, and the trace
// names only the apply.
const finReconcileHiddenSteps = 4

// TestQueueFinalizeReconcileConformance checks a real OpReconcileRun record and
// OpTrackerDigest records against the reconcile actions in QueueSemantics.tla.
// the trace puts back a scavenged job in the tracker, which is the state that
// BugFinalizeRemovalSkipsTracker leaves.  the reconcile pass must remove it
// with TrkDropCheck, TrkDropColdCheck, TrkDropConfirm, TrkReconcileStage and
// TrkReconcileApply.  a digest record changes no FinSpec state.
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
	h.observe("TrkReconcileApply", nil)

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
	requireFinReconcileConform(t, everystateBin, h.trace)
}

// requireFinReconcileConform adds the reconcile pass variables to each
// observation and runs everystate conform.  ReconcileRunTrackerTick returns
// after its record applies, so every observation sees no pass, no record in
// progress, no cold cache and no spill.  the cfg has
// DropMissingChecksCountLSN FALSE, so no count LSN is above a record's seen.
func requireFinReconcileConform(t *testing.T, everystateBin string, trace []finObs) {
	t.Helper()
	jobs := []string{"a1", "a2", "a3", "s1", "f1", "b1", "b2", "f2"}
	noneAbove := map[string]any{}
	for _, j := range jobs {
		noneAbove[j] = false
	}
	out := make([]finObs, len(trace))
	for i, o := range trace {
		st := map[string]any{}
		for k, v := range o.State {
			st[k] = v
		}
		st["rc"] = map[string]any{
			"pc":   "idle",
			"kind": "none",
			"run":  "none",
			"job":  "none",
			"strp": 0,
		}
		st["rrec"] = map[string]any{
			"kind": "none",
			"run":  "none",
			"job":  "none",
			"ph":   "none",
			"mem":  false,
			"gate": false,
		}
		st["ccache"] = map[string]any{
			"st":  "none",
			"hit": []string{},
		}
		st["sp"] = map[string]any{
			"job": "none",
			"st":  "none",
		}
		st["touched"] = noneAbove
		st["ftouched"] = noneAbove
		st["addBad"] = false
		st["dropBad"] = false
		st["addTook"] = false
		out[i] = finObs{
			Action: o.Action,
			Params: o.Params,
			State:  st,
		}
	}
	tracePath := writeQueueTrace(t, t.Name(), out)
	res, err := runQueueConform(t, everystateBin, "QueueSemantics.tla", finReconcileConformCfg, tracePath, finReconcileHiddenSteps)
	if err != nil {
		traceBytes, _ := os.ReadFile(tracePath)
		t.Fatalf("everystate conform (%s) failed (%v):\n%s\ntrace (%s):\n%s",
			t.Name(), err, res, tracePath, string(traceBytes))
	}
	t.Logf("%s (%d observations): %s", t.Name(), len(out), strings.TrimSpace(res))
}
