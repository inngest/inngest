package pebblepool

import (
	"context"
	"errors"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

// ReclaimStats summarizes one RunReclaimOnce pass.
type ReclaimStats struct {
	Scanned       int
	Reclaimed     int
	SkippedPinned int
	SkippedActive int
	Compacted     int
}

// ReclaimMetrics exposes separate logical-hide and physical-reclaim counters
// and durations for observability and benchmarking.
type ReclaimMetrics struct {
	LogicalHides          uint64
	PhysicalReclaims      uint64
	PendingReclaims       int64
	LastLogicalHideNS     int64
	LastPhysicalReclaimNS int64
}

// ReclaimMetrics returns a lock-free snapshot of logical hide and physical
// reclaim metrics for this DB.
func (d *DB) ReclaimMetrics() ReclaimMetrics {
	return ReclaimMetrics{
		LogicalHides:          d.logicalHides.Load(),
		PhysicalReclaims:      d.physicalReclaims.Load(),
		PendingReclaims:       d.pendingReclaims.Load(),
		LastLogicalHideNS:     d.lastLogicalHideNS.Load(),
		LastPhysicalReclaimNS: d.lastPhysicalReclaimNS.Load(),
	}
}

func (d *DB) reclaimLoop(ctx context.Context) {
	defer d.reclaimWG.Done()
	ticker := time.NewTicker(d.reclaimInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-d.closed:
			return
		case <-ticker.C:
			if _, err := d.RunReclaimOnce(ctx, false); err != nil && !errors.Is(err, ErrClosed) && !errors.Is(err, context.Canceled) {
				d.logger.Warn("pebblepool: background reclaim pass failed", "class", d.class.String(), "db", d.index, "err", err)
			}
		}
	}
}

type reclaimTarget struct {
	cand  incKey
	lower []byte
	upper []byte
}

// RunReclaimOnce scans [0x02]..[0x03) (reclaim_queue) and physically deletes
// all unpinned, inactive partition incarnations in a single batched pass:
//  1. Verify all candidates against pins + ONE Pebble snapshot of [0x01]/[0x02]
//     + post-snapshot pin recheck (T0 -> T1/T2 -> T3).
//  2. Issue db.DeleteRange for every verified candidate -> ONE FlushContext
//     (plus optional db.Compact per range when compact is true).
//  3. Delete all completed [0x02] markers in ONE pebble.Batch -> ONE FlushContext.
//
// This keeps L0 flush count O(1) (2 flushes total) regardless of batch size.
func (d *DB) RunReclaimOnce(ctx context.Context, compact bool) (ReclaimStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ReclaimStats{}, err
	}
	if err := d.acquireOp(); err != nil {
		return ReclaimStats{}, err
	}
	defer d.releaseOp()

	d.reclaimMu.Lock()
	defer d.reclaimMu.Unlock()

	candidates, err := d.scanReclaimQueue()
	if err != nil {
		return ReclaimStats{}, err
	}
	if len(candidates) == 0 {
		return ReclaimStats{}, nil
	}

	var stats ReclaimStats
	// T0: filter out currently pinned candidates before taking the verification snapshot.
	t0Unpinned := make([]incKey, 0, len(candidates))
	for _, cand := range candidates {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		stats.Scanned++
		if d.isPinned(cand.partID, cand.inc) {
			stats.SkippedPinned++
			continue
		}
		t0Unpinned = append(t0Unpinned, cand)
	}
	if len(t0Unpinned) == 0 {
		return stats, nil
	}

	// T1/T2: take ONE consistent Pebble snapshot to confirm [0x02] still exists
	// and [0x01] does not reference any candidate as active/frozen.
	reclaimable, skippedActive, err := d.verifyReclaimableBatchInSnapshot(t0Unpinned)
	if err != nil {
		return stats, err
	}
	stats.SkippedActive += skippedActive
	if len(reclaimable) == 0 {
		return stats, nil
	}

	// T3: re-verify not pinned after T1/T2 (rules out any reader/snapshot opened
	// before HideAndScheduleReclaim completed) and compute physical bounds.
	targets := make([]reclaimTarget, 0, len(reclaimable))
	for _, cand := range reclaimable {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		if d.isPinned(cand.partID, cand.inc) {
			stats.SkippedPinned++
			continue
		}
		lower, err := DataLowerBound(cand.partID, cand.inc)
		if err != nil {
			return stats, err
		}
		upper, err := DataUpperBound(cand.partID, cand.inc)
		if err != nil {
			return stats, err
		}
		targets = append(targets, reclaimTarget{
			cand:  cand,
			lower: lower,
			upper: upper,
		})
	}
	if len(targets) == 0 {
		return stats, nil
	}

	start := d.clock.MonoNow()

	// Phase 1: Issue DeleteRange for all verified candidates, then ONE Flush.
	for _, tgt := range targets {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		if _, err := d.deleteRange(tgt.lower, tgt.upper); err != nil {
			return stats, err
		}
	}
	if err := d.FlushContext(ctx); err != nil {
		return stats, err
	}
	if compact {
		for _, tgt := range targets {
			if err := ctx.Err(); err != nil {
				return stats, err
			}
			if err := d.pebble.Compact(ctx, tgt.lower, tgt.upper, false); err != nil {
				return stats, err
			}
			stats.Compacted++
		}
	}

	// Phase 2: Delete all completed [0x02] reclaim_queue markers in ONE batch, then ONE Flush.
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	b := d.pebble.NewBatch()
	var rkBuf [ReclaimKeyLen]byte
	for _, tgt := range targets {
		rk, err := EncodeReclaimKey(&rkBuf, tgt.cand.partID, tgt.cand.inc)
		if err != nil {
			_ = b.Close()
			return stats, err
		}
		if err := b.Delete(rk, nil); err != nil {
			_ = b.Close()
			return stats, err
		}
	}
	_, applyErr := d.applyBatch(b)
	_ = b.Close()
	if applyErr != nil {
		return stats, applyErr
	}

	// All [0x02] markers are already deleted in Pebble's live memtable; account
	// for reclaimed counters and clean up pin entries immediately so a later
	// flush error/cancellation cannot permanently strand pendingReclaims or
	// leak incPinCounters, then flush without honoring caller ctx cancellation
	// (still bounded by d.closed).
	durNS := int64(d.clock.MonoNow() - start)
	n := len(targets)
	d.physicalReclaims.Add(uint64(n))
	d.lastPhysicalReclaimNS.Store(durNS)
	d.pendingReclaims.Add(-int64(n))
	stats.Reclaimed += n

	cleaned := make([]incKey, n)
	for i, tgt := range targets {
		cleaned[i] = tgt.cand
	}
	d.cleanupReclaimedPins(cleaned)

	if err := d.FlushContext(context.WithoutCancel(ctx)); err != nil {
		return stats, err
	}

	return stats, nil
}

func (d *DB) scanReclaimQueue() ([]incKey, error) {
	it, err := d.pebble.NewIter(&pebble.IterOptions{
		LowerBound: reclaimLowerBound,
		UpperBound: reclaimUpperBound,
	})
	if err != nil {
		return nil, err
	}
	defer func() { _ = it.Close() }()

	var out []incKey
	for ok := it.First(); ok; ok = it.Next() {
		pid, inc, err := DecodeReclaimKey(it.Key())
		if err != nil {
			return nil, err
		}
		out = append(out, incKey{partID: pid, inc: inc})
	}
	if err := it.Error(); err != nil {
		return nil, err
	}
	return out, nil
}

func (d *DB) verifyReclaimableBatchInSnapshot(candidates []incKey) (reclaimable []incKey, skippedActive int, err error) {
	snap := d.pebble.NewSnapshot()
	defer func() { _ = snap.Close() }()

	// Scan [0x01] once in this snapshot to collect all live (active/frozen) incarnations.
	activeSet := make(map[incKey]struct{})
	it, err := snap.NewIter(&pebble.IterOptions{
		LowerBound: partMetaLower,
		UpperBound: partMetaUpper,
	})
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = it.Close() }()

	for ok := it.First(); ok; ok = it.Next() {
		_, pid, err := DecodePartMetaKey(it.Key())
		if err != nil {
			return nil, 0, err
		}
		mv, err := it.ValueAndErr()
		if err != nil {
			return nil, 0, err
		}
		meta, err := DecodePartMeta(mv)
		if err != nil {
			return nil, 0, err
		}
		if meta.State != StateDeleted {
			activeSet[incKey{partID: pid, inc: meta.Incarnation}] = struct{}{}
		}
	}
	if err := it.Error(); err != nil {
		return nil, 0, err
	}

	reclaimable = make([]incKey, 0, len(candidates))
	var rkBuf [ReclaimKeyLen]byte
	for _, cand := range candidates {
		rk, err := EncodeReclaimKey(&rkBuf, cand.partID, cand.inc)
		if err != nil {
			return nil, skippedActive, err
		}
		_, closer, gerr := snap.Get(rk)
		if errors.Is(gerr, pebble.ErrNotFound) {
			// Entry disappeared (e.g., ImportPartition completed and deleted [0x02]).
			continue
		}
		if gerr != nil {
			return nil, skippedActive, gerr
		}
		if cerr := closer.Close(); cerr != nil {
			return nil, skippedActive, cerr
		}
		if _, active := activeSet[cand]; active {
			skippedActive++
			continue
		}
		reclaimable = append(reclaimable, cand)
	}
	return reclaimable, skippedActive, nil
}
