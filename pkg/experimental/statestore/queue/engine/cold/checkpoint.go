package coldqueue

import (
	"context"
	"errors"
	"math"
	"sort"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// CutCheckpoint merges the live pop offsets and wheel fast-forwards of vshard
// into ckpt and takes the sequence number of the new checkpoint.  the returned
// writer persists it into a new rotating 0x13 block chain (1 block for <= ~4.18
// MiB, or N chained blocks linked via PrevBlockID for larger checkpoints).
func (s *ODirectFIFOWheelStore) CutCheckpoint(vshard VShardID, ckpt CheckpointData) (CheckpointWriter, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkOpenLocked(); err != nil {
		return nil, err
	}
	return s.cutCheckpointLocked(vshard, ckpt), nil
}

// checkpointCut is a checkpoint that has its pop state and sequence number and
// is not on disk yet.
type checkpointCut struct {
	s        *ODirectFIFOWheelStore
	vshard   VShardID
	merged   CheckpointData
	seq      uint64
	resetGen uint64

	// the chunks of a written checkpoint.  Commit makes them the latest
	// checkpoint.
	written         bool
	chunkMetas      []*BlockMeta
	chunkIDs        []uint32
	chunkValidBytes []int64

	// recycle contains the blocks that Commit freed.  their data stays on
	// disk until Recycle.
	recycle []*BlockMeta
}

// cutCheckpointLocked raises ckptAllocSeq to the seq of the cut.  a block
// retired after this needs the checkpoint after the cut, so a crash after the
// write still finds the items that the cut lists as not popped.
func (s *ODirectFIFOWheelStore) cutCheckpointLocked(vshard VShardID, ckpt CheckpointData) *checkpointCut {
	merged := s.buildMergedCheckpointLocked(vshard, ckpt)
	baseSeq := s.ckptSeq[vshard]
	if s.ckptAllocSeq[vshard] > baseSeq {
		baseSeq = s.ckptAllocSeq[vshard]
	}
	seq := baseSeq + 1
	s.ckptAllocSeq[vshard] = seq
	return &checkpointCut{
		s:        s,
		vshard:   vshard,
		merged:   merged,
		seq:      seq,
		resetGen: s.resetGen,
	}
}

// Write writes the 0x13 chain.  the final chunk and its Page-1023 commit
// footer are Fdatasynced and SyncDired before it returns nil.
func (c *checkpointCut) Write(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s := c.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkOpenLocked(); err != nil {
		return err
	}
	return s.writeCheckpointCutLocked(ctx, c)
}

// Commit makes a written checkpoint the latest one.  it frees the previous
// 0x13 chain and the blocks retired before the cut in memory, and writes
// nothing to disk.
func (c *checkpointCut) Commit() error {
	s := c.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkOpenLocked(); err != nil {
		return err
	}
	return s.commitCheckpointCutLocked(c)
}

// Recycle removes the data of the blocks that Commit freed, so the store can
// use them again.  it keeps a block that a read or a snapshot still uses.
func (c *checkpointCut) Recycle() {
	s := c.s
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recycleCheckpointCutLocked(c)
}

func (s *ODirectFIFOWheelStore) writeCheckpointLocked(ctx context.Context, vshard VShardID, ckpt CheckpointData) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c := s.cutCheckpointLocked(vshard, ckpt)
	if err := s.writeCheckpointCutLocked(ctx, c); err != nil {
		return err
	}
	// a superseded checkpoint still recycles its own chunks.
	if err := s.commitCheckpointCutLocked(c); err != nil && !errors.Is(err, ErrCheckpointSuperseded) {
		return err
	}
	s.recycleCheckpointCutLocked(c)
	return nil
}

func (s *ODirectFIFOWheelStore) writeCheckpointCutLocked(ctx context.Context, c *checkpointCut) error {
	if s.resetGen != c.resetGen {
		return ErrNeedsCatchup
	}
	vshard, merged, seq := c.vshard, c.merged, c.seq

	rawBuf, totalBytes, payloadCRC, err := encodeCheckpointStream(seq, merged)
	if err != nil {
		return err
	}

	totalChunks := (int(totalBytes) + ckptChunkCapacity - 1) / ckptChunkCapacity
	if totalChunks < 1 {
		totalChunks = 1
	}

	ckptGen := c.resetGen
	chunkMetas := make([]*BlockMeta, 0, totalChunks)
	chunkIDs := make([]uint32, 0, totalChunks)
	chunkValidBytes := make([]int64, 0, totalChunks)

	unpinChunksLocked := func() {
		if s.resetGen != ckptGen {
			return
		}
		for _, m := range chunkMetas {
			if cur, ok := s.blocks[m.BlockID]; ok && cur == m && cur.ReadPins > 0 {
				cur.ReadPins--
			}
		}
	}
	cleanupChunksLocked := func() {
		if s.resetGen != ckptGen {
			return
		}
		for i, id := range chunkIDs {
			if cur, ok := s.blocks[id]; ok && cur == chunkMetas[i] {
				s.freeBlockLocked(id, false)
			}
		}
	}

	// Step 1: Allocate and durably write data pages for chunks 0..N-1 (Fdatasync each)
	// strictly OUTSIDE s.mu so slow disk syncs never stall concurrent operations.
	prevID := NoPrevBlockID
	for c := 0; c < totalChunks; c++ {
		if err := ctx.Err(); err != nil {
			unpinChunksLocked()
			cleanupChunksLocked()
			return err
		}
		hdr := BlockHeader{
			BlockType:   BlockTypeCheckpointMeta,
			VShardID:    vshard,
			SeqNum:      seq,
			PrevBlockID: prevID,
		}
		meta, err := s.allocateBlockLocked(hdr)
		if err != nil {
			unpinChunksLocked()
			cleanupChunksLocked()
			return err
		}
		meta.ReadPins++
		chunkMetas = append(chunkMetas, meta)
		chunkIDs = append(chunkIDs, meta.BlockID)

		start := c * ckptChunkCapacity
		end := start + ckptChunkCapacity
		if end > len(rawBuf) {
			end = len(rawBuf)
		}
		chunkSlice := rawBuf[start:end]
		writeBuf := chunkSlice
		if rem := len(chunkSlice) % PageSize; rem != 0 {
			aligned := make([]byte, len(chunkSlice)+(PageSize-rem))
			copy(aligned, chunkSlice)
			writeBuf = aligned
		}

		blockID := meta.BlockID
		s.beginOffLockIOLocked()
		s.mu.Unlock()
		var ioErr error
		h, err := s.acquireHandle(blockID)
		if err != nil {
			ioErr = err
		} else {
			ioErr = s.pwriteFull(h.file, writeBuf, PageSize)
			if ioErr == nil {
				ioErr = s.io.Fdatasync(h.file)
			}
			s.releaseHandle(h)
		}
		s.mu.Lock()
		s.endOffLockIOLocked()

		if ioErr != nil {
			unpinChunksLocked()
			cleanupChunksLocked()
			return ioErr
		}
		if err := s.checkOpenLocked(); err != nil {
			unpinChunksLocked()
			if !s.closed {
				cleanupChunksLocked()
			}
			return err
		}
		if s.resetGen != ckptGen || s.blocks[blockID] != meta {
			unpinChunksLocked()
			return ErrNeedsCatchup
		}
		s.bytesWritten += int64(len(writeBuf))
		chunkValidBytes = append(chunkValidBytes, int64(len(chunkSlice)))
		prevID = blockID
	}

	// Yield strictly outside s.mu right before writing the atomic Page-1023 commit footer.
	// ReadPins are already taken on all in-flight chunks so nothing can disturb them.
	func() {
		s.mu.Unlock()
		defer s.mu.Lock()
		sim.BuggifyYield("coldqueue.checkpoint.before_commit_footer")
	}()
	if err := s.checkOpenLocked(); err != nil {
		unpinChunksLocked()
		if !s.closed {
			cleanupChunksLocked()
		}
		return err
	}
	if err := ctx.Err(); err != nil {
		unpinChunksLocked()
		cleanupChunksLocked()
		return err
	}

	// Step 2: Write Page 1023 commit footer on final chunk N-1, Fdatasync, and SyncDir
	// strictly OUTSIDE s.mu.
	finalMeta := chunkMetas[len(chunkMetas)-1]
	if s.resetGen != ckptGen || s.blocks[finalMeta.BlockID] != finalMeta {
		unpinChunksLocked()
		return ErrNeedsCatchup
	}
	commitPage := encodeCheckpointCommitPage(
		finalMeta.BlockEpoch,
		totalBytes,
		payloadCRC,
		uint16(totalChunks-1),
		uint16(totalChunks),
	)
	finalBlockID := finalMeta.BlockID

	s.beginOffLockIOLocked()
	s.mu.Unlock()
	var commitErr error
	h, err := s.acquireHandle(finalBlockID)
	if err != nil {
		commitErr = err
	} else {
		commitErr = s.pwriteFull(h.file, commitPage[:], int64(SealFooterPageIdx)*PageSize)
		if commitErr == nil {
			commitErr = s.io.Fdatasync(h.file)
		}
		s.releaseHandle(h)
		if commitErr == nil {
			commitErr = s.io.SyncDir(s.fs)
		}
	}
	s.mu.Lock()
	s.endOffLockIOLocked()

	unpinChunksLocked()
	if commitErr != nil {
		cleanupChunksLocked()
		return commitErr
	}
	if err := s.checkOpenLocked(); err != nil {
		if !s.closed {
			cleanupChunksLocked()
		}
		return err
	}
	if s.resetGen != ckptGen || s.blocks[finalBlockID] != finalMeta {
		return ErrNeedsCatchup
	}
	s.bytesWritten += PageSize
	c.written = true
	c.chunkMetas = chunkMetas
	c.chunkIDs = chunkIDs
	c.chunkValidBytes = chunkValidBytes
	return nil
}

func (s *ODirectFIFOWheelStore) commitCheckpointCutLocked(c *checkpointCut) error {
	if !c.written {
		return errors.New("coldqueue: commit of a checkpoint that is not written")
	}
	if s.resetGen != c.resetGen {
		return ErrNeedsCatchup
	}
	vshard, merged, seq := c.vshard, c.merged, c.seq
	chunkMetas, chunkIDs, chunkValidBytes := c.chunkMetas, c.chunkIDs, c.chunkValidBytes
	if final := chunkMetas[len(chunkMetas)-1]; s.blocks[final.BlockID] != final {
		return ErrNeedsCatchup
	}

	// If a concurrent checkpoint with a higher SeqNum already committed while we
	// yielded, discard our superseded chain without regressing state.
	if seq <= s.ckptSeq[vshard] {
		for i, id := range chunkIDs {
			if cur, ok := s.blocks[id]; ok && cur == chunkMetas[i] {
				if m := s.markBlockFreeLocked(id, false); m != nil {
					c.recycle = append(c.recycle, m)
				}
			}
		}
		return ErrCheckpointSuperseded
	}

	// New checkpoint chain is now 100% durable on disk. Swap pointers & retire old chain.
	for i, m := range chunkMetas {
		m.State = BlockStateSealed
		m.ValidBytes = chunkValidBytes[i]
		m.MaxEnqueueLSN = merged.CheckpointLSN
	}

	oldBlocks := s.ckptBlocks[vshard]
	s.ckptBlocks[vshard] = chunkIDs
	s.refreshPendingBlockWorkLocked()
	// buildMergedCheckpointLocked copies the input payload.  LatestCheckpoint copies it for each reader.
	s.ckptData[vshard] = merged
	s.ckptSeq[vshard] = seq

	if merged.CheckpointLSN > s.maxPersistedLSN {
		s.maxPersistedLSN = merged.CheckpointLSN
	}

	// Pin all currently-live data blocks for vshard to the new durable checkpoint
	// seq monotonically and collect deferred blocks.
	var deferred []uint32
	for id, m := range s.blocks {
		if m.VShard != vshard || m.BlockType == BlockTypeCheckpointMeta {
			continue
		}
		switch m.State {
		case BlockStateActive, BlockStateSealed:
			if seq > m.CkptPinnedSeq {
				m.CkptPinnedSeq = seq
			}
		case BlockStatePendingRecycle:
			deferred = append(deferred, id)
		}
	}

	for _, oldID := range oldBlocks {
		if m := s.markBlockFreeLocked(oldID, false); m != nil {
			c.recycle = append(c.recycle, m)
		}
	}

	sort.Slice(deferred, func(i, j int) bool { return deferred[i] < deferred[j] })
	for _, id := range deferred {
		c.recycle = append(c.recycle, s.blocks[id])
	}
	return nil
}

// recycleCheckpointCutLocked recycles each block that the commit of c freed
// and that no read, snapshot or checkpoint pins.  each recycle unlocks s.mu
// for its disk I/O.  after a reset the blocks belong to the old state, and it
// stops.
func (s *ODirectFIFOWheelStore) recycleCheckpointCutLocked(c *checkpointCut) {
	blocks := c.recycle
	c.recycle = nil
	for _, m := range blocks {
		if s.resetGen != c.resetGen {
			return
		}
		if s.blocks[m.BlockID] == m {
			s.maybeRecycleDeferredLocked(m)
		}
	}
}

func (s *ODirectFIFOWheelStore) buildMergedCheckpointLocked(vshard VShardID, in CheckpointData) CheckpointData {
	s.pruneWatermarksLocked(vshard)
	out := cloneCheckpointData(in)

	// Merge live pop offsets. LaneNormal tracks the single FIFO head/watermark per lane;
	// LanePriority can pop out-of-order across segments so each partially consumed segment
	// plus the lane watermark is tracked individually by (vshard, ptr, lane, seqNum).
	type popKey struct {
		vshard VShardID
		ptr    PointerHash
		lane   LaneID
		seqNum uint64 // 0 for LaneNormal (singleton per lane); seg.seqNum for LanePriority
	}
	popByKey := make(map[popKey]PopOffsetEntry)
	for _, po := range out.PopOffsets {
		k := popKey{vshard: po.VShard, ptr: po.PointerHash, lane: po.Lane}
		if po.Lane == LanePriority {
			k.seqNum = po.SeqNum
		}
		if cur, ok := popByKey[k]; !ok || po.SeqNum > cur.SeqNum || (po.SeqNum == cur.SeqNum && po.ConsumedIdx > cur.ConsumedIdx) {
			popByKey[k] = po
		}
	}

	// Capture live segment consumption progress for vshard.
	for k, st := range s.fifos {
		if k.vshard != vshard {
			continue
		}
		if k.lane == LanePriority {
			for _, seg := range st.segs {
				if !seg.live || seg.consumedIdx == 0 {
					continue
				}
				pk := popKey{vshard: k.vshard, ptr: k.ptr, lane: k.lane, seqNum: seg.seqNum}
				po := PopOffsetEntry{
					VShard:      k.vshard,
					PointerHash: k.ptr,
					Lane:        k.lane,
					BlockID:     seg.blockID,
					BlockEpoch:  seg.blockEpoch,
					SeqNum:      seg.seqNum,
					SlotIdx:     seg.slotIdx,
					ConsumedIdx: seg.consumedIdx,
					ConsumedLSN: seg.consumedLSN,
				}
				if cur, ok := popByKey[pk]; !ok || po.ConsumedIdx > cur.ConsumedIdx {
					popByKey[pk] = po
				}
			}
			continue
		}
		var head *coldSegRef
		for _, seg := range st.segs {
			if seg.live {
				head = seg
				break
			}
		}
		if head != nil && (head.consumedIdx > 0 || head.seqNum > 1) {
			pk := popKey{vshard: k.vshard, ptr: k.ptr, lane: k.lane}
			po := PopOffsetEntry{
				VShard:      k.vshard,
				PointerHash: k.ptr,
				Lane:        k.lane,
				BlockID:     head.blockID,
				BlockEpoch:  head.blockEpoch,
				SeqNum:      head.seqNum,
				SlotIdx:     head.slotIdx,
				ConsumedIdx: head.consumedIdx,
				ConsumedLSN: head.consumedLSN,
			}
			if cur, ok := popByKey[pk]; !ok || po.SeqNum > cur.SeqNum || (po.SeqNum == cur.SeqNum && po.ConsumedIdx > cur.ConsumedIdx) {
				popByKey[pk] = po
			}
		}
	}

	// Capture retired-segment sequence watermarks so drained 0x11 slots in still-live
	// shared blocks are never resurrected on crash recovery. Never emit a watermark
	// >= the lowest live segment's seqNum.
	for k, wm := range s.popWatermarks {
		if k.vshard != vshard || wm == 0 {
			continue
		}
		if st := s.fifos[k]; st != nil {
			for _, seg := range st.segs {
				if seg.live {
					if seg.seqNum <= wm {
						if seg.seqNum > 0 {
							wm = seg.seqNum - 1
						} else {
							wm = 0
						}
					}
					break
				}
			}
		}
		if wm == 0 {
			continue
		}
		pk := popKey{vshard: k.vshard, ptr: k.ptr, lane: k.lane}
		if k.lane == LanePriority {
			pk.seqNum = wm
		}
		if cur, ok := popByKey[pk]; ok && (cur.SeqNum > wm || (cur.SeqNum == wm && cur.ConsumedIdx == math.MaxUint32)) {
			continue
		}
		popByKey[pk] = PopOffsetEntry{
			VShard:      k.vshard,
			PointerHash: k.ptr,
			Lane:        k.lane,
			BlockEpoch:  s.popWatermarkBlockEpoch[k],
			SeqNum:      wm,
			ConsumedIdx: math.MaxUint32,
		}
	}

	out.PopOffsets = make([]PopOffsetEntry, 0, len(popByKey))
	for _, po := range popByKey {
		out.PopOffsets = append(out.PopOffsets, po)
	}
	sort.Slice(out.PopOffsets, func(i, j int) bool {
		a, b := out.PopOffsets[i], out.PopOffsets[j]
		if a.VShard != b.VShard {
			return a.VShard < b.VShard
		}
		if c := a.PointerHash.Compare(b.PointerHash); c != 0 {
			return c < 0
		}
		if a.Lane != b.Lane {
			return a.Lane < b.Lane
		}
		return a.SeqNum < b.SeqNum
	})

	// Merge live wheel fast-forward entries for vshard.
	ffByBlock := make(map[uint32]WheelFastForwardEntry)
	for _, ff := range out.WheelFastForwards {
		ffByBlock[ff.BlockID] = ff
	}
	for blockID, ff := range s.wheelFastFwds {
		if ff.VShard != vshard {
			continue
		}
		if meta, ok := s.blocks[blockID]; ok && (meta.State == BlockStateActive || meta.State == BlockStateSealed) && meta.BlockEpoch == ff.BlockEpoch {
			ffByBlock[blockID] = ff
		}
	}
	out.WheelFastForwards = make([]WheelFastForwardEntry, 0, len(ffByBlock))
	for _, ff := range ffByBlock {
		out.WheelFastForwards = append(out.WheelFastForwards, ff)
	}
	sort.Slice(out.WheelFastForwards, func(i, j int) bool {
		return out.WheelFastForwards[i].BlockID < out.WheelFastForwards[j].BlockID
	})

	// Merge live wheel segment consumption progress for vshard so recovery
	// preserves partial TrimDeadWheel / budgeted AdvanceWheelWithStats offsets.
	type wheelPopKey struct {
		level         uint8
		bucketTimeSec int64
		blockID       uint32
		blockEpoch    uint64
		slotIdx       uint16
	}
	wpoByKey := make(map[wheelPopKey]WheelPopOffset, len(out.WheelPopOffsets))
	for _, wpo := range out.WheelPopOffsets {
		k := wheelPopKey{
			level:         wpo.Level,
			bucketTimeSec: wpo.BucketTimeSec,
			blockID:       wpo.BlockID,
			blockEpoch:    wpo.BlockEpoch,
			slotIdx:       wpo.SlotIdx,
		}
		if cur, ok := wpoByKey[k]; !ok || wpo.ConsumedIdx > cur.ConsumedIdx {
			wpoByKey[k] = wpo
		}
	}
	for wk, wb := range s.wheel {
		if wk.vshard != vshard || wb == nil {
			continue
		}
		for _, seg := range wb.segs {
			if !seg.live || seg.consumedIdx == 0 {
				continue
			}
			meta, ok := s.blocks[seg.blockID]
			if !ok || (meta.State != BlockStateActive && meta.State != BlockStateSealed) || meta.BlockEpoch != seg.blockEpoch {
				continue
			}
			k := wheelPopKey{
				level:         seg.wheelLevel,
				bucketTimeSec: seg.bucketTimeSec,
				blockID:       seg.blockID,
				blockEpoch:    seg.blockEpoch,
				slotIdx:       seg.slotIdx,
			}
			wpo := WheelPopOffset{
				Level:         seg.wheelLevel,
				BucketTimeSec: seg.bucketTimeSec,
				BlockID:       seg.blockID,
				BlockEpoch:    seg.blockEpoch,
				SlotIdx:       seg.slotIdx,
				ConsumedIdx:   seg.consumedIdx,
			}
			if cur, exists := wpoByKey[k]; !exists || wpo.ConsumedIdx > cur.ConsumedIdx {
				wpoByKey[k] = wpo
			}
		}
	}
	if len(wpoByKey) > 0 {
		out.WheelPopOffsets = make([]WheelPopOffset, 0, len(wpoByKey))
		for _, wpo := range wpoByKey {
			out.WheelPopOffsets = append(out.WheelPopOffsets, wpo)
		}
		sort.Slice(out.WheelPopOffsets, func(i, j int) bool {
			a, b := out.WheelPopOffsets[i], out.WheelPopOffsets[j]
			if a.Level != b.Level {
				return a.Level < b.Level
			}
			if a.BucketTimeSec != b.BucketTimeSec {
				return a.BucketTimeSec < b.BucketTimeSec
			}
			if a.BlockID != b.BlockID {
				return a.BlockID < b.BlockID
			}
			if a.BlockEpoch != b.BlockEpoch {
				return a.BlockEpoch < b.BlockEpoch
			}
			return a.SlotIdx < b.SlotIdx
		})
	} else {
		out.WheelPopOffsets = nil
	}

	// Merge mid-chain retired 0x11 shared-slab slots for vshard so recovery never
	// resurrects dropped/canceled/defragged slots inside still-live shared blocks.
	rsSet := make(map[retiredSlotKey]struct{}, len(out.RetiredSlots))
	for _, rs := range out.RetiredSlots {
		rsSet[retiredSlotKey{blockID: rs.BlockID, blockEpoch: rs.BlockEpoch, slotIdx: rs.SlotIdx}] = struct{}{}
	}
	for rk := range s.retiredSlots {
		if meta, ok := s.blocks[rk.blockID]; ok &&
			meta.VShard == vshard &&
			meta.BlockEpoch == rk.blockEpoch &&
			(meta.State == BlockStateActive || meta.State == BlockStateSealed || meta.State == BlockStatePendingRecycle) {
			rsSet[rk] = struct{}{}
		}
	}
	if len(rsSet) > 0 {
		out.RetiredSlots = make([]RetiredSlotEntry, 0, len(rsSet))
		for rk := range rsSet {
			out.RetiredSlots = append(out.RetiredSlots, RetiredSlotEntry{
				BlockID:    rk.blockID,
				BlockEpoch: rk.blockEpoch,
				SlotIdx:    rk.slotIdx,
			})
		}
		sort.Slice(out.RetiredSlots, func(i, j int) bool {
			a, b := out.RetiredSlots[i], out.RetiredSlots[j]
			if a.BlockID != b.BlockID {
				return a.BlockID < b.BlockID
			}
			if a.BlockEpoch != b.BlockEpoch {
				return a.BlockEpoch < b.BlockEpoch
			}
			return a.SlotIdx < b.SlotIdx
		})
	} else {
		out.RetiredSlots = nil
	}

	// Capture exact per-block durable cuts for every live data block belonging
	// to vshard so PruneToCheckpoint can deterministically discard any blocks,
	// 0x11 shared slots, or trailing 0x10/0x12 pages flushed after this
	// checkpoint cut (preventing post-crash orphan cold copies from resurrecting
	// ahead of later spills and inverting LaneNormal FIFO order).
	activeSharedSynced := make(map[uint32]uint16)
	for _, activeMap := range []map[sharedActiveKey]*sharedBlockWriter{s.activeSharedFIFO, s.activeSharedWheel} {
		for ak, w := range activeMap {
			if ak.vshard == vshard && w != nil {
				activeSharedSynced[w.blockID] = w.syncedSlot
			}
		}
	}
	activeDedFlushed := make(map[uint32]uint16)
	for k, st := range s.fifos {
		if k.vshard == vshard && st.dedicated != nil {
			activeDedFlushed[st.dedicated.blockID] = st.dedicated.flushedPages
		}
	}
	for wk, wb := range s.wheel {
		if wk.vshard == vshard && wb.dedicated != nil {
			activeDedFlushed[wb.dedicated.blockID] = wb.dedicated.flushedPages
		}
	}

	var cuts []LiveBlockCut
	for id, m := range s.blocks {
		if m.VShard != vshard || m.BlockType == BlockTypeCheckpointMeta {
			continue
		}
		if m.State != BlockStateActive && m.State != BlockStateSealed {
			continue
		}
		switch m.BlockType {
		case BlockTypeFIFOSharedSlab:
			limit := uint16(SharedSlotsPerBlock)
			if synced, isActive := activeSharedSynced[id]; isActive {
				limit = synced
			}
			var maxLivePlus1 uint16
			for slotIdx := uint16(0); slotIdx < limit && int(slotIdx) < len(m.Slots); slotIdx++ {
				if seg := m.Slots[slotIdx]; seg != nil && seg.live {
					maxLivePlus1 = slotIdx + 1
				}
			}
			if maxLivePlus1 > 0 {
				cuts = append(cuts, LiveBlockCut{
					BlockID:    id,
					BlockEpoch: m.BlockEpoch,
					ValidLimit: maxLivePlus1,
				})
			}
		case BlockTypeFIFODedicated, BlockTypeWheelBucket:
			if m.Seg == nil || !m.Seg.live {
				continue
			}
			validPages := m.UsedPages
			if flushed, isActive := activeDedFlushed[id]; isActive {
				validPages = flushed
			}
			if validPages > 0 {
				cuts = append(cuts, LiveBlockCut{
					BlockID:    id,
					BlockEpoch: m.BlockEpoch,
					ValidLimit: validPages,
				})
			}
		}
	}
	sort.Slice(cuts, func(i, j int) bool {
		if cuts[i].BlockID != cuts[j].BlockID {
			return cuts[i].BlockID < cuts[j].BlockID
		}
		return cuts[i].BlockEpoch < cuts[j].BlockEpoch
	})
	out.LiveBlockCuts = cuts

	return out
}

// LatestCheckpoint returns a copy of the latest durable CheckpointData for vshard.
func (s *ODirectFIFOWheelStore) LatestCheckpoint(vshard VShardID) (CheckpointData, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ckpt, ok := s.ckptData[vshard]
	if !ok {
		return CheckpointData{}, false
	}
	return cloneCheckpointData(ckpt), true
}
