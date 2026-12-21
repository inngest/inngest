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
	// many inserts or deletes since the last rebuild to keep false-positive rates low.
	DefaultGCBloomRebuildThreshold uint64 = 100_000
	// minPaddingWasteBytes is the minimum reclaimable sync-padding waste required
	// before compacting a sealed segment that has DeadCount == 0.
	minPaddingWasteBytes uint64 = 16 * coldlog.PageSize
)

// MaintenanceGCConfig configures one online garbage-collection and compaction tick.
type MaintenanceGCConfig struct {
	RelocateLiveRatio     float64
	RelocateIdleAge       time.Duration
	MaxRelocateSegments   int
	MaxRelocateBytes      int64
	SealIdleAge           time.Duration
	BloomRebuildThreshold uint64
	// DeferFlush skips per-partition Pebble Flush calls and defers physical
	// coldlog segment unlinks until the caller flushes the shared Pebble DB and
	// invokes FinalizeRecycledSegments (or a subsequent GC tick).
	DeferFlush bool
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
	PrunedBulkCancels  int
	BloomRebuilt       bool
	NeedsFlush         bool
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

	// Finalize any deferred segment recycles whose Pebble deletes are already
	// durable (or flush and finalize them immediately when !cfg.DeferFlush).
	finStats, err := s.finalizeDeferredRecycles(ctx, !cfg.DeferFlush)
	if err != nil {
		return stats, err
	}
	stats.RecycledSegments += finStats.RecycledSegments
	stats.FreedBytes += finStats.FreedBytes
	if finStats.NeedsFlush {
		stats.NeedsFlush = true
	}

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
	activeGroupCancels := s.collectActiveGroupCancelsMetaLocked()
	activeBulkCancels := s.collectActiveBulkCancelsMetaLocked()
	for segID, m := range s.manifests {
		if _, deferred := s.pendingDeferredRecycles[segID]; deferred {
			continue
		}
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
			if m.DeadCount > 0 && s.segmentCancelCoveredMetaLocked(segID, m, activeGroupCancels, activeBulkCancels) {
				continue
			}
			zeroLive = append(zeroLive, segID)
		}
	}
	for segID := range sealedSizes {
		if _, deferred := s.pendingDeferredRecycles[segID]; deferred {
			continue
		}
		if _, hasMan := s.manifests[segID]; hasMan {
			continue
		}
		if s.pendingSegCounts[segID] > 0 || s.flushingSegCounts[segID] > 0 || s.relocDestSegs[segID] > 0 {
			continue
		}
		zeroLive = append(zeroLive, segID)
	}
	s.metaMu.Unlock()

	var verifyApplySeq uint64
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
			vGroupCancels := s.collectActiveGroupCancelsMetaLocked()
			vBulkCancels := s.collectActiveBulkCancelsMetaLocked()
			verifiedZero = make([]uint64, 0, len(zeroLive))
			for _, segID := range zeroLive {
				if _, deferred := s.pendingDeferredRecycles[segID]; deferred {
					continue
				}
				if s.pendingSegCounts[segID] > 0 || s.flushingSegCounts[segID] > 0 || s.relocDestSegs[segID] > 0 {
					continue
				}
				m, ok := s.manifests[segID]
				if ok {
					if m.LiveCount != 0 {
						continue
					}
					if m.DeadCount > 0 && s.segmentCancelCoveredMetaLocked(segID, m, vGroupCancels, vBulkCancels) {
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
				verifyApplySeq = s.applySeq.Load()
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
		if cfg.DeferFlush {
			s.metaMu.Lock()
			if !s.closed {
				for _, segID := range zeroLive {
					if _, exists := s.pendingDeferredRecycles[segID]; !exists {
						s.pendingDeferredRecycles[segID] = deferredRecycle{
							segID:       segID,
							fileSize:    sealedSizes[segID],
							deleteMan:   true,
							minApplySeq: verifyApplySeq,
						}
					}
				}
			}
			s.metaMu.Unlock()
			stats.NeedsFlush = true
			if len(orphanManifests) > 0 {
				if err := s.deleteRecycledManifests(ctx, orphanManifests); err != nil {
					return stats, err
				}
			}
		} else {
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

	// Step 3: Relocate the sparsest partly-live sealed segments, sync-padding
	// bloated segments, and segments covered by active group/bulk cancel
	// tombstones within configured budgets.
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
	step3GroupCancels := s.collectActiveGroupCancelsMetaLocked()
	step3BulkCancels := s.collectActiveBulkCancelsMetaLocked()
	now := s.clock.MonoNow()
	var samples map[uint64]sparseSample
	for _, seg := range segs {
		if !seg.Sealed || seg.EligibleGC || seg.RelocPins > 0 || seg.FileSize == 0 {
			continue
		}
		if _, deferred := s.pendingDeferredRecycles[seg.SegmentID]; deferred {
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
		compactDataBytes := m.LiveBytes + uint64(m.LiveCount)*(coldlog.RecordHeaderSize+RecordMetaLen)
		compactFileSize := coldlog.HeaderSize + alignUpU64(compactDataBytes, coldlog.PageSize) + coldlog.FooterSize
		var paddingSavings uint64
		if seg.FileSize > compactFileSize {
			paddingSavings = seg.FileSize - compactFileSize
		}
		paddingBloated := m.DeadCount == 0 && m.LiveCount > 0 && seg.FileSize > m.LiveBytes &&
			ratio < cfg.RelocateLiveRatio && paddingSavings >= minPaddingWasteBytes
		sparse := (m.DeadCount > 0 && ratio < cfg.RelocateLiveRatio) || paddingBloated
		cancelCovered := s.segmentCancelCoveredMetaLocked(seg.SegmentID, m, step3GroupCancels, step3BulkCancels)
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
			if now-prev.since < cfg.RelocateIdleAge && now-prev.firstSeen < maxWait && (ratio >= 0.05 || paddingBloated) {
				continue
			}
			if now-prev.firstSeen >= maxWait || (ratio < 0.05 && !paddingBloated) {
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
		_, err := s.relocateSegment(ctx, cand.segID, cfg.DeferFlush)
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
		if cfg.DeferFlush {
			stats.NeedsFlush = true
		} else if _, exists := s.coldlog.SegmentInfo(cand.segID); !exists {
			stats.RecycledSegments++
			stats.FreedBytes += cand.fileSize
		}
	}

	if stats.RelocatedSegments > 0 && !cfg.DeferFlush {
		extra, err := s.coldlog.RecycleEligible()
		if err != nil {
			return stats, err
		}
		if extra > 0 {
			stats.RecycledSegments += extra
			s.statsRecycledSegments.Add(uint64(extra))
		}
	}

	// Step 4: Prune obsolete partition-wide CancelGroup and per-queue BulkCancel
	// tombstones once no physical items covered by those tombstones remain.
	prunedGroups, err := s.pruneObsoleteGroupCancels(ctx)
	if err != nil {
		return stats, err
	}
	stats.PrunedGroupCancels = prunedGroups

	prunedBulks, err := s.pruneObsoleteBulkCancels(ctx)
	if err != nil {
		return stats, err
	}
	stats.PrunedBulkCancels = prunedBulks

	// Step 5: Rebuild coldItemBloom when churn since the last rebuild crosses
	// the scaled threshold or when live items exceed 2x the filter capacity.
	s.metaMu.Lock()
	liveCount := s.estimatedLiveItemsMetaLocked()
	s.metaMu.Unlock()
	curBloom := s.bloom.Load()
	bloomChurn := s.bloomInserts.Load() + s.bloomDeletes.Load()
	bloomThreshold := max(cfg.BloomRebuildThreshold, liveCount/2)
	bloomOversized := curBloom != nil && curBloom.numBits() < MaxAutoBloomBits && liveCount > 2*curBloom.capacityItems()
	if bloomChurn >= bloomThreshold || bloomOversized {
		if err := s.RebuildBloom(ctx); err != nil {
			return stats, err
		}
		stats.BloomRebuilt = true
	}

	// Step 6: Prune relocation remap entries, ephemeral scan-head floor hints,
	// and idle SpillPool buffers so memory returns to baseline post-drain.
	s.pruneDeadRelocRemaps()
	s.pruneScanHeadFloor()
	s.writeMu.Lock()
	if s.pool.inUseBytes == 0 && s.pool.cachedBytes > 0 {
		s.pool.ShrinkIdle()
		s.statsSpillPoolCached.Store(s.pool.cachedBytes)
	}
	s.writeMu.Unlock()

	return stats, nil
}

// FinalizeRecycledSegments physically unlinks segments queued during
// RunMaintenanceGC(DeferFlush: true). If Pebble has not yet flushed through
// the required applySeq, FinalizeRecycledSegments flushes Pebble first so
// physical unlinks never race ahead of durable Pebble deletes.
func (s *Store) FinalizeRecycledSegments(ctx context.Context) (MaintenanceGCStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return MaintenanceGCStats{}, err
	}
	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return MaintenanceGCStats{}, ErrClosed
	}
	s.opWG.Add(1)
	s.metaMu.Unlock()
	defer s.opWG.Done()

	return s.finalizeDeferredRecycles(ctx, true)
}

func (s *Store) finalizeDeferredRecycles(ctx context.Context, allowFlush bool) (MaintenanceGCStats, error) {
	var stats MaintenanceGCStats

	s.metaMu.Lock()
	if len(s.pendingDeferredRecycles) == 0 {
		s.metaMu.Unlock()
		return stats, nil
	}
	var maxReqSeq uint64
	for _, dr := range s.pendingDeferredRecycles {
		if dr.minApplySeq > maxReqSeq {
			maxReqSeq = dr.minApplySeq
		}
	}
	s.metaMu.Unlock()

	if s.flushedApplySeq.Load() < maxReqSeq {
		if allowFlush {
			if err := s.FlushIndex(ctx); err != nil {
				return stats, err
			}
		}
	}

	flushedSeq := s.flushedApplySeq.Load()
	var ready []deferredRecycle
	s.metaMu.Lock()
	for segID, dr := range s.pendingDeferredRecycles {
		if dr.minApplySeq <= flushedSeq {
			ready = append(ready, dr)
			delete(s.pendingDeferredRecycles, segID)
		}
	}
	stillPending := len(s.pendingDeferredRecycles) > 0
	s.metaMu.Unlock()

	if stillPending {
		stats.NeedsFlush = true
	}
	if len(ready) == 0 {
		return stats, nil
	}

	slices.SortFunc(ready, func(a, b deferredRecycle) int {
		if a.segID < b.segID {
			return -1
		}
		if a.segID > b.segID {
			return 1
		}
		return 0
	})

	var (
		directDeletes    int
		zeroLiveToVerify []deferredRecycle
		nextIdx          int
	)
	defer func() {
		if nextIdx >= len(ready) {
			return
		}
		var abortHandles []*coldlog.RelocateHandle
		s.metaMu.Lock()
		for _, dr := range ready[nextIdx:] {
			if s.closed {
				if dr.relocHandle != nil {
					abortHandles = append(abortHandles, dr.relocHandle)
				}
				continue
			}
			if _, exists := s.pendingDeferredRecycles[dr.segID]; !exists {
				s.pendingDeferredRecycles[dr.segID] = dr
			} else if dr.relocHandle != nil {
				abortHandles = append(abortHandles, dr.relocHandle)
			}
		}
		s.metaMu.Unlock()
		for _, h := range abortHandles {
			h.Abort()
		}
	}()
	for i, dr := range ready {
		if dr.relocHandle != nil {
			nextIdx = i + 1
			if err := s.coldlog.CommitRelocate(dr.relocHandle); err != nil {
				return stats, err
			}
			if _, exists := s.coldlog.SegmentInfo(dr.segID); !exists {
				directDeletes++
				stats.FreedBytes += dr.fileSize
			}
		} else {
			deletedNow, err := s.coldlog.MarkEligibleForRecycle(dr.segID)
			if err != nil {
				if errors.Is(err, coldlog.ErrSegmentNotFound) || errors.Is(err, coldlog.ErrSegmentNotSealed) {
					nextIdx = i + 1
					continue
				}
				return stats, err
			}
			nextIdx = i + 1
			if deletedNow {
				directDeletes++
			}
			zeroLiveToVerify = append(zeroLiveToVerify, dr)
		}
	}

	extraRecycled, err := s.coldlog.RecycleEligible()
	if err != nil {
		return stats, err
	}
	totalRecycled := directDeletes + extraRecycled
	if totalRecycled > 0 {
		stats.RecycledSegments += totalRecycled
		s.statsRecycledSegments.Add(uint64(totalRecycled))
	}

	var confirmedZero []uint64
	for _, dr := range zeroLiveToVerify {
		if _, exists := s.coldlog.SegmentInfo(dr.segID); !exists {
			stats.FreedBytes += dr.fileSize
			if dr.deleteMan {
				confirmedZero = append(confirmedZero, dr.segID)
			}
		}
	}
	if len(confirmedZero) > 0 {
		if err := s.deleteRecycledManifests(ctx, confirmedZero); err != nil {
			return stats, err
		}
	}
	return stats, nil
}

type activeCancel struct {
	id        uint64
	cancelSeq uint64
}

func (s *Store) collectActiveGroupCancelsMetaLocked() []activeCancel {
	if len(s.groupCancels) == 0 || len(s.dbGroupCount) == 0 {
		return nil
	}
	var out []activeCancel
	if len(s.groupCancels) <= len(s.dbGroupCount) {
		for gHash, seq := range s.groupCancels {
			if s.dbGroupCount[gHash] > 0 {
				out = append(out, activeCancel{id: gHash, cancelSeq: seq})
			}
		}
	} else {
		for gHash, cnt := range s.dbGroupCount {
			if cnt > 0 {
				if seq, ok := s.groupCancels[gHash]; ok {
					out = append(out, activeCancel{id: gHash, cancelSeq: seq})
				}
			}
		}
	}
	return out
}

func (s *Store) collectActiveBulkCancelsMetaLocked() []activeCancel {
	if len(s.bulkCancels) == 0 || len(s.dbQueueCount) == 0 {
		return nil
	}
	var out []activeCancel
	if len(s.bulkCancels) <= len(s.dbQueueCount) {
		for qID, seq := range s.bulkCancels {
			if s.dbQueueCount[qID] > 0 {
				out = append(out, activeCancel{id: qID, cancelSeq: seq})
			}
		}
	} else {
		for qID, cnt := range s.dbQueueCount {
			if cnt > 0 {
				if seq, ok := s.bulkCancels[qID]; ok {
					out = append(out, activeCancel{id: qID, cancelSeq: seq})
				}
			}
		}
	}
	return out
}

func (s *Store) segmentCancelCoveredMetaLocked(segID uint64, m SegmentManifest, groupCancels, bulkCancels []activeCancel) bool {
	if m.MinEnqueueSeq == 0 {
		return false
	}
	swept := s.sweptCancelSeq[segID]
	if len(groupCancels) > 0 {
		gf := s.segGroupFilter[segID]
		for _, ac := range groupCancels {
			if ac.cancelSeq < m.MinEnqueueSeq || ac.cancelSeq <= swept {
				continue
			}
			if gf == nil || gf.MayContain(ac.id) {
				return true
			}
		}
	}
	if len(bulkCancels) > 0 {
		qf := s.segQueueFilter[segID]
		for _, ac := range bulkCancels {
			if ac.cancelSeq < m.MinEnqueueSeq || ac.cancelSeq <= swept {
				continue
			}
			if qf == nil || qf.MayContain(ac.id) {
				return true
			}
		}
	}
	return false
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

		var hasManifestData bool
		for _, m := range s.manifests {
			if m.LiveCount > 0 || m.DeadCount > 0 {
				hasManifestData = true
				break
			}
		}
		hasLiveData := len(nonEmptySegs) > 0 || hasManifestData || s.bufferedSpillCount > 0 || len(s.pendingExact) > 0 || len(s.flushingExact) > 0
		if !hasLiveData && hasExactInDB {
			s.metaMu.Unlock()
			return nil
		}
		if !hasLiveData && !hasExactInDB {
			// Store is completely empty in both coldlog and Pebble; clear any residual counts.
			clear(s.dbGroupCount)
			clear(s.dbQueueCount)
		}

		var toPrune []uint64
		for gHash, cancelSeq := range s.groupCancels {
			inMemCount := len(s.bufferedByGroup[gHash]) + len(s.pendingByGroup[gHash]) + len(s.flushingByGroup[gHash])
			if s.dbGroupCount[gHash] <= 0 && inMemCount == 0 {
				toPrune = append(toPrune, gHash)
				continue
			}
			// Even if gHash still has newer live items, prune once every item
			// of gHash in memory and every matching segment has MinEnqueueSeq > cancelSeq.
			if s.groupMinSeqAboveMetaLocked(gHash, cancelSeq, nonEmptySegs) {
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

func (s *Store) groupMinSeqAboveMetaLocked(gHash, cancelSeq uint64, nonEmptySegs []uint64) bool {
	checkMem := func(byGroup map[uint64]map[exactKey]struct{}, items map[exactKey]*ColdItem) bool {
		for ek := range byGroup[gHash] {
			it := items[ek]
			if it == nil || it.EnqueueSeq == 0 || it.EnqueueSeq <= cancelSeq {
				return false
			}
		}
		return true
	}
	if !checkMem(s.bufferedByGroup, s.bufferedItems) ||
		!checkMem(s.pendingByGroup, s.pendingExact) ||
		!checkMem(s.flushingByGroup, s.flushingExact) {
		return false
	}
	for _, segID := range nonEmptySegs {
		if _, deferred := s.pendingDeferredRecycles[segID]; deferred {
			continue
		}
		gf := s.segGroupFilter[segID]
		if gf != nil && !gf.MayContain(gHash) {
			continue
		}
		m, ok := s.manifests[segID]
		if !ok || m.MinEnqueueSeq == 0 || m.MinEnqueueSeq <= cancelSeq {
			return false
		}
	}
	for segID, m := range s.manifests {
		if m.LiveCount == 0 && m.DeadCount == 0 {
			continue
		}
		gf := s.segGroupFilter[segID]
		if gf != nil && !gf.MayContain(gHash) {
			continue
		}
		if m.MinEnqueueSeq == 0 || m.MinEnqueueSeq <= cancelSeq {
			return false
		}
	}
	return true
}

func (s *Store) pruneObsoleteBulkCancels(ctx context.Context) (int, error) {
	s.metaMu.Lock()
	empty := len(s.bulkCancels) == 0
	s.metaMu.Unlock()
	if empty {
		return 0, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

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
		if s.closed || len(s.bulkCancels) == 0 {
			s.metaMu.Unlock()
			return nil
		}

		var hasManifestData bool
		for _, m := range s.manifests {
			if m.LiveCount > 0 || m.DeadCount > 0 {
				hasManifestData = true
				break
			}
		}
		hasLiveData := len(nonEmptySegs) > 0 || hasManifestData || s.bufferedSpillCount > 0 || len(s.pendingExact) > 0 || len(s.flushingExact) > 0
		if !hasLiveData && hasExactInDB {
			s.metaMu.Unlock()
			return nil
		}

		var toPrune []uint64
		for qID, cancelSeq := range s.bulkCancels {
			inMemCount := s.bufferedCountByQueue[qID] + s.pendingCountByQueue[qID] + s.flushingCountByQueue[qID]
			if s.dbQueueCount[qID] <= 0 && inMemCount == 0 {
				toPrune = append(toPrune, qID)
				continue
			}
			if s.queueMinSeqAboveMetaLocked(qID, cancelSeq, nonEmptySegs) {
				toPrune = append(toPrune, qID)
			}
		}
		if len(toPrune) == 0 {
			s.metaMu.Unlock()
			return nil
		}
		slices.Sort(toPrune)

		prevSeqs = make(map[uint64]uint64, len(toPrune))
		actuallyDeleted = make([]uint64, 0, len(toPrune))
		for _, qID := range toPrune {
			prevSeqs[qID] = s.bulkCancels[qID]
			delete(s.bulkCancels, qID)
			actuallyDeleted = append(actuallyDeleted, qID)
		}
		s.recordDirtyApplyMetaLocked(s.storeMeta.AppliedWALSeq)
		mutated = true
		s.metaMu.Unlock()

		var kBuf [BulkCancelKeyLen]byte
		for _, qID := range actuallyDeleted {
			if err := w.Delete(EncodeBulkCancelKey(&kBuf, qID)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		if mutated {
			s.metaMu.Lock()
			for qID, seq := range prevSeqs {
				if seq > s.bulkCancels[qID] {
					s.bulkCancels[qID] = seq
				}
			}
			s.metaMu.Unlock()
		}
		return 0, err
	}
	return len(actuallyDeleted), nil
}

func (s *Store) queueMinSeqAboveMetaLocked(qID, cancelSeq uint64, nonEmptySegs []uint64) bool {
	checkQueue := func(byQueue map[uint64]map[orderKey]*ColdItem, exactMap map[exactKey]*ColdItem, countByQueue map[uint64]int) bool {
		qMap := byQueue[qID]
		if countByQueue[qID] > len(qMap) {
			for _, it := range exactMap {
				if it.QueueID != qID {
					continue
				}
				if it.EnqueueSeq == 0 || it.EnqueueSeq <= cancelSeq {
					return false
				}
			}
			return true
		}
		for _, it := range qMap {
			if it == nil || it.EnqueueSeq == 0 || it.EnqueueSeq <= cancelSeq {
				return false
			}
		}
		return true
	}
	if !checkQueue(s.bufferedByQueue, s.bufferedItems, s.bufferedCountByQueue) ||
		!checkQueue(s.pendingByQueue, s.pendingExact, s.pendingCountByQueue) ||
		!checkQueue(s.flushingByQueue, s.flushingExact, s.flushingCountByQueue) {
		return false
	}
	for _, segID := range nonEmptySegs {
		if _, deferred := s.pendingDeferredRecycles[segID]; deferred {
			continue
		}
		qf := s.segQueueFilter[segID]
		if qf != nil && !qf.MayContain(qID) {
			continue
		}
		m, ok := s.manifests[segID]
		if !ok || m.MinEnqueueSeq == 0 || m.MinEnqueueSeq <= cancelSeq {
			return false
		}
	}
	for segID, m := range s.manifests {
		if m.LiveCount == 0 && m.DeadCount == 0 {
			continue
		}
		qf := s.segQueueFilter[segID]
		if qf != nil && !qf.MayContain(qID) {
			continue
		}
		if m.MinEnqueueSeq == 0 || m.MinEnqueueSeq <= cancelSeq {
			return false
		}
	}
	return true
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
			delete(s.segGroupFilter, segID)
			delete(s.segQueueFilter, segID)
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
