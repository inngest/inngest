package engine

import (
	"container/heap"
	"math"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const (
	claimWorkReplayEntryOverhead int64 = 256
	claimWorkReplayItemOverhead  int64 = 128

)

// ClaimWorkNonceKey identifies one idempotent ClaimWork attempt from a specific
// worker (OwnerID) with a monotonic per-owner sequence number (Seq).
type ClaimWorkNonceKey struct {
	OwnerID [16]byte
	Seq     uint64
}

type claimWorkReplayEntry struct {
	key         ClaimWorkNonceKey
	resp        queue.ClaimWorkResp
	expiresAtMS int64
	sizeBytes   int64
	prev, next  *claimWorkReplayEntry
	heapIdx     int // index in ClaimWorkReplayCache.expHeap (-1 when unlinked)
}

type claimWorkExpiryHeap []*claimWorkReplayEntry

func (h claimWorkExpiryHeap) Len() int { return len(h) }
func (h claimWorkExpiryHeap) Less(i, j int) bool {
	return h[i].expiresAtMS < h[j].expiresAtMS
}
func (h claimWorkExpiryHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].heapIdx = i
	h[j].heapIdx = j
}
func (h *claimWorkExpiryHeap) Push(x any) {
	e := x.(*claimWorkReplayEntry)
	e.heapIdx = len(*h)
	*h = append(*h, e)
}
func (h *claimWorkExpiryHeap) Pop() any {
	old := *h
	n := len(old)
	e := old[n-1]
	old[n-1] = nil
	e.heapIdx = -1
	*h = old[:n-1]
	return e
}

// ClaimWorkReplayCache is a bounded, thread-safe, primary-local cache of recent
// non-empty ClaimWork responses keyed by (OwnerID, Seq).
//
// A retry with the same nonce on the same primary returns the exact same
// claimed items and LeaseTokens while the provisional lease has sufficient
// remaining TTL (>= minRemainingMS), preventing duplicate claims after
// ErrMutationOutcomeUnknown or lost replies while avoiding returning
// near-expired leases.
//
// Locking rule: ClaimWorkReplayCache.mu is a standalone leaf RWMutex and must
// never be acquired while using any Table, Shard, or ReadyHub lock.
type ClaimWorkReplayCache struct {
	mu             sync.RWMutex
	clearGen       atomic.Uint64
	entryCount     atomic.Int64
	minExpiresAtMS atomic.Int64 // math.MaxInt64 when empty; mirrors expHeap[0].expiresAtMS
	minRemMS       atomic.Int64 // mirrors minRemainingMS for lock-free fast-paths
	onNonEmpty     atomic.Pointer[func()]
	maxEntries     int
	maxBytes       int64
	minRemainingMS int64
	totalBytes     int64
	entries        map[ClaimWorkNonceKey]*claimWorkReplayEntry
	inFlight       map[ClaimWorkNonceKey]chan struct{}
	head           *claimWorkReplayEntry // oldest inserted/updated entry
	tail           *claimWorkReplayEntry // newest inserted/updated entry
	expHeap        claimWorkExpiryHeap   // min-heap ordered by expiresAtMS
}

// NewClaimWorkReplayCache creates a ClaimWorkReplayCache bounded to maxEntries
// (defaults to DefaultClaimWorkReplayMaxEntries when maxEntries <= 0) and
// DefaultClaimWorkReplayMaxBytes.
func NewClaimWorkReplayCache(maxEntries int) *ClaimWorkReplayCache {
	if maxEntries <= 0 {
		maxEntries = queue.DefaultClaimWorkReplayMaxEntries
	}
	c := &ClaimWorkReplayCache{
		maxEntries:     maxEntries,
		maxBytes:       queue.DefaultClaimWorkReplayMaxBytes,
		minRemainingMS: queue.DefaultClaimWorkReplayMinRemainingMS,
		entries:        make(map[ClaimWorkNonceKey]*claimWorkReplayEntry),
		inFlight:       make(map[ClaimWorkNonceKey]chan struct{}),
	}
	c.minExpiresAtMS.Store(math.MaxInt64)
	c.minRemMS.Store(c.minRemainingMS)
	return c
}

func (c *ClaimWorkReplayCache) ensureInitLocked() {
	if c.maxEntries <= 0 {
		c.maxEntries = queue.DefaultClaimWorkReplayMaxEntries
	}
	if c.maxBytes <= 0 {
		c.maxBytes = queue.DefaultClaimWorkReplayMaxBytes
	}
	if c.minRemainingMS <= 0 {
		c.minRemainingMS = queue.DefaultClaimWorkReplayMinRemainingMS
	}
	c.minRemMS.Store(c.minRemainingMS)
	if c.entries == nil {
		c.entries = make(map[ClaimWorkNonceKey]*claimWorkReplayEntry)
	}
	if c.inFlight == nil {
		c.inFlight = make(map[ClaimWorkNonceKey]chan struct{})
	}
}

func (c *ClaimWorkReplayCache) effectiveMinRemainingMS() int64 {
	if v := c.minRemMS.Load(); v > 0 {
		return v
	}
	return queue.DefaultClaimWorkReplayMinRemainingMS
}

func isReplayExpired(expiresAtMS, nowMS, minRem int64) bool {
	if nowMS >= expiresAtMS {
		return true
	}
	return uint64(expiresAtMS)-uint64(nowMS) < uint64(minRem)
}

func estimateClaimWorkRespBytes(resp queue.ClaimWorkResp) int64 {
	size := claimWorkReplayEntryOverhead
	for i := range resp.Items {
		it := &resp.Items[i]
		size += claimWorkReplayItemOverhead + int64(len(it.ItemID)+len(it.ConstraintKeys)+len(it.Payload)+len(it.ClientID))
	}
	return size
}

func (c *ClaimWorkReplayCache) isExpiredLocked(expiresAtMS, nowMS int64) bool {
	return isReplayExpired(expiresAtMS, nowMS, c.minRemainingMS)
}

// syncHeapMetaLocked publishes expHeap[0].expiresAtMS before entryCount so a
// lock-free reader that observes entryCount > 0 never sees a stale MaxInt64.
func (c *ClaimWorkReplayCache) syncHeapMetaLocked() {
	if len(c.expHeap) == 0 {
		c.minExpiresAtMS.Store(math.MaxInt64)
	} else {
		c.minExpiresAtMS.Store(c.expHeap[0].expiresAtMS)
	}
	c.entryCount.Store(int64(len(c.entries)))
}

func (c *ClaimWorkReplayCache) evictLocked(e *claimWorkReplayEntry) {
	c.removeLocked(e)
	if e.heapIdx >= 0 && e.heapIdx < len(c.expHeap) && c.expHeap[e.heapIdx] == e {
		heap.Remove(&c.expHeap, e.heapIdx)
	}
	delete(c.entries, e.key)
	c.totalBytes -= e.sizeBytes
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
	c.syncHeapMetaLocked()
}

func (c *ClaimWorkReplayCache) pushBackLocked(e *claimWorkReplayEntry) {
	e.prev = c.tail
	e.next = nil
	if c.tail != nil {
		c.tail.next = e
	} else {
		c.head = e
	}
	c.tail = e
}

func (c *ClaimWorkReplayCache) removeLocked(e *claimWorkReplayEntry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		c.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		c.tail = e.prev
	}
	e.prev = nil
	e.next = nil
}

// Lookup returns a cloned cached ClaimWorkResp for key if present and unexpired
// with at least minRemainingMS remaining (expiresAtMS - nowMS >= minRemainingMS).
// Expired and near-expiry entries are removed immediately on lookup.
func (c *ClaimWorkReplayCache) Lookup(key ClaimWorkNonceKey, nowMS int64) (queue.ClaimWorkResp, bool) {
	if c.entryCount.Load() == 0 {
		return queue.ClaimWorkResp{}, false
	}
	minRem := c.effectiveMinRemainingMS()

	c.mu.RLock()
	e, ok := c.entries[key]
	if !ok {
		c.mu.RUnlock()
		return queue.ClaimWorkResp{}, false
	}
	if !isReplayExpired(e.expiresAtMS, nowMS, minRem) {
		cloned := cloneClaimWorkResp(e.resp)
		c.mu.RUnlock()
		return cloned, true
	}
	c.mu.RUnlock()

	// Upgrade to write lock to evict expired/near-expiry entry, re-checking in
	// case another goroutine refreshed or removed it in the gap.
	c.mu.Lock()
	if e, ok := c.entries[key]; ok {
		c.ensureInitLocked()
		if c.isExpiredLocked(e.expiresAtMS, nowMS) {
			c.evictLocked(e)
		} else {
			cloned := cloneClaimWorkResp(e.resp)
			c.mu.Unlock()
			return cloned, true
		}
	}
	c.mu.Unlock()
	return queue.ClaimWorkResp{}, false
}

// BeginOrLookup atomically checks the replay cache for key and, on a cache
// miss, either claims singleflight ownership for key (returning owned=true,
// waitCh=nil) or returns waitCh of the currently in-flight call for the same
// (OwnerID, Seq) nonce (returning owned=false, waitCh!=nil). Callers that
// receive owned=true MUST call Finish(key) (typically via defer) even on error
// or panic.
func (c *ClaimWorkReplayCache) BeginOrLookup(key ClaimWorkNonceKey, nowMS int64) (resp queue.ClaimWorkResp, hit bool, waitCh <-chan struct{}, owned bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitLocked()
	if e, ok := c.entries[key]; ok {
		if c.isExpiredLocked(e.expiresAtMS, nowMS) {
			c.evictLocked(e)
		} else {
			return cloneClaimWorkResp(e.resp), true, nil, false
		}
	}
	if ch, busy := c.inFlight[key]; busy {
		return queue.ClaimWorkResp{}, false, ch, false
	}
	ch := make(chan struct{})
	c.inFlight[key] = ch
	return queue.ClaimWorkResp{}, false, nil, true
}

// Delete removes the entry for key.  the caller must own the nonce so that no
// retry reads the entry while its leases are released.
func (c *ClaimWorkReplayCache) Delete(key ClaimWorkNonceKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[key]; ok {
		c.evictLocked(e)
	}
}

// Finish releases singleflight ownership for key and unblocks any concurrent
// callers waiting on the channel returned by BeginOrLookup.
func (c *ClaimWorkReplayCache) Finish(key ClaimWorkNonceKey) {
	c.mu.Lock()
	ch, ok := c.inFlight[key]
	if ok {
		delete(c.inFlight, key)
	}
	c.mu.Unlock()
	if ok {
		close(ch)
	}
}

// Gen returns the current clear generation of the replay cache. Callers pass it
// to RecordIfGen so a claim that raced with Clear() on fence/demotion cannot
// repopulate the cache after Clear() returned.
func (c *ClaimWorkReplayCache) Gen() uint64 {
	return c.clearGen.Load()
}

// SetOnNonEmpty installs an optional callback invoked strictly outside c.mu
// whenever Record or RecordIfGen transitions the replay cache from empty to
// non-empty so idle shards get marked dirty for replay expiry.
func (c *ClaimWorkReplayCache) SetOnNonEmpty(fn func()) {
	if c == nil {
		return
	}
	if fn == nil {
		c.onNonEmpty.Store(nil)
		return
	}
	c.onNonEmpty.Store(&fn)
}

func (c *ClaimWorkReplayCache) notifyNonEmpty() {
	if fn := c.onNonEmpty.Load(); fn != nil && *fn != nil {
		(*fn)()
	}
}

// Record stores a non-empty ClaimWorkResp under key until expiresAtMS.  it
// evicts expired entries at the head of the list, then the oldest entries
// while len(entries) > maxEntries or totalBytes > maxBytes.  entries larger
// than maxBytes are not retained.
func (c *ClaimWorkReplayCache) Record(key ClaimWorkNonceKey, resp queue.ClaimWorkResp, expiresAtMS int64, nowMS int64) {
	if len(resp.Items) == 0 || expiresAtMS <= nowMS {
		return
	}
	cloned := cloneClaimWorkResp(resp)
	entryBytes := estimateClaimWorkRespBytes(cloned)

	c.mu.Lock()
	wasEmpty := len(c.entries) == 0
	c.recordLocked(key, cloned, entryBytes, expiresAtMS, nowMS)
	becameNonEmpty := wasEmpty && len(c.entries) > 0
	c.mu.Unlock()
	if becameNonEmpty {
		c.notifyNonEmpty()
	}
}

// RecordIfGen stores resp only if the replay cache has not been cleared since
// expectedGen was observed. Returns true if the entry was recorded.
func (c *ClaimWorkReplayCache) RecordIfGen(expectedGen uint64, key ClaimWorkNonceKey, resp queue.ClaimWorkResp, expiresAtMS int64, nowMS int64) bool {
	if len(resp.Items) == 0 || expiresAtMS <= nowMS {
		return false
	}
	cloned := cloneClaimWorkResp(resp)
	entryBytes := estimateClaimWorkRespBytes(cloned)

	c.mu.Lock()
	if c.clearGen.Load() != expectedGen {
		c.mu.Unlock()
		return false
	}
	wasEmpty := len(c.entries) == 0
	c.recordLocked(key, cloned, entryBytes, expiresAtMS, nowMS)
	becameNonEmpty := wasEmpty && len(c.entries) > 0
	c.mu.Unlock()
	if becameNonEmpty {
		c.notifyNonEmpty()
	}
	return true
}

func (c *ClaimWorkReplayCache) recordLocked(key ClaimWorkNonceKey, cloned queue.ClaimWorkResp, entryBytes int64, expiresAtMS int64, nowMS int64) {
	c.ensureInitLocked()

	for len(c.expHeap) > 0 && c.isExpiredLocked(c.expHeap[0].expiresAtMS, nowMS) {
		c.evictLocked(c.expHeap[0])
	}

	if entryBytes > c.maxBytes {
		if existing, ok := c.entries[key]; ok {
			c.evictLocked(existing)
		}
		return
	}

	if existing, ok := c.entries[key]; ok {
		c.totalBytes += entryBytes - existing.sizeBytes
		existing.resp = cloned
		existing.expiresAtMS = expiresAtMS
		existing.sizeBytes = entryBytes
		c.removeLocked(existing)
		c.pushBackLocked(existing)
		heap.Fix(&c.expHeap, existing.heapIdx)
	} else {
		e := &claimWorkReplayEntry{
			key:         key,
			resp:        cloned,
			expiresAtMS: expiresAtMS,
			sizeBytes:   entryBytes,
			heapIdx:     -1,
		}
		c.entries[key] = e
		c.pushBackLocked(e)
		heap.Push(&c.expHeap, e)
		c.totalBytes += entryBytes
	}

	for (len(c.entries) > c.maxEntries || c.totalBytes > c.maxBytes) && c.head != nil {
		c.evictLocked(c.head)
	}
	c.syncHeapMetaLocked()
}

// PruneExpired removes all expired or near-expiry entries as of nowMS and
// returns the number of entries reclaimed. Uses an O(1) lock-free fast-path
// when empty or when the earliest-expiring entry still has >= minRemainingMS.
func (c *ClaimWorkReplayCache) PruneExpired(nowMS int64) int {
	if c.entryCount.Load() == 0 {
		return 0
	}
	minExp := c.minExpiresAtMS.Load()
	if !isReplayExpired(minExp, nowMS, c.effectiveMinRemainingMS()) {
		return 0
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) == 0 {
		return 0
	}
	c.ensureInitLocked()
	removed := 0
	for len(c.expHeap) > 0 && c.isExpiredLocked(c.expHeap[0].expiresAtMS, nowMS) {
		c.evictLocked(c.expHeap[0])
		removed++
	}
	return removed
}

// Clear removes every entry from the replay cache. Call on Fence() or
// ResetFromSnapshot() so a fenced primary can never serve stale replay entries
// if re-promoted later.
func (c *ClaimWorkReplayCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clearGen.Add(1)
	for cur := c.head; cur != nil; {
		next := cur.next
		cur.prev = nil
		cur.next = nil
		cur.heapIdx = -1
		cur = next
	}
	c.head = nil
	c.tail = nil
	clear(c.expHeap)
	c.expHeap = c.expHeap[:0]
	c.totalBytes = 0
	clear(c.entries)
	c.syncHeapMetaLocked()
}

// Len returns the number of entries currently stored in the replay cache.
func (c *ClaimWorkReplayCache) Len() int {
	if c == nil {
		return 0
	}
	return int(c.entryCount.Load())
}

// TotalBytes returns the estimated byte footprint currently stored in the cache.
func (c *ClaimWorkReplayCache) TotalBytes() int64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.totalBytes
}

func cloneClaimWorkResp(resp queue.ClaimWorkResp) queue.ClaimWorkResp {
	out := resp
	if len(resp.Items) == 0 {
		out.Items = nil
		return out
	}
	items := make([]queue.ClaimedItem, len(resp.Items))
	for i := range resp.Items {
		it := resp.Items[i]
		if len(it.ItemID) > 0 {
			it.ItemID = append([]byte(nil), it.ItemID...)
		}
		if len(it.ConstraintKeys) > 0 {
			it.ConstraintKeys = append([]byte(nil), it.ConstraintKeys...)
		}
		if len(it.Payload) > 0 {
			it.Payload = append([]byte(nil), it.Payload...)
		}
		items[i] = it
	}
	out.Items = items
	return out
}
