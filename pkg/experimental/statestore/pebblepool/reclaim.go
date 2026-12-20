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

// RunReclaimOnce scans [0x02]..[0x03) (reclaim_queue) and physically deletes
// unpinned, inactive partition incarnations via db.DeleteRange + Flush
// (and optional db.Compact when compact is true), then removes their [0x02]
// markers and flushes.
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

	var stats ReclaimStats
	for _, cand := range candidates {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		stats.Scanned++

		// Safety protocol (T0 -> T1 -> T2 -> T3):
		//  T0: verify not pinned (rules out any in-flight ImportPartition that
		//      hasn't completed activation yet).
		//  T1/T2: take a consistent Pebble snapshot and verify [0x02] still
		//         exists and [0x01] does not reference (partID, inc) as active/frozen.
		//  T3: verify not pinned again after T1 (rules out any reader/snapshot
		//      opened before HideAndScheduleReclaim completed).
		if d.isPinned(cand.partID, cand.inc) {
			stats.SkippedPinned++
			continue
		}

		reclaimable, isActive, err := d.verifyReclaimableInSnapshot(cand)
		if err != nil {
			return stats, err
		}
		if isActive {
			stats.SkippedActive++
			continue
		}
		if !reclaimable {
			// Entry disappeared (e.g., ImportPartition completed and deleted [0x02]).
			continue
		}
		if d.isPinned(cand.partID, cand.inc) {
			stats.SkippedPinned++
			continue
		}

		start := d.clock.MonoNow()
		lower, err := DataLowerBound(cand.partID, cand.inc)
		if err != nil {
			return stats, err
		}
		upper, err := DataUpperBound(cand.partID, cand.inc)
		if err != nil {
			return stats, err
		}

		if _, err := d.deleteRange(lower, upper); err != nil {
			return stats, err
		}
		if err := d.FlushContext(ctx); err != nil {
			return stats, err
		}
		if compact {
			if err := d.pebble.Compact(ctx, lower, upper, false); err != nil {
				return stats, err
			}
			stats.Compacted++
		}

		// Delete the [0x02] reclaim_queue entry and flush so restarts won't repeat.
		var rkBuf [ReclaimKeyLen]byte
		rk, err := EncodeReclaimKey(&rkBuf, cand.partID, cand.inc)
		if err != nil {
			return stats, err
		}
		b := d.pebble.NewBatch()
		if err := b.Delete(rk, nil); err != nil {
			_ = b.Close()
			return stats, err
		}
		_, applyErr := d.applyBatch(b)
		_ = b.Close()
		if applyErr != nil {
			return stats, applyErr
		}
		if err := d.FlushContext(ctx); err != nil {
			return stats, err
		}

		durNS := int64(d.clock.MonoNow() - start)
		d.physicalReclaims.Add(1)
		d.lastPhysicalReclaimNS.Store(durNS)
		d.pendingReclaims.Add(-1)
		stats.Reclaimed++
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

func (d *DB) verifyReclaimableInSnapshot(cand incKey) (reclaimable bool, isActive bool, err error) {
	snap := d.pebble.NewSnapshot()
	defer func() { _ = snap.Close() }()

	// Confirm [0x02][partID][inc] still exists in this snapshot.
	var rkBuf [ReclaimKeyLen]byte
	rk, err := EncodeReclaimKey(&rkBuf, cand.partID, cand.inc)
	if err != nil {
		return false, false, err
	}
	_, closer, err := snap.Get(rk)
	if errors.Is(err, pebble.ErrNotFound) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if cerr := closer.Close(); cerr != nil {
		return false, false, cerr
	}

	// Scan [0x01] in the SAME snapshot to ensure no group references cand as active/frozen.
	it, err := snap.NewIter(&pebble.IterOptions{
		LowerBound: partMetaLower,
		UpperBound: partMetaUpper,
	})
	if err != nil {
		return false, false, err
	}
	defer func() { _ = it.Close() }()

	for ok := it.First(); ok; ok = it.Next() {
		_, pid, err := DecodePartMetaKey(it.Key())
		if err != nil {
			return false, false, err
		}
		if pid != cand.partID {
			continue
		}
		mv, err := it.ValueAndErr()
		if err != nil {
			return false, false, err
		}
		meta, err := DecodePartMeta(mv)
		if err != nil {
			return false, false, err
		}
		if meta.State != StateDeleted && meta.Incarnation == cand.inc {
			return false, true, nil
		}
	}
	if err := it.Error(); err != nil {
		return false, false, err
	}
	return true, false, nil
}
