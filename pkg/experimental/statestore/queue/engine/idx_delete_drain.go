package engine

import (
	"context"
	"errors"
	"math"
	"slices"
	"time"
	"unsafe"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

const (
	// idxDeleteStepKeys and idxDeleteStepLocked bound one drain step before
	// yielding between steps and checking pass budgets.
	idxDeleteStepKeys   = 512
	idxDeleteStepLocked = 5 * time.Millisecond
	// idxDeleteChunkKeys is the most keys in one off-gate call to the cold index.
	// Because coldGateMu is unlocked during the Pebble delete I/O, larger chunks
	// amortize iterator setup, sorting, and batch apply without blocking refills.
	idxDeleteChunkKeys = 256

	// checkpointIdxDeleteLocked and checkpointIdxDeleteTotal limit the deletes
	// after a checkpoint.  the total includes the wait for coldGateMu and must
	// stay below the reclaim timeout in cluster/node.go.
	checkpointIdxDeleteLocked = time.Second
	checkpointIdxDeleteTotal  = 2 * time.Second

	// MaintainCold deletes the keys that a checkpoint left.  each pass that
	// stops with keys left doubles the limits of the next one.  a low maximum
	// lets a busy shard retire keys faster than it deletes them, and the queue
	// then uses more memory without limit.  the largest total must stay below
	// queueMaintShardTimeout in cluster/node_queue.go.
	maintainIdxDeleteLocked   = 50 * time.Millisecond
	maintainIdxDeleteTotal    = time.Second
	maintainIdxDeleteMaxScale = 64
	maintainIdxDeleteMaxTotal = 5 * time.Second
	idxDeleteMaintBehindMax   = 8
)

func (t *Table) setIdxDeleteBetweenStepsHook(fn func()) {
	if fn == nil {
		t.idxDeleteBetweenStepsHook.Store(nil)
		return
	}
	t.idxDeleteBetweenStepsHook.Store(&fn)
}

// retiredIdxItem contains the masks of one item and the number of its keys in
// pendingIdxDeletes.  the masks are removed with the last key.
type retiredIdxItem struct {
	masks   []retiredIdxMask
	pending int
}

func (b *pendingIdxDeleteBatch) size() (keys int, bytes int64) {
	keys = len(b.keys) + len(b.shallowKeys) + len(b.readyPtrKeys) + len(b.readyScopeKeys)
	bytes = int64(len(b.keys))*int64(unsafe.Sizeof(ColdIndexDeleteKey{})) +
		int64(len(b.shallowKeys))*int64(unsafe.Sizeof(ShallowFIFOKey{})) +
		int64(len(b.readyPtrKeys))*int64(unsafe.Sizeof(ColdReadyPtrKey{})) +
		int64(len(b.readyScopeKeys))*int64(unsafe.Sizeof(ColdReadyScopeKey{}))
	return keys, bytes
}

// take removes up to limit keys of one kind from b and returns them as a batch
// with the same epoch.
func (b *pendingIdxDeleteBatch) take(limit int) pendingIdxDeleteBatch {
	out := pendingIdxDeleteBatch{upToEpoch: b.upToEpoch}
	switch {
	case len(b.keys) > 0:
		n := min(limit, len(b.keys))
		out.keys, b.keys = b.keys[:n:n], b.keys[n:]
	case len(b.shallowKeys) > 0:
		n := min(limit, len(b.shallowKeys))
		out.shallowKeys, b.shallowKeys = b.shallowKeys[:n:n], b.shallowKeys[n:]
	case len(b.readyPtrKeys) > 0:
		n := min(limit, len(b.readyPtrKeys))
		out.readyPtrKeys, b.readyPtrKeys = b.readyPtrKeys[:n:n], b.readyPtrKeys[n:]
	default:
		n := min(limit, len(b.readyScopeKeys))
		out.readyScopeKeys, b.readyScopeKeys = b.readyScopeKeys[:n:n], b.readyScopeKeys[n:]
	}
	return out
}

// cloneSlices copies non-empty slices into exact-sized backing arrays so a
// parked failed chunk never retains the backing array of a larger batch.
func (b *pendingIdxDeleteBatch) cloneSlices() {
	if len(b.keys) > 0 {
		b.keys = slices.Clone(b.keys)
	}
	if len(b.shallowKeys) > 0 {
		b.shallowKeys = slices.Clone(b.shallowKeys)
	}
	if len(b.readyPtrKeys) > 0 {
		b.readyPtrKeys = slices.Clone(b.readyPtrKeys)
	}
	if len(b.readyScopeKeys) > 0 {
		b.readyScopeKeys = slices.Clone(b.readyScopeKeys)
	}
}

// appendPendingIdxDeletesLocked queues b until a checkpoint at or after its
// epoch is on disk.  caller locks coldGateMu.
func (t *Table) appendPendingIdxDeletesLocked(b pendingIdxDeleteBatch) {
	// the drain stops at the first epoch without a checkpoint, so the queue
	// must stay in epoch order.  new batches almost always go last.
	at := len(t.pendingIdxDeletes)
	for at > t.failedIdxDeletes && t.pendingIdxDeletes[at-1].upToEpoch > b.upToEpoch {
		at--
	}
	t.pendingIdxDeletes = slices.Insert(t.pendingIdxDeletes, at, b)
	keys, bytes := b.size()
	t.coldGate.pendingKeys.Add(int64(keys))
	t.coldGate.pendingBytes.Add(bytes)
	t.coldGate.keysRetired.Add(uint64(keys))
	if old := t.coldGate.oldestEpoch.Load(); old == 0 || b.upToEpoch < old {
		t.coldGate.oldestEpoch.Store(b.upToEpoch)
	}
	t.hasPendingIdxDeletes.Store(true)
}

// resetPendingIdxDeletesLocked forgets all queued deletes and their errors.
// epochs restart after a wipe, so a kept key could delete a new record.
// caller locks coldGateMu.
func (t *Table) resetPendingIdxDeletesLocked() {
	t.pendingIdxDeletes = nil
	t.pendingRunIdxDeletes = nil
	t.pendingRunIdxDeleteBytes = 0
	t.pendingRunIdxDeleteMinEpoch.Store(0)
	t.failedIdxDeletes = 0
	t.runIdxDeleteFailed = false
	t.idxDeleteInFlightEpochs = nil
	t.idxDeleteMaintBehind.Store(0)
	t.coldPrefetchGen.Add(1)
	t.pendingIdxRetiredMu.Lock()
	t.pendingIdxRetired = nil
	t.pendingIdxRetiredMu.Unlock()
	t.hasPendingIdxDeletes.Store(false)
	t.lastIdxDeleteErr.Store(nil)
	t.ckptTombSafeLSN.Store(0)
	t.coldGate.pendingKeys.Store(0)
	t.coldGate.pendingBytes.Store(0)
	t.coldGate.oldestEpoch.Store(0)
}

// waitIdxDeletesQuiescedLocked waits for all in-flight off-gate cold index
// deletes to finish.  caller locks coldGateMu and increments idxDeleteDraining
// first so no new off-gate deletes start while draining.
func (t *Table) waitIdxDeletesQuiescedLocked() {
	for t.idxDeleteInFlight > 0 {
		t.idxDeleteCond.Wait()
	}
}

// recordIdxDeleteErr stores a delete error apart from lastColdIdxRetryErr, so
// a successful delete cannot clear a hydration or spill error.
func (t *Table) recordIdxDeleteErr(err error) {
	if err == nil || (t.closed.Load() && errors.Is(err, ErrColdIndexClosed)) {
		return
	}
	t.lastIdxDeleteErr.Store(&err)
}

// clearIdxDeleteErrLocked clears the delete error when no failed batch
// remains queued or in-flight.  caller locks coldGateMu.
func (t *Table) clearIdxDeleteErrLocked() {
	if t.failedIdxDeletes == 0 && t.idxDeleteFailedInFlight == 0 && !t.runIdxDeleteFailed {
		t.lastIdxDeleteErr.Store(nil)
	}
}

// execColdIdxDeleteOffGate deletes the keys of b completely off coldGateMu.
// b contains keys of one kind.
func (t *Table) execColdIdxDeleteOffGate(b *pendingIdxDeleteBatch) error {
	switch {
	case len(b.keys) > 0:
		return t.coldIdx.DeleteKeys(b.upToEpoch, b.keys)
	case len(b.shallowKeys) > 0:
		return t.coldIdx.DeleteShallowFIFOKeys(b.upToEpoch, b.shallowKeys)
	default:
		return t.coldIdx.DeleteReadyKeys(b.upToEpoch, b.readyPtrKeys, b.readyScopeKeys)
	}
}

// idxDeletePass contains the retry state of one drainPendingIdxDeletes call.
type idxDeletePass struct {
	retried     bool // the pass tried the oldest failed batch
	failed      bool // a delete stopped further work in this pass
	failedTried int  // failed batches attempted and rotated to the back of failedIdxDeletes
}

type claimedIdxDelete struct {
	batch    pendingIdxDeleteBatch
	fromFail bool
	firstTry bool
}

func (t *Table) oldestPendingIdxDeleteEpochLocked() uint64 {
	var oldest uint64
	for i := 0; i < len(t.pendingIdxDeletes) && i <= t.failedIdxDeletes; i++ {
		if ep := t.pendingIdxDeletes[i].upToEpoch; oldest == 0 || ep < oldest {
			oldest = ep
		}
	}
	for _, ep := range t.idxDeleteInFlightEpochs {
		if oldest == 0 || ep < oldest {
			oldest = ep
		}
	}
	return oldest
}

func (t *Table) hasMoreIdxDeleteWorkLocked(pass *idxDeletePass) bool {
	if t.closed.Load() || t.idxDeleteDraining > 0 {
		return false
	}
	committed := t.committedSpillEpoch.Load()
	f := t.failedIdxDeletes
	queued := f < len(t.pendingIdxDeletes) && t.pendingIdxDeletes[f].upToEpoch <= committed
	untriedFailed := f > pass.failedTried
	if untriedFailed && !pass.retried {
		return true
	}
	return !pass.failed && (queued || untriedFailed)
}

// claimNextIdxDeleteLocked pops one chunk of committed (or failed-retry) keys
// to delete off coldGateMu.  keys remain protected in pendingIdxRetired and
// counted in pendingKeys/hasPendingIdxDeletes until finishIdxDeleteLocked runs.
//
// a key is deleted only when a checkpoint at or after its epoch is on disk.  a
// restore from an older checkpoint still needs the record.
//
// the first failedIdxDeletes batches are keys whose last delete failed.  each
// pass retries one of them first, so new keys cannot delay the retry forever,
// and a bad key cannot stop the other deletes.
//
// caller locks coldGateMu.
func (t *Table) claimNextIdxDeleteLocked(pass *idxDeletePass, limit int) (claimedIdxDelete, bool) {
	if limit <= 0 || t.closed.Load() || t.idxDeleteDraining > 0 {
		return claimedIdxDelete{}, false
	}
	committed := t.committedSpillEpoch.Load()
	f := t.failedIdxDeletes
	queued := f < len(t.pendingIdxDeletes) && t.pendingIdxDeletes[f].upToEpoch <= committed
	untriedFailed := f > pass.failedTried
	canWork := (untriedFailed && !pass.retried) || (!pass.failed && (queued || untriedFailed))
	if !canWork {
		return claimedIdxDelete{}, false
	}

	if untriedFailed && (!pass.retried || !queued) {
		first := !pass.retried
		pass.retried = true
		b := t.pendingIdxDeletes[0]
		t.pendingIdxDeletes[0] = pendingIdxDeleteBatch{}
		t.pendingIdxDeletes = t.pendingIdxDeletes[1:]
		t.failedIdxDeletes--
		t.idxDeleteInFlight++
		t.idxDeleteFailedInFlight++
		t.idxDeleteInFlightEpochs = append(t.idxDeleteInFlightEpochs, b.upToEpoch)
		return claimedIdxDelete{
			batch:    b,
			fromFail: true,
			firstTry: first,
		}, true
	}

	head := &t.pendingIdxDeletes[f]
	b := head.take(min(limit, idxDeleteChunkKeys))
	if rest, _ := head.size(); rest == 0 {
		copy(t.pendingIdxDeletes[1:f+1], t.pendingIdxDeletes[:f])
		t.pendingIdxDeletes[0] = pendingIdxDeleteBatch{}
		t.pendingIdxDeletes = t.pendingIdxDeletes[1:]
	}
	t.idxDeleteInFlight++
	t.idxDeleteInFlightEpochs = append(t.idxDeleteInFlightEpochs, b.upToEpoch)
	return claimedIdxDelete{batch: b}, true
}

// finishIdxDeleteLocked completes accounting, mask release, or failed-batch
// parking after an off-gate cold index delete finishes.  caller locks coldGateMu.
func (t *Table) finishIdxDeleteLocked(pass *idxDeletePass, claimed *claimedIdxDelete, delErr error) int {
	t.idxDeleteInFlight--
	if claimed.fromFail {
		t.idxDeleteFailedInFlight--
	}
	for i, ep := range t.idxDeleteInFlightEpochs {
		if ep == claimed.batch.upToEpoch {
			last := len(t.idxDeleteInFlightEpochs) - 1
			t.idxDeleteInFlightEpochs[i] = t.idxDeleteInFlightEpochs[last]
			t.idxDeleteInFlightEpochs = t.idxDeleteInFlightEpochs[:last]
			break
		}
	}
	if t.idxDeleteInFlight == 0 {
		t.idxDeleteCond.Broadcast()
	}

	deletedCount := 0
	if delErr != nil {
		t.recordIdxDeleteErr(delErr)
		claimed.batch.cloneSlices()
		t.pendingIdxDeletes = slices.Insert(t.pendingIdxDeletes, t.failedIdxDeletes, claimed.batch)
		t.failedIdxDeletes++
		pass.failedTried++
		committed := t.committedSpillEpoch.Load()
		queued := t.failedIdxDeletes < len(t.pendingIdxDeletes) && t.pendingIdxDeletes[t.failedIdxDeletes].upToEpoch <= committed
		if claimed.fromFail {
			// a failed first retry does not stop the deletes of queued keys.
			pass.failed = pass.failed || !claimed.firstTry || !queued
		} else {
			pass.retried = true
			pass.failed = true
		}
	} else {
		n, bytes := claimed.batch.size()
		t.coldGate.keysDeleted.Add(uint64(n))
		t.coldGate.pendingKeys.Add(-int64(n))
		t.coldGate.pendingBytes.Add(-bytes)
		deletedCount = n
	}

	oldest := t.oldestPendingIdxDeleteEpochLocked()
	if len(t.pendingIdxDeletes) == 0 {
		t.pendingIdxDeletes = nil
	}
	if delErr == nil && len(claimed.batch.keys) > 0 {
		t.releaseIdxMasksLocked(claimed.batch.keys, oldest)
	}
	t.hasPendingIdxDeletes.Store(len(t.pendingIdxDeletes) > 0 || t.idxDeleteInFlight > 0)
	t.coldGate.oldestEpoch.Store(oldest)
	t.clearIdxDeleteErrLocked()
	return deletedCount
}

// liveColdTombSafeLSNLocked returns the lowest LSN of the records in cold
// storage, or math.MaxUint64 if there are none.  GCTombstones uses the value
// from the last checkpoint while deletes are pending.
//
// a record in cold storage at that checkpoint keeps its tombstone because of
// this limit.  a record retired before it has a delete marker in the
// checkpoint.  a record written after it was live then, so its tombstone is
// newer than the WAL floor.
//
// caller locks coldGateMu.
func (t *Table) liveColdTombSafeLSNLocked() uint64 {
	safe := uint64(math.MaxUint64)
	if ms, ok := t.cold.(coldqueue.ColdMaintenanceStore); ok {
		if lsn := ms.MinLiveSegmentLSN(t.vshard); lsn > 0 {
			safe = lsn
		}
	}
	if lsn := t.minShallowTombSafeLSN(); lsn > 0 {
		safe = min(safe, lsn)
	}
	return safe
}

// releaseIdxMasksLocked removes the masks of items whose last key was deleted.
// an item with another queued or in-flight key keeps the masks from oldest on.
// caller locks coldGateMu.
func (t *Table) releaseIdxMasksLocked(deleted []ColdIndexDeleteKey, oldest uint64) {
	if len(deleted) == 0 {
		return
	}
	// Bump coldPrefetchGen BEFORE clearing pendingIdxRetired masks so any
	// prefetchedColdClaim sampled before the ColdIndex delete cannot slip past
	// both isColdIdxEntryRetired and coldPrefetchGen validation.
	t.coldPrefetchGen.Add(1)
	t.pendingIdxRetiredMu.Lock()
	defer t.pendingIdxRetiredMu.Unlock()
	if len(t.pendingIdxDeletes) == 0 && t.idxDeleteInFlight == 0 {
		// a map never returns its memory, so release it after a large backlog.
		t.pendingIdxRetired = nil
		return
	}
	for _, k := range deleted {
		it, ok := t.pendingIdxRetired[k.ItemIDHash]
		if !ok {
			continue
		}
		it.pending--
		if it.pending <= 0 {
			delete(t.pendingIdxRetired, k.ItemIDHash)
			continue
		}
		live := it.masks[:0]
		for _, m := range it.masks {
			if m.upToEpoch >= oldest {
				live = append(live, m)
			}
		}
		it.masks = live
		t.pendingIdxRetired[k.ItemIDHash] = it
	}
}

// abortInFlightIdxDeleteOnPanicLocked restores in-flight counters, re-parks
// claimed into pendingIdxDeletes (preserving failed/epoch ordering), updates
// gauges, and signals idxDeleteCond if execColdIdxDeleteOffGate panics.
// caller locks coldGateMu.
func (t *Table) abortInFlightIdxDeleteOnPanicLocked(claimed *claimedIdxDelete) {
	t.idxDeleteInFlight--
	if claimed.fromFail {
		t.idxDeleteFailedInFlight--
	}
	for i, ep := range t.idxDeleteInFlightEpochs {
		if ep == claimed.batch.upToEpoch {
			last := len(t.idxDeleteInFlightEpochs) - 1
			t.idxDeleteInFlightEpochs[i] = t.idxDeleteInFlightEpochs[last]
			t.idxDeleteInFlightEpochs = t.idxDeleteInFlightEpochs[:last]
			break
		}
	}
	claimed.batch.cloneSlices()
	if claimed.fromFail {
		t.pendingIdxDeletes = slices.Insert(t.pendingIdxDeletes, t.failedIdxDeletes, claimed.batch)
		t.failedIdxDeletes++
	} else {
		at := len(t.pendingIdxDeletes)
		for at > t.failedIdxDeletes && t.pendingIdxDeletes[at-1].upToEpoch > claimed.batch.upToEpoch {
			at--
		}
		t.pendingIdxDeletes = slices.Insert(t.pendingIdxDeletes, at, claimed.batch)
	}
	oldest := t.oldestPendingIdxDeleteEpochLocked()
	t.hasPendingIdxDeletes.Store(len(t.pendingIdxDeletes) > 0 || t.idxDeleteInFlight > 0)
	t.coldGate.oldestEpoch.Store(oldest)
	if t.idxDeleteInFlight == 0 {
		t.idxDeleteCond.Broadcast()
	}
}

// runClaimedIdxDelete executes a claimed batch strictly off coldGateMu and
// re-acquires coldGateMu to finish accounting.  If the ColdIndex call panics,
// the deferred cleanup restores in-flight state and broadcasts idxDeleteCond
// so Close/RestoreFromCheckpoint can never deadlock.
func (t *Table) runClaimedIdxDelete(pass *idxDeletePass, claimed *claimedIdxDelete) (deleted int, ioDur time.Duration) {
	finished := false
	defer func() {
		if finished {
			return
		}
		t.coldGateMu.Lock()
		t.abortInFlightIdxDeleteOnPanicLocked(claimed)
		t.coldGateMu.Unlock()
	}()

	ioStart := t.clock.MonoNow()
	delErr := t.execColdIdxDeleteOffGate(&claimed.batch)
	ioEnd := t.clock.MonoNow()
	ioDur = max(0, ioEnd-ioStart)

	// Unconditionally re-acquire coldGateMu (ignoring ctx cancel) so
	// in-flight accounting, pendingIdxRetired masks, and idxDeleteCond
	// are always completed cleanly.
	t.coldGateMu.Lock()
	deleted = t.finishIdxDeleteLocked(pass, claimed, delErr)
	finished = true
	return deleted, ioDur
}

// drainPendingIdxDeletes deletes queued keys in steps while keeping coldGateMu
// unlocked across the cold index delete I/O so ClaimBatch refills and spills
// never stall behind Pebble scans.  maxWork limits the active delete work
// time in one pass, and maxTotal also includes lock-wait time.  it reports
// false when it stopped with keys left, which stay queued for the next pass.
// caller must not lock coldGateMu.
func (t *Table) drainPendingIdxDeletes(ctx context.Context, maxWork, maxTotal time.Duration) bool {
	if t.coldIdx == nil || !t.hasPendingIdxDeletes.Load() {
		return true
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// the timer ends a wait for coldGateMu that passes the total limit.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	timer := t.clock.AfterFunc(maxTotal, cancel)
	defer timer.Stop()

	start := t.clock.MonoNow()
	gen := t.restoreGen.Load()
	var (
		work time.Duration
		pass idxDeletePass
	)
	for {
		if err := t.coldGateMu.LockContext(ctx); err != nil {
			t.coldGate.budgetExhausted.Add(1)
			return false
		}
		if t.closed.Load() || t.restoreGen.Load() != gen || t.idxDeleteDraining > 0 {
			t.coldGateMu.Unlock()
			return true
		}
		if t.clock.MonoNow()-start >= maxTotal {
			t.coldGateMu.Unlock()
			t.coldGate.budgetExhausted.Add(1)
			return false
		}

		left := idxDeleteStepKeys
		var stepWork time.Duration
		for left > 0 && stepWork < idxDeleteStepLocked {
			claimed, ok := t.claimNextIdxDeleteLocked(&pass, left)
			if !ok {
				break
			}
			t.coldGateMu.Unlock()

			deleted, ioDur := t.runClaimedIdxDelete(&pass, &claimed)
			stepWork += ioDur
			left -= deleted
			if t.closed.Load() || t.restoreGen.Load() != gen || t.idxDeleteDraining > 0 {
				t.observeColdGateDuration(ColdGateIndexDelete, stepWork)
				t.coldGateMu.Unlock()
				return true
			}
			if ctx.Err() != nil {
				break
			}
		}

		more := t.hasMoreIdxDeleteWorkLocked(&pass)
		t.observeColdGateDuration(ColdGateIndexDelete, stepWork)
		t.coldGateMu.Unlock()
		if !more {
			return !pass.failed && pass.failedTried == 0
		}
		if ctx.Err() != nil || t.clock.MonoNow()-start >= maxTotal {
			t.coldGate.budgetExhausted.Add(1)
			return false
		}
		if hook := t.idxDeleteBetweenStepsHook.Load(); hook != nil && *hook != nil {
			(*hook)()
		}
		sim.BuggifyYield("queue.idx_delete.between_steps")
		work += stepWork
		if work >= maxWork {
			t.coldGate.budgetExhausted.Add(1)
			return false
		}
	}
}

// maintainPendingIdxDeletes deletes the keys that the last checkpoint left.
func (t *Table) maintainPendingIdxDeletes(ctx context.Context) {
	scale := time.Duration(min(int64(1)<<min(t.idxDeleteMaintBehind.Load(), idxDeleteMaintBehindMax), maintainIdxDeleteMaxScale))
	maxTotal := min(scale*maintainIdxDeleteTotal, maintainIdxDeleteMaxTotal)
	if t.drainPendingIdxDeletes(ctx, scale*maintainIdxDeleteLocked, maxTotal) {
		t.idxDeleteMaintBehind.Store(0)
		return
	}
	for {
		cur := t.idxDeleteMaintBehind.Load()
		if cur >= idxDeleteMaintBehindMax {
			return
		}
		if t.idxDeleteMaintBehind.CompareAndSwap(cur, cur+1) {
			return
		}
	}
}

// maskPendingIdxKeysLocked hides keys from cold index readers until their
// deletes finish.  caller locks coldGateMu.
func (t *Table) maskPendingIdxKeysLocked(retireEpoch uint64, keys []ColdIndexDeleteKey) {
	if len(keys) == 0 {
		return
	}
	t.pendingIdxRetiredMu.Lock()
	defer t.pendingIdxRetiredMu.Unlock()
	if t.pendingIdxRetired == nil {
		t.pendingIdxRetired = make(map[queue.ItemKey]retiredIdxItem, len(keys))
	}
	for _, k := range keys {
		it := t.pendingIdxRetired[k.ItemIDHash]
		it.pending++
		if n := len(it.masks); n > 0 && it.masks[n-1].maxMutLSN == k.MaxMutLSN && it.masks[n-1].upToEpoch <= retireEpoch {
			it.masks[n-1].upToEpoch = retireEpoch
		} else {
			it.masks = append(it.masks, retiredIdxMask{
				upToEpoch: retireEpoch,
				maxMutLSN: k.MaxMutLSN,
			})
		}
		t.pendingIdxRetired[k.ItemIDHash] = it
	}
}
