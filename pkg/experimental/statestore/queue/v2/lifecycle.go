package queuev2

import (
	"bytes"
	"context"
	"math"
	"slices"
	"sort"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/desc"
)

const (
	// maxSeenRingTTLMS caps post-ack and post-delete idempotency retention (30m)
	// so seenRing memory stays strictly bounded.
	maxSeenRingTTLMS int64 = 30 * 60 * 1000

	// maxSeenRingEntries caps total retained seenRing entries per partition.
	maxSeenRingEntries = 1_000_000
)

type seenRingEntry struct {
	ItemKey queue.ItemKey
	ExpSec  uint32
}

// seenRing is a clockless 1-minute bucketed post-ack/post-delete idempotency
// ring synchronized as a strict leaf lockrank.QueueTombLeaf.
//
// Live entries are stored densely in `entries` with an O(1) index map `itemIdx`
// (swap-removed on prune/evict) and minute-bucket slices `buckets` so Snapshot
// is a single contiguous memmove instead of iterating a large hash map.
type seenRing struct {
	mu               lockrank.RWMutex[lockrank.QueueTombLeaf]
	nonEmpty         atomic.Bool
	maxSeenSecAtomic atomic.Uint32
	lastPrunedMinKey atomic.Uint32

	maxEntries int
	maxSeenSec uint32
	entries    []seenRingEntry
	itemIdx    map[queue.ItemKey]uint32
	buckets    map[uint32][]queue.ItemKey
}

func newSeenRing() *seenRing {
	return &seenRing{
		maxEntries: maxSeenRingEntries,
		itemIdx:    make(map[queue.ItemKey]uint32),
		buckets:    make(map[uint32][]queue.ItemKey),
	}
}

func msToSec(ms int64) uint32 {
	if ms <= 0 {
		return 0
	}
	return uint32(ms / 1000)
}

func seenExpirySec(nowMS, ttlMS int64) (uint32, bool) {
	if ttlMS <= 0 {
		return 0, false
	}
	if ttlMS > maxSeenRingTTLMS {
		ttlMS = maxSeenRingTTLMS
	}
	expMS := addClampedMS(nowMS, ttlMS)
	if expMS <= 0 {
		return 0, false
	}
	sec := uint64(expMS) / 1000
	if uint64(expMS)%1000 != 0 {
		sec++
	}
	if sec > math.MaxUint32 {
		sec = math.MaxUint32
	}
	return uint32(sec), true
}

func (r *seenRing) appendBucketLocked(mk uint32, itemKey queue.ItemKey) {
	b, exists := r.buckets[mk]
	if !exists {
		r.buckets[mk] = []queue.ItemKey{itemKey}
		if len(r.buckets) == 1 {
			curMK := r.maxSeenSec / 60
			if mk >= curMK {
				r.lastPrunedMinKey.Store(curMK)
			} else {
				r.lastPrunedMinKey.Store(mk)
			}
		} else if mk < r.lastPrunedMinKey.Load() {
			r.lastPrunedMinKey.Store(mk)
		}
		return
	}
	r.buckets[mk] = append(b, itemKey)
}

func (r *seenRing) deleteBucketLocked(mk uint32) {
	for _, id := range r.buckets[mk] {
		idx, ok := r.itemIdx[id]
		if !ok || r.entries[idx].ExpSec/60 != mk {
			continue
		}
		last := uint32(len(r.entries) - 1)
		if idx != last {
			moved := r.entries[last]
			r.entries[idx] = moved
			r.itemIdx[moved.ItemKey] = idx
		}
		r.entries = r.entries[:last]
		delete(r.itemIdx, id)
	}
	delete(r.buckets, mk)
}

func (r *seenRing) maybeShrinkEntriesLocked() {
	if len(r.entries) == 0 {
		r.entries = nil
		return
	}
	if cap(r.entries) > 4096 && len(r.entries)*4 < cap(r.entries) {
		shrunk := make([]seenRingEntry, len(r.entries))
		copy(shrunk, r.entries)
		r.entries = shrunk
	}
}

func (r *seenRing) Add(itemKey queue.ItemKey, expSec, nowSec uint32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if nowSec > r.maxSeenSec {
		r.maxSeenSec = nowSec
		r.maxSeenSecAtomic.Store(nowSec)
	}
	r.pruneLocked(r.maxSeenSec)
	if expSec <= nowSec {
		return
	}
	mk := expSec / 60
	if idx, exists := r.itemIdx[itemKey]; exists {
		oldExp := r.entries[idx].ExpSec
		if oldExp >= expSec {
			return
		}
		r.entries[idx].ExpSec = expSec
		if oldExp/60 != mk {
			r.appendBucketLocked(mk, itemKey)
		}
		return
	}
	r.evictOldestIfFullLocked()
	idx := uint32(len(r.entries))
	r.entries = append(r.entries, seenRingEntry{ItemKey: itemKey, ExpSec: expSec})
	r.itemIdx[itemKey] = idx
	r.appendBucketLocked(mk, itemKey)
	r.nonEmpty.Store(true)
}

func (r *seenRing) evictOldestIfFullLocked() {
	if r.maxEntries <= 0 || len(r.entries) < r.maxEntries {
		return
	}
	for len(r.entries) >= r.maxEntries && len(r.buckets) > 0 {
		var oldestMK uint32
		first := true
		for mk := range r.buckets {
			if first || mk < oldestMK {
				oldestMK = mk
				first = false
			}
		}
		r.deleteBucketLocked(oldestMK)
	}
	if len(r.entries) == 0 {
		r.entries = nil
		r.itemIdx = make(map[queue.ItemKey]uint32)
		r.buckets = make(map[uint32][]queue.ItemKey)
	}
}

func (r *seenRing) Contains(itemKey queue.ItemKey, nowSec uint32) bool {
	if !r.nonEmpty.Load() {
		return false
	}
	r.mu.RLock()
	idx, ok := r.itemIdx[itemKey]
	valid := ok && r.entries[idx].ExpSec > nowSec
	r.mu.RUnlock()
	return valid
}

func (r *seenRing) Prune(nowSec uint32) {
	if !r.nonEmpty.Load() {
		return
	}
	maxSec := r.maxSeenSecAtomic.Load()
	if nowSec <= maxSec && maxSec/60 <= r.lastPrunedMinKey.Load() {
		return
	}
	r.mu.Lock()
	if nowSec > r.maxSeenSec {
		r.maxSeenSec = nowSec
		r.maxSeenSecAtomic.Store(nowSec)
	}
	r.pruneLocked(r.maxSeenSec)
	r.mu.Unlock()
}

func (r *seenRing) pruneLocked(nowSec uint32) {
	if len(r.buckets) == 0 {
		if len(r.entries) > 0 || len(r.itemIdx) > 0 {
			r.entries = nil
			r.itemIdx = make(map[queue.ItemKey]uint32)
		}
		r.lastPrunedMinKey.Store(0)
		r.nonEmpty.Store(false)
		return
	}
	curMK := nowSec / 60
	if curMK <= r.lastPrunedMinKey.Load() {
		return
	}
	prunedAny := false
	for mk := range r.buckets {
		if mk < curMK {
			r.deleteBucketLocked(mk)
			prunedAny = true
		}
	}
	if len(r.entries) == 0 {
		if prunedAny {
			r.entries = nil
			r.itemIdx = make(map[queue.ItemKey]uint32)
			r.buckets = make(map[uint32][]queue.ItemKey)
		}
		r.lastPrunedMinKey.Store(0)
		r.nonEmpty.Store(false)
		return
	}
	if prunedAny {
		r.maybeShrinkEntriesLocked()
	}
	r.lastPrunedMinKey.Store(curMK)
	r.nonEmpty.Store(true)
}

func (r *seenRing) Snapshot() ([]seenRingEntry, uint32) {
	r.mu.RLock()
	cutoff := r.maxSeenSec
	if len(r.entries) == 0 {
		r.mu.RUnlock()
		return nil, cutoff
	}
	out := make([]seenRingEntry, len(r.entries))
	copy(out, r.entries)
	r.mu.RUnlock()
	return out, cutoff
}

func (r *seenRing) Restore(entries []seenRingEntry, maxSeenSec uint32) {
	r.mu.Lock()
	capHint := len(entries)
	if r.maxEntries > 0 && capHint > r.maxEntries {
		capHint = r.maxEntries
	}
	r.buckets = make(map[uint32][]queue.ItemKey)
	if capHint > 0 {
		r.entries = make([]seenRingEntry, 0, capHint)
		r.itemIdx = make(map[queue.ItemKey]uint32, capHint)
	} else {
		r.entries = nil
		r.itemIdx = make(map[queue.ItemKey]uint32)
	}
	r.maxSeenSec = maxSeenSec
	r.lastPrunedMinKey.Store(0)
	r.maxSeenSecAtomic.Store(maxSeenSec)
	for _, ent := range entries {
		if ent.ExpSec == 0 {
			continue
		}
		mk := ent.ExpSec / 60
		if idx, exists := r.itemIdx[ent.ItemKey]; exists {
			oldExp := r.entries[idx].ExpSec
			if oldExp >= ent.ExpSec {
				continue
			}
			r.entries[idx].ExpSec = ent.ExpSec
			if oldExp/60 != mk {
				r.buckets[mk] = append(r.buckets[mk], ent.ItemKey)
			}
			continue
		}
		r.evictOldestIfFullLocked()
		idx := uint32(len(r.entries))
		r.entries = append(r.entries, ent)
		r.itemIdx[ent.ItemKey] = idx
		r.buckets[mk] = append(r.buckets[mk], ent.ItemKey)
	}
	r.nonEmpty.Store(len(r.entries) > 0)
	r.mu.Unlock()
}

func (r *seenRing) Clear() {
	r.mu.Lock()
	r.entries = nil
	r.buckets = make(map[uint32][]queue.ItemKey)
	r.itemIdx = make(map[queue.ItemKey]uint32)
	r.maxSeenSec = 0
	r.maxSeenSecAtomic.Store(0)
	r.lastPrunedMinKey.Store(0)
	r.nonEmpty.Store(false)
	r.mu.Unlock()
}

// singletonLockKey identifies one scoped atomic singleton lock (Scope.L4, KeyHash).
type singletonLockKey struct {
	ScopeL4 [16]byte
	KeyHash [16]byte
}

// finalizeSpec identifies a run whose normal live job count reached 0 and
// requires a queue-generated finalize job F to be enqueued atomically.
type finalizeSpec struct {
	GroupID [16]byte
	Scope   queue.ScopePath
}

// trackedRunSnapshotItem is one counted normal item of a tracked run serialized
// in checkpoints.
type trackedRunSnapshotItem struct {
	ItemKey     queue.ItemKey
	PointerHash queue.PointerHash
}

// trackedRunSnapshot is a deterministic snapshot of one tracked run (Singleton
// and/or FinalizeOnEmpty) for checkpoint persistence and parity checks.
type trackedRunSnapshot struct {
	GroupID                   [16]byte
	Scope                     queue.ScopePath
	FinalizeOnEmpty           bool
	Finalizing                bool
	SawEnqueueWhileFinalizing bool
	HasSingleton              bool
	SingletonKey              [16]byte
	Items                     []trackedRunSnapshotItem
}

type trackedRunEntry struct {
	GroupID                   [16]byte
	Scope                     queue.ScopePath
	FinalizeOnEmpty           bool
	Finalizing                bool
	SawEnqueueWhileFinalizing bool
	HasSingleton              bool
	SingletonKey              [16]byte
	Items                     map[queue.ItemKey]queue.PointerHash
}

// runLifecycleStore maintains deterministic, WAL-replicated Singleton lock
// ownership and FinalizeOnEmpty run tracking under strict leaf lockrank.QueueTombLeaf.
type runLifecycleStore struct {
	mu              lockrank.RWMutex[lockrank.QueueTombLeaf]
	runs            map[[16]byte]*trackedRunEntry
	items           map[queue.ItemKey][16]byte
	byPtr           map[queue.PointerHash]map[queue.ItemKey]struct{}
	byScopeL4       map[[16]byte]map[[16]byte]struct{}
	locks           map[singletonLockKey][16]byte
	finalizeKeys    map[queue.ItemKey][16]byte
	digest          logicalDigest
	finalizingCount atomic.Int64
}

func newRunLifecycleStore() *runLifecycleStore {
	return &runLifecycleStore{
		runs:         make(map[[16]byte]*trackedRunEntry),
		items:        make(map[queue.ItemKey][16]byte),
		byPtr:        make(map[queue.PointerHash]map[queue.ItemKey]struct{}),
		byScopeL4:    make(map[[16]byte]map[[16]byte]struct{}),
		locks:        make(map[singletonLockKey][16]byte),
		finalizeKeys: make(map[queue.ItemKey][16]byte),
	}
}

func (r *runLifecycleStore) PendingFinalizeCount() int64 {
	return r.finalizingCount.Load()
}

func (r *runLifecycleStore) HasItem(itemKey queue.ItemKey) bool {
	r.mu.RLock()
	_, ok := r.items[itemKey]
	r.mu.RUnlock()
	return ok
}

func (r *runLifecycleStore) IsFinalizeKey(itemKey queue.ItemKey) bool {
	r.mu.RLock()
	_, ok := r.finalizeKeys[itemKey]
	r.mu.RUnlock()
	return ok
}

// TrackedRunItemKeys returns the tracked normal item keys for a FinalizeOnEmpty
// run along with its scope and finalizing status so ItemsByGroup can resolve
// cold items in O(k) without scanning unrelated cold entries.
func (r *runLifecycleStore) TrackedRunItemKeys(groupID [16]byte) (keys []queue.ItemKey, scope queue.ScopePath, finalizing bool, trackedFOE bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	run, ok := r.runs[groupID]
	if !ok || !run.FinalizeOnEmpty {
		return nil, queue.ScopePath{}, false, false
	}
	keys = make([]queue.ItemKey, 0, len(run.Items))
	for k := range run.Items {
		keys = append(keys, k)
	}
	return keys, run.Scope, run.Finalizing, true
}

func (r *runLifecycleStore) InspectRun(scopeL4, groupID [16]byte) queue.InspectRunResp {
	r.mu.RLock()
	defer r.mu.RUnlock()
	run, ok := r.runs[groupID]
	if !ok {
		return queue.InspectRunResp{}
	}
	var zero [16]byte
	if scopeL4 != zero && run.Scope.L4 != scopeL4 {
		return queue.InspectRunResp{}
	}
	return queue.InspectRunResp{
		NormalJobs:   uint32(len(run.Items)),
		Finalizing:   run.Finalizing,
		Tracked:      true,
		HasSingleton: run.HasSingleton,
	}
}

func (r *runLifecycleStore) GetSingletonRunID(lk singletonLockKey) ([16]byte, bool) {
	r.mu.RLock()
	gid, ok := r.locks[lk]
	r.mu.RUnlock()
	return gid, ok
}

func (r *runLifecycleStore) CheckCanAcquire(lk singletonLockKey, groupID [16]byte) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if run, ok := r.runs[groupID]; ok && run.Scope.L4 != lk.ScopeL4 {
		return queue.ErrInvalidArg
	}
	if owner, ok := r.locks[lk]; ok {
		if owner != groupID {
			return queue.ErrSingletonExists
		}
		return nil
	}
	if run, ok := r.runs[groupID]; ok && run.HasSingleton {
		if run.Scope.L4 != lk.ScopeL4 || run.SingletonKey != lk.KeyHash {
			return queue.ErrSingletonExists
		}
	}
	return nil
}

func (r *runLifecycleStore) commitLeaseKeepsRunAliveLocked(run *trackedRunEntry, succs []WALOp) bool {
	owner := run.GroupID
	ownerL4 := run.Scope.L4
	for i := range succs {
		s := &succs[i]
		if s.Flags&queue.ItemFlagFinalize != 0 {
			continue
		}
		if s.GroupID == owner &&
			s.Pointer.Scope.L4 == ownerL4 &&
			(run.FinalizeOnEmpty || s.HasSingletonKey || s.TrackSingleton) {
			return true
		}
	}
	return false
}

func (r *runLifecycleStore) CommitLeaseKeepsRunAlive(ackItem queue.ItemKey, succs []WALOp) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	gid, ok := r.items[ackItem]
	if !ok {
		return false
	}
	run, ok := r.runs[gid]
	if !ok {
		return false
	}
	return r.commitLeaseKeepsRunAliveLocked(run, succs)
}

func (r *runLifecycleStore) ValidateCommitLease(ackItem queue.ItemKey, ackGroupID [16]byte, succs []WALOp) error {
	hasAny := false
	for i := range succs {
		if succs[i].HasSingletonKey {
			hasAny = true
			break
		}
	}
	if !hasAny {
		return nil
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	ackReleasesLock := false
	ackFreesRun := false
	var ackReleasedLK singletonLockKey
	if gid, ok := r.items[ackItem]; ok {
		if run, rok := r.runs[gid]; rok {
			if len(run.Items) == 1 && !r.commitLeaseKeepsRunAliveLocked(run, succs) {
				ackGroupID = run.GroupID
				if run.HasSingleton {
					ackReleasesLock = true
					ackReleasedLK = singletonLockKey{ScopeL4: run.Scope.L4, KeyHash: run.SingletonKey}
				}
				if !run.FinalizeOnEmpty && !run.Finalizing {
					ackFreesRun = true
				}
			}
		}
	}

	batchLocks := make(map[singletonLockKey][16]byte)
	batchRunToLock := make(map[[16]byte]singletonLockKey)

	for i := range succs {
		if !succs[i].HasSingletonKey {
			continue
		}
		lk := singletonLockKey{
			ScopeL4: succs[i].Pointer.Scope.L4,
			KeyHash: succs[i].SingletonKeyHash,
		}
		gid := succs[i].GroupID

		if run, ok := r.runs[gid]; ok && !(ackFreesRun && gid == ackGroupID) {
			if run.Scope.L4 != lk.ScopeL4 {
				return queue.ErrInvalidArg
			}
		}

		if bOwner, ok := batchLocks[lk]; ok {
			if bOwner != gid {
				return queue.ErrSingletonExists
			}
		} else if owner, ok := r.locks[lk]; ok && !(ackReleasesLock && lk == ackReleasedLK) {
			if owner != gid {
				return queue.ErrSingletonExists
			}
		}

		if bLK, ok := batchRunToLock[gid]; ok {
			if bLK.ScopeL4 != lk.ScopeL4 {
				return queue.ErrInvalidArg
			}
			if bLK != lk {
				return queue.ErrSingletonExists
			}
		} else if run, ok := r.runs[gid]; ok && !(ackReleasesLock && gid == ackGroupID) {
			if run.HasSingleton {
				existingLK := singletonLockKey{ScopeL4: run.Scope.L4, KeyHash: run.SingletonKey}
				if existingLK != lk {
					return queue.ErrSingletonExists
				}
			}
		}

		batchLocks[lk] = gid
		batchRunToLock[gid] = lk
	}
	return nil
}

func (r *runLifecycleStore) mutateRunHeaderLocked(run *trackedRunEntry, fn func()) {
	r.digest.sub(runHeaderDigest(run))
	fn()
	r.digest.add(runHeaderDigest(run))
}

func (r *runLifecycleStore) Digest() logicalDigest {
	r.mu.RLock()
	d := r.digest
	r.mu.RUnlock()
	return d
}

func (r *runLifecycleStore) RecomputeDigest() logicalDigest {
	r.mu.RLock()
	var d logicalDigest
	for _, run := range r.runs {
		d.add(runHeaderDigest(run))
		for ik, ph := range run.Items {
			d.add(runItemDigest(run.GroupID, ik, ph))
		}
	}
	r.mu.RUnlock()
	return d
}

func (r *runLifecycleStore) allocRunLocked(groupID [16]byte, scope queue.ScopePath, finalizeOnEmpty bool) *trackedRunEntry {
	run := &trackedRunEntry{
		GroupID:         groupID,
		Scope:           scope,
		FinalizeOnEmpty: finalizeOnEmpty,
		Items:           make(map[queue.ItemKey]queue.PointerHash),
	}
	r.runs[groupID] = run
	r.finalizeKeys[queue.FinalizeItemKey(groupID)] = groupID
	sm := r.byScopeL4[scope.L4]
	if sm == nil {
		sm = make(map[[16]byte]struct{})
		r.byScopeL4[scope.L4] = sm
	}
	sm[groupID] = struct{}{}
	r.digest.add(runHeaderDigest(run))
	return run
}

func (r *runLifecycleStore) enrichRunScopeLocked(run *trackedRunEntry, scope queue.ScopePath) {
	if run.Scope.L4 != scope.L4 {
		return
	}
	var zero [16]byte
	needL1 := run.Scope.L1 == zero && scope.L1 != zero
	needL2 := run.Scope.L2 == zero && scope.L2 != zero
	needL3 := run.Scope.L3 == zero && scope.L3 != zero
	if !needL1 && !needL2 && !needL3 {
		return
	}
	r.mutateRunHeaderLocked(run, func() {
		if needL1 {
			run.Scope.L1 = scope.L1
		}
		if needL2 {
			run.Scope.L2 = scope.L2
		}
		if needL3 {
			run.Scope.L3 = scope.L3
		}
	})
}

func (r *runLifecycleStore) releaseLockOnlyLocked(run *trackedRunEntry) {
	if !run.HasSingleton {
		return
	}
	r.mutateRunHeaderLocked(run, func() {
		lk := singletonLockKey{ScopeL4: run.Scope.L4, KeyHash: run.SingletonKey}
		if owner, ok := r.locks[lk]; ok && owner == run.GroupID {
			delete(r.locks, lk)
		}
		run.HasSingleton = false
		run.SingletonKey = [16]byte{}
	})
}

func (r *runLifecycleStore) freeRunLocked(run *trackedRunEntry) {
	if len(run.Items) > 0 {
		r.clearRunItemsLocked(run)
	}
	r.digest.sub(runHeaderDigest(run))
	if run.Finalizing {
		run.Finalizing = false
		r.finalizingCount.Add(-1)
	}
	if run.HasSingleton {
		lk := singletonLockKey{ScopeL4: run.Scope.L4, KeyHash: run.SingletonKey}
		if owner, ok := r.locks[lk]; ok && owner == run.GroupID {
			delete(r.locks, lk)
		}
		run.HasSingleton = false
		run.SingletonKey = [16]byte{}
	}
	delete(r.runs, run.GroupID)
	delete(r.finalizeKeys, queue.FinalizeItemKey(run.GroupID))
	if sm := r.byScopeL4[run.Scope.L4]; sm != nil {
		delete(sm, run.GroupID)
		if len(sm) == 0 {
			delete(r.byScopeL4, run.Scope.L4)
		}
	}
}

func (r *runLifecycleStore) addItemLocked(run *trackedRunEntry, itemKey queue.ItemKey, ptrHash queue.PointerHash) bool {
	if oldGID, exists := r.items[itemKey]; exists {
		if oldGID == run.GroupID {
			r.relinkItemPtrLocked(run, itemKey, ptrHash)
			return false
		}
		if oldRun, ok := r.runs[oldGID]; ok {
			r.removeItemFromRunLocked(oldRun, itemKey, true)
			if len(oldRun.Items) == 0 {
				r.releaseLockOnlyLocked(oldRun)
				if !oldRun.Finalizing && !oldRun.FinalizeOnEmpty {
					r.freeRunLocked(oldRun)
				}
			}
		}
	}
	run.Items[itemKey] = ptrHash
	r.items[itemKey] = run.GroupID
	r.digest.add(runItemDigest(run.GroupID, itemKey, ptrHash))
	pm := r.byPtr[ptrHash]
	if pm == nil {
		pm = make(map[queue.ItemKey]struct{})
		r.byPtr[ptrHash] = pm
	}
	pm[itemKey] = struct{}{}
	return true
}

func (r *runLifecycleStore) relinkItemPtrLocked(run *trackedRunEntry, itemKey queue.ItemKey, newPtrHash queue.PointerHash) {
	oldPtrHash, ok := run.Items[itemKey]
	if !ok || oldPtrHash == newPtrHash {
		return
	}
	if pm := r.byPtr[oldPtrHash]; pm != nil {
		delete(pm, itemKey)
		if len(pm) == 0 {
			delete(r.byPtr, oldPtrHash)
		}
	}
	r.digest.sub(runItemDigest(run.GroupID, itemKey, oldPtrHash))
	run.Items[itemKey] = newPtrHash
	r.digest.add(runItemDigest(run.GroupID, itemKey, newPtrHash))
	pm := r.byPtr[newPtrHash]
	if pm == nil {
		pm = make(map[queue.ItemKey]struct{})
		r.byPtr[newPtrHash] = pm
	}
	pm[itemKey] = struct{}{}
}

func (r *runLifecycleStore) removeItemFromRunLocked(run *trackedRunEntry, itemKey queue.ItemKey, unlinkPtr bool) {
	ptrHash, ok := run.Items[itemKey]
	if !ok {
		return
	}
	r.digest.sub(runItemDigest(run.GroupID, itemKey, ptrHash))
	delete(run.Items, itemKey)
	delete(r.items, itemKey)
	if unlinkPtr {
		if pm := r.byPtr[ptrHash]; pm != nil {
			delete(pm, itemKey)
			if len(pm) == 0 {
				delete(r.byPtr, ptrHash)
			}
		}
	}
}

func (r *runLifecycleStore) clearRunItemsLocked(run *trackedRunEntry) {
	for itemKey, ptrHash := range run.Items {
		r.digest.sub(runItemDigest(run.GroupID, itemKey, ptrHash))
		delete(r.items, itemKey)
		if pm := r.byPtr[ptrHash]; pm != nil {
			delete(pm, itemKey)
			if len(pm) == 0 {
				delete(r.byPtr, ptrHash)
			}
		}
	}
	clear(run.Items)
}

func (r *runLifecycleStore) onRunReachedZeroLocked(run *trackedRunEntry, toFinalize *[]finalizeSpec) {
	r.releaseLockOnlyLocked(run)
	if run.FinalizeOnEmpty {
		if !run.Finalizing {
			r.mutateRunHeaderLocked(run, func() {
				run.Finalizing = true
				run.SawEnqueueWhileFinalizing = false
			})
			r.finalizingCount.Add(1)
			*toFinalize = append(*toFinalize, finalizeSpec{
				GroupID: run.GroupID,
				Scope:   run.Scope,
			})
		}
		return
	}
	if !run.Finalizing {
		r.freeRunLocked(run)
	}
}

// OnConfirmFinalizeOnEmpty opts groupID into FinalizeOnEmpty tracking on
// confirmed claim or ConfirmLease of a flagged Start job.
func (r *runLifecycleStore) OnConfirmFinalizeOnEmpty(
	groupID [16]byte,
	scope queue.ScopePath,
	ptrHash queue.PointerHash,
	startItemKey queue.ItemKey,
) {
	if groupID == ([16]byte{}) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if run, ok := r.runs[groupID]; ok {
		if run.Scope.L4 != scope.L4 {
			return
		}
		r.enrichRunScopeLocked(run, scope)
		if run.FinalizeOnEmpty {
			return
		}
		r.mutateRunHeaderLocked(run, func() {
			run.FinalizeOnEmpty = true
		})
		if _, already := r.items[startItemKey]; !already {
			r.addItemLocked(run, startItemKey, ptrHash)
		}
		return
	}
	run := r.allocRunLocked(groupID, scope, true)
	r.addItemLocked(run, startItemKey, ptrHash)
}

// enqueueRunUndo captures the minimal state delta applied by
// runLifecycleStore.OnEnqueue so OpEnqueueBatch mid-batch I/O errors can
// roll back singleton lock acquisition, item tracking, and finalizing flags
// on both newly created and pre-existing tracked runs.
type enqueueRunUndo struct {
	itemKey         queue.ItemKey
	groupID         [16]byte
	addedItem       bool
	acquiredLock    bool
	createdRun      bool
	prevSawWhileFin bool
}

// OnEnqueue records a newly admitted live normal item (never called for F).
func (r *runLifecycleStore) OnEnqueue(
	lk singletonLockKey,
	hasKey, trackSingleton bool,
	groupID [16]byte,
	itemKey queue.ItemKey,
	scope queue.ScopePath,
	ptrHash queue.PointerHash,
) enqueueRunUndo {
	if groupID == ([16]byte{}) {
		return enqueueRunUndo{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if !hasKey && len(r.runs) == 0 {
		return enqueueRunUndo{}
	}

	var undo enqueueRunUndo
	undo.itemKey = itemKey
	undo.groupID = groupID

	if hasKey {
		if lk.ScopeL4 != scope.L4 {
			return enqueueRunUndo{}
		}
		if owner, ok := r.locks[lk]; ok {
			if owner != groupID {
				return enqueueRunUndo{}
			}
		} else {
			if run, exists := r.runs[groupID]; exists {
				if scope.L4 != run.Scope.L4 {
					return enqueueRunUndo{}
				}
				if run.HasSingleton {
					if run.SingletonKey != lk.KeyHash {
						return enqueueRunUndo{}
					}
				} else {
					r.mutateRunHeaderLocked(run, func() {
						run.HasSingleton = true
						run.SingletonKey = lk.KeyHash
					})
					r.locks[lk] = groupID
					undo.acquiredLock = true
				}
			} else {
				run := r.allocRunLocked(groupID, scope, false)
				r.mutateRunHeaderLocked(run, func() {
					run.HasSingleton = true
					run.SingletonKey = lk.KeyHash
				})
				r.locks[lk] = groupID
				undo.createdRun = true
				undo.acquiredLock = true
			}
		}
	}

	run, tracked := r.runs[groupID]
	if !tracked {
		return undo
	}
	if scope.L4 != run.Scope.L4 {
		return undo
	}
	if !run.FinalizeOnEmpty && !hasKey && !trackSingleton {
		return undo
	}
	r.enrichRunScopeLocked(run, scope)
	undo.prevSawWhileFin = run.SawEnqueueWhileFinalizing
	if r.addItemLocked(run, itemKey, ptrHash) {
		undo.addedItem = true
		if run.Finalizing {
			r.mutateRunHeaderLocked(run, func() {
				run.SawEnqueueWhileFinalizing = true
			})
		}
	}
	return undo
}

func (r *runLifecycleStore) OnItemMoved(itemKey queue.ItemKey, newPtrHash queue.PointerHash) {
	r.mu.Lock()
	defer r.mu.Unlock()
	gid, ok := r.items[itemKey]
	if !ok {
		return
	}
	if run, rok := r.runs[gid]; rok {
		r.relinkItemPtrLocked(run, itemKey, newPtrHash)
	}
}

func (r *runLifecycleStore) OnItemRemoved(itemKey queue.ItemKey) (toFinalize []finalizeSpec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	gid, ok := r.items[itemKey]
	if !ok {
		return nil
	}
	run, rok := r.runs[gid]
	if !rok {
		delete(r.items, itemKey)
		return nil
	}
	r.removeItemFromRunLocked(run, itemKey, true)
	if len(run.Items) == 0 {
		r.onRunReachedZeroLocked(run, &toFinalize)
	}
	return toFinalize
}

func (r *runLifecycleStore) OnFinalizeAcked(groupID [16]byte) (rearmed bool, reEnqueue *finalizeSpec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	run, ok := r.runs[groupID]
	if !ok || !run.Finalizing {
		return false, nil
	}
	sawEnqueue := run.SawEnqueueWhileFinalizing
	if len(run.Items) == 0 {
		if sawEnqueue && run.FinalizeOnEmpty {
			r.mutateRunHeaderLocked(run, func() {
				run.SawEnqueueWhileFinalizing = false
			})
			spec := finalizeSpec{
				GroupID: run.GroupID,
				Scope:   run.Scope,
			}
			return false, &spec
		}
		r.freeRunLocked(run)
		return false, nil
	}
	if !run.FinalizeOnEmpty && !run.HasSingleton {
		r.clearRunItemsLocked(run)
		r.freeRunLocked(run)
		return false, nil
	}
	r.mutateRunHeaderLocked(run, func() {
		run.SawEnqueueWhileFinalizing = false
		run.Finalizing = false
	})
	r.finalizingCount.Add(-1)
	if run.FinalizeOnEmpty {
		return true, nil
	}
	return false, nil
}

func (r *runLifecycleStore) OnCancelGroup(groupID [16]byte) (toFinalize []finalizeSpec) {
	if groupID == ([16]byte{}) {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	run, ok := r.runs[groupID]
	if !ok {
		return nil
	}
	r.clearRunItemsLocked(run)
	r.onRunReachedZeroLocked(run, &toFinalize)
	return toFinalize
}

func (r *runLifecycleStore) OnCancelPointer(ptrHash queue.PointerHash) (toFinalize []finalizeSpec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	pm := r.byPtr[ptrHash]
	if len(pm) == 0 {
		return nil
	}
	delete(r.byPtr, ptrHash)
	// Sort keys for deterministic finalize emission order across replicas.
	keys := make([]queue.ItemKey, 0, len(pm))
	for k := range pm {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b queue.ItemKey) int { return a.Compare(b) })
	for _, k := range keys {
		gid, ok := r.items[k]
		if !ok {
			continue
		}
		run, rok := r.runs[gid]
		if !rok {
			delete(r.items, k)
			continue
		}
		r.removeItemFromRunLocked(run, k, false)
		if len(run.Items) == 0 {
			r.onRunReachedZeroLocked(run, &toFinalize)
		}
	}
	return toFinalize
}

func (r *runLifecycleStore) OnBulkCancel(scopeL4 [16]byte, startMS, endMS int64) (toFinalize []finalizeSpec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sm := r.byScopeL4[scopeL4]
	if len(sm) == 0 {
		return nil
	}
	gids := make([][16]byte, 0, len(sm))
	for gid := range sm {
		gids = append(gids, gid)
	}
	sort.Slice(gids, func(i, j int) bool {
		return bytes.Compare(gids[i][:], gids[j][:]) < 0
	})
	for _, gid := range gids {
		run, ok := r.runs[gid]
		if !ok {
			continue
		}
		ts := groupTimestampMS(run.GroupID)
		if ts >= startMS && ts <= endMS {
			r.clearRunItemsLocked(run)
			r.onRunReachedZeroLocked(run, &toFinalize)
		}
	}
	return toFinalize
}

func (r *runLifecycleStore) ReleaseSingleton(lk singletonLockKey, expectedGroupID [16]byte) ([16]byte, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	owner, ok := r.locks[lk]
	if !ok {
		return [16]byte{}, false
	}
	var zero [16]byte
	if expectedGroupID != zero && owner != expectedGroupID {
		return [16]byte{}, false
	}
	run, rok := r.runs[owner]
	if !rok {
		delete(r.locks, lk)
		return owner, true
	}
	r.releaseLockOnlyLocked(run)
	if !run.FinalizeOnEmpty && !run.Finalizing {
		r.clearRunItemsLocked(run)
		r.freeRunLocked(run)
	}
	return owner, true
}

func (r *runLifecycleStore) RollbackEnqueue(undo enqueueRunUndo) {
	if !undo.addedItem && !undo.acquiredLock && !undo.createdRun {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	run, ok := r.runs[undo.groupID]
	if !ok {
		return
	}
	if undo.addedItem {
		r.removeItemFromRunLocked(run, undo.itemKey, true)
		if run.SawEnqueueWhileFinalizing != undo.prevSawWhileFin {
			r.mutateRunHeaderLocked(run, func() {
				run.SawEnqueueWhileFinalizing = undo.prevSawWhileFin
			})
		}
	}
	if undo.acquiredLock {
		r.releaseLockOnlyLocked(run)
	}
	if undo.createdRun || (len(run.Items) == 0 && !run.Finalizing && !run.FinalizeOnEmpty && !run.HasSingleton) {
		r.freeRunLocked(run)
	}
}

func (r *runLifecycleStore) TrackedRunCount() int {
	r.mu.RLock()
	n := len(r.runs)
	r.mu.RUnlock()
	return n
}

// ReconcileDrainedRuns removes stale non-finalizing tracked runs once the
// partition is completely drained (or empty orphan runs with no items/locks),
// without mutating logical queue state off-WAL.
func (r *runLifecycleStore) ReconcileDrainedRuns(partitionEmpty bool) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.runs) == 0 {
		return 0
	}
	removed := 0
	for _, run := range r.runs {
		if partitionEmpty && !run.Finalizing && !run.FinalizeOnEmpty && !run.HasSingleton {
			r.clearRunItemsLocked(run)
			r.freeRunLocked(run)
			removed++
			continue
		}
		if len(run.Items) == 0 && !run.Finalizing && !run.FinalizeOnEmpty && !run.HasSingleton {
			r.freeRunLocked(run)
			removed++
		}
	}
	return removed
}

func (r *runLifecycleStore) Clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	clear(r.runs)
	clear(r.items)
	clear(r.byPtr)
	clear(r.byScopeL4)
	clear(r.locks)
	clear(r.finalizeKeys)
	r.digest = logicalDigest{}
	r.finalizingCount.Store(0)
}

func (r *runLifecycleStore) Snapshot() []trackedRunSnapshot {
	r.mu.RLock()
	if len(r.runs) == 0 {
		r.mu.RUnlock()
		return nil
	}
	out := make([]trackedRunSnapshot, 0, len(r.runs))
	for _, run := range r.runs {
		items := make([]trackedRunSnapshotItem, 0, len(run.Items))
		for ik, ph := range run.Items {
			items = append(items, trackedRunSnapshotItem{ItemKey: ik, PointerHash: ph})
		}
		slices.SortFunc(items, func(a, b trackedRunSnapshotItem) int {
			return a.ItemKey.Compare(b.ItemKey)
		})
		out = append(out, trackedRunSnapshot{
			GroupID:                   run.GroupID,
			Scope:                     run.Scope,
			FinalizeOnEmpty:           run.FinalizeOnEmpty,
			Finalizing:                run.Finalizing,
			SawEnqueueWhileFinalizing: run.SawEnqueueWhileFinalizing,
			HasSingleton:              run.HasSingleton,
			SingletonKey:              run.SingletonKey,
			Items:                     items,
		})
	}
	r.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		return bytes.Compare(out[i].GroupID[:], out[j].GroupID[:]) < 0
	})
	return out
}

func (r *runLifecycleStore) Restore(snaps []trackedRunSnapshot) {
	r.mu.Lock()
	defer r.mu.Unlock()
	clear(r.runs)
	clear(r.items)
	clear(r.byPtr)
	clear(r.byScopeL4)
	clear(r.locks)
	clear(r.finalizeKeys)
	r.digest = logicalDigest{}

	var finCount int64
	for _, s := range snaps {
		run := r.allocRunLocked(s.GroupID, s.Scope, s.FinalizeOnEmpty)
		if s.Finalizing || s.SawEnqueueWhileFinalizing || s.HasSingleton {
			r.mutateRunHeaderLocked(run, func() {
				run.Finalizing = s.Finalizing
				run.SawEnqueueWhileFinalizing = s.SawEnqueueWhileFinalizing
				if s.HasSingleton {
					run.HasSingleton = true
					run.SingletonKey = s.SingletonKey
				}
			})
		}
		if s.Finalizing {
			finCount++
		}
		if s.HasSingleton {
			r.locks[singletonLockKey{ScopeL4: s.Scope.L4, KeyHash: s.SingletonKey}] = s.GroupID
		}
		for _, it := range s.Items {
			r.addItemLocked(run, it.ItemKey, it.PointerHash)
		}
	}
	r.finalizingCount.Store(finCount)
}

// Public Partition APIs for Singleton locks & FinalizeOnEmpty run inspection.

// GetSingletonRunID returns the GroupID that currently owns the singleton lock
// (scopeL4, keyHash), or (zero, false, nil) if not held.
func (p *Partition) GetSingletonRunID(scopeL4, keyHash [16]byte) ([16]byte, bool, error) {
	if p.closedAtomic.Load() {
		return [16]byte{}, false, queue.ErrClosed
	}
	gid, ok := p.runs.GetSingletonRunID(singletonLockKey{ScopeL4: scopeL4, KeyHash: keyHash})
	return gid, ok, nil
}

// ReleaseSingleton atomically releases the singleton lock (req.ScopeL4,
// req.KeyHash) via a replicated OpReleaseSingleton WAL mutation. When
// req.ExpectedGroupID is non-zero, release performs a CAS against the owner.
func (p *Partition) ReleaseSingleton(ctx context.Context, req queue.ReleaseSingletonReq) ([16]byte, bool, error) {
	if p.closedAtomic.Load() {
		return [16]byte{}, false, queue.ErrClosed
	}
	if p.Role() != RolePrimary {
		return [16]byte{}, false, ErrNotPrimary
	}
	op := WALOp{
		Kind:             OpReleaseSingleton,
		NowMS:            p.clock.NowMS(),
		ScopeID:          req.ScopeL4,
		SingletonKeyHash: req.KeyHash,
		GroupID:          req.ExpectedGroupID,
	}
	out, err := p.submitPrimaryOps(ctx, []WALOp{op})
	if err != nil {
		return [16]byte{}, false, err
	}
	if out.err != nil {
		return [16]byte{}, false, out.err
	}
	return out.singletonPrevGroupID, out.singletonReleased, nil
}

// InspectRun returns the exact WAL-tracked state of groupID (optionally
// filtered by non-zero scopeL4). Returns Tracked: false when untracked.
func (p *Partition) InspectRun(scopeL4, groupID [16]byte) queue.InspectRunResp {
	if p.closedAtomic.Load() {
		return queue.InspectRunResp{}
	}
	return p.runs.InspectRun(scopeL4, groupID)
}

// InspectTrackedRun returns the exact WAL-tracked state of groupID, returning
// queue.ErrRunNotTracked if groupID is not tracked under scopeL4.
func (p *Partition) InspectTrackedRun(scopeL4, groupID [16]byte) (queue.InspectRunResp, error) {
	if p.closedAtomic.Load() {
		return queue.InspectRunResp{}, queue.ErrClosed
	}
	resp := p.runs.InspectRun(scopeL4, groupID)
	if !resp.Tracked {
		return queue.InspectRunResp{}, queue.ErrRunNotTracked
	}
	return resp, nil
}

// Internal deterministic apply helpers for OpReleaseSingleton and FinalizeOnEmpty.

func (p *Partition) applyReleaseSingletonLocked(op *WALOp, out *applyOutcome) {
	lk := singletonLockKey{ScopeL4: op.ScopeID, KeyHash: op.SingletonKeyHash}
	prev, released := p.runs.ReleaseSingleton(lk, op.GroupID)
	if out != nil {
		out.singletonPrevGroupID = prev
		out.singletonReleased = released
	}
}

func (p *Partition) commitFinalizeSpecsLocked(
	ctx context.Context,
	opSeq partition.PartitionSeq,
	walSeq uint64,
	nowMS int64,
	specs []finalizeSpec,
	notifications *[]readyNotification,
) error {
	if len(specs) == 0 {
		return nil
	}
	atMS := nowMS
	if atMS <= 0 {
		atMS = p.lastAppliedNowMS
	}
	for _, spec := range specs {
		if err := p.insertFinalizeItemLocked(ctx, opSeq, walSeq, atMS, spec, notifications); err != nil {
			return err
		}
	}
	return nil
}

// insertFinalizeItemLocked deterministically inserts the queue-generated
// finalize job F for spec onto FinalizePointer(spec.Scope). Prefers hot Arena
// storage and falls back to coldstore when Arena is at capacity so F is never
// lost or rejected. Caller holds p.commitMu.
func (p *Partition) insertFinalizeItemLocked(
	ctx context.Context,
	opSeq partition.PartitionSeq,
	walSeq uint64,
	atMS int64,
	spec finalizeSpec,
	notifications *[]readyNotification,
) error {
	ptr := queue.FinalizePointer(spec.Scope)
	itemID := queue.FinalizeItemID(spec.GroupID)
	itemKey := queue.FinalizeItemKey(spec.GroupID)

	if p.inProg.Contains(itemKey) {
		return nil
	}

	encoded := encodeItemBody(itemBody{
		Flags:   queue.ItemFlagFinalize,
		GroupID: spec.GroupID,
		ItemID:  itemID,
	})

	st := &p.stripes[ptr.StripeIndex()]
	st.mu.Lock()
	h, d, _, _, err := p.getOrCreatePointerLocked(st, ptr, false)
	if err != nil {
		st.mu.Unlock()
		return err
	}
	if exists, _ := st.store.HasID(h, itemKey); exists {
		st.mu.Unlock()
		return nil
	}
	qid := d.QueueID()
	packedQID := packQID(int(ptr.StripeIndex()), qid)

	routeCold := false
	hotHandle, allocErr := p.arena.Alloc(ptr.Scope.L1, encoded)
	if allocErr != nil {
		routeCold = true
	}

	if !routeCold {
		hi := desc.HotItem{
			AtMS:       atMS,
			EnqueueSeq: uint64(opSeq),
			LastMutSeq: uint64(opSeq),
			PayloadRef: uint64(hotHandle),
			ItemKey:    itemKey,
			GroupID:    spec.GroupID,
			Flags:      uint8(queue.ItemFlagFinalize & 0xFF),
		}
		if err := p.pushHotLocked(st, h, hi); err != nil {
			p.arena.Free(hotHandle)
			st.mu.Unlock()
			return err
		}
		st.store.TouchLRU(h)
		p.itemPtrHint.Set(itemKey, packedQID)
		p.recordPointerReadyNotificationLocked(st, h, d, ptr, notifications)
		st.mu.Unlock()
		p.tracker.addGroupItem(packedQID, ptr.Scope.L4, spec.GroupID)
		p.noteHotUncheckpointedLocked(walSeq)
		return nil
	}
	st.mu.Unlock()

	if _, serr := p.cold.PutDirectCold(ctx, coldstore.SpillEntry{
		QueueID:    qid,
		AtMS:       atMS,
		ItemKey:    itemKey,
		EnqueueSeq: uint64(opSeq),
		MutSeq:     uint64(opSeq),
		WALSeq:     walSeq,
		Flags:      queue.ItemFlagFinalize,
		EncodedLen: uint32(len(encoded)),
		GroupID:    spec.GroupID,
		Payload:    encoded,
	}); serr != nil {
		return serr
	}

	st.coldRewriteGen.Add(1)
	st.mu.Lock()
	if h2, d2, ok := st.store.LookupByID(qid); ok {
		coldCnt := d2.ColdCount() + 1
		coldMin, coldHeadSeq, hasCold := st.store.ColdMeta(h2)
		coldMin, coldHeadSeq = updateColdMin(coldMin, coldHeadSeq, hasCold, atMS, uint64(opSeq))
		_ = p.setColdStateLocked(st, h2, d2, coldCnt, coldMin, coldHeadSeq)
		p.recordPointerReadyNotificationLocked(st, h2, d2, ptr, notifications)
	}
	st.mu.Unlock()
	p.tracker.addGroupItem(packedQID, ptr.Scope.L4, spec.GroupID)
	p.noteHotUncheckpointedLocked(walSeq)
	return nil
}

// isFinalizeItem reports whether an item with the given coordinates is a
// queue-generated finalize job F, immune to cancellation, deletion, and drop limits.
func isFinalizeItem(flags uint16, ptr queue.PointerKey, groupID [16]byte, itemKey queue.ItemKey) bool {
	if flags&queue.ItemFlagFinalize != 0 || queue.IsFinalizePointer(ptr) {
		return true
	}
	if groupID != ([16]byte{}) && queue.IsFinalizeItemKey(groupID, itemKey) {
		return true
	}
	return false
}

func isFinalizeHotItem(ptr queue.PointerKey, hi desc.HotItem) bool {
	if queue.IsFinalizePointer(ptr) {
		return true
	}
	return hi.GroupID != ([16]byte{}) && queue.IsFinalizeItemKey(hi.GroupID, hi.ItemKey)
}

func clampParkWakeAtMS(nowMS, wakeAtMS, ttlMS, maxParkTTLMS int64) int64 {
	wake := wakeAtMS
	if wake <= 0 {
		ttl := ttlMS
		if ttl <= 0 {
			ttl = maxParkTTLMS
		}
		wake = addClampedMS(nowMS, ttl)
	}
	if maxWake := addClampedMS(nowMS, maxParkTTLMS); wake > maxWake {
		wake = maxWake
	}
	if wake < nowMS {
		wake = nowMS
	}
	return wake
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func minUint16Attempt(att uint32) uint16 {
	return uint16(min(att, math.MaxUint16))
}
