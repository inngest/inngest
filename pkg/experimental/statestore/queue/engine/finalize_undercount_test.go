package engine

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

// dropTrackerJob removes key from the run tracker and leaves the job in the
// table, which is the state a missed enqueue leaves.  the caller locks cmu.
func dropTrackerJob(t *testing.T, tbl *Table, key queue.ItemKey) {
	t.Helper()
	tbl.runs.mu.Lock()
	defer tbl.runs.mu.Unlock()
	iIdx, ok := tbl.runs.itemToIdx[key]
	if !ok {
		t.Fatalf("job %x is not counted", key)
	}
	tbl.runs.unlinkItemFromBothLocked(iIdx, true)
}

func (h *reconcileHarness) enqueueStep(ptr queue.PointerKey, runID [16]byte, id string, atMS int64) queue.ItemKey {
	h.t.Helper()
	resp, err := h.leader.Enqueue(context.Background(), queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte(id),
		GroupID: runID,
		AtMS:    atMS,
		Payload: []byte("step"),
	})
	if err != nil {
		h.t.Fatalf("Enqueue %s: %v", id, err)
	}
	h.replicate()
	return resp.ItemIDHash
}

// claimAll leases every due job of ptr and returns the lease token of each.
func (h *reconcileHarness) claimAll(ptr queue.PointerKey, want int) map[queue.ItemKey]uint64 {
	h.t.Helper()
	cl, err := h.leader.ClaimBatch(context.Background(), queue.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   want,
		LeaseTTLMS: 10_000,
		ClientID:   "w1",
	})
	if err != nil || len(cl.Items) != want {
		h.t.Fatalf("ClaimBatch: items=%+v err=%v, want %d", cl.Items, err, want)
	}
	h.replicate()
	out := make(map[queue.ItemKey]uint64, len(cl.Items))
	for _, it := range cl.Items {
		out[it.ItemIDHash] = it.LeaseToken
	}
	return out
}

func assertUndercount(t *testing.T, tbl *Table, l4, runID [16]byte) {
	t.Helper()
	resp, err := tbl.InspectTrackedRun(l4, runID)
	if !errors.Is(err, ErrRunTrackerUndercount) {
		t.Fatalf("InspectTrackedRun = %+v, %v, want ErrRunTrackerUndercount", resp, err)
	}
}

func assertInspect(t *testing.T, tbl *Table, l4, runID [16]byte, wantJobs uint32, wantFinalizing bool) {
	t.Helper()
	resp, err := tbl.InspectTrackedRun(l4, runID)
	if err != nil || resp.NormalJobs != wantJobs || resp.Finalizing != wantFinalizing {
		t.Fatalf("InspectTrackedRun = %+v, %v, want %d jobs finalizing=%v", resp, err, wantJobs, wantFinalizing)
	}
}

// a run with two live jobs where the tracker counts one is found by
// InspectTrackedRun, repaired on both replicas, and acking the counted job
// does not finalize the run.
func TestReconcile_AddMissingUncountedJob(t *testing.T) {
	h := newReconcileHarness(t)
	sc := makeFullScope(41, 1, 1, 941)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(h.clk.NowMS(), 11)
	start, startTok := h.startRun(ptr, runID, "under-start")
	a := h.enqueueStep(ptr, runID, "under-a", h.clk.NowMS())
	b := h.enqueueStep(ptr, runID, "under-b", h.clk.NowMS())
	h.ack(start, startTok)
	h.both(func(tbl *Table) { dropTrackerJob(t, tbl, b) })
	assertInvariantFails(t, h.leader)

	assertUndercount(t, h.leader, sc.L4, runID)
	if got := h.leader.RunTrackerStats().Undercounts; got != 1 {
		t.Fatalf("undercounts = %d, want 1", got)
	}

	stats := h.reconcile()
	if stats.Staged[ReconcileKindAddMissing] != 1 || stats.TotalStaged() != 1 {
		t.Fatalf("staged = %+v, want one add_missing", stats.Staged)
	}
	for _, tbl := range []*Table{h.leader, h.fol.Table()} {
		if got := tbl.RunTrackerStats().Repairs[ReconcileKindAddMissing]; got != 1 {
			t.Fatalf("add_missing repairs = %d, want 1", got)
		}
		assertInspect(t, tbl, sc.L4, runID, 2, false)
	}
	h.assertConverged()
	if stats := h.reconcile(); stats.TotalStaged() != 0 {
		t.Fatalf("second pass staged %+v", stats.Staged)
	}

	toks := h.claimAll(ptr, 2)
	h.ack(a, toks[a])
	for _, tbl := range []*Table{h.leader, h.fol.Table()} {
		assertInspect(t, tbl, sc.L4, runID, 1, false)
		if got := finalizeJobCount(t, tbl, runID); got != 0 {
			t.Fatalf("finalize jobs = %d, want 0 while job b runs", got)
		}
	}
	h.assertConverged()

	h.ack(b, toks[b])
	if got := finalizeJobCount(t, h.leader, runID); got != 1 {
		t.Fatalf("finalize jobs = %d, want 1", got)
	}
	h.assertConverged()
}

// a repair that lands while the run is Finalizing with a live F makes the F
// ack re-arm the run, so the run gets a new F after its last job.
func TestReconcile_AddMissingWhileFinalizing(t *testing.T) {
	h := newReconcileHarness(t)
	sc := makeFullScope(42, 1, 1, 942)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(h.clk.NowMS(), 12)
	start, startTok := h.startRun(ptr, runID, "fin-start")
	a := h.enqueueStep(ptr, runID, "fin-a", h.clk.NowMS())
	b := h.enqueueStep(ptr, runID, "fin-b", h.clk.NowMS())
	h.ack(start, startTok)
	h.both(func(tbl *Table) { dropTrackerJob(t, tbl, b) })
	toks := h.claimAll(ptr, 2)
	h.ack(a, toks[a])
	if ins := h.leader.InspectRun(sc.L4, runID); !ins.Finalizing || ins.NormalJobs != 0 {
		t.Fatalf("InspectRun = %+v, want Finalizing with no counted jobs", ins)
	}
	if got := finalizeJobCount(t, h.leader, runID); got != 1 {
		t.Fatalf("finalize jobs = %d, want 1", got)
	}
	// job b is leased and runs.  the finalize job must not see 0 jobs.
	assertUndercount(t, h.leader, sc.L4, runID)

	stats := h.reconcile()
	if stats.Staged[ReconcileKindAddMissing] != 1 {
		t.Fatalf("staged = %+v, want one add_missing", stats.Staged)
	}
	for _, tbl := range []*Table{h.leader, h.fol.Table()} {
		assertInspect(t, tbl, sc.L4, runID, 1, true)
	}
	h.assertConverged()

	fTok := h.claimFinalize(sc, runID)
	h.ack(queue.FinalizeItemKey(runID), fTok)
	for _, tbl := range []*Table{h.leader, h.fol.Table()} {
		assertInspect(t, tbl, sc.L4, runID, 1, false)
		if got := finalizeJobCount(t, tbl, runID); got != 0 {
			t.Fatalf("finalize jobs = %d, want 0", got)
		}
	}
	h.assertConverged()

	h.ack(b, toks[b])
	if got := finalizeJobCount(t, h.leader, runID); got != 1 {
		t.Fatalf("finalize jobs = %d, want 1 after the last job", got)
	}
	h.assertConverged()
	fTok = h.claimFinalize(sc, runID)
	h.ack(queue.FinalizeItemKey(runID), fTok)
	if ins := h.leader.InspectRun(sc.L4, runID); ins.Tracked {
		t.Fatalf("run still tracked after F ack: %+v", ins)
	}
	h.assertConverged()
}

// an AddMissing record for a counted job, an untracked run, or another L4
// changes nothing on either replica.
func TestReconcile_StaleAddMissingIsNoOp(t *testing.T) {
	ctx := context.Background()
	h := newReconcileHarness(t)
	sc := makeFullScope(43, 1, 1, 943)
	ptr := makeRunTestPtr(sc, 1)
	other := makeRunTestPtr(makeFullScope(43, 1, 1, 944), 1)
	runID := makeGroupIDWithTS(h.clk.NowMS(), 13)
	start, _ := h.startRun(ptr, runID, "stale-add-start")
	ghost := queue.HashItemID([]byte("stale-add-ghost"))

	before := h.leader.RunTrackerSnapshot()
	for _, m := range []Mutation{
		{
			Op:            OpReconcileRun,
			ReconcileKind: ReconcileKindAddMissing,
			GroupID:       runID,
			Pointer:       queue.FinalizePointer(sc),
			NowMS:         h.clk.NowMS(),
			Payload: encodeReconcileAdds([]reconcileAdd{{
				Key:     start,
				PtrHash: other.PointerHash(),
			}}),
		},
		{
			Op:            OpReconcileRun,
			ReconcileKind: ReconcileKindAddMissing,
			GroupID:       makeGroupIDWithTS(h.clk.NowMS(), 98),
			Pointer:       queue.FinalizePointer(sc),
			NowMS:         h.clk.NowMS(),
			Payload: encodeReconcileAdds([]reconcileAdd{{
				Key:     ghost,
				PtrHash: ptr.PointerHash(),
			}}),
		},
		{
			Op:            OpReconcileRun,
			ReconcileKind: ReconcileKindAddMissing,
			GroupID:       runID,
			Pointer:       queue.FinalizePointer(other.Scope),
			NowMS:         h.clk.NowMS(),
			Payload: encodeReconcileAdds([]reconcileAdd{{
				Key:     ghost,
				PtrHash: ptr.PointerHash(),
			}}),
		},
	} {
		if err := h.leader.stageReconcileRecord(ctx, m); err != nil {
			t.Fatalf("stage: %v", err)
		}
	}
	h.replicate()
	if !RunTrackerSnapshotsEqual(before, h.leader.RunTrackerSnapshot()) {
		t.Fatal("stale records changed the leader tracker")
	}
	for _, tbl := range []*Table{h.leader, h.fol.Table()} {
		if got := tbl.RunTrackerStats().Repairs[ReconcileKindAddMissing]; got != 0 {
			t.Fatalf("add_missing repairs = %d, want 0", got)
		}
	}
	h.assertConverged()
}

// the pass does not stage AddMissing for a job whose removal is staged in the
// overlay and not yet applied.
func TestReconcile_AddMissingSkipsStagedRemoval(t *testing.T) {
	h := newReconcileHarness(t)
	sc := makeFullScope(44, 1, 1, 945)
	ptr := makeRunTestPtr(sc, 1)
	runID := makeGroupIDWithTS(h.clk.NowMS(), 14)
	start, startTok := h.startRun(ptr, runID, "overlay-start")
	b := h.enqueueStep(ptr, runID, "overlay-b", h.clk.NowMS())
	h.both(func(tbl *Table) { dropTrackerJob(t, tbl, b) })

	adds := []reconcileAdd{{
		Key:     b,
		PtrHash: ptr.PointerHash(),
	}}
	ack, err := h.leader.prepareOverlayRec([]Mutation{{
		Op:         OpAckLease,
		ItemIDHash: b,
		LeaseToken: 1,
		NowMS:      h.clk.NowMS(),
	}}, false)
	if err != nil {
		t.Fatalf("prepareOverlayRec(ack): %v", err)
	}
	// the record sits in the overlay only for the check below and is never
	// staged in the log.
	h.leader.qmu.Lock()
	if h.leader.overlayHead != nil {
		h.leader.qmu.Unlock()
		t.Fatal("overlay must be empty")
	}
	h.leader.overlayHead = ack
	h.leader.overlayTail = ack
	h.leader.qmu.Unlock()
	rec, err := h.leader.prepareOverlayRec([]Mutation{{
		Op:            OpReconcileRun,
		ReconcileKind: ReconcileKindAddMissing,
		GroupID:       runID,
		Pointer:       queue.FinalizePointer(sc),
		Payload:       encodeReconcileAdds(adds),
	}}, true)
	if err != nil {
		t.Fatalf("prepareOverlayRec: %v", err)
	}
	_, staged, removed, err := h.leader.stageAddMissingLocked(rec, runID, adds)
	h.leader.qmu.Lock()
	h.leader.overlayHead = nil
	h.leader.overlayTail = nil
	h.leader.qmu.Unlock()
	h.leader.releaseOverlayRec(ack)
	if err != nil || staged {
		t.Fatalf("stageAddMissingLocked staged=%v err=%v, want not staged", staged, err)
	}
	if _, ok := removed[b]; !ok || len(removed) != 1 {
		t.Fatalf("removed = %v, want job b", removed)
	}

	h.ack(start, startTok)
	if stats := h.reconcile(); stats.Staged[ReconcileKindAddMissing] != 1 {
		t.Fatalf("staged = %+v, want one add_missing with an empty overlay", stats.Staged)
	}
	h.assertConverged()
}

// InspectTrackedRun never returns 0 jobs while a job that the tracker does
// not count is live, in any tier.
func TestInspectTrackedRun_UndercountInEveryTier(t *testing.T) {
	for _, tier := range []string{"hot", "l0", "inprog", "cold", "in_transit"} {
		t.Run(tier, func(t *testing.T) {
			ctx := context.Background()
			h := newReconcileHarness(t)
			sc := makeFullScope(45, 1, 1, 946)
			ptr := makeRunTestPtr(sc, 1)
			jobPtr := makeRunTestPtr(sc, 2)
			runID := makeGroupIDWithTS(h.clk.NowMS(), 15)
			start, startTok := h.startRun(ptr, runID, "tier-start")
			now := h.clk.NowMS()

			if tier == "in_transit" {
				// a job that a refill moves out of cold storage is only in
				// inTransitCold.
				h.ack(start, startTok)
				key := queue.HashItemID([]byte("tier-transit"))
				h.leader.trackerMu.Lock()
				h.leader.inTransitCold[key] = inTransitColdItem{
					Pointer: jobPtr,
					Item: coldqueue.ColdItem{
						ItemIDHash: key,
						GroupID:    runID,
						AtMS:       now,
						EnqueueLSN: h.leader.AppliedLSN(),
					},
				}
				h.leader.trackerMu.Unlock()
				assertUndercount(t, h.leader, sc.L4, runID)
				h.leader.trackerMu.Lock()
				delete(h.leader.inTransitCold, key)
				h.leader.trackerMu.Unlock()
				assertInspect(t, h.leader, sc.L4, runID, 0, true)
				return
			}

			atMS := now
			var base uint32
			switch tier {
			case "l0":
				atMS = now + 60_000
			case "cold":
				// the hot window keeps the earliest jobs, so the job with the
				// latest AtMS is the one that spills.
				for i := 0; i < 3; i++ {
					h.enqueueStep(jobPtr, runID, fmt.Sprintf("tier-filler-%d", i), now+int64(10+i))
				}
				base = 3
				atMS = now + 20
			}
			key := h.enqueueStep(jobPtr, runID, "tier-job", atMS)
			switch tier {
			case "inprog":
				h.claimAll(jobPtr, 1)
			case "cold":
				if err := h.leader.spillPointerUpTo(jobPtr, 1, h.leader.Stats().PersistedCommitLSN); err != nil {
					t.Fatalf("spillPointerUpTo: %v", err)
				}
				if err := h.cold.FlushUpTo(ctx, 1, h.leader.Stats().PersistedCommitLSN); err != nil {
					t.Fatalf("FlushUpTo: %v", err)
				}
				if h.leader.Stats().ColdItemCount == 0 || h.leader.jobInMemoryLive(key) {
					t.Fatal("expected the job only in cold storage on the leader")
				}
			}
			h.ack(start, startTok)
			h.both(func(tbl *Table) { dropTrackerJob(t, tbl, key) })
			if ins := h.leader.InspectRun(sc.L4, runID); ins.NormalJobs != base {
				t.Fatalf("InspectRun = %+v, want %d counted jobs", ins, base)
			}
			assertUndercount(t, h.leader, sc.L4, runID)

			stats := h.reconcile()
			if stats.Staged[ReconcileKindAddMissing] != 1 {
				t.Fatalf("staged = %+v, want one add_missing", stats.Staged)
			}
			for name, tbl := range map[string]*Table{
				"leader":   h.leader,
				"follower": h.fol.Table(),
			} {
				if ins := tbl.InspectRun(sc.L4, runID); ins.NormalJobs != base+1 {
					t.Fatalf("%s InspectRun = %+v, want %d jobs", name, ins, base+1)
				}
			}
			assertInspect(t, h.leader, sc.L4, runID, base+1, false)
			h.assertConverged()
		})
	}
}

// the AddMissing payload survives the WAL codec, and an odd value count fails
// to decode.
func TestReconcile_AddMissingCodec(t *testing.T) {
	adds := make([]reconcileAdd, maxReconcileAdds)
	for i := range adds {
		adds[i].Key = queue.HashItemID([]byte(fmt.Sprintf("codec-%d", i)))
		adds[i].PtrHash[0] = byte(i)
	}
	m := Mutation{
		Op:            OpReconcileRun,
		ReconcileKind: ReconcileKindAddMissing,
		GroupID:       makeGroupIDWithTS(1, 1),
		Pointer:       queue.FinalizePointer(makeFullScope(46, 1, 1, 947)),
		NowMS:         7,
		Payload:       encodeReconcileAdds(adds),
	}
	got, err := DecodeMutations(nil, AppendMutations(nil, []Mutation{m}))
	if err != nil || len(got) != 1 {
		t.Fatalf("DecodeMutations: %v", err)
	}
	dec := decodeReconcileAdds(got[0].Payload)
	if len(dec) != len(adds) || dec[len(dec)-1] != adds[len(adds)-1] {
		t.Fatalf("decoded %d adds, want %d", len(dec), len(adds))
	}
	m.Payload = m.Payload[:16]
	if _, err := DecodeMutations(nil, AppendMutations(nil, []Mutation{m})); err == nil {
		t.Fatal("an odd value count must fail to decode")
	}
}
