package coldstore

import (
	"context"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
)

const (
	// DefaultGCRelocateLiveRatio is the live-byte ratio below which a sealed
	// segment with dead items becomes eligible for online compaction relocation.
	DefaultGCRelocateLiveRatio float64 = 0.25
	// DefaultGCMaxRelocateSegments bounds how many sealed segments are relocated per GC tick.
	DefaultGCMaxRelocateSegments int = 2
	// DefaultGCMaxRelocateBytes bounds total live bytes relocated per GC tick.
	DefaultGCMaxRelocateBytes int64 = 8 << 20
	// DefaultGCBloomRebuildThreshold triggers a coldItemBloom rebuild after this
	// many inserts since the last rebuild to keep false-positive rates low.
	DefaultGCBloomRebuildThreshold uint64 = 200_000
)

// MaintenanceGCConfig configures one online garbage-collection and compaction tick.
type MaintenanceGCConfig struct {
	RelocateLiveRatio     float64
	RelocateIdleAge       time.Duration
	MaxRelocateSegments   int
	MaxRelocateBytes      int64
	SealIdleAge           time.Duration
	BloomRebuildThreshold uint64
}

func (c MaintenanceGCConfig) normalize() MaintenanceGCConfig {
	if c.RelocateLiveRatio <= 0 {
		c.RelocateLiveRatio = DefaultGCRelocateLiveRatio
	}
	if c.MaxRelocateSegments <= 0 {
		c.MaxRelocateSegments = DefaultGCMaxRelocateSegments
	}
	if c.MaxRelocateBytes <= 0 {
		c.MaxRelocateBytes = DefaultGCMaxRelocateBytes
	}
	if c.BloomRebuildThreshold == 0 {
		c.BloomRebuildThreshold = DefaultGCBloomRebuildThreshold
	}
	return c
}

// MaintenanceGCStats summarizes work completed by one RunMaintenanceGC tick.
type MaintenanceGCStats struct {
	SealedByAge        int
	RecycledSegments   int
	RelocatedSegments  int
	RelocatedLiveBytes uint64
	FreedBytes         uint64
	PrunedGroupCancels int
	BloomRebuilt       bool
}

// ColdDiskStats reports current coldlog segment storage and garbage metrics.
type ColdDiskStats struct {
	TotalSegmentBytes uint64
	LiveBytes         uint64
	GarbageBytes      uint64
	ActiveSegments    int
	SealedSegments    int
	RecycledTotal     uint64
	RelocatedTotal    uint64
	LiveRatio         float64
}

type sparseSample struct {
	liveCount uint32
	since     time.Duration
	firstSeen time.Duration
}

type relocCandidate struct {
	observedCount uint32
	checkDrain    bool
	segID         uint64
	liveBytes     uint64
	fileSize      uint64
	liveRatio     float64
}

// RunMaintenanceGC runs one online maintenance GC tick:
//  1. Optionally seals idle active segments older than cfg.SealIdleAge.
//  2. Recycles zero-live sealed segments (flushing pending Pebble deletes first
//     for crash safety) and deletes manifest keys for physically removed segments.
//  3. Relocates the sparsest partly-live sealed segments within configured
//     segment and byte budgets, then recycles newly eligible segments.
func (s *Store) RunMaintenanceGC(ctx context.Context, cfg MaintenanceGCConfig) (MaintenanceGCStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return MaintenanceGCStats{}, err
	}
	cfg = cfg.normalize()

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return MaintenanceGCStats{}, ErrClosed
	}
	s.opWG.Add(1)
	s.metaMu.Unlock()
	defer s.opWG.Done()

	var stats MaintenanceGCStats

	// Step 1: Optionally seal idle active segments so sparse or empty segments become GC-eligible.
	if cfg.SealIdleAge > 0 {
		s.writeMu.Lock()
		s.metaMu.Lock()
		closed := s.closed
		s.metaMu.Unlock()
		if closed {
			s.writeMu.Unlock()
			return stats, ErrClosed
		}
		sealed, err := s.coldlog.SealIdleOlderThan(cfg.SealIdleAge)
		s.writeMu.Unlock()
		if err != nil {
			return stats, err
		}
		stats.SealedByAge = sealed
	}

	// Step 2: Recycle sealed segments with LiveCount == 0 and no pending/flushing/relocation refs,
	// and sweep any orphan manifests for segments already deleted from coldlog.
	segs := s.coldlog.ListSegments()
	allSegIDs := make(map[uint64]struct{}, len(segs))
	sealedSizes := make(map[uint64]uint64, len(segs))
	for _, seg := range segs {
		allSegIDs[seg.SegmentID] = struct{}{}
		if seg.Sealed && seg.RelocPins == 0 {
			sealedSizes[seg.SegmentID] = seg.FileSize
		}
	}

	var zeroLive []uint64
	var orphanManifests []uint64
	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return stats, ErrClosed
	}
	hasCancelsStep2 := len(s.groupCancels) > 0 || len(s.bulkCancels) > 0
	for segID, m := range s.manifests {
		if s.pendingSegCounts[segID] > 0 || s.flushingSegCounts[segID] > 0 || s.relocDestSegs[segID] > 0 {
			continue
		}
		if _, present := allSegIDs[segID]; !present {
			orphanManifests = append(orphanManifests, segID)
			continue
		}
		if _, isSealed := sealedSizes[segID]; isSealed && m.LiveCount == 0 {
			// Defer segments that may still have unswept canceled 0x79/0x7A/0x7B
			// keys in Pebble (for example after reopen) to Step 3 RelocateSegment
			// so those Pebble keys are deleted before the segment is unlinked.
			if hasCancelsStep2 && m.DeadCount > 0 && m.MinEnqueueSeq > 0 &&
				s.maxCancelSeq >= m.MinEnqueueSeq && s.sweptCancelSeq[segID] < s.maxCancelSeq {
				continue
			}
			zeroLive = append(zeroLive, segID)
		}
	}
	for segID := range sealedSizes {
		if _, hasMan := s.manifests[segID]; hasMan {
			continue
		}
		if s.pendingSegCounts[segID] > 0 || s.flushingSegCounts[segID] > 0 || s.relocDestSegs[segID] > 0 {
			continue
		}
		zeroLive = append(zeroLive, segID)
	}
	s.metaMu.Unlock()

	if len(zeroLive) > 0 || len(orphanManifests) > 0 {
		// Pass a writeMu barrier so any pre-seal Spill/PutDirectCold that appended
		// to one of these segments has published its entries into pendingExact and manifests.
		s.writeMu.Lock()
		s.writeMu.Unlock()

		// Pass an applyIndex barrier so any in-flight DeleteItem that already decremented
		// manifest.LiveCount to 0 has committed its batch to Pebble (or rolled back),
		// and persist monotonic StoreMeta.NextSegID BEFORE FlushIndex and physical unlink.
		curNextSegID := s.coldlog.NextSegID()
		var verifiedZero []uint64
		var verifiedOrphans []uint64
		if err := s.applyIndex(func(w IndexWriter) error {
			s.metaMu.Lock()
			if s.closed {
				s.metaMu.Unlock()
				return ErrClosed
			}
			hasCancelsVerify := len(s.groupCancels) > 0 || len(s.bulkCancels) > 0
			verifiedZero = make([]uint64, 0, len(zeroLive))
			for _, segID := range zeroLive {
				if s.pendingSegCounts[segID] > 0 || s.flushingSegCounts[segID] > 0 || s.relocDestSegs[segID] > 0 {
					continue
				}
				m, ok := s.manifests[segID]
				if ok {
					if m.LiveCount != 0 {
						continue
					}
					if hasCancelsVerify && m.DeadCount > 0 && m.MinEnqueueSeq > 0 &&
						s.maxCancelSeq >= m.MinEnqueueSeq && s.sweptCancelSeq[segID] < s.maxCancelSeq {
						continue
					}
				}
				verifiedZero = append(verifiedZero, segID)
			}
			verifiedOrphans = make([]uint64, 0, len(orphanManifests))
			for _, segID := range orphanManifests {
				if _, ok := s.manifests[segID]; !ok {
					continue
				}
				if s.pendingSegCounts[segID] > 0 || s.flushingSegCounts[segID] > 0 || s.relocDestSegs[segID] > 0 {
					continue
				}
				verifiedOrphans = append(verifiedOrphans, segID)
			}
			var writeMeta bool
			var metaSnap StoreMeta
			if len(verifiedZero) > 0 {
				if curNextSegID > s.storeMeta.NextSegID {
					s.storeMeta.NextSegID = curNextSegID
				}
				metaSnap = s.storeMeta
				s.recordDirtyApplyMetaLocked(metaSnap.AppliedWALSeq)
				writeMeta = true
			}
			s.metaMu.Unlock()

			if writeMeta {
				var smK [StoreMetaKeyLen]byte
				var smV [StoreMetaValLen]byte
				return w.Set(EncodeStoreMetaKey(&smK), EncodeStoreMetaVal(&smV, metaSnap))
			}
			return nil
		}); err != nil {
			return stats, err
		}
		zeroLive = verifiedZero
		orphanManifests = verifiedOrphans
	}

	if len(zeroLive) > 0 {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		// Ensure all Pebble deletes and monotonic NextSegID are durable before
		// unlinking physical segment files.
		if err := s.FlushIndex(ctx); err != nil {
			return stats, err
		}

		slices.Sort(zeroLive)
		directDeletes := 0
		for _, segID := range zeroLive {
			deletedNow, err := s.coldlog.MarkEligibleForRecycle(segID)
			if err != nil {
				if errors.Is(err, coldlog.ErrSegmentNotFound) || errors.Is(err, coldlog.ErrSegmentNotSealed) {
					continue
				}
				return stats, err
			}
			if deletedNow {
				directDeletes++
			}
		}
		extraRecycled, err := s.coldlog.RecycleEligible()
		if err != nil {
			return stats, err
		}

		var confirmedDeleted []uint64
		for _, segID := range zeroLive {
			if _, exists := s.coldlog.SegmentInfo(segID); !exists {
				confirmedDeleted = append(confirmedDeleted, segID)
				stats.FreedBytes += sealedSizes[segID]
			}
		}
		totalRecycled := directDeletes + extraRecycled
		if totalRecycled > 0 {
			stats.RecycledSegments += totalRecycled
			s.statsRecycledSegments.Add(uint64(totalRecycled))
		}

		confirmedDeleted = append(confirmedDeleted, orphanManifests...)
		if len(confirmedDeleted) > 0 {
			if err := s.deleteRecycledManifests(ctx, confirmedDeleted); err != nil {
				return stats, err
			}
		}
	} else {
		// Sweep any segments that were marked eligible earlier and whose read pins
		// have since dropped (deferred off the hot read path).
		extraRecycled, err := s.coldlog.RecycleEligible()
		if err != nil {
			return stats, err
		}
		if extraRecycled > 0 {
			stats.RecycledSegments += extraRecycled
			s.statsRecycledSegments.Add(uint64(extraRecycled))
		}
		if len(orphanManifests) > 0 {
			if err := s.deleteRecycledManifests(ctx, orphanManifests); err != nil {
				return stats, err
			}
		}
	}

	// Step 3: Relocate the sparsest partly-live sealed segments (and segments
	// covered by unswept group/bulk cancel tombstones) within configured budgets.
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	segs = s.coldlog.ListSegments()
	var candidates []relocCandidate

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return stats, ErrClosed
	}
	hasCancels := len(s.groupCancels) > 0 || len(s.bulkCancels) > 0
	curMaxCancel := s.maxCancelSeq
	now := s.clock.MonoNow()
	var samples map[uint64]sparseSample
	for _, seg := range segs {
		if !seg.Sealed || seg.EligibleGC || seg.RelocPins > 0 || seg.FileSize == 0 {
			continue
		}
		if s.relocDestSegs[seg.SegmentID] > 0 {
			continue
		}
		m, ok := s.manifests[seg.SegmentID]
		if !ok {
			continue
		}
		// Include segments with LiveCount == 0 when dead/canceled Pebble keys
		// still reference them (for example after reopen with canceled 0x7B keys).
		if m.LiveCount == 0 && m.DeadCount == 0 {
			continue
		}
		ratio := float64(m.LiveBytes) / float64(seg.FileSize)
		sparse := m.DeadCount > 0 && ratio < cfg.RelocateLiveRatio
		cancelCovered := hasCancels && m.MinEnqueueSeq > 0 && curMaxCancel >= m.MinEnqueueSeq && s.sweptCancelSeq[seg.SegmentID] < curMaxCancel
		// A draining segment can reach zero without a copy, but bound the total
		// wait so trickle drains and nearly empty segments still compact.
		checkDrain := sparse && !cancelCovered && cfg.RelocateIdleAge > 0 && m.LiveCount > 0
		if checkDrain {
			prev, seen := s.sparseSegments[seg.SegmentID]
			if !seen {
				prev = sparseSample{liveCount: m.LiveCount, since: now, firstSeen: now}
			} else if prev.liveCount != m.LiveCount {
				prev.liveCount = m.LiveCount
				prev.since = now
			}
			if samples == nil {
				samples = make(map[uint64]sparseSample)
			}
			samples[seg.SegmentID] = prev
			maxWait := cfg.RelocateIdleAge * 6
			if maxWait/6 != cfg.RelocateIdleAge {
				maxWait = math.MaxInt64
			}
			if now-prev.since < cfg.RelocateIdleAge && now-prev.firstSeen < maxWait && ratio >= 0.05 {
				continue
			}
			if now-prev.firstSeen >= maxWait || ratio < 0.05 {
				checkDrain = false
			}
		}
		if sparse || cancelCovered {
			candidates = append(candidates, relocCandidate{
				checkDrain: checkDrain, observedCount: m.LiveCount,
				segID:     seg.SegmentID,
				liveBytes: m.LiveBytes,
				fileSize:  seg.FileSize,
				liveRatio: ratio,
			})
		}
	}
	s.sparseSegments = samples
	s.metaMu.Unlock()

	slices.SortFunc(candidates, func(a, b relocCandidate) int {
		if a.liveRatio < b.liveRatio {
			return -1
		}
		if a.liveRatio > b.liveRatio {
			return 1
		}
		if a.segID < b.segID {
			return -1
		}
		if a.segID > b.segID {
			return 1
		}
		return 0
	})

	for _, cand := range candidates {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		if stats.RelocatedSegments >= cfg.MaxRelocateSegments {
			break
		}
		if int64(stats.RelocatedLiveBytes) >= cfg.MaxRelocateBytes {
			break
		}
		if int64(stats.RelocatedLiveBytes+cand.liveBytes) > cfg.MaxRelocateBytes {
			continue
		}

		if cand.checkDrain {
			m, ok := s.SegmentManifest(cand.segID)
			if !ok || m.LiveCount != cand.observedCount {
				continue
			}
		}
		_, err := s.RelocateSegment(ctx, cand.segID)
		if err != nil {
			if errors.Is(err, coldlog.ErrSegmentNotFound) ||
				errors.Is(err, coldlog.ErrSegmentRelocating) ||
				errors.Is(err, coldlog.ErrSegmentNotSealed) {
				continue
			}
			return stats, err
		}
		stats.RelocatedSegments++
		stats.RelocatedLiveBytes += cand.liveBytes
		if _, exists := s.coldlog.SegmentInfo(cand.segID); !exists {
			stats.RecycledSegments++
			stats.FreedBytes += cand.fileSize
		}
	}

	if stats.RelocatedSegments > 0 {
		extra, err := s.coldlog.RecycleEligible()
		if err != nil {
			return stats, err
		}
		if extra > 0 {
			stats.RecycledSegments += extra
			s.statsRecycledSegments.Add(uint64(extra))
		}
	}

	// Step 4: Prune obsolete partition-wide CancelGroup tombstones once all live
	// segments, manifests, and in-memory deltas have MinEnqueueSeq strictly above cancelSeq.
	pruned, err := s.pruneObsoleteGroupCancels(ctx)
	if err != nil {
		return stats, err
	}
	stats.PrunedGroupCancels = pruned

	// Step 5: Rebuild coldItemBloom once insert count crosses saturation threshold.
	if s.bloomInserts.Load() >= cfg.BloomRebuildThreshold {
		if err := s.RebuildBloom(ctx); err != nil {
			return stats, err
		}
		stats.BloomRebuilt = true
	}

	// Step 6: Prune relocation remap entries and ephemeral scan-head floor hints
	// whose queues/segments have drained so memory returns to zero post-drain.
	s.pruneDeadRelocRemaps()
	s.pruneScanHeadFloor()

	return stats, nil
}

func (s *Store) pruneObsoleteGroupCancels(ctx context.Context) (int, error) {
	if s.groupCancelCount.Load() == 0 {
		return 0, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	// Pass a writeMu barrier so any concurrent Spill/PutDirectCold finishes
	// publishing into bufferedItems/pendingExact before we evaluate minEnqueueSeq.
	s.writeMu.Lock()
	s.writeMu.Unlock()

	segs := s.coldlog.ListSegments()
	nonEmptySegs := make([]uint64, 0, len(segs))
	for _, seg := range segs {
		if seg.RecordCount > 0 {
			nonEmptySegs = append(nonEmptySegs, seg.SegmentID)
		}
	}

	var (
		actuallyDeleted []uint64
		prevSeqs        map[uint64]uint64
		mutated         bool
	)
	if err := s.applyIndex(func(w IndexWriter) error {
		// When coldlog reports zero non-empty segments, run a single O(1) First()
		// check on FamilyExactItem under applyMu (before metaMu) to confirm Pebble
		// has no remaining 0x7B keys before pruning tombstones.
		hasExactInDB := false
		if len(nonEmptySegs) == 0 {
			low, up := familyBounds(FamilyExactItem)
			it, err := s.index.NewIter(low, up)
			if err != nil {
				return err
			}
			hasExactInDB = it.First()
			ierr := it.Error()
			cerr := it.Close()
			if ierr != nil {
				return ierr
			}
			if cerr != nil {
				return cerr
			}
		}

		s.metaMu.Lock()
		if s.closed || len(s.groupCancels) == 0 {
			s.metaMu.Unlock()
			return nil
		}

		var (
			minLiveEnq      uint64
			hasManifestData bool
			unknownMin      bool
		)

		for _, segID := range nonEmptySegs {
			m, ok := s.manifests[segID]
			if !ok || m.MinEnqueueSeq == 0 {
				unknownMin = true
				break
			}
			if minLiveEnq == 0 || m.MinEnqueueSeq < minLiveEnq {
				minLiveEnq = m.MinEnqueueSeq
			}
		}
		if !unknownMin {
			for _, m := range s.manifests {
				if m.LiveCount == 0 && m.DeadCount == 0 {
					continue
				}
				hasManifestData = true
				if m.MinEnqueueSeq == 0 {
					unknownMin = true
					break
				}
				if minLiveEnq == 0 || m.MinEnqueueSeq < minLiveEnq {
					minLiveEnq = m.MinEnqueueSeq
				}
			}
		}
		if !unknownMin {
			checkItems := func(items map[exactKey]*ColdItem) {
				for _, it := range items {
					if it.EnqueueSeq == 0 {
						unknownMin = true
						return
					}
					if minLiveEnq == 0 || it.EnqueueSeq < minLiveEnq {
						minLiveEnq = it.EnqueueSeq
					}
				}
			}
			checkItems(s.bufferedItems)
			if !unknownMin {
				checkItems(s.pendingExact)
			}
			if !unknownMin {
				checkItems(s.flushingExact)
			}
		}

		hasLiveData := len(nonEmptySegs) > 0 || hasManifestData || s.bufferedSpillCount > 0 || len(s.pendingExact) > 0 || len(s.flushingExact) > 0
		if !hasLiveData && hasExactInDB {
			s.metaMu.Unlock()
			return nil
		}
		if unknownMin || (hasLiveData && minLiveEnq == 0) {
			s.metaMu.Unlock()
			return nil
		}

		var toPrune []uint64
		for gHash, cancelSeq := range s.groupCancels {
			if !hasLiveData || cancelSeq < minLiveEnq {
				toPrune = append(toPrune, gHash)
			}
		}
		if len(toPrune) == 0 {
			s.metaMu.Unlock()
			return nil
		}
		slices.Sort(toPrune)

		prevSeqs = make(map[uint64]uint64, len(toPrune))
		actuallyDeleted = make([]uint64, 0, len(toPrune))
		for _, gHash := range toPrune {
			prevSeqs[gHash] = s.groupCancels[gHash]
			delete(s.groupCancels, gHash)
			actuallyDeleted = append(actuallyDeleted, gHash)
		}
		s.groupCancelCount.Store(int64(len(s.groupCancels)))
		s.recordDirtyApplyMetaLocked(s.storeMeta.AppliedWALSeq)
		mutated = true
		s.metaMu.Unlock()

		var kBuf [GroupCancelKeyLen]byte
		for _, gHash := range actuallyDeleted {
			if err := w.Delete(EncodeGroupCancelKey(&kBuf, gHash)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		if mutated {
			s.metaMu.Lock()
			for gHash, seq := range prevSeqs {
				if seq > s.groupCancels[gHash] {
					s.groupCancels[gHash] = seq
				}
			}
			s.groupCancelCount.Store(int64(len(s.groupCancels)))
			s.metaMu.Unlock()
		}
		return 0, err
	}
	return len(actuallyDeleted), nil
}

func (s *Store) deleteRecycledManifests(ctx context.Context, segIDs []uint64) error {
	if len(segIDs) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	curNextSegID := s.coldlog.NextSegID()

	type prevState struct {
		man     SegmentManifest
		existed bool
		dirty   bool
	}
	var (
		prevMans    map[uint64]prevState
		mutatedMeta bool
	)
	if err := s.applyIndex(func(w IndexWriter) error {
		s.metaMu.Lock()
		if s.closed {
			s.metaMu.Unlock()
			return ErrClosed
		}
		prevMans = make(map[uint64]prevState, len(segIDs))
		for _, segID := range segIDs {
			m, existed := s.manifests[segID]
			_, wasDirty := s.dirtyManifests[segID]
			prevMans[segID] = prevState{man: m, existed: existed, dirty: wasDirty}
			delete(s.manifests, segID)
			delete(s.dirtyManifests, segID)
			delete(s.sweptCancelSeq, segID)
			if s.buildActive {
				s.buildExcludedManifests[segID] = struct{}{}
			}
		}
		if curNextSegID > s.storeMeta.NextSegID {
			s.storeMeta.NextSegID = curNextSegID
		}
		metaSnap := s.storeMeta
		s.recordDirtyApplyMetaLocked(metaSnap.AppliedWALSeq)
		mutatedMeta = true
		s.metaMu.Unlock()

		var (
			mKey [SegmentManifestKeyL]byte
			smK  [StoreMetaKeyLen]byte
			smV  [StoreMetaValLen]byte
		)
		for _, segID := range segIDs {
			if err := w.Delete(EncodeSegmentManifestKey(&mKey, segID)); err != nil {
				return err
			}
		}
		return w.Set(EncodeStoreMetaKey(&smK), EncodeStoreMetaVal(&smV, metaSnap))
	}); err != nil {
		if mutatedMeta {
			s.metaMu.Lock()
			for segID, prev := range prevMans {
				if prev.existed {
					s.manifests[segID] = prev.man
					if prev.dirty {
						s.dirtyManifests[segID] = struct{}{}
					}
				}
			}
			s.metaMu.Unlock()
		}
		return err
	}
	return nil
}

// DiskStats computes current coldlog segment usage, live bytes, garbage bytes,
// and cumulative GC/relocation counters without holding metaMu across coldlog calls.
func (s *Store) DiskStats() ColdDiskStats {
	segs := s.coldlog.ListSegments()

	var (
		totalBytes uint64
		liveBytes  uint64
		activeSegs int
		sealedSegs int
	)

	s.metaMu.Lock()
	for _, seg := range segs {
		totalBytes += seg.FileSize
		if seg.Sealed {
			sealedSegs++
		} else {
			activeSegs++
		}
		if m, ok := s.manifests[seg.SegmentID]; ok {
			segLive := m.LiveBytes
			if segLive > seg.FileSize {
				segLive = seg.FileSize
			}
			liveBytes += segLive
		}
	}
	s.metaMu.Unlock()

	var garbageBytes uint64
	if totalBytes > liveBytes {
		garbageBytes = totalBytes - liveBytes
	}
	var liveRatio float64
	if totalBytes > 0 {
		liveRatio = float64(liveBytes) / float64(totalBytes)
	}

	return ColdDiskStats{
		TotalSegmentBytes: totalBytes,
		LiveBytes:         liveBytes,
		GarbageBytes:      garbageBytes,
		ActiveSegments:    activeSegs,
		SealedSegments:    sealedSegs,
		RecycledTotal:     s.statsRecycledSegments.Load(),
		RelocatedTotal:    s.statsRelocations.Load(),
		LiveRatio:         liveRatio,
	}
}
