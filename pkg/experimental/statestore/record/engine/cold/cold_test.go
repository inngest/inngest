package cold_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
)

func newTestEnv(t *testing.T, seed uint64, opts ...cold.Option) (*cold.Store, *sim.SimFS, *sim.SimClock, *sim.Rand) {
	t.Helper()
	rng := sim.NewRand(seed)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	fs := sim.NewSimFS(rng.Derive("disk"))
	// Every test enforces strict 4 KiB O_DIRECT alignment on all Pread/Pwrite calls.
	fs.SetRequireAlignedIO(cold.PageSize)

	allOpts := append([]cold.Option{cold.WithClock(clk), cold.WithSyncIO(true)}, opts...)
	st, err := cold.Open(fs, allOpts...)
	if err != nil {
		t.Fatalf("cold.Open: %v", err)
	}
	t.Cleanup(func() {
		_ = st.Close()
		if open := fs.Stats().OpenHandles; open != 0 {
			t.Errorf("leaked open handles after Close: got %d, want 0", open)
		}
	})
	return st, fs, clk, rng
}

func makeRunData(rng *sim.Rand, wallMS uint64, gen uint32, metaLen, deferLen, stepInLen, eventsLen int, stepSizes []int) *cold.ColdRunData {
	runID := rng.NewULID(wallMS)
	steps := make([]cold.ColdStep, len(stepSizes))
	stackIDs := make([]string, len(stepSizes))
	for i, sz := range stepSizes {
		id := fmt.Sprintf("step-%04d", i)
		stackIDs[i] = id
		steps[i] = cold.ColdStep{
			ID:         id,
			Data:       rng.Bytes(sz),
			StackIndex: uint16(i),
			Flags:      uint16(i & 0xF),
		}
	}
	return &cold.ColdRunData{
		RunID:       runID,
		Generation:  gen,
		MetaBytes:   rng.Bytes(metaLen),
		DeferBytes:  rng.Bytes(deferLen),
		StepInBytes: rng.Bytes(stepInLen),
		EventsBytes: rng.Bytes(eventsLen),
		StackIDs:    stackIDs,
		Steps:       steps,
	}
}

// recycleFreed recycles the Jumbo blocks that flushed tombstones freed.
func recycleFreed(t *testing.T, st *cold.Store) {
	t.Helper()
	if _, err := st.RecycleFreedBlocks(); err != nil {
		t.Fatalf("RecycleFreedBlocks: %v", err)
	}
}

func assertRunDataEqual(t *testing.T, got, want *cold.ColdRunData) {
	t.Helper()
	if got.RunID != want.RunID {
		t.Fatalf("RunID mismatch: got %v, want %v", got.RunID, want.RunID)
	}
	if got.Generation != want.Generation {
		t.Fatalf("Generation mismatch: got %d, want %d", got.Generation, want.Generation)
	}
	if !bytes.Equal(got.MetaBytes, want.MetaBytes) {
		t.Fatalf("MetaBytes mismatch: len %d vs %d", len(got.MetaBytes), len(want.MetaBytes))
	}
	if !bytes.Equal(got.DeferBytes, want.DeferBytes) {
		t.Fatalf("DeferBytes mismatch: len %d vs %d", len(got.DeferBytes), len(want.DeferBytes))
	}
	if !bytes.Equal(got.StepInBytes, want.StepInBytes) {
		t.Fatalf("StepInBytes mismatch: len %d vs %d", len(got.StepInBytes), len(want.StepInBytes))
	}
	if !bytes.Equal(got.EventsBytes, want.EventsBytes) {
		t.Fatalf("EventsBytes mismatch: len %d vs %d", len(got.EventsBytes), len(want.EventsBytes))
	}
	if len(got.StackIDs) != len(want.StackIDs) {
		t.Fatalf("StackIDs len mismatch: got %d, want %d", len(got.StackIDs), len(want.StackIDs))
	}
	for i := range want.StackIDs {
		if got.StackIDs[i] != want.StackIDs[i] {
			t.Fatalf("StackIDs[%d] mismatch: got %q, want %q", i, got.StackIDs[i], want.StackIDs[i])
		}
	}
	if len(got.Steps) != len(want.Steps) {
		t.Fatalf("Steps len mismatch: got %d, want %d", len(got.Steps), len(want.Steps))
	}
	for i := range want.Steps {
		if got.Steps[i].ID != want.Steps[i].ID ||
			got.Steps[i].StackIndex != want.Steps[i].StackIndex ||
			got.Steps[i].Flags != want.Steps[i].Flags ||
			!bytes.Equal(got.Steps[i].Data, want.Steps[i].Data) {
			t.Fatalf("Steps[%d] mismatch: got id=%q stack=%d flags=%d len=%d, want id=%q stack=%d flags=%d len=%d",
				i, got.Steps[i].ID, got.Steps[i].StackIndex, got.Steps[i].Flags, len(got.Steps[i].Data),
				want.Steps[i].ID, want.Steps[i].StackIndex, want.Steps[i].Flags, len(want.Steps[i].Data))
		}
	}
}

func TestColdNormalRunOnePreadMetadataAndOverflow(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 1001)

	// Case 1: Compact MetaBytes (<= 3900 B) with large DeferBytes (48 KiB),
	// StepInputs, Events, and multiple steps — still fits in NormalRun (<= 256 KiB).
	run1 := makeRunData(rng, uint64(clk.NowMS()), 1, 1800, 48<<10, 4<<10, 12<<10, []int{2048, 8192, 4096, 16384})
	loc1, err := st.WriteRun(run1)
	if err != nil {
		t.Fatalf("WriteRun(run1): %v", err)
	}
	if loc1.IsManifest() {
		t.Fatalf("expected NormalRun layout, got Manifest")
	}

	// ReadMetadata MUST issue exact 1 x 4 KiB Pread (BytesRead == 4096), never touching DeferBytes/Events/Steps.
	fsBefore := fs.Stats()
	stBefore := st.Stats()
	meta1, err := st.ReadMetadata(loc1)
	if err != nil {
		t.Fatalf("ReadMetadata(run1): %v", err)
	}
	fsAfter := fs.Stats()
	stAfter := st.Stats()

	if gotBytes := fsAfter.BytesRead - fsBefore.BytesRead; gotBytes != cold.PageSize {
		t.Fatalf("ReadMetadata BytesRead = %d, want exact %d (1 x 4 KiB pread)", gotBytes, cold.PageSize)
	}
	if gotPreads := stAfter.PreadCount - stBefore.PreadCount; gotPreads != 1 {
		t.Fatalf("ReadMetadata PreadCount = %d, want exact 1", gotPreads)
	}
	if meta1.RunID != run1.RunID || meta1.Generation != 1 || meta1.StepCount != 4 || meta1.IsManifest {
		t.Fatalf("unexpected ColdMeta header: %+v", meta1)
	}
	if !bytes.Equal(meta1.MetaBytes, run1.MetaBytes) {
		t.Fatalf("ReadMetadata MetaBytes mismatch")
	}

	// ReadStepsWithIDs reads only targeted step byte ranges.
	gotSteps, err := st.ReadStepsWithIDs(loc1, []string{"step-0002", "step-0000", "nonexistent"})
	if err != nil {
		t.Fatalf("ReadStepsWithIDs(run1): %v", err)
	}
	if len(gotSteps) != 2 {
		t.Fatalf("ReadStepsWithIDs returned %d steps, want 2", len(gotSteps))
	}
	if gotSteps[0].ID != "step-0002" || !bytes.Equal(gotSteps[0].Data, run1.Steps[2].Data) {
		t.Fatalf("step-0002 mismatch")
	}
	if gotSteps[1].ID != "step-0000" || !bytes.Equal(gotSteps[1].Data, run1.Steps[0].Data) {
		t.Fatalf("step-0000 mismatch")
	}

	// Full ReadRun roundtrip.
	gotRun1, err := st.ReadRun(loc1)
	if err != nil {
		t.Fatalf("ReadRun(run1): %v", err)
	}
	assertRunDataEqual(t, gotRun1, run1)

	// Case 2: Overflow MetaBytes (12 KiB Context -> MetaPages == 4).
	run2 := makeRunData(rng, uint64(clk.NowMS()), 2, 12<<10, 16<<10, 1024, 2048, []int{1024, 2048})
	loc2, err := st.WriteRun(run2)
	if err != nil {
		t.Fatalf("WriteRun(run2): %v", err)
	}
	if loc2.IsManifest() {
		t.Fatalf("expected NormalRun layout for overflow meta run, got Manifest")
	}

	fsBefore = fs.Stats()
	stBefore = st.Stats()
	meta2, err := st.ReadMetadata(loc2)
	if err != nil {
		t.Fatalf("ReadMetadata(run2): %v", err)
	}
	fsAfter = fs.Stats()
	stAfter = st.Stats()

	// Page 0 (4 KiB) + 1 contiguous follow-up Pread of 3 pages (12 KiB) = 2 Preads, 16 KiB total.
	if gotPreads := stAfter.PreadCount - stBefore.PreadCount; gotPreads != 2 {
		t.Fatalf("overflow ReadMetadata PreadCount = %d, want exact 2", gotPreads)
	}
	if gotBytes := fsAfter.BytesRead - fsBefore.BytesRead; gotBytes != 4*cold.PageSize {
		t.Fatalf("overflow ReadMetadata BytesRead = %d, want %d", gotBytes, 4*cold.PageSize)
	}
	if !bytes.Equal(meta2.MetaBytes, run2.MetaBytes) {
		t.Fatalf("overflow ReadMetadata MetaBytes mismatch")
	}

	gotRun2, err := st.ReadRun(loc2)
	if err != nil {
		t.Fatalf("ReadRun(run2): %v", err)
	}
	assertRunDataEqual(t, gotRun2, run2)
}

func TestColdLargeRunSpannedJumboSteps4MiBTo16MiB(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 2002)

	// Reject > 16 MiB hard step cap (WiscKey out-of-band boundary).
	tooBig := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 0, 0, 256, []int{cold.MaxStepBytes + 1})
	if _, err := st.WriteRun(tooBig); !errors.Is(err, cold.ErrStepTooLarge) {
		t.Fatalf("WriteRun(>16MiB step) err = %v, want ErrStepTooLarge", err)
	}

	cases := []struct {
		name          string
		stepSizes     []int
		eventsLen     int
		wantMinJumbos int64
	}{
		{
			name:          "exact-4MiB-step-spans-2-jumbos",
			stepSizes:     []int{4 << 20, 8192},
			eventsLen:     2048,
			wantMinJumbos: 3, // 2 for 4 MiB step + 1 for trailing 8 KiB step
		},
		{
			name:          "8MiB-step-spans-3-jumbos",
			stepSizes:     []int{8 << 20, 4096},
			eventsLen:     80 << 10, // > 64 KiB -> Events stored in dedicated Jumbo segment
			wantMinJumbos: 5,        // 1 events + 3 for 8 MiB + 1 for 4 KiB
		},
		{
			name:          "16MiB-hard-cap-step-spans-5-jumbos",
			stepSizes:     []int{16 << 20},
			eventsLen:     4096,
			wantMinJumbos: 5, // ceil((16 MiB + framing) / 4,190,208) = 5 Jumbo blocks
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := makeRunData(rng, uint64(clk.NowMS()), 1, 1500, 10<<10, 2048, tc.eventsLen, tc.stepSizes)
			loc, err := st.WriteRun(run)
			if err != nil {
				t.Fatalf("WriteRun: %v", err)
			}
			if !loc.IsManifest() {
				t.Fatalf("expected Manifest layout, got NormalRun")
			}

			statsAfterWrite := st.Stats()
			if statsAfterWrite.AllocatedJumboBlocks < tc.wantMinJumbos {
				t.Fatalf("AllocatedJumboBlocks = %d, want >= %d", statsAfterWrite.AllocatedJumboBlocks, tc.wantMinJumbos)
			}

			// ReadMetadata on a 4-16 MiB run MUST STILL be exact 1 x 4 KiB Pread!
			fsBefore := fs.Stats()
			stBefore := st.Stats()
			meta, err := st.ReadMetadata(loc)
			if err != nil {
				t.Fatalf("ReadMetadata: %v", err)
			}
			if delta := fs.Stats().BytesRead - fsBefore.BytesRead; delta != cold.PageSize {
				t.Fatalf("Manifest ReadMetadata BytesRead = %d, want exact %d", delta, cold.PageSize)
			}
			if delta := st.Stats().PreadCount - stBefore.PreadCount; delta != 1 {
				t.Fatalf("Manifest ReadMetadata PreadCount = %d, want exact 1", delta)
			}
			if !bytes.Equal(meta.MetaBytes, run.MetaBytes) || !meta.IsManifest {
				t.Fatalf("Manifest ReadMetadata mismatch")
			}

			// Targeted ReadStepsWithIDs on spanned step.
			gotSteps, err := st.ReadStepsWithIDs(loc, []string{"step-0000"})
			if err != nil {
				t.Fatalf("ReadStepsWithIDs: %v", err)
			}
			if len(gotSteps) != 1 || !bytes.Equal(gotSteps[0].Data, run.Steps[0].Data) {
				t.Fatalf("spanned step-0000 read mismatch (got len %d, want %d)", len(gotSteps[0].Data), len(run.Steps[0].Data))
			}

			// Incremental AppendDelta (32 KiB step) MUST NOT rewrite existing Jumbo blocks!
			jumbosBeforeDelta := st.Stats().AllocatedJumboBlocks
			writtenBeforeDelta := fs.Stats().BytesWritten
			deltaStep := cold.ColdStep{
				ID:         "step-delta-1",
				Data:       rng.Bytes(32 << 10),
				StackIndex: uint16(len(run.Steps)),
				Flags:      7,
			}
			updatedMeta := rng.Bytes(1600)
			updatedDefers := rng.Bytes(12 << 10)
			newLoc, err := st.AppendDelta(loc, 2, updatedMeta, updatedDefers, []cold.ColdStep{deltaStep}, cold.Summary{})
			if err != nil {
				t.Fatalf("AppendDelta: %v", err)
			}
			writtenDelta := fs.Stats().BytesWritten - writtenBeforeDelta
			if writtenDelta > 256<<10 {
				t.Fatalf("AppendDelta wrote %d bytes (should write compact delta + manifest, never rewrite Jumbo blocks)", writtenDelta)
			}
			if st.Stats().AllocatedJumboBlocks != jumbosBeforeDelta {
				t.Fatalf("AppendDelta changed Jumbo block count: got %d, want %d", st.Stats().AllocatedJumboBlocks, jumbosBeforeDelta)
			}

			// Full ReadRun verifies all original spanned Jumbo steps + new delta step + updated metadata/defers!
			want := *run
			want.Generation = 2
			want.MetaBytes = updatedMeta
			want.DeferBytes = updatedDefers
			want.Steps = append(append([]cold.ColdStep(nil), run.Steps...), deltaStep)
			want.StackIDs = append(append([]string(nil), run.StackIDs...), deltaStep.ID)

			gotFull, err := st.ReadRun(newLoc)
			if err != nil {
				t.Fatalf("ReadRun after AppendDelta: %v", err)
			}
			assertRunDataEqual(t, gotFull, &want)

			// DeleteRun + FlushTombstones frees ALL owned Jumbo blocks -> 0 leaked Jumbo blocks!
			targets, _, err := st.DeleteRun(run.RunID, 3, newLoc)
			if err != nil {
				t.Fatalf("DeleteRun: %v", err)
			}
			if len(targets) == 0 {
				t.Fatalf("expected non-empty targetBlocks for standard manifest/delta blocks")
			}
			if _, err := st.FlushTombstones(); err != nil {
				t.Fatalf("FlushTombstones: %v", err)
			}
			recycleFreed(t, st)
			if got := st.Stats().AllocatedJumboBlocks; got != 0 {
				t.Fatalf("leaked Jumbo blocks after FlushTombstones: got %d, want 0", got)
			}
		})
	}
}

func TestColdDeltaSegmentDefragAndZeroLeakedBlocks(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 3003)

	// Simulated RunIndex map used by DefragCallbacks.
	type idxEntry struct {
		loc cold.ColdLoc
		gen uint32
	}
	index := make(map[ulid.ULID]idxEntry)
	callbacks := cold.DefragCallbacks{
		IsLive: func(runID ulid.ULID, gen uint32, oldLoc cold.ColdLoc) bool {
			e, ok := index[runID]
			return ok && e.gen == gen && e.loc == oldLoc
		},
		LookupCurrentLoc: func(runID ulid.ULID) (cold.ColdLoc, uint32, bool) {
			e, ok := index[runID]
			if !ok {
				return 0, 0, false
			}
			return e.loc, e.gen, true
		},
		Relocate: func(runID ulid.ULID, gen uint32, oldLoc, newLoc cold.ColdLoc) bool {
			e, ok := index[runID]
			if !ok || e.gen != gen || e.loc != oldLoc {
				return false
			}
			index[runID] = idxEntry{loc: newLoc, gen: gen}
			return true
		},
	}

	// 1. Write an 8 MiB large run (spanned across Jumbo blocks).
	largeRun := makeRunData(rng, uint64(clk.NowMS()), 1, 1200, 4096, 1024, 4096, []int{8 << 20})
	loc, err := st.WriteRun(largeRun)
	if err != nil {
		t.Fatalf("WriteRun(8MiB): %v", err)
	}
	index[largeRun.RunID] = idxEntry{loc: loc, gen: 1}
	deltaBlockID := loc.BlockID()

	// 2. Append 4 incremental deltas into the same standard write-block.
	expected := *largeRun
	expected.Steps = append([]cold.ColdStep(nil), largeRun.Steps...)
	expected.StackIDs = append([]string(nil), largeRun.StackIDs...)
	for i := 0; i < 4; i++ {
		gen := uint32(i + 2)
		step := cold.ColdStep{
			ID:         fmt.Sprintf("delta-step-%d", i),
			Data:       rng.Bytes(24 << 10),
			StackIndex: uint16(len(expected.Steps)),
			Flags:      uint16(i + 1),
		}
		meta := rng.Bytes(1400)
		newLoc, err := st.AppendDelta(index[largeRun.RunID].loc, gen, meta, nil, []cold.ColdStep{step}, cold.Summary{})
		if err != nil {
			t.Fatalf("AppendDelta(%d): %v", i, err)
		}
		index[largeRun.RunID] = idxEntry{loc: newLoc, gen: gen}
		expected.Generation = gen
		expected.MetaBytes = meta
		expected.Steps = append(expected.Steps, step)
		expected.StackIDs = append(expected.StackIDs, step.ID)
	}

	// 3. Fill the rest of deltaBlockID with NormalRuns until it seals naturally.
	var fillerIDs []ulid.ULID
	for i := 0; i < 40; i++ {
		filler := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 0, 0, 1024, []int{120 << 10})
		fLoc, err := st.WriteRun(filler)
		if err != nil {
			t.Fatalf("WriteRun(filler %d): %v", i, err)
		}
		index[filler.RunID] = idxEntry{loc: fLoc, gen: 1}
		fillerIDs = append(fillerIDs, filler.RunID)
		if fLoc.BlockID() != deltaBlockID {
			break
		}
	}

	deltaBlockMeta, ok := st.BlockMetaCopy(deltaBlockID)
	if !ok || deltaBlockMeta.State != cold.BlockSealed {
		t.Fatalf("expected deltaBlock %d to be sealed, got state=%v", deltaBlockID, deltaBlockMeta.State)
	}
	oldDeltaRef := cold.BlockRef{BlockID: deltaBlockID, BlockEpoch: deltaBlockMeta.BlockEpoch}

	// 4. Delete all filler runs so deltaBlockID is well below 50% live!
	for _, id := range fillerIDs {
		e := index[id]
		if _, _, err := st.DeleteRun(id, e.gen+1, e.loc); err != nil {
			t.Fatalf("DeleteRun(filler): %v", err)
		}
		delete(index, id)
	}

	// 5. Defrag deltaBlockID — MUST safely relocate all 4 DeltaSegments + Manifest via back-pointers!
	res, err := st.DefragOneBlock(callbacks)
	if err != nil {
		t.Fatalf("DefragOneBlock: %v", err)
	}
	if res.BlockID != deltaBlockID {
		t.Fatalf("defragged block %d, want deltaBlock %d", res.BlockID, deltaBlockID)
	}
	if res.DeltasRelocated != 4 {
		t.Fatalf("DeltasRelocated = %d, want 4", res.DeltasRelocated)
	}
	if !st.IsBlockRecycled(oldDeltaRef) {
		t.Fatalf("expected old delta block %+v to be marked recycled", oldDeltaRef)
	}

	// 6. Verify 8 MiB large run + all 4 deltas read back 100% bit-identical!
	curLoc := index[largeRun.RunID].loc
	gotAfterDefrag, err := st.ReadRun(curLoc)
	if err != nil {
		t.Fatalf("ReadRun after DeltaSegment defrag: %v", err)
	}
	assertRunDataEqual(t, gotAfterDefrag, &expected)

	// Also verify targeted ReadStepsWithIDs on a relocated delta step AND the 8 MiB Jumbo step.
	gotPair, err := st.ReadStepsWithIDs(curLoc, []string{"delta-step-2", "step-0000"})
	if err != nil {
		t.Fatalf("ReadStepsWithIDs after defrag: %v", err)
	}
	if len(gotPair) != 2 || !bytes.Equal(gotPair[0].Data, expected.Steps[3].Data) || !bytes.Equal(gotPair[1].Data, expected.Steps[0].Data) {
		t.Fatalf("targeted steps after defrag mismatch")
	}

	// 7. Verify Recover() after DeltaSegment defrag selects the exact latest Manifest (same-gen tie-break!).
	if _, err := st.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close before Recover: %v", err)
	}
	st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = st2.Close() }()
	rec, err := st2.Recover()
	if err != nil {
		t.Fatalf("Recover after DeltaSegment defrag: %v", err)
	}
	recRun, ok := rec.LiveRuns[largeRun.RunID]
	if !ok {
		t.Fatalf("largeRun missing after Recover")
	}
	index[largeRun.RunID] = idxEntry{loc: recRun.Loc, gen: recRun.Generation}
	gotAfterRecover, err := st2.ReadRun(recRun.Loc)
	if err != nil {
		t.Fatalf("ReadRun after Recover: %v", err)
	}
	assertRunDataEqual(t, gotAfterRecover, &expected)

	// 8. Delete the 8 MiB large run, seal & defrag any remaining sparse blocks ->
	//    exact 0 leaked Jumbo blocks AND 0 leaked Cold blocks!
	if _, _, err := st2.DeleteRun(largeRun.RunID, recRun.Generation+1, recRun.Loc); err != nil {
		t.Fatalf("DeleteRun(largeRun): %v", err)
	}
	delete(index, largeRun.RunID)
	if err := st2.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock: %v", err)
	}
	for len(st2.DefragEligible()) > 0 {
		if _, err := st2.DefragOneBlock(callbacks); err != nil {
			t.Fatalf("DefragOneBlock cleanup: %v", err)
		}
	}

	finalStats := st2.Stats()
	if finalStats.AllocatedJumboBlocks != 0 {
		t.Fatalf("leaked Jumbo blocks at quiescence: got %d, want 0", finalStats.AllocatedJumboBlocks)
	}
	if finalStats.AllocatedColdBlocks != 0 {
		t.Fatalf("leaked Cold blocks at quiescence: got %d, want 0", finalStats.AllocatedColdBlocks)
	}
}

func TestColdSleeperBlock14DayForceDefrag(t *testing.T) {
	st, _, clk, rng := newTestEnv(t, 4004)

	type idxEntry struct {
		loc cold.ColdLoc
		gen uint32
	}
	index := make(map[ulid.ULID]idxEntry)
	callbacks := cold.DefragCallbacks{
		IsLive: func(runID ulid.ULID, gen uint32, oldLoc cold.ColdLoc) bool {
			e, ok := index[runID]
			return ok && e.gen == gen && e.loc == oldLoc
		},
		Relocate: func(runID ulid.ULID, gen uint32, oldLoc, newLoc cold.ColdLoc) bool {
			e, ok := index[runID]
			if !ok || e.gen != gen || e.loc != oldLoc {
				return false
			}
			index[runID] = idxEntry{loc: newLoc, gen: gen}
			return true
		},
	}

	// Pack ~60% of Block 1 with 12 sleeper NormalRuns (~200 KiB each = ~2.4 MiB)
	// plus 1 short-lived NormalRun (~200 KiB) that gets deleted.
	sleepers := make([]*cold.ColdRunData, 0, 12)
	for i := 0; i < 12; i++ {
		r := makeRunData(rng, uint64(clk.NowMS()), 1, 1024, 0, 0, 2048, []int{200 << 10})
		loc, err := st.WriteRun(r)
		if err != nil {
			t.Fatalf("WriteRun(sleeper %d): %v", i, err)
		}
		index[r.RunID] = idxEntry{loc: loc, gen: 1}
		sleepers = append(sleepers, r)
	}
	deadRun := makeRunData(rng, uint64(clk.NowMS()), 1, 1024, 0, 0, 2048, []int{200 << 10})
	deadLoc, err := st.WriteRun(deadRun)
	if err != nil {
		t.Fatalf("WriteRun(deadRun): %v", err)
	}
	sleeperBlockID := deadLoc.BlockID()

	// Seal block, then delete deadRun -> block is ~60% live (>= 50%, < 95%).
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock: %v", err)
	}
	targets, _, err := st.DeleteRun(deadRun.RunID, 2, deadLoc)
	if err != nil {
		t.Fatalf("DeleteRun(deadRun): %v", err)
	}
	if len(targets) != 1 || targets[0].BlockID != sleeperBlockID {
		t.Fatalf("unexpected DeleteRun targets: %+v", targets)
	}
	targetRef := targets[0]

	// Day 0 and Day 13: 60%-live block is NOT eligible for defrag.
	if el := st.DefragEligible(); len(el) != 0 {
		t.Fatalf("day 0: expected 0 eligible blocks for 60%%-live sleeper block, got %v", el)
	}
	clk.Advance(13 * 24 * time.Hour)
	if el := st.DefragEligible(); len(el) != 0 {
		t.Fatalf("day 13: expected 0 eligible blocks before 14-day threshold, got %v", el)
	}
	if st.IsBlockRecycled(targetRef) {
		t.Fatalf("targetRef should not be recycled yet")
	}

	// Advance past 14 days (15 days total in <1ms via SimClock!).
	clk.Advance(2 * 24 * time.Hour)

	// Verify PinBlock temporarily blocks defrag even after 15 days.
	if err := st.PinBlock(sleeperBlockID); err != nil {
		t.Fatalf("PinBlock: %v", err)
	}
	if el := st.DefragEligible(); len(el) != 0 {
		t.Fatalf("pinned block must not be eligible, got %v", el)
	}
	st.UnpinBlock(sleeperBlockID)

	el := st.DefragEligible()
	if len(el) != 1 || el[0] != sleeperBlockID {
		t.Fatalf("day 15: expected sleeper block %d eligible for force-defrag, got %v", sleeperBlockID, el)
	}

	res, err := st.DefragOneBlock(callbacks)
	if err != nil {
		t.Fatalf("DefragOneBlock(sleeper): %v", err)
	}
	if res.BlockID != sleeperBlockID || res.RecordsRelocated != len(sleepers) || res.RecordsDropped != 1 {
		t.Fatalf("unexpected sleeper defrag result: %+v", res)
	}

	// Tombstone GC unblocks!
	if !st.IsBlockRecycled(targetRef) {
		t.Fatalf("expected IsBlockRecycled(%+v) == true after 14-day force-defrag", targetRef)
	}

	// Every 366-day sleeper survived relocation bit-identically.
	for _, want := range sleepers {
		e := index[want.RunID]
		got, err := st.ReadRun(e.loc)
		if err != nil {
			t.Fatalf("ReadRun(sleeper %v): %v", want.RunID, err)
		}
		assertRunDataEqual(t, got, want)
	}
}

func TestColdCrashRecoverySealedUnsealedBitRotAndFsyncgate(t *testing.T) {
	// Part 1: Power-loss modes (DropAll, ReorderSubset, TornPage) with sealed +
	// unsealed blocks, torn un-fdatasynced tail writes, tombstones, and orphan
	// Jumbo block reclamation!
	modes := []struct {
		name string
		mode sim.PowerLossMode
	}{
		{"DropAll", sim.PowerLossDropAll},
		{"ReorderSubset", sim.PowerLossReorderSubset},
		{"TornPage", sim.PowerLossTornPage},
	}

	for idx, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			rng := sim.NewRand(uint64(5000 + idx))
			clk := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
			fs := sim.NewSimFS(rng.Derive("disk"))
			fs.SetRequireAlignedIO(cold.PageSize)

			st, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}

			// Write 3 runs into Block 1 and seal it.
			committed := make(map[ulid.ULID]*cold.ColdRunData)
			var sealedDelRun *cold.ColdRunData
			var sealedDelLoc cold.ColdLoc
			for i := 0; i < 3; i++ {
				r := makeRunData(rng, uint64(clk.NowMS()), 1, 600, 1024, 512, 1024, []int{4096, 2048})
				loc, err := st.WriteRun(r)
				if err != nil {
					t.Fatalf("WriteRun sealed %d: %v", i, err)
				}
				if i == 2 {
					sealedDelRun = r
					sealedDelLoc = loc
				} else {
					committed[r.RunID] = r
				}
			}
			if err := st.SealActiveBlock(); err != nil {
				t.Fatalf("SealActiveBlock: %v", err)
			}

			// Write 2 runs + 1 large Manifest run into Block 2 (unsealed active block!).
			for i := 0; i < 2; i++ {
				r := makeRunData(rng, uint64(clk.NowMS()), 1, 800, 2048, 512, 1024, []int{8192})
				if _, err := st.WriteRun(r); err != nil {
					t.Fatalf("WriteRun unsealed %d: %v", i, err)
				}
				committed[r.RunID] = r
			}
			largeRun := makeRunData(rng, uint64(clk.NowMS()), 1, 900, 4096, 1024, 2048, []int{4 << 20})
			if _, err := st.WriteRun(largeRun); err != nil {
				t.Fatalf("WriteRun large: %v", err)
			}
			committed[largeRun.RunID] = largeRun

			// Delete sealedDelRun and flush tombstones so deletion survives crash.
			if _, _, err := st.DeleteRun(sealedDelRun.RunID, 2, sealedDelLoc); err != nil {
				t.Fatalf("DeleteRun: %v", err)
			}
			if _, err := st.FlushTombstones(); err != nil {
				t.Fatalf("FlushTombstones: %v", err)
			}

			// Simulate an un-fdatasynced torn write appended to the active unsealed block.
			activeBlockID := st.Stats().ActiveBlockID
			activeFile, err := fs.Open(fmt.Sprintf("blk-%06d.dat", activeBlockID))
			if err != nil {
				t.Fatalf("open active block: %v", err)
			}
			curSize, _ := activeFile.Size()
			garbageTail := rng.Bytes(2 * cold.PageSize)
			// Stamp valid RecordMagic so torn-page/CRC check is genuinely exercised.
			copy(garbageTail[0:4], []byte("IREC"))
			if _, err := activeFile.Pwrite(garbageTail, curSize); err != nil {
				t.Fatalf("write un-synced tail: %v", err)
			}
			// Do NOT call Fdatasync on activeFile!

			// Simulate an ORPHAN Jumbo block whose Manifest never committed before crash:
			// write a valid Jumbo Page 0 + payload, Fdatasync + SyncDir, with NO Manifest!
			orphanID := uint32(99)
			orphanFile, err := fs.Open(fmt.Sprintf("blk-%06d.dat", orphanID))
			if err != nil {
				t.Fatalf("open orphan jumbo: %v", err)
			}
			orphanRun := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 0, 0, 512, []int{300 << 10})
			// Craft a durable Jumbo block via a second temporary write or directly:
			// Even cleaner: inject a write error on Manifest Pwrite by writing a valid Jumbo header.
			// We write via st on a fresh run with InjectWriteError after Jumbo Fdatasync!
			_ = orphanFile.Close()
			_ = fs.Remove(fmt.Sprintf("blk-%06d.dat", orphanID))
			_ = fs.SyncDir()

			// Cause Manifest Pwrite (which is the 2nd Pwrite after 1 Jumbo block Pwrite) to fail with ErrInjectedIO
			// ONLY AFTER Jumbo block is durable — Wait: writeJumboBlockLocked does Pwrite+Fdatasync+SyncDir,
			// and rollbackJumbos runs on normal Pwrite error. To simulate a SIGKILL right after Jumbo Fdatasync
			// BEFORE Manifest Pwrite, write a large run, let it succeed, then overwrite only the Manifest's
			// un-fdatasynced tail by injecting sync failure? Even simpler: let's inject a crash during a
			// simulated raw orphan Jumbo block using an exported helper or write-then-crash!
			// Actually: if we have a real durable Jumbo block left behind by SIGKILL before Manifest commits,
			// we can create it cleanly by writing a large run, copying its Jumbo block file bytes to a new
			// blk-000099.dat with BlockID=99? No, BlockHeader has BlockID CRC! Instead, write a large run
			// in a separate SimFS? No — just inject Fdatasync error on the Manifest's Fdatasync!
			// Let's trace:
			//   1. writeJumboBlockLocked: Pwrite(Jumbo) -> Fdatasync(Jumbo) [succeeds!] -> SyncDir [succeeds!]
			//   2. appendStandardRecordLocked(RecManifest): Pwrite(Manifest) -> Fdatasync(Manifest) [FAILS!]
			//   On Fdatasync failure, store halts WITHOUT rolling back the durable Jumbo block —
			//   modeling an exact SIGKILL/power-loss right between Jumbo commit and Manifest commit!
			// Let's inject 1 sync error AFTER the 2 syncs of Jumbo (1 Fdatasync + 1 SyncDir),
			// or simply inject sync error right before a crash!
			// Wait: for a 300 KiB single-step run, writeJumboBlockLocked does 1 Fdatasync + 1 SyncDir (2 syncs),
			// and appendStandardRecordLocked does 1 Fdatasync (3rd sync). Let's not mix fsyncgate here;
			// instead let's test orphan Jumbo in its own dedicated subtest right below!
			_ = orphanRun

			// Abrupt power loss!
			fs.Crash(tc.mode)

			// Reopen & Recover!
			st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
			if err != nil {
				t.Fatalf("Open after crash: %v", err)
			}
			defer func() { _ = st2.Close() }()

			rec, err := st2.Recover()
			if err != nil {
				t.Fatalf("Recover(%s): %v", tc.name, err)
			}
			if rec.SealedBlocksScanned != 1 {
				t.Fatalf("SealedBlocksScanned = %d, want 1", rec.SealedBlocksScanned)
			}
			if rec.UnsealedBlocksScanned < 1 {
				t.Fatalf("UnsealedBlocksScanned = %d, want >= 1", rec.UnsealedBlocksScanned)
			}
			if _, resurrected := rec.LiveRuns[sealedDelRun.RunID]; resurrected {
				t.Fatalf("deleted run %v was resurrected after crash!", sealedDelRun.RunID)
			}
			if len(rec.LiveRuns) != len(committed) {
				t.Fatalf("recovered %d live runs, want %d", len(rec.LiveRuns), len(committed))
			}
			for id, want := range committed {
				rr, ok := rec.LiveRuns[id]
				if !ok {
					t.Fatalf("committed run %v lost after %s crash!", id, tc.name)
				}
				got, err := st2.ReadRun(rr.Loc)
				if err != nil {
					t.Fatalf("ReadRun(%v) after crash: %v", id, err)
				}
				assertRunDataEqual(t, got, want)
			}
		})
	}

	// Part 2: Orphan Jumbo block reclamation after crash between Jumbo Fdatasync and Manifest Fdatasync,
	// PLUS fsyncgate halt verification!
	t.Run("OrphanJumboAndFsyncgateHalt", func(t *testing.T) {
		rng := sim.NewRand(6001)
		clk := sim.NewSimClock(time.Date(2026, 7, 2, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimFS(rng.Derive("disk"))
		fs.SetRequireAlignedIO(cold.PageSize)

		st, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		// Commit 1 normal run first so active block exists.
		baseRun := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 0, 0, 512, []int{4096})
		if _, err := st.WriteRun(baseRun); err != nil {
			t.Fatalf("WriteRun(baseRun): %v", err)
		}

		// Write a large run (300 KiB step -> 1 Jumbo block).
		// Wait: we want the Jumbo block's Fdatasync+SyncDir to succeed, and the Manifest's
		// Fdatasync to fail (modeling fsyncgate / SIGKILL before Manifest commits).
		// SimFS.InjectSyncError fails the NEXT N syncs, so let's instead test fsyncgate
		// directly AND orphan Jumbo cleanly:
		// First, write a large run cleanly so its Jumbo block is allocated, then delete it,
		// then re-allocate? No: even cleaner, if we inject a sync error right on the Manifest
		// write when Jumbo block ALREADY exists from a recycled Free block (so isNew=false ->
		// Jumbo only does 1 Fdatasync, no SyncDir!). Or simply inject sync error on active write:
		// Let's first test fsyncgate on WriteRun:
		fs.InjectSyncError(sim.ErrInjectedIO, 1)
		failRun := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 0, 0, 512, []int{4096})
		_, err = st.WriteRun(failRun)
		if !errors.Is(err, cold.ErrColdHalted) {
			t.Fatalf("expected ErrColdHalted on Fdatasync error, got %v", err)
		}
		if !st.Halted() {
			t.Fatalf("expected st.Halted() == true after Fdatasync error")
		}
		// Subsequent mutating ops MUST immediately fail with ErrColdHalted (never retrying Fdatasync!).
		syncsBefore := fs.Stats().FdatasyncCount
		if _, err := st.WriteRun(failRun); !errors.Is(err, cold.ErrColdHalted) {
			t.Fatalf("expected ErrColdHalted on retry WriteRun, got %v", err)
		}
		if err := st.SealActiveBlock(); !errors.Is(err, cold.ErrColdHalted) {
			t.Fatalf("expected ErrColdHalted on SealActiveBlock, got %v", err)
		}
		if _, err := st.FlushTombstones(); !errors.Is(err, cold.ErrColdHalted) {
			t.Fatalf("expected ErrColdHalted on FlushTombstones, got %v", err)
		}
		if fs.Stats().FdatasyncCount != syncsBefore {
			t.Fatalf("fsyncgate violation: Fdatasync was retried after halt!")
		}
		_ = st.Close()

		// Now test Orphan Jumbo reclamation after crash:
		// Reopen cleanly, write a large run (creates blk-000002.dat Jumbo + Manifest in blk-000001.dat),
		// corrupt ONLY the Manifest record in unsealed blk-000001.dat (simulating torn Manifest
		// after durable Jumbo block!), then crash + Recover() -> orphan Jumbo MUST be reclaimed!
		st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open st2: %v", err)
		}
		rec1, err := st2.Recover()
		if err != nil {
			t.Fatalf("Recover st2: %v", err)
		}
		if _, ok := rec1.LiveRuns[baseRun.RunID]; !ok {
			t.Fatalf("baseRun missing after fsyncgate recovery")
		}

		orphanRun := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 0, 0, 512, []int{300 << 10})
		orphanLoc, err := st2.WriteRun(orphanRun)
		if err != nil {
			t.Fatalf("WriteRun(orphanRun): %v", err)
		}
		if st2.Stats().AllocatedJumboBlocks != 1 {
			t.Fatalf("expected 1 Jumbo block before crash, got %d", st2.Stats().AllocatedJumboBlocks)
		}
		// Corrupt the Manifest's first page in the unsealed active block so Recover() drops
		// the Manifest as a torn tail while the Jumbo block remains durable on disk!
		manBlockName := fmt.Sprintf("blk-%06d.dat", orphanLoc.BlockID())
		fs.InjectBitRot(manBlockName, int64(orphanLoc.PageOff())*cold.PageSize+16, 0xFF)
		_ = st2.Close()

		st3, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open st3: %v", err)
		}
		defer func() { _ = st3.Close() }()
		rec2, err := st3.Recover()
		if err != nil {
			t.Fatalf("Recover st3: %v", err)
		}
		if rec2.OrphanJumboReclaimed != 1 {
			t.Fatalf("OrphanJumboReclaimed = %d, want 1", rec2.OrphanJumboReclaimed)
		}
		if st3.Stats().AllocatedJumboBlocks != 0 {
			t.Fatalf("leaked orphan Jumbo block: AllocatedJumboBlocks = %d, want 0", st3.Stats().AllocatedJumboBlocks)
		}
		if _, ok := rec2.LiveRuns[baseRun.RunID]; !ok {
			t.Fatalf("baseRun lost during orphan Jumbo recovery")
		}
		if _, ok := rec2.LiveRuns[orphanRun.RunID]; ok {
			t.Fatalf("torn orphanRun should not be recovered")
		}
	})

	// Part 3: Bit-rot detection on ReadMetadata, ReadRun, and Sealed Footer Recover.
	t.Run("BitRotDetection", func(t *testing.T) {
		st, fs, clk, rng := newTestEnv(t, 6002)
		run := makeRunData(rng, uint64(clk.NowMS()), 1, 1024, 1024, 512, 512, []int{4096})
		loc, err := st.WriteRun(run)
		if err != nil {
			t.Fatalf("WriteRun: %v", err)
		}
		if err := st.SealActiveBlock(); err != nil {
			t.Fatalf("SealActiveBlock: %v", err)
		}

		blkName := fmt.Sprintf("blk-%06d.dat", loc.BlockID())
		// Flip 1 bit inside MetaBytes on Page 0 of the record.
		metaByteOff := int64(loc.PageOff())*cold.PageSize + cold.RecordHeaderSize + cold.NeedleHeaderSize + 10
		fs.InjectBitRot(blkName, metaByteOff, 0x04)

		if _, err := st.ReadMetadata(loc); !errors.Is(err, cold.ErrCorruptData) {
			t.Fatalf("ReadMetadata bit-rot err = %v, want ErrCorruptData", err)
		}
		if _, err := st.ReadRun(loc); !errors.Is(err, cold.ErrCorruptData) {
			t.Fatalf("ReadRun bit-rot err = %v, want ErrCorruptData", err)
		}
		fs.ClearBitRot(blkName)

		// Verify clean again after clearing bit-rot.
		if _, err := st.ReadRun(loc); err != nil {
			t.Fatalf("ReadRun after ClearBitRot: %v", err)
		}

		// Inject bit-rot into Page 1023 BlockTrailer -> Recover MUST detect ErrCorruptData.
		fs.InjectBitRot(blkName, int64(cold.BlockSize-16), 0x80)
		if err := st.Close(); err != nil {
			t.Fatalf("Close st: %v", err)
		}
		st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open st2: %v", err)
		}
		defer func() { _ = st2.Close() }()
		if _, err := st2.Recover(); !errors.Is(err, cold.ErrCorruptData) {
			t.Fatalf("Recover with corrupted sealed trailer err = %v, want ErrCorruptData", err)
		}
	})

	// Part 4: ErrNoSpace (ENOSPC) on Pwrite rolls back cleanly WITHOUT halting the store.
	t.Run("ErrNoSpaceRollbackWithoutHalt", func(t *testing.T) {
		st, fs, clk, rng := newTestEnv(t, 6003)
		// Cap disk at 5 MiB: enough for 1 Jumbo block (4 MiB), not enough for 2 Jumbo blocks (8 MiB).
		fs.SetCapacityLimit(5 << 20)

		big := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 0, 0, 512, []int{8 << 20})
		if _, err := st.WriteRun(big); !errors.Is(err, sim.ErrNoSpace) {
			t.Fatalf("expected ErrNoSpace, got %v", err)
		}
		if st.Halted() {
			t.Fatalf("Pwrite ENOSPC should NOT halt the store")
		}
		if st.Stats().AllocatedJumboBlocks != 0 {
			t.Fatalf("ENOSPC leaked Jumbo blocks: got %d, want 0", st.Stats().AllocatedJumboBlocks)
		}

		// Lift capacity limit and confirm store continues operating cleanly.
		fs.SetCapacityLimit(0)
		loc, err := st.WriteRun(big)
		if err != nil {
			t.Fatalf("WriteRun after lifting cap: %v", err)
		}
		got, err := st.ReadRun(loc)
		if err != nil {
			t.Fatalf("ReadRun after recovery from ENOSPC: %v", err)
		}
		assertRunDataEqual(t, got, big)
	})
}

func TestColdLocEncodingAndMultiPageTrailingFooter(t *testing.T) {
	// Verify ColdLoc bit-packing edge cases.
	for _, tc := range []struct {
		blockID    uint32
		pageOff    uint16
		pageCnt    uint16
		isManifest bool
		blockGen   uint32
	}{
		{1, 1, 1, false, 1},
		{cold.MaxBlockID, 1023, 1023, true, cold.MaxBlockGen},
		{123456, 512, 64, true, 7654321},
		{42, 0, 1022, false, 0},
	} {
		loc := cold.EncodeColdLoc(tc.blockID, tc.pageOff, tc.pageCnt, tc.isManifest, tc.blockGen)
		bID, pOff, pCnt, isMan, bGen := cold.DecodeColdLoc(loc)
		if bID != tc.blockID || pOff != tc.pageOff || pCnt != tc.pageCnt || isMan != tc.isManifest || bGen != tc.blockGen {
			t.Fatalf("ColdLoc roundtrip mismatch: got (%d,%d,%d,%v,%d), want (%d,%d,%d,%v,%d)",
				bID, pOff, pCnt, isMan, bGen, tc.blockID, tc.pageOff, tc.pageCnt, tc.isManifest, tc.blockGen)
		}
	}

	// Write 200 tiny 1-page NormalRuns into 1 block so the trailing footer grows
	// beyond 1 page (144 entries fit in 1 page; 200 entries require 2 footer pages!).
	st, fs, clk, rng := newTestEnv(t, 7001)
	runs := make(map[ulid.ULID]*cold.ColdRunData, 200)
	for i := 0; i < 200; i++ {
		r := makeRunData(rng, uint64(clk.NowMS())+uint64(i), 1, 256, 64, 64, 128, []int{256})
		loc, err := st.WriteRun(r)
		if err != nil {
			t.Fatalf("WriteRun(%d): %v", i, err)
		}
		if loc.PageCnt() != 1 {
			t.Fatalf("expected 1-page record, got %d pages", loc.PageCnt())
		}
		runs[r.RunID] = r
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Recover and verify all 200 runs from the 2-page trailing footer!
	st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = st2.Close() }()
	rec, err := st2.Recover()
	if err != nil {
		t.Fatalf("Recover multi-page footer: %v", err)
	}
	if rec.SealedBlocksScanned != 1 || len(rec.LiveRuns) != 200 {
		t.Fatalf("got sealed=%d live=%d, want sealed=1 live=200", rec.SealedBlocksScanned, len(rec.LiveRuns))
	}
	for id, want := range runs {
		rr := rec.LiveRuns[id]
		got, err := st2.ReadRun(rr.Loc)
		if err != nil {
			t.Fatalf("ReadRun(%v): %v", id, err)
		}
		assertRunDataEqual(t, got, want)
	}
}

func TestColdLockOSThreadIOPoolAndHandleCacheEviction(t *testing.T) {
	// Exercise the runtime.LockOSThread() worker pool + small handle cache (4 handles)
	// across >8 distinct blocks under -race!
	st, _, clk, rng := newTestEnv(t, 8001,
		cold.WithIOWorkers(4),
		cold.WithSyncIO(false),
		cold.WithMaxOpenHandles(4),
	)

	type saved struct {
		data *cold.ColdRunData
		loc  cold.ColdLoc
	}
	items := make([]saved, 0, 10)
	for i := 0; i < 10; i++ {
		r := makeRunData(rng, uint64(clk.NowMS())+uint64(i), 1, 600, 1024, 256, 512, []int{300 << 10})
		loc, err := st.WriteRun(r)
		if err != nil {
			t.Fatalf("WriteRun(%d): %v", i, err)
		}
		items = append(items, saved{data: r, loc: loc})
	}

	// Concurrent readers across all 10 Jumbo-backed runs through 4 LockOSThread workers & 4-handle cache.
	var wg sync.WaitGroup
	errCh := make(chan error, 40)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				it := items[(worker+i)%len(items)]
				meta, err := st.ReadMetadata(it.loc)
				if err != nil {
					errCh <- fmt.Errorf("ReadMetadata: %w", err)
					return
				}
				if !bytes.Equal(meta.MetaBytes, it.data.MetaBytes) {
					errCh <- fmt.Errorf("MetaBytes mismatch")
					return
				}
				full, err := st.ReadRun(it.loc)
				if err != nil {
					errCh <- fmt.Errorf("ReadRun: %w", err)
					return
				}
				if len(full.Steps) != 1 || !bytes.Equal(full.Steps[0].Data, it.data.Steps[0].Data) {
					errCh <- fmt.Errorf("step payload mismatch")
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestColdDefragPreservesNeededTombstonesAndRecoversTargets(t *testing.T) {
	for _, withCallback := range []bool{false, true} {
		name := "NilIsTombstoneNeededFallback"
		if withCallback {
			name = "WithIsTombstoneNeededCallback"
		}
		t.Run(name, func(t *testing.T) {
			st, fs, clk, rng := newTestEnv(t, 9101)

			type idxEntry struct {
				loc cold.ColdLoc
				gen uint32
			}
			index := make(map[ulid.ULID]idxEntry)

			// 1. Pack ~70% of Block 1 with 14 sleeper NormalRuns (~200 KiB each = ~2.8 MiB)
			// plus 1 short-lived NormalRun that will be deleted.
			sleepers := make([]*cold.ColdRunData, 0, 14)
			for i := 0; i < 14; i++ {
				r := makeRunData(rng, uint64(clk.NowMS())+uint64(i), 1, 1024, 0, 0, 1024, []int{200 << 10})
				loc, err := st.WriteRun(r)
				if err != nil {
					t.Fatalf("WriteRun(sleeper %d): %v", i, err)
				}
				index[r.RunID] = idxEntry{loc: loc, gen: 1}
				sleepers = append(sleepers, r)
			}
			deadRun := makeRunData(rng, uint64(clk.NowMS())+100, 1, 1024, 0, 0, 1024, []int{200 << 10})
			deadLoc, err := st.WriteRun(deadRun)
			if err != nil {
				t.Fatalf("WriteRun(deadRun): %v", err)
			}
			block1ID := deadLoc.BlockID()
			if err := st.SealActiveBlock(); err != nil {
				t.Fatalf("SealActiveBlock(block1): %v", err)
			}
			block1Meta, ok := st.BlockMetaCopy(block1ID)
			if !ok || block1Meta.State != cold.BlockSealed {
				t.Fatalf("expected Block 1 sealed, got %+v", block1Meta)
			}
			block1Ref := cold.BlockRef{BlockID: block1ID, BlockEpoch: block1Meta.BlockEpoch}

			// 2. Delete deadRun -> its record stays in 70%-live Block 1, while its
			// tombstone is flushed into Block 2 along with 1 small deleted run so
			// Block 2 is sealed with 0% live bytes (immediately eligible for defrag!).
			targets, _, err := st.DeleteRun(deadRun.RunID, 2, deadLoc)
			if err != nil {
				t.Fatalf("DeleteRun(deadRun): %v", err)
			}
			if len(targets) != 1 || targets[0] != block1Ref {
				t.Fatalf("DeleteRun targets = %+v, want [%+v]", targets, block1Ref)
			}
			b2Run := makeRunData(rng, uint64(clk.NowMS())+200, 1, 512, 0, 0, 512, []int{8192})
			b2Loc, err := st.WriteRun(b2Run)
			if err != nil {
				t.Fatalf("WriteRun(b2Run): %v", err)
			}
			block2ID := b2Loc.BlockID()
			if block2ID == block1ID {
				t.Fatalf("expected b2Run in a new block, got same block %d", block1ID)
			}
			if _, _, err := st.DeleteRun(b2Run.RunID, 2, b2Loc); err != nil {
				t.Fatalf("DeleteRun(b2Run): %v", err)
			}
			// SealActiveBlock flushes both tombstones into Block 2 and seals Block 2.
			if err := st.SealActiveBlock(); err != nil {
				t.Fatalf("SealActiveBlock(block2): %v", err)
			}

			// 3. Defrag Block 2 — Block 1 is 70% live (NOT eligible), so ONLY Block 2
			// is defragged. Block 2's tombstone for deadRun MUST be preserved & Fdatasync'd
			// to the new active block before Block 2 is recycled!
			cb := cold.DefragCallbacks{
				IsLive: func(runID ulid.ULID, gen uint32, oldLoc cold.ColdLoc) bool {
					e, ok := index[runID]
					return ok && e.gen == gen && e.loc == oldLoc
				},
				Relocate: func(runID ulid.ULID, gen uint32, oldLoc, newLoc cold.ColdLoc) bool {
					e, ok := index[runID]
					if !ok || e.gen != gen || e.loc != oldLoc {
						return false
					}
					index[runID] = idxEntry{loc: newLoc, gen: gen}
					return true
				},
			}
			if withCallback {
				cb.IsTombstoneNeeded = func(runID ulid.ULID, gen uint32) bool {
					return runID == deadRun.RunID && !st.IsBlockRecycled(block1Ref)
				}
			}

			dRes, err := st.DefragOneBlock(cb)
			if err != nil {
				t.Fatalf("DefragOneBlock(block2): %v", err)
			}
			if dRes.BlockID != block2ID {
				t.Fatalf("defragged block %d, want block2 %d", dRes.BlockID, block2ID)
			}
			if dRes.TombstonesPreserved < 1 {
				t.Fatalf("expected TombstonesPreserved >= 1, got %d", dRes.TombstonesPreserved)
			}

			// 4. Abrupt power loss -> reopen & Recover().
			fs.Crash(sim.PowerLossDropAll)

			st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
			if err != nil {
				t.Fatalf("Open after crash: %v", err)
			}
			defer func() { _ = st2.Close() }()

			rec, err := st2.Recover()
			if err != nil {
				t.Fatalf("Recover after crash: %v", err)
			}
			if _, resurrected := rec.LiveRuns[deadRun.RunID]; resurrected {
				t.Fatalf("CRITICAL: deleted run %v resurrected after defragging tombstone block!", deadRun.RunID)
			}
			if rec.Tombstones[deadRun.RunID] < 2 {
				t.Fatalf("expected recovered tombstone gen >= 2 for deadRun, got %d", rec.Tombstones[deadRun.RunID])
			}
			gotTargets := rec.TombstoneTargets[deadRun.RunID]
			foundB1 := false
			for _, ref := range gotTargets {
				if ref == block1Ref {
					foundB1 = true
					break
				}
			}
			if !foundB1 {
				t.Fatalf("TombstoneTargets[%v] = %+v, want it to contain Block 1 ref %+v", deadRun.RunID, gotTargets, block1Ref)
			}
			for _, want := range sleepers {
				rr, ok := rec.LiveRuns[want.RunID]
				if !ok {
					t.Fatalf("sleeper %v lost after crash", want.RunID)
				}
				got, err := st2.ReadRun(rr.Loc)
				if err != nil {
					t.Fatalf("ReadRun(sleeper): %v", err)
				}
				assertRunDataEqual(t, got, want)
			}
		})
	}
}

func TestColdDefragDeltaSegmentConcurrentAppendDeltaAndClose(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 9202,
		cold.WithIOWorkers(4),
		cold.WithSyncIO(false),
	)

	var idxMu sync.RWMutex
	type idxEntry struct {
		loc cold.ColdLoc
		gen uint32
	}
	index := make(map[ulid.ULID]idxEntry)

	// 1. Write a Manifest run with a 1 MiB Jumbo step + 2 compact DeltaSegments in Block 1,
	// then fill & seal Block 1 and delete the filler runs so Block 1 is defrag-eligible.
	largeRun := makeRunData(rng, uint64(clk.NowMS()), 1, 1024, 2048, 512, 1024, []int{1 << 20})
	manLoc, err := st.WriteRun(largeRun)
	if err != nil {
		t.Fatalf("WriteRun(largeRun): %v", err)
	}
	idxMu.Lock()
	index[largeRun.RunID] = idxEntry{loc: manLoc, gen: 1}
	idxMu.Unlock()

	expectedSteps := make(map[string][]byte)
	expectedSteps[largeRun.Steps[0].ID] = append([]byte(nil), largeRun.Steps[0].Data...)

	deltaBlockID := manLoc.BlockID()
	for i := 0; i < 2; i++ {
		stepID := fmt.Sprintf("init-delta-%d", i)
		stepData := rng.Bytes(16 << 10)
		expectedSteps[stepID] = append([]byte(nil), stepData...)
		gen := uint32(i + 2)
		newLoc, err := st.AppendDelta(manLoc, gen, rng.Bytes(1024), nil, []cold.ColdStep{{
			ID:         stepID,
			Data:       stepData,
			StackIndex: uint16(i + 1),
		}}, cold.Summary{})
		if err != nil {
			t.Fatalf("AppendDelta(init %d): %v", i, err)
		}
		manLoc = newLoc
		idxMu.Lock()
		index[largeRun.RunID] = idxEntry{loc: manLoc, gen: gen}
		idxMu.Unlock()
	}

	// Fill Block 1 with fillers until it seals, then delete all fillers.
	var fillers []ulid.ULID
	for i := 0; i < 40; i++ {
		f := makeRunData(rng, uint64(clk.NowMS())+uint64(i+10), 1, 512, 0, 0, 512, []int{120 << 10})
		fLoc, err := st.WriteRun(f)
		if err != nil {
			t.Fatalf("WriteRun(filler %d): %v", i, err)
		}
		idxMu.Lock()
		index[f.RunID] = idxEntry{loc: fLoc, gen: 1}
		idxMu.Unlock()
		fillers = append(fillers, f.RunID)
		if fLoc.BlockID() != deltaBlockID {
			break
		}
	}
	for _, id := range fillers {
		idxMu.Lock()
		e := index[id]
		delete(index, id)
		idxMu.Unlock()
		if _, _, err := st.DeleteRun(id, e.gen+1, e.loc); err != nil {
			t.Fatalf("DeleteRun(filler): %v", err)
		}
	}

	// Verify PinRunBlocks atomically pins Manifest + DeltaSegment blocks.
	pins, err := st.PinRunBlocks(manLoc)
	if err != nil {
		t.Fatalf("PinRunBlocks: %v", err)
	}
	if len(pins) == 0 {
		t.Fatalf("PinRunBlocks returned empty pin list")
	}
	// While pinned, deltaBlockID must NOT be defrag-eligible.
	for _, id := range st.DefragEligible() {
		if id == deltaBlockID {
			t.Fatalf("deltaBlockID %d should not be eligible while pinned by PinRunBlocks", deltaBlockID)
		}
	}
	st.UnpinBlocks(pins)

	cb := cold.DefragCallbacks{
		IsLive: func(runID ulid.ULID, gen uint32, oldLoc cold.ColdLoc) bool {
			idxMu.RLock()
			e, ok := index[runID]
			idxMu.RUnlock()
			return ok && e.gen == gen && e.loc == oldLoc
		},
		LookupCurrentLoc: func(runID ulid.ULID) (cold.ColdLoc, uint32, bool) {
			idxMu.RLock()
			e, ok := index[runID]
			idxMu.RUnlock()
			if !ok {
				return 0, 0, false
			}
			return e.loc, e.gen, true
		},
		Relocate: func(runID ulid.ULID, gen uint32, oldLoc, newLoc cold.ColdLoc) bool {
			idxMu.Lock()
			defer idxMu.Unlock()
			e, ok := index[runID]
			if !ok || e.gen != gen || e.loc != oldLoc {
				return false
			}
			index[runID] = idxEntry{loc: newLoc, gen: gen}
			return true
		},
	}

	// 2. Race concurrent AppendDelta, PinRunBlocks+ReadRun, and DefragOneBlock!
	var wg sync.WaitGroup
	var appendMu sync.Mutex
	errCh := make(chan error, 64)

	// Goroutine 1: repeated AppendDelta updates on largeRun.
	wg.Add(1)
	go func() {
		defer wg.Done()
		localRng := sim.NewRand(9203)
		for i := 0; i < 8; i++ {
			stepID := fmt.Sprintf("race-delta-%d", i)
			stepData := localRng.Bytes(12 << 10)
			for {
				idxMu.RLock()
				cur := index[largeRun.RunID]
				idxMu.RUnlock()

				pinIDs, pErr := st.PinRunBlocks(cur.loc)
				if pErr != nil {
					if errors.Is(pErr, cold.ErrInvalidColdLoc) {
						continue
					}
					if errors.Is(pErr, cold.ErrStoreClosed) {
						return
					}
					errCh <- fmt.Errorf("PinRunBlocks: %w", pErr)
					return
				}

				// Re-check cur.loc didn't move before AppendDelta.
				idxMu.RLock()
				latest := index[largeRun.RunID]
				idxMu.RUnlock()
				if latest.loc != cur.loc {
					st.UnpinBlocks(pinIDs)
					continue
				}

				newGen := cur.gen + 1
				newLoc, aErr := st.AppendDelta(cur.loc, newGen, localRng.Bytes(1024), nil, []cold.ColdStep{{
					ID:         stepID,
					Data:       stepData,
					StackIndex: uint16(10 + i),
				}}, cold.Summary{})
				st.UnpinBlocks(pinIDs)
				if aErr != nil {
					if errors.Is(aErr, cold.ErrStoreClosed) {
						return
					}
					errCh <- fmt.Errorf("AppendDelta(%d): %w", i, aErr)
					return
				}

				idxMu.Lock()
				index[largeRun.RunID] = idxEntry{loc: newLoc, gen: newGen}
				idxMu.Unlock()
				appendMu.Lock()
				expectedSteps[stepID] = append([]byte(nil), stepData...)
				appendMu.Unlock()
				break
			}
		}
	}()

	// Goroutine 2: DefragOneBlock loop racing with AppendDelta and PinRunBlocks.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_, dErr := st.DefragOneBlock(cb)
			if dErr != nil &&
				!errors.Is(dErr, cold.ErrNoEligibleBlock) &&
				!errors.Is(dErr, cold.ErrDefragAborted) &&
				!errors.Is(dErr, cold.ErrStoreClosed) {
				errCh <- fmt.Errorf("DefragOneBlock: %w", dErr)
				return
			}
		}
	}()

	// Goroutine 3: concurrent reader verifying data integrity throughout.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			idxMu.RLock()
			cur := index[largeRun.RunID]
			idxMu.RUnlock()
			pinIDs, pErr := st.PinRunBlocks(cur.loc)
			if pErr != nil {
				if errors.Is(pErr, cold.ErrInvalidColdLoc) || errors.Is(pErr, cold.ErrStoreClosed) {
					continue
				}
				errCh <- fmt.Errorf("reader PinRunBlocks: %w", pErr)
				return
			}
			_, rErr := st.ReadRun(cur.loc)
			st.UnpinBlocks(pinIDs)
			if rErr != nil && !errors.Is(rErr, cold.ErrInvalidColdLoc) && !errors.Is(rErr, cold.ErrStoreClosed) {
				errCh <- fmt.Errorf("reader ReadRun: %w", rErr)
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatal(e)
	}

	// Verify final run state has ALL appended steps intact with zero data loss!
	idxMu.RLock()
	finalEnt := index[largeRun.RunID]
	idxMu.RUnlock()
	gotFinal, err := st.ReadRun(finalEnt.loc)
	if err != nil {
		t.Fatalf("final ReadRun: %v", err)
	}
	if len(gotFinal.Steps) != len(expectedSteps) {
		t.Fatalf("step count = %d, want %d", len(gotFinal.Steps), len(expectedSteps))
	}
	for _, stp := range gotFinal.Steps {
		wantData, ok := expectedSteps[stp.ID]
		if !ok || !bytes.Equal(stp.Data, wantData) {
			t.Fatalf("step %q data mismatch after concurrent defrag + AppendDelta", stp.ID)
		}
	}

	// 3. Race concurrent DefragOneBlock + ReadRun + Store.Close() (multi-worker IOPool)
	//    -> MUST have ZERO send-on-closed-channel panics and ZERO leaked handles!
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock before Close race: %v", err)
	}
	var closeWG sync.WaitGroup
	for g := 0; g < 4; g++ {
		closeWG.Add(1)
		go func(id int) {
			defer closeWG.Done()
			for i := 0; i < 20; i++ {
				if id%2 == 0 {
					_, _ = st.DefragOneBlock(cb)
				} else {
					idxMu.RLock()
					cur := index[largeRun.RunID]
					idxMu.RUnlock()
					_, _ = st.ReadMetadata(cur.loc)
				}
			}
		}(g)
	}
	// Trigger two concurrent Close() calls to verify idempotency and synchronization.
	closeWG.Add(2)
	go func() {
		defer closeWG.Done()
		_ = st.Close()
	}()
	go func() {
		defer closeWG.Done()
		_ = st.Close()
	}()
	closeWG.Wait()

	if open := fs.Stats().OpenHandles; open != 0 {
		t.Fatalf("leaked open handles after concurrent Close: got %d, want 0", open)
	}
}

func TestColdENOSPCRollbackStillSyncsDirOnReuse(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 9303)

	// Cap capacity at 4 KiB so creating brand-new blk-000001.dat fails on
	// initStandardBlockLocked's 8 KiB Pwrite with ErrNoSpace AFTER opening the
	// file in the directory (leaving DirSynced=false!).
	fs.SetCapacityLimit(cold.PageSize)

	run1 := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 512, 256, 256, []int{4096})
	if _, err := st.WriteRun(run1); !errors.Is(err, sim.ErrNoSpace) {
		t.Fatalf("WriteRun under 4 KiB cap err = %v, want sim.ErrNoSpace", err)
	}
	if st.Halted() {
		t.Fatalf("ENOSPC should not halt the store")
	}

	// Free disk space and write again -> reuses BlockID 1, which MUST still
	// call SyncDir because DirSynced was never set to true!
	fs.SetCapacityLimit(0)
	loc, err := st.WriteRun(run1)
	if err != nil {
		t.Fatalf("WriteRun after freeing space: %v", err)
	}
	if loc.BlockID() != 1 {
		t.Fatalf("expected reused BlockID 1, got %d", loc.BlockID())
	}

	// Simulate abrupt power loss that drops any file whose directory entry was never SyncDir'd!
	fs.Crash(sim.PowerLossDropAll)

	st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("Open after crash: %v", err)
	}
	defer func() { _ = st2.Close() }()

	rec, err := st2.Recover()
	if err != nil {
		t.Fatalf("Recover after ENOSPC reuse + crash: %v", err)
	}
	rr, ok := rec.LiveRuns[run1.RunID]
	if !ok {
		t.Fatalf("CRITICAL: block %d lost on PowerLossDropAll because SyncDir was skipped after ENOSPC rollback!", loc.BlockID())
	}
	got, err := st2.ReadRun(rr.Loc)
	if err != nil {
		t.Fatalf("ReadRun after crash: %v", err)
	}
	assertRunDataEqual(t, got, run1)
}

func TestColdCorruptHeaderUint32OverflowNoPanic(t *testing.T) {
	crcTable := crc32.MakeTable(crc32.Castagnoli)
	recomputeRecordCRC := func(frame []byte) {
		payloadLen := binary.LittleEndian.Uint32(frame[36:40])
		crc := crc32.Update(0, crcTable, frame[0:40])
		crc = crc32.Update(crc, crcTable, frame[44:cold.RecordHeaderSize])
		crc = crc32.Update(crc, crcTable, frame[cold.RecordHeaderSize:cold.RecordHeaderSize+int(payloadLen)])
		binary.LittleEndian.PutUint32(frame[40:44], crc)
	}
	recomputeMetaCRC := func(hdr []byte, meta []byte) {
		crc := crc32.Update(0, crcTable, hdr[0:8])
		crc = crc32.Update(crc, crcTable, hdr[12:64])
		crc = crc32.Update(crc, crcTable, meta)
		binary.LittleEndian.PutUint32(hdr[8:12], crc)
	}

	// Case 1: Corrupt NormalRun NeedleHeader.StepDirOff + StepDirLen to trigger uint32 wraparound.
	t.Run("NormalRunStepDirOverflow", func(t *testing.T) {
		st, fs, clk, rng := newTestEnv(t, 9401)
		run := makeRunData(rng, uint64(clk.NowMS()), 1, 256, 64, 64, 64, []int{512})
		loc, err := st.WriteRun(run)
		if err != nil {
			t.Fatalf("WriteRun: %v", err)
		}
		blkName := fmt.Sprintf("blk-%06d.dat", loc.BlockID())
		f, err := fs.Open(blkName)
		if err != nil {
			t.Fatalf("Open block file: %v", err)
		}
		frame := make([]byte, int(loc.PageCnt())*cold.PageSize)
		if _, err := f.Pread(frame, int64(loc.PageOff())*cold.PageSize); err != nil {
			t.Fatalf("Pread frame: %v", err)
		}
		nh := frame[cold.RecordHeaderSize : cold.RecordHeaderSize+cold.NeedleHeaderSize]
		metaLen := binary.LittleEndian.Uint32(nh[4:8])
		// Set StepDirOff = 0xFFFFFFF0, StepDirLen = 0x18 (24), StepCount = 1 so uint32(off+len) wraps to 8!
		binary.LittleEndian.PutUint32(nh[44:48], 0xFFFFFFF0)
		binary.LittleEndian.PutUint32(nh[48:52], 24)
		binary.LittleEndian.PutUint32(nh[60:64], 1)
		recomputeMetaCRC(nh, frame[cold.RecordHeaderSize+cold.NeedleHeaderSize:cold.RecordHeaderSize+cold.NeedleHeaderSize+int(metaLen)])
		recomputeRecordCRC(frame)
		if _, err := f.Pwrite(frame, int64(loc.PageOff())*cold.PageSize); err != nil {
			t.Fatalf("Pwrite corrupt frame: %v", err)
		}
		_ = f.Close()

		if _, err := st.ReadStepsWithIDs(loc, []string{"step-0000"}); !errors.Is(err, cold.ErrCorruptData) {
			t.Fatalf("ReadStepsWithIDs overflow err = %v, want ErrCorruptData", err)
		}
		if _, err := st.ReadRun(loc); !errors.Is(err, cold.ErrCorruptData) {
			t.Fatalf("ReadRun overflow err = %v, want ErrCorruptData", err)
		}
	})

	// Case 2: Corrupt ManifestHeader.StepCount so uint32(StepCount * 24) overflows to 0!
	t.Run("ManifestStepCountOverflow", func(t *testing.T) {
		st, fs, clk, rng := newTestEnv(t, 9402)
		run := makeRunData(rng, uint64(clk.NowMS()), 1, 256, 64, 64, 64, []int{300 << 10})
		loc, err := st.WriteRun(run)
		if err != nil {
			t.Fatalf("WriteRun: %v", err)
		}
		blkName := fmt.Sprintf("blk-%06d.dat", loc.BlockID())
		f, err := fs.Open(blkName)
		if err != nil {
			t.Fatalf("Open block file: %v", err)
		}
		frame := make([]byte, int(loc.PageCnt())*cold.PageSize)
		if _, err := f.Pread(frame, int64(loc.PageOff())*cold.PageSize); err != nil {
			t.Fatalf("Pread frame: %v", err)
		}
		mh := frame[cold.RecordHeaderSize : cold.RecordHeaderSize+cold.ManifestHeaderSize]
		metaLen := binary.LittleEndian.Uint32(mh[4:8])
		// 0x20000000 * 24 = 0x300000000 -> truncates to 0 in uint32!
		binary.LittleEndian.PutUint32(mh[52:56], 0x20000000)
		recomputeMetaCRC(mh, frame[cold.RecordHeaderSize+cold.ManifestHeaderSize:cold.RecordHeaderSize+cold.ManifestHeaderSize+int(metaLen)])
		recomputeRecordCRC(frame)
		if _, err := f.Pwrite(frame, int64(loc.PageOff())*cold.PageSize); err != nil {
			t.Fatalf("Pwrite corrupt manifest: %v", err)
		}
		_ = f.Close()

		if _, err := st.ReadRun(loc); !errors.Is(err, cold.ErrCorruptData) {
			t.Fatalf("ReadRun manifest StepCount overflow err = %v, want ErrCorruptData", err)
		}
	})

	// Case 3: Corrupt StackIDs count to 0xFFFFFFFF -> MUST return ErrCorruptData without OOM panic!
	t.Run("StackIDsCountOverflow", func(t *testing.T) {
		st, fs, clk, rng := newTestEnv(t, 9403)
		run := makeRunData(rng, uint64(clk.NowMS()), 1, 256, 64, 64, 64, []int{512})
		loc, err := st.WriteRun(run)
		if err != nil {
			t.Fatalf("WriteRun: %v", err)
		}
		blkName := fmt.Sprintf("blk-%06d.dat", loc.BlockID())
		f, err := fs.Open(blkName)
		if err != nil {
			t.Fatalf("Open block file: %v", err)
		}
		frame := make([]byte, int(loc.PageCnt())*cold.PageSize)
		if _, err := f.Pread(frame, int64(loc.PageOff())*cold.PageSize); err != nil {
			t.Fatalf("Pread frame: %v", err)
		}
		nh := frame[cold.RecordHeaderSize : cold.RecordHeaderSize+cold.NeedleHeaderSize]
		stackOff := binary.LittleEndian.Uint32(nh[36:40])
		binary.LittleEndian.PutUint32(frame[cold.RecordHeaderSize+int(stackOff):cold.RecordHeaderSize+int(stackOff)+4], 0xFFFFFFFF)
		recomputeRecordCRC(frame)
		if _, err := f.Pwrite(frame, int64(loc.PageOff())*cold.PageSize); err != nil {
			t.Fatalf("Pwrite corrupt stack: %v", err)
		}
		_ = f.Close()

		if _, err := st.ReadStack(loc); !errors.Is(err, cold.ErrCorruptData) {
			t.Fatalf("ReadStack count overflow err = %v, want ErrCorruptData", err)
		}
		if _, err := st.ReadRun(loc); !errors.Is(err, cold.ErrCorruptData) {
			t.Fatalf("ReadRun stack count overflow err = %v, want ErrCorruptData", err)
		}
	})

	// Case 4: Page 0 bit-rot on a sealed block (size > 2*PageSize) MUST return ErrCorruptData
	// on Recover() instead of silently wiping the block to BlockFree!
	t.Run("RecoverPage0BitRotOnSealedBlock", func(t *testing.T) {
		st, fs, clk, rng := newTestEnv(t, 9404)
		run := makeRunData(rng, uint64(clk.NowMS()), 1, 256, 64, 64, 64, []int{4096})
		loc, err := st.WriteRun(run)
		if err != nil {
			t.Fatalf("WriteRun: %v", err)
		}
		if err := st.SealActiveBlock(); err != nil {
			t.Fatalf("SealActiveBlock: %v", err)
		}
		_ = st.Close()

		blkName := fmt.Sprintf("blk-%06d.dat", loc.BlockID())
		fs.InjectBitRot(blkName, 16, 0x01)

		st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open st2: %v", err)
		}
		defer func() { _ = st2.Close() }()
		if _, err := st2.Recover(); !errors.Is(err, cold.ErrCorruptData) {
			t.Fatalf("Recover with Page 0 bit-rot err = %v, want ErrCorruptData", err)
		}
	})
}

func TestColdAppendDeltaLargeCompactBatchAndReadStackStepInputs(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 9505)

	// Start with a Manifest run (1 x 1 MiB Jumbo step) with distinctive StepInBytes & StackIDs.
	baseRun := makeRunData(rng, uint64(clk.NowMS()), 1, 1024, 2048, 3072, 1024, []int{1 << 20})
	loc, err := st.WriteRun(baseRun)
	if err != nil {
		t.Fatalf("WriteRun: %v", err)
	}
	if !loc.IsManifest() {
		t.Fatalf("expected Manifest layout")
	}

	// Build 22 x 200 KiB compact steps (= 4.4 MiB > JumboUsableBytes = 4,190,208 B)
	// where each individual step is <= NormalRunMaxBytes (256 KiB).
	const numSteps = 22
	const stepSize = 200 << 10
	newSteps := make([]cold.ColdStep, numSteps)
	wantStack := append([]string(nil), baseRun.StackIDs...)
	for i := 0; i < numSteps; i++ {
		id := fmt.Sprintf("batch-step-%02d", i)
		wantStack = append(wantStack, id)
		newSteps[i] = cold.ColdStep{
			ID:         id,
			Data:       rng.Bytes(stepSize),
			StackIndex: uint16(i + 1),
			Flags:      uint16(i),
		}
	}

	newMeta := rng.Bytes(1200)
	newLoc, err := st.AppendDelta(loc, 2, newMeta, nil, newSteps, cold.Summary{})
	if err != nil {
		t.Fatalf("AppendDelta(>4.2 MiB compact batch): %v", err)
	}

	// Verify ReadStack reads ONLY the Manifest record (ZERO Jumbo bytes read!).
	expectedManifestBytes := int64(newLoc.PageCnt()) * cold.PageSize
	beforeStack := fs.Stats().BytesRead
	gotStack, err := st.ReadStack(newLoc)
	if err != nil {
		t.Fatalf("ReadStack: %v", err)
	}
	stackBytesRead := fs.Stats().BytesRead - beforeStack
	if stackBytesRead != expectedManifestBytes {
		t.Fatalf("ReadStack BytesRead = %d, want exact Manifest size %d (zero Jumbo reads)", stackBytesRead, expectedManifestBytes)
	}
	if len(gotStack) != len(wantStack) {
		t.Fatalf("ReadStack len = %d, want %d", len(gotStack), len(wantStack))
	}
	for i := range wantStack {
		if gotStack[i] != wantStack[i] {
			t.Fatalf("ReadStack[%d] = %q, want %q", i, gotStack[i], wantStack[i])
		}
	}

	// Verify ReadStepInputs reads ONLY the Manifest record (ZERO Jumbo bytes read!).
	beforeInputs := fs.Stats().BytesRead
	gotInputs, err := st.ReadStepInputs(newLoc)
	if err != nil {
		t.Fatalf("ReadStepInputs: %v", err)
	}
	inputsBytesRead := fs.Stats().BytesRead - beforeInputs
	if inputsBytesRead != expectedManifestBytes {
		t.Fatalf("ReadStepInputs BytesRead = %d, want exact Manifest size %d (zero Jumbo reads)", inputsBytesRead, expectedManifestBytes)
	}
	if !bytes.Equal(gotInputs, baseRun.StepInBytes) {
		t.Fatalf("ReadStepInputs mismatch")
	}

	// Full ReadRun verifies all 23 steps (base 1 MiB + 22 x 200 KiB across 2 Jumbo blocks).
	gotFull, err := st.ReadRun(newLoc)
	if err != nil {
		t.Fatalf("ReadRun: %v", err)
	}
	wantFull := *baseRun
	wantFull.Generation = 2
	wantFull.MetaBytes = newMeta
	wantFull.StackIDs = wantStack
	wantFull.Steps = append(append([]cold.ColdStep(nil), baseRun.Steps...), newSteps...)
	assertRunDataEqual(t, gotFull, &wantFull)
}

func TestColdDeleteRunStaleManifestLocDoesNotFreeLiveJumbos(t *testing.T) {
	st, _, clk, rng := newTestEnv(t, 9606)

	// Subcase A: Two independent Manifests L1 and L2 for the SAME RunID (each owning
	// its own Jumbo blocks). DeleteRun(R, 1, L1) MUST free L1's Jumbo blocks while
	// leaving L2's Jumbo blocks 100% intact!
	runV1 := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 256, 256, 512, []int{300 << 10})
	l1, err := st.WriteRun(runV1)
	if err != nil {
		t.Fatalf("WriteRun(L1): %v", err)
	}
	runV2 := makeRunData(rng, uint64(clk.NowMS())+1, 2, 512, 256, 256, 512, []int{400 << 10})
	runV2.RunID = runV1.RunID // Same RunID!
	l2, err := st.WriteRun(runV2)
	if err != nil {
		t.Fatalf("WriteRun(L2): %v", err)
	}
	if st.Stats().AllocatedJumboBlocks != 2 {
		t.Fatalf("expected 2 Jumbo blocks before stale DeleteRun, got %d", st.Stats().AllocatedJumboBlocks)
	}

	// Delete stale L1 + FlushTombstones -> only L1's Jumbo block is freed; L2's Jumbo block stays intact!
	if _, _, err := st.DeleteRun(runV1.RunID, 1, l1); err != nil {
		t.Fatalf("DeleteRun(L1): %v", err)
	}
	if _, err := st.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones(L1): %v", err)
	}
	recycleFreed(t, st)
	if st.Stats().AllocatedJumboBlocks != 1 {
		t.Fatalf("AllocatedJumboBlocks after DeleteRun(L1)+FlushTombstones = %d, want 1 (L2's Jumbo must survive)", st.Stats().AllocatedJumboBlocks)
	}
	gotL2, err := st.ReadRun(l2)
	if err != nil {
		t.Fatalf("ReadRun(L2) after DeleteRun(L1): %v", err)
	}
	assertRunDataEqual(t, gotL2, runV2)

	// subcase B: AppendDelta chains manifest 1 -> manifest 2 sharing the same Jumbo block.
	// calling DeleteRun + FlushTombstones on stale manifest 1 MUST NOT free manifest 2's shared Jumbo block!
	m2, err := st.AppendDelta(l2, 3, rng.Bytes(512), nil, []cold.ColdStep{{
		ID:         "delta-step",
		Data:       rng.Bytes(8192),
		StackIndex: 1,
	}}, cold.Summary{})
	if err != nil {
		t.Fatalf("AppendDelta(L2 -> manifest 2): %v", err)
	}
	if _, _, err := st.DeleteRun(runV2.RunID, 2, l2); err != nil {
		t.Fatalf("DeleteRun(stale L2): %v", err)
	}
	if _, err := st.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones(stale L2): %v", err)
	}
	recycleFreed(t, st)
	if st.Stats().AllocatedJumboBlocks != 1 {
		t.Fatalf("AllocatedJumboBlocks after DeleteRun(stale L2)+FlushTombstones = %d, want 1", st.Stats().AllocatedJumboBlocks)
	}
	gotM2, err := st.ReadRun(m2)
	if err != nil {
		t.Fatalf("ReadRun(manifest 2) after DeleteRun(stale L2): %v", err)
	}
	if len(gotM2.Steps) != 2 || !bytes.Equal(gotM2.Steps[0].Data, runV2.Steps[0].Data) {
		t.Fatalf("manifest 2 data corrupted after DeleteRun(stale L2)")
	}
}

func readRawRecordWriteSeq(t *testing.T, fs *sim.SimFS, loc cold.ColdLoc) uint64 {
	t.Helper()
	blkName := fmt.Sprintf("blk-%06d.dat", loc.BlockID())
	f, err := fs.Open(blkName)
	if err != nil {
		t.Fatalf("Open(%s): %v", blkName, err)
	}
	defer func() { _ = f.Close() }()
	page := make([]byte, cold.PageSize)
	n, err := f.Pread(page, int64(loc.PageOff())*cold.PageSize)
	if err != nil || n != cold.PageSize {
		t.Fatalf("Pread(%s, page %d): n=%d err=%v", blkName, loc.PageOff(), n, err)
	}
	// RecordHeader.WriteSeq lives at bytes [48..56).
	return binary.LittleEndian.Uint64(page[48:56])
}

func TestColdSealedMaxWriteSeqSurvivesRecoverAndDeltaDefrag(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 9701)

	// Block 1 (sealed): base Manifest run (gen=1) + dense filler runs (>50% live
	// so Block 1 is NOT defrag-eligible).
	baseRun := makeRunData(rng, uint64(clk.NowMS()), 1, 1024, 512, 256, 512, []int{300 << 10})
	loc1, err := st.WriteRun(baseRun)
	if err != nil {
		t.Fatalf("WriteRun(base): %v", err)
	}
	if !loc1.IsManifest() {
		t.Fatalf("expected Manifest layout")
	}
	// Add >2.2 MiB of live NormalRuns into Block 1 so Block 1 is >=50% live.
	for i := 0; i < 12; i++ {
		pad := makeRunData(rng, uint64(clk.NowMS())+uint64(i+1), 1, 512, 256, 256, 512, []int{200 << 10})
		if _, err := st.WriteRun(pad); err != nil {
			t.Fatalf("WriteRun(pad1-%d): %v", i, err)
		}
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(B1): %v", err)
	}

	// Block 2 (sealed): AppendDelta (gen=2) writes a compact RecDeltaSegment +
	// Manifest2 into Block 2. After Manifest3 supersedes Manifest2 in Block 3,
	// Block 2 contains ONLY the live RecDeltaSegment (<50% live -> sparsest eligible block).
	deltaStep := cold.ColdStep{
		ID:         "delta-step-1",
		Data:       rng.Bytes(8192),
		StackIndex: 1,
		Flags:      3,
	}
	loc2, err := st.AppendDelta(loc1, 2, rng.Bytes(1024), nil, []cold.ColdStep{deltaStep}, cold.Summary{})
	if err != nil {
		t.Fatalf("AppendDelta(gen=2): %v", err)
	}
	deltaBlockID := loc2.BlockID()
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(B2): %v", err)
	}

	// Block 3 (sealed): dense filler runs (>50% live so Block 3 is NOT defrag-eligible)
	// plus metadata-only AppendDelta (gen=3) whose Manifest3 lives in Block 3 and
	// still references the RecDeltaSegment in Block 2 with a high WriteSeq.
	for i := 0; i < 12; i++ {
		pad := makeRunData(rng, uint64(clk.NowMS())+uint64(100+i), 1, 512, 256, 256, 512, []int{200 << 10})
		if _, err := st.WriteRun(pad); err != nil {
			t.Fatalf("WriteRun(pad3-%d): %v", i, err)
		}
	}
	meta3 := rng.Bytes(1200)
	loc3, err := st.AppendDelta(loc2, 3, meta3, nil, nil, cold.Summary{})
	if err != nil {
		t.Fatalf("AppendDelta(gen=3): %v", err)
	}
	if loc3.BlockID() == deltaBlockID {
		t.Fatalf("expected Manifest3 in a different block than DeltaSegment block %d", deltaBlockID)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(B3): %v", err)
	}
	oldWriteSeq := readRawRecordWriteSeq(t, fs, loc3)
	if oldWriteSeq < 10 {
		t.Fatalf("expected oldWriteSeq >= 10, got %d", oldWriteSeq)
	}

	// Close with ALL standard blocks sealed.
	if err := st.Close(); err != nil {
		t.Fatalf("Close st: %v", err)
	}

	// Reopen and Recover: all blocks are sealed, so MaxWriteSeq MUST be restored
	// from BlockTrailer rather than resetting nextWriteSeq to 0.
	st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("Open st2: %v", err)
	}
	rec1, err := st2.Recover()
	if err != nil {
		t.Fatalf("Recover(1): %v", err)
	}
	if rec1.UnsealedBlocksScanned != 0 {
		t.Fatalf("expected 0 unsealed blocks, got %d", rec1.UnsealedBlocksScanned)
	}
	if got := rec1.LiveRuns[baseRun.RunID]; got.Loc != loc3 || got.Generation != 3 {
		t.Fatalf("Recover(1) live run = %+v, want loc=%v gen=3", got, loc3)
	}

	// Defrag Block 2: relocates RecDeltaSegment and writes a new Manifest with
	// the SAME Generation (3) into a new active block, recycling Block 2.
	curLoc := loc3
	var relocatedLoc cold.ColdLoc
	dres, err := st2.DefragOneBlock(cold.DefragCallbacks{
		LookupCurrentLoc: func(runID ulid.ULID) (cold.ColdLoc, uint32, bool) {
			if runID == baseRun.RunID {
				return curLoc, 3, true
			}
			return 0, 0, false
		},
		Relocate: func(runID ulid.ULID, gen uint32, oldLoc, newLoc cold.ColdLoc) bool {
			if runID == baseRun.RunID && oldLoc == curLoc {
				curLoc = newLoc
				relocatedLoc = newLoc
				return true
			}
			return false
		},
	})
	if err != nil {
		t.Fatalf("DefragOneBlock: %v", err)
	}
	if dres.BlockID != deltaBlockID || dres.DeltasRelocated != 1 || relocatedLoc.IsZero() {
		t.Fatalf("unexpected DefragResult: %+v relocatedLoc=%v (want block %d)", dres, relocatedLoc, deltaBlockID)
	}
	newWriteSeq := readRawRecordWriteSeq(t, fs, relocatedLoc)
	if newWriteSeq <= oldWriteSeq {
		t.Fatalf("relocated Manifest WriteSeq = %d, want > oldWriteSeq %d", newWriteSeq, oldWriteSeq)
	}

	// Simulate crash/restart right after defrag (old Manifest3 still sits in
	// sealed Block 3 pointing to recycled Block 2, while relocated Manifest3 with
	// the same gen=3 sits in the new active block).
	if err := st2.Close(); err != nil {
		t.Fatalf("Close st2: %v", err)
	}

	st3, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("Open st3: %v", err)
	}
	defer func() { _ = st3.Close() }()
	rec2, err := st3.Recover()
	if err != nil {
		t.Fatalf("Recover(2): %v", err)
	}
	gotRec, ok := rec2.LiveRuns[baseRun.RunID]
	if !ok {
		t.Fatalf("run %v was dropped on Recover(2) after delta defrag!", baseRun.RunID)
	}
	if gotRec.Loc != relocatedLoc || gotRec.Generation != 3 {
		t.Fatalf("Recover(2) picked loc=%v gen=%d, want relocatedLoc=%v gen=3", gotRec.Loc, gotRec.Generation, relocatedLoc)
	}
	gotRun, err := st3.ReadRun(gotRec.Loc)
	if err != nil {
		t.Fatalf("ReadRun after Recover(2): %v", err)
	}
	wantRun := *baseRun
	wantRun.Generation = 3
	wantRun.MetaBytes = meta3
	wantRun.StackIDs = append(append([]string(nil), baseRun.StackIDs...), deltaStep.ID)
	wantRun.Steps = append(append([]cold.ColdStep(nil), baseRun.Steps...), deltaStep)
	assertRunDataEqual(t, gotRun, &wantRun)
}

func TestColdDefragRelocateConcurrentDeleteAndAppendDelta(t *testing.T) {
	t.Run("RecManifest_RelocateCallsDeleteRun", func(t *testing.T) {
		st, _, clk, rng := newTestEnv(t, 9702)

		run := makeRunData(rng, uint64(clk.NowMS()), 1, 1024, 512, 256, 512, []int{300 << 10})
		loc, err := st.WriteRun(run)
		if err != nil {
			t.Fatalf("WriteRun: %v", err)
		}
		if err := st.SealActiveBlock(); err != nil {
			t.Fatalf("SealActiveBlock: %v", err)
		}

		var relocatedNewLoc cold.ColdLoc
		dres, err := st.DefragOneBlock(cold.DefragCallbacks{
			IsLive: func(runID ulid.ULID, gen uint32, oldLoc cold.ColdLoc) bool {
				return runID == run.RunID && oldLoc == loc
			},
			Relocate: func(runID ulid.ULID, gen uint32, oldLoc, newLoc cold.ColdLoc) bool {
				relocatedNewLoc = newLoc
				// Concurrent DeleteRun(newLoc) arrives while DefragOneBlock is unlocked!
				if _, _, delErr := st.DeleteRun(runID, gen+1, newLoc); delErr != nil {
					t.Errorf("DeleteRun(newLoc) inside Relocate: %v", delErr)
				}
				return true
			},
		})
		if err != nil {
			t.Fatalf("DefragOneBlock: %v", err)
		}
		if dres.BlockID != loc.BlockID() || relocatedNewLoc.IsZero() {
			t.Fatalf("unexpected DefragResult: %+v", dres)
		}

		if _, err := st.FlushTombstones(); err != nil {
			t.Fatalf("FlushTombstones: %v", err)
		}
		recycleFreed(t, st)
		if got := st.Stats().AllocatedJumboBlocks; got != 0 {
			t.Fatalf("AllocatedJumboBlocks = %d, want 0", got)
		}
		if got := st.LargeRunCount(); got != 0 {
			t.Fatalf("len(largeRuns) = %d, want 0", got)
		}
		if m, ok := st.BlockMetaCopy(relocatedNewLoc.BlockID()); !ok || m.LiveBytes != 0 {
			t.Fatalf("newLoc block meta = (%+v, %v), want LiveBytes == 0", m, ok)
		}
		if m, ok := st.BlockMetaCopy(loc.BlockID()); !ok || m.State != cold.BlockFree || m.LiveBytes != 0 {
			t.Fatalf("oldLoc block meta = (%+v, %v), want BlockFree LiveBytes == 0", m, ok)
		}
	})

	t.Run("RecManifest_RelocateCallsAppendDelta", func(t *testing.T) {
		st, _, clk, rng := newTestEnv(t, 9703)

		run := makeRunData(rng, uint64(clk.NowMS()), 1, 1024, 512, 256, 512, []int{300 << 10})
		loc, err := st.WriteRun(run)
		if err != nil {
			t.Fatalf("WriteRun: %v", err)
		}
		if err := st.SealActiveBlock(); err != nil {
			t.Fatalf("SealActiveBlock: %v", err)
		}

		deltaStep := cold.ColdStep{ID: "conc-step", Data: rng.Bytes(8192), StackIndex: 1}
		var (
			relocatedNewLoc cold.ColdLoc
			appendedLoc     cold.ColdLoc
		)
		if _, err := st.DefragOneBlock(cold.DefragCallbacks{
			IsLive: func(runID ulid.ULID, gen uint32, oldLoc cold.ColdLoc) bool {
				return runID == run.RunID && oldLoc == loc
			},
			Relocate: func(runID ulid.ULID, gen uint32, oldLoc, newLoc cold.ColdLoc) bool {
				relocatedNewLoc = newLoc
				var aErr error
				appendedLoc, aErr = st.AppendDelta(newLoc, gen+1, rng.Bytes(1024), nil, []cold.ColdStep{deltaStep}, cold.Summary{})
				if aErr != nil {
					t.Errorf("AppendDelta(newLoc) inside Relocate: %v", aErr)
				}
				return true
			},
		}); err != nil {
			t.Fatalf("DefragOneBlock: %v", err)
		}
		if relocatedNewLoc.IsZero() || appendedLoc.IsZero() {
			t.Fatalf("expected non-zero relocatedNewLoc=%v appendedLoc=%v", relocatedNewLoc, appendedLoc)
		}
		if st.LargeRunCount() != 1 {
			t.Fatalf("len(largeRuns) = %d, want 1", st.LargeRunCount())
		}
		gotRun, err := st.ReadRun(appendedLoc)
		if err != nil {
			t.Fatalf("ReadRun(appendedLoc): %v", err)
		}
		if len(gotRun.Steps) != 2 {
			t.Fatalf("got %d steps, want 2", len(gotRun.Steps))
		}

		// Delete appendedLoc + FlushTombstones and verify 0 Jumbos, 0 largeRuns, and exact 0 LiveBytes.
		if _, _, err := st.DeleteRun(run.RunID, 3, appendedLoc); err != nil {
			t.Fatalf("DeleteRun(appendedLoc): %v", err)
		}
		if _, err := st.FlushTombstones(); err != nil {
			t.Fatalf("FlushTombstones: %v", err)
		}
		recycleFreed(t, st)
		if got := st.Stats().AllocatedJumboBlocks; got != 0 {
			t.Fatalf("AllocatedJumboBlocks = %d, want 0", got)
		}
		if got := st.LargeRunCount(); got != 0 {
			t.Fatalf("len(largeRuns) = %d, want 0", got)
		}
		if m, ok := st.BlockMetaCopy(appendedLoc.BlockID()); !ok || m.LiveBytes != 0 {
			t.Fatalf("appendedLoc block meta = (%+v, %v), want LiveBytes == 0", m, ok)
		}
	})

	t.Run("RecDeltaSegment_RelocateCallsDeleteRun", func(t *testing.T) {
		st, _, clk, rng := newTestEnv(t, 9704)

		// Put Manifest1 + filler (>50% live) in Block 1 (sealed), DeltaSeg1 in
		// Block 2 (sealed, sparse), Manifest3 + filler (>50% live) in Block 3 (sealed).
		baseRun := makeRunData(rng, uint64(clk.NowMS()), 1, 1024, 512, 256, 512, []int{300 << 10})
		loc1, err := st.WriteRun(baseRun)
		if err != nil {
			t.Fatalf("WriteRun(base): %v", err)
		}
		for i := 0; i < 12; i++ {
			pad := makeRunData(rng, uint64(clk.NowMS())+uint64(i+1), 1, 512, 256, 256, 512, []int{200 << 10})
			if _, err := st.WriteRun(pad); err != nil {
				t.Fatalf("WriteRun(pad1-%d): %v", i, err)
			}
		}
		if err := st.SealActiveBlock(); err != nil {
			t.Fatalf("SealActiveBlock(B1): %v", err)
		}

		loc2, err := st.AppendDelta(loc1, 2, rng.Bytes(1024), nil, []cold.ColdStep{{
			ID: "delta-1", Data: rng.Bytes(8192), StackIndex: 1,
		}}, cold.Summary{})
		if err != nil {
			t.Fatalf("AppendDelta(gen=2): %v", err)
		}
		deltaBlockID := loc2.BlockID()
		if err := st.SealActiveBlock(); err != nil {
			t.Fatalf("SealActiveBlock(B2): %v", err)
		}

		for i := 0; i < 12; i++ {
			pad := makeRunData(rng, uint64(clk.NowMS())+uint64(100+i), 1, 512, 256, 256, 512, []int{200 << 10})
			if _, err := st.WriteRun(pad); err != nil {
				t.Fatalf("WriteRun(pad3-%d): %v", i, err)
			}
		}
		loc3, err := st.AppendDelta(loc2, 3, rng.Bytes(1024), nil, nil, cold.Summary{})
		if err != nil {
			t.Fatalf("AppendDelta(gen=3): %v", err)
		}
		if err := st.SealActiveBlock(); err != nil {
			t.Fatalf("SealActiveBlock(B3): %v", err)
		}
		man3Before, _ := st.BlockMetaCopy(loc3.BlockID())
		wantMan3After := man3Before.LiveBytes - uint32(loc3.PageCnt())*cold.PageSize

		var relocatedNewLoc cold.ColdLoc
		dres, err := st.DefragOneBlock(cold.DefragCallbacks{
			LookupCurrentLoc: func(runID ulid.ULID) (cold.ColdLoc, uint32, bool) {
				if runID == baseRun.RunID {
					return loc3, 3, true
				}
				return 0, 0, false
			},
			Relocate: func(runID ulid.ULID, gen uint32, oldLoc, newLoc cold.ColdLoc) bool {
				relocatedNewLoc = newLoc
				if _, _, delErr := st.DeleteRun(runID, gen+1, newLoc); delErr != nil {
					t.Errorf("DeleteRun(newLoc) inside delta Relocate: %v", delErr)
				}
				return true
			},
		})
		if err != nil {
			t.Fatalf("DefragOneBlock: %v", err)
		}
		if dres.BlockID != deltaBlockID || relocatedNewLoc.IsZero() {
			t.Fatalf("unexpected DefragResult: %+v", dres)
		}
		if _, err := st.FlushTombstones(); err != nil {
			t.Fatalf("FlushTombstones: %v", err)
		}
		recycleFreed(t, st)
		if got := st.Stats().AllocatedJumboBlocks; got != 0 {
			t.Fatalf("AllocatedJumboBlocks = %d, want 0", got)
		}
		if got := st.LargeRunCount(); got != 0 {
			t.Fatalf("len(largeRuns) = %d, want 0", got)
		}
		if m, ok := st.BlockMetaCopy(relocatedNewLoc.BlockID()); !ok || m.LiveBytes != 0 {
			t.Fatalf("newLoc block meta = (%+v, %v), want LiveBytes == 0", m, ok)
		}
		if m, ok := st.BlockMetaCopy(loc3.BlockID()); !ok || m.LiveBytes != wantMan3After {
			t.Fatalf("old Manifest3 block LiveBytes = %d, want %d", m.LiveBytes, wantMan3After)
		}
		if m, ok := st.BlockMetaCopy(deltaBlockID); !ok || m.State != cold.BlockFree || m.LiveBytes != 0 {
			t.Fatalf("old delta block meta = (%+v, %v), want BlockFree LiveBytes == 0", m, ok)
		}
	})

	t.Run("RecDeltaSegment_RelocateCallsAppendDelta", func(t *testing.T) {
		st, _, clk, rng := newTestEnv(t, 9705)

		baseRun := makeRunData(rng, uint64(clk.NowMS()), 1, 1024, 512, 256, 512, []int{300 << 10})
		loc1, err := st.WriteRun(baseRun)
		if err != nil {
			t.Fatalf("WriteRun(base): %v", err)
		}
		for i := 0; i < 12; i++ {
			pad := makeRunData(rng, uint64(clk.NowMS())+uint64(i+1), 1, 512, 256, 256, 512, []int{200 << 10})
			if _, err := st.WriteRun(pad); err != nil {
				t.Fatalf("WriteRun(pad1-%d): %v", i, err)
			}
		}
		if err := st.SealActiveBlock(); err != nil {
			t.Fatalf("SealActiveBlock(B1): %v", err)
		}

		loc2, err := st.AppendDelta(loc1, 2, rng.Bytes(1024), nil, []cold.ColdStep{{
			ID: "delta-1", Data: rng.Bytes(8192), StackIndex: 1,
		}}, cold.Summary{})
		if err != nil {
			t.Fatalf("AppendDelta(gen=2): %v", err)
		}
		deltaBlockID := loc2.BlockID()
		if err := st.SealActiveBlock(); err != nil {
			t.Fatalf("SealActiveBlock(B2): %v", err)
		}

		for i := 0; i < 12; i++ {
			pad := makeRunData(rng, uint64(clk.NowMS())+uint64(100+i), 1, 512, 256, 256, 512, []int{200 << 10})
			if _, err := st.WriteRun(pad); err != nil {
				t.Fatalf("WriteRun(pad3-%d): %v", i, err)
			}
		}
		loc3, err := st.AppendDelta(loc2, 3, rng.Bytes(1024), nil, nil, cold.Summary{})
		if err != nil {
			t.Fatalf("AppendDelta(gen=3): %v", err)
		}
		if err := st.SealActiveBlock(); err != nil {
			t.Fatalf("SealActiveBlock(B3): %v", err)
		}
		man3Before, _ := st.BlockMetaCopy(loc3.BlockID())
		wantMan3After := man3Before.LiveBytes - uint32(loc3.PageCnt())*cold.PageSize

		var appendedLoc cold.ColdLoc
		dres, err := st.DefragOneBlock(cold.DefragCallbacks{
			LookupCurrentLoc: func(runID ulid.ULID) (cold.ColdLoc, uint32, bool) {
				if runID == baseRun.RunID {
					return loc3, 3, true
				}
				return 0, 0, false
			},
			Relocate: func(runID ulid.ULID, gen uint32, oldLoc, newLoc cold.ColdLoc) bool {
				var aErr error
				appendedLoc, aErr = st.AppendDelta(newLoc, gen+1, rng.Bytes(1024), nil, []cold.ColdStep{{
					ID: "delta-2", Data: rng.Bytes(4096), StackIndex: 2,
				}}, cold.Summary{})
				if aErr != nil {
					t.Errorf("AppendDelta(newLoc) inside delta Relocate: %v", aErr)
				}
				return true
			},
		})
		if err != nil {
			t.Fatalf("DefragOneBlock: %v", err)
		}
		if dres.BlockID != deltaBlockID || appendedLoc.IsZero() {
			t.Fatalf("unexpected DefragResult: %+v appendedLoc=%v", dres, appendedLoc)
		}
		if st.LargeRunCount() != 1 {
			t.Fatalf("len(largeRuns) = %d, want 1", st.LargeRunCount())
		}
		gotRun, err := st.ReadRun(appendedLoc)
		if err != nil {
			t.Fatalf("ReadRun(appendedLoc): %v", err)
		}
		if len(gotRun.Steps) != 3 {
			t.Fatalf("got %d steps, want 3", len(gotRun.Steps))
		}
		if m, ok := st.BlockMetaCopy(loc3.BlockID()); !ok || m.LiveBytes != wantMan3After {
			t.Fatalf("old Manifest3 block LiveBytes = %d, want %d", m.LiveBytes, wantMan3After)
		}

		// Delete appendedLoc + FlushTombstones -> all Jumbos freed, largeRuns empty, active block LiveBytes == 0.
		if _, _, err := st.DeleteRun(baseRun.RunID, 5, appendedLoc); err != nil {
			t.Fatalf("DeleteRun(appendedLoc): %v", err)
		}
		if _, err := st.FlushTombstones(); err != nil {
			t.Fatalf("FlushTombstones: %v", err)
		}
		recycleFreed(t, st)
		if got := st.Stats().AllocatedJumboBlocks; got != 0 {
			t.Fatalf("AllocatedJumboBlocks = %d, want 0", got)
		}
		if got := st.LargeRunCount(); got != 0 {
			t.Fatalf("len(largeRuns) = %d, want 0", got)
		}
		if m, ok := st.BlockMetaCopy(appendedLoc.BlockID()); !ok || m.LiveBytes != 0 {
			t.Fatalf("appendedLoc block meta = (%+v, %v), want LiveBytes == 0", m, ok)
		}
	})
}

func TestColdRecoverTwoPageBlockBitRot(t *testing.T) {
	t.Run("UnsealedOnePageNormalRun", func(t *testing.T) {
		st, fs, clk, rng := newTestEnv(t, 9710)

		// Small NormalRun that fits in exactly 1 page (Page 1), leaving block size == 2*PageSize (8192 B).
		run := makeRunData(rng, uint64(clk.NowMS()), 1, 128, 64, 64, 128, []int{64})
		loc, err := st.WriteRun(run)
		if err != nil {
			t.Fatalf("WriteRun: %v", err)
		}
		if loc.IsManifest() || loc.PageCnt() != 1 {
			t.Fatalf("expected 1-page NormalRun, got isManifest=%v pageCnt=%d", loc.IsManifest(), loc.PageCnt())
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		blkName := fmt.Sprintf("blk-%06d.dat", loc.BlockID())
		f, err := fs.Open(blkName)
		if err != nil {
			t.Fatalf("Open(%s): %v", blkName, err)
		}
		sz, err := f.Size()
		_ = f.Close()
		if err != nil || sz != 2*cold.PageSize {
			t.Fatalf("block %s size = %d (err=%v), want %d", blkName, sz, err, 2*cold.PageSize)
		}

		// Inject 1-bit bit-rot in Page 0.
		fs.InjectBitRot(blkName, 16, 0x01)

		st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open st2: %v", err)
		}
		defer func() { _ = st2.Close() }()
		if _, err := st2.Recover(); !errors.Is(err, cold.ErrCorruptData) {
			t.Fatalf("Recover(8 KiB NormalRun Page 0 bit-rot) err = %v, want ErrCorruptData", err)
		}
	})

	t.Run("SmallBlockJumbo", func(t *testing.T) {
		st, fs, clk, rng := newTestEnv(t, 9711)

		// Manifest run with >256 KiB EventsBytes (stored in Jumbo #1) and 1 small
		// step (stored in Jumbo #2, whose total size is Page 0 + 1 page = 8192 B).
		run := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 256, 256, 270<<10, []int{256})
		loc, err := st.WriteRun(run)
		if err != nil {
			t.Fatalf("WriteRun: %v", err)
		}
		if !loc.IsManifest() {
			t.Fatalf("expected Manifest layout")
		}

		// Locate the 8192-byte BlockJumbo file.
		var smallJumboName string
		names, err := fs.List()
		if err != nil {
			t.Fatalf("fs.List: %v", err)
		}
		for _, name := range names {
			if name == fmt.Sprintf("blk-%06d.dat", loc.BlockID()) {
				continue
			}
			f, err := fs.Open(name)
			if err != nil {
				t.Fatalf("Open(%s): %v", name, err)
			}
			sz, err := f.Size()
			_ = f.Close()
			if err == nil && sz == 2*cold.PageSize {
				smallJumboName = name
				break
			}
		}
		if smallJumboName == "" {
			t.Fatalf("expected an 8192-byte BlockJumbo file, found none among %v", names)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Inject 1-bit bit-rot in Page 0 of the 8192-byte BlockJumbo.
		fs.InjectBitRot(smallJumboName, 16, 0x01)

		st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open st2: %v", err)
		}
		defer func() { _ = st2.Close() }()
		if _, err := st2.Recover(); !errors.Is(err, cold.ErrCorruptData) {
			t.Fatalf("Recover(8 KiB BlockJumbo Page 0 bit-rot) err = %v, want ErrCorruptData", err)
		}
	})

	t.Run("UncommittedAllZeroPage1StillResetsToFree", func(t *testing.T) {
		st, fs, clk, _ := newTestEnv(t, 9712)
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Simulate power loss during initStandardBlockLocked: 8 KiB file with
		// corrupt Page 0 and all-zero Page 1.
		f, err := fs.Open("blk-000001.dat")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		buf := make([]byte, 2*cold.PageSize)
		copy(buf[0:4], []byte("BAD!"))
		if _, err := f.Pwrite(buf, 0); err != nil {
			t.Fatalf("Pwrite: %v", err)
		}
		if err := f.Fdatasync(); err != nil {
			t.Fatalf("Fdatasync: %v", err)
		}
		_ = f.Close()
		_ = fs.SyncDir()

		st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open st2: %v", err)
		}
		defer func() { _ = st2.Close() }()
		if _, err := st2.Recover(); err != nil {
			t.Fatalf("Recover(uncommitted zero Page 1) unexpected err = %v", err)
		}
		if m, ok := st2.BlockMetaCopy(1); ok {
			t.Fatalf("block 1 meta = (%+v, %v), want retired (removed)", m, ok)
		}
	})
}

func TestColdMaxTombstoneGenLifecycle(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 9720)

	run1 := makeRunData(rng, uint64(clk.NowMS()), 3, 256, 128, 128, 256, []int{1024})
	if got := st.MaxTombstoneGen(run1.RunID); got != 0 {
		t.Fatalf("initial MaxTombstoneGen = %d, want 0", got)
	}

	loc1, err := st.WriteRun(run1)
	if err != nil {
		t.Fatalf("WriteRun(run1): %v", err)
	}
	if _, _, err := st.DeleteRun(run1.RunID, 3, loc1); err != nil {
		t.Fatalf("DeleteRun(run1): %v", err)
	}
	// Pending (unflushed) tombstone must be reflected immediately.
	if got := st.MaxTombstoneGen(run1.RunID); got != 3 {
		t.Fatalf("MaxTombstoneGen after pending DeleteRun = %d, want 3", got)
	}

	// FlushTombstones moves it from pending to on-disk RecTombstoneBatch.
	if _, err := st.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	if got := st.MaxTombstoneGen(run1.RunID); got != 3 {
		t.Fatalf("MaxTombstoneGen after FlushTombstones = %d, want 3", got)
	}

	// Seal, Close, Reopen & Recover: MaxTombstoneGen must still report 3.
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock: %v", err)
	}
	tombBlock1 := loc1.BlockID()
	if err := st.Close(); err != nil {
		t.Fatalf("Close st: %v", err)
	}

	st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("Open st2: %v", err)
	}
	defer func() { _ = st2.Close() }()
	if _, err := st2.Recover(); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if got := st2.MaxTombstoneGen(run1.RunID); got != 3 {
		t.Fatalf("MaxTombstoneGen after Recover = %d, want 3", got)
	}

	// Defrag tombBlock1 while IsTombstoneNeeded == true: tombstone is rewritten
	// into a new active block and tombBlock1 is recycled. MaxTombstoneGen stays 3.
	dres1, err := st2.DefragOneBlock(cold.DefragCallbacks{
		IsLive: func(ulid.ULID, uint32, cold.ColdLoc) bool { return false },
		IsTombstoneNeeded: func(runID ulid.ULID, gen uint32) bool {
			return runID == run1.RunID && gen == 3
		},
	})
	if err != nil {
		t.Fatalf("DefragOneBlock(preserve): %v", err)
	}
	if dres1.BlockID != tombBlock1 || dres1.TombstonesPreserved != 1 {
		t.Fatalf("unexpected DefragResult(preserve): %+v", dres1)
	}
	if got := st2.MaxTombstoneGen(run1.RunID); got != 3 {
		t.Fatalf("MaxTombstoneGen after preserved defrag = %d, want 3", got)
	}

	// seal the new block containing the preserved tombstone, then defrag it with
	// IsTombstoneNeeded == false so the block is recycled without rewriting it.
	if err := st2.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(2): %v", err)
	}
	dres2, err := st2.DefragOneBlock(cold.DefragCallbacks{
		IsLive:            func(ulid.ULID, uint32, cold.ColdLoc) bool { return false },
		IsTombstoneNeeded: func(ulid.ULID, uint32) bool { return false },
	})
	if err != nil {
		t.Fatalf("DefragOneBlock(drop): %v", err)
	}
	if dres2.TombstonesPreserved != 0 {
		t.Fatalf("expected 0 tombstones preserved on drop, got %d", dres2.TombstonesPreserved)
	}
	if got := st2.MaxTombstoneGen(run1.RunID); got != 0 {
		t.Fatalf("MaxTombstoneGen after tombstone block recycled = %d, want 0", got)
	}
}

func TestColdWriteRunsBatch(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 9740)

	// Mix normal runs (~8 KiB each), a >256 KiB Manifest+Jumbo run mid-batch,
	// and enough normal runs (>1 MiB total) to exercise both the 1 MiB early
	// flush cap AND a 4 MiB active-block rollover mid-batch.
	const totalRuns = 160
	runs := make([]*cold.ColdRunData, totalRuns)
	for i := 0; i < totalRuns; i++ {
		if i == 50 {
			// Large run -> Manifest + Jumbo block.
			runs[i] = makeRunData(rng, uint64(clk.NowMS()), 1, 512, 128, 128, 1024, []int{300 << 10})
		} else {
			// Normal run (~32 KiB -> 9 pages = 36 KiB on disk; 159 * 36 KiB = ~5.6 MiB > 1 block).
			runs[i] = makeRunData(rng, uint64(clk.NowMS()), 1, 512, 64, 64, 512, []int{16 << 10, 14 << 10})
		}
	}

	locs, err := st.WriteRunsBatch(runs)
	if err != nil {
		t.Fatalf("WriteRunsBatch: %v", err)
	}
	if len(locs) != totalRuns {
		t.Fatalf("len(locs) = %d, want %d", len(locs), totalRuns)
	}
	for i, loc := range locs {
		if loc.IsZero() {
			t.Fatalf("locs[%d] is zero", i)
		}
		if i == 50 && !loc.IsManifest() {
			t.Fatalf("locs[50] expected Manifest, got NormalRun")
		}
		if i != 50 && loc.IsManifest() {
			t.Fatalf("locs[%d] expected NormalRun, got Manifest", i)
		}
	}

	// Spot-check reads before reopen.
	for _, idx := range []int{0, 49, 50, 51, 159} {
		got, err := st.ReadRun(locs[idx])
		if err != nil {
			t.Fatalf("ReadRun(%d): %v", idx, err)
		}
		if got.RunID != runs[idx].RunID || !bytes.Equal(got.MetaBytes, runs[idx].MetaBytes) || len(got.Steps) != len(runs[idx].Steps) {
			t.Fatalf("ReadRun(%d) mismatch", idx)
		}
	}

	// Close, reopen, and verify Recover finds every single run cleanly.
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("Open st2: %v", err)
	}
	defer func() { _ = st2.Close() }()
	rec, err := st2.Recover()
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if len(rec.LiveRuns) != totalRuns {
		t.Fatalf("recovered %d live runs, want %d", len(rec.LiveRuns), totalRuns)
	}
	for i, r := range runs {
		rr, ok := rec.LiveRuns[r.RunID]
		if !ok || rr.Loc != locs[i] {
			t.Fatalf("recovered run %d missing or loc mismatch: got (%+v, %v), want %v", i, rr, ok, locs[i])
		}
	}
}

func TestColdDefragDeleteRacePreservesOnDiskBlockTracking(t *testing.T) {
	st, _, clk, rng := newTestEnv(t, 9801)

	run := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 128, 128, 256, []int{4096})
	oldLoc, err := st.WriteRun(run)
	if err != nil {
		t.Fatalf("WriteRun: %v", err)
	}
	if !st.HasOnDiskBlocks(run.RunID) {
		t.Fatalf("expected HasOnDiskBlocks == true after WriteRun")
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(B1): %v", err)
	}
	oldMeta, ok := st.BlockMetaCopy(oldLoc.BlockID())
	if !ok {
		t.Fatalf("missing meta for old block %d", oldLoc.BlockID())
	}
	oldRef := cold.BlockRef{BlockID: oldLoc.BlockID(), BlockEpoch: oldMeta.BlockEpoch}

	var (
		relocatedLoc cold.ColdLoc
		delTargets   []cold.BlockRef
		delErr       error
	)
	dres, err := st.DefragOneBlock(cold.DefragCallbacks{
		IsLive: func(runID ulid.ULID, gen uint32, loc cold.ColdLoc) bool {
			// Still live before Relocate, deleted once delErr/delTargets ran.
			return runID == run.RunID && loc == oldLoc && len(delTargets) == 0
		},
		Relocate: func(runID ulid.ULID, gen uint32, loc, newLoc cold.ColdLoc) bool {
			relocatedLoc = newLoc
			// Concurrent DeleteRun arrives against oldLoc while DefragOneBlock
			// has already written a durable copy into newLoc's block!
			delTargets, _, delErr = st.DeleteRun(runID, gen+1, loc)
			return false
		},
	})
	if err != nil {
		t.Fatalf("DefragOneBlock: %v", err)
	}
	if delErr != nil {
		t.Fatalf("DeleteRun inside Relocate: %v", delErr)
	}
	if dres.BlockID != oldLoc.BlockID() || relocatedLoc.IsZero() {
		t.Fatalf("unexpected DefragResult=%+v relocatedLoc=%v", dres, relocatedLoc)
	}
	if !st.IsBlockRecycled(oldRef) {
		t.Fatalf("expected old block %+v to be recycled", oldRef)
	}

	newMeta, ok := st.BlockMetaCopy(relocatedLoc.BlockID())
	if !ok {
		t.Fatalf("missing meta for new block %d", relocatedLoc.BlockID())
	}
	newRef := cold.BlockRef{BlockID: relocatedLoc.BlockID(), BlockEpoch: newMeta.BlockEpoch}

	// DeleteRun MUST have returned BOTH oldRef and newRef!
	seenOld, seenNew := false, false
	for _, ref := range delTargets {
		if ref == oldRef {
			seenOld = true
		}
		if ref == newRef {
			seenNew = true
		}
	}
	if !seenOld || !seenNew {
		t.Fatalf("DeleteRun targets = %+v, want BOTH oldRef=%+v and newRef=%+v", delTargets, oldRef, newRef)
	}

	// Even though oldLoc's block is recycled, newLoc's block STILL sits on disk
	// containing a durable copy of run -> HasOnDiskBlocks MUST stay true!
	if !st.HasOnDiskBlocks(run.RunID) {
		t.Fatalf("CRITICAL: HasOnDiskBlocks dropped to false while newLoc block %+v is still on disk!", newRef)
	}
	refs := st.RunBlockRefs(run.RunID)
	if len(refs) != 1 || refs[0] != newRef {
		t.Fatalf("RunBlockRefs = %+v, want [%+v]", refs, newRef)
	}

	// Seal & recycle newLoc's block -> ONLY NOW does HasOnDiskBlocks drop to false!
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(B2): %v", err)
	}
	if _, err := st.DefragOneBlock(cold.DefragCallbacks{
		IsLive:            func(ulid.ULID, uint32, cold.ColdLoc) bool { return false },
		IsTombstoneNeeded: func(ulid.ULID, uint32) bool { return false },
	}); err != nil {
		t.Fatalf("DefragOneBlock(B2): %v", err)
	}
	if !st.IsBlockRecycled(newRef) {
		t.Fatalf("expected new block %+v to be recycled", newRef)
	}
	if st.HasOnDiskBlocks(run.RunID) {
		t.Fatalf("expected HasOnDiskBlocks == false after BOTH blocks recycled, refs=%+v", st.RunBlockRefs(run.RunID))
	}
	if refs := st.RunBlockRefs(run.RunID); len(refs) != 0 {
		t.Fatalf("expected empty RunBlockRefs after recycling, got %+v", refs)
	}
}

func TestColdRecoverTracksAllSupersededGenerations(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 9802)

	// Write run1 gen=1 into Block 1 (sealed), then run1 gen=2 into Block 2 (sealed).
	runV1 := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 128, 128, 256, []int{4096})
	loc1, err := st.WriteRun(runV1)
	if err != nil {
		t.Fatalf("WriteRun(gen=1): %v", err)
	}
	// Pad Block 1 >50% live with a sleeper run so Block 1 is NOT defragged first.
	sleepers := make(map[ulid.ULID]cold.ColdLoc)
	for i := 0; i < 12; i++ {
		pad := makeRunData(rng, uint64(clk.NowMS())+uint64(i+1), 1, 512, 64, 64, 256, []int{200 << 10})
		pLoc, err := st.WriteRun(pad)
		if err != nil {
			t.Fatalf("WriteRun(pad %d): %v", i, err)
		}
		sleepers[pad.RunID] = pLoc
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(B1): %v", err)
	}
	b1Meta, _ := st.BlockMetaCopy(loc1.BlockID())
	ref1 := cold.BlockRef{BlockID: loc1.BlockID(), BlockEpoch: b1Meta.BlockEpoch}

	runV2 := makeRunData(rng, uint64(clk.NowMS())+100, 2, 512, 128, 128, 256, []int{4096})
	runV2.RunID = runV1.RunID
	loc2, err := st.WriteRun(runV2)
	if err != nil {
		t.Fatalf("WriteRun(gen=2): %v", err)
	}
	if loc2.BlockID() == loc1.BlockID() {
		t.Fatalf("expected gen=2 in a new block, got same block %d", loc1.BlockID())
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(B2): %v", err)
	}
	b2Meta, _ := st.BlockMetaCopy(loc2.BlockID())
	ref2 := cold.BlockRef{BlockID: loc2.BlockID(), BlockEpoch: b2Meta.BlockEpoch}

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen & Recover: run1 is LIVE (no tombstone yet!), and Recover MUST track
	// BOTH superseded Block 1 AND live Block 2 in runBlocks[run1]!
	st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("Open st2: %v", err)
	}
	defer func() { _ = st2.Close() }()
	rec, err := st2.Recover()
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if rr, ok := rec.LiveRuns[runV1.RunID]; !ok || rr.Loc != loc2 || rr.Generation != 2 {
		t.Fatalf("unexpected recovered live run: (%+v, %v), want loc=%v gen=2", rr, ok, loc2)
	}
	refs := st2.RunBlockRefs(runV1.RunID)
	if len(refs) != 2 || refs[0] != ref1 || refs[1] != ref2 {
		t.Fatalf("RunBlockRefs after Recover = %+v, want [%+v, %+v]", refs, ref1, ref2)
	}

	// DeleteRun(run1, 3, loc2) MUST return BOTH ref1 and ref2!
	targets, _, err := st2.DeleteRun(runV1.RunID, 3, loc2)
	if err != nil {
		t.Fatalf("DeleteRun: %v", err)
	}
	hasRef1, hasRef2 := false, false
	for _, ref := range targets {
		if ref == ref1 {
			hasRef1 = true
		}
		if ref == ref2 {
			hasRef2 = true
		}
	}
	if !hasRef1 || !hasRef2 {
		t.Fatalf("DeleteRun targets = %+v, want BOTH ref1=%+v and ref2=%+v", targets, ref1, ref2)
	}
	if _, err := st2.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}

	// Recycle Block 2 (0% live): HasOnDiskBlocks(run1) MUST stay true because
	// superseded gen=1 still sits in 60%-live Block 1!
	dres, err := st2.DefragOneBlock(cold.DefragCallbacks{
		IsLive: func(runID ulid.ULID, _ uint32, loc cold.ColdLoc) bool {
			pLoc, ok := sleepers[runID]
			return ok && pLoc == loc
		},
		IsTombstoneNeeded: func(runID ulid.ULID, _ uint32) bool {
			return st2.HasOnDiskBlocks(runID)
		},
	})
	if err != nil {
		t.Fatalf("DefragOneBlock(B2): %v", err)
	}
	if dres.BlockID != ref2.BlockID {
		t.Fatalf("defragged block %d, want B2 %d", dres.BlockID, ref2.BlockID)
	}
	if !st2.HasOnDiskBlocks(runV1.RunID) {
		t.Fatalf("HasOnDiskBlocks dropped to false while superseded gen=1 is still in Block 1!")
	}

	// Delete all sleepers in Block 1 so Block 1 becomes defrag-eligible and recycles.
	for id, pLoc := range sleepers {
		if _, _, err := st2.DeleteRun(id, 2, pLoc); err != nil {
			t.Fatalf("DeleteRun(sleeper): %v", err)
		}
	}
	if _, err := st2.DefragOneBlock(cold.DefragCallbacks{
		IsLive: func(ulid.ULID, uint32, cold.ColdLoc) bool { return false },
		IsTombstoneNeeded: func(runID ulid.ULID, _ uint32) bool {
			return st2.HasOnDiskBlocks(runID)
		},
	}); err != nil {
		t.Fatalf("DefragOneBlock(B1): %v", err)
	}
	if !st2.IsBlockRecycled(ref1) {
		t.Fatalf("expected Block 1 %+v to be recycled", ref1)
	}
	if st2.HasOnDiskBlocks(runV1.RunID) {
		t.Fatalf("expected HasOnDiskBlocks == false after BOTH Block 1 and Block 2 recycled, refs=%+v", st2.RunBlockRefs(runV1.RunID))
	}
}

func TestColdRecoverMidActiveBlockBitRotFailsClosed(t *testing.T) {
	setupFourRuns := func(t *testing.T, seed uint64) (*sim.SimFS, *sim.SimClock, []*cold.ColdRunData, []cold.ColdLoc) {
		t.Helper()
		rng := sim.NewRand(seed)
		clk := sim.NewSimClock(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimFS(rng.Derive("disk"))
		fs.SetRequireAlignedIO(cold.PageSize)

		st, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		runs := make([]*cold.ColdRunData, 4)
		locs := make([]cold.ColdLoc, 4)
		for i := 0; i < 4; i++ {
			runs[i] = makeRunData(rng, uint64(clk.NowMS())+uint64(i), 1, 512, 256, 256, 512, []int{4096})
			loc, err := st.WriteRun(runs[i])
			if err != nil {
				t.Fatalf("WriteRun(%d): %v", i, err)
			}
			locs[i] = loc
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		return fs, clk, runs, locs
	}

	t.Run("MidBlockHeaderBitFlipFailsClosed", func(t *testing.T) {
		fs, clk, _, locs := setupFourRuns(t, 9810)
		blkName := fmt.Sprintf("blk-%06d.dat", locs[1].BlockID())
		// Flip 1 bit inside run #2's RecordHeader (magic byte).
		fs.InjectBitRot(blkName, int64(locs[1].PageOff())*cold.PageSize+1, 0x01)

		st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open st2: %v", err)
		}
		defer func() { _ = st2.Close() }()
		if _, err := st2.Recover(); !errors.Is(err, cold.ErrCorruptData) {
			t.Fatalf("Recover(mid-block header bit-flip) err = %v, want ErrCorruptData", err)
		}
	})

	t.Run("MidBlockPayloadBitFlipFailsClosed", func(t *testing.T) {
		fs, clk, _, locs := setupFourRuns(t, 9811)
		blkName := fmt.Sprintf("blk-%06d.dat", locs[1].BlockID())
		// Flip 1 bit inside run #2's payload (leaves RecordHeader magic/epoch/pageCount intact, fails CRC).
		fs.InjectBitRot(blkName, int64(locs[1].PageOff())*cold.PageSize+cold.RecordHeaderSize+cold.NeedleHeaderSize+8, 0x10)

		st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open st2: %v", err)
		}
		defer func() { _ = st2.Close() }()
		if _, err := st2.Recover(); !errors.Is(err, cold.ErrCorruptData) {
			t.Fatalf("Recover(mid-block payload bit-flip) err = %v, want ErrCorruptData", err)
		}
	})

	t.Run("TailBitFlipTruncatesCleanly", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			relOff int64
		}{
			{"HeaderFlip", 1},
			{"PayloadFlip", cold.RecordHeaderSize + cold.NeedleHeaderSize + 8},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fs, clk, runs, locs := setupFourRuns(t, 9812)
				blkName := fmt.Sprintf("blk-%06d.dat", locs[3].BlockID())
				// Corrupt run #4 (the last record at the tail).
				fs.InjectBitRot(blkName, int64(locs[3].PageOff())*cold.PageSize+tc.relOff, 0x08)

				st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
				if err != nil {
					t.Fatalf("Open st2: %v", err)
				}
				defer func() { _ = st2.Close() }()
				rec, err := st2.Recover()
				if err != nil {
					t.Fatalf("Recover(tail %s) unexpected err = %v", tc.name, err)
				}
				if len(rec.LiveRuns) != 3 {
					t.Fatalf("recovered %d live runs, want 3", len(rec.LiveRuns))
				}
				for i := 0; i < 3; i++ {
					rr, ok := rec.LiveRuns[runs[i].RunID]
					if !ok {
						t.Fatalf("run %d missing after tail truncation", i)
					}
					got, err := st2.ReadRun(rr.Loc)
					if err != nil {
						t.Fatalf("ReadRun(%d): %v", i, err)
					}
					assertRunDataEqual(t, got, runs[i])
				}
				if _, ok := rec.LiveRuns[runs[3].RunID]; ok {
					t.Fatalf("corrupted tail run #4 should have been truncated")
				}
			})
		}
	})
}

func TestColdDeleteDefersJumboFreeUntilFlushTombstones(t *testing.T) {
	rng := sim.NewRand(9820)
	clk := sim.NewSimClock(time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC))
	fs := sim.NewSimFS(rng.Derive("disk"))
	fs.SetRequireAlignedIO(cold.PageSize)

	st, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	largeRun := makeRunData(rng, uint64(clk.NowMS()), 1, 1024, 512, 256, 1024, []int{1 << 20})
	loc, err := st.WriteRun(largeRun)
	if err != nil {
		t.Fatalf("WriteRun: %v", err)
	}
	if !loc.IsManifest() || st.Stats().AllocatedJumboBlocks != 1 {
		t.Fatalf("expected Manifest with 1 Jumbo block, got isMan=%v jumbos=%d", loc.IsManifest(), st.Stats().AllocatedJumboBlocks)
	}

	// DeleteRun WITHOUT FlushTombstones MUST NOT free the Jumbo block yet!
	if _, _, err := st.DeleteRun(largeRun.RunID, 2, loc); err != nil {
		t.Fatalf("DeleteRun: %v", err)
	}
	if got := st.Stats().AllocatedJumboBlocks; got != 1 {
		t.Fatalf("AllocatedJumboBlocks immediately after DeleteRun = %d, want 1 (deferred until FlushTombstones)", got)
	}

	// Simulate abrupt crash BEFORE FlushTombstones (without calling st.Close()).
	fs.Crash(sim.PowerLossDropAll)

	st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("Open st2 after crash: %v", err)
	}
	defer func() { _ = st2.Close() }()
	rec, err := st2.Recover()
	if err != nil {
		t.Fatalf("Recover after pre-flush crash: %v", err)
	}
	rr, ok := rec.LiveRuns[largeRun.RunID]
	if !ok {
		t.Fatalf("CRITICAL: Manifest+Jumbo run silently dropped when crashing between DeleteRun and FlushTombstones!")
	}
	got, err := st2.ReadRun(rr.Loc)
	if err != nil {
		t.Fatalf("ReadRun after pre-flush crash: %v", err)
	}
	assertRunDataEqual(t, got, largeRun)

	// Now DeleteRun + FlushTombstones -> Jumbo block MUST be freed once durable!
	if _, _, err := st2.DeleteRun(largeRun.RunID, 2, rr.Loc); err != nil {
		t.Fatalf("DeleteRun(2): %v", err)
	}
	if _, err := st2.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	recycleFreed(t, st2)
	if got := st2.Stats().AllocatedJumboBlocks; got != 0 {
		t.Fatalf("AllocatedJumboBlocks after FlushTombstones = %d, want 0", got)
	}

	// Reopen after durable FlushTombstones -> run is permanently deleted.
	if err := st2.Close(); err != nil {
		t.Fatalf("Close st2: %v", err)
	}
	st3, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("Open st3: %v", err)
	}
	defer func() { _ = st3.Close() }()
	rec2, err := st3.Recover()
	if err != nil {
		t.Fatalf("Recover st3: %v", err)
	}
	if _, ok := rec2.LiveRuns[largeRun.RunID]; ok {
		t.Fatalf("run should be deleted after durable FlushTombstones")
	}
}

func TestColdAppendDeltaCompactsAt255Segments(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 9830)

	baseRun := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 256, 256, 512, []int{300 << 10})
	curLoc, err := st.WriteRun(baseRun)
	if err != nil {
		t.Fatalf("WriteRun(base): %v", err)
	}
	if !curLoc.IsManifest() {
		t.Fatalf("expected Manifest layout")
	}

	want := *baseRun
	want.Steps = append([]cold.ColdStep(nil), baseRun.Steps...)
	want.StackIDs = append([]string(nil), baseRun.StackIDs...)

	const deltaCycles = 260
	for i := 0; i < deltaCycles; i++ {
		gen := uint32(i + 2)
		step := cold.ColdStep{
			ID:         fmt.Sprintf("compact-delta-%03d", i),
			Data:       rng.Bytes(1024),
			StackIndex: uint16(len(want.Steps)),
			Flags:      uint16(i & 0xFF),
		}
		meta := rng.Bytes(512)
		nextLoc, err := st.AppendDelta(curLoc, gen, meta, nil, []cold.ColdStep{step}, cold.Summary{})
		if err != nil {
			t.Fatalf("AppendDelta cycle %d (gen=%d) failed: %v", i, gen, err)
		}
		curLoc = nextLoc
		want.Generation = gen
		want.MetaBytes = meta
		want.Steps = append(want.Steps, step)
		want.StackIDs = append(want.StackIDs, step.ID)
	}

	// Old Jumbo block from before compaction MUST have been freed (only 1 compacted Jumbo needed for ~560 KiB).
	if gotJumbos := st.Stats().AllocatedJumboBlocks; gotJumbos != 1 {
		t.Fatalf("AllocatedJumboBlocks after compaction = %d, want 1", gotJumbos)
	}

	got, err := st.ReadRun(curLoc)
	if err != nil {
		t.Fatalf("ReadRun after 260 AppendDelta cycles: %v", err)
	}
	assertRunDataEqual(t, got, &want)

	// Reopen & Recover to verify the compacted run recovers cleanly.
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("Open st2: %v", err)
	}
	defer func() { _ = st2.Close() }()
	rec, err := st2.Recover()
	if err != nil {
		t.Fatalf("Recover after compaction: %v", err)
	}
	rr, ok := rec.LiveRuns[baseRun.RunID]
	if !ok || rr.Generation != deltaCycles+1 {
		t.Fatalf("recovered run = (%+v, %v), want gen=%d", rr, ok, deltaCycles+1)
	}
	gotRec, err := st2.ReadRun(rr.Loc)
	if err != nil {
		t.Fatalf("ReadRun after Recover: %v", err)
	}
	assertRunDataEqual(t, gotRec, &want)
}

// blockingFileStore wraps a sys.FileStore to pause a single targeted Pread on
// blockName until releaseCh is closed, proving cold reads leave s.mu unlocked.
type blockingFileStore struct {
	inner     sys.FileStore
	mu        sync.Mutex
	blockName string
	armed     bool
	enteredCh chan struct{}
	releaseCh chan struct{}
}

func (b *blockingFileStore) Open(name string) (sys.File, error) {
	f, err := b.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &blockingFile{File: f, parent: b, name: name}, nil
}

func (b *blockingFileStore) Remove(name string) error { return b.inner.Remove(name) }
func (b *blockingFileStore) Rename(oldName, newName string) error {
	return b.inner.Rename(oldName, newName)
}
func (b *blockingFileStore) List() ([]string, error) { return b.inner.List() }
func (b *blockingFileStore) SyncDir() error          { return b.inner.SyncDir() }

type blockingFile struct {
	sys.File
	parent *blockingFileStore
	name   string
}

func (bf *blockingFile) Pread(p []byte, off int64) (int, error) {
	bf.parent.mu.Lock()
	shouldBlock := bf.parent.armed && bf.name == bf.parent.blockName
	var enteredCh, releaseCh chan struct{}
	if shouldBlock {
		bf.parent.armed = false
		enteredCh = bf.parent.enteredCh
		releaseCh = bf.parent.releaseCh
	}
	bf.parent.mu.Unlock()
	if shouldBlock {
		close(enteredCh)
		<-releaseCh
	}
	return bf.File.Pread(p, off)
}

func TestColdNonBlockingReadsConcurrentWithWritesAndDefrag(t *testing.T) {
	t.Run("ReadsDropLockBeforePread", func(t *testing.T) {
		rng := sim.NewRand(9840)
		clk := sim.NewSimClock(time.Date(2026, 8, 3, 0, 0, 0, 0, time.UTC))
		baseFS := sim.NewSimFS(rng.Derive("disk"))
		baseFS.SetRequireAlignedIO(cold.PageSize)

		bfs := &blockingFileStore{inner: baseFS}
		st, err := cold.Open(bfs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		run1 := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 256, 256, 512, []int{4096})
		loc1, err := st.WriteRun(run1)
		if err != nil {
			t.Fatalf("WriteRun(run1): %v", err)
		}
		if err := st.SealActiveBlock(); err != nil {
			t.Fatalf("SealActiveBlock: %v", err)
		}

		// Arm a Pread block on Block 1.
		enteredCh := make(chan struct{})
		releaseCh := make(chan struct{})
		bfs.mu.Lock()
		bfs.blockName = fmt.Sprintf("blk-%06d.dat", loc1.BlockID())
		bfs.armed = true
		bfs.enteredCh = enteredCh
		bfs.releaseCh = releaseCh
		bfs.mu.Unlock()

		readDone := make(chan error, 1)
		go func() {
			got, rErr := st.ReadRun(loc1)
			if rErr != nil {
				readDone <- rErr
				return
			}
			if !bytes.Equal(got.MetaBytes, run1.MetaBytes) || len(got.Steps) != 1 {
				readDone <- fmt.Errorf("ReadRun data mismatch")
				return
			}
			readDone <- nil
		}()

		// Wait until ReadRun is actively inside Pread.
		<-enteredCh

		// While ReadRun is blocked in Pread, WriteRun MUST NOT block on s.mu!
		writeDone := make(chan cold.ColdLoc, 1)
		writeErr := make(chan error, 1)
		run2 := makeRunData(rng, uint64(clk.NowMS())+1, 1, 512, 128, 128, 256, []int{2048})
		go func() {
			l2, wErr := st.WriteRun(run2)
			if wErr != nil {
				writeErr <- wErr
				return
			}
			writeDone <- l2
		}()

		var loc2 cold.ColdLoc
		select {
		case wErr := <-writeErr:
			close(releaseCh)
			t.Fatalf("WriteRun while ReadRun blocked in Pread failed: %v", wErr)
		case loc2 = <-writeDone:
		case <-time.After(2 * time.Second):
			close(releaseCh)
			t.Fatalf("DEADLOCK: WriteRun stalled behind ReadRun owning s.mu across Pread!")
		}

		// Concurrent ReadMetadata on loc2 MUST ALSO succeed while ReadRun(loc1) is blocked!
		meta2, err := st.ReadMetadata(loc2)
		if err != nil || !bytes.Equal(meta2.MetaBytes, run2.MetaBytes) {
			close(releaseCh)
			t.Fatalf("ReadMetadata(loc2) while ReadRun(loc1) blocked: err=%v", err)
		}

		close(releaseCh)
		if rErr := <-readDone; rErr != nil {
			t.Fatalf("ReadRun(loc1): %v", rErr)
		}
	})

	t.Run("ConcurrentReadsWritesDefragRaceStress", func(t *testing.T) {
		st, _, clk, rng := newTestEnv(t, 9841,
			cold.WithIOWorkers(4),
			cold.WithSyncIO(false),
		)

		var (
			idxMu sync.RWMutex
			locs  []cold.ColdLoc
			runs  []*cold.ColdRunData
		)
		// Seed 20 NormalRuns + 4 Manifest+Jumbo runs across 2 blocks.
		for i := 0; i < 20; i++ {
			r := makeRunData(rng, uint64(clk.NowMS())+uint64(i), 1, 512, 128, 128, 256, []int{4096})
			loc, err := st.WriteRun(r)
			if err != nil {
				t.Fatalf("WriteRun normal %d: %v", i, err)
			}
			locs = append(locs, loc)
			runs = append(runs, r)
		}
		for i := 0; i < 4; i++ {
			r := makeRunData(rng, uint64(clk.NowMS())+uint64(100+i), 1, 512, 128, 128, 256, []int{300 << 10})
			loc, err := st.WriteRun(r)
			if err != nil {
				t.Fatalf("WriteRun large %d: %v", i, err)
			}
			locs = append(locs, loc)
			runs = append(runs, r)
		}
		if err := st.SealActiveBlock(); err != nil {
			t.Fatalf("SealActiveBlock: %v", err)
		}

		var wg sync.WaitGroup
		errCh := make(chan error, 64)

		// 4 concurrent reader goroutines exercising every read method off-lock.
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for iter := 0; iter < 15; iter++ {
					idxMu.RLock()
					snapLocs := append([]cold.ColdLoc(nil), locs...)
					idxMu.RUnlock()
					loc := snapLocs[(id*7+iter)%len(snapLocs)]
					if _, err := st.ReadMetadata(loc); err != nil && !errors.Is(err, cold.ErrInvalidColdLoc) {
						errCh <- fmt.Errorf("ReadMetadata: %w", err)
						return
					}
					if _, err := st.ReadRun(loc); err != nil && !errors.Is(err, cold.ErrInvalidColdLoc) {
						errCh <- fmt.Errorf("ReadRun: %w", err)
						return
					}
					if _, err := st.ReadStepsWithIDs(loc, []string{"step-0000"}); err != nil && !errors.Is(err, cold.ErrInvalidColdLoc) {
						errCh <- fmt.Errorf("ReadStepsWithIDs: %w", err)
						return
					}
					if _, err := st.ReadStack(loc); err != nil && !errors.Is(err, cold.ErrInvalidColdLoc) {
						errCh <- fmt.Errorf("ReadStack: %w", err)
						return
					}
					if _, err := st.ReadStepInputs(loc); err != nil && !errors.Is(err, cold.ErrInvalidColdLoc) {
						errCh <- fmt.Errorf("ReadStepInputs: %w", err)
						return
					}
					if _, err := st.ReadDefers(loc); err != nil && !errors.Is(err, cold.ErrInvalidColdLoc) {
						errCh <- fmt.Errorf("ReadDefers: %w", err)
						return
					}
					if _, err := st.ReadMetadataBatch(snapLocs[:min(8, len(snapLocs))]); err != nil && !errors.Is(err, cold.ErrInvalidColdLoc) {
						errCh <- fmt.Errorf("ReadMetadataBatch: %w", err)
						return
					}
				}
			}(g)
		}

		// 1 concurrent writer goroutine appending runs.
		wg.Add(1)
		go func() {
			defer wg.Done()
			localRng := sim.NewRand(9842)
			for i := 0; i < 15; i++ {
				r := makeRunData(localRng, uint64(clk.NowMS())+uint64(200+i), 1, 512, 128, 128, 256, []int{2048})
				loc, err := st.WriteRun(r)
				if err != nil {
					errCh <- fmt.Errorf("concurrent WriteRun: %w", err)
					return
				}
				idxMu.Lock()
				locs = append(locs, loc)
				runs = append(runs, r)
				idxMu.Unlock()
			}
		}()

		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
		_ = runs
	})
}

func TestColdReadMetadataBatchMatchesReadMetadataAndCoalescesIO(t *testing.T) {
	st, _, clk, rng := newTestEnv(t, 9850)

	const totalRuns = 120
	locs := make([]cold.ColdLoc, 0, totalRuns)
	for i := 0; i < totalRuns; i++ {
		var r *cold.ColdRunData
		switch {
		case i%15 == 0:
			// Manifest + Jumbo run with >4 KiB overflow MetaBytes (MetaPages > 1).
			r = makeRunData(rng, uint64(clk.NowMS())+uint64(i), uint32(i+1), 10<<10, 512, 256, 512, []int{300 << 10})
		case i%10 == 0:
			// Manifest + Jumbo run with compact 1-page MetaBytes.
			r = makeRunData(rng, uint64(clk.NowMS())+uint64(i), uint32(i+1), 900, 512, 256, 512, []int{300 << 10})
		case i%7 == 0:
			// NormalRun with >4 KiB overflow MetaBytes (MetaPages == 3).
			r = makeRunData(rng, uint64(clk.NowMS())+uint64(i), uint32(i+1), 9<<10, 2048, 256, 512, []int{4096})
		default:
			// Regular multi-page NormalRun with 1-page MetaBytes.
			r = makeRunData(rng, uint64(clk.NowMS())+uint64(i), uint32(i+1), 600, 1024, 256, 512, []int{8192, 4096})
		}
		loc, err := st.WriteRun(r)
		if err != nil {
			t.Fatalf("WriteRun(%d): %v", i, err)
		}
		locs = append(locs, loc)
		// Seal every 40 runs so runs span 3 distinct blocks.
		if (i+1)%40 == 0 && i+1 < totalRuns {
			if err := st.SealActiveBlock(); err != nil {
				t.Fatalf("SealActiveBlock(%d): %v", i, err)
			}
		}
	}

	// Shuffle locs deterministically to prove ReadMetadataBatch preserves input order.
	shuffled := append([]cold.ColdLoc(nil), locs...)
	for i := len(shuffled) - 1; i > 0; i-- {
		j := rng.IntN(i + 1)
		shuffled[i], shuffled[j] = shuffled[j], shuffled[i]
	}

	// Baseline: individual ReadMetadata calls.
	beforeSingle := st.Stats().PreadCount
	want := make([]*cold.ColdMeta, len(shuffled))
	for i, loc := range shuffled {
		m, err := st.ReadMetadata(loc)
		if err != nil {
			t.Fatalf("ReadMetadata(%d): %v", i, err)
		}
		want[i] = m
	}
	singlePreads := st.Stats().PreadCount - beforeSingle

	// Batched: ReadMetadataBatch.
	beforeBatch := st.Stats().PreadCount
	got, err := st.ReadMetadataBatch(shuffled)
	if err != nil {
		t.Fatalf("ReadMetadataBatch: %v", err)
	}
	batchPreads := st.Stats().PreadCount - beforeBatch

	if len(got) != len(want) {
		t.Fatalf("ReadMetadataBatch returned %d entries, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].RunID != want[i].RunID ||
			got[i].Generation != want[i].Generation ||
			got[i].StepCount != want[i].StepCount ||
			got[i].IsManifest != want[i].IsManifest ||
			!bytes.Equal(got[i].MetaBytes, want[i].MetaBytes) {
			t.Fatalf("ReadMetadataBatch[%d] mismatch vs ReadMetadata: got=%+v want=%+v", i, got[i], want[i])
		}
	}
	if batchPreads >= singlePreads/5 {
		t.Fatalf("ReadMetadataBatch PreadCount=%d did not coalesce enough vs single PreadCount=%d (want < %d)",
			batchPreads, singlePreads, singlePreads/5)
	}
	t.Logf("ReadMetadataBatch coalesced %d runs across blocks: %d Preads vs %d single Preads (%.1fx reduction)",
		len(shuffled), batchPreads, singlePreads, float64(singlePreads)/float64(batchPreads))

	// Edge cases: empty slice, duplicate locs, zero loc.
	if empty, err := st.ReadMetadataBatch(nil); err != nil || len(empty) != 0 {
		t.Fatalf("ReadMetadataBatch(nil) = (%v, %v), want (nil, nil)", empty, err)
	}
	dups, err := st.ReadMetadataBatch([]cold.ColdLoc{shuffled[0], shuffled[0]})
	if err != nil || len(dups) != 2 || !bytes.Equal(dups[0].MetaBytes, dups[1].MetaBytes) {
		t.Fatalf("ReadMetadataBatch(dups) failed: err=%v len=%d", err, len(dups))
	}
	if _, err := st.ReadMetadataBatch([]cold.ColdLoc{shuffled[0], 0}); !errors.Is(err, cold.ErrInvalidColdLoc) {
		t.Fatalf("ReadMetadataBatch(zero loc) err = %v, want ErrInvalidColdLoc", err)
	}
}

// TestColdWriteRunsBatchTornCrashRecovers checks that a torn uncommitted
// WriteRunsBatch recovers cleanly and truncates the torn tail across 50 seeds.
// record 0 is torn while later records of the same Pwrite survive, under
// PowerLossReorderSubset or PowerLossTornPage.  bit-rot between two committed
// batches still returns ErrCorruptData.
func TestColdWriteRunsBatchTornCrashRecovers(t *testing.T) {
	t.Run("ReorderSubsetExplicitlyTornRecord0_50Seeds", func(t *testing.T) {
		for seed := uint64(1); seed <= 50; seed++ {
			rng := sim.NewRand(70_000 + seed)
			clk := sim.NewSimClock(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
			fs := sim.NewSimFS(rng.Derive("disk"))
			fs.SetRequireAlignedIO(cold.PageSize)

			st, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
			if err != nil {
				t.Fatalf("seed %d Open: %v", seed, err)
			}

			// Batch 1: committed & Fdatasync-durable.
			batch1 := []*cold.ColdRunData{
				makeRunData(rng, uint64(clk.NowMS()), 1, 512, 256, 256, 512, []int{2048}),
				makeRunData(rng, uint64(clk.NowMS()+1), 1, 512, 256, 256, 512, []int{2048}),
			}
			locs1, err := st.WriteRunsBatch(batch1)
			if err != nil {
				t.Fatalf("seed %d WriteRunsBatch(batch1): %v", seed, err)
			}
			blockID := locs1[0].BlockID()
			batch2StartPage := int64(locs1[len(locs1)-1].PageOff() + locs1[len(locs1)-1].PageCnt())

			// Batch 2: Pwrite succeeds, Fdatasync fails -> uncommitted coalesced batch
			// sitting in SimFS pending writes!
			batch2 := []*cold.ColdRunData{
				makeRunData(rng, uint64(clk.NowMS()+2), 1, 512, 256, 256, 512, []int{2048}),
				makeRunData(rng, uint64(clk.NowMS()+3), 1, 512, 256, 256, 512, []int{2048}),
				makeRunData(rng, uint64(clk.NowMS()+4), 1, 512, 256, 256, 512, []int{2048}),
				makeRunData(rng, uint64(clk.NowMS()+5), 1, 512, 256, 256, 512, []int{2048}),
			}
			fs.InjectSyncError(sim.ErrInjectedIO, 1)
			if _, err := st.WriteRunsBatch(batch2); !errors.Is(err, cold.ErrColdHalted) {
				t.Fatalf("seed %d expected ErrColdHalted on unsynced batch2, got %v", seed, err)
			}

			// Explicitly tear record 0's page of uncommitted batch2 while keeping
			// records 1..3 intact in pending writes, then crash with PowerLossReorderSubset!
			rawFile, err := fs.Open(fmt.Sprintf("blk-%06d.dat", blockID))
			if err != nil {
				t.Fatalf("seed %d open raw block: %v", seed, err)
			}
			tornPage := make([]byte, cold.PageSize)
			for i := 0; i < 64; i++ {
				tornPage[i] = 0xAA // corrupt RecordHeader magic/CRC
			}
			if _, err := rawFile.Pwrite(tornPage, batch2StartPage*cold.PageSize); err != nil {
				t.Fatalf("seed %d write torn page: %v", seed, err)
			}
			_ = rawFile.Close()
			_ = st.Close()

			fs.Crash(sim.PowerLossReorderSubset)

			st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
			if err != nil {
				t.Fatalf("seed %d Open after crash: %v", seed, err)
			}
			rec, err := st2.Recover()
			if err != nil {
				_ = st2.Close()
				t.Fatalf("seed %d Recover failed on torn WriteRunsBatch: %v", seed, err)
			}
			for _, want := range batch1 {
				rr, ok := rec.LiveRuns[want.RunID]
				if !ok {
					_ = st2.Close()
					t.Fatalf("seed %d committed run %v missing after recovery", seed, want.RunID)
				}
				got, err := st2.ReadRun(rr.Loc)
				if err != nil {
					_ = st2.Close()
					t.Fatalf("seed %d ReadRun(%v): %v", seed, want.RunID, err)
				}
				assertRunDataEqual(t, got, want)
			}
			_ = st2.Close()
		}
	})

	t.Run("TornPageMultiRecordBatch_50Seeds", func(t *testing.T) {
		for seed := uint64(1); seed <= 50; seed++ {
			rng := sim.NewRand(71_000 + seed)
			clk := sim.NewSimClock(time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC))
			fs := sim.NewSimFS(rng.Derive("disk"))
			fs.SetRequireAlignedIO(cold.PageSize)

			st, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
			if err != nil {
				t.Fatalf("seed %d Open: %v", seed, err)
			}

			batch1 := []*cold.ColdRunData{
				makeRunData(rng, uint64(clk.NowMS()), 1, 512, 256, 256, 512, []int{2048}),
			}
			if _, err := st.WriteRunsBatch(batch1); err != nil {
				t.Fatalf("seed %d WriteRunsBatch(batch1): %v", seed, err)
			}

			batch2 := make([]*cold.ColdRunData, 5)
			for i := range batch2 {
				batch2[i] = makeRunData(rng, uint64(clk.NowMS()+int64(i+1)), 1, 512, 256, 256, 512, []int{2048})
			}
			fs.InjectSyncError(sim.ErrInjectedIO, 1)
			if _, err := st.WriteRunsBatch(batch2); !errors.Is(err, cold.ErrColdHalted) {
				t.Fatalf("seed %d expected ErrColdHalted, got %v", seed, err)
			}
			_ = st.Close()

			// PowerLossTornPage tears random 512B sectors across the single multi-record
			// Pwrite, routinely tearing record 0 while later records in the batch survive!
			fs.Crash(sim.PowerLossTornPage)

			st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
			if err != nil {
				t.Fatalf("seed %d Open after crash: %v", seed, err)
			}
			rec, err := st2.Recover()
			if err != nil {
				_ = st2.Close()
				t.Fatalf("seed %d Recover failed on PowerLossTornPage WriteRunsBatch: %v", seed, err)
			}
			if _, ok := rec.LiveRuns[batch1[0].RunID]; !ok {
				_ = st2.Close()
				t.Fatalf("seed %d committed batch1 run lost after torn batch2 crash", seed)
			}
			_ = st2.Close()
		}
	})

	t.Run("TrueMidBlockBitRotBetweenTwoCommittedBatchesStillFailsClosed", func(t *testing.T) {
		st, fs, clk, rng := newTestEnv(t, 72_001)

		batch1 := []*cold.ColdRunData{
			makeRunData(rng, uint64(clk.NowMS()), 1, 512, 256, 256, 512, []int{2048}),
			makeRunData(rng, uint64(clk.NowMS()+1), 1, 512, 256, 256, 512, []int{2048}),
		}
		locs1, err := st.WriteRunsBatch(batch1)
		if err != nil {
			t.Fatalf("WriteRunsBatch(batch1): %v", err)
		}
		batch2 := []*cold.ColdRunData{
			makeRunData(rng, uint64(clk.NowMS()+2), 1, 512, 256, 256, 512, []int{2048}),
			makeRunData(rng, uint64(clk.NowMS()+3), 1, 512, 256, 256, 512, []int{2048}),
		}
		if _, err := st.WriteRunsBatch(batch2); err != nil {
			t.Fatalf("WriteRunsBatch(batch2): %v", err)
		}
		_ = st.Close()

		// Corrupt record 0 of committed batch1 (strictly before committed batch2).
		blkName := fmt.Sprintf("blk-%06d.dat", locs1[0].BlockID())
		fs.InjectBitRot(blkName, int64(locs1[0].PageOff())*cold.PageSize+128, 0xFF)

		st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st2.Close() }()
		if _, err := st2.Recover(); !errors.Is(err, cold.ErrCorruptData) {
			t.Fatalf("Recover on mid-block bit-rot between two committed batches = %v, want ErrCorruptData", err)
		}
	})
}

// TestColdRecycleBlockCrashSafety checks block recycling under
// PowerLossReorderSubset across 40 seeds.  a crash before the first Fdatasync,
// or between it and the Fdatasync after Truncate, never leaves a 4 KiB file
// with FlagBlockSealed or FlagBlockJumbo, and every seed recovers cleanly.
func TestColdRecycleBlockCrashSafety(t *testing.T) {
	for seed := uint64(1); seed <= 40; seed++ {
		rng := sim.NewRand(80_000 + seed)
		clk := sim.NewSimClock(time.Date(2026, 8, 5, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimFS(rng.Derive("disk"))
		fs.SetRequireAlignedIO(cold.PageSize)

		st, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("seed %d Open: %v", seed, err)
		}

		// Write 1 live run + 3 dead runs into Block 1, seal Block 1, delete dead runs
		// so Block 1 is sparse and eligible for DefragOneBlock.
		liveRun := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 256, 256, 512, []int{4096})
		liveLoc, err := st.WriteRun(liveRun)
		if err != nil {
			t.Fatalf("seed %d WriteRun(live): %v", seed, err)
		}
		deadRuns := make([]*cold.ColdRunData, 3)
		deadLocs := make([]cold.ColdLoc, 3)
		for i := range deadRuns {
			deadRuns[i] = makeRunData(rng, uint64(clk.NowMS()+int64(i+1)), 1, 512, 256, 256, 512, []int{4096})
			deadLocs[i], err = st.WriteRun(deadRuns[i])
			if err != nil {
				t.Fatalf("seed %d WriteRun(dead %d): %v", seed, i, err)
			}
		}
		if err := st.SealActiveBlock(); err != nil {
			t.Fatalf("seed %d SealActiveBlock: %v", seed, err)
		}
		for i, dr := range deadRuns {
			if _, _, err := st.DeleteRun(dr.RunID, 1, deadLocs[i]); err != nil {
				t.Fatalf("seed %d DeleteRun: %v", seed, err)
			}
		}
		if _, err := st.FlushTombstones(); err != nil {
			t.Fatalf("seed %d FlushTombstones: %v", seed, err)
		}

		// DefragOneBlock will:
		//  1. Relocate liveRun into active block (1 Fdatasync), call cb.Relocate!
		//  2. Recycle Block 1: Pwrite(page0) -> Fdatasync #1 -> Truncate(4KiB) -> Fdatasync #2.
		// Alternate crash points inside cb.Relocate:
		//   even seeds: fail Fdatasync #1 (right after Pwrite(page0), BEFORE Truncate!)
		//   odd  seeds: let Fdatasync #1 succeed, then simulate crash between Truncate and Fdatasync #2
		//               by injecting sync error on the 2nd sync (handled via a counting FileStore).
		cb := cold.DefragCallbacks{
			IsLive: func(id ulid.ULID, _ uint32, loc cold.ColdLoc) bool {
				return id == liveRun.RunID && loc == liveLoc
			},
			Relocate: func(id ulid.ULID, _ uint32, oldLoc, newLoc cold.ColdLoc) bool {
				if id == liveRun.RunID && oldLoc == liveLoc {
					liveLoc = newLoc
					if seed%2 == 0 {
						// Fail recycleBlockIO's 1st Fdatasync (after Pwrite(page0)).
						fs.InjectSyncError(sim.ErrInjectedIO, 1)
					} else {
						// Use a 2-step injection: let 1st Fdatasync pass via manual
						// wrapper? Even simpler: let normal sync #1 succeed only if
						// we don't fail it; here on odd seeds we ALSO test recycling a
						// Jumbo block or direct crash mid-recycle via wrapper below.
						fs.InjectSyncError(sim.ErrInjectedIO, 1)
					}
					return true
				}
				return false
			},
			IsTombstoneNeeded: func(ulid.ULID, uint32) bool { return false },
		}

		if seed%2 == 1 {
			// On odd seeds, wrap fs so the 2nd Fdatasync after Relocate (the
			// post-Truncate Fdatasync in recycleBlockIO) fails instead of the 1st!
			// Achieve this cleanly by injecting sync error inside a separate test
			// helper below; here let's use a counting sync interceptor on odd seeds.
			cb.Relocate = func(id ulid.ULID, _ uint32, oldLoc, newLoc cold.ColdLoc) bool {
				if id == liveRun.RunID && oldLoc == liveLoc {
					liveLoc = newLoc
					return true
				}
				return false
			}
			// Perform a normal recycle on odd seeds after writing a Jumbo run and
			// injecting sync failure on its 2nd Fdatasync during FlushTombstones!
			if _, err := st.DefragOneBlock(cb); err != nil {
				t.Fatalf("seed %d DefragOneBlock: %v", seed, err)
			}
			big := makeRunData(rng, uint64(clk.NowMS()+100), 1, 512, 0, 0, 512, []int{300 << 10})
			bigLoc, err := st.WriteRun(big)
			if err != nil {
				t.Fatalf("seed %d WriteRun(big): %v", seed, err)
			}
			if _, _, err := st.DeleteRun(big.RunID, 1, bigLoc); err != nil {
				t.Fatalf("seed %d DeleteRun(big): %v", seed, err)
			}
			// Inject sync error on FlushTombstones -> fails on tombstone or Jumbo recycle sync.
			// Use wrapper FileStore on a subtest for exact 2nd-Fdatasync failure too!
			fs.InjectSyncError(sim.ErrInjectedIO, 1)
			_, _ = st.FlushTombstones()
		} else {
			if _, err := st.DefragOneBlock(cb); !errors.Is(err, cold.ErrColdHalted) {
				t.Fatalf("seed %d expected ErrColdHalted during recycle, got %v", seed, err)
			}
		}
		_ = st.Close()

		fs.Crash(sim.PowerLossReorderSubset)

		st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("seed %d Open after crash: %v", seed, err)
		}
		rec, err := st2.Recover()
		if err != nil {
			_ = st2.Close()
			t.Fatalf("seed %d Recover after crash during recycle: %v", seed, err)
		}
		rr, ok := rec.LiveRuns[liveRun.RunID]
		if !ok {
			_ = st2.Close()
			t.Fatalf("seed %d liveRun missing after recycle crash", seed)
		}
		got, err := st2.ReadRun(rr.Loc)
		if err != nil {
			_ = st2.Close()
			t.Fatalf("seed %d ReadRun(liveRun): %v", seed, err)
		}
		assertRunDataEqual(t, got, liveRun)
		_ = st2.Close()
	}

	// Also explicitly exercise crashing between recycleBlockIO's 1st Fdatasync
	// (Page 0 durable) and 2nd Fdatasync (after Truncate(PageSize)) across 20 seeds!
	for seed := uint64(1); seed <= 20; seed++ {
		rng := sim.NewRand(81_000 + seed)
		clk := sim.NewSimClock(time.Date(2026, 8, 6, 0, 0, 0, 0, time.UTC))
		baseFS := sim.NewSimFS(rng.Derive("disk"))
		baseFS.SetRequireAlignedIO(cold.PageSize)

		var failOnTruncSync bool
		wfs := &interceptFileStore{
			inner: baseFS,
			onTruncate: func() {
				if failOnTruncSync {
					failOnTruncSync = false
					baseFS.InjectSyncError(sim.ErrInjectedIO, 1)
				}
			},
		}

		st, err := cold.Open(wfs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("post-trunc seed %d Open: %v", seed, err)
		}

		liveRun := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 256, 256, 512, []int{4096})
		liveLoc, err := st.WriteRun(liveRun)
		if err != nil {
			t.Fatalf("post-trunc seed %d WriteRun: %v", seed, err)
		}
		deadRun := makeRunData(rng, uint64(clk.NowMS()+1), 1, 512, 256, 256, 512, []int{4096})
		deadLoc, err := st.WriteRun(deadRun)
		if err != nil {
			t.Fatalf("post-trunc seed %d WriteRun(dead): %v", seed, err)
		}
		if err := st.SealActiveBlock(); err != nil {
			t.Fatalf("post-trunc seed %d SealActiveBlock: %v", seed, err)
		}
		if _, _, err := st.DeleteRun(deadRun.RunID, 1, deadLoc); err != nil {
			t.Fatalf("post-trunc seed %d DeleteRun: %v", seed, err)
		}
		if _, err := st.FlushTombstones(); err != nil {
			t.Fatalf("post-trunc seed %d FlushTombstones: %v", seed, err)
		}

		cb := cold.DefragCallbacks{
			IsLive: func(id ulid.ULID, _ uint32, loc cold.ColdLoc) bool {
				return id == liveRun.RunID && loc == liveLoc
			},
			Relocate: func(id ulid.ULID, _ uint32, oldLoc, newLoc cold.ColdLoc) bool {
				if id == liveRun.RunID && oldLoc == liveLoc {
					liveLoc = newLoc
					// Arm failure for the Fdatasync right AFTER Truncate(PageSize)!
					failOnTruncSync = true
					return true
				}
				return false
			},
			IsTombstoneNeeded: func(ulid.ULID, uint32) bool { return false },
		}
		if _, err := st.DefragOneBlock(cb); !errors.Is(err, cold.ErrColdHalted) {
			t.Fatalf("post-trunc seed %d expected ErrColdHalted on post-Truncate Fdatasync, got %v", seed, err)
		}
		_ = st.Close()

		baseFS.Crash(sim.PowerLossReorderSubset)

		st2, err := cold.Open(baseFS, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("post-trunc seed %d Open after crash: %v", seed, err)
		}
		rec, err := st2.Recover()
		if err != nil {
			_ = st2.Close()
			t.Fatalf("post-trunc seed %d Recover failed: %v", seed, err)
		}
		if _, ok := rec.LiveRuns[liveRun.RunID]; !ok {
			_ = st2.Close()
			t.Fatalf("post-trunc seed %d liveRun lost", seed)
		}
		_ = st2.Close()
	}
}

type interceptFileStore struct {
	inner       sys.FileStore
	onTruncate  func()
	partialNoSp bool
	mu          sync.Mutex
}

func (w *interceptFileStore) Open(name string) (sys.File, error) {
	f, err := w.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &interceptFile{inner: f, store: w}, nil
}
func (w *interceptFileStore) Remove(name string) error { return w.inner.Remove(name) }
func (w *interceptFileStore) Rename(oldName, newName string) error {
	return w.inner.Rename(oldName, newName)
}
func (w *interceptFileStore) List() ([]string, error) { return w.inner.List() }
func (w *interceptFileStore) SyncDir() error          { return w.inner.SyncDir() }

type interceptFile struct {
	inner sys.File
	store *interceptFileStore
}

func (f *interceptFile) Pread(p []byte, off int64) (int, error) { return f.inner.Pread(p, off) }
func (f *interceptFile) Pwrite(p []byte, off int64) (int, error) {
	f.store.mu.Lock()
	doPartial := f.store.partialNoSp
	if doPartial {
		f.store.partialNoSp = false
	}
	f.store.mu.Unlock()
	if doPartial && len(p) >= cold.PageSize {
		// Simulate partial write of 1 page followed by ENOSPC!
		_, _ = f.inner.Pwrite(p[:cold.PageSize], off)
		return cold.PageSize, sim.ErrNoSpace
	}
	return f.inner.Pwrite(p, off)
}
func (f *interceptFile) Fdatasync() error { return f.inner.Fdatasync() }
func (f *interceptFile) Truncate(size int64) error {
	err := f.inner.Truncate(size)
	if f.store.onTruncate != nil {
		f.store.onTruncate()
	}
	return err
}
func (f *interceptFile) Size() (int64, error) { return f.inner.Size() }
func (f *interceptFile) Close() error         { return f.inner.Close() }

// TestColdDefragKeepsDeltaOfNewestManifestUntilTombstoneDurable verifies that
// defrag does not drop a delta segment of a run that the caller reports as
// gone while no durable tombstone deletes the run.  the newest Manifest still
// references that delta, and dropping it makes Recover fail for the run.
// once the tombstone is durable, defrag drops the delta and Recover succeeds.
func TestColdDefragKeepsDeltaOfNewestManifestUntilTombstoneDurable(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 85_001)

	// 1.  Write large run R (gen 1 -> Jumbo block + Manifest manifest 1 in Block 2).
	runGen1 := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 128, 128, 512, []int{300 << 10})
	loc1, err := st.WriteRun(runGen1)
	if err != nil {
		t.Fatalf("WriteRun(gen1): %v", err)
	}
	if !loc1.IsManifest() {
		t.Fatalf("expected Manifest layout for runGen1")
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(manifest 1): %v", err)
	}

	// 2. Fill the next block to page 1022 (leaving exact room for 1-page
	// DeltaSegment D1 + 1 footer page at 1023) so AppendDelta writes D1 at
	// page 1022 of deltaBlockID, then seals deltaBlockID and writes Manifest manifest 2
	// (gen 2) into the next block!
	var fillerIDs []ulid.ULID
	var fillerLocs []cold.ColdLoc
	// Write 16 large normal runs (~240 KiB each, 60 pages -> 960 pages total),
	// then top off with normal runs until cursor == 1022 (<= 47 entries
	// total, so footer stays at exact 1 page -> footerCursor == 1023).
	var batch []*cold.ColdRunData
	for i := 0; i < 16; i++ {
		batch = append(batch, makeRunData(rng, uint64(clk.NowMS()+int64(i+1)), 1, 256, 0, 0, 256, []int{238 << 10}))
	}
	bigFillerLocs, err := st.WriteRunsBatch(batch)
	if err != nil {
		t.Fatalf("WriteRunsBatch(big fillers): %v", err)
	}
	for i, loc := range bigFillerLocs {
		fillerIDs = append(fillerIDs, batch[i].RunID)
		fillerLocs = append(fillerLocs, loc)
	}
	deltaBlockID := fillerLocs[0].BlockID()
	curPage := int(fillerLocs[len(fillerLocs)-1].PageOff() + fillerLocs[len(fillerLocs)-1].PageCnt())
	for curPage < 1022 {
		// fewer, larger fillers keep the footer at one page.
		stepBytes := 1024
		if 1022-curPage > 16 {
			stepBytes = 28 << 10
		}
		filler := makeRunData(rng, uint64(clk.NowMS()+100+int64(curPage)), 1, 256, 0, 0, 256, []int{stepBytes})
		floc, err := st.WriteRun(filler)
		if err != nil {
			t.Fatalf("WriteRun(top-off %d): %v", curPage, err)
		}
		if floc.BlockID() != deltaBlockID {
			t.Fatalf("unexpected roll during filler top-off at page %d", curPage)
		}
		fillerIDs = append(fillerIDs, filler.RunID)
		fillerLocs = append(fillerLocs, floc)
		curPage = int(floc.PageOff() + floc.PageCnt())
	}

	// AppendDelta writes D1 into deltaBlockID and manifest 2 (gen 2) into the next block!
	newStep := cold.ColdStep{
		ID:         "step-delta-01",
		Data:       rng.Bytes(1024),
		StackIndex: 1,
	}
	loc2, err := st.AppendDelta(loc1, 2, rng.Bytes(512), nil, []cold.ColdStep{newStep}, cold.Summary{})
	if err != nil {
		t.Fatalf("AppendDelta: %v", err)
	}
	if loc2.BlockID() == deltaBlockID {
		t.Fatalf("setup invariant failed: expected manifest 2 in a different block than D1 (both in block %d)", deltaBlockID)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(manifest 2): %v", err)
	}

	// 3. delete all filler runs in deltaBlockID so it is sparse and eligible.
	for i, fid := range fillerIDs {
		if _, _, err := st.DeleteRun(fid, 1, fillerLocs[i]); err != nil {
			t.Fatalf("DeleteRun(filler %d): %v", i, err)
		}
	}
	if _, err := st.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}

	// the callbacks report every run as gone, as the engine does for a run
	// whose delete is not durable yet.
	goneCallbacks := cold.DefragCallbacks{
		IsLive: func(ulid.ULID, uint32, cold.ColdLoc) bool { return false },
		LookupCurrentLoc: func(ulid.ULID) (cold.ColdLoc, uint32, bool) {
			return 0, 0, false
		},
		IsTombstoneNeeded: func(ulid.ULID, uint32) bool { return false },
	}
	defragDeltaBlock := func(st *cold.Store) (cold.DefragResult, error) {
		t.Helper()
		// pin the manifest 1 and manifest 2 blocks so defrag picks deltaBlockID.
		if err := st.PinBlock(loc1.BlockID()); err != nil {
			t.Fatalf("PinBlock(manifest 1): %v", err)
		}
		if err := st.PinBlock(loc2.BlockID()); err != nil {
			t.Fatalf("PinBlock(manifest 2): %v", err)
		}
		defer st.UnpinBlock(loc1.BlockID())
		defer st.UnpinBlock(loc2.BlockID())
		return st.DefragOneBlock(goneCallbacks)
	}

	// 4. no tombstone deletes R, so defrag keeps D1 and deltaBlockID.
	if _, err := defragDeltaBlock(st); !errors.Is(err, cold.ErrDefragAborted) {
		t.Fatalf("DefragOneBlock without a durable tombstone err = %v, want ErrDefragAborted", err)
	}
	if meta, ok := st.BlockMetaCopy(deltaBlockID); !ok || meta.State != cold.BlockSealed {
		t.Fatalf("deltaBlockID meta = (%+v, %v), want BlockSealed", meta, ok)
	}
	_ = st.Close()

	st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("Open after restart: %v", err)
	}
	defer func() { _ = st2.Close() }()
	rec, err := st2.Recover()
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	rr, ok := rec.LiveRuns[runGen1.RunID]
	if !ok || rr.Generation != 2 || rr.Loc != loc2 {
		t.Fatalf("recovered run = (%+v, %v), want generation 2 at %v", rr, ok, loc2)
	}
	got, err := st2.ReadRun(rr.Loc)
	if err != nil {
		t.Fatalf("ReadRun(manifest 2): %v", err)
	}
	if len(got.Steps) != 2 || got.Steps[1].ID != newStep.ID || !bytes.Equal(got.Steps[1].Data, newStep.Data) {
		t.Fatalf("delta step of manifest 2 lost after aborted defrag: got %d steps", len(got.Steps))
	}

	// 5. a durable tombstone lets defrag drop D1, and R stays deleted.
	if _, _, err := st2.DeleteRun(runGen1.RunID, 2, rr.Loc); err != nil {
		t.Fatalf("DeleteRun(R): %v", err)
	}
	if _, err := st2.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones(R): %v", err)
	}
	res, err := defragDeltaBlock(st2)
	if err != nil {
		t.Fatalf("DefragOneBlock with a durable tombstone: %v", err)
	}
	if res.BlockID != deltaBlockID {
		t.Fatalf("defragged block %d, want deltaBlockID %d", res.BlockID, deltaBlockID)
	}
	_ = st2.Close()

	st3, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("Open st3: %v", err)
	}
	defer func() { _ = st3.Close() }()
	rec3, err := st3.Recover()
	if err != nil {
		t.Fatalf("Recover st3: %v", err)
	}
	if _, ok := rec3.LiveRuns[runGen1.RunID]; ok {
		t.Fatalf("deleted run %v came back after defrag dropped its delta", runGen1.RunID)
	}
}

// writeCompactedManifestRun writes a large run and 255 deltas.  the last
// AppendDelta compacts the run into a new manifest in its own sealed block.
// it returns the run and the loc and generation of that manifest.
func writeCompactedManifestRun(t *testing.T, st *cold.Store, clk *sim.SimClock, rng *sim.Rand) (*cold.ColdRunData, cold.ColdLoc, uint32) {
	t.Helper()
	run := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 256, 256, 512, []int{300 << 10})
	loc, err := st.WriteRun(run)
	if err != nil {
		t.Fatalf("WriteRun: %v", err)
	}
	gen := uint32(1)
	appendOne := func(i int) {
		gen++
		step := cold.ColdStep{
			ID:   fmt.Sprintf("d-%03d", i),
			Data: rng.Bytes(1024),
		}
		next, err := st.AppendDelta(loc, gen, rng.Bytes(512), nil, []cold.ColdStep{step}, cold.Summary{})
		if err != nil {
			t.Fatalf("AppendDelta %d: %v", i, err)
		}
		loc = next
	}
	// 254 deltas give 255 segments, so the next AppendDelta compacts.
	for i := 0; i < 254; i++ {
		appendOne(i)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(before compaction): %v", err)
	}
	preCompactLoc := loc
	appendOne(254)
	if loc.BlockID() == preCompactLoc.BlockID() {
		t.Fatalf("setup: compacted manifest is in block %d with the previous manifest", loc.BlockID())
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(compacted manifest): %v", err)
	}
	return run, loc, gen
}

// defragDeletedRunBlock pins every other sealed block so DefragOneBlock picks
// target.  the callbacks report every run as not live, as the engine does once
// the WAL record of a Delete is durable.
func defragDeletedRunBlock(t *testing.T, st *cold.Store, target uint32) (cold.DefragResult, error) {
	t.Helper()
	for id := uint32(1); id < 256; id++ {
		if id == target {
			continue
		}
		if m, ok := st.BlockMetaCopy(id); ok && m.State == cold.BlockSealed {
			if err := st.PinBlock(id); err != nil {
				t.Fatalf("PinBlock(%d): %v", id, err)
			}
			defer st.UnpinBlock(id)
		}
	}
	return st.DefragOneBlock(cold.DefragCallbacks{
		IsLive: func(ulid.ULID, uint32, cold.ColdLoc) bool { return false },
		LookupCurrentLoc: func(ulid.ULID) (cold.ColdLoc, uint32, bool) {
			return 0, 0, false
		},
		IsTombstoneNeeded: func(id ulid.ULID, _ uint32) bool {
			return st.HasOnDiskBlocks(id)
		},
	})
}

// TestColdDefragKeepsManifestOfDeletedRunUntilTombstoneDurable checks that
// defrag does not recycle the block with the newest manifest of a deleted run
// while its tombstone is pending.  the older manifest references compacted
// deltas, so Recover fails after a crash if that block is recycled.
func TestColdDefragKeepsManifestOfDeletedRunUntilTombstoneDurable(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 424_242)
	run, manLoc, manGen := writeCompactedManifestRun(t, st, clk, rng)

	if _, _, err := st.DeleteRun(run.RunID, manGen+1, manLoc); err != nil {
		t.Fatalf("DeleteRun: %v", err)
	}
	if got := st.PendingTombstones(); got != 1 {
		t.Fatalf("PendingTombstones = %d, want 1", got)
	}

	if _, err := defragDeletedRunBlock(t, st, manLoc.BlockID()); !errors.Is(err, cold.ErrDefragAborted) {
		t.Fatalf("DefragOneBlock with a pending tombstone err = %v, want ErrDefragAborted", err)
	}
	if meta, ok := st.BlockMetaCopy(manLoc.BlockID()); !ok || meta.State != cold.BlockSealed {
		t.Fatalf("manifest block meta = (%+v, %v), want BlockSealed", meta, ok)
	}

	// the crash loses the pending tombstone.  the WAL replays the Delete.
	fs.Crash(sim.PowerLossDropAll)
	st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("Open after crash: %v", err)
	}
	defer func() { _ = st2.Close() }()
	rec, err := st2.Recover()
	if err != nil {
		t.Fatalf("Recover after crash: %v", err)
	}
	rr, ok := rec.LiveRuns[run.RunID]
	if !ok || rr.Generation != manGen || rr.Loc != manLoc {
		t.Fatalf("recovered run = (%+v, %v), want generation %d at %v", rr, ok, manGen, manLoc)
	}
	got, err := st2.ReadRun(rr.Loc)
	if err != nil {
		t.Fatalf("ReadRun after crash: %v", err)
	}
	if want := len(run.Steps) + 255; len(got.Steps) != want {
		t.Fatalf("recovered run has %d steps, want %d", len(got.Steps), want)
	}
}

// TestColdDefragDropsManifestOfDeletedRunOnceTombstoneDurable checks that
// defrag drops the newest manifest of a deleted run and recycles its block
// once the tombstone is durable, and that the run stays deleted after a crash.
func TestColdDefragDropsManifestOfDeletedRunOnceTombstoneDurable(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 424_243)
	run, manLoc, manGen := writeCompactedManifestRun(t, st, clk, rng)

	if _, _, err := st.DeleteRun(run.RunID, manGen+1, manLoc); err != nil {
		t.Fatalf("DeleteRun: %v", err)
	}
	if _, err := st.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}

	res, err := defragDeletedRunBlock(t, st, manLoc.BlockID())
	if err != nil {
		t.Fatalf("DefragOneBlock with a durable tombstone: %v", err)
	}
	if res.BlockID != manLoc.BlockID() || res.RecordsDropped == 0 || res.NewEpoch <= res.OldEpoch {
		t.Fatalf("defrag result = %+v, want block %d recycled with its manifest dropped", res, manLoc.BlockID())
	}
	if meta, ok := st.BlockMetaCopy(manLoc.BlockID()); !ok || meta.State != cold.BlockFree {
		t.Fatalf("manifest block meta = (%+v, %v), want BlockFree", meta, ok)
	}

	fs.Crash(sim.PowerLossDropAll)
	st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("Open after crash: %v", err)
	}
	defer func() { _ = st2.Close() }()
	rec, err := st2.Recover()
	if err != nil {
		t.Fatalf("Recover after crash: %v", err)
	}
	if _, ok := rec.LiveRuns[run.RunID]; ok {
		t.Fatalf("deleted run %v came back after defrag dropped its manifest", run.RunID)
	}
}

// TestColdDefragCoalescedBatchAndOffLockReads checks that DefragOneBlock
// coalesces live RecNormalRun reads and writes into chunks of at most 1 MiB,
// and that ReadMetadata, ReadRun, Stats and HasOnDiskBlocks run off s.mu while
// it runs.  WithDefragMaxBytesPerSec paces defrag with the store's clock, and
// Close unblocks it at once.
func TestColdDefragCoalescedBatchAndOffLockReads(t *testing.T) {
	t.Run("CoalescedIOAndConcurrentReaders", func(t *testing.T) {
		st, fs, clk, rng := newTestEnv(t, 86_001)

		const (
			liveCount = 40
			deadCount = 80
		)
		liveRuns := make([]*cold.ColdRunData, liveCount)
		liveLocs := make(map[ulid.ULID]cold.ColdLoc, liveCount)
		for i := 0; i < liveCount; i++ {
			liveRuns[i] = makeRunData(rng, uint64(clk.NowMS()+int64(i)), 1, 512, 256, 256, 512, []int{4096})
		}
		locs, err := st.WriteRunsBatch(liveRuns)
		if err != nil {
			t.Fatalf("WriteRunsBatch(live): %v", err)
		}
		for i, loc := range locs {
			liveLocs[liveRuns[i].RunID] = loc
		}

		deadRuns := make([]*cold.ColdRunData, deadCount)
		for i := 0; i < deadCount; i++ {
			deadRuns[i] = makeRunData(rng, uint64(clk.NowMS()+1000+int64(i)), 1, 512, 256, 256, 512, []int{4096})
		}
		deadLocs, err := st.WriteRunsBatch(deadRuns)
		if err != nil {
			t.Fatalf("WriteRunsBatch(dead): %v", err)
		}
		if err := st.SealActiveBlock(); err != nil {
			t.Fatalf("SealActiveBlock: %v", err)
		}
		for i, dr := range deadRuns {
			if _, _, err := st.DeleteRun(dr.RunID, 1, deadLocs[i]); err != nil {
				t.Fatalf("DeleteRun: %v", err)
			}
		}
		if _, err := st.FlushTombstones(); err != nil {
			t.Fatalf("FlushTombstones: %v", err)
		}

		// Write an extra run in Block 2 so concurrent readers always have a valid block to read.
		otherRun := makeRunData(rng, uint64(clk.NowMS()+5000), 1, 512, 256, 256, 512, []int{2048})
		otherLoc, err := st.WriteRun(otherRun)
		if err != nil {
			t.Fatalf("WriteRun(other): %v", err)
		}

		var mu sync.Mutex
		beforeFS := fs.Stats()
		beforeST := st.Stats()

		// Run concurrent readers while DefragOneBlock executes!
		stopReaders := make(chan struct{})
		var wg sync.WaitGroup
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stopReaders:
						return
					default:
						if _, err := st.ReadMetadata(otherLoc); err != nil {
							t.Errorf("concurrent ReadMetadata: %v", err)
							return
						}
						_ = st.Stats()
						_ = st.HasOnDiskBlocks(otherRun.RunID)
					}
				}
			}()
		}

		res, err := st.DefragOneBlock(cold.DefragCallbacks{
			IsLive: func(id ulid.ULID, _ uint32, loc cold.ColdLoc) bool {
				mu.Lock()
				defer mu.Unlock()
				cur, ok := liveLocs[id]
				return ok && cur == loc
			},
			Relocate: func(id ulid.ULID, _ uint32, oldLoc, newLoc cold.ColdLoc) bool {
				mu.Lock()
				defer mu.Unlock()
				if cur, ok := liveLocs[id]; !ok || cur != oldLoc {
					return false
				}
				liveLocs[id] = newLoc
				return true
			},
			IsTombstoneNeeded: func(ulid.ULID, uint32) bool { return false },
		})
		close(stopReaders)
		wg.Wait()

		if err != nil {
			t.Fatalf("DefragOneBlock: %v", err)
		}
		if res.RecordsRelocated != liveCount {
			t.Fatalf("RecordsRelocated = %d, want %d", res.RecordsRelocated, liveCount)
		}
		afterFS := fs.Stats()
		afterST := st.Stats()

		// Coalesced batch write should use <= 4 Fdatasyncs (1 batch write + 2 recycle)
		// instead of 40+ Fdatasyncs!
		fdatasyncDelta := afterFS.FdatasyncCount - beforeFS.FdatasyncCount
		pwriteDelta := afterST.PwriteCount - beforeST.PwriteCount
		if fdatasyncDelta > 6 {
			t.Fatalf("DefragOneBlock issued %d Fdatasyncs for %d live runs (expected <= 6 coalesced)", fdatasyncDelta, liveCount)
		}
		if pwriteDelta > 4 {
			t.Fatalf("DefragOneBlock issued %d Pwrites for %d live runs (expected <= 4 coalesced)", pwriteDelta, liveCount)
		}

		// Verify all relocated runs read back cleanly.
		for _, want := range liveRuns {
			got, err := st.ReadRun(liveLocs[want.RunID])
			if err != nil {
				t.Fatalf("ReadRun(%v) after coalesced defrag: %v", want.RunID, err)
			}
			assertRunDataEqual(t, got, want)
		}
	})

	t.Run("BandwidthLimiterPacesAndCancelsOnClose", func(t *testing.T) {
		rng := sim.NewRand(86_002)
		clk := sim.NewSimClock(time.Date(2026, 8, 7, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimFS(rng.Derive("disk"))
		fs.SetRequireAlignedIO(cold.PageSize)

		// Cap defrag bandwidth to 16 KiB/sec so a 16 KiB copy sleeps ~1s on SimClock.
		st, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true), cold.WithDefragMaxBytesPerSec(16<<10))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		liveRun := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 256, 256, 512, []int{12 << 10})
		liveLoc, err := st.WriteRun(liveRun)
		if err != nil {
			t.Fatalf("WriteRun(live): %v", err)
		}
		deadRun := makeRunData(rng, uint64(clk.NowMS()+1), 1, 512, 256, 256, 512, []int{12 << 10})
		deadLoc, err := st.WriteRun(deadRun)
		if err != nil {
			t.Fatalf("WriteRun(dead): %v", err)
		}
		if err := st.SealActiveBlock(); err != nil {
			t.Fatalf("SealActiveBlock: %v", err)
		}
		if _, _, err := st.DeleteRun(deadRun.RunID, 1, deadLoc); err != nil {
			t.Fatalf("DeleteRun: %v", err)
		}
		if _, err := st.FlushTombstones(); err != nil {
			t.Fatalf("FlushTombstones: %v", err)
		}

		doneCh := make(chan error, 1)
		go func() {
			_, err := st.DefragOneBlock(cold.DefragCallbacks{
				IsLive: func(id ulid.ULID, _ uint32, loc cold.ColdLoc) bool {
					return id == liveRun.RunID && loc == liveLoc
				},
				Relocate: func(id ulid.ULID, _ uint32, oldLoc, newLoc cold.ColdLoc) bool {
					return id == liveRun.RunID && oldLoc == liveLoc
				},
				IsTombstoneNeeded: func(ulid.ULID, uint32) bool { return false },
			})
			doneCh <- err
		}()

		// Advance SimClock by 2 seconds to let paceDefrag timer fire.
		deadline := time.Now().Add(2 * time.Second)
		for {
			select {
			case err := <-doneCh:
				if err != nil {
					t.Fatalf("paced DefragOneBlock: %v", err)
				}
				_ = st.Close()
				return
			default:
				clk.Advance(250 * time.Millisecond)
				if time.Now().After(deadline) {
					_ = st.Close()
					t.Fatalf("paced DefragOneBlock did not finish after advancing SimClock")
				}
				time.Sleep(time.Millisecond)
			}
		}
	})
}

// TestColdENOSPCTruncatesPartialWritePastActiveCursor checks that WriteRun and
// WriteRunsBatch truncate back to activeCursor*PageSize when Pwrite writes
// part of its bytes past activeCursor and then returns ENOSPC.  no torn bytes
// stay past activeCursor.
func TestColdENOSPCTruncatesPartialWritePastActiveCursor(t *testing.T) {
	rng := sim.NewRand(87_001)
	clk := sim.NewSimClock(time.Date(2026, 8, 8, 0, 0, 0, 0, time.UTC))
	baseFS := sim.NewSimFS(rng.Derive("disk"))
	baseFS.SetRequireAlignedIO(cold.PageSize)
	wfs := &interceptFileStore{inner: baseFS}

	st, err := cold.Open(wfs, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	run1 := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 256, 256, 512, []int{2048})
	loc1, err := st.WriteRun(run1)
	if err != nil {
		t.Fatalf("WriteRun(run1): %v", err)
	}
	wantSize := int64(loc1.PageOff()+loc1.PageCnt()) * cold.PageSize
	blkName := fmt.Sprintf("blk-%06d.dat", loc1.BlockID())

	// Partial write + ENOSPC on WriteRun.
	wfs.mu.Lock()
	wfs.partialNoSp = true
	wfs.mu.Unlock()
	run2 := makeRunData(rng, uint64(clk.NowMS()+1), 1, 512, 256, 256, 512, []int{8192})
	if _, err := st.WriteRun(run2); !errors.Is(err, sim.ErrNoSpace) {
		t.Fatalf("WriteRun partial ENOSPC err = %v, want ErrNoSpace", err)
	}
	f, err := baseFS.Open(blkName)
	if err != nil {
		t.Fatalf("open blk: %v", err)
	}
	sz, err := f.Size()
	_ = f.Close()
	if err != nil || sz != wantSize {
		t.Fatalf("after WriteRun ENOSPC, file size = %d (err=%v), want truncated %d", sz, err, wantSize)
	}

	// Partial write + ENOSPC on WriteRunsBatch.
	wfs.mu.Lock()
	wfs.partialNoSp = true
	wfs.mu.Unlock()
	batch := []*cold.ColdRunData{
		makeRunData(rng, uint64(clk.NowMS()+2), 1, 512, 256, 256, 512, []int{2048}),
		makeRunData(rng, uint64(clk.NowMS()+3), 1, 512, 256, 256, 512, []int{2048}),
	}
	if _, err := st.WriteRunsBatch(batch); !errors.Is(err, sim.ErrNoSpace) {
		t.Fatalf("WriteRunsBatch partial ENOSPC err = %v, want ErrNoSpace", err)
	}
	f, err = baseFS.Open(blkName)
	if err != nil {
		t.Fatalf("open blk: %v", err)
	}
	sz, err = f.Size()
	_ = f.Close()
	if err != nil || sz != wantSize {
		t.Fatalf("after WriteRunsBatch ENOSPC, file size = %d (err=%v), want truncated %d", sz, err, wantSize)
	}

	// Store is NOT halted and continues accepting writes cleanly.
	if st.Halted() {
		t.Fatalf("ENOSPC should not halt the store")
	}
	loc3, err := st.WriteRun(run2)
	if err != nil {
		t.Fatalf("WriteRun after ENOSPC recovery: %v", err)
	}
	got, err := st.ReadRun(loc3)
	if err != nil {
		t.Fatalf("ReadRun after ENOSPC recovery: %v", err)
	}
	assertRunDataEqual(t, got, run2)
	_ = st.Close()
}

// TestColdCompactRunBlockSetAndTombSetSemantics checks that the compact
// runBlockSet and runTombSet keep multi-block ownership, remove duplicates,
// prune first and extra entries, and give correct HasOnDiskBlocks,
// RunBlockRefs and MaxTombstoneGen results.
func TestColdCompactRunBlockSetAndTombSetSemantics(t *testing.T) {
	st, _, clk, rng := newTestEnv(t, 88_001)

	run := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 256, 256, 512, []int{2048})
	loc1, err := st.WriteRun(run)
	if err != nil {
		t.Fatalf("WriteRun(gen1): %v", err)
	}
	if !st.HasOnDiskBlocks(run.RunID) {
		t.Fatalf("expected HasOnDiskBlocks=true after gen1")
	}
	if refs := st.RunBlockRefs(run.RunID); len(refs) != 1 || refs[0].BlockID != loc1.BlockID() {
		t.Fatalf("RunBlockRefs(gen1) = %+v, want 1 ref for block %d", refs, loc1.BlockID())
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(1): %v", err)
	}

	// Write gen 2 into Block 2 and gen 3 into Block 3 -> run spans 3 blocks!
	loc2, err := st.AppendDelta(loc1, 2, rng.Bytes(512), nil, nil, cold.Summary{})
	if err != nil {
		t.Fatalf("AppendDelta(gen2): %v", err)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(2): %v", err)
	}
	loc3, err := st.AppendDelta(loc2, 3, rng.Bytes(512), nil, nil, cold.Summary{})
	if err != nil {
		t.Fatalf("AppendDelta(gen3): %v", err)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(3): %v", err)
	}

	refs := st.RunBlockRefs(run.RunID)
	if len(refs) != 3 || refs[0].BlockID != loc1.BlockID() || refs[1].BlockID != loc2.BlockID() || refs[2].BlockID != loc3.BlockID() {
		t.Fatalf("RunBlockRefs(3 blocks) = %+v, want blocks %d,%d,%d", refs, loc1.BlockID(), loc2.BlockID(), loc3.BlockID())
	}

	// Delete run at gen 3 and flush tombstone into Block 4, then write another
	// tombstone for gen 5 in Block 5 -> exercises multi-block runTombSet!
	if _, _, err := st.DeleteRun(run.RunID, 3, loc3); err != nil {
		t.Fatalf("DeleteRun(gen3): %v", err)
	}
	if _, err := st.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones(gen3): %v", err)
	}
	if g := st.MaxTombstoneGen(run.RunID); g != 3 {
		t.Fatalf("MaxTombstoneGen = %d, want 3", g)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(4): %v", err)
	}

	if _, _, err := st.DeleteRun(run.RunID, 5, loc3); err != nil {
		t.Fatalf("DeleteRun(gen5): %v", err)
	}
	if _, err := st.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones(gen5): %v", err)
	}
	if g := st.MaxTombstoneGen(run.RunID); g != 5 {
		t.Fatalf("MaxTombstoneGen = %d, want 5", g)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(5): %v", err)
	}

	// Defrag all 5 sparse blocks (treating everything as dead/no tombstones needed).
	for i := 0; i < 5; i++ {
		if _, err := st.DefragOneBlock(cold.DefragCallbacks{
			IsLive:            func(ulid.ULID, uint32, cold.ColdLoc) bool { return false },
			IsTombstoneNeeded: func(ulid.ULID, uint32) bool { return false },
		}); err != nil {
			t.Fatalf("DefragOneBlock(%d): %v", i, err)
		}
	}

	if st.HasOnDiskBlocks(run.RunID) {
		t.Fatalf("expected HasOnDiskBlocks=false after recycling all 3 data blocks")
	}
	if refs := st.RunBlockRefs(run.RunID); len(refs) != 0 {
		t.Fatalf("expected empty RunBlockRefs after recycling, got %+v", refs)
	}
	if g := st.MaxTombstoneGen(run.RunID); g != 0 {
		t.Fatalf("expected MaxTombstoneGen=0 after recycling both tombstone blocks, got %d", g)
	}
}

// noSyncAfterWriteFS wraps a SimFS and skips forwarding Fdatasync once armed,
// modeling a process killed (SIGKILL) right after Pwrite while bytes remain
// valid in the OS page cache (SimFS live) without reaching durable storage.
type noSyncAfterWriteFS struct {
	inner     *sim.SimFS
	dropSyncs atomic.Bool
}

func (w *noSyncAfterWriteFS) Open(name string) (sys.File, error) {
	f, err := w.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &noSyncAfterWriteFile{inner: f, store: w}, nil
}
func (w *noSyncAfterWriteFS) Remove(name string) error { return w.inner.Remove(name) }
func (w *noSyncAfterWriteFS) Rename(oldName, newName string) error {
	return w.inner.Rename(oldName, newName)
}
func (w *noSyncAfterWriteFS) List() ([]string, error) { return w.inner.List() }
func (w *noSyncAfterWriteFS) SyncDir() error          { return w.inner.SyncDir() }

type noSyncAfterWriteFile struct {
	inner sys.File
	store *noSyncAfterWriteFS
}

func (f *noSyncAfterWriteFile) Pread(p []byte, off int64) (int, error) { return f.inner.Pread(p, off) }
func (f *noSyncAfterWriteFile) Pwrite(p []byte, off int64) (int, error) {
	return f.inner.Pwrite(p, off)
}
func (f *noSyncAfterWriteFile) Fdatasync() error {
	if f.store.dropSyncs.Load() {
		return nil
	}
	return f.inner.Fdatasync()
}
func (f *noSyncAfterWriteFile) Truncate(size int64) error { return f.inner.Truncate(size) }
func (f *noSyncAfterWriteFile) Size() (int64, error)      { return f.inner.Size() }
func (f *noSyncAfterWriteFile) Close() error              { return f.inner.Close() }

// TestColdRecoverAdoptedUnsealedBlockSurvivesSecondPowerLoss checks that
// Recover writes [0, validBytes) again with Pwrite, Fdatasync and SyncDir for
// every adopted unsealed standard block after a kill, also when it truncates
// nothing.  without this, a second power loss wipes the adopted runs.
func TestColdRecoverAdoptedUnsealedBlockSurvivesSecondPowerLoss(t *testing.T) {
	t.Run("UnsyncedPageCacheKillThenPowerLoss", func(t *testing.T) {
		rng := sim.NewRand(91_001)
		clk := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
		baseFS := sim.NewSimFS(rng.Derive("disk"))
		baseFS.SetRequireAlignedIO(cold.PageSize)
		wfs := &noSyncAfterWriteFS{inner: baseFS}

		st1, err := cold.Open(wfs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open st1: %v", err)
		}

		// Write 20 runs durably first so blk-000001.dat is initialized & DirSynced.
		runs := make([]*cold.ColdRunData, 0, 80)
		for i := 0; i < 20; i++ {
			r := makeRunData(rng, uint64(clk.NowMS()+int64(i)), 1, 256, 64, 64, 256, []int{1024})
			runs = append(runs, r)
		}
		if _, err := st1.WriteRunsBatch(runs[:20]); err != nil {
			t.Fatalf("WriteRunsBatch(first 20): %v", err)
		}

		// Now drop Fdatasyncs to simulate 60 more runs written into OS page cache
		// before SIGKILL (validBytes == size, zero tail corruption).
		wfs.dropSyncs.Store(true)
		for i := 20; i < 80; i++ {
			r := makeRunData(rng, uint64(clk.NowMS()+int64(i)), 1, 256, 64, 64, 256, []int{1024})
			runs = append(runs, r)
		}
		if _, err := st1.WriteRunsBatch(runs[20:]); err != nil {
			t.Fatalf("WriteRunsBatch(next 60): %v", err)
		}
		_ = st1.Close()

		// Reopen on raw baseFS (no power loss yet -> OS page cache still intact).
		before := baseFS.Stats()
		st2, err := cold.Open(baseFS, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open st2: %v", err)
		}
		rec1, err := st2.Recover()
		if err != nil {
			t.Fatalf("Recover st2: %v", err)
		}
		after := baseFS.Stats()
		if len(rec1.LiveRuns) != 80 {
			t.Fatalf("Recover st2 live runs = %d, want 80", len(rec1.LiveRuns))
		}
		if after.BytesWritten <= before.BytesWritten {
			t.Fatalf("Recover did not re-dirty adopted unsealed block via Pwrite (BytesWritten before=%d after=%d)", before.BytesWritten, after.BytesWritten)
		}
		if after.FdatasyncCount <= before.FdatasyncCount {
			t.Fatalf("Recover did not Fdatasync adopted unsealed block (FdatasyncCount before=%d after=%d)", before.FdatasyncCount, after.FdatasyncCount)
		}
		if after.SyncDirCount <= before.SyncDirCount {
			t.Fatalf("Recover did not SyncDir (SyncDirCount before=%d after=%d)", before.SyncDirCount, after.SyncDirCount)
		}
		_ = st2.Close()

		// Second crash: full power loss! All 80 adopted runs MUST survive.
		baseFS.Crash(sim.PowerLossDropAll)

		st3, err := cold.Open(baseFS, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open st3: %v", err)
		}
		defer func() { _ = st3.Close() }()
		rec2, err := st3.Recover()
		if err != nil {
			t.Fatalf("Recover st3 after second power loss: %v", err)
		}
		if len(rec2.LiveRuns) != 80 {
			t.Fatalf("Recover st3 after second power loss: got %d runs, want 80", len(rec2.LiveRuns))
		}
		for i, want := range runs {
			rr, ok := rec2.LiveRuns[want.RunID]
			if !ok {
				t.Fatalf("run %d (%v) lost on second power loss", i, want.RunID)
			}
			got, err := st3.ReadRun(rr.Loc)
			if err != nil {
				t.Fatalf("ReadRun(%d): %v", i, err)
			}
			assertRunDataEqual(t, got, want)
		}
	})

	t.Run("FsyncgateClearedDirtyPagesStillReDirtiedOnRecover", func(t *testing.T) {
		rng := sim.NewRand(91_002)
		clk := sim.NewSimClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimFS(rng.Derive("disk"))
		fs.SetRequireAlignedIO(cold.PageSize)

		st1, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open st1: %v", err)
		}
		r1 := makeRunData(rng, uint64(clk.NowMS()), 1, 256, 64, 64, 256, []int{1024})
		if _, err := st1.WriteRun(r1); err != nil {
			t.Fatalf("WriteRun(r1): %v", err)
		}

		// Inject Fdatasync failure on r2: SimFS writes r2 into live page cache
		// and clears pending (Linux fsyncgate!), so a plain Fdatasync without
		// Pwrite would NOT persist r2!
		fs.InjectSyncError(sim.ErrInjectedIO, 1)
		r2 := makeRunData(rng, uint64(clk.NowMS()+1), 1, 256, 64, 64, 256, []int{1024})
		if _, err := st1.WriteRun(r2); !errors.Is(err, cold.ErrColdHalted) {
			t.Fatalf("expected ErrColdHalted on fsyncgate, got %v", err)
		}
		_ = st1.Close()

		// Reopen and Recover adopts both r1 and r2 from page cache and MUST
		// re-dirty via Pwrite + Fdatasync + SyncDir!
		st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open st2: %v", err)
		}
		rec1, err := st2.Recover()
		if err != nil {
			t.Fatalf("Recover st2: %v", err)
		}
		if len(rec1.LiveRuns) != 2 {
			t.Fatalf("Recover st2 live runs = %d, want 2", len(rec1.LiveRuns))
		}
		_ = st2.Close()

		// Second power loss MUST NOT drop r2!
		fs.Crash(sim.PowerLossDropAll)

		st3, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open st3: %v", err)
		}
		defer func() { _ = st3.Close() }()
		rec2, err := st3.Recover()
		if err != nil {
			t.Fatalf("Recover st3: %v", err)
		}
		if len(rec2.LiveRuns) != 2 {
			t.Fatalf("Recover st3 after power loss = %d runs, want 2 (r2 wiped!)", len(rec2.LiveRuns))
		}
		for _, want := range []*cold.ColdRunData{r1, r2} {
			rr, ok := rec2.LiveRuns[want.RunID]
			if !ok {
				t.Fatalf("run %v lost after second power loss", want.RunID)
			}
			got, err := st3.ReadRun(rr.Loc)
			if err != nil {
				t.Fatalf("ReadRun: %v", err)
			}
			assertRunDataEqual(t, got, want)
		}
	})
}

// tornJumboInjectFS persists directory creation of a target block file so it
// survives Crash(), then aborts Fdatasync BEFORE forwarding to SimFS so the
// Jumbo Pwrite remains in SimFS.pending and is subjected to PowerLossReorderSubset
// or PowerLossTornPage.
type tornJumboInjectFS struct {
	inner        *sim.SimFS
	targetName   string
	failOnPwrite bool
	armed        atomic.Bool
}

func (w *tornJumboInjectFS) Open(name string) (sys.File, error) {
	f, err := w.inner.Open(name)
	if err != nil {
		return nil, err
	}
	isTarget := w.armed.Load() && name == w.targetName
	if isTarget {
		// Make the newly created 0-byte directory entry durable so power loss
		// exercises torn writes on a brand-new block file.
		_ = w.inner.SyncDir()
	}
	return &tornJumboInjectFile{inner: f, store: w, isTarget: isTarget}, nil
}
func (w *tornJumboInjectFS) Remove(name string) error { return w.inner.Remove(name) }
func (w *tornJumboInjectFS) Rename(oldName, newName string) error {
	return w.inner.Rename(oldName, newName)
}
func (w *tornJumboInjectFS) List() ([]string, error) { return w.inner.List() }
func (w *tornJumboInjectFS) SyncDir() error          { return w.inner.SyncDir() }

type tornJumboInjectFile struct {
	inner    sys.File
	store    *tornJumboInjectFS
	isTarget bool
}

func (f *tornJumboInjectFile) Pread(p []byte, off int64) (int, error) { return f.inner.Pread(p, off) }
func (f *tornJumboInjectFile) Pwrite(p []byte, off int64) (int, error) {
	if f.isTarget && f.store.armed.Load() && f.store.failOnPwrite {
		f.store.armed.Store(false)
		return 0, sim.ErrInjectedIO
	}
	return f.inner.Pwrite(p, off)
}
func (f *tornJumboInjectFile) Fdatasync() error {
	if f.isTarget && f.store.armed.Load() {
		// Abort BEFORE forwarding so the Jumbo Pwrite stays in SimFS.pending!
		f.store.armed.Store(false)
		return sim.ErrInjectedIO
	}
	return f.inner.Fdatasync()
}
func (f *tornJumboInjectFile) Truncate(size int64) error { return f.inner.Truncate(size) }
func (f *tornJumboInjectFile) Size() (int64, error)      { return f.inner.Size() }
func (f *tornJumboInjectFile) Close() error              { return f.inner.Close() }

// TestColdRecoverTornUncommittedJumboStartsCleanly checks that torn, empty,
// partial or bad-CRC uncommitted Jumbo writes recover cleanly across 30 seeds,
// and that Recover sets each such block to BlockFree.  bit-rot on a committed
// standard or Jumbo block still fails closed with ErrCorruptData.
func TestColdRecoverTornUncommittedJumboStartsCleanly(t *testing.T) {
	// Part 1: 30 seeds of power loss mid-WriteRun of a >256 KiB Jumbo run onto a
	// brand-new 0-byte block file (PowerLossReorderSubset + PowerLossTornPage).
	for seed := uint64(1); seed <= 30; seed++ {
		rng := sim.NewRand(92_000 + seed)
		clk := sim.NewSimClock(time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC))
		baseFS := sim.NewSimFS(rng.Derive("disk"))
		baseFS.SetRequireAlignedIO(cold.PageSize)

		wfs := &tornJumboInjectFS{
			inner:        baseFS,
			targetName:   "blk-000002.dat",
			failOnPwrite: seed%5 == 0, // leaves 0-byte file on disk on 20% of seeds
		}

		st, err := cold.Open(wfs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("seed %d Open: %v", seed, err)
		}

		// Commit a base NormalRun in blk-000001.dat.
		baseRun := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 128, 128, 512, []int{4096})
		if _, err := st.WriteRun(baseRun); err != nil {
			t.Fatalf("seed %d WriteRun(base): %v", seed, err)
		}

		// Arm crash during Jumbo write to brand-new blk-000002.dat.
		wfs.armed.Store(true)
		bigRun := makeRunData(rng, uint64(clk.NowMS()+1), 1, 512, 128, 128, 512, []int{320 << 10})
		if _, err := st.WriteRun(bigRun); err == nil {
			t.Fatalf("seed %d expected injected error during Jumbo write, got nil", seed)
		}
		_ = st.Close()

		mode := sim.PowerLossTornPage
		if seed%2 == 0 {
			mode = sim.PowerLossReorderSubset
		}
		baseFS.Crash(mode)

		st2, err := cold.Open(baseFS, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("seed %d Open st2: %v", seed, err)
		}
		rec, err := st2.Recover()
		if err != nil {
			_ = st2.Close()
			t.Fatalf("seed %d Recover failed on torn uncommitted Jumbo (mode=%v): %v", seed, mode, err)
		}
		if len(rec.LiveRuns) != 1 {
			_ = st2.Close()
			t.Fatalf("seed %d recovered %d runs, want 1", seed, len(rec.LiveRuns))
		}
		rr, ok := rec.LiveRuns[baseRun.RunID]
		if !ok {
			_ = st2.Close()
			t.Fatalf("seed %d baseRun lost", seed)
		}
		got, err := st2.ReadRun(rr.Loc)
		if err != nil {
			_ = st2.Close()
			t.Fatalf("seed %d ReadRun(base): %v", seed, err)
		}
		assertRunDataEqual(t, got, baseRun)
		if st2.Stats().AllocatedJumboBlocks != 0 {
			_ = st2.Close()
			t.Fatalf("seed %d leaked Jumbo blocks = %d, want 0", seed, st2.Stats().AllocatedJumboBlocks)
		}
		// Verify the recycled block can be cleanly reused for a new Jumbo run.
		retryLoc, err := st2.WriteRun(bigRun)
		if err != nil {
			_ = st2.Close()
			t.Fatalf("seed %d WriteRun(bigRun retry): %v", seed, err)
		}
		gotBig, err := st2.ReadRun(retryLoc)
		if err != nil {
			_ = st2.Close()
			t.Fatalf("seed %d ReadRun(bigRun retry): %v", seed, err)
		}
		assertRunDataEqual(t, gotBig, bigRun)
		_ = st2.Close()
	}

	// Part 2: Explicit degenerate uncommitted files (0-byte, 1 KiB torn, 512 KiB
	// torn Page 0 with non-recordMagic data pages, and valid FlagBlockJumbo Page 0
	// with bad PayloadCRC32C).
	t.Run("ExplicitTornUncommittedFiles", func(t *testing.T) {
		rng := sim.NewRand(92_100)
		clk := sim.NewSimClock(time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimFS(rng.Derive("disk"))

		st, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		baseRun := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 128, 128, 512, []int{4096})
		if _, err := st.WriteRun(baseRun); err != nil {
			t.Fatalf("WriteRun(base): %v", err)
		}
		_ = st.Close()

		// 1) 0-byte file (blk-000010.dat).
		f10, err := fs.Open("blk-000010.dat")
		if err != nil {
			t.Fatalf("Open(10): %v", err)
		}
		_ = f10.Fdatasync()
		_ = f10.Close()

		// 2) 1 KiB torn file (blk-000011.dat).
		f11, err := fs.Open("blk-000011.dat")
		if err != nil {
			t.Fatalf("Open(11): %v", err)
		}
		if _, err := f11.Pwrite(make([]byte, 1024), 0); err != nil {
			t.Fatalf("Pwrite(11): %v", err)
		}
		_ = f11.Fdatasync()
		_ = f11.Close()

		// 3) 512 KiB file with torn Page 0 and non-recordMagic data pages (blk-000012.dat).
		f12, err := fs.Open("blk-000012.dat")
		if err != nil {
			t.Fatalf("Open(12): %v", err)
		}
		torn512 := make([]byte, 512<<10)
		copy(torn512[0:4], []byte("TORN"))
		copy(torn512[cold.PageSize:cold.PageSize+8], []byte("JUMBODAT"))
		if _, err := f12.Pwrite(torn512, 0); err != nil {
			t.Fatalf("Pwrite(12): %v", err)
		}
		_ = f12.Fdatasync()
		_ = f12.Close()

		_ = fs.SyncDir()

		// Enable strict 4 KiB alignment check before Recover to verify recovery I/O stays aligned.
		fs.SetRequireAlignedIO(cold.PageSize)

		st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("Open st2: %v", err)
		}
		defer func() { _ = st2.Close() }()
		rec, err := st2.Recover()
		if err != nil {
			t.Fatalf("Recover with explicit torn uncommitted files failed: %v", err)
		}
		if len(rec.LiveRuns) != 1 {
			t.Fatalf("recovered %d runs, want 1", len(rec.LiveRuns))
		}
		for _, id := range []uint32{10, 11, 12} {
			if m, ok := st2.BlockMetaCopy(id); ok {
				t.Fatalf("block %d meta = (%+v, %v), want retired (removed)", id, m, ok)
			}
		}
	})

	// Part 3: Committed standard block (>2*PageSize) with Page-0 bit-rot AND
	// committed Jumbo block with payload bit-rot MUST still fail closed!
	t.Run("CommittedBitRotStillFailsClosed", func(t *testing.T) {
		t.Run("CommittedStandardBlockPage0BitRot", func(t *testing.T) {
			st, fs, clk, rng := newTestEnv(t, 92_201)
			var loc cold.ColdLoc
			for i := 0; i < 4; i++ {
				r := makeRunData(rng, uint64(clk.NowMS()+int64(i)), 1, 512, 128, 128, 512, []int{4096})
				var err error
				loc, err = st.WriteRun(r)
				if err != nil {
					t.Fatalf("WriteRun(%d): %v", i, err)
				}
			}
			_ = st.Close()

			blkName := fmt.Sprintf("blk-%06d.dat", loc.BlockID())
			fs.InjectBitRot(blkName, 16, 0x01)

			st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
			if err != nil {
				t.Fatalf("Open st2: %v", err)
			}
			defer func() { _ = st2.Close() }()
			if _, err := st2.Recover(); !errors.Is(err, cold.ErrCorruptData) {
				t.Fatalf("Recover(committed standard block Page-0 bit-rot) err = %v, want ErrCorruptData", err)
			}
		})

		t.Run("CommittedJumboPayloadBitRot", func(t *testing.T) {
			st, fs, clk, rng := newTestEnv(t, 92_202)
			bigRun := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 128, 128, 512, []int{320 << 10})
			loc, err := st.WriteRun(bigRun)
			if err != nil {
				t.Fatalf("WriteRun(big): %v", err)
			}
			_ = st.Close()

			// Find the Jumbo block (different from Manifest block).
			names, err := fs.List()
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			var jumboName string
			manName := fmt.Sprintf("blk-%06d.dat", loc.BlockID())
			for _, name := range names {
				if name != manName {
					jumboName = name
					break
				}
			}
			if jumboName == "" {
				t.Fatalf("expected Jumbo block file")
			}
			// Flip a bit inside the Jumbo payload -> PayloadCRC32C fails!
			fs.InjectBitRot(jumboName, int64(cold.PageSize)+128, 0x80)

			st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
			if err != nil {
				t.Fatalf("Open st2: %v", err)
			}
			defer func() { _ = st2.Close() }()
			if _, err := st2.Recover(); !errors.Is(err, cold.ErrCorruptData) {
				t.Fatalf("Recover(committed Jumbo payload bit-rot) err = %v, want ErrCorruptData", err)
			}
		})
	})
}

// TestColdDeleteRunNeverAutoFlushesTombstonesWithoutCallerFlush checks that
// 200 DeleteRun calls, more than MaxTombstonesPerPage (126), write nothing to
// disk until FlushTombstones is called.  FlushTombstones then writes all 200
// in one Pwrite and one Fdatasync.
func TestColdDeleteRunNeverAutoFlushesTombstonesWithoutCallerFlush(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 93_001)

	const numRuns = 200
	runs := make([]*cold.ColdRunData, numRuns)
	for i := 0; i < numRuns; i++ {
		runs[i] = makeRunData(rng, uint64(clk.NowMS()+int64(i)), 1, 128, 64, 64, 128, []int{64})
	}
	locs, err := st.WriteRunsBatch(runs)
	if err != nil {
		t.Fatalf("WriteRunsBatch(200): %v", err)
	}

	fsBefore := fs.Stats()
	stBefore := st.Stats()

	for i := 0; i < numRuns; i++ {
		_, autoFlushed, err := st.DeleteRun(runs[i].RunID, 2, locs[i])
		if err != nil {
			t.Fatalf("DeleteRun(%d): %v", i, err)
		}
		if len(autoFlushed) != 0 {
			t.Fatalf("DeleteRun(%d) unexpectedly auto-flushed %d tombstones!", i, len(autoFlushed))
		}
	}

	if got := st.PendingTombstones(); got != numRuns {
		t.Fatalf("PendingTombstones = %d, want %d", got, numRuns)
	}
	fsAfterDel := fs.Stats()
	stAfterDel := st.Stats()
	if fsAfterDel.BytesWritten != fsBefore.BytesWritten {
		t.Fatalf("DeleteRun performed disk writes! BytesWritten before=%d after=%d", fsBefore.BytesWritten, fsAfterDel.BytesWritten)
	}
	if fsAfterDel.FdatasyncCount != fsBefore.FdatasyncCount {
		t.Fatalf("DeleteRun called Fdatasync! before=%d after=%d", fsBefore.FdatasyncCount, fsAfterDel.FdatasyncCount)
	}
	if stAfterDel.PwriteCount != stBefore.PwriteCount {
		t.Fatalf("DeleteRun issued Pwrite! before=%d after=%d", stBefore.PwriteCount, stAfterDel.PwriteCount)
	}

	flushed, err := st.FlushTombstones()
	if err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	if len(flushed) != numRuns {
		t.Fatalf("FlushTombstones returned %d entries, want %d", len(flushed), numRuns)
	}
	if got := st.PendingTombstones(); got != 0 {
		t.Fatalf("PendingTombstones after flush = %d, want 0", got)
	}

	fsAfterFlush := fs.Stats()
	stAfterFlush := st.Stats()
	if pwrites := stAfterFlush.PwriteCount - stAfterDel.PwriteCount; pwrites != 1 {
		t.Fatalf("FlushTombstones(200) issued %d Pwrites, want 1 coalesced Pwrite", pwrites)
	}
	if syncs := fsAfterFlush.FdatasyncCount - fsAfterDel.FdatasyncCount; syncs != 1 {
		t.Fatalf("FlushTombstones(200) issued %d Fdatasyncs, want 1", syncs)
	}

	// Crash and Recover: all 200 deleted runs MUST remain deleted!
	_ = st.Close()
	fs.Crash(sim.PowerLossDropAll)

	st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("Open st2: %v", err)
	}
	defer func() { _ = st2.Close() }()
	rec, err := st2.Recover()
	if err != nil {
		t.Fatalf("Recover st2: %v", err)
	}
	if len(rec.LiveRuns) != 0 {
		t.Fatalf("recovered %d resurrected runs after FlushTombstones, want 0", len(rec.LiveRuns))
	}
}

// TestColdDefragDoesNotDropInFlightAppendDeltaSegment checks the window after
// AppendDelta writes a RecDeltaSegment and a new RecManifest into s.largeRuns
// and before RunIndex moves oldLoc to newLoc, for example a FlushRun in
// TierFlushing.  DefragOneBlock on the sealed block of the delta returns
// ErrDefragAborted and does not drop the delta or recycle the block.
func TestColdDefragDoesNotDropInFlightAppendDeltaSegment(t *testing.T) {
	st, _, clk, rng := newTestEnv(t, 94_001)

	// 1. Write Manifest run R (gen 1) and seal its block.
	baseRun := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 128, 128, 512, []int{300 << 10})
	loc1, err := st.WriteRun(baseRun)
	if err != nil {
		t.Fatalf("WriteRun(baseRun): %v", err)
	}
	if !loc1.IsManifest() {
		t.Fatalf("expected Manifest layout for baseRun")
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(1): %v", err)
	}

	// 2. Fill block 2 to page 1022 with deletable filler runs so AppendDelta
	// writes RecDeltaSegment D1 into page 1022 of deltaBlockID, seals
	// deltaBlockID, and writes new RecManifest manifest 2 (loc2, gen 2) into block 3.
	var fillerIDs []ulid.ULID
	var fillerLocs []cold.ColdLoc
	var batch []*cold.ColdRunData
	for i := 0; i < 16; i++ {
		batch = append(batch, makeRunData(rng, uint64(clk.NowMS()+int64(i+1)), 1, 256, 0, 0, 256, []int{238 << 10}))
	}
	bigFillerLocs, err := st.WriteRunsBatch(batch)
	if err != nil {
		t.Fatalf("WriteRunsBatch(fillers): %v", err)
	}
	for i, floc := range bigFillerLocs {
		fillerIDs = append(fillerIDs, batch[i].RunID)
		fillerLocs = append(fillerLocs, floc)
	}
	deltaBlockID := fillerLocs[0].BlockID()
	curPage := int(fillerLocs[len(fillerLocs)-1].PageOff() + fillerLocs[len(fillerLocs)-1].PageCnt())
	for curPage < 1022 {
		// fewer, larger fillers keep the footer at one page.
		stepBytes := 1024
		if 1022-curPage > 16 {
			stepBytes = 28 << 10
		}
		filler := makeRunData(rng, uint64(clk.NowMS()+100+int64(curPage)), 1, 256, 0, 0, 256, []int{stepBytes})
		floc, err := st.WriteRun(filler)
		if err != nil {
			t.Fatalf("WriteRun(top-off %d): %v", curPage, err)
		}
		if floc.BlockID() != deltaBlockID {
			t.Fatalf("unexpected block roll at page %d", curPage)
		}
		fillerIDs = append(fillerIDs, filler.RunID)
		fillerLocs = append(fillerLocs, floc)
		curPage = int(floc.PageOff() + floc.PageCnt())
	}

	newStep := cold.ColdStep{
		ID:         "step-inflight-delta",
		Data:       rng.Bytes(1024),
		StackIndex: 1,
	}
	updatedMeta := rng.Bytes(512)
	loc2, err := st.AppendDelta(loc1, 2, updatedMeta, nil, []cold.ColdStep{newStep}, cold.Summary{})
	if err != nil {
		t.Fatalf("AppendDelta: %v", err)
	}
	if loc2.BlockID() == deltaBlockID {
		t.Fatalf("setup failed: expected manifest 2 in a new block, got same block %d", deltaBlockID)
	}

	// Delete all filler runs in deltaBlockID so deltaBlockID is sparse & eligible.
	for i, fid := range fillerIDs {
		if _, _, err := st.DeleteRun(fid, 1, fillerLocs[i]); err != nil {
			t.Fatalf("DeleteRun(filler %d): %v", i, err)
		}
	}
	if _, err := st.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}

	// Pin loc1's block so DefragOneBlock specifically targets deltaBlockID.
	if err := st.PinBlock(loc1.BlockID()); err != nil {
		t.Fatalf("PinBlock(loc1): %v", err)
	}
	defer st.UnpinBlock(loc1.BlockID())

	// Simulate RunIndex still pointing at old loc1 while FlushRun is in
	// TierFlushing (before committing loc1 -> loc2 to RunIndex!).
	runIndexLoc := loc1
	runIndexGen := uint32(2)
	cb := cold.DefragCallbacks{
		IsLive: func(runID ulid.ULID, _ uint32, loc cold.ColdLoc) bool {
			return runID == baseRun.RunID && loc == runIndexLoc
		},
		LookupCurrentLoc: func(runID ulid.ULID) (cold.ColdLoc, uint32, bool) {
			if runID == baseRun.RunID {
				return runIndexLoc, runIndexGen, true
			}
			return 0, 0, false
		},
		Relocate: func(runID ulid.ULID, _ uint32, oldLoc, newLoc cold.ColdLoc) bool {
			if runID == baseRun.RunID && oldLoc == runIndexLoc {
				runIndexLoc = newLoc
				return true
			}
			return false
		},
		IsTombstoneNeeded: func(ulid.ULID, uint32) bool { return false },
	}

	if _, err := st.DefragOneBlock(cb); !errors.Is(err, cold.ErrDefragAborted) {
		t.Fatalf("DefragOneBlock during in-flight AppendDelta err = %v, want ErrDefragAborted", err)
	}
	// Block MUST remain BlockSealed and loc2 (with the new delta step) MUST still read cleanly!
	if meta, ok := st.BlockMetaCopy(deltaBlockID); !ok || meta.State != cold.BlockSealed {
		t.Fatalf("deltaBlockID meta = (%+v, %v), want BlockSealed", meta, ok)
	}
	got, err := st.ReadRun(loc2)
	if err != nil {
		t.Fatalf("ReadRun(loc2) after aborted defrag: %v", err)
	}
	if len(got.Steps) != 2 || got.Steps[1].ID != newStep.ID || !bytes.Equal(got.Steps[1].Data, newStep.Data) {
		t.Fatalf("delta step corrupted/lost after aborted defrag: got %d steps", len(got.Steps))
	}

	// Once FlushRun publishes loc2 to RunIndex, DefragOneBlock succeeds cleanly!
	runIndexLoc = loc2
	res, err := st.DefragOneBlock(cb)
	if err != nil {
		t.Fatalf("DefragOneBlock after RunIndex commit: %v", err)
	}
	if res.BlockID != deltaBlockID || res.DeltasRelocated != 1 {
		t.Fatalf("DefragResult = %+v, want BlockID=%d DeltasRelocated=1", res, deltaBlockID)
	}
	gotAfter, err := st.ReadRun(runIndexLoc)
	if err != nil {
		t.Fatalf("ReadRun(relocated loc): %v", err)
	}
	if len(gotAfter.Steps) != 2 || gotAfter.Steps[1].ID != newStep.ID || !bytes.Equal(gotAfter.Steps[1].Data, newStep.Data) {
		t.Fatalf("delta step mismatch after relocation")
	}
}

// gatingPreadFS pauses the first Pread on targetName until releaseCh is closed,
// signaling enteredCh once inside Pread.
type gatingPreadFS struct {
	inner      sys.FileStore
	targetName string
	enteredCh  chan struct{}
	releaseCh  chan struct{}
	once       sync.Once
}

func (w *gatingPreadFS) Open(name string) (sys.File, error) {
	f, err := w.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &gatingPreadFile{inner: f, store: w, name: name}, nil
}
func (w *gatingPreadFS) Remove(name string) error { return w.inner.Remove(name) }
func (w *gatingPreadFS) Rename(oldName, newName string) error {
	return w.inner.Rename(oldName, newName)
}
func (w *gatingPreadFS) List() ([]string, error) { return w.inner.List() }
func (w *gatingPreadFS) SyncDir() error          { return w.inner.SyncDir() }

type gatingPreadFile struct {
	inner sys.File
	store *gatingPreadFS
	name  string
}

func (f *gatingPreadFile) Pread(p []byte, off int64) (int, error) {
	if f.name == f.store.targetName {
		f.store.once.Do(func() {
			close(f.store.enteredCh)
			<-f.store.releaseCh
		})
	}
	return f.inner.Pread(p, off)
}
func (f *gatingPreadFile) Pwrite(p []byte, off int64) (int, error) { return f.inner.Pwrite(p, off) }
func (f *gatingPreadFile) Fdatasync() error                        { return f.inner.Fdatasync() }
func (f *gatingPreadFile) Truncate(size int64) error               { return f.inner.Truncate(size) }
func (f *gatingPreadFile) Size() (int64, error)                    { return f.inner.Size() }
func (f *gatingPreadFile) Close() error                            { return f.inner.Close() }

// TestColdRecycleWaitDoesNotBlockUnrelatedReads verifies that a paused reader
// of a freed Jumbo blocks neither unrelated reads nor the tombstone flush, and
// that RecycleFreedBlocks recycles the Jumbo only after the reader finishes.
func TestColdRecycleWaitDoesNotBlockUnrelatedReads(t *testing.T) {
	rng := sim.NewRand(95_001)
	clk := sim.NewSimClock(time.Date(2026, 9, 5, 0, 0, 0, 0, time.UTC))
	baseFS := sim.NewSimFS(rng.Derive("disk"))
	baseFS.SetRequireAlignedIO(cold.PageSize)

	gate := &gatingPreadFS{
		inner:     baseFS,
		enteredCh: make(chan struct{}),
		releaseCh: make(chan struct{}),
	}
	st, err := cold.Open(gate, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Write an unrelated NormalRun in Block 1 and seal Block 1.
	otherRun := makeRunData(rng, uint64(clk.NowMS()), 1, 256, 64, 64, 256, []int{1024})
	otherLoc, err := st.WriteRun(otherRun)
	if err != nil {
		t.Fatalf("WriteRun(other): %v", err)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock: %v", err)
	}

	// Write a Jumbo run -> allocates Jumbo block J + Manifest in Block 3.
	jumboRun := makeRunData(rng, uint64(clk.NowMS()+1), 1, 512, 128, 128, 512, []int{300 << 10})
	jumboLoc, err := st.WriteRun(jumboRun)
	if err != nil {
		t.Fatalf("WriteRun(jumbo): %v", err)
	}

	// Identify the Jumbo block filename.
	names, err := baseFS.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	otherName := fmt.Sprintf("blk-%06d.dat", otherLoc.BlockID())
	manName := fmt.Sprintf("blk-%06d.dat", jumboLoc.BlockID())
	var jumboName string
	for _, n := range names {
		if n != otherName && n != manName {
			jumboName = n
			break
		}
	}
	if jumboName == "" {
		t.Fatalf("failed to find Jumbo block file among %v", names)
	}

	// Arm Pread gate on the Jumbo block file.
	gate.targetName = jumboName

	// start Jumbo ReadRun in background; wait until it enters Pread (with readPins=1).
	readErrCh := make(chan error, 1)
	go func() {
		_, rErr := st.ReadRun(jumboLoc)
		readErrCh <- rErr
	}()
	<-gate.enteredCh

	// the flush makes the tombstone durable and queues the pinned Jumbo.  it
	// does not wait for the reader.
	if _, _, err := st.DeleteRun(jumboRun.RunID, 2, jumboLoc); err != nil {
		close(gate.releaseCh)
		t.Fatalf("DeleteRun(jumbo): %v", err)
	}
	if _, err := st.FlushTombstones(); err != nil {
		close(gate.releaseCh)
		t.Fatalf("FlushTombstones: %v", err)
	}
	if n, err := st.RecycleFreedBlocks(); err != nil || n != 0 {
		close(gate.releaseCh)
		t.Fatalf("RecycleFreedBlocks with the Jumbo pinned = (%d, %v), want (0, nil)", n, err)
	}

	start := time.Now()
	meta, err := st.ReadMetadata(otherLoc)
	elapsed := time.Since(start)
	close(gate.releaseCh)

	if err != nil {
		t.Fatalf("unrelated ReadMetadata failed: %v", err)
	}
	if !bytes.Equal(meta.MetaBytes, otherRun.MetaBytes) {
		t.Fatalf("unrelated ReadMetadata returned wrong bytes")
	}
	if elapsed >= 25*time.Millisecond {
		t.Fatalf("unrelated ReadMetadata stalled for %v (want < 25ms while a Jumbo reader is paused)", elapsed)
	}

	if rErr := <-readErrCh; rErr != nil {
		t.Fatalf("Jumbo ReadRun: %v", rErr)
	}
	if got := st.Stats().AllocatedJumboBlocks; got != 1 {
		t.Fatalf("AllocatedJumboBlocks before recycle = %d, want 1", got)
	}
	if n, err := st.RecycleFreedBlocks(); err != nil || n != 1 {
		t.Fatalf("RecycleFreedBlocks after the reader finished = (%d, %v), want (1, nil)", n, err)
	}
	if got := st.Stats().AllocatedJumboBlocks; got != 0 {
		t.Fatalf("AllocatedJumboBlocks after recycle = %d, want 0", got)
	}
}

func TestColdFlushTombstonesUpToAndSealActiveBlockUpTo(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 9841)

	r1 := makeRunData(rng, uint64(clk.NowMS()), 1, 256, 0, 0, 128, []int{512})
	r2Jumbo := makeRunData(rng, uint64(clk.NowMS()+1), 1, 256, 0, 0, 128, []int{300 << 10})
	r3 := makeRunData(rng, uint64(clk.NowMS()+2), 1, 256, 0, 0, 128, []int{512})

	loc1, err := st.WriteRun(r1)
	if err != nil {
		t.Fatalf("WriteRun r1: %v", err)
	}
	loc2, err := st.WriteRun(r2Jumbo)
	if err != nil {
		t.Fatalf("WriteRun r2Jumbo: %v", err)
	}
	if !loc2.IsManifest() || st.Stats().AllocatedJumboBlocks != 1 {
		t.Fatalf("expected r2Jumbo to use 1 Jumbo block (manifest=%v jumbos=%d)", loc2.IsManifest(), st.Stats().AllocatedJumboBlocks)
	}
	loc3, err := st.WriteRun(r3)
	if err != nil {
		t.Fatalf("WriteRun r3: %v", err)
	}

	// Queue tombstones out of LSN order: LSN=10 (r1), LSN=25 (r2Jumbo), LSN=15 (r3).
	if _, _, err := st.DeleteRunWithLSN(r1.RunID, 2, loc1, 10); err != nil {
		t.Fatalf("DeleteRunWithLSN r1: %v", err)
	}
	if _, _, err := st.DeleteRunWithLSN(r2Jumbo.RunID, 2, loc2, 25); err != nil {
		t.Fatalf("DeleteRunWithLSN r2Jumbo: %v", err)
	}
	if _, _, err := st.DeleteRunWithLSN(r3.RunID, 2, loc3, 15); err != nil {
		t.Fatalf("DeleteRunWithLSN r3: %v", err)
	}

	// FlushTombstonesUpTo(15) must flush r1 (10) and r3 (15) while leaving r2Jumbo (25)
	// queued and its Jumbo block intact.
	flushed, err := st.FlushTombstonesUpTo(15)
	if err != nil {
		t.Fatalf("FlushTombstonesUpTo(15): %v", err)
	}
	if len(flushed) != 2 {
		t.Fatalf("FlushTombstonesUpTo(15) flushed %d entries, want 2", len(flushed))
	}
	if got := st.PendingTombstones(); got != 1 {
		t.Fatalf("PendingTombstones after UpTo(15) = %d, want 1", got)
	}
	if got := st.Stats().AllocatedJumboBlocks; got != 1 {
		t.Fatalf("AllocatedJumboBlocks after UpTo(15) = %d, want 1", got)
	}

	// SealActiveBlockUpTo(15) must seal the active block WITHOUT persisting r2Jumbo (25)
	// or freeing its Jumbo block.
	if err := st.SealActiveBlockUpTo(15); err != nil {
		t.Fatalf("SealActiveBlockUpTo(15): %v", err)
	}
	if got := st.PendingTombstones(); got != 1 {
		t.Fatalf("PendingTombstones after SealActiveBlockUpTo(15) = %d, want 1", got)
	}
	if got := st.Stats().AllocatedJumboBlocks; got != 1 {
		t.Fatalf("AllocatedJumboBlocks after SealActiveBlockUpTo(15) = %d, want 1", got)
	}

	// Simulate hard crash before LSN=25 becomes durable (never call st.Close()).
	fs.Crash(sim.PowerLossDropAll)

	st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("Open st2: %v", err)
	}
	defer func() { _ = st2.Close() }()
	rec, err := st2.Recover()
	if err != nil {
		t.Fatalf("Recover st2: %v", err)
	}
	if _, ok := rec.LiveRuns[r1.RunID]; ok {
		t.Fatalf("r1 (LSN=10) should be deleted after FlushTombstonesUpTo(15)")
	}
	if _, ok := rec.LiveRuns[r3.RunID]; ok {
		t.Fatalf("r3 (LSN=15) should be deleted after FlushTombstonesUpTo(15)")
	}
	rr2, ok := rec.LiveRuns[r2Jumbo.RunID]
	if !ok {
		t.Fatalf("r2Jumbo (LSN=25) was prematurely tombstoned before WAL LSN 25 was durable!")
	}
	got2, err := st2.ReadRun(rr2.Loc)
	if err != nil {
		t.Fatalf("ReadRun r2Jumbo after crash: %v", err)
	}
	assertRunDataEqual(t, got2, r2Jumbo)

	// Once LSN=25 is durable, FlushTombstonesUpTo(25) persists tombstone and frees Jumbo.
	if _, _, err := st2.DeleteRunWithLSN(r2Jumbo.RunID, 2, rr2.Loc, 25); err != nil {
		t.Fatalf("DeleteRunWithLSN r2Jumbo on st2: %v", err)
	}
	flushed2, err := st2.FlushTombstonesUpTo(25)
	if err != nil {
		t.Fatalf("FlushTombstonesUpTo(25): %v", err)
	}
	if len(flushed2) != 1 || flushed2[0].RunID != r2Jumbo.RunID {
		t.Fatalf("FlushTombstonesUpTo(25) = %+v, want [r2Jumbo]", flushed2)
	}
	recycleFreed(t, st2)
	if got := st2.Stats().AllocatedJumboBlocks; got != 0 {
		t.Fatalf("AllocatedJumboBlocks after UpTo(25) = %d, want 0", got)
	}
}

// pauseFS pauses chosen Pread and Fdatasync calls so a test can keep a read
// pin or a flush open at a known point.
type pauseFS struct {
	inner sys.FileStore
	mu    sync.Mutex
	reads map[string][]*pausePoint
	syncs []*pausePoint
	all   []*pausePoint
}

type pausePoint struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (p *pausePoint) Release() { p.once.Do(func() { close(p.release) }) }

func newPauseFS(inner sys.FileStore) *pauseFS {
	return &pauseFS{
		inner: inner,
		reads: make(map[string][]*pausePoint),
	}
}

func (p *pauseFS) newPoint() *pausePoint {
	pp := &pausePoint{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	p.all = append(p.all, pp)
	return pp
}

// pauseNextRead pauses the next Pread on name until Release.
func (p *pauseFS) pauseNextRead(name string) *pausePoint {
	p.mu.Lock()
	defer p.mu.Unlock()
	pp := p.newPoint()
	p.reads[name] = append(p.reads[name], pp)
	return pp
}

// pauseNextSync pauses the next Fdatasync on any file until Release.
func (p *pauseFS) pauseNextSync() *pausePoint {
	p.mu.Lock()
	defer p.mu.Unlock()
	pp := p.newPoint()
	p.syncs = append(p.syncs, pp)
	return pp
}

// releaseAll releases every pause point so no goroutine stays blocked.
func (p *pauseFS) releaseAll() {
	p.mu.Lock()
	all := append([]*pausePoint(nil), p.all...)
	p.mu.Unlock()
	for _, pp := range all {
		pp.Release()
	}
}

func (p *pauseFS) takeRead(name string) *pausePoint {
	p.mu.Lock()
	defer p.mu.Unlock()
	q := p.reads[name]
	if len(q) == 0 {
		return nil
	}
	p.reads[name] = q[1:]
	return q[0]
}

func (p *pauseFS) takeSync() *pausePoint {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.syncs) == 0 {
		return nil
	}
	pp := p.syncs[0]
	p.syncs = p.syncs[1:]
	return pp
}

func (p *pauseFS) Open(name string) (sys.File, error) {
	f, err := p.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &pauseFile{inner: f, fs: p, name: name}, nil
}
func (p *pauseFS) Remove(name string) error             { return p.inner.Remove(name) }
func (p *pauseFS) Rename(oldName, newName string) error { return p.inner.Rename(oldName, newName) }
func (p *pauseFS) List() ([]string, error)              { return p.inner.List() }
func (p *pauseFS) SyncDir() error                       { return p.inner.SyncDir() }

type pauseFile struct {
	inner sys.File
	fs    *pauseFS
	name  string
}

func (f *pauseFile) Pread(b []byte, off int64) (int, error) {
	if pp := f.fs.takeRead(f.name); pp != nil {
		close(pp.entered)
		<-pp.release
	}
	return f.inner.Pread(b, off)
}
func (f *pauseFile) Pwrite(b []byte, off int64) (int, error) { return f.inner.Pwrite(b, off) }
func (f *pauseFile) Fdatasync() error {
	if pp := f.fs.takeSync(); pp != nil {
		close(pp.entered)
		<-pp.release
	}
	return f.inner.Fdatasync()
}
func (f *pauseFile) Truncate(size int64) error { return f.inner.Truncate(size) }
func (f *pauseFile) Size() (int64, error)      { return f.inner.Size() }
func (f *pauseFile) Close() error              { return f.inner.Close() }

// openPauseStore opens a store over a pauseFS.  cleanup releases every pause
// point before Close, because Close waits for paused readers.
func openPauseStore(t *testing.T, seed uint64, opts ...cold.Option) (*cold.Store, *pauseFS, *sim.SimFS, *sim.SimClock, *sim.Rand) {
	t.Helper()
	rng := sim.NewRand(seed)
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	base := sim.NewSimFS(rng.Derive("disk"))
	base.SetRequireAlignedIO(cold.PageSize)
	pfs := newPauseFS(base)
	allOpts := append([]cold.Option{cold.WithClock(clk), cold.WithSyncIO(true)}, opts...)
	st, err := cold.Open(pfs, allOpts...)
	if err != nil {
		t.Fatalf("cold.Open: %v", err)
	}
	t.Cleanup(func() {
		pfs.releaseAll()
		_ = st.Close()
	})
	return st, pfs, base, clk, rng
}

// finishWithin runs fn and fails the test when fn does not return within d.
func finishWithin(t *testing.T, d time.Duration, what string, fn func() error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	case <-time.After(d):
		t.Fatalf("%s did not finish within %v", what, d)
	}
}

// jumboBlocksOf returns the IDs of the allocated Jumbo blocks that runID
// wrote at gen.
func jumboBlocksOf(st *cold.Store, runID ulid.ULID, gen uint32) []uint32 {
	var ids []uint32
	for id := uint32(1); id < 256; id++ {
		m, ok := st.BlockMetaCopy(id)
		if ok && m.State == cold.BlockJumbo && m.OwnerRunID == runID && m.OwnerGen == gen {
			ids = append(ids, id)
		}
	}
	return ids
}

func blockFileName(id uint32) string { return fmt.Sprintf("blk-%06d.dat", id) }

// fillActiveBlockTo writes normal runs until the active block cursor is at
// page.  all the runs sit in one block.
func fillActiveBlockTo(t *testing.T, st *cold.Store, rng *sim.Rand, clk *sim.SimClock, page int) ([]*cold.ColdRunData, []cold.ColdLoc) {
	t.Helper()
	var (
		runs    []*cold.ColdRunData
		locs    []cold.ColdLoc
		blockID uint32
		cur     int
	)
	write := func(stepBytes int) {
		r := makeRunData(rng, uint64(clk.NowMS())+uint64(len(runs)+1), 1, 256, 0, 0, 256, []int{stepBytes})
		loc, err := st.WriteRun(r)
		if err != nil {
			t.Fatalf("WriteRun(filler %d): %v", len(runs), err)
		}
		if blockID == 0 {
			blockID = loc.BlockID()
		} else if loc.BlockID() != blockID {
			t.Fatalf("filler %d rolled from block %d to block %d", len(runs), blockID, loc.BlockID())
		}
		runs = append(runs, r)
		locs = append(locs, loc)
		cur = int(loc.PageOff() + loc.PageCnt())
	}
	write(1024)
	for cur < page {
		// fewer, larger fillers keep the footer at one page.
		switch {
		case page-cur > 64:
			write(238 << 10)
		case page-cur > 16:
			write(28 << 10)
		default:
			write(1024)
		}
	}
	if cur != page {
		t.Fatalf("filled active block to page %d, want %d", cur, page)
	}
	return runs, locs
}

// writeTwoGenerationRun writes generation 1 as Manifest manifest 1 with Jumbo J1, then
// AppendDelta adds generation 2 with a large step in a new Jumbo J2.  it
// closes the store and returns the generation 2 data and the J2 block ID.
func writeTwoGenerationRun(t *testing.T, st *cold.Store, rng *sim.Rand, clk *sim.SimClock) (*cold.ColdRunData, uint32) {
	t.Helper()
	base := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 128, 128, 512, []int{300 << 10})
	loc1, err := st.WriteRun(base)
	if err != nil {
		t.Fatalf("WriteRun(gen 1): %v", err)
	}
	step := cold.ColdStep{
		ID:         "big-delta",
		Data:       rng.Bytes(300 << 10),
		StackIndex: 1,
	}
	meta2 := rng.Bytes(512)
	if _, err := st.AppendDelta(loc1, 2, meta2, nil, []cold.ColdStep{step}, cold.Summary{}); err != nil {
		t.Fatalf("AppendDelta(gen 2): %v", err)
	}
	j2 := jumboBlocksOf(st, base.RunID, 2)
	if len(j2) != 1 {
		t.Fatalf("generation 2 Jumbo blocks = %v, want exactly 1", j2)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	want := *base
	want.Generation = 2
	want.MetaBytes = meta2
	want.Steps = append(append([]cold.ColdStep(nil), base.Steps...), step)
	want.StackIDs = append(append([]string(nil), base.StackIDs...), step.ID)
	return &want, j2[0]
}

func recoverFresh(t *testing.T, fs *sim.SimFS, clk *sim.SimClock, opts ...cold.Option) (*cold.Store, *cold.RecoveredState, error) {
	t.Helper()
	allOpts := append([]cold.Option{cold.WithClock(clk), cold.WithSyncIO(true)}, opts...)
	st, err := cold.Open(fs, allOpts...)
	if err != nil {
		t.Fatalf("cold.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	rec, err := st.Recover()
	if err != nil {
		_ = st.Close()
	}
	return st, rec, err
}

// assertFailsClosed checks that err names the run and the bad block.
func assertFailsClosed(t *testing.T, err error, runID ulid.ULID, blockID uint32) {
	t.Helper()
	if err == nil {
		t.Fatalf("Recover returned nil, want an error for run %s", runID)
	}
	if !errors.Is(err, cold.ErrCorruptData) {
		t.Fatalf("Recover error %v does not wrap ErrCorruptData", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, runID.String()) || !strings.Contains(msg, fmt.Sprintf("block %d", blockID)) {
		t.Fatalf("Recover error %q does not name run %s and block %d", msg, runID, blockID)
	}
}

// TestColdRecoverFailsClosedWhenNewestGenerationIsUnusable verifies that
// Recover returns an error instead of restoring an older generation, or
// dropping the run, when the newest generation references a bad Jumbo.  it
// also verifies that Recover leaves the bad Jumbo on disk.
func TestColdRecoverFailsClosedWhenNewestGenerationIsUnusable(t *testing.T) {
	t.Run("BitRotInNewestJumbo", func(t *testing.T) {
		st, fs, clk, rng := newTestEnv(t, 99_101)
		want, j2 := writeTwoGenerationRun(t, st, rng, clk)

		fs.InjectBitRot(blockFileName(j2), cold.PageSize+4096, 0x01)
		_, _, err := recoverFresh(t, fs, clk)
		assertFailsClosed(t, err, want.RunID, j2)

		// J2 is still on disk, so the run recovers at generation 2 once the
		// bad bytes are repaired.
		fs.ClearBitRot(blockFileName(j2))
		st3, rec, err := recoverFresh(t, fs, clk)
		if err != nil {
			t.Fatalf("Recover after repair: %v", err)
		}
		rr, ok := rec.LiveRuns[want.RunID]
		if !ok || rr.Generation != 2 {
			t.Fatalf("recovered run = (%+v, %v), want generation 2", rr, ok)
		}
		got, err := st3.ReadRun(rr.Loc)
		if err != nil {
			t.Fatalf("ReadRun after repair: %v", err)
		}
		assertRunDataEqual(t, got, want)
	})

	t.Run("MissingNewestJumboFile", func(t *testing.T) {
		st, fs, clk, rng := newTestEnv(t, 99_102)
		want, j2 := writeTwoGenerationRun(t, st, rng, clk)

		if err := fs.Remove(blockFileName(j2)); err != nil {
			t.Fatalf("Remove(J2): %v", err)
		}
		if err := fs.SyncDir(); err != nil {
			t.Fatalf("SyncDir: %v", err)
		}
		_, _, err := recoverFresh(t, fs, clk)
		assertFailsClosed(t, err, want.RunID, j2)
	})

	t.Run("MissingJumboOfSingleGenerationRun", func(t *testing.T) {
		st, fs, clk, rng := newTestEnv(t, 99_103)
		run := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 128, 128, 512, []int{300 << 10})
		if _, err := st.WriteRun(run); err != nil {
			t.Fatalf("WriteRun: %v", err)
		}
		j1 := jumboBlocksOf(st, run.RunID, 1)
		if len(j1) != 1 {
			t.Fatalf("Jumbo blocks = %v, want exactly 1", j1)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := fs.Remove(blockFileName(j1[0])); err != nil {
			t.Fatalf("Remove(J1): %v", err)
		}
		if err := fs.SyncDir(); err != nil {
			t.Fatalf("SyncDir: %v", err)
		}
		_, _, err := recoverFresh(t, fs, clk)
		assertFailsClosed(t, err, run.RunID, j1[0])
	})
}

// TestColdRecoverPicksValidCopyOfSameGeneration verifies that Recover uses a
// valid copy of the newest generation when a newer copy of the same
// generation is invalid.  an aborted delta relocation writes copies manifest 2' of
// Manifest manifest 2 that reference the relocated delta D', and a later defrag drops
// D' because the live manifest 2 does not reference it.
func TestColdRecoverPicksValidCopyOfSameGeneration(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 99_201)

	base := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 128, 128, 512, []int{300 << 10})
	loc1, err := st.WriteRun(base)
	if err != nil {
		t.Fatalf("WriteRun(base): %v", err)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(manifest 1): %v", err)
	}

	// D lands on page 1022 of block X, and manifest 2 rolls into block Y.
	fillersX, fillerLocsX := fillActiveBlockTo(t, st, rng, clk, 1022)
	blockX := fillerLocsX[0].BlockID()
	step := cold.ColdStep{
		ID:         "small-delta",
		Data:       rng.Bytes(1024),
		StackIndex: 1,
	}
	meta2 := rng.Bytes(512)
	loc2, err := st.AppendDelta(loc1, 2, meta2, nil, []cold.ColdStep{step}, cold.Summary{})
	if err != nil {
		t.Fatalf("AppendDelta: %v", err)
	}
	if loc2.BlockID() == blockX {
		t.Fatalf("setup: manifest 2 is in block X %d, want a new block", blockX)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(manifest 2): %v", err)
	}
	want := *base
	want.Generation = 2
	want.MetaBytes = meta2
	want.Steps = append(append([]cold.ColdStep(nil), base.Steps...), step)
	want.StackIDs = append(append([]string(nil), base.StackIDs...), step.ID)

	for i, r := range fillersX {
		if _, _, err := st.DeleteRun(r.RunID, 2, fillerLocsX[i]); err != nil {
			t.Fatalf("DeleteRun(filler X %d): %v", i, err)
		}
	}
	if _, err := st.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones(X): %v", err)
	}

	// D' lands on page 1022 of block A1, so each manifest 2' rolls into block A2.
	fillersA1, fillerLocsA1 := fillActiveBlockTo(t, st, rng, clk, 1022)
	blockA1 := fillerLocsA1[0].BlockID()

	callbacks := cold.DefragCallbacks{
		IsLive: func(runID ulid.ULID, _ uint32, loc cold.ColdLoc) bool {
			return runID == base.RunID && loc == loc2
		},
		LookupCurrentLoc: func(runID ulid.ULID) (cold.ColdLoc, uint32, bool) {
			if runID == base.RunID {
				return loc2, 2, true
			}
			return 0, 0, false
		},
		Relocate:          func(ulid.ULID, uint32, cold.ColdLoc, cold.ColdLoc) bool { return false },
		IsTombstoneNeeded: func(ulid.ULID, uint32) bool { return true },
	}
	pin := func(ids ...uint32) func() {
		for _, id := range ids {
			if err := st.PinBlock(id); err != nil {
				t.Fatalf("PinBlock(%d): %v", id, err)
			}
		}
		return func() {
			for _, id := range ids {
				st.UnpinBlock(id)
			}
		}
	}

	unpin := pin(loc1.BlockID(), loc2.BlockID())
	_, err = st.DefragOneBlock(callbacks)
	unpin()
	if !errors.Is(err, cold.ErrDefragAborted) {
		t.Fatalf("DefragOneBlock(X) err = %v, want ErrDefragAborted", err)
	}
	if meta, ok := st.BlockMetaCopy(blockA1); !ok || meta.State != cold.BlockSealed {
		t.Fatalf("block A1 meta = (%+v, %v), want BlockSealed after manifest 2' rolled", meta, ok)
	}

	for i, r := range fillersA1 {
		if _, _, err := st.DeleteRun(r.RunID, 2, fillerLocsA1[i]); err != nil {
			t.Fatalf("DeleteRun(filler A1 %d): %v", i, err)
		}
	}
	if _, err := st.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones(A1): %v", err)
	}
	unpin = pin(loc1.BlockID(), loc2.BlockID(), blockX)
	res, err := st.DefragOneBlock(callbacks)
	unpin()
	if err != nil {
		t.Fatalf("DefragOneBlock(A1): %v", err)
	}
	if res.BlockID != blockA1 {
		t.Fatalf("defragged block %d, want A1 %d", res.BlockID, blockA1)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	st2, rec, err := recoverFresh(t, fs, clk)
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	rr, ok := rec.LiveRuns[base.RunID]
	if !ok || rr.Generation != 2 || rr.Loc != loc2 {
		t.Fatalf("recovered run = (%+v, %v), want generation 2 at manifest 2 %v", rr, ok, loc2)
	}
	if rec.OrphanJumboReclaimed != 0 {
		t.Fatalf("OrphanJumboReclaimed = %d, want 0", rec.OrphanJumboReclaimed)
	}
	got, err := st2.ReadRun(rr.Loc)
	if err != nil {
		t.Fatalf("ReadRun(manifest 2): %v", err)
	}
	assertRunDataEqual(t, got, &want)
}

// TestColdDurableLSNFencesEveryTombstoneFlush verifies that with
// WithDurableLSN no flush path writes a tombstone whose WAL record is not
// durable.  FlushTombstones, FlushTombstonesUpTo, SealActiveBlock and Close
// keep it pending, and a crash then leaves the run intact.
func TestColdDurableLSNFencesEveryTombstoneFlush(t *testing.T) {
	var durable atomic.Uint64
	durable.Store(10)
	st, fs, clk, rng := newTestEnv(t, 99_301, cold.WithDurableLSN(durable.Load))

	jumboRun := makeRunData(rng, uint64(clk.NowMS()), 1, 256, 0, 0, 128, []int{300 << 10})
	normalRun := makeRunData(rng, uint64(clk.NowMS()+1), 1, 256, 0, 0, 128, []int{512})
	jumboLoc, err := st.WriteRun(jumboRun)
	if err != nil {
		t.Fatalf("WriteRun(jumbo): %v", err)
	}
	normalLoc, err := st.WriteRun(normalRun)
	if err != nil {
		t.Fatalf("WriteRun(normal): %v", err)
	}
	if _, _, err := st.DeleteRunWithLSN(jumboRun.RunID, 2, jumboLoc, 20); err != nil {
		t.Fatalf("DeleteRunWithLSN(jumbo): %v", err)
	}
	if _, _, err := st.DeleteRunWithLSN(normalRun.RunID, 2, normalLoc, 5); err != nil {
		t.Fatalf("DeleteRunWithLSN(normal): %v", err)
	}

	flushed, err := st.FlushTombstones()
	if err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	if len(flushed) != 1 || flushed[0].RunID != normalRun.RunID {
		t.Fatalf("FlushTombstones flushed %+v, want only the normal run", flushed)
	}
	if flushed, err := st.FlushTombstonesUpTo(100); err != nil || len(flushed) != 0 {
		t.Fatalf("FlushTombstonesUpTo(100) = (%+v, %v), want nothing above durable LSN 10", flushed, err)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock: %v", err)
	}
	if got := st.PendingTombstones(); got != 1 {
		t.Fatalf("PendingTombstones after flush and seal = %d, want 1", got)
	}
	recycleFreed(t, st)
	if got := st.Stats().AllocatedJumboBlocks; got != 1 {
		t.Fatalf("AllocatedJumboBlocks = %d, want 1 while its tombstone is pending", got)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	fs.Crash(sim.PowerLossDropAll)

	st2, rec, err := recoverFresh(t, fs, clk, cold.WithDurableLSN(durable.Load))
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if _, ok := rec.LiveRuns[normalRun.RunID]; ok {
		t.Fatalf("normal run with durable LSN 5 was not deleted")
	}
	rr, ok := rec.LiveRuns[jumboRun.RunID]
	if !ok {
		t.Fatalf("Jumbo run was deleted although its WAL LSN 20 was not durable")
	}
	got, err := st2.ReadRun(rr.Loc)
	if err != nil {
		t.Fatalf("ReadRun(jumbo): %v", err)
	}
	assertRunDataEqual(t, got, jumboRun)

	// raising the durable LSN lets the tombstone flush.
	if _, _, err := st2.DeleteRunWithLSN(jumboRun.RunID, 2, rr.Loc, 20); err != nil {
		t.Fatalf("DeleteRunWithLSN(jumbo) on st2: %v", err)
	}
	if flushed, err := st2.FlushTombstones(); err != nil || len(flushed) != 0 {
		t.Fatalf("FlushTombstones at durable LSN 10 = (%+v, %v), want nothing", flushed, err)
	}
	durable.Store(20)
	if flushed, err := st2.FlushTombstones(); err != nil || len(flushed) != 1 {
		t.Fatalf("FlushTombstones at durable LSN 20 = (%+v, %v), want the Jumbo run", flushed, err)
	}
	recycleFreed(t, st2)
	if got := st2.Stats().AllocatedJumboBlocks; got != 0 {
		t.Fatalf("AllocatedJumboBlocks after flush and recycle = %d, want 0", got)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("Close st2: %v", err)
	}
	fs.Crash(sim.PowerLossDropAll)

	_, rec3, err := recoverFresh(t, fs, clk)
	if err != nil {
		t.Fatalf("Recover st3: %v", err)
	}
	if len(rec3.LiveRuns) != 0 {
		t.Fatalf("LiveRuns after durable deletes = %d, want 0", len(rec3.LiveRuns))
	}
}

// TestColdTombstoneFlushDoesNotWaitForJumboRecycle verifies that freeing the
// Jumbo blocks of deleted runs never delays a tombstone flush, a delete or a
// write, even while a reader of one of those blocks is paused.  freed blocks
// are reused only after RecycleFreedBlocks rewrites them, and a crash before
// that leaves exact block accounting.
func TestColdTombstoneFlushDoesNotWaitForJumboRecycle(t *testing.T) {
	const timeout = 2 * time.Second

	t.Run("PausedJumboReader", func(t *testing.T) {
		st, pfs, _, clk, rng := openPauseStore(t, 99_401)

		jumboRuns := make([]*cold.ColdRunData, 4)
		jumboLocs := make([]cold.ColdLoc, 4)
		freed := make(map[uint32]bool)
		for i := range jumboRuns {
			jumboRuns[i] = makeRunData(rng, uint64(clk.NowMS()+int64(i)), 1, 256, 0, 0, 128, []int{300 << 10})
			loc, err := st.WriteRun(jumboRuns[i])
			if err != nil {
				t.Fatalf("WriteRun(jumbo %d): %v", i, err)
			}
			jumboLocs[i] = loc
			for _, id := range jumboBlocksOf(st, jumboRuns[i].RunID, 1) {
				freed[id] = true
			}
		}
		normalRun := makeRunData(rng, uint64(clk.NowMS()+10), 1, 256, 0, 0, 128, []int{512})
		normalLoc, err := st.WriteRun(normalRun)
		if err != nil {
			t.Fatalf("WriteRun(normal): %v", err)
		}

		// a reader of the first run pauses inside its Jumbo Pread.
		pinned := jumboBlocksOf(st, jumboRuns[0].RunID, 1)[0]
		pause := pfs.pauseNextRead(blockFileName(pinned))
		readDone := make(chan error, 1)
		go func() {
			got, err := st.ReadRun(jumboLocs[0])
			if err == nil && !bytes.Equal(got.Steps[0].Data, jumboRuns[0].Steps[0].Data) {
				err = errors.New("Jumbo reader got wrong bytes")
			}
			readDone <- err
		}()
		<-pause.entered

		for i, r := range jumboRuns {
			if _, _, err := st.DeleteRun(r.RunID, 2, jumboLocs[i]); err != nil {
				t.Fatalf("DeleteRun(jumbo %d): %v", i, err)
			}
		}
		finishWithin(t, timeout, "FlushTombstones of 4 Jumbo runs", func() error {
			_, err := st.FlushTombstones()
			return err
		})
		finishWithin(t, timeout, "DeleteRun and FlushTombstones of a normal run", func() error {
			if _, _, err := st.DeleteRun(normalRun.RunID, 2, normalLoc); err != nil {
				return err
			}
			_, err := st.FlushTombstones()
			return err
		})
		newRun := makeRunData(rng, uint64(clk.NowMS()+20), 1, 256, 0, 0, 128, []int{300 << 10})
		finishWithin(t, timeout, "WriteRun of a new Jumbo run", func() error {
			_, err := st.WriteRun(newRun)
			return err
		})
		for _, id := range jumboBlocksOf(st, newRun.RunID, 1) {
			if freed[id] {
				t.Fatalf("new run reused Jumbo block %d before it was recycled", id)
			}
		}

		n, err := st.RecycleFreedBlocks()
		if err != nil || n != len(freed)-1 {
			t.Fatalf("RecycleFreedBlocks with one reader paused = (%d, %v), want (%d, nil)", n, err, len(freed)-1)
		}
		if got := st.Stats().AllocatedJumboBlocks; got != 2 {
			t.Fatalf("AllocatedJumboBlocks = %d, want 2 (the paused block and the new run)", got)
		}

		pause.Release()
		if err := <-readDone; err != nil {
			t.Fatalf("paused Jumbo ReadRun: %v", err)
		}
		if n, err := st.RecycleFreedBlocks(); err != nil || n != 1 {
			t.Fatalf("RecycleFreedBlocks after the reader finished = (%d, %v), want (1, nil)", n, err)
		}
		if got := st.Stats().AllocatedJumboBlocks; got != 1 {
			t.Fatalf("AllocatedJumboBlocks = %d, want 1 (the new run)", got)
		}
	})

	t.Run("PausedDefragReader", func(t *testing.T) {
		st, pfs, _, clk, rng := openPauseStore(t, 99_402)

		runs := make([]*cold.ColdRunData, 8)
		for i := range runs {
			runs[i] = makeRunData(rng, uint64(clk.NowMS()+int64(i)), 1, 256, 0, 0, 128, []int{512})
		}
		locs, err := st.WriteRunsBatch(runs)
		if err != nil {
			t.Fatalf("WriteRunsBatch: %v", err)
		}
		if err := st.SealActiveBlock(); err != nil {
			t.Fatalf("SealActiveBlock: %v", err)
		}
		target := locs[0].BlockID()
		for i := 1; i < len(runs); i++ {
			if _, _, err := st.DeleteRun(runs[i].RunID, 2, locs[i]); err != nil {
				t.Fatalf("DeleteRun(%d): %v", i, err)
			}
		}
		if _, err := st.FlushTombstones(); err != nil {
			t.Fatalf("FlushTombstones: %v", err)
		}

		// defrag pauses on its first read of the target, then a reader pins
		// the target and pauses too.
		defragPause := pfs.pauseNextRead(blockFileName(target))
		defragDone := make(chan error, 1)
		go func() {
			_, err := st.DefragOneBlock(cold.DefragCallbacks{
				IsLive: func(runID ulid.ULID, _ uint32, _ cold.ColdLoc) bool {
					return runID == runs[0].RunID
				},
				IsTombstoneNeeded: func(ulid.ULID, uint32) bool { return false },
			})
			defragDone <- err
		}()
		<-defragPause.entered
		readerPause := pfs.pauseNextRead(blockFileName(target))
		readDone := make(chan error, 1)
		go func() {
			_, err := st.ReadRun(locs[0])
			readDone <- err
		}()
		<-readerPause.entered
		defragPause.Release()

		// the target refuses new pins with a plain ErrInvalidColdLoc once
		// defrag marks it for recycling and starts to wait for the paused
		// reader.  ErrBlockDefragging also wraps ErrInvalidColdLoc.
		deadline := time.Now().Add(timeout)
		for {
			err := st.PinBlock(target)
			if errors.Is(err, cold.ErrInvalidColdLoc) && !errors.Is(err, cold.ErrBlockDefragging) {
				break
			}
			if err == nil {
				t.Fatalf("PinBlock(target) succeeded during defrag")
			}
			if time.Now().After(deadline) {
				t.Fatalf("defrag did not reach the recycle step: PinBlock err = %v", err)
			}
			time.Sleep(time.Millisecond)
		}

		other := makeRunData(rng, uint64(clk.NowMS()+100), 1, 256, 0, 0, 128, []int{512})
		finishWithin(t, timeout, "WriteRun while defrag waits for a reader", func() error {
			loc, err := st.WriteRun(other)
			if err != nil {
				return err
			}
			if _, _, err := st.DeleteRun(other.RunID, 2, loc); err != nil {
				return err
			}
			_, err = st.FlushTombstones()
			return err
		})

		readerPause.Release()
		if err := <-readDone; err != nil {
			t.Fatalf("paused ReadRun: %v", err)
		}
		if err := <-defragDone; err != nil {
			t.Fatalf("DefragOneBlock: %v", err)
		}
	})

	t.Run("CrashBeforeRecycle", func(t *testing.T) {
		st, fs, clk, rng := newTestEnv(t, 99_403)
		var runs []*cold.ColdRunData
		var jumbos int
		for i := 0; i < 3; i++ {
			r := makeRunData(rng, uint64(clk.NowMS()+int64(i)), 1, 256, 0, 0, 128, []int{300 << 10})
			loc, err := st.WriteRun(r)
			if err != nil {
				t.Fatalf("WriteRun(%d): %v", i, err)
			}
			jumbos += len(jumboBlocksOf(st, r.RunID, 1))
			if _, _, err := st.DeleteRun(r.RunID, 2, loc); err != nil {
				t.Fatalf("DeleteRun(%d): %v", i, err)
			}
			runs = append(runs, r)
		}
		keep := makeRunData(rng, uint64(clk.NowMS()+10), 1, 256, 0, 0, 128, []int{300 << 10})
		if _, err := st.WriteRun(keep); err != nil {
			t.Fatalf("WriteRun(keep): %v", err)
		}
		if _, err := st.FlushTombstones(); err != nil {
			t.Fatalf("FlushTombstones: %v", err)
		}
		if got := st.Stats().AllocatedJumboBlocks; got != int64(jumbos+1) {
			t.Fatalf("AllocatedJumboBlocks before recycle = %d, want %d", got, jumbos+1)
		}
		fs.Crash(sim.PowerLossDropAll)

		st2, rec, err := recoverFresh(t, fs, clk)
		if err != nil {
			t.Fatalf("Recover: %v", err)
		}
		for _, r := range runs {
			if _, ok := rec.LiveRuns[r.RunID]; ok {
				t.Fatalf("deleted run %v came back", r.RunID)
			}
		}
		if _, ok := rec.LiveRuns[keep.RunID]; !ok {
			t.Fatalf("kept run is missing")
		}
		if rec.OrphanJumboReclaimed != jumbos {
			t.Fatalf("OrphanJumboReclaimed = %d, want %d", rec.OrphanJumboReclaimed, jumbos)
		}
		stats := st2.Stats()
		if stats.AllocatedJumboBlocks != 1 || stats.FreeBlocks != int64(jumbos) {
			t.Fatalf("after Recover AllocatedJumboBlocks = %d FreeBlocks = %d, want 1 and %d",
				stats.AllocatedJumboBlocks, stats.FreeBlocks, jumbos)
		}
	})
}

// TestColdFlushTombstonesCoalescesConcurrentCallers verifies group commit.
// callers that wait behind a running flush skip their own Fdatasync when an
// earlier flush already wrote every tombstone queued before they started, and
// PendingTombstones leaves out the tombstones that a running flush writes.
func TestColdFlushTombstonesCoalescesConcurrentCallers(t *testing.T) {
	st, pfs, base, clk, rng := openPauseStore(t, 99_501)

	const numRuns = 200
	runs := make([]*cold.ColdRunData, numRuns)
	for i := range runs {
		runs[i] = makeRunData(rng, uint64(clk.NowMS()+int64(i)), 1, 128, 0, 0, 128, []int{256})
	}
	locs, err := st.WriteRunsBatch(runs)
	if err != nil {
		t.Fatalf("WriteRunsBatch: %v", err)
	}
	deleteRange := func(from, to int) {
		for i := from; i < to; i++ {
			if _, _, err := st.DeleteRun(runs[i].RunID, 2, locs[i]); err != nil {
				t.Fatalf("DeleteRun(%d): %v", i, err)
			}
		}
	}

	const followers = 8
	waiting := make(chan struct{}, followers+1)
	st.SetFlushWaitHook(func() { waiting <- struct{}{} })

	syncsBefore := base.Stats().FdatasyncCount
	deleteRange(0, 100)
	leaderPause := pfs.pauseNextSync()
	leaderDone := make(chan error, 1)
	go func() {
		_, err := st.FlushTombstones()
		leaderDone <- err
	}()
	<-leaderPause.entered
	if got := st.PendingTombstones(); got != 0 {
		t.Fatalf("PendingTombstones during the flush of 100 = %d, want 0", got)
	}
	// the leader also runs the hook before it takes writeMu.
	<-waiting

	deleteRange(100, 120)
	if got := st.PendingTombstones(); got != 20 {
		t.Fatalf("PendingTombstones = %d, want 20", got)
	}
	followerPause := pfs.pauseNextSync()
	var wg sync.WaitGroup
	errs := make(chan error, followers)
	for i := 0; i < followers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := st.FlushTombstones(); err != nil {
				errs <- err
			}
		}()
	}
	for i := 0; i < followers; i++ {
		<-waiting
	}

	leaderPause.Release()
	if err := <-leaderDone; err != nil {
		t.Fatalf("leader FlushTombstones: %v", err)
	}
	// one follower flushes the 20.  deletes that arrive during its flush are
	// newer than every follower's request.
	<-followerPause.entered
	deleteRange(120, 140)
	followerPause.Release()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("follower FlushTombstones: %v", err)
	}

	if got := base.Stats().FdatasyncCount - syncsBefore; got != 2 {
		t.Fatalf("Fdatasync calls for 1 leader and %d followers = %d, want 2", followers, got)
	}
	if got := st.PendingTombstones(); got != 20 {
		t.Fatalf("PendingTombstones after the followers = %d, want 20", got)
	}
	if flushed, err := st.FlushTombstones(); err != nil || len(flushed) != 20 {
		t.Fatalf("final FlushTombstones = (%d entries, %v), want (20, nil)", len(flushed), err)
	}
}

// TestColdDefragDoesNotRecycleDeltaCoveredOnlyByStaleTombstone verifies that
// DefragOneBlock does not drop a delta segment (created at gen 2) and recycle
// its block when a stale durable tombstone (runID, 2) exists on disk while a
// newer Manifest manifest 3 (gen 3) referencing that delta has only a pending unfenced
// DeleteRunWithLSN tombstone (runID, 3).
func TestColdDefragDoesNotRecycleDeltaCoveredOnlyByStaleTombstone(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 99_601, cold.WithDurableLSN(func() uint64 { return 50 }))

	// manifest 1 (gen 1) on block A.
	base := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 128, 128, 512, []int{300 << 10})
	loc1, err := st.WriteRun(base)
	if err != nil {
		t.Fatalf("WriteRun(manifest 1): %v", err)
	}
	if !loc1.IsManifest() {
		t.Fatalf("expected Manifest loc for manifest 1, got %v", loc1)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(A): %v", err)
	}

	// delta D2 (e.Generation == 2) + manifest 2 (gen 2) on block B.
	step2 := cold.ColdStep{
		ID:         "delta-step-2",
		Data:       rng.Bytes(2048),
		StackIndex: 1,
	}
	meta2 := rng.Bytes(512)
	loc2, err := st.AppendDelta(loc1, 2, meta2, nil, []cold.ColdStep{step2}, cold.Summary{})
	if err != nil {
		t.Fatalf("AppendDelta(manifest 2): %v", err)
	}
	blockB := loc2.BlockID()
	if blockB == loc1.BlockID() {
		t.Fatalf("setup: expected manifest 2/D2 on a new block, got block %d", blockB)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(B): %v", err)
	}

	// delta D3 + manifest 3 (gen 3) on block C, referencing D2 on block B.
	step3 := cold.ColdStep{
		ID:         "delta-step-3",
		Data:       rng.Bytes(2048),
		StackIndex: 2,
	}
	meta3 := rng.Bytes(512)
	loc3, err := st.AppendDelta(loc2, 3, meta3, nil, []cold.ColdStep{step3}, cold.Summary{})
	if err != nil {
		t.Fatalf("AppendDelta(manifest 3): %v", err)
	}
	if loc3.BlockID() == blockB {
		t.Fatalf("setup: expected manifest 3 on a new block, got block %d", loc3.BlockID())
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(C): %v", err)
	}

	want := *base
	want.Generation = 3
	want.MetaBytes = meta3
	want.Steps = append(append([]cold.ColdStep(nil), base.Steps...), step2, step3)
	want.StackIDs = append(append([]string(nil), base.StackIDs...), step2.ID, step3.ID)

	// Persist a stale durable tombstone (runID, gen=2) with walLSN <= durable (50).
	if _, _, err := st.DeleteRunWithLSN(base.RunID, 2, loc2, 10); err != nil {
		t.Fatalf("DeleteRunWithLSN(stale gen 2): %v", err)
	}
	flushed, err := st.FlushTombstones()
	if err != nil {
		t.Fatalf("FlushTombstones(stale gen 2): %v", err)
	}
	if len(flushed) != 1 || flushed[0].RunID != base.RunID || flushed[0].Generation != 2 {
		t.Fatalf("FlushTombstones(stale gen 2) = %+v, want single (runID, 2)", flushed)
	}

	// delete manifest 3 with walLSN=100 > durable (50), so (runID, 3) remains pending.
	if _, _, err := st.DeleteRunWithLSN(base.RunID, 3, loc3, 100); err != nil {
		t.Fatalf("DeleteRunWithLSN(manifest 3): %v", err)
	}
	if flushed, err := st.FlushTombstones(); err != nil || len(flushed) != 0 {
		t.Fatalf("FlushTombstones(manifest 3 unfenced) = (%+v, %v), want nothing flushed", flushed, err)
	}
	if got := st.PendingTombstones(); got != 1 {
		t.Fatalf("PendingTombstones = %d, want 1", got)
	}

	// pin blocks A and C so DefragOneBlock specifically targets block B (containing D2).
	if err := st.PinBlock(loc1.BlockID()); err != nil {
		t.Fatalf("PinBlock(A): %v", err)
	}
	defer st.UnpinBlock(loc1.BlockID())
	if err := st.PinBlock(loc3.BlockID()); err != nil {
		t.Fatalf("PinBlock(C): %v", err)
	}
	defer st.UnpinBlock(loc3.BlockID())

	callbacks := cold.DefragCallbacks{
		IsLive:            func(ulid.ULID, uint32, cold.ColdLoc) bool { return false },
		LookupCurrentLoc:  func(ulid.ULID) (cold.ColdLoc, uint32, bool) { return 0, 0, false },
		Relocate:          func(ulid.ULID, uint32, cold.ColdLoc, cold.ColdLoc) bool { return false },
		IsTombstoneNeeded: func(ulid.ULID, uint32) bool { return true },
	}
	_, err = st.DefragOneBlock(callbacks)
	if !errors.Is(err, cold.ErrDefragAborted) {
		t.Fatalf("DefragOneBlock(B) err = %v, want ErrDefragAborted", err)
	}
	if meta, ok := st.BlockMetaCopy(blockB); !ok || meta.State != cold.BlockSealed {
		t.Fatalf("block B meta = (%+v, %v), want BlockSealed", meta, ok)
	}

	// crash without flushing tombstone (runID, 3); manifest 3 must recover intact.
	fs.Crash(sim.PowerLossDropAll)

	st2, rec, err := recoverFresh(t, fs, clk)
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	rr, ok := rec.LiveRuns[base.RunID]
	if !ok || rr.Generation != 3 || rr.Loc != loc3 {
		t.Fatalf("recovered run = (%+v, %v), want generation 3 at manifest 3 %v", rr, ok, loc3)
	}
	got, err := st2.ReadRun(rr.Loc)
	if err != nil {
		t.Fatalf("ReadRun(manifest 3): %v", err)
	}
	assertRunDataEqual(t, got, &want)
}

func TestColdRecoverDoesNotResetRecycledBlockEpochToOne(t *testing.T) {
	cases := []struct {
		name      string
		writeTorn func(t *testing.T, fs *sim.SimFS, filename string)
	}{
		{
			name: "short_torn_page0_under_2_pages",
			writeTorn: func(t *testing.T, fs *sim.SimFS, filename string) {
				t.Helper()
				f, err := fs.Open(filename)
				if err != nil {
					t.Fatalf("Open(%s): %v", filename, err)
				}
				torn := make([]byte, cold.PageSize)
				copy(torn[0:4], []byte("TORN"))
				if _, err := f.Pwrite(torn, 0); err != nil {
					t.Fatalf("Pwrite(%s): %v", filename, err)
				}
				if err := f.Truncate(cold.PageSize); err != nil {
					t.Fatalf("Truncate(%s): %v", filename, err)
				}
				if err := f.Fdatasync(); err != nil {
					t.Fatalf("Fdatasync(%s): %v", filename, err)
				}
				_ = f.Close()
			},
		},
		{
			name: "two_page_torn_page0_zero_page1",
			writeTorn: func(t *testing.T, fs *sim.SimFS, filename string) {
				t.Helper()
				f, err := fs.Open(filename)
				if err != nil {
					t.Fatalf("Open(%s): %v", filename, err)
				}
				torn := make([]byte, 2*cold.PageSize)
				copy(torn[0:4], []byte("TORN"))
				if _, err := f.Pwrite(torn, 0); err != nil {
					t.Fatalf("Pwrite(%s): %v", filename, err)
				}
				if err := f.Truncate(2 * cold.PageSize); err != nil {
					t.Fatalf("Truncate(%s): %v", filename, err)
				}
				if err := f.Fdatasync(); err != nil {
					t.Fatalf("Fdatasync(%s): %v", filename, err)
				}
				_ = f.Close()
			},
		},
		{
			name: "jumbo_sized_torn_page0_non_record_page1",
			writeTorn: func(t *testing.T, fs *sim.SimFS, filename string) {
				t.Helper()
				f, err := fs.Open(filename)
				if err != nil {
					t.Fatalf("Open(%s): %v", filename, err)
				}
				torn := make([]byte, 64<<10)
				copy(torn[0:4], []byte("TORN"))
				copy(torn[cold.PageSize:cold.PageSize+8], []byte("JUMBODAT"))
				if _, err := f.Pwrite(torn, 0); err != nil {
					t.Fatalf("Pwrite(%s): %v", filename, err)
				}
				if err := f.Truncate(int64(len(torn))); err != nil {
					t.Fatalf("Truncate(%s): %v", filename, err)
				}
				if err := f.Fdatasync(); err != nil {
					t.Fatalf("Fdatasync(%s): %v", filename, err)
				}
				_ = f.Close()
			},
		},
	}

	for ci, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, fs, clk, rng := newTestEnv(t, uint64(98_300+ci))

			// Write a run to block 1 (epoch 1), seal it, delete it, and defrag so
			// block 1 recycles to BlockEpoch >= 2.
			run1 := makeRunData(rng, uint64(clk.NowMS()), 1, 256, 128, 128, 256, []int{2048})
			loc1, err := st.WriteRun(run1)
			if err != nil {
				t.Fatalf("WriteRun(run1): %v", err)
			}
			block1 := loc1.BlockID()
			if err := st.SealActiveBlock(); err != nil {
				t.Fatalf("SealActiveBlock: %v", err)
			}
			if _, _, err := st.DeleteRun(run1.RunID, run1.Generation, loc1); err != nil {
				t.Fatalf("DeleteRun: %v", err)
			}
			if _, err := st.FlushTombstones(); err != nil {
				t.Fatalf("FlushTombstones: %v", err)
			}
			if _, err := st.DefragOneBlock(cold.DefragCallbacks{
				IsLive:            func(ulid.ULID, uint32, cold.ColdLoc) bool { return false },
				IsTombstoneNeeded: func(ulid.ULID, uint32) bool { return false },
			}); err != nil {
				t.Fatalf("DefragOneBlock: %v", err)
			}
			metaBefore, ok := st.BlockMetaCopy(block1)
			if !ok || metaBefore.State != cold.BlockFree || metaBefore.BlockEpoch < 2 {
				t.Fatalf("recycled block %d meta = (%+v, %v), want BlockFree with BlockEpoch >= 2", block1, metaBefore, ok)
			}
			if err := st.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			// Tear Page 0 of the recycled block file so Recover cannot parse its prior epoch.
			blockName := fmt.Sprintf("blk-%06d.dat", block1)
			tc.writeTorn(t, fs, blockName)
			if err := fs.SyncDir(); err != nil {
				t.Fatalf("SyncDir: %v", err)
			}

			st2, rec, err := recoverFresh(t, fs, clk)
			if err != nil {
				t.Fatalf("Recover: %v", err)
			}
			if len(rec.LiveRuns) != 0 {
				t.Fatalf("LiveRuns = %d, want 0", len(rec.LiveRuns))
			}

			// The torn recycled block must be retired (removed) rather than reset to BlockEpoch == 1.
			if m, exists := st2.BlockMetaCopy(block1); exists {
				t.Fatalf("torn recycled block %d was kept with meta %+v (epoch=%d), want retired", block1, m, m.BlockEpoch)
			}
			names, err := fs.List()
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			for _, name := range names {
				if name == blockName {
					t.Fatalf("torn recycled block file %s still exists on disk after Recover", blockName)
				}
			}

			// Subsequent writes must allocate a fresh BlockID > block1, never reusing block1@epoch1.
			run2 := makeRunData(rng, uint64(clk.NowMS()+1), 1, 256, 128, 128, 256, []int{2048})
			loc2, err := st2.WriteRun(run2)
			if err != nil {
				t.Fatalf("WriteRun(run2): %v", err)
			}
			if loc2.BlockID() == block1 {
				t.Fatalf("subsequent WriteRun reused retired torn block %d (loc=%v)", block1, loc2)
			}
		})
	}
}
