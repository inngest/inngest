package engine

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

// finalizeArenaAllocBytes returns the exact off-heap finalize slab chunk bytes
// consumed by a payload-free queue-generated finalize job F (64 bytes).
func finalizeArenaAllocBytes() int64 {
	return int64(arenaFinalizeChunkSize)
}

// PendingFinalizeEntry represents a finalized run's deferred F job waiting for
// a free 64-byte slot in the finalize arena pool before being materialized into
// FinalizePointer.hw.
type PendingFinalizeEntry struct {
	GroupID    [16]byte
	Scope      queue.ScopePath
	EnqueueLSN uint64
	AtMS       int64
}

type pendingFinalizeNode struct {
	entry   PendingFinalizeEntry
	prev    *pendingFinalizeNode
	next    *pendingFinalizeNode
	ptrPrev *pendingFinalizeNode
	ptrNext *pendingFinalizeNode
}

type pendingFinalizePtrList struct {
	head *pendingFinalizeNode
	tail *pendingFinalizeNode
}

// pendingFinalizeQueue is a FIFO queue with O(1) push, front pop, lookup,
// per-pointer iteration, and targeted pop-by-GroupID. mu is a strict leaf
// RWMutex (never acquires any other lock).
type pendingFinalizeQueue struct {
	mu        sync.RWMutex
	head      *pendingFinalizeNode
	tail      *pendingFinalizeNode
	byGID     map[[16]byte]*pendingFinalizeNode
	byItemKey map[queue.ItemKey]*pendingFinalizeNode
	byPtr     map[queue.PointerKey]*pendingFinalizePtrList
	count     atomic.Int64
}

func newPendingFinalizeQueue() *pendingFinalizeQueue {
	return &pendingFinalizeQueue{
		byGID:     make(map[[16]byte]*pendingFinalizeNode),
		byItemKey: make(map[queue.ItemKey]*pendingFinalizeNode),
		byPtr:     make(map[queue.PointerKey]*pendingFinalizePtrList),
	}
}

func (q *pendingFinalizeQueue) Len() int {
	return int(q.count.Load())
}

func (q *pendingFinalizeQueue) Has(gid [16]byte) bool {
	if q.count.Load() == 0 {
		return false
	}
	q.mu.RLock()
	_, ok := q.byGID[gid]
	q.mu.RUnlock()
	return ok
}

func (q *pendingFinalizeQueue) HasItemKey(key queue.ItemKey) bool {
	if q.count.Load() == 0 {
		return false
	}
	q.mu.RLock()
	_, ok := q.byItemKey[key]
	q.mu.RUnlock()
	return ok
}

func (q *pendingFinalizeQueue) PeekByItemKey(key queue.ItemKey) (PendingFinalizeEntry, bool) {
	if q.count.Load() == 0 {
		return PendingFinalizeEntry{}, false
	}
	q.mu.RLock()
	defer q.mu.RUnlock()
	n, ok := q.byItemKey[key]
	if !ok {
		return PendingFinalizeEntry{}, false
	}
	return n.entry, true
}

func (q *pendingFinalizeQueue) PushBack(e PendingFinalizeEntry) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, dup := q.byGID[e.GroupID]; dup {
		return false
	}
	n := &pendingFinalizeNode{entry: e, prev: q.tail}
	if q.tail != nil {
		q.tail.next = n
	} else {
		q.head = n
	}
	q.tail = n
	ptr := queue.FinalizePointer(e.Scope)
	pl := q.byPtr[ptr]
	if pl == nil {
		pl = &pendingFinalizePtrList{head: n, tail: n}
		q.byPtr[ptr] = pl
	} else {
		n.ptrPrev = pl.tail
		pl.tail.ptrNext = n
		pl.tail = n
	}
	q.byGID[e.GroupID] = n
	q.byItemKey[queue.FinalizeItemKey(e.GroupID)] = n
	q.count.Add(1)
	return true
}

func (q *pendingFinalizeQueue) PushFront(e PendingFinalizeEntry) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, dup := q.byGID[e.GroupID]; dup {
		return false
	}
	n := &pendingFinalizeNode{entry: e, next: q.head}
	if q.head != nil {
		q.head.prev = n
	} else {
		q.tail = n
	}
	q.head = n
	ptr := queue.FinalizePointer(e.Scope)
	pl := q.byPtr[ptr]
	if pl == nil {
		pl = &pendingFinalizePtrList{head: n, tail: n}
		q.byPtr[ptr] = pl
	} else {
		n.ptrNext = pl.head
		pl.head.ptrPrev = n
		pl.head = n
	}
	q.byGID[e.GroupID] = n
	q.byItemKey[queue.FinalizeItemKey(e.GroupID)] = n
	q.count.Add(1)
	return true
}

func (q *pendingFinalizeQueue) PeekFront() (PendingFinalizeEntry, bool) {
	if q.count.Load() == 0 {
		return PendingFinalizeEntry{}, false
	}
	q.mu.RLock()
	defer q.mu.RUnlock()
	if q.head == nil {
		return PendingFinalizeEntry{}, false
	}
	return q.head.entry, true
}

func (q *pendingFinalizeQueue) PeekByGroupID(gid [16]byte) (PendingFinalizeEntry, bool) {
	if q.count.Load() == 0 {
		return PendingFinalizeEntry{}, false
	}
	q.mu.RLock()
	defer q.mu.RUnlock()
	n, ok := q.byGID[gid]
	if !ok {
		return PendingFinalizeEntry{}, false
	}
	return n.entry, true
}

func (q *pendingFinalizeQueue) unlinkLocked(n *pendingFinalizeNode) PendingFinalizeEntry {
	if n.prev != nil {
		n.prev.next = n.next
	} else {
		q.head = n.next
	}
	if n.next != nil {
		n.next.prev = n.prev
	} else {
		q.tail = n.prev
	}
	n.prev = nil
	n.next = nil

	ptr := queue.FinalizePointer(n.entry.Scope)
	if pl := q.byPtr[ptr]; pl != nil {
		if n.ptrPrev != nil {
			n.ptrPrev.ptrNext = n.ptrNext
		} else {
			pl.head = n.ptrNext
		}
		if n.ptrNext != nil {
			n.ptrNext.ptrPrev = n.ptrPrev
		} else {
			pl.tail = n.ptrPrev
		}
		if pl.head == nil {
			delete(q.byPtr, ptr)
		}
	}
	n.ptrPrev = nil
	n.ptrNext = nil

	delete(q.byGID, n.entry.GroupID)
	delete(q.byItemKey, queue.FinalizeItemKey(n.entry.GroupID))
	q.count.Add(-1)
	return n.entry
}

func (q *pendingFinalizeQueue) PopFront() (PendingFinalizeEntry, bool) {
	if q.count.Load() == 0 {
		return PendingFinalizeEntry{}, false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.head == nil {
		return PendingFinalizeEntry{}, false
	}
	return q.unlinkLocked(q.head), true
}

func (q *pendingFinalizeQueue) PopByGroupID(gid [16]byte) (PendingFinalizeEntry, bool) {
	if q.count.Load() == 0 {
		return PendingFinalizeEntry{}, false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	n, ok := q.byGID[gid]
	if !ok {
		return PendingFinalizeEntry{}, false
	}
	return q.unlinkLocked(n), true
}

func (q *pendingFinalizeQueue) Snapshot() []PendingFinalizeEntry {
	if q.count.Load() == 0 {
		return nil
	}
	q.mu.RLock()
	defer q.mu.RUnlock()
	if len(q.byGID) == 0 {
		return nil
	}
	out := make([]PendingFinalizeEntry, 0, len(q.byGID))
	for cur := q.head; cur != nil; cur = cur.next {
		out = append(out, cur.entry)
	}
	return out
}

// SnapshotPage returns up to limit entries starting immediately after afterGID
// (or from head when !hasCursor or afterGID was already popped).  locks mu only
// for at most limit nodes.
func (q *pendingFinalizeQueue) SnapshotPage(afterGID [16]byte, hasCursor bool, limit int) (entries []PendingFinalizeEntry, nextGID [16]byte, hasMore bool) {
	if q.count.Load() == 0 {
		return nil, [16]byte{}, false
	}
	q.mu.RLock()
	defer q.mu.RUnlock()
	if q.head == nil {
		return nil, [16]byte{}, false
	}
	var start *pendingFinalizeNode
	if hasCursor {
		if cur, ok := q.byGID[afterGID]; ok {
			start = cur.next
		} else {
			start = q.head
		}
	} else {
		start = q.head
	}
	if start == nil {
		return nil, [16]byte{}, false
	}
	if limit <= 0 {
		limit = len(q.byGID)
	}
	out := make([]PendingFinalizeEntry, 0, min(limit, len(q.byGID)))
	var last *pendingFinalizeNode
	for cur := start; cur != nil && len(out) < limit; cur = cur.next {
		out = append(out, cur.entry)
		last = cur
	}
	if last == nil {
		return nil, [16]byte{}, false
	}
	return out, last.entry.GroupID, last.next != nil
}

// SnapshotPageFrom returns up to limit entries starting inclusively at startGID
// (or from head when !hasStart or startGID is no longer in the queue), together
// with the GroupID of the first entry immediately following the returned page
// (so popping entries from this page does not invalidate nextStartGID).  the scan
// locks mu for at most limit nodes.
func (q *pendingFinalizeQueue) SnapshotPageFrom(startGID [16]byte, hasStart bool, limit int) (entries []PendingFinalizeEntry, nextStartGID [16]byte, hasMore bool) {
	if q.count.Load() == 0 {
		return nil, [16]byte{}, false
	}
	q.mu.RLock()
	defer q.mu.RUnlock()
	if q.head == nil {
		return nil, [16]byte{}, false
	}
	var start *pendingFinalizeNode
	if hasStart {
		if cur, ok := q.byGID[startGID]; ok {
			start = cur
		} else {
			start = q.head
		}
	} else {
		start = q.head
	}
	if start == nil {
		return nil, [16]byte{}, false
	}
	if limit <= 0 {
		limit = len(q.byGID)
	}
	out := make([]PendingFinalizeEntry, 0, min(limit, len(q.byGID)))
	var last *pendingFinalizeNode
	for cur := start; cur != nil && len(out) < limit; cur = cur.next {
		out = append(out, cur.entry)
		last = cur
	}
	if last == nil {
		return nil, [16]byte{}, false
	}
	if last.next != nil {
		return out, last.next.entry.GroupID, true
	}
	return out, [16]byte{}, false
}

// SnapshotPointerPage returns up to limit entries belonging to ptr starting
// immediately after afterGID (or from the pointer list head when !hasCursor or
// afterGID is no longer on ptr).  locks mu only for at most limit nodes.
func (q *pendingFinalizeQueue) SnapshotPointerPage(ptr queue.PointerKey, afterGID [16]byte, hasCursor bool, limit int) (entries []PendingFinalizeEntry, nextGID [16]byte, hasMore bool) {
	if q.count.Load() == 0 {
		return nil, [16]byte{}, false
	}
	q.mu.RLock()
	defer q.mu.RUnlock()
	pl := q.byPtr[ptr]
	if pl == nil || pl.head == nil {
		return nil, [16]byte{}, false
	}
	var start *pendingFinalizeNode
	if hasCursor {
		if cur, ok := q.byGID[afterGID]; ok && queue.FinalizePointer(cur.entry.Scope) == ptr {
			start = cur.ptrNext
		} else {
			start = pl.head
		}
	} else {
		start = pl.head
	}
	if start == nil {
		return nil, [16]byte{}, false
	}
	if limit <= 0 {
		limit = 256
	}
	out := make([]PendingFinalizeEntry, 0, min(limit, len(q.byGID)))
	var last *pendingFinalizeNode
	for cur := start; cur != nil && len(out) < limit; cur = cur.ptrNext {
		out = append(out, cur.entry)
		last = cur
	}
	if last == nil {
		return nil, [16]byte{}, false
	}
	return out, last.entry.GroupID, last.ptrNext != nil
}

func (q *pendingFinalizeQueue) Clear() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.head = nil
	q.tail = nil
	q.byGID = make(map[[16]byte]*pendingFinalizeNode)
	q.byItemKey = make(map[queue.ItemKey]*pendingFinalizeNode)
	q.byPtr = make(map[queue.PointerKey]*pendingFinalizePtrList)
	q.count.Store(0)
}

func (q *pendingFinalizeQueue) VerifyInvariants() error {
	q.mu.RLock()
	defer q.mu.RUnlock()
	var seen int
	var prev *pendingFinalizeNode
	for cur := q.head; cur != nil; cur = cur.next {
		if cur.prev != prev {
			return fmt.Errorf("pendingFinalizeQueue prev link mismatch at %x", cur.entry.GroupID)
		}
		if got, ok := q.byGID[cur.entry.GroupID]; !ok || got != cur {
			return fmt.Errorf("pendingFinalizeQueue byGID bijection mismatch at %x", cur.entry.GroupID)
		}
		itemKey := queue.FinalizeItemKey(cur.entry.GroupID)
		if got, ok := q.byItemKey[itemKey]; !ok || got != cur {
			return fmt.Errorf("pendingFinalizeQueue byItemKey bijection mismatch at %x", cur.entry.GroupID)
		}
		prev = cur
		seen++
		if seen > len(q.byGID) {
			return fmt.Errorf("pendingFinalizeQueue cycle detected")
		}
	}
	if prev != q.tail {
		return fmt.Errorf("pendingFinalizeQueue tail mismatch")
	}
	if seen != len(q.byGID) || seen != len(q.byItemKey) || int64(seen) != q.count.Load() {
		return fmt.Errorf("pendingFinalizeQueue count mismatch: list=%d byGID=%d byItemKey=%d atomic=%d",
			seen, len(q.byGID), len(q.byItemKey), q.count.Load())
	}
	ptrSeen := 0
	for ptr, pl := range q.byPtr {
		if pl == nil || pl.head == nil || pl.tail == nil {
			return fmt.Errorf("pendingFinalizeQueue empty byPtr entry for %+v", ptr)
		}
		var pPrev *pendingFinalizeNode
		for cur := pl.head; cur != nil; cur = cur.ptrNext {
			if cur.ptrPrev != pPrev {
				return fmt.Errorf("pendingFinalizeQueue byPtr prev link mismatch at %x", cur.entry.GroupID)
			}
			if queue.FinalizePointer(cur.entry.Scope) != ptr {
				return fmt.Errorf("pendingFinalizeQueue byPtr scope mismatch at %x", cur.entry.GroupID)
			}
			pPrev = cur
			ptrSeen++
			if ptrSeen > seen {
				return fmt.Errorf("pendingFinalizeQueue byPtr cycle detected")
			}
		}
		if pPrev != pl.tail {
			return fmt.Errorf("pendingFinalizeQueue byPtr tail mismatch")
		}
	}
	if ptrSeen != seen {
		return fmt.Errorf("pendingFinalizeQueue byPtr count mismatch: ptrSeen=%d total=%d", ptrSeen, seen)
	}
	return nil
}

type singletonLockKey struct {
	ScopeL4 [16]byte
	KeyHash [16]byte
}

// FinalizeSpec identifies a run whose NormalJobs count reached 0 and requires
// a finalize job F to be enqueued in the same WAL apply.
type FinalizeSpec struct {
	GroupID [16]byte
	Scope   queue.ScopePath
}

// SingletonSnapshotItem is one live non-system queue item tracked under a
// singleton lock in a test or compatibility snapshot.
type SingletonSnapshotItem struct {
	ItemIDHash  queue.ItemKey
	Scope       queue.ScopePath
	PointerHash coldqueue.PointerHash
	AtMS        int64
	EnqueueLSN  uint64
}

// SingletonSnapshotEntry is one deterministically ordered singleton lock entry
// exposed for replica parity checks and singleton tests.
type SingletonSnapshotEntry struct {
	ScopeL4 [16]byte
	KeyHash [16]byte
	GroupID [16]byte
	Items   []SingletonSnapshotItem
}

// RunTrackerSnapshotItem is one counted normal item of a tracked run serialized
// in 0x13 checkpoints.
type RunTrackerSnapshotItem struct {
	ItemIDHash  queue.ItemKey
	PointerHash coldqueue.PointerHash
}

// RunTrackerSnapshotEntry is one deterministically ordered tracked run entry
// serialized in 0x13 checkpoints and compared across replicas.
type RunTrackerSnapshotEntry struct {
	GroupID                   [16]byte
	Scope                     queue.ScopePath
	FinalizeOnEmpty           bool
	Finalizing                bool
	SawEnqueueWhileFinalizing bool
	HasSingleton              bool
	SingletonKey              [16]byte
	Items                     []RunTrackerSnapshotItem
}

// Zero-GC-scan (100% scalar / noscan) slab slots.  all indices are 1-based;
// 0 is the nil sentinel.

type scopeSlot struct {
	Scope    queue.ScopePath // 64 B (L1..L4 interned once per distinct ScopePath)
	HeadRun  uint32          //  4 B -> intrusive DLL of tracked runs under this exact ScopePath
	RefCnt   uint32          //  4 B -> active tracked runs referencing this scopeSlot
	L4Prev   uint32          //  4 B -> intrusive DLL of scopeSlots sharing the same Scope.L4
	L4Next   uint32          //  4 B -> intrusive DLL of scopeSlots sharing the same Scope.L4
	NextFree uint32          //  4 B -> free-list link when RefCnt == 0
	_        uint32          //  4 B alignment (88 B flat, noscan)
}

type ptrSlot struct {
	Hash     coldqueue.PointerHash // 16 B
	HeadItem uint32                //  4 B -> intrusive DLL of counted items on this pointer
	Count    uint32                //  4 B -> active items on this pointer
	NextFree uint32                //  4 B -> free-list link when Count == 0
	_        uint32                //  4 B alignment (32 B flat, noscan)
}

type trackedRun struct {
	GroupID                   [16]byte // 16 B
	ScopeIdx                  uint32   //  4 B -> 1-based index into scopes[]
	ScopePrev                 uint32   //  4 B -> intrusive DLL per L4 scope
	ScopeNext                 uint32   //  4 B -> intrusive DLL per L4 scope (reused as NextFree when !inUse)
	HeadItem                  uint32   //  4 B -> intrusive DLL into items[] (0 = no normal jobs)
	NormalJobs                uint32   //  4 B -> exact live normal counted jobs (excluding F)
	LockIdx                   uint32   //  4 B -> 0 if no singleton lock; else 1-based index into locks[]
	FinalizeOnEmpty           bool     //  1 B -> enqueue F when NormalJobs reaches 0
	Finalizing                bool     //  1 B -> F is currently live in the queue
	inUse                     bool     //  1 B -> true while allocated
	SawEnqueueWhileFinalizing bool     //  1 B -> real normal-item add occurred while Finalizing
	PendingFinalize           bool     //  1 B -> physical location: F is queued in Table.pendingFinalizes (excluded from digest)
}

type itemNode struct {
	ItemHash queue.ItemKey // 16 B
	RunIdx   uint32        //  4 B -> 1-based owner runs[RunIdx] (0 when on free list)
	PtrIdx   uint32        //  4 B -> 1-based ptrs[PtrIdx]
	RunPrev  uint32        //  4 B -> intrusive DLL within owner run
	RunNext  uint32        //  4 B -> intrusive DLL within owner run (reused as NextFree when RunIdx == 0)
	PtrPrev  uint32        //  4 B -> intrusive DLL within pointer
	PtrNext  uint32        //  4 B -> intrusive DLL within pointer (40 B flat, noscan)
}

type singletonLockSlot struct {
	ScopeL4  [16]byte // 16 B
	KeyHash  [16]byte // 16 B
	RunIdx   uint32   //  4 B -> 1-based owner run (0 when on free list)
	NextFree uint32   //  4 B -> free-list link when RunIdx == 0 (40 B flat, noscan)
}

// runTracker maintains deterministic, WAL-replicated run membership for both
// FinalizeOnEmpty runs and atomic singleton locks per queue shard.  it is NEVER
// modified by non-WAL cold tiering operations (spill, refill, TrimDeadHead,
// TrimDeadWheel, Defrag, Scrub).
//
// every slice element and map key/value is 100% scalar (noscan), so Go's GC
// performs zero pointer scanning on the slabs or maps.
//
// runTracker.mu is a strict leaf RWMutex (never acquires any other lock).
type runTracker struct {
	mu sync.RWMutex

	scopes        []scopeSlot
	scopeFreeHead uint32
	scopeActive   uint32
	scopeIdx      map[queue.ScopePath]uint32
	l4ScopeHead   map[[16]byte]uint32

	ptrs        []ptrSlot
	ptrFreeHead uint32
	ptrActive   uint32
	ptrIdx      map[coldqueue.PointerHash]uint32

	runs        []trackedRun
	runRevs     []uint64
	runFreeHead uint32
	runActive   uint32
	runIdx      map[[16]byte]uint32

	items        []itemNode
	itemFreeHead uint32
	itemActive   uint32
	itemToIdx    map[queue.ItemKey]uint32

	locks        []singletonLockSlot
	lockFreeHead uint32
	lockActive   uint32
	lockIdx      map[singletonLockKey]uint32

	// unfinalizedCount is the exact count of tracked runs with
	// FinalizeOnEmpty && !Finalizing.
	unfinalizedCount uint32

	// foeCount is the exact count of tracked runs with FinalizeOnEmpty.
	foeCount uint32

	// pendingFinalizeCount is the exact count of tracked runs with
	// PendingFinalize == true (physical location only; excluded from digest).
	pendingFinalizeCount uint32

	// digest is the sum of one hash per resident tracked run and one hash per
	// resident counted job.  evictedDigest contains the exact sum for runs evicted
	// into ColdIndex ('t'). totalDigestLocked() = digest + evictedDigest depends
	// only on logical tracked state and not on slab layout or eviction placement.
	digest        trackerDigest
	evictedDigest trackerDigest

	evictedRunCount            int64
	evictedRunItemCount        int64
	evictedRunFOECount         int64
	evictedRunUnfinalizedCount int64
	evictedSingletonLockCount  int64

	runRevSeq       uint64
	evictScanCursor atomic.Uint32

	// digestLSN is the LSN of the last applied OpTrackerDigest record and
	// digestAt is the digest at that record.  Clear and Restore reset them, so
	// a replica compares digests only at records it applied itself.
	digestLSN uint64
	digestAt  trackerDigest

	// onCorrupt receives each anomaly that the tracker finds during apply.
	// the Table sets it to count the anomaly.  it runs with mu locked and must
	// not take a lock.
	onCorrupt func(kind uint8, groupID [16]byte, err error)

	// evictSampleChunkHook is an optional test hook invoked after releasing
	// mu.RLock() in sampleEvictableRunRefs with the slots scanned in that lock
	// acquisition (strictly nil in production).
	evictSampleChunkHook func(scanned int)
}

// trackerDigest is a 128-bit multiset hash of the run tracker state.
type trackerDigest [2]uint64

func (d *trackerDigest) add(h trackerDigest) {
	d[0] += h[0]
	d[1] += h[1]
}

func (d *trackerDigest) sub(h trackerDigest) {
	d[0] -= h[0]
	d[1] -= h[1]
}

func (d trackerDigest) bytes() [16]byte {
	var b [16]byte
	binary.LittleEndian.PutUint64(b[0:8], d[0])
	binary.LittleEndian.PutUint64(b[8:16], d[1])
	return b
}

func trackerDigestFromBytes(b [16]byte) trackerDigest {
	return trackerDigest{
		binary.LittleEndian.Uint64(b[0:8]),
		binary.LittleEndian.Uint64(b[8:16]),
	}
}

func (r *runTracker) totalDigestLocked() trackerDigest {
	out := r.digest
	out.add(r.evictedDigest)
	return out
}

func (r *runTracker) nextRunRevLocked() uint64 {
	r.runRevSeq++
	return r.runRevSeq
}

func (r *runTracker) bumpRunRevLocked(rIdx uint32) uint64 {
	rev := r.nextRunRevLocked()
	r.runRevs[rIdx-1] = rev
	return rev
}

func (r *runTracker) runRevAt(rIdx uint32) uint64 {
	return r.runRevs[rIdx-1]
}

// digestRunHeader hashes the deterministic logical header of one tracked run
// including its full ScopePath (L1..L4), singleton lock key, and flags.
func digestRunHeader(groupID [16]byte, scope queue.ScopePath, lockKey [16]byte, flags uint64) trackerDigest {
	words := [14]uint64{
		binary.LittleEndian.Uint64(groupID[0:8]),
		binary.LittleEndian.Uint64(groupID[8:16]),
		binary.LittleEndian.Uint64(scope.L1[0:8]),
		binary.LittleEndian.Uint64(scope.L1[8:16]),
		binary.LittleEndian.Uint64(scope.L2[0:8]),
		binary.LittleEndian.Uint64(scope.L2[8:16]),
		binary.LittleEndian.Uint64(scope.L3[0:8]),
		binary.LittleEndian.Uint64(scope.L3[8:16]),
		binary.LittleEndian.Uint64(scope.L4[0:8]),
		binary.LittleEndian.Uint64(scope.L4[8:16]),
		binary.LittleEndian.Uint64(lockKey[0:8]),
		binary.LittleEndian.Uint64(lockKey[8:16]),
		flags,
		1,
	}
	h0 := uint64(0x9e3779b97f4a7c15)
	h1 := uint64(0xc2b2ae3d27d4eb4f)
	for _, w := range words {
		h0 = digestMix(h0 ^ w)
		h1 = digestMix(h1 + w*0xff51afd7ed558ccd)
	}
	return trackerDigest{h0, h1}
}

// coldRunDigest computes the exact 128-bit additive digest contribution of one
// evicted ColdRunMeta (run header + counted items, excluding physical
// PendingFinalize location), matching resident runDigestLocked + itemDigestLocked.
func coldRunDigest(m *ColdRunMeta) trackerDigest {
	var flags uint64
	if m.FinalizeOnEmpty {
		flags |= 1
	}
	if m.Finalizing {
		flags |= 2
	}
	if m.SawEnqueueWhileFinalizing {
		flags |= 4
	}
	var lockKey [16]byte
	if m.HasSingleton {
		flags |= 8
		lockKey = m.SingletonKey
	}
	d := digestRunHeader(m.GroupID, m.Scope, lockKey, flags)
	for i := range m.Items {
		it := &m.Items[i]
		d.add(digestOf(2, it.ItemIDHash, m.GroupID, [16]byte(it.PointerHash), 0))
	}
	return d
}

func digestMix(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return x
}

func digestOf(tag uint64, a, b, c [16]byte, flags uint64) trackerDigest {
	words := [8]uint64{
		binary.LittleEndian.Uint64(a[0:8]),
		binary.LittleEndian.Uint64(a[8:16]),
		binary.LittleEndian.Uint64(b[0:8]),
		binary.LittleEndian.Uint64(b[8:16]),
		binary.LittleEndian.Uint64(c[0:8]),
		binary.LittleEndian.Uint64(c[8:16]),
		flags,
		tag,
	}
	h0 := uint64(0x9e3779b97f4a7c15)
	h1 := uint64(0xc2b2ae3d27d4eb4f)
	for _, w := range words {
		h0 = digestMix(h0 ^ w)
		h1 = digestMix(h1 + w*0xff51afd7ed558ccd)
	}
	return trackerDigest{h0, h1}
}

// runDigestLocked returns the digest term of run rIdx.  it covers GroupID,
// full ScopePath (L1..L4), the run flags, and the singleton lock key.
func (r *runTracker) runDigestLocked(rIdx uint32) trackerDigest {
	run := r.runAt(rIdx)
	var flags uint64
	if run.FinalizeOnEmpty {
		flags |= 1
	}
	if run.Finalizing {
		flags |= 2
	}
	if run.SawEnqueueWhileFinalizing {
		flags |= 4
	}
	var lockKey [16]byte
	if run.LockIdx != 0 {
		flags |= 8
		lockKey = r.lockAt(run.LockIdx).KeyHash
	}
	return digestRunHeader(run.GroupID, r.scopeAt(run.ScopeIdx).Scope, lockKey, flags)
}

// itemDigestLocked returns the digest term of counted job iIdx.  it covers the
// job key, the owning GroupID, and the job's pointer.
func (r *runTracker) itemDigestLocked(iIdx uint32) trackerDigest {
	it := r.itemAt(iIdx)
	return digestOf(2, it.ItemHash, r.runAt(it.RunIdx).GroupID, [16]byte(r.ptrAt(it.PtrIdx).Hash), 0)
}

// updateRunLocked applies fn to run rIdx and keeps the digest in step with
// the run's flags.
func (r *runTracker) updateRunLocked(rIdx uint32, fn func(run *trackedRun)) {
	r.digest.sub(r.runDigestLocked(rIdx))
	run := r.runAt(rIdx)
	fn(run)
	r.bumpRunRevLocked(rIdx)
	r.digest.add(r.runDigestLocked(rIdx))
}

func newRunTracker() *runTracker {
	return &runTracker{
		scopeIdx:    make(map[queue.ScopePath]uint32),
		l4ScopeHead: make(map[[16]byte]uint32),
		ptrIdx:      make(map[coldqueue.PointerHash]uint32),
		runIdx:      make(map[[16]byte]uint32),
		itemToIdx:   make(map[queue.ItemKey]uint32),
		lockIdx:     make(map[singletonLockKey]uint32),
	}
}

func (r *runTracker) scopeAt(idx uint32) *scopeSlot        { return &r.scopes[idx-1] }
func (r *runTracker) ptrAt(idx uint32) *ptrSlot            { return &r.ptrs[idx-1] }
func (r *runTracker) runAt(idx uint32) *trackedRun         { return &r.runs[idx-1] }
func (r *runTracker) itemAt(idx uint32) *itemNode          { return &r.items[idx-1] }
func (r *runTracker) lockAt(idx uint32) *singletonLockSlot { return &r.locks[idx-1] }

func (r *runTracker) internScopeLocked(scope queue.ScopePath) uint32 {
	if sIdx, ok := r.scopeIdx[scope]; ok {
		sl := r.scopeAt(sIdx)
		sl.RefCnt++
		return sIdx
	}
	var sIdx uint32
	if r.scopeFreeHead != 0 {
		sIdx = r.scopeFreeHead
		r.scopeFreeHead = r.scopes[sIdx-1].NextFree
		r.scopes[sIdx-1] = scopeSlot{Scope: scope, RefCnt: 1}
	} else {
		r.scopes = append(r.scopes, scopeSlot{Scope: scope, RefCnt: 1})
		sIdx = uint32(len(r.scopes))
	}
	oldHead := r.l4ScopeHead[scope.L4]
	sl := r.scopeAt(sIdx)
	sl.L4Prev = 0
	sl.L4Next = oldHead
	if oldHead != 0 {
		r.scopeAt(oldHead).L4Prev = sIdx
	}
	r.l4ScopeHead[scope.L4] = sIdx
	r.scopeActive++
	r.scopeIdx[scope] = sIdx
	return sIdx
}

func (r *runTracker) releaseScopeRefLocked(sIdx uint32) {
	sl := r.scopeAt(sIdx)
	sl.RefCnt--
	if sl.RefCnt == 0 {
		l4 := sl.Scope.L4
		if sl.L4Prev != 0 {
			r.scopeAt(sl.L4Prev).L4Next = sl.L4Next
		} else if sl.L4Next != 0 {
			r.l4ScopeHead[l4] = sl.L4Next
		} else {
			delete(r.l4ScopeHead, l4)
		}
		if sl.L4Next != 0 {
			r.scopeAt(sl.L4Next).L4Prev = sl.L4Prev
		}
		delete(r.scopeIdx, sl.Scope)
		r.scopes[sIdx-1] = scopeSlot{NextFree: r.scopeFreeHead}
		r.scopeFreeHead = sIdx
		r.scopeActive--
	}
}

// enrichRunScopeLocked fills previously-zero L1..L3 fields on run rIdx solely
// from WAL operations targeting rIdx itself (same Scope.L4), re-interning rIdx
// onto the enriched ScopePath without affecting any other run under the same L4.
func (r *runTracker) enrichRunScopeLocked(rIdx uint32, scope queue.ScopePath) {
	run := r.runAt(rIdx)
	oldSIdx := run.ScopeIdx
	curScope := r.scopeAt(oldSIdx).Scope
	if curScope.L4 != scope.L4 {
		return
	}
	nextScope := curScope
	var zero [16]byte
	if nextScope.L1 == zero && scope.L1 != zero {
		nextScope.L1 = scope.L1
	}
	if nextScope.L2 == zero && scope.L2 != zero {
		nextScope.L2 = scope.L2
	}
	if nextScope.L3 == zero && scope.L3 != zero {
		nextScope.L3 = scope.L3
	}
	if nextScope == curScope {
		return
	}

	r.digest.sub(r.runDigestLocked(rIdx))

	// Unlink rIdx from old scope slot's run DLL.
	oldSL := r.scopeAt(oldSIdx)
	if run.ScopePrev != 0 {
		r.runAt(run.ScopePrev).ScopeNext = run.ScopeNext
	} else {
		oldSL.HeadRun = run.ScopeNext
	}
	if run.ScopeNext != 0 {
		r.runAt(run.ScopeNext).ScopePrev = run.ScopePrev
	}

	// Intern enriched scope and link rIdx at head of its run DLL.
	newSIdx := r.internScopeLocked(nextScope)
	newSL := r.scopeAt(newSIdx)
	oldHead := newSL.HeadRun
	run.ScopeIdx = newSIdx
	run.ScopePrev = 0
	run.ScopeNext = oldHead
	if oldHead != 0 {
		r.runAt(oldHead).ScopePrev = rIdx
	}
	newSL.HeadRun = rIdx

	r.releaseScopeRefLocked(oldSIdx)
	r.bumpRunRevLocked(rIdx)
	r.digest.add(r.runDigestLocked(rIdx))
}

func (r *runTracker) internPtrLocked(hash coldqueue.PointerHash) uint32 {
	if pIdx, ok := r.ptrIdx[hash]; ok {
		return pIdx
	}
	var pIdx uint32
	if r.ptrFreeHead != 0 {
		pIdx = r.ptrFreeHead
		r.ptrFreeHead = r.ptrs[pIdx-1].NextFree
		r.ptrs[pIdx-1] = ptrSlot{Hash: hash}
	} else {
		r.ptrs = append(r.ptrs, ptrSlot{Hash: hash})
		pIdx = uint32(len(r.ptrs))
	}
	r.ptrActive++
	r.ptrIdx[hash] = pIdx
	return pIdx
}

func (r *runTracker) freePtrLocked(pIdx uint32) {
	pl := r.ptrAt(pIdx)
	delete(r.ptrIdx, pl.Hash)
	r.ptrs[pIdx-1] = ptrSlot{NextFree: r.ptrFreeHead}
	r.ptrFreeHead = pIdx
	r.ptrActive--
}

func (r *runTracker) allocRunLocked(groupID [16]byte, scope queue.ScopePath, finalizeOnEmpty bool) uint32 {
	sIdx := r.internScopeLocked(scope)
	var rIdx uint32
	if r.runFreeHead != 0 {
		rIdx = r.runFreeHead
		r.runFreeHead = r.runs[rIdx-1].ScopeNext
		r.runs[rIdx-1] = trackedRun{}
		r.runRevs[rIdx-1] = 0
	} else {
		r.runs = append(r.runs, trackedRun{})
		r.runRevs = append(r.runRevs, 0)
		rIdx = uint32(len(r.runs))
	}
	r.runActive++
	run := r.runAt(rIdx)
	run.GroupID = groupID
	r.bumpRunRevLocked(rIdx)
	run.ScopeIdx = sIdx
	run.FinalizeOnEmpty = finalizeOnEmpty
	run.inUse = true

	// link at head of scopes[sIdx].HeadRun DLL.
	sl := r.scopeAt(sIdx)
	oldHead := sl.HeadRun
	run.ScopePrev = 0
	run.ScopeNext = oldHead
	if oldHead != 0 {
		r.runAt(oldHead).ScopePrev = rIdx
	}
	sl.HeadRun = rIdx

	r.runIdx[groupID] = rIdx
	if finalizeOnEmpty {
		r.unfinalizedCount++
		r.foeCount++
	}
	r.digest.add(r.runDigestLocked(rIdx))
	return rIdx
}

func (r *runTracker) freeRunLocked(rIdx uint32) {
	run := r.runAt(rIdx)
	r.digest.sub(r.runDigestLocked(rIdx))
	if run.FinalizeOnEmpty {
		r.foeCount--
	}
	if run.PendingFinalize && r.pendingFinalizeCount > 0 {
		r.pendingFinalizeCount--
	}
	sIdx := run.ScopeIdx
	sl := r.scopeAt(sIdx)

	// unlink from scopes[sIdx].HeadRun DLL.
	if run.ScopePrev != 0 {
		r.runAt(run.ScopePrev).ScopeNext = run.ScopeNext
	} else {
		sl.HeadRun = run.ScopeNext
	}
	if run.ScopeNext != 0 {
		r.runAt(run.ScopeNext).ScopePrev = run.ScopePrev
	}

	delete(r.runIdx, run.GroupID)
	r.runs[rIdx-1] = trackedRun{ScopeNext: r.runFreeHead}
	r.runFreeHead = rIdx
	r.runActive--
	r.releaseScopeRefLocked(sIdx)
}

func (r *runTracker) allocLockLocked(lk singletonLockKey, rIdx uint32) uint32 {
	r.digest.sub(r.runDigestLocked(rIdx))
	var lIdx uint32
	if r.lockFreeHead != 0 {
		lIdx = r.lockFreeHead
		r.lockFreeHead = r.locks[lIdx-1].NextFree
		r.locks[lIdx-1] = singletonLockSlot{ScopeL4: lk.ScopeL4, KeyHash: lk.KeyHash, RunIdx: rIdx}
	} else {
		r.locks = append(r.locks, singletonLockSlot{ScopeL4: lk.ScopeL4, KeyHash: lk.KeyHash, RunIdx: rIdx})
		lIdx = uint32(len(r.locks))
	}
	r.lockActive++
	r.lockIdx[lk] = lIdx
	run := r.runAt(rIdx)
	run.LockIdx = lIdx
	r.bumpRunRevLocked(rIdx)
	r.digest.add(r.runDigestLocked(rIdx))
	return lIdx
}

func (r *runTracker) releaseLockOnlyLocked(rIdx uint32) {
	run := r.runAt(rIdx)
	lIdx := run.LockIdx
	if lIdx == 0 {
		return
	}
	r.digest.sub(r.runDigestLocked(rIdx))
	ls := r.lockAt(lIdx)
	lk := singletonLockKey{ScopeL4: ls.ScopeL4, KeyHash: ls.KeyHash}
	if cur, ok := r.lockIdx[lk]; ok && cur == lIdx {
		delete(r.lockIdx, lk)
	}
	r.locks[lIdx-1] = singletonLockSlot{NextFree: r.lockFreeHead}
	r.lockFreeHead = lIdx
	r.lockActive--
	run.LockIdx = 0
	r.bumpRunRevLocked(rIdx)
	r.digest.add(r.runDigestLocked(rIdx))
}

func (r *runTracker) addItemLocked(rIdx uint32, itemHash queue.ItemKey, ptrHash coldqueue.PointerHash) bool {
	if existingIdx, ok := r.itemToIdx[itemHash]; ok {
		it := r.itemAt(existingIdx)
		if it.RunIdx == rIdx {
			r.relinkItemPtrLocked(existingIdx, ptrHash)
			return false
		}
		// a job counted under another run means the tracker missed a removal.
		// the job moves to rIdx.  an old FinalizeOnEmpty run left with no jobs
		// stays tracked with no F, and the reconcile pass enqueues its F.
		oldRIdx := r.unlinkItemFromBothLocked(existingIdx, true)
		oldRun := r.runAt(oldRIdx)
		if r.onCorrupt != nil {
			r.onCorrupt(RunTrackerAnomalyCrossRunAdd, oldRun.GroupID, fmt.Errorf("job %x counted under run %x was added to run %x", itemHash, oldRun.GroupID, r.runAt(rIdx).GroupID))
		}
		if oldRun.NormalJobs == 0 {
			if oldRun.LockIdx != 0 {
				r.releaseLockOnlyLocked(oldRIdx)
			}
			if !oldRun.Finalizing && !oldRun.FinalizeOnEmpty {
				r.freeRunLocked(oldRIdx)
			}
		}
	}

	pIdx := r.internPtrLocked(ptrHash)
	var iIdx uint32
	if r.itemFreeHead != 0 {
		iIdx = r.itemFreeHead
		r.itemFreeHead = r.items[iIdx-1].RunNext
		r.items[iIdx-1] = itemNode{}
	} else {
		r.items = append(r.items, itemNode{})
		iIdx = uint32(len(r.items))
	}
	r.itemActive++

	it := r.itemAt(iIdx)
	it.ItemHash = itemHash
	it.RunIdx = rIdx
	it.PtrIdx = pIdx

	// link at head of run.HeadItem DLL.
	run := r.runAt(rIdx)
	oldRunHead := run.HeadItem
	it.RunPrev = 0
	it.RunNext = oldRunHead
	if oldRunHead != 0 {
		r.itemAt(oldRunHead).RunPrev = iIdx
	}
	run.HeadItem = iIdx
	run.NormalJobs++
	r.bumpRunRevLocked(rIdx)

	// link at head of ptr.HeadItem DLL.
	pl := r.ptrAt(pIdx)
	oldPtrHead := pl.HeadItem
	it.PtrPrev = 0
	it.PtrNext = oldPtrHead
	if oldPtrHead != 0 {
		r.itemAt(oldPtrHead).PtrPrev = iIdx
	}
	pl.HeadItem = iIdx
	pl.Count++

	r.itemToIdx[itemHash] = iIdx
	r.digest.add(r.itemDigestLocked(iIdx))
	return true
}

func (r *runTracker) relinkItemPtrLocked(iIdx uint32, newPtrHash coldqueue.PointerHash) {
	it := r.itemAt(iIdx)
	oldPIdx := it.PtrIdx
	oldPL := r.ptrAt(oldPIdx)
	if oldPL.Hash == newPtrHash {
		return
	}
	r.digest.sub(r.itemDigestLocked(iIdx))
	// unlink from old ptr DLL.
	if it.PtrPrev != 0 {
		r.itemAt(it.PtrPrev).PtrNext = it.PtrNext
	} else {
		oldPL.HeadItem = it.PtrNext
	}
	if it.PtrNext != 0 {
		r.itemAt(it.PtrNext).PtrPrev = it.PtrPrev
	}
	oldPL.Count--
	if oldPL.Count == 0 {
		r.freePtrLocked(oldPIdx)
	}

	// link into new ptr DLL.
	newPIdx := r.internPtrLocked(newPtrHash)
	newPL := r.ptrAt(newPIdx)
	oldHead := newPL.HeadItem
	it.PtrIdx = newPIdx
	it.PtrPrev = 0
	it.PtrNext = oldHead
	if oldHead != 0 {
		r.itemAt(oldHead).PtrPrev = iIdx
	}
	newPL.HeadItem = iIdx
	newPL.Count++
	r.bumpRunRevLocked(it.RunIdx)
	r.digest.add(r.itemDigestLocked(iIdx))
}

// unlinkItemFromBothLocked removes iIdx from its run DLL, its ptr DLL,
// itemToIdx, and frees the itemNode slot.  returns the owning rIdx.
func (r *runTracker) unlinkItemFromBothLocked(iIdx uint32, unlinkPtr bool) uint32 {
	r.digest.sub(r.itemDigestLocked(iIdx))
	it := r.itemAt(iIdx)
	rIdx := it.RunIdx
	pIdx := it.PtrIdx
	itemHash := it.ItemHash

	// unlink from run DLL.
	run := r.runAt(rIdx)
	if it.RunPrev != 0 {
		r.itemAt(it.RunPrev).RunNext = it.RunNext
	} else {
		run.HeadItem = it.RunNext
	}
	if it.RunNext != 0 {
		r.itemAt(it.RunNext).RunPrev = it.RunPrev
	}
	run.NormalJobs--
	r.bumpRunRevLocked(rIdx)

	// unlink from ptr DLL when requested (OnCancelPointer frees the whole ptrSlot in bulk).
	if unlinkPtr {
		pl := r.ptrAt(pIdx)
		if it.PtrPrev != 0 {
			r.itemAt(it.PtrPrev).PtrNext = it.PtrNext
		} else {
			pl.HeadItem = it.PtrNext
		}
		if it.PtrNext != 0 {
			r.itemAt(it.PtrNext).PtrPrev = it.PtrPrev
		}
		pl.Count--
		if pl.Count == 0 {
			r.freePtrLocked(pIdx)
		}
	}

	delete(r.itemToIdx, itemHash)
	r.items[iIdx-1] = itemNode{RunNext: r.itemFreeHead}
	r.itemFreeHead = iIdx
	r.itemActive--
	return rIdx
}

func (r *runTracker) clearRunItemsLocked(rIdx uint32) {
	run := r.runAt(rIdx)
	cur := run.HeadItem
	for cur != 0 {
		r.digest.sub(r.itemDigestLocked(cur))
		it := r.itemAt(cur)
		next := it.RunNext
		pIdx := it.PtrIdx
		pl := r.ptrAt(pIdx)
		if it.PtrPrev != 0 {
			r.itemAt(it.PtrPrev).PtrNext = it.PtrNext
		} else {
			pl.HeadItem = it.PtrNext
		}
		if it.PtrNext != 0 {
			r.itemAt(it.PtrNext).PtrPrev = it.PtrPrev
		}
		pl.Count--
		if pl.Count == 0 {
			r.freePtrLocked(pIdx)
		}
		delete(r.itemToIdx, it.ItemHash)
		r.items[cur-1] = itemNode{RunNext: r.itemFreeHead}
		r.itemFreeHead = cur
		r.itemActive--
		cur = next
	}
	run.HeadItem = 0
	run.NormalJobs = 0
	r.bumpRunRevLocked(rIdx)
}

// onRunReachedZeroLocked runs when NormalJobs reaches 0.
//   - releases singleton lock immediately (decoupled from F).
//   - if FinalizeOnEmpty && !Finalizing: sets Finalizing = true, decrements
//     unfinalizedCount, and appends a FinalizeSpec to toFinalize.
//   - if !FinalizeOnEmpty && !Finalizing: frees the trackedRun immediately.
func (r *runTracker) onRunReachedZeroLocked(rIdx uint32, toFinalize *[]FinalizeSpec) {
	run := r.runAt(rIdx)
	if run.LockIdx != 0 {
		r.releaseLockOnlyLocked(rIdx)
	}
	if run.FinalizeOnEmpty {
		if !run.Finalizing {
			r.updateRunLocked(rIdx, func(run *trackedRun) {
				run.Finalizing = true
				run.SawEnqueueWhileFinalizing = false
			})
			r.unfinalizedCount--
			*toFinalize = append(*toFinalize, FinalizeSpec{
				GroupID: run.GroupID,
				Scope:   r.scopeAt(run.ScopeIdx).Scope,
			})
		}
		return
	}
	if !run.Finalizing {
		r.freeRunLocked(rIdx)
	}
}

func (r *runTracker) compactIfEmptyLocked() {
	if r.runActive != 0 || r.itemActive != 0 || r.lockActive != 0 || r.scopeActive != 0 || r.ptrActive != 0 {
		return
	}
	if cap(r.runs) <= 1024 && cap(r.items) <= 1024 && cap(r.locks) <= 1024 && cap(r.scopes) <= 1024 && cap(r.ptrs) <= 1024 {
		return
	}
	r.resetResidentSlabsLocked()
}

// resetResidentSlabsLocked frees empty resident slabs while strictly preserving
// evictedDigest, evicted run counters, runRevSeq, digestLSN, and digestAt.
func (r *runTracker) resetResidentSlabsLocked() {
	r.scopes = nil
	r.scopeFreeHead = 0
	r.scopeActive = 0
	r.scopeIdx = make(map[queue.ScopePath]uint32)
	r.l4ScopeHead = make(map[[16]byte]uint32)

	r.ptrs = nil
	r.ptrFreeHead = 0
	r.ptrActive = 0
	r.ptrIdx = make(map[coldqueue.PointerHash]uint32)

	r.runs = nil
	r.runRevs = nil
	r.runFreeHead = 0
	r.runActive = 0
	r.runIdx = make(map[[16]byte]uint32)

	r.items = nil
	r.itemFreeHead = 0
	r.itemActive = 0
	r.itemToIdx = make(map[queue.ItemKey]uint32)

	r.locks = nil
	r.lockFreeHead = 0
	r.lockActive = 0
	r.lockIdx = make(map[singletonLockKey]uint32)

	r.unfinalizedCount = 0
	r.foeCount = 0
	r.pendingFinalizeCount = 0
	r.digest = trackerDigest{}
	r.evictScanCursor.Store(0)
}

// resetAllLocked resets both resident slabs and evicted/digest tracking state
// (used exclusively by Clear and Restore).
func (r *runTracker) resetAllLocked() {
	r.resetResidentSlabsLocked()
	r.evictedDigest = trackerDigest{}
	r.evictedRunCount = 0
	r.evictedRunItemCount = 0
	r.evictedRunFOECount = 0
	r.evictedRunUnfinalizedCount = 0
	r.evictedSingletonLockCount = 0
	r.digestLSN = 0
	r.digestAt = trackerDigest{}
}

// runTrackerCompactMaxActive is the largest number of live runs plus counted
// jobs that CompactIfSparse rebuilds.  the rebuild locks mu, and apply waits
// on mu, so a larger rebuild adds its whole duration to apply latency.  above
// this size the slabs keep their capacity until the tracker gets smaller.
const runTrackerCompactMaxActive = 1 << 15

// CompactIfSparse shrinks backing slabs and maps after burst peaks when empty
// or when active counts fall below 1/8 of slab capacity (> 1024).  it does not
// rebuild a tracker with more than runTrackerCompactMaxActive live runs and
// jobs, so the time it locks mu stays bounded.
func (r *runTracker) CompactIfSparse() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.runActive == 0 && r.itemActive == 0 && r.lockActive == 0 && r.scopeActive == 0 && r.ptrActive == 0 {
		r.compactIfEmptyLocked()
		return
	}
	if int(r.runActive)+int(r.itemActive) > runTrackerCompactMaxActive {
		return
	}
	sparse := (cap(r.runs) > 1024 && int(r.runActive)*8 < cap(r.runs)) ||
		(cap(r.items) > 1024 && int(r.itemActive)*8 < cap(r.items)) ||
		(cap(r.locks) > 1024 && int(r.lockActive)*8 < cap(r.locks)) ||
		(cap(r.scopes) > 1024 && int(r.scopeActive)*8 < cap(r.scopes)) ||
		(cap(r.ptrs) > 1024 && int(r.ptrActive)*8 < cap(r.ptrs))
	if !sparse {
		return
	}
	r.compactRebuildLocked()
}

// compactRebuildLocked rebuilds every slab and map at its live size while
// strictly preserving each logically unchanged run's exact revision and
// r.runRevSeq so concurrent eviction/spill revision checks never misfire.
func (r *runTracker) compactRebuildLocked() {
	oldRevs := make(map[[16]byte]uint64, len(r.runIdx))
	var pendingGIDs [][16]byte
	if r.pendingFinalizeCount > 0 {
		pendingGIDs = make([][16]byte, 0, r.pendingFinalizeCount)
	}
	for gid, rIdx := range r.runIdx {
		oldRevs[gid] = r.runRevAt(rIdx)
		if r.runAt(rIdx).PendingFinalize {
			pendingGIDs = append(pendingGIDs, gid)
		}
	}
	origRevSeq := r.runRevSeq
	snap := r.snapshotLocked()
	tmp := newRunTracker()
	tmp.runRevSeq = origRevSeq
	if err := tmp.restoreLocked(snap); err != nil {
		return
	}
	for _, gid := range pendingGIDs {
		if rIdx, ok := tmp.runIdx[gid]; ok {
			run := tmp.runAt(rIdx)
			if run.Finalizing && !run.PendingFinalize {
				run.PendingFinalize = true
				tmp.pendingFinalizeCount++
			}
		}
	}
	for gid, rIdx := range tmp.runIdx {
		if rev, ok := oldRevs[gid]; ok {
			tmp.runRevs[rIdx-1] = rev
		}
	}
	r.scopes = tmp.scopes
	r.scopeFreeHead = tmp.scopeFreeHead
	r.scopeActive = tmp.scopeActive
	r.scopeIdx = tmp.scopeIdx
	r.l4ScopeHead = tmp.l4ScopeHead

	r.ptrs = tmp.ptrs
	r.ptrFreeHead = tmp.ptrFreeHead
	r.ptrActive = tmp.ptrActive
	r.ptrIdx = tmp.ptrIdx

	r.runs = tmp.runs
	r.runRevs = tmp.runRevs
	r.runFreeHead = tmp.runFreeHead
	r.runActive = tmp.runActive
	r.runIdx = tmp.runIdx

	r.items = tmp.items
	r.itemFreeHead = tmp.itemFreeHead
	r.itemActive = tmp.itemActive
	r.itemToIdx = tmp.itemToIdx

	r.locks = tmp.locks
	r.lockFreeHead = tmp.lockFreeHead
	r.lockActive = tmp.lockActive
	r.lockIdx = tmp.lockIdx

	r.unfinalizedCount = tmp.unfinalizedCount
	r.foeCount = tmp.foeCount
	r.pendingFinalizeCount = tmp.pendingFinalizeCount
	r.digest = tmp.digest
	r.runRevSeq = origRevSeq
	r.evictScanCursor.Store(0)
}

// SetPendingFinalize updates the physical-location flag indicating whether
// groupID's finalize job F is staged in Table.pendingFinalizes. It does not
// touch r.digest because pending vs materialized is a physical-location bit.
func (r *runTracker) SetPendingFinalize(groupID [16]byte, pending bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	rIdx, ok := r.runIdx[groupID]
	if !ok {
		return false
	}
	run := r.runAt(rIdx)
	if run.PendingFinalize == pending {
		return true
	}
	run.PendingFinalize = pending
	r.bumpRunRevLocked(rIdx)
	if pending {
		r.pendingFinalizeCount++
	} else if r.pendingFinalizeCount > 0 {
		r.pendingFinalizeCount--
	}
	return true
}

// UnfinalizedCount returns the number of tracked runs with
// FinalizeOnEmpty && !Finalizing.
func (r *runTracker) UnfinalizedCount() uint32 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.unfinalizedCount
}

// HasFinalizeOnEmpty reports whether groupID is already tracked with
// FinalizeOnEmpty set.
func (r *runTracker) HasFinalizeOnEmpty(groupID [16]byte) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	rIdx, ok := r.runIdx[groupID]
	if !ok {
		return false
	}
	return r.runAt(rIdx).FinalizeOnEmpty
}

// InspectRun returns the tracked run state for groupID (optionally filtered by
// non-zero scopeL4).
func (r *runTracker) InspectRun(scopeL4, groupID [16]byte) queue.InspectRunResp {
	resp, _, _ := r.InspectRunWithScope(scopeL4, groupID)
	return resp
}

// InspectRunWithScope returns the tracked run state, FinalizeOnEmpty flag, and
// full ScopePath for groupID (optionally filtered by non-zero scopeL4) in a
// single leaf-locked lookup.
func (r *runTracker) InspectRunWithScope(scopeL4, groupID [16]byte) (queue.InspectRunResp, bool, queue.ScopePath) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	rIdx, ok := r.runIdx[groupID]
	if !ok {
		return queue.InspectRunResp{}, false, queue.ScopePath{}
	}
	run := r.runAt(rIdx)
	scope := r.scopeAt(run.ScopeIdx).Scope
	var zero [16]byte
	if scopeL4 != zero && scope.L4 != scopeL4 {
		return queue.InspectRunResp{}, false, queue.ScopePath{}
	}
	return queue.InspectRunResp{
		NormalJobs:   run.NormalJobs,
		Finalizing:   run.Finalizing,
		Tracked:      true,
		HasSingleton: run.LockIdx != 0,
	}, run.FinalizeOnEmpty, scope
}

// CheckCanAcquire checks whether groupID can take lk without mutating state.
// returns ErrInvalidArg if groupID is already tracked under a different Scope.L4,
// or ErrSingletonExists if a different groupID owns lk, or if groupID already
// owns a different singleton lock key.
func (r *runTracker) CheckCanAcquire(lk singletonLockKey, groupID [16]byte) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if rIdx, ok := r.runIdx[groupID]; ok {
		run := r.runAt(rIdx)
		if r.scopeAt(run.ScopeIdx).Scope.L4 != lk.ScopeL4 {
			return queue.ErrInvalidArg
		}
	}
	if lIdx, ok := r.lockIdx[lk]; ok {
		owner := r.runAt(r.lockAt(lIdx).RunIdx).GroupID
		if owner != groupID {
			return queue.ErrSingletonExists
		}
		return nil
	}
	if rIdx, ok := r.runIdx[groupID]; ok {
		run := r.runAt(rIdx)
		if run.LockIdx != 0 {
			ls := r.lockAt(run.LockIdx)
			if ls.ScopeL4 != lk.ScopeL4 || ls.KeyHash != lk.KeyHash {
				return queue.ErrSingletonExists
			}
		}
	}
	return nil
}

// commitLeaseKeepsRunAliveLocked reports whether at least one successor in
// succs will be counted into run by OnEnqueue, keeping run alive across an
// atomic CommitLease without dropping NormalJobs through 0.
func (r *runTracker) commitLeaseKeepsRunAliveLocked(run *trackedRun, succs []Mutation) bool {
	owner := run.GroupID
	ownerL4 := r.scopeAt(run.ScopeIdx).Scope.L4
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

// CommitLeaseKeepsRunAlive reports whether ackItem is currently tracked and at
// least one successor in succs will be counted into ackItem's run on enqueue,
// keeping the run alive across an atomic CommitLease.
func (r *runTracker) CommitLeaseKeepsRunAlive(ackItem queue.ItemKey, succs []Mutation) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	iIdx, ok := r.itemToIdx[ackItem]
	if !ok {
		return false
	}
	run := r.runAt(r.itemAt(iIdx).RunIdx)
	return r.commitLeaseKeepsRunAliveLocked(run, succs)
}

// ValidateCommitLease checks whether all successor mutations in an atomic
// CommitLease can acquire their requested singleton locks, accounting for
// whether acking ackItem will release its lock and checking intra-batch
// conflicts between successors.
func (r *runTracker) ValidateCommitLease(ackItem queue.ItemKey, ackGroupID [16]byte, succs []Mutation) error {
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

	// determine whether acking ackItem releases its owning run's singleton lock
	// and/or frees its trackedRun before successors are enqueued.
	ackReleasesLock := false
	ackFreesRun := false
	var ackReleasedLK singletonLockKey
	if iIdx, ok := r.itemToIdx[ackItem]; ok {
		rIdx := r.itemAt(iIdx).RunIdx
		run := r.runAt(rIdx)
		if run.NormalJobs == 1 && !r.commitLeaseKeepsRunAliveLocked(run, succs) {
			ackGroupID = run.GroupID
			if run.LockIdx != 0 {
				ls := r.lockAt(run.LockIdx)
				ackReleasesLock = true
				ackReleasedLK = singletonLockKey{ScopeL4: ls.ScopeL4, KeyHash: ls.KeyHash}
			}
			if !run.FinalizeOnEmpty && !run.Finalizing {
				ackFreesRun = true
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

		// reject acquiring a singleton lock under a different Scope.L4 than an
		// already-tracked run (unless acking ackItem frees that run first).
		if rIdx, ok := r.runIdx[gid]; ok && !(ackFreesRun && gid == ackGroupID) {
			if r.scopeAt(r.runAt(rIdx).ScopeIdx).Scope.L4 != lk.ScopeL4 {
				return queue.ErrInvalidArg
			}
		}

		// Check effective current owner of lk.
		if bOwner, ok := batchLocks[lk]; ok {
			if bOwner != gid {
				return queue.ErrSingletonExists
			}
		} else if lIdx, ok := r.lockIdx[lk]; ok && !(ackReleasesLock && lk == ackReleasedLK) {
			owner := r.runAt(r.lockAt(lIdx).RunIdx).GroupID
			if owner != gid {
				return queue.ErrSingletonExists
			}
		}

		// check the effective current lock that gid owns.
		if bLK, ok := batchRunToLock[gid]; ok {
			if bLK.ScopeL4 != lk.ScopeL4 {
				return queue.ErrInvalidArg
			}
			if bLK != lk {
				return queue.ErrSingletonExists
			}
		} else if rIdx, ok := r.runIdx[gid]; ok && !(ackReleasesLock && gid == ackGroupID) {
			run := r.runAt(rIdx)
			if run.LockIdx != 0 {
				ls := r.lockAt(run.LockIdx)
				existingLK := singletonLockKey{ScopeL4: ls.ScopeL4, KeyHash: ls.KeyHash}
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

// OnConfirmFinalizeOnEmpty opts groupID into FinalizeOnEmpty tracking on
// ConfirmLease of a flagged Start job.  idempotent if FinalizeOnEmpty is
// already set.  returns newlyReserved == true iff this call transitioned
// FinalizeOnEmpty from false to true (so caller reserves F's arena bytes).
func (r *runTracker) OnConfirmFinalizeOnEmpty(
	groupID [16]byte,
	scope queue.ScopePath,
	ptrHash coldqueue.PointerHash,
	startItemHash queue.ItemKey,
) (newlyReserved bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if rIdx, ok := r.runIdx[groupID]; ok {
		run := r.runAt(rIdx)
		if r.scopeAt(run.ScopeIdx).Scope.L4 == scope.L4 {
			r.enrichRunScopeLocked(rIdx, scope)
		}
		if run.FinalizeOnEmpty {
			return false
		}
		r.updateRunLocked(rIdx, func(run *trackedRun) {
			run.FinalizeOnEmpty = true
		})
		r.foeCount++
		if !run.Finalizing {
			r.unfinalizedCount++
			newlyReserved = true
		}
		if _, alreadyCounted := r.itemToIdx[startItemHash]; !alreadyCounted {
			r.addItemLocked(rIdx, startItemHash, ptrHash)
		}
		return newlyReserved
	}

	rIdx := r.allocRunLocked(groupID, scope, true)
	r.addItemLocked(rIdx, startItemHash, ptrHash)
	return true
}

// OnEnqueue records a newly admitted live normal item.  Caller MUST only invoke
// this AFTER duplicate, seenRing, tombstone, and CheckCanAcquire checks pass
// AND the item is inserted into the queue, and NEVER for ItemFlagFinalize (F).
func (r *runTracker) OnEnqueue(
	lk singletonLockKey,
	hasKey, trackSingleton bool,
	groupID [16]byte,
	itemHash queue.ItemKey,
	scope queue.ScopePath,
	ptrHash coldqueue.PointerHash,
) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if !hasKey && r.runActive == 0 {
		return
	}

	if hasKey {
		if lk.ScopeL4 != scope.L4 {
			return
		}
		if lIdx, ok := r.lockIdx[lk]; ok {
			owner := r.runAt(r.lockAt(lIdx).RunIdx).GroupID
			if owner != groupID {
				return
			}
		} else {
			if rIdx, exists := r.runIdx[groupID]; exists {
				run := r.runAt(rIdx)
				if scope.L4 != r.scopeAt(run.ScopeIdx).Scope.L4 {
					return
				}
				if run.LockIdx != 0 {
					ls := r.lockAt(run.LockIdx)
					if ls.ScopeL4 != lk.ScopeL4 || ls.KeyHash != lk.KeyHash {
						return
					}
				} else {
					r.allocLockLocked(lk, rIdx)
				}
			} else {
				rIdx := r.allocRunLocked(groupID, scope, false)
				r.allocLockLocked(lk, rIdx)
			}
		}
	}

	rIdx, tracked := r.runIdx[groupID]
	if !tracked {
		return
	}
	run := r.runAt(rIdx)
	// system jobs have a different Scope.L4 and NEVER count toward the run.
	if scope.L4 != r.scopeAt(run.ScopeIdx).Scope.L4 {
		return
	}
	// for FinalizeOnEmpty runs, every non-F job under the run's L4 counts
	// automatically without requiring TrackSingleton.  for singleton-only runs,
	// preserve the explicit HasSingletonKey / TrackSingleton opt-in.
	if !run.FinalizeOnEmpty && !hasKey && !trackSingleton {
		return
	}
	r.enrichRunScopeLocked(rIdx, scope)
	if r.addItemLocked(rIdx, itemHash, ptrHash) && run.Finalizing && !run.SawEnqueueWhileFinalizing {
		r.updateRunLocked(rIdx, func(run *trackedRun) {
			run.SawEnqueueWhileFinalizing = true
		})
	}
}

// OnItemMoved relinks a counted item into newPtrHash in O(1).  never changes
// NormalJobs or releases a lock.
func (r *runTracker) OnItemMoved(itemHash queue.ItemKey, newPtrHash coldqueue.PointerHash) {
	r.mu.Lock()
	defer r.mu.Unlock()
	iIdx, ok := r.itemToIdx[itemHash]
	if !ok {
		return
	}
	r.relinkItemPtrLocked(iIdx, newPtrHash)
}

// OnItemRemoved idempotently removes itemHash from tracking and runs
// onRunReachedZeroLocked when NormalJobs reaches 0.
func (r *runTracker) OnItemRemoved(itemHash queue.ItemKey) (toFinalize []FinalizeSpec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	iIdx, ok := r.itemToIdx[itemHash]
	if !ok {
		return nil
	}
	rIdx := r.unlinkItemFromBothLocked(iIdx, true)
	if r.runAt(rIdx).NormalJobs == 0 {
		r.onRunReachedZeroLocked(rIdx, &toFinalize)
		r.compactIfEmptyLocked()
	}
	return toFinalize
}

// OnFinalizeAcked handles AckLease of the finalize job F:
//   - untrack (NormalJobs == 0 && !SawEnqueueWhileFinalizing): untracks the run
//     and returns rearmed = false, reEnqueue = nil.
//   - re-finalize (NormalJobs == 0 && SawEnqueueWhileFinalizing): a normal
//     job J was newly added while F_1 was live and already exited before
//     AckLease(F_1) applied.  keeps Finalizing = true, clears the bit, and
//     returns reEnqueue != nil so the caller immediately re-enqueues F_2 by
//     reusing F_1's arena handle directly (zero allocation, infallible).
//   - re-arm (NormalJobs > 0): clears Finalizing and SawEnqueueWhileFinalizing,
//     increments unfinalizedCount, and returns rearmed = true so the caller
//     increments FinalizeRearmCount.
func (r *runTracker) OnFinalizeAcked(groupID [16]byte) (rearmed bool, reEnqueue *FinalizeSpec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rIdx, ok := r.runIdx[groupID]
	if !ok {
		return false, nil
	}
	run := r.runAt(rIdx)
	if !run.Finalizing {
		return false, nil
	}
	if run.PendingFinalize {
		run.PendingFinalize = false
		r.bumpRunRevLocked(rIdx)
		if r.pendingFinalizeCount > 0 {
			r.pendingFinalizeCount--
		}
	}
	sawEnqueue := run.SawEnqueueWhileFinalizing
	if sawEnqueue {
		r.updateRunLocked(rIdx, func(run *trackedRun) {
			run.SawEnqueueWhileFinalizing = false
		})
	}
	if run.NormalJobs == 0 {
		if sawEnqueue && run.FinalizeOnEmpty {
			spec := FinalizeSpec{
				GroupID: run.GroupID,
				Scope:   r.scopeAt(run.ScopeIdx).Scope,
			}
			return false, &spec
		}
		r.updateRunLocked(rIdx, func(run *trackedRun) {
			run.Finalizing = false
		})
		if run.LockIdx != 0 {
			r.releaseLockOnlyLocked(rIdx)
		}
		r.freeRunLocked(rIdx)
		r.compactIfEmptyLocked()
		return false, nil
	}
	r.updateRunLocked(rIdx, func(run *trackedRun) {
		run.Finalizing = false
	})
	if run.FinalizeOnEmpty {
		r.unfinalizedCount++
		return true, nil
	}
	if run.LockIdx == 0 {
		r.clearRunItemsLocked(rIdx)
		r.freeRunLocked(rIdx)
		r.compactIfEmptyLocked()
	}
	return false, nil
}

// OnCancelGroup removes all tracked normal items of groupID in O(jobs in run)
// and runs onRunReachedZeroLocked (leaving any live F untouched).
func (r *runTracker) OnCancelGroup(groupID [16]byte) (toFinalize []FinalizeSpec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rIdx, ok := r.runIdx[groupID]
	if !ok {
		return nil
	}
	r.clearRunItemsLocked(rIdx)
	r.onRunReachedZeroLocked(rIdx, &toFinalize)
	r.compactIfEmptyLocked()
	return toFinalize
}

// OnCancelPointer removes all tracked normal items on ptrHash in O(k) and
// runs onRunReachedZeroLocked for every run whose NormalJobs hits 0.
func (r *runTracker) OnCancelPointer(ptrHash coldqueue.PointerHash) (toFinalize []FinalizeSpec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	pIdx, ok := r.ptrIdx[ptrHash]
	if !ok {
		return nil
	}
	cur := r.ptrAt(pIdx).HeadItem
	for cur != 0 {
		next := r.itemAt(cur).PtrNext
		rIdx := r.unlinkItemFromBothLocked(cur, false)
		if r.runAt(rIdx).NormalJobs == 0 {
			r.onRunReachedZeroLocked(rIdx, &toFinalize)
		}
		cur = next
	}
	r.freePtrLocked(pIdx)
	r.compactIfEmptyLocked()
	return toFinalize
}

// OnBulkCancel walks all scopeSlots under groupScope in O(tracked runs of function),
// removing all tracked normal items of runs whose GroupTimestampMS(GroupID)
// lies in [startMS, endMS] inclusive, and runs onRunReachedZeroLocked for each.
func (r *runTracker) OnBulkCancel(groupScope [16]byte, startMS, endMS int64) (toFinalize []FinalizeSpec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for sIdx := r.l4ScopeHead[groupScope]; sIdx != 0; {
		nextScope := r.scopeAt(sIdx).L4Next
		cur := r.scopeAt(sIdx).HeadRun
		for cur != 0 {
			run := r.runAt(cur)
			next := run.ScopeNext
			ts := coldqueue.GroupTimestampMS(run.GroupID)
			if ts >= startMS && ts <= endMS {
				r.clearRunItemsLocked(cur)
				r.onRunReachedZeroLocked(cur, &toFinalize)
			}
			cur = next
		}
		sIdx = nextScope
	}
	r.compactIfEmptyLocked()
	return toFinalize
}

// GetRunID returns the GroupID that currently owns singleton lock lk, if any.
func (r *runTracker) GetRunID(lk singletonLockKey) ([16]byte, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	lIdx, ok := r.lockIdx[lk]
	if !ok {
		return [16]byte{}, false
	}
	return r.runAt(r.lockAt(lIdx).RunIdx).GroupID, true
}

// ReleaseRunID atomically releases singleton lock lk if a run owns it (and if
// expectedGroupID is zero or matches the current owner).  if the run is not
// tracked for FinalizeOnEmpty/Finalizing, frees its trackedRun and items.
func (r *runTracker) ReleaseRunID(lk singletonLockKey, expectedGroupID [16]byte) ([16]byte, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	lIdx, ok := r.lockIdx[lk]
	if !ok {
		return [16]byte{}, false
	}
	rIdx := r.lockAt(lIdx).RunIdx
	run := r.runAt(rIdx)
	var zero [16]byte
	if expectedGroupID != zero && run.GroupID != expectedGroupID {
		return [16]byte{}, false
	}
	owner := run.GroupID
	r.releaseLockOnlyLocked(rIdx)
	if !run.FinalizeOnEmpty && !run.Finalizing {
		r.clearRunItemsLocked(rIdx)
		r.freeRunLocked(rIdx)
		r.compactIfEmptyLocked()
	}
	return owner, true
}

// Clear resets all tracker state.
func (r *runTracker) Clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resetAllLocked()
}

// SnapshotUnsorted returns a lossless copy of all tracked runs without sorting
// so checkpoint capture can release both r.mu and Table.cmu before running
// O(N log N) sorting via sortRunTrackerSnapshot.
func (r *runTracker) SnapshotUnsorted() []RunTrackerSnapshotEntry {
	r.mu.RLock()
	out := r.snapshotUnsortedLocked()
	r.mu.RUnlock()
	return out
}

func sortRunTrackerSnapshot(out []RunTrackerSnapshotEntry) {
	for i := range out {
		if len(out[i].Items) > 1 {
			items := out[i].Items
			sort.Slice(items, func(a, b int) bool {
				return bytes.Compare(items[a].ItemIDHash[:], items[b].ItemIDHash[:]) < 0
			})
		}
	}
	if len(out) > 1 {
		sort.Slice(out, func(i, j int) bool {
			return bytes.Compare(out[i].GroupID[:], out[j].GroupID[:]) < 0
		})
	}
}

// Snapshot returns a deterministically sorted, lossless copy of all tracked
// runs (FinalizeOnEmpty, Finalizing, and singleton locks) for 0x13 checkpoints.
// never mutates or filters state.
func (r *runTracker) Snapshot() []RunTrackerSnapshotEntry {
	out := r.SnapshotUnsorted()
	sortRunTrackerSnapshot(out)
	return out
}

func (r *runTracker) snapshotUnsortedLocked() []RunTrackerSnapshotEntry {
	if r.runActive == 0 {
		return nil
	}
	out := make([]RunTrackerSnapshotEntry, 0, r.runActive)
	for _, rIdx := range r.runIdx {
		run := r.runAt(rIdx)
		scope := r.scopeAt(run.ScopeIdx).Scope
		var hasSgl bool
		var sglKey [16]byte
		if run.LockIdx != 0 {
			hasSgl = true
			sglKey = r.lockAt(run.LockIdx).KeyHash
		}
		var items []RunTrackerSnapshotItem
		if run.NormalJobs > 0 {
			items = make([]RunTrackerSnapshotItem, 0, run.NormalJobs)
			for cur := run.HeadItem; cur != 0; cur = r.itemAt(cur).RunNext {
				it := r.itemAt(cur)
				items = append(items, RunTrackerSnapshotItem{
					ItemIDHash:  it.ItemHash,
					PointerHash: r.ptrAt(it.PtrIdx).Hash,
				})
			}
		}
		out = append(out, RunTrackerSnapshotEntry{
			GroupID:                   run.GroupID,
			Scope:                     scope,
			FinalizeOnEmpty:           run.FinalizeOnEmpty,
			Finalizing:                run.Finalizing,
			SawEnqueueWhileFinalizing: run.SawEnqueueWhileFinalizing,
			HasSingleton:              hasSgl,
			SingletonKey:              sglKey,
			Items:                     items,
		})
	}
	return out
}

func (r *runTracker) snapshotLocked() []RunTrackerSnapshotEntry {
	out := r.snapshotUnsortedLocked()
	sortRunTrackerSnapshot(out)
	return out
}

// SingletonSnapshot returns a deterministically sorted projection of active
// singleton locks for compatibility with existing singleton verification tests.
func (r *runTracker) SingletonSnapshot() []SingletonSnapshotEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.lockActive == 0 {
		return nil
	}
	out := make([]SingletonSnapshotEntry, 0, r.lockActive)
	for lk, lIdx := range r.lockIdx {
		rIdx := r.lockAt(lIdx).RunIdx
		run := r.runAt(rIdx)
		scope := r.scopeAt(run.ScopeIdx).Scope
		items := make([]SingletonSnapshotItem, 0, run.NormalJobs)
		for cur := run.HeadItem; cur != 0; cur = r.itemAt(cur).RunNext {
			it := r.itemAt(cur)
			items = append(items, SingletonSnapshotItem{
				ItemIDHash:  it.ItemHash,
				Scope:       scope,
				PointerHash: r.ptrAt(it.PtrIdx).Hash,
			})
		}
		sort.Slice(items, func(i, j int) bool {
			return bytes.Compare(items[i].ItemIDHash[:], items[j].ItemIDHash[:]) < 0
		})
		out = append(out, SingletonSnapshotEntry{
			ScopeL4: lk.ScopeL4,
			KeyHash: lk.KeyHash,
			GroupID: run.GroupID,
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

// Restore replaces all runTracker state from a 0x13 checkpoint snapshot and
// verifies full structural bijection and secondary index invariants.
func (r *runTracker) Restore(entries []RunTrackerSnapshotEntry) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resetAllLocked()
	if err := r.restoreLocked(entries); err != nil {
		r.resetAllLocked()
		return err
	}
	return nil
}

func (r *runTracker) restoreLocked(entries []RunTrackerSnapshotEntry) error {
	for i := range entries {
		e := &entries[i]
		if e.Finalizing && !e.FinalizeOnEmpty {
			return fmt.Errorf("statestore/queue: runTracker snapshot entry %d has Finalizing without FinalizeOnEmpty: %w", i, errBadCheckpoint)
		}
		if e.SawEnqueueWhileFinalizing && !e.Finalizing {
			return fmt.Errorf("statestore/queue: runTracker snapshot entry %d has SawEnqueueWhileFinalizing without Finalizing: %w", i, errBadCheckpoint)
		}
		if !e.FinalizeOnEmpty && !e.Finalizing && !e.HasSingleton {
			return fmt.Errorf("statestore/queue: runTracker snapshot entry %d has no tracking reason: %w", i, errBadCheckpoint)
		}
		if e.HasSingleton && len(e.Items) == 0 {
			return fmt.Errorf("statestore/queue: runTracker singleton entry %d has 0 items: %w", i, errBadCheckpoint)
		}
		if !e.Finalizing && len(e.Items) == 0 {
			return fmt.Errorf("statestore/queue: runTracker non-finalizing entry %d has 0 items: %w", i, errBadCheckpoint)
		}
		if _, dup := r.runIdx[e.GroupID]; dup {
			return fmt.Errorf("statestore/queue: duplicate runTracker groupID in snapshot: %w", errBadCheckpoint)
		}
		if e.HasSingleton {
			lk := singletonLockKey{ScopeL4: e.Scope.L4, KeyHash: e.SingletonKey}
			if _, dup := r.lockIdx[lk]; dup {
				return fmt.Errorf("statestore/queue: duplicate singleton lock key in snapshot: %w", errBadCheckpoint)
			}
		}
		rIdx := r.allocRunLocked(e.GroupID, e.Scope, e.FinalizeOnEmpty)
		if e.Finalizing {
			r.updateRunLocked(rIdx, func(run *trackedRun) {
				run.Finalizing = true
				run.SawEnqueueWhileFinalizing = e.SawEnqueueWhileFinalizing
			})
			if e.FinalizeOnEmpty {
				r.unfinalizedCount--
			}
		}
		if e.HasSingleton {
			lk := singletonLockKey{ScopeL4: e.Scope.L4, KeyHash: e.SingletonKey}
			r.allocLockLocked(lk, rIdx)
		}
		for j := range e.Items {
			it := &e.Items[j]
			if _, dup := r.itemToIdx[it.ItemIDHash]; dup {
				return fmt.Errorf("statestore/queue: duplicate runTracker item in snapshot: %w", errBadCheckpoint)
			}
			r.addItemLocked(rIdx, it.ItemIDHash, it.PointerHash)
		}
	}
	return nil
}

// Equal reports whether r and other have bit-for-bit identical tracked run state.
func (r *runTracker) Equal(other *runTracker) bool {
	if r == other {
		return true
	}
	if r == nil || other == nil {
		return false
	}
	return RunTrackerSnapshotsEqual(r.Snapshot(), other.Snapshot())
}

// RunTrackerSnapshotsEqual reports whether two sorted RunTrackerSnapshotEntry
// slices are bit-for-bit identical.
func RunTrackerSnapshotsEqual(a, b []RunTrackerSnapshotEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].GroupID != b[i].GroupID ||
			a[i].Scope != b[i].Scope ||
			a[i].FinalizeOnEmpty != b[i].FinalizeOnEmpty ||
			a[i].Finalizing != b[i].Finalizing ||
			a[i].SawEnqueueWhileFinalizing != b[i].SawEnqueueWhileFinalizing ||
			a[i].HasSingleton != b[i].HasSingleton ||
			a[i].SingletonKey != b[i].SingletonKey {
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

// VerifyInvariants checks exact slab/map bijections, intrusive DLL integrity,
// singleton lock coupling, unfinalizedCount conservation, and free-list bounds.
func (r *runTracker) VerifyInvariants() error {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if int(r.scopeActive) != len(r.scopeIdx) {
		return fmt.Errorf("runTracker scopeActive=%d != len(scopeIdx)=%d", r.scopeActive, len(r.scopeIdx))
	}
	if int(r.ptrActive) != len(r.ptrIdx) {
		return fmt.Errorf("runTracker ptrActive=%d != len(ptrIdx)=%d", r.ptrActive, len(r.ptrIdx))
	}
	if int(r.runActive) != len(r.runIdx) {
		return fmt.Errorf("runTracker runActive=%d != len(runIdx)=%d", r.runActive, len(r.runIdx))
	}
	if int(r.itemActive) != len(r.itemToIdx) {
		return fmt.Errorf("runTracker itemActive=%d != len(itemToIdx)=%d", r.itemActive, len(r.itemToIdx))
	}
	if int(r.lockActive) != len(r.lockIdx) {
		return fmt.Errorf("runTracker lockActive=%d != len(lockIdx)=%d", r.lockActive, len(r.lockIdx))
	}

	// verify scope slabs, per-scope run DLLs, and l4ScopeHead bucket DLLs.
	var totalScopeRuns uint32
	for sc, sIdx := range r.scopeIdx {
		if sIdx == 0 || int(sIdx) > len(r.scopes) {
			return fmt.Errorf("runTracker invalid scopeIdx %d", sIdx)
		}
		sl := r.scopeAt(sIdx)
		if sl.Scope != sc || sl.RefCnt == 0 {
			return fmt.Errorf("runTracker scope slot %d mismatch (ref=%d)", sIdx, sl.RefCnt)
		}
		var seen uint32
		var prev uint32
		for cur := sl.HeadRun; cur != 0; {
			if cur == 0 || int(cur) > len(r.runs) || seen > sl.RefCnt {
				return fmt.Errorf("runTracker corrupt scope DLL at scope %d", sIdx)
			}
			run := r.runAt(cur)
			if !run.inUse || run.ScopeIdx != sIdx || run.ScopePrev != prev {
				return fmt.Errorf("runTracker scope DLL link mismatch at run %d", cur)
			}
			prev = cur
			cur = run.ScopeNext
			seen++
		}
		if seen != sl.RefCnt {
			return fmt.Errorf("runTracker scope %d RefCnt=%d != DLL len=%d", sIdx, sl.RefCnt, seen)
		}
		totalScopeRuns += seen
	}
	if totalScopeRuns != r.runActive {
		return fmt.Errorf("runTracker total scope runs=%d != runActive=%d", totalScopeRuns, r.runActive)
	}
	var totalL4Scopes uint32
	for l4, head := range r.l4ScopeHead {
		if head == 0 || int(head) > len(r.scopes) {
			return fmt.Errorf("runTracker invalid l4ScopeHead %d for L4 %x", head, l4)
		}
		var prev uint32
		for cur := head; cur != 0; {
			if int(cur) > len(r.scopes) || totalL4Scopes > r.scopeActive {
				return fmt.Errorf("runTracker corrupt l4ScopeHead DLL for L4 %x", l4)
			}
			sl := r.scopeAt(cur)
			if sl.RefCnt == 0 || sl.Scope.L4 != l4 || sl.L4Prev != prev {
				return fmt.Errorf("runTracker l4ScopeHead link mismatch at scope %d", cur)
			}
			if gotIdx, ok := r.scopeIdx[sl.Scope]; !ok || gotIdx != cur {
				return fmt.Errorf("runTracker l4ScopeHead scope %d missing from scopeIdx", cur)
			}
			prev = cur
			cur = sl.L4Next
			totalL4Scopes++
		}
	}
	if totalL4Scopes != r.scopeActive {
		return fmt.Errorf("runTracker total l4ScopeHead scopes=%d != scopeActive=%d", totalL4Scopes, r.scopeActive)
	}

	// verify ptr slabs and per-pointer item DLLs.
	var totalPtrItems uint32
	for ph, pIdx := range r.ptrIdx {
		if pIdx == 0 || int(pIdx) > len(r.ptrs) {
			return fmt.Errorf("runTracker invalid ptrIdx %d", pIdx)
		}
		pl := r.ptrAt(pIdx)
		if pl.Hash != ph || pl.Count == 0 {
			return fmt.Errorf("runTracker ptr slot %d mismatch (count=%d)", pIdx, pl.Count)
		}
		var seen uint32
		var prev uint32
		for cur := pl.HeadItem; cur != 0; {
			if cur == 0 || int(cur) > len(r.items) || seen > pl.Count {
				return fmt.Errorf("runTracker corrupt ptr DLL at ptr %d", pIdx)
			}
			it := r.itemAt(cur)
			if it.RunIdx == 0 || it.PtrIdx != pIdx || it.PtrPrev != prev {
				return fmt.Errorf("runTracker ptr DLL link mismatch at item %d", cur)
			}
			if gotIdx, ok := r.itemToIdx[it.ItemHash]; !ok || gotIdx != cur {
				return fmt.Errorf("runTracker ptr DLL item %x missing from itemToIdx", it.ItemHash)
			}
			prev = cur
			cur = it.PtrNext
			seen++
		}
		if seen != pl.Count {
			return fmt.Errorf("runTracker ptr %d Count=%d != DLL len=%d", pIdx, pl.Count, seen)
		}
		totalPtrItems += seen
	}
	if totalPtrItems != r.itemActive {
		return fmt.Errorf("runTracker total ptr items=%d != itemActive=%d", totalPtrItems, r.itemActive)
	}

	// verify runs, per-run item DLLs, singleton locks, and unfinalizedCount.
	var totalRunItems uint32
	var wantUnfinalized uint32
	var wantPendingFinalize uint32
	var lockedRuns uint32
	for gid, rIdx := range r.runIdx {
		if rIdx == 0 || int(rIdx) > len(r.runs) {
			return fmt.Errorf("runTracker invalid runIdx %d", rIdx)
		}
		run := r.runAt(rIdx)
		if !run.inUse || run.GroupID != gid {
			return fmt.Errorf("runTracker run slot %d mismatch", rIdx)
		}
		if run.Finalizing && !run.FinalizeOnEmpty {
			return fmt.Errorf("runTracker run %x has Finalizing=true without FinalizeOnEmpty", gid)
		}
		if run.SawEnqueueWhileFinalizing && !run.Finalizing {
			return fmt.Errorf("runTracker run %x has SawEnqueueWhileFinalizing=true while Finalizing=false", gid)
		}
		if run.PendingFinalize && !run.Finalizing {
			return fmt.Errorf("runTracker run %x has PendingFinalize=true while Finalizing=false", gid)
		}
		if run.PendingFinalize {
			wantPendingFinalize++
		}
		if !run.FinalizeOnEmpty && !run.Finalizing && run.LockIdx == 0 {
			return fmt.Errorf("runTracker orphaned run %x with no tracking flags or lock", gid)
		}
		if !run.Finalizing && run.NormalJobs == 0 {
			return fmt.Errorf("runTracker non-finalizing run %x has NormalJobs=0", gid)
		}
		if run.FinalizeOnEmpty && !run.Finalizing {
			wantUnfinalized++
		}
		if run.LockIdx != 0 {
			lockedRuns++
			if run.NormalJobs == 0 {
				return fmt.Errorf("runTracker singleton lock held with NormalJobs=0 for run %x", gid)
			}
			if int(run.LockIdx) > len(r.locks) {
				return fmt.Errorf("runTracker invalid lockIdx %d for run %x", run.LockIdx, gid)
			}
			ls := r.lockAt(run.LockIdx)
			if ls.RunIdx != rIdx {
				return fmt.Errorf("runTracker lock %d RunIdx=%d != %d", run.LockIdx, ls.RunIdx, rIdx)
			}
			if ls.ScopeL4 != r.scopeAt(run.ScopeIdx).Scope.L4 {
				return fmt.Errorf("runTracker lock %d ScopeL4 mismatch with run %x scope", run.LockIdx, gid)
			}
			lk := singletonLockKey{ScopeL4: ls.ScopeL4, KeyHash: ls.KeyHash}
			if gotLIdx, ok := r.lockIdx[lk]; !ok || gotLIdx != run.LockIdx {
				return fmt.Errorf("runTracker lockIdx bijection violated for run %x", gid)
			}
		}
		var seen uint32
		var prev uint32
		for cur := run.HeadItem; cur != 0; {
			if cur == 0 || int(cur) > len(r.items) || seen > run.NormalJobs {
				return fmt.Errorf("runTracker corrupt run DLL at run %d", rIdx)
			}
			it := r.itemAt(cur)
			if it.RunIdx != rIdx || it.RunPrev != prev {
				return fmt.Errorf("runTracker run DLL link mismatch at item %d", cur)
			}
			if gotIdx, ok := r.itemToIdx[it.ItemHash]; !ok || gotIdx != cur {
				return fmt.Errorf("runTracker run DLL item %x missing from itemToIdx", it.ItemHash)
			}
			prev = cur
			cur = it.RunNext
			seen++
		}
		if seen != run.NormalJobs {
			return fmt.Errorf("runTracker run %x NormalJobs=%d != DLL len=%d", gid, run.NormalJobs, seen)
		}
		totalRunItems += seen
	}
	if totalRunItems != r.itemActive {
		return fmt.Errorf("runTracker total run items=%d != itemActive=%d", totalRunItems, r.itemActive)
	}
	if lockedRuns != r.lockActive {
		return fmt.Errorf("runTracker lockedRuns=%d != lockActive=%d", lockedRuns, r.lockActive)
	}
	if wantUnfinalized != r.unfinalizedCount {
		return fmt.Errorf("runTracker unfinalizedCount=%d != want=%d", r.unfinalizedCount, wantUnfinalized)
	}
	if wantPendingFinalize != r.pendingFinalizeCount {
		return fmt.Errorf("runTracker pendingFinalizeCount=%d != want=%d", r.pendingFinalizeCount, wantPendingFinalize)
	}
	var wantFOE uint32
	var wantDigest trackerDigest
	for _, rIdx := range r.runIdx {
		if r.runAt(rIdx).FinalizeOnEmpty {
			wantFOE++
		}
		wantDigest.add(r.runDigestLocked(rIdx))
	}
	for _, iIdx := range r.itemToIdx {
		wantDigest.add(r.itemDigestLocked(iIdx))
	}
	if wantFOE != r.foeCount {
		return fmt.Errorf("runTracker foeCount=%d != want=%d", r.foeCount, wantFOE)
	}
	if wantDigest != r.digest {
		return fmt.Errorf("runTracker digest=%x != recomputed %x", r.digest, wantDigest)
	}

	// verify lockIdx bijection.
	for lk, lIdx := range r.lockIdx {
		if lIdx == 0 || int(lIdx) > len(r.locks) {
			return fmt.Errorf("runTracker invalid lockIdx %d", lIdx)
		}
		ls := r.lockAt(lIdx)
		if ls.ScopeL4 != lk.ScopeL4 || ls.KeyHash != lk.KeyHash || ls.RunIdx == 0 {
			return fmt.Errorf("runTracker lock slot %d mismatch", lIdx)
		}
		if r.runAt(ls.RunIdx).LockIdx != lIdx {
			return fmt.Errorf("runTracker lock %d reverse mismatch with run %d", lIdx, ls.RunIdx)
		}
	}

	// verify free-list accounting across all 5 slabs.
	checkFree := func(name string, total int, active uint32, head uint32, nextFn func(uint32) uint32) error {
		var freeCnt uint32
		limit := uint32(total)
		for cur := head; cur != 0; {
			if cur > limit || freeCnt > limit {
				return fmt.Errorf("runTracker %s free list corrupt", name)
			}
			freeCnt++
			cur = nextFn(cur)
		}
		if active+freeCnt != limit {
			return fmt.Errorf("runTracker %s active(%d)+free(%d) != len(%d)", name, active, freeCnt, limit)
		}
		return nil
	}
	if err := checkFree("scopes", len(r.scopes), r.scopeActive, r.scopeFreeHead, func(i uint32) uint32 { return r.scopes[i-1].NextFree }); err != nil {
		return err
	}
	if err := checkFree("ptrs", len(r.ptrs), r.ptrActive, r.ptrFreeHead, func(i uint32) uint32 { return r.ptrs[i-1].NextFree }); err != nil {
		return err
	}
	if err := checkFree("runs", len(r.runs), r.runActive, r.runFreeHead, func(i uint32) uint32 { return r.runs[i-1].ScopeNext }); err != nil {
		return err
	}
	if err := checkFree("items", len(r.items), r.itemActive, r.itemFreeHead, func(i uint32) uint32 { return r.items[i-1].RunNext }); err != nil {
		return err
	}
	if err := checkFree("locks", len(r.locks), r.lockActive, r.lockFreeHead, func(i uint32) uint32 { return r.locks[i-1].NextFree }); err != nil {
		return err
	}
	if r.evictedRunCount < 0 || r.evictedRunItemCount < 0 || r.evictedRunFOECount < 0 ||
		r.evictedRunUnfinalizedCount < 0 || r.evictedSingletonLockCount < 0 {
		return fmt.Errorf("runTracker negative evicted counts: runs=%d items=%d foe=%d unfin=%d locks=%d",
			r.evictedRunCount, r.evictedRunItemCount, r.evictedRunFOECount, r.evictedRunUnfinalizedCount, r.evictedSingletonLockCount)
	}
	if r.evictedRunFOECount > r.evictedRunCount ||
		r.evictedRunUnfinalizedCount > r.evictedRunFOECount ||
		r.evictedSingletonLockCount > r.evictedRunCount {
		return fmt.Errorf("runTracker evicted count bounds violated: runs=%d foe=%d unfin=%d locks=%d",
			r.evictedRunCount, r.evictedRunFOECount, r.evictedRunUnfinalizedCount, r.evictedSingletonLockCount)
	}
	if r.evictedRunCount == 0 && (r.evictedRunItemCount != 0 || r.evictedRunFOECount != 0 ||
		r.evictedRunUnfinalizedCount != 0 || r.evictedSingletonLockCount != 0 ||
		r.evictedDigest != (trackerDigest{})) {
		return fmt.Errorf("runTracker zero evictedRunCount with non-zero evicted state: items=%d foe=%d unfin=%d locks=%d digest=%x",
			r.evictedRunItemCount, r.evictedRunFOECount, r.evictedRunUnfinalizedCount, r.evictedSingletonLockCount, r.evictedDigest)
	}

	return nil
}

type coldRunCandidateRef struct {
	GroupID [16]byte
	Rev     uint64
}

type coldRunEvictCandidate struct {
	Meta ColdRunMeta
	Rev  uint64
}

type coldRunCancelDelta struct {
	DigestDelta        trackerDigest
	RunDelta           int64
	ItemDelta          int64
	FOEDelta           int64
	UnfinalizedDelta   int64
	SingletonLockDelta int64
	PendingFinDelta    int64
	VersionWriteCount  uint64
}

type runTrackerEvictedState struct {
	RunCount            int64
	RunItemCount        int64
	RunFOECount         int64
	RunUnfinalizedCount int64
	SingletonLockCount  int64
	Digest              [16]byte
}

func (r *runTracker) evictedState() runTrackerEvictedState {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return runTrackerEvictedState{
		RunCount:            r.evictedRunCount,
		RunItemCount:        r.evictedRunItemCount,
		RunFOECount:         r.evictedRunFOECount,
		RunUnfinalizedCount: r.evictedRunUnfinalizedCount,
		SingletonLockCount:  r.evictedSingletonLockCount,
		Digest:              r.evictedDigest.bytes(),
	}
}

func (r *runTracker) restoreEvictedState(st runTrackerEvictedState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.evictedRunCount = st.RunCount
	r.evictedRunItemCount = st.RunItemCount
	r.evictedRunFOECount = st.RunFOECount
	r.evictedRunUnfinalizedCount = st.RunUnfinalizedCount
	r.evictedSingletonLockCount = st.SingletonLockCount
	r.evictedDigest = trackerDigestFromBytes(st.Digest)
}

const coldRunSampleMaxSlotsPerLock = 1024

// sampleEvictableRunRefs steps a resumable cursor over resident runs under
// r.mu.RLock() alone, stopping as soon as maxCandidates eligible runs are
// sampled or maxSlotsToScan (clamped to coldRunSampleMaxSlotsPerLock) slab
// slots have been examined so checkpoint sweeps never keep r.mu read-locked across
// unbounded resident slabs.
func (r *runTracker) sampleEvictableRunRefs(maxCandidates, maxSlotsToScan int) (refs []coldRunCandidateRef, slotsScanned int, totalSlots int) {
	if maxCandidates <= 0 {
		return nil, 0, 0
	}
	r.mu.RLock()
	n := uint32(len(r.runs))
	if n == 0 || r.runActive == 0 {
		r.mu.RUnlock()
		return nil, 0, 0
	}
	cursor := r.evictScanCursor.Load()
	if cursor >= n {
		cursor = 0
	}
	maxScan := maxSlotsToScan
	if maxScan <= 0 || maxScan > coldRunSampleMaxSlotsPerLock {
		maxScan = coldRunSampleMaxSlotsPerLock
	}
	if maxScan > int(n) {
		maxScan = int(n)
	}
	var zero16 [16]byte
	out := make([]coldRunCandidateRef, 0, min(maxCandidates, int(r.runActive)))
	idx := cursor
	scanned := 0
	for scanned < maxScan && len(out) < maxCandidates {
		run := &r.runs[idx]
		if run.inUse && !run.Finalizing && run.NormalJobs > 0 && run.NormalJobs <= MaxEvictableRunItems &&
			r.scopeAt(run.ScopeIdx).Scope.L4 != zero16 {
			out = append(out, coldRunCandidateRef{
				GroupID: run.GroupID,
				Rev:     r.runRevs[idx],
			})
		}
		scanned++
		idx++
		if idx >= n {
			idx = 0
		}
	}
	r.evictScanCursor.Store(idx)
	hook := r.evictSampleChunkHook
	r.mu.RUnlock()
	if hook != nil {
		hook(scanned)
	}
	return out, scanned, int(n)
}

// snapshotRunsIfRevMatches snapshots full ColdRunMeta records under r.mu.RLock()
// alone for refs whose run is still resident with matching revision and
// eviction eligibility.
func (r *runTracker) snapshotRunsIfRevMatches(refs []coldRunCandidateRef) []coldRunEvictCandidate {
	if len(refs) == 0 {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	var zero16 [16]byte
	out := make([]coldRunEvictCandidate, 0, len(refs))
	for _, ref := range refs {
		rIdx, ok := r.runIdx[ref.GroupID]
		if !ok {
			continue
		}
		run := r.runAt(rIdx)
		scope := r.scopeAt(run.ScopeIdx).Scope
		if !run.inUse || r.runRevAt(rIdx) != ref.Rev || run.Finalizing || run.NormalJobs == 0 || run.NormalJobs > MaxEvictableRunItems || scope.L4 == zero16 {
			continue
		}
		var hasSgl bool
		var sglKey [16]byte
		if run.LockIdx != 0 {
			hasSgl = true
			sglKey = r.lockAt(run.LockIdx).KeyHash
		}
		items := make([]ColdRunItem, 0, run.NormalJobs)
		for cur := run.HeadItem; cur != 0; cur = r.itemAt(cur).RunNext {
			it := r.itemAt(cur)
			items = append(items, ColdRunItem{
				ItemIDHash:  it.ItemHash,
				PointerHash: r.ptrAt(it.PtrIdx).Hash,
			})
		}
		if len(items) > 1 {
			sortColdRunItems(items)
		}
		out = append(out, coldRunEvictCandidate{
			Meta: ColdRunMeta{
				GroupID:         run.GroupID,
				Scope:           scope,
				FinalizeOnEmpty: run.FinalizeOnEmpty,
				Finalizing:      false,
				HasSingleton:    hasSgl,
				SingletonKey:    sglKey,
				NormalJobs:      run.NormalJobs,
				Items:           items,
			},
			Rev: ref.Rev,
		})
	}
	return out
}

// verifyCandidatesRevMatch reports whether every candidate in cands is still
// resident, non-finalizing, non-zero-L4, within item bounds, and at its exact
// snapshotted rev.
func (r *runTracker) verifyCandidatesRevMatch(cands []coldRunEvictCandidate) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var zero16 [16]byte
	for i := range cands {
		c := &cands[i]
		rIdx, ok := r.runIdx[c.Meta.GroupID]
		if !ok {
			return false
		}
		run := r.runAt(rIdx)
		if !run.inUse || r.runRevAt(rIdx) != c.Rev || run.Finalizing || run.NormalJobs == 0 || run.NormalJobs > MaxEvictableRunItems ||
			r.scopeAt(run.ScopeIdx).Scope.L4 == zero16 {
			return false
		}
	}
	return true
}

// applyColdRunCancelDelta atomically applies digest and counter deltas from a
// published disk-to-disk wide cancel against evicted cold runs.
func (r *runTracker) applyColdRunCancelDelta(delta coldRunCancelDelta) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.evictedDigest.add(delta.DigestDelta)
	r.evictedRunCount += delta.RunDelta
	r.evictedRunItemCount += delta.ItemDelta
	r.evictedRunFOECount += delta.FOEDelta
	r.evictedRunUnfinalizedCount += delta.UnfinalizedDelta
	r.evictedSingletonLockCount += delta.SingletonLockDelta
}

func (r *runTracker) hasResidentLock(lk singletonLockKey) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.lockIdx[lk]
	return ok
}

func (r *runTracker) hasResidentItem(itemKey queue.ItemKey) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.itemToIdx[itemKey]
	return ok
}

func (r *runTracker) evictedRunCountVal() int64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.evictedRunCount
}

func (r *runTracker) evictRunsBatchIfRevMatches(cands []coldRunEvictCandidate) (int, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	evicted := 0
	var zero16 [16]byte
	for i := range cands {
		c := &cands[i]
		rIdx, ok := r.runIdx[c.Meta.GroupID]
		if !ok {
			continue
		}
		run := r.runAt(rIdx)
		if !run.inUse || r.runRevAt(rIdx) != c.Rev || run.Finalizing || run.NormalJobs == 0 || run.NormalJobs > MaxEvictableRunItems ||
			r.scopeAt(run.ScopeIdx).Scope.L4 == zero16 {
			continue
		}
		runDigest := r.runDigestLocked(rIdx)
		for cur := run.HeadItem; cur != 0; cur = r.itemAt(cur).RunNext {
			runDigest.add(r.itemDigestLocked(cur))
		}
		foe := run.FinalizeOnEmpty
		hasLock := run.LockIdx != 0
		normalJobs := int64(run.NormalJobs)

		r.clearRunItemsLocked(rIdx)
		if hasLock {
			r.releaseLockOnlyLocked(rIdx)
		}
		if foe {
			r.unfinalizedCount--
		}
		r.freeRunLocked(rIdx)

		r.evictedDigest.add(runDigest)
		r.evictedRunCount++
		r.evictedRunItemCount += normalJobs
		if foe {
			r.evictedRunFOECount++
			r.evictedRunUnfinalizedCount++
		}
		if hasLock {
			r.evictedSingletonLockCount++
		}
		evicted++
	}
	if evicted > 0 {
		r.compactIfEmptyLocked()
	}
	return evicted, r.evictedRunCount
}

type coldFinalizingEvictCandidate struct {
	Entry PendingFinalizeEntry
	Meta  ColdRunMeta
	Rev   uint64
}

func (r *runTracker) snapshotFinalizingRunsForPending(entries []PendingFinalizeEntry) []coldFinalizingEvictCandidate {
	if len(entries) == 0 {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	var zero16 [16]byte
	out := make([]coldFinalizingEvictCandidate, 0, len(entries))
	for _, pe := range entries {
		if pe.EnqueueLSN == 0 || pe.Scope.L4 == zero16 {
			continue
		}
		rIdx, ok := r.runIdx[pe.GroupID]
		if !ok {
			continue
		}
		run := r.runAt(rIdx)
		if !run.inUse || !run.Finalizing || !run.FinalizeOnEmpty || !run.PendingFinalize ||
			run.SawEnqueueWhileFinalizing || run.NormalJobs != 0 || run.LockIdx != 0 {
			continue
		}
		scope := r.scopeAt(run.ScopeIdx).Scope
		if scope.L4 == zero16 || scope.L4 != pe.Scope.L4 {
			continue
		}
		out = append(out, coldFinalizingEvictCandidate{
			Entry: pe,
			Meta: ColdRunMeta{
				GroupID:         run.GroupID,
				Scope:           scope,
				FinalizeOnEmpty: true,
				Finalizing:      true,
				PendingFinalize: true,
				PendingFinLSN:   pe.EnqueueLSN,
			},
			Rev: r.runRevAt(rIdx),
		})
	}
	return out
}

func (r *runTracker) verifyFinalizingCandidatesRevMatch(cands []coldFinalizingEvictCandidate) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for i := range cands {
		c := &cands[i]
		rIdx, ok := r.runIdx[c.Entry.GroupID]
		if !ok {
			return false
		}
		run := r.runAt(rIdx)
		if !run.inUse || r.runRevAt(rIdx) != c.Rev || !run.Finalizing || !run.FinalizeOnEmpty || !run.PendingFinalize ||
			run.SawEnqueueWhileFinalizing || run.NormalJobs != 0 || run.LockIdx != 0 {
			return false
		}
	}
	return true
}

func (r *runTracker) evictFinalizingRunsBatchIfRevMatches(cands []coldFinalizingEvictCandidate) (int, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	evicted := 0
	for i := range cands {
		c := &cands[i]
		rIdx, ok := r.runIdx[c.Entry.GroupID]
		if !ok {
			continue
		}
		run := r.runAt(rIdx)
		if !run.inUse || r.runRevAt(rIdx) != c.Rev || !run.Finalizing || !run.FinalizeOnEmpty || !run.PendingFinalize ||
			run.SawEnqueueWhileFinalizing || run.NormalJobs != 0 || run.LockIdx != 0 {
			continue
		}
		runDigest := r.runDigestLocked(rIdx)
		r.freeRunLocked(rIdx)
		r.evictedDigest.add(runDigest)
		r.evictedRunCount++
		r.evictedRunFOECount++
		evicted++
	}
	if evicted > 0 {
		r.compactIfEmptyLocked()
	}
	return evicted, r.evictedRunCount
}

func (r *runTracker) hydrateEvictedRunsWithPending(runs []ColdRunMeta, keepPendingFlag bool) (int, int64) {
	if len(runs) == 0 {
		return 0, r.evictedRunCountVal()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	hydrated := 0
	for i := range runs {
		m := &runs[i]
		if _, exists := r.runIdx[m.GroupID]; exists {
			continue
		}
		rIdx := r.allocRunLocked(m.GroupID, m.Scope, m.FinalizeOnEmpty)
		if m.Finalizing {
			r.updateRunLocked(rIdx, func(run *trackedRun) {
				run.Finalizing = true
				run.SawEnqueueWhileFinalizing = m.SawEnqueueWhileFinalizing
			})
			if m.FinalizeOnEmpty {
				r.unfinalizedCount--
			}
			if keepPendingFlag && m.PendingFinalize {
				r.runAt(rIdx).PendingFinalize = true
				r.pendingFinalizeCount++
			}
		}
		if m.HasSingleton {
			r.allocLockLocked(singletonLockKey{ScopeL4: m.Scope.L4, KeyHash: m.SingletonKey}, rIdx)
		}
		skipped := false
		for j := range m.Items {
			it := &m.Items[j]
			// a job with this key that another run counts was enqueued after
			// the run left memory, so the cold count is false.  if the job
			// moves to this run, the other run can finalize while its job is
			// live.
			if existingIdx, ok := r.itemToIdx[it.ItemIDHash]; ok && r.itemAt(existingIdx).RunIdx != rIdx {
				if r.onCorrupt != nil {
					r.onCorrupt(RunTrackerAnomalyCrossRunAdd, m.GroupID, fmt.Errorf("job %x of cold run %x is counted under run %x", it.ItemIDHash, m.GroupID, r.runAt(r.itemAt(existingIdx).RunIdx).GroupID))
				}
				skipped = true
				continue
			}
			r.addItemLocked(rIdx, it.ItemIDHash, it.PointerHash)
		}
		// a run with no jobs left releases its singleton lock.  a FinalizeOnEmpty
		// run stays tracked with no F, and the reconcile pass enqueues its F.
		if run := r.runAt(rIdx); skipped && run.NormalJobs == 0 {
			if run.LockIdx != 0 {
				r.releaseLockOnlyLocked(rIdx)
			}
			if !run.Finalizing && !run.FinalizeOnEmpty {
				r.freeRunLocked(rIdx)
			}
		}
		r.evictedDigest.sub(coldRunDigest(m))
		r.evictedRunCount--
		r.evictedRunItemCount -= int64(len(m.Items))
		if m.FinalizeOnEmpty {
			r.evictedRunFOECount--
			if !m.Finalizing {
				r.evictedRunUnfinalizedCount--
			}
		}
		if m.HasSingleton {
			r.evictedSingletonLockCount--
		}
		hydrated++
	}
	return hydrated, r.evictedRunCount
}
