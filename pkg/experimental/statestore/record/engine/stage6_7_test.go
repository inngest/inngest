package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/oklog/ulid/v2"
)

func TestStage6SlabSetMaxActiveBytes(t *testing.T) {
	sa, err := NewSlabAllocatorWithConfig(SlabConfig{
		ArenaBytes: 32 << 20, // 8 slabs
	})
	if err != nil {
		t.Fatalf("NewSlabAllocatorWithConfig: %v", err)
	}
	defer func() { _ = sa.Close() }()

	if got := sa.MaxActiveBytes(); got != 32<<20 {
		t.Fatalf("initial MaxActiveBytes = %d, want %d", got, 32<<20)
	}

	// Clamping checks.
	sa.SetMaxActiveBytes(1024) // < SlabSize -> clamps to 1 slab (4 MiB)
	if got := sa.MaxActiveBytes(); got != SlabSize {
		t.Fatalf("MaxActiveBytes(1024) = %d, want %d", got, SlabSize)
	}
	if got := sa.maxOverflowBytesAtomic.Load(); got != 0 {
		t.Fatalf("1-slab auto maxOverflowBytes = %d, want 0", got)
	}

	sa.SetMaxActiveBytes(10 << 20) // rounds down to 2 slabs (8 MiB)
	if got := sa.MaxActiveBytes(); got != 8<<20 {
		t.Fatalf("MaxActiveBytes(10 MiB) = %d, want %d", got, 8<<20)
	}
	if got := sa.maxOverflowBytesAtomic.Load(); got != 4<<20 {
		t.Fatalf("2-slab auto maxOverflowBytes = %d, want %d", got, 4<<20)
	}

	sa.SetMaxActiveBytes(64 << 20) // > ArenaBytes -> clamps to 32 MiB
	if got := sa.MaxActiveBytes(); got != 32<<20 {
		t.Fatalf("MaxActiveBytes(64 MiB) = %d, want %d", got, 32<<20)
	}
	if got := sa.maxOverflowBytesAtomic.Load(); got != 16<<20 {
		t.Fatalf("8-slab auto maxOverflowBytes = %d, want %d", got, 16<<20)
	}

	// Shrink active cap to 2 slabs (8 MiB) and verify popFreeSlabLocked enforces it.
	sa.SetMaxActiveBytes(8 << 20)

	h0, _, err := sa.AllocClass(0) // consumes slab #1 (active=1)
	if err != nil {
		t.Fatalf("AllocClass(0): %v", err)
	}
	h1, _, err := sa.AllocClass(1) // consumes slab #2 (active=2 == maxActiveSlabs)
	if err != nil {
		t.Fatalf("AllocClass(1): %v", err)
	}

	// 3rd class needs a new slab -> must fail with ErrOutOfMemory despite 6 free slabs in arena!
	if _, _, err := sa.AllocClass(2); !errors.Is(err, ErrOutOfMemory) {
		t.Fatalf("AllocClass(2) at maxActiveSlabs = %v, want ErrOutOfMemory", err)
	}
	if sa.ExhaustedClassMask()&(1<<2) == 0 {
		t.Fatalf("expected class 2 bit set in ExhaustedClassMask, got 0x%x", sa.ExhaustedClassMask())
	}
	if !sa.ClassNeedsFlush(2) {
		t.Fatal("expected ClassNeedsFlush(2) == true at maxActiveSlabs")
	}
	if !sa.NeedsPressureFlush(0.75) {
		t.Fatal("expected NeedsPressureFlush(0.75) == true when class 2 is exhausted")
	}

	// Expanding cap back to 3 slabs clears exhausted bit and allows class 2 immediately.
	sa.SetMaxActiveBytes(12 << 20)
	if sa.ExhaustedClassMask()&(1<<2) != 0 {
		t.Fatalf("expected class 2 exhausted bit cleared after cap expansion, got 0x%x", sa.ExhaustedClassMask())
	}
	h2, _, err := sa.AllocClass(2)
	if err != nil {
		t.Fatalf("AllocClass(2) after cap expansion: %v", err)
	}

	// Reset via <= 0 restores full arena capacity.
	sa.SetMaxActiveBytes(0)
	if got := sa.MaxActiveBytes(); got != 32<<20 {
		t.Fatalf("MaxActiveBytes(0) = %d, want %d", got, 32<<20)
	}

	_ = sa.Free(h0)
	_ = sa.Free(h1)
	_ = sa.Free(h2)
}

func TestStage6TinyLimitAndDynamicShrink(t *testing.T) {
	t.Run("TinyOneSlabArena", func(t *testing.T) {
		rng := sim.NewRand(605)
		clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		walFS, coldFS := newTieredSimFS(rng)

		eng, err := New(
			WithClock(clk),
			WithShardID(1),
			WithArenaBytes(4<<20), // 1-slab (4 MiB) tiny Run arena
			WithHighWaterMark(0.50),
			WithMaxRuns(2048),
			WithKeyTTL(24*time.Hour),
			WithWALStore(walFS),
			WithColdStore(coldFS),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		ctx := context.Background()
		// Keep events inline inside the 4 KiB Class 0 head chunk so a 1-slab (4 MiB)
		// arena can hold up to 1024 runs without needing a second size class.
		payload := bytes.Repeat([]byte("a"), 1024)
		var runIDs []ulid.ULID
		totalFlushed := 0
		for i := 0; i < 700; i++ {
			clk.Advance(time.Second)
			id := rng.NewULID(uint64(clk.NowMS()))
			_, err := eng.CreateRecord(ctx, record.CreateRecordReq{
				ID: id,
				Meta: record.RecordMeta{
					ID:   id,
					Body: []byte(fmt.Sprintf(`{"i":%d}`, i)),
				},
				Events: [][]byte{payload},
			})
			if err != nil {
				t.Fatalf("CreateRecord(%d): %v", i, err)
			}
			runIDs = append(runIDs, id)
			if eng.alloc.NeedsPressureFlush(0.50) {
				flushed, fErr := eng.FlushForPressure()
				if fErr != nil {
					t.Fatalf("FlushForPressure at i=%d: %v", i, fErr)
				}
				if flushed == 0 {
					t.Fatalf("expected FlushForPressure to flush runs at i=%d", i)
				}
				totalFlushed += flushed
			}
		}
		if totalFlushed == 0 {
			t.Fatal("expected at least one pressure flush on 1-slab arena")
		}

		if got := eng.alloc.AllocatedBytes(); got > 4<<20 {
			t.Fatalf("AllocatedBytes = %d exceeds 1-slab cap %d", got, 4<<20)
		}
		// Verify sampled hot and cold runs remain readable with intact payload.
		for _, idx := range []int{0, 100, len(runIDs) / 2, len(runIDs) - 1} {
			sec, err := eng.LoadSections(ctx, runIDs[idx], record.SectionEvents)
			if err != nil {
				t.Fatalf("LoadSections(%d): %v", idx, err)
			}
			if len(sec.Events) != 1 || !bytes.Equal(sec.Events[0], payload) {
				t.Fatalf("run %d event payload mismatch", idx)
			}
		}
	})

	t.Run("ShrinkEightSlabsToTwoSlabs", func(t *testing.T) {
		rng := sim.NewRand(606)
		clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		walFS, coldFS := newTieredSimFS(rng)

		eng, err := New(
			WithClock(clk),
			WithShardID(2),
			WithArenaBytes(32<<20), // 8 slabs
			WithHighWaterMark(0.75),
			WithMaxRuns(1024),
			WithKeyTTL(24*time.Hour),
			WithWALStore(walFS),
			WithColdStore(coldFS),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		ctx := context.Background()
		// Populate ~14 MiB of hot runs (> 2 slabs = 8 MiB, but well below 75% of 32 MiB = 24 MiB).
		payload := bytes.Repeat([]byte("b"), 200<<10) // 256 KiB Class 3 chunk per run
		var runIDs []ulid.ULID
		for i := 0; i < 56; i++ {
			clk.Advance(time.Second)
			id := rng.NewULID(uint64(clk.NowMS()))
			_, err := eng.CreateRecord(ctx, record.CreateRecordReq{
				ID: id,
				Meta: record.RecordMeta{
					ID:   id,
					Body: []byte(fmt.Sprintf(`{"i":%d}`, i)),
				},
				Events: [][]byte{payload},
			})
			if err != nil {
				t.Fatalf("CreateRecord(%d): %v", i, err)
			}
			runIDs = append(runIDs, id)
		}

		beforeBytes := eng.alloc.AllocatedBytes()
		if beforeBytes <= 12<<20 {
			t.Fatalf("expected > 12 MiB allocated before shrink, got %d", beforeBytes)
		}
		// Before shrink, FlushForPressure should do nothing (14 MiB < 24 MiB threshold).
		flushedBefore, err := eng.FlushForPressure()
		if err != nil {
			t.Fatalf("FlushForPressure before shrink: %v", err)
		}
		if flushedBefore != 0 {
			t.Fatalf("FlushForPressure before shrink flushed %d, want 0", flushedBefore)
		}

		// Shrink active arena budget from 8 slabs (32 MiB) down to 2 slabs (8 MiB).
		eng.SetMaxActiveArenaBytes(8 << 20)
		if got := eng.alloc.MaxActiveBytes(); got != 8<<20 {
			t.Fatalf("MaxActiveBytes after shrink = %d, want %d", got, 8<<20)
		}
		if !eng.alloc.NeedsPressureFlush(0.75) {
			t.Fatal("expected NeedsPressureFlush(0.75) == true immediately after shrinking to 8 MiB")
		}

		flushedAfter, err := eng.FlushForPressure()
		if err != nil {
			t.Fatalf("FlushForPressure after shrink: %v", err)
		}
		if flushedAfter == 0 {
			t.Fatal("expected FlushForPressure after shrink to flush hot runs")
		}
		eng.alloc.DrainLocalCaches()

		if got := eng.alloc.AllocatedBytes(); got > 8<<20 {
			t.Fatalf("AllocatedBytes after shrink+flush = %d, want <= %d", got, 8<<20)
		}
		if got := eng.alloc.activeSlabs(); got > 2 {
			t.Fatalf("activeSlabs after shrink+flush = %d, want <= 2", got)
		}

		// Continue serving reads (including flushed cold runs) and new writes cleanly.
		for _, idx := range []int{0, len(runIDs) / 2, len(runIDs) - 1} {
			sec, err := eng.LoadSections(ctx, runIDs[idx], record.SectionEvents)
			if err != nil {
				t.Fatalf("LoadSections(%d) after shrink: %v", idx, err)
			}
			if len(sec.Events) != 1 || !bytes.Equal(sec.Events[0], payload) {
				t.Fatalf("run %d event payload mismatch after shrink", idx)
			}
		}

		clk.Advance(time.Second)
		newID := rng.NewULID(uint64(clk.NowMS()))
		if _, err := eng.CreateRecord(ctx, record.CreateRecordReq{
			ID: newID,
			Meta: record.RecordMeta{
				ID:   newID,
				Body: []byte(`{"after_shrink":true}`),
			},
			Events: [][]byte{[]byte(`{"ok":1}`)},
		}); err != nil {
			t.Fatalf("CreateRecord after shrink: %v", err)
		}
		sec, err := eng.LoadSections(ctx, newID, record.SectionEvents)
		if err != nil {
			t.Fatalf("LoadSections(newID): %v", err)
		}
		if len(sec.Events) != 1 || string(sec.Events[0]) != `{"ok":1}` {
			t.Fatalf("unexpected newID events: %q", sec.Events)
		}
	})
}

func TestStage7PreMutationAdmissionCheck(t *testing.T) {
	rng := sim.NewRand(701)
	clk := sim.NewSimClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	walFS, coldFS := newTieredSimFS(rng)

	var diskFull atomic.Bool
	eng, err := New(
		WithClock(clk),
		WithShardID(7),
		WithArenaBytes(16<<20),
		WithMaxRuns(512),
		WithKeyTTL(24*time.Hour),
		WithWALStore(walFS),
		WithColdStore(coldFS),
		WithDiskFullFlag(&diskFull),
		WithMaxWALPendingBytes(64<<20),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	ctx := context.Background()
	seedID := rng.NewULID(uint64(clk.NowMS()))
	if _, err := eng.CreateRecord(ctx, record.CreateRecordReq{
		ID: seedID,
		Meta: record.RecordMeta{
			ID:   seedID,
			Body: []byte(`{"seed":true}`),
		},
		Events: [][]byte{[]byte(`{"evt":"initial"}`)},
	}); err != nil {
		t.Fatalf("CreateRecord(seed): %v", err)
	}
	if _, err := eng.AppendItem(ctx, record.AppendItemReq{
		ID:     seedID,
		ItemID: "step-1",
		Data:   []byte(`{"out":1}`),
	}); err != nil {
		t.Fatalf("AppendItem(step-1): %v", err)
	}

	// Capture exact pre-overload state.
	eng.alloc.DrainLocalCaches()
	chunksBefore := eng.alloc.AllocatedChunks()
	bytesBefore := eng.alloc.AllocatedBytes()
	liveRunsBefore := eng.index.Stats().LiveRuns
	stagedBefore := eng.rt.StagedLSN()
	durableBefore := eng.rt.DurableLSN()

	// Trip diskFull -> true.
	diskFull.Store(true)

	// 1. CreateRecord must fail pre-mutation with OverloadDiskFull.
	blockedID := rng.NewULID(uint64(clk.NowMS() + 1000))
	_, err = eng.CreateRecord(ctx, record.CreateRecordReq{
		ID: blockedID,
		Meta: record.RecordMeta{
			ID:   blockedID,
			Body: []byte(`{"blocked":true}`),
		},
		Events: [][]byte{bytes.Repeat([]byte("x"), 64<<10)},
	})
	oe, ok := shard.IsOverload(err)
	if !ok || oe.Reason != shard.OverloadDiskFull {
		t.Fatalf("CreateRecord under diskFull = %v, want *shard.OverloadError{OverloadDiskFull}", err)
	}
	if got := shard.Classify(err); got != shard.ClassTransient {
		t.Fatalf("Classify(CreateRecord err) = %v, want ClassTransient", got)
	}

	// 2. AppendItem must fail pre-mutation with OverloadDiskFull.
	_, err = eng.AppendItem(ctx, record.AppendItemReq{
		ID:     seedID,
		ItemID: "step-blocked",
		Data:   bytes.Repeat([]byte("y"), 64<<10),
	})
	oe, ok = shard.IsOverload(err)
	if !ok || oe.Reason != shard.OverloadDiskFull {
		t.Fatalf("AppendItem under diskFull = %v, want *shard.OverloadError{OverloadDiskFull}", err)
	}

	// Verify ZERO slab allocations, ZERO index mutations, and ZERO WAL records.
	if got := eng.alloc.AllocatedChunks(); got != chunksBefore {
		t.Fatalf("AllocatedChunks mutated under diskFull: got %d, want %d", got, chunksBefore)
	}
	if got := eng.alloc.AllocatedBytes(); got != bytesBefore {
		t.Fatalf("AllocatedBytes mutated under diskFull: got %d, want %d", got, bytesBefore)
	}
	if got := eng.index.Stats().LiveRuns; got != liveRunsBefore {
		t.Fatalf("LiveRuns mutated under diskFull: got %d, want %d", got, liveRunsBefore)
	}
	if got := eng.rt.StagedLSN(); got != stagedBefore {
		t.Fatalf("StagedLSN advanced under diskFull: got %d, want %d", got, stagedBefore)
	}
	if got := eng.rt.DurableLSN(); got != durableBefore {
		t.Fatalf("DurableLSN advanced under diskFull: got %d, want %d", got, durableBefore)
	}
	dfRejects, wpRejects := eng.rt.AdmissionRejectCounts()
	if dfRejects != 2 || wpRejects != 0 {
		t.Fatalf("AdmissionRejectCounts = (%d, %d), want (2, 0)", dfRejects, wpRejects)
	}

	// Blocked run must not exist in index.
	if _, err := eng.LoadSections(ctx, blockedID, record.SectionMeta); !errors.Is(err, record.ErrNotFound) {
		t.Fatalf("LoadSections(blockedID) = %v, want record.ErrNotFound", err)
	}

	// 3. Reads, FlushRun, and ReclaimWAL MUST STILL SUCCEED while diskFull == true!
	sec, err := eng.LoadSections(ctx, seedID, record.SectionEvents|record.SectionItems)
	if err != nil {
		t.Fatalf("LoadSections(seedID) under diskFull: %v", err)
	}
	if len(sec.Items) != 1 || string(sec.Items["step-1"]) != `{"out":1}` {
		t.Fatalf("seedID items unexpectedly mutated under diskFull: %+v", sec.Items)
	}
	if err := eng.FlushRun(seedID); err != nil {
		t.Fatalf("FlushRun(seedID) under diskFull must succeed: %v", err)
	}
	if _, err := eng.ReclaimWAL(0); err != nil {
		t.Fatalf("ReclaimWAL under diskFull must succeed: %v", err)
	}
	// Cold read of flushed seedID must also succeed under diskFull.
	secCold, err := eng.LoadSections(ctx, seedID, record.SectionEvents|record.SectionItems)
	if err != nil {
		t.Fatalf("cold LoadSections(seedID) under diskFull: %v", err)
	}
	if len(secCold.Items) != 1 || string(secCold.Items["step-1"]) != `{"out":1}` {
		t.Fatalf("cold seedID items mismatch: %+v", secCold.Items)
	}

	// 4. Clearing diskFull allows writes to resume cleanly.
	diskFull.Store(false)
	if _, err := eng.CreateRecord(ctx, record.CreateRecordReq{
		ID: blockedID,
		Meta: record.RecordMeta{
			ID:   blockedID,
			Body: []byte(`{"recovered":true}`),
		},
		Events: [][]byte{[]byte(`{"ok":true}`)},
	}); err != nil {
		t.Fatalf("CreateRecord after diskFull cleared: %v", err)
	}
	if _, err := eng.AppendItem(ctx, record.AppendItemReq{
		ID:     seedID,
		ItemID: "step-2",
		Data:   []byte(`{"out":2}`),
	}); err != nil {
		t.Fatalf("AppendItem after diskFull cleared: %v", err)
	}
}
