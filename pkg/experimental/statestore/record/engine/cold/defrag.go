package cold

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/oklog/ulid/v2"
)

// BlockState tracks the lifecycle state of a cold segment.
type BlockState uint8

const (
	BlockFree BlockState = iota
	BlockActive
	BlockSealed
	BlockJumbo
	BlockDefragging
)

// BlockRef uniquely identifies a coldlog segment for Tombstone GC tracking.
type BlockRef struct {
	BlockID    uint64
	BlockEpoch uint64
}

// BlockMeta is the per-segment metadata snapshot returned by BlockMetaCopy.
type BlockMeta struct {
	BlockID     uint64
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
// without holding any RunCold* or ColdLog* locks across callbacks.
type DefragCallbacks struct {
	// IsLive reports whether (runID, gen, oldLoc) is still the live cold record
	// for runID. If nil, all non-tombstoned records found are treated as live.
	IsLive func(runID ulid.ULID, gen uint32, oldLoc ColdLoc) bool

	// LookupCurrentLoc resolves the authoritative (ColdLoc, Generation, ok) for
	// runID. Used for safe RecDeltaSegment back-pointer defragmentation.
	LookupCurrentLoc func(runID ulid.ULID) (loc ColdLoc, gen uint32, ok bool)

	// Relocate atomically updates RunIndex[runID] from (gen, oldLoc) to newLoc.
	// Returning false signals that runID was concurrently updated, deleted, or
	// is temporarily un-relocatable (e.g. TierFlushing).
	Relocate func(runID ulid.ULID, gen uint32, oldLoc, newLoc ColdLoc) bool

	// IsTombstoneNeeded reports whether a RecTombstoneBatch entry (runID, gen)
	// must be preserved before recycling the tombstone segment.
	IsTombstoneNeeded func(runID ulid.ULID, gen uint32) bool
}

// DefragResult summarizes one completed DefragNext cycle.
type DefragResult struct {
	BlockID             uint64
	OldEpoch            uint64
	NewEpoch            uint64
	RecordsRelocated    int
	DeltasRelocated     int
	RecordsDropped      int
	TombstonesPreserved int
	BytesCopied         int64
}

// IsBlockRecycled reports whether the segment identified by ref has been
// physically unlinked and removed from coldlog.
func (s *Store) IsBlockRecycled(ref BlockRef) bool {
	if s.clog == nil || ref.BlockID == 0 {
		return false
	}
	_, exists := s.clog.SegmentInfo(ref.BlockID)
	return !exists
}

// DefragEligible lists unpinned sealed segments in order of live bytes and segment ID.
func (s *Store) DefragEligible() []uint64 {
	s.reconcileRecycledSegments()
	if s.clog == nil {
		return nil
	}
	now := s.nowSec()
	segs := s.clog.ListSegments()

	var cands []defragCandidate
	s.mu.RLock()
	curRecycleGen := s.runSegRecycleGen
	for _, info := range segs {
		m := s.segMeta[info.SegmentID]
		if !s.segDefragEligibleLocked(info, m, now, curRecycleGen) {
			continue
		}
		var liveBytes uint64
		if m != nil {
			liveBytes = m.liveBytes
		}
		cands = append(cands, defragCandidate{
			ref: BlockRef{BlockID: info.SegmentID, BlockEpoch: info.SegmentID},
			key: liveBytes,
		})
	}
	s.mu.RUnlock()

	sort.Slice(cands, func(i, j int) bool { return cands[i].before(cands[j]) })
	out := make([]uint64, len(cands))
	for i, c := range cands {
		out[i] = c.ref.BlockID
	}
	return out
}

func (s *Store) sparsestEligible() (uint64, bool) {
	now := s.nowSec()
	segs := s.clog.ListSegments()

	var (
		bestID    uint64
		bestLive  uint64
		foundBest bool
	)
	s.mu.RLock()
	curRecycleGen := s.runSegRecycleGen
	for _, info := range segs {
		m := s.segMeta[info.SegmentID]
		if !s.segDefragEligibleLocked(info, m, now, curRecycleGen) {
			continue
		}
		var live uint64
		if m != nil {
			live = m.liveBytes
		}
		if !foundBest || live < bestLive || (live == bestLive && info.SegmentID < bestID) {
			bestID = info.SegmentID
			bestLive = live
			foundBest = true
		}
	}
	s.mu.RUnlock()
	return bestID, foundBest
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

// DefragOneBlock relocates live records and required tombstones out of the
// sparsest eligible sealed segment before committing coldlog relocation.
func (s *Store) DefragOneBlock(cb DefragCallbacks) (DefragResult, error) {
	return s.DefragNext(cb, nil)
}

// DefragNext relocates one sealed segment using off-lock coldlog BeginRelocate /
// ForEachRecordMeta / CommitRelocate / AbortRelocate. Holds zero RunCold* and
// zero ColdLog* locks across all DefragCallbacks.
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

	if err := s.checkWritable(); err != nil {
		return DefragResult{}, err
	}

	// Reconcile any pin-deferred deletes before evaluating HasOnDiskBlocks or
	// selecting the next defrag candidate.
	s.reconcileRecycledSegments()

	if batch == nil {
		if _, err := s.RecycleFreedBlocks(); err != nil {
			return DefragResult{}, err
		}
	} else if batch.next == batch.count {
		batch.fill(s)
	}

	var (
		targetID uint64
		found    bool
	)
	if batch == nil {
		targetID, found = s.sparsestEligible()
	} else {
		targetID, found = batch.take(s)
	}
	if !found {
		return DefragResult{}, ErrNoEligibleBlock
	}

	// Pin target segment in coldlog via BeginRelocate (refcounted relocPin).
	relocHandle, err := s.clog.BeginRelocate(targetID)
	if err != nil {
		if errors.Is(err, coldlog.ErrSegmentNotFound) ||
			errors.Is(err, coldlog.ErrSegmentNotSealed) ||
			errors.Is(err, coldlog.ErrSegmentRelocating) {
			return DefragResult{}, ErrNoEligibleBlock
		}
		return DefragResult{}, s.mapColdLogWriteErr(err)
	}
	committed := false
	defer func() {
		if !committed {
			relocHandle.Abort()
		}
	}()

	s.mu.Lock()
	if err := s.checkWritableLocked(); err != nil {
		s.mu.Unlock()
		return DefragResult{}, err
	}
	segInfo := relocHandle.Info()
	m := s.ensureSegMetaLocked(targetID, segInfo.StreamKind, segInfo.Flags&coldlog.SegFlagOversizedSingle != 0)
	if m.defragging || m.eligibleGC {
		s.mu.Unlock()
		return DefragResult{}, ErrNoEligibleBlock
	}
	m.defragging = true
	otherRunSegsExist := cb.IsTombstoneNeeded == nil && s.hasOtherRunSegsLocked(targetID)
	startRecycleGen := s.runSegRecycleGen
	s.mu.Unlock()

	defer func() {
		if !committed {
			s.mu.Lock()
			if cur, ok := s.segMeta[targetID]; ok {
				cur.defragging = false
			}
			s.mu.Unlock()
		}
	}()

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

	type metaItem struct {
		entry    coldlog.RecordMetaEntry
		recType  RecordType
		recFlags uint8
		runID    ulid.ULID
		gen      uint32
		summary  Summary
		pageOff  uint16
		pageCnt  uint16
		aligned  uint64
	}

	var (
		allCount        int
		liveNormals     []metaItem
		tombEntries     []metaItem
		manifestEntries []metaItem
		deltaEntries    []metaItem
		pruneRunIDs     []ulid.ULID
	)

	res := DefragResult{
		BlockID:  targetID,
		OldEpoch: targetID,
		NewEpoch: targetID + 1,
	}

	ctx := context.Background()
	// Phase 1: Scan ONLY the Meta Index Block (zero payload reads for dead records,
	// zero RunCold* and ColdLog* locks across callbacks).
	if err := relocHandle.ForEachRecordMeta(ctx, func(e coldlog.RecordMetaEntry) error {
		allCount++
		rt, rf := unpackRecordFlags(e.Flags)
		alignedBytes := alignUpPage64(uint64(e.Ref.Length))
		pageOff := uint16(e.Ref.Offset / PageSize)
		pageCnt := uint16(alignedBytes / PageSize)

		switch rt {
		case RecTombstoneBatch:
			tombEntries = append(tombEntries, metaItem{
				entry:    e,
				recType:  rt,
				recFlags: rf,
				pageOff:  pageOff,
				pageCnt:  pageCnt,
				aligned:  alignedBytes,
			})
		case RecNormalRun:
			runID, gen, sum, decErr := decodeRunRecordMeta(e.Meta)
			if decErr != nil {
				return s.latchHaltBoth(decErr)
			}
			pruneRunIDs = append(pruneRunIDs, runID)
			oldLoc := EncodeColdLoc(targetID, pageOff, pageCnt, false, false)
			if cb.IsLive != nil && !cb.IsLive(runID, gen, oldLoc) {
				res.RecordsDropped++
				return nil
			}
			liveNormals = append(liveNormals, metaItem{
				entry:    e,
				recType:  rt,
				recFlags: rf,
				runID:    runID,
				gen:      gen,
				summary:  sum,
				pageOff:  pageOff,
				pageCnt:  pageCnt,
				aligned:  alignedBytes,
			})
		case RecManifest:
			runID, gen, sum, decErr := decodeRunRecordMeta(e.Meta)
			if decErr != nil {
				return s.latchHaltBoth(decErr)
			}
			pruneRunIDs = append(pruneRunIDs, runID)
			manifestEntries = append(manifestEntries, metaItem{
				entry:    e,
				recType:  rt,
				recFlags: rf,
				runID:    runID,
				gen:      gen,
				summary:  sum,
				pageOff:  pageOff,
				pageCnt:  pageCnt,
				aligned:  alignedBytes,
			})
		case RecDeltaSegment:
			runID, gen, sum, decErr := decodeRunRecordMeta(e.Meta)
			if decErr != nil {
				return s.latchHaltBoth(decErr)
			}
			pruneRunIDs = append(pruneRunIDs, runID)
			deltaEntries = append(deltaEntries, metaItem{
				entry:    e,
				recType:  rt,
				recFlags: rf,
				runID:    runID,
				gen:      gen,
				summary:  sum,
				pageOff:  pageOff,
				pageCnt:  pageCnt,
				aligned:  alignedBytes,
			})
		default:
			return s.latchHaltBoth(ErrCorruptData)
		}
		return nil
	}); err != nil {
		return DefragResult{}, s.mapColdLogReadErr(err)
	}

	// Step 1: Relocate live RecNormalRun entries in bounded coalesced chunks.
	if len(liveNormals) > 0 {
		type relocatedNormal struct {
			item    metaItem
			oldLoc  ColdLoc
			newRef  coldlog.PayloadRef
			newLoc  ColdLoc
			newOver bool
			newAlgn uint64
		}

		for i := 0; i < len(liveNormals); {
			chunkStart := s.clock.MonoNow()
			type loadedNormal struct {
				item    metaItem
				payload []byte
			}
			var loaded []loadedNormal
			var chunkBytes uint64
			for i < len(liveNormals) {
				it := liveNormals[i]
				if len(loaded) > 0 && chunkBytes+it.aligned > coldBatchWriteMaxBytes {
					break
				}
				payload, rErr := s.clog.ReadPayload(ctx, 0, it.entry.Ref)
				if rErr != nil {
					return DefragResult{}, s.mapColdLogReadErr(rErr)
				}
				loaded = append(loaded, loadedNormal{item: it, payload: payload})
				chunkBytes += it.aligned
				i++
			}

			// Write chunk under writeMu, then Sync, then release writeMu BEFORE cb.Relocate.
			written := make([]relocatedNormal, 0, len(loaded))
			if err := func() error {
				s.writeMu.Lock()
				defer s.writeMu.Unlock()
				if err := s.checkWritable(); err != nil {
					return err
				}
				for _, ln := range loaded {
					meta36 := encodeRunRecordMeta(ln.item.runID, ln.item.gen, ln.item.summary)
					walSeq := summaryFlushedLSN(ln.item.summary)
					ref, wErr := s.clog.AppendPageAligned(StreamKindRunData, walSeq, packRecordFlags(RecNormalRun, ln.item.recFlags), meta36[:], ln.payload)
					if wErr != nil {
						return s.mapColdLogWriteErr(wErr)
					}
					newLoc, newOver, newAlgn := s.locFromPayloadRef(ref, false)
					written = append(written, relocatedNormal{
						item:    ln.item,
						oldLoc:  EncodeColdLoc(targetID, ln.item.pageOff, ln.item.pageCnt, false, false),
						newRef:  ref,
						newLoc:  newLoc,
						newOver: newOver,
						newAlgn: newAlgn,
					})
				}
				if err := s.clog.Sync(StreamKindRunData); err != nil {
					return s.mapColdLogWriteErr(err)
				}
				s.mu.Lock()
				for _, w := range written {
					s.addLiveBytesLocked(w.newRef.SegmentID, StreamKindRunData, w.newOver, w.newAlgn)
					if err := s.recordRunSegLocked(w.item.runID, w.newRef.SegmentID); err != nil {
						s.mu.Unlock()
						return s.latchHalt(err)
					}
					s.maybeKickRotationLocked(w.newRef.SegmentID, StreamKindRunData)
				}
				s.mu.Unlock()
				return nil
			}(); err != nil {
				return DefragResult{}, err
			}

			var copiedChunk int64
			for _, w := range written {
				copiedChunk += int64(w.newAlgn)
			}
			batch.recordCopy(s, copiedChunk)

			var targetDec uint64
			for k, w := range written {
				if cb.Relocate != nil && !cb.Relocate(w.item.runID, w.item.gen, w.oldLoc, w.newLoc) {
					s.mu.Lock()
					s.decLiveBytesLocked(w.newRef.SegmentID, w.newAlgn)
					s.mu.Unlock()
					if cb.IsLive != nil && cb.IsLive(w.item.runID, w.item.gen, w.oldLoc) {
						s.mu.Lock()
						if targetDec > 0 {
							s.decLiveBytesLocked(targetID, targetDec)
						}
						for rem := k + 1; rem < len(written); rem++ {
							s.decLiveBytesLocked(written[rem].newRef.SegmentID, written[rem].newAlgn)
						}
						s.mu.Unlock()
						return DefragResult{}, ErrDefragAborted
					}
					res.RecordsDropped++
					continue
				}
				targetDec += w.item.aligned
				res.RecordsRelocated++
				res.BytesCopied += int64(w.newAlgn)
			}
			if targetDec > 0 {
				s.mu.Lock()
				s.decLiveBytesLocked(targetID, targetDec)
				s.mu.Unlock()
			}
			if err := s.paceDefrag(copiedChunk, s.clock.MonoNow()-chunkStart); err != nil {
				return DefragResult{}, err
			}
		}
	}

	// Step 2: Inspect RecTombstoneBatch entries to collect still-needed tombstones.
	neededTombstones := make(map[ulid.ULID]uint32)
	var (
		pruneTombRunIDs []ulid.ULID
		droppedTombs    int
	)
	for _, it := range tombEntries {
		payload, rErr := s.clog.ReadPayload(ctx, 0, it.entry.Ref)
		if rErr != nil {
			return DefragResult{}, s.mapColdLogReadErr(rErr)
		}
		tsEntries, decErr := decodeTombstoneBatch(payload)
		if decErr != nil {
			return DefragResult{}, s.latchHaltBoth(decErr)
		}
		for _, te := range tsEntries {
			pruneTombRunIDs = append(pruneTombRunIDs, te.RunID)
			needed := otherRunSegsExist
			if cb.IsTombstoneNeeded != nil {
				needed = cb.IsTombstoneNeeded(te.RunID, te.Generation)
			}
			if needed {
				if prev, ok := neededTombstones[te.RunID]; !ok || te.Generation > prev {
					neededTombstones[te.RunID] = te.Generation
				}
			} else {
				droppedTombs++
			}
		}
	}

	// A tombstone-only segment where tombstones are still needed (no drops or
	// >= half-segment full) would copy endlessly until a run segment is recycled.
	// Defer until runSegRecycleGen advances or retry timeout expires.
	if batch != nil && len(tombEntries) == allCount && len(neededTombstones) > 0 &&
		(droppedTombs == 0 || len(neededTombstones) >= MaxTombstonesPerPage*BlockPages/2) {
		s.mu.Lock()
		if cur, ok := s.segMeta[targetID]; ok {
			cur.tombRetrySec = s.nowSec() + 60
			cur.tombRetryRecycleGen = startRecycleGen
		}
		s.mu.Unlock()
		return DefragResult{}, ErrNoEligibleBlock
	}

	// Step 3: Relocate live RecManifest entries off s.mu.
	keepDeadManifest := func(it metaItem) bool {
		if cb.LookupCurrentLoc != nil {
			if _, _, runLive := cb.LookupCurrentLoc(it.runID); runLive {
				return false
			}
		}
		return s.deadRecordNeeded(it.runID, it.gen)
	}

	for _, it := range manifestEntries {
		oldLoc := EncodeColdLoc(targetID, it.pageOff, it.pageCnt, true, false)
		if cb.IsLive != nil {
			if !cb.IsLive(it.runID, it.gen, oldLoc) {
				if keepDeadManifest(it) {
					return DefragResult{}, ErrDefragAborted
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

		opStart := s.clock.MonoNow()
		payload, rErr := s.clog.ReadPayload(ctx, 0, it.entry.Ref)
		if rErr != nil {
			return DefragResult{}, s.mapColdLogReadErr(rErr)
		}

		var (
			oldAcct *largeRunAccounting
			newAcct *largeRunAccounting
			newLoc  ColdLoc
			newRef  coldlog.PayloadRef
			newAlgn uint64
			skipped bool
		)
		if err := func() error {
			s.writeMu.Lock()
			defer s.writeMu.Unlock()
			s.mu.RLock()
			if err := s.checkWritableLocked(); err != nil {
				s.mu.RUnlock()
				return err
			}
			var hasOld bool
			oldAcct, hasOld = s.largeRuns[oldLoc]
			hasPeer := hasOld && oldAcct.relocPeer != 0
			s.mu.RUnlock()
			if !hasOld {
				skipped = true
				return nil
			}
			if hasPeer {
				return ErrDefragAborted
			}

			meta36 := encodeRunRecordMeta(it.runID, it.gen, it.summary)
			walSeq := summaryFlushedLSN(it.summary)
			ref, wErr := s.clog.AppendPageAligned(StreamKindRunData, walSeq, packRecordFlags(RecManifest, it.recFlags), meta36[:], payload)
			if wErr != nil {
				return s.mapColdLogWriteErr(wErr)
			}
			var newOver bool
			newLoc, newOver, newAlgn = s.locFromPayloadRef(ref, true)
			if !newOver {
				if sErr := s.clog.Sync(StreamKindRunData); sErr != nil {
					return s.mapColdLogWriteErr(sErr)
				}
			}
			newRef = ref

			s.mu.Lock()
			s.addLiveBytesLocked(ref.SegmentID, StreamKindRunData, newOver, newAlgn)
			if err := s.recordRunSegLocked(it.runID, ref.SegmentID); err != nil {
				s.mu.Unlock()
				return s.latchHalt(err)
			}
			newAcct = &largeRunAccounting{
				RunID:                oldAcct.RunID,
				ManifestLoc:          newLoc,
				ManifestAlignedBytes: newAlgn,
				Generation:           oldAcct.Generation,
				OversizedSegs:        append([]uint64(nil), oldAcct.OversizedSegs...),
				DeltaRefs:            append([]deltaSegRef(nil), oldAcct.DeltaRefs...),
				relocPeer:            oldLoc,
				isRelocTarget:        true,
			}
			oldAcct.relocPeer = newLoc
			s.putLargeRunLocked(newLoc, newAcct)
			s.maybeKickRotationLocked(ref.SegmentID, StreamKindRunData)
			s.mu.Unlock()
			return nil
		}(); err != nil {
			return DefragResult{}, err
		}
		if skipped {
			if cb.IsLive != nil && (cb.IsLive(it.runID, it.gen, oldLoc) || keepDeadManifest(it)) {
				return DefragResult{}, ErrDefragAborted
			}
			res.RecordsDropped++
			continue
		}

		batch.recordCopy(s, int64(newAlgn))
		if cb.Relocate != nil && !cb.Relocate(it.runID, it.gen, oldLoc, newLoc) {
			s.mu.Lock()
			s.decLiveBytesLocked(newRef.SegmentID, newAlgn)
			if curNew, ok := s.largeRuns[newLoc]; ok && curNew == newAcct {
				curNew.relocPeer = 0
				s.deleteLargeRunLocked(newLoc)
			}
			if curOld, ok := s.largeRuns[oldLoc]; ok && curOld == oldAcct {
				curOld.relocPeer = 0
			}
			s.mu.Unlock()
			if cb.IsLive != nil && (cb.IsLive(it.runID, it.gen, oldLoc) || keepDeadManifest(it)) {
				return DefragResult{}, ErrDefragAborted
			}
			res.RecordsDropped++
			continue
		}

		s.mu.Lock()
		s.decLiveBytesLocked(targetID, it.aligned)
		if curOld, ok := s.largeRuns[oldLoc]; ok && curOld == oldAcct {
			curOld.relocPeer = 0
			s.deleteLargeRunLocked(oldLoc)
		}
		if curNew, ok := s.largeRuns[newLoc]; ok && curNew == newAcct {
			curNew.relocPeer = 0
			curNew.isRelocTarget = false
		}
		s.mu.Unlock()

		res.RecordsRelocated++
		res.BytesCopied += int64(newAlgn)
		if err := s.paceDefrag(int64(newAlgn), s.clock.MonoNow()-opStart); err != nil {
			return DefragResult{}, err
		}
	}

	// Step 4: Safe Back-Pointer Defrag for live RecDeltaSegment entries.
	findDeltaSeg := func(m *parsedManifest, offset uint32) int {
		for i, seg := range m.Segments {
			if seg.Flags&SegFlagDelta != 0 && seg.SegID == targetID && seg.Offset == offset {
				return i
			}
		}
		return -1
	}

	for _, it := range deltaEntries {
		lookupDeltaOwner := func() (ColdLoc, uint32, bool) {
			if cb.LookupCurrentLoc != nil {
				return cb.LookupCurrentLoc(it.runID)
			}
			s.mu.RLock()
			loc, gen, ok := s.lookupLargeRunByDeltaLocked(it.runID, targetID, it.entry.Ref.Offset)
			s.mu.RUnlock()
			return loc, gen, ok
		}

		checkInFlightDeltaOwner := func(curManLoc ColdLoc, curLive bool) bool {
			if !curLive && s.deadRecordNeeded(it.runID, it.gen) {
				return true
			}
			s.writeMu.Lock()
			s.mu.RLock()
			acctLoc, acctGen, hasAcct := s.lookupLargeRunByDeltaLocked(it.runID, targetID, it.entry.Ref.Offset)
			s.mu.RUnlock()
			s.writeMu.Unlock()
			if !hasAcct {
				return false
			}
			if curLive && curManLoc != acctLoc {
				return true
			}
			if cb.IsLive != nil && cb.IsLive(it.runID, acctGen, acctLoc) {
				return true
			}
			return false
		}

		curManLoc, curGen, live := lookupDeltaOwner()
		if !live || curManLoc.IsZero() || !curManLoc.IsManifest() {
			if checkInFlightDeltaOwner(curManLoc, live) {
				return DefragResult{}, ErrDefragAborted
			}
			res.RecordsDropped++
			continue
		}

		curMan, mErr := s.readManifest(ctx, curManLoc)
		if mErr != nil {
			if errors.Is(mErr, ErrInvalidColdLoc) {
				curManLoc, curGen, live = lookupDeltaOwner()
				if !live || curManLoc.IsZero() || !curManLoc.IsManifest() {
					if checkInFlightDeltaOwner(curManLoc, live) {
						return DefragResult{}, ErrDefragAborted
					}
					res.RecordsDropped++
					continue
				}
				curMan, mErr = s.readManifest(ctx, curManLoc)
				if mErr != nil {
					if errors.Is(mErr, ErrInvalidColdLoc) {
						return DefragResult{}, ErrDefragAborted
					}
					return DefragResult{}, mErr
				}
			} else {
				return DefragResult{}, mErr
			}
		}

		segIdx := findDeltaSeg(curMan, it.entry.Ref.Offset)
		if segIdx < 0 {
			if checkInFlightDeltaOwner(curManLoc, live) {
				return DefragResult{}, ErrDefragAborted
			}
			res.RecordsDropped++
			continue
		}

		opStart := s.clock.MonoNow()
		deltaPayload, rErr := s.clog.ReadPayload(ctx, 0, it.entry.Ref)
		if rErr != nil {
			return DefragResult{}, s.mapColdLogReadErr(rErr)
		}

		// Write relocated RecDeltaSegment once into StreamKindRunDelta.
		var (
			newDeltaRef coldlog.PayloadRef
			newDeltaAlg uint64
		)
		if err := func() error {
			s.writeMu.Lock()
			defer s.writeMu.Unlock()
			if err := s.checkWritable(); err != nil {
				return err
			}
			meta36 := encodeRunRecordMeta(it.runID, curGen, Summary{})
			ref, wErr := s.clog.AppendPageAligned(StreamKindRunDelta, 0, packRecordFlags(RecDeltaSegment, it.recFlags), meta36[:], deltaPayload)
			if wErr != nil {
				return s.mapColdLogWriteErr(wErr)
			}
			if sErr := s.clog.Sync(StreamKindRunDelta); sErr != nil {
				return s.mapColdLogWriteErr(sErr)
			}
			newDeltaRef = ref
			newDeltaAlg = alignUpPage64(uint64(ref.Length))
			s.mu.Lock()
			s.addLiveBytesLocked(ref.SegmentID, StreamKindRunDelta, false, newDeltaAlg)
			if err := s.recordRunSegLocked(it.runID, ref.SegmentID); err != nil {
				s.mu.Unlock()
				return s.latchHalt(err)
			}
			s.mu.Unlock()
			return nil
		}(); err != nil {
			return DefragResult{}, err
		}
		batch.recordCopy(s, int64(newDeltaAlg))

		// Rewrite Manifest pointing segIdx to newDeltaRef and CAS-relocate in RunIndex.
		const maxManifestRetries = 4
		relocatedDelta := false
		for attempt := 0; attempt < maxManifestRetries; attempt++ {
			if attempt > 0 {
				curManLoc, curGen, live = lookupDeltaOwner()
				if !live || curManLoc.IsZero() || !curManLoc.IsManifest() {
					if checkInFlightDeltaOwner(curManLoc, live) {
						s.mu.Lock()
						s.decLiveBytesLocked(newDeltaRef.SegmentID, newDeltaAlg)
						s.mu.Unlock()
						return DefragResult{}, ErrDefragAborted
					}
					s.mu.Lock()
					s.decLiveBytesLocked(newDeltaRef.SegmentID, newDeltaAlg)
					s.mu.Unlock()
					relocatedDelta = true
					res.RecordsDropped++
					break
				}
				curMan, mErr = s.readManifest(ctx, curManLoc)
				if mErr != nil {
					s.mu.Lock()
					s.decLiveBytesLocked(newDeltaRef.SegmentID, newDeltaAlg)
					s.mu.Unlock()
					if errors.Is(mErr, ErrInvalidColdLoc) {
						return DefragResult{}, ErrDefragAborted
					}
					return DefragResult{}, mErr
				}
				segIdx = findDeltaSeg(curMan, it.entry.Ref.Offset)
				if segIdx < 0 {
					s.mu.Lock()
					s.decLiveBytesLocked(newDeltaRef.SegmentID, newDeltaAlg)
					s.mu.Unlock()
					if checkInFlightDeltaOwner(curManLoc, live) {
						return DefragResult{}, ErrDefragAborted
					}
					relocatedDelta = true
					res.RecordsDropped++
					break
				}
			}

			updatedSegs := append([]SegmentEntry(nil), curMan.Segments...)
			updatedSegs[segIdx] = SegmentEntry{
				SegID:         newDeltaRef.SegmentID,
				Offset:        newDeltaRef.Offset,
				Length:        uint32(len(deltaPayload)),
				PayloadCRC32C: newDeltaRef.CRC32C,
				Flags:         SegFlagDelta,
			}
			updatedMan := &parsedManifest{
				RunID:        curMan.RunID,
				Generation:   curMan.Generation,
				Summary:      curMan.Summary,
				Header:       curMan.Header,
				MetaBytes:    curMan.MetaBytes,
				DeferBytes:   curMan.DeferBytes,
				StepInBytes:  curMan.StepInBytes,
				InlineEvents: curMan.InlineEvents,
				StackIDs:     curMan.StackIDs,
				Segments:     updatedSegs,
				StepDir:      curMan.StepDir,
			}
			manPayload, encErr := encodeManifestPayload(updatedMan)
			if encErr != nil {
				s.mu.Lock()
				s.decLiveBytesLocked(newDeltaRef.SegmentID, newDeltaAlg)
				s.mu.Unlock()
				return DefragResult{}, encErr
			}

			var (
				oldAcct *largeRunAccounting
				newAcct *largeRunAccounting
				newMLoc ColdLoc
				newMRef coldlog.PayloadRef
				newMAlg uint64
				noOld   bool
			)
			if err := func() error {
				s.writeMu.Lock()
				defer s.writeMu.Unlock()
				s.mu.RLock()
				if err := s.checkWritableLocked(); err != nil {
					s.mu.RUnlock()
					return err
				}
				var hasOld bool
				oldAcct, hasOld = s.largeRuns[curManLoc]
				hasPeer := hasOld && oldAcct.relocPeer != 0
				s.mu.RUnlock()
				if !hasOld {
					noOld = true
					return nil
				}
				if hasPeer {
					return ErrDefragAborted
				}

				meta36 := encodeRunRecordMeta(curMan.RunID, curMan.Generation, curMan.Summary)
				walSeq := summaryFlushedLSN(curMan.Summary)
				ref, wErr := s.clog.AppendPageAligned(StreamKindRunData, walSeq, packRecordFlags(RecManifest, 0), meta36[:], manPayload)
				if wErr != nil {
					return s.mapColdLogWriteErr(wErr)
				}
				var newMOver bool
				newMLoc, newMOver, newMAlg = s.locFromPayloadRef(ref, true)
				if !newMOver {
					if sErr := s.clog.Sync(StreamKindRunData); sErr != nil {
						return s.mapColdLogWriteErr(sErr)
					}
				}
				newMRef = ref

				newDeltas := make([]deltaSegRef, 0, len(oldAcct.DeltaRefs))
				replaced := false
				for _, dr := range oldAcct.DeltaRefs {
					if !replaced && dr.SegID == targetID && dr.Offset == it.entry.Ref.Offset {
						newDeltas = append(newDeltas, deltaSegRef{
							SegID:        newDeltaRef.SegmentID,
							Offset:       newDeltaRef.Offset,
							Length:       uint32(len(deltaPayload)),
							AlignedBytes: newDeltaAlg,
						})
						replaced = true
					} else {
						newDeltas = append(newDeltas, dr)
					}
				}
				if !replaced {
					newDeltas = append(newDeltas, deltaSegRef{
						SegID:        newDeltaRef.SegmentID,
						Offset:       newDeltaRef.Offset,
						Length:       uint32(len(deltaPayload)),
						AlignedBytes: newDeltaAlg,
					})
				}

				s.mu.Lock()
				s.addLiveBytesLocked(ref.SegmentID, StreamKindRunData, newMOver, newMAlg)
				if err := s.recordRunSegLocked(curMan.RunID, ref.SegmentID); err != nil {
					s.mu.Unlock()
					return s.latchHalt(err)
				}
				newAcct = &largeRunAccounting{
					RunID:                oldAcct.RunID,
					ManifestLoc:          newMLoc,
					ManifestAlignedBytes: newMAlg,
					Generation:           oldAcct.Generation,
					OversizedSegs:        append([]uint64(nil), oldAcct.OversizedSegs...),
					DeltaRefs:            newDeltas,
					relocPeer:            curManLoc,
					isRelocTarget:        true,
				}
				oldAcct.relocPeer = newMLoc
				s.putLargeRunLocked(newMLoc, newAcct)
				s.maybeKickRotationLocked(ref.SegmentID, StreamKindRunData)
				s.mu.Unlock()
				return nil
			}(); err != nil {
				s.mu.Lock()
				s.decLiveBytesLocked(newDeltaRef.SegmentID, newDeltaAlg)
				s.mu.Unlock()
				return DefragResult{}, err
			}
			if noOld {
				continue
			}

			batch.recordCopy(s, int64(newMAlg))
			if cb.Relocate != nil && !cb.Relocate(curMan.RunID, curGen, curManLoc, newMLoc) {
				s.mu.Lock()
				s.decLiveBytesLocked(newMRef.SegmentID, newMAlg)
				if curNew, ok := s.largeRuns[newMLoc]; ok && curNew == newAcct {
					curNew.relocPeer = 0
					s.deleteLargeRunLocked(newMLoc)
				}
				if curOld, ok := s.largeRuns[curManLoc]; ok && curOld == oldAcct {
					curOld.relocPeer = 0
				}
				s.mu.Unlock()
				continue
			}

			s.mu.Lock()
			s.decLiveBytesLocked(curManLoc.SegID(), oldAcct.ManifestAlignedBytes)
			s.decLiveBytesLocked(targetID, it.aligned)
			if curOld, ok := s.largeRuns[curManLoc]; ok && curOld == oldAcct {
				curOld.relocPeer = 0
				s.deleteLargeRunLocked(curManLoc)
			}
			if curNew, ok := s.largeRuns[newMLoc]; ok && curNew == newAcct {
				curNew.relocPeer = 0
				curNew.isRelocTarget = false
			}
			s.mu.Unlock()

			copied := int64(newDeltaAlg + newMAlg)
			res.DeltasRelocated++
			res.BytesCopied += copied
			relocatedDelta = true
			if err := s.paceDefrag(copied, s.clock.MonoNow()-opStart); err != nil {
				return DefragResult{}, err
			}
			break
		}
		if !relocatedDelta {
			s.mu.Lock()
			s.decLiveBytesLocked(newDeltaRef.SegmentID, newDeltaAlg)
			s.mu.Unlock()
			return DefragResult{}, ErrDefragAborted
		}
	}

	// Step 5: Preserve required tombstones durably in StreamKindRunTomb BEFORE
	// committing relocation of targetID.
	if len(neededTombstones) > 0 {
		tombList := make([]TombstoneEntry, 0, len(neededTombstones))
		for runID, gen := range neededTombstones {
			tombList = append(tombList, TombstoneEntry{RunID: runID, Generation: gen})
		}
		sort.Slice(tombList, func(i, j int) bool {
			return tombList[i].RunID.Compare(tombList[j].RunID) < 0
		})
		if err := func() error {
			s.writeMu.Lock()
			defer s.writeMu.Unlock()
			if err := s.checkWritable(); err != nil {
				return err
			}
			type writtenTomb struct {
				segID   uint64
				entries []TombstoneEntry
			}
			var written []writtenTomb
			for off := 0; off < len(tombList); off += MaxTombstonesPerPage {
				end := min(off+MaxTombstonesPerPage, len(tombList))
				chunk := tombList[off:end]
				payload := encodeTombstoneBatch(chunk)
				meta36, maxLSN := encodeTombBatchMeta(chunk)
				ref, wErr := s.clog.AppendPageAligned(StreamKindRunTomb, maxLSN, packRecordFlags(RecTombstoneBatch, 0), meta36[:], payload)
				if wErr != nil {
					return s.mapColdLogWriteErr(wErr)
				}
				written = append(written, writtenTomb{segID: ref.SegmentID, entries: chunk})
			}
			if err := s.clog.Sync(StreamKindRunTomb); err != nil {
				return s.mapColdLogWriteErr(err)
			}
			s.mu.Lock()
			for _, wt := range written {
				s.ensureSegMetaLocked(wt.segID, StreamKindRunTomb, false)
				if err := s.recordTombstoneBatchLocked(wt.segID, wt.entries); err != nil {
					s.mu.Unlock()
					return s.latchHalt(err)
				}
			}
			s.mu.Unlock()
			return nil
		}(); err != nil {
			return DefragResult{}, err
		}
		res.TombstonesPreserved = len(tombList)
		tombCopied := int64(((len(tombList) + MaxTombstonesPerPage - 1) / MaxTombstonesPerPage) * PageSize)
		batch.recordCopy(s, tombCopied)
		res.BytesCopied += tombCopied
	}

	// Step 6: Commit relocation in coldlog (deletes immediately if unpinned, or
	// marks pin-deferred until the last reader/snapshot/move pin drops).
	if err := s.clog.CommitRelocate(relocHandle); err != nil {
		return DefragResult{}, s.mapColdLogWriteErr(err)
	}
	committed = true

	// Zero-Resurrection Guarantee: NEVER prune coldRunSegIndex / coldTombSegIndex
	// until coldlog.SegmentInfo(targetID) returns (_, false) (post Remove+SyncDir).
	_, stillPresent := s.clog.SegmentInfo(targetID)
	s.mu.Lock()
	s.defraggedBlocks++
	if !stillPresent {
		s.pruneSegRunsLocked(targetID, pruneRunIDs)
		s.pruneSegTombstonesLocked(targetID, pruneTombRunIDs)
		if len(pruneRunIDs) > 0 {
			s.runSegRecycleGen++
		}
		delete(s.segMeta, targetID)
		delete(s.pendingPruneSegs, targetID)
	} else {
		if cur, ok := s.segMeta[targetID]; ok {
			cur.defragging = false
			cur.eligibleGC = true
		}
		s.pendingPruneSegs[targetID] = &pendingPruneEntry{
			runIDs:     pruneRunIDs,
			tombRunIDs: pruneTombRunIDs,
			hasRuns:    len(pruneRunIDs) > 0,
		}
	}
	s.mu.Unlock()

	return res, nil
}
