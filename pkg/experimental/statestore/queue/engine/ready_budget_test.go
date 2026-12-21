package engine

import (
	"encoding/binary"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

func makeBudgetTestPtr(l1ID, l4ID, keyHash uint64) queue.PointerKey {
	var l1, l4 [16]byte
	binary.BigEndian.PutUint64(l1[8:], l1ID)
	binary.BigEndian.PutUint64(l4[8:], l4ID)
	return queue.PointerKey{
		Scope: queue.ScopePath{
			L1: l1,
			L4: l4,
		},
		BucketVer: 1,
		BucketID:  1,
		KeyHash:   keyHash,
	}
}

func percentileDuration(samples []time.Duration, pct float64) time.Duration {
	if len(samples) == 0 {
		return 0
	}
	sorted := slices.Clone(samples)
	slices.Sort(sorted)
	idx := int(float64(len(sorted)-1) * pct)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// TestElasticReadyHub64Shards1MQueues verifies Plan 015 Track 4.2:
//   - 64 queue shards/hubs mounted on one node-wide ElasticReadyHubBudget
//     (TotalEntries = DefaultReadyHubMaxEntries = 500_000,
//     PerHubFloor  = DefaultReadyHubBudgetPerHubFloor = 256,
//     ChunkSize    = DefaultReadyHubBudgetChunk = 64,
//     ReclaimBatch = DefaultReadyHubBudgetReclaimBatch = 64).
//   - Note: cluster/memlimit.go:641 queue arena division is separate and
//     untouched in Phase 4.2.
//   - 63 hubs remain idle (hoarding 0 credits) while 1 active hub receives
//     1,000,000 distinct runnable key queues on 1 L4 function and elastically
//     borrows up to 100% of TotalEntries (500,000 vs rigid 1/64 = 7,812).
//   - During active wake-up reclamation of idle hubs, measures both:
//     1. Borrower's SelectNext p99 latency under active reclamation, and
//     2. Woken shard's wall-clock time to reach its guaranteed floor.
func TestElasticReadyHub64Shards1MQueues(t *testing.T) {
	const (
		numShards    = 64
		totalEntries = DefaultReadyHubMaxEntries        // 500,000
		perHubFloor  = DefaultReadyHubBudgetPerHubFloor // 256
		chunkSize    = DefaultReadyHubBudgetChunk       // 64
		reclaimBatch = DefaultReadyHubBudgetReclaimBatch
		totalQueues  = 1_000_000
		rigidShare   = totalEntries / numShards // 7,812
	)

	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	nowMS := clk.NowMS()

	budget := NewElasticReadyHubBudget(ElasticReadyHubBudgetConfig{
		TotalEntries: totalEntries,
		PerHubFloor:  perHubFloor,
		ChunkSize:    chunkSize,
		ReclaimBatch: reclaimBatch,
	})
	defer budget.Close()

	hubs := make([]*ReadyHub, numShards)
	for i := range numShards {
		hubs[i] = NewReadyHubWithOptions(ReadyHubOptions{
			Clock:  clk,
			Budget: budget,
		})
	}
	defer func() {
		for _, h := range hubs {
			h.Close()
		}
	}()

	require.Equal(t, int64(perHubFloor), budget.EffectiveFloor())
	for i := range numShards {
		require.Zero(t, hubs[i].BudgetGranted(), "idle hub %d must not hoard credits on startup", i)
	}

	// Push 1,000,000 distinct runnable key queues on 1 function (L1=1, L4=1)
	// into active hub 0 while hubs 1..63 remain idle.
	active := hubs[0]
	for k := uint64(1); k <= totalQueues; k++ {
		// Use descending/mixed timestamps so early entries stay resident while
		// cap eviction also gets exercised across the full 1M key-queue stream.
		minAt := nowMS - int64(k%10_000)
		active.OnPointerReady(makeBudgetTestPtr(1, 1, k), minAt, 1)
	}

	borrowed := active.Len()
	require.Equal(t, totalEntries, borrowed,
		"active shard must borrow full unused node capacity (%d), far above rigid 1/64 (%d)", totalEntries, rigidShare)
	require.Equal(t, int64(totalEntries), active.BudgetGranted())
	require.True(t, active.IsOverflowed())
	require.NoError(t, active.VerifyInvariants())

	st := budget.Stats()
	require.Equal(t, int64(totalEntries), st.UsedEntries)
	require.Equal(t, int64(totalEntries), st.GrantedEntries)
	require.Zero(t, st.FreeEntries)

	// Measure borrower SelectNext latency concurrently while waking idle shards.
	var (
		stopSelect atomic.Bool
		selectDone = make(chan []time.Duration, 1)
	)
	go func() {
		samples := make([]time.Duration, 0, 8192)
		for !stopSelect.Load() {
			t0 := time.Now()
			_, _, _, _, ok := active.SelectNext(nowMS+1_000, 0)
			dt := time.Since(t0)
			if ok {
				samples = append(samples, dt)
			}
		}
		selectDone <- samples
	}()

	// Wait briefly so the SelectNext worker is actively running before wake-up.
	time.Sleep(2 * time.Millisecond)

	// Wake up 16 idle shards sequentially and time each shard's path from
	// initial wake (at 0 credits, node free == 0) to reaching its guaranteed
	// floor of perHubFloor entries.
	const wakeShards = 16
	wakeTimes := make([]time.Duration, 0, wakeShards)
	for s := 1; s <= wakeShards; s++ {
		woken := hubs[s]
		startWake := time.Now()
		// Trigger wake-up through the lock-free TryBorrow hot path.
		woken.OnPointerReady(makeBudgetTestPtr(uint64(s+1), uint64(s+1), 1), nowMS, 1)

		// Wait until background reclamation grants the guaranteed floor, while
		// admitting entries as credits arrive.
		deadline := time.Now().Add(5 * time.Second)
		admitted := woken.Len()
		nextKey := uint64(2)
		for woken.BudgetGranted() < int64(perHubFloor) || woken.Len() < perHubFloor {
			if time.Now().After(deadline) {
				t.Fatalf("woken shard %d timed out reaching floor %d (granted=%d len=%d)",
					s, perHubFloor, woken.BudgetGranted(), woken.Len())
			}
			if int64(woken.Len()) < woken.BudgetGranted() {
				woken.OnPointerReady(makeBudgetTestPtr(uint64(s+1), uint64(s+1), nextKey), nowMS, 1)
				nextKey++
				admitted = woken.Len()
			} else {
				runtime.Gosched()
			}
		}
		wakeDur := time.Since(startWake)
		wakeTimes = append(wakeTimes, wakeDur)
		require.GreaterOrEqual(t, woken.BudgetGranted(), int64(perHubFloor))
		require.GreaterOrEqual(t, admitted, perHubFloor)
	}

	stopSelect.Store(true)
	selectSamples := <-selectDone
	require.NotEmpty(t, selectSamples, "borrower must serve SelectNext during reclamation")

	selP50 := percentileDuration(selectSamples, 0.50)
	selP99 := percentileDuration(selectSamples, 0.99)
	selMax := percentileDuration(selectSamples, 1.00)
	wakeP50 := percentileDuration(wakeTimes, 0.50)
	wakeP99 := percentileDuration(wakeTimes, 0.99)
	wakeMax := percentileDuration(wakeTimes, 1.00)

	afterStats := budget.Stats()
	t.Logf("64-shard 1M-queue elastic ReadyHub (TotalEntries=%d, PerHubFloor=%d, ReclaimBatch=%d): "+
		"borrowed=%d vs rigid_1/64=%d (%.1fx); borrower SelectNext samples=%d p50=%v p99=%v max=%v; "+
		"woken shard time-to-floor (%d shards): p50=%v p99=%v max=%v; reclaims=%d reclaimed_entries=%d",
		totalEntries, perHubFloor, reclaimBatch,
		borrowed, rigidShare, float64(borrowed)/float64(rigidShare),
		len(selectSamples), selP50, selP99, selMax,
		wakeShards, wakeP50, wakeP99, wakeMax,
		afterStats.Reclaims, afterStats.ReclaimedEntries)

	require.Greater(t, afterStats.Reclaims, uint64(0))
	require.GreaterOrEqual(t, afterStats.ReclaimedEntries, uint64(wakeShards*perHubFloor))
	require.Equal(t, int64(totalEntries), afterStats.GrantedEntries+afterStats.FreeEntries)

	for i := range numShards {
		require.NoError(t, hubs[i].VerifyInvariants())
	}

	// Close all hubs and verify exact credit conservation.
	for _, h := range hubs {
		h.Close()
	}
	finalStats := budget.Stats()
	require.Zero(t, finalStats.RegisteredHubs)
	require.Zero(t, finalStats.GrantedEntries)
	require.Zero(t, finalStats.UsedEntries)
	require.Equal(t, int64(totalEntries), finalStats.FreeEntries)
	require.Zero(t, budget.inFlightReclaim.Load())
	require.Zero(t, budget.floorNeedCount.Load())
}

// BenchmarkElasticReadyHub64Shards1MQueues benchmarks the Plan 015 Track 4.2
// 64-shard / 63-idle / 1M-distinct-key-queues workload (TotalEntries=500,000,
// PerHubFloor=256, ChunkSize=64, ReclaimBatch=64; cluster/memlimit.go:641
// queue arena division is separate and untouched in Phase 4.2).
func BenchmarkElasticReadyHub64Shards1MQueues(b *testing.B) {
	const (
		numShards    = 64
		totalEntries = DefaultReadyHubMaxEntries        // 500,000
		perHubFloor  = DefaultReadyHubBudgetPerHubFloor // 256
		chunkSize    = DefaultReadyHubBudgetChunk       // 64
		reclaimBatch = DefaultReadyHubBudgetReclaimBatch
		totalQueues  = 1_000_000
		rigidShare   = totalEntries / numShards
	)

	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	nowMS := clk.NowMS()

	budget := NewElasticReadyHubBudget(ElasticReadyHubBudgetConfig{
		TotalEntries: totalEntries,
		PerHubFloor:  perHubFloor,
		ChunkSize:    chunkSize,
		ReclaimBatch: reclaimBatch,
	})
	defer budget.Close()

	hubs := make([]*ReadyHub, numShards)
	for i := range numShards {
		hubs[i] = NewReadyHubWithOptions(ReadyHubOptions{
			Clock:  clk,
			Budget: budget,
		})
	}
	defer func() {
		for _, h := range hubs {
			h.Close()
		}
	}()

	active := hubs[0]
	for k := uint64(1); k <= totalQueues; k++ {
		active.OnPointerReady(makeBudgetTestPtr(1, 1, k), nowMS-int64(k%10_000), 1)
	}
	borrowed := active.Len()

	var (
		allSelectSamples []time.Duration
		allWakeTimes     []time.Duration
	)

	b.ResetTimer()
	for iter := 0; iter < b.N; iter++ {
		wokenIdx := 1 + (iter % (numShards - 1))
		woken := hubs[wokenIdx]

		// Ensure active hub holds full capacity before each wake measurement.
		for k := uint64(1); active.BudgetGranted() < int64(totalEntries) && k <= uint64(perHubFloor*4); k++ {
			active.OnPointerReady(makeBudgetTestPtr(1, 1, totalQueues+uint64(iter*1000)+k), nowMS-20_000, 1)
		}

		var stopSel atomic.Bool
		selCh := make(chan []time.Duration, 1)
		go func() {
			samples := make([]time.Duration, 0, 512)
			for !stopSel.Load() {
				t0 := time.Now()
				_, _, _, _, ok := active.SelectNext(nowMS+1_000, 0)
				dt := time.Since(t0)
				if ok {
					samples = append(samples, dt)
				}
			}
			selCh <- samples
		}()

		startWake := time.Now()
		woken.OnPointerReady(makeBudgetTestPtr(uint64(wokenIdx+1), uint64(wokenIdx+1), 1), nowMS, 1)
		for key := uint64(2); woken.BudgetGranted() < int64(perHubFloor) || woken.Len() < perHubFloor; {
			if int64(woken.Len()) < woken.BudgetGranted() {
				woken.OnPointerReady(makeBudgetTestPtr(uint64(wokenIdx+1), uint64(wokenIdx+1), key), nowMS, 1)
				key++
			} else {
				runtime.Gosched()
			}
		}
		allWakeTimes = append(allWakeTimes, time.Since(startWake))

		stopSel.Store(true)
		allSelectSamples = append(allSelectSamples, <-selCh...)

		// Drain woken hub back to idle so its credits return for the next iteration.
		woken.SyncReady(nil)
	}
	b.StopTimer()

	b.ReportMetric(float64(borrowed), "borrowed_entries")
	b.ReportMetric(float64(rigidShare), "rigid_1_64_entries")
	b.ReportMetric(float64(percentileDuration(allSelectSamples, 0.99).Microseconds()), "borrower_select_p99_us")
	b.ReportMetric(float64(percentileDuration(allWakeTimes, 0.99).Microseconds()), "woken_time_to_floor_p99_us")
}

// TestElasticReadyHubMultiTenantProtection verifies that a noisy whale tenant
// on shard 0 cannot starve either:
//  1. A small tenant sharing shard 0 (protected by MaxEntriesPerL1), or
//  2. A newly active tenant on idle shard 1 (protected by PerHubFloor +
//     prompt reclamation from shard 0).
func TestElasticReadyHubMultiTenantProtection(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	nowMS := clk.NowMS()

	const (
		totalEntries = 1024
		perHubFloor  = 128
		perL1Cap     = 512
		perScopeCap  = 256
	)
	budget := NewElasticReadyHubBudget(ElasticReadyHubBudgetConfig{
		TotalEntries: totalEntries,
		PerHubFloor:  perHubFloor,
		ChunkSize:    32,
		ReclaimBatch: 32,
	})
	defer budget.Close()

	hub0 := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:              clk,
		Budget:             budget,
		MaxEntriesPerScope: perScopeCap,
		MaxEntriesPerL1:    perL1Cap,
	})
	hub1 := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:              clk,
		Budget:             budget,
		MaxEntriesPerScope: perScopeCap,
		MaxEntriesPerL1:    perL1Cap,
	})
	defer hub0.Close()
	defer hub1.Close()

	// Noisy whale tenant L1=1 floods hub0 across 4 functions (1000 keys each),
	// plus another noisy tenant L1=2 fills the remaining node budget on hub0.
	for fn := uint64(1); fn <= 4; fn++ {
		for k := uint64(1); k <= 250; k++ {
			hub0.OnPointerReady(makeBudgetTestPtr(1, fn, k), nowMS-500+int64(k), 1)
		}
	}
	// Whale L1=1 must be capped at MaxEntriesPerL1 (512), leaving headroom for
	// other tenants on hub0.
	require.Equal(t, perL1Cap, hub0.Len(), "whale L1 must be capped at MaxEntriesPerL1")

	// Small tenant L1=99 arrives on hub0 and must be admitted immediately.
	for k := uint64(1); k <= 16; k++ {
		hub0.OnPointerReady(makeBudgetTestPtr(99, 99, k), nowMS-1000, 1)
	}
	require.Equal(t, perL1Cap+16, hub0.Len())

	// Second noisy tenant L1=2 fills the remainder of hub0 up to TotalEntries (1024).
	for fn := uint64(10); fn <= 14; fn++ {
		for k := uint64(1); k <= 200; k++ {
			hub0.OnPointerReady(makeBudgetTestPtr(2, fn, k), nowMS+int64(k), 1)
		}
	}
	require.Equal(t, totalEntries, hub0.Len())
	require.Zero(t, budget.Stats().FreeEntries)

	// Now tenant L1=777 wakes up on idle hub1. EnsureFloor + hot-path wake-up
	// must promptly reclaim hub1's guaranteed floor (128) from hub0.
	hub1.OnPointerReady(makeBudgetTestPtr(777, 777, 1), nowMS-2000, 1)
	require.Eventually(t, func() bool {
		return hub1.BudgetGranted() >= int64(perHubFloor)
	}, 2*time.Second, time.Millisecond)

	for k := uint64(1); k <= perHubFloor; k++ {
		hub1.OnPointerReady(makeBudgetTestPtr(777, 777, k), nowMS-2000+int64(k), 1)
	}
	require.Equal(t, perHubFloor, hub1.Len(), "newly active tenant on shard 1 must fill its guaranteed floor")

	// Verify small tenant L1=99's urgent entries on hub0 were preserved (since
	// reclamation evicts least-urgent / latest-due entries first).
	ptr, _, _, _, ok := hub0.SelectNext(nowMS+10_000, 0)
	require.True(t, ok)
	require.Equal(t, makeBudgetTestPtr(99, 99, 1).Scope.L1, ptr.Scope.L1,
		"earliest small tenant on hub0 must remain selectable after reclamation")

	require.NoError(t, hub0.VerifyInvariants())
	require.NoError(t, hub1.VerifyInvariants())
}

// TestElasticReadyHubCreditConservationAndUnmountLeak exercises 64 registered
// hubs under high -race concurrency with borrowing, returns, reclamation,
// dynamic registration, and unmounting, asserting exact credit conservation.
func TestElasticReadyHubCreditConservationAndUnmountLeak(t *testing.T) {
	const (
		numShards    = 64
		totalEntries = 4096
		perHubFloor  = 32
	)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	nowMS := clk.NowMS()

	budget := NewElasticReadyHubBudget(ElasticReadyHubBudgetConfig{
		TotalEntries: totalEntries,
		PerHubFloor:  perHubFloor,
		ChunkSize:    16,
		ReclaimBatch: 16,
	})
	defer budget.Close()

	hubs := make([]*ReadyHub, numShards)
	for i := range numShards {
		hubs[i] = NewReadyHubWithOptions(ReadyHubOptions{
			Clock:  clk,
			Budget: budget,
		})
	}

	var wg sync.WaitGroup
	for i := range numShards {
		h := hubs[i]
		shardIdx := uint64(i + 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for step := uint64(1); step <= 400; step++ {
				p := makeBudgetTestPtr(shardIdx, shardIdx, step%160)
				switch step % 5 {
				case 0, 1, 2:
					h.OnPointerReady(p, nowMS+int64(step%50), 1)
				case 3:
					if sel, _, _, _, ok := h.SelectNext(nowMS+1000, 0); ok {
						h.OnPointerEmpty(sel)
					}
				case 4:
					if step%25 == 0 {
						budget.EnsureFloor(h)
					} else {
						h.OnPointerEmpty(p)
					}
				}
			}
		}()
	}

	// Concurrent dynamic register + close churn and ReclaimFor + Stats calls.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 24 {
			tmp := NewReadyHubWithOptions(ReadyHubOptions{
				Clock:  clk,
				Budget: budget,
			})
			for k := uint64(1); k <= 20; k++ {
				tmp.OnPointerReady(makeBudgetTestPtr(900+uint64(i), 900+uint64(i), k), nowMS, 1)
			}
			_ = budget.ReclaimFor(32)
			st := budget.Stats()
			if st.FreeEntries < 0 || st.GrantedEntries < 0 || st.UsedEntries < 0 {
				t.Errorf("negative budget stat observed: %+v", st)
			}
			if i%2 == 0 {
				budget.Unregister(tmp)
				tmp.Close()
			} else {
				tmp.Close()
				budget.Unregister(tmp)
			}
		}
	}()

	wg.Wait()

	for _, h := range hubs {
		require.NoError(t, h.VerifyInvariants())
	}

	// Unregister/close all 64 hubs concurrently and verify exact conservation.
	var closeWG sync.WaitGroup
	for i, h := range hubs {
		closeWG.Add(1)
		go func(idx int, hub *ReadyHub) {
			defer closeWG.Done()
			if idx%2 == 0 {
				hub.Close()
			} else {
				budget.Unregister(hub)
				hub.Close()
			}
		}(i, h)
	}
	closeWG.Wait()

	st := budget.Stats()
	require.Equal(t, int64(totalEntries), st.TotalEntries)
	require.Equal(t, int64(totalEntries), st.FreeEntries, "all credits must return to free pool after unmount")
	require.Zero(t, st.GrantedEntries)
	require.Zero(t, st.UsedEntries)
	require.Zero(t, st.RegisteredHubs)
	require.Zero(t, budget.inFlightReclaim.Load())
	require.Zero(t, budget.floorNeedCount.Load())
}

// TestElasticReadyHubLockrankConcurrent verifies under -tags=lockrank and -race
// that concurrent ReadyHub mutations, SelectNext, SetAllLimits, SyncReady,
// ReclaimFor, EnsureFloor, Stats, Register, and Unregister never violate the
// QueueReadyBudget -> QueueReady lock order.
func TestElasticReadyHubLockrankConcurrent(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	nowMS := clk.NowMS()

	budget := NewElasticReadyHubBudget(ElasticReadyHubBudgetConfig{
		TotalEntries: 512,
		PerHubFloor:  32,
		ChunkSize:    16,
		ReclaimBatch: 16,
	})
	defer budget.Close()

	const nHubs = 12
	hubs := make([]*ReadyHub, nHubs)
	for i := range nHubs {
		hubs[i] = NewReadyHubWithOptions(ReadyHubOptions{
			Clock:  clk,
			Budget: budget,
		})
	}
	defer func() {
		for _, h := range hubs {
			h.Close()
		}
	}()

	var wg sync.WaitGroup
	for i := range nHubs {
		h := hubs[i]
		id := uint64(i + 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for step := uint64(1); step <= 300; step++ {
				h.OnPointerReady(makeBudgetTestPtr(id, id, step%90), nowMS+int64(step%20), 1)
				if step%3 == 0 {
					if sel, _, _, _, ok := h.SelectNext(nowMS+1000, 0); ok {
						h.OnPointerEmpty(sel)
					}
				}
				if step%40 == 0 {
					h.SetAllLimits(512, 128, 256)
				}
				if step%75 == 0 {
					h.SyncReady([]queue.ReadyEvent{{
						Kind:    queue.ReadyEventReady,
						Pointer: makeBudgetTestPtr(id, id, step),
						MinAtMS: nowMS,
						Count:   1,
					}})
				}
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 100 {
			_ = budget.ReclaimFor(32)
			for _, h := range hubs {
				budget.EnsureFloor(h)
			}
			_ = budget.Stats()
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 30 {
			tmp := NewReadyHubWithOptions(ReadyHubOptions{Clock: clk})
			budget.Register(tmp)
			tmp.OnPointerReady(makeBudgetTestPtr(500+uint64(i), 500+uint64(i), 1), nowMS, 1)
			budget.EnsureFloor(tmp)
			budget.Unregister(tmp)
			tmp.Close()
		}
	}()

	wg.Wait()
	for _, h := range hubs {
		require.NoError(t, h.VerifyInvariants())
	}
}

// TestElasticReadyHubTinyAndEdgeCases covers tiny TotalEntries (including 1),
// unbounded budgets (0), automatic PerHubFloor clamping, late registration
// under 100% pressure, and SyncReady(nil) credit release.
func TestElasticReadyHubTinyAndEdgeCases(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	nowMS := clk.NowMS()

	t.Run("total_entries_1", func(t *testing.T) {
		b := NewElasticReadyHubBudget(ElasticReadyHubBudgetConfig{TotalEntries: 1})
		defer b.Close()
		h := NewReadyHubWithOptions(ReadyHubOptions{Clock: clk, Budget: b})
		defer h.Close()

		h.OnPointerReady(makeBudgetTestPtr(1, 1, 1), nowMS+100, 1)
		require.Equal(t, 1, h.Len())
		require.Equal(t, int64(1), h.BudgetGranted())

		// Earlier entry replaces resident entry in-place without losing its single credit.
		h.OnPointerReady(makeBudgetTestPtr(1, 1, 2), nowMS+50, 1)
		require.Equal(t, 1, h.Len())
		require.Equal(t, int64(1), h.BudgetGranted())
		require.NoError(t, h.VerifyInvariants())

		// SyncReady(nil) drains hub and releases the credit back to free.
		h.SyncReady(nil)
		require.Zero(t, h.Len())
		require.Zero(t, h.BudgetGranted())
		require.Equal(t, int64(1), b.Stats().FreeEntries)
	})

	t.Run("floor_auto_clamping_and_late_register", func(t *testing.T) {
		// PerHubFloor=500 with TotalEntries=200 and 4 hubs clamps floor to 50.
		b := NewElasticReadyHubBudget(ElasticReadyHubBudgetConfig{
			TotalEntries: 200,
			PerHubFloor:  500,
			ChunkSize:    16,
			ReclaimBatch: 16,
		})
		defer b.Close()

		h0 := NewReadyHubWithOptions(ReadyHubOptions{Clock: clk, Budget: b})
		defer h0.Close()
		require.Equal(t, int64(200), b.EffectiveFloor())

		// Fill h0 to 100% of TotalEntries.
		for k := uint64(1); k <= 200; k++ {
			h0.OnPointerReady(makeBudgetTestPtr(1, 1, k), nowMS+int64(k), 1)
		}
		require.Equal(t, 200, h0.Len())
		require.Zero(t, b.Stats().FreeEntries)

		// Mount 3 more hubs while h0 is full: each Register immediately reclaims
		// its clamped guaranteed floor from h0.
		others := make([]*ReadyHub, 3)
		for i := range others {
			others[i] = NewReadyHubWithOptions(ReadyHubOptions{Clock: clk, Budget: b})
			defer others[i].Close()
		}
		require.Equal(t, int64(50), b.EffectiveFloor())
		for i, h := range others {
			require.GreaterOrEqual(t, h.BudgetGranted(), int64(50), "late-mounted hub %d must receive its floor", i+1)
			require.NoError(t, h.VerifyInvariants())
		}
		require.NoError(t, h0.VerifyInvariants())
		st := b.Stats()
		require.Equal(t, int64(200), st.GrantedEntries+st.FreeEntries)
	})

	t.Run("unbounded_budget", func(t *testing.T) {
		b := NewElasticReadyHubBudget(ElasticReadyHubBudgetConfig{TotalEntries: 0})
		defer b.Close()
		h := NewReadyHubWithOptions(ReadyHubOptions{Clock: clk, Budget: b})
		defer h.Close()

		for k := uint64(1); k <= 100; k++ {
			h.OnPointerReady(makeBudgetTestPtr(1, 1, k), nowMS, 1)
		}
		require.Equal(t, 100, h.Len())
		require.Zero(t, h.BudgetGranted())
		require.NoError(t, h.VerifyInvariants())
	})
}

// TestElasticReadyHubRegressionReturnCreditsWakesReclaimer verifies P1 #1:
// if ReturnCredits adds credits to b.free after serviceFloorDemand saw 0 free
// and 0 borrowers (e.g. credits were transiently in flight during drain/close),
// ReturnCredits wakes reclaimLoop so waiting below-floor hubs receive their
// floor and floorNeedCount returns to 0.
func TestElasticReadyHubRegressionReturnCreditsWakesReclaimer(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	nowMS := clk.NowMS()

	b := NewElasticReadyHubBudget(ElasticReadyHubBudgetConfig{
		TotalEntries: 100,
		PerHubFloor:  50,
		ChunkSize:    16,
		ReclaimBatch: 16,
	})
	defer b.Close()

	hubA := NewReadyHubWithOptions(ReadyHubOptions{Clock: clk, Budget: b})
	hubB := NewReadyHubWithOptions(ReadyHubOptions{Clock: clk, Budget: b})
	defer hubA.Close()
	defer hubB.Close()

	// Simulate all 100 credits transiently in flight (free == 0, hubA granted == 0)
	// when hubB wakes up and triggers reclaimLoop.
	taken := b.takeFree(100)
	require.Equal(t, int64(100), taken)
	hubB.OnPointerReady(makeBudgetTestPtr(2, 2, 1), nowMS, 1)
	require.Equal(t, int64(1), b.floorNeedCount.Load())

	// Give reclaimLoop a moment to run and go back to sleep on !anyProgress.
	time.Sleep(5 * time.Millisecond)

	// Now return the in-flight credits via ReturnCredits: must wake reclaimLoop
	// so hubB receives its floor (50) and floorNeedCount drops to 0.
	b.ReturnCredits(taken)
	require.Eventually(t, func() bool {
		return hubB.BudgetGranted() >= 50 && b.floorNeedCount.Load() == 0
	}, 2*time.Second, time.Millisecond)

	// Over-floor elastic borrowing by hubA must not be starved.
	for k := uint64(1); k <= 50; k++ {
		hubA.OnPointerReady(makeBudgetTestPtr(1, 1, k), nowMS, 1)
	}
	require.Equal(t, 50, hubA.Len())
	require.NoError(t, hubA.VerifyInvariants())
	require.NoError(t, hubB.VerifyInvariants())
}

// TestElasticReadyHubRegressionConcurrentRegisterUnregister verifies P1 #2:
// concurrent Register(h) and Unregister(h) on open hubs never leave h attached
// while absent from b.hubs, and preserve exact credit conservation.
func TestElasticReadyHubRegressionConcurrentRegisterUnregister(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	nowMS := clk.NowMS()

	const totalEntries = 256
	b := NewElasticReadyHubBudget(ElasticReadyHubBudgetConfig{
		TotalEntries: totalEntries,
		PerHubFloor:  32,
		ChunkSize:    16,
		ReclaimBatch: 16,
	})
	defer b.Close()

	anchor := NewReadyHubWithOptions(ReadyHubOptions{Clock: clk, Budget: b})
	defer anchor.Close()
	for k := uint64(1); k <= totalEntries; k++ {
		anchor.OnPointerReady(makeBudgetTestPtr(1, 1, k), nowMS+int64(k), 1)
	}

	const iters = 60
	for i := range iters {
		h := NewReadyHubWithOptions(ReadyHubOptions{Clock: clk})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			b.Register(h)
		}()
		go func() {
			defer wg.Done()
			runtime.Gosched()
			b.Unregister(h)
		}()
		wg.Wait()

		// Cleanly unregister h (whether it ended up registered or not) and verify
		// neither orphaned hub nor leaked credits remain.
		b.Unregister(h)
		h.Close()
		require.Nil(t, h.Budget(), "iter %d: unregistered hub must not remain attached", i)
		require.Zero(t, h.BudgetGranted(), "iter %d: unregistered hub must hold 0 credits", i)
	}

	anchor.Close()
	st := b.Stats()
	require.Zero(t, st.RegisteredHubs)
	require.Zero(t, st.GrantedEntries)
	require.Equal(t, int64(totalEntries), st.FreeEntries)
	require.Zero(t, b.inFlightReclaim.Load())
	require.Zero(t, b.floorNeedCount.Load())
}

// TestElasticReadyHubRegressionMaxEntriesBelowFloorClearsNeed verifies P1 #3:
// a hub whose local MaxEntries is smaller than EffectiveFloor clears
// budgetNeedsFloor once it reaches MaxEntries (via TryBorrow or SetLimits/
// SetAllLimits), preventing floorNeedCount from stranding elastic borrowers.
func TestElasticReadyHubRegressionMaxEntriesBelowFloorClearsNeed(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	nowMS := clk.NowMS()

	b := NewElasticReadyHubBudget(ElasticReadyHubBudgetConfig{
		TotalEntries: 1000,
		PerHubFloor:  256,
		ChunkSize:    32,
		ReclaimBatch: 32,
	})
	defer b.Close()

	hubA := NewReadyHubWithOptions(ReadyHubOptions{Clock: clk, Budget: b})
	hubB := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:      clk,
		Budget:     b,
		MaxEntries: 100, // strictly below EffectiveFloor (256)
	})
	defer hubA.Close()
	defer hubB.Close()

	// Fill hubA to 1000 so b.free == 0.
	for k := uint64(1); k <= 1000; k++ {
		hubA.OnPointerReady(makeBudgetTestPtr(1, 1, k), nowMS+int64(k), 1)
	}
	require.Equal(t, 1000, hubA.Len())

	// Wake hubB: it can only hold up to MaxEntries (100 < 256). Once it reaches
	// 100 credits, budgetNeedsFloor and floorNeedCount must clear to 0.
	hubB.OnPointerReady(makeBudgetTestPtr(2, 2, 1), nowMS, 1)
	require.Eventually(t, func() bool {
		return hubB.BudgetGranted() == 100 && b.floorNeedCount.Load() == 0
	}, 2*time.Second, time.Millisecond)

	// Also verify lowering MaxEntries via SetLimits when budgetNeedsFloor is set
	// clears floorNeedCount immediately even when slack == 0 and evictedAny == false.
	hubC := NewReadyHubWithOptions(ReadyHubOptions{Clock: clk, Budget: b})
	defer hubC.Close()
	for k := uint64(1); k <= 64; k++ {
		hubC.OnPointerReady(makeBudgetTestPtr(3, 3, k), nowMS, 1)
	}
	hubC.SetLimits(64, 0)
	require.Equal(t, 64, hubC.Len())
	require.Equal(t, int64(64), hubC.BudgetGranted())
	hubC.mu.Lock()
	hubC.markNeedsFloorLocked(b)
	hubC.mu.Unlock()
	require.Equal(t, int64(1), b.floorNeedCount.Load())
	// Exact no-op SetLimits(64, 0) with len == granted == maxEntries (slack == 0).
	hubC.SetLimits(64, 0)
	require.Zero(t, b.floorNeedCount.Load(), "SetLimits matching current granted must clear needsFloor even when slack == 0")

	// Verify hubA can elastically borrow freed credits without starvation.
	hubC.Close()
	hubB.Close()
	for k := uint64(1001); k <= 2000; k++ {
		hubA.OnPointerReady(makeBudgetTestPtr(1, 1, k), nowMS-int64(k), 1)
	}
	require.Equal(t, 1000, hubA.Len(), "elastic borrower must reclaim freed node capacity once floorNeedCount is 0")
	require.NoError(t, hubA.VerifyInvariants())
}

// TestElasticReadyHubRegressionRegisterLowersFloorClearsNeed verifies P1-1:
// when a needy hub's budgetGranted is below EffectiveFloor and a newly
// registered hub lowers EffectiveFloor to <= budgetGranted, Register wakes
// reclaimLoop so floorNeedCount clears promptly and over-floor borrowing resumes.
func TestElasticReadyHubRegressionRegisterLowersFloorClearsNeed(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	nowMS := clk.NowMS()

	// TotalEntries=100, PerHubFloor=100:
	//   1 hub  -> floor 100
	//   2 hubs -> floor 50
	//   3 hubs -> floor 33
	b := NewElasticReadyHubBudget(ElasticReadyHubBudgetConfig{
		TotalEntries: 100,
		PerHubFloor:  100,
		ChunkSize:    16,
		ReclaimBatch: 16,
	})
	defer b.Close()

	hubA := NewReadyHubWithOptions(ReadyHubOptions{Clock: clk, Budget: b})
	hubB := NewReadyHubWithOptions(ReadyHubOptions{Clock: clk, Budget: b})
	defer hubA.Close()
	defer hubB.Close()
	require.Equal(t, int64(50), b.EffectiveFloor())

	// Give hubB 40 credits (below current floor 50) and hold the remaining 60
	// transiently out of free so reclaimLoop sleeps on !anyProgress with hubB
	// still marked budgetNeedsFloor = true (floorNeedCount == 1).
	takenB := b.takeFree(40)
	require.Equal(t, int64(40), takenB)
	b.inFlightReclaim.Add(takenB)
	require.Equal(t, int64(40), b.grantInFlightToHub(hubB, takenB))
	for k := uint64(1); k <= 40; k++ {
		hubB.OnPointerReady(makeBudgetTestPtr(2, 2, k), nowMS, 1)
	}
	takenRest := b.takeFree(60)
	require.Equal(t, int64(60), takenRest)

	// 41st insert on hubB sees free == 0 and curGranted (40) < floor (50).
	hubB.OnPointerReady(makeBudgetTestPtr(2, 2, 41), nowMS, 1)
	require.Equal(t, int64(1), b.floorNeedCount.Load())

	// Let reclaimLoop observe 0 free and 0 borrowers and return to sleep.
	time.Sleep(5 * time.Millisecond)

	// Registering hubC lowers EffectiveFloor from 50 to 33 (<= hubB's 40).
	// Register must wake reclaimLoop so hubB's needsFloor clears promptly.
	hubC := NewReadyHubWithOptions(ReadyHubOptions{Clock: clk, Budget: b})
	defer hubC.Close()
	require.Equal(t, int64(33), b.EffectiveFloor())

	require.Eventually(t, func() bool {
		return b.floorNeedCount.Load() == 0
	}, 2*time.Second, time.Millisecond)

	// Return held credits and verify over-floor borrowing by hubA resumes.
	b.ReturnCredits(takenRest)
	for k := uint64(1); k <= 60; k++ {
		hubA.OnPointerReady(makeBudgetTestPtr(1, 1, k), nowMS, 1)
	}
	require.Equal(t, 60, hubA.Len(), "over-floor borrower must resume borrowing once floorNeedCount clears")
	require.NoError(t, hubA.VerifyInvariants())
	require.NoError(t, hubB.VerifyInvariants())
	require.NoError(t, hubC.VerifyInvariants())
}

// TestElasticReadyHubRegressionWakeSinkPanicConservesCredits verifies P1-2:
// if a registered wakeSink panics during reclamation (reclaimExcessEntries /
// grantBudgetCredits) or during ReadyHub.Close, zero credits leak into
// inFlightReclaim and exact credit conservation still holds after recovery.
func TestElasticReadyHubRegressionWakeSinkPanicConservesCredits(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	nowMS := clk.NowMS()

	const totalEntries = 200
	b := NewElasticReadyHubBudget(ElasticReadyHubBudgetConfig{
		TotalEntries: totalEntries,
		PerHubFloor:  50,
		ChunkSize:    25,
		ReclaimBatch: 25,
	})
	defer b.Close()

	hubBorrower := NewReadyHubWithOptions(ReadyHubOptions{Clock: clk, Budget: b})
	hubTarget := NewReadyHubWithOptions(ReadyHubOptions{Clock: clk, Budget: b})

	for k := uint64(1); k <= totalEntries; k++ {
		hubBorrower.OnPointerReady(makeBudgetTestPtr(1, 1, k), nowMS+int64(k), 1)
	}
	require.Equal(t, totalEntries, hubBorrower.Len())
	require.Zero(t, b.Stats().FreeEntries)

	// 1. Panicking wakeSink on borrower during ReclaimFor (reclaimExcessEntries).
	hubBorrower.SetWakeSink(func(int) { panic("injected borrower wakeSink panic") })
	func() {
		defer func() {
			r := recover()
			require.Equal(t, "injected borrower wakeSink panic", r)
		}()
		_ = b.ReclaimFor(25)
	}()
	hubBorrower.SetWakeSink(nil)
	require.Zero(t, b.inFlightReclaim.Load(), "borrower wakeSink panic must not leak inFlightReclaim")
	st := b.Stats()
	require.Equal(t, int64(totalEntries), st.GrantedEntries+st.FreeEntries)

	// Refill borrower to 200, then test panicking wakeSink on borrower during Register (reclaimIntoInFlight).
	for k := uint64(1001); k <= 1050; k++ {
		hubBorrower.OnPointerReady(makeBudgetTestPtr(1, 1, k), nowMS-int64(k), 1)
	}
	require.Equal(t, totalEntries, hubBorrower.Len())
	hubBorrower.SetWakeSink(func(int) { panic("injected register reclaim wakeSink panic") })
	hubLate := NewReadyHubWithOptions(ReadyHubOptions{Clock: clk})
	func() {
		defer func() {
			r := recover()
			require.Equal(t, "injected register reclaim wakeSink panic", r)
		}()
		b.Register(hubLate)
	}()
	hubBorrower.SetWakeSink(nil)
	b.Unregister(hubLate)
	hubLate.Close()
	require.Zero(t, b.inFlightReclaim.Load(), "Register reclaim wakeSink panic must not leak inFlightReclaim")
	st = b.Stats()
	require.Equal(t, int64(totalEntries), st.GrantedEntries+st.FreeEntries)

	// 2. Panicking wakeSink on target hub during EnsureFloor (grantBudgetCredits).
	// Mark hubTarget overflowed so grantBudgetCredits emits a wake.
	hubTarget.overflowed.Store(true)
	hubTarget.SetWakeSink(func(int) { panic("injected target wakeSink panic") })
	func() {
		defer func() {
			r := recover()
			require.Equal(t, "injected target wakeSink panic", r)
		}()
		_ = b.EnsureFloor(hubTarget)
	}()
	hubTarget.SetWakeSink(nil)
	require.Zero(t, b.inFlightReclaim.Load(), "target wakeSink panic must not leak or duplicate inFlightReclaim")
	st = b.Stats()
	require.Equal(t, int64(totalEntries), st.GrantedEntries+st.FreeEntries)

	// 3. Panicking wakeSink during ReadyHub.Close must still return all credits and unregister.
	hubBorrower.SetWakeSink(func(int) { panic("injected close wakeSink panic") })
	func() {
		defer func() {
			r := recover()
			require.Equal(t, "injected close wakeSink panic", r)
		}()
		hubBorrower.Close()
	}()
	hubTarget.Close()

	st = b.Stats()
	require.Zero(t, st.RegisteredHubs)
	require.Zero(t, st.GrantedEntries)
	require.Zero(t, st.UsedEntries)
	require.Equal(t, int64(totalEntries), st.FreeEntries)
	require.Zero(t, b.inFlightReclaim.Load())
	require.Zero(t, b.floorNeedCount.Load())
}

// TestElasticReadyHubRegressionEmptyZeroGrantClearsNeedsFloor verifies P2-3:
// an empty, non-overflowed hub with budgetGranted == 0 clears budgetNeedsFloor
// when maybeReturnBudgetCreditsLocked runs (e.g. via SyncReady(nil) or
// commitProbeCursors), even though granted == 0.
func TestElasticReadyHubRegressionEmptyZeroGrantClearsNeedsFloor(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	b := NewElasticReadyHubBudget(ElasticReadyHubBudgetConfig{
		TotalEntries: 100,
		PerHubFloor:  50,
		ChunkSize:    16,
		ReclaimBatch: 16,
	})
	defer b.Close()

	hub := NewReadyHubWithOptions(ReadyHubOptions{Clock: clk, Budget: b})
	defer hub.Close()
	require.Zero(t, hub.BudgetGranted())

	hub.mu.Lock()
	hub.markNeedsFloorLocked(b)
	hub.mu.Unlock()
	require.Equal(t, int64(1), b.floorNeedCount.Load())

	// SyncReady(nil) leaves hub empty and !overflowed with granted == 0.
	hub.SyncReady(nil)
	require.Zero(t, hub.BudgetGranted())
	require.Zero(t, b.floorNeedCount.Load(), "empty non-overflowed hub with granted==0 must clear floorNeedCount")
	require.False(t, hub.budgetNeedsFloor.Load())
}
