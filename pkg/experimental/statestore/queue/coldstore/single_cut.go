package coldstore

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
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

// DeferredCancelEntry records an uncheckpointed BulkCancel (ID=QueueID)
// watermark waiting for the next checkpoint cut.
type DeferredCancelEntry struct {
	ID        uint64
	CancelSeq uint64
}

// DeferredGroupCancelEntry records an uncheckpointed exact 16-byte GroupID
// cancel waiting for CommitCheckpointCut to sweep [0x78 | GroupID] in Pebble.
type DeferredGroupCancelEntry struct {
	GroupID   [16]byte
	CancelSeq uint64
}

// CheckpointCut is the serializable cold-index delta captured at Phase 1 of
// Partition.Checkpoint, embedded into checkpoint.bin (Phase 2b), and committed
// atomically to Pebble together with 0x7C|0x08 (AppliedCutSeq, AppliedCutGen) (Phase 2c).
type CheckpointCut struct {
	CutSeq              uint64
	CutGen              uint64
	Deletes             []DeferredDelete
	Rewrites            []ColdItem
	GroupCancels        []DeferredGroupCancelEntry
	BulkCancels         []DeferredCancelEntry
	WindowedBulkCancels []WindowedBulkCancel
}

// singleCutLayer holds one generation of volatile Single-Cut overlay mutations
// (either activeCut for post-capture mutations or inFlightCut frozen at Phase 1).
// All fields are guarded by Store.metaMu.
type singleCutLayer struct {
	deletes             map[exactKey]DeferredDelete
	deletesByQueue      map[uint64]map[exactKey]struct{}
	deletesByElig       map[eligKey]map[exactKey]DeferredDelete
	deleteOrderKeys     map[orderKey]int
	rewrites            map[exactKey]*ColdItem
	rewriteByQueue      map[uint64]map[orderKey]*ColdItem
	rewriteByGroup      map[[16]byte]map[exactKey]struct{}
	rewriteByItem       map[queue.ItemKey]map[exactKey]struct{}
	rewriteCountByQ     map[uint64]int
	groupCancels        map[[16]byte]uint64
	bulkCancels         map[uint64]uint64
	windowedBulkCancels map[uint64][]WindowedBulkCancel
	windowedBulkCount   int
	segRefs             map[uint64]int
	minWALSeq           uint64
	// snapDone is non-nil while BeginCheckpointCut is snapshotting this frozen
	// layer off metaMu. Any caller mutating inFlightCut's maps waits on it.
	snapDone chan struct{}
}

func newSingleCutLayer() *singleCutLayer {
	return &singleCutLayer{}
}

func (l *singleCutLayer) size() int {
	if l == nil {
		return 0
	}
	return len(l.deletes) + len(l.rewrites) + len(l.groupCancels) + len(l.bulkCancels) + l.windowedBulkCount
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
		l.rewriteByGroup = make(map[[16]byte]map[exactKey]struct{})
	}
	if l.rewriteByItem == nil {
		l.rewriteByItem = make(map[queue.ItemKey]map[exactKey]struct{})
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
	addByGroup(l.rewriteByGroup, cp.GroupID, ek)
	addByItem(l.rewriteByItem, cp.ItemKey, ek)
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
	delByGroup(l.rewriteByGroup, prev.GroupID, ek)
	delByItem(l.rewriteByItem, prev.ItemKey, ek)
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

func (l *singleCutLayer) addGroupCancel(groupID [16]byte, maxCancelSeq uint64) bool {
	if groupID == ([16]byte{}) || maxCancelSeq <= l.groupCancels[groupID] {
		return false
	}
	if l.groupCancels == nil {
		l.groupCancels = make(map[[16]byte]uint64)
	}
	l.groupCancels[groupID] = maxCancelSeq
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

func (l *singleCutLayer) addWindowedBulkCancel(w WindowedBulkCancel) bool {
	if w.QueueID == 0 || w.CancelSeq == 0 {
		return false
	}
	if l.windowedBulkCancels == nil {
		l.windowedBulkCancels = make(map[uint64][]WindowedBulkCancel)
	}
	for _, existing := range l.windowedBulkCancels[w.QueueID] {
		if existing == w {
			return false
		}
	}
	l.windowedBulkCancels[w.QueueID] = append(l.windowedBulkCancels[w.QueueID], w)
	l.windowedBulkCount++
	return true
}

func (l *singleCutLayer) matchesWindowedBulkCancel(queueID uint64, groupID [16]byte, enqueueSeq uint64, flags uint16) bool {
	if l == nil || l.windowedBulkCount == 0 {
		return false
	}
	for _, w := range l.windowedBulkCancels[queueID] {
		if w.Matches(groupID, enqueueSeq, flags) {
			return true
		}
	}
	return false
}

func (l *singleCutLayer) pruneRewritesForGroupCancel(groupID [16]byte, maxCancelSeq uint64) []*ColdItem {
	if l == nil || len(l.rewriteByGroup) == 0 {
		return nil
	}
	gSet := l.rewriteByGroup[groupID]
	if len(gSet) == 0 {
		return nil
	}
	var toDrop []exactKey
	for ek := range gSet {
		it := l.rewrites[ek]
		if it != nil && it.Flags&queue.ItemFlagFinalize == 0 && it.GroupID == groupID && it.EnqueueSeq <= maxCancelSeq {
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

func (l *singleCutLayer) pruneRewritesForWindowedBulkCancel(w WindowedBulkCancel) []*ColdItem {
	if l == nil || l.rewriteCountByQ[w.QueueID] == 0 {
		return nil
	}
	var toDrop []exactKey
	qMap := l.rewriteByQueue[w.QueueID]
	if l.rewriteCountByQ[w.QueueID] > len(qMap) {
		for ek, it := range l.rewrites {
			if it.QueueID == w.QueueID && w.Matches(it.GroupID, it.EnqueueSeq, it.Flags) {
				toDrop = append(toDrop, ek)
			}
		}
	} else {
		for _, it := range qMap {
			if w.Matches(it.GroupID, it.EnqueueSeq, it.Flags) {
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
		cut.GroupCancels = make([]DeferredGroupCancelEntry, 0, len(l.groupCancels))
		for gid, seq := range l.groupCancels {
			cut.GroupCancels = append(cut.GroupCancels, DeferredGroupCancelEntry{GroupID: gid, CancelSeq: seq})
		}
		slices.SortFunc(cut.GroupCancels, func(a, b DeferredGroupCancelEntry) int {
			return bytes.Compare(a.GroupID[:], b.GroupID[:])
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
	if l.windowedBulkCount > 0 {
		cut.WindowedBulkCancels = make([]WindowedBulkCancel, 0, l.windowedBulkCount)
		for _, rules := range l.windowedBulkCancels {
			cut.WindowedBulkCancels = append(cut.WindowedBulkCancels, rules...)
		}
		slices.SortFunc(cut.WindowedBulkCancels, func(a, b WindowedBulkCancel) int {
			if c := cmp.Compare(a.QueueID, b.QueueID); c != 0 {
				return c
			}
			if c := cmp.Compare(a.CancelSeq, b.CancelSeq); c != 0 {
				return c
			}
			if c := cmp.Compare(a.StartMS, b.StartMS); c != 0 {
				return c
			}
			return cmp.Compare(a.EndMS, b.EndMS)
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
	for !s.closed && s.singleCutEnabled && s.inFlightCut != nil && s.inFlightCut.snapDone != nil {
		done := s.inFlightCut.snapDone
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

// cutApplyChunkSize bounds the number of deferred deletes or 0x78 group-cancel
// rows processed inside a single Pebble IndexBackend.Apply batch during
// CommitCheckpointCut. Bounding each batch to <= 512 rows releases pebblepool's
// per-partition applyMu (and incMu.RLock) every few milliseconds so concurrent
// post-checkpoint cold acks (DeleteItemWithWALSeq) and QueueGroup's applyLoop
// are never stalled behind large cuts or 500k-job CancelGroup sweeps.
// Small cuts (<= 512 deletes AND <= 512 scanned 0x78 rows) bypass chunking and
// execute in a single atomic Apply batch.
const cutApplyChunkSize = 512

// nextKeyBytes returns the immediate lexicographical successor of k (k || 0x00).
// For fixed-length 49-byte 0x78 keys under bytes.Compare, k || 0x00 is strictly
// greater than k, strictly less than every 49-byte key greater than k, preserves
// the 17-byte FamilyGroup+GroupID bloom prefix, and cannot overflow all-0xFF keys.
func nextKeyBytes(k []byte) []byte {
	out := make([]byte, len(k)+1)
	copy(out, k)
	return out
}

// BeginCheckpointCut freezes activeCut into inFlightCut at cutSeq and opens a fresh
// activeCut for post-capture mutations. Returns a deep snapshot for checkpoint.bin.
// Production state guard (matching QueueV2SingleCut.tla BeginCheckpoint): if an
// uncommitted inFlightCut is already pinned, returns ErrCheckpointCutInFlight so a
// prior cut can NEVER be silently overwritten on live retry.
func (s *Store) BeginCheckpointCut(cutSeq uint64) (CheckpointCut, error) {
	s.writeMu.Lock()
	s.metaMu.Lock()
	if s.closed {
		s.metaMu.Unlock()
		s.writeMu.Unlock()
		return CheckpointCut{}, ErrClosed
	}
	if !s.singleCutEnabled {
		s.metaMu.Unlock()
		s.writeMu.Unlock()
		return CheckpointCut{CutSeq: cutSeq}, nil
	}
	if s.inFlightCut != nil || s.cutCommitActive {
		s.metaMu.Unlock()
		s.writeMu.Unlock()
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
	snapDone := make(chan struct{})
	frozen.snapDone = snapDone
	s.inFlightCut = frozen
	s.inFlightCutSeq = cutSeq
	s.inFlightCutGen = cutGen
	s.activeCut = newSingleCutLayer()
	s.overlayGroupCancelCount.Store(int64(s.overlayGroupCancelCountMetaLocked()))
	s.opWG.Add(1)
	s.metaMu.Unlock()
	s.writeMu.Unlock()
	defer func() {
		s.metaMu.Lock()
		frozen.snapDone = nil
		s.metaMu.Unlock()
		close(snapDone)
		s.opWG.Done()
	}()
	// frozen is detached from activeCut and snapDone blocks any inFlightCut map
	// mutators (CommitCheckpointCut / DeleteDirectForRestore) until snapshot
	// finishes, so copying and sorting large cut slices runs off writeMu/metaMu.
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
	for gid, seq := range inFlight.groupCancels {
		merged.addGroupCancel(gid, seq)
	}
	for gid, seq := range active.groupCancels {
		merged.addGroupCancel(gid, seq)
	}
	for id, seq := range inFlight.bulkCancels {
		merged.addBulkCancel(id, seq)
	}
	for id, seq := range active.bulkCancels {
		merged.addBulkCancel(id, seq)
	}
	for _, rules := range inFlight.windowedBulkCancels {
		for _, w := range rules {
			merged.addWindowedBulkCancel(w)
		}
	}
	for _, rules := range active.windowedBulkCancels {
		for _, w := range rules {
			merged.addWindowedBulkCancel(w)
		}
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
		if active.matchesWindowedBulkCancel(rw.QueueID, rw.GroupID, rw.EnqueueSeq, rw.Flags) {
			s.dropCopyMetaLocked(rw)
			continue
		}
		if rw.GroupID != ([16]byte{}) && rw.Flags&queue.ItemFlagFinalize == 0 {
			if grpSeq, ok := active.groupCancels[rw.GroupID]; ok && rw.EnqueueSeq <= grpSeq {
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
	s.refreshWindowedBulkCancelCountMetaLocked()
}

type cutDeletedDBRow struct {
	queueID     uint64
	encodedLen  uint32
	segID       uint64
	decDBCounts bool
}

type cutRewriteDBPlan struct {
	item                 ColdItem
	netNewDB             bool
	overwritePrevQueueID uint64
	hadOverwrite         bool
	addManifestBacklog   bool
	segInfo              coldlog.SegmentInfo
	hasSegInfo           bool
}

type cutEligUpdate struct {
	key    eligKey
	del    bool
	count  uint32
	minSeq uint64
	maxSeq uint64
}

// cutDeleteAccumulator collects Pebble index deletions (0x78, 0x79, 0x7B),
// eligibility decrements (0x7A), and manifest/counter accounting rows for a
// CommitCheckpointCut batch (shared across Phase 1 delete chunks, Phase 2
// group-cancel chunks, and Phase 3 final commit so logic never drifts).
type cutDeleteAccumulator struct {
	deletedExact      map[exactKey]struct{}
	deletedPhysExact  map[itemSeqKey]struct{}
	deletedOrder      map[orderKey]struct{}
	exactDelList      []itemSeqKey
	groupDelList      []groupKey
	orderDelList      []orderKey
	delDBRows         []cutDeletedDBRow
	deletedGroupExact []exactKey
	eligDec           map[eligKey]uint32
	bloomDelCount     uint64
}

func newCutDeleteAccumulator(capHint int) cutDeleteAccumulator {
	return cutDeleteAccumulator{
		deletedExact:     make(map[exactKey]struct{}, capHint),
		deletedPhysExact: make(map[itemSeqKey]struct{}, capHint),
		deletedOrder:     make(map[orderKey]struct{}, capHint),
		exactDelList:     make([]itemSeqKey, 0, capHint),
		groupDelList:     make([]groupKey, 0, capHint),
		orderDelList:     make([]orderKey, 0, capHint),
		delDBRows:        make([]cutDeletedDBRow, 0, capHint),
		eligDec:          make(map[eligKey]uint32),
	}
}

func (a *cutDeleteAccumulator) hasDeletes() bool {
	return len(a.orderDelList) > 0 || len(a.groupDelList) > 0 || len(a.exactDelList) > 0
}

// collectDeletesIterThreshold is the minimum delete slice length at which
// collectDeletes switches from per-item IndexBackend.Get point lookups to two
// sorted-key forward IndexIter (SeekGE) passes over 0x7B and 0x79.
const collectDeletesIterThreshold = 8

type orderDeleteCand struct {
	key        orderKey
	enqueueSeq uint64
}

func (a *cutDeleteAccumulator) recordExactHit(d DeferredDelete, isk itemSeqKey, ev ExactItemValue) (int64, bool) {
	if ev.QueueID != d.QueueID {
		return 0, false
	}
	a.deletedPhysExact[isk] = struct{}{}
	a.exactDelList = append(a.exactDelList, isk)
	if ev.GroupID != ([16]byte{}) {
		a.groupDelList = append(a.groupDelList, groupKey{
			groupID:    ev.GroupID,
			queueID:    d.QueueID,
			itemKey:    d.ItemKey,
			enqueueSeq: d.EnqueueSeq,
		})
	}
	// Always use the CURRENT Pebble ev.Ref.SegmentID so concurrent
	// RelocateSegment moves decrement the new destination segment.
	a.delDBRows = append(a.delDBRows, cutDeletedDBRow{
		queueID:     d.QueueID,
		encodedLen:  ev.EncodedLen,
		segID:       ev.Ref.SegmentID,
		decDBCounts: true,
	})
	a.bloomDelCount++
	if ev.AtMS != d.AtMS {
		return ev.AtMS, true
	}
	return 0, false
}

func (a *cutDeleteAccumulator) recordOrderHit(okKey orderKey, ov OrderValue, enqueueSeq uint64) {
	if ov.EnqueueSeq != enqueueSeq {
		return
	}
	a.deletedOrder[okKey] = struct{}{}
	a.orderDelList = append(a.orderDelList, okKey)
	a.eligDec[eligKey{atMS: okKey.atMS, queueID: okKey.queueID}]++
}

func (a *cutDeleteAccumulator) collectDeletes(s *Store, deletes []DeferredDelete) error {
	if len(deletes) < collectDeletesIterThreshold {
		return a.collectDeletesPointGet(s, deletes)
	}
	return a.collectDeletesSortedIter(s, deletes)
}

func (a *cutDeleteAccumulator) collectDeletesPointGet(s *Store, deletes []DeferredDelete) error {
	var (
		xKeyBuf [ExactItemKeyLen]byte
		oKeyBuf [OrderKeyLen]byte
	)
	for _, d := range deletes {
		ek := exactKey{queueID: d.QueueID, itemKey: d.ItemKey, enqueueSeq: d.EnqueueSeq}
		if _, seen := a.deletedExact[ek]; seen {
			continue
		}
		a.deletedExact[ek] = struct{}{}

		isk := itemSeqKey{itemKey: d.ItemKey, enqueueSeq: d.EnqueueSeq}
		var candAtBuf [2]int64
		candAt := candAtBuf[:0]
		candAt = append(candAt, d.AtMS)

		if _, physSeen := a.deletedPhysExact[isk]; !physSeen {
			rawX, okX, gerr := s.index.Get(EncodeExactItemKey(&xKeyBuf, d.ItemKey, d.EnqueueSeq))
			if gerr != nil {
				return gerr
			}
			if okX {
				ev, derr := DecodeExactItemVal(rawX)
				if derr != nil {
					return derr
				}
				if extraAtMS, hasExtra := a.recordExactHit(d, isk, ev); hasExtra {
					candAt = append(candAt, extraAtMS)
				}
			}
		}

		for _, cAtMS := range candAt {
			okKey := orderKey{queueID: d.QueueID, atMS: cAtMS, itemKey: d.ItemKey}
			if _, seen := a.deletedOrder[okKey]; seen {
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
			a.recordOrderHit(okKey, ov, d.EnqueueSeq)
		}
	}
	return nil
}

func (a *cutDeleteAccumulator) collectDeletesSortedIter(s *Store, deletes []DeferredDelete) error {
	exactLookups := make([]DeferredDelete, 0, len(deletes))
	orderCands := make([]orderDeleteCand, 0, len(deletes))

	for _, d := range deletes {
		ek := exactKey{queueID: d.QueueID, itemKey: d.ItemKey, enqueueSeq: d.EnqueueSeq}
		if _, seen := a.deletedExact[ek]; seen {
			continue
		}
		a.deletedExact[ek] = struct{}{}

		okKey := orderKey{queueID: d.QueueID, atMS: d.AtMS, itemKey: d.ItemKey}
		if _, seen := a.deletedOrder[okKey]; !seen {
			orderCands = append(orderCands, orderDeleteCand{key: okKey, enqueueSeq: d.EnqueueSeq})
		}

		isk := itemSeqKey{itemKey: d.ItemKey, enqueueSeq: d.EnqueueSeq}
		if _, physSeen := a.deletedPhysExact[isk]; !physSeen {
			exactLookups = append(exactLookups, d)
		}
	}

	if len(exactLookups) > 0 {
		slices.SortFunc(exactLookups, func(x, y DeferredDelete) int {
			if c := bytes.Compare(x.ItemKey[:], y.ItemKey[:]); c != 0 {
				return c
			}
			if c := cmp.Compare(x.EnqueueSeq, y.EnqueueSeq); c != 0 {
				return c
			}
			return cmp.Compare(x.QueueID, y.QueueID)
		})
		if err := a.collectExactIter(s, exactLookups, &orderCands); err != nil {
			return err
		}
	}

	if len(orderCands) > 0 {
		slices.SortFunc(orderCands, func(x, y orderDeleteCand) int {
			if c := cmp.Compare(x.key.queueID, y.key.queueID); c != 0 {
				return c
			}
			if c := cmp.Compare(x.key.atMS, y.key.atMS); c != 0 {
				return c
			}
			if c := bytes.Compare(x.key.itemKey[:], y.key.itemKey[:]); c != 0 {
				return c
			}
			return cmp.Compare(x.enqueueSeq, y.enqueueSeq)
		})
		if err := a.collectOrderIter(s, orderCands); err != nil {
			return err
		}
	}
	return nil
}

func (a *cutDeleteAccumulator) collectExactIter(s *Store, exactLookups []DeferredDelete, orderCands *[]orderDeleteCand) error {
	var (
		firstBuf [ExactItemKeyLen]byte
		lastBuf  [ExactItemKeyLen]byte
		xKeyBuf  [ExactItemKeyLen]byte
	)
	firstKey := EncodeExactItemKey(&firstBuf, exactLookups[0].ItemKey, exactLookups[0].EnqueueSeq)
	last := exactLookups[len(exactLookups)-1]
	lastKey := EncodeExactItemKey(&lastBuf, last.ItemKey, last.EnqueueSeq)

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
	for _, d := range exactLookups {
		isk := itemSeqKey{itemKey: d.ItemKey, enqueueSeq: d.EnqueueSeq}
		if _, physSeen := a.deletedPhysExact[isk]; physSeen {
			continue
		}
		target := EncodeExactItemKey(&xKeyBuf, d.ItemKey, d.EnqueueSeq)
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
		if extraAtMS, hasExtra := a.recordExactHit(d, isk, curEV); hasExtra {
			okKey := orderKey{queueID: d.QueueID, atMS: extraAtMS, itemKey: d.ItemKey}
			if _, seen := a.deletedOrder[okKey]; !seen {
				*orderCands = append(*orderCands, orderDeleteCand{key: okKey, enqueueSeq: d.EnqueueSeq})
			}
		}
	}

	ierr := iter.Error()
	closed = true
	cerr := iter.Close()
	if ierr != nil {
		return ierr
	}
	return cerr
}

func (a *cutDeleteAccumulator) collectOrderIter(s *Store, orderCands []orderDeleteCand) error {
	var (
		firstBuf [OrderKeyLen]byte
		lastBuf  [OrderKeyLen]byte
		oKeyBuf  [OrderKeyLen]byte
	)
	firstKey := EncodeOrderKey(&firstBuf, orderCands[0].key.queueID, orderCands[0].key.atMS, orderCands[0].key.itemKey)
	last := orderCands[len(orderCands)-1].key
	lastKey := EncodeOrderKey(&lastBuf, last.queueID, last.atMS, last.itemKey)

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
		curOV     OrderValue
	)
	for _, cand := range orderCands {
		if _, seen := a.deletedOrder[cand.key]; seen {
			continue
		}
		target := EncodeOrderKey(&oKeyBuf, cand.key.queueID, cand.key.atMS, cand.key.itemKey)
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
			ov, derr := DecodeOrderVal(iter.Value())
			if derr != nil {
				return derr
			}
			curOV = ov
			hasCurVal = true
		}
		a.recordOrderHit(cand.key, curOV, cand.enqueueSeq)
	}

	ierr := iter.Error()
	closed = true
	cerr := iter.Close()
	if ierr != nil {
		return ierr
	}
	return cerr
}

// collectGroupCancelScan sweeps [seekKey, gUp) in FamilyGroup (0x78) for gc.
// When maxScan > 0, it scans at most maxScan 0x78 keys (including skipped
// Finalize or enqSeq > gc.CancelSeq rows so applyMu is always released on
// schedule) and returns (nextSeekKey, hasMore=true, nil) if more keys remain.
func (a *cutDeleteAccumulator) collectGroupCancelScan(
	s *Store,
	gc DeferredGroupCancelEntry,
	seekKey, gUp []byte,
	maxScan int,
) (nextSeekKey []byte, hasMore bool, err error) {
	var (
		xKeyBuf [ExactItemKeyLen]byte
		oKeyBuf [OrderKeyLen]byte
		lastKey []byte
		scanned int
	)
	git, gerr := s.index.NewIter(seekKey, gUp)
	if gerr != nil {
		return nil, false, gerr
	}
	for ok := git.First(); ok; ok = git.Next() {
		if maxScan > 0 && scanned >= maxScan {
			hasMore = true
			break
		}
		scanned++
		lk := git.LogicalKey()
		if maxScan > 0 && scanned == maxScan {
			lastKey = append(lastKey[:0], lk...)
		}
		gid, qID, ik, enqSeq, derr := DecodeGroupItemKey(lk)
		if derr != nil {
			_ = git.Close()
			return nil, false, derr
		}
		if gid != gc.GroupID || enqSeq > gc.CancelSeq {
			continue
		}
		isk := itemSeqKey{itemKey: ik, enqueueSeq: enqSeq}
		if _, already := a.deletedPhysExact[isk]; already {
			continue
		}
		rawX, okX, xerr := s.index.Get(EncodeExactItemKey(&xKeyBuf, ik, enqSeq))
		if xerr != nil {
			_ = git.Close()
			return nil, false, xerr
		}
		if !okX {
			// Clean up any orphan 0x78 row without a matching 0x7B row.
			a.groupDelList = append(a.groupDelList, groupKey{groupID: gid, queueID: qID, itemKey: ik, enqueueSeq: enqSeq})
			continue
		}
		ev, verr := DecodeExactItemVal(rawX)
		if verr != nil {
			_ = git.Close()
			return nil, false, verr
		}
		if ev.QueueID != qID || ev.GroupID != gid {
			a.groupDelList = append(a.groupDelList, groupKey{groupID: gid, queueID: qID, itemKey: ik, enqueueSeq: enqSeq})
			continue
		}
		if ev.Flags&queue.ItemFlagFinalize != 0 {
			// Finalize items are strictly immune to CancelGroup.
			continue
		}
		a.deletedPhysExact[isk] = struct{}{}
		a.exactDelList = append(a.exactDelList, isk)
		a.groupDelList = append(a.groupDelList, groupKey{groupID: gid, queueID: qID, itemKey: ik, enqueueSeq: enqSeq})
		a.deletedGroupExact = append(a.deletedGroupExact, exactKey{queueID: qID, itemKey: ik, enqueueSeq: enqSeq})
		a.delDBRows = append(a.delDBRows, cutDeletedDBRow{
			queueID:     qID,
			encodedLen:  ev.EncodedLen,
			segID:       ev.Ref.SegmentID,
			decDBCounts: true,
		})
		a.bloomDelCount++

		okKey := orderKey{queueID: qID, atMS: ev.AtMS, itemKey: ik}
		if _, seen := a.deletedOrder[okKey]; !seen {
			rawO, okO, oerr := s.index.Get(EncodeOrderKey(&oKeyBuf, qID, ev.AtMS, ik))
			if oerr != nil {
				_ = git.Close()
				return nil, false, oerr
			}
			if okO {
				ov, oderr := DecodeOrderVal(rawO)
				if oderr != nil {
					_ = git.Close()
					return nil, false, oderr
				}
				if ov.EnqueueSeq == enqSeq {
					a.deletedOrder[okKey] = struct{}{}
					a.orderDelList = append(a.orderDelList, okKey)
					a.eligDec[eligKey{atMS: ev.AtMS, queueID: qID}]++
				}
			}
		}
	}
	gierr := git.Error()
	gcerr := git.Close()
	if gierr != nil {
		return nil, false, gierr
	}
	if gcerr != nil {
		return nil, false, gcerr
	}
	if hasMore {
		nextSeekKey = nextKeyBytes(lastKey)
	}
	return nextSeekKey, hasMore, nil
}

func (a *cutDeleteAccumulator) computeEligUpdates(
	s *Store,
	eligInc map[eligKey]uint32,
	eligMin map[eligKey]uint64,
	eligMax map[eligKey]uint64,
) ([]eligKey, []cutEligUpdate, error) {
	touchedEligSet := make(map[eligKey]struct{}, len(a.eligDec)+len(eligInc))
	for el := range a.eligDec {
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
	if len(touchedEligSet) == 0 {
		return nil, nil, nil
	}
	touchedEligs := make([]eligKey, 0, len(touchedEligSet))
	for el := range touchedEligSet {
		touchedEligs = append(touchedEligs, el)
	}
	slices.SortFunc(touchedEligs, func(x, y eligKey) int {
		if c := cmp.Compare(x.atMS, y.atMS); c != 0 {
			return c
		}
		return cmp.Compare(x.queueID, y.queueID)
	})

	var eKeyBuf [EligibilityKeyLen]byte
	eligUpdates := make([]cutEligUpdate, 0, len(touchedEligs))
	for _, el := range touchedEligs {
		rawE, okE, eerr := s.index.Get(EncodeEligibilityKey(&eKeyBuf, el.atMS, el.queueID))
		if eerr != nil {
			return nil, nil, eerr
		}
		var exCnt uint32
		var exMin, exMax uint64
		if okE {
			var derr error
			exCnt, exMin, exMax, derr = DecodeEligibilityVal(rawE)
			if derr != nil {
				return nil, nil, derr
			}
		}
		inc := eligInc[el]
		dec := a.eligDec[el]
		if uint64(exCnt)+uint64(inc) <= uint64(dec) {
			if okE {
				eligUpdates = append(eligUpdates, cutEligUpdate{key: el, del: true})
			}
			continue
		}
		newCnt := uint32(uint64(exCnt) + uint64(inc) - uint64(dec))
		newMin := minNonZeroU64(exMin, eligMin[el])
		newMax := max(exMax, eligMax[el])
		eligUpdates = append(eligUpdates, cutEligUpdate{
			key:    el,
			count:  newCnt,
			minSeq: newMin,
			maxSeq: newMax,
		})
	}
	return touchedEligs, eligUpdates, nil
}

func (a *cutDeleteAccumulator) writeDeletes(w IndexWriter) error {
	var (
		oKeyBuf [OrderKeyLen]byte
		gKeyBuf [GroupItemKeyLen]byte
		xKeyBuf [ExactItemKeyLen]byte
	)
	for _, okKey := range a.orderDelList {
		if err := w.Delete(EncodeOrderKey(&oKeyBuf, okKey.queueID, okKey.atMS, okKey.itemKey)); err != nil {
			return err
		}
	}
	for _, gk := range a.groupDelList {
		if err := w.Delete(EncodeGroupItemKey(&gKeyBuf, gk.groupID, gk.queueID, gk.itemKey, gk.enqueueSeq)); err != nil {
			return err
		}
	}
	for _, isk := range a.exactDelList {
		if err := w.Delete(EncodeExactItemKey(&xKeyBuf, isk.itemKey, isk.enqueueSeq)); err != nil {
			return err
		}
	}
	return nil
}

func writeCutEligUpdates(w IndexWriter, eligUpdates []cutEligUpdate) (uint64, error) {
	var (
		eKeyBuf    [EligibilityKeyLen]byte
		eValBuf    [EligibilityValLen]byte
		schedBytes uint64
	)
	for _, eu := range eligUpdates {
		ekBytes := EncodeEligibilityKey(&eKeyBuf, eu.key.atMS, eu.key.queueID)
		if eu.del {
			if err := w.Delete(ekBytes); err != nil {
				return 0, err
			}
		} else {
			evBytes := EncodeEligibilityVal(&eValBuf, eu.count, eu.minSeq, eu.maxSeq)
			if err := w.Set(ekBytes, evBytes); err != nil {
				return 0, err
			}
			schedBytes += uint64(len(ekBytes) + len(evBytes))
		}
	}
	return schedBytes, nil
}

func writeCutManifests(w IndexWriter, manifestsToWrite []SegmentManifest) (uint64, error) {
	var (
		mKeyBuf   [SegmentManifestKeyL]byte
		mValBuf   [SegmentManifestValL]byte
		metaBytes uint64
	)
	for _, m := range manifestsToWrite {
		mk := EncodeSegmentManifestKey(&mKeyBuf, m.SegmentID)
		mv := EncodeSegmentManifestVal(&mValBuf, m)
		if err := w.Set(mk, mv); err != nil {
			return 0, err
		}
		metaBytes += uint64(len(mk) + len(mv))
	}
	return metaBytes, nil
}

func (s *Store) planCutManifestsMetaLocked(
	delDBRows []cutDeletedDBRow,
	rewritePlans []cutRewriteDBPlan,
) (
	cutSegDeltas map[uint64]ackSegment,
	committedTouchedSegs []uint64,
	manifestsToWrite []SegmentManifest,
	writtenManSegs map[uint64]struct{},
) {
	metaBaseMans := make(map[uint64]SegmentManifest)
	segRecordCounts := make(map[uint64]uint64)
	cutSegDeltas = make(map[uint64]ackSegment)
	touchedSegs := make(map[uint64]struct{})
	loadMetaBase := func(segID uint64) (SegmentManifest, bool) {
		if m, ok := metaBaseMans[segID]; ok {
			return m, true
		}
		m, ok := s.manifests[segID]
		return m, ok
	}

	for _, dr := range delDBRows {
		if dr.segID != 0 {
			cd := cutSegDeltas[dr.segID]
			cd.count++
			cd.bytes += uint64(dr.encodedLen)
			cutSegDeltas[dr.segID] = cd
			if _, ok := loadMetaBase(dr.segID); ok {
				touchedSegs[dr.segID] = struct{}{}
			}
		}
	}

	for _, plan := range rewritePlans {
		rw := plan.item
		if rw.Ref.SegmentID != 0 {
			if plan.addManifestBacklog {
				kind := StreamKindImmediate
				if plan.hasSegInfo && plan.segInfo.StreamKind != 0 {
					kind = plan.segInfo.StreamKind
				}
				m, ok := loadMetaBase(rw.Ref.SegmentID)
				if !ok {
					m = SegmentManifest{
						SegmentID:     rw.Ref.SegmentID,
						StreamKind:    kind,
						MinWALSeq:     rw.WALSeq,
						MaxWALSeq:     rw.WALSeq,
						MinAtMS:       rw.AtMS,
						MaxAtMS:       rw.AtMS,
						MinEnqueueSeq: rw.EnqueueSeq,
					}
				} else {
					if rw.WALSeq > 0 {
						if m.MinWALSeq == 0 || rw.WALSeq < m.MinWALSeq {
							m.MinWALSeq = rw.WALSeq
						}
						if rw.WALSeq > m.MaxWALSeq {
							m.MaxWALSeq = rw.WALSeq
						}
					}
					if rw.EnqueueSeq > 0 && (m.MinEnqueueSeq == 0 || rw.EnqueueSeq < m.MinEnqueueSeq) {
						m.MinEnqueueSeq = rw.EnqueueSeq
					}
					if rw.AtMS < m.MinAtMS {
						m.MinAtMS = rw.AtMS
					}
					if rw.AtMS > m.MaxAtMS {
						m.MaxAtMS = rw.AtMS
					}
				}
				metaBaseMans[rw.Ref.SegmentID] = m
				if plan.hasSegInfo {
					segRecordCounts[rw.Ref.SegmentID] = plan.segInfo.RecordCount
				}
				cd := cutSegDeltas[rw.Ref.SegmentID]
				cd.addCount++
				cd.addBytes += uint64(rw.EncodedLen)
				cutSegDeltas[rw.Ref.SegmentID] = cd
			}
			touchedSegs[rw.Ref.SegmentID] = struct{}{}
		}
	}

	// Also persist any touched manifests referenced by rewrites or deleted rows.
	writtenManSegs = make(map[uint64]struct{}, len(touchedSegs))
	if len(touchedSegs) > 0 {
		segIDs := make([]uint64, 0, len(touchedSegs))
		for segID := range touchedSegs {
			segIDs = append(segIDs, segID)
		}
		slices.Sort(segIDs)
		committedTouchedSegs = segIDs
		manifestsToWrite = make([]SegmentManifest, 0, len(segIDs))
		for _, segID := range segIDs {
			if _, relocating := s.relocApplyingSrc[segID]; relocating {
				continue
			}
			if _, proving := s.provingDeadSegs[segID]; proving {
				continue
			}
			m, ok := loadMetaBase(segID)
			if !ok {
				continue
			}
			pending, _ := s.pendingIndexedAckDeltaMetaLocked(segID)
			combined := mergeAckSegment(pending, cutSegDeltas[segID])
			m = applyAckDeltaToManifest(m, combined)
			if recCnt, hasRec := segRecordCounts[segID]; hasRec {
				if recCnt >= uint64(m.LiveCount) {
					m.DeadCount = uint32(recCnt - uint64(m.LiveCount))
				} else {
					m.DeadCount = 0
				}
			}
			manifestsToWrite = append(manifestsToWrite, m)
			writtenManSegs[segID] = struct{}{}
			if s.buildActive {
				s.buildExcludedManifests[segID] = struct{}{}
			}
		}
	}
	return cutSegDeltas, committedTouchedSegs, manifestsToWrite, writtenManSegs
}

func (s *Store) registerCutAckMetaLocked(ack *indexedAck, cutSegDeltas map[uint64]ackSegment, touchedEligs []eligKey) bool {
	if len(cutSegDeltas) == 0 && len(touchedEligs) == 0 {
		return false
	}
	if s.indexedAcks == nil {
		s.indexedAcks = make(map[*indexedAck]struct{})
	}
	ack.segments = cutSegDeltas
	if len(touchedEligs) > 0 {
		ack.elig = make(map[eligKey]uint32, len(touchedEligs))
		for _, el := range touchedEligs {
			ack.elig[el]++
		}
	} else {
		ack.elig = nil
	}
	s.indexedAcks[ack] = struct{}{}
	return true
}

func (s *Store) applyPostCommitDelRowsMetaLocked(delRows []cutDeletedDBRow) {
	for _, dr := range delRows {
		if dr.segID != 0 {
			s.applyPostCommitManifestDecMetaLocked(dr.segID, ackSegment{count: 1, bytes: uint64(dr.encodedLen)})
		}
		if dr.decDBCounts {
			s.decDBCountsMetaLocked(dr.queueID)
		}
		if dr.encodedLen > 0 {
			s.decBacklogMetaLocked(dr.queueID, dr.encodedLen)
		}
	}
}

func (s *Store) reconcileTouchedManifestsMetaLocked(touchedSegs []uint64, writtenManSegs map[uint64]struct{}) {
	for _, segID := range touchedSegs {
		if _, wrote := writtenManSegs[segID]; !wrote {
			if _, exists := s.manifests[segID]; exists {
				s.dirtyManifests[segID] = struct{}{}
			}
			continue
		}
		if _, overlap := s.pendingIndexedAckDeltaMetaLocked(segID); overlap {
			s.dirtyManifests[segID] = struct{}{}
		} else if s.pendingSegCounts[segID] == 0 && s.flushingSegCounts[segID] == 0 {
			delete(s.dirtyManifests, segID)
		}
	}
}

func (s *Store) pruneUnflushedExactKeyMetaLocked(ek exactKey) (removedPendingMinWAL bool) {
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
	return removedPendingMinWAL
}

// groupCancelsExceedChunk probes FamilyGroup (0x78) off applyMu to decide
// whether Step 2a can stay in Phase 3's single atomic Apply batch (<= limit
// total 0x78 rows) or should be swept in chunked Phase 2 batches (> limit).
func (s *Store) groupCancelsExceedChunk(ctx context.Context, groupCancels []DeferredGroupCancelEntry, limit int) (bool, error) {
	if len(groupCancels) == 0 {
		return false, nil
	}
	scanned := 0
	for _, gc := range groupCancels {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		gLow, gUp := groupItemPrefixBounds(gc.GroupID)
		git, err := s.index.NewIter(gLow, gUp)
		if err != nil {
			return false, err
		}
		for ok := git.First(); ok; ok = git.Next() {
			scanned++
			if scanned > limit {
				_ = git.Close()
				return true, nil
			}
		}
		ierr := git.Error()
		cerr := git.Close()
		if ierr != nil {
			return false, ierr
		}
		if cerr != nil {
			return false, cerr
		}
	}
	return false, nil
}

// applyCutDeleteChunk executes one pre-commit delete or group-cancel sweep chunk
// inside a bounded s.applyIndex batch WITHOUT advancing 0x7C|0x08 AppliedCutSeq.
// After the chunk commits, it atomically updates manifests, DB counts, backlog,
// dirtyManifests, inFlightCut (removing committed deletes), and unflushed buffers
// under s.metaMu, and closes s.cutApplyDone so concurrent readers and writers
// proceed cleanly between chunks.
func (s *Store) applyCutDeleteChunk(
	ctx context.Context,
	cut CheckpointCut,
	chunkDeletes []DeferredDelete,
	buildFn func(acc *cutDeleteAccumulator) error,
) (alreadyApplied bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}

	chunkAck := &indexedAck{}
	registeredChunkAck := false
	openedCutApplyDone := false
	defer func() {
		if !registeredChunkAck && !openedCutApplyDone {
			return
		}
		s.metaMu.Lock()
		if registeredChunkAck {
			delete(s.indexedAcks, chunkAck)
			registeredChunkAck = false
		}
		if openedCutApplyDone && s.cutApplyDone != nil {
			if ie := s.ingestEpoch.Load(); s.flushEpoch.Load() < ie {
				s.flushEpoch.Store(ie)
			}
			close(s.cutApplyDone)
			s.cutApplyDone = nil
			openedCutApplyDone = false
		}
		s.metaMu.Unlock()
	}()

	var (
		committedDelRows        []cutDeletedDBRow
		committedGroupExacts    []exactKey
		committedTouchedSegs    []uint64
		committedWrittenManSegs map[uint64]struct{}
		wroteBatch              bool
		bloomDelCount           uint64
		schedBytes              uint64
		metaBytes               uint64
	)

	err = s.applyIndex(func(w IndexWriter) error {
		alreadyApplied = false
		committedDelRows = nil
		committedGroupExacts = nil
		committedTouchedSegs = nil
		committedWrittenManSegs = nil
		wroteBatch = false
		bloomDelCount = 0
		schedBytes = 0
		metaBytes = 0

		s.metaMu.Lock()
		if s.closed {
			s.metaMu.Unlock()
			return ErrClosed
		}
		if cut.CutSeq < s.appliedCutSeq || (cut.CutSeq == s.appliedCutSeq && cut.CutGen <= s.appliedCutGen) {
			alreadyApplied = true
			if s.inFlightCut != nil && s.inFlightCutSeq == cut.CutSeq && s.inFlightCutGen == cut.CutGen {
				s.ingestEpoch.Add(1)
				s.inFlightCut = nil
				s.inFlightCutSeq = 0
				s.inFlightCutGen = 0
				s.overlayGroupCancelCount.Store(int64(s.overlayGroupCancelCountMetaLocked()))
				s.refreshWindowedBulkCancelCountMetaLocked()
				s.flushEpoch.Store(s.ingestEpoch.Load())
			}
			if cut.CutSeq > s.durableCutSeq {
				s.durableCutSeq = cut.CutSeq
			}
			s.metaMu.Unlock()
			return nil
		}
		s.metaMu.Unlock()

		acc := newCutDeleteAccumulator(len(chunkDeletes))
		if berr := buildFn(&acc); berr != nil {
			return berr
		}
		if !acc.hasDeletes() {
			return nil
		}

		touchedEligs, eligUpdates, eerr := acc.computeEligUpdates(s, nil, nil, nil)
		if eerr != nil {
			return eerr
		}

		var manifestsToWrite []SegmentManifest
		s.metaMu.Lock()
		if s.closed {
			s.metaMu.Unlock()
			return ErrClosed
		}
		var cutSegDeltas map[uint64]ackSegment
		cutSegDeltas, committedTouchedSegs, manifestsToWrite, committedWrittenManSegs = s.planCutManifestsMetaLocked(acc.delDBRows, nil)
		if s.registerCutAckMetaLocked(chunkAck, cutSegDeltas, touchedEligs) {
			registeredChunkAck = true
		}
		if s.buildActive {
			for _, el := range touchedEligs {
				s.buildModifiedElig[el] = struct{}{}
			}
		}
		// Bump ingestEpoch and open cutApplyDone before Apply commits so
		// concurrent readers wait or retry instead of observing a torn chunk
		// between Pebble and inFlightCut.
		s.ingestEpoch.Add(1)
		if s.cutApplyDone == nil {
			s.cutApplyDone = make(chan struct{})
			openedCutApplyDone = true
		}
		s.scanHeadGen++
		s.recordDirtyApplyMetaLocked(s.storeMeta.AppliedWALSeq)
		if len(acc.exactDelList) > 0 {
			s.recordExactDeleteApplyMetaLocked()
		}
		s.metaMu.Unlock()

		committedDelRows = acc.delDBRows
		committedGroupExacts = acc.deletedGroupExact
		bloomDelCount = acc.bloomDelCount
		wroteBatch = true

		if derr := acc.writeDeletes(w); derr != nil {
			return derr
		}
		var serr error
		schedBytes, serr = writeCutEligUpdates(w, eligUpdates)
		if serr != nil {
			return serr
		}
		var merr error
		metaBytes, merr = writeCutManifests(w, manifestsToWrite)
		if merr != nil {
			return merr
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	if alreadyApplied {
		return true, nil
	}

	if wroteBatch || len(chunkDeletes) > 0 {
		s.metaMu.Lock()
		if registeredChunkAck {
			chunkAck.committed = true
			delete(s.indexedAcks, chunkAck)
			registeredChunkAck = false
		}
		if wroteBatch {
			s.applyPostCommitDelRowsMetaLocked(committedDelRows)
			s.reconcileTouchedManifestsMetaLocked(committedTouchedSegs, committedWrittenManSegs)
		}
		matchingInFlight := s.inFlightCut != nil && s.inFlightCutSeq == cut.CutSeq && s.inFlightCutGen == cut.CutGen
		hasUnflushed := len(s.bufferedItems) > 0 || len(s.pendingExact) > 0
		var removedPendingMinWAL bool
		if len(chunkDeletes) > 0 {
			for _, d := range chunkDeletes {
				ek := exactKey{queueID: d.QueueID, itemKey: d.ItemKey, enqueueSeq: d.EnqueueSeq}
				if matchingInFlight {
					s.inFlightCut.removeDelete(ek)
				}
				if hasUnflushed && s.pruneUnflushedExactKeyMetaLocked(ek) {
					removedPendingMinWAL = true
				}
			}
		}
		if len(committedGroupExacts) > 0 {
			for _, ek := range committedGroupExacts {
				if matchingInFlight {
					s.inFlightCut.removeDelete(ek)
				}
				if hasUnflushed && s.pruneUnflushedExactKeyMetaLocked(ek) {
					removedPendingMinWAL = true
				}
			}
		}
		if removedPendingMinWAL {
			s.recomputePendingMinWALSeqMetaLocked()
		}
		if wroteBatch {
			s.scanHeadGen++
			if ie := s.ingestEpoch.Load(); s.flushEpoch.Load() < ie {
				s.flushEpoch.Store(ie)
			}
			if s.cutApplyDone != nil {
				close(s.cutApplyDone)
				s.cutApplyDone = nil
				openedCutApplyDone = false
			}
		}
		s.metaMu.Unlock()
	}

	if bloomDelCount > 0 {
		s.bloomDeletes.Add(bloomDelCount)
	}
	if schedBytes > 0 {
		s.statsSchedIndexBytes.Add(schedBytes)
	}
	if metaBytes > 0 {
		s.statsMetaIndexBytes.Add(metaBytes)
	}
	return false, nil
}

func (s *Store) finishAlreadyAppliedCut(ctx context.Context) error {
	s.metaMu.Lock()
	needFlush := s.appliedCutApplySeq > 0 && s.flushedApplySeq.Load() < s.appliedCutApplySeq
	s.metaMu.Unlock()
	if needFlush {
		if err := s.FlushIndex(ctx); err != nil {
			return fmt.Errorf("%w: %w", ErrCutAppliedFlushFailed, err)
		}
	}
	return nil
}

// CommitCheckpointCut applies cut (deletes -> cancels -> rewrites ->
// 0x7C|0x08 AppliedCutSeq = cut.CutSeq) to Pebble, flushes Pebble, advances
// durableCutSeq/appliedCutSeq, and drops inFlightCut.
// Small cuts (<= 512 deletes and <= 512 0x78 group-cancel rows) execute in ONE
// atomic Pebble Apply batch. Larger cuts chunk deferred deletes and 0x78
// group-cancel sweeps into <= 512-row pre-commit Apply batches so pebblepool's
// per-partition applyMu is released between chunks, followed by the final atomic
// Apply batch that writes remaining deletes, Step 2b/3, and 0x7C|0x08.
// Strictly idempotent: if cut.CutSeq <= s.AppliedCutSeq(), drops any matching
// inFlightCut without re-applying (preventing BugReapplyCommittedCut!).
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
	if !s.buildActive && !s.cutCommitActive &&
		(cut.CutSeq < s.appliedCutSeq || (cut.CutSeq == s.appliedCutSeq && cut.CutGen <= s.appliedCutGen)) {
		if s.inFlightCut != nil && s.inFlightCutSeq == cut.CutSeq && s.inFlightCutGen == cut.CutGen {
			s.ingestEpoch.Add(1)
			s.inFlightCut = nil
			s.inFlightCutSeq = 0
			s.inFlightCutGen = 0
			s.overlayGroupCancelCount.Store(int64(s.overlayGroupCancelCountMetaLocked()))
			s.refreshWindowedBulkCancelCountMetaLocked()
			s.flushEpoch.Store(s.ingestEpoch.Load())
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

	// Wait for any in-flight SST build, concurrent cut commit, or
	// BeginCheckpointCut off-lock snapshot to finish, then latch cutCommitActive
	// so FlushPendingSST cannot start mid-commit and resurrect rows superseded
	// by this cut.
	for s.buildActive || s.cutCommitActive || (s.inFlightCut != nil && s.inFlightCut.snapDone != nil) {
		if s.closed {
			s.metaMu.Unlock()
			return ErrClosed
		}
		var done chan struct{}
		switch {
		case s.buildActive:
			done = s.buildDone
		case s.cutCommitActive:
			done = s.cutCommitDone
		default:
			done = s.inFlightCut.snapDone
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
	if !s.buildActive && !s.cutCommitActive &&
		(cut.CutSeq < s.appliedCutSeq || (cut.CutSeq == s.appliedCutSeq && cut.CutGen <= s.appliedCutGen)) {
		if s.inFlightCut != nil && s.inFlightCutSeq == cut.CutSeq && s.inFlightCutGen == cut.CutGen {
			s.ingestEpoch.Add(1)
			s.inFlightCut = nil
			s.inFlightCutSeq = 0
			s.inFlightCutGen = 0
			s.overlayGroupCancelCount.Store(int64(s.overlayGroupCancelCountMetaLocked()))
			s.refreshWindowedBulkCancelCountMetaLocked()
			s.flushEpoch.Store(s.ingestEpoch.Load())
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
	cutAck := &indexedAck{}
	registeredCutAck := false
	defer func() {
		s.metaMu.Lock()
		if registeredCutAck {
			delete(s.indexedAcks, cutAck)
			registeredCutAck = false
		}
		if s.cutApplyDone != nil {
			if ie := s.ingestEpoch.Load(); s.flushEpoch.Load() < ie {
				s.flushEpoch.Store(ie)
			}
			close(s.cutApplyDone)
			s.cutApplyDone = nil
		}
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

	// Normalize cut.GroupCancels once (deterministic sorted order) so both the
	// Phase 2 chunked sweep and Phase 3 rewrite filter share the exact same set.
	var (
		cutGroupMax   map[[16]byte]uint64
		appliedGroupC []DeferredGroupCancelEntry
	)
	if len(cut.GroupCancels) > 0 {
		cutGroupMax = make(map[[16]byte]uint64, len(cut.GroupCancels))
		for _, gc := range cut.GroupCancels {
			if gc.GroupID == ([16]byte{}) || gc.CancelSeq == 0 {
				continue
			}
			if gc.CancelSeq > cutGroupMax[gc.GroupID] {
				cutGroupMax[gc.GroupID] = gc.CancelSeq
			}
		}
		if len(cutGroupMax) > 0 {
			appliedGroupC = make([]DeferredGroupCancelEntry, 0, len(cutGroupMax))
			for gid, seq := range cutGroupMax {
				appliedGroupC = append(appliedGroupC, DeferredGroupCancelEntry{GroupID: gid, CancelSeq: seq})
			}
			slices.SortFunc(appliedGroupC, func(a, b DeferredGroupCancelEntry) int {
				return bytes.Compare(a.GroupID[:], b.GroupID[:])
			})
		}
	}

	// Phase 1: Chunked pre-commit batches for large cut.Deletes (> cutApplyChunkSize).
	// Leaves <= cutApplyChunkSize tail deletes for Phase 3 so small cuts bypass Phase 1
	// completely and large cuts keep inFlightCut non-empty until Phase 3 commits 0x7C|0x08.
	remainingDeletes := cut.Deletes
	for len(remainingDeletes) > cutApplyChunkSize {
		chunk := remainingDeletes[:cutApplyChunkSize]
		remainingDeletes = remainingDeletes[cutApplyChunkSize:]
		already, err := s.applyCutDeleteChunk(ctx, cut, chunk, func(acc *cutDeleteAccumulator) error {
			return acc.collectDeletes(s, chunk)
		})
		if err != nil {
			return err
		}
		if already {
			return s.finishAlreadyAppliedCut(ctx)
		}
	}

	// Phase 2: Chunked pre-commit batches for large cut.GroupCancels 0x78 sweeps.
	// Probes up to cutApplyChunkSize+1 rows off applyMu; small group cancels
	// (<= cutApplyChunkSize total 0x78 rows) skip Phase 2 and execute inside
	// Phase 3's single atomic Apply batch.
	groupSweptInPhase2 := false
	if len(appliedGroupC) > 0 {
		exceeds, err := s.groupCancelsExceedChunk(ctx, appliedGroupC, cutApplyChunkSize)
		if err != nil {
			return err
		}
		if exceeds {
			for _, gc := range appliedGroupC {
				gLow, gUp := groupItemPrefixBounds(gc.GroupID)
				seekKey := gLow
				for {
					var (
						nextSeek []byte
						hasMore  bool
					)
					already, err := s.applyCutDeleteChunk(ctx, cut, nil, func(acc *cutDeleteAccumulator) error {
						var scanErr error
						nextSeek, hasMore, scanErr = acc.collectGroupCancelScan(s, gc, seekKey, gUp, cutApplyChunkSize)
						return scanErr
					})
					if err != nil {
						return err
					}
					if already {
						return s.finishAlreadyAppliedCut(ctx)
					}
					if !hasMore {
						break
					}
					seekKey = nextSeek
				}
			}
			groupSweptInPhase2 = true
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	var (
		alreadyApplied          bool
		appliedBulkC            []DeferredCancelEntry
		appliedWindowedBulkC    []WindowedBulkCancel
		allWindowedBulkC        []WindowedBulkCancel
		committedDelRows        []cutDeletedDBRow
		committedRewritePlans   []cutRewriteDBPlan
		committedOrderRewrites  []ColdItem
		committedTouchedSegs    []uint64
		committedWrittenManSegs map[uint64]struct{}
		committedMetaNextSegID  uint64
		committedStoreMeta      bool
		cutApplySeq             uint64
		newAppliedGen           uint64
		bloomDelCount           uint64
		schedBytes              uint64
		exactBytes              uint64
		metaBytes               uint64
	)

	curNextSegID := s.coldlog.NextSegID()

	// Phase 3: Final atomic Pebble Apply batch writing remaining deletes,
	// small group cancels (if not swept in Phase 2), Step 2b bulk cancels,
	// Step 3 rewrites, eligibility, manifests, StoreMeta, and 0x7C|0x08 AppliedCutSeq.
	err := s.applyIndex(func(w IndexWriter) error {
		alreadyApplied = false
		appliedBulkC = nil
		appliedWindowedBulkC = nil
		allWindowedBulkC = nil
		committedDelRows = nil
		committedRewritePlans = nil
		committedOrderRewrites = nil
		committedTouchedSegs = nil
		committedWrittenManSegs = nil
		committedMetaNextSegID = 0
		committedStoreMeta = false
		cutApplySeq = 0
		newAppliedGen = 0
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
				s.ingestEpoch.Add(1)
				s.inFlightCut = nil
				s.inFlightCutSeq = 0
				s.inFlightCutGen = 0
				s.overlayGroupCancelCount.Store(int64(s.overlayGroupCancelCountMetaLocked()))
				s.refreshWindowedBulkCancelCountMetaLocked()
				s.flushEpoch.Store(s.ingestEpoch.Load())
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
		curBulkC := make(map[uint64]uint64, len(cut.BulkCancels))
		for _, bc := range cut.BulkCancels {
			if bc.ID != 0 {
				curBulkC[bc.ID] = s.bulkCancels[bc.ID]
			}
		}
		var curWinBulkC map[uint64][]WindowedBulkCancel
		if len(cut.WindowedBulkCancels) > 0 {
			curWinBulkC = make(map[uint64][]WindowedBulkCancel)
			for _, wbc := range cut.WindowedBulkCancels {
				if wbc.QueueID != 0 {
					if _, seen := curWinBulkC[wbc.QueueID]; !seen {
						curWinBulkC[wbc.QueueID] = slices.Clone(s.windowedBulkCancels[wbc.QueueID])
					}
				}
			}
		}
		s.metaMu.Unlock()

		// Phase B: Read current Pebble state under applyMu (no metaMu held).
		var (
			xKeyBuf [ExactItemKeyLen]byte
			gKeyBuf [GroupItemKeyLen]byte
			oKeyBuf [OrderKeyLen]byte
			acc     = newCutDeleteAccumulator(len(remainingDeletes))
			eligInc = make(map[eligKey]uint32)
			eligMin = make(map[eligKey]uint64)
			eligMax = make(map[eligKey]uint64)
		)

		// Step 1: Process remaining cut.Deletes against current Pebble state.
		if err := acc.collectDeletes(s, remainingDeletes); err != nil {
			return err
		}

		// Step 2a: Exact 0x78 prefix sweep for small cut.GroupCancels not swept in Phase 2.
		if !groupSweptInPhase2 && len(appliedGroupC) > 0 {
			for _, gc := range appliedGroupC {
				gLow, gUp := groupItemPrefixBounds(gc.GroupID)
				if _, _, err := acc.collectGroupCancelScan(s, gc, gLow, gUp, 0); err != nil {
					return err
				}
			}
		}

		// Step 2b: Coalesce monotonic BulkCancels (0x7C|0x03) and WindowedBulkCancels (0x7C|0x05).
		var cutBulkMax map[uint64]uint64
		if len(cut.BulkCancels) > 0 {
			cutBulkMax = make(map[uint64]uint64, len(cut.BulkCancels))
			for _, bc := range cut.BulkCancels {
				if bc.ID == 0 || bc.CancelSeq <= curBulkC[bc.ID] {
					continue
				}
				if bc.CancelSeq > cutBulkMax[bc.ID] {
					cutBulkMax[bc.ID] = bc.CancelSeq
				}
			}
			for id, seq := range cutBulkMax {
				appliedBulkC = append(appliedBulkC, DeferredCancelEntry{ID: id, CancelSeq: seq})
			}
			slices.SortFunc(appliedBulkC, func(a, b DeferredCancelEntry) int {
				return cmp.Compare(a.ID, b.ID)
			})
		}
		var cutWinBulkByQ map[uint64][]WindowedBulkCancel
		if len(cut.WindowedBulkCancels) > 0 {
			seenWin := make(map[WindowedBulkCancel]struct{}, len(cut.WindowedBulkCancels))
			for _, wbc := range cut.WindowedBulkCancels {
				if wbc.QueueID == 0 || wbc.CancelSeq == 0 {
					continue
				}
				if _, dup := seenWin[wbc]; dup {
					continue
				}
				seenWin[wbc] = struct{}{}
				if cutWinBulkByQ == nil {
					cutWinBulkByQ = make(map[uint64][]WindowedBulkCancel)
				}
				cutWinBulkByQ[wbc.QueueID] = append(cutWinBulkByQ[wbc.QueueID], wbc)
				allWindowedBulkC = append(allWindowedBulkC, wbc)
			}

			// Bounded inline zero-payload-read sweep (up to 256 rows per queue)
			// for windowed BulkCancels: small/medium queues are fully swept
			// atomically inside CommitCheckpointCut so dead segments immediately
			// drop to LiveCount==0 and no 0x7C|0x05 tombstone is needed, while
			// large queues stay O(256)-bounded and persist 0x7C|0x05 for
			// background RunMaintenanceGC / RelocateSegment sweeping.
			const maxInlineWindowedBulkSweep = 256
			qIDs := make([]uint64, 0, len(cutWinBulkByQ))
			for qID := range cutWinBulkByQ {
				qIDs = append(qIDs, qID)
			}
			slices.Sort(qIDs)
			for _, qID := range qIDs {
				rules := cutWinBulkByQ[qID]
				qLow, qUp := orderQueueBounds(qID, math.MaxInt64)
				oit, oerr := s.index.NewIter(qLow, qUp)
				if oerr != nil {
					return oerr
				}
				scanned := 0
				saturated := false
				for ok := oit.First(); ok; ok = oit.Next() {
					scanned++
					if scanned > maxInlineWindowedBulkSweep {
						saturated = true
						break
					}
					oQID, atMS, ik, derr := DecodeOrderKey(oit.LogicalKey())
					if derr != nil || oQID != qID {
						continue
					}
					ov, verr := DecodeOrderVal(oit.Value())
					if verr != nil {
						_ = oit.Close()
						return verr
					}
					matched := false
					for _, wbc := range rules {
						if wbc.Matches(ov.GroupID, ov.EnqueueSeq, ov.Flags) {
							matched = true
							break
						}
					}
					if !matched {
						continue
					}
					okKey := orderKey{queueID: qID, atMS: atMS, itemKey: ik}
					if _, seen := acc.deletedOrder[okKey]; !seen {
						acc.deletedOrder[okKey] = struct{}{}
						acc.orderDelList = append(acc.orderDelList, okKey)
						acc.eligDec[eligKey{atMS: atMS, queueID: qID}]++
					}
					isk := itemSeqKey{itemKey: ik, enqueueSeq: ov.EnqueueSeq}
					if _, already := acc.deletedPhysExact[isk]; !already {
						rawX, okX, xerr := s.index.Get(EncodeExactItemKey(&xKeyBuf, ik, ov.EnqueueSeq))
						if xerr != nil {
							_ = oit.Close()
							return xerr
						}
						if okX {
							ev, xverr := DecodeExactItemVal(rawX)
							if xverr != nil {
								_ = oit.Close()
								return xverr
							}
							if ev.QueueID == qID {
								acc.deletedPhysExact[isk] = struct{}{}
								acc.exactDelList = append(acc.exactDelList, isk)
								if ev.GroupID != ([16]byte{}) {
									acc.groupDelList = append(acc.groupDelList, groupKey{
										groupID:    ev.GroupID,
										queueID:    qID,
										itemKey:    ik,
										enqueueSeq: ov.EnqueueSeq,
									})
								}
								acc.delDBRows = append(acc.delDBRows, cutDeletedDBRow{
									queueID:     qID,
									encodedLen:  ev.EncodedLen,
									segID:       ev.Ref.SegmentID,
									decDBCounts: true,
								})
								acc.bloomDelCount++
							}
						}
					}
				}
				oierr := oit.Error()
				ocerr := oit.Close()
				if oierr != nil {
					return oierr
				}
				if ocerr != nil {
					return ocerr
				}
				if saturated {
					for _, wbc := range rules {
						already := false
						for _, ex := range curWinBulkC[wbc.QueueID] {
							if ex == wbc {
								already = true
								break
							}
						}
						if !already {
							appliedWindowedBulkC = append(appliedWindowedBulkC, wbc)
						}
					}
				}
			}
			slices.SortFunc(appliedWindowedBulkC, func(a, b WindowedBulkCancel) int {
				if c := cmp.Compare(a.QueueID, b.QueueID); c != 0 {
					return c
				}
				return cmp.Compare(a.CancelSeq, b.CancelSeq)
			})
		}

		// Step 3: Process cut.Rewrites (deduplicate by physical 0x7B key and orderKey).
		rewriteByPhys := make(map[itemSeqKey]ColdItem, len(cut.Rewrites))
		for _, rw := range cut.Rewrites {
			if cutBulkMax != nil && rw.EnqueueSeq <= cutBulkMax[rw.QueueID] {
				continue
			}
			if cutGroupMax != nil && rw.Flags&queue.ItemFlagFinalize == 0 && rw.GroupID != ([16]byte{}) {
				if gSeq, ok := cutGroupMax[rw.GroupID]; ok && rw.EnqueueSeq <= gSeq {
					continue
				}
			}
			if cutWinBulkByQ != nil {
				winCanceled := false
				for _, wbc := range cutWinBulkByQ[rw.QueueID] {
					if wbc.Matches(rw.GroupID, rw.EnqueueSeq, rw.Flags) {
						winCanceled = true
						break
					}
				}
				if winCanceled {
					continue
				}
			}
			rewriteByPhys[itemSeqKey{itemKey: rw.ItemKey, enqueueSeq: rw.EnqueueSeq}] = rw
		}
		rewriteExactList := make([]ColdItem, 0, len(rewriteByPhys))
		for _, rw := range rewriteByPhys {
			rewriteExactList = append(rewriteExactList, rw)
		}
		slices.SortFunc(rewriteExactList, func(a, b ColdItem) int {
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

		rewritePlans := make([]cutRewriteDBPlan, 0, len(rewriteExactList))
		segInfoCache := make(map[uint64]coldlog.SegmentInfo)
		segInfoFound := make(map[uint64]bool)

		for _, rw := range rewriteExactList {
			ek := exactKey{queueID: rw.QueueID, itemKey: rw.ItemKey, enqueueSeq: rw.EnqueueSeq}
			isk := itemSeqKey{itemKey: rw.ItemKey, enqueueSeq: rw.EnqueueSeq}
			plan := cutRewriteDBPlan{item: rw}
			_, wasDel := acc.deletedPhysExact[isk]
			alreadyInDBSameRef := false
			if !wasDel {
				rawX, okX, gerr := s.index.Get(EncodeExactItemKey(&xKeyBuf, rw.ItemKey, rw.EnqueueSeq))
				if gerr != nil {
					return gerr
				}
				if okX {
					prevEV, derr := DecodeExactItemVal(rawX)
					if derr != nil {
						return derr
					}
					plan.hadOverwrite = true
					plan.overwritePrevQueueID = prevEV.QueueID
					if prevEV.GroupID != ([16]byte{}) && (prevEV.GroupID != rw.GroupID || prevEV.QueueID != rw.QueueID) {
						acc.groupDelList = append(acc.groupDelList, groupKey{
							groupID:    prevEV.GroupID,
							queueID:    prevEV.QueueID,
							itemKey:    rw.ItemKey,
							enqueueSeq: rw.EnqueueSeq,
						})
					}
					if prevEV.Ref == rw.Ref {
						alreadyInDBSameRef = true
					} else {
						acc.delDBRows = append(acc.delDBRows, cutDeletedDBRow{
							queueID:     prevEV.QueueID,
							encodedLen:  prevEV.EncodedLen,
							segID:       prevEV.Ref.SegmentID,
							decDBCounts: false,
						})
					}
					if prevEV.QueueID != rw.QueueID || prevEV.AtMS != rw.AtMS {
						oldOK := orderKey{queueID: prevEV.QueueID, atMS: prevEV.AtMS, itemKey: rw.ItemKey}
						if _, seen := acc.deletedOrder[oldOK]; !seen {
							rawO, okO, oerr := s.index.Get(EncodeOrderKey(&oKeyBuf, prevEV.QueueID, prevEV.AtMS, rw.ItemKey))
							if oerr != nil {
								return oerr
							}
							if okO {
								if ov, oderr := DecodeOrderVal(rawO); oderr == nil && ov.EnqueueSeq == rw.EnqueueSeq {
									acc.deletedOrder[oldOK] = struct{}{}
									acc.orderDelList = append(acc.orderDelList, oldOK)
									acc.eligDec[eligKey{atMS: prevEV.AtMS, queueID: prevEV.QueueID}]++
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
			_, wasDel := acc.deletedOrder[okKey]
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
					// a BulkCancel-covered row re-enqueued with the same ItemID
					// and AtMS), delete its superseded 0x7B + 0x78 rows in the same batch
					// so they are never orphaned after rw is later deleted.
					if ov.EnqueueSeq > 0 && ov.EnqueueSeq != rw.EnqueueSeq {
						supISK := itemSeqKey{itemKey: rw.ItemKey, enqueueSeq: ov.EnqueueSeq}
						_, alreadyDel := acc.deletedPhysExact[supISK]
						_, alsoRewritten := rewriteByPhys[supISK]
						if !alreadyDel && !alsoRewritten {
							acc.deletedPhysExact[supISK] = struct{}{}
							acc.exactDelList = append(acc.exactDelList, supISK)
							rawX, okX, xerr := s.index.Get(EncodeExactItemKey(&xKeyBuf, rw.ItemKey, ov.EnqueueSeq))
							if xerr != nil {
								return xerr
							}
							if okX {
								supEV, xderr := DecodeExactItemVal(rawX)
								if xderr != nil {
									return xderr
								}
								if supEV.GroupID != ([16]byte{}) {
									acc.groupDelList = append(acc.groupDelList, groupKey{
										groupID:    supEV.GroupID,
										queueID:    supEV.QueueID,
										itemKey:    rw.ItemKey,
										enqueueSeq: ov.EnqueueSeq,
									})
								}
								acc.delDBRows = append(acc.delDBRows, cutDeletedDBRow{
									queueID:     supEV.QueueID,
									encodedLen:  supEV.EncodedLen,
									segID:       supEV.Ref.SegmentID,
									decDBCounts: true,
								})
								acc.bloomDelCount++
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
		touchedEligs, eligUpdates, eerr := acc.computeEligUpdates(s, eligInc, eligMin, eligMax)
		if eerr != nil {
			return eerr
		}

		// Phase C: Compute updated manifests, StoreMeta snapshot, WAL pin, and
		// bump ingestEpoch under metaMu WITHOUT mutating live s.manifests, DB
		// counts, backlog, cancels, or appliedCutSeq before Apply commits.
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

		var cutSegDeltas map[uint64]ackSegment
		cutSegDeltas, committedTouchedSegs, manifestsToWrite, committedWrittenManSegs = s.planCutManifestsMetaLocked(acc.delDBRows, rewritePlans)
		if s.registerCutAckMetaLocked(cutAck, cutSegDeltas, touchedEligs) {
			registeredCutAck = true
		}

		metaSnap = s.storeMeta
		if curNextSegID > metaSnap.NextSegID {
			metaSnap.NextSegID = curNextSegID
			writeStoreMeta = true
		}
		for _, plan := range rewritePlans {
			if plan.item.Ref.SegmentID >= metaSnap.NextSegID {
				metaSnap.NextSegID = plan.item.Ref.SegmentID + 1
				writeStoreMeta = true
			}
		}
		if writeStoreMeta {
			committedMetaNextSegID = metaSnap.NextSegID
			committedStoreMeta = true
			if s.buildActive {
				s.buildExcludeStoreMeta = true
			}
		}

		if s.buildActive {
			for _, el := range touchedEligs {
				s.buildModifiedElig[el] = struct{}{}
			}
		}
		// Bump ingestEpoch before Apply commits and open cutApplyDone so
		// concurrent readers wait or retry instead of observing a torn cut
		// between Pebble and inFlightCut.
		s.ingestEpoch.Add(1)
		if s.cutApplyDone == nil {
			s.cutApplyDone = make(chan struct{})
		}
		s.scanHeadGen++
		if len(s.scanHeadFloor) > 0 {
			for _, rw := range orderRewriteList {
				if floor, ok := s.scanHeadFloor[rw.QueueID]; ok && compareScanOrderFloor(rw.AtMS, rw.ItemKey, floor) < 0 {
					s.scanHeadFloor[rw.QueueID] = scanOrderFloor{atMS: rw.AtMS, itemKey: rw.ItemKey}
				}
			}
		}
		s.recordDirtyApplyMetaLocked(s.storeMeta.AppliedWALSeq)
		if len(acc.exactDelList) > 0 {
			s.recordExactDeleteApplyMetaLocked()
		}
		cutApplySeq = s.applySeq.Load()
		newAppliedGen = max(s.appliedCutGen, cut.CutGen)
		s.metaMu.Unlock()

		committedDelRows = acc.delDBRows
		committedRewritePlans = rewritePlans
		committedOrderRewrites = orderRewriteList
		bloomDelCount = acc.bloomDelCount

		// Phase D: Write atomic Pebble batch in exact Single-Cut order:
		// 1. Deletes (0x78, 0x79, 0x7B) -> 2. BulkCancels (0x7C|0x03, 0x7C|0x05) ->
		// 3. Rewrites (0x78, 0x79, 0x7B) -> 4. Eligibility (0x7A) ->
		// 5. Manifests (0x7C|0x01) + StoreMeta (0x7C|0x04) -> 6. AppliedCutSeq (0x7C|0x08).
		if derr := acc.writeDeletes(w); derr != nil {
			return derr
		}

		var (
			bcKeyBuf  [BulkCancelKeyLen]byte
			cValBuf   [CancelValLen]byte
			wbcKeyBuf [WindowedBulkCancelKeyLen]byte
			wbcValBuf [WindowedBulkCancelValLen]byte
		)
		for _, bc := range appliedBulkC {
			k := EncodeBulkCancelKey(&bcKeyBuf, bc.ID)
			v := EncodeCancelVal(&cValBuf, bc.CancelSeq)
			if err := w.Set(k, v); err != nil {
				return err
			}
			metaBytes += uint64(len(k) + len(v))
		}
		for _, wbc := range appliedWindowedBulkC {
			k := EncodeWindowedBulkCancelKey(&wbcKeyBuf, wbc.QueueID, wbc.CancelSeq)
			v := EncodeWindowedBulkCancelVal(&wbcValBuf, wbc.StartMS, wbc.EndMS)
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
				EnqueueSeq: rw.EnqueueSeq,
				Attempt:    rw.Attempt,
				Flags:      rw.Flags,
				EncodedLen: rw.EncodedLen,
				GroupID:    rw.GroupID,
				Ref:        rw.Ref,
			})
			if err := w.Set(okBytes, ovBytes); err != nil {
				return err
			}
			schedBytes += uint64(len(okBytes) + len(ovBytes))
		}
		for _, plan := range rewritePlans {
			rw := plan.item
			if rw.GroupID != ([16]byte{}) {
				gkBytes := EncodeGroupItemKey(&gKeyBuf, rw.GroupID, rw.QueueID, rw.ItemKey, rw.EnqueueSeq)
				if err := w.Set(gkBytes, nil); err != nil {
					return err
				}
				exactBytes += uint64(len(gkBytes))
			}
			xkBytes := EncodeExactItemKey(&xKeyBuf, rw.ItemKey, rw.EnqueueSeq)
			xvBytes := EncodeExactItemVal(&xValBuf, ExactItemValue{
				QueueID:    rw.QueueID,
				AtMS:       rw.AtMS,
				Attempt:    rw.Attempt,
				Flags:      rw.Flags,
				EncodedLen: rw.EncodedLen,
				GroupID:    rw.GroupID,
				Ref:        rw.Ref,
			})
			if err := w.Set(xkBytes, xvBytes); err != nil {
				return err
			}
			exactBytes += uint64(len(xkBytes) + len(xvBytes))
		}

		eligSchedBytes, serr := writeCutEligUpdates(w, eligUpdates)
		if serr != nil {
			return serr
		}
		schedBytes += eligSchedBytes

		manMetaBytes, merr := writeCutManifests(w, manifestsToWrite)
		if merr != nil {
			return merr
		}
		metaBytes += manMetaBytes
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
		return err
	}
	if alreadyApplied {
		return s.finishAlreadyAppliedCut(ctx)
	}

	// Atomically apply all in-memory manifest, count, backlog, cancel, rewrite,
	// and watermark updates, drop inFlightCut, prune superseded unflushed items,
	// and advance flushEpoch under ONE metaMu lock now that Pebble Apply committed.
	s.metaMu.Lock()
	if registeredCutAck {
		cutAck.committed = true
		delete(s.indexedAcks, cutAck)
		registeredCutAck = false
	}
	var addedSegs map[uint64]struct{}
	for _, plan := range committedRewritePlans {
		rw := plan.item
		if plan.netNewDB {
			s.incDBCountsMetaLocked(rw.QueueID)
		} else if plan.hadOverwrite && plan.overwritePrevQueueID != rw.QueueID {
			s.decDBCountsMetaLocked(plan.overwritePrevQueueID)
			s.incDBCountsMetaLocked(rw.QueueID)
		}
		if rw.Ref.SegmentID != 0 {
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
				if addedSegs == nil {
					addedSegs = make(map[uint64]struct{})
				}
				addedSegs[rw.Ref.SegmentID] = struct{}{}
				if rw.EncodedLen > 0 {
					s.queueBacklogBytes[rw.QueueID] += int64(rw.EncodedLen)
				}
			}
			s.addSegFiltersMetaLocked(rw.Ref.SegmentID, rw.QueueID, rw.GroupID, rw.Flags)
		}
		s.addBloomMetaLocked(rw.ItemKey)
	}
	s.applyPostCommitDelRowsMetaLocked(committedDelRows)
	for segID := range addedSegs {
		s.drainDeferredManifestDecMetaLocked(segID)
	}
	for _, bc := range appliedBulkC {
		if bc.CancelSeq > s.bulkCancels[bc.ID] {
			s.bulkCancels[bc.ID] = bc.CancelSeq
		}
		if bc.CancelSeq > s.maxCancelSeq {
			s.maxCancelSeq = bc.CancelSeq
		}
	}
	for _, wbc := range appliedWindowedBulkC {
		s.addWindowedBulkCancelMetaLocked(wbc)
	}
	s.reconcileTouchedManifestsMetaLocked(committedTouchedSegs, committedWrittenManSegs)
	if committedMetaNextSegID > s.storeMeta.NextSegID {
		s.storeMeta.NextSegID = committedMetaNextSegID
	}
	if committedStoreMeta {
		s.legacyStoreMeta = false
	}
	s.appliedCutSeq = cut.CutSeq
	s.appliedCutGen = newAppliedGen
	s.appliedCutApplySeq = cutApplySeq
	if cut.CutSeq > s.durableCutSeq {
		s.durableCutSeq = cut.CutSeq
	}
	if s.inFlightCut != nil && s.inFlightCutSeq == cut.CutSeq && s.inFlightCutGen == cut.CutGen {
		s.inFlightCut = nil
		s.inFlightCutSeq = 0
		s.inFlightCutGen = 0
		s.overlayGroupCancelCount.Store(int64(s.overlayGroupCancelCountMetaLocked()))
		s.refreshWindowedBulkCancelCountMetaLocked()
	}
	// Clean up any un-flushed pendingExact/bufferedItems copies superseded by
	// remainingDeletes or cut.Rewrites (Phase 1 already pruned earlier delete chunks).
	if (len(remainingDeletes) > 0 || len(cut.Rewrites) > 0) && (len(s.bufferedItems) > 0 || len(s.pendingExact) > 0) {
		var removedPendingMinWAL bool
		for _, d := range remainingDeletes {
			if s.pruneUnflushedExactKeyMetaLocked(exactKey{queueID: d.QueueID, itemKey: d.ItemKey, enqueueSeq: d.EnqueueSeq}) {
				removedPendingMinWAL = true
			}
		}
		for _, rw := range cut.Rewrites {
			if s.pruneUnflushedExactKeyMetaLocked(exactKey{queueID: rw.QueueID, itemKey: rw.ItemKey, enqueueSeq: rw.EnqueueSeq}) {
				removedPendingMinWAL = true
			}
		}
		if removedPendingMinWAL {
			s.recomputePendingMinWALSeqMetaLocked()
		}
	}
	for _, gc := range appliedGroupC {
		s.pruneCanceledGroupMetaLocked(gc.GroupID, gc.CancelSeq)
	}
	for _, bc := range appliedBulkC {
		s.pruneCanceledBulkMetaLocked(bc.ID, bc.CancelSeq)
	}
	for _, wbc := range allWindowedBulkC {
		s.pruneCanceledWindowedBulkMetaLocked(wbc)
	}
	s.scanHeadGen++
	if len(s.scanHeadFloor) > 0 {
		for _, rw := range committedOrderRewrites {
			if floor, ok := s.scanHeadFloor[rw.QueueID]; ok && compareScanOrderFloor(rw.AtMS, rw.ItemKey, floor) < 0 {
				s.scanHeadFloor[rw.QueueID] = scanOrderFloor{atMS: rw.AtMS, itemKey: rw.ItemKey}
			}
		}
	}
	if ie := s.ingestEpoch.Load(); s.flushEpoch.Load() < ie {
		s.flushEpoch.Store(ie)
	}
	if s.cutApplyDone != nil {
		close(s.cutApplyDone)
		s.cutApplyDone = nil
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
	s.refreshWindowedBulkCancelCountMetaLocked()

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
		itemKey, enqSeq, err := DecodeExactItemKey(k)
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
			queueID:    ev.QueueID,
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

	// Step 2a: Defense-in-depth scan of Pebble 0x78 for any orphaned group row > maxSeq.
	var orphanGroups []groupKey
	low, up = familyBounds(FamilyGroup)
	if err := s.scanRange(low, up, func(k, _ []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		gid, qID, itemKey, enqSeq, err := DecodeGroupItemKey(k)
		if err != nil {
			return err
		}
		if enqSeq <= maxSeq {
			return nil
		}
		orphanGroups = append(orphanGroups, groupKey{groupID: gid, queueID: qID, itemKey: itemKey, enqueueSeq: enqSeq})
		return nil
	}); err != nil {
		return err
	}
	if len(orphanGroups) > 0 {
		if err := s.applyIndex(func(w IndexWriter) error {
			var gBuf [GroupItemKeyLen]byte
			for _, gk := range orphanGroups {
				if err := w.Delete(EncodeGroupItemKey(&gBuf, gk.groupID, gk.queueID, gk.itemKey, gk.enqueueSeq)); err != nil {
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

	type winBulkKey struct {
		queueID   uint64
		cancelSeq uint64
	}
	var purgeWinBulks []winBulkKey
	low, up = metaSubtypeBounds(MetaSubtypeWindowedBulkCancel)
	if err := s.scanRange(low, up, func(k, _ []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		qID, seq, err := DecodeWindowedBulkCancelKey(k)
		if err != nil {
			return err
		}
		if seq > maxSeq {
			purgeWinBulks = append(purgeWinBulks, winBulkKey{queueID: qID, cancelSeq: seq})
		}
		return nil
	}); err != nil {
		return err
	}

	purgedCancels := len(purgeGroups) > 0 || len(purgeBulks) > 0 || len(purgeWinBulks) > 0
	if purgedCancels {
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
			var wbBuf [WindowedBulkCancelKeyLen]byte
			for _, wb := range purgeWinBulks {
				if err := w.Delete(EncodeWindowedBulkCancelKey(&wbBuf, wb.queueID, wb.cancelSeq)); err != nil {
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
		s.metaMu.Lock()
		for _, gHash := range purgeGroups {
			delete(s.groupCancels, gHash)
		}
		s.groupCancelCount.Store(int64(len(s.groupCancels)))
		for _, qID := range purgeBulks {
			delete(s.bulkCancels, qID)
		}
		for _, wb := range purgeWinBulks {
			s.removeWindowedBulkCancelBySeqMetaLocked(wb.queueID, wb.cancelSeq)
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
		for _, rules := range s.windowedBulkCancels {
			for _, w := range rules {
				if w.CancelSeq > maxC {
					maxC = w.CancelSeq
				}
			}
		}
		s.maxCancelSeq = maxC
		s.metaMu.Unlock()
		purgedAny = true
	}

	// Clamp StoreMeta.CheckpointSeq to maxSeq when PurgeAboveSeq rolls Pebble
	// back past a previously flushed Phase-2a StoreMeta.CheckpointSeq (e.g.,
	// crash between Phase 2a SetStoreMeta and Phase 2b rename), and upgrade a
	// legacy 32-byte StoreMeta to 40 bytes on PurgeAboveSeq(0), so a later
	// split-disk crash cannot bypass RestoreFromCheckpoint's cut-divergence
	// check (A18 Fix A).
	s.metaMu.Lock()
	clampStoreMeta := s.storeMeta.CheckpointSeq > maxSeq || (maxSeq == 0 && s.legacyStoreMeta)
	s.metaMu.Unlock()
	if clampStoreMeta {
		var prevMeta, nextMeta StoreMeta
		var clamped bool
		if err := s.applyIndex(func(w IndexWriter) error {
			s.metaMu.Lock()
			if s.closed {
				s.metaMu.Unlock()
				return ErrClosed
			}
			if s.storeMeta.CheckpointSeq <= maxSeq && !(maxSeq == 0 && s.legacyStoreMeta) {
				s.metaMu.Unlock()
				return nil
			}
			prevMeta = s.storeMeta
			nextMeta = prevMeta
			if nextMeta.CheckpointSeq > maxSeq {
				nextMeta.CheckpointSeq = maxSeq
			}
			s.storeMeta = nextMeta
			clamped = true
			if s.buildActive {
				s.buildExcludeStoreMeta = true
			}
			s.recordDirtyApplyMetaLocked(nextMeta.AppliedWALSeq)
			s.metaMu.Unlock()
			var smK [StoreMetaKeyLen]byte
			var smV [StoreMetaValLen]byte
			return w.Set(EncodeStoreMetaKey(&smK), EncodeStoreMetaVal(&smV, nextMeta))
		}); err != nil {
			if clamped {
				s.metaMu.Lock()
				if s.storeMeta == nextMeta {
					s.storeMeta = prevMeta
				}
				s.metaMu.Unlock()
			}
			return err
		}
		if clamped {
			s.metaMu.Lock()
			s.legacyStoreMeta = false
			s.metaMu.Unlock()
			purgedAny = true
		}
	}

	if purgedAny {
		s.metaMu.Lock()
		clear(s.scanHeadFloor)
		s.scanHeadGen++
		s.metaMu.Unlock()
		if err := s.FlushIndex(ctx); err != nil {
			return err
		}
		if purgedCancels {
			if err := s.RebuildBloom(ctx); err != nil {
				return err
			}
		}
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

func (s *Store) effectiveGroupCancelSeqMetaLocked(groupID [16]byte) uint64 {
	if groupID == ([16]byte{}) {
		return 0
	}
	var seq uint64
	if len(s.groupCancels) > 0 {
		seq = s.groupCancels[GroupIDHash64(groupID)]
	}
	if !s.singleCutEnabled {
		return seq
	}
	if s.inFlightCut != nil {
		if v := s.inFlightCut.groupCancels[groupID]; v > seq {
			seq = v
		}
	}
	if s.activeCut != nil {
		if v := s.activeCut.groupCancels[groupID]; v > seq {
			seq = v
		}
	}
	return seq
}

// isEffectiveCanceledMetaLocked checks Pebble-committed cancels PLUS uncommitted
// inFlightCut and activeCut cancels. Used for reads and new writes (never for GC/Relocate).
func (s *Store) isEffectiveCanceledMetaLocked(queueID uint64, groupID [16]byte, enqueueSeq uint64, flags uint16) bool {
	if s.isCanceledMetaLocked(queueID, groupID, enqueueSeq, flags) {
		return true
	}
	if !s.singleCutEnabled {
		return false
	}
	if s.inFlightCut != nil {
		if bulkSeq, ok := s.inFlightCut.bulkCancels[queueID]; ok && enqueueSeq <= bulkSeq {
			return true
		}
		if s.inFlightCut.matchesWindowedBulkCancel(queueID, groupID, enqueueSeq, flags) {
			return true
		}
		if flags&queue.ItemFlagFinalize == 0 && groupID != ([16]byte{}) {
			if grpSeq, ok := s.inFlightCut.groupCancels[groupID]; ok && enqueueSeq <= grpSeq {
				return true
			}
		}
	}
	if s.activeCut != nil {
		if bulkSeq, ok := s.activeCut.bulkCancels[queueID]; ok && enqueueSeq <= bulkSeq {
			return true
		}
		if s.activeCut.matchesWindowedBulkCancel(queueID, groupID, enqueueSeq, flags) {
			return true
		}
		if flags&queue.ItemFlagFinalize == 0 && groupID != ([16]byte{}) {
			if grpSeq, ok := s.activeCut.groupCancels[groupID]; ok && enqueueSeq <= grpSeq {
				return true
			}
		}
	}
	return false
}

func (s *Store) isEffectiveGroupOrWindowCanceled(queueID uint64, groupID [16]byte, enqueueSeq uint64, flags uint16) bool {
	if flags&queue.ItemFlagFinalize != 0 {
		return false
	}
	hasGroup := groupID != ([16]byte{}) && (s.groupCancelCount.Load() > 0 || s.overlayGroupCancelCount.Load() > 0)
	hasWin := s.windowedBulkCancelCount.Load() > 0
	if !hasGroup && !hasWin {
		return false
	}
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if hasGroup {
		if grpSeq := s.effectiveGroupCancelSeqMetaLocked(groupID); grpSeq > 0 && enqueueSeq <= grpSeq {
			return true
		}
	}
	if hasWin {
		if s.matchesCommittedWindowedBulkCancelMetaLocked(queueID, groupID, enqueueSeq, flags) {
			return true
		}
		if s.singleCutEnabled {
			if s.inFlightCut != nil && s.inFlightCut.matchesWindowedBulkCancel(queueID, groupID, enqueueSeq, flags) {
				return true
			}
			if s.activeCut != nil && s.activeCut.matchesWindowedBulkCancel(queueID, groupID, enqueueSeq, flags) {
				return true
			}
		}
	}
	return false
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
	ek := exactKey{queueID: queueID, itemKey: itemKey, enqueueSeq: enqueueSeq}
	if s.activeCut != nil {
		if _, exactDel := s.activeCut.deletes[ek]; exactDel {
			return true
		}
		if s.activeCut.deleteOrderKeys[okKey] > 0 {
			return true
		}
		if qMap := s.activeCut.rewriteByQueue[queueID]; qMap != nil {
			if _, exists := qMap[okKey]; exists {
				return true
			}
		}
	}
	if s.inFlightCut != nil {
		if _, exactDel := s.inFlightCut.deletes[ek]; exactDel {
			return true
		}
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
	if s.activeCut != nil && (len(s.activeCut.groupCancels) > 0 || len(s.activeCut.bulkCancels) > 0 || s.activeCut.windowedBulkCount > 0) {
		return true
	}
	if s.inFlightCut != nil && (len(s.inFlightCut.groupCancels) > 0 || len(s.inFlightCut.bulkCancels) > 0 || s.inFlightCut.windowedBulkCount > 0) {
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
		if s.isCanceledMetaLocked(it.QueueID, it.GroupID, it.EnqueueSeq, it.Flags) {
			return false
		}
		return it.EnqueueSeq <= effCut || it.EnqueueSeq != enqueueSeq || s.isEffectiveCanceledMetaLocked(it.QueueID, it.GroupID, it.EnqueueSeq, it.Flags)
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
	ek := exactKey{queueID: e.QueueID, itemKey: e.ItemKey, enqueueSeq: e.EnqueueSeq}
	if s.isBaseItemMaskedMetaLocked(ek) {
		// Never land in base where a stale activeCut/inFlightCut delete or rewrite
		// (for example after AbortCheckpointCut) would mask and later delete ek.
		return true, false, effCut
	}
	if s.hasInMemoryOrderCollisionMetaLocked(e.QueueID, e.AtMS, e.ItemKey, e.EnqueueSeq, effCut) {
		return true, false, effCut
	}
	// Always probe Pebble 0x79 on bloom hit under Single-Cut when this queue has
	// DB rows (even when effCut == 0) so colliding writes (including changed-GroupID
	// overwrites at identical (QueueID, AtMS, ItemKey, EnqueueSeq)) route straight
	// into activeCut.rewrites instead of pendingExact. Cross-queue / changed-AtMS
	// overwrites at identical (ItemKey, EnqueueSeq) are intercepted by FlushPendingSST's
	// full-family 0x7B scan without ever issuing 0x7B point probes on follower replay.
	if s.dbQueueCount[e.QueueID] > 0 && s.bloom.Load().MayContain(e.ItemKey) {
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
			if filterCancels && s.isEffectiveCanceledMetaLocked(it.QueueID, it.GroupID, it.EnqueueSeq, it.Flags) {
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
			if filterCancels && s.isEffectiveCanceledMetaLocked(it.QueueID, it.GroupID, it.EnqueueSeq, it.Flags) {
				return ColdItem{}, false
			}
			return *it, true
		}
	}
	return ColdItem{}, false
}

// hasPebbleOrderCollision checks Pebble's 0x79 order index off metaMu (under writeMu)
// for ANY row at (queueID, atMS, itemKey) that is not yet durably canceled in Pebble 0x7C
// (covering pre-cut rows <= effCut, different-EnqueueSeq rows, and changed-GroupID
// overwrites at identical (QueueID, AtMS, ItemKey, EnqueueSeq), while preserving
// zero-0x7B-probe follower purity; cross-queue/changed-AtMS overwrites at identical
// (ItemKey, EnqueueSeq) are routed into activeCut.rewrites by FlushPendingSST).
func (s *Store) hasPebbleOrderCollision(queueID uint64, atMS int64, itemKey queue.ItemKey, enqueueSeq uint64, groupID [16]byte) (bool, error) {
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
	effCut := s.effectiveDurableCutMetaLocked()
	collides := ov.EnqueueSeq > 0 &&
		(ov.EnqueueSeq <= effCut || ov.EnqueueSeq != enqueueSeq || ov.GroupID != groupID) &&
		!s.isCanceledMetaLocked(queueID, ov.GroupID, ov.EnqueueSeq, ov.Flags)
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
		QueueID:    e.QueueID,
		AtMS:       e.AtMS,
		ItemKey:    e.ItemKey,
		EnqueueSeq: e.EnqueueSeq,
		WALSeq:     e.WALSeq,
		Attempt:    e.Attempt,
		Flags:      e.Flags,
		EncodedLen: encLen,
		GroupID:    e.GroupID,
		Ref:        ref,
	}

	s.metaMu.Lock()
	if s.closed {
		if logicalBytes > 0 {
			s.decBacklogMetaLocked(e.QueueID, uint32(logicalBytes))
		}
		s.metaMu.Unlock()
		return ColdItem{}, ErrClosed
	}
	if s.isEffectiveCanceledMetaLocked(item.QueueID, item.GroupID, item.EnqueueSeq, item.Flags) {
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
	s.addBloomMetaLocked(it.ItemKey)
	s.rewindScanHeadFloorMetaLocked(it.QueueID, it.AtMS, it.ItemKey)
	if it.Ref.SegmentID != 0 && it.Ref.SegmentID >= s.storeMeta.NextSegID {
		s.storeMeta.NextSegID = it.Ref.SegmentID + 1
	}
	if countManifest && !sameRefReplay {
		s.recordManifestAddMetaLocked(kind, it)
		s.addSegFiltersMetaLocked(it.Ref.SegmentID, it.QueueID, it.GroupID, it.Flags)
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

	// Post-cut row (enqueueSeq > effCut): remove any rewrite held in
	// activeCut.rewrites (for example due to a 4-way HasOrderCollision), then
	// return false so the caller ALSO runs direct deletion to clean up any base
	// copy in bufferedItems/pendingExact/flushingExact/Pebble.
	if prev, removed := s.activeCut.removeRewrite(ek); removed && prev != nil {
		s.dropCopyMetaLocked(prev)
		s.bloomDeletes.Add(1)
	}
	return false
}

func (s *Store) removePendingExactMetaLocked(ek exactKey, it *ColdItem) {
	s.dropCopyMetaLocked(it)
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
	storedOK := orderKey{queueID: ek.queueID, atMS: it.AtMS, itemKey: ek.itemKey}
	restoreSurvivingOrderKeyMetaLocked(s.pendingExact, s.pendingByQueue, s.pendingCountByQueue, storedOK, ek.enqueueSeq)
}
