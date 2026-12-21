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

type groupCancelKey struct {
	queueID     uint64
	groupIDHash uint64
}

func (s *Store) addBloomMetaLocked(queueID uint64, itemKey queue.ItemKey) {
	if b := s.bloom.Load(); b != nil {
		b.Add(queueID, itemKey)
	}
	if rb := s.rebuildingBloom; rb != nil {
		rb.Add(queueID, itemKey)
	}
}

func (s *Store) insertPendingItems(kind coldlog.StreamKind, items []ColdItem) {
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
		if s.isCanceledMetaLocked(it.QueueID, it.GroupIDHash, it.EnqueueSeq) {
			continue
		}
		ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
		if _, del := s.inFlightDeleted[ek]; del {
			continue
		}
		if _, del := s.bufferedDeletes[ek]; del {
			continue
		}

		// Record bloom bit before exposing in pendingDelta.
		s.addBloomMetaLocked(it.QueueID, it.ItemKey)

		ok := orderKey{queueID: it.QueueID, atMS: it.AtMS, itemKey: it.ItemKey}
		// Notify any active relocation watcher so it does not clobber a newer
		// EnqueueSeq sharing the same 0x79 order key.
		for w := range s.relocWatchers {
			if it.EnqueueSeq > w.orderOverwrites[ok] {
				w.orderOverwrites[ok] = it.EnqueueSeq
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
		if prev, hadPrev := s.pendingExact[ek]; hadPrev && prev.Ref.SegmentID != 0 {
			s.decPendingSegCountMetaLocked(prev.Ref.SegmentID)
		}
		s.pendingExact[ek] = &cp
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
		}
		if it.WALSeq > 0 && (s.pendingMinWALSeq == 0 || it.WALSeq < s.pendingMinWALSeq) {
			s.pendingMinWALSeq = it.WALSeq
		}

		s.recordManifestAddMetaLocked(kind, it)
	}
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
			SegmentID:  segID,
			StreamKind: kind,
			MinWALSeq:  it.WALSeq,
			MaxWALSeq:  it.WALSeq,
			LiveCount:  1,
			LiveBytes:  uint64(it.EncodedLen),
			MinAtMS:    it.AtMS,
			MaxAtMS:    it.AtMS,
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
	if s.cfg.MaxSSTDueSpanMS > 0 && uint64(s.pendingMaxAtMS)-uint64(s.pendingMinAtMS) >= uint64(s.cfg.MaxSSTDueSpanMS) {
		return true
	}
	if s.cfg.MaxPendingDeltaAge > 0 && s.clock.MonoNow()-s.pendingOldestMono >= s.cfg.MaxPendingDeltaAge {
		return true
	}
	return false
}

func (s *Store) maybeAutoFlushPendingSST(ctx context.Context) error {
	if s.cfg.DisableAutoSSTFlush {
		return nil
	}
	s.metaMu.Lock()
	need := s.shouldFlushPendingSSTMetaLocked() && !s.buildActive && !s.closed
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
	s.pendingMinAtMS = 0
	s.pendingMaxAtMS = 0
	s.pendingOldestMono = 0
	s.pendingMinWALSeq = 0
	clear(s.dirtyManifests)

	s.buildActive = true
	s.buildDone = make(chan struct{})
	s.buildPostDeletes = nil
	s.buildPostExcludes = nil
	s.buildExcludedManifests = make(map[uint64]struct{})
	s.buildModifiedElig = make(map[eligKey]struct{})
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
			if s.isCanceledMetaLocked(it.QueueID, it.GroupIDHash, it.EnqueueSeq) {
				continue
			}
			if _, exists := s.pendingExact[ek]; !exists {
				s.pendingExact[ek] = it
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

	// Step 2: Build strictly sorted KV slice off-lock in ascending family order:
	// 0x79 (Order) < 0x7A (Eligibility) < 0x7B (ExactItem) < 0x7C (Manifests + StoreMeta).
	kvEntries, origEligCounts, schedBytes, exactBytes, metaBytes, err := s.buildSortedSSTEntries(snapItems, snapManifests, candMeta)
	if err != nil {
		return pebblepool.IngestStats{}, err
	}

	var conflictedEligs []eligKey

	// Step 3: Ingest with zero-resurrection callbacks.
	// Callbacks execute under PartitionHandle.applyMu and acquire only s.metaMu
	// (strictly respecting the acyclic lock DAG: applyMu -> ColdStoreMeta).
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
			// observes both the ingested SST and flushingExact simultaneously.
			s.ingestEpoch.Add(1)
			excludes, conflicts := s.collectPostBuildExcludesMetaLocked(snapItems, snapManifests, origEligCounts)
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

	stats, err := s.index.IngestSortedSST(ctx, pebblepool.NewSliceEntryIterator(kvEntries), opts)
	if err != nil {
		return stats, err
	}

	// Step 4: Retire flushingDelta immediately once IngestSortedSST commits
	// durably, before flushing unrelated Apply mutations so a canceled flush
	// cannot roll back an already-ingested SST. If any 0x7A keys need repair,
	// keep buildActive=true and flushEpoch < ingestEpoch until repair finishes
	// so ScanDueEligibility never observes a transient gap.
	s.metaMu.Lock()
	if !s.buildExcludeStoreMeta && candMeta.DurableDeltaSeq > s.storeMeta.DurableDeltaSeq {
		s.storeMeta.DurableDeltaSeq = candMeta.DurableDeltaSeq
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
		s.statsMetaIndexBytes.Add(metaBytes)
		s.statsSSTIngests.Add(1)
		s.statsSSTKeysIngested.Add(stats.KeyCount)
		s.statsSSTFilteredDeletes.Add(stats.FilteredDeletes)
		s.statsWriteStalls.Add(stats.WriteStallsDelta)
		if repairErr != nil {
			return stats, repairErr
		}
	} else {
		s.statsSchedIndexBytes.Add(schedBytes)
		s.statsExactIndexBytes.Add(exactBytes)
		s.statsMetaIndexBytes.Add(metaBytes)
		s.statsSSTIngests.Add(1)
		s.statsSSTKeysIngested.Add(stats.KeyCount)
		s.statsSSTFilteredDeletes.Add(stats.FilteredDeletes)
		s.statsWriteStalls.Add(stats.WriteStallsDelta)
	}

	// Flush any pending Apply mutations (tombstones, deletes, relocations,
	// StoreMeta) so crash recovery sees a fully consistent durable state.
	if err := s.flushDirtyApplies(ctx); err != nil {
		return stats, err
	}

	return stats, nil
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

	return s.index.Apply(func(w IndexWriter) error {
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
	}, 0)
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
	cur := s.applySeq.Load()
	if cur <= s.flushedApplySeq.Load() {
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
	if s.applySeq.Load() <= s.flushedApplySeq.Load() {
		s.dirtyApplyMinWALSeq = 0
	}
	s.metaMu.Unlock()
	return nil
}

func (s *Store) buildSortedSSTEntries(
	snapItems []ColdItem,
	snapManifests []SegmentManifest,
	candMeta StoreMeta,
) (entries []pebblepool.Entry, origEligCounts map[eligKey]int, schedBytes, exactBytes, metaBytes uint64, err error) {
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
		_, existsInDB, gerr := s.index.Get(EncodeOrderKey(&oCheckBuf, it.QueueID, it.AtMS, it.ItemKey))
		if gerr != nil {
			return nil, nil, 0, 0, 0, gerr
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

	// 4. SegmentManifests (0x7C|0x01) sorted by SegID ascending.
	sortedManifests := make([]SegmentManifest, len(snapManifests))
	copy(sortedManifests, snapManifests)
	slices.SortFunc(sortedManifests, func(a, b SegmentManifest) int {
		if a.SegmentID < b.SegmentID {
			return -1
		}
		if a.SegmentID > b.SegmentID {
			return 1
		}
		return 0
	})

	totalEntries := len(dedupOrder) + len(eligKeys) + len(dedupExact) + len(sortedManifests) + 1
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
		existingRaw, ok, gerr := s.index.Get(k)
		if gerr != nil {
			return nil, nil, 0, 0, 0, gerr
		}
		if ok {
			exCount, exMinSeq, exMaxSeq, derr := DecodeEligibilityVal(existingRaw)
			if derr != nil {
				return nil, nil, 0, 0, 0, derr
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

	// Emit 0x7C|0x01 SegmentManifest entries.
	for _, m := range sortedManifests {
		var kBuf [SegmentManifestKeyL]byte
		var vBuf [SegmentManifestValL]byte
		k := slices.Clone(EncodeSegmentManifestKey(&kBuf, m.SegmentID))
		v := slices.Clone(EncodeSegmentManifestVal(&vBuf, m))
		entries = append(entries, pebblepool.Entry{Key: k, Value: v})
		metaBytes += uint64(len(k) + len(v))
	}

	// Emit 0x7C|0x04 StoreMeta entry.
	var smK [StoreMetaKeyLen]byte
	var smV [StoreMetaValLen]byte
	kMeta := slices.Clone(EncodeStoreMetaKey(&smK))
	vMeta := slices.Clone(EncodeStoreMetaVal(&smV, candMeta))
	entries = append(entries, pebblepool.Entry{Key: kMeta, Value: vMeta})
	metaBytes += uint64(len(kMeta) + len(vMeta))

	return entries, origEligCounts, schedBytes, exactBytes, metaBytes, nil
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
		canceled := s.isCanceledMetaLocked(it.QueueID, it.GroupIDHash, it.EnqueueSeq)
		if !stillLive || canceled {
			var xBuf [ExactItemKeyLen]byte
			out = append(out, slices.Clone(EncodeExactItemKey(&xBuf, it.QueueID, it.ItemKey, it.EnqueueSeq)))
			ok := orderKey{queueID: it.QueueID, atMS: it.AtMS, itemKey: it.ItemKey}
			keepOrder := false
			if qMap, exists := s.flushingByQueue[it.QueueID]; exists {
				if cur, found := qMap[ok]; found && !s.isCanceledMetaLocked(cur.QueueID, cur.GroupIDHash, cur.EnqueueSeq) {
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
	snapManifests []SegmentManifest,
	origEligCounts map[eligKey]int,
) (excludes [][]byte, conflictedEligs []eligKey) {
	excludes = make([][]byte, 0, len(s.buildPostExcludes)+len(s.buildExcludedManifests)+len(s.buildModifiedElig)+1)
	excludes = append(excludes, s.buildPostExcludes...)

	// Count surviving distinct order keys per (AtMS, QueueID) in snapItems.
	survivingOrder := make(map[orderKey]struct{})
	survivingElig := make(map[eligKey]int)
	for _, it := range snapItems {
		ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
		if _, live := s.flushingExact[ek]; !live {
			continue
		}
		if s.isCanceledMetaLocked(it.QueueID, it.GroupIDHash, it.EnqueueSeq) {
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

	for _, m := range snapManifests {
		if _, excluded := s.buildExcludedManifests[m.SegmentID]; excluded {
			var kBuf [SegmentManifestKeyL]byte
			excludes = append(excludes, slices.Clone(EncodeSegmentManifestKey(&kBuf, m.SegmentID)))
		}
	}
	if s.buildExcludeStoreMeta {
		var smK [StoreMetaKeyLen]byte
		excludes = append(excludes, slices.Clone(EncodeStoreMetaKey(&smK)))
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
