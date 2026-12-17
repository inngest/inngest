package cold

import (
	"bytes"
	"errors"
	"io"
	"sort"
	"time"

	"github.com/oklog/ulid/v2"
)

// BlockState tracks the lifecycle state of a 4 MiB block in BlockTable.
type BlockState uint8

const (
	BlockFree BlockState = iota
	BlockActive
	BlockSealed
	BlockJumbo
	BlockDefragging
)

// BlockRef uniquely identifies a specific incarnation of a 4 MiB block for
// Tombstone GC tracking and LargeRunBlocks accounting.
type BlockRef struct {
	BlockID    uint32
	BlockEpoch uint64
}

// BlockMeta is the per-block BlockTable entry tracking liveness, epoch, age,
// directory-sync durability, and catchup/reader pins.
type BlockMeta struct {
	BlockID     uint32
	State       BlockState
	BlockEpoch  uint64
	LiveBytes   uint32
	CreatedSec  uint32
	PinnedCount uint32
	OwnerRunID  ulid.ULID
	OwnerGen    uint32
	DirSynced   bool
}

// DefragCallbacks integrates Store defragmentation with the caller's RunIndex
// (e.g., pkg/experimental/statestore/record/engine) to verify liveness and atomically relocate
// ColdLoc pointers without keeping Store locks across callbacks.
type DefragCallbacks struct {
	// IsLive reports whether (runID, gen, oldLoc) is still the live cold record
	// for runID. If nil, all non-tombstoned records found are treated as live.
	IsLive func(runID ulid.ULID, gen uint32, oldLoc ColdLoc) bool

	// LookupCurrentLoc resolves the authoritative (ColdLoc, Generation, ok) for
	// runID. Used for safe RecDeltaSegment back-pointer defragmentation. When
	// nil, Store falls back to its internal LargeRunBlocks map.
	LookupCurrentLoc func(runID ulid.ULID) (loc ColdLoc, gen uint32, ok bool)

	// Relocate atomically updates RunIndex[runID] from (gen, oldLoc) to newLoc.
	// Returning false signals that runID was concurrently updated, deleted, or
	// is temporarily un-relocatable (e.g. TierFlushing).
	//
	// Callers implementing IsTombstoneNeeded MUST record oldLoc as a superseded
	// cold block upon Relocate returning true, because if a subsequent record in
	// the same block triggers ErrDefragAborted, the old block remains sealed on
	// disk with the old copy intact.
	Relocate func(runID ulid.ULID, gen uint32, oldLoc, newLoc ColdLoc) bool

	// IsTombstoneNeeded reports whether a RecTombstoneBatch entry (runID, gen)
	// in the block being defragged must be preserved (rewritten and synced to
	// the active block before recycling) because an earlier dead record for
	// runID may still sit in another non-free block. When nil, tombstones are
	// preserved whenever any other non-free standard block exists.
	IsTombstoneNeeded func(runID ulid.ULID, gen uint32) bool
}

// DefragResult summarizes one completed DefragOneBlock cycle.
type DefragResult struct {
	BlockID             uint32
	OldEpoch            uint64
	NewEpoch            uint64
	RecordsRelocated    int
	DeltasRelocated     int
	RecordsDropped      int
	TombstonesPreserved int
	BytesCopied         int64
}

// IsBlockRecycled reports whether the block incarnation identified by ref has
// been defragged/freed and recycled to a newer BlockEpoch, satisfying Tombstone
// GC's per-block safety rule.
func (s *Store) IsBlockRecycled(ref BlockRef) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if meta, ok := s.blocks[ref.BlockID]; ok && meta.BlockEpoch > ref.BlockEpoch {
		return true
	}
	if maxOld, ok := s.recycledMaxEpoch[ref.BlockID]; ok && maxOld >= ref.BlockEpoch {
		return true
	}
	return false
}

// DefragEligible lists unpinned sealed blocks in order of live bytes and block ID.
// blocks waiting for a tombstone check are skipped until the next retry.
func (s *Store) DefragEligible() []uint32 {
	now := s.nowSec()
	var cands []defragCandidate
	s.mu.RLock()
	for _, m := range s.blocks {
		if m.defragEligible(now) {
			cands = append(cands, defragCandidate{BlockRef{m.BlockID, m.BlockEpoch}, m.LiveBytes})
		}
	}
	s.mu.RUnlock()
	sort.Slice(cands, func(i, j int) bool { return cands[i].before(cands[j]) })
	out := make([]uint32, len(cands))
	for i, c := range cands {
		out[i] = c.ref.BlockID
	}
	return out
}

func (s *Store) sparsestLocked() *blockSlot {
	now := s.nowSec()
	var best *blockSlot
	for _, m := range s.blocks {
		if m.defragEligible(now) && (best == nil || m.LiveBytes < best.LiveBytes ||
			m.LiveBytes == best.LiveBytes && m.BlockID < best.BlockID) {
			best = m
		}
	}
	return best
}

func (s *Store) defragDelay(copiedBytes int64, elapsed time.Duration) time.Duration {
	bps := s.defragMaxBytesPerSec
	if bps <= 0 || copiedBytes <= 0 {
		return 0
	}
	targetNS := float64(copiedBytes) / float64(bps) * float64(time.Second)
	if targetNS > float64(1<<62) {
		targetNS = float64(1 << 62)
	}
	return max(0, time.Duration(targetNS)-elapsed)
}

func (s *Store) paceDefrag(copiedBytes int64, elapsed time.Duration) error {
	wait := s.defragDelay(copiedBytes, elapsed)
	if wait <= 0 {
		return nil
	}
	done := make(chan struct{})
	timer := s.clock.AfterFunc(wait, func() {
		close(done)
	})
	select {
	case <-done:
		return nil
	case <-s.closingCh:
		timer.Stop()
		return ErrStoreClosed
	}
}

// readDefragPages skips large gaps between live records.  the records
// keep their page offsets in buf so one write can sync several reads.
func (s *Store) readDefragPages(blockID uint32, entries []FooterEntry, buf []byte) (int, error) {
	h, err := s.acquireHandle(blockID)
	if err != nil {
		return 0, err
	}
	defer s.releaseHandle(h)

	base := int(entries[0].PageOff)
	total := 0
	for len(entries) > 0 {
		start := int(entries[0].PageOff)
		end := start + int(entries[0].PageCnt)
		entries = entries[1:]
		for len(entries) > 0 {
			next := int(entries[0].PageOff)
			if next-end > metaBatchMaxGapPages {
				break
			}
			end = max(end, next+int(entries[0].PageCnt))
			entries = entries[1:]
		}
		dst := buf[(start-base)*PageSize : (end-base)*PageSize]
		offset := int64(start) * PageSize
		n, err := s.io.Pread(h.file, dst, offset)
		if n > 0 {
			adviseDontNeed(h.file, offset, int64(n))
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		if n != len(dst) || err != nil {
			return 0, ErrCorruptData
		}
		total += n
	}
	return total, nil
}

// DefragOneBlock moves live records and required tombstones out of the
// sparsest eligible block before recycling its file.
func (s *Store) DefragOneBlock(cb DefragCallbacks) (DefragResult, error) {
	return s.DefragNext(cb, nil)
}

// DefragNext tries one block and refills the batch when it runs out.
// it returns ErrNoEligibleBlock if candidates became unavailable or must wait for tombstone cleanup.
// a nil batch selects the sparsest block on each call.
func (s *Store) DefragNext(cb DefragCallbacks, batch *DefragBatch) (_ DefragResult, retErr error) {
	if batch != nil {
		batch.copiedBytes = 0
		batch.abortDelay = 0
	}
	start := s.clock.MonoNow()
	defer func() { s.recordDefragOp(start, retErr) }()

	if err := s.beginOp(); err != nil {
		return DefragResult{}, err
	}
	defer s.endOp()

	// the tombstone flusher drains the jumbo queue.  taking the entire
	// queue here can delay a WAL flush for hundreds of file syncs.
	if batch == nil {
		if _, err := s.recycleQueuedBlocks(); err != nil {
			return DefragResult{}, err
		}
	} else if batch.next == batch.count {
		batch.fill(s)
	}

	s.mu.Lock()
	if err := s.checkWritableLocked(); err != nil {
		s.mu.Unlock()
		return DefragResult{}, err
	}
	var meta *blockSlot
	if batch == nil {
		meta = s.sparsestLocked()
	} else {
		meta = batch.takeLocked(s)
	}
	if meta == nil {
		s.mu.Unlock()
		return DefragResult{}, ErrNoEligibleBlock
	}
	targetID := meta.BlockID
	meta.State = BlockDefragging
	oldEpoch := meta.BlockEpoch
	otherRunBlocksExist := cb.IsTombstoneNeeded == nil && s.hasOtherRunBlocksLocked(targetID)
	s.mu.Unlock()
	if batch != nil {
		defer func() {
			if retErr == nil {
				batch.retired = true
				batch.afterAbort = 0
			} else if errors.Is(retErr, ErrDefragAborted) {
				if !batch.retired {
					batch.afterAbort = targetID
				}
				batch.abortDelay = s.defragDelay(batch.copiedBytes, s.clock.MonoNow()-start)
			}
		}()
	}

	restoreOnErr := func(err error) (DefragResult, error) {
		s.mu.Lock()
		if m, ok := s.blocks[targetID]; ok && m.State == BlockDefragging {
			m.State = BlockSealed
		}
		s.mu.Unlock()
		return DefragResult{}, err
	}

	entries, err := s.readSealedBlockFooter(targetID, oldEpoch)
	if err != nil {
		return restoreOnErr(err)
	}

	res := DefragResult{
		BlockID:  targetID,
		OldEpoch: oldEpoch,
	}
	neededTombstones := make(map[ulid.ULID]uint32)
	oldBlockGen := epochToBlockGen(oldEpoch)

	// Partition entries so live RecNormalRuns can be read and written in
	// coalesced 1 MiB chunks off s.mu (1 Fdatasync per chunk instead of per run).
	var (
		liveNormals     []FooterEntry
		tombEntries     []FooterEntry
		manifestEntries []FooterEntry
		deltaEntries    []FooterEntry
		pruneRunIDs     = make([]ulid.ULID, 0, len(entries))
	)
	for _, e := range entries {
		switch e.RecordType {
		case RecNormalRun:
			pruneRunIDs = append(pruneRunIDs, e.RunID)
			oldLoc := EncodeColdLoc(targetID, e.PageOff, e.PageCnt, false, oldBlockGen)
			if cb.IsLive != nil && !cb.IsLive(e.RunID, e.Generation, oldLoc) {
				res.RecordsDropped++
				continue
			}
			liveNormals = append(liveNormals, e)
		case RecTombstoneBatch:
			tombEntries = append(tombEntries, e)
		case RecManifest:
			pruneRunIDs = append(pruneRunIDs, e.RunID)
			manifestEntries = append(manifestEntries, e)
		case RecDeltaSegment:
			pruneRunIDs = append(pruneRunIDs, e.RunID)
			deltaEntries = append(deltaEntries, e)
		}
	}

	// Step 1: Coalesced sequential Pread + coalesced off-lock batch Pwrite/Fdatasync
	// for all live RecNormalRuns.
	if len(liveNormals) > 0 {
		sort.Slice(liveNormals, func(i, j int) bool {
			return liveNormals[i].PageOff < liveNormals[j].PageOff
		})
		for _, e := range liveNormals {
			if e.PageOff == 0 || e.PageCnt == 0 || int(e.PageOff)+int(e.PageCnt) > BlockPages {
				return restoreOnErr(ErrCorruptData)
			}
		}

		type decodedNormal struct {
			oldLoc ColdLoc
			oldCnt uint16
			spec   batchRecordSpec
		}
		var readBuf []byte
		for i := 0; i < len(liveNormals); {
			chunkStart := int(liveNormals[i].PageOff)
			chunkEnd := chunkStart + int(liveNormals[i].PageCnt)
			j := i + 1
			for j < len(liveNormals) {
				nextStart := int(liveNormals[j].PageOff)
				nextEnd := nextStart + int(liveNormals[j].PageCnt)
				newEnd := max(chunkEnd, nextEnd)
				if newEnd-chunkStart > metaBatchMaxChunkPages {
					break
				}
				chunkEnd = newEnd
				j++
			}

			chunkStartTime := s.clock.MonoNow()
			needBytes := (chunkEnd - chunkStart) * PageSize
			if cap(readBuf) < needBytes {
				readBuf = make([]byte, needBytes)
			} else {
				readBuf = readBuf[:needBytes]
			}
			readBytes, err := s.readDefragPages(targetID, liveNormals[i:j], readBuf)
			if err != nil {
				return restoreOnErr(err)
			}

			decoded := make([]decodedNormal, 0, j-i)
			for k := i; k < j; k++ {
				e := liveNormals[k]
				relOff := (int(e.PageOff) - chunkStart) * PageSize
				frameLen := int(e.PageCnt) * PageSize
				rh, payload, err := verifyRecordFrame(readBuf[relOff : relOff+frameLen])
				if err != nil || rh.BlockEpoch != oldEpoch || rh.PageCount != e.PageCnt || rh.RecordType != RecNormalRun {
					return restoreOnErr(ErrCorruptData)
				}
				decoded = append(decoded, decodedNormal{
					oldLoc: EncodeColdLoc(targetID, e.PageOff, e.PageCnt, false, oldBlockGen),
					oldCnt: e.PageCnt,
					spec: batchRecordSpec{
						recType:        RecNormalRun,
						runID:          rh.RunID,
						gen:            rh.Generation,
						flags:          rh.Flags,
						summary:        rh.Summary,
						payload:        payload,
						pageCnt:        e.PageCnt,
						countLiveBytes: true,
					},
				})
			}

			// Write decoded records in bounded coalesced chunks (up to 1 MiB or
			// remaining active block space) using only writeMu across disk I/O,
			// releasing writeMu BEFORE invoking cb.Relocate.
			for off := 0; off < len(decoded); {
				s.writeMu.Lock()
				if err := s.checkWritable(); err != nil {
					s.writeMu.Unlock()
					return restoreOnErr(err)
				}

				firstPageCnt := decoded[off].spec.pageCnt
				s.mu.RLock()
				activeID := s.activeBlockID
				activeCursor := s.activeCursor
				activeEntryCnt := len(s.activeEntries)
				s.mu.RUnlock()

				if activeID != 0 {
					neededFooter := footerPagesForEntries(activeEntryCnt + 1)
					if int(activeCursor)+int(firstPageCnt) > BlockPages-int(neededFooter) {
						if err := s.sealActiveBlockWriteLocked(); err != nil {
							s.writeMu.Unlock()
							return restoreOnErr(err)
						}
						activeID = 0
					}
				}
				if activeID == 0 {
					if err := s.initStandardBlockWriteLocked(); err != nil {
						s.writeMu.Unlock()
						return restoreOnErr(err)
					}
					s.mu.RLock()
					activeCursor = s.activeCursor
					activeEntryCnt = len(s.activeEntries)
					s.mu.RUnlock()
				}

				var (
					subSpecs []batchRecordSpec
					subEnd   = off
					subBytes int
					subPages uint16
				)
				for subEnd < len(decoded) {
					sp := decoded[subEnd].spec
					frameBytes := int(sp.pageCnt) * PageSize
					if len(subSpecs) > 0 && subBytes+frameBytes > coldBatchWriteMaxBytes {
						break
					}
					neededFooter := footerPagesForEntries(activeEntryCnt + len(subSpecs) + 1)
					if int(activeCursor)+int(subPages)+int(sp.pageCnt) > BlockPages-int(neededFooter) {
						break
					}
					subSpecs = append(subSpecs, sp)
					subBytes += frameBytes
					subPages += sp.pageCnt
					subEnd++
				}

				written, err := s.flushStandardBatchChunkWriteLocked(subSpecs, nil)
				s.writeMu.Unlock()
				if err != nil {
					return restoreOnErr(err)
				}

				batch.recordCopy(s, int64(subBytes))
				var targetDecPages uint16
				for k, w := range written {
					dn := decoded[off+k]
					newLoc := EncodeColdLoc(w.blockID, w.pageOff, w.pageCnt, false, epochToBlockGen(w.blockEpoch))
					if cb.Relocate != nil && !cb.Relocate(dn.spec.runID, dn.spec.gen, dn.oldLoc, newLoc) {
						s.mu.Lock()
						s.decLiveBytesByEpochLocked(w.blockID, w.blockEpoch, w.pageCnt)
						s.mu.Unlock()
						if cb.IsLive != nil && cb.IsLive(dn.spec.runID, dn.spec.gen, dn.oldLoc) {
							s.mu.Lock()
							if targetDecPages > 0 {
								s.decLiveBytesByEpochLocked(targetID, oldEpoch, targetDecPages)
							}
							for rem := k + 1; rem < len(written); rem++ {
								rw := written[rem]
								s.decLiveBytesByEpochLocked(rw.blockID, rw.blockEpoch, rw.pageCnt)
							}
							s.mu.Unlock()
							return restoreOnErr(ErrDefragAborted)
						}
						res.RecordsDropped++
						continue
					}
					targetDecPages += dn.oldCnt
					res.RecordsRelocated++
					res.BytesCopied += int64(w.pageCnt) * PageSize
				}
				if targetDecPages > 0 {
					s.mu.Lock()
					s.decLiveBytesByEpochLocked(targetID, oldEpoch, targetDecPages)
					s.mu.Unlock()
				}
				off = subEnd
			}

			if err := s.paceDefrag(int64(readBytes), s.clock.MonoNow()-chunkStartTime); err != nil {
				return restoreOnErr(err)
			}
			i = j
		}
	}

	// Step 2: Inspect RecTombstoneBatch entries to collect still-needed tombstones
	// and all tombstone runIDs in targetID for post-recycle index pruning.
	var pruneTombRunIDs []ulid.ULID
	for _, e := range tombEntries {
		// Never drop tombstones that may still suppress dead records sitting
		// in other non-free blocks (e.g. 60%-live sleeper blocks).
		_, payload, err := s.readRecordFrame(targetID, oldEpoch, e.PageOff, e.PageCnt)
		if err != nil {
			return restoreOnErr(err)
		}
		tsEntries, err := decodeTombstoneBatch(payload)
		if err != nil {
			return restoreOnErr(err)
		}
		for _, te := range tsEntries {
			pruneTombRunIDs = append(pruneTombRunIDs, te.RunID)
			needed := otherRunBlocksExist
			if cb.IsTombstoneNeeded != nil {
				needed = cb.IsTombstoneNeeded(te.RunID, te.Generation)
			}
			if needed {
				if prev, ok := neededTombstones[te.RunID]; !ok || te.Generation > prev {
					neededTombstones[te.RunID] = te.Generation
				}
			}
		}
	}

	// a file full of required tombstones has zero live bytes.  moving
	// them can seal another eligible file and wake the worker forever.
	if batch != nil && len(tombEntries) == len(entries) && len(neededTombstones) >= MaxTombstonesPerPage*BlockPages/2 {
		s.mu.Lock()
		meta.tombRetrySec = s.nowSec() + 60
		meta.State = BlockSealed
		s.mu.Unlock()
		return DefragResult{}, ErrNoEligibleBlock
	}

	// Step 3: Relocate live RecManifest entries off s.mu.
	//
	// keepDeadManifest reports whether the manifest e must stay in targetID
	// although its record is not live.  a manifest of a run that is not live
	// can be the newest copy of a deleted run, which Recover reads after a
	// crash until a durable tombstone covers it.
	keepDeadManifest := func(e FooterEntry) bool {
		if cb.LookupCurrentLoc != nil {
			if _, _, runLive := cb.LookupCurrentLoc(e.RunID); runLive {
				return false
			}
		}
		return s.deadRecordNeeded(e.RunID, e.Generation)
	}
	for _, e := range manifestEntries {
		oldLoc := EncodeColdLoc(targetID, e.PageOff, e.PageCnt, true, oldBlockGen)
		if cb.IsLive != nil {
			if !cb.IsLive(e.RunID, e.Generation, oldLoc) {
				if keepDeadManifest(e) {
					return restoreOnErr(ErrDefragAborted)
				}
				res.RecordsDropped++
				continue
			}
		} else {
			s.mu.RLock()
			_, stillLive := s.largeRuns[oldLoc]
			s.mu.RUnlock()
			if !stillLive {
				res.RecordsDropped++
				continue
			}
		}

		startTime := s.clock.MonoNow()
		rh, payload, err := s.readRecordFrame(targetID, oldEpoch, e.PageOff, e.PageCnt)
		if err != nil {
			return restoreOnErr(err)
		}

		s.writeMu.Lock()
		s.mu.RLock()
		if err := s.checkWritableLocked(); err != nil {
			s.mu.RUnlock()
			s.writeMu.Unlock()
			return restoreOnErr(err)
		}
		oldAcct, hasOldAcct := s.largeRuns[oldLoc]
		hasPeer := hasOldAcct && oldAcct.relocPeer != 0
		s.mu.RUnlock()
		if !hasOldAcct {
			s.writeMu.Unlock()
			if cb.IsLive != nil && (cb.IsLive(e.RunID, e.Generation, oldLoc) || keepDeadManifest(e)) {
				return restoreOnErr(ErrDefragAborted)
			}
			res.RecordsDropped++
			continue
		}
		if hasPeer {
			s.writeMu.Unlock()
			return restoreOnErr(ErrDefragAborted)
		}

		newBID, newBEpoch, newPOff, newPCnt, err := s.appendStandardRecordWriteLocked(
			RecManifest, rh.RunID, rh.Generation, rh.Flags, &rh.Summary, payload, true,
		)
		if err != nil {
			s.writeMu.Unlock()
			return restoreOnErr(err)
		}
		batch.recordCopy(s, int64(newPCnt)*PageSize)
		newLoc := EncodeColdLoc(newBID, newPOff, newPCnt, true, epochToBlockGen(newBEpoch))

		// Register newLoc as a linked relocation peer BEFORE releasing writeMu
		// so concurrent DeleteRun(newLoc), AppendDelta(newLoc), or
		// PinRunBlocks(newLoc) during cb.Relocate see valid accounting.
		s.mu.Lock()
		newAcct := &largeRunAccounting{
			RunID:         oldAcct.RunID,
			ManifestLoc:   newLoc,
			Generation:    oldAcct.Generation,
			JumboBlocks:   append([]BlockRef(nil), oldAcct.JumboBlocks...),
			DeltaRefs:     append([]deltaBlockRef(nil), oldAcct.DeltaRefs...),
			relocPeer:     oldLoc,
			isRelocTarget: true,
		}
		oldAcct.relocPeer = newLoc
		s.putLargeRunLocked(newLoc, newAcct)
		s.mu.Unlock()
		s.writeMu.Unlock()

		if cb.Relocate != nil && !cb.Relocate(rh.RunID, rh.Generation, oldLoc, newLoc) {
			s.mu.Lock()
			s.decLiveBytesByEpochLocked(newBID, newBEpoch, newPCnt)
			if curNew, ok := s.largeRuns[newLoc]; ok && curNew == newAcct {
				curNew.relocPeer = 0
				s.deleteLargeRunLocked(newLoc)
			}
			if curOld, ok := s.largeRuns[oldLoc]; ok && curOld == oldAcct {
				curOld.relocPeer = 0
			}
			s.mu.Unlock()
			if cb.IsLive != nil && (cb.IsLive(rh.RunID, rh.Generation, oldLoc) || keepDeadManifest(e)) {
				return restoreOnErr(ErrDefragAborted)
			}
			res.RecordsDropped++
			continue
		}

		s.mu.Lock()
		s.decLiveBytesByEpochLocked(targetID, oldEpoch, e.PageCnt)
		if curOld, ok := s.largeRuns[oldLoc]; ok && curOld == oldAcct {
			curOld.relocPeer = 0
			s.deleteLargeRunLocked(oldLoc)
		}
		if curNew, ok := s.largeRuns[newLoc]; ok && curNew == newAcct {
			curNew.relocPeer = 0
			curNew.isRelocTarget = false
		}
		s.mu.Unlock()
		copied := int64(newPCnt) * PageSize
		res.RecordsRelocated++
		res.BytesCopied += copied
		if err := s.paceDefrag(copied, s.clock.MonoNow()-startTime); err != nil {
			return restoreOnErr(err)
		}
	}

	// Step 4: Safe Back-Pointer Defrag for live RecDeltaSegment entries.
	findDeltaSeg := func(m *parsedManifest, pageOff uint16) int {
		for i, seg := range m.Segments {
			if seg.Flags&SegFlagDelta != 0 &&
				seg.BlockID == targetID &&
				seg.BlockEpoch == (oldEpoch&MaxSegmentEpoch) &&
				seg.PageOff == pageOff {
				return i
			}
		}
		return -1
	}

	for _, e := range deltaEntries {
		// Resolve the current live Manifest for e.RunID; if it still points
		// to this DeltaSegment in targetID@oldEpoch, copy the delta into the
		// active block and rewrite an updated Manifest pointing to the new
		// delta location before recycling targetID. If Relocate loses a race
		// to a concurrent AppendDelta/FlushRun, retry against the updated
		// Manifest and abort defrag (restoring BlockSealed) if still
		// referenced so targetID is NEVER recycled while referenced.
		lookupDeltaOwner := func() (ColdLoc, uint32, bool) {
			if cb.LookupCurrentLoc != nil {
				return cb.LookupCurrentLoc(e.RunID)
			}
			s.mu.RLock()
			loc, gen, ok := s.lookupLargeRunByDeltaLocked(e.RunID, targetID, oldEpoch, e.PageOff)
			s.mu.RUnlock()
			return loc, gen, ok
		}

		// checkInFlightDeltaOwner guards against dropping a freshly written
		// RecDeltaSegment while a concurrent FlushRun/AppendDelta is in
		// TierFlushing (its new Manifest is already in s.largeRuns or still
		// inside AppendDelta's writeMu, while RunIndex still points to oldLoc).
		checkInFlightDeltaOwner := func(curManLoc ColdLoc, curLive bool) bool {
			// When the run is not live, the newest Manifest on disk can still
			// reference this delta (even if a stale durable tombstone covers the
			// delta's creation generation). Until every pending tombstone for
			// runID is durable and a durable tombstone covers e.Generation,
			// recycling the delta would make Recover fail for the run after a crash.
			if !curLive && s.deadRecordNeeded(e.RunID, e.Generation) {
				return true
			}
			s.writeMu.Lock()
			s.mu.RLock()
			acctLoc, acctGen, hasAcct := s.lookupLargeRunByDeltaLocked(e.RunID, targetID, oldEpoch, e.PageOff)
			s.mu.RUnlock()
			s.writeMu.Unlock()
			if !hasAcct {
				return false
			}
			if curLive && curManLoc != acctLoc {
				return true
			}
			if cb.IsLive != nil && cb.IsLive(e.RunID, acctGen, acctLoc) {
				return true
			}
			return false
		}

		readCurrentManifest := func(curManLoc ColdLoc) (manBID uint32, manEpoch uint64, manPCnt uint16, curMan *parsedManifest, stale bool, rErr error) {
			manBID, manPOff, manPCnt, _, manBGen := DecodeColdLoc(curManLoc)
			slot, epoch, pErr := s.pinBlockForRead(manBID, manBGen)
			if pErr != nil {
				if errors.Is(pErr, ErrInvalidColdLoc) {
					return 0, 0, 0, nil, true, nil
				}
				return 0, 0, 0, nil, false, pErr
			}
			curMan, rErr = s.readManifest(manBID, epoch, manPOff, manPCnt)
			s.unpinBlockForRead(slot)
			return manBID, epoch, manPCnt, curMan, false, rErr
		}

		curManLoc, curGen, live := lookupDeltaOwner()
		if !live || curManLoc.IsZero() || !curManLoc.IsManifest() {
			if checkInFlightDeltaOwner(curManLoc, live) {
				return restoreOnErr(ErrDefragAborted)
			}
			res.RecordsDropped++
			continue
		}

		manBID, manEpoch, manPCnt, curMan, stale, err := readCurrentManifest(curManLoc)
		if err != nil {
			return restoreOnErr(err)
		}
		if stale {
			// Re-check once in case curManLoc raced with another update.
			curManLoc, curGen, live = lookupDeltaOwner()
			if !live || curManLoc.IsZero() || !curManLoc.IsManifest() {
				if checkInFlightDeltaOwner(curManLoc, live) {
					return restoreOnErr(ErrDefragAborted)
				}
				res.RecordsDropped++
				continue
			}
			manBID, manEpoch, manPCnt, curMan, stale, err = readCurrentManifest(curManLoc)
			if err != nil {
				return restoreOnErr(err)
			}
			if stale {
				return restoreOnErr(ErrDefragAborted)
			}
		}

		segIdx := findDeltaSeg(curMan, e.PageOff)
		if segIdx < 0 {
			if checkInFlightDeltaOwner(curManLoc, live) {
				return restoreOnErr(ErrDefragAborted)
			}
			res.RecordsDropped++
			continue
		}

		startTime := s.clock.MonoNow()
		// Read the live delta payload from targetID once.
		_, deltaPayload, err := s.readRecordFrame(targetID, oldEpoch, e.PageOff, e.PageCnt)
		if err != nil {
			return restoreOnErr(err)
		}

		// Write relocated RecDeltaSegment once into active block off s.mu.
		s.writeMu.Lock()
		if err := s.checkWritable(); err != nil {
			s.writeMu.Unlock()
			return restoreOnErr(err)
		}
		newDBID, newDEpoch, newDPOff, newDPCnt, err := s.appendStandardRecordWriteLocked(
			RecDeltaSegment, e.RunID, curGen, e.Flags, &Summary{}, deltaPayload, true,
		)
		s.writeMu.Unlock()
		if err != nil {
			return restoreOnErr(err)
		}

		batch.recordCopy(s, int64(newDPCnt)*PageSize)
		const maxDeltaRelocateAttempts = 4 // 1 initial + 3 retries
		relocated := false
		dropped := false
		for attempt := 0; attempt < maxDeltaRelocateAttempts; attempt++ {
			curMan.Segments[segIdx] = SegmentEntry{
				BlockID:    newDBID,
				PageOff:    newDPOff,
				PageCnt:    newDPCnt,
				Flags:      SegFlagDelta,
				BlockEpoch: newDEpoch,
			}
			newManPayload, err := encodeManifestPayload(curMan)
			if err != nil {
				s.mu.Lock()
				s.decLiveBytesByEpochLocked(newDBID, newDEpoch, newDPCnt)
				s.mu.Unlock()
				return restoreOnErr(err)
			}

			s.writeMu.Lock()
			s.mu.RLock()
			if err := s.checkWritableLocked(); err != nil {
				s.mu.RUnlock()
				s.writeMu.Unlock()
				s.mu.Lock()
				s.decLiveBytesByEpochLocked(newDBID, newDEpoch, newDPCnt)
				s.mu.Unlock()
				return restoreOnErr(err)
			}
			oldAcct, hasOldAcct := s.largeRuns[curManLoc]
			canRelocate := hasOldAcct && oldAcct.relocPeer == 0
			s.mu.RUnlock()

			var (
				newMBID   uint32
				newMEpoch uint64
				newMPOff  uint16
				newMPCnt  uint16
				newManLoc ColdLoc
				newAcct   *largeRunAccounting
			)
			if canRelocate {
				newMBID, newMEpoch, newMPOff, newMPCnt, err = s.appendStandardRecordWriteLocked(
					RecManifest, e.RunID, curGen, 0, &curMan.Summary, newManPayload, true,
				)
				if err != nil {
					s.writeMu.Unlock()
					s.mu.Lock()
					s.decLiveBytesByEpochLocked(newDBID, newDEpoch, newDPCnt)
					s.mu.Unlock()
					return restoreOnErr(err)
				}
				batch.recordCopy(s, int64(newMPCnt)*PageSize)
				newManLoc = EncodeColdLoc(newMBID, newMPOff, newMPCnt, true, epochToBlockGen(newMEpoch))

				s.mu.Lock()
				newDeltas := append([]deltaBlockRef(nil), oldAcct.DeltaRefs...)
				replaced := false
				for i, dr := range newDeltas {
					if dr.BlockID == targetID && dr.BlockEpoch == oldEpoch && dr.PageOff == e.PageOff {
						newDeltas[i] = deltaBlockRef{
							BlockID:    newDBID,
							BlockEpoch: newDEpoch,
							PageOff:    newDPOff,
							PageCnt:    newDPCnt,
						}
						replaced = true
						break
					}
				}
				if !replaced {
					newDeltas = append(newDeltas, deltaBlockRef{
						BlockID:    newDBID,
						BlockEpoch: newDEpoch,
						PageOff:    newDPOff,
						PageCnt:    newDPCnt,
					})
				}
				// Register newManLoc as a linked relocation peer BEFORE
				// releasing writeMu so concurrent DeleteRun/AppendDelta/PinRunBlocks
				// on newManLoc during cb.Relocate see valid accounting.
				newAcct = &largeRunAccounting{
					RunID:         oldAcct.RunID,
					ManifestLoc:   newManLoc,
					Generation:    curGen,
					JumboBlocks:   append([]BlockRef(nil), oldAcct.JumboBlocks...),
					DeltaRefs:     newDeltas,
					relocPeer:     curManLoc,
					isRelocTarget: true,
				}
				oldAcct.relocPeer = newManLoc
				s.putLargeRunLocked(newManLoc, newAcct)
				s.mu.Unlock()
			}
			s.writeMu.Unlock()

			if canRelocate && (cb.Relocate == nil || cb.Relocate(e.RunID, curGen, curManLoc, newManLoc)) {
				// Old Manifest and old DeltaSegment are superseded; finalize
				// per-ColdLoc LargeRunBlocks accounting.
				s.mu.Lock()
				s.decLiveBytesByEpochLocked(manBID, manEpoch, manPCnt)
				s.decLiveBytesByEpochLocked(targetID, oldEpoch, e.PageCnt)
				if curOld, ok := s.largeRuns[curManLoc]; ok && curOld == oldAcct {
					curOld.relocPeer = 0
					s.deleteLargeRunLocked(curManLoc)
				}
				if curNew, ok := s.largeRuns[newManLoc]; ok && curNew == newAcct {
					curNew.relocPeer = 0
					curNew.isRelocTarget = false
				}
				s.mu.Unlock()

				copied := int64(newDPCnt+newMPCnt) * PageSize
				res.DeltasRelocated++
				res.BytesCopied += copied
				relocated = true
				if err := s.paceDefrag(copied, s.clock.MonoNow()-startTime); err != nil {
					return restoreOnErr(err)
				}
				break
			}

			// Relocate returned false (or curManLoc was concurrently invalidated):
			// discard any aborted Manifest write and re-check whether the run
			// still references targetID@oldEpoch.
			if canRelocate {
				s.mu.Lock()
				s.decLiveBytesByEpochLocked(newMBID, newMEpoch, newMPCnt)
				if curNew, ok := s.largeRuns[newManLoc]; ok && curNew == newAcct {
					curNew.relocPeer = 0
					s.deleteLargeRunLocked(newManLoc)
				}
				if curOld, ok := s.largeRuns[curManLoc]; ok && curOld == oldAcct {
					curOld.relocPeer = 0
				}
				s.mu.Unlock()
			}

			curManLoc, curGen, live = lookupDeltaOwner()
			if !live || curManLoc.IsZero() || !curManLoc.IsManifest() {
				if checkInFlightDeltaOwner(curManLoc, live) {
					s.mu.Lock()
					s.decLiveBytesByEpochLocked(newDBID, newDEpoch, newDPCnt)
					s.mu.Unlock()
					return restoreOnErr(ErrDefragAborted)
				}
				s.mu.Lock()
				s.decLiveBytesByEpochLocked(newDBID, newDEpoch, newDPCnt)
				s.mu.Unlock()
				res.RecordsDropped++
				dropped = true
				break
			}
			manBID, manEpoch, manPCnt, curMan, stale, err = readCurrentManifest(curManLoc)
			if err != nil {
				s.mu.Lock()
				s.decLiveBytesByEpochLocked(newDBID, newDEpoch, newDPCnt)
				s.mu.Unlock()
				return restoreOnErr(err)
			}
			if stale {
				// Manifest moved again concurrently; abort cleanly if retries exhausted.
				if attempt == maxDeltaRelocateAttempts-1 {
					break
				}
				s.mu.Lock()
				s.decLiveBytesByEpochLocked(newDBID, newDEpoch, newDPCnt)
				s.mu.Unlock()
				return restoreOnErr(ErrDefragAborted)
			}
			segIdx = findDeltaSeg(curMan, e.PageOff)
			if segIdx < 0 {
				if checkInFlightDeltaOwner(curManLoc, live) {
					s.mu.Lock()
					s.decLiveBytesByEpochLocked(newDBID, newDEpoch, newDPCnt)
					s.mu.Unlock()
					return restoreOnErr(ErrDefragAborted)
				}
				s.mu.Lock()
				s.decLiveBytesByEpochLocked(newDBID, newDEpoch, newDPCnt)
				s.mu.Unlock()
				res.RecordsDropped++
				dropped = true
				break
			}
		}
		if !relocated && !dropped {
			// Live Manifest still references targetID@oldEpoch after retries.
			// Never recycle targetID while referenced!
			s.mu.Lock()
			s.decLiveBytesByEpochLocked(newDBID, newDEpoch, newDPCnt)
			s.mu.Unlock()
			return restoreOnErr(ErrDefragAborted)
		}
	}

	// Step 5: Re-write and Fdatasync any still-needed tombstones to the active
	// block in coalesced batches BEFORE recycling targetID so a crash can never
	// resurrect deleted runs whose older records still sit in other blocks.
	if len(neededTombstones) > 0 {
		preserved := make([]TombstoneEntry, 0, len(neededTombstones))
		for runID, gen := range neededTombstones {
			preserved = append(preserved, TombstoneEntry{RunID: runID, Generation: gen})
		}
		sort.Slice(preserved, func(i, j int) bool {
			return bytes.Compare(preserved[i].RunID[:], preserved[j].RunID[:]) < 0
		})
		s.writeMu.Lock()
		if err := s.checkWritable(); err != nil {
			s.writeMu.Unlock()
			return restoreOnErr(err)
		}
		err := s.writeTombstonePagesWriteLocked(preserved, nil)
		s.writeMu.Unlock()
		if err != nil {
			return restoreOnErr(err)
		}
		res.TombstonesPreserved = len(preserved)
	}

	// Step 6: Recycle targetID with BlockEpoch++ (off s.mu) so Tombstone GC
	// sees IsBlockRecycled == true.  this step does not take writeMu, so
	// writers never wait while it waits for readers of targetID.
	s.mu.Lock()
	if err := s.checkWritableLocked(); err != nil {
		if m, ok := s.blocks[targetID]; ok && m.State == BlockDefragging {
			m.State = BlockSealed
		}
		s.mu.Unlock()
		return DefragResult{}, err
	}
	m, ok := s.blocks[targetID]
	if !ok || m.State != BlockDefragging {
		s.mu.Unlock()
		return DefragResult{}, ErrDefragAborted
	}
	if m.PinnedCount > 0 {
		m.State = BlockSealed
		s.mu.Unlock()
		return DefragResult{}, ErrDefragAborted
	}
	m.recycling = true
	s.mu.Unlock()

	s.waitBlockReadUnpinned(m)

	newEpoch, err := s.recycleClaimedBlock(m, pruneRunIDs, pruneTombRunIDs)
	if err != nil {
		s.mu.Lock()
		m.recycling = false
		if cur, exists := s.blocks[targetID]; exists && cur.State == BlockDefragging {
			cur.State = BlockSealed
		}
		s.mu.Unlock()
		return DefragResult{}, err
	}

	s.mu.Lock()
	s.defraggedBlocks++
	s.mu.Unlock()
	res.NewEpoch = newEpoch
	return res, nil
}

// deadRecordNeeded reports whether a record of runID at gen must stay on disk
// after the run is no longer live.  until every pending tombstone of runID is
// durable and a durable tombstone covers gen, Recover reads the record after a
// crash and fails if its block was recycled.
func (s *Store) deadRecordNeeded(runID ulid.ULID, gen uint32) bool {
	return s.hasPendingTombstone(runID) || !s.hasDurableTombstone(runID, gen)
}

// hasDurableTombstone reports whether a durable tombstone deletes runID at gen
// or later.
func (s *Store) hasDurableTombstone(runID ulid.ULID, gen uint32) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	found := false
	s.tombBlockIdx.forEach(runID, func(_ uint32, tombGen uint32) bool {
		if tombGen >= gen {
			found = true
			return false
		}
		return true
	})
	return found
}

func (s *Store) readSealedBlockFooter(blockID uint32, wantEpoch uint64) ([]FooterEntry, error) {
	h, err := s.acquireHandle(blockID)
	if err != nil {
		return nil, err
	}
	defer s.releaseHandle(h)

	page1023 := make([]byte, PageSize)
	n, err := s.io.Pread(h.file, page1023, int64(BlockPages-1)*PageSize)
	if err != nil || n != PageSize {
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		return nil, ErrCorruptData
	}
	bt, err := decodeBlockTrailer(page1023)
	if err != nil || bt.BlockEpoch != wantEpoch {
		return nil, ErrCorruptData
	}
	footerBuf := page1023
	if bt.FooterPageCount > 1 {
		extra := int(bt.FooterPageCount-1) * PageSize
		footerBuf = make([]byte, int(bt.FooterPageCount)*PageSize)
		startPage := BlockPages - int(bt.FooterPageCount)
		n2, err := s.io.Pread(h.file, footerBuf[:extra], int64(startPage)*PageSize)
		if err != nil || n2 != extra {
			if err != nil && !errors.Is(err, io.EOF) {
				return nil, err
			}
			return nil, ErrCorruptData
		}
		copy(footerBuf[extra:], page1023)
	}
	adviseDontNeed(h.file, 0, 0)
	return decodeFooterEntries(footerBuf, bt)
}
