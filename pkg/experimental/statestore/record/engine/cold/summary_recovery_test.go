package cold_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
)

// TestSummarySurvivesWritesDefragAndRecover writes runs through
// WriteRunsBatch, WriteRun and both AppendDelta layouts, defrags the block and
// recovers after a crash.  Recover must return the last Summary written for
// each live run, from a sealed footer and from the scan of the active block.
// a Summary lost by any write path makes the engine read the metadata of that
// run at every startup.
func TestSummarySurvivesWritesDefragAndRecover(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 7310)

	type idxEntry struct {
		loc cold.ColdLoc
		gen uint32
	}
	index := make(map[ulid.ULID]idxEntry)
	want := make(map[ulid.ULID]cold.Summary)
	newSummary := func() cold.Summary {
		var s cold.Summary
		copy(s[:], rng.Bytes(cold.SummarySize))
		return s
	}

	var batch []*cold.ColdRunData
	for i := 0; i < 8; i++ {
		r := makeRunData(rng, uint64(clk.NowMS())+uint64(i+1), 1, 256, 0, 0, 256, []int{64 << 10})
		r.Summary = newSummary()
		batch = append(batch, r)
	}
	locs, err := st.WriteRunsBatch(batch)
	if err != nil {
		t.Fatalf("WriteRunsBatch: %v", err)
	}
	for i, r := range batch {
		index[r.RunID] = idxEntry{
			loc: locs[i],
			gen: 1,
		}
		want[r.RunID] = r.Summary
	}
	big := makeRunData(rng, uint64(clk.NowMS())+100, 1, 256, 0, 0, 256, []int{1 << 20})
	big.Summary = newSummary()
	bigLoc, err := st.WriteRun(big)
	if err != nil {
		t.Fatalf("WriteRun(big): %v", err)
	}
	if !bigLoc.IsManifest() {
		t.Fatalf("big run loc %v is not a Manifest", bigLoc)
	}
	index[big.RunID] = idxEntry{
		loc: bigLoc,
		gen: 1,
	}
	want[big.RunID] = big.Summary

	for _, r := range []*cold.ColdRunData{batch[0], big} {
		s := newSummary()
		step := cold.ColdStep{
			ID:         "delta",
			Data:       rng.Bytes(1024),
			StackIndex: uint16(len(r.Steps)),
		}
		loc, err := st.AppendDelta(index[r.RunID].loc, 2, rng.Bytes(256), nil, []cold.ColdStep{step}, s)
		if err != nil {
			t.Fatalf("AppendDelta: %v", err)
		}
		index[r.RunID] = idxEntry{
			loc: loc,
			gen: 2,
		}
		want[r.RunID] = s
	}

	for _, r := range batch[1:6] {
		if _, _, err := st.DeleteRun(r.RunID, 1, index[r.RunID].loc); err != nil {
			t.Fatalf("DeleteRun: %v", err)
		}
		delete(index, r.RunID)
		delete(want, r.RunID)
	}
	if _, err := st.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock: %v", err)
	}

	callbacks := cold.DefragCallbacks{
		IsLive: func(runID ulid.ULID, gen uint32, oldLoc cold.ColdLoc) bool {
			e, ok := index[runID]
			return ok && e.gen == gen && e.loc == oldLoc
		},
		LookupCurrentLoc: func(runID ulid.ULID) (cold.ColdLoc, uint32, bool) {
			e, ok := index[runID]
			return e.loc, e.gen, ok
		},
		Relocate: func(runID ulid.ULID, gen uint32, oldLoc, newLoc cold.ColdLoc) bool {
			e, ok := index[runID]
			if !ok || e.gen != gen || e.loc != oldLoc {
				return false
			}
			index[runID] = idxEntry{
				loc: newLoc,
				gen: gen,
			}
			return true
		},
	}
	relocated := 0
	for i := 0; i < 8; i++ {
		res, err := st.DefragOneBlock(callbacks)
		if errors.Is(err, cold.ErrNoEligibleBlock) {
			break
		}
		if err != nil {
			t.Fatalf("DefragOneBlock: %v", err)
		}
		relocated += res.RecordsRelocated + res.DeltasRelocated
	}
	if relocated == 0 {
		t.Fatalf("defrag relocated no record")
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock: %v", err)
	}

	active := makeRunData(rng, uint64(clk.NowMS())+200, 1, 256, 0, 0, 256, []int{1024})
	active.Summary = newSummary()
	activeLoc, err := st.WriteRun(active)
	if err != nil {
		t.Fatalf("WriteRun(active): %v", err)
	}
	index[active.RunID] = idxEntry{
		loc: activeLoc,
		gen: 1,
	}
	want[active.RunID] = active.Summary

	fs.Crash(sim.PowerLossDropAll)
	_, rec, err := recoverFresh(t, fs, clk)
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if len(rec.LiveRuns) != len(want) {
		t.Fatalf("Recover found %d live runs, want %d", len(rec.LiveRuns), len(want))
	}
	for runID, s := range want {
		rr, ok := rec.LiveRuns[runID]
		if !ok {
			t.Fatalf("run %s missing after Recover", runID)
		}
		if rr.Loc != index[runID].loc {
			t.Fatalf("run %s Loc = %v, want %v", runID, rr.Loc, index[runID].loc)
		}
		if rr.Summary != s {
			t.Fatalf("run %s Summary after Recover differs from the last one written", runID)
		}
	}
}

// TestSummarySurvivesAppendDelta255SegmentCompaction verifies that
// AppendDelta preserves the caller's Summary when crossing
// MaxSegmentsPerManifest (255) triggers full manifest compaction, as well as
// across subsequent AppendDelta cycles and crash recovery.
func TestSummarySurvivesAppendDelta255SegmentCompaction(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 7311)

	newSummary := func(gen uint32) cold.Summary {
		var s cold.Summary
		copy(s[:], rng.Bytes(cold.SummarySize))
		s[0] |= 1 // guarantee non-zero
		s[1] = byte(gen)
		s[2] = byte(gen >> 8)
		return s
	}

	// Start with a Manifest run (1 Jumbo segment).
	run := makeRunData(rng, uint64(clk.NowMS())+1, 1, 256, 0, 0, 256, []int{300 << 10})
	run.Summary = newSummary(1)
	loc, err := st.WriteRun(run)
	if err != nil {
		t.Fatalf("WriteRun: %v", err)
	}
	if !loc.IsManifest() {
		t.Fatalf("expected Manifest loc, got %v", loc)
	}

	// Run 255 AppendDelta cycles so the 255th delta triggers 255-segment
	// compaction (1 initial Jumbo + 254 deltas = 255 segments; delta 255 compacts).
	var lastSummary cold.Summary
	var gen uint32 = 1
	appendOne := func(store *cold.Store, i int) {
		t.Helper()
		gen++
		lastSummary = newSummary(gen)
		step := cold.ColdStep{
			ID:         fmt.Sprintf("delta-%03d", i),
			Data:       rng.Bytes(512),
			StackIndex: uint16(i + 1),
		}
		var aErr error
		loc, aErr = store.AppendDelta(loc, gen, rng.Bytes(256), nil, []cold.ColdStep{step}, lastSummary)
		if aErr != nil {
			t.Fatalf("AppendDelta(%d, gen=%d): %v", i, gen, aErr)
		}
	}

	for i := 0; i < cold.MaxSegmentsPerManifest; i++ {
		appendOne(st, i)
	}

	// Crash and Recover immediately after the compaction delta so a zeroed
	// Summary on compaction cannot be masked by later incremental deltas.
	fs.Crash(sim.PowerLossDropAll)
	st2, rec1, err := recoverFresh(t, fs, clk)
	if err != nil {
		t.Fatalf("Recover after compaction: %v", err)
	}
	rr1, ok := rec1.LiveRuns[run.RunID]
	if !ok {
		t.Fatalf("run %s missing after compaction Recover", run.RunID)
	}
	if rr1.Generation != gen || rr1.Loc != loc {
		t.Fatalf("after compaction Recover got (gen=%d, loc=%v), want (gen=%d, loc=%v)", rr1.Generation, rr1.Loc, gen, loc)
	}
	if rr1.Summary != lastSummary {
		t.Fatalf("Summary lost during 255-segment compaction: got %x, want %x", rr1.Summary, lastSummary)
	}

	// Continue to 260 total AppendDelta cycles and verify Summary survives again.
	for i := cold.MaxSegmentsPerManifest; i < 260; i++ {
		appendOne(st2, i)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("Close st2: %v", err)
	}
	fs.Crash(sim.PowerLossDropAll)

	_, rec2, err := recoverFresh(t, fs, clk)
	if err != nil {
		t.Fatalf("Recover after 260 deltas: %v", err)
	}
	rr2, ok := rec2.LiveRuns[run.RunID]
	if !ok {
		t.Fatalf("run %s missing after 260-delta Recover", run.RunID)
	}
	if rr2.Generation != gen || rr2.Loc != loc {
		t.Fatalf("after 260-delta Recover got (gen=%d, loc=%v), want (gen=%d, loc=%v)", rr2.Generation, rr2.Loc, gen, loc)
	}
	if rr2.Summary != lastSummary {
		t.Fatalf("Summary after 260 deltas: got %x, want %x", rr2.Summary, lastSummary)
	}
}
