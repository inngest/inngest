package coldqueue

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"sort"
	"sync/atomic"
)

var (
	_ ColdInspectionStore = (*ODirectFIFOWheelStore)(nil)
	_ ColdBatchReadStore  = (*ODirectFIFOWheelStore)(nil)
)

type inspectionCounters struct {
	items                 atomic.Int64
	singleReads           atomic.Int64
	missingHints          atomic.Int64
	bypassedHints         atomic.Int64
	staleHints            atomic.Int64
	liveHintMisses        atomic.Int64
	wheelFallbackItems    atomic.Int64
	wheelFallbackSegments atomic.Int64
	restarts              atomic.Int64
	bytesRead             atomic.Int64
}

// InspectionStats returns cumulative read counts without scanning the block table.
func (s *ODirectFIFOWheelStore) InspectionStats() InspectionStats {
	c := &s.inspection
	return InspectionStats{
		Items:                 c.items.Load(),
		SingleReads:           c.singleReads.Load(),
		MissingHints:          c.missingHints.Load(),
		BypassedHints:         c.bypassedHints.Load(),
		StaleHints:            c.staleHints.Load(),
		LiveHintMisses:        c.liveHintMisses.Load(),
		WheelFallbackItems:    c.wheelFallbackItems.Load(),
		WheelFallbackSegments: c.wheelFallbackSegments.Load(),
		Restarts:              c.restarts.Load(),
		BytesRead:             c.bytesRead.Load(),
	}
}

func matchColdItem(it ColdItem, itemIDHash ItemKey, enqueueLSN uint64) bool {
	if it.ItemIDHash != itemIDHash {
		return false
	}
	if enqueueLSN != 0 && it.EnqueueLSN != enqueueLSN {
		return false
	}
	return true
}

// itemLookup identifies the copy of one item that ReadItemAt returns.
type itemLookup struct {
	itemIDHash ItemKey
	enqueueLSN uint64
	// mutLSN is the effective LSN of the current copy of the item.  when it is
	// 0, every copy matches and the copy with the highest effective LSN wins,
	// so the search reads every candidate segment.
	mutLSN uint64
	// atMS is the due time of the item.  when it is 0, the wheel search reads
	// every bucket of the vshard instead of the one bucket per level for atMS.
	atMS int64
}

func (q itemLookup) match(it ColdItem) bool {
	if !matchColdItem(it, q.itemIDHash, q.enqueueLSN) {
		return false
	}
	return q.mutLSN == 0 || effectiveItemLSN(it) >= q.mutLSN
}

// prunes reports whether a segment or slab whose highest effective LSN is
// maxLSN cannot contain a matching copy.  a copy is written after its last
// mutation, so its segment has a max enqueue LSN of at least that mutation
// LSN.  maxLSN 0 means unknown.
func (q itemLookup) prunes(maxLSN uint64) bool {
	minLSN := max(q.enqueueLSN, q.mutLSN)
	return minLSN != 0 && maxLSN != 0 && minLSN > maxLSN
}

// pick returns the matching item in items with the highest effective LSN, or
// best when no item in items has a higher one.
func (q itemLookup) pick(items []ColdItem, best ColdItem, found bool) (ColdItem, bool) {
	var bestEffLSN uint64
	if found {
		bestEffLSN = effectiveItemLSN(best)
	}
	for i := len(items) - 1; i >= 0; i-- {
		it := items[i]
		if !q.match(it) {
			continue
		}
		if eff := effectiveItemLSN(it); !found || eff > bestEffLSN {
			best = it
			bestEffLSN = eff
			found = true
		}
	}
	return best, found
}

// done reports whether a found copy ends the search.  with a known mutLSN the
// first match is the current copy, and the search reads no more segments.
func (q itemLookup) done(found bool) bool {
	return found && q.mutLSN != 0
}

func sortPriorityIfNeeded(items []ColdItem) {
	if len(items) <= 1 {
		return
	}
	for i := 1; i < len(items); i++ {
		if comparePriorityItems(items[i], items[i-1]) {
			sort.Slice(items, func(a, b int) bool { return comparePriorityItems(items[a], items[b]) })
			return
		}
	}
}

// decodeStagingSnap decodes the records of a copied staging slab from record
// consumedIdx on.  consumed records are skipped without a CRC check.
func decodeStagingSnap(stream []byte, consumedIdx uint32) ([]ColdItem, error) {
	return decodeStagingSnapFiltered(stream, consumedIdx, itemKeyFilter{})
}

func decodeStagingSnapFiltered(stream []byte, consumedIdx uint32, filter itemKeyFilter) ([]ColdItem, error) {
	items, _, _, _, _, err := decodeDedicatedRAMChunk(ramDedicatedChunk{
		stream:      stream,
		consumedIdx: consumedIdx,
		filter:      filter,
	})
	return items, err
}

// findDedicatedBufLocked returns the live open dedicatedBuf backing meta if one
// is currently attached in RAM (for either FIFO 0x10 or Wheel 0x12).
func (s *ODirectFIFOWheelStore) findDedicatedBufLocked(meta *BlockMeta) *dedicatedBuf {
	if meta == nil {
		return nil
	}
	switch meta.BlockType {
	case BlockTypeFIFODedicated:
		if st := s.fifos[ptrLaneKey{vshard: meta.VShard, ptr: meta.PointerHash, lane: meta.Lane}]; st != nil &&
			st.dedicated != nil && st.dedicated.blockID == meta.BlockID && !st.dedicated.detached && st.dedicated.buf != nil {
			return st.dedicated
		}
	case BlockTypeWheelBucket:
		level, bsec := meta.WheelLevel, meta.BucketTimeSec
		if meta.Seg != nil {
			level, bsec = meta.Seg.wheelLevel, meta.Seg.bucketTimeSec
		}
		if wb := s.wheel[wheelBucketKey{vshard: meta.VShard, level: level, bucketTimeSec: bsec}]; wb != nil &&
			wb.dedicated != nil && wb.dedicated.blockID == meta.BlockID && !wb.dedicated.detached && wb.dedicated.buf != nil {
			return wb.dedicated
		}
	}
	return nil
}

// snapshotStagingRAMStreamLocked copies the live encoded bytes of a Tier-1 RAM
// staging slab under s.mu so decoding and callbacks run strictly outside s.mu.
func snapshotStagingRAMStreamLocked(slab *stagingSlab) ([]byte, uint32) {
	if slab == nil || slab.detached || slab.consumedIdx >= slab.itemCount || slab.payloadLen <= 0 {
		return nil, 0
	}
	cp := make([]byte, slab.payloadLen)
	copy(cp, slab.buf[SlotHeaderSize:SlotHeaderSize+slab.payloadLen])
	return cp, slab.consumedIdx
}

// segRefLocator identifies both the snapshotted physical location of a segment
// and its logical owner + SeqNum so readers can relocate the segment if a
// concurrent DefragStep compacts it into a new block/slot between Step 1 and Step 2.
type segRefLocator struct {
	ownerKind     uint8 // SlotOwnerFIFO or SlotOwnerWheel
	vshard        VShardID
	ptr           PointerHash
	lane          LaneID
	wheelLevel    uint8
	bucketTimeSec int64
	seqNum        uint64
	blockID       uint32
	blockEpoch    uint64
	blockType     BlockType
	slotIdx       uint16
}

func makeSegRefLocator(seg *coldSegRef) segRefLocator {
	return segRefLocator{
		ownerKind:     seg.ownerKind,
		vshard:        seg.vshard,
		ptr:           seg.ptr,
		lane:          seg.lane,
		wheelLevel:    seg.wheelLevel,
		bucketTimeSec: seg.bucketTimeSec,
		seqNum:        seg.seqNum,
		blockID:       seg.blockID,
		blockEpoch:    seg.blockEpoch,
		blockType:     seg.blockType,
		slotIdx:       seg.slotIdx,
	}
}

// segVisit receives the unconsumed items of one read window of a segment and
// runs outside s.mu.  restart is true when the segment moved to another block
// or its RAM pages were re-sorted, and the items that earlier windows of this
// segment gave are then out of date.  it returns true to stop the read.
type segVisit func(items []ColdItem, restart bool) (stop bool)

// liveSegMetaLocked returns the live block that owns seg, or nil when seg was
// retired or moved to another block.  the caller locks s.mu.
func (s *ODirectFIFOWheelStore) liveSegMetaLocked(seg *coldSegRef) *BlockMeta {
	if seg == nil || !seg.live {
		return nil
	}
	meta := s.blocks[seg.blockID]
	if meta == nil || meta.BlockEpoch != seg.blockEpoch ||
		(meta.State != BlockStateActive && meta.State != BlockStateSealed) {
		return nil
	}
	if meta.BlockType == BlockTypeFIFOSharedSlab {
		if int(seg.slotIdx) >= SharedSlotsPerBlock || meta.Slots[seg.slotIdx] != seg {
			return nil
		}
	} else if meta.Seg != seg {
		return nil
	}
	return meta
}

// pinForReadLocked takes a read pin on meta and counts one off-lock I/O.  the
// returned func adds n to bytesRead and drops both under s.mu.  without the pin
// a retired block can be recycled and reused while the read runs, and the read
// returns records of another owner.  the caller locks s.mu.
func (s *ODirectFIFOWheelStore) pinForReadLocked(meta *BlockMeta) (release func(n int64)) {
	blockID := meta.BlockID
	snapGen := s.resetGen
	meta.ReadPins++
	s.beginOffLockIOLocked()
	return func(n int64) {
		s.mu.Lock()
		s.endOffLockIOLocked()
		if s.resetGen == snapGen {
			s.bytesRead += n
			s.inspection.bytesRead.Add(n)
			if m, ok := s.blocks[blockID]; ok && m == meta {
				m.ReadPins--
				s.maybeRecycleDeferredLocked(m)
			}
		}
		s.mu.Unlock()
	}
}

// readSharedSlotLocked reads the unconsumed items of one 64 KiB slot of a 0x11
// shared slab from disk.  the caller locks s.mu, and the method unlocks it.
func (s *ODirectFIFOWheelStore) readSharedSlotLocked(meta *BlockMeta, seg *coldSegRef, filter itemKeyFilter) ([]ColdItem, error) {
	blockID := meta.BlockID
	blockEpoch := meta.BlockEpoch
	slotIdx := seg.slotIdx
	consumedIdx := seg.consumedIdx
	release := s.pinForReadLocked(meta)
	s.mu.Unlock()

	items, n, err := s.readDiskSegmentItemsFiltered(blockID, blockEpoch, BlockTypeFIFOSharedSlab, slotIdx, 0, int(consumedIdx), filter)
	release(n)
	if err != nil {
		return nil, err
	}
	return items, nil
}

// dedWindow contains the result of one bounded read of a 0x10 or 0x12 block.
type dedWindow struct {
	items      []ColdItem       // records at index skipIdx and later (matching filter if active)
	anchors    []pageItemAnchor // pages whose first record the read decoded
	nextIdx    uint32           // index of the first record after the window
	reachedEnd bool
}

// readDedWindowLocked reads complete records and releases s.mu.  an open
// buffer must stay under the lock during the copy because a flush can
// detach it.
func (s *ODirectFIFOWheelStore) readDedWindowLocked(meta *BlockMeta, seg *coldSegRef, page uint16, baseIdx, skipIdx uint32, limits dedicatedReadLimits) (dedWindow, error) {
	if db := s.findDedicatedBufLocked(meta); db != nil {
		chunk, err := snapshotDedicatedRAMChunkLocked(db, page, baseIdx, skipIdx, 0, 0, false)
		s.mu.Unlock()
		if err != nil {
			return dedWindow{}, err
		}
		chunk.filter = limits.filter
		items, _, nextIdx, anchors, reachedEnd, err := decodeDedicatedRAMChunk(chunk)
		if err != nil {
			return dedWindow{}, err
		}
		return dedWindow{
			items:      items,
			anchors:    anchors,
			nextIdx:    nextIdx,
			reachedEnd: reachedEnd,
		}, nil
	}

	blockID := meta.BlockID
	blockEpoch := meta.BlockEpoch
	usedPages := seg.usedPages
	if usedPages == 0 {
		usedPages = meta.UsedPages
	}
	release := s.pinForReadLocked(meta)
	s.mu.Unlock()

	items, _, nextIdx, anchors, reachedEnd, n, err := s.readDiskDedicatedChunk(blockID, blockEpoch, usedPages, page, baseIdx, skipIdx, limits)
	release(n)
	if err != nil {
		return dedWindow{}, err
	}
	return dedWindow{
		items:      items,
		anchors:    anchors,
		nextIdx:    nextIdx,
		reachedEnd: reachedEnd,
	}, nil
}

type hintWindow struct {
	page     uint16
	isolated bool
}

// scanValidatedSegLocked passes the unconsumed items of a live (meta, seg) pair
// to visit.  the caller locks s.mu, and the method unlocks it.  a 0x10 or 0x12
// block is read window by window from the segment read cursor, and s.mu is
// taken again between windows.  a disk window contains at least one page of
// records, or all records to the end of the block when readAll is true.  a
// caller sets readAll when visit never stops the read, because each disk
// window reads again the pages of the record that the window before it cut.
// when hintPage is not 0, the method reads one window from hintPage, or from
// the read cursor when it is on hintPage or a later page.  the records of a
// window that starts at hintPage are returned without a consumed check,
// because the index of their first record is not known.
func (s *ODirectFIFOWheelStore) scanValidatedSegLocked(meta *BlockMeta, seg *coldSegRef, hint hintWindow, readAll, restart bool, filter itemKeyFilter, visit segVisit) error {
	hintPage := hint.page
	if seg.consumedIdx >= seg.totalItems {
		s.mu.Unlock()
		if restart {
			visit(nil, true)
		}
		return nil
	}
	if seg.blockType == BlockTypeFIFOSharedSlab {
		items, err := s.readSharedSlotLocked(meta, seg, filter)
		if err == nil && (len(items) > 0 || restart) {
			visit(items, restart)
		}
		return err
	}
	// a LanePriority 0x10 block is re-sorted in RAM before its first flush.  the
	// sort moves records off the pages that their hints name.
	if meta.BlockType == BlockTypeFIFODedicated && meta.Lane == LanePriority {
		hintPage = 0
	}

	loc := makeSegRefLocator(seg)
	layoutGen := seg.layoutGen
	page, baseIdx := seg.readPage, seg.readPageBaseIdx
	if page < 1 {
		page, baseIdx = 1, 0
	}
	skipIdx := seg.consumedIdx
	if hintPage > page {
		page, baseIdx, skipIdx = hintPage, 0, 0
	}
	limits := dedicatedReadLimits{maxBytes: PagePayloadCapacity, isolatedHint: hintPage != 0 && hint.isolated, filter: filter}
	if readAll {
		limits = dedicatedReadLimits{filter: filter}
	}
	for {
		w, err := s.readDedWindowLocked(meta, seg, page, baseIdx, skipIdx, limits)
		if err != nil {
			return err
		}
		scanned := w.nextIdx > skipIdx
		skipIdx = max(skipIdx, w.nextIdx)
		for _, a := range w.anchors {
			if a.pageIdx > page {
				page, baseIdx = a.pageIdx, a.itemIdx
			}
		}
		if (len(w.items) > 0 || scanned || restart) && visit(w.items, restart) {
			return nil
		}
		restart = false
		if w.reachedEnd || hintPage != 0 {
			return nil
		}

		s.mu.Lock()
		if err := s.checkOpenLocked(); err != nil {
			s.mu.Unlock()
			return err
		}
		if s.liveSegMetaLocked(seg) != meta || seg.layoutGen != layoutGen {
			// defrag moved the segment or a sort rebuilt its pages, so the read
			// cursor no longer matches the block and the segment is read again.
			nseg := s.findLiveSegBySeqLocked(loc)
			nmeta := s.liveSegMetaLocked(nseg)
			if nmeta == nil {
				s.mu.Unlock()
				return nil
			}
			s.inspection.restarts.Add(1)
			return s.scanValidatedSegLocked(nmeta, nseg, hintWindow{}, readAll, true, filter, visit)
		}
		if seg.consumedIdx >= seg.totalItems {
			s.mu.Unlock()
			return nil
		}
		skipIdx = max(skipIdx, seg.consumedIdx)
	}
}

// readPinnedSegment checks the block epoch and slot before reading.
// a recycled block can contain records for a different pointer.
func (s *ODirectFIFOWheelStore) readPinnedSegment(
	vshard VShardID,
	checkVShard bool,
	blockID uint32,
	blockEpoch uint64,
	wantBlockType BlockType,
	slotIdx uint16,
	hint hintWindow,
	readAll bool,
	filter itemKeyFilter,
	visit segVisit,
) (bool, error) {
	s.mu.Lock()
	if err := s.checkOpenLocked(); err != nil {
		s.mu.Unlock()
		return false, err
	}
	meta := s.blocks[blockID]
	if meta == nil || meta.BlockEpoch != blockEpoch ||
		(meta.State != BlockStateActive && meta.State != BlockStateSealed) {
		s.mu.Unlock()
		return false, nil
	}
	if checkVShard && meta.VShard != vshard {
		s.mu.Unlock()
		return false, nil
	}
	if wantBlockType != 0 && meta.BlockType != wantBlockType {
		s.mu.Unlock()
		return false, nil
	}
	if meta.BlockType != BlockTypeFIFOSharedSlab &&
		meta.BlockType != BlockTypeFIFODedicated &&
		meta.BlockType != BlockTypeWheelBucket {
		s.mu.Unlock()
		return false, nil
	}

	var seg *coldSegRef
	if meta.BlockType == BlockTypeFIFOSharedSlab {
		if int(slotIdx) >= SharedSlotsPerBlock {
			s.mu.Unlock()
			return false, nil
		}
		seg = meta.Slots[slotIdx]
	} else {
		seg = meta.Seg
	}
	if seg == nil || !seg.live {
		s.mu.Unlock()
		return false, nil
	}

	return true, s.scanValidatedSegLocked(meta, seg, hint, readAll, false, filter, visit)
}

func (s *ODirectFIFOWheelStore) findLiveSegBySeqLocked(loc segRefLocator) *coldSegRef {
	if loc.seqNum == 0 {
		return nil
	}
	var segs []*coldSegRef
	switch loc.ownerKind {
	case SlotOwnerFIFO:
		st := s.fifos[ptrLaneKey{vshard: loc.vshard, ptr: loc.ptr, lane: loc.lane}]
		if st == nil {
			return nil
		}
		segs = st.segs
	case SlotOwnerWheel:
		wb := s.wheel[wheelBucketKey{vshard: loc.vshard, level: loc.wheelLevel, bucketTimeSec: loc.bucketTimeSec}]
		if wb == nil {
			return nil
		}
		segs = wb.segs
	default:
		return nil
	}
	for _, seg := range segs {
		if seg.live && seg.seqNum == loc.seqNum {
			return seg
		}
	}
	return nil
}

// readSegmentWithDefragRetry passes the unconsumed items of the segment at loc
// to visit.  if a concurrent DefragStep retired the old block or slot before
// the read, it finds the replacement segment with the same loc.seqNum under
// s.mu and reads that one.  readAll is passed to scanValidatedSegLocked.
func (s *ODirectFIFOWheelStore) readSegmentWithDefragRetry(loc segRefLocator, readAll bool, filter itemKeyFilter, visit segVisit) (bool, error) {
	matched, err := s.readPinnedSegment(loc.vshard, true, loc.blockID, loc.blockEpoch, loc.blockType, loc.slotIdx, hintWindow{}, readAll, filter, visit)
	if err != nil || matched || loc.seqNum == 0 {
		return matched, err
	}

	s.mu.Lock()
	if err := s.checkOpenLocked(); err != nil {
		s.mu.Unlock()
		return false, err
	}
	seg := s.findLiveSegBySeqLocked(loc)
	meta := s.liveSegMetaLocked(seg)
	if meta == nil {
		s.mu.Unlock()
		return false, nil
	}
	s.inspection.restarts.Add(1)
	return true, s.scanValidatedSegLocked(meta, seg, hintWindow{}, readAll, false, filter, visit)
}

// readSegmentItems returns every unconsumed item of the segment at loc.
func (s *ODirectFIFOWheelStore) readSegmentItems(loc segRefLocator) ([]ColdItem, bool, error) {
	var out []ColdItem
	matched, err := s.readSegmentWithDefragRetry(loc, true, itemKeyFilter{}, func(items []ColdItem, restart bool) bool {
		if restart {
			out = out[:0]
		}
		out = append(out, items...)
		return false
	})
	return out, matched, err
}

type ramInspectSnap struct {
	stream        []byte
	consumedIdx   uint32
	maxEnqueueLSN uint64
}

type diskSegTarget struct {
	loc           segRefLocator
	maxEnqueueLSN uint64
}

func hintMatchesSeg(hint ColdLocHint, seg *coldSegRef) bool {
	if seg == nil {
		return false
	}
	return hintMatchesLocator(hint, makeSegRefLocator(seg))
}

func hintMatchesLocator(hint ColdLocHint, seg segRefLocator) bool {
	if !hint.Valid {
		return false
	}
	if seg.blockID != hint.BlockID || seg.blockEpoch != hint.BlockEpoch {
		return false
	}
	if hint.BlockType != 0 && seg.blockType != hint.BlockType {
		return false
	}
	// For 0x11 shared slabs, SlotOrPage identifies the 64 KiB slot index.
	// For 0x10/0x12 dedicated blocks, SlotOrPage records the startPage within the
	// block while the entire block is one coldSegRef (meta.Seg).
	if seg.blockType == BlockTypeFIFOSharedSlab && seg.slotIdx != hint.SlotOrPage {
		return false
	}
	return true
}

// scannedHint excludes only a complete segment from fallback.  another
// page of a dedicated block can hold a newer copy of the same item.
func scannedHint(hint ColdLocHint) bool {
	return hint.BlockType == BlockTypeFIFOSharedSlab || hint.SlotOrPage == 0
}

// ReadItemAt looks up a specific item (by itemIDHash + enqueueLSN) in cold
// storage using its ColdLocHint (and falling back to the pointer's open RAM
// staging slab, dedicated RAM buffer, or live segments when hint is unset or
// RAM-staged). Returns (item, true, nil) if found, (zero, false, nil) if not
// found or retired. Never advances read cursors or mutates block state.
//
// mutLSN is the effective LSN of the current copy of the item, and atMS is its
// due time.  with mutLSN set, copies with a lower effective LSN do not match,
// and the search stops at the first match.  with atMS set, the wheel search
// reads one bucket per level.  0 means unknown for both.
func (s *ODirectFIFOWheelStore) ReadItemAt(
	ctx context.Context,
	vshard VShardID,
	ptr PointerHash,
	itemIDHash ItemKey,
	enqueueLSN uint64,
	mutLSN uint64,
	atMS int64,
	hint ColdLocHint,
) (ColdItem, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ColdItem{}, false, err
	}

	s.inspection.items.Add(1)
	s.inspection.singleReads.Add(1)
	q := itemLookup{
		itemIDHash: itemIDHash,
		enqueueLSN: enqueueLSN,
		mutLSN:     mutLSN,
		atMS:       atMS,
	}
	var skipHint ColdLocHint

	// without the mutation LSN a match on the hinted page does not
	// rule out a newer copy elsewhere in the FIFO or wheel.
	if hint.Valid && mutLSN != 0 {
		var best ColdItem
		found := false
		matched, err := s.readPinnedSegment(vshard, true, hint.BlockID, hint.BlockEpoch, hint.BlockType, hint.SlotOrPage, hintWindow{page: hint.SlotOrPage, isolated: true}, false, singleKeyFilter(itemIDHash),
			func(items []ColdItem, _ bool) bool {
				best, found = q.pick(items, best, found)
				return q.done(found)
			})
		if err != nil {
			return ColdItem{}, false, err
		}
		if found {
			return best, true, nil
		}
		if matched {
			if scannedHint(hint) {
				skipHint = hint
			}
			s.inspection.liveHintMisses.Add(1)
		} else {
			s.inspection.staleHints.Add(1)
		}
	} else if !hint.Valid {
		s.inspection.missingHints.Add(1)
	} else {
		s.inspection.bypassedHints.Add(1)
	}

	// Fallback path: scan (vshard, ptr) open RAM staging slabs, dedicated RAM
	// buffers, and live segments across both LanePriority and LaneNormal.
	best, found, err := s.readFallbackFIFO(ctx, vshard, ptr, q, skipHint)
	if err != nil {
		return ColdItem{}, false, err
	}
	if q.done(found) {
		return best, true, nil
	}

	// a mutation can move an item from a FIFO to a wheel bucket.
	// keep the FIFO copy until the wheel search finds a newer one.
	s.inspection.wheelFallbackItems.Add(1)
	return s.readFallbackWheel(ctx, vshard, q, skipHint, best, found)
}

// ReadItemsBatch returns items in request order without moving read cursors.
// requests share reads by location, FIFO pointer or wheel bucket so stale
// hints do not force a scan for every item with the same due time.
func (s *ODirectFIFOWheelStore) ReadItemsBatch(
	ctx context.Context,
	vshard VShardID,
	reqs []ReadItemReq,
) ([]ReadItemResult, error) {
	if len(reqs) == 0 {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(reqs) == 1 {
		r := reqs[0]
		it, ok, err := s.ReadItemAt(ctx, vshard, r.Ptr, r.ItemIDHash, r.EnqueueLSN, r.MutLSN, r.AtMS, r.Hint)
		if err != nil {
			return nil, err
		}
		return []ReadItemResult{{Item: it, Found: ok}}, nil
	}

	s.inspection.items.Add(int64(len(reqs)))
	results := make([]ReadItemResult, len(reqs))
	done := make([]bool, len(reqs))
	matchedHint := make([]bool, len(reqs))

	type hintGroupKey struct {
		blockID    uint32
		blockEpoch uint64
		blockType  BlockType
		slotIdx    uint16 // set for 0x11 shared slabs; 0 for dedicated 0x10/0x12 blocks
	}
	var groupOrder []hintGroupKey
	groups := make(map[hintGroupKey][]int)
	for i, r := range reqs {
		if !r.Hint.Valid || r.MutLSN == 0 {
			continue
		}
		gk := hintGroupKey{
			blockID:    r.Hint.BlockID,
			blockEpoch: r.Hint.BlockEpoch,
			blockType:  r.Hint.BlockType,
		}
		if r.Hint.BlockType == BlockTypeFIFOSharedSlab || r.Hint.BlockType == 0 {
			gk.slotIdx = r.Hint.SlotOrPage
		}
		if _, exists := groups[gk]; !exists {
			groupOrder = append(groupOrder, gk)
		}
		groups[gk] = append(groups[gk], i)
	}

	applyItemsToGroup := func(items []ColdItem, byKey map[ItemKey][]int, remaining *int) bool {
		for j := len(items) - 1; j >= 0; j-- {
			it := items[j]
			candIdxs := byKey[it.ItemIDHash]
			if len(candIdxs) == 0 {
				continue
			}
			eff := effectiveItemLSN(it)
			for _, ci := range candIdxs {
				if done[ci] {
					continue
				}
				r := reqs[ci]
				q := r.lookup()
				if !q.match(it) {
					continue
				}
				if !results[ci].Found || eff > effectiveItemLSN(results[ci].Item) {
					results[ci] = ReadItemResult{Item: it, Found: true}
				}
				if q.done(true) {
					done[ci] = true
					*remaining--
				}
			}
			if *remaining == 0 {
				return true
			}
		}
		return *remaining == 0
	}

	// Phase 1: Coalesced direct O(1) lookups via ColdLocHint.
	for _, gk := range groupOrder {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		idxs := groups[gk]
		byKey := make(map[ItemKey][]int, len(idxs))
		for _, ci := range idxs {
			byKey[reqs[ci].ItemIDHash] = append(byKey[reqs[ci].ItemIDHash], ci)
		}
		filter := keySetFilter(byKey)
		remaining := len(idxs)

		if gk.blockType == BlockTypeFIFOSharedSlab || gk.blockType == 0 {
			matched, err := s.readPinnedSegment(vshard, true, gk.blockID, gk.blockEpoch, gk.blockType, gk.slotIdx, hintWindow{page: gk.slotIdx, isolated: true}, false, filter,
				func(items []ColdItem, _ bool) bool {
					return applyItemsToGroup(items, byKey, &remaining)
				})
			if err != nil {
				return nil, err
			}
			if matched {
				for _, ci := range idxs {
					matchedHint[ci] = true
				}
			}
			continue
		}

		// Dedicated 0x10/0x12 block: sort by startPage so nearby items within
		// one 64-page (256 KiB) O_DIRECT window resolve in a single read.
		if len(idxs) > 1 {
			sort.Slice(idxs, func(a, b int) bool {
				return reqs[idxs[a]].Hint.SlotOrPage < reqs[idxs[b]].Hint.SlotOrPage
			})
		}
		for pos := 0; pos < len(idxs) && remaining > 0; {
			ci := idxs[pos]
			if done[ci] {
				pos++
				continue
			}
			hintPage := reqs[ci].Hint.SlotOrPage
			pageStart := pos
			for pos < len(idxs) && reqs[idxs[pos]].Hint.SlotOrPage == hintPage {
				pos++
			}
			// adjacent hints share one disk read.  an isolated hint
			// needs only the records that start on its page.
			nextPos := pos
			for nextPos < len(idxs) && done[idxs[nextPos]] {
				nextPos++
			}
			isolated := nextPos == len(idxs) || reqs[idxs[nextPos]].Hint.SlotOrPage-hintPage >= maxChunkPages
			matched, err := s.readPinnedSegment(vshard, true, gk.blockID, gk.blockEpoch, gk.blockType, hintPage, hintWindow{page: hintPage, isolated: isolated}, false, filter,
				func(items []ColdItem, _ bool) bool {
					return applyItemsToGroup(items, byKey, &remaining)
				})
			if err != nil {
				return nil, err
			}
			if !matched {
				break
			}
			if hintPage == 0 {
				for _, idx := range idxs {
					matchedHint[idx] = true
				}
				break
			}
			for p := pageStart; p < pos; p++ {
				matchedHint[idxs[p]] = true
			}
		}
	}

	// Phase 2: Coalesced FIFO fallback grouped by Ptr for any items not found in Phase 1.
	var missing, stale, liveMiss, bypassed int64
	var ptrOrder []PointerHash
	ptrGroups := make(map[PointerHash][]int)
	for i := range reqs {
		if results[i].Found {
			continue
		}
		switch {
		case !reqs[i].Hint.Valid:
			missing++
		case matchedHint[i]:
			liveMiss++
			matchedHint[i] = scannedHint(reqs[i].Hint)
		case reqs[i].MutLSN != 0:
			stale++
		default:
			bypassed++
		}
		ptr := reqs[i].Ptr
		if _, exists := ptrGroups[ptr]; !exists {
			ptrOrder = append(ptrOrder, ptr)
		}
		ptrGroups[ptr] = append(ptrGroups[ptr], i)
	}

	if len(ptrOrder) == 0 {
		return results, nil
	}
	s.inspection.missingHints.Add(missing)
	s.inspection.bypassedHints.Add(bypassed)
	s.inspection.staleHints.Add(stale)
	s.inspection.liveHintMisses.Add(liveMiss)
	batch := fallbackBatch{reqs: reqs, matchedHint: matchedHint, results: results, done: done}
	var wheel []int
	for _, ptr := range ptrOrder {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		idxs := ptrGroups[ptr]
		if err := s.readFallbackFIFOBatch(ctx, vshard, ptr, batch, idxs); err != nil {
			return nil, err
		}
		for _, ci := range idxs {
			if !done[ci] {
				wheel = append(wheel, ci)
			}
		}
	}
	if len(wheel) > 0 {
		s.inspection.wheelFallbackItems.Add(int64(len(wheel)))
		if err := s.readFallbackWheelBatch(ctx, vshard, batch, wheel); err != nil {
			return nil, err
		}
	}
	return results, nil
}

type fallbackBatch struct {
	reqs        []ReadItemReq
	matchedHint []bool
	results     []ReadItemResult
	done        []bool
}

func (b fallbackBatch) skipHint(i int) ColdLocHint {
	if b.matchedHint[i] {
		return b.reqs[i].Hint
	}
	return ColdLocHint{}
}

func (r ReadItemReq) lookup() itemLookup {
	return itemLookup{itemIDHash: r.ItemIDHash, enqueueLSN: r.EnqueueLSN, mutLSN: r.MutLSN, atMS: r.AtMS}
}

func (s *ODirectFIFOWheelStore) readFallbackFIFOBatch(
	ctx context.Context, vshard VShardID, ptr PointerHash, batch fallbackBatch, idxs []int,
) error {
	if len(idxs) == 1 {
		i := idxs[0]
		q := batch.reqs[i].lookup()
		best, found, err := s.readFallbackFIFO(ctx, vshard, ptr, q, batch.skipHint(i))
		if err != nil {
			return err
		}
		batch.results[i] = ReadItemResult{Item: best, Found: found}
		batch.done[i] = q.done(found)
		return nil
	}
	return s.searchFallbackBatch(ctx, vshard, batch, idxs, nil)
}

func (s *ODirectFIFOWheelStore) readFallbackWheelBatch(
	ctx context.Context, vshard VShardID, batch fallbackBatch, idxs []int,
) error {
	known := idxs[:0]
	for _, i := range idxs {
		r := batch.reqs[i]
		if r.AtMS != 0 && len(idxs) > 1 {
			known = append(known, i)
			continue
		}
		prev := batch.results[i]
		it, found, err := s.readFallbackWheel(ctx, vshard, r.lookup(), batch.skipHint(i), prev.Item, prev.Found)
		if err != nil {
			return err
		}
		batch.results[i] = ReadItemResult{Item: it, Found: found}
	}

	// due time order keeps each bucket together at every level.
	slices.SortFunc(known, func(i, j int) int { return cmp.Compare(batch.reqs[i].AtMS, batch.reqs[j].AtMS) })
	// AdvanceWheel moves items to lower levels.  read each level before
	// looking up the next so a concurrent move cannot hide an item.
	for _, level := range [4]uint8{WheelLevelL3, WheelLevelL2, WheelLevelL1, WheelLevelL0} {
		if len(known) == 0 {
			break
		}
		for lo := 0; lo < len(known); {
			if err := ctx.Err(); err != nil {
				return err
			}
			sec := bucketTimeSecFor(level, batch.reqs[known[lo]].AtMS)
			hi := lo + 1
			for hi < len(known) && bucketTimeSecFor(level, batch.reqs[known[hi]].AtMS) == sec {
				hi++
			}
			key := wheelBucketKey{vshard: vshard, level: level, bucketTimeSec: sec}
			if err := s.searchFallbackBatch(ctx, vshard, batch, known[lo:hi], &key); err != nil {
				return err
			}
			lo = hi
		}
		known = slices.DeleteFunc(known, func(i int) bool { return batch.done[i] })
	}
	return nil
}

// searchFallbackBatch reads one wheel bucket or both FIFO lanes of one
// pointer.  all requests share the scan so a missing hint costs at most
// one pass through each segment when its location stays fixed.
func (s *ODirectFIFOWheelStore) searchFallbackBatch(
	ctx context.Context, vshard VShardID, batch fallbackBatch, idxs []int, bucket *wheelBucketKey,
) error {
	reqs, results, done := batch.reqs, batch.results, batch.done
	var ramSnaps []ramInspectSnap
	var diskTargets []diskSegTarget
	minLSN := uint64(math.MaxUint64)
	for _, i := range idxs {
		r := reqs[i]
		minLSN = min(minLSN, max(r.EnqueueLSN, r.MutLSN))
	}
	snapshot := func(staging *stagingSlab, segs []*coldSegRef) {
		if staging != nil && !staging.detached && staging.consumedIdx < staging.itemCount &&
			(staging.maxEnqueueLSN == 0 || staging.maxEnqueueLSN >= minLSN) {
			if raw, cidx := snapshotStagingRAMStreamLocked(staging); len(raw) > 0 {
				ramSnaps = append(ramSnaps, ramInspectSnap{stream: raw, consumedIdx: cidx, maxEnqueueLSN: staging.maxEnqueueLSN})
			}
		}
		for _, seg := range segs {
			if !seg.live || seg.consumedIdx >= seg.totalItems || (seg.maxEnqueueLSN != 0 && seg.maxEnqueueLSN < minLSN) {
				continue
			}
			if s.liveSegMetaLocked(seg) == nil {
				continue
			}
			diskTargets = append(diskTargets, diskSegTarget{loc: makeSegRefLocator(seg), maxEnqueueLSN: seg.maxEnqueueLSN})
		}
	}
	s.mu.Lock()
	if err := s.checkOpenLocked(); err != nil {
		s.mu.Unlock()
		return err
	}
	if bucket != nil {
		if wb := s.wheel[*bucket]; wb != nil {
			snapshot(wb.staging, wb.segs)
		}
	} else {
		ptr := reqs[idxs[0]].Ptr
		for _, lane := range [2]LaneID{LanePriority, LaneNormal} {
			if st := s.fifos[ptrLaneKey{vshard: vshard, ptr: ptr, lane: lane}]; st != nil {
				snapshot(st.staging, st.segs)
			}
		}
	}
	s.mu.Unlock()

	if len(ramSnaps) == 0 && len(diskTargets) == 0 {
		return nil
	}

	byKey := make(map[ItemKey][]int, len(idxs))
	allHaveMutLSN := true
	for _, ci := range idxs {
		byKey[reqs[ci].ItemIDHash] = append(byKey[reqs[ci].ItemIDHash], ci)
		if reqs[ci].MutLSN == 0 {
			allHaveMutLSN = false
		}
	}
	filter := keySetFilter(byKey)
	remaining := len(idxs)

	// a restart invalidates matches from this segment only.  preserve
	// newer copies from other segments when the mutation LSN is unknown.
	var matched []int
	var previous map[int]ReadItemResult
	var target *diskSegTarget
	matchItems := func(items []ColdItem, restart bool) bool {
		if ctx.Err() != nil {
			return true
		}
		if restart {
			for _, i := range matched {
				done[i] = false
				results[i] = ReadItemResult{}
			}
			remaining += len(matched)
			matched = matched[:0]
			for i, prior := range previous {
				results[i] = prior
			}
			clear(previous)
		}
		for j := len(items) - 1; j >= 0; j-- {
			it := items[j]
			for _, ci := range byKey[it.ItemIDHash] {
				if done[ci] || !reqs[ci].lookup().match(it) {
					continue
				}
				if results[ci].Found && effectiveItemLSN(it) <= effectiveItemLSN(results[ci].Item) {
					continue
				}
				if target != nil {
					if batch.matchedHint[ci] && hintMatchesLocator(reqs[ci].Hint, target.loc) {
						continue
					}
					if reqs[ci].MutLSN != 0 {
						matched = append(matched, ci)
					} else if _, saved := previous[ci]; !saved {
						if previous == nil {
							previous = make(map[int]ReadItemResult)
						}
						previous[ci] = results[ci]
					}
				}
				results[ci] = ReadItemResult{Item: it, Found: true}
				if reqs[ci].MutLSN != 0 {
					done[ci] = true
					remaining--
				}
			}
			if remaining == 0 {
				return true
			}
		}
		return false
	}

	if len(ramSnaps) > 1 {
		sort.Slice(ramSnaps, func(i, j int) bool {
			return ramSnaps[i].maxEnqueueLSN > ramSnaps[j].maxEnqueueLSN
		})
	}
	for _, snap := range ramSnaps {
		if err := ctx.Err(); err != nil {
			return err
		}
		items, err := decodeStagingSnapFiltered(snap.stream, snap.consumedIdx, filter)
		if err != nil {
			return err
		}
		if matchItems(items, false) {
			return ctx.Err()
		}
	}

	if len(diskTargets) > 1 {
		sort.Slice(diskTargets, func(i, j int) bool {
			a, b := diskTargets[i], diskTargets[j]
			if allHaveMutLSN {
				a, b = b, a
			}
			if a.maxEnqueueLSN != b.maxEnqueueLSN {
				return a.maxEnqueueLSN > b.maxEnqueueLSN
			}
			return a.loc.seqNum > b.loc.seqNum
		})
	}
	for k := range diskTargets {
		tgt := &diskTargets[k]
		if err := ctx.Err(); err != nil {
			return err
		}
		needed := false
		for _, ci := range idxs {
			if done[ci] {
				continue
			}
			r := reqs[ci]
			q := r.lookup()
			if q.prunes(tgt.maxEnqueueLSN) || (batch.matchedHint[ci] && hintMatchesLocator(r.Hint, tgt.loc)) {
				continue
			}
			if results[ci].Found && tgt.maxEnqueueLSN != 0 && tgt.maxEnqueueLSN <= effectiveItemLSN(results[ci].Item) {
				continue
			}
			needed = true
			break
		}
		if !needed {
			continue
		}
		target = tgt
		matched = matched[:0]
		clear(previous)
		if bucket != nil {
			s.inspection.wheelFallbackSegments.Add(1)
		}
		_, err := s.readSegmentWithDefragRetry(tgt.loc, !allHaveMutLSN, filter, matchItems)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if remaining == 0 {
			return nil
		}
	}
	return nil
}

func (s *ODirectFIFOWheelStore) readFallbackFIFO(
	ctx context.Context,
	vshard VShardID,
	ptr PointerHash,
	q itemLookup,
	skipHint ColdLocHint,
) (ColdItem, bool, error) {
	var ramSnaps []ramInspectSnap
	var diskTargets []diskSegTarget

	s.mu.Lock()
	if err := s.checkOpenLocked(); err != nil {
		s.mu.Unlock()
		return ColdItem{}, false, err
	}
	for _, lane := range [2]LaneID{LanePriority, LaneNormal} {
		st := s.fifos[ptrLaneKey{vshard: vshard, ptr: ptr, lane: lane}]
		if st == nil {
			continue
		}
		if st.staging != nil && !st.staging.detached && st.staging.consumedIdx < st.staging.itemCount {
			if !q.prunes(st.staging.maxEnqueueLSN) {
				if raw, cidx := snapshotStagingRAMStreamLocked(st.staging); len(raw) > 0 {
					ramSnaps = append(ramSnaps, ramInspectSnap{
						stream:        raw,
						consumedIdx:   cidx,
						maxEnqueueLSN: st.staging.maxEnqueueLSN,
					})
				}
			}
		}
		for _, seg := range st.segs {
			if !seg.live || seg.consumedIdx >= seg.totalItems {
				continue
			}
			if skipHint.Valid && hintMatchesSeg(skipHint, seg) {
				continue
			}
			if q.prunes(seg.maxEnqueueLSN) {
				continue
			}
			meta := s.blocks[seg.blockID]
			if meta == nil || meta.BlockEpoch != seg.blockEpoch ||
				(meta.State != BlockStateActive && meta.State != BlockStateSealed) {
				continue
			}
			diskTargets = append(diskTargets, diskSegTarget{
				loc:           makeSegRefLocator(seg),
				maxEnqueueLSN: seg.maxEnqueueLSN,
			})
		}
	}
	s.mu.Unlock()

	return s.searchInspectTargets(ctx, ramSnaps, diskTargets, q, ColdItem{}, false)
}

func (s *ODirectFIFOWheelStore) readFallbackWheel(
	ctx context.Context,
	vshard VShardID,
	q itemLookup,
	skipHint ColdLocHint,
	best ColdItem,
	found bool,
) (ColdItem, bool, error) {
	type bucketEntry struct {
		key    wheelBucketKey
		maxLSN uint64
	}

	var bestEffLSN uint64
	if found {
		bestEffLSN = effectiveItemLSN(best)
	}

	// Scan wheel levels strictly in cascade order (L3 -> L2 -> L1 -> L0),
	// snapshotting each level's buckets right before scanning it. Because
	// AdvanceWheel only ever cascades items downward (L3 -> L2 -> L1 -> L0),
	// any item cascaded out of level L during level L's scan is guaranteed to
	// appear when lower levels are snapshotted next.
	for _, level := range [4]uint8{WheelLevelL3, WheelLevelL2, WheelLevelL1, WheelLevelL0} {
		if err := ctx.Err(); err != nil {
			return ColdItem{}, false, err
		}

		s.mu.Lock()
		if err := s.checkOpenLocked(); err != nil {
			s.mu.Unlock()
			return ColdItem{}, false, err
		}
		if len(s.wheel) == 0 {
			s.mu.Unlock()
			return best, found, nil
		}
		var entries []bucketEntry
		addBucket := func(wk wheelBucketKey, wb *wheelBucketState) {
			var maxLSN uint64
			hasLive := false
			hasUnknownLSN := false
			if wb.staging != nil && !wb.staging.detached && wb.staging.consumedIdx < wb.staging.itemCount {
				hasLive = true
				if wb.staging.maxEnqueueLSN == 0 {
					hasUnknownLSN = true
				} else if wb.staging.maxEnqueueLSN > maxLSN {
					maxLSN = wb.staging.maxEnqueueLSN
				}
			}
			for _, seg := range wb.segs {
				if seg.live && seg.consumedIdx < seg.totalItems {
					hasLive = true
					if seg.maxEnqueueLSN == 0 {
						hasUnknownLSN = true
					} else if seg.maxEnqueueLSN > maxLSN {
						maxLSN = seg.maxEnqueueLSN
					}
				}
			}
			if !hasLive {
				return
			}
			if hasUnknownLSN {
				maxLSN = 0
			}
			if q.prunes(maxLSN) {
				return
			}
			if found && maxLSN != 0 && maxLSN <= bestEffLSN {
				return
			}
			entries = append(entries, bucketEntry{key: wk, maxLSN: maxLSN})
		}
		if q.atMS != 0 {
			// each level files an item under the bucket for its AtMS, so one map
			// lookup per level finds the only bucket that can contain it.
			wk := wheelBucketKey{vshard: vshard, level: level, bucketTimeSec: bucketTimeSecFor(level, q.atMS)}
			if wb := s.wheel[wk]; wb != nil {
				addBucket(wk, wb)
			}
		} else {
			for wk, wb := range s.wheel {
				if wk.vshard != vshard || wk.level != level || wb == nil {
					continue
				}
				addBucket(wk, wb)
			}
		}
		s.mu.Unlock()

		if len(entries) == 0 {
			continue
		}

		// Visit buckets with highest maxEnqueueLSN first so newer mutated copies are
		// found early and older buckets can be pruned without disk I/O.
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].maxLSN != entries[j].maxLSN {
				return entries[i].maxLSN > entries[j].maxLSN
			}
			return entries[i].key.bucketTimeSec < entries[j].key.bucketTimeSec
		})

		// Snapshot and search one bucket at a time so s.mu is never locked across
		// copying all wheel buckets in RAM and cancellation is checked per bucket.
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return ColdItem{}, false, err
			}
			if found && entry.maxLSN != 0 && entry.maxLSN <= bestEffLSN {
				continue
			}

			var ramSnaps []ramInspectSnap
			var diskTargets []diskSegTarget

			s.mu.Lock()
			if err := s.checkOpenLocked(); err != nil {
				s.mu.Unlock()
				return ColdItem{}, false, err
			}
			wb := s.wheel[entry.key]
			if wb != nil {
				if wb.staging != nil && !wb.staging.detached && wb.staging.consumedIdx < wb.staging.itemCount {
					maxLSN := wb.staging.maxEnqueueLSN
					if !q.prunes(maxLSN) && (!found || maxLSN == 0 || maxLSN > bestEffLSN) {
						if raw, cidx := snapshotStagingRAMStreamLocked(wb.staging); len(raw) > 0 {
							ramSnaps = append(ramSnaps, ramInspectSnap{
								stream:        raw,
								consumedIdx:   cidx,
								maxEnqueueLSN: maxLSN,
							})
						}
					}
				}
				for _, seg := range wb.segs {
					if !seg.live || seg.consumedIdx >= seg.totalItems {
						continue
					}
					if skipHint.Valid && hintMatchesSeg(skipHint, seg) {
						continue
					}
					if q.prunes(seg.maxEnqueueLSN) {
						continue
					}
					if found && seg.maxEnqueueLSN != 0 && seg.maxEnqueueLSN <= bestEffLSN {
						continue
					}
					meta := s.blocks[seg.blockID]
					if meta == nil || meta.BlockEpoch != seg.blockEpoch ||
						(meta.State != BlockStateActive && meta.State != BlockStateSealed) {
						continue
					}
					diskTargets = append(diskTargets, diskSegTarget{
						loc:           makeSegRefLocator(seg),
						maxEnqueueLSN: seg.maxEnqueueLSN,
					})
				}
			}
			s.mu.Unlock()

			if len(ramSnaps) == 0 && len(diskTargets) == 0 {
				continue
			}
			var err error
			best, found, err = s.searchInspectTargets(ctx, ramSnaps, diskTargets, q, best, found)
			if err != nil {
				return ColdItem{}, false, err
			}
			if q.done(found) {
				return best, true, nil
			}
			if found {
				bestEffLSN = effectiveItemLSN(best)
			}
		}
	}

	return best, found, nil
}

// searchInspectTargets searches ramSnaps first and diskTargets after them and
// returns the matching item with the highest effectiveItemLSN, so a stale
// pre-mutation copy in an older segment can never shadow a live mutated copy.
// with q.mutLSN set, the disk targets are read oldest first and the search
// stops at the first match, so the head item of a long FIFO costs one segment
// read.  without it, they are read newest first so a found copy prunes every
// older target.
func (s *ODirectFIFOWheelStore) searchInspectTargets(
	ctx context.Context,
	ramSnaps []ramInspectSnap,
	diskTargets []diskSegTarget,
	q itemLookup,
	best ColdItem,
	found bool,
) (ColdItem, bool, error) {
	var bestEffLSN uint64
	if found {
		bestEffLSN = effectiveItemLSN(best)
	}
	oldestFirst := q.mutLSN != 0
	filter := singleKeyFilter(q.itemIDHash)

	if len(ramSnaps) > 1 {
		sort.Slice(ramSnaps, func(i, j int) bool {
			return ramSnaps[i].maxEnqueueLSN > ramSnaps[j].maxEnqueueLSN
		})
	}
	for _, snap := range ramSnaps {
		if err := ctx.Err(); err != nil {
			return ColdItem{}, false, err
		}
		if found && snap.maxEnqueueLSN != 0 && snap.maxEnqueueLSN <= bestEffLSN {
			continue
		}
		items, err := decodeStagingSnapFiltered(snap.stream, snap.consumedIdx, filter)
		if err != nil {
			return ColdItem{}, false, err
		}
		best, found = q.pick(items, best, found)
		if q.done(found) {
			return best, true, nil
		}
		if found {
			bestEffLSN = effectiveItemLSN(best)
		}
	}

	if len(diskTargets) > 1 {
		sort.Slice(diskTargets, func(i, j int) bool {
			a, b := diskTargets[i], diskTargets[j]
			if oldestFirst {
				a, b = b, a
			}
			if a.maxEnqueueLSN != b.maxEnqueueLSN {
				return a.maxEnqueueLSN > b.maxEnqueueLSN
			}
			return a.loc.seqNum > b.loc.seqNum
		})
	}
	for _, tgt := range diskTargets {
		if err := ctx.Err(); err != nil {
			return ColdItem{}, false, err
		}
		if found && tgt.maxEnqueueLSN != 0 && tgt.maxEnqueueLSN <= bestEffLSN {
			continue
		}
		if tgt.loc.ownerKind == SlotOwnerWheel {
			s.inspection.wheelFallbackSegments.Add(1)
		}
		_, err := s.readSegmentWithDefragRetry(tgt.loc, !oldestFirst, filter, func(items []ColdItem, _ bool) bool {
			best, found = q.pick(items, best, found)
			return q.done(found)
		})
		if err != nil {
			return ColdItem{}, false, err
		}
		if q.done(found) {
			return best, true, nil
		}
		if found {
			bestEffLSN = effectiveItemLSN(best)
		}
	}

	return best, found, nil
}

type peekSource struct {
	isRAM       bool
	ramStream   []byte
	consumedIdx uint32
	loc         segRefLocator
	minAtMS     int64
	seqNum      uint64
	// sorted is true when the unconsumed records of the segment are in
	// (AtMS, ItemIDHash) order, so a LanePriority peek stops reading it after
	// maxItems accepted items.
	sorted bool
}

func rangeOverlaps(minAtMS, maxAtMS, fromMS, untilMS int64) bool {
	if untilMS != 0 && minAtMS != EmptyWatermarkMS && minAtMS > untilMS {
		return false
	}
	if fromMS != 0 && maxAtMS != math.MinInt64 && maxAtMS < fromMS {
		return false
	}
	return true
}

// PeekFIFO non-destructively reads up to maxItems live (non-canceled) items
// for (vshard, ptr, lane) whose AtMS falls within [fromMS, untilMS] (0 means
// unbounded on either end) without advancing read cursors or mutating block
// state. For LanePriority, returned items are ordered by (AtMS, ItemIDHash).
// items that isCanceled rejects do not count toward maxItems.
func (s *ODirectFIFOWheelStore) PeekFIFO(
	ctx context.Context,
	vshard VShardID,
	ptr PointerHash,
	lane LaneID,
	fromMS, untilMS int64,
	maxItems int,
	isCanceled func(item ColdItem) bool,
) ([]ColdItem, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if lane != LanePriority && lane != LaneNormal {
		return nil, fmt.Errorf("%w: invalid lane %d", ErrInvalidArg, lane)
	}
	if maxItems <= 0 {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var sources []peekSource

	// Step 1: Under s.mu, snapshot live segment descriptors and copy only small
	// (<= 64 KiB) RAM staging bytes. step 2 reads open 4 MiB dedicated buffers
	// through readSegmentWithDefragRetry, which copies at most 64 pages under
	// s.mu at a time.
	s.mu.Lock()
	if err := s.checkOpenLocked(); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if fromMS != 0 && untilMS != 0 && fromMS > untilMS {
		s.mu.Unlock()
		return nil, nil
	}
	st := s.fifos[ptrLaneKey{vshard: vshard, ptr: ptr, lane: lane}]
	if st == nil {
		s.mu.Unlock()
		return nil, nil
	}

	sources = make([]peekSource, 0, len(st.segs)+1)
	for _, seg := range st.segs {
		if !seg.live || seg.consumedIdx >= seg.totalItems {
			continue
		}
		meta := s.blocks[seg.blockID]
		if meta == nil || meta.BlockEpoch != seg.blockEpoch ||
			(meta.State != BlockStateActive && meta.State != BlockStateSealed) {
			continue
		}
		if !rangeOverlaps(seg.minAtMS, seg.maxAtMS, fromMS, untilMS) {
			continue
		}
		// a LanePriority 0x10 block is sorted on disk, and in RAM until an
		// out-of-order append sets sortedDirty.
		ramDirty := st.dedicated != nil && st.dedicated.seg == seg && st.dedicated.sortedDirty
		sources = append(sources, peekSource{
			isRAM:   false,
			loc:     makeSegRefLocator(seg),
			minAtMS: seg.minAtMS,
			seqNum:  seg.seqNum,
			sorted:  seg.blockType == BlockTypeFIFODedicated && !ramDirty,
		})
	}

	if st.staging != nil && !st.staging.detached && st.staging.consumedIdx < st.staging.itemCount {
		if rangeOverlaps(st.staging.minAtMS, st.staging.maxAtMS, fromMS, untilMS) {
			if raw, cidx := snapshotStagingRAMStreamLocked(st.staging); len(raw) > 0 {
				sources = append(sources, peekSource{
					isRAM:       true,
					ramStream:   raw,
					consumedIdx: cidx,
					minAtMS:     st.staging.minAtMS,
					seqNum:      math.MaxUint64,
				})
			}
		}
	}
	s.mu.Unlock()

	if len(sources) == 0 {
		return nil, nil
	}

	// For LanePriority, order candidate segments by (minAtMS, seqNum) so we can
	// stop reading once remaining segments cannot enter the top maxItems.
	if lane == LanePriority && len(sources) > 1 {
		sort.Slice(sources, func(i, j int) bool {
			if sources[i].minAtMS != sources[j].minAtMS {
				return sources[i].minAtMS < sources[j].minAtMS
			}
			return sources[i].seqNum < sources[j].seqNum
		})
	}

	// Step 2: Strictly outside s.mu and outside activeOffLockIO, decode each
	// source, apply [fromMS, untilMS] filtering, and invoke isCanceled.
	initCap := maxItems
	if initCap > 256 {
		initCap = 256
	}
	out := make([]ColdItem, 0, initCap)
	for _, src := range sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		if lane == LanePriority && len(out) >= maxItems {
			sort.Slice(out, func(i, j int) bool { return comparePriorityItems(out[i], out[j]) })
			if len(out) > maxItems {
				clear(out[maxItems:])
				out = out[:maxItems]
			}
			if src.minAtMS != EmptyWatermarkMS && src.minAtMS > out[maxItems-1].AtMS {
				break
			}
		}

		segStart := len(out)
		full := false
		accept := func(items []ColdItem) (stop bool) {
			for _, it := range items {
				if fromMS != 0 && it.AtMS < fromMS {
					continue
				}
				if untilMS != 0 && it.AtMS > untilMS {
					continue
				}
				if isCanceled != nil && isCanceled(it) {
					continue
				}
				out = append(out, it)
				if lane == LaneNormal && len(out) >= maxItems {
					full = true
					return true
				}
				if lane == LanePriority && src.sorted && len(out)-segStart >= maxItems {
					return true
				}
			}
			return false
		}
		if src.isRAM {
			items, err := decodeStagingSnap(src.ramStream, src.consumedIdx)
			if err != nil {
				return nil, err
			}
			accept(items)
		} else {
			readAll := lane == LanePriority && !src.sorted
			_, err := s.readSegmentWithDefragRetry(src.loc, readAll, itemKeyFilter{}, func(items []ColdItem, restart bool) bool {
				if restart {
					clear(out[segStart:])
					out = out[:segStart]
				}
				return accept(items)
			})
			if err != nil {
				return nil, err
			}
		}
		if full {
			return out, nil
		}
	}

	if lane == LanePriority && len(out) > 1 {
		sort.Slice(out, func(i, j int) bool { return comparePriorityItems(out[i], out[j]) })
	}
	if len(out) > maxItems {
		clear(out[maxItems:])
		out = out[:maxItems]
	}
	if cap(out) > len(out)*2 && cap(out) > 256 {
		shrunk := make([]ColdItem, len(out))
		copy(shrunk, out)
		out = shrunk
	}
	return out, nil
}

func wheelBucketSpanSec(level uint8) int64 {
	switch level {
	case WheelLevelL0:
		return 1
	case WheelLevelL1:
		return 60
	case WheelLevelL2:
		return 3600
	default:
		return 86400
	}
}

// PeekWheel non-destructively reads up to maxItems live (non-canceled) items
// for (vshard, ptr) across disk timing-wheel buckets (L0/L1/L2/L3) whose AtMS
// falls within [fromMS, untilMS] (0 means unbounded on either end), ordered by
// (AtMS, ItemIDHash), without advancing read cursors or mutating block state.
func (s *ODirectFIFOWheelStore) PeekWheel(
	ctx context.Context,
	vshard VShardID,
	ptr PointerHash,
	fromMS, untilMS int64,
	maxItems int,
	isCanceled func(item ColdItem) bool,
) ([]ColdItem, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if maxItems <= 0 {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	type wheelPeekBucket struct {
		key   wheelBucketKey
		minMS int64
	}

	s.mu.Lock()
	if err := s.checkOpenLocked(); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if fromMS != 0 && untilMS != 0 && fromMS > untilMS {
		s.mu.Unlock()
		return nil, nil
	}
	var buckets []wheelPeekBucket
	for wk, wb := range s.wheel {
		if wk.vshard != vshard || wb == nil {
			continue
		}
		bMinMS := wk.bucketTimeSec * 1000
		bMaxMS := (wk.bucketTimeSec+wheelBucketSpanSec(wk.level))*1000 - 1
		if !rangeOverlaps(bMinMS, bMaxMS, fromMS, untilMS) {
			continue
		}
		buckets = append(buckets, wheelPeekBucket{key: wk, minMS: bMinMS})
	}
	s.mu.Unlock()

	if len(buckets) == 0 {
		return nil, nil
	}

	sort.Slice(buckets, func(i, j int) bool {
		if buckets[i].key.bucketTimeSec != buckets[j].key.bucketTimeSec {
			return buckets[i].key.bucketTimeSec < buckets[j].key.bucketTimeSec
		}
		return buckets[i].key.level < buckets[j].key.level
	})

	initCap := maxItems
	if initCap > 256 {
		initCap = 256
	}
	out := make([]ColdItem, 0, initCap)

	for _, b := range buckets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(out) >= maxItems {
			sort.Slice(out, func(i, j int) bool { return comparePriorityItems(out[i], out[j]) })
			if len(out) > maxItems {
				clear(out[maxItems:])
				out = out[:maxItems]
			}
			// Every item in bucket b (and all subsequent buckets) has AtMS >= b.minMS.
			if b.minMS > out[maxItems-1].AtMS {
				break
			}
		}

		var sources []peekSource
		s.mu.Lock()
		if err := s.checkOpenLocked(); err != nil {
			s.mu.Unlock()
			return nil, err
		}
		if wb := s.wheel[b.key]; wb != nil {
			for _, seg := range wb.segs {
				if !seg.live || seg.consumedIdx >= seg.totalItems {
					continue
				}
				meta := s.blocks[seg.blockID]
				if meta == nil || meta.BlockEpoch != seg.blockEpoch ||
					(meta.State != BlockStateActive && meta.State != BlockStateSealed) {
					continue
				}
				if !rangeOverlaps(seg.minAtMS, seg.maxAtMS, fromMS, untilMS) {
					continue
				}
				sources = append(sources, peekSource{
					isRAM:   false,
					loc:     makeSegRefLocator(seg),
					minAtMS: seg.minAtMS,
					seqNum:  seg.seqNum,
				})
			}
			if wb.staging != nil && !wb.staging.detached && wb.staging.consumedIdx < wb.staging.itemCount {
				if rangeOverlaps(wb.staging.minAtMS, wb.staging.maxAtMS, fromMS, untilMS) {
					if raw, cidx := snapshotStagingRAMStreamLocked(wb.staging); len(raw) > 0 {
						sources = append(sources, peekSource{
							isRAM:       true,
							ramStream:   raw,
							consumedIdx: cidx,
							minAtMS:     wb.staging.minAtMS,
							seqNum:      math.MaxUint64,
						})
					}
				}
			}
		}
		s.mu.Unlock()

		for _, src := range sources {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			segStart := len(out)
			accept := func(items []ColdItem) bool {
				for _, it := range items {
					if it.PointerHash != ptr {
						continue
					}
					if fromMS != 0 && it.AtMS < fromMS {
						continue
					}
					if untilMS != 0 && it.AtMS > untilMS {
						continue
					}
					if isCanceled != nil && isCanceled(it) {
						continue
					}
					out = append(out, it)
				}
				return false
			}
			if src.isRAM {
				items, err := decodeStagingSnap(src.ramStream, src.consumedIdx)
				if err != nil {
					return nil, err
				}
				accept(items)
			} else {
				_, err := s.readSegmentWithDefragRetry(src.loc, true, itemKeyFilter{}, func(items []ColdItem, restart bool) bool {
					if restart {
						clear(out[segStart:])
						out = out[:segStart]
					}
					return accept(items)
				})
				if err != nil {
					return nil, err
				}
			}
		}
	}

	if len(out) > 1 {
		sort.Slice(out, func(i, j int) bool { return comparePriorityItems(out[i], out[j]) })
	}
	if len(out) > maxItems {
		clear(out[maxItems:])
		out = out[:maxItems]
	}
	if cap(out) > len(out)*2 && cap(out) > 256 {
		shrunk := make([]ColdItem, len(out))
		copy(shrunk, out)
		out = shrunk
	}
	return out, nil
}

type posSegSource struct {
	lane          LaneID
	isStaging     bool
	ramStream     []byte
	consumedIdx   uint32
	liveCount     int64
	maxEnqueueLSN uint64
	minAtMS       int64
	maxAtMS       int64
	seqNum        uint64
	loc           segRefLocator
}

// snapshotFIFOPositionSourcesLocked collects live FIFO segments for (vshard, ptr)
// (LanePriority followed by LaneNormal). Open 4 MiB dedicated buffers are NOT
// copied under s.mu here; readSegmentItems copies them later, at most 64 pages
// per s.mu acquisition.
// LanePriority staging slabs (<= 64 KiB) are always snapshotted so cross-segment
// AtMS overlap comparisons have consistent RAM bytes. Caller locks s.mu.
func (s *ODirectFIFOWheelStore) snapshotFIFOPositionSourcesLocked(
	vshard VShardID,
	ptr PointerHash,
	enqueueLSN uint64,
	hint ColdLocHint,
	useHint bool,
) ([]posSegSource, int) {
	var sources []posSegSource
	hintIdx := -1

	for _, lane := range [2]LaneID{LanePriority, LaneNormal} {
		st := s.fifos[ptrLaneKey{vshard: vshard, ptr: ptr, lane: lane}]
		if st == nil {
			continue
		}
		for _, seg := range st.segs {
			if !seg.live || seg.consumedIdx >= seg.totalItems {
				continue
			}
			meta := s.blocks[seg.blockID]
			if meta == nil || meta.BlockEpoch != seg.blockEpoch ||
				(meta.State != BlockStateActive && meta.State != BlockStateSealed) {
				continue
			}
			if useHint && hintIdx < 0 && hintMatchesSeg(hint, seg) {
				hintIdx = len(sources)
			}
			sources = append(sources, posSegSource{
				lane:          lane,
				isStaging:     false,
				consumedIdx:   seg.consumedIdx,
				liveCount:     int64(seg.totalItems - seg.consumedIdx),
				maxEnqueueLSN: seg.maxEnqueueLSN,
				minAtMS:       seg.minAtMS,
				maxAtMS:       seg.maxAtMS,
				seqNum:        seg.seqNum,
				loc:           makeSegRefLocator(seg),
			})
		}

		if st.staging != nil && !st.staging.detached && st.staging.consumedIdx < st.staging.itemCount {
			src := posSegSource{
				lane:          lane,
				isStaging:     true,
				consumedIdx:   st.staging.consumedIdx,
				liveCount:     int64(st.staging.itemCount - st.staging.consumedIdx),
				maxEnqueueLSN: st.staging.maxEnqueueLSN,
				minAtMS:       st.staging.minAtMS,
				maxAtMS:       st.staging.maxAtMS,
				seqNum:        math.MaxUint64,
			}
			needCopy := lane == LanePriority ||
				(hintIdx < 0 && (enqueueLSN == 0 || st.staging.maxEnqueueLSN == 0 || enqueueLSN <= st.staging.maxEnqueueLSN))
			if needCopy {
				raw, cidx := snapshotStagingRAMStreamLocked(st.staging)
				src.ramStream = raw
				src.consumedIdx = cidx
			}
			sources = append(sources, src)
		}
	}

	return sources, hintIdx
}

func (s *ODirectFIFOWheelStore) readPosSegItems(src posSegSource) ([]ColdItem, bool, error) {
	if src.isStaging {
		if len(src.ramStream) == 0 {
			return nil, false, nil
		}
		items, err := decodeStagingSnap(src.ramStream, src.consumedIdx)
		if err != nil {
			return nil, false, err
		}
		return items, true, nil
	}
	return s.readSegmentItems(src.loc)
}

func (s *ODirectFIFOWheelStore) scanPosSegSource(
	src posSegSource,
	itemIDHash ItemKey,
	enqueueLSN uint64,
	isCanceled func(item ColdItem) bool,
) (target ColdItem, inSegAhead int64, nonCanceledTotal int64, found bool, err error) {
	items, matched, err := s.readPosSegItems(src)
	if err != nil || !matched {
		return ColdItem{}, 0, 0, false, err
	}
	if src.lane == LanePriority {
		sortPriorityIfNeeded(items)
	}
	var count int64
	for _, it := range items {
		// Evaluate isCanceled before matchColdItem so stale pre-mutation copies
		// (older LastMutLSN) are skipped instead of falsely matching or counting.
		if isCanceled != nil && isCanceled(it) {
			continue
		}
		if matchColdItem(it, itemIDHash, enqueueLSN) {
			return it, count, count, true, nil
		}
		count++
	}
	return ColdItem{}, 0, count, false, nil
}

// computeLanePriorityAhead computes the global count of items strictly ahead of
// targetIt across all LanePriority sources under PopFIFO's global
// (AtMS, ItemIDHash) priority ordering, reading only segments whose
// [minAtMS, maxAtMS] range overlaps targetIt.AtMS.
func (s *ODirectFIFOWheelStore) computeLanePriorityAhead(
	ctx context.Context,
	sources []posSegSource,
	matchIdx int,
	targetIt ColdItem,
	inSegAhead int64,
	isCanceled func(item ColdItem) bool,
) (ahead int64, exact bool, err error) {
	ahead = inSegAhead
	exact = true
	for i, other := range sources {
		if i == matchIdx || other.lane != LanePriority || other.liveCount <= 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return 0, false, err
		}
		hasBounds := other.minAtMS != EmptyWatermarkMS && other.maxAtMS != math.MinInt64
		if hasBounds && other.maxAtMS < targetIt.AtMS {
			ahead += other.liveCount
			if isCanceled != nil {
				exact = false
			}
			continue
		}
		if hasBounds && other.minAtMS > targetIt.AtMS {
			continue
		}
		items, matched, err := s.readPosSegItems(other)
		if err != nil {
			return 0, false, err
		}
		if !matched {
			continue
		}
		for _, it := range items {
			if isCanceled != nil && isCanceled(it) {
				continue
			}
			if comparePriorityItems(it, targetIt) {
				ahead++
			}
		}
	}
	return ahead, exact, nil
}

// EstimatePositionFIFO returns the number of unconsumed, non-canceled items
// strictly ahead of (itemIDHash, enqueueLSN) in (vshard, ptr)'s cold FIFO
// queues (LanePriority followed by LaneNormal).
//
// For LaneNormal targets, it sums live item counts of preceding segments in
// O(segments) from RAM metadata (zero disk I/O for preceding segments) and
// reads only the target segment. For LanePriority targets, it evaluates global
// (AtMS, ItemIDHash) ordering across all LanePriority segments, using RAM
// [minAtMS, maxAtMS] bounds for disjoint segments and reading only segments
// overlapping target.AtMS.
func (s *ODirectFIFOWheelStore) EstimatePositionFIFO(
	ctx context.Context,
	vshard VShardID,
	ptr PointerHash,
	itemIDHash ItemKey,
	enqueueLSN uint64,
	hint ColdLocHint,
	isCanceled func(item ColdItem) bool,
) (ahead int64, exact bool, found bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, false, false, err
	}

	s.mu.Lock()
	if err := s.checkOpenLocked(); err != nil {
		s.mu.Unlock()
		return 0, false, false, err
	}
	sources, hintIdx := s.snapshotFIFOPositionSourcesLocked(vshard, ptr, enqueueLSN, hint, hint.Valid)
	s.mu.Unlock()
	if len(sources) == 0 {
		return 0, false, false, nil
	}

	// Fast path: hint matched a live segment.
	if hintIdx >= 0 {
		targetIt, inSegAhead, _, ok, err := s.scanPosSegSource(sources[hintIdx], itemIDHash, enqueueLSN, isCanceled)
		if err != nil {
			return 0, false, false, err
		}
		if ok {
			if sources[hintIdx].lane == LanePriority {
				prioAhead, prioExact, err := s.computeLanePriorityAhead(ctx, sources, hintIdx, targetIt, inSegAhead, isCanceled)
				if err != nil {
					return 0, false, false, err
				}
				return prioAhead, prioExact, true, nil
			}
			var earlierCount int64
			for i := 0; i < hintIdx; i++ {
				earlierCount += sources[i].liveCount
			}
			isExact := earlierCount == 0 || isCanceled == nil
			return earlierCount + inSegAhead, isExact, true, nil
		}
		// Hinted segment didn't contain a live match (e.g., stale hint or
		// pre-mutation copy skipped by isCanceled); fall back to full scan.
		s.mu.Lock()
		if err := s.checkOpenLocked(); err != nil {
			s.mu.Unlock()
			return 0, false, false, err
		}
		sources, _ = s.snapshotFIFOPositionSourcesLocked(vshard, ptr, enqueueLSN, ColdLocHint{}, false)
		s.mu.Unlock()
	}

	// Fallback path: scan segments in lane order, skipping segments whose
	// maxEnqueueLSN < enqueueLSN using RAM metadata alone (0 disk I/O).
	var totalAhead int64
	allExact := true
	for idx, src := range sources {
		if err := ctx.Err(); err != nil {
			return 0, false, false, err
		}
		if enqueueLSN != 0 && src.maxEnqueueLSN != 0 && enqueueLSN > src.maxEnqueueLSN {
			totalAhead += src.liveCount
			if isCanceled != nil && src.liveCount > 0 {
				allExact = false
			}
			continue
		}
		targetIt, inSegAhead, nonCanceledTotal, ok, err := s.scanPosSegSource(src, itemIDHash, enqueueLSN, isCanceled)
		if err != nil {
			return 0, false, false, err
		}
		if ok {
			if src.lane == LanePriority {
				prioAhead, prioExact, err := s.computeLanePriorityAhead(ctx, sources, idx, targetIt, inSegAhead, isCanceled)
				if err != nil {
					return 0, false, false, err
				}
				return prioAhead, prioExact, true, nil
			}
			return totalAhead + inSegAhead, allExact, true, nil
		}
		totalAhead += nonCanceledTotal
	}
	return 0, false, false, nil
}
