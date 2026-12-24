package cold_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
)

func newTestClockTime() time.Time {
	return time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
}

// nthPwriteNoSpaceFS wraps a sys.FileStore and fails the Nth Pwrite (1-indexed)
// on targetPath after writing 1 partial page so callers must truncate cleanly.
type nthPwriteNoSpaceFS struct {
	sys.FileStore
	mu         sync.Mutex
	targetPath string
	failAt     int
	seen       int
}

func (w *nthPwriteNoSpaceFS) Open(name string) (sys.File, error) {
	f, err := w.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &nthPwriteNoSpaceFile{File: f, parent: w, name: name}, nil
}

type nthPwriteNoSpaceFile struct {
	sys.File
	parent *nthPwriteNoSpaceFS
	name   string
}

func (f *nthPwriteNoSpaceFile) Pwrite(p []byte, off int64) (int, error) {
	f.parent.mu.Lock()
	shouldFail := false
	if f.name == f.parent.targetPath && f.parent.failAt > 0 {
		f.parent.seen++
		if f.parent.seen == f.parent.failAt {
			shouldFail = true
		}
	}
	f.parent.mu.Unlock()
	if shouldFail {
		if len(p) >= cold.PageSize {
			_, _ = f.File.Pwrite(p[:cold.PageSize], off)
		}
		return 0, sim.ErrNoSpace
	}
	return f.File.Pwrite(p, off)
}

func makeSummary(tag uint64) cold.Summary {
	var s cold.Summary
	binary.LittleEndian.PutUint64(s[0:8], tag)
	s[8] = 1
	return s
}

// TestWriteBatchNormalDeltaCoalescing verifies that AppendDeltasBatch coalesces
// normal-run deltas into 1 MiB Pwrite+Fdatasync chunks (instead of 1 Fdatasync
// per delta), decrements old block LiveBytes so defrag recycles the old block,
// and survives recovery intact.
func TestWriteBatchNormalDeltaCoalescing(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 9101)

	const count = 300 // 300 x 1-page (~1.2 MiB) -> 2 coalesced chunks
	baseRuns := make([]*cold.ColdRunData, count)
	for i := 0; i < count; i++ {
		r := makeRunData(rng, uint64(1000+i), 1, 200, 64, 32, 128, []int{128})
		r.Summary = makeSummary(uint64(i + 1))
		baseRuns[i] = r
	}

	baseLocs, err := st.WriteRunsBatch(baseRuns)
	if err != nil {
		t.Fatalf("WriteRunsBatch(base): %v", err)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock: %v", err)
	}

	// Record all sealed block IDs holding base runs.
	oldBlocks := make(map[uint64]struct{})
	for _, loc := range baseLocs {
		bid, _, _, isMan, _ := cold.DecodeColdLoc(loc)
		if isMan {
			t.Fatalf("expected NormalRun base loc, got Manifest")
		}
		oldBlocks[bid] = struct{}{}
	}

	deltas := make([]cold.ColdDeltaWrite, count)
	wantRuns := make([]*cold.ColdRunData, count)
	for i := 0; i < count; i++ {
		newMeta := rng.Bytes(220)
		var newDefers []byte
		if i%2 == 0 {
			newDefers = rng.Bytes(80) // replace defers
		} // odd indices leave UpdatedDefers == nil to verify preservation
		newStep := cold.ColdStep{
			ID:         fmt.Sprintf("delta-%04d", i),
			Data:       rng.Bytes(160),
			StackIndex: 1,
			Flags:      2,
		}
		sum := makeSummary(uint64(10000 + i))
		deltas[i] = cold.ColdDeltaWrite{
			OldLoc:        baseLocs[i],
			NewGen:        2,
			UpdatedMeta:   newMeta,
			UpdatedDefers: newDefers,
			NewSteps:      []cold.ColdStep{newStep},
			Summary:       sum,
		}

		want := &cold.ColdRunData{
			RunID:       baseRuns[i].RunID,
			Generation:  2,
			MetaBytes:   newMeta,
			DeferBytes:  baseRuns[i].DeferBytes,
			StepInBytes: baseRuns[i].StepInBytes,
			EventsBytes: baseRuns[i].EventsBytes,
			StackIDs:    append(append([]string(nil), baseRuns[i].StackIDs...), newStep.ID),
			Steps:       append(append([]cold.ColdStep(nil), baseRuns[i].Steps...), newStep),
			Summary:     sum,
		}
		if newDefers != nil {
			want.DeferBytes = newDefers
		}
		wantRuns[i] = want
	}

	syncsBefore := fs.Stats().FdatasyncCount
	newLocs, err := st.AppendDeltasBatch(deltas)
	if err != nil {
		t.Fatalf("AppendDeltasBatch: %v", err)
	}
	syncsDelta := fs.Stats().FdatasyncCount - syncsBefore

	// 300 x 1-page (~1.2 MiB) should take ~2 coalesced Fdatasyncs (plus 1 for
	// initializing the new active block), nowhere near 300.
	if syncsDelta > 6 {
		t.Fatalf("AppendDeltasBatch(%d) issued %d Fdatasyncs, want <= 6 coalesced", count, syncsDelta)
	}
	t.Logf("AppendDeltasBatch(%d) Fdatasyncs = %d", count, syncsDelta)

	for i := 0; i < count; i++ {
		if newLocs[i].IsZero() {
			t.Fatalf("newLocs[%d] is zero", i)
		}
		got, err := st.ReadRun(newLocs[i])
		if err != nil {
			t.Fatalf("ReadRun(%d): %v", i, err)
		}
		assertRunDataEqual(t, got, wantRuns[i])
	}

	// Every superseded old block must now have LiveBytes == 0 and recycle via DefragOneBlock.
	for bid := range oldBlocks {
		bm, ok := st.BlockMetaCopy(bid)
		if !ok {
			t.Fatalf("missing old block %d", bid)
		}
		if bm.LiveBytes != 0 {
			t.Fatalf("old block %d LiveBytes = %d, want 0 after batched delta", bid, bm.LiveBytes)
		}
	}

	// Defrag should recycle every superseded old block with 0 records relocated.
	for range oldBlocks {
		res, err := st.DefragOneBlock(cold.DefragCallbacks{
			IsLive: func(_ ulid.ULID, _ uint32, _ cold.ColdLoc) bool { return false },
		})
		if err != nil {
			t.Fatalf("DefragOneBlock: %v", err)
		}
		if res.RecordsRelocated != 0 {
			t.Fatalf("DefragOneBlock relocated %d records from fully superseded block, want 0", res.RecordsRelocated)
		}
	}

	// Close, reopen, and Recover: all 300 runs must recover at gen=2 with exact data & Summary.
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = st2.Close() }()

	rec, err := st2.Recover()
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if len(rec.LiveRuns) != count {
		t.Fatalf("recovered %d live runs, want %d", len(rec.LiveRuns), count)
	}
	for i := 0; i < count; i++ {
		rr, ok := rec.LiveRuns[wantRuns[i].RunID]
		if !ok {
			t.Fatalf("missing recovered run %d", i)
		}
		if rr.Generation != 2 {
			t.Fatalf("run %d recovered gen = %d, want 2", i, rr.Generation)
		}
		if rr.Summary != wantRuns[i].Summary {
			t.Fatalf("run %d recovered summary mismatch", i)
		}
		got, err := st2.ReadRun(rr.Loc)
		if err != nil {
			t.Fatalf("ReadRun after recover (%d): %v", i, err)
		}
		assertRunDataEqual(t, got, wantRuns[i])
	}
}

// TestWriteBatchMixedHotAndDeltaCoalescing verifies that WriteBatch coalesces
// interleaved new runs and normal-run deltas into a single 1 MiB Pwrite +
// Fdatasync without splitting chunks.
func TestWriteBatchMixedHotAndDeltaCoalescing(t *testing.T) {
	st, fs, _, rng := newTestEnv(t, 9102)

	const pairs = 80 // 80 deltas + 80 new runs = 160 x 1-page (~640 KiB < 1 MiB)
	baseRuns := make([]*cold.ColdRunData, pairs)
	for i := 0; i < pairs; i++ {
		baseRuns[i] = makeRunData(rng, uint64(2000+i), 1, 180, 48, 0, 128, []int{100})
	}
	baseLocs, err := st.WriteRunsBatch(baseRuns)
	if err != nil {
		t.Fatalf("WriteRunsBatch(base): %v", err)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock: %v", err)
	}
	// Pre-write 1 warmup run so the new active block is already initialized and
	// we can measure the exact single Fdatasync of the mixed batch.
	warmRun := makeRunData(rng, 2999, 1, 64, 0, 0, 64, []int{32})
	if _, err := st.WriteRun(warmRun); err != nil {
		t.Fatalf("WriteRun(warmup): %v", err)
	}

	ops := make([]cold.BatchWriteOp, 0, pairs*2)
	want := make([]*cold.ColdRunData, 0, pairs*2)
	for i := 0; i < pairs; i++ {
		// Delta op
		newMeta := rng.Bytes(200)
		newStep := cold.ColdStep{ID: fmt.Sprintf("d-%03d", i), Data: rng.Bytes(96), StackIndex: 1}
		sum := makeSummary(uint64(500 + i))
		d := &cold.ColdDeltaWrite{
			OldLoc:      baseLocs[i],
			NewGen:      2,
			UpdatedMeta: newMeta,
			NewSteps:    []cold.ColdStep{newStep},
			Summary:     sum,
		}
		ops = append(ops, cold.BatchWriteOp{Delta: d})
		want = append(want, &cold.ColdRunData{
			RunID:       baseRuns[i].RunID,
			Generation:  2,
			MetaBytes:   newMeta,
			DeferBytes:  baseRuns[i].DeferBytes,
			StepInBytes: baseRuns[i].StepInBytes,
			EventsBytes: baseRuns[i].EventsBytes,
			StackIDs:    append(append([]string(nil), baseRuns[i].StackIDs...), newStep.ID),
			Steps:       append(append([]cold.ColdStep(nil), baseRuns[i].Steps...), newStep),
			Summary:     sum,
		})

		// New Run op
		nr := makeRunData(rng, uint64(3000+i), 1, 180, 32, 0, 100, []int{96})
		nr.Summary = makeSummary(uint64(900 + i))
		ops = append(ops, cold.BatchWriteOp{Run: nr})
		want = append(want, nr)
	}

	syncsBefore := fs.Stats().FdatasyncCount
	locs, err := st.WriteBatch(ops)
	if err != nil {
		t.Fatalf("WriteBatch(mixed): %v", err)
	}
	syncs := fs.Stats().FdatasyncCount - syncsBefore
	if syncs != 1 {
		t.Fatalf("WriteBatch(160 mixed ops < 1 MiB) issued %d Fdatasyncs, want 1", syncs)
	}

	for i, loc := range locs {
		if loc.IsZero() {
			t.Fatalf("locs[%d] is zero", i)
		}
		got, err := st.ReadRun(loc)
		if err != nil {
			t.Fatalf("ReadRun(%d): %v", i, err)
		}
		assertRunDataEqual(t, got, want[i])
	}

	// Base block must have LiveBytes == 0.
	bid, _, _, _, _ := cold.DecodeColdLoc(baseLocs[0])
	bm, ok := st.BlockMetaCopy(bid)
	if !ok || bm.LiveBytes != 0 {
		t.Fatalf("base block %d LiveBytes = %d (ok=%v), want 0", bid, bm.LiveBytes, ok)
	}
}

// TestWriteBatchPromotionAndManifestDelta verifies mixed batches containing
// normal-run deltas, a normal-run promotion to Manifest+Jumbo mid-batch, a
// Manifest incremental delta, and new Normal + Manifest runs.
func TestWriteBatchPromotionAndManifestDelta(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 9103)

	// Base normal runs A, B, C, D.
	runA := makeRunData(rng, 4001, 1, 200, 32, 0, 128, []int{128})
	runB := makeRunData(rng, 4002, 1, 200, 32, 0, 128, []int{128})
	runC := makeRunData(rng, 4003, 1, 200, 32, 0, 128, []int{128})
	runD := makeRunData(rng, 4004, 1, 200, 32, 0, 128, []int{128})
	baseNormalLocs, err := st.WriteRunsBatch([]*cold.ColdRunData{runA, runB, runC, runD})
	if err != nil {
		t.Fatalf("WriteRunsBatch: %v", err)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(normal): %v", err)
	}
	normalBlockID, _, _, _, _ := cold.DecodeColdLoc(baseNormalLocs[0])

	// Base Manifest run M (has an oversized 5 MiB step).
	runM := makeRunData(rng, 4005, 1, 200, 32, 0, 128, []int{5 << 20})
	locM, err := st.WriteRun(runM)
	if err != nil {
		t.Fatalf("WriteRun(M): %v", err)
	}
	_, _, _, isManM, _ := cold.DecodeColdLoc(locM)
	if !isManM {
		t.Fatalf("expected M to be Manifest")
	}
	jumbosBefore := st.Stats().AllocatedJumboBlocks

	// Build mixed WriteBatch:
	// 0: normal delta on A (stays normal)
	// 1: normal delta on B with 5 MiB step -> promotes to Manifest + Oversized!
	// 2: new normal run N1
	// 3: manifest delta on M with compact 8 KiB step -> RecDeltaSegment (no new Oversized!)
	// 4: normal delta on C (stays normal)
	// 5: normal delta on D (stays normal)
	// 6: new Manifest run L1 (5 MiB step -> Oversized)
	stepA := cold.ColdStep{ID: "a-delta", Data: rng.Bytes(256), StackIndex: 1}
	metaA := rng.Bytes(210)
	stepB := cold.ColdStep{ID: "b-jumbo", Data: rng.Bytes(5 << 20), StackIndex: 1}
	metaB := rng.Bytes(210)
	runN1 := makeRunData(rng, 4010, 1, 180, 16, 0, 64, []int{64})
	stepM := cold.ColdStep{ID: "m-compact", Data: rng.Bytes(8 << 10), StackIndex: 1}
	metaM := rng.Bytes(210)
	stepC := cold.ColdStep{ID: "c-delta", Data: rng.Bytes(256), StackIndex: 1}
	metaC := rng.Bytes(210)
	stepD := cold.ColdStep{ID: "d-delta", Data: rng.Bytes(256), StackIndex: 1}
	metaD := rng.Bytes(210)
	runL1 := makeRunData(rng, 4011, 1, 180, 16, 0, 64, []int{5 << 20})

	ops := []cold.BatchWriteOp{
		{Delta: &cold.ColdDeltaWrite{OldLoc: baseNormalLocs[0], NewGen: 2, UpdatedMeta: metaA, NewSteps: []cold.ColdStep{stepA}, Summary: makeSummary(1)}},
		{Delta: &cold.ColdDeltaWrite{OldLoc: baseNormalLocs[1], NewGen: 2, UpdatedMeta: metaB, NewSteps: []cold.ColdStep{stepB}, Summary: makeSummary(2)}},
		{Run: runN1},
		{Delta: &cold.ColdDeltaWrite{OldLoc: locM, NewGen: 2, UpdatedMeta: metaM, NewSteps: []cold.ColdStep{stepM}, Summary: makeSummary(3)}},
		{Delta: &cold.ColdDeltaWrite{OldLoc: baseNormalLocs[2], NewGen: 2, UpdatedMeta: metaC, NewSteps: []cold.ColdStep{stepC}, Summary: makeSummary(4)}},
		{Delta: &cold.ColdDeltaWrite{OldLoc: baseNormalLocs[3], NewGen: 2, UpdatedMeta: metaD, NewSteps: []cold.ColdStep{stepD}, Summary: makeSummary(5)}},
		{Run: runL1},
	}

	locs, err := st.WriteBatch(ops)
	if err != nil {
		t.Fatalf("WriteBatch: %v", err)
	}

	// Verify Normal vs Manifest layout flags.
	wantManifest := []bool{false, true, false, true, false, false, true}
	for i, wantM := range wantManifest {
		if locs[i].IsZero() {
			t.Fatalf("locs[%d] is zero", i)
		}
		_, _, _, gotM, _ := cold.DecodeColdLoc(locs[i])
		if gotM != wantM {
			t.Fatalf("locs[%d] isManifest = %v, want %v", i, gotM, wantM)
		}
	}

	// B promoted (1 new Jumbo) + L1 new Manifest (1 new Jumbo); M's compact delta
	// must NOT allocate a new Jumbo!
	if gotJumbos := st.Stats().AllocatedJumboBlocks; gotJumbos != jumbosBefore+2 {
		t.Fatalf("AllocatedJumboBlocks = %d, want %d (B promotion + L1 only)", gotJumbos, jumbosBefore+2)
	}

	// Old block holding A, B, C, D must have LiveBytes == 0!
	bm, ok := st.BlockMetaCopy(normalBlockID)
	if !ok || bm.LiveBytes != 0 {
		t.Fatalf("old normal block %d LiveBytes = %d (ok=%v), want 0", normalBlockID, bm.LiveBytes, ok)
	}

	// Verify ReadRun for every item.
	checkMerged := func(loc cold.ColdLoc, base *cold.ColdRunData, meta []byte, stp cold.ColdStep) {
		t.Helper()
		want := &cold.ColdRunData{
			RunID:       base.RunID,
			Generation:  2,
			MetaBytes:   meta,
			DeferBytes:  base.DeferBytes,
			StepInBytes: base.StepInBytes,
			EventsBytes: base.EventsBytes,
			StackIDs:    append(append([]string(nil), base.StackIDs...), stp.ID),
			Steps:       append(append([]cold.ColdStep(nil), base.Steps...), stp),
		}
		got, err := st.ReadRun(loc)
		if err != nil {
			t.Fatalf("ReadRun: %v", err)
		}
		assertRunDataEqual(t, got, want)
	}
	checkMerged(locs[0], runA, metaA, stepA)
	checkMerged(locs[1], runB, metaB, stepB)
	if got, err := st.ReadRun(locs[2]); err != nil {
		t.Fatalf("ReadRun(N1): %v", err)
	} else {
		assertRunDataEqual(t, got, runN1)
	}
	checkMerged(locs[3], runM, metaM, stepM)
	checkMerged(locs[4], runC, metaC, stepC)
	checkMerged(locs[5], runD, metaD, stepD)
	if got, err := st.ReadRun(locs[6]); err != nil {
		t.Fatalf("ReadRun(L1): %v", err)
	} else {
		assertRunDataEqual(t, got, runL1)
	}

	// Verify Recover restores all 7 runs cleanly.
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = st2.Close() }()
	rec, err := st2.Recover()
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if len(rec.LiveRuns) != 7 {
		t.Fatalf("recovered %d live runs, want 7", len(rec.LiveRuns))
	}
}

// TestWriteBatchManifest255SegmentCompactionRecyclesJumbos verifies that when a
// Manifest delta inside WriteBatch crosses MaxSegmentsPerManifest (255),
// compaction succeeds and queued old Jumbo blocks are recycled after writeMu is
// released.
func TestWriteBatchManifest255SegmentCompactionRecyclesJumbos(t *testing.T) {
	st, _, _, rng := newTestEnv(t, 9104)

	run := makeRunData(rng, 5001, 1, 200, 0, 0, 128, []int{5 << 20})
	loc, err := st.WriteRun(run)
	if err != nil {
		t.Fatalf("WriteRun: %v", err)
	}
	gen := uint32(1)
	// Add 254 compact delta segments -> reaches 255 total segments (1 Jumbo + 254 DeltaSegments).
	for i := 0; i < cold.MaxSegmentsPerManifest-1; i++ {
		gen++
		step := cold.ColdStep{ID: fmt.Sprintf("s-%03d", i), Data: rng.Bytes(128), StackIndex: uint16(i + 1)}
		loc, err = st.AppendDelta(loc, gen, rng.Bytes(200), nil, []cold.ColdStep{step}, makeSummary(uint64(gen)))
		if err != nil {
			t.Fatalf("AppendDelta(%d): %v", i, err)
		}
	}

	// 255th delta inside WriteBatch triggers compaction into fresh Jumbo + Manifest
	// and must recycle the old Jumbo block once writeMu is released.
	gen++
	finalMeta := rng.Bytes(210)
	finalStep := cold.ColdStep{ID: "s-compact", Data: rng.Bytes(256), StackIndex: cold.MaxSegmentsPerManifest}
	locs, err := st.WriteBatch([]cold.BatchWriteOp{
		{Delta: &cold.ColdDeltaWrite{
			OldLoc:      loc,
			NewGen:      gen,
			UpdatedMeta: finalMeta,
			NewSteps:    []cold.ColdStep{finalStep},
			Summary:     makeSummary(uint64(gen)),
		}},
	})
	if err != nil {
		t.Fatalf("WriteBatch(compact): %v", err)
	}
	if locs[0].IsZero() {
		t.Fatalf("compacted loc is zero")
	}
	// Old Jumbo should have been recycled right after WriteBatch released writeMu.
	if got := st.Stats().AllocatedJumboBlocks; got != 1 {
		t.Fatalf("AllocatedJumboBlocks after compaction = %d, want 1", got)
	}
	gotRun, err := st.ReadRun(locs[0])
	if err != nil {
		t.Fatalf("ReadRun(compacted): %v", err)
	}
	if len(gotRun.Steps) != cold.MaxSegmentsPerManifest+1 {
		t.Fatalf("compacted step count = %d, want %d", len(gotRun.Steps), cold.MaxSegmentsPerManifest+1)
	}
	if !bytes.Equal(gotRun.MetaBytes, finalMeta) {
		t.Fatalf("compacted MetaBytes mismatch")
	}
}

// TestWriteBatchErrInvalidColdLocSkipsWithoutLosingValidItems verifies that
// stale or zero OldLoc entries in a WriteBatch return ErrInvalidColdLoc with
// locs[i] == 0 while all valid items in the same batch still coalesce and commit.
func TestWriteBatchErrInvalidColdLocSkipsWithoutLosingValidItems(t *testing.T) {
	st, fs, _, rng := newTestEnv(t, 9105)

	r0 := makeRunData(rng, 6001, 1, 180, 0, 0, 128, []int{128})
	r1 := makeRunData(rng, 6002, 1, 180, 0, 0, 128, []int{128})
	r2 := makeRunData(rng, 6003, 1, 180, 0, 0, 128, []int{128})
	baseLocs, err := st.WriteRunsBatch([]*cold.ColdRunData{r0, r1, r2})
	if err != nil {
		t.Fatalf("WriteRunsBatch: %v", err)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock: %v", err)
	}
	bid, poff, pcnt, isMan, isOver := cold.DecodeColdLoc(baseLocs[1])
	staleLoc := cold.EncodeColdLoc(bid+999, poff, pcnt, isMan, isOver) // non-existent segment ID

	// Pre-open active block so the valid items coalesce into 1 Fdatasync.
	if _, err := st.WriteRun(makeRunData(rng, 6000, 1, 64, 0, 0, 64, []int{32})); err != nil {
		t.Fatalf("WriteRun(warm): %v", err)
	}

	rNew := makeRunData(rng, 6004, 1, 180, 0, 0, 128, []int{128})
	ops := []cold.BatchWriteOp{
		{Delta: &cold.ColdDeltaWrite{OldLoc: baseLocs[0], NewGen: 2, UpdatedMeta: rng.Bytes(180), NewSteps: []cold.ColdStep{{ID: "d0", Data: rng.Bytes(64), StackIndex: 1}}}},
		{Delta: &cold.ColdDeltaWrite{OldLoc: 0, NewGen: 2, UpdatedMeta: rng.Bytes(180)}},
		{Run: rNew},
		{Delta: &cold.ColdDeltaWrite{OldLoc: staleLoc, NewGen: 2, UpdatedMeta: rng.Bytes(180)}},
		{Delta: &cold.ColdDeltaWrite{OldLoc: baseLocs[2], NewGen: 2, UpdatedMeta: rng.Bytes(180), NewSteps: []cold.ColdStep{{ID: "d2", Data: rng.Bytes(64), StackIndex: 1}}}},
	}

	syncsBefore := fs.Stats().FdatasyncCount
	locs, err := st.WriteBatch(ops)
	if !errors.Is(err, cold.ErrInvalidColdLoc) {
		t.Fatalf("WriteBatch err = %v, want ErrInvalidColdLoc", err)
	}
	if syncs := fs.Stats().FdatasyncCount - syncsBefore; syncs != 1 {
		t.Fatalf("WriteBatch with skipped invalid locs issued %d Fdatasyncs, want 1", syncs)
	}
	if locs[1] != 0 || locs[3] != 0 {
		t.Fatalf("expected invalid locs[1]=%d locs[3]=%d to be 0", locs[1], locs[3])
	}
	for _, idx := range []int{0, 2, 4} {
		if locs[idx] == 0 {
			t.Fatalf("valid locs[%d] is 0, want non-zero", idx)
		}
		if _, rErr := st.ReadRun(locs[idx]); rErr != nil {
			t.Fatalf("ReadRun(locs[%d]): %v", idx, rErr)
		}
	}

	// Old block still has r1 live (1 page = 4096 B), while r0 and r2 were decremented.
	bm, ok := st.BlockMetaCopy(bid)
	if !ok {
		t.Fatalf("missing block %d", bid)
	}
	if bm.LiveBytes != uint32(pcnt)*cold.PageSize {
		t.Fatalf("old block LiveBytes = %d, want %d (only r1 still live)", bm.LiveBytes, uint32(pcnt)*cold.PageSize)
	}
}

// TestWriteBatchPartialIOFailureRollbackAndLiveBytes verifies that:
//  1. On Pwrite ENOSPC in a 2nd coalesced chunk, chunk 1 stays committed (with
//     its old LiveBytes decremented), while chunk 2 returns locs==0, truncates
//     partial bytes, and leaves chunk 2's old LiveBytes untouched.
//  2. On Fdatasync failure, the store halts, returns locs==0, and leaves old
//     block LiveBytes untouched.
func TestWriteBatchPartialIOFailureRollbackAndLiveBytes(t *testing.T) {
	t.Run("ENOSPCOnSecondChunk", func(t *testing.T) {
		rng := sim.NewRand(9106)
		clk := sim.NewSimClock(newTestClockTime())
		baseFS := sim.NewSimFS(rng.Derive("disk"))
		baseFS.SetRequireAlignedIO(cold.PageSize)
		wfs := &nthPwriteNoSpaceFS{FileStore: baseFS}
		st, err := cold.Open(wfs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("cold.Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		const count = 300 // 256 pages in chunk 1 + 44 pages in chunk 2
		baseRuns := make([]*cold.ColdRunData, count)
		for i := 0; i < count; i++ {
			baseRuns[i] = makeRunData(rng, uint64(7000+i), 1, 180, 0, 0, 128, []int{128})
		}
		baseLocs, err := st.WriteRunsBatch(baseRuns)
		if err != nil {
			t.Fatalf("WriteRunsBatch(base): %v", err)
		}
		if err := st.SealActiveBlock(); err != nil {
			t.Fatalf("SealActiveBlock: %v", err)
		}
		oldBlockID, _, _, _, _ := cold.DecodeColdLoc(baseLocs[0])

		// Pre-open Block 2 so the 2nd Pwrite in WriteBatch is chunk 2's coalesced Pwrite.
		warmLoc, err := st.WriteRun(makeRunData(rng, 7999, 1, 64, 0, 0, 64, []int{32}))
		if err != nil {
			t.Fatalf("WriteRun(warm): %v", err)
		}
		blk2Name := fmt.Sprintf("seg-%06d.dat", warmLoc.BlockID())

		deltas := make([]cold.ColdDeltaWrite, count)
		for i := 0; i < count; i++ {
			deltas[i] = cold.ColdDeltaWrite{
				OldLoc:      baseLocs[i],
				NewGen:      2,
				UpdatedMeta: rng.Bytes(180),
				NewSteps:    []cold.ColdStep{{ID: fmt.Sprintf("d-%03d", i), Data: rng.Bytes(128), StackIndex: 1}},
			}
		}

		// Fail the 2nd Pwrite (chunk 2) on blk2 with partial write + ENOSPC
		// while allowing chunk 1 (1st Pwrite) to commit.
		wfs.mu.Lock()
		wfs.targetPath = blk2Name
		wfs.failAt = 2
		wfs.seen = 0
		wfs.mu.Unlock()

		locs, err := st.AppendDeltasBatch(deltas)
		if !errors.Is(err, sim.ErrNoSpace) {
			t.Fatalf("AppendDeltasBatch err = %v, want ErrNoSpace", err)
		}

		committed := 0
		uncommitted := 0
		var lastCommittedLoc cold.ColdLoc
		for _, loc := range locs {
			if loc != 0 {
				committed++
				lastCommittedLoc = loc
				if _, rErr := st.ReadRun(loc); rErr != nil {
					t.Fatalf("ReadRun(committed): %v", rErr)
				}
			} else {
				uncommitted++
			}
		}
		if committed == 0 || uncommitted == 0 {
			t.Fatalf("expected partial commit: committed=%d uncommitted=%d", committed, uncommitted)
		}

		// Block 2 must be truncated back to the end of chunk 1 (no torn partial page left).
		wantBlk2Size := int64(lastCommittedLoc.PageOff()+lastCommittedLoc.PageCnt()) * cold.PageSize
		f, err := baseFS.Open(blk2Name)
		if err != nil {
			t.Fatalf("Open(%s): %v", blk2Name, err)
		}
		sz, err := f.Size()
		_ = f.Close()
		if err != nil || sz != wantBlk2Size {
			t.Fatalf("after chunk 2 ENOSPC, %s size = %d (err=%v), want truncated %d", blk2Name, sz, err, wantBlk2Size)
		}

		// Old block LiveBytes must equal exact pages of the uncommitted runs.
		bm, ok := st.BlockMetaCopy(oldBlockID)
		if !ok {
			t.Fatalf("missing old block %d", oldBlockID)
		}
		wantLive := uint32(uncommitted) * cold.PageSize
		if bm.LiveBytes != wantLive {
			t.Fatalf("old block LiveBytes = %d, want %d (%d uncommitted runs)", bm.LiveBytes, wantLive, uncommitted)
		}

		// Retrying the uncommitted tail after ENOSPC clears must succeed and zero LiveBytes.
		locs2, err := st.AppendDeltasBatch(deltas[committed:])
		if err != nil {
			t.Fatalf("retry AppendDeltasBatch: %v", err)
		}
		for i, loc := range locs2 {
			if loc == 0 {
				t.Fatalf("retry locs2[%d] is zero", i)
			}
		}
		bm, _ = st.BlockMetaCopy(oldBlockID)
		if bm.LiveBytes != 0 {
			t.Fatalf("old block LiveBytes after retry = %d, want 0", bm.LiveBytes)
		}
	})

	t.Run("FdatasyncHaltPreservesOldLiveBytes", func(t *testing.T) {
		st, fs, _, rng := newTestEnv(t, 9107)

		const count = 20
		baseRuns := make([]*cold.ColdRunData, count)
		for i := 0; i < count; i++ {
			baseRuns[i] = makeRunData(rng, uint64(8000+i), 1, 180, 0, 0, 128, []int{128})
		}
		baseLocs, err := st.WriteRunsBatch(baseRuns)
		if err != nil {
			t.Fatalf("WriteRunsBatch(base): %v", err)
		}
		if err := st.SealActiveBlock(); err != nil {
			t.Fatalf("SealActiveBlock: %v", err)
		}
		oldBlockID, _, _, _, _ := cold.DecodeColdLoc(baseLocs[0])
		if _, err := st.WriteRun(makeRunData(rng, 8999, 1, 64, 0, 0, 64, []int{32})); err != nil {
			t.Fatalf("WriteRun(warm): %v", err)
		}

		deltas := make([]cold.ColdDeltaWrite, count)
		for i := 0; i < count; i++ {
			deltas[i] = cold.ColdDeltaWrite{
				OldLoc:      baseLocs[i],
				NewGen:      2,
				UpdatedMeta: rng.Bytes(180),
				NewSteps:    []cold.ColdStep{{ID: "d", Data: rng.Bytes(64), StackIndex: 1}},
			}
		}

		fs.InjectSyncError(sim.ErrInjectedIO, 1)

		locs, err := st.AppendDeltasBatch(deltas)
		if !errors.Is(err, cold.ErrColdHalted) {
			t.Fatalf("AppendDeltasBatch err = %v, want ErrColdHalted", err)
		}
		for i, loc := range locs {
			if loc != 0 {
				t.Fatalf("locs[%d] = %d after failed Fdatasync, want 0", i, loc)
			}
		}
		bm, _ := st.BlockMetaCopy(oldBlockID)
		if want := uint32(count) * cold.PageSize; bm.LiveBytes != want {
			t.Fatalf("old block LiveBytes = %d after failed Fdatasync, want %d", bm.LiveBytes, want)
		}
	})
}

// TestWriteBatchDeltaCrashPowerLossRecovery exercises torn uncommitted
// coalesced delta batches under PowerLossReorderSubset across 16 seeds,
// verifying Recover never fails and every run recovers cleanly at either gen=1
// or gen=2 with intact data.
func TestWriteBatchDeltaCrashPowerLossRecovery(t *testing.T) {
	for seed := uint64(9200); seed < 9216; seed++ {
		st, fs, clk, rng := newTestEnv(t, seed)

		const count = 64
		baseRuns := make([]*cold.ColdRunData, count)
		for i := 0; i < count; i++ {
			baseRuns[i] = makeRunData(rng, uint64(9000+i), 1, 180, 32, 0, 128, []int{128})
		}
		baseLocs, err := st.WriteRunsBatch(baseRuns)
		if err != nil {
			t.Fatalf("seed %d WriteRunsBatch: %v", seed, err)
		}
		if err := st.SealActiveBlock(); err != nil {
			t.Fatalf("seed %d SealActiveBlock: %v", seed, err)
		}
		// Ensure Block 2 header is durable before the uncommitted delta batch.
		warm := makeRunData(rng, 9999, 1, 64, 0, 0, 64, []int{32})
		if _, err := st.WriteRun(warm); err != nil {
			t.Fatalf("seed %d WriteRun(warm): %v", seed, err)
		}

		deltas := make([]cold.ColdDeltaWrite, count)
		gen2Runs := make([]*cold.ColdRunData, count)
		for i := 0; i < count; i++ {
			meta2 := rng.Bytes(200)
			step2 := cold.ColdStep{ID: fmt.Sprintf("d-%03d", i), Data: rng.Bytes(128), StackIndex: 1}
			deltas[i] = cold.ColdDeltaWrite{
				OldLoc:      baseLocs[i],
				NewGen:      2,
				UpdatedMeta: meta2,
				NewSteps:    []cold.ColdStep{step2},
			}
			gen2Runs[i] = &cold.ColdRunData{
				RunID:       baseRuns[i].RunID,
				Generation:  2,
				MetaBytes:   meta2,
				DeferBytes:  baseRuns[i].DeferBytes,
				StepInBytes: baseRuns[i].StepInBytes,
				EventsBytes: baseRuns[i].EventsBytes,
				StackIDs:    append(append([]string(nil), baseRuns[i].StackIDs...), step2.ID),
				Steps:       append(append([]cold.ColdStep(nil), baseRuns[i].Steps...), step2),
			}
		}

		// Fail Fdatasync on the coalesced delta batch so the dirty Pwrite sits
		// uncommitted in the page cache when power loss hits; also tear an
		// interior page of the uncommitted batch on even seeds to exercise
		// batch-reserved torn-batch recovery.
		fs.InjectSyncError(sim.ErrInjectedIO, 1)
		_, err = st.AppendDeltasBatch(deltas)
		if !errors.Is(err, cold.ErrColdHalted) {
			t.Fatalf("seed %d AppendDeltasBatch err = %v, want ErrColdHalted", seed, err)
		}
		if seed%2 == 0 {
			rawFile, oErr := fs.Open("seg-000002.dat")
			if oErr != nil {
				t.Fatalf("seed %d open seg-000002.dat: %v", seed, oErr)
			}
			torn := make([]byte, cold.PageSize)
			for i := 0; i < 64; i++ {
				torn[i] = 0xAA
			}
			// Page 0 = header, Page 1 = warm run, Page 2 = delta 0, Page 10 = interior delta.
			if _, wErr := rawFile.Pwrite(torn, 10*cold.PageSize); wErr != nil {
				t.Fatalf("seed %d tear page: %v", seed, wErr)
			}
			_ = rawFile.Close()
		}
		_ = st.Close()

		fs.Crash(sim.PowerLossReorderSubset)

		st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true))
		if err != nil {
			t.Fatalf("seed %d reopen: %v", seed, err)
		}
		rec, err := st2.Recover()
		if err != nil {
			_ = st2.Close()
			t.Fatalf("seed %d Recover after torn batched delta: %v", seed, err)
		}
		for i := 0; i < count; i++ {
			rr, ok := rec.LiveRuns[baseRuns[i].RunID]
			if !ok {
				_ = st2.Close()
				t.Fatalf("seed %d missing run %d after crash", seed, i)
			}
			got, err := st2.ReadRun(rr.Loc)
			if err != nil {
				_ = st2.Close()
				t.Fatalf("seed %d ReadRun(%d, gen=%d): %v", seed, i, rr.Generation, err)
			}
			switch rr.Generation {
			case 1:
				assertRunDataEqual(t, got, baseRuns[i])
			case 2:
				assertRunDataEqual(t, got, gen2Runs[i])
			default:
				_ = st2.Close()
				t.Fatalf("seed %d run %d unexpected gen=%d", seed, i, rr.Generation)
			}
		}
		if err := st2.Close(); err != nil {
			t.Fatalf("seed %d Close(st2): %v", seed, err)
		}
	}
}

// TestWriteBatchDuplicateOldLocSkippedWithoutDoubleDecrement verifies that if a
// direct WriteBatch / AppendDeltasBatch caller passes two deltas referencing
// the same OldLoc, the second delta is skipped with ErrInvalidColdLoc and the
// superseded block's LiveBytes is decremented only once (so defrag still treats
// the remaining live run as non-empty and never underflows LiveBytes).
func TestWriteBatchDuplicateOldLocSkippedWithoutDoubleDecrement(t *testing.T) {
	st, _, _, rng := newTestEnv(t, 9109)

	r0 := makeRunData(rng, 1001, 1, 200, 64, 32, 128, []int{128})
	r1 := makeRunData(rng, 1002, 1, 200, 64, 32, 128, []int{128})
	loc0, err := st.WriteRun(r0)
	if err != nil {
		t.Fatalf("WriteRun(r0): %v", err)
	}
	loc1, err := st.WriteRun(r1)
	if err != nil {
		t.Fatalf("WriteRun(r1): %v", err)
	}
	bid, _, pcnt0, _, _ := cold.DecodeColdLoc(loc0)
	_, _, pcnt1, _, _ := cold.DecodeColdLoc(loc1)
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock: %v", err)
	}

	locs, err := st.AppendDeltasBatch([]cold.ColdDeltaWrite{
		{
			OldLoc:      loc0,
			NewGen:      2,
			UpdatedMeta: []byte("meta-dup-1"),
			NewSteps:    []cold.ColdStep{{ID: "s2", Data: []byte("d1"), StackIndex: 1}},
		},
		{
			OldLoc:      loc0, // duplicate OldLoc
			NewGen:      3,
			UpdatedMeta: []byte("meta-dup-2"),
			NewSteps:    []cold.ColdStep{{ID: "s3", Data: []byte("d2"), StackIndex: 1}},
		},
	})
	if !errors.Is(err, cold.ErrInvalidColdLoc) {
		t.Fatalf("AppendDeltasBatch(dup) err = %v, want ErrInvalidColdLoc", err)
	}
	if locs[0].IsZero() {
		t.Fatal("expected first delta to succeed")
	}
	if !locs[1].IsZero() {
		t.Fatalf("expected duplicate delta locs[1] == 0, got %v", locs[1])
	}

	bm, ok := st.BlockMetaCopy(bid)
	if !ok {
		t.Fatalf("missing BlockMeta(%d)", bid)
	}
	wantLive := uint32(pcnt1) * cold.PageSize
	if bm.LiveBytes != wantLive {
		t.Fatalf("block %d LiveBytes = %d, want %d (r0=%d pages, r1=%d pages)",
			bid, bm.LiveBytes, wantLive, pcnt0, pcnt1)
	}
}
