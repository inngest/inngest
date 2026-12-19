package coldqueue

import (
	"context"
	"fmt"
	"math"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// TrimDeadHead reads unconsumed items from the head of (vshard, ptr, lane)
// (disk segments + RAM staging slab), advancing consumedIdx and decrementing
// meta.LiveItems only for consecutive leading items where isDead(&item) is
// true, stopping immediately at the first live item or maxItems. Fully drained
// segments/blocks are retired with deferUntilCkpt=true.
func (s *ODirectFIFOWheelStore) TrimDeadHead(
	ctx context.Context,
	vshard VShardID,
	ptr PointerHash,
	lane LaneID,
	maxItems int,
	isDead ItemTombstoneCheck,
) (TrimStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if lane != LanePriority && lane != LaneNormal {
		return TrimStats{}, fmt.Errorf("%w: invalid lane %d", ErrInvalidArg, lane)
	}
	var stats TrimStats
	stats.NewWatermarkMS = EmptyWatermarkMS

	if maxItems <= 0 || isDead == nil {
		s.mu.Lock()
		if err := s.checkOpenLocked(); err != nil {
			s.mu.Unlock()
			return stats, err
		}
		stats.NewWatermarkMS = s.coldWatermarkLocked(vshard, ptr, lane)
		stats.ColdEmpty = stats.NewWatermarkMS == EmptyWatermarkMS
		s.mu.Unlock()
		return stats, nil
	}

	finalizeStats := func() {
		s.mu.Lock()
		if !s.closed && !s.needsCatchup {
			stats.NewWatermarkMS = s.coldWatermarkLocked(vshard, ptr, lane)
			stats.ColdEmpty = stats.NewWatermarkMS == EmptyWatermarkMS
		}
		s.mu.Unlock()
	}

	for stats.ItemsTrimmed < maxItems {
		if err := ctx.Err(); err != nil {
			finalizeStats()
			return stats, err
		}

		// Step 1: Under s.mu, locate the head segment or staging slab and pin/snapshot it.
		s.mu.Lock()
		if err := s.checkOpenLocked(); err != nil {
			s.mu.Unlock()
			return stats, err
		}
		st := s.fifos[ptrLaneKey{vshard: vshard, ptr: ptr, lane: lane}]
		if st == nil {
			stats.NewWatermarkMS = EmptyWatermarkMS
			stats.ColdEmpty = true
			s.mu.Unlock()
			return stats, nil
		}

		for len(st.segs) > 0 && !st.segs[0].live {
			st.segs = st.segs[1:]
		}

		var seg *coldSegRef
		trimStaging := false
		stopAtMS := EmptyWatermarkMS

		if lane == LaneNormal {
			if len(st.segs) > 0 {
				seg = st.segs[0]
			} else if st.staging != nil {
				trimStaging = true
			}
		} else {
			liveSegs := st.segs[:0]
			for _, cand := range st.segs {
				if !cand.live {
					continue
				}
				m := s.blocks[cand.blockID]
				if m == nil || (m.State != BlockStateActive && m.State != BlockStateSealed) {
					cand.live = false
					continue
				}
				liveSegs = append(liveSegs, cand)
			}
			st.segs = liveSegs

			bestIdx := -1
			for i, cand := range st.segs {
				if bestIdx < 0 || cand.minAtMS < st.segs[bestIdx].minAtMS ||
					(cand.minAtMS == st.segs[bestIdx].minAtMS && cand.seqNum < st.segs[bestIdx].seqNum) {
					bestIdx = i
				}
			}
			stagingLive := st.staging != nil && st.staging.consumedIdx < st.staging.itemCount
			if stagingLive && (bestIdx < 0 || st.staging.minAtMS < st.segs[bestIdx].minAtMS) {
				trimStaging = true
				if bestIdx >= 0 {
					stopAtMS = st.segs[bestIdx].minAtMS
				}
			} else if bestIdx >= 0 {
				seg = st.segs[bestIdx]
				for i, cand := range st.segs {
					if i != bestIdx && cand.minAtMS < stopAtMS {
						stopAtMS = cand.minAtMS
					}
				}
				if stagingLive && st.staging.minAtMS < stopAtMS {
					stopAtMS = st.staging.minAtMS
				}
			} else if st.staging != nil {
				trimStaging = true
			}
		}

		if seg != nil {
			meta := s.blocks[seg.blockID]
			if meta == nil || (meta.State != BlockStateActive && meta.State != BlockStateSealed) {
				seg.live = false
				s.unlinkSegLocked(seg)
				s.maybePruneFIFOLocked(st)
				s.mu.Unlock()
				continue
			}

			consumedIdx := seg.consumedIdx
			origTotalItems := seg.totalItems
			blockID := seg.blockID
			blockEpoch := seg.blockEpoch
			blockType := seg.blockType
			slotIdx := seg.slotIdx
			usedPages := seg.usedPages
			readPage := seg.readPage
			readPageBaseIdx := seg.readPageBaseIdx
			layoutGen := seg.layoutGen

			snapGen := s.resetGen
			var ramChunk ramDedicatedChunk
			var ramSnapErr error
			fromRAM := false
			ioActive := false
			remMaxItems := maxItems - stats.ItemsTrimmed
			if st.dedicated != nil && st.dedicated.seg == seg {
				if st.dedicated.flushing && st.dedicated.flushDone != nil {
					ch := st.dedicated.flushDone
					s.mu.Unlock()
					select {
					case <-ch:
						continue
					case <-ctx.Done():
						finalizeStats()
						return stats, ctx.Err()
					}
				}
				if lane == LanePriority && st.dedicated.flushedPages == 0 {
					ramSnapErr = s.sortDedicatedUnflushedLocked(st.dedicated, consumedIdx)
					readPage = seg.readPage
					readPageBaseIdx = seg.readPageBaseIdx
					layoutGen = seg.layoutGen
				}
				if ramSnapErr == nil {
					ramChunk, ramSnapErr = snapshotDedicatedRAMChunkLocked(
						st.dedicated,
						readPage,
						readPageBaseIdx,
						consumedIdx,
						remMaxItems,
						0,
						true, // +1 lookahead so nextMinAtMS & live boundary stay exact
					)
				}
				fromRAM = true
			} else {
				meta.ReadPins++
				s.beginOffLockIOLocked()
				ioActive = true
			}
			s.mu.Unlock()

			// Step 2: Outside s.mu, decode RAM chunk or read disk segment.
			var items []ColdItem
			var bytesRead int64
			var readErr error
			itemBaseIdx := uint32(0)
			reachedSegEnd := true
			var pageAnchors []pageItemAnchor
			nextReadPage := readPage
			nextReadBaseIdx := readPageBaseIdx

			if fromRAM {
				if ramSnapErr != nil {
					readErr = ramSnapErr
				} else {
					items, itemBaseIdx, _, pageAnchors, reachedSegEnd, readErr = decodeDedicatedRAMChunk(ramChunk)
				}
			} else if blockType == BlockTypeFIFODedicated {
				itemBaseIdx = readPageBaseIdx
				if readPage < 1 {
					itemBaseIdx = 0
				}
				items, itemBaseIdx, _, pageAnchors, reachedSegEnd, bytesRead, readErr = s.readDiskDedicatedChunk(
					blockID, blockEpoch, usedPages, readPage, itemBaseIdx, consumedIdx,
					dedicatedReadLimits{maxItems: remMaxItems, needLookahead: true},
				)
			} else {
				itemBaseIdx = consumedIdx
				items, bytesRead, readErr = s.readDiskSegmentItemsFrom(blockID, blockEpoch, blockType, slotIdx, usedPages, int(consumedIdx))
			}
			if readErr != nil {
				s.mu.Lock()
				if ioActive {
					s.endOffLockIOLocked()
					ioActive = false
				}
				if s.resetGen == snapGen {
					s.bytesRead += bytesRead
					if !fromRAM {
						if m, ok := s.blocks[blockID]; ok && m == meta {
							m.ReadPins--
							s.maybeRecycleDeferredLocked(m)
						}
					}
				}
				if !s.closed && !s.needsCatchup {
					stats.NewWatermarkMS = s.coldWatermarkLocked(vshard, ptr, lane)
					stats.ColdEmpty = stats.NewWatermarkMS == EmptyWatermarkMS
				}
				s.mu.Unlock()
				return stats, readErr
			}

			// Release activeOffLockIO before invoking user-supplied isDead callback.
			if ioActive {
				s.mu.Lock()
				s.endOffLockIOLocked()
				ioActive = false
				s.mu.Unlock()
			}

			var trimmedKeys []ColdIndexKey
			hitLive := false
			newConsumedIdx := consumedIdx
			newConsumedLSN := uint64(0)
			startRel := 0
			if consumedIdx > itemBaseIdx {
				startRel = int(consumedIdx - itemBaseIdx)
			}
			for rel := startRel; rel < len(items); rel++ {
				idx := int(itemBaseIdx) + rel
				it := items[rel]
				if lane == LanePriority && stopAtMS != EmptyWatermarkMS && it.AtMS > stopAtMS {
					break
				}
				if stats.ItemsTrimmed+len(trimmedKeys) >= maxItems {
					break
				}
				if !isDead(&items[rel]) {
					hitLive = true
					break
				}
				trimmedKeys = append(trimmedKeys, coldIndexKeyOf(it))
				newConsumedIdx = uint32(idx + 1)
				if effLSN := effectiveItemLSN(it); effLSN > newConsumedLSN {
					newConsumedLSN = effLSN
				}
			}

			for _, anc := range pageAnchors {
				if anc.itemIdx <= newConsumedIdx && anc.pageIdx >= nextReadPage {
					nextReadPage = anc.pageIdx
					nextReadBaseIdx = anc.itemIdx
				}
			}

			nextMinAtMS := EmptyWatermarkMS
			remRel := int(newConsumedIdx) - int(itemBaseIdx)
			if remRel < 0 {
				remRel = 0
			}
			if reachedSegEnd {
				for rel := remRel; rel < len(items); rel++ {
					if items[rel].AtMS < nextMinAtMS {
						nextMinAtMS = items[rel].AtMS
					}
				}
			} else if lane == LanePriority && remRel < len(items) {
				nextMinAtMS = items[remRel].AtMS
			}

			// Step 3: Commit trim progress under s.mu.
			retiredBlock := false
			madeProgress := false
			s.mu.Lock()
			if s.resetGen == snapGen {
				s.bytesRead += bytesRead
				if !fromRAM {
					if m, ok := s.blocks[blockID]; ok && m == meta {
						m.ReadPins--
					}
				}
			}
			if !s.closed && !s.needsCatchup && s.resetGen == snapGen && s.blocks[blockID] == meta &&
				seg.live && seg.consumedIdx == consumedIdx && seg.layoutGen == layoutGen {
				localTrimmed := len(trimmedKeys)
				if localTrimmed > 0 {
					stats.ItemsTrimmed += localTrimmed
					stats.TrimmedKeys = append(stats.TrimmedKeys, trimmedKeys...)
					madeProgress = true
				}
				if newConsumedIdx > seg.consumedIdx {
					seg.consumedIdx = newConsumedIdx
				}
				if newConsumedLSN > seg.consumedLSN {
					seg.consumedLSN = newConsumedLSN
				}
				if nextReadPage > seg.readPage && nextReadBaseIdx <= seg.consumedIdx {
					seg.readPage = nextReadPage
					seg.readPageBaseIdx = nextReadBaseIdx
				}
				if nextMinAtMS != EmptyWatermarkMS {
					if seg.totalItems == origTotalItems || nextMinAtMS < seg.minAtMS {
						if nextMinAtMS != seg.minAtMS {
							madeProgress = true
						}
						seg.minAtMS = nextMinAtMS
					}
				}
				if m, ok := s.blocks[blockID]; ok && m == meta {
					if localTrimmed > 0 {
						m.decLiveItemsLocked(int32(localTrimmed))
					}
					if seg.consumedIdx >= seg.totalItems {
						madeProgress = true
						if s.retireSegLocked(seg) {
							stats.BlocksFreed++
							retiredBlock = true
						}
					}
				}
			} else {
				hitLive = false
				madeProgress = true // retry after concurrent progress
			}
			if !fromRAM && s.resetGen == snapGen {
				if m, ok := s.blocks[blockID]; ok && m == meta {
					s.maybeRecycleDeferredLocked(m)
				}
			}
			s.mu.Unlock()
			if retiredBlock {
				sim.BuggifyYield("coldqueue.trim.after_retire")
			}
			if hitLive || !madeProgress {
				break
			}
			continue
		}

		// Trim active Tier-1 staging slab in RAM.
		if trimStaging && st.staging != nil {
			slab := st.staging
			if slab.popping && slab.popDone != nil {
				ch := slab.popDone
				s.mu.Unlock()
				select {
				case <-ch:
					continue
				case <-ctx.Done():
					finalizeStats()
					return stats, ctx.Err()
				}
			}
			if lane == LanePriority && slab.itemCount > slab.consumedIdx {
				if err := repackStagingSlab(slab, true); err != nil {
					if !s.closed && !s.needsCatchup {
						stats.NewWatermarkMS = s.coldWatermarkLocked(vshard, ptr, lane)
						stats.ColdEmpty = stats.NewWatermarkMS == EmptyWatermarkMS
					}
					s.mu.Unlock()
					return stats, err
				}
			}
			consumedIdx := slab.consumedIdx
			origItemCount := slab.itemCount
			payloadLen := slab.payloadLen
			slab.popping = true
			popDone := make(chan struct{})
			slab.popDone = popDone
			s.mu.Unlock()

			items, decErr := decodeColdItemStreamFrom(slab.buf[SlotHeaderSize:SlotHeaderSize+payloadLen], int(consumedIdx))
			if decErr != nil {
				s.mu.Lock()
				slab.popping = false
				slab.popDone = nil
				close(popDone)
				if !s.closed && !s.needsCatchup {
					stats.NewWatermarkMS = s.coldWatermarkLocked(vshard, ptr, lane)
					stats.ColdEmpty = stats.NewWatermarkMS == EmptyWatermarkMS
				}
				s.mu.Unlock()
				return stats, decErr
			}

			var trimmedKeys []ColdIndexKey
			hitLive := false
			newConsumedIdx := consumedIdx
			for rel := 0; rel < len(items); rel++ {
				idx := int(consumedIdx) + rel
				it := items[rel]
				if lane == LanePriority && stopAtMS != EmptyWatermarkMS && it.AtMS > stopAtMS {
					break
				}
				if stats.ItemsTrimmed+len(trimmedKeys) >= maxItems {
					break
				}
				if !isDead(&items[rel]) {
					hitLive = true
					break
				}
				trimmedKeys = append(trimmedKeys, coldIndexKeyOf(it))
				newConsumedIdx = uint32(idx + 1)
			}

			nextMinAtMS := EmptyWatermarkMS
			for rel := int(newConsumedIdx - consumedIdx); rel < len(items); rel++ {
				if items[rel].AtMS < nextMinAtMS {
					nextMinAtMS = items[rel].AtMS
				}
			}

			moreSegs := false
			madeProgress := false
			s.mu.Lock()
			slab.popping = false
			slab.popDone = nil
			close(popDone)
			if curST := s.fifos[ptrLaneKey{vshard: vshard, ptr: ptr, lane: lane}]; curST != nil && curST.staging == slab {
				if len(trimmedKeys) > 0 {
					stats.ItemsTrimmed += len(trimmedKeys)
					stats.TrimmedKeys = append(stats.TrimmedKeys, trimmedKeys...)
					madeProgress = true
				}
				if newConsumedIdx > slab.consumedIdx {
					slab.consumedIdx = newConsumedIdx
				}
				if slab.consumedIdx >= slab.itemCount {
					madeProgress = true
					s.detachStagingSlabLocked(slab)
					curST.tier2Bytes = computeFIFOTier2BytesLocked(curST)
					s.maybePruneFIFOLocked(curST)
				} else if nextMinAtMS != EmptyWatermarkMS {
					if slab.itemCount == origItemCount || nextMinAtMS < slab.minAtMS {
						if nextMinAtMS != slab.minAtMS {
							madeProgress = true
						}
						slab.minAtMS = nextMinAtMS
					}
				}
				moreSegs = len(curST.segs) > 0
			} else {
				hitLive = false
				madeProgress = true
			}
			s.mu.Unlock()
			if hitLive || !madeProgress {
				break
			}
			if lane == LanePriority && moreSegs {
				continue
			}
			break
		}

		s.maybePruneFIFOLocked(st)
		s.mu.Unlock()
		break
	}

	finalizeStats()
	return stats, nil
}

// TrimDeadWheel inspects wheel buckets for vshard with bucketTimeSec <=
// maxBucketTimeSec (without promoting into HeadWindow) and discards consecutive
// leading dead items in each bucket where isDead(&item) returns true, advancing
// consumedIdx, decrementing meta.LiveItems, and retiring fully-drained
// segments/blocks with deferUntilCkpt=true. Stops each bucket at the first live
// item and stops overall when budget is reached.
func (s *ODirectFIFOWheelStore) TrimDeadWheel(
	ctx context.Context,
	vshard VShardID,
	maxBucketTimeSec int64,
	budget CascadeBudget,
	isDead ItemTombstoneCheck,
) (TrimWheelStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var stats TrimWheelStats
	if err := ctx.Err(); err != nil {
		return stats, err
	}

	if isDead == nil {
		s.mu.Lock()
		err := s.checkOpenLocked()
		s.mu.Unlock()
		return stats, err
	}

	var trimmedBytes int64
	byteBudgetHit := false
	budgetHit := func() bool {
		if byteBudgetHit {
			return true
		}
		if budget.MaxItems > 0 && stats.ItemsTrimmed >= budget.MaxItems {
			return true
		}
		if budget.MaxBytes > 0 && trimmedBytes >= budget.MaxBytes && stats.ItemsTrimmed > 0 {
			return true
		}
		return false
	}

	recordTrimmed := func(keys []ColdIndexKey) {
		if len(keys) == 0 {
			return
		}
		if stats.TrimmedByPtr == nil {
			stats.TrimmedByPtr = make(map[PointerHash]int64)
		}
		stats.ItemsTrimmed += len(keys)
		for _, k := range keys {
			stats.TrimmedByPtr[k.PointerHash]++
			stats.TrimmedKeys = append(stats.TrimmedKeys, k)
		}
	}

	const numWheelLevels = 4
	minSecs := [numWheelLevels]int64{math.MinInt64, math.MinInt64, math.MinInt64, math.MinInt64}
	var levelDone [numWheelLevels]bool

	for !budgetHit() {
		if err := ctx.Err(); err != nil {
			return stats, err
		}

		s.mu.Lock()
		if err := s.checkOpenLocked(); err != nil {
			s.mu.Unlock()
			return stats, err
		}
		var wk wheelBucketKey
		found := false
		for lvl := uint8(0); lvl < numWheelLevels; lvl++ {
			if levelDone[lvl] {
				continue
			}
			bsec, ok := s.wheelIndexNextLocked(vshard, lvl, minSecs[lvl], maxBucketTimeSec)
			if !ok {
				levelDone[lvl] = true
				continue
			}
			if !found || bsec < wk.bucketTimeSec || (bsec == wk.bucketTimeSec && lvl < wk.level) {
				wk = wheelBucketKey{vshard: vshard, level: lvl, bucketTimeSec: bsec}
				found = true
			}
		}
		s.mu.Unlock()
		if !found {
			break
		}

		for !budgetHit() {
			if err := ctx.Err(); err != nil {
				return stats, err
			}

			s.mu.Lock()
			if err := s.checkOpenLocked(); err != nil {
				s.mu.Unlock()
				return stats, err
			}
			wb := s.wheel[wk]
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
				origTotalItems := seg.totalItems
				blockID := seg.blockID
				blockEpoch := seg.blockEpoch
				blockType := seg.blockType
				slotIdx := seg.slotIdx
				usedPages := seg.usedPages
				readPage := seg.readPage
				readPageBaseIdx := seg.readPageBaseIdx
				layoutGen := seg.layoutGen

				snapGen := s.resetGen
				var ramChunk ramDedicatedChunk
				var ramSnapErr error
				fromRAM := false
				ioActive := false
				remMaxItems := 0
				if budget.MaxItems > 0 {
					remMaxItems = budget.MaxItems - stats.ItemsTrimmed
				}
				remMaxBytes := int64(0)
				if budget.MaxBytes > 0 {
					remMaxBytes = budget.MaxBytes - trimmedBytes
					if remMaxBytes < 1 {
						remMaxBytes = 1
					}
				}
				if wb.dedicated != nil && wb.dedicated.seg == seg {
					if wb.dedicated.flushing && wb.dedicated.flushDone != nil {
						ch := wb.dedicated.flushDone
						s.mu.Unlock()
						select {
						case <-ch:
							continue
						case <-ctx.Done():
							return stats, ctx.Err()
						}
					}
					ramChunk, ramSnapErr = snapshotDedicatedRAMChunkLocked(
						wb.dedicated,
						readPage,
						readPageBaseIdx,
						consumedIdx,
						remMaxItems,
						remMaxBytes,
						false,
					)
					fromRAM = true
				} else {
					meta.ReadPins++
					s.beginOffLockIOLocked()
					ioActive = true
				}
				s.mu.Unlock()

				var items []ColdItem
				var bytesRead int64
				var readErr error
				itemBaseIdx := uint32(0)
				reachedSegEnd := true
				var pageAnchors []pageItemAnchor
				nextReadPage := readPage
				nextReadBaseIdx := readPageBaseIdx

				if fromRAM {
					if ramSnapErr != nil {
						readErr = ramSnapErr
					} else {
						items, itemBaseIdx, _, pageAnchors, reachedSegEnd, readErr = decodeDedicatedRAMChunk(ramChunk)
					}
				} else if blockType == BlockTypeWheelBucket {
					itemBaseIdx = readPageBaseIdx
					if readPage < 1 {
						itemBaseIdx = 0
					}
					items, itemBaseIdx, _, pageAnchors, reachedSegEnd, bytesRead, readErr = s.readDiskDedicatedChunk(
						blockID, blockEpoch, usedPages, readPage, itemBaseIdx, consumedIdx,
						dedicatedReadLimits{maxItems: remMaxItems, maxBytes: remMaxBytes},
					)
				} else {
					itemBaseIdx = consumedIdx
					items, bytesRead, readErr = s.readDiskSegmentItemsFrom(blockID, blockEpoch, blockType, slotIdx, usedPages, int(consumedIdx))
				}
				if readErr != nil {
					s.mu.Lock()
					if ioActive {
						s.endOffLockIOLocked()
						ioActive = false
					}
					if s.resetGen == snapGen {
						s.bytesRead += bytesRead
						if !fromRAM {
							if m, ok := s.blocks[blockID]; ok && m == meta {
								m.ReadPins--
								s.maybeRecycleDeferredLocked(m)
							}
						}
					}
					s.mu.Unlock()
					return stats, readErr
				}
				if ioActive {
					s.mu.Lock()
					s.endOffLockIOLocked()
					ioActive = false
					s.mu.Unlock()
				}

				var trimmedKeys []ColdIndexKey
				var localBytes int64
				hitLive := false
				newConsumedIdx := consumedIdx
				newConsumedLSN := uint64(0)
				startRel := 0
				if consumedIdx > itemBaseIdx {
					startRel = int(consumedIdx - itemBaseIdx)
				}
				for rel := startRel; rel < len(items); rel++ {
					idx := int(itemBaseIdx) + rel
					it := items[rel]
					if budget.MaxItems > 0 && stats.ItemsTrimmed+len(trimmedKeys) >= budget.MaxItems {
						break
					}
					if !isDead(&items[rel]) {
						hitLive = true
						break
					}
					itBytes := int64(ItemRecordOverhead + len(it.ItemID) + len(it.ConstraintKeys) + len(it.Payload))
					if budget.MaxBytes > 0 && stats.ItemsTrimmed+len(trimmedKeys) > 0 && trimmedBytes+localBytes+itBytes > budget.MaxBytes {
						byteBudgetHit = true
						break
					}
					trimmedKeys = append(trimmedKeys, coldIndexKeyOf(it))
					localBytes += itBytes
					newConsumedIdx = uint32(idx + 1)
					if effLSN := effectiveItemLSN(it); effLSN > newConsumedLSN {
						newConsumedLSN = effLSN
					}
				}

				for _, anc := range pageAnchors {
					if anc.itemIdx <= newConsumedIdx && anc.pageIdx >= nextReadPage {
						nextReadPage = anc.pageIdx
						nextReadBaseIdx = anc.itemIdx
					}
				}

				nextMinAtMS := EmptyWatermarkMS
				remRel := int(newConsumedIdx) - int(itemBaseIdx)
				if remRel < 0 {
					remRel = 0
				}
				if reachedSegEnd {
					for rel := remRel; rel < len(items); rel++ {
						if items[rel].AtMS < nextMinAtMS {
							nextMinAtMS = items[rel].AtMS
						}
					}
				}

				retiredBlock := false
				madeProgress := false
				s.mu.Lock()
				if s.resetGen == snapGen {
					s.bytesRead += bytesRead
					if !fromRAM {
						if m, ok := s.blocks[blockID]; ok && m == meta {
							m.ReadPins--
						}
					}
				}
				if !s.closed && !s.needsCatchup && s.resetGen == snapGen && s.blocks[blockID] == meta &&
					seg.live && seg.consumedIdx == consumedIdx && seg.layoutGen == layoutGen {
					localTrimmed := len(trimmedKeys)
					if localTrimmed > 0 {
						recordTrimmed(trimmedKeys)
						trimmedBytes += localBytes
						madeProgress = true
					}
					if newConsumedIdx > seg.consumedIdx {
						seg.consumedIdx = newConsumedIdx
					}
					if newConsumedLSN > seg.consumedLSN {
						seg.consumedLSN = newConsumedLSN
					}
					if nextReadPage > seg.readPage && nextReadBaseIdx <= seg.consumedIdx {
						seg.readPage = nextReadPage
						seg.readPageBaseIdx = nextReadBaseIdx
					}
					if nextMinAtMS != EmptyWatermarkMS {
						if seg.totalItems == origTotalItems || nextMinAtMS < seg.minAtMS {
							seg.minAtMS = nextMinAtMS
						}
					}
					if m, ok := s.blocks[blockID]; ok && m == meta {
						if localTrimmed > 0 {
							m.decLiveItemsLocked(int32(localTrimmed))
						}
						if seg.consumedIdx >= seg.totalItems {
							madeProgress = true
							if s.retireSegLocked(seg) {
								stats.BlocksFreed++
								retiredBlock = true
							}
						}
					}
				} else {
					hitLive = false
					byteBudgetHit = false
					madeProgress = true
				}
				if !fromRAM && s.resetGen == snapGen {
					if m, ok := s.blocks[blockID]; ok && m == meta {
						s.maybeRecycleDeferredLocked(m)
					}
				}
				s.mu.Unlock()
				if retiredBlock {
					sim.BuggifyYield("coldqueue.trim_wheel.after_retire")
				}
				if hitLive || byteBudgetHit || !madeProgress {
					break
				}
				continue
			}

			// Trim active Tier-1 staging slab in RAM for this bucket.
			if wb.staging != nil {
				slab := wb.staging
				if slab.popping && slab.popDone != nil {
					ch := slab.popDone
					s.mu.Unlock()
					select {
					case <-ch:
						continue
					case <-ctx.Done():
						return stats, ctx.Err()
					}
				}
				consumedIdx := slab.consumedIdx
				origItemCount := slab.itemCount
				payloadLen := slab.payloadLen
				slab.popping = true
				popDone := make(chan struct{})
				slab.popDone = popDone
				s.mu.Unlock()

				items, decErr := decodeColdItemStreamFrom(slab.buf[SlotHeaderSize:SlotHeaderSize+payloadLen], int(consumedIdx))
				if decErr != nil {
					s.mu.Lock()
					slab.popping = false
					slab.popDone = nil
					close(popDone)
					s.mu.Unlock()
					return stats, decErr
				}

				var trimmedKeys []ColdIndexKey
				var localBytes int64
				newConsumedIdx := consumedIdx
				for rel := 0; rel < len(items); rel++ {
					idx := int(consumedIdx) + rel
					it := items[rel]
					if budget.MaxItems > 0 && stats.ItemsTrimmed+len(trimmedKeys) >= budget.MaxItems {
						break
					}
					if !isDead(&items[rel]) {
						break
					}
					itBytes := int64(ItemRecordOverhead + len(it.ItemID) + len(it.ConstraintKeys) + len(it.Payload))
					if budget.MaxBytes > 0 && stats.ItemsTrimmed+len(trimmedKeys) > 0 && trimmedBytes+localBytes+itBytes > budget.MaxBytes {
						byteBudgetHit = true
						break
					}
					trimmedKeys = append(trimmedKeys, coldIndexKeyOf(it))
					localBytes += itBytes
					newConsumedIdx = uint32(idx + 1)
				}

				nextMinAtMS := EmptyWatermarkMS
				for rel := int(newConsumedIdx - consumedIdx); rel < len(items); rel++ {
					if items[rel].AtMS < nextMinAtMS {
						nextMinAtMS = items[rel].AtMS
					}
				}

				s.mu.Lock()
				slab.popping = false
				slab.popDone = nil
				close(popDone)
				if curWB := s.wheel[wk]; curWB != nil && curWB.staging == slab {
					if len(trimmedKeys) > 0 {
						recordTrimmed(trimmedKeys)
						trimmedBytes += localBytes
					}
					if newConsumedIdx > slab.consumedIdx {
						slab.consumedIdx = newConsumedIdx
					}
					if slab.consumedIdx >= slab.itemCount {
						s.detachStagingSlabLocked(slab)
						curWB.tier2Bytes = computeWheelTier2BytesLocked(curWB)
						s.maybePruneWheelBucketLocked(curWB)
					} else if nextMinAtMS != EmptyWatermarkMS {
						if slab.itemCount == origItemCount || nextMinAtMS < slab.minAtMS {
							slab.minAtMS = nextMinAtMS
						}
					}
				} else {
					byteBudgetHit = false
				}
				s.mu.Unlock()
				break
			}

			s.maybePruneWheelBucketLocked(wb)
			s.mu.Unlock()
			break
		}

		if wk.bucketTimeSec == math.MaxInt64 {
			levelDone[wk.level] = true
		} else {
			minSecs[wk.level] = wk.bucketTimeSec + 1
		}
	}

	return stats, nil
}
