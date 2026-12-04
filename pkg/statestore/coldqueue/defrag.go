package coldqueue

import (
	"context"
	"math"
	"sort"

	"github.com/inngest/inngest/pkg/statestore/sim"
)

const defragSharedMinAgeMS int64 = 60 * 1000 // 60s

// DefragStep compacts <25%-live 0x11 shared blocks (age >= 60s) and <10%-live
// sparse canceled 0x10 dedicated blocks, skipping pinned blocks, preserving
// exact SeqNum ordering, and freeing reclaimed source blocks in O(1).
func (s *ODirectFIFOWheelStore) DefragStep(
	ctx context.Context,
	nowMS int64,
	isCanceled TombstoneCheck,
) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	// Collect candidate block IDs under s.mu (deterministic order).
	s.mu.Lock()
	if err := s.checkOpenLocked(); err != nil {
		s.mu.Unlock()
		return 0, err
	}
	var sharedCands []uint32
	var dedCands []uint32
	for id, meta := range s.blocks {
		if meta.State != BlockStateSealed || meta.PinnedCount > 0 || meta.ReadPins > 0 {
			continue
		}
		switch meta.BlockType {
		case BlockTypeFIFOSharedSlab:
			if meta.LiveSlots > 0 &&
				meta.LiveSlots*4 < SharedSlotsPerBlock &&
				nowMS-meta.CreatedAtMS >= defragSharedMinAgeMS {
				sharedCands = append(sharedCands, id)
			}
		case BlockTypeFIFODedicated:
			if meta.TotalItems > 0 && meta.LiveItems*10 < meta.TotalItems {
				dedCands = append(dedCands, id)
			}
		}
	}
	s.mu.Unlock()

	sort.Slice(sharedCands, func(i, j int) bool { return sharedCands[i] < sharedCands[j] })
	sort.Slice(dedCands, func(i, j int) bool { return dedCands[i] < dedCands[j] })

	reclaimed := 0

	for _, bid := range sharedCands {
		if err := ctx.Err(); err != nil {
			return reclaimed, err
		}
		ok, err := s.defragSharedBlock(ctx, bid, isCanceled)
		if err != nil {
			return reclaimed, err
		}
		if ok {
			reclaimed++
		}
	}

	for _, bid := range dedCands {
		if err := ctx.Err(); err != nil {
			return reclaimed, err
		}
		ok, err := s.defragDedicatedBlock(ctx, bid, isCanceled)
		if err != nil {
			return reclaimed, err
		}
		if ok {
			reclaimed++
		}
	}

	return reclaimed, nil
}

func (s *ODirectFIFOWheelStore) defragSharedBlock(ctx context.Context, blockID uint32, isCanceled TombstoneCheck) (bool, error) {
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
	s.mu.Unlock()

	// Step 2: Outside s.mu, read each live slot from disk and filter via isCanceled.
	type slotResult struct {
		snap      slotSnap
		surviving []ColdItem
	}
	var results []slotResult
	var totalBytesRead int64

	for _, sn := range snaps {
		if err := ctx.Err(); err != nil {
			s.unpinRead(blockID)
			return false, err
		}
		items, nRead, err := s.readDiskSegmentItems(blockID, blockEpoch, BlockTypeFIFOSharedSlab, sn.slotIdx, 0)
		totalBytesRead += nRead
		if err != nil {
			s.unpinRead(blockID)
			return false, err
		}
		var live []ColdItem
		for idx := int(sn.consumedIdx); idx < len(items); idx++ {
			it := items[idx]
			if isCanceled != nil && isCanceled(it.GroupID, it.ItemIDHash, it.EnqueueLSN) {
				continue
			}
			live = append(live, it)
		}
		results = append(results, slotResult{snap: sn, surviving: live})
	}

	// Step 3: Under s.mu, write surviving slots to a fresh 0x11 block, swap chain pointers,
	// yield before retiring source, and retire the old 0x11 block in O(1).
	s.mu.Lock()
	s.bytesRead += totalBytesRead

	meta, ok = s.blocks[blockID]
	if !ok || meta.State != BlockStateSealed || meta.PinnedCount > 0 {
		if ok {
			meta.ReadPins--
			s.maybeRecycleDeferredLocked(meta)
		}
		s.mu.Unlock()
		return false, nil
	}

	// Check no concurrent pop/drop invalidated our snapshot mid-defrag.
	for _, res := range results {
		if res.snap.seg.live && res.snap.seg.consumedIdx != res.snap.consumedIdx {
			// Concurrent consumer progressed this slot; skip this block for now.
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
		var remItems int32
		if orig.totalItems > orig.consumedIdx {
			remItems = int32(orig.totalItems - orig.consumedIdx)
		}
		if len(res.surviving) == 0 {
			// All remaining items were canceled; simply retire this slot.
			orig.live = false
			s.unlinkSegLocked(orig)
			meta.Slots[res.snap.slotIdx] = nil
			if meta.LiveSlots > 0 {
				meta.LiveSlots--
			}
			meta.LiveItems -= remItems
			s.clampBlockLiveItemsLocked(meta)
			s.recordRetiredSlotLocked(orig.blockID, orig.blockEpoch, res.snap.slotIdx)
			continue
		}
		newSeg, err := s.writeCompactedSharedSlotLocked(orig, res.surviving)
		if newSeg != nil {
			s.replaceSegLocked(orig, newSeg)
			orig.live = false
			meta.Slots[res.snap.slotIdx] = nil
			if meta.LiveSlots > 0 {
				meta.LiveSlots--
			}
			meta.LiveItems -= remItems
			s.clampBlockLiveItemsLocked(meta)
			s.recordRetiredSlotLocked(orig.blockID, orig.blockEpoch, res.snap.slotIdx)
		}
		if err != nil {
			meta.ReadPins--
			s.maybeRecycleDeferredLocked(meta)
			s.mu.Unlock()
			return false, err
		}
	}

	// Reclaim old 0x11 block if all slots were moved/retired.
	if meta.LiveSlots > 0 {
		meta.ReadPins--
		s.maybeRecycleDeferredLocked(meta)
		s.mu.Unlock()
		return false, nil
	}

	// Keep ReadPins held across BuggifyYield so no concurrent recycle can happen
	// before the yield; call BuggifyYield strictly outside s.mu.
	s.mu.Unlock()
	sim.BuggifyYield("coldqueue.defrag.before_recycle")
	s.mu.Lock()
	meta, ok = s.blocks[blockID]
	if ok {
		meta.ReadPins--
	}
	if s.closed || !ok || meta.State != BlockStateSealed {
		s.maybeRecycleDeferredLocked(meta)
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

func (s *ODirectFIFOWheelStore) defragDedicatedBlock(ctx context.Context, blockID uint32, isCanceled TombstoneCheck) (bool, error) {
	// Step 1: Pin source 0x10 block and snapshot state.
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
	orig := meta.Seg
	blockEpoch := meta.BlockEpoch
	usedPages := orig.usedPages
	snapConsumed := orig.consumedIdx
	meta.ReadPins++
	s.mu.Unlock()

	if err := ctx.Err(); err != nil {
		s.unpinRead(blockID)
		return false, err
	}

	// Step 2: Read items and evaluate isCanceled outside s.mu.
	items, nRead, err := s.readDiskSegmentItems(blockID, blockEpoch, BlockTypeFIFODedicated, 0, usedPages)
	if err != nil {
		s.unpinRead(blockID)
		return false, err
	}
	var surviving []ColdItem
	var survivingBytes int
	for idx := int(snapConsumed); idx < len(items); idx++ {
		it := items[idx]
		if isCanceled != nil && isCanceled(it.GroupID, it.ItemIDHash, it.EnqueueLSN) {
			continue
		}
		sz, err := encodedColdItemSize(it)
		if err != nil {
			s.unpinRead(blockID)
			return false, err
		}
		surviving = append(surviving, it)
		survivingBytes += sz
	}

	// Step 3: Under s.mu, verify no concurrent mutation, write compacted replacement,
	// swap chain reference, yield before retiring source, and retire the old 0x10 block in O(1).
	s.mu.Lock()
	s.bytesRead += nRead

	meta, ok = s.blocks[blockID]
	if !ok || meta.State != BlockStateSealed || meta.PinnedCount > 0 || !orig.live || orig.consumedIdx != snapConsumed {
		if ok {
			meta.ReadPins--
			s.maybeRecycleDeferredLocked(meta)
		}
		s.mu.Unlock()
		return false, nil
	}

	if len(surviving) == 0 {
		meta.ReadPins--
		freed := s.retireSegLocked(orig)
		if freed {
			s.defragCycles++
		}
		s.mu.Unlock()
		return freed, nil
	}

	var newSeg *coldSegRef
	if survivingBytes <= SharedSlotPayloadCap {
		newSeg, err = s.writeCompactedSharedSlotLocked(orig, surviving)
	} else {
		newSeg, err = s.writeCompactedDedicatedBlockLocked(orig, surviving)
	}
	if err != nil {
		if newSeg != nil {
			// Slot data is already durable and recorded in destination meta.Slots;
			// complete pointer swap so destination slot is never orphaned.
			s.replaceSegLocked(orig, newSeg)
			orig.live = false
			meta.Seg = nil
			meta.ReadPins--
			s.freeBlockLocked(blockID, true)
			s.mu.Unlock()
			return false, err
		}
		meta.ReadPins--
		s.maybeRecycleDeferredLocked(meta)
		s.mu.Unlock()
		return false, err
	}

	s.replaceSegLocked(orig, newSeg)
	orig.live = false
	meta.Seg = nil

	// Keep ReadPins held across BuggifyYield so no concurrent recycle can happen
	// before the yield; call BuggifyYield strictly outside s.mu.
	s.mu.Unlock()
	sim.BuggifyYield("coldqueue.defrag.before_recycle")
	s.mu.Lock()
	meta, ok = s.blocks[blockID]
	if ok {
		meta.ReadPins--
	}
	if s.closed || !ok || meta.State != BlockStateSealed {
		s.maybeRecycleDeferredLocked(meta)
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

func (s *ODirectFIFOWheelStore) unpinRead(blockID uint32) {
	s.mu.Lock()
	if m, ok := s.blocks[blockID]; ok {
		m.ReadPins--
		s.maybeRecycleDeferredLocked(m)
	}
	s.mu.Unlock()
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

	h, err := s.acquireHandle(w.blockID)
	if err != nil {
		return nil, err
	}
	slotOff := int64(PageSize) + int64(slotIdx)*SharedSlotSize
	if err := s.pwriteFull(h.file, buf, slotOff); err != nil {
		s.releaseHandle(h)
		return nil, err
	}
	if w.needsRewrite && w.syncedSlot < slotIdx {
		tmpBuf := make([]byte, SharedSlotSize)
		for slot := w.syncedSlot; slot < slotIdx; slot++ {
			off := int64(PageSize) + int64(slot)*SharedSlotSize
			if _, rerr := s.preadFull(h.file, tmpBuf, off); rerr != nil {
				s.releaseHandle(h)
				return nil, rerr
			}
			if werr := s.pwriteFull(h.file, tmpBuf, off); werr != nil {
				s.releaseHandle(h)
				return nil, werr
			}
		}
	}
	// Fdatasync destination BEFORE caller recycles the source block (crash-atomic!).
	if err := s.io.Fdatasync(h.file); err != nil {
		w.needsRewrite = true
		s.releaseHandle(h)
		return nil, err
	}
	w.needsRewrite = false
	s.bytesWritten += SharedSlotSize

	lsnSpan := uint32(slotDirLSNSpanMax)
	if maxLSN >= minLSN && maxLSN-minLSN < slotDirLSNSpanMax {
		lsnSpan = uint32(maxLSN - minLSN)
	}
	w.entries[slotIdx] = SlotDirEntry{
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
	w.nextSlot++
	for slot := w.syncedSlot; slot < w.nextSlot; slot++ {
		if w.entries[slot].MaxEnqueueLSN > s.maxPersistedLSN {
			s.maxPersistedLSN = w.entries[slot].MaxEnqueueLSN
		}
	}
	w.syncedSlot = w.nextSlot

	// Record slot in meta.Slots BEFORE sealing Page 1023 so a Page-1023 write/fsync
	// error on slot 61 never orphans slot 61.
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
	if m, ok := s.blocks[w.blockID]; ok {
		m.Slots[slotIdx] = newSeg
		m.TotalSlots++
		m.LiveSlots++
		m.TotalItems += int32(len(items))
		m.LiveItems += int32(len(items))
		m.ValidBytes += int64(payloadLen)
		if minAtMS < m.MinAtMS {
			m.MinAtMS = minAtMS
		}
		if maxAtMS > m.MaxAtMS {
			m.MaxAtMS = maxAtMS
		}
		if minGroupTS < m.MinGroupTS {
			m.MinGroupTS = minGroupTS
		}
		if maxGroupTS > m.MaxGroupTS {
			m.MaxGroupTS = maxGroupTS
		}
		if minLSN < m.MinEnqueueLSN {
			m.MinEnqueueLSN = minLSN
		}
		if maxLSN > m.MaxEnqueueLSN {
			m.MaxEnqueueLSN = maxLSN
		}
	}

	if w.nextSlot >= SharedSlotsPerBlock {
		var dirFlags uint16
		if parked {
			dirFlags = uint16(BlockFlagParked)
		}
		dirPage := encodeSlotDirPage(w.blockEpoch, dirFlags, w.entries[:w.nextSlot])
		if err := s.pwriteFull(h.file, dirPage[:], int64(SealFooterPageIdx)*PageSize); err != nil {
			s.releaseHandle(h)
			return newSeg, err
		}
		if err := s.io.Fdatasync(h.file); err != nil {
			w.needsRewrite = true
			s.releaseHandle(h)
			return newSeg, err
		}
		s.bytesWritten += PageSize
		if m, ok := s.blocks[w.blockID]; ok {
			m.State = BlockStateSealed
		}
		ak := sharedActiveKey{vshard: orig.vshard, parked: parked}
		if s.activeShared[ak] == w {
			delete(s.activeShared, ak)
		}
	}
	s.releaseHandle(h)
	return newSeg, nil
}

func (s *ODirectFIFOWheelStore) writeCompactedDedicatedBlockLocked(orig *coldSegRef, items []ColdItem) (*coldSegRef, error) {
	if orig.ownerKind == SlotOwnerFIFO && orig.lane == LanePriority && len(items) > 1 {
		sort.Slice(items, func(i, j int) bool { return comparePriorityItems(items[i], items[j]) })
	}
	hdr := BlockHeader{
		BlockType:   BlockTypeFIFODedicated,
		LaneID:      orig.lane,
		VShardID:    orig.vshard,
		PointerHash: orig.ptr,
		SeqNum:      orig.seqNum,
		PrevBlockID: NoPrevBlockID,
	}
	meta, err := s.allocateBlockLocked(hdr)
	if err != nil {
		return nil, err
	}
	seg := &coldSegRef{
		blockID:       meta.BlockID,
		blockEpoch:    meta.BlockEpoch,
		blockType:     BlockTypeFIFODedicated,
		seqNum:        orig.seqNum,
		vshard:        orig.vshard,
		ownerKind:     SlotOwnerFIFO,
		ptr:           orig.ptr,
		lane:          orig.lane,
		minAtMS:       EmptyWatermarkMS,
		maxAtMS:       math.MinInt64,
		minGroupTS:    math.MaxInt64,
		maxGroupTS:    0,
		minEnqueueLSN: math.MaxUint64,
		live:          true,
	}
	meta.Seg = seg
	db := newDedicatedBuf(SlotOwnerFIFO, orig.vshard, orig.ptr, orig.lane, 0, 0, meta, seg)
	s.allocatedDedicatedBufs++

	for _, it := range items {
		_, ok, err := s.appendToDedicatedLocked(db, it)
		if err != nil || !ok {
			s.detachDedicatedLocked(db)
			s.freeBlockLocked(meta.BlockID, false)
			if err != nil {
				return nil, err
			}
			return nil, ErrItemTooLarge
		}
	}
	if err := s.flushDedicatedLocked(db, true); err != nil {
		s.detachDedicatedLocked(db)
		s.freeBlockLocked(meta.BlockID, false)
		return nil, err
	}
	return seg, nil
}

func (s *ODirectFIFOWheelStore) replaceSegLocked(orig, replacement *coldSegRef) {
	if orig.ownerKind == SlotOwnerFIFO {
		k := ptrLaneKey{vshard: orig.vshard, ptr: orig.ptr, lane: orig.lane}
		if st := s.fifos[k]; st != nil {
			for i, cand := range st.segs {
				if cand == orig {
					st.segs[i] = replacement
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
				break
			}
		}
		wb.tier2Bytes = computeWheelTier2BytesLocked(wb)
	}
}
