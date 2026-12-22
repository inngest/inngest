package coldstore

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const (
	// DefaultGCRelocateLiveRatio is the live-byte ratio below which a sealed
	// segment with dead items becomes eligible for online compaction relocation.
	DefaultGCRelocateLiveRatio float64 = 0.25
	// DefaultGCMaxRelocateSegments bounds how many sealed segments are relocated per GC tick.
	DefaultGCMaxRelocateSegments int = 2
	// DefaultGCMaxRelocateBytes bounds total live bytes relocated per GC tick.
	DefaultGCMaxRelocateBytes int64 = 8 << 20
	// gcMaxVerifyBytes bounds the segment bytes that one GC tick reads to prove
	// that segments are dead. The next tick reads the remaining segments.
	gcMaxVerifyBytes uint64 = 64 << 20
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
	SealedByAge              int
	RecycledSegments         int
	RelocatedSegments        int
	DeferredRelocations      int
	RelocatedLiveBytes       uint64
	FreedBytes               uint64
	PrunedGroupCancels       int
	PrunedBulkCancels        int
	SweptWindowedBulkRows    uint64
	PendingWindowedBulkSweep bool
	BloomRebuilt             bool
	NeedsFlush               bool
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

	// Step 1b (C6): Sweep committed time-window BulkCancel rows (0x7C|0x05)
	// directly from the 0x79 index using each row's exact 16-byte GroupID ULID
	// timestamp with ZERO coldlog payload reads, freeing dead segments before
	// Step 2 zero-live recycle. Strictly budget-bounded per tick and O(1) when idle.
	sweptWin, pendingWin, err := s.sweepWindowedBulkCancels(ctx)
	if err != nil {
		return stats, err
	}
	stats.SweptWindowedBulkRows = sweptWin
	stats.PendingWindowedBulkSweep = pendingWin

	// Step 2: Recycle sealed segments with LiveCount == 0 and no pending/flushing/relocation refs,
	// and sweep any orphan manifests for segments already deleted from coldlog.
	//
	// Note (C9): Step 2/3 rely on post-commit indexedAck manifest accounting and only probe
	// LiveCount == 0 segments via proveDeadSegments; a synthetic/over-counted LiveCount > 0
	// on an actually empty segment is intentionally deferred to reopen (recoverFromIndex
	// recomputes exact manifests from 0x7B). If belt-and-suspenders online reclamation is
	// ever wanted, sample 1 oldest sealed segment per Nth idle GC tick.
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
	if s.afterGCListHook != nil {
		s.afterGCListHook()
	}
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
		if s.pendingSegCounts[segID] > 0 || s.flushingSegCounts[segID] > 0 || s.relocDestSegs[segID] > 0 || s.cutRewriteSegCountMetaLocked(segID) > 0 {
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
		if s.pendingSegCounts[segID] > 0 || s.flushingSegCounts[segID] > 0 || s.relocDestSegs[segID] > 0 || s.cutRewriteSegCountMetaLocked(segID) > 0 {
			continue
		}
		zeroLive = append(zeroLive, segID)
	}
	s.metaMu.Unlock()
	// a segment created after ListSegments has a manifest and is not in segs.
	// without this check GC deletes that manifest, and the next tick unlinks a
	// segment that still contains live jobs.
	orphanManifests = slices.DeleteFunc(orphanManifests, func(segID uint64) bool {
		_, exists := s.coldlog.SegmentInfo(segID)
		return exists
	})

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
		var lostOrphans []uint64
		var wroteMeta bool
		if err := s.applyIndex(func(w IndexWriter) error {
			wroteMeta = false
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
				if s.pendingSegCounts[segID] > 0 || s.flushingSegCounts[segID] > 0 || s.relocDestSegs[segID] > 0 || s.cutRewriteSegCountMetaLocked(segID) > 0 {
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
			lostOrphans = nil
			for _, segID := range orphanManifests {
				m, ok := s.manifests[segID]
				if !ok {
					continue
				}
				if s.pendingSegCounts[segID] > 0 || s.flushingSegCounts[segID] > 0 || s.relocDestSegs[segID] > 0 || s.cutRewriteSegCountMetaLocked(segID) > 0 {
					continue
				}
				verifiedOrphans = append(verifiedOrphans, segID)
				if m.LiveCount > 0 {
					lostOrphans = append(lostOrphans, segID)
				}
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
				wroteMeta = true
				var smK [StoreMetaKeyLen]byte
				var smV [StoreMetaValLen]byte
				return w.Set(EncodeStoreMetaKey(&smK), EncodeStoreMetaVal(&smV, metaSnap))
			}
			return nil
		}); err != nil {
			return stats, err
		}
		if wroteMeta {
			s.metaMu.Lock()
			s.legacyStoreMeta = false
			s.metaMu.Unlock()
		}
		orphanManifests = verifiedOrphans
		// The file is already gone; this report is the only signal that its
		// live items lost their payload.
		for _, segID := range lostOrphans {
			s.reportSegmentCount(segID, "the segment file is gone and its live count is not zero", nil)
		}
		// No new reference to a sealed segment can start after the two
		// barriers above, so the proof remains valid until the unlink.
		if s.beforeGCProveDeadHook != nil {
			s.beforeGCProveDeadHook()
		}
		var err error
		if zeroLive, err = s.proveDeadSegments(ctx, verifiedZero, gcMaxVerifyBytes); err != nil {
			return stats, err
		}
		// Capture applySeq AFTER proveDeadSegments so any Pebble delete that
		// landed between verifyApplySeq and proveSegmentDead's applyIndex
		// barrier is guaranteed to be flushed before finalizeDeferredRecycles
		// unlinks the physical segment file.
		if postProofApplySeq := s.applySeq.Load(); postProofApplySeq > verifyApplySeq {
			verifyApplySeq = postProofApplySeq
		}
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
		if s.relocDestSegs[seg.SegmentID] > 0 || s.cutRewriteSegCountMetaLocked(seg.SegmentID) > 0 {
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
		// wait so trickle-draining sparse segments still compact.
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
			if now-prev.since < cfg.RelocateIdleAge && now-prev.firstSeen < maxWait {
				stats.DeferredRelocations++
				continue
			}
			if now-prev.firstSeen >= maxWait {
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
		if stats.RelocatedSegments > 0 && int64(stats.RelocatedLiveBytes+cand.liveBytes) > cfg.MaxRelocateBytes {
			continue
		}

		if cand.checkDrain {
			m, ok := s.SegmentManifest(cand.segID)
			if !ok || m.LiveCount != cand.observedCount {
				if ok {
					stats.DeferredRelocations++
				}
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
	// tombstones once no physical items covered by those tombstones remain and
	// all prior Pebble deletes (0x7B sweeps) are durably flushed (flushedApplySeq
	// >= applySeq), matching QueueV2SingleCut.tla's GCPruneScopeCancel guard.
	prunedGroups, prunedBulks, cancelNeedsFlush, err := s.pruneObsoleteCancels(ctx, cfg.DeferFlush)
	if err != nil {
		return stats, err
	}
	stats.PrunedGroupCancels = prunedGroups
	stats.PrunedBulkCancels = prunedBulks
	if cancelNeedsFlush {
		stats.NeedsFlush = true
	}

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

const proveExactIterMinKeys = 8

// proveSegmentReadBytes returns the disk bytes that proveSegmentFileDead reads
// to verify a sealed segment: the page-aligned Meta Index Block on v2 segments
// (at least one page), or the full FileSize on v1 segments that fall back to
// record scanning.
func proveSegmentReadBytes(info coldlog.SegmentInfo) uint64 {
	if info.MetaIndexLen > 0 {
		n := alignUpU64(uint64(info.MetaIndexLen), coldlog.PageSize)
		if n < coldlog.PageSize {
			return coldlog.PageSize
		}
		return n
	}
	return info.FileSize
}

// proveDeadSegments returns the segments in segIDs that no live or
// recovery-needed item references. A manifest LiveCount can drift too low, and
// without this row verification GC would unlink a segment still needed by a
// live or deferred-delete pre-cut job.
const gcMaxVerifySegments = 128

func (s *Store) proveDeadSegments(ctx context.Context, segIDs []uint64, maxBytes uint64) ([]uint64, error) {
	slices.Sort(segIDs)
	dead := make([]uint64, 0, len(segIDs))
	var (
		readBytes uint64
		verified  int
	)
	for _, segID := range segIDs {
		info, ok := s.coldlog.SegmentInfo(segID)
		// An earlier tick already proved an EligibleGC segment (a read pin kept it).
		if !ok || (!info.EligibleGC && (readBytes >= maxBytes || verified >= gcMaxVerifySegments)) {
			continue
		}
		if !info.EligibleGC {
			readBytes += proveSegmentReadBytes(info)
			verified++
			if proven, err := s.proveSegmentFileDead(ctx, segID); err != nil {
				return nil, err
			} else if !proven {
				continue
			}
		}
		dead = append(dead, segID)
	}
	return dead, nil
}

// proveSegmentFileDead reads the record metadata of a sealed segment for
// proveSegmentDead. Any segment that cannot be read stays on disk.
func (s *Store) proveSegmentFileDead(ctx context.Context, segID uint64) (bool, error) {
	h, err := s.coldlog.BeginRelocate(segID)
	if errors.Is(err, coldlog.ErrSegmentNotFound) ||
		errors.Is(err, coldlog.ErrSegmentRelocating) ||
		errors.Is(err, coldlog.ErrSegmentNotSealed) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer h.Abort()
	dead, err := s.proveSegmentDead(h.Info(), func(visit func(exactKey) error) error {
		return h.ForEachRecordMeta(ctx, func(ent coldlog.RecordMetaEntry) error {
			qID, itemKey, enqSeq, err := DecodeRecordMeta(ent.Meta)
			if err != nil {
				return err
			}
			return visit(exactKey{queueID: qID, itemKey: itemKey, enqueueSeq: enqSeq})
		})
	})
	if err == nil || ctx.Err() != nil || errors.Is(err, ErrClosed) || errors.Is(err, coldlog.ErrClosed) {
		return dead, err
	}
	s.reportSegmentCount(segID, "the segment cannot be checked", err)
	// A corrupt meta index or record halts the coldlog; if the coldlog is still
	// healthy, keep this unreadable segment and allow other segments to be verified.
	return false, s.coldlog.HaltedErr()
}

// proveSegmentDead reports whether none of the items that scan visits still
// references the sealed segment (in pendingExact, flushingExact, Single-Cut
// activeCut/inFlightCut rewrites, or Pebble 0x7B — including pre-cut rows whose
// delete is still deferred in Single-Cut). If any reference remains, it repairs
// the manifest count and refuses deletion. The caller must have already passed
// a writeMu barrier after the segment was sealed.
func (s *Store) proveSegmentDead(info coldlog.SegmentInfo, scan func(visit func(exactKey) error) error) (bool, error) {
	segID := info.SegmentID
	var before SegmentManifest
	var known, busy bool
	provingMarked := false
	defer func() {
		if provingMarked {
			s.metaMu.Lock()
			delete(s.provingDeadSegs, segID)
			if cur, ok := s.manifests[segID]; ok && cur.LiveCount == 0 && cur.DeadCount == 0 {
				delete(s.manifests, segID)
			}
			s.metaMu.Unlock()
		}
	}()
	// A delete lowers the count before its row is gone, and an indexed batch
	// ACK commits its Pebble deletes before updating the in-memory manifest.
	// Serialize via applyIndex and bail out if an SST ingest or indexed ACK is
	// mid-commit so we never observe mismatched memory/Pebble state.
	if err := s.applyIndex(func(IndexWriter) error {
		s.metaMu.Lock()
		defer s.metaMu.Unlock()
		if s.closed {
			return ErrClosed
		}
		_, pendingAck := s.pendingIndexedAckDeltaMetaLocked(segID)
		// flushingExact still contains canceled copies that are not counted.
		if busy = s.ingestStartedMetaLocked() || pendingAck; busy {
			return nil
		}
		if before, known = s.manifests[segID]; !known {
			// A removal during the scan is visible only if a manifest exists.
			// Mark segID in provingDeadSegs so concurrent persistSSTMetadata or
			// deletes never write this temporary sentinel manifest back to Pebble.
			s.manifests[segID] = SegmentManifest{
				SegmentID:  segID,
				StreamKind: info.StreamKind,
			}
			s.provingDeadSegs[segID] = struct{}{}
			provingMarked = true
		}
		return nil
	}); err != nil || busy {
		return false, err
	}

	capHint := 0
	if info.RecordCount > 0 {
		if info.RecordCount > 4096 {
			capHint = 4096
		} else {
			capHint = int(info.RecordCount)
		}
	}
	seenEK := make(map[exactKey]struct{}, capHint)
	keys := make([]exactKey, 0, capHint)
	if err := scan(func(ek exactKey) error {
		if _, dup := seenEK[ek]; dup {
			return nil
		}
		seenEK[ek] = struct{}{}
		keys = append(keys, ek)
		return nil
	}); err != nil {
		return false, err
	}

	refs := make(map[coldlog.PayloadRef]ColdItem)
	if err := s.collectSegmentReferencesBatch(keys, segID, refs); err != nil {
		return false, err
	}

	s.metaMu.Lock()
	if provingMarked {
		delete(s.provingDeadSegs, segID)
		provingMarked = false
	}
	if s.closed {
		if !known {
			if cur, ok := s.manifests[segID]; ok && cur.LiveCount == 0 && cur.DeadCount == 0 {
				delete(s.manifests, segID)
			}
		}
		s.metaMu.Unlock()
		return false, ErrClosed
	}
	cur, stillExists := s.manifests[segID]
	_, pendingAck := s.pendingIndexedAckDeltaMetaLocked(segID)
	if len(refs) == 0 {
		if pendingAck {
			s.metaMu.Unlock()
			return false, nil
		}
		if !known && stillExists && cur.LiveCount == 0 {
			delete(s.manifests, segID)
		}
		s.metaMu.Unlock()
		return true, nil
	}
	// Each removal raises DeadCount (or registers an indexed ACK). Repairing
	// with stale refs could leave LiveCount too high forever, so let the next
	// tick re-verify.
	if !stillExists || cur.DeadCount != before.DeadCount || pendingAck {
		s.metaMu.Unlock()
		return false, nil
	}
	// Rebuilding the manifest clears sweptCancelSeq and segment filters so any
	// canceled rows are swept cleanly on subsequent ticks.
	delete(s.manifests, segID)
	delete(s.segGroupFilter, segID)
	delete(s.segQueueFilter, segID)
	wrong := false
	for _, it := range refs {
		s.recordManifestAddMetaLocked(info.StreamKind, it)
		ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
		wrong = wrong || !s.isInFlightDeletedMetaLocked(ek)
	}
	m := s.manifests[segID]
	if info.RecordCount >= uint64(m.LiveCount) {
		m.DeadCount = uint32(info.RecordCount - uint64(m.LiveCount))
	} else {
		m.DeadCount = 0
	}
	s.manifests[segID] = m
	s.metaMu.Unlock()
	if wrong {
		s.reportSegmentCount(segID, "the live count was too low", nil)
	}
	return false, nil
}

func (s *Store) collectInMemSegmentReferencesMetaLocked(ek exactKey, segID uint64, refs map[coldlog.PayloadRef]ColdItem) {
	if it := s.pendingExact[ek]; it != nil && it.Ref.SegmentID == segID {
		refs[it.Ref] = *it
	}
	if it := s.flushingExact[ek]; it != nil && it.Ref.SegmentID == segID {
		refs[it.Ref] = *it
	}
	if s.singleCutEnabled {
		if s.activeCut != nil {
			if it := s.activeCut.rewrites[ek]; it != nil && it.Ref.SegmentID == segID {
				refs[it.Ref] = *it
			}
		}
		if s.inFlightCut != nil {
			if it := s.inFlightCut.rewrites[ek]; it != nil && it.Ref.SegmentID == segID {
				refs[it.Ref] = *it
			}
		}
	}
}

func recordExactValSegmentRef(ek exactKey, ev ExactItemValue, segID uint64, refs map[coldlog.PayloadRef]ColdItem) {
	if ev.QueueID == ek.queueID && ev.Ref.SegmentID == segID {
		refs[ev.Ref] = ColdItem{
			QueueID:    ek.queueID,
			AtMS:       ev.AtMS,
			ItemKey:    ek.itemKey,
			EnqueueSeq: ek.enqueueSeq,
			Attempt:    ev.Attempt,
			Flags:      ev.Flags,
			EncodedLen: ev.EncodedLen,
			GroupID:    ev.GroupID,
			Ref:        ev.Ref,
		}
	}
}

// collectSegmentReferences adds every live in-memory copy (pendingExact,
// flushingExact, and Single-Cut activeCut/inFlightCut rewrites) and any Pebble
// 0x7B row of ek that references segID into refs. In-memory copies are checked
// before Pebble because SST ingest and CommitCheckpointCut remove in-memory
// copies only after their 0x7B row commits; keying by PayloadRef counts
// distinct offsets separately while deduplicating a copy transitioning into
// Pebble with the same PayloadRef.
func (s *Store) collectSegmentReferences(ek exactKey, segID uint64, refs map[coldlog.PayloadRef]ColdItem) error {
	s.metaMu.Lock()
	s.collectInMemSegmentReferencesMetaLocked(ek, segID, refs)
	s.metaMu.Unlock()

	var kBuf [ExactItemKeyLen]byte
	raw, ok, err := s.index.Get(EncodeExactItemKey(&kBuf, ek.itemKey, ek.enqueueSeq))
	if err != nil || !ok {
		return err
	}
	ev, err := DecodeExactItemVal(raw)
	if err != nil {
		return err
	}
	recordExactValSegmentRef(ek, ev, segID, refs)
	return nil
}

// collectSegmentReferencesBatch checks all keys in one metaMu pass for live
// in-memory copies, then checks Pebble 0x7B for all keys (using a single
// bounded forward IndexIter over sorted keys when len(keys) >= 8). Checking
// every key in Pebble even when found in memory preserves multi-copy manifest
// repair when a segment holds both a pre-cut 0x7B copy and an uncommitted
// overlay copy at distinct offsets.
func (s *Store) collectSegmentReferencesBatch(keys []exactKey, segID uint64, refs map[coldlog.PayloadRef]ColdItem) error {
	if len(keys) == 0 {
		return nil
	}

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return ErrClosed
	}
	hasInMem := len(s.pendingExact) > 0 || len(s.flushingExact) > 0
	if !hasInMem && s.singleCutEnabled {
		hasInMem = (s.activeCut != nil && len(s.activeCut.rewrites) > 0) ||
			(s.inFlightCut != nil && len(s.inFlightCut.rewrites) > 0)
	}
	if hasInMem {
		for _, ek := range keys {
			s.collectInMemSegmentReferencesMetaLocked(ek, segID, refs)
		}
	}
	s.metaMu.Unlock()

	if len(keys) < proveExactIterMinKeys {
		var kBuf [ExactItemKeyLen]byte
		for _, ek := range keys {
			raw, ok, err := s.index.Get(EncodeExactItemKey(&kBuf, ek.itemKey, ek.enqueueSeq))
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			ev, err := DecodeExactItemVal(raw)
			if err != nil {
				return err
			}
			recordExactValSegmentRef(ek, ev, segID, refs)
		}
		return nil
	}

	slices.SortFunc(keys, func(a, b exactKey) int {
		if c := bytes.Compare(a.itemKey[:], b.itemKey[:]); c != 0 {
			return c
		}
		if c := cmp.Compare(a.enqueueSeq, b.enqueueSeq); c != 0 {
			return c
		}
		return cmp.Compare(a.queueID, b.queueID)
	})

	var (
		firstBuf [ExactItemKeyLen]byte
		lastBuf  [ExactItemKeyLen]byte
		xKeyBuf  [ExactItemKeyLen]byte
	)
	firstKey := EncodeExactItemKey(&firstBuf, keys[0].itemKey, keys[0].enqueueSeq)
	last := keys[len(keys)-1]
	lastKey := EncodeExactItemKey(&lastBuf, last.itemKey, last.enqueueSeq)

	iter, err := s.index.NewIter(firstKey, nextKeyBytes(lastKey))
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = iter.Close()
		}
	}()

	var (
		valid     bool
		curKey    []byte
		hasCurVal bool
		curEV     ExactItemValue
	)
	for _, ek := range keys {
		target := EncodeExactItemKey(&xKeyBuf, ek.itemKey, ek.enqueueSeq)
		if valid {
			c := bytes.Compare(curKey, target)
			if c > 0 {
				continue
			}
			if c < 0 {
				valid = iter.SeekGE(target)
				if !valid {
					break
				}
				curKey = iter.LogicalKey()
				hasCurVal = false
			}
		} else {
			valid = iter.SeekGE(target)
			if !valid {
				break
			}
			curKey = iter.LogicalKey()
			hasCurVal = false
		}
		if !bytes.Equal(curKey, target) {
			continue
		}
		if !hasCurVal {
			ev, derr := DecodeExactItemVal(iter.Value())
			if derr != nil {
				return derr
			}
			curEV = ev
			hasCurVal = true
		}
		recordExactValSegmentRef(ek, curEV, segID, refs)
	}

	ierr := iter.Error()
	closed = true
	cerr := iter.Close()
	if ierr != nil {
		return ierr
	}
	return cerr
}

const (
	maxWindowedBulkSweepPerTick = 4096
	maxWindowedBulkScanPerTick  = 32768
)

// HasUnsweptWindowedBulkCancels reports whether any committed 0x7C|0x05
// time-window BulkCancel rule still has unswept 0x79 rows or a pending resume
// cursor awaiting sweepWindowedBulkCancels. O(1) when idle.
func (s *Store) HasUnsweptWindowedBulkCancels() bool {
	if s == nil || s.windowedBulkCancelCount.Load() == 0 {
		return false
	}
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if s.closed {
		return false
	}
	for qID, rules := range s.windowedBulkCancels {
		if len(rules) == 0 {
			continue
		}
		if _, hasCur := s.windowedBulkCursor[qID]; hasCur {
			return true
		}
		var maxSeq uint64
		for _, r := range rules {
			if r.CancelSeq > maxSeq {
				maxSeq = r.CancelSeq
			}
		}
		if s.sweptWindowedBulkSeq[qID] < maxSeq {
			return true
		}
	}
	return false
}

// sweepWindowedBulkCancels sweeps Pebble rows covered by committed 0x7C|0x05
// time-window BulkCancel rules using only the 0x79 OrderValue's 16-byte GroupID
// (48-bit ULID timestamp) with ZERO coldlog payload reads (C6).
// Each GC tick is bounded by both swept rows (maxWindowedBulkSweepPerTick) and
// scanned rows (maxWindowedBulkScanPerTick) using a per-queue resume cursor
// invalidated by windowedBulkGen. Idle ticks do O(1) work.
func (s *Store) sweepWindowedBulkCancels(ctx context.Context) (uint64, bool, error) {
	if s.windowedBulkCancelCount.Load() == 0 {
		return 0, false, nil
	}
	type sweepPlan struct {
		queueID   uint64
		maxSeq    uint64
		gen       uint64
		rules     []WindowedBulkCancel
		cutLimit  uint64
		singleCut bool
		cursor    scanOrderFloor
		hasCursor bool
	}
	var (
		plans         []sweepPlan
		scanBudget    int
		afterPlanHook func()
	)
	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return 0, false, ErrClosed
	}
	gen := s.windowedBulkGen
	scanBudget = s.testWindowedBulkScanBudget
	afterPlanHook = s.afterWinBulkPlanHook
	for qID, rules := range s.windowedBulkCancels {
		if len(rules) == 0 {
			continue
		}
		var maxSeq uint64
		for _, r := range rules {
			if r.CancelSeq > maxSeq {
				maxSeq = r.CancelSeq
			}
		}
		if s.sweptWindowedBulkSeq[qID] >= maxSeq {
			continue
		}
		cur, hasCur := s.windowedBulkCursor[qID]
		plans = append(plans, sweepPlan{
			queueID:   qID,
			maxSeq:    maxSeq,
			gen:       gen,
			rules:     slices.Clone(rules),
			cutLimit:  s.appliedCutSeq,
			singleCut: s.singleCutEnabled,
			cursor:    cur,
			hasCursor: hasCur,
		})
	}
	s.metaMu.Unlock()
	if len(plans) == 0 {
		return 0, false, nil
	}
	if afterPlanHook != nil {
		afterPlanHook()
	}
	if scanBudget <= 0 {
		scanBudget = maxWindowedBulkScanPerTick
	}
	slices.SortFunc(plans, func(a, b sweepPlan) int {
		if a.queueID < b.queueID {
			return -1
		}
		if a.queueID > b.queueID {
			return 1
		}
		return 0
	})

	type delTarget struct {
		queueID    uint64
		atMS       int64
		itemKey    queue.ItemKey
		enqueueSeq uint64
	}
	var (
		sweptRows uint64
		pending   bool
	)
	remainingSweepBudget := maxWindowedBulkSweepPerTick
	remainingScanBudget := scanBudget
	for _, pl := range plans {
		if remainingSweepBudget <= 0 || remainingScanBudget <= 0 {
			pending = true
			break
		}
		if err := ctx.Err(); err != nil {
			return sweptRows, pending, err
		}
		var (
			lowBuf   [OrderKeyLen]byte
			upBuf    [17]byte
			floorPtr *scanOrderFloor
		)
		if pl.hasCursor {
			c := pl.cursor
			floorPtr = &c
		}
		low, up := orderQueueBoundsInto(&lowBuf, &upBuf, pl.queueID, math.MaxInt64, floorPtr)
		it, err := s.index.NewIter(low, up)
		if err != nil {
			return sweptRows, pending, err
		}
		var (
			targets    []delTarget
			scanned    int
			hitBudget  bool
			lastAtMS   int64
			lastIK     queue.ItemKey
			hasLastKey bool
		)
		for ok := it.First(); ok; ok = it.Next() {
			if err := ctx.Err(); err != nil {
				_ = it.Close()
				return sweptRows, pending, err
			}
			qID, atMS, ik, derr := DecodeOrderKey(it.LogicalKey())
			if derr != nil {
				_ = it.Close()
				return sweptRows, pending, derr
			}
			ov, verr := DecodeOrderVal(it.Value())
			if verr != nil {
				_ = it.Close()
				return sweptRows, pending, verr
			}
			scanned++
			lastAtMS = atMS
			lastIK = ik
			hasLastKey = true

			if !(pl.singleCut && ov.EnqueueSeq > pl.cutLimit) {
				matched := false
				for _, r := range pl.rules {
					if r.Matches(ov.GroupID, ov.EnqueueSeq, ov.Flags) {
						matched = true
						break
					}
				}
				if matched {
					targets = append(targets, delTarget{
						queueID:    qID,
						atMS:       atMS,
						itemKey:    ik,
						enqueueSeq: ov.EnqueueSeq,
					})
				}
			}
			if len(targets) >= remainingSweepBudget || scanned >= remainingScanBudget {
				hitBudget = true
				break
			}
		}
		ierr := it.Error()
		cerr := it.Close()
		if ierr != nil {
			return sweptRows, pending, ierr
		}
		if cerr != nil {
			return sweptRows, pending, cerr
		}

		for _, t := range targets {
			if err := s.deleteItemDirectWithWALSeq(ctx, t.queueID, t.atMS, t.itemKey, t.enqueueSeq, 0); err != nil {
				return sweptRows, pending, err
			}
		}
		sweptRows += uint64(len(targets))
		remainingSweepBudget -= len(targets)
		remainingScanBudget -= scanned

		s.metaMu.Lock()
		if !s.closed && len(s.windowedBulkCancels[pl.queueID]) > 0 {
			if s.windowedBulkGen == pl.gen {
				if hitBudget && hasLastKey {
					if nextCursor, ok := nextOrderFloor(lastAtMS, lastIK); ok {
						s.windowedBulkCursor[pl.queueID] = nextCursor
						pending = true
					} else {
						delete(s.windowedBulkCursor, pl.queueID)
						if pl.maxSeq > s.sweptWindowedBulkSeq[pl.queueID] {
							s.sweptWindowedBulkSeq[pl.queueID] = pl.maxSeq
						}
					}
				} else {
					delete(s.windowedBulkCursor, pl.queueID)
					if pl.maxSeq > s.sweptWindowedBulkSeq[pl.queueID] {
						s.sweptWindowedBulkSeq[pl.queueID] = pl.maxSeq
					}
				}
			} else {
				pending = true
			}
		}
		s.metaMu.Unlock()
	}
	return sweptRows, pending, nil
}

func (s *Store) reportSegmentCount(segID uint64, reason string, err error) {
	s.statsGCCountMismatches.Add(1)
	slog.Error("coldstore: gc found a wrong segment", "segment_id", segID, "reason", reason, "err", err)
}

type activeCancel struct {
	id        uint64
	cancelSeq uint64
}

func (s *Store) collectActiveGroupCancelsMetaLocked() []activeCancel {
	if len(s.groupCancels) == 0 {
		return nil
	}
	out := make([]activeCancel, 0, len(s.groupCancels))
	for gHash, seq := range s.groupCancels {
		out = append(out, activeCancel{id: gHash, cancelSeq: seq})
	}
	return out
}

func (s *Store) collectActiveBulkCancelsMetaLocked() []activeCancel {
	if (len(s.bulkCancels) == 0 && len(s.windowedBulkCancels) == 0) || len(s.dbQueueCount) == 0 {
		return nil
	}
	var maxByQ map[uint64]uint64
	if len(s.windowedBulkCancels) > 0 {
		maxByQ = make(map[uint64]uint64, len(s.bulkCancels)+len(s.windowedBulkCancels))
		for qID, seq := range s.bulkCancels {
			if s.dbQueueCount[qID] > 0 {
				maxByQ[qID] = seq
			}
		}
		for qID, rules := range s.windowedBulkCancels {
			if s.dbQueueCount[qID] <= 0 {
				continue
			}
			for _, r := range rules {
				if r.CancelSeq > maxByQ[qID] {
					maxByQ[qID] = r.CancelSeq
				}
			}
		}
		if len(maxByQ) == 0 {
			return nil
		}
		out := make([]activeCancel, 0, len(maxByQ))
		for qID, seq := range maxByQ {
			out = append(out, activeCancel{id: qID, cancelSeq: seq})
		}
		return out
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

func (s *Store) pruneObsoleteCancels(ctx context.Context, deferFlush bool) (prunedGroups int, prunedBulks int, needsFlush bool, err error) {
	s.metaMu.Lock()
	hasGroups := len(s.groupCancels) > 0
	hasBulks := len(s.bulkCancels) > 0 || len(s.windowedBulkCancels) > 0
	s.metaMu.Unlock()
	if !hasGroups && !hasBulks {
		return 0, 0, false, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, false, err
	}

	// Never delete a 0x7C group/bulk cancel marker while any prior 0x7B delete
	// (from DeleteItemWithWALSeq, TryDeleteIndexedBatch, CommitCheckpointCut,
	// or relocateSegment) is still unflushed in Pebble memtable. Under
	// DeferFlush, defer pruning until the caller flushes Pebble; otherwise
	// flush Pebble once before pruning.
	if s.flushedApplySeq.Load() < s.lastExactDeleteApplySeq.Load() {
		if deferFlush {
			return 0, 0, true, nil
		}
		if err := s.FlushIndex(ctx); err != nil {
			return 0, 0, false, err
		}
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

	type cancelCand struct {
		id   uint64
		seq  uint64
		inDB bool
	}
	var (
		verifiedGroups   []cancelCand
		verifiedBulks    []cancelCand
		verifiedWinBulks []cancelCand
	)
	if err := s.applyIndex(func(w IndexWriter) error {
		verifiedGroups = nil
		verifiedBulks = nil
		verifiedWinBulks = nil
		// Re-check under applyMu that no concurrent 0x7B Pebble delete raced
		// ahead of flushedApplySeq since the pre-check/flush above.
		if s.flushedApplySeq.Load() < s.lastExactDeleteApplySeq.Load() {
			needsFlush = true
			return nil
		}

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
		if s.closed || s.cutCommitActive || (len(s.groupCancels) == 0 && len(s.bulkCancels) == 0 && len(s.windowedBulkCancels) == 0) {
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
		hasOverlayRewrites := s.singleCutEnabled && ((s.activeCut != nil && len(s.activeCut.rewrites) > 0) || (s.inFlightCut != nil && len(s.inFlightCut.rewrites) > 0))
		hasLiveData := len(nonEmptySegs) > 0 || hasManifestData || s.bufferedSpillCount > 0 || len(s.pendingExact) > 0 || len(s.flushingExact) > 0 || hasOverlayRewrites
		if !hasLiveData && hasExactInDB {
			s.metaMu.Unlock()
			return nil
		}
		if !hasLiveData && !hasExactInDB && len(s.indexedAcks) == 0 {
			// Store is completely empty in both coldlog and Pebble; clear any residual counts.
			clear(s.dbQueueCount)
		}

		enforceCutoff := s.cancelPruneCutoffEnabled.Load()
		cutoffSeq := s.cancelPruneCutoffSeq.Load()

		var candGroups []cancelCand
		for gHash, cancelSeq := range s.groupCancels {
			if enforceCutoff && cancelSeq > cutoffSeq {
				continue
			}
			if !hasLiveData && !hasExactInDB {
				candGroups = append(candGroups, cancelCand{id: gHash, seq: cancelSeq})
				continue
			}
			if s.legacyGroupMinSeqAboveMetaLocked(gHash, cancelSeq, nonEmptySegs) {
				candGroups = append(candGroups, cancelCand{id: gHash, seq: cancelSeq})
			}
		}

		queueInMemCount := func(qID uint64) int {
			n := s.bufferedCountByQueue[qID] + s.pendingCountByQueue[qID] + s.flushingCountByQueue[qID]
			if s.singleCutEnabled {
				if s.activeCut != nil {
					n += s.activeCut.rewriteCountByQ[qID]
				}
				if s.inFlightCut != nil {
					n += s.inFlightCut.rewriteCountByQ[qID]
				}
			}
			return n
		}

		var candBulks []cancelCand
		for qID, cancelSeq := range s.bulkCancels {
			if enforceCutoff && cancelSeq > cutoffSeq {
				continue
			}
			if s.dbQueueCount[qID] <= 0 && queueInMemCount(qID) == 0 {
				candBulks = append(candBulks, cancelCand{id: qID, seq: cancelSeq})
				continue
			}
			if s.queueMinSeqAboveMetaLocked(qID, cancelSeq, nonEmptySegs) {
				candBulks = append(candBulks, cancelCand{id: qID, seq: cancelSeq})
			}
		}

		var candWinBulks []cancelCand
		for qID, rules := range s.windowedBulkCancels {
			inMem := queueInMemCount(qID)
			dbCnt := s.dbQueueCount[qID]
			for _, r := range rules {
				if enforceCutoff && r.CancelSeq > cutoffSeq {
					continue
				}
				if (dbCnt <= 0 && inMem == 0) || s.queueMinSeqAboveMetaLocked(qID, r.CancelSeq, nonEmptySegs) {
					candWinBulks = append(candWinBulks, cancelCand{id: qID, seq: r.CancelSeq})
				}
			}
		}
		s.metaMu.Unlock()

		if len(candGroups) == 0 && len(candBulks) == 0 && len(candWinBulks) == 0 {
			return nil
		}
		slices.SortFunc(candGroups, func(a, b cancelCand) int {
			if a.id < b.id {
				return -1
			}
			if a.id > b.id {
				return 1
			}
			return 0
		})
		slices.SortFunc(candBulks, func(a, b cancelCand) int {
			if a.id < b.id {
				return -1
			}
			if a.id > b.id {
				return 1
			}
			return 0
		})
		slices.SortFunc(candWinBulks, func(a, b cancelCand) int {
			if a.id != b.id {
				if a.id < b.id {
					return -1
				}
				return 1
			}
			if a.seq < b.seq {
				return -1
			}
			if a.seq > b.seq {
				return 1
			}
			return 0
		})

		// Verify live Pebble cancelSeq values under applyMu (no metaMu held) so we
		// never delete a newer cancel marker whose post-commit metaMu update from
		// BulkCancel/BulkCancelWindow/CommitCheckpointCut has not yet landed.
		var gBuf [GroupCancelKeyLen]byte
		var anyDBDelete bool
		for _, cg := range candGroups {
			raw, ok, gerr := s.index.Get(EncodeGroupCancelKey(&gBuf, cg.id))
			if gerr != nil {
				return gerr
			}
			if ok {
				dbSeq, derr := DecodeCancelVal(raw)
				if derr != nil || dbSeq != cg.seq {
					continue
				}
				cg.inDB = true
				anyDBDelete = true
			}
			verifiedGroups = append(verifiedGroups, cg)
		}
		var bBuf [BulkCancelKeyLen]byte
		for _, cb := range candBulks {
			raw, ok, gerr := s.index.Get(EncodeBulkCancelKey(&bBuf, cb.id))
			if gerr != nil {
				return gerr
			}
			if ok {
				dbSeq, derr := DecodeCancelVal(raw)
				if derr != nil || dbSeq != cb.seq {
					continue
				}
				cb.inDB = true
				anyDBDelete = true
			}
			verifiedBulks = append(verifiedBulks, cb)
		}
		var wbBuf [WindowedBulkCancelKeyLen]byte
		for _, cw := range candWinBulks {
			_, ok, gerr := s.index.Get(EncodeWindowedBulkCancelKey(&wbBuf, cw.id, cw.seq))
			if gerr != nil {
				return gerr
			}
			if ok {
				cw.inDB = true
				anyDBDelete = true
			}
			verifiedWinBulks = append(verifiedWinBulks, cw)
		}
		if !anyDBDelete {
			return nil
		}

		s.metaMu.Lock()
		if s.closed || s.cutCommitActive {
			s.metaMu.Unlock()
			verifiedGroups = nil
			verifiedBulks = nil
			verifiedWinBulks = nil
			return nil
		}
		s.recordDirtyApplyMetaLocked(s.storeMeta.AppliedWALSeq)
		s.metaMu.Unlock()

		for _, cg := range verifiedGroups {
			if !cg.inDB {
				continue
			}
			if err := w.Delete(EncodeGroupCancelKey(&gBuf, cg.id)); err != nil {
				return err
			}
		}
		for _, cb := range verifiedBulks {
			if !cb.inDB {
				continue
			}
			if err := w.Delete(EncodeBulkCancelKey(&bBuf, cb.id)); err != nil {
				return err
			}
		}
		for _, cw := range verifiedWinBulks {
			if !cw.inDB {
				continue
			}
			if err := w.Delete(EncodeWindowedBulkCancelKey(&wbBuf, cw.id, cw.seq)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return 0, 0, false, err
	}

	if len(verifiedGroups) > 0 || len(verifiedBulks) > 0 || len(verifiedWinBulks) > 0 {
		s.metaMu.Lock()
		for _, cg := range verifiedGroups {
			if cur, ok := s.groupCancels[cg.id]; ok && cur == cg.seq {
				delete(s.groupCancels, cg.id)
				prunedGroups++
			}
		}
		if prunedGroups > 0 {
			s.groupCancelCount.Store(int64(len(s.groupCancels)))
		}
		for _, cb := range verifiedBulks {
			if cur, ok := s.bulkCancels[cb.id]; ok && cur == cb.seq {
				delete(s.bulkCancels, cb.id)
				prunedBulks++
			}
		}
		for _, cw := range verifiedWinBulks {
			before := len(s.windowedBulkCancels[cw.id])
			s.removeWindowedBulkCancelBySeqMetaLocked(cw.id, cw.seq)
			if len(s.windowedBulkCancels[cw.id]) < before {
				prunedBulks++
			}
		}
		s.metaMu.Unlock()
	}
	return prunedGroups, prunedBulks, needsFlush, nil
}

func (s *Store) legacyGroupMinSeqAboveMetaLocked(gHash, cancelSeq uint64, nonEmptySegs []uint64) bool {
	checkMem := func(items map[exactKey]*ColdItem) bool {
		for _, it := range items {
			if it != nil && it.GroupID != ([16]byte{}) && it.Flags&queue.ItemFlagFinalize == 0 &&
				GroupIDHash64(it.GroupID) == gHash && (it.EnqueueSeq == 0 || it.EnqueueSeq <= cancelSeq) {
				return false
			}
		}
		return true
	}
	if !checkMem(s.bufferedItems) || !checkMem(s.pendingExact) || !checkMem(s.flushingExact) {
		return false
	}
	if s.singleCutEnabled {
		if s.activeCut != nil && !checkMem(s.activeCut.rewrites) {
			return false
		}
		if s.inFlightCut != nil && !checkMem(s.inFlightCut.rewrites) {
			return false
		}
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
	if s.singleCutEnabled {
		if s.activeCut != nil && !checkQueue(s.activeCut.rewriteByQueue, s.activeCut.rewrites, s.activeCut.rewriteCountByQ) {
			return false
		}
		if s.inFlightCut != nil && !checkQueue(s.inFlightCut.rewriteByQueue, s.inFlightCut.rewrites, s.inFlightCut.rewriteCountByQ) {
			return false
		}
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
	s.metaMu.Lock()
	s.legacyStoreMeta = false
	s.metaMu.Unlock()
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
