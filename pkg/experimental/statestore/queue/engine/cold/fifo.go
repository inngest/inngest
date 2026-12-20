package coldqueue

import (
	"context"
	"fmt"
	"math"
	"sort"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func comparePriorityItems(a, b ColdItem) bool {
	if a.AtMS != b.AtMS {
		return a.AtMS < b.AtMS
	}
	return a.ItemIDHash.Less(b.ItemIDHash)
}

func (s *ODirectFIFOWheelStore) setParkedPtrLocked(vshard VShardID, ptr PointerHash, parked bool) {
	pk := ptrKey{vshard: vshard, ptr: ptr}
	if parked {
		s.parkedPtrs[pk] = true
	} else {
		delete(s.parkedPtrs, pk)
	}
}

func (s *ODirectFIFOWheelStore) getOrCreateFIFOLocked(vshard VShardID, ptr PointerHash, lane LaneID, parked bool) *ptrFIFOState {
	k := ptrLaneKey{vshard: vshard, ptr: ptr, lane: lane}
	st, ok := s.fifos[k]
	if !ok {
		if s.parkedPtrs[ptrKey{vshard: vshard, ptr: ptr}] {
			parked = true
		}
		nextSeq := uint64(1)
		if wm := s.popWatermarks[k]; wm >= nextSeq {
			nextSeq = wm + 1
		}
		st = &ptrFIFOState{
			vshard:     vshard,
			ptr:        ptr,
			lane:       lane,
			parked:     parked,
			nextSeqNum: nextSeq,
		}
		s.fifos[k] = st
	}
	return st
}

func (s *ODirectFIFOWheelStore) maybePruneFIFOLocked(st *ptrFIFOState) {
	if st != nil && len(st.segs) == 0 && st.staging == nil && st.dedicated == nil && st.allocatingDedicated == nil {
		delete(s.fifos, ptrLaneKey{vshard: st.vshard, ptr: st.ptr, lane: st.lane})
	}
}

func (s *ODirectFIFOWheelStore) waitFIFOStateReadyLocked(vshard VShardID, ptr PointerHash, lane LaneID, parked bool) (*ptrFIFOState, error) {
	k := ptrLaneKey{vshard: vshard, ptr: ptr, lane: lane}
	for {
		if err := s.checkOpenLocked(); err != nil {
			return nil, err
		}
		if st := s.fifos[k]; st != nil {
			if st.staging != nil && st.staging.popping && st.staging.popDone != nil {
				ch := st.staging.popDone
				s.mu.Unlock()
				<-ch
				s.mu.Lock()
				continue
			}
			if st.dedicated != nil && st.dedicated.flushing && st.dedicated.flushDone != nil {
				ch := st.dedicated.flushDone
				s.mu.Unlock()
				<-ch
				s.mu.Lock()
				continue
			}
			if st.allocatingDedicated != nil {
				ch := st.allocatingDedicated
				s.mu.Unlock()
				<-ch
				s.mu.Lock()
				continue
			}
		}
		s.setParkedPtrLocked(vshard, ptr, parked)
		st := s.getOrCreateFIFOLocked(vshard, ptr, lane, parked)
		st.parked = parked
		if st.staging != nil {
			st.staging.parked = parked
		}
		return st, nil
	}
}

// AppendFIFO appends items to the cold FIFO tail of (vshard, ptr, lane).
// Small/medium backlogs buffer in Tier-1 64 KiB staging slabs flushing into
// parked-segregated 0x11 shared blocks; heavy pointers (>= PromoteThresholdBytes
// or >= 32 sub-segments) promote to dedicated 4 MiB 0x10 blocks.
func (s *ODirectFIFOWheelStore) AppendFIFO(vshard VShardID, ptr PointerHash, lane LaneID, parked bool, items []ColdItem) ([]ColdLocHint, error) {
	if len(items) == 0 {
		return nil, nil
	}
	if lane != LanePriority && lane != LaneNormal {
		return nil, fmt.Errorf("%w: invalid lane %d", ErrInvalidArg, lane)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkOpenLocked(); err != nil {
		return nil, err
	}

	hints := make([]ColdLocHint, len(items))
	// Track indices of items placed into each staging slab so if it flushes
	// during this AppendFIFO call, we can backfill their exact 0x11 ColdLocHints.
	var stagingBatchIdx map[*stagingSlab][]int

	for i, item := range items {
		recSize, err := encodedColdItemSize(item)
		if err != nil {
			return nil, err
		}

		for {
			st, err := s.waitFIFOStateReadyLocked(vshard, ptr, lane, parked)
			if err != nil {
				return nil, err
			}

			// Decide whether to promote to Tier 2 (dedicated 4 MiB 0x10 block).
			// Large records (> SharedSlotPayloadCap) ALWAYS promote and strictly
			// enforce MaxDedicatedBuffers via LRU eviction inside openDedicatedFIFOLocked.
			shouldPromote := st.dedicated == nil &&
				(recSize > SharedSlotPayloadCap ||
					st.tier2Bytes >= s.promoteThresholdBytes ||
					st.tier1Segs >= defaultPromoteThresholdSegs ||
					sim.BuggifyHit("coldqueue.fifo.promote_early", 0.05))
			if shouldPromote && (s.allocatedDedicatedBufs < s.maxDedicatedBuffers || recSize > SharedSlotPayloadCap) {
				if st.staging != nil {
					oldSlab := st.staging
					seg, err := s.flushStagingSlabLocked(oldSlab, false)
					if err != nil {
						return nil, err
					}
					if seg != nil && stagingBatchIdx != nil {
						for _, idx := range stagingBatchIdx[oldSlab] {
							hints[idx] = ColdLocHint{
								BlockID:    seg.blockID,
								BlockEpoch: seg.blockEpoch,
								SlotOrPage: seg.slotIdx,
								BlockType:  BlockTypeFIFOSharedSlab,
								Valid:      true,
							}
						}
						delete(stagingBatchIdx, oldSlab)
					}
					continue
				}
				if err := s.openDedicatedFIFOLocked(st); err != nil {
					return nil, err
				}
				continue
			}

			if st.dedicated != nil {
				// in simulation only, seal a 0x10 block early.  the next item
				// opens a new block, so a later copy of an item can land in a
				// different block from its older copy.
				if st.dedicated.totalItems > 0 && sim.BuggifyHit("coldqueue.fifo.seal_dedicated_early", 0.05) {
					if err := s.flushDedicatedLocked(st.dedicated, true); err != nil {
						return nil, err
					}
					continue
				}
				hint, ok, err := s.appendToDedicatedLocked(st.dedicated, item)
				if err != nil {
					return nil, err
				}
				if !ok {
					if st.dedicated.totalItems == 0 {
						return nil, ErrItemTooLarge
					}
					// Current 0x10 block is full (or a LanePriority block had a partial flush):
					// flush & seal, then restart the loop so waitFIFOStateReadyLocked and
					// promotion flush any concurrent staging slab before opening a fresh 0x10 block.
					if err := s.flushDedicatedLocked(st.dedicated, true); err != nil {
						return nil, err
					}
					continue
				}
				st.tier2Bytes += int64(recSize)
				hints[i] = hint
				break
			}

			// Tier-1 path: append into 64 KiB staging slab -> 0x11 shared block.
			if st.staging == nil {
				slab, err := s.allocStagingSlabLocked(SlotOwnerFIFO, vshard, ptr, lane, parked, 0, 0)
				if err != nil {
					return nil, err
				}
				// Re-validate after potential unlock during LRU staging eviction.
				stCur := s.fifos[ptrLaneKey{vshard: vshard, ptr: ptr, lane: lane}]
				if stCur == nil || stCur != st || stCur.staging != nil || stCur.dedicated != nil || stCur.allocatingDedicated != nil {
					s.detachStagingSlabLocked(slab)
					continue
				}
				st.staging = slab
			}
			// in simulation only, flush a staging slab before it is full, so
			// the items after it go to a new 0x11 slot.
			if st.staging.payloadLen+recSize > SharedSlotPayloadCap ||
				(st.staging.itemCount > 0 && sim.BuggifyHit("coldqueue.fifo.flush_staging_early", 0.1)) {
				oldSlab := st.staging
				seg, err := s.flushStagingSlabLocked(oldSlab, false)
				if err != nil {
					return nil, err
				}
				if seg != nil && stagingBatchIdx != nil {
					for _, idx := range stagingBatchIdx[oldSlab] {
						hints[idx] = ColdLocHint{
							BlockID:    seg.blockID,
							BlockEpoch: seg.blockEpoch,
							SlotOrPage: seg.slotIdx,
							BlockType:  BlockTypeFIFOSharedSlab,
							Valid:      true,
						}
					}
					delete(stagingBatchIdx, oldSlab)
				}
				continue
			}

			if err := appendToStagingSlab(st.staging, item); err != nil {
				return nil, err
			}
			s.touchStagingLRULocked(st.staging)
			st.tier2Bytes += int64(recSize)
			if stagingBatchIdx == nil {
				stagingBatchIdx = make(map[*stagingSlab][]int)
			}
			stagingBatchIdx[st.staging] = append(stagingBatchIdx[st.staging], i)
			break
		}
	}

	return hints, nil
}

func appendToStagingSlab(slab *stagingSlab, item ColdItem) error {
	dst := slab.buf[SlotHeaderSize : SlotHeaderSize+slab.payloadLen]
	encoded, err := encodeColdItem(dst, item)
	if err != nil {
		return err
	}
	slab.payloadLen = len(encoded)
	slab.itemCount++
	if item.AtMS < slab.minAtMS {
		slab.minAtMS = item.AtMS
	}
	if item.AtMS > slab.maxAtMS {
		slab.maxAtMS = item.AtMS
	}
	gts := GroupTimestampMS(item.GroupID)
	if gts < slab.minGroupTS {
		slab.minGroupTS = gts
	}
	if gts > slab.maxGroupTS {
		slab.maxGroupTS = gts
	}
	effLSN := effectiveItemLSN(item)
	if effLSN < slab.minEnqueueLSN {
		slab.minEnqueueLSN = effLSN
	}
	if effLSN > slab.maxEnqueueLSN {
		slab.maxEnqueueLSN = effLSN
	}
	return nil
}

func repackStagingSlab(slab *stagingSlab, sortByPriority bool) error {
	rem, err := decodeColdItemStreamFrom(slab.buf[SlotHeaderSize:SlotHeaderSize+slab.payloadLen], int(slab.consumedIdx))
	if err != nil {
		return err
	}
	if sortByPriority && len(rem) > 1 {
		sorted := true
		for i := 1; i < len(rem); i++ {
			if comparePriorityItems(rem[i], rem[i-1]) {
				sorted = false
				break
			}
		}
		if !sorted {
			sort.Slice(rem, func(i, j int) bool { return comparePriorityItems(rem[i], rem[j]) })
		} else if slab.consumedIdx == 0 {
			return nil
		}
	}
	slab.payloadLen = 0
	slab.itemCount = 0
	slab.consumedIdx = 0
	slab.minAtMS = EmptyWatermarkMS
	slab.maxAtMS = math.MinInt64
	slab.minGroupTS = math.MaxInt64
	slab.maxGroupTS = 0
	slab.minEnqueueLSN = math.MaxUint64
	slab.maxEnqueueLSN = 0
	for _, it := range rem {
		if err := appendToStagingSlab(slab, it); err != nil {
			return err
		}
	}
	return nil
}

func (s *ODirectFIFOWheelStore) openDedicatedFIFOLocked(st *ptrFIFOState) error {
	for st.allocatingDedicated != nil {
		ch := st.allocatingDedicated
		s.mu.Unlock()
		<-ch
		s.mu.Lock()
		if err := s.checkOpenLocked(); err != nil {
			return err
		}
		if st.dedicated != nil {
			return nil
		}
	}
	if st.dedicated != nil {
		return nil
	}

	startGen := s.resetGen
	allocCh := make(chan struct{})
	st.allocatingDedicated = allocCh
	defer func() {
		st.allocatingDedicated = nil
		close(allocCh)
		if s.resetGen == startGen {
			s.maybePruneFIFOLocked(st)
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
		if st.dedicated != nil {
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

	seq := st.nextSeqNum
	st.nextSeqNum++
	prevID := NoPrevBlockID
	if len(st.segs) > 0 {
		prevID = st.segs[len(st.segs)-1].blockID
	}
	hdr := BlockHeader{
		BlockType:   BlockTypeFIFODedicated,
		LaneID:      st.lane,
		VShardID:    st.vshard,
		PointerHash: st.ptr,
		SeqNum:      seq,
		PrevBlockID: prevID,
	}
	meta, err := s.allocateBlockLocked(hdr)
	if err != nil {
		if s.resetGen == allocGen && st.nextSeqNum == seq+1 {
			st.nextSeqNum = seq
		}
		return err
	}
	k := ptrLaneKey{vshard: st.vshard, ptr: st.ptr, lane: st.lane}
	if s.resetGen != allocGen || s.fifos[k] != st {
		if s.resetGen == allocGen {
			s.freeBlockLocked(meta.BlockID, false)
		}
		return ErrNeedsCatchup
	}

	seg := &coldSegRef{
		blockID:       meta.BlockID,
		blockEpoch:    meta.BlockEpoch,
		blockType:     BlockTypeFIFODedicated,
		seqNum:        seq,
		vshard:        st.vshard,
		ownerKind:     SlotOwnerFIFO,
		ptr:           st.ptr,
		lane:          st.lane,
		minAtMS:       EmptyWatermarkMS,
		maxAtMS:       math.MinInt64,
		minGroupTS:    math.MaxInt64,
		maxGroupTS:    0,
		minEnqueueLSN: math.MaxUint64,
		live:          true,
	}
	meta.Seg = seg
	st.segs = append(st.segs, seg)

	db := newDedicatedBuf(SlotOwnerFIFO, st.vshard, st.ptr, st.lane, 0, 0, meta, seg)
	db.resetGen = allocGen
	st.dedicated = db
	s.addDedicatedLRUReservedLocked(db)
	reserved = false
	s.notifyDedicatedWaitLocked()
	return nil
}

func newDedicatedBuf(ownerKind uint8, vshard VShardID, ptr PointerHash, lane LaneID, level uint8, bucketSec int64, meta *BlockMeta, seg *coldSegRef) *dedicatedBuf {
	bufPtr := getColdBuf(16 * PageSize)
	db := &dedicatedBuf{
		ownerKind:      ownerKind,
		vshard:         vshard,
		ptr:            ptr,
		lane:           lane,
		wheelLevel:     level,
		bucketTimeSec:  bucketSec,
		blockID:        meta.BlockID,
		blockEpoch:     meta.BlockEpoch,
		blockType:      meta.BlockType,
		seqNum:         meta.SeqNum,
		seg:            seg,
		bufPtr:         bufPtr,
		buf:            *bufPtr, // grows lazily up to DataPagesPerBlock*PageSize
		curPage:        1,
		curPageOff:     0,
		curPageFirst:   NoFirstRecOff,
		curPageMaxAtMS: math.MinInt64,
		minAtMS:        EmptyWatermarkMS,
		maxAtMS:        math.MinInt64,
		minGroupTS:     math.MaxInt64,
		maxGroupTS:     0,
		minEnqueueLSN:  math.MaxUint64,
	}
	for i := range db.pageFirstRecOff {
		db.pageFirstRecOff[i] = NoFirstRecOff
	}
	return db
}

func (db *dedicatedBuf) ensurePageCapacity(pageIdx uint16) {
	need := int(pageIdx) * PageSize
	if need <= len(db.buf) {
		return
	}
	newSize := len(db.buf)
	if newSize == 0 {
		newSize = 16 * PageSize
	}
	for newSize < need {
		newSize *= 2
	}
	maxSize := DataPagesPerBlock * PageSize
	if newSize > maxSize {
		newSize = maxSize
	}
	nextPtr := getColdBuf(newSize)
	next := *nextPtr
	copy(next, db.buf)
	oldPtr := db.bufPtr
	db.bufPtr = nextPtr
	db.buf = next
	if oldPtr != nil {
		putColdBuf(oldPtr)
	}
}

// releaseBufLocked returns db's pooled backing buffer once db is detached and
// no off-lock flushDedicatedLocked is still reading writeSlice. Caller holds s.mu.
func (db *dedicatedBuf) releaseBufLocked() {
	if db == nil || !db.detached || db.flushing {
		return
	}
	if db.bufPtr != nil {
		p := db.bufPtr
		db.bufPtr = nil
		db.buf = nil
		putColdBuf(p)
		return
	}
	db.buf = nil
}

func (s *ODirectFIFOWheelStore) releaseAllDedicatedBufsLocked() {
	for db := s.dedicatedHead; db != nil; {
		next := db.lruNext
		s.detachDedicatedLocked(db)
		db = next
	}
	s.dedicatedHead = nil
	s.dedicatedTail = nil
}

func (s *ODirectFIFOWheelStore) appendToDedicatedLocked(db *dedicatedBuf, item ColdItem) (ColdLocHint, bool, error) {
	recSize, err := encodedColdItemSize(item)
	if err != nil {
		return ColdLocHint{}, false, err
	}
	// Preserve strict (AtMS, ItemIDHash) ordering for LanePriority 0x10 blocks:
	// if a prior FlushUpTo synced data pages (flushedPages > 0) but failed sealing
	// Page 1023, refuse further appends so the caller retries sealing db and opens
	// a fresh dedicated buffer with flushedPages == 0.
	if db.ownerKind == SlotOwnerFIFO && db.lane == LanePriority && db.flushedPages > 0 {
		return ColdLocHint{}, false, nil
	}
	if db.curPage > DataPagesPerBlock {
		return ColdLocHint{}, false, nil
	}
	remOnCur := PagePayloadCapacity - int(db.curPageOff)
	remPages := int(DataPagesPerBlock - db.curPage)
	totalAvail := remOnCur + remPages*PagePayloadCapacity
	if recSize > totalAvail {
		return ColdLocHint{}, false, nil
	}

	recBytes, err := encodeColdItem(nil, item)
	if err != nil {
		return ColdLocHint{}, false, err
	}

	startPage := db.curPage
	written := 0
	isFirstChunk := true
	for written < len(recBytes) {
		db.ensurePageCapacity(db.curPage)
		if isFirstChunk {
			if db.curPageFirst == NoFirstRecOff {
				db.curPageFirst = db.curPageOff
			}
			db.curPageItems++
			if item.AtMS > db.curPageMaxAtMS {
				db.curPageMaxAtMS = item.AtMS
			}
			isFirstChunk = false
		}
		pageBase := int(db.curPage-1) * PageSize
		space := PagePayloadCapacity - int(db.curPageOff)
		take := len(recBytes) - written
		if take > space {
			take = space
		}
		copy(db.buf[pageBase+PageFrameSize+int(db.curPageOff):pageBase+PageFrameSize+int(db.curPageOff)+take], recBytes[written:written+take])
		db.curPageOff += uint16(take)
		written += take

		if int(db.curPageOff) == PagePayloadCapacity {
			// Finalize this full page with its 32B frame & CRC32C.
			encodePageFrame(db.buf[pageBase:pageBase+PageSize], PageFrame{
				BlockEpoch:  db.blockEpoch,
				PageIdx:     db.curPage,
				FirstRecOff: db.curPageFirst,
				ValidBytes:  db.curPageOff,
				ItemCount:   db.curPageItems,
				MaxAtMS:     db.curPageMaxAtMS,
			})
			db.pageFirstRecOff[db.curPage-1] = db.curPageFirst
			db.curPage++
			db.curPageOff = 0
			db.curPageFirst = NoFirstRecOff
			db.curPageItems = 0
			db.curPageMaxAtMS = math.MinInt64
		}
	}

	if db.lane == LanePriority {
		if db.totalItems > 0 && !db.sortedDirty {
			if item.AtMS < db.lastAtMS || (item.AtMS == db.lastAtMS && item.ItemIDHash.Less(db.lastItemIDHash)) {
				db.sortedDirty = true
			}
		}
		db.lastAtMS = item.AtMS
		db.lastItemIDHash = item.ItemIDHash
	}
	db.totalItems++
	db.totalValidBytes += uint32(len(recBytes))
	if item.AtMS < db.minAtMS {
		db.minAtMS = item.AtMS
	}
	if item.AtMS > db.maxAtMS {
		db.maxAtMS = item.AtMS
	}
	gts := GroupTimestampMS(item.GroupID)
	if gts < db.minGroupTS {
		db.minGroupTS = gts
	}
	if gts > db.maxGroupTS {
		db.maxGroupTS = gts
	}
	effLSN := effectiveItemLSN(item)
	if effLSN < db.minEnqueueLSN {
		db.minEnqueueLSN = effLSN
	}
	if effLSN > db.maxEnqueueLSN {
		db.maxEnqueueLSN = effLSN
	}
	if db.unflushedMinLSN == 0 || effLSN < db.unflushedMinLSN {
		db.unflushedMinLSN = effLSN
	}
	if effLSN > db.unflushedMaxLSN {
		db.unflushedMaxLSN = effLSN
	}

	// Mirror live stats onto seg & BlockMeta.
	seg := db.seg
	seg.totalItems = db.totalItems
	seg.validBytes = int64(db.totalValidBytes)
	seg.minAtMS = db.minAtMS
	seg.maxAtMS = db.maxAtMS
	seg.minGroupTS = db.minGroupTS
	seg.maxGroupTS = db.maxGroupTS
	seg.minEnqueueLSN = db.minEnqueueLSN
	seg.maxEnqueueLSN = db.maxEnqueueLSN

	if meta, ok := s.blocks[db.blockID]; ok {
		meta.TotalItems++
		meta.LiveItems++
		meta.ValidBytes = int64(db.totalValidBytes)
		meta.MinAtMS = db.minAtMS
		meta.MaxAtMS = db.maxAtMS
		meta.MinGroupTS = db.minGroupTS
		meta.MaxGroupTS = db.maxGroupTS
		meta.MinEnqueueLSN = db.minEnqueueLSN
		meta.MaxEnqueueLSN = db.maxEnqueueLSN
	}
	s.touchDedicatedLRULocked(db)

	return ColdLocHint{
		BlockID:    db.blockID,
		BlockEpoch: db.blockEpoch,
		SlotOrPage: startPage,
		BlockType:  db.blockType,
		Valid:      true,
	}, true, nil
}

// sortDedicatedUnflushedLocked sorts unconsumed items [consumedIdx:] of an
// unflushed LanePriority 0x10 dedicated buffer by (AtMS, ItemIDHash) in place.
// It is a no-op when no out-of-order appends occurred since the last sort.
func (s *ODirectFIFOWheelStore) sortDedicatedUnflushedLocked(db *dedicatedBuf, consumedIdx uint32) error {
	if db == nil || db.flushedPages > 0 || !db.sortedDirty {
		return nil
	}
	if db.totalItems <= 1 {
		db.sortedDirty = false
		return nil
	}
	items, err := decodeDedicatedRAMItems(db.buf, db.curPage, db.curPageOff)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		db.sortedDirty = false
		return nil
	}
	if int(consumedIdx) >= len(items)-1 {
		db.lastAtMS = items[len(items)-1].AtMS
		db.lastItemIDHash = items[len(items)-1].ItemIDHash
		db.sortedDirty = false
		return nil
	}
	rem := items[consumedIdx:]
	sorted := true
	for i := 1; i < len(rem); i++ {
		if comparePriorityItems(rem[i], rem[i-1]) {
			sorted = false
			break
		}
	}
	if sorted {
		db.lastAtMS = items[len(items)-1].AtMS
		db.lastItemIDHash = items[len(items)-1].ItemIDHash
		db.sortedDirty = false
		return nil
	}
	sort.Slice(rem, func(i, j int) bool { return comparePriorityItems(rem[i], rem[j]) })

	// Rebuild db.buf pages in sorted order without altering totalItems/LiveItems.
	clear(db.buf)
	db.curPage = 1
	db.curPageOff = 0
	db.curPageFirst = NoFirstRecOff
	db.curPageItems = 0
	db.curPageMaxAtMS = math.MinInt64
	for i := range db.pageFirstRecOff {
		db.pageFirstRecOff[i] = NoFirstRecOff
	}
	newReadPage := uint16(1)
	newReadBaseIdx := uint32(0)
	var recBuf []byte
	for idx, it := range items {
		recBuf, err = encodeColdItem(recBuf[:0], it)
		if err != nil {
			return err
		}
		written := 0
		isFirstChunk := true
		for written < len(recBuf) {
			db.ensurePageCapacity(db.curPage)
			if isFirstChunk {
				if db.curPageFirst == NoFirstRecOff {
					db.curPageFirst = db.curPageOff
					if uint32(idx) <= consumedIdx {
						newReadPage = db.curPage
						newReadBaseIdx = uint32(idx)
					}
				}
				db.curPageItems++
				if it.AtMS > db.curPageMaxAtMS {
					db.curPageMaxAtMS = it.AtMS
				}
				isFirstChunk = false
			}
			pageBase := int(db.curPage-1) * PageSize
			space := PagePayloadCapacity - int(db.curPageOff)
			take := len(recBuf) - written
			if take > space {
				take = space
			}
			copy(db.buf[pageBase+PageFrameSize+int(db.curPageOff):pageBase+PageFrameSize+int(db.curPageOff)+take], recBuf[written:written+take])
			db.curPageOff += uint16(take)
			written += take
			if int(db.curPageOff) == PagePayloadCapacity {
				encodePageFrame(db.buf[pageBase:pageBase+PageSize], PageFrame{
					BlockEpoch:  db.blockEpoch,
					PageIdx:     db.curPage,
					FirstRecOff: db.curPageFirst,
					ValidBytes:  db.curPageOff,
					ItemCount:   db.curPageItems,
					MaxAtMS:     db.curPageMaxAtMS,
				})
				db.pageFirstRecOff[db.curPage-1] = db.curPageFirst
				db.curPage++
				db.curPageOff = 0
				db.curPageFirst = NoFirstRecOff
				db.curPageItems = 0
				db.curPageMaxAtMS = math.MinInt64
			}
		}
	}
	db.lastAtMS = items[len(items)-1].AtMS
	db.lastItemIDHash = items[len(items)-1].ItemIDHash
	db.sortedDirty = false
	if db.seg != nil {
		db.seg.readPage = newReadPage
		db.seg.readPageBaseIdx = newReadBaseIdx
		db.seg.layoutGen++
	}
	return nil
}

// flushDedicatedLocked performs an incremental 4 KiB page-aligned append of all
// newly dirty pages without rewriting Page 0. If seal is true (or all 1022 data
// pages have been filled), it writes Page 1023 QueueFIFOSealFooter, Fdatasyncs,
// and releases the dedicated write buffer. All disk I/O runs strictly OUTSIDE s.mu.
func (s *ODirectFIFOWheelStore) flushDedicatedLocked(db *dedicatedBuf, seal bool) error {
	if db == nil {
		return nil
	}
	for db.flushing {
		ch := db.flushDone
		s.mu.Unlock()
		<-ch
		s.mu.Lock()
		if err := s.checkOpenLocked(); err != nil {
			return err
		}
		if db.detached {
			return nil
		}
	}
	if db.detached {
		return nil
	}
	meta, ok := s.blocks[db.blockID]
	if !ok {
		return nil
	}

	// Ensure LanePriority 0x10 dedicated blocks are sorted by (AtMS, ItemIDHash)
	// before flushing/sealing pages to disk.
	if db.ownerKind == SlotOwnerFIFO && db.lane == LanePriority && db.flushedPages == 0 && db.totalItems > 1 {
		if err := s.sortDedicatedUnflushedLocked(db, db.seg.consumedIdx); err != nil {
			return err
		}
	}

	endPage := db.curPage - 1
	hasPartial := db.curPage <= DataPagesPerBlock && db.curPageOff > 0
	if hasPartial {
		pageBase := int(db.curPage-1) * PageSize
		// Zero-pad unused tail bytes so stale pooled buffer contents never leak to disk.
		clear(db.buf[pageBase+PageFrameSize+int(db.curPageOff) : pageBase+PageSize])
		encodePageFrame(db.buf[pageBase:pageBase+PageSize], PageFrame{
			BlockEpoch:  db.blockEpoch,
			PageIdx:     db.curPage,
			FirstRecOff: db.curPageFirst,
			ValidBytes:  db.curPageOff,
			ItemCount:   db.curPageItems,
			MaxAtMS:     db.curPageMaxAtMS,
		})
		db.pageFirstRecOff[db.curPage-1] = db.curPageFirst
		endPage = db.curPage
	}

	needWrite := endPage > db.flushedPages
	mustSeal := seal || endPage >= DataPagesPerBlock

	if !needWrite && !mustSeal {
		return nil
	}

	if mustSeal && db.totalItems == 0 {
		s.detachDedicatedLocked(db)
		s.unlinkSegLocked(db.seg)
		s.freeBlockLocked(db.blockID, false)
		return nil
	}

	blockID := db.blockID
	startPage := db.flushedPages + 1
	var writeSlice []byte
	if needWrite {
		startOff := int(startPage-1) * PageSize
		endOff := int(endPage) * PageSize
		writeSlice = db.buf[startOff:endOff]
	}
	var footerPage [PageSize]byte
	if mustSeal {
		usedPages := db.flushedPages
		if needWrite {
			usedPages = endPage
		}
		footer := QueueFIFOSealFooter{
			BlockEpoch:      db.blockEpoch,
			MinAtMS:         db.minAtMS,
			MaxAtMS:         db.maxAtMS,
			MinGroupTS:      db.minGroupTS,
			MaxGroupTS:      db.maxGroupTS,
			MinEnqueueLSN:   db.minEnqueueLSN,
			MaxEnqueueLSN:   db.maxEnqueueLSN,
			TotalItemCount:  db.totalItems,
			TotalValidBytes: db.totalValidBytes,
			UsedPages:       usedPages,
			PageFirstRecOff: db.pageFirstRecOff,
		}
		footerPage = encodeSealFooterPage(footer)
	}
	unflushedMaxLSN := db.unflushedMaxLSN

	ioGen := s.resetGen
	db.flushing = true
	flushDone := make(chan struct{})
	db.flushDone = flushDone
	meta.clearCachedCRC()
	meta.dedicatedFlushing = true
	meta.ReadPins++
	s.beginOffLockIOLocked()
	s.mu.Unlock()

	var dataSynced bool
	var footerSynced bool
	var ioErr error
	h, err := s.acquireHandle(blockID)
	if err != nil {
		ioErr = err
	} else {
		if needWrite {
			ioErr = s.pwriteFull(h.file, writeSlice, int64(startPage)*PageSize)
			if ioErr == nil {
				ioErr = s.io.Fdatasync(h.file)
			}
			if ioErr == nil {
				dataSynced = true
			}
		}
		if ioErr == nil && mustSeal {
			ioErr = s.pwriteFull(h.file, footerPage[:], int64(SealFooterPageIdx)*PageSize)
			if ioErr == nil {
				ioErr = s.io.Fdatasync(h.file)
			}
			if ioErr == nil {
				footerSynced = true
			}
		}
		s.releaseHandle(h)
	}

	s.mu.Lock()
	s.endOffLockIOLocked()
	db.flushing = false
	db.flushDone = nil
	close(flushDone)
	// If db was detached while this off-lock flush was running (e.g. DropPointerFIFO
	// or resetInMemoryLocked), return its pooled backing buffer now that pwriteFull
	// has finished reading writeSlice.
	db.releaseBufLocked()
	// Always wake waiters in evictOneDedicatedLocked (even for seal=false or error)
	// so callers waiting for an in-flight flush to become evictable never deadlock.
	s.notifyDedicatedWaitLocked()

	if s.resetGen != ioGen {
		if ioErr != nil {
			return ioErr
		}
		if err := s.checkOpenLocked(); err != nil {
			return err
		}
		return ErrNeedsCatchup
	}

	curMeta, metaExists := s.blocks[blockID]
	if metaExists && curMeta == meta {
		curMeta.dedicatedFlushing = false
		curMeta.clearCachedCRC()
		if curMeta.ReadPins > 0 {
			curMeta.ReadPins--
		}
	}

	if dataSynced {
		s.bytesWritten += int64(len(writeSlice))
		db.flushedPages = endPage
		db.seg.usedPages = endPage
		if metaExists && curMeta == meta {
			curMeta.UsedPages = endPage
		}
		if hasPartial {
			// Advance to a fresh page so subsequent incremental appends NEVER
			// overwrite an already-durable page (torn-page safety).
			db.curPage = endPage + 1
			db.curPageOff = 0
			db.curPageFirst = NoFirstRecOff
			db.curPageItems = 0
			db.curPageMaxAtMS = math.MinInt64
		}
		if unflushedMaxLSN > s.maxPersistedLSN {
			s.maxPersistedLSN = unflushedMaxLSN
		}
		db.unflushedMinLSN = 0
	}

	if footerSynced {
		s.bytesWritten += PageSize
		if metaExists && curMeta == meta && curMeta.State == BlockStateActive {
			curMeta.State = BlockStateSealed
		}
		db.seg.sealed = true
		s.detachDedicatedLocked(db)
	}

	if metaExists && curMeta == meta {
		s.finishPendingFreeAfterIOLocked(curMeta)
	}
	if ioErr != nil {
		return ioErr
	}
	return s.checkOpenLocked()
}

func (s *ODirectFIFOWheelStore) detachDedicatedLocked(db *dedicatedBuf) {
	if db == nil || db.detached {
		return
	}
	db.detached = true
	db.buf = nil
	db.releaseBufLocked()
	if s.resetGen != db.resetGen {
		return
	}
	s.unlinkDedicatedLRULocked(db)
	if db.ownerKind == SlotOwnerFIFO {
		if st, ok := s.fifos[ptrLaneKey{vshard: db.vshard, ptr: db.ptr, lane: db.lane}]; ok && st.dedicated == db {
			st.dedicated = nil
		}
	} else {
		if wb, ok := s.wheel[wheelBucketKey{vshard: db.vshard, level: db.wheelLevel, bucketTimeSec: db.bucketTimeSec}]; ok && wb.dedicated == db {
			wb.dedicated = nil
		}
	}
	if s.allocatedDedicatedBufs > 0 {
		s.allocatedDedicatedBufs--
	}
	s.refreshPendingBlockWorkLocked()
	s.notifyDedicatedWaitLocked()
}

// flushStagingSlabLocked writes slab as a 64 KiB self-describing slot into the
// vshard's active (parked-segregated) 0x11 shared block. All disk I/O runs
// strictly OUTSIDE s.mu.
func (s *ODirectFIFOWheelStore) flushStagingSlabLocked(slab *stagingSlab, forceSync bool) (*coldSegRef, error) {
	if slab == nil || slab.detached {
		return nil, nil
	}
	for slab.popping && slab.popDone != nil {
		ch := slab.popDone
		s.mu.Unlock()
		<-ch
		s.mu.Lock()
		if err := s.checkOpenLocked(); err != nil {
			return nil, err
		}
		if slab.detached {
			return nil, nil
		}
	}
	// If all items were already consumed in RAM, simply drop the slab.
	if slab.consumedIdx >= slab.itemCount {
		s.detachStagingSlabLocked(slab)
		return nil, nil
	}

	// If partially consumed in RAM or LanePriority (strict (AtMS, ItemIDHash) order),
	// repack/sort remaining items before writing to disk.
	sortPrio := slab.ownerKind == SlotOwnerFIFO && slab.lane == LanePriority
	if slab.consumedIdx > 0 || sortPrio {
		if err := repackStagingSlab(slab, sortPrio); err != nil {
			return nil, err
		}
	}

	// Pin slab via popping=true before getOrOpenSharedWriterLocked (which may
	// release s.mu to allocate a new 0x11 block or wait on writer I/O).
	slab.popping = true
	popDone := make(chan struct{})
	slab.popDone = popDone
	releaseSlabPop := func() {
		if slab.popDone == popDone {
			slab.popping = false
			slab.popDone = nil
			close(popDone)
		}
	}
	defer releaseSlabPop()

	parked := slab.ownerKind == SlotOwnerFIFO && slab.parked
	w, err := s.getOrOpenSharedWriterLocked(slab.vshard, slab.ownerKind, parked)
	if err != nil {
		return nil, err
	}
	if err := s.checkOpenLocked(); err != nil {
		return nil, err
	}
	if slab.detached || slab.consumedIdx >= slab.itemCount {
		s.detachStagingSlabLocked(slab)
		return nil, nil
	}
	meta, ok := s.blocks[w.blockID]
	if !ok || meta.State != BlockStateActive {
		return nil, ErrNeedsCatchup
	}

	var seq uint64
	rollbackSeq := func() {}
	if slab.ownerKind == SlotOwnerFIFO {
		st := s.getOrCreateFIFOLocked(slab.vshard, slab.ptr, slab.lane, slab.parked)
		seq = st.nextSeqNum
		st.nextSeqNum++
		rollbackSeq = func() {
			if st.nextSeqNum == seq+1 {
				st.nextSeqNum = seq
			}
		}
	} else {
		wb := s.getOrCreateWheelBucketLocked(slab.vshard, slab.wheelLevel, slab.bucketTimeSec)
		seq = wb.nextSeqNum
		wb.nextSeqNum++
		rollbackSeq = func() {
			if wb.nextSeqNum == seq+1 {
				wb.nextSeqNum = seq
			}
		}
	}

	slotIdx := w.nextSlot
	laneOrLevel := uint8(slab.lane)
	if slab.ownerKind == SlotOwnerWheel {
		laneOrLevel = slab.wheelLevel
	}
	var slotFlags uint16
	if parked {
		slotFlags = uint16(BlockFlagParked)
	}

	slotHdr := SharedSlotHeader{
		OwnerKind:     slab.ownerKind,
		LaneOrLevel:   laneOrLevel,
		VShard:        slab.vshard,
		BlockEpoch:    w.blockEpoch,
		PointerHash:   slab.ptr,
		BucketTimeSec: slab.bucketTimeSec,
		SeqNum:        seq,
		MinAtMS:       slab.minAtMS,
		MaxAtMS:       slab.maxAtMS,
		MinGroupTS:    slab.minGroupTS,
		MaxGroupTS:    slab.maxGroupTS,
		MinEnqueueLSN: slab.minEnqueueLSN,
		MaxEnqueueLSN: slab.maxEnqueueLSN,
		ItemCount:     slab.itemCount,
		ValidBytes:    uint32(slab.payloadLen),
		SlotIdx:       slotIdx,
		Flags:         slotFlags,
	}
	// Zero unused tail of the 64 KiB slot for deterministic bytes on disk.
	clear(slab.buf[SlotHeaderSize+slab.payloadLen:])
	encodeSharedSlot(slab.buf, slotHdr)

	lsnSpan := uint32(slotDirLSNSpanMax)
	if slab.maxEnqueueLSN >= slab.minEnqueueLSN {
		diff := slab.maxEnqueueLSN - slab.minEnqueueLSN
		if diff < slotDirLSNSpanMax {
			lsnSpan = uint32(diff)
		}
	}
	newEntry := SlotDirEntry{
		OwnerKind:     slab.ownerKind,
		LaneOrLevel:   laneOrLevel,
		VShard:        slab.vshard,
		ItemCount:     uint16(slab.itemCount),
		ValidBytes:    uint16(slab.payloadLen),
		PointerHash:   slab.ptr,
		BucketTimeSec: slab.bucketTimeSec,
		SeqNum:        seq,
		MinAtMS:       slab.minAtMS,
		MaxAtMS:       slab.maxAtMS,
		MinGroupTS:    slab.minGroupTS,
		MaxGroupTS:    slab.maxGroupTS,
		MaxEnqueueLSN: slab.maxEnqueueLSN,
		LSNSpan:       lsnSpan,
	}

	shouldSeal := slotIdx+1 >= SharedSlotsPerBlock
	needSync := forceSync || shouldSeal
	needsRewrite := w.needsRewrite
	syncedSlot := w.syncedSlot
	blockID := w.blockID
	slotOff := int64(PageSize) + int64(slotIdx)*SharedSlotSize
	slotData := slab.buf[:SharedSlotSize]

	var dirPage [SlotDirSize]byte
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
	meta.ReadPins++
	s.beginOffLockIOLocked()
	s.mu.Unlock()

	var slotWritten bool
	var slotSynced bool
	var dirSynced bool
	var syncFailed bool
	var ioErr error
	h, err := s.acquireHandle(blockID)
	if err != nil {
		ioErr = err
	} else {
		if werr := s.pwriteFull(h.file, slotData, slotOff); werr != nil {
			ioErr = werr
		} else {
			slotWritten = true
		}
		if ioErr == nil && needSync {
			if needsRewrite && syncedSlot < slotIdx {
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
			if ioErr == nil {
				if serr := s.io.Fdatasync(h.file); serr != nil {
					ioErr = serr
					syncFailed = true
				} else {
					slotSynced = true
				}
			}
		}
		if ioErr == nil && shouldSeal {
			if werr := s.pwriteFull(h.file, dirPage[:], int64(SlotDirStartPageIdx)*PageSize); werr != nil {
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

	curMeta, metaExists := s.blocks[blockID]
	if metaExists && curMeta == meta && curMeta.ReadPins > 0 {
		curMeta.ReadPins--
	}

	if !metaExists || curMeta != meta {
		return nil, ErrNeedsCatchup
	}
	// Defense-in-depth: never attach a slot or detach slab if the target block
	// is no longer BlockStateActive.
	if curMeta.State != BlockStateActive {
		rollbackSeq()
		s.finishPendingFreeAfterIOLocked(curMeta)
		if ioErr != nil {
			return nil, ioErr
		}
		if err := s.checkOpenLocked(); err != nil {
			return nil, err
		}
		return nil, ErrNeedsCatchup
	}

	if !slotWritten {
		rollbackSeq()
		s.finishPendingFreeAfterIOLocked(curMeta)
		return nil, ioErr
	}
	s.bytesWritten += SharedSlotSize

	if needSync && !slotSynced {
		if syncFailed {
			w.needsRewrite = true
		}
		rollbackSeq()
		s.finishPendingFreeAfterIOLocked(curMeta)
		return nil, ioErr
	}

	// Slot write succeeded: the block now contains a new live slot, cancelling any
	// deferred-free request raised while earlier slots drained during w.ioBusy.
	curMeta.pendingFreeAfterIO = false
	curMeta.pendingFreeDeferCkpt = false

	w.entries[slotIdx] = newEntry
	w.nextSlot = slotIdx + 1
	if slotSynced {
		w.needsRewrite = false
		for slot := w.syncedSlot; slot < w.nextSlot; slot++ {
			if w.entries[slot].MaxEnqueueLSN > s.maxPersistedLSN {
				s.maxPersistedLSN = w.entries[slot].MaxEnqueueLSN
			}
		}
		w.syncedSlot = w.nextSlot
	}

	// Record slot in meta.Slots and owner's segment list BEFORE handling Page 1023
	// seal result so a Page-1023 write/fsync error on slot 61 never orphans slot 61
	// or double-flushes slab.
	seg := &coldSegRef{
		blockID:       w.blockID,
		blockEpoch:    w.blockEpoch,
		blockType:     BlockTypeFIFOSharedSlab,
		slotIdx:       slotIdx,
		seqNum:        seq,
		vshard:        slab.vshard,
		ownerKind:     slab.ownerKind,
		ptr:           slab.ptr,
		lane:          slab.lane,
		wheelLevel:    slab.wheelLevel,
		bucketTimeSec: slab.bucketTimeSec,
		parked:        parked,
		minAtMS:       slab.minAtMS,
		maxAtMS:       slab.maxAtMS,
		minGroupTS:    slab.minGroupTS,
		maxGroupTS:    slab.maxGroupTS,
		minEnqueueLSN: slab.minEnqueueLSN,
		maxEnqueueLSN: slab.maxEnqueueLSN,
		totalItems:    slab.itemCount,
		validBytes:    int64(slab.payloadLen),
		sealed:        true,
		live:          true,
	}

	curMeta.Slots[slotIdx] = seg
	curMeta.TotalSlots++
	curMeta.LiveSlots++
	curMeta.TotalItems += int32(slab.itemCount)
	curMeta.LiveItems += int32(slab.itemCount)
	curMeta.ValidBytes += int64(slab.payloadLen)
	if slab.minAtMS < curMeta.MinAtMS {
		curMeta.MinAtMS = slab.minAtMS
	}
	if slab.maxAtMS > curMeta.MaxAtMS {
		curMeta.MaxAtMS = slab.maxAtMS
	}
	if slab.minGroupTS < curMeta.MinGroupTS {
		curMeta.MinGroupTS = slab.minGroupTS
	}
	if slab.maxGroupTS > curMeta.MaxGroupTS {
		curMeta.MaxGroupTS = slab.maxGroupTS
	}
	if slab.minEnqueueLSN < curMeta.MinEnqueueLSN {
		curMeta.MinEnqueueLSN = slab.minEnqueueLSN
	}
	if slab.maxEnqueueLSN > curMeta.MaxEnqueueLSN {
		curMeta.MaxEnqueueLSN = slab.maxEnqueueLSN
	}

	if slab.ownerKind == SlotOwnerFIFO {
		st := s.fifos[ptrLaneKey{vshard: slab.vshard, ptr: slab.ptr, lane: slab.lane}]
		if st != nil {
			st.segs = append(st.segs, seg)
			st.tier1Segs++
		}
	} else {
		wb := s.wheel[wheelBucketKey{vshard: slab.vshard, level: slab.wheelLevel, bucketTimeSec: slab.bucketTimeSec}]
		if wb != nil {
			wb.segs = append(wb.segs, seg)
			if seg.blockEpoch > wb.maxSegEpoch {
				wb.maxSegEpoch = seg.blockEpoch
			}
			wb.tier1Segs++
		}
	}

	s.detachStagingSlabLocked(slab)

	if shouldSeal {
		if dirSynced {
			s.bytesWritten += SlotDirSize
			if curMeta.State == BlockStateActive {
				curMeta.State = BlockStateSealed
			}
			activeMap, _ := s.sharedPoolLocked(w.ownerKind)
			ak := sharedActiveKey{vshard: w.vshard, parked: parked}
			if activeMap[ak] == w {
				delete(activeMap, ak)
				s.refreshPendingBlockWorkLocked()
			}
			if curMeta.activeWriter == w {
				curMeta.activeWriter = nil
			}
		} else {
			if syncFailed {
				w.needsRewrite = true
			}
			s.maybeRecycleDeferredLocked(curMeta)
			return seg, ioErr
		}
	}
	s.maybeRecycleDeferredLocked(curMeta)
	if err := s.checkOpenLocked(); err != nil {
		return seg, err
	}
	return seg, nil
}

func (s *ODirectFIFOWheelStore) detachStagingSlabLocked(slab *stagingSlab) {
	if slab == nil || slab.detached {
		return
	}
	slab.detached = true
	if s.resetGen != slab.resetGen {
		return
	}
	if slab.ownerKind == SlotOwnerFIFO {
		if st, ok := s.fifos[ptrLaneKey{vshard: slab.vshard, ptr: slab.ptr, lane: slab.lane}]; ok && st.staging == slab {
			st.staging = nil
		}
	} else {
		if wb, ok := s.wheel[wheelBucketKey{vshard: slab.vshard, level: slab.wheelLevel, bucketTimeSec: slab.bucketTimeSec}]; ok && wb.staging == slab {
			wb.staging = nil
		}
	}
	s.removeStagingLRULocked(slab)
}

func (s *ODirectFIFOWheelStore) getOrOpenSharedWriterLocked(vshard VShardID, ownerKind uint8, parked bool) (*sharedBlockWriter, error) {
	if ownerKind == SlotOwnerWheel {
		parked = false
	} else {
		ownerKind = SlotOwnerFIFO
	}
	activeMap, allocMap := s.sharedPoolLocked(ownerKind)
	ak := sharedActiveKey{vshard: vshard, parked: parked}
	for {
		if err := s.checkOpenLocked(); err != nil {
			return nil, err
		}
		if w, ok := activeMap[ak]; ok {
			if w.ioBusy {
				ch := w.ioDone
				s.mu.Unlock()
				<-ch
				s.mu.Lock()
				continue
			}
			if m, exists := s.blocks[w.blockID]; !exists || m.State != BlockStateActive || m.BlockEpoch != w.blockEpoch || m.activeWriter != w {
				delete(activeMap, ak)
				s.refreshPendingBlockWorkLocked()
				continue
			}
			// in simulation only, seal a partly used 0x11 block early.  the next
			// slot opens a new block, so a later copy of an item can land in a
			// different block from its older copy.
			if w.nextSlot < SharedSlotsPerBlock &&
				(w.nextSlot == 0 || !sim.BuggifyHit("coldqueue.shared.seal_early", 0.1)) {
				return w, nil
			}
			// Previous writer reached 62 slots but failed sealing Page 1023; retry sealing first.
			if err := s.sealSharedWriterLocked(w); err != nil {
				return nil, err
			}
			continue
		}
		if ch, ok := allocMap[ak]; ok {
			s.mu.Unlock()
			<-ch
			s.mu.Lock()
			continue
		}

		allocGen := s.resetGen
		allocCh := make(chan struct{})
		allocMap[ak] = allocCh

		var flags uint8
		if parked {
			flags |= BlockFlagParked
		}
		if ownerKind == SlotOwnerWheel {
			flags |= BlockFlagSharedWheel
		}
		hdr := BlockHeader{
			BlockType:   BlockTypeFIFOSharedSlab,
			Flags:       flags,
			VShardID:    vshard,
			PrevBlockID: NoPrevBlockID,
		}
		meta, err := s.allocateBlockLocked(hdr)
		if s.resetGen == allocGen && allocMap[ak] == allocCh {
			delete(allocMap, ak)
		}
		close(allocCh)
		if err != nil {
			return nil, err
		}
		if s.resetGen != allocGen {
			return nil, ErrNeedsCatchup
		}
		if ownerKind == SlotOwnerWheel {
			meta.SharedOwnerKind = sharedKindWheel
		} else {
			meta.SharedOwnerKind = sharedKindFIFO
		}
		w := &sharedBlockWriter{
			ownerKind:  ownerKind,
			vshard:     vshard,
			parked:     parked,
			blockID:    meta.BlockID,
			blockEpoch: meta.BlockEpoch,
		}
		meta.activeWriter = w
		activeMap[ak] = w
		s.refreshPendingBlockWorkLocked()
		return w, nil
	}
}

func (s *ODirectFIFOWheelStore) syncSharedWriterLocked(w *sharedBlockWriter) error {
	if w == nil {
		return nil
	}
	activeMap, _ := s.sharedPoolLocked(w.ownerKind)
	ak := sharedActiveKey{vshard: w.vshard, parked: w.parked}
	for w.ioBusy {
		ch := w.ioDone
		s.mu.Unlock()
		<-ch
		s.mu.Lock()
		if err := s.checkOpenLocked(); err != nil {
			return err
		}
	}
	if w.nextSlot >= SharedSlotsPerBlock {
		return s.sealSharedWriterLocked(w)
	}
	if w.syncedSlot >= w.nextSlot {
		return nil
	}
	meta, ok := s.blocks[w.blockID]
	if !ok || meta.State != BlockStateActive || meta.BlockEpoch != w.blockEpoch || meta.activeWriter != w {
		if activeMap[ak] == w {
			delete(activeMap, ak)
			s.refreshPendingBlockWorkLocked()
		}
		return nil
	}

	blockID := w.blockID
	syncedSlot := w.syncedSlot
	nextSlot := w.nextSlot
	needsRewrite := w.needsRewrite

	ioGen := s.resetGen
	w.ioBusy = true
	ioDone := make(chan struct{})
	w.ioDone = ioDone
	meta.ReadPins++
	s.beginOffLockIOLocked()
	s.mu.Unlock()

	var synced bool
	var syncFailed bool
	var ioErr error
	h, err := s.acquireHandle(blockID)
	if err != nil {
		ioErr = err
	} else {
		if needsRewrite {
			// Fsyncgate safety: a prior Fdatasync error cleared dirty flags; re-dirty
			// all unsynced slots before retrying Fdatasync so no slot is lost on crash.
			slotBuf := make([]byte, SharedSlotSize)
			for slot := syncedSlot; slot < nextSlot; slot++ {
				off := int64(PageSize) + int64(slot)*SharedSlotSize
				if _, rerr := s.preadFull(h.file, slotBuf, off); rerr != nil {
					ioErr = rerr
					break
				}
				if werr := s.pwriteFull(h.file, slotBuf, off); werr != nil {
					ioErr = werr
					break
				}
			}
		}
		if ioErr == nil {
			if serr := s.io.Fdatasync(h.file); serr != nil {
				ioErr = serr
				syncFailed = true
			} else {
				synced = true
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
			return ioErr
		}
		if err := s.checkOpenLocked(); err != nil {
			return err
		}
		return ErrNeedsCatchup
	}

	curMeta, metaExists := s.blocks[blockID]
	if metaExists && curMeta == meta && curMeta.ReadPins > 0 {
		curMeta.ReadPins--
	}

	if synced {
		w.needsRewrite = false
		for slot := w.syncedSlot; slot < nextSlot; slot++ {
			if w.entries[slot].MaxEnqueueLSN > s.maxPersistedLSN {
				s.maxPersistedLSN = w.entries[slot].MaxEnqueueLSN
			}
		}
		if nextSlot > w.syncedSlot {
			w.syncedSlot = nextSlot
		}
	} else if syncFailed {
		w.needsRewrite = true
	}

	if metaExists && curMeta == meta {
		s.finishPendingFreeAfterIOLocked(curMeta)
	}
	if ioErr != nil {
		return ioErr
	}
	return s.checkOpenLocked()
}

func (s *ODirectFIFOWheelStore) sealSharedWriterLocked(w *sharedBlockWriter) error {
	if w == nil {
		return nil
	}
	activeMap, _ := s.sharedPoolLocked(w.ownerKind)
	ak := sharedActiveKey{vshard: w.vshard, parked: w.parked}

	for w.ioBusy {
		ch := w.ioDone
		s.mu.Unlock()
		<-ch
		s.mu.Lock()
		if err := s.checkOpenLocked(); err != nil {
			return err
		}
	}

	meta, ok := s.blocks[w.blockID]
	if !ok ||
		meta.BlockEpoch != w.blockEpoch ||
		meta.activeWriter != w ||
		meta.State != BlockStateActive {
		if activeMap[ak] == w {
			delete(activeMap, ak)
			s.refreshPendingBlockWorkLocked()
		}
		if ok && meta.BlockEpoch == w.blockEpoch && meta.activeWriter == w {
			meta.activeWriter = nil
		}
		return nil
	}
	if w.nextSlot == 0 {
		if activeMap[ak] == w {
			delete(activeMap, ak)
			s.refreshPendingBlockWorkLocked()
		}
		if meta.activeWriter == w {
			meta.activeWriter = nil
		}
		s.freeBlockLocked(w.blockID, false)
		return nil
	}

	blockID := w.blockID
	syncedSlot := w.syncedSlot
	nextSlot := w.nextSlot
	needsRewrite := w.needsRewrite
	var dirFlags uint16
	if w.parked {
		dirFlags = uint16(BlockFlagParked)
	}
	dirPage := encodeSlotDirPage(w.blockEpoch, dirFlags, w.entries[:nextSlot])

	ioGen := s.resetGen
	w.ioBusy = true
	ioDone := make(chan struct{})
	w.ioDone = ioDone
	meta.ReadPins++
	s.beginOffLockIOLocked()
	s.mu.Unlock()

	var slotsSynced bool
	var dirSynced bool
	var syncFailed bool
	var ioErr error
	h, err := s.acquireHandle(blockID)
	if err != nil {
		ioErr = err
	} else {
		if syncedSlot < nextSlot {
			if needsRewrite {
				slotBuf := make([]byte, SharedSlotSize)
				for slot := syncedSlot; slot < nextSlot; slot++ {
					off := int64(PageSize) + int64(slot)*SharedSlotSize
					if _, rerr := s.preadFull(h.file, slotBuf, off); rerr != nil {
						ioErr = rerr
						break
					}
					if werr := s.pwriteFull(h.file, slotBuf, off); werr != nil {
						ioErr = werr
						break
					}
				}
			}
			if ioErr == nil {
				if serr := s.io.Fdatasync(h.file); serr != nil {
					ioErr = serr
					syncFailed = true
				} else {
					slotsSynced = true
				}
			}
		}
		if ioErr == nil {
			if werr := s.pwriteFull(h.file, dirPage[:], int64(SlotDirStartPageIdx)*PageSize); werr != nil {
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
			return ioErr
		}
		if err := s.checkOpenLocked(); err != nil {
			return err
		}
		return ErrNeedsCatchup
	}

	curMeta, metaExists := s.blocks[blockID]
	if metaExists && curMeta == meta && curMeta.ReadPins > 0 {
		curMeta.ReadPins--
	}

	if slotsSynced {
		w.needsRewrite = false
		for slot := w.syncedSlot; slot < nextSlot; slot++ {
			if w.entries[slot].MaxEnqueueLSN > s.maxPersistedLSN {
				s.maxPersistedLSN = w.entries[slot].MaxEnqueueLSN
			}
		}
		if nextSlot > w.syncedSlot {
			w.syncedSlot = nextSlot
		}
	}
	if syncFailed {
		w.needsRewrite = true
	}
	if dirSynced {
		s.bytesWritten += SlotDirSize
		if metaExists && curMeta == meta && curMeta.State == BlockStateActive {
			curMeta.State = BlockStateSealed
		}
		if activeMap[ak] == w {
			delete(activeMap, ak)
			s.refreshPendingBlockWorkLocked()
		}
		if metaExists && curMeta == meta && curMeta.activeWriter == w {
			curMeta.activeWriter = nil
		}
	}
	if metaExists && curMeta == meta {
		s.finishPendingFreeAfterIOLocked(curMeta)
	}
	if ioErr != nil {
		return ioErr
	}
	return s.checkOpenLocked()
}

// --- Segment Reading (runs WITHOUT s.mu locked!) ---

func decodeDedicatedRAMItems(buf []byte, curPage uint16, curPageOff uint16) ([]ColdItem, error) {
	return decodeDedicatedRAMItemsFrom(buf, curPage, curPageOff, 0)
}

func decodeDedicatedRAMItemsFrom(buf []byte, curPage uint16, curPageOff uint16, skipCount int) ([]ColdItem, error) {
	if curPage == 0 {
		return nil, nil
	}
	lastPage := curPage
	if curPageOff == 0 {
		lastPage = curPage - 1
	}
	if lastPage == 0 {
		return nil, nil
	}
	streamPtr := getColdBufZeroLen(int(lastPage) * PagePayloadCapacity)
	defer putColdBuf(streamPtr)
	stream := *streamPtr
	for p := uint16(1); p <= lastPage; p++ {
		pageBase := int(p-1) * PageSize
		var valid int
		if p == curPage && curPageOff > 0 {
			valid = int(curPageOff)
		} else {
			// Full or finalized page: read ValidBytes from its 32B frame.
			valid = int(uint16(buf[pageBase+16]) | uint16(buf[pageBase+17])<<8)
		}
		if valid > PagePayloadCapacity {
			return nil, fmt.Errorf("%w: invalid RAM page ValidBytes=%d", ErrCorruptData, valid)
		}
		stream = append(stream, buf[pageBase+PageFrameSize:pageBase+PageFrameSize+valid]...)
	}
	return decodeColdItemStreamFrom(stream, skipCount)
}

type ramPageAnchor struct {
	pageIdx   uint16
	streamOff int
}

type ramDedicatedChunk struct {
	streamPtr   *[]byte
	stream      []byte
	anchors     []ramPageAnchor
	baseIdx     uint32
	consumedIdx uint32
	reachedEnd  bool
	filter      itemKeyFilter
}

// pageMeta returns (FirstRecOff, ValidBytes, ItemCount) for 1-based page p in db.buf.
// For the open unfinalized page (p == db.curPage && db.curPageOff > 0), live writer
// fields are authoritative rather than any stale page frame header in db.buf.
func (db *dedicatedBuf) pageMeta(p uint16) (firstRecOff uint16, validBytes int, itemCount uint16) {
	if p == db.curPage && db.curPageOff > 0 {
		return db.curPageFirst, int(db.curPageOff), db.curPageItems
	}
	pageBase := int(p-1) * PageSize
	firstRecOff = uint16(db.buf[pageBase+14]) | uint16(db.buf[pageBase+15])<<8
	validBytes = int(uint16(db.buf[pageBase+16]) | uint16(db.buf[pageBase+17])<<8)
	itemCount = uint16(db.buf[pageBase+18]) | uint16(db.buf[pageBase+19])<<8
	return firstRecOff, validBytes, itemCount
}

// snapshotDedicatedRAMChunkLocked copies a bounded window of unread payload bytes
// starting at startPage (whose FirstRecOff begins item baseIdx) from db.buf under
// s.mu without decoding any ColdItems. The copied chunk contains complete records
// covering the pop budget (plus any multi-page record tail) so decoding and
// isCanceled evaluation run strictly outside s.mu in O(batchSize).
func snapshotDedicatedRAMChunkLocked(
	db *dedicatedBuf,
	startPage uint16,
	baseIdx uint32,
	consumedIdx uint32,
	maxItems int,
	maxBytes int64,
	needLookahead bool,
) (ramDedicatedChunk, error) {
	if db == nil || db.curPage == 0 {
		return ramDedicatedChunk{baseIdx: baseIdx, consumedIdx: consumedIdx, reachedEnd: true}, nil
	}
	lastPage := db.curPage
	if db.curPageOff == 0 {
		lastPage = db.curPage - 1
	}
	if lastPage == 0 {
		return ramDedicatedChunk{baseIdx: baseIdx, consumedIdx: consumedIdx, reachedEnd: true}, nil
	}
	if startPage < 1 {
		startPage = 1
		baseIdx = 0
	}
	if startPage > lastPage {
		return ramDedicatedChunk{baseIdx: baseIdx, consumedIdx: consumedIdx, reachedEnd: true}, nil
	}

	const maxRAMChunkPages uint16 = 64 // cap per-iteration copy under s.mu to ~256 KiB

	skipItems := uint32(0)
	if consumedIdx > baseIdx {
		skipItems = consumedIdx - baseIdx
	}
	wantItems := uint32(0)
	if maxItems > 0 {
		wantItems = skipItems + uint32(maxItems)
		if needLookahead {
			wantItems++
		}
	}

	startFirst, startValid, _ := db.pageMeta(startPage)
	if startValid > PagePayloadCapacity {
		return ramDedicatedChunk{}, fmt.Errorf("%w: invalid RAM page %d ValidBytes=%d", ErrCorruptData, startPage, startValid)
	}
	if startFirst == NoFirstRecOff || int(startFirst) >= startValid {
		return ramDedicatedChunk{}, fmt.Errorf("%w: invalid RAM startPage %d FirstRecOff=%d ValidBytes=%d", ErrCorruptData, startPage, startFirst, startValid)
	}

	// walk page headers in O(batchPages) to select [startPage ..  endPage].
	endPage := startPage
	var itemsInWindow uint32
	var bytesAfterSkip int64
	totalCopyBytes := 0
	pagesSelected := uint16(0)

	for p := startPage; p <= lastPage; p++ {
		firstOff, valid, itemCnt := db.pageMeta(p)
		if valid > PagePayloadCapacity {
			return ramDedicatedChunk{}, fmt.Errorf("%w: invalid RAM page %d ValidBytes=%d", ErrCorruptData, p, valid)
		}
		pageBytes := valid
		if p == startPage {
			pageBytes = valid - int(firstOff)
		}
		totalCopyBytes += pageBytes

		prevItems := itemsInWindow
		itemsInWindow += uint32(itemCnt)
		if prevItems >= skipItems {
			bytesAfterSkip += int64(pageBytes)
		} else if itemsInWindow > skipItems && skipItems == 0 {
			bytesAfterSkip += int64(pageBytes)
		}
		endPage = p
		pagesSelected++

		if itemsInWindow <= skipItems {
			continue
		}
		if wantItems > 0 && itemsInWindow >= wantItems {
			break
		}
		if maxBytes > 0 && bytesAfterSkip >= maxBytes+PagePayloadCapacity {
			if !needLookahead || itemsInWindow > skipItems+1 {
				break
			}
		}
		if pagesSelected >= maxRAMChunkPages {
			// For LanePriority, avoid stopping right at maxItems without +1 lookahead.
			if !needLookahead || wantItems == 0 || itemsInWindow != wantItems-1 {
				break
			}
		}
	}

	// include continuation bytes of any record that started in
	// [startPage .. endPage] and spills into subsequent page(s).
	tailPage := uint16(0)
	tailBytes := 0
	hasTailAnchor := false
	nextP := endPage + 1
	for nextP <= lastPage {
		firstOff, valid, _ := db.pageMeta(nextP)
		if valid > PagePayloadCapacity {
			return ramDedicatedChunk{}, fmt.Errorf("%w: invalid RAM page %d ValidBytes=%d", ErrCorruptData, nextP, valid)
		}
		if firstOff == 0 {
			// Previous record ended cleanly at endPage; nextP starts a new record at offset 0.
			if valid > 0 {
				tailPage = nextP
				hasTailAnchor = true
			}
			break
		}
		if firstOff == NoFirstRecOff {
			// Entire nextP is continuation bytes of the spilling record.
			endPage = nextP
			totalCopyBytes += valid
			nextP++
			continue
		}
		if int(firstOff) > valid {
			return ramDedicatedChunk{}, fmt.Errorf("%w: invalid RAM page %d FirstRecOff=%d ValidBytes=%d", ErrCorruptData, nextP, firstOff, valid)
		}
		// Bytes [0:firstOff) complete the spilling record; a new record starts at firstOff.
		tailPage = nextP
		tailBytes = int(firstOff)
		totalCopyBytes += tailBytes
		if int(firstOff) < valid {
			hasTailAnchor = true
		}
		break
	}

	reachedEnd := nextP > lastPage || (!hasTailAnchor && nextP >= lastPage)

	// copy selected payload bytes into a single contiguous pooled buffer.
	var streamPtr *[]byte
	var stream []byte
	if totalCopyBytes > 0 {
		streamPtr = getColdBufZeroLen(totalCopyBytes)
		stream = *streamPtr
	}
	anchors := make([]ramPageAnchor, 0, int(endPage-startPage)+2)
	for p := startPage; p <= endPage; p++ {
		firstOff, valid, _ := db.pageMeta(p)
		pageBase := int(p-1) * PageSize
		if p == startPage {
			anchors = append(anchors, ramPageAnchor{pageIdx: p, streamOff: 0})
			stream = append(stream, db.buf[pageBase+PageFrameSize+int(firstOff):pageBase+PageFrameSize+valid]...)
		} else {
			if firstOff != NoFirstRecOff && int(firstOff) < valid {
				anchors = append(anchors, ramPageAnchor{pageIdx: p, streamOff: len(stream) + int(firstOff)})
			}
			stream = append(stream, db.buf[pageBase+PageFrameSize:pageBase+PageFrameSize+valid]...)
		}
	}
	if tailPage > 0 {
		if tailBytes > 0 {
			pageBase := int(tailPage-1) * PageSize
			stream = append(stream, db.buf[pageBase+PageFrameSize:pageBase+PageFrameSize+tailBytes]...)
		}
		if hasTailAnchor {
			anchors = append(anchors, ramPageAnchor{pageIdx: tailPage, streamOff: len(stream)})
		}
	}

	return ramDedicatedChunk{
		streamPtr:   streamPtr,
		stream:      stream,
		anchors:     anchors,
		baseIdx:     baseIdx,
		consumedIdx: consumedIdx,
		reachedEnd:  reachedEnd,
	}, nil
}

// decodeDedicatedRAMChunk decodes a copied RAM page window strictly outside s.mu,
// skipping already-consumed prefix records (< consumedIdx) without allocating
// ColdItem byte slices or verifying their CRCs. When chunk.filter is active,
// non-matching records at >= consumedIdx are validated via skipColdItem with
// zero allocations while anchorsOut and nextIdx still track every record.
func decodeDedicatedRAMChunk(chunk ramDedicatedChunk) (items []ColdItem, itemBaseIdx uint32, nextIdx uint32, anchorsOut []pageItemAnchor, reachedEnd bool, err error) {
	if chunk.streamPtr != nil {
		defer putColdBuf(chunk.streamPtr)
	}
	itemBaseIdx = chunk.baseIdx
	if chunk.consumedIdx > itemBaseIdx {
		itemBaseIdx = chunk.consumedIdx
	}
	if len(chunk.stream) == 0 {
		return nil, itemBaseIdx, itemBaseIdx, nil, chunk.reachedEnd, nil
	}

	stream := chunk.stream
	anchors := chunk.anchors
	filterActive := chunk.filter.active()
	decodedOff := 0
	decodedCount := uint32(0)
	anchorCursor := 0

	for decodedOff < len(stream) {
		if len(stream)-decodedOff < ItemRecordHeaderSize {
			return nil, itemBaseIdx, 0, nil, false, fmt.Errorf("%w: truncated RAM item header", ErrCorruptData)
		}
		recLen := int(uint32(stream[decodedOff]) | uint32(stream[decodedOff+1])<<8 |
			uint32(stream[decodedOff+2])<<16 | uint32(stream[decodedOff+3])<<24)
		if recLen < ItemRecordOverhead || recLen > MaxDedicatedRecordBytes {
			return nil, itemBaseIdx, 0, nil, false, fmt.Errorf("%w: invalid RAM item TotalLen=%d", ErrCorruptData, recLen)
		}
		if decodedOff+recLen > len(stream) {
			return nil, itemBaseIdx, 0, nil, false, fmt.Errorf("%w: truncated RAM item body", ErrCorruptData)
		}

		itemIdx := chunk.baseIdx + decodedCount
		for anchorCursor < len(anchors) && anchors[anchorCursor].streamOff < decodedOff {
			anchorCursor++
		}
		if anchorCursor < len(anchors) && anchors[anchorCursor].streamOff == decodedOff {
			anchorsOut = append(anchorsOut, pageItemAnchor{
				pageIdx: anchors[anchorCursor].pageIdx,
				itemIdx: itemIdx,
			})
		}

		if itemIdx < chunk.consumedIdx {
			decodedOff += recLen
			decodedCount++
			continue
		}

		if filterActive && !chunk.filter.matches(ItemKey(stream[decodedOff+4:decodedOff+20])) {
			consumed, derr := skipColdItem(stream[decodedOff : decodedOff+recLen])
			if derr != nil {
				return nil, itemBaseIdx, 0, nil, false, derr
			}
			decodedOff += consumed
			decodedCount++
			continue
		}

		it, consumed, derr := decodeColdItem(stream[decodedOff : decodedOff+recLen])
		if derr != nil {
			return nil, itemBaseIdx, 0, nil, false, derr
		}
		items = append(items, it)
		decodedOff += consumed
		decodedCount++
	}

	// Emit trailing page anchor at stream end when the final decoded record ended
	// on the boundary of the next page.
	for anchorCursor < len(anchors) && anchors[anchorCursor].streamOff < decodedOff {
		anchorCursor++
	}
	if anchorCursor < len(anchors) && anchors[anchorCursor].streamOff == decodedOff {
		anchorsOut = append(anchorsOut, pageItemAnchor{
			pageIdx: anchors[anchorCursor].pageIdx,
			itemIdx: chunk.baseIdx + decodedCount,
		})
	}

	nextIdx = max(itemBaseIdx, chunk.baseIdx+decodedCount)
	return items, itemBaseIdx, nextIdx, anchorsOut, chunk.reachedEnd, nil
}

type pageItemAnchor struct {
	pageIdx uint16
	itemIdx uint32
}

const maxChunkPages uint16 = 64

type dedicatedReadLimits struct {
	maxItems      int
	maxBytes      int64
	needLookahead bool
	isolatedHint  bool
	filter        itemKeyFilter
}

// readDiskDedicatedChunk returns complete items starting at itemBaseIdx =
// max(baseIdx, consumedIdx) through the first read that meets either limit.
// Records before consumedIdx (and records rejected by limits.filter) are
// validated (bounds, CRC, field lengths) via skipColdItem without allocating
// ColdItem slices; page anchors, byte/item limits, and nextIdx remain exact.
// An isolated hint needs every record starting on its page because the page
// number alone cannot identify the item.
func (s *ODirectFIFOWheelStore) readDiskDedicatedChunk(
	blockID uint32,
	blockEpoch uint64,
	usedPages uint16,
	startPage uint16,
	baseIdx uint32,
	consumedIdx uint32,
	limits dedicatedReadLimits,
) (items []ColdItem, itemBaseIdx uint32, nextIdx uint32, anchorsOut []pageItemAnchor, reachedEnd bool, bytesRead int64, err error) {
	maxItems, maxBytes, needLookahead := limits.maxItems, limits.maxBytes, limits.needLookahead
	filterActive := limits.filter.active()
	if startPage < 1 {
		startPage = 1
		baseIdx = 0
	}
	itemBaseIdx = baseIdx
	if consumedIdx > itemBaseIdx {
		itemBaseIdx = consumedIdx
	}
	if usedPages == 0 || startPage > usedPages {
		return nil, itemBaseIdx, itemBaseIdx, nil, true, 0, nil
	}

	h, err := s.acquireHandle(blockID)
	if err != nil {
		return nil, itemBaseIdx, 0, nil, false, 0, err
	}
	defer s.releaseHandle(h)

	chunkPages := maxChunkPages
	switch {
	case limits.isolatedHint || (maxItems > 0 && maxItems <= 16):
		chunkPages = 4
	case maxItems > 0 && maxItems <= 64:
		chunkPages = 16
	}

	type pageAnchor struct {
		pageIdx   uint16
		streamOff int
	}
	var anchors []pageAnchor
	var rawBufPtr *[]byte
	var streamBufPtr *[]byte
	defer func() {
		putColdBuf(rawBufPtr)
		putColdBuf(streamBufPtr)
	}()

	curPage := startPage
	decodedOff := 0
	decodedCount := uint32(0)
	anchorCursor := 0
	var availBytes int64
	var prevAvailBytes int64

	needItems := 0
	if maxItems > 0 {
		needItems = maxItems
	}

	for curPage <= usedPages {
		pagesToRead := chunkPages
		if rem := usedPages - curPage + 1; rem < pagesToRead {
			pagesToRead = rem
		}
		readBytes := int(pagesToRead) * PageSize
		if rawBufPtr == nil || cap(*rawBufPtr) < readBytes {
			putColdBuf(rawBufPtr)
			rawBufPtr = getColdBuf(readBytes)
		}
		rawBuf := (*rawBufPtr)[:readBytes]
		n, rerr := s.preadFull(h.file, rawBuf, int64(curPage)*PageSize)
		bytesRead += int64(n)
		if rerr != nil {
			return nil, itemBaseIdx, 0, nil, false, bytesRead, rerr
		}

		if streamBufPtr == nil {
			streamBufPtr = getColdBufZeroLen(int(pagesToRead) * PagePayloadCapacity)
		}
		for i := uint16(0); i < pagesToRead; i++ {
			p := curPage + i
			pageSlice := rawBuf[int(i)*PageSize : int(i+1)*PageSize]
			frame, ferr := decodePageFrame(pageSlice, blockEpoch, p)
			if ferr != nil {
				return nil, itemBaseIdx, 0, nil, false, bytesRead, ferr
			}
			valid := int(frame.ValidBytes)
			if p == startPage {
				if frame.FirstRecOff == NoFirstRecOff || int(frame.FirstRecOff) > valid {
					return nil, itemBaseIdx, 0, nil, false, bytesRead, fmt.Errorf("%w: invalid startPage %d FirstRecOff=%d", ErrCorruptData, p, frame.FirstRecOff)
				}
				anchors = append(anchors, pageAnchor{pageIdx: p, streamOff: 0})
				streamBufPtr = appendColdBuf(streamBufPtr, pageSlice[PageFrameSize+int(frame.FirstRecOff):PageFrameSize+valid])
			} else {
				if frame.FirstRecOff != NoFirstRecOff && int(frame.FirstRecOff) < valid {
					anchors = append(anchors, pageAnchor{pageIdx: p, streamOff: len(*streamBufPtr) + int(frame.FirstRecOff)})
				}
				streamBufPtr = appendColdBuf(streamBufPtr, pageSlice[PageFrameSize:PageFrameSize+valid])
			}
		}
		curPage += pagesToRead

		stream := *streamBufPtr
		// Decode all complete records currently available in stream.
		var missingBytes int
		for decodedOff < len(stream) {
			if len(stream)-decodedOff < ItemRecordHeaderSize {
				if curPage > usedPages {
					return nil, itemBaseIdx, 0, nil, false, bytesRead, fmt.Errorf("%w: truncated trailing item header", ErrCorruptData)
				}
				break // spans into next chunk
			}
			recLen := int(uint32(stream[decodedOff]) | uint32(stream[decodedOff+1])<<8 |
				uint32(stream[decodedOff+2])<<16 | uint32(stream[decodedOff+3])<<24)
			if recLen < ItemRecordOverhead || recLen > MaxDedicatedRecordBytes {
				return nil, itemBaseIdx, 0, nil, false, bytesRead, fmt.Errorf("%w: invalid item TotalLen=%d", ErrCorruptData, recLen)
			}
			if decodedOff+recLen > len(stream) {
				if curPage > usedPages {
					return nil, itemBaseIdx, 0, nil, false, bytesRead, fmt.Errorf("%w: truncated trailing item body", ErrCorruptData)
				}
				missingBytes = decodedOff + recLen - len(stream)
				break // multi-page record spans into next chunk
			}
			itemIdx := baseIdx + decodedCount
			for anchorCursor < len(anchors) && anchors[anchorCursor].streamOff < decodedOff {
				anchorCursor++
			}
			if anchorCursor < len(anchors) && anchors[anchorCursor].streamOff == decodedOff {
				anchorsOut = append(anchorsOut, pageItemAnchor{
					pageIdx: anchors[anchorCursor].pageIdx,
					itemIdx: itemIdx,
				})
			}

			if itemIdx < consumedIdx {
				consumed, derr := skipColdItem(stream[decodedOff : decodedOff+recLen])
				if derr != nil {
					return nil, itemBaseIdx, 0, nil, false, bytesRead, derr
				}
				decodedOff += consumed
				decodedCount++
				continue
			}

			if filterActive && !limits.filter.matches(ItemKey(stream[decodedOff+4:decodedOff+20])) {
				consumed, derr := skipColdItem(stream[decodedOff : decodedOff+recLen])
				if derr != nil {
					return nil, itemBaseIdx, 0, nil, false, bytesRead, derr
				}
				prevAvailBytes = availBytes
				availBytes += int64(consumed)
				decodedOff += consumed
				decodedCount++
				continue
			}

			it, consumed, derr := decodeColdItem(stream[decodedOff : decodedOff+recLen])
			if derr != nil {
				return nil, itemBaseIdx, 0, nil, false, bytesRead, derr
			}
			prevAvailBytes = availBytes
			availBytes += int64(consumed)
			items = append(items, it)
			decodedOff += consumed
			decodedCount++
		}

		availAfterConsumed := int(baseIdx) + int(decodedCount) - int(consumedIdx)
		if availAfterConsumed > 0 {
			if needItems > 0 && availAfterConsumed >= needItems {
				break
			}
			if maxBytes > 0 {
				if !needLookahead && availBytes >= maxBytes {
					break
				}
				if needLookahead && (prevAvailBytes >= maxBytes || (availBytes > maxBytes && availAfterConsumed >= 2)) {
					break
				}
			}
		}
		if limits.isolatedHint && missingBytes > 0 {
			// the header gives the rest of the record size.  read those
			// pages directly to avoid a series of small reads for a large item.
			chunkPages = min(maxChunkPages, uint16((missingBytes+PagePayloadCapacity-1)/PagePayloadCapacity))
		} else if chunkPages < maxChunkPages {
			chunkPages *= 2
			if chunkPages > maxChunkPages {
				chunkPages = maxChunkPages
			}
		}
	}

	nextIdx = max(itemBaseIdx, baseIdx+decodedCount)
	return items, itemBaseIdx, nextIdx, anchorsOut, curPage > usedPages, bytesRead, nil
}

// readDiskSharedSlotRaw reads and validates the header of one 64 KiB shared
// slab slot into a pooled buffer. On success the caller owns bufPtr and MUST
// return it via putColdBuf.
func (s *ODirectFIFOWheelStore) readDiskSharedSlotRaw(
	blockID uint32,
	blockEpoch uint64,
	slotIdx uint16,
) (bufPtr *[]byte, validBytes int, bytesRead int64, err error) {
	h, err := s.acquireHandle(blockID)
	if err != nil {
		return nil, 0, 0, err
	}
	defer s.releaseHandle(h)

	slotBufPtr := getColdBuf(SharedSlotSize)
	slotBuf := *slotBufPtr
	slotOff := int64(PageSize) + int64(slotIdx)*SharedSlotSize
	n, err := s.preadFull(h.file, slotBuf, slotOff)
	if err != nil {
		putColdBuf(slotBufPtr)
		return nil, 0, int64(n), err
	}
	hdr, err := decodeSharedSlotHeader(slotBuf, blockEpoch, slotIdx)
	if err != nil {
		putColdBuf(slotBufPtr)
		return nil, 0, int64(n), err
	}
	return slotBufPtr, int(hdr.ValidBytes), int64(n), nil
}

func (s *ODirectFIFOWheelStore) readDiskSegmentItems(blockID uint32, blockEpoch uint64, blockType BlockType, slotIdx uint16, usedPages uint16) ([]ColdItem, int64, error) {
	return s.readDiskSegmentItemsFiltered(blockID, blockEpoch, blockType, slotIdx, usedPages, 0, itemKeyFilter{})
}

func (s *ODirectFIFOWheelStore) readDiskSegmentItemsFrom(blockID uint32, blockEpoch uint64, blockType BlockType, slotIdx uint16, usedPages uint16, skipCount int) ([]ColdItem, int64, error) {
	return s.readDiskSegmentItemsFiltered(blockID, blockEpoch, blockType, slotIdx, usedPages, skipCount, itemKeyFilter{})
}

func (s *ODirectFIFOWheelStore) readDiskSegmentItemsFiltered(blockID uint32, blockEpoch uint64, blockType BlockType, slotIdx uint16, usedPages uint16, skipCount int, filter itemKeyFilter) ([]ColdItem, int64, error) {
	if blockType == BlockTypeFIFOSharedSlab {
		slotBufPtr, validBytes, n, err := s.readDiskSharedSlotRaw(blockID, blockEpoch, slotIdx)
		if err != nil {
			return nil, n, err
		}
		defer putColdBuf(slotBufPtr)
		items, err := decodeColdItemStreamFiltered((*slotBufPtr)[SlotHeaderSize:SlotHeaderSize+validBytes], skipCount, filter)
		if err != nil {
			return nil, n, err
		}
		return items, n, nil
	}

	h, err := s.acquireHandle(blockID)
	if err != nil {
		return nil, 0, err
	}
	defer s.releaseHandle(h)

	if usedPages == 0 {
		return nil, 0, nil
	}
	rawPtr := getColdBuf(int(usedPages) * PageSize)
	defer putColdBuf(rawPtr)
	raw := *rawPtr
	n, err := s.preadFull(h.file, raw, PageSize)
	if err != nil {
		return nil, int64(n), err
	}
	streamPtr := getColdBufZeroLen(int(usedPages) * PagePayloadCapacity)
	defer putColdBuf(streamPtr)
	stream := *streamPtr
	for p := uint16(1); p <= usedPages; p++ {
		pageSlice := raw[int(p-1)*PageSize : int(p)*PageSize]
		frame, err := decodePageFrame(pageSlice, blockEpoch, p)
		if err != nil {
			return nil, int64(n), err
		}
		stream = append(stream, pageSlice[PageFrameSize:PageFrameSize+int(frame.ValidBytes)]...)
	}
	items, err := decodeColdItemStreamFiltered(stream, skipCount, filter)
	if err != nil {
		return nil, int64(n), err
	}
	return items, int64(n), nil
}

// PopFIFO sequentially pops up to maxItems / maxBytes from (vshard, ptr, lane),
// filtering canceled items via isCanceled (invoked outside s.mu) and freeing
// drained unpinned blocks/slots in O(1).
func (s *ODirectFIFOWheelStore) PopFIFO(
	ctx context.Context,
	vshard VShardID,
	ptr PointerHash,
	lane LaneID,
	maxItems int,
	maxBytes int64,
	isCanceled ItemTombstoneCheck,
	dst *[]ColdItem,
) (PopStats, error) {
	if dst == nil {
		return PopStats{}, fmt.Errorf("%w: nil dst", ErrInvalidArg)
	}
	var stats PopStats
	stats.NewWatermarkMS = EmptyWatermarkMS

	if maxItems <= 0 && maxBytes <= 0 {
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

	var poppedBytes int64
	byteBudgetHit := false
	budgetExhausted := func() bool {
		if byteBudgetHit {
			return true
		}
		if maxItems > 0 && stats.ItemsPopped >= maxItems {
			return true
		}
		if maxBytes > 0 && poppedBytes >= maxBytes && stats.ItemsPopped > 0 {
			return true
		}
		return false
	}
	finalizeStats := func() {
		s.mu.Lock()
		if !s.closed && !s.needsCatchup {
			stats.NewWatermarkMS = s.coldWatermarkLocked(vshard, ptr, lane)
			stats.ColdEmpty = stats.NewWatermarkMS == EmptyWatermarkMS
		}
		s.mu.Unlock()
	}

	for !budgetExhausted() {
		if err := ctx.Err(); err != nil {
			finalizeStats()
			return stats, err
		}

		// Step 1: Under s.mu, locate the head segment or staging slab and pin/copy it.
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

		// Prune any already-dead head segments.
		for len(st.segs) > 0 && !st.segs[0].live {
			st.segs = st.segs[1:]
		}

		var seg *coldSegRef
		popStaging := false
		stopAtMS := EmptyWatermarkMS

		if lane == LaneNormal {
			if len(st.segs) > 0 {
				seg = st.segs[0]
			} else if st.staging != nil {
				popStaging = true
			}
		} else {
			// LanePriority: pick the earliest MinAtMS across all live segments and
			// active staging slab so out-of-order priority spills always pop earliest
			// AtMS first (tie-breaking by SeqNum).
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
				popStaging = true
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
				// Empty consumed staging slab: let staging branch detach it.
				popStaging = true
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
					remMaxItems := 0
					if maxItems > 0 {
						remMaxItems = maxItems - stats.ItemsPopped
					}
					remMaxBytes := int64(0)
					if maxBytes > 0 {
						remMaxBytes = maxBytes - poppedBytes
						if remMaxBytes < 1 {
							remMaxBytes = 1
						}
					}
					ramChunk, ramSnapErr = snapshotDedicatedRAMChunkLocked(
						st.dedicated,
						readPage,
						readPageBaseIdx,
						consumedIdx,
						remMaxItems,
						remMaxBytes,
						lane == LanePriority,
					)
				}
				fromRAM = true
			} else {
				meta.ReadPins++
				s.beginOffLockIOLocked()
				ioActive = true
			}
			s.mu.Unlock()

			// Step 2: Outside s.mu, decode RAM chunk or read from disk, and evaluate isCanceled.
			var items []ColdItem
			var slotBufPtr *[]byte
			var slotValidBytes int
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
				// Sequential chunked read starting at readPage for low read amp,
				// keeping budget active even when isCanceled != nil (outer loop refills if needed).
				remMaxItems := 0
				if maxItems > 0 {
					remMaxItems = maxItems - stats.ItemsPopped
					if lane == LanePriority {
						remMaxItems++ // +1 lookahead so nextMinAtMS stays exact on partial pops
					}
				}
				remMaxBytes := int64(0)
				if maxBytes > 0 {
					remMaxBytes = maxBytes - poppedBytes
					if remMaxBytes < 1 {
						remMaxBytes = 1
					}
				}
				itemBaseIdx = readPageBaseIdx
				if readPage < 1 {
					itemBaseIdx = 0
				}
				items, itemBaseIdx, _, pageAnchors, reachedSegEnd, bytesRead, readErr = s.readDiskDedicatedChunk(
					blockID, blockEpoch, usedPages, readPage, itemBaseIdx, consumedIdx,
					dedicatedReadLimits{maxItems: remMaxItems, maxBytes: remMaxBytes, needLookahead: lane == LanePriority},
				)
			} else if blockType == BlockTypeFIFOSharedSlab {
				itemBaseIdx = consumedIdx
				slotBufPtr, slotValidBytes, bytesRead, readErr = s.readDiskSharedSlotRaw(blockID, blockEpoch, slotIdx)
			} else {
				itemBaseIdx = consumedIdx
				items, bytesRead, readErr = s.readDiskSegmentItemsFrom(blockID, blockEpoch, blockType, slotIdx, usedPages, int(consumedIdx))
			}

			var segItems []ColdItem
			var segSkippedKeys []ColdIndexKey
			var segPoppedBytes int64
			localSkipped := 0
			newConsumedIdx := consumedIdx
			newConsumedLSN := uint64(0)
			nextMinAtMS := EmptyWatermarkMS

			if readErr == nil {
				// Release activeOffLockIO before invoking user-supplied isCanceled callback
				// so reentrant lifecycle calls cannot self-deadlock on activeOffLockIO.
				if ioActive && isCanceled != nil {
					s.mu.Lock()
					s.endOffLockIOLocked()
					ioActive = false
					s.mu.Unlock()
				}

				if slotBufPtr != nil {
					popRes, popErr := popColdItemStream(
						(*slotBufPtr)[SlotHeaderSize:SlotHeaderSize+slotValidBytes],
						consumedIdx,
						lane,
						stopAtMS,
						maxItems,
						maxBytes,
						stats.ItemsPopped,
						poppedBytes,
						isCanceled,
					)
					putColdBuf(slotBufPtr)
					slotBufPtr = nil
					if popErr != nil {
						readErr = popErr
					} else {
						segItems = popRes.items
						segSkippedKeys = popRes.skippedKeys
						segPoppedBytes = popRes.poppedBytes
						localSkipped = popRes.skipped
						newConsumedIdx = popRes.newConsumedIdx
						newConsumedLSN = popRes.newConsumedLSN
						nextMinAtMS = popRes.nextMinAtMS
						byteBudgetHit = popRes.byteBudgetHit
					}
				} else {
					startRel := 0
					if consumedIdx > itemBaseIdx {
						startRel = int(consumedIdx - itemBaseIdx)
					}
					for rel := startRel; rel < len(items); rel++ {
						idx := int(itemBaseIdx) + rel
						it := items[rel]
						if isCanceled != nil && isCanceled(&items[rel]) {
							localSkipped++
							segSkippedKeys = append(segSkippedKeys, coldIndexKeyOf(it))
							newConsumedIdx = uint32(idx + 1)
							if effLSN := effectiveItemLSN(it); effLSN > newConsumedLSN {
								newConsumedLSN = effLSN
							}
							continue
						}
						if lane == LanePriority && stopAtMS != EmptyWatermarkMS && it.AtMS > stopAtMS {
							break
						}
						itBytes := int64(ItemRecordOverhead + len(it.ItemID) + len(it.ConstraintKeys) + len(it.Payload))
						if maxBytes > 0 && stats.ItemsPopped+len(segItems) > 0 && poppedBytes+segPoppedBytes+itBytes > maxBytes {
							byteBudgetHit = true
							break
						}
						segItems = append(segItems, it)
						segPoppedBytes += itBytes
						newConsumedIdx = uint32(idx + 1)
						if effLSN := effectiveItemLSN(it); effLSN > newConsumedLSN {
							newConsumedLSN = effLSN
						}
						if maxItems > 0 && stats.ItemsPopped+len(segItems) >= maxItems {
							break
						}
					}

					for _, anc := range pageAnchors {
						if anc.itemIdx <= newConsumedIdx && anc.pageIdx >= nextReadPage {
							nextReadPage = anc.pageIdx
							nextReadBaseIdx = anc.itemIdx
						}
					}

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
						// LanePriority segments are sorted by (AtMS, ItemIDHash), so the next
						// unread item is the exact minimum remaining AtMS.
						nextMinAtMS = items[remRel].AtMS
					}
				}
			}
			if readErr != nil {
				putColdBuf(slotBufPtr)
				stats.BytesRead += bytesRead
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

			stats.BytesRead += bytesRead

			// Step 3: Re-acquire s.mu and apply pop progress / O(1) block free.
			// Append committed segment items into *dst atomically with cursor advance
			// so an error on a subsequent segment/chunk never drops already-popped items.
			retiredBlock := false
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
					}
				}
			}
			// Only commit popped items & cursor progress if neither a concurrent PopFIFO
			// (consumedIdx change) nor a concurrent LanePriority re-sort (layoutGen change)
			// nor a lifecycle reset invalidated our off-lock snapshot.
			if !s.closed && !s.needsCatchup && s.resetGen == snapGen && s.blocks[blockID] == meta &&
				seg.live && seg.consumedIdx == consumedIdx && seg.layoutGen == layoutGen {
				localPopped := len(segItems)
				if localPopped > 0 {
					*dst = append(*dst, segItems...)
					stats.ItemsPopped += localPopped
					poppedBytes += segPoppedBytes
				}
				stats.ItemsSkipped += localSkipped
				if len(segSkippedKeys) > 0 {
					stats.SkippedKeys = append(stats.SkippedKeys, segSkippedKeys...)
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
					// Never clobber a lower minAtMS written by a concurrent AppendFIFO
					// while s.mu was unlocked.
					if seg.totalItems == origTotalItems || nextMinAtMS < seg.minAtMS {
						seg.minAtMS = nextMinAtMS
					}
				}
				if m, ok := s.blocks[blockID]; ok && m == meta {
					m.decLiveItemsLocked(int32(localPopped + localSkipped))

					segDrained := seg.consumedIdx >= seg.totalItems ||
						(seg.blockType == BlockTypeFIFODedicated && m.LiveItems <= 0)
					if segDrained {
						freed := s.retireSegLocked(seg)
						if freed {
							stats.BlocksFreed++
							retiredBlock = true
						}
					}
				}
			} else {
				byteBudgetHit = false
			}
			if !fromRAM && s.resetGen == snapGen {
				if m, ok := s.blocks[blockID]; ok && m == meta {
					s.maybeRecycleDeferredLocked(m)
				}
			}
			s.mu.Unlock()
			if retiredBlock {
				sim.BuggifyYield("coldqueue.pop.after_retire")
			}
			if byteBudgetHit {
				break
			}
			continue
		}

		// Drain active Tier-1 staging slab in RAM.
		if popStaging && st.staging != nil {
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

			popRes, decErr := popColdItemStream(
				slab.buf[SlotHeaderSize:SlotHeaderSize+payloadLen],
				consumedIdx,
				lane,
				stopAtMS,
				maxItems,
				maxBytes,
				stats.ItemsPopped,
				poppedBytes,
				isCanceled,
			)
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

			slabItems := popRes.items
			slabSkippedKeys := popRes.skippedKeys
			slabPoppedBytes := popRes.poppedBytes
			localSkipped := popRes.skipped
			newConsumedIdx := popRes.newConsumedIdx
			nextMinAtMS := popRes.nextMinAtMS
			byteBudgetHit = popRes.byteBudgetHit

			moreSegs := false
			s.mu.Lock()
			slab.popping = false
			slab.popDone = nil
			close(popDone)
			if curST := s.fifos[ptrLaneKey{vshard: vshard, ptr: ptr, lane: lane}]; curST != nil && curST.staging == slab {
				localPopped := len(slabItems)
				if localPopped > 0 {
					*dst = append(*dst, slabItems...)
					stats.ItemsPopped += localPopped
					poppedBytes += slabPoppedBytes
				}
				stats.ItemsSkipped += localSkipped
				if len(slabSkippedKeys) > 0 {
					stats.SkippedKeys = append(stats.SkippedKeys, slabSkippedKeys...)
				}
				if newConsumedIdx > slab.consumedIdx {
					slab.consumedIdx = newConsumedIdx
				}
				if slab.consumedIdx >= slab.itemCount {
					s.detachStagingSlabLocked(slab)
					curST.tier2Bytes = computeFIFOTier2BytesLocked(curST)
					s.maybePruneFIFOLocked(curST)
				} else if nextMinAtMS != EmptyWatermarkMS {
					if slab.itemCount == origItemCount || nextMinAtMS < slab.minAtMS {
						slab.minAtMS = nextMinAtMS
					}
				}
				moreSegs = len(curST.segs) > 0
			} else {
				byteBudgetHit = false
			}
			s.mu.Unlock()
			if byteBudgetHit {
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

	s.mu.Lock()
	stats.NewWatermarkMS = s.coldWatermarkLocked(vshard, ptr, lane)
	stats.ColdEmpty = stats.NewWatermarkMS == EmptyWatermarkMS
	s.mu.Unlock()
	return stats, nil
}

func computeFIFOTier2BytesLocked(st *ptrFIFOState) int64 {
	var total int64
	for _, seg := range st.segs {
		if seg.live {
			total += seg.validBytes
		}
	}
	if st.staging != nil && st.staging.consumedIdx < st.staging.itemCount {
		total += int64(st.staging.payloadLen)
	}
	return total
}

// retireSegLocked unlinks seg from its FIFO/Wheel chain, detaches any dedicatedBuf,
// updates BlockMeta live counts, and marks the physical block for deferred recycle
// (waiting for the next durable 0x13 checkpoint) when empty.
func (s *ODirectFIFOWheelStore) retireSegLocked(seg *coldSegRef) (blockFreed bool) {
	return s.retireSegInternalLocked(seg, true)
}

// retireSegImmediateLocked is used during Recover() when a segment is already
// superseded by a higher-epoch duplicate or a durable 0x13 checkpoint.
func (s *ODirectFIFOWheelStore) retireSegImmediateLocked(seg *coldSegRef) (blockFreed bool) {
	return s.retireSegInternalLocked(seg, false)
}

func (s *ODirectFIFOWheelStore) retireSegInternalLocked(seg *coldSegRef, deferUntilCkpt bool) (blockFreed bool) {
	if seg == nil || !seg.live {
		return false
	}
	seg.live = false
	s.unlinkSegLocked(seg)
	if seg.ownerKind == SlotOwnerFIFO {
		k := ptrLaneKey{vshard: seg.vshard, ptr: seg.ptr, lane: seg.lane}
		// Only advance popWatermarks[k] up to seg.seqNum when no remaining live
		// segment in the FIFO has seqNum <= seg.seqNum (guards against dedup
		// retiring a duplicate copy of a live seqNum or mid-chain range drops).
		hasLiveAtOrBelow := false
		if st := s.fifos[k]; st != nil {
			for _, other := range st.segs {
				if other.live && other.seqNum <= seg.seqNum {
					hasLiveAtOrBelow = true
					break
				}
			}
		}
		if !hasLiveAtOrBelow {
			if seg.seqNum > s.popWatermarks[k] {
				s.popWatermarks[k] = seg.seqNum
			}
			if s.popWatermarks[k] > 0 && seg.seqNum <= s.popWatermarks[k] {
				if seg.blockEpoch > s.popWatermarkBlockEpoch[k] {
					s.popWatermarkBlockEpoch[k] = seg.blockEpoch
				}
				if seg.blockType == BlockTypeFIFOSharedSlab && seg.blockEpoch > s.popWatermarkSharedEpoch[k] {
					s.popWatermarkSharedEpoch[k] = seg.blockEpoch
				}
			}
		}
	} else if seg.ownerKind == SlotOwnerWheel {
		wk := wheelBucketKey{vshard: seg.vshard, level: seg.wheelLevel, bucketTimeSec: seg.bucketTimeSec}
		if seg.seqNum > s.wheelSeqWatermarks[wk] {
			s.wheelSeqWatermarks[wk] = seg.seqNum
		}
		if seg.blockEpoch > s.wheelSeqWatermarkBlockEpoch[wk] {
			s.wheelSeqWatermarkBlockEpoch[wk] = seg.blockEpoch
		}
	}

	meta, ok := s.blocks[seg.blockID]
	if !ok {
		return false
	}
	switch seg.blockType {
	case BlockTypeFIFODedicated, BlockTypeWheelBucket:
		if seg.ownerKind == SlotOwnerFIFO {
			if st := s.fifos[ptrLaneKey{vshard: seg.vshard, ptr: seg.ptr, lane: seg.lane}]; st != nil && st.dedicated != nil && st.dedicated.seg == seg {
				s.detachDedicatedLocked(st.dedicated)
			}
		} else {
			if wb := s.wheel[wheelBucketKey{vshard: seg.vshard, level: seg.wheelLevel, bucketTimeSec: seg.bucketTimeSec}]; wb != nil && wb.dedicated != nil && wb.dedicated.seg == seg {
				s.detachDedicatedLocked(wb.dedicated)
			}
		}
		meta.Seg = nil
		meta.LiveItems = 0
		return s.freeBlockLocked(meta.BlockID, deferUntilCkpt)

	case BlockTypeFIFOSharedSlab:
		s.recordRetiredSlotLocked(seg.blockID, seg.blockEpoch, seg.slotIdx)
		if int(seg.slotIdx) < SharedSlotsPerBlock && meta.Slots[seg.slotIdx] == seg {
			meta.Slots[seg.slotIdx] = nil
			if meta.LiveSlots > 0 {
				meta.LiveSlots--
			}
			if seg.totalItems > seg.consumedIdx {
				meta.decLiveItemsLocked(int32(seg.totalItems - seg.consumedIdx))
			}
		}
		if meta.LiveSlots <= 0 {
			return s.freeBlockLocked(meta.BlockID, deferUntilCkpt)
		}
	}
	return false
}

func (s *ODirectFIFOWheelStore) unlinkSegLocked(seg *coldSegRef) {
	if seg == nil {
		return
	}
	if seg.ownerKind == SlotOwnerFIFO {
		k := ptrLaneKey{vshard: seg.vshard, ptr: seg.ptr, lane: seg.lane}
		st := s.fifos[k]
		if st == nil {
			return
		}
		for i, cand := range st.segs {
			if cand == seg {
				st.segs = append(st.segs[:i], st.segs[i+1:]...)
				if seg.blockType == BlockTypeFIFOSharedSlab && st.tier1Segs > 0 {
					st.tier1Segs--
				}
				break
			}
		}
		st.tier2Bytes = computeFIFOTier2BytesLocked(st)
		s.maybePruneFIFOLocked(st)
		return
	}

	wk := wheelBucketKey{vshard: seg.vshard, level: seg.wheelLevel, bucketTimeSec: seg.bucketTimeSec}
	wb := s.wheel[wk]
	if wb == nil {
		return
	}
	for i, cand := range wb.segs {
		if cand == seg {
			wb.segs = append(wb.segs[:i], wb.segs[i+1:]...)
			if seg.blockType == BlockTypeFIFOSharedSlab && wb.tier1Segs > 0 {
				wb.tier1Segs--
			}
			break
		}
	}
	wb.tier2Bytes = computeWheelTier2BytesLocked(wb)
	s.maybePruneWheelBucketLocked(wb)
}

func (s *ODirectFIFOWheelStore) waitFIFOStagingNotPoppingLocked(key ptrLaneKey) (*ptrFIFOState, error) {
	for {
		st := s.fifos[key]
		if st == nil || st.staging == nil || !st.staging.popping || st.staging.popDone == nil {
			return st, nil
		}
		ch := st.staging.popDone
		s.mu.Unlock()
		<-ch
		s.mu.Lock()
		if err := s.checkOpenLocked(); err != nil {
			return nil, err
		}
	}
}

// DropPointerFIFO drops all cold FIFO segments/items for (vshard, ptr) across
// both Priority and Normal lanes with MaxEnqueueLSN <= upToLSN (or all if upToLSN == 0).
func (s *ODirectFIFOWheelStore) DropPointerFIFO(vshard VShardID, ptr PointerHash, upToLSN uint64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkOpenLocked(); err != nil {
		return 0, err
	}

	dropAll := upToLSN == 0 || upToLSN == math.MaxUint64
	blocksFreed := 0
	startGen := s.resetGen

	for _, lane := range []LaneID{LanePriority, LaneNormal} {
		key := ptrLaneKey{vshard: vshard, ptr: ptr, lane: lane}
		st, err := s.waitFIFOStagingNotPoppingLocked(key)
		if err != nil {
			return blocksFreed, err
		}
		if s.resetGen != startGen {
			return blocksFreed, ErrNeedsCatchup
		}
		if st == nil {
			continue
		}
		// Drop/filter st.staging BEFORE calling retireSegLocked (which may unlock
		// s.mu across recycleBlockLocked disk I/O) so pre-existing staging items
		// cannot be flushed into a new segment behind segsCopy while unlocked.
		if st.staging != nil {
			slab := st.staging
			if dropAll || slab.maxEnqueueLSN <= upToLSN {
				s.detachStagingSlabLocked(slab)
			} else if slab.minEnqueueLSN <= upToLSN {
				// Filter out items with effective LSN <= upToLSN from RAM staging slab.
				rem, err := decodeColdItemStreamFrom(slab.buf[SlotHeaderSize:SlotHeaderSize+slab.payloadLen], int(slab.consumedIdx))
				if err != nil {
					return blocksFreed, err
				}
				slab.payloadLen = 0
				slab.itemCount = 0
				slab.consumedIdx = 0
				slab.minAtMS = EmptyWatermarkMS
				slab.maxAtMS = math.MinInt64
				slab.minGroupTS = math.MaxInt64
				slab.maxGroupTS = 0
				slab.minEnqueueLSN = math.MaxUint64
				slab.maxEnqueueLSN = 0
				for _, it := range rem {
					if effectiveItemLSN(it) <= upToLSN {
						continue
					}
					if err := appendToStagingSlab(slab, it); err != nil {
						return blocksFreed, err
					}
				}
				if slab.itemCount == 0 {
					s.detachStagingSlabLocked(slab)
				}
			}
			st.tier2Bytes = computeFIFOTier2BytesLocked(st)
		}
		segsCopy := append([]*coldSegRef(nil), st.segs...)
		for _, seg := range segsCopy {
			if err := s.checkOpenLocked(); err != nil {
				return blocksFreed, err
			}
			if s.resetGen != startGen {
				return blocksFreed, ErrNeedsCatchup
			}
			if !seg.live {
				continue
			}
			if dropAll || seg.maxEnqueueLSN <= upToLSN {
				if s.retireSegLocked(seg) {
					blocksFreed++
				}
			}
		}
		if err := s.checkOpenLocked(); err != nil {
			return blocksFreed, err
		}
		if s.resetGen != startGen {
			return blocksFreed, ErrNeedsCatchup
		}
		if curSt := s.fifos[key]; curSt != nil {
			curSt.tier2Bytes = computeFIFOTier2BytesLocked(curSt)
			s.maybePruneFIFOLocked(curSt)
		}
	}

	prioEmpty := s.fifos[ptrLaneKey{vshard: vshard, ptr: ptr, lane: LanePriority}] == nil
	normEmpty := s.fifos[ptrLaneKey{vshard: vshard, ptr: ptr, lane: LaneNormal}] == nil
	if prioEmpty && normEmpty {
		delete(s.parkedPtrs, ptrKey{vshard: vshard, ptr: ptr})
	}
	return blocksFreed, nil
}

// DropBlocksInGroupTSRange drops in O(1) (zero disk reads) every cold FIFO
// segment/block of (vshard, ptr) whose [MinGroupTS, MaxGroupTS] ⊆ [startMS, endMS]
// and whose items all have an effective LSN at or below upToLSN.  a segment
// with a newer item stays, and the reader skips its dead items one by one.
func (s *ODirectFIFOWheelStore) DropBlocksInGroupTSRange(vshard VShardID, ptr PointerHash, startMS, endMS int64, upToLSN uint64) (int, int64, error) {
	if endMS < startMS {
		return 0, 0, fmt.Errorf("%w: endMS < startMS", ErrInvalidArg)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkOpenLocked(); err != nil {
		return 0, 0, err
	}

	blocksFreed := 0
	var itemsDropped int64
	startGen := s.resetGen

	for _, lane := range []LaneID{LanePriority, LaneNormal} {
		key := ptrLaneKey{vshard: vshard, ptr: ptr, lane: lane}
		st, err := s.waitFIFOStagingNotPoppingLocked(key)
		if err != nil {
			return blocksFreed, itemsDropped, err
		}
		if s.resetGen != startGen {
			return blocksFreed, itemsDropped, ErrNeedsCatchup
		}
		if st == nil {
			continue
		}
		// Drop st.staging BEFORE calling retireSegLocked (which may unlock s.mu
		// across recycleBlockLocked disk I/O) so pre-existing staging items
		// cannot be flushed into a new segment behind segsCopy while unlocked.
		if st.staging != nil {
			slab := st.staging
			if slab.itemCount > slab.consumedIdx && slab.minGroupTS >= startMS && slab.maxGroupTS <= endMS && slab.maxEnqueueLSN <= upToLSN {
				itemsDropped += int64(slab.itemCount - slab.consumedIdx)
				s.detachStagingSlabLocked(slab)
				st.tier2Bytes = computeFIFOTier2BytesLocked(st)
			}
		}
		segsCopy := append([]*coldSegRef(nil), st.segs...)
		for _, seg := range segsCopy {
			if err := s.checkOpenLocked(); err != nil {
				return blocksFreed, itemsDropped, err
			}
			if s.resetGen != startGen {
				return blocksFreed, itemsDropped, ErrNeedsCatchup
			}
			if !seg.live {
				continue
			}
			if seg.minGroupTS >= startMS && seg.maxGroupTS <= endMS && seg.maxEnqueueLSN <= upToLSN {
				if seg.totalItems > seg.consumedIdx {
					itemsDropped += int64(seg.totalItems - seg.consumedIdx)
				}
				if s.retireSegLocked(seg) {
					blocksFreed++
				}
			}
		}
		if err := s.checkOpenLocked(); err != nil {
			return blocksFreed, itemsDropped, err
		}
		if s.resetGen != startGen {
			return blocksFreed, itemsDropped, ErrNeedsCatchup
		}
		if curSt := s.fifos[key]; curSt != nil {
			curSt.tier2Bytes = computeFIFOTier2BytesLocked(curSt)
			s.maybePruneFIFOLocked(curSt)
		}
	}
	return blocksFreed, itemsDropped, nil
}

// SetPointerParked updates the parked-segregation flag for (vshard, ptr).
func (s *ODirectFIFOWheelStore) SetPointerParked(vshard VShardID, ptr PointerHash, parked bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setParkedPtrLocked(vshard, ptr, parked)
	for _, lane := range []LaneID{LanePriority, LaneNormal} {
		if st, ok := s.fifos[ptrLaneKey{vshard: vshard, ptr: ptr, lane: lane}]; ok {
			st.parked = parked
			if st.staging != nil {
				st.staging.parked = parked
			}
		}
	}
}

// FIFOPointerSummaries aggregates unconsumed item counts and AtMS watermarks
// across LanePriority and LaneNormal for every pointer with live cold FIFO
// backlog in vshard, sorted deterministically by PointerHash.
func (s *ODirectFIFOWheelStore) FIFOPointerSummaries(vshard VShardID) []FIFOPointerSummary {
	s.mu.Lock()
	defer s.mu.Unlock()

	byPtr := make(map[PointerHash]*FIFOPointerSummary)
	for k, st := range s.fifos {
		if k.vshard != vshard || st == nil {
			continue
		}
		var laneCount int64
		laneMinAt := EmptyWatermarkMS
		laneMaxAt := int64(math.MinInt64)

		for _, seg := range st.segs {
			if !seg.live || seg.consumedIdx >= seg.totalItems {
				continue
			}
			laneCount += int64(seg.totalItems - seg.consumedIdx)
			if seg.minAtMS < laneMinAt {
				laneMinAt = seg.minAtMS
			}
			if seg.maxAtMS > laneMaxAt {
				laneMaxAt = seg.maxAtMS
			}
		}
		if st.staging != nil && !st.staging.detached && st.staging.consumedIdx < st.staging.itemCount {
			laneCount += int64(st.staging.itemCount - st.staging.consumedIdx)
			if st.staging.minAtMS < laneMinAt {
				laneMinAt = st.staging.minAtMS
			}
			if st.staging.maxAtMS > laneMaxAt {
				laneMaxAt = st.staging.maxAtMS
			}
		}
		if laneCount == 0 {
			continue
		}

		sum, ok := byPtr[k.ptr]
		if !ok {
			sum = &FIFOPointerSummary{
				PointerHash:       k.ptr,
				MinAtMS:           EmptyWatermarkMS,
				LaneNormalMaxAtMS: math.MinInt64,
			}
			byPtr[k.ptr] = sum
		}
		sum.UnconsumedCount += laneCount
		if laneMinAt < sum.MinAtMS {
			sum.MinAtMS = laneMinAt
		}
		if k.lane == LaneNormal && laneMaxAt > sum.LaneNormalMaxAtMS {
			sum.LaneNormalMaxAtMS = laneMaxAt
		}
	}

	if len(byPtr) == 0 {
		return nil
	}
	out := make([]FIFOPointerSummary, 0, len(byPtr))
	for _, sum := range byPtr {
		out = append(out, *sum)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].PointerHash.Compare(out[j].PointerHash) < 0
	})
	return out
}

// ColdWatermarkMS returns the minimum AtMS across all remaining cold items in
// (vshard, ptr, lane), or EmptyWatermarkMS when empty.
func (s *ODirectFIFOWheelStore) ColdWatermarkMS(vshard VShardID, ptr PointerHash, lane LaneID) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.coldWatermarkLocked(vshard, ptr, lane)
}

func (s *ODirectFIFOWheelStore) coldWatermarkLocked(vshard VShardID, ptr PointerHash, lane LaneID) int64 {
	st := s.fifos[ptrLaneKey{vshard: vshard, ptr: ptr, lane: lane}]
	if st == nil {
		return EmptyWatermarkMS
	}
	minAt := EmptyWatermarkMS
	for _, seg := range st.segs {
		if seg.live && seg.consumedIdx < seg.totalItems && seg.minAtMS < minAt {
			minAt = seg.minAtMS
		}
	}
	if st.staging != nil && st.staging.consumedIdx < st.staging.itemCount && st.staging.minAtMS < minAt {
		minAt = st.staging.minAtMS
	}
	return minAt
}

// MinUnflushedLSN returns the lowest EnqueueLSN among all unflushed RAM items
// belonging to vshard (0 when all data for vshard is durably flushed).
func (s *ODirectFIFOWheelStore) MinUnflushedLSN(vshard VShardID) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.minUnflushedLSNLocked(vshard)
}

func (s *ODirectFIFOWheelStore) minUnflushedLSNLocked(vshard VShardID) uint64 {
	var minLSN uint64
	consider := func(lsn uint64) {
		if lsn == 0 {
			return
		}
		if minLSN == 0 || lsn < minLSN {
			minLSN = lsn
		}
	}
	for slab := s.stagingHead; slab != nil; slab = slab.lruNext {
		if slab.vshard == vshard && slab.consumedIdx < slab.itemCount {
			consider(slab.minEnqueueLSN)
		}
	}
	for _, st := range s.fifos {
		if st.vshard == vshard && st.dedicated != nil {
			consider(st.dedicated.unflushedMinLSN)
		}
	}
	for _, wb := range s.wheel {
		if wb.vshard == vshard && wb.dedicated != nil {
			consider(wb.dedicated.unflushedMinLSN)
		}
	}
	for _, activeMap := range []map[sharedActiveKey]*sharedBlockWriter{s.activeSharedFIFO, s.activeSharedWheel} {
		for ak, w := range activeMap {
			if ak.vshard == vshard && w.syncedSlot < w.nextSlot {
				for slot := w.syncedSlot; slot < w.nextSlot; slot++ {
					if meta, ok := s.blocks[w.blockID]; ok && meta.Slots[slot] != nil {
						consider(meta.Slots[slot].minEnqueueLSN)
					}
				}
			}
		}
	}
	return minLSN
}

// MaxPersistedLSN returns the highest EnqueueLSN / checkpoint LSN durably synced to disk.
func (s *ODirectFIFOWheelStore) MaxPersistedLSN() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxPersistedLSN
}

// FlushUpTo durably flushes every staging slab, active 0x11 shared block, and
// incremental 4 KiB page of active 0x10/0x12 dedicated blocks in vshard with
// MinEnqueueLSN <= targetLSN (without rewriting Page 0).
func (s *ODirectFIFOWheelStore) FlushUpTo(ctx context.Context, vshard VShardID, targetLSN uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkOpenLocked(); err != nil {
		return err
	}
	return s.flushVShardUpToLocked(ctx, vshard, targetLSN)
}

func (s *ODirectFIFOWheelStore) flushVShardUpToLocked(ctx context.Context, vshard VShardID, targetLSN uint64) error {
	// 1. Wait for any in-flight staging-slab pop in vshard before collecting slabs to flush
	// so flushed slabs never double-deliver items currently being popped outside s.mu.
	for {
		var waitCh chan struct{}
		for slab := s.stagingHead; slab != nil; slab = slab.lruNext {
			if slab.vshard != vshard || !slab.popping || slab.popDone == nil {
				continue
			}
			if slab.consumedIdx >= slab.itemCount || slab.minEnqueueLSN <= targetLSN {
				waitCh = slab.popDone
				break
			}
		}
		if waitCh == nil {
			break
		}
		s.mu.Unlock()
		select {
		case <-waitCh:
		case <-ctx.Done():
			s.mu.Lock()
			return ctx.Err()
		}
		s.mu.Lock()
		if err := s.checkOpenLocked(); err != nil {
			return err
		}
	}

	var slabs []*stagingSlab
	for slab := s.stagingHead; slab != nil; slab = slab.lruNext {
		if slab.vshard != vshard {
			continue
		}
		if slab.consumedIdx >= slab.itemCount || slab.minEnqueueLSN <= targetLSN {
			slabs = append(slabs, slab)
		}
	}
	for _, slab := range slabs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := s.flushStagingSlabLocked(slab, false); err != nil {
			return err
		}
	}

	// 2. Fdatasync any active 0x11 shared blocks (FIFO + Wheel pools) for vshard
	// that have unsynced slots (or complete sealing if a prior Page-1023 seal on slot 61 failed).
	for _, activeMap := range []map[sharedActiveKey]*sharedBlockWriter{s.activeSharedFIFO, s.activeSharedWheel} {
		for _, parked := range []bool{false, true} {
			ak := sharedActiveKey{vshard: vshard, parked: parked}
			w, ok := activeMap[ak]
			if !ok {
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := s.syncSharedWriterLocked(w); err != nil {
				return err
			}
		}
	}

	// 3. Incrementally flush 4 KiB pages on active 0x10 FIFO dedicated buffers.
	// Collect targets into a slice before calling flushDedicatedLocked because
	// disk I/O runs outside s.mu.
	// LanePriority dedicated buffers seal on flush so on-disk blocks remain strictly
	// sorted by (AtMS, ItemIDHash).
	type flushDedicatedTarget struct {
		db   *dedicatedBuf
		seal bool
	}
	var dedicatedTargets []flushDedicatedTarget
	for _, st := range s.fifos {
		if st.vshard != vshard || st.dedicated == nil {
			continue
		}
		if st.dedicated.unflushedMinLSN != 0 && st.dedicated.unflushedMinLSN <= targetLSN {
			dedicatedTargets = append(dedicatedTargets, flushDedicatedTarget{
				db:   st.dedicated,
				seal: st.lane == LanePriority,
			})
		}
	}
	// 4. Incrementally flush 4 KiB pages on active 0x12 Wheel dedicated buffers.
	for _, wb := range s.wheel {
		if wb.vshard != vshard || wb.dedicated == nil {
			continue
		}
		if wb.dedicated.unflushedMinLSN != 0 && wb.dedicated.unflushedMinLSN <= targetLSN {
			dedicatedTargets = append(dedicatedTargets, flushDedicatedTarget{
				db:   wb.dedicated,
				seal: false,
			})
		}
	}
	for _, t := range dedicatedTargets {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.flushDedicatedLocked(t.db, t.seal); err != nil {
			return err
		}
	}

	return nil
}
