package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// TestRunIndexBudgetSoftPressureAllowsFreeSlotReuse checks CreateRecord with
// the shared RunIndexBudget at 85% or more.  deleting runs to about 40%
// occupancy leaves sprigs above the 25% shrink threshold, but CreateRecord
// can reuse free slots that need no new budget bytes.  growth past the
// allocated capacity still returns ErrIndexBudgetSoftLimit.
func TestRunIndexBudgetSoftPressureAllowsFreeSlotReuse(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	// Single sprig starting at 16 slots (4096 B).
	// 16 -> 32 -> 64 stay in 4096 B; 65th run doubles to 128 slots (8192 B).
	// Budget = 8192 B => once grown to 128 slots, UsedBytes == 8192 == 100% (>= 85% SoftPressure).
	estInit, err := EstimateInitialRunIndexBytes(1024, 16, 1)
	if err != nil {
		t.Fatalf("EstimateInitialRunIndexBytes: %v", err)
	}
	budget := NewRunIndexBudget(estInit * 2)

	eng, err := New(
		WithClock(clk),
		WithArenaBytes(8<<20),
		WithMaxRuns(1024),
		WithInitialMaxRuns(16),
		WithNumSprigs(1),
		WithRunIndexBudget(budget),
		WithTombstoneTTL(5*time.Second),
		WithKeyTTL(testDefaultKeyTTL),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// 1. Burst 65 runs to double the sprig to 128 slots and push budget >= 85%.
	var seq uint64 = 100_000
	ids := make([]ulid.ULID, 0, 128)
	for !budget.SoftPressure() && len(ids) < 128 {
		seq++
		id := makeDeterministicULID(seq)
		if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(id, fmt.Sprintf("burst-%d", seq))); err != nil {
			t.Fatalf("burst CreateRecord(%d): %v", len(ids), err)
		}
		ids = append(ids, id)
	}
	if !budget.SoftPressure() {
		t.Fatalf("expected SoftPressure() == true after burst (used=%d limit=%d)", budget.UsedBytes(), budget.LimitBytes())
	}
	usedBefore := budget.UsedBytes()

	// Fill up to 100 live runs (~78% of 128 slots) first, then delete 48 runs
	// so live occupancy settles at 52/128 (~40.6% — strictly above the 25%
	// shrink threshold of 32 slots!).
	for len(ids) < 100 {
		seq++
		id := makeDeterministicULID(seq)
		if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(id, fmt.Sprintf("fill-%d", seq))); err != nil {
			t.Fatalf("fill CreateRecord(%d): %v", len(ids), err)
		}
		ids = append(ids, id)
	}
	const targetLive = 52 // 52/128 = 40.6% (> 25% shrink floor)
	for i := targetLive; i < len(ids); i++ {
		if err := engDelete(ctx, eng, ids[i]); err != nil {
			t.Fatalf("Delete(%d): %v", i, err)
		}
	}

	// Expire tombstones and run ShrinkIdleSprigs: because live occupancy is 40.6%
	// (> 25%), the sprig CANNOT shrink and SoftPressure MUST remain true!
	clk.Advance(10 * time.Second)
	shrunk, freed := eng.ShrinkIdleSprigs()
	if shrunk != 0 || freed != 0 {
		t.Fatalf("expected no shrink at 40%% occupancy, got shrunk=%d freed=%d", shrunk, freed)
	}
	if !budget.SoftPressure() {
		t.Fatalf("expected SoftPressure() to remain true at 40%% occupancy (used=%d limit=%d)", budget.UsedBytes(), budget.LimitBytes())
	}

	// 2. Creating into the 128 - 52 = 76 free slots MUST 100% succeed with ZERO
	// additional budget bytes!
	const freeSlots = 128 - targetLive
	for i := 0; i < freeSlots; i++ {
		seq++
		id := makeDeterministicULID(seq)
		if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(id, fmt.Sprintf("reuse-%d", seq))); err != nil {
			t.Fatalf("CreateRecord into free slot %d/%d under SoftPressure failed: %v", i+1, freeSlots, err)
		}
	}
	if gotUsed := budget.UsedBytes(); gotUsed != usedBefore {
		t.Fatalf("budget.UsedBytes changed during free-slot reuse: before=%d after=%d", usedBefore, gotUsed)
	}

	// 3. Sprig is now 128/128 full with live runs. Creating one more run would
	// force a grow under SoftPressure and MUST reject with ErrIndexBudgetSoftLimit.
	beforeRejects := budget.SoftRejects()
	seq++
	overflowID := makeDeterministicULID(seq)
	if _, err := eng.CreateRecord(ctx, testSimpleCreateReq(overflowID, "overflow")); !errors.Is(err, ErrIndexBudgetSoftLimit) {
		t.Fatalf("CreateRecord past full sprig under SoftPressure = %v, want ErrIndexBudgetSoftLimit", err)
	}
	if got := budget.SoftRejects(); got != beforeRejects+1 {
		t.Fatalf("SoftRejects = %d, want %d", got, beforeRejects+1)
	}
	verifyRunIndexInvariants(t, eng.index)
}

// TestColdDefragSustainsMultiBlockChurn checks cold defrag under sustained writes.
//
//   - runMaintenanceOnce defrags multiple eligible sealed cold blocks per tick
//     (bounded by defaultMaxDefragBlocksPerTick and defaultDefragTickTimeBudget)
//     so sustained churn stays bounded instead of leaking at 0.8 MiB/s.
//   - WithColdStore on an OSFileStore (as used by cluster/node.go) enables
//     default 100 MiB/s defrag pacing unless explicitly disabled.
//   - Hot slab usage crossing highWaterMark triggers an async maintenance wake
//     so FlushForPressure runs promptly without waiting a full 5s tick.
func TestColdDefragSustainsMultiBlockChurn(t *testing.T) {
	ctx := context.Background()

	t.Run("MultiBlockDefragPerTickKeepsDiskBounded", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		rng := sim.NewRand(8801)
		walFS, coldFS := newTieredSimFS(rng)

		eng, err := New(
			WithClock(clk),
			WithArenaBytes(16<<20),
			WithMaxRuns(4096),
			WithWALStore(walFS),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
			WithKeyTTL(testDefaultKeyTTL),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		// Build 6 sparse sealed 4 MiB cold blocks: each block holds ~6 runs of
		// ~512 KiB (~3 MiB total), then we delete 5 of the 6 runs (~17% live).
		payload := bytes.Repeat([]byte("D"), 512<<10)
		var liveIDs []ulid.ULID
		var seq uint64 = 200_000

		for b := 0; b < 6; b++ {
			var blockIDs []ulid.ULID
			for r := 0; r < 6; r++ {
				seq++
				id := makeDeterministicULID(seq)
				req := testSimpleCreateReq(id, fmt.Sprintf("churn-%d-%d", b, r))
				if _, err := eng.CreateRecord(ctx, req); err != nil {
					t.Fatalf("CreateRecord(b=%d,r=%d): %v", b, r, err)
				}
				if _, err := engAppendItem(ctx, eng, id, "step-0", payload, 0); err != nil {
					t.Fatalf("AppendItem(b=%d,r=%d): %v", b, r, err)
				}
				if err := eng.FlushRun(id); err != nil {
					t.Fatalf("FlushRun(b=%d,r=%d): %v", b, r, err)
				}
				blockIDs = append(blockIDs, id)
			}
			if err := eng.SealActiveColdBlock(); err != nil {
				t.Fatalf("SealActiveColdBlock(%d): %v", b, err)
			}
			// Keep only run 0 live; delete runs 1..5 to make the sealed block sparse.
			liveIDs = append(liveIDs, blockIDs[0])
			for r := 1; r < len(blockIDs); r++ {
				if err := engDelete(ctx, eng, blockIDs[r]); err != nil {
					t.Fatalf("Delete(b=%d,r=%d): %v", b, r, err)
				}
			}
		}
		if err := eng.FlushTombstones(); err != nil {
			t.Fatalf("FlushTombstones: %v", err)
		}

		before := eng.ColdStats()
		if before.AllocatedColdBlocks < 6 {
			t.Fatalf("expected >= 6 allocated cold blocks before maintenance, got %d", before.AllocatedColdBlocks)
		}

		// A single runMaintenanceOnce tick MUST defrag > 1 block (up to 8 blocks).
		eng.runMaintenanceOnce()

		after := eng.ColdStats()
		defragged := after.DefraggedBlocks - before.DefraggedBlocks
		if defragged < 2 {
			t.Fatalf("expected runMaintenanceOnce to defrag > 1 block per tick, got %d (before=%+v after=%+v)", defragged, before, after)
		}
		if after.AllocatedColdBlocks >= before.AllocatedColdBlocks {
			t.Fatalf("expected cold block count to shrink after multi-block defrag: before=%d after=%d",
				before.AllocatedColdBlocks, after.AllocatedColdBlocks)
		}

		// Verify every surviving live run reads back intact.
		for i, id := range liveIDs {
			sec, err := eng.LoadSections(ctx, id, record.SectionItems)
			if err != nil {
				t.Fatalf("LoadSections(live %d): %v", i, err)
			}
			if got := sec.Items["step-0"]; !bytes.Equal(got, payload) {
				t.Fatalf("live run %d payload mismatch after multi-block defrag (len=%d want=%d)", i, len(got), len(payload))
			}
		}
	})

	t.Run("DefaultDefragPacingEnabledForWithColdStore", func(t *testing.T) {
		coldFS, err := sys.NewOSFileStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewOSFileStore: %v", err)
		}
		eng, err := New(
			WithClock(sys.NewRealClock()),
			WithArenaBytes(4<<20),
			WithMaxRuns(256),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
			WithKeyTTL(testDefaultKeyTTL),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if got := eng.cold.DefragMaxBytesPerSec(); got != defaultDataDirDefragMaxBytesPerSec {
			_ = eng.Close()
			t.Fatalf("default WithColdStore(OSFileStore) DefragMaxBytesPerSec = %d, want %d", got, defaultDataDirDefragMaxBytesPerSec)
		}
		_ = eng.Close()

		// Explicit disable via engine.WithDefragMaxBytesPerSec(-1) must disable pacing.
		coldFS2, err := sys.NewOSFileStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewOSFileStore 2: %v", err)
		}
		eng2, err := New(
			WithClock(sys.NewRealClock()),
			WithArenaBytes(4<<20),
			WithMaxRuns(256),
			WithColdStore(coldFS2, cold.WithSyncIO(true)),
			WithDefragMaxBytesPerSec(-1),
			WithKeyTTL(testDefaultKeyTTL),
		)
		if err != nil {
			t.Fatalf("New 2: %v", err)
		}
		if got := eng2.cold.DefragMaxBytesPerSec(); got != 0 {
			_ = eng2.Close()
			t.Fatalf("WithDefragMaxBytesPerSec(-1) got %d, want 0", got)
		}
		_ = eng2.Close()

		// Explicit disable via cold.WithDefragMaxBytesPerSec(0) must also disable pacing.
		coldFS3, err := sys.NewOSFileStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewOSFileStore 3: %v", err)
		}
		eng3, err := New(
			WithClock(sys.NewRealClock()),
			WithArenaBytes(4<<20),
			WithMaxRuns(256),
			WithColdStore(coldFS3, cold.WithSyncIO(true), cold.WithDefragMaxBytesPerSec(0)),
			WithKeyTTL(testDefaultKeyTTL),
		)
		if err != nil {
			t.Fatalf("New 3: %v", err)
		}
		if got := eng3.cold.DefragMaxBytesPerSec(); got != 0 {
			_ = eng3.Close()
			t.Fatalf("cold.WithDefragMaxBytesPerSec(0) got %d, want 0", got)
		}
		_ = eng3.Close()
	})

	t.Run("AsyncPressureMaintenanceKickEvictsHotSlab", func(t *testing.T) {
		rng := sim.NewRand(8802)
		_, coldFS := newTieredSimFS(rng)
		eng, err := New(
			WithClock(sys.NewRealClock()),
			WithArenaBytes(16<<20),
			WithMaxRuns(512),
			WithHighWaterMark(0.25),
			WithBackgroundMaintenance(10*time.Second), // long periodic tick; only async kick can flush fast
			WithColdStore(coldFS, cold.WithSyncIO(true)),
			WithKeyTTL(testDefaultKeyTTL),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = eng.Close() }()

		// Allocate ~6 MiB (> 25% of 16 MiB arena) across 24 hot runs (200 KiB fits in 256 KiB slab class).
		payload := bytes.Repeat([]byte("H"), 200<<10)
		for i := 0; i < 24; i++ {
			id := makeDeterministicULID(uint64(250_000 + i))
			req := testSimpleCreateReq(id, fmt.Sprintf("hot-%d", i))
			if _, err := eng.CreateRecord(ctx, req); err != nil {
				t.Fatalf("CreateRecord(%d): %v", i, err)
			}
			if _, err := engAppendItem(ctx, eng, id, "s0", payload, 0); err != nil {
				t.Fatalf("AppendItem(%d): %v", i, err)
			}
		}

		// Wait up to 2s (far below the 10s periodic tick) for async pressure kick
		// to flush hot runs down below the 25% watermark.
		threshold := int64(float64(eng.alloc.ArenaBytes()) * 0.25)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if eng.alloc.AllocatedBytes() <= threshold && eng.ColdStats().AllocatedColdBlocks > 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("hot slab did not evict via async pressure wake within 2s: alloc=%d threshold=%d coldBlocks=%d",
			eng.alloc.AllocatedBytes(), threshold, eng.ColdStats().AllocatedColdBlocks)
	})
}

// TestNeedsCatchupShardDoesNotPinSharedWAL checks two shards on the same
// NodeWALCoordinator and WAL.  setting needsCatchup on shard A releases its
// WAL floor so shard B can reclaim sealed segments before the disk fills.
// ResetFromColdSnapshot registers shard A again and pins its new WAL segments.
func TestNeedsCatchupShardDoesNotPinSharedWAL(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(8901)

	sharedWALFS := sim.NewSimFS(rng)
	coldFSA := sim.NewSimFS(rng)
	coldFSB := sim.NewSimFS(rng)

	sharedWAL, err := wal.Open(sharedWALFS,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(64<<10),
		wal.WithLZ4(false),
	)
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	coord := wal.NewNodeWALCoordinator(sharedWAL, clk)
	defer func() { _ = coord.Close() }()

	engA, err := New(
		WithClock(clk),
		WithShardID(1),
		WithArenaBytes(8<<20),
		WithMaxRuns(512),
		WithSharedWAL(coord),
		WithColdStore(coldFSA, cold.WithSyncIO(true)),
		WithKeyTTL(testDefaultKeyTTL),
	)
	if err != nil {
		t.Fatalf("New engA: %v", err)
	}
	defer func() { _ = engA.Close() }()

	engB, err := New(
		WithClock(clk),
		WithShardID(2),
		WithArenaBytes(8<<20),
		WithMaxRuns(512),
		WithSharedWAL(coord),
		WithColdStore(coldFSB, cold.WithSyncIO(true)),
		WithKeyTTL(testDefaultKeyTTL),
	)
	if err != nil {
		t.Fatalf("New engB: %v", err)
	}
	defer func() { _ = engB.Close() }()

	// 1. Write records to BOTH Shard A and Shard B into early WAL segments
	// (do NOT flush Shard A so Shard A's checkpoint remains 0!).
	pad := bytes.Repeat([]byte("A"), 16<<10)
	for i := 0; i < 6; i++ {
		idA := makeDeterministicULID(uint64(300_000 + i))
		reqA := testSimpleCreateReq(idA, fmt.Sprintf("a-%d", i))
		if _, err := engA.CreateRecord(ctx, reqA); err != nil {
			t.Fatalf("engA CreateRecord(%d): %v", i, err)
		}
		if _, err := engAppendItem(ctx, engA, idA, "s0", pad, 0); err != nil {
			t.Fatalf("engA AppendItem(%d): %v", i, err)
		}
	}
	if err := sharedWAL.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment after A: %v", err)
	}

	// Verify Shard A currently pins the sealed WAL segment (checkpoint 0).
	if reclaimed, err := coord.Reclaim(0); err != nil {
		t.Fatalf("initial coord.Reclaim: %v", err)
	} else if reclaimed != 0 {
		t.Fatalf("expected 0 reclaimed while healthy Shard A is unflushed, got %d", reclaimed)
	}

	// 2. Fence Shard A and latch needsCatchup=true (simulating failed
	// CatchupDoneReq / aborted snapshot install).
	_, _, _, _ = engA.Fence()
	if err := engA.WipeColdAndAuxForInstall(); err != nil {
		t.Fatalf("WipeColdAndAuxForInstall: %v", err)
	}
	engA.AbortSnapshotInstall()
	if !engA.NeedsCatchup() {
		t.Fatal("expected engA.NeedsCatchup() == true")
	}

	// 3. Write many WAL segments to Shard B, flush Shard B to cold, run
	// ReclaimWAL on both shards and coord.Reclaim(0).
	padB := bytes.Repeat([]byte("B"), 24<<10)
	for i := 0; i < 20; i++ {
		idB := makeDeterministicULID(uint64(310_000 + i))
		reqB := testSimpleCreateReq(idB, fmt.Sprintf("b-%d", i))
		if _, err := engB.CreateRecord(ctx, reqB); err != nil {
			t.Fatalf("engB CreateRecord(%d): %v", i, err)
		}
		if _, err := engAppendItem(ctx, engB, idB, "s0", padB, 0); err != nil {
			t.Fatalf("engB AppendItem(%d): %v", i, err)
		}
		if err := engB.FlushRun(idB); err != nil {
			t.Fatalf("engB FlushRun(%d): %v", i, err)
		}
	}
	if err := sharedWAL.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment after B: %v", err)
	}
	beforeSealed := sharedWAL.Stats().SealedSegments
	if beforeSealed < 2 {
		t.Fatalf("expected >= 2 sealed segments before reclaim, got %d", beforeSealed)
	}

	if _, err := engA.ReclaimWAL(0); err != nil {
		t.Fatalf("engA.ReclaimWAL: %v", err)
	}
	if _, err := engB.ReclaimWAL(0); err != nil {
		t.Fatalf("engB.ReclaimWAL: %v", err)
	}
	reclaimed, err := coord.Reclaim(0)
	if err != nil {
		t.Fatalf("coord.Reclaim: %v", err)
	}
	if reclaimed == 0 {
		t.Fatalf("expected sealed WAL segments to be reclaimed when Shard A is needsCatchup (beforeSealed=%d, afterSealed=%d)",
			beforeSealed, sharedWAL.Stats().SealedSegments)
	}
	if gotSealed := sharedWAL.Stats().SealedSegments; gotSealed != 0 {
		t.Fatalf("expected all sealed WAL segments reclaimed, got %d remaining", gotSealed)
	}

	// 4. Complete snapshot catchup on Shard A via WipeColdAndAuxForInstall +
	// ResetFromColdSnapshot and unfence: Shard A MUST re-register with coord
	// so its new unflushed WAL records ARE protected and NOT reclaimed!
	if err := engA.WipeColdAndAuxForInstall(); err != nil {
		t.Fatalf("engA.WipeColdAndAuxForInstall (retry): %v", err)
	}
	engA.WriteRunCutForTest(t, 100, 0)
	if err := engA.ResetFromColdSnapshot(2, 100, 0x1234); err != nil {
		t.Fatalf("engA.ResetFromColdSnapshot: %v", err)
	}
	if engA.NeedsCatchup() {
		t.Fatal("expected engA.NeedsCatchup() == false after ResetFromColdSnapshot")
	}
	engA.Unfence(2)

	postID := makeDeterministicULID(320_001)
	postReq := testSimpleCreateReq(postID, "a-post-catchup")
	if _, err := engA.CreateRecord(ctx, postReq); err != nil {
		t.Fatalf("engA post-catchup CreateRecord: %v", err)
	}
	if _, err := engAppendItem(ctx, engA, postID, "s0", pad, 0); err != nil {
		t.Fatalf("engA post-catchup AppendItem: %v", err)
	}
	if err := sharedWAL.SealActiveSegment(); err != nil {
		t.Fatalf("SealActiveSegment post-catchup: %v", err)
	}
	if reclaimed2, err := coord.Reclaim(0); err != nil {
		t.Fatalf("post-catchup coord.Reclaim: %v", err)
	} else if reclaimed2 != 0 {
		t.Fatalf("post-catchup unflushed Shard A segment was reclaimed (%d) — shard was not re-registered!", reclaimed2)
	}
}

// TestTombFlushPassReleasesWaitersBeforeRecycleFreedBlocks checks that
// waitTombFlushPass releases DeleteRecord callers when the tombstones are
// flushed.  the callers can finish while RecycleFreedBlocks truncates and
// recycles jumbo blocks.
func TestTombFlushPassReleasesWaitersBeforeRecycleFreedBlocks(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	rng := sim.NewRand(8951)
	walFS, baseColdFS := newTieredSimFS(rng)

	gate := newTruncateGateFS(baseColdFS)
	eng, err := New(
		WithClock(clk),
		WithArenaBytes(16<<20),
		WithMaxRuns(512),
		WithWALStore(walFS),
		WithColdStore(gate, cold.WithSyncIO(true)),
		WithKeyTTL(testDefaultKeyTTL),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() {
		gate.unpark()
		_ = eng.Close()
	}()

	// Create a > 4 MiB run so FlushRun allocates Jumbo cold blocks.
	jumboPayload := bytes.Repeat([]byte("J"), 5<<20)
	id := makeDeterministicULID(350_001)
	req := testSimpleCreateReq(id, "jumbo-run")
	if _, err := eng.CreateRecord(ctx, req); err != nil {
		t.Fatalf("CreateRecord(jumbo): %v", err)
	}
	if _, err := engAppendItem(ctx, eng, id, "big", jumboPayload, 0); err != nil {
		t.Fatalf("AppendItem(jumbo): %v", err)
	}
	if err := eng.FlushRun(id); err != nil {
		t.Fatalf("FlushRun(jumbo): %v", err)
	}
	if eng.ColdStats().AllocatedJumboBlocks == 0 {
		t.Fatalf("expected Jumbo blocks allocated for 5 MiB run")
	}

	// Arm the Truncate gate (RecycleFreedBlocks calls Truncate when recycling
	// freed Jumbo blocks) BEFORE deleting the Jumbo run.
	gate.park()
	if err := engDelete(ctx, eng, id); err != nil {
		t.Fatalf("Delete(jumbo): %v", err)
	}

	// Start a foreground waiter in waitTombFlushPass(). It MUST return promptly
	// once tombstones flush, EVEN WHILE RecycleFreedBlocks() is still parked on
	// Jumbo block Truncate!
	waitDone := make(chan struct{})
	go func() {
		eng.waitTombFlushPass()
		close(waitDone)
	}()

	select {
	case <-gate.entered:
		// RecycleFreedBlocks has started and is parked in Truncate.
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for RecycleFreedBlocks to enter Truncate")
	}

	select {
	case <-waitDone:
		// Foreground waiter was unblocked BEFORE Truncate/RecycleFreedBlocks finished!
	case <-time.After(2 * time.Second):
		t.Fatal("waitTombFlushPass remained blocked while RecycleFreedBlocks was parked in Truncate (P2-4 regression)")
	}

	gate.unpark()
}

// truncateGateFS wraps a sys.FileStore and parks Truncate calls while armed,
// used to verify tombFlushPass releases foreground waiters before
// RecycleFreedBlocks performs Jumbo block Truncate I/O.
type truncateGateFS struct {
	sys.FileStore
	mu          sync.Mutex
	parked      bool
	releaseCh   chan struct{}
	entered     chan struct{}
	enteredOnce atomic.Bool
}

func newTruncateGateFS(base sys.FileStore) *truncateGateFS {
	return &truncateGateFS{
		FileStore: base,
		entered:   make(chan struct{}),
	}
}

func (g *truncateGateFS) park() {
	g.mu.Lock()
	g.parked = true
	g.releaseCh = make(chan struct{})
	g.mu.Unlock()
}

func (g *truncateGateFS) unpark() {
	g.mu.Lock()
	ch := g.releaseCh
	g.parked = false
	g.releaseCh = nil
	g.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (g *truncateGateFS) Open(name string) (sys.File, error) {
	f, err := g.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &truncateGateFile{File: f, gate: g}, nil
}

type truncateGateFile struct {
	sys.File
	gate *truncateGateFS
}

func (f *truncateGateFile) Truncate(size int64) error {
	f.gate.mu.Lock()
	parked := f.gate.parked
	ch := f.gate.releaseCh
	f.gate.mu.Unlock()
	if parked && ch != nil {
		if f.gate.enteredOnce.CompareAndSwap(false, true) {
			close(f.gate.entered)
		}
		<-ch
	}
	return f.File.Truncate(size)
}

// failInstallMarkerFS wraps a sys.FileStore and injects an error whenever
// install.inprogress is opened while armed.
type failInstallMarkerFS struct {
	sys.FileStore
	failOpen atomic.Bool
}

func (f *failInstallMarkerFS) Open(name string) (sys.File, error) {
	if name == installInProgressMarker && f.failOpen.Load() {
		return nil, errors.New("injected install marker write error")
	}
	return f.FileStore.Open(name)
}

// TestEngineStructuralReleaseWALRequiresDurableInstallMarker checks when
// releaseSharedWALForCatchup can forget a shard.
//
//   - releaseSharedWALForCatchup MUST verify install.inprogress is durably on
//     disk before calling walCoord.ForgetShard.
//   - If needsCatchup is latched while install.inprogress is missing,
//     releaseSharedWALForCatchup creates the durable marker first before
//     forgetting the shard.
//   - If writing install.inprogress fails (or no coldFS exists to hold a
//     durable marker), releaseSharedWALForCatchup MUST refuse to ForgetShard so
//     the shared WAL remains pinned and crash-restart can never silently replay
//     a truncated WAL prefix.
func TestEngineStructuralReleaseWALRequiresDurableInstallMarker(t *testing.T) {
	ctx := context.Background()

	t.Run("CreatesMissingMarkerBeforeForgetShard", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		rng := sim.NewRand(9101)
		sharedWALFS := sim.NewSimFS(rng)
		coldFSA := sim.NewSimFS(rng)
		coldFSB := sim.NewSimFS(rng)

		sharedWAL, err := wal.Open(sharedWALFS,
			wal.WithClock(clk),
			wal.WithPerShardLSN(true),
			wal.WithSegmentBytes(64<<10),
			wal.WithLZ4(false),
		)
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		coord := wal.NewNodeWALCoordinator(sharedWAL, clk)

		engA, err := New(
			WithClock(clk),
			WithShardID(1),
			WithArenaBytes(8<<20),
			WithMaxRuns(512),
			WithSharedWAL(coord),
			WithColdStore(coldFSA, cold.WithSyncIO(true)),
			WithKeyTTL(testDefaultKeyTTL),
		)
		if err != nil {
			t.Fatalf("New engA: %v", err)
		}
		engB, err := New(
			WithClock(clk),
			WithShardID(2),
			WithArenaBytes(8<<20),
			WithMaxRuns(512),
			WithSharedWAL(coord),
			WithColdStore(coldFSB, cold.WithSyncIO(true)),
			WithKeyTTL(testDefaultKeyTTL),
		)
		if err != nil {
			_ = engA.Close()
			t.Fatalf("New engB: %v", err)
		}

		pad := bytes.Repeat([]byte("M"), 16<<10)
		for i := 0; i < 4; i++ {
			idA := makeDeterministicULID(uint64(400_000 + i))
			if _, err := engA.CreateRecord(ctx, testSimpleCreateReq(idA, fmt.Sprintf("a-%d", i))); err != nil {
				t.Fatalf("engA CreateRecord: %v", err)
			}
			if _, err := engAppendItem(ctx, engA, idA, "s0", pad, 0); err != nil {
				t.Fatalf("engA AppendItem: %v", err)
			}
			idB := makeDeterministicULID(uint64(410_000 + i))
			if _, err := engB.CreateRecord(ctx, testSimpleCreateReq(idB, fmt.Sprintf("b-%d", i))); err != nil {
				t.Fatalf("engB CreateRecord: %v", err)
			}
			if _, err := engAppendItem(ctx, engB, idB, "s0", pad, 0); err != nil {
				t.Fatalf("engB AppendItem: %v", err)
			}
			if err := engB.FlushRun(idB); err != nil {
				t.Fatalf("engB FlushRun: %v", err)
			}
		}
		if err := sharedWAL.SealActiveSegment(); err != nil {
			t.Fatalf("SealActiveSegment: %v", err)
		}

		// Simulate needsCatchup latched with NO install.inprogress on disk
		// (AbortSnapshotInstall writes install.inprogress by default, so remove
		// it afterward to verify ReclaimWAL recreates a missing durable marker).
		engA.AbortSnapshotInstall()
		if err := RemoveInstallMarker(coldFSA); err != nil {
			t.Fatalf("RemoveInstallMarker: %v", err)
		}
		hasBefore, err := HasInstallMarker(coldFSA)
		if err != nil || hasBefore {
			t.Fatalf("expected no marker before ReclaimWAL: has=%v err=%v", hasBefore, err)
		}

		if _, err := engA.ReclaimWAL(0); err != nil {
			t.Fatalf("engA.ReclaimWAL: %v", err)
		}
		if _, err := engB.ReclaimWAL(0); err != nil {
			t.Fatalf("engB.ReclaimWAL: %v", err)
		}

		// Marker MUST have been created on disk before ForgetShard ran.
		hasAfter, err := HasInstallMarker(coldFSA)
		if err != nil || !hasAfter {
			t.Fatalf("expected durable install marker created before ForgetShard: has=%v err=%v", hasAfter, err)
		}
		if !sharedWAL.IsShardForgotten(1) {
			t.Fatal("expected shard 1 to be forgotten once durable install marker is on disk")
		}
		// Write a fresh record on shard B to open a new active segment so the
		// sealed segment can be reclaimed.
		idBNext := makeDeterministicULID(419_999)
		if _, err := engB.CreateRecord(ctx, testSimpleCreateReq(idBNext, "b-next")); err != nil {
			t.Fatalf("engB CreateRecord next: %v", err)
		}
		reclaimed, err := coord.Reclaim(0)
		if err != nil {
			t.Fatalf("coord.Reclaim: %v", err)
		}
		if reclaimed == 0 {
			t.Fatal("expected sealed WAL segment to reclaim after marker was durably written")
		}

		// Crash-restart engA: durable install.inprogress MUST force NeedsCatchup()==true.
		_ = engA.Close()
		_ = engB.Close()
		_ = coord.Close()

		sharedWAL2, err := wal.Open(sharedWALFS,
			wal.WithClock(clk),
			wal.WithPerShardLSN(true),
			wal.WithSegmentBytes(64<<10),
			wal.WithLZ4(false),
		)
		if err != nil {
			t.Fatalf("reopen wal: %v", err)
		}
		coord2 := wal.NewNodeWALCoordinator(sharedWAL2, clk)
		defer func() { _ = coord2.Close() }()

		engARestart, err := New(
			WithClock(clk),
			WithShardID(1),
			WithArenaBytes(8<<20),
			WithMaxRuns(512),
			WithSharedWAL(coord2),
			WithColdStore(coldFSA, cold.WithSyncIO(true)),
			WithKeyTTL(testDefaultKeyTTL),
		)
		if err != nil {
			t.Fatalf("reopen engA: %v", err)
		}
		defer func() { _ = engARestart.Close() }()
		if !engARestart.NeedsCatchup() {
			t.Fatal("reopened engA must report NeedsCatchup()==true via durable install.inprogress marker")
		}
	})

	t.Run("RefusesForgetShardWhenMarkerWriteFails", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		rng := sim.NewRand(9102)
		sharedWALFS := sim.NewSimFS(rng)
		baseColdFSA := sim.NewSimFS(rng)
		failColdFSA := &failInstallMarkerFS{FileStore: baseColdFSA}
		coldFSB := sim.NewSimFS(rng)

		sharedWAL, err := wal.Open(sharedWALFS,
			wal.WithClock(clk),
			wal.WithPerShardLSN(true),
			wal.WithSegmentBytes(64<<10),
			wal.WithLZ4(false),
		)
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		coord := wal.NewNodeWALCoordinator(sharedWAL, clk)
		defer func() { _ = coord.Close() }()

		engA, err := New(
			WithClock(clk),
			WithShardID(1),
			WithArenaBytes(8<<20),
			WithMaxRuns(512),
			WithSharedWAL(coord),
			WithColdStore(failColdFSA, cold.WithSyncIO(true)),
			WithKeyTTL(testDefaultKeyTTL),
		)
		if err != nil {
			t.Fatalf("New engA: %v", err)
		}
		defer func() { _ = engA.Close() }()

		engB, err := New(
			WithClock(clk),
			WithShardID(2),
			WithArenaBytes(8<<20),
			WithMaxRuns(512),
			WithSharedWAL(coord),
			WithColdStore(coldFSB, cold.WithSyncIO(true)),
			WithKeyTTL(testDefaultKeyTTL),
		)
		if err != nil {
			t.Fatalf("New engB: %v", err)
		}
		defer func() { _ = engB.Close() }()

		pad := bytes.Repeat([]byte("F"), 16<<10)
		for i := 0; i < 4; i++ {
			idA := makeDeterministicULID(uint64(420_000 + i))
			if _, err := engA.CreateRecord(ctx, testSimpleCreateReq(idA, fmt.Sprintf("a-%d", i))); err != nil {
				t.Fatalf("engA CreateRecord: %v", err)
			}
			if _, err := engAppendItem(ctx, engA, idA, "s0", pad, 0); err != nil {
				t.Fatalf("engA AppendItem: %v", err)
			}
			idB := makeDeterministicULID(uint64(430_000 + i))
			if _, err := engB.CreateRecord(ctx, testSimpleCreateReq(idB, fmt.Sprintf("b-%d", i))); err != nil {
				t.Fatalf("engB CreateRecord: %v", err)
			}
			if _, err := engAppendItem(ctx, engB, idB, "s0", pad, 0); err != nil {
				t.Fatalf("engB AppendItem: %v", err)
			}
			if err := engB.FlushRun(idB); err != nil {
				t.Fatalf("engB FlushRun: %v", err)
			}
		}
		if err := sharedWAL.SealActiveSegment(); err != nil {
			t.Fatalf("SealActiveSegment: %v", err)
		}
		// Write one more record on B so a new active segment exists.
		idBNext := makeDeterministicULID(439_999)
		if _, err := engB.CreateRecord(ctx, testSimpleCreateReq(idBNext, "b-next")); err != nil {
			t.Fatalf("engB CreateRecord next: %v", err)
		}

		// Latch needsCatchup with no marker on disk, then arm marker write failure.
		engA.AbortSnapshotInstall()
		if err := RemoveInstallMarker(baseColdFSA); err != nil {
			t.Fatalf("RemoveInstallMarker: %v", err)
		}
		failColdFSA.failOpen.Store(true)

		if _, err := engA.ReclaimWAL(0); err != nil {
			t.Fatalf("engA.ReclaimWAL: %v", err)
		}
		engA.runMaintenanceOnce()
		if _, err := engB.ReclaimWAL(0); err != nil {
			t.Fatalf("engB.ReclaimWAL: %v", err)
		}

		// Shard 1 MUST NOT be forgotten and WAL MUST remain pinned!
		if sharedWAL.IsShardForgotten(1) {
			t.Fatal("shard 1 must NOT be forgotten when install.inprogress cannot be persisted")
		}
		if _, reg := coord.EffectiveSafeLSN(1); !reg {
			t.Fatal("shard 1 must remain registered in walCoord when install marker write fails")
		}
		reclaimedWhileFailed, err := coord.Reclaim(0)
		if err != nil {
			t.Fatalf("coord.Reclaim while marker write fails: %v", err)
		}
		if reclaimedWhileFailed != 0 {
			t.Fatalf("expected 0 WAL segments reclaimed while marker write fails, got %d", reclaimedWhileFailed)
		}

		// Once marker I/O recovers, ReclaimWAL creates the durable marker and forgets shard 1.
		failColdFSA.failOpen.Store(false)
		if _, err := engA.ReclaimWAL(0); err != nil {
			t.Fatalf("engA.ReclaimWAL after recovery: %v", err)
		}
		hasAfter, err := HasInstallMarker(baseColdFSA)
		if err != nil || !hasAfter {
			t.Fatalf("expected install marker created once I/O recovers: has=%v err=%v", hasAfter, err)
		}
		if !sharedWAL.IsShardForgotten(1) {
			t.Fatal("expected shard 1 forgotten once install marker is durably written")
		}
		reclaimedAfter, err := coord.Reclaim(0)
		if err != nil {
			t.Fatalf("coord.Reclaim after recovery: %v", err)
		}
		if reclaimedAfter == 0 {
			t.Fatal("expected sealed segment reclaimed once durable marker exists")
		}
	})

	t.Run("WALOnlyEngineWithoutColdFSNeverForgetsWAL", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
		rng := sim.NewRand(9103)
		sharedWALFS := sim.NewSimFS(rng)
		sharedWAL, err := wal.Open(sharedWALFS,
			wal.WithClock(clk),
			wal.WithPerShardLSN(true),
			wal.WithSegmentBytes(64<<10),
			wal.WithLZ4(false),
		)
		if err != nil {
			t.Fatalf("wal.Open: %v", err)
		}
		coord := wal.NewNodeWALCoordinator(sharedWAL, clk)
		defer func() { _ = coord.Close() }()

		engNoCold, err := New(
			WithClock(clk),
			WithShardID(1),
			WithArenaBytes(8<<20),
			WithMaxRuns(512),
			WithSharedWAL(coord),
			WithKeyTTL(testDefaultKeyTTL),
		)
		if err != nil {
			t.Fatalf("New engNoCold: %v", err)
		}
		defer func() { _ = engNoCold.Close() }()

		id := makeDeterministicULID(440_001)
		if _, err := engNoCold.CreateRecord(ctx, testSimpleCreateReq(id, "no-cold")); err != nil {
			t.Fatalf("CreateRecord: %v", err)
		}
		if err := sharedWAL.SealActiveSegment(); err != nil {
			t.Fatalf("SealActiveSegment: %v", err)
		}

		engNoCold.AbortSnapshotInstall()
		if _, err := engNoCold.ReclaimWAL(0); err != nil {
			t.Fatalf("ReclaimWAL: %v", err)
		}
		if sharedWAL.IsShardForgotten(1) {
			t.Fatal("WAL-only engine without durable marker FS must never ForgetShard")
		}
	})
}
