package coldqueue

import (
	"context"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/sim"
)

func TestWheelPopOffsetPersistedAcrossCheckpointAndRecover(t *testing.T) {
	ctx := context.Background()

	runCase := func(t *testing.T, name string, dedicated bool, mode string) {
		t.Helper()
		promoteThresh := int64(0)
		payloadSize := 128
		if dedicated {
			// Exceed SharedSlotPayloadCap so every item lands directly in a 0x12 dedicated block.
			payloadSize = SharedSlotPayloadCap + 100
		}
		s, fs, clk := openMaintenanceTestStore(t, 4101, promoteThresh)
		now := clk.NowMS()
		const vshard VShardID = 1
		const ptr PointerHash = 777

		// Put 6 items into the same L1 bucket (now + 2 minutes).
		baseAtMS := ((now / 60000) + 2) * 60000
		items := make([]ColdItem, 6)
		for i := range items {
			items[i] = makeTestItem(uint64(100+i), ptr, baseAtMS+int64(i)*100, now, uint64(10+i), payloadSize)
		}
		if _, err := s.PutFuture(vshard, items); err != nil {
			t.Fatalf("%s: PutFuture: %v", name, err)
		}
		if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
			t.Fatalf("%s: FlushUpTo: %v", name, err)
		}

		// Verify block type matches the subtest expectation.
		s.mu.Lock()
		var wheelSeg *coldSegRef
		for wk, wb := range s.wheel {
			if wk.vshard == vshard && len(wb.segs) > 0 {
				wheelSeg = wb.segs[0]
				break
			}
		}
		s.mu.Unlock()
		if wheelSeg == nil {
			t.Fatalf("%s: expected flushed wheel segment", name)
		}
		if dedicated && wheelSeg.blockType != BlockTypeWheelBucket {
			t.Fatalf("%s: expected 0x12 dedicated wheel block, got 0x%x", name, wheelSeg.blockType)
		}
		if !dedicated && wheelSeg.blockType != BlockTypeFIFOSharedSlab {
			t.Fatalf("%s: expected 0x11 shared wheel slot, got 0x%x", name, wheelSeg.blockType)
		}

		// Partially consume the first 2 items via TrimDeadWheel or budgeted AdvanceWheelWithStats.
		var promotedBefore []ColdItem
		switch mode {
		case "trim":
			dead := map[ItemKey]bool{
				items[0].ItemIDHash: true,
				items[1].ItemIDHash: true,
			}
			ts, err := s.TrimDeadWheel(ctx, vshard, (baseAtMS/1000)+120, CascadeBudget{MaxItems: 10}, func(it *ColdItem) bool {
				return dead[it.ItemIDHash]
			})
			if err != nil {
				t.Fatalf("%s: TrimDeadWheel: %v", name, err)
			}
			if ts.ItemsTrimmed != 2 {
				t.Fatalf("%s: TrimDeadWheel ItemsTrimmed=%d, want 2", name, ts.ItemsTrimmed)
			}
		case "advance":
			advStats, err := s.AdvanceWheelWithStats(ctx, vshard, baseAtMS+10000, CascadeBudget{MaxItems: 2}, nil, func(batch []ColdItem, _ bool) error {
				promotedBefore = append(promotedBefore, batch...)
				return nil
			})
			if err != nil {
				t.Fatalf("%s: AdvanceWheelWithStats(budget=2): %v", name, err)
			}
			if advStats.Promoted != 2 || len(promotedBefore) != 2 {
				t.Fatalf("%s: promoted=%d len=%d, want 2", name, advStats.Promoted, len(promotedBefore))
			}
		default:
			t.Fatalf("unknown mode %q", mode)
		}

		if st := s.Stats(); st.LiveItems != 4 {
			t.Fatalf("%s: pre-checkpoint LiveItems=%d, want 4", name, st.LiveItems)
		}

		// Persist checkpoint and verify WheelPopOffsets was recorded.
		if err := s.WriteCheckpoint(ctx, vshard, CheckpointData{
			CheckpointLSN:      100,
			PersistedCommitLSN: 100,
			Payload:            []byte("wheel-pop-offset"),
		}); err != nil {
			t.Fatalf("%s: WriteCheckpoint: %v", name, err)
		}
		ckpt, ok := s.LatestCheckpoint(vshard)
		if !ok || len(ckpt.WheelPopOffsets) != 1 {
			t.Fatalf("%s: LatestCheckpoint WheelPopOffsets=%+v (ok=%v), want 1 entry", name, ckpt.WheelPopOffsets, ok)
		}
		if ckpt.WheelPopOffsets[0].ConsumedIdx != 2 {
			t.Fatalf("%s: WheelPopOffsets[0].ConsumedIdx=%d, want 2", name, ckpt.WheelPopOffsets[0].ConsumedIdx)
		}

		// Crash and recover into a fresh store instance.
		_ = s.Close()
		fs.Crash(sim.PowerLossDropAll)

		s2, err := Open(Options{FS: fs, Clock: clk, SyncIO: true, PromoteThresholdBytes: promoteThresh})
		if err != nil {
			t.Fatalf("%s: Reopen: %v", name, err)
		}
		defer s2.Close()
		if err := s2.Recover(ctx); err != nil {
			t.Fatalf("%s: Recover: %v", name, err)
		}

		// Verify recovered seg.consumedIdx and BlockMeta.LiveItems.
		s2.mu.Lock()
		var recSeg *coldSegRef
		var recMeta *BlockMeta
		for wk, wb := range s2.wheel {
			if wk.vshard == vshard && len(wb.segs) > 0 {
				recSeg = wb.segs[0]
				recMeta = s2.blocks[recSeg.blockID]
				break
			}
		}
		s2.mu.Unlock()
		if recSeg == nil || recMeta == nil {
			t.Fatalf("%s: recovered wheel segment missing", name)
		}
		if recSeg.consumedIdx != 2 {
			t.Fatalf("%s: recovered seg.consumedIdx=%d, want 2", name, recSeg.consumedIdx)
		}
		if recMeta.LiveItems != 4 {
			t.Fatalf("%s: recovered BlockMeta.LiveItems=%d, want 4", name, recMeta.LiveItems)
		}
		if st := s2.Stats(); st.LiveItems != 4 {
			t.Fatalf("%s: recovered Stats().LiveItems=%d, want 4", name, st.LiveItems)
		}

		// Verify PeekWheel skips items 0..1 and returns only items 2..5.
		peeked, err := s2.PeekWheel(ctx, vshard, ptr, 0, 0, 20, nil)
		if err != nil {
			t.Fatalf("%s: PeekWheel after recover: %v", name, err)
		}
		if len(peeked) != 4 {
			t.Fatalf("%s: PeekWheel len=%d, want 4", name, len(peeked))
		}
		for i := 0; i < 4; i++ {
			assertItemsEqual(t, peeked[i], items[2+i])
		}

		// Verify AdvanceWheelWithStats promotes ONLY items 2..5 (zero re-promotion of 0..1).
		var promotedAfter []ColdItem
		advStats2, err := s2.AdvanceWheelWithStats(ctx, vshard, baseAtMS+10000, CascadeBudget{MaxItems: 20}, nil, func(batch []ColdItem, _ bool) error {
			promotedAfter = append(promotedAfter, batch...)
			return nil
		})
		if err != nil {
			t.Fatalf("%s: AdvanceWheelWithStats after recover: %v", name, err)
		}
		if advStats2.Promoted != 4 || len(promotedAfter) != 4 {
			t.Fatalf("%s: post-recover promoted=%d len=%d, want 4", name, advStats2.Promoted, len(promotedAfter))
		}
		for i := 0; i < 4; i++ {
			assertItemsEqual(t, promotedAfter[i], items[2+i])
		}
		if st := s2.Stats(); st.LiveItems != 0 {
			t.Fatalf("%s: final LiveItems=%d, want 0", name, st.LiveItems)
		}
	}

	t.Run("TrimDeadWheel_SharedSlab", func(t *testing.T) {
		runCase(t, "TrimDeadWheel_SharedSlab", false, "trim")
	})
	t.Run("TrimDeadWheel_Dedicated", func(t *testing.T) {
		runCase(t, "TrimDeadWheel_Dedicated", true, "trim")
	})
	t.Run("BudgetedAdvanceWheel_SharedSlab", func(t *testing.T) {
		runCase(t, "BudgetedAdvanceWheel_SharedSlab", false, "advance")
	})
	t.Run("BudgetedAdvanceWheel_Dedicated", func(t *testing.T) {
		runCase(t, "BudgetedAdvanceWheel_Dedicated", true, "advance")
	})
}

func TestWheelPopOffsetWithFastForwardAcrossRecover(t *testing.T) {
	ctx := context.Background()
	s, fs, clk := openMaintenanceTestStore(t, 4102, 0)
	now := clk.NowMS()
	const vshard VShardID = 1
	const ptr PointerHash = 888

	// Schedule 4 items (> SharedSlotPayloadCap each so all 4 land directly in an
	// L3 0x12 dedicated block) > 25h in the future, all within the same 1-minute
	// bucket so L3->L2->L1 fast-forwards zero-copy.
	dayPlus := ((now / 86400000) + 2) * 86400000
	items := make([]ColdItem, 4)
	for i := range items {
		items[i] = makeTestItem(uint64(200+i), ptr, dayPlus+int64(i)*100, now, uint64(20+i), SharedSlotPayloadCap+100)
	}
	if _, err := s.PutFuture(vshard, items); err != nil {
		t.Fatalf("PutFuture: %v", err)
	}
	if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}

	// Seal the 0x12 block so zero-copy fast-forward triggers.
	s.mu.Lock()
	for _, wb := range s.wheel {
		if wb.dedicated != nil {
			if err := s.flushDedicatedLocked(wb.dedicated, true); err != nil {
				s.mu.Unlock()
				t.Fatalf("seal dedicated: %v", err)
			}
		}
	}
	s.mu.Unlock()

	// Cascade L3->L2->L1 (fast-forward) and promote 1 item via budget=1.
	var firstPromoted []ColdItem
	adv1, err := s.AdvanceWheelWithStats(ctx, vshard, dayPlus+1000, CascadeBudget{MaxItems: 1}, nil, func(batch []ColdItem, _ bool) error {
		firstPromoted = append(firstPromoted, batch...)
		return nil
	})
	if err != nil {
		t.Fatalf("AdvanceWheelWithStats(1): %v", err)
	}
	if adv1.Promoted != 1 || len(firstPromoted) != 1 {
		t.Fatalf("first promoted=%d, want 1", adv1.Promoted)
	}
	if s.Stats().FastForwards == 0 {
		t.Fatalf("expected FastForwards > 0")
	}

	if err := s.WriteCheckpoint(ctx, vshard, CheckpointData{
		CheckpointLSN:      200,
		PersistedCommitLSN: 200,
	}); err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}
	_ = s.Close()
	fs.Crash(sim.PowerLossDropAll)

	s2, err := Open(Options{FS: fs, Clock: clk, SyncIO: true, PromoteThresholdBytes: 256})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer s2.Close()
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	if st := s2.Stats(); st.LiveItems != 3 {
		t.Fatalf("recovered LiveItems=%d, want 3", st.LiveItems)
	}
	var restPromoted []ColdItem
	adv2, err := s2.AdvanceWheelWithStats(ctx, vshard, dayPlus+1000, CascadeBudget{MaxItems: 10}, nil, func(batch []ColdItem, _ bool) error {
		restPromoted = append(restPromoted, batch...)
		return nil
	})
	if err != nil {
		t.Fatalf("AdvanceWheelWithStats(rest): %v", err)
	}
	if adv2.Promoted != 3 || len(restPromoted) != 3 {
		t.Fatalf("rest promoted=%d, want 3", adv2.Promoted)
	}
	for i := 0; i < 3; i++ {
		assertItemsEqual(t, restPromoted[i], items[1+i])
	}
	if st := s2.Stats(); st.LiveItems != 0 {
		t.Fatalf("final LiveItems=%d, want 0", st.LiveItems)
	}
}

func TestPartiallyConsumedFIFOMinAtMSAcrossRecovery(t *testing.T) {
	ctx := context.Background()

	runCase := func(t *testing.T, name string, dedicated bool, lane LaneID) {
		t.Helper()
		promoteThresh := int64(0)
		payloadSize := 128
		if dedicated {
			// Exceed SharedSlotPayloadCap so all 3 items land directly in one 0x10 dedicated block.
			payloadSize = SharedSlotPayloadCap + 100
		}
		s, fs, clk := openMaintenanceTestStore(t, 4103, promoteThresh)
		now := clk.NowMS()
		const vshard VShardID = 1
		const ptr PointerHash = 555

		it0 := makeTestItem(1, ptr, now+1000, now, 1, payloadSize)
		it1 := makeTestItem(2, ptr, now+5000, now, 2, payloadSize)
		it2 := makeTestItem(3, ptr, now+9000, now, 3, payloadSize)
		if _, err := s.AppendFIFO(vshard, ptr, lane, false, []ColdItem{it0, it1, it2}); err != nil {
			t.Fatalf("%s: AppendFIFO: %v", name, err)
		}
		if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
			t.Fatalf("%s: FlushUpTo: %v", name, err)
		}

		// Consume item 0 (AtMS = now+1000); items 1..2 remain with minAtMS = now+5000.
		var popped []ColdItem
		ps, err := s.PopFIFO(ctx, vshard, ptr, lane, 1, 0, nil, &popped)
		if err != nil || len(popped) != 1 {
			t.Fatalf("%s: PopFIFO(1): len=%d ps=%+v err=%v", name, len(popped), ps, err)
		}
		assertItemsEqual(t, popped[0], it0)

		s.mu.Lock()
		stPre := s.fifos[ptrLaneKey{vshard: vshard, ptr: ptr, lane: lane}]
		if stPre == nil || len(stPre.segs) != 1 {
			s.mu.Unlock()
			t.Fatalf("%s: expected 1 live FIFO segment, got %+v", name, stPre)
		}
		segPre := stPre.segs[0]
		gotType, gotConsumed := segPre.blockType, segPre.consumedIdx
		s.mu.Unlock()
		if dedicated && gotType != BlockTypeFIFODedicated {
			t.Fatalf("%s: expected 0x10 dedicated FIFO block, got 0x%x", name, gotType)
		}
		if !dedicated && gotType != BlockTypeFIFOSharedSlab {
			t.Fatalf("%s: expected 0x11 shared FIFO slot, got 0x%x", name, gotType)
		}
		if gotConsumed != 1 {
			t.Fatalf("%s: expected seg.consumedIdx=1, got %d", name, gotConsumed)
		}

		if !(dedicated && lane == LaneNormal) {
			if wm := s.ColdWatermarkMS(vshard, ptr, lane); wm != it1.AtMS {
				t.Fatalf("%s: pre-recover ColdWatermarkMS=%d, want %d", name, wm, it1.AtMS)
			}
			sums := s.FIFOPointerSummaries(vshard)
			if len(sums) != 1 || sums[0].UnconsumedCount != 2 || sums[0].MinAtMS != it1.AtMS {
				t.Fatalf("%s: pre-recover FIFOPointerSummaries=%+v, want count=2 minAtMS=%d", name, sums, it1.AtMS)
			}
		}

		if err := s.WriteCheckpoint(ctx, vshard, CheckpointData{
			CheckpointLSN:      10,
			PersistedCommitLSN: 10,
		}); err != nil {
			t.Fatalf("%s: WriteCheckpoint: %v", name, err)
		}

		_ = s.Close()
		fs.Crash(sim.PowerLossDropAll)

		s2, err := Open(Options{FS: fs, Clock: clk, SyncIO: true, PromoteThresholdBytes: promoteThresh})
		if err != nil {
			t.Fatalf("%s: Reopen: %v", name, err)
		}
		defer s2.Close()
		if err := s2.Recover(ctx); err != nil {
			t.Fatalf("%s: Recover: %v", name, err)
		}

		if wm := s2.ColdWatermarkMS(vshard, ptr, lane); wm != it1.AtMS {
			t.Fatalf("%s: post-recover ColdWatermarkMS=%d, want %d (consumed item 0 had %d)", name, wm, it1.AtMS, it0.AtMS)
		}
		sums2 := s2.FIFOPointerSummaries(vshard)
		if len(sums2) != 1 || sums2[0].UnconsumedCount != 2 || sums2[0].MinAtMS != it1.AtMS {
			t.Fatalf("%s: post-recover FIFOPointerSummaries=%+v, want count=2 minAtMS=%d", name, sums2, it1.AtMS)
		}
	}

	t.Run("SharedSlab_Normal", func(t *testing.T) {
		runCase(t, "SharedSlab_Normal", false, LaneNormal)
	})
	t.Run("Dedicated_Normal", func(t *testing.T) {
		runCase(t, "Dedicated_Normal", true, LaneNormal)
	})
	t.Run("SharedSlab_Priority", func(t *testing.T) {
		runCase(t, "SharedSlab_Priority", false, LanePriority)
	})
	t.Run("Dedicated_Priority", func(t *testing.T) {
		runCase(t, "Dedicated_Priority", true, LanePriority)
	})
}

func TestDropPointerFIFOCleansUpParkedPtrs(t *testing.T) {
	ctx := context.Background()
	s, _, clk := openMaintenanceTestStore(t, 4104, 0)
	defer s.Close()
	now := clk.NowMS()
	const vshard VShardID = 1

	// Case 1: Parked pointer with flushed + staging items dropped via MaxUint64.
	if _, err := s.AppendFIFO(vshard, 101, LaneNormal, true, []ColdItem{
		makeTestItem(1, 101, now+100, now, 1, 128),
	}); err != nil {
		t.Fatalf("AppendFIFO 101: %v", err)
	}
	if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	if _, err := s.AppendFIFO(vshard, 101, LanePriority, true, []ColdItem{
		makeTestItem(2, 101, now+50, now, 2, 128),
	}); err != nil {
		t.Fatalf("AppendFIFO 101 prio: %v", err)
	}

	// Case 2: Parked pointer with partial drop that leaves 1 item -> stays parked,
	// then second drop empties it -> cleaned up from parkedPtrs.
	if _, err := s.AppendFIFO(vshard, 102, LaneNormal, true, []ColdItem{
		makeTestItem(3, 102, now+100, now, 10, 128),
		makeTestItem(4, 102, now+200, now, 20, 128),
	}); err != nil {
		t.Fatalf("AppendFIFO 102: %v", err)
	}

	// Case 3: Parked via SetPointerParked with no FIFO items, dropped via MaxUint64.
	s.SetPointerParked(vshard, 103, true)

	// Case 4: Drop with upToLSN == 0 (dropAll).
	if _, err := s.AppendFIFO(vshard, 104, LaneNormal, true, []ColdItem{
		makeTestItem(5, 104, now+100, now, 30, 128),
	}); err != nil {
		t.Fatalf("AppendFIFO 104: %v", err)
	}

	s.mu.Lock()
	initialParked := len(s.parkedPtrs)
	s.mu.Unlock()
	if initialParked != 4 {
		t.Fatalf("initial parkedPtrs=%d, want 4", initialParked)
	}

	if _, err := s.DropPointerFIFO(vshard, 101, math.MaxUint64); err != nil {
		t.Fatalf("DropPointerFIFO 101: %v", err)
	}
	if _, err := s.DropPointerFIFO(vshard, 102, 10); err != nil {
		t.Fatalf("DropPointerFIFO 102 partial: %v", err)
	}
	s.mu.Lock()
	stillParked102 := s.parkedPtrs[ptrKey{vshard: vshard, ptr: 102}]
	s.mu.Unlock()
	if !stillParked102 {
		t.Fatalf("ptr 102 should remain in parkedPtrs while item LSN=20 is still live")
	}

	if _, err := s.DropPointerFIFO(vshard, 102, 20); err != nil {
		t.Fatalf("DropPointerFIFO 102 empty: %v", err)
	}
	if _, err := s.DropPointerFIFO(vshard, 103, math.MaxUint64); err != nil {
		t.Fatalf("DropPointerFIFO 103: %v", err)
	}
	if _, err := s.DropPointerFIFO(vshard, 104, 0); err != nil {
		t.Fatalf("DropPointerFIFO 104: %v", err)
	}

	s.mu.Lock()
	remParked := len(s.parkedPtrs)
	s.mu.Unlock()
	if remParked != 0 {
		t.Fatalf("parkedPtrs leaked %d entries after DropPointerFIFO, want 0", remParked)
	}
}

func TestConcurrentDropPointerFIFOAndPopFIFO_Race(t *testing.T) {
	ctx := context.Background()
	hfs := newHookFS(4105)
	clk := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))

	// Inject a tiny sleep on Page-0 recycle writes so retireSegLocked ->
	// recycleBlockLocked deterministically drops s.mu while concurrent PopFIFO
	// goroutines enter st.staging.popping = true.
	hfs.mu.Lock()
	hfs.onWriteAt = func(_ string, _ []byte, off int64) error {
		if off == 0 {
			time.Sleep(200 * time.Microsecond)
		}
		return nil
	}
	hfs.mu.Unlock()

	s, err := Open(Options{
		FS:                    hfs,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 1024,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	const (
		vshard VShardID    = 1
		ptr    PointerHash = 9001
	)
	now := clk.NowMS()
	var lsnCounter atomic.Uint64
	var stop atomic.Bool
	errCh := make(chan error, 16)

	var wg sync.WaitGroup

	// Producer: continuously appends both flushed segments and RAM staging slabs.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 60 && !stop.Load(); i++ {
			lsn := lsnCounter.Add(1)
			it := makeTestItem(lsn, ptr, now+int64(lsn), now+1000, lsn, 256)
			if _, aerr := s.AppendFIFO(vshard, ptr, LaneNormal, true, []ColdItem{it}); aerr != nil {
				errCh <- aerr
				return
			}
			if i%3 == 0 {
				if ferr := s.FlushUpTo(ctx, vshard, lsn); ferr != nil {
					errCh <- ferr
					return
				}
			}
		}
		stop.Store(true)
	}()

	// Concurrent PopFIFO workers reading both disk segments and RAM staging slabs.
	for g := 0; g < 2; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				var dst []ColdItem
				_, perr := s.PopFIFO(ctx, vshard, ptr, LaneNormal, 2, 0, func(*ColdItem) bool {
					time.Sleep(100 * time.Microsecond)
					return false
				}, &dst)
				if perr != nil {
					errCh <- perr
					return
				}
			}
		}()
	}

	// Concurrent DropPointerFIFO and DropBlocksInGroupTSRange workers.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; !stop.Load(); i++ {
			if i%2 == 0 {
				if _, derr := s.DropPointerFIFO(vshard, ptr, math.MaxUint64); derr != nil {
					errCh <- derr
					return
				}
			} else {
				if _, _, derr := s.DropBlocksInGroupTSRange(vshard, ptr, now, now+2000); derr != nil {
					errCh <- derr
					return
				}
			}
			time.Sleep(100 * time.Microsecond)
		}
	}()

	wg.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatalf("concurrent error: %v", e)
	}

	// Final clean drop must succeed and leave parkedPtrs empty and LiveItems == 0.
	if _, err := s.DropPointerFIFO(vshard, ptr, math.MaxUint64); err != nil {
		t.Fatalf("final DropPointerFIFO: %v", err)
	}
	if st := s.Stats(); st.LiveItems != 0 {
		t.Fatalf("final LiveItems=%d, want 0", st.LiveItems)
	}
	s.mu.Lock()
	remParked := len(s.parkedPtrs)
	s.mu.Unlock()
	if remParked != 0 {
		t.Fatalf("final parkedPtrs=%d, want 0", remParked)
	}
}
