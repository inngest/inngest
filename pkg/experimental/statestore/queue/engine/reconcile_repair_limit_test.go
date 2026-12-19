package engine

import (
	"context"
	"fmt"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// falseCountRun is a FinalizeOnEmpty run with one real job and a false count
// of a job that is gone.
type falseCountRun struct {
	runID   [16]byte
	sc      queue.ScopePath
	ptr     queue.PointerKey
	phantom queue.ItemKey
}

// newFalseCountRuns starts n runs in scope seed.  each run has one real job
// and a false count.  run i takes slot i of the run tracker of a new table.
func newFalseCountRuns(t *testing.T, h *reconcileHarness, seed uint64, n int) []falseCountRun {
	t.Helper()
	sc := makeFullScope(seed, 1, 1, 900+seed)
	runs := make([]falseCountRun, n)
	for i := range runs {
		r := &runs[i]
		r.sc = sc
		r.ptr = makeRunTestPtr(sc, uint64(i+1))
		r.runID = makeGroupIDWithTS(h.clk.NowMS(), seed*1000+uint64(i))
		start, tok := h.startRun(r.ptr, r.runID, fmt.Sprintf("rl-%d-start-%d", seed, i))
		h.enqueueStep(r.ptr, r.runID, fmt.Sprintf("rl-%d-step-%d", seed, i), h.clk.NowMS())
		h.ack(start, tok)
		r.phantom = queue.HashItemID([]byte(fmt.Sprintf("rl-%d-phantom-%d", seed, i)))
		injectFalseCount(t, h, sc, r.ptr, r.runID, r.phantom)
	}
	return runs
}

// falseCountsLeft returns the indexes of runs whose false count the leader
// still counts.
func falseCountsLeft(h *reconcileHarness, runs []falseCountRun) []int {
	var left []int
	h.leader.cmu.Lock()
	defer h.leader.cmu.Unlock()
	for i, r := range runs {
		if h.leader.runs.countedUnder(r.runID, r.phantom) {
			left = append(left, i)
		}
	}
	return left
}

func (h *reconcileHarness) reconcileWith(opts ReconcileOptions) ReconcileStats {
	h.t.Helper()
	opts.StripesPerPass = queue.StripeCount
	stats, err := h.leader.ReconcileRunTracker(context.Background(), opts)
	if err != nil {
		h.t.Fatalf("ReconcileRunTracker: %v", err)
	}
	h.replicate()
	return stats
}

func ceilDiv(a, b int) int {
	return (a + b - 1) / b
}

// a pass stages at most MaxRepairs records, and it moves the run cursor only
// past the runs it checked.  with no new false counts, every false count is
// repaired.  for N runs the number of passes is at most
// ceil(N/MaxRuns) * ceil(MaxRuns/MaxRepairs), or ceil(N/MaxRepairs) when
// MaxRuns is at least N.
func TestReconcileRepairLimit_EveryFalseCountRepairedWithinBound(t *testing.T) {
	cases := []struct {
		runs       int
		maxRuns    int
		maxRepairs int
	}{
		{
			runs:       24,
			maxRuns:    8,
			maxRepairs: 2,
		},
		{
			runs:       20,
			maxRuns:    8,
			maxRepairs: 3,
		},
		{
			runs:       9,
			maxRuns:    4,
			maxRepairs: 1,
		},
		{
			runs:       6,
			maxRuns:    16,
			maxRepairs: 4,
		},
	}
	for ci, c := range cases {
		t.Run(fmt.Sprintf("N%d_MaxRuns%d_MaxRepairs%d", c.runs, c.maxRuns, c.maxRepairs), func(t *testing.T) {
			h := newReconcileHarness(t)
			runs := newFalseCountRuns(t, h, uint64(70+ci), c.runs)
			if got := len(falseCountsLeft(h, runs)); got != c.runs {
				t.Fatalf("%d false counts before the passes, want %d", got, c.runs)
			}
			bound := ceilDiv(c.runs, c.maxRuns) * ceilDiv(c.maxRuns, c.maxRepairs)
			if c.maxRuns >= c.runs {
				bound = ceilDiv(c.runs, c.maxRepairs)
			}
			passes := 0
			for len(falseCountsLeft(h, runs)) > 0 && passes < 4*bound {
				stats := h.reconcileWith(ReconcileOptions{
					MaxRuns:    c.maxRuns,
					MaxRepairs: c.maxRepairs,
				})
				passes++
				if stats.TotalStaged() > c.maxRepairs {
					t.Fatalf("pass %d staged %d records, more than MaxRepairs %d", passes, stats.TotalStaged(), c.maxRepairs)
				}
			}
			t.Logf("N=%d MaxRuns=%d MaxRepairs=%d: %d passes, bound %d, ceil(N/MaxRepairs)=%d",
				c.runs, c.maxRuns, c.maxRepairs, passes, bound, ceilDiv(c.runs, c.maxRepairs))
			if left := falseCountsLeft(h, runs); len(left) > 0 || passes > bound {
				t.Fatalf("after %d passes false counts left in runs %v, want none within %d passes", passes, left, bound)
			}
			h.assertConverged()
		})
	}
}

// when MaxRepairs runs before a run need a repair in every pass, the pass
// stops before that run.  the next pass starts at that run, so its false count
// is repaired.
func TestReconcileRepairLimit_RunBehindSteadyRepairsIsRepaired(t *testing.T) {
	const (
		maxRuns    = 8
		maxRepairs = 2
		passes     = 20
	)
	h := newReconcileHarness(t)
	// slots 0 and 1 get a new false count before every pass.  slot 2 has one
	// false count from the start.
	runs := newFalseCountRuns(t, h, 80, maxRepairs+1)
	victim := runs[maxRepairs]
	for p := 0; p < passes; p++ {
		if p > 0 {
			for i := 0; i < maxRepairs; i++ {
				r := &runs[i]
				r.phantom = queue.HashItemID([]byte(fmt.Sprintf("rl-steady-%d-%d", p, i)))
				injectFalseCount(t, h, r.sc, r.ptr, r.runID, r.phantom)
			}
		}
		stats := h.reconcileWith(ReconcileOptions{
			MaxRuns:    maxRuns,
			MaxRepairs: maxRepairs,
		})
		h.leader.cmu.Lock()
		left := h.leader.runs.countedUnder(victim.runID, victim.phantom)
		h.leader.cmu.Unlock()
		if !left {
			t.Logf("the false count of slot %d was repaired in pass %d", maxRepairs, p+1)
			for i := 0; i < 2 && len(falseCountsLeft(h, runs)) > 0; i++ {
				h.reconcileWith(ReconcileOptions{
					MaxRuns:    maxRuns,
					MaxRepairs: maxRepairs,
				})
			}
			h.assertConverged()
			return
		}
		if stats.Staged[ReconcileKindDropMissing] != maxRepairs {
			t.Fatalf("pass %d staged %+v, want %d DropMissing records", p+1, stats.Staged, maxRepairs)
		}
	}
	t.Fatalf("the false count of slot %d is not repaired after %d passes with MaxRuns=%d MaxRepairs=%d, cursor %d",
		maxRepairs, passes, maxRuns, maxRepairs, h.leader.recon.runCursor)
}
