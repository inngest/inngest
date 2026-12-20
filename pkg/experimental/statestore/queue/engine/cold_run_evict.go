package engine

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
	"sort"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

const (
	// MaxColdCancelBatch caps the number of evicted runs transformed per
	// bounded disk-to-disk wide-cancel chunk.
	MaxColdCancelBatch = 256
	// MaxColdCancelPhysicalKeys bounds physical MVCC keys scanned per
	// disk-to-disk wide-cancel chunk so aborted MVCC version stacks never
	// stall lifecycle transitions.
	MaxColdCancelPhysicalKeys = 2048
	// MaxColdFinalizeScanPhysicalKeys bounds total physical MVCC keys examined
	// across all pages of a single materializeColdPendingFinalizes call.
	MaxColdFinalizeScanPhysicalKeys = 10 * MaxColdCancelPhysicalKeys

	maxPendingRunIdxDeleteBatches = 256
	maxPendingRunIdxDeleteBytes   = 4 << 20 // 4 MiB global cap across queued delete batches
	maxRunOwnerSeqlockRetries     = 8
)

func coldRunDeleteKeysApproxBytes(k *ColdRunDeleteKeys) int64 {
	return int64(len(k.Runs))*16 +
		int64(len(k.SingletonLocks))*48 +
		int64(len(k.Items))*32 +
		int64(len(k.Ptrs))*32 +
		int64(len(k.ScopeTS))*40 +
		int64(len(k.PendingFinalizes))*40
}

var errColdRunWideCancelActive = errors.New("statestore/queue: wide cold cancel in progress")

func (t *Table) coldRunWriteViewLocked() ColdMVCCView {
	maxValid, aborted := t.coldIdxReadState()
	return ColdMVCCView{
		MaxValidEpoch: maxValid,
		Aborted:       aborted,
	}
}

func appendColdRunDeleteKeysForRun(dst *ColdRunDeleteKeys, r *ColdRunMeta) {
	dst.Runs = append(dst.Runs, r.GroupID)
	if r.HasSingleton {
		dst.SingletonLocks = append(dst.SingletonLocks, ColdSingletonLockDeleteKey{
			ScopeL4: r.Scope.L4,
			KeyHash: r.SingletonKey,
			GroupID: r.GroupID,
		})
	}
	var seenPtr map[coldqueue.PointerHash]struct{}
	if len(r.Items) > 1 {
		seenPtr = make(map[coldqueue.PointerHash]struct{}, len(r.Items))
	}
	for i := range r.Items {
		it := r.Items[i]
		dst.Items = append(dst.Items, ColdRunItemDeleteKey{
			ItemIDHash: it.ItemIDHash,
			GroupID:    r.GroupID,
		})
		if seenPtr != nil {
			if _, dup := seenPtr[it.PointerHash]; dup {
				continue
			}
			seenPtr[it.PointerHash] = struct{}{}
		}
		dst.Ptrs = append(dst.Ptrs, ColdRunPtrKey{
			PointerHash: it.PointerHash,
			GroupID:     r.GroupID,
		})
	}
	if !r.Finalizing && r.NormalJobs > 0 {
		dst.ScopeTS = append(dst.ScopeTS, ColdRunScopeTSKey{
			ScopeL4: r.Scope.L4,
			GroupTS: coldqueue.GroupTimestampMS(r.GroupID),
			GroupID: r.GroupID,
		})
	}
}

func isColdRunDeleteKeysEmpty(k *ColdRunDeleteKeys) bool {
	return len(k.Runs) == 0 &&
		len(k.SingletonLocks) == 0 &&
		len(k.Items) == 0 &&
		len(k.Ptrs) == 0 &&
		len(k.ScopeTS) == 0 &&
		len(k.PendingFinalizes) == 0
}

// recordPendingRunIdxDeletesLocked queues owner-scoped ColdRunDeleteKeys capped
// strictly at retireEpoch for physical reclamation once checkpoint cut >=
// retireEpoch is durable. Both batch count and retained bytes are globally
// bounded; overflow is reclaimed lazily by background ScrubStepWithPtrMeta.
// Caller locks coldGateMu.
func (t *Table) recordPendingRunIdxDeletesLocked(retireEpoch uint64, keys ColdRunDeleteKeys) {
	if t.coldIdx == nil || retireEpoch == 0 || isColdRunDeleteKeysEmpty(&keys) {
		return
	}
	sz := coldRunDeleteKeysApproxBytes(&keys)
	if len(t.pendingRunIdxDeletes) >= maxPendingRunIdxDeleteBatches ||
		t.pendingRunIdxDeleteBytes+sz > maxPendingRunIdxDeleteBytes {
		// Reclaim overflow lazily via background scrub pass.
		t.coldRunVersionWriteSeq.Add(coldPtrVersionScrubThreshold)
		return
	}
	t.pendingRunIdxDeletes = append(t.pendingRunIdxDeletes, pendingRunIdxDeleteBatch{
		retireEpoch: retireEpoch,
		keys:        keys,
		approxBytes: sz,
	})
	t.pendingRunIdxDeleteBytes += sz
	if cur := t.pendingRunIdxDeleteMinEpoch.Load(); cur == 0 || retireEpoch < cur {
		t.pendingRunIdxDeleteMinEpoch.Store(retireEpoch)
	}
}

// drainPendingRunIdxDeletesUpToLocked physically purges retired run and
// pending-finalize keys whose original retireEpoch <= cutEpoch, capping each
// DeleteRunKeys call strictly at its own retireEpoch so later re-evictions of
// the same GroupID remain untouched. Caller locks coldGateMu.
func (t *Table) drainPendingRunIdxDeletesUpToLocked(cutEpoch uint64) {
	if t.coldIdx == nil || cutEpoch == 0 || len(t.pendingRunIdxDeletes) == 0 {
		return
	}
	writeIdx := 0
	var retainedBytes int64
	var minRetainedEpoch uint64
	t.runIdxDeleteFailed = false
	for _, b := range t.pendingRunIdxDeletes {
		if b.retireEpoch <= cutEpoch {
			if err := t.coldIdx.DeleteRunKeys(b.retireEpoch, b.keys); err != nil {
				if isFatalColdStorageErr(err) {
					t.recordColdIdxErr(err)
				} else {
					t.recordIdxDeleteErr(err)
				}
				t.runIdxDeleteFailed = true
				t.pendingRunIdxDeletes[writeIdx] = b
				retainedBytes += b.approxBytes
				if minRetainedEpoch == 0 || b.retireEpoch < minRetainedEpoch {
					minRetainedEpoch = b.retireEpoch
				}
				writeIdx++
			}
		} else {
			t.pendingRunIdxDeletes[writeIdx] = b
			retainedBytes += b.approxBytes
			if minRetainedEpoch == 0 || b.retireEpoch < minRetainedEpoch {
				minRetainedEpoch = b.retireEpoch
			}
			writeIdx++
		}
	}
	clear(t.pendingRunIdxDeletes[writeIdx:])
	t.pendingRunIdxDeletes = t.pendingRunIdxDeletes[:writeIdx]
	t.pendingRunIdxDeleteBytes = retainedBytes
	t.pendingRunIdxDeleteMinEpoch.Store(minRetainedEpoch)
	t.clearIdxDeleteErrLocked()
}

// evictEligibleColdRunsUnderColdGateLocked evicts idle cold-only tracked runs
// from DRAM t.runs into ColdIndex ('t'/'l'/'u'/'v'/'w') in leaf-lock-safe
// staged batches. When batchSize > 0, evicts up to batchSize runs within a
// bounded slot scan budget (persisting evictScanCursor across calls). When
// batchSize <= 0, sweeps all currently allocated run slots once in bounded
// chunks of t.coldRunEvictBatchSize (used prior to 0x13 capture) so hot runs
// ahead of cold runs never block eviction.
// caller locks coldGateMu (and must not own cmu, st.mu, trackerMu, or runs.mu).
func (t *Table) evictEligibleColdRunsUnderColdGateLocked(batchSize int) (int, error) {
	if !t.coldRunEvictionEnabled || t.coldIdx == nil || t.closed.Load() || t.partialApplyLSNAtomic.Load() != 0 {
		return 0, nil
	}
	t.runs.mu.RLock()
	active := int(t.runs.runActive)
	totalSlots := len(t.runs.runs)
	t.runs.mu.RUnlock()
	if active == 0 || totalSlots == 0 {
		return 0, nil
	}

	if batchSize > 0 {
		slotBudget := min(max(batchSize*8, 64), totalSlots)
		totalEvicted := 0
		slotsScanned := 0
		for totalEvicted < batchSize && slotsScanned < slotBudget {
			if t.closed.Load() || t.partialApplyLSNAtomic.Load() != 0 {
				break
			}
			chunkScan := min(slotBudget-slotsScanned, coldRunSampleMaxSlotsPerLock)
			n, scanned, curSlots, err := t.evictOneColdRunBatchUnderColdGateLocked(batchSize-totalEvicted, chunkScan)
			totalEvicted += n
			slotsScanned += scanned
			if err != nil {
				return totalEvicted, err
			}
			if curSlots == 0 || scanned == 0 {
				break
			}
			if curSlots < slotBudget {
				slotBudget = curSlots
			}
		}
		return totalEvicted, nil
	}

	chunk := t.coldRunEvictBatchSize
	if chunk <= 0 {
		chunk = DefaultColdRunEvictBatchSize
	}
	totalEvicted := 0
	slotsScanned := 0
	for slotsScanned < totalSlots {
		if t.closed.Load() || t.partialApplyLSNAtomic.Load() != 0 {
			break
		}
		chunkScan := min(totalSlots-slotsScanned, coldRunSampleMaxSlotsPerLock)
		n, scanned, curSlots, err := t.evictOneColdRunBatchUnderColdGateLocked(chunk, chunkScan)
		totalEvicted += n
		slotsScanned += scanned
		if err != nil {
			return totalEvicted, err
		}
		if curSlots == 0 || scanned == 0 {
			break
		}
		if curSlots < totalSlots {
			totalSlots = curSlots
		}
	}
	return totalEvicted, nil
}

func (t *Table) evictOneColdRunBatchUnderColdGateLocked(limit, maxSlotScan int) (evicted int, slotsScanned int, totalSlots int, err error) {
	if !t.coldRunEvictionEnabled || t.coldIdx == nil || t.closed.Load() || t.partialApplyLSNAtomic.Load() != 0 || limit <= 0 {
		return 0, 0, 0, nil
	}
	if maxSlotScan <= 0 || maxSlotScan > coldRunSampleMaxSlotsPerLock {
		maxSlotScan = coldRunSampleMaxSlotsPerLock
	}
	// Step 1: sample lightweight {GroupID, Rev} refs under a bounded runs.mu.RLock() chunk.
	refs, scanned, total := t.runs.sampleEvictableRunRefs(limit, maxSlotScan)
	if len(refs) == 0 {
		return 0, scanned, total, nil
	}

	// Step 2: filter in O(1) per candidate under trackerMu alone (zero allocs,
	// zero GroupJobTracker.GetGroup copies, zero inTransitCold scans).
	eligibleRefs := refs[:0]
	t.trackerMu.Lock()
	for _, ref := range refs {
		if !t.tracker.HasGroup(ref.GroupID) && t.inTransitByGroup[ref.GroupID] == 0 {
			eligibleRefs = append(eligibleRefs, ref)
		}
	}
	t.trackerMu.Unlock()
	if len(eligibleRefs) == 0 {
		return 0, scanned, total, nil
	}

	// Step 3: snapshot full ColdRunMeta records under runs.mu.RLock() alone
	// only for eligible refs whose revision still matches.
	cands := t.runs.snapshotRunsIfRevMatches(eligibleRefs)
	if len(cands) == 0 {
		return 0, scanned, total, nil
	}

	metas := make([]ColdRunMeta, len(cands))
	for i := range cands {
		metas[i] = cands[i].Meta
	}

	// Stage unpublished write strictly OFF cmu, st.mu, trackerMu, runs.mu.
	baseView := t.coldRunWriteViewLocked()
	stageEp := t.allocStagedEpochLocked()
	if wErr := t.coldIdx.WriteSpillBatch(stageEp, ColdSpillBatch{
		RunView: baseView,
		Runs:    metas,
	}); wErr != nil {
		t.abortStagedEpochLocked(stageEp)
		if errors.Is(wErr, ErrColdIndexStaleEpoch) {
			return 0, scanned, total, nil
		}
		return 0, scanned, total, wErr
	}

	// Revalidate under coldGateMu -> cmu (never nesting trackerMu and runs.mu).
	t.cmu.Lock()
	if t.closed.Load() {
		t.cmu.Unlock()
		t.abortStagedEpochLocked(stageEp)
		return 0, scanned, total, queue.ErrClosed
	}
	if t.partialApplyLSNAtomic.Load() != 0 {
		t.cmu.Unlock()
		t.abortStagedEpochLocked(stageEp)
		return 0, scanned, total, nil
	}
	stillColdOnly := true
	t.trackerMu.Lock()
	for i := range cands {
		gid := cands[i].Meta.GroupID
		if t.tracker.HasGroup(gid) || t.inTransitByGroup[gid] != 0 {
			stillColdOnly = false
			break
		}
	}
	t.trackerMu.Unlock()
	if !stillColdOnly || !t.runs.verifyCandidatesRevMatch(cands) {
		t.cmu.Unlock()
		t.abortStagedEpochLocked(stageEp)
		return 0, scanned, total, nil
	}

	// Atomic DRAM -> Pebble ownership handoff wrapped in odd/even runOwnerSeq.
	// Update Bloom filters BEFORE publishing stageEp or incrementing evictedRunCount.
	t.coldRunBloomsAddRuns(metas)
	runSeqEntered := t.beginRunOwnerSeqLocked()
	t.publishStagedEpochLocked(stageEp)
	t.evictedRunCount.Add(int64(len(cands)))
	evicted, evictedRuns := t.runs.evictRunsBatchIfRevMatches(cands)
	t.evictedRunCount.Store(evictedRuns)
	if evicted > 0 {
		t.coldRunVersionWriteSeq.Add(uint64(evicted))
	}
	t.endRunOwnerSeqLocked(runSeqEntered)
	t.cmu.Unlock()
	return evicted, scanned, total, nil
}

// hydrateColdRunsUnderColdGateLocked atomically moves target evicted runs ('t')
// and/or pending finalizes ('f'/'k') from ColdIndex back into DRAM t.runs and
// t.pendingFinalizes.  Caller locks coldGateMu (and must not own cmu, st.mu,
// trackerMu, or runs.mu).
func (t *Table) hydrateColdRunsUnderColdGateLocked(runGIDs [][16]byte, pendingFinItemKeys []queue.ItemKey) (int, error) {
	if t.coldIdx == nil || (len(runGIDs) == 0 && len(pendingFinItemKeys) == 0) {
		return 0, nil
	}
	if t.stagedRunCancelEpochLoad() != 0 {
		return 0, errColdRunWideCancelActive
	}
	if t.evictedRunCount.Load() == 0 && t.evictedPendingFinCount.Load() == 0 {
		return 0, nil
	}

	baseView := t.coldRunWriteViewLocked()
	var (
		coldRuns        []ColdRunMeta
		coldPendingFins []ColdPendingFinalize
		retirePending   []ColdPendingFinalizeKey
		seenRunGID      map[[16]byte]struct{}
		seenPendingGID  map[[16]byte]struct{}
	)

	addPendingFin := func(pf ColdPendingFinalize) {
		if seenPendingGID == nil {
			seenPendingGID = make(map[[16]byte]struct{}, 4)
		}
		if _, dup := seenPendingGID[pf.GroupID]; dup {
			return
		}
		seenPendingGID[pf.GroupID] = struct{}{}
		coldPendingFins = append(coldPendingFins, pf)
		retirePending = append(retirePending, ColdPendingFinalizeKey{
			EnqueueLSN: pf.EnqueueLSN,
			GroupID:    pf.GroupID,
			ScopeL4:    pf.Scope.L4,
			AtMS:       pf.AtMS,
			HasAtMS:    true,
		})
	}

	if len(pendingFinItemKeys) > 0 && t.evictedPendingFinCount.Load() > 0 {
		seenFK := make(map[queue.ItemKey]struct{}, len(pendingFinItemKeys))
		for _, fk := range pendingFinItemKeys {
			if _, dup := seenFK[fk]; dup {
				continue
			}
			seenFK[fk] = struct{}{}
			if t.pendingFinalizes.HasItemKey(fk) {
				continue
			}
			pf, ok, err := t.coldIdx.GetColdPendingFinalizeByItemKey(fk, baseView.MaxValidEpoch, baseView.Aborted)
			if err != nil {
				return 0, err
			}
			if !ok {
				continue
			}
			addPendingFin(pf)
			runGIDs = append(runGIDs, pf.GroupID)
		}
	}

	if len(runGIDs) > 0 && t.evictedRunCount.Load() > 0 {
		seenRunGID = make(map[[16]byte]struct{}, len(runGIDs))
		for _, gid := range runGIDs {
			if gid == ([16]byte{}) {
				continue
			}
			if _, dup := seenRunGID[gid]; dup {
				continue
			}
			seenRunGID[gid] = struct{}{}
			if t.runs.isTracked(gid) {
				continue
			}
			meta, ok, err := t.coldIdx.GetColdRun(gid, baseView.MaxValidEpoch, baseView.Aborted)
			if err != nil {
				return 0, err
			}
			if !ok {
				continue
			}
			coldRuns = append(coldRuns, meta)
			// Keep Finalizing+PendingFinalize runs coupled with their 'f'/'k'
			// record so DRAM t.runs and DRAM t.pendingFinalizes always agree.
			if meta.Finalizing && meta.PendingFinalize && !t.pendingFinalizes.Has(gid) {
				if seenPendingGID == nil {
					seenPendingGID = make(map[[16]byte]struct{}, 4)
				}
				if _, already := seenPendingGID[gid]; !already {
					pf, pfOK, pfErr := t.coldIdx.GetColdPendingFinalizeByItemKey(queue.FinalizeItemKey(gid), baseView.MaxValidEpoch, baseView.Aborted)
					if pfErr != nil {
						return 0, pfErr
					}
					if pfOK {
						addPendingFin(pf)
					}
				}
			}
		}
	}

	if len(coldRuns) == 0 && len(coldPendingFins) == 0 {
		return 0, nil
	}

	var delKeys ColdRunDeleteKeys
	for i := range coldRuns {
		appendColdRunDeleteKeysForRun(&delKeys, &coldRuns[i])
	}
	if len(retirePending) > 0 {
		delKeys.PendingFinalizes = append(delKeys.PendingFinalizes, retirePending...)
	}

	stageEp := t.allocStagedEpochLocked()
	if err := t.coldIdx.WriteSpillBatch(stageEp, ColdSpillBatch{
		RunView:                baseView,
		RetireRuns:             coldRuns,
		RetirePendingFinalizes: retirePending,
	}); err != nil {
		t.abortStagedEpochLocked(stageEp)
		return 0, err
	}

	t.cmu.Lock()
	if t.closed.Load() {
		t.cmu.Unlock()
		t.abortStagedEpochLocked(stageEp)
		return 0, queue.ErrClosed
	}

	runSeqEntered := t.beginRunOwnerSeqLocked()
	t.publishStagedEpochLocked(stageEp)
	for _, pk := range retirePending {
		t.noteColdPendingFinKeyMutLocked(pk)
	}
	hydratedRuns, evictedRuns := t.runs.hydrateEvictedRunsWithPending(coldRuns, true)
	for _, pf := range coldPendingFins {
		if t.pendingFinalizes.PushBack(PendingFinalizeEntry{
			GroupID:    pf.GroupID,
			Scope:      pf.Scope,
			EnqueueLSN: pf.EnqueueLSN,
			AtMS:       pf.AtMS,
		}) {
			t.runs.SetPendingFinalize(pf.GroupID, true)
		}
		t.evictedPendingFinCount.Add(-1)
	}
	t.evictedRunCount.Store(evictedRuns)
	t.coldRunVersionWriteSeq.Add(uint64(len(coldRuns) + len(coldPendingFins)))
	t.endRunOwnerSeqLocked(runSeqEntered)
	t.cmu.Unlock()

	t.recordPendingRunIdxDeletesLocked(stageEp, delKeys)
	return hydratedRuns + len(coldPendingFins), nil
}

// spillPendingFinalizesUnderColdGateLocked spills eligible DRAM pendingFinalize
// entries together with their Finalizing runs into ColdIndex ('f'/'k' + 't') so
// DRAM and 0x13 checkpoints stay bounded even after massive wide cancels.
// When maxBatch > 0, spills up to maxBatch entries within a bounded traversal
// using a resumable cursor across calls so an ineligible head never starves
// later entries. When maxBatch <= 0, sweeps the current queue from head to tail
// once in bounded chunks.  Caller locks coldGateMu (and must not own cmu).
func (t *Table) spillPendingFinalizesUnderColdGateLocked(maxBatch int) (int, error) {
	if !t.coldRunEvictionEnabled || t.coldIdx == nil || t.closed.Load() || t.partialApplyLSNAtomic.Load() != 0 {
		return 0, nil
	}
	initLen := t.pendingFinalizes.Len()
	if initLen == 0 {
		t.pendingFinSpillCursorGID = [16]byte{}
		t.pendingFinSpillHasCursor = false
		return 0, nil
	}

	if maxBatch > 0 {
		scanBudget := max(maxBatch*8, 64)
		totalSpilled := 0
		entriesScanned := 0
		startGID := t.pendingFinSpillCursorGID
		hasStart := t.pendingFinSpillHasCursor
		for totalSpilled < maxBatch && entriesScanned < scanBudget {
			if t.closed.Load() || t.partialApplyLSNAtomic.Load() != 0 || t.pendingFinalizes.Len() == 0 {
				t.pendingFinSpillCursorGID = [16]byte{}
				t.pendingFinSpillHasCursor = false
				break
			}
			limit := min(maxBatch-totalSpilled, scanBudget-entriesScanned)
			n, nextGID, hasMore, pageLen, err := t.spillOnePendingFinalizeBatchUnderColdGateLocked(startGID, hasStart, limit)
			totalSpilled += n
			entriesScanned += pageLen
			if hasMore {
				startGID = nextGID
				hasStart = true
				t.pendingFinSpillCursorGID = nextGID
				t.pendingFinSpillHasCursor = true
			} else {
				startGID = [16]byte{}
				hasStart = false
				t.pendingFinSpillCursorGID = [16]byte{}
				t.pendingFinSpillHasCursor = false
			}
			if err != nil {
				return totalSpilled, err
			}
			if !hasMore || pageLen == 0 {
				break
			}
		}
		return totalSpilled, nil
	}

	chunk := t.coldRunEvictBatchSize
	if chunk <= 0 {
		chunk = DefaultColdRunEvictBatchSize
	}
	scanBudget := initLen + chunk
	totalSpilled := 0
	entriesScanned := 0
	var (
		startGID [16]byte
		hasStart bool
	)
	for entriesScanned < scanBudget {
		if t.closed.Load() || t.partialApplyLSNAtomic.Load() != 0 || t.pendingFinalizes.Len() == 0 {
			break
		}
		n, nextGID, hasMore, pageLen, err := t.spillOnePendingFinalizeBatchUnderColdGateLocked(startGID, hasStart, chunk)
		totalSpilled += n
		entriesScanned += pageLen
		if err != nil {
			return totalSpilled, err
		}
		if !hasMore || pageLen == 0 {
			break
		}
		startGID = nextGID
		hasStart = true
	}
	t.pendingFinSpillCursorGID = [16]byte{}
	t.pendingFinSpillHasCursor = false
	return totalSpilled, nil
}

func (t *Table) spillOnePendingFinalizeBatchUnderColdGateLocked(startGID [16]byte, hasStart bool, limit int) (spilled int, nextStartGID [16]byte, hasMore bool, pageLen int, err error) {
	if !t.coldRunEvictionEnabled || t.coldIdx == nil || t.closed.Load() || t.partialApplyLSNAtomic.Load() != 0 || limit <= 0 {
		return 0, [16]byte{}, false, 0, nil
	}
	entries, nextGID, more := t.pendingFinalizes.SnapshotPageFrom(startGID, hasStart, limit)
	if len(entries) == 0 {
		return 0, [16]byte{}, false, 0, nil
	}
	cands := t.runs.snapshotFinalizingRunsForPending(entries)
	if len(cands) == 0 {
		return 0, nextGID, more, len(entries), nil
	}
	runs := make([]ColdRunMeta, len(cands))
	pfs := make([]ColdPendingFinalize, len(cands))
	for i := range cands {
		runs[i] = cands[i].Meta
		pfs[i] = ColdPendingFinalize{
			EnqueueLSN: cands[i].Entry.EnqueueLSN,
			GroupID:    cands[i].Entry.GroupID,
			Scope:      cands[i].Entry.Scope,
			AtMS:       cands[i].Entry.AtMS,
		}
	}

	baseView := t.coldRunWriteViewLocked()
	stageEp := t.allocStagedEpochLocked()
	if wErr := t.coldIdx.WriteSpillBatch(stageEp, ColdSpillBatch{
		RunView:          baseView,
		Runs:             runs,
		PendingFinalizes: pfs,
	}); wErr != nil {
		t.abortStagedEpochLocked(stageEp)
		if errors.Is(wErr, ErrColdIndexStaleEpoch) {
			return 0, nextGID, more, len(entries), nil
		}
		return 0, nextGID, more, len(entries), wErr
	}

	t.cmu.Lock()
	if t.closed.Load() {
		t.cmu.Unlock()
		t.abortStagedEpochLocked(stageEp)
		return 0, nextGID, more, len(entries), queue.ErrClosed
	}
	if t.partialApplyLSNAtomic.Load() != 0 {
		t.cmu.Unlock()
		t.abortStagedEpochLocked(stageEp)
		return 0, nextGID, more, len(entries), nil
	}
	stillValid := t.runs.verifyFinalizingCandidatesRevMatch(cands)
	if stillValid {
		for i := range cands {
			pe, ok := t.pendingFinalizes.PeekByGroupID(cands[i].Entry.GroupID)
			if !ok || pe.EnqueueLSN != cands[i].Entry.EnqueueLSN {
				stillValid = false
				break
			}
		}
	}
	if !stillValid {
		t.cmu.Unlock()
		t.abortStagedEpochLocked(stageEp)
		return 0, nextGID, more, len(entries), nil
	}

	// Update Bloom filters BEFORE publishing stageEp or incrementing evicted counters.
	t.coldRunBloomsAddRuns(runs)
	t.coldPendingFinBloomAddEntries(pfs)
	runSeqEntered := t.beginRunOwnerSeqLocked()
	t.publishStagedEpochLocked(stageEp)
	for i := range pfs {
		t.noteColdPendingFinKeyMutLocked(ColdPendingFinalizeKey{
			EnqueueLSN: pfs[i].EnqueueLSN,
			GroupID:    pfs[i].GroupID,
			ScopeL4:    pfs[i].Scope.L4,
			AtMS:       pfs[i].AtMS,
			HasAtMS:    true,
		})
	}
	t.evictedPendingFinCount.Add(int64(len(cands)))
	t.evictedRunCount.Add(int64(len(cands)))
	evicted, evictedRuns := t.runs.evictFinalizingRunsBatchIfRevMatches(cands)
	for i := range cands {
		_, _ = t.pendingFinalizes.PopByGroupID(cands[i].Entry.GroupID)
	}
	t.evictedRunCount.Store(evictedRuns)
	t.coldRunVersionWriteSeq.Add(uint64(evicted + len(cands)))
	t.endRunOwnerSeqLocked(runSeqEntered)
	t.cmu.Unlock()
	return len(cands), nextGID, more, len(entries), nil
}

// materializeColdPendingFinalizes drains up to maxBatch pending finalize
// entries from ColdIndex ('f'/'k'), atomically hydrating their evicted 't' runs
// and inserting each F into FinalizePointer.hw. Supports the 1-slot
// anti-starvation progress rule when all materialized F slots are sleeping.
// the caller must not own coldGateMu or cmu.
func (t *Table) materializeColdPendingFinalizes(maxBatch int, nowMS int64, antiStarvation bool) (int, error) {
	if t.coldIdx == nil || t.closed.Load() || t.evictedPendingFinCount.Load() == 0 || t.partialApplyLSNAtomic.Load() != 0 || t.stagedRunCancelEpochLoad() != 0 {
		return 0, nil
	}
	if maxBatch <= 0 {
		maxBatch = 256
	}
	if antiStarvation {
		maxBatch = 1
	}

	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()
	if t.closed.Load() {
		return 0, queue.ErrClosed
	}
	if t.evictedPendingFinCount.Load() == 0 || t.partialApplyLSNAtomic.Load() != 0 || t.stagedRunCancelEpochLoad() != 0 {
		return 0, nil
	}
	if !antiStarvation {
		slotBytes := finalizeArenaAllocBytes()
		if slotBytes <= 0 {
			return 0, nil
		}
		availSlots := int(t.arena.FinalizeAvailableBytes() / slotBytes)
		if availSlots <= 0 {
			return 0, nil
		}
		if maxBatch > availSlots {
			maxBatch = availSlots
		}
	}

	baseView := t.coldRunWriteViewLocked()
	pruneGen := t.coldIdxAbortedPruneGen
	cur := t.coldPendingFinCursor
	if cur.hasCursor && cur.hasEpochCursor {
		if baseView.MaxValidEpoch >= cur.viewMaxValid &&
			!cur.currentKeyMutated &&
			cur.abortedPruneGen == pruneGen {
			// Unrelated epochs (committed or newly aborted > cur.viewMaxValid)
			// and unrelated 'f' writes or retirements cannot alter any version
			// at epochs < beforeEpoch on this unfinished logical key, so keep
			// the mid-key epoch cursor intact to avoid restarting or livelocking
			// on deep aborted stacks.
			cur.viewMaxValid = baseView.MaxValidEpoch
		} else {
			// The unfinished logical key itself was mutated, MaxValidEpoch
			// regressed, or aborted epochs were pruned. Rewind to the last
			// completed logical key rather than dropping hasEpochCursor on the
			// unfinished key (which would turn an inclusive resume into an
			// exclusive skip).
			cur = coldPendingFinalizeScanCursor{
				hasCursor:       cur.prevCompletedHasCursor,
				afterEnqueueLSN: cur.prevCompletedLSN,
				afterGroupID:    cur.prevCompletedGID,
				viewMaxValid:    baseView.MaxValidEpoch,
				abortedPruneGen: pruneGen,
			}
		}
	}
	startedWithCursor := cur.hasCursor
	startLSN := cur.afterEnqueueLSN
	startGID := cur.afterGroupID
	wrapped := false

	remainingPhys := MaxColdFinalizeScanPhysicalKeys
	nextCursor := cur
	var entries []ColdPendingFinalize

scanLoop:
	for remainingPhys > 0 && len(entries) < maxBatch {
		pagePhys := min(MaxColdCancelPhysicalKeys, remainingPhys)
		pageLimit := maxBatch - len(entries)
		if antiStarvation {
			pageLimit = 64
		}
		res, err := t.coldIdx.ListColdPendingFinalizes(ColdPendingFinalizeListOptions{
			HasCursor:       cur.hasCursor,
			AfterEnqueueLSN: cur.afterEnqueueLSN,
			AfterGroupID:    cur.afterGroupID,
			HasEpochCursor:  cur.hasEpochCursor,
			BeforeEpoch:     cur.beforeEpoch,
			Limit:           pageLimit,
			MaxPhysicalKeys: pagePhys,
		}, baseView.MaxValidEpoch, baseView.Aborted)
		if err != nil {
			if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
				return 0, queue.ErrClosed
			}
			t.recordColdIdxErr(err)
			return 0, err
		}
		remainingPhys -= res.PhysicalKeysExamined

		if antiStarvation {
			for i, pf := range res.Entries {
				if wrapped && comparePendingFinSlot(pf.EnqueueLSN, pf.GroupID, startLSN, startGID) > 0 {
					nextCursor = coldPendingFinalizeScanCursor{
						hasCursor:       true,
						afterEnqueueLSN: startLSN,
						afterGroupID:    startGID,
						viewMaxValid:    baseView.MaxValidEpoch,
						abortedPruneGen: pruneGen,
					}
					break scanLoop
				}
				if pf.AtMS <= nowMS {
					entries = append(entries, pf)
					if !res.HasMore && i == len(res.Entries)-1 {
						nextCursor = coldPendingFinalizeScanCursor{}
					} else {
						nextCursor = coldPendingFinalizeScanCursor{
							hasCursor:       true,
							afterEnqueueLSN: pf.EnqueueLSN,
							afterGroupID:    pf.GroupID,
							viewMaxValid:    baseView.MaxValidEpoch,
							abortedPruneGen: pruneGen,
						}
					}
					break scanLoop
				}
			}
		} else {
			for i, pf := range res.Entries {
				if wrapped && comparePendingFinSlot(pf.EnqueueLSN, pf.GroupID, startLSN, startGID) > 0 {
					nextCursor = coldPendingFinalizeScanCursor{
						hasCursor:       true,
						afterEnqueueLSN: startLSN,
						afterGroupID:    startGID,
						viewMaxValid:    baseView.MaxValidEpoch,
						abortedPruneGen: pruneGen,
					}
					break scanLoop
				}
				entries = append(entries, pf)
				if !res.HasMore && i == len(res.Entries)-1 {
					nextCursor = coldPendingFinalizeScanCursor{}
				} else {
					nextCursor = coldPendingFinalizeScanCursor{
						hasCursor:       true,
						afterEnqueueLSN: pf.EnqueueLSN,
						afterGroupID:    pf.GroupID,
						viewMaxValid:    baseView.MaxValidEpoch,
						abortedPruneGen: pruneGen,
					}
				}
				if len(entries) >= maxBatch {
					break scanLoop
				}
			}
		}

		if res.HasMore {
			if res.PhysicalKeysExamined == 0 && len(res.Entries) == 0 {
				break
			}
			var prevHas bool
			var prevLSN uint64
			var prevGID [16]byte
			if res.HasNextEpochCursor {
				if len(res.Entries) > 0 {
					last := res.Entries[len(res.Entries)-1]
					prevHas = true
					prevLSN = last.EnqueueLSN
					prevGID = last.GroupID
				} else if !cur.hasEpochCursor {
					prevHas = cur.hasCursor
					prevLSN = cur.afterEnqueueLSN
					prevGID = cur.afterGroupID
				} else {
					prevHas = cur.prevCompletedHasCursor
					prevLSN = cur.prevCompletedLSN
					prevGID = cur.prevCompletedGID
				}
			}
			cur = coldPendingFinalizeScanCursor{
				hasCursor:              res.HasNextCursor,
				afterEnqueueLSN:        res.NextAfterEnqueueLSN,
				afterGroupID:           res.NextAfterGroupID,
				hasEpochCursor:         res.HasNextEpochCursor,
				beforeEpoch:            res.NextBeforeEpoch,
				prevCompletedHasCursor: prevHas,
				prevCompletedLSN:       prevLSN,
				prevCompletedGID:       prevGID,
				viewMaxValid:           baseView.MaxValidEpoch,
				abortedPruneGen:        pruneGen,
			}
			nextCursor = cur
			continue
		}

		// Reached end of 'f' keyspace: wrap back to beginning.
		cur = coldPendingFinalizeScanCursor{}
		nextCursor = coldPendingFinalizeScanCursor{}
		if startedWithCursor && !wrapped && remainingPhys > 0 {
			wrapped = true
			continue
		}
		break
	}
	if len(entries) == 0 {
		t.coldPendingFinCursor = nextCursor
		return 0, nil
	}

	var coldRuns []ColdRunMeta
	retirePending := make([]ColdPendingFinalizeKey, len(entries))
	var delKeys ColdRunDeleteKeys
	for i, pf := range entries {
		retirePending[i] = ColdPendingFinalizeKey{
			EnqueueLSN: pf.EnqueueLSN,
			GroupID:    pf.GroupID,
			ScopeL4:    pf.Scope.L4,
			AtMS:       pf.AtMS,
			HasAtMS:    true,
		}
		meta, ok, err := t.coldIdx.GetColdRun(pf.GroupID, baseView.MaxValidEpoch, baseView.Aborted)
		if err != nil {
			if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
				return 0, queue.ErrClosed
			}
			t.recordColdIdxErr(err)
			return 0, err
		}
		if ok {
			coldRuns = append(coldRuns, meta)
			appendColdRunDeleteKeysForRun(&delKeys, &meta)
		}
	}
	delKeys.PendingFinalizes = append(delKeys.PendingFinalizes, retirePending...)

	stageEp := t.allocStagedEpochLocked()
	if err := t.coldIdx.WriteSpillBatch(stageEp, ColdSpillBatch{
		RunView:                baseView,
		RetireRuns:             coldRuns,
		RetirePendingFinalizes: retirePending,
	}); err != nil {
		t.abortStagedEpochLocked(stageEp)
		if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
			return 0, queue.ErrClosed
		}
		t.recordColdIdxErr(err)
		return 0, err
	}

	t.cmu.Lock()
	if t.closed.Load() {
		t.cmu.Unlock()
		t.abortStagedEpochLocked(stageEp)
		return 0, queue.ErrClosed
	}
	if t.partialApplyLSNAtomic.Load() != 0 {
		t.cmu.Unlock()
		t.abortStagedEpochLocked(stageEp)
		return 0, nil
	}
	if antiStarvation {
		if t.inProgFinCount.Load() != 0 ||
			(t.hotFinCount.Load() > 0 && t.hotFinMinAtMS.Load() <= nowMS) ||
			(t.hotFinCount.Load() == 0 && t.l0FinCount.Load() == 0) {
			t.cmu.Unlock()
			t.abortStagedEpochLocked(stageEp)
			return 0, nil
		}
	}

	// Pre-allocate all finalize arena handles and tracker capacity BEFORE
	// publishing stageEp so any capacity race aborts stageEp cleanly.
	handles := make([]ArenaHandle, len(entries))
	encLens := make([]uint32, len(entries))
	for i := range handles {
		handles[i] = InvalidArenaHandle
	}
	freeHandles := func() {
		for _, h := range handles {
			if h != InvalidArenaHandle {
				_ = t.arena.Free(h)
			}
		}
	}
	for i, pf := range entries {
		idBuf := queue.FinalizeItemIDBuf(pf.GroupID)
		var (
			h      ArenaHandle
			encLen uint32
			aErr   error
		)
		if antiStarvation {
			h, encLen, aErr = t.arena.AllocPackedFinalizeItemForce(idBuf[:])
		} else {
			h, encLen, aErr = t.arena.AllocPackedFinalizeItem(idBuf[:])
		}
		if aErr != nil {
			freeHandles()
			t.cmu.Unlock()
			t.abortStagedEpochLocked(stageEp)
			if errors.Is(aErr, errArenaOutOfMemory) {
				return 0, nil
			}
			return 0, aErr
		}
		handles[i] = h
		encLens[i] = encLen
	}
	t.trackerMu.Lock()
	growErr := t.tracker.EnsureCapacity(len(entries))
	t.trackerMu.Unlock()
	if growErr != nil {
		freeHandles()
		t.cmu.Unlock()
		t.abortStagedEpochLocked(stageEp)
		return 0, growErr
	}

	runSeqEntered := t.beginRunOwnerSeqLocked()
	t.publishStagedEpochLocked(stageEp)
	for _, pk := range retirePending {
		t.noteColdPendingFinKeyMutLocked(pk)
	}
	_, evictedRuns := t.runs.hydrateEvictedRunsWithPending(coldRuns, false)
	t.evictedRunCount.Store(evictedRuns)
	t.evictedPendingFinCount.Add(-int64(len(entries)))
	t.coldRunVersionWriteSeq.Add(uint64(len(coldRuns) + len(entries)))
	materialized := 0
	var firstInsErr error
	for i, pf := range entries {
		t.runs.SetPendingFinalize(pf.GroupID, false)
		inserted, dup, insErr := t.insertFinalizeItemLocked(pf.EnqueueLSN, pf.AtMS, FinalizeSpec{
			GroupID: pf.GroupID,
			Scope:   pf.Scope,
		}, handles[i], encLens[i])
		handles[i] = InvalidArenaHandle
		if insErr != nil && firstInsErr == nil {
			firstInsErr = insErr
		}
		if inserted && !dup {
			materialized++
		}
	}
	t.endRunOwnerSeqLocked(runSeqEntered)
	t.unlockCommit()

	t.coldPendingFinCursor = nextCursor
	t.recordPendingRunIdxDeletesLocked(stageEp, delKeys)
	return materialized, firstInsErr
}

// ============================================================================
// Odd/Even runOwnerSeq Seqlock Writers & Readers for Evicted Runs & Pending Finalizes
// ============================================================================

// beginRunOwnerSeqLocked transitions runOwnerSeq from even to odd to fence
// lock-free readers across a run/pending-finalize ownership transfer. Callers
// must own t.cmu.  Re-entrant: if runOwnerSeq is already odd (for example,
// inside an enclosing wide cold cancel), it returns false so nested ownership
// transfers do not invert the parity bit back to even prematurely.
func (t *Table) beginRunOwnerSeqLocked() bool {
	if t.runOwnerSeq.Load()&1 != 0 {
		return false
	}
	t.runOwnerSeq.Add(1)
	return true
}

func (t *Table) endRunOwnerSeqLocked(entered bool) {
	if entered {
		t.runOwnerSeq.Add(1)
	}
}

// readColdSingletonWithSeqlock resolves a singleton lock owner across resident
// t.runs and ColdIndex ('l') using odd/even runOwnerSeq retries so concurrent
// evictions, hydrations, or wide cancels never cause a false miss or double-read.
func (t *Table) readColdSingletonWithSeqlock(scopeL4, keyHash [16]byte) ([16]byte, bool, error) {
	lk := singletonLockKey{ScopeL4: scopeL4, KeyHash: keyHash}
	if t.coldIdx == nil {
		gid, ok := t.runs.GetRunID(lk)
		return gid, ok, nil
	}
	for attempt := 0; attempt < maxRunOwnerSeqlockRetries; attempt++ {
		seq1 := t.runOwnerSeq.Load()
		if seq1&1 != 0 {
			runtime.Gosched()
			continue
		}
		if gid, ok := t.runs.GetRunID(lk); ok {
			if t.runOwnerSeq.Load() == seq1 {
				return gid, true, nil
			}
			continue
		}
		if t.evictedRunCount.Load() == 0 || !t.coldLockBloomMayContain(ColdSingletonLockKey{ScopeL4: scopeL4, KeyHash: keyHash}) {
			if t.runOwnerSeq.Load() == seq1 {
				return [16]byte{}, false, nil
			}
			continue
		}
		maxValid, aborted := t.coldIdxReadState()
		gid, ok, err := t.coldIdx.GetColdSingletonLock(scopeL4, keyHash, maxValid, aborted)
		if err != nil {
			if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
				return [16]byte{}, false, queue.ErrClosed
			}
			t.recordColdIdxErr(err)
			return [16]byte{}, false, err
		}
		if t.runOwnerSeq.Load() == seq1 {
			return gid, ok, nil
		}
	}
	// Escalate under coldGateMu (strictly off cmu) on heavy contention.
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()
	if gid, ok := t.runs.GetRunID(lk); ok {
		return gid, true, nil
	}
	if t.evictedRunCount.Load() == 0 || !t.coldLockBloomMayContain(ColdSingletonLockKey{ScopeL4: scopeL4, KeyHash: keyHash}) {
		return [16]byte{}, false, nil
	}
	maxValid, aborted := t.coldIdxReadState()
	gid, ok, err := t.coldIdx.GetColdSingletonLock(scopeL4, keyHash, maxValid, aborted)
	if err != nil {
		if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
			return [16]byte{}, false, queue.ErrClosed
		}
		t.recordColdIdxErr(err)
	}
	return gid, ok, err
}

// inspectRunWithSeqlock reads tracked run metadata, FinalizeOnEmpty, and Scope
// across resident t.runs and ColdIndex ('t') with odd/even runOwnerSeq seqlock
// consistency.
func (t *Table) inspectRunWithSeqlock(scopeL4, groupID [16]byte) (queue.InspectRunResp, bool, queue.ScopePath, error) {
	if t.coldIdx == nil {
		resp, foe, scope := t.runs.InspectRunWithScope(scopeL4, groupID)
		return resp, foe, scope, nil
	}
	var zero [16]byte
	for attempt := 0; attempt < maxRunOwnerSeqlockRetries; attempt++ {
		seq1 := t.runOwnerSeq.Load()
		if seq1&1 != 0 {
			runtime.Gosched()
			continue
		}
		if resp, foe, scope := t.runs.InspectRunWithScope(scopeL4, groupID); resp.Tracked {
			if t.runOwnerSeq.Load() == seq1 {
				return resp, foe, scope, nil
			}
			continue
		}
		if t.evictedRunCount.Load() == 0 || !t.coldRunBloomMayContain(groupID) {
			if t.runOwnerSeq.Load() == seq1 {
				return queue.InspectRunResp{}, false, queue.ScopePath{}, nil
			}
			continue
		}
		maxValid, aborted := t.coldIdxReadState()
		meta, ok, err := t.coldIdx.GetColdRun(groupID, maxValid, aborted)
		if err != nil {
			if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
				return queue.InspectRunResp{}, false, queue.ScopePath{}, queue.ErrClosed
			}
			t.recordColdIdxErr(err)
			return queue.InspectRunResp{}, false, queue.ScopePath{}, err
		}
		if t.runOwnerSeq.Load() != seq1 {
			continue
		}
		if !ok || (scopeL4 != zero && meta.Scope.L4 != scopeL4) {
			return queue.InspectRunResp{}, false, queue.ScopePath{}, nil
		}
		return queue.InspectRunResp{
			NormalJobs:   meta.NormalJobs,
			Finalizing:   meta.Finalizing,
			Tracked:      true,
			HasSingleton: meta.HasSingleton,
		}, meta.FinalizeOnEmpty, meta.Scope, nil
	}
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()
	if resp, foe, scope := t.runs.InspectRunWithScope(scopeL4, groupID); resp.Tracked {
		return resp, foe, scope, nil
	}
	if t.evictedRunCount.Load() == 0 || !t.coldRunBloomMayContain(groupID) {
		return queue.InspectRunResp{}, false, queue.ScopePath{}, nil
	}
	maxValid, aborted := t.coldIdxReadState()
	meta, ok, err := t.coldIdx.GetColdRun(groupID, maxValid, aborted)
	if err != nil {
		if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
			return queue.InspectRunResp{}, false, queue.ScopePath{}, queue.ErrClosed
		}
		t.recordColdIdxErr(err)
		return queue.InspectRunResp{}, false, queue.ScopePath{}, err
	}
	if !ok || (scopeL4 != zero && meta.Scope.L4 != scopeL4) {
		return queue.InspectRunResp{}, false, queue.ScopePath{}, nil
	}
	return queue.InspectRunResp{
		NormalJobs:   meta.NormalJobs,
		Finalizing:   meta.Finalizing,
		Tracked:      true,
		HasSingleton: meta.HasSingleton,
	}, meta.FinalizeOnEmpty, meta.Scope, nil
}

// lookupColdPendingFinalizeByItemKeyWithSeqlock checks DRAM pendingFinalizes
// and ColdIndex ('k') under odd/even runOwnerSeq seqlock consistency.
func (t *Table) lookupColdPendingFinalizeByItemKeyWithSeqlock(itemKey queue.ItemKey) (PendingFinalizeEntry, bool, error) {
	if t.coldIdx == nil {
		pe, ok := t.pendingFinalizes.PeekByItemKey(itemKey)
		return pe, ok, nil
	}
	for attempt := 0; attempt < maxRunOwnerSeqlockRetries; attempt++ {
		seq1 := t.runOwnerSeq.Load()
		if seq1&1 != 0 {
			runtime.Gosched()
			continue
		}
		if pe, ok := t.pendingFinalizes.PeekByItemKey(itemKey); ok {
			if t.runOwnerSeq.Load() == seq1 {
				return pe, true, nil
			}
			continue
		}
		if t.evictedPendingFinCount.Load() == 0 || !t.coldPendingFinBloomMayContain(itemKey) {
			if t.runOwnerSeq.Load() == seq1 {
				return PendingFinalizeEntry{}, false, nil
			}
			continue
		}
		maxValid, aborted := t.coldIdxReadState()
		pf, ok, err := t.coldIdx.GetColdPendingFinalizeByItemKey(itemKey, maxValid, aborted)
		if err != nil {
			if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
				return PendingFinalizeEntry{}, false, queue.ErrClosed
			}
			t.recordColdIdxErr(err)
			return PendingFinalizeEntry{}, false, err
		}
		if t.runOwnerSeq.Load() != seq1 {
			continue
		}
		if !ok {
			return PendingFinalizeEntry{}, false, nil
		}
		return PendingFinalizeEntry{
			GroupID:    pf.GroupID,
			Scope:      pf.Scope,
			EnqueueLSN: pf.EnqueueLSN,
			AtMS:       pf.AtMS,
		}, true, nil
	}
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()
	if pe, ok := t.pendingFinalizes.PeekByItemKey(itemKey); ok {
		return pe, true, nil
	}
	if t.evictedPendingFinCount.Load() == 0 || !t.coldPendingFinBloomMayContain(itemKey) {
		return PendingFinalizeEntry{}, false, nil
	}
	maxValid, aborted := t.coldIdxReadState()
	pf, ok, err := t.coldIdx.GetColdPendingFinalizeByItemKey(itemKey, maxValid, aborted)
	if err != nil {
		if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
			return PendingFinalizeEntry{}, false, queue.ErrClosed
		}
		t.recordColdIdxErr(err)
		return PendingFinalizeEntry{}, false, err
	}
	if !ok {
		return PendingFinalizeEntry{}, false, nil
	}
	return PendingFinalizeEntry{
		GroupID:    pf.GroupID,
		Scope:      pf.Scope,
		EnqueueLSN: pf.EnqueueLSN,
		AtMS:       pf.AtMS,
	}, true, nil
}

// checkCanAcquireWithCold performs the fast-fail singleton lock check across
// DRAM t.runs and ColdIndex ('l'/'t') using odd/even runOwnerSeq retries.
// the caller must not own cmu, st.mu, trackerMu, or runs.mu.
func (t *Table) checkCanAcquireWithCold(lk singletonLockKey, groupID [16]byte) error {
	if t.coldIdx == nil {
		return t.runs.CheckCanAcquire(lk, groupID)
	}
	for attempt := 0; attempt < maxRunOwnerSeqlockRetries; attempt++ {
		seq1 := t.runOwnerSeq.Load()
		if seq1&1 != 0 {
			runtime.Gosched()
			continue
		}
		if err := t.runs.CheckCanAcquire(lk, groupID); err != nil {
			if t.runOwnerSeq.Load() == seq1 {
				return err
			}
			continue
		}
		if t.evictedRunCount.Load() == 0 {
			if t.runOwnerSeq.Load() == seq1 {
				return nil
			}
			continue
		}
		maxValid, aborted := t.coldIdxReadState()
		// Check if another evicted run owns lk.
		if t.coldLockBloomMayContain(ColdSingletonLockKey{ScopeL4: lk.ScopeL4, KeyHash: lk.KeyHash}) {
			owner, hasOwner, err := t.coldIdx.GetColdSingletonLock(lk.ScopeL4, lk.KeyHash, maxValid, aborted)
			if err != nil {
				if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
					return queue.ErrClosed
				}
				t.recordColdIdxErr(err)
				return err
			}
			if hasOwner && owner != groupID {
				if t.runOwnerSeq.Load() == seq1 {
					return queue.ErrSingletonExists
				}
				continue
			}
		}
		// Check if groupID itself is evicted under a different L4 or with a different singleton lock.
		if !t.runs.isTracked(groupID) && t.coldRunBloomMayContain(groupID) {
			meta, hasRun, rErr := t.coldIdx.GetColdRun(groupID, maxValid, aborted)
			if rErr != nil {
				if t.closed.Load() && errors.Is(rErr, ErrColdIndexClosed) {
					return queue.ErrClosed
				}
				t.recordColdIdxErr(rErr)
				return rErr
			}
			if hasRun {
				if meta.Scope.L4 != lk.ScopeL4 {
					if t.runOwnerSeq.Load() == seq1 {
						return queue.ErrInvalidArg
					}
					continue
				}
				if meta.HasSingleton && meta.SingletonKey != lk.KeyHash {
					if t.runOwnerSeq.Load() == seq1 {
						return queue.ErrSingletonExists
					}
					continue
				}
			}
		}
		if t.runOwnerSeq.Load() == seq1 {
			return nil
		}
	}
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()
	if err := t.runs.CheckCanAcquire(lk, groupID); err != nil {
		return err
	}
	if t.evictedRunCount.Load() == 0 {
		return nil
	}
	maxValid, aborted := t.coldIdxReadState()
	if t.coldLockBloomMayContain(ColdSingletonLockKey{ScopeL4: lk.ScopeL4, KeyHash: lk.KeyHash}) {
		owner, hasOwner, err := t.coldIdx.GetColdSingletonLock(lk.ScopeL4, lk.KeyHash, maxValid, aborted)
		if err != nil {
			if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
				return queue.ErrClosed
			}
			t.recordColdIdxErr(err)
			return err
		}
		if hasOwner && owner != groupID {
			return queue.ErrSingletonExists
		}
	}
	if !t.runs.isTracked(groupID) && t.coldRunBloomMayContain(groupID) {
		meta, hasRun, rErr := t.coldIdx.GetColdRun(groupID, maxValid, aborted)
		if rErr != nil {
			if t.closed.Load() && errors.Is(rErr, ErrColdIndexClosed) {
				return queue.ErrClosed
			}
			t.recordColdIdxErr(rErr)
			return rErr
		}
		if hasRun {
			if meta.Scope.L4 != lk.ScopeL4 {
				return queue.ErrInvalidArg
			}
			if meta.HasSingleton && meta.SingletonKey != lk.KeyHash {
				return queue.ErrSingletonExists
			}
		}
	}
	return nil
}

func coldRunCommitLeaseKeepsRunAlive(m *ColdRunMeta, succs []Mutation) bool {
	owner := m.GroupID
	ownerL4 := m.Scope.L4
	for i := range succs {
		s := &succs[i]
		if s.Flags&queue.ItemFlagFinalize != 0 {
			continue
		}
		if s.GroupID == owner &&
			s.Pointer.Scope.L4 == ownerL4 &&
			(m.FinalizeOnEmpty || s.HasSingletonKey || s.TrackSingleton) {
			return true
		}
	}
	return false
}

func (t *Table) checkCommitLeaseColdAt(ackItem queue.ItemKey, ackGroupID [16]byte, succs []Mutation, maxValid uint64, aborted []EpochRange) error {
	var (
		zero16          [16]byte
		ackReleasesLock bool
		ackFreesRun     bool
		ackReleasedLK   singletonLockKey
	)
	if ackGroupID != zero16 && !t.runs.isTracked(ackGroupID) && t.coldRunBloomMayContain(ackGroupID) {
		ackMeta, hasAckRun, err := t.coldIdx.GetColdRun(ackGroupID, maxValid, aborted)
		if err != nil {
			if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
				return queue.ErrClosed
			}
			t.recordColdIdxErr(err)
			return err
		}
		if hasAckRun && ackMeta.NormalJobs == 1 {
			ackCounted := false
			for i := range ackMeta.Items {
				if ackMeta.Items[i].ItemIDHash == ackItem {
					ackCounted = true
					break
				}
			}
			if ackCounted && !coldRunCommitLeaseKeepsRunAlive(&ackMeta, succs) {
				if ackMeta.HasSingleton {
					ackReleasesLock = true
					ackReleasedLK = singletonLockKey{ScopeL4: ackMeta.Scope.L4, KeyHash: ackMeta.SingletonKey}
				}
				if !ackMeta.FinalizeOnEmpty && !ackMeta.Finalizing {
					ackFreesRun = true
				}
			}
		}
	}

	for i := range succs {
		s := &succs[i]
		if !s.HasSingletonKey {
			continue
		}
		lk := singletonLockKey{ScopeL4: s.Pointer.Scope.L4, KeyHash: s.SingletonKeyHash}
		if t.coldLockBloomMayContain(ColdSingletonLockKey{ScopeL4: lk.ScopeL4, KeyHash: lk.KeyHash}) {
			owner, hasOwner, err := t.coldIdx.GetColdSingletonLock(lk.ScopeL4, lk.KeyHash, maxValid, aborted)
			if err != nil {
				if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
					return queue.ErrClosed
				}
				t.recordColdIdxErr(err)
				return err
			}
			if hasOwner && owner != s.GroupID && !(ackReleasesLock && lk == ackReleasedLK && owner == ackGroupID) {
				return queue.ErrSingletonExists
			}
		}
		if !t.runs.isTracked(s.GroupID) && t.coldRunBloomMayContain(s.GroupID) {
			meta, hasRun, rErr := t.coldIdx.GetColdRun(s.GroupID, maxValid, aborted)
			if rErr != nil {
				if t.closed.Load() && errors.Is(rErr, ErrColdIndexClosed) {
					return queue.ErrClosed
				}
				t.recordColdIdxErr(rErr)
				return rErr
			}
			if hasRun {
				if !(ackFreesRun && s.GroupID == ackGroupID) && meta.Scope.L4 != lk.ScopeL4 {
					return queue.ErrInvalidArg
				}
				if !(ackReleasesLock && s.GroupID == ackGroupID) && meta.HasSingleton && meta.SingletonKey != lk.KeyHash {
					return queue.ErrSingletonExists
				}
			}
		}
	}
	return nil
}

// validateCommitLeaseWithCold validates successor singleton acquisitions in
// CommitLease across resident t.runs and ColdIndex ('l'/'t') strictly off locks.
func (t *Table) validateCommitLeaseWithCold(ackItem queue.ItemKey, ackGroupID [16]byte, succs []Mutation) error {
	hasAny := false
	for i := range succs {
		if succs[i].HasSingletonKey {
			hasAny = true
			break
		}
	}
	if !hasAny {
		return nil
	}
	if t.coldIdx == nil {
		return t.runs.ValidateCommitLease(ackItem, ackGroupID, succs)
	}
	for attempt := 0; attempt < maxRunOwnerSeqlockRetries; attempt++ {
		seq1 := t.runOwnerSeq.Load()
		if seq1&1 != 0 {
			runtime.Gosched()
			continue
		}
		if err := t.runs.ValidateCommitLease(ackItem, ackGroupID, succs); err != nil {
			if t.runOwnerSeq.Load() == seq1 {
				return err
			}
			continue
		}
		if t.evictedRunCount.Load() == 0 {
			if t.runOwnerSeq.Load() == seq1 {
				return nil
			}
			continue
		}
		maxValid, aborted := t.coldIdxReadState()
		checkErr := t.checkCommitLeaseColdAt(ackItem, ackGroupID, succs, maxValid, aborted)
		if t.runOwnerSeq.Load() == seq1 {
			return checkErr
		}
	}
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()
	if err := t.runs.ValidateCommitLease(ackItem, ackGroupID, succs); err != nil {
		return err
	}
	if t.evictedRunCount.Load() == 0 {
		return nil
	}
	maxValid, aborted := t.coldIdxReadState()
	return t.checkCommitLeaseColdAt(ackItem, ackGroupID, succs, maxValid, aborted)
}

func (t *Table) listAllColdRuns(maxValid uint64, aborted []EpochRange) ([]ColdRunMeta, error) {
	if t.coldIdx == nil {
		return nil, nil
	}
	var (
		out            []ColdRunMeta
		hasCursor      bool
		afterGID       [16]byte
		hasEpochCursor bool
		beforeEpoch    uint64
	)
	for {
		res, err := t.coldIdx.ListColdRunsAll(ColdRunListAllOptions{
			HasCursor:       hasCursor,
			AfterGroupID:    afterGID,
			HasEpochCursor:  hasEpochCursor,
			BeforeEpoch:     beforeEpoch,
			Limit:           256,
			MaxPhysicalKeys: MaxColdCancelPhysicalKeys,
		}, maxValid, aborted)
		if err != nil {
			t.recordColdIdxErr(err)
			return nil, err
		}
		out = append(out, res.Runs...)
		if !res.HasMore {
			break
		}
		hasCursor = res.HasNextCursor
		afterGID = res.NextAfterGroupID
		hasEpochCursor = res.HasNextEpochCursor
		beforeEpoch = res.NextBeforeEpoch
	}
	return out, nil
}

func (t *Table) listAllColdPendingFinalizes(maxValid uint64, aborted []EpochRange) ([]ColdPendingFinalize, error) {
	if t.coldIdx == nil {
		return nil, nil
	}
	var (
		out            []ColdPendingFinalize
		hasCursor      bool
		afterLSN       uint64
		afterGID       [16]byte
		hasEpochCursor bool
		beforeEpoch    uint64
	)
	for {
		res, err := t.coldIdx.ListColdPendingFinalizes(ColdPendingFinalizeListOptions{
			HasCursor:       hasCursor,
			AfterEnqueueLSN: afterLSN,
			AfterGroupID:    afterGID,
			HasEpochCursor:  hasEpochCursor,
			BeforeEpoch:     beforeEpoch,
			Limit:           256,
			MaxPhysicalKeys: MaxColdCancelPhysicalKeys,
		}, maxValid, aborted)
		if err != nil {
			t.recordColdIdxErr(err)
			return nil, err
		}
		out = append(out, res.Entries...)
		if !res.HasMore {
			break
		}
		hasCursor = res.HasNextCursor
		afterLSN = res.NextAfterEnqueueLSN
		afterGID = res.NextAfterGroupID
		hasEpochCursor = res.HasNextEpochCursor
		beforeEpoch = res.NextBeforeEpoch
	}
	return out, nil
}

// ============================================================================
// Off-cmu Apply Pre-Resolution (All 19 WAL Opcodes) & Bounded Wide Cancels
// ============================================================================

type applyColdRunNeeds struct {
	runGIDs            [][16]byte
	lockKeys           []ColdSingletonLockKey
	runItemKeys        []queue.ItemKey // 'u' lookups -> hydrate owner run
	hydratePendingKeys []queue.ItemKey // 'k' lookups -> hydrate 'f'/'k' + 't' into DRAM
	checkPendingKeys   []queue.ItemKey // 'k' lookups -> record presence in coldCache (no hydration)
	claimColdItemKeys  []queue.ItemKey // non-provisional OpClaim item keys -> inspect cold 'i' GroupID -> hydrate 't'
}

func (n *applyColdRunNeeds) isEmpty() bool {
	return len(n.runGIDs) == 0 &&
		len(n.lockKeys) == 0 &&
		len(n.runItemKeys) == 0 &&
		len(n.hydratePendingKeys) == 0 &&
		len(n.checkPendingKeys) == 0 &&
		len(n.claimColdItemKeys) == 0
}

// collectApplyColdRunNeedsLocked inspects muts under cmu (zero ColdIndex I/O)
// and collects every cold-run ('t'/'l'/'u') and cold-pending-finalize ('k')
// lookup required across all 19 WAL opcodes before applyRecordLockedFrom runs.
func (t *Table) collectApplyColdRunNeedsLocked(muts []Mutation) applyColdRunNeeds {
	if t.coldIdx == nil || len(muts) == 0 {
		return applyColdRunNeeds{}
	}
	hasEvictedRuns := t.evictedRunCount.Load() > 0
	hasEvictedPending := t.evictedPendingFinCount.Load() > 0
	if !hasEvictedRuns && !hasEvictedPending {
		return applyColdRunNeeds{}
	}

	var (
		needs            applyColdRunNeeds
		seenRun          map[[16]byte]struct{}
		seenLock         map[ColdSingletonLockKey]struct{}
		seenRunItem      map[queue.ItemKey]struct{}
		seenHydPending   map[queue.ItemKey]struct{}
		seenCheckPending map[queue.ItemKey]struct{}
		seenClaimCold    map[queue.ItemKey]struct{}
	)
	var zero16 [16]byte

	addRun := func(gid [16]byte) {
		if !hasEvictedRuns || gid == zero16 || t.runs.isTracked(gid) || !t.coldRunBloomMayContain(gid) {
			return
		}
		if seenRun == nil {
			seenRun = make(map[[16]byte]struct{}, len(muts))
		}
		if _, dup := seenRun[gid]; !dup {
			seenRun[gid] = struct{}{}
			needs.runGIDs = append(needs.runGIDs, gid)
		}
	}
	addLock := func(scopeL4, keyHash [16]byte) {
		if !hasEvictedRuns {
			return
		}
		if t.runs.hasResidentLock(singletonLockKey{ScopeL4: scopeL4, KeyHash: keyHash}) {
			return
		}
		lk := ColdSingletonLockKey{ScopeL4: scopeL4, KeyHash: keyHash}
		if !t.coldLockBloomMayContain(lk) {
			return
		}
		if seenLock == nil {
			seenLock = make(map[ColdSingletonLockKey]struct{}, 4)
		}
		if _, dup := seenLock[lk]; !dup {
			seenLock[lk] = struct{}{}
			needs.lockKeys = append(needs.lockKeys, lk)
		}
	}
	addRunItem := func(itemKey queue.ItemKey) {
		if !hasEvictedRuns || t.runs.hasResidentItem(itemKey) || !t.coldRunItemBloomMayContain(itemKey) {
			return
		}
		if seenRunItem == nil {
			seenRunItem = make(map[queue.ItemKey]struct{}, len(muts))
		}
		if _, dup := seenRunItem[itemKey]; !dup {
			seenRunItem[itemKey] = struct{}{}
			needs.runItemKeys = append(needs.runItemKeys, itemKey)
		}
	}
	addHydratePending := func(itemKey queue.ItemKey) {
		if !hasEvictedPending || t.pendingFinalizes.HasItemKey(itemKey) || !t.coldPendingFinBloomMayContain(itemKey) {
			return
		}
		if seenHydPending == nil {
			seenHydPending = make(map[queue.ItemKey]struct{}, 4)
		}
		if _, dup := seenHydPending[itemKey]; !dup {
			seenHydPending[itemKey] = struct{}{}
			needs.hydratePendingKeys = append(needs.hydratePendingKeys, itemKey)
		}
	}
	addCheckPending := func(itemKey queue.ItemKey) {
		if !hasEvictedPending || t.pendingFinalizes.HasItemKey(itemKey) || !t.coldPendingFinBloomMayContain(itemKey) {
			return
		}
		if seenCheckPending == nil {
			seenCheckPending = make(map[queue.ItemKey]struct{}, 4)
		}
		if _, dup := seenCheckPending[itemKey]; !dup {
			seenCheckPending[itemKey] = struct{}{}
			needs.checkPendingKeys = append(needs.checkPendingKeys, itemKey)
		}
	}
	addClaimColdItem := func(itemKey queue.ItemKey) {
		if !hasEvictedRuns || !t.coldItemBloomMayContain(itemKey) {
			return
		}
		if seenClaimCold == nil {
			seenClaimCold = make(map[queue.ItemKey]struct{}, 4)
		}
		if _, dup := seenClaimCold[itemKey]; !dup {
			seenClaimCold[itemKey] = struct{}{}
			needs.claimColdItemKeys = append(needs.claimColdItemKeys, itemKey)
		}
	}

	for i := range muts {
		m := &muts[i]
		switch m.Op {
		case OpEnqueue:
			addRun(m.GroupID)
			if m.HasSingletonKey {
				addLock(m.Pointer.Scope.L4, m.SingletonKeyHash)
			}

		case OpClaim:
			isFin := queue.IsFinalizePointer(m.Pointer) || m.Flags&queue.ItemFlagFinalize != 0
			if isFin {
				addHydratePending(m.ItemIDHash)
				gid := m.GroupID
				if gid == zero16 && len(m.ItemID) > 0 {
					if parsed, ok := queue.FinalizeGroupIDFromItemID(m.ItemID); ok {
						gid = parsed
					}
				}
				addRun(gid)
			} else {
				// Confirmed claim only touches t.runs when the item has
				// ItemFlagFinalizeOnEmpty (to opt its GroupID into FOE).
				// When the item is resident in hot/L0/in-transit, inspect its
				// exact Flags so non-FOE singleton runs remain evicted in ColdIndex
				// until AckLease/CommitLease.
				var resGID [16]byte
				var resFlags uint16
				var foundRes bool
				st := t.stripeOf(m.Pointer)
				st.mu.Lock()
				if ps := st.ptrs[m.Pointer]; ps != nil {
					if e, ok := ps.hw.GetByID(m.ItemIDHash); ok {
						resGID = e.GroupID
						resFlags = e.Flags
						foundRes = true
					}
				}
				st.mu.Unlock()
				if !foundRes {
					t.l0.WithEntry(m.ItemIDHash, func(ent l0Entry) {
						resGID = ent.Entry.GroupID
						resFlags = ent.Entry.Flags
						foundRes = true
					})
				}
				if !foundRes {
					t.trackerMu.Lock()
					if it, ok := t.inTransitCold[m.ItemIDHash]; ok {
						resGID = it.Item.GroupID
						resFlags = it.Item.Flags
						foundRes = true
					}
					t.trackerMu.Unlock()
				}
				if foundRes {
					if resFlags&queue.ItemFlagFinalizeOnEmpty != 0 {
						addRun(resGID)
					}
				} else {
					addRun(m.GroupID)
					t.trackerMu.Lock()
					if _, g, ok := t.tracker.GetByItem(m.ItemIDHash); ok {
						addRun(g)
					}
					t.trackerMu.Unlock()
					if t.coldItemCount.Load() > 0 {
						addClaimColdItem(m.ItemIDHash)
					}
				}
			}

		case OpAckLease:
			addRunItem(m.ItemIDHash)
			if cur, ok := t.inProg.Get(m.ItemIDHash); ok {
				addRun(cur.GroupID)
			}

		case OpUnclaim:
			// Unconditionally check 'u' because reinsertFromInProgLocked can
			// drop a canceled item and invoke runs.OnItemRemoved.
			addRunItem(m.ItemIDHash)
			if cur, ok := t.inProg.Get(m.ItemIDHash); ok {
				addRun(cur.GroupID)
			}

		case OpRequeue:
			// Unconditionally check 'u' to cover ConfirmedScavenge drop at
			// ScavengeDropLimit, pointer move OnItemMoved, and canceled drop.
			addRunItem(m.ItemIDHash)
			if cur, ok := t.inProg.Get(m.ItemIDHash); ok {
				addRun(cur.GroupID)
			}

		case OpCancelGroup:
			addRun(m.GroupID)

		case OpCancelItem:
			addRunItem(m.ItemIDHash)
			addCheckPending(m.ItemIDHash)

		case OpMutateItemByID:
			if m.MutateDelete {
				addRunItem(m.ItemIDHash)
				addCheckPending(m.ItemIDHash)
			} else {
				addHydratePending(m.ItemIDHash)
			}

		case OpReleaseSingleton:
			addLock(m.GroupScope, m.SingletonKeyHash)
			addRun(m.GroupID)

		case OpReconcileRun:
			addRun(m.GroupID)
			if m.GroupID != zero16 {
				addHydratePending(queue.FinalizeItemKey(m.GroupID))
			}
			if m.ReconcileKind == ReconcileKindAddMissing {
				for _, a := range decodeReconcileAdds(m.Payload) {
					addRunItem(a.Key)
				}
			}

		case OpCancelPointer, OpBulkCancel,
			OpParkBucket, OpUnparkBucket, OpSetScopePriority,
			OpPauseScope, OpUnpauseScope, OpTrackerDigest:
			// Wide cancels use bounded disk-to-disk streaming; scope/park/digest
			// opcodes require no cold-run hydration.
		}
	}
	return needs
}

// resolveAndHydrateApplyColdRunsUnderColdGateLocked resolves 'l', 'u', 'i',
// and 'k' references off-cmu under coldGateMu, hydrates all target evicted
// runs + pending finalizes into DRAM, and records any 'k' presence hits for
// CancelItem / MutateItemByID(Delete) in coldCache.
// caller locks coldGateMu (and must not own cmu).
func (t *Table) resolveAndHydrateApplyColdRunsUnderColdGateLocked(needs applyColdRunNeeds, coldCache *applyColdCache) error {
	if needs.isEmpty() || t.coldIdx == nil {
		return nil
	}
	maxValid, aborted := t.coldIdxReadState()
	var (
		runGIDs     [][16]byte
		pendingKeys []queue.ItemKey
	)
	runGIDs = append(runGIDs, needs.runGIDs...)
	pendingKeys = append(pendingKeys, needs.hydratePendingKeys...)

	for _, lk := range needs.lockKeys {
		owner, ok, err := t.coldIdx.GetColdSingletonLock(lk.ScopeL4, lk.KeyHash, maxValid, aborted)
		if err != nil {
			return t.wrapApplyColdIdxReadErr(err)
		}
		if ok {
			runGIDs = append(runGIDs, owner)
		}
	}
	for _, ik := range needs.runItemKeys {
		owner, ok, err := t.coldIdx.GetColdRunByItem(ik, maxValid, aborted)
		if err != nil {
			return t.wrapApplyColdIdxReadErr(err)
		}
		if ok {
			runGIDs = append(runGIDs, owner)
		}
	}
	for _, ik := range needs.claimColdItemKeys {
		if coldCache != nil {
			if v, ok := coldCache.items[ik]; ok && v.found {
				runGIDs = append(runGIDs, v.entry.GroupID)
				continue
			}
		}
		ent, _, ok, err := t.lookupLiveColdItemErrAt(ik, maxValid, aborted)
		if err != nil {
			return err
		}
		if ok {
			runGIDs = append(runGIDs, ent.GroupID)
		}
	}
	for _, fk := range needs.checkPendingKeys {
		_, ok, err := t.coldIdx.GetColdPendingFinalizeByItemKey(fk, maxValid, aborted)
		if err != nil {
			return t.wrapApplyColdIdxReadErr(err)
		}
		if ok && coldCache != nil {
			if coldCache.pendingFinKeys == nil {
				coldCache.pendingFinKeys = make(map[queue.ItemKey]struct{}, len(needs.checkPendingKeys))
			}
			coldCache.pendingFinKeys[fk] = struct{}{}
		}
	}

	if len(runGIDs) == 0 && len(pendingKeys) == 0 {
		return nil
	}
	if _, err := t.hydrateColdRunsUnderColdGateLocked(runGIDs, pendingKeys); err != nil {
		return t.wrapApplyColdIdxReadErr(err)
	}
	return nil
}

// probeApplyColdRunNeedsOffLock performs an optimistic read-only probe for
// cold-run/pending-finalize hits strictly OFF cmu and coldGateMu. If ANY
// hydration target is found (or checkPendingKeys hits), needsGate is true so
// drainCommittedLocked escalates to coldGateMu -> cmu.
func (t *Table) probeApplyColdRunNeedsOffLock(needs applyColdRunNeeds) (needsGate bool, pendingHits map[queue.ItemKey]struct{}, err error) {
	if needs.isEmpty() || t.coldIdx == nil {
		return false, nil, nil
	}
	maxValid, aborted := t.coldIdxReadState()
	for _, gid := range needs.runGIDs {
		if !t.coldRunBloomMayContain(gid) {
			continue
		}
		_, ok, rErr := t.coldIdx.GetColdRun(gid, maxValid, aborted)
		if rErr != nil {
			return false, nil, t.wrapApplyColdIdxReadErr(rErr)
		}
		if ok {
			return true, nil, nil
		}
	}
	for _, lk := range needs.lockKeys {
		if !t.coldLockBloomMayContain(lk) {
			continue
		}
		_, ok, rErr := t.coldIdx.GetColdSingletonLock(lk.ScopeL4, lk.KeyHash, maxValid, aborted)
		if rErr != nil {
			return false, nil, t.wrapApplyColdIdxReadErr(rErr)
		}
		if ok {
			return true, nil, nil
		}
	}
	for _, ik := range needs.runItemKeys {
		if !t.coldRunItemBloomMayContain(ik) {
			continue
		}
		_, ok, rErr := t.coldIdx.GetColdRunByItem(ik, maxValid, aborted)
		if rErr != nil {
			return false, nil, t.wrapApplyColdIdxReadErr(rErr)
		}
		if ok {
			return true, nil, nil
		}
	}
	for _, fk := range needs.hydratePendingKeys {
		if !t.coldPendingFinBloomMayContain(fk) {
			continue
		}
		_, ok, rErr := t.coldIdx.GetColdPendingFinalizeByItemKey(fk, maxValid, aborted)
		if rErr != nil {
			return false, nil, t.wrapApplyColdIdxReadErr(rErr)
		}
		if ok {
			return true, nil, nil
		}
	}
	for _, ik := range needs.claimColdItemKeys {
		if !t.coldItemBloomMayContain(ik) {
			continue
		}
		ent, _, ok, rErr := t.lookupLiveColdItemErrAt(ik, maxValid, aborted)
		if rErr != nil {
			return false, nil, rErr
		}
		if ok && t.coldRunBloomMayContain(ent.GroupID) {
			_, runOK, gErr := t.coldIdx.GetColdRun(ent.GroupID, maxValid, aborted)
			if gErr != nil {
				return false, nil, t.wrapApplyColdIdxReadErr(gErr)
			}
			if runOK {
				return true, nil, nil
			}
		}
	}
	for _, fk := range needs.checkPendingKeys {
		if !t.coldPendingFinBloomMayContain(fk) {
			continue
		}
		_, ok, rErr := t.coldIdx.GetColdPendingFinalizeByItemKey(fk, maxValid, aborted)
		if rErr != nil {
			return false, nil, t.wrapApplyColdIdxReadErr(rErr)
		}
		if ok {
			if pendingHits == nil {
				pendingHits = make(map[queue.ItemKey]struct{}, 2)
			}
			pendingHits[fk] = struct{}{}
		}
	}
	return false, pendingHits, nil
}

func (t *Table) wrapApplyColdIdxReadErr(err error) error {
	if err == nil {
		return nil
	}
	if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
		return queue.ErrClosed
	}
	if errors.Is(err, ErrColdIndexClosed) || errors.Is(err, queue.ErrClosed) || errors.Is(err, errTransientColdIdxRead) {
		return err
	}
	if isFatalColdStorageErr(err) {
		t.recordColdIdxFatalErr(err)
		return err
	}
	t.recordColdIdxErr(err)
	return fmt.Errorf("%w: %w", errTransientColdIdxRead, err)
}

func (t *Table) isWideColdCancelMutation(m *Mutation) bool {
	if t.coldIdx == nil || t.evictedRunCount.Load() == 0 {
		return false
	}
	switch m.Op {
	case OpCancelPointer:
		return !queue.IsFinalizePointer(m.Pointer)
	case OpBulkCancel:
		return true
	default:
		return false
	}
}

// executeWideColdCancelLocked executes one OpCancelPointer or OpBulkCancel
// mutation against evicted runs using a single staged epoch (excluded via
// stagedRunCancelEpoch across all chunks) with bounded disk-to-disk streaming,
// checking closed / applyQuiesceWaitersAtomic between every chunk, and
// atomically publishing the staged epoch together with the infallible resident
// cancel under odd/even runOwnerSeq.
//
// Caller locks cmu on entry and cmu is locked on return.
// Returns (quiesced=true, err=nil) when aborted cleanly between chunks for a
// waiting RestoreFromCheckpoint/Close/Truncate so drainCommittedLocked can
// re-attach the record and release applyDraining within 1 chunk's latency.
func (t *Table) executeWideColdCancelLocked(r *overlayRec, m *Mutation, resumeIdx int) (quiesced bool, err error) {
	cancelAtMS := m.NowMS
	if cancelAtMS <= 0 {
		cancelAtMS = t.lastAppliedNowMS.Load()
	}
	t.setPartialApplyLSNLocked(r.lsn)

	clearPartialIfFirst := func() {
		if resumeIdx == 0 {
			t.setPartialApplyLSNLocked(0)
		}
	}

	// Setup: acquire coldGateMu -> cmu to capture immutable baseView, allocate
	// unpublished stageEp, and register stagedRunCancelEpoch so coldIdxReadState
	// excludes stageEp even if unrelated pointer hydrations publish ep > stageEp.
	t.cmu.Unlock()
	t.coldGateMu.Lock()
	t.cmu.Lock()
	if t.closed.Load() {
		clearPartialIfFirst()
		t.coldGateMu.Unlock()
		return false, queue.ErrClosed
	}
	if t.applyQuiesceWaitersAtomic.Load() > 0 {
		clearPartialIfFirst()
		t.coldGateMu.Unlock()
		return true, nil
	}
	baseView := t.coldRunWriteViewLocked()
	stageEp := t.allocStagedEpochLocked()
	t.setStagedRunCancelEpochLocked(stageEp)
	t.cmu.Unlock()
	t.coldGateMu.Unlock()

	abortAndReacquireCMU := func(retQuiesced bool, retErr error) (bool, error) {
		t.coldGateMu.Lock()
		t.abortRunCancelEpochLocked(stageEp)
		t.cmu.Lock()
		clearPartialIfFirst()
		t.coldGateMu.Unlock()
		return retQuiesced, retErr
	}

	var (
		hasCursor               bool
		afterTS                 int64
		afterGID                [16]byte
		hasEpochCursor          bool
		beforeEpoch             uint64
		totalDelta              coldRunCancelDelta
		retiredDelKeys          ColdRunDeleteKeys
		retiredDelKeysOverflow  bool
		wideCancelMutatedCurKey     bool
		wideCancelMatchedKey        ColdPendingFinalizeKey
		wideCancelNewPendingFinKeys []queue.ItemKey
		ptrHash                     = m.Pointer.PointerHash()
	)

	// Bounded chunk loop strictly OFF cmu.
	for {
		if t.closed.Load() {
			return abortAndReacquireCMU(false, queue.ErrClosed)
		}
		if t.applyQuiesceWaitersAtomic.Load() > 0 {
			return abortAndReacquireCMU(true, nil)
		}

		t.coldGateMu.Lock()
		if t.closed.Load() {
			t.abortRunCancelEpochLocked(stageEp)
			t.cmu.Lock()
			clearPartialIfFirst()
			t.coldGateMu.Unlock()
			return false, queue.ErrClosed
		}
		if t.applyQuiesceWaitersAtomic.Load() > 0 {
			t.abortRunCancelEpochLocked(stageEp)
			t.cmu.Lock()
			clearPartialIfFirst()
			t.coldGateMu.Unlock()
			return true, nil
		}

		var (
			chunkGIDs [][16]byte
			hasMore   bool
			listErr   error
		)
		if m.Op == OpCancelPointer {
			res, lErr := t.coldIdx.ListColdRunsByPointer(ColdRunByPointerListOptions{
				PointerHash:     ptrHash,
				HasCursor:       hasCursor,
				AfterGroupID:    afterGID,
				HasEpochCursor:  hasEpochCursor,
				BeforeEpoch:     beforeEpoch,
				Limit:           MaxColdCancelBatch,
				MaxPhysicalKeys: MaxColdCancelPhysicalKeys,
			}, baseView.MaxValidEpoch, baseView.Aborted)
			listErr = lErr
			if lErr == nil {
				if len(res.Entries) > 0 {
					chunkGIDs = make([][16]byte, len(res.Entries))
					for i := range res.Entries {
						chunkGIDs[i] = res.Entries[i].GroupID
					}
				}
				hasCursor = res.HasNextCursor
				afterGID = res.NextAfterGroupID
				hasEpochCursor = res.HasNextEpochCursor
				beforeEpoch = res.NextBeforeEpoch
				hasMore = res.HasMore
			}
		} else {
			res, lErr := t.coldIdx.ListColdRunsByScopeTS(ColdRunByScopeTSListOptions{
				ScopeL4:         m.GroupScope,
				HasStartMS:      true,
				StartMS:         m.StartMS,
				HasEndMS:        true,
				EndMS:           m.EndMS,
				HasCursor:       hasCursor,
				AfterGroupTS:    afterTS,
				AfterGroupID:    afterGID,
				HasEpochCursor:  hasEpochCursor,
				BeforeEpoch:     beforeEpoch,
				Limit:           MaxColdCancelBatch,
				MaxPhysicalKeys: MaxColdCancelPhysicalKeys,
			}, baseView.MaxValidEpoch, baseView.Aborted)
			listErr = lErr
			if lErr == nil {
				if len(res.Entries) > 0 {
					chunkGIDs = make([][16]byte, len(res.Entries))
					for i := range res.Entries {
						chunkGIDs[i] = res.Entries[i].GroupID
					}
				}
				hasCursor = res.HasNextCursor
				afterTS = res.NextAfterGroupTS
				afterGID = res.NextAfterGroupID
				hasEpochCursor = res.HasNextEpochCursor
				beforeEpoch = res.NextBeforeEpoch
				hasMore = res.HasMore
			}
		}
		if listErr != nil {
			t.abortRunCancelEpochLocked(stageEp)
			t.cmu.Lock()
			clearPartialIfFirst()
			t.coldGateMu.Unlock()
			return false, t.wrapApplyColdIdxReadErr(listErr)
		}

		var batch ColdSpillBatch
		for _, gid := range chunkGIDs {
			old, ok, gErr := t.coldIdx.GetColdRun(gid, baseView.MaxValidEpoch, baseView.Aborted)
			if gErr != nil {
				t.abortRunCancelEpochLocked(stageEp)
				t.cmu.Lock()
				clearPartialIfFirst()
				t.coldGateMu.Unlock()
				return false, t.wrapApplyColdIdxReadErr(gErr)
			}
			if !ok || old.Finalizing {
				continue
			}

			var remaining []ColdRunItem
			if m.Op == OpCancelPointer {
				for _, it := range old.Items {
					if it.PointerHash != ptrHash {
						remaining = append(remaining, it)
					}
				}
			}
			if len(remaining) == len(old.Items) {
				continue
			}

			oldDigest := coldRunDigest(&old)
			removedCount := int64(len(old.Items) - len(remaining))

			switch {
			case len(remaining) > 0:
				next := old
				next.Items = remaining
				next.NormalJobs = uint32(len(remaining))
				batch.UpdateRuns = append(batch.UpdateRuns, ColdRunUpdate{
					ExpectedPriorEpoch: old.SpillEpoch,
					New:                next,
				})
				nextDigest := coldRunDigest(&next)
				totalDelta.DigestDelta.sub(oldDigest)
				totalDelta.DigestDelta.add(nextDigest)
				totalDelta.ItemDelta -= removedCount
				totalDelta.VersionWriteCount++

			case old.FinalizeOnEmpty:
				next := ColdRunMeta{
					GroupID:         old.GroupID,
					Scope:           old.Scope,
					FinalizeOnEmpty: true,
					Finalizing:      true,
					PendingFinalize: true,
					PendingFinLSN:   r.lsn,
					HasSingleton:    false,
					NormalJobs:      0,
				}
				pf := ColdPendingFinalize{
					EnqueueLSN: r.lsn,
					GroupID:    old.GroupID,
					Scope:      old.Scope,
					AtMS:       cancelAtMS,
				}
				batch.UpdateRuns = append(batch.UpdateRuns, ColdRunUpdate{
					ExpectedPriorEpoch: old.SpillEpoch,
					New:                next,
				})
				batch.PendingFinalizes = append(batch.PendingFinalizes, pf)
				wideCancelNewPendingFinKeys = append(wideCancelNewPendingFinKeys, queue.FinalizeItemKey(pf.GroupID))
				if t.coldPendingFinCursor.hasCursor &&
					t.coldPendingFinCursor.hasEpochCursor &&
					t.coldPendingFinCursor.afterEnqueueLSN == pf.EnqueueLSN &&
					t.coldPendingFinCursor.afterGroupID == pf.GroupID {
					wideCancelMutatedCurKey = true
					wideCancelMatchedKey = ColdPendingFinalizeKey{
						EnqueueLSN: pf.EnqueueLSN,
						GroupID:    pf.GroupID,
						ScopeL4:    pf.Scope.L4,
						AtMS:       pf.AtMS,
						HasAtMS:    true,
					}
				}
				nextDigest := coldRunDigest(&next)
				totalDelta.DigestDelta.sub(oldDigest)
				totalDelta.DigestDelta.add(nextDigest)
				totalDelta.ItemDelta -= removedCount
				totalDelta.UnfinalizedDelta--
				if old.HasSingleton {
					totalDelta.SingletonLockDelta--
				}
				totalDelta.PendingFinDelta++
				totalDelta.VersionWriteCount += 2

			default:
				batch.RetireRuns = append(batch.RetireRuns, old)
				totalDelta.DigestDelta.sub(oldDigest)
				totalDelta.RunDelta--
				totalDelta.ItemDelta -= removedCount
				if old.HasSingleton {
					totalDelta.SingletonLockDelta--
				}
				totalDelta.VersionWriteCount++
				if !retiredDelKeysOverflow {
					appendColdRunDeleteKeysForRun(&retiredDelKeys, &old)
					if coldRunDeleteKeysApproxBytes(&retiredDelKeys) > maxPendingRunIdxDeleteBytes {
						retiredDelKeys = ColdRunDeleteKeys{}
						retiredDelKeysOverflow = true
					}
				}
			}
		}

		if !batch.isEmpty() {
			batch.RunView = baseView
			if wErr := t.coldIdx.WriteSpillBatch(stageEp, batch); wErr != nil {
				t.abortRunCancelEpochLocked(stageEp)
				t.cmu.Lock()
				clearPartialIfFirst()
				t.coldGateMu.Unlock()
				return false, t.wrapApplyColdIdxReadErr(wErr)
			}
		}
		t.coldGateMu.Unlock()

		if !hasMore {
			break
		}
		if hook := t.wideCancelBetweenChunksHook; hook != nil {
			hook()
		}
	}

	// Atomic infallible commit: pre-check fallible tombstone capacity BEFORE
	// publishing stageEp so once stageEp publishes under odd/even runOwnerSeq,
	// the resident cancel cannot fail.
	t.coldGateMu.Lock()
	t.cmu.Lock()
	if t.closed.Load() {
		t.abortRunCancelEpochLocked(stageEp)
		clearPartialIfFirst()
		t.coldGateMu.Unlock()
		return false, queue.ErrClosed
	}
	if m.Op == OpCancelPointer {
		if capErr := t.tombstones.EnsurePointerCapacity(1); capErr != nil {
			t.abortRunCancelEpochLocked(stageEp)
			clearPartialIfFirst()
			t.coldGateMu.Unlock()
			return false, capErr
		}
	}

	// Update pending-finalize Bloom BEFORE publishing stageEp / incrementing count.
	t.coldPendingFinBloomAddKeys(wideCancelNewPendingFinKeys)
	runSeqEntered := t.beginRunOwnerSeqLocked()
	t.publishRunCancelEpochLocked(stageEp)
	t.runs.applyColdRunCancelDelta(totalDelta)
	t.evictedRunCount.Store(t.runs.evictedRunCountVal())
	if totalDelta.PendingFinDelta != 0 {
		if wideCancelMutatedCurKey {
			t.noteColdPendingFinKeyMutLocked(wideCancelMatchedKey)
		}
		t.evictedPendingFinCount.Add(totalDelta.PendingFinDelta)
	}
	if totalDelta.VersionWriteCount > 0 {
		t.coldRunVersionWriteSeq.Add(totalDelta.VersionWriteCount)
	}

	// Resident cancel is now infallible; keep runOwnerSeq odd across resident
	// cancel + tombstones so concurrent readers never observe a half-applied
	// evicted+resident wide cancel.
	var resErr error
	if m.Op == OpCancelPointer {
		resErr = t.applyCancelPointerLocked(r.lsn, m)
	} else {
		resErr = t.applyBulkCancelLocked(r.lsn, m)
	}
	t.endRunOwnerSeqLocked(runSeqEntered)
	if retiredDelKeysOverflow {
		t.coldRunVersionWriteSeq.Add(coldPtrVersionScrubThreshold)
	} else {
		t.recordPendingRunIdxDeletesLocked(stageEp, retiredDelKeys)
	}
	t.coldGateMu.Unlock()
	return false, resErr
}

// mergeRunTrackerSnapshots merges resident and evicted runs into one
// deterministically sorted RunTrackerSnapshotEntry slice.
func mergeRunTrackerSnapshots(resident []RunTrackerSnapshotEntry, evicted []ColdRunMeta) []RunTrackerSnapshotEntry {
	if len(evicted) == 0 {
		return resident
	}
	out := make([]RunTrackerSnapshotEntry, 0, len(resident)+len(evicted))
	seen := make(map[[16]byte]struct{}, len(resident)+len(evicted))
	for i := range resident {
		seen[resident[i].GroupID] = struct{}{}
		out = append(out, resident[i])
	}
	for i := range evicted {
		m := &evicted[i]
		if _, dup := seen[m.GroupID]; dup {
			continue
		}
		seen[m.GroupID] = struct{}{}
		var items []RunTrackerSnapshotItem
		if len(m.Items) > 0 {
			items = make([]RunTrackerSnapshotItem, len(m.Items))
			for j := range m.Items {
				items[j] = RunTrackerSnapshotItem{
					ItemIDHash:  m.Items[j].ItemIDHash,
					PointerHash: m.Items[j].PointerHash,
				}
			}
			sort.Slice(items, func(a, b int) bool {
				return bytes.Compare(items[a].ItemIDHash[:], items[b].ItemIDHash[:]) < 0
			})
		}
		out = append(out, RunTrackerSnapshotEntry{
			GroupID:                   m.GroupID,
			Scope:                     m.Scope,
			FinalizeOnEmpty:           m.FinalizeOnEmpty,
			Finalizing:                m.Finalizing,
			SawEnqueueWhileFinalizing: m.SawEnqueueWhileFinalizing,
			HasSingleton:              m.HasSingleton,
			SingletonKey:              m.SingletonKey,
			Items:                     items,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return bytes.Compare(out[i].GroupID[:], out[j].GroupID[:]) < 0
	})
	return out
}

// mergeSingletonSnapshots merges resident and evicted singleton lock entries
// into one deterministically sorted SingletonSnapshotEntry slice.
func mergeSingletonSnapshots(resident []SingletonSnapshotEntry, evicted []ColdRunMeta) []SingletonSnapshotEntry {
	if len(evicted) == 0 {
		return resident
	}
	out := make([]SingletonSnapshotEntry, 0, len(resident)+len(evicted))
	seen := make(map[singletonLockKey]struct{}, len(resident))
	for i := range resident {
		seen[singletonLockKey{ScopeL4: resident[i].ScopeL4, KeyHash: resident[i].KeyHash}] = struct{}{}
		out = append(out, resident[i])
	}
	for i := range evicted {
		m := &evicted[i]
		if !m.HasSingleton {
			continue
		}
		lk := singletonLockKey{ScopeL4: m.Scope.L4, KeyHash: m.SingletonKey}
		if _, dup := seen[lk]; dup {
			continue
		}
		seen[lk] = struct{}{}
		items := make([]SingletonSnapshotItem, len(m.Items))
		for j := range m.Items {
			items[j] = SingletonSnapshotItem{
				ItemIDHash:  m.Items[j].ItemIDHash,
				Scope:       m.Scope,
				PointerHash: m.Items[j].PointerHash,
			}
		}
		sort.Slice(items, func(a, b int) bool {
			return bytes.Compare(items[a].ItemIDHash[:], items[b].ItemIDHash[:]) < 0
		})
		out = append(out, SingletonSnapshotEntry{
			ScopeL4: m.Scope.L4,
			KeyHash: m.SingletonKey,
			GroupID: m.GroupID,
			Items:   items,
		})
	}
	if len(out) == 0 {
		return nil
	}
	sort.Slice(out, func(i, j int) bool {
		if c := bytes.Compare(out[i].ScopeL4[:], out[j].ScopeL4[:]); c != 0 {
			return c < 0
		}
		return bytes.Compare(out[i].KeyHash[:], out[j].KeyHash[:]) < 0
	})
	return out
}
