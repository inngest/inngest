package coldqueue

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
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
		var ptr = PointerHashFromUint64(777)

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
	var ptr = PointerHashFromUint64(888)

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
		var ptr = PointerHashFromUint64(555)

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
	if _, err := s.AppendFIFO(vshard, PointerHashFromUint64(101), LaneNormal, true, []ColdItem{
		makeTestItem(1, PointerHashFromUint64(101), now+100, now, 1, 128),
	}); err != nil {
		t.Fatalf("AppendFIFO 101: %v", err)
	}
	if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	if _, err := s.AppendFIFO(vshard, PointerHashFromUint64(101), LanePriority, true, []ColdItem{
		makeTestItem(2, PointerHashFromUint64(101), now+50, now, 2, 128),
	}); err != nil {
		t.Fatalf("AppendFIFO 101 prio: %v", err)
	}

	// Case 2: Parked pointer with partial drop that leaves 1 item -> stays parked,
	// then second drop empties it -> cleaned up from parkedPtrs.
	if _, err := s.AppendFIFO(vshard, PointerHashFromUint64(102), LaneNormal, true, []ColdItem{
		makeTestItem(3, PointerHashFromUint64(102), now+100, now, 10, 128),
		makeTestItem(4, PointerHashFromUint64(102), now+200, now, 20, 128),
	}); err != nil {
		t.Fatalf("AppendFIFO 102: %v", err)
	}

	// Case 3: Parked via SetPointerParked with no FIFO items, dropped via MaxUint64.
	s.SetPointerParked(vshard, PointerHashFromUint64(103), true)

	// Case 4: Drop with upToLSN == 0 (dropAll).
	if _, err := s.AppendFIFO(vshard, PointerHashFromUint64(104), LaneNormal, true, []ColdItem{
		makeTestItem(5, PointerHashFromUint64(104), now+100, now, 30, 128),
	}); err != nil {
		t.Fatalf("AppendFIFO 104: %v", err)
	}

	s.mu.Lock()
	initialParked := len(s.parkedPtrs)
	s.mu.Unlock()
	if initialParked != 4 {
		t.Fatalf("initial parkedPtrs=%d, want 4", initialParked)
	}

	if _, err := s.DropPointerFIFO(vshard, PointerHashFromUint64(101), math.MaxUint64); err != nil {
		t.Fatalf("DropPointerFIFO 101: %v", err)
	}
	if _, err := s.DropPointerFIFO(vshard, PointerHashFromUint64(102), 10); err != nil {
		t.Fatalf("DropPointerFIFO 102 partial: %v", err)
	}
	s.mu.Lock()
	stillParked102 := s.parkedPtrs[ptrKey{vshard: vshard, ptr: PointerHashFromUint64(102)}]
	s.mu.Unlock()
	if !stillParked102 {
		t.Fatalf("ptr 102 should remain in parkedPtrs while item LSN=20 is still live")
	}

	if _, err := s.DropPointerFIFO(vshard, PointerHashFromUint64(102), 20); err != nil {
		t.Fatalf("DropPointerFIFO 102 empty: %v", err)
	}
	if _, err := s.DropPointerFIFO(vshard, PointerHashFromUint64(103), math.MaxUint64); err != nil {
		t.Fatalf("DropPointerFIFO 103: %v", err)
	}
	if _, err := s.DropPointerFIFO(vshard, PointerHashFromUint64(104), 0); err != nil {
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

	const vshard VShardID = 1
	ptr := PointerHashFromUint64(9001)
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
				if _, _, derr := s.DropBlocksInGroupTSRange(vshard, ptr, now, now+2000, ^uint64(0)); derr != nil {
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

func TestStandalonePinSnapshotPreservesWheelPopOffsets(t *testing.T) {
	ctx := context.Background()

	runCase := func(t *testing.T, dedicated bool, mode string) {
		t.Helper()
		payloadSize := 128
		if dedicated {
			payloadSize = SharedSlotPayloadCap + 100
		}
		sender, _, clk := openMaintenanceTestStore(t, 4201, 0)
		now := clk.NowMS()
		const vshard VShardID = 1
		ptr := PointerHashFromUint64(888)

		baseAtMS := ((now / 60000) + 2) * 60000
		items := make([]ColdItem, 6)
		for i := range items {
			items[i] = makeTestItem(uint64(200+i), ptr, baseAtMS+int64(i)*100, now, uint64(20+i), payloadSize)
		}
		if _, err := sender.PutFuture(vshard, items); err != nil {
			t.Fatalf("PutFuture: %v", err)
		}
		if err := sender.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}

		// Partially consume first 2 items WITHOUT writing any caller checkpoint.
		switch mode {
		case "trim":
			dead := map[ItemKey]bool{
				items[0].ItemIDHash: true,
				items[1].ItemIDHash: true,
			}
			ts, err := sender.TrimDeadWheel(ctx, vshard, (baseAtMS/1000)+120, CascadeBudget{MaxItems: 10}, func(it *ColdItem) bool {
				return dead[it.ItemIDHash]
			})
			if err != nil {
				t.Fatalf("TrimDeadWheel: %v", err)
			}
			if ts.ItemsTrimmed != 2 {
				t.Fatalf("ItemsTrimmed=%d, want 2", ts.ItemsTrimmed)
			}
		case "advance":
			adv, err := sender.AdvanceWheelWithStats(ctx, vshard, baseAtMS+10000, CascadeBudget{MaxItems: 2}, nil, func(batch []ColdItem, _ bool) error {
				return nil
			})
			if err != nil {
				t.Fatalf("AdvanceWheelWithStats: %v", err)
			}
			if adv.Promoted != 2 {
				t.Fatalf("Promoted=%d, want 2", adv.Promoted)
			}
		default:
			t.Fatalf("unknown mode %q", mode)
		}

		// Pure standalone snapshot (no Payload checkpoint) MUST emit a metadata-only
		// 0x13 checkpoint capturing WheelPopOffsets.
		pinID, _, files, unpin, err := sender.PinSnapshotWithHandle(0)
		if err != nil {
			t.Fatalf("PinSnapshotWithHandle: %v", err)
		}
		ckpt, ok := sender.LatestCheckpoint(vshard)
		if !ok || len(ckpt.WheelPopOffsets) != 1 || ckpt.WheelPopOffsets[0].ConsumedIdx != 2 {
			unpin()
			t.Fatalf("sender metadata checkpoint missing WheelPopOffsets: ok=%v ckpt=%+v", ok, ckpt)
		}

		receiver, _, _ := openMaintenanceTestStore(t, 4202, 0)
		if err := receiver.WipeForInstall(); err != nil {
			unpin()
			t.Fatalf("WipeForInstall: %v", err)
		}
		copySnapshotToStore(t, sender, pinID, files, receiver)
		unpin()

		if err := receiver.ResetFromSnapshot(ctx); err != nil {
			t.Fatalf("ResetFromSnapshot: %v", err)
		}

		if st := receiver.Stats(); st.LiveItems != 4 {
			t.Fatalf("receiver LiveItems=%d, want 4", st.LiveItems)
		}
		receiver.mu.Lock()
		var gotConsumed uint32
		var foundSeg bool
		for wk, wb := range receiver.wheel {
			if wk.vshard == vshard && len(wb.segs) > 0 {
				gotConsumed = wb.segs[0].consumedIdx
				foundSeg = true
				break
			}
		}
		receiver.mu.Unlock()
		if !foundSeg || gotConsumed != 2 {
			t.Fatalf("receiver wheel seg found=%v consumedIdx=%d, want true/2", foundSeg, gotConsumed)
		}

		var promoted []ColdItem
		adv, err := receiver.AdvanceWheelWithStats(ctx, vshard, baseAtMS+10000, CascadeBudget{MaxItems: 20}, nil, func(batch []ColdItem, _ bool) error {
			promoted = append(promoted, batch...)
			return nil
		})
		if err != nil {
			t.Fatalf("receiver AdvanceWheelWithStats: %v", err)
		}
		if adv.Promoted != 4 || len(promoted) != 4 {
			t.Fatalf("receiver promoted=%d len=%d, want 4 (resurrection detected)", adv.Promoted, len(promoted))
		}
		for i := 0; i < 4; i++ {
			if promoted[i].ItemIDHash != items[i+2].ItemIDHash {
				t.Fatalf("receiver item[%d] hash=%v, want %v", i, promoted[i].ItemIDHash, items[i+2].ItemIDHash)
			}
		}
	}

	t.Run("Shared0x11_Trim", func(t *testing.T) { runCase(t, false, "trim") })
	t.Run("Shared0x11_Advance", func(t *testing.T) { runCase(t, false, "advance") })
	t.Run("Dedicated0x12_Trim", func(t *testing.T) { runCase(t, true, "trim") })
	t.Run("Dedicated0x12_Advance", func(t *testing.T) { runCase(t, true, "advance") })
}

func TestWheelPopOffsetZeroBlockEpochRejected(t *testing.T) {
	ctx := context.Background()
	s, fs, clk := openMaintenanceTestStore(t, 4203, 0)
	now := clk.NowMS()
	const vshard VShardID = 1
	ptr := PointerHashFromUint64(321)

	baseAtMS := ((now / 60000) + 2) * 60000
	items := make([]ColdItem, 4)
	for i := range items {
		items[i] = makeTestItem(uint64(300+i), ptr, baseAtMS+int64(i)*100, now, uint64(30+i), SharedSlotPayloadCap+100)
	}
	if _, err := s.PutFuture(vshard, items); err != nil {
		t.Fatalf("PutFuture: %v", err)
	}
	if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}

	s.mu.Lock()
	var seg *coldSegRef
	for wk, wb := range s.wheel {
		if wk.vshard == vshard && len(wb.segs) > 0 {
			seg = wb.segs[0]
			break
		}
	}
	if seg == nil || seg.blockEpoch == 0 {
		s.mu.Unlock()
		t.Fatalf("expected live wheel segment with non-zero blockEpoch, got %+v", seg)
	}
	zeroEpochWPO := WheelPopOffset{
		Level:         seg.wheelLevel,
		BucketTimeSec: seg.bucketTimeSec,
		BlockID:       seg.blockID,
		BlockEpoch:    0,
		SlotIdx:       seg.slotIdx,
		ConsumedIdx:   3,
	}
	s.mu.Unlock()

	if err := s.WriteCheckpoint(ctx, vshard, CheckpointData{
		CheckpointLSN:      100,
		PersistedCommitLSN: 100,
		WheelPopOffsets:    []WheelPopOffset{zeroEpochWPO},
		Payload:            []byte("zero-epoch-wpo"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}

	// checkpointNamesSegLocked MUST reject BlockEpoch == 0 even when BlockID/SlotIdx match.
	s.mu.Lock()
	named := s.checkpointNamesSegLocked(seg)
	s.mu.Unlock()
	if named {
		t.Fatalf("checkpointNamesSegLocked matched WheelPopOffset with BlockEpoch=0")
	}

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

	if st := s2.Stats(); st.LiveItems != 4 {
		t.Fatalf("recovered LiveItems=%d, want 4 (zero-epoch WheelPopOffset should not apply)", st.LiveItems)
	}
	var promoted []ColdItem
	adv, err := s2.AdvanceWheelWithStats(ctx, vshard, baseAtMS+10000, CascadeBudget{MaxItems: 10}, nil, func(batch []ColdItem, _ bool) error {
		promoted = append(promoted, batch...)
		return nil
	})
	if err != nil {
		t.Fatalf("AdvanceWheelWithStats: %v", err)
	}
	if adv.Promoted != 4 || len(promoted) != 4 {
		t.Fatalf("promoted=%d len=%d, want 4", adv.Promoted, len(promoted))
	}
}

func TestDropPointerFIFO_StagingBeforeRetireAndParkedPtrRetention(t *testing.T) {
	ctx := context.Background()

	t.Run("StagingDroppedBeforeRetireWithPartialAndFullLSN", func(t *testing.T) {
		s, _, clk := openMaintenanceTestStore(t, 4204, 1<<20)
		now := clk.NowMS()

		const vshard VShardID = 1
		ptr := PointerHashFromUint64(5001)
		// 1. Flush and seal a dedicated 0x10 segment (LSN=1), then append two
		// staging-only items (LSN=2, LSN=3).
		it1 := makeTestItem(1, ptr, now+10, now+100, 1, SharedSlotPayloadCap+100)
		if _, err := s.AppendFIFO(vshard, ptr, LaneNormal, true, []ColdItem{it1}); err != nil {
			t.Fatalf("AppendFIFO it1: %v", err)
		}
		s.mu.Lock()
		if st := s.fifos[ptrLaneKey{vshard: vshard, ptr: ptr, lane: LaneNormal}]; st != nil && st.dedicated != nil {
			if err := s.flushDedicatedLocked(st.dedicated, true); err != nil {
				s.mu.Unlock()
				t.Fatalf("seal dedicated: %v", err)
			}
		}
		s.mu.Unlock()
		it2 := makeTestItem(2, ptr, now+20, now+100, 2, 256)
		it3 := makeTestItem(3, ptr, now+30, now+100, 3, 256)
		if _, err := s.AppendFIFO(vshard, ptr, LaneNormal, true, []ColdItem{it2, it3}); err != nil {
			t.Fatalf("AppendFIFO it2,it3: %v", err)
		}
		s.mu.Lock()
		hasStaging := s.fifos[ptrLaneKey{vshard: vshard, ptr: ptr, lane: LaneNormal}].staging != nil
		s.mu.Unlock()
		if !hasStaging {
			t.Fatalf("expected it2,it3 to reside in st.staging before DropPointerFIFO")
		}

		// Drop upToLSN=2: must retire seg1 (LSN=1) and filter out it2 (LSN=2) from
		// staging while preserving it3 (LSN=3) and keeping ptr in s.parkedPtrs.
		if _, err := s.DropPointerFIFO(vshard, ptr, 2); err != nil {
			t.Fatalf("DropPointerFIFO(2): %v", err)
		}
		if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}
		var dst []ColdItem
		if _, err := s.PopFIFO(ctx, vshard, ptr, LaneNormal, 10, 0, nil, &dst); err != nil {
			t.Fatalf("PopFIFO: %v", err)
		}
		if len(dst) != 1 || dst[0].ItemIDHash != it3.ItemIDHash {
			t.Fatalf("expected only it3 to survive DropPointerFIFO(2), got %d items: %+v", len(dst), dst)
		}
	})

	t.Run("DropPointerFIFO_ConcurrentPopAndFlushOnStaging", func(t *testing.T) {
		s, _, clk := openMaintenanceTestStore(t, 4205, 1<<20)
		now := clk.NowMS()

		const vshard VShardID = 1
		ptr := PointerHashFromUint64(5002)
		// Put staging-only items on LaneNormal, hold st.staging.popping = true via
		// a PopFIFO callback, and verify DropPointerFIFO waits for popping to finish
		// and cleanly drops staging before a subsequent FlushUpTo can materialize it.
		it1 := makeTestItem(1, ptr, now+10, now+500, 1, 256)
		it2 := makeTestItem(2, ptr, now+20, now+500, 2, 256)
		if _, err := s.AppendFIFO(vshard, ptr, LaneNormal, true, []ColdItem{it1, it2}); err != nil {
			t.Fatalf("AppendFIFO: %v", err)
		}

		popEntered := make(chan struct{})
		releasePop := make(chan struct{})
		popDone := make(chan error, 1)
		go func() {
			var dst []ColdItem
			_, perr := s.PopFIFO(ctx, vshard, ptr, LaneNormal, 1, 0, func(*ColdItem) bool {
				select {
				case <-popEntered:
				default:
					close(popEntered)
				}
				<-releasePop
				return false
			}, &dst)
			popDone <- perr
		}()
		<-popEntered

		dropDone := make(chan error, 1)
		go func() {
			_, derr := s.DropPointerFIFO(vshard, ptr, math.MaxUint64)
			dropDone <- derr
		}()
		// Give DropPointerFIFO time to block on st.staging.popping.
		time.Sleep(5 * time.Millisecond)
		close(releasePop)

		if perr := <-popDone; perr != nil {
			t.Fatalf("PopFIFO: %v", perr)
		}
		if derr := <-dropDone; derr != nil {
			t.Fatalf("DropPointerFIFO: %v", derr)
		}
		if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}
		var dst []ColdItem
		if _, err := s.PopFIFO(ctx, vshard, ptr, LaneNormal, 10, 0, nil, &dst); err != nil {
			t.Fatalf("PopFIFO after drop: %v", err)
		}
		if len(dst) != 0 {
			t.Fatalf("staging item escaped DropPointerFIFO: got %d items", len(dst))
		}
		if st := s.Stats(); st.LiveItems != 0 {
			t.Fatalf("LiveItems=%d, want 0", st.LiveItems)
		}
	})

	t.Run("DropBlocksInGroupTSRange_StagingAndDiskDroppedCleanly", func(t *testing.T) {
		s, _, clk := openMaintenanceTestStore(t, 4208, 1<<20)
		now := clk.NowMS()

		const vshard VShardID = 1
		ptr := PointerHashFromUint64(5004)
		it1 := makeTestItem(1, ptr, now+10, now+500, 1, SharedSlotPayloadCap+100)
		if _, err := s.AppendFIFO(vshard, ptr, LaneNormal, false, []ColdItem{it1}); err != nil {
			t.Fatalf("AppendFIFO it1: %v", err)
		}
		s.mu.Lock()
		if st := s.fifos[ptrLaneKey{vshard: vshard, ptr: ptr, lane: LaneNormal}]; st != nil && st.dedicated != nil {
			if err := s.flushDedicatedLocked(st.dedicated, true); err != nil {
				s.mu.Unlock()
				t.Fatalf("seal dedicated: %v", err)
			}
		}
		s.mu.Unlock()
		it2 := makeTestItem(2, ptr, now+20, now+500, 2, 256)
		if _, err := s.AppendFIFO(vshard, ptr, LaneNormal, false, []ColdItem{it2}); err != nil {
			t.Fatalf("AppendFIFO it2: %v", err)
		}

		_, dropped, err := s.DropBlocksInGroupTSRange(vshard, ptr, now, now+1000, ^uint64(0))
		if err != nil {
			t.Fatalf("DropBlocksInGroupTSRange: %v", err)
		}
		if dropped != 2 {
			t.Fatalf("itemsDropped=%d, want 2", dropped)
		}
		if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}
		var dst []ColdItem
		if _, err := s.PopFIFO(ctx, vshard, ptr, LaneNormal, 10, 0, nil, &dst); err != nil {
			t.Fatalf("PopFIFO: %v", err)
		}
		if len(dst) != 0 {
			t.Fatalf("staging item escaped DropBlocksInGroupTSRange: got %d items", len(dst))
		}
	})

	t.Run("DropAllPreservesParkedPtrWhenConcurrentAppendOccurs", func(t *testing.T) {
		s, _, clk := openMaintenanceTestStore(t, 4206, 1<<20)
		now := clk.NowMS()

		const vshard VShardID = 1
		ptr := PointerHashFromUint64(5003)
		// Put a parked staging item on LaneNormal so PopFIFO holds LaneNormal's
		// st.staging.popping = true while DropPointerFIFO(dropAll) has already
		// passed LanePriority and is blocked waiting on LaneNormal.
		itNorm := makeTestItem(1, ptr, now+10, now+100, 1, 256)
		if _, err := s.AppendFIFO(vshard, ptr, LaneNormal, true, []ColdItem{itNorm}); err != nil {
			t.Fatalf("AppendFIFO LaneNormal: %v", err)
		}

		popEntered := make(chan struct{})
		releasePop := make(chan struct{})
		popDone := make(chan error, 1)
		go func() {
			var dst []ColdItem
			_, perr := s.PopFIFO(ctx, vshard, ptr, LaneNormal, 1, 0, func(*ColdItem) bool {
				select {
				case <-popEntered:
				default:
					close(popEntered)
				}
				<-releasePop
				return false
			}, &dst)
			popDone <- perr
		}()
		<-popEntered

		dropDone := make(chan error, 1)
		go func() {
			// dropAll == true (upToLSN == 0): processes LanePriority (empty), then
			// blocks in waitFIFOStagingNotPoppingLocked(LaneNormal) with s.mu unlocked.
			_, derr := s.DropPointerFIFO(vshard, ptr, 0)
			dropDone <- derr
		}()
		time.Sleep(5 * time.Millisecond)

		// Concurrently append a new parked item onto LanePriority while
		// DropPointerFIFO is blocked on LaneNormal.
		itPrio := makeTestItem(2, ptr, now+20, now+100, 2, 256)
		if _, err := s.AppendFIFO(vshard, ptr, LanePriority, true, []ColdItem{itPrio}); err != nil {
			close(releasePop)
			t.Fatalf("concurrent AppendFIFO LanePriority: %v", err)
		}

		close(releasePop)
		if perr := <-popDone; perr != nil {
			t.Fatalf("PopFIFO: %v", perr)
		}
		if derr := <-dropDone; derr != nil {
			t.Fatalf("DropPointerFIFO(dropAll): %v", derr)
		}

		s.mu.Lock()
		isParked := s.parkedPtrs[ptrKey{vshard: vshard, ptr: ptr}]
		hasPrio := s.fifos[ptrLaneKey{vshard: vshard, ptr: ptr, lane: LanePriority}] != nil
		s.mu.Unlock()
		if !hasPrio {
			t.Fatalf("expected concurrently appended LanePriority item to remain live")
		}
		if !isParked {
			t.Fatalf("DropPointerFIFO(dropAll) cleared s.parkedPtrs even though LanePriority has a live parked item")
		}
	})
}

func TestFastForwardedWheelBlockDefragDedupOnStandaloneRecover(t *testing.T) {
	ctx := context.Background()

	runCase := func(t *testing.T, preExistingDstSeg bool) {
		t.Helper()
		s, fs, clk := openMaintenanceTestStore(t, 4207, 0)
		now := clk.NowMS()
		const vshard VShardID = 1
		ptr := PointerHashFromUint64(7777)

		// Target an L2 bucket (> 1h away) where all items fall into one L1 bucket.
		l2StartSec := ((now/1000)/3600 + 2) * 3600
		targetL1Sec := l2StartSec + 600 // +10m inside that hour
		baseAtMS := targetL1Sec * 1000

		// Write 20 large items into L2 bucket so they land in one 0x12 dedicated block B1.
		items := make([]ColdItem, 20)
		for i := range items {
			items[i] = makeTestItem(uint64(1000+i), ptr, baseAtMS+int64(i)*100, now, uint64(100+i), SharedSlotPayloadCap+100)
		}
		if _, err := s.PutFuture(vshard, items); err != nil {
			t.Fatalf("PutFuture B1: %v", err)
		}
		if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo B1: %v", err)
		}

		// Seal B1 so zero-copy fast-forward triggers, and record B1's blockID before fast-forward.
		s.mu.Lock()
		var b1ID uint32
		for wk, wb := range s.wheel {
			if wk.vshard == vshard && wk.level == WheelLevelL2 {
				if wb.dedicated != nil {
					if err := s.flushDedicatedLocked(wb.dedicated, true); err != nil {
						s.mu.Unlock()
						t.Fatalf("seal dedicated B1: %v", err)
					}
				}
				if len(wb.segs) > 0 {
					b1ID = wb.segs[0].blockID
				}
				break
			}
		}
		s.mu.Unlock()
		if b1ID == 0 {
			t.Fatalf("expected L2 0x12 block B1")
		}

		// Advance clock to 3m before l2StartSec (inside L2 pre-cascade 5m window, and targetL1Sec is 13m away -> L1).
		cascadeNowMS := (l2StartSec - 180) * 1000
		clk.Advance(time.Duration(cascadeNowMS-now) * time.Millisecond)

		var preItem ColdItem
		var preSegBlockID uint32
		if preExistingDstSeg {
			// Place a distinct pre-existing segment S1 in destination L1 bucket (SeqNum=1)
			// BEFORE B1 fast-forwards, so B1 gets RAM seqNum=2 while its Page 0 retains SeqNum=1.
			preItem = makeTestItem(9999, ptr, baseAtMS+50, clk.NowMS(), 500, 128)
			if _, err := s.PutFuture(vshard, []ColdItem{preItem}); err != nil {
				t.Fatalf("PutFuture preItem: %v", err)
			}
			if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
				t.Fatalf("FlushUpTo preItem: %v", err)
			}
			s.mu.Lock()
			if wb := s.wheel[wheelBucketKey{vshard: vshard, level: WheelLevelL1, bucketTimeSec: targetL1Sec}]; wb != nil && len(wb.segs) > 0 {
				preSegBlockID = wb.segs[0].blockID
			}
			s.mu.Unlock()
		}

		// Fast-forward B1 from L2 -> L1 via AdvanceWheel.
		if _, err := s.AdvanceWheelWithStats(ctx, vshard, cascadeNowMS, CascadeBudget{MaxItems: 100}, nil, func(batch []ColdItem, _ bool) error {
			return nil
		}); err != nil {
			t.Fatalf("AdvanceWheel fast-forward: %v", err)
		}
		if s.Stats().FastForwards != 1 {
			t.Fatalf("FastForwards=%d, want 1", s.Stats().FastForwards)
		}

		dead := make(map[ItemKey]bool, 19)
		for i := 0; i < 19; i++ {
			dead[items[i].ItemIDHash] = true
		}

		if !preExistingDstSeg {
			// Trim the first 19 items of B1 so B1 has consumedIdx=19 (1/20 = 5% < 10% live -> defrag eligible).
			ts, err := s.TrimDeadWheel(ctx, vshard, targetL1Sec+60, CascadeBudget{MaxItems: 100}, func(it *ColdItem) bool {
				return dead[it.ItemIDHash]
			})
			if err != nil {
				t.Fatalf("TrimDeadWheel: %v", err)
			}
			if ts.ItemsTrimmed != 19 {
				t.Fatalf("ItemsTrimmed=%d, want 19", ts.ItemsTrimmed)
			}
		}

		// Persist checkpoint C1 capturing WheelFastForwards, WheelPopOffsets (when trimmed),
		// and LiveBlockCuts (pinning B1 so DefragStepItems defers recycling B1!).
		if err := s.WriteCheckpoint(ctx, vshard, CheckpointData{
			CheckpointLSN:      1000,
			PersistedCommitLSN: 1000,
			Payload:            []byte("pre-defrag-ff"),
		}); err != nil {
			t.Fatalf("WriteCheckpoint: %v", err)
		}

		// DefragStepItems compacts B1's 1 surviving item (items[19]) into a new higher-epoch
		// segment B2 directly in L1 targetL1Sec while B1 stays on disk (PendingRecycle, ckpt-pinned).
		defragOpts := DefragOptions{NowMS: clk.NowMS()}
		var isDead ItemTombstoneCheck
		if preExistingDstSeg {
			// Scrub B1 via MaxDeadLSN (leaving preItem untouched in S1 with SeqNum=1,
			// while replacing B1 with B2 carrying SeqNum=2 and surviving item items[19]).
			defragOpts.MaxDeadLSN = 200
			isDead = func(it *ColdItem) bool { return dead[it.ItemIDHash] }
		}
		if _, err := s.DefragStepItems(ctx, defragOpts, isDead); err != nil {
			t.Fatalf("DefragStepItems: %v", err)
		}
		s.mu.Lock()
		b1Meta := s.blocks[b1ID]
		wbL1 := s.wheel[wheelBucketKey{vshard: vshard, level: WheelLevelL1, bucketTimeSec: targetL1Sec}]
		b1Deferred := b1Meta != nil && b1Meta.State == BlockStatePendingRecycle
		replacedWithB2 := false
		if wbL1 != nil {
			for _, seg := range wbL1.segs {
				if seg.live && seg.blockID != b1ID && seg.blockID != preSegBlockID && seg.totalItems == 1 {
					replacedWithB2 = true
					break
				}
			}
		}
		s.mu.Unlock()
		if !b1Deferred || !replacedWithB2 {
			t.Fatalf("expected B1 PendingRecycle and replaced by B2 in L1: b1Deferred=%v replacedWithB2=%v", b1Deferred, replacedWithB2)
		}

		// Simulate crash right here: both B1 (with Page 0 still in L2) and B2 (in L1) are on disk.
		fs.Crash(sim.PowerLossDropAll)

		// Standalone Recover() (NO PruneToCheckpoint) MUST deduplicate B1 vs B2
		// and preserve preItem (when present) with ZERO duplicates and ZERO loss!
		s2, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Reopen: %v", err)
		}
		defer s2.Close()
		if err := s2.Recover(ctx); err != nil {
			t.Fatalf("Recover: %v", err)
		}

		wantLive := int64(1)
		wantPromoted := int64(1)
		var advCancel ItemTombstoneCheck
		if preExistingDstSeg {
			// B1 (20 items, un-trimmed at C1) + preItem (1 item) = 21 live items; B2 (1 item) MUST be retired!
			wantLive = 21
			wantPromoted = 2
			advCancel = func(it *ColdItem) bool { return dead[it.ItemIDHash] }
		}
		if got := s2.Stats().LiveItems; got != wantLive {
			t.Fatalf("recovered LiveItems=%d, want %d", got, wantLive)
		}

		var promoted []ColdItem
		adv, err := s2.AdvanceWheelWithStats(ctx, vshard, baseAtMS+60000, CascadeBudget{MaxItems: 100}, advCancel, func(batch []ColdItem, _ bool) error {
			promoted = append(promoted, batch...)
			return nil
		})
		if err != nil {
			t.Fatalf("AdvanceWheelWithStats after recovery: %v", err)
		}
		if int64(adv.Promoted) != wantPromoted || int64(len(promoted)) != wantPromoted {
			t.Fatalf("promoted=%d len=%d, want %d (duplicate or loss after fast-forward defrag)", adv.Promoted, len(promoted), wantPromoted)
		}

		gotHashes := make(map[ItemKey]int, len(promoted))
		for _, it := range promoted {
			gotHashes[it.ItemIDHash]++
		}
		if gotHashes[items[19].ItemIDHash] != 1 {
			t.Fatalf("expected items[19] exactly once, got count=%d", gotHashes[items[19].ItemIDHash])
		}
		if preExistingDstSeg && gotHashes[preItem.ItemIDHash] != 1 {
			t.Fatalf("expected pre-existing L1 item exactly once, got count=%d", gotHashes[preItem.ItemIDHash])
		}
	}

	t.Run("EmptyDstBucket", func(t *testing.T) { runCase(t, false) })
	t.Run("NonEmptyDstBucket", func(t *testing.T) { runCase(t, true) })
}

func TestCascadeLevelHonorsCascadeBudget(t *testing.T) {
	ctx := context.Background()

	countWheelLevelItems := func(s *ODirectFIFOWheelStore, vshard VShardID, level uint8) int {
		s.mu.Lock()
		defer s.mu.Unlock()
		total := 0
		for wk, wb := range s.wheel {
			if wk.vshard != vshard || wk.level != level || wb == nil {
				continue
			}
			for _, seg := range wb.segs {
				if seg.live && seg.totalItems > seg.consumedIdx {
					total += int(seg.totalItems - seg.consumedIdx)
				}
			}
			if wb.staging != nil && wb.staging.itemCount > wb.staging.consumedIdx {
				total += int(wb.staging.itemCount - wb.staging.consumedIdx)
			}
		}
		return total
	}

	assertAllPromotedExact := func(t *testing.T, got, want []ColdItem) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("promoted len=%d, want %d", len(got), len(want))
		}
		counts := make(map[ItemKey]int, len(got))
		for _, it := range got {
			counts[it.ItemIDHash]++
		}
		for i, w := range want {
			if counts[w.ItemIDHash] != 1 {
				t.Fatalf("item[%d] (%s) promoted %d times, want 1", i, string(w.ItemID), counts[w.ItemIDHash])
			}
		}
	}

	t.Run("L3ToL2_MaxItems_CrashRecovery", func(t *testing.T) {
		runSub := func(t *testing.T, dedicated bool) {
			promoteThresh := int64(1 << 20)
			payloadSize := 128
			if dedicated {
				promoteThresh = 1024
				payloadSize = 512
			}
			s, fs, clk := openMaintenanceTestStore(t, 4301, promoteThresh)
			now := clk.NowMS()
			const vshard VShardID = 1
			ptr := PointerHashFromUint64(4301)

			// Schedule 120 items in the same L3 day bucket across 2 distinct hours so
			// zero-copy whole-block fast-forward does not apply.
			baseDay := ((now / 86400000) + 2) * 86400000
			items := make([]ColdItem, 120)
			for i := range items {
				hourOff := int64(i%2) * 3600 * 1000
				items[i] = makeTestItem(uint64(1000+i), ptr, baseDay+hourOff+int64(i)*10, now, uint64(10+i), payloadSize)
			}
			if _, err := s.PutFuture(vshard, items); err != nil {
				t.Fatalf("PutFuture: %v", err)
			}
			if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
				t.Fatalf("FlushUpTo: %v", err)
			}
			// Seal any active dedicated L3 block so all L3 segments are on disk.
			s.mu.Lock()
			for wk, wb := range s.wheel {
				if wk.vshard == vshard && wk.level == WheelLevelL3 && wb.dedicated != nil {
					if err := s.flushDedicatedLocked(wb.dedicated, true); err != nil {
						s.mu.Unlock()
						t.Fatalf("flushDedicatedLocked: %v", err)
					}
				}
			}
			var hasDedicated bool
			for wk, wb := range s.wheel {
				if wk.vshard == vshard && wk.level == WheelLevelL3 {
					for _, seg := range wb.segs {
						if seg.live && seg.blockType == BlockTypeWheelBucket {
							hasDedicated = true
						}
					}
				}
			}
			s.mu.Unlock()
			if dedicated && !hasDedicated {
				t.Fatalf("expected at least one 0x12 dedicated L3 segment")
			}
			if got := countWheelLevelItems(s, vshard, WheelLevelL3); got != 120 {
				t.Fatalf("initial L3 items=%d, want 120", got)
			}

			// 10m before baseDay: inside L3 15m pre-cascade window, before L2 5m window.
			preCascadeL3MS := baseDay - 10*60*1000
			adv1, err := s.AdvanceWheelWithStats(ctx, vshard, preCascadeL3MS, CascadeBudget{MaxItems: 50}, nil, func(batch []ColdItem, _ bool) error {
				t.Fatalf("unexpected Phase 3 promotion during L3 pre-cascade: %d items", len(batch))
				return nil
			})
			if err != nil {
				t.Fatalf("AdvanceWheelWithStats #1: %v", err)
			}
			if adv1.Promoted != 0 {
				t.Fatalf("adv1.Promoted=%d, want 0", adv1.Promoted)
			}
			if gotL3, gotL2 := countWheelLevelItems(s, vshard, WheelLevelL3), countWheelLevelItems(s, vshard, WheelLevelL2); gotL3 != 70 || gotL2 != 50 {
				t.Fatalf("after call #1: L3=%d L2=%d, want 70/50", gotL3, gotL2)
			}
			if st := s.Stats(); st.LiveItems != 120 {
				t.Fatalf("after call #1: LiveItems=%d, want 120", st.LiveItems)
			}

			// Verify active L3 head segment has non-zero consumedIdx.
			s.mu.Lock()
			var partialConsumed uint32
			for wk, wb := range s.wheel {
				if wk.vshard == vshard && wk.level == WheelLevelL3 && len(wb.segs) > 0 {
					for _, seg := range wb.segs {
						if seg.live && seg.consumedIdx > 0 {
							partialConsumed = seg.consumedIdx
							break
						}
					}
				}
			}
			s.mu.Unlock()
			if partialConsumed == 0 {
				t.Fatalf("expected non-zero seg.consumedIdx on partially cascaded L3 segment")
			}

			// Persist newly cascaded L2 items + 0x13 checkpoint capturing L3 WheelPopOffsets.
			if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
				t.Fatalf("FlushUpTo pre-checkpoint: %v", err)
			}
			if err := s.WriteCheckpoint(ctx, vshard, CheckpointData{
				CheckpointLSN:      200,
				PersistedCommitLSN: 200,
				Payload:            []byte("l3-partial-cascade"),
			}); err != nil {
				t.Fatalf("WriteCheckpoint: %v", err)
			}
			ckpt, ok := s.LatestCheckpoint(vshard)
			if !ok {
				t.Fatalf("LatestCheckpoint missing")
			}
			foundWPO := false
			for _, wpo := range ckpt.WheelPopOffsets {
				if wpo.Level == WheelLevelL3 && wpo.ConsumedIdx == partialConsumed {
					foundWPO = true
					break
				}
			}
			if !foundWPO {
				t.Fatalf("expected L3 WheelPopOffset with ConsumedIdx=%d in %+v", partialConsumed, ckpt.WheelPopOffsets)
			}

			// Crash and recover into a fresh store instance.
			_ = s.Close()
			fs.Crash(sim.PowerLossDropAll)

			s2, err := Open(Options{FS: fs, Clock: clk, SyncIO: true, PromoteThresholdBytes: promoteThresh})
			if err != nil {
				t.Fatalf("Reopen: %v", err)
			}
			defer s2.Close()
			if err := s2.Recover(ctx); err != nil {
				t.Fatalf("Recover: %v", err)
			}
			if gotL3, gotL2 := countWheelLevelItems(s2, vshard, WheelLevelL3), countWheelLevelItems(s2, vshard, WheelLevelL2); gotL3 != 70 || gotL2 != 50 {
				t.Fatalf("after recover: L3=%d L2=%d, want 70/50", gotL3, gotL2)
			}
			if st := s2.Stats(); st.LiveItems != 120 {
				t.Fatalf("after recover: LiveItems=%d, want 120", st.LiveItems)
			}

			// Call #2 on recovered store: cascades next 50 items (L3: 70->20, L2: 50->100).
			if _, err := s2.AdvanceWheelWithStats(ctx, vshard, preCascadeL3MS, CascadeBudget{MaxItems: 50}, nil, func(batch []ColdItem, _ bool) error {
				t.Fatalf("unexpected Phase 3 promotion on call #2: %d items", len(batch))
				return nil
			}); err != nil {
				t.Fatalf("AdvanceWheelWithStats #2: %v", err)
			}
			if gotL3, gotL2 := countWheelLevelItems(s2, vshard, WheelLevelL3), countWheelLevelItems(s2, vshard, WheelLevelL2); gotL3 != 20 || gotL2 != 100 {
				t.Fatalf("after call #2: L3=%d L2=%d, want 20/100", gotL3, gotL2)
			}

			// Call #3 on recovered store: cascades remaining 20 items (L3: 20->0, L2: 100->120).
			if _, err := s2.AdvanceWheelWithStats(ctx, vshard, preCascadeL3MS, CascadeBudget{MaxItems: 50}, nil, func(batch []ColdItem, _ bool) error {
				t.Fatalf("unexpected Phase 3 promotion on call #3: %d items", len(batch))
				return nil
			}); err != nil {
				t.Fatalf("AdvanceWheelWithStats #3: %v", err)
			}
			if gotL3, gotL2 := countWheelLevelItems(s2, vshard, WheelLevelL3), countWheelLevelItems(s2, vshard, WheelLevelL2); gotL3 != 0 || gotL2 != 120 {
				t.Fatalf("after call #3: L3=%d L2=%d, want 0/120", gotL3, gotL2)
			}

			// Drain all 120 items once due and verify zero duplicates and zero loss.
			var promoted []ColdItem
			if _, err := s2.AdvanceWheelWithStats(ctx, vshard, baseDay+2*3600*1000, CascadeBudget{MaxItems: 200}, nil, func(batch []ColdItem, _ bool) error {
				promoted = append(promoted, batch...)
				return nil
			}); err != nil {
				t.Fatalf("AdvanceWheelWithStats drain: %v", err)
			}
			assertAllPromotedExact(t, promoted, items)
			if st := s2.Stats(); st.LiveItems != 0 {
				t.Fatalf("final LiveItems=%d, want 0", st.LiveItems)
			}
		}

		t.Run("SharedSlot", func(t *testing.T) { runSub(t, false) })
		t.Run("DedicatedBlock", func(t *testing.T) { runSub(t, true) })
	})

	t.Run("L2ToL1_MaxBytes_DiskAndRAMStaging", func(t *testing.T) {
		runSub := func(t *testing.T, flushToDisk bool) {
			s, _, clk := openMaintenanceTestStore(t, 4302, 1<<20)
			defer s.Close()
			now := clk.NowMS()
			const vshard VShardID = 1
			ptr := PointerHashFromUint64(4302)

			// Schedule 40 items into the same L2 hour bucket (2 hours out, spread across 2 minutes).
			baseHour := ((now / 3600000) + 2) * 3600000
			items := make([]ColdItem, 40)
			for i := range items {
				minOff := int64(i%2) * 60 * 1000
				items[i] = makeTestItem(uint64(2000+i), ptr, baseHour+minOff+int64(i)*10, now, uint64(100+i), 400)
			}
			itemBytes := int64(ItemRecordOverhead + len(items[0].ItemID) + len(items[0].ConstraintKeys) + len(items[0].Payload))
			const maxBytes int64 = 8192
			wantPerCall := int(maxBytes / itemBytes) // 8192 / 519 = 15
			if wantPerCall <= 0 || wantPerCall >= len(items) {
				t.Fatalf("unexpected wantPerCall=%d for itemBytes=%d", wantPerCall, itemBytes)
			}

			if _, err := s.PutFuture(vshard, items); err != nil {
				t.Fatalf("PutFuture: %v", err)
			}
			if flushToDisk {
				if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
					t.Fatalf("FlushUpTo: %v", err)
				}
			}

			// 2m before baseHour: inside L2 5m pre-cascade window, before L1 is due.
			preCascadeL2MS := baseHour - 2*60*1000
			calls := 0
			prevL1 := 0
			for countWheelLevelItems(s, vshard, WheelLevelL2) > 0 {
				calls++
				if calls > 10 {
					t.Fatalf("L2->L1 MaxBytes cascade did not converge after %d calls", calls)
				}
				if _, err := s.AdvanceWheelWithStats(ctx, vshard, preCascadeL2MS, CascadeBudget{MaxBytes: maxBytes}, nil, func(batch []ColdItem, _ bool) error {
					t.Fatalf("unexpected Phase 3 promotion during L2 pre-cascade: %d items", len(batch))
					return nil
				}); err != nil {
					t.Fatalf("AdvanceWheelWithStats call #%d: %v", calls, err)
				}
				curL1 := countWheelLevelItems(s, vshard, WheelLevelL1)
				curL2 := countWheelLevelItems(s, vshard, WheelLevelL2)
				delta := curL1 - prevL1
				if delta <= 0 || delta > wantPerCall {
					t.Fatalf("call #%d cascaded %d items, want in [1, %d] (L1=%d L2=%d)", calls, delta, wantPerCall, curL1, curL2)
				}
				if curL2 > 0 && delta != wantPerCall {
					t.Fatalf("call #%d mid-segment cascaded %d items, want exact %d", calls, delta, wantPerCall)
				}
				if !flushToDisk && curL2 > 0 {
					// Verify RAM staging slab stayed attached with popping=false and consumedIdx>0.
					s.mu.Lock()
					wb := s.wheel[wheelBucketKey{vshard: vshard, level: WheelLevelL2, bucketTimeSec: baseHour / 1000}]
					if wb == nil || wb.staging == nil || wb.staging.popping || wb.staging.consumedIdx != uint32(curL1) {
						s.mu.Unlock()
						t.Fatalf("call #%d: unexpected RAM staging slab state wb=%+v", calls, wb)
					}
					s.mu.Unlock()
				}
				if st := s.Stats(); st.LiveItems != int64(len(items)) {
					t.Fatalf("call #%d: LiveItems=%d, want %d", calls, st.LiveItems, len(items))
				}
				prevL1 = curL1
			}
			if calls < 3 {
				t.Fatalf("expected >= 3 budgeted calls for 40 items at MaxBytes=%d, got %d", maxBytes, calls)
			}

			// Verify a single oversize item (> MaxBytes) still makes forward progress.
			oversizeItems := []ColdItem{
				makeTestItem(2901, ptr, baseHour+100, now, 501, 10000),
				makeTestItem(2902, ptr, baseHour+60*1000+100, now, 502, 10000),
			}
			if _, err := s.PutFuture(vshard, oversizeItems); err != nil {
				t.Fatalf("PutFuture oversize: %v", err)
			}
			if flushToDisk {
				if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
					t.Fatalf("FlushUpTo oversize: %v", err)
				}
			}
			if _, err := s.AdvanceWheelWithStats(ctx, vshard, preCascadeL2MS, CascadeBudget{MaxBytes: maxBytes}, nil, func(batch []ColdItem, _ bool) error {
				t.Fatalf("unexpected Phase 3 promotion for oversize item")
				return nil
			}); err != nil {
				t.Fatalf("AdvanceWheelWithStats oversize #1: %v", err)
			}
			if gotL2, gotL1 := countWheelLevelItems(s, vshard, WheelLevelL2), countWheelLevelItems(s, vshard, WheelLevelL1); gotL2 != 1 || gotL1 != 41 {
				t.Fatalf("after oversize #1: L2=%d L1=%d, want 1/41", gotL2, gotL1)
			}
			if _, err := s.AdvanceWheelWithStats(ctx, vshard, preCascadeL2MS, CascadeBudget{MaxBytes: maxBytes}, nil, func(batch []ColdItem, _ bool) error {
				t.Fatalf("unexpected Phase 3 promotion for oversize item #2")
				return nil
			}); err != nil {
				t.Fatalf("AdvanceWheelWithStats oversize #2: %v", err)
			}
			if gotL2, gotL1 := countWheelLevelItems(s, vshard, WheelLevelL2), countWheelLevelItems(s, vshard, WheelLevelL1); gotL2 != 0 || gotL1 != 42 {
				t.Fatalf("after oversize #2: L2=%d L1=%d, want 0/42", gotL2, gotL1)
			}

			// Promote all 42 items once due and verify exact set.
			wantAll := append(append([]ColdItem(nil), items...), oversizeItems...)
			var promoted []ColdItem
			if _, err := s.AdvanceWheelWithStats(ctx, vshard, baseHour+2*60*1000, CascadeBudget{MaxItems: 100}, nil, func(batch []ColdItem, _ bool) error {
				promoted = append(promoted, batch...)
				return nil
			}); err != nil {
				t.Fatalf("AdvanceWheelWithStats drain: %v", err)
			}
			assertAllPromotedExact(t, promoted, wantAll)
			if st := s.Stats(); st.LiveItems != 0 {
				t.Fatalf("final LiveItems=%d, want 0", st.LiveItems)
			}
		}

		t.Run("DiskSegment", func(t *testing.T) { runSub(t, true) })
		t.Run("RAMStagingSlab", func(t *testing.T) { runSub(t, false) })
	})

	t.Run("Phase1CascadeBudgetDoesNotStarvePhase3DueL1", func(t *testing.T) {
		s, _, clk := openMaintenanceTestStore(t, 4303, 1<<20)
		defer s.Close()
		now := clk.NowMS()
		const vshard VShardID = 1
		ptr := PointerHashFromUint64(4303)

		// Put 120 items into L3 (baseDay, spread across 2 hours).
		baseDay := ((now / 86400000) + 2) * 86400000
		l3Items := make([]ColdItem, 120)
		for i := range l3Items {
			hourOff := int64(i%2) * 3600 * 1000
			l3Items[i] = makeTestItem(uint64(3000+i), ptr, baseDay+hourOff+int64(i)*10, now, uint64(10+i), 128)
		}
		if _, err := s.PutFuture(vshard, l3Items); err != nil {
			t.Fatalf("PutFuture L3: %v", err)
		}

		// Advance clock to 20m before baseDay and schedule 15 items at baseDay - 12m (8m out -> L1).
		l1PutNow := baseDay - 20*60*1000
		clk.Advance(time.Duration(l1PutNow-now) * time.Millisecond)
		dueL1AtMS := baseDay - 12*60*1000
		l1Items := make([]ColdItem, 15)
		for i := range l1Items {
			l1Items[i] = makeTestItem(uint64(4000+i), ptr, dueL1AtMS+int64(i)*10, l1PutNow, uint64(200+i), 128)
		}
		if _, err := s.PutFuture(vshard, l1Items); err != nil {
			t.Fatalf("PutFuture L1: %v", err)
		}
		if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}
		if gotL3, gotL1 := countWheelLevelItems(s, vshard, WheelLevelL3), countWheelLevelItems(s, vshard, WheelLevelL1); gotL3 != 120 || gotL1 != 15 {
			t.Fatalf("initial L3=%d L1=%d, want 120/15", gotL3, gotL1)
		}

		// Advance at baseDay - 10m with MaxItems=50:
		// - Phase 1 (L3->L2) MUST hit CascadeBudget after 50 items (leaving 70 in L3, 50 in L2).
		// - Phase 3 MUST STILL promote all 15 already-due L1 items without starvation!
		var promotedL1 []ColdItem
		adv, err := s.AdvanceWheelWithStats(ctx, vshard, baseDay-10*60*1000, CascadeBudget{MaxItems: 50}, nil, func(batch []ColdItem, _ bool) error {
			promotedL1 = append(promotedL1, batch...)
			return nil
		})
		if err != nil {
			t.Fatalf("AdvanceWheelWithStats: %v", err)
		}
		if gotL3, gotL2 := countWheelLevelItems(s, vshard, WheelLevelL3), countWheelLevelItems(s, vshard, WheelLevelL2); gotL3 != 70 || gotL2 != 50 {
			t.Fatalf("after budgeted tick: L3=%d L2=%d, want 70/50", gotL3, gotL2)
		}
		if adv.Promoted != 15 {
			t.Fatalf("Phase 3 starved by Phase 1 cascade budget: promoted=%d, want 15", adv.Promoted)
		}
		assertAllPromotedExact(t, promotedL1, l1Items)
		if gotL1 := countWheelLevelItems(s, vshard, WheelLevelL1); gotL1 != 0 {
			t.Fatalf("remaining L1=%d, want 0", gotL1)
		}
		if st := s.Stats(); st.LiveItems != 120 {
			t.Fatalf("LiveItems=%d, want 120", st.LiveItems)
		}
	})
}

// TestSeparate0x11SharedPoolsWheelDoesNotPinFIFOPopWatermarks verifies that
// FIFO and Wheel 0x11 shared slabs use strictly separate active pools and that
// a long-lived L3 wheel item in a wheel 0x11 block (epoch E1) NEVER pins
// transient FIFO popWatermarks once the FIFO 0x11 blocks recycle.
func TestSeparate0x11SharedPoolsWheelDoesNotPinFIFOPopWatermarks(t *testing.T) {
	ctx := context.Background()
	s, fs, clk := openMaintenanceTestStore(t, 4401, 1<<20)
	now := clk.NowMS()
	const vshard VShardID = 1

	// 1. Put a long-lived L3 wheel item (365 days out) into the wheel 0x11 pool.
	wheelAtMS := now + 365*86400*1000
	wheelItem := makeTestItem(1, PointerHashFromUint64(9001), wheelAtMS, now, 10, 512)
	if _, err := s.PutFuture(vshard, []ColdItem{wheelItem}); err != nil {
		t.Fatalf("PutFuture L3 wheel item: %v", err)
	}
	if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo wheel item: %v", err)
	}

	s.mu.Lock()
	wheelWriter := s.activeSharedWheel[sharedActiveKey{vshard: vshard, parked: false}]
	if wheelWriter == nil {
		s.mu.Unlock()
		t.Fatal("expected wheel item to allocate an activeSharedWheel writer")
	}
	if s.activeSharedFIFO[sharedActiveKey{vshard: vshard, parked: false}] != nil {
		s.mu.Unlock()
		t.Fatal("wheel PutFuture must not allocate an activeSharedFIFO writer")
	}
	wheelBlockID := wheelWriter.blockID
	wheelMeta := s.blocks[wheelBlockID]
	if wheelMeta == nil || wheelMeta.SharedOwnerKind != sharedKindWheel {
		s.mu.Unlock()
		t.Fatalf("expected wheel 0x11 block %d SharedOwnerKind=sharedKindWheel, got %+v", wheelBlockID, wheelMeta)
	}
	wheelEpoch := wheelMeta.BlockEpoch
	s.mu.Unlock()

	// 2. Append, flush, and pop 50 transient FIFO pointers in the 0x11 FIFO pool,
	// then write a checkpoint so their FIFO 0x11 block(s) physically recycle.
	const numPtrs = 50
	lsn := uint64(100)
	for i := 0; i < numPtrs; i++ {
		ptr := PointerHashFromUint64(uint64(10000 + i))
		lsn++
		it := makeTestItem(uint64(10000+i), ptr, now+int64(i), now, lsn, 512)
		if _, err := s.AppendFIFO(vshard, ptr, LaneNormal, false, []ColdItem{it}); err != nil {
			t.Fatalf("AppendFIFO ptr %d: %v", i, err)
		}
	}
	if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo FIFO items: %v", err)
	}

	s.mu.Lock()
	fifoWriter := s.activeSharedFIFO[sharedActiveKey{vshard: vshard, parked: false}]
	if fifoWriter == nil {
		s.mu.Unlock()
		t.Fatal("expected FIFO items to allocate an activeSharedFIFO writer")
	}
	if fifoWriter.blockID == wheelBlockID {
		s.mu.Unlock()
		t.Fatalf("FIFO shared block %d collided with Wheel shared block %d", fifoWriter.blockID, wheelBlockID)
	}
	fifoMeta := s.blocks[fifoWriter.blockID]
	if fifoMeta == nil || fifoMeta.SharedOwnerKind != sharedKindFIFO {
		s.mu.Unlock()
		t.Fatalf("expected FIFO 0x11 block %d SharedOwnerKind=sharedKindFIFO, got %+v", fifoWriter.blockID, fifoMeta)
	}
	s.mu.Unlock()

	// Pop all 50 transient FIFO pointers.
	for i := 0; i < numPtrs; i++ {
		ptr := PointerHashFromUint64(uint64(10000 + i))
		var dst []ColdItem
		ps, err := s.PopFIFO(ctx, vshard, ptr, LaneNormal, 10, 1<<20, nil, &dst)
		if err != nil {
			t.Fatalf("PopFIFO ptr %d: %v", i, err)
		}
		if ps.ItemsPopped != 1 || len(dst) != 1 {
			t.Fatalf("PopFIFO ptr %d: got %d items, want 1", i, ps.ItemsPopped)
		}
	}

	// Write a 0x13 checkpoint so deferred-free FIFO 0x11 block(s) physically recycle
	// and trigger pruneWatermarksLocked.
	if err := s.WriteCheckpoint(ctx, vshard, CheckpointData{
		CheckpointLSN:      lsn,
		PersistedCommitLSN: lsn,
		Payload:            []byte("separate-0x11-pools"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}

	// Verify the old L3 wheel 0x11 block (epoch E1) is STILL live, yet ALL 50
	// transient FIFO popWatermarks pruned completely to 0!
	s.mu.Lock()
	if curWheel := s.blocks[wheelBlockID]; curWheel == nil || curWheel.BlockEpoch != wheelEpoch ||
		(curWheel.State != BlockStateActive && curWheel.State != BlockStateSealed) || curWheel.LiveSlots != 1 {
		s.mu.Unlock()
		t.Fatalf("expected L3 wheel 0x11 block %d (epoch %d) to remain live with 1 slot, got %+v", wheelBlockID, wheelEpoch, curWheel)
	}
	if len(s.popWatermarks) != 0 || len(s.popWatermarkBlockEpoch) != 0 || len(s.popWatermarkSharedEpoch) != 0 {
		wmLen := len(s.popWatermarks)
		epLen := len(s.popWatermarkBlockEpoch)
		shLen := len(s.popWatermarkSharedEpoch)
		s.mu.Unlock()
		t.Fatalf("L3 wheel 0x11 block pinned FIFO popWatermarks: popWatermarks=%d blockEpoch=%d sharedEpoch=%d (want 0/0/0)",
			wmLen, epLen, shLen)
	}
	s.mu.Unlock()

	// Crash + recover and confirm recovered wheel 0x11 block still infers
	// SharedOwnerKind=SlotOwnerWheel, popWatermarks remain empty, and L3 item drains intact.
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

	s2.mu.Lock()
	recWheel := s2.blocks[wheelBlockID]
	if recWheel == nil || recWheel.SharedOwnerKind != sharedKindWheel {
		s2.mu.Unlock()
		t.Fatalf("recovered wheel 0x11 block %d lost SharedOwnerKind=sharedKindWheel: %+v", wheelBlockID, recWheel)
	}
	if len(s2.popWatermarks) != 0 {
		wmLen := len(s2.popWatermarks)
		s2.mu.Unlock()
		t.Fatalf("recovered popWatermarks=%d, want 0", wmLen)
	}
	s2.mu.Unlock()

	var promoted []ColdItem
	adv, err := s2.AdvanceWheelWithStats(ctx, vshard, wheelAtMS+1000, CascadeBudget{MaxItems: 100}, nil, func(batch []ColdItem, _ bool) error {
		promoted = append(promoted, batch...)
		return nil
	})
	if err != nil {
		t.Fatalf("AdvanceWheelWithStats after recovery: %v", err)
	}
	if adv.Promoted != 1 || len(promoted) != 1 {
		t.Fatalf("expected 1 L3 wheel item promoted after recovery, got promoted=%d len=%d", adv.Promoted, len(promoted))
	}
	assertItemsEqual(t, promoted[0], wheelItem)
}

// TestDefragAgeBasedRewriteAdvancesMinLiveSegmentLSNAcrossCrash verifies that
// DefragStepItems with MinAgeRewriteLSN + ScrubBarrierLSN rewrites 100%-live old
// sealed 0x12 dedicated blocks and 0x11 shared-slab slots, advancing
// MinLiveSegmentLSN() to ScrubBarrierLSN without mutating ColdItem.EnqueueLSN,
// and that the persisted ScrubBarrierLSN survives WriteCheckpoint + SimFS.Crash +
// Recover across both unsealed 0x11 (SharedSlotHeader), sealed 0x11 (SlotDirEntry),
// and sealed 0x12 (BlockHeader) paths.
func TestDefragAgeBasedRewriteAdvancesMinLiveSegmentLSNAcrossCrash(t *testing.T) {
	ctx := context.Background()
	s, fs, clk := openMaintenanceTestStore(t, 4402, 1<<20)
	now := clk.NowMS()
	const vshard VShardID = 1
	ptr := PointerHashFromUint64(4402)

	// Put 2 large L3 items (> SharedSlotPayloadCap each) into day+2 so they open
	// a dedicated 0x12 block and stay > SharedSlotPayloadCap (0x12 -> 0x12) on rewrite.
	day2 := ((now / 86400000) + 2) * 86400000
	dedItems := []ColdItem{
		makeTestItem(5001, ptr, day2+1000, now, 10, SharedSlotPayloadCap+100),
		makeTestItem(5002, ptr, day2+2000, now, 10, SharedSlotPayloadCap+100),
	}
	if _, err := s.PutFuture(vshard, dedItems); err != nil {
		t.Fatalf("PutFuture L3 0x12 items: %v", err)
	}

	// Put 2 small L3 items into day+3 so they land in a 0x11 wheel shared slot.
	day3 := ((now / 86400000) + 3) * 86400000
	sharedItems := []ColdItem{
		makeTestItem(5003, ptr, day3+1000, now, 10, 512),
		makeTestItem(5004, ptr, day3+2000, now, 10, 512),
	}
	if _, err := s.PutFuture(vshard, sharedItems); err != nil {
		t.Fatalf("PutFuture L3 0x11 items: %v", err)
	}

	if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo initial L3 items: %v", err)
	}

	// Seal both the active 0x12 dedicated block and the active 0x11 wheel shared block.
	s.mu.Lock()
	var dbs []*dedicatedBuf
	for db := s.dedicatedHead; db != nil; db = db.lruNext {
		dbs = append(dbs, db)
	}
	for _, db := range dbs {
		if err := s.flushDedicatedLocked(db, true); err != nil {
			s.mu.Unlock()
			t.Fatalf("seal 0x12 block: %v", err)
		}
	}
	var writers []*sharedBlockWriter
	for _, w := range s.activeSharedWheel {
		writers = append(writers, w)
	}
	for _, w := range writers {
		if err := s.sealSharedWriterLocked(w); err != nil {
			s.mu.Unlock()
			t.Fatalf("seal 0x11 wheel block: %v", err)
		}
	}
	s.mu.Unlock()

	if got := s.MinLiveSegmentLSN(vshard); got != 10 {
		t.Fatalf("initial MinLiveSegmentLSN=%d, want 10", got)
	}

	// Run age-based DefragStepItems with 100%-live isDead (returns false for every item).
	// Both the sealed 0x12 block and the sealed 0x11 wheel block must be rewritten!
	ds, err := s.DefragStepItems(ctx, DefragOptions{
		NowMS:            now,
		MinAgeRewriteLSN: 1000,
		ScrubBarrierLSN:  5000,
		MaxScrubBlocks:   8,
	}, func(*ColdItem) bool { return false })
	if err != nil {
		t.Fatalf("DefragStepItems age-rewrite: %v", err)
	}
	if ds.BlocksReclaimed != 2 {
		t.Fatalf("expected 2 blocks reclaimed (0x12 + 0x11), got %+v", ds)
	}
	if len(ds.DroppedKeys) != 0 {
		t.Fatalf("expected 0 dropped keys on 100%%-live rewrite, got %d", len(ds.DroppedKeys))
	}
	if got := s.MinLiveSegmentLSN(vshard); got != 5000 {
		t.Fatalf("MinLiveSegmentLSN after age-rewrite=%d, want 5000", got)
	}

	// Re-running DefragStepItems with the same threshold & barrier must be a no-op (no rewrite loop).
	ds2, err := s.DefragStepItems(ctx, DefragOptions{
		NowMS:            now,
		MinAgeRewriteLSN: 1000,
		ScrubBarrierLSN:  5000,
		MaxScrubBlocks:   8,
	}, func(*ColdItem) bool { return false })
	if err != nil {
		t.Fatalf("DefragStepItems repeat: %v", err)
	}
	if ds2.BlocksReclaimed != 0 {
		t.Fatalf("expected 0 blocks reclaimed on repeat pass, got %+v", ds2)
	}

	// Crash #1: checkpoint while replacement 0x11 block is STILL UNSEALED
	// (verifies SharedSlotHeader.ScrubBarrierLSN on unsealed 0x11 + BlockHeader.ScrubBarrierLSN on 0x12).
	if err := s.WriteCheckpoint(ctx, vshard, CheckpointData{
		CheckpointLSN:      5000,
		PersistedCommitLSN: 5000,
		Payload:            []byte("age-rewrite-unsealed-0x11"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint #1: %v", err)
	}
	_ = s.Close()
	fs.Crash(sim.PowerLossDropAll)

	s2, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Reopen #1: %v", err)
	}
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover #1: %v", err)
	}
	if got := s2.MinLiveSegmentLSN(vshard); got != 5000 {
		_ = s2.Close()
		t.Fatalf("MinLiveSegmentLSN after crash #1 (unsealed 0x11 + sealed 0x12)=%d, want 5000", got)
	}

	// Crash #2: trigger a second age-rewrite to ScrubBarrierLSN=9000, explicitly SEAL
	// the replacement 0x11 block so SlotDirEntry.ScrubBarrierLSN is written to Pages 1022..1023,
	// checkpoint, crash, and recover!
	ds3, err := s2.DefragStepItems(ctx, DefragOptions{
		NowMS:            now,
		MinAgeRewriteLSN: 6000,
		ScrubBarrierLSN:  9000,
		MaxScrubBlocks:   8,
	}, func(*ColdItem) bool { return false })
	if err != nil {
		_ = s2.Close()
		t.Fatalf("DefragStepItems second age-rewrite: %v", err)
	}
	if ds3.BlocksReclaimed != 2 {
		_ = s2.Close()
		t.Fatalf("expected 2 blocks reclaimed on second age-rewrite, got %+v", ds3)
	}
	s2.mu.Lock()
	var w2s []*sharedBlockWriter
	for _, w := range s2.activeSharedWheel {
		w2s = append(w2s, w)
	}
	for _, w := range w2s {
		if err := s2.sealSharedWriterLocked(w); err != nil {
			s2.mu.Unlock()
			_ = s2.Close()
			t.Fatalf("seal replacement 0x11 wheel block: %v", err)
		}
	}
	s2.mu.Unlock()

	if got := s2.MinLiveSegmentLSN(vshard); got != 9000 {
		_ = s2.Close()
		t.Fatalf("MinLiveSegmentLSN after second age-rewrite=%d, want 9000", got)
	}
	if err := s2.WriteCheckpoint(ctx, vshard, CheckpointData{
		CheckpointLSN:      9000,
		PersistedCommitLSN: 9000,
		Payload:            []byte("age-rewrite-sealed-0x11"),
	}); err != nil {
		_ = s2.Close()
		t.Fatalf("WriteCheckpoint #2: %v", err)
	}
	_ = s2.Close()
	fs.Crash(sim.PowerLossDropAll)

	s3, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Reopen #2: %v", err)
	}
	defer s3.Close()
	if err := s3.Recover(ctx); err != nil {
		t.Fatalf("Recover #2: %v", err)
	}
	if got := s3.MinLiveSegmentLSN(vshard); got != 9000 {
		t.Fatalf("MinLiveSegmentLSN after crash #2 (sealed 0x11 SlotDir + sealed 0x12)=%d, want 9000", got)
	}

	// Drain all 4 items via AdvanceWheel and verify every surviving item kept EnqueueLSN == 10 untouched!
	var promoted []ColdItem
	adv, err := s3.AdvanceWheelWithStats(ctx, vshard, day3+10_000, CascadeBudget{MaxItems: 100}, nil, func(batch []ColdItem, _ bool) error {
		promoted = append(promoted, batch...)
		return nil
	})
	if err != nil {
		t.Fatalf("AdvanceWheelWithStats drain: %v", err)
	}
	wantAll := append(append([]ColdItem(nil), dedItems...), sharedItems...)
	if adv.Promoted != len(wantAll) || len(promoted) != len(wantAll) {
		t.Fatalf("drained %d items (promoted=%d), want %d", len(promoted), adv.Promoted, len(wantAll))
	}
	wantByKey := make(map[ItemKey]ColdItem, len(wantAll))
	for _, it := range wantAll {
		wantByKey[it.ItemIDHash] = it
	}
	seen := make(map[ItemKey]bool, len(promoted))
	for _, it := range promoted {
		want, ok := wantByKey[it.ItemIDHash]
		if !ok {
			t.Fatalf("unexpected promoted item %s", it.ItemIDHash)
		}
		if seen[it.ItemIDHash] {
			t.Fatalf("duplicate promoted item %s", it.ItemIDHash)
		}
		seen[it.ItemIDHash] = true
		assertItemsEqual(t, it, want)
		if it.EnqueueLSN != 10 {
			t.Fatalf("surviving item %s had mutated EnqueueLSN=%d, want 10", it.ItemIDHash, it.EnqueueLSN)
		}
	}
	if st := s3.Stats(); st.LiveItems != 0 {
		t.Fatalf("final LiveItems=%d, want 0", st.LiveItems)
	}
}

// TestSealSharedWriterStaleEpochNoCorrupt verifies that calling
// syncSharedWriterLocked or sealSharedWriterLocked with a stale
// *sharedBlockWriter whose blockID has already been recycled and reallocated at
// a newer BlockEpoch (with a new activeWriter) is a safe no-op and never seals,
// frees, or corrupts the reallocated block.
func TestSealSharedWriterStaleEpochNoCorrupt(t *testing.T) {
	ctx := context.Background()
	s, fs, clk := openMaintenanceTestStore(t, 4403, 1<<20)
	now := clk.NowMS()
	const vshard VShardID = 1
	ptr1 := PointerHashFromUint64(9001)
	ptr2 := PointerHashFromUint64(9002)

	// 1. Allocate a 0x11 FIFO shared block (blockID B, epoch E1) via AppendFIFO + FlushUpTo.
	it1 := makeTestItem(9101, ptr1, now, now, 10, 256)
	if _, err := s.AppendFIFO(vshard, ptr1, LaneNormal, false, []ColdItem{it1}); err != nil {
		t.Fatalf("AppendFIFO #1: %v", err)
	}
	if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo #1: %v", err)
	}

	ak := sharedActiveKey{vshard: vshard, parked: false}
	s.mu.Lock()
	wOld := s.activeSharedFIFO[ak]
	if wOld == nil {
		s.mu.Unlock()
		t.Fatal("expected activeSharedFIFO writer for first block")
	}
	blockID := wOld.blockID
	oldEpoch := wOld.blockEpoch
	// Take a snapshot copy representing a stale writer that has unsynced slots,
	// plus another stale copy with nextSlot == 0 (which used to call freeBlockLocked!).
	staleWithSlot := *wOld
	staleWithSlot.syncedSlot = 0
	staleEmpty := *wOld
	staleEmpty.nextSlot = 0
	staleEmpty.syncedSlot = 0
	s.mu.Unlock()

	// 2. Drain block B and write a checkpoint so block B physically recycles into s.freeBlocks.
	var popped1 []ColdItem
	ps1, err := s.PopFIFO(ctx, vshard, ptr1, LaneNormal, 10, 1<<20, nil, &popped1)
	if err != nil || ps1.ItemsPopped != 1 {
		t.Fatalf("PopFIFO #1: ps=%+v err=%v", ps1, err)
	}
	if err := s.WriteCheckpoint(ctx, vshard, CheckpointData{
		CheckpointLSN:      10,
		PersistedCommitLSN: 10,
		Payload:            []byte("recycle-block-b"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}

	// 3. Append a new item and flush so block B is reallocated at a newer epoch E2 > E1.
	it2 := makeTestItem(9102, ptr2, now+1000, now, 20, 256)
	if _, err := s.AppendFIFO(vshard, ptr2, LaneNormal, false, []ColdItem{it2}); err != nil {
		t.Fatalf("AppendFIFO #2: %v", err)
	}
	if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo #2: %v", err)
	}

	s.mu.Lock()
	wNew := s.activeSharedFIFO[ak]
	if wNew == nil || wNew.blockID != blockID || wNew.blockEpoch <= oldEpoch {
		s.mu.Unlock()
		t.Fatalf("expected reallocated blockID=%d at epoch > %d, got wNew=%+v", blockID, oldEpoch, wNew)
	}
	newEpoch := wNew.blockEpoch
	curMeta := s.blocks[blockID]
	if curMeta == nil || curMeta.State != BlockStateActive || curMeta.activeWriter != wNew {
		s.mu.Unlock()
		t.Fatalf("unexpected reallocated meta before stale calls: %+v", curMeta)
	}

	// 4. Invoke syncSharedWriterLocked and sealSharedWriterLocked with stale writers
	// (both non-empty and empty) pointing at the reused blockID with oldEpoch.
	if err := s.syncSharedWriterLocked(&staleWithSlot); err != nil {
		s.mu.Unlock()
		t.Fatalf("syncSharedWriterLocked(staleWithSlot): %v", err)
	}
	if err := s.sealSharedWriterLocked(&staleWithSlot); err != nil {
		s.mu.Unlock()
		t.Fatalf("sealSharedWriterLocked(staleWithSlot): %v", err)
	}
	if err := s.sealSharedWriterLocked(&staleEmpty); err != nil {
		s.mu.Unlock()
		t.Fatalf("sealSharedWriterLocked(staleEmpty): %v", err)
	}

	// 5. Verify the reallocated block and its active writer were completely untouched.
	afterMeta := s.blocks[blockID]
	if afterMeta != curMeta ||
		afterMeta.BlockEpoch != newEpoch ||
		afterMeta.State != BlockStateActive ||
		afterMeta.activeWriter != wNew ||
		s.activeSharedFIFO[ak] != wNew {
		s.mu.Unlock()
		t.Fatalf("stale writer call corrupted reallocated block %d: meta=%+v activeMap=%p wantWriter=%p",
			blockID, afterMeta, s.activeSharedFIFO[ak], wNew)
	}
	s.mu.Unlock()

	// 6. Verify item #2 survives crash + recovery intact (no stale Page-1023 dir written).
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
	var popped2 []ColdItem
	ps2, err := s2.PopFIFO(ctx, vshard, ptr2, LaneNormal, 10, 1<<20, nil, &popped2)
	if err != nil || ps2.ItemsPopped != 1 || len(popped2) != 1 {
		t.Fatalf("PopFIFO #2 after recover: ps=%+v len=%d err=%v", ps2, len(popped2), err)
	}
	assertItemsEqual(t, popped2[0], it2)
}

// TestDefragCanStampScrubBarrierSuppressesAdvance verifies that when
// DefragOptions.CanStampScrubBarrier returns false (e.g. an inconclusive isDead
// check occurred while scanning a block), DefragStepItems preserves each
// original segment's ScrubBarrierLSN instead of advancing it on both 0x12
// dedicated blocks and 0x11 shared blocks, and advances normally once
// CanStampScrubBarrier returns true.
func TestDefragCanStampScrubBarrierSuppressesAdvance(t *testing.T) {
	ctx := context.Background()
	s, _, clk := openMaintenanceTestStore(t, 4404, 1<<20)
	now := clk.NowMS()
	const vshard VShardID = 1
	ptr := PointerHashFromUint64(4404)

	day2 := ((now / 86400000) + 2) * 86400000
	dedItems := []ColdItem{
		makeTestItem(6001, ptr, day2+1000, now, 10, SharedSlotPayloadCap+100),
		makeTestItem(6002, ptr, day2+2000, now, 10, SharedSlotPayloadCap+100),
	}
	if _, err := s.PutFuture(vshard, dedItems); err != nil {
		t.Fatalf("PutFuture 0x12: %v", err)
	}
	day3 := ((now / 86400000) + 3) * 86400000
	sharedItems := []ColdItem{
		makeTestItem(6003, ptr, day3+1000, now, 10, 512),
		makeTestItem(6004, ptr, day3+2000, now, 10, 512),
	}
	if _, err := s.PutFuture(vshard, sharedItems); err != nil {
		t.Fatalf("PutFuture 0x11: %v", err)
	}
	if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}

	// Seal active writers so both blocks enter DefragStepItems.
	sealAll := func() {
		s.mu.Lock()
		var dbs []*dedicatedBuf
		for db := s.dedicatedHead; db != nil; db = db.lruNext {
			dbs = append(dbs, db)
		}
		for _, db := range dbs {
			if err := s.flushDedicatedLocked(db, true); err != nil {
				s.mu.Unlock()
				t.Fatalf("flushDedicatedLocked: %v", err)
			}
		}
		var writers []*sharedBlockWriter
		for _, w := range s.activeSharedWheel {
			writers = append(writers, w)
		}
		for _, w := range writers {
			if err := s.sealSharedWriterLocked(w); err != nil {
				s.mu.Unlock()
				t.Fatalf("sealSharedWriterLocked: %v", err)
			}
		}
		s.mu.Unlock()
	}
	sealAll()

	// 1. Pass with CanStampScrubBarrier returning false (simulating an
	// inconclusive isDead check): even though blocks are rewritten, ScrubBarrierLSN
	// must NOT advance from 0 -> 5000.
	var isDeadCalls atomic.Int64
	var canStampCalls atomic.Int64
	ds1, err := s.DefragStepItems(ctx, DefragOptions{
		NowMS:            now,
		MinAgeRewriteLSN: 1000,
		ScrubBarrierLSN:  5000,
		MaxScrubBlocks:   8,
		CanStampScrubBarrier: func() bool {
			if isDeadCalls.Load() == 0 {
				t.Errorf("CanStampScrubBarrier called before isDead evaluated any items")
			}
			canStampCalls.Add(1)
			return false
		},
	}, func(*ColdItem) bool {
		isDeadCalls.Add(1)
		return false
	})
	if err != nil {
		t.Fatalf("DefragStepItems(canStamp=false): %v", err)
	}
	if ds1.BlocksReclaimed != 2 {
		t.Fatalf("expected 2 blocks rewritten, got %+v", ds1)
	}
	if canStampCalls.Load() != 2 {
		t.Fatalf("expected CanStampScrubBarrier called once per block (2), got %d", canStampCalls.Load())
	}
	if got := s.MinLiveSegmentLSN(vshard); got != 10 {
		t.Fatalf("MinLiveSegmentLSN advanced despite CanStampScrubBarrier=false: got %d, want 10", got)
	}
	s.mu.Lock()
	for _, wb := range s.wheel {
		for _, seg := range wb.segs {
			if seg.live && seg.scrubBarrierLSN != 0 {
				s.mu.Unlock()
				t.Fatalf("expected seg.scrubBarrierLSN=0 when suppressed, got %d", seg.scrubBarrierLSN)
			}
		}
	}
	s.mu.Unlock()

	// 2. Pass with CanStampScrubBarrier returning true advances ScrubBarrierLSN to 5000.
	sealAll()
	ds2, err := s.DefragStepItems(ctx, DefragOptions{
		NowMS:                now,
		MinAgeRewriteLSN:     1000,
		ScrubBarrierLSN:      5000,
		MaxScrubBlocks:       8,
		CanStampScrubBarrier: func() bool { return true },
	}, func(*ColdItem) bool { return false })
	if err != nil {
		t.Fatalf("DefragStepItems(canStamp=true): %v", err)
	}
	if ds2.BlocksReclaimed != 2 {
		t.Fatalf("expected 2 blocks rewritten on conclusive pass, got %+v", ds2)
	}
	if got := s.MinLiveSegmentLSN(vshard); got != 5000 {
		t.Fatalf("MinLiveSegmentLSN after conclusive pass=%d, want 5000", got)
	}

	// 3. Subsequent inconclusive pass targeting barrier=9000 must preserve existing
	// scrubBarrierLSN=5000 (neither advancing to 9000 nor regressing to 0).
	sealAll()
	ds3, err := s.DefragStepItems(ctx, DefragOptions{
		NowMS:                now,
		MinAgeRewriteLSN:     6000,
		ScrubBarrierLSN:      9000,
		MaxScrubBlocks:       8,
		CanStampScrubBarrier: func() bool { return false },
	}, func(*ColdItem) bool { return false })
	if err != nil {
		t.Fatalf("DefragStepItems(second inconclusive pass): %v", err)
	}
	if ds3.BlocksReclaimed != 2 {
		t.Fatalf("expected 2 blocks rewritten on second inconclusive pass, got %+v", ds3)
	}
	if got := s.MinLiveSegmentLSN(vshard); got != 5000 {
		t.Fatalf("MinLiveSegmentLSN after second inconclusive pass=%d, want preserved 5000", got)
	}
}

// TestMixedSharedBlockRecoveryBitmaskProtectsBothWatermarks verifies that a
// recovered legacy/pre-split 0x11 block containing BOTH SlotOwnerFIFO and
// SlotOwnerWheel slots sets SharedOwnerKind = sharedKindFIFO|sharedKindWheel
// regardless of slot ordering, so pruneWatermarksLocked preserves BOTH FIFO
// popWatermarks and wheelSeqWatermarks while that mixed block remains live.
func TestMixedSharedBlockRecoveryBitmaskProtectsBothWatermarks(t *testing.T) {
	s, _, clk := openMaintenanceTestStore(t, 4405, 1<<20)
	now := clk.NowMS()
	const vshard VShardID = 1

	for _, tc := range []struct {
		name       string
		firstKind  uint8
		secondKind uint8
	}{
		{name: "WheelThenFIFO", firstKind: SlotOwnerWheel, secondKind: SlotOwnerFIFO},
		{name: "FIFOThenWheel", firstKind: SlotOwnerFIFO, secondKind: SlotOwnerWheel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.mu.Lock()
			defer s.mu.Unlock()

			const mixedBlockID uint32 = 700
			const mixedEpoch uint64 = 50
			meta := &BlockMeta{
				BlockID:       mixedBlockID,
				BlockEpoch:    mixedEpoch,
				BlockType:     BlockTypeFIFOSharedSlab,
				State:         BlockStateSealed,
				VShard:        vshard,
				MinAtMS:       EmptyWatermarkMS,
				MaxAtMS:       math.MinInt64,
				MinGroupTS:    math.MaxInt64,
				MinEnqueueLSN: math.MaxUint64,
			}
			s.blocks[mixedBlockID] = meta

			attach := func(slotIdx uint16, kind uint8) {
				if kind == SlotOwnerFIFO {
					s.attachRecoveredSharedSlotLocked(meta, slotIdx, false, SlotOwnerFIFO, uint8(LaneNormal), vshard,
						PointerHashFromUint64(8801), 0, 1, now, now, now, now, 10, 10, 0, 1, 64)
				} else {
					s.attachRecoveredSharedSlotLocked(meta, slotIdx, false, SlotOwnerWheel, WheelLevelL2, vshard,
						PointerHash{}, (now/3600000+2)*3600, 1, now+7200000, now+7200000, now, now, 10, 10, 0, 1, 64)
				}
			}
			attach(0, tc.firstKind)
			attach(1, tc.secondKind)

			wantMask := sharedKindFIFO | sharedKindWheel
			if meta.SharedOwnerKind != wantMask {
				t.Fatalf("mixed 0x11 block SharedOwnerKind=%b, want %b", meta.SharedOwnerKind, wantMask)
			}

			// Seed drained FIFO and wheel watermarks at epoch >= mixedEpoch;
			// neither may be pruned while the mixed block is live.
			fifoKey := ptrLaneKey{vshard: vshard, ptr: PointerHashFromUint64(9901), lane: LaneNormal}
			wheelKey := wheelBucketKey{vshard: vshard, level: WheelLevelL1, bucketTimeSec: (now/60000 + 5) * 60}
			s.popWatermarks[fifoKey] = 3
			s.popWatermarkBlockEpoch[fifoKey] = mixedEpoch
			s.popWatermarkSharedEpoch[fifoKey] = mixedEpoch
			s.wheelSeqWatermarks[wheelKey] = 4
			s.wheelSeqWatermarkBlockEpoch[wheelKey] = mixedEpoch

			s.pruneWatermarksLocked(vshard)

			if _, ok := s.popWatermarks[fifoKey]; !ok {
				t.Fatalf("pruneWatermarksLocked prematurely dropped FIFO popWatermark despite mixed 0x11 block")
			}
			if _, ok := s.wheelSeqWatermarks[wheelKey]; !ok {
				t.Fatalf("pruneWatermarksLocked prematurely dropped wheelSeqWatermark despite mixed 0x11 block")
			}

			// Clean up synthetic state between subtests.
			delete(s.blocks, mixedBlockID)
			delete(s.popWatermarks, fifoKey)
			delete(s.popWatermarkBlockEpoch, fifoKey)
			delete(s.popWatermarkSharedEpoch, fifoKey)
			delete(s.wheelSeqWatermarks, wheelKey)
			delete(s.wheelSeqWatermarkBlockEpoch, wheelKey)
			delete(s.fifos, ptrLaneKey{vshard: vshard, ptr: PointerHashFromUint64(8801), lane: LaneNormal})
			delete(s.wheel, wheelBucketKey{vshard: vshard, level: WheelLevelL2, bucketTimeSec: (now/3600000 + 2) * 3600})
			s.wheelIndexDeleteLocked(vshard, WheelLevelL2, (now/3600000+2)*3600)
		})
	}
}

// TestCascadeLevelPartialErrorNoDuplicationOrLostSkips verifies that when
// putWheelItemLocked fails partway through cascadeLevel (on both a disk segment
// and a RAM staging slab), already-processed skips are reported in stats,
// already-cascaded live items advance consumedIdx and LiveItems cleanly (zero
// duplication on retry and zero LiveItems drift), and retry completes intact.
func TestCascadeLevelPartialErrorNoDuplicationOrLostSkips(t *testing.T) {
	ctx := context.Background()

	runMode := func(t *testing.T, flushSourceToDisk bool) {
		fs := sim.NewSimFS(sim.NewRand(4406))
		fs.SetRequireAlignedIO(PageSize)
		clk := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
		maxStaging := int64(SharedSlotSize)
		if !flushSourceToDisk {
			// 1 slab for the L2 source bucket + 1 slab for the 1st L1 destination bucket;
			// the 2nd L1 destination bucket forces an eviction write that hits InjectWriteError.
			maxStaging = 2 * SharedSlotSize
		}
		s, err := Open(Options{
			FS:              fs,
			Clock:           clk,
			SyncIO:          true,
			MaxStagingBytes: maxStaging,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer s.Close()

		const vshard VShardID = 1
		now := clk.NowMS()
		ptr := PointerHashFromUint64(4406)

		// Put 4 items into the same L2 (1h) bucket: [skip0, live1, skip2, live3].
		// live1 and live3 fall into DIFFERENT L1 (1m) child buckets so cascading
		// live1 succeeds in RAM and cascading live3 forces a staging-slab eviction write.
		hourBase := ((now / 3600000) + 2) * 3600000
		items := []ColdItem{
			makeTestItem(7001, ptr, hourBase+10_000, now, 1, 256),  // skip0
			makeTestItem(7002, ptr, hourBase+20_000, now, 2, 256),  // live1 -> L1 bucket +0m
			makeTestItem(7003, ptr, hourBase+30_000, now, 3, 256),  // skip2
			makeTestItem(7004, ptr, hourBase+120_000, now, 4, 256), // live3 -> L1 bucket +2m
		}
		if _, err := s.PutFuture(vshard, items); err != nil {
			t.Fatalf("PutFuture: %v", err)
		}
		if flushSourceToDisk {
			if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
				t.Fatalf("FlushUpTo: %v", err)
			}
		}

		dead := map[ItemKey]bool{
			items[0].ItemIDHash: true,
			items[2].ItemIDHash: true,
		}
		faultArmed := false
		isDead := func(it *ColdItem) bool {
			if it.ItemIDHash == items[3].ItemIDHash && !faultArmed {
				faultArmed = true
				fs.InjectWriteError(sim.ErrInjectedIO, 1)
			}
			return dead[it.ItemIDHash]
		}

		// Trigger L2 -> L1 pre-cascade (now + 5m >= hourBase).
		cascadeNow := hourBase - 60_000
		adv1, err := s.AdvanceWheelWithStats(ctx, vshard, cascadeNow, CascadeBudget{MaxItems: 100}, isDead, func(_ []ColdItem, _ bool) error {
			return nil
		})
		if !errors.Is(err, sim.ErrInjectedIO) {
			t.Fatalf("expected ErrInjectedIO on 2nd live cascade item, got err=%v stats=%+v", err, adv1)
		}
		// Both skip0 and skip2 preceded live3 and must be reported in adv1.SkippedKeys!
		if adv1.Skipped != 2 || len(adv1.SkippedKeys) != 2 {
			t.Fatalf("expected 2 skipped keys reported before partial error, got skipped=%d keys=%+v", adv1.Skipped, adv1.SkippedKeys)
		}

		// Retry AdvanceWheel past all items' AtMS: live1 and live3 must each be
		// promoted EXACTLY ONCE (no duplication of live1!), and zero items left live.
		var promoted []ColdItem
		adv2, err := s.AdvanceWheelWithStats(ctx, vshard, hourBase+300_000, CascadeBudget{MaxItems: 100}, func(it *ColdItem) bool {
			return dead[it.ItemIDHash]
		}, func(batch []ColdItem, _ bool) error {
			promoted = append(promoted, batch...)
			return nil
		})
		if err != nil {
			t.Fatalf("retry AdvanceWheelWithStats: %v", err)
		}
		if adv2.Promoted != 2 || len(promoted) != 2 {
			t.Fatalf("expected exactly 2 promoted live items (no duplicates), got promoted=%d len=%d", adv2.Promoted, len(promoted))
		}
		if adv2.Skipped != 0 {
			t.Fatalf("expected 0 duplicate skips on retry, got %d", adv2.Skipped)
		}
		seen := make(map[ItemKey]int)
		for _, it := range promoted {
			seen[it.ItemIDHash]++
		}
		if seen[items[1].ItemIDHash] != 1 || seen[items[3].ItemIDHash] != 1 {
			t.Fatalf("unexpected promoted item counts: %+v", seen)
		}
		if st := s.Stats(); st.LiveItems != 0 {
			t.Fatalf("final LiveItems=%d, want 0 (no LiveItems drift)", st.LiveItems)
		}
	}

	t.Run("DiskSegment", func(t *testing.T) {
		runMode(t, true)
	})
	t.Run("RAMStagingSlab", func(t *testing.T) {
		runMode(t, false)
	})
}

type quarantineSizeOverrideFS struct {
	*sim.SimFS
	mu    sync.Mutex
	sizes map[string]int64
}

type quarantineSizeOverrideFile struct {
	sys.File
	size int64
}

func (f quarantineSizeOverrideFile) Size() (int64, error) { return f.size, nil }

func (fs *quarantineSizeOverrideFS) Open(name string) (sys.File, error) {
	f, err := fs.SimFS.Open(name)
	if err != nil {
		return nil, err
	}
	fs.mu.Lock()
	sz, ok := fs.sizes[name]
	fs.mu.Unlock()
	if ok {
		return quarantineSizeOverrideFile{File: f, size: sz}, nil
	}
	return f, nil
}

// TestColdQueueQuarantineMovesBlocksAndPreservesInstallMarker verifies that
// ODirectFIFOWheelStore.Quarantine moves only qblk-*.dat files into
// sys.QuarantineDir (never auto-loaded by Recover), leaves
// coldqueue.install.inprogress and coldqueue.lock intact, and enforces
// sys.QuarantineMaxBytes on both cap pruning and over-cap deletion.
func TestColdQueueQuarantineMovesBlocksAndPreservesInstallMarker(t *testing.T) {
	ctx := context.Background()

	t.Run("SimFS_MovesBlocksAndPreservesMarkerAndLock", func(t *testing.T) {
		s, fs, clk := openMaintenanceTestStore(t, 4501, 0)
		const vshard VShardID = 1
		ptr := PointerHashFromUint64(4501)
		nowMS := clk.NowMS()

		hasBlocks, err := s.HasBlockFiles()
		if err != nil || hasBlocks {
			t.Fatalf("empty store HasBlockFiles()=(%v, %v), want (false, nil)", hasBlocks, err)
		}

		items := []ColdItem{
			makeTestItem(1, ptr, nowMS+1000, nowMS, 1, 256),
			makeTestItem(2, ptr, nowMS+2000, nowMS, 2, 256),
		}
		if _, err := s.AppendFIFO(vshard, ptr, LaneNormal, false, items); err != nil {
			t.Fatalf("AppendFIFO: %v", err)
		}
		if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}
		if err := s.WriteCheckpoint(ctx, vshard, CheckpointData{
			CheckpointLSN:      2,
			PersistedCommitLSN: 2,
			Payload:            []byte("pre-quarantine"),
		}); err != nil {
			t.Fatalf("WriteCheckpoint: %v", err)
		}

		hasBlocks, err = s.HasBlockFiles()
		if err != nil || !hasBlocks {
			t.Fatalf("flushed store HasBlockFiles()=(%v, %v), want (true, nil)", hasBlocks, err)
		}

		// Record the exact qblk-*.dat files before quarantine.
		beforeNames, err := fs.List()
		if err != nil {
			t.Fatalf("fs.List before: %v", err)
		}
		var origBlocks []string
		for _, n := range beforeNames {
			if _, ok := parseBlockFileName(n); ok {
				origBlocks = append(origBlocks, n)
			}
		}
		if len(origBlocks) == 0 {
			t.Fatalf("expected >= 1 qblk-*.dat file before quarantine")
		}

		if err := s.WriteInstallMarker(); err != nil {
			t.Fatalf("WriteInstallMarker: %v", err)
		}
		if !s.HasInstallMarker() {
			t.Fatalf("expected HasInstallMarker() == true")
		}

		qTime := time.Unix(1_700_000_777, 0)
		if err := s.Quarantine(42, qTime, slog.LevelWarn, "shard", uint32(7)); err != nil {
			t.Fatalf("Quarantine: %v", err)
		}
		if !s.NeedsCatchup() {
			t.Fatalf("expected NeedsCatchup() == true after Quarantine")
		}
		if !s.HasInstallMarker() {
			t.Fatalf("expected coldqueue.install.inprogress to remain intact after Quarantine")
		}
		hasBlocks, err = s.HasBlockFiles()
		if err != nil || hasBlocks {
			t.Fatalf("post-quarantine HasBlockFiles()=(%v, %v), want (false, nil)", hasBlocks, err)
		}
		if st := s.Stats(); st.LiveItems != 0 || st.LiveBlocks != 0 {
			t.Fatalf("post-quarantine stats LiveItems=%d TotalBlocks=%d, want 0/0", st.LiveItems, st.LiveBlocks)
		}

		afterNames, err := fs.List()
		if err != nil {
			t.Fatalf("fs.List after: %v", err)
		}
		afterSet := make(map[string]bool, len(afterNames))
		for _, n := range afterNames {
			afterSet[n] = true
		}
		if !afterSet[InstallMarkerFile] {
			t.Fatalf("expected %s to remain in fs.List(): %v", InstallMarkerFile, afterNames)
		}
		if !afterSet[DirLockFile] {
			t.Fatalf("expected %s to remain in fs.List(): %v", DirLockFile, afterNames)
		}
		wantPrefix := sys.QuarantineDir + "/coldqueue-42-1700000777/"
		for _, blk := range origBlocks {
			if afterSet[blk] {
				t.Fatalf("block %s should have been moved out of root", blk)
			}
			if !afterSet[wantPrefix+blk] {
				t.Fatalf("expected %s in quarantine, got %v", wantPrefix+blk, afterNames)
			}
		}

		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Reopen: install marker still blocks Recover until cleared; once cleared,
		// Recover must NEVER auto-load quarantined qblk-*.dat files.
		s2, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Reopen: %v", err)
		}
		defer s2.Close()
		if !s2.HasInstallMarker() {
			t.Fatalf("reopened store missing install marker")
		}
		if err := s2.Recover(ctx); !errors.Is(err, ErrNeedsCatchup) {
			t.Fatalf("Recover with install marker: got %v, want ErrNeedsCatchup", err)
		}
		if err := s2.CompleteSnapshotInstall(); err != nil {
			t.Fatalf("CompleteSnapshotInstall: %v", err)
		}
		if err := s2.Recover(ctx); err != nil {
			t.Fatalf("Recover after clearing install marker: %v", err)
		}
		if st := s2.Stats(); st.LiveItems != 0 || st.LiveBlocks != 0 {
			t.Fatalf("Recover auto-loaded quarantined blocks: LiveItems=%d TotalBlocks=%d", st.LiveItems, st.LiveBlocks)
		}
		if _, ok := s2.LatestCheckpoint(vshard); ok {
			t.Fatalf("Recover auto-loaded quarantined checkpoint")
		}
	})

	t.Run("OSFileStore_MovesBlocksAndPreservesMarker", func(t *testing.T) {
		dir := t.TempDir()
		osFS, err := sys.NewOSFileStore(dir)
		if err != nil {
			t.Fatalf("NewOSFileStore: %v", err)
		}
		clk := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
		s, err := Open(Options{FS: osFS, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		const vshard VShardID = 1
		ptr := PointerHashFromUint64(4502)
		nowMS := clk.NowMS()
		if _, err := s.AppendFIFO(vshard, ptr, LaneNormal, false, []ColdItem{
			makeTestItem(10, ptr, nowMS+1000, nowMS, 10, 256),
		}); err != nil {
			t.Fatalf("AppendFIFO: %v", err)
		}
		if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}
		if err := s.WriteInstallMarker(); err != nil {
			t.Fatalf("WriteInstallMarker: %v", err)
		}

		qTime := time.Unix(1_700_000_888, 0)
		if err := s.Quarantine(99, qTime, slog.LevelWarn); err != nil {
			t.Fatalf("Quarantine: %v", err)
		}
		hasBlocks, err := s.HasBlockFiles()
		if err != nil || hasBlocks {
			t.Fatalf("HasBlockFiles()=(%v, %v), want (false, nil)", hasBlocks, err)
		}
		if !s.HasInstallMarker() {
			t.Fatalf("expected install marker preserved on OSFileStore")
		}
		quarEntryDir := filepath.Join(dir, sys.QuarantineDir, "coldqueue-99-1700000888")
		entries, err := os.ReadDir(quarEntryDir)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", quarEntryDir, err)
		}
		if len(entries) == 0 {
			t.Fatalf("expected quarantined block files in %s", quarEntryDir)
		}
		for _, e := range entries {
			if _, ok := parseBlockFileName(e.Name()); !ok {
				t.Fatalf("unexpected non-block file in quarantine dir: %s", e.Name())
			}
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		s2, err := Open(Options{FS: osFS, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Reopen: %v", err)
		}
		defer s2.Close()
		if err := s2.CompleteSnapshotInstall(); err != nil {
			t.Fatalf("CompleteSnapshotInstall: %v", err)
		}
		if err := s2.Recover(ctx); err != nil {
			t.Fatalf("Recover: %v", err)
		}
		if st := s2.Stats(); st.LiveItems != 0 || st.LiveBlocks != 0 {
			t.Fatalf("Recover auto-loaded quarantined blocks on OSFileStore: LiveItems=%d TotalBlocks=%d", st.LiveItems, st.LiveBlocks)
		}
	})

	t.Run("QuarantineMaxBytesEnforced", func(t *testing.T) {
		baseFS := sim.NewSimFS(sim.NewRand(4503))
		ofs := &quarantineSizeOverrideFS{
			SimFS: baseFS,
			sizes: make(map[string]int64),
		}
		clk := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
		s, err := Open(Options{FS: ofs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer s.Close()

		const vshard VShardID = 1
		ptr := PointerHashFromUint64(4503)
		nowMS := clk.NowMS()

		// Seed two pre-existing quarantine entries: oldest (t=100) and mid (t=200),
		// each half of QuarantineMaxBytes.
		for _, name := range []string{
			sys.QuarantineDir + "/coldqueue-1-100/qblk-000001.dat",
			sys.QuarantineDir + "/coldqueue-2-200/qblk-000001.dat",
		} {
			f, err := baseFS.Open(name)
			if err != nil {
				t.Fatalf("Open(%s): %v", name, err)
			}
			_, _ = f.Pwrite([]byte("x"), 0)
			_ = f.Close()
		}
		_ = baseFS.SyncDir()

		// Produce a real flushed block, then configure size overrides so quarantining
		// at t=300 pushes total over QuarantineMaxBytes and evicts t=100.
		if _, err := s.AppendFIFO(vshard, ptr, LaneNormal, false, []ColdItem{
			makeTestItem(1, ptr, nowMS+1000, nowMS, 1, 256),
		}); err != nil {
			t.Fatalf("AppendFIFO: %v", err)
		}
		if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}
		if err := s.WriteInstallMarker(); err != nil {
			t.Fatalf("WriteInstallMarker: %v", err)
		}

		ofs.mu.Lock()
		ofs.sizes[sys.QuarantineDir+"/coldqueue-1-100/qblk-000001.dat"] = sys.QuarantineMaxBytes / 2
		ofs.sizes[sys.QuarantineDir+"/coldqueue-2-200/qblk-000001.dat"] = sys.QuarantineMaxBytes / 2
		ofs.mu.Unlock()

		if err := s.Quarantine(3, time.Unix(300, 0), slog.LevelWarn); err != nil {
			t.Fatalf("Quarantine(cap pruning): %v", err)
		}
		names, err := baseFS.List()
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		var hasOld, hasMid, hasNew bool
		for _, n := range names {
			switch {
			case strings.HasPrefix(n, sys.QuarantineDir+"/coldqueue-1-100/"):
				hasOld = true
			case strings.HasPrefix(n, sys.QuarantineDir+"/coldqueue-2-200/"):
				hasMid = true
			case strings.HasPrefix(n, sys.QuarantineDir+"/coldqueue-3-300/"):
				hasNew = true
			}
		}
		if hasOld || !hasMid || !hasNew {
			t.Fatalf("unexpected quarantine entries after cap pruning: old=%v mid=%v new=%v (names=%v)", hasOld, hasMid, hasNew, names)
		}
		if !s.HasInstallMarker() {
			t.Fatalf("install marker lost during cap-pruning quarantine")
		}

		// Now test over-cap deletion: clear needsCatchup via CompleteSnapshotInstall + Recover,
		// write a new block, override its size above QuarantineMaxBytes, and verify
		// Quarantine deletes it directly without moving it to quarantine/.
		if err := s.CompleteSnapshotInstall(); err != nil {
			t.Fatalf("CompleteSnapshotInstall: %v", err)
		}
		if err := s.Recover(ctx); err != nil {
			t.Fatalf("Recover: %v", err)
		}
		if _, err := s.AppendFIFO(vshard, ptr, LaneNormal, false, []ColdItem{
			makeTestItem(2, ptr, nowMS+2000, nowMS, 2, 256),
		}); err != nil {
			t.Fatalf("AppendFIFO 2: %v", err)
		}
		if err := s.FlushUpTo(ctx, vshard, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo 2: %v", err)
		}
		if err := s.WriteInstallMarker(); err != nil {
			t.Fatalf("WriteInstallMarker 2: %v", err)
		}

		namesBeforeOverCap, err := baseFS.List()
		if err != nil {
			t.Fatalf("List before over-cap: %v", err)
		}
		ofs.mu.Lock()
		for _, n := range namesBeforeOverCap {
			if _, ok := parseBlockFileName(n); ok {
				ofs.sizes[n] = sys.QuarantineMaxBytes + 1
			}
		}
		ofs.mu.Unlock()

		if err := s.Quarantine(4, time.Unix(400, 0), slog.LevelWarn); err != nil {
			t.Fatalf("Quarantine(over-cap): %v", err)
		}
		hasBlocks, err := s.HasBlockFiles()
		if err != nil || hasBlocks {
			t.Fatalf("over-cap HasBlockFiles()=(%v, %v), want (false, nil)", hasBlocks, err)
		}
		if !s.HasInstallMarker() {
			t.Fatalf("install marker lost during over-cap quarantine")
		}
		namesAfterOverCap, err := baseFS.List()
		if err != nil {
			t.Fatalf("List after over-cap: %v", err)
		}
		for _, n := range namesAfterOverCap {
			if strings.HasPrefix(n, sys.QuarantineDir+"/coldqueue-4-400/") {
				t.Fatalf("over-cap blocks should have been deleted, not moved to quarantine: %s", n)
			}
		}
	})
}
