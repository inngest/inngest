package queue

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

const (
	// DefaultClaimWorkMargin is the safety margin subtracted from the caller's
	// context deadline before stopping pointer selection / parking so the
	// primary has time to finish an in-flight ClaimBatch and write the reply
	// before the client times out (Stage 5 D5).
	DefaultClaimWorkMargin = 25 * time.Millisecond

	// MaxClaimWorkParkSlice caps a single server-side ClaimWork park slice so
	// long-poll RPCs periodically refresh deadlines and leadership checks
	// (Stage 5 D5).
	MaxClaimWorkParkSlice = 5 * time.Second

	// DefaultProvisionalLeaseTTL is the default provisional lease duration
	// matching Table's DefaultProvisionalTTLMS (2 seconds, Stage 5 D5).
	DefaultProvisionalLeaseTTL = time.Duration(DefaultProvisionalTTLMS) * time.Millisecond

	// DefaultClaimWorkReplayMaxEntries bounds memory usage of
	// ClaimWorkReplayCache when no explicit cap is provided.
	DefaultClaimWorkReplayMaxEntries = 32768

	// DefaultClaimWorkReplayMinRemainingMS is the minimum remaining provisional
	// lease TTL required for a ClaimWorkReplayCache entry to be served on retry
	// so workers never receive near-expired leases that fail ConfirmLease.
	DefaultClaimWorkReplayMinRemainingMS int64 = 200

	// DefaultClaimWorkReplayMaxBytes caps total estimated payload memory held
	// in ClaimWorkReplayCache (16 MiB).
	DefaultClaimWorkReplayMaxBytes int64 = 16 << 20

	claimWorkReplayEntryOverhead int64 = 256
	claimWorkReplayItemOverhead  int64 = 128

	claimWorkTransientDeferMS = 10
)

// ClaimWorkReq long-polls a queue shard for ready work from the highest-priority
// or earliest-due ready pointer selected by ReadyHub's 25/75 policy.
type ClaimWorkReq struct {
	OwnerID     [16]byte
	Seq         uint64        // D5: per-owner monotonic nonce for idempotent retries on ErrMutationOutcomeUnknown
	ClientID    string        // opaque worker identifier forwarded to ClaimBatch
	MaxItems    int           // batch size (defaults to 1 if <= 0)
	LeaseTTLMS  int64         // provisional or direct lease TTL in ms
	Provisional bool          // true for provisional claims (always true on cluster wire per D5)
	LookaheadMS int64         // claim items due up to nowMS + LookaheadMS
	MaxWait     time.Duration // requested park duration (capped by ctx deadline - margin and MaxClaimWorkParkSlice)
	ShardID     uint32        // optional shard identifier (used in cluster mode)
}

// ClaimWorkResp is returned by RunClaimWork. Items is empty when the park
// budget elapses without any due work becoming available.
type ClaimWorkResp struct {
	Pointer        PointerKey
	Items          []ClaimedItem
	RemainingCount int64
	NextAtMS       int64
	Priority       uint16
}

// ClaimWorkNonceKey identifies one idempotent ClaimWork attempt from a specific
// worker (OwnerID) with a monotonic per-owner sequence number (Seq).
type ClaimWorkNonceKey struct {
	OwnerID [16]byte
	Seq     uint64
}

type claimWorkReplayEntry struct {
	key         ClaimWorkNonceKey
	resp        ClaimWorkResp
	expiresAtMS int64
	sizeBytes   int64
	prev, next  *claimWorkReplayEntry
}

// ClaimWorkReplayCache is a bounded, thread-safe, primary-local cache of recent
// non-empty ClaimWork responses keyed by (OwnerID, Seq) (Stage 5 D5).
//
// A retry with the same nonce on the same primary returns the exact same
// claimed items and LeaseTokens while the provisional lease has sufficient
// remaining TTL (>= minRemainingMS), preventing duplicate claims after
// ErrMutationOutcomeUnknown or lost replies while avoiding returning
// near-expired leases.
//
// Locking rule: ClaimWorkReplayCache.mu is a standalone leaf mutex and must
// never be acquired while holding any Table, Shard, or ReadyHub lock.
type ClaimWorkReplayCache struct {
	mu             sync.Mutex
	maxEntries     int
	maxBytes       int64
	minRemainingMS int64
	totalBytes     int64
	entries        map[ClaimWorkNonceKey]*claimWorkReplayEntry
	inFlight       map[ClaimWorkNonceKey]chan struct{}
	head           *claimWorkReplayEntry // oldest inserted/updated entry
	tail           *claimWorkReplayEntry // newest inserted/updated entry
}

// NewClaimWorkReplayCache creates a ClaimWorkReplayCache bounded to maxEntries
// (defaults to DefaultClaimWorkReplayMaxEntries when maxEntries <= 0) and
// DefaultClaimWorkReplayMaxBytes.
func NewClaimWorkReplayCache(maxEntries int) *ClaimWorkReplayCache {
	if maxEntries <= 0 {
		maxEntries = DefaultClaimWorkReplayMaxEntries
	}
	return &ClaimWorkReplayCache{
		maxEntries:     maxEntries,
		maxBytes:       DefaultClaimWorkReplayMaxBytes,
		minRemainingMS: DefaultClaimWorkReplayMinRemainingMS,
		entries:        make(map[ClaimWorkNonceKey]*claimWorkReplayEntry),
		inFlight:       make(map[ClaimWorkNonceKey]chan struct{}),
	}
}

func (c *ClaimWorkReplayCache) ensureInitLocked() {
	if c.maxEntries <= 0 {
		c.maxEntries = DefaultClaimWorkReplayMaxEntries
	}
	if c.maxBytes <= 0 {
		c.maxBytes = DefaultClaimWorkReplayMaxBytes
	}
	if c.minRemainingMS <= 0 {
		c.minRemainingMS = DefaultClaimWorkReplayMinRemainingMS
	}
	if c.entries == nil {
		c.entries = make(map[ClaimWorkNonceKey]*claimWorkReplayEntry)
	}
	if c.inFlight == nil {
		c.inFlight = make(map[ClaimWorkNonceKey]chan struct{})
	}
}

func estimateClaimWorkRespBytes(resp ClaimWorkResp) int64 {
	size := claimWorkReplayEntryOverhead
	for i := range resp.Items {
		it := &resp.Items[i]
		size += claimWorkReplayItemOverhead + int64(len(it.ItemID)+len(it.ConstraintKeys)+len(it.Payload)+len(it.ClientID))
	}
	return size
}

func (c *ClaimWorkReplayCache) isExpiredLocked(expiresAtMS, nowMS int64) bool {
	if nowMS >= expiresAtMS {
		return true
	}
	return expiresAtMS-nowMS < c.minRemainingMS
}

func (c *ClaimWorkReplayCache) evictLocked(e *claimWorkReplayEntry) {
	c.removeLocked(e)
	delete(c.entries, e.key)
	c.totalBytes -= e.sizeBytes
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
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
func (c *ClaimWorkReplayCache) Lookup(key ClaimWorkNonceKey, nowMS int64) (ClaimWorkResp, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) == 0 {
		return ClaimWorkResp{}, false
	}
	c.ensureInitLocked()
	e, ok := c.entries[key]
	if !ok {
		return ClaimWorkResp{}, false
	}
	if c.isExpiredLocked(e.expiresAtMS, nowMS) {
		c.evictLocked(e)
		return ClaimWorkResp{}, false
	}
	return cloneClaimWorkResp(e.resp), true
}

// BeginOrLookup atomically checks the replay cache for key and, on a cache
// miss, either claims singleflight ownership for key (returning owned=true,
// waitCh=nil) or returns waitCh of the currently in-flight call for the same
// (OwnerID, Seq) nonce (returning owned=false, waitCh!=nil). Callers that
// receive owned=true MUST call Finish(key) (typically via defer) even on error
// or panic.
func (c *ClaimWorkReplayCache) BeginOrLookup(key ClaimWorkNonceKey, nowMS int64) (resp ClaimWorkResp, hit bool, waitCh <-chan struct{}, owned bool) {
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
		return ClaimWorkResp{}, false, ch, false
	}
	ch := make(chan struct{})
	c.inFlight[key] = ch
	return ClaimWorkResp{}, false, nil, true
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

// Record stores a non-empty ClaimWorkResp under key until expiresAtMS, lazily
// evicting expired entries and oldest entries while len(entries) > maxEntries
// or totalBytes > maxBytes. Entries exceeding maxBytes individually are not
// retained.
func (c *ClaimWorkReplayCache) Record(key ClaimWorkNonceKey, resp ClaimWorkResp, expiresAtMS int64, nowMS int64) {
	if len(resp.Items) == 0 || expiresAtMS <= nowMS {
		return
	}
	cloned := cloneClaimWorkResp(resp)
	entryBytes := estimateClaimWorkRespBytes(cloned)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitLocked()

	for c.head != nil && c.isExpiredLocked(c.head.expiresAtMS, nowMS) {
		c.evictLocked(c.head)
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
	} else {
		e := &claimWorkReplayEntry{
			key:         key,
			resp:        cloned,
			expiresAtMS: expiresAtMS,
			sizeBytes:   entryBytes,
		}
		c.entries[key] = e
		c.pushBackLocked(e)
		c.totalBytes += entryBytes
	}

	if len(c.entries) > c.maxEntries || c.totalBytes > c.maxBytes {
		for cur := c.head; cur != nil; {
			next := cur.next
			if c.isExpiredLocked(cur.expiresAtMS, nowMS) {
				c.evictLocked(cur)
			}
			cur = next
		}
		for (len(c.entries) > c.maxEntries || c.totalBytes > c.maxBytes) && c.head != nil {
			c.evictLocked(c.head)
		}
	}
}

// PruneExpired removes all expired or near-expiry entries as of nowMS and
// returns the number of entries reclaimed.
func (c *ClaimWorkReplayCache) PruneExpired(nowMS int64) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) == 0 {
		return 0
	}
	c.ensureInitLocked()
	removed := 0
	for cur := c.head; cur != nil; {
		next := cur.next
		if c.isExpiredLocked(cur.expiresAtMS, nowMS) {
			c.evictLocked(cur)
			removed++
		}
		cur = next
	}
	return removed
}

// Clear removes every entry from the replay cache. Call on Fence() or
// ResetFromSnapshot() so a fenced primary can never serve stale replay entries
// if re-promoted later.
func (c *ClaimWorkReplayCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for cur := c.head; cur != nil; {
		next := cur.next
		cur.prev = nil
		cur.next = nil
		cur = next
	}
	c.head = nil
	c.tail = nil
	c.totalBytes = 0
	clear(c.entries)
}

// Len returns the number of entries currently stored in the replay cache.
func (c *ClaimWorkReplayCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// TotalBytes returns the estimated byte footprint currently stored in the cache.
func (c *ClaimWorkReplayCache) TotalBytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.totalBytes
}

func cloneClaimWorkResp(resp ClaimWorkResp) ClaimWorkResp {
	out := resp
	if len(resp.Items) == 0 {
		out.Items = nil
		return out
	}
	items := make([]ClaimedItem, len(resp.Items))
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

// ClaimWorkDeps supplies the dependencies for RunClaimWork. Both the local
// ssqueue backend and the replicated cluster node handler call RunClaimWork
// with their respective Table pinning, fence, and replay cache hooks.
type ClaimWorkDeps struct {
	Clock             sys.Clock
	NowMS             func() int64                      // optional; defaults to Clock.NowMS() (e.g. tbl.EffectiveNowMS(clk.NowMS()))
	Hub               *ReadyHub
	WithTable         func(fn func(*Table) error) error // executes ClaimBatch / Inspect under Shard.WithTable (or direct Table)
	FenceCh           <-chan struct{}                   // optional; closed when shard is fenced
	CheckPrimaryWrite func() error                      // optional; checked before parking and on wake
	Replay            *ClaimWorkReplayCache             // optional; enabled when req.Seq != 0 && req.OwnerID != [16]byte{}
	Margin            time.Duration                     // defaults to DefaultClaimWorkMargin (25ms); negative disables margin
	MaxParkSlice      time.Duration                     // defaults to MaxClaimWorkParkSlice (5s)
	WallAbortCh       <-chan struct{}                   // optional wall-clock safety abort for frozen SimClock local tests
}

// RunClaimWork executes the shared Stage 5 D5/D6 ClaimWork long-poll loop:
//   - optional (OwnerID, Seq) nonce replay lookup/recording for idempotent retries;
//   - deadline margin and MaxClaimWorkParkSlice capping driven solely by deps.Clock;
//   - D6 resyncing gate (waits on ReadyHub.ResyncDoneCh without selecting stale state);
//   - ReadyHub.SelectNext -> inline PromoteDue/UnparkExpired -> pause check ->
//     Table.ClaimBatch -> version-gated ReadyHub fixups -> WakeOne ->
//     ReadyHub.WaitForReadyWithAbort.
func RunClaimWork(ctx context.Context, deps ClaimWorkDeps, req ClaimWorkReq) (ClaimWorkResp, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if deps.Hub == nil || deps.WithTable == nil {
		return ClaimWorkResp{}, ErrInvalidArg
	}
	clk := deps.Clock
	if clk == nil {
		clk = deps.Hub.Clock()
	}
	if clk == nil {
		clk = sys.NewRealClock()
	}
	nowMSFn := deps.NowMS
	if nowMSFn == nil {
		nowMSFn = clk.NowMS
	}

	if err := ctx.Err(); err != nil {
		return ClaimWorkResp{}, err
	}
	if deps.CheckPrimaryWrite != nil {
		if err := deps.CheckPrimaryWrite(); err != nil {
			return ClaimWorkResp{}, err
		}
	}
	if isClosedCh(deps.FenceCh) {
		return ClaimWorkResp{}, ErrFenced
	}
	if deps.Hub.closed.Load() {
		return ClaimWorkResp{}, ErrClosed
	}

	var zeroOwner [16]byte
	hasNonce := req.Seq != 0 && req.OwnerID != zeroOwner
	nonceKey := ClaimWorkNonceKey{OwnerID: req.OwnerID, Seq: req.Seq}
	var ownsNonceFlight bool
	if hasNonce && deps.Replay != nil {
		for {
			cached, hit, waitCh, owned := deps.Replay.BeginOrLookup(nonceKey, nowMSFn())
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
					return ClaimWorkResp{}, err
				}
				if deps.CheckPrimaryWrite != nil {
					if err := deps.CheckPrimaryWrite(); err != nil {
						return ClaimWorkResp{}, err
					}
				}
				if isClosedCh(deps.FenceCh) {
					return ClaimWorkResp{}, ErrFenced
				}
				if isClosedCh(deps.WallAbortCh) {
					return ClaimWorkResp{}, nil
				}
				if deps.Hub.closed.Load() {
					return ClaimWorkResp{}, ErrClosed
				}
			case <-ctx.Done():
				return ClaimWorkResp{}, ctx.Err()
			case <-deps.FenceCh:
				return ClaimWorkResp{}, ErrFenced
			case <-deps.WallAbortCh:
				return ClaimWorkResp{}, nil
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
		margin = DefaultClaimWorkMargin
	} else if margin < 0 {
		margin = 0
	}
	maxParkSlice := deps.MaxParkSlice
	if maxParkSlice <= 0 {
		maxParkSlice = MaxClaimWorkParkSlice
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

	finalCheck := noPark
	for {
		if err := ctx.Err(); err != nil {
			return ClaimWorkResp{}, err
		}
		if deps.CheckPrimaryWrite != nil {
			if err := deps.CheckPrimaryWrite(); err != nil {
				return ClaimWorkResp{}, err
			}
		}
		if isClosedCh(deps.FenceCh) {
			return ClaimWorkResp{}, ErrFenced
		}
		if deps.Hub.closed.Load() {
			return ClaimWorkResp{}, ErrClosed
		}

		// D6 resync gate: never select from a half-synced ReadyHub during
		// promotion. Park within the remaining slice until ResyncDoneCh closes.
		if deps.Hub.IsResyncing() {
			if noPark || finalCheck {
				return ClaimWorkResp{}, nil
			}
			rem := parkDeadlineMono - clk.MonoNow()
			if rem <= 0 {
				return ClaimWorkResp{}, nil
			}
			if err := waitResyncDone(ctx, clk, deps.Hub, deps.FenceCh, deps.WallAbortCh, rem); err != nil {
				if errors.Is(err, ErrWaitTimeout) || errors.Is(err, ErrWaitAborted) {
					if isClosedCh(deps.FenceCh) {
						return ClaimWorkResp{}, ErrFenced
					}
					if deps.CheckPrimaryWrite != nil {
						if pErr := deps.CheckPrimaryWrite(); pErr != nil {
							return ClaimWorkResp{}, pErr
						}
					}
					return ClaimWorkResp{}, nil
				}
				return ClaimWorkResp{}, err
			}
			continue
		}

		nowMS := nowMSFn()
		ptr, prio, nextWakeMS, snapVer, ok := deps.Hub.SelectNext(nowMS, req.LookaheadMS)
		if !ok {
			// Check if due L0, cold-wheel, or parked items can be promoted right
			// now before parking.
			promoted := 0
			err := deps.WithTable(func(tbl *Table) error {
				st := tbl.Stats()
				if st.L0ItemCount > 0 || st.ColdItemCount > 0 {
					n, pErr := tbl.PromoteDue(ctx, nowMS)
					promoted += n
					if isTerminalPromoteError(pErr) {
						return pErr
					}
				}
				if st.ParkedPointerCount > 0 {
					n, uErr := tbl.UnparkExpired(ctx, nowMS)
					promoted += n
					if isTerminalPromoteError(uErr) {
						return uErr
					}
				}
				return nil
			})
			if err != nil {
				return ClaimWorkResp{}, err
			}
			if promoted > 0 {
				ptr, prio, nextWakeMS, snapVer, ok = deps.Hub.SelectNext(nowMS, req.LookaheadMS)
			}
		}

		if ok {
			var (
				pausedBefore bool
				pausedAfter  bool
				batchResp    ClaimBatchResp
			)
			err := deps.WithTable(func(tbl *Table) error {
				if isPointerPaused(tbl, ptr) {
					pausedBefore = true
					return nil
				}
				var claimErr error
				batchResp, claimErr = tbl.ClaimBatch(ctx, ClaimBatchReq{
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
				if len(batchResp.Items) == 0 && !batchResp.Parked &&
					batchResp.RemainingCount > 0 && batchResp.NextAtMS > 0 &&
					batchResp.NextAtMS <= nowMS+req.LookaheadMS {
					pausedAfter = isPointerPaused(tbl, ptr)
				}
				return nil
			})
			if err != nil {
				return ClaimWorkResp{}, err
			}

			if pausedBefore {
				deps.Hub.ParkIfVersion(ptr, 0, snapVer)
				if finalCheck || clk.MonoNow() >= parkDeadlineMono {
					return ClaimWorkResp{}, nil
				}
				continue
			}

			if len(batchResp.Items) > 0 {
				out := ClaimWorkResp{
					Pointer:        ptr,
					Items:          batchResp.Items,
					RemainingCount: batchResp.RemainingCount,
					NextAtMS:       batchResp.NextAtMS,
					Priority:       prio,
				}
				if hasNonce && deps.Replay != nil {
					recordNowMS := nowMSFn()
					deps.Replay.Record(nonceKey, out, claimWorkReplayExpiresAtMS(out.Items, req, recordNowMS), recordNowMS)
				}
				// If this claim left due work behind (either on ptr or on another
				// ready pointer), wake the next sleeping ClaimWork waiter so it
				// doesn't sleep its full timeout after an edge-triggered enqueue
				// with the same AtMS.
				if (batchResp.RemainingCount > 0 && !batchResp.Parked && !req.Provisional &&
					(batchResp.NextAtMS == 0 || batchResp.NextAtMS <= nowMS+req.LookaheadMS)) ||
					deps.Hub.HasDueWork(nowMS, req.LookaheadMS) {
					deps.Hub.WakeOne()
				}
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
				return ClaimWorkResp{}, nil
			}
			continue
		}

		if finalCheck {
			return ClaimWorkResp{}, nil
		}

		rem := parkDeadlineMono - clk.MonoNow()
		if rem <= 0 {
			return ClaimWorkResp{}, nil
		}

		err := deps.Hub.WaitForReadyWithAbortAt(ctx, ensureAbortCh(), nowMSFn(), req.LookaheadMS, nextWakeMS, rem)
		if err != nil {
			if errors.Is(err, ErrWaitAborted) {
				if isClosedCh(deps.FenceCh) {
					return ClaimWorkResp{}, ErrFenced
				}
				if deps.CheckPrimaryWrite != nil {
					if pErr := deps.CheckPrimaryWrite(); pErr != nil {
						return ClaimWorkResp{}, pErr
					}
				}
				return ClaimWorkResp{}, nil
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
			return ClaimWorkResp{}, err
		}
	}
}

func isPointerPaused(tbl *Table, ptr PointerKey) bool {
	if IsFinalizePointer(ptr) {
		return false
	}
	return tbl.IsScopePaused(ScopeLevelL4, ptr.Scope.L4) ||
		tbl.IsScopePaused(ScopeLevelL3, ptr.Scope.L3) ||
		tbl.IsScopePaused(ScopeLevelL2, ptr.Scope.L2) ||
		tbl.IsScopePaused(ScopeLevelL1, ptr.Scope.L1)
}

func isTerminalPromoteError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ErrFenced) ||
		errors.Is(err, ErrClosed) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

func claimWorkReplayExpiresAtMS(items []ClaimedItem, req ClaimWorkReq, nowMS int64) int64 {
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
			ttlMS = DefaultProvisionalTTLMS
		} else {
			ttlMS = DefaultLeaseTTLMS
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
		return ErrFenced
	}
	if isClosedCh(wallAbortCh) {
		return ErrWaitAborted
	}
	if hub.closed.Load() {
		return ErrClosed
	}

	resyncDone := hub.ResyncDoneCh()
	select {
	case <-resyncDone:
		if isClosedCh(fenceCh) {
			return ErrFenced
		}
		if hub.closed.Load() {
			return ErrClosed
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
		return ErrFenced
	case <-wallAbortCh:
		return ErrWaitAborted
	case <-resyncDone:
		if isClosedCh(fenceCh) {
			return ErrFenced
		}
		if hub.closed.Load() {
			return ErrClosed
		}
		return nil
	case <-timerCh:
		return ErrWaitTimeout
	}
}
