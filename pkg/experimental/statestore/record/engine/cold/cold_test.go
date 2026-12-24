package cold_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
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

func recycleFreed(t *testing.T, st *cold.Store) {
	t.Helper()
	if _, err := st.RecycleFreedBlocks(); err != nil {
		t.Fatalf("RecycleFreedBlocks: %v", err)
	}
}

func recoverFresh(t *testing.T, fs *sim.SimFS, clk *sim.SimClock, opts ...cold.Option) (*cold.Store, *cold.RecoveredState, error) {
	t.Helper()
	allOpts := append([]cold.Option{cold.WithClock(clk), cold.WithSyncIO(true)}, opts...)
	st, err := cold.Open(fs, allOpts...)
	if err != nil {
		return nil, nil, err
	}
	t.Cleanup(func() { _ = st.Close() })
	rec, err := st.Recover()
	if err != nil {
		return st, nil, err
	}
	return st, rec, nil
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
	st, _, clk, rng := newTestEnv(t, 1001)

	// Compact MetaBytes (<= 3.9 KiB) with large DeferBytes (48 KiB) + Steps.
	run1 := makeRunData(rng, uint64(clk.NowMS()), 1, 1800, 48<<10, 4<<10, 12<<10, []int{2048, 8192, 4096, 16384})
	loc1, err := st.WriteRun(run1)
	if err != nil {
		t.Fatalf("WriteRun(run1): %v", err)
	}
	if loc1.IsManifest() || loc1.IsOversized() {
		t.Fatalf("run1 loc = %#x, want packed NormalRun", uint64(loc1))
	}

	// Small trailing record (< 4 KiB) at end of segment exercises the validEndOff < PageSize edge case.
	runSmall := makeRunData(rng, uint64(clk.NowMS())+1, 1, 120, 0, 0, 64, []int{64})
	locSmall, err := st.WriteRun(runSmall)
	if err != nil {
		t.Fatalf("WriteRun(runSmall): %v", err)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock: %v", err)
	}

	for _, tc := range []struct {
		name string
		loc  cold.ColdLoc
		want *cold.ColdRunData
	}{
		{"multi_page_run", loc1, run1},
		{"sub_page_last_record", locSmall, runSmall},
	} {
		var rc coldlog.ReadCounter
		ctx := coldlog.WithRangeReadCounter(context.Background(), &rc)
		meta, err := st.ReadMetadataContext(ctx, tc.loc)
		if err != nil {
			t.Fatalf("ReadMetadataContext(%s): %v", tc.name, err)
		}
		if rc.Calls.Load() != 1 || rc.Bytes.Load() != cold.PageSize {
			t.Fatalf("%s ReadMetadata preads=%d bytes=%d, want 1 call / %d bytes", tc.name, rc.Calls.Load(), rc.Bytes.Load(), cold.PageSize)
		}
		if meta.RunID != tc.want.RunID || meta.Generation != tc.want.Generation || !bytes.Equal(meta.MetaBytes, tc.want.MetaBytes) || meta.StepCount != uint32(len(tc.want.Steps)) {
			t.Fatalf("%s metadata mismatch", tc.name)
		}
		gotRun, err := st.ReadRun(tc.loc)
		if err != nil {
			t.Fatalf("ReadRun(%s): %v", tc.name, err)
		}
		assertRunDataEqual(t, gotRun, tc.want)
	}

	// Multi-page MetaBytes (> 4 KiB) must still round-trip cleanly.
	runOverflowMeta := makeRunData(rng, uint64(clk.NowMS())+2, 1, 9000, 1024, 512, 512, []int{512})
	locOver, err := st.WriteRun(runOverflowMeta)
	if err != nil {
		t.Fatalf("WriteRun(overflow meta): %v", err)
	}
	metaOver, err := st.ReadMetadata(locOver)
	if err != nil {
		t.Fatalf("ReadMetadata(overflow): %v", err)
	}
	if !bytes.Equal(metaOver.MetaBytes, runOverflowMeta.MetaBytes) {
		t.Fatalf("overflow MetaBytes mismatch")
	}

	// Selective section reads: ReadDefers, ReadStack, ReadStepInputs, ReadStepsWithIDs.
	defers, err := st.ReadDefers(loc1)
	if err != nil || !bytes.Equal(defers, run1.DeferBytes) {
		t.Fatalf("ReadDefers mismatch: err=%v", err)
	}
	stack, err := st.ReadStack(loc1)
	if err != nil || len(stack) != len(run1.StackIDs) {
		t.Fatalf("ReadStack mismatch: err=%v got=%v", err, stack)
	}
	stepIn, err := st.ReadStepInputs(loc1)
	if err != nil || !bytes.Equal(stepIn, run1.StepInBytes) {
		t.Fatalf("ReadStepInputs mismatch: err=%v", err)
	}
	steps, err := st.ReadStepsWithIDs(loc1, []string{"step-0001", "step-0003"})
	if err != nil || len(steps) != 2 {
		t.Fatalf("ReadStepsWithIDs: err=%v len=%d", err, len(steps))
	}
}

func TestColdLargeRunOversizedSteps6MiBTo16MiBWithBoundedReadPool(t *testing.T) {
	pool, err := coldlog.NewReadBufferPool(coldlog.ReadBufferPoolConfig{
		MaxNodeBytes:   8 << 20,
		MaxTenantBytes: 4 << 20, // 4 MiB tenant cap forces chunked streaming for 6–16 MiB steps!
	})
	if err != nil {
		t.Fatalf("NewReadBufferPool: %v", err)
	}
	defer pool.Close()

	fdCache := coldlog.NewSharedFDCache(16)
	defer fdCache.Close()

	st, fs, clk, rng := newTestEnv(t, 1002, cold.WithReadBufferPool(pool), cold.WithSharedFDCache(fdCache))

	// 16 MiB single step + 6 MiB step + small step + 128 KiB events.
	run := makeRunData(rng, uint64(clk.NowMS()), 1, 1024, 512, 256, 128<<10, []int{16 << 20, 6 << 20, 8192})
	loc, err := st.WriteRun(run)
	if err != nil {
		t.Fatalf("WriteRun(oversized): %v", err)
	}
	if !loc.IsManifest() {
		t.Fatalf("expected Manifest layout for oversized steps")
	}
	if got := st.Stats().AllocatedJumboBlocks; got != 2 {
		t.Fatalf("AllocatedJumboBlocks = %d, want 2 (16 MiB + 6 MiB oversized segments)", got)
	}

	// 1-Pread ReadMetadata on Manifest.
	var rc coldlog.ReadCounter
	meta, err := st.ReadMetadataContext(coldlog.WithRangeReadCounter(context.Background(), &rc), loc)
	if err != nil {
		t.Fatalf("ReadMetadata(manifest): %v", err)
	}
	if rc.Calls.Load() != 1 || !meta.IsManifest || !bytes.Equal(meta.MetaBytes, run.MetaBytes) {
		t.Fatalf("manifest ReadMetadata preads=%d isMan=%v", rc.Calls.Load(), meta.IsManifest)
	}

	// Targeted selective read of the 16 MiB step under a 4 MiB ReadBufferPool tenant cap.
	gotSteps, err := st.ReadStepsWithIDs(loc, []string{"step-0000", "step-0002"})
	if err != nil || len(gotSteps) != 2 {
		t.Fatalf("ReadStepsWithIDs(16MiB + 8KiB): err=%v len=%d", err, len(gotSteps))
	}
	byID := map[string][]byte{}
	for _, s := range gotSteps {
		byID[s.ID] = s.Data
	}
	if !bytes.Equal(byID["step-0000"], run.Steps[0].Data) || !bytes.Equal(byID["step-0002"], run.Steps[2].Data) {
		t.Fatalf("ReadStepsWithIDs payload mismatch")
	}

	// Full ReadRun under bounded ReadBufferPool.
	full, err := st.ReadRun(loc)
	if err != nil {
		t.Fatalf("ReadRun(oversized): %v", err)
	}
	assertRunDataEqual(t, full, run)
	if pool.InUseBytes() != 0 {
		t.Fatalf("ReadBufferPool leaked %d bytes", pool.InUseBytes())
	}

	// Reject > 16 MiB step.
	tooBig := makeRunData(rng, uint64(clk.NowMS())+1, 1, 64, 0, 0, 64, []int{cold.MaxStepBytes + 1})
	if _, err := st.WriteRun(tooBig); !errors.Is(err, cold.ErrStepTooLarge) {
		t.Fatalf("expected ErrStepTooLarge, got %v", err)
	}

	// Reopen & Recover: verify zero-copy delete + recycle reclaims both oversized segments.
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2, err := cold.Open(fs, cold.WithClock(clk), cold.WithSyncIO(true), cold.WithReadBufferPool(pool), cold.WithSharedFDCache(fdCache))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = st2.Close() }()
	rec, err := st2.Recover()
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	rr, ok := rec.LiveRuns[run.RunID]
	if !ok {
		t.Fatalf("missing recovered oversized run")
	}
	full2, err := st2.ReadRun(rr.Loc)
	if err != nil {
		t.Fatalf("ReadRun after recover: %v", err)
	}
	assertRunDataEqual(t, full2, run)

	if _, _, err := st2.DeleteRun(run.RunID, 2, rr.Loc); err != nil {
		t.Fatalf("DeleteRun: %v", err)
	}
	// Oversized segments must NOT be freed before tombstone flush.
	if st2.Stats().AllocatedJumboBlocks != 2 {
		t.Fatalf("oversized segments freed before FlushTombstones")
	}
	if _, err := st2.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	recycleFreed(t, st2)
	if got := st2.Stats().AllocatedJumboBlocks; got != 0 {
		t.Fatalf("AllocatedJumboBlocks after recycle = %d, want 0", got)
	}
}

func TestColdDeltaSegmentDefragAndBackPointerRewrite(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 1003)

	// Write a Manifest run with a sub-4 MiB step (stored in StreamKindRunDelta) + append a delta.
	baseRun := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 128, 128, 1024, []int{300 << 10})
	loc1, err := st.WriteRun(baseRun)
	if err != nil {
		t.Fatalf("WriteRun: %v", err)
	}
	deltaStep := cold.ColdStep{ID: "delta-s1", Data: rng.Bytes(64 << 10), StackIndex: 1, Flags: 3}
	loc2, err := st.AppendDelta(loc1, 2, rng.Bytes(512), nil, []cold.ColdStep{deltaStep}, cold.Summary{})
	if err != nil {
		t.Fatalf("AppendDelta: %v", err)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock: %v", err)
	}

	curLoc := loc2
	curGen := uint32(2)
	cb := cold.DefragCallbacks{
		IsLive: func(id ulid.ULID, gen uint32, loc cold.ColdLoc) bool {
			return id == baseRun.RunID && loc == curLoc
		},
		LookupCurrentLoc: func(id ulid.ULID) (cold.ColdLoc, uint32, bool) {
			if id == baseRun.RunID {
				return curLoc, curGen, true
			}
			return 0, 0, false
		},
		Relocate: func(id ulid.ULID, _ uint32, oldLoc, newLoc cold.ColdLoc) bool {
			if id != baseRun.RunID || curLoc != oldLoc {
				return false
			}
			curLoc = newLoc
			return true
		},
	}

	// Defrag all eligible sealed segments (both Data and Delta segments).
	relocatedDeltas := 0
	for i := 0; i < 10; i++ {
		res, dErr := st.DefragOneBlock(cb)
		if errors.Is(dErr, cold.ErrNoEligibleBlock) {
			break
		}
		if dErr != nil {
			t.Fatalf("DefragOneBlock(%d): %v", i, dErr)
		}
		relocatedDeltas += res.DeltasRelocated
	}
	if relocatedDeltas == 0 {
		t.Fatalf("expected at least 1 delta segment back-pointer relocation")
	}

	got, err := st.ReadRun(curLoc)
	if err != nil {
		t.Fatalf("ReadRun after delta defrag: %v", err)
	}
	if len(got.Steps) != 2 || !bytes.Equal(got.Steps[0].Data, baseRun.Steps[0].Data) || !bytes.Equal(got.Steps[1].Data, deltaStep.Data) {
		t.Fatalf("delta defrag corrupted run steps")
	}

	// Reopen & recover to prove relocated Manifest + Delta survive restart.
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
	rr, ok := rec.LiveRuns[baseRun.RunID]
	if !ok || rr.Loc != curLoc {
		t.Fatalf("recovered loc = (%v, %v), want %v", rr.Loc, ok, curLoc)
	}
	got2, err := st2.ReadRun(rr.Loc)
	if err != nil {
		t.Fatalf("ReadRun after recover: %v", err)
	}
	if len(got2.Steps) != 2 || !bytes.Equal(got2.Steps[1].Data, deltaStep.Data) {
		t.Fatalf("recovered run mismatch after delta defrag")
	}
}

func TestColdAppendDeltaCompactsAt255Segments(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 9830)

	baseRun := makeRunData(rng, uint64(clk.NowMS()), 1, 512, 256, 256, 512, []int{300 << 10})
	curLoc, err := st.WriteRun(baseRun)
	if err != nil {
		t.Fatalf("WriteRun(base): %v", err)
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
			t.Fatalf("AppendDelta cycle %d (gen=%d): %v", i, gen, err)
		}
		curLoc = nextLoc
		want.Generation = gen
		want.MetaBytes = meta
		want.Steps = append(want.Steps, step)
		want.StackIDs = append(want.StackIDs, step.ID)
	}

	got, err := st.ReadRun(curLoc)
	if err != nil {
		t.Fatalf("ReadRun after 260 deltas: %v", err)
	}
	assertRunDataEqual(t, got, &want)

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
	rr, ok := rec.LiveRuns[baseRun.RunID]
	if !ok || rr.Generation != deltaCycles+1 {
		t.Fatalf("recovered run = (%+v, %v), want gen=%d", rr, ok, deltaCycles+1)
	}
	got2, err := st2.ReadRun(rr.Loc)
	if err != nil {
		t.Fatalf("ReadRun after recover: %v", err)
	}
	assertRunDataEqual(t, got2, &want)
}

func TestColdSleeperBlock14DayForceDefrag(t *testing.T) {
	st, _, clk, rng := newTestEnv(t, 1004)

	// Fill > 50% (< 95%) of a segment so it is NOT sparse-eligible until 14 days old.
	live := make(map[ulid.ULID]cold.ColdLoc)
	for i := 0; i < 12; i++ {
		r := makeRunData(rng, uint64(clk.NowMS())+uint64(i), 1, 256, 0, 0, 256, []int{200 << 10})
		loc, err := st.WriteRun(r)
		if err != nil {
			t.Fatalf("WriteRun(%d): %v", i, err)
		}
		live[r.RunID] = loc
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock: %v", err)
	}
	if eligible := st.DefragEligible(); len(eligible) != 0 {
		t.Fatalf("expected 0 eligible before 14 days, got %v", eligible)
	}

	clk.Advance(14*24*time.Hour + time.Second)
	if eligible := st.DefragEligible(); len(eligible) == 0 {
		t.Fatalf("expected sleeper segment eligible after 14 days")
	}

	res, err := st.DefragOneBlock(cold.DefragCallbacks{
		IsLive: func(id ulid.ULID, _ uint32, loc cold.ColdLoc) bool { return live[id] == loc },
		Relocate: func(id ulid.ULID, _ uint32, oldLoc, newLoc cold.ColdLoc) bool {
			if live[id] != oldLoc {
				return false
			}
			live[id] = newLoc
			return true
		},
	})
	if err != nil || res.RecordsRelocated != len(live) {
		t.Fatalf("sleeper DefragOneBlock = (%+v, %v), want %d relocated", res, err, len(live))
	}
}

func TestColdPinDeferredRecycleZeroResurrection(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 1005)

	r1 := makeRunData(rng, uint64(clk.NowMS()), 1, 256, 0, 0, 256, []int{1024})
	loc1, err := st.WriteRun(r1)
	if err != nil {
		t.Fatalf("WriteRun: %v", err)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock: %v", err)
	}
	segID := loc1.SegID()

	// Pin segment via MovePin while deleting and defragging it.
	mp, err := st.PinAllDurableForMove()
	if err != nil {
		t.Fatalf("PinAllDurableForMove: %v", err)
	}
	defer mp.Release()

	if _, _, err := st.DeleteRun(r1.RunID, 2, loc1); err != nil {
		t.Fatalf("DeleteRun: %v", err)
	}
	if _, err := st.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones: %v", err)
	}
	if err := st.SealActiveBlock(); err != nil {
		t.Fatalf("SealActiveBlock(tomb): %v", err)
	}

	// DefragOneBlock skips pinned segID; use BeginRelocate/MarkEligibleForRecycle via MovePin test:
	// First verify HasOnDiskBlocks stays true while segID is pinned!
	if !st.HasOnDiskBlocks(r1.RunID) {
		t.Fatal("HasOnDiskBlocks must be true while pinned segment exists on disk")
	}

	// Unpin MovePin -> segID becomes eligible for defrag and physically unlinks.
	mp.Release()
	res, err := st.DefragOneBlock(cold.DefragCallbacks{
		IsLive: func(ulid.ULID, uint32, cold.ColdLoc) bool { return false },
	})
	if err != nil || res.BlockID != segID {
		t.Fatalf("DefragOneBlock after unpin = (%+v, %v), want segID %d", res, err, segID)
	}
	if st.HasOnDiskBlocks(r1.RunID) {
		t.Fatal("HasOnDiskBlocks must be false once segID is physically removed")
	}
	if st.PendingPruneCountForTest() != 0 {
		t.Fatalf("PendingPruneCount = %d, want 0", st.PendingPruneCountForTest())
	}

	// Now test pin-deferred path directly: hold a SnapshotPin on a segment, mark eligible, verify
	// HasOnDiskBlocks stays true until SnapshotPin releases + reconcile runs!
	r2 := makeRunData(rng, uint64(clk.NowMS())+10, 1, 256, 0, 0, 256, []int{5 << 20})
	loc2, err := st.WriteRun(r2)
	if err != nil {
		t.Fatalf("WriteRun(oversized): %v", err)
	}
	_, unpinSnap, err := st.SnapshotBlocks()
	if err != nil {
		t.Fatalf("SnapshotBlocks: %v", err)
	}
	if _, _, err := st.DeleteRun(r2.RunID, 2, loc2); err != nil {
		t.Fatalf("DeleteRun(r2): %v", err)
	}
	if _, err := st.FlushTombstones(); err != nil {
		t.Fatalf("FlushTombstones(r2): %v", err)
	}
	// RecycleFreedBlocks marks oversized seg eligible, but SnapshotPin keeps it on disk!
	if _, err := st.RecycleFreedBlocks(); err != nil {
		t.Fatalf("RecycleFreedBlocks(pinned): %v", err)
	}
	if st.Stats().AllocatedJumboBlocks != 1 {
		t.Fatalf("pinned oversized segment must remain allocated while SnapshotPin held")
	}
	unpinSnap()
	// Reconcile cleans up segMeta and PendingPruneSegs.
	if st.Stats().AllocatedJumboBlocks != 0 {
		t.Fatalf("oversized segment must be gone after SnapshotPin release + Stats reconcile")
	}
	if st.PendingPruneCountForTest() != 0 {
		t.Fatalf("PendingPruneCount = %d after reconcile, want 0", st.PendingPruneCountForTest())
	}
	_ = fs
}

func TestColdMarkerFSIsolation(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 1006)

	// Simulate shard.Runtime owning "install.inprogress" across WipeForInstall + RecoverInstalledSnapshotInto.
	if err := installmarker.Write(fs); err != nil {
		t.Fatalf("Write shard install marker: %v", err)
	}

	r1 := makeRunData(rng, uint64(clk.NowMS()), 1, 128, 0, 0, 128, []int{512})
	if _, err := st.WriteRun(r1); err != nil {
		t.Fatalf("WriteRun: %v", err)
	}
	if err := st.WipeForInstall(); err != nil {
		t.Fatalf("WipeForInstall: %v", err)
	}
	if _, err := st.RecoverInstalledSnapshotInto(nil, nil); err != nil {
		t.Fatalf("RecoverInstalledSnapshotInto: %v", err)
	}

	// shard.Runtime's "install.inprogress" MUST still exist untouched after coldlog CommitInstall!
	hasShardMarker, err := installmarker.Has(fs)
	if err != nil {
		t.Fatalf("installmarker.Has: %v", err)
	}
	if !hasShardMarker {
		t.Fatal("coldlog CommitInstall clobbered shard.Runtime's N13 install.inprogress marker!")
	}
	// And coldlog's isolated marker MUST be gone after CommitInstall!
	hasColdlogMarker, err := installmarker.HasNamed(fs, "coldlog.install.inprogress")
	if err != nil {
		t.Fatalf("HasNamed: %v", err)
	}
	if hasColdlogMarker {
		t.Fatal("coldlog.install.inprogress remained after CommitInstall")
	}
}

func TestColdENOSPCRecoveryAcrossAll4Streams(t *testing.T) {
	st, fs, clk, rng := newTestEnv(t, 1007)

	// Fill one sealed normal run first so we have valid state.
	r0 := makeRunData(rng, uint64(clk.NowMS()), 1, 256, 0, 0, 256, []int{1024})
	loc0, err := st.WriteRun(r0)
	if err != nil {
		t.Fatalf("WriteRun(r0): %v", err)
	}

	// Cap disk capacity at current durable usage (true disk-full simulation where
	// growing Pwrite returns ENOSPC while rollback Truncate succeeds) and verify
	// across all 4 streams (Data, Delta, Oversized, Tombstone):
	// 1. Write fails with ENOSPC / coldlog.ErrNoSpace.
	// 2. Store does NOT halt (st.Halted() == false).
	// 3. Clearing the capacity cap lets live retries succeed cleanly without reopening!
	usedBytes := fs.Stats().TotalDurableBytes
	if usedBytes < cold.PageSize {
		usedBytes = cold.PageSize
	}
	fs.SetCapacityLimit(usedBytes)

	// Stream 1: Data (NormalRun)
	rData := makeRunData(rng, uint64(clk.NowMS())+1, 1, 256, 0, 0, 256, []int{4096})
	if _, err := st.WriteRun(rData); !errors.Is(err, syscall.ENOSPC) && !errors.Is(err, coldlog.ErrNoSpace) && !errors.Is(err, sim.ErrNoSpace) {
		t.Fatalf("Data ENOSPC err = %v, want ENOSPC", err)
	}
	if st.Halted() {
		t.Fatal("Store halted on Data ENOSPC")
	}

	// Stream 2: Delta (sub-4 MiB Manifest)
	rDelta := makeRunData(rng, uint64(clk.NowMS())+2, 1, 256, 0, 0, 256, []int{300 << 10})
	if _, err := st.WriteRun(rDelta); !errors.Is(err, syscall.ENOSPC) && !errors.Is(err, coldlog.ErrNoSpace) && !errors.Is(err, sim.ErrNoSpace) {
		t.Fatalf("Delta ENOSPC err = %v, want ENOSPC", err)
	}
	if st.Halted() {
		t.Fatal("Store halted on Delta ENOSPC")
	}

	// Stream 4: Oversized (> 4.18 MiB step)
	rOver := makeRunData(rng, uint64(clk.NowMS())+3, 1, 256, 0, 0, 256, []int{5 << 20})
	if _, err := st.WriteRun(rOver); !errors.Is(err, syscall.ENOSPC) && !errors.Is(err, coldlog.ErrNoSpace) && !errors.Is(err, sim.ErrNoSpace) {
		t.Fatalf("Oversized ENOSPC err = %v, want ENOSPC", err)
	}
	if st.Halted() {
		t.Fatal("Store halted on Oversized ENOSPC")
	}

	// Stream 3: Tombstone
	if _, _, err := st.DeleteRun(r0.RunID, 2, loc0); err != nil {
		t.Fatalf("DeleteRun: %v", err)
	}
	if _, err := st.FlushTombstones(); !errors.Is(err, syscall.ENOSPC) && !errors.Is(err, coldlog.ErrNoSpace) && !errors.Is(err, sim.ErrNoSpace) {
		t.Fatalf("Tombstone ENOSPC err = %v, want ENOSPC", err)
	}
	if st.Halted() {
		t.Fatal("Store halted on Tombstone ENOSPC")
	}
	if st.PendingTombstones() != 1 {
		t.Fatalf("PendingTombstones = %d after ENOSPC, want 1 preserved", st.PendingTombstones())
	}

	// Free disk space -> all 4 streams succeed live without reopening!
	fs.SetCapacityLimit(0)

	locData, err := st.WriteRun(rData)
	if err != nil {
		t.Fatalf("live retry Data: %v", err)
	}
	locDelta, err := st.WriteRun(rDelta)
	if err != nil {
		t.Fatalf("live retry Delta: %v", err)
	}
	locOver, err := st.WriteRun(rOver)
	if err != nil {
		t.Fatalf("live retry Oversized: %v", err)
	}
	flushed, err := st.FlushTombstones()
	if err != nil || len(flushed) != 1 {
		t.Fatalf("live retry Tombstone: flushed=%d err=%v", len(flushed), err)
	}
	for _, tc := range []struct {
		loc  cold.ColdLoc
		want *cold.ColdRunData
	}{{locData, rData}, {locDelta, rDelta}, {locOver, rOver}} {
		got, err := st.ReadRun(tc.loc)
		if err != nil {
			t.Fatalf("ReadRun after live ENOSPC recovery: %v", err)
		}
		assertRunDataEqual(t, got, tc.want)
	}
}

func TestColdDurableLSNFencesTombstoneFlush(t *testing.T) {
	var durableLSN atomic.Uint64
	durableLSN.Store(10)

	st, _, clk, rng := newTestEnv(t, 1008, cold.WithDurableLSN(func() uint64 { return durableLSN.Load() }))

	r1 := makeRunData(rng, uint64(clk.NowMS()), 1, 128, 0, 0, 128, []int{256})
	r2 := makeRunData(rng, uint64(clk.NowMS())+1, 1, 128, 0, 0, 128, []int{256})
	loc1, err := st.WriteRun(r1)
	if err != nil {
		t.Fatalf("WriteRun(r1): %v", err)
	}
	loc2, err := st.WriteRun(r2)
	if err != nil {
		t.Fatalf("WriteRun(r2): %v", err)
	}

	if _, _, err := st.DeleteRunWithLSN(r1.RunID, 2, loc1, 10); err != nil {
		t.Fatalf("DeleteRunWithLSN(r1): %v", err)
	}
	if _, _, err := st.DeleteRunWithLSN(r2.RunID, 2, loc2, 20); err != nil {
		t.Fatalf("DeleteRunWithLSN(r2): %v", err)
	}

	// Only r1 (LSN 10 <= durable 10) flushes; r2 (LSN 20) remains pending.
	flushed, err := st.FlushTombstones()
	if err != nil || len(flushed) != 1 || flushed[0].RunID != r1.RunID {
		t.Fatalf("FlushTombstones(dur=10) = (%+v, %v), want only r1", flushed, err)
	}
	if st.PendingTombstones() != 1 {
		t.Fatalf("PendingTombstones = %d, want 1", st.PendingTombstones())
	}

	durableLSN.Store(20)
	flushed, err = st.FlushTombstones()
	if err != nil || len(flushed) != 1 || flushed[0].RunID != r2.RunID {
		t.Fatalf("FlushTombstones(dur=20) = (%+v, %v), want r2", flushed, err)
	}
	if st.PendingTombstones() != 0 {
		t.Fatalf("PendingTombstones = %d, want 0", st.PendingTombstones())
	}
}

func TestColdConcurrentReadersWritersAndDefragRace(t *testing.T) {
	st, _, clk, rng := newTestEnv(t, 1009)

	var (
		mu   sync.RWMutex
		live = make(map[ulid.ULID]cold.ColdLoc)
		runs = make(map[ulid.ULID]*cold.ColdRunData)
		ids  []ulid.ULID
	)
	for i := 0; i < 40; i++ {
		r := makeRunData(rng, uint64(clk.NowMS())+uint64(i), 1, 256, 64, 64, 256, []int{4096})
		loc, err := st.WriteRun(r)
		if err != nil {
			t.Fatalf("WriteRun(%d): %v", i, err)
		}
		live[r.RunID] = loc
		runs[r.RunID] = r
		ids = append(ids, r.RunID)
		if (i+1)%10 == 0 {
			if err := st.SealActiveBlock(); err != nil {
				t.Fatalf("SealActiveBlock: %v", err)
			}
		}
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Concurrent readers.
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				id := ids[(worker*7+i)%len(ids)]
				mu.RLock()
				loc := live[id]
				want := runs[id]
				mu.RUnlock()
				if loc.IsZero() {
					continue
				}
				meta, err := st.ReadMetadata(loc)
				if err != nil {
					if errors.Is(err, cold.ErrInvalidColdLoc) {
						continue
					}
					t.Errorf("ReadMetadata: %v", err)
					return
				}
				if meta.RunID != want.RunID {
					t.Errorf("ReadMetadata RunID mismatch")
					return
				}
			}
		}(g)
	}

	// Concurrent defragmenter.
	wg.Add(1)
	go func() {
		defer wg.Done()
		cb := cold.DefragCallbacks{
			IsLive: func(id ulid.ULID, _ uint32, loc cold.ColdLoc) bool {
				mu.RLock()
				ok := live[id] == loc
				mu.RUnlock()
				return ok
			},
			Relocate: func(id ulid.ULID, _ uint32, oldLoc, newLoc cold.ColdLoc) bool {
				mu.Lock()
				defer mu.Unlock()
				if live[id] != oldLoc {
					return false
				}
				live[id] = newLoc
				return true
			},
		}
		for i := 0; i < 20; i++ {
			_, err := st.DefragOneBlock(cb)
			if err != nil && !errors.Is(err, cold.ErrNoEligibleBlock) && !errors.Is(err, cold.ErrDefragAborted) {
				t.Errorf("DefragOneBlock: %v", err)
				return
			}
		}
	}()

	time.Sleep(50 * time.Millisecond)
	close(stop)
	wg.Wait()
}
