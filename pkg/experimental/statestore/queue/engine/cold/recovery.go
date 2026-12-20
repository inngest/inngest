package coldqueue

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"sort"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
)

// Recover scans all qblk-*.dat files on disk, validates Page 0 + Page 1023 for
// sealed blocks, forward-scans and truncates torn tails on unsealed blocks (with
// fsyncgate re-dirty before Fdatasync), applies the latest valid 0x13 checkpoint
// per vshard (PopOffsets and WheelFastForwards), sorts chains by SeqNum, and
// restores BlockTable live accounting.
func (s *ODirectFIFOWheelStore) Recover(ctx context.Context) error {
	return s.recoverInternal(ctx, false)
}

func (s *ODirectFIFOWheelStore) recoverInternal(ctx context.Context, allowInstallMarker bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrStoreClosed
	}

	s.waitLifecycleQuiescentLocked()
	if s.closed {
		return ErrStoreClosed
	}

	if !allowInstallMarker {
		hasInstall, err := installmarker.Has(s.fs)
		if err != nil {
			return fmt.Errorf("coldqueue: check install marker during recovery: %w", err)
		}
		hasQuar, err := installmarker.HasNamed(s.fs, QuarantineMarkerFile)
		if err != nil {
			return fmt.Errorf("coldqueue: check quarantine marker during recovery: %w", err)
		}
		if hasInstall || hasQuar {
			s.needsCatchup = true
			return ErrNeedsCatchup
		}
	}

	s.inRecover = true
	defer func() {
		s.inRecover = false
		s.refreshPendingBlockWorkLocked()
		if s.recoverDone != nil {
			close(s.recoverDone)
			s.recoverDone = nil
		}
	}()

	s.closeAllHandles()
	s.resetInMemoryLocked()

	names, err := s.fs.List()
	if err != nil {
		return fmt.Errorf("coldqueue: list dir for recovery: %w", err)
	}

	type blkFile struct {
		id   uint32
		name string
	}
	var files []blkFile
	for _, name := range names {
		if id, ok := parseBlockFileName(name); ok {
			files = append(files, blkFile{id: id, name: name})
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].id < files[j].id })

	type recoveredCkptBlock struct {
		hdr        BlockHeader
		fileSize   int64
		hasFooter  bool
		footer     checkpointCommitFooter
		corruptErr error
	}
	ckptBlocksByVShard := make(map[VShardID][]*recoveredCkptBlock)
	var toRecycle []uint32
	var maxBlockID uint32
	var maxEpoch uint64

	for _, bf := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if bf.id > maxBlockID {
			maxBlockID = bf.id
		}

		h, err := s.acquireHandle(bf.id)
		if err != nil {
			return fmt.Errorf("coldqueue: open block %d during recovery: %w", bf.id, err)
		}
		fileSize, err := h.file.Size()
		if err != nil {
			s.releaseHandle(h)
			return fmt.Errorf("coldqueue: stat block %d during recovery: %w", bf.id, err)
		}

		if fileSize < PageSize {
			s.releaseHandle(h)
			s.blocks[bf.id] = &BlockMeta{
				BlockID: bf.id,
				State:   BlockStatePendingRecycle,
			}
			toRecycle = append(toRecycle, bf.id)
			continue
		}

		var page0 [PageSize]byte
		n, err := s.preadFull(h.file, page0[:], 0)
		s.bytesRead += int64(n)
		if err != nil {
			s.releaseHandle(h)
			return fmt.Errorf("coldqueue: read page 0 of block %d: %w", bf.id, err)
		}

		hdr, err := decodeBlockHeaderPage(page0[:])
		if err != nil {
			s.releaseHandle(h)
			if fileSize <= PageSize {
				// Aborted/torn allocation before any data page was ever written.
				s.blocks[bf.id] = &BlockMeta{
					BlockID: bf.id,
					State:   BlockStatePendingRecycle,
				}
				toRecycle = append(toRecycle, bf.id)
				continue
			}
			return fmt.Errorf("coldqueue: corrupt page 0 of block %d: %w", bf.id, err)
		}

		if hdr.BlockID != bf.id {
			s.releaseHandle(h)
			if fileSize <= PageSize {
				s.blocks[bf.id] = &BlockMeta{
					BlockID:    bf.id,
					BlockEpoch: hdr.BlockEpoch,
					State:      BlockStatePendingRecycle,
				}
				toRecycle = append(toRecycle, bf.id)
				continue
			}
			return fmt.Errorf("%w: block %d header BlockID=%d mismatch", ErrCorruptData, bf.id, hdr.BlockID)
		}

		if hdr.BlockEpoch > maxEpoch {
			maxEpoch = hdr.BlockEpoch
		}

		switch hdr.BlockType {
		case BlockTypeFree:
			s.releaseHandle(h)
			s.blocks[bf.id] = &BlockMeta{
				BlockID:    bf.id,
				BlockEpoch: hdr.BlockEpoch,
				BlockType:  BlockTypeFree,
				State:      BlockStateFree,
			}
			s.freeBlocks = append(s.freeBlocks, bf.id)

		case BlockTypeFIFODedicated, BlockTypeWheelBucket:
			recErr := s.recoverDedicatedBlockLocked(h, fileSize, page0[:], hdr, &toRecycle)
			s.releaseHandle(h)
			if recErr != nil {
				return recErr
			}

		case BlockTypeFIFOSharedSlab:
			recErr := s.recoverSharedSlabBlockLocked(h, fileSize, page0[:], hdr, &toRecycle)
			s.releaseHandle(h)
			if recErr != nil {
				return recErr
			}

		case BlockTypeCheckpointMeta:
			rb := &recoveredCkptBlock{
				hdr:      hdr,
				fileSize: fileSize,
			}
			if fileSize >= BlockSize {
				var page1023 [PageSize]byte
				n, rerr := s.preadFull(h.file, page1023[:], int64(SealFooterPageIdx)*PageSize)
				s.bytesRead += int64(n)
				if rerr != nil {
					s.releaseHandle(h)
					return fmt.Errorf("coldqueue: read checkpoint commit page %d: %w", hdr.BlockID, rerr)
				}
				if !isAllZero(page1023[:]) {
					cf, ferr := decodeCheckpointCommitPage(page1023[:], hdr.BlockEpoch)
					if ferr != nil {
						rb.corruptErr = fmt.Errorf("coldqueue: corrupt checkpoint commit footer on block %d: %w", hdr.BlockID, ferr)
					} else {
						rb.hasFooter = true
						rb.footer = cf
					}
				}
			}
			s.releaseHandle(h)
			ckptBlocksByVShard[hdr.VShardID] = append(ckptBlocksByVShard[hdr.VShardID], rb)

		default:
			s.releaseHandle(h)
			if fileSize <= PageSize {
				s.blocks[bf.id] = &BlockMeta{
					BlockID:    bf.id,
					BlockEpoch: hdr.BlockEpoch,
					State:      BlockStatePendingRecycle,
				}
				toRecycle = append(toRecycle, bf.id)
				continue
			}
			return fmt.Errorf("%w: unknown block type 0x%x on block %d", ErrCorruptData, hdr.BlockType, bf.id)
		}
	}

	s.nextBlockID = maxBlockID + 1
	if s.nextBlockID == 0 {
		s.nextBlockID = 1
	}
	s.nextBlockEpoch = maxEpoch + 1
	if s.nextBlockEpoch == 0 {
		s.nextBlockEpoch = 1
	}

	// Select highest SeqNum complete valid (single- or multi-block chained) 0x13
	// checkpoint per vshard; discard/recycle any incomplete higher SeqNum chains
	// (mid-crash) and any superseded lower SeqNum chains.
	var ckptVShards []VShardID
	for vs := range ckptBlocksByVShard {
		ckptVShards = append(ckptVShards, vs)
	}
	sort.Slice(ckptVShards, func(i, j int) bool { return ckptVShards[i] < ckptVShards[j] })

	for _, vshard := range ckptVShards {
		allBlocks := ckptBlocksByVShard[vshard]
		bySeq := make(map[uint64][]*recoveredCkptBlock)
		for _, rb := range allBlocks {
			bySeq[rb.hdr.SeqNum] = append(bySeq[rb.hdr.SeqNum], rb)
		}
		seqs := make([]uint64, 0, len(bySeq))
		for seq := range bySeq {
			seqs = append(seqs, seq)
		}
		sort.Slice(seqs, func(i, j int) bool { return seqs[i] > seqs[j] })

		var (
			won             bool
			winChain        []*recoveredCkptBlock
			winData         CheckpointData
			winSeq          uint64
			winTotalBytes   uint32
			firstCorruptErr error
		)

		for _, seq := range seqs {
			group := bySeq[seq]
			byID := make(map[uint32]*recoveredCkptBlock, len(group))
			var commitBlocks []*recoveredCkptBlock
			for _, rb := range group {
				byID[rb.hdr.BlockID] = rb
				if rb.corruptErr != nil && firstCorruptErr == nil {
					firstCorruptErr = rb.corruptErr
				}
				if rb.hasFooter {
					commitBlocks = append(commitBlocks, rb)
				}
			}
			if len(commitBlocks) == 0 {
				continue
			}
			sort.Slice(commitBlocks, func(i, j int) bool {
				return commitBlocks[i].hdr.BlockEpoch > commitBlocks[j].hdr.BlockEpoch
			})

			for _, finalBlk := range commitBlocks {
				cf := finalBlk.footer
				totalChunks := int(cf.TotalChunks)
				chain := make([]*recoveredCkptBlock, totalChunks)
				seen := make(map[uint32]bool, totalChunks)
				cur := finalBlk
				chainOK := true
				for c := totalChunks - 1; c >= 0; c-- {
					if cur == nil || seen[cur.hdr.BlockID] {
						chainOK = false
						break
					}
					seen[cur.hdr.BlockID] = true
					chain[c] = cur
					if c < totalChunks-1 && cur.fileSize < int64(PageSize)+int64(ckptChunkCapacity) {
						chainOK = false
						break
					}
					if c == 0 {
						if cur.hdr.PrevBlockID != NoPrevBlockID {
							chainOK = false
						}
					} else {
						cur = byID[cur.hdr.PrevBlockID]
					}
				}
				if !chainOK {
					continue
				}

				fullBuf := make([]byte, 0, int(cf.TotalBytes))
				readOK := true
				for c, blk := range chain {
					wantBytes := ckptChunkCapacity
					if c == totalChunks-1 {
						wantBytes = int(cf.TotalBytes) - c*ckptChunkCapacity
					}
					if wantBytes <= 0 || wantBytes > ckptChunkCapacity {
						readOK = false
						break
					}
					alignedLen := ((wantBytes + PageSize - 1) / PageSize) * PageSize
					if blk.fileSize < int64(PageSize)+int64(alignedLen) {
						readOK = false
						break
					}
					chHandle, aerr := s.acquireHandle(blk.hdr.BlockID)
					if aerr != nil {
						return fmt.Errorf("coldqueue: open checkpoint chunk block %d: %w", blk.hdr.BlockID, aerr)
					}
					chunkBuf := make([]byte, alignedLen)
					rn, rerr := s.preadFull(chHandle.file, chunkBuf, PageSize)
					s.releaseHandle(chHandle)
					s.bytesRead += int64(rn)
					if rerr != nil {
						return fmt.Errorf("coldqueue: read checkpoint payload on block %d: %w", blk.hdr.BlockID, rerr)
					}
					fullBuf = append(fullBuf, chunkBuf[:wantBytes]...)
				}
				if !readOK || len(fullBuf) != int(cf.TotalBytes) {
					continue
				}

				ckpt, derr := decodeCheckpointStream(fullBuf, seq, cf.PayloadCRC)
				if derr != nil {
					if firstCorruptErr == nil {
						firstCorruptErr = fmt.Errorf("coldqueue: corrupt checkpoint payload on block %d: %w", finalBlk.hdr.BlockID, derr)
					}
					continue
				}

				won = true
				winChain = chain
				winData = ckpt
				winSeq = seq
				winTotalBytes = cf.TotalBytes
				break
			}
			if won {
				break
			}
		}

		if !won {
			if firstCorruptErr != nil {
				return firstCorruptErr
			}
			for _, rb := range allBlocks {
				s.blocks[rb.hdr.BlockID] = &BlockMeta{
					BlockID:    rb.hdr.BlockID,
					BlockEpoch: rb.hdr.BlockEpoch,
					BlockType:  BlockTypeCheckpointMeta,
					State:      BlockStatePendingRecycle,
				}
				toRecycle = append(toRecycle, rb.hdr.BlockID)
			}
			continue
		}

		winSet := make(map[uint32]bool, len(winChain))
		chainIDs := make([]uint32, len(winChain))
		for c, blk := range winChain {
			winSet[blk.hdr.BlockID] = true
			chainIDs[c] = blk.hdr.BlockID
			validBytes := int64(ckptChunkCapacity)
			if c == len(winChain)-1 {
				validBytes = int64(winTotalBytes) - int64(c)*int64(ckptChunkCapacity)
			}
			s.blocks[blk.hdr.BlockID] = &BlockMeta{
				BlockID:       blk.hdr.BlockID,
				BlockEpoch:    blk.hdr.BlockEpoch,
				BlockType:     BlockTypeCheckpointMeta,
				State:         BlockStateSealed,
				VShard:        vshard,
				SeqNum:        winSeq,
				CreatedAtMS:   s.clock.NowMS(),
				ValidBytes:    validBytes,
				MaxEnqueueLSN: winData.CheckpointLSN,
			}
		}
		s.ckptBlocks[vshard] = chainIDs
		s.ckptData[vshard] = cloneCheckpointData(winData)
		s.ckptSeq[vshard] = winSeq
		s.ckptAllocSeq[vshard] = winSeq
		if winData.CheckpointLSN > s.maxPersistedLSN {
			s.maxPersistedLSN = winData.CheckpointLSN
		}

		for _, rb := range allBlocks {
			if winSet[rb.hdr.BlockID] {
				continue
			}
			s.blocks[rb.hdr.BlockID] = &BlockMeta{
				BlockID:    rb.hdr.BlockID,
				BlockEpoch: rb.hdr.BlockEpoch,
				BlockType:  BlockTypeCheckpointMeta,
				State:      BlockStatePendingRecycle,
			}
			toRecycle = append(toRecycle, rb.hdr.BlockID)
		}
	}

	// Apply RetiredSlots from latest valid 0x13 checkpoints BEFORE deduplicating
	// segments so an already-retired older 0x11 slot can never beat a newer live
	// slot in the same shared block.
	for _, vs := range ckptVShards {
		if s.closed {
			return ErrStoreClosed
		}
		if ckpt, ok := s.ckptData[vs]; ok {
			s.applyRecoveredRetiredSlotsLocked(ckpt)
		}
	}
	if s.closed {
		return ErrStoreClosed
	}

	// deduplicate segments that share an owner and a SeqNum.  keep the copy that
	// a checkpoint pop offset names, else the copy with the higher BlockEpoch and
	// then the higher slotIdx, and retire the other copy.
	s.dedupRecoveredSegsLocked()
	if s.closed {
		return ErrStoreClosed
	}

	// Apply latest valid 0x13 checkpoints (WheelFastForwards, WheelPopOffsets & PopOffsets).
	for _, vs := range ckptVShards {
		if s.closed {
			return ErrStoreClosed
		}
		if ckpt, ok := s.ckptData[vs]; ok {
			if err := s.applyRecoveredCheckpointLocked(vs, ckpt); err != nil {
				return err
			}
		}
	}
	if s.closed {
		return ErrStoreClosed
	}

	// Sort all FIFO & Wheel segment chains by SeqNum ascending and compute derived state.
	for _, st := range s.fifos {
		sort.Slice(st.segs, func(i, j int) bool {
			if st.segs[i].seqNum != st.segs[j].seqNum {
				return st.segs[i].seqNum < st.segs[j].seqNum
			}
			return st.segs[i].blockEpoch < st.segs[j].blockEpoch
		})
		var maxSeq uint64
		st.tier1Segs = 0
		for _, seg := range st.segs {
			if seg.seqNum > maxSeq {
				maxSeq = seg.seqNum
			}
			if seg.blockType == BlockTypeFIFOSharedSlab {
				st.tier1Segs++
			}
			if seg.maxEnqueueLSN > s.maxPersistedLSN {
				s.maxPersistedLSN = seg.maxEnqueueLSN
			}
		}
		if wm := s.popWatermarks[ptrLaneKey{vshard: st.vshard, ptr: st.ptr, lane: st.lane}]; wm > maxSeq {
			maxSeq = wm
		}
		st.nextSeqNum = maxSeq + 1
		st.tier2Bytes = computeFIFOTier2BytesLocked(st)
	}

	for _, wb := range s.wheel {
		sort.Slice(wb.segs, func(i, j int) bool {
			if wb.segs[i].seqNum != wb.segs[j].seqNum {
				return wb.segs[i].seqNum < wb.segs[j].seqNum
			}
			return wb.segs[i].blockEpoch < wb.segs[j].blockEpoch
		})
		var maxSeq uint64
		wb.tier1Segs = 0
		for _, seg := range wb.segs {
			if seg.seqNum > maxSeq {
				maxSeq = seg.seqNum
			}
			if seg.blockType == BlockTypeFIFOSharedSlab {
				wb.tier1Segs++
			}
			if seg.maxEnqueueLSN > s.maxPersistedLSN {
				s.maxPersistedLSN = seg.maxEnqueueLSN
			}
		}
		if wm := s.wheelSeqWatermarks[wheelBucketKey{vshard: wb.vshard, level: wb.level, bucketTimeSec: wb.bucketTimeSec}]; wm > maxSeq {
			maxSeq = wm
		}
		wb.nextSeqNum = maxSeq + 1
		wb.tier2Bytes = computeWheelTier2BytesLocked(wb)
	}

	// Physically recycle any aborted/empty/obsolete blocks collected above.
	for _, bid := range toRecycle {
		if s.closed {
			return ErrStoreClosed
		}
		if meta, ok := s.blocks[bid]; ok && meta.State == BlockStatePendingRecycle {
			s.recycleBlockLocked(meta)
		}
	}
	if s.closed {
		return ErrStoreClosed
	}

	// Prune any recovered watermarks whose target blocks have already been
	// physically recycled.
	wmVShards := make(map[VShardID]struct{})
	for k := range s.popWatermarks {
		wmVShards[k.vshard] = struct{}{}
	}
	for wk := range s.wheelSeqWatermarks {
		wmVShards[wk.vshard] = struct{}{}
	}
	for vs := range wmVShards {
		s.pruneWatermarksLocked(vs)
	}

	// Pin all recovered live data blocks to their vshard's recovered durable
	// checkpoint seq so subsequent crashes before the next checkpoint cannot
	// lose data through premature physical recycling.
	for _, meta := range s.blocks {
		if meta.BlockType == BlockTypeCheckpointMeta {
			continue
		}
		if meta.State == BlockStateActive || meta.State == BlockStateSealed {
			if seq := s.ckptSeq[meta.VShard]; seq > 0 {
				meta.CkptPinnedSeq = seq
			}
		}
	}

	s.rebuildWheelIndexLocked()

	return nil
}

func (s *ODirectFIFOWheelStore) resetInMemoryLocked() {
	s.releaseAllDedicatedBufsLocked()
	s.resetGen++
	s.blocks = make(map[uint32]*BlockMeta)
	s.freeBlocks = nil
	s.nextBlockID = 1
	s.nextBlockEpoch = 1
	s.fifos = make(map[ptrLaneKey]*ptrFIFOState)
	s.parkedPtrs = make(map[ptrKey]bool)
	s.popWatermarks = make(map[ptrLaneKey]uint64)
	s.popWatermarkBlockEpoch = make(map[ptrLaneKey]uint64)
	s.popWatermarkSharedEpoch = make(map[ptrLaneKey]uint64)
	s.wheel = make(map[wheelBucketKey]*wheelBucketState)
	s.wheelIndex = make(map[wheelLevelKey]*wheelSecTree)
	s.wheelSeqWatermarks = make(map[wheelBucketKey]uint64)
	s.wheelSeqWatermarkBlockEpoch = make(map[wheelBucketKey]uint64)
	s.activeSharedFIFO = make(map[sharedActiveKey]*sharedBlockWriter)
	s.activeSharedWheel = make(map[sharedActiveKey]*sharedBlockWriter)
	s.allocatingSharedFIFO = make(map[sharedActiveKey]chan struct{})
	s.allocatingSharedWheel = make(map[sharedActiveKey]chan struct{})
	s.stagingHead = nil
	s.stagingTail = nil
	s.stagingCount = 0
	s.dedicatedHead = nil
	s.dedicatedTail = nil
	s.allocatedDedicatedBufs = 0
	s.notifyDedicatedWaitLocked()
	s.ckptBlocks = make(map[VShardID][]uint32)
	s.ckptData = make(map[VShardID]CheckpointData)
	s.ckptSeq = make(map[VShardID]uint64)
	s.ckptAllocSeq = make(map[VShardID]uint64)
	s.wheelFastFwds = make(map[uint32]WheelFastForwardEntry)
	s.retiredSlots = make(map[retiredSlotKey]struct{})
	s.maxPersistedLSN = 0
	s.pins = make(map[uint64]*snapshotPin)
	s.pendingPins = make(map[uint64]*pendingSnapshotPin)
	s.refreshPendingBlockWorkLocked()
}

func (s *ODirectFIFOWheelStore) recoverDedicatedBlockLocked(
	h *openHandle,
	fileSize int64,
	page0 []byte,
	hdr BlockHeader,
	toRecycle *[]uint32,
) error {
	// Fast path: check Page 1023 Seal Footer when block is full-sized.
	// If Page 1023 is non-zero but fails CRC/epoch validation (e.g., torn Page-1023
	// write after data pages were already Fdatasynced), fall back to forward-scanning
	// Pages 1..1022 where every data page and item is individually CRC32C-verified.
	if fileSize >= BlockSize {
		var page1023 [PageSize]byte
		n, err := s.preadFull(h.file, page1023[:], int64(SealFooterPageIdx)*PageSize)
		s.bytesRead += int64(n)
		if err != nil {
			return fmt.Errorf("coldqueue: read seal footer of block %d: %w", hdr.BlockID, err)
		}
		if !isAllZero(page1023[:]) {
			if footer, err := decodeSealFooterPage(page1023[:], hdr.BlockEpoch); err == nil {
				s.registerRecoveredDedicatedLocked(hdr, footer.UsedPages, footer.TotalItemCount, int64(footer.TotalValidBytes),
					footer.MinAtMS, footer.MaxAtMS, footer.MinGroupTS, footer.MaxGroupTS,
					footer.MinEnqueueLSN, footer.MaxEnqueueLSN)
				return nil
			}
		}
	}

	// Unsealed block (or torn Page 1023 fallback): forward-scan Pages 1..1022, stopping
	// at first epoch/CRC mismatch or incomplete trailing record, then trim/truncate
	// any torn tail with fsyncgate re-dirty.
	maxPages := int((fileSize - PageSize) / PageSize)
	if maxPages > DataPagesPerBlock {
		maxPages = DataPagesPerBlock
	}

	var validPagesData [][]byte
	for p := uint16(1); int(p) <= maxPages; p++ {
		pageBuf := make([]byte, PageSize)
		n, err := s.preadFull(h.file, pageBuf, int64(p)*PageSize)
		s.bytesRead += int64(n)
		if err != nil || n < PageSize {
			break
		}
		if _, err := decodePageFrame(pageBuf, hdr.BlockEpoch, p); err != nil {
			break
		}
		validPagesData = append(validPagesData, pageBuf)
	}

	// Parse complete ColdItem records from validPagesData, keeping exact per-record
	// offsets so a torn multi-page record at the tail never leaves totalItems out
	// of sync with the committed pages on disk.
	var stream []byte
	pageEndStreamLen := make([]int, len(validPagesData))
	for i, pg := range validPagesData {
		validBytes := int(uint16(pg[16]) | uint16(pg[17])<<8)
		stream = append(stream, pg[PageFrameSize:PageFrameSize+validBytes]...)
		pageEndStreamLen[i] = len(stream)
	}

	type parsedRec struct {
		startOff int
		endOff   int
		item     ColdItem
	}
	var parsed []parsedRec
	off := 0
	lastCompleteOff := 0
	for off < len(stream) {
		it, n, err := decodeColdItem(stream[off:])
		if err != nil {
			break
		}
		parsed = append(parsed, parsedRec{startOff: off, endOff: off + n, item: it})
		off += n
		lastCompleteOff = off
	}

	// Locate the exact page containing the end of the last complete record, trim any
	// partial trailing multi-page record prefix from that page, and compute metadata
	// strictly from the committed items in pages 1..commitPages.
	commitPages := uint16(0)
	trimmedLastPage := false
	if lastCompleteOff > 0 {
		lastIdx := -1
		for i, endLen := range pageEndStreamLen {
			if lastCompleteOff <= endLen {
				lastIdx = i
				break
			}
		}
		if lastIdx >= 0 {
			commitPages = uint16(lastIdx + 1)
			pageStartOff := 0
			if lastIdx > 0 {
				pageStartOff = pageEndStreamLen[lastIdx-1]
			}
			oldValidBytes := pageEndStreamLen[lastIdx] - pageStartOff
			newValidBytes := lastCompleteOff - pageStartOff
			if newValidBytes < oldValidBytes {
				lastPg := validPagesData[lastIdx]
				clear(lastPg[PageFrameSize+newValidBytes:])
				firstRecOff := NoFirstRecOff
				var pageItems uint16
				pageMaxAtMS := int64(math.MinInt64)
				for _, pr := range parsed {
					if pr.startOff >= pageStartOff && pr.startOff < lastCompleteOff {
						if firstRecOff == NoFirstRecOff {
							firstRecOff = uint16(pr.startOff - pageStartOff)
						}
						pageItems++
						if pr.item.AtMS > pageMaxAtMS {
							pageMaxAtMS = pr.item.AtMS
						}
					}
				}
				encodePageFrame(lastPg, PageFrame{
					BlockEpoch:  hdr.BlockEpoch,
					PageIdx:     commitPages,
					FirstRecOff: firstRecOff,
					ValidBytes:  uint16(newValidBytes),
					ItemCount:   pageItems,
					MaxAtMS:     pageMaxAtMS,
				})
				trimmedLastPage = true
			}
		}
	}

	var totalItems uint32
	var totalValidBytes int64
	minAtMS := EmptyWatermarkMS
	maxAtMS := int64(math.MinInt64)
	minGroupTS := int64(math.MaxInt64)
	maxGroupTS := int64(0)
	minLSN := uint64(math.MaxUint64)
	var maxLSN uint64

	if commitPages > 0 {
		for _, pr := range parsed {
			if pr.endOff > lastCompleteOff {
				break
			}
			it := pr.item
			totalItems++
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
		totalValidBytes = int64(lastCompleteOff)
	}

	cleanSize := int64(commitPages+1) * PageSize
	if fileSize > cleanSize || trimmedLastPage {
		if fileSize > cleanSize {
			if err := s.io.Truncate(h.file, cleanSize); err != nil {
				return fmt.Errorf("coldqueue: truncate torn tail on block %d: %w", hdr.BlockID, err)
			}
		}
		// Fsyncgate safety: write/re-dirty the last valid page (or Page 0) before Fdatasync.
		if commitPages >= 1 {
			if err := s.pwriteFull(h.file, validPagesData[commitPages-1], int64(commitPages)*PageSize); err != nil {
				return err
			}
			s.bytesWritten += PageSize
		} else {
			if err := s.pwriteFull(h.file, page0, 0); err != nil {
				return err
			}
			s.bytesWritten += PageSize
		}
		if err := s.io.Fdatasync(h.file); err != nil {
			return err
		}
	}

	if totalItems == 0 || commitPages == 0 {
		s.blocks[hdr.BlockID] = &BlockMeta{
			BlockID:    hdr.BlockID,
			BlockEpoch: hdr.BlockEpoch,
			BlockType:  hdr.BlockType,
			State:      BlockStatePendingRecycle,
		}
		*toRecycle = append(*toRecycle, hdr.BlockID)
		return nil
	}

	s.registerRecoveredDedicatedLocked(hdr, commitPages, totalItems, totalValidBytes,
		minAtMS, maxAtMS, minGroupTS, maxGroupTS, minLSN, maxLSN)
	return nil
}

func (s *ODirectFIFOWheelStore) registerRecoveredDedicatedLocked(
	hdr BlockHeader,
	usedPages uint16,
	totalItems uint32,
	validBytes int64,
	minAtMS, maxAtMS int64,
	minGroupTS, maxGroupTS int64,
	minLSN, maxLSN uint64,
) {
	ownerKind := SlotOwnerFIFO
	if hdr.BlockType == BlockTypeWheelBucket {
		ownerKind = SlotOwnerWheel
	}
	seg := &coldSegRef{
		blockID:         hdr.BlockID,
		blockEpoch:      hdr.BlockEpoch,
		blockType:       hdr.BlockType,
		seqNum:          hdr.SeqNum,
		vshard:          hdr.VShardID,
		ownerKind:       ownerKind,
		ptr:             hdr.PointerHash,
		lane:            hdr.LaneID,
		wheelLevel:      hdr.WheelLevel,
		bucketTimeSec:   hdr.BucketTimeSec,
		minAtMS:         minAtMS,
		maxAtMS:         maxAtMS,
		minGroupTS:      minGroupTS,
		maxGroupTS:      maxGroupTS,
		minEnqueueLSN:   minLSN,
		maxEnqueueLSN:   maxLSN,
		scrubBarrierLSN: hdr.ScrubBarrierLSN,
		totalItems:      totalItems,
		validBytes:      validBytes,
		usedPages:       usedPages,
		sealed:          true,
		live:            true,
	}
	meta := &BlockMeta{
		BlockID:         hdr.BlockID,
		BlockEpoch:      hdr.BlockEpoch,
		BlockType:       hdr.BlockType,
		State:           BlockStateSealed,
		VShard:          hdr.VShardID,
		PointerHash:     hdr.PointerHash,
		Lane:            hdr.LaneID,
		Flags:           hdr.Flags,
		WheelLevel:      hdr.WheelLevel,
		BucketTimeSec:   hdr.BucketTimeSec,
		SeqNum:          hdr.SeqNum,
		CreatedAtMS:     s.clock.NowMS(),
		MinAtMS:         minAtMS,
		MaxAtMS:         maxAtMS,
		MinGroupTS:      minGroupTS,
		MaxGroupTS:      maxGroupTS,
		MinEnqueueLSN:   minLSN,
		MaxEnqueueLSN:   maxLSN,
		ScrubBarrierLSN: hdr.ScrubBarrierLSN,
		TotalItems:      int32(totalItems),
		LiveItems:       int32(totalItems),
		ValidBytes:      validBytes,
		UsedPages:       usedPages,
		Seg:             seg,
	}
	s.blocks[hdr.BlockID] = meta

	if ownerKind == SlotOwnerFIFO {
		st := s.getOrCreateFIFOLocked(hdr.VShardID, hdr.PointerHash, hdr.LaneID, false)
		st.segs = append(st.segs, seg)
	} else {
		wb := s.getOrCreateWheelBucketLocked(hdr.VShardID, hdr.WheelLevel, hdr.BucketTimeSec)
		wb.segs = append(wb.segs, seg)
		if seg.blockEpoch > wb.maxSegEpoch {
			wb.maxSegEpoch = seg.blockEpoch
		}
	}
}

func (s *ODirectFIFOWheelStore) recoverSharedSlabBlockLocked(
	h *openHandle,
	fileSize int64,
	page0 []byte,
	hdr BlockHeader,
	toRecycle *[]uint32,
) error {
	parked := (hdr.Flags & BlockFlagParked) != 0

	// Fast path: sealed 0x11 block with Pages 1022..1023 Slot Directory.
	// If the Slot Directory is non-zero but fails CRC/epoch validation (e.g., torn
	// write after slots were already Fdatasynced), fall back to forward-scanning
	// Slots 0..61 where every slot and item is individually CRC32C-verified.
	if fileSize >= BlockSize {
		var slotDirBuf [SlotDirSize]byte
		n, err := s.preadFull(h.file, slotDirBuf[:], int64(SlotDirStartPageIdx)*PageSize)
		s.bytesRead += int64(n)
		if err != nil {
			return fmt.Errorf("coldqueue: read slot dir of block %d: %w", hdr.BlockID, err)
		}
		if !isAllZero(slotDirBuf[:]) {
			if _, entries, err := decodeSlotDirPage(slotDirBuf[:], hdr.BlockEpoch); err == nil {
				if len(entries) == 0 {
					s.blocks[hdr.BlockID] = &BlockMeta{
						BlockID:    hdr.BlockID,
						BlockEpoch: hdr.BlockEpoch,
						BlockType:  BlockTypeFIFOSharedSlab,
						State:      BlockStatePendingRecycle,
					}
					*toRecycle = append(*toRecycle, hdr.BlockID)
					return nil
				}
				meta := &BlockMeta{
					BlockID:       hdr.BlockID,
					BlockEpoch:    hdr.BlockEpoch,
					BlockType:     BlockTypeFIFOSharedSlab,
					State:         BlockStateSealed,
					VShard:        hdr.VShardID,
					Flags:         hdr.Flags,
					CreatedAtMS:   s.clock.NowMS(),
					MinAtMS:       EmptyWatermarkMS,
					MaxAtMS:       math.MinInt64,
					MinGroupTS:    math.MaxInt64,
					MaxGroupTS:    0,
					MinEnqueueLSN: math.MaxUint64,
				}
				for i, e := range entries {
					minLSN := e.MaxEnqueueLSN - uint64(e.LSNSpan)
					if e.LSNSpan == slotDirLSNSpanMax {
						// Fallback: read slot header for exact MinEnqueueLSN when LSN span >= 2^32.
						var slotPage [PageSize]byte
						slotOff := int64(PageSize) + int64(i)*SharedSlotSize
						if rn, rerr := s.preadFull(h.file, slotPage[:], slotOff); rerr == nil && rn == PageSize {
							s.bytesRead += int64(rn)
							minLSN = binary.LittleEndian.Uint64(slotPage[slotHeaderMinEnqueueLSNOff : slotHeaderMinEnqueueLSNOff+8])
						}
					}
					s.attachRecoveredSharedSlotLocked(meta, uint16(i), parked, e.OwnerKind, e.LaneOrLevel, e.VShard,
						e.PointerHash, e.BucketTimeSec, e.SeqNum, e.MinAtMS, e.MaxAtMS, e.MinGroupTS, e.MaxGroupTS,
						minLSN, e.MaxEnqueueLSN, e.ScrubBarrierLSN, uint32(e.ItemCount), int64(e.ValidBytes))
				}
				s.blocks[hdr.BlockID] = meta
				return nil
			}
		}
	}

	// Unsealed 0x11 block: forward-scan 64 KiB slots stopping at first epoch/CRC mismatch.
	maxSlots := int((fileSize - PageSize) / SharedSlotSize)
	if maxSlots > SharedSlotsPerBlock {
		maxSlots = SharedSlotsPerBlock
	}

	var validHdrs []SharedSlotHeader
	var lastSlotFirstPage []byte
	for slotIdx := 0; slotIdx < maxSlots; slotIdx++ {
		slotBuf := make([]byte, SharedSlotSize)
		slotOff := int64(PageSize) + int64(slotIdx)*SharedSlotSize
		n, err := s.preadFull(h.file, slotBuf, slotOff)
		s.bytesRead += int64(n)
		if err != nil || n < SharedSlotSize {
			break
		}
		sh, err := decodeSharedSlotHeader(slotBuf, hdr.BlockEpoch, uint16(slotIdx))
		if err != nil {
			break
		}
		if _, err := decodeColdItemStream(slotBuf[SlotHeaderSize : SlotHeaderSize+int(sh.ValidBytes)]); err != nil {
			break
		}
		validHdrs = append(validHdrs, sh)
		lastSlotFirstPage = append([]byte(nil), slotBuf[:PageSize]...)
	}

	cleanSize := int64(PageSize) + int64(len(validHdrs))*SharedSlotSize
	if fileSize > cleanSize {
		if err := s.io.Truncate(h.file, cleanSize); err != nil {
			return fmt.Errorf("coldqueue: truncate torn shared block %d: %w", hdr.BlockID, err)
		}
		if len(validHdrs) > 0 {
			lastSlotOff := int64(PageSize) + int64(len(validHdrs)-1)*SharedSlotSize
			if err := s.pwriteFull(h.file, lastSlotFirstPage, lastSlotOff); err != nil {
				return err
			}
			s.bytesWritten += PageSize
		} else {
			if err := s.pwriteFull(h.file, page0, 0); err != nil {
				return err
			}
			s.bytesWritten += PageSize
		}
		if err := s.io.Fdatasync(h.file); err != nil {
			return err
		}
	}

	if len(validHdrs) == 0 {
		s.blocks[hdr.BlockID] = &BlockMeta{
			BlockID:    hdr.BlockID,
			BlockEpoch: hdr.BlockEpoch,
			BlockType:  BlockTypeFIFOSharedSlab,
			State:      BlockStatePendingRecycle,
		}
		*toRecycle = append(*toRecycle, hdr.BlockID)
		return nil
	}

	meta := &BlockMeta{
		BlockID:       hdr.BlockID,
		BlockEpoch:    hdr.BlockEpoch,
		BlockType:     BlockTypeFIFOSharedSlab,
		State:         BlockStateSealed, // closed to new appends on recovery
		VShard:        hdr.VShardID,
		Flags:         hdr.Flags,
		CreatedAtMS:   s.clock.NowMS(),
		MinAtMS:       EmptyWatermarkMS,
		MaxAtMS:       math.MinInt64,
		MinGroupTS:    math.MaxInt64,
		MaxGroupTS:    0,
		MinEnqueueLSN: math.MaxUint64,
	}
	for i, sh := range validHdrs {
		s.attachRecoveredSharedSlotLocked(meta, uint16(i), parked, sh.OwnerKind, sh.LaneOrLevel, sh.VShard,
			sh.PointerHash, sh.BucketTimeSec, sh.SeqNum, sh.MinAtMS, sh.MaxAtMS, sh.MinGroupTS, sh.MaxGroupTS,
			sh.MinEnqueueLSN, sh.MaxEnqueueLSN, sh.ScrubBarrierLSN, sh.ItemCount, int64(sh.ValidBytes))
	}
	s.blocks[hdr.BlockID] = meta
	return nil
}

func (s *ODirectFIFOWheelStore) attachRecoveredSharedSlotLocked(
	meta *BlockMeta,
	slotIdx uint16,
	parked bool,
	ownerKind uint8,
	laneOrLevel uint8,
	vshard VShardID,
	ptr PointerHash,
	bucketTimeSec int64,
	seqNum uint64,
	minAtMS, maxAtMS int64,
	minGroupTS, maxGroupTS int64,
	minLSN, maxLSN, scrubBarrierLSN uint64,
	itemCount uint32,
	validBytes int64,
) {
	seg := &coldSegRef{
		blockID:         meta.BlockID,
		blockEpoch:      meta.BlockEpoch,
		blockType:       BlockTypeFIFOSharedSlab,
		slotIdx:         slotIdx,
		seqNum:          seqNum,
		vshard:          vshard,
		ownerKind:       ownerKind,
		parked:          parked,
		minAtMS:         minAtMS,
		maxAtMS:         maxAtMS,
		minGroupTS:      minGroupTS,
		maxGroupTS:      maxGroupTS,
		minEnqueueLSN:   minLSN,
		maxEnqueueLSN:   maxLSN,
		scrubBarrierLSN: scrubBarrierLSN,
		totalItems:      itemCount,
		validBytes:      validBytes,
		sealed:          true,
		live:            true,
	}
	if ownerKind == SlotOwnerFIFO {
		meta.SharedOwnerKind |= sharedKindFIFO
		seg.ptr = ptr
		seg.lane = LaneID(laneOrLevel)
		st := s.getOrCreateFIFOLocked(vshard, seg.ptr, seg.lane, parked)
		st.segs = append(st.segs, seg)
	} else {
		meta.SharedOwnerKind |= sharedKindWheel
		seg.wheelLevel = laneOrLevel
		seg.bucketTimeSec = bucketTimeSec
		wb := s.getOrCreateWheelBucketLocked(vshard, seg.wheelLevel, seg.bucketTimeSec)
		wb.segs = append(wb.segs, seg)
		if seg.blockEpoch > wb.maxSegEpoch {
			wb.maxSegEpoch = seg.blockEpoch
		}
	}

	meta.Slots[slotIdx] = seg
	meta.TotalSlots++
	meta.LiveSlots++
	meta.TotalItems += int32(itemCount)
	meta.LiveItems += int32(itemCount)
	meta.ValidBytes += validBytes
	if minAtMS < meta.MinAtMS {
		meta.MinAtMS = minAtMS
	}
	if maxAtMS > meta.MaxAtMS {
		meta.MaxAtMS = maxAtMS
	}
	if minGroupTS < meta.MinGroupTS {
		meta.MinGroupTS = minGroupTS
	}
	if maxGroupTS > meta.MaxGroupTS {
		meta.MaxGroupTS = maxGroupTS
	}
	if minLSN < meta.MinEnqueueLSN {
		meta.MinEnqueueLSN = minLSN
	}
	if maxLSN > meta.MaxEnqueueLSN {
		meta.MaxEnqueueLSN = maxLSN
	}
}

func segIsNewer(cand, cur *coldSegRef) bool {
	if cand.blockEpoch != cur.blockEpoch {
		return cand.blockEpoch > cur.blockEpoch
	}
	return cand.slotIdx > cur.slotIdx
}

// checkpointNamesSegLocked reports whether a pop offset in the latest 0x13
// checkpoint for seg's vshard names this exact copy of seg.  the consumed index
// in that pop offset counts items of this copy only, so another copy of the
// same SeqNum cannot use it.
func (s *ODirectFIFOWheelStore) checkpointNamesSegLocked(seg *coldSegRef) bool {
	if seg.ownerKind == SlotOwnerWheel {
		for _, wpo := range s.ckptData[seg.vshard].WheelPopOffsets {
			if wpo.BlockID == seg.blockID &&
				wpo.BlockEpoch != 0 &&
				wpo.BlockEpoch == seg.blockEpoch &&
				wpo.SlotIdx == seg.slotIdx {
				return true
			}
		}
		return false
	}
	if seg.ownerKind != SlotOwnerFIFO {
		return false
	}
	pos := s.ckptData[seg.vshard].PopOffsets
	i := sort.Search(len(pos), func(i int) bool {
		po := pos[i]
		if po.VShard != seg.vshard {
			return po.VShard > seg.vshard
		}
		if c := po.PointerHash.Compare(seg.ptr); c != 0 {
			return c > 0
		}
		if po.Lane != seg.lane {
			return po.Lane > seg.lane
		}
		return po.SeqNum >= seg.seqNum
	})
	for ; i < len(pos); i++ {
		po := pos[i]
		if po.VShard != seg.vshard || po.PointerHash != seg.ptr || po.Lane != seg.lane || po.SeqNum != seg.seqNum {
			return false
		}
		if po.ConsumedIdx != math.MaxUint32 && po.BlockID == seg.blockID && po.BlockEpoch == seg.blockEpoch && po.SlotIdx == seg.slotIdx {
			return true
		}
	}
	return false
}

func (s *ODirectFIFOWheelStore) checkpointCutIncludesSegLocked(seg *coldSegRef) bool {
	if seg == nil {
		return false
	}
	ckpt, ok := s.ckptData[seg.vshard]
	if !ok {
		return false
	}
	cuts := ckpt.LiveBlockCuts
	i := sort.Search(len(cuts), func(i int) bool {
		if cuts[i].BlockID != seg.blockID {
			return cuts[i].BlockID > seg.blockID
		}
		return cuts[i].BlockEpoch >= seg.blockEpoch
	})
	if i >= len(cuts) || cuts[i].BlockID != seg.blockID || cuts[i].BlockEpoch != seg.blockEpoch {
		return false
	}
	if cuts[i].ValidLimit == 0 {
		return false
	}
	if seg.blockType == BlockTypeFIFOSharedSlab {
		return seg.slotIdx < cuts[i].ValidLimit
	}
	return true
}

// keepRecoveredSegCandLocked reports whether cand should beat cur when
// deduplicating recovered segments that represent the same logical segment.
// A copy included in the winning checkpoint's LiveBlockCuts (or named by a
// checkpoint PopOffset/WheelPopOffset) is the exact copy the checkpoint
// counted. A newer copy comes from a DefragStep after that checkpoint, and
// keeping it loses items it dropped or shifts consumedIdx onto the wrong items.
func (s *ODirectFIFOWheelStore) keepRecoveredSegCandLocked(cand, cur *coldSegRef) bool {
	candInCut := s.checkpointCutIncludesSegLocked(cand)
	if candInCut != s.checkpointCutIncludesSegLocked(cur) {
		return candInCut
	}
	candNamed := s.checkpointNamesSegLocked(cand)
	if candNamed != s.checkpointNamesSegLocked(cur) {
		return candNamed
	}
	return segIsNewer(cand, cur)
}

func (s *ODirectFIFOWheelStore) dedupRecoveredSegsLocked() {
	var allLosers []*coldSegRef

	for _, st := range s.fifos {
		bySeq := make(map[uint64]*coldSegRef, len(st.segs))
		for _, seg := range st.segs {
			if !seg.live {
				continue
			}
			if prev, exists := bySeq[seg.seqNum]; exists {
				if s.keepRecoveredSegCandLocked(seg, prev) {
					allLosers = append(allLosers, prev)
					bySeq[seg.seqNum] = seg
				} else {
					allLosers = append(allLosers, seg)
				}
			} else {
				bySeq[seg.seqNum] = seg
			}
		}
	}

	for _, wb := range s.wheel {
		bySeq := make(map[uint64]*coldSegRef, len(wb.segs))
		for _, seg := range wb.segs {
			if !seg.live {
				continue
			}
			if prev, exists := bySeq[seg.seqNum]; exists {
				if s.keepRecoveredSegCandLocked(seg, prev) {
					allLosers = append(allLosers, prev)
					bySeq[seg.seqNum] = seg
				} else {
					allLosers = append(allLosers, seg)
				}
			} else {
				bySeq[seg.seqNum] = seg
			}
		}
	}

	// Retire losers outside map iteration because retireSegImmediateLocked may
	// release s.mu while recycling a block on disk.
	for _, loser := range allLosers {
		if s.closed {
			return
		}
		s.retireSegImmediateLocked(loser)
	}
}

func segIsCompactedSubset(cand, orig *coldSegRef) bool {
	if cand == nil || orig == nil || cand == orig {
		return false
	}
	if cand.blockEpoch <= orig.blockEpoch {
		return false
	}
	if orig.consumedIdx >= orig.totalItems {
		return false
	}
	origLive := orig.totalItems - orig.consumedIdx
	if cand.totalItems == 0 || cand.totalItems > origLive {
		return false
	}
	if cand.minAtMS < orig.minAtMS || cand.maxAtMS > orig.maxAtMS {
		return false
	}
	if cand.minGroupTS < orig.minGroupTS || cand.maxGroupTS > orig.maxGroupTS {
		return false
	}
	if cand.minEnqueueLSN < orig.minEnqueueLSN || cand.maxEnqueueLSN > orig.maxEnqueueLSN {
		return false
	}
	return true
}

func coldItemEqual(a, b *ColdItem) bool {
	return a.ItemIDHash == b.ItemIDHash &&
		a.GroupID == b.GroupID &&
		a.PointerHash == b.PointerHash &&
		a.AtMS == b.AtMS &&
		a.EnqueueLSN == b.EnqueueLSN &&
		a.LastMutLSN == b.LastMutLSN &&
		a.Flags == b.Flags &&
		a.Attempt == b.Attempt &&
		a.ScavengeCount == b.ScavengeCount &&
		a.ProvisionalExpiries == b.ProvisionalExpiries &&
		bytes.Equal(a.ItemID, b.ItemID) &&
		bytes.Equal(a.ConstraintKeys, b.ConstraintKeys) &&
		bytes.Equal(a.Payload, b.Payload)
}

func coldItemsSubsequence(sub, full []ColdItem) bool {
	if len(sub) == 0 || len(sub) > len(full) {
		return false
	}
	j := 0
	for i := 0; i < len(full) && j < len(sub); i++ {
		if coldItemEqual(&sub[j], &full[i]) {
			j++
		}
	}
	return j == len(sub)
}

// dedupFastForwardedWheelSegsLocked deduplicates fast-forwarded 0x12 wheel
// blocks against higher-BlockEpoch defrag replacements already residing in
// their destination wheel bucket. On disk, a fast-forwarded 0x12 block still
// carries its original source bucket and SeqNum on Page 0, so the pre-checkpoint
// dedupRecoveredSegsLocked pass could not pair it with a post-checkpoint defrag
// replacement written directly into the destination bucket.
func (s *ODirectFIFOWheelStore) dedupFastForwardedWheelSegsLocked(fastForwarded []*coldSegRef) error {
	if len(fastForwarded) == 0 {
		return nil
	}
	var allLosers []*coldSegRef
	loserSet := make(map[*coldSegRef]struct{})
	addLoser := func(seg *coldSegRef) {
		if _, exists := loserSet[seg]; !exists {
			loserSet[seg] = struct{}{}
			allLosers = append(allLosers, seg)
		}
	}

	for _, orig := range fastForwarded {
		if s.closed {
			return ErrStoreClosed
		}
		if orig == nil || !orig.live {
			continue
		}
		if _, isLoser := loserSet[orig]; isLoser {
			continue
		}
		wb := s.wheel[wheelBucketKey{vshard: orig.vshard, level: orig.wheelLevel, bucketTimeSec: orig.bucketTimeSec}]
		if wb == nil || len(wb.segs) <= 1 {
			continue
		}
		origInCut := s.checkpointCutIncludesSegLocked(orig)
		var cands []*coldSegRef
		for _, cand := range wb.segs {
			if cand == nil || cand == orig || !cand.live {
				continue
			}
			if _, isLoser := loserSet[cand]; isLoser {
				continue
			}
			// Two segments both present in the winning checkpoint's LiveBlockCuts
			// existed concurrently at that checkpoint and are never defrag duplicates.
			if origInCut && s.checkpointCutIncludesSegLocked(cand) {
				continue
			}
			if segIsCompactedSubset(cand, orig) {
				cands = append(cands, cand)
			}
		}
		if len(cands) == 0 {
			continue
		}
		origItems, nRead, err := s.readDiskSegmentItems(orig.blockID, orig.blockEpoch, orig.blockType, orig.slotIdx, orig.usedPages)
		s.bytesRead += nRead
		if err != nil {
			return fmt.Errorf("coldqueue: read fast-forwarded wheel block %d for dedup: %w", orig.blockID, err)
		}
		var origLive []ColdItem
		if int(orig.consumedIdx) < len(origItems) {
			origLive = origItems[orig.consumedIdx:]
		}
		if len(origLive) == 0 {
			continue
		}

		winner := orig
		for _, cand := range cands {
			if s.closed {
				return ErrStoreClosed
			}
			candItems, cnRead, err := s.readDiskSegmentItems(cand.blockID, cand.blockEpoch, cand.blockType, cand.slotIdx, cand.usedPages)
			s.bytesRead += cnRead
			if err != nil {
				return fmt.Errorf("coldqueue: read candidate wheel segment block %d for dedup: %w", cand.blockID, err)
			}
			if !coldItemsSubsequence(candItems, origLive) {
				continue
			}
			if s.keepRecoveredSegCandLocked(cand, winner) {
				addLoser(winner)
				winner = cand
			} else {
				addLoser(cand)
			}
		}
	}

	for _, loser := range allLosers {
		if s.closed {
			return ErrStoreClosed
		}
		s.retireSegImmediateLocked(loser)
	}
	return nil
}

func (s *ODirectFIFOWheelStore) applyRecoveredRetiredSlotsLocked(ckpt CheckpointData) {
	// Retire any mid-chain dropped/canceled/defragged/deferred 0x11 slots inside
	// still-live shared blocks so they never resurrect or shadow newer slots.
	for _, rs := range ckpt.RetiredSlots {
		if s.closed {
			return
		}
		meta, ok := s.blocks[rs.BlockID]
		if !ok || meta.BlockType != BlockTypeFIFOSharedSlab || meta.BlockEpoch != rs.BlockEpoch {
			continue
		}
		if int(rs.SlotIdx) >= SharedSlotsPerBlock {
			continue
		}
		s.recordRetiredSlotLocked(rs.BlockID, rs.BlockEpoch, rs.SlotIdx)
		if seg := meta.Slots[rs.SlotIdx]; seg != nil && seg.live {
			s.retireSegImmediateLocked(seg)
		}
	}
}

func (s *ODirectFIFOWheelStore) applyRecoveredCheckpointLocked(vshard VShardID, ckpt CheckpointData) error {
	// 1. Apply WheelFastForwards (relocate 0x12 blocks without touching Page 0).
	var fastForwarded []*coldSegRef
	for _, ff := range ckpt.WheelFastForwards {
		meta, ok := s.blocks[ff.BlockID]
		if !ok || meta.BlockType != BlockTypeWheelBucket || meta.BlockEpoch != ff.BlockEpoch || meta.Seg == nil || !meta.Seg.live {
			continue
		}
		seg := meta.Seg
		if seg.wheelLevel != ff.WheelLevel || seg.bucketTimeSec != ff.BucketTimeSec {
			s.unlinkSegLocked(seg)
			seg.wheelLevel = ff.WheelLevel
			seg.bucketTimeSec = ff.BucketTimeSec
			meta.WheelLevel = ff.WheelLevel
			meta.BucketTimeSec = ff.BucketTimeSec
			dstWB := s.getOrCreateWheelBucketLocked(ff.VShard, ff.WheelLevel, ff.BucketTimeSec)
			dstWB.segs = append(dstWB.segs, seg)
			if seg.blockEpoch > dstWB.maxSegEpoch {
				dstWB.maxSegEpoch = seg.blockEpoch
			}
			fastForwarded = append(fastForwarded, seg)
		}
		s.wheelFastFwds[ff.BlockID] = ff
	}

	// 2. Apply WheelPopOffsets (restore partially-consumed wheel segment offsets
	//    after WheelFastForwards so relocated 0x12 blocks match their current bucket).
	for _, wpo := range ckpt.WheelPopOffsets {
		if s.closed {
			return ErrStoreClosed
		}
		wb := s.wheel[wheelBucketKey{vshard: vshard, level: wpo.Level, bucketTimeSec: wpo.BucketTimeSec}]
		if wb == nil {
			continue
		}
		var matchedSeg *coldSegRef
		for _, seg := range wb.segs {
			if !seg.live {
				continue
			}
			if seg.blockID == wpo.BlockID &&
				seg.slotIdx == wpo.SlotIdx &&
				wpo.BlockEpoch != 0 &&
				seg.blockEpoch == wpo.BlockEpoch {
				matchedSeg = seg
				break
			}
		}
		if matchedSeg == nil {
			continue
		}
		consumed := wpo.ConsumedIdx
		if consumed > matchedSeg.totalItems {
			consumed = matchedSeg.totalItems
		}
		if consumed >= matchedSeg.totalItems {
			s.retireSegImmediateLocked(matchedSeg)
			continue
		}
		if consumed > matchedSeg.consumedIdx {
			delta := consumed - matchedSeg.consumedIdx
			matchedSeg.consumedIdx = consumed
			if meta, ok := s.blocks[matchedSeg.blockID]; ok {
				meta.decLiveItemsLocked(int32(delta))
				s.clampBlockLiveItemsLocked(meta)
			}
		}
	}

	// 2b. Deduplicate fast-forwarded 0x12 wheel blocks against any higher-epoch
	//     defrag replacements now sharing their destination wheel bucket.
	if err := s.dedupFastForwardedWheelSegsLocked(fastForwarded); err != nil {
		return err
	}

	// Precompute recovered data-block epoch bounds per vshard so obsolete
	// checkpoint watermarks (from already-recycled epochs) never suppress newer
	// post-prune segments or linger indefinitely in RAM.
	minDataEpoch := make(map[VShardID]uint64)
	maxDataEpoch := make(map[VShardID]uint64)
	for _, m := range s.blocks {
		if m.State == BlockStateFree || m.BlockType == BlockTypeCheckpointMeta || m.BlockType == BlockTypeFree || m.BlockEpoch == 0 {
			continue
		}
		if cur := minDataEpoch[m.VShard]; cur == 0 || m.BlockEpoch < cur {
			minDataEpoch[m.VShard] = m.BlockEpoch
		}
		if m.BlockEpoch > maxDataEpoch[m.VShard] {
			maxDataEpoch[m.VShard] = m.BlockEpoch
		}
	}

	// 3. Apply PopOffsets (advance consumedIdx and retire already-drained earlier segments).
	var partialFIFOSegs []*coldSegRef
	partialFIFOSet := make(map[*coldSegRef]struct{})
	for _, po := range ckpt.PopOffsets {
		k := ptrLaneKey{vshard: po.VShard, ptr: po.PointerHash, lane: po.Lane}
		if po.ConsumedIdx == math.MaxUint32 {
			minEp := minDataEpoch[po.VShard]
			if minEp > 0 && (po.BlockEpoch == 0 || minEp <= po.BlockEpoch) {
				if po.SeqNum > s.popWatermarks[k] {
					s.popWatermarks[k] = po.SeqNum
				}
				ep := po.BlockEpoch
				if ep == 0 {
					ep = maxDataEpoch[po.VShard]
				}
				if ep > s.popWatermarkBlockEpoch[k] {
					s.popWatermarkBlockEpoch[k] = ep
				}
				if ep > s.popWatermarkSharedEpoch[k] {
					s.popWatermarkSharedEpoch[k] = ep
				}
			}
		} else if po.Lane == LaneNormal && po.SeqNum > 1 {
			if po.SeqNum-1 > s.popWatermarks[k] {
				s.popWatermarks[k] = po.SeqNum - 1
			}
			ep := maxDataEpoch[po.VShard]
			if po.BlockEpoch > ep {
				ep = po.BlockEpoch
			}
			if ep > s.popWatermarkBlockEpoch[k] {
				s.popWatermarkBlockEpoch[k] = ep
			}
			if ep > s.popWatermarkSharedEpoch[k] {
				s.popWatermarkSharedEpoch[k] = ep
			}
		}

		st := s.fifos[k]
		if st == nil {
			continue
		}
		segsCopy := append([]*coldSegRef(nil), st.segs...)
		for _, seg := range segsCopy {
			if s.closed {
				return ErrStoreClosed
			}
			if !seg.live {
				continue
			}
			if seg.seqNum < po.SeqNum {
				if po.Lane == LaneNormal || po.ConsumedIdx == math.MaxUint32 {
					if po.ConsumedIdx != math.MaxUint32 || po.BlockEpoch == 0 || seg.blockEpoch <= po.BlockEpoch {
						s.retireSegImmediateLocked(seg)
					}
				}
				continue
			}
			if seg.seqNum == po.SeqNum {
				if po.ConsumedIdx == math.MaxUint32 {
					if po.BlockEpoch == 0 || seg.blockEpoch <= po.BlockEpoch {
						s.retireSegImmediateLocked(seg)
					}
				} else if po.ConsumedIdx >= seg.totalItems {
					s.retireSegImmediateLocked(seg)
				} else if seg.blockID == po.BlockID && seg.blockEpoch == po.BlockEpoch && seg.slotIdx == po.SlotIdx {
					if po.ConsumedIdx > seg.consumedIdx {
						seg.consumedIdx = po.ConsumedIdx
					}
					if po.ConsumedLSN > seg.consumedLSN {
						seg.consumedLSN = po.ConsumedLSN
					}
					if meta, ok := s.blocks[seg.blockID]; ok {
						s.clampBlockLiveItemsLocked(meta)
					}
					if seg.consumedIdx > 0 && seg.consumedIdx < seg.totalItems {
						if _, seen := partialFIFOSet[seg]; !seen {
							partialFIFOSet[seg] = struct{}{}
							partialFIFOSegs = append(partialFIFOSegs, seg)
						}
					}
				}
			}
		}
	}

	// Recompute minAtMS over unconsumed items [consumedIdx..totalItems-1] for
	// partially-consumed FIFO segments so FIFOPointerSummaries and ColdWatermarkMS
	// never report an already-consumed item's stale past AtMS.
	for _, seg := range partialFIFOSegs {
		if s.closed {
			return ErrStoreClosed
		}
		if !seg.live || seg.consumedIdx == 0 || seg.consumedIdx >= seg.totalItems {
			continue
		}
		items, nRead, err := s.readDiskSegmentItems(seg.blockID, seg.blockEpoch, seg.blockType, seg.slotIdx, seg.usedPages)
		s.bytesRead += nRead
		if err != nil {
			return fmt.Errorf("coldqueue: read partially consumed FIFO segment block %d: %w", seg.blockID, err)
		}
		minAtMS := EmptyWatermarkMS
		for i := int(seg.consumedIdx); i < len(items); i++ {
			if items[i].AtMS < minAtMS {
				minAtMS = items[i].AtMS
			}
		}
		if minAtMS != EmptyWatermarkMS {
			seg.minAtMS = minAtMS
		}
	}
	return nil
}

// PruneToCheckpoint trims every post-checkpoint cold write for vshard so cold
// storage matches the exact durable 0x13 checkpoint cut restored by the caller
// (or empty if vshard has no durable checkpoint yet):
//   - Any 0x10/0x11/0x12 data block allocated after the checkpoint (absent from
//     LiveBlockCuts) is retired and physically recycled.
//   - Any 0x11 shared slot with slotIdx >= ValidLimit is retired and recorded
//     in retiredSlots so future checkpoints never resurrect it.
//   - Any 0x10/0x12 dedicated block with trailing pages > ValidLimit is
//     truncated back to pages 1..ValidLimit with recomputed metadata.
//
// Safe to call during crash recovery or snapshot install (even while
// needsCatchup is still set) and idempotent across repeated crashes before the
// next checkpoint.
func (s *ODirectFIFOWheelStore) PruneToCheckpoint(ctx context.Context, vshard VShardID) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.refreshPendingBlockWorkLocked()
	if s.closed {
		return ErrStoreClosed
	}

	ckpt, hasCkpt := s.ckptData[vshard]

	type cutKey struct {
		blockID    uint32
		blockEpoch uint64
	}
	cuts := make(map[cutKey]uint16, len(ckpt.LiveBlockCuts))
	if hasCkpt {
		for _, lc := range ckpt.LiveBlockCuts {
			cuts[cutKey{blockID: lc.BlockID, blockEpoch: lc.BlockEpoch}] = lc.ValidLimit
		}
	}

	dropSegWithoutWatermarkLocked := func(seg *coldSegRef) {
		if seg == nil || !seg.live {
			return
		}
		seg.live = false
		s.unlinkSegLocked(seg)
	}

	var blockIDs []uint32
	for id, m := range s.blocks {
		if m.VShard != vshard || m.BlockType == BlockTypeCheckpointMeta {
			continue
		}
		if m.State == BlockStateActive || m.State == BlockStateSealed {
			blockIDs = append(blockIDs, id)
		}
	}
	sort.Slice(blockIDs, func(i, j int) bool { return blockIDs[i] < blockIDs[j] })

	for _, bid := range blockIDs {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if s.closed {
			return ErrStoreClosed
		}
		m, ok := s.blocks[bid]
		if !ok || m.VShard != vshard || (m.State != BlockStateActive && m.State != BlockStateSealed) {
			continue
		}
		validLimit, keep := cuts[cutKey{blockID: m.BlockID, blockEpoch: m.BlockEpoch}]
		if !keep || validLimit == 0 {
			switch m.BlockType {
			case BlockTypeFIFOSharedSlab:
				for slotIdx, seg := range m.Slots {
					if seg != nil {
						dropSegWithoutWatermarkLocked(seg)
						m.Slots[slotIdx] = nil
					}
				}
				m.LiveSlots = 0
				m.LiveItems = 0
			case BlockTypeFIFODedicated, BlockTypeWheelBucket:
				if m.Seg != nil {
					dropSegWithoutWatermarkLocked(m.Seg)
				}
				delete(s.wheelFastFwds, m.BlockID)
				m.LiveItems = 0
			}
			m.CkptPinnedSeq = 0
			s.freeBlockLocked(m.BlockID, false)
			continue
		}

		switch m.BlockType {
		case BlockTypeFIFOSharedSlab:
			prunedAny := false
			for slotIdx := int(validLimit); slotIdx < len(m.Slots); slotIdx++ {
				seg := m.Slots[slotIdx]
				if seg == nil {
					continue
				}
				prunedAny = true
				dropSegWithoutWatermarkLocked(seg)
				m.Slots[slotIdx] = nil
				s.recordRetiredSlotLocked(m.BlockID, m.BlockEpoch, uint16(slotIdx))
			}
			if !prunedAny {
				continue
			}
			m.MinAtMS = EmptyWatermarkMS
			m.MaxAtMS = math.MinInt64
			m.MinGroupTS = math.MaxInt64
			m.MaxGroupTS = 0
			m.MinEnqueueLSN = math.MaxUint64
			m.MaxEnqueueLSN = 0
			m.TotalItems = 0
			m.LiveItems = 0
			m.LiveSlots = 0
			m.ValidBytes = 0
			for slotIdx := 0; slotIdx < int(validLimit) && slotIdx < len(m.Slots); slotIdx++ {
				seg := m.Slots[slotIdx]
				if seg == nil || !seg.live {
					continue
				}
				m.LiveSlots++
				m.TotalItems += int32(seg.totalItems)
				if seg.consumedIdx < seg.totalItems {
					m.LiveItems += int32(seg.totalItems - seg.consumedIdx)
				}
				m.ValidBytes += seg.validBytes
				if seg.minAtMS < m.MinAtMS {
					m.MinAtMS = seg.minAtMS
				}
				if seg.maxAtMS > m.MaxAtMS {
					m.MaxAtMS = seg.maxAtMS
				}
				if seg.minGroupTS < m.MinGroupTS {
					m.MinGroupTS = seg.minGroupTS
				}
				if seg.maxGroupTS > m.MaxGroupTS {
					m.MaxGroupTS = seg.maxGroupTS
				}
				if seg.minEnqueueLSN < m.MinEnqueueLSN {
					m.MinEnqueueLSN = seg.minEnqueueLSN
				}
				if seg.maxEnqueueLSN > m.MaxEnqueueLSN {
					m.MaxEnqueueLSN = seg.maxEnqueueLSN
				}
			}
			if m.LiveSlots == 0 || m.LiveItems <= 0 {
				m.CkptPinnedSeq = 0
				s.freeBlockLocked(m.BlockID, false)
			}

		case BlockTypeFIFODedicated, BlockTypeWheelBucket:
			seg := m.Seg
			if seg == nil || !seg.live || seg.usedPages <= validLimit {
				continue
			}
			gen := s.resetGen
			blkID, blkEpoch, blkType := m.BlockID, m.BlockEpoch, m.BlockType
			m.ReadPins++
			s.beginOffLockIOLocked()
			s.mu.Unlock()
			items, nRead, readErr := s.readDiskSegmentItems(blkID, blkEpoch, blkType, 0, validLimit)
			s.mu.Lock()
			s.endOffLockIOLocked()
			s.bytesRead += nRead
			if curM, exists := s.blocks[blkID]; exists && curM == m && curM.ReadPins > 0 {
				curM.ReadPins--
			}
			if readErr != nil {
				return readErr
			}
			if s.closed {
				return ErrStoreClosed
			}
			if s.resetGen != gen {
				return ErrNeedsCatchup
			}
			curM, exists := s.blocks[blkID]
			if !exists || curM != m || m.Seg == nil || !m.Seg.live {
				continue
			}

			var totalValidBytes int64
			minAtMS := EmptyWatermarkMS
			maxAtMS := int64(math.MinInt64)
			minGroupTS := int64(math.MaxInt64)
			maxGroupTS := int64(0)
			minLSN := uint64(math.MaxUint64)
			var maxLSN uint64
			for i := range items {
				it := &items[i]
				if sz, err := encodedColdItemSize(*it); err == nil {
					totalValidBytes += int64(sz)
				}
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
				effLSN := effectiveItemLSN(*it)
				if effLSN < minLSN {
					minLSN = effLSN
				}
				if effLSN > maxLSN {
					maxLSN = effLSN
				}
			}

			totalItems := uint32(len(items))
			segMinAtMS := minAtMS
			if seg.ownerKind == SlotOwnerFIFO && seg.consumedIdx > 0 && seg.consumedIdx < totalItems {
				segMinAtMS = EmptyWatermarkMS
				for i := int(seg.consumedIdx); i < len(items); i++ {
					if items[i].AtMS < segMinAtMS {
						segMinAtMS = items[i].AtMS
					}
				}
			}
			seg.usedPages = validLimit
			seg.totalItems = totalItems
			seg.validBytes = totalValidBytes
			seg.minAtMS = segMinAtMS
			seg.maxAtMS = maxAtMS
			seg.minGroupTS = minGroupTS
			seg.maxGroupTS = maxGroupTS
			seg.minEnqueueLSN = minLSN
			seg.maxEnqueueLSN = maxLSN

			m.UsedPages = validLimit
			m.TotalItems = int32(totalItems)
			m.ValidBytes = totalValidBytes
			m.MinAtMS = minAtMS
			m.MaxAtMS = maxAtMS
			m.MinGroupTS = minGroupTS
			m.MaxGroupTS = maxGroupTS
			m.MinEnqueueLSN = minLSN
			m.MaxEnqueueLSN = maxLSN

			if totalItems == 0 || seg.consumedIdx >= totalItems {
				dropSegWithoutWatermarkLocked(seg)
				delete(s.wheelFastFwds, m.BlockID)
				m.LiveItems = 0
				m.CkptPinnedSeq = 0
				s.freeBlockLocked(m.BlockID, false)
			} else {
				m.LiveItems = int32(totalItems - seg.consumedIdx)
			}
		}
	}

	if !hasCkpt {
		for k := range s.popWatermarks {
			if k.vshard == vshard {
				delete(s.popWatermarks, k)
				delete(s.popWatermarkBlockEpoch, k)
				delete(s.popWatermarkSharedEpoch, k)
			}
		}
		for wk := range s.wheelSeqWatermarks {
			if wk.vshard == vshard {
				delete(s.wheelSeqWatermarks, wk)
				delete(s.wheelSeqWatermarkBlockEpoch, wk)
			}
		}
		for id, ff := range s.wheelFastFwds {
			if ff.VShard == vshard {
				delete(s.wheelFastFwds, id)
			}
		}
		for rk := range s.retiredSlots {
			if m, ok := s.blocks[rk.blockID]; !ok || m.VShard == vshard {
				delete(s.retiredSlots, rk)
			}
		}
	}

	// Recompute per-FIFO and per-wheel derived counters for vshard and
	// recompute store-wide maxPersistedLSN so pruned post-checkpoint LSNs do
	// not linger.
	for k, st := range s.fifos {
		if k.vshard != vshard {
			continue
		}
		st.tier1Segs = 0
		for _, seg := range st.segs {
			if seg.live && seg.blockType == BlockTypeFIFOSharedSlab {
				st.tier1Segs++
			}
		}
		st.tier2Bytes = computeFIFOTier2BytesLocked(st)
		s.maybePruneFIFOLocked(st)
	}
	for wk, wb := range s.wheel {
		if wk.vshard != vshard {
			continue
		}
		wb.tier1Segs = 0
		for _, seg := range wb.segs {
			if seg.live && seg.blockType == BlockTypeFIFOSharedSlab {
				wb.tier1Segs++
			}
		}
		wb.tier2Bytes = computeWheelTier2BytesLocked(wb)
		s.maybePruneWheelBucketLocked(wb)
	}

	var maxPersisted uint64
	for _, c := range s.ckptData {
		if c.CheckpointLSN > maxPersisted {
			maxPersisted = c.CheckpointLSN
		}
	}
	for _, st := range s.fifos {
		for _, seg := range st.segs {
			if seg.live && seg.maxEnqueueLSN > maxPersisted {
				maxPersisted = seg.maxEnqueueLSN
			}
		}
	}
	for _, wb := range s.wheel {
		for _, seg := range wb.segs {
			if seg.live && seg.maxEnqueueLSN > maxPersisted {
				maxPersisted = seg.maxEnqueueLSN
			}
		}
	}
	s.pruneWatermarksLocked(vshard)
	s.maxPersistedLSN = maxPersisted

	return nil
}
