package engine

import (
	"container/heap"
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	claimWorkReplayEntryOverhead int64 = 256
	claimWorkReplayItemOverhead  int64 = 128

	claimWorkTransientDeferMS = 10
	claimWorkOverflowRetryMS  = 10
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

var defaultRealClock sys.Clock = sys.NewRealClock()

// TablePinner pins a shard's active *Table without allocating a callback
// closure per table access. Implemented by *Shard and *cluster.QueueShard.
type TablePinner interface {
	AcquireTable() (*Table, error)
	ReleaseTable(opErr error) error
}

// ReadTermVerifier checks read-term continuity after a non-empty claim and
// before Replay.Record without allocating a per-call VerifyBeforeRecord closure.
type ReadTermVerifier interface {
	VerifyClaimReadTerm(termBefore uint64) error
}

func claimNowMS(nowMSFn func() int64, clk sys.Clock) int64 {
	if nowMSFn != nil {
		return nowMSFn()
	}
	return clk.NowMS()
}

// ClaimWorkDeps supplies the dependencies for RunClaimWork. Both the local
// ssqueue backend and the replicated cluster node handler call RunClaimWork
// with their respective Table pinning, fence, and replay cache hooks.
type ClaimWorkDeps struct {
	Clock                             sys.Clock
	NowMS                             func() int64 // optional; defaults to Clock.NowMS() (e.g. tbl.EffectiveNowMS(clk.NowMS()))
	Hub                               *ReadyHub
	TablePinner                       TablePinner                       // optional zero-alloc alternative to WithTable
	WithTable                         func(fn func(*Table) error) error // executes ClaimBatch / Inspect under Shard.WithTable (or direct Table)
	HasMaterializablePendingFinalizes func() bool                       // optional lock-free check to avoid entering WithTable when no pending finalizes can materialize
	FenceCh                           <-chan struct{}                   // optional; closed when shard is fenced
	CheckPrimaryWrite                 func() error                      // optional; checked before parking and on wake
	VerifyBeforeRecord                func() error                      // optional; checked after a non-empty claim and before Replay.Record; on error volatile tokens are rolled back without poisoning Replay
	ReadTermVerifier                  ReadTermVerifier                  // optional zero-alloc alternative to VerifyBeforeRecord
	ReadTermBefore                    uint64                            // passed to ReadTermVerifier.VerifyClaimReadTerm when ReadTermVerifier != nil
	Replay                            *ClaimWorkReplayCache             // optional; enabled when req.Seq != 0 && req.OwnerID != [16]byte{}
	Margin                            time.Duration                     // defaults to DefaultClaimWorkMargin (25ms); negative disables margin
	MaxParkSlice                      time.Duration                     // defaults to MaxClaimWorkParkSlice (5s)
	WallAbortCh                       <-chan struct{}                   // optional wall-clock safety abort for frozen SimClock local tests
	// TriggerRotateProbe optionally schedules an asynchronous rotating
	// ProbeOverflowIntoHub pass off the ClaimWork / TryClaimWorkOnce hot path
	// after a successful claim when ReadyHub is overflowed (or evicted ready
	// pointers exist), NeedsRotateProbe() is true, and ShouldActiveClaimProbe()
	// triggers. Must be non-blocking. When nil (e.g. standalone tables or
	// deterministic *sim.SimClock tests), RunClaimWork and TryClaimWorkOnce
	// fall back to a single-flighted inline ProbeOverflowIntoHub call via
	// ReadyHub.TryBeginInlineRotateProbe.
	TriggerRotateProbe func(nowMS, lookaheadMS int64)
}

// selectNextDrainingDeferrals calls deps.Hub.SelectNext and, if SelectNext hit
// its bounded per-call deferral-release cap while more expired deferrals remain
// at nowMS, loops directly on SelectNext (releasing ReadyHub.mu between batches
// without re-entering Table/probe scans, and honoring ctx/FenceCh/deadline).
func selectNextDrainingDeferrals(
	ctx context.Context,
	deps ClaimWorkDeps,
	nowMS, lookaheadMS int64,
	clk sys.Clock,
	parkDeadlineMono time.Duration,
	checkDeadline bool,
) (ptr queue.PointerKey, prio uint16, nextWakeMS int64, snapVer uint64, ok bool, abortedErr error) {
	const maxDeferralDrainBatches = 256
	for range maxDeferralDrainBatches {
		ptr, prio, nextWakeMS, snapVer, ok = deps.Hub.SelectNext(nowMS, lookaheadMS)
		if ok || nextWakeMS <= 0 || nextWakeMS > nowMS || !deps.Hub.HasExpiredDeferrals(nowMS) {
			return ptr, prio, nextWakeMS, snapVer, ok, nil
		}
		if err := ctx.Err(); err != nil {
			return queue.PointerKey{}, 0, 0, 0, false, err
		}
		if isClosedCh(deps.FenceCh) {
			return queue.PointerKey{}, 0, 0, 0, false, queue.ErrFenced
		}
		if deps.Hub.closed.Load() {
			return queue.PointerKey{}, 0, 0, 0, false, queue.ErrClosed
		}
		if checkDeadline && clk != nil && clk.MonoNow() >= parkDeadlineMono {
			return ptr, prio, nextWakeMS, snapVer, false, nil
		}
	}
	return ptr, prio, nextWakeMS, snapVer, false, nil
}

// RunClaimWork executes the shared ClaimWork long-poll loop:
//   - optional (OwnerID, Seq) nonce replay lookup/recording for idempotent retries;
//   - deadline margin and MaxClaimWorkParkSlice capping driven solely by deps.Clock;
//   - resyncing gate (waits on ReadyHub.ResyncDoneCh without selecting stale state);
//   - ReadyHub.SelectNext -> inline PromoteDue/UnparkExpired -> pause check ->
//     Table.ClaimBatch -> version-gated ReadyHub fixups -> WakeOne ->
//     ReadyHub.WaitForReadyWithAbort.
func RunClaimWork(ctx context.Context, deps ClaimWorkDeps, req queue.ClaimWorkReq) (queue.ClaimWorkResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if deps.Hub == nil || (deps.TablePinner == nil && deps.WithTable == nil) {
		return queue.ClaimWorkResp{}, queue.ErrInvalidArg
	}
	clk := deps.Clock
	if clk == nil {
		clk = deps.Hub.Clock()
	}
	if clk == nil {
		clk = defaultRealClock
	}

	if err := ctx.Err(); err != nil {
		return queue.ClaimWorkResp{}, err
	}
	if deps.CheckPrimaryWrite != nil {
		if err := deps.CheckPrimaryWrite(); err != nil {
			return queue.ClaimWorkResp{}, err
		}
	}
	if isClosedCh(deps.FenceCh) {
		return queue.ClaimWorkResp{}, queue.ErrFenced
	}
	if deps.Hub.closed.Load() {
		return queue.ClaimWorkResp{}, queue.ErrClosed
	}

	var zeroOwner [16]byte
	hasNonce := req.Seq != 0 && req.OwnerID != zeroOwner
	nonceKey := ClaimWorkNonceKey{OwnerID: req.OwnerID, Seq: req.Seq}
	var ownsNonceFlight bool
	if hasNonce && deps.Replay != nil {
		for {
			cached, hit, waitCh, owned := deps.Replay.BeginOrLookup(nonceKey, claimNowMS(deps.NowMS, clk))
			if hit {
				return cached, nil
			}
			if owned {
				ownsNonceFlight = true
				break
			}
			select {
			case <-waitCh:
				if err := ctx.Err(); err != nil {
					return queue.ClaimWorkResp{}, err
				}
				if deps.CheckPrimaryWrite != nil {
					if err := deps.CheckPrimaryWrite(); err != nil {
						return queue.ClaimWorkResp{}, err
					}
				}
				if isClosedCh(deps.FenceCh) {
					return queue.ClaimWorkResp{}, queue.ErrFenced
				}
				if isClosedCh(deps.WallAbortCh) {
					return queue.ClaimWorkResp{}, nil
				}
				if deps.Hub.closed.Load() {
					return queue.ClaimWorkResp{}, queue.ErrClosed
				}
			case <-ctx.Done():
				return queue.ClaimWorkResp{}, ctx.Err()
			case <-deps.FenceCh:
				return queue.ClaimWorkResp{}, queue.ErrFenced
			case <-deps.WallAbortCh:
				return queue.ClaimWorkResp{}, nil
			}
		}
	}
	if ownsNonceFlight {
		defer deps.Replay.Finish(nonceKey)
	}

	if req.MaxItems <= 0 {
		req.MaxItems = 1
	}

	margin := deps.Margin
	if margin == 0 {
		margin = queue.DefaultClaimWorkMargin
	} else if margin < 0 {
		margin = 0
	}
	maxParkSlice := deps.MaxParkSlice
	if maxParkSlice <= 0 {
		maxParkSlice = queue.MaxClaimWorkParkSlice
	}

	wait := req.MaxWait
	if wait < 0 {
		wait = 0
	}
	if wait > maxParkSlice {
		wait = maxParkSlice
	}
	if wait > 0 && margin > 0 {
		// Always subtract Margin from the wire MaxWait budget (when margin is
		// enabled) so TCP RPC callers without propagated Go context deadlines
		// still receive a reply >= margin before their per-attempt timeout.
		if wait > margin {
			wait -= margin
		} else {
			wait = 0
		}
	}
	if dl, ok := ctx.Deadline(); ok {
		// Go context deadlines are always wall-clock timestamps; compare
		// against wall clock (time.Until) rather than clk.Now() and clamp
		// non-positive remaining budgets (including already-past deadlines) to
		// zero so we never park past the caller's deadline.
		rem := time.Until(dl) - margin
		if rem <= 0 {
			wait = 0
		} else if rem < wait {
			wait = rem
		}
	}

	noPark := wait <= 0
	parkDeadlineMono := clk.MonoNow() + wait

	var (
		abortCh   <-chan struct{}
		stopAbort func()
	)
	ensureAbortCh := func() <-chan struct{} {
		if stopAbort == nil {
			abortCh, stopAbort = mergeAbortChannels(deps.FenceCh, deps.WallAbortCh)
		}
		return abortCh
	}
	defer func() {
		if stopAbort != nil {
			stopAbort()
		}
	}()

	const maxConsecutiveTransientMaterializeErrs = 4
	var (
		consecutiveTransientMatErrs int
		lastMatTransientErr         error
	)
	finalCheck := noPark
	for {
		if err := ctx.Err(); err != nil {
			return queue.ClaimWorkResp{}, err
		}
		if deps.CheckPrimaryWrite != nil {
			if err := deps.CheckPrimaryWrite(); err != nil {
				return queue.ClaimWorkResp{}, err
			}
		}
		if isClosedCh(deps.FenceCh) {
			return queue.ClaimWorkResp{}, queue.ErrFenced
		}
		if deps.Hub.closed.Load() {
			return queue.ClaimWorkResp{}, queue.ErrClosed
		}

		// resync gate: never select from a half-synced ReadyHub during
		// promotion. Park within the remaining slice until ResyncDoneCh closes.
		if deps.Hub.IsResyncing() {
			if noPark || finalCheck {
				return queue.ClaimWorkResp{}, nil
			}
			rem := parkDeadlineMono - clk.MonoNow()
			if rem <= 0 {
				return queue.ClaimWorkResp{}, nil
			}
			if err := waitResyncDone(ctx, clk, deps.Hub, deps.FenceCh, deps.WallAbortCh, rem); err != nil {
				if errors.Is(err, ErrWaitTimeout) || errors.Is(err, ErrWaitAborted) {
					if isClosedCh(deps.FenceCh) {
						return queue.ClaimWorkResp{}, queue.ErrFenced
					}
					if deps.CheckPrimaryWrite != nil {
						if pErr := deps.CheckPrimaryWrite(); pErr != nil {
							return queue.ClaimWorkResp{}, pErr
						}
					}
					return queue.ClaimWorkResp{}, nil
				}
				return queue.ClaimWorkResp{}, err
			}
			continue
		}

		nowMS := claimNowMS(deps.NowMS, clk)
		cutoffMS := nowMS + req.LookaheadMS
		extGen := deps.Hub.ExternalGen()
		var (
			probedOverflow bool
			probeEvictGen  uint64
			probeRes       OverflowProbeResult
			lastProbeErr   error
			readyGenPtr    *atomic.Uint64
			tableReadyGen  uint64
			curReadyGenPtr *atomic.Uint64
		)
		if deps.Hub.HasUrgentExternalProbe() {
			out, skipped, err := runSingleflightExternalProbeWithClock(
				ctx, &deps, clk, nowMS, req.LookaheadMS, true, nil,
			)
			if err != nil {
				if errors.Is(err, ErrWaitAborted) {
					return queue.ClaimWorkResp{}, nil
				}
				return queue.ClaimWorkResp{}, err
			}
			if !skipped {
				if out.nowMS > nowMS {
					nowMS = out.nowMS
					cutoffMS = nowMS + req.LookaheadMS
				}
				extGen = out.extGen
				probeEvictGen = out.evictGen
				readyGenPtr = out.readyGenPtr
				tableReadyGen = out.tableReadyGen
				probeRes = out.res
				lastProbeErr = out.probeErr
				if out.probeErr == nil && !out.res.NeedsRetry {
					probedOverflow = true
				}
			}
		}

		triedMaterialize := false
		if deps.HasMaterializablePendingFinalizes != nil && deps.HasMaterializablePendingFinalizes() {
			triedMaterialize = true
			var mErr error
			consecutiveTransientMatErrs, lastMatTransientErr, mErr = claimMaterializePendingFinalizes(
				&deps, consecutiveTransientMatErrs, lastMatTransientErr, maxConsecutiveTransientMaterializeErrs,
			)
			if mErr != nil {
				return queue.ClaimWorkResp{}, mErr
			}
		}

		checkDeferralDeadline := !noPark && !finalCheck
		ptr, prio, nextWakeMS, snapVer, ok, selErr := selectNextDrainingDeferrals(
			ctx, deps, nowMS, req.LookaheadMS, clk, parkDeadlineMono, checkDeferralDeadline,
		)
		if selErr != nil {
			return queue.ClaimWorkResp{}, selErr
		}
		coldDeferred := false
		if !ok {
			// Check if due L0, cold-wheel, or parked items can be promoted right
			// now before probing overflowed DRAM / cold ready index or parking.
			var promoted int
			var err error
			curReadyGenPtr, promoted, coldDeferred, consecutiveTransientMatErrs, lastMatTransientErr, err = claimPromoteAndUnpark(
				ctx, &deps, nowMS, triedMaterialize, consecutiveTransientMatErrs, lastMatTransientErr, maxConsecutiveTransientMaterializeErrs,
			)
			if err != nil {
				return queue.ClaimWorkResp{}, err
			}
			if promoted > 0 {
				ptr, prio, nextWakeMS, snapVer, ok, selErr = selectNextDrainingDeferrals(
					ctx, deps, nowMS, req.LookaheadMS, clk, parkDeadlineMono, checkDeferralDeadline,
				)
				if selErr != nil {
					return queue.ClaimWorkResp{}, selErr
				}
			}
		}
		if !ok {
			// Probe overflowed resident DRAM ready lists and disk-only evicted
			// ready pointers ('r'/'s') before parking so pointers dropped by
			// ReadyHub bounds or paused/parked transitions are rediscovered and
			// exact item/confirmation wake hints are carried into parking.
			if !probedOverflow || deps.Hub.ExternalGen() != extGen || deps.Hub.OverflowEvictGen() != probeEvictGen || probeRes.NeedsRetry || lastProbeErr != nil || probeRes.FoundDue > 0 || probeRes.Seeded > 0 {
				out, _, err := runSingleflightExternalProbeWithClock(
					ctx, &deps, clk, nowMS, req.LookaheadMS, false, curReadyGenPtr,
				)
				if err != nil {
					if errors.Is(err, ErrWaitAborted) {
						return queue.ClaimWorkResp{}, nil
					}
					return queue.ClaimWorkResp{}, err
				}
				if out.nowMS > nowMS {
					nowMS = out.nowMS
					cutoffMS = nowMS + req.LookaheadMS
				}
				extGen = out.extGen
				probeEvictGen = out.evictGen
				readyGenPtr = out.readyGenPtr
				tableReadyGen = out.tableReadyGen
				probeRes = out.res
				lastProbeErr = out.probeErr
				if probeRes.FoundDue > 0 || probeRes.Seeded > 0 {
					ptr, prio, nextWakeMS, snapVer, ok, selErr = selectNextDrainingDeferrals(
						ctx, deps, nowMS, req.LookaheadMS, clk, parkDeadlineMono, checkDeferralDeadline,
					)
					if selErr != nil {
						return queue.ClaimWorkResp{}, selErr
					}
				}
			}
			if !ok {
				if probeRes.HasNextItemWake && probeRes.NextItemWakeAtMS > 0 {
					itemWakeAtMS := probeRes.NextItemWakeAtMS - req.LookaheadMS
					if itemWakeAtMS <= 0 {
						itemWakeAtMS = 1
					}
					if nextWakeMS == 0 || itemWakeAtMS < nextWakeMS {
						nextWakeMS = itemWakeAtMS
					}
				}
				if probeRes.HasNextConfirmWake && probeRes.NextConfirmWakeAtMS > 0 {
					if nextWakeMS == 0 || probeRes.NextConfirmWakeAtMS < nextWakeMS {
						nextWakeMS = probeRes.NextConfirmWakeAtMS
					}
				}
				if probeRes.NeedsRetry || lastProbeErr != nil || lastMatTransientErr != nil || coldDeferred {
					retryAtMS := nowMS + claimWorkOverflowRetryMS
					if nextWakeMS == 0 || retryAtMS < nextWakeMS {
						nextWakeMS = retryAtMS
					}
				}
			}
		}

		if ok {
			var replayGen uint64
			if hasNonce && deps.Replay != nil {
				replayGen = deps.Replay.Gen()
			}
			batchResp, pausedBefore, pausedAfter, hasEvictedReady, err := claimBatchOnPointer(ctx, &deps, &req, ptr, cutoffMS)
			if err != nil {
				return queue.ClaimWorkResp{}, err
			}

			if pausedBefore {
				deps.Hub.ParkIfVersion(ptr, 0, snapVer)
				if finalCheck || clk.MonoNow() >= parkDeadlineMono {
					return queue.ClaimWorkResp{}, nil
				}
				continue
			}

			if len(batchResp.Items) > 0 {
				if vErr := verifyBeforeRecord(&deps); vErr != nil {
					if req.Provisional {
						claimReleaseVolatileTokens(&deps, ptr, batchResp.Items)
					}
					return queue.ClaimWorkResp{}, vErr
				}
				out := queue.ClaimWorkResp{
					Pointer:        ptr,
					Items:          batchResp.Items,
					RemainingCount: batchResp.RemainingCount,
					NextAtMS:       batchResp.NextAtMS,
					Priority:       prio,
				}
				if hasNonce && deps.Replay != nil {
					recordNowMS := claimNowMS(deps.NowMS, clk)
					deps.Replay.RecordIfGen(replayGen, nonceKey, out, claimWorkReplayExpiresAtMS(out.Items, req, recordNowMS), recordNowMS)
				}
				maybeTriggerRotateProbe(deps, hasEvictedReady, nowMS, req.LookaheadMS)
				// If this claim left due work behind (either on ptr or on another
				// ready pointer), wake the next sleeping ClaimWork waiter so it
				// doesn't sleep its full timeout after an edge-triggered enqueue
				// with the same AtMS.
				hasRemainingDue := batchResp.RemainingCount > 0 && !batchResp.Parked && !req.Provisional &&
					(batchResp.NextAtMS == 0 || batchResp.NextAtMS <= nowMS+req.LookaheadMS)
				deps.Hub.WakeOneIfDue(nowMS, req.LookaheadMS, hasRemainingDue)
				return out, nil
			}

			// Pointer yielded 0 claimable items (e.g. race with cancel, L0-only,
			// sequential busy, or transient pendingClaims). Synchronize ReadyHub
			// using version-gated transitions so a stale ClaimBatch response can
			// never evict/park a concurrently re-readied pointer.
			if batchResp.Parked {
				deps.Hub.ParkIfVersion(ptr, batchResp.WakeAtMS, snapVer)
			} else if batchResp.RemainingCount == 0 || batchResp.NextAtMS == 0 {
				deps.Hub.EvictIfVersion(ptr, snapVer)
			} else if batchResp.NextAtMS > nowMS+req.LookaheadMS {
				deps.Hub.UpdateMinAtIfVersion(ptr, batchResp.NextAtMS, batchResp.RemainingCount, snapVer)
			} else if pausedAfter {
				deps.Hub.ParkIfVersion(ptr, 0, snapVer)
			} else {
				// Sequential pointer busy with in-progress item or transient
				// pendingClaims: defer briefly so ClaimWork never spins 100% CPU
				// while waking immediately on Table ReadyEvents.
				deps.Hub.DeferTransientIfVersion(ptr, nowMS+claimWorkTransientDeferMS, snapVer)
			}
			if finalCheck || clk.MonoNow() >= parkDeadlineMono {
				return queue.ClaimWorkResp{}, nil
			}
			continue
		}

		if finalCheck {
			if lastMatTransientErr != nil {
				return queue.ClaimWorkResp{}, lastMatTransientErr
			}
			return queue.ClaimWorkResp{}, nil
		}

		rem := parkDeadlineMono - clk.MonoNow()
		if rem <= 0 {
			if lastMatTransientErr != nil {
				return queue.ClaimWorkResp{}, lastMatTransientErr
			}
			return queue.ClaimWorkResp{}, nil
		}

		var readyGenChanged func() bool
		if readyGenPtr != nil {
			sampledReadyGen := tableReadyGen
			genPtr := readyGenPtr
			readyGenChanged = func() bool {
				return genPtr.Load() != sampledReadyGen
			}
		}
		err := deps.Hub.WaitForReadyWithAbortAtGenCheck(ctx, ensureAbortCh(), claimNowMS(deps.NowMS, clk), req.LookaheadMS, nextWakeMS, rem, extGen, readyGenChanged)
		if err != nil {
			if errors.Is(err, ErrWaitAborted) {
				if isClosedCh(deps.FenceCh) {
					return queue.ClaimWorkResp{}, queue.ErrFenced
				}
				if deps.CheckPrimaryWrite != nil {
					if pErr := deps.CheckPrimaryWrite(); pErr != nil {
						return queue.ClaimWorkResp{}, pErr
					}
				}
				return queue.ClaimWorkResp{}, nil
			}
			if errors.Is(err, ErrWaitTimeout) {
				if clk.MonoNow() >= parkDeadlineMono {
					// Perform one final selection before returning empty so work
					// arriving concurrently with deadline expiry (or scheduled
					// right at parkDeadline) is not missed.
					finalCheck = true
				}
				continue
			}
			return queue.ClaimWorkResp{}, err
		}
	}
}

// TryClaimWorkResult is returned by TryClaimWorkOnce for one non-blocking claim
// pass against a single shard.
type TryClaimWorkResult struct {
	Resp                 queue.ClaimWorkResp
	NextWakeMS           int64 // earliest known future/deferral/probe wake timestamp (0 if none)
	Resyncing            bool  // true when ReadyHub is resyncing and cannot be selected yet
	ShouldRetryImmediate bool  // true when readiness changed during probe or transient spin cap hit
}

const maxTryClaimWorkSpins = 16

// TryClaimWorkOnce executes a single non-blocking ClaimWork attempt against one
// shard (never parking on ReadyHub or resync). It shares RunClaimWork's exact
// promotion, single-flight overflow probing, pause enforcement, ClaimBatch,
// version-gated ReadyHub fixup, replay-cache recording, and WakeOne chaining
// semantics. Callers using ClaimWorkReplayCache handle cross-shard replay
// lookup and nonce singleflight before calling TryClaimWorkOnce.
func TryClaimWorkOnce(ctx context.Context, deps ClaimWorkDeps, req queue.ClaimWorkReq) (TryClaimWorkResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if deps.Hub == nil || (deps.TablePinner == nil && deps.WithTable == nil) {
		return TryClaimWorkResult{}, queue.ErrInvalidArg
	}
	clk := deps.Clock
	if clk == nil {
		clk = deps.Hub.Clock()
	}
	if clk == nil {
		clk = defaultRealClock
	}

	if err := ctx.Err(); err != nil {
		return TryClaimWorkResult{}, err
	}
	if deps.CheckPrimaryWrite != nil {
		if err := deps.CheckPrimaryWrite(); err != nil {
			return TryClaimWorkResult{}, err
		}
	}
	if isClosedCh(deps.FenceCh) {
		return TryClaimWorkResult{}, queue.ErrFenced
	}
	if deps.Hub.closed.Load() {
		return TryClaimWorkResult{}, queue.ErrClosed
	}
	if deps.Hub.IsResyncing() {
		return TryClaimWorkResult{Resyncing: true}, nil
	}

	if req.MaxItems <= 0 {
		req.MaxItems = 1
	}

	var zeroOwner [16]byte
	hasNonce := req.Seq != 0 && req.OwnerID != zeroOwner
	nonceKey := ClaimWorkNonceKey{OwnerID: req.OwnerID, Seq: req.Seq}

	const maxConsecutiveTransientMaterializeErrs = 4
	var (
		consecutiveTransientMatErrs int
		lastMatTransientErr         error
	)

	for spin := 0; spin < maxTryClaimWorkSpins; spin++ {
		if err := ctx.Err(); err != nil {
			return TryClaimWorkResult{}, err
		}
		if deps.CheckPrimaryWrite != nil {
			if err := deps.CheckPrimaryWrite(); err != nil {
				return TryClaimWorkResult{}, err
			}
		}
		if isClosedCh(deps.FenceCh) {
			return TryClaimWorkResult{}, queue.ErrFenced
		}
		if deps.Hub.closed.Load() {
			return TryClaimWorkResult{}, queue.ErrClosed
		}
		if deps.Hub.IsResyncing() {
			return TryClaimWorkResult{Resyncing: true}, nil
		}

		nowMS := claimNowMS(deps.NowMS, clk)
		cutoffMS := nowMS + req.LookaheadMS
		extGen := deps.Hub.ExternalGen()
		var (
			probedOverflow bool
			probeEvictGen  uint64
			probeRes       OverflowProbeResult
			lastProbeErr   error
			readyGenPtr    *atomic.Uint64
			tableReadyGen  uint64
			curReadyGenPtr *atomic.Uint64
		)
		if deps.Hub.HasUrgentExternalProbe() {
			out, skipped, err := runSingleflightExternalProbeWithClock(
				ctx, &deps, clk, nowMS, req.LookaheadMS, true, nil,
			)
			if err != nil {
				if errors.Is(err, ErrWaitAborted) {
					return TryClaimWorkResult{}, nil
				}
				return TryClaimWorkResult{}, err
			}
			if !skipped {
				if out.nowMS > nowMS {
					nowMS = out.nowMS
					cutoffMS = nowMS + req.LookaheadMS
				}
				extGen = out.extGen
				probeEvictGen = out.evictGen
				readyGenPtr = out.readyGenPtr
				tableReadyGen = out.tableReadyGen
				probeRes = out.res
				lastProbeErr = out.probeErr
				if out.probeErr == nil && !out.res.NeedsRetry {
					probedOverflow = true
				}
			}
		}

		triedMaterialize := false
		if deps.HasMaterializablePendingFinalizes != nil && deps.HasMaterializablePendingFinalizes() {
			triedMaterialize = true
			var mErr error
			consecutiveTransientMatErrs, lastMatTransientErr, mErr = claimMaterializePendingFinalizes(
				&deps, consecutiveTransientMatErrs, lastMatTransientErr, maxConsecutiveTransientMaterializeErrs,
			)
			if mErr != nil {
				return TryClaimWorkResult{}, mErr
			}
		}

		ptr, prio, nextWakeMS, snapVer, ok, selErr := selectNextDrainingDeferrals(
			ctx, deps, nowMS, req.LookaheadMS, nil, 0, false,
		)
		if selErr != nil {
			return TryClaimWorkResult{}, selErr
		}
		coldDeferred := false
		if !ok {
			var promoted int
			var err error
			curReadyGenPtr, promoted, coldDeferred, consecutiveTransientMatErrs, lastMatTransientErr, err = claimPromoteAndUnpark(
				ctx, &deps, nowMS, triedMaterialize, consecutiveTransientMatErrs, lastMatTransientErr, maxConsecutiveTransientMaterializeErrs,
			)
			if err != nil {
				return TryClaimWorkResult{}, err
			}
			if promoted > 0 {
				ptr, prio, nextWakeMS, snapVer, ok, selErr = selectNextDrainingDeferrals(
					ctx, deps, nowMS, req.LookaheadMS, nil, 0, false,
				)
				if selErr != nil {
					return TryClaimWorkResult{}, selErr
				}
			}
		}

		if !ok {
			if !probedOverflow || deps.Hub.ExternalGen() != extGen || deps.Hub.OverflowEvictGen() != probeEvictGen || probeRes.NeedsRetry || lastProbeErr != nil || probeRes.FoundDue > 0 || probeRes.Seeded > 0 {
				out, _, err := runSingleflightExternalProbeWithClock(
					ctx, &deps, clk, nowMS, req.LookaheadMS, false, curReadyGenPtr,
				)
				if err != nil {
					if errors.Is(err, ErrWaitAborted) {
						return TryClaimWorkResult{}, nil
					}
					return TryClaimWorkResult{}, err
				}
				if out.nowMS > nowMS {
					nowMS = out.nowMS
					cutoffMS = nowMS + req.LookaheadMS
				}
				extGen = out.extGen
				probeEvictGen = out.evictGen
				readyGenPtr = out.readyGenPtr
				tableReadyGen = out.tableReadyGen
				probeRes = out.res
				lastProbeErr = out.probeErr
				if probeRes.FoundDue > 0 || probeRes.Seeded > 0 {
					ptr, prio, nextWakeMS, snapVer, ok, selErr = selectNextDrainingDeferrals(
						ctx, deps, nowMS, req.LookaheadMS, nil, 0, false,
					)
					if selErr != nil {
						return TryClaimWorkResult{}, selErr
					}
				}
			}
			if !ok {
				if probeRes.HasNextItemWake && probeRes.NextItemWakeAtMS > 0 {
					itemWakeAtMS := probeRes.NextItemWakeAtMS - req.LookaheadMS
					if itemWakeAtMS <= 0 {
						itemWakeAtMS = 1
					}
					if nextWakeMS == 0 || itemWakeAtMS < nextWakeMS {
						nextWakeMS = itemWakeAtMS
					}
				}
				if probeRes.HasNextConfirmWake && probeRes.NextConfirmWakeAtMS > 0 {
					if nextWakeMS == 0 || probeRes.NextConfirmWakeAtMS < nextWakeMS {
						nextWakeMS = probeRes.NextConfirmWakeAtMS
					}
				}
				if probeRes.NeedsRetry || lastProbeErr != nil || lastMatTransientErr != nil || coldDeferred {
					retryAtMS := nowMS + claimWorkOverflowRetryMS
					if nextWakeMS == 0 || retryAtMS < nextWakeMS {
						nextWakeMS = retryAtMS
					}
				}
				changed := deps.Hub.ExternalGen() != extGen ||
					deps.Hub.OverflowEvictGen() != probeEvictGen ||
					(readyGenPtr != nil && readyGenPtr.Load() != tableReadyGen) ||
					(nextWakeMS > 0 && nextWakeMS <= nowMS && deps.Hub.HasExpiredDeferrals(nowMS))
				return TryClaimWorkResult{
					NextWakeMS:           nextWakeMS,
					ShouldRetryImmediate: changed,
				}, nil
			}
		}

		var replayGen uint64
		if hasNonce && deps.Replay != nil {
			replayGen = deps.Replay.Gen()
		}
		batchResp, pausedBefore, pausedAfter, hasEvictedReady, err := claimBatchOnPointer(ctx, &deps, &req, ptr, cutoffMS)
		if err != nil {
			return TryClaimWorkResult{}, err
		}

		if pausedBefore {
			deps.Hub.ParkIfVersion(ptr, 0, snapVer)
			continue
		}

		if len(batchResp.Items) > 0 {
			if vErr := verifyBeforeRecord(&deps); vErr != nil {
				if req.Provisional {
					claimReleaseVolatileTokens(&deps, ptr, batchResp.Items)
				}
				return TryClaimWorkResult{}, vErr
			}
			out := queue.ClaimWorkResp{
				Pointer:        ptr,
				Items:          batchResp.Items,
				RemainingCount: batchResp.RemainingCount,
				NextAtMS:       batchResp.NextAtMS,
				Priority:       prio,
			}
			if hasNonce && deps.Replay != nil {
				recordNowMS := claimNowMS(deps.NowMS, clk)
				deps.Replay.RecordIfGen(replayGen, nonceKey, out, claimWorkReplayExpiresAtMS(out.Items, req, recordNowMS), recordNowMS)
			}
			maybeTriggerRotateProbe(deps, hasEvictedReady, nowMS, req.LookaheadMS)
			hasRemainingDue := batchResp.RemainingCount > 0 && !batchResp.Parked && !req.Provisional &&
				(batchResp.NextAtMS == 0 || batchResp.NextAtMS <= nowMS+req.LookaheadMS)
			deps.Hub.WakeOneIfDue(nowMS, req.LookaheadMS, hasRemainingDue)
			return TryClaimWorkResult{Resp: out}, nil
		}

		if batchResp.Parked {
			deps.Hub.ParkIfVersion(ptr, batchResp.WakeAtMS, snapVer)
		} else if batchResp.RemainingCount == 0 || batchResp.NextAtMS == 0 {
			deps.Hub.EvictIfVersion(ptr, snapVer)
		} else if batchResp.NextAtMS > nowMS+req.LookaheadMS {
			deps.Hub.UpdateMinAtIfVersion(ptr, batchResp.NextAtMS, batchResp.RemainingCount, snapVer)
		} else if pausedAfter {
			deps.Hub.ParkIfVersion(ptr, 0, snapVer)
		} else {
			deps.Hub.DeferTransientIfVersion(ptr, nowMS+claimWorkTransientDeferMS, snapVer)
		}
	}

	return TryClaimWorkResult{
		NextWakeMS:           claimNowMS(deps.NowMS, clk) + claimWorkTransientDeferMS,
		ShouldRetryImmediate: true,
	}, nil
}

func verifyBeforeRecord(deps *ClaimWorkDeps) error {
	if deps.ReadTermVerifier != nil {
		return deps.ReadTermVerifier.VerifyClaimReadTerm(deps.ReadTermBefore)
	}
	if deps.VerifyBeforeRecord != nil {
		return deps.VerifyBeforeRecord()
	}
	return nil
}

// Non-escaping TablePinner helpers for RunClaimWork and TryClaimWorkOnce.
// Keeping the legacy WithTable closure fallbacks in separate functions ensures
// Go escape analysis does not promote TryClaimWorkOnce locals to the heap.

func claimMaterializePendingFinalizes(
	deps *ClaimWorkDeps,
	consecutiveTransientMatErrs int,
	lastMatTransientErr error,
	maxConsecutive int,
) (int, error, error) {
	if deps.TablePinner == nil {
		return claimMaterializePendingFinalizesWithTable(deps.WithTable, consecutiveTransientMatErrs, lastMatTransientErr, maxConsecutive)
	}
	tbl, err := deps.TablePinner.AcquireTable()
	if err != nil {
		return consecutiveTransientMatErrs, lastMatTransientErr, err
	}
	released := false
	defer func() {
		if !released {
			_ = deps.TablePinner.ReleaseTable(nil)
		}
	}()
	var opErr error
	_, mErr := tbl.MaterializePendingFinalizes(256)
	if mErr == nil {
		consecutiveTransientMatErrs = 0
		lastMatTransientErr = nil
	} else if isTerminalPromoteError(mErr) {
		opErr = mErr
	} else if isRetryableColdIdxErr(mErr) {
		consecutiveTransientMatErrs++
		lastMatTransientErr = mErr
		if consecutiveTransientMatErrs >= maxConsecutive {
			opErr = mErr
		}
	}
	released = true
	return consecutiveTransientMatErrs, lastMatTransientErr, deps.TablePinner.ReleaseTable(opErr)
}

func claimMaterializePendingFinalizesWithTable(
	withTable func(func(*Table) error) error,
	consecutiveTransientMatErrs int,
	lastMatTransientErr error,
	maxConsecutive int,
) (int, error, error) {
	err := withTable(func(tbl *Table) error {
		_, mErr := tbl.MaterializePendingFinalizes(256)
		if mErr == nil {
			consecutiveTransientMatErrs = 0
			lastMatTransientErr = nil
			return nil
		}
		if isTerminalPromoteError(mErr) {
			return mErr
		}
		if isRetryableColdIdxErr(mErr) {
			consecutiveTransientMatErrs++
			lastMatTransientErr = mErr
			if consecutiveTransientMatErrs >= maxConsecutive {
				return mErr
			}
		}
		return nil
	})
	return consecutiveTransientMatErrs, lastMatTransientErr, err
}

func claimPromoteAndUnpark(
	ctx context.Context,
	deps *ClaimWorkDeps,
	nowMS int64,
	triedMaterialize bool,
	consecutiveTransientMatErrs int,
	lastMatTransientErr error,
	maxConsecutive int,
) (curReadyGenPtr *atomic.Uint64, promoted int, coldDeferred bool, nextConsecutive int, nextLastErr error, err error) {
	if deps.TablePinner == nil {
		return claimPromoteAndUnparkWithTable(ctx, deps.WithTable, nowMS, triedMaterialize, consecutiveTransientMatErrs, lastMatTransientErr, maxConsecutive)
	}
	tbl, acqErr := deps.TablePinner.AcquireTable()
	if acqErr != nil {
		return nil, 0, false, consecutiveTransientMatErrs, lastMatTransientErr, acqErr
	}
	released := false
	defer func() {
		if !released {
			_ = deps.TablePinner.ReleaseTable(nil)
		}
	}()
	curReadyGenPtr = &tbl.readyGen
	var opErr error
	if !triedMaterialize && tbl.HasMaterializablePendingFinalizes() {
		n, mErr := tbl.MaterializePendingFinalizes(256)
		promoted += n
		if mErr == nil {
			consecutiveTransientMatErrs = 0
			lastMatTransientErr = nil
		} else if isTerminalPromoteError(mErr) {
			opErr = mErr
		} else if isRetryableColdIdxErr(mErr) {
			consecutiveTransientMatErrs++
			lastMatTransientErr = mErr
			if consecutiveTransientMatErrs >= maxConsecutive {
				opErr = mErr
			}
		}
	}
	if opErr == nil && (tbl.l0ItemCount.Load() > 0 || tbl.coldItemCount.Load() > 0) {
		n, cd, pErr := tbl.PromoteDueForClaim(ctx, nowMS)
		promoted += n
		if cd {
			coldDeferred = true
		}
		if isTerminalPromoteError(pErr) {
			opErr = pErr
		}
	}
	if opErr == nil && tbl.l0.ParkedCount() > 0 {
		n, uErr := tbl.UnparkExpired(ctx, nowMS)
		promoted += n
		if isTerminalPromoteError(uErr) {
			opErr = uErr
		}
	}
	released = true
	return curReadyGenPtr, promoted, coldDeferred, consecutiveTransientMatErrs, lastMatTransientErr, deps.TablePinner.ReleaseTable(opErr)
}

func claimPromoteAndUnparkWithTable(
	ctx context.Context,
	withTable func(func(*Table) error) error,
	nowMS int64,
	triedMaterialize bool,
	consecutiveTransientMatErrs int,
	lastMatTransientErr error,
	maxConsecutive int,
) (curReadyGenPtr *atomic.Uint64, promoted int, coldDeferred bool, nextConsecutive int, nextLastErr error, err error) {
	err = withTable(func(tbl *Table) error {
		curReadyGenPtr = &tbl.readyGen
		if !triedMaterialize && tbl.HasMaterializablePendingFinalizes() {
			n, mErr := tbl.MaterializePendingFinalizes(256)
			promoted += n
			if mErr == nil {
				consecutiveTransientMatErrs = 0
				lastMatTransientErr = nil
			} else if isTerminalPromoteError(mErr) {
				return mErr
			} else if isRetryableColdIdxErr(mErr) {
				consecutiveTransientMatErrs++
				lastMatTransientErr = mErr
				if consecutiveTransientMatErrs >= maxConsecutive {
					return mErr
				}
			}
		}
		if tbl.l0ItemCount.Load() > 0 || tbl.coldItemCount.Load() > 0 {
			n, cd, pErr := tbl.PromoteDueForClaim(ctx, nowMS)
			promoted += n
			if cd {
				coldDeferred = true
			}
			if isTerminalPromoteError(pErr) {
				return pErr
			}
		}
		if tbl.l0.ParkedCount() > 0 {
			n, uErr := tbl.UnparkExpired(ctx, nowMS)
			promoted += n
			if isTerminalPromoteError(uErr) {
				return uErr
			}
		}
		return nil
	})
	return curReadyGenPtr, promoted, coldDeferred, consecutiveTransientMatErrs, lastMatTransientErr, err
}

func claimBatchOnPointer(
	ctx context.Context,
	deps *ClaimWorkDeps,
	req *queue.ClaimWorkReq,
	ptr queue.PointerKey,
	cutoffMS int64,
) (batchResp queue.ClaimBatchResp, pausedBefore, pausedAfter, hasEvictedReady bool, err error) {
	if deps.TablePinner == nil {
		return claimBatchOnPointerWithTable(ctx, deps.WithTable, *req, ptr, cutoffMS)
	}
	tbl, acqErr := deps.TablePinner.AcquireTable()
	if acqErr != nil {
		return queue.ClaimBatchResp{}, false, false, false, acqErr
	}
	released := false
	defer func() {
		if !released {
			_ = deps.TablePinner.ReleaseTable(nil)
		}
	}()
	if isPointerPaused(tbl, ptr) {
		released = true
		return queue.ClaimBatchResp{}, true, false, false, deps.TablePinner.ReleaseTable(nil)
	}
	var claimErr error
	batchResp, claimErr = tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer:     ptr,
		MaxItems:    req.MaxItems,
		LookaheadMS: req.LookaheadMS,
		LeaseTTLMS:  req.LeaseTTLMS,
		Provisional: req.Provisional,
		OwnerID:     req.OwnerID,
		ClientID:    req.ClientID,
	})
	if claimErr == nil {
		if len(batchResp.Items) > 0 {
			hasEvictedReady = tbl.HasEvictedReadyPointers()
		} else if !batchResp.Parked &&
			batchResp.RemainingCount > 0 && batchResp.NextAtMS > 0 &&
			batchResp.NextAtMS <= cutoffMS {
			pausedAfter = isPointerPaused(tbl, ptr)
		}
	}
	released = true
	return batchResp, false, pausedAfter, hasEvictedReady, deps.TablePinner.ReleaseTable(claimErr)
}

func claimBatchOnPointerWithTable(
	ctx context.Context,
	withTable func(func(*Table) error) error,
	req queue.ClaimWorkReq,
	ptr queue.PointerKey,
	cutoffMS int64,
) (batchResp queue.ClaimBatchResp, pausedBefore, pausedAfter, hasEvictedReady bool, err error) {
	err = withTable(func(tbl *Table) error {
		if isPointerPaused(tbl, ptr) {
			pausedBefore = true
			return nil
		}
		var claimErr error
		batchResp, claimErr = tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    req.MaxItems,
			LookaheadMS: req.LookaheadMS,
			LeaseTTLMS:  req.LeaseTTLMS,
			Provisional: req.Provisional,
			OwnerID:     req.OwnerID,
			ClientID:    req.ClientID,
		})
		if claimErr != nil {
			return claimErr
		}
		if len(batchResp.Items) > 0 {
			hasEvictedReady = tbl.HasEvictedReadyPointers()
			return nil
		}
		if !batchResp.Parked &&
			batchResp.RemainingCount > 0 && batchResp.NextAtMS > 0 &&
			batchResp.NextAtMS <= cutoffMS {
			pausedAfter = isPointerPaused(tbl, ptr)
		}
		return nil
	})
	return batchResp, pausedBefore, pausedAfter, hasEvictedReady, err
}

func claimReleaseVolatileTokens(deps *ClaimWorkDeps, ptr queue.PointerKey, items []queue.ClaimedItem) {
	if deps.TablePinner != nil {
		tbl, err := deps.TablePinner.AcquireTable()
		if err != nil {
			return
		}
		released := false
		defer func() {
			if !released {
				_ = deps.TablePinner.ReleaseTable(nil)
			}
		}()
		tbl.ReleaseVolatileTokens(ptr, items)
		released = true
		_ = deps.TablePinner.ReleaseTable(nil)
		return
	}
	claimReleaseVolatileTokensWithTable(deps.WithTable, ptr, items)
}

func claimReleaseVolatileTokensWithTable(withTable func(func(*Table) error) error, ptr queue.PointerKey, items []queue.ClaimedItem) {
	_ = withTable(func(tbl *Table) error {
		tbl.ReleaseVolatileTokens(ptr, items)
		return nil
	})
}

func claimProbeOverflow(
	deps *ClaimWorkDeps,
	nowMS, lookaheadMS int64,
) (readyGenPtr *atomic.Uint64, tableReadyGen uint64, res OverflowProbeResult, probeErr error, withTableErr error) {
	if deps.TablePinner == nil {
		return claimProbeOverflowWithTable(deps.Hub, deps.WithTable, nowMS, lookaheadMS)
	}
	tbl, acqErr := deps.TablePinner.AcquireTable()
	if acqErr != nil {
		return nil, 0, OverflowProbeResult{}, nil, acqErr
	}
	released := false
	defer func() {
		if !released {
			_ = deps.TablePinner.ReleaseTable(nil)
		}
	}()
	readyGenPtr = &tbl.readyGen
	tableReadyGen = readyGenPtr.Load()
	var opErr error
	if deps.Hub.IsOverflowed() || tbl.HasEvictedReadyPointers() {
		deps.Hub.extProbeExecs.Add(1)
		r, sErr := tbl.ProbeOverflowIntoHub(deps.Hub, nowMS, lookaheadMS, false)
		res = r
		probeErr = sErr
		if isTerminalPromoteError(sErr) {
			opErr = sErr
		}
	}
	released = true
	return readyGenPtr, tableReadyGen, res, probeErr, deps.TablePinner.ReleaseTable(opErr)
}

func claimProbeOverflowWithTable(
	hub *ReadyHub,
	withTable func(func(*Table) error) error,
	nowMS, lookaheadMS int64,
) (readyGenPtr *atomic.Uint64, tableReadyGen uint64, res OverflowProbeResult, probeErr error, withTableErr error) {
	withTableErr = withTable(func(tbl *Table) error {
		readyGenPtr = &tbl.readyGen
		tableReadyGen = readyGenPtr.Load()
		if !hub.IsOverflowed() && !tbl.HasEvictedReadyPointers() {
			res = OverflowProbeResult{}
			return nil
		}
		hub.extProbeExecs.Add(1)
		r, sErr := tbl.ProbeOverflowIntoHub(hub, nowMS, lookaheadMS, false)
		res = r
		probeErr = sErr
		if isTerminalPromoteError(sErr) {
			return sErr
		}
		return nil
	})
	return readyGenPtr, tableReadyGen, res, probeErr, withTableErr
}

func maybeTriggerRotateProbe(deps ClaimWorkDeps, hasEvictedReady bool, nowMS, lookaheadMS int64) {
	if (!deps.Hub.IsOverflowed() && !hasEvictedReady) ||
		!deps.Hub.NeedsRotateProbe() ||
		!deps.Hub.ShouldActiveClaimProbe() {
		return
	}
	if deps.TriggerRotateProbe != nil {
		deps.TriggerRotateProbe(nowMS, lookaheadMS)
		return
	}
	if isClosedCh(deps.FenceCh) || deps.Hub.IsClosed() || deps.Hub.IsResyncing() {
		return
	}
	if deps.CheckPrimaryWrite != nil && deps.CheckPrimaryWrite() != nil {
		return
	}
	if !deps.Hub.TryBeginInlineRotateProbe() {
		return
	}
	defer deps.Hub.EndInlineRotateProbe()
	if deps.TablePinner != nil {
		tbl, err := deps.TablePinner.AcquireTable()
		if err != nil {
			return
		}
		released := false
		defer func() {
			if !released {
				_ = deps.TablePinner.ReleaseTable(nil)
			}
		}()
		var opErr error
		if !isClosedCh(deps.FenceCh) && !deps.Hub.IsClosed() && !deps.Hub.IsResyncing() && deps.Hub.NeedsRotateProbe() {
			if deps.CheckPrimaryWrite == nil || deps.CheckPrimaryWrite() == nil {
				if deps.Hub.IsOverflowed() || tbl.HasEvictedReadyPointers() {
					_, sErr := tbl.ProbeOverflowIntoHub(deps.Hub, nowMS, lookaheadMS, true)
					if isTerminalPromoteError(sErr) {
						opErr = sErr
					}
				}
			}
		}
		released = true
		_ = deps.TablePinner.ReleaseTable(opErr)
		return
	}
	maybeTriggerRotateProbeWithTable(deps, nowMS, lookaheadMS)
}

func maybeTriggerRotateProbeWithTable(deps ClaimWorkDeps, nowMS, lookaheadMS int64) {
	_ = deps.WithTable(func(tbl *Table) error {
		if isClosedCh(deps.FenceCh) || deps.Hub.IsClosed() || deps.Hub.IsResyncing() || !deps.Hub.NeedsRotateProbe() {
			return nil
		}
		if deps.CheckPrimaryWrite != nil && deps.CheckPrimaryWrite() != nil {
			return nil
		}
		if !deps.Hub.IsOverflowed() && !tbl.HasEvictedReadyPointers() {
			return nil
		}
		_, sErr := tbl.ProbeOverflowIntoHub(deps.Hub, nowMS, lookaheadMS, true)
		if isTerminalPromoteError(sErr) {
			return sErr
		}
		return nil
	})
}

// IsTerminalPromoteError reports whether err is a fatal shard/storage or
// cancellation error that should be propagated out of WithTable callbacks so
// Shard.WithTable latches fatal cold storage corruption via RecordReadError.
func IsTerminalPromoteError(err error) bool {
	return isTerminalPromoteError(err)
}

func isPointerPaused(tbl *Table, ptr queue.PointerKey) bool {
	if queue.IsFinalizePointer(ptr) {
		return false
	}
	return tbl.IsScopePaused(queue.ScopeLevelL4, ptr.Scope.L4) ||
		tbl.IsScopePaused(queue.ScopeLevelL3, ptr.Scope.L3) ||
		tbl.IsScopePaused(queue.ScopeLevelL2, ptr.Scope.L2) ||
		tbl.IsScopePaused(queue.ScopeLevelL1, ptr.Scope.L1)
}

func isTerminalPromoteError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, queue.ErrFenced) ||
		errors.Is(err, queue.ErrClosed) ||
		errors.Is(err, queue.ErrMutationOutcomeUnknown) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		isFatalColdStorageErr(err)
}

func claimWorkReplayExpiresAtMS(items []queue.ClaimedItem, req queue.ClaimWorkReq, nowMS int64) int64 {
	var minExp int64
	for i := range items {
		exp := items[i].LeaseExpiresAtMS
		if exp > 0 && (minExp == 0 || exp < minExp) {
			minExp = exp
		}
	}
	if minExp > 0 {
		return minExp
	}
	ttlMS := req.LeaseTTLMS
	if ttlMS <= 0 {
		if req.Provisional {
			ttlMS = queue.DefaultProvisionalTTLMS
		} else {
			ttlMS = queue.DefaultLeaseTTLMS
		}
	}
	return nowMS + ttlMS
}

func isClosedCh(ch <-chan struct{}) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// mergeAbortChannels combines two optional abort channels into one without
// leaking goroutines. When either input is nil, no goroutine is spawned.
func mergeAbortChannels(a, b <-chan struct{}) (<-chan struct{}, func()) {
	if a == nil {
		return b, func() {}
	}
	if b == nil {
		return a, func() {}
	}
	out := make(chan struct{})
	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		select {
		case <-a:
			close(out)
		case <-b:
			close(out)
		case <-done:
		}
	}()
	var once sync.Once
	return out, func() {
		once.Do(func() {
			close(done)
			<-exited
		})
	}
}

func waitResyncDone(
	ctx context.Context,
	clk sys.Clock,
	hub *ReadyHub,
	fenceCh <-chan struct{},
	wallAbortCh <-chan struct{},
	waitDur time.Duration,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if isClosedCh(fenceCh) {
		return queue.ErrFenced
	}
	if isClosedCh(wallAbortCh) {
		return ErrWaitAborted
	}
	if hub.closed.Load() {
		return queue.ErrClosed
	}

	resyncDone := hub.ResyncDoneCh()
	select {
	case <-resyncDone:
		if isClosedCh(fenceCh) {
			return queue.ErrFenced
		}
		if hub.closed.Load() {
			return queue.ErrClosed
		}
		return nil
	default:
	}
	if waitDur <= 0 {
		return ErrWaitTimeout
	}

	timerCh := make(chan struct{})
	var fireOnce sync.Once
	clkTimer := clk.AfterFunc(waitDur, func() {
		fireOnce.Do(func() { close(timerCh) })
	})
	defer clkTimer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-fenceCh:
		return queue.ErrFenced
	case <-wallAbortCh:
		return ErrWaitAborted
	case <-resyncDone:
		if isClosedCh(fenceCh) {
			return queue.ErrFenced
		}
		if hub.closed.Load() {
			return queue.ErrClosed
		}
		return nil
	case <-timerCh:
		return ErrWaitTimeout
	}
}
