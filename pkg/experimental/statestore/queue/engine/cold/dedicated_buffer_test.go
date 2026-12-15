package coldqueue

import (
	"bytes"
	"context"
	"errors"
	"math"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// TestEvictDedicatedDoesNotDeadlockOnNonSealingFlush verifies that
// with MaxDedicatedBuffers = 1, when goroutine 1 runs FlushUpTo (seal=false)
// with a slow Fdatasync and goroutine 2 calls AppendFIFO for a second >64 KiB
// pointer (entering evictOneDedicatedLocked -> s.dedicatedWait), completing the
// non-sealing flush MUST wake s.dedicatedWait so goroutine 2 evicts and succeeds
// without deadlocking.
func TestEvictDedicatedDoesNotDeadlockOnNonSealingFlush(t *testing.T) {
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
	item1 := makeTestItem(1, PointerHashFromUint64(10), now+1, now, 1, 70<<10)
	if _, err := st.AppendFIFO(0, PointerHashFromUint64(10), LaneNormal, false, []ColdItem{item1}); err != nil {
		t.Fatalf("AppendFIFO ptr=10: %v", err)
	}

	st.mu.Lock()
	db1 := st.fifos[ptrLaneKey{vshard: 0, ptr: PointerHashFromUint64(10), lane: LaneNormal}].dedicated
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
	item2 := makeTestItem(2, PointerHashFromUint64(20), now+2, now, 2, 70<<10)
	appendDone := make(chan error, 1)
	go func() {
		_, err := st.AppendFIFO(0, PointerHashFromUint64(20), LaneNormal, false, []ColdItem{item2})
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
	if _, err := st.PopFIFO(ctx, 0, PointerHashFromUint64(10), LaneNormal, 10, 0, nil, &out1); err != nil || len(out1) != 1 || out1[0].ItemIDHash != item1.ItemIDHash {
		t.Fatalf("PopFIFO ptr=10 got len=%d err=%v", len(out1), err)
	}
	if _, err := st.PopFIFO(ctx, 0, PointerHashFromUint64(20), LaneNormal, 10, 0, nil, &out2); err != nil || len(out2) != 1 || out2[0].ItemIDHash != item2.ItemIDHash {
		t.Fatalf("PopFIFO ptr=20 got len=%d err=%v", len(out2), err)
	}
}

// TestStagingPopVsFlushAndCascadeDedicatedRace verifies:
//   - concurrent PopFIFO vs FlushUpTo/LRU eviction on a staging slab
//     never double-delivers or loses any item.
//   - concurrent AdvanceWheel (cascadeLevel on active wb.dedicated) vs
//     PutFuture appending to the same bucket never loses newly appended items.
//   - an error during AdvanceWheel never silently drops wb.staging or
//     deferredSameBucket items.
func TestStagingPopVsFlushAndCascadeDedicatedRace(t *testing.T) {
	ctx := context.Background()

	t.Run("StagingPopVsFlushAndLRUEviction", func(t *testing.T) {
		s, _, clk := openTestStore(t, 2009, func(o *Options) {
			o.MaxStagingBytes = 2 * SharedSlotSize // tiny LRU cap to provoke constant evictions
		})
		now := clk.NowMS()

		const totalItems = 150
		expected := make(map[ItemKey]ColdItem, totalItems)
		for i := 0; i < totalItems; i++ {
			lsn := uint64(i + 1)
			it := makeTestItem(lsn, PointerHashFromUint64(42), now+int64(i), now, lsn, 512)
			expected[it.ItemIDHash] = it
		}

		// Append initial batch into staging slab, then concurrently pop (with yield inside
		// isCanceled), flush, and trigger LRU evictions from other pointers.
		var appendDone atomic.Bool
		var wg sync.WaitGroup

		// producer: appends items to ptr=42 in small batches.
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer appendDone.Store(true)
			for i := 0; i < totalItems; i++ {
				lsn := uint64(i + 1)
				it := makeTestItem(lsn, PointerHashFromUint64(42), now+int64(i), now, lsn, 512)
				if _, err := s.AppendFIFO(1, PointerHashFromUint64(42), LaneNormal, false, []ColdItem{it}); err != nil {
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
				otherPtr := PointerHashFromUint64(uint64(1000 + (i % 8)))
				it := makeTestItem(uint64(10000+i), otherPtr, now, now, uint64(10000+i), 256)
				_, _ = s.AppendFIFO(1, otherPtr, LaneNormal, false, []ColdItem{it})
				if i > 200 {
					break
				}
			}
		}()

		// Consumer: pops ptr=42 with a yielding isCanceled callback to widen the pop-vs-flush race window!
		var mu sync.Mutex
		seen := make(map[ItemKey]int, totalItems)
		wg.Add(1)
		go func() {
			defer wg.Done()
			emptyRounds := 0
			for {
				var batch []ColdItem
				ps, err := s.PopFIFO(ctx, 1, PointerHashFromUint64(42), LaneNormal, 3, 0, func(_ *ColdItem) bool {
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
				t.Fatalf("item %s delivered %d times (double delivery!)", idHash, cnt)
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
		targetMS := ((now+2*3600*1000)/(3600*1000))*(3600*1000) + 120*1000

		// Promote the L2 bucket to an active (unsealed) wb.dedicated buffer!
		var wantIDs sync.Map
		var initItems []ColdItem
		for i := 0; i < 40; i++ {
			lsn := uint64(i + 1)
			it := makeTestItem(lsn, PointerHashFromUint64(77), targetMS+int64(i%3)*60*1000, now, lsn, 2048)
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
				it := makeTestItem(lsn, PointerHashFromUint64(77), targetMS+int64(i%3)*60*1000, now, lsn, 2048)
				wantIDs.Store(it.ItemIDHash, true)
				if _, err := s.PutFuture(1, []ColdItem{it}); err != nil {
					t.Errorf("concurrent PutFuture %d: %v", i, err)
					return
				}
			}
		}()

		var closedOnce sync.Once
		_, _, err := s.AdvanceWheel(ctx, 1, targetMS-4*60*1000, CascadeBudget{}, func(_ *ColdItem) bool {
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
		got := make(map[ItemKey]int)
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
			idHash := k.(ItemKey)
			if got[idHash] != 1 {
				t.Errorf("wheel item %s delivered %d times, want 1", idHash, got[idHash])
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
		itDue := makeTestItem(1, PointerHashFromUint64(88), baseSecMS+100, now, 1, 256)
		itDeferred := makeTestItem(2, PointerHashFromUint64(88), baseSecMS+800, now, 2, 256)
		itDue2 := makeTestItem(3, PointerHashFromUint64(88), baseSecMS+200, now, 3, 256)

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
		gotMap := make(map[ItemKey]int)
		for _, it := range got {
			gotMap[it.ItemIDHash]++
		}
		for _, want := range []ColdItem{itDue, itDeferred, itDue2} {
			if gotMap[want.ItemIDHash] != 1 {
				t.Fatalf("item %s delivered %d times after error recovery, want 1", want.ItemIDHash, gotMap[want.ItemIDHash])
			}
		}
	})
}

// TestDedicatedBufferCapEnforced verifies that MaxDedicatedBuffers is strictly
// enforced even when large records (> SharedSlotPayloadCap) across many pointers
// and wheel buckets require dedicated 4 MiB blocks, and that evicted buffers are
// durably preserved for PopFIFO, AdvanceWheel, and crash recovery.
func TestDedicatedBufferCapEnforced(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	sfs := sim.NewSimFS(sim.NewRand(202))
	sfs.SetRequireAlignedIO(PageSize)

	st, err := Open(Options{
		FS:                  sfs,
		Clock:               clk,
		SyncIO:              true,
		MaxDedicatedBuffers: 1,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	baseMS := clk.NowMS()
	const numPtrs = 8
	expectedFIFO := make(map[PointerHash][]byte, numPtrs)

	peakBufs := 0
	for p := uint64(1); p <= numPtrs; p++ {
		payload := bytes.Repeat([]byte{byte(p + 0x20)}, 128<<10)
		expectedFIFO[PointerHashFromUint64(uint64(p))] = payload
		_, err := st.AppendFIFO(0, PointerHashFromUint64(uint64(p)), LaneNormal, false, []ColdItem{{
			ItemIDHash:  ItemKeyFromUint64(p),
			PointerHash: PointerHashFromUint64(uint64(p)),
			AtMS:        baseMS + int64(p),
			EnqueueLSN:  p,
			Payload:     payload,
		}})
		if err != nil {
			t.Fatalf("AppendFIFO ptr=%d: %v", p, err)
		}
		st.mu.Lock()
		cur := st.allocatedDedicatedBufs
		st.mu.Unlock()
		if cur > peakBufs {
			peakBufs = cur
		}
		if cur > 1 {
			t.Fatalf("dedicated buffer cap violated after FIFO ptr=%d: allocatedDedicatedBufs=%d > 1", p, cur)
		}
	}

	// Also test large wheel items across 4 distinct L1 buckets under the same cap=1.
	const numWheel = 4
	expectedWheel := make(map[ItemKey][]byte, numWheel)
	for w := uint64(1); w <= numWheel; w++ {
		id := uint64(100 + w)
		idKey := ItemKeyFromUint64(id)
		payload := bytes.Repeat([]byte{byte(w + 0x60)}, 128<<10)
		expectedWheel[idKey] = payload
		atMS := baseMS + int64(w+1)*60_000
		if _, err := st.PutFuture(0, []ColdItem{{
			ItemIDHash:  idKey,
			PointerHash: PointerHashFromUint64(uint64(id)),
			AtMS:        atMS,
			EnqueueLSN:  id,
			Payload:     payload,
		}}); err != nil {
			t.Fatalf("PutFuture w=%d: %v", w, err)
		}
		st.mu.Lock()
		cur := st.allocatedDedicatedBufs
		st.mu.Unlock()
		if cur > peakBufs {
			peakBufs = cur
		}
		if cur > 1 {
			t.Fatalf("dedicated buffer cap violated after PutFuture w=%d: allocatedDedicatedBufs=%d > 1", w, cur)
		}
	}

	if peakBufs != 1 {
		t.Fatalf("expected peak dedicated buffers == 1, got %d", peakBufs)
	}

	// Flush remaining active buffer, crash-reopen, and verify all 8 FIFO + 4 wheel items recover cleanly.
	if err := st.FlushUpTo(ctx, 0, 200); err != nil {
		t.Fatalf("FlushUpTo: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	sfs.Crash(sim.PowerLossDropAll)

	st2, err := Open(Options{
		FS:                  sfs,
		Clock:               clk,
		SyncIO:              true,
		MaxDedicatedBuffers: 1,
	})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer func() { _ = st2.Close() }()
	if err := st2.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	for p := uint64(1); p <= numPtrs; p++ {
		var dst []ColdItem
		stats, err := st2.PopFIFO(ctx, 0, PointerHashFromUint64(uint64(p)), LaneNormal, 10, 0, nil, &dst)
		if err != nil {
			t.Fatalf("PopFIFO ptr=%d after recovery: %v", p, err)
		}
		if stats.ItemsPopped != 1 || len(dst) != 1 {
			t.Fatalf("PopFIFO ptr=%d got popped=%d len=%d; want 1", p, stats.ItemsPopped, len(dst))
		}
		if dst[0].ItemIDHash != ItemKeyFromUint64(p) || !bytes.Equal(dst[0].Payload, expectedFIFO[PointerHashFromUint64(uint64(p))]) {
			t.Fatalf("PopFIFO ptr=%d payload/id mismatch", p)
		}
	}

	gotWheel := make(map[ItemKey][]byte, numWheel)
	promoted, _, err := st2.AdvanceWheel(ctx, 0, baseMS+int64(numWheel+3)*60_000, CascadeBudget{MaxItems: 100}, nil, func(batch []ColdItem, _ bool) error {
		for _, it := range batch {
			gotWheel[it.ItemIDHash] = append([]byte(nil), it.Payload...)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("AdvanceWheel after recovery: %v", err)
	}
	if promoted != numWheel || len(gotWheel) != numWheel {
		t.Fatalf("AdvanceWheel got promoted=%d len=%d; want %d", promoted, len(gotWheel), numWheel)
	}
	for id, wantPayload := range expectedWheel {
		if !bytes.Equal(gotWheel[id], wantPayload) {
			t.Fatalf("wheel item id=%s payload mismatch after recovery", id)
		}
	}
}

// TestReadDiskDedicatedChunkSmallPopReadAmp verifies that small pops
// (maxItems <= 16) start with 4-page (16 KiB) chunks instead of 64-page (256 KiB)
// chunks and double cleanly when a single item spans more than 4 pages.
func TestReadDiskDedicatedChunkSmallPopReadAmp(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	sfs := sim.NewSimFS(sim.NewRand(404))
	sfs.SetRequireAlignedIO(PageSize)
	st, err := Open(Options{
		FS:                    sfs,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 4096,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Write a 128 KiB item first to promote ptr=1 to dedicated 0x10, then 200 × 2 KiB items.
	bigPayload := bytes.Repeat([]byte("A"), 128<<10)
	smallPayload := bytes.Repeat([]byte("b"), 2000)
	items := make([]ColdItem, 0, 201)
	items = append(items, ColdItem{ItemIDHash: ItemKeyFromUint64(1), PointerHash: PointerHashFromUint64(1), AtMS: clk.NowMS(), EnqueueLSN: 1, Payload: bigPayload})
	for i := uint64(2); i <= 201; i++ {
		items = append(items, ColdItem{ItemIDHash: ItemKeyFromUint64(i), PointerHash: PointerHashFromUint64(1), AtMS: clk.NowMS(), EnqueueLSN: i, Payload: smallPayload})
	}
	if _, err := st.AppendFIFO(0, PointerHashFromUint64(1), LaneNormal, false, items); err != nil {
		t.Fatalf("AppendFIFO: %v", err)
	}
	// Force seal so PopFIFO reads from disk via readDiskDedicatedChunk.
	st.mu.Lock()
	db := st.fifos[ptrLaneKey{vshard: 0, ptr: PointerHashFromUint64(1), lane: LaneNormal}].dedicated
	if err := st.flushDedicatedLocked(db, true); err != nil {
		st.mu.Unlock()
		t.Fatalf("flushDedicatedLocked: %v", err)
	}
	st.mu.Unlock()

	// Pop 1st item (128 KiB): starts at 4 pages and doubles up cleanly to decode full 128 KiB item.
	var out1 []ColdItem
	ps1, err := st.PopFIFO(ctx, 0, PointerHashFromUint64(1), LaneNormal, 1, 0, nil, &out1)
	if err != nil || ps1.ItemsPopped != 1 || !bytes.Equal(out1[0].Payload, bigPayload) {
		t.Fatalf("PopFIFO big item got popped=%d err=%v", ps1.ItemsPopped, err)
	}

	// Pop 2nd item (2 KiB, maxItems=1): must read ONLY 4 pages (16 KiB), not 64 pages (256 KiB)!
	var out2 []ColdItem
	ps2, err := st.PopFIFO(ctx, 0, PointerHashFromUint64(1), LaneNormal, 1, 0, nil, &out2)
	if err != nil || ps2.ItemsPopped != 1 || out2[0].ItemIDHash != ItemKeyFromUint64(2) {
		t.Fatalf("PopFIFO small item got popped=%d err=%v", ps2.ItemsPopped, err)
	}
	if ps2.BytesRead > 4*PageSize {
		t.Fatalf("small PopFIFO(maxItems=1) read %d bytes; want <= %d (4 pages)", ps2.BytesRead, 4*PageSize)
	}

	// Pop 32 items (maxItems=32): must start at 16 pages (64 KiB), not 64 pages (256 KiB).
	var out32 []ColdItem
	ps32, err := st.PopFIFO(ctx, 0, PointerHashFromUint64(1), LaneNormal, 32, 0, nil, &out32)
	if err != nil || ps32.ItemsPopped != 32 {
		t.Fatalf("PopFIFO 32 items got popped=%d err=%v", ps32.ItemsPopped, err)
	}
	// 32 × ~2086 B = ~66.7 KiB (17 pages); initial 16-page chunk + 32-page follow-up is <= 48 pages (< 64 pages).
	if ps32.BytesRead >= 64*PageSize {
		t.Fatalf("PopFIFO(maxItems=32) read %d bytes; want < %d (proportional initial chunking)", ps32.BytesRead, 64*PageSize)
	}
}

// TestDedicatedRAMPopIsOBatchNotON2 guards against O(N^2) full-buffer RAM
// decoding when popping batches from an unflushed 4 MiB dedicated RAM buffer.
// It verifies for both LaneNormal and LanePriority that:
//  1. Total allocations to drain 4,000 × 512 B items (>500 pages) in 32-item
//     batches stay O(N) (< 10x raw data size, not O(N^2) > 200 MB).
//  2. Popping 32 items at page >= 500 allocates <= 2x as much as popping 32
//     items near page 1 (O(batchSize), independent of buffer depth).
//  3. Strict FIFO order (LaneNormal) and strict (AtMS, ItemIDHash) order
//     (LanePriority) are preserved without re-sorting on every pop.
func TestDedicatedRAMPopIsOBatchNotON2(t *testing.T) {
	const (
		totalItems  = 4000
		batchSize   = 32
		payloadSize = 512
		rawDataSize = totalItems * payloadSize
	)

	runCase := func(t *testing.T, lane LaneID, shuffled bool) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		sfs := sim.NewSimFS(sim.NewRand(505 + uint64(lane)))
		sfs.SetRequireAlignedIO(PageSize)
		st, err := Open(Options{
			FS:                    sfs,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 1, // promote immediately after 1 seed item
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		var ptr = PointerHashFromUint64(42)
		baseMS := clk.NowMS()

		// Append 1 seed item (lands in staging slab), then append all 4,000 items
		// (flushes seed to 0x11 and opens an unflushed Tier-2 dedicated RAM buffer).
		seed := ColdItem{
			ItemIDHash:  ItemKeyFromUint64(1),
			PointerHash: ptr,
			AtMS:        baseMS - 1_000_000,
			EnqueueLSN:  1,
			Payload:     []byte("seed"),
		}
		if _, err := st.AppendFIFO(0, ptr, lane, false, []ColdItem{seed}); err != nil {
			t.Fatalf("AppendFIFO seed: %v", err)
		}

		items := make([]ColdItem, totalItems)
		for i := 0; i < totalItems; i++ {
			id := uint64(i + 2)
			atMS := baseMS + int64(i)
			if shuffled {
				// Scrambled AtMS with deliberate ties to verify (AtMS, ItemIDHash) tie-breaking.
				atMS = baseMS + int64((totalItems-1-i)/4)
			}
			p := make([]byte, payloadSize)
			p[0] = byte(id)
			p[1] = byte(id >> 8)
			p[payloadSize-1] = byte(i)
			items[i] = ColdItem{
				ItemIDHash:  ItemKeyFromUint64(id),
				PointerHash: ptr,
				AtMS:        atMS,
				EnqueueLSN:  id,
				Payload:     p,
			}
		}
		if _, err := st.AppendFIFO(0, ptr, lane, false, items); err != nil {
			t.Fatalf("AppendFIFO %d items: %v", totalItems, err)
		}

		// Drain the single seed item so only the unflushed dedicated RAM buffer remains.
		var seedOut []ColdItem
		psSeed, err := st.PopFIFO(ctx, 0, ptr, lane, 1, 0, nil, &seedOut)
		if err != nil || psSeed.ItemsPopped != 1 || seedOut[0].ItemIDHash != seed.ItemIDHash {
			t.Fatalf("PopFIFO seed got popped=%d err=%v", psSeed.ItemsPopped, err)
		}

		// Sanity-check test setup: dedicated RAM buffer is open, unflushed, and spans >500 pages.
		st.mu.Lock()
		fifoSt := st.fifos[ptrLaneKey{vshard: 0, ptr: ptr, lane: lane}]
		if fifoSt == nil || fifoSt.dedicated == nil || fifoSt.dedicated.flushedPages != 0 {
			st.mu.Unlock()
			t.Fatalf("expected open unflushed dedicated RAM buffer, got %+v", fifoSt)
		}
		curPages := fifoSt.dedicated.curPage
		st.mu.Unlock()
		if curPages <= 500 {
			t.Fatalf("expected dedicated RAM buffer > 500 pages, got %d", curPages)
		}

		// Build expected pop sequence.
		expected := make([]ColdItem, len(items))
		copy(expected, items)
		if lane == LanePriority {
			sort.Slice(expected, func(i, j int) bool { return comparePriorityItems(expected[i], expected[j]) })
		}

		var (
			poppedAll      = make([]ColdItem, 0, totalItems)
			batchDst       = make([]ColdItem, 0, batchSize)
			totalBytes     uint64
			totalMallocs   uint64
			earlyBytes     uint64
			earlyMallocs   uint64
			midBytes       uint64
			page500Bytes   uint64
			page500Mallocs uint64
			gotEarly       bool
			gotMid         bool
			gotPage500     bool
			pops           int
		)

		for len(poppedAll) < totalItems {
			st.mu.Lock()
			var readPageBefore uint16
			if fs := st.fifos[ptrLaneKey{vshard: 0, ptr: ptr, lane: lane}]; fs != nil && len(fs.segs) > 0 {
				readPageBefore = fs.segs[0].readPage
			}
			st.mu.Unlock()

			batchDst = batchDst[:0]
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			ps, err := st.PopFIFO(ctx, 0, ptr, lane, batchSize, 0, nil, &batchDst)
			runtime.ReadMemStats(&after)
			if err != nil {
				t.Fatalf("PopFIFO #%d: %v", pops, err)
			}
			if ps.ItemsPopped == 0 {
				t.Fatalf("PopFIFO #%d returned 0 items with %d remaining", pops, totalItems-len(poppedAll))
			}

			allocBytes := after.TotalAlloc - before.TotalAlloc
			allocCount := after.Mallocs - before.Mallocs
			totalBytes += allocBytes
			totalMallocs += allocCount

			// Record steady-state early pop (pop #0 for LaneNormal or monotonic Priority;
			// pop #1 for shuffled Priority since pop #0 performs the one-time O(N) sort).
			earlyTarget := 0
			if lane == LanePriority && shuffled {
				earlyTarget = 1
			}
			if pops == earlyTarget {
				earlyBytes = allocBytes
				earlyMallocs = allocCount
				gotEarly = true
			}
			if !gotMid && len(poppedAll) >= totalItems/2 {
				midBytes = allocBytes
				gotMid = true
			}
			if !gotPage500 && readPageBefore >= 500 && len(poppedAll)+batchSize <= totalItems {
				page500Bytes = allocBytes
				page500Mallocs = allocCount
				gotPage500 = true
			}

			poppedAll = append(poppedAll, batchDst...)
			pops++
		}

		t.Logf("lane=%v shuffled=%v pops=%d curPages=%d totalAllocBytes=%d (%.2fx rawData) totalMallocs=%d earlyBytes=%d earlyMallocs=%d midBytes=%d page500Bytes=%d page500Mallocs=%d",
			lane, shuffled, pops, curPages, totalBytes, float64(totalBytes)/float64(rawDataSize), totalMallocs,
			earlyBytes, earlyMallocs, midBytes, page500Bytes, page500Mallocs)

		if len(poppedAll) != totalItems {
			t.Fatalf("drained %d items; want %d", len(poppedAll), totalItems)
		}
		for i := range expected {
			if poppedAll[i].ItemIDHash != expected[i].ItemIDHash ||
				poppedAll[i].AtMS != expected[i].AtMS ||
				!bytes.Equal(poppedAll[i].Payload, expected[i].Payload) {
				t.Fatalf("item[%d] mismatch: got (id=%s at=%d) want (id=%s at=%d)",
					i, poppedAll[i].ItemIDHash, poppedAll[i].AtMS, expected[i].ItemIDHash, expected[i].AtMS)
			}
		}

		if !gotEarly || !gotMid || !gotPage500 {
			t.Fatalf("missing measurement checkpoints: early=%v mid=%v page500=%v (readPage never advanced to >=500?)",
				gotEarly, gotMid, gotPage500)
		}
		// Guard 1: Total drain allocations must be O(N) (< 10x raw data size, NOT O(N^2) > 200 MB).
		if maxTotal := uint64(10 * rawDataSize); totalBytes >= maxTotal {
			t.Fatalf("total drain allocs = %d bytes (%.2fx rawData); want < %d bytes (10x rawData) — O(N^2) regression!",
				totalBytes, float64(totalBytes)/float64(rawDataSize), maxTotal)
		}
		// Guard 2: Popping 32 items at page >= 500 must be O(batchSize): <= 2x early pop allocs & bytes.
		if page500Bytes > 2*earlyBytes {
			t.Fatalf("page>=500 pop allocated %d bytes vs early pop %d bytes (>2x scaling ratio)", page500Bytes, earlyBytes)
		}
		if page500Mallocs > 2*earlyMallocs {
			t.Fatalf("page>=500 pop did %d mallocs vs early pop %d mallocs (>2x scaling ratio)", page500Mallocs, earlyMallocs)
		}
		if midBytes > 2*earlyBytes {
			t.Fatalf("mid-buffer pop allocated %d bytes vs early pop %d bytes (>2x scaling ratio)", midBytes, earlyBytes)
		}
	}

	t.Run("LaneNormal", func(t *testing.T) {
		runCase(t, LaneNormal, false)
	})
	t.Run("LanePriority_Shuffled", func(t *testing.T) {
		runCase(t, LanePriority, true)
	})
	t.Run("LanePriority_Monotonic", func(t *testing.T) {
		runCase(t, LanePriority, false)
	})
}

// TestDedicatedRAMPopDecodesOutsideLock is a comprehensive callback
// re-entrancy / lock probe verifying that EVERY isCanceled callback path
// (PopFIFO on dedicated RAM, PopFIFO on sealed disk 0x10 and 0x11 segments,
// PopFIFO on Tier-1 RAM staging slab, and AdvanceWheel across staging slab,
// dedicated RAM, and disk segments) executes strictly OUTSIDE s.mu so re-entrant
// calls to s.Stats() and s.ColdWatermarkMS() succeed without deadlocking or
// triggering lockrank inversion.
func TestDedicatedRAMPopDecodesOutsideLock(t *testing.T) {
	ctx := context.Background()

	newStore := func(t *testing.T, seed uint64, promoteBytes int64) (*ODirectFIFOWheelStore, *sim.SimClock) {
		t.Helper()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		sfs := sim.NewSimFS(sim.NewRand(seed))
		sfs.SetRequireAlignedIO(PageSize)
		st, err := Open(Options{
			FS:                    sfs,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: promoteBytes,
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st, clk
	}

	runWithDeadline := func(t *testing.T, name string, fn func()) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			fn()
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s deadlocked (s.mu locked during isCanceled callback!)", name)
		}
	}

	makeReentrantCheck := func(st *ODirectFIFOWheelStore, ptr PointerHash, lane LaneID, cancelEven bool, calls *atomic.Int64) ItemTombstoneCheck {
		return func(it *ColdItem) bool {
			itemHash := it.ItemIDHash
			calls.Add(1)
			// Both Stats() and ColdWatermarkMS() acquire s.mu; keeping s.mu locked across
			// isCanceled would deadlock immediately (or panic under -tags lockrank).
			_ = st.Stats()
			_ = st.ColdWatermarkMS(0, ptr, lane)
			return cancelEven && itemHash[15]%2 == 0
		}
	}

	t.Run("PopFIFO_DedicatedRAM_NormalAndPriority", func(t *testing.T) {
		for _, lane := range []LaneID{LaneNormal, LanePriority} {
			st, clk := newStore(t, 601+uint64(lane), 1)
			var ptr = PointerHashFromUint64(10)
			baseMS := clk.NowMS()
			// Large payload (> SharedSlotPayloadCap) promotes directly to dedicated RAM buffer.
			big := bytes.Repeat([]byte("r"), 70<<10)
			small := bytes.Repeat([]byte("s"), 512)
			items := []ColdItem{
				{ItemIDHash: ItemKeyFromUint64(1), PointerHash: ptr, AtMS: baseMS + 30, EnqueueLSN: 1, Payload: big},
				{ItemIDHash: ItemKeyFromUint64(2), PointerHash: ptr, AtMS: baseMS + 10, EnqueueLSN: 2, Payload: small},
				{ItemIDHash: ItemKeyFromUint64(3), PointerHash: ptr, AtMS: baseMS + 20, EnqueueLSN: 3, Payload: small},
			}
			if _, err := st.AppendFIFO(0, ptr, lane, false, items); err != nil {
				t.Fatalf("AppendFIFO lane=%v: %v", lane, err)
			}
			var calls atomic.Int64
			runWithDeadline(t, "PopFIFO_DedicatedRAM", func() {
				var out []ColdItem
				ps, err := st.PopFIFO(ctx, 0, ptr, lane, 10, 0, makeReentrantCheck(st, ptr, lane, true, &calls), &out)
				if err != nil {
					t.Errorf("PopFIFO lane=%v: %v", lane, err)
					return
				}
				if ps.ItemsPopped != 2 || ps.ItemsSkipped != 1 {
					t.Errorf("PopFIFO lane=%v got popped=%d skipped=%d; want 2/1", lane, ps.ItemsPopped, ps.ItemsSkipped)
				}
			})
			if calls.Load() != 3 {
				t.Fatalf("lane=%v expected 3 isCanceled calls, got %d", lane, calls.Load())
			}
		}
	})

	t.Run("PopFIFO_DedicatedRAM_PartiallyFlushed", func(t *testing.T) {
		st, clk := newStore(t, 610, 1)
		var ptr = PointerHashFromUint64(11)
		baseMS := clk.NowMS()
		big := bytes.Repeat([]byte("f"), 70<<10)
		if _, err := st.AppendFIFO(0, ptr, LaneNormal, false, []ColdItem{
			{ItemIDHash: ItemKeyFromUint64(1), PointerHash: ptr, AtMS: baseMS + 1, EnqueueLSN: 1, Payload: big},
			{ItemIDHash: ItemKeyFromUint64(2), PointerHash: ptr, AtMS: baseMS + 2, EnqueueLSN: 2, Payload: bytes.Repeat([]byte("a"), 512)},
		}); err != nil {
			t.Fatalf("AppendFIFO batch 1: %v", err)
		}
		// Partial flush (LaneNormal does NOT seal on FlushUpTo -> flushedPages > 0, still in RAM!).
		if err := st.FlushUpTo(ctx, 0, 2); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}
		if _, err := st.AppendFIFO(0, ptr, LaneNormal, false, []ColdItem{
			{ItemIDHash: ItemKeyFromUint64(3), PointerHash: ptr, AtMS: baseMS + 3, EnqueueLSN: 3, Payload: bytes.Repeat([]byte("b"), 512)},
			{ItemIDHash: ItemKeyFromUint64(4), PointerHash: ptr, AtMS: baseMS + 4, EnqueueLSN: 4, Payload: bytes.Repeat([]byte("c"), 512)},
		}); err != nil {
			t.Fatalf("AppendFIFO batch 2: %v", err)
		}
		st.mu.Lock()
		db := st.fifos[ptrLaneKey{vshard: 0, ptr: ptr, lane: LaneNormal}].dedicated
		if db == nil || db.flushedPages == 0 {
			st.mu.Unlock()
			t.Fatalf("expected partially flushed open dedicated RAM buffer")
		}
		st.mu.Unlock()

		var calls atomic.Int64
		runWithDeadline(t, "PopFIFO_PartiallyFlushedRAM", func() {
			var out []ColdItem
			for {
				ps, err := st.PopFIFO(ctx, 0, ptr, LaneNormal, 1, 0, makeReentrantCheck(st, ptr, LaneNormal, true, &calls), &out)
				if err != nil {
					t.Errorf("PopFIFO: %v", err)
					return
				}
				if ps.ColdEmpty {
					break
				}
			}
			if len(out) != 2 || out[0].ItemIDHash != ItemKeyFromUint64(1) || out[1].ItemIDHash != ItemKeyFromUint64(3) {
				t.Errorf("got %d items (%v); want ids [1, 3]", len(out), out)
			}
		})
		if calls.Load() != 4 {
			t.Fatalf("expected 4 isCanceled calls across partial-flush boundary, got %d", calls.Load())
		}
	})

	t.Run("PopFIFO_StagingSlab", func(t *testing.T) {
		st, clk := newStore(t, 603, defaultPromoteThresholdBytes)
		var ptr = PointerHashFromUint64(20)
		baseMS := clk.NowMS()
		if _, err := st.AppendFIFO(0, ptr, LaneNormal, false, []ColdItem{
			{ItemIDHash: ItemKeyFromUint64(1), PointerHash: ptr, AtMS: baseMS, EnqueueLSN: 1, Payload: []byte("p1")},
			{ItemIDHash: ItemKeyFromUint64(2), PointerHash: ptr, AtMS: baseMS + 1, EnqueueLSN: 2, Payload: []byte("p2")},
		}); err != nil {
			t.Fatalf("AppendFIFO staging: %v", err)
		}
		var calls atomic.Int64
		runWithDeadline(t, "PopFIFO_StagingSlab", func() {
			var out []ColdItem
			ps, err := st.PopFIFO(ctx, 0, ptr, LaneNormal, 10, 0, makeReentrantCheck(st, ptr, LaneNormal, true, &calls), &out)
			if err != nil {
				t.Errorf("PopFIFO staging: %v", err)
				return
			}
			if ps.ItemsPopped != 1 || ps.ItemsSkipped != 1 {
				t.Errorf("got popped=%d skipped=%d; want 1/1", ps.ItemsPopped, ps.ItemsSkipped)
			}
		})
		if calls.Load() != 2 {
			t.Fatalf("expected 2 isCanceled calls on staging slab, got %d", calls.Load())
		}
	})

	t.Run("PopFIFO_DiskSharedAndDedicated", func(t *testing.T) {
		st, clk := newStore(t, 604, defaultPromoteThresholdBytes)
		baseMS := clk.NowMS()
		// ptr 30 -> 0x11 shared disk segment
		if _, err := st.AppendFIFO(0, PointerHashFromUint64(30), LaneNormal, false, []ColdItem{
			{ItemIDHash: ItemKeyFromUint64(1), PointerHash: PointerHashFromUint64(30), AtMS: baseMS, EnqueueLSN: 1, Payload: []byte("shared1")},
			{ItemIDHash: ItemKeyFromUint64(2), PointerHash: PointerHashFromUint64(30), AtMS: baseMS + 1, EnqueueLSN: 2, Payload: []byte("shared2")},
		}); err != nil {
			t.Fatalf("AppendFIFO shared: %v", err)
		}
		if err := st.FlushUpTo(ctx, 0, 2); err != nil {
			t.Fatalf("FlushUpTo shared: %v", err)
		}
		// ptr 31 -> sealed 0x10 dedicated disk segment
		if _, err := st.AppendFIFO(0, PointerHashFromUint64(31), LaneNormal, false, []ColdItem{
			{ItemIDHash: ItemKeyFromUint64(3), PointerHash: PointerHashFromUint64(31), AtMS: baseMS, EnqueueLSN: 3, Payload: bytes.Repeat([]byte("d"), 70<<10)},
			{ItemIDHash: ItemKeyFromUint64(4), PointerHash: PointerHashFromUint64(31), AtMS: baseMS + 1, EnqueueLSN: 4, Payload: []byte("ded2")},
		}); err != nil {
			t.Fatalf("AppendFIFO dedicated: %v", err)
		}
		st.mu.Lock()
		db := st.fifos[ptrLaneKey{vshard: 0, ptr: PointerHashFromUint64(31), lane: LaneNormal}].dedicated
		if err := st.flushDedicatedLocked(db, true); err != nil {
			st.mu.Unlock()
			t.Fatalf("seal dedicated: %v", err)
		}
		st.mu.Unlock()

		var callsShared, callsDedicated atomic.Int64
		runWithDeadline(t, "PopFIFO_DiskShared", func() {
			var out []ColdItem
			ps, err := st.PopFIFO(ctx, 0, PointerHashFromUint64(30), LaneNormal, 10, 0, makeReentrantCheck(st, PointerHashFromUint64(30), LaneNormal, true, &callsShared), &out)
			if err != nil || ps.ItemsPopped != 1 || ps.ItemsSkipped != 1 {
				t.Errorf("PopFIFO disk shared got popped=%d skipped=%d err=%v", ps.ItemsPopped, ps.ItemsSkipped, err)
			}
		})
		runWithDeadline(t, "PopFIFO_DiskDedicated", func() {
			var out []ColdItem
			ps, err := st.PopFIFO(ctx, 0, PointerHashFromUint64(31), LaneNormal, 10, 0, makeReentrantCheck(st, PointerHashFromUint64(31), LaneNormal, true, &callsDedicated), &out)
			if err != nil || ps.ItemsPopped != 1 || ps.ItemsSkipped != 1 {
				t.Errorf("PopFIFO disk dedicated got popped=%d skipped=%d err=%v", ps.ItemsPopped, ps.ItemsSkipped, err)
			}
		})
		if callsShared.Load() != 2 || callsDedicated.Load() != 2 {
			t.Fatalf("expected 2/2 isCanceled calls on disk shared/dedicated, got %d/%d", callsShared.Load(), callsDedicated.Load())
		}
	})

	t.Run("AdvanceWheel_StagingDedicatedAndDisk", func(t *testing.T) {
		st, clk := newStore(t, 605, defaultPromoteThresholdBytes)
		baseMS := clk.NowMS()
		big := bytes.Repeat([]byte("w"), 70<<10)

		// 1. L1 staging slab item
		// 2. L1 dedicated RAM item (> SharedSlotPayloadCap)
		// 3. L2 staging slab item (cascades L2 -> L1)
		// 4. L1 disk 0x11 item (flushed via FlushUpTo)
		if _, err := st.PutFuture(0, []ColdItem{
			{ItemIDHash: ItemKeyFromUint64(101), PointerHash: PointerHashFromUint64(1), AtMS: baseMS + 120_000, EnqueueLSN: 1, Payload: []byte("disk-l1")},
		}); err != nil {
			t.Fatalf("PutFuture disk-l1: %v", err)
		}
		if err := st.FlushUpTo(ctx, 0, 1); err != nil {
			t.Fatalf("FlushUpTo wheel: %v", err)
		}
		if _, err := st.PutFuture(0, []ColdItem{
			{ItemIDHash: ItemKeyFromUint64(102), PointerHash: PointerHashFromUint64(1), AtMS: baseMS + 180_000, EnqueueLSN: 2, Payload: []byte("ram-staging-l1")},
			{ItemIDHash: ItemKeyFromUint64(103), PointerHash: PointerHashFromUint64(1), AtMS: baseMS + 240_000, EnqueueLSN: 3, Payload: big},
			{ItemIDHash: ItemKeyFromUint64(104), PointerHash: PointerHashFromUint64(1), AtMS: baseMS + 4_000_000, EnqueueLSN: 4, Payload: []byte("ram-staging-l2")},
			{ItemIDHash: ItemKeyFromUint64(105), PointerHash: PointerHashFromUint64(1), AtMS: baseMS + 4_060_000, EnqueueLSN: 5, Payload: big},
		}); err != nil {
			t.Fatalf("PutFuture ram wheel: %v", err)
		}

		var calls atomic.Int64
		var promotedIDs []ItemKey
		runWithDeadline(t, "AdvanceWheel", func() {
			p, sk, err := st.AdvanceWheel(
				ctx, 0, baseMS+5_000_000,
				CascadeBudget{MaxItems: 100},
				makeReentrantCheck(st, PointerHashFromUint64(1), LaneNormal, true, &calls),
				func(batch []ColdItem, _ bool) error {
					for _, it := range batch {
						promotedIDs = append(promotedIDs, it.ItemIDHash)
					}
					return nil
				},
			)
			if err != nil {
				t.Errorf("AdvanceWheel: %v", err)
				return
			}
			// Items 101, 103, 105 are odd (promoted); 102 and 104 are even (canceled).
			if p != 3 || sk != 2 || len(promotedIDs) != 3 {
				t.Errorf("AdvanceWheel got promoted=%d skipped=%d ids=%v; want 3/2", p, sk, promotedIDs)
			}
		})
		if calls.Load() < 5 {
			t.Fatalf("expected >= 5 isCanceled calls across wheel paths, got %d", calls.Load())
		}
	})
}

// TestDedicatedRAMPopEdgeCases exercises tricky dedicated RAM buffer edge cases:
//  1. Mid-drain out-of-order AppendFIFO on LanePriority (re-sort & cursor refresh).
//  2. Multi-page items (> 256 KiB, exceeding maxRAMChunkPages) interleaved with
//     small items, popped by count and by byte-only budget (maxItems=0, maxBytes>0).
//  3. Full RAM -> partial FlushUpTo (flushedPages>0) -> AppendFIFO -> seal -> disk
//     readDiskDedicatedChunk transition verifying readPage continuity.
func TestDedicatedRAMPopEdgeCases(t *testing.T) {
	ctx := context.Background()

	t.Run("LanePriority_MidDrainOutOfOrderAppend", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		sfs := sim.NewSimFS(sim.NewRand(701))
		sfs.SetRequireAlignedIO(PageSize)
		st, err := Open(Options{FS: sfs, Clock: clk, SyncIO: true, PromoteThresholdBytes: 1})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		var ptr = PointerHashFromUint64(77)
		baseMS := clk.NowMS()
		if _, err := st.AppendFIFO(0, ptr, LanePriority, false, []ColdItem{
			{ItemIDHash: ItemKeyFromUint64(1), PointerHash: ptr, AtMS: baseMS - 1_000_000, EnqueueLSN: 1, Payload: []byte("seed")},
		}); err != nil {
			t.Fatalf("AppendFIFO seed: %v", err)
		}

		// Append 200 items with AtMS = baseMS + 1000..1199 (step 10) into dedicated RAM.
		initial := make([]ColdItem, 200)
		for i := range initial {
			initial[i] = ColdItem{
				ItemIDHash:  ItemKeyFromUint64(uint64(i + 10)),
				PointerHash: ptr,
				AtMS:        baseMS + 1000 + int64(i)*10,
				EnqueueLSN:  uint64(i + 10),
				Payload:     bytes.Repeat([]byte{byte(i)}, 512),
			}
		}
		if _, err := st.AppendFIFO(0, ptr, LanePriority, false, initial); err != nil {
			t.Fatalf("AppendFIFO initial: %v", err)
		}
		var tmp []ColdItem
		if _, err := st.PopFIFO(ctx, 0, ptr, LanePriority, 1, 0, nil, &tmp); err != nil {
			t.Fatalf("PopFIFO seed: %v", err)
		}

		// Drain first 100 items in 32-item batches (advances readPage well past page 1).
		var firstHalf []ColdItem
		for len(firstHalf) < 100 {
			need := 100 - len(firstHalf)
			if need > 32 {
				need = 32
			}
			if _, err := st.PopFIFO(ctx, 0, ptr, LanePriority, need, 0, nil, &firstHalf); err != nil {
				t.Fatalf("PopFIFO firstHalf: %v", err)
			}
		}
		// Watermark must equal item 100's AtMS (baseMS + 2000).
		if wm := st.ColdWatermarkMS(0, ptr, LanePriority); wm != baseMS+2000 {
			t.Fatalf("ColdWatermarkMS after 100 pops = %d; want %d", wm, baseMS+2000)
		}

		// Append an out-of-order urgent item with AtMS = baseMS + 1500 (< 2000)
		// and a mid item with AtMS = baseMS + 2505.
		urgent := ColdItem{ItemIDHash: ItemKeyFromUint64(9001), PointerHash: ptr, AtMS: baseMS + 1500, EnqueueLSN: 9001, Payload: bytes.Repeat([]byte("U"), 512)}
		mid := ColdItem{ItemIDHash: ItemKeyFromUint64(9002), PointerHash: ptr, AtMS: baseMS + 2505, EnqueueLSN: 9002, Payload: bytes.Repeat([]byte("M"), 512)}
		if _, err := st.AppendFIFO(0, ptr, LanePriority, false, []ColdItem{urgent, mid}); err != nil {
			t.Fatalf("AppendFIFO late out-of-order: %v", err)
		}

		var rest []ColdItem
		for {
			ps, err := st.PopFIFO(ctx, 0, ptr, LanePriority, 16, 0, nil, &rest)
			if err != nil {
				t.Fatalf("PopFIFO rest: %v", err)
			}
			if ps.ColdEmpty {
				break
			}
		}
		if len(rest) != 102 {
			t.Fatalf("rest len = %d; want 102", len(rest))
		}
		if rest[0].ItemIDHash != urgent.ItemIDHash {
			t.Fatalf("first popped after urgent append = id %s (AtMS=%d); want urgent id %s", rest[0].ItemIDHash, rest[0].AtMS, urgent.ItemIDHash)
		}
		for i := 1; i < len(rest); i++ {
			if comparePriorityItems(rest[i], rest[i-1]) {
				t.Fatalf("out-of-order at rest[%d]: prev=(%d,%s) cur=(%d,%s)",
					i, rest[i-1].AtMS, rest[i-1].ItemIDHash, rest[i].AtMS, rest[i].ItemIDHash)
			}
		}
	})

	t.Run("OversizeMultiPageAndByteBudget", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		sfs := sim.NewSimFS(sim.NewRand(702))
		sfs.SetRequireAlignedIO(PageSize)
		st, err := Open(Options{FS: sfs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		var ptr = PointerHashFromUint64(88)
		baseMS := clk.NowMS()
		huge1 := bytes.Repeat([]byte("H"), 320<<10) // > 78 pages (> 64-page RAM chunk cap!)
		small := bytes.Repeat([]byte("x"), 512)
		huge2 := bytes.Repeat([]byte("Z"), 300<<10)

		items := []ColdItem{
			{ItemIDHash: ItemKeyFromUint64(1), PointerHash: ptr, AtMS: baseMS + 1, EnqueueLSN: 1, Payload: huge1},
			{ItemIDHash: ItemKeyFromUint64(2), PointerHash: ptr, AtMS: baseMS + 2, EnqueueLSN: 2, Payload: small},
			{ItemIDHash: ItemKeyFromUint64(3), PointerHash: ptr, AtMS: baseMS + 3, EnqueueLSN: 3, Payload: small},
			{ItemIDHash: ItemKeyFromUint64(4), PointerHash: ptr, AtMS: baseMS + 4, EnqueueLSN: 4, Payload: huge2},
			{ItemIDHash: ItemKeyFromUint64(5), PointerHash: ptr, AtMS: baseMS + 5, EnqueueLSN: 5, Payload: small},
		}
		if _, err := st.AppendFIFO(0, ptr, LaneNormal, false, items); err != nil {
			t.Fatalf("AppendFIFO: %v", err)
		}

		// Pop item 1 (320 KiB) with maxItems=1.
		var out []ColdItem
		ps, err := st.PopFIFO(ctx, 0, ptr, LaneNormal, 1, 0, nil, &out)
		if err != nil || ps.ItemsPopped != 1 || !bytes.Equal(out[0].Payload, huge1) {
			t.Fatalf("pop huge1 got popped=%d err=%v", ps.ItemsPopped, err)
		}

		// Pop items 2..5 using byte-only budget (maxItems=0, maxBytes=1500):
		// Should pop 2 & 3 (each ~598B -> 1196B <= 1500B), stop before huge2,
		// then next call pops huge2 alone (single oversize item), then final call pops 5.
		var b1 []ColdItem
		ps, err = st.PopFIFO(ctx, 0, ptr, LaneNormal, 0, 1500, nil, &b1)
		if err != nil || len(b1) != 2 || b1[0].ItemIDHash != ItemKeyFromUint64(2) || b1[1].ItemIDHash != ItemKeyFromUint64(3) {
			t.Fatalf("byte-budget pop #1 got len=%d err=%v; want ids [2, 3]", len(b1), err)
		}
		var b2 []ColdItem
		ps, err = st.PopFIFO(ctx, 0, ptr, LaneNormal, 0, 1500, nil, &b2)
		if err != nil || len(b2) != 1 || b2[0].ItemIDHash != ItemKeyFromUint64(4) || !bytes.Equal(b2[0].Payload, huge2) {
			t.Fatalf("byte-budget pop #2 got len=%d err=%v; want huge2 (id=4)", len(b2), err)
		}
		var b3 []ColdItem
		ps, err = st.PopFIFO(ctx, 0, ptr, LaneNormal, 0, 1500, nil, &b3)
		if err != nil || len(b3) != 1 || b3[0].ItemIDHash != ItemKeyFromUint64(5) || !ps.ColdEmpty {
			t.Fatalf("byte-budget pop #3 got len=%d empty=%v err=%v; want id=5 & empty", len(b3), ps.ColdEmpty, err)
		}
	})

	t.Run("PartialFlushThenSealThenDiskResume", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		sfs := sim.NewSimFS(sim.NewRand(703))
		sfs.SetRequireAlignedIO(PageSize)
		st, err := Open(Options{FS: sfs, Clock: clk, SyncIO: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		var ptr = PointerHashFromUint64(99)
		baseMS := clk.NowMS()
		makeItem := func(id uint64, sz int) ColdItem {
			p := bytes.Repeat([]byte{byte(id)}, sz)
			return ColdItem{ItemIDHash: ItemKeyFromUint64(id), PointerHash: ptr, AtMS: baseMS + int64(id), EnqueueLSN: id, Payload: p}
		}

		// Batch 1: 1 large item (forces dedicated RAM) + 49 × 512 B items (ids 1..50).
		b1 := make([]ColdItem, 0, 50)
		b1 = append(b1, makeItem(1, 70<<10))
		for id := uint64(2); id <= 50; id++ {
			b1 = append(b1, makeItem(id, 512))
		}
		if _, err := st.AppendFIFO(0, ptr, LaneNormal, false, b1); err != nil {
			t.Fatalf("AppendFIFO b1: %v", err)
		}

		// Partial flush (flushedPages > 0, still open in RAM).
		if err := st.FlushUpTo(ctx, 0, 50); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}

		// Batch 2: 50 more × 512 B items (ids 51..100) after the partial flush boundary.
		b2 := make([]ColdItem, 0, 50)
		for id := uint64(51); id <= 100; id++ {
			b2 = append(b2, makeItem(id, 512))
		}
		if _, err := st.AppendFIFO(0, ptr, LaneNormal, false, b2); err != nil {
			t.Fatalf("AppendFIFO b2: %v", err)
		}

		// Pop ids 1..30 from RAM (before partial-flush boundary).
		var got []ColdItem
		if _, err := st.PopFIFO(ctx, 0, ptr, LaneNormal, 30, 0, nil, &got); err != nil {
			t.Fatalf("PopFIFO 1..30: %v", err)
		}
		// Pop ids 31..65 from RAM (crossing partial-flush boundary at id 50->51!).
		if _, err := st.PopFIFO(ctx, 0, ptr, LaneNormal, 35, 0, nil, &got); err != nil {
			t.Fatalf("PopFIFO 31..65: %v", err)
		}

		// Seal dedicated buffer to disk mid-drain!
		st.mu.Lock()
		db := st.fifos[ptrLaneKey{vshard: 0, ptr: ptr, lane: LaneNormal}].dedicated
		if db == nil {
			st.mu.Unlock()
			t.Fatalf("expected dedicated RAM buffer still attached before seal")
		}
		if err := st.flushDedicatedLocked(db, true); err != nil {
			st.mu.Unlock()
			t.Fatalf("flushDedicatedLocked(seal=true): %v", err)
		}
		st.mu.Unlock()

		// Pop remaining ids 66..100 from DISK via readDiskDedicatedChunk resuming at seg.readPage!
		for {
			ps, err := st.PopFIFO(ctx, 0, ptr, LaneNormal, 12, 0, nil, &got)
			if err != nil {
				t.Fatalf("PopFIFO disk resume: %v", err)
			}
			if ps.ColdEmpty {
				break
			}
		}

		if len(got) != 100 {
			t.Fatalf("total popped = %d; want 100", len(got))
		}
		for i := 0; i < 100; i++ {
			if got[i].ItemIDHash != ItemKeyFromUint64(uint64(i+1)) {
				t.Fatalf("got[%d].ItemIDHash = %s; want %s", i, got[i].ItemIDHash, ItemKeyFromUint64(uint64(i+1)))
			}
		}
	})
}
