package engine

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"sort"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

// requireLaneNormalMonotonicAndUnique enforces two critical cold-FIFO invariants
// across every pointer:
//  1. Live items in LaneNormal MUST be strictly non-decreasing in AtMS (never
//     inverted by a resurrected post-checkpoint orphan copy).
//  2. No live (ItemIDHash, EnqueueLSN, LastMutLSN) item may appear more than
//     once in LaneNormal.
func requireLaneNormalMonotonicAndUnique(
	t *testing.T,
	ctx context.Context,
	label string,
	tbl *Table,
	cold *coldqueue.ODirectFIFOWheelStore,
	vshard coldqueue.VShardID,
	ptrs []queue.PointerKey,
) {
	t.Helper()
	for _, ptr := range ptrs {
		tomb := tbl.makePointerCopyCheck(ptr)
		items, err := cold.PeekFIFO(ctx, vshard, ptr.PointerHash(), coldqueue.LaneNormal, 0, math.MaxInt64, 512, func(ci coldqueue.ColdItem) bool {
			return tomb(&ci)
		})
		if err != nil {
			t.Fatalf("%s: PeekFIFO(LaneNormal, ptr=%+v): %v", label, ptr, err)
		}
		seen := make(map[queue.ItemKey]int, len(items))
		for i, it := range items {
			if prevIdx, dup := seen[it.ItemIDHash]; dup {
				t.Fatalf("%s: CRITICAL INVARIANT VIOLATION: duplicate live copy of item %q (hash=%x at=%d enq=%d mut=%d) in LaneNormal at idx %d and %d",
					label, it.ItemID, it.ItemIDHash, it.AtMS, it.EnqueueLSN, it.LastMutLSN, prevIdx, i)
			}
			seen[it.ItemIDHash] = i
			if i > 0 && it.AtMS < items[i-1].AtMS {
				t.Fatalf("%s: CRITICAL INVARIANT VIOLATION: LaneNormal AtMS inversion on ptr=%+v: idx=%d (%q at=%d enq=%d mut=%d) precedes earlier idx=%d (%q at=%d enq=%d mut=%d)",
					label, ptr, i-1, items[i-1].ItemID, items[i-1].AtMS, items[i-1].EnqueueLSN, items[i-1].LastMutLSN,
					i, it.ItemID, it.AtMS, it.EnqueueLSN, it.LastMutLSN)
			}
		}
	}
}

// TestCriticalInvariant_PostCheckpointOrphanNeverResurrectsOrInvertsLaneNormal
// is the minimal deterministic regression test for the critical per-pointer FIFO
// inversion caused when post-checkpoint flushed cold writes survive a crash and
// resurrect in front of newly spilled earlier items after WAL replay.
func TestCriticalInvariant_PostCheckpointOrphanNeverResurrectsOrInvertsLaneNormal(t *testing.T) {
	runCase := func(t *testing.T, withPriorCkpt bool, promoteThresholdBytes int64, payloadBytes int) {
		ctx := context.Background()
		env := openRealColdOracleEnv(t, 777, 4000)
		// Reopen cold store with custom PromoteThresholdBytes to target 0x11 vs 0x10.
		_ = env.sh.Close()
		_ = env.cold.Close()
		env.coldOpts.PromoteThresholdBytes = promoteThresholdBytes
		cold, err := coldqueue.Open(env.coldOpts)
		if err != nil {
			t.Fatalf("coldqueue.Open: %v", err)
		}
		env.cold = cold
		env.shOpts.Cold = cold
		coldIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/coldidx",
			FS:            env.coldIdxFS,
			MemTableBytes: 1 << 20,
		})
		if err != nil {
			t.Fatalf("OpenPebbleColdIndex: %v", err)
		}
		env.coldIdx = coldIdx
		env.shOpts.ColdIndex = coldIdx
		sh, err := OpenShard(ctx, env.shOpts)
		if err != nil {
			t.Fatalf("OpenShard: %v", err)
		}
		env.sh = sh

		ptr := makePtr(1, 1, 101)
		base := env.clk.NowMS()
		gid := makeGroupIDWithTS(base, 1)
		pl := bytes.Repeat([]byte("p"), payloadBytes)

		enq := func(name string, atMS int64) {
			t.Helper()
			if _, err := env.sh.Table().Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(name),
				GroupID: gid,
				AtMS:    atMS,
				Payload: pl,
			}); err != nil {
				t.Fatalf("Enqueue(%s): %v", name, err)
			}
		}

		// 1. Seed initial cold items (and optionally commit Checkpoint C1).
		for i := 0; i < 6; i++ {
			enq(fmt.Sprintf("seed-%02d", i), base+int64(100+i*100))
		}
		if withPriorCkpt {
			if _, err := env.sh.FlushAndCheckpoint(ctx); err != nil {
				t.Fatalf("FlushAndCheckpoint C1: %v", err)
			}
		}

		// 2. Post-checkpoint: enqueue later items [3000, 4000, 5000] so 5000 spills
		//    to LaneNormal and force-flush it to disk WITHOUT committing C2.
		enq("post-3000", base+3000)
		enq("post-4000", base+4000)
		enq("post-5000", base+5000)
		if err := env.cold.FlushUpTo(ctx, env.shOpts.VShard, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo post-checkpoint: %v", err)
		}

		// 3. Abrupt crash before C2 + full OpenShard recovery.
		//    Post-checkpoint cold writes MUST be pruned so post-5000 has zero orphan
		//    copies left in LaneNormal before WAL replay puts it back in HeadWindow.
		env.crashAndReopen(ctx)
		requireLaneNormalMonotonicAndUnique(t, ctx, "post-crash", env.sh.Table(), env.cold, env.shOpts.VShard, []queue.PointerKey{ptr})

		// 4. Enqueue an EARLIER item (4500 < 5000) and overflow HeadWindow so BOTH
		//    4500 and 5000 spill into LaneNormal together. Without checkpoint-cut
		//    pruning, the pre-crash orphan copy of post-5000 would resurrect IN FRONT
		//    OF earlier-4500 and invert LaneNormal!
		enq("earlier-4500", base+4500)
		enq("tail-6000", base+6000)
		enq("tail-7000", base+7000)
		requireLaneNormalMonotonicAndUnique(t, ctx, "post-respill", env.sh.Table(), env.cold, env.shOpts.VShard, []queue.PointerKey{ptr})

		// 5. Advance clock past all due times and drain every item via ClaimBatch:
		//    per-pointer FIFO order MUST strictly claim earlier-4500 BEFORE post-5000.
		env.clk.Advance(10 * time.Second)
		var claimedAt []int64
		var claimedIDs []string
		for {
			resp, err := env.sh.Table().ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   2,
				LeaseTTLMS: 4000,
				ClientID:   "w1",
			})
			if err != nil {
				t.Fatalf("ClaimBatch: %v", err)
			}
			if len(resp.Items) == 0 {
				break
			}
			for _, ci := range resp.Items {
				claimedAt = append(claimedAt, ci.AtMS)
				claimedIDs = append(claimedIDs, string(ci.ItemID))
				if err := env.sh.Table().AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: ci.ItemIDHash,
					LeaseToken: ci.LeaseToken,
				}); err != nil {
					t.Fatalf("AckLease: %v", err)
				}
			}
		}

		const wantTotal = 12
		if len(claimedAt) != wantTotal {
			t.Fatalf("claimed %d items (%v), want %d", len(claimedAt), claimedIDs, wantTotal)
		}
		for i := 1; i < len(claimedAt); i++ {
			if claimedAt[i] < claimedAt[i-1] {
				t.Fatalf("FIFO ORDER VIOLATION at idx %d: claimed %q (at=%d) AFTER later %q (at=%d); full order=%v",
					i, claimedIDs[i], claimedAt[i], claimedIDs[i-1], claimedAt[i-1], claimedIDs)
			}
		}
	}

	t.Run("Shared0x11AfterCheckpoint", func(t *testing.T) {
		runCase(t, true, 1<<30, 128)
	})
	t.Run("Dedicated0x10TrailingPagesAfterCheckpoint", func(t *testing.T) {
		runCase(t, true, 4<<10, 2048)
	})
	t.Run("UncheckpointedCrashBeforeFirstCheckpoint", func(t *testing.T) {
		runCase(t, false, 1<<30, 128)
	})
}

// TestCriticalInvariant_EqualAtMSTiesClaimInCanonicalItemIDHashOrder verifies
// that items sharing the exact same millisecond AtMS across LanePriority
// segments, LaneNormal spills, and HeadWindow are ALWAYS claimed in exact
// canonical (AtMS, ItemIDHash) order.
func TestCriticalInvariant_EqualAtMSTiesClaimInCanonicalItemIDHashOrder(t *testing.T) {
	// Deterministically choose IDs whose ItemIDHash values are ordered
	// smallID < midID < largeID.
	type cand struct {
		id   string
		hash queue.ItemKey
	}
	var cands []cand
	for i := 0; i < 64; i++ {
		id := fmt.Sprintf("tie-item-%03d", i)
		cands = append(cands, cand{id: id, hash: queue.HashItemID([]byte(id))})
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].hash.Less(cands[j].hash) })
	// Pick 4 items from strictly ascending hash ranks so we can enqueue them in
	// REVERSE hash order (largest hash first) to maximally stress tie-breaking.
	small, mid1, mid2, large := cands[2], cands[20], cands[40], cands[60]

	drainAndVerifyOrder := func(t *testing.T, ctx context.Context, tbl *Table, ptr queue.PointerKey, wantIDs []string) {
		t.Helper()
		var got []string
		for {
			resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   1, // MaxItems=1 forces single-item refill boundaries!
				LeaseTTLMS: 4000,
				ClientID:   "w1",
			})
			if err != nil {
				t.Fatalf("ClaimBatch: %v", err)
			}
			if len(resp.Items) == 0 {
				break
			}
			for _, ci := range resp.Items {
				got = append(got, string(ci.ItemID))
				if err := tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: ci.ItemIDHash,
					LeaseToken: ci.LeaseToken,
				}); err != nil {
					t.Fatalf("AckLease: %v", err)
				}
			}
		}
		if len(got) != len(wantIDs) {
			t.Fatalf("claimed %d items %v, want %d %v", len(got), got, len(wantIDs), wantIDs)
		}
		for i := range wantIDs {
			if got[i] != wantIDs[i] {
				t.Fatalf("exact tie order mismatch at idx %d: got %q, want %q (full got=%v want=%v)",
					i, got[i], wantIDs[i], got, wantIDs)
			}
		}
	}

	t.Run("LaneNormalMultiSpillTie", func(t *testing.T) {
		ctx := context.Background()
		env := openRealColdOracleEnv(t, 801, 4000) // MaxKHot=2
		ptr := makePtr(1, 0, 301)
		t0 := env.clk.NowMS()
		gid := makeGroupIDWithTS(t0, 1)

		// Enqueue 2 earlier items to fill K_hot=2, then spill large at T, then flush,
		// then spill small at the EXACT SAME T into LaneNormal behind large.
		enq := func(id string, at int64) {
			if _, err := env.sh.Table().Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte(id), GroupID: gid, AtMS: at, Payload: []byte("v1"),
			}); err != nil {
				t.Fatalf("Enqueue(%s): %v", id, err)
			}
		}
		enq("head-1", t0-20)
		enq("head-2", t0-10)
		enq(large.id, t0)
		if err := env.cold.FlushUpTo(ctx, env.shOpts.VShard, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}
		enq(small.id, t0)
		enq("tail-late", t0+100)

		env.clk.Advance(time.Second)
		drainAndVerifyOrder(t, ctx, env.sh.Table(), ptr, []string{"head-1", "head-2", small.id, large.id, "tail-late"})
	})

	t.Run("LanePriorityMultiSegmentTie", func(t *testing.T) {
		ctx := context.Background()
		env := openRealColdOracleEnv(t, 802, 4000) // MaxKHot=2
		ptr := makePtr(1, 0, 302)
		t0 := env.clk.NowMS()
		gid := makeGroupIDWithTS(t0, 1)

		enq := func(id string, at int64) {
			if _, err := env.sh.Table().Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte(id), GroupID: gid, AtMS: at, Payload: []byte("v1"),
			}); err != nil {
				t.Fatalf("Enqueue(%s): %v", id, err)
			}
		}
		// Seed LaneNormal at t0+500 so earlier items route to LanePriority on overflow.
		enq("norm-1", t0+500)
		enq("norm-2", t0+600)
		enq("norm-3", t0+700)
		if err := env.cold.FlushUpTo(ctx, env.shOpts.VShard, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo norm: %v", err)
		}

		// Overflow HeadWindow (> 2*K_hot = 4) so large@t0 spills to LanePriority seg 1,
		// flush seg 1, then overflow again so small@t0 spills to LanePriority seg 2!
		enq("u1", t0-50)
		enq("u2", t0-40)
		enq("u3", t0-30)
		enq("u4", t0-20)
		enq(large.id, t0) // overflows > 2*K_hot -> LanePriority seg 1
		if err := env.cold.FlushUpTo(ctx, env.shOpts.VShard, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo prio seg 1: %v", err)
		}
		enq(mid2.id, t0)  // overflows -> LanePriority seg 2
		enq(small.id, t0) // overflows -> LanePriority seg 2

		env.clk.Advance(2 * time.Second)
		drainAndVerifyOrder(t, ctx, env.sh.Table(), ptr, []string{
			"u1", "u2", "u3", "u4", small.id, mid2.id, large.id, "norm-1", "norm-2", "norm-3",
		})
	})

	t.Run("CrossLaneAndHeadWindowTie", func(t *testing.T) {
		ctx := context.Background()
		env := openRealColdOracleEnv(t, 803, 4000) // MaxKHot=2
		ptr := makePtr(1, 0, 303)
		t0 := env.clk.NowMS()
		gid := makeGroupIDWithTS(t0, 1)

		enq := func(id string, at int64) {
			if _, err := env.sh.Table().Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr, ItemID: []byte(id), GroupID: gid, AtMS: at, Payload: []byte("v1"),
			}); err != nil {
				t.Fatalf("Enqueue(%s): %v", id, err)
			}
		}
		// Put large@t0 in LaneNormal, mid1@t0 in LanePriority, small@t0 in cold/hot,
		// and verify exact (AtMS, ItemIDHash) order across all tiers.
		enq("e1", t0-50)
		enq("e2", t0-40)
		enq(large.id, t0) // spills to LaneNormal at t0
		if err := env.cold.FlushUpTo(ctx, env.shOpts.VShard, math.MaxUint64); err != nil {
			t.Fatalf("FlushUpTo: %v", err)
		}
		enq("e3", t0-30)
		enq("e4", t0-20)
		enq(mid2.id, t0)  // spills
		enq(mid1.id, t0)  // spills
		enq(small.id, t0) // spills/hot

		env.clk.Advance(time.Second)
		drainAndVerifyOrder(t, ctx, env.sh.Table(), ptr, []string{
			"e1", "e2", "e3", "e4", small.id, mid1.id, mid2.id, large.id,
		})
	})
}
