package coldqueue

import (
	"context"
	"math"
	"sort"

	"github.com/inngest/inngest/pkg/statestore/sim"
)

const (
	defragSharedMinAgeMS     int64 = 60 * 1000 // 60s
	defaultDefragMaxScrubBlk int   = 4
)

func recordDefragDropped(stats *DefragStats, ownerKind uint8, dropped []ColdItem) {
	if stats == nil || len(dropped) == 0 {
		return
	}
	for _, it := range dropped {
		stats.DroppedKeys = append(stats.DroppedKeys, coldIndexKeyOf(it))
		if ownerKind == SlotOwnerFIFO {
			if stats.DroppedFIFOByPtr == nil {
				stats.DroppedFIFOByPtr = make(map[PointerHash]int64)
			}
			stats.DroppedFIFOByPtr[it.PointerHash]++
		} else {
			if stats.DroppedWheelByPtr == nil {
				stats.DroppedWheelByPtr = make(map[PointerHash]int64)
			}
			stats.DroppedWheelByPtr[it.PointerHash]++
		}
	}
}

// DefragStep compacts <25%-live 0x11 shared blocks (age >= 60s) and <10%-live
// sparse canceled 0x10/0x12 dedicated blocks, skipping pinned blocks, preserving
// exact SeqNum ordering, and freeing reclaimed source blocks in O(1).
func (s *ODirectFIFOWheelStore) DefragStep(
	ctx context.Context,
	nowMS int64,
	isCanceled TombstoneCheck,
) (int, error) {
	var isDead ItemTombstoneCheck
	if isCanceled != nil {
		isDead = func(item *ColdItem) bool {
			return isCanceled(item.GroupID, item.ItemIDHash, item.EnqueueLSN)
		}
	}
	st, err := s.DefragStepItems(ctx, DefragOptions{NowMS: nowMS}, isDead)
	return st.BlocksReclaimed, err
}

// DefragStepItems compacts sparse sealed 0x11/0x10/0x12 blocks and (when
// opts.MaxDeadLSN > 0) scrubs up to opts.MaxScrubBlocks sealed blocks whose
// minimum live segment LSN <= opts.MaxDeadLSN, using ItemTombstoneCheck and
// reporting exact per-pointer dropped counts and DroppedKeys.
func (s *ODirectFIFOWheelStore) DefragStepItems(
	ctx context.Context,
	opts DefragOptions,
	isDead ItemTombstoneCheck,
) (DefragStats, error) {
	var stats DefragStats
	if err := ctx.Err(); err != nil {
		return stats, err
	}

	maxScrub := opts.MaxScrubBlocks
	if maxScrub <= 0 {
		maxScrub = defaultDefragMaxScrubBlk
	}

	type defragCand struct {
		blockID   uint32
		scrubOnly bool
	}
	type scrubCand struct {
		blockID   uint32
		blockType BlockType
		minLSN    uint64
	}

	// Collect candidate block IDs under s.mu (deterministic order).
	s.mu.Lock()
	if err := s.checkOpenLocked(); err != nil {
		s.mu.Unlock()
		return stats, err
	}
	var sharedCands []defragCand
	var dedCands []defragCand
	var scrubCands []scrubCand

	for id, meta := range s.blocks {
		if meta.State != BlockStateSealed || meta.PinnedCount > 0 || meta.ReadPins > 0 {
			continue
		}
		switch meta.BlockType {
		case BlockTypeFIFOSharedSlab:
			if meta.LiveSlots > 0 &&
				meta.LiveSlots*4 < SharedSlotsPerBlock &&
				opts.NowMS-meta.CreatedAtMS >= defragSharedMinAgeMS {
				sharedCands = append(sharedCands, defragCand{blockID: id})
			} else if opts.MaxDeadLSN > 0 && isDead != nil && meta.LiveSlots > 0 {
				var minLiveLSN uint64
				for _, sl := range meta.Slots {
					if sl != nil && sl.live && sl.consumedIdx < sl.totalItems &&
						sl.minEnqueueLSN > 0 && sl.minEnqueueLSN != math.MaxUint64 {
						if minLiveLSN == 0 || sl.minEnqueueLSN < minLiveLSN {
							minLiveLSN = sl.minEnqueueLSN
						}
					}
				}
				if minLiveLSN > 0 && minLiveLSN <= opts.MaxDeadLSN {
					scrubCands = append(scrubCands, scrubCand{
						blockID:   id,
						blockType: BlockTypeFIFOSharedSlab,
						minLSN:    minLiveLSN,
					})
				}
			}
		case BlockTypeFIFODedicated, BlockTypeWheelBucket:
			if meta.TotalItems > 0 && meta.LiveItems*10 < meta.TotalItems {
				dedCands = append(dedCands, defragCand{blockID: id})
			} else if opts.MaxDeadLSN > 0 && isDead != nil &&
				meta.MinEnqueueLSN > 0 && meta.MinEnqueueLSN != math.MaxUint64 &&
				meta.MinEnqueueLSN <= opts.MaxDeadLSN {
				scrubCands = append(scrubCands, scrubCand{
					blockID:   id,
					blockType: meta.BlockType,
					minLSN:    meta.MinEnqueueLSN,
				})
			}
		}
	}
	s.mu.Unlock()

	sort.Slice(sharedCands, func(i, j int) bool { return sharedCands[i].blockID < sharedCands[j].blockID })
	sort.Slice(dedCands, func(i, j int) bool { return dedCands[i].blockID < dedCands[j].blockID })
	if len(scrubCands) > 0 {
		sort.Slice(scrubCands, func(i, j int) bool {
			if scrubCands[i].minLSN != scrubCands[j].minLSN {
				return scrubCands[i].minLSN < scrubCands[j].minLSN
			}
			return scrubCands[i].blockID < scrubCands[j].blockID
		})
		if len(scrubCands) > maxScrub {
			scrubCands = scrubCands[:maxScrub]
		}
		for _, sc := range scrubCands {
			if sc.blockType == BlockTypeFIFOSharedSlab {
				sharedCands = append(sharedCands, defragCand{blockID: sc.blockID, scrubOnly: true})
			} else {
				dedCands = append(dedCands, defragCand{blockID: sc.blockID, scrubOnly: true})
			}
		}
	}

	for _, cand := range sharedCands {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		ok, err := s.defragSharedBlock(ctx, cand.blockID, cand.scrubOnly, isDead, &stats)
		if err != nil {
			return stats, err
		}
		if ok {
			stats.BlocksReclaimed++
		}
	}

	for _, cand := range dedCands {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		ok, err := s.defragDedicatedBlock(ctx, cand.blockID, cand.scrubOnly, isDead, &stats)
		if err != nil {
			return stats, err
		}
		if ok {
			stats.BlocksReclaimed++
		}
	}

	return stats, nil
}

// defragCopyRecoverableLocked reports whether a compacted copy of seg can
// replace seg after a crash.  a compacted copy starts at seg's consumed index.
// recovery keeps the original copy when it belongs to the latest 0x13
// checkpoint's LiveBlockCuts or when a pop offset in that checkpoint names it,
// so a copy cut past a consumed index that no checkpoint records would lose the
// items in between.
func (s *ODirectFIFOWheelStore) defragCopyRecoverableLocked(seg *coldSegRef) bool {
	return seg.consumedIdx == 0 || s.checkpointCutIncludesSegLocked(seg) || s.checkpointNamesSegLocked(seg)
}

func (s *ODirectFIFOWheelStore) defragSharedBlock(ctx context.Context, blockID uint32, scrubOnly bool, isDead ItemTombstoneCheck, stats *DefragStats) (bool, error) {
	type slotSnap struct {
		seg         *coldSegRef
		slotIdx     uint16
		consumedIdx uint32
	}

	// Step 1: Pin the source 0x11 block and snapshot its live slots.
	s.mu.Lock()
	if err := s.checkOpenLocked(); err != nil {
		s.mu.Unlock()
		return false, err
	}
	meta, ok := s.blocks[blockID]
	if !ok || meta.State != BlockStateSealed || meta.PinnedCount > 0 || meta.ReadPins > 0 {
		s.mu.Unlock()
		return false, nil
	}
	origMeta := meta
	snapGen := s.resetGen
	blockEpoch := meta.BlockEpoch
	var snaps []slotSnap
	for i := 0; i < SharedSlotsPerBlock; i++ {
		if sl := meta.Slots[i]; sl != nil && sl.live {
			snaps = append(snaps, slotSnap{
				seg:         sl,
				slotIdx:     uint16(i),
				consumedIdx: sl.consumedIdx,
			})
		}
	}
	meta.ReadPins++
	s.beginOffLockIOLocked()
	s.mu.Unlock()

	// Step 2: Outside s.mu, read each live slot from disk (with activeOffLockIO taken),
	// release activeOffLockIO, then filter via isCanceled.
	type rawSlotRead struct {
		snap  slotSnap
		items []ColdItem
	}
	rawReads := make([]rawSlotRead, 0, len(snaps))
	var totalBytesRead int64
	var readErr error
	for _, sn := range snaps {
		if err := ctx.Err(); err != nil {
			readErr = err
			break
		}
		items, nRead, err := s.readDiskSegmentItems(blockID, blockEpoch, BlockTypeFIFOSharedSlab, sn.slotIdx, 0)
		totalBytesRead += nRead
		if err != nil {
			readErr = err
			break
		}
		rawReads = append(rawReads, rawSlotRead{snap: sn, items: items})
	}
	if readErr != nil {
		s.mu.Lock()
		s.endOffLockIOLocked()
		if s.resetGen == snapGen {
			s.bytesRead += totalBytesRead
			if m, exists := s.blocks[blockID]; exists && m == origMeta {
				m.ReadPins--
				s.maybeRecycleDeferredLocked(m)
			}
		}
		s.mu.Unlock()
		return false, readErr
	}
	if isDead != nil {
		s.mu.Lock()
		s.endOffLockIOLocked()
		s.mu.Unlock()
	}

	type slotResult struct {
		snap      slotSnap
		surviving []ColdItem
		dropped   []ColdItem
	}
	results := make([]slotResult, 0, len(rawReads))
	totalDropped := 0
	totalSurviving := 0
	for _, rr := range rawReads {
		var live []ColdItem
		var dropped []ColdItem
		for idx := int(rr.snap.consumedIdx); idx < len(rr.items); idx++ {
			it := rr.items[idx]
			if isDead != nil && isDead(&rr.items[idx]) {
				dropped = append(dropped, it)
				continue
			}
			live = append(live, it)
		}
		totalDropped += len(dropped)
		totalSurviving += len(live)
		results = append(results, slotResult{snap: rr.snap, surviving: live, dropped: dropped})
	}

	// Step 3: Under s.mu, write surviving slots to a fresh 0x11 block, swap chain pointers,
	// yield before retiring source, and retire the old 0x11 block in O(1).
	s.mu.Lock()
	if isDead == nil {
		s.endOffLockIOLocked()
	}
	if s.resetGen == snapGen {
		s.bytesRead += totalBytesRead
	}
	if err := s.checkOpenLocked(); err != nil {
		if s.resetGen == snapGen {
			if curMeta, exists := s.blocks[blockID]; exists && curMeta == origMeta {
				curMeta.ReadPins--
				s.maybeRecycleDeferredLocked(curMeta)
			}
		}
		s.mu.Unlock()
		return false, err
	}

	meta, ok = s.blocks[blockID]
	if s.resetGen != snapGen || !ok || meta != origMeta || meta.State != BlockStateSealed || meta.PinnedCount > 0 {
		if s.resetGen == snapGen && ok && meta == origMeta {
			meta.ReadPins--
			s.maybeRecycleDeferredLocked(meta)
		}
		s.mu.Unlock()
		return false, nil
	}

	if scrubOnly && totalSurviving > 0 && totalDropped == 0 {
		meta.ReadPins--
		s.maybeRecycleDeferredLocked(meta)
		s.mu.Unlock()
		return false, nil
	}

	// Check no concurrent pop/drop invalidated our snapshot mid-defrag, and
	// verify every slot that will emit a compacted copy is crash-recoverable.
	for _, res := range results {
		if res.snap.seg.live && res.snap.seg.consumedIdx != res.snap.consumedIdx {
			// Concurrent consumer progressed this slot; skip this block for now.
			meta.ReadPins--
			s.maybeRecycleDeferredLocked(meta)
			s.mu.Unlock()
			return false, nil
		}
		if res.snap.seg.live && len(res.surviving) > 0 && !s.defragCopyRecoverableLocked(res.snap.seg) {
			meta.ReadPins--
			s.maybeRecycleDeferredLocked(meta)
			s.mu.Unlock()
			return false, nil
		}
	}

	// Ensure destination 0x11 writer is NOT the source block itself.
	for _, res := range results {
		orig := res.snap.seg
		if !orig.live {
			continue
		}
		if len(res.surviving) == 0 {
			// All remaining items were canceled; simply retire this slot without
			// decrementing or clamping meta.LiveItems (deferred DecrementBlockLiveItems
			// for items in this slot may still be in flight).
			orig.live = false
			s.unlinkSegLocked(orig)
			meta.Slots[res.snap.slotIdx] = nil
			if meta.LiveSlots > 0 {
				meta.LiveSlots--
			}
			s.recordRetiredSlotLocked(orig.blockID, orig.blockEpoch, res.snap.slotIdx)
			recordDefragDropped(stats, orig.ownerKind, res.dropped)
			continue
		}
		newSeg, err := s.writeCompactedSharedSlotLocked(orig, res.surviving)
		if newSeg != nil {
			// Re-verify orig wasn't concurrently consumed/retired while writeCompactedSharedSlotLocked unlocked s.mu.
			curMeta, exists := s.blocks[blockID]
			if s.resetGen != snapGen || !exists || curMeta != meta || !orig.live || orig.consumedIdx != res.snap.consumedIdx {
				if s.resetGen == snapGen {
					s.retireSegLocked(newSeg)
					if exists && curMeta == meta {
						meta.ReadPins--
						s.maybeRecycleDeferredLocked(meta)
					}
				}
				s.unlockAndDispatchLocked()
				return false, err
			}
			s.replaceSegLocked(orig, newSeg)
			recordDefragDropped(stats, orig.ownerKind, res.dropped)
			if s.hasLocHandlerLocked(orig.vshard) {
				hint := ColdLocHint{
					BlockID:    newSeg.blockID,
					BlockEpoch: newSeg.blockEpoch,
					SlotOrPage: newSeg.slotIdx,
					BlockType:  BlockTypeFIFOSharedSlab,
					Valid:      true,
				}
				for _, it := range res.surviving {
					s.recordItemMoveLocked(orig.vshard, orig.ownerKind, it, orig.blockID, orig.blockEpoch, hint)
				}
			}
			orig.live = false
			meta.Slots[res.snap.slotIdx] = nil
			if meta.LiveSlots > 0 {
				meta.LiveSlots--
			}
			s.recordRetiredSlotLocked(orig.blockID, orig.blockEpoch, res.snap.slotIdx)
		}
		if err != nil {
			if s.resetGen == snapGen {
				if curMeta, exists := s.blocks[blockID]; exists && curMeta == meta {
					meta.ReadPins--
					s.maybeRecycleDeferredLocked(meta)
				}
			}
			s.unlockAndDispatchLocked()
			return false, err
		}
	}

	// Reclaim old 0x11 block if all slots were moved/retired.
	if meta.LiveSlots > 0 {
		meta.ReadPins--
		s.maybeRecycleDeferredLocked(meta)
		s.unlockAndDispatchLocked()
		return false, nil
	}

	// Keep ReadPins taken across BuggifyYield so no concurrent recycle can happen
	// before the yield; call BuggifyYield strictly outside s.mu.
	s.unlockAndDispatchLocked()
	sim.BuggifyYield("coldqueue.defrag.before_recycle")
	s.mu.Lock()
	curMeta, ok := s.blocks[blockID]
	if s.resetGen == snapGen && ok && curMeta == meta {
		meta.ReadPins--
	}
	if s.closed || s.needsCatchup || s.resetGen != snapGen || !ok || curMeta != meta || meta.State != BlockStateSealed {
		if s.resetGen == snapGen && ok && curMeta == meta {
			s.maybeRecycleDeferredLocked(meta)
		}
		s.mu.Unlock()
		return false, nil
	}
	freed := s.freeBlockLocked(blockID, true)
	if freed {
		s.defragCycles++
	}
	s.mu.Unlock()
	return freed, nil
}

func (s *ODirectFIFOWheelStore) defragDedicatedBlock(ctx context.Context, blockID uint32, scrubOnly bool, isDead ItemTombstoneCheck, stats *DefragStats) (bool, error) {
	// Step 1: Pin source 0x10/0x12 block and snapshot state.
	s.mu.Lock()
	if err := s.checkOpenLocked(); err != nil {
		s.mu.Unlock()
		return false, err
	}
	meta, ok := s.blocks[blockID]
	if !ok || meta.State != BlockStateSealed || meta.PinnedCount > 0 || meta.ReadPins > 0 || meta.Seg == nil || !meta.Seg.live {
		s.mu.Unlock()
		return false, nil
	}
	origMeta := meta
	snapGen := s.resetGen
	orig := meta.Seg
	blockEpoch := meta.BlockEpoch
	blockType := meta.BlockType
	usedPages := orig.usedPages
	snapConsumed := orig.consumedIdx
	meta.ReadPins++
	s.beginOffLockIOLocked()
	s.mu.Unlock()

	if err := ctx.Err(); err != nil {
		s.mu.Lock()
		s.endOffLockIOLocked()
		if s.resetGen == snapGen {
			if m, exists := s.blocks[blockID]; exists && m == origMeta {
				m.ReadPins--
				s.maybeRecycleDeferredLocked(m)
			}
		}
		s.mu.Unlock()
		return false, err
	}

	// Step 2: Read items (under activeOffLockIO), release activeOffLockIO,
	// then evaluate isDead outside s.mu.
	items, nRead, err := s.readDiskSegmentItems(blockID, blockEpoch, blockType, 0, usedPages)
	if err != nil {
		s.mu.Lock()
		s.endOffLockIOLocked()
		if s.resetGen == snapGen {
			s.bytesRead += nRead
			if m, exists := s.blocks[blockID]; exists && m == origMeta {
				m.ReadPins--
				s.maybeRecycleDeferredLocked(m)
			}
		}
		s.mu.Unlock()
		return false, err
	}
	if isDead != nil {
		s.mu.Lock()
		s.endOffLockIOLocked()
		s.mu.Unlock()
	}

	var surviving []ColdItem
	var dropped []ColdItem
	var survivingBytes int
	for idx := int(snapConsumed); idx < len(items); idx++ {
		it := items[idx]
		if isDead != nil && isDead(&items[idx]) {
			dropped = append(dropped, it)
			continue
		}
		sz, err := encodedColdItemSize(it)
		if err != nil {
			s.mu.Lock()
			if isDead == nil {
				s.endOffLockIOLocked()
			}
			if s.resetGen == snapGen {
				if m, exists := s.blocks[blockID]; exists && m == origMeta {
					m.ReadPins--
					s.maybeRecycleDeferredLocked(m)
				}
			}
			s.mu.Unlock()
			return false, err
		}
		surviving = append(surviving, it)
		survivingBytes += sz
	}

	// Step 3: Under s.mu, verify no concurrent mutation, write compacted replacement,
	// swap chain reference, yield before retiring source, and retire the old block in O(1).
	s.mu.Lock()
	if isDead == nil {
		s.endOffLockIOLocked()
	}
	if s.resetGen == snapGen {
		s.bytesRead += nRead
	}
	if err := s.checkOpenLocked(); err != nil {
		if s.resetGen == snapGen {
			if curMeta, exists := s.blocks[blockID]; exists && curMeta == origMeta {
				curMeta.ReadPins--
				s.maybeRecycleDeferredLocked(curMeta)
			}
		}
		s.mu.Unlock()
		return false, err
	}

	meta, ok = s.blocks[blockID]
	if s.resetGen != snapGen || !ok || meta != origMeta || meta.State != BlockStateSealed || meta.PinnedCount > 0 || !orig.live || orig.consumedIdx != snapConsumed {
		if s.resetGen == snapGen && ok && meta == origMeta {
			meta.ReadPins--
			s.maybeRecycleDeferredLocked(meta)
		}
		s.mu.Unlock()
		return false, nil
	}

	if len(surviving) == 0 {
		meta.ReadPins--
		freed := s.retireSegLocked(orig)
		recordDefragDropped(stats, orig.ownerKind, dropped)
		if freed {
			s.defragCycles++
		}
		s.mu.Unlock()
		return freed, nil
	}

	if scrubOnly && len(dropped) == 0 {
		meta.ReadPins--
		s.maybeRecycleDeferredLocked(meta)
		s.mu.Unlock()
		return false, nil
	}

	if !s.defragCopyRecoverableLocked(orig) {
		meta.ReadPins--
		s.maybeRecycleDeferredLocked(meta)
		s.mu.Unlock()
		return false, nil
	}

	var newSeg *coldSegRef
	var dedHints []ColdLocHint
	if survivingBytes <= SharedSlotPayloadCap {
		newSeg, err = s.writeCompactedSharedSlotLocked(orig, surviving)
	} else {
		newSeg, dedHints, err = s.writeCompactedDedicatedBlockLocked(orig, surviving)
	}
	recordDedRelocationsLocked := func() {
		if !s.hasLocHandlerLocked(orig.vshard) || newSeg == nil {
			return
		}
		if newSeg.blockType == BlockTypeFIFOSharedSlab {
			hint := ColdLocHint{
				BlockID:    newSeg.blockID,
				BlockEpoch: newSeg.blockEpoch,
				SlotOrPage: newSeg.slotIdx,
				BlockType:  BlockTypeFIFOSharedSlab,
				Valid:      true,
			}
			for _, it := range surviving {
				s.recordItemMoveLocked(orig.vshard, orig.ownerKind, it, orig.blockID, orig.blockEpoch, hint)
			}
			return
		}
		for i, it := range surviving {
			var hint ColdLocHint
			if i < len(dedHints) {
				hint = dedHints[i]
			}
			s.recordItemMoveLocked(orig.vshard, orig.ownerKind, it, orig.blockID, orig.blockEpoch, hint)
		}
	}
	if err != nil {
		if newSeg != nil {
			// Re-check whether orig is still unchanged before swapping.
			if curMeta, exists := s.blocks[blockID]; s.resetGen == snapGen && exists && curMeta == meta && orig.live && orig.consumedIdx == snapConsumed {
				// Slot data is already durable and recorded in destination meta.Slots;
				// complete pointer swap so destination slot is never orphaned.
				s.replaceSegLocked(orig, newSeg)
				recordDefragDropped(stats, orig.ownerKind, dropped)
				recordDedRelocationsLocked()
				orig.live = false
				meta.Seg = nil
				meta.ReadPins--
				s.freeBlockLocked(blockID, true)
			} else if s.resetGen == snapGen {
				s.retireSegLocked(newSeg)
				if curMeta, exists := s.blocks[blockID]; exists && curMeta == meta {
					meta.ReadPins--
					s.maybeRecycleDeferredLocked(meta)
				}
			}
			s.unlockAndDispatchLocked()
			return false, err
		}
		if curMeta, exists := s.blocks[blockID]; s.resetGen == snapGen && exists && curMeta == meta {
			meta.ReadPins--
			s.maybeRecycleDeferredLocked(meta)
		}
		s.unlockAndDispatchLocked()
		return false, err
	}

	// Re-check orig wasn't concurrently consumed/retired while writing replacement off s.mu.
	if curMeta, exists := s.blocks[blockID]; s.resetGen != snapGen || !exists || curMeta != meta || meta.State != BlockStateSealed || meta.PinnedCount > 0 || !orig.live || orig.consumedIdx != snapConsumed {
		if s.resetGen == snapGen {
			s.retireSegLocked(newSeg)
			if exists && curMeta == meta {
				meta.ReadPins--
				s.maybeRecycleDeferredLocked(meta)
			}
		}
		s.unlockAndDispatchLocked()
		return false, nil
	}

	s.replaceSegLocked(orig, newSeg)
	recordDefragDropped(stats, orig.ownerKind, dropped)
	recordDedRelocationsLocked()
	orig.live = false
	meta.Seg = nil

	// Keep ReadPins taken across BuggifyYield so no concurrent recycle can happen
	// before the yield; call BuggifyYield strictly outside s.mu.
	s.unlockAndDispatchLocked()
	sim.BuggifyYield("coldqueue.defrag.before_recycle")
	s.mu.Lock()
	curMeta, ok := s.blocks[blockID]
	if s.resetGen == snapGen && ok && curMeta == meta {
		meta.ReadPins--
	}
	if s.closed || s.needsCatchup || s.resetGen != snapGen || !ok || curMeta != meta || meta.State != BlockStateSealed {
		if s.resetGen == snapGen && ok && curMeta == meta {
			s.maybeRecycleDeferredLocked(meta)
		}
		s.mu.Unlock()
		return false, nil
	}
	freed := s.freeBlockLocked(blockID, true)
	if freed {
		s.defragCycles++
	}
	s.mu.Unlock()
	return freed, nil
}

func (s *ODirectFIFOWheelStore) writeCompactedSharedSlotLocked(orig *coldSegRef, items []ColdItem) (*coldSegRef, error) {
	if orig.ownerKind == SlotOwnerFIFO && orig.lane == LanePriority && len(items) > 1 {
		sort.Slice(items, func(i, j int) bool { return comparePriorityItems(items[i], items[j]) })
	}
	parked := orig.ownerKind == SlotOwnerFIFO && orig.parked
	w, err := s.getOrOpenSharedWriterLocked(orig.vshard, parked)
	if err != nil {
		return nil, err
	}

	buf := make([]byte, SharedSlotSize)
	payloadLen := 0
	minAtMS := EmptyWatermarkMS
	maxAtMS := int64(math.MinInt64)
	minGroupTS := int64(math.MaxInt64)
	maxGroupTS := int64(0)
	minLSN := uint64(math.MaxUint64)
	var maxLSN uint64

	for _, it := range items {
		encoded, err := encodeColdItem(buf[SlotHeaderSize:SlotHeaderSize+payloadLen], it)
		if err != nil {
			return nil, err
		}
		payloadLen = len(encoded)
		if it.AtMS < minAtMS {
			minAtMS = it.AtMS
		}
		if it.AtMS > maxAtMS {
			maxAtMS = it.AtMS
		}
		gts := GroupTimestampMS(it.GroupID)
		if gts < minGroupTS {
			minGroupTS = gts
		}
		if gts > maxGroupTS {
			maxGroupTS = gts
		}
		effLSN := effectiveItemLSN(it)
		if effLSN < minLSN {
			minLSN = effLSN
		}
		if effLSN > maxLSN {
			maxLSN = effLSN
		}
	}

	slotIdx := w.nextSlot
	laneOrLevel := uint8(orig.lane)
	ownerKey := uint64(orig.ptr)
	if orig.ownerKind == SlotOwnerWheel {
		laneOrLevel = orig.wheelLevel
		ownerKey = uint64(orig.bucketTimeSec)
	}
	var slotFlags uint16
	if parked {
		slotFlags = uint16(BlockFlagParked)
	}

	encodeSharedSlot(buf, SharedSlotHeader{
		OwnerKind:     orig.ownerKind,
		LaneOrLevel:   laneOrLevel,
		VShard:        orig.vshard,
		BlockEpoch:    w.blockEpoch,
		PointerHash:   orig.ptr,
		BucketTimeSec: orig.bucketTimeSec,
		SeqNum:        orig.seqNum, // preserve exact SeqNum!
		MinAtMS:       minAtMS,
		MaxAtMS:       maxAtMS,
		MinGroupTS:    minGroupTS,
		MaxGroupTS:    maxGroupTS,
		MinEnqueueLSN: minLSN,
		MaxEnqueueLSN: maxLSN,
		ItemCount:     uint32(len(items)),
		ValidBytes:    uint32(payloadLen),
		SlotIdx:       slotIdx,
		Flags:         slotFlags,
	})

	destMeta, ok := s.blocks[w.blockID]
	if !ok || destMeta.State != BlockStateActive {
		return nil, ErrNeedsCatchup
	}

	lsnSpan := uint32(slotDirLSNSpanMax)
	if maxLSN >= minLSN && maxLSN-minLSN < slotDirLSNSpanMax {
		lsnSpan = uint32(maxLSN - minLSN)
	}
	newEntry := SlotDirEntry{
		OwnerKind:     orig.ownerKind,
		LaneOrLevel:   laneOrLevel,
		VShard:        orig.vshard,
		ItemCount:     uint16(len(items)),
		ValidBytes:    uint16(payloadLen),
		OwnerKey:      ownerKey,
		SeqNum:        orig.seqNum,
		MinAtMS:       minAtMS,
		MaxAtMS:       maxAtMS,
		MinGroupTS:    minGroupTS,
		MaxGroupTS:    maxGroupTS,
		MaxEnqueueLSN: maxLSN,
		LSNSpan:       lsnSpan,
	}

	shouldSeal := slotIdx+1 >= SharedSlotsPerBlock
	needsRewrite := w.needsRewrite
	syncedSlot := w.syncedSlot
	destBlockID := w.blockID
	slotOff := int64(PageSize) + int64(slotIdx)*SharedSlotSize
	var dirPage [PageSize]byte
	if shouldSeal {
		var dirFlags uint16
		if parked {
			dirFlags = uint16(BlockFlagParked)
		}
		var dirEntries [SharedSlotsPerBlock]SlotDirEntry
		copy(dirEntries[:slotIdx], w.entries[:slotIdx])
		dirEntries[slotIdx] = newEntry
		dirPage = encodeSlotDirPage(w.blockEpoch, dirFlags, dirEntries[:slotIdx+1])
	}

	ioGen := s.resetGen
	w.ioBusy = true
	ioDone := make(chan struct{})
	w.ioDone = ioDone
	destMeta.ReadPins++
	s.beginOffLockIOLocked()
	s.mu.Unlock()

	var slotSynced bool
	var dirSynced bool
	var syncFailed bool
	var ioErr error
	h, err := s.acquireHandle(destBlockID)
	if err != nil {
		ioErr = err
	} else {
		ioErr = s.pwriteFull(h.file, buf, slotOff)
		if ioErr == nil && needsRewrite && syncedSlot < slotIdx {
			tmpBuf := make([]byte, SharedSlotSize)
			for slot := syncedSlot; slot < slotIdx; slot++ {
				off := int64(PageSize) + int64(slot)*SharedSlotSize
				if _, rerr := s.preadFull(h.file, tmpBuf, off); rerr != nil {
					ioErr = rerr
					break
				}
				if werr := s.pwriteFull(h.file, tmpBuf, off); werr != nil {
					ioErr = werr
					break
				}
			}
		}
		// Fdatasync destination BEFORE caller recycles the source block (crash-atomic!).
		if ioErr == nil {
			if serr := s.io.Fdatasync(h.file); serr != nil {
				ioErr = serr
				syncFailed = true
			} else {
				slotSynced = true
			}
		}
		if ioErr == nil && shouldSeal {
			if werr := s.pwriteFull(h.file, dirPage[:], int64(SealFooterPageIdx)*PageSize); werr != nil {
				ioErr = werr
			} else if serr := s.io.Fdatasync(h.file); serr != nil {
				ioErr = serr
				syncFailed = true
			} else {
				dirSynced = true
			}
		}
		s.releaseHandle(h)
	}

	s.mu.Lock()
	s.endOffLockIOLocked()
	w.ioBusy = false
	w.ioDone = nil
	close(ioDone)

	if s.resetGen != ioGen {
		if ioErr != nil {
			return nil, ioErr
		}
		if err := s.checkOpenLocked(); err != nil {
			return nil, err
		}
		return nil, ErrNeedsCatchup
	}

	curDestMeta, destExists := s.blocks[destBlockID]
	if destExists && curDestMeta == destMeta && curDestMeta.ReadPins > 0 {
		curDestMeta.ReadPins--
	}
	if !destExists || curDestMeta != destMeta {
		return nil, ErrNeedsCatchup
	}
	// Defense-in-depth: never attach a compacted slot if destination is not Active.
	if curDestMeta.State != BlockStateActive {
		s.finishPendingFreeAfterIOLocked(curDestMeta)
		if ioErr != nil {
			return nil, ioErr
		}
		if err := s.checkOpenLocked(); err != nil {
			return nil, err
		}
		return nil, ErrNeedsCatchup
	}

	if !slotSynced {
		if syncFailed {
			w.needsRewrite = true
		}
		s.finishPendingFreeAfterIOLocked(curDestMeta)
		return nil, ioErr
	}

	// Slot write succeeded: block now contains a new live slot, cancelling any
	// deferred-free request raised while earlier slots drained during w.ioBusy.
	curDestMeta.pendingFreeAfterIO = false
	curDestMeta.pendingFreeDeferCkpt = false

	w.needsRewrite = false
	s.bytesWritten += SharedSlotSize
	w.entries[slotIdx] = newEntry
	w.nextSlot = slotIdx + 1
	for slot := w.syncedSlot; slot < w.nextSlot; slot++ {
		if w.entries[slot].MaxEnqueueLSN > s.maxPersistedLSN {
			s.maxPersistedLSN = w.entries[slot].MaxEnqueueLSN
		}
	}
	w.syncedSlot = w.nextSlot

	// Record slot in meta.Slots BEFORE handling Page 1023 seal result so a
	// Page-1023 write/fsync error on slot 61 never orphans slot 61.
	newSeg := &coldSegRef{
		blockID:       w.blockID,
		blockEpoch:    w.blockEpoch,
		blockType:     BlockTypeFIFOSharedSlab,
		slotIdx:       slotIdx,
		seqNum:        orig.seqNum,
		vshard:        orig.vshard,
		ownerKind:     orig.ownerKind,
		ptr:           orig.ptr,
		lane:          orig.lane,
		wheelLevel:    orig.wheelLevel,
		bucketTimeSec: orig.bucketTimeSec,
		parked:        parked,
		minAtMS:       minAtMS,
		maxAtMS:       maxAtMS,
		minGroupTS:    minGroupTS,
		maxGroupTS:    maxGroupTS,
		minEnqueueLSN: minLSN,
		maxEnqueueLSN: maxLSN,
		totalItems:    uint32(len(items)),
		validBytes:    int64(payloadLen),
		sealed:        true,
		live:          true,
	}
	curDestMeta.Slots[slotIdx] = newSeg
	curDestMeta.TotalSlots++
	curDestMeta.LiveSlots++
	curDestMeta.TotalItems += int32(len(items))
	curDestMeta.LiveItems += int32(len(items))
	curDestMeta.ValidBytes += int64(payloadLen)
	if minAtMS < curDestMeta.MinAtMS {
		curDestMeta.MinAtMS = minAtMS
	}
	if maxAtMS > curDestMeta.MaxAtMS {
		curDestMeta.MaxAtMS = maxAtMS
	}
	if minGroupTS < curDestMeta.MinGroupTS {
		curDestMeta.MinGroupTS = minGroupTS
	}
	if maxGroupTS > curDestMeta.MaxGroupTS {
		curDestMeta.MaxGroupTS = maxGroupTS
	}
	if minLSN < curDestMeta.MinEnqueueLSN {
		curDestMeta.MinEnqueueLSN = minLSN
	}
	if maxLSN > curDestMeta.MaxEnqueueLSN {
		curDestMeta.MaxEnqueueLSN = maxLSN
	}

	if shouldSeal {
		if dirSynced {
			s.bytesWritten += PageSize
			if curDestMeta.State == BlockStateActive {
				curDestMeta.State = BlockStateSealed
			}
			ak := sharedActiveKey{vshard: orig.vshard, parked: parked}
			if s.activeShared[ak] == w {
				delete(s.activeShared, ak)
			}
			if curDestMeta.activeWriter == w {
				curDestMeta.activeWriter = nil
			}
		} else {
			if syncFailed {
				w.needsRewrite = true
			}
			s.maybeRecycleDeferredLocked(curDestMeta)
			return newSeg, ioErr
		}
	}
	s.maybeRecycleDeferredLocked(curDestMeta)
	if err := s.checkOpenLocked(); err != nil {
		return newSeg, err
	}
	return newSeg, nil
}

func (s *ODirectFIFOWheelStore) writeCompactedDedicatedBlockLocked(orig *coldSegRef, items []ColdItem) (*coldSegRef, []ColdLocHint, error) {
	if orig.ownerKind == SlotOwnerFIFO && orig.lane == LanePriority && len(items) > 1 {
		sort.Slice(items, func(i, j int) bool { return comparePriorityItems(items[i], items[j]) })
	}

	startGen := s.resetGen
	for s.allocatedDedicatedBufs >= s.maxDedicatedBuffers {
		if err := s.evictOneDedicatedLocked(); err != nil {
			return nil, nil, err
		}
		if s.resetGen != startGen {
			return nil, nil, ErrNeedsCatchup
		}
	}
	allocGen := s.resetGen
	s.allocatedDedicatedBufs++
	reserved := true
	defer func() {
		if reserved {
			if s.resetGen == allocGen && s.allocatedDedicatedBufs > 0 {
				s.allocatedDedicatedBufs--
			}
			s.notifyDedicatedWaitLocked()
		}
	}()

	var hdr BlockHeader
	if orig.ownerKind == SlotOwnerWheel {
		hdr = BlockHeader{
			BlockType:     BlockTypeWheelBucket,
			VShardID:      orig.vshard,
			WheelLevel:    orig.wheelLevel,
			BucketTimeSec: orig.bucketTimeSec,
			SeqNum:        orig.seqNum,
			PrevBlockID:   NoPrevBlockID,
		}
	} else {
		hdr = BlockHeader{
			BlockType:   BlockTypeFIFODedicated,
			LaneID:      orig.lane,
			VShardID:    orig.vshard,
			PointerHash: orig.ptr,
			SeqNum:      orig.seqNum,
			PrevBlockID: NoPrevBlockID,
		}
	}
	meta, err := s.allocateBlockLocked(hdr)
	if err != nil {
		return nil, nil, err
	}
	if s.resetGen != allocGen {
		return nil, nil, ErrNeedsCatchup
	}
	seg := &coldSegRef{
		blockID:       meta.BlockID,
		blockEpoch:    meta.BlockEpoch,
		blockType:     hdr.BlockType,
		seqNum:        orig.seqNum,
		vshard:        orig.vshard,
		ownerKind:     orig.ownerKind,
		ptr:           orig.ptr,
		lane:          orig.lane,
		wheelLevel:    orig.wheelLevel,
		bucketTimeSec: orig.bucketTimeSec,
		minAtMS:       EmptyWatermarkMS,
		maxAtMS:       math.MinInt64,
		minGroupTS:    math.MaxInt64,
		maxGroupTS:    0,
		minEnqueueLSN: math.MaxUint64,
		live:          true,
	}
	meta.Seg = seg
	var db *dedicatedBuf
	if orig.ownerKind == SlotOwnerWheel {
		db = newDedicatedBuf(SlotOwnerWheel, orig.vshard, 0, 0, orig.wheelLevel, orig.bucketTimeSec, meta, seg)
	} else {
		db = newDedicatedBuf(SlotOwnerFIFO, orig.vshard, orig.ptr, orig.lane, 0, 0, meta, seg)
	}
	db.resetGen = allocGen
	reserved = false

	hints := make([]ColdLocHint, len(items))
	for i, it := range items {
		h, ok, err := s.appendToDedicatedLocked(db, it)
		if err != nil || !ok {
			s.detachDedicatedLocked(db)
			s.freeBlockLocked(meta.BlockID, false)
			if err != nil {
				return nil, nil, err
			}
			return nil, nil, ErrItemTooLarge
		}
		hints[i] = h
	}
	if err := s.flushDedicatedLocked(db, true); err != nil {
		s.detachDedicatedLocked(db)
		if s.resetGen == allocGen {
			s.freeBlockLocked(meta.BlockID, false)
		}
		return nil, nil, err
	}
	return seg, hints, nil
}

func (s *ODirectFIFOWheelStore) replaceSegLocked(orig, replacement *coldSegRef) {
	if orig.ownerKind == SlotOwnerFIFO {
		k := ptrLaneKey{vshard: orig.vshard, ptr: orig.ptr, lane: orig.lane}
		if st := s.fifos[k]; st != nil {
			for i, cand := range st.segs {
				if cand == orig {
					st.segs[i] = replacement
					if orig.blockType != BlockTypeFIFOSharedSlab && replacement.blockType == BlockTypeFIFOSharedSlab {
						st.tier1Segs++
					}
					break
				}
			}
			st.tier2Bytes = computeFIFOTier2BytesLocked(st)
		}
		return
	}
	wk := wheelBucketKey{vshard: orig.vshard, level: orig.wheelLevel, bucketTimeSec: orig.bucketTimeSec}
	if wb := s.wheel[wk]; wb != nil {
		for i, cand := range wb.segs {
			if cand == orig {
				wb.segs[i] = replacement
				if orig.blockType != BlockTypeFIFOSharedSlab && replacement.blockType == BlockTypeFIFOSharedSlab {
					wb.tier1Segs++
				}
				break
			}
		}
		if replacement.blockEpoch > wb.maxSegEpoch {
			wb.maxSegEpoch = replacement.blockEpoch
		}
		wb.tier2Bytes = computeWheelTier2BytesLocked(wb)
	}
}
