package engine

import (
	"math"
	"sort"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

// shallowItemBytes returns the exact encoded value byte length of ci in
// ColdIndex's 'q' shallow FIFO prefix.
func shallowItemBytes(ci *coldqueue.ColdItem) int64 {
	return int64(coldIdxQueueValFixedLen + len(ci.ItemID) + len(ci.ConstraintKeys) + len(ci.Payload))
}

func shallowBatchBytes(items ...[]coldqueue.ColdItem) int64 {
	var total int64
	for _, sl := range items {
		for i := range sl {
			total += shallowItemBytes(&sl[i])
		}
	}
	return total
}

// effectivePointerKHotLocked returns the target HeadWindow capacity for ps.
// Parked pointers spill aggressively to K_hot = 0 so constrained partitions
// immediately release hot off-heap Arena chunks for runnable work.
// Caller locks st.mu.
func effectivePointerKHotLocked(ps *pointerState, baseKHot int) int {
	if ps != nil && ps.parked {
		return 0
	}
	return baseKHot
}

// odirectFIFOEmptyLocked reports whether ODirectFIFOWheelStore has zero
// unconsumed FIFO items in both lanes for ptrHash. Caller locks coldGateMu.
func (t *Table) odirectFIFOEmptyLocked(ptrHash coldqueue.PointerHash) bool {
	if t.cold == nil {
		return true
	}
	return t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LanePriority) == coldqueue.EmptyWatermarkMS &&
		t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LaneNormal) == coldqueue.EmptyWatermarkMS
}

type shallowWriteResult struct {
	addedBytes    int64
	shadowedCount int64
	shadowedBytes int64
	minMutLSN     uint64
}

// writeShallowSpillUnderColdGateLocked atomically writes 'i'/'g' index records
// and 'q' shallow FIFO records (in LaneNormal) at currentSpillEpoch.
// when checkShadow is true (the pointer already contains shallow 'q' items), any
// existing visible 'q' slot at the exact same (PointerHash, LaneNormal, AtMS,
// ItemIDHash) is counted in shadowedCount/shadowedBytes because the newer MVCC
// version shadows the older version in ScanShallowFIFO; subtracting those counts
// preserves exact single-accounting-point conservation on same-AtMS re-spills.
// caller locks coldGateMu (and must not own cmu, st.mu, or trackerMu).
func (t *Table) writeShallowSpillUnderColdGateLocked(ptrHash coldqueue.PointerHash, items []coldqueue.ColdItem, checkShadow bool) (shallowWriteResult, error) {
	var res shallowWriteResult
	if len(items) == 0 {
		return res, nil
	}

	if checkShadow {
		// Check for any existing visible 'q' slot at the exact same
		// (AtMS, ItemIDHash) so MVCC shadowing never double-counts ps.coldCount
		// or ps.shallowFIFOBytes. Exclude pre-CancelPointer records whose counts
		// were already zeroed by applyCancelPointerLocked.
		ptrCancelLSN, ptrCanceled := t.tombstones.IsPointerCanceled(ptrHash)
		maxValid, aborted := t.coldIdxReadState()
		existing, scanErr := t.coldIdx.ScanShallowFIFO(ShallowFIFOScanOptions{
			PointerHash: ptrHash,
			Lane:        coldqueue.LaneNormal,
			Limit:       math.MaxInt,
		}, maxValid, aborted)
		if scanErr != nil {
			if isRetryableColdIdxErr(scanErr) {
				t.recordColdIdxRetryErr(scanErr)
			} else {
				t.recordColdIdxFatalErr(scanErr)
			}
			return res, scanErr
		}
		if len(existing) > 0 {
			type slotAtItem struct {
				atMS int64
				id   queue.ItemKey
			}
			bySlot := make(map[slotAtItem]int64, len(existing))
			for i := range existing {
				ei := &existing[i].Item
				if ptrCanceled && coldItemMutLSN(ei) <= ptrCancelLSN {
					continue
				}
				bySlot[slotAtItem{atMS: ei.AtMS, id: ei.ItemIDHash}] = shallowItemBytes(ei)
			}
			for i := range items {
				ci := &items[i]
				if oldBytes, exists := bySlot[slotAtItem{atMS: ci.AtMS, id: ci.ItemIDHash}]; exists {
					res.shadowedCount++
					res.shadowedBytes += oldBytes
				}
			}
		}
	}

	idxEntries := make([]ColdIndexEntry, len(items))
	shallowItems := make([]ShallowFIFOItem, len(items))
	for i := range items {
		ci := items[i]
		ci.PointerHash = ptrHash
		mutLSN := coldItemMutLSN(&ci)
		if res.minMutLSN == 0 || mutLSN < res.minMutLSN {
			res.minMutLSN = mutLSN
		}
		res.addedBytes += shallowItemBytes(&ci)
		idxEntries[i] = ColdIndexEntry{
			ItemIDHash:  ci.ItemIDHash,
			GroupID:     ci.GroupID,
			PointerHash: ptrHash,
			AtMS:        ci.AtMS,
			EnqueueLSN:  ci.EnqueueLSN,
			MutLSN:      mutLSN,
			ColdLoc:     coldqueue.ColdLocHint{Valid: false},
			IsWheel:     false,
			IsShallow:   true,
			ItemID:      ci.ItemID,
		}
		shallowItems[i] = ShallowFIFOItem{
			Lane: coldqueue.LaneNormal,
			Item: ci,
		}
	}
	t.coldItemBloomAddEntries(idxEntries)
	err := t.coldIdx.WriteSpillBatch(t.currentSpillEpoch.Load(), ColdSpillBatch{
		Items:        idxEntries,
		ShallowItems: shallowItems,
	})
	if err != nil {
		if isRetryableColdIdxErr(err) {
			t.recordColdIdxRetryErr(err)
		} else {
			t.recordColdIdxFatalErr(err)
		}
		return shallowWriteResult{}, err
	}
	t.coldSpillSeq.Add(1)
	return res, nil
}

// minShallowTombSafeLSN returns the minimum tombstone LSN still potentially
// needed by any live Pebble 'q' shallow cold FIFO pointer across both resident
// stripes and evicted pointers, or 0 when zero shallow cold FIFO pointers exist
// and the conservative evicted floor has been cleared.
func (t *Table) minShallowTombSafeLSN() uint64 {
	var minLSN uint64
	fold := func(v uint64) {
		if v > 0 && (minLSN == 0 || v < minLSN) {
			minLSN = v
		}
	}
	readEvicted := func() uint64 {
		v := t.evictedShallowTombSafeLSNAtomic.Load()
		if v == 0 && t.evictedShallowPtrCount.Load() > 0 {
			v = 1
		}
		return v
	}
	// Sample the evicted floor BEFORE scanning DRAM stripes (guards against
	// hydration moving the sole shallow pointer into DRAM followed by a reset)
	// and again AFTER scanning DRAM stripes (guards against eviction moving
	// the sole shallow pointer out of DRAM).
	fold(readEvicted())
	if t.shallowColdPtrCount.Load() > 0 {
		for i := range t.stripes {
			st := &t.stripes[i]
			st.mu.Lock()
			for _, ps := range st.ptrs {
				if ps.coldStorageTier == ColdStorageTierPebble && ps.coldFIFOCount() > 0 {
					lsn := ps.shallowTombSafeLSN
					if lsn == 0 {
						lsn = 1
					}
					fold(lsn)
				}
			}
			st.mu.Unlock()
		}
	}
	fold(readEvicted())
	return minLSN
}

type shallowPromoteResult struct {
	promotedCount   int64
	deadSkipped     int64
	minAtMS         int64
	maxAtMS         int64
	appendedODirect bool
}

// promoteShallowAndAppendODirectUnderColdGateLocked atomically promotes all
// live shallow cold FIFO items in 'q' for ptr together with newItems into
// ODirectFIFOWheelStore (LaneNormal, strictly sorted by (AtMS ASC, ItemIDHash ASC)),
// updating 'i'/'g' ColdLocHints and retiring all promoted/dead 'q' keys in one
// atomic WriteSpillBatch at a fresh retireEpoch.
//
// Crash safety:
//   - Crash before 0x13 checkpoint: ODirect rolls back AppendFIFO and ColdIndex
//     aborts retireEpoch, leaving all committed 'q' records live.
//   - Crash after 0x13 checkpoint: ODirect flushed AppendFIFO and ColdIndex
//     flushed retireEpoch with ODirect ColdLocHints and 'q' delete markers.
//
// caller locks coldGateMu (and must not own cmu, st.mu, or trackerMu).
func (t *Table) promoteShallowAndAppendODirectUnderColdGateLocked(
	ptr queue.PointerKey,
	parked bool,
	newItems []coldqueue.ColdItem,
) (shallowPromoteResult, error) {
	res := shallowPromoteResult{
		minAtMS: coldqueue.EmptyWatermarkMS,
		maxAtMS: emptyColdTailMaxMS,
	}
	ptrHash := ptr.PointerHash()
	maxValid, aborted := t.coldIdxReadState()
	scanned, scanErr := t.coldIdx.ScanShallowFIFO(ShallowFIFOScanOptions{
		PointerHash: ptrHash,
		Lane:        coldqueue.LaneNormal,
		Limit:       math.MaxInt,
	}, maxValid, aborted)
	if scanErr != nil {
		if isRetryableColdIdxErr(scanErr) {
			t.recordColdIdxRetryErr(scanErr)
		} else {
			t.recordColdIdxFatalErr(scanErr)
		}
		return res, scanErr
	}

	var livePromoted []coldqueue.ColdItem
	var retireShallowKeys []ShallowFIFOKey
	var deadRetireCandidates []ColdIndexDeleteKey
	ptrCancelLSN, ptrCanceled := t.tombstones.IsPointerCanceled(ptrHash)
	if len(scanned) > 0 {
		retireShallowKeys = make([]ShallowFIFOKey, 0, len(scanned))
		t.trackerMu.Lock()
		for i := range scanned {
			qi := &scanned[i]
			ci := qi.Item
			effMut := coldItemMutLSN(&ci)
			retireShallowKeys = append(retireShallowKeys, ShallowFIFOKey{
				PointerHash: ptrHash,
				Lane:        qi.Lane,
				AtMS:        ci.AtMS,
				ItemIDHash:  ci.ItemIDHash,
				MaxMutLSN:   effMut,
			})
			_, inTransit := t.inTransitCold[ci.ItemIDHash]
			dead := inTransit ||
				t.tracker.HasItem(ci.ItemIDHash) ||
				t.tombstones.IsColdItemDead(ptr.Scope.L4, ptrHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, effMut)
			if dead {
				// Pre-CancelPointer copies were already zeroed from ps.coldCount
				// by applyCancelPointerLocked; retire their 'q' keys without
				// double-decrementing live post-cancel counts.
				if !ptrCanceled || effMut > ptrCancelLSN {
					res.deadSkipped++
				}
				deadRetireCandidates = append(deadRetireCandidates, ColdIndexDeleteKey{
					ItemIDHash: ci.ItemIDHash,
					GroupID:    ci.GroupID,
					MaxMutLSN:  effMut,
				})
				continue
			}
			livePromoted = append(livePromoted, ci)
		}
		t.trackerMu.Unlock()
	}

	merged := make([]coldqueue.ColdItem, 0, len(livePromoted)+len(newItems))
	merged = append(merged, livePromoted...)
	merged = append(merged, newItems...)
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].AtMS != merged[j].AtMS {
			return merged[i].AtMS < merged[j].AtMS
		}
		return merged[i].ItemIDHash.Less(merged[j].ItemIDHash)
	})
	res.promotedCount = int64(len(livePromoted))

	// Exclude any item that appears in merged (either promoted from 'q' at a
	// newer MutLSN or newly spilled) from RetireItemKeys so WriteSpillBatch
	// never writes both a live 'i'/'g' record and a delete marker for the same
	// ItemIDHash at retireEpoch.
	var retireItemKeys []ColdIndexDeleteKey
	if len(deadRetireCandidates) > 0 {
		liveSet := make(map[queue.ItemKey]struct{}, len(merged))
		for i := range merged {
			liveSet[merged[i].ItemIDHash] = struct{}{}
		}
		for i := range deadRetireCandidates {
			if _, isLive := liveSet[deadRetireCandidates[i].ItemIDHash]; !isLive {
				retireItemKeys = append(retireItemKeys, deadRetireCandidates[i])
			}
		}
	}

	var hints []coldqueue.ColdLocHint
	if len(merged) > 0 {
		var appErr error
		hints, appErr = t.cold.AppendFIFO(t.vshard, ptrHash, coldqueue.LaneNormal, parked, merged)
		if appErr != nil {
			t.recordColdFatalErr(appErr)
			return res, appErr
		}
		res.appendedODirect = true
		res.minAtMS = merged[0].AtMS
		res.maxAtMS = merged[len(merged)-1].AtMS
	}

	idxEntries := make([]ColdIndexEntry, len(merged))
	for i := range merged {
		ci := &merged[i]
		var hint coldqueue.ColdLocHint
		if i < len(hints) {
			hint = hints[i]
		}
		idxEntries[i] = ColdIndexEntry{
			ItemIDHash:  ci.ItemIDHash,
			GroupID:     ci.GroupID,
			PointerHash: ptrHash,
			AtMS:        ci.AtMS,
			EnqueueLSN:  ci.EnqueueLSN,
			MutLSN:      coldItemMutLSN(ci),
			ColdLoc:     hint,
			IsWheel:     false,
			ItemID:      ci.ItemID,
		}
	}

	dedupItemRetires := dedupColdIndexDeleteKeys(retireItemKeys)
	if len(idxEntries) == 0 && len(dedupItemRetires) == 0 && len(retireShallowKeys) == 0 {
		return res, nil
	}

	retireEpoch := t.allocStagedEpochLocked()
	t.coldItemBloomAddEntries(idxEntries)
	batchErr := t.coldIdx.WriteSpillBatch(retireEpoch, ColdSpillBatch{
		Items:             idxEntries,
		RetireItemKeys:    dedupItemRetires,
		RetireShallowKeys: retireShallowKeys,
	})
	if batchErr != nil {
		t.abortStagedEpochLocked(retireEpoch)
		if res.appendedODirect {
			// ODirect already accepted merged items, so failing to record their
			// updated ColdIndex entries is a write-divergence error.
			t.recordColdIdxFatalErr(batchErr)
		} else if isRetryableColdIdxErr(batchErr) {
			t.recordColdIdxRetryErr(batchErr)
		} else {
			t.recordColdIdxFatalErr(batchErr)
		}
		return res, batchErr
	}

	t.publishStagedEpochLocked(retireEpoch)
	t.recordPendingIdxDeleteBatchLocked(retireEpoch, dedupItemRetires, retireShallowKeys)
	nextEp := t.allocStagedEpochLocked()
	t.setCurrentSpillEpoch(nextEp)
	t.coldSpillSeq.Add(1)
	return res, nil
}

type shallowPopResult struct {
	popped            []coldqueue.ColdItem
	consumedCount     int64
	skippedCount      int64
	consumedBytes     int64
	poppedBytes       int64
	newFloorMS        int64
	shallowEmpty      bool
	hitByteBudget     bool
	retireEpoch       uint64
	retireItemKeys    []ColdIndexDeleteKey
	retireShallowKeys []ShallowFIFOKey
}

// popShallowFIFOForRefillUnderColdGateLocked scans the head of ptr's 'q'
// shallow cold FIFO and stages MVCC retirements for consumed (live popped +
// dead skipped) 'q' and 'i'/'g' records in one atomic WriteSpillBatch at an
// unpublished retireEpoch. The caller MUST register live popped items in
// inTransitCold BEFORE calling commitShallowPopRetirementUnderColdGateLocked so
// concurrent readers and apply preflights never observe a visibility gap
// between ColdIndex and inTransitCold.
// caller locks coldGateMu (and must not own cmu, st.mu, or trackerMu).
func (t *Table) popShallowFIFOForRefillUnderColdGateLocked(
	ptr queue.PointerKey,
	rem int,
	maxBytes int64,
) (shallowPopResult, error) {
	res := shallowPopResult{
		newFloorMS:   coldqueue.EmptyWatermarkMS,
		shallowEmpty: true,
	}
	if rem <= 0 {
		rem = 1
	}
	scanLimit := rem + 1
	if scanLimit < 64 {
		scanLimit = 64
	}
	if scanLimit > 512 {
		scanLimit = 512
	}

	ptrHash := ptr.PointerHash()
	maxValid, aborted := t.coldIdxReadState()
	scanned, scanErr := t.coldIdx.ScanShallowFIFO(ShallowFIFOScanOptions{
		PointerHash: ptrHash,
		Lane:        coldqueue.LaneNormal,
		Limit:       scanLimit,
	}, maxValid, aborted)
	if scanErr != nil {
		if isRetryableColdIdxErr(scanErr) {
			t.recordColdIdxRetryErr(scanErr)
		} else {
			t.recordColdIdxFatalErr(scanErr)
		}
		return res, scanErr
	}
	if len(scanned) == 0 {
		return res, nil
	}

	retireShallowKeys := make([]ShallowFIFOKey, 0, len(scanned))
	retireItemKeys := make([]ColdIndexDeleteKey, 0, len(scanned))
	consumedIdx := 0
	ptrCancelLSN, ptrCanceled := t.tombstones.IsPointerCanceled(ptrHash)

	t.trackerMu.Lock()
	for i := range scanned {
		if len(res.popped) >= rem {
			break
		}
		qi := &scanned[i]
		ci := qi.Item
		itemRecBytes := int64(coldqueue.ItemRecordOverhead + len(ci.ItemID) + len(ci.ConstraintKeys) + len(ci.Payload))
		if len(res.popped) > 0 && maxBytes > 0 && res.poppedBytes+itemRecBytes > maxBytes {
			res.hitByteBudget = true
			break
		}
		consumedIdx = i + 1
		effMut := coldItemMutLSN(&ci)
		preCancel := ptrCanceled && effMut <= ptrCancelLSN
		if !preCancel {
			res.consumedCount++
			res.consumedBytes += shallowItemBytes(&ci)
		}
		retireShallowKeys = append(retireShallowKeys, ShallowFIFOKey{
			PointerHash: ptrHash,
			Lane:        qi.Lane,
			AtMS:        ci.AtMS,
			ItemIDHash:  ci.ItemIDHash,
			MaxMutLSN:   effMut,
		})
		retireItemKeys = append(retireItemKeys, ColdIndexDeleteKey{
			ItemIDHash: ci.ItemIDHash,
			GroupID:    ci.GroupID,
			MaxMutLSN:  effMut,
		})
		_, alreadyInTransit := t.inTransitCold[ci.ItemIDHash]
		dead := preCancel ||
			alreadyInTransit ||
			t.tracker.HasItem(ci.ItemIDHash) ||
			t.tombstones.IsColdItemDead(ptr.Scope.L4, ptrHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, effMut)
		if dead {
			res.skippedCount++
			continue
		}
		res.popped = append(res.popped, ci)
		res.poppedBytes += itemRecBytes
	}
	t.trackerMu.Unlock()

	if consumedIdx == 0 {
		res.shallowEmpty = false
		res.newFloorMS = scanned[0].Item.AtMS
		return res, nil
	}

	dedupItemRetires := dedupColdIndexDeleteKeys(retireItemKeys)
	retireEpoch := t.allocStagedEpochLocked()
	batchErr := t.coldIdx.WriteSpillBatch(retireEpoch, ColdSpillBatch{
		RetireItemKeys:    dedupItemRetires,
		RetireShallowKeys: retireShallowKeys,
	})
	if batchErr != nil {
		t.abortStagedEpochLocked(retireEpoch)
		if isRetryableColdIdxErr(batchErr) {
			t.recordColdIdxRetryErr(batchErr)
		} else {
			t.recordColdIdxFatalErr(batchErr)
		}
		return shallowPopResult{newFloorMS: coldqueue.EmptyWatermarkMS}, batchErr
	}
	res.retireEpoch = retireEpoch
	res.retireItemKeys = dedupItemRetires
	res.retireShallowKeys = retireShallowKeys

	if consumedIdx < len(scanned) {
		res.shallowEmpty = false
		res.newFloorMS = scanned[consumedIdx].Item.AtMS
	} else if len(scanned) < scanLimit {
		res.shallowEmpty = true
		res.newFloorMS = coldqueue.EmptyWatermarkMS
	} else {
		// Entire scan window was consumed; peek one more key at the staged
		// retireEpoch (still unpublished to concurrent readers) to determine
		// whether 'q' is empty and capture the exact next AtMS.
		_, nextAborted := t.coldIdxReadState()
		nextPeek, pErr := t.coldIdx.ScanShallowFIFO(ShallowFIFOScanOptions{
			PointerHash: ptrHash,
			Lane:        coldqueue.LaneNormal,
			Limit:       1,
		}, retireEpoch, nextAborted)
		if pErr == nil && len(nextPeek) > 0 {
			res.shallowEmpty = false
			res.newFloorMS = nextPeek[0].Item.AtMS
		} else if pErr == nil {
			res.shallowEmpty = true
			res.newFloorMS = coldqueue.EmptyWatermarkMS
		} else {
			// Conservative on transient peek error: keep floor at last consumed AtMS.
			res.shallowEmpty = false
			res.newFloorMS = scanned[len(scanned)-1].Item.AtMS
		}
	}
	return res, nil
}

// commitShallowPopRetirementUnderColdGateLocked publishes the staged retirement
// epoch produced by popShallowFIFOForRefillUnderColdGateLocked and queues
// physical ColdIndex deletions after live popped items are safely registered in
// inTransitCold. Caller locks coldGateMu.
func (t *Table) commitShallowPopRetirementUnderColdGateLocked(res *shallowPopResult) {
	if res == nil || res.retireEpoch == 0 {
		return
	}
	t.publishStagedEpochLocked(res.retireEpoch)
	t.recordPendingIdxDeleteBatchLocked(res.retireEpoch, res.retireItemKeys, res.retireShallowKeys)
	nextEp := t.allocStagedEpochLocked()
	t.setCurrentSpillEpoch(nextEp)
}

// readShallowFIFOItemUnderColdGateLocked looks up one live shallow cold FIFO
// item in 'q' at its exact (PointerHash, LaneNormal, AtMS) slot.
// caller locks coldGateMu (and must not own cmu, st.mu, or trackerMu).
func (t *Table) readShallowFIFOItemUnderColdGateLocked(
	ptrHash coldqueue.PointerHash,
	itemIDHash queue.ItemKey,
	enqueueLSN uint64,
	mutLSN uint64,
	atMS int64,
) (coldqueue.ColdItem, bool, error) {
	if t.coldIdx == nil {
		return coldqueue.ColdItem{}, false, nil
	}
	maxValid, aborted := t.coldIdxReadState()
	items, err := t.coldIdx.ScanShallowFIFO(ShallowFIFOScanOptions{
		PointerHash: ptrHash,
		Lane:        coldqueue.LaneNormal,
		HasFromMS:   true,
		FromMS:      atMS,
		HasUntilMS:  true,
		UntilMS:     atMS,
		Limit:       math.MaxInt,
	}, maxValid, aborted)
	if err != nil {
		return coldqueue.ColdItem{}, false, err
	}
	for i := range items {
		ci := &items[i].Item
		if ci.ItemIDHash == itemIDHash && ci.EnqueueLSN == enqueueLSN && coldItemMutLSN(ci) == mutLSN {
			return *ci, true, nil
		}
	}
	return coldqueue.ColdItem{}, false, nil
}

// peekShallowFIFOUnderColdGateLocked returns all live shallow cold FIFO items
// for ptrHash in [fromMS, untilMS] (0 = unbounded) in ascending (AtMS, ItemIDHash) order.
// Caller locks coldGateMu.
func (t *Table) peekShallowFIFOUnderColdGateLocked(ptrHash coldqueue.PointerHash, fromMS, untilMS int64) ([]coldqueue.ColdItem, error) {
	if t.coldIdx == nil {
		return nil, nil
	}
	maxValid, aborted := t.coldIdxReadState()
	qItems, err := t.coldIdx.ScanShallowFIFO(ShallowFIFOScanOptions{
		PointerHash: ptrHash,
		Lane:        coldqueue.LaneNormal,
		HasFromMS:   fromMS != 0,
		FromMS:      fromMS,
		HasUntilMS:  untilMS != 0,
		UntilMS:     untilMS,
		Limit:       math.MaxInt,
	}, maxValid, aborted)
	if err != nil {
		return nil, err
	}
	if len(qItems) == 0 {
		return nil, nil
	}
	out := make([]coldqueue.ColdItem, len(qItems))
	for i := range qItems {
		out[i] = qItems[i].Item
	}
	return out, nil
}

// estimateShallowFIFOPositionUnderColdGateLocked computes the exact 0-based
// position of (itemIDHash, enqueueLSN, targetAtMS) within ptr's 'q' shallow FIFO.
// Caller locks coldGateMu.
func (t *Table) estimateShallowFIFOPositionUnderColdGateLocked(
	ptrHash coldqueue.PointerHash,
	itemIDHash queue.ItemKey,
	enqueueLSN uint64,
	targetAtMS int64,
	isCanceled func(coldqueue.ColdItem) bool,
) (ahead int64, found bool, err error) {
	if t.coldIdx == nil {
		return 0, false, nil
	}
	maxValid, aborted := t.coldIdxReadState()
	qItems, err := t.coldIdx.ScanShallowFIFO(ShallowFIFOScanOptions{
		PointerHash: ptrHash,
		Lane:        coldqueue.LaneNormal,
		HasUntilMS:  true,
		UntilMS:     targetAtMS,
		Limit:       math.MaxInt,
	}, maxValid, aborted)
	if err != nil {
		return 0, false, err
	}
	for i := range qItems {
		ci := qItems[i].Item
		if isCanceled != nil && isCanceled(ci) {
			continue
		}
		if ci.AtMS == targetAtMS && ci.ItemIDHash == itemIDHash && ci.EnqueueLSN == enqueueLSN {
			return ahead, true, nil
		}
		if ci.AtMS > targetAtMS || (ci.AtMS == targetAtMS && !ci.ItemIDHash.Less(itemIDHash)) {
			break
		}
		ahead++
	}
	return 0, false, nil
}

// dropShallowFIFOPointerUnderColdGateLocked retires all shallow cold FIFO items
// in 'q' (and their 'i'/'g' index records) for ptrHash with EnqueueLSN <= maxLSN,
// preserving any post-cancel enqueues with EnqueueLSN > maxLSN. Returns the
// published retireEpoch (0 if nothing was retired).
// Caller locks coldGateMu.
func (t *Table) dropShallowFIFOPointerUnderColdGateLocked(ptrHash coldqueue.PointerHash, maxLSN uint64) (uint64, error) {
	if t.coldIdx == nil || (!t.shallowColdEnabled && !t.hasEverUsedShallowCold.Load()) {
		return 0, nil
	}
	maxValid, aborted := t.coldIdxReadState()
	qItems, err := t.coldIdx.ScanShallowFIFO(ShallowFIFOScanOptions{
		PointerHash: ptrHash,
		Lane:        coldqueue.LaneNormal,
		Limit:       math.MaxInt,
	}, maxValid, aborted)
	if err != nil {
		return 0, err
	}
	if len(qItems) == 0 {
		return 0, nil
	}
	var retireShallow []ShallowFIFOKey
	var retireItems []ColdIndexDeleteKey
	for i := range qItems {
		qi := &qItems[i]
		ci := &qi.Item
		if maxLSN > 0 && coldItemMutLSN(ci) > maxLSN {
			continue
		}
		effMut := coldItemMutLSN(ci)
		retireShallow = append(retireShallow, ShallowFIFOKey{
			PointerHash: ptrHash,
			Lane:        qi.Lane,
			AtMS:        ci.AtMS,
			ItemIDHash:  ci.ItemIDHash,
			MaxMutLSN:   effMut,
		})
		retireItems = append(retireItems, ColdIndexDeleteKey{
			ItemIDHash: ci.ItemIDHash,
			GroupID:    ci.GroupID,
			MaxMutLSN:  effMut,
		})
	}
	if len(retireShallow) == 0 {
		return 0, nil
	}
	dedupItems := dedupColdIndexDeleteKeys(retireItems)
	retireEpoch := t.allocStagedEpochLocked()
	if wErr := t.coldIdx.WriteSpillBatch(retireEpoch, ColdSpillBatch{
		RetireItemKeys:    dedupItems,
		RetireShallowKeys: retireShallow,
	}); wErr != nil {
		t.abortStagedEpochLocked(retireEpoch)
		return 0, wErr
	}
	t.publishStagedEpochLocked(retireEpoch)
	t.recordPendingIdxDeleteBatchLocked(retireEpoch, dedupItems, retireShallow)
	nextEp := t.allocStagedEpochLocked()
	t.setCurrentSpillEpoch(nextEp)
	return retireEpoch, nil
}

// dropShallowFIFOGroupTSUnderColdGateLocked retires shallow cold FIFO items in
// 'q' matching [startMS, endMS] (by ULID GroupID timestamp) with EnqueueLSN <= maxLSN.
// Caller locks coldGateMu.
func (t *Table) dropShallowFIFOGroupTSUnderColdGateLocked(
	ptrHash coldqueue.PointerHash,
	startMS, endMS int64,
	maxLSN uint64,
) (droppedCount int64, droppedBytes int64, newFloorMS int64, shallowEmpty bool, err error) {
	newFloorMS = coldqueue.EmptyWatermarkMS
	shallowEmpty = true
	if t.coldIdx == nil || (!t.shallowColdEnabled && !t.hasEverUsedShallowCold.Load()) {
		return 0, 0, newFloorMS, shallowEmpty, nil
	}
	maxValid, aborted := t.coldIdxReadState()
	qItems, err := t.coldIdx.ScanShallowFIFO(ShallowFIFOScanOptions{
		PointerHash: ptrHash,
		Lane:        coldqueue.LaneNormal,
		Limit:       math.MaxInt,
	}, maxValid, aborted)
	if err != nil {
		return 0, 0, newFloorMS, false, err
	}
	if len(qItems) == 0 {
		return 0, 0, newFloorMS, true, nil
	}
	ptrCancelLSN, ptrCanceled := t.tombstones.IsPointerCanceled(ptrHash)
	var retireShallow []ShallowFIFOKey
	var retireItems []ColdIndexDeleteKey
	for i := range qItems {
		qi := &qItems[i]
		ci := &qi.Item
		ts := coldqueue.GroupTimestampMS(ci.GroupID)
		effMut := coldItemMutLSN(ci)
		preCancel := ptrCanceled && ptrCancelLSN <= maxLSN && effMut <= ptrCancelLSN
		if preCancel || (effMut <= maxLSN && ts >= startMS && ts <= endMS) {
			if !preCancel {
				droppedCount++
				droppedBytes += shallowItemBytes(ci)
			}
			retireShallow = append(retireShallow, ShallowFIFOKey{
				PointerHash: ptrHash,
				Lane:        qi.Lane,
				AtMS:        ci.AtMS,
				ItemIDHash:  ci.ItemIDHash,
				MaxMutLSN:   effMut,
			})
			retireItems = append(retireItems, ColdIndexDeleteKey{
				ItemIDHash: ci.ItemIDHash,
				GroupID:    ci.GroupID,
				MaxMutLSN:  effMut,
			})
		} else {
			if shallowEmpty || ci.AtMS < newFloorMS {
				newFloorMS = ci.AtMS
			}
			shallowEmpty = false
		}
	}
	if len(retireShallow) == 0 {
		return 0, 0, newFloorMS, shallowEmpty, nil
	}
	dedupItems := dedupColdIndexDeleteKeys(retireItems)
	retireEpoch := t.allocStagedEpochLocked()
	if wErr := t.coldIdx.WriteSpillBatch(retireEpoch, ColdSpillBatch{
		RetireItemKeys:    dedupItems,
		RetireShallowKeys: retireShallow,
	}); wErr != nil {
		t.abortStagedEpochLocked(retireEpoch)
		return 0, 0, coldqueue.EmptyWatermarkMS, false, wErr
	}
	t.publishStagedEpochLocked(retireEpoch)
	t.recordPendingIdxDeleteBatchLocked(retireEpoch, dedupItems, retireShallow)
	nextEp := t.allocStagedEpochLocked()
	t.setCurrentSpillEpoch(nextEp)
	return droppedCount, droppedBytes, newFloorMS, shallowEmpty, nil
}

// trimDeadShallowFIFOUnderColdGateLocked scans ptr's 'q' shallow cold FIFO and
// retires all items dead up to safeLSN, updating watermarks and reclaiming
// shallowFIFOBytes so canceled entries do not trigger premature promotion.
// Caller locks coldGateMu.
func (t *Table) trimDeadShallowFIFOUnderColdGateLocked(
	ptr queue.PointerKey,
	ptrHash coldqueue.PointerHash,
	safeLSN uint64,
) (trimmedCount int64, trimmedBytes int64, newFloorMS int64, shallowEmpty bool, err error) {
	newFloorMS = coldqueue.EmptyWatermarkMS
	shallowEmpty = true
	if t.coldIdx == nil {
		return 0, 0, newFloorMS, shallowEmpty, nil
	}
	maxValid, aborted := t.coldIdxReadState()
	qItems, err := t.coldIdx.ScanShallowFIFO(ShallowFIFOScanOptions{
		PointerHash: ptrHash,
		Lane:        coldqueue.LaneNormal,
		Limit:       math.MaxInt,
	}, maxValid, aborted)
	if err != nil {
		return 0, 0, newFloorMS, false, err
	}
	if len(qItems) == 0 {
		return 0, 0, newFloorMS, true, nil
	}
	isDead := t.makePointerCopyCheckUpTo(ptr, safeLSN)
	ptrCancelLSN, ptrCanceled := t.tombstones.IsPointerCanceled(ptrHash)
	var retireShallow []ShallowFIFOKey
	var retireItems []ColdIndexDeleteKey
	for i := range qItems {
		qi := &qItems[i]
		ci := qi.Item
		effMut := coldItemMutLSN(&ci)
		preCancel := ptrCanceled && ptrCancelLSN <= safeLSN && effMut <= ptrCancelLSN
		if preCancel || isDead(&ci) {
			if !preCancel {
				trimmedCount++
				trimmedBytes += shallowItemBytes(&ci)
			}
			retireShallow = append(retireShallow, ShallowFIFOKey{
				PointerHash: ptrHash,
				Lane:        qi.Lane,
				AtMS:        ci.AtMS,
				ItemIDHash:  ci.ItemIDHash,
				MaxMutLSN:   effMut,
			})
			retireItems = append(retireItems, ColdIndexDeleteKey{
				ItemIDHash: ci.ItemIDHash,
				GroupID:    ci.GroupID,
				MaxMutLSN:  effMut,
			})
		} else {
			if shallowEmpty || ci.AtMS < newFloorMS {
				newFloorMS = ci.AtMS
			}
			shallowEmpty = false
		}
	}
	if len(retireShallow) == 0 {
		return 0, 0, newFloorMS, shallowEmpty, nil
	}
	dedupItems := dedupColdIndexDeleteKeys(retireItems)
	retireEpoch := t.allocStagedEpochLocked()
	if wErr := t.coldIdx.WriteSpillBatch(retireEpoch, ColdSpillBatch{
		RetireItemKeys:    dedupItems,
		RetireShallowKeys: retireShallow,
	}); wErr != nil {
		t.abortStagedEpochLocked(retireEpoch)
		return 0, 0, coldqueue.EmptyWatermarkMS, false, wErr
	}
	t.publishStagedEpochLocked(retireEpoch)
	t.recordPendingIdxDeleteBatchLocked(retireEpoch, dedupItems, retireShallow)
	nextEp := t.allocStagedEpochLocked()
	t.setCurrentSpillEpoch(nextEp)
	return trimmedCount, trimmedBytes, newFloorMS, shallowEmpty, nil
}
