package engine

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// oneBatchIdx uses all of the locked time of one delete step in each call, so
// each step deletes one batch.
type oneBatchIdx struct {
	*PebbleColdIndex
	clk *sim.SimClock
}

func (x *oneBatchIdx) DeleteKeys(epoch uint64, keys []ColdIndexDeleteKey) error {
	defer x.clk.Advance(idxDeleteStepLocked)
	return x.PebbleColdIndex.DeleteKeys(epoch, keys)
}

func (h *ccHarness) deleteOneBatchPerStep() {
	h.tbl.coldIdx = &oneBatchIdx{
		PebbleColdIndex: h.coldIdx,
		clk:             h.clk,
	}
}

func (h *ccHarness) keysDeleted() uint64 { return h.tbl.ColdGateStats().IndexKeysDeleted }

// recordDrainStep adds one DrainIdxDeletes step with the state that the Table
// has while coldGateMu is unlocked.
func (h *ccHarness) recordDrainStep() {
	h.prev = h.snap()
	h.obs = append(h.obs, ccObs{
		Action: "DrainIdxDeletes",
		State:  h.stateOf(h.prev),
	})
}

// checkpointInSteps records the checkpoint and then each delete step.  between
// runs after each step that leaves keys, and can change the Table.  it returns
// the number of steps.
func (h *ccHarness) checkpointInSteps(between func(step int)) int {
	h.t.Helper()
	ckptRecorded := false
	recordCheckpoint := func() {
		if ckptRecorded {
			return
		}
		ckptRecorded = true
		h.ckpts++
		h.unckptWALOps = 0
		h.ckptBlockOrder = append([]coldCopyBlockKey(nil), h.blockOrder...)
		h.ckptBlockPtr = make(map[int]string, len(h.blockPtr))
		for k, v := range h.blockPtr {
			h.ckptBlockPtr[k] = v
		}
		h.obs = append(h.obs, ccObs{Action: "Checkpoint"})
	}
	steps := 0
	before := h.keysDeleted()
	h.tbl.setIdxDeleteBetweenStepsHook(func() {
		recordCheckpoint()
		steps++
		before = h.keysDeleted()
		h.recordDrainStep()
		between(steps)
	})
	_, err := h.sh.FlushAndCheckpoint(h.ctx)
	h.tbl.setIdxDeleteBetweenStepsHook(nil)
	if err != nil {
		h.t.Fatalf("FlushAndCheckpoint: %v", err)
	}
	recordCheckpoint()
	if h.keysDeleted() > before {
		steps++
		h.recordDrainStep()
	}
	return steps
}

// maintainWithGC records the trimmed copies, the delete steps and the tombstone
// GC of one MaintainCold.
func (h *ccHarness) maintainWithGC() ColdMaintStats {
	h.t.Helper()
	live := h.prev.live
	limitsRecorded := false
	// the trim and the limits share one locked section, so the trim is visible
	// only after it.
	recordLimits := func() {
		if limitsRecorded {
			return
		}
		limitsRecorded = true
		for b, n := range h.snap().live {
			for range live[b] - n {
				h.obs = append(h.obs, ccObs{
					Action: "TrimDeadHead",
					Params: map[string]any{
						"p": h.blockPtr[b+1],
						"b": b + 1,
					},
				})
			}
		}
		h.obs = append(h.obs, ccObs{Action: "GCReadLimits"})
	}
	before := h.keysDeleted()
	h.tbl.setIdxDeleteBetweenStepsHook(func() {
		recordLimits()
		before = h.keysDeleted()
		h.recordDrainStep()
	})
	st, err := h.sh.MaintainCold(h.ctx, h.clk.NowMS(), 0)
	h.tbl.setIdxDeleteBetweenStepsHook(nil)
	if err != nil {
		h.t.Fatalf("MaintainCold: %v", err)
	}
	recordLimits()
	if h.keysDeleted() > before {
		// the GC ran after this step, so its state is not observable.
		h.obs = append(h.obs, ccObs{Action: "DrainIdxDeletes"})
	}
	h.prev = h.snap()
	h.obs = append(h.obs, ccObs{
		Action: "GCRemove",
		State:  h.stateOf(h.prev),
	})
	return st
}

func (h *ccHarness) verifyGCConform(everystateBin string) {
	h.t.Helper()
	// the module wraps each action of QueueColdCopies in an action of its own.
	names := map[string]string{
		"Enqueue":         "EnqueueStep",
		"Mutate":          "MutateStep",
		"Spill":           "SpillStep",
		"Pop":             "PopStep",
		"TrimDeadHead":    "TrimDeadHeadStep",
		"DrainIdxDeletes": "DrainStep",
		"Checkpoint":      "CheckpointAndFreeze",
	}
	for i := range h.obs {
		if name, ok := names[h.obs[i].Action]; ok {
			h.obs[i].Action = name
		}
	}
	tracePath := writeQueueTrace(h.t, h.t.Name(), h.obs)

	out, err := runQueueConform(h.t, everystateBin, "QueueColdTombstoneGC.tla", "QueueColdTombstoneGC_Conformance.cfg", tracePath, 0)
	if err != nil {
		traceBytes, _ := os.ReadFile(tracePath)
		h.t.Fatalf("everystate conform failed (%v):\n%s\nstate:\n%s\ntrace (%s):\n%s",
			err, out, h.describe(), tracePath, string(traceBytes))
	}
	h.t.Logf("%d observations: %s", len(h.obs), strings.TrimSpace(out))
}

// retireInTwoBatches puts three items of ptr in cold storage and reads them
// back with two refills, so two delete batches wait for the next checkpoint.
func (h *ccHarness) retireInTwoBatches(ptr queue.PointerKey) {
	h.t.Helper()
	base := h.clk.NowMS()
	for i, n := range []string{"H1", "H2", "C1", "C2", "C3"} {
		h.enqueue(ptr, false, n, base+int64(i)*10)
	}
	h.checkpoint()
	h.clk.Advance(time.Second)
	for _, n := range []string{"H1", "H2"} {
		h.mutate(n, queue.MutateItemByIDReq{Delete: true})
	}
	h.refill(ptr)
	for _, n := range []string{"C1", "C2"} {
		h.mutate(n, queue.MutateItemByIDReq{Delete: true})
	}
	h.refill(ptr)
	if n := len(h.tbl.pendingIdxDeletes); n != 2 {
		h.t.Fatalf("queued delete batches=%d, want 2:\n%s", n, h.describe())
	}
	h.deleteOneBatchPerStep()
}

// TestQueueColdCopiesDrainStepsConform checks the delete steps after a
// checkpoint against QueueColdCopies.tla, with other work and a crash between
// two steps.
func TestQueueColdCopiesDrainStepsConform(t *testing.T) {
	everystateBin := lookupQueueEverystateBinary(t)
	ptrA := makeScopedPtr(3, 4, 5, 6, 1, 77)
	ptrB := makeScopedPtr(3, 4, 5, 6, 1, 78)

	t.Run("WorkBetweenSteps", func(t *testing.T) {
		h := newCCHarness(t, 2, 8, 4)
		h.retireInTwoBatches(ptrA)
		steps := h.checkpointInSteps(func(step int) {
			if step != 1 {
				return
			}
			h.mutate("C3", queue.MutateItemByIDReq{Delete: true})
			h.enqueue(ptrB, true, "G1", h.clk.NowMS())
		})
		if steps != 2 {
			t.Fatalf("delete steps=%d, want 2", steps)
		}
		h.checkpoint()
		h.verifyConform(everystateBin)
	})

	t.Run("CrashBetweenSteps", func(t *testing.T) {
		h := newCCHarness(t, 2, 8, 4)
		h.retireInTwoBatches(ptrA)
		steps := h.checkpointInSteps(func(int) {
			h.clk.Advance(checkpointIdxDeleteTotal)
		})
		if steps != 1 || len(h.tbl.pendingIdxDeletes) != 1 {
			t.Fatalf("delete steps=%d queued batches=%d, want 1 and 1", steps, len(h.tbl.pendingIdxDeletes))
		}
		h.mutate("C3", queue.MutateItemByIDReq{Delete: true})
		h.crashAndReopen()
		h.enqueue(ptrB, true, "G1", h.clk.NowMS())
		h.checkpoint()
		h.verifyConform(everystateBin)
	})
}

// TestQueueColdTombstoneGCConform checks a tombstone GC with queued deletes
// against QueueColdTombstoneGC.tla.  the tombstones of C1 and Z are both older
// than the WAL floor.  C1 is older than every copy that the last checkpoint had
// in cold storage, so its tombstone must go.  Z still had its copy there, and
// only ckptTombSafeLSN keeps its tombstone.
func TestQueueColdTombstoneGCConform(t *testing.T) {
	everystateBin := lookupQueueEverystateBinary(t)
	ptrA := makeScopedPtr(3, 4, 5, 6, 1, 77)
	ptrB := makeScopedPtr(3, 4, 5, 6, 1, 78)

	h := newCCHarness(t, 2, 8, 4)
	base := h.clk.NowMS()
	for i, n := range []string{"H1", "H2", "C1", "C2", "C3"} {
		h.enqueue(ptrA, false, n, base+int64(i)*10)
	}
	h.checkpoint()
	h.clk.Advance(time.Second)
	h.mutate("C1", queue.MutateItemByIDReq{Delete: true})
	for i, n := range []string{"G1", "G2", "Z"} {
		h.enqueue(ptrB, true, n, base+int64(i)*10)
	}
	h.mutate("Z", queue.MutateItemByIDReq{Delete: true})
	for h.claimAck(ptrA) {
	}
	h.checkpoint()
	// this pass only moves the WAL floor to the checkpoint above.
	ckptLSN := h.sh.LastCheckpointLSN()
	if err := h.sh.ReclaimWAL(h.ctx); err != nil {
		t.Fatalf("ReclaimWAL: %v", err)
	}
	if floor := h.w.Checkpoint(1); h.sh.LastCheckpointLSN() != ckptLSN || floor < ckptLSN {
		t.Fatalf("WAL floor=%d after checkpoint %d, last checkpoint=%d", floor, ckptLSN, h.sh.LastCheckpointLSN())
	}

	c1, z := h.item("C1").hash, h.item("Z").hash
	frozen := h.tbl.ckptTombSafeLSN.Load()
	if c1LSN, zLSN := h.rawSupLSN(c1), h.rawSupLSN(z); c1LSN == 0 || c1LSN >= frozen || zLSN < frozen || zLSN >= ckptLSN {
		t.Fatalf("tombstones C1=%d Z=%d do not surround the limit %d below the WAL floor %d", c1LSN, zLSN, frozen, ckptLSN)
	}
	st := h.maintainWithGC()
	if !h.tbl.hasPendingIdxDeletes.Load() {
		t.Fatal("the delete queue was empty at the GC")
	}
	if st.TombstonesGCd == 0 || h.rawSupLSN(c1) != 0 {
		t.Fatalf("the GC kept the tombstone of C1: %+v", st)
	}
	if h.rawSupLSN(z) == 0 {
		t.Fatal("the GC removed a tombstone above the limit of the last checkpoint")
	}
	h.checkpoint()
	h.verifyGCConform(everystateBin)
}
