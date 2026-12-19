package engine

import (
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// run Y is in the cold index with a false count of key k.  run X then
// enqueues a job with key k, and the tracker counts it under X.  a record of
// Y applies, which moves Y back to memory.  the count of the live job k must
// stay with X, so the ack of the other job of X does not finalize X.
func TestColdRunEviction_HydrationKeepsLiveJobCountOfOtherRun(t *testing.T) {
	h := newReconcileHarness(t)
	sc := makeFullScope(63, 1, 1, 963)
	ptrY := makeRunTestPtr(sc, 1)
	ptrX := makeRunTestPtr(sc, 2)
	runY := makeGroupIDWithTS(h.clk.NowMS(), 63)
	runX := makeGroupIDWithTS(h.clk.NowMS(), 64)
	k := queue.HashItemID([]byte("hydrate-shared-k"))

	startY, startYTok := h.startRun(ptrY, runY, "hydrate-y-start")
	injectFalseCount(t, h, sc, ptrY, runY, k)
	h.ack(startY, startYTok)
	if got := spillAndEvictRuns(t, h); got["leader"] != 1 || got["follower"] != 1 {
		t.Fatalf("evicted runs %v, want run Y on each replica", got)
	}

	startX, startXTok := h.startRun(ptrX, runX, "hydrate-x-start")
	if got := h.enqueueStep(ptrX, runX, "hydrate-shared-k", h.clk.NowMS()); got != k {
		t.Fatalf("job k of X has key %x, want %x", got, k)
	}
	j := h.enqueueStep(ptrX, runX, "hydrate-x-j", h.clk.NowMS())
	h.ack(startX, startXTok)
	for name, r := range h.replicas() {
		if ins := r.InspectRun(sc.L4, runX); ins.NormalJobs != 2 || ins.Finalizing {
			t.Fatalf("%s: run X %+v before the hydration, want jobs k and j", name, ins)
		}
	}

	// the enqueue of a job of Y moves Y back to memory on every replica.
	h.enqueueStep(ptrY, runY, "hydrate-y-2", h.clk.NowMS())
	for name, r := range h.replicas() {
		r.cmu.Lock()
		countedX := r.runs.countedUnder(runX, k)
		countedY := r.runs.countedUnder(runY, k)
		r.cmu.Unlock()
		if !countedX {
			t.Errorf("%s: after Y moved to memory the live job k is counted under X=%v Y=%v, want X", name, countedX, countedY)
		}
	}

	toks := h.claimAll(ptrX, 2)
	h.ack(j, toks[j])
	for name, r := range h.replicas() {
		v, ok, fLive := runState(r, runX)
		r.cmu.Lock()
		kLive := r.jobInMemoryLiveIn(k, runX)
		r.cmu.Unlock()
		if !kLive {
			t.Fatalf("%s: job k of X is not live", name)
		}
		if !ok || v.Finalizing || fLive {
			t.Errorf("%s: run X %+v tracked=%v fLive=%v after the ack of j, and job k of X is live", name, v, ok, fLive)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
	h.ack(k, toks[k])
	h.assertConverged()
}

// run Y is in the cold index, and its only count is a false count of key k.
// run X counts a live job with key k.  when Y moves back to memory it has no
// jobs, so the reconcile pass enqueues the F of Y.  X keeps its count of k and
// does not finalize.
func TestColdRunEviction_HydrationOfRunWithOnlyFalseCount(t *testing.T) {
	h := newReconcileHarness(t)
	sc := makeFullScope(65, 1, 1, 965)
	ptrY := makeRunTestPtr(sc, 1)
	ptrX := makeRunTestPtr(sc, 2)
	runY := makeGroupIDWithTS(h.clk.NowMS(), 65)
	runX := makeGroupIDWithTS(h.clk.NowMS(), 66)
	k := queue.HashItemID([]byte("hydrate-only-k"))

	startY, startYTok := h.startRun(ptrY, runY, "hydrate-only-y-start")
	injectFalseCount(t, h, sc, ptrY, runY, k)
	h.ack(startY, startYTok)
	if got := spillAndEvictRuns(t, h); got["leader"] != 1 || got["follower"] != 1 {
		t.Fatalf("evicted runs %v, want run Y on each replica", got)
	}

	startX, startXTok := h.startRun(ptrX, runX, "hydrate-only-x-start")
	if got := h.enqueueStep(ptrX, runX, "hydrate-only-k", h.clk.NowMS()); got != k {
		t.Fatalf("job k of X has key %x, want %x", got, k)
	}
	h.ack(startX, startXTok)

	for name, r := range h.replicas() {
		r.coldGateMu.Lock()
		n, err := r.hydrateColdRunsUnderColdGateLocked([][16]byte{runY}, nil)
		r.coldGateMu.Unlock()
		if err != nil || n != 1 {
			t.Fatalf("%s: hydrate run Y = %d, %v, want 1", name, n, err)
		}
		r.cmu.Lock()
		countedX := r.runs.countedUnder(runX, k)
		countedY := r.runs.countedUnder(runY, k)
		r.cmu.Unlock()
		if !countedX || countedY {
			t.Fatalf("%s: job k is counted under X=%v Y=%v, want X only", name, countedX, countedY)
		}
	}

	h.reconcile()
	for name, r := range h.replicas() {
		if v, ok, fLive := runState(r, runY); !ok || !v.Finalizing || !fLive {
			t.Fatalf("%s: run Y %+v tracked=%v fLive=%v after the reconcile pass, want its F", name, v, ok, fLive)
		}
		if v, ok, fLive := runState(r, runX); !ok || v.Finalizing || fLive || v.NormalJobs != 1 {
			t.Fatalf("%s: run X %+v tracked=%v fLive=%v, want job k only", name, v, ok, fLive)
		}
	}
	h.assertConverged()
}
