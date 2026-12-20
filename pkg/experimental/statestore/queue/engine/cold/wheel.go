package coldqueue

import (
	"context"
	"fmt"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

const (
	wheelL0HorizonMS int64 = 60 * 1000
	wheelL1HorizonMS int64 = 3600 * 1000
	wheelL2HorizonMS int64 = 24 * 3600 * 1000

	wheelL3PreCascadeSec int64 = 15 * 60 // 15m before day boundary
	wheelL2PreCascadeSec int64 = 5 * 60  // 5m before hour boundary
)

func floorDivInt64(a, b int64) int64 {
	q := a / b
	r := a % b
	if r != 0 && ((r < 0) != (b < 0)) {
		q--
	}
	return q
}

func bucketTimeSecFor(level uint8, atMS int64) int64 {
	atSec := floorDivInt64(atMS, 1000)
	switch level {
	case WheelLevelL0:
		return atSec
	case WheelLevelL1:
		return floorDivInt64(atSec, 60) * 60
	case WheelLevelL2:
		return floorDivInt64(atSec, 3600) * 3600
	default:
		return floorDivInt64(atSec, 86400) * 86400
	}
}

func selectWheelLevel(atMS, nowMS int64) uint8 {
	delta := atMS - nowMS
	if delta <= wheelL0HorizonMS {
		return WheelLevelL0
	}
	if delta <= wheelL1HorizonMS {
		return WheelLevelL1
	}
	if delta <= wheelL2HorizonMS {
		return WheelLevelL2
	}
	return WheelLevelL3
}

func (s *ODirectFIFOWheelStore) getOrCreateWheelBucketLocked(vshard VShardID, level uint8, bucketSec int64) *wheelBucketState {
	wk := wheelBucketKey{vshard: vshard, level: level, bucketTimeSec: bucketSec}
	wb, ok := s.wheel[wk]
	if !ok {
		nextSeq := uint64(1)
		if wm := s.wheelSeqWatermarks[wk]; wm >= nextSeq {
			nextSeq = wm + 1
		}
		wb = &wheelBucketState{
			vshard:        vshard,
			level:         level,
			bucketTimeSec: bucketSec,
			nextSeqNum:    nextSeq,
		}
		s.wheel[wk] = wb
		s.wheelIndexInsertLocked(vshard, level, bucketSec)
	}
	return wb
}

func computeWheelTier2BytesLocked(wb *wheelBucketState) int64 {
	var total int64
	for _, seg := range wb.segs {
		if seg.live {
			total += seg.validBytes
		}
	}
	if wb.staging != nil && wb.staging.consumedIdx < wb.staging.itemCount {
		total += int64(wb.staging.payloadLen)
	}
	return total
}

func (s *ODirectFIFOWheelStore) maybePruneWheelBucketLocked(wb *wheelBucketState) {
	if wb != nil && len(wb.segs) == 0 && wb.staging == nil && wb.dedicated == nil && wb.allocatingDedicated == nil {
		wk := wheelBucketKey{vshard: wb.vshard, level: wb.level, bucketTimeSec: wb.bucketTimeSec}
		if wb.nextSeqNum > 1 {
			if used := wb.nextSeqNum - 1; used > s.wheelSeqWatermarks[wk] {
				s.wheelSeqWatermarks[wk] = used
			}
			if wb.maxSegEpoch > s.wheelSeqWatermarkBlockEpoch[wk] {
				s.wheelSeqWatermarkBlockEpoch[wk] = wb.maxSegEpoch
			}
		}
		delete(s.wheel, wk)
		s.wheelIndexDeleteLocked(wb.vshard, wb.level, wb.bucketTimeSec)
	}
}

func (s *ODirectFIFOWheelStore) waitWheelBucketReadyLocked(vshard VShardID, level uint8, bucketSec int64) (*wheelBucketState, error) {
	wk := wheelBucketKey{vshard: vshard, level: level, bucketTimeSec: bucketSec}
	for {
		if err := s.checkOpenLocked(); err != nil {
			return nil, err
		}
		if wb := s.wheel[wk]; wb != nil {
			if wb.staging != nil && wb.staging.popping && wb.staging.popDone != nil {
				ch := wb.staging.popDone
				s.mu.Unlock()
				<-ch
				s.mu.Lock()
				continue
			}
			if wb.dedicated != nil && wb.dedicated.flushing && wb.dedicated.flushDone != nil {
				ch := wb.dedicated.flushDone
				s.mu.Unlock()
				<-ch
				s.mu.Lock()
				continue
			}
			if wb.allocatingDedicated != nil {
				ch := wb.allocatingDedicated
				s.mu.Unlock()
				<-ch
				s.mu.Lock()
				continue
			}
		}
		return s.getOrCreateWheelBucketLocked(vshard, level, bucketSec), nil
	}
}

func (s *ODirectFIFOWheelStore) openDedicatedWheelLocked(wb *wheelBucketState) error {
	for wb.allocatingDedicated != nil {
		ch := wb.allocatingDedicated
		s.mu.Unlock()
		<-ch
		s.mu.Lock()
		if err := s.checkOpenLocked(); err != nil {
			return err
		}
		if wb.dedicated != nil {
			return nil
		}
	}
	if wb.dedicated != nil {
		return nil
	}

	startGen := s.resetGen
	allocCh := make(chan struct{})
	wb.allocatingDedicated = allocCh
	defer func() {
		wb.allocatingDedicated = nil
		close(allocCh)
		if s.resetGen == startGen {
			s.maybePruneWheelBucketLocked(wb)
		}
	}()

	// Strictly enforce MaxDedicatedBuffers via LRU eviction (flush & seal oldest)
	// before reserving a dedicated buffer slot.
	for s.allocatedDedicatedBufs >= s.maxDedicatedBuffers {
		if err := s.evictOneDedicatedLocked(); err != nil {
			return err
		}
		if s.resetGen != startGen {
			return ErrNeedsCatchup
		}
		if wb.dedicated != nil {
			return nil
		}
	}
	allocGen := s.resetGen
	s.allocatedDedicatedBufs++
	s.refreshPendingBlockWorkLocked()
	reserved := true
	defer func() {
		if reserved {
			if s.resetGen == allocGen && s.allocatedDedicatedBufs > 0 {
				s.allocatedDedicatedBufs--
			}
			s.refreshPendingBlockWorkLocked()
			s.notifyDedicatedWaitLocked()
		}
	}()

	seq := wb.nextSeqNum
	wb.nextSeqNum++
	prevID := NoPrevBlockID
	if len(wb.segs) > 0 {
		prevID = wb.segs[len(wb.segs)-1].blockID
	}
	hdr := BlockHeader{
		BlockType:     BlockTypeWheelBucket,
		VShardID:      wb.vshard,
		WheelLevel:    wb.level,
		BucketTimeSec: wb.bucketTimeSec,
		SeqNum:        seq,
		PrevBlockID:   prevID,
	}
	meta, err := s.allocateBlockLocked(hdr)
	if err != nil {
		if s.resetGen == allocGen && wb.nextSeqNum == seq+1 {
			wb.nextSeqNum = seq
		}
		return err
	}
	wk := wheelBucketKey{vshard: wb.vshard, level: wb.level, bucketTimeSec: wb.bucketTimeSec}
	if s.resetGen != allocGen || s.wheel[wk] != wb {
		if s.resetGen == allocGen {
			s.freeBlockLocked(meta.BlockID, false)
		}
		return ErrNeedsCatchup
	}

	seg := &coldSegRef{
		blockID:       meta.BlockID,
		blockEpoch:    meta.BlockEpoch,
		blockType:     BlockTypeWheelBucket,
		seqNum:        seq,
		vshard:        wb.vshard,
		ownerKind:     SlotOwnerWheel,
		wheelLevel:    wb.level,
		bucketTimeSec: wb.bucketTimeSec,
		minAtMS:       EmptyWatermarkMS,
		maxAtMS:       math.MinInt64,
		minGroupTS:    math.MaxInt64,
		maxGroupTS:    0,
		minEnqueueLSN: math.MaxUint64,
		live:          true,
	}
	meta.Seg = seg
	wb.segs = append(wb.segs, seg)
	if seg.blockEpoch > wb.maxSegEpoch {
		wb.maxSegEpoch = seg.blockEpoch
	}

	db := newDedicatedBuf(SlotOwnerWheel, wb.vshard, PointerHash{}, 0, wb.level, wb.bucketTimeSec, meta, seg)
	db.resetGen = allocGen
	wb.dedicated = db
	s.addDedicatedLRUReservedLocked(db)
	reserved = false
	s.notifyDedicatedWaitLocked()
	return nil
}

// PutFuture inserts future items into the disk-backed hierarchical timing wheel
// (L0 overflow <= 60s, L1 1m, L2 1h, L3 1d) using Tier-1 64 KiB staging slabs
// and promoting heavy buckets (>= PromoteThresholdBytes / 32 slots) to
// dedicated 4 MiB 0x12 blocks.
func (s *ODirectFIFOWheelStore) PutFuture(vshard VShardID, items []ColdItem) ([]ColdLocHint, error) {
	if len(items) == 0 {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkOpenLocked(); err != nil {
		return nil, err
	}

	nowMS := s.clock.NowMS()
	hints := make([]ColdLocHint, len(items))
	// Track batch indices per staging slab so flushes backfill exact 0x11 hints.
	slabBatch := make(map[*stagingSlab][]int)

	for i, item := range items {
		level := selectWheelLevel(item.AtMS, nowMS)
		bsec := bucketTimeSecFor(level, item.AtMS)
		hint, err := s.putWheelItemLocked(vshard, level, bsec, item, i, hints, slabBatch)
		if err != nil {
			return nil, err
		}
		hints[i] = hint
	}
	return hints, nil
}

func (s *ODirectFIFOWheelStore) putWheelItemLocked(
	vshard VShardID,
	level uint8,
	bucketSec int64,
	item ColdItem,
	itemIdx int,
	hints []ColdLocHint,
	slabBatch map[*stagingSlab][]int,
) (ColdLocHint, error) {
	recSize, err := encodedColdItemSize(item)
	if err != nil {
		return ColdLocHint{}, err
	}

	for {
		wb, err := s.waitWheelBucketReadyLocked(vshard, level, bucketSec)
		if err != nil {
			return ColdLocHint{}, err
		}

		shouldPromote := wb.dedicated == nil &&
			(recSize > SharedSlotPayloadCap ||
				wb.tier2Bytes >= s.promoteThresholdBytes ||
				wb.tier1Segs >= defaultPromoteThresholdSegs ||
				sim.BuggifyHit("coldqueue.wheel.promote_early", 0.05))
		if shouldPromote && (s.allocatedDedicatedBufs < s.maxDedicatedBuffers || recSize > SharedSlotPayloadCap) {
			if wb.staging != nil {
				oldSlab := wb.staging
				seg, err := s.flushStagingSlabLocked(oldSlab, false)
				if err != nil {
					return ColdLocHint{}, err
				}
				if seg != nil && slabBatch != nil {
					for _, idx := range slabBatch[oldSlab] {
						hints[idx] = ColdLocHint{
							BlockID:    seg.blockID,
							BlockEpoch: seg.blockEpoch,
							SlotOrPage: seg.slotIdx,
							BlockType:  BlockTypeFIFOSharedSlab,
							Valid:      true,
						}
					}
					delete(slabBatch, oldSlab)
				}
				continue
			}
			if err := s.openDedicatedWheelLocked(wb); err != nil {
				return ColdLocHint{}, err
			}
			continue
		}

		if wb.dedicated != nil {
			// in simulation only, seal a 0x12 block early.  the next item in the
			// bucket opens a new block, so a later copy of an item can land in a
			// different block from its older copy.
			if wb.dedicated.totalItems > 0 && sim.BuggifyHit("coldqueue.wheel.seal_dedicated_early", 0.05) {
				if err := s.flushDedicatedLocked(wb.dedicated, true); err != nil {
					return ColdLocHint{}, err
				}
				continue
			}
			hint, ok, err := s.appendToDedicatedLocked(wb.dedicated, item)
			if err != nil {
				return ColdLocHint{}, err
			}
			if !ok {
				if wb.dedicated.totalItems == 0 {
					return ColdLocHint{}, ErrItemTooLarge
				}
				// Current 0x12 block is full: flush & seal, then restart the loop so
				// waitWheelBucketReadyLocked and promotion flush any concurrent staging
				// slab before opening a fresh 0x12 block.
				if err := s.flushDedicatedLocked(wb.dedicated, true); err != nil {
					return ColdLocHint{}, err
				}
				continue
			}
			wb.tier2Bytes += int64(recSize)
			return hint, nil
		}

		// Tier-1 staging slab -> 0x11 shared block.
		if wb.staging == nil {
			slab, err := s.allocStagingSlabLocked(SlotOwnerWheel, vshard, PointerHash{}, 0, false, level, bucketSec)
			if err != nil {
				return ColdLocHint{}, err
			}
			wbCur := s.wheel[wheelBucketKey{vshard: vshard, level: level, bucketTimeSec: bucketSec}]
			if wbCur == nil || wbCur != wb || wbCur.staging != nil || wbCur.dedicated != nil || wbCur.allocatingDedicated != nil {
				s.detachStagingSlabLocked(slab)
				continue
			}
			wb.staging = slab
		}
		// in simulation only, flush a staging slab before it is full, so the
		// items after it go to a new 0x11 slot.
		if wb.staging.payloadLen+recSize > SharedSlotPayloadCap ||
			(wb.staging.itemCount > 0 && sim.BuggifyHit("coldqueue.wheel.flush_staging_early", 0.1)) {
			oldSlab := wb.staging
			seg, err := s.flushStagingSlabLocked(oldSlab, false)
			if err != nil {
				return ColdLocHint{}, err
			}
			if seg != nil && slabBatch != nil {
				for _, idx := range slabBatch[oldSlab] {
					hints[idx] = ColdLocHint{
						BlockID:    seg.blockID,
						BlockEpoch: seg.blockEpoch,
						SlotOrPage: seg.slotIdx,
						BlockType:  BlockTypeFIFOSharedSlab,
						Valid:      true,
					}
				}
				delete(slabBatch, oldSlab)
			}
			continue
		}

		if err := appendToStagingSlab(wb.staging, item); err != nil {
			return ColdLocHint{}, err
		}
		s.touchStagingLRULocked(wb.staging)
		wb.tier2Bytes += int64(recSize)
		if slabBatch != nil && itemIdx >= 0 {
			slabBatch[wb.staging] = append(slabBatch[wb.staging], itemIdx)
		}
		return ColdLocHint{}, nil
	}
}

// AdvanceWheel cascades L3->L2->L1 (using zero-copy whole-block fast-forward
// whenever a sealed 0x12 block fits into a single child bucket) and streams due
// items (AtMS <= deadlineMS) from L1 and L0 to onDue without s.mu locked.
func (s *ODirectFIFOWheelStore) AdvanceWheel(
	ctx context.Context,
	vshard VShardID,
	nowMS int64,
	budget CascadeBudget,
	isCanceled ItemTombstoneCheck,
	onDue func(batch []ColdItem, stormMode bool) error,
) (int, int, error) {
	st, err := s.AdvanceWheelWithStats(ctx, vshard, nowMS, budget, isCanceled, onDue)
	return st.Promoted, st.Skipped, err
}

func recordWheelSkip(stats *AdvanceWheelStats, keys []ColdIndexKey) {
	if len(keys) == 0 {
		return
	}
	if stats.SkippedByPtr == nil {
		stats.SkippedByPtr = make(map[PointerHash]int64)
	}
	stats.Skipped += len(keys)
	for _, k := range keys {
		stats.SkippedByPtr[k.PointerHash]++
		stats.SkippedKeys = append(stats.SkippedKeys, k)
	}
}

// AdvanceWheelWithStats cascades L3->L2->L1 and streams due items from L1 and
// L0 to onDue, returning promoted counts plus per-pointer skip counts and exact
// ColdIndexKeys for every item skipped by isCanceled.
func (s *ODirectFIFOWheelStore) AdvanceWheelWithStats(
	ctx context.Context,
	vshard VShardID,
	nowMS int64,
	budget CascadeBudget,
	isCanceled ItemTombstoneCheck,
	onDue func(batch []ColdItem, stormMode bool) error,
) (AdvanceWheelStats, error) {
	var stats AdvanceWheelStats
	if onDue == nil {
		return stats, fmt.Errorf("%w: nil onDue callback", ErrInvalidArg)
	}
	deadlineMS := nowMS
	if budget.PromoteDeadlineMS > 0 {
		deadlineMS = budget.PromoteDeadlineMS
	}
	deadlineSec := floorDivInt64(deadlineMS, 1000)

	var promotedBytes int64
	var cascadedItems int
	var cascadedBytes int64

	// cascade L3 -> L2 (with 15m pre-cascade lead time).
	var cascadeBudgetHit bool
	var err error
	cascadedItems, cascadedBytes, cascadeBudgetHit, err = s.cascadeLevel(
		ctx, vshard, WheelLevelL3, WheelLevelL2,
		deadlineSec+wheelL3PreCascadeSec,
		budget, cascadedItems, cascadedBytes,
		isCanceled, &stats,
	)
	if err != nil {
		return stats, err
	}

	// cascade L2 -> L1 (with 5m pre-cascade lead time).
	// L3 and L2 use a separate budget for cascades so large L3/L2
	// pre-cascades hitting CascadeBudget never starve already-due L1/L0 items.
	var l2BudgetHit bool
	if !cascadeBudgetHit {
		_, _, l2BudgetHit, err = s.cascadeLevel(
			ctx, vshard, WheelLevelL2, WheelLevelL1,
			deadlineSec+wheelL2PreCascadeSec,
			budget, cascadedItems, cascadedBytes,
			isCanceled, &stats,
		)
		if err != nil {
			return stats, err
		}
	}

	// stream due L1 and L0 buckets one block/slot at a time to onDue.
	promoteBudgetHit := false
	for _, level := range []uint8{WheelLevelL1, WheelLevelL0} {
		pBytes, byteCapHit, err := s.promoteDueLevel(
			ctx, vshard, level, deadlineMS, deadlineSec,
			budget, promotedBytes, isCanceled, onDue, &stats,
		)
		promotedBytes += pBytes
		if err != nil {
			return stats, err
		}
		if byteCapHit {
			promoteBudgetHit = true
			break
		}
		if budget.MaxItems > 0 && stats.Promoted >= budget.MaxItems {
			promoteBudgetHit = true
			break
		}
		if budget.MaxBytes > 0 && promotedBytes >= budget.MaxBytes && stats.Promoted > 0 {
			promoteBudgetHit = true
			break
		}
	}
	stats.BudgetHit = cascadeBudgetHit || l2BudgetHit || promoteBudgetHit

	// Compute the earliest deadlineSec at which any remaining wheel bucket
	// (L0/L1 promote or L2/L3 pre-cascade) can become eligible so callers can
	// skip redundant AdvanceWheel calls until work is actually due.
	s.mu.Lock()
	if openErr := s.checkOpenLocked(); openErr != nil {
		s.mu.Unlock()
		return stats, openErr
	}
	levelOffsets := [4]struct {
		level  uint8
		preSec int64
	}{
		{WheelLevelL0, 0},
		{WheelLevelL1, 0},
		{WheelLevelL2, wheelL2PreCascadeSec},
		{WheelLevelL3, wheelL3PreCascadeSec},
	}
	for _, lo := range levelOffsets {
		if bsec, ok := s.wheelIndexNextLocked(vshard, lo.level, math.MinInt64, math.MaxInt64); ok {
			var eligSec int64
			if bsec < math.MinInt64+lo.preSec {
				eligSec = math.MinInt64
			} else {
				eligSec = bsec - lo.preSec
			}
			if !stats.HasNextBucket || eligSec < stats.NextPromoteDeadlineSec {
				stats.HasNextBucket = true
				stats.NextPromoteDeadlineSec = eligSec
			}
		}
	}
	stats.ScheduleKnown = true
	s.mu.Unlock()

	return stats, nil
}

func (s *ODirectFIFOWheelStore) cascadeLevel(
	ctx context.Context,
	vshard VShardID,
	srcLevel uint8,
	dstLevel uint8,
	maxBucketSec int64,
	budget CascadeBudget,
	cascadedItems int,
	cascadedBytes int64,
	isCanceled ItemTombstoneCheck,
	stats *AdvanceWheelStats,
) (int, int64, bool, error) {
	budgetExhausted := func() bool {
		if budget.MaxItems > 0 && cascadedItems >= budget.MaxItems {
			return true
		}
		if budget.MaxBytes > 0 && cascadedBytes >= budget.MaxBytes && cascadedItems > 0 {
			return true
		}
		return false
	}

	minSec := int64(math.MinInt64)
	for {
		s.mu.Lock()
		if err := s.checkOpenLocked(); err != nil {
			s.mu.Unlock()
			return cascadedItems, cascadedBytes, false, err
		}
		bsec, ok := s.wheelIndexNextLocked(vshard, srcLevel, minSec, maxBucketSec)
		s.mu.Unlock()
		if !ok {
			return cascadedItems, cascadedBytes, false, nil
		}

		for {
			if err := ctx.Err(); err != nil {
				return cascadedItems, cascadedBytes, false, err
			}

			s.mu.Lock()
			if err := s.checkOpenLocked(); err != nil {
				s.mu.Unlock()
				return cascadedItems, cascadedBytes, false, err
			}
			wb := s.wheel[wheelBucketKey{vshard: vshard, level: srcLevel, bucketTimeSec: bsec}]
			if wb == nil {
				s.mu.Unlock()
				break
			}
			for len(wb.segs) > 0 && !wb.segs[0].live {
				wb.segs = wb.segs[1:]
			}

			if len(wb.segs) > 0 {
				seg := wb.segs[0]
				meta := s.blocks[seg.blockID]
				if meta == nil || (meta.State != BlockStateActive && meta.State != BlockStateSealed) {
					seg.live = false
					wb.segs = wb.segs[1:]
					s.maybePruneWheelBucketLocked(wb)
					s.mu.Unlock()
					continue
				}

				// Zero-copy whole-block fast-forward check for 0x12 blocks!
				// O(1) RAM relink with zero disk I/O, so it does not consume cascade budget.
				if seg.blockType == BlockTypeWheelBucket && seg.sealed && seg.consumedIdx == 0 && seg.totalItems > 0 {
					childMin := bucketTimeSecFor(dstLevel, seg.minAtMS)
					childMax := bucketTimeSecFor(dstLevel, seg.maxAtMS)
					if childMin == childMax {
						// O(1) RAM relink + fast-forward map update: ZERO block read/write I/O!
						if seg.blockEpoch > wb.maxSegEpoch {
							wb.maxSegEpoch = seg.blockEpoch
						}
						wb.segs = wb.segs[1:]
						wb.tier2Bytes = computeWheelTier2BytesLocked(wb)
						s.maybePruneWheelBucketLocked(wb)

						dstWB := s.getOrCreateWheelBucketLocked(vshard, dstLevel, childMin)
						seg.wheelLevel = dstLevel
						seg.bucketTimeSec = childMin
						seg.seqNum = dstWB.nextSeqNum
						dstWB.nextSeqNum++
						dstWB.segs = append(dstWB.segs, seg)
						if seg.blockEpoch > dstWB.maxSegEpoch {
							dstWB.maxSegEpoch = seg.blockEpoch
						}
						dstWB.tier2Bytes = computeWheelTier2BytesLocked(dstWB)

						meta.WheelLevel = dstLevel
						meta.BucketTimeSec = childMin
						s.wheelFastFwds[seg.blockID] = WheelFastForwardEntry{
							BlockID:       seg.blockID,
							BlockEpoch:    seg.blockEpoch,
							VShard:        vshard,
							WheelLevel:    dstLevel,
							BucketTimeSec: childMin,
						}
						s.fastForwards++
						s.refreshPendingBlockWorkLocked()
						s.mu.Unlock()
						continue
					}
				}

				if budgetExhausted() {
					s.mu.Unlock()
					return cascadedItems, cascadedBytes, true, nil
				}

				// Otherwise read segment (either from active dedicatedBuf in RAM or disk),
				// filter tombstones outside s.mu, re-insert into dstLevel, and update/free source.
				consumedIdx := seg.consumedIdx
				blockID := seg.blockID
				blockEpoch := seg.blockEpoch
				blockType := seg.blockType
				slotIdx := seg.slotIdx
				usedPages := seg.usedPages

				var items []ColdItem
				itemBaseIdx := consumedIdx
				hasItems := false
				if wb.dedicated != nil && wb.dedicated.seg == seg {
					if wb.dedicated.flushing && wb.dedicated.flushDone != nil {
						ch := wb.dedicated.flushDone
						s.mu.Unlock()
						select {
						case <-ch:
							continue
						case <-ctx.Done():
							return cascadedItems, cascadedBytes, false, ctx.Err()
						}
					}
					// Decode RAM items and seal+detach wb.dedicated BEFORE unlocking s.mu
					// so concurrent PutFuture opens a fresh wb.dedicated and newly appended
					// items are never destroyed by retireSegLocked(seg).
					var ramErr error
					items, ramErr = decodeDedicatedRAMItemsFrom(wb.dedicated.buf, wb.dedicated.curPage, wb.dedicated.curPageOff, int(itemBaseIdx))
					if ramErr != nil {
						s.mu.Unlock()
						return cascadedItems, cascadedBytes, false, ramErr
					}
					if ferr := s.flushDedicatedLocked(wb.dedicated, true); ferr != nil {
						s.mu.Unlock()
						return cascadedItems, cascadedBytes, false, ferr
					}
					if !seg.live {
						s.mu.Unlock()
						continue
					}
					meta = s.blocks[seg.blockID]
					if meta == nil || (meta.State != BlockStateActive && meta.State != BlockStateSealed) {
						seg.live = false
						s.mu.Unlock()
						continue
					}
					consumedIdx = seg.consumedIdx
					hasItems = true
				}
				snapGen := s.resetGen
				origMeta := meta
				ioActive := !hasItems
				meta.ReadPins++
				if ioActive {
					s.beginOffLockIOLocked()
				}
				s.mu.Unlock()

				var bytesRead int64
				var readErr error
				if !hasItems {
					itemBaseIdx = consumedIdx
					items, bytesRead, readErr = s.readDiskSegmentItemsFrom(blockID, blockEpoch, blockType, slotIdx, usedPages, int(consumedIdx))
				}
				if readErr != nil {
					s.mu.Lock()
					if ioActive {
						s.endOffLockIOLocked()
					}
					if s.resetGen == snapGen {
						if m, ok := s.blocks[blockID]; ok && m == origMeta {
							m.ReadPins--
							s.maybeRecycleDeferredLocked(m)
						}
					}
					s.mu.Unlock()
					return cascadedItems, cascadedBytes, false, readErr
				}
				if ioActive && isCanceled != nil {
					s.mu.Lock()
					s.endOffLockIOLocked()
					ioActive = false
					s.mu.Unlock()
				}

				type cascadeEntry struct {
					origIdx    uint32
					skipped    bool
					skippedKey ColdIndexKey
					item       ColdItem
				}
				var entries []cascadeEntry
				endIdx := int(consumedIdx)
				budgetHit := false
				startRel := 0
				if consumedIdx > itemBaseIdx {
					startRel = int(consumedIdx - itemBaseIdx)
				}
				for rel := startRel; rel < len(items); rel++ {
					idx := int(itemBaseIdx) + rel
					it := items[rel]
					itBytes := int64(ItemRecordOverhead + len(it.ItemID) + len(it.ConstraintKeys) + len(it.Payload))
					if budget.MaxBytes > 0 && cascadedItems > 0 && cascadedBytes+itBytes > budget.MaxBytes {
						budgetHit = true
						break
					}
					if isCanceled != nil && isCanceled(&items[rel]) {
						entries = append(entries, cascadeEntry{
							origIdx:    uint32(idx),
							skipped:    true,
							skippedKey: coldIndexKeyOf(it),
						})
					} else {
						entries = append(entries, cascadeEntry{
							origIdx: uint32(idx),
							item:    it,
						})
					}
					cascadedItems++
					cascadedBytes += itBytes
					endIdx = idx + 1
					if (budget.MaxItems > 0 && cascadedItems >= budget.MaxItems) ||
						(budget.MaxBytes > 0 && cascadedBytes >= budget.MaxBytes) {
						budgetHit = true
						break
					}
				}
				nextMinAtMS := EmptyWatermarkMS
				remRel := endIdx - int(itemBaseIdx)
				if remRel < 0 {
					remRel = 0
				}
				for rel := remRel; rel < len(items); rel++ {
					if items[rel].AtMS < nextMinAtMS {
						nextMinAtMS = items[rel].AtMS
					}
				}

				s.mu.Lock()
				if ioActive {
					s.endOffLockIOLocked()
				}
				if s.resetGen == snapGen {
					s.bytesRead += bytesRead
				}
				// Keep origMeta.ReadPins held across the putWheelItemLocked loop so
				// off-lock destination flushes cannot allow origMeta to recycle under us.
				releasePin := func() {
					if s.resetGen == snapGen {
						if m, ok := s.blocks[blockID]; ok && m == origMeta {
							if m.ReadPins > 0 {
								m.ReadPins--
							}
							s.maybeRecycleDeferredLocked(m)
						}
					}
				}
				if err := s.checkOpenLocked(); err != nil {
					releasePin()
					s.mu.Unlock()
					return cascadedItems, cascadedBytes, false, err
				}
				if s.resetGen != snapGen {
					s.mu.Unlock()
					return cascadedItems, cascadedBytes, false, ErrNeedsCatchup
				}
				if !seg.live {
					releasePin()
					s.mu.Unlock()
					continue
				}

				var skippedSoFar []ColdIndexKey
				lastCompletedIdx := int(consumedIdx)
				commitPartial := func() {
					if s.resetGen == snapGen && seg.live && lastCompletedIdx > int(consumedIdx) {
						prevConsumed := seg.consumedIdx
						if uint32(lastCompletedIdx) > prevConsumed {
							seg.consumedIdx = uint32(lastCompletedIdx)
							if m, ok := s.blocks[blockID]; ok && m == origMeta {
								m.decLiveItemsLocked(int32(seg.consumedIdx - prevConsumed))
							}
						}
					}
					recordWheelSkip(stats, skippedSoFar)
				}

				for _, ent := range entries {
					if !seg.live {
						break
					}
					if ent.origIdx < seg.consumedIdx {
						if int(ent.origIdx)+1 > lastCompletedIdx {
							lastCompletedIdx = int(ent.origIdx) + 1
						}
						continue
					}
					if ent.skipped {
						skippedSoFar = append(skippedSoFar, ent.skippedKey)
						lastCompletedIdx = int(ent.origIdx) + 1
						continue
					}
					childSec := bucketTimeSecFor(dstLevel, ent.item.AtMS)
					if _, err := s.putWheelItemLocked(vshard, dstLevel, childSec, ent.item, -1, nil, nil); err != nil {
						commitPartial()
						releasePin()
						s.mu.Unlock()
						return cascadedItems, cascadedBytes, false, err
					}
					if s.resetGen != snapGen {
						recordWheelSkip(stats, skippedSoFar)
						s.mu.Unlock()
						return cascadedItems, cascadedBytes, false, ErrNeedsCatchup
					}
					lastCompletedIdx = int(ent.origIdx) + 1
					if err := s.checkOpenLocked(); err != nil {
						commitPartial()
						releasePin()
						s.mu.Unlock()
						return cascadedItems, cascadedBytes, false, err
					}
				}
				if s.resetGen == snapGen && seg.live {
					prevConsumed := seg.consumedIdx
					if uint32(endIdx) > prevConsumed {
						seg.consumedIdx = uint32(endIdx)
						if m, ok := s.blocks[blockID]; ok && m == origMeta {
							m.decLiveItemsLocked(int32(seg.consumedIdx - prevConsumed))
						}
					}
					if m, ok := s.blocks[blockID]; ok && m == origMeta {
						if seg.consumedIdx >= seg.totalItems {
							s.retireSegLocked(seg)
						} else if seg.consumedIdx == uint32(endIdx) && nextMinAtMS != EmptyWatermarkMS {
							seg.minAtMS = nextMinAtMS
						}
					}
				}
				recordWheelSkip(stats, skippedSoFar)
				releasePin()
				s.mu.Unlock()
				if budgetHit {
					return cascadedItems, cascadedBytes, true, nil
				}
				continue
			}

			// Cascade staging slab in RAM if present. Keep wb.staging attached (with
			// popping=true) until all items succeed in putWheelItemLocked so errors
			// never silently drop items.
			if wb.staging != nil {
				if budgetExhausted() {
					s.mu.Unlock()
					return cascadedItems, cascadedBytes, true, nil
				}
				slab := wb.staging
				if slab.popping && slab.popDone != nil {
					ch := slab.popDone
					s.mu.Unlock()
					select {
					case <-ch:
						continue
					case <-ctx.Done():
						return cascadedItems, cascadedBytes, false, ctx.Err()
					}
				}
				consumedIdx := slab.consumedIdx
				items, decErr := decodeColdItemStreamFrom(slab.buf[SlotHeaderSize:SlotHeaderSize+slab.payloadLen], int(consumedIdx))
				if decErr != nil {
					s.mu.Unlock()
					return cascadedItems, cascadedBytes, false, decErr
				}
				snapGen := s.resetGen
				slab.popping = true
				popDone := make(chan struct{})
				slab.popDone = popDone
				s.mu.Unlock()

				type cascadeEntry struct {
					origIdx    uint32
					skipped    bool
					skippedKey ColdIndexKey
					item       ColdItem
				}
				var entries []cascadeEntry
				endIdx := int(consumedIdx)
				budgetHit := false
				for rel := 0; rel < len(items); rel++ {
					idx := int(consumedIdx) + rel
					it := items[rel]
					itBytes := int64(ItemRecordOverhead + len(it.ItemID) + len(it.ConstraintKeys) + len(it.Payload))
					if budget.MaxBytes > 0 && cascadedItems > 0 && cascadedBytes+itBytes > budget.MaxBytes {
						budgetHit = true
						break
					}
					if isCanceled != nil && isCanceled(&items[rel]) {
						entries = append(entries, cascadeEntry{
							origIdx:    uint32(idx),
							skipped:    true,
							skippedKey: coldIndexKeyOf(it),
						})
					} else {
						entries = append(entries, cascadeEntry{
							origIdx: uint32(idx),
							item:    it,
						})
					}
					cascadedItems++
					cascadedBytes += itBytes
					endIdx = idx + 1
					if (budget.MaxItems > 0 && cascadedItems >= budget.MaxItems) ||
						(budget.MaxBytes > 0 && cascadedBytes >= budget.MaxBytes) {
						budgetHit = true
						break
					}
				}
				nextMinAtMS := EmptyWatermarkMS
				for rel := endIdx - int(consumedIdx); rel < len(items); rel++ {
					if items[rel].AtMS < nextMinAtMS {
						nextMinAtMS = items[rel].AtMS
					}
				}

				s.mu.Lock()
				releasePop := func() {
					if slab.popDone == popDone {
						slab.popping = false
						slab.popDone = nil
						close(popDone)
					}
				}
				if err := s.checkOpenLocked(); err != nil {
					releasePop()
					s.mu.Unlock()
					return cascadedItems, cascadedBytes, false, err
				}
				if s.resetGen != snapGen {
					releasePop()
					s.mu.Unlock()
					return cascadedItems, cascadedBytes, false, ErrNeedsCatchup
				}
				var skippedSoFar []ColdIndexKey
				for _, ent := range entries {
					if slab.detached {
						break
					}
					if ent.origIdx < slab.consumedIdx {
						continue
					}
					if ent.skipped {
						skippedSoFar = append(skippedSoFar, ent.skippedKey)
						if ent.origIdx+1 > slab.consumedIdx {
							slab.consumedIdx = ent.origIdx + 1
						}
						continue
					}
					childSec := bucketTimeSecFor(dstLevel, ent.item.AtMS)
					if _, err := s.putWheelItemLocked(vshard, dstLevel, childSec, ent.item, -1, nil, nil); err != nil {
						recordWheelSkip(stats, skippedSoFar)
						releasePop()
						s.mu.Unlock()
						return cascadedItems, cascadedBytes, false, err
					}
					if s.resetGen != snapGen {
						recordWheelSkip(stats, skippedSoFar)
						releasePop()
						s.mu.Unlock()
						return cascadedItems, cascadedBytes, false, ErrNeedsCatchup
					}
					if !slab.detached && ent.origIdx+1 > slab.consumedIdx {
						slab.consumedIdx = ent.origIdx + 1
					}
					if err := s.checkOpenLocked(); err != nil {
						recordWheelSkip(stats, skippedSoFar)
						releasePop()
						s.mu.Unlock()
						return cascadedItems, cascadedBytes, false, err
					}
				}
				if !slab.detached && uint32(endIdx) > slab.consumedIdx {
					slab.consumedIdx = uint32(endIdx)
				}
				recordWheelSkip(stats, skippedSoFar)
				if curWB := s.wheel[wheelBucketKey{vshard: vshard, level: srcLevel, bucketTimeSec: bsec}]; curWB != nil && curWB.staging == slab {
					if slab.consumedIdx >= slab.itemCount {
						s.detachStagingSlabLocked(slab)
						curWB.tier2Bytes = computeWheelTier2BytesLocked(curWB)
						s.maybePruneWheelBucketLocked(curWB)
					} else if slab.consumedIdx == uint32(endIdx) && nextMinAtMS != EmptyWatermarkMS {
						slab.minAtMS = nextMinAtMS
					}
				}
				releasePop()
				s.mu.Unlock()
				if budgetHit {
					return cascadedItems, cascadedBytes, true, nil
				}
				continue
			}

			s.maybePruneWheelBucketLocked(wb)
			s.mu.Unlock()
			break
		}

		if bsec == math.MaxInt64 {
			return cascadedItems, cascadedBytes, false, nil
		}
		minSec = bsec + 1
	}
}

func (s *ODirectFIFOWheelStore) promoteDueLevel(
	ctx context.Context,
	vshard VShardID,
	level uint8,
	deadlineMS int64,
	deadlineSec int64,
	budget CascadeBudget,
	alreadyBytes int64,
	isCanceled ItemTombstoneCheck,
	onDue func(batch []ColdItem, stormMode bool) error,
	stats *AdvanceWheelStats,
) (int64, bool, error) {
	var promotedBytes int64
	byteBudgetHit := false

	budgetHit := func() bool {
		if byteBudgetHit {
			return true
		}
		if budget.MaxItems > 0 && stats.Promoted >= budget.MaxItems {
			return true
		}
		if budget.MaxBytes > 0 && alreadyBytes+promotedBytes >= budget.MaxBytes && stats.Promoted > 0 {
			return true
		}
		return false
	}

	minSec := int64(math.MinInt64)
	first := true
	for {
		if !first && budgetHit() {
			break
		}
		s.mu.Lock()
		if err := s.checkOpenLocked(); err != nil {
			s.mu.Unlock()
			return promotedBytes, byteBudgetHit, err
		}
		if budgetHit() {
			s.mu.Unlock()
			break
		}
		first = false
		bsec, ok := s.wheelIndexNextLocked(vshard, level, minSec, deadlineSec)
		if !ok {
			s.mu.Unlock()
			break
		}
		wb := s.wheel[wheelBucketKey{vshard: vshard, level: level, bucketTimeSec: bsec}]
		if wb == nil {
			s.mu.Unlock()
			if bsec == math.MaxInt64 {
				break
			}
			minSec = bsec + 1
			continue
		}
		stormMode := level == WheelLevelL1 && computeWheelTier2BytesLocked(wb) >= s.stormThresholdBytes
		s.mu.Unlock()

		if err := func() (retErr error) {
			var deferredSameBucket []ColdItem
			reinsertDeferred := func() error {
				if len(deferredSameBucket) == 0 {
					return nil
				}
				s.mu.Lock()
				defer s.mu.Unlock()
				if s.closed || s.needsCatchup {
					return nil
				}
				for i, fit := range deferredSameBucket {
					fsec := bucketTimeSecFor(WheelLevelL0, fit.AtMS)
					if _, perr := s.putWheelItemLocked(vshard, WheelLevelL0, fsec, fit, -1, nil, nil); perr != nil {
						deferredSameBucket = deferredSameBucket[i:]
						return perr
					}
				}
				deferredSameBucket = nil
				return nil
			}
			// Always re-insert any deferredSameBucket items even on early error return.
			defer func() {
				if rerr := reinsertDeferred(); rerr != nil && retErr == nil {
					retErr = rerr
				}
			}()

			for !budgetHit() {
				if err := ctx.Err(); err != nil {
					return err
				}

				s.mu.Lock()
				if err := s.checkOpenLocked(); err != nil {
					s.mu.Unlock()
					return err
				}
				wb := s.wheel[wheelBucketKey{vshard: vshard, level: level, bucketTimeSec: bsec}]
				if wb == nil {
					s.mu.Unlock()
					break
				}
				for len(wb.segs) > 0 && !wb.segs[0].live {
					wb.segs = wb.segs[1:]
				}

				if len(wb.segs) > 0 {
					seg := wb.segs[0]
					meta := s.blocks[seg.blockID]
					if meta == nil || (meta.State != BlockStateActive && meta.State != BlockStateSealed) {
						seg.live = false
						wb.segs = wb.segs[1:]
						s.maybePruneWheelBucketLocked(wb)
						s.mu.Unlock()
						continue
					}

					consumedIdx := seg.consumedIdx
					blockID := seg.blockID
					blockEpoch := seg.blockEpoch
					blockType := seg.blockType
					slotIdx := seg.slotIdx
					usedPages := seg.usedPages

					var items []ColdItem
					itemBaseIdx := consumedIdx
					hasItems := false
					if wb.dedicated != nil && wb.dedicated.seg == seg {
						if wb.dedicated.flushing && wb.dedicated.flushDone != nil {
							ch := wb.dedicated.flushDone
							s.mu.Unlock()
							select {
							case <-ch:
								continue
							case <-ctx.Done():
								return ctx.Err()
							}
						}
						// Seal & detach wb.dedicated BEFORE unlocking s.mu so concurrent
						// PutFuture opens a fresh wb.dedicated and cannot lose items.
						var ramErr error
						items, ramErr = decodeDedicatedRAMItemsFrom(wb.dedicated.buf, wb.dedicated.curPage, wb.dedicated.curPageOff, int(itemBaseIdx))
						if ramErr != nil {
							s.mu.Unlock()
							return ramErr
						}
						if ferr := s.flushDedicatedLocked(wb.dedicated, true); ferr != nil {
							s.mu.Unlock()
							return ferr
						}
						if !seg.live {
							s.mu.Unlock()
							continue
						}
						meta = s.blocks[seg.blockID]
						if meta == nil || (meta.State != BlockStateActive && meta.State != BlockStateSealed) {
							seg.live = false
							s.mu.Unlock()
							continue
						}
						consumedIdx = seg.consumedIdx
						hasItems = true
					}
					snapGen := s.resetGen
					origMeta := meta
					ioActive := !hasItems
					meta.ReadPins++
					if ioActive {
						s.beginOffLockIOLocked()
					}
					s.mu.Unlock()

					var bytesRead int64
					var readErr error
					if !hasItems {
						itemBaseIdx = consumedIdx
						items, bytesRead, readErr = s.readDiskSegmentItemsFrom(blockID, blockEpoch, blockType, slotIdx, usedPages, int(consumedIdx))
					}
					if readErr != nil {
						s.mu.Lock()
						if ioActive {
							s.endOffLockIOLocked()
						}
						if s.resetGen == snapGen {
							if m, ok := s.blocks[blockID]; ok && m == origMeta {
								m.ReadPins--
								s.maybeRecycleDeferredLocked(m)
							}
						}
						s.mu.Unlock()
						return readErr
					}
					if ioActive {
						// Always end activeOffLockIO before isCanceled/onDue callbacks.
						s.mu.Lock()
						s.endOffLockIOLocked()
						s.mu.Unlock()
					}

					var dueBatch []ColdItem
					var futureItems []ColdItem
					var localSkippedKeys []ColdIndexKey
					var localBytes int64
					newConsumedIdx := consumedIdx

					startRel := 0
					if consumedIdx > itemBaseIdx {
						startRel = int(consumedIdx - itemBaseIdx)
					}
					for rel := startRel; rel < len(items); rel++ {
						idx := int(itemBaseIdx) + rel
						it := items[rel]
						if isCanceled != nil && isCanceled(&items[rel]) {
							localSkippedKeys = append(localSkippedKeys, coldIndexKeyOf(it))
							newConsumedIdx = uint32(idx + 1)
							continue
						}
						if it.AtMS > deadlineMS {
							futureItems = append(futureItems, it)
							newConsumedIdx = uint32(idx + 1)
							continue
						}
						itBytes := int64(ItemRecordOverhead + len(it.ItemID) + len(it.ConstraintKeys) + len(it.Payload))
						if budget.MaxBytes > 0 && stats.Promoted+len(dueBatch) > 0 && alreadyBytes+promotedBytes+localBytes+itBytes > budget.MaxBytes {
							byteBudgetHit = true
							break
						}
						dueBatch = append(dueBatch, it)
						localBytes += itBytes
						newConsumedIdx = uint32(idx + 1)
						if budget.MaxItems > 0 && stats.Promoted+len(dueBatch) >= budget.MaxItems {
							break
						}
					}

					// Invoke onDue OUTSIDE s.mu so callbacks can safely call AppendFIFO!
					if len(dueBatch) > 0 {
						if err := onDue(dueBatch, stormMode); err != nil {
							s.mu.Lock()
							if s.resetGen == snapGen {
								if m, ok := s.blocks[blockID]; ok && m == origMeta {
									m.ReadPins--
									s.maybeRecycleDeferredLocked(m)
								}
							}
							s.mu.Unlock()
							return err
						}
					}

					stats.Promoted += len(dueBatch)
					recordWheelSkip(stats, localSkippedKeys)
					promotedBytes += localBytes

					s.mu.Lock()
					if s.resetGen == snapGen {
						s.bytesRead += bytesRead
						if m, ok := s.blocks[blockID]; ok && m == origMeta {
							m.ReadPins--
						}
					}
					if err := s.checkOpenLocked(); err != nil {
						if s.resetGen == snapGen {
							if m, ok := s.blocks[blockID]; ok && m == origMeta {
								s.maybeRecycleDeferredLocked(m)
							}
						}
						s.mu.Unlock()
						return err
					}
					if s.resetGen != snapGen {
						s.mu.Unlock()
						return ErrNeedsCatchup
					}
					// Re-insert any items whose AtMS > deadlineMS into L0 (1s buckets).
					for _, fit := range futureItems {
						fsec := bucketTimeSecFor(WheelLevelL0, fit.AtMS)
						if level == WheelLevelL0 && fsec == bsec {
							deferredSameBucket = append(deferredSameBucket, fit)
							continue
						}
						if _, err := s.putWheelItemLocked(vshard, WheelLevelL0, fsec, fit, -1, nil, nil); err != nil {
							if s.resetGen == snapGen {
								if m, ok := s.blocks[blockID]; ok && m == origMeta {
									s.maybeRecycleDeferredLocked(m)
								}
							}
							s.mu.Unlock()
							return err
						}
					}
					if s.resetGen == snapGen && seg.live {
						if newConsumedIdx > seg.consumedIdx {
							seg.consumedIdx = newConsumedIdx
						}
						if m, ok := s.blocks[blockID]; ok && m == origMeta {
							m.decLiveItemsLocked(int32(len(dueBatch) + len(futureItems) + len(localSkippedKeys)))
							if seg.consumedIdx >= seg.totalItems || (seg.blockType == BlockTypeWheelBucket && m.LiveItems <= 0) {
								s.retireSegLocked(seg)
							}
						}
					}
					if s.resetGen == snapGen {
						if m, ok := s.blocks[blockID]; ok && m == origMeta {
							s.maybeRecycleDeferredLocked(m)
						}
					}
					s.mu.Unlock()
					continue
				}

				// Drain staging slab in RAM if present (keeping popping=true across onDue).
				if wb.staging != nil {
					slab := wb.staging
					if slab.popping && slab.popDone != nil {
						ch := slab.popDone
						s.mu.Unlock()
						select {
						case <-ch:
							continue
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					consumedIdx := slab.consumedIdx
					items, decErr := decodeColdItemStreamFrom(slab.buf[SlotHeaderSize:SlotHeaderSize+slab.payloadLen], int(consumedIdx))
					if decErr != nil {
						s.mu.Unlock()
						return decErr
					}
					slab.popping = true
					popDone := make(chan struct{})
					slab.popDone = popDone
					s.mu.Unlock()

					var dueBatch []ColdItem
					var futureItems []ColdItem
					var localSkippedKeys []ColdIndexKey
					var localBytes int64
					newConsumedIdx := consumedIdx

					for rel := 0; rel < len(items); rel++ {
						idx := int(consumedIdx) + rel
						it := items[rel]
						if isCanceled != nil && isCanceled(&items[rel]) {
							localSkippedKeys = append(localSkippedKeys, coldIndexKeyOf(it))
							newConsumedIdx = uint32(idx + 1)
							continue
						}
						if it.AtMS > deadlineMS {
							futureItems = append(futureItems, it)
							newConsumedIdx = uint32(idx + 1)
							continue
						}
						itBytes := int64(ItemRecordOverhead + len(it.ItemID) + len(it.ConstraintKeys) + len(it.Payload))
						if budget.MaxBytes > 0 && stats.Promoted+len(dueBatch) > 0 && alreadyBytes+promotedBytes+localBytes+itBytes > budget.MaxBytes {
							byteBudgetHit = true
							break
						}
						dueBatch = append(dueBatch, it)
						localBytes += itBytes
						newConsumedIdx = uint32(idx + 1)
						if budget.MaxItems > 0 && stats.Promoted+len(dueBatch) >= budget.MaxItems {
							break
						}
					}

					if len(dueBatch) > 0 {
						if err := onDue(dueBatch, stormMode); err != nil {
							s.mu.Lock()
							slab.popping = false
							slab.popDone = nil
							close(popDone)
							s.mu.Unlock()
							return err
						}
					}

					stats.Promoted += len(dueBatch)
					recordWheelSkip(stats, localSkippedKeys)
					promotedBytes += localBytes

					s.mu.Lock()
					releasePop := func() {
						if slab.popDone == popDone {
							slab.popping = false
							slab.popDone = nil
							close(popDone)
						}
					}
					for _, fit := range futureItems {
						fsec := bucketTimeSecFor(WheelLevelL0, fit.AtMS)
						if level == WheelLevelL0 && fsec == bsec {
							deferredSameBucket = append(deferredSameBucket, fit)
							continue
						}
						if _, err := s.putWheelItemLocked(vshard, WheelLevelL0, fsec, fit, -1, nil, nil); err != nil {
							releasePop()
							s.mu.Unlock()
							return err
						}
					}
					if curWB := s.wheel[wheelBucketKey{vshard: vshard, level: level, bucketTimeSec: bsec}]; curWB != nil && curWB.staging == slab {
						if newConsumedIdx > slab.consumedIdx {
							slab.consumedIdx = newConsumedIdx
						}
						if slab.consumedIdx >= slab.itemCount {
							s.detachStagingSlabLocked(slab)
							curWB.tier2Bytes = computeWheelTier2BytesLocked(curWB)
							s.maybePruneWheelBucketLocked(curWB)
						}
					}
					releasePop()
					s.mu.Unlock()
					break
				}

				s.maybePruneWheelBucketLocked(wb)
				s.mu.Unlock()
				break
			}
			return reinsertDeferred()
		}(); err != nil {
			return promotedBytes, byteBudgetHit, err
		}

		// Advancing strictly past bsec ensures deferredSameBucket items
		// re-inserted into L0 bucket bsec never cause promoteDueLevel to loop.
		if bsec == math.MaxInt64 {
			break
		}
		minSec = bsec + 1
	}

	return promotedBytes, byteBudgetHit, nil
}
