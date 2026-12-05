package coldqueue

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
)

// hookFS wraps *sim.SimFS with per-operation/per-file deterministic hooks for
// concurrency, ordering, and fault-injection regression tests.
type hookFS struct {
	*sim.SimFS

	mu          sync.Mutex
	onWriteAt   func(name string, p []byte, off int64) error
	onReadAt    func(name string, p []byte, off int64) error
	onFdatasync func(name string) error
	onSyncDir   func() error
	onSize      func(name string) error
}

func newHookFS(seed uint64) *hookFS {
	sfs := sim.NewSimFS(sim.NewRand(seed))
	sfs.SetRequireAlignedIO(PageSize)
	return &hookFS{SimFS: sfs}
}

func (h *hookFS) Open(name string) (sys.File, error) {
	f, err := h.SimFS.Open(name)
	if err != nil {
		return nil, err
	}
	return &hookFile{File: f, parent: h, name: name}, nil
}

func (h *hookFS) SyncDir() error {
	h.mu.Lock()
	fn := h.onSyncDir
	h.mu.Unlock()
	if fn != nil {
		if err := fn(); err != nil {
			return err
		}
	}
	return h.SimFS.SyncDir()
}

type hookFile struct {
	sys.File
	parent *hookFS
	name   string
}

func (f *hookFile) Pwrite(p []byte, off int64) (int, error) {
	f.parent.mu.Lock()
	fn := f.parent.onWriteAt
	f.parent.mu.Unlock()
	if fn != nil {
		if err := fn(f.name, p, off); err != nil {
			return 0, err
		}
	}
	return f.File.Pwrite(p, off)
}

func (f *hookFile) Pread(p []byte, off int64) (int, error) {
	f.parent.mu.Lock()
	fn := f.parent.onReadAt
	f.parent.mu.Unlock()
	if fn != nil {
		if err := fn(f.name, p, off); err != nil {
			return 0, err
		}
	}
	return f.File.Pread(p, off)
}

func (f *hookFile) Fdatasync() error {
	f.parent.mu.Lock()
	fn := f.parent.onFdatasync
	f.parent.mu.Unlock()
	if fn != nil {
		if err := fn(f.name); err != nil {
			return err
		}
	}
	return f.File.Fdatasync()
}

func (f *hookFile) Size() (int64, error) {
	f.parent.mu.Lock()
	fn := f.parent.onSize
	f.parent.mu.Unlock()
	if fn != nil {
		if err := fn(f.name); err != nil {
			return 0, err
		}
	}
	return f.File.Size()
}

// TestP0_ActiveSharedBlockNotFreedDuringOffLockSlotWrite verifies P0 #1:
// draining slot 0 of an active 0x11 shared block while slot 1 is mid-write
// outside s.mu MUST NOT transition the block to PendingRecycle or lose slot 1.
// Slot 1's items must remain 100% readable via PopFIFO and survive
// WriteCheckpoint + reopen, while a failed slot 1 write properly frees the
// empty block once w.ioBusy clears.
func TestP0_ActiveSharedBlockNotFreedDuringOffLockSlotWrite(t *testing.T) {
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
		item0 := makeTestItem(100, 10, now+1, now, 1, 512)
		if _, err := st.AppendFIFO(0, 10, LaneNormal, false, []ColdItem{item0}); err != nil {
			t.Fatalf("AppendFIFO ptr=10: %v", err)
		}
		if err := st.FlushUpTo(ctx, 0, 1); err != nil {
			t.Fatalf("FlushUpTo slot 0: %v", err)
		}

		// Locate the active 0x11 shared block ID.
		st.mu.Lock()
		w := st.activeShared[sharedActiveKey{vshard: 0, parked: false}]
		if w == nil {
			st.mu.Unlock()
			t.Fatal("expected active 0x11 shared writer after slot 0 flush")
		}
		sharedBlockID := w.blockID
		st.mu.Unlock()

		// 2. Stage ptr=20 in RAM (will become slot 1 in sharedBlockID when flushed).
		item1 := makeTestItem(200, 20, now+2, now, 2, 512)
		item2 := makeTestItem(201, 20, now+3, now, 3, 512)
		if _, err := st.AppendFIFO(0, 20, LaneNormal, false, []ColdItem{item1, item2}); err != nil {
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
		ps0, err := st.PopFIFO(ctx, 0, 10, LaneNormal, 10, 0, nil, &drained0)
		if err != nil {
			close(slot1Release)
			t.Fatalf("PopFIFO ptr=10: %v", err)
		}
		if len(drained0) != 1 || drained0[0].ItemIDHash != item0.ItemIDHash || !ps0.ColdEmpty {
			close(slot1Release)
			t.Fatalf("PopFIFO ptr=10 got len=%d empty=%v; want 1 item (%d)", len(drained0), ps0.ColdEmpty, item0.ItemIDHash)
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
		psCheck0, err := st2.PopFIFO(ctx, 0, 10, LaneNormal, 10, 0, nil, &check0)
		if err != nil || !psCheck0.ColdEmpty || len(check0) != 0 {
			t.Fatalf("ptr=10 resurrected after reopen: len=%d empty=%v err=%v", len(check0), psCheck0.ColdEmpty, err)
		}

		// ptr=20 (slot 1) must deliver BOTH items intact!
		var got1 []ColdItem
		ps1, err := st2.PopFIFO(ctx, 0, 20, LaneNormal, 10, 0, nil, &got1)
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
		item0 := makeTestItem(100, 10, now+1, now, 1, 512)
		if _, err := st.AppendFIFO(0, 10, LaneNormal, false, []ColdItem{item0}); err != nil {
			t.Fatalf("AppendFIFO ptr=10: %v", err)
		}
		if err := st.FlushUpTo(ctx, 0, 1); err != nil {
			t.Fatalf("FlushUpTo slot 0: %v", err)
		}

		st.mu.Lock()
		sharedBlockID := st.activeShared[sharedActiveKey{vshard: 0, parked: false}].blockID
		st.mu.Unlock()

		item1 := makeTestItem(200, 20, now+2, now, 2, 512)
		if _, err := st.AppendFIFO(0, 20, LaneNormal, false, []ColdItem{item1}); err != nil {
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
		if _, err := st.PopFIFO(ctx, 0, 10, LaneNormal, 10, 0, nil, &drained0); err != nil {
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
		ps1, err := st.PopFIFO(ctx, 0, 20, LaneNormal, 10, 0, nil, &got1)
		if err != nil || len(got1) != 1 || got1[0].ItemIDHash != item1.ItemIDHash || !ps1.ColdEmpty {
			t.Fatalf("PopFIFO ptr=20 retry got len=%d empty=%v err=%v", len(got1), ps1.ColdEmpty, err)
		}
	})
}

// TestP0_EvictDedicatedDoesNotDeadlockOnNonSealingFlush verifies P0 #2:
// With MaxDedicatedBuffers = 1, when goroutine 1 runs FlushUpTo (seal=false)
// with a slow Fdatasync and goroutine 2 calls AppendFIFO for a second >64 KiB
// pointer (entering evictOneDedicatedLocked -> s.dedicatedWait), completing the
// non-sealing flush MUST wake s.dedicatedWait so goroutine 2 evicts and succeeds
// without deadlocking.
func TestP0_EvictDedicatedDoesNotDeadlockOnNonSealingFlush(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	hfs := newHookFS(9003)

	st, err := Open(Options{
		FS:                  hfs,
		Clock:               clk,
		SyncIO:              true,
		MaxDedicatedBuffers: 1,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := clk.NowMS()
	item1 := makeTestItem(1, 10, now+1, now, 1, 70<<10)
	if _, err := st.AppendFIFO(0, 10, LaneNormal, false, []ColdItem{item1}); err != nil {
		t.Fatalf("AppendFIFO ptr=10: %v", err)
	}

	st.mu.Lock()
	db1 := st.fifos[ptrLaneKey{vshard: 0, ptr: 10, lane: LaneNormal}].dedicated
	if db1 == nil {
		st.mu.Unlock()
		t.Fatal("expected dedicated buffer for ptr=10")
	}
	blk1File := blockFileName(db1.blockID)
	st.mu.Unlock()

	// Pause FlushUpTo's non-sealing Fdatasync on ptr=10's dedicated block.
	syncEntered := make(chan struct{})
	syncRelease := make(chan struct{})
	var hookedOnce atomic.Bool
	hfs.mu.Lock()
	hfs.onFdatasync = func(name string) error {
		if name == blk1File && hookedOnce.CompareAndSwap(false, true) {
			close(syncEntered)
			<-syncRelease
		}
		return nil
	}
	hfs.mu.Unlock()

	flushDone := make(chan error, 1)
	go func() {
		flushDone <- st.FlushUpTo(ctx, 0, 1)
	}()

	select {
	case <-syncEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for FlushUpTo Fdatasync")
	}

	// Goroutine 2 appends >64 KiB item to ptr=20, forcing evictOneDedicatedLocked -> s.dedicatedWait.
	item2 := makeTestItem(2, 20, now+2, now, 2, 70<<10)
	appendDone := make(chan error, 1)
	go func() {
		_, err := st.AppendFIFO(0, 20, LaneNormal, false, []ColdItem{item2})
		appendDone <- err
	}()

	// Deterministically wait until Goroutine 2 is parked on s.dedicatedWait.
	deadline := time.Now().Add(2 * time.Second)
	for {
		st.mu.Lock()
		waiting := st.dedicatedWait != nil
		st.mu.Unlock()
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			close(syncRelease)
			t.Fatal("timed out waiting for AppendFIFO to park on s.dedicatedWait")
		}
		time.Sleep(1 * time.Millisecond)
	}

	// Release Goroutine 1's non-sealing Fdatasync; BOTH goroutines must finish well within 1s!
	close(syncRelease)

	select {
	case err := <-flushDone:
		if err != nil {
			t.Fatalf("FlushUpTo failed: %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("FlushUpTo deadlocked")
	}

	select {
	case err := <-appendDone:
		if err != nil {
			t.Fatalf("AppendFIFO ptr=20 failed: %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("DEADLOCK: evictOneDedicatedLocked hung on s.dedicatedWait after non-sealing flush")
	}

	// Verify both items are intact.
	var out1, out2 []ColdItem
	if _, err := st.PopFIFO(ctx, 0, 10, LaneNormal, 10, 0, nil, &out1); err != nil || len(out1) != 1 || out1[0].ItemIDHash != item1.ItemIDHash {
		t.Fatalf("PopFIFO ptr=10 got len=%d err=%v", len(out1), err)
	}
	if _, err := st.PopFIFO(ctx, 0, 20, LaneNormal, 10, 0, nil, &out2); err != nil || len(out2) != 1 || out2[0].ItemIDHash != item2.ItemIDHash {
		t.Fatalf("PopFIFO ptr=20 got len=%d err=%v", len(out2), err)
	}
}

// TestP0_PopFIFORetriesOnConcurrentLanePrioritySort verifies P0 #3 (layoutGen):
// When PopFIFO unlocks s.mu to decode / run isCanceled on a LanePriority
// dedicated RAM segment, and a concurrent AppendFIFO + FlushUpTo (or PopFIFO)
// inserts an earlier AtMS item and triggers sortDedicatedUnflushedLocked
// (bumping layoutGen), PopFIFO MUST retry instead of committing stale items or
// skipping the earlier item.
func TestP0_PopFIFORetriesOnConcurrentLanePrioritySort(t *testing.T) {
	ctx := context.Background()

	runCase := func(t *testing.T, triggerViaFlush bool) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		hfs := newHookFS(9004)
		st, err := Open(Options{
			FS:                    hfs,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 1,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		const ptr PointerHash = 55
		now := clk.NowMS()

		// Promote ptr to dedicated RAM by seeding 1 item then popping it, then appending 3 items.
		if _, err := st.AppendFIFO(0, ptr, LanePriority, false, []ColdItem{
			makeTestItem(1, ptr, now-1000, now, 1, 256),
		}); err != nil {
			t.Fatalf("AppendFIFO seed: %v", err)
		}
		initial := []ColdItem{
			makeTestItem(10, ptr, now+1000, now, 10, 512),
			makeTestItem(20, ptr, now+2000, now, 20, 512),
			makeTestItem(30, ptr, now+3000, now, 30, 512),
		}
		if _, err := st.AppendFIFO(0, ptr, LanePriority, false, initial); err != nil {
			t.Fatalf("AppendFIFO initial: %v", err)
		}
		var seedOut []ColdItem
		if _, err := st.PopFIFO(ctx, 0, ptr, LanePriority, 1, 0, nil, &seedOut); err != nil || len(seedOut) != 1 {
			t.Fatalf("PopFIFO seed: len=%d err=%v", len(seedOut), err)
		}

		urgent := makeTestItem(5, ptr, now+500, now, 40, 512)
		var injected atomic.Bool
		var concurrentPopped []ColdItem

		isCanceled := func(_ [16]byte, _ uint64, _ uint64) bool {
			if injected.CompareAndSwap(false, true) {
				// Concurrently append an earlier-AtMS item while PopFIFO is off s.mu!
				if _, err := st.AppendFIFO(0, ptr, LanePriority, false, []ColdItem{urgent}); err != nil {
					t.Errorf("concurrent AppendFIFO urgent: %v", err)
					return false
				}
				if triggerViaFlush {
					// FlushUpTo calls sortDedicatedUnflushedLocked (layoutGen++) and seals the block!
					if err := st.FlushUpTo(ctx, 0, 40); err != nil {
						t.Errorf("concurrent FlushUpTo: %v", err)
					}
				} else {
					// Another PopFIFO triggers sortDedicatedUnflushedLocked (layoutGen++) AND pops 1 item!
					if _, err := st.PopFIFO(ctx, 0, ptr, LanePriority, 1, 0, nil, &concurrentPopped); err != nil {
						t.Errorf("concurrent PopFIFO: %v", err)
					}
				}
			}
			return false
		}

		var firstOut []ColdItem
		if _, err := st.PopFIFO(ctx, 0, ptr, LanePriority, 1, 0, asItemCheck(isCanceled), &firstOut); err != nil {
			t.Fatalf("PopFIFO #1: %v", err)
		}
		if len(firstOut) != 1 {
			t.Fatalf("PopFIFO #1 got %d items; want 1", len(firstOut))
		}
		if triggerViaFlush && firstOut[0].ItemIDHash != urgent.ItemIDHash {
			t.Fatalf("PopFIFO #1 committed stale item id=%d; want urgent id=%d after concurrent sort", firstOut[0].ItemIDHash, urgent.ItemIDHash)
		}

		// Drain all remaining items and verify exact set {5, 10, 20, 30} with zero loss and zero duplicates.
		all := append([]ColdItem(nil), concurrentPopped...)
		all = append(all, firstOut...)
		for {
			ps, err := st.PopFIFO(ctx, 0, ptr, LanePriority, 10, 0, nil, &all)
			if err != nil {
				t.Fatalf("PopFIFO drain: %v", err)
			}
			if ps.ColdEmpty {
				break
			}
		}

		wantIDs := []uint64{urgent.ItemIDHash, initial[0].ItemIDHash, initial[1].ItemIDHash, initial[2].ItemIDHash}
		if len(all) != len(wantIDs) {
			t.Fatalf("total popped = %d (%v); want %d items %v", len(all), itemIDs(all), len(wantIDs), wantIDs)
		}
		seen := make(map[uint64]int, len(all))
		for i, it := range all {
			seen[it.ItemIDHash]++
			if i > 0 && comparePriorityItems(it, all[i-1]) {
				t.Fatalf("out-of-order delivery at %d: %v", i, itemIDs(all))
			}
		}
		for _, id := range wantIDs {
			if seen[id] != 1 {
				t.Fatalf("item %d delivered %d times; want exactly 1 (got %v)", id, seen[id], itemIDs(all))
			}
		}
	}

	t.Run("ConcurrentFlushSort", func(t *testing.T) { runCase(t, true) })
	t.Run("ConcurrentPopSort", func(t *testing.T) { runCase(t, false) })
}

func itemIDs(items []ColdItem) []uint64 {
	out := make([]uint64, len(items))
	for i, it := range items {
		out[i] = it.ItemIDHash
	}
	return out
}

// TestP0_ConcurrentPopFIFONoDoubleDeliverOrPrematureRetire verifies P0 #3
// (consumedIdx): 2 concurrent PopFIFO callers on the same pointer/lane
// deterministically reading the same consumedIdx off s.mu MUST produce an exact
// disjoint partition of all items with zero loss, zero duplicates, and zero
// premature segment retirement.
func TestP0_ConcurrentPopFIFONoDoubleDeliverOrPrematureRetire(t *testing.T) {
	ctx := context.Background()

	runMode := func(t *testing.T, mode string) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		hfs := newHookFS(9005)
		st, err := Open(Options{
			FS:                    hfs,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 1 << 20,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		const ptr PointerHash = 77
		const total = 20
		now := clk.NowMS()
		items := make([]ColdItem, total)
		for i := 0; i < total; i++ {
			payloadSize := 256
			if mode != "disk_shared" && i == 0 {
				payloadSize = 70 << 10 // force dedicated 0x10 block
			}
			items[i] = makeTestItem(uint64(i+1), ptr, now+int64(i), now, uint64(i+1), payloadSize)
		}
		if _, err := st.AppendFIFO(0, ptr, LaneNormal, false, items); err != nil {
			t.Fatalf("AppendFIFO: %v", err)
		}
		if mode == "disk_shared" {
			if err := st.FlushUpTo(ctx, 0, total); err != nil {
				t.Fatalf("FlushUpTo shared: %v", err)
			}
		} else if mode == "disk_dedicated" {
			st.mu.Lock()
			db := st.fifos[ptrLaneKey{vshard: 0, ptr: ptr, lane: LaneNormal}].dedicated
			err := st.flushDedicatedLocked(db, true)
			st.mu.Unlock()
			if err != nil {
				t.Fatalf("seal dedicated: %v", err)
			}
		}

		// Rendezvous both goroutines inside isCanceled on their first pop so BOTH
		// deterministically read consumedIdx=0 before either commits!
		var arrived atomic.Int32
		bothArrived := make(chan struct{})
		makeBarrierCheck := func() TombstoneCheck {
			var enteredOnce atomic.Bool
			return func(_ [16]byte, _ uint64, _ uint64) bool {
				if enteredOnce.CompareAndSwap(false, true) {
					if arrived.Add(1) == 2 {
						close(bothArrived)
					}
					select {
					case <-bothArrived:
					case <-time.After(2 * time.Second):
						t.Errorf("timed out waiting for concurrent PopFIFO barrier")
					}
				}
				return false
			}
		}

		var outA, outB []ColdItem
		var errA, errB error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			chk := makeBarrierCheck()
			for {
				ps, err := st.PopFIFO(ctx, 0, ptr, LaneNormal, 3, 0, asItemCheck(chk), &outA)
				if err != nil {
					errA = err
					return
				}
				if ps.ColdEmpty {
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			chk := makeBarrierCheck()
			for {
				ps, err := st.PopFIFO(ctx, 0, ptr, LaneNormal, 3, 0, asItemCheck(chk), &outB)
				if err != nil {
					errB = err
					return
				}
				if ps.ColdEmpty {
					return
				}
			}
		}()
		wg.Wait()

		if errA != nil || errB != nil {
			t.Fatalf("concurrent PopFIFO errors: A=%v B=%v", errA, errB)
		}

		seen := make(map[uint64]int, total)
		for _, it := range outA {
			seen[it.ItemIDHash]++
		}
		for _, it := range outB {
			seen[it.ItemIDHash]++
		}
		if len(outA)+len(outB) != total {
			t.Fatalf("[%s] total delivered = %d (A=%d, B=%d); want %d", mode, len(outA)+len(outB), len(outA), len(outB), total)
		}
		for _, it := range items {
			if seen[it.ItemIDHash] != 1 {
				t.Fatalf("[%s] item %d delivered %d times; want exactly 1", mode, it.ItemIDHash, seen[it.ItemIDHash])
			}
		}
		if live := st.Stats().LiveItems; live != 0 {
			t.Fatalf("[%s] LiveItems = %d after full drain; want 0", mode, live)
		}
	}

	t.Run("RAMDedicated", func(t *testing.T) { runMode(t, "ram_dedicated") })
	t.Run("DiskDedicated", func(t *testing.T) { runMode(t, "disk_dedicated") })
	t.Run("DiskShared", func(t *testing.T) { runMode(t, "disk_shared") })
}

// TestP1_LanePriorityRejectsAppendAfterPartialFlushError verifies P1 #4:
// If FlushUpTo syncs data pages (db.flushedPages > 0) on a LanePriority 0x10
// dedicated buffer but fails writing Page 1023 seal footer, subsequent
// AppendFIFO MUST NOT append into the partially-flushed buffer (which would
// skip sorting and corrupt priority order/watermarks); instead it retries
// sealing db and opens a fresh dedicated buffer.
func TestP1_LanePriorityRejectsAppendAfterPartialFlushError(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	hfs := newHookFS(9006)
	st, err := Open(Options{FS: hfs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	const ptr PointerHash = 88
	now := clk.NowMS()
	// Append >64 KiB item + smaller item in LanePriority to open a dedicated 0x10 block.
	it1 := makeTestItem(1, ptr, now+2000, now, 1, 70<<10)
	it2 := makeTestItem(2, ptr, now+3000, now, 2, 512)
	if _, err := st.AppendFIFO(0, ptr, LanePriority, false, []ColdItem{it1, it2}); err != nil {
		t.Fatalf("AppendFIFO initial: %v", err)
	}

	st.mu.Lock()
	db := st.fifos[ptrLaneKey{vshard: 0, ptr: ptr, lane: LanePriority}].dedicated
	if db == nil {
		st.mu.Unlock()
		t.Fatal("expected dedicated buffer for LanePriority")
	}
	blkFile := blockFileName(db.blockID)
	origBlockID := db.blockID
	st.mu.Unlock()

	// Inject a failure specifically on the Page 1023 seal footer write so data pages
	// succeed (flushedPages > 0) while sealing fails!
	footerOff := int64(SealFooterPageIdx) * PageSize
	footerErr := errors.New("injected seal footer EIO")
	var failFooter atomic.Bool
	failFooter.Store(true)
	hfs.mu.Lock()
	hfs.onWriteAt = func(name string, _ []byte, off int64) error {
		if name == blkFile && off == footerOff && failFooter.Load() {
			return footerErr
		}
		return nil
	}
	hfs.mu.Unlock()

	if err := st.FlushUpTo(ctx, 0, 2); !errors.Is(err, footerErr) {
		t.Fatalf("FlushUpTo got err=%v; want %v", err, footerErr)
	}

	// Confirm db is still attached with flushedPages > 0.
	st.mu.Lock()
	if db.detached || db.flushedPages == 0 {
		st.mu.Unlock()
		t.Fatalf("expected db still attached with flushedPages > 0, got detached=%v flushedPages=%d", db.detached, db.flushedPages)
	}
	st.mu.Unlock()

	// While footer error persists, AppendFIFO MUST fail retrying seal instead of appending into db!
	earlier := makeTestItem(3, ptr, now+500, now, 3, 70<<10)
	if _, err := st.AppendFIFO(0, ptr, LanePriority, false, []ColdItem{earlier}); !errors.Is(err, footerErr) {
		t.Fatalf("AppendFIFO while footer failing got err=%v; want %v", err, footerErr)
	}

	// Clear footer error: AppendFIFO must seal origBlockID and place `earlier` in a fresh block!
	failFooter.Store(false)
	hints, err := st.AppendFIFO(0, ptr, LanePriority, false, []ColdItem{earlier})
	if err != nil {
		t.Fatalf("AppendFIFO after footer cleared: %v", err)
	}
	if !hints[0].Valid || hints[0].BlockID == origBlockID {
		t.Fatalf("expected earlier item in fresh block != %d, got hint %+v", origBlockID, hints[0])
	}

	// Watermark must reflect the earlier AtMS=now+500 and PopFIFO must deliver strict order [3, 1, 2]!
	if wm := st.ColdWatermarkMS(0, ptr, LanePriority); wm != now+500 {
		t.Fatalf("ColdWatermarkMS = %d; want %d", wm, now+500)
	}
	var out []ColdItem
	for {
		ps, err := st.PopFIFO(ctx, 0, ptr, LanePriority, 1, 0, nil, &out)
		if err != nil {
			t.Fatalf("PopFIFO: %v", err)
		}
		if ps.ColdEmpty {
			break
		}
	}
	wantIDs := []uint64{earlier.ItemIDHash, it1.ItemIDHash, it2.ItemIDHash}
	if len(out) != 3 {
		t.Fatalf("PopFIFO got %d items (%v); want 3", len(out), itemIDs(out))
	}
	for i, want := range wantIDs {
		if out[i].ItemIDHash != want {
			t.Fatalf("out[%d].ItemIDHash = %d; want %d (full=%v)", i, out[i].ItemIDHash, want, itemIDs(out))
		}
	}
}

// TestP1_AppendFIFOFullDedicatedFlushesStagingBeforeReopen verifies P1 #5:
// When a full dedicated 0x10 (or 0x12) block seals and unlocks s.mu (e.g.
// recycling the drained block) while a concurrent append creates a Tier-1
// staging slab on the same pointer/bucket, AppendFIFO/PutFuture MUST flush
// that staging slab before opening a fresh dedicated buffer (never allowing
// staging != nil && dedicated != nil simultaneously or breaking FIFO order).
func TestP1_AppendFIFOFullDedicatedFlushesStagingBeforeReopen(t *testing.T) {
	ctx := context.Background()

	t.Run("AppendFIFO", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		hfs := newHookFS(9007)
		st, err := Open(Options{
			FS:                  hfs,
			Clock:               clk,
			SyncIO:              true,
			MaxDedicatedBuffers: 1,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		const ptr PointerHash = 10
		now := clk.NowMS()
		// Fill ptr's 0x10 block so a 5th 1 MiB item won't fit (4 MiB block holds 4 × ~1 MiB).
		bigPayload := 1000 << 10
		for i := uint64(1); i <= 4; i++ {
			if _, err := st.AppendFIFO(0, ptr, LaneNormal, false, []ColdItem{
				makeTestItem(i, ptr, now+int64(i), now, i, bigPayload),
			}); err != nil {
				t.Fatalf("AppendFIFO fill %d: %v", i, err)
			}
		}

		st.mu.Lock()
		db1 := st.fifos[ptrLaneKey{vshard: 0, ptr: ptr, lane: LaneNormal}].dedicated
		if db1 == nil {
			st.mu.Unlock()
			t.Fatal("expected dedicated buffer on ptr")
		}
		blk1ID := db1.blockID
		blk1File := blockFileName(blk1ID)
		st.mu.Unlock()

		// Arm hook on Page 1023 seal write of blk1 so while flushDedicatedLocked is off s.mu
		// we can retire blk1's items (making maybeRecycleDeferredLocked run recycleBlockLocked
		// right after detachDedicatedLocked!) and hook recycleBlockLocked's Fdatasync!
		sealEntered := make(chan struct{})
		sealRelease := make(chan struct{})
		recycleEntered := make(chan struct{})
		recycleRelease := make(chan struct{})
		var sealOnce, recycleOnce atomic.Bool
		footerOff := int64(SealFooterPageIdx) * PageSize

		hfs.mu.Lock()
		hfs.onWriteAt = func(name string, _ []byte, off int64) error {
			if name == blk1File && off == footerOff && sealOnce.CompareAndSwap(false, true) {
				close(sealEntered)
				<-sealRelease
			}
			// Recycle writes Page 0 (off == 0) of blk1 after seal completed.
			if name == blk1File && off == 0 && sealOnce.Load() && recycleOnce.CompareAndSwap(false, true) {
				close(recycleEntered)
				<-recycleRelease
			}
			return nil
		}
		hfs.mu.Unlock()

		// Goroutine 1: Append 5th 1 MiB item -> doesn't fit -> calls flushDedicatedLocked(db1, true).
		item5 := makeTestItem(5, ptr, now+5, now, 5, bigPayload)
		append5Err := make(chan error, 1)
		go func() {
			_, err := st.AppendFIFO(0, ptr, LaneNormal, false, []ColdItem{item5})
			append5Err <- err
		}()

		select {
		case <-sealEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for seal write")
		}

		// While blk1 is mid-seal, retire db1.seg (without deferUntilCkpt) so
		// right after flushDedicatedLocked releases ReadPins, maybeRecycleDeferredLocked
		// enters recycleBlockLocked and releases s.mu with st.dedicated == nil!
		st.mu.Lock()
		st.retireSegInternalLocked(db1.seg, false)
		st.mu.Unlock()

		close(sealRelease)

		select {
		case <-recycleEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for recycleBlockLocked")
		}

		// Now st.dedicated == nil and Goroutine 1 is paused inside recycleBlockLocked!
		// 1) Occupy the single dedicated buffer slot with another pointer (ptr=99).
		if _, err := st.AppendFIFO(0, 99, LaneNormal, false, []ColdItem{
			makeTestItem(99, 99, now+1, now, 99, 70<<10),
		}); err != nil {
			close(recycleRelease)
			t.Fatalf("AppendFIFO ptr=99: %v", err)
		}
		// 2) Append a small item to ptr=10 -> falls back to Tier-1 staging (st.staging != nil)!
		stagingItem := makeTestItem(45, ptr, now+4, now, 45, 512)
		if _, err := st.AppendFIFO(0, ptr, LaneNormal, false, []ColdItem{stagingItem}); err != nil {
			close(recycleRelease)
			t.Fatalf("AppendFIFO ptr=10 staging: %v", err)
		}
		st.mu.Lock()
		stPtr := st.fifos[ptrLaneKey{vshard: 0, ptr: ptr, lane: LaneNormal}]
		if stPtr == nil || stPtr.staging == nil || stPtr.dedicated != nil {
			st.mu.Unlock()
			close(recycleRelease)
			t.Fatalf("expected st.staging != nil && st.dedicated == nil before releasing recycle")
		}
		st.mu.Unlock()

		// Release recycle -> Goroutine 1 resumes, MUST flush st.staging BEFORE opening dedicated for item5!
		close(recycleRelease)
		if err := <-append5Err; err != nil {
			t.Fatalf("AppendFIFO item5 failed: %v", err)
		}

		// Invariant: NEVER staging != nil && dedicated != nil simultaneously!
		st.mu.Lock()
		stPtr = st.fifos[ptrLaneKey{vshard: 0, ptr: ptr, lane: LaneNormal}]
		if stPtr.staging != nil && stPtr.dedicated != nil {
			st.mu.Unlock()
			t.Fatal("INVARIANT VIOLATION: ptr has both staging != nil and dedicated != nil")
		}
		st.mu.Unlock()

		// FIFO order check: stagingItem (id=45) MUST pop BEFORE item5 (id=5)!
		var out []ColdItem
		for {
			ps, err := st.PopFIFO(ctx, 0, ptr, LaneNormal, 10, 0, nil, &out)
			if err != nil {
				t.Fatalf("PopFIFO: %v", err)
			}
			if ps.ColdEmpty {
				break
			}
		}
		if len(out) != 2 || out[0].ItemIDHash != stagingItem.ItemIDHash || out[1].ItemIDHash != item5.ItemIDHash {
			t.Fatalf("FIFO order violated: got %v; want [%d, %d]", itemIDs(out), stagingItem.ItemIDHash, item5.ItemIDHash)
		}
	})

	t.Run("PutFuture", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		hfs := newHookFS(9008)
		st, err := Open(Options{
			FS:                  hfs,
			Clock:               clk,
			SyncIO:              true,
			MaxDedicatedBuffers: 1,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		now := clk.NowMS()
		futureMS := now + 120_000 // L1 bucket
		bsec := bucketTimeSecFor(WheelLevelL1, futureMS)
		bigPayload := 1000 << 10
		for i := uint64(1); i <= 4; i++ {
			if _, err := st.PutFuture(0, []ColdItem{
				makeTestItem(i, 1, futureMS, now, i, bigPayload),
			}); err != nil {
				t.Fatalf("PutFuture fill %d: %v", i, err)
			}
		}

		st.mu.Lock()
		wb := st.wheel[wheelBucketKey{vshard: 0, level: WheelLevelL1, bucketTimeSec: bsec}]
		blk1ID := wb.dedicated.blockID
		blk1File := blockFileName(blk1ID)
		st.mu.Unlock()

		sealEntered := make(chan struct{})
		sealRelease := make(chan struct{})
		recycleEntered := make(chan struct{})
		recycleRelease := make(chan struct{})
		var sealOnce, recycleOnce atomic.Bool
		footerOff := int64(SealFooterPageIdx) * PageSize

		hfs.mu.Lock()
		hfs.onWriteAt = func(name string, _ []byte, off int64) error {
			if name == blk1File && off == footerOff && sealOnce.CompareAndSwap(false, true) {
				close(sealEntered)
				<-sealRelease
			}
			if name == blk1File && off == 0 && sealOnce.Load() && recycleOnce.CompareAndSwap(false, true) {
				close(recycleEntered)
				<-recycleRelease
			}
			return nil
		}
		hfs.mu.Unlock()

		item5 := makeTestItem(5, 1, futureMS, now, 5, bigPayload)
		put5Err := make(chan error, 1)
		go func() {
			_, err := st.PutFuture(0, []ColdItem{item5})
			put5Err <- err
		}()

		<-sealEntered
		st.mu.Lock()
		st.retireSegInternalLocked(wb.dedicated.seg, false)
		st.mu.Unlock()
		close(sealRelease)
		<-recycleEntered

		// Occupy single dedicated buffer slot with a different bucket, then add a small item to futureMS's staging slab.
		if _, err := st.PutFuture(0, []ColdItem{
			makeTestItem(99, 99, futureMS+60_000, now, 99, 70<<10),
		}); err != nil {
			close(recycleRelease)
			t.Fatalf("PutFuture other bucket: %v", err)
		}
		if _, err := st.PutFuture(0, []ColdItem{
			makeTestItem(45, 1, futureMS, now, 45, 512),
		}); err != nil {
			close(recycleRelease)
			t.Fatalf("PutFuture staging item: %v", err)
		}
		close(recycleRelease)

		if err := <-put5Err; err != nil {
			t.Fatalf("PutFuture item5 failed: %v", err)
		}

		st.mu.Lock()
		wb = st.wheel[wheelBucketKey{vshard: 0, level: WheelLevelL1, bucketTimeSec: bsec}]
		if wb.staging != nil && wb.dedicated != nil {
			st.mu.Unlock()
			t.Fatal("INVARIANT VIOLATION: wheel bucket has both staging != nil and dedicated != nil")
		}
		st.mu.Unlock()
	})
}

// TestP1_PinSnapshotNeverPinsUnsealedActiveBlock verifies P1 #6:
// PinSnapshotWithHandle MUST NEVER pin a concurrently opened unsealed
// BlockStateActive block, AND must check checkOpenLocked() (not only s.closed)
// after Step 6 file stats.
func TestP1_PinSnapshotNeverPinsUnsealedActiveBlock(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	t.Run("NeverPinsActiveBlock", func(t *testing.T) {
		hfs := newHookFS(9009)
		st, err := Open(Options{FS: hfs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		now := clk.NowMS()
		// Seed initial dedicated block (ptr=1) so flushAndSealLocked has work to do.
		if _, err := st.AppendFIFO(0, 1, LaneNormal, false, []ColdItem{
			makeTestItem(1, 1, now+1, now, 1, 70<<10),
		}); err != nil {
			t.Fatalf("AppendFIFO ptr=1: %v", err)
		}

		// Every time PinSnapshotWithHandle writes a Page-1023 seal footer, open a
		// brand-new active 0x10 block on a fresh pointer so even after bounded
		// seal passes, an unsealed BlockStateActive block exists when Step 5 runs!
		footerOff := int64(SealFooterPageIdx) * PageSize
		var activeIDsMu sync.Mutex
		var nextPtr atomic.Uint64
		nextPtr.Store(100)
		var activeBlockIDs []uint32

		hfs.mu.Lock()
		hfs.onWriteAt = func(_ string, _ []byte, off int64) error {
			if off != footerOff {
				return nil
			}
			p := nextPtr.Add(1)
			hints, aerr := st.AppendFIFO(0, PointerHash(p), LaneNormal, false, []ColdItem{
				makeTestItem(p, PointerHash(p), now+int64(p), now, p, 70<<10),
			})
			if aerr == nil && len(hints) == 1 && hints[0].Valid {
				activeIDsMu.Lock()
				activeBlockIDs = append(activeBlockIDs, hints[0].BlockID)
				activeIDsMu.Unlock()
			}
			return nil
		}
		hfs.mu.Unlock()

		_, _, files, unpin, err := st.PinSnapshotWithHandle(0)
		if err != nil {
			t.Fatalf("PinSnapshotWithHandle: %v", err)
		}
		defer unpin()

		// Clear hook and inspect pinned files vs block states.
		hfs.mu.Lock()
		hfs.onWriteAt = nil
		hfs.mu.Unlock()

		pinnedSet := make(map[uint32]bool, len(files))
		for _, f := range files {
			pinnedSet[f.BlockID] = true
		}

		st.mu.Lock()
		foundActive := false
		for id, meta := range st.blocks {
			if meta.State == BlockStateActive {
				foundActive = true
				if pinnedSet[id] {
					st.mu.Unlock()
					t.Fatalf("PinSnapshotWithHandle pinned unsealed BlockStateActive block %d!", id)
				}
				if meta.PinnedCount != 0 {
					st.mu.Unlock()
					t.Fatalf("unsealed BlockStateActive block %d has PinnedCount=%d; want 0", id, meta.PinnedCount)
				}
			}
		}
		st.mu.Unlock()

		if !foundActive {
			t.Fatal("test setup error: expected at least one concurrently opened BlockStateActive block")
		}
		if !pinnedSet[1] {
			t.Fatal("expected sealed initial block 1 to be pinned in snapshot")
		}
	})

	t.Run("RejectsNeedsCatchupAfterStep6Stat", func(t *testing.T) {
		hfs := newHookFS(9010)
		st, err := Open(Options{FS: hfs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		now := clk.NowMS()
		if _, err := st.AppendFIFO(0, 1, LaneNormal, false, []ColdItem{
			makeTestItem(1, 1, now+1, now, 1, 70<<10),
		}); err != nil {
			t.Fatalf("AppendFIFO: %v", err)
		}

		// During Step 6 h.file.Size(), mark needsCatchup via WriteInstallMarker.
		var hookedOnce atomic.Bool
		hfs.mu.Lock()
		hfs.onSize = func(_ string) error {
			if hookedOnce.CompareAndSwap(false, true) {
				if err := st.WriteInstallMarker(); err != nil {
					t.Errorf("WriteInstallMarker during Step 6: %v", err)
				}
			}
			return nil
		}
		hfs.mu.Unlock()

		_, _, _, _, err = st.PinSnapshotWithHandle(0)
		if !errors.Is(err, ErrNeedsCatchup) {
			t.Fatalf("PinSnapshotWithHandle got err=%v; want ErrNeedsCatchup", err)
		}

		// Verify zero leaked pins and zero leaked PinnedCount!
		st.mu.Lock()
		if len(st.pins) != 0 {
			st.mu.Unlock()
			t.Fatalf("leaked %d pins after ErrNeedsCatchup", len(st.pins))
		}
		for id, meta := range st.blocks {
			if meta.PinnedCount != 0 {
				st.mu.Unlock()
				t.Fatalf("block %d leaked PinnedCount=%d after ErrNeedsCatchup", id, meta.PinnedCount)
			}
		}
		st.mu.Unlock()
	})
}

// TestP1_WriteCheckpointUpdatesPinsBeforeFreeingOldCkpt verifies P1 #7:
// WriteCheckpoint MUST update CkptPinnedSeq on live data blocks BEFORE calling
// freeBlockLocked on old 0x13 blocks (which unlocks s.mu to recycle them).
// Draining a live data block while the old 0x13 block is mid-recycle MUST NOT
// prematurely physically recycle that data block.
func TestP1_WriteCheckpointUpdatesPinsBeforeFreeingOldCkpt(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	hfs := newHookFS(9011)
	st, err := Open(Options{FS: hfs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := clk.NowMS()
	hints, err := st.AppendFIFO(1, 10, LaneNormal, false, []ColdItem{
		makeTestItem(1, 10, now+1, now, 1, 70<<10),
	})
	if err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}
	dataBlockID := hints[0].BlockID
	if err := st.FlushUpTo(ctx, 1, 1); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}

	// Checkpoint #1 (seq = 1).
	if err := st.WriteCheckpoint(ctx, 1, CheckpointData{
		CheckpointLSN:      1,
		PersistedCommitLSN: 1,
		Payload:            []byte("ckpt-1"),
	}); err != nil {
		t.Fatalf("WriteCheckpoint #1: %v", err)
	}

	st.mu.Lock()
	oldCkptIDs := append([]uint32(nil), st.ckptBlocks[1]...)
	if len(oldCkptIDs) != 1 {
		st.mu.Unlock()
		t.Fatalf("expected 1 checkpoint block, got %v", oldCkptIDs)
	}
	oldCkptFile := blockFileName(oldCkptIDs[0])
	st.mu.Unlock()

	// Pause checkpoint #2 right inside recycleBlockLocked(oldCkptBlock)'s Fdatasync!
	recycleEntered := make(chan struct{})
	recycleRelease := make(chan struct{})
	var hookedOnce atomic.Bool
	hfs.mu.Lock()
	hfs.onFdatasync = func(name string) error {
		if name == oldCkptFile && hookedOnce.CompareAndSwap(false, true) {
			close(recycleEntered)
			<-recycleRelease
		}
		return nil
	}
	hfs.mu.Unlock()

	ckpt2Err := make(chan error, 1)
	go func() {
		ckpt2Err <- st.WriteCheckpoint(ctx, 1, CheckpointData{
			CheckpointLSN:      2,
			PersistedCommitLSN: 2,
			Payload:            []byte("ckpt-2"),
		})
	}()

	select {
	case <-recycleEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for old 0x13 recycle Fdatasync")
	}

	// While old 0x13 block is mid-recycle off s.mu:
	// 1) s.ckptSeq[1] == 2 AND dataBlockID.CkptPinnedSeq MUST ALREADY BE 2!
	st.mu.Lock()
	curSeq := st.ckptSeq[1]
	dataPinSeq := st.blocks[dataBlockID].CkptPinnedSeq
	st.mu.Unlock()
	if curSeq != 2 || dataPinSeq != 2 {
		close(recycleRelease)
		t.Fatalf("during old 0x13 recycle: ckptSeq=%d dataBlock.CkptPinnedSeq=%d; want both 2", curSeq, dataPinSeq)
	}

	// 2) Drain dataBlockID right now via PopFIFO: it MUST stay PendingRecycle (pinned by seq 2)!
	var out []ColdItem
	if _, err := st.PopFIFO(ctx, 1, 10, LaneNormal, 10, 0, nil, &out); err != nil || len(out) != 1 {
		close(recycleRelease)
		t.Fatalf("PopFIFO during old 0x13 recycle: len=%d err=%v", len(out), err)
	}
	st.mu.Lock()
	dataState := st.blocks[dataBlockID].State
	st.mu.Unlock()
	if dataState != BlockStatePendingRecycle {
		close(recycleRelease)
		t.Fatalf("dataBlock %d state = %v after drain during old 0x13 recycle; want BlockStatePendingRecycle", dataBlockID, dataState)
	}

	close(recycleRelease)
	if err := <-ckpt2Err; err != nil {
		t.Fatalf("WriteCheckpoint #2 failed: %v", err)
	}

	// Even after WriteCheckpoint #2 finishes, dataBlockID must remain PendingRecycle until ckpt #3!
	st.mu.Lock()
	dataStateAfter := st.blocks[dataBlockID].State
	oldCkptState := st.blocks[oldCkptIDs[0]].State
	st.mu.Unlock()
	if dataStateAfter != BlockStatePendingRecycle {
		t.Fatalf("dataBlock %d state = %v after ckpt #2; want BlockStatePendingRecycle", dataBlockID, dataStateAfter)
	}
	if oldCkptState != BlockStateFree {
		t.Fatalf("old ckpt block %d state = %v after ckpt #2; want BlockStateFree", oldCkptIDs[0], oldCkptState)
	}
}

// TestP1_OffLockIOFencedByCloseAndWipeForInstall verifies P1 #8:
//  1. Close() waits for in-flight off-lock disk I/O to finish before closing
//     handles/IOPool, and ioClosed refuses any subsequent acquireHandle().
//  2. WipeForInstall() waits for in-flight off-lock disk I/O to finish before
//     deleting block files and resetting maps, and resetGen prevents stale
//     rollbacks from corrupting allocatedDedicatedBufs in the new generation.
//  3. DefragStep fenced cleanly when WipeForInstall runs while off-lock.
func TestP1_OffLockIOFencedByCloseAndWipeForInstall(t *testing.T) {
	ctx := context.Background()

	t.Run("CloseWaitsForOffLockIOAndRefusesNewHandles", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		hfs := newHookFS(9012)
		st, err := Open(Options{FS: hfs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		var hookedOnce atomic.Bool
		hfs.mu.Lock()
		hfs.onFdatasync = func(name string) error {
			if name != InstallMarkerFile && hookedOnce.CompareAndSwap(false, true) {
				close(entered)
				<-release
			}
			return nil
		}
		hfs.mu.Unlock()

		appendDone := make(chan error, 1)
		go func() {
			_, err := st.AppendFIFO(0, 1, LaneNormal, false, []ColdItem{
				makeTestItem(1, 1, clk.NowMS(), clk.NowMS(), 1, 70<<10),
			})
			appendDone <- err
		}()

		<-entered

		closeDone := make(chan error, 1)
		go func() {
			closeDone <- st.Close()
		}()

		// Close() MUST NOT return while off-lock Fdatasync is still running!
		select {
		case err := <-closeDone:
			close(release)
			t.Fatalf("Close() returned prematurely (%v) while off-lock I/O was still in-flight!", err)
		case <-time.After(50 * time.Millisecond):
		}

		close(release)

		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close() failed: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Close() deadlocked after releasing off-lock I/O")
		}

		if err := <-appendDone; !errors.Is(err, ErrStoreClosed) {
			t.Fatalf("in-flight AppendFIFO after Close() got err=%v; want ErrStoreClosed", err)
		}

		// acquireHandle MUST refuse new handles after Close() (zero FD leak).
		if h, err := st.acquireHandle(1); !errors.Is(err, ErrStoreClosed) || h != nil {
			t.Fatalf("acquireHandle after Close() got h=%v err=%v; want nil, ErrStoreClosed", h, err)
		}
	})

	t.Run("WipeForInstallWaitsForOffLockIOAndFencesResetGen", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		hfs := newHookFS(9013)
		st, err := Open(Options{FS: hfs, Clock: clk, SyncIO: true, MaxDedicatedBuffers: 2})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		entered := make(chan struct{})
		release := make(chan struct{})
		var hookedOnce atomic.Bool
		hfs.mu.Lock()
		hfs.onFdatasync = func(name string) error {
			if name != InstallMarkerFile && hookedOnce.CompareAndSwap(false, true) {
				close(entered)
				<-release
			}
			return nil
		}
		hfs.mu.Unlock()

		appendDone := make(chan error, 1)
		go func() {
			_, err := st.AppendFIFO(0, 1, LaneNormal, false, []ColdItem{
				makeTestItem(1, 1, clk.NowMS(), clk.NowMS(), 1, 70<<10),
			})
			appendDone <- err
		}()

		<-entered

		wipeDone := make(chan error, 1)
		go func() {
			wipeDone <- st.WipeForInstall()
		}()

		// WipeForInstall MUST wait for the in-flight allocateBlockLocked off-lock I/O!
		select {
		case err := <-wipeDone:
			close(release)
			t.Fatalf("WipeForInstall() returned prematurely (%v) while off-lock I/O was still in-flight!", err)
		case <-time.After(50 * time.Millisecond):
		}

		close(release)

		select {
		case err := <-wipeDone:
			if err != nil {
				t.Fatalf("WipeForInstall() failed: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("WipeForInstall() deadlocked after releasing off-lock I/O")
		}

		if err := <-appendDone; !errors.Is(err, ErrNeedsCatchup) {
			t.Fatalf("in-flight AppendFIFO across WipeForInstall got err=%v; want ErrNeedsCatchup", err)
		}

		// Verify all qblk-*.dat files were deleted (no zombie file left by late off-lock writer!)
		// and allocatedDedicatedBufs == 0.
		names, err := hfs.List()
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		for _, n := range names {
			if _, ok := parseBlockFileName(n); ok {
				t.Fatalf("zombie block file %q remained after WipeForInstall!", n)
			}
		}
		st.mu.Lock()
		allocAfterWipe := st.allocatedDedicatedBufs
		st.mu.Unlock()
		if allocAfterWipe != 0 {
			t.Fatalf("allocatedDedicatedBufs = %d after WipeForInstall; want 0", allocAfterWipe)
		}

		// Resume store and verify new generation accounting is exact.
		if err := st.CompleteSnapshotInstall(); err != nil {
			t.Fatalf("CompleteSnapshotInstall: %v", err)
		}
		if _, err := st.AppendFIFO(0, 2, LaneNormal, false, []ColdItem{
			makeTestItem(2, 2, clk.NowMS(), clk.NowMS(), 2, 70<<10),
		}); err != nil {
			t.Fatalf("AppendFIFO post-wipe: %v", err)
		}
		st.mu.Lock()
		allocPost := st.allocatedDedicatedBufs
		st.mu.Unlock()
		if allocPost != 1 {
			t.Fatalf("allocatedDedicatedBufs = %d after post-wipe append; want 1", allocPost)
		}
	})

	t.Run("DefragFencedByWipeForInstall", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		hfs := newHookFS(9014)
		st, err := Open(Options{FS: hfs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		now := clk.NowMS()
		// Create a sealed 0x11 shared block with 1 live slot so DefragStep picks it up after 60s.
		if _, err := st.AppendFIFO(0, 10, LaneNormal, false, []ColdItem{
			makeTestItem(1, 10, now+1, now, 1, 512),
		}); err != nil {
			t.Fatalf("AppendFIFO: %v", err)
		}
		if err := st.FlushUpTo(ctx, 0, 1); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}
		st.mu.Lock()
		w := st.activeShared[sharedActiveKey{vshard: 0, parked: false}]
		srcBlockID := w.blockID
		if err := st.sealSharedWriterLocked(w); err != nil {
			st.mu.Unlock()
			t.Fatalf("sealSharedWriterLocked: %v", err)
		}
		st.mu.Unlock()

		srcFile := blockFileName(srcBlockID)
		readEntered := make(chan struct{})
		readRelease := make(chan struct{})
		var hookedOnce atomic.Bool
		hfs.mu.Lock()
		hfs.onReadAt = func(name string, _ []byte, _ int64) error {
			if name == srcFile && hookedOnce.CompareAndSwap(false, true) {
				close(readEntered)
				<-readRelease
			}
			return nil
		}
		hfs.mu.Unlock()

		defragErrCh := make(chan error, 1)
		go func() {
			_, err := st.DefragStep(ctx, now+defragSharedMinAgeMS+1000, nil)
			defragErrCh <- err
		}()

		<-readEntered

		wipeDone := make(chan error, 1)
		go func() {
			wipeDone <- st.WipeForInstall()
		}()

		select {
		case err := <-wipeDone:
			close(readRelease)
			t.Fatalf("WipeForInstall returned prematurely (%v) while DefragStep disk read was in-flight", err)
		case <-time.After(50 * time.Millisecond):
		}

		close(readRelease)

		if err := <-wipeDone; err != nil {
			t.Fatalf("WipeForInstall failed: %v", err)
		}
		if err := <-defragErrCh; !errors.Is(err, ErrNeedsCatchup) {
			t.Fatalf("DefragStep across WipeForInstall got err=%v; want ErrNeedsCatchup", err)
		}
	})
}

// TestP2_LanePriorityDiskReadByteBudgetLookahead verifies the P2 cleanup in
// readDiskDedicatedChunk: when popping a sealed LanePriority 0x10 block with
// maxItems=0 and maxBytes>0, readDiskDedicatedChunk fetches +1 lookahead item
// so PopStats.NewWatermarkMS and ColdWatermarkMS advance immediately to the
// exact AtMS of the next unread item.
func TestP2_LanePriorityDiskReadByteBudgetLookahead(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	hfs := newHookFS(9015)
	st, err := Open(Options{FS: hfs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	const ptr PointerHash = 33
	now := clk.NowMS()
	// First item >64 KiB (forces dedicated 0x10 block), followed by 40 × 10 KiB items
	// spanning >100 pages (> 64-page chunk) with strictly ascending AtMS.
	items := make([]ColdItem, 0, 41)
	items = append(items, makeTestItem(1, ptr, now+100, now, 1, 70<<10))
	for i := 2; i <= 41; i++ {
		items = append(items, makeTestItem(uint64(i), ptr, now+int64(i)*100, now, uint64(i), 10<<10))
	}
	if _, err := st.AppendFIFO(0, ptr, LanePriority, false, items); err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}
	// FlushUpTo seals LanePriority dedicated block to disk!
	if err := st.FlushUpTo(ctx, 0, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}

	// Exact record size of item 1.
	it1Bytes := int64(ItemRecordOverhead + len(items[0].ItemID) + len(items[0].ConstraintKeys) + len(items[0].Payload))

	// Pop with maxItems=0, maxBytes=it1Bytes (exact match for item 1, crossing into page 19).
	var out1 []ColdItem
	ps1, err := st.PopFIFO(ctx, 0, ptr, LanePriority, 0, it1Bytes, nil, &out1)
	if err != nil {
		t.Fatalf("PopFIFO #1: %v", err)
	}
	if len(out1) != 1 || out1[0].ItemIDHash != items[0].ItemIDHash {
		t.Fatalf("PopFIFO #1 got %v; want [%d]", itemIDs(out1), items[0].ItemIDHash)
	}
	if ps1.NewWatermarkMS != now+200 {
		t.Fatalf("PopFIFO #1 NewWatermarkMS = %d; want exact next item AtMS %d", ps1.NewWatermarkMS, now+200)
	}

	// Pop with maxItems=0, maxBytes covering exact size of items 2..27 (> 256 KiB chunk boundary!).
	var exactChunkBytes int64
	for i := 1; i < 27; i++ {
		exactChunkBytes += int64(ItemRecordOverhead + len(items[i].ItemID) + len(items[i].ConstraintKeys) + len(items[i].Payload))
	}
	var out2 []ColdItem
	ps2, err := st.PopFIFO(ctx, 0, ptr, LanePriority, 0, exactChunkBytes, nil, &out2)
	if err != nil {
		t.Fatalf("PopFIFO #2: %v", err)
	}
	if len(out2) != 26 || out2[len(out2)-1].ItemIDHash != items[26].ItemIDHash {
		t.Fatalf("PopFIFO #2 got len=%d last=%d; want len=26 last=%d", len(out2), out2[len(out2)-1].ItemIDHash, items[26].ItemIDHash)
	}
	if ps2.NewWatermarkMS != now+2800 {
		t.Fatalf("PopFIFO #2 NewWatermarkMS = %d; want exact next item AtMS %d", ps2.NewWatermarkMS, now+2800)
	}
	if wm := st.ColdWatermarkMS(0, ptr, LanePriority); wm != now+2800 {
		t.Fatalf("ColdWatermarkMS = %d; want %d", wm, now+2800)
	}
}
