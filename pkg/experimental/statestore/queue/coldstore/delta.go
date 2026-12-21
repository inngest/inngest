package coldstore

import (
	"bytes"
	"context"
	"math"
	"slices"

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

func (s *Store) addBloomMetaLocked(queueID uint64, itemKey queue.ItemKey) {
	if b := s.bloom.Load(); b != nil {
		b.Add(queueID, itemKey)
	}
	if rb := s.rebuildingBloom; rb != nil {
		rb.Add(queueID, itemKey)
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
	defer s.metaMu.Unlock()

	for i := range items {
		it := items[i]
		// Do not re-expose an item already canceled by a lazy tombstone or deleted
		// while buffered in SpillPool or in flight.
		if s.isCanceledMetaLocked(it.QueueID, it.GroupIDHash, it.EnqueueSeq, it.Flags) {
			continue
		}
		ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
		if _, del := s.inFlightDeleted[ek]; del {
			continue
		}
		if len(bufferedGens) > i && bufferedGens[i] != 0 {
			if s.bufferedLiveGen[ek] != bufferedGens[i] {
				continue
			}
		} else if prevBuf, wasBuf := s.bufferedItems[ek]; wasBuf {
			// A direct (non-buffered) write superseded an older buffered version of ek.
			s.removeBufferedItemMetaLocked(ek, prevBuf.AtMS)
			s.bufferedSpillCount = len(s.bufferedItems)
		}

		// Record bloom bit and rewind ephemeral scan head floor before exposing in pendingDelta.
		s.addBloomMetaLocked(it.QueueID, it.ItemKey)
		s.rewindScanHeadFloorMetaLocked(it.QueueID, it.AtMS, it.ItemKey)

		ok := orderKey{queueID: it.QueueID, atMS: it.AtMS, itemKey: it.ItemKey}
		// Notify any active relocation watcher so it does not clobber a newer
		// EnqueueSeq sharing the same 0x79 order key or mark a shared segment swept.
		for w := range s.relocWatchers {
			if it.EnqueueSeq > w.orderOverwrites[ok] {
				w.orderOverwrites[ok] = it.EnqueueSeq
			}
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
			if prev.Ref.SegmentID != 0 {
				s.decPendingSegCountMetaLocked(prev.Ref.SegmentID)
			}
			s.pendingBytes -= int64(prev.EncodedLen)
			if s.pendingBytes < 0 {
				s.pendingBytes = 0
			}
			if prev.Ref == it.Ref {
				sameRefReplay = true
			} else if prev.Ref.SegmentID != 0 {
				s.decManifestLiveMetaLocked(prev.Ref.SegmentID, prev.EncodedLen)
			}
		} else if prevF, hadFlush := s.flushingExact[ek]; hadFlush && prevF.Ref == it.Ref {
			sameRefReplay = true
		}
		s.pendingExact[ek] = &cp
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
		}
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
	if !s.closed && !s.buildActive {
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

	// Step 1: Wait for any in-flight SST build, then move pendingDelta -> flushingDelta.
	for s.buildActive {
		if s.closed {
			s.metaMu.Unlock()
			return pebblepool.IngestStats{}, ErrClosed
		}
		done := s.buildDone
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

	if len(s.pendingExact) == 0 && len(s.dirtyManifests) == 0 {
		s.metaMu.Unlock()
		if err := s.flushDirtyApplies(ctx); err != nil {
			return pebblepool.IngestStats{}, err
		}
		return pebblepool.IngestStats{}, nil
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

	// Move pending maps into flushing maps so readers keep observing them until
	// IngestSortedSST succeeds, while new spills write cleanly into fresh pending maps.
	s.flushingExact = s.pendingExact
	s.flushingByQueue = s.pendingByQueue
	s.flushingSegCounts = s.pendingSegCounts
	s.flushingItems = snapItems
	s.flushingMinWALSeq = s.pendingMinWALSeq
	s.pendingExact = make(map[exactKey]*ColdItem)
	s.pendingByQueue = make(map[uint64]map[orderKey]*ColdItem)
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

	ingestedOK := false
	defer func() {
		if ingestedOK {
			return
		}
		// Roll back surviving flushing items and dirty manifests back into pendingDelta
		// on error or panic so no live entry is lost and no deleted entry resurrects.
		s.metaMu.Lock()
		for ek, it := range s.flushingExact {
			if s.isCanceledMetaLocked(it.QueueID, it.GroupIDHash, it.EnqueueSeq, it.Flags) {
				continue
			}
			if _, exists := s.pendingExact[ek]; !exists {
				s.pendingExact[ek] = it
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
	kvEntries, origEligCounts, schedBytes, exactBytes, err := s.buildSortedSSTEntries(snapItems)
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
	}

	var (
		conflictedEligs []eligKey
		stats           pebblepool.IngestStats
	)

	// Step 3: Ingest with zero-resurrection callbacks.
	// Callbacks execute under PartitionHandle.applyMu and acquire only s.metaMu
	// (strictly respecting the acyclic lock DAG: applyMu -> ColdStoreMeta).
	if len(kvEntries) > 0 {
		opts := pebblepool.IngestOptions{
			PostBuildDeletes: func() [][]byte {
				s.metaMu.Lock()
				defer s.metaMu.Unlock()
				return s.collectPostBuildDeletesMetaLocked(snapItems)
			},
			PostBuildExcludeKeys: func() [][]byte {
				s.metaMu.Lock()
				defer s.metaMu.Unlock()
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
				excludes, conflicts := s.collectPostBuildExcludesMetaLocked(snapItems, origEligCounts)
				conflictedEligs = conflicts
				return excludes
			},
			PostBuildExcludeRanges: func() []pebblepool.KeyRange {
				s.metaMu.Lock()
				defer s.metaMu.Unlock()
				return s.collectPostBuildExcludeRangesMetaLocked(snapItems)
			},
			ApplyPostBuildDeletesToDB: false,
		}

		var ingestErr error
		stats, ingestErr = s.index.IngestSortedSST(ctx, pebblepool.NewSliceEntryIterator(kvEntries), opts)
		if ingestErr != nil {
			return stats, ingestErr
		}
	}

	// Step 4: Retire flushingDelta immediately once IngestSortedSST commits
	// durably, pinning dirtyApplyMinWALSeq before clearing flushingMinWALSeq so
	// WALReclaimFloor does not advance before metadata Apply + Flush finishes.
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
		s.recordDirtyApplyMetaLocked(pinWAL)
	}
	s.flushingExact = nil
	s.flushingByQueue = nil
	s.flushingSegCounts = nil
	s.flushingItems = nil
	s.flushingMinWALSeq = 0
	ingestedOK = true
	if len(conflictedEligs) == 0 {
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

	if len(conflictedEligs) > 0 {
		repairErr := func() error {
			defer func() {
				s.metaMu.Lock()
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
			return s.repairConflictedEligibility(context.WithoutCancel(ctx), conflictedEligs)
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
	if err := s.persistSSTMetadata(context.WithoutCancel(ctx), snapManifests, candMeta); err != nil {
		return stats, err
	}
	if err := s.flushDirtyApplies(ctx); err != nil {
		return stats, err
	}

	return stats, nil
}

func (s *Store) persistSSTMetadata(ctx context.Context, snapManifests []SegmentManifest, candMeta StoreMeta) error {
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
	var metaBytes uint64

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
				for ack := range s.indexedAcks {
					if _, pending := ack.segments[m.SegmentID]; pending {
						// the ACK batch has the updated count.  retry after
						// its in-memory count includes the same deletes.
						s.dirtyManifests[m.SegmentID] = struct{}{}
						continue manifests
					}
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
		s.recordDirtyApplyMetaLocked(metaSnap.AppliedWALSeq)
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
		remarkDirty()
		return err
	}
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

func (s *Store) flushDirtyApplies(ctx context.Context) error {
	// Read inFlightApplies before applySeq so a completing Apply whose
	// applySeq.Add(1) precedes inFlightApplies.Add(-1) cannot be missed.
	if s.inFlightApplies.Load() == 0 && s.applySeq.Load() <= s.flushedApplySeq.Load() {
		return nil
	}
	// Sample applySeq inside an Apply barrier (holding applyMu) so every
	// applySeq up to cur has committed its batch to Pebble's memtable before
	// s.index.Flush runs.
	var cur uint64
	if err := s.index.Apply(func(w IndexWriter) error {
		cur = s.applySeq.Load()
		return nil
	}, 0); err != nil {
		return err
	}
	if cur <= s.flushedApplySeq.Load() {
		s.metaMu.Lock()
		if s.inFlightApplies.Load() == 0 && s.applySeq.Load() <= s.flushedApplySeq.Load() {
			s.dirtyApplyMinWALSeq = 0
		}
		s.metaMu.Unlock()
		return nil
	}
	if err := s.index.Flush(ctx); err != nil {
		return err
	}
	for {
		prev := s.flushedApplySeq.Load()
		if prev >= cur || s.flushedApplySeq.CompareAndSwap(prev, cur) {
			break
		}
	}
	s.metaMu.Lock()
	if s.inFlightApplies.Load() == 0 && s.applySeq.Load() <= s.flushedApplySeq.Load() {
		s.dirtyApplyMinWALSeq = 0
	}
	s.metaMu.Unlock()
	return nil
}

func (s *Store) buildSortedSSTEntries(
	snapItems []ColdItem,
) (entries []pebblepool.Entry, origEligCounts map[eligKey]int, schedBytes, exactBytes uint64, err error) {
	if len(snapItems) == 0 {
		return nil, nil, 0, 0, nil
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
	// both lists are in index order.  keep the next existing key
	// across misses so an empty range costs one seek for the whole gap.
	it, err := s.index.NewIter([]byte{FamilyOrder}, []byte{FamilyEligibility + 1})
	if err != nil {
		return nil, nil, 0, 0, err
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
	for _, it := range dedupOrder {
		k := eligKey{atMS: it.AtMS, queueID: it.QueueID}
		origEligCounts[k]++
		existsInDB, gerr := lookup(EncodeOrderKey(&oCheckBuf, it.QueueID, it.AtMS, it.ItemKey))
		if gerr != nil {
			return nil, nil, 0, 0, gerr
		}
		agg := eligMap[k]
		if !existsInDB {
			agg.count++
		}
		if agg.minSeq == 0 || (it.EnqueueSeq > 0 && it.EnqueueSeq < agg.minSeq) {
			agg.minSeq = it.EnqueueSeq
		}
		if it.EnqueueSeq > agg.maxSeq {
			agg.maxSeq = it.EnqueueSeq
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

	// 3. ExactItem (0x7B): sort by (QueueID, ItemKey, EnqueueSeq).
	exactItems := make([]ColdItem, len(snapItems))
	copy(exactItems, snapItems)
	slices.SortFunc(exactItems, func(a, b ColdItem) int {
		if a.QueueID != b.QueueID {
			if a.QueueID < b.QueueID {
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
	dedupExact := exactItems[:0]
	for _, it := range exactItems {
		if n := len(dedupExact); n > 0 {
			prev := dedupExact[n-1]
			if prev.QueueID == it.QueueID && prev.ItemKey == it.ItemKey && prev.EnqueueSeq == it.EnqueueSeq {
				dedupExact[n-1] = it
				continue
			}
		}
		dedupExact = append(dedupExact, it)
	}

	totalEntries := len(dedupOrder) + len(eligKeys) + len(dedupExact)
	entries = make([]pebblepool.Entry, 0, totalEntries)

	// Emit 0x79 Order entries.
	for _, it := range dedupOrder {
		var kBuf [OrderKeyLen]byte
		var vBuf [OrderValLen]byte
		k := slices.Clone(EncodeOrderKey(&kBuf, it.QueueID, it.AtMS, it.ItemKey))
		v := slices.Clone(EncodeOrderVal(&vBuf, OrderValue{
			EnqueueSeq:  it.EnqueueSeq,
			Attempt:     it.Attempt,
			Flags:       it.Flags,
			EncodedLen:  it.EncodedLen,
			GroupIDHash: it.GroupIDHash,
			Ref:         it.Ref,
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
			return nil, nil, 0, 0, gerr
		}
		if ok {
			exCount, exMinSeq, exMaxSeq, derr := DecodeEligibilityVal(it.Value())
			if derr != nil {
				return nil, nil, 0, 0, derr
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

	// Emit 0x7B ExactItem entries.
	for _, it := range dedupExact {
		var kBuf [ExactItemKeyLen]byte
		var vBuf [ExactItemValLen]byte
		k := slices.Clone(EncodeExactItemKey(&kBuf, it.QueueID, it.ItemKey, it.EnqueueSeq))
		v := slices.Clone(EncodeExactItemVal(&vBuf, ExactItemValue{
			AtMS:        it.AtMS,
			Attempt:     it.Attempt,
			Flags:       it.Flags,
			EncodedLen:  it.EncodedLen,
			GroupIDHash: it.GroupIDHash,
			Ref:         it.Ref,
		}))
		entries = append(entries, pebblepool.Entry{Key: k, Value: v})
		exactBytes += uint64(len(k) + len(v))
	}

	return entries, origEligCounts, schedBytes, exactBytes, nil
}

// collectPostBuildDeletesMetaLocked returns every logical key in the SST build
// that was deleted or canceled since the build snapshot was taken.
// Caller holds s.metaMu.
func (s *Store) collectPostBuildDeletesMetaLocked(snapItems []ColdItem) [][]byte {
	out := make([][]byte, 0, len(s.buildPostDeletes))
	out = append(out, s.buildPostDeletes...)

	for _, it := range snapItems {
		ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
		_, stillLive := s.flushingExact[ek]
		canceled := s.isCanceledMetaLocked(it.QueueID, it.GroupIDHash, it.EnqueueSeq, it.Flags)
		if !stillLive || canceled {
			var xBuf [ExactItemKeyLen]byte
			out = append(out, slices.Clone(EncodeExactItemKey(&xBuf, it.QueueID, it.ItemKey, it.EnqueueSeq)))
			ok := orderKey{queueID: it.QueueID, atMS: it.AtMS, itemKey: it.ItemKey}
			keepOrder := false
			if qMap, exists := s.flushingByQueue[it.QueueID]; exists {
				if cur, found := qMap[ok]; found && !s.isCanceledMetaLocked(cur.QueueID, cur.GroupIDHash, cur.EnqueueSeq, cur.Flags) {
					keepOrder = true
				}
			}
			if !keepOrder {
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
	origEligCounts map[eligKey]int,
) (excludes [][]byte, conflictedEligs []eligKey) {
	excludes = make([][]byte, 0, len(s.buildPostExcludes)+len(s.buildModifiedElig))
	excludes = append(excludes, s.buildPostExcludes...)

	// Count surviving distinct order keys per (AtMS, QueueID) in snapItems.
	survivingOrder := make(map[orderKey]struct{})
	survivingElig := make(map[eligKey]int)
	for _, it := range snapItems {
		ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
		if _, live := s.flushingExact[ek]; !live {
			continue
		}
		if s.isCanceledMetaLocked(it.QueueID, it.GroupIDHash, it.EnqueueSeq, it.Flags) {
			continue
		}
		okKey := orderKey{queueID: it.QueueID, atMS: it.AtMS, itemKey: it.ItemKey}
		if _, dup := survivingOrder[okKey]; dup {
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

// collectPostBuildExcludeRangesMetaLocked returns queue-wide key ranges for any
// queue whose entire snapItems subset is covered by a post-snapshot BulkCancel.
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
		xLow := make([]byte, 1+8)
		xLow[0] = FamilyExactItem
		copy(xLow[1:9], oLow[1:9])
		var xUp []byte
		if qid == math.MaxUint64 {
			xUp = []byte{FamilyExactItem + 1}
		} else {
			xUp = make([]byte, 1+8)
			xUp[0] = FamilyExactItem
			copy(xUp[1:9], oUp[1:9])
		}
		ranges = append(ranges, pebblepool.KeyRange{Start: xLow, End: xUp})
	}
	return ranges
}
