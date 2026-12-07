package coldqueue

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// TestPopFIFORetriesOnConcurrentLanePrioritySort verifies the layoutGen
// check.  when PopFIFO unlocks s.mu to decode / run isCanceled on a LanePriority
// dedicated RAM segment, and a concurrent AppendFIFO + FlushUpTo (or PopFIFO)
// inserts an earlier AtMS item and triggers sortDedicatedUnflushedLocked
// (bumping layoutGen), PopFIFO MUST retry instead of committing stale items or
// skipping the earlier item.
func TestPopFIFORetriesOnConcurrentLanePrioritySort(t *testing.T) {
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

		var ptr = PointerHashFromUint64(55)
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

		isCanceled := func(_ *ColdItem) bool {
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
		if _, err := st.PopFIFO(ctx, 0, ptr, LanePriority, 1, 0, isCanceled, &firstOut); err != nil {
			t.Fatalf("PopFIFO #1: %v", err)
		}
		if len(firstOut) != 1 {
			t.Fatalf("PopFIFO #1 got %d items; want 1", len(firstOut))
		}
		if triggerViaFlush && firstOut[0].ItemIDHash != urgent.ItemIDHash {
			t.Fatalf("PopFIFO #1 committed stale item id=%s; want urgent id=%s after concurrent sort", firstOut[0].ItemIDHash, urgent.ItemIDHash)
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

		wantIDs := []ItemKey{urgent.ItemIDHash, initial[0].ItemIDHash, initial[1].ItemIDHash, initial[2].ItemIDHash}
		if len(all) != len(wantIDs) {
			t.Fatalf("total popped = %d (%v); want %d items %v", len(all), itemIDs(all), len(wantIDs), wantIDs)
		}
		seen := make(map[ItemKey]int, len(all))
		for i, it := range all {
			seen[it.ItemIDHash]++
			if i > 0 && comparePriorityItems(it, all[i-1]) {
				t.Fatalf("out-of-order delivery at %d: %v", i, itemIDs(all))
			}
		}
		for _, id := range wantIDs {
			if seen[id] != 1 {
				t.Fatalf("item %s delivered %d times; want exactly 1 (got %v)", id, seen[id], itemIDs(all))
			}
		}
	}

	t.Run("ConcurrentFlushSort", func(t *testing.T) { runCase(t, true) })
	t.Run("ConcurrentPopSort", func(t *testing.T) { runCase(t, false) })
}

// TestConcurrentPopFIFONoDoubleDeliverOrPrematureRetire verifies the
// consumedIdx check.  2 concurrent PopFIFO callers on the same pointer/lane
// deterministically reading the same consumedIdx off s.mu MUST produce an exact
// disjoint partition of all items with zero loss, zero duplicates, and zero
// premature segment retirement.
func TestConcurrentPopFIFONoDoubleDeliverOrPrematureRetire(t *testing.T) {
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

		var ptr = PointerHashFromUint64(77)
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
		makeBarrierCheck := func() ItemTombstoneCheck {
			var enteredOnce atomic.Bool
			return func(_ *ColdItem) bool {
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
				ps, err := st.PopFIFO(ctx, 0, ptr, LaneNormal, 3, 0, chk, &outA)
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
				ps, err := st.PopFIFO(ctx, 0, ptr, LaneNormal, 3, 0, chk, &outB)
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

		seen := make(map[ItemKey]int, total)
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
				t.Fatalf("[%s] item %s delivered %d times; want exactly 1", mode, it.ItemIDHash, seen[it.ItemIDHash])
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

// TestLanePriorityRejectsAppendAfterPartialFlushError verifies that
// if FlushUpTo syncs data pages (db.flushedPages > 0) on a LanePriority 0x10
// dedicated buffer but fails writing Page 1023 seal footer, subsequent
// AppendFIFO MUST NOT append into the partially-flushed buffer (which would
// skip sorting and corrupt priority order/watermarks); instead it retries
// sealing db and opens a fresh dedicated buffer.
func TestLanePriorityRejectsAppendAfterPartialFlushError(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	hfs := newHookFS(9006)
	st, err := Open(Options{FS: hfs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var ptr = PointerHashFromUint64(88)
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
	wantIDs := []ItemKey{earlier.ItemIDHash, it1.ItemIDHash, it2.ItemIDHash}
	if len(out) != 3 {
		t.Fatalf("PopFIFO got %d items (%v); want 3", len(out), itemIDs(out))
	}
	for i, want := range wantIDs {
		if out[i].ItemIDHash != want {
			t.Fatalf("out[%d].ItemIDHash = %s; want %s (full=%v)", i, out[i].ItemIDHash, want, itemIDs(out))
		}
	}
}

// TestAppendFIFOFullDedicatedFlushesStagingBeforeReopen verifies that
// when a full dedicated 0x10 (or 0x12) block seals and unlocks s.mu (e.g.
// recycling the drained block) while a concurrent append creates a Tier-1
// staging slab on the same pointer/bucket, AppendFIFO/PutFuture MUST flush
// that staging slab before opening a fresh dedicated buffer (never allowing
// staging != nil && dedicated != nil simultaneously or breaking FIFO order).
func TestAppendFIFOFullDedicatedFlushesStagingBeforeReopen(t *testing.T) {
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

		var ptr = PointerHashFromUint64(10)
		now := clk.NowMS()
		// Fill ptr's 0x10 block so a 5th 1 MiB item won't fit (4 MiB block contains 4 × ~1 MiB).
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
		if _, err := st.AppendFIFO(0, PointerHashFromUint64(99), LaneNormal, false, []ColdItem{
			makeTestItem(99, PointerHashFromUint64(99), now+1, now, 99, 70<<10),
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
			t.Fatalf("FIFO order violated: got %v; want [%s, %s]", itemIDs(out), stagingItem.ItemIDHash, item5.ItemIDHash)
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
				makeTestItem(i, PointerHashFromUint64(1), futureMS, now, i, bigPayload),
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

		item5 := makeTestItem(5, PointerHashFromUint64(1), futureMS, now, 5, bigPayload)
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
			makeTestItem(99, PointerHashFromUint64(99), futureMS+60_000, now, 99, 70<<10),
		}); err != nil {
			close(recycleRelease)
			t.Fatalf("PutFuture other bucket: %v", err)
		}
		if _, err := st.PutFuture(0, []ColdItem{
			makeTestItem(45, PointerHashFromUint64(1), futureMS, now, 45, 512),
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

// TestLanePriorityDiskReadByteBudgetLookahead verifies the lookahead in
// readDiskDedicatedChunk.  when popping a sealed LanePriority 0x10 block with
// maxItems=0 and maxBytes>0, readDiskDedicatedChunk fetches +1 lookahead item
// so PopStats.NewWatermarkMS and ColdWatermarkMS advance immediately to the
// exact AtMS of the next unread item.
func TestLanePriorityDiskReadByteBudgetLookahead(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	hfs := newHookFS(9015)
	st, err := Open(Options{FS: hfs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var ptr = PointerHashFromUint64(33)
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
		t.Fatalf("PopFIFO #1 got %v; want [%s]", itemIDs(out1), items[0].ItemIDHash)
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
		t.Fatalf("PopFIFO #2 got len=%d last=%s; want len=26 last=%s", len(out2), out2[len(out2)-1].ItemIDHash, items[26].ItemIDHash)
	}
	if ps2.NewWatermarkMS != now+2800 {
		t.Fatalf("PopFIFO #2 NewWatermarkMS = %d; want exact next item AtMS %d", ps2.NewWatermarkMS, now+2800)
	}
	if wm := st.ColdWatermarkMS(0, ptr, LanePriority); wm != now+2800 {
		t.Fatalf("ColdWatermarkMS = %d; want %d", wm, now+2800)
	}
}

// TestLanePriorityOutOfOrderSpillsReturnEarliestFirst verifies that
// LanePriority pops items in strict ascending (AtMS, ItemIDHash) order even
// when spills arrive out of order across staging slabs, 0x11 slots, and 0x10 blocks.
func TestLanePriorityOutOfOrderSpillsReturnEarliestFirst(t *testing.T) {
	ctx := context.Background()

	t.Run("SeparateSharedSlotsOutOfOrder", func(t *testing.T) {
		s, _, clk := openTestStore(t, 2004, nil)
		now := clk.NowMS()

		// Spill [45] and flush to slot 0 (SeqNum=1).
		it45 := makeTestItem(1, PointerHashFromUint64(50), 45, now, 1, 256)
		if _, err := s.AppendFIFO(1, PointerHashFromUint64(50), LanePriority, false, []ColdItem{it45}); err != nil {
			t.Fatalf("AppendFIFO 45: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo 45: %v", err)
		}

		// Spill [40] and flush to slot 1 (SeqNum=2).
		it40 := makeTestItem(2, PointerHashFromUint64(50), 40, now, 2, 256)
		if _, err := s.AppendFIFO(1, PointerHashFromUint64(50), LanePriority, false, []ColdItem{it40}); err != nil {
			t.Fatalf("AppendFIFO 40: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo 40: %v", err)
		}

		// PopFIFO(maxItems=1) MUST return 40 BEFORE 45!
		var first []ColdItem
		if _, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(50), LanePriority, 1, 0, nil, &first); err != nil {
			t.Fatalf("PopFIFO 1: %v", err)
		}
		if len(first) != 1 || first[0].AtMS != 40 {
			t.Fatalf("first popped = %+v, want AtMS=40", first)
		}
		assertItemsEqual(t, first[0], it40)

		var second []ColdItem
		ps, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(50), LanePriority, 1, 0, nil, &second)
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
		it50 := makeTestItem(1, PointerHashFromUint64(51), 50, now, 1, 256)
		it40b := makeTestItem(2, PointerHashFromUint64(51), 40, now, 2, 256)
		it40b.ItemIDHash = ItemKeyFromUint64(200)
		if _, err := s.AppendFIFO(1, PointerHashFromUint64(51), LanePriority, false, []ColdItem{it50, it40b}); err != nil {
			t.Fatalf("AppendFIFO batch1: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo batch1: %v", err)
		}

		// Flush [45, 40a] -> internally sorted to [40a, 45] in slot 1 (40a has smaller ItemIDHash).
		it45 := makeTestItem(3, PointerHashFromUint64(51), 45, now, 3, 256)
		it40a := makeTestItem(4, PointerHashFromUint64(51), 40, now, 4, 256)
		it40a.ItemIDHash = ItemKeyFromUint64(100)
		if _, err := s.AppendFIFO(1, PointerHashFromUint64(51), LanePriority, false, []ColdItem{it45, it40a}); err != nil {
			t.Fatalf("AppendFIFO batch2: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo batch2: %v", err)
		}

		// Leave [42, 35] unflushed in RAM staging!
		it42 := makeTestItem(5, PointerHashFromUint64(51), 42, now, 5, 256)
		it35 := makeTestItem(6, PointerHashFromUint64(51), 35, now, 6, 256)
		if _, err := s.AppendFIFO(1, PointerHashFromUint64(51), LanePriority, false, []ColdItem{it42, it35}); err != nil {
			t.Fatalf("AppendFIFO staging: %v", err)
		}

		// Pop all 6 items in a single PopFIFO call: must come out strictly ordered by AtMS!
		var popped []ColdItem
		ps, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(51), LanePriority, 6, 0, nil, &popped)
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
			items[i] = makeTestItem(lsn, PointerHashFromUint64(52), now+int64(n-i)*10, now, lsn, 2048)
		}
		if _, err := s.AppendFIFO(1, PointerHashFromUint64(52), LanePriority, false, items); err != nil {
			t.Fatalf("AppendFIFO: %v", err)
		}
		if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}

		// Pop first 10 items, verify strictly ascending AtMS, then checkpoint & recover!
		var first10 []ColdItem
		if _, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(52), LanePriority, 10, 0, nil, &first10); err != nil {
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
			ps, err := s2.PopFIFO(ctx, 1, PointerHashFromUint64(52), LanePriority, 20, 0, nil, &rest)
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

// TestTornMultiPageRecordDoesNotInfiniteLoopPopFIFO injects a torn
// multi-page ColdItem spanning a 4 KiB page boundary in an unsealed 0x10 block
// and verifies Recover recomputes exact committed totalItems/pages and PopFIFO
// terminates cleanly without looping or returning ErrCorruptData.
func TestTornMultiPageRecordDoesNotInfiniteLoopPopFIFO(t *testing.T) {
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
			PointerHash: PointerHashFromUint64(777),
			SeqNum:      1,
			PrevBlockID: NoPrevBlockID,
		}
		page0 := encodeBlockHeaderPage(hdr)

		items := make([]ColdItem, len(payloadSizes))
		for i, sz := range payloadSizes {
			items[i] = makeTestItem(uint64(i+1), PointerHashFromUint64(777), now+int64(i), now, uint64(i+1), sz)
		}

		// Pack all items into pages using dedicatedBuf logic.
		meta := &BlockMeta{BlockID: 1, BlockEpoch: 1, BlockType: BlockTypeFIFODedicated, SeqNum: 1}
		seg := &coldSegRef{blockID: 1, blockEpoch: 1, blockType: BlockTypeFIFODedicated, seqNum: 1}
		db := newDedicatedBuf(SlotOwnerFIFO, 1, PointerHashFromUint64(777), LaneNormal, 0, 0, meta, seg)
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
			ps, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(777), LaneNormal, 10, 0, nil, &popped)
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

	// Case 1: Page 1 contains item0 (1000B) + prefix of item1 (6000B); Page 2 (tail of item1) is torn.
	runCase(t, "TornRecordStartsOnPage1", []int{1000, 6000}, 2, 1)

	// Case 2: Page 1 contains item0 (1000B) + prefix of item1 (4500B); Page 2 contains tail of item1 + prefix of item2 (6000B); Page 3 is torn.
	// Both item0 and multi-page item1 are 100% complete across Pages 1..2!
	runCase(t, "CompleteMultiPageThenTornMultiPage", []int{1000, 4500, 6000}, 3, 2)

	// Case 3: Page 1 contains prefix of item0 (6000B); Page 2 is torn -> 0 complete items, recycled cleanly!
	runCase(t, "FirstRecordItselfTorn", []int{6000}, 2, 0)
}

// TestPopFIFOChunkedReadsWithNonNilIsCanceled verifies that PopFIFO on a
// 4 MiB 0x10 dedicated block uses 256 KiB sequential chunked reads even when a
// non-nil isCanceled ItemTombstoneCheck is provided (instead of reading the whole 4 MiB block).
func TestPopFIFOChunkedReadsWithNonNilIsCanceled(t *testing.T) {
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
		items[i] = makeTestItem(lsn, PointerHashFromUint64(888), now+int64(i), now, lsn, 3900)
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(888), LaneNormal, false, items); err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	// Drain initial Tier-1 0x11 slot(s) until head is a sealed 0x10 block.
	var warmup []ColdItem
	for {
		s.mu.Lock()
		st := s.fifos[ptrLaneKey{vshard: 1, ptr: PointerHashFromUint64(888), lane: LaneNormal}]
		isDed := st != nil && len(st.segs) > 0 && st.segs[0].blockType == BlockTypeFIFODedicated && st.segs[0].sealed
		s.mu.Unlock()
		if isDed {
			break
		}
		ps, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(888), LaneNormal, 10, 0, nil, &warmup)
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
	ps, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(888), LaneNormal, 10, 0, func(_ *ColdItem) bool {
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
	ps, err = s.PopFIFO(ctx, 1, PointerHashFromUint64(888), LaneNormal, 40, 0, func(it *ColdItem) bool {
		return it.EnqueueLSN%2 == 0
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

// TestPopFIFOReturnsPartialItemsOnSecondSegmentError verifies that
// when PopFIFO commits segment 1 and then hits an error on segment 2 (both EIO
// and context cancellation), *dst ALWAYS retains all items already popped from
// segment 1 alongside accurate PopStats.
func TestPopFIFOReturnsPartialItemsOnSecondSegmentError(t *testing.T) {
	s, fs, clk := openTestStore(t, 2101, nil)
	ctx := context.Background()
	now := clk.NowMS()

	// Part A: 2 flushed segments on ptr=42; inject EIO when reading segment 2.
	seg1 := make([]ColdItem, 5)
	for i := range seg1 {
		lsn := uint64(i + 1)
		seg1[i] = makeTestItem(lsn, PointerHashFromUint64(42), now+int64(i), now, lsn, 512)
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(42), LaneNormal, false, seg1); err != nil {
		t.Fatalf("AppendFIFO seg1: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo seg1: %v", err)
	}

	seg2 := make([]ColdItem, 5)
	for i := range seg2 {
		lsn := uint64(i + 6)
		seg2[i] = makeTestItem(lsn, PointerHashFromUint64(42), now+int64(i+5), now, lsn, 512)
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(42), LaneNormal, false, seg2); err != nil {
		t.Fatalf("AppendFIFO seg2: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo seg2: %v", err)
	}

	var partialEIO []ColdItem
	injected := false
	psEIO, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(42), LaneNormal, 10, 0, func(it *ColdItem) bool {
		// Inject a single read EIO right after segment 1's last item is evaluated
		// so segment 1 commits and segment 2's disk read fails.
		if it.EnqueueLSN == 5 && !injected {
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
	psRest, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(42), LaneNormal, 10, 0, nil, &restEIO)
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
		seg3[i] = makeTestItem(lsn, PointerHashFromUint64(43), now+int64(i+10), now, lsn, 512)
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(43), LaneNormal, false, seg3); err != nil {
		t.Fatalf("AppendFIFO seg3: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo seg3: %v", err)
	}
	seg4 := make([]ColdItem, 5)
	for i := range seg4 {
		lsn := uint64(i + 16)
		seg4[i] = makeTestItem(lsn, PointerHashFromUint64(43), now+int64(i+15), now, lsn, 512)
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(43), LaneNormal, false, seg4); err != nil {
		t.Fatalf("AppendFIFO seg4: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo seg4: %v", err)
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	var partialCancel []ColdItem
	psCancel, err := s.PopFIFO(cancelCtx, 1, PointerHashFromUint64(43), LaneNormal, 10, 0, func(it *ColdItem) bool {
		if it.EnqueueLSN == 15 {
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
	psRest2, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(43), LaneNormal, 10, 0, nil, &restCancel)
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

// TestPopFIFOByteCapStopsCleanlyWithOversizedNextItem verifies that
// PopFIFO never infinite-loops when poppedBytes < maxBytes and the next live
// item alone exceeds the remaining byte budget (across dedicated 0x10, shared
// 0x11, and RAM staging-slab paths), while guaranteeing forward progress when
// the very first item alone exceeds maxBytes.
func TestPopFIFOByteCapStopsCleanlyWithOversizedNextItem(t *testing.T) {
	s, _, clk := openTestStore(t, 2106, nil)
	ctx := context.Background()
	now := clk.NowMS()

	// 1. Dedicated 0x10 path: six 3 MiB items with maxBytes=16 MiB.
	const itemPayload = 3 << 20
	sixItems := make([]ColdItem, 6)
	for i := range sixItems {
		lsn := uint64(i + 1)
		sixItems[i] = makeTestItem(lsn, PointerHashFromUint64(700), now+int64(i), now, lsn, itemPayload)
	}
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(700), LaneNormal, false, sixItems); err != nil {
		t.Fatalf("AppendFIFO 6x3MiB: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo 6x3MiB: %v", err)
	}

	var batch1 []ColdItem
	ps1, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(700), LaneNormal, 100, 16<<20, nil, &batch1)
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
	ps2, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(700), LaneNormal, 100, 16<<20, nil, &batch2)
	if err != nil {
		t.Fatalf("PopFIFO batch2: %v", err)
	}
	if len(batch2) != 1 || ps2.ItemsPopped != 1 || !ps2.ColdEmpty {
		t.Fatalf("batch2: len=%d popped=%d coldEmpty=%v, want 1/1/true", len(batch2), ps2.ItemsPopped, ps2.ColdEmpty)
	}
	assertItemsEqual(t, batch2[0], sixItems[5])

	// 2. Forward progress when the very first item (3 MiB) exceeds maxBytes (1 MiB).
	bigFirst := makeTestItem(10, PointerHashFromUint64(701), now+10, now, 10, itemPayload)
	if _, err := s.AppendFIFO(1, PointerHashFromUint64(701), LaneNormal, false, []ColdItem{bigFirst}); err != nil {
		t.Fatalf("AppendFIFO bigFirst: %v", err)
	}
	if err := s.FlushUpTo(ctx, 1, math.MaxUint64); err != nil {
		t.Fatalf("FlushUpTo bigFirst: %v", err)
	}
	var single []ColdItem
	psSingle, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(701), LaneNormal, 100, 1<<20, nil, &single)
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
		ptrID uint64
		ptr   PointerHash
		lane  LaneID
		flush bool
	}{
		{name: "shared-0x11", ptrID: 702, ptr: PointerHashFromUint64(702), lane: LaneNormal, flush: true},
		{name: "staging-normal", ptrID: 703, ptr: PointerHashFromUint64(703), lane: LaneNormal, flush: false},
		{name: "staging-priority-mixed", ptrID: 704, ptr: PointerHashFromUint64(704), lane: LanePriority, flush: false},
	} {
		items := make([]ColdItem, 6)
		for i := range items {
			lsn := uint64(100) + tc.ptrID*10 + uint64(i)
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
