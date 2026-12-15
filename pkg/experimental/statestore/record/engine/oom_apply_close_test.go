package engine

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// TestOOMFollowerApplySingleSizeClassExhaustedBelowHighWaterMark verifies Case A:
// when a follower with a cold store has total slab DRAM usage well below the
// 75% highWaterMark, but all arena slabs are pinned to other size classes (0
// free slabs), applying a record that needs a new size class triggers a
// pressure flush, frees a slab, and succeeds without stalling.
func TestOOMFollowerApplySingleSizeClassExhaustedBelowHighWaterMark(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_500_000, 0))
	primary, recs := newCapturingPrimary(t, 61, clk, 6101, 64<<20)

	walFS := sim.NewSimFS(sim.NewRand(6102))
	coldFS := sim.NewSimFS(sim.NewRand(6103))
	openFollower := func() *Engine {
		eng, err := New(
			WithShardID(61),
			WithClock(clk),
			WithWALStore(walFS),
			WithColdStore(coldFS, cold.WithSyncIO(true)),
			WithCommitTracking(true),
			WithHighWaterMark(0.75),
			WithKeyTTL(time.Hour),
			// 2 slabs (8 MiB): highWaterMark is 6 MiB.
			WithArenaBytes(8<<20),
		)
		require.NoError(t, err)
		return eng
	}

	follower := openFollower()
	defer func() { _ = follower.Close() }()
	_, _, _, err := follower.Fence()
	require.NoError(t, err)
	follower.UnfenceFollower(1)

	// Run 0 occupies 1 chunk in Class 0 (4 KB) + 1 chunk in Class 1 (16 KB) =>
	// both 4 MiB slabs are assigned (Slab 0 -> Class 0, Slab 1 -> Class 1),
	// leaving 0 free slabs while total allocated bytes (~20 KB) is < 1% of 8 MiB.
	id0 := makeFenceTestRunID(61000)
	step12K := bytes.Repeat([]byte("a"), 12<<10)
	_, err = primary.CreateRecord(ctx, makeFenceTestCreateState(id0, "oom-c0"))
	require.NoError(t, err)
	_, err = primary.AppendItem(ctx, record.AppendItemReq{
		ID:     id0,
		ItemID: "s-12k",
		Data:   step12K,
	})
	require.NoError(t, err)

	batch1 := recs()
	require.NoError(t, follower.ApplyReplicatedWithCommit(batch1, batch1[len(batch1)-1].LSN))
	require.Equal(t, batch1[len(batch1)-1].LSN, follower.AppliedLSN())
	st := follower.SlabStats()
	require.Equal(t, 0, st.FreeSlabs, "both slabs must be assigned to Class 0 and Class 1")
	require.Less(t, st.AllocatedBytes, int64(float64(8<<20)*0.75), "total usage must be well below 75% highWaterMark")

	// Run 1 needs a Class 2 (64 KB) chunk. With 0 free slabs and <1% overall
	// utilization, apply hits ErrOutOfMemory unless FlushForPressure flushes
	// hot runs when a size class is exhausted.
	id1 := makeFenceTestRunID(61001)
	step40K := bytes.Repeat([]byte("b"), 40<<10)
	_, err = primary.CreateRecord(ctx, makeFenceTestCreateState(id1, "oom-c2"))
	require.NoError(t, err)
	_, err = primary.AppendItem(ctx, record.AppendItemReq{
		ID:     id1,
		ItemID: "s-40k",
		Data:   step40K,
	})
	require.NoError(t, err)

	all := recs()
	batch2 := all[len(batch1):]
	lastLSN := all[len(all)-1].LSN
	require.NoError(t, follower.ApplyReplicatedWithCommit(batch2, lastLSN))

	// Must apply promptly without stalling or latching unhealthy/catchup.
	require.Eventually(t, func() bool {
		clk.Advance(10 * time.Millisecond)
		return follower.AppliedLSN() == lastLSN
	}, 2*time.Second, 2*time.Millisecond,
		"follower stalled on single-class OOM below 75%%: applied=%d committed=%d unhealthy=%v catchup=%v",
		follower.AppliedLSN(), follower.CommittedLSN(), follower.UnhealthyError(), follower.NeedsCatchup())

	require.NoError(t, follower.UnhealthyError())
	require.False(t, follower.NeedsCatchup())
	require.False(t, follower.Runtime().ApplyStalled())

	// Verify both runs are readable with intact payloads.
	sec0, err := follower.LoadSections(ctx, id0, record.SectionItems)
	require.NoError(t, err)
	require.Equal(t, step12K, sec0.Items["s-12k"])

	sec1, err := follower.LoadSections(ctx, id1, record.SectionItems)
	require.NoError(t, err)
	require.Equal(t, step40K, sec1.Items["s-40k"])

	// Close and reopen in the same 8 MiB arena to verify restart replay also
	// handles single-class exhaustion below 75% cleanly.
	require.NoError(t, follower.Close())
	reopened := openFollower()
	defer func() { _ = reopened.Close() }()
	require.NoError(t, reopened.UnhealthyError())
	require.False(t, reopened.NeedsCatchup())
	sec1After, err := reopened.LoadSections(ctx, id1, record.SectionItems)
	require.NoError(t, err)
	require.Equal(t, step40K, sec1After.Items["s-40k"])
}

// TestOOMFollowerApplyUnflushableFailsClosedAndLatchesCatchup verifies Case B:
// when follower apply hits ErrOutOfMemory that cannot be resolved by flushing
// (either no cold store or a record whose required size classes cannot fit in
// the arena even after flushing), follower apply does not retry forever: it
// latches UnhealthyError + NeedsCatchup, fences the shard, and wakes waiters.
func TestOOMFollowerApplyUnflushableFailsClosedAndLatchesCatchup(t *testing.T) {
	t.Run("NoColdStore", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_600_000, 0))
		primary, recs := newCapturingPrimary(t, 62, clk, 6201, 64<<20)

		follower, err := New(
			WithShardID(62),
			WithClock(clk),
			WithWALStore(sim.NewSimFS(sim.NewRand(6202))),
			WithCommitTracking(true),
			WithKeyTTL(time.Hour),
			// Single 4 MiB slab, no cold store.
			WithArenaBytes(4<<20),
		)
		require.NoError(t, err)
		defer func() { _ = follower.Close() }()
		_, _, _, err = follower.Fence()
		require.NoError(t, err)
		follower.UnfenceFollower(1)

		id0 := makeFenceTestRunID(62000)
		_, err = primary.CreateRecord(ctx, makeFenceTestCreateState(id0, "nocold-0"))
		require.NoError(t, err)
		// Needs Class 1 (16 KB) while the only slab is occupied by Class 0.
		_, err = primary.AppendItem(ctx, record.AppendItemReq{
			ID:     id0,
			ItemID: "s-12k",
			Data:   bytes.Repeat([]byte("x"), 12<<10),
		})
		require.NoError(t, err)

		all := recs()
		lastLSN := all[len(all)-1].LSN
		healthCh := follower.Runtime().HealthCh()
		fenceCh := follower.Runtime().FenceCh()

		// ApplyReplicatedWithCommit may return nil on initial transient failure
		// (background applier then hits the bounded retry cap) or return the
		// fatal error directly.
		_ = follower.ApplyReplicatedWithCommit(all, lastLSN)

		require.Eventually(t, func() bool {
			clk.Advance(100 * time.Millisecond)
			return follower.UnhealthyError() != nil && follower.NeedsCatchup()
		}, 2*time.Second, 2*time.Millisecond,
			"unflushable OOM without cold store must latch UnhealthyError and NeedsCatchup instead of spinning forever")

		require.ErrorIs(t, follower.UnhealthyError(), ErrOutOfMemory)
		require.True(t, follower.NeedsCatchup())
		require.True(t, follower.IsFenced())

		select {
		case <-healthCh:
		case <-time.After(time.Second):
			t.Fatal("HealthCh waiter was not woken on unrecoverable OOM")
		}
		select {
		case <-fenceCh:
		case <-time.After(time.Second):
			t.Fatal("FenceCh waiter was not woken on unrecoverable OOM")
		}
	})

	t.Run("WithColdStoreUnresolvableSingleSlab", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_610_000, 0))
		primary, recs := newCapturingPrimary(t, 63, clk, 6301, 64<<20)

		follower, err := New(
			WithShardID(63),
			WithClock(clk),
			WithWALStore(sim.NewSimFS(sim.NewRand(6302))),
			WithColdStore(sim.NewSimFS(sim.NewRand(6303)), cold.WithSyncIO(true)),
			WithCommitTracking(true),
			WithKeyTTL(time.Hour),
			// Single 4 MiB slab: a run cannot hold a Class 0 HeadChunk AND a
			// Class 1 step chunk simultaneously even after flushing to cold.
			WithArenaBytes(4<<20),
		)
		require.NoError(t, err)
		defer func() { _ = follower.Close() }()
		_, _, _, err = follower.Fence()
		require.NoError(t, err)
		follower.UnfenceFollower(1)

		id0 := makeFenceTestRunID(63000)
		_, err = primary.CreateRecord(ctx, makeFenceTestCreateState(id0, "cold-1slab"))
		require.NoError(t, err)
		_, err = primary.AppendItem(ctx, record.AppendItemReq{
			ID:     id0,
			ItemID: "s-12k",
			Data:   bytes.Repeat([]byte("y"), 12<<10),
		})
		require.NoError(t, err)

		all := recs()
		lastLSN := all[len(all)-1].LSN
		healthCh := follower.Runtime().HealthCh()
		fenceCh := follower.Runtime().FenceCh()

		_ = follower.ApplyReplicatedWithCommit(all, lastLSN)

		require.Eventually(t, func() bool {
			clk.Advance(100 * time.Millisecond)
			return follower.UnhealthyError() != nil && follower.NeedsCatchup()
		}, 2*time.Second, 2*time.Millisecond,
			"unresolvable OOM with cold store must fail closed and latch UnhealthyError + NeedsCatchup")

		require.ErrorIs(t, follower.UnhealthyError(), ErrOutOfMemory)
		require.True(t, follower.NeedsCatchup())
		require.True(t, follower.IsFenced())

		select {
		case <-healthCh:
		case <-time.After(time.Second):
			t.Fatal("HealthCh waiter was not woken")
		}
		select {
		case <-fenceCh:
		case <-time.After(time.Second):
			t.Fatal("FenceCh waiter was not woken")
		}
	})
}

// TestCloseDoesNotHangWhileFollowerApplyRetries verifies that Engine.Close
// returns promptly (< 1s) even when follower apply is continuously retrying
// (both via injected retryable error and via OOM) and background maintenance /
// DrainApply is actively waiting for apply to drain.
func TestCloseDoesNotHangWhileFollowerApplyRetries(t *testing.T) {
	t.Run("InjectedRetryableErrorWithMaintenanceAndDrain", func(t *testing.T) {
		ctx := context.Background()
		primary, recs := newCapturingPrimary(t, 64, sim.NewSimClock(time.Unix(1_766_700_000, 0)), 6401, 16<<20)

		follower, err := New(
			WithShardID(64),
			WithWALStore(sim.NewSimFS(sim.NewRand(6402))),
			WithColdStore(sim.NewSimFS(sim.NewRand(6403)), cold.WithSyncIO(true)),
			WithCommitTracking(true),
			WithKeyTTL(time.Hour),
			WithArenaBytes(8<<20),
			WithBackgroundMaintenance(5*time.Millisecond),
		)
		require.NoError(t, err)
		_, _, _, err = follower.Fence()
		require.NoError(t, err)
		follower.UnfenceFollower(1)

		id0 := makeFenceTestRunID(64000)
		_, err = primary.CreateRecord(ctx, makeFenceTestCreateState(id0, "close-retry"))
		require.NoError(t, err)
		all := recs()
		lastLSN := all[len(all)-1].LSN

		var hookHits atomic.Int32
		follower.SetApplyHookForTest(func(wal.Record) error {
			hookHits.Add(1)
			return ErrIndexFull // retryable transient error
		})

		require.NoError(t, follower.ApplyReplicatedWithCommit(all, lastLSN))
		// Wait until background maintenance + applier have actively engaged
		// retries (including FlushTombstones -> DrainApply).
		require.Eventually(t, func() bool {
			return hookHits.Load() >= 3
		}, 2*time.Second, 2*time.Millisecond)

		// Also spawn a direct DrainApply(context.Background()) waiter.
		drainDone := make(chan error, 1)
		go func() {
			drainDone <- follower.Runtime().DrainApply(context.Background())
		}()
		time.Sleep(15 * time.Millisecond)

		closeDone := make(chan error, 1)
		go func() {
			closeDone <- follower.Close()
		}()

		select {
		case cerr := <-closeDone:
			require.NoError(t, cerr)
		case <-time.After(time.Second):
			t.Fatal("Engine.Close hung while follower apply was retrying")
		}

		select {
		case derr := <-drainDone:
			require.ErrorIs(t, derr, shard.ErrClosed)
		case <-time.After(time.Second):
			t.Fatal("DrainApply hung after Engine.Close")
		}
	})

	t.Run("OOMApplyWithFrozenSimClockAndMaintenance", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_710_000, 0))
		primary, recs := newCapturingPrimary(t, 65, clk, 6501, 16<<20)

		follower, err := New(
			WithShardID(65),
			WithClock(clk),
			WithWALStore(sim.NewSimFS(sim.NewRand(6502))),
			WithColdStore(sim.NewSimFS(sim.NewRand(6503)), cold.WithSyncIO(true)),
			WithCommitTracking(true),
			WithKeyTTL(time.Hour),
			WithArenaBytes(4<<20),
			WithBackgroundMaintenance(5*time.Millisecond),
		)
		require.NoError(t, err)
		_, _, _, err = follower.Fence()
		require.NoError(t, err)
		follower.UnfenceFollower(1)

		id0 := makeFenceTestRunID(65000)
		_, err = primary.CreateRecord(ctx, makeFenceTestCreateState(id0, "close-oom"))
		require.NoError(t, err)
		_, err = primary.AppendItem(ctx, record.AppendItemReq{
			ID:     id0,
			ItemID: "s-12k",
			Data:   bytes.Repeat([]byte("z"), 12<<10),
		})
		require.NoError(t, err)
		all := recs()
		lastLSN := all[len(all)-1].LSN

		// Keep the follower's apply stuck retrying OOM via hook so SimClock is
		// guaranteed to be stopped right while FlushTombstones -> DrainApply is
		// sleeping on the SimClock backoff timer.
		var hookHits atomic.Int32
		follower.SetApplyHookForTest(func(rec wal.Record) error {
			if rec.LSN == lastLSN {
				hookHits.Add(1)
				return ErrOutOfMemory
			}
			return nil
		})

		require.NoError(t, follower.ApplyReplicatedWithCommit(all, lastLSN))
		// Advance SimClock once to fire the maintenance tick into
		// FlushTombstones -> DrainApply, then freeze SimClock completely!
		clk.Advance(10 * time.Millisecond)
		require.Eventually(t, func() bool {
			return hookHits.Load() >= 2
		}, time.Second, time.Millisecond)

		// Also spawn a direct DrainApply(context.Background()) under the frozen SimClock.
		drainDone := make(chan error, 1)
		go func() {
			drainDone <- follower.Runtime().DrainApply(context.Background())
		}()
		time.Sleep(15 * time.Millisecond)

		closeDone := make(chan error, 1)
		go func() {
			closeDone <- follower.Close()
		}()

		select {
		case cerr := <-closeDone:
			require.NoError(t, cerr)
		case <-time.After(time.Second):
			t.Fatal("Engine.Close hung while follower apply was retrying OOM under frozen SimClock")
		}

		select {
		case derr := <-drainDone:
			require.True(t, errors.Is(derr, shard.ErrClosed) || errors.Is(derr, ErrEngineClosed),
				"expected closed error from DrainApply, got %v", derr)
		case <-time.After(time.Second):
			t.Fatal("DrainApply hung under frozen SimClock after Engine.Close")
		}
	})
}

// TestOOMSlabExhaustionDetectorsAndOverflowCapFlush verifies the lock-free
// SlabAllocator exhaustion predicates (HasExhaustedClass, ClassNeedsFlush,
// NeedsPressureFlush) and that FlushForPressure frees slabs even below 75%
// total utilization when either freeSlabs == 0 or MaxOverflowBytes is reached.
func TestOOMSlabExhaustionDetectorsAndOverflowCapFlush(t *testing.T) {
	t.Run("SingleSlabClassExhaustionClearedOnFree", func(t *testing.T) {
		sa, err := NewSlabAllocatorWithConfig(SlabConfig{
			ArenaBytes:       4 << 20, // 1 slab
			MaxOverflowBytes: -1,
		})
		require.NoError(t, err)
		defer func() { _ = sa.Close() }()

		require.False(t, sa.HasExhaustedClass())
		require.False(t, sa.NeedsPressureFlush(0.75))

		h0, _, err := sa.AllocClass(0)
		require.NoError(t, err)
		// Class 0 still has 1023 free chunks in its partial slab; no class has
		// hit OOM yet, so HasExhaustedClass must stay false (avoiding spurious
		// flushing on single-slab arenas).
		require.False(t, sa.HasExhaustedClass())
		require.True(t, sa.ClassNeedsFlush(1), "Class 1 has no partial slab and 0 free slabs")

		// Requesting Class 1 fails with ErrOutOfMemory and marks Class 1 exhausted.
		_, _, err = sa.AllocClass(1)
		require.ErrorIs(t, err, ErrOutOfMemory)
		require.True(t, sa.HasExhaustedClass())
		require.True(t, sa.NeedsPressureFlush(0.75))
		require.NotZero(t, sa.ExhaustedClassMask()&(1<<1))

		// Freeing h0 + draining local caches returns Slab 0 to free pool and clears exhaustion.
		require.NoError(t, sa.Free(h0))
		sa.DrainLocalCaches()
		require.Equal(t, 1, sa.FreeSlabs())
		require.False(t, sa.HasExhaustedClass())
		require.False(t, sa.ClassNeedsFlush(1))

		h1, _, err := sa.AllocClass(1)
		require.NoError(t, err)
		require.NoError(t, sa.Free(h1))
	})

	t.Run("OverflowCapExhaustionBelowHighWaterMark", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_800_000, 0))
		eng, err := New(
			WithShardID(66),
			WithClock(clk),
			WithWALStore(sim.NewSimFS(sim.NewRand(6601))),
			WithColdStore(sim.NewSimFS(sim.NewRand(6602)), cold.WithSyncIO(true)),
			WithHighWaterMark(0.75),
			WithKeyTTL(time.Hour),
			// 4 slabs (16 MiB) with 4 MiB overflow cap (1 overflow slab):
			// 1 overflow slab = 25% of arena << 75% highWaterMark.
			WithArenaBytes(16<<20),
			WithMaxOverflowBytes(4<<20),
		)
		require.NoError(t, err)
		defer func() { _ = eng.Close() }()

		// Run 0 holds a 2 MiB step (Class 5 = 4 MiB overflow slab, hitting the
		// 4 MiB MaxOverflowBytes cap while total arena use is ~25% << 75%).
		id0 := makeFenceTestRunID(66000)
		big2M := bytes.Repeat([]byte("o"), 2<<20)
		_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(id0, "ov-0"))
		require.NoError(t, err)
		_, err = eng.AppendItem(ctx, record.AppendItemReq{
			ID:     id0,
			ItemID: "big-0",
			Data:   big2M,
		})
		require.NoError(t, err)

		// Second 2 MiB step hits ErrOutOfMemory on overflow cap while well below 75%.
		id1 := makeFenceTestRunID(66001)
		_, err = eng.CreateRecord(ctx, makeFenceTestCreateState(id1, "ov-1"))
		require.NoError(t, err)
		_, err = eng.AppendItem(ctx, record.AppendItemReq{
			ID:     id1,
			ItemID: "big-1",
			Data:   big2M,
		})
		require.ErrorIs(t, err, ErrOutOfMemory)
		require.Less(t, eng.SlabStats().AllocatedBytes, int64(float64(16<<20)*0.75))
		require.True(t, eng.alloc.HasExhaustedClass())

		// FlushForPressure must flush Run 0 despite < 75% utilization and unblock Class 5.
		flushed, err := eng.FlushForPressure()
		require.NoError(t, err)
		require.Greater(t, flushed, 0)
		require.False(t, eng.alloc.HasExhaustedClass())

		_, err = eng.AppendItem(ctx, record.AppendItemReq{
			ID:     id1,
			ItemID: "big-1",
			Data:   big2M,
		})
		require.NoError(t, err)
	})

	t.Run("StaleExhaustedClassMaskSelfHealsWhenCapacityAvailable", func(t *testing.T) {
		alloc, err := NewSlabAllocator(8<<20, false)
		require.NoError(t, err)
		defer func() { _ = alloc.Close() }()

		// Simulate an unlocked Or race leaving a stale exhausted bit set even
		// though free slabs are available.
		alloc.exhaustedClassMask.Or(uint32(1) << 2)
		require.False(t, alloc.ClassNeedsFlush(2), "ClassNeedsFlush must self-heal stale bit when free slabs exist")
		require.Zero(t, alloc.ExhaustedClassMask(), "stale bit must be cleared")
		require.False(t, alloc.HasExhaustedClass())
	})
}

type oomColdSyncGate struct {
	sys.FileStore
	mu        sync.Mutex
	armed     bool
	entered   chan struct{}
	enterOnce sync.Once
	release   chan struct{}
}

func newOOMColdSyncGate(base sys.FileStore) *oomColdSyncGate {
	return &oomColdSyncGate{
		FileStore: base,
		entered:   make(chan struct{}),
		release:   make(chan struct{}),
	}
}

func (g *oomColdSyncGate) arm() {
	g.mu.Lock()
	g.armed = true
	g.mu.Unlock()
}

func (g *oomColdSyncGate) unpark() {
	g.mu.Lock()
	g.armed = false
	rel := g.release
	g.mu.Unlock()
	select {
	case <-rel:
	default:
		close(rel)
	}
}

func (g *oomColdSyncGate) Open(name string) (sys.File, error) {
	f, err := g.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &oomColdSyncGateFile{File: f, gate: g}, nil
}

type oomColdSyncGateFile struct {
	sys.File
	gate *oomColdSyncGate
}

func (f *oomColdSyncGateFile) Fdatasync() error {
	f.gate.mu.Lock()
	armed, release := f.gate.armed, f.gate.release
	f.gate.mu.Unlock()
	if armed {
		f.gate.enterOnce.Do(func() { close(f.gate.entered) })
		<-release
	}
	return f.File.Fdatasync()
}

// TestOOMFollowerApplyEscalationGating verifies Decision 1:
//   - An in-flight cold flush during follower apply OOM never prematurely
//     escalates to NeedsCatchup, and apply succeeds once the flush completes.
//   - 4+ empty-spill OOM retries within < 1s monotonic time never prematurely
//     escalate until both empty spills and >= 1s monotonic window have elapsed.
//   - Promotion / primary catch-up (!ReplicaOnly) never escalates to NeedsCatchup.
func TestOOMFollowerApplyEscalationGating(t *testing.T) {
	t.Run("InFlightColdFlushPreventsPrematureEscalation", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
		primary, recs := newCapturingPrimary(t, 67, clk, 6701, 64<<20)

		walFS := sim.NewSimFS(sim.NewRand(6702))
		coldGate := newOOMColdSyncGate(sim.NewSimFS(sim.NewRand(6703)))
		follower, err := New(
			WithShardID(67),
			WithClock(clk),
			WithWALStore(walFS),
			WithColdStore(coldGate, cold.WithSyncIO(true)),
			WithCommitTracking(true),
			WithHighWaterMark(0.75),
			WithKeyTTL(time.Hour),
			// 2 slabs (8 MiB): run 0 occupies Slab 0 (Class 0) + Slab 1 (Class 1).
			WithArenaBytes(8<<20),
		)
		require.NoError(t, err)
		defer func() {
			coldGate.unpark()
			_ = follower.Close()
		}()
		_, _, _, err = follower.Fence()
		require.NoError(t, err)
		follower.UnfenceFollower(1)

		// Replicate id0 occupying both slabs (Class 0 HeadChunk + Class 1 12 KiB step).
		id0 := makeFenceTestRunID(67000)
		_, err = primary.CreateRecord(ctx, makeFenceTestCreateState(id0, "inflight-0"))
		require.NoError(t, err)
		_, err = primary.AppendItem(ctx, record.AppendItemReq{
			ID:     id0,
			ItemID: "s-12k",
			Data:   bytes.Repeat([]byte("f"), 12<<10),
		})
		require.NoError(t, err)

		batch1 := recs()
		require.NoError(t, follower.ApplyReplicatedWithCommit(batch1, batch1[len(batch1)-1].LSN))
		require.Equal(t, batch1[len(batch1)-1].LSN, follower.AppliedLSN())
		require.Equal(t, 0, follower.SlabStats().FreeSlabs)

		// Hold FlushRun(id0) inside cold Fdatasync so id0 stays in TierFlushing
		// with inFlightColdFlushes > 0 and SpillForHeadroom finds 0 other runs.
		coldGate.arm()
		flushErrCh := make(chan error, 1)
		go func() {
			flushErrCh <- follower.FlushRun(id0)
		}()
		select {
		case <-coldGate.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for FlushRun(id0) to enter cold Fdatasync")
		}
		require.Greater(t, follower.inFlightColdFlushes.Load(), int32(0))

		// Replicate id1 as a single CreateRecord needing Class 2 (40 KiB event).
		id1 := makeFenceTestRunID(67001)
		ev40K := bytes.Repeat([]byte("e"), 40<<10)
		req1 := makeFenceTestCreateState(id1, "inflight-1")
		req1.Events = [][]byte{ev40K}
		_, err = primary.CreateRecord(ctx, req1)
		require.NoError(t, err)

		all := recs()
		batch2 := all[len(batch1):]
		lastLSN := all[len(all)-1].LSN
		require.NoError(t, follower.ApplyReplicatedWithCommit(batch2, lastLSN))

		// Drive >= 10 OOM retries over 2 seconds of virtual time while the cold
		// Fdatasync is still in flight. Must NEVER escalate to NeedsCatchup.
		for i := 0; i < 10; i++ {
			clk.Advance(200 * time.Millisecond)
			_, _, stepErr := follower.Runtime().StepApplyUpTo(ctx, lastLSN)
			if stepErr != nil {
				require.ErrorIs(t, stepErr, ErrOutOfMemory)
				require.NotErrorIs(t, stepErr, shard.ErrNeedsCatchup)
			}
			require.NoError(t, follower.UnhealthyError())
			require.False(t, follower.NeedsCatchup())
			require.False(t, follower.IsFenced())
		}

		// Release cold Fdatasync; id0 frees its slabs and id1 must apply cleanly.
		coldGate.unpark()
		select {
		case fErr := <-flushErrCh:
			require.NoError(t, fErr)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for FlushRun(id0) to complete")
		}

		require.Eventually(t, func() bool {
			clk.Advance(25 * time.Millisecond)
			return follower.AppliedLSN() == lastLSN
		}, 2*time.Second, 2*time.Millisecond,
			"follower failed to apply id1 after in-flight cold flush completed: applied=%d committed=%d unhealthy=%v catchup=%v",
			follower.AppliedLSN(), follower.CommittedLSN(), follower.UnhealthyError(), follower.NeedsCatchup())

		require.NoError(t, follower.UnhealthyError())
		require.False(t, follower.NeedsCatchup())
		require.False(t, follower.IsFenced())

		sec1, err := follower.LoadSections(ctx, id1, record.SectionEvents)
		require.NoError(t, err)
		require.Len(t, sec1.Events, 1)
		require.Equal(t, ev40K, sec1.Events[0])
	})

	t.Run("EscalationRequiresEmptySpillsAndMonotonicWindow", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_910_000, 0))
		primary, recs := newCapturingPrimary(t, 68, clk, 6801, 64<<20)

		follower, err := New(
			WithShardID(68),
			WithClock(clk),
			WithWALStore(sim.NewSimFS(sim.NewRand(6802))),
			WithColdStore(sim.NewSimFS(sim.NewRand(6803)), cold.WithSyncIO(true)),
			WithCommitTracking(true),
			WithKeyTTL(time.Hour),
			// Single 4 MiB slab: unresolvable OOM once id0 is flushed to cold.
			WithArenaBytes(4<<20),
		)
		require.NoError(t, err)
		defer func() { _ = follower.Close() }()
		_, _, _, err = follower.Fence()
		require.NoError(t, err)
		follower.UnfenceFollower(1)

		id0 := makeFenceTestRunID(68000)
		_, err = primary.CreateRecord(ctx, makeFenceTestCreateState(id0, "window-0"))
		require.NoError(t, err)
		_, err = primary.AppendItem(ctx, record.AppendItemReq{
			ID:     id0,
			ItemID: "s-12k",
			Data:   bytes.Repeat([]byte("w"), 12<<10),
		})
		require.NoError(t, err)

		all := recs()
		lastLSN := all[len(all)-1].LSN
		require.NoError(t, follower.ApplyReplicatedWithCommit(all, lastLSN))

		// Drive 10 retries over 500ms (< 1s minApplyOOMEscalationWindow).
		// Must hit >= maxApplyOOMRetries empty spills yet NOT escalate early.
		for i := 0; i < 10; i++ {
			clk.Advance(50 * time.Millisecond)
			_, _, _ = follower.Runtime().StepApplyUpTo(ctx, lastLSN)
			require.NoError(t, follower.UnhealthyError(), "premature escalation at step %d (%s)", i, clk.MonoNow())
			require.False(t, follower.NeedsCatchup(), "premature NeedsCatchup at step %d (%s)", i, clk.MonoNow())
		}
		require.GreaterOrEqual(t, follower.applyOOMCount.Load(), maxApplyOOMRetries,
			"expected at least maxApplyOOMRetries empty-spill strikes before 1s floor")

		// Once monotonic clock crosses 1s since first empty-spill OOM, escalation triggers.
		clk.Advance(600 * time.Millisecond)
		require.Eventually(t, func() bool {
			clk.Advance(100 * time.Millisecond)
			_, _, _ = follower.Runtime().StepApplyUpTo(ctx, lastLSN)
			return follower.UnhealthyError() != nil && follower.NeedsCatchup()
		}, 2*time.Second, 2*time.Millisecond)

		require.ErrorIs(t, follower.UnhealthyError(), ErrOutOfMemory)
		require.True(t, follower.NeedsCatchup())
		require.True(t, follower.IsFenced())
	})

	t.Run("PrimaryNeverEscalatesDuringPromotionCatchup", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_920_000, 0))
		primary, recs := newCapturingPrimary(t, 69, clk, 6901, 64<<20)

		node, err := New(
			WithShardID(69),
			WithClock(clk),
			WithWALStore(sim.NewSimFS(sim.NewRand(6902))),
			WithCommitTracking(true),
			WithKeyTTL(time.Hour),
			WithArenaBytes(4<<20),
		)
		require.NoError(t, err)
		defer func() { _ = node.Close() }()
		_, _, _, err = node.Fence()
		require.NoError(t, err)
		node.UnfenceFollower(1)

		id0 := makeFenceTestRunID(69000)
		_, err = primary.CreateRecord(ctx, makeFenceTestCreateState(id0, "promo-0"))
		require.NoError(t, err)
		_, err = primary.AppendItem(ctx, record.AppendItemReq{
			ID:     id0,
			ItemID: "s-12k",
			Data:   bytes.Repeat([]byte("p"), 12<<10),
		})
		require.NoError(t, err)

		all := recs()
		lastLSN := all[len(all)-1].LSN
		require.NoError(t, node.ApplyReplicatedWithCommit(all, lastLSN))

		// Promote to primary (!ReplicaOnly()) while the OOMing record is staged.
		node.Unfence(2)
		require.False(t, node.Runtime().ReplicaOnly())

		// Drive 10 retries across 2s of monotonic time: primary must NEVER
		// escalate to NeedsCatchup or latch UnhealthyError.
		for i := 0; i < 10; i++ {
			clk.Advance(200 * time.Millisecond)
			_, _, stepErr := node.Runtime().StepApplyUpTo(ctx, lastLSN)
			if stepErr != nil {
				require.ErrorIs(t, stepErr, ErrOutOfMemory)
				require.NotErrorIs(t, stepErr, shard.ErrNeedsCatchup)
			}
			require.NoError(t, node.UnhealthyError())
			require.False(t, node.NeedsCatchup())
			require.False(t, node.IsFenced())
		}
	})
}

