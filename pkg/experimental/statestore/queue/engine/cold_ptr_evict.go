package engine

import (
	"errors"
	"fmt"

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
// have been published to t.coldIdxAborted before calling this method.
// Caller locks coldGateMu.
func (t *Table) publishStagedEpochLocked(stagedEpoch uint64) {
	for {
		cur := t.currentSpillEpoch.Load()
		if stagedEpoch <= cur || t.currentSpillEpoch.CompareAndSwap(cur, stagedEpoch) {
			break
		}
	}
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
	_, curAborted := t.coldIdxReadState()
	next := make([]EpochRange, 0, len(curAborted)+1)
	next = append(next, curAborted...)
	next = append(next, EpochRange{From: stagedEpoch, To: stagedEpoch})
	t.setColdIdxAborted(next)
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

// drainPendingWheelDecsUnderColdGateLocked retries all retained wheel removal
// deltas exactly-once. Entries are deleted only after decEvictedWheelCount
// succeeds. Caller locks coldGateMu (and MUST NOT hold cmu).
func (t *Table) drainPendingWheelDecsUnderColdGateLocked(events *[]queue.ReadyEvent) error {
	if len(t.pendingEvictedWheelDecs) == 0 {
		t.pendingWheelDecCount.Store(0)
		return nil
	}
	var firstErr error
	for ptrHash, rec := range t.pendingEvictedWheelDecs {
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
		if dErr := t.decEvictedWheelCountUnderColdGateLocked(rec.ptr, rec.count, events); dErr != nil {
			t.recordColdIdxRetryErr(dErr)
			if firstErr == nil {
				firstErr = dErr
			}
			continue
		}
		delete(t.pendingEvictedWheelDecs, ptrHash)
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
// Caller MUST NOT hold cmu, st.mu, or trackerMu.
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
		return queue.PointerKey{}, false, fmt.Errorf("%w: %w", errTransientColdIdxRead, err)
	}
	return ptr, ok, nil
}

// isPointerEvictableLocked reports whether ps can be evicted from DRAM st.ptrs
// & ptrReg into ColdIndex ('h'/'p'). Evicts only Cold-Wheel-only non-ready,
// non-parked, non-sequential pointers with zero hot/in-flight work and no
// pending sequential claims or pending cancellations.
// Caller locks st.mu.
func (t *Table) isPointerEvictableLocked(st *stripe, ps *pointerState) bool {
	if !t.coldPtrEvictionEnabled || t.coldIdx == nil || ps == nil {
		return false
	}
	if !ps.coldMetaLoaded {
		return false
	}
	if ps.coldCount <= 0 || ps.coldCount != ps.coldWheelCount {
		return false
	}
	if ps.hw.Len() != 0 || ps.l0Count != 0 || ps.inProgCount != 0 || ps.provisionalCount != 0 || ps.inTransitCount != 0 {
		return false
	}
	if ps.parked || ps.isReady || ps.sequential {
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
// ColdIndex ('h'/'p') as a single atomic ownership change:
//  1. Snapshot ps and its stateRev under st.mu.
//  2. Stage 'h'+'p' at an unpublished epoch (> currentSpillEpoch).
//  3. Re-acquire st.mu and verify the exact pointer instance, stateRev, full
//     eligibility, and zero pending cancellation.
//  4. On match, publish stagedEpoch and move ownership + gauges in one critical
//     section; on mismatch, abort stagedEpoch so the staged record stays invisible.
//
// Caller locks coldGateMu (and MUST NOT hold cmu or st.mu).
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
	meta := ColdPointerMeta{
		Pointer:           ptr,
		PointerHash:       ptr.PointerHash(),
		ColdCount:         ps.coldCount,
		ColdWheelCount:    ps.coldWheelCount,
		ColdFloorMS:       ps.hw.coldFloorMS,
		ColdTailMaxAtMS:   ps.hw.coldTailMaxAtMS,
		ColdWheelMinAtMS:  ps.coldWheelMinAtMS,
		Parked:            ps.parked,
		WakeAtMS:          ps.wakeAtMS,
		LastUnparkedAtMS:  ps.lastUnparkedAtMS,
		Sequential:        ps.sequential,
		StorageTier:       ps.coldStorageTier,
		ShallowFIFOBytes:  ps.shallowFIFOBytes,
		NormPoppedMaxAtMS: ps.normPoppedMaxAtMS,
	}
	st.mu.Unlock()

	stageEp := t.allocStagedEpochLocked()
	if err := t.coldIdx.PutPointerMeta(stageEp, []ColdPointerMeta{meta}); err != nil {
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
	t.publishStagedEpochLocked(stageEp)
	cur.setColdStorageTierLocked(t, ColdStorageTierNone)
	delete(st.ptrs, ptr)
	t.ptrReg.Unregister(ptr)
	t.coldEvictedPtrCount.Add(1)
	t.evictedColdItemCount.Add(meta.ColdCount)
	t.evictedColdWheelCount.Add(meta.ColdWheelCount)
	t.ptrOwnerSeq.Add(1)
	t.coldPtrVersionWriteSeq.Add(1)
	st.mu.Unlock()
	return true, nil
}

// hydratePointerUnderColdGateLocked moves an evicted pointer (or an unhydrated
// DRAM delta pointerState) from Pebble 'p' ownership back to DRAM ownership as
// one atomic transition:
//  1. Read 'p' at the current published read view.
//  2. If a CancelPointer targeted ptr while evicted (evictedCancelPending),
//     retire 'p' (keeping 'h' for wheel records/tombstones), decrement cold
//     gauges by the canceled pre-cancel count, and preserve any post-cancel
//     DRAM hot items in ps.
//  3. Otherwise, stage retirement of 'p' (includeHash=false) at an unpublished
//     epoch, then publish and merge cold metadata into ps under st.mu while
//     preserving newer DRAM fields (e.g. LastUnparkedAtMS, hw, l0Count).
//
// Caller locks coldGateMu (and MUST NOT hold cmu or st.mu).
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
		st.mu.Lock()
		if ps := st.ptrs[ptr]; ps != nil && !ps.coldMetaLoaded {
			ps.coldMetaLoaded = true
			ps.stateRev++
			t.unhydratedDeltaCount.Add(-1)
			t.maybePrunePointerLocked(st, ps)
		}
		st.mu.Unlock()
		return false, nil
	}

	// Stage retirement of 'p' (keep 'h' alive so wheel records & tombstones can
	// still resolve ptrHash until scrub).
	stageEp := t.allocStagedEpochLocked()
	ref := ColdPointerKeyRef{ScopeL4: ptr.Scope.L4, PointerHash: ptrHash}
	if err := t.coldIdx.MarkPointerMetaDeleted(stageEp, []ColdPointerKeyRef{ref}, false); err != nil {
		t.abortStagedEpochLocked(stageEp)
		return false, err
	}

	st.mu.Lock()
	ps := st.ptrs[ptr]
	if ps != nil && ps.coldMetaLoaded {
		// Defensive: already hydrated (should not happen under coldGateMu).
		st.mu.Unlock()
		t.abortStagedEpochLocked(stageEp)
		return false, nil
	}

	// Check evictedCancelPending under st.mu so we serialize cleanly with
	// applyCancelPointerLocked (which also holds st.mu when setting it).
	cancelLSN, hasPendingCancel := t.peekEvictedPtrCancelPending(ptrHash)

	t.publishStagedEpochLocked(stageEp)
	t.coldEvictedPtrCount.Add(-1)
	t.evictedColdItemCount.Add(-meta.ColdCount)
	t.evictedColdWheelCount.Add(-meta.ColdWheelCount)
	t.coldPtrVersionWriteSeq.Add(1)

	if hasPendingCancel {
		// All meta.ColdCount items in 'p' predate cancelLSN (an unhydrated delta
		// cannot spill before hydration), so subtract them from global gauges and
		// keep any post-cancel hot/inProg items already in ps untouched.
		t.coldItemCount.Add(-meta.ColdCount)
		t.backlogSize.Add(-meta.ColdCount)
		t.clearEvictedPtrCancelPendingIfAtMost(ptrHash, cancelLSN)
		if ps != nil {
			wasUnhydrated := !ps.coldMetaLoaded
			ps.coldMetaLoaded = true
			if meta.LastUnparkedAtMS > ps.lastUnparkedAtMS {
				ps.lastUnparkedAtMS = meta.LastUnparkedAtMS
			}
			ps.stateRev++
			if wasUnhydrated {
				t.unhydratedDeltaCount.Add(-1)
			}
			t.maybePrunePointerLocked(st, ps)
		}
		t.ptrOwnerSeq.Add(1)
		st.mu.Unlock()
		return true, nil
	}

	wasUnhydrated := false
	if ps == nil {
		ps = newPointerState(ptr)
		ps.coldMetaLoaded = true
		st.ptrs[ptr] = ps
		t.ptrReg.Register(ptr)
	} else {
		wasUnhydrated = !ps.coldMetaLoaded
		ps.coldMetaLoaded = true
	}

	// Merge cold base fields into ps while preserving any newer DRAM changes.
	ps.coldCount += meta.ColdCount
	ps.coldWheelCount += meta.ColdWheelCount
	if ps.coldStorageTier == ColdStorageTierNone && meta.StorageTier != ColdStorageTierNone {
		ps.setColdStorageTierLocked(t, meta.StorageTier)
		if meta.StorageTier == ColdStorageTierPebble && ps.shallowTombSafeLSN == 0 {
			ps.shallowTombSafeLSN = 1
		}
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
	if meta.Sequential {
		ps.sequential = true
	}
	if meta.Parked && !ps.parked {
		ps.parked = true
		ps.wakeAtMS = meta.WakeAtMS
	}
	if ps.coldCount > 0 {
		st.markColdDirtyLocked(ptrHash)
	}
	ps.stateRev++
	if wasUnhydrated {
		t.unhydratedDeltaCount.Add(-1)
	}
	t.ptrOwnerSeq.Add(1)
	st.mu.Unlock()
	return true, nil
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
// up to maxCount eligible Cold-Wheel-only pointers into ColdIndex ('h'/'p').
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
		// If a foreground delta appeared while 'p' was being retired, fold the
		// non-count metadata (e.g. LastUnparkedAtMS) into the delta and promote
		// it to fully loaded so metadata is never lost when 'p' disappears.
		if ps := st.ptrs[ptr]; ps != nil && !ps.coldMetaLoaded {
			if meta.LastUnparkedAtMS > ps.lastUnparkedAtMS {
				ps.lastUnparkedAtMS = meta.LastUnparkedAtMS
			}
			if meta.Sequential {
				ps.sequential = true
			}
			if meta.Parked && !ps.parked {
				ps.parked = true
				ps.wakeAtMS = meta.WakeAtMS
			}
			ps.coldMetaLoaded = true
			ps.stateRev++
			t.unhydratedDeltaCount.Add(-1)
			t.updatePointerReadinessLocked(ps, events)
			t.maybePrunePointerLocked(st, ps)
		}
		t.ptrOwnerSeq.Add(1)
	}
	t.coldPtrVersionWriteSeq.Add(1)
	st.mu.Unlock()
	return nil
}

// cancelEvictedPointerUnderColdGateLocked retires Pebble 'p' (keeping 'h' for
// wheel records/tombstones) and decrements cold gauges for a CancelPointer that
// targeted an evicted/delta pointer. Safe to retry and race-safe against
// concurrent hydration or post-cancel enqueues.
// Caller locks coldGateMu (off cmu).
func (t *Table) cancelEvictedPointerUnderColdGateLocked(ptr queue.PointerKey, ptrHash coldqueue.PointerHash, cancelLSN uint64) error {
	if t.coldIdx == nil {
		t.clearEvictedPtrCancelPendingIfAtMost(ptrHash, cancelLSN)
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
		st := t.stripeOf(ptr)
		st.mu.Lock()
		t.clearEvictedPtrCancelPendingIfAtMost(ptrHash, pendingLSN)
		if ps := st.ptrs[ptr]; ps != nil && !ps.coldMetaLoaded {
			ps.coldMetaLoaded = true
			ps.stateRev++
			t.unhydratedDeltaCount.Add(-1)
			t.maybePrunePointerLocked(st, ps)
		}
		st.mu.Unlock()
		return nil
	}

	stageEp := t.allocStagedEpochLocked()
	ref := ColdPointerKeyRef{ScopeL4: ptr.Scope.L4, PointerHash: ptrHash}
	if err := t.coldIdx.MarkPointerMetaDeleted(stageEp, []ColdPointerKeyRef{ref}, false); err != nil {
		t.abortStagedEpochLocked(stageEp)
		return err
	}

	st := t.stripeOf(ptr)
	st.mu.Lock()
	t.publishStagedEpochLocked(stageEp)
	t.coldEvictedPtrCount.Add(-1)
	t.evictedColdItemCount.Add(-meta.ColdCount)
	t.evictedColdWheelCount.Add(-meta.ColdWheelCount)
	t.coldItemCount.Add(-meta.ColdCount)
	t.backlogSize.Add(-meta.ColdCount)
	t.coldPtrVersionWriteSeq.Add(1)
	t.clearEvictedPtrCancelPendingIfAtMost(ptrHash, pendingLSN)
	if ps := st.ptrs[ptr]; ps != nil && !ps.coldMetaLoaded {
		// Preserve any post-cancel hot/inProg items already in ps!
		ps.coldMetaLoaded = true
		if meta.LastUnparkedAtMS > ps.lastUnparkedAtMS {
			ps.lastUnparkedAtMS = meta.LastUnparkedAtMS
		}
		ps.stateRev++
		t.unhydratedDeltaCount.Add(-1)
		t.maybePrunePointerLocked(st, ps)
	}
	t.ptrOwnerSeq.Add(1)
	st.mu.Unlock()
	return nil
}

// ============================================================================
// Off-Lock Pre-Resolution for Cold Apply & Follower Replay
// ============================================================================

type applyColdItemView struct {
	entry ColdIndexEntry
	ptr   queue.PointerKey
	found bool
}

type applyColdPtrView struct {
	meta  ColdPointerMeta
	found bool
}

var errApplyColdCacheStale = errors.New("statestore/queue: apply cold cache stale")

// applyColdCache holds cold item and evicted-pointer lookups pre-resolved
// strictly outside cmu, st.mu, and trackerMu before applyRecordLocked runs.
type applyColdCache struct {
	maxValid    uint64
	aborted     []EpochRange
	ownerSeq    uint64
	spillSeq    uint64
	items       map[queue.ItemKey]applyColdItemView
	evictedPtrs map[coldqueue.PointerHash]applyColdPtrView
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

// lookupLiveItem validates a pre-resolved cold item against current in-memory
// retirement masks and tombstones under apply locks (zero ColdIndex I/O).
func (c *applyColdCache) lookupLiveItem(t *Table, itemKey queue.ItemKey) (ColdIndexEntry, queue.PointerKey, bool) {
	if c == nil || len(c.items) == 0 {
		return ColdIndexEntry{}, queue.PointerKey{}, false
	}
	v, ok := c.items[itemKey]
	if !ok || !v.found {
		return ColdIndexEntry{}, queue.PointerKey{}, false
	}
	if t.isColdIdxEntryRetired(v.entry.ItemIDHash, v.entry.SpillEpoch, v.entry.MutLSN) {
		return ColdIndexEntry{}, queue.PointerKey{}, false
	}
	if t.tombstones.IsColdItemDead(v.ptr.Scope.L4, v.entry.PointerHash, v.entry.GroupID, v.entry.ItemIDHash, v.entry.EnqueueLSN, v.entry.MutLSN) {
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
// returns any item keys and evicted pointers that require off-lock ColdIndex
// resolution before applyRecordLocked executes.
func (t *Table) collectApplyColdNeedsLocked(muts []Mutation) (needItems []queue.ItemKey, needPtrs []queue.PointerKey) {
	if t.coldIdx == nil || t.coldItemCount.Load() <= 0 || len(muts) == 0 {
		return nil, nil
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
	for i := range muts {
		m := &muts[i]
		switch m.Op {
		case OpEnqueue:
			addItem(m.ItemIDHash)
		case OpClaim:
			if t.scopeCtrl.IsPointerPaused(m.Pointer) {
				continue
			}
			st := t.stripeOf(m.Pointer)
			st.mu.Lock()
			ps := st.ptrs[m.Pointer]
			inHot := ps != nil && ps.hw.HasID(m.ItemIDHash)
			psMissing := ps == nil
			st.mu.Unlock()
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
			addItem(m.ItemIDHash)
			if psMissing && hasEvicted {
				addPtr(m.Pointer)
			}
		case OpMutateItemByID:
			t.trackerMu.Lock()
			tracked := t.tracker.HasItem(m.ItemIDHash)
			_, inTransit := t.inTransitCold[m.ItemIDHash]
			t.trackerMu.Unlock()
			if !tracked && !inTransit {
				addItem(m.ItemIDHash)
			}
		}
	}
	return needItems, needPtrs
}

// resolveApplyColdOffLock performs all ColdIndex lookups for one overlay record
// strictly OFF cmu, st.mu, and trackerMu.
func (t *Table) resolveApplyColdOffLock(needItems []queue.ItemKey, needPtrs []queue.PointerKey) (applyColdCache, error) {
	maxValid, aborted := t.coldIdxReadState()
	ownerSeq := t.ptrOwnerSeq.Load()
	spillSeq := t.coldSpillSeq.Load()
	cache := applyColdCache{
		maxValid: maxValid,
		aborted:  aborted,
		ownerSeq: ownerSeq,
		spillSeq: spillSeq,
	}
	if len(needItems) > 0 {
		cache.items = make(map[queue.ItemKey]applyColdItemView, len(needItems))
		for _, k := range needItems {
			ent, ptr, ok, err := t.lookupLiveColdItemErrAt(k, maxValid, aborted)
			if err != nil {
				return applyColdCache{}, err
			}
			cache.items[k] = applyColdItemView{entry: ent, ptr: ptr, found: ok}
		}
	}
	if len(needPtrs) > 0 && t.coldIdx != nil {
		cache.evictedPtrs = make(map[coldqueue.PointerHash]applyColdPtrView, len(needPtrs))
		for _, p := range needPtrs {
			ph := p.PointerHash()
			meta, ok, err := t.coldIdx.GetPointerMeta(p.Scope.L4, ph, maxValid, aborted)
			if err != nil {
				if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
					continue
				}
				if errors.Is(err, ErrColdIndexClosed) {
					return applyColdCache{}, err
				}
				return applyColdCache{}, fmt.Errorf("%w: %w", errTransientColdIdxRead, err)
			}
			cache.evictedPtrs[ph] = applyColdPtrView{meta: meta, found: ok}
		}
	}
	return cache, nil
}

