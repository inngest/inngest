package coldqueue

import (
	"context"
	"errors"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/sim"
)

// TestP1_2_StaleBlockIDAfterDefragDoesNotTouchOtherPointer verifies that a stale
// ColdLocHint (old BlockID + old BlockEpoch) left over from before defrag and
// physical block recycling can NEVER decrement LiveItems or unlink/free a
// recycled block now owned by another pointer at BlockEpoch+1.
func TestP1_2_StaleBlockIDAfterDefragDoesNotTouchOtherPointer(t *testing.T) {
	s, _, clk := openTestStore(t, 2001, func(o *Options) {
		o.PromoteThresholdBytes = 64 << 10
	})
	ctx := context.Background()
	now := clk.NowMS()

	// 1. Create a sealed 0x10 dedicated block for pointer A (ptr=100).
	const totalA = 1200
	itemsA := make([]ColdItem, totalA)
	for i := 0; i < totalA; i++ {
		lsn := uint64(1 + i)
		itemsA[i] = makeTestItem(lsn, 100, now+int64(i), now, lsn, 4000)
	}
	hintsA, err := s.AppendFIFO(1, 100, LaneNormal, false, itemsA)
	if err != nil {
		t.Fatalf("AppendFIFO ptr A: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo ptr A: %v", err)
	}

	// Pick a sealed 0x10 block belonging to pointer A and save its (blockID, oldEpoch).
	var blockID uint32
	var oldEpoch uint64
	for _, h := range hintsA {
		if h.Valid && h.BlockType == BlockTypeFIFODedicated {
			s.mu.Lock()
			m := s.blocks[h.BlockID]
			if m != nil && m.State == BlockStateSealed {
				blockID = h.BlockID
				oldEpoch = h.BlockEpoch
				if oldEpoch == 0 || oldEpoch != m.BlockEpoch {
					s.mu.Unlock()
					t.Fatalf("ColdLocHint.BlockEpoch=%d mismatch BlockMeta.BlockEpoch=%d", oldEpoch, m.BlockEpoch)
				}
				s.mu.Unlock()
				break
			}
			s.mu.Unlock()
		}
	}
	if blockID == 0 {
		t.Fatalf("expected at least one sealed 0x10 block for pointer A")
	}

	// Cancel 95% of items in blockID so DefragStep compacts & retires blockID.
	canceledA := make(map[uint64]bool)
	var decA int32
	for i, h := range hintsA {
		if h.Valid && h.BlockID == blockID && i%20 != 0 {
			canceledA[itemsA[i].ItemIDHash] = true
			decA++
		}
	}
	if s.DecrementBlockLiveItems(blockID, oldEpoch, decA) {
		t.Fatalf("block with 5%% live items should not be freed yet")
	}
	reclaimed, err := s.DefragStep(ctx, clk.NowMS(), func(_ [16]byte, itemHash uint64, _ uint64) bool {
		return canceledA[itemHash]
	})
	if err != nil || reclaimed < 1 {
		t.Fatalf("DefragStep: reclaimed=%d err=%v, want >= 1", reclaimed, err)
	}

	// Commit a superseding checkpoint so blockID is physically recycled onto s.freeBlocks!
	if err := s.WriteCheckpoint(ctx, 1, CheckpointData{
		CheckpointLSN:      uint64(totalA),
		PersistedCommitLSN: uint64(totalA),
		Payload:            []byte("recycle-after-defrag"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}

	// Verify blockID is now free at a bumped epoch.
	s.mu.Lock()
	mFree := s.blocks[blockID]
	if mFree == nil || mFree.State != BlockStateFree || mFree.BlockEpoch <= oldEpoch {
		s.mu.Unlock()
		t.Fatalf("expected block %d to be physically recycled above epoch %d, got %+v", blockID, oldEpoch, mFree)
	}
	s.mu.Unlock()

	// 2. Append items for pointer B (ptr=200) until blockID is reused at newEpoch > oldEpoch!
	const totalB = 400
	itemsB := make([]ColdItem, totalB)
	for i := 0; i < totalB; i++ {
		lsn := uint64(5000 + i)
		itemsB[i] = makeTestItem(lsn, 200, now+int64(i), now, lsn, 4000)
	}
	hintsB, err := s.AppendFIFO(1, 200, LaneNormal, false, itemsB)
	if err != nil {
		t.Fatalf("AppendFIFO ptr B: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo ptr B: %v", err)
	}

	var newEpoch uint64
	var liveBefore int32
	s.mu.Lock()
	mReused := s.blocks[blockID]
	if mReused != nil && (mReused.State == BlockStateActive || mReused.State == BlockStateSealed) {
		newEpoch = mReused.BlockEpoch
		liveBefore = mReused.LiveItems
	}
	s.mu.Unlock()
	if newEpoch <= oldEpoch || liveBefore <= 0 {
		t.Fatalf("expected block %d to be reused by ptr B at epoch > %d with LiveItems > 0, got epoch=%d live=%d (hintsB len=%d)",
			blockID, oldEpoch, newEpoch, liveBefore, len(hintsB))
	}

	// 3. Fire stale DecrementBlockLiveItems calls with oldEpoch and 0 epoch!
	if s.DecrementBlockLiveItems(blockID, oldEpoch, 1) {
		t.Fatalf("stale epoch DecrementBlockLiveItems must return false")
	}
	if s.DecrementBlockLiveItems(blockID, oldEpoch, liveBefore+100) {
		t.Fatalf("stale epoch large DecrementBlockLiveItems must return false")
	}
	if s.DecrementBlockLiveItems(blockID, 0, liveBefore+100) {
		t.Fatalf("zero epoch DecrementBlockLiveItems must return false")
	}

	// LiveItems must be 100% untouched!
	s.mu.Lock()
	liveAfter := s.blocks[blockID].LiveItems
	stateAfter := s.blocks[blockID].State
	s.mu.Unlock()
	if liveAfter != liveBefore || (stateAfter != BlockStateActive && stateAfter != BlockStateSealed) {
		t.Fatalf("stale DecrementBlockLiveItems corrupted reused block %d: live %d->%d state=%v",
			blockID, liveBefore, liveAfter, stateAfter)
	}

	// 4. Drain pointer B and verify ALL totalB items are 100% intact and claimable!
	var poppedB []ColdItem
	for {
		ps, err := s.PopFIFO(ctx, 1, 200, LaneNormal, 200, 0, nil, &poppedB)
		if err != nil {
			t.Fatalf("PopFIFO ptr B: %v", err)
		}
		if ps.ColdEmpty {
			break
		}
	}
	if len(poppedB) != totalB {
		t.Fatalf("pointer B popped %d items, want %d", len(poppedB), totalB)
	}
	for i := range itemsB {
		assertItemsEqual(t, poppedB[i], itemsB[i])
	}
}

// TestP1_3_DrainReappendCheckpointRecover verifies that draining a pointer,
// re-appending new items, checkpointing, and recovering (zero faults) never
// loses the re-appended items — both when the previous block was recycled AND
// when another pointer kept the shared 0x11 block alive.
func TestP1_3_DrainReappendCheckpointRecover(t *testing.T) {
	ctx := context.Background()

	runCase := func(t *testing.T, keepSharedBlockAlive bool) {
		fs := sim.NewSimFS(sim.NewRand(2002))
		fs.SetRequireAlignedIO(PageSize)
		clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		now := clk.NowMS()

		s, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		if keepSharedBlockAlive {
			// Anchor slot 0 in the 0x11 block with an unrelated pointer so the
			// 0x11 block stays live when ptr=10 drains.
			anchor := makeTestItem(1, 999, now, now, 1, 256)
			if _, err := s.AppendFIFO(1, 999, LaneNormal, false, []ColdItem{anchor}); err != nil {
				t.Fatalf("AppendFIFO anchor: %v", err)
			}
			if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
				t.Fatalf("FlushUpTo anchor: %v", err)
			}
		}

		// 1. Append wave 1 to ptr=10 and flush.
		wave1 := []ColdItem{
			makeTestItem(10, 10, now+1, now, 10, 512),
			makeTestItem(11, 10, now+2, now, 11, 512),
		}
		if _, err := s.AppendFIFO(1, 10, LaneNormal, false, wave1); err != nil {
			t.Fatalf("AppendFIFO wave1: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo wave1: %v", err)
		}

		// 2. Drain wave 1 completely.
		var drained1 []ColdItem
		ps, err := s.PopFIFO(ctx, 1, 10, LaneNormal, 10, 0, nil, &drained1)
		if err != nil || !ps.ColdEmpty || len(drained1) != len(wave1) {
			t.Fatalf("PopFIFO wave1: len=%d empty=%v err=%v", len(drained1), ps.ColdEmpty, err)
		}

		// 3. Re-append wave 2 to the SAME ptr=10, flush, and checkpoint!
		wave2 := []ColdItem{
			makeTestItem(20, 10, now+10, now, 20, 512),
			makeTestItem(21, 10, now+11, now, 21, 512),
			makeTestItem(22, 10, now+12, now, 22, 512),
		}
		if _, err := s.AppendFIFO(1, 10, LaneNormal, false, wave2); err != nil {
			t.Fatalf("AppendFIFO wave2: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo wave2: %v", err)
		}
		if err := s.WriteCheckpoint(ctx, 1, CheckpointData{
			CheckpointLSN:      22,
			PersistedCommitLSN: 22,
			Payload:            []byte("after-drain-reappend"),
		}); err != nil {
			t.Fatalf("WriteCheckpoint: %v", err)
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// 4. Reopen & Recover (zero faults): ALL wave2 items MUST survive (and wave1 MUST NOT resurrect)!
		s2, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Reopen: %v", err)
		}
		defer s2.Close()
		if err := s2.Recover(ctx); err != nil {
			t.Fatalf("Recover: %v", err)
		}

		var got []ColdItem
		for {
			ps, err := s2.PopFIFO(ctx, 1, 10, LaneNormal, 10, 0, nil, &got)
			if err != nil {
				t.Fatalf("PopFIFO after recover: %v", err)
			}
			if ps.ColdEmpty {
				break
			}
		}
		if len(got) != len(wave2) {
			t.Fatalf("recovered %d items, want %d (wave2)", len(got), len(wave2))
		}
		for i := range wave2 {
			assertItemsEqual(t, got[i], wave2[i])
		}
	}

	t.Run("SinglePointerRecycledBlock", func(t *testing.T) { runCase(t, false) })
	t.Run("SharedBlockStillLive", func(t *testing.T) { runCase(t, true) })
}

// TestP1_5b_PinSnapshotNeverAdvancesPastHotCheckpointPayload verifies that
// PinSnapshotWithHandle NEVER overwrites a durable Payload checkpoint's
// CheckpointLSN with a newer cold-block LSN or writes a hybrid 0x13 checkpoint.
func TestP1_5b_PinSnapshotNeverAdvancesPastHotCheckpointPayload(t *testing.T) {
	s, _, clk := openTestStore(t, 2003, nil)
	ctx := context.Background()
	now := clk.NowMS()

	// Write a 0x13 checkpoint with a caller-owned hot Payload at CheckpointLSN=1
	// (and PersistedCommitLSN=5 to also prove PersistedCommitLSN never inflates maxPersistedLSN).
	if err := s.WriteCheckpoint(ctx, 1, CheckpointData{
		CheckpointLSN:      1,
		PersistedCommitLSN: 5,
		Payload:            []byte("hot-state-at-lsn-1"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}
	if got := s.MaxPersistedLSN(); got != 1 {
		t.Fatalf("MaxPersistedLSN=%d after CheckpointLSN=1/PersistedCommitLSN=5, want 1", got)
	}

	// Flush a newer cold data block at LSN=2 (advances s.maxPersistedLSN to 2,
	// while the hot Payload checkpoint is still at CheckpointLSN=1).
	it := makeTestItem(2, 42, now, now, 2, 512)
	if _, err := s.AppendFIFO(1, 42, LaneNormal, false, []ColdItem{it}); err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, 2); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	if got := s.MaxPersistedLSN(); got != 2 {
		t.Fatalf("MaxPersistedLSN=%d after flushing LSN 2, want 2", got)
	}

	// Requesting minSnapLSN=2 MUST fail with ErrSnapshotTooNew!
	if _, gotLSN, _, _, err := s.PinSnapshotWithHandle(2); !errors.Is(err, ErrSnapshotTooNew) {
		t.Fatalf("PinSnapshotWithHandle(2): got err=%v lsn=%d, want ErrSnapshotTooNew", err, gotLSN)
	}

	// Requesting minSnapLSN=1 MUST succeed with actualSnapLSN == 1 (NEVER 2!),
	// and must NOT overwrite the 0x13 checkpoint on disk!
	_, actualSnapLSN, files, unpin, err := s.PinSnapshotWithHandle(1)
	if err != nil {
		t.Fatalf("PinSnapshotWithHandle(1): %v", err)
	}
	defer unpin()
	if actualSnapLSN != 1 {
		t.Fatalf("PinSnapshotWithHandle(1): actualSnapLSN=%d, want 1", actualSnapLSN)
	}
	if len(files) == 0 {
		t.Fatalf("expected non-empty snapshot files")
	}

	ckpt, ok := s.LatestCheckpoint(1)
	if !ok {
		t.Fatalf("missing LatestCheckpoint(1)")
	}
	if ckpt.CheckpointLSN != 1 || string(ckpt.Payload) != "hot-state-at-lsn-1" {
		t.Fatalf("PinSnapshotWithHandle mutated checkpoint! got lsn=%d payload=%q", ckpt.CheckpointLSN, string(ckpt.Payload))
	}
}

// TestP1_9_LanePriorityOutOfOrderSpillsReturnEarliestFirst verifies that
// LanePriority pops items in strict ascending (AtMS, ItemIDHash) order even
// when spills arrive out of order across staging slabs, 0x11 slots, and 0x10 blocks.
func TestP1_9_LanePriorityOutOfOrderSpillsReturnEarliestFirst(t *testing.T) {
	ctx := context.Background()

	t.Run("SeparateSharedSlotsOutOfOrder", func(t *testing.T) {
		s, _, clk := openTestStore(t, 2004, nil)
		now := clk.NowMS()

		// Spill [45] and flush to slot 0 (SeqNum=1).
		it45 := makeTestItem(1, 50, 45, now, 1, 256)
		if _, err := s.AppendFIFO(1, 50, LanePriority, false, []ColdItem{it45}); err != nil {
			t.Fatalf("AppendFIFO 45: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo 45: %v", err)
		}

		// Spill [40] and flush to slot 1 (SeqNum=2).
		it40 := makeTestItem(2, 50, 40, now, 2, 256)
		if _, err := s.AppendFIFO(1, 50, LanePriority, false, []ColdItem{it40}); err != nil {
			t.Fatalf("AppendFIFO 40: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo 40: %v", err)
		}

		// PopFIFO(maxItems=1) MUST return 40 BEFORE 45!
		var first []ColdItem
		if _, err := s.PopFIFO(ctx, 1, 50, LanePriority, 1, 0, nil, &first); err != nil {
			t.Fatalf("PopFIFO 1: %v", err)
		}
		if len(first) != 1 || first[0].AtMS != 40 {
			t.Fatalf("first popped = %+v, want AtMS=40", first)
		}
		assertItemsEqual(t, first[0], it40)

		var second []ColdItem
		ps, err := s.PopFIFO(ctx, 1, 50, LanePriority, 1, 0, nil, &second)
		if err != nil {
			t.Fatalf("PopFIFO 2: %v", err)
		}
		if len(second) != 1 || second[0].AtMS != 45 || !ps.ColdEmpty {
			t.Fatalf("second popped = %+v empty=%v, want AtMS=45 empty=true", second, ps.ColdEmpty)
		}
		assertItemsEqual(t, second[0], it45)
	})

	t.Run("OverlappingRangesAndStagingAndTieBreak", func(t *testing.T) {
		s, _, clk := openTestStore(t, 2005, nil)
		now := clk.NowMS()

		// Flush [50, 40] -> internally sorted to [40, 50] in slot 0.
		it50 := makeTestItem(1, 51, 50, now, 1, 256)
		it40b := makeTestItem(2, 51, 40, now, 2, 256)
		it40b.ItemIDHash = 200
		if _, err := s.AppendFIFO(1, 51, LanePriority, false, []ColdItem{it50, it40b}); err != nil {
			t.Fatalf("AppendFIFO batch1: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo batch1: %v", err)
		}

		// Flush [45, 40a] -> internally sorted to [40a, 45] in slot 1 (40a has smaller ItemIDHash).
		it45 := makeTestItem(3, 51, 45, now, 3, 256)
		it40a := makeTestItem(4, 51, 40, now, 4, 256)
		it40a.ItemIDHash = 100
		if _, err := s.AppendFIFO(1, 51, LanePriority, false, []ColdItem{it45, it40a}); err != nil {
			t.Fatalf("AppendFIFO batch2: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo batch2: %v", err)
		}

		// Leave [42, 35] unflushed in RAM staging!
		it42 := makeTestItem(5, 51, 42, now, 5, 256)
		it35 := makeTestItem(6, 51, 35, now, 6, 256)
		if _, err := s.AppendFIFO(1, 51, LanePriority, false, []ColdItem{it42, it35}); err != nil {
			t.Fatalf("AppendFIFO staging: %v", err)
		}

		// Pop all 6 items in a single PopFIFO call: must come out strictly ordered by AtMS!
		var popped []ColdItem
		ps, err := s.PopFIFO(ctx, 1, 51, LanePriority, 6, 0, nil, &popped)
		if err != nil || !ps.ColdEmpty || len(popped) != 6 {
			t.Fatalf("PopFIFO all: len=%d empty=%v err=%v", len(popped), ps.ColdEmpty, err)
		}
		wantAtMS := []int64{35, 40, 40, 42, 45, 50}
		for i, want := range wantAtMS {
			if popped[i].AtMS != want {
				t.Fatalf("popped[%d].AtMS=%d, want %d (full: %v)", i, popped[i].AtMS, want, wantAtMS)
			}
		}
	})

	t.Run("Dedicated0x10SortedAndCheckpointRecovery", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(2006))
		fs.SetRequireAlignedIO(PageSize)
		clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		now := clk.NowMS()

		s, err := Open(Options{
			FS:                    fs,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 64 << 10,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		// Push reverse-ordered timestamps promoting to a 0x10 dedicated block.
		const n = 60
		items := make([]ColdItem, n)
		for i := 0; i < n; i++ {
			lsn := uint64(i + 1)
			items[i] = makeTestItem(lsn, 52, now+int64(n-i)*10, now, lsn, 2048)
		}
		if _, err := s.AppendFIFO(1, 52, LanePriority, false, items); err != nil {
			t.Fatalf("AppendFIFO: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}

		// Pop first 10 items, verify strictly ascending AtMS, then checkpoint & recover!
		var first10 []ColdItem
		if _, err := s.PopFIFO(ctx, 1, 52, LanePriority, 10, 0, nil, &first10); err != nil {
			t.Fatalf("PopFIFO first10: %v", err)
		}
		if len(first10) != 10 {
			t.Fatalf("first10=%d, want 10", len(first10))
		}
		for i := 1; i < len(first10); i++ {
			if first10[i].AtMS < first10[i-1].AtMS {
				t.Fatalf("out-of-order priority item at %d: %d < %d", i, first10[i].AtMS, first10[i-1].AtMS)
			}
		}
		if err := s.WriteCheckpoint(ctx, 1, CheckpointData{
			CheckpointLSN:      n,
			PersistedCommitLSN: n,
			Payload:            []byte("prio-ckpt"),
		}); err != nil {
			t.Fatalf("WriteCheckpoint: %v", err)
		}
		_ = s.Close()

		s2, err := Open(Options{
			FS:                    fs,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 64 << 10,
		})
		if err != nil {
			t.Fatalf("Reopen: %v", err)
		}
		defer s2.Close()
		if err := s2.Recover(ctx); err != nil {
			t.Fatalf("Recover: %v", err)
		}
		var rest []ColdItem
		for {
			ps, err := s2.PopFIFO(ctx, 1, 52, LanePriority, 20, 0, nil, &rest)
			if err != nil {
				t.Fatalf("PopFIFO rest: %v", err)
			}
			if ps.ColdEmpty {
				break
			}
		}
		if len(rest) != n-10 {
			t.Fatalf("rest=%d, want %d", len(rest), n-10)
		}
		prev := first10[len(first10)-1].AtMS
		for i, it := range rest {
			if it.AtMS < prev {
				t.Fatalf("recovered priority item %d out of order: %d < %d", i, it.AtMS, prev)
			}
			prev = it.AtMS
		}
	})
}

// TestNew26_TornMultiPageRecordDoesNotInfiniteLoopPopFIFO injects a torn
// multi-page ColdItem spanning a 4 KiB page boundary in an unsealed 0x10 block
// and verifies Recover recomputes exact committed totalItems/pages and PopFIFO
// terminates cleanly without looping or returning ErrCorruptData.
func TestNew26_TornMultiPageRecordDoesNotInfiniteLoopPopFIFO(t *testing.T) {
	ctx := context.Background()

	runCase := func(t *testing.T, name string, payloadSizes []int, corruptPage uint16, expectItems int) {
		t.Helper()
		fs := sim.NewSimFS(sim.NewRand(2007))
		fs.SetRequireAlignedIO(PageSize)
		clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		now := clk.NowMS()

		// Hand-craft an unsealed 0x10 block on disk with a multi-page record torn at corruptPage.
		hdr := BlockHeader{
			BlockType:   BlockTypeFIFODedicated,
			LaneID:      LaneNormal,
			VShardID:    1,
			BlockID:     1,
			BlockEpoch:  1,
			PointerHash: 777,
			SeqNum:      1,
			PrevBlockID: NoPrevBlockID,
		}
		page0 := encodeBlockHeaderPage(hdr)

		items := make([]ColdItem, len(payloadSizes))
		for i, sz := range payloadSizes {
			items[i] = makeTestItem(uint64(i+1), 777, now+int64(i), now, uint64(i+1), sz)
		}

		// Pack all items into pages using dedicatedBuf logic.
		meta := &BlockMeta{BlockID: 1, BlockEpoch: 1, BlockType: BlockTypeFIFODedicated, SeqNum: 1}
		seg := &coldSegRef{blockID: 1, blockEpoch: 1, blockType: BlockTypeFIFODedicated, seqNum: 1}
		db := newDedicatedBuf(SlotOwnerFIFO, 1, 777, LaneNormal, 0, 0, meta, seg)
		sTmp, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open tmp: %v", err)
		}
		sTmp.blocks[1] = meta
		for _, it := range items {
			if _, ok, err := sTmp.appendToDedicatedLocked(db, it); err != nil || !ok {
				t.Fatalf("appendToDedicatedLocked: ok=%v err=%v", ok, err)
			}
		}
		endPage := db.curPage - 1
		if db.curPageOff > 0 {
			pageBase := int(db.curPage-1) * PageSize
			encodePageFrame(db.buf[pageBase:pageBase+PageSize], PageFrame{
				BlockEpoch:  db.blockEpoch,
				PageIdx:     db.curPage,
				FirstRecOff: db.curPageFirst,
				ValidBytes:  db.curPageOff,
				ItemCount:   db.curPageItems,
				MaxAtMS:     db.curPageMaxAtMS,
			})
			endPage = db.curPage
		}
		_ = sTmp.Close()

		if corruptPage < 1 || corruptPage > endPage {
			t.Fatalf("%s: invalid corruptPage=%d (endPage=%d)", name, corruptPage, endPage)
		}

		// Corrupt corruptPage to simulate a torn write of the trailing page of a multi-page record!
		corruptBase := int(corruptPage-1) * PageSize
		db.buf[corruptBase+40] ^= 0xFF

		f, err := fs.Open(blockFileName(1))
		if err != nil {
			t.Fatalf("Open block file: %v", err)
		}
		if _, err := f.Pwrite(page0[:], 0); err != nil {
			t.Fatalf("Pwrite page0: %v", err)
		}
		if _, err := f.Pwrite(db.buf[:int(endPage)*PageSize], PageSize); err != nil {
			t.Fatalf("Pwrite pages: %v", err)
		}
		if err := f.Fdatasync(); err != nil {
			t.Fatalf("Fdatasync: %v", err)
		}
		_ = f.Close()
		if err := fs.SyncDir(); err != nil {
			t.Fatalf("SyncDir: %v", err)
		}

		// Reopen & Recover!
		s, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open recover: %v", err)
		}
		defer s.Close()
		if err := s.Recover(ctx); err != nil {
			t.Fatalf("Recover: %v", err)
		}

		// PopFIFO MUST terminate cleanly in bounded iterations (never infinite loop!).
		var popped []ColdItem
		for iter := 0; iter < 100; iter++ {
			ps, err := s.PopFIFO(ctx, 1, 777, LaneNormal, 10, 0, nil, &popped)
			if err != nil {
				t.Fatalf("PopFIFO iter %d: %v", iter, err)
			}
			if ps.ColdEmpty {
				break
			}
			if iter == 99 {
				t.Fatalf("PopFIFO infinite loop detected after torn multi-page recovery!")
			}
		}
		if len(popped) != expectItems {
			t.Fatalf("%s: popped=%d, want %d", name, len(popped), expectItems)
		}
		for i := 0; i < expectItems; i++ {
			assertItemsEqual(t, popped[i], items[i])
		}
		assertQuiescentConservation(t, s, 0)
	}

	// Case 1: Page 1 holds item0 (1000B) + prefix of item1 (6000B); Page 2 (tail of item1) is torn.
	runCase(t, "TornRecordStartsOnPage1", []int{1000, 6000}, 2, 1)

	// Case 2: Page 1 holds item0 (1000B) + prefix of item1 (4500B); Page 2 holds tail of item1 + prefix of item2 (6000B); Page 3 is torn.
	// Both item0 and multi-page item1 are 100% complete across Pages 1..2!
	runCase(t, "CompleteMultiPageThenTornMultiPage", []int{1000, 4500, 6000}, 3, 2)

	// Case 3: Page 1 holds prefix of item0 (6000B); Page 2 is torn -> 0 complete items, recycled cleanly!
	runCase(t, "FirstRecordItselfTorn", []int{6000}, 2, 0)
}

// TestNew29_MidChainSharedSlotDropDoesNotResurrectOnRecover verifies that
// dropping a middle 0x11 slot inside a still-live shared block is persisted in
// 0x13 RetiredSlots so Recover never resurrects it, and also verifies
// defragSharedBlock accurately decrements source meta.LiveItems.
func TestNew29_MidChainSharedSlotDropDoesNotResurrectOnRecover(t *testing.T) {
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(2008))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	now := clk.NowMS()

	s, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Append 3 separate slots for the SAME pointer into 1 shared 0x11 block,
	// with distinct GroupTS ranges so we can O(1) drop ONLY the middle slot!
	it0 := makeTestItem(1, 333, now+1, 1000, 1, 512)
	it1 := makeTestItem(2, 333, now+2, 5000, 2, 512)
	it2 := makeTestItem(3, 333, now+3, 9000, 3, 512)

	for _, it := range []ColdItem{it0, it1, it2} {
		if _, err := s.AppendFIFO(1, 333, LaneNormal, false, []ColdItem{it}); err != nil {
			t.Fatalf("AppendFIFO: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}
	}
	if st := s.Stats(); st.SharedSlabBlocks != 1 || st.LiveSlots != 3 {
		t.Fatalf("expected 1 shared block with 3 live slots, got %+v", st)
	}

	// Drop middle slot (GroupTS=5000) while slot 0 (SeqNum=1) and slot 2 (SeqNum=3) stay live!
	_, dropped, err := s.DropBlocksInGroupTSRange(1, 333, 4000, 6000)
	if err != nil || dropped != 1 {
		t.Fatalf("DropBlocksInGroupTSRange: dropped=%d err=%v, want 1", dropped, err)
	}

	// Checkpoint so RetiredSlots is persisted in 0x13, then close & recover!
	if err := s.WriteCheckpoint(ctx, 1, CheckpointData{
		CheckpointLSN:      3,
		PersistedCommitLSN: 3,
		Payload:            []byte("mid-slot-drop"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}
	ckpt, ok := s.LatestCheckpoint(1)
	if !ok || len(ckpt.RetiredSlots) != 1 || ckpt.RetiredSlots[0].SlotIdx != 1 {
		t.Fatalf("expected RetiredSlots=[slot 1], got %+v", ckpt.RetiredSlots)
	}
	_ = s.Close()

	s2, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer s2.Close()
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	var got []ColdItem
	for {
		ps, err := s2.PopFIFO(ctx, 1, 333, LaneNormal, 10, 0, nil, &got)
		if err != nil {
			t.Fatalf("PopFIFO after recover: %v", err)
		}
		if ps.ColdEmpty {
			break
		}
	}
	if len(got) != 2 {
		t.Fatalf("middle slot resurrected! got %d items, want 2", len(got))
	}
	assertItemsEqual(t, got[0], it0)
	assertItemsEqual(t, got[1], it2)

	// Commit a superseding checkpoint to physically recycle the now-empty shared block
	// and verify s2.retiredSlots is automatically pruned!
	if err := s2.WriteCheckpoint(ctx, 1, CheckpointData{
		CheckpointLSN:      4,
		PersistedCommitLSN: 4,
		Payload:            []byte("after-drain"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint 2: %v", err)
	}
	s2.mu.Lock()
	remRetired := len(s2.retiredSlots)
	s2.mu.Unlock()
	if remRetired != 0 {
		t.Fatalf("expected retiredSlots to be pruned on physical recycle, got %d remaining", remRetired)
	}
	assertQuiescentConservation(t, s2, 1)
}

// TestNew11_12_StagingPopVsFlushAndCascadeDedicatedRace verifies:
// - New #11: concurrent PopFIFO vs FlushUpTo/LRU eviction on a staging slab
//   never double-delivers or loses any item.
// - New #12: concurrent AdvanceWheel (cascadeLevel on active wb.dedicated) vs
//   PutFuture appending to the same bucket never loses newly appended items.
// - New #13: error during AdvanceWheel never silently drops wb.staging or
//   deferredSameBucket items.
func TestNew11_12_StagingPopVsFlushAndCascadeDedicatedRace(t *testing.T) {
	ctx := context.Background()

	t.Run("StagingPopVsFlushAndLRUEviction", func(t *testing.T) {
		s, _, clk := openTestStore(t, 2009, func(o *Options) {
			o.MaxStagingBytes = 2 * SharedSlotSize // tiny LRU cap to provoke constant evictions
		})
		now := clk.NowMS()

		const totalItems = 150
		expected := make(map[uint64]ColdItem, totalItems)
		for i := 0; i < totalItems; i++ {
			lsn := uint64(i + 1)
			it := makeTestItem(lsn, 42, now+int64(i), now, lsn, 512)
			expected[it.ItemIDHash] = it
		}

		// Append initial batch into staging slab, then concurrently pop (with yield inside
		// isCanceled), flush, and trigger LRU evictions from other pointers.
		var appendDone atomic.Bool
		var wg sync.WaitGroup

		// Producer: appends items to ptr=42 in small waves.
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer appendDone.Store(true)
			for i := 0; i < totalItems; i++ {
				lsn := uint64(i + 1)
				it := makeTestItem(lsn, 42, now+int64(i), now, lsn, 512)
				if _, err := s.AppendFIFO(1, 42, LaneNormal, false, []ColdItem{it}); err != nil {
					t.Errorf("AppendFIFO: %v", err)
					return
				}
			}
		}()

		// Flusher + LRU churner: continuously calls FlushUpTo and appends to unrelated pointers.
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; !appendDone.Load() || i < 20; i++ {
				_ = s.FlushUpTo(ctx, 1, math.MaxUint64)
				otherPtr := PointerHash(1000 + (i % 8))
				it := makeTestItem(uint64(10000+i), otherPtr, now, now, uint64(10000+i), 256)
				_, _ = s.AppendFIFO(1, otherPtr, LaneNormal, false, []ColdItem{it})
				if i > 200 {
					break
				}
			}
		}()

		// Consumer: pops ptr=42 with a yielding isCanceled callback to widen the pop-vs-flush race window!
		var mu sync.Mutex
		seen := make(map[uint64]int, totalItems)
		wg.Add(1)
		go func() {
			defer wg.Done()
			emptyRounds := 0
			for {
				var batch []ColdItem
				ps, err := s.PopFIFO(ctx, 1, 42, LaneNormal, 3, 0, func(_ [16]byte, _ uint64, _ uint64) bool {
					time.Sleep(50 * time.Microsecond)
					return false
				}, &batch)
				if err != nil {
					t.Errorf("PopFIFO: %v", err)
					return
				}
				mu.Lock()
				for _, it := range batch {
					seen[it.ItemIDHash]++
				}
				mu.Unlock()
				if ps.ColdEmpty {
					if appendDone.Load() {
						emptyRounds++
						if emptyRounds >= 3 {
							return
						}
					}
					time.Sleep(100 * time.Microsecond)
				} else {
					emptyRounds = 0
				}
			}
		}()

		wg.Wait()

		for idHash, cnt := range seen {
			if cnt != 1 {
				t.Fatalf("item %d delivered %d times (double delivery!)", idHash, cnt)
			}
		}
		if len(seen) != totalItems {
			t.Fatalf("delivered %d unique items, want %d (lost items!)", len(seen), totalItems)
		}
	})

	t.Run("CascadeActiveDedicatedVsConcurrentPutFuture", func(t *testing.T) {
		s, _, clk := openTestStore(t, 2010, func(o *Options) {
			o.PromoteThresholdBytes = 32 << 10 // promote quickly to 0x12 dedicated block
		})
		now := clk.NowMS()
		// Target L2 bucket (2h from now) so PutFuture puts into L2 and AdvanceWheel cascades L2->L1.
		targetMS := ((now + 2*3600*1000) / (3600 * 1000)) * (3600 * 1000) + 120*1000

		// Promote the L2 bucket to an active (unsealed) wb.dedicated buffer!
		var wantIDs sync.Map
		var initItems []ColdItem
		for i := 0; i < 40; i++ {
			lsn := uint64(i + 1)
			it := makeTestItem(lsn, 77, targetMS+int64(i%3)*60*1000, now, lsn, 2048)
			initItems = append(initItems, it)
			wantIDs.Store(it.ItemIDHash, true)
		}
		if _, err := s.PutFuture(1, initItems); err != nil {
			t.Fatalf("PutFuture init: %v", err)
		}

		// Concurrently append more items into the EXACT same L2 bucket while AdvanceWheel
		// cascades L2->L1 with a yielding isCanceled callback!
		const extra = 30
		startCh := make(chan struct{})
		var putWg sync.WaitGroup
		putWg.Add(1)
		go func() {
			defer putWg.Done()
			<-startCh
			for i := 0; i < extra; i++ {
				lsn := uint64(1000 + i)
				it := makeTestItem(lsn, 77, targetMS+int64(i%3)*60*1000, now, lsn, 2048)
				wantIDs.Store(it.ItemIDHash, true)
				if _, err := s.PutFuture(1, []ColdItem{it}); err != nil {
					t.Errorf("concurrent PutFuture %d: %v", i, err)
					return
				}
			}
		}()

		var closedOnce sync.Once
		_, _, err := s.AdvanceWheel(ctx, 1, targetMS-4*60*1000, CascadeBudget{}, func(_ [16]byte, _ uint64, _ uint64) bool {
			closedOnce.Do(func() { close(startCh) })
			time.Sleep(100 * time.Microsecond)
			return false
		}, func(_ []ColdItem, _ bool) error {
			return nil
		})
		if err != nil {
			t.Fatalf("AdvanceWheel cascade: %v", err)
		}
		closedOnce.Do(func() { close(startCh) })
		putWg.Wait()

		// Now advance past targetMS + 10m and collect ALL due items!
		got := make(map[uint64]int)
		_, _, err = s.AdvanceWheel(ctx, 1, targetMS+10*60*1000, CascadeBudget{}, nil, func(batch []ColdItem, _ bool) error {
			for _, it := range batch {
				got[it.ItemIDHash]++
			}
			return nil
		})
		if err != nil {
			t.Fatalf("AdvanceWheel final promote: %v", err)
		}

		wantCount := 0
		wantIDs.Range(func(k, _ any) bool {
			wantCount++
			idHash := k.(uint64)
			if got[idHash] != 1 {
				t.Errorf("wheel item %d delivered %d times, want 1", idHash, got[idHash])
			}
			return true
		})
		if len(got) != wantCount {
			t.Fatalf("got %d unique items, want %d", len(got), wantCount)
		}
	})

	t.Run("WheelErrorPreservesDeferredSameBucketAndStaging", func(t *testing.T) {
		s, _, clk := openTestStore(t, 2011, nil)
		now := clk.NowMS()
		// Align baseSec to whole second; put one item at +100ms (due at +500ms) and one at +800ms
		// (same L0 second bucket, NOT yet due at +500ms -> goes into deferredSameBucket!).
		baseSecMS := (now/1000 + 2) * 1000
		itDue := makeTestItem(1, 88, baseSecMS+100, now, 1, 256)
		itDeferred := makeTestItem(2, 88, baseSecMS+800, now, 2, 256)
		itDue2 := makeTestItem(3, 88, baseSecMS+200, now, 3, 256)

		// Put itDeferred + itDue into slot 0 (flushed), and itDue2 into RAM staging!
		if _, err := s.PutFuture(1, []ColdItem{itDeferred, itDue}); err != nil {
			t.Fatalf("PutFuture 1: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}
		if _, err := s.PutFuture(1, []ColdItem{itDue2}); err != nil {
			t.Fatalf("PutFuture 2: %v", err)
		}

		// Fail on the 2nd onDue callback (after itDeferred was already added to deferredSameBucket!).
		calls := 0
		sentinelErr := errors.New("injected onDue error")
		var got []ColdItem
		_, _, err := s.AdvanceWheel(ctx, 1, baseSecMS+500, CascadeBudget{}, nil, func(batch []ColdItem, _ bool) error {
			calls++
			if calls == 2 {
				return sentinelErr
			}
			got = append(got, batch...)
			return nil
		})
		if !errors.Is(err, sentinelErr) {
			t.Fatalf("expected sentinelErr on 2nd onDue, got %v", err)
		}

		// Retry AdvanceWheel past baseSecMS+1000 -> BOTH itDue2 AND itDeferred MUST survive!
		_, _, err = s.AdvanceWheel(ctx, 1, baseSecMS+1000, CascadeBudget{}, nil, func(batch []ColdItem, _ bool) error {
			got = append(got, batch...)
			return nil
		})
		if err != nil {
			t.Fatalf("AdvanceWheel retry: %v", err)
		}
		gotMap := make(map[uint64]int)
		for _, it := range got {
			gotMap[it.ItemIDHash]++
		}
		for _, want := range []ColdItem{itDue, itDeferred, itDue2} {
			if gotMap[want.ItemIDHash] != 1 {
				t.Fatalf("item %d delivered %d times after error recovery, want 1", want.ItemIDHash, gotMap[want.ItemIDHash])
			}
		}
	})
}

// TestNew5_LastMutLSNPersistenceAndWatermark verifies ColdItem.LastMutLSN
// round-trips durably through disk + recovery and advances MaxPersistedLSN.
func TestNew5_LastMutLSNPersistenceAndWatermark(t *testing.T) {
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(2012))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	now := clk.NowMS()

	s, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	it := makeTestItem(10, 42, now, now, 10, 512)
	it.LastMutLSN = 777
	if _, err := s.AppendFIFO(1, 42, LaneNormal, false, []ColdItem{it}); err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, 777); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	if got := s.MaxPersistedLSN(); got != 777 {
		t.Fatalf("MaxPersistedLSN=%d, want 777 (LastMutLSN)", got)
	}
	_ = s.Close()

	s2, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer s2.Close()
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if got := s2.MaxPersistedLSN(); got != 777 {
		t.Fatalf("recovered MaxPersistedLSN=%d, want 777", got)
	}
	var popped []ColdItem
	if _, err := s2.PopFIFO(ctx, 1, 42, LaneNormal, 10, 0, nil, &popped); err != nil {
		t.Fatalf("PopFIFO: %v", err)
	}
	if len(popped) != 1 {
		t.Fatalf("popped=%d, want 1", len(popped))
	}
	assertItemsEqual(t, popped[0], it)
}

// TestNew7_SealSharedWriterAndSlot61Page1023FsyncErrorSafety verifies that a
// Page-1023 write/fsync failure on slot 61 never orphans slot 61 and that a
// sealSharedWriterLocked Fdatasync error keeps the writer tracked and re-dirties
// slots on retry so data survives power loss.
func TestNew7_SealSharedWriterAndSlot61Page1023FsyncErrorSafety(t *testing.T) {
	ctx := context.Background()
	fs := sim.NewSimFS(sim.NewRand(2013))
	fs.SetRequireAlignedIO(PageSize)
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	now := clk.NowMS()

	s, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Fill 61 slots (0..60) into one 0x11 shared block.
	for p := 1; p <= SharedSlotsPerBlock-1; p++ {
		it := makeTestItem(uint64(p), PointerHash(p), now+int64(p), now, uint64(p), 512)
		if _, err := s.AppendFIFO(1, PointerHash(p), LaneNormal, false, []ColdItem{it}); err != nil {
			t.Fatalf("AppendFIFO %d: %v", p, err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo %d: %v", p, err)
		}
	}

	// Append slot 61 (62nd slot, triggers Page-1023 seal) and inject a write error
	// on Page 1023 (the 2nd Pwrite: slot 61 Pwrite succeeds, Page 1023 Pwrite fails?
	// Use InjectSyncError(1) right after slot 61 Fdatasync by failing the Page-1023 Pwrite!).
	it62 := makeTestItem(62, PointerHash(62), now+62, now, 62, 512)
	if _, err := s.AppendFIFO(1, PointerHash(62), LaneNormal, false, []ColdItem{it62}); err != nil {
		t.Fatalf("AppendFIFO 62: %v", err)
	}
	// First Fdatasync is for slot 61 data (succeeds if we inject 1 write error? No, InjectWriteError hits slot 61 first).
	// Instead, fail the 2nd Fdatasync? SimFS InjectSyncError fails the NEXT N syncs, so let's
	// verify BOTH: (a) sync error on slot 61 data Fdatasync rolls back cleanly, and
	// (b) sync error during PinSnapshotWithHandle -> sealSharedWriterLocked keeps writer active!
	fs.InjectSyncError(sim.ErrInjectedIO, 1)
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); !errors.Is(err, sim.ErrInjectedIO) {
		t.Fatalf("expected ErrInjectedIO on slot 61 data Fdatasync, got %v", err)
	}
	// Retry FlushUpTo -> succeeds and seals all 62 slots cleanly!
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("retry FlushUpTo slot 61 failed: %v", err)
	}

	// Now write 1 item into a brand-new 0x11 block, inject sync error on PinSnapshotWithHandle
	// (hits sealSharedWriterLocked), retry PinSnapshotWithHandle, then Crash(PowerLossDropAll)!
	it63 := makeTestItem(63, PointerHash(63), now+63, now, 63, 512)
	if _, err := s.AppendFIFO(1, PointerHash(63), LaneNormal, false, []ColdItem{it63}); err != nil {
		t.Fatalf("AppendFIFO 63: %v", err)
	}
	// Allocate and write slot 0 without syncing yet (FlushUpTo on slot 0 is avoided by flushing via PinSnapshot).
	// First flush slab to slot 0 (which allocates block + Page 0 Fdatasync, leaving slot 0 unsynced).
	s.mu.Lock()
	slab63 := s.fifos[ptrLaneKey{vshard: 1, ptr: 63, lane: LaneNormal}].staging
	if _, err := s.flushStagingSlabLocked(slab63, false); err != nil {
		s.mu.Unlock()
		t.Fatalf("flushStagingSlabLocked 63: %v", err)
	}
	s.mu.Unlock()

	fs.InjectSyncError(sim.ErrInjectedIO, 1)
	if _, _, _, _, err := s.PinSnapshotWithHandle(0); !errors.Is(err, sim.ErrInjectedIO) {
		t.Fatalf("expected ErrInjectedIO in sealSharedWriterLocked, got %v", err)
	}

	// Retry PinSnapshotWithHandle -> MUST re-dirty slot 0 (needsRewrite=true) and sync cleanly!
	_, _, _, unpin, err := s.PinSnapshotWithHandle(0)
	if err != nil {
		t.Fatalf("retry PinSnapshotWithHandle failed: %v", err)
	}
	unpin()

	fs.Crash(sim.PowerLossDropAll)

	s2, err := Open(Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer s2.Close()
	if err := s2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	for p := 1; p <= 63; p++ {
		var dst []ColdItem
		if _, err := s2.PopFIFO(ctx, 1, PointerHash(p), LaneNormal, 10, 0, nil, &dst); err != nil {
			t.Fatalf("PopFIFO ptr %d: %v", p, err)
		}
		if len(dst) != 1 {
			t.Fatalf("ptr %d lost after crash! got %d items, want 1", p, len(dst))
		}
	}
}

// TestNew30_PopFIFOChunkedReadsWithNonNilIsCanceled verifies that PopFIFO on a
// 4 MiB 0x10 dedicated block uses 256 KiB sequential chunked reads even when a
// non-nil isCanceled TombstoneCheck is provided (instead of reading the whole 4 MiB block).
func TestNew30_PopFIFOChunkedReadsWithNonNilIsCanceled(t *testing.T) {
	s, fs, clk := openTestStore(t, 2014, func(o *Options) {
		o.PromoteThresholdBytes = 32 << 10
	})
	ctx := context.Background()
	now := clk.NowMS()

	// Fill > 1 full 4 MiB 0x10 dedicated block (1200 * ~4 KiB > 4 MiB) so block 1 seals!
	const total = 1200
	items := make([]ColdItem, total)
	for i := 0; i < total; i++ {
		lsn := uint64(i + 1)
		items[i] = makeTestItem(lsn, 888, now+int64(i), now, lsn, 3900)
	}
	if _, err := s.AppendFIFO(1, 888, LaneNormal, false, items); err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	// Drain initial Tier-1 0x11 slot(s) until head is a sealed 0x10 block.
	var warmup []ColdItem
	for {
		s.mu.Lock()
		st := s.fifos[ptrLaneKey{vshard: 1, ptr: 888, lane: LaneNormal}]
		isDed := st != nil && len(st.segs) > 0 && st.segs[0].blockType == BlockTypeFIFODedicated && st.segs[0].sealed
		s.mu.Unlock()
		if isDed {
			break
		}
		ps, err := s.PopFIFO(ctx, 1, 888, LaneNormal, 10, 0, nil, &warmup)
		if err != nil {
			t.Fatalf("warmup PopFIFO: %v", err)
		}
		if ps.ColdEmpty {
			t.Fatalf("never reached a sealed 0x10 block during warmup")
		}
	}

	// Pop 10 items with a non-nil isCanceled callback (0% canceled): must read ~256 KiB!
	readsBefore := fs.Stats().BytesRead
	var dst []ColdItem
	ps, err := s.PopFIFO(ctx, 1, 888, LaneNormal, 10, 0, func(_ [16]byte, _ uint64, _ uint64) bool {
		return false
	}, &dst)
	if err != nil {
		t.Fatalf("PopFIFO with isCanceled: %v", err)
	}
	readsAfter := fs.Stats().BytesRead
	delta := readsAfter - readsBefore
	if ps.ItemsPopped != 10 || len(dst) != 10 {
		t.Fatalf("popped=%d len=%d, want 10", ps.ItemsPopped, len(dst))
	}
	// Must read a single 256 KiB chunk (not the full ~4 MiB block!).
	if delta > 512<<10 {
		t.Fatalf("PopFIFO with non-nil isCanceled read %d bytes (> 512 KiB); expected 256 KiB chunked read!", delta)
	}

	// Pop 40 live items with 50% canceled: exercises multi-chunk refill while still reading << 4 MiB!
	readsBefore = fs.Stats().BytesRead
	dst = dst[:0]
	ps, err = s.PopFIFO(ctx, 1, 888, LaneNormal, 40, 0, func(_ [16]byte, _ uint64, enqueueLSN uint64) bool {
		return enqueueLSN%2 == 0
	}, &dst)
	if err != nil {
		t.Fatalf("PopFIFO 50%% canceled: %v", err)
	}
	delta = fs.Stats().BytesRead - readsBefore
	if ps.ItemsPopped != 40 || len(dst) != 40 || ps.ItemsSkipped < 35 {
		t.Fatalf("50%% canceled pop: popped=%d skipped=%d len=%d", ps.ItemsPopped, ps.ItemsSkipped, len(dst))
	}
	if delta > 1<<20 {
		t.Fatalf("50%% canceled PopFIFO read %d bytes (> 1 MiB); expected chunked reads!", delta)
	}
}

// copySnapshotToStore streams all pinned files from sender to receiver using
// ReadSnapshotChunkForPin / WriteSnapshotChunk / FinalizeSnapshotFile.
func copySnapshotToStore(t *testing.T, sender *ODirectFIFOWheelStore, pinID uint64, files []SnapshotFile, receiver *ODirectFIFOWheelStore) {
	t.Helper()
	buf := make([]byte, 64<<10)
	for _, f := range files {
		var off int64
		for off < f.Size {
			n, err := sender.ReadSnapshotChunkForPin(pinID, f.Name, off, buf)
			if n > 0 {
				if werr := receiver.WriteSnapshotChunk(f.Name, off, buf[:n]); werr != nil {
					t.Fatalf("WriteSnapshotChunk(%s, %d): %v", f.Name, off, werr)
				}
				off += int64(n)
			}
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("ReadSnapshotChunkForPin(%s, %d): %v", f.Name, off, err)
			}
		}
		if err := receiver.FinalizeSnapshotFile(f.Name); err != nil {
			t.Fatalf("FinalizeSnapshotFile(%s): %v", f.Name, err)
		}
	}
}

// TestP1_Round2_1_PopFIFOReturnsPartialItemsOnSecondSegmentError verifies that
// when PopFIFO commits segment 1 and then hits an error on segment 2 (both EIO
// and context cancellation), *dst ALWAYS retains all items already popped from
// segment 1 alongside accurate PopStats.
func TestP1_Round2_1_PopFIFOReturnsPartialItemsOnSecondSegmentError(t *testing.T) {
	s, fs, clk := openTestStore(t, 2101, nil)
	ctx := context.Background()
	now := clk.NowMS()

	// Part A: 2 flushed segments on ptr=42; inject EIO when reading segment 2.
	seg1 := make([]ColdItem, 5)
	for i := range seg1 {
		lsn := uint64(i + 1)
		seg1[i] = makeTestItem(lsn, 42, now+int64(i), now, lsn, 512)
	}
	if _, err := s.AppendFIFO(1, 42, LaneNormal, false, seg1); err != nil {
		t.Fatalf("AppendFIFO seg1: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo seg1: %v", err)
	}

	seg2 := make([]ColdItem, 5)
	for i := range seg2 {
		lsn := uint64(i + 6)
		seg2[i] = makeTestItem(lsn, 42, now+int64(i+5), now, lsn, 512)
	}
	if _, err := s.AppendFIFO(1, 42, LaneNormal, false, seg2); err != nil {
		t.Fatalf("AppendFIFO seg2: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo seg2: %v", err)
	}

	var partialEIO []ColdItem
	injected := false
	psEIO, err := s.PopFIFO(ctx, 1, 42, LaneNormal, 10, 0, func(_ [16]byte, _ uint64, enqueueLSN uint64) bool {
		// Inject a single read EIO right after segment 1's last item is evaluated
		// so segment 1 commits and segment 2's disk read fails.
		if enqueueLSN == 5 && !injected {
			injected = true
			fs.InjectReadError(sim.ErrInjectedIO, 1)
		}
		return false
	}, &partialEIO)
	if !errors.Is(err, sim.ErrInjectedIO) {
		t.Fatalf("expected ErrInjectedIO on segment 2, got err=%v", err)
	}
	if len(partialEIO) != 5 || psEIO.ItemsPopped != 5 {
		t.Fatalf("partial EIO pop lost segment 1 items: len(dst)=%d ItemsPopped=%d, want 5", len(partialEIO), psEIO.ItemsPopped)
	}
	if psEIO.BytesRead <= 0 || psEIO.ColdEmpty || psEIO.NewWatermarkMS != seg2[0].AtMS {
		t.Fatalf("unexpected partial EIO stats: %+v (want BytesRead>0, ColdEmpty=false, NewWatermarkMS=%d)", psEIO, seg2[0].AtMS)
	}
	for i := range seg1 {
		assertItemsEqual(t, partialEIO[i], seg1[i])
	}

	// Subsequent PopFIFO must return segment 2 cleanly with zero duplicates or losses.
	var restEIO []ColdItem
	psRest, err := s.PopFIFO(ctx, 1, 42, LaneNormal, 10, 0, nil, &restEIO)
	if err != nil {
		t.Fatalf("PopFIFO rest after EIO: %v", err)
	}
	if len(restEIO) != 5 || !psRest.ColdEmpty {
		t.Fatalf("rest after EIO: len=%d coldEmpty=%v, want 5/true", len(restEIO), psRest.ColdEmpty)
	}
	for i := range seg2 {
		assertItemsEqual(t, restEIO[i], seg2[i])
	}

	// Part B: 2 flushed segments on ptr=43; cancel ctx after segment 1 commits.
	seg3 := make([]ColdItem, 5)
	for i := range seg3 {
		lsn := uint64(i + 11)
		seg3[i] = makeTestItem(lsn, 43, now+int64(i+10), now, lsn, 512)
	}
	if _, err := s.AppendFIFO(1, 43, LaneNormal, false, seg3); err != nil {
		t.Fatalf("AppendFIFO seg3: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo seg3: %v", err)
	}
	seg4 := make([]ColdItem, 5)
	for i := range seg4 {
		lsn := uint64(i + 16)
		seg4[i] = makeTestItem(lsn, 43, now+int64(i+15), now, lsn, 512)
	}
	if _, err := s.AppendFIFO(1, 43, LaneNormal, false, seg4); err != nil {
		t.Fatalf("AppendFIFO seg4: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo seg4: %v", err)
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	var partialCancel []ColdItem
	psCancel, err := s.PopFIFO(cancelCtx, 1, 43, LaneNormal, 10, 0, func(_ [16]byte, _ uint64, enqueueLSN uint64) bool {
		if enqueueLSN == 15 {
			cancel()
		}
		return false
	}, &partialCancel)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled before segment 2, got err=%v", err)
	}
	if len(partialCancel) != 5 || psCancel.ItemsPopped != 5 {
		t.Fatalf("partial cancel pop lost segment 1 items: len(dst)=%d ItemsPopped=%d, want 5", len(partialCancel), psCancel.ItemsPopped)
	}
	if psCancel.ColdEmpty || psCancel.NewWatermarkMS != seg4[0].AtMS {
		t.Fatalf("unexpected partial cancel stats: %+v (want ColdEmpty=false, NewWatermarkMS=%d)", psCancel, seg4[0].AtMS)
	}
	for i := range seg3 {
		assertItemsEqual(t, partialCancel[i], seg3[i])
	}

	var restCancel []ColdItem
	psRest2, err := s.PopFIFO(ctx, 1, 43, LaneNormal, 10, 0, nil, &restCancel)
	if err != nil {
		t.Fatalf("PopFIFO rest after cancel: %v", err)
	}
	if len(restCancel) != 5 || !psRest2.ColdEmpty {
		t.Fatalf("rest after cancel: len=%d coldEmpty=%v, want 5/true", len(restCancel), psRest2.ColdEmpty)
	}
	for i := range seg4 {
		assertItemsEqual(t, restCancel[i], seg4[i])
	}
}

// TestP1_Round2_2_SnapshotIncludesCheckpointPinnedPendingRecycleBlocks verifies
// that PinSnapshotWithHandle includes BlockStatePendingRecycle blocks that are
// still pinned by the selected 0x13 checkpoint (keeping them pinned until
// unpin()) so followers recover every job referenced by that 0x13 checkpoint.
func TestP1_Round2_2_SnapshotIncludesCheckpointPinnedPendingRecycleBlocks(t *testing.T) {
	sender, _, clk := openTestStore(t, 2102, nil)
	ctx := context.Background()
	now := clk.NowMS()

	// Spill 2 jobs into two distinct dedicated 0x10 blocks (3 MiB each > half a 4 MiB block).
	job1 := makeTestItem(1, 501, now+1, now, 1, 3<<20)
	job2 := makeTestItem(2, 501, now+2, now, 2, 3<<20)
	hints, err := sender.AppendFIFO(1, 501, LaneNormal, false, []ColdItem{job1, job2})
	if err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}
	if err := sender.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	if len(hints) != 2 || !hints[0].Valid || !hints[1].Valid || hints[0].BlockID == hints[1].BlockID {
		t.Fatalf("expected 2 distinct blocks for job1 & job2, got hints=%+v", hints)
	}
	block1ID := hints[0].BlockID

	// Write a caller-owned Payload 0x13 checkpoint pinning BOTH blocks at seq=1.
	ckpt1 := CheckpointData{
		CheckpointLSN:      2,
		PersistedCommitLSN: 2,
		Payload:            []byte("hot-state-lsn-2"),
	}
	if err := sender.WriteCheckpoint(ctx, 1, ckpt1); err != nil {
		t.Fatalf("WriteCheckpoint: %v", err)
	}

	// Volatile PopFIFO of job1 drains block1 into BlockStatePendingRecycle while
	// remaining checkpoint-pinned by ckpt1.
	var popped1 []ColdItem
	if _, err := sender.PopFIFO(ctx, 1, 501, LaneNormal, 1, 0, nil, &popped1); err != nil {
		t.Fatalf("volatile PopFIFO job1: %v", err)
	}
	if len(popped1) != 1 {
		t.Fatalf("expected 1 popped item, got %d", len(popped1))
	}

	sender.mu.Lock()
	m1 := sender.blocks[block1ID]
	if m1 == nil || m1.State != BlockStatePendingRecycle || m1.CkptPinnedSeq == 0 || !sender.isCheckpointPinnedLocked(m1) {
		sender.mu.Unlock()
		t.Fatalf("expected block %d to be PendingRecycle & checkpoint-pinned, got %+v", block1ID, m1)
	}
	sender.mu.Unlock()

	// Pin snapshot: MUST include block1 AND increment its PinnedCount!
	pinID, snapLSN, files, unpin, err := sender.PinSnapshotWithHandle(2)
	if err != nil {
		t.Fatalf("PinSnapshotWithHandle: %v", err)
	}
	if snapLSN != 2 {
		t.Fatalf("snapLSN=%d, want 2", snapLSN)
	}
	foundBlock1 := false
	for _, f := range files {
		if f.BlockID == block1ID {
			foundBlock1 = true
			break
		}
	}
	if !foundBlock1 {
		unpin()
		t.Fatalf("snapshot manifest omitted checkpoint-pinned PendingRecycle block %d! files=%+v", block1ID, files)
	}

	// Writing a superseding checkpoint on sender while pinned MUST NOT recycle block1
	// until unpin() runs.
	ckpt2 := CheckpointData{
		CheckpointLSN:      3,
		PersistedCommitLSN: 3,
		Payload:            []byte("hot-state-lsn-3"),
	}
	if err := sender.WriteCheckpoint(ctx, 1, ckpt2); err != nil {
		unpin()
		t.Fatalf("WriteCheckpoint superseding: %v", err)
	}
	sender.mu.Lock()
	if sender.blocks[block1ID].State != BlockStatePendingRecycle || sender.blocks[block1ID].PinnedCount != 1 {
		sender.mu.Unlock()
		unpin()
		t.Fatalf("block %d recycled prematurely while snapshot-pinned! meta=%+v", block1ID, sender.blocks[block1ID])
	}
	sender.mu.Unlock()

	// Stream snapshot to follower and recover.
	receiver, _, _ := openTestStore(t, 2103, nil)
	if err := receiver.WipeForInstall(); err != nil {
		unpin()
		t.Fatalf("receiver WipeForInstall: %v", err)
	}
	copySnapshotToStore(t, sender, pinID, files, receiver)
	unpin()

	// After unpin, block1 on sender should now have recycled cleanly to BlockStateFree.
	sender.mu.Lock()
	if sender.blocks[block1ID].State != BlockStateFree {
		sender.mu.Unlock()
		t.Fatalf("expected block %d to recycle after unpin(), got state=%v", block1ID, sender.blocks[block1ID].State)
	}
	sender.mu.Unlock()

	if err := receiver.ResetFromSnapshot(ctx); err != nil {
		t.Fatalf("receiver ResetFromSnapshot: %v", err)
	}
	gotCkpt, ok := receiver.LatestCheckpoint(1)
	if !ok || string(gotCkpt.Payload) != "hot-state-lsn-2" {
		t.Fatalf("receiver checkpoint mismatch: ok=%v ckpt=%+v", ok, gotCkpt)
	}

	// Follower MUST recover BOTH job1 and job2!
	var rxItems []ColdItem
	psRx, err := receiver.PopFIFO(ctx, 1, 501, LaneNormal, 10, 0, nil, &rxItems)
	if err != nil {
		t.Fatalf("receiver PopFIFO: %v", err)
	}
	if len(rxItems) != 2 || !psRx.ColdEmpty {
		t.Fatalf("receiver recovered %d items (coldEmpty=%v), want 2/true", len(rxItems), psRx.ColdEmpty)
	}
	assertItemsEqual(t, rxItems[0], job1)
	assertItemsEqual(t, rxItems[1], job2)
}

// TestP1_Round2_3_PhasedInstallKeepsMarkerUntilComplete verifies the two-phase
// InstallPhasedColdStore contract: ReloadSnapshotFiles loads blocks/checkpoint
// while preserving coldqueue.install.inprogress and NeedsCatchup()==true across
// crashes, and CompleteSnapshotInstall durably removes the marker and clears
// NeedsCatchup().
func TestP1_Round2_3_PhasedInstallKeepsMarkerUntilComplete(t *testing.T) {
	sender, _, clk := openTestStore(t, 2104, nil)
	ctx := context.Background()
	now := clk.NowMS()

	items := []ColdItem{
		makeTestItem(1, 601, now+1, now, 1, 512),
		makeTestItem(2, 601, now+2, now, 2, 512),
	}
	if _, err := sender.AppendFIFO(1, 601, LaneNormal, false, items); err != nil {
		t.Fatalf("sender AppendFIFO: %v", err)
	}
	if err := sender.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("sender FlushUpTo: %v", err)
	}
	if err := sender.WriteCheckpoint(ctx, 1, CheckpointData{
		CheckpointLSN:      2,
		PersistedCommitLSN: 2,
		Payload:            []byte("phased-ckpt"),
	}); err != nil {
		t.Fatalf("sender WriteCheckpoint: %v", err)
	}

	pinID, _, files, unpin, err := sender.PinSnapshotWithHandle(2)
	if err != nil {
		t.Fatalf("sender PinSnapshotWithHandle: %v", err)
	}
	defer unpin()

	rxFS := sim.NewSimFS(sim.NewRand(2105))
	rxFS.SetRequireAlignedIO(PageSize)
	rx1, err := Open(Options{FS: rxFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("open receiver1: %v", err)
	}
	var iface ColdQueueStore = rx1
	phased1, ok := iface.(InstallPhasedColdStore)
	if !ok {
		t.Fatalf("ODirectFIFOWheelStore must implement InstallPhasedColdStore")
	}

	if err := rx1.WipeForInstall(); err != nil {
		t.Fatalf("WipeForInstall: %v", err)
	}
	copySnapshotToStore(t, sender, pinID, files, rx1)

	// Phase 1: ReloadSnapshotFiles recovers files & checkpoint but MUST keep
	// install marker on disk and NeedsCatchup() == true!
	if err := phased1.ReloadSnapshotFiles(ctx); err != nil {
		t.Fatalf("ReloadSnapshotFiles: %v", err)
	}
	if !rx1.HasInstallMarker() || !rx1.NeedsCatchup() {
		t.Fatalf("after ReloadSnapshotFiles: HasInstallMarker=%v NeedsCatchup=%v, want true/true",
			rx1.HasInstallMarker(), rx1.NeedsCatchup())
	}
	if ckpt, ok := rx1.LatestCheckpoint(1); !ok || string(ckpt.Payload) != "phased-ckpt" {
		t.Fatalf("LatestCheckpoint after ReloadSnapshotFiles: ok=%v payload=%q", ok, string(ckpt.Payload))
	}
	var dummy []ColdItem
	if _, err := rx1.PopFIFO(ctx, 1, 601, LaneNormal, 10, 0, nil, &dummy); !errors.Is(err, ErrNeedsCatchup) {
		t.Fatalf("PopFIFO before CompleteSnapshotInstall: got %v, want ErrNeedsCatchup", err)
	}

	// Simulate crash BEFORE CompleteSnapshotInstall (e.g. wal.AppendShardReset failed).
	_ = rx1.Close()
	rxFS.Crash(sim.PowerLossDropAll)

	rx2, err := Open(Options{FS: rxFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("reopen receiver2 after pre-complete crash: %v", err)
	}
	if !rx2.HasInstallMarker() || !rx2.NeedsCatchup() {
		t.Fatalf("after pre-complete crash reopen: HasInstallMarker=%v NeedsCatchup=%v, want true/true",
			rx2.HasInstallMarker(), rx2.NeedsCatchup())
	}
	if err := rx2.Recover(ctx); !errors.Is(err, ErrNeedsCatchup) {
		t.Fatalf("Recover while marker present: got %v, want ErrNeedsCatchup", err)
	}

	// Complete phased install on reopened store.
	if err := rx2.ReloadSnapshotFiles(ctx); err != nil {
		t.Fatalf("rx2 ReloadSnapshotFiles: %v", err)
	}
	if err := rx2.CompleteSnapshotInstall(); err != nil {
		t.Fatalf("rx2 CompleteSnapshotInstall: %v", err)
	}
	if rx2.HasInstallMarker() || rx2.NeedsCatchup() {
		t.Fatalf("after CompleteSnapshotInstall: HasInstallMarker=%v NeedsCatchup=%v, want false/false",
			rx2.HasInstallMarker(), rx2.NeedsCatchup())
	}

	var got []ColdItem
	ps, err := rx2.PopFIFO(ctx, 1, 601, LaneNormal, 10, 0, nil, &got)
	if err != nil {
		t.Fatalf("rx2 PopFIFO: %v", err)
	}
	if len(got) != 2 || !ps.ColdEmpty {
		t.Fatalf("rx2 popped %d items (coldEmpty=%v), want 2/true", len(got), ps.ColdEmpty)
	}
	assertItemsEqual(t, got[0], items[0])
	assertItemsEqual(t, got[1], items[1])
	_ = rx2.Close()

	// Verify marker removal was durably SyncDired across a subsequent crash.
	rxFS.Crash(sim.PowerLossDropAll)
	rx3, err := Open(Options{FS: rxFS, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("reopen receiver3: %v", err)
	}
	defer rx3.Close()
	if rx3.HasInstallMarker() || rx3.NeedsCatchup() {
		t.Fatalf("after durable CompleteSnapshotInstall crash: HasInstallMarker=%v NeedsCatchup=%v, want false/false",
			rx3.HasInstallMarker(), rx3.NeedsCatchup())
	}
}

// TestP1_Round2_6_PopFIFOByteCapStopsCleanlyWithOversizedNextItem verifies that
// PopFIFO never infinite-loops when poppedBytes < maxBytes and the next live
// item alone exceeds the remaining byte budget (across dedicated 0x10, shared
// 0x11, and RAM staging-slab paths), while guaranteeing forward progress when
// the very first item alone exceeds maxBytes.
func TestP1_Round2_6_PopFIFOByteCapStopsCleanlyWithOversizedNextItem(t *testing.T) {
	s, _, clk := openTestStore(t, 2106, nil)
	ctx := context.Background()
	now := clk.NowMS()

	// 1. Dedicated 0x10 path: six 3 MiB items with maxBytes=16 MiB.
	const itemPayload = 3 << 20
	sixItems := make([]ColdItem, 6)
	for i := range sixItems {
		lsn := uint64(i + 1)
		sixItems[i] = makeTestItem(lsn, 700, now+int64(i), now, lsn, itemPayload)
	}
	if _, err := s.AppendFIFO(1, 700, LaneNormal, false, sixItems); err != nil {
		t.Fatalf("AppendFIFO 6x3MiB: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo 6x3MiB: %v", err)
	}

	var batch1 []ColdItem
	ps1, err := s.PopFIFO(ctx, 1, 700, LaneNormal, 100, 16<<20, nil, &batch1)
	if err != nil {
		t.Fatalf("PopFIFO batch1: %v", err)
	}
	if len(batch1) != 5 || ps1.ItemsPopped != 5 || ps1.ColdEmpty {
		t.Fatalf("batch1: len=%d popped=%d coldEmpty=%v, want 5/5/false", len(batch1), ps1.ItemsPopped, ps1.ColdEmpty)
	}
	for i := 0; i < 5; i++ {
		assertItemsEqual(t, batch1[i], sixItems[i])
	}

	var batch2 []ColdItem
	ps2, err := s.PopFIFO(ctx, 1, 700, LaneNormal, 100, 16<<20, nil, &batch2)
	if err != nil {
		t.Fatalf("PopFIFO batch2: %v", err)
	}
	if len(batch2) != 1 || ps2.ItemsPopped != 1 || !ps2.ColdEmpty {
		t.Fatalf("batch2: len=%d popped=%d coldEmpty=%v, want 1/1/true", len(batch2), ps2.ItemsPopped, ps2.ColdEmpty)
	}
	assertItemsEqual(t, batch2[0], sixItems[5])

	// 2. Forward progress when the very first item (3 MiB) exceeds maxBytes (1 MiB).
	bigFirst := makeTestItem(10, 701, now+10, now, 10, itemPayload)
	if _, err := s.AppendFIFO(1, 701, LaneNormal, false, []ColdItem{bigFirst}); err != nil {
		t.Fatalf("AppendFIFO bigFirst: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo bigFirst: %v", err)
	}
	var single []ColdItem
	psSingle, err := s.PopFIFO(ctx, 1, 701, LaneNormal, 100, 1<<20, nil, &single)
	if err != nil {
		t.Fatalf("PopFIFO bigFirst: %v", err)
	}
	if len(single) != 1 || psSingle.ItemsPopped != 1 || !psSingle.ColdEmpty {
		t.Fatalf("bigFirst: len=%d popped=%d coldEmpty=%v, want 1/1/true", len(single), psSingle.ItemsPopped, psSingle.ColdEmpty)
	}
	assertItemsEqual(t, single[0], bigFirst)

	// 3. Shared-slab 0x11 path (flushed) AND RAM staging-slab path (unflushed, LanePriority with segments):
	// six 10 KiB items with maxBytes=35 KiB -> 3 items (~30 KiB), then 3 items.
	for _, tc := range []struct {
		name  string
		ptr   PointerHash
		lane  LaneID
		flush bool
	}{
		{name: "shared-0x11", ptr: 702, lane: LaneNormal, flush: true},
		{name: "staging-normal", ptr: 703, lane: LaneNormal, flush: false},
		{name: "staging-priority-mixed", ptr: 704, lane: LanePriority, flush: false},
	} {
		items := make([]ColdItem, 6)
		for i := range items {
			lsn := uint64(100 + int(tc.ptr)*10 + i)
			items[i] = makeTestItem(lsn, tc.ptr, now+int64(i), now, lsn, 10<<10)
		}
		if tc.name == "staging-priority-mixed" {
			// Put 2 items in a flushed 0x11 segment (later AtMS) and 4 in RAM staging (earlier AtMS)
			// so staging hits byteBudgetHit while moreSegs==true in LanePriority.
			if _, err := s.AppendFIFO(1, tc.ptr, tc.lane, false, items[4:]); err != nil {
				t.Fatalf("%s AppendFIFO seg: %v", tc.name, err)
			}
			if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
				t.Fatalf("%s FlushUpTo seg: %v", tc.name, err)
			}
			if _, err := s.AppendFIFO(1, tc.ptr, tc.lane, false, items[:4]); err != nil {
				t.Fatalf("%s AppendFIFO staging: %v", tc.name, err)
			}
		} else {
			if _, err := s.AppendFIFO(1, tc.ptr, tc.lane, false, items); err != nil {
				t.Fatalf("%s AppendFIFO: %v", tc.name, err)
			}
			if tc.flush {
				if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
					t.Fatalf("%s FlushUpTo: %v", tc.name, err)
				}
			}
		}

		var got1, got2 []ColdItem
		p1, err := s.PopFIFO(ctx, 1, tc.ptr, tc.lane, 100, 35<<10, nil, &got1)
		if err != nil {
			t.Fatalf("%s PopFIFO 1: %v", tc.name, err)
		}
		if len(got1) != 3 || p1.ItemsPopped != 3 || p1.ColdEmpty {
			t.Fatalf("%s PopFIFO 1: len=%d popped=%d coldEmpty=%v, want 3/3/false", tc.name, len(got1), p1.ItemsPopped, p1.ColdEmpty)
		}
		p2, err := s.PopFIFO(ctx, 1, tc.ptr, tc.lane, 100, 35<<10, nil, &got2)
		if err != nil {
			t.Fatalf("%s PopFIFO 2: %v", tc.name, err)
		}
		if len(got2) != 3 || p2.ItemsPopped != 3 || !p2.ColdEmpty {
			t.Fatalf("%s PopFIFO 2: len=%d popped=%d coldEmpty=%v, want 3/3/true", tc.name, len(got2), p2.ItemsPopped, p2.ColdEmpty)
		}
		for i := 0; i < 3; i++ {
			assertItemsEqual(t, got1[i], items[i])
			assertItemsEqual(t, got2[i], items[i+3])
		}
	}
}

// TestOracleBug1_WheelDeferredReinsertSameSharedBlockSurvivesCrash reproduces
// the exact P0 crash-recovery data loss caught by the Real-Cold Differential
// Oracle: an L0 wheel item deferred to the same bucketTimeSec is retired from
// slot S_old, reinserted and flushed to slot S_new > S_old of the SAME 0x11
// block, checkpointed with RetiredSlots=[(B,E,S_old)], then crashed and
// recovered. All three defenses (RetiredSlots before dedup, higher-slotIdx
// tie-break in dedup, and monotonic wheelSeqWatermarks across bucket prune)
// ensure the item is never lost.
func TestOracleBug1_WheelDeferredReinsertSameSharedBlockSurvivesCrash(t *testing.T) {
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
	anchor := makeTestItem(1, 900, now, now, 1, 256)
	if _, err := s.AppendFIFO(1, 900, LaneNormal, false, []ColdItem{anchor}); err != nil {
		t.Fatalf("AppendFIFO anchor: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo anchor: %v", err)
	}

	// Put an L0 wheel item at now+500ms (same 1s bucket as now+200ms, but AtMS > now+200ms).
	wItem := makeTestItem(2, 901, now+500, now, 2, 256)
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
		t.Fatalf("Oracle Bug #1 regression: wheel item lost across crash recovery! promoted=%d len=%d", p2, len(due))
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
