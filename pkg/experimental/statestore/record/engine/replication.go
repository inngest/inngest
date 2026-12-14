package engine

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// ErrFenced is returned by mutating Engine methods when the shard has been
// fenced (for example during leadership transfer or primary deposition).
// ErrMutationOutcomeUnknown wraps errors returned after a mutation has already
// been staged to the WAL so callers know non-idempotent operations must not be
// blindly retried.
var (
	ErrFenced                     = errors.New("statestore/engine: shard fenced")
	ErrMutationOutcomeUnknown     = errors.New("statestore/engine: mutation outcome unknown")
	ErrSuffixAlreadyApplied       = errors.New("statestore/engine: truncation anchor already applied to memory")
	ErrNeedCatchup                = errors.New("statestore/engine: cold state exceeds rollback LSN; full catchup required")
	ErrInstallMarkerIndeterminate = installmarker.ErrIndeterminate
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
	enabled := e.refreshCommitTrackingLocked()
	e.hookMu.Unlock()
	if enabled {
		e.syncCommittedToWAL()
	}
}

// SetMutationObserver replaces the engine's MutationObserver at runtime.
func (e *Engine) SetMutationObserver(fn MutationObserver) {
	e.hookMu.Lock()
	e.mutObserver = fn
	enabled := e.refreshCommitTrackingLocked()
	e.hookMu.Unlock()
	if enabled {
		e.syncCommittedToWAL()
	}
}

// SetReadCommitWaiter replaces the engine's ReadCommitWaiter at runtime.
func (e *Engine) SetReadCommitWaiter(fn ReadCommitWaiter) {
	e.hookMu.Lock()
	e.readCommitWaiter = fn
	enabled := e.refreshCommitTrackingLocked()
	e.hookMu.Unlock()
	if enabled {
		e.syncCommittedToWAL()
	}
}

// EnableCommitTracking explicitly enables or disables persistent commit
// tracking (which clamps cold/aux flushes to CommittedLSN and rejects reads
// while fenced until unfenced or commit tracking is disabled).
func (e *Engine) EnableCommitTracking(enabled bool) {
	e.commitTrackingEnabled.Store(enabled)
	if enabled {
		e.syncCommittedToWAL()
	}
}

func (e *Engine) refreshCommitTrackingLocked() bool {
	enabled := e.repHook != nil || e.mutObserver != nil || e.readCommitWaiter != nil
	e.commitWaitEnabled.Store(enabled)
	if enabled {
		e.commitTrackingEnabled.Store(true)
	}
	return enabled
}

func (e *Engine) syncCommittedToWAL() {
	if e.wal == nil || !e.commitTrackingEnabled.Load() {
		return
	}
	if cur := e.committedLSN.Load(); cur > 0 {
		e.wal.RecordCommittedLSN(e.shardID, cur)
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

// Wiping reports whether WipeColdAndAuxForInstall is currently executing.
// Read entry points check Wiping to fail immediately with a transient error
// without waiting for the wipe to complete.
func (e *Engine) Wiping() bool {
	return e.wiping.Load()
}

// NeedsCatchup reports whether the engine discarded incomplete cold snapshot
// state (for example after an aborted or crash-interrupted install) and
// requires a full catchup before serving or being elected primary.
func (e *Engine) NeedsCatchup() bool {
	return e.needsCatchup.Load()
}

// latchNeedsCatchupAndFence stops writes and wakes blocked callers.
// Unfence uses the same lock so it cannot reopen a shard that needs a snapshot.
func (e *Engine) latchNeedsCatchupAndFence() {
	e.unfenceMu.Lock()
	e.needsCatchup.Store(true)
	e.fenced.Store(true)
	e.unfenceMu.Unlock()
	e.broadcastCommitWaiters()
	e.notifySnapshotPauseChanged()
}

// ClearNeedsCatchup clears the flag only if the WAL is still registered
// and install.inprogress is absent.  after a WAL release only a complete
// snapshot can restore the missing records.
func (e *Engine) ClearNeedsCatchup() {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	e.reclaimMu.Lock()
	defer e.reclaimMu.Unlock()
	if !e.needsCatchup.Load() || e.closed.Load() || e.snapshotInstalling.Load() || e.walForgottenForCatchup.Load() {
		return
	}
	if fs := e.installMarkerFS(); fs != nil {
		// a failed directory sync can leave a removed marker on disk.
		if marked, err := HasInstallMarker(fs); err != nil || marked || fs.SyncDir() != nil {
			return
		}
	}
	e.needsCatchup.Store(false)
}

// EscalateStuckFenced moves a fenced Engine that pins the shared WAL into
// NeedsCatchup, so the WAL segments that healthy shards no longer need can be
// deleted.  it syncs install.inprogress before it sets needsCatchup or calls
// ForgetShard, so a crash reopens in NeedsCatchup and does not replay deleted
// WAL segments.  it returns true only when this call sets needsCatchup.
func (e *Engine) EscalateStuckFenced() (bool, error) {
	if e.closed.Load() {
		return false, ErrEngineClosed
	}
	if !e.fenced.Load() || e.snapshotInstalling.Load() || e.needsCatchup.Load() {
		return false, nil
	}
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	e.reclaimMu.Lock()
	defer e.reclaimMu.Unlock()
	e.unfenceMu.Lock()
	if e.closed.Load() {
		e.unfenceMu.Unlock()
		return false, ErrEngineClosed
	}
	if !e.fenced.Load() || e.snapshotInstalling.Load() || e.needsCatchup.Load() {
		e.unfenceMu.Unlock()
		return false, nil
	}
	if e.installMarkerFS() == nil {
		e.unfenceMu.Unlock()
		return false, nil
	}
	if err := e.writeInstallMarker(); err != nil {
		if errors.Is(err, ErrInstallMarkerIndeterminate) && !e.closed.Load() {
			// a failed list or cleanup leaves it unknown whether
			// install.inprogress is on disk.  needsCatchup makes Unfence and
			// UnfenceFollower refuse to serve, because the next open wipes
			// local state when the marker is on disk.  ForgetShard is not
			// called, so the shared WAL keeps the records of this shard.
			e.needsCatchup.Store(true)
		}
		e.unfenceMu.Unlock()
		return false, err
	}
	e.needsCatchup.Store(true)
	e.unfenceMu.Unlock()
	if e.walCoord != nil && !e.walForgottenForCatchup.Swap(true) {
		e.walCoord.ForgetShard(e.shardID)
	}
	return true, nil
}

// releaseSharedWALForCatchup calls ForgetShard once when needsCatchup is set,
// so the old WAL records of this shard do not keep sealed shared WAL segments
// on disk for the other shards.  it calls ForgetShard only after
// writeInstallMarker returns nil in this call, because a power loss can delete
// a marker file that is not synced and the shard then reopens without
// NeedsCatchup and without the released WAL records.  the caller must lock
// lifecycleMu (RLock or LockAll) or run during New().
func (e *Engine) releaseSharedWALForCatchup() {
	if e.walCoord == nil || !e.needsCatchup.Load() || e.walForgottenForCatchup.Load() {
		return
	}
	e.reclaimMu.Lock()
	defer e.reclaimMu.Unlock()
	if !e.needsCatchup.Load() || e.walForgottenForCatchup.Load() {
		return
	}
	if e.installMarkerFS() == nil {
		return
	}
	if err := e.writeInstallMarker(); err != nil {
		slog.Warn("engine: keeping shared WAL pinned because install marker could not be persisted",
			"shard_id", e.shardID, "write_err", err)
		return
	}
	if e.walForgottenForCatchup.Swap(true) {
		return
	}
	e.walCoord.ForgetShard(e.shardID)
}

// reregisterSharedWALAfterCatchup re-registers this shard with the shared
// NodeWALCoordinator after catchup completes (clearing the forgotten marker) so
// subsequent post-snapshot WAL records are retained normally.
// Caller MUST hold lifecycleMu (RLock or LockAll).
func (e *Engine) reregisterSharedWALAfterCatchup() {
	if e.walCoord == nil {
		e.walForgottenForCatchup.Store(false)
		return
	}
	if e.walForgottenForCatchup.Swap(false) {
		e.walCoord.RegisterShard(e.shardID)
	}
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
			if e.wal != nil && e.commitTrackingEnabled.Load() {
				e.wal.RecordCommittedLSN(e.shardID, lsn)
			}
			e.broadcastCommitWaiters()
			return
		}
	}
}

// persistCommitPointForExternalWrite ensures commitPoint is durably persisted
// in wal.ckpt before any state with LSN <= commitPoint is materialized outside
// the WAL (cold blocks or cold tombstones) when commit tracking is enabled.
// When wal.ckpt already durably records >= commitPoint,
// WAL.PersistCommittedLSN is a zero-I/O no-op.
func (e *Engine) persistCommitPointForExternalWrite(commitPoint uint64) error {
	if e.wal == nil || !e.commitTrackingEnabled.Load() || commitPoint == 0 {
		return nil
	}
	return e.wal.PersistCommittedLSN(e.shardID, commitPoint)
}

func (e *Engine) broadcastCommitWaiters() {
	e.commitWaitMu.Lock()
	if e.commitWaitCh != nil {
		close(e.commitWaitCh)
		e.commitWaitCh = nil
	}
	e.commitWaitMu.Unlock()
}

func (e *Engine) walHaltCommitErr(lsn uint64) error {
	if e.wal == nil || !e.wal.Halted() {
		return nil
	}
	if lsn <= e.shardDurableLSN() {
		return nil
	}
	if haltErr := e.wal.HaltErr(); haltErr != nil {
		return fmt.Errorf("%w: %w", wal.ErrWALHalted, haltErr)
	}
	return wal.ErrWALHalted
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
		if err := e.walHaltCommitErr(lsn); err != nil {
			return err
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
		if err := e.walHaltCommitErr(lsn); err != nil {
			e.commitWaitMu.Unlock()
			return err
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
	if e.wiping.Load() || e.snapshotInstalling.Load() {
		sp.mu.RUnlock()
		return false, ErrFenced
	}
	if e.commitTrackingEnabled.Load() && e.fenced.Load() {
		sp.mu.RUnlock()
		return false, ErrFenced
	}
	if !found || (e.wal == nil && !e.commitWaitEnabled.Load() && !e.commitTrackingEnabled.Load()) {
		return false, nil
	}
	ent := &sp.entries[slot]
	inFlight := e.slotInFlightLSNLocked(sp, slot, ent, hint)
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
	if e.wiping.Load() || e.snapshotInstalling.Load() {
		return true, ErrFenced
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
	if e.wal == nil && !e.commitWaitEnabled.Load() && !e.commitTrackingEnabled.Load() {
		return false, nil
	}
	ent := &sp.entries[slot]
	inFlight := e.slotInFlightLSNLocked(sp, slot, ent, hint)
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
// flag so primary mutations may resume. It refuses to unfence when needsCatchup
// is latched (e.g. after stuck-fenced escalation) so a shard whose shared WAL
// floor was released can never serve as primary before full snapshot catchup.
func (e *Engine) Unfence(newTerm uint64) {
	e.unfenceMu.Lock()
	defer e.unfenceMu.Unlock()
	if e.needsCatchup.Load() || e.snapshotInstalling.Load() {
		return
	}
	e.replicaOnly.Store(false)
	e.term.Store(newTerm)
	// In standalone local-only WAL mode (no replication/commit tracking), a
	// mutation whose WaitDurable succeeded concurrently with Fence() leaves
	// durableLSN > committedLSN and stalls subsequent reads/retries until the
	// next unrelated write. Reconcile committedLSN up to the local durable tip
	// before reopening while preserving quorum commit rules on replicated shards.
	if e.wal != nil && !e.commitTrackingEnabled.Load() && !e.commitWaitEnabled.Load() {
		if dur := e.shardDurableLSN(); dur > 0 {
			e.advanceCommittedLSN(dur)
		}
	}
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
	if !e.fenced.Load() || e.needsCatchup.Load() || e.snapshotInstalling.Load() {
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
// When mut is active and a MutationObserver or ReplicationHook is installed,
// local apply latency is recorded as soon as local WAL durability (WaitDurable)
// completes so remote follower quorum ack waits do not inflate LocalApplyP99US.
// Any error returned here wraps ErrMutationOutcomeUnknown because the mutation
// has already been staged to the WAL and may already be durable or replicated.
func (e *Engine) finishWAL(ctx context.Context, rc *replayCtx, sw stagedWAL, mut *mutationTelemetry) error {
	if rc != nil {
		return nil
	}
	e.maybeKickPressureMaint()
	if e.wal == nil || sw.sa.LSN == 0 {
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
	var lsh LocalSyncReplicationHook
	if obs == nil && hook != nil {
		lsh, _ = hook.(LocalSyncReplicationHook)
	}
	if obs != nil || lsh != nil {
		waitLocal, done := e.localSyncWait(sw, mut)
		defer done()
		var err error
		if obs != nil {
			err = obs(sw.rec, waitLocal)
		} else {
			err = lsh.OnMutationWithLocalSync(postCommitContext(ctx, mut), sw.rec, waitLocal)
		}
		if err != nil && e.wal.Halted() {
			e.broadcastCommitWaiters()
		}
		return wrapAmbiguous(err)
	}
	if hook != nil {
		if err := e.wal.WaitDurable(sw.sa); err != nil {
			e.broadcastCommitWaiters()
			return wrapAmbiguous(err)
		}
		if mut != nil && mut.active && !mut.recorded {
			e.recordApplyLatency(mut.stripe, mut.startMono)
			mut.recorded = true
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
		e.broadcastCommitWaiters()
		return wrapAmbiguous(err)
	}
	if e.fenced.Load() || e.commitTrackingEnabled.Load() {
		e.broadcastCommitWaiters()
		return wrapAmbiguous(ErrFenced)
	}
	e.advanceCommittedLSN(sw.sa.LSN)
	return nil
}

// localSyncWait returns the local WAL durability wait that a replication hook
// or MutationObserver calls for sw.  the wait records the local apply latency
// of mut when the local WAL write is durable, so follower acks do not count in
// LocalApplyP99US.  call done when finishWAL returns, and a later wait records
// nothing.
func (e *Engine) localSyncWait(sw stagedWAL, mut *mutationTelemetry) (wait func() error, done func()) {
	var localRecorded atomic.Bool
	trackLocal := mut != nil && mut.active && !mut.recorded
	var stripe uint32
	var startMono time.Duration
	if trackLocal {
		stripe, startMono = mut.stripe, mut.startMono
		// a hook that fails before it calls wait must not let leaveMutation
		// record the follower ack time as local apply latency.
		mut.recorded = true
	}
	wait = func() error {
		werr := e.wal.WaitDurable(sw.sa)
		if werr != nil && e.wal.Halted() {
			e.broadcastCommitWaiters()
		}
		if trackLocal && localRecorded.CompareAndSwap(false, true) {
			e.recordApplyLatency(stripe, startMono)
		}
		return werr
	}
	return wait, func() { localRecorded.Store(true) }
}

type postCommitKey struct{}

// postCommitContext lets the replication hook give the mutation a wait that
// leaveMutation runs after the lifecycle lock is released.
func postCommitContext(ctx context.Context, mut *mutationTelemetry) context.Context {
	if ctx == nil || mut == nil || !mut.active {
		return ctx
	}
	return context.WithValue(ctx, postCommitKey{}, mut)
}

// DeferPostCommitWait gives wait to the engine mutation that called the
// replication hook with ctx.  the engine runs wait after the mutation releases
// its lifecycle lock, so Close, AppendTermBarrier and ResetFromColdSnapshot do
// not wait behind it.  it returns false when ctx comes from no engine
// mutation, and then the caller must run wait itself.
func DeferPostCommitWait(ctx context.Context, wait func()) bool {
	if ctx == nil {
		return false
	}
	mut, ok := ctx.Value(postCommitKey{}).(*mutationTelemetry)
	if !ok || mut == nil || !mut.active {
		return false
	}
	mut.postCommit = wait
	return true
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
	GlobalKey      record.GlobalKeyRef
	PrevGlobalKeys []record.GlobalKeyRef
	ExpiresAtMS    int64
	DeletedAtMS    int64
}

// recentDeleteRing is a fixed-capacity ring buffer of recently deleted
// global-key tombstones. Memory is allocated lazily on the first global-key
// deletion and overwrites the oldest entry in O(1) when full.
type recentDeleteRing struct {
	buf   []DeletedTombstoneInfo
	head  int
	count int
}

func (r *recentDeleteRing) push(info DeletedTombstoneInfo) {
	if r.buf == nil {
		r.buf = make([]DeletedTombstoneInfo, maxRecentDeletedTombstones)
	}
	if r.count < len(r.buf) {
		idx := (r.head + r.count) % len(r.buf)
		r.buf[idx] = info
		r.count++
		return
	}
	r.buf[r.head] = info
	r.head = (r.head + 1) % len(r.buf)
}

func (r *recentDeleteRing) findLatest(runID ulid.ULID) (DeletedTombstoneInfo, bool) {
	if r.count == 0 {
		return DeletedTombstoneInfo{}, false
	}
	capN := len(r.buf)
	for i := r.count - 1; i >= 0; i-- {
		item := r.buf[(r.head+i)%capN]
		if item.RunID == runID {
			return item, true
		}
	}
	return DeletedTombstoneInfo{}, false
}

func (r *recentDeleteRing) scanSince(sinceMS int64) []DeletedTombstoneInfo {
	if r.count == 0 {
		return nil
	}
	var out []DeletedTombstoneInfo
	capN := len(r.buf)
	for i := 0; i < r.count; i++ {
		item := r.buf[(r.head+i)%capN]
		if item.DeletedAtMS >= sinceMS {
			out = append(out, item)
		}
	}
	return out
}

func (r *recentDeleteRing) snapshot() []DeletedTombstoneInfo {
	if r.count == 0 {
		return nil
	}
	out := make([]DeletedTombstoneInfo, r.count)
	capN := len(r.buf)
	for i := 0; i < r.count; i++ {
		out[i] = r.buf[(r.head+i)%capN]
	}
	return out
}

func (r *recentDeleteRing) reset() {
	clear(r.buf)
	r.buf = nil
	r.head = 0
	r.count = 0
}

func (e *Engine) recordRecentDeletedTombstone(info DeletedTombstoneInfo) {
	// Most runs have no global idempotency key, and primary tombstone
	// re-emission only acts on runs with global keys. Return before taking
	// recentDelMu to eliminate global mutex contention on keyless deletes.
	if info.GlobalKey.Key == "" && len(info.PrevGlobalKeys) == 0 {
		return
	}
	e.recentDelMu.Lock()
	e.recentDeletes.push(info)
	e.recentDelMu.Unlock()
}

// recentDeletedTombstone returns the newest recorded deletion of runID.
func (e *Engine) recentDeletedTombstone(runID ulid.ULID) (DeletedTombstoneInfo, bool) {
	e.recentDelMu.Lock()
	defer e.recentDelMu.Unlock()
	return e.recentDeletes.findLatest(runID)
}

// ScanRecentDeletedTombstones returns all recorded run deletions with
// DeletedAtMS >= since.UnixMilli().
func (e *Engine) ScanRecentDeletedTombstones(since time.Time) []DeletedTombstoneInfo {
	sinceMS := since.UnixMilli()
	e.recentDelMu.Lock()
	defer e.recentDelMu.Unlock()
	return e.recentDeletes.scanSince(sinceMS)
}

// --- Thread-safe Follower ApplyReplicated & Shared WAL Record Applier ---

// decodedWALRecord holds a pre-validated, pre-decoded WAL record payload so
// ApplyReplicatedWithCommit decodes each record once instead of decoding during
// validation, cloning raw bytes, and decoding again during apply.
type decodedWALRecord struct {
	rec         wal.Record
	runID       ulid.ULID
	hasRun      bool
	payload     any
	borrowed    bool
	borrowedRaw []byte
}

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

	headBlocked := len(e.pendingReplicated) > 0 &&
		e.pendingReplicated[0].rec.Type != wal.RecShardReset &&
		e.pendingReplicated[0].rec.LSN > leaderCommittedLSN

	var decoded []decodedWALRecord
	if len(recs) > 0 {
		var err error
		decoded, err = e.decodeReplicatedPayloads(recs, leaderCommittedLSN, headBlocked)
		if err != nil {
			return err
		}
	}

	hasEligiblePending := len(e.pendingReplicated) > 0 && !headBlocked
	if len(recs) == 0 && !hasEligiblePending {
		if len(e.pendingReplicated) == 0 || e.pendingReplicated[0].rec.Type != wal.RecShardReset {
			if preCommit := min(leaderCommittedLSN, e.appliedLSN.Load()); preCommit > e.committedLSN.Load() {
				e.advanceCommittedLSN(preCommit)
			}
		}
		return nil
	}

	// Collect records that will be applied to in-memory state during this call
	// so concurrent cold flushes skip only those specific runs while WAL
	// checkpoints remain capped at appliedLSN.
	pendingEligibleEnd := 0
	for pendingEligibleEnd < len(e.pendingReplicated) {
		rec := e.pendingReplicated[pendingEligibleEnd].rec
		if rec.Type != wal.RecShardReset && rec.LSN > leaderCommittedLSN {
			break
		}
		pendingEligibleEnd++
	}
	hasNewEligible := false
	for i := range decoded {
		if decoded[i].rec.Type == wal.RecShardReset || decoded[i].rec.LSN <= leaderCommittedLSN {
			hasNewEligible = true
			break
		}
	}
	if pendingEligibleEnd > 0 || hasNewEligible {
		e.beginApplyingDecodedBatch(e.pendingReplicated[:pendingEligibleEnd], decoded, leaderCommittedLSN)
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
			for i := range decoded {
				d := decoded[i]
				if d.rec.Type == wal.RecShardReset {
					e.trimPendingAfterLocked(d.rec.LSN)
				}
				e.pendingReplicated = append(e.pendingReplicated, d)
			}
			e.syncPendingMinLSNLocked()
		}
		e.lifecycleMu.RUnlock(0)
		if walErr != nil {
			return walErr
		}
	}

	// Step 3: Drain from the front of pendingReplicated only committed records.
	err := e.drainPendingReplicatedLocked(leaderCommittedLSN)
	if err != nil {
		// If draining stopped early while borrowed records remain queued, detach
		// them from the caller's input buffers before returning.
		e.detachPendingBorrowedLocked()
	}
	return err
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
		e.beginApplyingDecodedBatch(e.pendingReplicated, nil, math.MaxUint64)
		err := e.drainPendingReplicatedLocked(math.MaxUint64)
		e.finishApplyingBatch()
		if err != nil {
			return err
		}
	}
	if durLSN := e.shardDurableLSN(); durLSN > 0 {
		e.advanceAppliedLSN(durLSN)
	}
	return nil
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

func (e *Engine) syncPendingMinLSNLocked() {
	if len(e.pendingReplicated) == 0 {
		e.pendingMinLSN.Store(0)
		return
	}
	minLSN := e.pendingReplicated[0].rec.LSN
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
	for _, d := range e.pendingReplicated {
		if d.rec.LSN <= anchorLSN {
			kept = append(kept, d)
		}
	}
	clear(e.pendingReplicated[len(kept):])
	if len(kept) == 0 {
		e.pendingReplicated = nil
	} else {
		e.pendingReplicated = kept
	}
	e.syncPendingMinLSNLocked()
}

func (e *Engine) detachPendingBorrowedLocked() {
	for i := range e.pendingReplicated {
		if !e.pendingReplicated[i].borrowed {
			continue
		}
		raw := e.pendingReplicated[i].borrowedRaw
		meta := e.pendingReplicated[i].rec
		if len(raw) > 0 {
			cp := make([]byte, len(raw))
			copy(cp, raw)
			meta.Payload = cp
		}
		if owned, err := decodeWALRecord(meta); err == nil {
			e.pendingReplicated[i] = owned
		} else {
			e.pendingReplicated[i].borrowed = false
			e.pendingReplicated[i].borrowedRaw = nil
		}
	}
}

func (e *Engine) drainPendingReplicatedLocked(leaderCommittedLSN uint64) error {
	if e.snapshotInstalling.Load() {
		return ErrFenced
	}
	if len(e.pendingReplicated) == 0 || e.pendingReplicated[0].rec.Type != wal.RecShardReset {
		if preCommit := min(leaderCommittedLSN, e.appliedLSN.Load()); preCommit > e.committedLSN.Load() {
			e.advanceCommittedLSN(preCommit)
		}
	}

	drainCount := 0
	for drainCount < len(e.pendingReplicated) {
		rec := e.pendingReplicated[drainCount].rec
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
		d := &e.pendingReplicated[applied]
		if e.closed.Load() {
			e.consumePendingLocked(applied)
			return ErrEngineClosed
		}
		if e.snapshotInstalling.Load() {
			e.consumePendingLocked(applied)
			return ErrFenced
		}
		if err := e.applyDecodedWALRecord(ctx, d, e.catchupColdFlushedLSN, false, false); err != nil {
			e.consumePendingLocked(applied)
			return err
		}
		if d.rec.Type == wal.RecShardReset {
			e.catchupColdFlushedLSN = nil
			e.catchupColdMaxFlushedLSN = 0
			e.term.Store(d.rec.Term)
			e.appliedLSN.Store(d.rec.LSN)
			e.committedLSN.Store(d.rec.LSN)
			e.broadcastCommitWaiters()
		} else {
			if e.catchupColdFlushedLSN != nil && d.rec.LSN > e.catchupColdMaxFlushedLSN {
				e.catchupColdFlushedLSN = nil
				e.catchupColdMaxFlushedLSN = 0
			}
			e.advanceAppliedLSN(d.rec.LSN)
			e.advanceCommittedLSN(d.rec.LSN)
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
	clear(e.pendingReplicated[rem:])
	e.pendingReplicated = e.pendingReplicated[:rem]
	e.syncPendingMinLSNLocked()
}

func (e *Engine) decodeReplicatedPayloads(recs []wal.Record, leaderCommittedLSN uint64, headBlocked bool) ([]decodedWALRecord, error) {
	seenReset := false
	out := make([]decodedWALRecord, 0, len(recs))
	blocked := headBlocked
	for _, rec := range recs {
		if rec.ShardID != e.shardID {
			continue
		}
		if seenReset {
			return nil, fmt.Errorf("%w: trailing record after shard reset at lsn %d", wal.ErrInvalidRecord, rec.LSN)
		}
		if rec.Type == wal.RecShardReset {
			seenReset = true
			out = append(out, decodedWALRecord{
				rec: wal.Record{
					Type:       rec.Type,
					ShardID:    rec.ShardID,
					Term:       rec.Term,
					LSN:        rec.LSN,
					PrefixHash: rec.PrefixHash,
				},
			})
			continue
		}
		willBuffer := blocked || rec.LSN > leaderCommittedLSN
		if rec.LSN > leaderCommittedLSN {
			blocked = true
		}
		var (
			d   decodedWALRecord
			err error
		)
		if willBuffer && len(rec.Payload) > 0 {
			// Clone payload once before decoding so the queued decoded record
			// never retains references into the caller's RPC buffer.
			owned := cloneEngineWALRecord(rec)
			d, err = decodeWALRecord(owned)
		} else {
			d, err = decodeWALRecord(rec)
			if err == nil && len(rec.Payload) > 0 {
				d.borrowed = true
				d.borrowedRaw = rec.Payload
			}
		}
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

func decodeWALRecord(rec wal.Record) (decodedWALRecord, error) {
	meta := wal.Record{
		Type:       rec.Type,
		ShardID:    rec.ShardID,
		Term:       rec.Term,
		LSN:        rec.LSN,
		PrefixHash: rec.PrefixHash,
	}
	d := decodedWALRecord{rec: meta}
	switch rec.Type {
	case 0:
		return decodedWALRecord{}, fmt.Errorf("%w: zero record type at lsn %d", wal.ErrInvalidRecord, rec.LSN)
	case wal.RecShardReset, wal.RecShardTruncate:
		return d, nil
	case wal.RecTermBarrier:
		tb, err := wal.DecodeTermBarrier(rec.Payload)
		if err != nil {
			return decodedWALRecord{}, err
		}
		d.payload = tb
		return d, nil
	case wal.RecCreateRun:
		dec, err := decodeWALCreateRun(rec.Payload)
		if err != nil {
			return decodedWALRecord{}, err
		}
		d.runID = dec.Req.ID
		d.hasRun = true
		d.payload = &dec
		return d, nil
	case wal.RecSaveStep:
		dec, err := decodeWALSaveStep(rec.Payload)
		if err != nil {
			return decodedWALRecord{}, err
		}
		d.runID = dec.ID
		d.hasRun = true
		d.payload = &dec
		return d, nil
	case wal.RecSavePending:
		dec, err := decodeWALSavePending(rec.Payload)
		if err != nil {
			return decodedWALRecord{}, err
		}
		d.runID = dec.ID
		d.hasRun = true
		d.payload = &dec
		return d, nil
	case wal.RecUpdateMeta:
		dec, err := decodeWALUpdateMeta(rec.Payload)
		if err != nil {
			return decodedWALRecord{}, err
		}
		d.runID = dec.ID
		d.hasRun = true
		d.payload = &dec
		return d, nil
	case wal.RecIncrementMetaSize:
		dec, err := decodeWALIncrementMetaSize(rec.Payload)
		if err != nil {
			return decodedWALRecord{}, err
		}
		d.runID = dec.ID
		d.hasRun = true
		d.payload = &dec
		return d, nil
	case wal.RecDeleteRun:
		dec, err := decodeWALDeleteRun(rec.Payload)
		if err != nil {
			return decodedWALRecord{}, err
		}
		d.runID = dec.ID
		d.hasRun = true
		d.payload = &dec
		return d, nil
	case wal.RecDeferOp:
		dec, err := decodeWALSubRecordOp(rec.Payload)
		if err != nil {
			return decodedWALRecord{}, err
		}
		d.runID = dec.ID
		d.hasRun = true
		d.payload = &dec
		return d, nil
	case wal.RecInboxOp:
		dec, err := decodeWALMailboxOp(rec.Payload)
		if err != nil {
			return decodedWALRecord{}, err
		}
		d.runID = dec.ID
		d.hasRun = true
		d.payload = &dec
		return d, nil
	case wal.RecMigrateRun:
		dec, err := decodeWALMigrateRun(rec.Payload)
		if err != nil {
			return decodedWALRecord{}, err
		}
		d.runID = dec.Req.ID
		d.hasRun = true
		d.payload = &dec
		return d, nil
	default:
		// a Run shard that accepts a record it cannot apply still advances its
		// LSN and replays the record after a restart.
		return decodedWALRecord{}, fmt.Errorf("%w: record type %s is not a Run shard record at lsn %d", wal.ErrInvalidRecord, rec.Type, rec.LSN)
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

	flushChunk := func(chunk []wal.Record) error {
		if len(chunk) == 0 {
			return nil
		}
		sa, err := e.wal.AppendBatchStaged(chunk, forceSync)
		if err != nil {
			return err
		}
		return e.wal.WaitDurable(sa)
	}

	// Fast path: every record belongs to this shard and none is a reset.
	fast := true
	for i := range recs {
		if recs[i].ShardID != e.shardID || recs[i].Type == wal.RecShardReset {
			fast = false
			break
		}
	}
	if fast {
		return flushChunk(recs)
	}

	var chunk []wal.Record
	for _, rec := range recs {
		if rec.ShardID != e.shardID {
			continue
		}
		if rec.Type == wal.RecShardReset {
			if err := flushChunk(chunk); err != nil {
				return err
			}
			chunk = chunk[:0]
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
		chunk = append(chunk, rec)
	}
	return flushChunk(chunk)
}

// applyWALRecord decodes and applies a single WAL record to in-memory engine
// state using an explicit stack-allocated replayCtx passed through ctx (never
// mutating shared replay fields on Engine). Used by startup recovery and
// RebuildFromWAL.
func (e *Engine) applyWALRecord(
	baseCtx context.Context,
	rec wal.Record,
	coldFlushedLSN map[ulid.ULID]uint64,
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
	d, err := decodeWALRecord(rec)
	if err != nil {
		return err
	}
	return e.applyDecodedWALRecord(baseCtx, &d, coldFlushedLSN, skipTombFlush, holdLifecycle)
}

func (e *Engine) applyDecodedWALRecord(
	baseCtx context.Context,
	d *decodedWALRecord,
	coldFlushedLSN map[ulid.ULID]uint64,
	skipTombFlush bool,
	holdLifecycle bool,
) error {
	rec := d.rec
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

	switch rec.Type {
	case wal.RecTermBarrier:
		tb := d.payload.(wal.TermBarrierPayload)
		if tb.Term > e.term.Load() {
			e.term.Store(tb.Term)
		}
		return nil

	case wal.RecShardTruncate:
		return nil

	case wal.RecCreateRun:
		dec := d.payload.(*decodedWALCreateRun)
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
		_, err := e.CreateRecord(withReplayCtx(baseCtx, &rc), dec.Req)
		if err != nil && !errors.Is(err, record.ErrAlreadyExists) && !errors.Is(err, record.ErrTombstoned) {
			return err
		}
		return nil

	case wal.RecSaveStep:
		dec := d.payload.(*decodedWALSaveStep)
		if coldFlushedLSN != nil {
			if fLSN, ok := coldFlushedLSN[dec.ID]; ok && rec.LSN <= fLSN {
				return nil
			}
		}
		rc := replayCtx{nowMS: dec.NowMS, lsn: rec.LSN, skipTombFlush: skipTombFlush, holdLifecycle: holdLifecycle}
		sctx := withReplayCtx(baseCtx, &rc)
		_, err := e.AppendItem(sctx, record.AppendItemReq{
			ID:            dec.ID,
			ItemID:        dec.StepID,
			Data:          dec.Data,
			Tag:           dec.ItemTag,
			MetaSizeDelta: dec.MetadataSizeDelta,
		})
		if err != nil &&
			!errors.Is(err, record.ErrNotFound) &&
			!errors.Is(err, record.ErrIdempotentItem) &&
			!errors.Is(err, record.ErrDuplicateItem) {
			return err
		}
		return nil

	case wal.RecSavePending:
		dec := d.payload.(*decodedWALSavePending)
		if coldFlushedLSN != nil {
			if fLSN, ok := coldFlushedLSN[dec.ID]; ok && rec.LSN <= fLSN {
				return nil
			}
		}
		rc := replayCtx{nowMS: dec.NowMS, lsn: rec.LSN, skipTombFlush: skipTombFlush, holdLifecycle: holdLifecycle}
		err := e.SetPending(withReplayCtx(baseCtx, &rc), dec.ID, dec.Pending)
		if err != nil && !errors.Is(err, record.ErrNotFound) {
			return err
		}
		return nil

	case wal.RecUpdateMeta:
		dec := d.payload.(*decodedWALUpdateMeta)
		if coldFlushedLSN != nil {
			if fLSN, ok := coldFlushedLSN[dec.ID]; ok && rec.LSN <= fLSN {
				return nil
			}
		}
		rc := replayCtx{nowMS: dec.NowMS, lsn: rec.LSN, skipTombFlush: skipTombFlush, holdLifecycle: holdLifecycle}
		err := e.UpdateRecordMeta(withReplayCtx(baseCtx, &rc), dec.ID, dec.Patch)
		if err != nil && !errors.Is(err, record.ErrNotFound) {
			return err
		}
		return nil

	case wal.RecIncrementMetaSize:
		dec := d.payload.(*decodedWALIncrementMetaSize)
		if coldFlushedLSN != nil {
			if fLSN, ok := coldFlushedLSN[dec.ID]; ok && rec.LSN <= fLSN {
				return nil
			}
		}
		rc := replayCtx{nowMS: dec.NowMS, lsn: rec.LSN, skipTombFlush: skipTombFlush, holdLifecycle: holdLifecycle}
		err := e.IncrementMetaSize(withReplayCtx(baseCtx, &rc), dec.ID, dec.Delta)
		if err != nil && !errors.Is(err, record.ErrNotFound) {
			return err
		}
		return nil

	case wal.RecDeleteRun:
		dec := d.payload.(*decodedWALDeleteRun)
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
				return nil
			}
		}
		var alreadyAbsentOrTomb bool
		if !holdLifecycle {
			e.lifecycleMu.RLock(uint32(e.index.SprigFor(dec.ID)))
		}
		if !e.closed.Load() {
			if sp, bi, ok := e.index.tryLockSprig(dec.ID); ok {
				slot, ent, found := sp.findLocked(bi, dec.ID)
				if !found || ent.TierState() == TierTombstone {
					delSec := uint32(max(dec.NowMS/1000, 0))
					if found {
						tm := sp.tombMetaLocked(slot)
						tm.DeleteLSN = rec.LSN
						tm.LastTouchSec = delSec
						if rec.LSN > tm.LastMutLSN {
							tm.LastMutLSN = rec.LSN
						}
						sp.setTombMetaLocked(slot, tm)
						if dec.Generation > ent.Generation {
							ent.Generation = dec.Generation
						}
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
			return nil
		}
		rc := replayCtx{
			nowMS:         dec.NowMS,
			lsn:           rec.LSN,
			gen:           dec.Generation,
			skipTombFlush: skipTombFlush,
			holdLifecycle: holdLifecycle,
		}
		return e.DeleteRecord(withReplayCtx(baseCtx, &rc), record.DeleteRecordReq{
			ID:         dec.ID,
			SkipOutbox: dec.SkipOutbox,
		})

	case wal.RecDeferOp:
		dec := d.payload.(*decodedWALSubRecordOp)
		if coldFlushedLSN != nil {
			if fLSN, ok := coldFlushedLSN[dec.ID]; ok && rec.LSN <= fLSN {
				return nil
			}
		}
		rc := replayCtx{nowMS: dec.NowMS, lsn: rec.LSN, skipTombFlush: skipTombFlush, holdLifecycle: holdLifecycle}
		dctx := withReplayCtx(baseCtx, &rc)
		switch dec.SubOp {
		case subRecSubPut:
			err := e.PutSubRecord(dctx, dec.ID, dec.PutReq)
			if err != nil &&
				!errors.Is(err, record.ErrNotFound) &&
				!errors.Is(err, record.ErrLimitExceeded) &&
				!errors.Is(err, record.ErrAggregateExceeded) {
				return err
			}
		case subRecSubSetStatus:
			err := e.SetSubRecordStatus(dctx, dec.ID, dec.Key, dec.Status, dec.DropPayload)
			if err != nil && !errors.Is(err, record.ErrNotFound) && !errors.Is(err, record.ErrSubRecordNotFound) {
				return err
			}
		}
		return nil

	case wal.RecInboxOp:
		dec := d.payload.(*decodedWALMailboxOp)
		if coldFlushedLSN != nil {
			if fLSN, ok := coldFlushedLSN[dec.ID]; ok && rec.LSN <= fLSN {
				return nil
			}
		}
		rc := replayCtx{nowMS: dec.NowMS, lsn: rec.LSN, skipTombFlush: skipTombFlush, holdLifecycle: holdLifecycle}
		ictx := withReplayCtx(baseCtx, &rc)
		switch dec.SubOp {
		case mailboxSubSaveItem:
			_, err := e.SaveMailboxItem(ictx, dec.ID, dec.Append)
			if err != nil &&
				!errors.Is(err, record.ErrNotFound) &&
				!errors.Is(err, record.ErrMailboxClosed) &&
				!errors.Is(err, record.ErrDuplicateItem) &&
				!errors.Is(err, record.ErrLimitExceeded) &&
				!errors.Is(err, record.ErrAggregateExceeded) {
				return err
			}
		case mailboxSubRecordWait:
			_, err := e.RecordMailboxWait(ictx, dec.ID, dec.Wait)
			if err != nil && !errors.Is(err, record.ErrNotFound) {
				return err
			}
		case mailboxSubTimeoutWait:
			_, err := e.TimeoutMailboxWait(ictx, dec.ID, dec.Mailbox, dec.WaitID, dec.Data)
			if err != nil && !errors.Is(err, record.ErrNotFound) {
				return err
			}
		case mailboxSubClose:
			_, _, err := e.CloseMailbox(ictx, dec.ID, dec.Closing)
			if err != nil && !errors.Is(err, record.ErrNotFound) {
				return err
			}
		case mailboxSubDeleteWait:
			err := e.DeleteMailboxWait(ictx, dec.ID, dec.Mailbox, dec.WaitID)
			if err != nil && !errors.Is(err, record.ErrNotFound) {
				return err
			}
		}
		return nil

	case wal.RecMigrateRun:
		dec := d.payload.(*decodedWALMigrateRun)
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
		return e.migrateInternal(withReplayCtx(baseCtx, &rc), dec.Req, dec.Idem)

	default:
		return fmt.Errorf("%w: record type %s is not a Run shard record at lsn %d", wal.ErrInvalidRecord, rec.Type, rec.LSN)
	}
}

// --- Catchup Snapshot, Raw Transfer, Deposition Reset, and Drain Hooks ---

// CatchupSnapshot holds pinned cold block files for raw catchup transfer.
// Always call Unpin() when transfer completes or aborts.
var runSnapCRC32Table = crc32.MakeTable(crc32.Castagnoli)

type runSnapshotPin struct {
	pinID     uint64
	snapLSN   uint64
	files     map[string]cold.BlockFileInfo
	checksums map[string]uint32
	unpinCold func()
	unpinWAL  func()
	inFlight  int
	pending   bool
	released  bool
}

type CatchupSnapshot struct {
	PinID      uint64
	ColdBlocks []cold.BlockFileInfo
	// Checksums maps each pinned cold block filename to its Castagnoli CRC32C.
	Checksums map[string]uint32

	unpinOnce sync.Once
	unpinFn   func()
}

// Unpin releases all cold block pins held by this snapshot. It is idempotent.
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
// up to snapLSN, and seals the active cold block so the on-disk cold files form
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
			for slot := range sp.hotSlots {
				if int(slot) >= len(sp.entries) {
					continue
				}
				ent := &sp.entries[slot]
				tier := ent.TierState()
				if tier != TierHot && tier != TierColdWithHotDelta {
					continue
				}
				flsn := e.slotFirstUnflushedLSNLocked(sp, slot, ent, uint32(i))
				if flsn > snapLSN {
					continue
				}
				sz := int64(e.slotStateSizeLocked(ent, uint32(i)))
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
				for slot := range sp.hotSlots {
					if int(slot) >= len(sp.entries) {
						continue
					}
					ent := &sp.entries[slot]
					tier := ent.TierState()
					if tier != TierFlushing && tier != TierHot && tier != TierColdWithHotDelta {
						continue
					}
					flsn := e.slotFirstUnflushedLSNLocked(sp, slot, ent, uint32(i))
					if flsn == 0 || flsn > snapLSN {
						continue
					}
					switch tier {
					case TierFlushing:
						hasFlushing = true
					case TierHot, TierColdWithHotDelta:
						if trackCommit {
							needLSN := max(
								e.slotLastMutLSNLocked(sp, slot, ent, uint32(i)),
								e.slotInFlightLSNLocked(sp, slot, ent, uint32(i)),
							)
							if needLSN > committed {
								if needLSN > waitForCommitLSN {
									waitForCommitLSN = needLSN
								}
								continue
							}
						}
						retryIDs = append(retryIDs, ulid.ULID(ent.RunID))
					}
				}
				if trackCommit {
					for slot, tm := range sp.tombMeta {
						if int(slot) >= len(sp.entries) {
							continue
						}
						ent := &sp.entries[slot]
						if ent.TierState() != TierTombstone {
							continue
						}
						if tm.FirstUnflushedLSN == 0 || tm.FirstUnflushedLSN > snapLSN {
							continue
						}
						// the run's committed hot state is not in cold.  a
						// truncate of the Delete brings it back, so the
						// snapshot waits until the Delete commits.
						if tm.DeleteLSN > committed && tm.DeleteLSN > waitForCommitLSN {
							waitForCommitLSN = tm.DeleteLSN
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
					hint := uint32(e.index.SprigFor(rid))
					sp, bi, ok := e.index.tryRLockSprig(rid)
					if !ok {
						return ErrEngineClosed
					}
					slot, ent, found := sp.findLocked(bi, rid)
					if found && (ent.TierState() == TierHot || ent.TierState() == TierColdWithHotDelta) {
						flsn := e.slotFirstUnflushedLSNLocked(sp, slot, ent, hint)
						if flsn > 0 && flsn <= snapLSN {
							needLSN := max(
								e.slotLastMutLSNLocked(sp, slot, ent, hint),
								e.slotInFlightLSNLocked(sp, slot, ent, hint),
							)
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
				for slot, tm := range sp.tombMeta {
					if int(slot) >= len(sp.entries) {
						continue
					}
					ent := &sp.entries[slot]
					if ent.TierState() == TierTombstone &&
						ent.ColdTombState() == coldTombPending &&
						tm.DeleteLSN <= snapLSN {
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
	return nil
}

// PinCatchupSnapshot seals the active cold block and pins all live cold block
// files so they can be streamed cleanly without races against defragmentation
// or jumbo recycling.
func (e *Engine) PinCatchupSnapshot() (*CatchupSnapshot, error) {
	return e.PinCatchupSnapshotUpTo(0)
}

// PinCatchupSnapshotUpTo flushes eligible pending cold tombstones up to snapLSN
// (or unfenced when snapLSN == 0), seals the active cold block, computes per-file
// CRC32C checksums, pins all live cold block files under a unique monotonic
// pinID, and returns a CatchupSnapshot handle for raw catchup transfer.
func (e *Engine) PinCatchupSnapshotUpTo(snapLSN uint64) (*CatchupSnapshot, error) {
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	if e.wiping.Load() || e.snapshotInstalling.Load() {
		return nil, ErrFenced
	}
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	if e.wiping.Load() || e.snapshotInstalling.Load() {
		return nil, ErrFenced
	}
	if snapLSN > 0 && e.commitTrackingEnabled.Load() && e.committedLSN.Load() < snapLSN {
		return nil, ErrFenced
	}

	// Pin the WAL at snapLSN+1 (even when snapLSN == 0, pinning LSN 1) BEFORE
	// releasing reclaimMu and BEFORE SnapshotBlocksUpTo / disk CRC32C reads so
	// a concurrent ReclaimWAL cannot advance wal.ckpt past snapLSN+1 while cold
	// blocks are being pinned and checksummed.
	pinLSN := snapLSN + 1
	if snapLSN == math.MaxUint64 {
		pinLSN = math.MaxUint64
	}
	e.reclaimMu.Lock()
	var unpinWAL func()
	if e.walCoord != nil {
		unpinWAL = e.walCoord.PinShard(e.shardID, pinLSN)
	}
	e.snapPinMu.Lock()
	e.nextSnapPin++
	pinID := e.nextSnapPin
	if e.snapPins == nil {
		e.snapPins = make(map[uint64]*runSnapshotPin)
	}
	pin := &runSnapshotPin{
		pinID:    pinID,
		snapLSN:  snapLSN,
		pending:  true,
		unpinWAL: unpinWAL,
	}
	e.snapPins[pinID] = pin
	e.snapPinMu.Unlock()
	e.reclaimMu.Unlock()

	committed := false
	defer func() {
		if !committed {
			e.releaseSnapshotPin(pinID)
		}
	}()

	var (
		blocks    []cold.BlockFileInfo
		unpinCold func()
		err       error
	)
	if e.cold != nil {
		blocks, unpinCold, err = e.cold.SnapshotBlocksUpTo(snapLSN)
		if err != nil {
			return nil, err
		}
	}

	checksums := make(map[string]uint32, len(blocks))
	fileMap := make(map[string]cold.BlockFileInfo, len(blocks))
	if e.cold != nil {
		var crcBuf [64 << 10]byte
		for _, b := range blocks {
			// Checksumming runs completely outside reclaimMu, applyMu, and
			// engine write locks (cold blocks and WAL tail are already pinned).
			crcVal, crcErr := e.computeColdBlockCRC32C(b.Filename, b.Size, crcBuf[:])
			if crcErr != nil {
				if unpinCold != nil {
					unpinCold()
				}
				return nil, fmt.Errorf("engine: checksum pinned cold block %q: %w", b.Filename, crcErr)
			}
			checksums[b.Filename] = crcVal
			fileMap[b.Filename] = b
		}
	}

	e.snapPinMu.Lock()
	pin.files = fileMap
	pin.checksums = checksums
	pin.unpinCold = unpinCold
	pin.pending = false
	committed = true
	e.snapPinMu.Unlock()

	return &CatchupSnapshot{
		PinID:      pinID,
		ColdBlocks: blocks,
		Checksums:  checksums,
		unpinFn: func() {
			e.releaseSnapshotPin(pinID)
		},
	}, nil
}

// PinSnapshotWithHandle pins a committed cold snapshot at snapLSN under a
// unique monotonic pinID so overlapping catchup sessions read only from their
// own pinned cold block files via ReadSnapshotChunkForPin.
func (e *Engine) PinSnapshotWithHandle(snapLSN uint64) (pinID uint64, actualSnapLSN uint64, blocks []cold.BlockFileInfo, unpin func(), err error) {
	snap, err := e.PinCatchupSnapshotUpTo(snapLSN)
	if err != nil {
		return 0, 0, nil, nil, err
	}
	return snap.PinID, snapLSN, snap.ColdBlocks, snap.Unpin, nil
}

func (e *Engine) computeColdBlockCRC32C(filename string, size int64, buf []byte) (uint32, error) {
	if size == 0 {
		return 0, nil
	}
	var (
		h   uint32
		off int64
	)
	for off < size {
		want := int64(len(buf))
		if rem := size - off; rem < want {
			want = rem
		}
		n, err := e.cold.ReadBlockChunk(filename, off, buf[:want])
		if n > 0 {
			h = crc32.Update(h, runSnapCRC32Table, buf[:n])
			off += int64(n)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return 0, err
		}
		if n == 0 {
			break
		}
	}
	if off != size {
		return 0, fmt.Errorf("%w: short read checksumming cold block %q (%d/%d bytes)", cold.ErrCorruptData, filename, off, size)
	}
	return h, nil
}

func (e *Engine) releaseSnapshotPin(pinID uint64) {
	e.snapPinMu.Lock()
	pin, ok := e.snapPins[pinID]
	if !ok {
		e.snapPinMu.Unlock()
		return
	}
	delete(e.snapPins, pinID)
	pin.released = true
	unpinWAL := pin.unpinWAL
	pin.unpinWAL = nil
	var fn func()
	if pin.inFlight == 0 {
		fn = pin.unpinCold
		pin.unpinCold = nil
	}
	e.snapPinMu.Unlock()
	if fn != nil {
		fn()
	}
	if unpinWAL != nil {
		unpinWAL()
	}
}

func (e *Engine) releaseAllSnapshotPins() {
	e.snapPinMu.Lock()
	var unpins []func()
	for id, pin := range e.snapPins {
		delete(e.snapPins, id)
		pin.released = true
		if pin.inFlight == 0 && pin.unpinCold != nil {
			unpins = append(unpins, pin.unpinCold)
			pin.unpinCold = nil
		}
		if pin.unpinWAL != nil {
			unpins = append(unpins, pin.unpinWAL)
			pin.unpinWAL = nil
		}
	}
	e.snapPinMu.Unlock()
	for _, fn := range unpins {
		fn()
	}
}

// ReadSnapshotChunkForPin reads up to len(buf) bytes from filename at off
// belonging to the exact active snapshot pin identified by pinID.  Unknown or
// unpinned pinIDs and files outside pinID's pinned file set return an error.
func (e *Engine) ReadSnapshotChunkForPin(pinID uint64, filename string, off int64, buf []byte) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("%w: negative offset %d", cold.ErrInvalidColdLoc, off)
	}
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return 0, ErrEngineClosed
	}
	if e.cold == nil {
		return 0, ErrColdNotConfigured
	}

	e.snapPinMu.Lock()
	pin := e.snapPins[pinID]
	if pin == nil || pin.released || pin.pending {
		e.snapPinMu.Unlock()
		return 0, fmt.Errorf("engine: snapshot pin %d is not active", pinID)
	}
	info, ok := pin.files[filename]
	if !ok {
		e.snapPinMu.Unlock()
		return 0, fmt.Errorf("engine: file %q is not in snapshot pin %d", filename, pinID)
	}
	pin.inFlight++
	e.snapPinMu.Unlock()

	defer func() {
		var fn func()
		e.snapPinMu.Lock()
		pin.inFlight--
		if pin.released && pin.inFlight == 0 && pin.unpinCold != nil {
			fn = pin.unpinCold
			pin.unpinCold = nil
		}
		e.snapPinMu.Unlock()
		if fn != nil {
			fn()
		}
	}()

	if off >= info.Size {
		return 0, io.EOF
	}
	if len(buf) == 0 {
		return 0, nil
	}
	want := int64(len(buf))
	if rem := info.Size - off; rem < want {
		want = rem
	}
	return e.cold.ReadBlockChunk(filename, off, buf[:want])
}

// readColdBlockChunk reads a raw chunk from a cold block file via the engine's
// cold store (using its injected sys.FileStore).
func (e *Engine) readColdBlockChunk(filename string, off int64, buf []byte) (int, error) {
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

const installInProgressMarker = installmarker.FileName

func (e *Engine) installMarkerFS() sys.FileStore {
	return e.coldFS
}

func (e *Engine) writeInstallMarker() error { return WriteInstallMarker(e.installMarkerFS()) }

// WriteInstallMarker durably writes the install.inprogress marker into fs.  a
// store with the marker reports NeedsCatchup until a catchup install removes it.
func WriteInstallMarker(fs sys.FileStore) error {
	return installmarker.Write(fs)
}

func (e *Engine) hasInstallMarker() (bool, error) { return HasInstallMarker(e.installMarkerFS()) }

// HasInstallMarker reports whether fs has the install.inprogress marker.
func HasInstallMarker(fs sys.FileStore) (bool, error) {
	return installmarker.Has(fs)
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
	slog.Error("statestore: local data ahead of the WAL is deleted at the next restart or catchup", "cause", "truncate", "fork", true,
		"shard_id", e.shardID, "snapshot_lsn", e.coldMaxFlushedLSN.Load(), "wal_durable_lsn", e.shardDurableLSN())
	e.latchNeedsCatchupAndFence()
	if mErr := e.writeInstallMarker(); mErr != nil {
		return errors.Join(err, mErr)
	}
	e.releaseSharedWALForCatchup()
	return err
}

func (e *Engine) removeInstallMarker() error { return RemoveInstallMarker(e.installMarkerFS()) }

// RemoveInstallMarker durably removes the install.inprogress marker from fs.
func RemoveInstallMarker(fs sys.FileStore) error {
	return installmarker.Remove(fs)
}

// WipeColdAndAuxForInstall pauses background cold/aux flushes and maintenance,
// drains any in-flight maintenance passes, writes a durable crash marker
// ("install.inprogress"), and deletes all local cold block files and aux spill
// segment files so incoming raw catchup snapshot files can be written cleanly.
// Background maintenance and WAL reclamation remain paused until
// ResetFromColdSnapshot succeeds.
func (e *Engine) WipeColdAndAuxForInstall() error {
	e.wiping.Store(true)
	defer e.wiping.Store(false)
	e.unfenceMu.Lock()
	e.snapshotInstalling.Store(true)
	e.unfenceMu.Unlock()
	sim.BuggifyYield("record.install.before_wipe")
	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	if e.closed.Load() {
		e.unfenceMu.Lock()
		e.snapshotInstalling.Store(false)
		e.unfenceMu.Unlock()
		return ErrEngineClosed
	}
	// Re-assert snapshotInstalling under applyMu so concurrent Close/Abort
	// cannot leave it cleared while we proceed.
	e.unfenceMu.Lock()
	e.snapshotInstalling.Store(true)
	e.unfenceMu.Unlock()
	if err := e.writeInstallMarker(); err != nil {
		if errors.Is(err, ErrInstallMarkerIndeterminate) {
			// the next process can find install.inprogress and erase the
			// cold blocks.  keep the WAL until the marker is durable.
			e.latchNeedsCatchupAndFence()
		}
		e.unfenceMu.Lock()
		e.snapshotInstalling.Store(false)
		e.unfenceMu.Unlock()
		return err
	}
	e.latchNeedsCatchupAndFence()

	// Acquire lifecycleMu.LockAll() ONLY long enough to drain in-flight
	// operations and clear snapshot pins/watermarks, then release lifecycleMu
	// BEFORE slow disk e.cold.Wipe(). Because wiping==true,
	// snapshotInstalling==true, and fenced==true are already visible, any
	// concurrent reader that passed the pre-RLock check immediately acquires
	// RLock and fast-fails with ErrFenced instead of waiting out disk wipe.
	// In-memory index/recentDeletes remain intact until ResetFromColdSnapshot
	// (preserving recent delete tombstones and NeedsCatchup hot-tier semantics).
	// e.applyMu remains held to serialize against Close, ResetFromColdSnapshot,
	// AbortSnapshotInstall, ApplyReplicated, and RebuildFromWAL.
	e.lifecycleMu.LockAll()
	if e.closed.Load() {
		e.lifecycleMu.UnlockAll()
		e.unfenceMu.Lock()
		e.snapshotInstalling.Store(false)
		e.unfenceMu.Unlock()
		return ErrEngineClosed
	}
	e.releaseAllSnapshotPins()
	e.coldMaxFlushedLSN.Store(0)
	e.committedLSN.Store(0)
	e.appliedLSN.Store(0)
	e.lifecycleMu.UnlockAll()

	sim.BuggifyYield("record.install.during_wipe")
	if e.cold != nil {
		if err := e.cold.Wipe(); err != nil {
			e.unfenceMu.Lock()
			e.snapshotInstalling.Store(false)
			e.unfenceMu.Unlock()
			return err
		}
	}
	e.lifecycleMu.RLock(0)
	e.releaseSharedWALForCatchup()
	e.lifecycleMu.RUnlock(0)
	e.broadcastCommitWaiters()
	return nil
}

// AbortSnapshotInstall cleans up a failed or aborted catchup snapshot
// installation by re-wiping any partially transferred cold files while
// preserving the install.inprogress marker and NeedsCatchup latch so
// maintenance, flushes, and WAL reclamation stay paused until
// ResetFromColdSnapshot succeeds.
func (e *Engine) AbortSnapshotInstall() {
	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	e.lifecycleMu.LockAll()
	defer e.lifecycleMu.UnlockAll()
	if e.closed.Load() {
		e.unfenceMu.Lock()
		e.snapshotInstalling.Store(false)
		e.unfenceMu.Unlock()
		return
	}
	if e.snapshotInstalling.Load() || e.needsCatchup.Load() {
		e.latchNeedsCatchupAndFence()
		e.releaseAllSnapshotPins()
		if e.cold != nil {
			if err := e.cold.Wipe(); err != nil {
				slog.Error("statestore: failed to wipe cold store during aborted snapshot install",
					"shard_id", e.shardID, "err", err)
			}
		}
		e.coldMaxFlushedLSN.Store(0)
		e.committedLSN.Store(0)
		e.appliedLSN.Store(0)
		e.releaseSharedWALForCatchup()
		e.broadcastCommitWaiters()
	}
	e.unfenceMu.Lock()
	e.snapshotInstalling.Store(false)
	e.unfenceMu.Unlock()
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

// FinalizeColdBlock durably Fdatasyncs a transferred cold block file without
// verifying a caller-supplied checksum (legacy internal test helper); the cold
// directory is synced once when ResetFromColdSnapshot reloads the snapshot.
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

// FinalizeColdBlockWithChecksum unconditionally verifies the Castagnoli CRC32C
// of a transferred cold block file against expectedCRC32C (0 matches only
// zero-byte files) and durably Fdatasyncs it.
func (e *Engine) FinalizeColdBlockWithChecksum(filename string, expectedCRC32C uint32) error {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if e.cold == nil {
		return ErrColdNotConfigured
	}
	var (
		buf [64 << 10]byte
		h   uint32
		off int64
	)
	for {
		n, err := e.cold.ReadBlockChunk(filename, off, buf[:])
		if n > 0 {
			h = crc32.Update(h, runSnapCRC32Table, buf[:n])
			off += int64(n)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return fmt.Errorf("engine: checksum cold block %q: %w", filename, err)
		}
		if n == 0 {
			break
		}
	}
	if h != expectedCRC32C {
		_ = e.cold.RemoveBlockFile(filename)
		return fmt.Errorf("%w: cold block %q checksum 0x%08x != expected 0x%08x", cold.ErrCorruptData, filename, h, expectedCRC32C)
	}
	return e.cold.FinalizeBlockFile(filename)
}

// resetInMemoryStateAllLocked replaces the off-heap slab allocator and resets
// the RunIndex in-place to its initial capacity floor while resetting transient
// maps. Caller MUST hold e.lifecycleMu.LockAll().
func (e *Engine) resetInMemoryStateAllLocked() error {
	alloc, err := NewSlabAllocatorWithConfig(SlabConfig{
		ArenaBytes:       e.initCfg.arenaBytes,
		PoisonOnFree:     e.initCfg.poisonOnFree,
		MaxOverflowBytes: e.initCfg.maxOverflowBytes,
	})
	if err != nil {
		return err
	}
	if e.index != nil {
		if err := e.index.Reset(); err != nil {
			_ = alloc.Close()
			return err
		}
	} else {
		idx, err := newRunIndexForConfig(e.initCfg)
		if err != nil {
			_ = alloc.Close()
			return err
		}
		if e.cold != nil || e.wal != nil {
			idx.CanReclaimTombstone = e.canReclaimTombstone
		} else {
			idx.CanReclaimTombstone = e.userCanReclaimTomb
		}
		e.index = idx
	}
	if e.initCfg.preFault {
		e.index.PreFault()
	}

	oldAlloc := e.alloc
	e.alloc = alloc

	e.tombMu.Lock()
	e.unpersistedColdDeletes = make(map[ulid.ULID][]unpersistedColdDelete)
	e.coldDeletesAwaitingCommit = nil
	e.tombMu.Unlock()

	e.recentDelMu.Lock()
	e.recentDeletes.reset()
	e.recentDelMu.Unlock()

	e.catchupColdFlushedLSN = nil
	e.catchupColdMaxFlushedLSN = 0
	clear(e.pendingReplicated)
	e.pendingReplicated = nil
	e.pendingMinLSN.Store(0)

	if oldAlloc != nil {
		_ = oldAlloc.Close()
	}
	return nil
}

// verifyColdSnapshotCutLocked checks run snapshot cut invariants after cold
// blocks are opened and strictly before RecShardReset is appended or the
// install marker is removed.
func (e *Engine) verifyColdSnapshotCutLocked(snapLSN, prefixHash uint64, stats cold.RecoverStats) error {
	if snapLSN > 0 && prefixHash == 0 {
		return fmt.Errorf("engine: shard %d snapshot reset at lsn %d missing PrefixHash: %w",
			e.shardID, snapLSN, wal.ErrPrefixHashMismatch)
	}
	// Every file pinned by SnapshotBlocksUpTo is a sealed standard block or
	// intact Jumbo block; uncommitted/truncated/corrupt/unsealed/orphan blocks
	// indicate a corrupt or incomplete snapshot cut and must never pass install.
	if stats.UncommittedOrFreeBlocks > 0 {
		return fmt.Errorf("engine: installed cold snapshot contains %d corrupt or uncommitted block(s): %w",
			stats.UncommittedOrFreeBlocks, cold.ErrCorruptData)
	}
	if stats.CorruptJumboBlocks > 0 || stats.OrphanJumboReclaimed > 0 {
		return fmt.Errorf("engine: installed cold snapshot contains %d corrupt and %d orphan jumbo block(s): %w",
			stats.CorruptJumboBlocks, stats.OrphanJumboReclaimed, cold.ErrCorruptData)
	}
	if stats.UnsealedBlocksScanned > 0 {
		return fmt.Errorf("engine: installed cold snapshot contains %d unsealed block(s): %w",
			stats.UnsealedBlocksScanned, cold.ErrCorruptData)
	}
	if snapLSN == 0 {
		if flsn := e.coldMaxFlushedLSN.Load(); flsn > 0 {
			return fmt.Errorf("engine: installed cold snapshot flushed lsn %d does not match snap lsn 0: %w", flsn, cold.ErrCorruptData)
		}
		if e.index != nil && e.index.Stats().LiveRuns > 0 {
			return fmt.Errorf("engine: installed cold snapshot has %d live runs for snap lsn 0: %w", e.index.Stats().LiveRuns, cold.ErrCorruptData)
		}
		if stats.SealedBlocksScanned > 0 || stats.TombstonesCount > 0 {
			return fmt.Errorf("engine: installed cold snapshot has %d sealed block(s) and %d tombstone(s) for snap lsn 0: %w",
				stats.SealedBlocksScanned, stats.TombstonesCount, cold.ErrCorruptData)
		}
		return nil
	}
	if e.wal != nil && stats.LiveRunsCount > 0 && e.coldMaxFlushedLSN.Load() == 0 {
		return fmt.Errorf("engine: installed cold snapshot at snap lsn %d has %d live runs with missing flushed LSN metadata: %w",
			snapLSN, stats.LiveRunsCount, cold.ErrCorruptData)
	}
	return nil
}

// ResetFromColdSnapshot resets all in-memory hot state, reloads cold blocks
// from disk, verifies the snapshot cut and prefix hash, appends a durable
// RecShardReset(shardID, term, snapLSN, prefixHash) to the WAL, resets the
// coordinator checkpoint, persists committed LSN, removes the install-in-progress
// marker, and registers the WAL / clears needsCatchup only on install complete
// (canonical N13 order proved by ShardInstall.tla).
func (e *Engine) ResetFromColdSnapshot(term, snapLSN, prefixHash uint64) error {
	e.broadcastCommitWaiters()
	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	e.lifecycleMu.LockAll()
	defer e.lifecycleMu.UnlockAll()
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if !e.snapshotInstalling.Load() {
		return fmt.Errorf("engine: reset from cold snapshot without active install")
	}
	if snapLSN > 0 && prefixHash == 0 {
		return fmt.Errorf("engine: shard %d snapshot reset at lsn %d missing PrefixHash: %w",
			e.shardID, snapLSN, wal.ErrPrefixHashMismatch)
	}
	e.releaseAllSnapshotPins()

	e.recentDelMu.Lock()
	prevRecentDeletes := e.recentDeletes.snapshot()
	e.recentDelMu.Unlock()

	if err := e.resetInMemoryStateAllLocked(); err != nil {
		return fmt.Errorf("engine: reset in-memory state: %w", err)
	}
	e.coldMaxFlushedLSN.Store(0)

	var (
		coldFlushedLSN map[ulid.ULID]uint64
		coldStats      cold.RecoverStats
	)
	if e.cold != nil {
		var err error
		// ResetFromColdSnapshot does not replay local WAL; it only passes
		// coldFlushedLSN to retainCatchupColdDedup(snapLSN, ...), which keeps
		// entries with flushedLSN > snapLSN. Filter directly against snapLSN
		// so a stale pre-reset local WAL durable LSN cannot drop catchup dedup
		// entries and historical runs <= snapLSN do not populate the map.
		coldFlushedLSN, _, coldStats, err = e.recoverFromColdFiltered(true, snapLSN, 0)
		if err != nil {
			_ = e.resetInMemoryStateAllLocked()
			e.coldMaxFlushedLSN.Store(0)
			e.committedLSN.Store(0)
			e.appliedLSN.Store(0)
			e.broadcastCommitWaiters()
			return fmt.Errorf("engine: reload cold snapshot: %w", err)
		}
	}

	// Step 1 (N13): Verify cut & snapshot LSN strictly BEFORE WAL reset or
	// install-marker removal.
	if err := e.verifyColdSnapshotCutLocked(snapLSN, prefixHash, coldStats); err != nil {
		_ = e.resetInMemoryStateAllLocked()
		e.coldMaxFlushedLSN.Store(0)
		e.committedLSN.Store(0)
		e.appliedLSN.Store(0)
		e.broadcastCommitWaiters()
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
			for _, item := range kept {
				e.recentDeletes.push(item)
			}
			e.recentDelMu.Unlock()
		}
	}

	// Preserve cold flushed LSNs that advance past snapLSN so subsequent
	// catchup WAL replay via ApplyReplicated never double-applies
	// non-idempotent mutations (such as IncrementMetadataSize) already captured
	// in the cold snapshot.
	e.retainCatchupColdDedup(snapLSN, coldFlushedLSN)

	// Protect the segment holding RecShardReset from reclamation during
	// installation.  A failed install keeps install.inprogress on disk and
	// releases the segment again so other shards are not pinned.
	rollbackInstall := func() {
		if e.walCoord != nil {
			e.walForgottenForCatchup.Store(true)
			e.walCoord.ForgetShard(e.shardID)
		} else if e.wal != nil {
			_ = e.wal.ForgetShard(e.shardID)
		}
		_ = e.resetInMemoryStateAllLocked()
		e.coldMaxFlushedLSN.Store(0)
		e.committedLSN.Store(0)
		e.appliedLSN.Store(0)
		e.broadcastCommitWaiters()
	}

	if e.walCoord != nil {
		e.walCoord.UnforgetShard(e.shardID)
	}

	// Step 2 (N13): Append durable RecShardReset to the WAL.
	if e.wal != nil {
		if err := e.wal.AppendShardReset(e.shardID, term, snapLSN, prefixHash); err != nil {
			rollbackInstall()
			return fmt.Errorf("engine: append shard reset: %w", err)
		}
	}

	// Step 3 (N13): Reset coordinator / WAL checkpoint after RecShardReset.
	var resetCkpt uint64
	if snapLSN > 0 {
		resetCkpt = snapLSN + 1
	}
	if e.walCoord != nil {
		e.walCoord.ResetShardCheckpoint(e.shardID, resetCkpt)
	} else if e.wal != nil {
		if err := e.wal.SetCheckpoint(e.shardID, resetCkpt); err != nil {
			rollbackInstall()
			return fmt.Errorf("engine: set reset checkpoint: %w", err)
		}
	}

	// Step 4 (N13): Persist committed LSN.
	if e.wal != nil && snapLSN > 0 {
		if err := e.wal.PersistCommittedLSN(e.shardID, snapLSN); err != nil {
			rollbackInstall()
			return fmt.Errorf("engine: persist reset commit point: %w", err)
		}
	}

	// Step 5 (N13): Remove the install marker ONLY after VerifyCut,
	// RecShardReset, coordinator reset, and PersistCommittedLSN all succeed.
	if err := e.removeInstallMarker(); err != nil {
		rollbackInstall()
		return err
	}

	// Step 6 (N13): Set watermarks, register WAL, and clear needsCatchup /
	// snapshotInstalling ONLY at install complete (never clearing a shared-WAL
	// halt).
	e.term.Store(term)
	e.committedLSN.Store(snapLSN)
	e.appliedLSN.Store(snapLSN)
	if snapLSN > 0 {
		advanceAtomicMax(&e.coldMaxFlushedLSN, snapLSN)
	}
	if e.walCoord != nil {
		e.walForgottenForCatchup.Store(false)
		e.walCoord.RegisterShard(e.shardID)
		e.walCoord.ResetShardCheckpoint(e.shardID, resetCkpt)
	} else if e.wal != nil {
		_ = e.wal.UnforgetShard(e.shardID)
	}
	e.unfenceMu.Lock()
	e.needsCatchup.Store(false)
	e.snapshotInstalling.Store(false)
	e.unfenceMu.Unlock()
	e.broadcastCommitWaiters()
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

	// Reject bounded rollback before wiping in-memory state whenever cold has
	// already persisted records past maxLSN.
	if bounded {
		if flsn := e.coldMaxFlushedLSN.Load(); flsn > maxLSN {
			return e.refuseRollbackLocked(maxLSN, fmt.Errorf("%w: cold flushed lsn %d exceeds rollback lsn %d", ErrNeedCatchup, flsn, maxLSN))
		}
		if e.wal != nil && e.commitTrackingEnabled.Load() {
			if cp := e.wal.PersistedCommittedLSN(e.shardID); cp > maxLSN {
				return e.refuseRollbackLocked(maxLSN, fmt.Errorf("%w: persisted commit lsn %d exceeds rollback lsn %d", ErrNeedCatchup, cp, maxLSN))
			}
		}
	}

	rebuilt := false
	defer func() {
		if !rebuilt {
			if e.installMarkerFS() != nil {
				if mErr := e.writeInstallMarker(); mErr != nil {
					slog.Error("statestore: failed to write install marker after rebuildFromWAL failure",
						"shard_id", e.shardID, "err", mErr)
				}
			}
			e.latchNeedsCatchupAndFence()
		}
	}()

	if err := e.resetInMemoryStateAllLocked(); err != nil {
		return fmt.Errorf("engine: reset in-memory state: %w", err)
	}

	if e.wal != nil {
		if err := e.wal.Flush(); err != nil {
			return fmt.Errorf("engine: flush wal before rebuild: %w", err)
		}
	}

	var coldFlushedLSN map[ulid.ULID]uint64
	if e.cold != nil {
		var err error
		coldFlushedLSN, _, err = e.recoverFromCold()
		if err != nil {
			return fmt.Errorf("engine: cold recovery during rebuild: %w", err)
		}
		if bounded {
			if coldRecoveredMaxLSN := e.coldMaxFlushedLSN.Load(); coldRecoveredMaxLSN > maxLSN {
				return e.refuseRollbackLocked(maxLSN, fmt.Errorf("%w: recovered cold lsn %d exceeds rollback lsn %d", ErrNeedCatchup, coldRecoveredMaxLSN, maxLSN))
			}
		}
	}

	e.replayActive.Add(1)
	defer e.replayActive.Add(-1)

	var lastReplayedLSN uint64
	if e.wal != nil {
		if !bounded || maxLSN > 0 {
			ctx := context.Background()
			fromLSN := e.wal.Checkpoint(e.shardID)
			replayCap := uint64(0)
			if bounded {
				replayCap = maxLSN
			}
			// with commit tracking a rebuild keeps the old commit point, so it
			// replays the records above it as uncommitted, the same as a restart.
			err := func() error {
				e.inWALRecovery.Store(true)
				defer e.inWALRecovery.Store(false)
				return e.wal.ReplayShardRange(e.shardID, fromLSN, replayCap, func(rec wal.Record) error {
					if rec.LSN > lastReplayedLSN {
						lastReplayedLSN = rec.LSN
					}
					return e.applyWALRecord(ctx, rec, coldFlushedLSN, true, true)
				})
			}()
			if err != nil {
				return fmt.Errorf("engine: replay wal during rebuild: %w", err)
			}
		}
	}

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
			if e.wal != nil && e.commitTrackingEnabled.Load() {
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
		e.reregisterSharedWALAfterCatchup()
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
			for slot := range sp.hotSlots {
				if int(slot) >= len(sp.entries) {
					continue
				}
				ent := &sp.entries[slot]
				tier := ent.TierState()
				if tier != TierHot && tier != TierColdWithHotDelta {
					continue
				}
				sz := int64(e.slotStateSizeLocked(ent, uint32(i)))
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
// visibility via waitSlotCommitted, returns record.ErrNotFound consistently
// when the record is missing (regardless of mask bits), and gathers all
// requested sections alongside CommittedLSN in a single tear-free view.
//
// On cold records, requests restricted to Page-0 fields (SectionMeta,
// SectionPending, SectionMailboxWaits, and inline SectionOrder) issue only a
// single 4 KiB metadata Pread without reading the cold record body.
func (e *Engine) LoadSections(ctx context.Context, id ulid.ULID, mask record.SectionMask) (record.RecordSections, error) {
	if e.closed.Load() {
		return record.RecordSections{}, ErrEngineClosed
	}
	if e.wiping.Load() || e.snapshotInstalling.Load() {
		return record.RecordSections{}, ErrFenced
	}
	sim.BuggifyYield("record.read.before_lifecycle_rlock")
	hint := uint32(e.index.SprigFor(id))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return record.RecordSections{}, ErrEngineClosed
	}
	if e.wiping.Load() || e.snapshotInstalling.Load() {
		return record.RecordSections{}, ErrFenced
	}

	for {
		if e.closed.Load() {
			return record.RecordSections{}, ErrEngineClosed
		}
		if e.wiping.Load() || e.snapshotInstalling.Load() {
			return record.RecordSections{}, ErrFenced
		}
		sp, bi, ok := e.index.tryRLockSprig(id)
		if !ok {
			return record.RecordSections{}, ErrEngineClosed
		}
		slot, ent, found := sp.findLocked(bi, id)
		if waited, err := e.waitSlotCommitted(ctx, hint, sp, slot, found); err != nil {
			return record.RecordSections{}, err
		} else if waited {
			continue
		}
		if !found || !ent.IsLive() {
			sp.mu.RUnlock()
			return record.RecordSections{}, record.ErrNotFound
		}

		runLSN := e.CommittedLSN()
		tier := ent.TierState()
		coldLoc := e.slotColdLocLocked(ent, hint)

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
				return record.RecordSections{RunLSN: runLSN}, nil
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
			return record.RecordSections{}, err
		}

		needColdBody := mask&(record.SectionEvents|record.SectionItems) != 0 ||
			(mask&record.SectionItemInputs != 0 && hasColdStepInputs)
		needColdOrder := mask&record.SectionOrder != 0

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
				return record.RecordSections{}, err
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
			return record.RecordSections{}, err
		}
		if err := mergeColdBaseIntoSections(&hotSnap, coldRun, mask, hasColdStepInputs); err != nil {
			return record.RecordSections{}, err
		}
		return hotSnap, nil
	}
}

func (e *Engine) loadHotSectionsLocked(ent *RunIndexEntry, mask record.SectionMask, runLSN uint64, hint uint32) (record.RecordSections, error) {
	snap := record.RecordSections{RunLSN: runLSN}
	if mask == 0 {
		return snap, nil
	}
	headH, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return record.RecordSections{}, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return record.RecordSections{}, err
	}

	if mask&record.SectionMeta != 0 {
		rm, err := e.loadRecordMetaLocked(headChunk, &hdr, hint)
		if err != nil {
			return record.RecordSections{}, err
		}
		snap.Meta = rm
	}
	if mask&record.SectionEvents != 0 {
		evts, err := e.loadEventsLocked(headH, hint)
		if err != nil {
			return record.RecordSections{}, err
		}
		snap.Events = evts
	}
	if mask&record.SectionItems != 0 {
		items, err := e.loadMergedStepsLocked(headH, hint)
		if err != nil {
			return record.RecordSections{}, err
		}
		snap.Items = items
	}
	if mask&record.SectionItemInputs != 0 {
		if hdr.StepInputsHandle == InvalidHandle {
			snap.ItemInputs = map[string][]byte{}
		} else {
			buf, err := readBlobChain(e.alloc, hdr.StepInputsHandle, hint)
			if err != nil {
				return record.RecordSections{}, err
			}
			inputs, err := decodeStepInputs(buf)
			if err != nil {
				return record.RecordSections{}, err
			}
			snap.ItemInputs = inputs
		}
	}
	if mask&record.SectionOrder != 0 {
		order, err := e.readStackFromHeadLocked(headChunk, &hdr, hint)
		if err != nil {
			return record.RecordSections{}, err
		}
		snap.Order = order
	}
	if mask&record.SectionPending != 0 {
		pend, err := e.readPendingLocked(headChunk, &hdr, hint)
		if err != nil {
			return record.RecordSections{}, err
		}
		snap.Pending = pend
	}
	if mask&record.SectionSubRecords != 0 {
		subs, err := e.loadSubRecordsSliceFromHeaderLocked(&hdr, hint)
		if err != nil {
			return record.RecordSections{}, err
		}
		snap.SubRecords = subs
	}
	if mask&record.SectionSubRecordsMeta != 0 {
		sm, err := e.loadSubRecordsMetaSliceFromHeaderLocked(&hdr, hint)
		if err != nil {
			return record.RecordSections{}, err
		}
		snap.SubRecordsMeta = sm
	}
	if mask&record.SectionMailboxWaits != 0 {
		if hdr.InboxHandle != InvalidHandle {
			ist, err := e.loadMailboxLocked(&hdr, hint)
			if err != nil {
				return record.RecordSections{}, err
			}
			snap.MailboxWaits = storedMailboxToWaitSet(ist)
		}
	}
	return snap, nil
}

func (e *Engine) loadHotDeltaSectionsLocked(ent *RunIndexEntry, mask record.SectionMask, runLSN uint64, hint uint32) (record.RecordSections, bool, error) {
	snap := record.RecordSections{RunLSN: runLSN}
	if mask == 0 {
		return snap, false, nil
	}
	headH, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return record.RecordSections{}, false, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return record.RecordSections{}, false, err
	}
	hasColdStepInputs := hdr.Flags&hdrFlagColdHasStepInputs != 0

	if mask&record.SectionMeta != 0 {
		rm, err := e.loadRecordMetaLocked(headChunk, &hdr, hint)
		if err != nil {
			return record.RecordSections{}, false, err
		}
		snap.Meta = rm
	}
	if mask&record.SectionItems != 0 {
		deltaItems, err := e.loadMergedStepsLocked(headH, hint)
		if err != nil {
			return record.RecordSections{}, false, err
		}
		snap.Items = deltaItems
	}
	if mask&record.SectionItemInputs != 0 && !hasColdStepInputs {
		snap.ItemInputs = map[string][]byte{}
	}
	if mask&record.SectionOrder != 0 {
		deltaOrder, err := e.readStackFromHeadLocked(headChunk, &hdr, hint)
		if err != nil {
			return record.RecordSections{}, false, err
		}
		snap.Order = deltaOrder
	}
	if mask&record.SectionPending != 0 {
		pend, err := e.readPendingLocked(headChunk, &hdr, hint)
		if err != nil {
			return record.RecordSections{}, false, err
		}
		snap.Pending = pend
	}
	if mask&record.SectionSubRecords != 0 {
		subs, err := e.loadSubRecordsSliceFromHeaderLocked(&hdr, hint)
		if err != nil {
			return record.RecordSections{}, false, err
		}
		snap.SubRecords = subs
	}
	if mask&record.SectionSubRecordsMeta != 0 {
		sm, err := e.loadSubRecordsMetaSliceFromHeaderLocked(&hdr, hint)
		if err != nil {
			return record.RecordSections{}, false, err
		}
		snap.SubRecordsMeta = sm
	}
	if mask&record.SectionMailboxWaits != 0 {
		if hdr.InboxHandle != InvalidHandle {
			ist, err := e.loadMailboxLocked(&hdr, hint)
			if err != nil {
				return record.RecordSections{}, false, err
			}
			snap.MailboxWaits = storedMailboxToWaitSet(ist)
		}
	}
	return snap, hasColdStepInputs, nil
}

func (e *Engine) loadSubRecordsSliceFromHeaderLocked(hdr *hotRunHeader, hint uint32) ([]record.SubRecord, error) {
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
	out := make([]record.SubRecord, 0, len(subs))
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
		out = append(out, record.SubRecord{
			Key:     sr.Key,
			Label:   sr.Label,
			Status:  sr.Status,
			Meta:    meta,
			Payload: payload,
		})
	}
	return out, nil
}

func (e *Engine) loadSubRecordsMetaSliceFromHeaderLocked(hdr *hotRunHeader, hint uint32) ([]record.SubRecordMeta, error) {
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
	out := make([]record.SubRecordMeta, 0, len(subs))
	for _, sr := range subs {
		var meta []byte
		if sr.HasMeta && len(sr.Meta) > 0 {
			meta = append([]byte(nil), sr.Meta...)
		}
		out = append(out, record.SubRecordMeta{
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

func (e *Engine) loadColdSections(loc cold.ColdLoc, mask record.SectionMask, runLSN uint64) (record.RecordSections, error) {
	if e.cold == nil {
		return record.RecordSections{}, ErrColdNotConfigured
	}
	snap := record.RecordSections{RunLSN: runLSN}

	// Page-0-only fast path: Meta, Pending, MailboxWaits, and inline Order require
	// only a single 4 KiB ReadMeta Pread.
	const page0Mask = record.SectionMeta | record.SectionOrder | record.SectionPending | record.SectionMailboxWaits
	if mask&^page0Mask == 0 {
		rawMeta, err := e.coldReadMetadata(loc)
		if err != nil {
			return record.RecordSections{}, err
		}
		cm, err := decodeColdMetaBytes(rawMeta.MetaBytes)
		if err != nil {
			return record.RecordSections{}, err
		}
		if mask&record.SectionMeta != 0 {
			rm, err := coldMetaToRecordMeta(cm)
			if err != nil {
				return record.RecordSections{}, err
			}
			snap.Meta = rm
		}
		if mask&record.SectionOrder != 0 {
			if cm.ColdFlags&coldMetaFlagInlineStack != 0 {
				if len(cm.InlineStack) == 0 {
					snap.Order = []string{}
				} else {
					snap.Order = append([]string(nil), cm.InlineStack...)
				}
			} else {
				stack, err := e.coldReadStack(loc)
				if err != nil {
					return record.RecordSections{}, err
				}
				if stack == nil {
					stack = []string{}
				}
				snap.Order = stack
			}
		}
		if mask&record.SectionPending != 0 {
			if len(cm.Pending) == 0 {
				snap.Pending = []string{}
			} else {
				pend, err := decodePendingSet(cm.Pending)
				if err != nil {
					return record.RecordSections{}, err
				}
				snap.Pending = pend
			}
		}
		if mask&record.SectionMailboxWaits != 0 {
			if len(cm.Inbox) > 0 {
				ist, err := decodeMailboxState(cm.Inbox)
				if err != nil {
					return record.RecordSections{}, err
				}
				snap.MailboxWaits = storedMailboxToWaitSet(ist)
			}
		}
		return snap, nil
	}

	// SubRecord-only fast path: read only the cold sub-record section.
	const subMask = record.SectionSubRecords | record.SectionSubRecordsMeta
	if mask&^subMask == 0 {
		buf, err := e.coldReadDefers(loc)
		if err != nil {
			return record.RecordSections{}, err
		}
		if len(buf) > 0 {
			entries, err := decodeColdSubRecords(buf)
			if err != nil {
				return record.RecordSections{}, err
			}
			if mask&record.SectionSubRecords != 0 {
				snap.SubRecords = coldSubRecordsToSlice(entries)
			}
			if mask&record.SectionSubRecordsMeta != 0 {
				snap.SubRecordsMeta = coldSubRecordsMetaToSlice(entries)
			}
		}
		return snap, nil
	}

	// ItemInputs-only fast path: check Page 0 HasStepInputs flag before reading StepInputs.
	if mask == record.SectionItemInputs {
		inputs, err := e.loadColdStepInputs(loc)
		if err != nil {
			return record.RecordSections{}, err
		}
		snap.ItemInputs = inputs
		return snap, nil
	}

	// Full cold record read when Events, Items, or mixed body sections are requested.
	run, err := e.coldReadRun(loc)
	if err != nil {
		return record.RecordSections{}, err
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

	if mask&record.SectionMeta != 0 {
		if err := decodeCM(); err != nil {
			return record.RecordSections{}, err
		}
		rm, err := coldMetaToRecordMeta(cm)
		if err != nil {
			return record.RecordSections{}, err
		}
		snap.Meta = rm
	}
	if mask&record.SectionEvents != 0 {
		evts, err := decodeEvents(run.EventsBytes)
		if err != nil {
			return record.RecordSections{}, err
		}
		snap.Events = evts
	}
	if mask&record.SectionItems != 0 {
		items := make(map[string][]byte, len(run.Steps))
		if err := mergeColdRunStepsInto(run, items); err != nil {
			return record.RecordSections{}, err
		}
		snap.Items = items
	}
	if mask&record.SectionItemInputs != 0 {
		if len(run.StepInBytes) == 0 {
			snap.ItemInputs = map[string][]byte{}
		} else {
			inputs, err := decodeStepInputs(run.StepInBytes)
			if err != nil {
				return record.RecordSections{}, err
			}
			snap.ItemInputs = inputs
		}
	}
	if mask&record.SectionOrder != 0 {
		order := make([]string, len(run.StackIDs))
		copy(order, run.StackIDs)
		snap.Order = order
	}
	if mask&record.SectionPending != 0 {
		if err := decodeCM(); err != nil {
			return record.RecordSections{}, err
		}
		if len(cm.Pending) == 0 {
			snap.Pending = []string{}
		} else {
			pend, err := decodePendingSet(cm.Pending)
			if err != nil {
				return record.RecordSections{}, err
			}
			snap.Pending = pend
		}
	}
	if mask&(record.SectionSubRecords|record.SectionSubRecordsMeta) != 0 && len(run.DeferBytes) > 0 {
		entries, err := decodeColdSubRecords(run.DeferBytes)
		if err != nil {
			return record.RecordSections{}, err
		}
		if mask&record.SectionSubRecords != 0 {
			snap.SubRecords = coldSubRecordsToSlice(entries)
		}
		if mask&record.SectionSubRecordsMeta != 0 {
			snap.SubRecordsMeta = coldSubRecordsMetaToSlice(entries)
		}
	}
	if mask&record.SectionMailboxWaits != 0 {
		if err := decodeCM(); err != nil {
			return record.RecordSections{}, err
		}
		if len(cm.Inbox) > 0 {
			ist, err := decodeMailboxState(cm.Inbox)
			if err != nil {
				return record.RecordSections{}, err
			}
			snap.MailboxWaits = storedMailboxToWaitSet(ist)
		}
	}
	return snap, nil
}

func coldSubRecordsToSlice(entries []coldSubRecordEntry) []record.SubRecord {
	out := make([]record.SubRecord, 0, len(entries))
	for _, cs := range entries {
		var payload []byte
		if len(cs.Payload) > 0 {
			payload = append([]byte(nil), cs.Payload...)
		}
		var meta []byte
		if cs.HasMeta && len(cs.Meta) > 0 {
			meta = append([]byte(nil), cs.Meta...)
		}
		out = append(out, record.SubRecord{
			Key:     cs.Key,
			Label:   cs.Label,
			Status:  cs.Status,
			Meta:    meta,
			Payload: payload,
		})
	}
	return out
}

func coldSubRecordsMetaToSlice(entries []coldSubRecordEntry) []record.SubRecordMeta {
	out := make([]record.SubRecordMeta, 0, len(entries))
	for _, cs := range entries {
		var meta []byte
		if cs.HasMeta && len(cs.Meta) > 0 {
			meta = append([]byte(nil), cs.Meta...)
		}
		out = append(out, record.SubRecordMeta{
			Key:     cs.Key,
			Label:   cs.Label,
			Status:  cs.Status,
			HasMeta: cs.HasMeta && len(meta) > 0,
			Meta:    meta,
		})
	}
	return out
}

func mergeColdBaseIntoSections(snap *record.RecordSections, coldRun *cold.ColdRunData, mask record.SectionMask, hasColdStepInputs bool) error {
	if mask&record.SectionEvents != 0 {
		evts, err := decodeEvents(coldRun.EventsBytes)
		if err != nil {
			return err
		}
		snap.Events = evts
	}
	if mask&record.SectionItems != 0 {
		merged := make(map[string][]byte, len(coldRun.Steps)+len(snap.Items))
		if err := mergeColdRunStepsInto(coldRun, merged); err != nil {
			return err
		}
		for k, v := range snap.Items {
			merged[k] = v
		}
		snap.Items = merged
	}
	if mask&record.SectionItemInputs != 0 && hasColdStepInputs {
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
	if mask&record.SectionOrder != 0 {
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
func (e *Engine) beginApplyingDecodedBatch(pendingEligible []decodedWALRecord, newRecs []decodedWALRecord, leaderCommittedLSN uint64) {
	e.applyingRunsMu.Lock()
	if e.applyingRuns == nil {
		e.applyingRuns = make(map[ulid.ULID]struct{}, len(pendingEligible)+len(newRecs))
	} else {
		clear(e.applyingRuns)
	}
	e.applyingAllRuns = false
	for i := range pendingEligible {
		d := &pendingEligible[i]
		if d.rec.Type == wal.RecShardReset {
			e.applyingAllRuns = true
			break
		}
		if d.hasRun {
			e.applyingRuns[d.runID] = struct{}{}
		}
	}
	if !e.applyingAllRuns {
		for i := range newRecs {
			d := &newRecs[i]
			if d.rec.Type != wal.RecShardReset && d.rec.LSN > leaderCommittedLSN {
				continue
			}
			if d.rec.Type == wal.RecShardReset {
				e.applyingAllRuns = true
				break
			}
			if d.hasRun {
				e.applyingRuns[d.runID] = struct{}{}
			}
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

const (
	telemetryWindowSize       = 64
	telemetryStripes          = 64
	telemetryStripeMask       = telemetryStripes - 1
	telemetrySamplesPerStripe = 4
	telemetryTSBaseBit        = 32
	telemetryValidBit         = uint64(1) << 31
	telemetryUSMask           = telemetryValidBit - 1
	defaultApplyLatencyWindow = 10 * time.Second
	telemetryMaxFutureSkewMS  = int32(1000)
)

// packLatencySample encodes a latency sample in microseconds (bits 0..30) with
// a 1-bit valid flag (bit 31) and the lower 32 bits of the monotonic ms clock
// (bits 32..63). Bit 31 guarantees every written sample is non-zero even when
// MonoNow() == 0 and latency is 0us, keeping unwritten/cleared slots (0)
// unambiguously distinguishable.
func packLatencySample(now time.Duration, us uint64) uint64 {
	us = min(us, telemetryUSMask)
	tsMS := uint64(uint32(max(now/time.Millisecond, 0)))
	return (tsMS << telemetryTSBaseBit) | telemetryValidBit | us
}

// telemetryStripe packs a stripe's in-flight mutation count and its 4 most
// recent apply latency samples onto a single 64-byte cache line so parallel
// primary mutations on distinct runs touch disjoint cache lines.
type telemetryStripe struct {
	inFlight atomic.Int64
	count    atomic.Uint64
	samples  [telemetrySamplesPerStripe]atomic.Uint64
	_        [16]byte
}

// Compile-time assertion: telemetryStripe MUST be exactly 64 bytes (1 cache line).
var _ [64]byte = [unsafe.Sizeof(telemetryStripe{})]byte{}

func telemetryStripeFor(id ulid.ULID) uint32 {
	// ULID bytes 6..15 are random entropy; mix the last two bytes for uniform
	// distribution across all 64 stripes without reading Engine.index.
	return (uint32(id[15]) ^ uint32(id[14])) & telemetryStripeMask
}

// mutationTelemetry tracks a single primary mutation's stripe and start time so
// local apply latency can be recorded when local WAL durability finishes rather
// than after remote follower quorum acks return.
type mutationTelemetry struct {
	stripe    uint32
	startMono time.Duration
	active    bool
	recorded  bool
	// postCommit is the wait that the replication hook gave with
	// DeferPostCommitWait.  leaveMutation runs it after the lifecycle lock is
	// released.
	postCommit func()
}

func (e *Engine) enterMutation(stripe uint32) mutationTelemetry {
	s := stripe & telemetryStripeMask
	e.telemetry[s].inFlight.Add(1)
	return mutationTelemetry{
		stripe:    s,
		startMono: e.clock.MonoNow(),
		active:    true,
	}
}

func (e *Engine) recordApplyLatency(stripe uint32, startMono time.Duration) {
	st := &e.telemetry[stripe&telemetryStripeMask]
	now := e.clock.MonoNow()
	d := now - startMono
	if d < 0 {
		d = 0
	}
	packed := packLatencySample(now, uint64(d/time.Microsecond))
	idx := st.count.Add(1) - 1
	st.samples[idx&(telemetrySamplesPerStripe-1)].Store(packed)
}

func (e *Engine) leaveMutation(mut *mutationTelemetry) {
	if mut == nil || !mut.active {
		return
	}
	e.telemetry[mut.stripe&telemetryStripeMask].inFlight.Add(-1)
	if !mut.recorded {
		e.recordApplyLatency(mut.stripe, mut.startMono)
	}
	if wait := mut.postCommit; wait != nil {
		mut.postCommit = nil
		wait()
	}
}

func (e *Engine) inFlightMutationCount() int64 {
	var total int64
	for i := range e.telemetry {
		total += e.telemetry[i].inFlight.Load()
	}
	if total < 0 {
		return 0
	}
	return total
}

func (e *Engine) applyLatencyP99US(now time.Duration) uint64 {
	type latSample struct {
		tsMS uint32
		us   uint64
	}
	nowMS := uint32(max(now/time.Millisecond, 0))
	const windowMS = int32(defaultApplyLatencyWindow / time.Millisecond)

	var all [telemetryStripes * telemetrySamplesPerStripe]latSample
	total := 0
	for i := range e.telemetry {
		st := &e.telemetry[i]
		n := st.count.Load()
		if n == 0 {
			continue
		}
		if n > telemetrySamplesPerStripe {
			n = telemetrySamplesPerStripe
		}
		for j := uint64(0); j < n; j++ {
			packed := st.samples[j].Load()
			if packed == 0 {
				continue
			}
			tsMS := uint32(packed >> telemetryTSBaseBit)
			// Expire samples older than defaultApplyLatencyWindow so an idle or
			// recovered primary's LocalApplyP99US decays back to 0 cleanly.
			// Lazily CAS-zero expired slots so stale samples cannot resurrect
			// across 32-bit monotonic millisecond wraparound (~49.7 days).
			ageMS := int32(nowMS - tsMS)
			if ageMS > windowMS || ageMS < -telemetryMaxFutureSkewMS {
				st.samples[j].CompareAndSwap(packed, 0)
				continue
			}
			all[total] = latSample{
				tsMS: tsMS,
				us:   packed & telemetryUSMask,
			}
			total++
		}
	}
	if total == 0 {
		return 0
	}
	// If more than telemetryWindowSize samples exist across stripes, keep the
	// newest telemetryWindowSize samples by monotonic millisecond timestamp so
	// stale slow samples on idle stripes cannot pin P99 indefinitely.
	if total > telemetryWindowSize {
		for i := 1; i < total; i++ {
			v := all[i]
			j := i - 1
			for j >= 0 && int32(v.tsMS-all[j].tsMS) > 0 {
				all[j+1] = all[j]
				j--
			}
			all[j+1] = v
		}
		total = telemetryWindowSize
	}
	var buf [telemetryWindowSize]uint64
	for i := 0; i < total; i++ {
		buf[i] = all[i].us
	}
	for i := 1; i < total; i++ {
		v := buf[i]
		j := i - 1
		for j >= 0 && buf[j] > v {
			buf[j+1] = buf[j]
			j--
		}
		buf[j+1] = v
	}
	p99Idx := (total*99+99)/100 - 1
	if p99Idx < 0 {
		p99Idx = 0
	}
	if p99Idx >= total {
		p99Idx = total - 1
	}
	return buf[p99Idx]
}

// latencyRing is a fixed-size, lock-free sliding window for computing P99
// latency in microseconds with zero heap allocations.
type latencyRing struct {
	samples [telemetryWindowSize]atomic.Uint64
	count   atomic.Uint64
}

func (r *latencyRing) recordUS(now time.Duration, us uint64) {
	packed := packLatencySample(now, us)
	idx := r.count.Add(1) - 1
	r.samples[idx%telemetryWindowSize].Store(packed)
}

func (r *latencyRing) p99US(now time.Duration) uint64 {
	n := r.count.Load()
	if n == 0 {
		return 0
	}
	size := int(n)
	if size > telemetryWindowSize {
		size = telemetryWindowSize
	}
	nowMS := uint32(max(now/time.Millisecond, 0))
	const windowMS = int32(defaultApplyLatencyWindow / time.Millisecond)

	var buf [telemetryWindowSize]uint64
	total := 0
	for i := 0; i < size; i++ {
		packed := r.samples[i].Load()
		if packed == 0 {
			continue
		}
		tsMS := uint32(packed >> telemetryTSBaseBit)
		ageMS := int32(nowMS - tsMS)
		if ageMS > windowMS || ageMS < -telemetryMaxFutureSkewMS {
			r.samples[i].CompareAndSwap(packed, 0)
			continue
		}
		buf[total] = packed & telemetryUSMask
		total++
	}
	if total == 0 {
		return 0
	}
	// Stack-allocated insertion sort over <= 64 samples (zero allocations).
	for i := 1; i < total; i++ {
		v := buf[i]
		j := i - 1
		for j >= 0 && buf[j] > v {
			buf[j+1] = buf[j]
			j--
		}
		buf[j+1] = v
	}
	p99Idx := (total*99+99)/100 - 1
	if p99Idx < 0 {
		p99Idx = 0
	}
	if p99Idx >= total {
		p99Idx = total - 1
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
	depth := e.inFlightMutationCount()
	now := e.clock.MonoNow()
	return EngineTelemetry{
		LocalApplyP99US: e.applyLatencyP99US(now),
		DiskReadP99US:   e.coldReadLatency.p99US(now),
		QueueDepth:      uint32(depth),
	}
}

func (e *Engine) recordDurationUS(ring *latencyRing, start time.Duration) {
	now := e.clock.MonoNow()
	d := now - start
	if d < 0 {
		d = 0
	}
	ring.recordUS(now, uint64(d/time.Microsecond))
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
