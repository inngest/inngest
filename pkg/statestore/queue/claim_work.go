package queue

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/inngest/inngest/pkg/statestore/sys"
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
	DefaultClaimWorkReplayMaxEntries = 8192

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
	prev, next  *claimWorkReplayEntry
}

// ClaimWorkReplayCache is a bounded, thread-safe, primary-local cache of recent
// non-empty ClaimWork responses keyed by (OwnerID, Seq) (Stage 5 D5).
//
// A retry with the same nonce on the same primary returns the exact same
// claimed items and LeaseTokens while the provisional lease has not expired,
// preventing duplicate claims after ErrMutationOutcomeUnknown or lost replies.
//
// Locking rule: ClaimWorkReplayCache.mu is a standalone leaf mutex and must
// never be acquired while holding any Table, Shard, or ReadyHub lock.
type ClaimWorkReplayCache struct {
	mu         sync.Mutex
	maxEntries int
	entries    map[ClaimWorkNonceKey]*claimWorkReplayEntry
	head       *claimWorkReplayEntry // oldest inserted/updated entry
	tail       *claimWorkReplayEntry // newest inserted/updated entry
}

// NewClaimWorkReplayCache creates a ClaimWorkReplayCache bounded to maxEntries
// (defaults to DefaultClaimWorkReplayMaxEntries when maxEntries <= 0).
func NewClaimWorkReplayCache(maxEntries int) *ClaimWorkReplayCache {
	if maxEntries <= 0 {
		maxEntries = DefaultClaimWorkReplayMaxEntries
	}
	return &ClaimWorkReplayCache{
		maxEntries: maxEntries,
		entries:    make(map[ClaimWorkNonceKey]*claimWorkReplayEntry),
	}
}

func (c *ClaimWorkReplayCache) ensureInitLocked() {
	if c.maxEntries <= 0 {
		c.maxEntries = DefaultClaimWorkReplayMaxEntries
	}
	if c.entries == nil {
		c.entries = make(map[ClaimWorkNonceKey]*claimWorkReplayEntry)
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
// (nowMS <= entry.expiresAtMS). Expired entries are lazily removed.
func (c *ClaimWorkReplayCache) Lookup(key ClaimWorkNonceKey, nowMS int64) (ClaimWorkResp, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) == 0 {
		return ClaimWorkResp{}, false
	}
	e, ok := c.entries[key]
	if !ok {
		return ClaimWorkResp{}, false
	}
	if nowMS > e.expiresAtMS {
		c.removeLocked(e)
		delete(c.entries, key)
		return ClaimWorkResp{}, false
	}
	return cloneClaimWorkResp(e.resp), true
}

// Record stores a non-empty ClaimWorkResp under key until expiresAtMS, lazily
// evicting expired entries and oldest entries if the cache exceeds maxEntries.
func (c *ClaimWorkReplayCache) Record(key ClaimWorkNonceKey, resp ClaimWorkResp, expiresAtMS int64, nowMS int64) {
	if len(resp.Items) == 0 || expiresAtMS < nowMS {
		return
	}
	cloned := cloneClaimWorkResp(resp)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitLocked()

	for c.head != nil && nowMS > c.head.expiresAtMS {
		old := c.head
		c.removeLocked(old)
		delete(c.entries, old.key)
	}

	if existing, ok := c.entries[key]; ok {
		existing.resp = cloned
		existing.expiresAtMS = expiresAtMS
		c.removeLocked(existing)
		c.pushBackLocked(existing)
		return
	}

	if len(c.entries) >= c.maxEntries {
		for cur := c.head; cur != nil; {
			next := cur.next
			if nowMS > cur.expiresAtMS {
				c.removeLocked(cur)
				delete(c.entries, cur.key)
			}
			cur = next
		}
		for len(c.entries) >= c.maxEntries && c.head != nil {
			old := c.head
			c.removeLocked(old)
			delete(c.entries, old.key)
		}
	}

	e := &claimWorkReplayEntry{
		key:         key,
		resp:        cloned,
		expiresAtMS: expiresAtMS,
	}
	c.entries[key] = e
	c.pushBackLocked(e)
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
	clear(c.entries)
}

// Len returns the number of entries currently stored in the replay cache.
func (c *ClaimWorkReplayCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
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
	if hasNonce && deps.Replay != nil {
		if cached, hit := deps.Replay.Lookup(nonceKey, clk.NowMS()); hit {
			return cached, nil
		}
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
	if dl, ok := ctx.Deadline(); ok {
		untilDL := dl.Sub(clk.Now())
		if untilDL >= 0 {
			rem := untilDL - margin
			if rem <= 0 {
				wait = 0
			} else if rem < wait {
				wait = rem
			}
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

		nowMS := clk.NowMS()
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
					recordNowMS := clk.NowMS()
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

		err := deps.Hub.WaitForReadyWithAbort(ctx, ensureAbortCh(), req.LookaheadMS, nextWakeMS, rem)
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
