package coldstore

import (
	"bytes"
	"context"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

type exactKey struct {
	queueID    uint64
	itemKey    queue.ItemKey
	enqueueSeq uint64
}

type orderKey struct {
	queueID uint64
	atMS    int64
	itemKey queue.ItemKey
}

type eligKey struct {
	atMS    int64
	queueID uint64
}

func (s *Store) addBloomMetaLocked(itemKey queue.ItemKey) {
	if b := s.bloom.Load(); b != nil {
		b.Add(itemKey)
	}
	if rb := s.rebuildingBloom; rb != nil {
		rb.Add(itemKey)
	}
	s.bloomInserts.Add(1)
}

func (s *Store) insertPendingItems(kind coldlog.StreamKind, items []ColdItem) {
	s.insertPendingItemsWithGen(kind, items, nil)
}

func (s *Store) insertPendingItemsWithGen(kind coldlog.StreamKind, items []ColdItem, bufferedGens []uint64) {
	if len(items) == 0 {
		return
	}
	nowMono := s.clock.MonoNow()

	s.metaMu.Lock()
	s.insertPendingItemsMetaLocked(kind, items, bufferedGens, nowMono)
	s.metaMu.Unlock()
}

func (s *Store) insertPendingItemsMetaLocked(kind coldlog.StreamKind, items []ColdItem, bufferedGens []uint64, nowMono time.Duration) {
	for i := range items {
		it := items[i]
		isBuffered := len(bufferedGens) > i && bufferedGens[i] != 0
		// Do not re-expose an item already canceled by a lazy tombstone or deleted
		// while buffered in SpillPool or in flight.
		if s.isCanceledMetaLocked(it.QueueID, it.GroupID, it.EnqueueSeq, it.Flags) {
			// Direct entries (not buffered in SpillPool) already added their bytes
			// in classifyAndAccountWriteLocked and were not visible to
			// pruneCanceledMetaLocked, so release their backlog here.
			if !isBuffered {
				s.decBacklogMetaLocked(it.QueueID, it.EncodedLen)
			}
			continue
		}
		ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
		if isBuffered {
			entryGen := bufferedGens[i]
			if s.bufferedLiveGen[ek] != entryGen {
				continue
			}
			if del, ok := s.inFlightDeleted[ek]; ok && del.count > 0 && del.maxGen > entryGen {
				continue
			}
		} else {
			s.metaMutationGen++
			putGen := s.metaMutationGen
			if _, deleting := s.inFlightDeleted[ek]; deleting {
				if putGen > s.inFlightReputGen[ek] {
					s.inFlightReputGen[ek] = putGen
				}
			}
			if prevBuf, wasBuf := s.bufferedItems[ek]; wasBuf {
				// A direct (non-buffered) write superseded an older buffered version of ek.
				s.removeBufferedItemMetaLocked(ek, prevBuf.AtMS)
				s.bufferedSpillCount = len(s.bufferedItems)
				s.decBacklogMetaLocked(prevBuf.QueueID, prevBuf.EncodedLen)
			}
		}

		// Under Single-Cut, if a post-cut base item is now masked by an overlay
		// deferred delete or rewrite, drop the superseded base copy instead of
		// resurrecting it into activeCut.rewrites. Only promote on an order-key
		// collision with an unmasked item.
		if s.singleCutEnabled && it.EnqueueSeq > s.effectiveDurableCutMetaLocked() {
			if s.isBaseItemMaskedMetaLocked(ek) {
				s.decBacklogMetaLocked(it.QueueID, it.EncodedLen)
				continue
			}
			if !s.isEffectiveCanceledMetaLocked(it.QueueID, it.GroupID, it.EnqueueSeq, it.Flags) &&
				s.hasOrderCollisionWithOverlayMetaLocked(it.QueueID, it.AtMS, it.ItemKey, it.EnqueueSeq) {
				s.addBloomMetaLocked(it.ItemKey)
				s.rewindScanHeadFloorMetaLocked(it.QueueID, it.AtMS, it.ItemKey)
				s.insertActiveCutRewriteMetaLocked(kind, it, true)
				continue
			}
		}

		// Record bloom bit and rewind ephemeral scan head floor before exposing in pendingDelta.
		s.addBloomMetaLocked(it.ItemKey)
		s.rewindScanHeadFloorMetaLocked(it.QueueID, it.AtMS, it.ItemKey)

		ok := orderKey{queueID: it.QueueID, atMS: it.AtMS, itemKey: it.ItemKey}
		// Notify any active relocation watcher so it does not mark a shared
		// segment swept.
		for w := range s.relocWatchers {
			if it.Ref.SegmentID != 0 {
				w.sharedDstSegs[it.Ref.SegmentID] = struct{}{}
			}
		}

		// If an SST build is in flight and carries an older version of this 0x79
		// order key, exclude the stale key from the in-flight SST so it cannot
		// overwrite this newer entry.
		if s.buildActive {
			if qMap, exists := s.flushingByQueue[it.QueueID]; exists {
				if old, dup := qMap[ok]; dup && old.EnqueueSeq <= it.EnqueueSeq {
					var oBuf [OrderKeyLen]byte
					s.buildPostExcludes = append(s.buildPostExcludes, slices.Clone(EncodeOrderKey(&oBuf, it.QueueID, it.AtMS, it.ItemKey)))
				}
			}
		}

		cp := it
		sameRefReplay := false
		if prev, hadPrev := s.pendingExact[ek]; hadPrev {
			delByGroup(s.pendingByGroup, prev.GroupID, ek)
			if prev.Ref.SegmentID != 0 {
				s.decPendingSegCountMetaLocked(prev.Ref.SegmentID)
			}
			s.pendingBytes -= int64(prev.EncodedLen)
			if s.pendingBytes < 0 {
				s.pendingBytes = 0
			}
			if prev.Ref == it.Ref {
				sameRefReplay = true
			} else {
				s.dropCopyMetaLocked(prev)
			}
		} else {
			s.pendingCountByQueue[it.QueueID]++
		}
		s.pendingExact[ek] = &cp
		addByGroup(s.pendingByGroup, cp.GroupID, ek)
		addByItem(s.pendingByItem, cp.ItemKey, ek)
		s.pendingBytes += int64(cp.EncodedLen)
		qMap := s.pendingByQueue[it.QueueID]
		if qMap == nil {
			qMap = make(map[orderKey]*ColdItem)
			s.pendingByQueue[it.QueueID] = qMap
		}
		if prev, exists := qMap[ok]; !exists || cp.EnqueueSeq >= prev.EnqueueSeq {
			qMap[ok] = &cp
		}

		if len(s.pendingExact) == 1 {
			s.pendingMinAtMS = it.AtMS
			s.pendingMaxAtMS = it.AtMS
			s.pendingOldestMono = nowMono
		} else {
			if it.AtMS < s.pendingMinAtMS {
				s.pendingMinAtMS = it.AtMS
			}
			if it.AtMS > s.pendingMaxAtMS {
				s.pendingMaxAtMS = it.AtMS
			}
		}
		if it.Ref.SegmentID != 0 {
			s.pendingSegCounts[it.Ref.SegmentID]++
			if it.Ref.SegmentID >= s.storeMeta.NextSegID {
				s.storeMeta.NextSegID = it.Ref.SegmentID + 1
			}
		}
		if it.WALSeq > 0 && (s.pendingMinWALSeq == 0 || it.WALSeq < s.pendingMinWALSeq) {
			s.pendingMinWALSeq = it.WALSeq
		}

		if !sameRefReplay {
			s.recordManifestAddMetaLocked(kind, it)
			s.addSegFiltersMetaLocked(it.Ref.SegmentID, it.QueueID, it.GroupID, it.Flags)
		}
	}
}

// dropCopyMetaLocked removes one copy of an item from the segment and queue
// totals.  LiveCount includes each copy in pendingExact, each copy in
// flushingExact, and each 0x7B row, even a canceled one.  dropping one copy
// twice lets GC unlink a segment that still contains live jobs.
func (s *Store) dropCopyMetaLocked(it *ColdItem) {
	s.decManifestLiveMetaLocked(it.Ref.SegmentID, it.EncodedLen)
	s.decBacklogMetaLocked(it.QueueID, it.EncodedLen)
}

// ingestStartedMetaLocked reports whether the active SST build already chose
// its rows.  after that point a copy in flushingExact counts as a 0x7B row.
func (s *Store) ingestStartedMetaLocked() bool {
	return s.ingestEpoch.Load() != s.flushEpoch.Load()
}

func (s *Store) decBacklogInt64MetaLocked(queueID uint64, n int64) {
	if n <= 0 {
		return
	}
	if cur := s.queueBacklogBytes[queueID]; cur > n {
		s.queueBacklogBytes[queueID] = cur - n
	} else {
		delete(s.queueBacklogBytes, queueID)
		delete(s.heavyKindByQueue, queueID)
	}
}

func (s *Store) decBacklogMetaLocked(queueID uint64, encLen uint32) {
	s.decBacklogInt64MetaLocked(queueID, int64(encLen))
}

// restoreSurvivingOrderKeyMetaLocked updates byQueue[okKey.queueID] after
// deleting a higher-EnqueueSeq entry at okKey from exactMap (and decrementing
// countByQueue[okKey.queueID]). If another entry in exactMap still shares okKey,
// the highest surviving EnqueueSeq is restored into qMap[okKey]; otherwise
// okKey is deleted from qMap. In the common unique-orderKey case this is O(1).
func restoreSurvivingOrderKeyMetaLocked(
	exactMap map[exactKey]*ColdItem,
	byQueue map[uint64]map[orderKey]*ColdItem,
	countByQueue map[uint64]int,
	okKey orderKey,
	deletedSeq uint64,
) {
	qMap := byQueue[okKey.queueID]
	if qMap == nil {
		return
	}
	cur, found := qMap[okKey]
	if !found || cur.EnqueueSeq != deletedSeq {
		return
	}
	if countByQueue[okKey.queueID] > len(qMap)-1 {
		var best *ColdItem
		for otherEK, otherIt := range exactMap {
			if otherEK.queueID == okKey.queueID && otherIt.AtMS == okKey.atMS && otherEK.itemKey == okKey.itemKey {
				if best == nil || otherIt.EnqueueSeq > best.EnqueueSeq {
					best = otherIt
				}
			}
		}
		if best != nil {
			qMap[okKey] = best
			return
		}
	}
	delete(qMap, okKey)
	if len(qMap) == 0 {
		delete(byQueue, okKey.queueID)
	}
}

func (s *Store) decManifestLiveMetaLocked(segID uint64, encLen uint32) {
	m, ok := s.manifests[segID]
	if !ok {
		return
	}
	if m.LiveCount > 0 {
		m.LiveCount--
	}
	m.DeadCount++
	if uint64(encLen) <= m.LiveBytes {
		m.LiveBytes -= uint64(encLen)
	} else {
		m.LiveBytes = 0
	}
	s.manifests[segID] = m
	s.dirtyManifests[segID] = struct{}{}
}

func (s *Store) decPendingSegCountMetaLocked(segID uint64) {
	if segID == 0 {
		return
	}
	if n := s.pendingSegCounts[segID] - 1; n <= 0 {
		delete(s.pendingSegCounts, segID)
	} else {
		s.pendingSegCounts[segID] = n
	}
}

func (s *Store) decFlushingSegCountMetaLocked(segID uint64) {
	if segID == 0 {
		return
	}
	if n := s.flushingSegCounts[segID] - 1; n <= 0 {
		delete(s.flushingSegCounts, segID)
	} else {
		s.flushingSegCounts[segID] = n
	}
}

func (s *Store) recordManifestAddMetaLocked(kind coldlog.StreamKind, it ColdItem) {
	segID := it.Ref.SegmentID
	if segID == 0 {
		return
	}
	m, ok := s.manifests[segID]
	if !ok {
		m = SegmentManifest{
			SegmentID:     segID,
			StreamKind:    kind,
			MinWALSeq:     it.WALSeq,
			MaxWALSeq:     it.WALSeq,
			LiveCount:     1,
			LiveBytes:     uint64(it.EncodedLen),
			MinAtMS:       it.AtMS,
			MaxAtMS:       it.AtMS,
			MinEnqueueSeq: it.EnqueueSeq,
		}
	} else {
		if it.WALSeq > 0 {
			if m.MinWALSeq == 0 || it.WALSeq < m.MinWALSeq {
				m.MinWALSeq = it.WALSeq
			}
			if it.WALSeq > m.MaxWALSeq {
				m.MaxWALSeq = it.WALSeq
			}
		}
		if it.EnqueueSeq > 0 && (m.MinEnqueueSeq == 0 || it.EnqueueSeq < m.MinEnqueueSeq) {
			m.MinEnqueueSeq = it.EnqueueSeq
		}
		m.LiveCount++
		m.LiveBytes += uint64(it.EncodedLen)
		if it.AtMS < m.MinAtMS {
			m.MinAtMS = it.AtMS
		}
		if it.AtMS > m.MaxAtMS {
			m.MaxAtMS = it.AtMS
		}
	}
	s.manifests[segID] = m
	s.dirtyManifests[segID] = struct{}{}
	delete(s.sweptCancelSeq, segID)
}

func (s *Store) shouldFlushPendingSSTMetaLocked() bool {
	if len(s.pendingSSTMetaWALPins) > 0 || len(s.pendingConflictedEligs) > 0 {
		return true
	}
	if len(s.pendingExact) == 0 {
		return false
	}
	if len(s.pendingSegCounts) >= s.cfg.MaxSegmentsPerSST {
		return true
	}
	if len(s.pendingExact) >= s.cfg.MaxPendingDeltaEntries {
		return true
	}
	if s.cfg.MaxSSTDueSpanMS > 0 &&
		uint64(s.pendingMaxAtMS)-uint64(s.pendingMinAtMS) >= uint64(s.cfg.MaxSSTDueSpanMS) &&
		(len(s.pendingExact) >= s.cfg.MinEntriesForDueSpanSST || s.pendingBytes >= s.cfg.MinBytesForDueSpanSST) {
		return true
	}
	if s.cfg.MaxPendingDeltaAge > 0 && s.clock.MonoNow()-s.pendingOldestMono >= s.cfg.MaxPendingDeltaAge {
		return true
	}
	return false
}

// NeedsSSTFlush reports whether pendingDelta has reached a flush threshold and
// should be flushed by a maintenance or background tick via FlushPendingSST.
func (s *Store) NeedsSSTFlush() bool {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	return !s.closed && !s.buildActive && s.shouldFlushPendingSSTMetaLocked()
}

func (s *Store) maybeAutoFlushPendingSST(ctx context.Context) error {
	if s.cfg.DisableAutoSSTFlush {
		return nil
	}
	hardCap := s.cfg.MaxPendingDeltaEntries * 4
	if hardCap < DefaultHardPendingDeltaEntries {
		hardCap = DefaultHardPendingDeltaEntries
	}
	s.metaMu.Lock()
	var need bool
	if s.buildActive {
		// FlushPendingSST waits for the active build.  without this wait a
		// stalled ingest lets pendingExact grow until the node has no memory.
		need = len(s.pendingExact) >= 2*hardCap
	} else if !s.closed {
		if s.cfg.DeferAutoSSTFlush {
			need = len(s.pendingExact) >= hardCap
		} else {
			need = s.shouldFlushPendingSSTMetaLocked()
		}
	}
	s.metaMu.Unlock()
	if !need {
		return nil
	}
	_, err := s.FlushPendingSST(ctx)
	return err
}

// FlushPendingSST snapshots pendingDelta, builds a sorted bulk SST off-lock
// across families 0x79, 0x7A, 0x7B, and 0x7C, and ingests it via
// pebblepool.IngestSortedSST with zero-resurrection post-build filtering.
func (s *Store) FlushPendingSST(ctx context.Context) (pebblepool.IngestStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return pebblepool.IngestStats{}, err
	}

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return pebblepool.IngestStats{}, ErrClosed
	}
	hasBuffered := s.bufferedSpillCount > 0 || s.minSpillWALSeq.Load() > 0
	s.metaMu.Unlock()

	// Drain SpillPool buffers into pendingDelta before snapshotting so items
	// buffered by Spill/PutDirectCold are included in this SST flush.
	if hasBuffered {
		if err := s.flushAllSpillBuffersInternal(ctx); err != nil {
			return pebblepool.IngestStats{}, err
		}
	}

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return pebblepool.IngestStats{}, ErrClosed
	}
	s.opWG.Add(1)
	defer s.opWG.Done()

	// Step 1: Wait for any in-flight SST build or checkpoint cut commit, then
	// move pendingDelta -> flushingDelta.
	for s.buildActive || s.cutCommitActive {
		if s.closed {
			s.metaMu.Unlock()
			return pebblepool.IngestStats{}, ErrClosed
		}
		done := s.buildDone
		if !s.buildActive {
			done = s.cutCommitDone
		}
		s.metaMu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return pebblepool.IngestStats{}, ctx.Err()
		}
		s.metaMu.Lock()
	}
	if s.closed {
		s.metaMu.Unlock()
		return pebblepool.IngestStats{}, ErrClosed
	}

	if len(s.pendingExact) == 0 && len(s.dirtyManifests) == 0 &&
		len(s.pendingSSTMetaWALPins) == 0 && len(s.pendingConflictedEligs) == 0 {
		s.metaMu.Unlock()
		if err := s.flushDirtyApplies(ctx); err != nil {
			return pebblepool.IngestStats{}, err
		}
		return pebblepool.IngestStats{}, nil
	}

	var priorConflictedEligs []eligKey
	if len(s.pendingConflictedEligs) > 0 {
		priorConflictedEligs = make([]eligKey, 0, len(s.pendingConflictedEligs))
		for el := range s.pendingConflictedEligs {
			priorConflictedEligs = append(priorConflictedEligs, el)
		}
	}

	// Defense-in-depth under Single-Cut: drop any post-cut pendingExact base
	// copy masked by an overlay delete/rewrite (releasing its manifest/backlog),
	// and move unmasked order-key collisions into activeCut.rewrites instead of
	// ingesting them into Pebble.
	if s.singleCutEnabled && len(s.pendingExact) > 0 {
		effCut := s.effectiveDurableCutMetaLocked()
		var (
			dropMasked    []exactKey
			moveToOverlay []exactKey
		)
		for ek, it := range s.pendingExact {
			if it.EnqueueSeq <= effCut {
				continue
			}
			if s.isBaseItemMaskedMetaLocked(ek) {
				dropMasked = append(dropMasked, ek)
			} else if !s.isEffectiveCanceledMetaLocked(it.QueueID, it.GroupID, it.EnqueueSeq, it.Flags) &&
				s.hasOrderCollisionWithOverlayMetaLocked(it.QueueID, it.AtMS, it.ItemKey, it.EnqueueSeq) {
				moveToOverlay = append(moveToOverlay, ek)
			}
		}
		if len(dropMasked) > 0 {
			for _, ek := range dropMasked {
				if it := s.pendingExact[ek]; it != nil {
					s.removePendingExactMetaLocked(ek, it)
				}
			}
		}
		if len(moveToOverlay) > 0 {
			for _, ek := range moveToOverlay {
				it := s.pendingExact[ek]
				if it == nil {
					continue
				}
				delete(s.pendingExact, ek)
				delByGroup(s.pendingByGroup, it.GroupID, ek)
				delByItem(s.pendingByItem, it.ItemKey, ek)
				if n := s.pendingCountByQueue[ek.queueID] - 1; n <= 0 {
					delete(s.pendingCountByQueue, ek.queueID)
				} else {
					s.pendingCountByQueue[ek.queueID] = n
				}
				s.pendingBytes -= int64(it.EncodedLen)
				if s.pendingBytes < 0 {
					s.pendingBytes = 0
				}
				s.decPendingSegCountMetaLocked(it.Ref.SegmentID)
				okKey := orderKey{queueID: it.QueueID, atMS: it.AtMS, itemKey: it.ItemKey}
				restoreSurvivingOrderKeyMetaLocked(s.pendingExact, s.pendingByQueue, s.pendingCountByQueue, okKey, it.EnqueueSeq)
				// Manifest and backlog were already accounted when it entered pendingExact.
				s.insertActiveCutRewriteMetaLocked(StreamKindImmediate, *it, false)
			}
		}
		if len(dropMasked) > 0 || len(moveToOverlay) > 0 {
			s.recomputePendingMinWALSeqMetaLocked()
		}
	}

	snapItems := make([]ColdItem, 0, len(s.pendingExact))
	for _, it := range s.pendingExact {
		snapItems = append(snapItems, *it)
	}
	snapManifests := make([]SegmentManifest, 0, len(s.dirtyManifests))
	for segID := range s.dirtyManifests {
		if m, ok := s.manifests[segID]; ok {
			snapManifests = append(snapManifests, m)
		}
	}
	candMeta := s.storeMeta
	candMeta.DurableDeltaSeq++

	// Snapshot re-put generations for any pending items that overlap an active
	// in-flight DeleteItem so PostBuildExcludeKeys can record exact Pebble ingestion.
	var flushingPutGen map[exactKey]uint64
	if len(s.inFlightReputGen) > 0 {
		for ek, pg := range s.inFlightReputGen {
			if _, inPend := s.pendingExact[ek]; inPend {
				if flushingPutGen == nil {
					flushingPutGen = make(map[exactKey]uint64)
				}
				flushingPutGen[ek] = pg
			}
		}
	}

	// Move pending maps into flushing maps so readers keep observing them until
	// IngestSortedSST succeeds, while new spills write cleanly into fresh pending maps.
	s.flushingExact = s.pendingExact
	s.flushingByQueue = s.pendingByQueue
	s.flushingByGroup = s.pendingByGroup
	s.flushingByItem = s.pendingByItem
	s.flushingCountByQueue = s.pendingCountByQueue
	s.flushingSegCounts = s.pendingSegCounts
	s.flushingItems = snapItems
	s.flushingMinWALSeq = s.pendingMinWALSeq
	s.pendingExact = make(map[exactKey]*ColdItem)
	s.pendingByQueue = make(map[uint64]map[orderKey]*ColdItem)
	s.pendingByGroup = make(map[[16]byte]map[exactKey]struct{})
	s.pendingByItem = make(map[queue.ItemKey]map[exactKey]struct{})
	s.pendingCountByQueue = make(map[uint64]int)
	s.pendingSegCounts = make(map[uint64]int)
	s.pendingBytes = 0
	s.pendingMinAtMS = 0
	s.pendingMaxAtMS = 0
	s.pendingOldestMono = 0
	s.pendingMinWALSeq = 0
	clear(s.dirtyManifests)

	s.buildActive = true
	s.scanHeadGen++
	s.buildDone = make(chan struct{})
	s.buildPostDeletes = nil
	s.buildPostExcludes = nil
	s.buildExcludedManifests = make(map[uint64]struct{})
	s.buildModifiedElig = make(map[eligKey]struct{})
	// an ACK can still be writing its batch when the iterator opens.
	// repair shared counts after ingest so the SST cannot undo the ACK.
	for ack := range s.indexedAcks {
		for k := range ack.elig {
			s.buildModifiedElig[k] = struct{}{}
		}
	}
	s.buildExcludeStoreMeta = false
	s.metaMu.Unlock()

	var (
		ingestedOK          bool
		appliedDBCounts     bool
		ingestedQueueDeltas map[uint64]int64
		prevIngestedGens    map[exactKey]uint64
		appliedIngestedGens map[exactKey]uint64
		replacedRows        []ColdItem
		// keptRows contains the items that the ingest filter chose as rows.
		keptRows       []ColdItem
		ingestReturned bool
	)
	defer func() {
		if ingestedOK {
			return
		}
		if appliedDBCounts && !ingestReturned {
			// a panic after the filter does not show if the rows are in the
			// index.  with a wrong guess GC unlinks a segment of a live item.
			_ = s.coldlog.Halt(errors.New("queue/coldstore: panic during SST ingest"))
		}
		// Roll back surviving flushing items, DB counts, and dirty manifests back
		// into pendingDelta on error or panic so no live entry is lost and no deleted entry resurrects.
		s.metaMu.Lock()
		if appliedDBCounts {
			for qID, delta := range ingestedQueueDeltas {
				if n := s.dbQueueCount[qID] - delta; n <= 0 {
					delete(s.dbQueueCount, qID)
				} else {
					s.dbQueueCount[qID] = n
				}
			}
			for ek, applied := range appliedIngestedGens {
				if s.inFlightIngestedGen[ek] == applied {
					if prev, had := prevIngestedGens[ek]; had && prev > 0 {
						s.inFlightIngestedGen[ek] = prev
					} else {
						delete(s.inFlightIngestedGen, ek)
					}
				}
			}
		}
		// a delete or a cancel after the filter leaves the count of a kept row
		// to the row.  that row does not exist, so the count is lowered here.
		for i := range keptRows {
			it := &keptRows[i]
			_, live := s.flushingExact[exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}]
			if !live || s.isCanceledMetaLocked(it.QueueID, it.GroupID, it.EnqueueSeq, it.Flags) {
				s.dropCopyMetaLocked(it)
			}
		}
		for ek, it := range s.flushingExact {
			if s.isCanceledMetaLocked(it.QueueID, it.GroupID, it.EnqueueSeq, it.Flags) {
				// after the filter ran, the filter or the loop above dropped it.
				if !s.ingestStartedMetaLocked() {
					s.dropCopyMetaLocked(it)
				}
				continue
			}
			if _, exists := s.pendingExact[ek]; exists {
				s.dropCopyMetaLocked(it)
			} else {
				s.pendingExact[ek] = it
				addByGroup(s.pendingByGroup, it.GroupID, ek)
				addByItem(s.pendingByItem, it.ItemKey, ek)
				s.pendingCountByQueue[it.QueueID]++
				s.pendingBytes += int64(it.EncodedLen)
				qMap := s.pendingByQueue[it.QueueID]
				if qMap == nil {
					qMap = make(map[orderKey]*ColdItem)
					s.pendingByQueue[it.QueueID] = qMap
				}
				ok := orderKey{queueID: it.QueueID, atMS: it.AtMS, itemKey: it.ItemKey}
				if prev, dup := qMap[ok]; !dup || it.EnqueueSeq >= prev.EnqueueSeq {
					qMap[ok] = it
				}
				if it.Ref.SegmentID != 0 {
					s.pendingSegCounts[it.Ref.SegmentID]++
				}
				if it.WALSeq > 0 && (s.pendingMinWALSeq == 0 || it.WALSeq < s.pendingMinWALSeq) {
					s.pendingMinWALSeq = it.WALSeq
				}
				if len(s.pendingExact) == 1 {
					s.pendingMinAtMS = it.AtMS
					s.pendingMaxAtMS = it.AtMS
					s.pendingOldestMono = s.clock.MonoNow()
				} else {
					if it.AtMS < s.pendingMinAtMS {
						s.pendingMinAtMS = it.AtMS
					}
					if it.AtMS > s.pendingMaxAtMS {
						s.pendingMaxAtMS = it.AtMS
					}
				}
			}
		}
		for _, m := range snapManifests {
			if _, exists := s.manifests[m.SegmentID]; exists {
				s.dirtyManifests[m.SegmentID] = struct{}{}
			}
		}
		s.flushingExact = nil
		s.flushingByQueue = nil
		s.flushingByGroup = nil
		s.flushingByItem = nil
		s.flushingCountByQueue = nil
		s.flushingSegCounts = nil
		s.flushingItems = nil
		s.flushingMinWALSeq = 0
		s.buildPostDeletes = nil
		s.buildPostExcludes = nil
		s.buildExcludedManifests = nil
		s.buildModifiedElig = nil
		s.buildExcludeStoreMeta = false
		s.buildActive = false
		// Keep flushEpoch caught up with ingestEpoch on failed ingest so readers never stall.
		if ie := s.ingestEpoch.Load(); s.flushEpoch.Load() < ie {
			s.flushEpoch.Store(ie)
		}
		close(s.buildDone)
		s.metaMu.Unlock()
	}()

	// Step 2: Build strictly sorted KV slice off-lock across data families only:
	// 0x79 (Order) < 0x7A (Eligibility) < 0x7B (ExactItem). Family 0x7C metadata
	// is written via IndexBackend.Apply to avoid forcing L0 range overlap across
	// every bulk SST ingest.
	kvEntries, dedupExact, existingExact, origEligCounts, pebbleOrderConflicts, schedBytes, exactBytes, err := s.buildSortedSSTEntriesWithConflicts(snapItems)
	if err != nil {
		return pebblepool.IngestStats{}, err
	}

	// Ensure every coldlog segment referenced by this SST is fsynced before
	// ingesting index pointers into Pebble so power loss immediately after
	// IngestSortedSST can never leave dangling segment refs.
	if len(kvEntries) > 0 {
		if err := s.coldlog.SyncAll(); err != nil {
			return pebblepool.IngestStats{}, err
		}
		// an ingested row is durable at once, and a rewrite marker only after an
		// index flush.  a row that is durable without its marker is counted twice
		// after a crash.
		if err := s.flushDirtyApplies(ctx); err != nil {
			return pebblepool.IngestStats{}, err
		}
	}

	var (
		conflictedEligs []eligKey
		stats           pebblepool.IngestStats
	)

	// Step 3: Ingest with zero-resurrection callbacks.
	// Callbacks execute under PartitionHandle.applyMu and acquire s.metaMu once
	// atomically so post-build deletes, excludes, exclude ranges, DB counts, and
	// segment filters are computed against one consistent snapshot.
	if len(kvEntries) > 0 {
		var computedExcludeRanges []pebblepool.KeyRange
		opts := pebblepool.IngestOptions{
			PostBuildExcludeKeys: func() [][]byte {
				// Re-verify any pre-existing exact keys under applyMu (before metaMu)
				// so a concurrent DeleteItem that ran after buildSortedSSTEntries
				// cannot cause us to skip incrementing dbQueueCount/dbGroupCount.
				var verifiedExisting map[exactKey]ExactItemValue
				if len(existingExact) > 0 {
					var xBuf [ExactItemKeyLen]byte
					for ek := range existingExact {
						if raw, ok, gerr := s.index.Get(EncodeExactItemKey(&xBuf, ek.itemKey, ek.enqueueSeq)); gerr == nil && ok {
							if ev, derr := DecodeExactItemVal(raw); derr == nil {
								if verifiedExisting == nil {
									verifiedExisting = make(map[exactKey]ExactItemValue, len(existingExact))
								}
								verifiedExisting[ek] = ev
							}
						}
					}
				}
				// Under Single-Cut, re-verify any Pebble 0x79 order conflicts observed
				// during buildSortedSSTEntries so an SST never overwrites a live or
				// overlay-only-canceled Pebble 0x79 row and breaks 0x79 <-> 0x7B bijection.
				var verifiedOrderConflicts map[orderKey]OrderValue
				if len(pebbleOrderConflicts) > 0 {
					var oBuf [OrderKeyLen]byte
					for okKey := range pebbleOrderConflicts {
						if raw, ok, gerr := s.index.Get(EncodeOrderKey(&oBuf, okKey.queueID, okKey.atMS, okKey.itemKey)); gerr == nil && ok {
							if ov, derr := DecodeOrderVal(raw); derr == nil {
								if verifiedOrderConflicts == nil {
									verifiedOrderConflicts = make(map[orderKey]OrderValue, len(pebbleOrderConflicts))
								}
								verifiedOrderConflicts[okKey] = ov
							}
						}
					}
				}

				s.metaMu.Lock()
				defer s.metaMu.Unlock()
				if s.singleCutEnabled && len(s.flushingExact) > 0 {
					effCut := s.effectiveDurableCutMetaLocked()
					for ek, it := range s.flushingExact {
						// Even if effCut advanced while it sat in pendingExact, never let
						// SST ingest overwrite an existing partition-wide 0x7B row with a
						// different QueueID, GroupID, or AtMS (which would orphan old
						// 0x78/0x79/0x7A rows); route it through activeCut.rewrites ->
						// CommitCheckpointCut Step 3 instead.
						exactConflict := false
						if len(verifiedExisting) > 0 {
							if prevEV, existed := verifiedExisting[ek]; existed &&
								(prevEV.QueueID != it.QueueID || prevEV.GroupID != it.GroupID || prevEV.AtMS != it.AtMS) {
								exactConflict = true
							}
						}
						if it.EnqueueSeq <= effCut && !exactConflict {
							continue
						}
						okKey := orderKey{queueID: it.QueueID, atMS: it.AtMS, itemKey: it.ItemKey}
						if s.isBaseItemMaskedMetaLocked(ek) {
							// Superseded by an overlay delete or rewrite while the SST was
							// building off-lock; drop this base copy so it is excluded from
							// the SST and never resurrected into activeCut.rewrites.
							delete(s.flushingExact, ek)
							delByGroup(s.flushingByGroup, it.GroupID, ek)
							delByItem(s.flushingByItem, it.ItemKey, ek)
							if n := s.flushingCountByQueue[ek.queueID] - 1; n <= 0 {
								delete(s.flushingCountByQueue, ek.queueID)
							} else {
								s.flushingCountByQueue[ek.queueID] = n
							}
							s.decFlushingSegCountMetaLocked(it.Ref.SegmentID)
							restoreSurvivingOrderKeyMetaLocked(s.flushingExact, s.flushingByQueue, s.flushingCountByQueue, okKey, it.EnqueueSeq)
							s.dropCopyMetaLocked(it)
							continue
						}
						if s.isEffectiveCanceledMetaLocked(it.QueueID, it.GroupID, it.EnqueueSeq, it.Flags) {
							continue
						}
						collides := exactConflict || s.hasOrderCollisionWithOverlayMetaLocked(it.QueueID, it.AtMS, it.ItemKey, it.EnqueueSeq)
						if !collides && len(verifiedOrderConflicts) > 0 {
							if ov, hit := verifiedOrderConflicts[okKey]; hit && ov.EnqueueSeq != 0 && ov.EnqueueSeq != it.EnqueueSeq &&
								!s.isCanceledMetaLocked(it.QueueID, ov.GroupID, ov.EnqueueSeq, ov.Flags) {
								collides = true
							}
						}
						if !collides {
							continue
						}
						// Move colliding item out of SST ingest into activeCut.rewrites
						// (manifest/backlog already accounted when it entered pendingExact).
						delete(s.flushingExact, ek)
						delByGroup(s.flushingByGroup, it.GroupID, ek)
						delByItem(s.flushingByItem, it.ItemKey, ek)
						if n := s.flushingCountByQueue[ek.queueID] - 1; n <= 0 {
							delete(s.flushingCountByQueue, ek.queueID)
						} else {
							s.flushingCountByQueue[ek.queueID] = n
						}
						s.decFlushingSegCountMetaLocked(it.Ref.SegmentID)
						restoreSurvivingOrderKeyMetaLocked(s.flushingExact, s.flushingByQueue, s.flushingCountByQueue, okKey, it.EnqueueSeq)
						s.insertActiveCutRewriteMetaLocked(StreamKindImmediate, *it, false)
					}
				}
				// Mark ingest in progress under applyMu so ScanDueEligibility never
				// observes both the ingested SST and flushingExact simultaneously,
				// and rewind any scanHeadFloor below items entering Pebble.
				s.ingestEpoch.Add(1)
				s.scanHeadGen++
				if len(s.scanHeadFloor) > 0 {
					for _, it := range snapItems {
						if floor, ok := s.scanHeadFloor[it.QueueID]; ok && compareScanOrderFloor(it.AtMS, it.ItemKey, floor) < 0 {
							s.scanHeadFloor[it.QueueID] = scanOrderFloor{atMS: it.AtMS, itemKey: it.ItemKey}
						}
					}
				}
				// Compute all deletes, excludes, and range excludes in one metaMu
				// critical section so no concurrent DeleteItem can slip between them.
				highestOrder := highestOrderSeqByKey(snapItems)
				deletes := s.collectPostBuildDeletesMetaLocked(snapItems, highestOrder)
				excludes, conflicts := s.collectPostBuildExcludesMetaLocked(snapItems, highestOrder, origEligCounts)
				// Never allow an SST carrying a replayed older EnqueueSeq to regress
				// a live higher-EnqueueSeq 0x79 order row already in Pebble.
				if len(verifiedOrderConflicts) > 0 {
					var oBuf [OrderKeyLen]byte
					for okKey, ov := range verifiedOrderConflicts {
						if ov.EnqueueSeq > highestOrder[okKey] &&
							!s.isCanceledMetaLocked(okKey.queueID, ov.GroupID, ov.EnqueueSeq, ov.Flags) {
							excludes = append(excludes, slices.Clone(EncodeOrderKey(&oBuf, okKey.queueID, okKey.atMS, okKey.itemKey)))
						}
					}
				}
				conflictedEligs = conflicts
				computedExcludeRanges = s.collectPostBuildExcludeRangesMetaLocked(snapItems)

				// Track exact DB counts, segment filters, and Pebble ingestion
				// generations under applyMu -> metaMu before Pebble ingests the SST.
				ingestedQueueDeltas = make(map[uint64]int64)
				for _, it := range dedupExact {
					ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
					if _, live := s.flushingExact[ek]; !live {
						continue
					}
					if s.isCanceledMetaLocked(it.QueueID, it.GroupID, it.EnqueueSeq, it.Flags) {
						s.dropCopyMetaLocked(&it)
						continue
					}
					keptRows = append(keptRows, it)
					prevEV, existed := verifiedExisting[ek]
					if !existed || prevEV.QueueID != it.QueueID {
						s.dbQueueCount[it.QueueID]++
						ingestedQueueDeltas[it.QueueID]++
					} else {
						replacedRows = append(replacedRows, ColdItem{
							QueueID:    it.QueueID,
							EncodedLen: prevEV.EncodedLen,
							Ref:        prevEV.Ref,
						})
					}
					s.addSegFiltersMetaLocked(it.Ref.SegmentID, it.QueueID, it.GroupID, it.Flags)
					if pg := flushingPutGen[ek]; pg > 0 {
						if _, deleting := s.inFlightDeleted[ek]; deleting && pg > s.inFlightIngestedGen[ek] {
							if prevIngestedGens == nil {
								prevIngestedGens = make(map[exactKey]uint64)
								appliedIngestedGens = make(map[exactKey]uint64)
							}
							prevIngestedGens[ek] = s.inFlightIngestedGen[ek]
							s.inFlightIngestedGen[ek] = pg
							appliedIngestedGens[ek] = pg
						}
					}
				}
				appliedDBCounts = true
				if len(deletes) == 0 {
					return excludes
				}
				if len(excludes) == 0 {
					return deletes
				}
				return append(deletes, excludes...)
			},
			PostBuildExcludeRanges: func() []pebblepool.KeyRange {
				return computedExcludeRanges
			},
			ApplyPostBuildDeletesToDB: false,
		}

		var ingestErr error
		stats, ingestErr = s.index.IngestSortedSST(ctx, pebblepool.NewSliceEntryIterator(kvEntries), opts)
		ingestReturned = true
		// a committed SST continues below.  the index flush there reports a
		// disk that still fails, and the WAL floor stays pinned until it passes.
		if ingestErr != nil && !stats.Committed {
			return stats, ingestErr
		}
	}

	// Step 4: Retire flushingDelta immediately once IngestSortedSST commits
	// durably, pinning pendingSSTMetaWALPins before clearing flushingMinWALSeq so
	// WALReclaimFloor does not advance before metadata Apply + Flush finishes.
	var (
		metaPinID      uint64
		drainUpToPinID uint64
	)
	s.metaMu.Lock()
	s.scanHeadGen++
	if len(s.scanHeadFloor) > 0 {
		for _, it := range snapItems {
			if floor, ok := s.scanHeadFloor[it.QueueID]; ok && compareScanOrderFloor(it.AtMS, it.ItemKey, floor) < 0 {
				s.scanHeadFloor[it.QueueID] = scanOrderFloor{atMS: it.AtMS, itemKey: it.ItemKey}
			}
		}
	}
	if !s.buildExcludeStoreMeta && candMeta.DurableDeltaSeq > s.storeMeta.DurableDeltaSeq {
		s.storeMeta.DurableDeltaSeq = candMeta.DurableDeltaSeq
	}
	if pinWAL := minNonZeroU64(s.flushingMinWALSeq, s.storeMeta.AppliedWALSeq); pinWAL > 0 {
		s.nextSSTMetaPinID++
		metaPinID = s.nextSSTMetaPinID
		s.pendingSSTMetaWALPins[metaPinID] = pinWAL
	}
	drainUpToPinID = s.nextSSTMetaPinID
	s.flushingExact = nil
	s.flushingByQueue = nil
	s.flushingByGroup = nil
	s.flushingByItem = nil
	s.flushingCountByQueue = nil
	s.flushingSegCounts = nil
	s.flushingItems = nil
	s.flushingMinWALSeq = 0
	// the ingest replaced these rows.  their counts stay until the SST commits
	// because GC could otherwise unlink a segment that a row still references.
	for i := range replacedRows {
		s.dropCopyMetaLocked(&replacedRows[i])
	}
	var allConflictedEligs []eligKey
	if len(priorConflictedEligs) == 0 {
		allConflictedEligs = conflictedEligs
	} else if len(conflictedEligs) == 0 {
		allConflictedEligs = priorConflictedEligs
	} else {
		seen := make(map[eligKey]struct{}, len(priorConflictedEligs)+len(conflictedEligs))
		allConflictedEligs = make([]eligKey, 0, len(priorConflictedEligs)+len(conflictedEligs))
		for _, el := range priorConflictedEligs {
			if _, dup := seen[el]; !dup {
				seen[el] = struct{}{}
				allConflictedEligs = append(allConflictedEligs, el)
			}
		}
		for _, el := range conflictedEligs {
			if _, dup := seen[el]; !dup {
				seen[el] = struct{}{}
				allConflictedEligs = append(allConflictedEligs, el)
			}
		}
	}

	ingestedOK = true
	if len(allConflictedEligs) == 0 {
		s.buildPostDeletes = nil
		s.buildPostExcludes = nil
		s.buildExcludedManifests = nil
		s.buildModifiedElig = nil
		s.buildExcludeStoreMeta = false
		s.buildActive = false
		s.flushEpoch.Store(s.ingestEpoch.Load())
		close(s.buildDone)
	}
	s.metaMu.Unlock()

	if len(allConflictedEligs) > 0 {
		var (
			repairErr  error
			repairDone bool
		)
		func() {
			defer func() {
				s.metaMu.Lock()
				if repairDone {
					for _, el := range allConflictedEligs {
						delete(s.pendingConflictedEligs, el)
					}
				} else {
					for _, el := range allConflictedEligs {
						s.pendingConflictedEligs[el] = struct{}{}
					}
					for _, m := range snapManifests {
						if _, exists := s.manifests[m.SegmentID]; exists {
							s.dirtyManifests[m.SegmentID] = struct{}{}
						}
					}
				}
				s.buildPostDeletes = nil
				s.buildPostExcludes = nil
				s.buildExcludedManifests = nil
				s.buildModifiedElig = nil
				s.buildExcludeStoreMeta = false
				s.buildActive = false
				s.flushEpoch.Store(s.ingestEpoch.Load())
				close(s.buildDone)
				s.metaMu.Unlock()
			}()
			repairErr = s.repairConflictedEligibility(context.WithoutCancel(ctx), allConflictedEligs)
			if repairErr == nil {
				repairDone = true
			}
		}()
		s.statsSchedIndexBytes.Add(schedBytes)
		s.statsExactIndexBytes.Add(exactBytes)
		if len(kvEntries) > 0 {
			s.statsSSTIngests.Add(1)
			s.statsSSTKeysIngested.Add(stats.KeyCount)
			s.statsSSTFilteredDeletes.Add(stats.FilteredDeletes)
			s.statsWriteStalls.Add(stats.WriteStallsDelta)
		}
		if repairErr != nil {
			return stats, repairErr
		}
	} else {
		s.statsSchedIndexBytes.Add(schedBytes)
		s.statsExactIndexBytes.Add(exactBytes)
		if len(kvEntries) > 0 {
			s.statsSSTIngests.Add(1)
			s.statsSSTKeysIngested.Add(stats.KeyCount)
			s.statsSSTFilteredDeletes.Add(stats.FilteredDeletes)
			s.statsWriteStalls.Add(stats.WriteStallsDelta)
		}
	}

	// Persist 0x7C manifests and StoreMeta via Apply (outside bulk SSTs) so
	// L0 SSTs do not overlap on metadata keys, then flush all pending Apply mutations.
	// Use WithoutCancel after IngestSortedSST commits so a late caller timeout
	// cannot silently drop dirty manifests or monotonic StoreMeta updates.
	if err := s.persistSSTMetadata(context.WithoutCancel(ctx), snapManifests, candMeta, metaPinID, drainUpToPinID); err != nil {
		return stats, err
	}
	if err := s.flushDirtyApplies(ctx); err != nil {
		return stats, err
	}

	return stats, nil
}

func (s *Store) persistSSTMetadata(ctx context.Context, snapManifests []SegmentManifest, candMeta StoreMeta, metaPinID, drainUpToPinID uint64) error {
	remarkDirty := func() {
		if len(snapManifests) == 0 {
			return
		}
		s.metaMu.Lock()
		for _, m := range snapManifests {
			if _, exists := s.manifests[m.SegmentID]; exists {
				s.dirtyManifests[m.SegmentID] = struct{}{}
			}
		}
		s.metaMu.Unlock()
	}
	if err := ctx.Err(); err != nil {
		remarkDirty()
		return err
	}
	curNextSegID := s.coldlog.NextSegID()
	type drainedPin struct {
		id  uint64
		seq uint64
	}
	var (
		metaBytes       uint64
		consumedMetaPin uint64
		drainedPins     []drainedPin
	)

	if err := s.applyIndex(func(w IndexWriter) error {
		s.metaMu.Lock()
		if s.closed {
			s.metaMu.Unlock()
			return ErrClosed
		}
		liveManifests := make([]SegmentManifest, 0, len(snapManifests))
	manifests:
		for _, m := range snapManifests {
			if cur, exists := s.manifests[m.SegmentID]; exists {
				if _, relocating := s.relocApplyingSrc[m.SegmentID]; relocating {
					// RelocateSegment is mid-commit deleting this manifest from
					// Pebble; skip re-writing it so it cannot resurrect in Pebble.
					continue
				}
				if _, proving := s.provingDeadSegs[m.SegmentID]; proving {
					// proveSegmentDead installed a temporary sentinel manifest;
					// never persist it back to Pebble.
					continue
				}
				if _, overlap := s.pendingIndexedAckDeltaMetaLocked(m.SegmentID); overlap {
					// An in-flight applyIndex writer or parked decrement has a newer
					// manifest count; retry after it settles into s.manifests.
					s.dirtyManifests[m.SegmentID] = struct{}{}
					continue manifests
				}
				liveManifests = append(liveManifests, cur)
				delete(s.dirtyManifests, m.SegmentID)
			}
		}
		if candMeta.DurableDeltaSeq > s.storeMeta.DurableDeltaSeq {
			s.storeMeta.DurableDeltaSeq = candMeta.DurableDeltaSeq
		}
		if curNextSegID > s.storeMeta.NextSegID {
			s.storeMeta.NextSegID = curNextSegID
		}
		metaSnap := s.storeMeta
		drainedPins = nil
		consumedMetaPin = 0
		if metaPinID != 0 {
			if seq, ok := s.pendingSSTMetaWALPins[metaPinID]; ok {
				consumedMetaPin = seq
				drainedPins = append(drainedPins, drainedPin{id: metaPinID, seq: seq})
				delete(s.pendingSSTMetaWALPins, metaPinID)
			}
		}
		if len(s.dirtyManifests) == 0 && !s.buildActive && len(s.pendingConflictedEligs) == 0 && drainUpToPinID != 0 {
			for id, seq := range s.pendingSSTMetaWALPins {
				if id <= drainUpToPinID {
					consumedMetaPin = minNonZeroU64(consumedMetaPin, seq)
					drainedPins = append(drainedPins, drainedPin{id: id, seq: seq})
					delete(s.pendingSSTMetaWALPins, id)
				}
			}
		}
		s.recordDirtyApplyMetaLocked(minNonZeroU64(metaSnap.AppliedWALSeq, consumedMetaPin))
		s.metaMu.Unlock()

		var (
			mKey [SegmentManifestKeyL]byte
			mVal [SegmentManifestValL]byte
			smK  [StoreMetaKeyLen]byte
			smV  [StoreMetaValLen]byte
		)
		for _, m := range liveManifests {
			mk := EncodeSegmentManifestKey(&mKey, m.SegmentID)
			mv := EncodeSegmentManifestVal(&mVal, m)
			if err := w.Set(mk, mv); err != nil {
				return err
			}
			metaBytes += uint64(len(mk) + len(mv))
		}
		kMeta := EncodeStoreMetaKey(&smK)
		vMeta := EncodeStoreMetaVal(&smV, metaSnap)
		if err := w.Set(kMeta, vMeta); err != nil {
			return err
		}
		metaBytes += uint64(len(kMeta) + len(vMeta))
		return nil
	}); err != nil {
		if len(drainedPins) > 0 {
			s.metaMu.Lock()
			for _, p := range drainedPins {
				if p.seq > 0 {
					s.pendingSSTMetaWALPins[p.id] = p.seq
				}
			}
			s.metaMu.Unlock()
		}
		remarkDirty()
		return err
	}
	s.metaMu.Lock()
	s.legacyStoreMeta = false
	s.metaMu.Unlock()
	if metaBytes > 0 {
		s.statsMetaIndexBytes.Add(metaBytes)
	}
	return nil
}

// repairConflictedEligibility recomputes exact 0x7A (Count, MinEnqueueSeq,
// MaxEnqueueSeq) in Pebble for each conflicted (AtMS, QueueID) by scanning its
// narrow 0x79 range inside Apply (under applyMu, before metaMu).
// Invariant: 0x7A.Count equals the exact count of physical 0x79 keys in Pebble
// for (AtMS, QueueID); ScanDueEligibility filters BulkCancel via MaxEnqueueSeq.
func (s *Store) repairConflictedEligibility(ctx context.Context, eligs []eligKey) error {
	if len(eligs) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var preWAL uint64
	s.metaMu.Lock()
	preWAL = s.storeMeta.AppliedWALSeq
	s.metaMu.Unlock()

	return s.applyIndex(func(w IndexWriter) error {
		type computed struct {
			ek     eligKey
			count  uint32
			minSeq uint64
			maxSeq uint64
		}
		results := make([]computed, 0, len(eligs))

		// Scan physical 0x79 keys in Pebble before acquiring s.metaMu to maintain the lock DAG.
		for _, el := range eligs {
			low, up := orderQueueAtMSBounds(el.queueID, el.atMS)
			it, err := s.index.NewIter(low, up)
			if err != nil {
				return err
			}
			var cnt uint32
			var minSeq, maxSeq uint64
			for ok := it.First(); ok; ok = it.Next() {
				ov, verr := DecodeOrderVal(it.Value())
				if verr != nil {
					_ = it.Close()
					return verr
				}
				cnt++
				if minSeq == 0 || (ov.EnqueueSeq > 0 && ov.EnqueueSeq < minSeq) {
					minSeq = ov.EnqueueSeq
				}
				if ov.EnqueueSeq > maxSeq {
					maxSeq = ov.EnqueueSeq
				}
			}
			ierr := it.Error()
			cerr := it.Close()
			if ierr != nil {
				return ierr
			}
			if cerr != nil {
				return cerr
			}
			results = append(results, computed{ek: el, count: cnt, minSeq: minSeq, maxSeq: maxSeq})
		}

		s.metaMu.Lock()
		s.recordDirtyApplyMetaLocked(preWAL)
		s.metaMu.Unlock()

		var kBuf [EligibilityKeyLen]byte
		var vBuf [EligibilityValLen]byte
		for _, r := range results {
			k := EncodeEligibilityKey(&kBuf, r.ek.atMS, r.ek.queueID)
			if r.count == 0 {
				if err := w.Delete(k); err != nil {
					return err
				}
			} else {
				if err := w.Set(k, EncodeEligibilityVal(&vBuf, r.count, r.minSeq, r.maxSeq)); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// FlushIndex flushes any pending Pebble memtable Apply mutations (deletes,
// lazy tombstones, store metadata) to disk so WAL reclamation can advance.
func (s *Store) FlushIndex(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return s.flushDirtyApplies(ctx)
}

// ExternalFlushToken represents an in-progress double-buffered Pebble flush cut
// started by BeginExternalFlush and finished by EndExternalFlush.
type ExternalFlushToken struct {
	seq    uint64
	gen    uint64
	active bool
}

var errExternalFlushAborted = errors.New("coldstore: external flush aborted")

// BeginExternalFlush snapshots the current dirty-apply WAL floor epoch inside
// an Apply barrier so a caller sharing one Pebble DB across many partitions can
// flush the shared DB once and then call EndExternalFlush on every partition.
func (s *Store) BeginExternalFlush(ctx context.Context) (ExternalFlushToken, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ExternalFlushToken{}, err
	}

	s.metaMu.Lock()
	for s.dirtyFlushActive {
		done := s.dirtyFlushDone
		s.metaMu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return ExternalFlushToken{}, ctx.Err()
		}
		s.metaMu.Lock()
	}
	if s.inFlightApplies.Load() == 0 &&
		s.dirtyApplyMinWALSeq == 0 &&
		s.flushingDirtyApplyMinWALSeq == 0 &&
		s.applySeq.Load() <= s.flushedApplySeq.Load() {
		s.metaMu.Unlock()
		return ExternalFlushToken{}, nil
	}
	s.dirtyFlushGen++
	gen := s.dirtyFlushGen
	s.dirtyFlushActive = true
	s.dirtyFlushDone = make(chan struct{})
	s.metaMu.Unlock()

	handedOff := false
	defer func() {
		if !handedOff {
			s.EndExternalFlush(ExternalFlushToken{gen: gen, active: true}, errExternalFlushAborted)
		}
	}()

	var (
		cur         uint64
		hadFlushing bool
	)
	if err := s.index.Apply(func(w IndexWriter) error {
		s.metaMu.Lock()
		cur = s.applySeq.Load()
		s.flushingDirtyApplyMinWALSeq = minNonZeroU64(s.flushingDirtyApplyMinWALSeq, s.dirtyApplyMinWALSeq)
		s.dirtyApplyMinWALSeq = 0
		hadFlushing = s.flushingDirtyApplyMinWALSeq > 0
		s.metaMu.Unlock()
		return nil
	}, 0); err != nil {
		return ExternalFlushToken{}, err
	}

	if cur <= s.flushedApplySeq.Load() && !hadFlushing {
		s.EndExternalFlush(ExternalFlushToken{seq: cur, gen: gen, active: true}, nil)
		handedOff = true
		return ExternalFlushToken{}, nil
	}

	handedOff = true
	return ExternalFlushToken{seq: cur, gen: gen, active: true}, nil
}

// EndExternalFlush completes a flush cut started by BeginExternalFlush.
// Duplicate calls with the same token are safe no-ops.
// On flushErr == nil, it advances flushedApplySeq and clears the flushing WAL
// floor epoch while preserving any newer dirtyApplyMinWALSeq recorded concurrently.
// On error, it restores the flushing WAL floor back into dirtyApplyMinWALSeq.
func (s *Store) EndExternalFlush(tok ExternalFlushToken, flushErr error) {
	if !tok.active {
		return
	}
	s.metaMu.Lock()
	if !s.dirtyFlushActive || s.dirtyFlushGen != tok.gen {
		s.metaMu.Unlock()
		return
	}
	if flushErr == nil {
		for {
			prev := s.flushedApplySeq.Load()
			if prev >= tok.seq || s.flushedApplySeq.CompareAndSwap(prev, tok.seq) {
				break
			}
		}
		s.flushingDirtyApplyMinWALSeq = 0
	} else if s.flushingDirtyApplyMinWALSeq > 0 {
		s.dirtyApplyMinWALSeq = minNonZeroU64(s.dirtyApplyMinWALSeq, s.flushingDirtyApplyMinWALSeq)
		s.flushingDirtyApplyMinWALSeq = 0
	}
	s.dirtyFlushActive = false
	close(s.dirtyFlushDone)
	s.metaMu.Unlock()
}

func (s *Store) flushDirtyApplies(ctx context.Context) error {
	tok, err := s.BeginExternalFlush(ctx)
	if err != nil || !tok.active {
		return err
	}
	finished := false
	defer func() {
		if !finished {
			s.EndExternalFlush(tok, errExternalFlushAborted)
		}
	}()
	flushErr := s.index.Flush(ctx)
	finished = true
	s.EndExternalFlush(tok, flushErr)
	return flushErr
}

func (s *Store) buildSortedSSTEntries(
	snapItems []ColdItem,
) (entries []pebblepool.Entry, dedupExact []ColdItem, existingExact map[exactKey]ExactItemValue, origEligCounts map[eligKey]int, schedBytes, exactBytes uint64, err error) {
	entries, dedupExact, existingExact, origEligCounts, _, schedBytes, exactBytes, err = s.buildSortedSSTEntriesWithConflicts(snapItems)
	return entries, dedupExact, existingExact, origEligCounts, schedBytes, exactBytes, err
}

func (s *Store) buildSortedSSTEntriesWithConflicts(
	snapItems []ColdItem,
) (entries []pebblepool.Entry, dedupExact []ColdItem, existingExact map[exactKey]ExactItemValue, origEligCounts map[eligKey]int, pebbleOrderConflicts map[orderKey]OrderValue, schedBytes, exactBytes uint64, err error) {
	if len(snapItems) == 0 {
		return nil, nil, nil, nil, nil, 0, 0, nil
	}
	// 1. Order (0x79): deduplicate by (QueueID, AtMS, ItemKey), keeping highest EnqueueSeq.
	orderItems := make([]ColdItem, len(snapItems))
	copy(orderItems, snapItems)
	slices.SortFunc(orderItems, func(a, b ColdItem) int {
		if a.QueueID != b.QueueID {
			if a.QueueID < b.QueueID {
				return -1
			}
			return 1
		}
		if a.AtMS != b.AtMS {
			if a.AtMS < b.AtMS {
				return -1
			}
			return 1
		}
		if cmp := bytes.Compare(a.ItemKey[:], b.ItemKey[:]); cmp != 0 {
			return cmp
		}
		if a.EnqueueSeq < b.EnqueueSeq {
			return -1
		}
		if a.EnqueueSeq > b.EnqueueSeq {
			return 1
		}
		return 0
	})
	dedupOrder := orderItems[:0]
	for _, it := range orderItems {
		if n := len(dedupOrder); n > 0 {
			prev := dedupOrder[n-1]
			if prev.QueueID == it.QueueID && prev.AtMS == it.AtMS && prev.ItemKey == it.ItemKey {
				dedupOrder[n-1] = it // higher EnqueueSeq wins
				continue
			}
		}
		dedupOrder = append(dedupOrder, it)
	}

	// 2. Eligibility (0x7A): aggregate (Count, MinEnqueueSeq, MaxEnqueueSeq) per
	// (AtMS, QueueID), only incrementing Count for order keys not already in Pebble.
	// Both lists are in index order so keeping the next existing key across misses
	// costs one seek per empty gap.
	it, err := s.index.NewIter([]byte{FamilyOrder}, []byte{FamilyEligibility + 1})
	if err != nil {
		return nil, nil, nil, nil, nil, 0, 0, err
	}
	defer func() { _ = it.Close() }()
	started := false
	lookup := func(key []byte) (bool, error) {
		if !started || (it.Valid() && bytes.Compare(it.LogicalKey(), key) < 0) {
			started = true
			if !it.SeekGE(key) {
				return false, it.Error()
			}
		}
		return it.Valid() && bytes.Equal(it.LogicalKey(), key), nil
	}
	type eligAgg struct {
		count  uint32
		minSeq uint64
		maxSeq uint64
	}
	eligMap := make(map[eligKey]eligAgg)
	origEligCounts = make(map[eligKey]int)
	var oCheckBuf [OrderKeyLen]byte
	for _, item := range dedupOrder {
		k := eligKey{atMS: item.AtMS, queueID: item.QueueID}
		origEligCounts[k]++
		existsInDB, gerr := lookup(EncodeOrderKey(&oCheckBuf, item.QueueID, item.AtMS, item.ItemKey))
		if gerr != nil {
			return nil, nil, nil, nil, nil, 0, 0, gerr
		}
		agg := eligMap[k]
		if !existsInDB {
			agg.count++
		} else if ov, derr := DecodeOrderVal(it.Value()); derr == nil && ov.EnqueueSeq > 0 && ov.EnqueueSeq != item.EnqueueSeq {
			if pebbleOrderConflicts == nil {
				pebbleOrderConflicts = make(map[orderKey]OrderValue)
			}
			pebbleOrderConflicts[orderKey{queueID: item.QueueID, atMS: item.AtMS, itemKey: item.ItemKey}] = ov
		}
		if agg.minSeq == 0 || (item.EnqueueSeq > 0 && item.EnqueueSeq < agg.minSeq) {
			agg.minSeq = item.EnqueueSeq
		}
		if item.EnqueueSeq > agg.maxSeq {
			agg.maxSeq = item.EnqueueSeq
		}
		eligMap[k] = agg
	}
	eligKeys := make([]eligKey, 0, len(eligMap))
	for k := range eligMap {
		eligKeys = append(eligKeys, k)
	}
	slices.SortFunc(eligKeys, func(a, b eligKey) int {
		if a.atMS != b.atMS {
			if a.atMS < b.atMS {
				return -1
			}
			return 1
		}
		if a.queueID < b.queueID {
			return -1
		}
		if a.queueID > b.queueID {
			return 1
		}
		return 0
	})

	// 3. ExactItem (0x7B): sort strictly by partition-wide (ItemKey, EnqueueSeq).
	exactItems := make([]ColdItem, len(snapItems))
	copy(exactItems, snapItems)
	slices.SortFunc(exactItems, func(a, b ColdItem) int {
		if cmp := bytes.Compare(a.ItemKey[:], b.ItemKey[:]); cmp != 0 {
			return cmp
		}
		if a.EnqueueSeq < b.EnqueueSeq {
			return -1
		}
		if a.EnqueueSeq > b.EnqueueSeq {
			return 1
		}
		if a.QueueID < b.QueueID {
			return -1
		}
		if a.QueueID > b.QueueID {
			return 1
		}
		return 0
	})
	dedupExact = exactItems[:0]
	for _, it := range exactItems {
		if n := len(dedupExact); n > 0 {
			prev := dedupExact[n-1]
			if prev.ItemKey == it.ItemKey && prev.EnqueueSeq == it.EnqueueSeq {
				dedupExact[n-1] = it
				continue
			}
		}
		dedupExact = append(dedupExact, it)
	}

	totalEntries := len(dedupOrder) + len(eligKeys) + 2*len(dedupExact)
	entries = make([]pebblepool.Entry, 0, totalEntries)

	// Emit 0x78 Group entries first (0x78 < 0x79 < 0x7A < 0x7B), sorted ascending.
	for _, it := range dedupExact {
		if it.GroupID == ([16]byte{}) {
			continue
		}
		var kBuf [GroupItemKeyLen]byte
		k := slices.Clone(EncodeGroupItemKey(&kBuf, it.GroupID, it.QueueID, it.ItemKey, it.EnqueueSeq))
		entries = append(entries, pebblepool.Entry{Key: k})
		exactBytes += uint64(len(k))
	}
	slices.SortFunc(entries, func(a, b pebblepool.Entry) int {
		return bytes.Compare(a.Key, b.Key)
	})

	// Emit 0x79 Order entries.
	for _, it := range dedupOrder {
		var kBuf [OrderKeyLen]byte
		var vBuf [OrderValLen]byte
		k := slices.Clone(EncodeOrderKey(&kBuf, it.QueueID, it.AtMS, it.ItemKey))
		v := slices.Clone(EncodeOrderVal(&vBuf, OrderValue{
			EnqueueSeq: it.EnqueueSeq,
			Attempt:    it.Attempt,
			Flags:      it.Flags,
			EncodedLen: it.EncodedLen,
			GroupID:    it.GroupID,
			Ref:        it.Ref,
		}))
		entries = append(entries, pebblepool.Entry{Key: k, Value: v})
		schedBytes += uint64(len(k) + len(v))
	}

	// Emit 0x7A Eligibility entries (merging any existing Pebble count/minSeq/maxSeq).
	for _, ek := range eligKeys {
		var kBuf [EligibilityKeyLen]byte
		k := slices.Clone(EncodeEligibilityKey(&kBuf, ek.atMS, ek.queueID))
		agg := eligMap[ek]
		ok, gerr := lookup(k)
		if gerr != nil {
			return nil, nil, nil, nil, nil, 0, 0, gerr
		}
		if ok {
			exCount, exMinSeq, exMaxSeq, derr := DecodeEligibilityVal(it.Value())
			if derr != nil {
				return nil, nil, nil, nil, nil, 0, 0, derr
			}
			agg.count += exCount
			if exMinSeq > 0 && (agg.minSeq == 0 || exMinSeq < agg.minSeq) {
				agg.minSeq = exMinSeq
			}
			if exMaxSeq > agg.maxSeq {
				agg.maxSeq = exMaxSeq
			}
		}
		if agg.count == 0 {
			continue
		}
		var vBuf [EligibilityValLen]byte
		v := slices.Clone(EncodeEligibilityVal(&vBuf, agg.count, agg.minSeq, agg.maxSeq))
		entries = append(entries, pebblepool.Entry{Key: k, Value: v})
		schedBytes += uint64(len(k) + len(v))
	}

	// Emit 0x7B ExactItem entries and record any keys already in Pebble (replay/overwrite).
	exactIt, err := s.index.NewIter([]byte{FamilyExactItem}, []byte{FamilyExactItem + 1})
	if err != nil {
		return nil, nil, nil, nil, nil, 0, 0, err
	}
	defer func() { _ = exactIt.Close() }()
	exactStarted := false
	lookupExact := func(key []byte) (bool, error) {
		if !exactStarted || (exactIt.Valid() && bytes.Compare(exactIt.LogicalKey(), key) < 0) {
			exactStarted = true
			if !exactIt.SeekGE(key) {
				return false, exactIt.Error()
			}
		}
		return exactIt.Valid() && bytes.Equal(exactIt.LogicalKey(), key), nil
	}
	for _, item := range dedupExact {
		var kBuf [ExactItemKeyLen]byte
		var vBuf [ExactItemValLen]byte
		k := slices.Clone(EncodeExactItemKey(&kBuf, item.ItemKey, item.EnqueueSeq))
		ok, gerr := lookupExact(k)
		if gerr != nil {
			return nil, nil, nil, nil, nil, 0, 0, gerr
		}
		if ok {
			prevEV, derr := DecodeExactItemVal(exactIt.Value())
			if derr != nil {
				return nil, nil, nil, nil, nil, 0, 0, derr
			}
			if existingExact == nil {
				existingExact = make(map[exactKey]ExactItemValue)
			}
			existingExact[exactKey{queueID: item.QueueID, itemKey: item.ItemKey, enqueueSeq: item.EnqueueSeq}] = prevEV
		}
		v := slices.Clone(EncodeExactItemVal(&vBuf, ExactItemValue{
			QueueID:    item.QueueID,
			AtMS:       item.AtMS,
			Attempt:    item.Attempt,
			Flags:      item.Flags,
			EncodedLen: item.EncodedLen,
			GroupID:    item.GroupID,
			Ref:        item.Ref,
		}))
		entries = append(entries, pebblepool.Entry{Key: k, Value: v})
		exactBytes += uint64(len(k) + len(v))
	}

	return entries, dedupExact, existingExact, origEligCounts, pebbleOrderConflicts, schedBytes, exactBytes, nil
}

// highestOrderSeqByKey returns the maximum EnqueueSeq present in snapItems for
// each (QueueID, AtMS, ItemKey) order key. Because buildSortedSSTEntries emits
// one 0x79 row per orderKey for its highest version, post-build delete and
// eligibility exclusion checks share this mapping so they cannot drift.
func highestOrderSeqByKey(snapItems []ColdItem) map[orderKey]uint64 {
	highest := make(map[orderKey]uint64, len(snapItems))
	for _, it := range snapItems {
		okKey := orderKey{queueID: it.QueueID, atMS: it.AtMS, itemKey: it.ItemKey}
		highest[okKey] = max(highest[okKey], it.EnqueueSeq)
	}
	return highest
}

// collectPostBuildDeletesMetaLocked returns every logical key in the SST build
// that was deleted or canceled since the build snapshot was taken.
// Caller holds s.metaMu.
func (s *Store) collectPostBuildDeletesMetaLocked(snapItems []ColdItem, highest map[orderKey]uint64) [][]byte {
	out := make([][]byte, 0, len(s.buildPostDeletes))
	out = append(out, s.buildPostDeletes...)

	for _, it := range snapItems {
		ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
		_, stillLive := s.flushingExact[ek]
		canceled := s.isCanceledMetaLocked(it.QueueID, it.GroupID, it.EnqueueSeq, it.Flags)
		if !stillLive || canceled {
			var xBuf [ExactItemKeyLen]byte
			out = append(out, slices.Clone(EncodeExactItemKey(&xBuf, it.ItemKey, it.EnqueueSeq)))
			if it.GroupID != ([16]byte{}) {
				var gBuf [GroupItemKeyLen]byte
				out = append(out, slices.Clone(EncodeGroupItemKey(&gBuf, it.GroupID, it.QueueID, it.ItemKey, it.EnqueueSeq)))
			}
			ok := orderKey{queueID: it.QueueID, atMS: it.AtMS, itemKey: it.ItemKey}
			// The SST contains one 0x79 row per orderKey, for highest[ok]. Exclude
			// it if and only if that highest version was deleted or canceled: an
			// older live version in flushingByQueue must not keep a dead higher
			// version's order row, and a dead older version must not drop a live
			// higher version's order row.
			if it.EnqueueSeq == highest[ok] {
				var oBuf [OrderKeyLen]byte
				out = append(out, slices.Clone(EncodeOrderKey(&oBuf, it.QueueID, it.AtMS, it.ItemKey)))
			}
		}
	}
	return out
}

// collectPostBuildExcludesMetaLocked returns non-delete exclusions (overwritten
// order keys, relocated/deleted segment manifests, concurrently updated StoreMeta,
// and any 0x7A eligibility keys affected by concurrent deletes/cancels).
// Caller holds s.metaMu.
func (s *Store) collectPostBuildExcludesMetaLocked(
	snapItems []ColdItem,
	highest map[orderKey]uint64,
	origEligCounts map[eligKey]int,
) (excludes [][]byte, conflictedEligs []eligKey) {
	excludes = make([][]byte, 0, len(s.buildPostExcludes)+len(s.buildModifiedElig))
	excludes = append(excludes, s.buildPostExcludes...)

	// Count surviving distinct order keys per (AtMS, QueueID) in snapItems.
	// The SST contains one 0x79 row per orderKey, for highest[okKey].
	survivingOrder := make(map[orderKey]struct{})
	survivingElig := make(map[eligKey]int)
	for _, it := range snapItems {
		ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
		if _, live := s.flushingExact[ek]; !live {
			continue
		}
		if s.isCanceledMetaLocked(it.QueueID, it.GroupID, it.EnqueueSeq, it.Flags) {
			continue
		}
		okKey := orderKey{queueID: it.QueueID, atMS: it.AtMS, itemKey: it.ItemKey}
		if _, dup := survivingOrder[okKey]; dup || it.EnqueueSeq != highest[okKey] {
			continue
		}
		survivingOrder[okKey] = struct{}{}
		survivingElig[eligKey{atMS: it.AtMS, queueID: it.QueueID}]++
	}

	for el, origCnt := range origEligCounts {
		_, modified := s.buildModifiedElig[el]
		if modified || survivingElig[el] != origCnt {
			var eBuf [EligibilityKeyLen]byte
			excludes = append(excludes, slices.Clone(EncodeEligibilityKey(&eBuf, el.atMS, el.queueID)))
			// Only schedule post-ingest repair if items for el survived or DB was modified.
			if survivingElig[el] > 0 || modified {
				conflictedEligs = append(conflictedEligs, el)
			}
		}
	}
	return excludes, conflictedEligs
}

// collectPostBuildExcludeRangesMetaLocked returns queue-wide 0x79 order key
// ranges for any queue whose entire snapItems subset is covered by a post-snapshot
// BulkCancel. Family 0x78 and partition-wide 0x7B keys are excluded individually
// by collectPostBuildDeletesMetaLocked.
// Caller holds s.metaMu.
func (s *Store) collectPostBuildExcludeRangesMetaLocked(snapItems []ColdItem) []pebblepool.KeyRange {
	if len(s.bulkCancels) == 0 || len(snapItems) == 0 {
		return nil
	}
	maxSeqByQueue := make(map[uint64]uint64)
	for _, it := range snapItems {
		if it.EnqueueSeq > maxSeqByQueue[it.QueueID] {
			maxSeqByQueue[it.QueueID] = it.EnqueueSeq
		}
	}
	var ranges []pebblepool.KeyRange
	for qid, maxSeq := range maxSeqByQueue {
		cancelSeq, ok := s.bulkCancels[qid]
		if !ok || cancelSeq < maxSeq {
			continue
		}
		oLow, oUp := orderQueueBounds(qid, math.MaxInt64)
		ranges = append(ranges, pebblepool.KeyRange{Start: oLow, End: oUp})
	}
	return ranges
}
