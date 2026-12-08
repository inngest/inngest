package engine

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"sort"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// placementRun reports one run of runColdCopyPlacement.
type placementRun struct {
	mutated int
	// split counts mutated items whose new copy is in a different block from
	// the old copy while the old block is still live.  only that layout lets
	// a decrement for the stale copy free a block with another item unread.
	split int
}

// runColdCopyPlacement runs rounds of enqueue, spill, unleased mutate of cold
// items, spill again, and claims on a real store, and then drains every
// pointer.  checkColdCopies runs after every operation.
func runColdCopyPlacement(t *testing.T, seed int64, rounds int, buggify bool) placementRun {
	t.Helper()
	if buggify {
		enablePlacementBuggify(t, seed)
	}
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	walFS := sim.NewSimFS(sim.NewRand(uint64(seed)))
	coldFS := sim.NewSimFS(sim.NewRand(uint64(seed) + 1))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 64 << 10,
		MaxStagingBytes:       256 << 10,
	})
	if err != nil {
		_ = w.Close()
		t.Fatalf("coldqueue.Open: %v", err)
	}
	sh, err := OpenShard(ctx, ShardOptions{
		ShardID:     1,
		VShard:      1,
		WAL:         w,
		Cold:        cold,
		Clock:       clk,
		AutoPersist: true,
		MaxKHot:     2,
		MinKHot:     2,
	})
	if err != nil {
		_ = cold.Close()
		_ = w.Close()
		t.Fatalf("OpenShard: %v", err)
	}
	defer func() {
		_ = sh.Close()
		_ = cold.Close()
		_ = w.Close()
	}()
	tbl := sh.Table()
	rng := rand.New(rand.NewSource(seed))
	ptrs := []queue.PointerKey{
		makeScopedPtr(3, 4, 5, 6, 1, 201),
		makeScopedPtr(3, 4, 5, 6, 1, 202),
		makeScopedPtr(3, 4, 5, 6, 1, 203),
	}
	payload := bytes.Repeat([]byte("q"), 2048)
	ids := map[queue.ItemKey]string{}
	got := map[queue.ItemKey]int{}
	var res placementRun
	step := 0
	check := func(what string) {
		t.Helper()
		step++
		if _, err := checkColdCopies(ctx, tbl); err != nil {
			t.Fatalf("seed %d buggify=%v step %d (%s): %v", seed, buggify, step, what, err)
		}
	}
	spill := func() {
		t.Helper()
		if _, err := sh.FlushAndCheckpoint(ctx); err != nil {
			t.Fatalf("FlushAndCheckpoint: %v", err)
		}
		check("spill")
	}
	claim := func(ptr queue.PointerKey, n int) int {
		t.Helper()
		claimed := 0
		for i := 0; i < n; i++ {
			resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:  ptr,
				MaxItems: 1,
			})
			if err != nil {
				t.Fatalf("ClaimBatch: %v", err)
			}
			if len(resp.Items) == 0 {
				break
			}
			it := resp.Items[0]
			got[it.ItemIDHash]++
			if err := tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: it.ItemIDHash,
				LeaseToken: it.LeaseToken,
			}); err != nil {
				t.Fatalf("AckLease: %v", err)
			}
			claimed++
			check("claim")
		}
		return claimed
	}

	for round := 0; round < rounds; round++ {
		now := clk.NowMS()
		for i := 0; i < 24; i++ {
			ptr := ptrs[rng.Intn(len(ptrs))]
			name := fmt.Sprintf("r%d-i%d", round, i)
			r, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(name),
				GroupID: makeGroupIDWithTS(now, uint64(round*100+i+1)),
				AtMS:    now + int64(rng.Intn(50)),
				Payload: payload,
			})
			if err != nil {
				t.Fatalf("Enqueue %s: %v", name, err)
			}
			ids[r.ItemIDHash] = name
			check("enqueue")
		}
		spill()

		var picked []queue.ItemKey
		for id := range ids {
			if _, ok := coldCopyEntryOf(tbl, id); ok {
				picked = append(picked, id)
			}
		}
		sort.Slice(picked, func(i, j int) bool { return picked[i].Less(picked[j]) })
		rng.Shuffle(len(picked), func(i, j int) { picked[i], picked[j] = picked[j], picked[i] })
		if len(picked) > 6 {
			picked = picked[:6]
		}
		old := map[queue.ItemKey]coldCopyBlockKey{}
		clk.Advance(100 * time.Millisecond)
		for _, id := range picked {
			if e, ok := coldCopyEntryOf(tbl, id); ok && e.ColdLoc.Valid {
				old[id] = coldCopyBlockKey{
					id:    e.ColdLoc.BlockID,
					epoch: e.ColdLoc.BlockEpoch,
				}
			}
			req := queue.MutateItemByIDReq{
				ItemIDHash:   id,
				UnleasedOnly: true,
			}
			if rng.Intn(2) == 0 {
				req.HasAtMS = true
				req.NewAtMS = clk.NowMS() + int64(rng.Intn(50))
			} else {
				req.ResetAttempt = true
			}
			if err := tbl.MutateItemByID(ctx, req); err != nil {
				t.Fatalf("MutateItemByID %s: %v", ids[id], err)
			}
			res.mutated++
			check("mutate")
		}
		spill()
		for id, k := range old {
			e, ok := coldCopyEntryOf(tbl, id)
			if !ok || !e.ColdLoc.Valid {
				continue
			}
			if e.ColdLoc.BlockID == k.id && e.ColdLoc.BlockEpoch == k.epoch {
				continue
			}
			if _, live := cold.BlockLiveItems(k.id, k.epoch); live {
				res.split++
			}
		}
		clk.Advance(time.Second)
		for _, ptr := range ptrs {
			claim(ptr, 2)
		}
	}
	clk.Advance(time.Minute)
	for _, ptr := range ptrs {
		for claim(ptr, 64) > 0 {
		}
	}
	for id, name := range ids {
		if got[id] != 1 {
			t.Errorf("seed %d: item %s claimed %d times, want 1", seed, name, got[id])
		}
	}
	return res
}

// TestColdCopyPlacement_BuggifyPutsRespilledCopiesInNewBlocks runs the same
// workload with the coldqueue placement points off and on.  with them on, more
// mutated items spill again into a new block while their old block is live,
// which is the layout where a stale copy can free a block early.
func TestColdCopyPlacement_BuggifyPutsRespilledCopiesInNewBlocks(t *testing.T) {
	seeds, rounds := oracleBudget([]int64{1, 2, 3}, 6)
	var off, on placementRun
	for _, seed := range seeds {
		r := runColdCopyPlacement(t, seed, rounds, false)
		off.mutated += r.mutated
		off.split += r.split
	}
	for _, seed := range seeds {
		r := runColdCopyPlacement(t, seed, rounds, true)
		on.mutated += r.mutated
		on.split += r.split
	}
	t.Logf("placement points off: %d of %d mutated items spilled to a new block; on: %d of %d",
		off.split, off.mutated, on.split, on.mutated)
	if on.split <= off.split {
		t.Fatalf("placement points did not add new-block layouts: off=%d on=%d", off.split, on.split)
	}
}
