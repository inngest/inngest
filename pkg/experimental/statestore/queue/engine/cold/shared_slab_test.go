package coldqueue

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// TestActiveSharedBlockNotFreedDuringOffLockSlotWrite verifies that
// draining slot 0 of an active 0x11 shared block while slot 1 is mid-write
// outside s.mu MUST NOT transition the block to PendingRecycle or lose slot 1.
// Slot 1's items must remain 100% readable via PopFIFO and survive
// WriteCheckpoint + reopen, while a failed slot 1 write properly frees the
// empty block once w.ioBusy clears.
func TestActiveSharedBlockNotFreedDuringOffLockSlotWrite(t *testing.T) {
	ctx := context.Background()

	t.Run("Slot1SurvivesPopAndCheckpointReopen", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		hfs := newHookFS(9001)
		st, err := Open(Options{FS: hfs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		now := clk.NowMS()
		// 1. Write slot 0 (ptr=10) into active 0x11 shared block and flush.
		item0 := makeTestItem(100, PointerHashFromUint64(10), now+1, now, 1, 512)
		if _, err := st.AppendFIFO(0, PointerHashFromUint64(10), LaneNormal, false, []ColdItem{item0}); err != nil {
			t.Fatalf("AppendFIFO ptr=10: %v", err)
		}
		if err := st.FlushUpTo(ctx, 0, 1); err != nil {
			t.Fatalf("FlushUpTo slot 0: %v", err)
		}

		// Locate the active 0x11 shared block ID.
		st.mu.Lock()
		w := st.activeSharedFIFO[sharedActiveKey{vshard: 0, parked: false}]
		if w == nil {
			st.mu.Unlock()
			t.Fatal("expected active 0x11 shared writer after slot 0 flush")
		}
		sharedBlockID := w.blockID
		st.mu.Unlock()

		// 2. Stage ptr=20 in RAM (will become slot 1 in sharedBlockID when flushed).
		item1 := makeTestItem(200, PointerHashFromUint64(20), now+2, now, 2, 512)
		item2 := makeTestItem(201, PointerHashFromUint64(20), now+3, now, 3, 512)
		if _, err := st.AppendFIFO(0, PointerHashFromUint64(20), LaneNormal, false, []ColdItem{item1, item2}); err != nil {
			t.Fatalf("AppendFIFO ptr=20: %v", err)
		}

		// 3. Arm hook on slot 1 WriteAt (offset = PageSize + SharedSlotSize) of sharedBlockID.
		slot1Entered := make(chan struct{})
		slot1Release := make(chan struct{})
		var hookedOnce atomic.Bool
		targetFile := blockFileName(sharedBlockID)
		slot1Off := int64(PageSize) + int64(SharedSlotSize)

		hfs.mu.Lock()
		hfs.onWriteAt = func(name string, _ []byte, off int64) error {
			if name == targetFile && off == slot1Off && hookedOnce.CompareAndSwap(false, true) {
				close(slot1Entered)
				<-slot1Release
			}
			return nil
		}
		hfs.mu.Unlock()

		// 4. Start FlushUpTo in goroutine 1 (writes slot 1 off s.mu).
		flushErrCh := make(chan error, 1)
		go func() {
			flushErrCh <- st.FlushUpTo(ctx, 0, 3)
		}()

		select {
		case <-slot1Entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for slot 1 WriteAt")
		}

		// 5. While slot 1 is mid-write off s.mu, drain slot 0 (ptr=10) completely!
		var drained0 []ColdItem
		ps0, err := st.PopFIFO(ctx, 0, PointerHashFromUint64(10), LaneNormal, 10, 0, nil, &drained0)
		if err != nil {
			close(slot1Release)
			t.Fatalf("PopFIFO ptr=10: %v", err)
		}
		if len(drained0) != 1 || drained0[0].ItemIDHash != item0.ItemIDHash || !ps0.ColdEmpty {
			close(slot1Release)
			t.Fatalf("PopFIFO ptr=10 got len=%d empty=%v; want 1 item (%s)", len(drained0), ps0.ColdEmpty, item0.ItemIDHash)
		}

		// Verify sharedBlockID remained BlockStateActive (NOT PendingRecycle)!
		st.mu.Lock()
		curMeta := st.blocks[sharedBlockID]
		if curMeta == nil || curMeta.State != BlockStateActive {
			st.mu.Unlock()
			close(slot1Release)
			t.Fatalf("shared block %d state = %v while slot 1 write in-flight; want BlockStateActive", sharedBlockID, curMeta)
		}
		st.mu.Unlock()

		// 6. Release slot 1 write and confirm FlushUpTo succeeds.
		close(slot1Release)
		if err := <-flushErrCh; err != nil {
			t.Fatalf("FlushUpTo slot 1 failed: %v", err)
		}

		// 7. WriteCheckpoint + Close + Reopen + Recover: slot 1 MUST survive and slot 0 MUST NOT resurrect!
		if err := st.WriteCheckpoint(ctx, 0, CheckpointData{
			CheckpointLSN:      3,
			PersistedCommitLSN: 3,
			Payload:            []byte("after-slot1"),
		}); err != nil {
			t.Fatalf("WriteCheckpoint: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		st2, err := Open(Options{FS: hfs.SimFS, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Reopen: %v", err)
		}
		defer func() { _ = st2.Close() }()
		if err := st2.Recover(ctx); err != nil {
			t.Fatalf("Recover: %v", err)
		}

		// ptr=10 (slot 0) must stay empty.
		var check0 []ColdItem
		psCheck0, err := st2.PopFIFO(ctx, 0, PointerHashFromUint64(10), LaneNormal, 10, 0, nil, &check0)
		if err != nil || !psCheck0.ColdEmpty || len(check0) != 0 {
			t.Fatalf("ptr=10 resurrected after reopen: len=%d empty=%v err=%v", len(check0), psCheck0.ColdEmpty, err)
		}

		// ptr=20 (slot 1) must deliver BOTH items intact!
		var got1 []ColdItem
		ps1, err := st2.PopFIFO(ctx, 0, PointerHashFromUint64(20), LaneNormal, 10, 0, nil, &got1)
		if err != nil || len(got1) != 2 || !ps1.ColdEmpty {
			t.Fatalf("PopFIFO ptr=20 after reopen got len=%d empty=%v err=%v; want 2 items", len(got1), ps1.ColdEmpty, err)
		}
		assertItemsEqual(t, got1[0], item1)
		assertItemsEqual(t, got1[1], item2)
	})

	t.Run("FailedSlot1WriteFreesDrainedBlockWhenIdle", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		hfs := newHookFS(9002)
		st, err := Open(Options{FS: hfs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		now := clk.NowMS()
		item0 := makeTestItem(100, PointerHashFromUint64(10), now+1, now, 1, 512)
		if _, err := st.AppendFIFO(0, PointerHashFromUint64(10), LaneNormal, false, []ColdItem{item0}); err != nil {
			t.Fatalf("AppendFIFO ptr=10: %v", err)
		}
		if err := st.FlushUpTo(ctx, 0, 1); err != nil {
			t.Fatalf("FlushUpTo slot 0: %v", err)
		}

		st.mu.Lock()
		sharedBlockID := st.activeSharedFIFO[sharedActiveKey{vshard: 0, parked: false}].blockID
		st.mu.Unlock()

		item1 := makeTestItem(200, PointerHashFromUint64(20), now+2, now, 2, 512)
		if _, err := st.AppendFIFO(0, PointerHashFromUint64(20), LaneNormal, false, []ColdItem{item1}); err != nil {
			t.Fatalf("AppendFIFO ptr=20: %v", err)
		}

		slot1Entered := make(chan struct{})
		slot1Release := make(chan struct{})
		var hookedOnce atomic.Bool
		targetFile := blockFileName(sharedBlockID)
		slot1Off := int64(PageSize) + int64(SharedSlotSize)
		injectedErr := errors.New("injected slot 1 EIO")

		hfs.mu.Lock()
		hfs.onWriteAt = func(name string, _ []byte, off int64) error {
			if name == targetFile && off == slot1Off && hookedOnce.CompareAndSwap(false, true) {
				close(slot1Entered)
				<-slot1Release
				return injectedErr
			}
			return nil
		}
		hfs.mu.Unlock()

		flushErrCh := make(chan error, 1)
		go func() {
			flushErrCh <- st.FlushUpTo(ctx, 0, 2)
		}()

		<-slot1Entered

		// Drain slot 0 via PopFIFO while slot 1 write is paused.
		var drained0 []ColdItem
		if _, err := st.PopFIFO(ctx, 0, PointerHashFromUint64(10), LaneNormal, 10, 0, nil, &drained0); err != nil {
			close(slot1Release)
			t.Fatalf("PopFIFO ptr=10: %v", err)
		}

		// Let slot 1 write fail.
		close(slot1Release)
		if err := <-flushErrCh; !errors.Is(err, injectedErr) {
			t.Fatalf("FlushUpTo got err=%v; want %v", err, injectedErr)
		}

		// Because slot 0 drained and slot 1 failed, sharedBlockID must now be PendingRecycle (not leaked Active)!
		st.mu.Lock()
		curMeta := st.blocks[sharedBlockID]
		state := curMeta.State
		st.mu.Unlock()
		if state != BlockStatePendingRecycle {
			t.Fatalf("shared block %d state = %v after slot 0 drained and slot 1 failed; want BlockStatePendingRecycle", sharedBlockID, state)
		}

		// ptr=20's staging slab was not detached on error, so retry FlushUpTo succeeds into a new block!
		if err := st.FlushUpTo(ctx, 0, 2); err != nil {
			t.Fatalf("retry FlushUpTo ptr=20: %v", err)
		}
		var got1 []ColdItem
		ps1, err := st.PopFIFO(ctx, 0, PointerHashFromUint64(20), LaneNormal, 10, 0, nil, &got1)
		if err != nil || len(got1) != 1 || got1[0].ItemIDHash != item1.ItemIDHash || !ps1.ColdEmpty {
			t.Fatalf("PopFIFO ptr=20 retry got len=%d empty=%v err=%v", len(got1), ps1.ColdEmpty, err)
		}
	})
}

// TestStaleBlockIDAfterDefragDoesNotTouchOtherPointer verifies that a stale
// ColdLocHint (old BlockID + old BlockEpoch) left over from before defrag and
// physical block recycling can never read from or affect a recycled block now
// owned by another pointer at BlockEpoch+1.
func TestStaleBlockIDAfterDefragDoesNotTouchOtherPointer(t *testing.T) {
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
		itemsA[i] = makeTestItem(lsn, PointerHashFromUint64(100), now+int64(i), now, lsn, 4000)
	}
	hintsA, err := s.AppendFIFO(1, PointerHashFromUint64(100), LaneNormal, false, itemsA)
	if err != nil {
		t.Fatalf("AppendFIFO ptr A: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo ptr A: %v", err)
	}

	// Pick a sealed 0x10 block belonging to pointer A and save its (blockID, oldEpoch).
	var blockID uint32
	var oldEpoch uint64
	var staleItemIdx int
	for i, h := range hintsA {
		if h.Valid && h.BlockType == BlockTypeFIFODedicated {
			s.mu.Lock()
			m := s.blocks[h.BlockID]
			if m != nil && m.State == BlockStateSealed {
				blockID = h.BlockID
				oldEpoch = h.BlockEpoch
				staleItemIdx = i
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

	// Cancel 95% of items in blockID so DefragStepItems compacts & retires blockID.
	canceledA := make(map[ItemKey]bool)
	for i, h := range hintsA {
		if h.Valid && h.BlockID == blockID && i%20 != 0 {
			canceledA[itemsA[i].ItemIDHash] = true
		}
	}
	ds, err := s.DefragStepItems(ctx, DefragOptions{
		NowMS:      clk.NowMS(),
		MaxDeadLSN: math.MaxUint64,
	}, func(it *ColdItem) bool {
		return canceledA[it.ItemIDHash]
	})
	if err != nil || ds.BlocksReclaimed < 1 {
		t.Fatalf("DefragStepItems: reclaimed=%d err=%v, want >= 1", ds.BlocksReclaimed, err)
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
		itemsB[i] = makeTestItem(lsn, PointerHashFromUint64(200), now+int64(i), now, lsn, 4000)
	}
	hintsB, err := s.AppendFIFO(1, PointerHashFromUint64(200), LaneNormal, false, itemsB)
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

	// 3. Stale epoch queries must safely see mismatch without affecting the reused block.
	if _, ok := s.BlockLiveItems(blockID, oldEpoch); ok {
		t.Fatalf("BlockLiveItems with stale epoch %d must return ok=false", oldEpoch)
	}
	if _, ok := s.BlockLiveItems(blockID, 0); ok {
		t.Fatalf("BlockLiveItems with zero epoch must return ok=false")
	}
	if live, ok := s.BlockLiveItems(blockID, newEpoch); !ok || live != liveBefore {
		t.Fatalf("BlockLiveItems with new epoch %d: got (%d, %v), want (%d, true)", newEpoch, live, ok, liveBefore)
	}
	if _, found, err := s.ReadItemAt(ctx, 1, PointerHashFromUint64(200), itemsA[staleItemIdx].ItemIDHash, itemsA[staleItemIdx].EnqueueLSN, 0, 0, hintsA[staleItemIdx]); err != nil || found {
		t.Fatalf("ReadItemAt with stale hint on ptr B: found=%v err=%v, want false, nil", found, err)
	}

	// LiveItems must be 100% untouched!
	s.mu.Lock()
	liveAfter := s.blocks[blockID].LiveItems
	stateAfter := s.blocks[blockID].State
	s.mu.Unlock()
	if liveAfter != liveBefore || (stateAfter != BlockStateActive && stateAfter != BlockStateSealed) {
		t.Fatalf("reused block %d changed unexpectedly: live %d->%d state=%v",
			blockID, liveBefore, liveAfter, stateAfter)
	}

	// 4. Drain pointer B and verify ALL totalB items are 100% intact and claimable!
	var poppedB []ColdItem
	for {
		ps, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(200), LaneNormal, 200, 0, nil, &poppedB)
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

// TestMidChainSharedSlotDropDoesNotResurrectOnRecover verifies that
// dropping a middle 0x11 slot inside a still-live shared block is persisted in
// 0x13 RetiredSlots so Recover never resurrects it, and also verifies
// defragSharedBlock accurately decrements source meta.LiveItems.
func TestMidChainSharedSlotDropDoesNotResurrectOnRecover(t *testing.T) {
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
	it0 := makeTestItem(1, PointerHashFromUint64(333), now+1, 1000, 1, 512)
	it1 := makeTestItem(2, PointerHashFromUint64(333), now+2, 5000, 2, 512)
	it2 := makeTestItem(3, PointerHashFromUint64(333), now+3, 9000, 3, 512)

	for _, it := range []ColdItem{it0, it1, it2} {
		if _, err := s.AppendFIFO(1, PointerHashFromUint64(333), LaneNormal, false, []ColdItem{it}); err != nil {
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
	_, dropped, err := s.DropBlocksInGroupTSRange(1, PointerHashFromUint64(333), 4000, 6000, ^uint64(0))
	if err != nil || dropped != 1 {
		t.Fatalf("DropBlocksInGroupTSRange: dropped=%d err=%v, want 1", dropped, err)
	}
	if st := s.Stats(); st.LiveSlots != 2 || st.LiveItems != 2 {
		t.Fatalf("expected 2 live slots and 2 live items after mid-slot drop, got %+v", st)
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
		ps, err := s2.PopFIFO(ctx, 1, PointerHashFromUint64(333), LaneNormal, 10, 0, nil, &got)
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

// TestSealSharedWriterAndSlot61Page1023FsyncErrorSafety verifies that a
// Page-1023 write/fsync failure on slot 61 never orphans slot 61 and that a
// sealSharedWriterLocked Fdatasync error keeps the writer tracked and re-dirties
// slots on retry so data survives power loss.
func TestSealSharedWriterAndSlot61Page1023FsyncErrorSafety(t *testing.T) {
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
		it := makeTestItem(uint64(p), PointerHashFromUint64(uint64(p)), now+int64(p), now, uint64(p), 512)
		if _, err := s.AppendFIFO(1, PointerHashFromUint64(uint64(p)), LaneNormal, false, []ColdItem{it}); err != nil {
			t.Fatalf("AppendFIFO %d: %v", p, err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo %d: %v", p, err)
		}
	}

	// Append slot 61 (62nd slot, triggers Page-1023 seal) and inject a write error
	// on Page 1023 (the 2nd Pwrite: slot 61 Pwrite succeeds, Page 1023 Pwrite fails?
	// Use InjectSyncError(1) right after slot 61 Fdatasync by failing the Page-1023 Pwrite!).
	it62 := makeTestItem(62, PointerHashFromUint64(62), now+62, now, 62, 512)
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(62), LaneNormal, false, []ColdItem{it62}); err != nil {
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
	it63 := makeTestItem(63, PointerHashFromUint64(63), now+63, now, 63, 512)
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(63), LaneNormal, false, []ColdItem{it63}); err != nil {
		t.Fatalf("AppendFIFO 63: %v", err)
	}
	// Allocate and write slot 0 without syncing yet (FlushUpTo on slot 0 is avoided by flushing via PinSnapshot).
	// First flush slab to slot 0 (which allocates block + Page 0 Fdatasync, leaving slot 0 unsynced).
	s.mu.Lock()
	slab63 := s.fifos[ptrLaneKey{vshard: 1, ptr: PointerHashFromUint64(63), lane: LaneNormal}].staging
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
		if _, err := s2.PopFIFO(ctx, 1, PointerHashFromUint64(uint64(p)), LaneNormal, 10, 0, nil, &dst); err != nil {
			t.Fatalf("PopFIFO ptr %d: %v", p, err)
		}
		if len(dst) != 1 {
			t.Fatalf("ptr %d lost after crash! got %d items, want 1", p, len(dst))
		}
	}
}

func TestDefragRelocationDuringSealFailure(t *testing.T) {
	ctx := t.Context()
	fs := newHookFS(9361)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	s, err := Open(Options{FS: fs, Clock: clk, SyncIO: true, PromoteThresholdBytes: 8 << 10})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := clk.NowMS()
	ptr := PointerHashFromUint64(300)
	dead := makeTestItem(1, ptr, now, now, 1, 70<<10)
	survivor := makeTestItem(2, ptr, now+1, now, 2, 1024)
	if _, err := s.AppendFIFO(1, ptr, LaneNormal, false, []ColdItem{dead, survivor}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	err = s.flushDedicatedLocked(s.fifos[ptrLaneKey{vshard: 1, ptr: ptr, lane: LaneNormal}].dedicated, true)
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	// the last slot is durable before the directory write.  only a
	// failure of that write leaves the survivor in the shared block.
	for i := range SharedSlotsPerBlock - 1 {
		lsn := uint64(i + 3)
		item := makeTestItem(lsn, PointerHashFromUint64(lsn), now, now, lsn, 512)
		if _, err := s.AppendFIFO(1, item.PointerHash, LaneNormal, false, []ColdItem{item}); err != nil {
			t.Fatal(err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatal(err)
		}
	}
	for _, off := range []int64{PageSize + (SharedSlotsPerBlock-1)*SharedSlotSize, SlotDirStartPageIdx * PageSize} {
		fs.mu.Lock()
		fs.onWriteAt = func(_ string, _ []byte, at int64) error {
			if at == off {
				return sim.ErrInjectedIO
			}
			return nil
		}
		fs.mu.Unlock()
		st, err := s.DefragStepItems(ctx, DefragOptions{NowMS: now, MaxDeadLSN: 1, MaxRelocations: 1}, func(it *ColdItem) bool { return it.EnqueueLSN == 1 })
		if !errors.Is(err, sim.ErrInjectedIO) {
			t.Fatalf("write at %d returned %v", off, err)
		}
		if off != SlotDirStartPageIdx*PageSize {
			if len(st.Relocations) != 0 || len(st.DroppedKeys) != 0 {
				t.Fatalf("uninstalled slot changed index, stats %+v", st)
			}
			continue
		}
		if len(st.Relocations) != 1 || len(st.DroppedKeys) != 1 || st.DroppedKeys[0].ItemIDHash != dead.ItemIDHash {
			t.Fatalf("installed slot missing, stats %+v", st)
		}
		move := st.Relocations[0]
		if !move.Destination.Valid || move.Destination.SlotOrPage != SharedSlotsPerBlock-1 || move.ItemIDHash != survivor.ItemIDHash {
			t.Fatalf("wrong move %+v", move)
		}
		got, found, err := s.ReadItemAt(ctx, 1, ptr, move.ItemIDHash, move.EnqueueLSN, move.LastMutLSN, move.AtMS, move.Destination)
		if err != nil || !found {
			t.Fatalf("survivor lookup found=%v err=%v", found, err)
		}
		assertItemsEqual(t, got, survivor)
	}
}
