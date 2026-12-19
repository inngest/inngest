package engine

import (
	"context"
	"math"
	"sort"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// replaySpillPressureBytes returns the arena bytes that Shard.openAndRecover
// compares with its replay flush threshold.  the F reservation is left out,
// because those bytes are not allocated and no spill can free them.  a
// threshold that counted them could stay crossed for the whole replay, and
// replay would then persist and spill after every record.
func (t *Table) replaySpillPressureBytes() int64 {
	return t.arena.AllocatedBytes()
}

const (
	maxSpillCandidatesPerPass = 64
	maxSpillTailScanPerStripe = 4
)

type spillLRUCand struct {
	ptr queue.PointerKey
	seq uint64
}

func (t *Table) spillForArenaHeadroom() error {
	return t.spillForArenaHeadroomAtKHotForBytes(t.headroomSpillKHot(), queue.PointerKey{}, false, 0)
}

func (t *Table) spillForArenaHeadroomForBytes(minNeededBytes int64) error {
	return t.spillForArenaHeadroomAtKHotForBytes(t.headroomSpillKHot(), queue.PointerKey{}, false, minNeededBytes)
}

func (t *Table) headroomSpillKHot() int {
	kHot := t.minKHot
	if !t.allowZeroMinKHot && kHot < 1 {
		kHot = 1
	}
	return kHot
}

// spillForArenaHeadroomForApply can spill below MinKHot.  a follower with
// more resident pointers than the primary still needs room for the WAL record.
func (t *Table) spillForArenaHeadroomForApply(needed int64) error {
	before := t.arena.AvailableBytes()
	if err := t.spillForArenaHeadroomForBytes(needed); err != nil {
		return err
	}
	if avail := t.arena.AvailableBytes(); t.headroomSpillKHot() > 0 && (avail <= before || avail < needed) {
		return t.spillForArenaHeadroomAtKHotForBytes(0, queue.PointerKey{}, false, needed)
	}
	return nil
}

func (t *Table) spillForArenaHeadroomExcluding(exclude queue.PointerKey, hasExclude bool) error {
	return t.spillForArenaHeadroomAtKHotForBytes(t.headroomSpillKHot(), exclude, hasExclude, 0)
}

func (t *Table) spillForArenaHeadroomAtKHotForBytes(kHot int, exclude queue.PointerKey, hasExclude bool, minNeededBytes int64) error {
	persistedLSN := t.persistedCommitLSN.Load()
	if t.cold == nil || persistedLSN == 0 {
		return nil
	}

	maxBytes := t.arena.MaxBytes()
	availBefore := t.arena.AvailableBytes()
	var headroomTarget int64
	if maxBytes > 0 {
		headroomTarget = max(maxBytes/8, int64(arenaClassSizes[0]))
		if minNeededBytes > headroomTarget {
			headroomTarget = minNeededBytes
		}
		if headroomTarget > maxBytes {
			headroomTarget = maxBytes
		}
	}
	useHeadroomTarget := maxBytes > 0 && availBefore < headroomTarget
	headroomMet := func() bool {
		return useHeadroomTarget && t.arena.AvailableBytes() >= headroomTarget
	}

	collectLRUCands := func(skip map[queue.PointerKey]struct{}, perStripeLimit int) ([]spillLRUCand, []queue.PointerKey) {
		return t.collectHeadroomLRUCands(kHot, exclude, hasExclude, skip, perStripeLimit)
	}

	evictColdPtrs := func(evictPtrs []queue.PointerKey) {
		if kHot != 0 || !t.allowZeroMinKHot || !t.coldPtrEvictionEnabled || len(evictPtrs) == 0 {
			return
		}
		startGen := t.restoreGen.Load()
		t.coldGateMu.Lock()
		if !t.closed.Load() && t.restoreGen.Load() == startGen {
			for _, ptr := range evictPtrs {
				if _, evErr := t.tryEvictPointerUnderColdGateLocked(ptr); evErr != nil {
					t.recordColdIdxRetryErr(evErr)
				}
			}
		}
		t.coldGateMu.Unlock()
	}

	var firstErr error
	if maxBytes > 0 {
		tried := make(map[queue.PointerKey]struct{}, maxSpillCandidatesPerPass)
		activeCands, evictPtrs := collectLRUCands(nil, maxSpillTailScanPerStripe)
		batch := activeCands
		if len(batch) > maxSpillCandidatesPerPass {
			batch = batch[:maxSpillCandidatesPerPass]
		}
		for _, c := range batch {
			tried[c.ptr] = struct{}{}
			if err := t.spillPointerUpTo(c.ptr, kHot, persistedLSN); err != nil && firstErr == nil {
				firstErr = err
			}
			if headroomMet() {
				break
			}
		}
		if len(evictPtrs) > maxSpillCandidatesPerPass {
			evictPtrs = evictPtrs[:maxSpillCandidatesPerPass]
		}
		evictColdPtrs(evictPtrs)

		// a small spill can still leave the next allocation blocked.
		// use the headroom target for an unknown size outside pointer refill.
		avail := t.arena.AvailableBytes()
		needFallback := avail <= availBefore || avail < minNeededBytes ||
			(minNeededBytes == 0 && !hasExclude && useHeadroomTarget)
		if needFallback && !headroomMet() {
			remCands, remEvict := collectLRUCands(tried, 0)
			for _, c := range remCands {
				if err := t.spillPointerUpTo(c.ptr, kHot, persistedLSN); err != nil && firstErr == nil {
					firstErr = err
				}
				if headroomMet() {
					break
				}
				if !useHeadroomTarget && minNeededBytes <= 0 && t.arena.AvailableBytes() > availBefore {
					break
				}
			}
			evictColdPtrs(remEvict)
		}
	} else {
		tried := make(map[queue.PointerKey]struct{})
		for {
			activeCands, evictPtrs := collectLRUCands(tried, maxSpillTailScanPerStripe)
			if len(activeCands) == 0 && len(evictPtrs) == 0 {
				break
			}
			batch := activeCands
			if len(batch) > maxSpillCandidatesPerPass {
				batch = batch[:maxSpillCandidatesPerPass]
			}
			for _, c := range batch {
				tried[c.ptr] = struct{}{}
				if err := t.spillPointerUpTo(c.ptr, kHot, persistedLSN); err != nil && firstErr == nil {
					firstErr = err
				}
			}
			if len(evictPtrs) > 0 {
				if len(evictPtrs) > maxSpillCandidatesPerPass {
					evictPtrs = evictPtrs[:maxSpillCandidatesPerPass]
				}
				for _, ptr := range evictPtrs {
					tried[ptr] = struct{}{}
				}
				evictColdPtrs(evictPtrs)
			}
		}
	}

	if err := t.spillFutureUpTo(persistedLSN); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// tryEvictAfterSpillUnderColdGateLocked opportunistically evicts ptr after a
// cold spill reduced its HeadWindow to 0 items while cold items remain.
// Transient eviction errors are recorded non-fatally so spills never fail.
// Caller locks coldGateMu (off cmu and st.mu).
func (t *Table) tryEvictAfterSpillUnderColdGateLocked(ptr queue.PointerKey) {
	if !t.coldPtrEvictionEnabled || t.coldIdx == nil {
		return
	}
	st := t.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	canEvict := ps != nil && ps.hw.Len() == 0 && ps.coldCount > 0 && t.isPointerEvictableLocked(st, ps)
	st.mu.Unlock()
	if !canEvict {
		return
	}
	if _, evErr := t.tryEvictPointerUnderColdGateLocked(ptr); evErr != nil {
		t.recordColdIdxRetryErr(evErr)
	}
}

// maybeSpillPointer spills excess HeadWindow items (with EnqueueLSN <=
// persistedCommitLSN) into ColdQueueStore, enforcing both adaptive K_hot and
// the Priority Flood Guard (evicting tail > 2*K_hot to LanePriority when ahead
// of coldFloorMS, else LaneNormal). Cold I/O executes strictly OFF QueueStripe!
func (t *Table) maybeSpillPointer(ptr queue.PointerKey) {
	if t.cold == nil {
		return
	}
	persistedLSN := t.persistedCommitLSN.Load()
	if persistedLSN == 0 {
		return
	}
	kHot := t.AdaptiveKHot()
	// Fast path: skip coldGateMu/cmu entirely when HeadWindow is within K_hot.
	// Parked pointers spill aggressively to K_hot = 0.
	st := t.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	needSpill := ps != nil && ps.evictPinCount == 0 && ps.hw.Len() > effectivePointerKHotLocked(ps, kHot)
	st.mu.Unlock()
	if !needSpill {
		return
	}
	// Opportunistic spill must never block foreground Enqueue/CommitLease on a
	// background checkpoint WriteCheckpoint fsync.
	if !t.coldGateMu.TryLock() {
		return
	}
	defer t.coldGateMu.Unlock()
	t.drainPendingColdOpsUnderGateLocked()
	_ = t.spillPointerUpToLocked(ptr, kHot, persistedLSN)
}

// collectHeadroomLRUCands scans stripes in rotating cursor order (locking one
// stripe at a time, strictly off coldGateMu) and returns LRU-ordered spill
// candidates exceeding effective K_hot plus any evictable empty cold pointers.
func (t *Table) collectHeadroomLRUCands(
	kHot int,
	exclude queue.PointerKey,
	hasExclude bool,
	skip map[queue.PointerKey]struct{},
	perStripeLimit int,
) ([]spillLRUCand, []queue.PointerKey) {
	var activeCands []spillLRUCand
	var evictPtrs []queue.PointerKey
	startStripe := int(t.spillStripeCursor.Load()) % len(t.stripes)
	for offset := 0; offset < len(t.stripes); offset++ {
		st := &t.stripes[(startStripe+offset)%len(t.stripes)]
		st.mu.Lock()
		picked := 0
		for cur := st.lruTail; cur != nil; cur = cur.lruPrev {
			if (hasExclude && cur.ptr == exclude) || cur.evictPinCount > 0 {
				continue
			}
			if skip != nil {
				if _, seen := skip[cur.ptr]; seen {
					continue
				}
			}
			if cur.hw.Len() > effectivePointerKHotLocked(cur, kHot) {
				activeCands = append(activeCands, spillLRUCand{
					ptr: cur.ptr,
					seq: cur.lastAccessSeq,
				})
				picked++
				if perStripeLimit > 0 && picked >= perStripeLimit {
					break
				}
			} else if kHot == 0 && t.allowZeroMinKHot && t.coldPtrEvictionEnabled && cur.hw.Len() == 0 && t.isPointerEvictableLocked(st, cur) {
				evictPtrs = append(evictPtrs, cur.ptr)
			}
		}
		st.mu.Unlock()
	}
	t.spillStripeCursor.Add(1)
	sort.Slice(activeCands, func(i, j int) bool {
		return activeCands[i].seq < activeCands[j].seq
	})
	return activeCands, evictPtrs
}

func (t *Table) spillPointerUpToCount(ptr queue.PointerKey, kHot int, persistedLSN uint64, restoreGen uint64) (int, int64, error) {
	if t.cold == nil || persistedLSN == 0 || t.closed.Load() || t.restoreGen.Load() != restoreGen {
		return 0, 0, nil
	}
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()
	if t.closed.Load() || t.restoreGen.Load() != restoreGen {
		return 0, 0, nil
	}
	cur := t.persistedCommitLSN.Load()
	if cur == 0 {
		return 0, 0, nil
	}
	if persistedLSN == math.MaxUint64 {
		// Keep math.MaxUint64 unclamped so spillPointerUpToInternalLocked
		// samples the latest persistedCommitLSN AFTER locking st.mu.
		t.drainPendingColdOpsUnderGateLocked()
	} else {
		if cur < persistedLSN {
			persistedLSN = cur
		}
		t.drainPendingColdOpsUpToUnderGateLocked(persistedLSN)
	}
	var freedBytes int64
	n, err := t.spillPointerUpToInternalLocked(ptr, kHot, persistedLSN, false, false, 0, queue.ItemKey{}, false, &freedBytes)
	return n, freedBytes, err
}

func (t *Table) spillPointerUpTo(ptr queue.PointerKey, kHot int, persistedLSN uint64) error {
	return t.spillPointerUpToContext(context.Background(), ptr, kHot, persistedLSN)
}

func (t *Table) spillPointerUpToContext(ctx context.Context, ptr queue.PointerKey, kHot int, persistedLSN uint64) error {
	if t.cold == nil || persistedLSN == 0 {
		return nil
	}
	startGen := t.restoreGen.Load()
	if err := t.coldGateMu.LockContext(ctx); err != nil {
		return err
	}
	defer t.coldGateMu.Unlock()
	if t.closed.Load() || t.restoreGen.Load() != startGen {
		return nil
	}
	if cur := t.persistedCommitLSN.Load(); cur < persistedLSN {
		persistedLSN = cur
	}
	if persistedLSN == 0 {
		return nil
	}
	t.drainPendingColdOpsUpToUnderGateLocked(persistedLSN)
	return t.spillPointerUpToLocked(ptr, kHot, persistedLSN)
}

func (t *Table) spillPointerSelfTail(ptr queue.PointerKey, persistedLSN uint64, minAtMS int64, minID queue.ItemKey, hasMinID bool) (int, error) {
	if t.cold == nil || persistedLSN == 0 {
		return 0, nil
	}
	startGen := t.restoreGen.Load()
	t.coldGateMu.Lock()
	defer t.coldGateMu.Unlock()
	if t.closed.Load() || t.restoreGen.Load() != startGen {
		return 0, nil
	}
	if cur := t.persistedCommitLSN.Load(); cur < persistedLSN {
		persistedLSN = cur
	}
	if persistedLSN == 0 {
		return 0, nil
	}
	t.drainPendingColdOpsUpToUnderGateLocked(persistedLSN)
	return t.spillPointerUpToInternalLocked(ptr, 0, persistedLSN, true, true, minAtMS, minID, hasMinID, nil)
}

func (t *Table) spillPointerUpToLocked(ptr queue.PointerKey, kHot int, persistedLSN uint64) error {
	_, err := t.spillPointerUpToInternalLocked(ptr, kHot, persistedLSN, false, false, 0, queue.ItemKey{}, false, nil)
	return err
}

func (t *Table) spillPointerUpToInternalLocked(
	ptr queue.PointerKey,
	kHot int,
	persistedLSN uint64,
	allowPinned bool,
	selfTailOnly bool,
	tailMinAtMS int64,
	tailMinID queue.ItemKey,
	hasTailMinID bool,
	freedBytesOut *int64,
) (int, error) {
	if t.cold == nil || t.closed.Load() || persistedLSN == 0 || t.persistedCommitLSN.Load() == 0 {
		return 0, nil
	}
	// finalize jobs F stay in the arena.  their bytes come from the F
	// reservation, and a refill or a claim from cold allocates against the
	// full arena limit, so a spilled F could fail to come back.
	if queue.IsFinalizePointer(ptr) {
		return 0, nil
	}

	// Caller locks coldGateMu (QueueColdGate), which serializes with
	// SpillAndCheckpoint, RestoreFromCheckpoint, refillPointerFromCold, and
	// drainPendingColdOps. Run strictly OFF QueueCommit (t.cmu) and QueueStripe
	// during ColdQueueStore.AppendFIFO so foreground WAL commits never block on
	// cold disk I/O!

	st := t.stripeOf(ptr)
	st.mu.Lock()
	ps := st.ptrs[ptr]
	if ps == nil || (!allowPinned && ps.evictPinCount > 0) {
		st.mu.Unlock()
		return 0, nil
	}
	needHydrate := !ps.coldMetaLoaded
	st.mu.Unlock()
	if needHydrate {
		if _, err := t.hydratePointerUnderColdGateLocked(ptr); err != nil {
			return 0, err
		}
	}
	st.mu.Lock()
	ps = st.ptrs[ptr]
	if ps == nil || (!allowPinned && ps.evictPinCount > 0) {
		st.mu.Unlock()
		return 0, nil
	}
	// Sample persistedCommitLSN AFTER acquiring st.mu so an opportunistic
	// spill racing with a concurrent Enqueue (which raises persistedCommitLSN
	// before AdvanceCommit inserts into ps.hw under st.mu) never uses a stale
	// LSN that skips the newly inserted tail item and spills an earlier head
	// item instead.
	if cur := t.persistedCommitLSN.Load(); cur < persistedLSN {
		persistedLSN = cur
	}
	if persistedLSN == 0 {
		st.mu.Unlock()
		return 0, nil
	}
	hwLen := ps.hw.Len()
	var skipProv func(queue.ItemKey) bool
	if t.prov.Len() > 0 {
		skipProv = t.prov.Has
	}
	var evicted []hotEntry
	if selfTailOnly {
		if hwLen == 0 {
			st.mu.Unlock()
			return 0, nil
		}
		evicted = ps.hw.PopEvictableTailAfterFiltered(hwLen, persistedLSN, tailMinAtMS, tailMinID, hasTailMinID, skipProv, nil)
		if len(evicted) == 0 {
			st.mu.Unlock()
			return 0, nil
		}
	} else {
		// Parked pointers spill aggressively to K_hot = 0 to free hot Arena chunks.
		// For runnable pointers, the Priority Flood Guard keeps earlier items
		// (AtMS < coldFloorMS or AtMS < coldTailMaxAtMS) in HeadWindow up to 2*kHot
		// before overflowing to LanePriority so NormalColdFIFO stays monotonic.
		limit := effectivePointerKHotLocked(ps, kHot)
		// Volatile provisional reservations stay pinned in ps.hw and cannot be
		// spilled. For active unparked pointers with limit > 0, measure excess
		// above limit unreserved items so pipelined provisional batches do not
		// thrash cold spill/refill.
		if limit > 0 && !ps.parked {
			limit += int(t.volatileProvCountLocked(ps))
		}
		if !ps.parked && ps.coldCount > ps.coldWheelCount && hwLen > limit && hwLen <= 2*limit {
			if maxEnt, ok := ps.hw.PeekMax(); ok &&
				((ps.hw.coldFloorMS != coldqueue.EmptyWatermarkMS && maxEnt.AtMS < ps.hw.coldFloorMS) ||
					(ps.hw.coldTailMaxAtMS != emptyColdTailMaxMS && maxEnt.AtMS < ps.hw.coldTailMaxAtMS)) {
				limit = 2 * limit
			}
		}
		if hwLen <= limit {
			canEvict := limit == 0 && hwLen == 0 && ps.coldCount > 0 && t.isPointerEvictableLocked(st, ps)
			st.mu.Unlock()
			if canEvict {
				if _, evErr := t.tryEvictPointerUnderColdGateLocked(ptr); evErr != nil {
					t.recordColdIdxRetryErr(evErr)
				}
			}
			return 0, nil
		}
		excess := hwLen - limit
		evicted = ps.hw.PopEvictableTailFiltered(excess, persistedLSN, skipProv, nil)
		if len(evicted) == 0 {
			st.mu.Unlock()
			return 0, nil
		}
	}
	coldFloor := ps.hw.coldFloorMS
	hadCold := ps.coldCount > ps.coldWheelCount
	parked := ps.parked
	curTier := ps.coldStorageTier
	curShallowBytes := ps.shallowFIFOBytes

	// PopEvictableTail returns entries in descending (AtMS, ItemIDHash) order;
	// reverse in place into ascending order so NormalColdFIFO receives strictly
	// non-decreasing AtMS without falsely routing monotonic batches to LanePriority.
	for i, j := 0, len(evicted)-1; i < j; i, j = i+1, j-1 {
		evicted[i], evicted[j] = evicted[j], evicted[i]
	}

	type spillCand struct {
		entry hotEntry
		ci    coldqueue.ColdItem
	}
	cands := make([]spillCand, 0, len(evicted))
	for _, e := range evicted {
		idB, ckB, plB, err := t.arena.ReadPackedItemCopy(e.ArenaHandle, e.EncodedLen)
		if err != nil {
			// Put back on error.
			ps.hw.Insert(e)
			continue
		}
		cands = append(cands, spillCand{
			entry: e,
			ci: coldqueue.ColdItem{
				ItemIDHash:          e.ItemIDHash,
				GroupID:             e.GroupID,
				PointerHash:         ptr.PointerHash(),
				AtMS:                e.AtMS,
				EnqueueLSN:          e.EnqueueLSN,
				LastMutLSN:          e.mutLSN(),
				Flags:               e.Flags,
				Attempt:             e.Attempt,
				ScavengeCount:       e.ScavengeCount,
				ProvisionalExpiries: e.ProvisionalExpiries,
				ItemID:              idB,
				ConstraintKeys:      ckB,
				Payload:             plB,
			},
		})
	}

	// Atomically remove live spilled items from GroupJobTracker and stage them
	// in inTransitCold (FromSpill=true) under QueueStripe -> QueueTracker before
	// releasing QueueStripe. Any item already removed from tracker by a
	// concurrent Cancel*/MutateDelete is dropped immediately without spilling to
	// cold so a deleted/canceled item can NEVER be resurrected.
	var prioItems, normItems []coldqueue.ColdItem
	var prioHandles, normHandles []ArenaHandle
	var droppedHandles []ArenaHandle
	var prioBytes, normBytes, droppedBytes int64
	var dropEvents []queue.ReadyEvent
	if len(cands) > 0 {
		t.trackerMu.Lock()
		for i := range cands {
			e := cands[i].entry
			ci := cands[i].ci
			chunkBytes := arenaChunkBytes(int(e.EncodedLen))
			if _, _, found := t.tracker.RemoveItem(e.ItemIDHash); !found {
				droppedHandles = append(droppedHandles, e.ArenaHandle)
				droppedBytes += chunkBytes
				t.hotItemCount.Add(-1)
				t.backlogSize.Add(-1)
				continue
			}
			// Route to LanePriority whenever appending to NormalColdFIFO would
			// violate non-decreasing AtMS order (e.AtMS < coldFloor, < coldTailMaxAtMS,
			// or < normPoppedMaxAtMS).
			routePriority := (coldFloor != coldqueue.EmptyWatermarkMS && e.AtMS < coldFloor) ||
				(hadCold && ps.hw.coldTailMaxAtMS != emptyColdTailMaxMS && e.AtMS < ps.hw.coldTailMaxAtMS) ||
				(hadCold && ps.normPoppedMaxAtMS != emptyColdTailMaxMS && e.AtMS < ps.normPoppedMaxAtMS)
			if routePriority {
				prioItems = append(prioItems, ci)
				prioHandles = append(prioHandles, e.ArenaHandle)
				prioBytes += chunkBytes
			} else {
				normItems = append(normItems, ci)
				normHandles = append(normHandles, e.ArenaHandle)
				normBytes += chunkBytes
				if e.AtMS > ps.hw.coldTailMaxAtMS {
					ps.hw.coldTailMaxAtMS = e.AtMS
				}
			}
			t.hotItemCount.Add(-1)
			ps.coldCount++
			ps.stateRev++
			hadCold = true
			t.coldItemCount.Add(1)
			if e.AtMS < ps.hw.coldFloorMS {
				ps.hw.coldFloorMS = e.AtMS
			}
			t.putInTransitColdLocked(ci.ItemIDHash, inTransitColdItem{
				Pointer:   ptr,
				Item:      ci,
				FromSpill: true,
			})
		}
		t.trackerMu.Unlock()
	}
	if len(droppedHandles) > 0 {
		t.updatePointerReadinessLocked(ps, &dropEvents)
		t.maybePrunePointerLocked(st, ps)
	}
	// Pin tombstone GC before releasing st.mu whenever this spill may write to
	// Pebble 'q' so concurrent GCTombstones cannot drop a tombstone applied
	// while the spilled items are in-flight before shallowTombSafeLSN is set.
	shallowSpillPinned := false
	if (len(prioItems) > 0 || len(normItems) > 0) && t.shallowColdEnabled && curTier != ColdStorageTierODirect {
		t.shallowSpillInFlight.Add(1)
		shallowSpillPinned = true
	}
	st.mu.Unlock()
	if shallowSpillPinned {
		defer t.shallowSpillInFlight.Add(-1)
	}

	for _, h := range droppedHandles {
		_ = t.arena.Free(h)
	}
	if freedBytesOut != nil {
		*freedBytesOut += droppedBytes
	}
	t.emitEvents(dropEvents)
	if len(prioItems) == 0 && len(normItems) == 0 {
		return 0, nil
	}
	t.hasEverSpilled.Store(true)

	// Perform ColdQueueStore.AppendFIFO strictly OFF QueueStripe!
	ptrHash := ptr.PointerHash()
	rollbackLane := func(items []coldqueue.ColdItem, handles []ArenaHandle) {
		if len(items) == 0 {
			return
		}
		// Re-insert ONLY still-live, non-tombstoned items into HeadWindow on
		// cold error/panic (never resurrecting a canceled or pruned pointer/item).
		var events []queue.ReadyEvent
		st.mu.Lock()
		var ps2 *pointerState
		t.trackerMu.Lock()
		_ = t.tracker.EnsureCapacity(len(items))
		for i, ci := range items {
			if it, ok := t.inTransitCold[ci.ItemIDHash]; ok && it.FromSpill {
				t.deleteInTransitColdLocked(ci.ItemIDHash)
			}
			mutLSN := coldItemMutLSN(&ci)
			dead := t.tombstones.IsColdItemDead(ptr.Scope.L4, ptrHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, mutLSN) ||
				t.tracker.HasItem(ci.ItemIDHash)
			if dead {
				if psCur := st.ptrs[ptr]; psCur != nil {
					t.decPointerColdCountLocked(psCur, 1, 0, true)
					ps2 = psCur
				}
				_ = t.arena.Free(handles[i])
				continue
			}
			if ps2 == nil {
				ps2 = t.getOrCreatePointerLocked(st, ptr)
			}
			if ps2.hw.Insert(hotEntry{
				AtMS:                ci.AtMS,
				ItemIDHash:          ci.ItemIDHash,
				GroupID:             ci.GroupID,
				EnqueueLSN:          ci.EnqueueLSN,
				LastMutLSN:          mutLSN,
				Flags:               ci.Flags,
				Attempt:             ci.Attempt,
				ScavengeCount:       ci.ScavengeCount,
				ProvisionalExpiries: ci.ProvisionalExpiries,
				ArenaHandle:         handles[i],
				EncodedLen:          uint32(packedItemHeaderLen + len(ci.ItemID) + len(ci.ConstraintKeys) + len(ci.Payload)),
			}) {
				t.decPointerColdCountLocked(ps2, 1, 0, false)
				t.hotItemCount.Add(1)
				_ = t.tracker.Upsert(ci.GroupID, JobRef{
					ItemIDHash:  ci.ItemIDHash,
					PointerHash: ptrHash,
					AtMS:        ci.AtMS,
					EnqueueLSN:  ci.EnqueueLSN,
					LastMutLSN:  mutLSN,
					StateFlags:  jobFlagInHot,
				})
			} else {
				t.decPointerColdCountLocked(ps2, 1, 0, true)
				_ = t.arena.Free(handles[i])
			}
		}
		t.trackerMu.Unlock()
		if ps2 != nil {
			t.updatePointerReadinessLocked(ps2, &events)
			t.maybePrunePointerLocked(st, ps2)
		}
		st.mu.Unlock()
		t.emitEvents(events)
	}
	cleanupAppendedLane := func(items []coldqueue.ColdItem, handles []ArenaHandle, laneBytes int64) {
		if len(items) == 0 {
			return
		}
		t.trackerMu.Lock()
		for i := range items {
			if it, ok := t.inTransitCold[items[i].ItemIDHash]; ok && it.FromSpill {
				t.deleteInTransitColdLocked(items[i].ItemIDHash)
			}
		}
		t.trackerMu.Unlock()
		// Bump coldSpillSeq strictly AFTER removing items from inTransitCold so
		// an apply preflight that observed inTransit==true before cleanup sees
		// coldSpillSeq change if apply subsequently misses inTransitCold.
		t.coldSpillSeq.Add(1)
		for _, h := range handles {
			_ = t.arena.Free(h)
		}
		if freedBytesOut != nil {
			*freedBytesOut += laneBytes
		}
	}

	prioAppended := false
	prioDone := len(prioItems) == 0
	normAppended := false
	normDone := len(normItems) == 0
	defer func() {
		if !prioDone {
			if prioAppended {
				cleanupAppendedLane(prioItems, prioHandles, prioBytes)
			} else {
				rollbackLane(prioItems, prioHandles)
			}
		}
		if !normDone {
			if normAppended {
				cleanupAppendedLane(normItems, normHandles, normBytes)
			} else {
				rollbackLane(normItems, normHandles)
			}
		}
	}()

	// Two-Tier Cold FIFO routing (strictly OFF QueueStripe, under coldGateMu):
	//   1. Shallow spill (< ShallowColdMaxBytes, ODirect FIFO empty): write
	//      'i'/'g' + 'q' atomically in ColdIndex with zero ODirect FIFO blocks.
	//   2. Atomic tier promotion (previously Pebble 'q', now >= ShallowColdMaxBytes):
	//      promote live 'q' items + new batch together into ODirect LaneNormal
	//      and retire old 'q' keys atomically.
	//   3. Direct-to-ODirect whale bypass (already ODirect, or first batch >=
	//      ShallowColdMaxBytes, or shallow cold FIFO disabled): append straight
	//      to ODirectFIFOWheelStore with zero Pebble 'q' writes.
	markDeadDirtyIfNeeded := func(items []coldqueue.ColdItem) {
		for i := range items {
			ci := &items[i]
			if t.tombstones.IsColdItemDead(ptr.Scope.L4, ptrHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(ci)) {
				st.mu.Lock()
				st.markColdDirtyLocked(ptrHash)
				st.mu.Unlock()
				return
			}
		}
	}

	if t.coldIdx != nil && curTier != ColdStorageTierODirect {
		batchBytes := shallowBatchBytes(prioItems, normItems)
		canStayShallow := t.shallowColdEnabled &&
			((curTier == ColdStorageTierNone && batchBytes < t.shallowColdMaxBytes && t.odirectFIFOEmptyLocked(ptrHash)) ||
				(curTier == ColdStorageTierPebble && curShallowBytes+batchBytes < t.shallowColdMaxBytes))
		if canStayShallow {
			allItems := make([]coldqueue.ColdItem, 0, len(prioItems)+len(normItems))
			allItems = append(allItems, prioItems...)
			allItems = append(allItems, normItems...)
			wRes, wErr := t.writeShallowSpillUnderColdGateLocked(ptrHash, allItems, curTier == ColdStorageTierPebble)
			if wErr != nil {
				rollbackLane(prioItems, prioHandles)
				rollbackLane(normItems, normHandles)
				prioDone = true
				normDone = true
				return 0, wErr
			}
			prioAppended = true
			normAppended = true
			var shadowEvents []queue.ReadyEvent
			st.mu.Lock()
			if psCur := st.ptrs[ptr]; psCur != nil {
				if wRes.shadowedCount > 0 {
					t.decPointerColdCountLocked(psCur, wRes.shadowedCount, 0, true)
				}
				if psCur.coldFIFOCount() > 0 {
					psCur.setColdStorageTierLocked(t, ColdStorageTierPebble)
					psCur.shallowFIFOBytes = max(int64(0), psCur.shallowFIFOBytes-wRes.shadowedBytes) + wRes.addedBytes
					psCur.noteShallowWriteLocked(wRes.minMutLSN)
					psCur.stateRev++
				}
				if wRes.shadowedCount > 0 {
					t.updatePointerReadinessLocked(psCur, &shadowEvents)
					t.maybePrunePointerLocked(st, psCur)
				}
			}
			st.mu.Unlock()
			t.emitEvents(shadowEvents)
			cleanupAppendedLane(prioItems, prioHandles, prioBytes)
			cleanupAppendedLane(normItems, normHandles, normBytes)
			prioDone = true
			normDone = true
			markDeadDirtyIfNeeded(allItems)
			if !selfTailOnly {
				t.tryEvictAfterSpillUnderColdGateLocked(ptr)
			}
			return len(allItems), nil
		}
		if curTier == ColdStorageTierPebble {
			allItems := make([]coldqueue.ColdItem, 0, len(prioItems)+len(normItems))
			allItems = append(allItems, prioItems...)
			allItems = append(allItems, normItems...)
			pRes, pErr := t.promoteShallowAndAppendODirectUnderColdGateLocked(ptr, parked, allItems)
			if pErr != nil {
				if pRes.appendedODirect {
					prioAppended = true
					normAppended = true
					st.mu.Lock()
					if psCur := st.ptrs[ptr]; psCur != nil {
						if pRes.deadSkipped > 0 {
							t.decPointerColdCountLocked(psCur, pRes.deadSkipped, 0, true)
						}
						if psCur.coldFIFOCount() > 0 {
							psCur.setColdStorageTierLocked(t, ColdStorageTierODirect)
							psCur.shallowFIFOBytes = 0
							psCur.shallowTombSafeLSN = 0
							psCur.normPoppedMaxAtMS = emptyColdTailMaxMS
							psCur.stateRev++
						}
					}
					st.mu.Unlock()
					cleanupAppendedLane(prioItems, prioHandles, prioBytes)
					cleanupAppendedLane(normItems, normHandles, normBytes)
				} else {
					rollbackLane(prioItems, prioHandles)
					rollbackLane(normItems, normHandles)
				}
				prioDone = true
				normDone = true
				return 0, pErr
			}
			prioAppended = true
			normAppended = true
			var promoEvents []queue.ReadyEvent
			st.mu.Lock()
			if psCur := st.ptrs[ptr]; psCur != nil {
				if pRes.deadSkipped > 0 {
					t.decPointerColdCountLocked(psCur, pRes.deadSkipped, 0, true)
				}
				if psCur.coldFIFOCount() > 0 {
					psCur.setColdStorageTierLocked(t, ColdStorageTierODirect)
					psCur.shallowFIFOBytes = 0
					psCur.shallowTombSafeLSN = 0
					if pRes.minAtMS != coldqueue.EmptyWatermarkMS {
						psCur.hw.coldFloorMS = pRes.minAtMS
					}
					if pRes.maxAtMS != emptyColdTailMaxMS {
						psCur.hw.coldTailMaxAtMS = pRes.maxAtMS
					}
					psCur.normPoppedMaxAtMS = emptyColdTailMaxMS
					psCur.stateRev++
				}
				t.updatePointerReadinessLocked(psCur, &promoEvents)
				t.maybePrunePointerLocked(st, psCur)
			}
			st.mu.Unlock()
			t.emitEvents(promoEvents)
			cleanupAppendedLane(prioItems, prioHandles, prioBytes)
			cleanupAppendedLane(normItems, normHandles, normBytes)
			prioDone = true
			normDone = true
			markDeadDirtyIfNeeded(allItems)
			if !selfTailOnly {
				t.tryEvictAfterSpillUnderColdGateLocked(ptr)
			}
			return len(allItems), nil
		}
	}

	appendLane := func(lane coldqueue.LaneID, items []coldqueue.ColdItem, handles []ArenaHandle, laneBytes int64, appendedFlag, doneFlag *bool) error {
		if len(items) == 0 {
			*doneFlag = true
			return nil
		}
		hints, err := t.cold.AppendFIFO(t.vshard, ptrHash, lane, parked, items)
		if err != nil {
			t.recordColdFatalErr(err)
			rollbackLane(items, handles)
			*doneFlag = true
			return err
		}
		*appendedFlag = true
		st.mu.Lock()
		if psCur := st.ptrs[ptr]; psCur != nil && psCur.coldFIFOCount() > 0 {
			psCur.setColdStorageTierLocked(t, ColdStorageTierODirect)
			psCur.shallowFIFOBytes = 0
			psCur.shallowTombSafeLSN = 0
			psCur.stateRev++
		}
		st.mu.Unlock()
		if t.coldIdx != nil {
			entries := make([]ColdIndexEntry, len(items))
			for i := range items {
				ci := &items[i]
				var hint coldqueue.ColdLocHint
				if i < len(hints) {
					hint = hints[i]
				}
				entries[i] = ColdIndexEntry{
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
			// Update Bloom BEFORE PutBatch / coldSpillSeq so concurrent runApplier
			// never observes the item in cold without its Bloom bit set.
			t.coldItemBloomAddEntries(entries)
			if putErr := t.coldIdx.PutBatch(t.currentSpillEpoch.Load(), entries); putErr != nil {
				t.recordColdIdxFatalErr(putErr)
			} else {
				t.coldSpillSeq.Add(1)
			}
		}
		cleanupAppendedLane(items, handles, laneBytes)
		*doneFlag = true
		markDeadDirtyIfNeeded(items)
		return nil
	}

	var firstErr error
	spilled := 0
	if err := appendLane(coldqueue.LanePriority, prioItems, prioHandles, prioBytes, &prioAppended, &prioDone); err != nil {
		if firstErr == nil {
			firstErr = err
		}
	} else {
		spilled += len(prioItems)
	}
	if err := appendLane(coldqueue.LaneNormal, normItems, normHandles, normBytes, &normAppended, &normDone); err != nil {
		if firstErr == nil {
			firstErr = err
		}
	} else {
		spilled += len(normItems)
	}
	if firstErr == nil && !selfTailOnly {
		t.tryEvictAfterSpillUnderColdGateLocked(ptr)
	}
	return spilled, firstErr
}

// refillPointerFromCold pops from ColdQueueStore (merge-popping min(Lane0, Lane1))
// strictly OFF QueueStripe and QueueOrder locks, tracking detached items in
// inTransitCold across queue.pop.after_detach so concurrent Cancel and
// SpillAndCheckpoint never lose items or double-decrement BacklogSize.
//
// If a popped batch is 100% canceled/skipped by tombstones, refill loops
// (bounded) until valid items are loaded or ColdEmpty == true. If the arena
// fills during refill, uninserted items are cleanly preserved (re-appended to
// LanePriority or retained in inTransitCold) with zero item loss.
func (t *Table) refillPointerFromCold(ctx context.Context, ptr queue.PointerKey, kHot, minNeed int) error {
	return t.refillPointerFromColdOpts(ctx, ptr, kHot, minNeed, false)
}

// maxDualLanePopCalls limits the PopFIFO calls in one coldGateMu lock when a
// refill pops from both cold lanes.  without it, a long run of canceled items
// keeps coldGateMu locked, and checkpoints and other refills wait for the run.
const maxDualLanePopCalls = 64

func (t *Table) refillPointerFromColdOpts(ctx context.Context, ptr queue.PointerKey, kHot, minNeed int, strictOrder bool) error {
	if t.cold == nil {
		return nil
	}
	restoreGen := t.restoreGen.Load()
	ptrHash := ptr.PointerHash()

	// Hydrate and pin ptr in DRAM so concurrent eviction or spilling cannot
	// race refillPointerFromCold while unlocked PopFIFO/insertBatch run.
	st := t.stripeOf(ptr)
	if t.coldIdx != nil || t.cold != nil {
		_, unpin, pinErr := t.pinResidentPointer(ptr, restoreGen)
		if pinErr != nil {
			return pinErr
		}
		if unpin != nil {
			defer unpin()
		}
	}

	st.mu.Lock()
	ps := st.ptrs[ptr]
	if ps == nil || (ps.coldCount <= ps.coldWheelCount && ps.inTransitCount <= 0) {
		st.mu.Unlock()
		return nil
	}
	strictOrder = strictOrder || ps.sequential
	need := kHot - int(t.unreservedHotLenLocked(ps))
	if need < minNeed {
		need = minNeed
	}
	if need <= 0 {
		need = 1
	}
	parked := ps.parked
	hwLen := ps.hw.Len()
	coldFloor := ps.hw.coldFloorMS
	hasColdFIFO := ps.coldCount > ps.coldWheelCount
	st.mu.Unlock()

	// Ensure off-heap Arena headroom before popping from cold by spilling OTHER
	// pointers first, then (if Arena is still tight) spilling ptr's own newer
	// persisted hot tail strictly after the cold floor while evictPinCount
	// keeps ptr resident.
	if t.arena.MaxBytes() > 0 {
		minHeadroom := int64(min(need, 16)) * int64(arenaClassSizes[0])
		if t.arena.AvailableBytes() < minHeadroom {
			_ = t.spillForArenaHeadroomExcluding(ptr, true)
			if t.arena.AvailableBytes() < int64(arenaClassSizes[0]) && hwLen > 0 {
				targetFloor := coldFloor
				if targetFloor == coldqueue.EmptyWatermarkMS && hasColdFIFO {
					wm0 := t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LanePriority)
					wm1 := t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LaneNormal)
					targetFloor = min(wm0, wm1)
				}
				if targetFloor != coldqueue.EmptyWatermarkMS {
					_, _ = t.spillPointerSelfTail(ptr, t.persistedCommitLSN.Load(), targetFloor, queue.ItemKey{}, false)
				}
			}
		}
	}

	minUninsertedItem := func(items []coldqueue.ColdItem) (coldqueue.ColdItem, bool) {
		if len(items) == 0 {
			return coldqueue.ColdItem{}, false
		}
		best := items[0]
		for i := 1; i < len(items); i++ {
			ci := items[i]
			if ci.AtMS < best.AtMS || (ci.AtMS == best.AtMS && ci.ItemIDHash.Less(best.ItemIDHash)) {
				best = ci
			}
		}
		return best, true
	}

	isBlockedByArenaLocked := func(psCur *pointerState, inserted int, unins []coldqueue.ColdItem) bool {
		if psCur == nil {
			return false
		}
		head, hasHead := t.peekMinUnreservedLocked(psCur)
		if !hasHead {
			return inserted == 0
		}
		if !strictOrder {
			return false
		}
		if psCur.inTransitCount > 0 {
			return true
		}
		if psCur.coldCount > psCur.coldWheelCount && psCur.hw.coldFloorMS != coldqueue.EmptyWatermarkMS {
			if psCur.hw.coldFloorMS < head.AtMS {
				return true
			}
			if psCur.hw.coldFloorMS == head.AtMS {
				if best, ok := minUninsertedItem(unins); ok &&
					(best.AtMS < head.AtMS || (best.AtMS == head.AtMS && best.ItemIDHash.Less(head.ItemIDHash))) {
					return true
				}
			}
		}
		return false
	}

	insertedTotal := 0

	// Helper that inserts items registered in inTransitCold into HeadWindow.
	// Watermarks (coldFloorMS, normPoppedMaxAtMS, coldTailMaxAtMS) are updated
	// strictly under coldGateMu right after PopFIFO so an unlocked yield at
	// queue.pop.after_detach can NEVER overwrite newer watermarks with stale
	// pre-yield values.
	// Returns (insertedCount, arenaFull, coldEarlierThanTarget, uninserted).
	insertBatch := func(batch []coldqueue.ColdItem, checkColdEarlier bool) (int, bool, bool, []coldqueue.ColdItem) {
		var events []queue.ReadyEvent
		inserted := 0
		var uninserted []coldqueue.ColdItem
		arenaFull := false
		coldEarlier := false

		// Serialize HeadWindow insertion and ReadyEvent emission under cmu [18]
		// so Table.SyncReadyHub (17 -> 18 -> 36) can never interleave and drop
		// or overwrite an emitted ready event.
		t.cmu.Lock()
		if t.closed.Load() || t.restoreGen.Load() != restoreGen {
			t.cmu.Unlock()
			return 0, false, false, nil
		}
		cmuLocked := true
		stLocked := false
		defer func() {
			if stLocked {
				st.mu.Unlock()
			}
			if cmuLocked {
				t.cmu.Unlock()
			}
		}()
		st.mu.Lock()
		stLocked = true
		ps = st.ptrs[ptr]
		if ps == nil {
			// Pointer was pruned/removed while items were in-transit; clean up
			// any remaining !FromSpill entries so they are never stranded.
			var removed int64
			t.trackerMu.Lock()
			for i := range batch {
				id := batch[i].ItemIDHash
				if it, ok := t.inTransitCold[id]; ok && !it.FromSpill && it.Pointer == ptr {
					t.deleteInTransitColdLocked(id)
					removed++
				}
			}
			t.trackerMu.Unlock()
			if removed > 0 {
				t.inTransitCount.Add(-removed)
				t.backlogSize.Add(-removed)
			}
			st.mu.Unlock()
			stLocked = false
			t.cmu.Unlock()
			cmuLocked = false
			return 0, false, false, nil
		}
		for i := range batch {
			ci := &batch[i]
			mutLSN := coldItemMutLSN(ci)
			t.trackerMu.Lock()
			it, inTransit := t.inTransitCold[ci.ItemIDHash]
			if !inTransit || it.FromSpill {
				t.trackerMu.Unlock()
				continue
			}
			dead := t.tombstones.IsColdItemDead(ptr.Scope.L4, ptrHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, mutLSN) ||
				t.tracker.HasItem(ci.ItemIDHash)
			if dead {
				t.deleteInTransitColdLocked(ci.ItemIDHash)
				t.trackerMu.Unlock()
				if ps.inTransitCount > 0 {
					ps.inTransitCount--
				}
				t.inTransitCount.Add(-1)
				t.backlogSize.Add(-1)
				continue
			}
			t.trackerMu.Unlock()

			h, encLen, err := t.arena.AllocPackedItemRespectingReserved(ci.ItemID, ci.ConstraintKeys, ci.Payload)
			if err != nil {
				// Arena exhausted (or remaining capacity reserved for staged writes):
				// stop cleanly and preserve remaining uninserted items.
				arenaFull = true
				for j := i; j < len(batch); j++ {
					uninserted = append(uninserted, batch[j])
				}
				break
			}
			// Re-verify under BOTH st.mu and trackerMu AFTER allocation so a
			// concurrent MutateItemByID(Delete/Reschedule) or Cancel* that ran
			// while AllocPackedItemRespectingReserved was in progress can NEVER
			// resurrect a deleted item or overwrite a newer mutation!
			t.trackerMu.Lock()
			it2, stillInTransit := t.inTransitCold[ci.ItemIDHash]
			if !stillInTransit || it2.FromSpill {
				t.trackerMu.Unlock()
				_ = t.arena.Free(h)
				continue
			}
			dead2 := t.tombstones.IsColdItemDead(ptr.Scope.L4, ptrHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, mutLSN) ||
				t.tracker.HasItem(ci.ItemIDHash)
			if dead2 {
				t.deleteInTransitColdLocked(ci.ItemIDHash)
				t.trackerMu.Unlock()
				if ps.inTransitCount > 0 {
					ps.inTransitCount--
				}
				t.inTransitCount.Add(-1)
				t.backlogSize.Add(-1)
				_ = t.arena.Free(h)
				continue
			}
			if err := t.tracker.EnsureCapacity(1); err != nil {
				t.trackerMu.Unlock()
				_ = t.arena.Free(h)
				arenaFull = true
				for j := i; j < len(batch); j++ {
					uninserted = append(uninserted, batch[j])
				}
				break
			}
			if ps.hw.Insert(hotEntry{
				AtMS:                ci.AtMS,
				ItemIDHash:          ci.ItemIDHash,
				GroupID:             ci.GroupID,
				EnqueueLSN:          ci.EnqueueLSN,
				LastMutLSN:          mutLSN,
				Flags:               ci.Flags,
				Attempt:             ci.Attempt,
				ScavengeCount:       ci.ScavengeCount,
				ProvisionalExpiries: ci.ProvisionalExpiries,
				ArenaHandle:         h,
				EncodedLen:          encLen,
			}) {
				t.deleteInTransitColdLocked(ci.ItemIDHash)
				if ps.inTransitCount > 0 {
					ps.inTransitCount--
				}
				t.inTransitCount.Add(-1)
				t.hotItemCount.Add(1)
				_ = t.tracker.Upsert(ci.GroupID, JobRef{
					ItemIDHash:  ci.ItemIDHash,
					PointerHash: ptrHash,
					AtMS:        ci.AtMS,
					EnqueueLSN:  ci.EnqueueLSN,
					LastMutLSN:  mutLSN,
					StateFlags:  jobFlagInHot,
				})
				t.trackerMu.Unlock()
				inserted++
			} else {
				t.deleteInTransitColdLocked(ci.ItemIDHash)
				t.trackerMu.Unlock()
				if ps.inTransitCount > 0 {
					ps.inTransitCount--
				}
				t.inTransitCount.Add(-1)
				t.backlogSize.Add(-1)
				_ = t.arena.Free(h)
			}
		}
		if checkColdEarlier && !arenaFull && ps.hw.coldFloorMS != coldqueue.EmptyWatermarkMS && ps.coldCount > ps.coldWheelCount && ps.hw.Len() > 0 {
			targetK := minNeed
			if targetK <= 0 {
				targetK = 1
			}
			seen := 0
			var kthAtMS int64
			ps.hw.ForEach(func(e hotEntry) bool {
				if t.prov.Has(e.ItemIDHash) {
					return true
				}
				seen++
				kthAtMS = e.AtMS
				return seen < targetK
			})
			if seen > 0 && ps.hw.coldFloorMS <= kthAtMS {
				coldEarlier = true
			}
		}
		if inserted > 0 {
			st.touchPointerLRULocked(ps, t.lruAccessSeq.Add(1))
		}
		t.updatePointerReadinessLocked(ps, &events)
		t.maybePrunePointerLocked(st, ps)
		st.mu.Unlock()
		stLocked = false
		t.emitEvents(events)
		t.cmu.Unlock()
		cmuLocked = false
		return inserted, arenaFull, coldEarlier, uninserted
	}

	// Panic-unwind guard: if refillPointerFromCold panics after registering
	// popped items in inTransitCold and before insertBatch/re-append completes,
	// remove any remaining !FromSpill entries and reconcile inTransitCount so
	// items can never be permanently stranded in inTransitCold.
	var activePopped []coldqueue.ColdItem
	defer func() {
		if len(activePopped) == 0 {
			return
		}
		var events []queue.ReadyEvent
		st.mu.Lock()
		psCur := st.ptrs[ptr]
		var removed int64
		t.trackerMu.Lock()
		for i := range activePopped {
			id := activePopped[i].ItemIDHash
			if it, ok := t.inTransitCold[id]; ok && !it.FromSpill && it.Pointer == ptr {
				t.deleteInTransitColdLocked(id)
				removed++
			}
		}
		t.trackerMu.Unlock()
		if removed > 0 {
			if psCur != nil {
				dec := min(psCur.inTransitCount, removed)
				psCur.inTransitCount -= dec
			}
			t.inTransitCount.Add(-removed)
			t.backlogSize.Add(-removed)
		}
		if psCur != nil {
			t.updatePointerReadinessLocked(psCur, &events)
			t.maybePrunePointerLocked(st, psCur)
		}
		st.mu.Unlock()
		t.emitEvents(events)
	}()

	coldEarlierThanTarget := false

	// Step 0: drain any previously uninserted inTransitCold items for ptr first.
	var pendingInTransit []coldqueue.ColdItem
	t.trackerMu.Lock()
	for _, it := range t.inTransitCold {
		if it.Pointer == ptr && !it.FromSpill {
			pendingInTransit = append(pendingInTransit, it.Item)
		}
	}
	t.trackerMu.Unlock()
	if len(pendingInTransit) > 0 {
		sort.Slice(pendingInTransit, func(i, j int) bool {
			if pendingInTransit[i].AtMS != pendingInTransit[j].AtMS {
				return pendingInTransit[i].AtMS < pendingInTransit[j].AtMS
			}
			return pendingInTransit[i].ItemIDHash.Less(pendingInTransit[j].ItemIDHash)
		})
		n, full, earlier, uninserted := insertBatch(pendingInTransit, true)
		insertedTotal += n
		coldEarlierThanTarget = earlier
		if full && len(uninserted) > 0 && t.arena.MaxBytes() > 0 {
			_ = t.spillForArenaHeadroomExcluding(ptr, true)
			n2, full2, earlier2, uninserted2 := insertBatch(uninserted, true)
			insertedTotal += n2
			full = full2
			coldEarlierThanTarget = earlier2
			uninserted = uninserted2
			if full && len(uninserted) > 0 && (insertedTotal == 0 || strictOrder) {
				if best, ok := minUninsertedItem(uninserted); ok {
					if spilled, _ := t.spillPointerSelfTail(ptr, t.persistedCommitLSN.Load(), best.AtMS, best.ItemIDHash, strictOrder); spilled > 0 {
						n3, full3, earlier3, uninserted3 := insertBatch(uninserted, true)
						insertedTotal += n3
						full = full3
						coldEarlierThanTarget = earlier3
						uninserted = uninserted3
					}
				}
			}
		}
		if full {
			st.mu.Lock()
			blocked := isBlockedByArenaLocked(st.ptrs[ptr], insertedTotal, uninserted)
			st.mu.Unlock()
			if blocked {
				return queue.ErrArenaFull
			}
			return nil
		}
		if insertedTotal >= need && !coldEarlierThanTarget {
			return nil
		}
	}

	// If the pointer had no ColdFIFO items at entry (e.g. coldWheel-only plus
	// inTransitCold drained in Step 0), re-check under st.mu before acquiring
	// coldGateMu so we never contend on coldGateMu for a no-op ColdFIFO pop.
	if !hasColdFIFO || len(pendingInTransit) > 0 {
		st.mu.Lock()
		psPost := st.ptrs[ptr]
		hasFIFO := psPost != nil && psPost.coldCount > psPost.coldWheelCount
		st.mu.Unlock()
		if !hasFIFO {
			return nil
		}
	}

	const maxRefillBytes int64 = 16 << 20
	maxRounds := max(256, need+64)
	var refillBytes int64
	zeroInsertRounds := 0

	for round := 0; round < maxRounds && (insertedTotal < need || coldEarlierThanTarget); round++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if insertedTotal > 0 && refillBytes >= maxRefillBytes {
			break
		}
		tombCheck := t.makePointerCopyCheck(ptr)
		rem := need - insertedTotal
		if rem <= 0 {
			rem = 1
		}
		var roundPopped []coldqueue.ColdItem
		var validPopped []coldqueue.ColdItem
		staleSkipped := 0
		var popErr error
		var stats coldqueue.PopStats
		var batchSize int
		var coldEmpty bool
		var isShallowRound bool
		var shallowHitByteBudget bool

		// Serialize (single-lane PopFIFO / shallow 'q' pop + watermark update +
		// inTransitCold registration) with SpillAndCheckpoint / RestoreFromCheckpoint /
		// spillPointerUpToLocked / drainPendingColdOps strictly via coldGateMu
		// (QueueColdGate) WITHOUT locking QueueCommit (t.cmu), so foreground WAL
		// commits never stall on cold PopFIFO disk I/O!
		waitAt := t.clock.MonoNow()
		t.coldGateMu.Lock()
		t.observeColdGate(ColdGateWaitRefill, waitAt)
		if t.closed.Load() {
			t.coldGateMu.Unlock()
			return queue.ErrClosed
		}
		if t.restoreGen.Load() != restoreGen {
			t.coldGateMu.Unlock()
			return nil
		}
		t.drainPendingColdOpsUnderGateLocked()

		// Read current tier, normPoppedMaxAtMS, and parked fresh on every round
		// inside coldGateMu + st.mu (never cache across unlocked windows).
		st.mu.Lock()
		psCur := st.ptrs[ptr]
		if psCur == nil || psCur.coldCount <= psCur.coldWheelCount {
			st.mu.Unlock()
			t.coldGateMu.Unlock()
			return nil
		}
		curTier := psCur.coldStorageTier
		normPoppedMax := psCur.normPoppedMaxAtMS
		parked = psCur.parked
		st.mu.Unlock()

		remBytes := maxRefillBytes - refillBytes
		if remBytes <= 0 {
			remBytes = maxRefillBytes
		}

		if curTier == ColdStorageTierPebble && t.coldIdx != nil {
			isShallowRound = true
			batchSize = rem
			var sRes shallowPopResult
			sRes, popErr = t.popShallowFIFOForRefillUnderColdGateLocked(ptr, rem, remBytes)
			if popErr != nil {
				t.coldGateMu.Unlock()
				return popErr
			}
			roundPopped = sRes.popped
			stats.ItemsPopped = len(sRes.popped)
			stats.ItemsSkipped = int(sRes.skippedCount)
			stats.ColdEmpty = sRes.shallowEmpty
			coldEmpty = sRes.shallowEmpty
			shallowHitByteBudget = sRes.hitByteBudget

			var popEvents []queue.ReadyEvent
			st.mu.Lock()
			psCur = st.ptrs[ptr]
			if len(roundPopped) > 0 {
				validPopped = make([]coldqueue.ColdItem, 0, len(roundPopped))
				t.trackerMu.Lock()
				for i := range roundPopped {
					ci := roundPopped[i]
					refillBytes += int64(coldqueue.ItemRecordOverhead + len(ci.ItemID) + len(ci.ConstraintKeys) + len(ci.Payload))
					if psCur == nil {
						staleSkipped++
						continue
					}
					if _, alreadyInTransit := t.inTransitCold[ci.ItemIDHash]; alreadyInTransit {
						staleSkipped++
						continue
					}
					if t.tracker.HasItem(ci.ItemIDHash) || t.tombstones.IsColdItemDead(ptr.Scope.L4, ptrHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(&ci)) {
						staleSkipped++
						continue
					}
					validPopped = append(validPopped, ci)
					t.putInTransitColdLocked(ci.ItemIDHash, inTransitColdItem{
						Pointer:   ptr,
						Item:      ci,
						FromSpill: false,
					})
				}
				t.trackerMu.Unlock()
			}
			if psCur != nil {
				if sRes.consumedCount > 0 {
					t.decPointerColdCountLocked(psCur, sRes.consumedCount, 0, true)
				}
				if v := int64(len(validPopped)); v > 0 {
					psCur.inTransitCount += v
					t.inTransitCount.Add(v)
					t.backlogSize.Add(v)
				}
				if sRes.shallowEmpty || psCur.coldFIFOCount() == 0 {
					psCur.setColdStorageTierLocked(t, ColdStorageTierNone)
					psCur.shallowFIFOBytes = 0
					psCur.shallowTombSafeLSN = 0
					psCur.hw.coldFloorMS = coldqueue.EmptyWatermarkMS
					psCur.hw.coldTailMaxAtMS = emptyColdTailMaxMS
					psCur.normPoppedMaxAtMS = emptyColdTailMaxMS
				} else {
					psCur.shallowFIFOBytes = max(int64(0), psCur.shallowFIFOBytes-sRes.consumedBytes)
					psCur.hw.coldFloorMS = sRes.newFloorMS
				}
				psCur.stateRev++
				if len(validPopped) == 0 {
					t.updatePointerReadinessLocked(psCur, &popEvents)
					t.maybePrunePointerLocked(st, psCur)
				}
			}
			if sRes.shallowEmpty && st.coldDirtyPtrs != nil {
				delete(st.coldDirtyPtrs, ptrHash)
			}
			st.mu.Unlock()
			t.commitShallowPopRetirementUnderColdGateLocked(&sRes)
			t.emitEvents(popEvents)
			t.coldGateMu.Unlock()
		} else {
			wm0 := t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LanePriority)
			wm1 := t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LaneNormal)
			if wm0 == coldqueue.EmptyWatermarkMS && wm1 == coldqueue.EmptyWatermarkMS {
				st.mu.Lock()
				if psCur := st.ptrs[ptr]; psCur != nil {
					psCur.hw.coldFloorMS = coldqueue.EmptyWatermarkMS
					psCur.hw.coldTailMaxAtMS = emptyColdTailMaxMS
					psCur.normPoppedMaxAtMS = emptyColdTailMaxMS
					if psCur.coldFIFOCount() == 0 {
						psCur.setColdStorageTierLocked(t, ColdStorageTierNone)
						psCur.shallowFIFOBytes = 0
						psCur.shallowTombSafeLSN = 0
					}
				}
				st.mu.Unlock()
				t.coldGateMu.Unlock()
				return nil
			}

			// roundNormPoppedMax is the highest AtMS popped from LaneNormal in
			// this round.  it stays emptyColdTailMaxMS when this round pops
			// nothing from LaneNormal.
			roundNormPoppedMax := emptyColdTailMaxMS
			batchSize = rem
			if wm0 != coldqueue.EmptyWatermarkMS && wm1 != coldqueue.EmptyWatermarkMS {
				batchSize = 1
				// while both lanes are non-empty, pop 1 item per PopFIFO call and
				// compare wm0 with effWM1 again before each call.  if a canceled
				// head item in LaneNormal is skipped, the next call can still take
				// an earlier item from LanePriority.  all calls run in one
				// coldGateMu lock, so a long checkpoint delays the refill once and
				// not once for each item.
				var popBytes int64
				for calls := 1; ; calls++ {
					effWM1 := wm1
					if effWM1 != coldqueue.EmptyWatermarkMS && normPoppedMax != emptyColdTailMaxMS && normPoppedMax > effWM1 {
						effWM1 = normPoppedMax
					}
					lane := coldqueue.LaneNormal
					if wm0 <= effWM1 {
						lane = coldqueue.LanePriority
					}

					first := len(roundPopped)
					callStats, callErr := t.cold.PopFIFO(ctx, t.vshard, ptrHash, lane, 1, remBytes-popBytes, tombCheck, &roundPopped)
					stats.ItemsPopped += callStats.ItemsPopped
					stats.ItemsSkipped += callStats.ItemsSkipped
					stats.SkippedKeys = append(stats.SkippedKeys, callStats.SkippedKeys...)
					for i := first; i < len(roundPopped); i++ {
						ci := &roundPopped[i]
						popBytes += int64(coldqueue.ItemRecordOverhead + len(ci.ItemID) + len(ci.ConstraintKeys) + len(ci.Payload))
						if lane == coldqueue.LaneNormal {
							roundNormPoppedMax = max(roundNormPoppedMax, ci.AtMS)
						}
					}
					normPoppedMax = max(normPoppedMax, roundNormPoppedMax)
					if callErr != nil {
						popErr = callErr
						t.recordColdFatalErr(popErr)
						break
					}
					if (callStats.ItemsPopped == 0 && callStats.ItemsSkipped == 0) || stats.ItemsPopped >= rem || popBytes >= remBytes ||
						calls >= maxDualLanePopCalls {
						break
					}
					// when one lane is empty, the next round pops the other lane
					// with the single-lane batch below.
					wm0 = t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LanePriority)
					wm1 = t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LaneNormal)
					if wm0 == coldqueue.EmptyWatermarkMS || wm1 == coldqueue.EmptyWatermarkMS {
						break
					}
				}
			} else {
				lane := coldqueue.LaneNormal
				if wm0 != coldqueue.EmptyWatermarkMS {
					lane = coldqueue.LanePriority
				}
				stats, popErr = t.cold.PopFIFO(ctx, t.vshard, ptrHash, lane, batchSize, remBytes, tombCheck, &roundPopped)
				if popErr != nil {
					t.recordColdFatalErr(popErr)
				}
				if lane == coldqueue.LaneNormal {
					for i := range roundPopped {
						roundNormPoppedMax = max(roundNormPoppedMax, roundPopped[i].AtMS)
					}
				}
			}
			if popErr != nil && len(roundPopped) == 0 && stats.ItemsSkipped == 0 && len(stats.SkippedKeys) == 0 {
				t.coldGateMu.Unlock()
				return popErr
			}

			newWM0 := t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LanePriority)
			newWM1 := t.cold.ColdWatermarkMS(t.vshard, ptrHash, coldqueue.LaneNormal)
			coldEmpty = newWM0 == coldqueue.EmptyWatermarkMS && newWM1 == coldqueue.EmptyWatermarkMS

			var delKeys []ColdIndexDeleteKey
			if len(stats.SkippedKeys) > 0 {
				delKeys = append(delKeys, coldIndexDeleteKeysFromColdKeys(stats.SkippedKeys)...)
			}
			for i := range roundPopped {
				delKeys = append(delKeys, ColdIndexDeleteKey{
					ItemIDHash: roundPopped[i].ItemIDHash,
					GroupID:    roundPopped[i].GroupID,
					MaxMutLSN:  coldItemMutLSN(&roundPopped[i]),
				})
			}

			// Atomically register live popped items in inTransitCold, decrement
			// coldCount for consumed (popped + skipped) items, increment
			// inTransitCount for live popped items, and update watermarks under
			// coldGateMu -> st.mu -> trackerMu BEFORE queue.pop.after_detach.
			var popEvents []queue.ReadyEvent
			st.mu.Lock()
			psCur = st.ptrs[ptr]
			if len(roundPopped) > 0 {
				validPopped = make([]coldqueue.ColdItem, 0, len(roundPopped))
				t.trackerMu.Lock()
				for i := range roundPopped {
					ci := roundPopped[i]
					refillBytes += int64(coldqueue.ItemRecordOverhead + len(ci.ItemID) + len(ci.ConstraintKeys) + len(ci.Payload))
					if psCur == nil {
						staleSkipped++
						continue
					}
					if _, alreadyInTransit := t.inTransitCold[ci.ItemIDHash]; alreadyInTransit {
						staleSkipped++
						continue
					}
					if t.tracker.HasItem(ci.ItemIDHash) || t.tombstones.IsColdItemDead(ptr.Scope.L4, ptrHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(&ci)) {
						staleSkipped++
						continue
					}
					validPopped = append(validPopped, ci)
					t.putInTransitColdLocked(ci.ItemIDHash, inTransitColdItem{
						Pointer:   ptr,
						Item:      ci,
						FromSpill: false,
					})
				}
				t.trackerMu.Unlock()
			}
			consumed := int64(stats.ItemsPopped + stats.ItemsSkipped)
			if psCur != nil {
				if consumed > 0 {
					t.decPointerColdCountLocked(psCur, consumed, 0, true)
				}
				if v := int64(len(validPopped)); v > 0 {
					psCur.inTransitCount += v
					t.inTransitCount.Add(v)
					t.backlogSize.Add(v)
				}
				if psCur.coldCount > psCur.coldWheelCount {
					updatedNormPoppedMax := psCur.normPoppedMaxAtMS
					if newWM1 == coldqueue.EmptyWatermarkMS {
						updatedNormPoppedMax = emptyColdTailMaxMS
						psCur.hw.coldTailMaxAtMS = emptyColdTailMaxMS
						psCur.normPoppedMaxAtMS = emptyColdTailMaxMS
					} else if roundNormPoppedMax != emptyColdTailMaxMS {
						if roundNormPoppedMax > updatedNormPoppedMax {
							updatedNormPoppedMax = roundNormPoppedMax
						}
						if updatedNormPoppedMax > psCur.normPoppedMaxAtMS {
							psCur.normPoppedMaxAtMS = updatedNormPoppedMax
						}
					}
					effNewWM1 := newWM1
					if effNewWM1 != coldqueue.EmptyWatermarkMS && updatedNormPoppedMax != emptyColdTailMaxMS && updatedNormPoppedMax > effNewWM1 {
						effNewWM1 = updatedNormPoppedMax
					}
					psCur.hw.coldFloorMS = min(newWM0, effNewWM1)
				}
				if len(validPopped) == 0 {
					t.updatePointerReadinessLocked(psCur, &popEvents)
					t.maybePrunePointerLocked(st, psCur)
				}
			}
			if coldEmpty && st.coldDirtyPtrs != nil {
				delete(st.coldDirtyPtrs, ptrHash)
			}
			st.mu.Unlock()
			t.queuePendingIdxDeletesLocked(delKeys)
			t.emitEvents(popEvents)
			t.coldGateMu.Unlock()
		}

		activePopped = validPopped

		if len(validPopped) == 0 && popErr != nil {
			activePopped = nil
			return popErr
		}

		// Yield OFF all locks so concurrent Cancel or SpillAndCheckpoint can
		// interleave cleanly across the in-transit window.
		if len(validPopped) > 0 && popErr == nil {
			sim.BuggifyYield("queue.pop.after_detach")
		}

		n, full, earlier, uninserted := insertBatch(validPopped, true)
		insertedTotal += n
		coldEarlierThanTarget = earlier
		if full && len(uninserted) > 0 && popErr == nil && t.arena.MaxBytes() > 0 {
			_ = t.spillForArenaHeadroomExcluding(ptr, true)
			n2, full2, earlier2, uninserted2 := insertBatch(uninserted, true)
			insertedTotal += n2
			full = full2
			coldEarlierThanTarget = earlier2
			uninserted = uninserted2
			if full && len(uninserted) > 0 && (insertedTotal == 0 || strictOrder) {
				if best, ok := minUninsertedItem(uninserted); ok {
					if spilled, _ := t.spillPointerSelfTail(ptr, t.persistedCommitLSN.Load(), best.AtMS, best.ItemIDHash, strictOrder); spilled > 0 {
						n3, full3, earlier3, uninserted3 := insertBatch(uninserted, true)
						insertedTotal += n3
						full = full3
						coldEarlierThanTarget = earlier3
						uninserted = uninserted3
					}
				}
			}
		}

		if popErr != nil {
			// Every popped item from this interrupted PopFIFO has been registered
			// in inTransitCold and inserted into HeadWindow (or preserved safely in
			// inTransitCold if arena was full). Surface the error now.
			activePopped = nil
			return popErr
		}

		if full {
			// Re-append uninserted items back to cold FIFO (preserving order
			// and keeping them in inTransitCold if cold append fails). Acquire
			// coldGateMu BEFORE inspecting inTransitCold so concurrent restore,
			// close, or checkpoint cannot interleave.
			if len(uninserted) > 0 {
				var reappendErr error
				func() {
					t.coldGateMu.Lock()
					defer t.coldGateMu.Unlock()
					if t.closed.Load() || t.restoreGen.Load() != restoreGen {
						return
					}
					var stillLive []coldqueue.ColdItem
					t.trackerMu.Lock()
					for _, ci := range uninserted {
						if it, inT := t.inTransitCold[ci.ItemIDHash]; inT && !it.FromSpill {
							stillLive = append(stillLive, ci)
						}
					}
					t.trackerMu.Unlock()
					if len(stillLive) == 0 {
						return
					}

					st.mu.Lock()
					var reTier ColdStorageTier
					var reShallowBytes int64
					if ps2 := st.ptrs[ptr]; ps2 != nil {
						reTier = ps2.coldStorageTier
						reShallowBytes = ps2.shallowFIFOBytes
						parked = ps2.parked
					}
					st.mu.Unlock()

					var targetTier ColdStorageTier
					var wShallowRes shallowWriteResult
					var promoDeadSkipped int64
					var promoMinAtMS int64 = coldqueue.EmptyWatermarkMS
					var promoMaxAtMS int64 = emptyColdTailMaxMS

					if t.coldIdx != nil && reTier != ColdStorageTierODirect {
						uninsBytes := shallowBatchBytes(stillLive)
						canShallow := t.shallowColdEnabled &&
							((reTier == ColdStorageTierNone && uninsBytes < t.shallowColdMaxBytes && t.odirectFIFOEmptyLocked(ptrHash)) ||
								(reTier == ColdStorageTierPebble && reShallowBytes+uninsBytes < t.shallowColdMaxBytes))
						if canShallow {
							t.shallowSpillInFlight.Add(1)
							defer t.shallowSpillInFlight.Add(-1)
							var wErr error
							wShallowRes, wErr = t.writeShallowSpillUnderColdGateLocked(ptrHash, stillLive, reTier == ColdStorageTierPebble)
							if wErr != nil {
								reappendErr = wErr
								return
							}
							t.hasEverSpilled.Store(true)
							targetTier = ColdStorageTierPebble
						} else if reTier == ColdStorageTierPebble {
							pRes, pErr := t.promoteShallowAndAppendODirectUnderColdGateLocked(ptr, parked, stillLive)
							if pErr != nil {
								if !pRes.appendedODirect {
									reappendErr = pErr
									return
								}
								reappendErr = pErr
							}
							t.hasEverSpilled.Store(true)
							targetTier = ColdStorageTierODirect
							promoDeadSkipped = pRes.deadSkipped
							promoMinAtMS = pRes.minAtMS
							promoMaxAtMS = pRes.maxAtMS
						}
					}

					if targetTier == ColdStorageTierNone {
						hints, err := t.cold.AppendFIFO(t.vshard, ptrHash, coldqueue.LanePriority, parked, stillLive)
						if err != nil {
							t.recordColdFatalErr(err)
							// Items stay safely preserved in inTransitCold for Step 0
							// retry / checkpointing; surface the cold I/O error.
							reappendErr = err
							return
						}
						t.hasEverSpilled.Store(true)
						targetTier = ColdStorageTierODirect
						if t.coldIdx != nil {
							var entries []ColdIndexEntry
							t.trackerMu.Lock()
							for i := range stillLive {
								ci := &stillLive[i]
								it, inT := t.inTransitCold[ci.ItemIDHash]
								if !inT || it.FromSpill {
									continue
								}
								mutLSN := coldItemMutLSN(ci)
								if t.tracker.HasItem(ci.ItemIDHash) ||
									t.tombstones.IsColdItemDead(ptr.Scope.L4, ptrHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, mutLSN) {
									continue
								}
								var hint coldqueue.ColdLocHint
								if i < len(hints) {
									hint = hints[i]
								}
								entries = append(entries, ColdIndexEntry{
									ItemIDHash:  ci.ItemIDHash,
									GroupID:     ci.GroupID,
									PointerHash: ptrHash,
									AtMS:        ci.AtMS,
									EnqueueLSN:  ci.EnqueueLSN,
									MutLSN:      mutLSN,
									ColdLoc:     hint,
									IsWheel:     false,
									ItemID:      ci.ItemID,
								})
							}
							t.trackerMu.Unlock()
							if len(entries) > 0 {
								t.coldItemBloomAddEntries(entries)
								if putErr := t.coldIdx.PutBatch(t.currentSpillEpoch.Load(), entries); putErr != nil {
									t.recordColdIdxFatalErr(putErr)
								} else {
									t.coldSpillSeq.Add(1)
								}
							}
						}
					}

					minAt := promoMinAtMS
					var reEvents []queue.ReadyEvent
					hadDead := false
					st.mu.Lock()
					ptrCancelLSN, ptrCanceled := t.tombstones.IsPointerCanceled(ptrHash)
					ps2 := st.ptrs[ptr]
					t.trackerMu.Lock()
					for i := range stillLive {
						ci := &stillLive[i]
						it, inT := t.inTransitCold[ci.ItemIDHash]
						if inT && !it.FromSpill {
							t.deleteInTransitColdLocked(ci.ItemIDHash)
							if ps2 != nil && ps2.inTransitCount > 0 {
								ps2.inTransitCount--
							}
							t.inTransitCount.Add(-1)
							t.backlogSize.Add(-1)
						} else {
							hadDead = true
							// If CancelPointer canceled this pointer during
							// re-append, coldOpDropPtr will drop the FIFO
							// without decrementing coldCount; avoid inflating
							// coldCount for that case.
							if ptrCanceled && coldItemMutLSN(ci) <= ptrCancelLSN {
								continue
							}
						}
						// Single-accounting-point invariant: every item
						// physically appended to ColdFIFO must be counted in
						// ps2.coldCount, t.coldItemCount, and t.backlogSize
						// so TrimDeadHead/PopFIFO decrements cleanly.
						if ps2 == nil {
							ps2 = t.getOrCreatePointerLocked(st, ptr)
						}
						ps2.coldCount++
						t.coldItemCount.Add(1)
						t.backlogSize.Add(1)
						if ci.AtMS < minAt {
							minAt = ci.AtMS
						}
						if t.tombstones.IsColdItemDead(ptr.Scope.L4, ptrHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(ci)) {
							hadDead = true
						}
					}
					t.trackerMu.Unlock()
					// Bump coldSpillSeq strictly AFTER deleting re-appended items
					// from inTransitCold so concurrent apply preflights retry on
					// the inTransitCold -> ColdIndex transition.
					t.coldSpillSeq.Add(1)
					if ps2 != nil {
						if promoDeadSkipped > 0 {
							t.decPointerColdCountLocked(ps2, promoDeadSkipped, 0, true)
						}
						if wShallowRes.shadowedCount > 0 {
							t.decPointerColdCountLocked(ps2, wShallowRes.shadowedCount, 0, true)
						}
						if ps2.coldFIFOCount() > 0 {
							ps2.setColdStorageTierLocked(t, targetTier)
							if targetTier == ColdStorageTierPebble {
								ps2.shallowFIFOBytes = max(int64(0), ps2.shallowFIFOBytes-wShallowRes.shadowedBytes) + wShallowRes.addedBytes
								ps2.noteShallowWriteLocked(wShallowRes.minMutLSN)
							} else {
								ps2.shallowFIFOBytes = 0
								ps2.shallowTombSafeLSN = 0
								if promoMaxAtMS != emptyColdTailMaxMS && promoMaxAtMS > ps2.hw.coldTailMaxAtMS {
									ps2.hw.coldTailMaxAtMS = promoMaxAtMS
								}
							}
							if minAt < ps2.hw.coldFloorMS {
								ps2.hw.coldFloorMS = minAt
							}
						}
						ps2.stateRev++
					}
					if hadDead {
						st.markColdDirtyLocked(ptrHash)
					}
					if ps2 != nil {
						t.updatePointerReadinessLocked(ps2, &reEvents)
					}
					st.mu.Unlock()
					t.emitEvents(reEvents)
				}()
				activePopped = nil
				if reappendErr != nil {
					return reappendErr
				}
			}
			activePopped = nil
			st.mu.Lock()
			blocked := isBlockedByArenaLocked(st.ptrs[ptr], insertedTotal, uninserted)
			st.mu.Unlock()
			if blocked {
				return queue.ErrArenaFull
			}
			return nil
		}
		activePopped = nil

		if n == 0 {
			zeroInsertRounds++
			if zeroInsertRounds >= 64 {
				break
			}
		} else {
			zeroInsertRounds = 0
		}

		zeroProgress := stats.ItemsPopped == 0 && stats.ItemsSkipped == 0
		var stoppedByByteBudget bool
		if isShallowRound {
			stoppedByByteBudget = insertedTotal > 0 && (refillBytes >= maxRefillBytes || shallowHitByteBudget)
		} else {
			stoppedByByteBudget = insertedTotal > 0 && (refillBytes >= maxRefillBytes || (stats.ItemsPopped > 0 && stats.ItemsPopped < batchSize && !stats.ColdEmpty))
		}
		if (coldEmpty && !coldEarlierThanTarget) || zeroProgress || stoppedByByteBudget || (len(validPopped) == 0 && stats.ItemsSkipped == 0 && staleSkipped == 0 && !coldEarlierThanTarget) {
			break
		}
	}
	return nil
}

// spillFutureUpTo spills far-future / overflow L0 entries with
// max(EnqueueLSN, LastMutLSN) <= persistedLSN into ColdQueueStore.PutFuture.
// Runs strictly OFF QueueCommit (t.cmu), serializing each batch with
// SpillAndCheckpoint / RestoreFromCheckpoint / PromoteDue via QueueColdGate
// (rank 17) and staging items in inTransitCold (FromSpill=true) before
// PutFuture (mirroring spillPointerUpToLocked) so concurrent Cancel*/Mutate*
// preserve exact single-accounting-point counts and never cause UAF or
// double-decrements.
func (t *Table) spillFutureUpTo(persistedLSN uint64) error {
	return t.spillFutureUpToContext(context.Background(), persistedLSN)
}

func (t *Table) spillFutureUpToContext(ctx context.Context, persistedLSN uint64) error {
	if t.cold == nil || persistedLSN == 0 {
		return nil
	}
	startGen := t.restoreGen.Load()
	for {
		_, _, err, done := t.spillFutureBatch(ctx, persistedLSN, startGen)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}
}

func (t *Table) spillFutureBatch(ctx context.Context, persistedLSN uint64, startGen uint64) (int, int64, error, bool) {
	if err := t.coldGateMu.LockContext(ctx); err != nil {
		return 0, 0, err, false
	}
	defer t.coldGateMu.Unlock()
	if t.closed.Load() || t.restoreGen.Load() != startGen {
		return 0, 0, nil, true
	}
	if cur := t.persistedCommitLSN.Load(); cur < persistedLSN {
		persistedLSN = cur
	}
	if persistedLSN == 0 {
		return 0, 0, nil, true
	}

	batch := t.l0.CollectSpillableFuture(256, persistedLSN)
	if len(batch) == 0 {
		return 0, 0, nil, true
	}

	type stagedFuture struct {
		ent l0Entry
		ci  coldqueue.ColdItem
	}
	staged := make([]stagedFuture, 0, len(batch))
	coldItems := make([]coldqueue.ColdItem, 0, len(batch))
	var droppedHandles []ArenaHandle
	var droppedBytes, stagedBytes int64
	hadReadErr := false

	// Return any un-staged l0.inTransit entries back to l0.farFuture on panic.
	// PutBackInTransit is a no-op for entries already removed by TakeInTransit.
	allStaged := false
	defer func() {
		if allStaged {
			return
		}
		for i := range batch {
			t.l0.PutBackInTransit(batch[i])
		}
	}()

	if t.unhydratedDeltaCount.Load() > 0 {
		seenHydrate := make(map[queue.PointerKey]struct{})
		for _, ent := range batch {
			if _, dup := seenHydrate[ent.Pointer]; dup {
				continue
			}
			seenHydrate[ent.Pointer] = struct{}{}
			st := t.stripeOf(ent.Pointer)
			st.mu.Lock()
			needHyd := st.ptrs[ent.Pointer] != nil && !st.ptrs[ent.Pointer].coldMetaLoaded
			st.mu.Unlock()
			if needHyd {
				if _, err := t.hydratePointerUnderColdGateLocked(ent.Pointer); err != nil {
					return 0, 0, err, true
				}
			}
		}
	}

	for _, ent := range batch {
		ptr := ent.Pointer
		ptrHash := ptr.PointerHash()
		st := t.stripeOf(ptr)
		st.mu.Lock()
		t.trackerMu.Lock()
		claimedEnt, stillInTransit := t.l0.TakeInTransit(ent.Entry.ItemIDHash)
		if !stillInTransit {
			t.trackerMu.Unlock()
			st.mu.Unlock()
			continue
		}
		_, _, stillTracked := t.tracker.RemoveItem(claimedEnt.Entry.ItemIDHash)
		mutLSN := claimedEnt.Entry.mutLSN()
		canceled := !stillTracked || t.tombstones.IsColdItemDead(
			ptr.Scope.L4,
			ptrHash,
			claimedEnt.Entry.GroupID,
			claimedEnt.Entry.ItemIDHash,
			claimedEnt.Entry.EnqueueLSN,
			mutLSN,
		)
		if canceled {
			t.trackerMu.Unlock()
			if ps := st.ptrs[ptr]; ps != nil {
				if ps.l0Count > 0 {
					ps.l0Count--
				}
				t.maybePrunePointerLocked(st, ps)
			}
			t.l0ItemCount.Add(-1)
			t.backlogSize.Add(-1)
			st.mu.Unlock()
			droppedHandles = append(droppedHandles, claimedEnt.Entry.ArenaHandle)
			droppedBytes += arenaChunkBytes(int(claimedEnt.Entry.EncodedLen))
			continue
		}
		idB, ckB, plB, readErr := t.arena.ReadPackedItemCopy(claimedEnt.Entry.ArenaHandle, claimedEnt.Entry.EncodedLen)
		if readErr != nil {
			hadReadErr = true
			t.l0.Add(ptr, claimedEnt.Entry, true)
			_ = t.tracker.Upsert(claimedEnt.Entry.GroupID, JobRef{
				ItemIDHash:  claimedEnt.Entry.ItemIDHash,
				PointerHash: ptrHash,
				AtMS:        claimedEnt.Entry.AtMS,
				EnqueueLSN:  claimedEnt.Entry.EnqueueLSN,
				LastMutLSN:  mutLSN,
				StateFlags:  jobFlagInL0,
			})
			t.trackerMu.Unlock()
			st.mu.Unlock()
			continue
		}
		ci := coldqueue.ColdItem{
			ItemIDHash:          claimedEnt.Entry.ItemIDHash,
			GroupID:             claimedEnt.Entry.GroupID,
			PointerHash:         ptrHash,
			AtMS:                claimedEnt.Entry.AtMS,
			EnqueueLSN:          claimedEnt.Entry.EnqueueLSN,
			LastMutLSN:          mutLSN,
			Flags:               claimedEnt.Entry.Flags,
			Attempt:             claimedEnt.Entry.Attempt,
			ScavengeCount:       claimedEnt.Entry.ScavengeCount,
			ProvisionalExpiries: claimedEnt.Entry.ProvisionalExpiries,
			ItemID:              idB,
			ConstraintKeys:      ckB,
			Payload:             plB,
		}
		ps := t.getOrCreatePointerLocked(st, ptr)
		if ps.l0Count > 0 {
			ps.l0Count--
		}
		t.l0ItemCount.Add(-1)
		ps.coldCount++
		ps.coldWheelCount++
		ps.stateRev++
		if claimedEnt.Entry.AtMS < ps.coldWheelMinAtMS {
			ps.coldWheelMinAtMS = claimedEnt.Entry.AtMS
		}
		t.coldItemCount.Add(1)
		t.putInTransitColdLocked(ci.ItemIDHash, inTransitColdItem{
			Pointer:   ptr,
			Item:      ci,
			FromSpill: true,
		})
		t.trackerMu.Unlock()
		st.mu.Unlock()

		staged = append(staged, stagedFuture{ent: claimedEnt, ci: ci})
		stagedBytes += arenaChunkBytes(int(claimedEnt.Entry.EncodedLen))
		coldItems = append(coldItems, ci)
	}
	allStaged = true
	for _, h := range droppedHandles {
		_ = t.arena.Free(h)
	}
	if len(coldItems) == 0 {
		return len(droppedHandles), droppedBytes, nil, len(batch) < 256 || hadReadErr
	}

	rollbackStaged := func() {
		for _, sf := range staged {
			ptr := sf.ent.Pointer
			ptrHash := ptr.PointerHash()
			ci := sf.ci
			mutLSN := coldItemMutLSN(&ci)
			st := t.stripeOf(ptr)
			st.mu.Lock()
			t.trackerMu.Lock()
			if it, ok := t.inTransitCold[ci.ItemIDHash]; ok && it.FromSpill {
				t.deleteInTransitColdLocked(ci.ItemIDHash)
			}
			dead := t.tombstones.IsColdItemDead(ptr.Scope.L4, ptrHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, mutLSN) ||
				t.tracker.HasItem(ci.ItemIDHash)
			if dead {
				if psCur := st.ptrs[ptr]; psCur != nil {
					t.decPointerColdCountLocked(psCur, 0, 1, true)
					t.maybePrunePointerLocked(st, psCur)
				}
				t.trackerMu.Unlock()
				st.mu.Unlock()
				_ = t.arena.Free(sf.ent.Entry.ArenaHandle)
				continue
			}
			_ = t.tracker.EnsureCapacity(1)
			psCur := t.getOrCreatePointerLocked(st, ptr)
			if added, _ := t.l0.Add(ptr, sf.ent.Entry, true); added {
				t.decPointerColdCountLocked(psCur, 0, 1, false)
				psCur.l0Count++
				t.l0ItemCount.Add(1)
				_ = t.tracker.Upsert(ci.GroupID, JobRef{
					ItemIDHash:  ci.ItemIDHash,
					PointerHash: ptrHash,
					AtMS:        ci.AtMS,
					EnqueueLSN:  ci.EnqueueLSN,
					LastMutLSN:  mutLSN,
					StateFlags:  jobFlagInL0,
				})
				t.trackerMu.Unlock()
				st.mu.Unlock()
			} else {
				t.decPointerColdCountLocked(psCur, 0, 1, true)
				t.maybePrunePointerLocked(st, psCur)
				t.trackerMu.Unlock()
				st.mu.Unlock()
				_ = t.arena.Free(sf.ent.Entry.ArenaHandle)
			}
		}
	}
	cleanupStaged := func() {
		t.trackerMu.Lock()
		for i := range staged {
			id := staged[i].ci.ItemIDHash
			if it, ok := t.inTransitCold[id]; ok && it.FromSpill {
				t.deleteInTransitColdLocked(id)
			}
		}
		t.trackerMu.Unlock()
		// Bump coldSpillSeq strictly AFTER removing wheel-spilled items from
		// inTransitCold so concurrent apply preflights retry cleanly.
		t.coldSpillSeq.Add(1)
		var dirtyPtrs map[queue.PointerKey]struct{}
		for i := range staged {
			_ = t.arena.Free(staged[i].ent.Entry.ArenaHandle)
			ptr := staged[i].ent.Pointer
			ci := &staged[i].ci
			if t.tombstones.IsColdItemDead(ptr.Scope.L4, ci.PointerHash, ci.GroupID, ci.ItemIDHash, ci.EnqueueLSN, coldItemMutLSN(ci)) {
				if dirtyPtrs == nil {
					dirtyPtrs = make(map[queue.PointerKey]struct{}, 4)
				}
				dirtyPtrs[ptr] = struct{}{}
			}
		}
		for ptr := range dirtyPtrs {
			st := t.stripeOf(ptr)
			st.mu.Lock()
			st.markColdDirtyLocked(ptr.PointerHash())
			st.mu.Unlock()
		}
	}

	putAppended := false
	putDone := false
	defer func() {
		if !putDone {
			if putAppended {
				cleanupStaged()
			} else {
				rollbackStaged()
			}
		}
	}()

	// Invalidate the cached next-promote time before appending so even a
	// partial PutFuture failure cannot leave a stale future deadline cached.
	t.coldNextPromoteMS.Store(0)
	hints, err := t.cold.PutFuture(t.vshard, coldItems)
	if err != nil {
		t.recordColdFatalErr(err)
		rollbackStaged()
		putDone = true
		return len(droppedHandles), droppedBytes, err, true
	}
	putAppended = true
	t.hasEverSpilled.Store(true)

	var putErr error
	if t.coldIdx != nil {
		idxEntries := make([]ColdIndexEntry, len(staged))
		for i := range staged {
			ci := &staged[i].ci
			var hint coldqueue.ColdLocHint
			if i < len(hints) {
				hint = hints[i]
			}
			idxEntries[i] = ColdIndexEntry{
				ItemIDHash:  ci.ItemIDHash,
				GroupID:     ci.GroupID,
				PointerHash: ci.PointerHash,
				AtMS:        ci.AtMS,
				EnqueueLSN:  ci.EnqueueLSN,
				MutLSN:      coldItemMutLSN(ci),
				ColdLoc:     hint,
				IsWheel:     true,
				ItemID:      ci.ItemID,
			}
		}
		t.coldItemBloomAddEntries(idxEntries)
		if putErr = t.coldIdx.PutBatch(t.currentSpillEpoch.Load(), idxEntries); putErr != nil {
			t.recordColdIdxFatalErr(putErr)
		} else {
			t.coldSpillSeq.Add(1)
		}
	}
	cleanupStaged()
	putDone = true
	if putErr != nil {
		return len(droppedHandles) + len(coldItems), droppedBytes + stagedBytes, putErr, true
	}
	if t.coldPtrEvictionEnabled && t.coldIdx != nil {
		seenEvict := make(map[queue.PointerKey]struct{})
		for i := range staged {
			ptr := staged[i].ent.Pointer
			if _, dup := seenEvict[ptr]; dup {
				continue
			}
			seenEvict[ptr] = struct{}{}
			if _, evErr := t.tryEvictPointerUnderColdGateLocked(ptr); evErr != nil {
				t.recordColdIdxRetryErr(evErr)
			}
		}
	}
	return len(droppedHandles) + len(coldItems), droppedBytes + stagedBytes, nil, len(batch) < 256 || hadReadErr
}
