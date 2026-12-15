package engine

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

func TestBucketTelemetry_RawKeyHashVsBoundedBuckets(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	// Two functions under the same account so we can test FilterScope(ScopeLevelL4).
	var fnScope queue.ScopePath
	fnScope.L1[0] = 1
	fnScope.L2[0] = 2
	fnScope.L3[0] = 3
	fnScope.L4[0] = 4

	var otherScope queue.ScopePath
	otherScope.L1[0] = 1
	otherScope.L2[0] = 2
	otherScope.L3[0] = 3
	otherScope.L4[0] = 99

	const numBuckets = 4
	const totalDistinctUsers = 200
	whaleSample := []byte("user_id=whale")
	whaleRawHash := xxhash.Sum64(whaleSample)
	whaleBucketIdx := whaleRawHash % numBuckets

	var bucketPtrs [numBuckets]queue.PointerKey
	for b := uint64(0); b < numBuckets; b++ {
		bucketPtrs[b] = queue.PointerKey{
			Scope:    fnScope,
			BucketID: 1,
			KeyHash:  b,
		}
	}

	// Enqueue 199 distinct user_id keys modulo'd into 4 bounded buckets,
	// plus 1 whale key (the 200th distinct key) enqueued 40 times so its
	// bucket dominates depth, cardinality (or shares ~50), and burndown!
	// Also add 25 extra distinct keys directly onto the whale bucket so it
	// strictly wins TopBucketsByCardinality as well.
	itemSeq := 0
	for u := 0; u < totalDistinctUsers-1; u++ {
		sample := []byte(fmt.Sprintf("user_id=u-%04d", u))
		rawHash := xxhash.Sum64(sample)
		bIdx := rawHash % numBuckets
		itemSeq++
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:    bucketPtrs[bIdx],
			ItemID:     []byte(fmt.Sprintf("item-%d", itemSeq)),
			GroupID:    gid,
			AtMS:       now + int64(itemSeq),
			RawKeyHash: rawHash,
			KeySample:  sample,
		}); err != nil {
			t.Fatalf("Enqueue user %d: %v", u, err)
		}
	}

	// Push 40 items for user_id=whale into whaleBucketIdx.
	for w := 0; w < 40; w++ {
		itemSeq++
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:    bucketPtrs[whaleBucketIdx],
			ItemID:     []byte(fmt.Sprintf("whale-item-%d", w)),
			GroupID:    gid,
			AtMS:       now + int64(itemSeq),
			RawKeyHash: whaleRawHash,
			KeySample:  whaleSample,
		}); err != nil {
			t.Fatalf("Enqueue whale %d: %v", w, err)
		}
	}

	// Also push 3 items onto an unrelated function (otherScope) to verify FilterScope.
	otherPtr := queue.PointerKey{Scope: otherScope, BucketID: 1, KeyHash: 7}
	for k := 0; k < 3; k++ {
		sample := []byte(fmt.Sprintf("other_key=%d", k))
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:    otherPtr,
			ItemID:     []byte(fmt.Sprintf("other-%d", k)),
			GroupID:    gid,
			AtMS:       now + int64(k),
			RawKeyHash: xxhash.Sum64(sample),
			KeySample:  sample,
		}); err != nil {
			t.Fatalf("Enqueue other %d: %v", k, err)
		}
	}

	// Claim & ack 2 items from the whale bucket with 100ms execution time so
	// completion rate & burndown are known!
	for i := 0; i < 2; i++ {
		clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:     bucketPtrs[whaleBucketIdx],
			MaxItems:    1,
			LookaheadMS: 5_000,
			LeaseTTLMS:  10_000,
		})
		if err != nil || len(clm.Items) != 1 {
			t.Fatalf("ClaimBatch whale %d: len=%d err=%v", i, len(clm.Items), err)
		}
		clk.Advance(100 * time.Millisecond)
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: clm.Items[0].ItemIDHash,
			LeaseToken: clm.Items[0].LeaseToken,
		}); err != nil {
			t.Fatalf("AckLease whale %d: %v", i, err)
		}
	}

	// 1. Verify group HLL sees ~200 distinct raw keys (NOT 4!).
	gs, ok := tbl.GroupSketches(fnScope.L4)
	if !ok {
		t.Fatalf("GroupSketches(fnScope.L4) missing")
	}
	if gs.EstimatedUniqueKeys < 170 || gs.EstimatedUniqueKeys > 230 {
		t.Fatalf("GroupSketches EstimatedUniqueKeys = %.1f, want ~200 (not 4!)", gs.EstimatedUniqueKeys)
	}

	// 2. Verify only 4 active pointers exist for fnScope.
	scStats := tbl.ScopeStats(fnScope, queue.ScopeLevelL4)
	if scStats.PointerCount != numBuckets {
		t.Fatalf("ScopeStats PointerCount = %d, want %d", scStats.PointerCount, numBuckets)
	}

	// 3. Inspect each bucket: EstCardinality sums to ~200, and whale bucket's
	//    TopKeys[0] identifies user_id=whale!
	var sumBucketCard float64
	for b := 0; b < numBuckets; b++ {
		bi, found := tbl.InspectBucket(bucketPtrs[b])
		if !found {
			t.Fatalf("InspectBucket[%d] not found", b)
		}
		if bi.EstCardinality < 25 || bi.EstCardinality > 85 {
			t.Fatalf("bucket %d EstCardinality = %.1f, want ~50", b, bi.EstCardinality)
		}
		sumBucketCard += bi.EstCardinality
	}
	if sumBucketCard < 160 || sumBucketCard > 240 {
		t.Fatalf("sum of bucket EstCardinality = %.1f, want ~200", sumBucketCard)
	}

	whaleInsp, ok := tbl.InspectBucket(bucketPtrs[whaleBucketIdx])
	if !ok {
		t.Fatalf("InspectBucket(whale) not found")
	}
	if len(whaleInsp.TopKeys) == 0 || !bytes.Equal(whaleInsp.TopKeys[0].KeySample, whaleSample) {
		t.Fatalf("whale bucket TopKeys[0] = %+v, want %q", whaleInsp.TopKeys, whaleSample)
	}
	if whaleInsp.TopKeys[0].Count < 40 || whaleInsp.TopKeys[0].Count-whaleInsp.TopKeys[0].Error > 40 {
		t.Fatalf("whale TopKeys[0] Space-Saving bounds violated: Count=%d Error=%d, want Count-Error <= 40 <= Count",
			whaleInsp.TopKeys[0].Count, whaleInsp.TopKeys[0].Error)
	}
	if !whaleInsp.BurndownKnown || whaleInsp.EstBurndownSec <= 0 || whaleInsp.BurndownSource != "bucket_rate" {
		t.Fatalf("whale burndown unexpected: sec=%.2f known=%v src=%q", whaleInsp.EstBurndownSec, whaleInsp.BurndownKnown, whaleInsp.BurndownSource)
	}

	// Push 30 more unique keys into whale bucket so whale bucket strictly leads
	// Depth, Cardinality, AND Burndown simultaneously.
	for extra := 0; extra < 30; extra++ {
		sample := []byte(fmt.Sprintf("user_id=whale-extra-%d", extra))
		itemSeq++
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:    bucketPtrs[whaleBucketIdx],
			ItemID:     []byte(fmt.Sprintf("extra-item-%d", extra)),
			GroupID:    gid,
			AtMS:       now + int64(itemSeq),
			RawKeyHash: xxhash.Sum64(sample),
			KeySample:  sample,
		}); err != nil {
			t.Fatalf("Enqueue extra %d: %v", extra, err)
		}
	}

	// 4. Verify TelemetrySnapshot TopBucketsByDepth, TopBucketsByCardinality,
	//    TopBucketsByBurndown rank the whale bucket #1 and FilterScope works cleanly.
	snap := tbl.TelemetrySnapshot(clk.NowMS(), queue.TopKOptions{
		TopN:        10,
		FilterScope: &fnScope,
		FilterLevel: queue.ScopeLevelL4,
	})
	if len(snap.TopBucketsByDepth) != numBuckets {
		t.Fatalf("TopBucketsByDepth len = %d, want %d (otherScope must be filtered out)", len(snap.TopBucketsByDepth), numBuckets)
	}
	for _, e := range snap.TopBucketsByDepth {
		if e.Pointer.Scope.L4 != fnScope.L4 {
			t.Fatalf("FilterScope leaked scope %x", e.Pointer.Scope.L4)
		}
		if len(e.TopKeys) > bucketRankingTopKeysCap {
			t.Fatalf("TopKeys len = %d, want <= %d", len(e.TopKeys), bucketRankingTopKeysCap)
		}
	}
	if snap.TopBucketsByDepth[0].Pointer != bucketPtrs[whaleBucketIdx] {
		t.Fatalf("TopBucketsByDepth[0] = %+v, want whale bucket %+v", snap.TopBucketsByDepth[0].Pointer, bucketPtrs[whaleBucketIdx])
	}
	if snap.TopBucketsByCardinality[0].Pointer != bucketPtrs[whaleBucketIdx] {
		t.Fatalf("TopBucketsByCardinality[0] = %+v, want whale bucket %+v", snap.TopBucketsByCardinality[0].Pointer, bucketPtrs[whaleBucketIdx])
	}
	if len(snap.TopBucketsByBurndown) == 0 || snap.TopBucketsByBurndown[0].Pointer != bucketPtrs[whaleBucketIdx] {
		t.Fatalf("TopBucketsByBurndown[0] = %+v, want whale bucket %+v", snap.TopBucketsByBurndown, bucketPtrs[whaleBucketIdx])
	}

	// 5. Drain ALL items from the 4 buckets and verify every pointer is pruned (0 bytes!).
	for b := 0; b < numBuckets; b++ {
		for {
			clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:     bucketPtrs[b],
				MaxItems:    64,
				LookaheadMS: 60_000,
				LeaseTTLMS:  10_000,
			})
			if err != nil {
				t.Fatalf("drain ClaimBatch[%d]: %v", b, err)
			}
			if len(clm.Items) == 0 {
				break
			}
			for _, it := range clm.Items {
				if err := tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
				}); err != nil {
					t.Fatalf("drain AckLease: %v", err)
				}
			}
		}
	}

	if afterStats := tbl.ScopeStats(fnScope, queue.ScopeLevelL4); afterStats.PointerCount != 0 {
		t.Fatalf("after drain ScopeStats PointerCount = %d, want 0", afterStats.PointerCount)
	}
	for b := 0; b < numBuckets; b++ {
		if _, found := tbl.InspectBucket(bucketPtrs[b]); found {
			t.Fatalf("bucket %d still present in st.ptrs after drain (must be pruned to 0 bytes)", b)
		}
	}
}

func TestBucketTelemetry_SingleKeyEnterpriseZeroSketchAlloc(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	const enterpriseBuckets = 500
	const modMask = (uint64(1) << 21) - 1

	ptrs := make([]queue.PointerKey, 0, enterpriseBuckets)
	usedKeyHash := make(map[uint64]bool, enterpriseBuckets)

	for i := 0; i < enterpriseBuckets; i++ {
		sample := []byte(fmt.Sprintf("enterprise-tenant-%d", i))
		rawHash := xxhash.Sum64(sample)
		kh := rawHash & modMask
		// Guarantee distinct bucket slot so each bucket is strictly single-key.
		for usedKeyHash[kh] {
			rawHash++
			kh = rawHash & modMask
		}
		usedKeyHash[kh] = true

		ptr := makeScopedPtr(10, 20, 30, 40, 1, kh)
		ptrs = append(ptrs, ptr)

		// Enqueue 2 items with the SAME rawKeyHash onto this bucket.
		for j := 0; j < 2; j++ {
			if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer:    ptr,
				ItemID:     []byte(fmt.Sprintf("ent-%d-%d", i, j)),
				GroupID:    gid,
				AtMS:       now + int64(j),
				RawKeyHash: rawHash,
			}); err != nil {
				t.Fatalf("Enqueue ent-%d-%d: %v", i, j, err)
			}
		}
	}

	// Verify ps.sketch == nil on EVERY single one of the 500 Enterprise buckets,
	// and EstCardinality == 1!
	for idx, ptr := range ptrs {
		st := tbl.stripeOf(ptr)
		st.mu.Lock()
		ps := st.ptrs[ptr]
		if ps == nil {
			st.mu.Unlock()
			t.Fatalf("bucket %d missing from st.ptrs", idx)
		}
		hasSketch := ps.sketch != nil
		card := ps.estCardinalityLocked()
		count := ps.firstKeyCount
		st.mu.Unlock()

		if hasSketch {
			t.Fatalf("single-key Enterprise bucket %d allocated non-nil sketch!", idx)
		}
		if card != 1 {
			t.Fatalf("single-key Enterprise bucket %d EstCardinality = %.1f, want 1", idx, card)
		}
		if count != 2 {
			t.Fatalf("single-key Enterprise bucket %d firstKeyCount = %d, want 2", idx, count)
		}
	}
}

func TestBucketTelemetry_BurndownAndInspectItem_HotColdInProgL0(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(101))
	coldFS := sim.NewSimFS(sim.NewRand(202))

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	defer func() { _ = w.Close() }()

	cold, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 16 << 10,
		MaxStagingBytes:       128 << 10,
		MaxDedicatedBuffers:   1,
	})
	if err != nil {
		t.Fatalf("coldqueue.Open: %v", err)
	}
	defer func() { _ = cold.Close() }()

	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:     1,
		VShard:      1,
		WAL:         w,
		Cold:        cold,
		Clock:       clk,
		AutoPersist: true,
		MaxKHot:     4,
		MinKHot:     4,
	})
	if err != nil {
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() { _ = sh.Close() }()
	tbl := sh.Table()

	ptr := makeScopedPtr(5, 6, 7, 8, 1, 777)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	// 1. Enqueue 30 immediate items (large enough payload ~4 KiB so cold spills
	//    span multiple cold segments when flushed!).
	payload4K := bytes.Repeat([]byte("A"), 4096)
	var immIDs []queue.ItemKey
	for i := 0; i < 30; i++ {
		r, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:    ptr,
			ItemID:     []byte(fmt.Sprintf("imm-%02d", i)),
			GroupID:    gid,
			AtMS:       now + int64(i*10),
			Payload:    payload4K,
			RawKeyHash: xxhash.Sum64([]byte(fmt.Sprintf("k-%d", i%3))),
			KeySample:  []byte(fmt.Sprintf("k-%d", i%3)),
		})
		if err != nil {
			t.Fatalf("Enqueue imm-%02d: %v", i, err)
		}
		immIDs = append(immIDs, r.ItemIDHash)
	}

	// Flush coldqueue + checkpoint so early cold segments are sealed on disk (0x11)
	// and enqueue another batch so a second segment exists!
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint 1: %v", err)
	}
	for i := 30; i < 45; i++ {
		r, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:    ptr,
			ItemID:     []byte(fmt.Sprintf("imm-%02d", i)),
			GroupID:    gid,
			AtMS:       now + int64(i*10),
			Payload:    payload4K,
			RawKeyHash: xxhash.Sum64([]byte(fmt.Sprintf("k-%d", i%3))),
			KeySample:  []byte(fmt.Sprintf("k-%d", i%3)),
		})
		if err != nil {
			t.Fatalf("Enqueue imm-%02d: %v", i, err)
		}
		immIDs = append(immIDs, r.ItemIDHash)
	}
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint 2: %v", err)
	}

	// 2. Enqueue 3 L0 future items (+20s, +25s, +30s).
	var l0IDs []queue.ItemKey
	for i := 0; i < 3; i++ {
		r, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:    ptr,
			ItemID:     []byte(fmt.Sprintf("l0-%d", i)),
			GroupID:    gid,
			AtMS:       now + int64(20_000+i*5_000),
			Payload:    []byte("future"),
			RawKeyHash: xxhash.Sum64([]byte("k-0")),
			KeySample:  []byte("k-0"),
		})
		if err != nil {
			t.Fatalf("Enqueue l0-%d: %v", i, err)
		}
		l0IDs = append(l0IDs, r.ItemIDHash)
	}

	// 3. Claim & ack 5 items with 100ms simulated execution time each so
	//    emaExecMS == 100ms and CompletionRate > 0!
	for i := 0; i < 5; i++ {
		clm, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    1,
			LookaheadMS: 5_000,
			LeaseTTLMS:  10_000,
		})
		if err != nil || len(clm.Items) != 1 {
			t.Fatalf("ClaimBatch warmup %d: len=%d err=%v", i, len(clm.Items), err)
		}
		clk.Advance(100 * time.Millisecond)
		if err := tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: clm.Items[0].ItemIDHash,
			LeaseToken: clm.Items[0].LeaseToken,
		}); err != nil {
			t.Fatalf("AckLease warmup %d: %v", i, err)
		}
	}

	// 4. Claim 1 item and keep it InProg (advance 40ms into execution).
	inProgClaim, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    1,
		LookaheadMS: 5_000,
		LeaseTTLMS:  10_000,
	})
	if err != nil || len(inProgClaim.Items) != 1 {
		t.Fatalf("ClaimBatch inProg: len=%d err=%v", len(inProgClaim.Items), err)
	}
	inProgID := inProgClaim.Items[0].ItemIDHash
	clk.Advance(40 * time.Millisecond)

	// Re-spill to ensure K_hot=4 stays hot while the rest remain in Cold!
	if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
		t.Fatalf("FlushAndCheckpoint 3: %v", err)
	}

	// Inspect bucket via Shard delegation and verify counts & metrics.
	bi, ok := sh.InspectBucket(ptr)
	if !ok {
		t.Fatalf("Shard.InspectBucket returned false")
	}
	if math.Abs(bi.MeanExecTimeMS-100.0) > 1.0 {
		t.Fatalf("MeanExecTimeMS = %.2f, want ~100.0", bi.MeanExecTimeMS)
	}
	if bi.CompletionRate <= 0 {
		t.Fatalf("CompletionRate = %.4f, want > 0", bi.CompletionRate)
	}
	if !bi.BurndownKnown || bi.EstBurndownSec <= 0 {
		t.Fatalf("Burndown = (%.2f, %v, %q), want known > 0", bi.EstBurndownSec, bi.BurndownKnown, bi.BurndownSource)
	}
	if bi.HotCount == 0 || bi.ColdCount == 0 || bi.L0Count != 3 || bi.InProgCount != 1 {
		t.Fatalf("unexpected bucket tier counts: hot=%d cold=%d l0=%d inProg=%d",
			bi.HotCount, bi.ColdCount, bi.L0Count, bi.InProgCount)
	}

	// 5. Inspect InProg item via Shard.InspectItem: Position == 0, remaining finish ETA ~ 0.06s.
	inProgInsp, err := sh.InspectItem(ctx, inProgID)
	if err != nil {
		t.Fatalf("InspectItem(inProg): %v", err)
	}
	if inProgInsp.Item.Location != queue.ItemLocInProg || inProgInsp.Position != 0 || !inProgInsp.PositionExact {
		t.Fatalf("inProg inspect: loc=%d pos=%d exact=%v", inProgInsp.Item.Location, inProgInsp.Position, inProgInsp.PositionExact)
	}
	if !inProgInsp.ETAKnown || inProgInsp.EstStartETASec != 0 || math.Abs(inProgInsp.EstFinishETASec-0.06) > 0.015 {
		t.Fatalf("inProg ETA: known=%v start=%.4f finish=%.4f src=%q",
			inProgInsp.ETAKnown, inProgInsp.EstStartETASec, inProgInsp.EstFinishETASec, inProgInsp.ETASource)
	}

	// 6. Inspect remaining immediate items (Hot + Cold across segments) and L0 items:
	//    verify exact contiguous positions 0, 1, 2, ..., and monotonically increasing ETAs!
	remainingImm := immIDs[6:] // 5 acked + 1 inProg = 6 popped from head
	var sawHot, sawCold int
	var prevStartETA, prevFinishETA float64
	for wantPos, id := range remainingImm {
		insp, err := tbl.InspectItem(ctx, id)
		if err != nil {
			t.Fatalf("InspectItem(imm[%d]): %v", wantPos, err)
		}
		if insp.Item.Location == queue.ItemLocHot {
			sawHot++
		} else if insp.Item.Location == queue.ItemLocCold {
			sawCold++
		} else {
			t.Fatalf("imm[%d] unexpected location %d", wantPos, insp.Item.Location)
		}
		if insp.Position != int64(wantPos) || !insp.PositionExact {
			t.Fatalf("imm[%d] (loc=%d): pos=%d exact=%v, want %d, true",
				wantPos, insp.Item.Location, insp.Position, insp.PositionExact, wantPos)
		}
		if !insp.ETAKnown {
			t.Fatalf("imm[%d] ETAKnown=false", wantPos)
		}
		if wantPos > 0 {
			if insp.EstStartETASec <= prevStartETA {
				t.Fatalf("imm[%d] EstStartETASec=%.4f not strictly increasing vs prev=%.4f",
					wantPos, insp.EstStartETASec, prevStartETA)
			}
			if insp.EstFinishETASec <= prevFinishETA {
				t.Fatalf("imm[%d] EstFinishETASec=%.4f not strictly increasing vs prev=%.4f",
					wantPos, insp.EstFinishETASec, prevFinishETA)
			}
		}
		prevStartETA = insp.EstStartETASec
		prevFinishETA = insp.EstFinishETASec
	}
	if sawHot == 0 || sawCold == 0 {
		t.Fatalf("expected both Hot and Cold items, got sawHot=%d sawCold=%d", sawHot, sawCold)
	}

	// 7. Inspect L0 future items: verify Position and ScheduledWaitMS.
	for i, id := range l0IDs {
		insp, err := tbl.InspectItem(ctx, id)
		if err != nil {
			t.Fatalf("InspectItem(l0[%d]): %v", i, err)
		}
		if insp.Item.Location != queue.ItemLocL0 {
			t.Fatalf("l0[%d] location = %d, want ItemLocL0", i, insp.Item.Location)
		}
		wantPos := int64(len(remainingImm) + i)
		if insp.Position != wantPos {
			t.Fatalf("l0[%d] pos = %d, want %d", i, insp.Position, wantPos)
		}
		if insp.ScheduledWaitMS <= 10_000 {
			t.Fatalf("l0[%d] ScheduledWaitMS = %d, want > 10000", i, insp.ScheduledWaitMS)
		}
		if !insp.ETAKnown || insp.EstStartETASec < float64(insp.ScheduledWaitMS)/1000.0 {
			t.Fatalf("l0[%d] ETA invalid: known=%v start=%.3f schedMS=%d",
				i, insp.ETAKnown, insp.EstStartETASec, insp.ScheduledWaitMS)
		}
		if insp.EstFinishETASec <= insp.EstStartETASec {
			t.Fatalf("l0[%d] EstFinishETASec=%.3f <= EstStartETASec=%.3f",
				i, insp.EstFinishETASec, insp.EstStartETASec)
		}
	}

	// 8. Advance clock by 65 seconds with no completions -> per-bucket
	//    CompletionRate decays smoothly to 0, falling back to bucket_exec_time!
	clk.Advance(65 * time.Second)
	biDecayed, ok := tbl.InspectBucket(ptr)
	if !ok {
		t.Fatalf("InspectBucket after 65s returned false")
	}
	if biDecayed.CompletionRate != 0 {
		t.Fatalf("CompletionRate after 65s idle = %.4f, want 0", biDecayed.CompletionRate)
	}
	if !biDecayed.BurndownKnown || biDecayed.BurndownSource != "bucket_exec_time" {
		t.Fatalf("after 65s idle burndown = (%.2f, %v, %q), want known bucket_exec_time",
			biDecayed.EstBurndownSec, biDecayed.BurndownKnown, biDecayed.BurndownSource)
	}

	// 9. Test MergeTopKSnapshots across two tables for TopBucketsByDepth/Cardinality/Burndown.
	tbl2, _, clk2, _, _ := newTestTable(t)
	defer func() { _ = tbl2.Close() }()
	ptr2 := makeScopedPtr(5, 6, 7, 8, 1, 888)
	now2 := clk2.NowMS()
	gid2 := makeGroupIDWithTS(now2, 2)
	for i := 0; i < 80; i++ {
		sample := []byte(fmt.Sprintf("shard2-key-%d", i))
		if _, err := tbl2.Enqueue(ctx, queue.EnqueueReq{
			Pointer:    ptr2,
			ItemID:     []byte(fmt.Sprintf("s2-%d", i)),
			GroupID:    gid2,
			AtMS:       now2 + int64(i),
			RawKeyHash: xxhash.Sum64(sample),
			KeySample:  sample,
		}); err != nil {
			t.Fatalf("tbl2 Enqueue %d: %v", i, err)
		}
	}
	// Claim & ack 1 item on tbl2 with 500ms exec time so tbl2 has a large burndown.
	clm2, err := tbl2.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr2, MaxItems: 1, LeaseTTLMS: 10_000})
	if err != nil || len(clm2.Items) != 1 {
		t.Fatalf("tbl2 ClaimBatch: len=%d err=%v", len(clm2.Items), err)
	}
	clk2.Advance(500 * time.Millisecond)
	if err := tbl2.AckLease(ctx, queue.AckLeaseReq{ItemIDHash: clm2.Items[0].ItemIDHash, LeaseToken: clm2.Items[0].LeaseToken}); err != nil {
		t.Fatalf("tbl2 AckLease: %v", err)
	}

	snap1 := tbl.TelemetrySnapshot(clk.NowMS(), queue.TopKOptions{TopN: 10})
	snap2 := tbl2.TelemetrySnapshot(clk2.NowMS(), queue.TopKOptions{TopN: 10})
	merged := MergeTopKSnapshots(snap1, snap2)

	if len(merged.TopBucketsByDepth) != 2 {
		t.Fatalf("merged TopBucketsByDepth len = %d, want 2", len(merged.TopBucketsByDepth))
	}
	if merged.TopBucketsByDepth[0].Pointer != ptr2 || merged.TopBucketsByDepth[1].Pointer != ptr {
		t.Fatalf("merged TopBucketsByDepth order unexpected: %+v, %+v",
			merged.TopBucketsByDepth[0].Pointer, merged.TopBucketsByDepth[1].Pointer)
	}
	if len(merged.TopBucketsByCardinality) != 2 || merged.TopBucketsByCardinality[0].Pointer != ptr2 {
		t.Fatalf("merged TopBucketsByCardinality unexpected: %+v", merged.TopBucketsByCardinality)
	}
	if len(merged.TopBucketsByBurndown) != 2 || merged.TopBucketsByBurndown[0].Pointer != ptr2 {
		t.Fatalf("merged TopBucketsByBurndown unexpected: %+v", merged.TopBucketsByBurndown)
	}
}

func TestBucketTelemetry_ConsolidatedSidebandAndClientDeaths(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)
	defer func() { _ = tbl.Close() }()

	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)
	ptr := makeScopedPtr(11, 12, 13, 14, 1, 7)

	// 1. Enqueue with piggybacked PriorityHint ([OpSetScopePriority, OpEnqueue])
	//    verifies sideband observeRawKeyLocked runs under st.mu in applyEnqueueLocked.
	k1 := []byte("prio-key-1")
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:      ptr,
		ItemID:       []byte("it-prio-1"),
		GroupID:      gid,
		AtMS:         now,
		PriorityHint: 200,
		RawKeyHash:   xxhash.Sum64(k1),
		KeySample:    k1,
	}); err != nil {
		t.Fatalf("Enqueue with PriorityHint: %v", err)
	}

	// 2. Claim & CommitLease with 1 successor (inline single sideband) and then
	//    Claim & CommitLease with 2 successors (obsMulti sideband).
	clm1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   1,
		LeaseTTLMS: 5_000,
		ClientID:   "worker-A",
	})
	if err != nil || len(clm1.Items) != 1 {
		t.Fatalf("ClaimBatch 1: len=%d err=%v", len(clm1.Items), err)
	}
	clk.Advance(25 * time.Millisecond)

	k2 := []byte("commit-single-key")
	if _, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
		Ack: queue.AckLeaseReq{
			ItemIDHash: clm1.Items[0].ItemIDHash,
			LeaseToken: clm1.Items[0].LeaseToken,
			ClientID:   "worker-A",
		},
		Next: []queue.EnqueueReq{
			{
				Pointer:    ptr,
				ItemID:     []byte("it-commit-1"),
				GroupID:    gid,
				AtMS:       clk.NowMS(),
				RawKeyHash: xxhash.Sum64(k2),
				KeySample:  k2,
			},
		},
	}); err != nil {
		t.Fatalf("CommitLease single successor: %v", err)
	}

	clm2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   1,
		LeaseTTLMS: 5_000,
		ClientID:   "worker-A",
	})
	if err != nil || len(clm2.Items) != 1 {
		t.Fatalf("ClaimBatch 2: len=%d err=%v", len(clm2.Items), err)
	}
	clk.Advance(30 * time.Millisecond)

	k3 := []byte("commit-multi-key-3")
	k4 := []byte("commit-multi-key-4")
	if _, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
		Ack: queue.AckLeaseReq{
			ItemIDHash: clm2.Items[0].ItemIDHash,
			LeaseToken: clm2.Items[0].LeaseToken,
			ClientID:   "worker-A",
		},
		Next: []queue.EnqueueReq{
			{
				Pointer:    ptr,
				ItemID:     []byte("it-commit-2a"),
				GroupID:    gid,
				AtMS:       clk.NowMS(),
				RawKeyHash: xxhash.Sum64(k3),
				KeySample:  k3,
			},
			{
				Pointer:    ptr,
				ItemID:     []byte("it-commit-2b"),
				GroupID:    gid,
				AtMS:       clk.NowMS() + L0ImmediateHorizonMS + 10_000, // L0 path
				RawKeyHash: xxhash.Sum64(k4),
				KeySample:  k4,
			},
		},
	}); err != nil {
		t.Fatalf("CommitLease multi successor: %v", err)
	}

	bi, ok := tbl.InspectBucket(ptr)
	if !ok {
		t.Fatalf("InspectBucket missing")
	}
	if bi.TotalObserved != 4 {
		t.Fatalf("InspectBucket TotalObserved = %d, want 4 (1 Enqueue + 1 single CommitLease + 2 multi CommitLease)", bi.TotalObserved)
	}
	if bi.EstCardinality < 3.0 || bi.EstCardinality > 5.0 {
		t.Fatalf("InspectBucket EstCardinality = %.2f, want ~4", bi.EstCardinality)
	}

	gs, ok := tbl.GroupSketches(ptr.Scope.L4)
	if !ok || gs.TotalObserved != 4 {
		t.Fatalf("GroupSketches ok=%v TotalObserved=%d, want 4", ok, gs.TotalObserved)
	}

	// 3. Stale token reject + scavenge update BOTH ClientDeathStats and TelemetrySnapshot.TopDeadClients.
	clm3, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:    ptr,
		MaxItems:   1,
		LeaseTTLMS: 1_000,
		ClientID:   "worker-dead",
	})
	if err != nil || len(clm3.Items) != 1 {
		t.Fatalf("ClaimBatch 3: len=%d err=%v", len(clm3.Items), err)
	}
	clk.Advance(2 * time.Second)
	scav, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 10})
	if err != nil || scav.ConfirmedRequeued != 1 {
		t.Fatalf("Scavenge: %+v err=%v", scav, err)
	}
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: clm3.Items[0].ItemIDHash,
		LeaseToken: clm3.Items[0].LeaseToken,
		ClientID:   "worker-dead",
	}); err != queue.ErrInvalidLease {
		t.Fatalf("stale AckLease err = %v, want ErrInvalidLease", err)
	}

	cds := tbl.ClientDeathStats()
	var foundCD bool
	for _, c := range cds.Clients {
		if c.ClientID == "worker-dead" {
			foundCD = true
			if c.ConfirmedDeaths != 1 || c.StaleTokenRejects != 1 || c.ActiveLeases != 0 {
				t.Fatalf("ClientDeathStats worker-dead = %+v, want confirmed=1 stale=1 active=0", c)
			}
		}
	}
	if !foundCD {
		t.Fatalf("worker-dead missing from ClientDeathStats: %+v", cds.Clients)
	}
	snap := tbl.TelemetrySnapshot(clk.NowMS(), queue.TopKOptions{TopN: 10})
	var foundTopDead bool
	for _, c := range snap.TopDeadClients {
		if c.ClientID == "worker-dead" {
			foundTopDead = true
			if c.ConfirmedDeaths != 1 || c.StaleTokenRejects != 1 {
				t.Fatalf("TelemetrySnapshot.TopDeadClients worker-dead = %+v, want confirmed=1 stale=1", c)
			}
		}
	}
	if !foundTopDead {
		t.Fatalf("worker-dead missing from TelemetrySnapshot.TopDeadClients: %+v", snap.TopDeadClients)
	}

	// 4. Staged/deferred commit (AutoCommit=false): mutating caller KeySample
	//    after Enqueue returns must not corrupt or race with deferred apply.
	logAsync := NewLocalLog()
	logAsync.AutoCommit = false
	tblAsync, err := NewTable(TableOptions{VShard: 1, Log: logAsync, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable async: %v", err)
	}
	defer func() { _ = tblAsync.Close() }()
	logAsync.BindTable(tblAsync)

	mutSample := []byte("immutable-sample-copy")
	resp, err := tblAsync.Enqueue(ctx, queue.EnqueueReq{
		Pointer:    ptr,
		ItemID:     []byte("it-async-1"),
		GroupID:    gid,
		AtMS:       clk.NowMS(),
		RawKeyHash: xxhash.Sum64(mutSample),
		KeySample:  mutSample,
	})
	if err != nil {
		t.Fatalf("async Enqueue: %v", err)
	}
	copy(mutSample, "XXXXXXXXXXXXXXXXXXXXX")
	if err := tblAsync.Commit(resp.LSN); err != nil {
		t.Fatalf("async Commit: %v", err)
	}
	biAsync, ok := tblAsync.InspectBucket(ptr)
	if !ok || len(biAsync.TopKeys) != 1 || string(biAsync.TopKeys[0].KeySample) != "immutable-sample-copy" {
		t.Fatalf("async InspectBucket TopKeys = %+v, want immutable-sample-copy", biAsync.TopKeys)
	}
}

func requireApplyTelemetryFlushed(t *testing.T, tbl *Table, step string) {
	t.Helper()
	tbl.cmu.Lock()
	n := len(tbl.applyTelem)
	tbl.cmu.Unlock()
	if n != 0 {
		t.Fatalf("%s left %d buffered telemetry entries", step, n)
	}
}

func TestBucketTelemetry_ApplyBufferFlushedAfterEachOp(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)
	ptr := makePtr(1, 1, 1)
	other := makePtr(1, 1, 2)

	for i := 0; i < 8; i++ {
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("it-%d", i)),
			GroupID: gid,
			AtMS:    now,
		}); err != nil {
			t.Fatalf("Enqueue %d: %v", i, err)
		}
		requireApplyTelemetryFlushed(t, tbl, "Enqueue")
	}
	claimed, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:  ptr,
		MaxItems: 6,
		ClientID: "worker-1",
	})
	if err != nil || len(claimed.Items) != 6 {
		t.Fatalf("ClaimBatch = %d items, err %v", len(claimed.Items), err)
	}
	requireApplyTelemetryFlushed(t, tbl, "ClaimBatch")

	it := claimed.Items
	if err := tbl.AckLease(ctx, queue.AckLeaseReq{
		ItemIDHash: it[0].ItemIDHash,
		LeaseToken: it[0].LeaseToken,
		ClientID:   "worker-1",
	}); err != nil {
		t.Fatalf("AckLease: %v", err)
	}
	requireApplyTelemetryFlushed(t, tbl, "AckLease")
	if err := tbl.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: it[1].ItemIDHash,
		LeaseToken: it[1].LeaseToken,
		NewAtMS:    now,
		NewPointer: &other,
		ClientID:   "worker-1",
	}); err != nil {
		t.Fatalf("Requeue: %v", err)
	}
	requireApplyTelemetryFlushed(t, tbl, "Requeue")
	if _, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
		Ack: queue.AckLeaseReq{
			ItemIDHash: it[2].ItemIDHash,
			LeaseToken: it[2].LeaseToken,
			ClientID:   "worker-1",
		},
		Next: []queue.EnqueueReq{{
			Pointer: other,
			ItemID:  []byte("next-1"),
			GroupID: gid,
			AtMS:    now,
		}},
	}); err != nil {
		t.Fatalf("CommitLease: %v", err)
	}
	requireApplyTelemetryFlushed(t, tbl, "CommitLease")
	if err := tbl.CancelItem(ctx, queue.CancelItemReq{
		Pointer:    ptr,
		ItemIDHash: queue.HashItemID([]byte("it-7")),
		GroupID:    gid,
	}); err != nil {
		t.Fatalf("CancelItem: %v", err)
	}
	requireApplyTelemetryFlushed(t, tbl, "CancelItem")
	clk.Advance(time.Duration(10*queue.DefaultLeaseTTLMS) * time.Millisecond)
	if _, err := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 64}); err != nil {
		t.Fatalf("Scavenge: %v", err)
	}
	requireApplyTelemetryFlushed(t, tbl, "Scavenge")
	if err := tbl.CancelPointer(ctx, other); err != nil {
		t.Fatalf("CancelPointer: %v", err)
	}
	requireApplyTelemetryFlushed(t, tbl, "CancelPointer")

	for _, c := range tbl.ClientDeathStats().Clients {
		if c.ActiveLeases != 0 {
			t.Fatalf("client %s ActiveLeases = %d after every lease ended", c.ClientID, c.ActiveLeases)
		}
	}
}

// TestBucketTelemetry_LargeDrainMatchesPerOpApply commits more records in one
// drain than the telemetry buffer keeps.  the group telemetry must match a
// table that applies each record on its own.
func TestBucketTelemetry_LargeDrainMatchesPerOpApply(t *testing.T) {
	ctx := context.Background()
	perOp, _, clk, _, _ := newTestTable(t)
	batched, batchedLog, _, _, _ := newTestTable(t)
	batchedLog.AutoCommit = false
	batchedLog.AutoPersist = false

	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)
	n := 3*applyTelemetryFlushLen + 17
	var last uint64
	for _, tbl := range []*Table{perOp, batched} {
		for i := 0; i < n; i++ {
			resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: makePtr(1, 1, uint64(i%5)),
				ItemID:  []byte(fmt.Sprintf("it-%d", i)),
				GroupID: gid,
				AtMS:    now + int64(i),
			})
			if err != nil {
				t.Fatalf("Enqueue %d: %v", i, err)
			}
			last = resp.LSN
		}
	}
	batchedLog.CommitUpTo(last, true)
	requireApplyTelemetryFlushed(t, batched, "CommitUpTo")

	scope := makePtr(1, 1, 0).Scope.L4
	want, ok := perOp.GroupSketches(scope)
	if !ok {
		t.Fatal("per-op table has no group sketch")
	}
	got, ok := batched.GroupSketches(scope)
	if !ok {
		t.Fatal("batched table has no group sketch")
	}
	if got.BacklogSize != int64(n) || want.BacklogSize != int64(n) {
		t.Fatalf("BacklogSize batched=%d per-op=%d, want %d", got.BacklogSize, want.BacklogSize, n)
	}
	if got.DepthHistogram != want.DepthHistogram {
		t.Fatalf("DepthHistogram batched=%v per-op=%v", got.DepthHistogram, want.DepthHistogram)
	}
}

func TestBucketTelemetry_ConcurrentApplyFlush(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)
	const workers = 8
	const perWorker = 200

	errc := make(chan error, workers)
	for w := 0; w < workers; w++ {
		go func(w int) {
			ptr := makePtr(1, 1, uint64(w))
			client := fmt.Sprintf("worker-%d", w)
			for i := 0; i < perWorker; i++ {
				if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte(fmt.Sprintf("w%d-%d", w, i)),
					GroupID: gid,
					AtMS:    now,
				}); err != nil {
					errc <- err
					return
				}
				res, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
					Pointer:  ptr,
					MaxItems: 1,
					ClientID: client,
				})
				if err != nil {
					errc <- err
					return
				}
				for _, it := range res.Items {
					if err := tbl.AckLease(ctx, queue.AckLeaseReq{
						ItemIDHash: it.ItemIDHash,
						LeaseToken: it.LeaseToken,
						ClientID:   client,
					}); err != nil {
						errc <- err
						return
					}
				}
			}
			errc <- nil
		}(w)
	}
	for w := 0; w < workers; w++ {
		if err := <-errc; err != nil {
			t.Fatal(err)
		}
	}
	requireApplyTelemetryFlushed(t, tbl, "concurrent workload")

	gs, ok := tbl.GroupSketches(makePtr(1, 1, 0).Scope.L4)
	if !ok {
		t.Fatal("no group sketch")
	}
	if gs.BacklogSize != tbl.Stats().BacklogSize {
		t.Fatalf("telemetry BacklogSize = %d, Stats().BacklogSize = %d", gs.BacklogSize, tbl.Stats().BacklogSize)
	}
	for _, c := range tbl.ClientDeathStats().Clients {
		if c.ActiveLeases != 0 {
			t.Fatalf("client %s ActiveLeases = %d after every lease was acked", c.ClientID, c.ActiveLeases)
		}
	}
}
