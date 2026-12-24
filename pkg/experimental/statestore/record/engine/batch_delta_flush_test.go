package engine

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
)

// TestFlushAgedRunsManyDeltasBatchedFdatasync verifies that flushing hundreds
// of woken TierColdWithHotDelta runs coalesces normal-run deltas into ~1 MiB
// batches (~1 Fdatasync per 1 MiB) instead of issuing 1 Fdatasync per run, and
// that all merged base + delta data survives crash recovery.
func TestFlushAgedRunsManyDeltasBatchedFdatasync(t *testing.T) {
	const deltaCount = 500
	h := newCrashEnv(t, 7201, WithFlushAge(time.Minute))
	h.open()
	defer func() { _ = h.eng.Close() }()

	ids := make([]ulid.ULID, deltaCount)
	for i := range ids {
		ids[i] = h.newID()
		h.create(ids[i], "", []byte(fmt.Sprintf(`"base-%d"`, i)))
	}
	h.clock.Advance(2 * time.Minute)
	if n, err := h.eng.FlushAgedRuns(); err != nil || n != deltaCount {
		t.Fatalf("initial FlushAgedRuns = (%d, %v), want (%d, nil)", n, err, deltaCount)
	}
	if err := h.eng.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock: %v", err)
	}

	// Wake every run into TierColdWithHotDelta by appending a second step.
	for i, id := range ids {
		if _, err := engAppendItem(h.ctx, h.eng, id, "s2", []byte(fmt.Sprintf(`"delta-%d"`, i)), 0); err != nil {
			t.Fatalf("AppendItem(%d): %v", i, err)
		}
	}
	if err := h.eng.FlushPendingReplicatedContext(h.ctx); err != nil {
		t.Fatalf("FlushPendingReplicatedContext: %v", err)
	}
	for i, id := range ids {
		if ent, ok := h.eng.IndexLookup(id); !ok || ent.TierState() != TierColdWithHotDelta {
			t.Fatalf("run %d tier = %d (ok=%v), want TierColdWithHotDelta", i, ent.TierState(), ok)
		}
	}
	h.clock.Advance(2 * time.Minute)

	before := h.coldFS.Stats().FdatasyncCount
	flushed, err := h.eng.FlushAgedRuns()
	if err != nil {
		t.Fatalf("FlushAgedRuns(deltas): %v", err)
	}
	syncs := h.coldFS.Stats().FdatasyncCount - before
	if flushed != deltaCount {
		t.Fatalf("FlushAgedRuns flushed %d runs, want %d", flushed, deltaCount)
	}
	// 500 x 1-page (~2 MiB) should take ~2 coalesced chunks + block init/seal
	// (~3-6 Fdatasyncs), NOT 500 Fdatasyncs.
	if syncs > 12 {
		t.Fatalf("FlushAgedRuns(%d deltas) issued %d cold Fdatasyncs, want <= 12 coalesced", deltaCount, syncs)
	}
	t.Logf("FlushAgedRuns(%d deltas) cold Fdatasyncs = %d", deltaCount, syncs)

	for i, id := range ids {
		if ent, ok := h.eng.IndexLookup(id); !ok || ent.TierState() != TierCold {
			t.Fatalf("run %d tier = %d (ok=%v), want TierCold", i, ent.TierState(), ok)
		}
		sec, err := engLoadAll(h.ctx, h.eng, id)
		if err != nil {
			t.Fatalf("LoadSections(%d): %v", i, err)
		}
		if want := []byte(fmt.Sprintf(`"base-%d"`, i)); !bytes.Equal(sec.Items["s1"], want) {
			t.Fatalf("run %d s1 = %q, want %q", i, sec.Items["s1"], want)
		}
		if want := []byte(fmt.Sprintf(`"delta-%d"`, i)); !bytes.Equal(sec.Items["s2"], want) {
			t.Fatalf("run %d s2 = %q, want %q", i, sec.Items["s2"], want)
		}
	}

	// Verify crash + reopen preserves every merged run.
	h.crashAndReopen()
	for i, id := range ids {
		sec, err := engLoadAll(h.ctx, h.eng, id)
		if err != nil {
			t.Fatalf("LoadSections after crash (%d): %v", i, err)
		}
		if want := []byte(fmt.Sprintf(`"base-%d"`, i)); !bytes.Equal(sec.Items["s1"], want) {
			t.Fatalf("post-crash run %d s1 = %q, want %q", i, sec.Items["s1"], want)
		}
		if want := []byte(fmt.Sprintf(`"delta-%d"`, i)); !bytes.Equal(sec.Items["s2"], want) {
			t.Fatalf("post-crash run %d s2 = %q, want %q", i, sec.Items["s2"], want)
		}
	}
}

// TestFlushForWALBudgetPreservesTrueLSNOrderMixedHotAndDelta verifies that
// FlushForWALBudget flushes interleaved TierColdWithHotDelta and TierHot runs
// in true ascending FirstUnflushedLSN order without deferring delta runs behind
// newer TierHot runs, and coalesces them into batched cold Fdatasyncs.
func TestFlushForWALBudgetPreservesTrueLSNOrderMixedHotAndDelta(t *testing.T) {
	// Small WAL budget so even a single active segment exceeds budget.
	h := newCrashEnv(t, 7202, WithWALCheckpointBudget(4096))
	h.open()
	defer func() { _ = h.eng.Close() }()

	const pairs = 16 // 32 total interleaved runs: D0, H0, D1, H1, ..., D15, H15
	deltaIDs := make([]ulid.ULID, pairs)
	hotIDs := make([]ulid.ULID, pairs)

	// Step 1: Create all delta base runs and flush them to TierCold.
	for i := 0; i < pairs; i++ {
		deltaIDs[i] = h.newID()
		h.create(deltaIDs[i], "", []byte(fmt.Sprintf(`"d-base-%d"`, i)))
	}
	if _, err := h.eng.flushRunsBatch(deltaIDs, false, 0, 0); err != nil {
		t.Fatalf("initial flushRunsBatch: %v", err)
	}
	if err := h.eng.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock: %v", err)
	}

	// Step 2: Interleave delta wakes and hot creates in strict ascending WAL LSN order:
	// ordered[0]=D0 (lowest FirstUnflushedLSN), ordered[1]=H0, ordered[2]=D1, ordered[3]=H1, ...
	ordered := make([]ulid.ULID, 0, pairs*2)
	for i := 0; i < pairs; i++ {
		if _, err := engAppendItem(h.ctx, h.eng, deltaIDs[i], "s2", []byte(fmt.Sprintf(`"d-wake-%d"`, i)), 0); err != nil {
			t.Fatalf("wake delta %d: %v", i, err)
		}
		if err := h.eng.FlushPendingReplicatedContext(h.ctx); err != nil {
			t.Fatalf("FlushPendingReplicatedContext(delta %d): %v", i, err)
		}
		if ent, _ := h.eng.IndexLookup(deltaIDs[i]); ent.TierState() != TierColdWithHotDelta {
			t.Fatalf("delta %d tier = %d, want TierColdWithHotDelta", i, ent.TierState())
		}
		ordered = append(ordered, deltaIDs[i])

		hotIDs[i] = h.newID()
		h.create(hotIDs[i], "", []byte(fmt.Sprintf(`"h-new-%d"`, i)))
		if err := h.eng.FlushPendingReplicatedContext(h.ctx); err != nil {
			t.Fatalf("FlushPendingReplicatedContext(hot %d): %v", i, err)
		}
		if ent, _ := h.eng.IndexLookup(hotIDs[i]); ent.TierState() != TierHot {
			t.Fatalf("hot %d tier = %d, want TierHot", i, ent.TierState())
		}
		ordered = append(ordered, hotIDs[i])
	}

	// Seal WAL segment so FlushForWALBudget sees cutoffLSN > 0 covering all 32 runs.
	if err := h.eng.rt.WAL().SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment: %v", err)
	}

	beforeSyncs := h.coldFS.Stats().FdatasyncCount
	flushed, err := h.eng.FlushForWALBudget()
	if err != nil {
		t.Fatalf("FlushForWALBudget: %v", err)
	}
	syncs := h.coldFS.Stats().FdatasyncCount - beforeSyncs
	if flushed != len(ordered) {
		t.Fatalf("FlushForWALBudget flushed %d runs, want %d", flushed, len(ordered))
	}
	// All 32 mixed hot + delta runs fit in < 1 MiB -> 1 block init + 1 coalesced batch Fdatasync.
	if syncs > 4 {
		t.Fatalf("FlushForWALBudget(32 mixed) issued %d cold Fdatasyncs, want <= 4", syncs)
	}

	// Verify on-disk ColdLoc (BlockID, PageOff) strictly increases in exact
	// ascending FirstUnflushedLSN order across interleaved delta and hot runs!
	var prevBlockID uint32
	var prevPageOff uint16
	for i, id := range ordered {
		ent, ok := h.eng.IndexLookup(id)
		if !ok || ent.TierState() != TierCold {
			t.Fatalf("ordered[%d] tier = %d (ok=%v), want TierCold", i, ent.TierState(), ok)
		}
		loc := cold.ColdLoc(ent.ColdLoc())
		bid, poff, _, _, _ := cold.DecodeColdLoc(loc)
		if i > 0 {
			if bid < prevBlockID || (bid == prevBlockID && poff <= prevPageOff) {
				t.Fatalf("LSN flush order violated at ordered[%d]: (block=%d, page=%d) not strictly after prev (block=%d, page=%d)",
					i, bid, poff, prevBlockID, prevPageOff)
			}
		}
		prevBlockID = bid
		prevPageOff = poff
	}
}

// TestFlushBatchDeltaMixedNormalPromotionAndManifest exercises a single
// FlushAgedRuns pass containing small TierHot runs, small TierColdWithHotDelta
// runs, a NormalRun delta promoting to Manifest mid-batch, a Manifest delta,
// and a new large Manifest run.
func TestFlushBatchDeltaMixedNormalPromotionAndManifest(t *testing.T) {
	h := newCrashEnv(t, 7203, WithFlushAge(time.Minute))
	h.open()
	defer func() { _ = h.eng.Close() }()

	bigStep := bytes.Repeat([]byte("A"), 300<<10)
	bigStepJSON := append(append([]byte(`"`), bigStep...), '"')

	// Create base runs that will be woken into TierColdWithHotDelta:
	// - dNormal1, dNormal2: stay NormalRun
	// - dPromote: starts NormalRun, promotes to Manifest via bigStepJSON
	// - dManifest: starts Manifest, gets compact delta step
	dNormal1 := h.newID()
	dPromote := h.newID()
	dManifest := h.newID()
	dNormal2 := h.newID()
	h.create(dNormal1, "", []byte(`"n1-base"`))
	h.create(dPromote, "", []byte(`"prom-base"`))
	h.create(dManifest, "", bigStepJSON)
	h.create(dNormal2, "", []byte(`"n2-base"`))

	for _, id := range []ulid.ULID{dNormal1, dPromote, dManifest, dNormal2} {
		if err := h.eng.FlushRun(id); err != nil {
			t.Fatalf("FlushRun(base %s): %v", id, err)
		}
	}
	if err := h.eng.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock: %v", err)
	}

	// Verify dManifest is Manifest and dPromote is NormalRun before delta.
	if ent, _ := h.eng.IndexLookup(dPromote); cold.ColdLoc(ent.ColdLoc()).IsManifest() {
		t.Fatalf("dPromote should start as NormalRun")
	}
	if ent, _ := h.eng.IndexLookup(dManifest); !cold.ColdLoc(ent.ColdLoc()).IsManifest() {
		t.Fatalf("dManifest should start as Manifest")
	}

	// Wake the 4 delta runs and create 2 new TierHot runs (1 small, 1 large Manifest).
	if _, err := engAppendItem(h.ctx, h.eng, dNormal1, "s2", []byte(`"n1-delta"`), 0); err != nil {
		t.Fatalf("append dNormal1: %v", err)
	}
	if _, err := engAppendItem(h.ctx, h.eng, dPromote, "s2", bigStepJSON, 0); err != nil {
		t.Fatalf("append dPromote: %v", err)
	}
	if _, err := engAppendItem(h.ctx, h.eng, dManifest, "s2", []byte(`"man-delta"`), 0); err != nil {
		t.Fatalf("append dManifest: %v", err)
	}
	if _, err := engAppendItem(h.ctx, h.eng, dNormal2, "s2", []byte(`"n2-delta"`), 0); err != nil {
		t.Fatalf("append dNormal2: %v", err)
	}
	hSmall := h.newID()
	hLarge := h.newID()
	h.create(hSmall, "", []byte(`"hot-small"`))
	h.create(hLarge, "", bigStepJSON)

	h.clock.Advance(2 * time.Minute)
	flushed, err := h.eng.FlushAgedRuns()
	if err != nil {
		t.Fatalf("FlushAgedRuns: %v", err)
	}
	if flushed != 6 {
		t.Fatalf("FlushAgedRuns flushed %d, want 6", flushed)
	}

	// Verify post-flush layouts.
	if ent, _ := h.eng.IndexLookup(dNormal1); ent.TierState() != TierCold || cold.ColdLoc(ent.ColdLoc()).IsManifest() {
		t.Fatalf("dNormal1 should be TierCold NormalRun")
	}
	if ent, _ := h.eng.IndexLookup(dPromote); ent.TierState() != TierCold || !cold.ColdLoc(ent.ColdLoc()).IsManifest() {
		t.Fatalf("dPromote should have promoted to TierCold Manifest")
	}
	if ent, _ := h.eng.IndexLookup(dManifest); ent.TierState() != TierCold || !cold.ColdLoc(ent.ColdLoc()).IsManifest() {
		t.Fatalf("dManifest should remain TierCold Manifest")
	}
	if ent, _ := h.eng.IndexLookup(hLarge); ent.TierState() != TierCold || !cold.ColdLoc(ent.ColdLoc()).IsManifest() {
		t.Fatalf("hLarge should be TierCold Manifest")
	}

	verifyAll := func(label string) {
		t.Helper()
		checks := []struct {
			id ulid.ULID
			s1 []byte
			s2 []byte
		}{
			{dNormal1, []byte(`"n1-base"`), []byte(`"n1-delta"`)},
			{dPromote, []byte(`"prom-base"`), bigStepJSON},
			{dManifest, bigStepJSON, []byte(`"man-delta"`)},
			{dNormal2, []byte(`"n2-base"`), []byte(`"n2-delta"`)},
			{hSmall, []byte(`"hot-small"`), nil},
			{hLarge, bigStepJSON, nil},
		}
		for _, c := range checks {
			sec, err := engLoadAll(h.ctx, h.eng, c.id)
			if err != nil {
				t.Fatalf("%s LoadSections(%s): %v", label, c.id, err)
			}
			if !bytes.Equal(sec.Items["s1"], c.s1) {
				t.Fatalf("%s run %s s1 mismatch (len %d vs %d)", label, c.id, len(sec.Items["s1"]), len(c.s1))
			}
			if c.s2 != nil && !bytes.Equal(sec.Items["s2"], c.s2) {
				t.Fatalf("%s run %s s2 mismatch (len %d vs %d)", label, c.id, len(sec.Items["s2"]), len(c.s2))
			}
		}
	}

	verifyAll("before-crash")
	h.crashAndReopen()
	verifyAll("after-crash")
}

// TestFlushBatchDeltaConcurrentMutationsAndDefragRace runs concurrent batched
// delta flushes, run mutations (waking TierCold -> TierColdWithHotDelta), and
// SealActiveColdBlock + DefragStep under -race and -tags lockrank to verify
// zero pin leaks, zero deadlocks/lock-order violations, and exact data integrity.
func TestFlushBatchDeltaConcurrentMutationsAndDefragRace(t *testing.T) {
	h := newCrashEnv(t, 7204, WithFlushAge(time.Second))
	h.open()
	defer func() { _ = h.eng.Close() }()

	const numRuns = 48
	ids := make([]ulid.ULID, numRuns)
	for i := 0; i < numRuns; i++ {
		ids[i] = h.newID()
		h.create(ids[i], "", []byte(fmt.Sprintf(`"init-%d"`, i)))
	}
	// Flush half to cold initially so we start with a mix of TierHot and TierCold.
	if _, err := h.eng.flushRunsBatch(ids[:numRuns/2], false, 0, 0); err != nil {
		t.Fatalf("initial flush: %v", err)
	}
	if err := h.eng.SealActiveColdBlock(); err != nil {
		t.Fatalf("initial seal: %v", err)
	}

	// Track expected appended steps per run.
	expectedSteps := make([]int, numRuns)
	for i := range expectedSteps {
		expectedSteps[i] = 1 // s1 from h.create
	}

	var stop atomic.Bool
	var totalFlushed atomic.Int64
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	reportErr := func(err error) {
		select {
		case errCh <- err:
		default:
		}
	}

	// Mutator goroutine: wakes TierCold runs into TierColdWithHotDelta and
	// appends steps across all runs, advancing clock between rounds so
	// FlushAgedRuns actively flushes woken delta runs concurrently.
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer stop.Store(true)
		for round := 0; round < 6; round++ {
			for i, id := range ids {
				stepID := fmt.Sprintf("r%d-s%d", round, i)
				payload := []byte(fmt.Sprintf(`"val-%d-%d"`, round, i))
				if _, err := engAppendItem(h.ctx, h.eng, id, stepID, payload, 0); err != nil {
					reportErr(fmt.Errorf("AppendItem(round=%d, run=%d): %w", round, i, err))
					return
				}
				expectedSteps[i]++
			}
			h.clock.Advance(2 * time.Second)
		}
	}()

	// Flusher goroutine: repeatedly runs batched FlushAgedRuns.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			n, err := h.eng.FlushAgedRuns()
			if err != nil && !errors.Is(err, ErrEngineClosed) {
				reportErr(fmt.Errorf("FlushAgedRuns: %w", err))
				return
			}
			totalFlushed.Add(int64(n))
		}
	}()

	// Defrag goroutine: repeatedly seals and defrags blocks concurrently with
	// batched delta PinRunBlocks/UnpinBlocks.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			if err := h.eng.SealActiveColdBlock(); err != nil && !errors.Is(err, ErrEngineClosed) {
				reportErr(fmt.Errorf("SealActiveColdBlock: %w", err))
				return
			}
			_, err := h.eng.DefragStep()
			if err != nil && !errors.Is(err, cold.ErrNoEligibleBlock) && !errors.Is(err, cold.ErrDefragAborted) && !errors.Is(err, ErrEngineClosed) {
				reportErr(fmt.Errorf("DefragStep: %w", err))
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if totalFlushed.Load() == 0 {
		t.Fatal("expected concurrent FlushAgedRuns to flush > 0 woken delta runs")
	}

	// Final flush & seal, then verify every run has every expected step and no
	// blocks have leaked pins (all sparse sealed blocks can be defragged).
	if _, err := h.eng.FlushAgedRuns(); err != nil {
		t.Fatalf("final FlushAgedRuns: %v", err)
	}
	if err := h.eng.SealActiveColdBlock(); err != nil {
		t.Fatalf("final SealActiveColdBlock: %v", err)
	}

	// Drain eligible defrags; leaked PinnedCount would prevent recycling sparse blocks.
	for i := 0; i < 64; i++ {
		_, err := h.eng.DefragStep()
		if errors.Is(err, cold.ErrNoEligibleBlock) {
			break
		}
		if err != nil {
			t.Fatalf("final DefragStep(%d): %v", i, err)
		}
	}

	for i, id := range ids {
		sec, err := engLoadAll(h.ctx, h.eng, id)
		if err != nil {
			t.Fatalf("LoadSections(%d): %v", i, err)
		}
		if len(sec.Items) != expectedSteps[i] {
			t.Fatalf("run %d step count = %d, want %d", i, len(sec.Items), expectedSteps[i])
		}
	}
}

// TestFlushForPressureWithWokenDeltasAndOOMAccounting verifies:
//  1. FlushForPressure batches woken TierColdWithHotDelta runs and respects
//     stopFn once slab DRAM drops below highWaterMark.
//  2. Flushing a non-dirty TierColdWithHotDelta run (FirstUnflushedLSN == 0)
//     does NOT count as dirtyFlushed and does NOT reset applyOOMStreak, while
//     a dirty delta run (FirstUnflushedLSN > 0) DOES count as dirtyFlushed and
//     resets applyOOMStreak.
func TestFlushForPressureWithWokenDeltasAndOOMAccounting(t *testing.T) {
	t.Run("BatchedPressureAndStopFn", func(t *testing.T) {
		h := newCrashEnv(t, 7205,
			WithArenaBytes(16<<20),
			WithHighWaterMark(0.30),
		)
		h.open()
		defer func() { _ = h.eng.Close() }()

		const numRuns = 200
		ids := make([]ulid.ULID, numRuns)
		payload := bytes.Repeat([]byte("x"), 30<<10)
		payloadJSON := append(append([]byte(`"`), payload...), '"')
		for i := 0; i < numRuns; i++ {
			ids[i] = h.newID()
			h.create(ids[i], "", []byte(`"base"`))
		}
		if _, err := h.eng.flushRunsBatch(ids, false, 0, 0); err != nil {
			t.Fatalf("initial flush: %v", err)
		}
		if err := h.eng.SealActiveColdBlock(); err != nil {
			t.Fatalf("SealActiveColdBlock: %v", err)
		}

		// Wake runs with 30 KiB delta steps until DRAM exceeds 45% of 16 MiB (~7.2 MiB).
		woken := 0
		for i, id := range ids {
			h.clock.Advance(time.Second)
			if _, err := engAppendItem(h.ctx, h.eng, id, "s2", payloadJSON, 0); err != nil {
				t.Fatalf("wake %d: %v", i, err)
			}
			woken++
			if h.eng.alloc.AllocatedBytes() > int64(float64(h.eng.alloc.MaxActiveBytes())*0.45) {
				break
			}
		}
		if woken < 40 {
			t.Fatalf("expected >= 40 woken delta runs to push DRAM above 45%%, got %d", woken)
		}

		beforeSyncs := h.coldFS.Stats().FdatasyncCount
		flushed, err := h.eng.FlushForPressure()
		if err != nil {
			t.Fatalf("FlushForPressure: %v", err)
		}
		syncs := h.coldFS.Stats().FdatasyncCount - beforeSyncs
		if flushed == 0 {
			t.Fatalf("FlushForPressure flushed 0 runs under >45%% DRAM pressure")
		}
		if flushed >= woken {
			t.Fatalf("FlushForPressure flushed all %d/%d woken runs; expected stopFn to stop early below highWaterMark", flushed, woken)
		}
		if syncs > 10 {
			t.Fatalf("FlushForPressure(%d flushed deltas) issued %d cold Fdatasyncs, want <= 10 coalesced", flushed, syncs)
		}
		threshold := int64(float64(h.eng.alloc.MaxActiveBytes()) * 0.30)
		if got := h.eng.alloc.AllocatedBytes(); got > threshold {
			t.Fatalf("AllocatedBytes after FlushForPressure = %d, want <= %d", got, threshold)
		}
	})

	t.Run("NonDirtyDeltaOOMAccounting", func(t *testing.T) {
		h := newCrashEnv(t, 7206)
		h.open()
		defer func() { _ = h.eng.Close() }()

		cleanDelta := h.newID()
		dirtyDelta := h.newID()
		h.create(cleanDelta, "", []byte(`"c1"`))
		h.create(dirtyDelta, "", []byte(`"d1"`))
		if err := h.eng.FlushPendingReplicatedContext(h.ctx); err != nil {
			t.Fatalf("FlushPendingReplicatedContext(init): %v", err)
		}
		if _, err := h.eng.flushRunsBatch([]ulid.ULID{cleanDelta, dirtyDelta}, false, 0, 0); err != nil {
			t.Fatalf("initial flush: %v", err)
		}

		// Materialize cleanDelta into TierColdWithHotDelta WITHOUT any dirty
		// WAL mutation (simulating lockForMutation before an OOM failure).
		hint := uint32(h.eng.index.SprigFor(cleanDelta))
		sp, _, _, _, _, _, found, err := h.eng.lockForMutation(h.ctx, nil, cleanDelta, hint)
		if err != nil || !found {
			t.Fatalf("lockForMutation(cleanDelta): found=%v err=%v", found, err)
		}
		sp.mu.Unlock()
		if ent, _ := h.eng.IndexLookup(cleanDelta); ent.TierState() != TierColdWithHotDelta {
			t.Fatalf("cleanDelta tier = %d, want TierColdWithHotDelta", ent.TierState())
		}

		// Simulate an active OOM streak before flushing the non-dirty delta.
		h.eng.applyOOMCount.Store(3)
		flushed, dirtyFlushed, err := h.eng.flushRunsBatchWithStop([]ulid.ULID{cleanDelta}, false, 0, false, nil, &h.eng.flushBytes.other)
		if err != nil {
			t.Fatalf("flushRunsBatchWithStop(cleanDelta): %v", err)
		}
		if flushed != 1 || dirtyFlushed != 0 {
			t.Fatalf("cleanDelta flush = (flushed=%d, dirtyFlushed=%d), want (1, 0)", flushed, dirtyFlushed)
		}
		if streak := h.eng.applyOOMCount.Load(); streak != 3 {
			t.Fatalf("applyOOMCount after non-dirty delta flush = %d, want 3 (must not reset)", streak)
		}

		// Now mutate dirtyDelta (FirstUnflushedLSN > 0) and verify dirtyFlushed == 1
		// and applyOOMCount resets to 0.
		if _, err := engAppendItem(h.ctx, h.eng, dirtyDelta, "s2", []byte(`"d2"`), 0); err != nil {
			t.Fatalf("AppendItem(dirtyDelta): %v", err)
		}
		if err := h.eng.FlushPendingReplicatedContext(h.ctx); err != nil {
			t.Fatalf("FlushPendingReplicatedContext(dirtyDelta): %v", err)
		}
		flushed, dirtyFlushed, err = h.eng.flushRunsBatchWithStop([]ulid.ULID{dirtyDelta}, false, 0, false, nil, &h.eng.flushBytes.other)
		if err != nil {
			t.Fatalf("flushRunsBatchWithStop(dirtyDelta): %v", err)
		}
		if flushed != 1 || dirtyFlushed != 1 {
			t.Fatalf("dirtyDelta flush = (flushed=%d, dirtyFlushed=%d), want (1, 1)", flushed, dirtyFlushed)
		}
		if streak := h.eng.applyOOMCount.Load(); streak != 0 {
			t.Fatalf("applyOOMCount after dirty delta flush = %d, want 0 (must reset)", streak)
		}
	})
}

// failNthBlockPwriteFS fails the Nth Pwrite (1-indexed) on targetFile with err.
type failNthBlockPwriteFS struct {
	sys.FileStore
	mu         sync.Mutex
	targetFile string
	failAt     int
	seen       int
	failErr    error
}

func (f *failNthBlockPwriteFS) Open(name string) (sys.File, error) {
	inner, err := f.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &failNthBlockPwriteFile{File: inner, parent: f, name: name}, nil
}

type failNthBlockPwriteFile struct {
	sys.File
	parent *failNthBlockPwriteFS
	name   string
}

func (f *failNthBlockPwriteFile) Pwrite(p []byte, off int64) (int, error) {
	f.parent.mu.Lock()
	var err error
	if f.name == f.parent.targetFile && f.parent.failAt > 0 {
		f.parent.seen++
		if f.parent.seen == f.parent.failAt {
			err = f.parent.failErr
		}
	}
	f.parent.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return f.File.Pwrite(p, off)
}

// TestFlushBatchDeltaPartialFailureRevertsExactTierAndColdVer verifies that if
// a cold write fails partway through a multi-chunk flushRunsBatchWithStop call,
// runs in chunk 1 transition cleanly to TierCold while runs in the failing
// chunk 2 revert cleanly to their exact prevTier (TierHot or
// TierColdWithHotDelta), restore oldColdVer, release all block pins, and remain
// readable with intact data.
func TestFlushBatchDeltaPartialFailureRevertsExactTierAndColdVer(t *testing.T) {
	rng := sim.NewRand(7207)
	clk := sim.NewSimClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	pclk := newProcessClock(clk)
	baseColdFS := sim.NewSimFS(rng.Derive("cold"))
	baseColdFS.SetRequireAlignedIO(cold.PageSize)
	faultColdFS := &failNthBlockPwriteFS{FileStore: baseColdFS}

	eng, err := New(
		WithClock(pclk),
		WithArenaBytes(64<<20),
		WithMaxRuns(16<<10),
		WithKeyTTL(24*time.Hour),
		WithColdStore(faultColdFS, cold.WithSyncIO(true)),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	ctx := t.Context()
	acct := rng.NewUUID()
	fn := rng.NewUUID()
	createRun := func(id ulid.ULID, step []byte) {
		t.Helper()
		if _, err := eng.CreateRecord(ctx, testCreateReqFor(id, acct, fn, "", []byte(`{"name":"test"}`))); err != nil {
			t.Fatalf("CreateRecord: %v", err)
		}
		if _, err := engAppendItem(ctx, eng, id, "s1", step, 0); err != nil {
			t.Fatalf("AppendItem: %v", err)
		}
	}

	deltaID := rng.NewULID(uint64(clk.NowMS()))
	createRun(deltaID, []byte(`"d-base"`))
	if err := eng.FlushRun(deltaID); err != nil {
		t.Fatalf("FlushRun(deltaID): %v", err)
	}
	if err := eng.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock: %v", err)
	}
	if _, err := engAppendItem(ctx, eng, deltaID, "s2", []byte(`"d-delta"`), 0); err != nil {
		t.Fatalf("AppendItem(deltaID): %v", err)
	}

	// Chunk 1: 4 normal runs of ~230 KiB (~59 pages each -> 236 pages) + 5th
	// ~230 KiB run forces chunk 1 to flush before chunk 2 (5th + deltaID + hotID).
	chunk1IDs := make([]ulid.ULID, 5)
	bigNormal := append(append([]byte(`"`), bytes.Repeat([]byte("B"), 230<<10)...), '"')
	for i := range chunk1IDs {
		clk.Advance(time.Millisecond)
		chunk1IDs[i] = rng.NewULID(uint64(clk.NowMS()))
		createRun(chunk1IDs[i], bigNormal)
	}

	clk.Advance(time.Millisecond)
	hotID := rng.NewULID(uint64(clk.NowMS()))
	createRun(hotID, []byte(`"h-base"`))

	// Capture oldColdLoc and oldColdVer before the failing flush.
	hintD := uint32(eng.index.SprigFor(deltaID))
	spD, biD, _ := eng.index.tryLockSprig(deltaID)
	slotD, entD, _ := spD.findLocked(biD, deltaID)
	origLoc := eng.slotColdLocLocked(entD, hintD)
	origVer := eng.slotColdBlockVerLocked(spD, slotD, entD, hintD)
	spD.mu.Unlock()

	// Pre-open Block 2 so chunk 1 commits on Pwrite #1 and chunk 2 fails on Pwrite #2.
	clk.Advance(time.Millisecond)
	warmID := rng.NewULID(uint64(clk.NowMS()))
	createRun(warmID, []byte(`"warm"`))
	if err := eng.FlushRun(warmID); err != nil {
		t.Fatalf("FlushRun(warmID): %v", err)
	}
	warmEnt, _ := eng.IndexLookup(warmID)
	blk2Name := fmt.Sprintf("blk-%06d.dat", cold.ColdLoc(warmEnt.ColdLoc()).BlockID())

	faultColdFS.mu.Lock()
	faultColdFS.targetFile = blk2Name
	faultColdFS.failAt = 2
	faultColdFS.seen = 0
	faultColdFS.failErr = sim.ErrNoSpace
	faultColdFS.mu.Unlock()

	all := append(append([]ulid.ULID(nil), chunk1IDs...), deltaID, hotID)
	before := eng.ColdStats().BytesWritten
	flushed, dirtyFlushed, err := eng.flushRunsBatchWithStop(all, false, 0, false, nil, &eng.flushBytes.pressure)
	if !errors.Is(err, sim.ErrNoSpace) {
		t.Fatalf("expected ErrNoSpace on chunk 2, got %v", err)
	}
	if flushed != 4 || dirtyFlushed != 4 {
		t.Fatalf("expected chunk 1 (4 runs) committed before chunk 2 failed, got (flushed=%d, dirtyFlushed=%d)", flushed, dirtyFlushed)
	}
	if got, want := eng.ColdFlushBytes().Pressure, uint64(eng.ColdStats().BytesWritten-before); got == 0 || got != want {
		t.Fatalf("partial batch pressure bytes = %d, want %d", got, want)
	}

	// Verify chunk 1 runs transitioned to TierCold.
	for i := 0; i < 4; i++ {
		if ent, ok := eng.IndexLookup(chunk1IDs[i]); !ok || ent.TierState() != TierCold {
			t.Fatalf("chunk1IDs[%d] tier = %d (ok=%v), want TierCold", i, ent.TierState(), ok)
		}
	}

	// Verify deltaID in chunk 2 reverted cleanly to TierColdWithHotDelta with origLoc & origVer!
	spD, biD, _ = eng.index.tryLockSprig(deltaID)
	slotD, entD, _ = spD.findLocked(biD, deltaID)
	gotTierD := entD.TierState()
	gotLocD := eng.slotColdLocLocked(entD, hintD)
	gotVerD := eng.slotColdBlockVerLocked(spD, slotD, entD, hintD)
	spD.mu.Unlock()
	if gotTierD != TierColdWithHotDelta {
		t.Fatalf("deltaID tier after failure = %d, want TierColdWithHotDelta", gotTierD)
	}
	if gotLocD != origLoc {
		t.Fatalf("deltaID ColdLoc changed on failed flush: got %d, want %d", gotLocD, origLoc)
	}
	if gotVerD != origVer {
		t.Fatalf("deltaID coldBlockVer after failure = %d, want %d", gotVerD, origVer)
	}

	// Verify hotID in chunk 2 reverted cleanly to TierHot with coldBlockVer == 0!
	hintH := uint32(eng.index.SprigFor(hotID))
	spH, biH, _ := eng.index.tryLockSprig(hotID)
	slotH, entH, _ := spH.findLocked(biH, hotID)
	gotTierH := entH.TierState()
	gotVerH := eng.slotColdBlockVerLocked(spH, slotH, entH, hintH)
	spH.mu.Unlock()
	if gotTierH != TierHot || gotVerH != 0 {
		t.Fatalf("hotID after failure = (tier=%d, ver=%d), want (TierHot, 0)", gotTierH, gotVerH)
	}

	// Verify old cold block pin was released (PinnedCount == 0).
	oldBID, _, _, _, _ := cold.DecodeColdLoc(origLoc)
	if bm, ok := eng.cold.BlockMetaCopy(oldBID); !ok || bm.PinnedCount != 0 {
		t.Fatalf("old block %d PinnedCount = %d (ok=%v) after failed flush, want 0", oldBID, bm.PinnedCount, ok)
	}

	// Verify both reverted runs remain readable with full intact data.
	secD, err := engLoadAll(ctx, eng, deltaID)
	if err != nil {
		t.Fatalf("LoadSections(deltaID) after revert: %v", err)
	}
	if !bytes.Equal(secD.Items["s1"], []byte(`"d-base"`)) || !bytes.Equal(secD.Items["s2"], []byte(`"d-delta"`)) {
		t.Fatalf("deltaID data mismatch after revert: s1=%q s2=%q", secD.Items["s1"], secD.Items["s2"])
	}
	secH, err := engLoadAll(ctx, eng, hotID)
	if err != nil {
		t.Fatalf("LoadSections(hotID) after revert: %v", err)
	}
	if !bytes.Equal(secH.Items["s1"], []byte(`"h-base"`)) {
		t.Fatalf("hotID data mismatch after revert: s1=%q", secH.Items["s1"])
	}
}


// TestFlushBatchDeltaNoDoubleCountEventSize verifies that estColdDeltaPages
// does not double-count EventSize on top of StateSize: 6 runs with ~140 KiB
// events (~840 KiB total < 1 MiB) woken as TierColdWithHotDelta must coalesce
// into 1 batch Fdatasync instead of 6 separate Fdatasyncs.
func TestFlushBatchDeltaNoDoubleCountEventSize(t *testing.T) {
	h := newCrashEnv(t, 7210, WithFlushAge(time.Minute))
	h.open()
	defer func() { _ = h.eng.Close() }()

	const count = 6
	bigEvent := bytes.Repeat([]byte("e"), 140<<10)
	ids := make([]ulid.ULID, count)
	for i := 0; i < count; i++ {
		ids[i] = h.newID()
		if _, err := h.eng.CreateRecord(h.ctx, record.CreateRecordReq{
			ID:     ids[i],
			Meta:   record.RecordMeta{ID: ids[i], Body: []byte(`{"ev":1}`)},
			Events: [][]byte{bigEvent},
		}); err != nil {
			t.Fatalf("CreateRecord(%d): %v", i, err)
		}
	}
	h.clock.Advance(2 * time.Minute)
	if n, err := h.eng.FlushAgedRuns(); err != nil || n != count {
		t.Fatalf("initial FlushAgedRuns = (%d, %v), want (%d, nil)", n, err, count)
	}
	if err := h.eng.SealActiveColdBlock(); err != nil {
		t.Fatalf("SealActiveColdBlock: %v", err)
	}

	for i, id := range ids {
		if _, err := engAppendItem(h.ctx, h.eng, id, "s2", []byte(`"tiny-delta"`), 0); err != nil {
			t.Fatalf("AppendItem(%d): %v", i, err)
		}
	}
	h.clock.Advance(2 * time.Minute)

	before := h.coldFS.Stats().FdatasyncCount
	n, err := h.eng.FlushAgedRuns()
	if err != nil || n != count {
		t.Fatalf("FlushAgedRuns(deltas) = (%d, %v), want (%d, nil)", n, err, count)
	}
	syncs := h.coldFS.Stats().FdatasyncCount - before
	// 1 new block init + 1 coalesced 1 MiB chunk Fdatasync (<= 2), NOT 6+.
	if syncs > 3 {
		t.Fatalf("6 x 140 KiB woken deltas issued %d cold Fdatasyncs, want <= 3 (EventSize must not be double-counted)", syncs)
	}
}
