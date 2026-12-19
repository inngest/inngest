package engine

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// runReconcilePassNoStage runs one reconcile pass on the leader in a
// goroutine.  it fails the test when the pass stages a record, because with
// AutoCommit off the pass waits for that record.  before it commits that
// record it calls release, if set, so that apply can run.
func runReconcilePassNoStage(t *testing.T, h *reconcileHarness, release func()) ReconcileStats {
	t.Helper()
	before := h.log.LastLSN()
	type passResult struct {
		stats ReconcileStats
		err   error
	}
	done := make(chan passResult, 1)
	go func() {
		stats, err := h.leader.ReconcileRunTracker(context.Background(), ReconcileOptions{
			StripesPerPass: queue.StripeCount,
		})
		done <- passResult{
			stats: stats,
			err:   err,
		}
	}()
	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("ReconcileRunTracker: %v", res.err)
		}
		if h.log.LastLSN() != before {
			t.Fatalf("pass staged records %+v", res.stats.Staged)
		}
		return res.stats
	case <-time.After(10 * time.Second):
		if release != nil {
			release()
		}
		h.log.CommitUpTo(h.log.LastLSN(), true)
		t.Fatalf("pass staged a record, last lsn %d, was %d", h.log.LastLSN(), before)
	}
	return ReconcileStats{}
}

// the committed ack of b waits in the overlay while a real reconcile pass
// checks b.  between the last check and staging, a drain of the ack starts.
// cmu stays locked in that window, so the drain cannot take the ack out of the
// overlay.  the overlay scan finds the ack and the pass does not count b.
func TestReconcile_AddMissingRaceWithDrainedAck(t *testing.T) {
	ctx := context.Background()
	h := newReconcileHarness(t)
	sc := makeFullScope(47, 1, 1, 947)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(h.clk.NowMS(), 17)
	start, startTok := h.startRun(ptr, runID, "race-start")
	a := h.enqueueStep(ptr, runID, "race-a", h.clk.NowMS())
	b := h.enqueueStep(ptr, runID, "race-b", h.clk.NowMS())
	h.ack(start, startTok)
	toks := h.claimAll(ptr, 2)
	h.both(func(tbl *Table) { dropTrackerJob(t, tbl, b) })

	tbl := h.leader
	ackRec, err := tbl.prepareOverlayRec([]Mutation{{
		Op:               OpAckLease,
		ItemIDHash:       b,
		LeaseToken:       toks[b],
		NowMS:            h.clk.NowMS(),
		IdempotencyTTLMS: 60_000,
	}}, false)
	if err != nil {
		t.Fatalf("prepareOverlayRec(ack): %v", err)
	}
	setLeaderAutoCommit(h, false)
	ackStaged, err := tbl.stagePreparedBypassLocked(ackRec)
	if err != nil {
		t.Fatalf("stage ack: %v", err)
	}
	if err := tbl.log.Finish(ctx, ackStaged); err != nil {
		t.Fatalf("Finish ack: %v", err)
	}
	setLeaderAutoCommit(h, true)

	drained := make(chan struct{})
	hookRan := false
	hook := func() {
		if hookRan {
			return
		}
		hookRan = true
		go func() {
			defer close(drained)
			tbl.AdvanceCommit(ackStaged.LSN)
		}()
		// a drain that can take the ack out of the overlay does it in this
		// time.
		deadline := time.Now().Add(300 * time.Millisecond)
		for time.Now().Before(deadline) {
			tbl.omu.Lock()
			empty := tbl.overlayHead == nil
			tbl.omu.Unlock()
			if empty {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}
	tbl.addMissingBeforeStageHook.Store(&hook)
	stats := h.reconcile()
	tbl.addMissingBeforeStageHook.Store(nil)
	if !hookRan {
		t.Fatal("the pass did not reach the AddMissing stage of b")
	}
	<-drained
	if stats.Staged[ReconcileKindAddMissing] != 0 {
		t.Fatalf("pass staged AddMissing for b with its ack in the overlay: %+v", stats.Staged)
	}
	h.log.CommitUpTo(ackStaged.LSN, true)
	h.replicate()
	for name, r := range h.replicas() {
		r.cmu.Lock()
		live, counted := r.jobInMemoryLive(b), r.runTrackerCountsItem(b)
		r.cmu.Unlock()
		if live || counted {
			t.Fatalf("%s: b live=%v counted=%v after its ack, want neither", name, live, counted)
		}
	}
	h.assertConverged()
	h.ack(a, toks[a])
	fTok := h.claimFinalize(sc, runID)
	h.ack(queue.FinalizeItemKey(runID), fTok)
	h.assertConverged()
}

// a drain that took records out of the overlay and unlocked cmu before it
// applied them hides those records from the overlay scan.  the pass stages no
// AddMissing record while such a drain is in progress, and counts the job in
// the next pass.
func TestReconcile_AddMissingSkipsWhileDrainInProgress(t *testing.T) {
	h := newReconcileHarness(t)
	sc := makeFullScope(48, 1, 1, 948)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(h.clk.NowMS(), 18)
	start, startTok := h.startRun(ptr, runID, "drain-start")
	h.enqueueStep(ptr, runID, "drain-a", h.clk.NowMS())
	b := h.enqueueStep(ptr, runID, "drain-b", h.clk.NowMS())
	h.ack(start, startTok)
	h.both(func(tbl *Table) { dropTrackerJob(t, tbl, b) })

	tbl := h.leader
	tbl.cmu.Lock()
	tbl.applyDraining = true
	tbl.cmu.Unlock()
	endDrain := func() {
		tbl.cmu.Lock()
		tbl.applyDraining = false
		tbl.applyCond.Broadcast()
		tbl.cmu.Unlock()
	}
	// Close waits for the drain to end.  this cleanup runs before the
	// harness cleanup that closes the table.
	t.Cleanup(endDrain)
	setLeaderAutoCommit(h, false)
	stats := runReconcilePassNoStage(t, h, endDrain)
	setLeaderAutoCommit(h, true)
	endDrain()
	if stats.Staged[ReconcileKindAddMissing] != 0 || tbl.runTrackerCountsItem(b) {
		t.Fatalf("pass staged AddMissing during a drain: %+v", stats.Staged)
	}

	stats = h.reconcile()
	if stats.Staged[ReconcileKindAddMissing] != 1 {
		t.Fatalf("pass after the drain staged %+v, want one AddMissing", stats.Staged)
	}
	h.assertConverged()
}
