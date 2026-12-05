package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// ErrFenced is returned by mutating Engine methods when the shard has been
// fenced (for example during leadership transfer or primary deposition).
// ErrMutationOutcomeUnknown wraps errors returned after a mutation has already
// been staged to the WAL so callers know non-idempotent operations must not be
// blindly retried.
var (
	ErrFenced                 = errors.New("statestore/engine: shard fenced")
	ErrMutationOutcomeUnknown = errors.New("statestore/engine: mutation outcome unknown")
	ErrAuxSpillNotConfigured  = errors.New("statestore/engine: aux spill store not configured")
	ErrSuffixAlreadyApplied   = errors.New("statestore/engine: truncation anchor already applied to memory")
	ErrNeedCatchup            = errors.New("statestore/engine: cold state exceeds rollback LSN; full catchup required")
)

// ReplicationHook is invoked by primary mutations after staging the record to
// the WAL and releasing sprig/aux locks, and before returning to the caller.
// Returning an error (such as ErrFenced) surfaces that error to the caller.
type ReplicationHook interface {
	OnMutation(ctx context.Context, rec wal.Record) error
}

// LocalSyncReplicationHook is an optional extension of ReplicationHook allowing
// a replicator to overlap follower replication with the primary's local WAL
// Fdatasync while guaranteeing committedLSN never advances before waitLocal
// succeeds.
type LocalSyncReplicationHook interface {
	ReplicationHook
	OnMutationWithLocalSync(ctx context.Context, rec wal.Record, waitLocal func() error) error
}

// MutationObserver observes staged primary WAL records after sprig/aux locks
// are released. waitWAL blocks until the local WAL record is durable on disk.
type MutationObserver func(rec wal.Record, waitWAL func() error) error

// ReadCommitWaiter blocks a reader until lsn is committed on the shard or ctx
// is cancelled (or the shard is fenced).
type ReadCommitWaiter func(ctx context.Context, lsn uint64) error

// ReclaimWithLSNFunc is invoked when a run's off-heap hot slab chunks are
// detached on Delete or Migrate overwrite, carrying the mutation's WAL LSN so
// callers can defer invoking release() until committedLSN >= walLSN.
type ReclaimWithLSNFunc func(runID ulid.ULID, gen uint32, walLSN uint64, release func())

// WithSharedWAL attaches the Engine to a node-wide shared WAL coordinator
// instead of opening a private WAL. Engine registers its shardID on startup,
// reports checkpoints to coord during ReclaimWAL, passes forceSync=true when
// coord marks the shard as auto-sync, and never closes the shared WAL on
// Engine.Close().
func WithSharedWAL(coord *wal.NodeWALCoordinator) Option {
	return func(c *engineConfig) { c.walCoord = coord }
}

// WithReplicationHook installs a ReplicationHook invoked after primary WAL
// staging and sprig lock release.
func WithReplicationHook(hook ReplicationHook) Option {
	return func(c *engineConfig) { c.repHook = hook }
}

// WithMutationObserver installs a MutationObserver invoked after primary WAL
// staging and sprig lock release.
func WithMutationObserver(fn MutationObserver) Option {
	return func(c *engineConfig) { c.mutObserver = fn }
}

// WithReadCommitWaiter installs a waiter invoked by concurrent readers when a
// run's latest staged LSN exceeds the engine's committedLSN.
func WithReadCommitWaiter(fn ReadCommitWaiter) Option {
	return func(c *engineConfig) { c.readCommitWaiter = fn }
}

// WithReclaimHookWithLSN installs a deferred slab reclamation hook that
// receives the Delete/Migrate WAL LSN alongside the release callback.
func WithReclaimHookWithLSN(fn ReclaimWithLSNFunc) Option {
	return func(c *engineConfig) { c.reclaimHookWithLSN = fn }
}

// WithCommitTracking enables persistent commit tracking before disk recovery
// and background maintenance start. When enabled on Engine.New, committedLSN
// initializes conservatively to max(0, ckpt-1) so un-checkpointed WAL tail is
// never treated as committed or flushed to cold/aux until committed.
func WithCommitTracking(enabled bool) Option {
	return func(c *engineConfig) { c.commitTracking = enabled }
}

// WithStartFenced initializes the engine in the fenced state before disk
// recovery and before starting maintenanceLoop/tombFlushLoop so background
// persistence cannot touch disk until explicitly unfenced.
func WithStartFenced(enabled bool) Option {
	return func(c *engineConfig) { c.startFenced = enabled }
}

// SetReplicationHook replaces the engine's ReplicationHook at runtime (for
// example when promoting a follower to primary or demoting a primary).
func (e *Engine) SetReplicationHook(hook ReplicationHook) {
	e.hookMu.Lock()
	e.repHook = hook
	e.refreshCommitTrackingLocked()
	e.hookMu.Unlock()
}

// SetMutationObserver replaces the engine's MutationObserver at runtime.
func (e *Engine) SetMutationObserver(fn MutationObserver) {
	e.hookMu.Lock()
	e.mutObserver = fn
	e.refreshCommitTrackingLocked()
	e.hookMu.Unlock()
}

// SetReadCommitWaiter replaces the engine's ReadCommitWaiter at runtime.
func (e *Engine) SetReadCommitWaiter(fn ReadCommitWaiter) {
	e.hookMu.Lock()
	e.readCommitWaiter = fn
	e.refreshCommitTrackingLocked()
	e.hookMu.Unlock()
}

// EnableCommitTracking explicitly enables or disables persistent commit
// tracking (which clamps cold/aux flushes to CommittedLSN and rejects reads
// while fenced until unfenced or commit tracking is disabled).
func (e *Engine) EnableCommitTracking(enabled bool) {
	e.commitTrackingEnabled.Store(enabled)
}

func (e *Engine) refreshCommitTrackingLocked() {
	enabled := e.repHook != nil || e.mutObserver != nil || e.readCommitWaiter != nil
	e.commitWaitEnabled.Store(enabled)
	if enabled {
		e.commitTrackingEnabled.Store(true)
	}
}

func (e *Engine) getHooks() (ReplicationHook, MutationObserver) {
	if !e.commitWaitEnabled.Load() {
		return nil, nil
	}
	e.hookMu.RLock()
	h, obs := e.repHook, e.mutObserver
	e.hookMu.RUnlock()
	return h, obs
}

func (e *Engine) getReadCommitWaiter() ReadCommitWaiter {
	e.hookMu.RLock()
	fn := e.readCommitWaiter
	e.hookMu.RUnlock()
	return fn
}

// Term returns the shard's current replication term stamped onto primary WAL
// records.
func (e *Engine) Term() uint64 {
	return e.term.Load()
}

// SetTerm sets the shard's current replication term stamped onto subsequent
// primary WAL records.
func (e *Engine) SetTerm(term uint64) {
	e.term.Store(term)
}

// IsFenced reports whether the engine is currently fenced against primary
// mutations.
func (e *Engine) IsFenced() bool {
	return e.fenced.Load()
}

// NeedsCatchup reports whether the engine discarded incomplete cold snapshot
// state (for example after an aborted or crash-interrupted install) and
// requires a full catchup before serving or being elected primary.
func (e *Engine) NeedsCatchup() bool {
	return e.needsCatchup.Load()
}

// ClearNeedsCatchup clears the catchup-required flag.
func (e *Engine) ClearNeedsCatchup() {
	e.needsCatchup.Store(false)
}

// AppliedLSN returns the highest WAL LSN applied to in-memory engine state.
func (e *Engine) AppliedLSN() uint64 {
	return e.appliedLSN.Load()
}

func advanceAtomicMax(dst *atomic.Uint64, v uint64) {
	for {
		cur := dst.Load()
		if v <= cur {
			return
		}
		if dst.CompareAndSwap(cur, v) {
			return
		}
	}
}

func (e *Engine) advanceAppliedLSN(lsn uint64) {
	advanceAtomicMax(&e.appliedLSN, lsn)
}

// CommittedLSN returns the highest WAL LSN confirmed committed on this shard.
func (e *Engine) CommittedLSN() uint64 {
	return e.committedLSN.Load()
}

// SetCommittedLSN monotonically advances the engine's committed LSN watermark
// and wakes any readers waiting for in-flight mutations at or below lsn to
// commit.
func (e *Engine) SetCommittedLSN(lsn uint64) {
	e.advanceCommittedLSN(lsn)
}

func (e *Engine) advanceCommittedLSN(lsn uint64) {
	for {
		cur := e.committedLSN.Load()
		if lsn <= cur {
			return
		}
		if e.committedLSN.CompareAndSwap(cur, lsn) {
			if e.wal != nil {
				e.wal.RecordCommittedLSN(e.shardID, lsn)
			}
			e.broadcastCommitWaiters()
			return
		}
	}
}

// persistCommitPointForExternalWrite ensures commitPoint is durably persisted
// in wal.ckpt before any state with LSN <= commitPoint is materialized outside
// the WAL (cold blocks, cold tombstones, or auxSpill segments) when commit
// tracking is enabled. When wal.ckpt already durably records >= commitPoint,
// WAL.PersistCommittedLSN is a zero-I/O no-op.
func (e *Engine) persistCommitPointForExternalWrite(commitPoint uint64) error {
	if e.wal == nil || !e.commitTrackingEnabled.Load() || commitPoint == 0 {
		return nil
	}
	return e.wal.PersistCommittedLSN(e.shardID, commitPoint)
}

func (e *Engine) persistCommittedBeforeAuxWrite(maxEntryLSN, commitPoint uint64) error {
	if e.wal == nil || !e.commitTrackingEnabled.Load() {
		return nil
	}
	if maxEntryLSN > e.shardDurableLSN() {
		if err := e.wal.Flush(); err != nil {
			return err
		}
	}
	persistLSN := min(commitPoint, e.shardDurableLSN())
	return e.persistCommitPointForExternalWrite(persistLSN)
}

func (e *Engine) broadcastCommitWaiters() {
	e.commitWaitMu.Lock()
	if e.commitWaitCh != nil {
		close(e.commitWaitCh)
		e.commitWaitCh = nil
	}
	e.commitWaitMu.Unlock()

	e.pendingClaimReleaseMu.Lock()
	if e.claimReleaseWaitCh != nil {
		close(e.claimReleaseWaitCh)
		e.claimReleaseWaitCh = nil
	}
	e.pendingClaimReleaseMu.Unlock()
}

func (e *Engine) waitCommittedLSN(ctx context.Context, lsn uint64) error {
	if lsn == 0 || e.committedLSN.Load() >= lsn {
		return nil
	}
	if fn := e.getReadCommitWaiter(); fn != nil {
		return fn(ctx, lsn)
	}
	for {
		if e.committedLSN.Load() >= lsn {
			return nil
		}
		if e.closed.Load() {
			return ErrEngineClosed
		}
		if e.fenced.Load() {
			return ErrFenced
		}
		e.commitWaitMu.Lock()
		if e.committedLSN.Load() >= lsn {
			e.commitWaitMu.Unlock()
			return nil
		}
		if e.closed.Load() {
			e.commitWaitMu.Unlock()
			return ErrEngineClosed
		}
		if e.fenced.Load() {
			e.commitWaitMu.Unlock()
			return ErrFenced
		}
		if e.commitWaitCh == nil {
			e.commitWaitCh = make(chan struct{})
		}
		ch := e.commitWaitCh
		e.commitWaitMu.Unlock()

		if ctx != nil {
			select {
			case <-ch:
			case <-ctx.Done():
				return ctx.Err()
			}
		} else {
			<-ch
		}
	}
}

// waitSlotCommitted checks whether slot has an uncommitted in-flight mutation
// (InFlightLSN > committedLSN) or whether commit-tracked reads are fenced.
// When waiting, it releases both sp.mu and lifecycleMu across the wait,
// re-acquires lifecycleMu, and returns waited=true so the caller retries its
// lookup loop cleanly.
func (e *Engine) waitSlotCommitted(ctx context.Context, hint uint32, sp *indexSprig, slot uint32, found bool) (bool, error) {
	if e.commitTrackingEnabled.Load() && e.fenced.Load() {
		sp.mu.RUnlock()
		return false, ErrFenced
	}
	if !found || (!e.commitWaitEnabled.Load() && !e.commitTrackingEnabled.Load()) {
		return false, nil
	}
	inFlight := sp.syncMeta[slot].InFlightLSN
	if inFlight <= e.committedLSN.Load() {
		return false, nil
	}
	sp.mu.RUnlock()
	e.lifecycleMu.RUnlock(hint)
	err := e.waitCommittedLSN(ctx, inFlight)
	e.lifecycleMu.RLock(hint)
	if err != nil {
		return true, err
	}
	if e.closed.Load() {
		return true, ErrEngineClosed
	}
	return true, nil
}

// waitMutSlotCommitted checks whether a write-locked slot has an uncommitted
// in-flight mutation (InFlightLSN > committedLSN) or whether commit-tracked
// operations are fenced before returning an idempotent or duplicate response
// against DRAM/cold state. When waiting, it releases sp.mu and lifecycleMu
// across waitCommittedLSN, re-acquires lifecycleMu, checks closed/fenced, and
// returns waited=true so the caller retries its lookup loop cleanly.
func (e *Engine) waitMutSlotCommitted(ctx context.Context, rc *replayCtx, hint uint32, sp *indexSprig, slot uint32) (bool, error) {
	if rc != nil {
		return false, nil
	}
	if e.commitTrackingEnabled.Load() && e.fenced.Load() {
		sp.mu.Unlock()
		return false, ErrFenced
	}
	if !e.commitWaitEnabled.Load() && !e.commitTrackingEnabled.Load() {
		return false, nil
	}
	inFlight := sp.syncMeta[slot].InFlightLSN
	if inFlight <= e.committedLSN.Load() {
		return false, nil
	}
	sp.mu.Unlock()
	e.lifecycleMu.RUnlock(hint)
	err := e.waitCommittedLSN(ctx, inFlight)
	e.lifecycleMu.RLock(hint)
	if err != nil {
		return true, err
	}
	if e.closed.Load() {
		return true, ErrEngineClosed
	}
	if e.fenced.Load() {
		return true, ErrFenced
	}
	return true, nil
}

// shardDurableLSN returns this shard's durable WAL LSN (per-shard when using
// a shared per-shard WAL, or global DurableLSN otherwise).
func (e *Engine) shardDurableLSN() uint64 {
	if e.wal == nil {
		return 0
	}
	if e.wal.PerShardLSN() {
		return e.wal.ShardDurableLSN(e.shardID)
	}
	return e.wal.DurableLSN()
}

// coldTombstoneEligibleLSN computes the maximum committed, WAL-durable, and
// applied LSN eligible to be persisted to cold tombstones once its commit point
// is durably recorded in wal.ckpt.
func (e *Engine) coldTombstoneEligibleLSN() uint64 {
	if e.wal == nil {
		return 0
	}
	dur := e.shardDurableLSN()
	if applied := e.appliedLSN.Load(); applied < dur {
		dur = applied
	}
	if e.commitWaitEnabled.Load() || e.commitTrackingEnabled.Load() || e.fenced.Load() {
		committed := e.committedLSN.Load()
		if committed < dur {
			dur = committed
		}
	}
	if pMin := e.pendingMinLSN.Load(); pMin > 0 {
		if capLSN := pMin - 1; capLSN < dur {
			dur = capLSN
		}
	}
	return dur
}

// coldTombstoneDurableLSN computes the maximum WAL LSN whose cold tombstones
// may be flushed to cold blocks. When commit tracking is enabled it is also
// clamped to the durably persisted WAL commit point so internal cold block
// seals or Close never flush tombstones above wal.ckpt.
func (e *Engine) coldTombstoneDurableLSN() uint64 {
	dur := e.coldTombstoneEligibleLSN()
	if e.wal != nil && e.commitTrackingEnabled.Load() {
		if persisted := e.wal.PersistedCommittedLSN(e.shardID); persisted < dur {
			dur = persisted
		}
	}
	return dur
}

// WALState returns the shard's current (term, durableLSN, stagedLSN, prefixHash).
func (e *Engine) WALState() (term, durableLSN, stagedLSN, prefixHash uint64) {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return e.term.Load(), 0, 0, 0
	}
	return e.walStateUnlocked()
}

func (e *Engine) walStateUnlocked() (term, durableLSN, stagedLSN, prefixHash uint64) {
	term = e.term.Load()
	if e.wal == nil {
		return term, 0, 0, 0
	}
	st, ok := e.wal.ShardState(e.shardID)
	if ok && st.LastTerm > term {
		term = st.LastTerm
	}
	stagedLSN = e.wal.ShardStagedLSN(e.shardID)
	return term, st.DurableLSN, stagedLSN, st.PrefixHash
}

// Fence atomically fences the shard against all new primary mutations, waits
// for all in-flight staging critical sections to complete, flushes any staged
// WAL records to disk, and returns the shard's durable (term, lastLSN,
// prefixHash). Fence does NOT acquire lifecycleMu.LockAll so it can be called
// safely even while a primary mutation is blocked inside a ReplicationHook.
func (e *Engine) Fence() (term, lastLSN, prefixHash uint64, err error) {
	if e.closed.Load() {
		return 0, 0, 0, ErrEngineClosed
	}
	e.fenced.Store(true)
	e.broadcastCommitWaiters()
	e.notifySnapshotPauseChanged()

	// Drain every in-flight stageWAL critical section so no further records can
	// be staged into the WAL after Fence proceeds.
	e.stageMu.LockAll()
	e.stageMu.UnlockAll()

	// Drain every in-flight sprig mutation lock one-by-one (covering WAL-less
	// paths and ensuring all in-memory writes preceding Fence are visible).
	if spPtr := e.index.sprigs.Load(); spPtr != nil {
		sprigs := *spPtr
		for i := range sprigs {
			sprigs[i].mu.Lock()
			sprigs[i].mu.Unlock() //nolint:staticcheck // intentional barrier to drain in-flight sprig mutations
		}
	}

	if e.wal != nil {
		if err := e.wal.Flush(); err != nil {
			t, d, _, ph := e.walStateUnlocked()
			return t, d, ph, err
		}
	}
	t, d, _, ph := e.walStateUnlocked()
	return t, d, ph, nil
}

// Unfence sets the shard's replication term to newTerm and clears the fenced
// flag so primary mutations may resume.
func (e *Engine) Unfence(newTerm uint64) {
	e.unfenceMu.Lock()
	defer e.unfenceMu.Unlock()
	e.replicaOnly.Store(false)
	e.term.Store(newTerm)
	e.fenced.Store(false)
	e.broadcastCommitWaiters()
}

// UnfenceFollower clears the fenced flag for a follower.  background work
// starts again, but stageWAL refuses client writes until the next Unfence.
// it does nothing when the engine is not fenced, so a late call can not stop
// client writes on a primary that Unfence opened first.
func (e *Engine) UnfenceFollower(newTerm uint64) {
	e.unfenceMu.Lock()
	defer e.unfenceMu.Unlock()
	if !e.fenced.Load() {
		return
	}
	e.replicaOnly.Store(true)
	e.term.Store(newTerm)
	e.fenced.Store(false)
	e.broadcastCommitWaiters()
}

// --- Thread-safe replay / follower apply context ---

type replayCtx struct {
	nowMS         int64
	lsn           uint64
	gen           uint32
	idemExpMS     int64
	skipTombFlush bool
	holdLifecycle bool
}

type replayCtxKey struct{}

func withReplayCtx(ctx context.Context, rc *replayCtx) context.Context {
	return context.WithValue(ctx, replayCtxKey{}, rc)
}

func (e *Engine) getReplayCtx(ctx context.Context) *replayCtx {
	if e.replayActive.Load() == 0 || ctx == nil {
		return nil
	}
	rc, _ := ctx.Value(replayCtxKey{}).(*replayCtx)
	return rc
}

func (e *Engine) nowMSFor(rc *replayCtx) int64 {
	if rc != nil {
		return rc.nowMS
	}
	return e.clock.NowMS()
}

type stagedWAL struct {
	sa  wal.StagedAppend
	rec wal.Record
}

func (sw stagedWAL) LSN() uint64 {
	return sw.sa.LSN
}

// stageWAL validates fencing and stages a logical mutation record into the WAL
// without blocking on disk Fdatasync. During replay / ApplyReplicated (rc !=
// nil) it returns rc.lsn without writing to WAL.
func (e *Engine) stageWAL(rc *replayCtx, runID ulid.ULID, recType wal.RecordType, payload []byte) (stagedWAL, error) {
	if rc != nil {
		return stagedWAL{sa: wal.StagedAppend{LSN: rc.lsn}}, nil
	}
	hint := uint32(e.index.SprigFor(runID))
	e.stageMu.RLock(hint)
	// read fenced before replicaOnly.  UnfenceFollower sets replicaOnly before
	// it clears fenced, so a client write can not stage on a follower.
	if e.fenced.Load() || e.replicaOnly.Load() {
		e.stageMu.RUnlock(hint)
		return stagedWAL{}, ErrFenced
	}
	if e.wal == nil {
		e.stageMu.RUnlock(hint)
		return stagedWAL{}, nil
	}
	forceSync := e.walCoord != nil && e.walCoord.IsAutoSync(e.shardID)
	rec := wal.Record{
		Type:    recType,
		ShardID: e.shardID,
		Term:    e.term.Load(),
		Payload: payload,
	}
	sa, err := e.wal.AppendStagedSync(rec, forceSync)
	e.stageMu.RUnlock(hint)
	if err != nil {
		return stagedWAL{}, err
	}
	sw := stagedWAL{sa: sa}
	if e.commitWaitEnabled.Load() {
		rec.LSN = sa.LSN
		rec.Term = sa.Term
		rec.PrefixHash = sa.PrefixHash
		sw.rec = rec
	}
	return sw, nil
}

// finishWAL runs any installed MutationObserver or ReplicationHook and waits
// for local WAL durability after all sprig/aux locks have been released.
// Any error returned here wraps ErrMutationOutcomeUnknown because the mutation
// has already been staged to the WAL and may already be durable or replicated.
func (e *Engine) finishWAL(ctx context.Context, rc *replayCtx, sw stagedWAL) error {
	if rc != nil || e.wal == nil || sw.sa.LSN == 0 {
		return nil
	}
	// Primary mutations update in-memory state before releasing sprig/aux locks
	// and entering finishWAL, so this LSN is already applied locally even if
	// caller ctx cancels before quorum confirmation (committedLSN still caps
	// checkpoints while commit tracking is enabled).
	e.advanceAppliedLSN(sw.sa.LSN)
	wrapAmbiguous := func(err error) error {
		if err == nil {
			return nil
		}
		if errors.Is(err, ErrMutationOutcomeUnknown) {
			return err
		}
		return fmt.Errorf("%w: %w", ErrMutationOutcomeUnknown, err)
	}
	if e.fenced.Load() {
		return wrapAmbiguous(ErrFenced)
	}
	hook, obs := e.getHooks()
	if obs != nil {
		if err := obs(sw.rec, func() error {
			return e.wal.WaitDurable(sw.sa)
		}); err != nil {
			return wrapAmbiguous(err)
		}
		return nil
	}
	if hook != nil {
		if lsh, ok := hook.(LocalSyncReplicationHook); ok {
			if err := lsh.OnMutationWithLocalSync(ctx, sw.rec, func() error {
				return e.wal.WaitDurable(sw.sa)
			}); err != nil {
				return wrapAmbiguous(err)
			}
			return nil
		}
		if err := e.wal.WaitDurable(sw.sa); err != nil {
			return wrapAmbiguous(err)
		}
		if err := hook.OnMutation(ctx, sw.rec); err != nil {
			return wrapAmbiguous(err)
		}
		return nil
	}
	// Fail closed when commit tracking is enabled without an active replication
	// hook or observer (for example after SetReplicationHook(nil) during
	// demotion or planned leadership transfer) so a write never commits locally
	// without quorum replication.
	if e.commitTrackingEnabled.Load() {
		return wrapAmbiguous(ErrFenced)
	}
	if err := e.wal.WaitDurable(sw.sa); err != nil {
		return wrapAmbiguous(err)
	}
	if e.fenced.Load() || e.commitTrackingEnabled.Load() {
		return wrapAmbiguous(ErrFenced)
	}
	e.advanceCommittedLSN(sw.sa.LSN)
	return nil
}

// --- Recent deleted tombstones ring ---

const (
	maxRecentDeletedTombstones = 16384
	recentDeleteMaxAgeMS       = int64(10 * 60 * 1000) // 10 minutes
)

// DeletedTombstoneInfo captures the global TTL key metadata of a recently
// deleted record so a newly promoted primary can re-emit global tombstones for
// recent deletes without requiring an additional WAL record type.
type DeletedTombstoneInfo struct {
	RunID          ulid.ULID
	GlobalKey      statestore.GlobalKeyRef
	PrevGlobalKeys []statestore.GlobalKeyRef
	ExpiresAtMS    int64
	DeletedAtMS    int64
}

func (e *Engine) recordRecentDeletedTombstone(info DeletedTombstoneInfo) {
	e.recentDelMu.Lock()
	defer e.recentDelMu.Unlock()

	cutoff := info.DeletedAtMS - recentDeleteMaxAgeMS
	if len(e.recentDeletes) >= maxRecentDeletedTombstones {
		// Drop expired entries first; if still full, drop oldest quarter.
		kept := e.recentDeletes[:0]
		for _, item := range e.recentDeletes {
			if item.DeletedAtMS >= cutoff {
				kept = append(kept, item)
			}
		}
		if len(kept) >= maxRecentDeletedTombstones {
			drop := len(kept) / 4
			if drop < 1 {
				drop = 1
			}
			n := copy(kept, kept[drop:])
			kept = kept[:n]
		}
		e.recentDeletes = kept
	}
	e.recentDeletes = append(e.recentDeletes, info)
}

// ScanRecentDeletedTombstones returns all recorded run deletions with
// DeletedAtMS >= since.UnixMilli().
func (e *Engine) ScanRecentDeletedTombstones(since time.Time) []DeletedTombstoneInfo {
	sinceMS := since.UnixMilli()
	e.recentDelMu.Lock()
	defer e.recentDelMu.Unlock()
	if len(e.recentDeletes) == 0 {
		return nil
	}
	var out []DeletedTombstoneInfo
	for _, item := range e.recentDeletes {
		if item.DeletedAtMS >= sinceMS {
			out = append(out, item)
		}
	}
	return out
}

// --- Thread-safe Follower ApplyReplicated & Shared WAL Record Applier ---

func cloneEngineWALRecord(rec wal.Record) wal.Record {
	if len(rec.Payload) == 0 {
		rec.Payload = nil
		return rec
	}
	cp := make([]byte, len(rec.Payload))
	copy(cp, rec.Payload)
	rec.Payload = cp
	return rec
}

// ApplyReplicated durably appends replicated WAL records for this shard and
// applies each logical mutation to in-memory state in strict order. Calls are
// serialized under e.applyMu while remaining safe under -race with concurrent
// reads and background maintenance.
func (e *Engine) ApplyReplicated(recs []wal.Record) error {
	if len(recs) == 0 {
		return nil
	}
	return e.ApplyReplicatedWithCommit(recs, math.MaxUint64)
}

// ApplyReplicatedWithCommit durably appends and Fdatasyncs all records in recs
// into the local WAL, queues them into the ordered pendingReplicated buffer,
// and drains only committed records (rec.LSN <= leaderCommittedLSN or
// RecShardReset) into in-memory engine state. Calling with empty recs drains
// any previously queued pendingReplicated records whose LSN <= leaderCommittedLSN.
func (e *Engine) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {
	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if e.snapshotInstalling.Load() {
		return ErrFenced
	}
	if len(recs) > 0 {
		if err := e.validateReplicatedPayloads(recs); err != nil {
			return err
		}
	}

	hasEligiblePending := len(e.pendingReplicated) > 0 &&
		(e.pendingReplicated[0].Type == wal.RecShardReset || e.pendingReplicated[0].LSN <= leaderCommittedLSN)
	if len(recs) == 0 && !hasEligiblePending {
		if len(e.pendingReplicated) == 0 || e.pendingReplicated[0].Type != wal.RecShardReset {
			if preCommit := min(leaderCommittedLSN, e.appliedLSN.Load()); preCommit > e.committedLSN.Load() {
				e.advanceCommittedLSN(preCommit)
			}
			if e.hasCommittedClaimReleases() {
				return e.applyCommittedClaimReleases()
			}
		}
		return nil
	}

	// Collect records that will be applied to in-memory state during this call
	// so concurrent cold flushes skip only those specific runs while WAL
	// checkpoints remain capped at appliedLSN.
	var toApplyPreview []wal.Record
	for _, rec := range e.pendingReplicated {
		if rec.Type != wal.RecShardReset && rec.LSN > leaderCommittedLSN {
			break
		}
		toApplyPreview = append(toApplyPreview, rec)
	}
	for _, rec := range recs {
		if rec.ShardID != e.shardID {
			continue
		}
		if rec.Type == wal.RecShardReset || rec.LSN <= leaderCommittedLSN {
			toApplyPreview = append(toApplyPreview, rec)
		}
	}
	if len(toApplyPreview) > 0 {
		e.beginApplyingBatch(toApplyPreview)
		defer e.finishApplyingBatch()
	}

	// Step 1: Persist replicated records to the local WAL (validating LSN
	// monotonicity, term floor, and per-shard PrefixHash chain) under
	// lifecycleMu.RLock(0), then release lifecycleMu BEFORE applying each
	// committed record so inner Engine methods never nest RLock calls.
	if len(recs) > 0 {
		e.lifecycleMu.RLock(0)
		if e.closed.Load() {
			e.lifecycleMu.RUnlock(0)
			return ErrEngineClosed
		}
		if e.snapshotInstalling.Load() {
			e.lifecycleMu.RUnlock(0)
			return ErrFenced
		}
		var walErr error
		if e.wal != nil {
			walErr = e.validateReplicatedWALChainLocked(recs)
			if walErr == nil {
				walErr = e.appendReplicatedToWALLocked(recs)
			}
		}
		if walErr == nil {
			// Step 2: Queue durably persisted records in strict order and
			// publish pendingMinLSN BEFORE releasing lifecycleMu so a
			// concurrent AppendTermBarrier under lifecycleMu.LockAll always
			// observes the pending floor.
			for _, rec := range recs {
				if rec.ShardID != e.shardID {
					continue
				}
				if rec.Type == wal.RecShardReset {
					e.trimPendingAfterLocked(rec.LSN)
				}
				e.pendingReplicated = append(e.pendingReplicated, cloneEngineWALRecord(rec))
			}
			e.syncPendingMinLSNLocked()
		}
		e.lifecycleMu.RUnlock(0)
		if walErr != nil {
			return walErr
		}
	}

	// Step 3: Drain from the front of pendingReplicated only committed records.
	return e.drainPendingReplicatedLocked(leaderCommittedLSN)
}

// FlushPendingReplicated drains all remaining durably replicated records in
// pendingReplicated into in-memory engine state, advancing appliedLSN and
// committedLSN. Called before promoting a follower to primary so its entire
// durable WAL prefix is reflected in memory before appending RecTermBarrier.
func (e *Engine) FlushPendingReplicated() error {
	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if e.snapshotInstalling.Load() {
		return ErrFenced
	}
	if len(e.pendingReplicated) > 0 {
		e.beginApplyingBatch(e.pendingReplicated)
		err := e.drainPendingReplicatedLocked(math.MaxUint64)
		e.finishApplyingBatch()
		if err != nil {
			return err
		}
	}
	if durLSN := e.shardDurableLSN(); durLSN > 0 {
		e.advanceAppliedLSN(durLSN)
	}
	return e.applyCommittedClaimReleases()
}

// TruncateUnappliedSuffix appends a durable RecShardTruncate(shardID,
// anchorTerm, anchorLSN, anchorHash) to the local WAL and drops the
// pendingReplicated records above anchorLSN.  pending records at or below
// anchorLSN stay queued until the primary's committed LSN covers them, because
// the anchor is a common record and not a commit point.  it returns
// ErrSuffixAlreadyApplied when anchorLSN < AppliedLSN(), so the caller can use
// TruncateWAL and RebuildFromWAL.
func (e *Engine) TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash uint64) error {
	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if anchorLSN < e.appliedLSN.Load() {
		return ErrSuffixAlreadyApplied
	}

	e.lifecycleMu.RLock(0)
	if e.closed.Load() {
		e.lifecycleMu.RUnlock(0)
		return ErrEngineClosed
	}
	if e.wal != nil {
		if e.walCoord != nil {
			var maxCkpt uint64
			if anchorLSN > 0 && anchorLSN < math.MaxUint64 {
				maxCkpt = anchorLSN + 1
			} else if anchorLSN == math.MaxUint64 {
				maxCkpt = math.MaxUint64
			}
			e.walCoord.ClampShardCheckpoint(e.shardID, maxCkpt)
		}
		if err := e.wal.AppendShardTruncate(e.shardID, anchorTerm, anchorLSN, anchorHash); err != nil {
			e.lifecycleMu.RUnlock(0)
			return err
		}
	}
	e.term.Store(anchorTerm)
	e.lifecycleMu.RUnlock(0)

	e.trimPendingAfterLocked(anchorLSN)
	return nil
}

// TruncateWAL durably appends a RecShardTruncate record for this shard,
// discarding any earlier WAL records with LSN > targetLSN while preserving all
// earlier records <= targetLSN and resetting the shard's WAL tip to
// (targetTerm, targetLSN, targetHash). Callers rolling back already-applied
// in-memory state invoke TruncateWAL first and RebuildFromWAL(targetLSN)
// second so any crash between the two recovers cleanly to targetLSN.
func (e *Engine) TruncateWAL(targetTerm, targetLSN, targetHash uint64) error {
	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if e.wal != nil {
		if e.walCoord != nil {
			var maxCkpt uint64
			if targetLSN > 0 && targetLSN < math.MaxUint64 {
				maxCkpt = targetLSN + 1
			} else if targetLSN == math.MaxUint64 {
				maxCkpt = math.MaxUint64
			}
			e.walCoord.ClampShardCheckpoint(e.shardID, maxCkpt)
		}
		if err := e.wal.AppendShardTruncate(e.shardID, targetTerm, targetLSN, targetHash); err != nil {
			return err
		}
	}
	e.term.Store(targetTerm)
	e.trimPendingAfterLocked(targetLSN)
	return nil
}

// flushSnapshotAuxLocked mirrors all unexpired hot idempotency entries and
// finalization claims <= snapLSN into e.auxSpill. Caller must hold
// e.lifecycleMu.RLock.
func (e *Engine) flushSnapshotAuxLocked(snapLSN uint64) error {
	if e.auxSpill == nil {
		return nil
	}
	nowMS := e.sweepCutoffMS()
	idems := e.idem.collectSnapshotIdemEntries(snapLSN, nowMS)
	claims := e.claims.collectSnapshotClaimEntries(snapLSN, nowMS)
	if len(idems) == 0 && len(claims) == 0 && !e.hasPendingClaimReleaseOverrides() {
		return nil
	}
	e.auxSpillMu.Lock()
	err := e.drainPendingClaimReleaseOverridesLocked()
	if err == nil && len(idems) > 0 {
		err = e.auxSpill.SpillIdem(idems)
	}
	if err == nil && len(claims) > 0 {
		err = e.mirrorSnapshotClaimsLocked(claims)
	}
	e.auxSpillMu.Unlock()
	if err != nil {
		return err
	}
	if snapLSN > 0 && (len(idems) > 0 || len(claims) > 0) {
		advanceAtomicMax(&e.auxSpillMaxLSN, snapLSN)
	}
	return nil
}

func (e *Engine) syncPendingMinLSNLocked() {
	if len(e.pendingReplicated) == 0 {
		e.pendingMinLSN.Store(0)
		return
	}
	minLSN := e.pendingReplicated[0].LSN
	if minLSN == 0 {
		// Sentinel 1 maps minLSN-1 == 0 when a zero-LSN record sits at front.
		minLSN = 1
	}
	e.pendingMinLSN.Store(minLSN)
}

func (e *Engine) trimPendingAfterLocked(anchorLSN uint64) {
	if len(e.pendingReplicated) == 0 {
		e.pendingMinLSN.Store(0)
		return
	}
	kept := e.pendingReplicated[:0]
	for _, rec := range e.pendingReplicated {
		if rec.LSN <= anchorLSN {
			kept = append(kept, rec)
		}
	}
	for i := len(kept); i < len(e.pendingReplicated); i++ {
		e.pendingReplicated[i] = wal.Record{}
	}
	if len(kept) == 0 {
		e.pendingReplicated = nil
	} else {
		e.pendingReplicated = kept
	}
	e.syncPendingMinLSNLocked()
}

func (e *Engine) drainPendingReplicatedLocked(leaderCommittedLSN uint64) error {
	if e.snapshotInstalling.Load() {
		return ErrFenced
	}
	// Materialize any claim ops parked during WAL recovery whose LSNs are now
	// covered by leaderCommittedLSN before applying newer replicated records.
	if len(e.pendingReplicated) == 0 || e.pendingReplicated[0].Type != wal.RecShardReset {
		if preCommit := min(leaderCommittedLSN, e.appliedLSN.Load()); preCommit > e.committedLSN.Load() {
			e.advanceCommittedLSN(preCommit)
		}
		if e.hasCommittedClaimReleases() {
			if err := e.applyCommittedClaimReleases(); err != nil {
				return err
			}
		}
	}

	drainCount := 0
	for drainCount < len(e.pendingReplicated) {
		rec := e.pendingReplicated[drainCount]
		if rec.Type != wal.RecShardReset && rec.LSN > leaderCommittedLSN {
			break
		}
		drainCount++
	}
	if drainCount == 0 {
		return nil
	}

	e.replayActive.Add(1)
	defer e.replayActive.Add(-1)

	ctx := context.Background()
	applied := 0
	for applied < drainCount {
		rec := e.pendingReplicated[applied]
		if e.closed.Load() {
			e.consumePendingLocked(applied)
			return ErrEngineClosed
		}
		if e.snapshotInstalling.Load() {
			e.consumePendingLocked(applied)
			return ErrFenced
		}
		if err := e.applyWALRecord(ctx, rec, e.catchupColdFlushedLSN, nil, nil, false, false); err != nil {
			e.consumePendingLocked(applied)
			return err
		}
		if rec.Type == wal.RecShardReset {
			e.catchupColdFlushedLSN = nil
			e.catchupColdMaxFlushedLSN = 0
			e.term.Store(rec.Term)
			e.appliedLSN.Store(rec.LSN)
			e.committedLSN.Store(rec.LSN)
			e.broadcastCommitWaiters()
		} else {
			if e.catchupColdFlushedLSN != nil && rec.LSN > e.catchupColdMaxFlushedLSN {
				e.catchupColdFlushedLSN = nil
				e.catchupColdMaxFlushedLSN = 0
			}
			e.advanceAppliedLSN(rec.LSN)
			e.advanceCommittedLSN(rec.LSN)
		}
		applied++
		// a test runs background work here, between two records of one batch.
		sim.BuggifyYield("engine.apply.after_record")
	}
	e.consumePendingLocked(applied)
	return nil
}

func (e *Engine) consumePendingLocked(n int) {
	if n <= 0 {
		return
	}
	rem := len(e.pendingReplicated) - n
	if rem <= 0 {
		clear(e.pendingReplicated)
		e.pendingReplicated = nil
		e.pendingMinLSN.Store(0)
		return
	}
	copy(e.pendingReplicated, e.pendingReplicated[n:])
	for i := rem; i < len(e.pendingReplicated); i++ {
		e.pendingReplicated[i] = wal.Record{}
	}
	e.pendingReplicated = e.pendingReplicated[:rem]
	e.syncPendingMinLSNLocked()
}

func (e *Engine) validateReplicatedPayloads(recs []wal.Record) error {
	seenReset := false
	for _, rec := range recs {
		if rec.ShardID != e.shardID {
			continue
		}
		if seenReset {
			return fmt.Errorf("%w: trailing record after shard reset at lsn %d", wal.ErrInvalidRecord, rec.LSN)
		}
		if rec.Type == wal.RecShardReset {
			seenReset = true
			continue
		}
		if err := validateWALRecordPayload(rec); err != nil {
			return err
		}
	}
	return nil
}

func validateWALRecordPayload(rec wal.Record) error {
	switch rec.Type {
	case 0:
		return fmt.Errorf("%w: zero record type at lsn %d", wal.ErrInvalidRecord, rec.LSN)
	case wal.RecShardReset, wal.RecShardTruncate:
		return nil
	case wal.RecTermBarrier:
		_, err := wal.DecodeTermBarrier(rec.Payload)
		return err
	case wal.RecCheckpoint:
		_, _, err := decodeWALCheckpoint(rec.Payload)
		return err
	case wal.RecClaimFinalization:
		_, _, _, err := decodeWALClaimFinalization(rec.Payload)
		return err
	case wal.RecReleaseFinalization:
		_, _, err := decodeWALReleaseFinalization(rec.Payload)
		return err
	case wal.RecCreateRun:
		_, err := decodeWALCreateRun(rec.Payload)
		return err
	case wal.RecSaveStep:
		_, err := decodeWALSaveStep(rec.Payload)
		return err
	case wal.RecSavePending:
		_, err := decodeWALSavePending(rec.Payload)
		return err
	case wal.RecUpdateMeta:
		_, err := decodeWALUpdateMeta(rec.Payload)
		return err
	case wal.RecIncrementMetaSize:
		_, err := decodeWALIncrementMetaSize(rec.Payload)
		return err
	case wal.RecDeleteRun:
		_, err := decodeWALDeleteRun(rec.Payload)
		return err
	case wal.RecDeferOp:
		_, err := decodeWALSubRecordOp(rec.Payload)
		return err
	case wal.RecInboxOp:
		_, err := decodeWALMailboxOp(rec.Payload)
		return err
	case wal.RecMigrateRun:
		_, err := decodeWALMigrateRun(rec.Payload)
		return err
	default:
		return nil
	}
}

// validateReplicatedWALChainLocked pre-validates LSN monotonicity, term
// invariants, and the per-shard PrefixHash chain across recs before any record
// in the batch is staged into the local WAL, preventing partial-batch WAL
// appends from diverging from in-memory pendingReplicated state.
func (e *Engine) validateReplicatedWALChainLocked(recs []wal.Record) error {
	prevSt, _ := e.wal.ShardState(e.shardID)
	perShardLSN := e.wal.PerShardLSN()
	globalLSN := e.wal.StagedLSN()
	havePrev := e.wal.ShardStagedLSN(e.shardID) == prevSt.DurableLSN

	for _, rec := range recs {
		if rec.ShardID != e.shardID {
			continue
		}
		if rec.Type == wal.RecShardReset || rec.Type == wal.RecShardTruncate {
			prevSt = wal.ShardState{
				ShardID:    e.shardID,
				LastTerm:   rec.Term,
				DurableLSN: rec.LSN,
				PrefixHash: rec.PrefixHash,
			}
			havePrev = true
			continue
		}
		if !havePrev {
			continue
		}
		if rec.LSN > 0 {
			if perShardLSN {
				if rec.LSN <= prevSt.DurableLSN {
					return fmt.Errorf("%w: shard %d got %d, last %d", wal.ErrNonMonotonicLSN, rec.ShardID, rec.LSN, prevSt.DurableLSN)
				}
			} else if rec.LSN <= globalLSN {
				return fmt.Errorf("%w: got %d, last %d", wal.ErrNonMonotonicLSN, rec.LSN, globalLSN)
			}
		}
		if rec.Type == wal.RecTermBarrier {
			tb, err := wal.DecodeTermBarrier(rec.Payload)
			if err != nil {
				return err
			}
			if tb.Term != rec.Term || tb.Term <= prevSt.LastTerm || tb.PrevTerm != prevSt.LastTerm || tb.PrevLSN != prevSt.DurableLSN {
				return fmt.Errorf("%w: shard %d record term %d barrier %+v, shard last term %d last lsn %d",
					wal.ErrInvalidTermBarrier, rec.ShardID, rec.Term, tb, prevSt.LastTerm, prevSt.DurableLSN)
			}
		} else if rec.Term < prevSt.LastTerm {
			return fmt.Errorf("%w: shard %d term %d, last term %d", wal.ErrStaleTerm, rec.ShardID, rec.Term, prevSt.LastTerm)
		}
		if rec.LSN > 0 {
			expectedHash := wal.NextPrefixHash(prevSt.PrefixHash, rec.Term, rec.LSN, rec.Type, rec.Payload)
			if rec.PrefixHash != 0 && rec.PrefixHash != expectedHash {
				return fmt.Errorf("%w: shard %d lsn %d got 0x%x want 0x%x",
					wal.ErrPrefixHashMismatch, rec.ShardID, rec.LSN, rec.PrefixHash, expectedHash)
			}
			prevSt.DurableLSN = rec.LSN
			prevSt.PrefixHash = expectedHash
			if !perShardLSN {
				globalLSN = rec.LSN
			}
		} else {
			havePrev = false
		}
		if rec.Term > prevSt.LastTerm {
			prevSt.LastTerm = rec.Term
		}
	}
	return nil
}

func (e *Engine) appendReplicatedToWALLocked(recs []wal.Record) error {
	// Follower ApplyReplicated must always flush and Fdatasync before returning
	// regardless of WALDelay so follower acknowledgments reflect durable disk state.
	const forceSync = true
	var lastSA wal.StagedAppend
	hasStaged := false

	for _, rec := range recs {
		if rec.ShardID != e.shardID {
			continue
		}
		if rec.Type == wal.RecShardReset {
			if hasStaged {
				if err := e.wal.WaitDurable(lastSA); err != nil {
					return err
				}
				hasStaged = false
			}
			if e.walCoord != nil {
				var resetCkpt uint64
				if rec.LSN > 0 {
					resetCkpt = rec.LSN + 1
				}
				e.walCoord.ResetShardCheckpoint(e.shardID, resetCkpt)
			}
			if err := e.wal.AppendShardReset(rec.ShardID, rec.Term, rec.LSN, rec.PrefixHash); err != nil {
				return err
			}
			continue
		}
		sa, err := e.wal.AppendStagedSync(rec, forceSync)
		if err != nil {
			return err
		}
		lastSA = sa
		hasStaged = true
	}
	if hasStaged {
		return e.wal.WaitDurable(lastSA)
	}
	return nil
}

// applyWALRecord applies a single WAL record to in-memory engine state using an
// explicit stack-allocated replayCtx passed through ctx (never mutating shared
// replay fields on Engine). Used by startup recovery, RebuildFromWAL, and
// follower ApplyReplicated.
func (e *Engine) applyWALRecord(
	baseCtx context.Context,
	rec wal.Record,
	coldFlushedLSN map[ulid.ULID]uint64,
	releasedClaims map[claimReleaseKey]struct{},
	deletedInWAL map[ulid.ULID]struct{},
	skipTombFlush bool,
	holdLifecycle bool,
) error {
	if rec.ShardID != e.shardID {
		return nil
	}
	if rec.Type == wal.RecShardReset {
		e.term.Store(rec.Term)
		return nil
	}
	if rec.Term > e.term.Load() {
		e.term.Store(rec.Term)
	}

	restoreDeleteTombstones := func(dec decodedWALDeleteRun, lsn uint64) error {
		if !holdLifecycle {
			e.lifecycleMu.RLock(0)
			defer e.lifecycleMu.RUnlock(0)
			if e.closed.Load() {
				return ErrEngineClosed
			}
		}
		for _, tb := range dec.Tombs {
			if err := e.restoreDeleteTombstoneWithSpill(tb.Key, dec.ID, tb.ExpiresAtMS, lsn, dec.NowMS); err != nil {
				return err
			}
		}
		return nil
	}

	switch rec.Type {
	case wal.RecTermBarrier:
		tb, err := wal.DecodeTermBarrier(rec.Payload)
		if err != nil {
			return err
		}
		if tb.Term > e.term.Load() {
			e.term.Store(tb.Term)
		}
		return nil

	case wal.RecCheckpoint:
		claims, idems, err := decodeWALCheckpoint(rec.Payload)
		if err != nil {
			return err
		}
		if !holdLifecycle {
			e.lifecycleMu.RLock(0)
			defer e.lifecycleMu.RUnlock(0)
			if e.closed.Load() {
				return ErrEngineClosed
			}
		}
		for _, c := range claims {
			if releasedClaims != nil {
				if _, released := releasedClaims[claimReleaseKey{ck: c.KeyDigest, token: c.Token}]; released {
					continue
				}
			}
			if err := e.replayClaimWithSpill(c.KeyDigest, c.Token, c.ExpiresAtMS, rec.LSN); err != nil {
				return err
			}
		}
		for _, id := range idems {
			if err := e.restoreIdemWithSpill(id.KeyDigest, id.RunID, id.IsTombstone, id.ExpiresAtMS, rec.LSN, 0); err != nil {
				return err
			}
		}
		return nil

	case wal.RecClaimFinalization:
		ck, token, expiresAtMS, err := decodeWALClaimFinalization(rec.Payload)
		if err != nil {
			return err
		}
		if !holdLifecycle {
			e.lifecycleMu.RLock(0)
			defer e.lifecycleMu.RUnlock(0)
			if e.closed.Load() {
				return ErrEngineClosed
			}
		}
		return e.replayClaimWithSpill(ck, token, expiresAtMS, rec.LSN)

	case wal.RecReleaseFinalization:
		ck, token, err := decodeWALReleaseFinalization(rec.Payload)
		if err != nil {
			return err
		}
		if !holdLifecycle {
			e.lifecycleMu.RLock(0)
			defer e.lifecycleMu.RUnlock(0)
			if e.closed.Load() {
				return ErrEngineClosed
			}
		}
		if releasedClaims != nil {
			releasedClaims[claimReleaseKey{ck: ck, token: token}] = struct{}{}
		}
		// a restart or a bounded rebuild can replay a release above the commit
		// point.  the claim then stays taken, the same as during a live release,
		// until the record commits or a truncate removes it.  also park behind
		// any earlier parked claim op for the same key so releases never outrun
		// a parked re-claim.
		if (e.inWALRecovery.Load() && e.commitTrackingEnabled.Load() && rec.LSN > e.committedLSN.Load()) ||
			e.hasAwaitingClaimOpBefore(ck, rec.LSN) {
			e.claims.replayRelease(ck, token, true)
			e.awaitClaimReleaseCommit(ck, token, rec.LSN)
			return nil
		}
		e.claims.replayRelease(ck, token, false)
		if e.auxSpill != nil && e.auxSpill.MayContainClaim(ck, 0) {
			spilled, found, lErr := e.auxSpill.LookupClaim(ck, 0)
			if lErr != nil {
				return lErr
			}
			if found && spilled.Token == token {
				if e.commitTrackingEnabled.Load() && rec.LSN > 0 {
					if pErr := e.persistCommitPointForExternalWrite(rec.LSN); pErr != nil {
						return pErr
					}
				}
				if sErr := e.auxSpill.SpillClaims([]spilledClaimEntry{{
					Key:         ck,
					Token:       token,
					ExpiresAtMS: spilled.ExpiresAtMS,
					IsReleased:  true,
				}}); sErr != nil {
					return sErr
				}
				if rec.LSN > 0 {
					advanceAtomicMax(&e.auxSpillMaxLSN, rec.LSN)
				}
			}
		}
		return nil

	case wal.RecCreateRun:
		dec, err := decodeWALCreateRun(rec.Payload)
		if err != nil {
			return err
		}
		runID := dec.Req.ID
		expiresAtMS := dec.IdemExpiresAtMS
		if expiresAtMS <= 0 {
			expiresAtMS = dec.NowMS + e.keyTTL.Milliseconds()
		}
		if coldFlushedLSN != nil {
			if fLSN, ok := coldFlushedLSN[runID]; ok && rec.LSN <= fLSN {
				return nil
			}
		}
		rc := replayCtx{
			nowMS:         dec.NowMS,
			lsn:           rec.LSN,
			gen:           dec.Generation,
			idemExpMS:     expiresAtMS,
			skipTombFlush: skipTombFlush,
			holdLifecycle: holdLifecycle,
		}
		_, err = e.CreateRecord(withReplayCtx(baseCtx, &rc), dec.Req)
		if err != nil && !errors.Is(err, statestore.ErrAlreadyExists) && !errors.Is(err, statestore.ErrTombstoned) {
			return err
		}
		if (err == nil || errors.Is(err, statestore.ErrAlreadyExists)) && expiresAtMS > 0 && len(dec.Req.Keys.LocalKeys) > 0 {
			if !holdLifecycle {
				e.lifecycleMu.RLock(0)
				defer e.lifecycleMu.RUnlock(0)
				if e.closed.Load() {
					return ErrEngineClosed
				}
			}
			for _, lk := range dec.Req.Keys.LocalKeys {
				if rErr := e.restoreIdemWithSpill(idemKey(lk), runID, false, expiresAtMS, rec.LSN, dec.NowMS); rErr != nil {
					return rErr
				}
			}
		}
		return nil

	case wal.RecSaveStep:
		dec, err := decodeWALSaveStep(rec.Payload)
		if err != nil {
			return err
		}
		if coldFlushedLSN != nil {
			if fLSN, ok := coldFlushedLSN[dec.ID]; ok && rec.LSN <= fLSN {
				return nil
			}
		}
		rc := replayCtx{nowMS: dec.NowMS, lsn: rec.LSN, skipTombFlush: skipTombFlush, holdLifecycle: holdLifecycle}
		sctx := withReplayCtx(baseCtx, &rc)
		_, err = e.AppendItem(sctx, statestore.AppendItemReq{
			ID:            dec.ID,
			ItemID:        dec.StepID,
			Data:          dec.Data,
			Tag:           dec.ItemTag,
			MetaSizeDelta: dec.MetadataSizeDelta,
		})
		if err != nil &&
			!errors.Is(err, statestore.ErrNotFound) &&
			!errors.Is(err, statestore.ErrIdempotentItem) &&
			!errors.Is(err, statestore.ErrDuplicateItem) {
			return err
		}
		return nil

	case wal.RecSavePending:
		dec, err := decodeWALSavePending(rec.Payload)
		if err != nil {
			return err
		}
		if coldFlushedLSN != nil {
			if fLSN, ok := coldFlushedLSN[dec.ID]; ok && rec.LSN <= fLSN {
				return nil
			}
		}
		rc := replayCtx{nowMS: dec.NowMS, lsn: rec.LSN, skipTombFlush: skipTombFlush, holdLifecycle: holdLifecycle}
		err = e.SetPending(withReplayCtx(baseCtx, &rc), dec.ID, dec.Pending)
		if err != nil && !errors.Is(err, statestore.ErrNotFound) {
			return err
		}
		return nil

	case wal.RecUpdateMeta:
		dec, err := decodeWALUpdateMeta(rec.Payload)
		if err != nil {
			return err
		}
		if coldFlushedLSN != nil {
			if fLSN, ok := coldFlushedLSN[dec.ID]; ok && rec.LSN <= fLSN {
				return nil
			}
		}
		rc := replayCtx{nowMS: dec.NowMS, lsn: rec.LSN, skipTombFlush: skipTombFlush, holdLifecycle: holdLifecycle}
		err = e.UpdateRecordMeta(withReplayCtx(baseCtx, &rc), dec.ID, dec.Patch)
		if err != nil && !errors.Is(err, statestore.ErrNotFound) {
			return err
		}
		return nil

	case wal.RecIncrementMetaSize:
		dec, err := decodeWALIncrementMetaSize(rec.Payload)
		if err != nil {
			return err
		}
		if coldFlushedLSN != nil {
			if fLSN, ok := coldFlushedLSN[dec.ID]; ok && rec.LSN <= fLSN {
				return nil
			}
		}
		rc := replayCtx{nowMS: dec.NowMS, lsn: rec.LSN, skipTombFlush: skipTombFlush, holdLifecycle: holdLifecycle}
		err = e.IncrementMetaSize(withReplayCtx(baseCtx, &rc), dec.ID, dec.Delta)
		if err != nil && !errors.Is(err, statestore.ErrNotFound) {
			return err
		}
		return nil

	case wal.RecDeleteRun:
		dec, err := decodeWALDeleteRun(rec.Payload)
		if err != nil {
			return err
		}
		if !dec.SkipOutbox {
			expMS := dec.IdemExpiresAtMS
			if expMS == 0 && len(dec.Tombs) > 0 {
				expMS = dec.Tombs[0].ExpiresAtMS
			}
			e.recordRecentDeletedTombstone(DeletedTombstoneInfo{
				RunID:          dec.ID,
				GlobalKey:      dec.GlobalKey,
				PrevGlobalKeys: dec.PrevGlobalKeys,
				ExpiresAtMS:    expMS,
				DeletedAtMS:    dec.NowMS,
			})
		}
		if coldFlushedLSN != nil {
			if fLSN, ok := coldFlushedLSN[dec.ID]; ok && rec.LSN <= fLSN {
				return restoreDeleteTombstones(dec, rec.LSN)
			}
		}
		if deletedInWAL != nil {
			deletedInWAL[dec.ID] = struct{}{}
		}
		var alreadyAbsentOrTomb bool
		if !holdLifecycle {
			e.lifecycleMu.RLock(uint32(e.index.SprigFor(dec.ID)))
		}
		if !e.closed.Load() {
			if sp, bi, ok := e.index.tryLockSprig(dec.ID); ok {
				slot, ent, found := sp.findLocked(bi, dec.ID)
				if !found || ent.TierState == TierTombstone {
					delSec := uint32(max(dec.NowMS/1000, 0))
					if found {
						sp.syncMeta[slot].DeleteLSN = rec.LSN
						if dec.Generation > ent.Generation {
							ent.Generation = dec.Generation
						}
						ent.LastTouchSec = delSec
						sp.repositionTombstoneLocked(slot)
					} else {
						sp.earlyTombEvicted.Store(true)
					}
					alreadyAbsentOrTomb = true
				}
				sp.mu.Unlock()
			}
		}
		if !holdLifecycle {
			e.lifecycleMu.RUnlock(uint32(e.index.SprigFor(dec.ID)))
		}
		if alreadyAbsentOrTomb {
			return restoreDeleteTombstones(dec, rec.LSN)
		}
		rc := replayCtx{
			nowMS:         dec.NowMS,
			lsn:           rec.LSN,
			gen:           dec.Generation,
			skipTombFlush: skipTombFlush,
			holdLifecycle: holdLifecycle,
		}
		if err := e.DeleteRecord(withReplayCtx(baseCtx, &rc), statestore.DeleteRecordReq{
			ID:         dec.ID,
			SkipOutbox: dec.SkipOutbox,
		}); err != nil {
			return err
		}
		return restoreDeleteTombstones(dec, rec.LSN)

	case wal.RecDeferOp:
		dec, err := decodeWALSubRecordOp(rec.Payload)
		if err != nil {
			return err
		}
		if coldFlushedLSN != nil {
			if fLSN, ok := coldFlushedLSN[dec.ID]; ok && rec.LSN <= fLSN {
				return nil
			}
		}
		rc := replayCtx{nowMS: dec.NowMS, lsn: rec.LSN, skipTombFlush: skipTombFlush, holdLifecycle: holdLifecycle}
		dctx := withReplayCtx(baseCtx, &rc)
		switch dec.SubOp {
		case subRecSubPut:
			err = e.PutSubRecord(dctx, dec.ID, dec.PutReq)
			if err != nil &&
				!errors.Is(err, statestore.ErrNotFound) &&
				!errors.Is(err, statestore.ErrLimitExceeded) &&
				!errors.Is(err, statestore.ErrAggregateExceeded) {
				return err
			}
		case subRecSubSetStatus:
			err = e.SetSubRecordStatus(dctx, dec.ID, dec.Key, dec.Status, dec.DropPayload)
			if err != nil && !errors.Is(err, statestore.ErrNotFound) && !errors.Is(err, statestore.ErrSubRecordNotFound) {
				return err
			}
		}
		return nil

	case wal.RecInboxOp:
		dec, err := decodeWALMailboxOp(rec.Payload)
		if err != nil {
			return err
		}
		if coldFlushedLSN != nil {
			if fLSN, ok := coldFlushedLSN[dec.ID]; ok && rec.LSN <= fLSN {
				return nil
			}
		}
		rc := replayCtx{nowMS: dec.NowMS, lsn: rec.LSN, skipTombFlush: skipTombFlush, holdLifecycle: holdLifecycle}
		ictx := withReplayCtx(baseCtx, &rc)
		switch dec.SubOp {
		case mailboxSubSaveItem:
			_, err = e.SaveMailboxItem(ictx, dec.ID, dec.Append)
			if err != nil &&
				!errors.Is(err, statestore.ErrNotFound) &&
				!errors.Is(err, statestore.ErrMailboxClosed) &&
				!errors.Is(err, statestore.ErrDuplicateItem) &&
				!errors.Is(err, statestore.ErrLimitExceeded) &&
				!errors.Is(err, statestore.ErrAggregateExceeded) {
				return err
			}
		case mailboxSubRecordWait:
			_, err = e.RecordMailboxWait(ictx, dec.ID, dec.Wait)
			if err != nil && !errors.Is(err, statestore.ErrNotFound) {
				return err
			}
		case mailboxSubTimeoutWait:
			_, err = e.TimeoutMailboxWait(ictx, dec.ID, dec.Mailbox, dec.WaitID, dec.Data)
			if err != nil && !errors.Is(err, statestore.ErrNotFound) {
				return err
			}
		case mailboxSubClose:
			_, _, err = e.CloseMailbox(ictx, dec.ID, dec.Closing)
			if err != nil && !errors.Is(err, statestore.ErrNotFound) {
				return err
			}
		case mailboxSubDeleteWait:
			err = e.DeleteMailboxWait(ictx, dec.ID, dec.Mailbox, dec.WaitID)
			if err != nil && !errors.Is(err, statestore.ErrNotFound) {
				return err
			}
		}
		return nil

	case wal.RecMigrateRun:
		dec, err := decodeWALMigrateRun(rec.Payload)
		if err != nil {
			return err
		}
		runID := dec.Req.ID
		if coldFlushedLSN != nil {
			if fLSN, ok := coldFlushedLSN[runID]; ok && rec.LSN <= fLSN {
				return nil
			}
		}
		rc := replayCtx{
			nowMS:         dec.NowMS,
			lsn:           rec.LSN,
			gen:           dec.Generation,
			skipTombFlush: skipTombFlush,
			holdLifecycle: holdLifecycle,
		}
		if err := e.migrateInternal(withReplayCtx(baseCtx, &rc), dec.Req, dec.Idem); err != nil {
			return err
		}
		expiresAtMS := dec.Idem.expiresAtMS
		if expiresAtMS <= 0 {
			createdMS := runCreatedAtMS(runID, uint32(max(dec.NowMS/1000, 0)))
			expiresAtMS = createdMS + e.keyTTL.Milliseconds()
		}
		if dec.NowMS >= expiresAtMS {
			return nil
		}
		if !holdLifecycle {
			e.lifecycleMu.RLock(0)
			defer e.lifecycleMu.RUnlock(0)
			if e.closed.Load() {
				return ErrEngineClosed
			}
		}
		if dec.Idem.hasLive {
			for _, lk := range dec.Req.Keys.LocalKeys {
				if err := e.restoreIdemWithSpill(idemKey(lk), runID, false, expiresAtMS, rec.LSN, dec.NowMS); err != nil {
					return err
				}
			}
		}
		for _, pk := range dec.Idem.prevKeys {
			if err := e.restoreIdemWithSpill(idemKey(pk.Local), runID, false, expiresAtMS, rec.LSN, dec.NowMS); err != nil {
				return err
			}
		}
		return nil

	default:
		return nil
	}
}

// --- Catchup Snapshot, Raw Transfer, Deposition Reset, and Drain Hooks ---

// CatchupSnapshot holds pinned cold block files and aux spill segments for raw
// catchup transfer. Always call Unpin() when transfer completes or aborts.
type CatchupSnapshot struct {
	ColdBlocks  []cold.BlockFileInfo
	AuxSegments []AuxSegmentFileInfo

	unpinOnce sync.Once
	unpinFn   func()
}

// Unpin releases all cold block and aux spill segment pins held by this
// snapshot. It is idempotent.
func (cs *CatchupSnapshot) Unpin() {
	if cs == nil {
		return
	}
	cs.unpinOnce.Do(func() {
		if cs.unpinFn != nil {
			cs.unpinFn()
		}
	})
}

// FlushDirtyForSnapshot flushes all hot and ColdWithHotDelta runs with
// FirstUnflushedLSN <= snapLSN, waits for any in-flight TierFlushing runs with
// FirstUnflushedLSN <= snapLSN to complete, persists eligible cold tombstones
// up to snapLSN, seals the active cold block, and flushes unexpired hot aux
// entries up to snapLSN into auxSpill so the on-disk cold + auxSpill files form
// a complete snapshot at snapLSN. When snapLSN == 0, returns immediately
// without flushing runs whose FirstUnflushedLSN > 0. If maxBytesPerSec > 0,
// flushing is paced via the engine's sys.Clock with lifecycleMu released across
// pacing waits.
func (e *Engine) FlushDirtyForSnapshot(ctx context.Context, snapLSN uint64, maxBytesPerSec int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if e.cold == nil {
		return ErrColdNotConfigured
	}
	if snapLSN == 0 {
		return nil
	}

	// Ensure all writes and deletes <= snapLSN are quorum-committed before
	// flushing dirty state and sealing the snapshot.
	if e.commitTrackingEnabled.Load() && e.committedLSN.Load() < snapLSN {
		if err := e.waitCommittedLSN(ctx, snapLSN); err != nil {
			return err
		}
	}
	if e.applyingBatch.Load() > 0 {
		if err := e.waitApplyBatchDoneCtx(ctx); err != nil {
			return err
		}
	}
	// every release at or below snapLSN must reach the claim table and the aux
	// spill store before the snapshot copies them.  until then the release
	// keeps its pin in pendingClaimReleases, and the snapshot waits.
	for {
		if err := e.applyCommittedClaimReleases(); err != nil {
			return err
		}
		var (
			wait    chan struct{}
			recheck bool
		)
		// a release stages its record and adds its pin under walCkptMu, so the
		// scan does not run between those two steps.
		e.walCkptMu.Lock()
		e.pendingClaimReleaseMu.Lock()
		commitTracking := e.commitTrackingEnabled.Load()
		committed := e.committedLSN.Load()
		for lsn := range e.pendingClaimReleases {
			if lsn <= snapLSN {
				if _, parked := e.claimReleasesAwaitingCommit[lsn]; parked && (!commitTracking || lsn <= committed) {
					recheck = true
					wait = nil
					break
				}
				if e.hasPendingClaimReleaseOverrideLSNLocked(lsn) {
					recheck = true
					wait = nil
					break
				}
				if wait == nil {
					if e.claimReleaseWaitCh == nil {
						e.claimReleaseWaitCh = make(chan struct{})
					}
					wait = e.claimReleaseWaitCh
				}
			}
		}
		e.pendingClaimReleaseMu.Unlock()
		e.walCkptMu.Unlock()
		if recheck {
			continue
		}
		if wait == nil {
			break
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	lcLocked := false
	lockLC := func() error {
		e.lifecycleMu.RLock(0)
		lcLocked = true
		if e.closed.Load() {
			return ErrEngineClosed
		}
		return nil
	}
	unlockLC := func() {
		if lcLocked {
			lcLocked = false
			e.lifecycleMu.RUnlock(0)
		}
	}
	defer unlockLC()

	if err := lockLC(); err != nil {
		return err
	}
	if e.wal != nil {
		if err := e.wal.Flush(); err != nil {
			return err
		}
	}

	var limiter *wal.DrainLimiter
	if maxBytesPerSec > 0 {
		limiter = wal.NewDrainLimiter(maxBytesPerSec, e.clock)
	}

	type flushCand struct {
		runID     ulid.ULID
		sizeBytes int64
	}
	var cands []flushCand
	if spPtr := e.index.sprigs.Load(); spPtr != nil {
		sprigs := *spPtr
		for i := range sprigs {
			sp := &sprigs[i]
			sp.mu.RLock()
			limit := int(sp.bumpSlot)
			if limit > len(sp.entries) {
				limit = len(sp.entries)
			}
			for slot := 0; slot < limit; slot++ {
				ent := &sp.entries[slot]
				if ent.TierState != TierHot && ent.TierState != TierColdWithHotDelta {
					continue
				}
				flsn := sp.syncMeta[slot].FirstUnflushedLSN
				if flsn > snapLSN {
					continue
				}
				sz := int64(ent.StateSize)
				if sz < cold.PageSize {
					sz = cold.PageSize
				}
				cands = append(cands, flushCand{
					runID:     ulid.ULID(ent.RunID),
					sizeBytes: sz,
				})
			}
			sp.mu.RUnlock()
		}
	}

	// Flush in bounded batches, releasing lifecycleMu across pacing waits so
	// Close, AppendTermBarrier, and ResetFromColdSnapshot are never stalled.
	const batchRuns = 64
	for i := 0; i < len(cands); i += batchRuns {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := i + batchRuns
		if end > len(cands) {
			end = len(cands)
		}
		ids := make([]ulid.ULID, end-i)
		var batchBytes int64
		for j := i; j < end; j++ {
			ids[j-i] = cands[j].runID
			batchBytes += cands[j].sizeBytes
		}
		if _, err := e.flushRunsBatch(ids, false, 0, 0); err != nil {
			return err
		}
		if limiter != nil {
			unlockLC()
			if err := limiter.Wait(ctx, batchBytes); err != nil {
				return err
			}
			if err := lockLC(); err != nil {
				return err
			}
		}
	}

	// Wait for any concurrently flushing runs (TierFlushing) whose
	// FirstUnflushedLSN <= snapLSN to complete, and flush any run that fell
	// back to hot/delta or was skipped due to a concurrent uncommitted
	// mutation. Never exit this loop while any live hot/delta/flushing run
	// still has FirstUnflushedLSN <= snapLSN.
	pausingWrites := false
	releaseWritePause := func() {
		if pausingWrites {
			pausingWrites = false
			e.snapshotPauseWrites.Add(-1)
			e.notifySnapshotPauseChanged()
		}
	}
	defer releaseWritePause()
	uncommittedRetries := 0

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.persistencePaused() {
			return ErrFenced
		}
		if e.applyingBatch.Load() > 0 {
			unlockLC()
			if err := e.waitApplyBatchDoneCtx(ctx); err != nil {
				return err
			}
			if err := lockLC(); err != nil {
				return err
			}
			continue
		}
		epoch := e.flushEpoch.Load()
		var (
			hasFlushing      bool
			retryIDs         []ulid.ULID
			waitForCommitLSN uint64
		)
		trackCommit := e.commitTrackingEnabled.Load()
		committed := e.committedLSN.Load()
		if spPtr := e.index.sprigs.Load(); spPtr != nil {
			sprigs := *spPtr
			for i := range sprigs {
				sp := &sprigs[i]
				sp.mu.RLock()
				limit := int(sp.bumpSlot)
				if limit > len(sp.entries) {
					limit = len(sp.entries)
				}
				for slot := 0; slot < limit; slot++ {
					ent := &sp.entries[slot]
					flsn := sp.syncMeta[slot].FirstUnflushedLSN
					if flsn == 0 || flsn > snapLSN {
						continue
					}
					switch ent.TierState {
					case TierFlushing:
						hasFlushing = true
					case TierHot, TierColdWithHotDelta:
						if trackCommit {
							needLSN := max(sp.syncMeta[slot].LastMutLSN, sp.syncMeta[slot].InFlightLSN)
							if needLSN > committed {
								if needLSN > waitForCommitLSN {
									waitForCommitLSN = needLSN
								}
								continue
							}
						}
						retryIDs = append(retryIDs, ulid.ULID(ent.RunID))
					case TierTombstone:
						// the run's committed hot state is not in cold.  a
						// truncate of the Delete brings it back, so the
						// snapshot waits until the Delete commits.
						if delLSN := sp.syncMeta[slot].DeleteLSN; trackCommit && delLSN > committed && delLSN > waitForCommitLSN {
							waitForCommitLSN = delLSN
						}
					}
				}
				sp.mu.RUnlock()
			}
		}
		if len(retryIDs) > 0 {
			flushedN, err := e.flushRunsBatch(retryIDs, false, 0, 0)
			if err != nil {
				return err
			}
			if flushedN < len(retryIDs) && trackCommit {
				// A concurrent mutation may have staged an uncommitted
				// InFlightLSN on one of retryIDs after the scan above, causing
				// flushRunsBatch to skip it. Inspect skipped candidates and
				// wait for their in-flight LSNs to commit before retrying.
				committedNow := e.committedLSN.Load()
				for _, rid := range retryIDs {
					sp, bi, ok := e.index.tryRLockSprig(rid)
					if !ok {
						return ErrEngineClosed
					}
					slot, ent, found := sp.findLocked(bi, rid)
					if found && (ent.TierState == TierHot || ent.TierState == TierColdWithHotDelta) {
						flsn := sp.syncMeta[slot].FirstUnflushedLSN
						if flsn > 0 && flsn <= snapLSN {
							needLSN := max(sp.syncMeta[slot].LastMutLSN, sp.syncMeta[slot].InFlightLSN)
							if needLSN > committedNow && needLSN > waitForCommitLSN {
								waitForCommitLSN = needLSN
							}
						}
					}
					sp.mu.RUnlock()
				}
			}
			if waitForCommitLSN == 0 {
				continue
			}
		}
		if waitForCommitLSN > 0 {
			uncommittedRetries++
			if uncommittedRetries >= 2 && !pausingWrites {
				pausingWrites = true
				e.snapshotPauseWrites.Add(1)
			}
			unlockLC()
			if err := e.waitCommittedLSN(ctx, waitForCommitLSN); err != nil {
				return err
			}
			if err := lockLC(); err != nil {
				return err
			}
			continue
		}
		if !hasFlushing {
			break
		}
		unlockLC()
		if err := e.waitFlushEpochCtx(ctx, epoch); err != nil {
			return err
		}
		if err := lockLC(); err != nil {
			return err
		}
	}
	releaseWritePause()

	if err := e.queueCommittedColdDeletesLocked(); err != nil {
		return err
	}
	// Wait for all in-flight cold deletes with LSN <= snapLSN to finish
	// registering with e.cold.DeleteRunWithLSN so no deleted run <= snapLSN
	// can be missed by FlushTombstonesUpTo(snapLSN) and resurrect on catchup.
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.inFlightColdDeletes.Load() == 0 {
			break
		}
		delEpoch := e.coldDelEpoch.Load()
		hasPendingColdDel := false
		if spPtr := e.index.sprigs.Load(); spPtr != nil {
			sprigs := *spPtr
			for i := range sprigs {
				if hasPendingColdDel {
					break
				}
				sp := &sprigs[i]
				sp.mu.RLock()
				limit := int(sp.bumpSlot)
				if limit > len(sp.entries) {
					limit = len(sp.entries)
				}
				for slot := 0; slot < limit; slot++ {
					ent := &sp.entries[slot]
					if ent.TierState == TierTombstone &&
						sp.syncMeta[slot].coldTombState() == coldTombPending &&
						sp.syncMeta[slot].DeleteLSN <= snapLSN {
						hasPendingColdDel = true
						break
					}
				}
				sp.mu.RUnlock()
			}
		}
		if !hasPendingColdDel {
			e.tombMu.Lock()
			for _, dels := range e.unpersistedColdDeletes {
				for _, del := range dels {
					if del.lsn <= snapLSN && !del.queued {
						hasPendingColdDel = true
						break
					}
				}
				if hasPendingColdDel {
					break
				}
			}
			e.tombMu.Unlock()
		}
		if !hasPendingColdDel || e.inFlightColdDeletes.Load() == 0 {
			break
		}
		unlockLC()
		if err := e.waitColdDeleteEpochCtx(ctx, delEpoch); err != nil {
			return err
		}
		if err := lockLC(); err != nil {
			return err
		}
	}

	// Re-queue any cold deletes deferred by concurrent Delete/Migrate calls
	// while waiting on inFlightColdDeletes so FlushTombstonesUpTo(snapLSN)
	// includes every committed delete at or below snapLSN.
	if err := e.queueCommittedColdDeletesLocked(); err != nil {
		return err
	}

	// Ensure WAL durability covers snapLSN and the commit point is persisted in
	// wal.ckpt before flushing tombstones, sealing the active cold block, or
	// mirroring hot aux entries into auxSpill.
	if e.wal != nil && e.shardDurableLSN() < snapLSN {
		if err := e.wal.Flush(); err != nil {
			return err
		}
	}
	if e.wal != nil && e.commitTrackingEnabled.Load() {
		commitPoint := min(e.committedLSN.Load(), e.shardDurableLSN())
		if snapLSN > commitPoint {
			return ErrFenced
		}
		if err := e.persistCommitPointForExternalWrite(commitPoint); err != nil {
			return err
		}
	}

	// Flush eligible cold tombstones and seal the active cold block up to snapLSN.
	flushed, err := e.cold.FlushTombstonesUpTo(snapLSN)
	if err != nil {
		return err
	}
	if maxTombLSN := e.clearFlushedColdDeletes(flushed); maxTombLSN > 0 {
		advanceAtomicMax(&e.coldMaxFlushedLSN, maxTombLSN)
	}
	if err := e.cold.SealActiveBlockUpTo(snapLSN); err != nil {
		return err
	}

	// Flush hot unexpired aux entries into auxSpill so raw snapshot transfer includes them.
	if e.auxSpill != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := e.flushSnapshotAuxLocked(snapLSN); err != nil {
			return err
		}
	}
	return nil
}

// mirrorSnapshotClaimsLocked mirrors hot unexpired finalization claims into
// e.auxSpill for raw snapshot transfer while leaving live claims hot in
// e.claims. Each mirrored live slot is marked everSpilled=true so a subsequent
// hot Release emits an IsReleased:true override to e.auxSpill, and any claim
// released or replaced while SpillClaims is in flight receives an immediate
// IsReleased:true override before returning. Caller must hold e.auxSpillMu.Lock().
func (e *Engine) mirrorSnapshotClaimsLocked(claims []spilledClaimEntry) error {
	live := make([]spilledClaimEntry, 0, len(claims))
	for _, cl := range claims {
		st := e.claims.stripeFor(cl.Key)
		st.mu.Lock()
		if !e.claims.closed.Load() && len(st.slots) > 0 {
			if slot := st.findSlotLocked(cl.Key); slot != NilSlot {
				cur := &st.slots[slot]
				if cur.occupied && !cur.released && cur.keyDigest == cl.Key && cur.token == cl.Token {
					cur.spilling = true
					live = append(live, spilledClaimEntry{
						Key:         cl.Key,
						Token:       cl.Token,
						ExpiresAtMS: cur.expiresAtMS,
						IsReleased:  false,
					})
				}
			}
		}
		st.mu.Unlock()
	}
	if len(live) == 0 {
		return nil
	}

	if err := e.auxSpill.SpillClaims(live); err != nil {
		e.rollbackSpillingClaims(live)
		return err
	}

	var releasedOverrides []spilledClaimEntry
	for _, cand := range live {
		cst := e.claims.stripeFor(cand.Key)
		cst.mu.Lock()
		needOverride := true
		if !e.claims.closed.Load() && len(cst.slots) > 0 {
			if slot := cst.findSlotLocked(cand.Key); slot != NilSlot {
				cur := &cst.slots[slot]
				if cur.occupied && cur.keyDigest == cand.Key {
					if cur.token == cand.Token && !cur.released {
						cur.spilling = false
						cur.everSpilled = true
						needOverride = false
					} else if cur.token == cand.Token {
						cur.spilling = false
						cur.overridePending++
					}
				}
			}
		}
		cst.mu.Unlock()
		if needOverride {
			releasedOverrides = append(releasedOverrides, spilledClaimEntry{
				Key:         cand.Key,
				Token:       cand.Token,
				ExpiresAtMS: cand.ExpiresAtMS,
				IsReleased:  true,
			})
		}
	}

	if len(releasedOverrides) > 0 {
		maxRelLSN := e.maxSpillingClaimReleaseLSN(releasedOverrides)
		var err error
		if e.commitTrackingEnabled.Load() && maxRelLSN > 0 {
			err = e.persistCommittedBeforeAuxWrite(maxRelLSN, e.committedLSN.Load())
		}
		if err == nil {
			err = e.auxSpill.SpillClaims(releasedOverrides)
		}
		if err != nil {
			e.retainFailedClaimReleaseOverrides(releasedOverrides)
		} else {
			if maxRelLSN > 0 {
				advanceAtomicMax(&e.auxSpillMaxLSN, maxRelLSN)
			}
			e.clearSpillingClaimReleases(releasedOverrides)
		}
		for _, ov := range releasedOverrides {
			cst := e.claims.stripeFor(ov.Key)
			cst.mu.Lock()
			if !e.claims.closed.Load() && len(cst.slots) > 0 {
				if slot := cst.findSlotLocked(ov.Key); slot != NilSlot {
					cur := &cst.slots[slot]
					if cur.occupied && cur.keyDigest == ov.Key {
						if cur.overridePending > 0 {
							cur.overridePending--
						}
						if err != nil {
							if cur.token == ov.Token {
								cur.everSpilled = true
							} else if cur.released && !cur.spilling && cur.overridePending == 0 && !cur.everSpilled {
								cst.freeSlotLocked(slot)
							}
						} else if cur.released && !cur.spilling && cur.overridePending == 0 && (cur.token == ov.Token || !cur.everSpilled) {
							cst.freeSlotLocked(slot)
						}
					}
				}
			}
			cst.mu.Unlock()
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// PinCatchupSnapshot seals the active cold block and pins all live cold block
// files and aux spill segments so they can be streamed cleanly without races
// against defragmentation, jumbo recycling, or aux expiry pruning.
func (e *Engine) PinCatchupSnapshot() (*CatchupSnapshot, error) {
	return e.PinCatchupSnapshotUpTo(0)
}

// PinCatchupSnapshotUpTo flushes eligible pending cold tombstones up to snapLSN
// (or unfenced when snapLSN == 0), seals the active cold block, and pins all
// live cold block files and aux spill segments for raw catchup transfer.
func (e *Engine) PinCatchupSnapshotUpTo(snapLSN uint64) (*CatchupSnapshot, error) {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	if snapLSN > 0 && e.commitTrackingEnabled.Load() && e.committedLSN.Load() < snapLSN {
		return nil, ErrFenced
	}

	var (
		blocks    []cold.BlockFileInfo
		unpinCold func()
		auxSegs   []AuxSegmentFileInfo
		unpinAux  func()
		err       error
	)
	if e.cold != nil {
		blocks, unpinCold, err = e.cold.SnapshotBlocksUpTo(snapLSN)
		if err != nil {
			return nil, err
		}
	}
	if e.auxSpill != nil {
		auxSegs, unpinAux, err = e.auxSpill.PinSegments()
		if err != nil {
			if unpinCold != nil {
				unpinCold()
			}
			return nil, err
		}
	}

	return &CatchupSnapshot{
		ColdBlocks:  blocks,
		AuxSegments: auxSegs,
		unpinFn: func() {
			if unpinCold != nil {
				unpinCold()
			}
			if unpinAux != nil {
				unpinAux()
			}
		},
	}, nil
}

// ReadColdBlockChunk reads a raw chunk from a cold block file via the engine's
// cold store (using its injected sys.FileStore).
func (e *Engine) ReadColdBlockChunk(filename string, off int64, buf []byte) (int, error) {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return 0, ErrEngineClosed
	}
	if e.cold == nil {
		return 0, ErrColdNotConfigured
	}
	return e.cold.ReadBlockChunk(filename, off, buf)
}

// ReadAuxSegmentChunk reads a raw chunk from an aux spill segment via the
// engine's aux spill store (using its injected sys.FileStore).
func (e *Engine) ReadAuxSegmentChunk(filename string, off int64, buf []byte) (int, error) {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return 0, ErrEngineClosed
	}
	if e.auxSpill == nil {
		return 0, ErrAuxSpillNotConfigured
	}
	return e.auxSpill.ReadSegmentChunk(filename, off, buf)
}

const installInProgressMarker = "install.inprogress"

func (e *Engine) installMarkerFS() sys.FileStore {
	if e.coldFS != nil {
		return e.coldFS
	}
	return e.auxSpillFS
}

func (e *Engine) writeInstallMarker() error { return WriteInstallMarker(e.installMarkerFS()) }

// WriteInstallMarker durably writes the install.inprogress marker into fs.  a
// store with the marker reports NeedsCatchup until a catchup install removes it.
func WriteInstallMarker(fs sys.FileStore) error {
	if fs == nil {
		return nil
	}
	f, err := fs.Open(installInProgressMarker)
	if err != nil {
		return fmt.Errorf("engine: open install marker: %w", err)
	}
	if _, err := f.Pwrite([]byte("inprogress\n"), 0); err != nil {
		_ = f.Close()
		return fmt.Errorf("engine: write install marker: %w", err)
	}
	if err := f.Fdatasync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("engine: sync install marker: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("engine: close install marker: %w", err)
	}
	if err := fs.SyncDir(); err != nil {
		return fmt.Errorf("engine: sync dir for install marker: %w", err)
	}
	return nil
}

func (e *Engine) hasInstallMarker() (bool, error) { return HasInstallMarker(e.installMarkerFS()) }

// HasInstallMarker reports whether fs has the install.inprogress marker.
func HasInstallMarker(fs sys.FileStore) (bool, error) {
	if fs == nil {
		return false, nil
	}
	names, err := fs.List()
	if err != nil {
		return false, fmt.Errorf("engine: list dir for install marker: %w", err)
	}
	for _, name := range names {
		if name == installInProgressMarker {
			return true, nil
		}
	}
	return false, nil
}

// refuseRollbackLocked returns err for a bounded rebuild to maxLSN that it
// refuses.  runTruncateTask truncates the WAL to maxLSN before it calls
// RebuildFromWAL.  when the WAL ends at or below maxLSN, memory holds records
// that the WAL no longer has, so needs-catchup is latched in memory and in the
// install marker file.  without the marker, a restart loads cold blocks and aux
// segments above maxLSN and keeps records that the cluster discarded.
func (e *Engine) refuseRollbackLocked(maxLSN uint64, err error) error {
	if e.shardDurableLSN() > maxLSN {
		return err
	}
	e.needsCatchup.Store(true)
	slog.Error("statestore: local data ahead of the WAL is deleted at the next restart or catchup", "cause", "truncate", "fork", true,
		"shard_id", e.shardID, "snapshot_lsn", max(e.coldMaxFlushedLSN.Load(), e.auxSpillMaxLSN.Load()), "wal_durable_lsn", e.shardDurableLSN())
	if mErr := e.writeInstallMarker(); mErr != nil {
		return errors.Join(err, mErr)
	}
	return err
}

func (e *Engine) removeInstallMarker() error { return RemoveInstallMarker(e.installMarkerFS()) }

// RemoveInstallMarker durably removes the install.inprogress marker from fs.
func RemoveInstallMarker(fs sys.FileStore) error {
	if fs == nil {
		return nil
	}
	if err := fs.Remove(installInProgressMarker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("engine: remove install marker: %w", err)
	}
	if err := fs.SyncDir(); err != nil {
		return fmt.Errorf("engine: sync dir after removing install marker: %w", err)
	}
	return nil
}

// WipeColdAndAuxForInstall pauses background cold/aux flushes and maintenance,
// drains any in-flight maintenance passes, writes a durable crash marker
// ("install.inprogress"), and deletes all local cold block files and aux spill
// segment files so incoming raw catchup snapshot files can be written cleanly.
// Background maintenance and WAL reclamation remain paused until
// ResetFromColdSnapshot succeeds.
func (e *Engine) WipeColdAndAuxForInstall() error {
	e.snapshotInstalling.Store(true)
	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	e.lifecycleMu.LockAll()
	defer e.lifecycleMu.UnlockAll()
	if e.closed.Load() {
		e.snapshotInstalling.Store(false)
		return ErrEngineClosed
	}
	if err := e.writeInstallMarker(); err != nil {
		e.snapshotInstalling.Store(false)
		return err
	}
	e.needsCatchup.Store(true)
	if e.cold != nil {
		if err := e.cold.Wipe(); err != nil {
			e.snapshotInstalling.Store(false)
			return err
		}
	}
	e.coldMaxFlushedLSN.Store(0)
	if e.auxSpill != nil {
		if err := e.auxSpill.Wipe(); err != nil {
			e.snapshotInstalling.Store(false)
			return err
		}
	}
	e.auxSpillMaxLSN.Store(0)
	return nil
}

// AbortSnapshotInstall cleans up a failed or aborted catchup snapshot
// installation by re-wiping any partially transferred cold/aux files while
// preserving the install.inprogress marker and NeedsCatchup latch so
// maintenance, flushes, and WAL reclamation stay paused until
// ResetFromColdSnapshot succeeds.
func (e *Engine) AbortSnapshotInstall() {
	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	e.lifecycleMu.LockAll()
	defer e.lifecycleMu.UnlockAll()
	if e.closed.Load() {
		e.snapshotInstalling.Store(false)
		return
	}
	if e.snapshotInstalling.Load() || e.needsCatchup.Load() {
		e.needsCatchup.Store(true)
		if e.cold != nil {
			if err := e.cold.Wipe(); err != nil {
				slog.Error("statestore: failed to wipe cold store during aborted snapshot install",
					"shard_id", e.shardID, "err", err)
			}
		}
		e.coldMaxFlushedLSN.Store(0)
		if e.auxSpill != nil {
			if err := e.auxSpill.Wipe(); err != nil {
				slog.Error("statestore: failed to wipe aux spill store during aborted snapshot install",
					"shard_id", e.shardID, "err", err)
			}
		}
		e.auxSpillMaxLSN.Store(0)
	}
	e.snapshotInstalling.Store(false)
}

// WriteColdBlockChunk writes a raw chunk of a cold block file during snapshot
// installation.
func (e *Engine) WriteColdBlockChunk(filename string, off int64, data []byte) error {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if e.cold == nil {
		return ErrColdNotConfigured
	}
	return e.cold.WriteBlockFile(filename, off, data)
}

// FinalizeColdBlock durably Fdatasyncs a transferred cold block file and syncs
// the cold directory.
func (e *Engine) FinalizeColdBlock(filename string) error {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if e.cold == nil {
		return ErrColdNotConfigured
	}
	return e.cold.FinalizeBlockFile(filename)
}

// WriteAuxSegmentChunk writes a raw chunk of an aux spill segment during
// snapshot installation.
func (e *Engine) WriteAuxSegmentChunk(filename string, off int64, data []byte) error {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if e.auxSpill == nil {
		return ErrAuxSpillNotConfigured
	}
	return e.auxSpill.WriteSegmentFile(filename, off, data)
}

// FinalizeAuxSegment durably Fdatasyncs a transferred aux spill segment and
// syncs its directory.
func (e *Engine) FinalizeAuxSegment(filename string) error {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if e.auxSpill == nil {
		return ErrAuxSpillNotConfigured
	}
	return e.auxSpill.FinalizeSegmentFile(filename)
}

// resetInMemoryStateAllLocked replaces the off-heap slab allocator, RunIndex,
// idemStore, and claimStore with clean instances using the engine's original
// sizing configuration and resets transient maps. Caller MUST hold
// e.lifecycleMu.LockAll().
func (e *Engine) resetInMemoryStateAllLocked() error {
	alloc, err := NewSlabAllocatorWithConfig(SlabConfig{
		ArenaBytes:       e.initCfg.arenaBytes,
		PoisonOnFree:     e.initCfg.poisonOnFree,
		MaxOverflowBytes: e.initCfg.maxOverflowBytes,
	})
	if err != nil {
		return err
	}
	idx, err := NewRunIndex(e.initCfg.maxRuns, e.initCfg.numSprigs, e.initCfg.tombstoneTTLSec)
	if err != nil {
		_ = alloc.Close()
		return err
	}
	idemCap := e.initCfg.maxIdemEntries
	if idemCap == 0 {
		idemCap = defaultAuxCapForMaxRuns(e.initCfg.maxRuns)
	}
	idem, err := newIdemStoreWithCap(idemCap, e.keyTTL)
	if err != nil {
		_ = idx.Close()
		_ = alloc.Close()
		return err
	}
	claimCap := e.initCfg.maxClaimEntries
	if claimCap == 0 {
		claimCap = defaultAuxCapForMaxRuns(e.initCfg.maxRuns)
	}
	claims, err := newClaimStoreWithCap(claimCap, e.claimTTL)
	if err != nil {
		_ = idem.Close()
		_ = idx.Close()
		_ = alloc.Close()
		return err
	}
	if e.initCfg.preFault {
		idx.PreFault()
		idem.PreFault()
		claims.PreFault()
	}
	if e.claims != nil {
		claims.advanceNextToken(e.claims.nextToken.Load())
	}
	if e.cold != nil || e.wal != nil {
		idx.CanReclaimTombstone = e.canReclaimTombstone
	} else {
		idx.CanReclaimTombstone = e.userCanReclaimTomb
	}

	oldAlloc := e.alloc
	oldIdx := e.index
	oldIdem := e.idem
	oldClaims := e.claims

	e.alloc = alloc
	e.index = idx
	e.idem = idem
	e.claims = claims

	e.tombMu.Lock()
	e.unpersistedColdDeletes = make(map[ulid.ULID][]unpersistedColdDelete)
	e.coldDeletesAwaitingCommit = nil
	e.tombMu.Unlock()

	e.pendingClaimReleaseMu.Lock()
	e.pendingClaimReleases = make(map[uint64]int)
	e.claimReleasesAwaitingCommit = nil
	e.pendingClaimReleaseOverrides = nil
	e.spillingReleaseLSNs = nil
	if e.claimReleaseWaitCh != nil {
		close(e.claimReleaseWaitCh)
		e.claimReleaseWaitCh = nil
	}
	e.pendingClaimReleaseMu.Unlock()

	e.recentDelMu.Lock()
	e.recentDeletes = nil
	e.recentDelMu.Unlock()

	e.catchupColdFlushedLSN = nil
	e.catchupColdMaxFlushedLSN = 0
	clear(e.pendingReplicated)
	e.pendingReplicated = nil
	e.pendingMinLSN.Store(0)

	if oldIdx != nil {
		_ = oldIdx.Close()
	}
	if oldAlloc != nil {
		_ = oldAlloc.Close()
	}
	if oldIdem != nil {
		_ = oldIdem.Close()
	}
	if oldClaims != nil {
		_ = oldClaims.Close()
	}
	return nil
}

// ResetFromColdSnapshot resets all in-memory hot state, reloads cold blocks and
// aux spill segments from disk, appends a durable RecShardReset(shardID, term,
// snapLSN, prefixHash) to the WAL, removes the install-in-progress marker, and
// repopulates RunIndex from the newly installed cold snapshot.
func (e *Engine) ResetFromColdSnapshot(term, snapLSN, prefixHash uint64) error {
	e.broadcastCommitWaiters()
	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	e.lifecycleMu.LockAll()
	defer e.lifecycleMu.UnlockAll()
	if e.closed.Load() {
		return ErrEngineClosed
	}

	e.recentDelMu.Lock()
	prevRecentDeletes := e.recentDeletes
	e.recentDelMu.Unlock()

	if err := e.resetInMemoryStateAllLocked(); err != nil {
		return fmt.Errorf("engine: reset in-memory state: %w", err)
	}
	e.coldMaxFlushedLSN.Store(0)
	e.auxSpillMaxLSN.Store(0)

	if e.auxSpill != nil {
		if err := e.auxSpill.Reload(); err != nil {
			return fmt.Errorf("engine: reload aux spill: %w", err)
		}
		e.claims.advanceNextToken(e.auxSpill.MaxClaimToken())
	}
	e.seedClaimNextToken()

	var (
		coldFlushedLSN map[ulid.ULID]uint64
		coldIdems      []coldRecoveredIdem
	)
	if e.cold != nil {
		var err error
		coldFlushedLSN, _, coldIdems, err = e.recoverFromCold()
		if err != nil {
			return fmt.Errorf("engine: reload cold snapshot: %w", err)
		}
	}

	if err := e.restoreColdRecoveredIdems(coldIdems, nil); err != nil {
		return err
	}

	// Preserve recent delete entries for runs that are not live in the newly
	// installed snapshot so a follower promoted soon after catchup can still
	// re-emit idempotency tombstones, while discarding any uncommitted delete
	// for a run that remains live in the snapshot.
	if len(prevRecentDeletes) > 0 {
		var kept []DeletedTombstoneInfo
		for _, item := range prevRecentDeletes {
			if ent, found := e.index.Lookup(item.RunID); found && ent.IsLive() {
				continue
			}
			kept = append(kept, item)
		}
		if len(kept) > 0 {
			e.recentDelMu.Lock()
			e.recentDeletes = kept
			e.recentDelMu.Unlock()
		}
	}

	// Preserve cold flushed LSNs that advance past snapLSN so subsequent
	// catchup WAL replay via ApplyReplicated never double-applies
	// non-idempotent mutations (such as IncrementMetadataSize) already captured
	// in the cold snapshot.
	e.retainCatchupColdDedup(snapLSN, coldFlushedLSN)

	var resetCkpt uint64
	if snapLSN > 0 {
		resetCkpt = snapLSN + 1
	}
	if e.walCoord != nil {
		// Lower the coordinator checkpoint before AppendShardReset so a
		// concurrent NodeWALCoordinator.Reclaim cannot overwrite wal.ckpt
		// back up to a stale pre-reset LSN.
		e.walCoord.ResetShardCheckpoint(e.shardID, resetCkpt)
	}
	if e.wal != nil {
		if err := e.wal.AppendShardReset(e.shardID, term, snapLSN, prefixHash); err != nil {
			return fmt.Errorf("engine: append shard reset: %w", err)
		}
		if snapLSN > 0 {
			if err := e.wal.PersistCommittedLSN(e.shardID, snapLSN); err != nil {
				return fmt.Errorf("engine: persist reset commit point: %w", err)
			}
		}
	}

	// Remove the crash marker only after cold reload, checkpoint reset, and
	// durable RecShardReset have all succeeded.
	if err := e.removeInstallMarker(); err != nil {
		return err
	}

	e.term.Store(term)
	e.committedLSN.Store(snapLSN)
	e.appliedLSN.Store(snapLSN)
	if snapLSN > 0 {
		advanceAtomicMax(&e.coldMaxFlushedLSN, snapLSN)
	}
	e.needsCatchup.Store(false)
	e.broadcastCommitWaiters()
	e.snapshotInstalling.Store(false)
	return nil
}

// RebuildFromWAL clears in-memory hot state, reloads cold blocks and aux spill
// segments from disk, and replays this shard's WAL records strictly up to
// maxLSN (when maxLSN == 0, replays zero WAL records so any uncommitted writes
// above LSN 0 are dropped cleanly), updating committedLSN and term.
func (e *Engine) RebuildFromWAL(maxLSN uint64) error {
	return e.rebuildFromWAL(maxLSN, true)
}

// RebuildFromWALAll clears in-memory hot state, reloads cold blocks and aux
// spill segments from disk, and replays all retained WAL records for this shard
// without an upper LSN cap.
func (e *Engine) RebuildFromWALAll() error {
	return e.rebuildFromWAL(0, false)
}

func (e *Engine) rebuildFromWAL(maxLSN uint64, bounded bool) error {
	e.broadcastCommitWaiters()
	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	e.lifecycleMu.LockAll()
	defer e.lifecycleMu.UnlockAll()
	if e.closed.Load() {
		return ErrEngineClosed
	}

	// Reject bounded rollback before wiping in-memory state whenever cold or
	// auxSpill has already persisted records past maxLSN.
	if bounded {
		if flsn := e.coldMaxFlushedLSN.Load(); flsn > maxLSN {
			return e.refuseRollbackLocked(maxLSN, fmt.Errorf("%w: cold flushed lsn %d exceeds rollback lsn %d", ErrNeedCatchup, flsn, maxLSN))
		}
		if auxLSN := e.auxSpillMaxLSN.Load(); auxLSN > maxLSN {
			return e.refuseRollbackLocked(maxLSN, fmt.Errorf("%w: aux spill lsn %d exceeds rollback lsn %d", ErrNeedCatchup, auxLSN, maxLSN))
		}
		if e.wal != nil {
			if cp := e.wal.PersistedCommittedLSN(e.shardID); cp > maxLSN {
				return e.refuseRollbackLocked(maxLSN, fmt.Errorf("%w: persisted commit lsn %d exceeds rollback lsn %d", ErrNeedCatchup, cp, maxLSN))
			}
		}
	}

	rebuilt := false
	defer func() {
		if !rebuilt {
			e.needsCatchup.Store(true)
		}
	}()

	if err := e.resetInMemoryStateAllLocked(); err != nil {
		return fmt.Errorf("engine: reset in-memory state: %w", err)
	}

	if e.auxSpill != nil {
		if err := e.auxSpill.Reload(); err != nil {
			return fmt.Errorf("engine: reload aux spill: %w", err)
		}
		e.claims.advanceNextToken(e.auxSpill.MaxClaimToken())
	}

	var (
		coldFlushedLSN map[ulid.ULID]uint64
		coldIdems      []coldRecoveredIdem
	)
	if e.cold != nil {
		var err error
		coldFlushedLSN, _, coldIdems, err = e.recoverFromCold()
		if err != nil {
			return fmt.Errorf("engine: cold recovery during rebuild: %w", err)
		}
		if bounded {
			var coldRecoveredMaxLSN uint64
			for _, flsn := range coldFlushedLSN {
				if flsn > coldRecoveredMaxLSN {
					coldRecoveredMaxLSN = flsn
				}
			}
			if coldRecoveredMaxLSN > maxLSN {
				return e.refuseRollbackLocked(maxLSN, fmt.Errorf("%w: recovered cold lsn %d exceeds rollback lsn %d", ErrNeedCatchup, coldRecoveredMaxLSN, maxLSN))
			}
		}
	}

	e.replayActive.Add(1)
	defer e.replayActive.Add(-1)

	deletedInWAL := make(map[ulid.ULID]struct{})
	var lastReplayedLSN uint64
	if e.wal != nil {
		if err := e.wal.Flush(); err != nil {
			return fmt.Errorf("engine: flush wal before rebuild: %w", err)
		}
		if !bounded || maxLSN > 0 {
			ctx := context.Background()
			releasedClaims := make(map[claimReleaseKey]struct{})
			fromLSN := e.wal.Checkpoint(e.shardID)
			replayCap := uint64(0)
			if bounded {
				replayCap = maxLSN
			}
			// with commit tracking a rebuild keeps the old commit point, so it
			// replays the records above it as uncommitted, the same as a restart.
			e.inWALRecovery.Store(true)
			err := e.wal.ReplayShardRange(e.shardID, fromLSN, replayCap, func(rec wal.Record) error {
				if rec.LSN > lastReplayedLSN {
					lastReplayedLSN = rec.LSN
				}
				return e.applyWALRecord(ctx, rec, coldFlushedLSN, releasedClaims, deletedInWAL, true, true)
			})
			e.inWALRecovery.Store(false)
			if err != nil {
				return fmt.Errorf("engine: replay wal during rebuild: %w", err)
			}
		}
	}

	if err := e.restoreColdRecoveredIdems(coldIdems, deletedInWAL); err != nil {
		return err
	}
	e.seedClaimNextToken()

	var endLSN uint64
	if bounded {
		// maxLSN is a truncation anchor and not a commit point.  replayed
		// records above the old commit point stay uncommitted until a later
		// batch from the primary commits past them.
		endLSN = maxLSN
		e.committedLSN.Store(min(e.committedLSN.Load(), maxLSN))
	} else {
		endLSN = max(lastReplayedLSN, e.shardDurableLSN())
		commitLSN := endLSN
		if e.commitTrackingEnabled.Load() {
			commitLSN = min(e.committedLSN.Load(), endLSN)
		}
		if commitLSN > 0 {
			e.committedLSN.Store(commitLSN)
			if e.wal != nil {
				e.wal.RecordCommittedLSN(e.shardID, commitLSN)
			}
		} else {
			e.committedLSN.Store(0)
		}
	}
	e.appliedLSN.Store(endLSN)
	e.retainCatchupColdDedup(endLSN, coldFlushedLSN)
	if e.walCoord != nil {
		var ckpt uint64
		if !bounded || maxLSN > 0 {
			if e.wal != nil {
				ckpt = e.wal.Checkpoint(e.shardID)
			}
			if bounded && ckpt > maxLSN+1 {
				ckpt = maxLSN + 1
			}
			if cpLSN := e.checkpointLSNUnlocked(); cpLSN < ckpt {
				ckpt = cpLSN
			}
		}
		e.walCoord.ResetShardCheckpoint(e.shardID, ckpt)
	}
	rebuilt = true
	e.broadcastCommitWaiters()
	return nil
}

// DrainBufferedHotRuns flushes staged WAL records and drains live hot /
// ColdWithHotDelta runs to cold blocks, pacing writes through limiter (when
// non-nil) with lifecycleMu released across pacing waits so Close,
// AppendTermBarrier, and ResetFromColdSnapshot are never stalled.
func (e *Engine) DrainBufferedHotRuns(ctx context.Context, limiter *wal.DrainLimiter) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if e.persistencePaused() {
		return 0, nil
	}
	lcLocked := false
	lockLC := func() error {
		e.lifecycleMu.RLock(0)
		lcLocked = true
		if e.closed.Load() {
			return ErrEngineClosed
		}
		return nil
	}
	unlockLC := func() {
		if lcLocked {
			lcLocked = false
			e.lifecycleMu.RUnlock(0)
		}
	}
	defer unlockLC()

	if err := lockLC(); err != nil {
		return 0, err
	}
	if e.persistencePaused() {
		return 0, nil
	}
	if e.wal != nil {
		if err := e.wal.Flush(); err != nil {
			return 0, err
		}
	}
	if e.cold == nil {
		return 0, nil
	}

	type drainCand struct {
		runID     ulid.ULID
		sizeBytes int64
	}
	var cands []drainCand
	if spPtr := e.index.sprigs.Load(); spPtr != nil {
		sprigs := *spPtr
		for i := range sprigs {
			sp := &sprigs[i]
			sp.mu.RLock()
			limit := int(sp.bumpSlot)
			if limit > len(sp.entries) {
				limit = len(sp.entries)
			}
			for slot := 0; slot < limit; slot++ {
				ent := &sp.entries[slot]
				if ent.TierState != TierHot && ent.TierState != TierColdWithHotDelta {
					continue
				}
				sz := int64(ent.StateSize)
				if sz < cold.PageSize {
					sz = cold.PageSize
				}
				cands = append(cands, drainCand{
					runID:     ulid.ULID(ent.RunID),
					sizeBytes: sz,
				})
			}
			sp.mu.RUnlock()
		}
	}

	const batchRuns = 64
	flushedTotal := 0
	for i := 0; i < len(cands); i += batchRuns {
		if err := ctx.Err(); err != nil {
			return flushedTotal, err
		}
		end := i + batchRuns
		if end > len(cands) {
			end = len(cands)
		}
		ids := make([]ulid.ULID, end-i)
		var batchBytes int64
		for j := i; j < end; j++ {
			ids[j-i] = cands[j].runID
			batchBytes += cands[j].sizeBytes
		}
		n, err := e.flushRunsBatch(ids, false, 0, 0)
		flushedTotal += n
		if err != nil {
			return flushedTotal, err
		}
		if limiter != nil && n > 0 {
			unlockLC()
			if err := limiter.Wait(ctx, batchBytes); err != nil {
				return flushedTotal, err
			}
			if err := lockLC(); err != nil {
				return flushedTotal, err
			}
			if e.persistencePaused() {
				return flushedTotal, nil
			}
		}
	}
	return flushedTotal, nil
}

// --- Atomic Composite Record Section Snapshot ---

// LoadSections acquires the record's sprig lock once, enforces committed
// visibility via waitSlotCommitted, returns statestore.ErrNotFound consistently
// when the record is missing (regardless of mask bits), and gathers all
// requested sections alongside CommittedLSN in a single tear-free view.
//
// On cold records, requests restricted to Page-0 fields (SectionMeta,
// SectionPending, SectionMailboxWaits, and inline SectionOrder) issue only a
// single 4 KiB metadata Pread without reading the cold record body.
func (e *Engine) LoadSections(ctx context.Context, id ulid.ULID, mask statestore.SectionMask) (statestore.RecordSections, error) {
	hint := uint32(e.index.SprigFor(id))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return statestore.RecordSections{}, ErrEngineClosed
	}

	for {
		sp, bi, ok := e.index.tryRLockSprig(id)
		if !ok {
			return statestore.RecordSections{}, ErrEngineClosed
		}
		slot, ent, found := sp.findLocked(bi, id)
		if waited, err := e.waitSlotCommitted(ctx, hint, sp, slot, found); err != nil {
			return statestore.RecordSections{}, err
		} else if waited {
			continue
		}
		if !found || !ent.IsLive() {
			sp.mu.RUnlock()
			return statestore.RecordSections{}, statestore.ErrNotFound
		}

		runLSN := e.CommittedLSN()
		tier := ent.TierState
		coldLoc := cold.ColdLoc(ent.ColdLoc)

		// Pure hot record (or first-time flushing record with no cold base yet).
		if tier == TierHot || (tier == TierFlushing && coldLoc.IsZero()) {
			snap, err := e.loadHotSectionsLocked(ent, mask, runLSN, hint)
			sp.mu.RUnlock()
			return snap, err
		}

		// Pure cold record: immutable on disk, use Page-0 fast path when possible.
		if tier == TierCold {
			sp.mu.RUnlock()
			if mask == 0 {
				return statestore.RecordSections{RunLSN: runLSN}, nil
			}
			snap, err := e.loadColdSections(coldLoc, mask, runLSN)
			if errors.Is(err, cold.ErrInvalidColdLoc) {
				continue
			}
			return snap, err
		}

		// TierColdWithHotDelta (or TierFlushing from TierColdWithHotDelta):
		// capture all hot-delta sections under this single sprig RLock, then read
		// the immutable cold base outside the sprig lock only when needed.
		hotSnap, hasColdStepInputs, err := e.loadHotDeltaSectionsLocked(ent, mask, runLSN, hint)
		sp.mu.RUnlock()
		if err != nil {
			return statestore.RecordSections{}, err
		}

		needColdBody := mask&(statestore.SectionEvents|statestore.SectionItems) != 0 ||
			(mask&statestore.SectionItemInputs != 0 && hasColdStepInputs)
		needColdOrder := mask&statestore.SectionOrder != 0

		if !needColdBody && !needColdOrder {
			return hotSnap, nil
		}

		// Fast path when only Order needs the cold base: read Page 0 / inline stack.
		if !needColdBody && needColdOrder {
			baseOrder, err := e.loadColdBaseOrder(coldLoc)
			if errors.Is(err, cold.ErrInvalidColdLoc) {
				continue
			}
			if err != nil {
				return statestore.RecordSections{}, err
			}
			merged := make([]string, 0, len(baseOrder)+len(hotSnap.Order))
			merged = append(merged, baseOrder...)
			merged = append(merged, hotSnap.Order...)
			hotSnap.Order = merged
			return hotSnap, nil
		}

		coldRun, err := e.coldReadRun(coldLoc)
		if errors.Is(err, cold.ErrInvalidColdLoc) {
			continue
		}
		if err != nil {
			return statestore.RecordSections{}, err
		}
		if err := mergeColdBaseIntoSections(&hotSnap, coldRun, mask, hasColdStepInputs); err != nil {
			return statestore.RecordSections{}, err
		}
		return hotSnap, nil
	}
}

func (e *Engine) loadHotSectionsLocked(ent *RunIndexEntry, mask statestore.SectionMask, runLSN uint64, hint uint32) (statestore.RecordSections, error) {
	snap := statestore.RecordSections{RunLSN: runLSN}
	if mask == 0 {
		return snap, nil
	}
	headH, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return statestore.RecordSections{}, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return statestore.RecordSections{}, err
	}

	if mask&statestore.SectionMeta != 0 {
		rm, err := e.loadRecordMetaLocked(headChunk, &hdr, hint)
		if err != nil {
			return statestore.RecordSections{}, err
		}
		snap.Meta = rm
	}
	if mask&statestore.SectionEvents != 0 {
		evts, err := e.loadEventsLocked(headH, hint)
		if err != nil {
			return statestore.RecordSections{}, err
		}
		snap.Events = evts
	}
	if mask&statestore.SectionItems != 0 {
		items, err := e.loadMergedStepsLocked(headH, hint)
		if err != nil {
			return statestore.RecordSections{}, err
		}
		snap.Items = items
	}
	if mask&statestore.SectionItemInputs != 0 {
		if hdr.StepInputsHandle == InvalidHandle {
			snap.ItemInputs = map[string][]byte{}
		} else {
			buf, err := readBlobChain(e.alloc, hdr.StepInputsHandle, hint)
			if err != nil {
				return statestore.RecordSections{}, err
			}
			inputs, err := decodeStepInputs(buf)
			if err != nil {
				return statestore.RecordSections{}, err
			}
			snap.ItemInputs = inputs
		}
	}
	if mask&statestore.SectionOrder != 0 {
		order, err := e.readStackFromHeadLocked(headChunk, &hdr, hint)
		if err != nil {
			return statestore.RecordSections{}, err
		}
		snap.Order = order
	}
	if mask&statestore.SectionPending != 0 {
		pend, err := e.readPendingLocked(headChunk, &hdr, hint)
		if err != nil {
			return statestore.RecordSections{}, err
		}
		snap.Pending = pend
	}
	if mask&statestore.SectionSubRecords != 0 {
		subs, err := e.loadSubRecordsSliceFromHeaderLocked(&hdr, hint)
		if err != nil {
			return statestore.RecordSections{}, err
		}
		snap.SubRecords = subs
	}
	if mask&statestore.SectionSubRecordsMeta != 0 {
		sm, err := e.loadSubRecordsMetaSliceFromHeaderLocked(&hdr, hint)
		if err != nil {
			return statestore.RecordSections{}, err
		}
		snap.SubRecordsMeta = sm
	}
	if mask&statestore.SectionMailboxWaits != 0 {
		if hdr.InboxHandle != InvalidHandle {
			ist, err := e.loadMailboxLocked(&hdr, hint)
			if err != nil {
				return statestore.RecordSections{}, err
			}
			snap.MailboxWaits = storedMailboxToWaitSet(ist)
		}
	}
	return snap, nil
}

func (e *Engine) loadHotDeltaSectionsLocked(ent *RunIndexEntry, mask statestore.SectionMask, runLSN uint64, hint uint32) (statestore.RecordSections, bool, error) {
	snap := statestore.RecordSections{RunLSN: runLSN}
	if mask == 0 {
		return snap, false, nil
	}
	headH, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return statestore.RecordSections{}, false, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return statestore.RecordSections{}, false, err
	}
	hasColdStepInputs := hdr.Flags&hdrFlagColdHasStepInputs != 0

	if mask&statestore.SectionMeta != 0 {
		rm, err := e.loadRecordMetaLocked(headChunk, &hdr, hint)
		if err != nil {
			return statestore.RecordSections{}, false, err
		}
		snap.Meta = rm
	}
	if mask&statestore.SectionItems != 0 {
		deltaItems, err := e.loadMergedStepsLocked(headH, hint)
		if err != nil {
			return statestore.RecordSections{}, false, err
		}
		snap.Items = deltaItems
	}
	if mask&statestore.SectionItemInputs != 0 && !hasColdStepInputs {
		snap.ItemInputs = map[string][]byte{}
	}
	if mask&statestore.SectionOrder != 0 {
		deltaOrder, err := e.readStackFromHeadLocked(headChunk, &hdr, hint)
		if err != nil {
			return statestore.RecordSections{}, false, err
		}
		snap.Order = deltaOrder
	}
	if mask&statestore.SectionPending != 0 {
		pend, err := e.readPendingLocked(headChunk, &hdr, hint)
		if err != nil {
			return statestore.RecordSections{}, false, err
		}
		snap.Pending = pend
	}
	if mask&statestore.SectionSubRecords != 0 {
		subs, err := e.loadSubRecordsSliceFromHeaderLocked(&hdr, hint)
		if err != nil {
			return statestore.RecordSections{}, false, err
		}
		snap.SubRecords = subs
	}
	if mask&statestore.SectionSubRecordsMeta != 0 {
		sm, err := e.loadSubRecordsMetaSliceFromHeaderLocked(&hdr, hint)
		if err != nil {
			return statestore.RecordSections{}, false, err
		}
		snap.SubRecordsMeta = sm
	}
	if mask&statestore.SectionMailboxWaits != 0 {
		if hdr.InboxHandle != InvalidHandle {
			ist, err := e.loadMailboxLocked(&hdr, hint)
			if err != nil {
				return statestore.RecordSections{}, false, err
			}
			snap.MailboxWaits = storedMailboxToWaitSet(ist)
		}
	}
	return snap, hasColdStepInputs, nil
}

func (e *Engine) loadSubRecordsSliceFromHeaderLocked(hdr *hotRunHeader, hint uint32) ([]statestore.SubRecord, error) {
	if hdr.DefersHandle == InvalidHandle {
		return nil, nil
	}
	buf, err := readBlobChain(e.alloc, hdr.DefersHandle, hint)
	if err != nil {
		return nil, err
	}
	subs, err := decodeStoredSubRecords(buf)
	if err != nil {
		return nil, err
	}
	out := make([]statestore.SubRecord, 0, len(subs))
	for _, sr := range subs {
		var payload []byte
		if sr.PayloadHandle != InvalidHandle {
			payload, err = readBlobChain(e.alloc, sr.PayloadHandle, hint)
			if err != nil {
				return nil, err
			}
		}
		var meta []byte
		if sr.HasMeta && len(sr.Meta) > 0 {
			meta = append([]byte(nil), sr.Meta...)
		}
		out = append(out, statestore.SubRecord{
			Key:     sr.Key,
			Label:   sr.Label,
			Status:  sr.Status,
			Meta:    meta,
			Payload: payload,
		})
	}
	return out, nil
}

func (e *Engine) loadSubRecordsMetaSliceFromHeaderLocked(hdr *hotRunHeader, hint uint32) ([]statestore.SubRecordMeta, error) {
	if hdr.DefersHandle == InvalidHandle {
		return nil, nil
	}
	buf, err := readBlobChain(e.alloc, hdr.DefersHandle, hint)
	if err != nil {
		return nil, err
	}
	subs, err := decodeStoredSubRecords(buf)
	if err != nil {
		return nil, err
	}
	out := make([]statestore.SubRecordMeta, 0, len(subs))
	for _, sr := range subs {
		var meta []byte
		if sr.HasMeta && len(sr.Meta) > 0 {
			meta = append([]byte(nil), sr.Meta...)
		}
		out = append(out, statestore.SubRecordMeta{
			Key:     sr.Key,
			Label:   sr.Label,
			Status:  sr.Status,
			HasMeta: sr.HasMeta && len(meta) > 0,
			Meta:    meta,
		})
	}
	return out, nil
}

func (e *Engine) loadColdBaseOrder(loc cold.ColdLoc) ([]string, error) {
	if e.cold == nil {
		return nil, ErrColdNotConfigured
	}
	rawMeta, err := e.coldReadMetadata(loc)
	if err != nil {
		return nil, err
	}
	cm, err := decodeColdMetaBytes(rawMeta.MetaBytes)
	if err != nil {
		return nil, err
	}
	if cm.ColdFlags&coldMetaFlagInlineStack != 0 {
		if len(cm.InlineStack) == 0 {
			return []string{}, nil
		}
		return cm.InlineStack, nil
	}
	stack, err := e.coldReadStack(loc)
	if err != nil {
		return nil, err
	}
	if stack == nil {
		return []string{}, nil
	}
	return stack, nil
}

func (e *Engine) loadColdSections(loc cold.ColdLoc, mask statestore.SectionMask, runLSN uint64) (statestore.RecordSections, error) {
	if e.cold == nil {
		return statestore.RecordSections{}, ErrColdNotConfigured
	}
	snap := statestore.RecordSections{RunLSN: runLSN}

	// Page-0-only fast path: Meta, Pending, MailboxWaits, and inline Order require
	// only a single 4 KiB ReadMeta Pread.
	const page0Mask = statestore.SectionMeta | statestore.SectionOrder | statestore.SectionPending | statestore.SectionMailboxWaits
	if mask&^page0Mask == 0 {
		rawMeta, err := e.coldReadMetadata(loc)
		if err != nil {
			return statestore.RecordSections{}, err
		}
		cm, err := decodeColdMetaBytes(rawMeta.MetaBytes)
		if err != nil {
			return statestore.RecordSections{}, err
		}
		if mask&statestore.SectionMeta != 0 {
			rm, err := coldMetaToRecordMeta(cm)
			if err != nil {
				return statestore.RecordSections{}, err
			}
			snap.Meta = rm
		}
		if mask&statestore.SectionOrder != 0 {
			if cm.ColdFlags&coldMetaFlagInlineStack != 0 {
				if len(cm.InlineStack) == 0 {
					snap.Order = []string{}
				} else {
					snap.Order = append([]string(nil), cm.InlineStack...)
				}
			} else {
				stack, err := e.coldReadStack(loc)
				if err != nil {
					return statestore.RecordSections{}, err
				}
				if stack == nil {
					stack = []string{}
				}
				snap.Order = stack
			}
		}
		if mask&statestore.SectionPending != 0 {
			if len(cm.Pending) == 0 {
				snap.Pending = []string{}
			} else {
				pend, err := decodePendingSet(cm.Pending)
				if err != nil {
					return statestore.RecordSections{}, err
				}
				snap.Pending = pend
			}
		}
		if mask&statestore.SectionMailboxWaits != 0 {
			if len(cm.Inbox) > 0 {
				ist, err := decodeMailboxState(cm.Inbox)
				if err != nil {
					return statestore.RecordSections{}, err
				}
				snap.MailboxWaits = storedMailboxToWaitSet(ist)
			}
		}
		return snap, nil
	}

	// SubRecord-only fast path: read only the cold sub-record section.
	const subMask = statestore.SectionSubRecords | statestore.SectionSubRecordsMeta
	if mask&^subMask == 0 {
		buf, err := e.coldReadDefers(loc)
		if err != nil {
			return statestore.RecordSections{}, err
		}
		if len(buf) > 0 {
			entries, err := decodeColdSubRecords(buf)
			if err != nil {
				return statestore.RecordSections{}, err
			}
			if mask&statestore.SectionSubRecords != 0 {
				snap.SubRecords = coldSubRecordsToSlice(entries)
			}
			if mask&statestore.SectionSubRecordsMeta != 0 {
				snap.SubRecordsMeta = coldSubRecordsMetaToSlice(entries)
			}
		}
		return snap, nil
	}

	// ItemInputs-only fast path: check Page 0 HasStepInputs flag before reading StepInputs.
	if mask == statestore.SectionItemInputs {
		inputs, err := e.loadColdStepInputs(loc)
		if err != nil {
			return statestore.RecordSections{}, err
		}
		snap.ItemInputs = inputs
		return snap, nil
	}

	// Full cold record read when Events, Items, or mixed body sections are requested.
	run, err := e.coldReadRun(loc)
	if err != nil {
		return statestore.RecordSections{}, err
	}
	var cm *decodedColdMeta
	var cmDecoded bool
	decodeCM := func() error {
		if cmDecoded {
			return nil
		}
		var dErr error
		cm, dErr = decodeColdMetaBytes(run.MetaBytes)
		if dErr != nil {
			return dErr
		}
		cmDecoded = true
		return nil
	}

	if mask&statestore.SectionMeta != 0 {
		if err := decodeCM(); err != nil {
			return statestore.RecordSections{}, err
		}
		rm, err := coldMetaToRecordMeta(cm)
		if err != nil {
			return statestore.RecordSections{}, err
		}
		snap.Meta = rm
	}
	if mask&statestore.SectionEvents != 0 {
		evts, err := decodeEvents(run.EventsBytes)
		if err != nil {
			return statestore.RecordSections{}, err
		}
		snap.Events = evts
	}
	if mask&statestore.SectionItems != 0 {
		items := make(map[string][]byte, len(run.Steps))
		if err := mergeColdRunStepsInto(run, items); err != nil {
			return statestore.RecordSections{}, err
		}
		snap.Items = items
	}
	if mask&statestore.SectionItemInputs != 0 {
		if len(run.StepInBytes) == 0 {
			snap.ItemInputs = map[string][]byte{}
		} else {
			inputs, err := decodeStepInputs(run.StepInBytes)
			if err != nil {
				return statestore.RecordSections{}, err
			}
			snap.ItemInputs = inputs
		}
	}
	if mask&statestore.SectionOrder != 0 {
		order := make([]string, len(run.StackIDs))
		copy(order, run.StackIDs)
		snap.Order = order
	}
	if mask&statestore.SectionPending != 0 {
		if err := decodeCM(); err != nil {
			return statestore.RecordSections{}, err
		}
		if len(cm.Pending) == 0 {
			snap.Pending = []string{}
		} else {
			pend, err := decodePendingSet(cm.Pending)
			if err != nil {
				return statestore.RecordSections{}, err
			}
			snap.Pending = pend
		}
	}
	if mask&(statestore.SectionSubRecords|statestore.SectionSubRecordsMeta) != 0 && len(run.DeferBytes) > 0 {
		entries, err := decodeColdSubRecords(run.DeferBytes)
		if err != nil {
			return statestore.RecordSections{}, err
		}
		if mask&statestore.SectionSubRecords != 0 {
			snap.SubRecords = coldSubRecordsToSlice(entries)
		}
		if mask&statestore.SectionSubRecordsMeta != 0 {
			snap.SubRecordsMeta = coldSubRecordsMetaToSlice(entries)
		}
	}
	if mask&statestore.SectionMailboxWaits != 0 {
		if err := decodeCM(); err != nil {
			return statestore.RecordSections{}, err
		}
		if len(cm.Inbox) > 0 {
			ist, err := decodeMailboxState(cm.Inbox)
			if err != nil {
				return statestore.RecordSections{}, err
			}
			snap.MailboxWaits = storedMailboxToWaitSet(ist)
		}
	}
	return snap, nil
}

func coldSubRecordsToSlice(entries []coldSubRecordEntry) []statestore.SubRecord {
	out := make([]statestore.SubRecord, 0, len(entries))
	for _, cs := range entries {
		var payload []byte
		if len(cs.Payload) > 0 {
			payload = append([]byte(nil), cs.Payload...)
		}
		var meta []byte
		if cs.HasMeta && len(cs.Meta) > 0 {
			meta = append([]byte(nil), cs.Meta...)
		}
		out = append(out, statestore.SubRecord{
			Key:     cs.Key,
			Label:   cs.Label,
			Status:  cs.Status,
			Meta:    meta,
			Payload: payload,
		})
	}
	return out
}

func coldSubRecordsMetaToSlice(entries []coldSubRecordEntry) []statestore.SubRecordMeta {
	out := make([]statestore.SubRecordMeta, 0, len(entries))
	for _, cs := range entries {
		var meta []byte
		if cs.HasMeta && len(cs.Meta) > 0 {
			meta = append([]byte(nil), cs.Meta...)
		}
		out = append(out, statestore.SubRecordMeta{
			Key:     cs.Key,
			Label:   cs.Label,
			Status:  cs.Status,
			HasMeta: cs.HasMeta && len(meta) > 0,
			Meta:    meta,
		})
	}
	return out
}

func mergeColdBaseIntoSections(snap *statestore.RecordSections, coldRun *cold.ColdRunData, mask statestore.SectionMask, hasColdStepInputs bool) error {
	if mask&statestore.SectionEvents != 0 {
		evts, err := decodeEvents(coldRun.EventsBytes)
		if err != nil {
			return err
		}
		snap.Events = evts
	}
	if mask&statestore.SectionItems != 0 {
		merged := make(map[string][]byte, len(coldRun.Steps)+len(snap.Items))
		if err := mergeColdRunStepsInto(coldRun, merged); err != nil {
			return err
		}
		for k, v := range snap.Items {
			merged[k] = v
		}
		snap.Items = merged
	}
	if mask&statestore.SectionItemInputs != 0 && hasColdStepInputs {
		if len(coldRun.StepInBytes) == 0 {
			snap.ItemInputs = map[string][]byte{}
		} else {
			inputs, err := decodeStepInputs(coldRun.StepInBytes)
			if err != nil {
				return err
			}
			snap.ItemInputs = inputs
		}
	}
	if mask&statestore.SectionOrder != 0 {
		merged := make([]string, 0, len(coldRun.StackIDs)+len(snap.Order))
		merged = append(merged, coldRun.StackIDs...)
		merged = append(merged, snap.Order...)
		snap.Order = merged
	}
	return nil
}

// --- Batch Apply, Cold Dedup, Write Pause, Cold Delete, Claim Token, and Telemetry Helpers ---

func (e *Engine) retainCatchupColdDedup(
	watermarkLSN uint64,
	coldFlushedLSN map[ulid.ULID]uint64,
) {
	e.catchupColdFlushedLSN = nil
	e.catchupColdMaxFlushedLSN = 0

	var maxFlushed uint64
	if len(coldFlushedLSN) > 0 {
		filtered := make(map[ulid.ULID]uint64)
		for rid, flsn := range coldFlushedLSN {
			if flsn > watermarkLSN {
				filtered[rid] = flsn
				if flsn > maxFlushed {
					maxFlushed = flsn
				}
			}
		}
		if len(filtered) > 0 {
			e.catchupColdFlushedLSN = filtered
			e.catchupColdMaxFlushedLSN = maxFlushed
		}
	}
}

// walRecordRunID extracts the target RunID directly from a WAL record payload
// without full decoding. Returns ok=false for non-run records (such as term
// barriers, checkpoints, or finalization claims).
func walRecordRunID(rec wal.Record) (ulid.ULID, bool) {
	var off int
	switch rec.Type {
	case wal.RecCreateRun,
		wal.RecSaveStep,
		wal.RecSavePending,
		wal.RecUpdateMeta,
		wal.RecIncrementMetaSize,
		wal.RecDeleteRun,
		wal.RecMigrateRun:
		off = 1 + 8
	case wal.RecDeferOp, wal.RecInboxOp:
		off = 1 + 1 + 8
	default:
		return ulid.ULID{}, false
	}
	if len(rec.Payload) < off+16 || rec.Payload[0] != walPayloadVersion {
		return ulid.ULID{}, false
	}
	var rid ulid.ULID
	copy(rid[:], rec.Payload[off:off+16])
	return rid, true
}

func (e *Engine) beginApplyingBatch(recs []wal.Record) {
	e.applyingRunsMu.Lock()
	if e.applyingRuns == nil {
		e.applyingRuns = make(map[ulid.ULID]struct{}, len(recs))
	} else {
		clear(e.applyingRuns)
	}
	e.applyingAllRuns = false
	for _, rec := range recs {
		if rec.ShardID != e.shardID {
			continue
		}
		if rec.Type == wal.RecShardReset {
			e.applyingAllRuns = true
			break
		}
		if rid, ok := walRecordRunID(rec); ok {
			e.applyingRuns[rid] = struct{}{}
		}
	}
	e.applyingRunsMu.Unlock()

	e.applyBatchBaseLSN.Store(e.appliedLSN.Load())
	e.applyingBatch.Add(1)
}

func (e *Engine) finishApplyingBatch() {
	e.applyingBatch.Add(-1)
	e.applyingRunsMu.Lock()
	clear(e.applyingRuns)
	e.applyingAllRuns = false
	e.applyingRunsMu.Unlock()
	e.notifyApplyBatchDone()
}

func (e *Engine) isRunInApplyingBatch(runID ulid.ULID) bool {
	if e.applyingBatch.Load() == 0 {
		return false
	}
	e.applyingRunsMu.RLock()
	if e.applyingAllRuns {
		e.applyingRunsMu.RUnlock()
		return true
	}
	_, ok := e.applyingRuns[runID]
	e.applyingRunsMu.RUnlock()
	return ok
}

func (e *Engine) notifySnapshotPauseChanged() {
	if e.snapshotPauseCond == nil {
		return
	}
	e.snapshotPauseMu.Lock()
	e.snapshotPauseCond.Broadcast()
	e.snapshotPauseMu.Unlock()
}

func (e *Engine) waitSnapshotWritePause(ctx context.Context, rc *replayCtx, hint uint32) error {
	if rc != nil || e.snapshotPauseWrites.Load() == 0 {
		return nil
	}
	e.lifecycleMu.RUnlock(hint)
	var stopCh chan struct{}
	if ctx != nil && ctx.Done() != nil {
		stopCh = make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				e.notifySnapshotPauseChanged()
			case <-stopCh:
			}
		}()
	}
	e.snapshotPauseMu.Lock()
	for e.snapshotPauseWrites.Load() > 0 && !e.closed.Load() && !e.fenced.Load() && (ctx == nil || ctx.Err() == nil) {
		e.snapshotPauseCond.Wait()
	}
	e.snapshotPauseMu.Unlock()
	if stopCh != nil {
		close(stopCh)
	}
	e.lifecycleMu.RLock(hint)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if e.fenced.Load() {
		return ErrFenced
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

func (e *Engine) notifyApplyBatchDone() {
	if e.applyBatchCond == nil {
		return
	}
	e.applyBatchMu.Lock()
	e.applyBatchCond.Broadcast()
	e.applyBatchMu.Unlock()
}

func (e *Engine) waitApplyBatchDoneCtx(ctx context.Context) error {
	if e.applyingBatch.Load() == 0 {
		return nil
	}
	if ctx != nil && ctx.Done() != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		stop := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				e.applyBatchMu.Lock()
				e.applyBatchCond.Broadcast()
				e.applyBatchMu.Unlock()
			case <-stop:
			}
		}()
		defer close(stop)
	}
	e.applyBatchMu.Lock()
	for e.applyingBatch.Load() > 0 && !e.closed.Load() && (ctx == nil || ctx.Err() == nil) {
		e.applyBatchCond.Wait()
	}
	e.applyBatchMu.Unlock()
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if ctx != nil {
		return ctx.Err()
	}
	return nil
}

func (e *Engine) notifyColdDeleteDone() {
	if e.coldDelCond == nil {
		return
	}
	e.coldDelMu.Lock()
	e.coldDelEpoch.Add(1)
	e.coldDelCond.Broadcast()
	e.coldDelMu.Unlock()
}

func (e *Engine) waitColdDeleteEpochCtx(ctx context.Context, epoch uint64) error {
	if ctx != nil && ctx.Done() != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		stop := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				e.coldDelMu.Lock()
				e.coldDelCond.Broadcast()
				e.coldDelMu.Unlock()
			case <-stop:
			}
		}()
		defer close(stop)
	}
	e.coldDelMu.Lock()
	for e.coldDelEpoch.Load() == epoch && e.inFlightColdDeletes.Load() > 0 && !e.closed.Load() && (ctx == nil || ctx.Err() == nil) {
		e.coldDelCond.Wait()
	}
	e.coldDelMu.Unlock()
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if ctx != nil {
		return ctx.Err()
	}
	return nil
}

// seedClaimNextToken floors the finalization claim fencing token generator at
// the engine clock's current Unix nanosecond timestamp so tokens never repeat
// across restarts even after full WAL reclamation and claim expiry pruning.
func (e *Engine) seedClaimNextToken() {
	if e.claims == nil || e.clock == nil {
		return
	}
	if ns := e.clock.Now().UnixNano(); ns > 0 {
		e.claims.advanceNextToken(uint64(ns))
	}
}

const telemetryWindowSize = 64

// latencyRing is a fixed-size, lock-free sliding window for computing P99
// latency in microseconds with zero heap allocations.
type latencyRing struct {
	samples [telemetryWindowSize]atomic.Uint64
	count   atomic.Uint64
}

func (r *latencyRing) recordUS(us uint64) {
	idx := r.count.Add(1) - 1
	r.samples[idx%telemetryWindowSize].Store(us)
}

func (r *latencyRing) p99US() uint64 {
	n := r.count.Load()
	if n == 0 {
		return 0
	}
	size := int(n)
	if size > telemetryWindowSize {
		size = telemetryWindowSize
	}
	var buf [telemetryWindowSize]uint64
	for i := 0; i < size; i++ {
		buf[i] = r.samples[i].Load()
	}
	// Stack-allocated insertion sort over <= 64 samples (zero allocations).
	for i := 1; i < size; i++ {
		v := buf[i]
		j := i - 1
		for j >= 0 && buf[j] > v {
			buf[j+1] = buf[j]
			j--
		}
		buf[j+1] = v
	}
	p99Idx := (size*99+99)/100 - 1
	if p99Idx < 0 {
		p99Idx = 0
	}
	if p99Idx >= size {
		p99Idx = size - 1
	}
	return buf[p99Idx]
}

// EngineTelemetry captures point-in-time storage latency and active mutation
// depth for slow-primary detection.
type EngineTelemetry struct {
	LocalApplyP99US uint64
	DiskReadP99US   uint64
	QueueDepth      uint32
}

// Telemetry returns a point-in-time snapshot of local mutation apply P99
// latency, cold disk read P99 latency, and active in-flight mutation count.
func (e *Engine) Telemetry() EngineTelemetry {
	depth := e.inFlightMutations.Load()
	if depth < 0 {
		depth = 0
	}
	return EngineTelemetry{
		LocalApplyP99US: e.applyLatency.p99US(),
		DiskReadP99US:   e.coldReadLatency.p99US(),
		QueueDepth:      uint32(depth),
	}
}

func (e *Engine) recordDurationUS(ring *latencyRing, start time.Duration) {
	d := e.clock.MonoNow() - start
	if d < 0 {
		d = 0
	}
	ring.recordUS(uint64(d / time.Microsecond))
}

func (e *Engine) endPrimaryMutation(startMono time.Duration) {
	e.inFlightMutations.Add(-1)
	e.recordDurationUS(&e.applyLatency, startMono)
}

func (e *Engine) coldReadRun(loc cold.ColdLoc) (*cold.ColdRunData, error) {
	start := e.clock.MonoNow()
	run, err := e.cold.ReadRun(loc)
	e.recordDurationUS(&e.coldReadLatency, start)
	return run, err
}

func (e *Engine) coldReadMetadata(loc cold.ColdLoc) (*cold.ColdMeta, error) {
	start := e.clock.MonoNow()
	meta, err := e.cold.ReadMetadata(loc)
	e.recordDurationUS(&e.coldReadLatency, start)
	return meta, err
}

func (e *Engine) coldReadStepsWithIDs(loc cold.ColdLoc, stepIDs []string) ([]cold.ColdStep, error) {
	start := e.clock.MonoNow()
	steps, err := e.cold.ReadStepsWithIDs(loc, stepIDs)
	e.recordDurationUS(&e.coldReadLatency, start)
	return steps, err
}

func (e *Engine) coldReadStack(loc cold.ColdLoc) ([]string, error) {
	start := e.clock.MonoNow()
	stack, err := e.cold.ReadStack(loc)
	e.recordDurationUS(&e.coldReadLatency, start)
	return stack, err
}

func (e *Engine) coldReadStepInputs(loc cold.ColdLoc) ([]byte, error) {
	start := e.clock.MonoNow()
	raw, err := e.cold.ReadStepInputs(loc)
	e.recordDurationUS(&e.coldReadLatency, start)
	return raw, err
}

func (e *Engine) coldReadDefers(loc cold.ColdLoc) ([]byte, error) {
	start := e.clock.MonoNow()
	raw, err := e.cold.ReadDefers(loc)
	e.recordDurationUS(&e.coldReadLatency, start)
	return raw, err
}
