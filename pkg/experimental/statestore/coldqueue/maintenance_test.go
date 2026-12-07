package coldqueue

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func openMaintenanceTestStore(t *testing.T, seed uint64, promoteThreshold int64) (*ODirectFIFOWheelStore, *sim.SimFS, *sim.SimClock) {
	t.Helper()
	fs := sim.NewSimFS(sim.NewRand(seed))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
	opts := Options{
		FS:                    fs,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: promoteThreshold,
	}
	s, err := Open(opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s, fs, clk
}

func TestPopFIFO_SkippedKeys(t *testing.T) {
	ctx := context.Background()
	s, _, clk := openMaintenanceTestStore(t, 3101, 0)
	defer s.Close()
	now := clk.NowMS()

	// Segment 1 (flushed to 0x11 disk) + Segment 2 (in RAM staging slab).
	diskItems := []ColdItem{
		makeTestItem(1, PointerHashFromUint64(100), now+10, now, 10, 128),
		makeTestItem(2, PointerHashFromUint64(100), now+20, now, 11, 128),
		makeTestItem(3, PointerHashFromUint64(100), now+30, now, 12, 128),
	}
	diskItems[1].LastMutLSN = 25 // mutated copy
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(100), LaneNormal, false, diskItems); err != nil {
		t.Fatalf("AppendFIFO disk: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}

	ramItems := []ColdItem{
		makeTestItem(4, PointerHashFromUint64(100), now+40, now, 30, 128),
		makeTestItem(5, PointerHashFromUint64(100), now+50, now, 31, 128),
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(100), LaneNormal, false, ramItems); err != nil {
		t.Fatalf("AppendFIFO ram: %v", err)
	}

	dead := map[ItemKey]bool{
		diskItems[0].ItemIDHash: true,
		diskItems[1].ItemIDHash: true,
		ramItems[0].ItemIDHash:  true,
	}

	var popped []ColdItem
	ps, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(100), LaneNormal, 10, 0, func(it *ColdItem) bool {
		return dead[it.ItemIDHash]
	}, &popped)
	if err != nil {
		t.Fatalf("PopFIFO: %v", err)
	}
	if ps.ItemsPopped != 2 || ps.ItemsSkipped != 3 || !ps.ColdEmpty {
		t.Fatalf("PopStats = %+v, want popped=2 skipped=3 empty=true", ps)
	}
	if len(ps.SkippedKeys) != 3 {
		t.Fatalf("len(SkippedKeys) = %d, want 3", len(ps.SkippedKeys))
	}
	if ps.SkippedKeys[0].ItemIDHash != diskItems[0].ItemIDHash || ps.SkippedKeys[0].LastMutLSN != 10 {
		t.Fatalf("SkippedKeys[0] = %+v", ps.SkippedKeys[0])
	}
	if ps.SkippedKeys[1].ItemIDHash != diskItems[1].ItemIDHash || ps.SkippedKeys[1].LastMutLSN != 25 {
		t.Fatalf("SkippedKeys[1] = %+v, want LastMutLSN=25", ps.SkippedKeys[1])
	}
	if ps.SkippedKeys[2].ItemIDHash != ramItems[0].ItemIDHash || ps.SkippedKeys[2].LastMutLSN != 30 {
		t.Fatalf("SkippedKeys[2] = %+v", ps.SkippedKeys[2])
	}
}

func TestTrimDeadHead_MixedAndFullDrainAndOutsideLock(t *testing.T) {
	ctx := context.Background()
	// Small PromoteThresholdBytes to force 0x10 dedicated block promotion on ptr 200.
	s, _, clk := openMaintenanceTestStore(t, 3102, 2048)
	defer s.Close()
	now := clk.NowMS()

	// 1. 0x11 shared block + RAM staging slab for ptr 100 (LaneNormal):
	//    Disk: [dead1, dead2, live3, dead4] -> TrimDeadHead must trim ONLY [dead1, dead2] and stop at live3!
	disk11 := []ColdItem{
		makeTestItem(1, PointerHashFromUint64(100), now+100, now, 1, 128),
		makeTestItem(2, PointerHashFromUint64(100), now+200, now, 2, 128),
		makeTestItem(3, PointerHashFromUint64(100), now+300, now, 3, 128),
		makeTestItem(4, PointerHashFromUint64(100), now+400, now, 4, 128),
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(100), LaneNormal, false, disk11); err != nil {
		t.Fatalf("AppendFIFO 100 disk: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	ram11 := []ColdItem{
		makeTestItem(5, PointerHashFromUint64(100), now+500, now, 5, 128),
		makeTestItem(6, PointerHashFromUint64(100), now+600, now, 6, 128),
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(100), LaneNormal, false, ram11); err != nil {
		t.Fatalf("AppendFIFO 100 ram: %v", err)
	}

	dead := map[ItemKey]bool{
		disk11[0].ItemIDHash: true,
		disk11[1].ItemIDHash: true,
		disk11[3].ItemIDHash: true,
		ram11[0].ItemIDHash:  true,
		ram11[1].ItemIDHash:  true,
	}

	// Verify isDead runs strictly outside s.mu by calling ColdWatermarkMS inside isDead.
	callbackCalled := 0
	ts, err := s.TrimDeadHead(ctx, 1, PointerHashFromUint64(100), LaneNormal, 100, func(it *ColdItem) bool {
		callbackCalled++
		_ = s.ColdWatermarkMS(1, PointerHashFromUint64(100), LaneNormal)
		return dead[it.ItemIDHash]
	})
	if err != nil {
		t.Fatalf("TrimDeadHead mixed: %v", err)
	}
	if callbackCalled != 3 {
		t.Fatalf("expected 3 isDead evaluations (2 dead + 1 live stop), got %d", callbackCalled)
	}
	if ts.ItemsTrimmed != 2 || ts.BlocksFreed != 0 || ts.ColdEmpty {
		t.Fatalf("TrimStats mixed = %+v, want trimmed=2 freed=0 empty=false", ts)
	}
	if ts.NewWatermarkMS != now+300 {
		t.Fatalf("NewWatermarkMS = %d, want %d", ts.NewWatermarkMS, now+300)
	}
	if len(ts.TrimmedKeys) != 2 || ts.TrimmedKeys[0].ItemIDHash != disk11[0].ItemIDHash || ts.TrimmedKeys[1].ItemIDHash != disk11[1].ItemIDHash {
		t.Fatalf("TrimmedKeys = %+v", ts.TrimmedKeys)
	}

	// Now mark live3 dead as well -> TrimDeadHead trims remaining 2 disk items (freeing 0x11 block!) + 2 RAM staging items.
	dead[disk11[2].ItemIDHash] = true
	ts2, err := s.TrimDeadHead(ctx, 1, PointerHashFromUint64(100), LaneNormal, 100, func(it *ColdItem) bool {
		return dead[it.ItemIDHash]
	})
	if err != nil {
		t.Fatalf("TrimDeadHead full drain: %v", err)
	}
	if ts2.ItemsTrimmed != 4 || ts2.BlocksFreed != 1 || !ts2.ColdEmpty || ts2.NewWatermarkMS != EmptyWatermarkMS {
		t.Fatalf("TrimStats full drain = %+v, want trimmed=4 freed=1 empty=true", ts2)
	}

	// 2. 0x10 dedicated block for ptr 200: promote and flush, then trim in two bounded batches.
	var dedItems []ColdItem
	for i := 0; i < 12; i++ {
		dedItems = append(dedItems, makeTestItem(uint64(100+i), PointerHashFromUint64(200), now+int64(i*10), now, uint64(100+i), 512))
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(200), LaneNormal, false, dedItems); err != nil {
		t.Fatalf("AppendFIFO 200: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo 200: %v", err)
	}
	if st := s.Stats(); st.DedicatedBlocks == 0 {
		t.Fatalf("expected dedicated 0x10 block for ptr 200, stats=%+v", st)
	}

	// Trim first 5 items with maxItems=5.
	tsDed1, err := s.TrimDeadHead(ctx, 1, PointerHashFromUint64(200), LaneNormal, 5, func(*ColdItem) bool { return true })
	if err != nil {
		t.Fatalf("TrimDeadHead 0x10 batch 1: %v", err)
	}
	if tsDed1.ItemsTrimmed != 5 || tsDed1.ColdEmpty {
		t.Fatalf("tsDed1 = %+v, want trimmed=5 empty=false", tsDed1)
	}

	// Trim remaining 7 items -> frees all remaining blocks for ptr 200.
	tsDed2, err := s.TrimDeadHead(ctx, 1, PointerHashFromUint64(200), LaneNormal, 100, func(*ColdItem) bool { return true })
	if err != nil {
		t.Fatalf("TrimDeadHead 0x10 batch 2: %v", err)
	}
	if tsDed2.ItemsTrimmed != 7 || tsDed2.BlocksFreed < 1 || !tsDed2.ColdEmpty {
		t.Fatalf("tsDed2 = %+v, want trimmed=7 freed>=1 empty=true", tsDed2)
	}

	// 3. LanePriority: out-of-order segments; trim stops at earliest live AtMS across segments.
	pSeg1 := []ColdItem{
		makeTestItem(301, PointerHashFromUint64(300), now+100, now, 301, 128), // dead
		makeTestItem(302, PointerHashFromUint64(300), now+500, now, 302, 128), // dead, but after live now+200 in staging
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(300), LanePriority, false, pSeg1); err != nil {
		t.Fatalf("AppendFIFO prio seg1: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo prio: %v", err)
	}
	pStaging := []ColdItem{
		makeTestItem(303, PointerHashFromUint64(300), now+200, now, 303, 128), // LIVE!
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(300), LanePriority, false, pStaging); err != nil {
		t.Fatalf("AppendFIFO prio staging: %v", err)
	}
	tsPrio, err := s.TrimDeadHead(ctx, 1, PointerHashFromUint64(300), LanePriority, 100, func(it *ColdItem) bool {
		return it.ItemIDHash != pStaging[0].ItemIDHash
	})
	if err != nil {
		t.Fatalf("TrimDeadHead LanePriority: %v", err)
	}
	if tsPrio.ItemsTrimmed != 1 || tsPrio.NewWatermarkMS != now+200 || tsPrio.ColdEmpty {
		t.Fatalf("tsPrio = %+v, want trimmed=1 watermark=%d empty=false", tsPrio, now+200)
	}
}

func TestAdvanceWheelWithStats_And_TrimDeadWheel(t *testing.T) {
	ctx := context.Background()
	s, _, clk := openMaintenanceTestStore(t, 3103, 0)
	defer s.Close()
	now := clk.NowMS()

	// Part A: AdvanceWheelWithStats tracks SkippedByPtr + SkippedKeys across cascade (L2->L1) and promoteDue (L1/L0).
	l2DeadPtr1 := makeTestItem(1, PointerHashFromUint64(11), now+2*3600*1000, now, 1, 128)
	l2LivePtr2 := makeTestItem(2, PointerHashFromUint64(22), now+2*3600*1000+500, now, 2, 128)
	l0DeadPtr1 := makeTestItem(3, PointerHashFromUint64(11), now+10*1000, now, 3, 128)
	l0DeadPtr2 := makeTestItem(4, PointerHashFromUint64(22), now+10*1000+100, now, 4, 128)
	l0LivePtr1 := makeTestItem(5, PointerHashFromUint64(11), now+10*1000+200, now, 5, 128)

	if _, err := s.PutFuture(1, []ColdItem{l2DeadPtr1, l2LivePtr2, l0DeadPtr1, l0DeadPtr2}); err != nil {
		t.Fatalf("PutFuture disk: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	// Put one more item in RAM staging slab (also dead) to test staging path.
	l0RamDeadPtr2 := makeTestItem(6, PointerHashFromUint64(22), now+15*1000, now, 6, 128)
	if _, err := s.PutFuture(1, []ColdItem{l0LivePtr1, l0RamDeadPtr2}); err != nil {
		t.Fatalf("PutFuture ram: %v", err)
	}

	deadSet := map[ItemKey]bool{
		l2DeadPtr1.ItemIDHash:    true,
		l0DeadPtr1.ItemIDHash:    true,
		l0DeadPtr2.ItemIDHash:    true,
		l0RamDeadPtr2.ItemIDHash: true,
	}
	var due []ColdItem
	advStats, err := s.AdvanceWheelWithStats(ctx, 1, now+3*3600*1000, CascadeBudget{MaxItems: 100}, func(it *ColdItem) bool {
		return deadSet[it.ItemIDHash]
	}, func(batch []ColdItem, _ bool) error {
		due = append(due, batch...)
		return nil
	})
	if err != nil {
		t.Fatalf("AdvanceWheelWithStats: %v", err)
	}
	if advStats.Promoted != 2 || len(due) != 2 {
		t.Fatalf("Promoted=%d len(due)=%d, want 2", advStats.Promoted, len(due))
	}
	if advStats.Skipped != 4 || len(advStats.SkippedKeys) != 4 {
		t.Fatalf("Skipped=%d len(SkippedKeys)=%d, want 4", advStats.Skipped, len(advStats.SkippedKeys))
	}
	if advStats.SkippedByPtr[PointerHashFromUint64(11)] != 2 || advStats.SkippedByPtr[PointerHashFromUint64(22)] != 2 {
		t.Fatalf("SkippedByPtr = %+v, want {11:2, 22:2}", advStats.SkippedByPtr)
	}

	// Part B: TrimDeadWheel trims buckets <= maxBucketTimeSec, stops at live items,
	// leaves future buckets untouched, and frees fully dead blocks.
	b1Sec := floorDivInt64(now+10_000, 1000)
	b2Sec := floorDivInt64(now+20_000, 1000)
	b3Sec := floorDivInt64(now+50_000, 1000)

	wB1Dead := makeTestItem(10, PointerHashFromUint64(50), b1Sec*1000+100, now, 10, 128)
	wB1Live := makeTestItem(11, PointerHashFromUint64(50), b1Sec*1000+200, now, 11, 128)
	wB2Dead1 := makeTestItem(12, PointerHashFromUint64(51), b2Sec*1000+100, now, 12, 128)
	wB2Dead2 := makeTestItem(13, PointerHashFromUint64(50), b2Sec*1000+200, now, 13, 128)
	wB3DeadFuture := makeTestItem(14, PointerHashFromUint64(51), b3Sec*1000+100, now, 14, 128) // bucket > maxBucketTimeSec

	if _, err := s.PutFuture(1, []ColdItem{wB1Dead, wB1Live, wB2Dead1, wB2Dead2, wB3DeadFuture}); err != nil {
		t.Fatalf("PutFuture trim: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo trim: %v", err)
	}

	trimDead := map[ItemKey]bool{
		wB1Dead.ItemIDHash:       true,
		wB2Dead1.ItemIDHash:      true,
		wB2Dead2.ItemIDHash:      true,
		wB3DeadFuture.ItemIDHash: true,
	}

	tw, err := s.TrimDeadWheel(ctx, 1, b2Sec, CascadeBudget{MaxItems: 100}, func(it *ColdItem) bool {
		// Must be callable outside s.mu without deadlock/lockrank failure.
		_ = s.Stats()
		return trimDead[it.ItemIDHash]
	})
	if err != nil {
		t.Fatalf("TrimDeadWheel: %v", err)
	}
	// b1 trims wB1Dead and stops at wB1Live; b2 trims both wB2Dead1 and wB2Dead2; b3 is > b2Sec so skipped.
	if tw.ItemsTrimmed != 3 || len(tw.TrimmedKeys) != 3 {
		t.Fatalf("TrimWheelStats = %+v, want 3 trimmed", tw)
	}
	if tw.TrimmedByPtr[PointerHashFromUint64(50)] != 2 || tw.TrimmedByPtr[PointerHashFromUint64(51)] != 1 {
		t.Fatalf("TrimmedByPtr = %+v, want {50:2, 51:1}", tw.TrimmedByPtr)
	}

	// Verify wB1Live and wB3DeadFuture are still in the wheel.
	rem50, err := s.PeekWheel(ctx, 1, PointerHashFromUint64(50), 0, 0, 10, nil)
	if err != nil {
		t.Fatalf("PeekWheel 50: %v", err)
	}
	if len(rem50) != 1 || rem50[0].ItemIDHash != wB1Live.ItemIDHash {
		t.Fatalf("expected only wB1Live remaining for ptr 50, got %+v", rem50)
	}
	rem51, err := s.PeekWheel(ctx, 1, PointerHashFromUint64(51), 0, 0, 10, nil)
	if err != nil {
		t.Fatalf("PeekWheel 51: %v", err)
	}
	if len(rem51) != 1 || rem51[0].ItemIDHash != wB3DeadFuture.ItemIDHash {
		t.Fatalf("expected only wB3DeadFuture remaining for ptr 51, got %+v", rem51)
	}
}

func TestDefragStepItems_Wheel0x12_And_MaxDeadLSNScrub(t *testing.T) {
	ctx := context.Background()
	// Small PromoteThresholdBytes so wheel bucket promotes to 0x12 dedicated block quickly.
	s, _, clk := openMaintenanceTestStore(t, 3104, 2048)
	defer s.Close()
	now := clk.NowMS()

	// 1. Create a sealed 0x12 wheel block with 10 items (2 pointers) where 9 are dead (via stale LastMutLSN / cancel).
	futureAt := now + 2*3600*1000 // L2 bucket
	var wheelItems []ColdItem
	for i := 0; i < 10; i++ {
		ptr := PointerHashFromUint64(700)
		if i%2 == 1 {
			ptr = PointerHashFromUint64(701)
		}
		it := makeTestItem(uint64(10+i), ptr, futureAt+int64(i*100), now, uint64(10+i), 512)
		if i == 0 {
			it.LastMutLSN = 10 // stale copy; live version would have higher LastMutLSN
		}
		wheelItems = append(wheelItems, it)
	}
	if _, err := s.PutFuture(1, wheelItems); err != nil {
		t.Fatalf("PutFuture 0x12: %v", err)
	}
	// Force-seal the 0x12 dedicated block via flushDedicatedLocked under s.mu (or FlushUpTo + seal).
	s.mu.Lock()
	for _, wb := range s.wheel {
		if wb.dedicated != nil {
			if err := s.flushDedicatedLocked(wb.dedicated, true); err != nil {
				s.mu.Unlock()
				t.Fatalf("seal 0x12: %v", err)
			}
		}
	}
	s.mu.Unlock()
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo 0x12: %v", err)
	}

	if st := s.Stats(); st.WheelBlocks == 0 {
		t.Fatalf("expected sealed 0x12 wheel block, stats=%+v", st)
	}

	// The block has LiveItems == TotalItems, so ONLY opts.MaxDeadLSN triggers
	// scrubbing of the 0x12 block!
	liveWheelHash := wheelItems[9].ItemIDHash
	isDead := func(it *ColdItem) bool {
		return it.ItemIDHash != liveWheelHash
	}

	// First verify: if nothing is dead (all survive), scrub does NOT rewrite or reclaim!
	noOpStats, err := s.DefragStepItems(ctx, DefragOptions{
		NowMS:          now,
		MaxDeadLSN:     100,
		MaxScrubBlocks: 4,
	}, func(*ColdItem) bool { return false })
	if err != nil {
		t.Fatalf("DefragStepItems noop scrub: %v", err)
	}
	if noOpStats.BlocksReclaimed != 0 || len(noOpStats.DroppedKeys) != 0 {
		t.Fatalf("expected noop scrub when all survive, got %+v", noOpStats)
	}

	// Seal the active 0x11 shared block as well so both the 0x11 prefix and the
	// 0x12 dedicated wheel block are sealed scrub candidates.
	s.mu.Lock()
	var activeWriters []*sharedBlockWriter
	for _, w := range s.activeSharedFIFO {
		activeWriters = append(activeWriters, w)
	}
	for _, w := range s.activeSharedWheel {
		activeWriters = append(activeWriters, w)
	}
	for _, w := range activeWriters {
		if err := s.sealSharedWriterLocked(w); err != nil {
			s.mu.Unlock()
			t.Fatalf("seal active shared: %v", err)
		}
	}
	s.mu.Unlock()

	// Now scrub with isDead rejecting all items except wheelItems[9] (survivor in 0x12 -> compacted!).
	ds, err := s.DefragStepItems(ctx, DefragOptions{
		NowMS:          now,
		MaxDeadLSN:     50,
		MaxScrubBlocks: 4,
	}, isDead)
	if err != nil {
		t.Fatalf("DefragStepItems 0x12 scrub: %v", err)
	}
	if ds.BlocksReclaimed != 2 {
		t.Fatalf("expected 2 blocks reclaimed (0x11 + 0x12), got %+v", ds)
	}
	if len(ds.DroppedKeys) != 9 || ds.DroppedWheelByPtr[PointerHashFromUint64(700)] != 5 || ds.DroppedWheelByPtr[PointerHashFromUint64(701)] != 4 {
		t.Fatalf("expected 9 dropped wheel items (700:5, 701:4), got %+v", ds)
	}

	// Verify the single surviving wheel item is still readable via PeekWheel & AdvanceWheel!
	peeked, err := s.PeekWheel(ctx, 1, PointerHashFromUint64(701), 0, 0, 10, nil)
	if err != nil {
		t.Fatalf("PeekWheel after 0x12 defrag: %v", err)
	}
	if len(peeked) != 1 || peeked[0].ItemIDHash != liveWheelHash {
		t.Fatalf("expected surviving wheel item after 0x12 compaction, got %+v", peeked)
	}

	// 1b. Test 0x12 -> 0x12 compaction (surviving bytes > SharedSlotPayloadCap so
	// writeCompactedDedicatedBlockLocked produces a fresh 0x12 BlockTypeWheelBucket).
	futureAt2 := now + 5*3600*1000
	var largeWheel []ColdItem
	for i := 0; i < 5; i++ {
		// Item 0 promotes bucket past 2048B threshold via staging -> 0x11;
		// items 1..4 (32 KiB each) land in 0x12. Dropping item 1 leaves 3×32 KiB = 96 KiB > SharedSlotPayloadCap.
		largeWheel = append(largeWheel, makeTestItem(uint64(500+i), PointerHashFromUint64(702), futureAt2+int64(i*10), now, uint64(500+i), 32*1024))
	}
	if _, err := s.PutFuture(1, largeWheel); err != nil {
		t.Fatalf("PutFuture large 0x12: %v", err)
	}
	s.mu.Lock()
	for _, wb := range s.wheel {
		if wb.dedicated != nil {
			if err := s.flushDedicatedLocked(wb.dedicated, true); err != nil {
				s.mu.Unlock()
				t.Fatalf("seal large 0x12: %v", err)
			}
		}
	}
	s.mu.Unlock()
	dsLarge, err := s.DefragStepItems(ctx, DefragOptions{
		NowMS:          now,
		MaxDeadLSN:     600,
		MaxScrubBlocks: 4,
	}, func(it *ColdItem) bool {
		return it.ItemIDHash == largeWheel[1].ItemIDHash
	})
	if err != nil {
		t.Fatalf("DefragStepItems large 0x12: %v", err)
	}
	if dsLarge.BlocksReclaimed != 1 || dsLarge.DroppedWheelByPtr[PointerHashFromUint64(702)] != 1 {
		t.Fatalf("dsLarge = %+v, want reclaimed=1 dropped[702]=1", dsLarge)
	}
	if st := s.Stats(); st.WheelBlocks != 1 {
		t.Fatalf("expected 1 compacted 0x12 WheelBlock remaining, stats=%+v", st)
	}
	peekedLarge, err := s.PeekWheel(ctx, 1, PointerHashFromUint64(702), 0, 0, 10, nil)
	if err != nil || len(peekedLarge) != 4 {
		t.Fatalf("PeekWheel large 0x12 after compaction: len=%d err=%v, want 4 (1 in 0x11 + 3 in compacted 0x12)", len(peekedLarge), err)
	}

	// 2. Test MaxScrubBlocks bound across 5 sealed 0x10 FIFO blocks on a fresh store
	//    so the 5 blocks are the only scrub candidates (ordered oldest-LSN first).
	s2, _, clk2 := openMaintenanceTestStore(t, 3114, 2048)
	defer s2.Close()
	now2 := clk2.NowMS()
	for b := 0; b < 5; b++ {
		ptr := PointerHashFromUint64(uint64(800 + b))
		var items []ColdItem
		for i := 0; i < 6; i++ {
			items = append(items, makeTestItem(uint64(1000+b*10+i), ptr, now2+int64(i), now2, uint64(1000+b*10+i), 512))
		}
		if _, err := s2.AppendFIFO(1, ptr, LaneNormal, false, items); err != nil {
			t.Fatalf("AppendFIFO block %d: %v", b, err)
		}
		s2.mu.Lock()
		if st := s2.fifos[ptrLaneKey{vshard: 1, ptr: ptr, lane: LaneNormal}]; st != nil && st.dedicated != nil {
			if err := s2.flushDedicatedLocked(st.dedicated, true); err != nil {
				s2.mu.Unlock()
				t.Fatalf("seal 0x10 %d: %v", b, err)
			}
		}
		s2.mu.Unlock()
	}
	if err := s2.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo 0x10s: %v", err)
	}

	// Scrub with MaxScrubBlocks=2 and all items for ptrs 800..804 dead -> must reclaim the oldest 2 blocks (ptr 800 & 801)!
	dsBound, err := s2.DefragStepItems(ctx, DefragOptions{
		NowMS:          now2,
		MaxDeadLSN:     2000,
		MaxScrubBlocks: 2,
	}, func(it *ColdItem) bool {
		return it.PointerHash.Compare(PointerHashFromUint64(800)) >= 0 && it.PointerHash.Compare(PointerHashFromUint64(805)) < 0
	})
	if err != nil {
		t.Fatalf("DefragStepItems bounded: %v", err)
	}
	if dsBound.BlocksReclaimed != 2 {
		t.Fatalf("expected MaxScrubBlocks=2 to reclaim exactly 2 blocks, got %d (%+v)", dsBound.BlocksReclaimed, dsBound)
	}
	if dsBound.DroppedFIFOByPtr[PointerHashFromUint64(800)] == 0 || dsBound.DroppedFIFOByPtr[PointerHashFromUint64(801)] == 0 || len(dsBound.DroppedFIFOByPtr) != 2 {
		t.Fatalf("expected oldest 2 pointers (800, 801) scrubbed, got %+v", dsBound.DroppedFIFOByPtr)
	}
	if len(dsBound.DroppedKeys) == 0 {
		t.Fatalf("expected DroppedKeys populated, got %+v", dsBound)
	}
}

func TestPeekWheel_AllLevelsAndRangeAndOrdering(t *testing.T) {
	ctx := context.Background()
	s, _, clk := openMaintenanceTestStore(t, 3105, 0)
	defer s.Close()
	now := clk.NowMS()

	// Insert items for ptr=42 (and distractor ptr=99) across L0, L1, L2, L3!
	l0 := makeTestItem(1, PointerHashFromUint64(42), now+10*1000, now, 1, 128)             // L0 (+10s)
	l1 := makeTestItem(2, PointerHashFromUint64(42), now+5*60*1000, now, 2, 128)           // L1 (+5m)
	l2 := makeTestItem(3, PointerHashFromUint64(42), now+2*3600*1000, now, 3, 128)         // L2 (+2h)
	l3 := makeTestItem(4, PointerHashFromUint64(42), now+2*86400*1000, now, 4, 128)        // L3 (+2d)
	other := makeTestItem(5, PointerHashFromUint64(99), now+10*1000, now, 5, 128)          // different ptr
	canceled := makeTestItem(6, PointerHashFromUint64(42), now+20*1000, now, 6, 128)       // L0 canceled
	l0TieA := makeTestItem(7, PointerHashFromUint64(42), now+10*1000, now, 7, 128)         // tie AtMS with l0 (ItemIDHash 7 > 1)
	l0Ram := makeTestItem(8, PointerHashFromUint64(42), now+30*1000, now, 8, 128)          // stays in RAM staging

	if _, err := s.PutFuture(1, []ColdItem{l3, l2, l1, l0, other, canceled, l0TieA}); err != nil {
		t.Fatalf("PutFuture disk: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	if _, err := s.PutFuture(1, []ColdItem{l0Ram}); err != nil {
		t.Fatalf("PutFuture ram: %v", err)
	}

	// Unbounded PeekWheel: all 6 live items for ptr 42 in strict (AtMS, ItemIDHash) order.
	got, err := s.PeekWheel(ctx, 1, PointerHashFromUint64(42), 0, 0, 10, func(it ColdItem) bool {
		// Must run outside s.mu.
		_ = s.Stats()
		return it.ItemIDHash == canceled.ItemIDHash
	})
	if err != nil {
		t.Fatalf("PeekWheel all: %v", err)
	}
	wantOrder := []ItemKey{
		l0.ItemIDHash,
		l0TieA.ItemIDHash,
		l0Ram.ItemIDHash,
		l1.ItemIDHash,
		l2.ItemIDHash,
		l3.ItemIDHash,
	}
	if len(got) != len(wantOrder) {
		t.Fatalf("PeekWheel got %d items, want %d", len(got), len(wantOrder))
	}
	for i, wantHash := range wantOrder {
		if got[i].ItemIDHash != wantHash {
			t.Fatalf("got[%d].ItemIDHash = %s, want %s", i, got[i].ItemIDHash, wantHash)
		}
	}

	// Range-bounded PeekWheel: [now+25s, now+3h] -> only l0Ram, l1, l2.
	ranged, err := s.PeekWheel(ctx, 1, PointerHashFromUint64(42), now+25*1000, now+3*3600*1000, 10, nil)
	if err != nil {
		t.Fatalf("PeekWheel ranged: %v", err)
	}
	if len(ranged) != 3 ||
		ranged[0].ItemIDHash != l0Ram.ItemIDHash ||
		ranged[1].ItemIDHash != l1.ItemIDHash ||
		ranged[2].ItemIDHash != l2.ItemIDHash {
		t.Fatalf("PeekWheel ranged = %+v", ranged)
	}

	// maxItems cap=2: returns earliest 2 items (l0, l0TieA) even when higher-level buckets exist.
	capped, err := s.PeekWheel(ctx, 1, PointerHashFromUint64(42), 0, 0, 2, func(it ColdItem) bool {
		return it.ItemIDHash == canceled.ItemIDHash
	})
	if err != nil {
		t.Fatalf("PeekWheel capped: %v", err)
	}
	if len(capped) != 2 || capped[0].ItemIDHash != l0.ItemIDHash || capped[1].ItemIDHash != l0TieA.ItemIDHash {
		t.Fatalf("PeekWheel capped = %+v", capped)
	}

	// Verify PeekWheel never advanced read cursors: AdvanceWheel still promotes all 7 non-canceled items (including ptr=99).
	var promoted []ColdItem
	pCount, skCount, err := s.AdvanceWheel(ctx, 1, now+3*86400*1000, CascadeBudget{MaxItems: 100}, func(it *ColdItem) bool {
		return it.ItemIDHash == canceled.ItemIDHash
	}, func(batch []ColdItem, _ bool) error {
		promoted = append(promoted, batch...)
		return nil
	})
	if err != nil {
		t.Fatalf("AdvanceWheel after PeekWheel: %v", err)
	}
	if pCount != 7 || skCount != 1 || len(promoted) != 7 {
		t.Fatalf("AdvanceWheel after PeekWheel: promoted=%d skipped=%d, want 7, 1", pCount, skCount)
	}
}

func TestMinLiveSegmentLSN_And_FIFOPointerSummaries_AcrossRecovery(t *testing.T) {
	ctx := context.Background()
	s, fs, clk := openMaintenanceTestStore(t, 3106, 0)
	now := clk.NowMS()

	if got := s.MinLiveSegmentLSN(1); got != 0 {
		t.Fatalf("empty MinLiveSegmentLSN = %d, want 0", got)
	}
	if sums := s.FIFOPointerSummaries(1); len(sums) != 0 {
		t.Fatalf("empty FIFOPointerSummaries = %+v, want empty", sums)
	}

	// Ptr 30: Priority only (LSN 50, AtMS now+500).
	// Ptr 10: Normal (LSN 20..21, AtMS now+1000..now+2000) + Priority (LSN 30, AtMS now+200).
	// Ptr 20: Normal only (LSN 15 -> flushed then drained; LSN 40 stays live).
	// Wheel: LSN 12 (minimum across entire vshard!).
	p20Old := makeTestItem(1, PointerHashFromUint64(20), now+100, now, 15, 128)
	p10Norm := []ColdItem{
		makeTestItem(2, PointerHashFromUint64(10), now+1000, now, 20, 128),
		makeTestItem(3, PointerHashFromUint64(10), now+2000, now, 21, 128),
	}
	p10Prio := makeTestItem(4, PointerHashFromUint64(10), now+200, now, 30, 128)
	p20Live := makeTestItem(5, PointerHashFromUint64(20), now+3000, now, 40, 128)
	p30Prio := makeTestItem(6, PointerHashFromUint64(30), now+500, now, 50, 128)
	wMin := makeTestItem(7, PointerHashFromUint64(99), now+120*1000, now, 12, 128)

	if _, err := s.AppendFIFO(1, PointerHashFromUint64(20), LaneNormal, false, []ColdItem{p20Old}); err != nil {
		t.Fatalf("AppendFIFO p20Old: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo 1: %v", err)
	}
	// Pop p20Old so its slot in the shared 0x11 block is retired while the block stays live!
	var popped []ColdItem
	if _, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(20), LaneNormal, 1, 0, nil, &popped); err != nil {
		t.Fatalf("PopFIFO p20Old: %v", err)
	}

	if _, err := s.AppendFIFO(1, PointerHashFromUint64(10), LaneNormal, false, p10Norm); err != nil {
		t.Fatalf("AppendFIFO p10Norm: %v", err)
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(10), LanePriority, false, []ColdItem{p10Prio}); err != nil {
		t.Fatalf("AppendFIFO p10Prio: %v", err)
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(20), LaneNormal, false, []ColdItem{p20Live}); err != nil {
		t.Fatalf("AppendFIFO p20Live: %v", err)
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(30), LanePriority, false, []ColdItem{p30Prio}); err != nil {
		t.Fatalf("AppendFIFO p30Prio: %v", err)
	}
	if _, err := s.PutFuture(1, []ColdItem{wMin}); err != nil {
		t.Fatalf("PutFuture wMin: %v", err)
	}

	// Before flush (in RAM staging slabs): MinLiveSegmentLSN must be 12 (from wheel staging).
	if got := s.MinLiveSegmentLSN(1); got != 12 {
		t.Fatalf("MinLiveSegmentLSN (RAM) = %d, want 12", got)
	}

	verifySummaries := func(label string, st *ODirectFIFOWheelStore) {
		t.Helper()
		sums := st.FIFOPointerSummaries(1)
		if len(sums) != 3 {
			t.Fatalf("%s: len(FIFOPointerSummaries) = %d, want 3 (%+v)", label, len(sums), sums)
		}
		// Sorted by PointerHash: 10, 20, 30.
		if sums[0].PointerHash != PointerHashFromUint64(10) || sums[0].UnconsumedCount != 3 || sums[0].MinAtMS != now+200 || sums[0].LaneNormalMaxAtMS != now+2000 {
			t.Fatalf("%s: sums[0] = %+v", label, sums[0])
		}
		if sums[1].PointerHash != PointerHashFromUint64(20) || sums[1].UnconsumedCount != 1 || sums[1].MinAtMS != now+3000 || sums[1].LaneNormalMaxAtMS != now+3000 {
			t.Fatalf("%s: sums[1] = %+v", label, sums[1])
		}
		if sums[2].PointerHash != PointerHashFromUint64(30) || sums[2].UnconsumedCount != 1 || sums[2].MinAtMS != now+500 || sums[2].LaneNormalMaxAtMS != math.MinInt64 {
			t.Fatalf("%s: sums[2] = %+v", label, sums[2])
		}
	}
	verifySummaries("pre-flush", s)

	// Flush, checkpoint, close, reopen, and Recover!
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo 2: %v", err)
	}
	if err := s.WriteCheckpoint(ctx, 1, CheckpointData{CheckpointLSN: 50, PersistedCommitLSN: 50}); err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}
	if got := s.MinLiveSegmentLSN(1); got != 12 {
		t.Fatalf("MinLiveSegmentLSN (flushed) = %d, want 12", got)
	}
	verifySummaries("flushed", s)

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s2, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer s2.Close()
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if got := s2.MinLiveSegmentLSN(1); got != 12 {
		t.Fatalf("MinLiveSegmentLSN (recovered) = %d, want 12", got)
	}
	verifySummaries("recovered", s2)

	// Drain wMin from wheel -> MinLiveSegmentLSN must advance to 20 (NOT 15, because p20Old slot was retired!).
	if _, _, err := s2.AdvanceWheel(ctx, 1, now+200*1000, CascadeBudget{MaxItems: 100}, nil, func([]ColdItem, bool) error { return nil }); err != nil {
		t.Fatalf("AdvanceWheel drain wMin: %v", err)
	}
	if got := s2.MinLiveSegmentLSN(1); got != 20 {
		t.Fatalf("MinLiveSegmentLSN after wheel drain = %d, want 20", got)
	}
}

func TestMetadataLeakRegression_ParkedPopAndWheelWatermarks(t *testing.T) {
	ctx := context.Background()
	s, fs, clk := openMaintenanceTestStore(t, 3107, 0)
	now := clk.NowMS()

	// 1. parkedPtrs: 200 transient unparked pointers + park/unpark cycle -> 0 entries in parkedPtrs!
	const numTransient = 200
	for i := 1; i <= numTransient; i++ {
		ptr := PointerHashFromUint64(uint64(i))
		it := makeTestItem(uint64(i), ptr, now+int64(i), now, uint64(i), 128)
		if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, []ColdItem{it}); err != nil {
			t.Fatalf("AppendFIFO %d: %v", i, err)
		}
	}
	s.SetPointerParked(1, PointerHashFromUint64(9999), true)
	s.SetPointerParked(1, PointerHashFromUint64(9999), false)
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo FIFO: %v", err)
	}

	// Drain all 200 transient FIFO pointers.
	for i := 1; i <= numTransient; i++ {
		var dst []ColdItem
		ps, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(uint64(i)), LaneNormal, 10, 0, nil, &dst)
		if err != nil || !ps.ColdEmpty || len(dst) != 1 {
			t.Fatalf("PopFIFO %d: ps=%+v len=%d err=%v", i, ps, len(dst), err)
		}
	}

	// 2. wheelSeqWatermarks: 200 transient wheel buckets flushed to disk, then drained via AdvanceWheel.
	for i := 1; i <= numTransient; i++ {
		it := makeTestItem(uint64(1000+i), PointerHashFromUint64(uint64(i)), now+int64(i)*1000, now, uint64(1000+i), 128)
		if _, err := s.PutFuture(1, []ColdItem{it}); err != nil {
			t.Fatalf("PutFuture %d: %v", i, err)
		}
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo wheel: %v", err)
	}
	if _, _, err := s.AdvanceWheel(ctx, 1, now+int64(numTransient+10)*1000, CascadeBudget{MaxItems: 1000}, nil, func([]ColdItem, bool) error { return nil }); err != nil {
		t.Fatalf("AdvanceWheel: %v", err)
	}

	// Commit a checkpoint so all drained 0x11 blocks physically recycle.
	if err := s.WriteCheckpoint(ctx, 1, CheckpointData{
		CheckpointLSN:      2000,
		PersistedCommitLSN: 2000,
		Payload:            []byte("drained"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}

	s.mu.Lock()
	parkedLen := len(s.parkedPtrs)
	popWMLen := len(s.popWatermarks)
	popWMEpLen := len(s.popWatermarkBlockEpoch)
	popWMShLen := len(s.popWatermarkSharedEpoch)
	wheelWMLen := len(s.wheelSeqWatermarks)
	wheelWMEpLen := len(s.wheelSeqWatermarkBlockEpoch)
	s.mu.Unlock()

	if parkedLen != 0 {
		t.Fatalf("parkedPtrs leaked %d entries, want 0", parkedLen)
	}
	if popWMLen != 0 || popWMEpLen != 0 || popWMShLen != 0 {
		t.Fatalf("popWatermarks leaked: wm=%d ep=%d sharedEp=%d, want all 0", popWMLen, popWMEpLen, popWMShLen)
	}
	if wheelWMLen != 0 || wheelWMEpLen != 0 {
		t.Fatalf("wheelSeqWatermarks leaked: wm=%d ep=%d, want all 0", wheelWMLen, wheelWMEpLen)
	}

	// 3. Crash-recovery safety after watermark prune:
	//    Re-append to ptr=1 (reusing seqNum=1 at a higher BlockEpoch) and crash
	//    BEFORE writing a new checkpoint! The prior checkpoint still holds
	//    PopOffset{ptr=1, BlockEpoch: oldEpoch, SeqNum: 1, ConsumedIdx: MaxUint32},
	//    which MUST NOT retire our newer post-prune segment on Recover()!
	freshItem := makeTestItem(9001, PointerHashFromUint64(1), now+5000, now, 3001, 256)
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(1), LaneNormal, false, []ColdItem{freshItem}); err != nil {
		t.Fatalf("AppendFIFO post-prune: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo post-prune: %v", err)
	}
	_ = s.Close()
	fs.Crash(sim.PowerLossDropAll)

	s2, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Reopen after post-prune crash: %v", err)
	}
	defer s2.Close()
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover after post-prune crash: %v", err)
	}
	var got []ColdItem
	ps, err := s2.PopFIFO(ctx, 1, PointerHashFromUint64(1), LaneNormal, 10, 0, nil, &got)
	if err != nil {
		t.Fatalf("PopFIFO after post-prune recover: %v", err)
	}
	if len(got) != 1 || !ps.ColdEmpty {
		t.Fatalf("post-prune segment lost on crash recovery! got=%d ps=%+v", len(got), ps)
	}
	assertItemsEqual(t, got[0], freshItem)
}

func TestPopWatermarkRetainedWhileSharedBlockAlive(t *testing.T) {
	ctx := context.Background()
	s, fs, clk := openMaintenanceTestStore(t, 3108, 0)
	now := clk.NowMS()

	// Put ptr=1 (will drain) and ptr=2 (stays live) into the SAME 0x11 shared block.
	it1 := makeTestItem(1, PointerHashFromUint64(1), now+10, now, 1, 128)
	it2 := makeTestItem(2, PointerHashFromUint64(2), now+20, now, 2, 128)
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(1), LaneNormal, false, []ColdItem{it1}); err != nil {
		t.Fatalf("AppendFIFO 1: %v", err)
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(2), LaneNormal, false, []ColdItem{it2}); err != nil {
		t.Fatalf("AppendFIFO 2: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}

	var popped []ColdItem
	if _, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(1), LaneNormal, 10, 0, nil, &popped); err != nil {
		t.Fatalf("PopFIFO 1: %v", err)
	}
	if len(popped) != 1 {
		t.Fatalf("len(popped)=%d, want 1", len(popped))
	}

	// Write checkpoint while ptr=2 keeps the 0x11 block live.
	if err := s.WriteCheckpoint(ctx, 1, CheckpointData{CheckpointLSN: 2, PersistedCommitLSN: 2}); err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}

	// ptr=1's popWatermark MUST still be retained because the 0x11 block is still live!
	s.mu.Lock()
	wm1 := s.popWatermarks[ptrLaneKey{vshard: 1, ptr: PointerHashFromUint64(1), lane: LaneNormal}]
	s.mu.Unlock()
	if wm1 == 0 {
		t.Fatalf("expected popWatermark for ptr=1 to be retained while shared block is live")
	}

	// Crash and recover: ptr=1 MUST NOT resurrect, ptr=2 MUST survive!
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

	var got1, got2 []ColdItem
	ps1, err := s2.PopFIFO(ctx, 1, PointerHashFromUint64(1), LaneNormal, 10, 0, nil, &got1)
	if err != nil || len(got1) != 0 || !ps1.ColdEmpty {
		t.Fatalf("ptr=1 resurrected! got=%d ps=%+v err=%v", len(got1), ps1, err)
	}
	ps2, err := s2.PopFIFO(ctx, 1, PointerHashFromUint64(2), LaneNormal, 10, 0, nil, &got2)
	if err != nil || len(got2) != 1 || !ps2.ColdEmpty {
		t.Fatalf("ptr=2 missing! got=%d ps=%+v err=%v", len(got2), ps2, err)
	}
	assertItemsEqual(t, got2[0], it2)

	// Commit superseding checkpoint -> shared block physically recycles -> ALL watermarks pruned!
	if err := s2.WriteCheckpoint(ctx, 1, CheckpointData{CheckpointLSN: 3, PersistedCommitLSN: 3}); err != nil {
		t.Fatalf("WriteCheckpoint 2: %v", err)
	}
	s2.mu.Lock()
	remWM := len(s2.popWatermarks)
	s2.mu.Unlock()
	if remWM != 0 {
		t.Fatalf("expected 0 popWatermarks after shared block recycled, got %d", remWM)
	}
}
