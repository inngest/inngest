package engine

import (
	"context"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// injectFalseCount stages the AddMissing record that the AddMissing race
// stages.  it counts key under runID on every replica with no job in the
// table.
func injectFalseCount(t *testing.T, h *reconcileHarness, sc queue.ScopePath, ptr queue.PointerKey, runID [16]byte, key queue.ItemKey) {
	t.Helper()
	if err := h.leader.stageReconcileRecord(context.Background(), Mutation{
		Op:            OpReconcileRun,
		ReconcileKind: ReconcileKindAddMissing,
		GroupID:       runID,
		Pointer:       queue.FinalizePointer(sc),
		NowMS:         h.clk.NowMS(),
		Payload: encodeReconcileAdds([]reconcileAdd{{
			Key:     key,
			PtrHash: ptr.PointerHash(),
		}}),
	}); err != nil {
		t.Fatalf("stage false count: %v", err)
	}
	h.replicate()
	for name, r := range h.replicas() {
		r.cmu.Lock()
		counted := r.runs.countedUnder(runID, key)
		live := r.jobInMemoryLive(key)
		r.cmu.Unlock()
		if !counted || live {
			t.Fatalf("%s: false count counted=%v live=%v, want counted and gone", name, counted, live)
		}
	}
}

// spillAndEvictRuns moves the jobs of ptrs to cold storage and then moves
// every run with no job in memory to the cold index, on the leader and on the
// follower.  it returns the number of evicted runs on each replica.
func spillAndEvictRuns(t *testing.T, h *reconcileHarness, ptrs ...queue.PointerKey) map[string]int64 {
	t.Helper()
	out := make(map[string]int64, 2)
	for name, r := range h.replicas() {
		lsn := r.AppliedLSN()
		r.SetPersistedCommitLSN(lsn)
		for _, p := range ptrs {
			if err := r.spillPointerUpTo(p, 1, lsn); err != nil {
				t.Fatalf("%s spillPointerUpTo: %v", name, err)
			}
		}
		if err := r.spillFutureUpTo(lsn); err != nil {
			t.Fatalf("%s spillFutureUpTo: %v", name, err)
		}
		r.coldGateMu.Lock()
		_, err := r.evictEligibleColdRunsUnderColdGateLocked(0)
		r.coldGateMu.Unlock()
		if err != nil {
			t.Fatalf("%s evictEligibleColdRunsUnderColdGateLocked: %v", name, err)
		}
		out[name] = r.evictedRunCount.Load()
	}
	return out
}

// a false count in a run that is in the cold index is found by the pass over
// evicted runs.  one DropMissing record repairs it on the leader and on the
// follower.  the run then finalizes after its one real job is acked.
func TestReconcileColdRun_FalseCountRepairedAndFinalizes(t *testing.T) {
	h := newReconcileHarness(t)
	sc := makeFullScope(61, 1, 1, 961)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(h.clk.NowMS(), 61)
	coldPtr := makeRunTestPtr(sc, 2)
	start, startTok := h.startRun(ptr, runID, "cold-fc-start")
	// the hot window of coldPtr keeps one job.  the filler job of another
	// group is due first, so it stays in memory and job a moves to cold
	// storage.
	filler := h.enqueueStep(coldPtr, makeGroupIDWithTS(h.clk.NowMS(), 62), "cold-fc-filler", h.clk.NowMS()+10)
	a := h.enqueueStep(coldPtr, runID, "cold-fc-a", h.clk.NowMS()+20)
	h.ack(start, startTok)
	b := queue.HashItemID([]byte("cold-fc-b"))
	injectFalseCount(t, h, sc, coldPtr, runID, b)

	if got := spillAndEvictRuns(t, h, coldPtr); got["leader"] != 1 || got["follower"] != 1 {
		t.Fatalf("evicted runs %v, want 1 on each replica", got)
	}
	for name, r := range h.replicas() {
		if r.runs.isTracked(runID) {
			t.Fatalf("%s: the run is still in memory after eviction", name)
		}
		if ins := r.InspectRun(sc.L4, runID); !ins.Tracked || ins.NormalJobs != 2 || ins.Finalizing {
			t.Fatalf("%s: evicted run %+v, want 2 counted jobs", name, ins)
		}
	}
	if h.trackerClean() {
		t.Fatal("the false count must fail CheckRunTrackerAgainstTable before the repair")
	}

	passes := 0
	drops := 0
	for passes < 5 && !h.trackerClean() {
		stats := h.reconcile()
		passes++
		drops += stats.Staged[ReconcileKindDropMissing]
	}
	if passes != 1 || drops != 1 {
		t.Fatalf("repair took %d passes and %d DropMissing records, want 1 and 1", passes, drops)
	}
	h.assertConverged()
	for name, r := range h.replicas() {
		r.cmu.Lock()
		countedA, countedB := r.runs.countedUnder(runID, a), r.runs.countedUnder(runID, b)
		r.cmu.Unlock()
		ins := r.InspectRun(sc.L4, runID)
		if !ins.Tracked || ins.NormalJobs != 1 || ins.Finalizing || !countedA || countedB {
			t.Fatalf("%s after repair: %+v countedA=%v countedB=%v, want job a only", name, ins, countedA, countedB)
		}
	}

	h.clk.Advance(time.Second)
	toks := h.claimAll(coldPtr, 2)
	if _, ok := toks[a]; !ok {
		t.Fatalf("claimed %v, want job a", toks)
	}
	h.ack(filler, toks[filler])
	h.ack(a, toks[a])
	for name, r := range h.replicas() {
		v, ok, fLive := runState(r, runID)
		if !ok || v.NormalJobs != 0 || !v.Finalizing || !fLive {
			t.Fatalf("%s after the ack of a: %+v tracked=%v fLive=%v, want Finalizing with F", name, v, ok, fLive)
		}
	}
	h.assertConverged()
	fTok := h.claimFinalize(sc, runID)
	h.ack(queue.FinalizeItemKey(runID), fTok)
	for name, r := range h.replicas() {
		if ins := r.InspectRun(sc.L4, runID); ins.Tracked {
			t.Fatalf("%s: the run must end after the F ack, got %+v", name, ins)
		}
	}
	h.assertConverged()
}
