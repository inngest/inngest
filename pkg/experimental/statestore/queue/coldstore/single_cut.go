package coldstore

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

var (
	// ErrCheckpointCutInFlight is returned by BeginCheckpointCut when a prior
	// uncommitted inFlightCut is still pinned and must be committed or aborted
	// before starting a new checkpoint cut.
	ErrCheckpointCutInFlight = errors.New("coldstore: checkpoint cut already in flight")

	// ErrCutAppliedFlushFailed is wrapped around the trailing FlushIndex error
	// returned by CommitCheckpointCut when the cut batch has already committed
	// to Pebble's memtable (advancing AppliedCutSeq and clearing inFlightCut)
	// and only the trailing memtable flush failed.
	ErrCutAppliedFlushFailed = errors.New("coldstore: checkpoint cut applied but trailing index flush failed")
)

// DeferredDelete identifies a pre-checkpoint cold row logically deleted since
// the last committed checkpoint cut.
type DeferredDelete struct {
	QueueID    uint64
	AtMS       int64
	ItemKey    queue.ItemKey
	EnqueueSeq uint64
}

// DeferredCancelEntry records an uncheckpointed GroupCancel (ID=GroupIDHash)
// or BulkCancel (ID=QueueID) watermark waiting for the next checkpoint cut.
type DeferredCancelEntry struct {
	ID        uint64
	CancelSeq uint64
}

// CheckpointCut is the serializable cold-index delta captured at Phase 1 of
// Partition.Checkpoint, embedded into checkpoint.bin (Phase 2b), and committed
// atomically to Pebble together with 0x7C|0x08 (AppliedCutSeq, AppliedCutGen) (Phase 2c).
type CheckpointCut struct {
	CutSeq       uint64
	CutGen       uint64
	Deletes      []DeferredDelete
	Rewrites     []ColdItem
	GroupCancels []DeferredCancelEntry
	BulkCancels  []DeferredCancelEntry
}

// singleCutLayer holds one generation of volatile Single-Cut overlay mutations
// (either activeCut for post-capture mutations or inFlightCut frozen at Phase 1).
// All fields are guarded by Store.metaMu.
type singleCutLayer struct {
	deletes         map[exactKey]DeferredDelete
	deletesByQueue  map[uint64]map[exactKey]struct{}
	deletesByElig   map[eligKey]map[exactKey]DeferredDelete
	deleteOrderKeys map[orderKey]int
	rewrites        map[exactKey]*ColdItem
	rewriteByQueue  map[uint64]map[orderKey]*ColdItem
	rewriteByGroup  map[uint64]map[exactKey]struct{}
	rewriteCountByQ map[uint64]int
	groupCancels    map[uint64]uint64
	bulkCancels     map[uint64]uint64
	segRefs         map[uint64]int
	minWALSeq       uint64
}

func newSingleCutLayer() *singleCutLayer {
	return &singleCutLayer{}
}

func (l *singleCutLayer) size() int {
	if l == nil {
		return 0
	}
	return len(l.deletes) + len(l.rewrites) + len(l.groupCancels) + len(l.bulkCancels)
}

func (l *singleCutLayer) recordWALPin(walSeq uint64) {
	if walSeq > 0 && (l.minWALSeq == 0 || walSeq < l.minWALSeq) {
		l.minWALSeq = walSeq
	}
}

// addDelete records a deferred delete for ek, preserving the original pre-cut
// AtMS if ek was already recorded (for example by an earlier rewrite).
func (l *singleCutLayer) addDelete(d DeferredDelete) bool {
	ek := exactKey{queueID: d.QueueID, itemKey: d.ItemKey, enqueueSeq: d.EnqueueSeq}
	if _, exists := l.deletes[ek]; exists {
		return false
	}
	if l.deletes == nil {
		l.deletes = make(map[exactKey]DeferredDelete)
	}
	if l.deletesByQueue == nil {
		l.deletesByQueue = make(map[uint64]map[exactKey]struct{})
	}
	if l.deletesByElig == nil {
		l.deletesByElig = make(map[eligKey]map[exactKey]DeferredDelete)
	}
	if l.deleteOrderKeys == nil {
		l.deleteOrderKeys = make(map[orderKey]int)
	}
	l.deletes[ek] = d
	qSet := l.deletesByQueue[d.QueueID]
	if qSet == nil {
		qSet = make(map[exactKey]struct{}, 1)
		l.deletesByQueue[d.QueueID] = qSet
	}
	qSet[ek] = struct{}{}
	el := eligKey{atMS: d.AtMS, queueID: d.QueueID}
	eMap := l.deletesByElig[el]
	if eMap == nil {
		eMap = make(map[exactKey]DeferredDelete, 1)
		l.deletesByElig[el] = eMap
	}
	eMap[ek] = d
	okKey := orderKey{queueID: d.QueueID, atMS: d.AtMS, itemKey: d.ItemKey}
	l.deleteOrderKeys[okKey]++
	return true
}

func (l *singleCutLayer) removeDelete(ek exactKey) bool {
	if l == nil || len(l.deletes) == 0 {
		return false
	}
	d, ok := l.deletes[ek]
	if !ok {
		return false
	}
	delete(l.deletes, ek)
	if qSet := l.deletesByQueue[d.QueueID]; qSet != nil {
		delete(qSet, ek)
		if len(qSet) == 0 {
			delete(l.deletesByQueue, d.QueueID)
		}
	}
	el := eligKey{atMS: d.AtMS, queueID: d.QueueID}
	if eMap := l.deletesByElig[el]; eMap != nil {
		delete(eMap, ek)
		if len(eMap) == 0 {
			delete(l.deletesByElig, el)
		}
	}
	okKey := orderKey{queueID: d.QueueID, atMS: d.AtMS, itemKey: d.ItemKey}
	if n := l.deleteOrderKeys[okKey] - 1; n <= 0 {
		delete(l.deleteOrderKeys, okKey)
	} else {
		l.deleteOrderKeys[okKey] = n
	}
	if l.size() == 0 {
		l.minWALSeq = 0
	}
	return true
}

func (l *singleCutLayer) addRewrite(it ColdItem) (prev *ColdItem, hadPrev bool) {
	ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
	prev, hadPrev = l.removeRewrite(ek)
	if l.rewrites == nil {
		l.rewrites = make(map[exactKey]*ColdItem)
	}
	if l.rewriteByQueue == nil {
		l.rewriteByQueue = make(map[uint64]map[orderKey]*ColdItem)
	}
	if l.rewriteByGroup == nil {
		l.rewriteByGroup = make(map[uint64]map[exactKey]struct{})
	}
	if l.rewriteCountByQ == nil {
		l.rewriteCountByQ = make(map[uint64]int)
	}
	if l.segRefs == nil {
		l.segRefs = make(map[uint64]int)
	}
	cp := it
	l.rewrites[ek] = &cp
	qMap := l.rewriteByQueue[it.QueueID]
	if qMap == nil {
		qMap = make(map[orderKey]*ColdItem, 1)
		l.rewriteByQueue[it.QueueID] = qMap
	}
	okKey := orderKey{queueID: it.QueueID, atMS: it.AtMS, itemKey: it.ItemKey}
	if cur, exists := qMap[okKey]; !exists || cp.EnqueueSeq >= cur.EnqueueSeq {
		qMap[okKey] = &cp
	}
	addByGroup(l.rewriteByGroup, cp.GroupIDHash, cp.Flags, ek)
	l.rewriteCountByQ[it.QueueID]++
	if cp.Ref.SegmentID != 0 {
		l.segRefs[cp.Ref.SegmentID]++
	}
	l.recordWALPin(cp.WALSeq)
	return prev, hadPrev
}

func (l *singleCutLayer) removeRewrite(ek exactKey) (*ColdItem, bool) {
	if l == nil || len(l.rewrites) == 0 {
		return nil, false
	}
	prev, ok := l.rewrites[ek]
	if !ok {
		return nil, false
	}
	delete(l.rewrites, ek)
	delByGroup(l.rewriteByGroup, prev.GroupIDHash, prev.Flags, ek)
	if n := l.rewriteCountByQ[ek.queueID] - 1; n <= 0 {
		delete(l.rewriteCountByQ, ek.queueID)
	} else {
		l.rewriteCountByQ[ek.queueID] = n
	}
	if prev.Ref.SegmentID != 0 {
		if n := l.segRefs[prev.Ref.SegmentID] - 1; n <= 0 {
			delete(l.segRefs, prev.Ref.SegmentID)
		} else {
			l.segRefs[prev.Ref.SegmentID] = n
		}
	}
	if qMap := l.rewriteByQueue[ek.queueID]; qMap != nil {
		okKey := orderKey{queueID: prev.QueueID, atMS: prev.AtMS, itemKey: prev.ItemKey}
		if cur, found := qMap[okKey]; found && cur.EnqueueSeq == prev.EnqueueSeq {
			if l.rewriteCountByQ[ek.queueID] > len(qMap)-1 {
				var best *ColdItem
				for otherEK, otherIt := range l.rewrites {
					if otherEK.queueID == ek.queueID && otherIt.AtMS == prev.AtMS && otherEK.itemKey == prev.ItemKey {
						if best == nil || otherIt.EnqueueSeq > best.EnqueueSeq {
							best = otherIt
						}
					}
				}
				if best != nil {
					qMap[okKey] = best
				} else {
					delete(qMap, okKey)
				}
			} else {
				delete(qMap, okKey)
			}
			if len(qMap) == 0 {
				delete(l.rewriteByQueue, ek.queueID)
			}
		}
	}
	if l.size() == 0 {
		l.minWALSeq = 0
	}
	return prev, true
}

func (l *singleCutLayer) addGroupCancel(groupIDHash, maxCancelSeq uint64) bool {
	if maxCancelSeq <= l.groupCancels[groupIDHash] {
		return false
	}
	if l.groupCancels == nil {
		l.groupCancels = make(map[uint64]uint64)
	}
	l.groupCancels[groupIDHash] = maxCancelSeq
	return true
}

func (l *singleCutLayer) addBulkCancel(queueID, maxCancelSeq uint64) bool {
	if maxCancelSeq <= l.bulkCancels[queueID] {
		return false
	}
	if l.bulkCancels == nil {
		l.bulkCancels = make(map[uint64]uint64)
	}
	l.bulkCancels[queueID] = maxCancelSeq
	return true
}

func (l *singleCutLayer) pruneRewritesForGroupCancel(groupIDHash, maxCancelSeq uint64) []*ColdItem {
	if l == nil || len(l.rewriteByGroup) == 0 {
		return nil
	}
	gSet := l.rewriteByGroup[groupIDHash]
	if len(gSet) == 0 {
		return nil
	}
	var toDrop []exactKey
	for ek := range gSet {
		it := l.rewrites[ek]
		if it != nil && it.Flags&queue.ItemFlagFinalize == 0 && it.GroupIDHash == groupIDHash && it.EnqueueSeq <= maxCancelSeq {
			toDrop = append(toDrop, ek)
		}
	}
	if len(toDrop) == 0 {
		return nil
	}
	dropped := make([]*ColdItem, 0, len(toDrop))
	for _, ek := range toDrop {
		if prev, ok := l.removeRewrite(ek); ok {
			dropped = append(dropped, prev)
		}
	}
	return dropped
}

func (l *singleCutLayer) pruneRewritesForBulkCancel(queueID, maxCancelSeq uint64) []*ColdItem {
	if l == nil || l.rewriteCountByQ[queueID] == 0 {
		return nil
	}
	var toDrop []exactKey
	qMap := l.rewriteByQueue[queueID]
	if l.rewriteCountByQ[queueID] > len(qMap) {
		for ek, it := range l.rewrites {
			if it.QueueID == queueID && it.EnqueueSeq <= maxCancelSeq {
				toDrop = append(toDrop, ek)
			}
		}
	} else {
		for _, it := range qMap {
			if it.EnqueueSeq <= maxCancelSeq {
				toDrop = append(toDrop, exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq})
			}
		}
	}
	if len(toDrop) == 0 {
		return nil
	}
	dropped := make([]*ColdItem, 0, len(toDrop))
	for _, ek := range toDrop {
		if prev, ok := l.removeRewrite(ek); ok {
			dropped = append(dropped, prev)
		}
	}
	return dropped
}

func (l *singleCutLayer) snapshot(cutSeq, cutGen uint64) CheckpointCut {
	cut := CheckpointCut{CutSeq: cutSeq, CutGen: cutGen}
	if l == nil {
		return cut
	}
	if len(l.deletes) > 0 {
		cut.Deletes = make([]DeferredDelete, 0, len(l.deletes))
		for _, d := range l.deletes {
			cut.Deletes = append(cut.Deletes, d)
		}
		slices.SortFunc(cut.Deletes, func(a, b DeferredDelete) int {
			if c := cmp.Compare(a.QueueID, b.QueueID); c != 0 {
				return c
			}
			if c := bytes.Compare(a.ItemKey[:], b.ItemKey[:]); c != 0 {
				return c
			}
			return cmp.Compare(a.EnqueueSeq, b.EnqueueSeq)
		})
	}
	if len(l.rewrites) > 0 {
		cut.Rewrites = make([]ColdItem, 0, len(l.rewrites))
		for _, it := range l.rewrites {
			cut.Rewrites = append(cut.Rewrites, *it)
		}
		slices.SortFunc(cut.Rewrites, func(a, b ColdItem) int {
			if c := cmp.Compare(a.QueueID, b.QueueID); c != 0 {
				return c
			}
			if c := bytes.Compare(a.ItemKey[:], b.ItemKey[:]); c != 0 {
				return c
			}
			return cmp.Compare(a.EnqueueSeq, b.EnqueueSeq)
		})
	}
	if len(l.groupCancels) > 0 {
		cut.GroupCancels = make([]DeferredCancelEntry, 0, len(l.groupCancels))
		for id, seq := range l.groupCancels {
			cut.GroupCancels = append(cut.GroupCancels, DeferredCancelEntry{ID: id, CancelSeq: seq})
		}
		slices.SortFunc(cut.GroupCancels, func(a, b DeferredCancelEntry) int {
			return cmp.Compare(a.ID, b.ID)
		})
	}
	if len(l.bulkCancels) > 0 {
		cut.BulkCancels = make([]DeferredCancelEntry, 0, len(l.bulkCancels))
		for id, seq := range l.bulkCancels {
			cut.BulkCancels = append(cut.BulkCancels, DeferredCancelEntry{ID: id, CancelSeq: seq})
		}
		slices.SortFunc(cut.BulkCancels, func(a, b DeferredCancelEntry) int {
			return cmp.Compare(a.ID, b.ID)
		})
	}
	return cut
}

// EnableSingleCut activates Single-Cut mode and sets durableCutSeq (the durable
// checkpoint.bin seq; 0 if no checkpoint exists yet).
func (s *Store) EnableSingleCut(durableCutSeq uint64) {
	s.metaMu.Lock()
	s.singleCutEnabled = true
	s.durableCutSeq = durableCutSeq
	if s.activeCut == nil {
		s.activeCut = newSingleCutLayer()
	}
	s.metaMu.Unlock()
}

// AppliedCutSeq returns the durable 0x7C|0x08 AppliedCutSeq loaded from/committed to Pebble.
func (s *Store) AppliedCutSeq() uint64 {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	return s.appliedCutSeq
}

// AppliedCutGen returns the durable 0x7C|0x08 AppliedCutGen loaded from/committed to Pebble.
func (s *Store) AppliedCutGen() uint64 {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	return s.appliedCutGen
}

// DeleteDirectForRestore deletes a cold item directly from buffered/pending/flushing
// and Pebble, bypassing Single-Cut deferral. Used during RestoreFromCheckpoint
// hot+cold deduplication where checkpoint.bin already durably owns the item.
func (s *Store) DeleteDirectForRestore(ctx context.Context, queueID uint64, atMS int64, itemKey queue.ItemKey, enqueueSeq uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	ek := exactKey{queueID: queueID, itemKey: itemKey, enqueueSeq: enqueueSeq}
	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return ErrClosed
	}
	if s.singleCutEnabled {
		if s.activeCut != nil {
			s.activeCut.removeDelete(ek)
			if prev, removed := s.activeCut.removeRewrite(ek); removed && prev != nil {
				s.dropCopyMetaLocked(prev)
				s.bloomDeletes.Add(1)
			}
		}
		if s.inFlightCut != nil {
			s.inFlightCut.removeDelete(ek)
			if prev, removed := s.inFlightCut.removeRewrite(ek); removed && prev != nil {
				s.dropCopyMetaLocked(prev)
				s.bloomDeletes.Add(1)
			}
		}
	}
	s.metaMu.Unlock()

	return s.deleteItemDirectWithWALSeq(ctx, queueID, atMS, itemKey, enqueueSeq, 0)
}

// PendingCutSize returns the total number of deferred deletes, rewrites, and cancels
// currently buffered in the active Single-Cut overlay (used to trigger early checkpoints
// during sustained cold drains so memory stays bounded).
func (s *Store) PendingCutSize() int {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if !s.singleCutEnabled || s.activeCut == nil {
		return 0
	}
	return s.activeCut.size()
}

// HasInFlightCut reports whether an uncommitted Phase-1 checkpoint cut is
// currently frozen in inFlightCut waiting for CommitCheckpointCut or AbortCheckpointCut.
func (s *Store) HasInFlightCut() bool {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	return s.singleCutEnabled && s.inFlightCut != nil
}

// InFlightCut returns a deep snapshot of the currently frozen uncommitted
// inFlightCut, if any, so callers can drain it via CommitCheckpointCut before
// starting a new checkpoint.
func (s *Store) InFlightCut() (CheckpointCut, bool) {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if !s.singleCutEnabled || s.inFlightCut == nil {
		return CheckpointCut{}, false
	}
	return s.inFlightCut.snapshot(s.inFlightCutSeq, s.inFlightCutGen), true
}

// BeginCheckpointCut freezes activeCut into inFlightCut at cutSeq and opens a fresh
// activeCut for post-capture mutations. Returns a deep snapshot for checkpoint.bin.
// Production state guard (matching QueueV2SingleCut.tla BeginCheckpoint): if an
// uncommitted inFlightCut is already pinned, returns ErrCheckpointCutInFlight so a
// prior cut can NEVER be silently overwritten on live retry.
func (s *Store) BeginCheckpointCut(cutSeq uint64) (CheckpointCut, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if s.closed {
		return CheckpointCut{}, ErrClosed
	}
	if !s.singleCutEnabled {
		return CheckpointCut{CutSeq: cutSeq}, nil
	}
	if s.inFlightCut != nil {
		return CheckpointCut{}, ErrCheckpointCutInFlight
	}
	if s.activeCut == nil {
		s.activeCut = newSingleCutLayer()
	}
	frozen := s.activeCut
	cutGen := s.appliedCutGen
	if cutSeq > s.appliedCutSeq || frozen.size() > 0 {
		cutGen = s.appliedCutGen + 1
	}
	s.inFlightCut = frozen
	s.inFlightCutSeq = cutSeq
	s.inFlightCutGen = cutGen
	s.activeCut = newSingleCutLayer()
	s.overlayGroupCancelCount.Store(int64(s.overlayGroupCancelCountMetaLocked()))
	return frozen.snapshot(cutSeq, cutGen), nil
}

// AbortCheckpointCut merges an uncommitted inFlightCut back underneath activeCut if
// Checkpoint fails before checkpoint.bin is atomically renamed.
func (s *Store) AbortCheckpointCut() {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if !s.singleCutEnabled || s.inFlightCut == nil {
		return
	}
	s.mergeInFlightIntoActiveMetaLocked()
}

func (s *Store) mergeInFlightIntoActiveMetaLocked() {
	inFlight := s.inFlightCut
	if inFlight == nil {
		return
	}
	active := s.activeCut
	if active == nil {
		active = newSingleCutLayer()
	}

	merged := newSingleCutLayer()
	merged.minWALSeq = minNonZeroU64(inFlight.minWALSeq, active.minWALSeq)

	// 1. Merge cancels (monotonic max per ID).
	for id, seq := range inFlight.groupCancels {
		merged.addGroupCancel(id, seq)
	}
	for id, seq := range active.groupCancels {
		merged.addGroupCancel(id, seq)
	}
	for id, seq := range inFlight.bulkCancels {
		merged.addBulkCancel(id, seq)
	}
	for id, seq := range active.bulkCancels {
		merged.addBulkCancel(id, seq)
	}

	// 2. Merge deletes: inFlight deletes run FIRST so they preserve the original
	// pre-cut AtMS sitting in Pebble if active also deleted the same exactKey.
	for _, d := range inFlight.deletes {
		merged.addDelete(d)
	}
	for _, d := range active.deletes {
		merged.addDelete(d)
	}

	// 3. Merge rewrites: active rewrites are newer and take precedence over inFlight.
	for _, rw := range active.rewrites {
		merged.addRewrite(*rw)
	}
	for ek, rw := range inFlight.rewrites {
		if _, superseded := active.rewrites[ek]; superseded {
			s.dropCopyMetaLocked(rw)
			continue
		}
		if _, deleted := active.deletes[ek]; deleted {
			s.dropCopyMetaLocked(rw)
			continue
		}
		if bulkSeq, ok := active.bulkCancels[rw.QueueID]; ok && rw.EnqueueSeq <= bulkSeq {
			s.dropCopyMetaLocked(rw)
			continue
		}
		if rw.GroupIDHash != 0 && rw.Flags&queue.ItemFlagFinalize == 0 {
			if grpSeq, ok := active.groupCancels[rw.GroupIDHash]; ok && rw.EnqueueSeq <= grpSeq {
				s.dropCopyMetaLocked(rw)
				continue
			}
		}
		merged.addRewrite(*rw)
	}

	s.inFlightCut = nil
	s.inFlightCutSeq = 0
	s.inFlightCutGen = 0
	s.activeCut = merged
	s.overlayGroupCancelCount.Store(int64(s.overlayGroupCancelCountMetaLocked()))
}

// CommitCheckpointCut atomically applies cut (deletes -> cancels -> rewrites ->
// 0x7C|0x08 AppliedCutSeq = cut.CutSeq) in a single Pebble Apply batch, flushes Pebble,
// advances durableCutSeq/appliedCutSeq, and drops inFlightCut.
// Strictly idempotent: if cut.CutSeq <= s.AppliedCutSeq(), drops any matching inFlightCut
// without re-applying (preventing BugReapplyCommittedCut!).
func (s *Store) CommitCheckpointCut(ctx context.Context, cut CheckpointCut) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return ErrClosed
	}
	if cut.CutSeq < s.appliedCutSeq || (cut.CutSeq == s.appliedCutSeq && cut.CutGen <= s.appliedCutGen) {
		if s.inFlightCut != nil && s.inFlightCutSeq == cut.CutSeq && s.inFlightCutGen == cut.CutGen {
			s.inFlightCut = nil
			s.inFlightCutSeq = 0
			s.inFlightCutGen = 0
			s.overlayGroupCancelCount.Store(int64(s.overlayGroupCancelCountMetaLocked()))
		}
		if cut.CutSeq > s.durableCutSeq {
			s.durableCutSeq = cut.CutSeq
		}
		needFlush := s.appliedCutApplySeq > 0 && s.flushedApplySeq.Load() < s.appliedCutApplySeq
		s.metaMu.Unlock()
		if needFlush {
			if err := s.FlushIndex(ctx); err != nil {
				return fmt.Errorf("%w: %w", ErrCutAppliedFlushFailed, err)
			}
		}
		return nil
	}
	s.opWG.Add(1)
	defer s.opWG.Done()

	// Wait for any in-flight SST build or concurrent cut commit to finish,
	// then latch cutCommitActive so FlushPendingSST cannot start mid-commit and
	// resurrect rows superseded by this cut.
	for s.buildActive || s.cutCommitActive {
		if s.closed {
			s.metaMu.Unlock()
			return ErrClosed
		}
		done := s.buildDone
		if !s.buildActive {
			done = s.cutCommitDone
		}
		s.metaMu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
		s.metaMu.Lock()
	}
	if s.closed {
		s.metaMu.Unlock()
		return ErrClosed
	}
	if cut.CutSeq < s.appliedCutSeq || (cut.CutSeq == s.appliedCutSeq && cut.CutGen <= s.appliedCutGen) {
		if s.inFlightCut != nil && s.inFlightCutSeq == cut.CutSeq && s.inFlightCutGen == cut.CutGen {
			s.inFlightCut = nil
			s.inFlightCutSeq = 0
			s.inFlightCutGen = 0
			s.overlayGroupCancelCount.Store(int64(s.overlayGroupCancelCountMetaLocked()))
		}
		if cut.CutSeq > s.durableCutSeq {
			s.durableCutSeq = cut.CutSeq
		}
		needFlush := s.appliedCutApplySeq > 0 && s.flushedApplySeq.Load() < s.appliedCutApplySeq
		s.metaMu.Unlock()
		if needFlush {
			if err := s.FlushIndex(ctx); err != nil {
				return fmt.Errorf("%w: %w", ErrCutAppliedFlushFailed, err)
			}
		}
		return nil
	}
	cutDone := make(chan struct{})
	s.cutCommitActive = true
	s.cutCommitDone = cutDone
	beforeApplyHook := s.beforeCommitCutApplyHook
	s.metaMu.Unlock()
	defer func() {
		s.metaMu.Lock()
		s.cutCommitActive = false
		close(cutDone)
		s.cutCommitDone = nil
		s.metaMu.Unlock()
	}()
	if beforeApplyHook != nil {
		beforeApplyHook()
	}

	// Ensure all coldlog segments referenced by cut.Rewrites are fsynced before
	// Pebble points to them.
	if len(cut.Rewrites) > 0 {
		if err := s.coldlog.HaltedErr(); err != nil {
			return err
		}
		if err := s.coldlog.SyncAll(); err != nil {
			return err
		}
	}

	type deletedDBRow struct {
		queueID     uint64
		groupIDHash uint64
		flags       uint16
		encodedLen  uint32
		segID       uint64
		decDBCounts bool
	}
	type rewriteDBPlan struct {
		item               ColdItem
		netNewDB           bool
		overwritePrevGroup uint64
		overwritePrevFlags uint16
		hadOverwrite       bool
		addManifestBacklog bool
		segInfo            coldlog.SegmentInfo
		hasSegInfo         bool
	}
	type eligUpdate struct {
		key    eligKey
		del    bool
		count  uint32
		minSeq uint64
		maxSeq uint64
	}
	type manRollbackDelta struct {
		liveCountDelta int64
		deadCountDelta int64
		liveBytesDelta int64
		created        bool
		prevDirty      bool
	}

	var (
		alreadyApplied    bool
		appliedGroupC     []DeferredCancelEntry
		appliedBulkC      []DeferredCancelEntry
		mutatedMeta       bool
		manDeltas         map[uint64]manRollbackDelta
		prevGroupCancels  map[uint64]uint64
		prevBulkCancels   map[uint64]uint64
		prevAppliedCut    uint64
		prevAppliedCutGen uint64
		prevAppliedApplyS uint64
		newAppliedGen     uint64
		appliedDBQueueD   map[uint64]int64
		appliedDBGroupD   map[uint64]int64
		appliedBacklogD   map[uint64]int64
		bloomDelCount     uint64
		schedBytes        uint64
		exactBytes        uint64
		metaBytes         uint64
	)

	curNextSegID := s.coldlog.NextSegID()

	err := s.applyIndex(func(w IndexWriter) error {
		alreadyApplied = false
		appliedGroupC = nil
		appliedBulkC = nil
		mutatedMeta = false
		manDeltas = nil
		prevGroupCancels = nil
		prevBulkCancels = nil
		newAppliedGen = 0
		appliedDBQueueD = nil
		appliedDBGroupD = nil
		appliedBacklogD = nil
		bloomDelCount = 0
		schedBytes = 0
		exactBytes = 0
		metaBytes = 0

		// Phase A: Re-verify idempotency and snapshot inFlightCut rewrite refs
		// and current committed cancel watermarks under metaMu.
		s.metaMu.Lock()
		if s.closed {
			s.metaMu.Unlock()
			return ErrClosed
		}
		if cut.CutSeq < s.appliedCutSeq || (cut.CutSeq == s.appliedCutSeq && cut.CutGen <= s.appliedCutGen) {
			alreadyApplied = true
			if s.inFlightCut != nil && s.inFlightCutSeq == cut.CutSeq && s.inFlightCutGen == cut.CutGen {
				s.inFlightCut = nil
				s.inFlightCutSeq = 0
				s.inFlightCutGen = 0
				s.overlayGroupCancelCount.Store(int64(s.overlayGroupCancelCountMetaLocked()))
			}
			if cut.CutSeq > s.durableCutSeq {
				s.durableCutSeq = cut.CutSeq
			}
			s.metaMu.Unlock()
			return nil
		}
		var inFlightRewriteRefs map[exactKey]coldlog.PayloadRef
		if s.inFlightCut != nil && s.inFlightCutSeq == cut.CutSeq && s.inFlightCutGen == cut.CutGen && len(s.inFlightCut.rewrites) > 0 {
			inFlightRewriteRefs = make(map[exactKey]coldlog.PayloadRef, len(s.inFlightCut.rewrites))
			for ek, it := range s.inFlightCut.rewrites {
				inFlightRewriteRefs[ek] = it.Ref
			}
		}
		curGroupC := make(map[uint64]uint64, len(cut.GroupCancels))
		for _, gc := range cut.GroupCancels {
			if gc.ID != 0 {
				curGroupC[gc.ID] = s.groupCancels[gc.ID]
			}
		}
		curBulkC := make(map[uint64]uint64, len(cut.BulkCancels))
		for _, bc := range cut.BulkCancels {
			if bc.ID != 0 {
				curBulkC[bc.ID] = s.bulkCancels[bc.ID]
			}
		}
		s.metaMu.Unlock()

		// Phase B: Read current Pebble state under applyMu (no metaMu held).
		var (
			xKeyBuf      [ExactItemKeyLen]byte
			oKeyBuf      [OrderKeyLen]byte
			eKeyBuf      [EligibilityKeyLen]byte
			deletedExact = make(map[exactKey]struct{}, len(cut.Deletes))
			deletedOrder = make(map[orderKey]struct{}, len(cut.Deletes))
			exactDelList = make([]exactKey, 0, len(cut.Deletes))
			orderDelList = make([]orderKey, 0, len(cut.Deletes))
			delDBRows    = make([]deletedDBRow, 0, len(cut.Deletes))
			eligDec      = make(map[eligKey]uint32)
			eligInc      = make(map[eligKey]uint32)
			eligMin      = make(map[eligKey]uint64)
			eligMax      = make(map[eligKey]uint64)
		)

		// Step 1: Process cut.Deletes against current Pebble state.
		for _, d := range cut.Deletes {
			ek := exactKey{queueID: d.QueueID, itemKey: d.ItemKey, enqueueSeq: d.EnqueueSeq}
			if _, seen := deletedExact[ek]; seen {
				continue
			}
			deletedExact[ek] = struct{}{}
			exactDelList = append(exactDelList, ek)

			rawX, okX, gerr := s.index.Get(EncodeExactItemKey(&xKeyBuf, d.QueueID, d.ItemKey, d.EnqueueSeq))
			if gerr != nil {
				return gerr
			}
			var candAtBuf [2]int64
			candAt := candAtBuf[:0]
			candAt = append(candAt, d.AtMS)
			if okX {
				ev, derr := DecodeExactItemVal(rawX)
				if derr != nil {
					return derr
				}
				// Always use the CURRENT Pebble ev.Ref.SegmentID so concurrent
				// RelocateSegment moves decrement the new destination segment.
				delDBRows = append(delDBRows, deletedDBRow{
					queueID:     d.QueueID,
					groupIDHash: ev.GroupIDHash,
					flags:       ev.Flags,
					encodedLen:  ev.EncodedLen,
					segID:       ev.Ref.SegmentID,
					decDBCounts: true,
				})
				bloomDelCount++
				if ev.AtMS != d.AtMS {
					candAt = append(candAt, ev.AtMS)
				}
			}

			for _, cAtMS := range candAt {
				okKey := orderKey{queueID: d.QueueID, atMS: cAtMS, itemKey: d.ItemKey}
				if _, seen := deletedOrder[okKey]; seen {
					continue
				}
				rawO, okO, oerr := s.index.Get(EncodeOrderKey(&oKeyBuf, d.QueueID, cAtMS, d.ItemKey))
				if oerr != nil {
					return oerr
				}
				if !okO {
					continue
				}
				ov, derr := DecodeOrderVal(rawO)
				if derr != nil {
					return derr
				}
				if ov.EnqueueSeq == d.EnqueueSeq {
					deletedOrder[okKey] = struct{}{}
					orderDelList = append(orderDelList, okKey)
					eligDec[eligKey{atMS: cAtMS, queueID: d.QueueID}]++
				}
			}
		}

		// Step 2: Coalesce monotonic GroupCancels and BulkCancels.
		if len(cut.GroupCancels) > 0 {
			maxG := make(map[uint64]uint64, len(cut.GroupCancels))
			for _, gc := range cut.GroupCancels {
				if gc.ID == 0 || gc.CancelSeq <= curGroupC[gc.ID] {
					continue
				}
				if gc.CancelSeq > maxG[gc.ID] {
					maxG[gc.ID] = gc.CancelSeq
				}
			}
			for id, seq := range maxG {
				appliedGroupC = append(appliedGroupC, DeferredCancelEntry{ID: id, CancelSeq: seq})
			}
			slices.SortFunc(appliedGroupC, func(a, b DeferredCancelEntry) int {
				return cmp.Compare(a.ID, b.ID)
			})
		}
		if len(cut.BulkCancels) > 0 {
			maxB := make(map[uint64]uint64, len(cut.BulkCancels))
			for _, bc := range cut.BulkCancels {
				if bc.ID == 0 || bc.CancelSeq <= curBulkC[bc.ID] {
					continue
				}
				if bc.CancelSeq > maxB[bc.ID] {
					maxB[bc.ID] = bc.CancelSeq
				}
			}
			for id, seq := range maxB {
				appliedBulkC = append(appliedBulkC, DeferredCancelEntry{ID: id, CancelSeq: seq})
			}
			slices.SortFunc(appliedBulkC, func(a, b DeferredCancelEntry) int {
				return cmp.Compare(a.ID, b.ID)
			})
		}

		// Step 3: Process cut.Rewrites (deduplicate by exactKey and orderKey).
		rewriteByExact := make(map[exactKey]ColdItem, len(cut.Rewrites))
		for _, rw := range cut.Rewrites {
			ek := exactKey{queueID: rw.QueueID, itemKey: rw.ItemKey, enqueueSeq: rw.EnqueueSeq}
			rewriteByExact[ek] = rw
		}
		rewriteExactList := make([]ColdItem, 0, len(rewriteByExact))
		for _, rw := range rewriteByExact {
			rewriteExactList = append(rewriteExactList, rw)
		}
		slices.SortFunc(rewriteExactList, func(a, b ColdItem) int {
			if c := cmp.Compare(a.QueueID, b.QueueID); c != 0 {
				return c
			}
			if c := bytes.Compare(a.ItemKey[:], b.ItemKey[:]); c != 0 {
				return c
			}
			return cmp.Compare(a.EnqueueSeq, b.EnqueueSeq)
		})

		rewriteOrderWinners := make(map[orderKey]ColdItem, len(rewriteExactList))
		for _, rw := range rewriteExactList {
			okKey := orderKey{queueID: rw.QueueID, atMS: rw.AtMS, itemKey: rw.ItemKey}
			if cur, exists := rewriteOrderWinners[okKey]; !exists || rw.EnqueueSeq >= cur.EnqueueSeq {
				rewriteOrderWinners[okKey] = rw
			}
		}

		rewritePlans := make([]rewriteDBPlan, 0, len(rewriteExactList))
		segInfoCache := make(map[uint64]coldlog.SegmentInfo)
		segInfoFound := make(map[uint64]bool)

		for _, rw := range rewriteExactList {
			ek := exactKey{queueID: rw.QueueID, itemKey: rw.ItemKey, enqueueSeq: rw.EnqueueSeq}
			plan := rewriteDBPlan{item: rw}
			_, wasDel := deletedExact[ek]
			alreadyInDBSameRef := false
			if !wasDel {
				rawX, okX, gerr := s.index.Get(EncodeExactItemKey(&xKeyBuf, rw.QueueID, rw.ItemKey, rw.EnqueueSeq))
				if gerr != nil {
					return gerr
				}
				if okX {
					prevEV, derr := DecodeExactItemVal(rawX)
					if derr != nil {
						return derr
					}
					plan.hadOverwrite = true
					plan.overwritePrevGroup = prevEV.GroupIDHash
					plan.overwritePrevFlags = prevEV.Flags
					if prevEV.Ref == rw.Ref {
						alreadyInDBSameRef = true
					} else {
						delDBRows = append(delDBRows, deletedDBRow{
							queueID:     rw.QueueID,
							groupIDHash: prevEV.GroupIDHash,
							flags:       prevEV.Flags,
							encodedLen:  prevEV.EncodedLen,
							segID:       prevEV.Ref.SegmentID,
							decDBCounts: false,
						})
					}
					if prevEV.AtMS != rw.AtMS {
						oldOK := orderKey{queueID: rw.QueueID, atMS: prevEV.AtMS, itemKey: rw.ItemKey}
						if _, seen := deletedOrder[oldOK]; !seen {
							rawO, okO, oerr := s.index.Get(EncodeOrderKey(&oKeyBuf, rw.QueueID, prevEV.AtMS, rw.ItemKey))
							if oerr != nil {
								return oerr
							}
							if okO {
								if ov, oderr := DecodeOrderVal(rawO); oderr == nil && ov.EnqueueSeq == rw.EnqueueSeq {
									deletedOrder[oldOK] = struct{}{}
									orderDelList = append(orderDelList, oldOK)
									eligDec[eligKey{atMS: prevEV.AtMS, queueID: rw.QueueID}]++
								}
							}
						}
					}
				} else {
					plan.netNewDB = true
				}
			} else {
				plan.netNewDB = true
			}

			alreadyCountedInMem := inFlightRewriteRefs != nil && rw.Ref.SegmentID != 0 && inFlightRewriteRefs[ek] == rw.Ref
			if !alreadyCountedInMem && !alreadyInDBSameRef {
				plan.addManifestBacklog = true
				if rw.Ref.SegmentID != 0 {
					info, seen := segInfoCache[rw.Ref.SegmentID]
					found := segInfoFound[rw.Ref.SegmentID]
					if !seen {
						info, found = s.coldlog.SegmentInfo(rw.Ref.SegmentID)
						segInfoCache[rw.Ref.SegmentID] = info
						segInfoFound[rw.Ref.SegmentID] = found
					}
					plan.segInfo = info
					plan.hasSegInfo = found
				}
			}
			rewritePlans = append(rewritePlans, plan)
		}

		orderRewriteList := make([]ColdItem, 0, len(rewriteOrderWinners))
		for _, rw := range rewriteOrderWinners {
			orderRewriteList = append(orderRewriteList, rw)
		}
		slices.SortFunc(orderRewriteList, func(a, b ColdItem) int {
			if c := cmp.Compare(a.QueueID, b.QueueID); c != 0 {
				return c
			}
			if c := cmp.Compare(a.AtMS, b.AtMS); c != 0 {
				return c
			}
			return bytes.Compare(a.ItemKey[:], b.ItemKey[:])
		})

		for _, rw := range orderRewriteList {
			okKey := orderKey{queueID: rw.QueueID, atMS: rw.AtMS, itemKey: rw.ItemKey}
			_, wasDel := deletedOrder[okKey]
			existsInDB := false
			if !wasDel {
				rawO, okO, oerr := s.index.Get(EncodeOrderKey(&oKeyBuf, rw.QueueID, rw.AtMS, rw.ItemKey))
				if oerr != nil {
					return oerr
				}
				existsInDB = okO
				if okO {
					ov, oderr := DecodeOrderVal(rawO)
					if oderr != nil {
						return oderr
					}
					// If this 0x79 rewrite overwrites a different generation (for example
					// a CancelGroup/BulkCancel-covered row re-enqueued with the same ItemID
					// and AtMS), delete its superseded 0x7B row in the same batch so it is
					// never orphaned after rw is later deleted.
					if ov.EnqueueSeq > 0 && ov.EnqueueSeq != rw.EnqueueSeq {
						supEK := exactKey{queueID: rw.QueueID, itemKey: rw.ItemKey, enqueueSeq: ov.EnqueueSeq}
						_, alreadyDel := deletedExact[supEK]
						_, alsoRewritten := rewriteByExact[supEK]
						if !alreadyDel && !alsoRewritten {
							deletedExact[supEK] = struct{}{}
							exactDelList = append(exactDelList, supEK)
							rawX, okX, xerr := s.index.Get(EncodeExactItemKey(&xKeyBuf, supEK.queueID, supEK.itemKey, supEK.enqueueSeq))
							if xerr != nil {
								return xerr
							}
							if okX {
								supEV, xderr := DecodeExactItemVal(rawX)
								if xderr != nil {
									return xderr
								}
								delDBRows = append(delDBRows, deletedDBRow{
									queueID:     supEK.queueID,
									groupIDHash: supEV.GroupIDHash,
									flags:       supEV.Flags,
									encodedLen:  supEV.EncodedLen,
									segID:       supEV.Ref.SegmentID,
									decDBCounts: true,
								})
								bloomDelCount++
							}
						}
					}
				}
			}
			el := eligKey{atMS: rw.AtMS, queueID: rw.QueueID}
			if !existsInDB {
				eligInc[el]++
			}
			if rw.EnqueueSeq > 0 && (eligMin[el] == 0 || rw.EnqueueSeq < eligMin[el]) {
				eligMin[el] = rw.EnqueueSeq
			}
			if rw.EnqueueSeq > eligMax[el] {
				eligMax[el] = rw.EnqueueSeq
			}
		}

		// Step 4: Compute final 0x7A eligibility updates for all touched (AtMS, QueueID).
		touchedEligSet := make(map[eligKey]struct{}, len(eligDec)+len(eligInc))
		for el := range eligDec {
			touchedEligSet[el] = struct{}{}
		}
		for el := range eligInc {
			touchedEligSet[el] = struct{}{}
		}
		for el := range eligMin {
			touchedEligSet[el] = struct{}{}
		}
		for el := range eligMax {
			touchedEligSet[el] = struct{}{}
		}
		touchedEligs := make([]eligKey, 0, len(touchedEligSet))
		for el := range touchedEligSet {
			touchedEligs = append(touchedEligs, el)
		}
		slices.SortFunc(touchedEligs, func(a, b eligKey) int {
			if c := cmp.Compare(a.atMS, b.atMS); c != 0 {
				return c
			}
			return cmp.Compare(a.queueID, b.queueID)
		})

		eligUpdates := make([]eligUpdate, 0, len(touchedEligs))
		for _, el := range touchedEligs {
			rawE, okE, eerr := s.index.Get(EncodeEligibilityKey(&eKeyBuf, el.atMS, el.queueID))
			if eerr != nil {
				return eerr
			}
			var exCnt uint32
			var exMin, exMax uint64
			if okE {
				var derr error
				exCnt, exMin, exMax, derr = DecodeEligibilityVal(rawE)
				if derr != nil {
					return derr
				}
			}
			inc := eligInc[el]
			dec := eligDec[el]
			if uint64(exCnt)+uint64(inc) <= uint64(dec) {
				if okE {
					eligUpdates = append(eligUpdates, eligUpdate{key: el, del: true})
				}
				continue
			}
			newCnt := uint32(uint64(exCnt) + uint64(inc) - uint64(dec))
			newMin := minNonZeroU64(exMin, eligMin[el])
			newMax := max(exMax, eligMax[el])
			eligUpdates = append(eligUpdates, eligUpdate{
				key:    el,
				count:  newCnt,
				minSeq: newMin,
				maxSeq: newMax,
			})
		}

		// Phase C: Update in-memory manifests, DB counts, backlog, cancels,
		// scanHeadFloor, and WAL pin atomically under metaMu.
		var (
			manifestsToWrite []SegmentManifest
			writeStoreMeta   bool
			metaSnap         StoreMeta
		)
		s.metaMu.Lock()
		if s.closed {
			s.metaMu.Unlock()
			return ErrClosed
		}

		type prevManSnap struct {
			man     SegmentManifest
			existed bool
			dirty   bool
		}
		beforeMans := make(map[uint64]prevManSnap)
		recordPrevMan := func(segID uint64) {
			if segID == 0 {
				return
			}
			if _, seen := beforeMans[segID]; seen {
				return
			}
			m, existed := s.manifests[segID]
			_, wasDirty := s.dirtyManifests[segID]
			beforeMans[segID] = prevManSnap{man: m, existed: existed, dirty: wasDirty}
		}

		appliedDBQueueD = make(map[uint64]int64)
		appliedDBGroupD = make(map[uint64]int64)
		appliedBacklogD = make(map[uint64]int64)
		touchedSegs := make(map[uint64]struct{})

		for _, dr := range delDBRows {
			if dr.segID != 0 {
				recordPrevMan(dr.segID)
				if m, ok := s.manifests[dr.segID]; ok {
					if m.LiveCount > 0 {
						m.LiveCount--
					}
					m.DeadCount++
					if uint64(dr.encodedLen) <= m.LiveBytes {
						m.LiveBytes -= uint64(dr.encodedLen)
					} else {
						m.LiveBytes = 0
					}
					s.manifests[dr.segID] = m
					touchedSegs[dr.segID] = struct{}{}
				}
			}
			if dr.decDBCounts {
				s.decDBCountsMetaLocked(dr.queueID, dr.groupIDHash, dr.flags)
				if dr.queueID != 0 {
					appliedDBQueueD[dr.queueID]--
				}
				if dr.groupIDHash != 0 && dr.flags&queue.ItemFlagFinalize == 0 {
					appliedDBGroupD[dr.groupIDHash]--
				}
			}
			if dr.encodedLen > 0 {
				s.decBacklogMetaLocked(dr.queueID, dr.encodedLen)
				appliedBacklogD[dr.queueID] -= int64(dr.encodedLen)
			}
		}

		prevGroupCancels = make(map[uint64]uint64, len(appliedGroupC))
		prevBulkCancels = make(map[uint64]uint64, len(appliedBulkC))
		for _, gc := range appliedGroupC {
			prevGroupCancels[gc.ID] = s.groupCancels[gc.ID]
			if gc.CancelSeq > s.groupCancels[gc.ID] {
				s.groupCancels[gc.ID] = gc.CancelSeq
			}
			if gc.CancelSeq > s.maxCancelSeq {
				s.maxCancelSeq = gc.CancelSeq
			}
		}
		if len(appliedGroupC) > 0 {
			s.groupCancelCount.Store(int64(len(s.groupCancels)))
		}
		for _, bc := range appliedBulkC {
			prevBulkCancels[bc.ID] = s.bulkCancels[bc.ID]
			if bc.CancelSeq > s.bulkCancels[bc.ID] {
				s.bulkCancels[bc.ID] = bc.CancelSeq
			}
			if bc.CancelSeq > s.maxCancelSeq {
				s.maxCancelSeq = bc.CancelSeq
			}
		}

		for _, plan := range rewritePlans {
			rw := plan.item
			if plan.netNewDB {
				s.incDBCountsMetaLocked(rw.QueueID, rw.GroupIDHash, rw.Flags)
				if rw.QueueID != 0 {
					appliedDBQueueD[rw.QueueID]++
				}
				if rw.GroupIDHash != 0 && rw.Flags&queue.ItemFlagFinalize == 0 {
					appliedDBGroupD[rw.GroupIDHash]++
				}
			} else if plan.hadOverwrite {
				prevCounted := plan.overwritePrevGroup != 0 && plan.overwritePrevFlags&queue.ItemFlagFinalize == 0
				newCounted := rw.GroupIDHash != 0 && rw.Flags&queue.ItemFlagFinalize == 0
				if prevCounted && (!newCounted || plan.overwritePrevGroup != rw.GroupIDHash) {
					if n := s.dbGroupCount[plan.overwritePrevGroup] - 1; n <= 0 {
						delete(s.dbGroupCount, plan.overwritePrevGroup)
					} else {
						s.dbGroupCount[plan.overwritePrevGroup] = n
					}
					appliedDBGroupD[plan.overwritePrevGroup]--
				}
				if newCounted && (!prevCounted || plan.overwritePrevGroup != rw.GroupIDHash) {
					s.dbGroupCount[rw.GroupIDHash]++
					appliedDBGroupD[rw.GroupIDHash]++
				}
			}

			if rw.Ref.SegmentID != 0 {
				recordPrevMan(rw.Ref.SegmentID)
				if plan.addManifestBacklog {
					kind := StreamKindImmediate
					if plan.hasSegInfo && plan.segInfo.StreamKind != 0 {
						kind = plan.segInfo.StreamKind
					}
					s.recordManifestAddMetaLocked(kind, rw)
					if plan.hasSegInfo {
						m := s.manifests[rw.Ref.SegmentID]
						if plan.segInfo.RecordCount >= uint64(m.LiveCount) {
							m.DeadCount = uint32(plan.segInfo.RecordCount - uint64(m.LiveCount))
						} else {
							m.DeadCount = 0
						}
						s.manifests[rw.Ref.SegmentID] = m
					}
					if rw.EncodedLen > 0 {
						s.queueBacklogBytes[rw.QueueID] += int64(rw.EncodedLen)
						appliedBacklogD[rw.QueueID] += int64(rw.EncodedLen)
					}
				}
				touchedSegs[rw.Ref.SegmentID] = struct{}{}
				s.addSegFiltersMetaLocked(rw.Ref.SegmentID, rw.QueueID, rw.GroupIDHash, rw.Flags)
			}
			s.addBloomMetaLocked(rw.QueueID, rw.ItemKey)
			s.rewindScanHeadFloorMetaLocked(rw.QueueID, rw.AtMS, rw.ItemKey)
		}

		// Also persist any dirty manifests referenced by rewrites or deleted rows.
		if len(touchedSegs) > 0 {
			segIDs := make([]uint64, 0, len(touchedSegs))
			for segID := range touchedSegs {
				segIDs = append(segIDs, segID)
			}
			slices.Sort(segIDs)
			manifestsToWrite = make([]SegmentManifest, 0, len(segIDs))
			for _, segID := range segIDs {
				m, ok := s.manifests[segID]
				if !ok {
					continue
				}
				pending, overlap := s.pendingIndexedAckDeltaMetaLocked(segID)
				if overlap {
					manifestsToWrite = append(manifestsToWrite, applyAckDeltaToManifest(m, pending))
					s.dirtyManifests[segID] = struct{}{}
				} else {
					manifestsToWrite = append(manifestsToWrite, m)
					delete(s.dirtyManifests, segID)
				}
				if s.buildActive {
					s.buildExcludedManifests[segID] = struct{}{}
				}
			}
		}

		if len(beforeMans) > 0 {
			manDeltas = make(map[uint64]manRollbackDelta, len(beforeMans))
			for segID, before := range beforeMans {
				after, existsAfter := s.manifests[segID]
				if !existsAfter && !before.existed {
					continue
				}
				manDeltas[segID] = manRollbackDelta{
					liveCountDelta: int64(after.LiveCount) - int64(before.man.LiveCount),
					deadCountDelta: int64(after.DeadCount) - int64(before.man.DeadCount),
					liveBytesDelta: int64(after.LiveBytes) - int64(before.man.LiveBytes),
					created:        !before.existed && existsAfter,
					prevDirty:      before.dirty,
				}
			}
		}

		if curNextSegID > s.storeMeta.NextSegID {
			s.storeMeta.NextSegID = curNextSegID
			writeStoreMeta = true
		}
		for _, plan := range rewritePlans {
			if plan.item.Ref.SegmentID >= s.storeMeta.NextSegID {
				s.storeMeta.NextSegID = plan.item.Ref.SegmentID + 1
				writeStoreMeta = true
			}
		}
		if writeStoreMeta {
			metaSnap = s.storeMeta
			if s.buildActive {
				s.buildExcludeStoreMeta = true
			}
		}

		if s.buildActive {
			for _, el := range touchedEligs {
				s.buildModifiedElig[el] = struct{}{}
			}
		}
		s.scanHeadGen++
		s.recordDirtyApplyMetaLocked(s.storeMeta.AppliedWALSeq)
		prevAppliedCut = s.appliedCutSeq
		prevAppliedCutGen = s.appliedCutGen
		prevAppliedApplyS = s.appliedCutApplySeq
		newAppliedGen = max(s.appliedCutGen, cut.CutGen)
		s.appliedCutSeq = cut.CutSeq
		s.appliedCutGen = newAppliedGen
		s.appliedCutApplySeq = s.applySeq.Load()
		mutatedMeta = true
		s.metaMu.Unlock()

		// Phase D: Write atomic Pebble batch in exact Single-Cut order:
		// 1. Deletes (0x79, 0x7B) -> 2. Cancels (0x7C|0x02, 0x7C|0x03) ->
		// 3. Rewrites (0x79, 0x7B) -> 4. Eligibility (0x7A) ->
		// 5. Manifests (0x7C|0x01) + StoreMeta (0x7C|0x04) -> 6. AppliedCutSeq (0x7C|0x08).
		for _, okKey := range orderDelList {
			if err := w.Delete(EncodeOrderKey(&oKeyBuf, okKey.queueID, okKey.atMS, okKey.itemKey)); err != nil {
				return err
			}
		}
		for _, ek := range exactDelList {
			if err := w.Delete(EncodeExactItemKey(&xKeyBuf, ek.queueID, ek.itemKey, ek.enqueueSeq)); err != nil {
				return err
			}
		}

		var (
			gcKeyBuf [GroupCancelKeyLen]byte
			bcKeyBuf [BulkCancelKeyLen]byte
			cValBuf  [CancelValLen]byte
		)
		for _, gc := range appliedGroupC {
			k := EncodeGroupCancelKey(&gcKeyBuf, gc.ID)
			v := EncodeCancelVal(&cValBuf, gc.CancelSeq)
			if err := w.Set(k, v); err != nil {
				return err
			}
			metaBytes += uint64(len(k) + len(v))
		}
		for _, bc := range appliedBulkC {
			k := EncodeBulkCancelKey(&bcKeyBuf, bc.ID)
			v := EncodeCancelVal(&cValBuf, bc.CancelSeq)
			if err := w.Set(k, v); err != nil {
				return err
			}
			metaBytes += uint64(len(k) + len(v))
		}

		var (
			oValBuf [OrderValLen]byte
			xValBuf [ExactItemValLen]byte
		)
		for _, rw := range orderRewriteList {
			okBytes := EncodeOrderKey(&oKeyBuf, rw.QueueID, rw.AtMS, rw.ItemKey)
			ovBytes := EncodeOrderVal(&oValBuf, OrderValue{
				EnqueueSeq:  rw.EnqueueSeq,
				Attempt:     rw.Attempt,
				Flags:       rw.Flags,
				EncodedLen:  rw.EncodedLen,
				GroupIDHash: rw.GroupIDHash,
				Ref:         rw.Ref,
			})
			if err := w.Set(okBytes, ovBytes); err != nil {
				return err
			}
			schedBytes += uint64(len(okBytes) + len(ovBytes))
		}
		for _, plan := range rewritePlans {
			rw := plan.item
			xkBytes := EncodeExactItemKey(&xKeyBuf, rw.QueueID, rw.ItemKey, rw.EnqueueSeq)
			xvBytes := EncodeExactItemVal(&xValBuf, ExactItemValue{
				AtMS:        rw.AtMS,
				Attempt:     rw.Attempt,
				Flags:       rw.Flags,
				EncodedLen:  rw.EncodedLen,
				GroupIDHash: rw.GroupIDHash,
				Ref:         rw.Ref,
			})
			if err := w.Set(xkBytes, xvBytes); err != nil {
				return err
			}
			exactBytes += uint64(len(xkBytes) + len(xvBytes))
		}

		var eValBuf [EligibilityValLen]byte
		for _, eu := range eligUpdates {
			ekBytes := EncodeEligibilityKey(&eKeyBuf, eu.key.atMS, eu.key.queueID)
			if eu.del {
				if err := w.Delete(ekBytes); err != nil {
					return err
				}
			} else {
				evBytes := EncodeEligibilityVal(&eValBuf, eu.count, eu.minSeq, eu.maxSeq)
				if err := w.Set(ekBytes, evBytes); err != nil {
					return err
				}
				schedBytes += uint64(len(ekBytes) + len(evBytes))
			}
		}

		var (
			mKeyBuf [SegmentManifestKeyL]byte
			mValBuf [SegmentManifestValL]byte
		)
		for _, m := range manifestsToWrite {
			mk := EncodeSegmentManifestKey(&mKeyBuf, m.SegmentID)
			mv := EncodeSegmentManifestVal(&mValBuf, m)
			if err := w.Set(mk, mv); err != nil {
				return err
			}
			metaBytes += uint64(len(mk) + len(mv))
		}
		if writeStoreMeta {
			var smK [StoreMetaKeyLen]byte
			var smV [StoreMetaValLen]byte
			kMeta := EncodeStoreMetaKey(&smK)
			vMeta := EncodeStoreMetaVal(&smV, metaSnap)
			if err := w.Set(kMeta, vMeta); err != nil {
				return err
			}
			metaBytes += uint64(len(kMeta) + len(vMeta))
		}

		var (
			cutKeyBuf [AppliedCutSeqKeyLen]byte
			cutValBuf [AppliedCutSeqValLen]byte
		)
		ck := EncodeAppliedCutSeqKey(&cutKeyBuf)
		cv := EncodeAppliedCutMetaVal(&cutValBuf, cut.CutSeq, newAppliedGen)
		if err := w.Set(ck, cv); err != nil {
			return err
		}
		metaBytes += uint64(len(ck) + len(cv))
		return nil
	})
	if err != nil {
		if mutatedMeta {
			s.metaMu.Lock()
			// Roll back manifests by delta so concurrent puts/deletes are preserved.
			for segID, rd := range manDeltas {
				cur, ok := s.manifests[segID]
				if !ok {
					continue
				}
				newLive := int64(cur.LiveCount) - rd.liveCountDelta
				if newLive < 0 {
					newLive = 0
				}
				newDead := int64(cur.DeadCount) - rd.deadCountDelta
				if newDead < 0 {
					newDead = 0
				}
				newBytes := int64(cur.LiveBytes) - rd.liveBytesDelta
				if newBytes < 0 {
					newBytes = 0
				}
				if rd.created && newLive == 0 && newDead == 0 {
					delete(s.manifests, segID)
					delete(s.dirtyManifests, segID)
				} else {
					cur.LiveCount = uint32(newLive)
					cur.DeadCount = uint32(newDead)
					cur.LiveBytes = uint64(newBytes)
					s.manifests[segID] = cur
					if rd.prevDirty {
						s.dirtyManifests[segID] = struct{}{}
					}
				}
			}
			for qID, d := range appliedDBQueueD {
				if n := s.dbQueueCount[qID] - d; n <= 0 {
					delete(s.dbQueueCount, qID)
				} else {
					s.dbQueueCount[qID] = n
				}
			}
			for gHash, d := range appliedDBGroupD {
				if n := s.dbGroupCount[gHash] - d; n <= 0 {
					delete(s.dbGroupCount, gHash)
				} else {
					s.dbGroupCount[gHash] = n
				}
			}
			for qID, d := range appliedBacklogD {
				if n := s.queueBacklogBytes[qID] - d; n <= 0 {
					delete(s.queueBacklogBytes, qID)
				} else {
					s.queueBacklogBytes[qID] = n
				}
			}
			for id, prev := range prevGroupCancels {
				if prev == 0 {
					delete(s.groupCancels, id)
				} else {
					s.groupCancels[id] = prev
				}
			}
			if len(prevGroupCancels) > 0 {
				s.groupCancelCount.Store(int64(len(s.groupCancels)))
			}
			for id, prev := range prevBulkCancels {
				if prev == 0 {
					delete(s.bulkCancels, id)
				} else {
					s.bulkCancels[id] = prev
				}
			}
			// Never regress monotonic s.maxCancelSeq or s.storeMeta.NextSegID on rollback.
			if s.appliedCutSeq == cut.CutSeq && s.appliedCutGen == newAppliedGen {
				s.appliedCutSeq = prevAppliedCut
				s.appliedCutGen = prevAppliedCutGen
				s.appliedCutApplySeq = prevAppliedApplyS
			}
			s.metaMu.Unlock()
		}
		return err
	}
	if alreadyApplied {
		return nil
	}

	// Atomically drop inFlightCut and advance durableCutSeq now that Pebble has
	// the committed batch visible to all readers, and prune any un-flushed
	// pending/buffered copies covered by cut.Deletes or newly committed cancels.
	s.metaMu.Lock()
	if cut.CutSeq > s.durableCutSeq {
		s.durableCutSeq = cut.CutSeq
	}
	if s.inFlightCut != nil && s.inFlightCutSeq == cut.CutSeq && s.inFlightCutGen == cut.CutGen {
		s.inFlightCut = nil
		s.inFlightCutSeq = 0
		s.inFlightCutGen = 0
		s.overlayGroupCancelCount.Store(int64(s.overlayGroupCancelCountMetaLocked()))
	}
	// Clean up any un-flushed pendingExact/bufferedItems copies superseded by
	// cut.Deletes or cut.Rewrites (which have now been durably committed to Pebble).
	if (len(cut.Deletes) > 0 || len(cut.Rewrites) > 0) && (len(s.bufferedItems) > 0 || len(s.pendingExact) > 0) {
		var removedPendingMinWAL bool
		pruneUnflushed := func(ek exactKey) {
			if bufIt, ok := s.bufferedItems[ek]; ok {
				s.removeBufferedItemMetaLocked(ek, bufIt.AtMS)
				s.bufferedSpillCount = len(s.bufferedItems)
				s.decBacklogMetaLocked(bufIt.QueueID, bufIt.EncodedLen)
			}
			if pendIt, ok := s.pendingExact[ek]; ok {
				s.removePendingExactMetaLocked(ek, pendIt)
				if pendIt.WALSeq == s.pendingMinWALSeq {
					removedPendingMinWAL = true
				}
			}
		}
		for _, d := range cut.Deletes {
			pruneUnflushed(exactKey{queueID: d.QueueID, itemKey: d.ItemKey, enqueueSeq: d.EnqueueSeq})
		}
		for _, rw := range cut.Rewrites {
			pruneUnflushed(exactKey{queueID: rw.QueueID, itemKey: rw.ItemKey, enqueueSeq: rw.EnqueueSeq})
		}
		if removedPendingMinWAL {
			s.recomputePendingMinWALSeqMetaLocked()
		}
	}
	for _, gc := range appliedGroupC {
		s.pruneCanceledMetaLocked(0, gc.ID, gc.CancelSeq, false)
	}
	for _, bc := range appliedBulkC {
		s.pruneCanceledMetaLocked(bc.ID, 0, bc.CancelSeq, true)
	}
	s.metaMu.Unlock()

	if bloomDelCount > 0 {
		s.bloomDeletes.Add(bloomDelCount)
	}
	if schedBytes > 0 {
		s.statsSchedIndexBytes.Add(schedBytes)
	}
	if exactBytes > 0 {
		s.statsExactIndexBytes.Add(exactBytes)
	}
	if metaBytes > 0 {
		s.statsMetaIndexBytes.Add(metaBytes)
	}

	if err := s.FlushIndex(ctx); err != nil {
		return fmt.Errorf("%w: %w", ErrCutAppliedFlushFailed, err)
	}
	return nil
}

// PurgeAboveSeq removes all cold rows (0x79/0x7A/0x7B + in-memory delta) with
// EnqueueSeq > maxSeq and any 0x7C group/bulk cancel watermarks with CancelSeq > maxSeq.
// Used on Open / RestoreFromCheckpoint before CommitCheckpointCut(ckpt.PendingCut).
func (s *Store) PurgeAboveSeq(ctx context.Context, maxSeq uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		return ErrClosed
	}
	s.opWG.Add(1)
	defer s.opWG.Done()

	// Wait for any in-flight SST build or cut commit to finish before purging.
	for s.buildActive || s.cutCommitActive {
		if s.closed {
			s.metaMu.Unlock()
			return ErrClosed
		}
		done := s.buildDone
		if !s.buildActive {
			done = s.cutCommitDone
		}
		s.metaMu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
		s.metaMu.Lock()
	}
	if s.closed {
		s.metaMu.Unlock()
		return ErrClosed
	}
	s.metaMu.Unlock()

	// Step 1: Clear Single-Cut overlays and purge in-memory buffered/pending items > maxSeq.
	s.writeMu.Lock()
	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		s.writeMu.Unlock()
		return ErrClosed
	}
	if s.activeCut != nil {
		for _, rw := range s.activeCut.rewrites {
			s.dropCopyMetaLocked(rw)
		}
		if s.singleCutEnabled {
			s.activeCut = newSingleCutLayer()
		} else {
			s.activeCut = nil
		}
	}
	if s.inFlightCut != nil {
		for _, rw := range s.inFlightCut.rewrites {
			s.dropCopyMetaLocked(rw)
		}
		s.inFlightCut = nil
		s.inFlightCutSeq = 0
		s.inFlightCutGen = 0
	}
	s.overlayGroupCancelCount.Store(0)

	if len(s.bufferedItems) > 0 {
		var dropBuf []ColdItem
		for _, it := range s.bufferedItems {
			if it.EnqueueSeq > maxSeq {
				dropBuf = append(dropBuf, *it)
			}
		}
		for _, it := range dropBuf {
			ek := exactKey{queueID: it.QueueID, itemKey: it.ItemKey, enqueueSeq: it.EnqueueSeq}
			s.removeBufferedItemMetaLocked(ek, it.AtMS)
			s.decBacklogMetaLocked(it.QueueID, it.EncodedLen)
		}
		s.bufferedSpillCount = len(s.bufferedItems)
	}
	if len(s.pendingExact) > 0 {
		var dropPend []exactKey
		for ek := range s.pendingExact {
			if ek.enqueueSeq > maxSeq {
				dropPend = append(dropPend, ek)
			}
		}
		for _, ek := range dropPend {
			if it, ok := s.pendingExact[ek]; ok {
				s.removePendingExactMetaLocked(ek, it)
			}
		}
		if len(dropPend) > 0 {
			s.recomputePendingMinWALSeqMetaLocked()
		}
	}
	clear(s.scanHeadFloor)
	s.scanHeadGen++
	s.metaMu.Unlock()
	s.writeMu.Unlock()

	// Step 2: Scan Pebble 0x7B for all rows with EnqueueSeq > maxSeq and delete directly.
	type purgeTarget struct {
		queueID    uint64
		atMS       int64
		itemKey    queue.ItemKey
		enqueueSeq uint64
	}
	var exactTargets []purgeTarget
	low, up := familyBounds(FamilyExactItem)
	if err := s.scanRange(low, up, func(k, v []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		qID, itemKey, enqSeq, err := DecodeExactItemKey(k)
		if err != nil {
			return err
		}
		if enqSeq <= maxSeq {
			return nil
		}
		ev, err := DecodeExactItemVal(v)
		if err != nil {
			return err
		}
		exactTargets = append(exactTargets, purgeTarget{
			queueID:    qID,
			atMS:       ev.AtMS,
			itemKey:    itemKey,
			enqueueSeq: enqSeq,
		})
		return nil
	}); err != nil {
		return err
	}

	purgedAny := false
	for _, t := range exactTargets {
		if err := s.deleteItemDirectWithWALSeq(ctx, t.queueID, t.atMS, t.itemKey, t.enqueueSeq, 0); err != nil {
			return err
		}
		purgedAny = true
	}

	// Step 2b: Defense-in-depth scan of Pebble 0x79 for any orphaned order row > maxSeq.
	var orphanOrders []orderKey
	orphanEligs := make(map[eligKey]struct{})
	low, up = familyBounds(FamilyOrder)
	if err := s.scanRange(low, up, func(k, v []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		ov, err := DecodeOrderVal(v)
		if err != nil {
			return err
		}
		if ov.EnqueueSeq <= maxSeq {
			return nil
		}
		qID, atMS, itemKey, err := DecodeOrderKey(k)
		if err != nil {
			return err
		}
		orphanOrders = append(orphanOrders, orderKey{queueID: qID, atMS: atMS, itemKey: itemKey})
		orphanEligs[eligKey{atMS: atMS, queueID: qID}] = struct{}{}
		return nil
	}); err != nil {
		return err
	}
	if len(orphanOrders) > 0 {
		if err := s.applyIndex(func(w IndexWriter) error {
			var oBuf [OrderKeyLen]byte
			for _, okKey := range orphanOrders {
				if err := w.Delete(EncodeOrderKey(&oBuf, okKey.queueID, okKey.atMS, okKey.itemKey)); err != nil {
					return err
				}
			}
			s.metaMu.Lock()
			s.recordDirtyApplyMetaLocked(s.storeMeta.AppliedWALSeq)
			s.metaMu.Unlock()
			return nil
		}); err != nil {
			return err
		}
		eligs := make([]eligKey, 0, len(orphanEligs))
		for el := range orphanEligs {
			eligs = append(eligs, el)
		}
		if err := s.repairConflictedEligibility(ctx, eligs); err != nil {
			return err
		}
		purgedAny = true
	}

	// Step 3: Scan Pebble 0x7C|0x02 (GroupCancel) and 0x7C|0x03 (BulkCancel) for CancelSeq > maxSeq.
	var purgeGroups []uint64
	low, up = metaSubtypeBounds(MetaSubtypeGroupCancel)
	if err := s.scanRange(low, up, func(k, v []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		gHash, err := DecodeGroupCancelKey(k)
		if err != nil {
			return err
		}
		seq, err := DecodeCancelVal(v)
		if err != nil {
			return err
		}
		if seq > maxSeq {
			purgeGroups = append(purgeGroups, gHash)
		}
		return nil
	}); err != nil {
		return err
	}

	var purgeBulks []uint64
	low, up = metaSubtypeBounds(MetaSubtypeBulkCancel)
	if err := s.scanRange(low, up, func(k, v []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		qID, err := DecodeBulkCancelKey(k)
		if err != nil {
			return err
		}
		seq, err := DecodeCancelVal(v)
		if err != nil {
			return err
		}
		if seq > maxSeq {
			purgeBulks = append(purgeBulks, qID)
		}
		return nil
	}); err != nil {
		return err
	}

	if len(purgeGroups) > 0 || len(purgeBulks) > 0 {
		if err := s.applyIndex(func(w IndexWriter) error {
			var gBuf [GroupCancelKeyLen]byte
			for _, gHash := range purgeGroups {
				if err := w.Delete(EncodeGroupCancelKey(&gBuf, gHash)); err != nil {
					return err
				}
			}
			var bBuf [BulkCancelKeyLen]byte
			for _, qID := range purgeBulks {
				if err := w.Delete(EncodeBulkCancelKey(&bBuf, qID)); err != nil {
					return err
				}
			}
			s.metaMu.Lock()
			for _, gHash := range purgeGroups {
				delete(s.groupCancels, gHash)
			}
			s.groupCancelCount.Store(int64(len(s.groupCancels)))
			for _, qID := range purgeBulks {
				delete(s.bulkCancels, qID)
			}
			var maxC uint64
			for _, seq := range s.groupCancels {
				if seq > maxC {
					maxC = seq
				}
			}
			for _, seq := range s.bulkCancels {
				if seq > maxC {
					maxC = seq
				}
			}
			s.maxCancelSeq = maxC
			s.recordDirtyApplyMetaLocked(s.storeMeta.AppliedWALSeq)
			s.metaMu.Unlock()
			return nil
		}); err != nil {
			return err
		}
		purgedAny = true
	}

	if purgedAny {
		s.metaMu.Lock()
		clear(s.scanHeadFloor)
		s.scanHeadGen++
		s.metaMu.Unlock()
		return s.FlushIndex(ctx)
	}
	return nil
}

// -----------------------------------------------------------------------------
// Internal Single-Cut Helpers
// -----------------------------------------------------------------------------

func (s *Store) effectiveDurableCutMetaLocked() uint64 {
	if s.inFlightCut != nil && s.inFlightCutSeq > s.durableCutSeq {
		return s.inFlightCutSeq
	}
	return s.durableCutSeq
}

func (s *Store) overlayGroupCancelCountMetaLocked() int {
	if !s.singleCutEnabled {
		return 0
	}
	var n int
	if s.activeCut != nil {
		n += len(s.activeCut.groupCancels)
	}
	if s.inFlightCut != nil {
		n += len(s.inFlightCut.groupCancels)
	}
	return n
}

func (s *Store) effectiveBulkCancelSeqMetaLocked(queueID uint64) uint64 {
	seq := s.bulkCancels[queueID]
	if !s.singleCutEnabled {
		return seq
	}
	if s.inFlightCut != nil {
		if v := s.inFlightCut.bulkCancels[queueID]; v > seq {
			seq = v
		}
	}
	if s.activeCut != nil {
		if v := s.activeCut.bulkCancels[queueID]; v > seq {
			seq = v
		}
	}
	return seq
}

func (s *Store) effectiveGroupCancelSeqMetaLocked(groupIDHash uint64) uint64 {
	seq := s.groupCancels[groupIDHash]
	if !s.singleCutEnabled {
		return seq
	}
	if s.inFlightCut != nil {
		if v := s.inFlightCut.groupCancels[groupIDHash]; v > seq {
			seq = v
		}
	}
	if s.activeCut != nil {
		if v := s.activeCut.groupCancels[groupIDHash]; v > seq {
			seq = v
		}
	}
	return seq
}

// isEffectiveCanceledMetaLocked checks Pebble-committed cancels PLUS uncommitted
// inFlightCut and activeCut cancels. Used for reads and new writes (never for GC/Relocate).
func (s *Store) isEffectiveCanceledMetaLocked(queueID, groupIDHash, enqueueSeq uint64, flags uint16) bool {
	if s.isCanceledMetaLocked(queueID, groupIDHash, enqueueSeq, flags) {
		return true
	}
	if !s.singleCutEnabled {
		return false
	}
	if s.inFlightCut != nil {
		if bulkSeq, ok := s.inFlightCut.bulkCancels[queueID]; ok && enqueueSeq <= bulkSeq {
			return true
		}
		if flags&queue.ItemFlagFinalize == 0 && groupIDHash != 0 {
			if grpSeq, ok := s.inFlightCut.groupCancels[groupIDHash]; ok && enqueueSeq <= grpSeq {
				return true
			}
		}
	}
	if s.activeCut != nil {
		if bulkSeq, ok := s.activeCut.bulkCancels[queueID]; ok && enqueueSeq <= bulkSeq {
			return true
		}
		if flags&queue.ItemFlagFinalize == 0 && groupIDHash != 0 {
			if grpSeq, ok := s.activeCut.groupCancels[groupIDHash]; ok && enqueueSeq <= grpSeq {
				return true
			}
		}
	}
	return false
}

func (s *Store) isEffectiveGroupCanceled(groupIDHash, enqueueSeq uint64, flags uint16) bool {
	if flags&queue.ItemFlagFinalize != 0 || groupIDHash == 0 {
		return false
	}
	if s.groupCancelCount.Load() == 0 && s.overlayGroupCancelCount.Load() == 0 {
		return false
	}
	s.metaMu.Lock()
	grpSeq := s.effectiveGroupCancelSeqMetaLocked(groupIDHash)
	s.metaMu.Unlock()
	return grpSeq > 0 && enqueueSeq <= grpSeq
}

// isBaseItemMaskedMetaLocked reports whether ek in the base layer (Pebble /
// pendingExact / flushingExact / bufferedItems) is hidden by activeCut or inFlightCut.
func (s *Store) isBaseItemMaskedMetaLocked(ek exactKey) bool {
	if !s.singleCutEnabled {
		return false
	}
	if s.activeCut != nil {
		if _, del := s.activeCut.deletes[ek]; del {
			return true
		}
		if _, rw := s.activeCut.rewrites[ek]; rw {
			return true
		}
	}
	if s.inFlightCut != nil {
		if _, del := s.inFlightCut.deletes[ek]; del {
			return true
		}
		if _, rw := s.inFlightCut.rewrites[ek]; rw {
			return true
		}
	}
	return false
}

func (s *Store) isBaseItemMasked(ek exactKey) bool {
	s.metaMu.Lock()
	masked := s.isBaseItemMaskedMetaLocked(ek)
	s.metaMu.Unlock()
	return masked
}

// isInFlightItemMaskedMetaLocked reports whether ek in inFlightCut.rewrites is
// hidden by activeCut.
func (s *Store) isInFlightItemMaskedMetaLocked(ek exactKey) bool {
	if !s.singleCutEnabled || s.activeCut == nil {
		return false
	}
	if _, del := s.activeCut.deletes[ek]; del {
		return true
	}
	if _, rw := s.activeCut.rewrites[ek]; rw {
		return true
	}
	return false
}

func (s *Store) cutRewriteSegCountMetaLocked(segID uint64) int {
	if !s.singleCutEnabled || segID == 0 {
		return 0
	}
	var n int
	if s.activeCut != nil {
		n += s.activeCut.segRefs[segID]
	}
	if s.inFlightCut != nil {
		n += s.inFlightCut.segRefs[segID]
	}
	return n
}

func (s *Store) hasOrderCollisionWithOverlayMetaLocked(queueID uint64, atMS int64, itemKey queue.ItemKey, enqueueSeq uint64) bool {
	okKey := orderKey{queueID: queueID, atMS: atMS, itemKey: itemKey}
	if s.activeCut != nil {
		if s.activeCut.deleteOrderKeys[okKey] > 0 {
			return true
		}
		if qMap := s.activeCut.rewriteByQueue[queueID]; qMap != nil {
			if rw, exists := qMap[okKey]; exists && rw.EnqueueSeq <= enqueueSeq {
				return true
			}
		}
	}
	if s.inFlightCut != nil {
		if s.inFlightCut.deleteOrderKeys[okKey] > 0 {
			return true
		}
		if qMap := s.inFlightCut.rewriteByQueue[queueID]; qMap != nil {
			if _, exists := qMap[okKey]; exists {
				return true
			}
		}
	}
	return false
}

func (s *Store) hasOverlayCancelsMetaLocked() bool {
	if !s.singleCutEnabled {
		return false
	}
	if s.activeCut != nil && (len(s.activeCut.groupCancels) > 0 || len(s.activeCut.bulkCancels) > 0) {
		return true
	}
	if s.inFlightCut != nil && (len(s.inFlightCut.groupCancels) > 0 || len(s.inFlightCut.bulkCancels) > 0) {
		return true
	}
	return false
}

func (s *Store) hasInMemoryOrderCollisionMetaLocked(queueID uint64, atMS int64, itemKey queue.ItemKey, enqueueSeq, effCut uint64) bool {
	if s.hasOrderCollisionWithOverlayMetaLocked(queueID, atMS, itemKey, enqueueSeq) {
		return true
	}
	okKey := orderKey{queueID: queueID, atMS: atMS, itemKey: itemKey}
	checkMap := func(byQ map[uint64]map[orderKey]*ColdItem) bool {
		qMap := byQ[queueID]
		if qMap == nil {
			return false
		}
		it, exists := qMap[okKey]
		if !exists || it == nil {
			return false
		}
		if s.isCanceledMetaLocked(it.QueueID, it.GroupIDHash, it.EnqueueSeq, it.Flags) {
			return false
		}
		return it.EnqueueSeq <= effCut || it.EnqueueSeq != enqueueSeq || s.isEffectiveCanceledMetaLocked(it.QueueID, it.GroupIDHash, it.EnqueueSeq, it.Flags)
	}
	return checkMap(s.bufferedByQueue) || checkMap(s.pendingByQueue) || checkMap(s.flushingByQueue)
}

func (s *Store) checkDeferWriteMetaLocked(e SpillEntry) (mustDefer bool, needPebbleCheck bool, effCut uint64) {
	effCut = s.effectiveDurableCutMetaLocked()
	// Subtlety #3 (QueueV2SingleCut.tla): fail closed for all pre-cut rows
	// (e.EnqueueSeq <= effCut) UNLESS caller explicitly proves the item was
	// unmodified since appliedCutSeq via e.MutSeq > 0 && e.MutSeq <= s.appliedCutSeq.
	if e.EnqueueSeq <= effCut && !(e.MutSeq > 0 && e.MutSeq <= s.appliedCutSeq) {
		return true, false, effCut
	}
	if s.hasInMemoryOrderCollisionMetaLocked(e.QueueID, e.AtMS, e.ItemKey, e.EnqueueSeq, effCut) {
		return true, false, effCut
	}
	// Always probe Pebble on bloom hit under Single-Cut (even when effCut == 0)
	// so colliding writes route straight into activeCut.rewrites instead of pendingExact.
	if s.bloom.Load().MayContain(e.QueueID, e.ItemKey) {
		return false, true, effCut
	}
	return false, false, effCut
}

type orderDelProbe struct {
	key       orderKey
	seq       uint64
	extraSeqs []uint64
}

func (p orderDelProbe) matches(enqSeq uint64) bool {
	if enqSeq == p.seq {
		return true
	}
	for _, s := range p.extraSeqs {
		if enqSeq == s {
			return true
		}
	}
	return false
}

// snapshotOverlayDeletesForElig returns exact-EnqueueSeq deferred delete probes
// grouped by orderKey for a single (AtMS, QueueID) bucket in O(bucket_deletes)
// without scanning all layers.
func (s *Store) snapshotOverlayDeletesForElig(el eligKey) []orderDelProbe {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if !s.singleCutEnabled {
		return nil
	}
	var activeMap, inFlightMap map[exactKey]DeferredDelete
	if s.activeCut != nil {
		activeMap = s.activeCut.deletesByElig[el]
	}
	if s.inFlightCut != nil {
		inFlightMap = s.inFlightCut.deletesByElig[el]
	}
	total := len(activeMap) + len(inFlightMap)
	if total == 0 {
		return nil
	}
	if total == 1 {
		for _, d := range activeMap {
			return []orderDelProbe{{key: orderKey{queueID: d.QueueID, atMS: d.AtMS, itemKey: d.ItemKey}, seq: d.EnqueueSeq}}
		}
		for _, d := range inFlightMap {
			return []orderDelProbe{{key: orderKey{queueID: d.QueueID, atMS: d.AtMS, itemKey: d.ItemKey}, seq: d.EnqueueSeq}}
		}
	}
	idxByKey := make(map[orderKey]int, total)
	out := make([]orderDelProbe, 0, total)
	add := func(d DeferredDelete) {
		okKey := orderKey{queueID: d.QueueID, atMS: d.AtMS, itemKey: d.ItemKey}
		if idx, exists := idxByKey[okKey]; !exists {
			idxByKey[okKey] = len(out)
			out = append(out, orderDelProbe{key: okKey, seq: d.EnqueueSeq})
		} else if !out[idx].matches(d.EnqueueSeq) {
			out[idx].extraSeqs = append(out[idx].extraSeqs, d.EnqueueSeq)
		}
	}
	for _, d := range inFlightMap {
		add(d)
	}
	for _, d := range activeMap {
		add(d)
	}
	return out
}

// lookupOverlayRewriteMetaLocked resolves ek across activeCut.rewrites and
// inFlightCut.rewrites when a post-Pebble check sees ek masked in the base layer.
func (s *Store) lookupOverlayRewriteMetaLocked(ek exactKey, filterCancels bool) (ColdItem, bool) {
	if !s.singleCutEnabled {
		return ColdItem{}, false
	}
	if s.activeCut != nil {
		if it, ok := s.activeCut.rewrites[ek]; ok {
			if filterCancels && s.isEffectiveCanceledMetaLocked(it.QueueID, it.GroupIDHash, it.EnqueueSeq, it.Flags) {
				return ColdItem{}, false
			}
			return *it, true
		}
		if _, del := s.activeCut.deletes[ek]; del {
			return ColdItem{}, false
		}
	}
	if s.inFlightCut != nil {
		if it, ok := s.inFlightCut.rewrites[ek]; ok {
			if filterCancels && s.isEffectiveCanceledMetaLocked(it.QueueID, it.GroupIDHash, it.EnqueueSeq, it.Flags) {
				return ColdItem{}, false
			}
			return *it, true
		}
	}
	return ColdItem{}, false
}

// hasPebbleOrderCollision checks Pebble's 0x79 order index off metaMu (under writeMu)
// for ANY row at (queueID, atMS, itemKey) that is not yet durably canceled in Pebble 0x7C
// (covering both pre-cut rows <= effCut and post-cut rows canceled only in the overlay).
func (s *Store) hasPebbleOrderCollision(queueID uint64, atMS int64, itemKey queue.ItemKey) (bool, error) {
	var oBuf [OrderKeyLen]byte
	raw, ok, err := s.index.Get(EncodeOrderKey(&oBuf, queueID, atMS, itemKey))
	if err != nil || !ok {
		return false, err
	}
	ov, err := DecodeOrderVal(raw)
	if err != nil {
		return false, err
	}
	s.metaMu.Lock()
	collides := ov.EnqueueSeq > 0 &&
		!s.isCanceledMetaLocked(queueID, ov.GroupIDHash, ov.EnqueueSeq, ov.Flags)
	s.metaMu.Unlock()
	return collides, nil
}

// appendActiveCutRewriteWriteLocked appends a deferred Single-Cut rewrite directly
// to coldlog and publishes it into activeCut.rewrites with its real PayloadRef.
// Caller holds s.writeMu.
func (s *Store) appendActiveCutRewriteWriteLocked(e SpillEntry) (ColdItem, error) {
	logicalBytes := int64(len(e.Payload))
	if logicalBytes == 0 && e.EncodedLen > 0 {
		logicalBytes = int64(e.EncodedLen)
	}
	class, kind, _ := s.classifyAndAccountWriteLocked(&e)

	var metaBuf [RecordMetaLen]byte
	recMeta := EncodeRecordMeta(&metaBuf, e.QueueID, e.ItemKey, e.EnqueueSeq)
	ref, err := s.coldlog.Append(kind, e.WALSeq, 0, recMeta, e.Payload)
	if err != nil {
		if logicalBytes > 0 {
			s.metaMu.Lock()
			s.decBacklogMetaLocked(e.QueueID, uint32(logicalBytes))
			s.metaMu.Unlock()
		}
		return ColdItem{}, err
	}
	encLen := e.EncodedLen
	if encLen == 0 {
		encLen = uint32(len(e.Payload))
	}
	item := ColdItem{
		QueueID:     e.QueueID,
		AtMS:        e.AtMS,
		ItemKey:     e.ItemKey,
		EnqueueSeq:  e.EnqueueSeq,
		WALSeq:      e.WALSeq,
		Attempt:     e.Attempt,
		Flags:       e.Flags,
		EncodedLen:  encLen,
		GroupIDHash: e.GroupIDHash,
		Ref:         ref,
	}

	s.metaMu.Lock()
	if s.closed {
		if logicalBytes > 0 {
			s.decBacklogMetaLocked(e.QueueID, uint32(logicalBytes))
		}
		s.metaMu.Unlock()
		return ColdItem{}, ErrClosed
	}
	if s.isEffectiveCanceledMetaLocked(item.QueueID, item.GroupIDHash, item.EnqueueSeq, item.Flags) {
		if logicalBytes > 0 {
			s.decBacklogMetaLocked(e.QueueID, uint32(logicalBytes))
		}
		s.metaMu.Unlock()
		return ColdItem{}, nil
	}
	s.insertActiveCutRewriteMetaLocked(kind, item, true)
	s.metaMu.Unlock()

	pLen := uint64(len(e.Payload))
	switch class {
	case streamClassImmediate:
		s.statsImmediateSpillBytes.Add(pLen)
	case streamClassFuture:
		s.statsFutureSpillBytes.Add(pLen)
	case streamClassHeavy:
		s.statsHeavySpillBytes.Add(pLen)
	}
	return item, nil
}

// insertActiveCutRewriteMetaLocked inserts it into activeCut.rewrites.
// When countManifest is true, increments segment manifest LiveCount/LiveBytes
// (unless replacing an identical PayloadRef); when false (for example moving an
// already-manifest-accounted entry out of pendingExact), preserves existing manifest counts.
func (s *Store) insertActiveCutRewriteMetaLocked(kind coldlog.StreamKind, it ColdItem, countManifest bool) {
	if s.activeCut == nil {
		s.activeCut = newSingleCutLayer()
	}
	for w := range s.relocWatchers {
		if it.Ref.SegmentID != 0 {
			w.sharedDstSegs[it.Ref.SegmentID] = struct{}{}
		}
	}
	prev, hadPrev := s.activeCut.addRewrite(it)
	sameRefReplay := false
	if hadPrev && prev != nil {
		if prev.Ref == it.Ref {
			sameRefReplay = true
			if countManifest {
				// classifyAndAccountWriteLocked added it.EncodedLen; undo duplicate add.
				s.decBacklogMetaLocked(it.QueueID, it.EncodedLen)
			}
		} else {
			s.dropCopyMetaLocked(prev)
		}
	}
	s.addBloomMetaLocked(it.QueueID, it.ItemKey)
	s.rewindScanHeadFloorMetaLocked(it.QueueID, it.AtMS, it.ItemKey)
	if it.Ref.SegmentID != 0 && it.Ref.SegmentID >= s.storeMeta.NextSegID {
		s.storeMeta.NextSegID = it.Ref.SegmentID + 1
	}
	if countManifest && !sameRefReplay {
		s.recordManifestAddMetaLocked(kind, it)
		s.addSegFiltersMetaLocked(it.Ref.SegmentID, it.QueueID, it.GroupIDHash, it.Flags)
	}
}

// deleteDeferredItemMetaLocked handles DeleteItemWithWALSeq in Single-Cut mode.
// Returns true if the delete was completely handled in memory (zero Pebble I/O);
// returns false if the caller should proceed with normal direct deletion.
// Caller holds s.metaMu.
func (s *Store) deleteDeferredItemMetaLocked(queueID uint64, atMS int64, itemKey queue.ItemKey, enqueueSeq, walSeq uint64) bool {
	if !s.singleCutEnabled {
		return false
	}
	if s.activeCut == nil {
		s.activeCut = newSingleCutLayer()
	}
	ek := exactKey{queueID: queueID, itemKey: itemKey, enqueueSeq: enqueueSeq}
	effCut := s.effectiveDurableCutMetaLocked()
	inFlightRW := s.inFlightCut != nil && s.inFlightCut.rewrites[ek] != nil

	if enqueueSeq <= effCut || inFlightRW {
		// Pre-cut or in-flight-cut row: NEVER touch Pebble or pre-cut manifests.
		if prev, removed := s.activeCut.removeRewrite(ek); removed && prev != nil {
			s.dropCopyMetaLocked(prev)
			s.bloomDeletes.Add(1)
		}
		// Record deferred delete (preserving original pre-cut AtMS if ek was
		// already present in activeCut.deletes from an earlier rewrite).
		s.activeCut.addDelete(DeferredDelete{
			QueueID:    queueID,
			AtMS:       atMS,
			ItemKey:    itemKey,
			EnqueueSeq: enqueueSeq,
		})
		// Only pin genuine caller-supplied WALSeq (GroupLSN); never fall back
		// to PartitionSeq (enqueueSeq) or stale StoreMeta.AppliedWALSeq.
		s.activeCut.recordWALPin(walSeq)
		return true
	}

	// Post-cut row (enqueueSeq > effCut): only handled here if it was held in
	// activeCut.rewrites due to a 4-way HasOrderCollision.
	if prev, removed := s.activeCut.removeRewrite(ek); removed && prev != nil {
		s.dropCopyMetaLocked(prev)
		s.bloomDeletes.Add(1)
		return true
	}
	return false
}

func (s *Store) removePendingExactMetaLocked(ek exactKey, it *ColdItem) {
	s.dropCopyMetaLocked(it)
	delete(s.pendingExact, ek)
	delByGroup(s.pendingByGroup, it.GroupIDHash, it.Flags, ek)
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
	if qMap, ok := s.pendingByQueue[ek.queueID]; ok {
		storedOK := orderKey{queueID: ek.queueID, atMS: it.AtMS, itemKey: ek.itemKey}
		if cur, found := qMap[storedOK]; found && cur.EnqueueSeq == ek.enqueueSeq {
			delete(qMap, storedOK)
		}
		if len(qMap) == 0 {
			delete(s.pendingByQueue, ek.queueID)
		}
	}
}
