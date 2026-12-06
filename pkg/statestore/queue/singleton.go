package queue

import (
	"bytes"
	"fmt"
	"sort"
	"sync"

	"github.com/inngest/inngest/pkg/statestore/coldqueue"
)

// HashSingletonKey computes the deterministic 128-bit hash of an opaque
// singleton key string using the same 128-bit xxh3 scheme as HashItemID.
func HashSingletonKey(key string) [16]byte {
	return HashItemID([]byte(key))
}

type singletonLockKey struct {
	ScopeL4 [16]byte
	KeyHash [16]byte
}

type singletonItemRef struct {
	Scope       ScopePath
	PointerHash coldqueue.PointerHash
	AtMS        int64
	EnqueueLSN  uint64
}

// SingletonSnapshotItem is one live non-system queue item tracked under a
// singleton lock in a checkpoint or test snapshot.
type SingletonSnapshotItem struct {
	ItemIDHash  ItemKey
	Scope       ScopePath
	PointerHash coldqueue.PointerHash
	AtMS        int64
	EnqueueLSN  uint64
}

// SingletonSnapshotEntry is one deterministically ordered singleton lock entry
// serialized in 0x13 checkpoints and compared across replicas.
type SingletonSnapshotEntry struct {
	ScopeL4 [16]byte
	KeyHash [16]byte
	GroupID [16]byte
	Items   []SingletonSnapshotItem
}

// singletonTracker maintains deterministic, WAL-replicated atomic singleton
// locks per queue shard. It is NEVER modified by non-WAL cold tiering
// operations (spill, refill, TrimDeadHead, TrimDeadWheel, Defrag, Scrub).
//
// singletonTracker.mu is a strict leaf RWMutex (never acquires any other lock).
type singletonTracker struct {
	mu        sync.RWMutex
	locks     map[singletonLockKey][16]byte
	runToLock map[[16]byte]singletonLockKey
	runItems  map[[16]byte]map[ItemKey]singletonItemRef
	itemToRun map[ItemKey][16]byte
	ptrItems  map[coldqueue.PointerHash]map[ItemKey]struct{}
}

func newSingletonTracker() *singletonTracker {
	return &singletonTracker{
		locks:     make(map[singletonLockKey][16]byte),
		runToLock: make(map[[16]byte]singletonLockKey),
		runItems:  make(map[[16]byte]map[ItemKey]singletonItemRef),
		itemToRun: make(map[ItemKey][16]byte),
		ptrItems:  make(map[coldqueue.PointerHash]map[ItemKey]struct{}),
	}
}

// CheckCanAcquire checks whether groupID can hold lk without mutating state.
// Returns ErrSingletonExists if lk is held by a different groupID, or if
// groupID already holds a different singleton lock key.
func (s *singletonTracker) CheckCanAcquire(lk singletonLockKey, groupID [16]byte) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if owner, ok := s.locks[lk]; ok {
		if owner != groupID {
			return ErrSingletonExists
		}
		return nil
	}
	if existingLK, ok := s.runToLock[groupID]; ok && existingLK != lk {
		return ErrSingletonExists
	}
	return nil
}

// ValidateCommitLease checks whether all successor mutations in an atomic
// CommitLease can acquire their requested singleton locks, accounting for
// whether acking ackItem will release its lock and checking intra-batch
// conflicts between successors.
func (s *singletonTracker) ValidateCommitLease(ackItem ItemKey, ackGroupID [16]byte, succs []Mutation) error {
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

	s.mu.RLock()
	defer s.mu.RUnlock()

	// Determine whether acking ackItem releases ackGroupID's lock.
	ackReleasesLock := false
	var ackReleasedLK singletonLockKey
	if owner, ok := s.itemToRun[ackItem]; ok {
		if items := s.runItems[owner]; len(items) == 1 {
			keptAlive := false
			for i := range succs {
				if succs[i].GroupID == owner && (succs[i].HasSingletonKey || succs[i].TrackSingleton) {
					keptAlive = true
					break
				}
			}
			if !keptAlive {
				ackReleasesLock = true
				ackReleasedLK = s.runToLock[owner]
				ackGroupID = owner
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

		// Check effective current owner of lk.
		if bOwner, ok := batchLocks[lk]; ok {
			if bOwner != gid {
				return ErrSingletonExists
			}
		} else if owner, ok := s.locks[lk]; ok && !(ackReleasesLock && lk == ackReleasedLK) {
			if owner != gid {
				return ErrSingletonExists
			}
		}

		// Check effective current lock held by gid.
		if bLK, ok := batchRunToLock[gid]; ok {
			if bLK != lk {
				return ErrSingletonExists
			}
		} else if existingLK, ok := s.runToLock[gid]; ok && !(ackReleasesLock && gid == ackGroupID) {
			if existingLK != lk {
				return ErrSingletonExists
			}
		}

		batchLocks[lk] = gid
		batchRunToLock[gid] = lk
	}
	return nil
}

// OnEnqueue records a newly admitted live item. Caller MUST only invoke this
// AFTER duplicate, seenRing, tombstone, and CheckCanAcquire checks pass AND
// the item is inserted into the queue.
func (s *singletonTracker) OnEnqueue(
	lk singletonLockKey,
	hasKey, track bool,
	groupID [16]byte,
	itemHash ItemKey,
	scope ScopePath,
	ptrHash coldqueue.PointerHash,
	atMS int64,
	enqLSN uint64,
) {
	if !hasKey && !track {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if hasKey {
		if owner, ok := s.locks[lk]; ok {
			if owner != groupID {
				return
			}
		} else {
			if existingLK, ok := s.runToLock[groupID]; ok && existingLK != lk {
				return
			}
			s.locks[lk] = groupID
			s.runToLock[groupID] = lk
		}
	}

	if _, holds := s.runToLock[groupID]; !holds {
		return
	}

	// If itemHash was somehow already indexed under an old pointer, detach old ptr index first.
	if oldRun, existed := s.itemToRun[itemHash]; existed {
		if oldRef, ok := s.runItems[oldRun][itemHash]; ok && oldRef.PointerHash != ptrHash {
			s.deletePtrItemLocked(oldRef.PointerHash, itemHash)
		}
		if oldRun != groupID {
			s.removeItemLocked(itemHash)
		}
	}

	items := s.runItems[groupID]
	if items == nil {
		items = make(map[ItemKey]singletonItemRef, 2)
		s.runItems[groupID] = items
	}
	items[itemHash] = singletonItemRef{
		Scope:       scope,
		PointerHash: ptrHash,
		AtMS:        atMS,
		EnqueueLSN:  enqLSN,
	}
	s.itemToRun[itemHash] = groupID

	pm := s.ptrItems[ptrHash]
	if pm == nil {
		pm = make(map[ItemKey]struct{}, 2)
		s.ptrItems[ptrHash] = pm
	}
	pm[itemHash] = struct{}{}
}

// OnItemMoved updates a tracked item's Scope, PointerHash, and AtMS in place
// (used by Requeue and non-delete MutateItemByID). It never releases a lock.
func (s *singletonTracker) OnItemMoved(itemHash ItemKey, scope ScopePath, ptrHash coldqueue.PointerHash, atMS int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	runID, ok := s.itemToRun[itemHash]
	if !ok {
		return
	}
	items := s.runItems[runID]
	ref, ok := items[itemHash]
	if !ok {
		return
	}
	if ref.PointerHash != ptrHash {
		s.deletePtrItemLocked(ref.PointerHash, itemHash)
		pm := s.ptrItems[ptrHash]
		if pm == nil {
			pm = make(map[ItemKey]struct{}, 2)
			s.ptrItems[ptrHash] = pm
		}
		pm[itemHash] = struct{}{}
	}
	ref.Scope = scope
	ref.PointerHash = ptrHash
	ref.AtMS = atMS
	items[itemHash] = ref
}

// OnItemRemoved idempotently removes itemHash from singleton tracking and
// atomically releases the owning group's singleton lock iff its tracked item
// set becomes empty.
func (s *singletonTracker) OnItemRemoved(itemHash ItemKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeItemLocked(itemHash)
}

func (s *singletonTracker) removeItemLocked(itemHash ItemKey) {
	runID, ok := s.itemToRun[itemHash]
	if !ok {
		return
	}
	delete(s.itemToRun, itemHash)
	if items := s.runItems[runID]; items != nil {
		if ref, exists := items[itemHash]; exists {
			s.deletePtrItemLocked(ref.PointerHash, itemHash)
			delete(items, itemHash)
		}
		if len(items) == 0 {
			delete(s.runItems, runID)
			if lk, hasLK := s.runToLock[runID]; hasLK {
				delete(s.runToLock, runID)
				if curOwner, ok := s.locks[lk]; ok && curOwner == runID {
					delete(s.locks, lk)
				}
			}
		}
	}
}

func (s *singletonTracker) deletePtrItemLocked(ptrHash coldqueue.PointerHash, itemHash ItemKey) {
	if pm := s.ptrItems[ptrHash]; pm != nil {
		delete(pm, itemHash)
		if len(pm) == 0 {
			delete(s.ptrItems, ptrHash)
		}
	}
}

// OnCancelGroup removes all tracked items belonging to groupID and releases
// groupID's singleton lock atomically.
func (s *singletonTracker) OnCancelGroup(groupID [16]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearRunLocked(groupID)
}

func (s *singletonTracker) clearRunLocked(groupID [16]byte) {
	if items := s.runItems[groupID]; items != nil {
		for itemHash, ref := range items {
			delete(s.itemToRun, itemHash)
			s.deletePtrItemLocked(ref.PointerHash, itemHash)
		}
		delete(s.runItems, groupID)
	}
	if lk, ok := s.runToLock[groupID]; ok {
		delete(s.runToLock, groupID)
		if curOwner, ok := s.locks[lk]; ok && curOwner == groupID {
			delete(s.locks, lk)
		}
	}
}

// OnCancelPointer removes all tracked items on ptrHash in O(k) and releases
// any group's singleton lock whose tracked item set becomes empty.
func (s *singletonTracker) OnCancelPointer(ptrHash coldqueue.PointerHash) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pm := s.ptrItems[ptrHash]
	if len(pm) == 0 {
		return
	}
	delete(s.ptrItems, ptrHash)
	for itemHash := range pm {
		runID, ok := s.itemToRun[itemHash]
		if !ok {
			continue
		}
		delete(s.itemToRun, itemHash)
		if items := s.runItems[runID]; items != nil {
			delete(items, itemHash)
			if len(items) == 0 {
				delete(s.runItems, runID)
				if lk, hasLK := s.runToLock[runID]; hasLK {
					delete(s.runToLock, runID)
					if curOwner, ok := s.locks[lk]; ok && curOwner == runID {
						delete(s.locks, lk)
					}
				}
			}
		}
	}
}

// OnBulkCancel removes every tracked item matching the exact BulkCancel
// predicate used by applyBulkCancelLocked (Scope.L4 == groupScope,
// EnqueueLSN <= maxEnqLSN, and GroupTimestampMS(groupID) in [startMS, endMS]),
// releasing any group's singleton lock whose tracked item set becomes empty.
func (s *singletonTracker) OnBulkCancel(groupScope [16]byte, startMS, endMS int64, maxEnqLSN uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.runItems) == 0 {
		return
	}
	var toRemove []ItemKey
	for runID, items := range s.runItems {
		ts := coldqueue.GroupTimestampMS(runID)
		if ts < startMS || ts > endMS {
			continue
		}
		for itemHash, ref := range items {
			if ref.Scope.L4 == groupScope && ref.EnqueueLSN <= maxEnqLSN {
				toRemove = append(toRemove, itemHash)
			}
		}
	}
	for _, itemHash := range toRemove {
		s.removeItemLocked(itemHash)
	}
}

// GetRunID returns the GroupID currently holding lk, if any.
func (s *singletonTracker) GetRunID(lk singletonLockKey) ([16]byte, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	owner, ok := s.locks[lk]
	return owner, ok
}

// ReleaseRunID atomically releases lk if held (and if expectedGroupID is zero
// or matches the current owner), returning the previous owner and true when
// released.
func (s *singletonTracker) ReleaseRunID(lk singletonLockKey, expectedGroupID [16]byte) ([16]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	owner, ok := s.locks[lk]
	if !ok {
		return [16]byte{}, false
	}
	var zero [16]byte
	if expectedGroupID != zero && owner != expectedGroupID {
		return [16]byte{}, false
	}
	s.clearRunLocked(owner)
	return owner, true
}

// Clear resets all singleton lock state.
func (s *singletonTracker) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.locks)
	clear(s.runToLock)
	clear(s.runItems)
	clear(s.itemToRun)
	clear(s.ptrItems)
}

// Snapshot returns a deterministically sorted, lossless copy of all held
// singleton locks and their tracked items. Never filters or mutates state.
func (s *singletonTracker) Snapshot() []SingletonSnapshotEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.locks) == 0 {
		return nil
	}
	out := make([]SingletonSnapshotEntry, 0, len(s.locks))
	for lk, owner := range s.locks {
		itemsMap := s.runItems[owner]
		items := make([]SingletonSnapshotItem, 0, len(itemsMap))
		for ih, ref := range itemsMap {
			items = append(items, SingletonSnapshotItem{
				ItemIDHash:  ih,
				Scope:       ref.Scope,
				PointerHash: ref.PointerHash,
				AtMS:        ref.AtMS,
				EnqueueLSN:  ref.EnqueueLSN,
			})
		}
		sort.Slice(items, func(i, j int) bool {
			return bytes.Compare(items[i].ItemIDHash[:], items[j].ItemIDHash[:]) < 0
		})
		out = append(out, SingletonSnapshotEntry{
			ScopeL4: lk.ScopeL4,
			KeyHash: lk.KeyHash,
			GroupID: owner,
			Items:   items,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if c := bytes.Compare(out[i].ScopeL4[:], out[j].ScopeL4[:]); c != 0 {
			return c < 0
		}
		return bytes.Compare(out[i].KeyHash[:], out[j].KeyHash[:]) < 0
	})
	return out
}

// Restore replaces all singleton tracker state from a checkpoint snapshot and
// verifies full structural bijection and secondary index invariants.
func (s *singletonTracker) Restore(entries []SingletonSnapshotEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.locks)
	clear(s.runToLock)
	clear(s.runItems)
	clear(s.itemToRun)
	clear(s.ptrItems)

	for i := range entries {
		e := &entries[i]
		if len(e.Items) == 0 {
			clear(s.locks)
			clear(s.runToLock)
			clear(s.runItems)
			clear(s.itemToRun)
			clear(s.ptrItems)
			return fmt.Errorf("statestore/queue: singleton snapshot entry %d has 0 items: %w", i, errBadCheckpoint)
		}
		lk := singletonLockKey{ScopeL4: e.ScopeL4, KeyHash: e.KeyHash}
		if _, dup := s.locks[lk]; dup {
			clear(s.locks)
			clear(s.runToLock)
			clear(s.runItems)
			clear(s.itemToRun)
			clear(s.ptrItems)
			return fmt.Errorf("statestore/queue: duplicate singleton lock key in snapshot: %w", errBadCheckpoint)
		}
		if _, dup := s.runToLock[e.GroupID]; dup {
			clear(s.locks)
			clear(s.runToLock)
			clear(s.runItems)
			clear(s.itemToRun)
			clear(s.ptrItems)
			return fmt.Errorf("statestore/queue: duplicate singleton groupID in snapshot: %w", errBadCheckpoint)
		}
		s.locks[lk] = e.GroupID
		s.runToLock[e.GroupID] = lk
		items := make(map[ItemKey]singletonItemRef, len(e.Items))
		s.runItems[e.GroupID] = items
		for j := range e.Items {
			it := &e.Items[j]
			if _, dup := s.itemToRun[it.ItemIDHash]; dup {
				clear(s.locks)
				clear(s.runToLock)
				clear(s.runItems)
				clear(s.itemToRun)
				clear(s.ptrItems)
				return fmt.Errorf("statestore/queue: duplicate singleton item in snapshot: %w", errBadCheckpoint)
			}
			items[it.ItemIDHash] = singletonItemRef{
				Scope:       it.Scope,
				PointerHash: it.PointerHash,
				AtMS:        it.AtMS,
				EnqueueLSN:  it.EnqueueLSN,
			}
			s.itemToRun[it.ItemIDHash] = e.GroupID
			pm := s.ptrItems[it.PointerHash]
			if pm == nil {
				pm = make(map[ItemKey]struct{}, 2)
				s.ptrItems[it.PointerHash] = pm
			}
			pm[it.ItemIDHash] = struct{}{}
		}
	}
	return nil
}

// Equal reports whether s and other have bit-for-bit identical singleton state.
func (s *singletonTracker) Equal(other *singletonTracker) bool {
	if s == other {
		return true
	}
	if s == nil || other == nil {
		return false
	}
	a := s.Snapshot()
	b := other.Snapshot()
	return SingletonSnapshotsEqual(a, b)
}

// SingletonSnapshotsEqual reports whether two sorted SingletonSnapshotEntry
// slices are bit-for-bit identical.
func SingletonSnapshotsEqual(a, b []SingletonSnapshotEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ScopeL4 != b[i].ScopeL4 || a[i].KeyHash != b[i].KeyHash || a[i].GroupID != b[i].GroupID {
			return false
		}
		if len(a[i].Items) != len(b[i].Items) {
			return false
		}
		for j := range a[i].Items {
			if a[i].Items[j] != b[i].Items[j] {
				return false
			}
		}
	}
	return true
}

// VerifyInvariants checks exact bijection between locks and runToLock,
// len(runItems[owner]) > 0 for every held lock, and exact consistency of
// itemToRun and ptrItems secondary indices.
func (s *singletonTracker) VerifyInvariants() error {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if len(s.locks) != len(s.runToLock) {
		return fmt.Errorf("singleton bijection violated: len(locks)=%d != len(runToLock)=%d", len(s.locks), len(s.runToLock))
	}
	if len(s.locks) != len(s.runItems) {
		return fmt.Errorf("singleton live items violated: len(locks)=%d != len(runItems)=%d", len(s.locks), len(s.runItems))
	}
	for lk, owner := range s.locks {
		gotLK, ok := s.runToLock[owner]
		if !ok || gotLK != lk {
			return fmt.Errorf("singleton bijection violated for key=%x owner=%x (runToLock ok=%v got=%x)", lk.KeyHash, owner, ok, gotLK.KeyHash)
		}
		items := s.runItems[owner]
		if len(items) == 0 {
			return fmt.Errorf("singleton lock held with 0 live items: key=%x owner=%x", lk.KeyHash, owner)
		}
	}
	totalItems := 0
	for owner, items := range s.runItems {
		if _, ok := s.runToLock[owner]; !ok {
			return fmt.Errorf("singleton runItems entry has no lock: owner=%x", owner)
		}
		if len(items) == 0 {
			return fmt.Errorf("singleton runItems entry is empty: owner=%x", owner)
		}
		for ih, ref := range items {
			totalItems++
			if gotOwner, ok := s.itemToRun[ih]; !ok || gotOwner != owner {
				return fmt.Errorf("singleton itemToRun mismatch for item=%x: got=%x ok=%v want=%x", ih, gotOwner, ok, owner)
			}
			pm := s.ptrItems[ref.PointerHash]
			if _, ok := pm[ih]; !ok {
				return fmt.Errorf("singleton ptrItems missing item=%x on ptr=%x", ih, ref.PointerHash)
			}
		}
	}
	if len(s.itemToRun) != totalItems {
		return fmt.Errorf("singleton itemToRun count=%d != total runItems=%d", len(s.itemToRun), totalItems)
	}
	ptrTotal := 0
	for ph, pm := range s.ptrItems {
		if len(pm) == 0 {
			return fmt.Errorf("singleton ptrItems has empty map for ptr=%x", ph)
		}
		ptrTotal += len(pm)
	}
	if ptrTotal != totalItems {
		return fmt.Errorf("singleton ptrItems count=%d != total runItems=%d", ptrTotal, totalItems)
	}
	return nil
}
