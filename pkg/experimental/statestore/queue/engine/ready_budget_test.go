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
//   - Scope/L1 config note: MaxEntriesPerScope=0 and MaxEntriesPerL1=0 here to
//     isolate pure shard-level elastic borrowing for 1M distinct key queues on
//     1 function. In multi-tenant production (MaxEntriesPerScope=2,500,
//     MaxEntriesPerL1=10,000), a single L4 function is capped at 2,500 while
//     multi-function/multi-tenant shards elastically borrow up to TotalEntries.
//   - Note: cluster/memlimit.go:641 queue arena division is separate and
//     untouched in Phase 4.2.
//   - 63 hubs remain idle (hoarding 0 credits) while 1 active hub receives
//     1,000,000 distinct runnable key queues on 1 L4 function and elastically
//     borrows up to 100% of TotalEntries (500,000 vs rigid 1/64 = 7,812).
//   - During active wake-up reclamation of idle hubs while the borrower is
//     actively claiming and refilling concurrently, measures both:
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

	// Measure borrower SelectNext latency while the borrower actively claims
	// and refills concurrently during idle-shard wake-up reclamation.
	var (
		stopBorrower atomic.Bool
		selectDone   = make(chan []time.Duration, 1)
	)
	go func() {
		samples := make([]time.Duration, 0, 8192)
		refillKey := uint64(totalQueues + 1)
		for !stopBorrower.Load() {
			t0 := time.Now()
			ptr, _, _, _, ok := active.SelectNext(nowMS+1_000, 0)
			dt := time.Since(t0)
			if ok {
				samples = append(samples, dt)
				active.OnPointerEmpty(ptr)
				active.OnPointerReady(makeBudgetTestPtr(1, 1, refillKey), nowMS-int64(refillKey%10_000), 1)
				refillKey++
			}
		}
		selectDone <- samples
	}()

	// Wait briefly so the active borrower claim+refill loop is running before wake-up.
	time.Sleep(2 * time.Millisecond)

	// Wake up 16 idle shards sequentially while borrower is claiming + refilling
	// and time each shard from initial wake to reaching its guaranteed floor.
	const wakeShards = 16
	wakeTimes := make([]time.Duration, 0, wakeShards)
	for s := 1; s <= wakeShards; s++ {
		woken := hubs[s]
		startWake := time.Now()
		woken.OnPointerReady(makeBudgetTestPtr(uint64(s+1), uint64(s+1), 1), nowMS, 1)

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

	stopBorrower.Store(true)
	selectSamples := <-selectDone
	require.NotEmpty(t, selectSamples, "borrower must serve SelectNext during reclamation")

	selP50 := percentileDuration(selectSamples, 0.50)
	selP99 := percentileDuration(selectSamples, 0.99)
	selMax := percentileDuration(selectSamples, 1.00)
	wakeP50 := percentileDuration(wakeTimes, 0.50)
	wakeP99 := percentileDuration(wakeTimes, 0.99)
	wakeMax := percentileDuration(wakeTimes, 1.00)

	afterStats := budget.Stats()
	t.Logf("64-shard 1M-queue elastic ReadyHub (TotalEntries=%d, PerHubFloor=%d, ReclaimBatch=%d, "+
		"MaxEntriesPerScope=0/MaxEntriesPerL1=0 pure single-fn elastic test; multi-tenant defaults 2500/10000): "+
		"borrowed=%d vs rigid_1/64=%d (%.1fx); active borrower (claim+refill) SelectNext samples=%d p50=%v p99=%v max=%v; "+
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
	require.Zero(t, budget.fairNeedCount.Load())
}

// BenchmarkElasticReadyHub64Shards1MQueues benchmarks the Plan 015 Track 4.2
// 64-shard / 63-idle / 1M-distinct-key-queues workload under concurrent active
// borrower claim+refill load (TotalEntries=500,000, PerHubFloor=256,
// ChunkSize=64, ReclaimBatch=64, MaxEntriesPerScope=0, MaxEntriesPerL1=0 for
// pure single-function elastic borrowing vs multi-tenant 2,500/10,000 caps;
// cluster/memlimit.go:641 queue arena division is separate and untouched).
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
		nextRefillKey    = uint64(totalQueues + 1)
	)

	b.ResetTimer()
	for iter := 0; iter < b.N; iter++ {
		wokenIdx := 1 + (iter % (numShards - 1))
		woken := hubs[wokenIdx]

		// Ensure active hub holds full capacity before each wake measurement.
		for k := uint64(1); active.BudgetGranted() < int64(totalEntries) && k <= uint64(perHubFloor*4); k++ {
			active.OnPointerReady(makeBudgetTestPtr(1, 1, nextRefillKey), nowMS-20_000, 1)
			nextRefillKey++
		}

		var stopSel atomic.Bool
		selCh := make(chan []time.Duration, 1)
		startRefill := nextRefillKey
		nextRefillKey += 100_000
		go func(refillKey uint64) {
			samples := make([]time.Duration, 0, 512)
			for !stopSel.Load() {
				t0 := time.Now()
				ptr, _, _, _, ok := active.SelectNext(nowMS+1_000, 0)
				dt := time.Since(t0)
				if ok {
					samples = append(samples, dt)
					active.OnPointerEmpty(ptr)
					active.OnPointerReady(makeBudgetTestPtr(1, 1, refillKey), nowMS-int64(refillKey%10_000), 1)
					refillKey++
				}
			}
			selCh <- samples
		}(startRefill)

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
	b.ReportMetric(float64(percentileDuration(allSelectSamples, 0.99).Nanoseconds())/1000.0, "borrower_select_p99_us")
	b.ReportMetric(float64(percentileDuration(allWakeTimes, 0.50).Microseconds()), "woken_time_to_floor_p50_us")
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

		// Mount 3 more idle hubs while h0 is full: strictly lazy floors perform
		// zero eager evictions until those hubs actually receive demand.
		others := make([]*ReadyHub, 3)
		for i := range others {
			others[i] = NewReadyHubWithOptions(ReadyHubOptions{Clock: clk, Budget: b})
			defer others[i].Close()
		}
		require.Equal(t, int64(50), b.EffectiveFloor())
		require.Equal(t, 200, h0.Len(), "idle late-mounted hubs must not eagerly evict h0")
		for i, h := range others {
			require.Zero(t, h.BudgetGranted(), "idle late-mounted hub %d must hold 0 credits", i+1)
			// First arrival triggers lazy reclamation of clamped floor (50).
			h.OnPointerReady(makeBudgetTestPtr(uint64(i+2), uint64(i+2), 1), nowMS, 1)
			require.Eventually(t, func() bool {
				return h.BudgetGranted() >= 50
			}, 2*time.Second, time.Millisecond)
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
	b.EnsureFloor(hubC)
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

	// Refill borrower to 200, then test panicking wakeSink on borrower during
	// Register of a pre-filled hub (reclaimIntoInFlight).
	for k := uint64(1001); k <= 1050; k++ {
		hubBorrower.OnPointerReady(makeBudgetTestPtr(1, 1, k), nowMS-int64(k), 1)
	}
	require.Equal(t, totalEntries, hubBorrower.Len())
	hubBorrower.SetWakeSink(func(int) { panic("injected register reclaim wakeSink panic") })
	hubLate := NewReadyHubWithOptions(ReadyHubOptions{Clock: clk})
	for k := uint64(1); k <= 30; k++ {
		hubLate.OnPointerReady(makeBudgetTestPtr(9, 9, k), nowMS, 1)
	}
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

// TestElasticReadyHubFairShareTwoActiveShards verifies P1-1:
// 64 hubs mounted on TotalEntries=100,000, PerHubFloor=256. Hub 0 fills to
// 100,000 while 63 hubs are idle. Then Hub 0 and Hub 1 both claim and refill
// at equal rates for 200 rounds. Hub 1 must converge to fair share (>= 40,000,
// not pinned at 256) and Hub 0 must drop proportionally (<= 60,000).
func TestElasticReadyHubFairShareTwoActiveShards(t *testing.T) {
	const (
		numShards    = 64
		totalEntries = 100_000
		perHubFloor  = 256
		rounds       = 200
		claimPerRnd  = 128
		refillPerRnd = 512
	)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	nowMS := clk.NowMS()

	budget := NewElasticReadyHubBudget(ElasticReadyHubBudgetConfig{
		TotalEntries: totalEntries,
		PerHubFloor:  perHubFloor,
		ChunkSize:    DefaultReadyHubBudgetChunk,
		ReclaimBatch: DefaultReadyHubBudgetReclaimBatch,
	})
	defer budget.Close()

	hubs := make([]*ReadyHub, numShards)
	for i := range numShards {
		hubs[i] = NewReadyHubWithOptions(ReadyHubOptions{
			Clock:  clk,
			Budget: budget,
		})
		defer hubs[i].Close()
	}

	// Phase 1: Hub 0 fills 100% of TotalEntries while 63 hubs remain idle.
	hub0 := hubs[0]
	hub1 := hubs[1]
	for k := uint64(1); k <= totalEntries; k++ {
		hub0.OnPointerReady(makeBudgetTestPtr(1, 1, k), nowMS+int64(k), 1)
	}
	require.Equal(t, totalEntries, hub0.Len())
	require.Equal(t, int64(totalEntries), hub0.BudgetGranted())

	// Phase 2: Hub 0 and Hub 1 both claim and refill at equal rates across 200 rounds.
	nextKey0 := uint64(totalEntries + 1)
	nextKey1 := uint64(1)
	for r := 0; r < rounds; r++ {
		for range claimPerRnd {
			if ptr, _, _, _, ok := hub0.SelectNext(nowMS+1_000_000, 0); ok {
				hub0.OnPointerEmpty(ptr)
			}
			if ptr, _, _, _, ok := hub1.SelectNext(nowMS+1_000_000, 0); ok {
				hub1.OnPointerEmpty(ptr)
			}
		}
		for range refillPerRnd {
			hub0.OnPointerReady(makeBudgetTestPtr(1, 1, nextKey0), nowMS+int64(nextKey0), 1)
			nextKey0++
			hub1.OnPointerReady(makeBudgetTestPtr(2, 2, nextKey1), nowMS+int64(nextKey1), 1)
			nextKey1++
		}
		if hub1.BudgetGranted() < 45_000 {
			time.Sleep(200 * time.Microsecond)
		}
	}

	t.Logf("Fair-share convergence after %d equal claim/refill rounds (TotalEntries=%d): "+
		"hub0 len=%d granted=%d, hub1 len=%d granted=%d, fairShare=%d, reclaims=%d reclaimed_entries=%d",
		rounds, totalEntries,
		hub0.Len(), hub0.BudgetGranted(),
		hub1.Len(), hub1.BudgetGranted(),
		budget.FairShare(), budget.Stats().Reclaims, budget.Stats().ReclaimedEntries)

	require.GreaterOrEqual(t, hub1.Len(), 40_000, "hub1 must converge to fair share (>= 40,000), not stay pinned at floor 256")
	require.LessOrEqual(t, hub0.Len(), 60_000, "hub0 must drop proportionally (<= 60,000)")
	require.NoError(t, hub0.VerifyInvariants())
	require.NoError(t, hub1.VerifyInvariants())

	st := budget.Stats()
	require.Equal(t, int64(totalEntries), st.GrantedEntries+st.FreeEntries)
}

// TestElasticReadyHubMountRecoveryNeverOverrunsNodeBudget verifies P1-2:
// 8 hubs/shards each recovering/syncing 50,000 entries into a 50,000-entry
// node budget must never exceed TotalEntries in combined residency and must
// distribute entries fairly rather than letting the last shard evict the node.
func TestElasticReadyHubMountRecoveryNeverOverrunsNodeBudget(t *testing.T) {
	const (
		numShards       = 8
		totalEntries    = 50_000
		entriesPerShard = 50_000
		perHubFloor     = 256
	)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	nowMS := clk.NowMS()

	t.Run("budget_attached_before_recovery_sync", func(t *testing.T) {
		budget := NewElasticReadyHubBudget(ElasticReadyHubBudgetConfig{
			TotalEntries: totalEntries,
			PerHubFloor:  perHubFloor,
			ChunkSize:    DefaultReadyHubBudgetChunk,
			ReclaimBatch: DefaultReadyHubBudgetReclaimBatch,
		})
		defer budget.Close()

		hubs := make([]*ReadyHub, numShards)
		for i := range numShards {
			hubs[i] = NewReadyHubWithOptions(ReadyHubOptions{
				Clock:  clk,
				Budget: budget,
			})
			defer hubs[i].Close()
		}

		var peakUsed atomic.Int64
		var stopMonitor atomic.Bool
		monDone := make(chan struct{})
		go func() {
			defer close(monDone)
			for !stopMonitor.Load() {
				var sum int64
				for _, h := range hubs {
					sum += h.entryCount.Load()
				}
				for prev := peakUsed.Load(); sum > prev; prev = peakUsed.Load() {
					if peakUsed.CompareAndSwap(prev, sum) {
						break
					}
				}
				runtime.Gosched()
			}
		}()

		var wg sync.WaitGroup
		for i := range numShards {
			h := hubs[i]
			sid := uint64(i + 1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				evs := make([]queue.ReadyEvent, entriesPerShard)
				for k := range entriesPerShard {
					evs[k] = queue.ReadyEvent{
						Kind:    queue.ReadyEventReady,
						Pointer: makeBudgetTestPtr(sid, sid, uint64(k+1)),
						MinAtMS: nowMS + int64(k),
						Count:   1,
					}
				}
				h.SyncReady(evs)
			}()
		}
		wg.Wait()
		stopMonitor.Store(true)
		<-monDone

		var totalLen int
		minLen := totalEntries
		maxLen := 0
		for i, h := range hubs {
			l := h.Len()
			totalLen += l
			if l < minLen {
				minLen = l
			}
			if l > maxLen {
				maxLen = l
			}
			require.NoError(t, h.VerifyInvariants(), "hub %d invariants", i)
		}
		t.Logf("8-shard concurrent 50k recovery into 50k budget: peak_residency=%d, final_total=%d, min_shard=%d, max_shard=%d",
			peakUsed.Load(), totalLen, minLen, maxLen)
		require.LessOrEqual(t, peakUsed.Load(), int64(totalEntries), "peak total residency must never exceed TotalEntries")
		require.LessOrEqual(t, totalLen, totalEntries)
		require.Less(t, maxLen, totalEntries, "no single shard should monopolize 100% of recovered budget")
		st := budget.Stats()
		require.Equal(t, int64(totalEntries), st.GrantedEntries+st.FreeEntries)
	})

	t.Run("prefilled_register_capped_at_floor", func(t *testing.T) {
		budget := NewElasticReadyHubBudget(ElasticReadyHubBudgetConfig{
			TotalEntries: 10_000,
			PerHubFloor:  256,
			ChunkSize:    64,
			ReclaimBatch: 64,
		})
		defer budget.Close()

		hub0 := NewReadyHubWithOptions(ReadyHubOptions{Clock: clk, Budget: budget})
		defer hub0.Close()
		for k := uint64(1); k <= 10_000; k++ {
			hub0.OnPointerReady(makeBudgetTestPtr(1, 1, k), nowMS+int64(k), 1)
		}
		require.Equal(t, 10_000, hub0.Len())

		// Register a pre-filled hub with 10,000 entries: Register must reclaim at
		// most effectiveFloor (256) from hub0 and clamp the new hub itself to 256.
		prefilled := NewReadyHubWithOptions(ReadyHubOptions{Clock: clk})
		defer prefilled.Close()
		for k := uint64(1); k <= 10_000; k++ {
			prefilled.OnPointerReady(makeBudgetTestPtr(2, 2, k), nowMS+int64(k), 1)
		}
		budget.Register(prefilled)

		require.Equal(t, 256, prefilled.Len(), "pre-filled Register must clamp new hub to effectiveFloor rather than evicting the node")
		require.Equal(t, 10_000-256, hub0.Len(), "existing hub must lose at most effectiveFloor entries")
		require.NoError(t, hub0.VerifyInvariants())
		require.NoError(t, prefilled.VerifyInvariants())
	})
}

// TestElasticReadyHubNodeWideL1CapPreventsCrossShardStarvation verifies P2-1:
// 64 hubs mounted on TotalEntries=500,000, MaxEntriesPerL1=10,000. Tenant 1
// floods all 64 hubs -> total Tenant 1 entries across ALL 64 hubs must stay
// <= 10,000, and Tenant 2 on hub 63 must admit 300/300 entries.
func TestElasticReadyHubNodeWideL1CapPreventsCrossShardStarvation(t *testing.T) {
	const (
		numShards       = 64
		totalEntries    = DefaultReadyHubMaxEntries      // 500,000
		maxEntriesPerL1 = DefaultReadyHubMaxEntriesPerL1 // 10,000
		tenant2Entries  = 300
	)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	nowMS := clk.NowMS()

	budget := NewElasticReadyHubBudget(ElasticReadyHubBudgetConfig{
		TotalEntries:    totalEntries,
		PerHubFloor:     DefaultReadyHubBudgetPerHubFloor,
		MaxEntriesPerL1: maxEntriesPerL1,
		ChunkSize:       DefaultReadyHubBudgetChunk,
		ReclaimBatch:    DefaultReadyHubBudgetReclaimBatch,
	})
	defer budget.Close()

	hubs := make([]*ReadyHub, numShards)
	for i := range numShards {
		hubs[i] = NewReadyHubWithOptions(ReadyHubOptions{
			Clock:           clk,
			Budget:          budget,
			MaxEntriesPerL1: maxEntriesPerL1,
		})
	}

	// Tenant 1 floods 1,000 entries per hub across all 64 hubs (64,000 attempted).
	for i := range numShards {
		for k := uint64(1); k <= 1000; k++ {
			hubs[i].OnPointerReady(makeBudgetTestPtr(1, uint64(i+1), k), nowMS+int64(k), 1)
		}
	}

	var totalTenant1 int
	for i := range numShards {
		totalTenant1 += hubs[i].Len()
		require.NoError(t, hubs[i].VerifyInvariants())
	}
	var t1ID [16]byte
	binary.BigEndian.PutUint64(t1ID[8:], 1)
	require.LessOrEqual(t, totalTenant1, maxEntriesPerL1,
		"total Tenant 1 entries across all 64 hubs must be capped at node-wide MaxEntriesPerL1 (%d)", maxEntriesPerL1)
	require.Equal(t, int64(totalTenant1), budget.L1Count(t1ID))

	// Tenant 2 on hub 63 must admit 300/300 entries with zero starvation.
	hub63 := hubs[numShards-1]
	before63 := hub63.Len()
	for k := uint64(1); k <= tenant2Entries; k++ {
		hub63.OnPointerReady(makeBudgetTestPtr(2, 64, k), nowMS+int64(k), 1)
	}
	var t2ID [16]byte
	binary.BigEndian.PutUint64(t2ID[8:], 2)
	require.Equal(t, int64(tenant2Entries), budget.L1Count(t2ID), "Tenant 2 must admit 300/300 entries on hub 63")
	require.Equal(t, before63+tenant2Entries, hub63.Len())
	require.NoError(t, hub63.VerifyInvariants())

	// Close all hubs and verify L1 counters and credits return cleanly to 0 / TotalEntries.
	for _, h := range hubs {
		h.Close()
	}
	require.Zero(t, budget.L1Count(t1ID))
	require.Zero(t, budget.L1Count(t2ID))
	st := budget.Stats()
	require.Zero(t, st.GrantedEntries)
	require.Equal(t, int64(totalEntries), st.FreeEntries)
}

// TestElasticReadyHubLazyFloorOnIdleMountZeroEvictions verifies P2-2:
// Hub 0 fills TotalEntries, then 32 idle hubs call Register -> 0 entries are
// evicted from Hub 0 (Hub 0 retains TotalEntries), and the instant idle Hub 1
// receives work it promptly acquires its guaranteed floor.
func TestElasticReadyHubLazyFloorOnIdleMountZeroEvictions(t *testing.T) {
	const (
		totalEntries = 10_000
		perHubFloor  = 64
		idleMounts   = 32
	)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	nowMS := clk.NowMS()

	budget := NewElasticReadyHubBudget(ElasticReadyHubBudgetConfig{
		TotalEntries: totalEntries,
		PerHubFloor:  perHubFloor,
		ChunkSize:    32,
		ReclaimBatch: 32,
	})
	defer budget.Close()

	hub0 := NewReadyHubWithOptions(ReadyHubOptions{Clock: clk, Budget: budget})
	defer hub0.Close()
	for k := uint64(1); k <= totalEntries; k++ {
		hub0.OnPointerReady(makeBudgetTestPtr(1, 1, k), nowMS+int64(k), 1)
	}
	require.Equal(t, totalEntries, hub0.Len())
	require.Equal(t, int64(totalEntries), hub0.BudgetGranted())

	// Mount 32 idle hubs after Hub 0 filled TotalEntries.
	idleHubs := make([]*ReadyHub, idleMounts)
	for i := range idleMounts {
		idleHubs[i] = NewReadyHubWithOptions(ReadyHubOptions{Clock: clk, Budget: budget})
		defer idleHubs[i].Close()
	}

	// Zero eager evictions and zero credit hoarding by idle hubs.
	require.Equal(t, totalEntries, hub0.Len(), "mounting 32 idle hubs must evict 0 entries from hub0")
	require.Equal(t, int64(totalEntries), hub0.BudgetGranted())
	require.Zero(t, budget.Stats().Reclaims, "mounting idle hubs must trigger 0 reclaims")
	for i, h := range idleHubs {
		require.Zero(t, h.BudgetGranted(), "idle hub %d must hold 0 credits", i)
	}

	// The instant idle hub 0 actually receives work, it gets its guaranteed floor.
	woken := idleHubs[0]
	woken.OnPointerReady(makeBudgetTestPtr(2, 2, 1), nowMS, 1)
	require.Eventually(t, func() bool {
		return woken.BudgetGranted() >= perHubFloor
	}, 2*time.Second, time.Millisecond)
	for k := uint64(1); k <= perHubFloor; k++ {
		woken.OnPointerReady(makeBudgetTestPtr(2, 2, k), nowMS+int64(k), 1)
	}
	require.Equal(t, perHubFloor, woken.Len())
	require.Equal(t, totalEntries-perHubFloor, hub0.Len())
	require.NoError(t, hub0.VerifyInvariants())
	require.NoError(t, woken.VerifyInvariants())
}

// TestElasticReadyHubReclaimEvictsHeavyTenantBeforeSmallTenant verifies that
// tenant-aware victim selection during elastic reclamation evicts from the
// heaviest L1 tenant on a borrower hub before touching a small/quiet tenant on
// that same hub (even when the small tenant has later/newer due timestamps).
func TestElasticReadyHubReclaimEvictsHeavyTenantBeforeSmallTenant(t *testing.T) {
	const (
		totalEntries = 5010
		heavyEntries = 5000
		smallEntries = 10
		perHubFloor  = 256
	)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	nowMS := clk.NowMS()

	for _, withL1Cap := range []bool{true, false} {
		name := "without_l1_cap"
		maxL1 := 0
		if withL1Cap {
			name = "with_l1_cap"
			maxL1 = 5000
		}
		t.Run(name, func(t *testing.T) {
			budget := NewElasticReadyHubBudget(ElasticReadyHubBudgetConfig{
				TotalEntries:    totalEntries,
				PerHubFloor:     perHubFloor,
				MaxEntriesPerL1: maxL1,
				ChunkSize:       64,
				ReclaimBatch:    64,
			})
			defer budget.Close()

			hub0 := NewReadyHubWithOptions(ReadyHubOptions{
				Clock:           clk,
				Budget:          budget,
				MaxEntriesPerL1: maxL1,
			})
			hub1 := NewReadyHubWithOptions(ReadyHubOptions{
				Clock:           clk,
				Budget:          budget,
				MaxEntriesPerL1: maxL1,
			})
			defer hub0.Close()
			defer hub1.Close()

			// Heavy tenant L1=1 has 5,000 older entries; small tenant L1=2 has
			// 10 newer (later minAtMS) entries that global max-heap eviction
			// would normally target first.
			for k := uint64(1); k <= heavyEntries; k++ {
				hub0.OnPointerReady(makeBudgetTestPtr(1, 1, k), nowMS-10_000+int64(k), 1)
			}
			for k := uint64(1); k <= smallEntries; k++ {
				hub0.OnPointerReady(makeBudgetTestPtr(2, 2, k), nowMS+5_000+int64(k), 1)
			}
			require.Equal(t, totalEntries, hub0.Len())

			// Wake hub1 and reclaim its guaranteed floor (256) from hub0.
			require.Equal(t, int64(perHubFloor), budget.EnsureFloor(hub1))
			require.Equal(t, totalEntries-perHubFloor, hub0.Len())
			require.NoError(t, hub0.VerifyInvariants())

			// Drain hub0 and verify ALL 10 small tenant entries survived while
			// all 256 evictions came from the heavy tenant.
			var heavyL1, smallL1 [16]byte
			binary.BigEndian.PutUint64(heavyL1[8:], 1)
			binary.BigEndian.PutUint64(smallL1[8:], 2)
			var heavySurvived, smallSurvived int
			for {
				ptr, _, _, _, ok := hub0.SelectNext(nowMS+100_000, 0)
				if !ok {
					break
				}
				switch ptr.Scope.L1 {
				case heavyL1:
					heavySurvived++
				case smallL1:
					smallSurvived++
				default:
					t.Fatalf("unexpected tenant %x", ptr.Scope.L1)
				}
				hub0.OnPointerEmpty(ptr)
			}
			require.Equal(t, smallEntries, smallSurvived, "small tenant entries must survive reclamation")
			require.Equal(t, heavyEntries-perHubFloor, heavySurvived, "reclamation must evict from heavy tenant first")
		})
	}
}

// TestElasticReadyHubReclaimStrictSubMillisecondWithHighL1AndDeferred verifies
// P1-1 + P1-2: with 10,000 distinct L1 tenants plus deferred entries on a
// borrower hub, ReclaimBatch=64 uses the O(1)/O(log |L1|) l1CountHeap and
// O(1) deferred-before-claimable selection (zero linear scans), evicting from
// the heavy tenant first in sub-millisecond/low-millisecond time.
func TestElasticReadyHubReclaimStrictSubMillisecondWithHighL1AndDeferred(t *testing.T) {
	const (
		quietTenants = 10_000
		heavyEntries = 1_000
		deferredCnt  = 1_000
		totalEntries = quietTenants + heavyEntries + deferredCnt
		reclaimBatch = 64
	)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	nowMS := clk.NowMS()

	for _, withL1Cap := range []bool{true, false} {
		name := "without_l1_cap"
		maxL1 := 0
		if withL1Cap {
			name = "with_l1_cap"
			maxL1 = 2000
		}
		t.Run(name, func(t *testing.T) {
			budget := NewElasticReadyHubBudget(ElasticReadyHubBudgetConfig{
				TotalEntries:    totalEntries,
				PerHubFloor:     64,
				MaxEntriesPerL1: maxL1,
				ChunkSize:       64,
				ReclaimBatch:    reclaimBatch,
			})
			defer budget.Close()

			hub := NewReadyHubWithOptions(ReadyHubOptions{
				Clock:           clk,
				Budget:          budget,
				MaxEntriesPerL1: maxL1,
			})
			defer hub.Close()

			// 10,000 quiet L1 tenants (1 entry each).
			for i := uint64(1); i <= quietTenants; i++ {
				hub.OnPointerReady(makeBudgetTestPtr(i+10, i+10, 1), nowMS+5_000, 1)
			}
			// Heavy L1=1 with 1,000 selectable entries (older timestamps) + 1,000 deferred entries.
			for k := uint64(1); k <= heavyEntries; k++ {
				hub.OnPointerReady(makeBudgetTestPtr(1, 1, k), nowMS-5_000+int64(k), 1)
			}
			for k := uint64(1); k <= deferredCnt; k++ {
				hub.OnReadyEvent(queue.ReadyEvent{
					Kind:                    queue.ReadyEventReady,
					Pointer:                 makeBudgetTestPtr(1, 1, heavyEntries+k),
					MinAtMS:                 nowMS - 1_000 + int64(k),
					Count:                   1,
					AwaitingConfirm:         true,
					ProvisionalLeaseUntilMS: nowMS + 60_000 + int64(k),
				})
			}
			require.Equal(t, totalEntries, hub.Len())

			start := time.Now()
			reclaimed := budget.ReclaimFor(reclaimBatch)
			elapsed := time.Since(start)
			t.Logf("%s: ReclaimFor(%d) across %d distinct L1 tenants + %d deferred took %v",
				name, reclaimBatch, quietTenants+1, deferredCnt, elapsed)

			require.Equal(t, int64(reclaimBatch), reclaimed)
			require.Less(t, elapsed, 10*time.Millisecond, "reclamation must be O(batch log N), never O(|L1|) or O(|deferred|)")
			require.Equal(t, totalEntries-reclaimBatch, hub.Len())

			// All 64 evictions must have come from heavy tenant L1=1's deferred entries,
			// preserving 100% of the 10,000 quiet tenants.
			hub.mu.Lock()
			var heavyL1 [16]byte
			binary.BigEndian.PutUint64(heavyL1[8:], 1)
			heavyLeft := hub.l1TotalCount[l1GroupKey{id: heavyL1}]
			quietCount := len(hub.l1TotalCount) - 1
			hub.mu.Unlock()
			require.Equal(t, heavyEntries+deferredCnt-reclaimBatch, heavyLeft)
			require.Equal(t, quietTenants, quietCount, "all 10,000 quiet tenants must survive untouched")
			require.NoError(t, hub.VerifyInvariants())
		})
	}
}

// TestElasticReadyHubFairShareReboundsAfterHubsDrain verifies P1-3:
// TotalEntries=1200, PerHubFloor=256. 4 hubs fill to 300 each (fairShare=300).
// 2 hubs drain to 0 (activeHubs drops 4 -> 2, fairShare rebounds 300 -> 600).
// Hub A grabs all 600 freed credits (A=900, free=0). Hub B (at 300) bursts and
// must converge to ~600 rather than staying starved at the stale fairShare 300.
func TestElasticReadyHubFairShareReboundsAfterHubsDrain(t *testing.T) {
	const (
		totalEntries = 1200
		perHubFloor  = 256
	)
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	nowMS := clk.NowMS()

	budget := NewElasticReadyHubBudget(ElasticReadyHubBudgetConfig{
		TotalEntries: totalEntries,
		PerHubFloor:  perHubFloor,
		ChunkSize:    30, // exact divisor of 300 so each of 4 hubs holds exactly 300 credits
		ReclaimBatch: 30,
	})
	defer budget.Close()

	hubs := make([]*ReadyHub, 4)
	for i := range 4 {
		hubs[i] = NewReadyHubWithOptions(ReadyHubOptions{Clock: clk, Budget: budget})
		defer hubs[i].Close()
	}

	// All 4 hubs fill to 300 entries each.
	for i, h := range hubs {
		for k := uint64(1); k <= 300; k++ {
			h.OnPointerReady(makeBudgetTestPtr(uint64(i+1), uint64(i+1), k), nowMS+int64(k), 1)
		}
	}
	require.Equal(t, int64(4), budget.activeHubs.Load())
	require.Equal(t, int64(300), budget.FairShare())

	// Hubs C and D drain back to 0 -> activeHubs drops 4 -> 2, fairShare rebounds 300 -> 600!
	hubs[2].SyncReady(nil)
	hubs[3].SyncReady(nil)
	require.Equal(t, int64(2), budget.activeHubs.Load())
	require.Equal(t, int64(600), budget.FairShare())

	// Hub A grabs all 600 freed credits (A=900, free=0).
	hubA, hubB := hubs[0], hubs[1]
	for k := uint64(301); k <= 900; k++ {
		hubA.OnPointerReady(makeBudgetTestPtr(1, 1, k), nowMS+int64(k), 1)
	}
	require.Equal(t, 900, hubA.Len())
	require.Zero(t, budget.Stats().FreeEntries)

	// Hub B (currently at 300) bursts: must trigger fair-share reclamation up to ~600!
	nextB := uint64(301)
	require.Eventually(t, func() bool {
		for range 64 {
			hubB.OnPointerReady(makeBudgetTestPtr(2, 2, nextB), nowMS+int64(nextB), 1)
			nextB++
		}
		return hubB.Len() >= 550 && hubA.Len() <= 650
	}, 3*time.Second, 2*time.Millisecond, "hubB must rebound to fair share ~600 after hubs C and D drained (got B=%d A=%d)", hubB.Len(), hubA.Len())

	require.NoError(t, hubA.VerifyInvariants())
	require.NoError(t, hubB.VerifyInvariants())
}

// TestElasticReadyHubL1CountsGCUnderNonSaturatedAndUnboundedLoad verifies P2:
// ephemeral L1 counters in b.l1Counts are swept off ReadyHub.mu after draining
// even when TotalEntries is never saturated, and when TotalEntries == 0 with
// MaxEntriesPerL1 > 0.
func TestElasticReadyHubL1CountsGCUnderNonSaturatedAndUnboundedLoad(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	nowMS := clk.NowMS()

	for _, totalEntries := range []int{100_000, 0} {
		name := "non_saturated_bounded"
		if totalEntries == 0 {
			name = "unbounded_total_with_l1_cap"
		}
		t.Run(name, func(t *testing.T) {
			b := NewElasticReadyHubBudget(ElasticReadyHubBudgetConfig{
				TotalEntries:    totalEntries,
				MaxEntriesPerL1: 100,
			})
			defer b.Close()

			h := NewReadyHubWithOptions(ReadyHubOptions{Clock: clk, Budget: b})
			defer h.Close()

			// Churn 2,048 ephemeral L1 tenants (2 * readyHubBudgetL1GCThreshold,
			// well below TotalEntries saturation).
			const ephemeralTenants = 2 * readyHubBudgetL1GCThreshold
			for i := uint64(1); i <= ephemeralTenants; i++ {
				p := makeBudgetTestPtr(i, i, 1)
				h.OnPointerReady(p, nowMS, 1)
				h.OnPointerEmpty(p)
			}

			require.Eventually(t, func() bool {
				return b.l1MapLen() < readyHubBudgetL1GCThreshold
			}, 2*time.Second, 2*time.Millisecond,
				"zero L1 counters must stay bounded below GC threshold after %d ephemeral tenants drain (remaining=%d)",
				ephemeralTenants, b.l1MapLen())
			require.NoError(t, h.VerifyInvariants())
		})
	}
}
