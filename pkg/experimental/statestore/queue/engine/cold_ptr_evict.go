package engine

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

const (
	// coldPtrVersionScrubThreshold triggers a MaintainCold background scrub pass
	// once this many 'h'/'p' version writes/retires have accumulated since the
	// last completed scrub so routine pointer updates reclaim superseded history
	// even with zero drops or aborted epochs.
	coldPtrVersionScrubThreshold = 256
)

// allocStagedEpochLocked reserves a strictly newer unpublished ColdIndex epoch
// (> currentSpillEpoch and > maxStagedEpoch). Records written at this epoch
// remain invisible to all readers until publishStagedEpochLocked is called.
// Caller locks coldGateMu.
func (t *Table) allocStagedEpochLocked() uint64 {
	cur := t.currentSpillEpoch.Load()
	if t.maxStagedEpoch > cur {
		cur = t.maxStagedEpoch
	}
	next := cur + 1
	t.maxStagedEpoch = next
	return next
}

// publishStagedEpochLocked atomically makes stagedEpoch visible to readers via
// currentSpillEpoch. Any previously aborted epochs < stagedEpoch MUST already
// have been published to t.rawColdIdxAborted before calling this method.
// Caller locks coldGateMu.
func (t *Table) publishStagedEpochLocked(stagedEpoch uint64) {
	t.coldIdxMetaMu.Lock()
	if stagedEpoch > t.currentSpillEpoch.Load() {
		t.currentSpillEpoch.Store(stagedEpoch)
		t.rebuildColdIdxViewLocked()
	}
	t.coldIdxMetaMu.Unlock()
	if stagedEpoch > t.maxStagedEpoch {
		t.maxStagedEpoch = stagedEpoch
	}
}

// abortStagedEpochLocked marks an unpublished stagedEpoch as permanently aborted
// BEFORE any later epoch > stagedEpoch is published so failed revalidation
// leaves the staged Pebble record invisible forever (and reclaimable by scrub).
// Caller locks coldGateMu.
func (t *Table) abortStagedEpochLocked(stagedEpoch uint64) {
	if stagedEpoch == 0 {
		return
	}
	t.coldIdxMetaMu.Lock()
	next := make([]EpochRange, 0, len(t.rawColdIdxAborted)+1)
	next = append(next, t.rawColdIdxAborted...)
	next = append(next, EpochRange{From: stagedEpoch, To: stagedEpoch})
	t.rawColdIdxAborted = coalesceEpochRanges(next)
	t.rebuildColdIdxViewLocked()
	t.coldIdxMetaMu.Unlock()
}

func (t *Table) markEvictedPtrCancelPending(ptrHash coldqueue.PointerHash, lsn uint64) {
	t.evictedCancelMu.Lock()
	if t.evictedCancelPending == nil {
		t.evictedCancelPending = make(map[coldqueue.PointerHash]uint64)
	}
	if lsn > t.evictedCancelPending[ptrHash] {
		t.evictedCancelPending[ptrHash] = lsn
	}
	t.evictedCancelMu.Unlock()
}

func (t *Table) hasEvictedPtrCancelPending(ptrHash coldqueue.PointerHash) bool {
	t.evictedCancelMu.Lock()
	_, ok := t.evictedCancelPending[ptrHash]
	t.evictedCancelMu.Unlock()
	return ok
}

func (t *Table) peekEvictedPtrCancelPending(ptrHash coldqueue.PointerHash) (uint64, bool) {
	t.evictedCancelMu.Lock()
	lsn, ok := t.evictedCancelPending[ptrHash]
	t.evictedCancelMu.Unlock()
	return lsn, ok
}

func (t *Table) clearEvictedPtrCancelPendingIfAtMost(ptrHash coldqueue.PointerHash, maxLSN uint64) {
	t.evictedCancelMu.Lock()
	if cur, ok := t.evictedCancelPending[ptrHash]; ok && cur <= maxLSN {
		delete(t.evictedCancelPending, ptrHash)
	}
	t.evictedCancelMu.Unlock()
}

type pendingWheelDec struct {
	ptr    queue.PointerKey
	hasPtr bool
	count  int64
}

func isRetryableColdIdxErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ErrColdIndexDraining) || errors.Is(err, errTransientColdIdxRead)
}

// isFatalColdStorageErr reports whether err is a permanent cold-index or
// cold-store storage failure (such as ErrColdIndexCorrupt or disk I/O errors)
// rather than a benign cancellation, close, fencing, pressure, MVCC-fence
// retry, or transient draining condition.
func isFatalColdStorageErr(err error) bool {
	if err == nil {
		return false
	}
	if isRetryableColdIdxErr(err) ||
		errors.Is(err, ErrColdIndexInvalidArg) ||
		errors.Is(err, queue.ErrInvalidArg) ||
		errors.Is(err, ErrColdIndexStaleEpoch) ||
		errors.Is(err, queue.ErrArenaFull) ||
		errors.Is(err, queue.ErrOverlayFull) ||
		errors.Is(err, queue.ErrClosed) ||
		errors.Is(err, ErrColdIndexClosed) ||
		errors.Is(err, coldqueue.ErrStoreClosed) ||
		errors.Is(err, queue.ErrFenced) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, queue.ErrNeedCatchup) ||
		errors.Is(err, coldqueue.ErrNeedsCatchup) ||
		errors.Is(err, coldqueue.ErrSnapshotTooNew) {
		return false
	}
	return true
}

// recordPendingWheelDecLocked retains a wheel removal count delta whose
// ColdQueueStore records were already consumed when Pebble metadata update or
// pointer resolution failed, so a later retry applies it exactly once and
// checkpoints cannot commit drifted counts. Caller locks coldGateMu.
func (t *Table) recordPendingWheelDecLocked(ptrHash coldqueue.PointerHash, ptr queue.PointerKey, hasPtr bool, count int64) {
	if count <= 0 {
		return
	}
	if t.pendingEvictedWheelDecs == nil {
		t.pendingEvictedWheelDecs = make(map[coldqueue.PointerHash]pendingWheelDec)
	}
	cur := t.pendingEvictedWheelDecs[ptrHash]
	cur.count += count
	if hasPtr {
		cur.ptr = ptr
		cur.hasPtr = true
	}
	t.pendingEvictedWheelDecs[ptrHash] = cur
	t.pendingWheelDecCount.Store(int64(len(t.pendingEvictedWheelDecs)))
}

// clearPendingEvictedDecsLocked removes any retained FIFO/wheel removal deltas
// for ptrHash after a pointer cancellation so post-cancel spills are never
// double-decremented when pending decs later drain. Caller locks coldGateMu.
func (t *Table) clearPendingEvictedDecsLocked(ptrHash coldqueue.PointerHash) {
	if t.pendingEvictedFIFODecs != nil {
		delete(t.pendingEvictedFIFODecs, ptrHash)
		t.pendingFIFODecCount.Store(int64(len(t.pendingEvictedFIFODecs)))
	}
	if t.pendingEvictedWheelDecs != nil {
		delete(t.pendingEvictedWheelDecs, ptrHash)
		t.pendingWheelDecCount.Store(int64(len(t.pendingEvictedWheelDecs)))
	}
}

// drainPendingWheelDecsUnderColdGateLocked retries all retained wheel removal
// deltas exactly-once. Entries are deleted only after decEvictedWheelCount
// succeeds.  Caller locks coldGateMu (and must not own cmu).
func (t *Table) drainPendingWheelDecsUnderColdGateLocked(events *[]queue.ReadyEvent) error {
	if len(t.pendingEvictedWheelDecs) == 0 {
		t.pendingWheelDecCount.Store(0)
		return nil
	}
	keys := make([]coldqueue.PointerHash, 0, len(t.pendingEvictedWheelDecs))
	for ptrHash := range t.pendingEvictedWheelDecs {
		keys = append(keys, ptrHash)
	}
	var firstErr error
	for _, ptrHash := range keys {
		rec, ok := t.pendingEvictedWheelDecs[ptrHash]
		if !ok {
			continue
		}
		if rec.count <= 0 {
			delete(t.pendingEvictedWheelDecs, ptrHash)
			continue
		}
		if !rec.hasPtr {
			ptr, ok, rErr := t.resolvePointerKey(ptrHash)
			if rErr != nil {
				t.recordColdIdxRetryErr(rErr)
				if firstErr == nil {
					firstErr = rErr
				}
				continue
			}
			if !ok {
				delete(t.pendingEvictedWheelDecs, ptrHash)
				continue
			}
			rec.ptr = ptr
			rec.hasPtr = true
			t.pendingEvictedWheelDecs[ptrHash] = rec
		}
		// Pop before applying so an internal hydratePointerUnderColdGateLocked
		// on an unhydrated delta cannot reconcile the same delta twice.
		delete(t.pendingEvictedWheelDecs, ptrHash)
		t.pendingWheelDecCount.Store(int64(len(t.pendingEvictedWheelDecs)))
		if dErr := t.decEvictedWheelCountUnderColdGateLocked(rec.ptr, rec.count, events); dErr != nil {
			t.recordPendingWheelDecLocked(ptrHash, rec.ptr, rec.hasPtr, rec.count)
			t.recordColdIdxRetryErr(dErr)
			if firstErr == nil {
				firstErr = dErr
			}
			continue
		}
	}
	t.pendingWheelDecCount.Store(int64(len(t.pendingEvictedWheelDecs)))
	return firstErr
}

// applyConsumedWheelRemovalUnderColdGateLocked applies a wheel removal delta
// whose ColdQueueStore records were already consumed, retaining the delta in
// pendingEvictedWheelDecs on any retryable ColdIndex failure. Caller locks coldGateMu.
func (t *Table) applyConsumedWheelRemovalUnderColdGateLocked(ptrHash coldqueue.PointerHash, count int64, events *[]queue.ReadyEvent) error {
	if count <= 0 {
		return nil
	}
	ptr, hasPtr, rErr := t.resolvePointerKey(ptrHash)
	if rErr != nil {
		t.recordPendingWheelDecLocked(ptrHash, queue.PointerKey{}, false, count)
		t.recordColdIdxRetryErr(rErr)
		return rErr
	}
	if !hasPtr {
		return nil
	}
	if dErr := t.decEvictedWheelCountUnderColdGateLocked(ptr, count, events); dErr != nil {
		t.recordPendingWheelDecLocked(ptrHash, ptr, true, count)
		t.recordColdIdxRetryErr(dErr)
		return dErr
	}
	return nil
}

// resolvePointerKey resolves ptrHash -> PointerKey via hot ptrReg first, then
// falls back to ColdIndex 'h' when evicted pointers may exist.
// the caller must not own cmu, st.mu, or trackerMu.
func (t *Table) resolvePointerKey(ptrHash coldqueue.PointerHash) (queue.PointerKey, bool, error) {
	if ptr, ok := t.ptrReg.Lookup(ptrHash); ok {
		return ptr, true, nil
	}
	if t.coldIdx == nil || t.coldItemCount.Load() <= 0 {
		return queue.PointerKey{}, false, nil
	}
	maxValid, aborted := t.coldIdxReadState()
	return t.resolvePointerKeyAt(ptrHash, maxValid, aborted)
}

func (t *Table) resolvePointerKeyAt(ptrHash coldqueue.PointerHash, maxValid uint64, aborted []EpochRange) (queue.PointerKey, bool, error) {
	return t.resolvePointerKeyAtMode(ptrHash, maxValid, aborted, true)
}

func (t *Table) resolvePointerKeyAtMode(ptrHash coldqueue.PointerHash, maxValid uint64, aborted []EpochRange, recordErrors bool) (queue.PointerKey, bool, error) {
	if ptr, ok := t.ptrReg.Lookup(ptrHash); ok {
		return ptr, true, nil
	}
	if t.coldIdx == nil || t.coldItemCount.Load() <= 0 {
		return queue.PointerKey{}, false, nil
	}
	ptr, ok, err := t.coldIdx.GetPointerKey(ptrHash, maxValid, aborted)
	if err != nil {
		if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
			return queue.PointerKey{}, false, nil
		}
		if errors.Is(err, ErrColdIndexClosed) {
			return queue.PointerKey{}, false, err
		}
		if isFatalColdStorageErr(err) {
			if recordErrors {
				t.recordColdIdxFatalErr(err)
			}
			return queue.PointerKey{}, false, err
		}
		if recordErrors {
			t.recordColdIdxErr(err)
		}
		return queue.PointerKey{}, false, fmt.Errorf("%w: %w", errTransientColdIdxRead, err)
	}
	return ptr, ok, nil
}

// isColdMetaReady reports whether an evicted ColdPointerMeta has ready cold
// FIFO work that should be indexed in the 's'/'r' ready index.
func isColdMetaReady(m ColdPointerMeta) bool {
	return !m.Parked && m.ColdCount > m.ColdWheelCount && m.ColdFloorMS != coldqueue.EmptyWatermarkMS
}

// isColdMetaShallow reports whether an evicted ColdPointerMeta has live shallow
// cold FIFO items stored in Pebble 'q'.
func isColdMetaShallow(m ColdPointerMeta) bool {
	return m.StorageTier == ColdStorageTierPebble && m.ColdCount > m.ColdWheelCount
}

func coldMetaFIFOCount(m ColdPointerMeta) int64 {
	if m.ColdCount <= m.ColdWheelCount {
		return 0
	}
	return m.ColdCount - m.ColdWheelCount
}

func (t *Table) setEvictedShallowTombSafeLSNLocked(v uint64) {
	t.evictedShallowTombSafeLSN = v
	t.evictedShallowTombSafeLSNAtomic.Store(v)
}

// foldEvictedShallowTombSafeLSNLocked conservatively lowers the table's evicted
// shallow tombstone GC bound (and any active sweep's minimum) whenever a shallow
// pointer is evicted to Pebble 'p'. Caller locks coldGateMu.
func (t *Table) foldEvictedShallowTombSafeLSNLocked(lsn uint64) {
	if lsn == 0 {
		lsn = 1
	}
	if t.evictedShallowTombSafeLSN == 0 || lsn < t.evictedShallowTombSafeLSN {
		t.setEvictedShallowTombSafeLSNLocked(lsn)
	}
	if t.evictedShallowSweepActive {
		if t.evictedShallowSweepMinSafeLSN == 0 || lsn < t.evictedShallowSweepMinSafeLSN {
			t.evictedShallowSweepMinSafeLSN = lsn
		}
	}
}

func (t *Table) resetEvictedShallowSweepLocked() {
	t.evictedShallowSweepActive = false
	t.evictedShallowSweepReadyToFlush = false
	t.evictedShallowSweepHasCursor = false
	t.evictedShallowSweepCursorL4 = [16]byte{}
	t.evictedShallowSweepCursorHash = coldqueue.PointerHash{}
	t.evictedShallowSweepMinSafeLSN = 0
	t.evictedShallowSweepTargetLSN = 0
}

type readyIndexTransition struct {
	readyPtrs            []ColdReadyPtrEntry
	retireReadyPtrKeys   []ColdReadyPtrKey
	readyScopes          []ColdReadyScopeEntry
	retireReadyScopeKeys []ColdReadyScopeKey
}

// buildReadyIndexTransitionLocked computes the exact single-batch 's' and 'r'
// writes and retirements for one pointer transition under coldGateMu at
// (maxValid, aborted), preserving equal-timestamp 'r' ties and never colliding
// live and retire keys at the same epoch.
func (t *Table) buildReadyIndexTransitionLocked(
	scope queue.ScopePath,
	ptrHash coldqueue.PointerHash,
	hadOldReady bool,
	oldMinAtMS int64,
	hasNewReady bool,
	newMinAtMS int64,
	newFIFOCount int64,
	maxValid uint64,
	aborted []EpochRange,
) (readyIndexTransition, error) {
	if !hadOldReady && !hasNewReady {
		return readyIndexTransition{}, nil
	}
	// In-place count update with unchanged MinAtMS: write ONLY ReadyPtrs so
	// validateColdSpillBatch never sees the same 's' key in both live and retire
	// sets at the same epoch, and leave 'r' untouched.
	if hadOldReady && hasNewReady && newMinAtMS == oldMinAtMS {
		return readyIndexTransition{
			readyPtrs: []ColdReadyPtrEntry{{
				ScopeL4:     scope.L4,
				MinAtMS:     newMinAtMS,
				PointerHash: ptrHash,
				ColdCount:   newFIFOCount,
			}},
		}, nil
	}

	res, err := t.coldIdx.ScanReadyPointersByScope(ColdReadyPtrListOptions{
		ScopeL4:         scope.L4,
		Limit:           2,
		MaxPhysicalKeys: math.MaxInt,
	}, maxValid, aborted)
	if err != nil {
		return readyIndexTransition{}, err
	}
	top := res.Entries
	var tr readyIndexTransition

	switch {
	case !hadOldReady && hasNewReady:
		// Insert 's' (eviction): update 'r' only when scope had no live 's' or
		// newMinAtMS strictly precedes the current scope head.
		tr.readyPtrs = []ColdReadyPtrEntry{{
			ScopeL4:     scope.L4,
			MinAtMS:     newMinAtMS,
			PointerHash: ptrHash,
			ColdCount:   newFIFOCount,
		}}
		if len(top) == 0 {
			tr.readyScopes = []ColdReadyScopeEntry{{
				Scope:   scope,
				MinAtMS: newMinAtMS,
			}}
		} else if newMinAtMS < top[0].MinAtMS {
			tr.retireReadyScopeKeys = []ColdReadyScopeKey{{
				MinAtMS: top[0].MinAtMS,
				ScopeL4: scope.L4,
			}}
			tr.readyScopes = []ColdReadyScopeEntry{{
				Scope:   scope,
				MinAtMS: newMinAtMS,
			}}
		}

	case hadOldReady && !hasNewReady:
		// Retire 's' (hydrate / cancel / FIFO-emptied): retire 'r' if sole live
		// 's'; advance 'r' if removing the unique earliest 's'; leave 'r'
		// untouched on equal-timestamp ties or non-head removals.
		tr.retireReadyPtrKeys = []ColdReadyPtrKey{{
			ScopeL4:     scope.L4,
			MinAtMS:     oldMinAtMS,
			PointerHash: ptrHash,
		}}
		if len(top) == 1 {
			if top[0].PointerHash == ptrHash && top[0].MinAtMS == oldMinAtMS {
				tr.retireReadyScopeKeys = []ColdReadyScopeKey{{
					MinAtMS: top[0].MinAtMS,
					ScopeL4: scope.L4,
				}}
			}
		} else if len(top) >= 2 {
			s0, s1 := top[0], top[1]
			if s0.PointerHash == ptrHash && s0.MinAtMS == oldMinAtMS && s1.MinAtMS > s0.MinAtMS {
				tr.retireReadyScopeKeys = []ColdReadyScopeKey{{
					MinAtMS: s0.MinAtMS,
					ScopeL4: scope.L4,
				}}
				tr.readyScopes = []ColdReadyScopeEntry{{
					Scope:   scope,
					MinAtMS: s1.MinAtMS,
				}}
			}
		}

	case hadOldReady && hasNewReady:
		// Move 's' to a strictly different newMinAtMS: retire old 's', write new
		// 's', and retire+rewrite 'r' only when the scope's minimum changes.
		tr.retireReadyPtrKeys = []ColdReadyPtrKey{{
			ScopeL4:     scope.L4,
			MinAtMS:     oldMinAtMS,
			PointerHash: ptrHash,
		}}
		tr.readyPtrs = []ColdReadyPtrEntry{{
			ScopeL4:     scope.L4,
			MinAtMS:     newMinAtMS,
			PointerHash: ptrHash,
			ColdCount:   newFIFOCount,
		}}
		if len(top) == 0 {
			tr.readyScopes = []ColdReadyScopeEntry{{
				Scope:   scope,
				MinAtMS: newMinAtMS,
			}}
		} else {
			oldHead := top[0].MinAtMS
			var hasOther bool
			var otherMin int64
			if top[0].PointerHash == ptrHash && top[0].MinAtMS == oldMinAtMS {
				if len(top) >= 2 {
					hasOther = true
					otherMin = top[1].MinAtMS
				}
			} else {
				hasOther = true
				otherMin = top[0].MinAtMS
			}
			newHead := newMinAtMS
			if hasOther && otherMin < newHead {
				newHead = otherMin
			}
			if newHead != oldHead {
				tr.retireReadyScopeKeys = []ColdReadyScopeKey{{
					MinAtMS: oldHead,
					ScopeL4: scope.L4,
				}}
				tr.readyScopes = []ColdReadyScopeEntry{{
					Scope:   scope,
					MinAtMS: newHead,
				}}
			}
		}
	}

	return tr, nil
}

// isPointerEvictableLocked reports whether ps can be evicted from DRAM st.ptrs
// & ptrReg into ColdIndex ('h'/'p', and 's'/'r' when ready cold FIFO exists).
// Evicts cold-backed (wheel, shallow 'q', ODirect FIFO, or mixed) non-parked,
// non-finalize pointers (including idle sequential pointers) with zero
// hot/in-flight work and no pending sequential claims or pending cancellations.
// Caller locks st.mu.
func (t *Table) isPointerEvictableLocked(st *stripe, ps *pointerState) bool {
	if !t.coldPtrEvictionEnabled || t.coldIdx == nil || ps == nil {
		return false
	}
	if !ps.coldMetaLoaded {
		return false
	}
	if ps.evictPinCount != 0 {
		return false
	}
	if ps.coldCount <= 0 {
		return false
	}
	if ps.hw.Len() != 0 || ps.l0Count != 0 || ps.inProgCount != 0 || ps.provisionalCount != 0 || ps.inTransitCount != 0 {
		return false
	}
	if ps.parked {
		return false
	}
	if queue.IsFinalizePointer(ps.ptr) {
		return false
	}
	if _, hasPendingSeq := st.pendingSeqClaim[ps.ptr]; hasPendingSeq {
		return false
	}
	if t.hasEvictedPtrCancelPending(ps.ptr.PointerHash()) {
		return false
	}
	return true
}

// tryEvictPointerUnderColdGateLocked attempts to evict ptr from DRAM into
// ColdIndex ('h'/'p' plus 's'/'r' when ready cold FIFO exists) as a single
// atomic ownership change:
//  1. Snapshot ps and its stateRev under st.mu.
//  2. Stage 'h'+'p' (+ 's'/'r' when ready) via one WriteSpillBatch at an
//     unpublished epoch (> currentSpillEpoch).
//  3. Re-acquire st.mu and verify the exact pointer instance, stateRev, full
//     eligibility, and zero pending cancellation.
//  4. On match, publish stagedEpoch and move ownership + gauges in one critical
//     section (without emitting ReadyEventEmpty); on mismatch, abort stagedEpoch.
//
// caller locks coldGateMu (and must not own cmu or st.mu).
func (t *Table) tryEvictPointerUnderColdGateLocked(ptr queue.PointerKey) (bool, error) {
	if !t.coldPtrEvictionEnabled || t.coldIdx == nil {
		return false, nil
	}
	st := t.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	if !t.isPointerEvictableLocked(st, ps) {
		st.mu.Unlock()
		return false, nil
	}
	snapPS := ps
	snapRev := ps.stateRev
	shallowSafeLSN := ps.shallowTombSafeLSN
	if ps.coldStorageTier == ColdStorageTierPebble && ps.coldFIFOCount() > 0 && shallowSafeLSN == 0 {
		shallowSafeLSN = 1
	}
	meta := ColdPointerMeta{
		Pointer:            ptr,
		PointerHash:        ptr.PointerHash(),
		ColdCount:          ps.coldCount,
		ColdWheelCount:     ps.coldWheelCount,
		ColdFloorMS:        ps.hw.coldFloorMS,
		ColdTailMaxAtMS:    ps.hw.coldTailMaxAtMS,
		ColdWheelMinAtMS:   ps.coldWheelMinAtMS,
		Parked:             ps.parked,
		WakeAtMS:           ps.wakeAtMS,
		LastUnparkedAtMS:   ps.lastUnparkedAtMS,
		Sequential:         ps.sequential,
		StorageTier:        ps.coldStorageTier,
		ShallowFIFOBytes:   ps.shallowFIFOBytes,
		NormPoppedMaxAtMS:  ps.normPoppedMaxAtMS,
		ShallowTombSafeLSN: shallowSafeLSN,
	}
	st.mu.Unlock()

	metaReady := isColdMetaReady(meta)
	metaShallow := isColdMetaShallow(meta)
	metaFIFOCount := coldMetaFIFOCount(meta)

	batch := ColdSpillBatch{
		PtrMetas: []ColdPointerMeta{meta},
	}
	if metaReady {
		maxValid, aborted := t.coldIdxReadState()
		tr, trErr := t.buildReadyIndexTransitionLocked(
			ptr.Scope,
			meta.PointerHash,
			false, 0,
			true, meta.ColdFloorMS, metaFIFOCount,
			maxValid, aborted,
		)
		if trErr != nil {
			return false, trErr
		}
		batch.ReadyPtrs = tr.readyPtrs
		batch.ReadyScopes = tr.readyScopes
		batch.RetireReadyScopeKeys = tr.retireReadyScopeKeys
	}

	stageEp := t.allocStagedEpochLocked()
	if err := t.coldIdx.WriteSpillBatch(stageEp, batch); err != nil {
		t.abortStagedEpochLocked(stageEp)
		return false, err
	}

	st.mu.Lock()
	cur := st.ptrs[ptr]
	if cur != snapPS || cur.stateRev != snapRev || !t.isPointerEvictableLocked(st, cur) {
		st.mu.Unlock()
		t.abortStagedEpochLocked(stageEp)
		return false, nil
	}
	// Atomically publish the staged epoch and hand ownership from DRAM -> Pebble.
	// Do NOT emit ReadyEventEmpty: the pointer remains ready in 's'/'r' on disk.
	t.publishStagedEpochLocked(stageEp)
	if cur.isReady {
		cur.isReady = false
		cur.lastReadyAwaiting = false
		cur.lastReadyLeaseUntilMS = 0
		st.removeReadyLocked(ptr)
		t.readyPointerCount.Add(-1)
	}
	// Publish evicted shallow tombstone floor and evicted shallow gauges BEFORE
	// clearing resident tier / deleting st.ptrs[ptr] so a concurrent lock-free
	// minShallowTombSafeLSN() can never observe both resident and evicted
	// shallow counts at zero while the pointer is still live.
	if metaShallow {
		t.foldEvictedShallowTombSafeLSNLocked(max(uint64(1), meta.ShallowTombSafeLSN))
		t.evictedShallowPtrCount.Add(1)
		t.evictedShallowItemCount.Add(metaFIFOCount)
	}
	cur.setColdStorageTierLocked(t, ColdStorageTierNone)
	delete(st.ptrs, ptr)
	st.unlinkPointerLRULocked(cur)
	t.ptrReg.Unregister(ptr)
	if meta.Sequential {
		t.evictedSeqPtrCount.Add(1)
	}
	t.coldEvictedPtrCount.Add(1)
	t.evictedColdItemCount.Add(meta.ColdCount)
	t.evictedColdWheelCount.Add(meta.ColdWheelCount)
	if metaReady {
		t.evictedReadyPtrCount.Add(1)
	}
	t.ptrOwnerSeq.Add(2)
	t.coldPtrVersionWriteSeq.Add(1)
	t.readyGen.Add(1)
	st.mu.Unlock()

	if len(batch.RetireReadyScopeKeys) > 0 {
		t.recordPendingReadyIdxDeletesLocked(stageEp, nil, batch.RetireReadyScopeKeys)
	}
	return true, nil
}

// hasLiveColdItemForPointer checks whether ptr has at least one non-dead
// (non-tombstoned, non-superseded, non-retired) item in cold storage across
// shallow 'q', ODirect FIFO, and Cold Wheel.  the caller must not own cmu or st.mu.
func (t *Table) hasLiveColdItemForPointer(
	ptr queue.PointerKey,
	tier ColdStorageTier,
	fifoCount int64,
	wheelCount int64,
	maxValid uint64,
	aborted []EpochRange,
) (bool, error) {
	if fifoCount <= 0 && wheelCount <= 0 {
		return false, nil
	}
	ptrHash := ptr.PointerHash()
	if t.hasEvictedPtrCancelPending(ptrHash) {
		return false, nil
	}
	if !t.tombstones.HasAny() && !t.hasPendingIdxDeletes.Load() {
		return true, nil
	}
	isDead := func(ci coldqueue.ColdItem) bool {
		return t.tombstones.IsColdItemDead(ptr.Scope.L4, ptrHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(&ci))
	}

	if fifoCount > 0 {
		if tier == ColdStorageTierPebble {
			if t.coldIdx == nil {
				return true, nil
			}
			scanned, err := t.coldIdx.ScanShallowFIFO(ShallowFIFOScanOptions{
				PointerHash: ptrHash,
				Lane:        coldqueue.LaneNormal,
				Limit:       math.MaxInt,
			}, maxValid, aborted)
			if err != nil {
				if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
					return false, nil
				}
				return false, err
			}
			for i := range scanned {
				ent := &scanned[i]
				if t.isColdIdxEntryRetired(ent.Item.ItemIDHash, ent.SpillEpoch, coldItemMutLSN(&ent.Item)) {
					continue
				}
				if !isDead(ent.Item) {
					return true, nil
				}
			}
		} else if t.cold != nil {
			insp, ok := t.cold.(coldInspectionStore)
			if !ok {
				return true, nil
			}
			for _, lane := range []coldqueue.LaneID{coldqueue.LanePriority, coldqueue.LaneNormal} {
				items, err := insp.PeekFIFO(context.Background(), t.vshard, ptrHash, lane, 0, 0, 1, isDead)
				if err != nil {
					if t.closed.Load() && errors.Is(err, coldqueue.ErrStoreClosed) {
						return false, nil
					}
					return false, err
				}
				if len(items) > 0 {
					return true, nil
				}
			}
		}
	}

	if wheelCount > 0 && t.cold != nil {
		winsp, ok := t.cold.(coldWheelInspectionStore)
		if !ok {
			return true, nil
		}
		items, err := winsp.PeekWheel(context.Background(), t.vshard, ptrHash, 0, 0, 1, isDead)
		if err != nil {
			if t.closed.Load() && errors.Is(err, coldqueue.ErrStoreClosed) {
				return false, nil
			}
			return false, err
		}
		if len(items) > 0 {
			return true, nil
		}
	}

	return false, nil
}

// hydratePointerUnderColdGateLocked moves an evicted pointer (or an unhydrated
// DRAM delta pointerState) from Pebble 'p' (and 's'/'r' when ready) ownership
// back to DRAM ownership as one atomic transition:
//  1. Read 'p' at the current published read view.
//  2. Stage retirement of 'p' (includeHash=false) plus 's'/'r' retirement/head
//     shift in ONE WriteSpillBatch at an unpublished epoch.
//  3. Under st.mu, check evictedCancelPending, publish stageEp, adjust all
//     evicted gauges, merge cold metadata (preserving newer DRAM fields and
//     restoring ShallowTombSafeLSN), update readiness, and emit ReadyEvents.
//
// caller locks coldGateMu (and must not own cmu or st.mu).
func (t *Table) hydratePointerUnderColdGateLocked(ptr queue.PointerKey) (bool, error) {
	if t.coldIdx == nil {
		st := t.stripeOf(ptr)
		st.mu.Lock()
		if ps := st.ptrs[ptr]; ps != nil && !ps.coldMetaLoaded {
			ps.coldMetaLoaded = true
			t.unhydratedDeltaCount.Add(-1)
		}
		st.mu.Unlock()
		return false, nil
	}

	// Fast path: already DRAM-owned and loaded.
	st := t.stripeOf(ptr)
	st.mu.Lock()
	if ps := st.ptrs[ptr]; ps != nil && ps.coldMetaLoaded {
		st.mu.Unlock()
		return false, nil
	}
	st.mu.Unlock()

	ptrHash := ptr.PointerHash()
	maxValid, aborted := t.coldIdxReadState()
	meta, found, err := t.coldIdx.GetPointerMeta(ptr.Scope.L4, ptrHash, maxValid, aborted)
	if err != nil {
		if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
			return false, nil
		}
		return false, err
	}
	if !found {
		var events []queue.ReadyEvent
		st.mu.Lock()
		if ps := st.ptrs[ptr]; ps != nil && !ps.coldMetaLoaded {
			ps.coldMetaLoaded = true
			ps.stateRev++
			t.unhydratedDeltaCount.Add(-1)
			t.updatePointerReadinessLocked(ps, &events)
			t.maybePrunePointerLocked(st, ps)
		}
		st.mu.Unlock()
		t.emitEvents(events)
		return false, nil
	}

	metaReady := isColdMetaReady(meta)
	metaShallow := isColdMetaShallow(meta)
	metaFIFOCount := coldMetaFIFOCount(meta)

	st.mu.Lock()
	deltaHasSeq := false
	if ps := st.ptrs[ptr]; ps != nil && !ps.coldMetaLoaded && ps.sequential {
		deltaHasSeq = true
	}
	st.mu.Unlock()

	// Determine whether any pre-existing cold item in meta still survives
	// tombstones before retiring 'p', so hydration never resurrects
	// meta.Sequential from an evicted record already logically emptied by
	// CancelPointer, BulkCancel, or other cancels before post-cancel enqueues.
	checkedSurviving := false
	metaSurvivingCold := false
	if (meta.Sequential || deltaHasSeq) && !t.hasEvictedPtrCancelPending(ptrHash) {
		checkedSurviving = true
		remFIFO := metaFIFOCount
		if rec, ok := t.pendingEvictedFIFODecs[ptrHash]; ok && rec.itemsDropped > 0 {
			remFIFO = max(int64(0), remFIFO-rec.itemsDropped)
		}
		remWheel := meta.ColdWheelCount
		if wrec, ok := t.pendingEvictedWheelDecs[ptrHash]; ok && wrec.count > 0 {
			remWheel = max(int64(0), remWheel-wrec.count)
		}
		if remFIFO+remWheel > 0 {
			live, lErr := t.hasLiveColdItemForPointer(ptr, meta.StorageTier, remFIFO, remWheel, maxValid, aborted)
			if lErr != nil {
				return false, lErr
			}
			metaSurvivingCold = live
		}
	}

	// Stage retirement of 'p' (keep 'h' alive so wheel records & tombstones can
	// still resolve ptrHash until scrub) together with 's'/'r' retirement in ONE
	// WriteSpillBatch.
	batch := ColdSpillBatch{
		RetirePtrRefs: []ColdPointerKeyRef{{ScopeL4: ptr.Scope.L4, PointerHash: ptrHash}},
		RetirePtrHash: false,
	}
	if metaReady {
		tr, trErr := t.buildReadyIndexTransitionLocked(
			ptr.Scope,
			ptrHash,
			true, meta.ColdFloorMS,
			false, 0, 0,
			maxValid, aborted,
		)
		if trErr != nil {
			return false, trErr
		}
		batch.RetireReadyPtrKeys = tr.retireReadyPtrKeys
		batch.ReadyScopes = tr.readyScopes
		batch.RetireReadyScopeKeys = tr.retireReadyScopeKeys
	}

	stageEp := t.allocStagedEpochLocked()
	if err := t.coldIdx.WriteSpillBatch(stageEp, batch); err != nil {
		t.abortStagedEpochLocked(stageEp)
		return false, err
	}

	var events []queue.ReadyEvent
	st.mu.Lock()
	ps := st.ptrs[ptr]
	if ps != nil && ps.coldMetaLoaded {
		// Defensive: already hydrated (should not happen under coldGateMu).
		st.mu.Unlock()
		t.abortStagedEpochLocked(stageEp)
		return false, nil
	}

	// Check evictedCancelPending under st.mu so we serialize cleanly with
	// applyCancelPointerLocked (which also owns st.mu when setting it).
	cancelLSN, hasPendingCancel := t.peekEvictedPtrCancelPending(ptrHash)

	t.publishStagedEpochLocked(stageEp)
	t.coldEvictedPtrCount.Add(-1)
	t.decEvictedSeqPtrCount(meta.Sequential)
	t.evictedColdItemCount.Add(-meta.ColdCount)
	t.evictedColdWheelCount.Add(-meta.ColdWheelCount)
	if metaReady {
		t.evictedReadyPtrCount.Add(-1)
	}
	t.coldPtrVersionWriteSeq.Add(1)

	if hasPendingCancel {
		if metaShallow {
			t.evictedShallowPtrCount.Add(-1)
			t.evictedShallowItemCount.Add(-metaFIFOCount)
		}
		// All meta.ColdCount items in 'p' predate cancelLSN (an unhydrated delta
		// cannot spill before hydration), so subtract them from global gauges and
		// keep any post-cancel hot/inProg items already in ps untouched.
		t.coldItemCount.Add(-meta.ColdCount)
		t.backlogSize.Add(-meta.ColdCount)
		t.clearEvictedPtrCancelPendingIfAtMost(ptrHash, cancelLSN)
		if ps != nil {
			wasUnhydrated := !ps.coldMetaLoaded
			ps.coldMetaLoaded = true
			ps.cancelClearedSeq = false
			if meta.LastUnparkedAtMS > ps.lastUnparkedAtMS {
				ps.lastUnparkedAtMS = meta.LastUnparkedAtMS
			}
			ps.stateRev++
			if wasUnhydrated {
				t.unhydratedDeltaCount.Add(-1)
			}
			t.updatePointerReadinessLocked(ps, &events)
			t.maybePrunePointerLocked(st, ps)
		}
		t.ptrOwnerSeq.Add(2)
		t.readyGen.Add(1)
		st.mu.Unlock()
		t.clearPendingEvictedDecsLocked(ptrHash)
		if len(batch.RetireReadyPtrKeys) > 0 || len(batch.RetireReadyScopeKeys) > 0 {
			t.recordPendingReadyIdxDeletesLocked(stageEp, batch.RetireReadyPtrKeys, batch.RetireReadyScopeKeys)
		}
		t.emitEvents(events)
		return true, nil
	}

	wasUnhydrated := false
	if ps == nil {
		ps = newPointerState(ptr)
		ps.coldMetaLoaded = true
		st.ptrs[ptr] = ps
		st.linkPointerLRUHeadLocked(ps, t.lruAccessSeq.Add(1))
		t.ptrReg.Register(ptr)
	} else {
		wasUnhydrated = !ps.coldMetaLoaded
		ps.coldMetaLoaded = true
	}

	// Merge cold base fields into ps while preserving any newer DRAM changes.
	// Restore resident shallowTombSafeLSN and increment shallowColdPtrCount
	// BEFORE decrementing evictedShallowPtrCount so concurrent lock-free
	// minShallowTombSafeLSN() never sees both counts at zero.
	ps.coldCount += meta.ColdCount
	ps.coldWheelCount += meta.ColdWheelCount
	if ps.coldStorageTier == ColdStorageTierNone && meta.StorageTier != ColdStorageTierNone {
		if meta.StorageTier == ColdStorageTierPebble {
			ps.shallowTombSafeLSN = max(uint64(1), meta.ShallowTombSafeLSN)
		}
		ps.setColdStorageTierLocked(t, meta.StorageTier)
	}
	if metaShallow {
		t.evictedShallowPtrCount.Add(-1)
		t.evictedShallowItemCount.Add(-metaFIFOCount)
	}
	if meta.ShallowFIFOBytes > 0 {
		ps.shallowFIFOBytes += meta.ShallowFIFOBytes
	}
	if meta.ColdWheelMinAtMS != coldqueue.EmptyWatermarkMS && (ps.coldWheelMinAtMS == coldqueue.EmptyWatermarkMS || meta.ColdWheelMinAtMS < ps.coldWheelMinAtMS) {
		ps.coldWheelMinAtMS = meta.ColdWheelMinAtMS
	}
	if meta.ColdFloorMS != coldqueue.EmptyWatermarkMS && (ps.hw.coldFloorMS == coldqueue.EmptyWatermarkMS || meta.ColdFloorMS < ps.hw.coldFloorMS) {
		ps.hw.coldFloorMS = meta.ColdFloorMS
	}
	if meta.ColdTailMaxAtMS != emptyColdTailMaxMS && (ps.hw.coldTailMaxAtMS == emptyColdTailMaxMS || meta.ColdTailMaxAtMS > ps.hw.coldTailMaxAtMS) {
		ps.hw.coldTailMaxAtMS = meta.ColdTailMaxAtMS
	}
	if meta.NormPoppedMaxAtMS != emptyColdTailMaxMS && (ps.normPoppedMaxAtMS == emptyColdTailMaxMS || meta.NormPoppedMaxAtMS > ps.normPoppedMaxAtMS) {
		ps.normPoppedMaxAtMS = meta.NormPoppedMaxAtMS
	}
	if meta.LastUnparkedAtMS > ps.lastUnparkedAtMS {
		ps.lastUnparkedAtMS = meta.LastUnparkedAtMS
	}
	prevSeq := ps.sequential
	if meta.Sequential && metaSurvivingCold && !ps.cancelClearedSeq {
		ps.sequential = true
	} else if checkedSurviving && !metaSurvivingCold && ps.hw.Len() == 0 && ps.l0Count == 0 && ps.inProgCount == 0 && ps.inTransitCount == 0 {
		ps.sequential = false
	}
	if ps.sequential != prevSeq {
		ps.resetProvisionalWindowLocked()
	}
	ps.cancelClearedSeq = false
	if meta.Parked && !ps.parked {
		ps.parked = true
		ps.wakeAtMS = meta.WakeAtMS
		ps.resetProvisionalWindowLocked()
		t.l0.SetParked(ptr, meta.WakeAtMS)
	}
	// Reconcile any retained evicted FIFO/wheel decrements atomically under
	// st.mu (coldGateMu is already held) BEFORE publishing ps.coldMetaLoaded
	// and updating readiness so concurrent ClaimBatch/refill/readers never
	// observe stale counts or shallowFIFOBytes.
	if rec, ok := t.pendingEvictedFIFODecs[ptrHash]; ok {
		delete(t.pendingEvictedFIFODecs, ptrHash)
		t.pendingFIFODecCount.Store(int64(len(t.pendingEvictedFIFODecs)))
		if rec.itemsDropped > 0 {
			t.decPointerColdCountLocked(ps, rec.itemsDropped, 0, true)
		}
		if ps.coldStorageTier == ColdStorageTierPebble {
			if rec.shallowEmpty || ps.coldFIFOCount() == 0 {
				ps.setColdStorageTierLocked(t, ColdStorageTierNone)
				ps.shallowFIFOBytes = 0
				ps.shallowTombSafeLSN = 0
				ps.hw.coldFloorMS = coldqueue.EmptyWatermarkMS
				ps.hw.coldTailMaxAtMS = emptyColdTailMaxMS
				ps.normPoppedMaxAtMS = emptyColdTailMaxMS
			} else {
				if rec.shallowBytes > 0 {
					ps.shallowFIFOBytes = max(int64(0), ps.shallowFIFOBytes-rec.shallowBytes)
				}
				if rec.hasShallowFloor {
					ps.hw.coldFloorMS = rec.shallowFloorMS
				}
				if rec.shallowTombSafeTo > ps.shallowTombSafeLSN {
					ps.shallowTombSafeLSN = rec.shallowTombSafeTo
				}
			}
		} else if ps.coldCount > ps.coldWheelCount {
			if rec.hasODirectWM {
				if rec.odirectWM1 == coldqueue.EmptyWatermarkMS {
					ps.hw.coldTailMaxAtMS = emptyColdTailMaxMS
					ps.normPoppedMaxAtMS = emptyColdTailMaxMS
				}
				effWM1 := rec.odirectWM1
				if effWM1 != coldqueue.EmptyWatermarkMS && ps.normPoppedMaxAtMS != emptyColdTailMaxMS && ps.normPoppedMaxAtMS > effWM1 {
					effWM1 = ps.normPoppedMaxAtMS
				}
				ps.hw.coldFloorMS = min(rec.odirectWM0, effWM1)
			} else if rec.odirectDropped > 0 {
				st.markColdDirtyLocked(ptrHash)
			}
		}
	}
	if wrec, ok := t.pendingEvictedWheelDecs[ptrHash]; ok {
		delete(t.pendingEvictedWheelDecs, ptrHash)
		t.pendingWheelDecCount.Store(int64(len(t.pendingEvictedWheelDecs)))
		if wrec.count > 0 {
			t.decPointerColdCountLocked(ps, 0, wrec.count, true)
		}
	}
	if ps.coldCount > 0 {
		st.markColdDirtyLocked(ptrHash)
	}
	ps.stateRev++
	if wasUnhydrated {
		t.unhydratedDeltaCount.Add(-1)
	}
	t.updatePointerReadinessLocked(ps, &events)
	t.maybePrunePointerLocked(st, ps)
	t.ptrOwnerSeq.Add(2)
	t.readyGen.Add(1)
	st.mu.Unlock()

	if len(batch.RetireReadyPtrKeys) > 0 || len(batch.RetireReadyScopeKeys) > 0 {
		t.recordPendingReadyIdxDeletesLocked(stageEp, batch.RetireReadyPtrKeys, batch.RetireReadyScopeKeys)
	}
	t.emitEvents(events)
	return true, nil
}

// pinResidentPointer ensures ptr is hydrated (if evicted or an unhydrated DRAM
// delta) and increments ps.evictPinCount under st.mu so concurrent background
// eviction or pruning cannot remove st.ptrs[ptr] across unlocked L0 promotion,
// cold refill, and claim staging.  Callers must not own coldGateMu, cmu, or
// st.mu, and MUST invoke the returned unpin func (when non-nil) via defer.
func (t *Table) pinResidentPointer(ptr queue.PointerKey, restoreGen uint64) (*pointerState, func(), error) {
	st := t.stripeOf(ptr)
	makeUnpin := func(pinnedPS *pointerState) func() {
		return func() {
			st.mu.Lock()
			if pinnedPS.evictPinCount > 0 {
				pinnedPS.evictPinCount--
			}
			if st.ptrs[ptr] == pinnedPS {
				t.maybePrunePointerLocked(st, pinnedPS)
			}
			st.mu.Unlock()
		}
	}

	const maxAttempts = 4
	for attempt := 0; attempt < maxAttempts; attempt++ {
		st.mu.Lock()
		ps := st.ptrs[ptr]
		if ps != nil && ps.coldMetaLoaded {
			ps.evictPinCount++
			st.mu.Unlock()
			return ps, makeUnpin(ps), nil
		}
		needHydrate := t.coldIdx != nil && ((ps == nil && t.coldEvictedPtrCount.Load() > 0) || (ps != nil && !ps.coldMetaLoaded))
		st.mu.Unlock()
		if !needHydrate {
			return nil, nil, nil
		}

		t.coldGateMu.Lock()
		var hydErr error
		if t.closed.Load() || t.restoreGen.Load() != restoreGen {
			t.coldGateMu.Unlock()
			return nil, nil, nil
		}
		_, hydErr = t.hydratePointerUnderColdGateLocked(ptr)
		if hydErr == nil && !t.closed.Load() && t.restoreGen.Load() == restoreGen {
			// Acquire the pin under coldGateMu -> st.mu so no concurrent
			// eviction can re-evict ptr between hydration and pinning.
			st.mu.Lock()
			ps = st.ptrs[ptr]
			if ps != nil && ps.coldMetaLoaded {
				ps.evictPinCount++
				st.mu.Unlock()
				t.coldGateMu.Unlock()
				return ps, makeUnpin(ps), nil
			}
			stillUnhydrated := ps != nil && !ps.coldMetaLoaded
			st.mu.Unlock()
			if !stillUnhydrated {
				t.coldGateMu.Unlock()
				return nil, nil, nil
			}
		}
		t.coldGateMu.Unlock()
		if hydErr != nil {
			return nil, nil, hydErr
		}
	}
	return nil, nil, nil
}

// hydrateAllPendingDeltasUnderColdGateLocked hydrates every DRAM pointerState
// with coldMetaLoaded == false so checkpoint cuts capture complete DRAM
// ownership with zero unhydrated deltas. Caller locks coldGateMu (off cmu).
func (t *Table) hydrateAllPendingDeltasUnderColdGateLocked() error {
	if t.unhydratedDeltaCount.Load() <= 0 {
		return nil
	}
	var deltas []queue.PointerKey
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if !ps.coldMetaLoaded {
				deltas = append(deltas, ptr)
			}
		}
		st.mu.Unlock()
	}
	for _, ptr := range deltas {
		if _, err := t.hydratePointerUnderColdGateLocked(ptr); err != nil {
			return err
		}
	}
	return nil
}

// evictEligibleColdPointersUnderColdGateLocked sweeps DRAM stripes and evicts
// up to maxCount eligible cold-backed pointers (wheel, shallow FIFO, ODirect
// FIFO, or mixed) into ColdIndex ('h'/'p', plus 's'/'r' when ready).
// When maxCount <= 0, all eligible pointers are evicted.
// Caller locks coldGateMu (off cmu).
func (t *Table) evictEligibleColdPointersUnderColdGateLocked(maxCount int) (int, error) {
	if !t.coldPtrEvictionEnabled || t.coldIdx == nil {
		return 0, nil
	}
	var cands []queue.PointerKey
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if t.isPointerEvictableLocked(st, ps) {
				cands = append(cands, ptr)
				if maxCount > 0 && len(cands) >= maxCount {
					break
				}
			}
		}
		st.mu.Unlock()
		if maxCount > 0 && len(cands) >= maxCount {
			break
		}
	}
	evicted := 0
	for _, ptr := range cands {
		ok, err := t.tryEvictPointerUnderColdGateLocked(ptr)
		if err != nil {
			return evicted, err
		}
		if ok {
			evicted++
		}
	}
	return evicted, nil
}

// decEvictedWheelCountUnderColdGateLocked decrements wheel counts for a pointer
// whose cold items were physically skipped/trimmed (PromoteDue dead items,
// TrimDeadWheel, or DefragStepItems). Resolves the current owner under
// coldGateMu:
//   - If DRAM-owned (or unhydrated delta, hydrated first), decrements ps in DRAM.
//   - If Pebble-owned (evicted), updates or retires 'p' in Pebble atomically.
//
// Caller locks coldGateMu (off cmu).
func (t *Table) decEvictedWheelCountUnderColdGateLocked(ptr queue.PointerKey, dec int64, events *[]queue.ReadyEvent) error {
	if dec <= 0 {
		return nil
	}
	st := t.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	if ps != nil && ps.coldMetaLoaded {
		t.decPointerColdCountLocked(ps, 0, dec, true)
		ps.stateRev++
		t.updatePointerReadinessLocked(ps, events)
		t.maybePrunePointerLocked(st, ps)
		st.mu.Unlock()
		return nil
	}
	hasDelta := ps != nil
	st.mu.Unlock()

	// If a DRAM delta exists, hydrate it first so all cold accounting happens
	// cleanly against the hydrated DRAM pointerState.
	if hasDelta {
		if _, err := t.hydratePointerUnderColdGateLocked(ptr); err != nil {
			return err
		}
		st.mu.Lock()
		if ps := st.ptrs[ptr]; ps != nil && ps.coldMetaLoaded {
			t.decPointerColdCountLocked(ps, 0, dec, true)
			ps.stateRev++
			t.updatePointerReadinessLocked(ps, events)
			t.maybePrunePointerLocked(st, ps)
		}
		st.mu.Unlock()
		return nil
	}

	if t.coldIdx == nil {
		return nil
	}
	ptrHash := ptr.PointerHash()
	// If CancelPointer already targeted this evicted pointer, let cancel
	// accounting subtract the full evicted count once (avoid double-decrement).
	if t.hasEvictedPtrCancelPending(ptrHash) {
		return nil
	}
	maxValid, aborted := t.coldIdxReadState()
	meta, found, err := t.coldIdx.GetPointerMeta(ptr.Scope.L4, ptrHash, maxValid, aborted)
	if err != nil || !found || meta.ColdCount <= 0 {
		return err
	}

	actualWheel := dec
	if actualWheel > meta.ColdWheelCount {
		actualWheel = meta.ColdWheelCount
	}
	if actualWheel > meta.ColdCount {
		actualWheel = meta.ColdCount
	}
	if actualWheel <= 0 {
		return nil
	}

	updated := meta
	updated.ColdCount -= actualWheel
	updated.ColdWheelCount -= actualWheel
	if updated.ColdWheelCount <= 0 {
		updated.ColdWheelCount = 0
		updated.ColdWheelMinAtMS = coldqueue.EmptyWatermarkMS
	}

	stageEp := t.allocStagedEpochLocked()
	retiring := updated.ColdCount <= 0
	if retiring {
		ref := ColdPointerKeyRef{ScopeL4: ptr.Scope.L4, PointerHash: ptrHash}
		if err := t.coldIdx.MarkPointerMetaDeleted(stageEp, []ColdPointerKeyRef{ref}, false); err != nil {
			t.abortStagedEpochLocked(stageEp)
			return err
		}
	} else {
		if err := t.coldIdx.PutPointerMeta(stageEp, []ColdPointerMeta{updated}); err != nil {
			t.abortStagedEpochLocked(stageEp)
			return err
		}
	}

	// Revalidate no CancelPointer raced before publishing.
	st.mu.Lock()
	if t.hasEvictedPtrCancelPending(ptrHash) {
		st.mu.Unlock()
		t.abortStagedEpochLocked(stageEp)
		return nil
	}
	t.publishStagedEpochLocked(stageEp)
	t.evictedColdItemCount.Add(-actualWheel)
	t.evictedColdWheelCount.Add(-actualWheel)
	t.coldItemCount.Add(-actualWheel)
	t.backlogSize.Add(-actualWheel)
	if retiring {
		t.coldEvictedPtrCount.Add(-1)
		t.decEvictedSeqPtrCount(meta.Sequential)
		// If a foreground delta appeared while 'p' was being retired, fold the
		// non-count metadata (e.g. LastUnparkedAtMS) into the delta and promote
		// it to fully loaded. Zero cold items survived, so meta.Sequential MUST
		// NOT be copied onto ps.
		if ps := st.ptrs[ptr]; ps != nil && !ps.coldMetaLoaded {
			if meta.LastUnparkedAtMS > ps.lastUnparkedAtMS {
				ps.lastUnparkedAtMS = meta.LastUnparkedAtMS
			}
			if meta.Parked && !ps.parked {
				ps.parked = true
				ps.wakeAtMS = meta.WakeAtMS
				ps.resetProvisionalWindowLocked()
				t.l0.SetParked(ptr, meta.WakeAtMS)
			}
			ps.cancelClearedSeq = false
			ps.coldMetaLoaded = true
			ps.stateRev++
			t.unhydratedDeltaCount.Add(-1)
			t.updatePointerReadinessLocked(ps, events)
			t.maybePrunePointerLocked(st, ps)
		}
		t.ptrOwnerSeq.Add(2)
	}
	t.coldPtrVersionWriteSeq.Add(1)
	st.mu.Unlock()
	return nil
}

// cancelEvictedPointerUnderColdGateLocked retires Pebble 'p' (keeping 'h' for
// wheel records/tombstones) and 's'/'r' ready-index records in ONE atomic
// WriteSpillBatch and decrements cold gauges for a CancelPointer that targeted
// an evicted/delta pointer. Safe to retry and race-safe against concurrent
// hydration or post-cancel enqueues.
// Caller locks coldGateMu (off cmu).
func (t *Table) cancelEvictedPointerUnderColdGateLocked(ptr queue.PointerKey, ptrHash coldqueue.PointerHash, cancelLSN uint64) error {
	if t.coldIdx == nil {
		t.clearEvictedPtrCancelPendingIfAtMost(ptrHash, cancelLSN)
		t.clearPendingEvictedDecsLocked(ptrHash)
		return nil
	}
	pendingLSN, hasPending := t.peekEvictedPtrCancelPending(ptrHash)
	if !hasPending {
		// Already accounted (either by DRAM applyCancelPointerLocked or an
		// earlier hydration that retired 'p').
		return nil
	}
	// Resolve canonical PointerKey if caller only had ptrHash.
	if ptr == (queue.PointerKey{}) {
		resolved, ok, err := t.resolvePointerKey(ptrHash)
		if err != nil {
			return err
		}
		if !ok {
			t.clearEvictedPtrCancelPendingIfAtMost(ptrHash, pendingLSN)
			t.clearPendingEvictedDecsLocked(ptrHash)
			return nil
		}
		ptr = resolved
	}

	maxValid, aborted := t.coldIdxReadState()
	meta, found, err := t.coldIdx.GetPointerMeta(ptr.Scope.L4, ptrHash, maxValid, aborted)
	if err != nil {
		if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
			return nil
		}
		return err
	}
	if !found {
		// 'p' was already retired or never evicted; clear pending cancel and
		// mark any post-cancel delta as loaded.
		var events []queue.ReadyEvent
		st := t.stripeOf(ptr)
		st.mu.Lock()
		t.clearEvictedPtrCancelPendingIfAtMost(ptrHash, pendingLSN)
		if ps := st.ptrs[ptr]; ps != nil && !ps.coldMetaLoaded {
			ps.coldMetaLoaded = true
			ps.stateRev++
			t.unhydratedDeltaCount.Add(-1)
			t.updatePointerReadinessLocked(ps, &events)
			t.maybePrunePointerLocked(st, ps)
		}
		st.mu.Unlock()
		t.clearPendingEvictedDecsLocked(ptrHash)
		t.emitEvents(events)
		return nil
	}

	metaReady := isColdMetaReady(meta)
	metaShallow := isColdMetaShallow(meta)
	metaFIFOCount := coldMetaFIFOCount(meta)

	batch := ColdSpillBatch{
		RetirePtrRefs: []ColdPointerKeyRef{{ScopeL4: ptr.Scope.L4, PointerHash: ptrHash}},
		RetirePtrHash: false,
	}
	if metaReady {
		tr, trErr := t.buildReadyIndexTransitionLocked(
			ptr.Scope,
			ptrHash,
			true, meta.ColdFloorMS,
			false, 0, 0,
			maxValid, aborted,
		)
		if trErr != nil {
			return trErr
		}
		batch.RetireReadyPtrKeys = tr.retireReadyPtrKeys
		batch.ReadyScopes = tr.readyScopes
		batch.RetireReadyScopeKeys = tr.retireReadyScopeKeys
	}

	stageEp := t.allocStagedEpochLocked()
	if err := t.coldIdx.WriteSpillBatch(stageEp, batch); err != nil {
		t.abortStagedEpochLocked(stageEp)
		return err
	}

	var events []queue.ReadyEvent
	st := t.stripeOf(ptr)
	st.mu.Lock()
	t.publishStagedEpochLocked(stageEp)
	t.coldEvictedPtrCount.Add(-1)
	t.decEvictedSeqPtrCount(meta.Sequential)
	t.evictedColdItemCount.Add(-meta.ColdCount)
	t.evictedColdWheelCount.Add(-meta.ColdWheelCount)
	if metaReady {
		t.evictedReadyPtrCount.Add(-1)
	}
	if metaShallow {
		t.evictedShallowPtrCount.Add(-1)
		t.evictedShallowItemCount.Add(-metaFIFOCount)
	}
	t.coldItemCount.Add(-meta.ColdCount)
	t.backlogSize.Add(-meta.ColdCount)
	t.coldPtrVersionWriteSeq.Add(1)
	t.clearEvictedPtrCancelPendingIfAtMost(ptrHash, pendingLSN)
	if ps := st.ptrs[ptr]; ps != nil && !ps.coldMetaLoaded {
		// Preserve any post-cancel hot/inProg items already in ps!
		ps.coldMetaLoaded = true
		ps.cancelClearedSeq = false
		if meta.LastUnparkedAtMS > ps.lastUnparkedAtMS {
			ps.lastUnparkedAtMS = meta.LastUnparkedAtMS
		}
		ps.stateRev++
		t.unhydratedDeltaCount.Add(-1)
		t.updatePointerReadinessLocked(ps, &events)
		t.maybePrunePointerLocked(st, ps)
	}
	t.ptrOwnerSeq.Add(2)
	t.readyGen.Add(1)
	st.mu.Unlock()
	t.clearPendingEvictedDecsLocked(ptrHash)

	if len(batch.RetireReadyPtrKeys) > 0 || len(batch.RetireReadyScopeKeys) > 0 {
		t.recordPendingReadyIdxDeletesLocked(stageEp, batch.RetireReadyPtrKeys, batch.RetireReadyScopeKeys)
	}
	t.emitEvents(events)
	return nil
}

type droppedColdFIFODelta struct {
	ptr               queue.PointerKey
	hasPtr            bool
	itemsDropped      int64
	shallowDropped    int64
	shallowBytes      int64
	hasShallowFloor   bool
	shallowFloorMS    int64
	shallowEmpty      bool
	odirectDropped    int64
	hasODirectWM      bool
	odirectWM0        int64
	odirectWM1        int64
	shallowTombSafeTo uint64
}

func (t *Table) recordPendingFIFODecLocked(ptrHash coldqueue.PointerHash, delta droppedColdFIFODelta) {
	if delta.itemsDropped <= 0 {
		return
	}
	if t.pendingEvictedFIFODecs == nil {
		t.pendingEvictedFIFODecs = make(map[coldqueue.PointerHash]droppedColdFIFODelta)
	}
	cur := t.pendingEvictedFIFODecs[ptrHash]
	cur.itemsDropped += delta.itemsDropped
	cur.shallowDropped += delta.shallowDropped
	cur.shallowBytes += delta.shallowBytes
	cur.odirectDropped += delta.odirectDropped
	if delta.hasPtr {
		cur.ptr = delta.ptr
		cur.hasPtr = true
	}
	if delta.hasShallowFloor {
		cur.hasShallowFloor = true
		cur.shallowFloorMS = delta.shallowFloorMS
		cur.shallowEmpty = delta.shallowEmpty
	}
	if delta.hasODirectWM {
		cur.hasODirectWM = true
		cur.odirectWM0 = delta.odirectWM0
		cur.odirectWM1 = delta.odirectWM1
	}
	if delta.shallowTombSafeTo > cur.shallowTombSafeTo {
		cur.shallowTombSafeTo = delta.shallowTombSafeTo
	}
	t.pendingEvictedFIFODecs[ptrHash] = cur
	t.pendingFIFODecCount.Store(int64(len(t.pendingEvictedFIFODecs)))
}

// drainPendingFIFODecsUnderColdGateLocked retries all retained FIFO removal
// deltas whose underlying 'q' or ODirect records were already consumed when
// evicted metadata update failed with a retryable error. Caller locks coldGateMu.
func (t *Table) drainPendingFIFODecsUnderColdGateLocked(events *[]queue.ReadyEvent) error {
	if len(t.pendingEvictedFIFODecs) == 0 {
		t.pendingFIFODecCount.Store(0)
		return nil
	}
	keys := make([]coldqueue.PointerHash, 0, len(t.pendingEvictedFIFODecs))
	for ptrHash := range t.pendingEvictedFIFODecs {
		keys = append(keys, ptrHash)
	}
	var firstErr error
	for _, ptrHash := range keys {
		rec, ok := t.pendingEvictedFIFODecs[ptrHash]
		if !ok {
			continue
		}
		if rec.itemsDropped <= 0 {
			delete(t.pendingEvictedFIFODecs, ptrHash)
			continue
		}
		if !rec.hasPtr {
			ptr, ok, rErr := t.resolvePointerKey(ptrHash)
			if rErr != nil {
				t.recordColdIdxRetryErr(rErr)
				if firstErr == nil {
					firstErr = rErr
				}
				continue
			}
			if !ok {
				delete(t.pendingEvictedFIFODecs, ptrHash)
				continue
			}
			rec.ptr = ptr
			rec.hasPtr = true
			t.pendingEvictedFIFODecs[ptrHash] = rec
		}
		// Refresh live watermarks before applying the retained delta.
		if rec.odirectDropped > 0 && t.cold != nil {
			rec.odirectWM0 = t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LanePriority)
			rec.odirectWM1 = t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LaneNormal)
			rec.hasODirectWM = true
		}
		if rec.shallowDropped > 0 && t.coldIdx != nil {
			maxValid, aborted := t.coldIdxReadState()
			peek, pErr := t.coldIdx.ScanShallowFIFO(ShallowFIFOScanOptions{
				PointerHash: ptrHash,
				Lane:        coldqueue.LaneNormal,
				Limit:       1,
			}, maxValid, aborted)
			if pErr != nil {
				t.recordColdIdxRetryErr(pErr)
				if firstErr == nil {
					firstErr = pErr
				}
				continue
			}
			rec.hasShallowFloor = true
			if len(peek) == 0 {
				rec.shallowEmpty = true
				rec.shallowFloorMS = coldqueue.EmptyWatermarkMS
			} else {
				rec.shallowEmpty = false
				rec.shallowFloorMS = peek[0].Item.AtMS
			}
		}
		// Pop before applying so an internal hydratePointerUnderColdGateLocked
		// on an unhydrated delta cannot reconcile the same delta twice.
		delete(t.pendingEvictedFIFODecs, ptrHash)
		t.pendingFIFODecCount.Store(int64(len(t.pendingEvictedFIFODecs)))
		if dErr := t.applyDroppedColdFIFOToOwnerUnderColdGateLocked(ptrHash, rec, events); dErr != nil {
			t.recordPendingFIFODecLocked(ptrHash, rec)
			t.recordColdIdxRetryErr(dErr)
			if firstErr == nil {
				firstErr = dErr
			}
			continue
		}
	}
	t.pendingFIFODecCount.Store(int64(len(t.pendingEvictedFIFODecs)))
	return firstErr
}

// applyConsumedFIFORemovalUnderColdGateLocked applies a cold FIFO removal delta
// whose 'q' or ODirect records were already consumed, retaining the delta in
// pendingEvictedFIFODecs on any ColdIndex error so counts never drift across
// transient failures or checkpoints. Caller locks coldGateMu.
func (t *Table) applyConsumedFIFORemovalUnderColdGateLocked(
	ptrHash coldqueue.PointerHash,
	delta droppedColdFIFODelta,
	events *[]queue.ReadyEvent,
) error {
	if delta.itemsDropped <= 0 && delta.shallowTombSafeTo == 0 && !delta.hasODirectWM {
		return nil
	}
	err := t.applyDroppedColdFIFOToOwnerUnderColdGateLocked(ptrHash, delta, events)
	if err != nil {
		if delta.itemsDropped > 0 {
			t.recordPendingFIFODecLocked(ptrHash, delta)
		}
		t.recordColdIdxRetryErr(err)
		return err
	}
	return nil
}

// applyDroppedColdFIFOToOwnerUnderColdGateLocked reconciles cold FIFO item
// drops/trims against whichever tier currently owns ptrHash (DRAM-owned ps,
// unhydrated delta hydrated first, or Pebble-owned 'p'+'s'+'r').
// Caller locks coldGateMu (off cmu and st.mu).
func (t *Table) applyDroppedColdFIFOToOwnerUnderColdGateLocked(
	ptrHash coldqueue.PointerHash,
	delta droppedColdFIFODelta,
	events *[]queue.ReadyEvent,
) error {
	if delta.itemsDropped <= 0 && delta.shallowTombSafeTo == 0 && !delta.hasODirectWM {
		return nil
	}
	ptr := delta.ptr
	if !delta.hasPtr {
		resolved, ok, rErr := t.resolvePointerKey(ptrHash)
		if rErr != nil {
			return rErr
		}
		if !ok {
			return nil
		}
		ptr = resolved
	}

	applyToDRAMLocked := func(st *stripe, ps *pointerState) {
		if delta.itemsDropped > 0 {
			t.decPointerColdCountLocked(ps, delta.itemsDropped, 0, true)
		}
		if ps.coldStorageTier == ColdStorageTierPebble {
			if delta.shallowEmpty || ps.coldFIFOCount() == 0 {
				ps.setColdStorageTierLocked(t, ColdStorageTierNone)
				ps.shallowFIFOBytes = 0
				ps.shallowTombSafeLSN = 0
				ps.hw.coldFloorMS = coldqueue.EmptyWatermarkMS
				ps.hw.coldTailMaxAtMS = emptyColdTailMaxMS
				ps.normPoppedMaxAtMS = emptyColdTailMaxMS
			} else {
				if delta.shallowBytes > 0 {
					ps.shallowFIFOBytes = max(int64(0), ps.shallowFIFOBytes-delta.shallowBytes)
				}
				if delta.hasShallowFloor {
					ps.hw.coldFloorMS = delta.shallowFloorMS
				}
				if delta.shallowTombSafeTo > ps.shallowTombSafeLSN {
					ps.shallowTombSafeLSN = delta.shallowTombSafeTo
				}
			}
		} else if ps.coldCount > ps.coldWheelCount {
			if delta.hasODirectWM {
				if delta.odirectWM1 == coldqueue.EmptyWatermarkMS {
					ps.hw.coldTailMaxAtMS = emptyColdTailMaxMS
					ps.normPoppedMaxAtMS = emptyColdTailMaxMS
				}
				effWM1 := delta.odirectWM1
				if effWM1 != coldqueue.EmptyWatermarkMS && ps.normPoppedMaxAtMS != emptyColdTailMaxMS && ps.normPoppedMaxAtMS > effWM1 {
					effWM1 = ps.normPoppedMaxAtMS
				}
				ps.hw.coldFloorMS = min(delta.odirectWM0, effWM1)
			} else if delta.odirectDropped > 0 {
				st.markColdDirtyLocked(ptrHash)
			}
		}
		ps.stateRev++
		t.updatePointerReadinessLocked(ps, events)
		t.maybePrunePointerLocked(st, ps)
	}

	st := t.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	if ps != nil && ps.coldMetaLoaded {
		applyToDRAMLocked(st, ps)
		st.mu.Unlock()
		return nil
	}
	hasDelta := ps != nil
	st.mu.Unlock()

	// Unhydrated DRAM delta: hydrate first, then apply cleanly to DRAM ps.
	if hasDelta {
		if _, err := t.hydratePointerUnderColdGateLocked(ptr); err != nil {
			return err
		}
		st.mu.Lock()
		if ps := st.ptrs[ptr]; ps != nil && ps.coldMetaLoaded {
			applyToDRAMLocked(st, ps)
		}
		st.mu.Unlock()
		return nil
	}

	// Pebble-owned (evicted) pointer: update or retire 'p' + 's' + 'r' in ONE
	// atomic WriteSpillBatch.
	if t.coldIdx == nil {
		return nil
	}
	if t.hasEvictedPtrCancelPending(ptrHash) {
		return nil
	}
	maxValid, aborted := t.coldIdxReadState()
	meta, found, err := t.coldIdx.GetPointerMeta(ptr.Scope.L4, ptrHash, maxValid, aborted)
	if err != nil || !found || meta.ColdCount <= 0 {
		return err
	}

	oldReady := isColdMetaReady(meta)
	oldShallow := isColdMetaShallow(meta)
	oldFIFOCount := coldMetaFIFOCount(meta)
	actualFIFO := min(delta.itemsDropped, oldFIFOCount)
	if actualFIFO < 0 {
		actualFIFO = 0
	}

	updated := meta
	updated.ColdCount -= actualFIFO
	newFIFOCount := coldMetaFIFOCount(updated)
	if newFIFOCount <= 0 {
		updated.ColdCount = updated.ColdWheelCount
		updated.StorageTier = ColdStorageTierNone
		updated.ShallowFIFOBytes = 0
		updated.ShallowTombSafeLSN = 0
		updated.ColdFloorMS = coldqueue.EmptyWatermarkMS
		updated.ColdTailMaxAtMS = emptyColdTailMaxMS
		updated.NormPoppedMaxAtMS = emptyColdTailMaxMS
	} else if updated.StorageTier == ColdStorageTierPebble {
		if delta.shallowEmpty {
			// Defensive: if 'q' is physically empty while ColdCount > ColdWheelCount,
			// clamp FIFO count to zero so no phantom non-ready count can remain and
			// 'p' retires cleanly when no wheel items remain.
			actualFIFO = oldFIFOCount
			updated.ColdCount = updated.ColdWheelCount
			newFIFOCount = 0
			updated.StorageTier = ColdStorageTierNone
			updated.ShallowFIFOBytes = 0
			updated.ShallowTombSafeLSN = 0
			updated.ColdFloorMS = coldqueue.EmptyWatermarkMS
			updated.ColdTailMaxAtMS = emptyColdTailMaxMS
			updated.NormPoppedMaxAtMS = emptyColdTailMaxMS
		} else {
			if delta.shallowBytes > 0 {
				updated.ShallowFIFOBytes = max(int64(0), updated.ShallowFIFOBytes-delta.shallowBytes)
			}
			if delta.hasShallowFloor {
				updated.ColdFloorMS = delta.shallowFloorMS
			}
			if delta.shallowTombSafeTo > updated.ShallowTombSafeLSN {
				updated.ShallowTombSafeLSN = delta.shallowTombSafeTo
			}
		}
	} else if delta.hasODirectWM {
		wm0, wm1 := delta.odirectWM0, delta.odirectWM1
		if wm1 == coldqueue.EmptyWatermarkMS {
			updated.ColdTailMaxAtMS = emptyColdTailMaxMS
			updated.NormPoppedMaxAtMS = emptyColdTailMaxMS
		}
		effWM1 := wm1
		if effWM1 != coldqueue.EmptyWatermarkMS && updated.NormPoppedMaxAtMS != emptyColdTailMaxMS && updated.NormPoppedMaxAtMS > effWM1 {
			effWM1 = updated.NormPoppedMaxAtMS
		}
		updated.ColdFloorMS = min(wm0, effWM1)
	}
	if actualFIFO == 0 && updated == meta {
		return nil
	}

	retiring := updated.ColdCount <= 0
	newReady := !retiring && isColdMetaReady(updated)
	newShallow := !retiring && isColdMetaShallow(updated)
	var oldShallowItems, newShallowItems int64
	if oldShallow {
		oldShallowItems = oldFIFOCount
	}
	if newShallow {
		newShallowItems = newFIFOCount
	}

	var batch ColdSpillBatch
	if retiring {
		batch.RetirePtrRefs = []ColdPointerKeyRef{{ScopeL4: ptr.Scope.L4, PointerHash: ptrHash}}
		batch.RetirePtrHash = false
	} else {
		batch.PtrMetas = []ColdPointerMeta{updated}
	}
	tr, trErr := t.buildReadyIndexTransitionLocked(
		ptr.Scope,
		ptrHash,
		oldReady, meta.ColdFloorMS,
		newReady, updated.ColdFloorMS, newFIFOCount,
		maxValid, aborted,
	)
	if trErr != nil {
		return trErr
	}
	batch.ReadyPtrs = tr.readyPtrs
	batch.RetireReadyPtrKeys = tr.retireReadyPtrKeys
	batch.ReadyScopes = tr.readyScopes
	batch.RetireReadyScopeKeys = tr.retireReadyScopeKeys

	stageEp := t.allocStagedEpochLocked()
	if err := t.coldIdx.WriteSpillBatch(stageEp, batch); err != nil {
		t.abortStagedEpochLocked(stageEp)
		return err
	}

	st.mu.Lock()
	if t.hasEvictedPtrCancelPending(ptrHash) {
		st.mu.Unlock()
		t.abortStagedEpochLocked(stageEp)
		return nil
	}
	if psCur := st.ptrs[ptr]; psCur != nil && psCur.coldMetaLoaded {
		// Defensive: became DRAM-owned concurrently (cannot happen under coldGateMu).
		applyToDRAMLocked(st, psCur)
		st.mu.Unlock()
		t.abortStagedEpochLocked(stageEp)
		return nil
	}

	t.publishStagedEpochLocked(stageEp)
	if actualFIFO > 0 {
		t.evictedColdItemCount.Add(-actualFIFO)
		t.coldItemCount.Add(-actualFIFO)
		t.backlogSize.Add(-actualFIFO)
	}
	if oldReady && !newReady {
		t.evictedReadyPtrCount.Add(-1)
		if t.observer != nil && events != nil && st.ptrs[ptr] == nil {
			*events = append(*events, queue.ReadyEvent{
				Kind:    queue.ReadyEventEmpty,
				Pointer: ptr,
			})
		}
	} else if !oldReady && newReady {
		t.evictedReadyPtrCount.Add(1)
	}
	if oldShallow && !newShallow {
		t.evictedShallowPtrCount.Add(-1)
	} else if !oldShallow && newShallow {
		t.evictedShallowPtrCount.Add(1)
	}
	if deltaShallowItems := newShallowItems - oldShallowItems; deltaShallowItems != 0 {
		t.evictedShallowItemCount.Add(deltaShallowItems)
	}
	if retiring {
		t.coldEvictedPtrCount.Add(-1)
		t.decEvictedSeqPtrCount(meta.Sequential)
		if psCur := st.ptrs[ptr]; psCur != nil && !psCur.coldMetaLoaded {
			if meta.LastUnparkedAtMS > psCur.lastUnparkedAtMS {
				psCur.lastUnparkedAtMS = meta.LastUnparkedAtMS
			}
			if meta.Parked && !psCur.parked {
				psCur.parked = true
				psCur.wakeAtMS = meta.WakeAtMS
				psCur.resetProvisionalWindowLocked()
				t.l0.SetParked(ptr, meta.WakeAtMS)
			}
			psCur.cancelClearedSeq = false
			psCur.coldMetaLoaded = true
			psCur.stateRev++
			t.unhydratedDeltaCount.Add(-1)
			t.updatePointerReadinessLocked(psCur, events)
			t.maybePrunePointerLocked(st, psCur)
		}
		t.ptrOwnerSeq.Add(2)
	}
	if !retiring && !delta.hasODirectWM && delta.odirectDropped > 0 && newFIFOCount > 0 {
		st.markColdDirtyLocked(ptrHash)
	}
	if oldReady || newReady {
		t.readyGen.Add(1)
	}
	t.coldPtrVersionWriteSeq.Add(1)
	st.mu.Unlock()

	if len(batch.RetireReadyPtrKeys) > 0 || len(batch.RetireReadyScopeKeys) > 0 {
		t.recordPendingReadyIdxDeletesLocked(stageEp, batch.RetireReadyPtrKeys, batch.RetireReadyScopeKeys)
	}
	return nil
}

// ============================================================================
// Off-Lock Pre-Resolution for Cold Apply & Follower Replay
// ============================================================================

type applyColdItemView struct {
	entry          ColdIndexEntry
	ptr            queue.PointerKey
	found          bool
	hasPayload     bool
	itemID         []byte
	constraintKeys []byte
	payload        []byte
}

type applyColdPtrView struct {
	meta  ColdPointerMeta
	found bool
}

type applyColdSeqView struct {
	checked       bool
	hasEvictedSeq bool
	hasLiveCold   bool
}

var (
	errApplyColdCacheStale     = errors.New("statestore/queue: apply cold cache stale")
	errColdClaimPayloadMissing = errors.New("statestore/queue: cold claim payload missing")
)

// applyColdCache contains cold item and evicted-pointer lookups pre-resolved
// strictly outside cmu, st.mu, and trackerMu before applyRecordLocked runs.
type applyColdCache struct {
	maxValid       uint64
	aborted        []EpochRange
	ownerSeq       uint64
	runOwnerSeq    uint64
	spillSeq       uint64
	underColdGate  bool
	items          map[queue.ItemKey]applyColdItemView
	evictedPtrs    map[coldqueue.PointerHash]applyColdPtrView
	seqChecks      map[coldqueue.PointerHash]applyColdSeqView
	pendingFinKeys map[queue.ItemKey]struct{}
}

func (c *applyColdCache) hasPendingFinalizeItemKey(k queue.ItemKey) bool {
	if c == nil || len(c.pendingFinKeys) == 0 {
		return false
	}
	_, ok := c.pendingFinKeys[k]
	return ok
}

func epochRangesEqual(a, b []EpochRange) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// lookupLiveItemView validates a pre-resolved cold item (including any
// hydrated cold payload for OpClaim) against current in-memory retirement
// masks and tombstones under apply locks (zero ColdIndex or cold-store I/O).
func (c *applyColdCache) lookupLiveItemView(t *Table, itemKey queue.ItemKey) (applyColdItemView, bool) {
	if c == nil || len(c.items) == 0 {
		return applyColdItemView{}, false
	}
	v, ok := c.items[itemKey]
	if !ok || !v.found {
		return applyColdItemView{}, false
	}
	if t.isColdIdxEntryRetired(v.entry.ItemIDHash, v.entry.SpillEpoch, v.entry.MutLSN) {
		return applyColdItemView{}, false
	}
	if t.tombstones.IsColdItemDead(v.ptr.Scope.L4, v.entry.PointerHash, v.entry.GroupID, v.entry.ItemIDHash, v.entry.EnqueueLSN, v.entry.MutLSN) {
		return applyColdItemView{}, false
	}
	return v, true
}

// lookupLiveItem validates a pre-resolved cold item against current in-memory
// retirement masks and tombstones under apply locks (zero ColdIndex I/O).
func (c *applyColdCache) lookupLiveItem(t *Table, itemKey queue.ItemKey) (ColdIndexEntry, queue.PointerKey, bool) {
	v, ok := c.lookupLiveItemView(t, itemKey)
	if !ok {
		return ColdIndexEntry{}, queue.PointerKey{}, false
	}
	return v.entry, v.ptr, true
}

func (c *applyColdCache) lookupEvictedPtr(ptrHash coldqueue.PointerHash) (ColdPointerMeta, bool) {
	if c == nil || len(c.evictedPtrs) == 0 {
		return ColdPointerMeta{}, false
	}
	v, ok := c.evictedPtrs[ptrHash]
	if !ok || !v.found {
		return ColdPointerMeta{}, false
	}
	return v.meta, true
}

// collectApplyColdNeedsLocked inspects muts under cmu (zero ColdIndex I/O) and
// returns any item keys, claim-only payload keys, and evicted pointers that
// require off-lock ColdIndex / cold-store resolution before applyRecordLocked
// executes.
func (t *Table) collectApplyColdNeedsLocked(muts []Mutation) (needItems []queue.ItemKey, needPayloads map[queue.ItemKey]struct{}, needPtrs []queue.PointerKey) {
	if t.coldIdx == nil || t.coldItemCount.Load() <= 0 || len(muts) == 0 {
		return nil, nil, nil
	}
	var seenItems map[queue.ItemKey]struct{}
	var seenPtrs map[coldqueue.PointerHash]struct{}
	addItem := func(k queue.ItemKey) {
		if seenItems == nil {
			seenItems = make(map[queue.ItemKey]struct{}, len(muts))
		}
		if _, dup := seenItems[k]; !dup {
			seenItems[k] = struct{}{}
			needItems = append(needItems, k)
		}
	}
	addPayload := func(k queue.ItemKey) {
		if needPayloads == nil {
			needPayloads = make(map[queue.ItemKey]struct{}, len(muts))
		}
		needPayloads[k] = struct{}{}
	}
	addPtr := func(p queue.PointerKey) {
		ph := p.PointerHash()
		if seenPtrs == nil {
			seenPtrs = make(map[coldqueue.PointerHash]struct{}, 4)
		}
		if _, dup := seenPtrs[ph]; !dup {
			seenPtrs[ph] = struct{}{}
			needPtrs = append(needPtrs, p)
		}
	}

	hasEvicted := t.coldEvictedPtrCount.Load() > 0
	hasPossibleEvictedSeq := t.hasPossibleEvictedSequential()
	hasTombs := t.tombstones.HasAny()
	isCommitLease := len(muts) > 1 && muts[0].Op == OpAckLease && muts[1].Op == OpEnqueue
	checkSeqPtrNeed := func(p queue.PointerKey) {
		if queue.IsFinalizePointer(p) {
			return
		}
		st := t.stripeOf(p)
		st.mu.Lock()
		ps := st.ptrs[p]
		need := false
		maxInProg := int64(0)
		if isCommitLease {
			maxInProg = 1
		}
		deltaEmptySeq := ps != nil && !ps.coldMetaLoaded && ps.sequential &&
			ps.hw.Len() == 0 && ps.l0Count == 0 && ps.inProgCount <= maxInProg && ps.inTransitCount == 0
		if (hasPossibleEvictedSeq && (ps == nil || (!ps.coldMetaLoaded && !ps.sequential && !ps.cancelClearedSeq))) || deltaEmptySeq {
			need = true
		} else if hasTombs && ps != nil && ps.coldMetaLoaded && ps.sequential &&
			ps.hw.Len() == 0 && ps.l0Count == 0 && ps.inProgCount <= maxInProg && ps.inTransitCount == 0 && ps.coldCount > 0 {
			need = true
		}
		st.mu.Unlock()
		if need {
			addPtr(p)
		}
	}
	for i := range muts {
		m := &muts[i]
		switch m.Op {
		case OpEnqueue:
			if t.coldItemBloomMayContain(m.ItemIDHash) {
				addItem(m.ItemIDHash)
			}
			if !m.Sequential {
				checkSeqPtrNeed(m.Pointer)
			}
		case OpRequeue:
			if m.HasPointer {
				checkSeqPtrNeed(m.Pointer)
			}
		case OpClaim:
			if queue.IsFinalizePointer(m.Pointer) || m.Flags&queue.ItemFlagFinalize != 0 {
				continue
			}
			if t.scopeCtrl.IsPointerPaused(m.Pointer) {
				continue
			}
			st := t.stripeOf(m.Pointer)
			st.mu.Lock()
			ps := st.ptrs[m.Pointer]
			inHot := ps != nil && ps.hw.HasID(m.ItemIDHash)
			needEvictedMeta := ps == nil || !ps.coldMetaLoaded
			needUnhydratedSeq := hasPossibleEvictedSeq && !m.Sequential && ps != nil && !ps.coldMetaLoaded && !ps.sequential && !ps.cancelClearedSeq
			st.mu.Unlock()
			if needUnhydratedSeq {
				addPtr(m.Pointer)
			}
			if inHot || t.l0.Has(m.ItemIDHash) {
				continue
			}
			t.trackerMu.Lock()
			tracked := t.tracker.HasItem(m.ItemIDHash)
			_, inTransit := t.inTransitCold[m.ItemIDHash]
			t.trackerMu.Unlock()
			if tracked || inTransit {
				continue
			}
			if t.coldItemBloomMayContain(m.ItemIDHash) {
				addItem(m.ItemIDHash)
				addPayload(m.ItemIDHash)
				if needEvictedMeta && hasEvicted {
					addPtr(m.Pointer)
				}
			}
		case OpMutateItemByID:
			t.trackerMu.Lock()
			tracked := t.tracker.HasItem(m.ItemIDHash)
			it, inTransit := t.inTransitCold[m.ItemIDHash]
			t.trackerMu.Unlock()
			if !tracked && !inTransit {
				if t.coldItemBloomMayContain(m.ItemIDHash) {
					addItem(m.ItemIDHash)
					if !m.MutateDelete && m.HasPointer && hasPossibleEvictedSeq && !queue.IsFinalizePointer(m.Pointer) {
						st := t.stripeOf(m.Pointer)
						st.mu.Lock()
						ps := st.ptrs[m.Pointer]
						need := ps == nil || (!ps.coldMetaLoaded && !ps.sequential && !ps.cancelClearedSeq)
						st.mu.Unlock()
						if need {
							addPtr(m.Pointer)
						}
					}
				}
			} else if inTransit && !m.MutateDelete && hasPossibleEvictedSeq && !queue.IsFinalizePointer(it.Pointer) {
				st := t.stripeOf(it.Pointer)
				st.mu.Lock()
				ps := st.ptrs[it.Pointer]
				need := ps == nil || (!ps.coldMetaLoaded && !ps.sequential && !ps.cancelClearedSeq)
				st.mu.Unlock()
				if need {
					addPtr(it.Pointer)
				}
			}
		case OpReconcileRun:
			if m.ReconcileKind == ReconcileKindDropMissing {
				for _, k := range decodeReconcileKeys(m.Payload) {
					if t.coldItemBloomMayContain(k) {
						addItem(k)
					}
				}
			}
		}
	}
	return needItems, needPayloads, needPtrs
}

// checkSeqCacheForNonSeqInsertLocked verifies that coldCache has a fresh
// sequentiality check whenever a non-sequential insertion targets an unhydrated
// or empty-hot cold-backed sequential pointer. Caller locks st.mu.
func (t *Table) checkSeqCacheForNonSeqInsertLocked(ptr queue.PointerKey, ps *pointerState, coldCache *applyColdCache) (applyColdSeqView, bool) {
	if coldCache == nil || t.coldIdx == nil || t.coldItemCount.Load() <= 0 || queue.IsFinalizePointer(ptr) {
		return applyColdSeqView{}, true
	}
	ph := ptr.PointerHash()
	needEvicted := (t.hasPossibleEvictedSequential() && (ps == nil || (!ps.coldMetaLoaded && !ps.sequential && !ps.cancelClearedSeq))) ||
		(ps != nil && !ps.coldMetaLoaded && ps.sequential &&
			ps.hw.Len() == 0 && ps.l0Count == 0 && ps.inProgCount == 0 && ps.inTransitCount == 0)
	needResident := ps != nil && ps.coldMetaLoaded && ps.sequential &&
		ps.hw.Len() == 0 && ps.l0Count == 0 && ps.inProgCount == 0 && ps.inTransitCount == 0 &&
		ps.coldCount > 0 && t.tombstones.HasAny()
	if !needEvicted && !needResident {
		return applyColdSeqView{}, true
	}
	if t.coldSpillSeq.Load() != coldCache.spillSeq || t.ptrOwnerSeq.Load() != coldCache.ownerSeq {
		return applyColdSeqView{}, false
	}
	sv, ok := coldCache.seqChecks[ph]
	if !ok || !sv.checked {
		return applyColdSeqView{}, false
	}
	return sv, true
}

// applySeqModeOnInsertLocked updates ps.sequential and ps.cancelClearedSeq on a
// hot/L0 insertion using the pre-resolved cold check so hot and cold replicas
// maintain identical sequentiality after empty-drain or cross-tier cancels.
// Caller locks st.mu.
func applySeqModeOnInsertLocked(ps *pointerState, reqSequential bool, sv applyColdSeqView) {
	prevSeq := ps.sequential
	if reqSequential {
		ps.sequential = true
		ps.cancelClearedSeq = false
		if !prevSeq {
			ps.resetProvisionalWindowLocked()
		}
		return
	}
	deltaEmpty := ps.hw.Len() == 0 && ps.l0Count == 0 && ps.inProgCount == 0 && ps.inTransitCount == 0
	if !ps.coldMetaLoaded {
		if sv.checked {
			if ps.sequential {
				if deltaEmpty && !sv.hasLiveCold {
					ps.sequential = false
					ps.cancelClearedSeq = true
				}
			} else if sv.hasEvictedSeq {
				if sv.hasLiveCold {
					ps.sequential = true
					ps.cancelClearedSeq = false
				} else if deltaEmpty {
					ps.sequential = false
					ps.cancelClearedSeq = true
				}
			}
		}
		if ps.sequential != prevSeq {
			ps.resetProvisionalWindowLocked()
		}
		return
	}
	if ps.sequential && deltaEmpty {
		if ps.coldCount == 0 || (sv.checked && !sv.hasLiveCold) {
			ps.sequential = false
			ps.cancelClearedSeq = false
		}
	}
	if ps.sequential != prevSeq {
		ps.resetProvisionalWindowLocked()
	}
}

type liveColdItemLookup struct {
	entry ColdIndexEntry
	ptr   queue.PointerKey
	found bool
}

// lookupLiveColdItemsBatchErrAt resolves a batch of item keys at
// (maxValid, aborted) via ColdIndex.GetItemsBatch and applies the exact same
// error handling, retirement masking, pointer resolution, and tombstone
// filtering as lookupLiveColdItemErrAt.
// The caller must not own cmu, st.mu, or trackerMu.
func (t *Table) lookupLiveColdItemsBatchErrAt(itemKeys []queue.ItemKey, maxValid uint64, aborted []EpochRange) ([]liveColdItemLookup, error) {
	return t.lookupLiveColdItemsBatchAt(itemKeys, maxValid, aborted, true)
}

func (t *Table) lookupLiveColdItemsBatchAt(itemKeys []queue.ItemKey, maxValid uint64, aborted []EpochRange, recordErrors bool) ([]liveColdItemLookup, error) {
	if len(itemKeys) == 0 {
		return nil, nil
	}
	out := make([]liveColdItemLookup, len(itemKeys))
	if t.coldIdx == nil || t.coldItemCount.Load() <= 0 {
		return out, nil
	}
	raw, err := t.coldIdx.GetItemsBatch(itemKeys, maxValid, aborted)
	if err != nil {
		if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
			return out, nil
		}
		if errors.Is(err, ErrColdIndexClosed) {
			return nil, err
		}
		if isFatalColdStorageErr(err) {
			if recordErrors {
				t.recordColdIdxFatalErr(err)
			}
			return nil, err
		}
		if isCallerValidationColdIdxErr(err) {
			return nil, err
		}
		if recordErrors {
			t.recordColdIdxErr(err)
		}
		return nil, fmt.Errorf("%w: %w", errTransientColdIdxRead, err)
	}
	type resolvedPtr struct {
		ptr   queue.PointerKey
		found bool
	}
	var ptrCache map[coldqueue.PointerHash]resolvedPtr
	for i := range raw {
		if !raw[i].Found {
			continue
		}
		ent := raw[i].Entry
		if t.isColdIdxEntryRetired(ent.ItemIDHash, ent.SpillEpoch, ent.MutLSN) {
			continue
		}
		var (
			ptr    queue.PointerKey
			hasPtr bool
			pErr   error
		)
		if ptrCache != nil {
			if cached, ok := ptrCache[ent.PointerHash]; ok {
				ptr, hasPtr = cached.ptr, cached.found
			} else {
				ptr, hasPtr, pErr = t.resolvePointerKeyAtMode(ent.PointerHash, maxValid, aborted, recordErrors)
				if pErr != nil {
					return nil, pErr
				}
				ptrCache[ent.PointerHash] = resolvedPtr{ptr: ptr, found: hasPtr}
			}
		} else {
			ptr, hasPtr, pErr = t.resolvePointerKeyAtMode(ent.PointerHash, maxValid, aborted, recordErrors)
			if pErr != nil {
				return nil, pErr
			}
			if len(raw) > 1 {
				ptrCache = make(map[coldqueue.PointerHash]resolvedPtr, 4)
				ptrCache[ent.PointerHash] = resolvedPtr{ptr: ptr, found: hasPtr}
			}
		}
		if !hasPtr {
			continue
		}
		if t.tombstones.IsColdItemDead(ptr.Scope.L4, ent.PointerHash, ent.GroupID, ent.ItemIDHash, ent.EnqueueLSN, ent.MutLSN) {
			continue
		}
		out[i] = liveColdItemLookup{
			entry: ent,
			ptr:   ptr,
			found: true,
		}
	}
	return out, nil
}

// hydrateColdItemPayloadsOffLock hydrates full ItemID/ConstraintKeys/Payload
// bytes for payloadKeys already marked found in items, coalescing shallow
// Pebble FIFO scans per pointer and ODirect disk reads via ReadItemsBatch.
// Shared between resolveApplyColdOffLock and followerColdPrefetcher.
// The caller must not own cmu, st.mu, or trackerMu.
func (t *Table) hydrateColdItemPayloadsOffLock(items map[queue.ItemKey]applyColdItemView, payloadKeys []queue.ItemKey, maxValid uint64, aborted []EpochRange, recordErrors bool) error {
	if len(payloadKeys) == 0 {
		return nil
	}
	type shallowGroup struct {
		ptrHash coldqueue.PointerHash
		minAtMS int64
		maxAtMS int64
		keys    []queue.ItemKey
	}
	var shallowOrder []coldqueue.PointerHash
	var shallowGroups map[coldqueue.PointerHash]*shallowGroup
	var odirectKeys []queue.ItemKey
	var odirectReqs []coldqueue.ReadItemReq

	for _, k := range payloadKeys {
		iv, ok := items[k]
		if !ok || !iv.found || iv.hasPayload {
			continue
		}
		ent := iv.entry
		if ent.IsShallow && t.coldIdx != nil {
			if shallowGroups == nil {
				shallowGroups = make(map[coldqueue.PointerHash]*shallowGroup, 4)
			}
			g := shallowGroups[ent.PointerHash]
			if g == nil {
				g = &shallowGroup{
					ptrHash: ent.PointerHash,
					minAtMS: ent.AtMS,
					maxAtMS: ent.AtMS,
				}
				shallowGroups[ent.PointerHash] = g
				shallowOrder = append(shallowOrder, ent.PointerHash)
			} else {
				if ent.AtMS < g.minAtMS {
					g.minAtMS = ent.AtMS
				}
				if ent.AtMS > g.maxAtMS {
					g.maxAtMS = ent.AtMS
				}
			}
			g.keys = append(g.keys, k)
		} else {
			odirectKeys = append(odirectKeys, k)
			odirectReqs = append(odirectReqs, coldqueue.ReadItemReq{
				Ptr:        ent.PointerHash,
				ItemIDHash: ent.ItemIDHash,
				EnqueueLSN: ent.EnqueueLSN,
				MutLSN:     ent.MutLSN,
				AtMS:       ent.AtMS,
				Hint:       ent.ColdLoc,
			})
		}
	}

	// Hydrate shallow cold FIFO items ('q') coalesced per pointer.
	for _, ph := range shallowOrder {
		g := shallowGroups[ph]
		scanned, err := t.coldIdx.ScanShallowFIFO(ShallowFIFOScanOptions{
			PointerHash: g.ptrHash,
			Lane:        coldqueue.LaneNormal,
			HasFromMS:   true,
			FromMS:      g.minAtMS,
			HasUntilMS:  true,
			UntilMS:     g.maxAtMS,
			Limit:       math.MaxInt,
		}, maxValid, aborted)
		if err != nil {
			if errors.Is(err, ErrColdIndexClosed) {
				if t.closed.Load() {
					return queue.ErrClosed
				}
				return err
			}
			if isFatalColdStorageErr(err) {
				if recordErrors {
					t.recordColdIdxFatalErr(err)
				}
				return err
			}
			if recordErrors {
				t.recordColdIdxErr(err)
			}
			return fmt.Errorf("%w: %w", errTransientColdIdxRead, err)
		}
		want := make(map[queue.ItemKey]ColdIndexEntry, len(g.keys))
		for _, k := range g.keys {
			want[k] = items[k].entry
		}
		for i := range scanned {
			ci := &scanned[i].Item
			ent, needed := want[ci.ItemIDHash]
			if !needed {
				continue
			}
			if ci.EnqueueLSN == ent.EnqueueLSN && coldItemMutLSN(ci) == ent.MutLSN {
				iv := items[ci.ItemIDHash]
				iv.hasPayload = true
				iv.itemID = ci.ItemID
				iv.constraintKeys = ci.ConstraintKeys
				iv.payload = ci.Payload
				items[ci.ItemIDHash] = iv
				delete(want, ci.ItemIDHash)
				if len(want) == 0 {
					break
				}
			}
		}
		// If a shallow item was promoted to ODirect concurrently, fall back
		// to ODirect lookup (same fallback path as GetItem).
		for _, k := range g.keys {
			if _, missing := want[k]; !missing {
				continue
			}
			ent := items[k].entry
			odirectKeys = append(odirectKeys, k)
			odirectReqs = append(odirectReqs, coldqueue.ReadItemReq{
				Ptr:        ent.PointerHash,
				ItemIDHash: ent.ItemIDHash,
				EnqueueLSN: ent.EnqueueLSN,
				MutLSN:     ent.MutLSN,
				AtMS:       ent.AtMS,
				Hint:       ent.ColdLoc,
			})
		}
	}

	// Hydrate ODirect cold items with block/slot-coalesced batch reads.
	if len(odirectReqs) > 0 && t.cold != nil {
		handleColdReadErr := func(err error) error {
			if errors.Is(err, coldqueue.ErrStoreClosed) {
				if t.closed.Load() {
					return queue.ErrClosed
				}
				return err
			}
			if isFatalColdStorageErr(err) {
				if recordErrors {
					t.recordColdIdxFatalErr(err)
				}
				return err
			}
			if recordErrors {
				t.recordColdIdxErr(err)
			}
			return fmt.Errorf("%w: %w", errTransientColdIdxRead, err)
		}
		if bs, ok := t.cold.(coldBatchReadStore); ok {
			res, err := bs.ReadItemsBatch(context.Background(), t.vshard, odirectReqs)
			if err != nil {
				return handleColdReadErr(err)
			}
			for i, r := range res {
				if !r.Found {
					continue
				}
				k := odirectKeys[i]
				iv := items[k]
				iv.hasPayload = true
				iv.itemID = r.Item.ItemID
				iv.constraintKeys = r.Item.ConstraintKeys
				iv.payload = r.Item.Payload
				items[k] = iv
			}
		} else if ciStore, ok := t.cold.(coldInspectionStore); ok {
			ctx := context.Background()
			for i, req := range odirectReqs {
				ci, found, err := ciStore.ReadItemAt(ctx, t.vshard, req.Ptr, req.ItemIDHash, req.EnqueueLSN, req.MutLSN, req.AtMS, req.Hint)
				if err != nil {
					return handleColdReadErr(err)
				}
				if !found {
					continue
				}
				k := odirectKeys[i]
				iv := items[k]
				iv.hasPayload = true
				iv.itemID = ci.ItemID
				iv.constraintKeys = ci.ConstraintKeys
				iv.payload = ci.Payload
				items[k] = iv
			}
		}
	}
	return nil
}

// resolveApplyColdOffLock performs all ColdIndex lookups and OpClaim cold
// payload hydrations for one overlay record (or coalesced batch window)
// strictly OFF cmu, st.mu, and trackerMu.
func (t *Table) resolveApplyColdOffLock(needItems []queue.ItemKey, needPayloads map[queue.ItemKey]struct{}, needPtrs []queue.PointerKey) (applyColdCache, error) {
	restoreGen := t.restoreGen.Load()
	maxValid, aborted := t.coldIdxReadState()
	ownerSeq := t.ptrOwnerSeq.Load()
	runOwnerSeq := t.runOwnerSeq.Load()
	spillSeq := t.coldSpillSeq.Load()
	cache := applyColdCache{
		maxValid:    maxValid,
		aborted:     aborted,
		ownerSeq:    ownerSeq,
		runOwnerSeq: runOwnerSeq,
		spillSeq:    spillSeq,
	}
	if len(needItems) > 0 {
		cache.items = make(map[queue.ItemKey]applyColdItemView, len(needItems))

		uncachedItems := needItems
		if t.followerPrefetch != nil && len(needPayloads) > 0 {
			if prefetched := t.followerPrefetch.takeBatch(needItems, needPayloads, restoreGen); len(prefetched) > 0 {
				uncachedItems = nil
				for i, k := range needItems {
					if pf := prefetched[i]; pf != nil {
						// Strictly validate against current epoch state,
						// pending retirement masks, tombstones/coldSuperseded,
						// and coldPrefetchGen (checked AFTER retired/tombstone
						// checks so mask release or tombstone GC cannot create
						// a zombie hit). Any failure falls back synchronously.
						valid := pf.restoreGen == restoreGen &&
							IsValidColdIdxEpoch(pf.entry.SpillEpoch, maxValid, aborted) &&
							!t.isColdIdxEntryRetired(pf.entry.ItemIDHash, pf.entry.SpillEpoch, pf.entry.MutLSN) &&
							!t.tombstones.IsColdItemDead(pf.ptr.Scope.L4, pf.entry.PointerHash, pf.entry.GroupID, pf.entry.ItemIDHash, pf.entry.EnqueueLSN, pf.entry.MutLSN) &&
							pf.invalGen == t.coldPrefetchGen.Load() &&
							t.restoreGen.Load() == restoreGen
						if valid {
							cache.items[k] = applyColdItemView{
								entry:          pf.entry,
								ptr:            pf.ptr,
								found:          true,
								hasPayload:     true,
								itemID:         pf.itemID,
								constraintKeys: pf.constraintKeys,
								payload:        pf.payload,
							}
							t.followerPrefetch.cacheHits.Add(1)
							continue
						}
						t.followerPrefetch.cacheRejects.Add(1)
					}
					uncachedItems = append(uncachedItems, k)
				}
			}
		}

		if len(uncachedItems) > 0 {
			lookedUp, err := t.lookupLiveColdItemsBatchErrAt(uncachedItems, maxValid, aborted)
			if err != nil {
				return applyColdCache{}, err
			}
			var payloadKeys []queue.ItemKey
			for i, k := range uncachedItems {
				ent, ptr, ok := lookedUp[i].entry, lookedUp[i].ptr, lookedUp[i].found
				cache.items[k] = applyColdItemView{entry: ent, ptr: ptr, found: ok}
				if !ok || len(needPayloads) == 0 {
					continue
				}
				if _, wantPayload := needPayloads[k]; wantPayload {
					payloadKeys = append(payloadKeys, k)
				}
			}
			if len(payloadKeys) > 0 {
				if err := t.hydrateColdItemPayloadsOffLock(cache.items, payloadKeys, maxValid, aborted, true); err != nil {
					return applyColdCache{}, err
				}
			}
		}
	}
	if len(needPtrs) > 0 && t.coldIdx != nil {
		cache.evictedPtrs = make(map[coldqueue.PointerHash]applyColdPtrView, len(needPtrs))
		cache.seqChecks = make(map[coldqueue.PointerHash]applyColdSeqView, len(needPtrs))
		for _, p := range needPtrs {
			ph := p.PointerHash()
			var (
				resLoaded bool
				resSeq    bool
				deltaSeq  bool
				resTier   ColdStorageTier
				resFIFO   int64
				resWheel  int64
			)
			st := t.stripeOf(p)
			st.mu.Lock()
			if ps := st.ptrs[p]; ps != nil {
				if ps.coldMetaLoaded {
					resLoaded = true
					resSeq = ps.sequential
					resTier = ps.coldStorageTier
					resFIFO = ps.coldFIFOCount()
					resWheel = ps.coldWheelCount
				} else if ps.sequential {
					deltaSeq = true
				}
			}
			st.mu.Unlock()
			if resLoaded {
				if resSeq && (resFIFO > 0 || resWheel > 0) {
					live, lErr := t.hasLiveColdItemForPointer(p, resTier, resFIFO, resWheel, maxValid, aborted)
					if lErr != nil {
						if isFatalColdStorageErr(lErr) {
							t.recordColdIdxFatalErr(lErr)
							return applyColdCache{}, lErr
						}
						t.recordColdIdxErr(lErr)
						return applyColdCache{}, fmt.Errorf("%w: %w", errTransientColdIdxRead, lErr)
					}
					cache.seqChecks[ph] = applyColdSeqView{checked: true, hasEvictedSeq: false, hasLiveCold: live}
				} else {
					cache.seqChecks[ph] = applyColdSeqView{checked: true, hasEvictedSeq: false, hasLiveCold: false}
				}
				continue
			}
			meta, ok, err := t.coldIdx.GetPointerMeta(p.Scope.L4, ph, maxValid, aborted)
			if err != nil {
				if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
					continue
				}
				if errors.Is(err, ErrColdIndexClosed) {
					return applyColdCache{}, err
				}
				if isFatalColdStorageErr(err) {
					t.recordColdIdxFatalErr(err)
					return applyColdCache{}, err
				}
				t.recordColdIdxErr(err)
				return applyColdCache{}, fmt.Errorf("%w: %w", errTransientColdIdxRead, err)
			}
			cache.evictedPtrs[ph] = applyColdPtrView{meta: meta, found: ok}
			if ok && (meta.Sequential || deltaSeq) {
				live, lErr := t.hasLiveColdItemForPointer(p, meta.StorageTier, coldMetaFIFOCount(meta), meta.ColdWheelCount, maxValid, aborted)
				if lErr != nil {
					if isFatalColdStorageErr(lErr) {
						t.recordColdIdxFatalErr(lErr)
						return applyColdCache{}, lErr
					}
					t.recordColdIdxErr(lErr)
					return applyColdCache{}, fmt.Errorf("%w: %w", errTransientColdIdxRead, lErr)
				}
				cache.seqChecks[ph] = applyColdSeqView{checked: true, hasEvictedSeq: meta.Sequential, hasLiveCold: live}
			} else {
				cache.seqChecks[ph] = applyColdSeqView{checked: true, hasEvictedSeq: false, hasLiveCold: false}
			}
		}
	}
	// Resolve evicted pointer metadata for cold items discovered via needItems
	// (e.g. non-delete OpMutateItemByID without a pointer hint or after a
	// cross-pointer requeue) so sequentiality is inherited onto unhydrated deltas.
	if len(cache.items) > 0 && t.coldIdx != nil && t.hasPossibleEvictedSequential() {
		for _, iv := range cache.items {
			if !iv.found || queue.IsFinalizePointer(iv.ptr) {
				continue
			}
			ph := iv.ptr.PointerHash()
			if _, exists := cache.evictedPtrs[ph]; exists {
				continue
			}
			st := t.stripeOf(iv.ptr)
			st.mu.Lock()
			ps := st.ptrs[iv.ptr]
			need := ps == nil || (!ps.coldMetaLoaded && !ps.sequential && !ps.cancelClearedSeq)
			st.mu.Unlock()
			if !need {
				continue
			}
			meta, ok, err := t.coldIdx.GetPointerMeta(iv.ptr.Scope.L4, ph, maxValid, aborted)
			if err != nil {
				if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
					continue
				}
				if errors.Is(err, ErrColdIndexClosed) {
					return applyColdCache{}, err
				}
				if isFatalColdStorageErr(err) {
					t.recordColdIdxFatalErr(err)
					return applyColdCache{}, err
				}
				t.recordColdIdxErr(err)
				return applyColdCache{}, fmt.Errorf("%w: %w", errTransientColdIdxRead, err)
			}
			if cache.evictedPtrs == nil {
				cache.evictedPtrs = make(map[coldqueue.PointerHash]applyColdPtrView, 1)
			}
			cache.evictedPtrs[ph] = applyColdPtrView{meta: meta, found: ok}
		}
	}
	return cache, nil
}
