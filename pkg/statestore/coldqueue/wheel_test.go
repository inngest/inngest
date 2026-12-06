package coldqueue

import (
	"bytes"
	"context"
	"math"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/sim"
)

// TestWheelDeferredReinsertSameSharedBlockSurvivesCrash checks a
// crash-recovery data loss case that the Real-Cold Differential
// Oracle found.  an L0 wheel item deferred to the same bucketTimeSec is retired from
// slot S_old, reinserted and flushed to slot S_new > S_old of the SAME 0x11
// block, checkpointed with RetiredSlots=[(B,E,S_old)], then crashed and
// recovered. All three defenses (RetiredSlots before dedup, higher-slotIdx
// tie-break in dedup, and monotonic wheelSeqWatermarks across bucket prune)
// ensure the item is never lost.
func TestWheelDeferredReinsertSameSharedBlockSurvivesCrash(t *testing.T) {
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(2107))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	now := clk.NowMS() // exact 1s boundary

	s, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Keep a sibling live slot in the active 0x11 shared block so block B stays
	// live (not recycled) when slot S_old is retired.
	anchor := makeTestItem(1, PointerHashFromUint64(900), now, now, 1, 256)
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(900), LaneNormal, false, []ColdItem{anchor}); err != nil {
		t.Fatalf("AppendFIFO anchor: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo anchor: %v", err)
	}

	// Put an L0 wheel item at now+500ms (same 1s bucket as now+200ms, but AtMS > now+200ms).
	wItem := makeTestItem(2, PointerHashFromUint64(901), now+500, now, 2, 256)
	if _, err := s.PutFuture(1, []ColdItem{wItem}); err != nil {
		t.Fatalf("PutFuture: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo wheel item 1: %v", err)
	}

	// Record S_old's blockID, blockEpoch, slotIdx.
	wk := wheelBucketKey{vshard: 1, level: WheelLevelL0, bucketTimeSec: bucketTimeSecFor(WheelLevelL0, wItem.AtMS)}
	s.mu.Lock()
	wb := s.wheel[wk]
	if wb == nil || len(wb.segs) != 1 || wb.segs[0].blockType != BlockTypeFIFOSharedSlab {
		s.mu.Unlock()
		t.Fatalf("expected 1 0x11 wheel seg, got wb=%+v", wb)
	}
	oldBlockID := wb.segs[0].blockID
	oldEpoch := wb.segs[0].blockEpoch
	oldSlot := wb.segs[0].slotIdx
	oldSeq := wb.segs[0].seqNum
	s.mu.Unlock()

	// AdvanceWheel at now+200ms: scans L0 bucket now/1000, defers wItem (AtMS=now+500 > 200)
	// via deferredSameBucket, retires S_old, prunes wb, and reinserts into fresh wb.
	var promotedEarly []ColdItem
	pCount, _, err := s.AdvanceWheel(ctx, 1, now+200, CascadeBudget{MaxItems: 100, MaxBytes: 1 << 20}, nil,
		func(batch []ColdItem, _ bool) error {
			promotedEarly = append(promotedEarly, batch...)
			return nil
		})
	if err != nil {
		t.Fatalf("AdvanceWheel defer: %v", err)
	}
	if pCount != 0 || len(promotedEarly) != 0 {
		t.Fatalf("expected 0 early promotions, got %d", pCount)
	}

	// Flush reinserted wItem into S_new of the SAME 0x11 block B.
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo reinserted wheel item: %v", err)
	}

	s.mu.Lock()
	wb2 := s.wheel[wk]
	if wb2 == nil || len(wb2.segs) != 1 {
		s.mu.Unlock()
		t.Fatalf("expected 1 reinserted wheel seg, got wb=%+v", wb2)
	}
	newSeg := wb2.segs[0]
	if newSeg.blockID != oldBlockID || newSeg.blockEpoch != oldEpoch || newSeg.slotIdx <= oldSlot {
		s.mu.Unlock()
		t.Fatalf("expected S_new > S_old in same 0x11 block (%d,%d): oldSlot=%d newSeg=%+v",
			oldBlockID, oldEpoch, oldSlot, newSeg)
	}
	if newSeg.seqNum <= oldSeq {
		s.mu.Unlock()
		t.Fatalf("expected monotonic wheel SeqNum across prune: oldSeq=%d newSeq=%d", oldSeq, newSeg.seqNum)
	}
	s.mu.Unlock()

	// Checkpoint records RetiredSlots=[(oldBlockID, oldEpoch, oldSlot)].
	if err := s.WriteCheckpoint(ctx, 1, CheckpointData{
		CheckpointLSN:      2,
		PersistedCommitLSN: 2,
		Payload:            []byte("oracle-bug1"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}

	// Crash and recover!
	_ = s.Close()
	fs.Crash(sim.PowerLossDropAll)

	s2, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer s2.Close()
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	// Verify wItem survived crash recovery and promotes cleanly when due at now+1000ms!
	var due []ColdItem
	p2, _, err := s2.AdvanceWheel(ctx, 1, now+1000, CascadeBudget{MaxItems: 100, MaxBytes: 1 << 20}, nil,
		func(batch []ColdItem, _ bool) error {
			due = append(due, batch...)
			return nil
		})
	if err != nil {
		t.Fatalf("AdvanceWheel after recovery: %v", err)
	}
	if p2 != 1 || len(due) != 1 {
		t.Fatalf("wheel item lost across crash recovery! promoted=%d len=%d", p2, len(due))
	}
	assertItemsEqual(t, due[0], wItem)

	// Also directly verify same-(blockEpoch, SeqNum) dedup tie-breaking by higher slotIdx:
	// if two slots in the same 0x11 block share SeqNum=1 and BlockEpoch=E (without RetiredSlots),
	// dedupRecoveredSegsLocked MUST keep the higher slotIdx and retire the lower slotIdx.
	s2.mu.Lock()
	meta := &BlockMeta{
		BlockID:    9999,
		BlockEpoch: 77,
		BlockType:  BlockTypeFIFOSharedSlab,
		State:      BlockStateSealed,
		VShard:     1,
		LiveSlots:  2,
		TotalSlots: 2,
		LiveItems:  2,
		TotalItems: 2,
	}
	segLow := &coldSegRef{
		blockID: 9999, blockEpoch: 77, blockType: BlockTypeFIFOSharedSlab,
		slotIdx: 1, seqNum: 1, vshard: 1, ownerKind: SlotOwnerWheel,
		wheelLevel: WheelLevelL0, bucketTimeSec: 12345, totalItems: 1, live: true,
	}
	segHigh := &coldSegRef{
		blockID: 9999, blockEpoch: 77, blockType: BlockTypeFIFOSharedSlab,
		slotIdx: 2, seqNum: 1, vshard: 1, ownerKind: SlotOwnerWheel,
		wheelLevel: WheelLevelL0, bucketTimeSec: 12345, totalItems: 1, live: true,
	}
	meta.Slots[1] = segLow
	meta.Slots[2] = segHigh
	s2.blocks[9999] = meta
	wbDedup := s2.getOrCreateWheelBucketLocked(1, WheelLevelL0, 12345)
	wbDedup.segs = []*coldSegRef{segLow, segHigh}
	s2.dedupRecoveredSegsLocked()
	keptHigh := segHigh.live && !segLow.live && len(wbDedup.segs) == 1 && wbDedup.segs[0] == segHigh
	s2.mu.Unlock()
	if !keptHigh {
		t.Fatalf("dedupRecoveredSegsLocked did not keep higher slotIdx on BlockEpoch tie: segLow.live=%v segHigh.live=%v",
			segLow.live, segHigh.live)
	}
}

// TestAdvanceWheelByteCapNoSpin verifies that AdvanceWheel stops immediately
// when the next item would exceed CascadeBudget.MaxBytes (instead of spinning
// on the same segment until timeout), leaves the unconsumed item for the next
// call, and still makes forward progress when a single first item exceeds MaxBytes.
func TestAdvanceWheelByteCapNoSpin(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	sfs := sim.NewSimFS(sim.NewRand(101))
	sfs.SetRequireAlignedIO(PageSize)
	st, err := Open(Options{FS: sfs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	baseMS := clk.NowMS()
	futureMS := baseMS + 120_000 // L1 bucket
	payload := bytes.Repeat([]byte("w"), 600)

	// Case 1: Disk-flushed 0x11 shared slot with 2 × 600B items and MaxBytes=1000.
	items := []ColdItem{
		{ItemIDHash: ItemKeyFromUint64(1), PointerHash: PointerHashFromUint64(1), AtMS: futureMS, EnqueueLSN: 1, Payload: payload},
		{ItemIDHash: ItemKeyFromUint64(2), PointerHash: PointerHashFromUint64(1), AtMS: futureMS, EnqueueLSN: 2, Payload: payload},
	}
	if _, err := st.PutFuture(0, items); err != nil {
		t.Fatalf("PutFuture: %v", err)
	}
	if err := st.FlushUpTo(ctx, 0, 2); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}

	beforeRead := sfs.Stats().BytesRead
	tctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()

	var batch1 []ColdItem
	p1, sk1, err := st.AdvanceWheel(tctx, 0, futureMS+1000, CascadeBudget{MaxItems: 10, MaxBytes: 1000}, nil, func(batch []ColdItem, _ bool) error {
		batch1 = append(batch1, batch...)
		return nil
	})
	if err != nil {
		t.Fatalf("AdvanceWheel #1 unexpected error: %v", err)
	}
	readDelta := sfs.Stats().BytesRead - beforeRead
	if p1 != 1 || sk1 != 0 || len(batch1) != 1 || batch1[0].ItemIDHash != ItemKeyFromUint64(1) {
		t.Fatalf("AdvanceWheel #1 got promoted=%d skipped=%d items=%d; want 1/0/1 (id=1)", p1, sk1, len(batch1))
	}
	if readDelta > SharedSlotSize {
		t.Fatalf("AdvanceWheel #1 spun on byte cap: read %d bytes (want <= %d)", readDelta, SharedSlotSize)
	}

	// Second call must deliver the remaining unconsumed item.
	var batch2 []ColdItem
	p2, _, err := st.AdvanceWheel(ctx, 0, futureMS+1000, CascadeBudget{MaxItems: 10, MaxBytes: 1000}, nil, func(batch []ColdItem, _ bool) error {
		batch2 = append(batch2, batch...)
		return nil
	})
	if err != nil {
		t.Fatalf("AdvanceWheel #2 unexpected error: %v", err)
	}
	if p2 != 1 || len(batch2) != 1 || batch2[0].ItemIDHash != ItemKeyFromUint64(2) {
		t.Fatalf("AdvanceWheel #2 got promoted=%d items=%d; want 1 (id=2)", p2, len(batch2))
	}

	// Case 2: In-RAM staging slab with 2 × 600B items and MaxBytes=1000.
	itemsRAM := []ColdItem{
		{ItemIDHash: ItemKeyFromUint64(11), PointerHash: PointerHashFromUint64(1), AtMS: futureMS + 60_000, EnqueueLSN: 11, Payload: payload},
		{ItemIDHash: ItemKeyFromUint64(12), PointerHash: PointerHashFromUint64(1), AtMS: futureMS + 60_000, EnqueueLSN: 12, Payload: payload},
	}
	if _, err := st.PutFuture(0, itemsRAM); err != nil {
		t.Fatalf("PutFuture RAM: %v", err)
	}
	var ram1 []ColdItem
	p3, _, err := st.AdvanceWheel(tctx, 0, futureMS+61_000, CascadeBudget{MaxItems: 10, MaxBytes: 1000}, nil, func(batch []ColdItem, _ bool) error {
		ram1 = append(ram1, batch...)
		return nil
	})
	if err != nil || p3 != 1 || len(ram1) != 1 || ram1[0].ItemIDHash != ItemKeyFromUint64(11) {
		t.Fatalf("AdvanceWheel RAM #1 got p=%d len=%d err=%v; want 1 item (id=11)", p3, len(ram1), err)
	}
	var ram2 []ColdItem
	p4, _, err := st.AdvanceWheel(ctx, 0, futureMS+61_000, CascadeBudget{MaxItems: 10, MaxBytes: 1000}, nil, func(batch []ColdItem, _ bool) error {
		ram2 = append(ram2, batch...)
		return nil
	})
	if err != nil || p4 != 1 || len(ram2) != 1 || ram2[0].ItemIDHash != ItemKeyFromUint64(12) {
		t.Fatalf("AdvanceWheel RAM #2 got p=%d len=%d err=%v; want 1 item (id=12)", p4, len(ram2), err)
	}

	// Case 3: Single record larger than MaxBytes must still emit 1 item (no deadlock).
	bigItem := ColdItem{ItemIDHash: ItemKeyFromUint64(21), PointerHash: PointerHashFromUint64(1), AtMS: futureMS + 120_000, EnqueueLSN: 21, Payload: payload}
	if _, err := st.PutFuture(0, []ColdItem{bigItem}); err != nil {
		t.Fatalf("PutFuture bigItem: %v", err)
	}
	if err := st.FlushUpTo(ctx, 0, 21); err != nil {
		t.Fatalf("FlushUpTo bigItem: %v", err)
	}
	var bigOut []ColdItem
	p5, _, err := st.AdvanceWheel(ctx, 0, futureMS+121_000, CascadeBudget{MaxItems: 10, MaxBytes: 100}, nil, func(batch []ColdItem, _ bool) error {
		bigOut = append(bigOut, batch...)
		return nil
	})
	if err != nil || p5 != 1 || len(bigOut) != 1 || bigOut[0].ItemIDHash != ItemKeyFromUint64(21) {
		t.Fatalf("AdvanceWheel oversize single record got p=%d len=%d err=%v; want 1 item (id=21)", p5, len(bigOut), err)
	}
}
