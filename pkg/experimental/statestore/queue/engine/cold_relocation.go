package engine

import (
	"context"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

// four full blocks of 4 KiB items fit in one pass.  smaller records can
// exceed the limit and use the normal read fallback.
const maxColdRelocations = 4096

// ColdDefragStats counts installed segments and item copies across maintenance passes.
type ColdDefragStats struct {
	AgeRewrites    int64 `json:"age_rewrites"`
	ScrubRewrites  int64 `json:"scrub_rewrites"`
	SparseRewrites int64 `json:"sparse_rewrites"`
	Survivors      int64 `json:"survivors"`
	Dropped        int64 `json:"dropped"`
	HintsUpdated   int64 `json:"hints_updated"`
	HintUpdateUS   int64 `json:"hint_update_us"`
}

// ColdReadStats avoids a block table scan while collecting shard diagnostics.
func (t *Table) ColdReadStats() (coldqueue.InspectionStats, ColdDefragStats) {
	var reads coldqueue.InspectionStats
	if s, ok := t.cold.(interface {
		InspectionStats() coldqueue.InspectionStats
	}); ok {
		reads = s.InspectionStats()
	}
	if d := t.defragStats.Load(); d != nil {
		return reads, *d
	}
	return reads, ColdDefragStats{}
}

// finishDefragLocked runs under coldGateMu after the index has masked dropped
// items.  a failed hint update leaves the old index visible for fallback.
func (t *Table) finishDefragLocked(ctx context.Context, stats coldqueue.DefragStats) error {
	if stats.Survivors == 0 && len(stats.DroppedKeys) == 0 {
		return nil
	}
	var d ColdDefragStats
	if prev := t.defragStats.Load(); prev != nil {
		d = *prev
	}
	d.AgeRewrites += int64(stats.AgeRewrites)
	d.ScrubRewrites += int64(stats.ScrubRewrites)
	d.SparseRewrites += int64(stats.SparseRewrites)
	d.Dropped += int64(len(stats.DroppedKeys))
	d.Survivors += int64(stats.Survivors)
	var err error
	if t.coldIdx != nil && len(stats.Relocations) > 0 && ctx.Err() == nil && t.LastColdIdxFatalError() == nil {
		start := t.clock.MonoNow()
		var updated int
		updated, err = t.repairColdHintsLocked(ctx, stats.Relocations)
		d.HintsUpdated += int64(updated)
		d.HintUpdateUS += (t.clock.MonoNow() - start).Microseconds()
	}
	t.defragStats.Store(&d)
	return err
}

// repairColdHintsLocked checks the logical copy under coldGateMu.  a staging
// slab has no location and an earlier move can leave a stale block epoch.
func (t *Table) repairColdHintsLocked(ctx context.Context, moves []coldqueue.Relocation) (int, error) {
	keys := make([]queue.ItemKey, len(moves))
	for i := range moves {
		keys[i] = moves[i].ItemIDHash
	}
	maxValid, aborted := t.coldIdxReadState()
	live, err := t.lookupLiveColdItemsBatchErrAt(keys, maxValid, aborted)
	if err != nil {
		return 0, err
	}

	entries := make([]ColdIndexEntry, 0, len(moves))
	seen := make(map[queue.ItemKey]int, len(moves))
	for i := range moves {
		move := &moves[i]
		cur := live[i].entry
		if !live[i].found || cur.IsShallow || cur.IsWheel != move.IsWheel ||
			move.VShard != t.vshard || !move.Destination.Valid || cur.ItemIDHash != move.ItemIDHash ||
			cur.GroupID != move.GroupID || cur.PointerHash != move.PointerHash ||
			cur.EnqueueLSN != move.EnqueueLSN || cur.MutLSN != move.LastMutLSN || cur.AtMS != move.AtMS ||
			cur.ColdLoc == move.Destination {
			continue
		}
		cur.ColdLoc = move.Destination
		if pos, dup := seen[cur.ItemIDHash]; dup {
			entries[pos] = cur
			continue
		}
		seen[cur.ItemIDHash] = len(entries)
		entries = append(entries, cur)
	}
	if len(entries) == 0 {
		return 0, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	// an index write can fail after it reaches disk.  keep the batch in its
	// own epoch so aborting it cannot hide earlier spills.
	epoch := t.allocStagedEpochLocked()
	if err := t.coldIdx.WriteSpillBatch(epoch, ColdSpillBatch{Items: entries}); err != nil {
		t.abortStagedEpochLocked(epoch)
		t.recordColdIdxErr(err)
		return 0, err
	}
	t.coldItemBloomAddEntries(entries)
	t.publishStagedEpochLocked(epoch)
	t.setCurrentSpillEpoch(t.allocStagedEpochLocked())
	t.pendingHintWrites += uint64(len(entries))
	t.coldSpillSeq.Add(1)
	return len(entries), nil
}
