package engine

import (
	"context"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func TestBoundedDrainedPointersTrackerSketchesTelemetry(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{VShard: 1, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	now := clk.NowMS()
	for i := 0; i < 2000; i++ {
		ptr := perfTestPtr(uint64(i+1), uint64(i+1), uint64(i+1), uint64(i+1), uint64(i+1))
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			GroupID: makeGroupIDWithTS(now, uint64(i+1)),
			ItemID:  []byte(fmt.Sprintf("tr-%d", i)),
			AtMS:    now,
			Payload: []byte("x"),
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
		if err != nil || len(cl.Items) != 1 {
			t.Fatalf("ClaimBatch %d: items=%d err=%v", i, len(cl.Items), err)
		}
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: cl.Items[0].ItemIDHash, LeaseToken: cl.Items[0].LeaseToken}); err != nil {
			t.Fatalf("AckLease %d: %v", i, err)
		}
	}

	var retainedPtrs int
	for i := range tbl.stripes {
		tbl.stripes[i].mu.Lock()
		retainedPtrs += len(tbl.stripes[i].ptrs)
		tbl.stripes[i].mu.Unlock()
	}
	if retainedPtrs != 0 {
		t.Fatalf("expected 0 retained drained pointers in stripes, got %d", retainedPtrs)
	}

	tbl.ptrReg.mu.RLock()
	ptrByHashLen := tbl.ptrReg.ptrByHash.count
	scopeLen := tbl.ptrReg.scopeToPtrs.count
	tbl.ptrReg.mu.RUnlock()
	if ptrByHashLen != 0 || scopeLen != 0 {
		t.Fatalf("expected 0 retained pointers in ptrReg, got ptrByHash=%d scopeToPtrs=%d", ptrByHashLen, scopeLen)
	}

	skLen := tbl.telemetry.groupCount()
	envLen, fnLen := tbl.telemetry.curScopeCounts()
	if skLen > maxSketchGroups {
		t.Fatalf("expected sketch groups <= %d, got %d", maxSketchGroups, skLen)
	}
	if envLen > maxTelemetryScopes || fnLen > maxTelemetryScopes {
		t.Fatalf("expected telemetry scopes <= %d, got env=%d func=%d", maxTelemetryScopes, envLen, fnLen)
	}
}

func TestSketchRegistryNewGroupInitAndTrackerPtrByHashNoLeak(t *testing.T) {
	// 1. Verify that UpdateBucketDepth on a brand-new groupSketch initializes
	//    backlog=newDepth and hist.UpdateDepth(0, newDepth) instead of drifting.
	reg := newTelemetryTracker()
	var scope [16]byte
	scope[0] = 0xAA

	reg.UpdateBucketDepth(scope, 5, 6)
	snap, ok := reg.GroupSketches(scope)
	if !ok {
		t.Fatal("expected sketch snapshot for scope")
	}
	if snap.BacklogSize != 6 {
		t.Fatalf("new groupSketch backlog=%d want 6", snap.BacklogSize)
	}
	reg.Clear()
	reg.UpdateBucketDepth(scope, 5, 4)
	snap2, ok := reg.GroupSketches(scope)
	if !ok {
		t.Fatal("expected sketch snapshot after Clear")
	}
	if snap2.BacklogSize != 4 {
		t.Fatalf("new groupSketch after Clear with shrinking depth: backlog=%d want 4", snap2.BacklogSize)
	}

	// 2. Verify that RestoreFromCheckpoint does NOT leak ptrByHash for a
	//    parked pointer with ColdCount == 0 and zero live items.
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{VShard: 1, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	defer func() { _ = tbl.Close() }()
	log.BindTable(tbl)

	ptrParked := perfTestPtr(1, 1, 1, 99, 99)
	if err := tbl.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptrParked, WakeAtMS: clk.NowMS() + 60_000}); err != nil {
		t.Fatalf("ParkBucket: %v", err)
	}
	ckpt, wrote, err := tbl.SpillAndCheckpoint(ctx, tbl.appliedLSN.Load())
	if err != nil || !wrote {
		t.Fatalf("SpillAndCheckpoint: wrote=%v err=%v", wrote, err)
	}

	log2 := NewLocalLog()
	tbl2, err := NewTable(TableOptions{VShard: 1, Log: log2, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable 2: %v", err)
	}
	defer func() { _ = tbl2.Close() }()
	log2.BindTable(tbl2)
	if err := tbl2.RestoreFromCheckpoint(ckpt); err != nil {
		t.Fatalf("RestoreFromCheckpoint: %v", err)
	}
	tbl2.ptrReg.mu.RLock()
	ptrByHashLen := tbl2.ptrReg.ptrByHash.count
	scopeLen := tbl2.ptrReg.scopeToPtrs.count
	tbl2.ptrReg.mu.RUnlock()
	if ptrByHashLen != 1 || scopeLen != 1 {
		t.Fatalf("expected 1 ptrReg entry for active parked pointer after RestoreFromCheckpoint, got ptrByHash=%d scopeToPtrs=%d", ptrByHashLen, scopeLen)
	}

	// Unparking the empty parked pointer MUST prune it from stripes and ptrReg (no leak).
	clk.Advance(61 * time.Second)
	if _, err := tbl2.UnparkExpired(ctx, clk.NowMS()); err != nil {
		t.Fatalf("UnparkExpired: %v", err)
	}
	tbl2.ptrReg.mu.RLock()
	ptrByHashLen = tbl2.ptrReg.ptrByHash.count
	scopeLen = tbl2.ptrReg.scopeToPtrs.count
	tbl2.ptrReg.mu.RUnlock()
	if ptrByHashLen != 0 || scopeLen != 0 {
		t.Fatalf("expected 0 ptrReg entries after unparking empty parked pointer, got ptrByHash=%d scopeToPtrs=%d", ptrByHashLen, scopeLen)
	}
}

// ============================================================================
// 7. CommitLease preserves bucket telemetry & 0ms ack decays emaExecMS
// ============================================================================

func TestCommitLeasePreservesTelemetry_AndZeroMSAckDecaysEMA(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	ptr := makeScopedPtr(1, 2, 3, 4, 1, 77)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)

	// Enqueue + Claim + 100ms Ack to seed emaExecMS = 100ms.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:    ptr,
		ItemID:     []byte("t-1"),
		GroupID:    gid,
		AtMS:       clk.NowMS(),
		RawKeyHash: 111,
		KeySample:  []byte("k1"),
	}); err != nil {
		t.Fatalf("Enqueue t-1: %v", err)
	}
	c1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
	if err != nil || len(c1.Items) != 1 {
		t.Fatalf("Claim t-1: len=%d err=%v", len(c1.Items), err)
	}
	clk.Advance(100 * time.Millisecond)

	// CommitLease acking the ONLY item on ptr while enqueueing successor t-2 to SAME ptr!
	// pointerState MUST NOT be pruned between ack and enqueue, preserving emaExecMS & telemetry!
	if _, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
		Ack: queue.AckLeaseReq{ItemIDHash: c1.Items[0].ItemIDHash, LeaseToken: c1.Items[0].LeaseToken},
		Next: []queue.EnqueueReq{{
			Pointer:    ptr,
			ItemID:     []byte("t-2"),
			GroupID:    gid,
			AtMS:       clk.NowMS(),
			RawKeyHash: 222,
			KeySample:  []byte("k2"),
		}},
	}); err != nil {
		t.Fatalf("CommitLease: %v", err)
	}
	bi1, ok := tbl.InspectBucket(ptr)
	if !ok {
		t.Fatalf("InspectBucket after CommitLease returned false")
	}
	if math.Abs(bi1.MeanExecTimeMS-100.0) > 1.0 {
		t.Fatalf("MeanExecTimeMS after CommitLease = %.2f, want ~100.0 (telemetry was pruned!)", bi1.MeanExecTimeMS)
	}
	if bi1.CompletionRate <= 0 {
		t.Fatalf("CompletionRate after CommitLease = %.4f, want > 0", bi1.CompletionRate)
	}

	// Now claim t-2 and ack at 0ms (without advancing clock) -> emaExecMS MUST decay below 100ms!
	c2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 10_000})
	if err != nil || len(c2.Items) != 1 {
		t.Fatalf("Claim t-2: len=%d err=%v", len(c2.Items), err)
	}
	// Keep one more item on ptr so pointerState stays live for inspection after 0ms ack.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, ItemID: []byte("t-3"), GroupID: gid, AtMS: clk.NowMS()}); err != nil {
		t.Fatalf("Enqueue t-3: %v", err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: c2.Items[0].ItemIDHash, LeaseToken: c2.Items[0].LeaseToken}); err != nil {
		t.Fatalf("0ms AckLease: %v", err)
	}
	bi2, ok := tbl.InspectBucket(ptr)
	if !ok {
		t.Fatalf("InspectBucket after 0ms ack returned false")
	}
	if !(bi2.MeanExecTimeMS < bi1.MeanExecTimeMS) {
		t.Fatalf("0ms ack did not decay MeanExecTimeMS: before=%.2f after=%.2f", bi1.MeanExecTimeMS, bi2.MeanExecTimeMS)
	}
}

// ============================================================================
// 8. TelemetrySnapshot filtering, zero-depth gating, & MergeTopKSnapshots
// ============================================================================

func TestTelemetrySnapshot_FilterScopeZeroDepthGatingAndBurndownMerge(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	ptrA := makeScopedPtr(1, 10, 100, 1, 1, 1)
	ptrB := makeScopedPtr(2, 20, 200, 2, 1, 2)
	gid := makeGroupIDWithTS(clk.NowMS(), 1)

	// Enqueue 1 item on ptrA (claimed so backlog=0, inProg=1 -> 0-depth bucket!).
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:    ptrA,
		ItemID:     []byte("a-1"),
		GroupID:    gid,
		AtMS:       clk.NowMS(),
		RawKeyHash: 101,
		KeySample:  []byte("key-a"),
	}); err != nil {
		t.Fatalf("Enqueue a-1: %v", err)
	}
	if _, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrA, MaxItems: 1, LeaseTTLMS: 10_000}); err != nil {
		t.Fatalf("Claim a-1: %v", err)
	}

	// Enqueue 2 items on ptrB (backlog=2).
	for i := 0; i < 2; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:    ptrB,
			ItemID:     []byte("b-" + string(rune('1'+i))),
			GroupID:    gid,
			AtMS:       clk.NowMS(),
			RawKeyHash: uint64(200 + i),
			KeySample:  []byte("key-b"),
		}); err != nil {
			t.Fatalf("Enqueue b-%d: %v", i, err)
		}
	}

	// Unfiltered snapshot: ptrA has backlog==0 so it MUST NOT appear in TopBucketsByDepth or TopBucketsByBurndown.
	snapAll := tbl.TelemetrySnapshot(clk.NowMS(), queue.TopKOptions{TopN: 10})
	for _, b := range snapAll.TopBucketsByDepth {
		if b.Pointer == ptrA {
			t.Fatalf("zero-depth ptrA leaked into TopBucketsByDepth: %+v", b)
		}
	}
	for _, b := range snapAll.TopBucketsByBurndown {
		if b.Pointer == ptrA {
			t.Fatalf("zero-depth ptrA leaked into TopBucketsByBurndown: %+v", b)
		}
	}

	// Filtered snapshot for ptrB's L2 scope MUST exclude ptrA from ALL sections (TopHotKeys, EnvLittlesLaw, FunctionLittlesLaw).
	scopeB := ptrB.Scope
	snapB := tbl.TelemetrySnapshot(clk.NowMS(), queue.TopKOptions{
		TopN:        10,
		FilterScope: &scopeB,
		FilterLevel: queue.ScopeLevelL2,
	})
	for _, hk := range snapB.TopHotKeys {
		if hk.Pointer.Scope.L2 != ptrB.Scope.L2 {
			t.Fatalf("unmatched scope leaked into TopHotKeys: %+v", hk)
		}
	}
	for _, e := range snapB.EnvLittlesLaw {
		if e.Scope.L2 != ptrB.Scope.L2 {
			t.Fatalf("unmatched env leaked into EnvLittlesLaw: %+v", e)
		}
	}
	for _, f := range snapB.FunctionLittlesLaw {
		if f.Scope.L4 != ptrB.Scope.L4 {
			t.Fatalf("unmatched fn leaked into FunctionLittlesLaw: %+v", f)
		}
	}

	// MergeTopKSnapshots burndown recomputation when shard1 has BurndownKnown=false and shard2 has BurndownKnown=true.
	merged := MergeTopKSnapshots(
		queue.TopKSnapshot{
			TopBucketsByBurndown: []queue.BucketRankingEntry{{
				Pointer:        ptrB,
				Depth:          50,
				CompletionRate: 0,
				BurndownKnown:  false,
				BurndownSource: "unknown",
			}},
		},
		queue.TopKSnapshot{
			TopBucketsByBurndown: []queue.BucketRankingEntry{{
				Pointer:        ptrB,
				Depth:          50,
				CompletionRate: 10.0,
				EstBurndownSec: 5.0,
				BurndownKnown:  true,
				BurndownSource: "rolling_ack_rate",
			}},
		},
	)
	if len(merged.TopBucketsByBurndown) != 1 {
		t.Fatalf("merged TopBucketsByBurndown len = %d, want 1", len(merged.TopBucketsByBurndown))
	}
	got := merged.TopBucketsByBurndown[0]
	if !got.BurndownKnown || math.Abs(got.EstBurndownSec-10.0) > 0.01 || got.BurndownSource != "rolling_ack_rate" {
		t.Fatalf("merged burndown = %+v, want known=true est=10.0 src=rolling_ack_rate", got)
	}
}

func TestTelemetrySharded_CrossShardMergeAndRaceStress(t *testing.T) {
	tbl, _, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	now := clk.NowMS()
	tt := tbl.telemetry

	// Pick 32 distinct L4 scopes so multiple telemetry shards are hit.
	const numScopes = 32
	ptrs := make([]queue.PointerKey, numScopes)
	shardsHit := make(map[int]bool)
	for i := 0; i < numScopes; i++ {
		ptrs[i] = perfTestPtr(1, 2, 3, uint64(i+1), uint64(i+1))
		shardsHit[telemetryShardIndex(ptrs[i].Scope.L4)] = true
	}
	if len(shardsHit) < 8 {
		t.Fatalf("expected telemetryShardIndex to spread 32 scopes across >= 8 shards, got %d", len(shardsHit))
	}

	var wg sync.WaitGroup
	const perScope = 10
	for i := 0; i < numScopes; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ptr := ptrs[idx]
			nextPtr := ptrs[(idx+1)%numScopes]
			for j := 0; j < perScope; j++ {
				kh := uint64(idx*1000 + j + 1)
				tt.RecordEnqueue(now, ptr, kh, []byte("k"))
				tt.RecordClaimBatch(now, ptr, []queue.ClaimedItem{{SystemLatencyMS: 5, SojournLatencyMS: 10}})
				tt.RecordAck(now, ptr, 20)
				tt.RecordCommitLease(now, ptr, 15, []queue.EnqueueReq{{Pointer: nextPtr}}, []uint64{kh + 500})
				tt.RecordPark(now, ptr)
				tt.UpdateBucketDepth(ptr.Scope.L4, int64(j), int64(j+1))
			}
			tt.RecordScavenge(now, ptr, fmt.Sprintf("worker-%d", idx%4), idx%2 == 0)
			tt.RecordStaleTokenReject(now, fmt.Sprintf("worker-%d", idx%4))
		}(i)
	}
	// Concurrent readers during writes.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_ = tbl.OperationCounts()
			_ = tbl.TelemetrySnapshot(now, queue.TopKOptions{TopN: 10, IncludeLatency: true})
			_ = tt.ClientDeathSnapshot()
			_, _ = tt.FunctionRates(now, ptrs[i%numScopes].Scope)
			_, _ = tt.GroupSketches(ptrs[i%numScopes].Scope.L4)
		}
	}()
	wg.Wait()

	// Verify exact merged counts across all 16 shards.
	oc := tbl.OperationCounts()
	wantEnq := int64(numScopes * perScope * 2) // RecordEnqueue + RecordCommitLease(1 next)
	wantClm := int64(numScopes * perScope)
	wantAck := int64(numScopes * perScope * 2) // RecordAck + RecordCommitLease
	wantPrk := int64(numScopes * perScope)
	wantScv := int64(numScopes)
	if oc.Enqueues != wantEnq || oc.Claims != wantClm || oc.Acks != wantAck || oc.Parks != wantPrk || oc.Scavenges != wantScv {
		t.Fatalf("OperationCounts = %+v, want enq=%d clm=%d ack=%d park=%d scav=%d",
			oc, wantEnq, wantClm, wantAck, wantPrk, wantScv)
	}

	snap := tbl.TelemetrySnapshot(now, queue.TopKOptions{TopN: 10, IncludeLatency: true})
	if len(snap.TopAccounts) != 1 || snap.TopAccounts[0].Enqueues != wantEnq {
		t.Fatalf("TopAccounts merged mismatch: %+v", snap.TopAccounts)
	}
	if len(snap.TopDeadClients) != 4 {
		t.Fatalf("TopDeadClients len = %d, want 4", len(snap.TopDeadClients))
	}
	cd := tt.ClientDeathSnapshot()
	if len(cd.Clients) != 4 {
		t.Fatalf("ClientDeathSnapshot len = %d, want 4", len(cd.Clients))
	}
	var totalConf, totalProv, totalStale uint64
	for _, c := range cd.Clients {
		totalConf += c.ConfirmedDeaths
		totalProv += c.ProvisionalDeaths
		totalStale += c.StaleTokenRejects
	}
	if totalConf != numScopes/2 || totalProv != numScopes/2 || totalStale != numScopes {
		t.Fatalf("client totals conf=%d prov=%d stale=%d, want %d/%d/%d",
			totalConf, totalProv, totalStale, numScopes/2, numScopes/2, numScopes)
	}
}

func TestTelemetrySharded_WindowPhaseLockstepAndEmptyClientWindow(t *testing.T) {
	tbl, _, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	tt := tbl.telemetry
	t0 := clk.NowMS()

	// Pick two pointers hashing to distinct shards.
	ptrA := perfTestPtr(1, 2, 3, 1, 1)
	var ptrB queue.PointerKey
	for fn := uint64(2); ; fn++ {
		cand := perfTestPtr(1, 2, 3, fn, 1)
		if telemetryShardIndex(cand.Scope.L4) != telemetryShardIndex(ptrA.Scope.L4) {
			ptrB = cand
			break
		}
	}

	// Both shards start at t0 (no client death/stale-reject events).
	tt.RecordEnqueue(t0, ptrA, 1, nil)
	tt.RecordEnqueue(t0, ptrB, 2, nil)

	// Verify empty client window never initializes clientCurStartMS on snapshot.
	snap0 := tbl.TelemetrySnapshot(t0+10_000, queue.TopKOptions{TopN: 10})
	if math.Abs(snap0.WindowSeconds-10.0) > 0.01 {
		t.Fatalf("WindowSeconds at t0+10s = %.3f, want 10.0", snap0.WindowSeconds)
	}
	tt.clientMu.Lock()
	clientStart := tt.clientCurStartMS
	tt.clientMu.Unlock()
	if clientStart != 0 {
		t.Fatalf("TelemetrySnapshot initialized clientCurStartMS=%d with zero client events", clientStart)
	}

	// Keep shard A active across 3 window boundaries while shard B stays idle
	// for >= 2*topKWindowMS, then send an event to shard B mid-window (+60s).
	for step := int64(1); step <= 3; step++ {
		tt.RecordEnqueue(t0+step*topKWindowMS+1_000, ptrA, uint64(100+step), nil)
	}
	tMid := t0 + 3*topKWindowMS + 60_000
	tt.RecordEnqueue(tMid, ptrB, 200, nil)

	sA := tt.shardOf(ptrA.Scope.L4)
	sB := tt.shardOf(ptrB.Scope.L4)
	sA.mu.Lock()
	startA := sA.curStartMS
	sA.mu.Unlock()
	sB.mu.Lock()
	startB := sB.curStartMS
	sB.mu.Unlock()
	wantStart := t0 + 3*topKWindowMS
	if startA != wantStart || startB != wantStart {
		t.Fatalf("shard phase drift after >=2*topKWindowMS idle gap: startA=%d startB=%d want=%d",
			startA, startB, wantStart)
	}

	// Snapshot at tMid should have WindowSeconds == 360s (5m prev + 60s cur),
	// never inflated by out-of-phase shards or empty client windows.
	snapMid := tbl.TelemetrySnapshot(tMid, queue.TopKOptions{TopN: 10})
	if math.Abs(snapMid.WindowSeconds-360.0) > 0.01 {
		t.Fatalf("WindowSeconds at tMid = %.3f, want 360.0", snapMid.WindowSeconds)
	}

	// Skewed zero-L4 workload: all scopes land on the same shard and must still
	// retain up to maxTelemetryScopes (not capped at 64/shard).
	tt.Clear()
	for i := 1; i <= 200; i++ {
		var sc queue.ScopePath
		sc.L1[0] = byte(i)
		sc.L2[0] = byte(i >> 8)
		sc.L2[1] = byte(i)
		// L4 stays all-zero -> all 200 map to the exact same telemetry shard.
		tt.RecordAck(t0, queue.PointerKey{Scope: sc, KeyHash: uint64(i)}, 5)
	}
	_, fnCount := tt.curScopeCounts()
	if fnCount != 200 {
		t.Fatalf("zero-L4 skewed workload retained %d funcLL scopes, want 200", fnCount)
	}
}
