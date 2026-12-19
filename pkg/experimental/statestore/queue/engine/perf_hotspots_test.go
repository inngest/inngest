package engine

import (
	"context"
	"encoding/binary"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// TestProvisionalBatchConfirm_O1NoFullInProgScan verifies that confirming a
// 128-item provisional batch while 5,000 unrelated in-progress leases exist on
// the shard completes in O(1) per confirm without scanning inProg, and clears
// provisionalCount and provisionalLeaseUntilMS to 0 when the last item confirms.
func TestProvisionalBatchConfirm_O1NoFullInProgScan(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{VShard: 1, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	const numNoise = 5_000
	noisePtr := makePtr(1, 1, 100)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)
	for i := 0; i < numNoise; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: noisePtr,
			ItemID:  []byte(fmt.Sprintf("noise-%05d", i)),
			GroupID: gid,
			AtMS:    clk.NowMS(),
		}); err != nil {
			t.Fatalf("Enqueue noise %d: %v", i, err)
		}
	}
	// Claim all 5,000 noise items in batches of 256 so inProg has 5,000 entries.
	noiseClaimed := 0
	for noiseClaimed < numNoise {
		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    noisePtr,
			MaxItems:   256,
			LeaseTTLMS: 60_000,
			ClientID:   "noise-worker",
		})
		if err != nil {
			t.Fatalf("ClaimBatch noise: %v", err)
		}
		if len(cl.Items) == 0 {
			break
		}
		noiseClaimed += len(cl.Items)
	}
	if noiseClaimed != numNoise {
		t.Fatalf("noiseClaimed = %d, want %d", noiseClaimed, numNoise)
	}

	// Enqueue & provisionally claim 128 items on target pointer.
	const batchN = 128
	targetPtr := makePtr(2, 2, 200)
	for i := 0; i < batchN; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: targetPtr,
			ItemID:  []byte(fmt.Sprintf("prov-batch-%03d", i)),
			GroupID: gid,
			AtMS:    clk.NowMS(),
		}); err != nil {
			t.Fatalf("Enqueue prov %d: %v", i, err)
		}
	}
	provCl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     targetPtr,
		MaxItems:    batchN,
		LeaseTTLMS:  5_000,
		Provisional: true,
		ClientID:    "prov-worker",
	})
	if err != nil || len(provCl.Items) != batchN {
		t.Fatalf("ClaimBatch provisional: err=%v len=%d want %d", err, len(provCl.Items), batchN)
	}

	// Confirm all 128 items and measure elapsed time (must be O(1) per confirm).
	start := time.Now()
	for i, it := range provCl.Items {
		if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
			ItemIDHash: it.ItemIDHash,
			LeaseToken: it.LeaseToken,
			LeaseTTLMS: 30_000,
			ClientID:   "prov-worker",
		}); err != nil {
			t.Fatalf("ConfirmLease %d: %v", i, err)
		}
	}
	elapsed := time.Since(start)
	// Even under -race -tags lockrank, 128 O(1) confirms take only a few ms
	// (vs hundreds of ms / seconds with 127 x 5,000 full-shard inProg scans).
	if elapsed > 250*time.Millisecond {
		t.Fatalf("128 provisional confirms with 5k inProg took %v (expected O(1) << 250ms)", elapsed)
	}

	st := tbl.stripeOf(targetPtr)
	st.mu.Lock()
	ps := st.ptrs[targetPtr]
	if ps == nil {
		st.mu.Unlock()
		t.Fatal("target pointerState unexpectedly nil")
	}
	provCnt := ps.provisionalCount
	leaseUntil := ps.provisionalLeaseUntilMS
	st.mu.Unlock()
	if provCnt != 0 || leaseUntil != 0 {
		t.Fatalf("after confirming all 128 provisional items: provisionalCount=%d leaseUntil=%d, want 0, 0", provCnt, leaseUntil)
	}
}

func BenchmarkProvisionalBatchConfirmWith5kInProg(b *testing.B) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{VShard: 1, Log: log, Clock: clk})
	if err != nil {
		b.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	const numNoise = 5_000
	noisePtr := makePtr(1, 1, 100)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)
	for i := 0; i < numNoise; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: noisePtr,
			ItemID:  []byte(fmt.Sprintf("bnoise-%05d", i)),
			GroupID: gid,
			AtMS:    clk.NowMS(),
		}); err != nil {
			b.Fatalf("Enqueue noise: %v", err)
		}
	}
	for claimed := 0; claimed < numNoise; {
		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:    noisePtr,
			MaxItems:   256,
			LeaseTTLMS: 600_000,
			ClientID:   "noise-w",
		})
		if err != nil || len(cl.Items) == 0 {
			b.Fatalf("ClaimBatch noise: err=%v len=%d", err, len(cl.Items))
		}
		claimed += len(cl.Items)
	}

	const batchN = 128
	targetPtr := makePtr(2, 2, 200)
	b.ResetTimer()
	for iter := 0; iter < b.N; iter++ {
		b.StopTimer()
		for i := 0; i < batchN; i++ {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: targetPtr,
				ItemID:  []byte(fmt.Sprintf("bprov-%d-%03d", iter, i)),
				GroupID: gid,
				AtMS:    clk.NowMS(),
			}); err != nil {
				b.Fatalf("Enqueue: %v", err)
			}
		}
		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:     targetPtr,
			MaxItems:    batchN,
			LeaseTTLMS:  5_000,
			Provisional: true,
			ClientID:    "prov-w",
		})
		if err != nil || len(cl.Items) != batchN {
			b.Fatalf("ClaimBatch: err=%v len=%d", err, len(cl.Items))
		}
		b.StartTimer()
		for _, it := range cl.Items {
			if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				LeaseTTLMS: 30_000,
				ClientID:   "prov-w",
			}); err != nil {
				b.Fatalf("ConfirmLease: %v", err)
			}
		}
		b.StopTimer()
		for _, it := range cl.Items {
			_ = tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
				ClientID:   "prov-w",
			})
		}
		b.StartTimer()
	}
}

// TestHeadWindow_LazyByIDAndPooledNodes exercises the inline small-leaf path
// (<= hwInlineByIDMax items with nil byID), promotion to map at 9+ items,
// B-tree split/merge across 200 items, and verifies pooled 1-item insert+pop
// performs 0 heap allocations.
func TestHeadWindow_LazyByIDAndPooledNodes(t *testing.T) {
	hw := newHeadWindow()

	// 1. Up to hwInlineByIDMax items stay map-free.
	for i := 1; i <= hwInlineByIDMax; i++ {
		k := coldqueue.ItemKeyFromUint64(uint64(i))
		e := hotEntry{AtMS: int64(1000 + i*10), ItemIDHash: k}
		if !hw.Insert(e) {
			t.Fatalf("Insert %d failed", i)
		}
		if hw.Insert(e) {
			t.Fatalf("duplicate Insert %d succeeded", i)
		}
		if hw.byID != nil {
			t.Fatalf("expected nil byID at count=%d", hw.Len())
		}
		if !hw.HasID(k) {
			t.Fatalf("HasID(%d) = false", i)
		}
		got, ok := hw.GetByID(k)
		if !ok || got.AtMS != e.AtMS {
			t.Fatalf("GetByID(%d) = (%+v, %v)", i, got, ok)
		}
	}
	// Delete middle entry while inline.
	k4 := coldqueue.ItemKeyFromUint64(4)
	if del, ok := hw.DeleteByID(k4); !ok || del.ItemIDHash != k4 {
		t.Fatalf("DeleteByID(4) = (%+v, %v)", del, ok)
	}
	if hw.HasID(k4) || hw.Len() != hwInlineByIDMax-1 {
		t.Fatalf("after inline delete: HasID(4)=%v len=%d", hw.HasID(k4), hw.Len())
	}

	// 2. Grow past hwInlineByIDMax and past hwMaxItems (triggering map promotion + B-tree splits).
	for i := 100; i < 300; i++ {
		if !hw.Insert(hotEntry{AtMS: int64(500 + (i%37)*10), ItemIDHash: coldqueue.ItemKeyFromUint64(uint64(i))}) {
			t.Fatalf("Insert %d failed", i)
		}
	}
	if hw.byID == nil {
		t.Fatal("expected byID to be allocated above hwInlineByIDMax")
	}
	// Drain all via PopMin in strictly ascending (AtMS, ItemIDHash) order.
	var prev hotEntry
	hasPrev := false
	for hw.Len() > 0 {
		cur, ok := hw.PopMin()
		if !ok {
			t.Fatal("PopMin returned false with Len > 0")
		}
		if hasPrev && !hotEntryLess(prev, cur) {
			t.Fatalf("order violation: prev=%+v cur=%+v", prev, cur)
		}
		prev = cur
		hasPrev = true
	}
	if hw.root != nil {
		t.Fatal("expected nil root after draining headWindow")
	}

	// 3. Verify 0 allocations per 1-item insert+pop cycle once hwNodePool is warmed.
	hw2 := newHeadWindow()
	e := hotEntry{AtMS: 42, ItemIDHash: coldqueue.ItemKeyFromUint64(99)}
	hw2.Insert(e)
	hw2.PopMin()
	allocs := testing.AllocsPerRun(200, func() {
		hw2.Insert(e)
		hw2.PopMin()
	})
	if allocs != 0 {
		t.Fatalf("1-item headWindow Insert+PopMin allocs = %.1f, want 0", allocs)
	}
}

func makeHotspotScopeID(i int) [16]byte {
	var s [16]byte
	binary.LittleEndian.PutUint64(s[:8], uint64(i+1))
	binary.LittleEndian.PutUint64(s[8:], 0xABCD)
	return s
}

// TestTelemetry_O1IdleGroupEviction_1500ActiveGroups verifies that once
// maxSketchGroups (1,024) groups are all active (backlog > 0), extra groups
// fail fast in O(1) without walking an idle list, and once a group drains
// to backlog == 0 it immediately becomes an O(1) eviction victim and is reused
// in-place (even across shards) with zero allocations.
func TestTelemetry_O1IdleGroupEviction_1500ActiveGroups(t *testing.T) {
	tt := newTelemetryTracker()
	nowMS := int64(1_700_000_000_000)

	// Populate 1,024 active groups (backlog = 1): zero groups dropped across 16 shards.
	for i := 0; i < maxSketchGroups; i++ {
		sc := makeHotspotScopeID(i)
		tt.UpdateBucketDepth(sc, 0, 1)
	}
	if got := tt.groupCount(); got != maxSketchGroups {
		t.Fatalf("groups len = %d, want %d", got, maxSketchGroups)
	}
	if tt.totalIdleGroups.Load() != 0 {
		t.Fatalf("expected 0 idle groups when all 1,024 groups have backlog > 0, got %d", tt.totalIdleGroups.Load())
	}

	// Touch 476 additional groups (total 1,500 functions): must stay O(1) and bounded.
	start := time.Now()
	for i := maxSketchGroups; i < 1500; i++ {
		sc := makeHotspotScopeID(i)
		ptr := queue.PointerKey{Scope: queue.ScopePath{L1: makeHotspotScopeID(1), L2: makeHotspotScopeID(2), L3: makeHotspotScopeID(3), L4: sc}, KeyHash: uint64(i)}
		tt.UpdateBucketDepth(sc, 0, 1)
		tt.RecordEnqueue(nowMS, ptr, uint64(i), nil)
	}
	elapsed := time.Since(start)
	if got := tt.groupCount(); got != maxSketchGroups {
		t.Fatalf("groups len grew to %d, want %d", got, maxSketchGroups)
	}
	if elapsed > 100*time.Millisecond {
		t.Fatalf("476 active-overflow group updates took %v (expected O(1) fast fail)", elapsed)
	}

	// Drain group 0 to backlog == 0 -> immediately becomes idleGroupTail on its
	// shard and is reused in-place by scNew (even if scNew hashes to another shard).
	sc0 := makeHotspotScopeID(0)
	s0 := tt.shardOf(sc0)
	tt.UpdateBucketDepth(sc0, 1, 0)
	if s0.idleGroupTail == nil || s0.idleGroupTail.scope != sc0 {
		t.Fatalf("expected group 0 at idleGroupTail after draining to backlog 0")
	}
	victimPtr := s0.idleGroupTail

	scNew := makeHotspotScopeID(9999)
	tt.UpdateBucketDepth(scNew, 0, 1)
	if _, stillZero := s0.groups[sc0]; stillZero {
		t.Fatal("expected idle group 0 to be evicted")
	}
	sNew := tt.shardOf(scNew)
	if got := sNew.groups[scNew]; got != victimPtr {
		t.Fatalf("expected evicted groupSketch to be reused in-place (%p != %p)", got, victimPtr)
	}
	if tt.totalIdleGroups.Load() != 0 {
		t.Fatalf("expected 0 idle groups after reused group became active, got %d", tt.totalIdleGroups.Load())
	}
}

func BenchmarkEnqueue_1500ActiveGroups(b *testing.B) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{VShard: 1, Log: log, Clock: clk})
	if err != nil {
		b.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	ptrs := make([]queue.PointerKey, 1500)
	for i := 0; i < 1500; i++ {
		ptrs[i] = queue.PointerKey{
			Scope: queue.ScopePath{
				L1: makeHotspotScopeID(1),
				L2: makeHotspotScopeID(2),
				L3: makeHotspotScopeID(3),
				L4: makeHotspotScopeID(i),
			},
			KeyHash: uint64(i + 1),
		}
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptrs[i],
			ItemID:  []byte(fmt.Sprintf("seed-%d", i)),
			GroupID: makeGroupIDWithTS(clk.NowMS(), uint64(i+1)),
			AtMS:    clk.NowMS(),
		}); err != nil {
			b.Fatalf("seed Enqueue %d: %v", i, err)
		}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ptr := ptrs[1024+(i%476)]
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("bench-%d", i)),
			GroupID: makeGroupIDWithTS(clk.NowMS(), uint64(10_000+i)),
			AtMS:    clk.NowMS(),
		}); err != nil {
			b.Fatalf("Enqueue %d: %v", i, err)
		}
	}
}

// TestTelemetrySnapshot_1024GroupsOffLockFast verifies that TelemetrySnapshot
// with 1,024 populated dirty groups computes HLL estimates strictly outside
// telemetryTracker.mu (blocking concurrent writers for < 1ms instead of ~24ms)
// and caches clean estimates for subsequent snapshots.
func TestTelemetrySnapshot_1024GroupsOffLockFast(t *testing.T) {
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{VShard: 1, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	nowMS := clk.NowMS()
	for i := 0; i < maxSketchGroups; i++ {
		sc := makeHotspotScopeID(i)
		ptr := queue.PointerKey{
			Scope:   queue.ScopePath{L1: makeHotspotScopeID(1), L2: makeHotspotScopeID(2), L3: makeHotspotScopeID(3), L4: sc},
			KeyHash: uint64(i + 1),
		}
		tbl.telemetry.UpdateBucketDepth(sc, 0, 1)
		for k := 0; k < 4; k++ {
			tbl.telemetry.RecordEnqueue(nowMS, ptr, queue.HashItemID([]byte(fmt.Sprintf("g%d-k%d", i, k))).Hash64(), nil)
		}
	}
	if got := tbl.telemetry.groupCount(); got != maxSketchGroups {
		t.Fatalf("expected all %d groups retained without drops, got %d", maxSketchGroups, got)
	}

	// Measure max lock stall experienced by a concurrent foreground writer
	// calling UpdateBucketDepth while TelemetrySnapshot runs on 1,024 dirty groups.
	var maxWaitNS atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sc := makeHotspotScopeID(0)
		for {
			select {
			case <-stop:
				return
			default:
			}
			t0 := time.Now()
			s := tbl.telemetry.shardOf(sc)
			s.mu.Lock()
			s.mu.Unlock()
			w := time.Since(t0).Nanoseconds()
			for {
				cur := maxWaitNS.Load()
				if w <= cur || maxWaitNS.CompareAndSwap(cur, w) {
					break
				}
			}
			_ = sc
		}
	}()

	snap1 := tbl.TelemetrySnapshot(nowMS, queue.TopKOptions{TopN: 10})
	snap2 := tbl.TelemetrySnapshot(nowMS, queue.TopKOptions{TopN: 10})
	close(stop)
	wg.Wait()

	if snap1.MaxFunctionKeys <= 0 || snap2.MaxFunctionKeys != snap1.MaxFunctionKeys {
		t.Fatalf("unexpected cached HLL snapshot mismatch: snap1=%d snap2=%d", snap1.MaxFunctionKeys, snap2.MaxFunctionKeys)
	}
	// Under -race on shared CI, allow 15ms; without -race it's < 0.5ms (vs 24ms previously).
	maxWait := time.Duration(maxWaitNS.Load())
	if maxWait > 15*time.Millisecond {
		t.Fatalf("TelemetrySnapshot locked telemetry.mu for %v (expected off-lock HLL estimation)", maxWait)
	}
}

func BenchmarkTelemetrySnapshot_1024Groups(b *testing.B) {
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{VShard: 1, Log: log, Clock: clk})
	if err != nil {
		b.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	nowMS := clk.NowMS()
	for i := 0; i < maxSketchGroups; i++ {
		sc := makeHotspotScopeID(i)
		ptr := queue.PointerKey{
			Scope:   queue.ScopePath{L1: makeHotspotScopeID(1), L2: makeHotspotScopeID(2), L3: makeHotspotScopeID(3), L4: sc},
			KeyHash: uint64(i + 1),
		}
		tbl.telemetry.UpdateBucketDepth(sc, 0, 1)
		tbl.telemetry.RecordEnqueue(nowMS, ptr, queue.HashItemID([]byte(fmt.Sprintf("bg-%d", i))).Hash64(), nil)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// Mark all groups dirty every iteration to benchmark worst-case dirty snapshot.
		for si := range tbl.telemetry.shards {
			s := &tbl.telemetry.shards[si]
			s.mu.Lock()
			for _, gs := range s.groups {
				gs.estDirty = true
				gs.hllGen++
			}
			s.mu.Unlock()
		}
		_ = tbl.TelemetrySnapshot(nowMS, queue.TopKOptions{TopN: 10})
	}
}

// TestTelemetry_ClientKeyZeroAllocAndO1IdleEviction_4096Clients verifies that
// once 4,096 clients are tracked, AdjustClientActiveKey runs in O(1) with
// 0 allocations/op for both eviction of idle clients and fast-fail when all
// 4,096 clients are active.
func TestTelemetry_ClientKeyZeroAllocAndO1IdleEviction_4096Clients(t *testing.T) {
	tt := newTelemetryTracker()

	keys := make([]clientKey, maxTrackedClients+64)
	for i := range keys {
		keys[i] = clientKeyFromString(fmt.Sprintf("worker-client-%05d", i))
	}

	// Fill all 4,096 slots as idle (active 1 -> 0).
	for i := 0; i < maxTrackedClients; i++ {
		tt.AdjustClientActiveKey(keys[i], 1)
		tt.AdjustClientActiveKey(keys[i], -1)
	}
	if len(tt.clients) != maxTrackedClients {
		t.Fatalf("clients len = %d, want %d", len(tt.clients), maxTrackedClients)
	}

	// Evicting idle clients and reusing their struct in-place must allocate 0 bytes.
	idx := 0
	allocsIdleEvict := testing.AllocsPerRun(500, func() {
		k := keys[maxTrackedClients+(idx%64)]
		idx++
		tt.AdjustClientActiveKey(k, 1)
		tt.AdjustClientActiveKey(k, -1)
	})
	if allocsIdleEvict != 0 {
		t.Fatalf("AdjustClientActiveKey idle-eviction allocs = %.1f, want 0", allocsIdleEvict)
	}

	// Now make all 4,096 tracked clients active (ActiveLeases = 1).
	tt.Clear()
	for i := 0; i < maxTrackedClients; i++ {
		tt.AdjustClientActiveKey(keys[i], 1)
	}
	if tt.idleClientTail != nil {
		t.Fatal("expected idleClientTail == nil when all 4,096 clients are active")
	}

	// Overflow clients must fail fast in O(1) with 0 allocs.
	overflowKey := keys[maxTrackedClients]
	allocsOverflow := testing.AllocsPerRun(500, func() {
		tt.AdjustClientActiveKey(overflowKey, 1)
		tt.AdjustClientActiveKey(overflowKey, -1)
	})
	if allocsOverflow != 0 {
		t.Fatalf("AdjustClientActiveKey overflow allocs = %.1f, want 0", allocsOverflow)
	}

	// Snapshot must still decode client IDs back to strings accurately.
	snap := tt.ClientDeathSnapshot()
	if len(snap.Clients) != maxTrackedClients {
		t.Fatalf("ClientDeathSnapshot len = %d, want %d", len(snap.Clients), maxTrackedClients)
	}
	if snap.Clients[0].ClientID == "" {
		t.Fatal("ClientDeathSnapshot returned empty ClientID")
	}
}

func BenchmarkAdjustClientActive_4096Clients(b *testing.B) {
	tt := newTelemetryTracker()
	keys := make([]clientKey, maxTrackedClients+256)
	for i := range keys {
		keys[i] = clientKeyFromString(fmt.Sprintf("bench-client-%05d", i))
	}
	for i := 0; i < maxTrackedClients; i++ {
		tt.AdjustClientActiveKey(keys[i], 1)
		tt.AdjustClientActiveKey(keys[i], -1)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		k := keys[maxTrackedClients+(i%256)]
		tt.AdjustClientActiveKey(k, 1)
		tt.AdjustClientActiveKey(k, -1)
	}
}

// TestOffCMUColdSpillAndRefill_ConcurrentCancelConservation stress-tests
// off-cmu spillPointerUpToLocked and refillPointerFromCold concurrently with
// foreground Enqueue, CancelItem, CancelGroup, MutateItemByID, ClaimBatch, and
// SpillAndCheckpoint under -race -tags lockrank, asserting 0 leaked cold blocks
// and exact LiveItems == 0 conservation after draining.
func TestOffCMUColdSpillAndRefill_ConcurrentCancelConservation(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	fs := sim.NewSimFS(sim.NewRand(4242))
	fs.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:  1,
		Log:     log,
		Clock:   clk,
		Cold:    cold,
		MaxKHot: 16,
		MinKHot: 8,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	const (
		numPtrs    = 4
		itemsPerPt = 160
	)
	ptrs := make([]queue.PointerKey, numPtrs)
	for p := 0; p < numPtrs; p++ {
		ptrs[p] = makePtr(1, 1, uint64(p+1))
	}

	// Enqueue items across 4 pointers so each pointer spills heavily to cold.
	hashesByPtr := make([][]queue.ItemKey, numPtrs)
	gidsByPtr := make([][][16]byte, numPtrs)
	payload := make([]byte, 256)
	for p := 0; p < numPtrs; p++ {
		for i := 0; i < itemsPerPt; i++ {
			gid := makeGroupIDWithTS(clk.NowMS(), uint64(p*1000+i/4+1))
			resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptrs[p],
				ItemID:  []byte(fmt.Sprintf("p%d-item-%04d", p, i)),
				GroupID: gid,
				AtMS:    clk.NowMS() + int64(i),
				Payload: payload,
			})
			if err != nil {
				t.Fatalf("Enqueue p=%d i=%d: %v", p, i, err)
			}
			hashesByPtr[p] = append(hashesByPtr[p], resp.ItemIDHash)
			gidsByPtr[p] = append(gidsByPtr[p], gid)
		}
		tbl.SetPersistedCommitLSN(tbl.Stats().AppliedLSN)
		tbl.maybeSpillPointer(ptrs[p])
	}

	clk.Advance(time.Second)

	// Concurrently cancel some items/groups, claim+ack items (driving off-cmu
	// refillPointerFromCold), and run SpillAndCheckpoint!
	var wg sync.WaitGroup
	errCh := make(chan error, 16)

	// Goroutine 1: cancel every 3rd item across all pointers concurrently with refills.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for p := 0; p < numPtrs; p++ {
			for i := 0; i < len(hashesByPtr[p]); i += 3 {
				_ = tbl.CancelItem(ctx, queue.CancelItemReq{
					Pointer:    ptrs[p],
					ItemIDHash: hashesByPtr[p][i],
					GroupID:    gidsByPtr[p][i],
				})
				tbl.SetPersistedCommitLSN(tbl.Stats().AppliedLSN)
			}
		}
	}()

	// Goroutine 2: background checkpoints + spills.
	stopCkpt := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopCkpt:
				return
			default:
			}
			applied := tbl.Stats().AppliedLSN
			tbl.SetPersistedCommitLSN(applied)
			if _, _, err := tbl.SpillAndCheckpoint(ctx, applied); err != nil {
				errCh <- fmt.Errorf("SpillAndCheckpoint: %w", err)
				return
			}
		}
	}()

	// Goroutines 3..6: claim & ack all remaining items per pointer (concurrent refills).
	var claimWG sync.WaitGroup
	for p := 0; p < numPtrs; p++ {
		claimWG.Add(1)
		go func(ptr queue.PointerKey) {
			defer claimWG.Done()
			for {
				cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
					Pointer:  ptr,
					MaxItems: 16,
					ClientID: "drain-worker",
				})
				if err != nil {
					errCh <- fmt.Errorf("ClaimBatch: %w", err)
					return
				}
				if len(cl.Items) == 0 {
					// Check if pointer still has backlog; if so retry briefly while cancels finish.
					st := tbl.stripeOf(ptr)
					st.mu.Lock()
					ps := st.ptrs[ptr]
					bl := int64(0)
					if ps != nil {
						bl = ps.backlog()
					}
					st.mu.Unlock()
					if bl == 0 {
						return
					}
					continue
				}
				for _, it := range cl.Items {
					_ = tbl.AckLease(ctx, queue.AckLeaseReq{
						ItemIDHash: it.ItemIDHash,
						LeaseToken: it.LeaseToken,
						ClientID:   "drain-worker",
					})
				}
				tbl.SetPersistedCommitLSN(tbl.Stats().AppliedLSN)
			}
		}(ptrs[p])
	}

	claimWG.Wait()
	close(stopCkpt)
	wg.Wait()

	close(errCh)
	for e := range errCh {
		t.Fatal(e)
	}

	// Final drain of any remaining items + pending cold ops.
	for p := 0; p < numPtrs; p++ {
		for {
			cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrs[p], MaxItems: 32, ClientID: "final"})
			if err != nil {
				t.Fatalf("final ClaimBatch: %v", err)
			}
			if len(cl.Items) == 0 {
				break
			}
			for _, it := range cl.Items {
				_ = tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken, ClientID: "final"})
			}
		}
	}
	applied := tbl.Stats().AppliedLSN
	tbl.SetPersistedCommitLSN(applied)
	if _, _, err := tbl.SpillAndCheckpoint(ctx, applied); err != nil {
		t.Fatalf("final SpillAndCheckpoint: %v", err)
	}

	st := tbl.Stats()
	if st.BacklogSize != 0 || st.ColdItemCount != 0 || st.InProgCount != 0 {
		t.Fatalf("table not cleanly drained: %+v", st)
	}
	// Verify cold store has ZERO live items remaining across all pointers and
	// that sweeping any tail tombstoned staging-slab items frees all data blocks.
	tombCheck := tbl.makeWheelCopyCheck()
	for _, ptr := range ptrs {
		for _, lane := range []coldqueue.LaneID{coldqueue.LanePriority, coldqueue.LaneNormal} {
			var popped []coldqueue.ColdItem
			_, err := cold.PopFIFO(ctx, 1, ptr.PointerHash(), lane, 256, 4<<20, tombCheck, &popped)
			if err != nil {
				t.Fatalf("tail PopFIFO sweep: %v", err)
			}
			if len(popped) != 0 {
				t.Fatalf("unexpected %d live items left in cold for ptr %v lane %d", len(popped), ptr, lane)
			}
		}
	}
	cs := cold.Stats()
	dataBlocks := cs.DedicatedBlocks + cs.SharedSlabBlocks + cs.WheelBlocks
	if cs.LiveItems != 0 || dataBlocks != 0 {
		t.Fatalf("cold store conservation violation: LiveItems=%d dataBlocks=%d (ded=%d shared=%d wheel=%d)",
			cs.LiveItems, dataBlocks, cs.DedicatedBlocks, cs.SharedSlabBlocks, cs.WheelBlocks)
	}
	if tbl.hasPendingColdOps.Load() {
		t.Fatalf("expected no pendingColdOps remaining after full drain")
	}
}

// TestPoppedByRefillDedup_NoDoubleDecrement verifies that under the
// single-accounting-point invariant, canceling an item that was just popped
// from a shared cold block NEVER double-decrements BlockTable[BlockID].liveItems
// or prematurely frees a sibling item's block.
func TestPoppedByRefillDedup_NoDoubleDecrement(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.UnixMilli(1_700_000_000_000))
	fs := sim.NewSimFS(sim.NewRand(9001))
	fs.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{FS: fs, Clock: clk, SyncIO: true})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{VShard: 1, Log: log, Clock: clk, Cold: cold})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	// Append 2 items directly into a dedicated cold block (>64 KiB total so AppendFIFO
	// promotes immediately and returns valid ColdLocHints with LiveItems == 2).
	ptr := makePtr(9, 9, 9)
	bigPayload := make([]byte, 40*1024)
	k101 := coldqueue.ItemKeyFromUint64(101)
	k102 := coldqueue.ItemKeyFromUint64(102)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)
	items := []coldqueue.ColdItem{
		{ItemIDHash: k101, GroupID: gid, PointerHash: ptr.PointerHash(), EnqueueLSN: 1, LastMutLSN: 1, AtMS: clk.NowMS(), ItemID: []byte("i1"), Payload: bigPayload},
		{ItemIDHash: k102, GroupID: gid, PointerHash: ptr.PointerHash(), EnqueueLSN: 2, LastMutLSN: 2, AtMS: clk.NowMS() + 1, ItemID: []byte("i2"), Payload: bigPayload},
	}
	hints, err := cold.AppendFIFO(1, ptr.PointerHash(), coldqueue.LaneNormal, false, items)
	if err != nil || len(hints) != 2 || !hints[0].Valid {
		t.Fatalf("AppendFIFO: err=%v hints=%+v", err, hints)
	}
	if got := cold.Stats().LiveItems; got != 2 {
		t.Fatalf("initial LiveItems = %d, want 2", got)
	}

	// Pop item 101 via PopFIFO (LiveItems 2 -> 1), then CancelItem(k101) and run
	// MaintainCold: single-accounting-point must NOT double-decrement the block.
	var popped []coldqueue.ColdItem
	_, err = cold.PopFIFO(ctx, 1, ptr.PointerHash(), coldqueue.LaneNormal, 1, 1<<20, nil, &popped)
	if err != nil || len(popped) != 1 || popped[0].ItemIDHash != k101 {
		t.Fatalf("PopFIFO: err=%v popped=%+v", err, popped)
	}
	if got := cold.Stats().LiveItems; got != 1 {
		t.Fatalf("LiveItems after PopFIFO(1) = %d, want 1", got)
	}

	if err := tbl.CancelItem(ctx, queue.CancelItemReq{
		Pointer:    ptr,
		ItemIDHash: k101,
		GroupID:    gid,
	}); err != nil {
		t.Fatalf("CancelItem: %v", err)
	}
	if _, err := tbl.MaintainCold(ctx, clk.NowMS(), 0, 0); err != nil {
		t.Fatalf("MaintainCold: %v", err)
	}

	// Sibling item 102's block MUST still have LiveItems == 1 (NOT 0 / prematurely freed!).
	if got := cold.Stats().LiveItems; got != 1 {
		t.Fatalf("LiveItems after CancelItem + MaintainCold = %d, want 1 (double decrement!)", got)
	}
	// Verify sibling item 102 is still readable from cold storage.
	var popped2 []coldqueue.ColdItem
	_, err = cold.PopFIFO(ctx, 1, ptr.PointerHash(), coldqueue.LaneNormal, 1, 1<<20, tbl.makePointerCopyCheck(ptr), &popped2)
	if err != nil || len(popped2) != 1 || popped2[0].ItemIDHash != k102 {
		t.Fatalf("PopFIFO sibling 102: err=%v popped=%+v", err, popped2)
	}
	if got := cold.Stats().LiveItems; got != 0 {
		t.Fatalf("LiveItems after popping sibling 102 = %d, want 0", got)
	}
}

func measureOpStats(iters int, fn func()) (nsPerOp float64, bytesPerOp float64) {
	fn() // warm up
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)
	t0 := time.Now()
	for i := 0; i < iters; i++ {
		fn()
	}
	elapsed := time.Since(t0)
	runtime.ReadMemStats(&mAfter)
	nsPerOp = float64(elapsed.Nanoseconds()) / float64(iters)
	bytesPerOp = float64(mAfter.TotalAlloc-mBefore.TotalAlloc) / float64(iters)
	return nsPerOp, bytesPerOp
}

func TestCI_ComplexityAndAllocationScalingGuards(t *testing.T) {
	ctx := context.Background()

	t.Run("claim_batch_unrelated_l0_scaling", func(t *testing.T) {
		run := func(unrelatedL0 int) (nsPerOp, bytesPerOp float64) {
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			log := NewLocalLog()
			tbl, err := NewTable(TableOptions{
				VShard:  1,
				Log:     log,
				Clock:   clk,
				MaxKHot: 512,
			})
			if err != nil {
				t.Fatalf("NewTable: %v", err)
			}
			defer func() { _ = tbl.Close() }()
			log.BindTable(tbl)

			now := clk.NowMS()
			// Seed N unrelated future items directly into L0 slots + farFuture.
			for i := 0; i < unrelatedL0; i++ {
				uPtr := perfTestPtr(1, 1, 1, uint64(100+i%50), uint64(100+i%50))
				farFuture := i%2 == 1
				atMS := now + 15_000 + int64(i%40_000)
				if farFuture {
					atMS = now + 120_000 + int64(i)
				}
				tbl.l0.Add(uPtr, hotEntry{
					AtMS:       atMS,
					ItemIDHash: coldqueue.ItemKeyFromUint64(uint64(10_000_000 + i)),
					EnqueueLSN: uint64(i + 1),
					EncodedLen: 32,
				}, farFuture)
			}

			// Target pointer has 1 non-due L0 item (so CollectDueForPointer runs
			// through the per-pointer index rather than skipping L0) + due hot items.
			ptrTarget := perfTestPtr(1, 1, 1, 1, 1)
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptrTarget,
				GroupID: makeGroupIDWithTS(now, 1),
				ItemID:  []byte("target-future"),
				AtMS:    now + 30_000,
				Payload: []byte("f"),
			}); err != nil {
				t.Fatalf("Enqueue target-future: %v", err)
			}

			const iters = 100
			for i := 0; i < iters+1; i++ {
				if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptrTarget,
					GroupID: makeGroupIDWithTS(now, uint64(100+i)),
					ItemID:  []byte(fmt.Sprintf("hot-%d", i)),
					AtMS:    now,
					Payload: []byte("p"),
				}); err != nil {
					t.Fatalf("Enqueue hot-%d: %v", i, err)
				}
			}

			return measureOpStats(iters, func() {
				resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrTarget, MaxItems: 1, LeaseTTLMS: 10_000})
				if err != nil || len(resp.Items) != 1 {
					t.Fatalf("ClaimBatch: items=%d err=%v", len(resp.Items), err)
				}
			})
		}

		nsSmall, bSmall := run(100)
		nsBig, bBig := run(20_000)
		t.Logf("ClaimBatch L0 scaling: N=100 -> %.0f ns/op, %.0f B/op | N=20000 -> %.0f ns/op, %.0f B/op",
			nsSmall, bSmall, nsBig, bBig)
		if bBig > bSmall*2+512 {
			t.Fatalf("ClaimBatch bytes/op scaled with unrelated L0 backlog: N=100 %.0f B/op vs N=20000 %.0f B/op",
				bSmall, bBig)
		}
		if nsBig > nsSmall*5+10_000 {
			t.Fatalf("ClaimBatch latency scaled with unrelated L0 backlog: N=100 %.0f ns/op vs N=20000 %.0f ns/op",
				nsSmall, nsBig)
		}
	})

	t.Run("refill_pointer_from_cold_tracker_scaling", func(t *testing.T) {
		run := func(coldTrackerItems int) (nsPerOp, bytesPerOp float64) {
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			coldFS := sim.NewSimFS(sim.NewRand(901))
			coldFS.SetRequireAlignedIO(coldqueue.PageSize)
			cold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: false})
			if err != nil {
				t.Fatalf("coldqueue.Open: %v", err)
			}
			defer func() { _ = cold.Close() }()

			log := NewLocalLog()
			tbl, err := NewTable(TableOptions{
				VShard:  1,
				Log:     log,
				Clock:   clk,
				Cold:    cold,
				MaxKHot: 8,
				MinKHot: 4,
			})
			if err != nil {
				t.Fatalf("NewTable: %v", err)
			}
			defer func() { _ = tbl.Close() }()
			log.BindTable(tbl)

			now := clk.NowMS()
			ptrTarget := perfTestPtr(1, 1, 1, 9, 9)
			gidTarget := makeGroupIDWithTS(now, 1)
			const totalItems = 112 // 8 hot + 104 cold (13 batches of 8)
			for i := 0; i < totalItems; i++ {
				if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptrTarget,
					GroupID: gidTarget,
					ItemID:  []byte(fmt.Sprintf("cold-refill-%04d", i)),
					AtMS:    now + int64(i),
					Payload: []byte("refill-payload"),
				}); err != nil {
					t.Fatalf("Enqueue %d: %v", i, err)
				}
			}

			// Populate N unrelated entries in ColdIndex and hot GroupJobTracker.
			coldEntries := make([]ColdIndexEntry, coldTrackerItems)
			tbl.trackerMu.Lock()
			for i := 0; i < coldTrackerItems; i++ {
				uPtr := perfTestPtr(9, 9, 9, uint64(100+i%64), uint64(100+i%64))
				uGID := makeGroupIDWithTS(now, uint64(100_000+i))
				uKey := coldqueue.ItemKeyFromUint64(uint64(50_000_000 + i))
				coldEntries[i] = ColdIndexEntry{
					ItemIDHash:  uKey,
					GroupID:     uGID,
					PointerHash: uPtr.PointerHash(),
					AtMS:        now,
					EnqueueLSN:  uint64(10_000 + i),
					MutLSN:      uint64(10_000 + i),
				}
				if err := tbl.tracker.Upsert(uGID, JobRef{
					ItemIDHash:  coldqueue.ItemKeyFromUint64(uint64(90_000_000 + i)),
					PointerHash: uPtr.PointerHash(),
					EnqueueLSN:  uint64(10_000 + i),
					LastMutLSN:  uint64(10_000 + i),
					StateFlags:  jobFlagInHot,
				}); err != nil {
					tbl.trackerMu.Unlock()
					t.Fatalf("tracker.Upsert %d: %v", i, err)
				}
			}
			tbl.trackerMu.Unlock()
			if tbl.coldIdx != nil {
				tbl.coldItemBloomAddEntries(coldEntries)
				if err := tbl.coldIdx.PutBatch(tbl.currentSpillEpoch.Load(), coldEntries); err != nil {
					t.Fatalf("coldIdx.PutBatch: %v", err)
				}
			}

			// Advance clock so all target items are due, and drain initial 8 hot items
			// without triggering refill (drain HeadWindow directly before each measured refill).
			clk.Advance(time.Second)
			drainHot := func() {
				st := tbl.stripeOf(ptrTarget)
				st.mu.Lock()
				ps := st.ptrs[ptrTarget]
				for ps != nil && ps.hw.Len() > 0 {
					e, ok := ps.hw.PopMin()
					if !ok {
						break
					}
					tbl.hotItemCount.Add(-1)
					tbl.backlogSize.Add(-1)
					_ = tbl.arena.Free(e.ArenaHandle)
				}
				st.mu.Unlock()
			}
			drainHot()

			// Warm up 1 refill, then measure 10 refills of 8 items each (allocations
			// only counted inside refillPointerFromCold).
			if err := tbl.refillPointerFromCold(ctx, ptrTarget, 8, 8); err != nil {
				t.Fatalf("warmup refillPointerFromCold: %v", err)
			}
			drainHot()

			const iters = 10
			var totalNS int64
			var totalBytes uint64
			for i := 0; i < iters; i++ {
				var mBefore, mAfter runtime.MemStats
				runtime.ReadMemStats(&mBefore)
				t0 := time.Now()
				if err := tbl.refillPointerFromCold(ctx, ptrTarget, 8, 8); err != nil {
					t.Fatalf("refillPointerFromCold iter %d: %v", i, err)
				}
				totalNS += time.Since(t0).Nanoseconds()
				runtime.ReadMemStats(&mAfter)
				totalBytes += mAfter.TotalAlloc - mBefore.TotalAlloc
				drainHot()
			}
			return float64(totalNS) / float64(iters), float64(totalBytes) / float64(iters)
		}

		nsSmall, bSmall := run(1_000)
		nsBig, bBig := run(20_000)
		t.Logf("refillPointerFromCold tracker scaling: N=1000 -> %.0f ns/op, %.0f B/op | N=20000 -> %.0f ns/op, %.0f B/op",
			nsSmall, bSmall, nsBig, bBig)
		if bBig > bSmall*2 {
			t.Fatalf("refillPointerFromCold bytes/op scaled with shard cold tracker size: N=1000 %.0f B/op vs N=20000 %.0f B/op",
				bSmall, bBig)
		}
		if nsBig > nsSmall*5+25_000 {
			t.Fatalf("refillPointerFromCold latency scaled with shard cold tracker size: N=1000 %.0f ns/op vs N=20000 %.0f ns/op",
				nsSmall, nsBig)
		}
	})

	t.Run("detect_expired_leases_unexpired_scaling", func(t *testing.T) {
		run := func(nLeases int) (nsPerOp, bytesPerOp, lockBytes float64) {
			ip := newInProgStore()
			ptr := perfTestPtr(1, 1, 1, 44, 44)
			const nowMS int64 = 1_700_000_000_000
			for i := 0; i < nLeases; i++ {
				ip.Put(&InProgEntry{
					Pointer:          ptr,
					ItemIDHash:       coldqueue.ItemKeyFromUint64(uint64(i + 1)),
					LeaseToken:       uint64(i + 1),
					LeaseExpiresAtMS: nowMS + 60_000 + int64(i),
				})
			}
			// Measure bare mutex overhead so -tags lockrank instrumentation
			// (0 B/op in standard/-race builds) is accounted for cleanly.
			_, lockBytes = measureOpStats(200, func() {
				ip.mu.Lock()
				ip.mu.Unlock()
			})
			nsPerOp, bytesPerOp = measureOpStats(1000, func() {
				if got := ip.DetectExpiredLeases(nowMS, 64); len(got) != 0 {
					t.Fatalf("expected 0 expired leases, got %d", len(got))
				}
			})
			return nsPerOp, bytesPerOp, lockBytes
		}

		nsSmall, bSmall, lockB := run(100)
		nsBig, bBig, _ := run(10_000)
		t.Logf("DetectExpiredLeases unexpired scaling: N=100 -> %.1f ns/op, %.0f B/op | N=10000 -> %.1f ns/op, %.0f B/op (mutex baseline %.0f B/op)",
			nsSmall, bSmall, nsBig, bBig, lockB)
		if bSmall > lockB || bBig > lockB {
			t.Fatalf("DetectExpiredLeases must allocate 0 B/op above mutex on unexpired fast path: N=100 %.0f B/op, N=10000 %.0f B/op (mutex %.0f B/op)",
				bSmall, bBig, lockB)
		}
		if nsBig > nsSmall*5+5_000 {
			t.Fatalf("DetectExpiredLeases latency scaled with unexpired leases: N=100 %.1f ns/op vs N=10000 %.1f ns/op",
				nsSmall, nsBig)
		}
	})
}
