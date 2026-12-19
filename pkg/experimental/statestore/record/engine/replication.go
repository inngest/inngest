package engine

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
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
	e.refreshCommitTrackingLocked()
	e.hookMu.Unlock()
	e.syncRuntimeHooks()
}

// SetMutationObserver replaces the engine's MutationObserver at runtime.
func (e *Engine) SetMutationObserver(fn MutationObserver) {
	e.hookMu.Lock()
	e.mutObserver = fn
	e.refreshCommitTrackingLocked()
	e.hookMu.Unlock()
	e.syncRuntimeHooks()
}

// SetReadCommitWaiter replaces the engine's ReadCommitWaiter at runtime.
func (e *Engine) SetReadCommitWaiter(fn ReadCommitWaiter) {
	e.hookMu.Lock()
	e.readCommitWaiter = fn
	e.refreshCommitTrackingLocked()
	e.hookMu.Unlock()
	e.syncRuntimeHooks()
}

// SetApplyHookForTest installs an optional hook invoked before each staged
// follower record is applied by ListStaging (used by conformance tests to
// inject mid-batch transient/fatal apply faults). Pass nil to clear.
func (e *Engine) SetApplyHookForTest(fn func(wal.Record) error) {
	e.applyHookMu.Lock()
	e.applyHook = fn
	e.applyHookMu.Unlock()
}

func (e *Engine) getApplyHook() func(wal.Record) error {
	e.applyHookMu.RLock()
	fn := e.applyHook
	e.applyHookMu.RUnlock()
	return fn
}

func (e *Engine) recordEngineOpError(err error) {
	if err != nil && e.rt != nil {
		e.rt.RecordEngineOpError(err)
	}
}

func (e *Engine) recordReadError(err error) {
	if err != nil && e.rt != nil {
		e.rt.RecordReadError(err)
	}
}

// EnableCommitTracking explicitly enables or disables persistent commit
// tracking (which clamps cold flushes to CommittedLSN and rejects reads while
// fenced until unfenced or commit tracking is disabled).
func (e *Engine) EnableCommitTracking(enabled bool) {
	if e.rt != nil {
		e.rt.SetCommitTracking(enabled)
	}
}

func (e *Engine) refreshCommitTrackingLocked() bool {
	enabled := e.repHook != nil || e.mutObserver != nil || e.readCommitWaiter != nil
	e.commitWaitEnabled.Store(enabled)
	return enabled
}

func (e *Engine) syncRuntimeHooks() {
	if e.rt == nil {
		return
	}
	e.hookMu.RLock()
	h, obs, waiter := e.repHook, e.mutObserver, e.readCommitWaiter
	e.hookMu.RUnlock()

	if h != nil || obs != nil {
		e.rt.SetReplicationHook(&runReplicationHookAdapter{
			eng:  e,
			hook: h,
			obs:  obs,
		})
	} else {
		e.rt.SetReplicationHook(nil)
	}
	if waiter != nil {
		e.rt.SetReadCommitWaiter(shard.ReadCommitWaiterFunc(waiter))
	} else {
		e.rt.SetReadCommitWaiter(nil)
	}
	// a MutationObserver only observes records.  it does not replicate them,
	// so it does not turn on commit tracking, and Finish commits each record
	// after the local WAL sync as it does with no hook.
	if h != nil || waiter != nil {
		e.rt.SetCommitTracking(true)
	}
}

func (e *Engine) hasReplicationHookOrObserver() bool {
	if !e.commitWaitEnabled.Load() {
		return false
	}
	e.hookMu.RLock()
	has := e.repHook != nil || e.mutObserver != nil
	e.hookMu.RUnlock()
	return has
}

// Term returns the shard's current replication term stamped onto primary WAL
// records.
func (e *Engine) Term() uint64 {
	if e.rt == nil {
		return 0
	}
	return e.rt.Term()
}

// SetTerm sets the shard's current replication term stamped onto subsequent
// primary WAL records.
func (e *Engine) SetTerm(term uint64) {
	if e.rt != nil {
		e.rt.SetTerm(term)
	}
}

// IsFenced reports whether the engine is currently fenced against primary
// mutations.
func (e *Engine) IsFenced() bool {
	if e.rt == nil {
		return false
	}
	return e.rt.Fenced()
}

// Wiping reports whether WipeColdAndAuxForInstall is currently executing.
// Read entry points check Wiping to fail immediately with a transient error
// without waiting for the wipe to complete.
func (e *Engine) Wiping() bool {
	if e.rt == nil {
		return false
	}
	return e.rt.Wiping()
}

// NeedsCatchup reports whether the engine discarded incomplete cold snapshot
// state (for example after an aborted or crash-interrupted install) and
// requires a full catchup before serving or being elected primary.
func (e *Engine) NeedsCatchup() bool {
	if e.rt == nil {
		return false
	}
	return e.rt.NeedsCatchup()
}

// ClearNeedsCatchup is a no-op under shard.Runtime: once NeedsCatchup is
// latched (by wipe, escalation, or restart with install.inprogress), only a
// completed ResetFromColdSnapshot clears it.
func (e *Engine) ClearNeedsCatchup() {}

// EscalateStuckFenced moves a fenced Engine that pins the shared WAL into
// NeedsCatchup, syncing install.inprogress before forgetting the shard from
// the shared WAL coordinator.
func (e *Engine) EscalateStuckFenced() (bool, error) {
	if e.closed.Load() || e.rt == nil {
		return false, ErrEngineClosed
	}
	escalated, err := e.rt.EscalateStuckFenced()
	return escalated, mapRunShardErr(err)
}

// AppliedLSN returns the highest WAL LSN applied to in-memory engine state.
func (e *Engine) AppliedLSN() uint64 {
	if e.rt == nil {
		return 0
	}
	return e.rt.AppliedLSN()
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

// CommittedLSN returns the highest WAL LSN confirmed committed on this shard.
func (e *Engine) CommittedLSN() uint64 {
	if e.rt == nil {
		return 0
	}
	return e.rt.CommittedLSN()
}

// SetCommittedLSN monotonically advances the engine's committed LSN watermark
// and wakes any readers waiting for in-flight mutations at or below lsn to
// commit.
func (e *Engine) SetCommittedLSN(lsn uint64) {
	if e.rt != nil {
		e.rt.AdvanceCommit(lsn)
	}
}

// persistCommitPointForExternalWrite ensures commitPoint is durably persisted
// in wal.ckpt before any state with LSN <= commitPoint is materialized outside
// the WAL (cold blocks or cold tombstones) when commit tracking is enabled.
func (e *Engine) persistCommitPointForExternalWrite(commitPoint uint64) error {
	if e.rt == nil || !e.rt.HasWAL() || !e.rt.CommitTracking() || commitPoint == 0 {
		return nil
	}
	return mapRunShardErr(e.rt.PersistCommit(commitPoint))
}

func (e *Engine) waitCommittedLSN(ctx context.Context, lsn uint64) error {
	if lsn == 0 || e.rt == nil {
		return nil
	}
	if e.rt.CommittedLSN() >= lsn {
		return nil
	}
	e.commitWaiters.Add(1)
	defer e.commitWaiters.Add(-1)
	return mapRunShardErr(e.rt.WaitCommitted(ctx, lsn))
}

// waitSlotLSNCommitted waits for the in-flight LSN of an index slot.  resetGen
// is the shard.Runtime ResetGen read with the slot.  a truncate after that read
// can remove lsn, and then this returns ErrFenced and does not wait for a
// record that only a later write commits.
func (e *Engine) waitSlotLSNCommitted(ctx context.Context, lsn, resetGen uint64) error {
	if lsn == 0 || e.rt == nil {
		return nil
	}
	e.commitWaiters.Add(1)
	defer e.commitWaiters.Add(-1)
	return mapRunShardErr(e.rt.WaitCommittedSinceReset(ctx, lsn, resetGen))
}

// waitSlotCommitted checks whether slot has an uncommitted in-flight mutation
// (InFlightLSN > committedLSN) or whether commit-tracked reads are fenced.
// When waiting, it releases both sp.mu and lifecycleMu across the wait,
// re-acquires lifecycleMu, and returns waited=true so the caller retries its
// lookup loop cleanly.
func (e *Engine) waitSlotCommitted(ctx context.Context, hint uint32, sp *indexSprig, slot uint32, found bool, runID ulid.ULID) (bool, error) {
	if e.isWipingOrInstalling() {
		sp.mu.RUnlock()
		return false, ErrFenced
	}
	if e.isCommitTracking() && e.isFenced() {
		sp.mu.RUnlock()
		return false, ErrFenced
	}
	resetGen := e.rt.ResetGen()
	if stagedLSN := e.stagedTailLSNForRun(runID); stagedLSN > 0 {
		sp.mu.RUnlock()
		e.lifecycleMu.RUnlock(hint)
		err := e.waitStagedTailLSNApplied(ctx, stagedLSN, resetGen)
		e.lifecycleMu.RLock(hint)
		if err != nil {
			return true, err
		}
		if e.closed.Load() {
			return true, ErrEngineClosed
		}
		if e.isWipingOrInstalling() {
			return true, ErrFenced
		}
		return true, nil
	}
	if !found || (!e.hasWAL() && !e.commitWaitEnabled.Load() && !e.isCommitTracking()) {
		return false, nil
	}
	ent := &sp.entries[slot]
	inFlight := e.slotInFlightLSNLocked(sp, slot, ent, hint)
	if inFlight <= e.CommittedLSN() {
		return false, nil
	}
	resetGen = e.rt.ResetGen()
	sp.mu.RUnlock()
	e.lifecycleMu.RUnlock(hint)
	err := e.waitSlotLSNCommitted(ctx, inFlight, resetGen)
	e.lifecycleMu.RLock(hint)
	if err != nil {
		return true, err
	}
	if e.closed.Load() {
		return true, ErrEngineClosed
	}
	if e.isWipingOrInstalling() {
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
	if e.isCommitTracking() && e.isFenced() {
		sp.mu.Unlock()
		return false, ErrFenced
	}
	if !e.hasWAL() && !e.commitWaitEnabled.Load() && !e.isCommitTracking() {
		return false, nil
	}
	ent := &sp.entries[slot]
	inFlight := e.slotInFlightLSNLocked(sp, slot, ent, hint)
	if inFlight <= e.CommittedLSN() {
		return false, nil
	}
	resetGen := e.rt.ResetGen()
	sp.mu.Unlock()
	e.lifecycleMu.RUnlock(hint)
	sim.BuggifyYield("record.mutation.before_commit_wait")
	err := e.waitSlotLSNCommitted(ctx, inFlight, resetGen)
	e.lifecycleMu.RLock(hint)
	if err != nil {
		return true, err
	}
	if e.closed.Load() {
		return true, ErrEngineClosed
	}
	if e.isFenced() {
		return true, ErrFenced
	}
	return true, nil
}

// shardDurableLSN returns this shard's durable WAL LSN (lock-free via Runtime).
func (e *Engine) shardDurableLSN() uint64 {
	if e.rt == nil || !e.rt.HasWAL() {
		return 0
	}
	return e.rt.DurableLSN()
}

// coldTombstoneEligibleLSN computes the maximum committed, WAL-durable, and
// applied LSN eligible to be persisted to cold tombstones once its commit point
// is durably recorded in wal.ckpt. Strictly lock-free (safe from cold callbacks).
func (e *Engine) coldTombstoneEligibleLSN() uint64 {
	if e.rt == nil || !e.rt.HasWAL() {
		return 0
	}
	dur := e.rt.DurableLSN()
	if applied := e.rt.AppliedLSN(); applied < dur {
		dur = applied
	}
	if e.commitWaitEnabled.Load() || e.rt.CommitTracking() || e.rt.Fenced() {
		if committed := e.rt.CommittedLSN(); committed < dur {
			dur = committed
		}
	}
	return dur
}

// coldTombstoneDurableLSN computes the maximum WAL LSN whose cold tombstones
// may be flushed to cold blocks. Strictly lock-free (safe from cold callbacks).
func (e *Engine) coldTombstoneDurableLSN() uint64 {
	dur := e.coldTombstoneEligibleLSN()
	if e.rt != nil && e.rt.HasWAL() && e.rt.CommitTracking() {
		if persisted := e.rt.PersistedCommittedLSN(); persisted < dur {
			dur = persisted
		}
	}
	return dur
}

// WALState returns the shard's current (term, durableLSN, stagedLSN, prefixHash).
func (e *Engine) WALState() (term, durableLSN, stagedLSN, prefixHash uint64) {
	if e.closed.Load() || e.rt == nil {
		return e.Term(), 0, 0, 0
	}
	return e.rt.WALState()
}

// Fence atomically fences the shard against all new primary mutations, waits
// for all in-flight staging critical sections to complete, flushes any staged
// WAL records to disk, and returns the shard's durable (term, lastLSN,
// prefixHash).
func (e *Engine) Fence() (term, lastLSN, prefixHash uint64, err error) {
	if e.closed.Load() || e.rt == nil {
		return 0, 0, 0, ErrEngineClosed
	}
	e.notifySnapshotPauseChanged()
	term, lastLSN, prefixHash, err = e.rt.Fence()
	// Drain every in-flight sprig mutation lock one-by-one (covering WAL-less
	// paths and ensuring all in-memory writes preceding Fence are visible).
	if !e.closed.Load() && e.index != nil {
		if spPtr := e.index.sprigs.Load(); spPtr != nil {
			sprigs := *spPtr
			for i := range sprigs {
				sprigs[i].mu.Lock()
				sprigs[i].mu.Unlock() //nolint:staticcheck // intentional barrier to drain in-flight sprig mutations
			}
		}
	}
	return term, lastLSN, prefixHash, mapRunShardErr(err)
}

// Unfence sets the shard's replication term to newTerm and clears the fenced
// flag so primary mutations may resume. Refuses to unfence when NeedsCatchup
// or snapshot install is active.
func (e *Engine) Unfence(newTerm uint64) {
	if e.rt == nil || e.rt.NeedsCatchup() || e.rt.Installing() {
		return
	}
	// In standalone local-only WAL mode (no replication/commit tracking),
	// reconcile committedLSN up to the local durable tip before reopening.
	if e.rt.HasWAL() && !e.rt.CommitTracking() && !e.commitWaitEnabled.Load() {
		if dur := e.rt.DurableLSN(); dur > 0 {
			e.rt.AdvanceCommit(dur)
		}
	}
	_ = e.rt.Unfence(newTerm)
}

// UnfenceFollower clears the fenced flag for a follower while keeping client
// writes blocked. Does nothing when the engine is not fenced so a late call
// cannot stop client writes on a primary that Unfence opened first.
func (e *Engine) UnfenceFollower(newTerm uint64) {
	if e.rt == nil || !e.rt.Fenced() {
		return
	}
	_ = e.rt.UnfenceFollower(newTerm)
}

// --- Thread-safe replay / follower apply context ---

type replayCtx struct {
	nowMS           int64
	lsn             uint64
	gen             uint32
	idemExpMS       int64
	skipTombFlush   bool
	lifecycleLocked bool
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
	st     shard.Staged
	stripe uint32
}

func (sw stagedWAL) LSN() uint64 {
	return sw.st.ID.LSN
}

// stageWAL validates fencing/health and stages a wal.RecRunOp payload into
// shard.Runtime while advancing run primary AppliedLSN under stageMu.
// During replay / follower apply (rc != nil) it returns rc.lsn without writing
// to WAL.
func (e *Engine) stageWAL(rc *replayCtx, runID ulid.ULID, payload []byte) (stagedWAL, error) {
	return e.stageWALOpt(rc, runID, payload, false)
}

// stageWALBypassAdmission behaves like stageWAL while bypassing write-admission
// overload checks (disk-full / WAL-pending) for delete and shrink mutations.
func (e *Engine) stageWALBypassAdmission(rc *replayCtx, runID ulid.ULID, payload []byte) (stagedWAL, error) {
	return e.stageWALOpt(rc, runID, payload, true)
}

func (e *Engine) stageWALOpt(rc *replayCtx, runID ulid.ULID, payload []byte, bypassAdmission bool) (stagedWAL, error) {
	if rc != nil {
		return stagedWAL{st: shard.Staged{ID: shard.RecordID{LSN: rc.lsn}}}, nil
	}
	if e.rt == nil {
		return stagedWAL{}, ErrEngineClosed
	}
	stripe := uint32(e.index.SprigFor(runID))
	hook := func(id shard.RecordID) error {
		e.rt.AdvancePrimaryAppliedLSN(id.LSN)
		return nil
	}
	var (
		st  shard.Staged
		err error
	)
	if bypassAdmission {
		st, err = e.rt.StageWithHookBypassAdmission(payload, hook)
	} else {
		st, err = e.rt.StageWithHook(payload, hook)
	}
	if err != nil {
		return stagedWAL{}, mapRunShardErr(err)
	}
	return stagedWAL{st: st, stripe: stripe}, nil
}

// finishWAL waits for local WAL durability and any installed ReplicationHook or
// MutationObserver after all sprig locks have been released. It temporarily
// releases lifecycleMu across Runtime.Finish so replication hooks never keep
// RunLifecycle locked while waiting on quorum or invoking in-process followers.
func (e *Engine) finishWAL(ctx context.Context, rc *replayCtx, sw stagedWAL, mut *mutationTelemetry) error {
	if rc != nil {
		return nil
	}
	e.maybeKickPressureMaint()
	if !e.hasWAL() || sw.LSN() == 0 {
		return nil
	}
	// Fail closed when commit tracking is enabled without an active replication
	// hook or observer so a write never commits locally without quorum.
	if e.rt.CommitTracking() && !e.hasReplicationHookOrObserver() {
		return fmt.Errorf("%w: %w", ErrMutationOutcomeUnknown, ErrFenced)
	}
	// only a replication hook reads the post-commit value.  without a hook,
	// context.WithValue is one more allocation on every write.
	finishCtx := ctx
	if e.commitWaitEnabled.Load() {
		finishCtx = postCommitContext(ctx, mut)
	}
	e.lifecycleMu.RUnlock(sw.stripe)
	err := e.rt.Finish(finishCtx, sw.st)
	e.lifecycleMu.RLock(sw.stripe)
	return mapRunShardErr(err)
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

// WithDeferredPostCommitWait collects waits from replication hooks.  call
// finish once after all writes release their records and the engine lock.
// otherwise a slow follower delays snapshot installs and engine shutdown.
// deferred waits receive the outer ctx so child cancellations inside an
// operation (such as SweepBatch's finishCtx) cannot cancel post-commit waits.
func WithDeferredPostCommitWait(ctx context.Context) (context.Context, func()) {
	if ctx == nil {
		ctx = context.Background()
	}
	w := &postCommitWaits{ctx: ctx}
	return context.WithValue(ctx, postCommitKey{}, w), w.finish
}

type postCommitWaits struct {
	ctx   context.Context
	mu    sync.Mutex
	done  bool
	waits []func(context.Context)
}

func (w *postCommitWaits) finish() {
	w.mu.Lock()
	if w.done {
		w.mu.Unlock()
		return
	}
	w.done = true
	waits := w.waits
	w.waits = nil
	w.mu.Unlock()
	for _, wait := range waits {
		wait(w.ctx)
	}
}

// DeferPostCommitWait gives wait to the caller that owns the engine lock.
// if it returns false, the replication hook must run wait itself.
func DeferPostCommitWait(ctx context.Context, wait func()) bool {
	if wait == nil {
		return false
	}
	return DeferPostCommitWaitContext(ctx, func(context.Context) { wait() })
}

// DeferPostCommitWaitContext is like DeferPostCommitWait, passing the outer
// context registered with WithDeferredPostCommitWait (or the mutation's ctx)
// to wait so child context cancellations inside the write do not skip pacing.
func DeferPostCommitWaitContext(ctx context.Context, wait func(context.Context)) bool {
	if ctx == nil || wait == nil {
		return false
	}
	switch v := ctx.Value(postCommitKey{}).(type) {
	case *mutationTelemetry:
		if v == nil || !v.active {
			return false
		}
		v.postCommit = func() { wait(ctx) }
	case *postCommitWaits:
		if v == nil {
			return false
		}
		v.mu.Lock()
		if v.done {
			v.mu.Unlock()
			return false
		}
		v.waits = append(v.waits, wait)
		v.mu.Unlock()
	default:
		return false
	}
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

// decodedWALRecord contains a decoded Run WAL record payload.
type decodedWALRecord struct {
	rec     wal.Record
	subOp   uint8
	runID   ulid.ULID
	hasRun  bool
	payload any
}

// ApplyReplicated durably appends replicated WAL records for this shard and
// applies each logical mutation to in-memory state in strict order.
func (e *Engine) ApplyReplicated(recs []wal.Record) error {
	if len(recs) == 0 {
		return nil
	}
	return e.ApplyReplicatedWithCommit(recs, math.MaxUint64)
}

// ApplyReplicatedWithCommit syncs the follower WAL through shard.Runtime.
// only records with LSN <= leaderCommittedLSN reach the run index.  the rest
// stay in ListStaging so the follower preserves A <= C.
func (e *Engine) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {
	if e.closed.Load() || e.rt == nil {
		return ErrEngineClosed
	}
	if e.rt.Installing() {
		return ErrFenced
	}
	if err := e.rt.UnhealthyError(); err != nil {
		return err
	}

	if len(recs) > 0 {
		// applyBatch in shard_adapter.go marks and clears the runs of each
		// batch it applies.  a second mark here is cleared by that batch.
		seenReset := false
		for i := range recs {
			rec := &recs[i]
			if rec.ShardID != e.shardID {
				continue
			}
			if seenReset {
				return fmt.Errorf("%w: trailing record after shard reset at lsn %d", wal.ErrInvalidRecord, rec.LSN)
			}
			switch rec.Type {
			case wal.RecShardReset:
				seenReset = true
			case wal.RecShardTruncate, wal.RecTermBarrier, wal.RecRunOp:
			case 0:
				return fmt.Errorf("%w: zero record type at lsn %d", wal.ErrInvalidRecord, rec.LSN)
			default:
				return fmt.Errorf("%w: record type %s is not a Run shard record at lsn %d", wal.ErrInvalidRecord, rec.Type, rec.LSN)
			}
		}
		if err := e.rt.AppendReplicated(recs); err != nil {
			return mapRunShardErr(err)
		}
	}

	if leaderCommittedLSN > 0 {
		target := min(leaderCommittedLSN, e.rt.DurableLSN())
		if target > e.rt.CommittedLSN() {
			e.rt.AdvanceCommit(target)
		}
		if e.rt.AppliedLSN() < target {
			_, _, err := e.rt.StepApplyUpTo(context.Background(), target)
			if err != nil {
				// the records are in the local WAL and in ListStaging.  the
				// background applier retries a transient failure and sets
				// ApplyStalled.  an error here makes cluster/follower.go request
				// a snapshot.
				if shard.ClassifyEngineOp(e.adapter, err) == shard.ClassTransient {
					e.rt.WakeApplier()
					return nil
				}
				return mapRunShardErr(err)
			}
		}
	}
	return nil
}

// StageReplicated validates recs, appends them to the WAL without blocking on
// Fdatasync, and stages them into ListStaging.
func (e *Engine) StageReplicated(recs []wal.Record) (shard.ReplicatedStage, error) {
	if e.closed.Load() || e.rt == nil {
		return shard.ReplicatedStage{}, ErrEngineClosed
	}
	if e.rt.Installing() {
		return shard.ReplicatedStage{}, ErrFenced
	}
	if err := e.rt.UnhealthyError(); err != nil {
		return shard.ReplicatedStage{}, err
	}
	if len(recs) > 0 {
		seenReset := false
		for i := range recs {
			rec := &recs[i]
			if rec.ShardID != e.shardID {
				continue
			}
			if seenReset {
				return shard.ReplicatedStage{}, fmt.Errorf("%w: trailing record after shard reset at lsn %d", wal.ErrInvalidRecord, rec.LSN)
			}
			switch rec.Type {
			case wal.RecShardReset:
				seenReset = true
			case wal.RecShardTruncate, wal.RecTermBarrier, wal.RecRunOp:
			case 0:
				return shard.ReplicatedStage{}, fmt.Errorf("%w: zero record type at lsn %d", wal.ErrInvalidRecord, rec.LSN)
			default:
				return shard.ReplicatedStage{}, fmt.Errorf("%w: record type %s is not a Run shard record at lsn %d", wal.ErrInvalidRecord, rec.Type, rec.LSN)
			}
		}
	}
	st, err := e.rt.StageReplicated(recs)
	if err != nil {
		return shard.ReplicatedStage{}, mapRunShardErr(err)
	}
	return st, nil
}

// WaitReplicatedDurable awaits WAL fsync durability for stage without holding
// Runtime.applyMu.
func (e *Engine) WaitReplicatedDurable(stage shard.ReplicatedStage) error {
	if e.rt == nil {
		return ErrEngineClosed
	}
	return mapRunShardErr(e.rt.WaitReplicatedDurable(stage))
}

// CompleteReplicatedWithCommit finalizes runtime watermarks after
// WaitReplicatedDurable succeeds and advances commit/apply up to
// min(leaderCommittedLSN, DurableLSN) under stage's generation/role guard.
func (e *Engine) CompleteReplicatedWithCommit(stage shard.ReplicatedStage, leaderCommittedLSN uint64) error {
	if e.closed.Load() || e.rt == nil {
		return ErrEngineClosed
	}
	if e.rt.Installing() {
		return ErrFenced
	}
	if err := e.rt.UnhealthyError(); err != nil {
		return err
	}
	if err := e.rt.CompleteReplicatedWithCommit(stage, leaderCommittedLSN); err != nil {
		return mapRunShardErr(err)
	}
	if leaderCommittedLSN > 0 {
		target := min(leaderCommittedLSN, e.rt.CommittedLSN())
		if e.rt.AppliedLSN() < target {
			_, _, err := e.rt.StepApplyUpTo(context.Background(), target)
			if err != nil {
				if shard.ClassifyEngineOp(e.adapter, err) == shard.ClassTransient {
					e.rt.WakeApplier()
					return nil
				}
				return mapRunShardErr(err)
			}
		}
	}
	return nil
}

// FlushPendingReplicated applies the committed records in ListStaging to
// in-memory engine state.  records above CommittedLSN stay staged.
func (e *Engine) FlushPendingReplicated() error {
	return e.FlushPendingReplicatedContext(context.Background())
}

// FlushPendingReplicatedContext applies the committed records in ListStaging
// up to the CommittedLSN seen on entry, and stops when ctx is canceled.  it
// never raises CommittedLSN.  a follower that commits its durable tip can
// commit records the leader never committed, and a later truncate to the
// leader commit then fails.
func (e *Engine) FlushPendingReplicatedContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if e.isClosing() || e.rt == nil {
		return ErrEngineClosed
	}
	target := e.rt.CommittedLSN()
	for {
		if err := ctx.Err(); err != nil {
			return context.Cause(ctx)
		}
		if e.isClosing() || e.rt.Closed() {
			return ErrEngineClosed
		}
		if e.rt.Installing() {
			return ErrFenced
		}
		if err := e.rt.UnhealthyError(); err != nil {
			return err
		}
		if e.rt.NeedsCatchup() {
			return ErrNeedCatchup
		}
		need := min(target, e.rt.CommittedLSN())
		if e.rt.AppliedLSN() >= need {
			return nil
		}
		progressed, _, err := e.rt.StepApplyUpTo(ctx, need)
		if err != nil {
			return mapRunShardErr(err)
		}
		if e.rt.AppliedLSN() >= need {
			return nil
		}
		if !progressed {
			if e.isClosing() || e.rt.Closed() {
				return ErrEngineClosed
			}
			// an apply pause or a transient apply failure ends the pass
			// before need.
			if err := e.waitApplyRetry(ctx); err != nil {
				return err
			}
		}
	}
}

// TruncateUnappliedSuffix appends a durable RecShardTruncate(shardID,
// anchorTerm, anchorLSN, anchorHash) to the local WAL and drops uncommitted
// staged records above anchorLSN. Returns ErrSuffixAlreadyApplied when
// anchorLSN < AppliedLSN() so the caller falls back to TruncateWAL +
// RebuildFromWAL.
func (e *Engine) TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash uint64) error {
	if e.closed.Load() || e.rt == nil {
		return ErrEngineClosed
	}
	return mapRunShardErr(e.rt.Truncate(anchorTerm, anchorLSN, anchorHash))
}

// TruncateWAL durably appends a RecShardTruncate record discarding WAL records
// above targetLSN while preserving records <= targetLSN. Callers rolling back
// uncommitted hot-slab state invoke TruncateWAL first and
// RebuildFromWAL(targetLSN) second.
func (e *Engine) TruncateWAL(targetTerm, targetLSN, targetHash uint64) error {
	if e.closed.Load() || e.rt == nil {
		return ErrEngineClosed
	}
	return mapRunShardErr(e.rt.TruncateWAL(targetTerm, targetLSN, targetHash))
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
	case wal.RecRunOp:
		if len(rec.Payload) < 1 {
			return decodedWALRecord{}, fmt.Errorf("%w: empty run WAL payload at lsn %d", wal.ErrInvalidRecord, rec.LSN)
		}
		subOp := rec.Payload[0]
		d.subOp = subOp
		switch subOp {
		case runWALOpCreate:
			dec, err := decodeWALCreateRun(rec.Payload)
			if err != nil {
				return decodedWALRecord{}, err
			}
			d.runID = dec.Req.ID
			d.hasRun = true
			d.payload = &dec
			return d, nil
		case runWALOpSaveStep:
			dec, err := decodeWALSaveStep(rec.Payload)
			if err != nil {
				return decodedWALRecord{}, err
			}
			d.runID = dec.ID
			d.hasRun = true
			d.payload = &dec
			return d, nil
		case runWALOpSavePending:
			dec, err := decodeWALSavePending(rec.Payload)
			if err != nil {
				return decodedWALRecord{}, err
			}
			d.runID = dec.ID
			d.hasRun = true
			d.payload = &dec
			return d, nil
		case runWALOpUpdateMeta:
			dec, err := decodeWALUpdateMeta(rec.Payload)
			if err != nil {
				return decodedWALRecord{}, err
			}
			d.runID = dec.ID
			d.hasRun = true
			d.payload = &dec
			return d, nil
		case runWALOpIncrementMetaSize:
			dec, err := decodeWALIncrementMetaSize(rec.Payload)
			if err != nil {
				return decodedWALRecord{}, err
			}
			d.runID = dec.ID
			d.hasRun = true
			d.payload = &dec
			return d, nil
		case runWALOpDeleteRun:
			dec, err := decodeWALDeleteRun(rec.Payload)
			if err != nil {
				return decodedWALRecord{}, err
			}
			d.runID = dec.ID
			d.hasRun = true
			d.payload = &dec
			return d, nil
		case runWALOpDeferOp:
			dec, err := decodeWALSubRecordOp(rec.Payload)
			if err != nil {
				return decodedWALRecord{}, err
			}
			d.runID = dec.ID
			d.hasRun = true
			d.payload = &dec
			return d, nil
		case runWALOpInboxOp:
			dec, err := decodeWALMailboxOp(rec.Payload)
			if err != nil {
				return decodedWALRecord{}, err
			}
			d.runID = dec.ID
			d.hasRun = true
			d.payload = &dec
			return d, nil
		case runWALOpMigrateRun:
			dec, err := decodeWALMigrateRun(rec.Payload)
			if err != nil {
				return decodedWALRecord{}, err
			}
			d.runID = dec.Req.ID
			d.hasRun = true
			d.payload = &dec
			return d, nil
		default:
			return decodedWALRecord{}, fmt.Errorf("%w: unknown run WAL sub-opcode %d at lsn %d", wal.ErrInvalidRecord, subOp, rec.LSN)
		}
	default:
		// a Run shard that accepts a record it cannot apply still advances its
		// LSN and replays the record after a restart.
		return decodedWALRecord{}, fmt.Errorf("%w: record type %s is not a Run shard record at lsn %d", wal.ErrInvalidRecord, rec.Type, rec.LSN)
	}
}

// applyWALRecord decodes and applies a single WAL record to in-memory engine
// state using an explicit stack-allocated replayCtx passed through ctx (never
// mutating shared replay fields on Engine). Used by RebuildFromWAL.
func (e *Engine) applyWALRecord(
	baseCtx context.Context,
	rec wal.Record,
	coldFlushedLSN map[ulid.ULID]uint64,
	skipTombFlush bool,
	lifecycleLocked bool,
) error {
	if rec.ShardID != e.shardID {
		return nil
	}
	if rec.Type == wal.RecShardReset {
		e.SetTerm(rec.Term)
		return nil
	}
	d, err := decodeWALRecord(rec)
	if err != nil {
		return err
	}
	return e.applyDecodedWALRecord(baseCtx, &d, coldFlushedLSN, skipTombFlush, lifecycleLocked)
}

// maxApplyOOMRetries caps consecutive zero-progress ErrOutOfMemory failures on
// the same replicated WAL LSN before follower apply fails closed and escalates
// to NeedsCatchup instead of spinning indefinitely. Escalation additionally
// requires minApplyOOMEscalationWindow of monotonic elapsed time with empty
// spills and zero in-flight cold flushes so normal cold Fdatasync latency never
// triggers a spurious snapshot catchup.
const (
	maxApplyOOMRetries          int32 = 4
	minApplyOOMEscalationWindow       = time.Second
)

func (e *Engine) resetApplyOOM() {
	e.applyOOMLSN.Store(0)
	e.applyOOMCount.Store(0)
	e.applyOOMStartNS.Store(0)
	e.applyOOMNeedSpill.Store(false)
	e.applyOOMSpillEmpty.Store(false)
}

func (e *Engine) recordApplyOOM(lsn uint64) (int32, time.Duration) {
	nowNS := int64(e.clock.MonoNow())
	if nowNS < 0 {
		nowNS = 0
	}
	if e.applyOOMLSN.Swap(lsn) != lsn {
		// Store nowNS+1 so 0 remains the unset sentinel even when SimClock starts at MonoNow()==0.
		e.applyOOMStartNS.Store(nowNS + 1)
		e.applyOOMCount.Store(1)
		return 1, 0
	}
	startTok := e.applyOOMStartNS.Load()
	if startTok == 0 {
		if e.applyOOMStartNS.CompareAndSwap(0, nowNS+1) {
			startTok = nowNS + 1
		} else {
			startTok = e.applyOOMStartNS.Load()
		}
	}
	attempts := e.applyOOMCount.Add(1)
	if startTok == 0 {
		return attempts, 0
	}
	elapsed := time.Duration(nowNS - (startTok - 1))
	if elapsed < 0 {
		elapsed = 0
	}
	return attempts, elapsed
}

func (e *Engine) applyDecodedWALRecord(
	baseCtx context.Context,
	d *decodedWALRecord,
	coldFlushedLSN map[ulid.ULID]uint64,
	skipTombFlush bool,
	lifecycleLocked bool,
) error {
	err := e.applyDecodedWALRecordInner(baseCtx, d, coldFlushedLSN, skipTombFlush, lifecycleLocked)
	if err == nil {
		if e.applyOOMLSN.Load() != 0 || e.applyOOMNeedSpill.Load() || e.applyOOMSpillEmpty.Load() {
			e.resetApplyOOM()
		}
		return nil
	}
	if errors.Is(err, ErrOutOfMemory) && !lifecycleLocked && !e.inWALRecovery.Load() && d.rec.LSN > 0 {
		// Never escalate while acting as primary / during promotion catch-up,
		// or while any cold flush is actively in flight (e.g. cold Fdatasync).
		if e.rt == nil || !e.rt.ReplicaOnly() || e.inFlightColdFlushes.Load() > 0 {
			e.resetApplyOOM()
			return err
		}
		if e.cold != nil {
			// Only count a strike on the post-spill retry after SpillForHeadroom
			// ran FlushForPressure and found 0 runs to flush with 0 in-flight
			// cold flushes.
			if !e.applyOOMSpillEmpty.Swap(false) {
				e.applyOOMNeedSpill.Store(true)
				return err
			}
			if e.inFlightColdFlushes.Load() > 0 {
				e.resetApplyOOM()
				return err
			}
		}
		attempts, elapsed := e.recordApplyOOM(d.rec.LSN)
		if attempts >= maxApplyOOMRetries && elapsed >= minApplyOOMEscalationWindow {
			return shard.WrapClass(
				shard.ClassFatalStorage,
				fmt.Errorf("engine: unrecoverable slab OOM applying lsn %d after %d empty-spill attempts over %s: %w: %w",
					d.rec.LSN, attempts, elapsed, ErrOutOfMemory, shard.ErrNeedsCatchup),
			)
		}
	}
	return err
}

func (e *Engine) applyDecodedWALRecordInner(
	baseCtx context.Context,
	d *decodedWALRecord,
	coldFlushedLSN map[ulid.ULID]uint64,
	skipTombFlush bool,
	lifecycleLocked bool,
) error {
	rec := d.rec
	if rec.ShardID != e.shardID {
		return nil
	}
	if rec.Type == wal.RecShardReset {
		e.SetTerm(rec.Term)
		return nil
	}
	if rec.Term > e.Term() {
		e.SetTerm(rec.Term)
	}

	switch rec.Type {
	case wal.RecTermBarrier:
		tb := d.payload.(wal.TermBarrierPayload)
		if tb.Term > e.Term() {
			e.SetTerm(tb.Term)
		}
		return nil

	case wal.RecShardTruncate:
		return nil

	case wal.RecRunOp:
		switch d.subOp {
		case runWALOpCreate:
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
				nowMS:           dec.NowMS,
				lsn:             rec.LSN,
				gen:             dec.Generation,
				idemExpMS:       expiresAtMS,
				skipTombFlush:   skipTombFlush,
				lifecycleLocked: lifecycleLocked,
			}
			_, err := e.CreateRecord(withReplayCtx(baseCtx, &rc), dec.Req)
			if err != nil && !errors.Is(err, record.ErrAlreadyExists) && !errors.Is(err, record.ErrTombstoned) {
				return err
			}
			return nil

		case runWALOpSaveStep:
			dec := d.payload.(*decodedWALSaveStep)
			if coldFlushedLSN != nil {
				if fLSN, ok := coldFlushedLSN[dec.ID]; ok && rec.LSN <= fLSN {
					return nil
				}
			}
			rc := replayCtx{nowMS: dec.NowMS, lsn: rec.LSN, skipTombFlush: skipTombFlush, lifecycleLocked: lifecycleLocked}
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

		case runWALOpSavePending:
			dec := d.payload.(*decodedWALSavePending)
			if coldFlushedLSN != nil {
				if fLSN, ok := coldFlushedLSN[dec.ID]; ok && rec.LSN <= fLSN {
					return nil
				}
			}
			rc := replayCtx{nowMS: dec.NowMS, lsn: rec.LSN, skipTombFlush: skipTombFlush, lifecycleLocked: lifecycleLocked}
			err := e.SetPending(withReplayCtx(baseCtx, &rc), dec.ID, dec.Pending)
			if err != nil && !errors.Is(err, record.ErrNotFound) {
				return err
			}
			return nil

		case runWALOpUpdateMeta:
			dec := d.payload.(*decodedWALUpdateMeta)
			if coldFlushedLSN != nil {
				if fLSN, ok := coldFlushedLSN[dec.ID]; ok && rec.LSN <= fLSN {
					return nil
				}
			}
			rc := replayCtx{nowMS: dec.NowMS, lsn: rec.LSN, skipTombFlush: skipTombFlush, lifecycleLocked: lifecycleLocked}
			err := e.UpdateRecordMeta(withReplayCtx(baseCtx, &rc), dec.ID, dec.Patch)
			if err != nil && !errors.Is(err, record.ErrNotFound) {
				return err
			}
			return nil

		case runWALOpIncrementMetaSize:
			dec := d.payload.(*decodedWALIncrementMetaSize)
			if coldFlushedLSN != nil {
				if fLSN, ok := coldFlushedLSN[dec.ID]; ok && rec.LSN <= fLSN {
					return nil
				}
			}
			rc := replayCtx{nowMS: dec.NowMS, lsn: rec.LSN, skipTombFlush: skipTombFlush, lifecycleLocked: lifecycleLocked}
			err := e.IncrementMetaSize(withReplayCtx(baseCtx, &rc), dec.ID, dec.Delta)
			if err != nil && !errors.Is(err, record.ErrNotFound) {
				return err
			}
			return nil

		case runWALOpDeleteRun:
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
			if !lifecycleLocked {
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
			if !lifecycleLocked {
				e.lifecycleMu.RUnlock(uint32(e.index.SprigFor(dec.ID)))
			}
			if alreadyAbsentOrTomb {
				return nil
			}
			rc := replayCtx{
				nowMS:           dec.NowMS,
				lsn:             rec.LSN,
				gen:             dec.Generation,
				skipTombFlush:   skipTombFlush,
				lifecycleLocked: lifecycleLocked,
			}
			return e.DeleteRecord(withReplayCtx(baseCtx, &rc), record.DeleteRecordReq{
				ID:         dec.ID,
				SkipOutbox: dec.SkipOutbox,
			})

		case runWALOpDeferOp:
			dec := d.payload.(*decodedWALSubRecordOp)
			if coldFlushedLSN != nil {
				if fLSN, ok := coldFlushedLSN[dec.ID]; ok && rec.LSN <= fLSN {
					return nil
				}
			}
			rc := replayCtx{nowMS: dec.NowMS, lsn: rec.LSN, skipTombFlush: skipTombFlush, lifecycleLocked: lifecycleLocked}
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

		case runWALOpInboxOp:
			dec := d.payload.(*decodedWALMailboxOp)
			if coldFlushedLSN != nil {
				if fLSN, ok := coldFlushedLSN[dec.ID]; ok && rec.LSN <= fLSN {
					return nil
				}
			}
			rc := replayCtx{nowMS: dec.NowMS, lsn: rec.LSN, skipTombFlush: skipTombFlush, lifecycleLocked: lifecycleLocked}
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

		case runWALOpMigrateRun:
			dec := d.payload.(*decodedWALMigrateRun)
			runID := dec.Req.ID
			if coldFlushedLSN != nil {
				if fLSN, ok := coldFlushedLSN[runID]; ok && rec.LSN <= fLSN {
					return nil
				}
			}
			rc := replayCtx{
				nowMS:           dec.NowMS,
				lsn:             rec.LSN,
				gen:             dec.Generation,
				skipTombFlush:   skipTombFlush,
				lifecycleLocked: lifecycleLocked,
			}
			return e.migrateInternal(withReplayCtx(baseCtx, &rc), dec.Req, dec.Idem)

		default:
			return fmt.Errorf("%w: unknown run WAL sub-opcode %d at lsn %d", wal.ErrInvalidRecord, d.subOp, rec.LSN)
		}

	default:
		return fmt.Errorf("%w: record type %s is not a Run shard record at lsn %d", wal.ErrInvalidRecord, rec.Type, rec.LSN)
	}
}

// --- Catchup Snapshot, Raw Transfer, Deposition Reset, and Drain Hooks ---

// CatchupSnapshot contains pinned cold block files for raw catchup transfer.
// Always call Unpin() when transfer completes or aborts.
var runSnapCRC32Table = crc32.MakeTable(crc32.Castagnoli)

type runSnapshotPin struct {
	pinID     uint64
	snapLSN   uint64
	files     map[string]cold.BlockFileInfo
	checksums map[string]uint32
	cut       []byte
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
	// Cut is the run.cut file for the pinned blocks.  a follower rejects the
	// blocks without it.
	Cut []byte
	// CutChecksum is the Castagnoli CRC32C of Cut.
	CutChecksum uint32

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
	if err := e.UnhealthyError(); err != nil {
		return err
	}
	if e.cold == nil {
		return ErrColdNotConfigured
	}
	if snapLSN == 0 {
		return nil
	}

	// Ensure all writes and deletes <= snapLSN are quorum-committed and applied
	// before flushing dirty state and sealing the snapshot.
	if e.isCommitTracking() && e.CommittedLSN() < snapLSN {
		if err := e.waitCommittedLSN(ctx, snapLSN); err != nil {
			return err
		}
	}
	if e.rt != nil && !e.persistencePaused() && e.rt.AppliedLSN() < min(snapLSN, e.rt.CommittedLSN()) {
		if err := e.rt.DrainApply(ctx); err != nil && !errors.Is(err, shard.ErrFenced) {
			return mapRunShardErr(err)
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
	if e.hasWAL() {
		if err := e.rt.FlushWAL(); err != nil {
			return mapRunShardErr(err)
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
		trackCommit := e.isCommitTracking()
		committed := e.CommittedLSN()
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
				committedNow := e.CommittedLSN()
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
	// wal.ckpt before flushing tombstones and sealing the active cold block.
	if e.hasWAL() && e.shardDurableLSN() < snapLSN {
		if err := e.rt.FlushWAL(); err != nil {
			return mapRunShardErr(err)
		}
	}
	if e.hasWAL() && e.isCommitTracking() {
		commitPoint := min(e.CommittedLSN(), e.shardDurableLSN())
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
		e.recordEngineOpError(err)
		return err
	}
	if maxTombLSN := e.clearFlushedColdDeletes(flushed); maxTombLSN > 0 {
		advanceAtomicMax(&e.coldMaxFlushedLSN, maxTombLSN)
	}
	if err := e.cold.SealActiveBlockUpTo(snapLSN); err != nil {
		e.recordEngineOpError(err)
		return err
	}
	return nil
}

// PinCatchupSnapshot pins a snapshot at snapLSN 0.  it contains no cold blocks.
func (e *Engine) PinCatchupSnapshot() (*CatchupSnapshot, error) {
	return e.PinCatchupSnapshotUpTo(0)
}

// PinCatchupSnapshotUpTo flushes eligible pending cold tombstones up to snapLSN,
// seals the active cold block, computes per-file CRC32C checksums, pins all
// live cold block files under a unique monotonic pinID, and returns a
// CatchupSnapshot handle for raw catchup transfer.  at snapLSN 0 it pins no
// cold blocks, and the follower replays every record from the WAL.
func (e *Engine) PinCatchupSnapshotUpTo(snapLSN uint64) (*CatchupSnapshot, error) {
	if e.closed.Load() || e.rt == nil {
		return nil, ErrEngineClosed
	}
	if err := e.UnhealthyError(); err != nil {
		return nil, err
	}
	if e.isWipingOrInstalling() {
		return nil, ErrFenced
	}
	if snapLSN > 0 && e.isCommitTracking() && e.CommittedLSN() < snapLSN {
		return nil, ErrFenced
	}

	// Pin the WAL at snapLSN+1 (even when snapLSN == 0, pinning LSN 1) BEFORE
	// acquiring lifecycleMu and BEFORE SnapshotBlocksUpTo / disk CRC32C reads
	// so ReclaimWAL cannot advance wal.ckpt past snapLSN+1 while cold blocks
	// are pinned and checksummed (keeping Band 1/3 ordering strictly acyclic).
	pinLSN := snapLSN + 1
	if snapLSN == math.MaxUint64 {
		pinLSN = math.MaxUint64
	}
	unpinWAL := e.rt.PinWAL(pinLSN)

	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		if unpinWAL != nil {
			unpinWAL()
		}
		return nil, ErrEngineClosed
	}
	if err := e.UnhealthyError(); err != nil {
		if unpinWAL != nil {
			unpinWAL()
		}
		return nil, err
	}
	if e.isWipingOrInstalling() {
		if unpinWAL != nil {
			unpinWAL()
		}
		return nil, ErrFenced
	}
	if snapLSN > 0 && e.isCommitTracking() && e.CommittedLSN() < snapLSN {
		if unpinWAL != nil {
			unpinWAL()
		}
		return nil, ErrFenced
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
	// the state at snapLSN 0 is empty.  a block flushed after the caller chose
	// snapLSN 0 contains runs above it, and the follower rejects the install.
	if e.cold != nil && snapLSN > 0 {
		blocks, unpinCold, err = e.cold.SnapshotBlocksUpTo(snapLSN)
		if err != nil {
			e.recordEngineOpError(err)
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
			var (
				crcVal uint32
				crcErr error
				hit    bool
			)
			if b.Immutable {
				crcVal, hit = e.cold.CachedBlockCRC(b.BlockID, b.BlockEpoch64, b.Size)
			}
			if !hit {
				crcVal, crcErr = e.computeColdBlockCRC32C(b.Filename, b.Size, crcBuf[:])
				if crcErr != nil {
					if unpinCold != nil {
						unpinCold()
					}
					return nil, fmt.Errorf("engine: checksum pinned cold block %q: %w", b.Filename, crcErr)
				}
				if b.Immutable {
					e.cold.SetCachedBlockCRC(b.BlockID, b.BlockEpoch64, b.Size, crcVal)
				}
			}
			checksums[b.Filename] = crcVal
			fileMap[b.Filename] = b
		}
	}

	// the block set is fixed under the cold write lock before this read, and
	// each run write raises coldFlushIntentLSN before it takes that lock.  so
	// the bound is at or above the flushed LSN of every run in the blocks.
	var maxFlushed uint64
	if snapLSN > 0 {
		maxFlushed = max(e.coldFlushIntentLSN.Load(), e.coldMaxFlushedLSN.Load())
	}
	cut := encodeRunSnapshotCut(runSnapshotCut{
		ShardID:       e.shardID,
		SnapLSN:       snapLSN,
		MaxFlushedLSN: maxFlushed,
		BlockCount:    uint32(len(blocks)),
	})
	cutChecksum := crc32.Checksum(cut, runSnapCRC32Table)

	e.snapPinMu.Lock()
	pin.files = fileMap
	pin.checksums = checksums
	pin.cut = cut
	pin.unpinCold = unpinCold
	pin.pending = false
	committed = true
	e.snapPinMu.Unlock()

	return &CatchupSnapshot{
		PinID:       pinID,
		ColdBlocks:  blocks,
		Checksums:   checksums,
		Cut:         cut,
		CutChecksum: cutChecksum,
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
			e.recordReadError(err)
			return 0, err
		}
		if n == 0 {
			break
		}
	}
	if off != size {
		shortErr := fmt.Errorf("%w: short read checksumming cold block %q (%d/%d bytes)", cold.ErrCorruptData, filename, off, size)
		e.recordReadError(shortErr)
		return 0, shortErr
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
	n, err := e.cold.ReadBlockChunk(filename, off, buf[:want])
	if err != nil && !errors.Is(err, io.EOF) {
		e.recordReadError(err)
	}
	return n, err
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

// RemoveInstallMarker durably removes the install.inprogress marker from fs.
func RemoveInstallMarker(fs sys.FileStore) error {
	return installmarker.Remove(fs)
}

// WipeColdAndAuxForInstall fences the shard, writes a durable crash marker
// ("install.inprogress"), and deletes all local cold block files via
// shard.Runtime.WipeForInstall.
func (e *Engine) WipeColdAndAuxForInstall() error {
	if e.closed.Load() || e.rt == nil {
		return ErrEngineClosed
	}
	return mapRunShardErr(e.rt.WipeForInstall())
}

// AbortSnapshotInstall cleans up a failed or aborted catchup snapshot
// installation while preserving install.inprogress, NeedsCatchup, and any
// latched health error.
func (e *Engine) AbortSnapshotInstall() {
	if e.rt == nil {
		return
	}
	_ = e.rt.AbortSnapshotInstall()
}

// errRunInstallNotActive tells that a cold block chunk arrived when no snapshot
// install is in progress.
var errRunInstallNotActive = errors.New("engine: run snapshot install is not active")

// checkInstallChunkWrite lets cold block chunks in only during a snapshot
// install.  a latched cold read error does not stop them, because only a
// completed install clears that error.  a halted WAL stops them, because the
// install cannot write its reset record to the WAL.
func (e *Engine) checkInstallChunkWrite() error {
	if e.rt == nil || !e.rt.Installing() {
		return errRunInstallNotActive
	}
	if e.rt.WALHalted() {
		if err := e.rt.WALHaltErr(); err != nil {
			return fmt.Errorf("%w: %w", shard.ErrWALHalted, err)
		}
		return shard.ErrWALHalted
	}
	return nil
}

// WriteColdBlockChunk writes a raw chunk of a cold block file during snapshot
// installation.
func (e *Engine) WriteColdBlockChunk(filename string, off int64, data []byte) error {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if err := e.checkInstallChunkWrite(); err != nil {
		return err
	}
	if e.cold == nil {
		return ErrColdNotConfigured
	}
	return e.cold.WriteBlockFileForInstall(filename, off, data)
}

// FinalizeColdBlock durably Fdatasyncs a transferred cold block file without
// verifying a caller-supplied checksum (legacy internal test helper).
func (e *Engine) FinalizeColdBlock(filename string) error {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if err := e.checkInstallChunkWrite(); err != nil {
		return err
	}
	if e.cold == nil {
		return ErrColdNotConfigured
	}
	return e.cold.FinalizeBlockFileForInstall(filename)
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
	if err := e.checkInstallChunkWrite(); err != nil {
		return err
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
	return e.cold.FinalizeBlockFileForInstall(filename)
}

// resetInMemoryStateAllLocked replaces the off-heap slab allocator and resets
// the RunIndex in-place to its initial capacity floor while resetting transient
// maps.  the caller locks all stripes of e.lifecycleMu.
func (e *Engine) resetInMemoryStateAllLocked() error {
	alloc, err := NewSlabAllocatorWithConfig(SlabConfig{
		ArenaBytes:       e.initCfg.arenaBytes,
		PoisonOnFree:     e.initCfg.poisonOnFree,
		MaxOverflowBytes: e.initCfg.maxOverflowBytes,
	})
	if err != nil {
		return err
	}
	if e.hasMaxActiveArenaBytes.Load() {
		alloc.SetMaxActiveBytes(e.maxActiveArenaBytes.Load())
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
		if e.cold != nil || e.hasWAL() {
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
	if e.highWaterMark > 0 {
		e.pressureThresholdBytes.Store(int64(float64(alloc.MaxActiveBytes()) * e.highWaterMark))
	}

	e.tombMu.Lock()
	e.unpersistedColdDeletes = make(map[ulid.ULID][]unpersistedColdDelete)
	e.coldDeletesAwaitingCommit = nil
	e.tombMu.Unlock()

	e.recentDelMu.Lock()
	e.recentDeletes.reset()
	e.recentDelMu.Unlock()

	e.catchupColdFlushedLSN = nil
	e.catchupColdMaxFlushedLSN = 0
	e.resetApplyOOM()

	if oldAlloc != nil {
		_ = oldAlloc.Close()
	}
	return nil
}

// verifyColdSnapshotCutLocked checks the installed cold blocks after they are
// opened and before RecShardReset is appended or the install marker is removed.
// it rejects a zero prefix hash, damaged or unsealed blocks, data under snap
// LSN 0, and live runs without a flushed LSN.  blocks can contain runs flushed
// above snapLSN, so it compares the blocks with run.cut and not with snapLSN.
// without run.cut, blocks from a different or later cut install and replay
// skips or applies records twice.
func (e *Engine) verifyColdSnapshotCutLocked(snapLSN, prefixHash uint64, opened *runOpenedSnapshot) error {
	stats := opened.coldStats
	if snapLSN > 0 && prefixHash == 0 {
		return fmt.Errorf("engine: shard %d snapshot reset at lsn %d missing PrefixHash: %w",
			e.shardID, snapLSN, wal.ErrPrefixHashMismatch)
	}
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
	if e.cold != nil {
		if opened.cutErr != nil {
			return fmt.Errorf("engine: installed cold snapshot at snap lsn %d has no valid %s: %w: %w",
				snapLSN, runCutFileName, cold.ErrCorruptData, opened.cutErr)
		}
		cut := opened.cut
		if cut.ShardID != e.shardID {
			return fmt.Errorf("engine: %s is for shard %d, not shard %d: %w", runCutFileName, cut.ShardID, e.shardID, cold.ErrCorruptData)
		}
		if cut.SnapLSN != snapLSN {
			return fmt.Errorf("engine: %s snap lsn %d != manifest snap lsn %d: %w", runCutFileName, cut.SnapLSN, snapLSN, cold.ErrCorruptData)
		}
		if flsn := e.coldMaxFlushedLSN.Load(); flsn > cut.MaxFlushedLSN {
			return fmt.Errorf("engine: installed cold snapshot flushed lsn %d > %s max flushed lsn %d: %w",
				flsn, runCutFileName, cut.MaxFlushedLSN, cold.ErrCorruptData)
		}
		if uint64(opened.blockFiles) != uint64(cut.BlockCount) {
			return fmt.Errorf("engine: installed cold snapshot has %d block file(s), %s has %d: %w",
				opened.blockFiles, runCutFileName, cut.BlockCount, cold.ErrCorruptData)
		}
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
	if e.hasWAL() && stats.LiveRunsCount > 0 && e.coldMaxFlushedLSN.Load() == 0 {
		return fmt.Errorf("engine: installed cold snapshot at snap lsn %d has %d live runs with missing flushed LSN metadata: %w",
			snapLSN, stats.LiveRunsCount, cold.ErrCorruptData)
	}
	return nil
}

// ResetFromColdSnapshot reloads cold blocks, verifies the snapshot cut and
// prefix hash strictly before appending RecShardReset or removing
// install.inprogress, resets watermarks, and clears NeedsCatchup and
// engine-local health latches only on install complete (canonical N13 order).
func (e *Engine) ResetFromColdSnapshot(term, snapLSN, prefixHash uint64) error {
	if e.closed.Load() || e.rt == nil {
		return ErrEngineClosed
	}
	err := e.rt.ResetFromSnapshot(context.Background(), term, snapLSN, prefixHash)
	if err != nil && e.adapter != nil {
		e.adapter.OnInstallRollback()
	}
	return mapRunShardErr(err)
}

// RebuildFromWAL clears in-memory hot state, reloads cold blocks from disk,
// and replays this shard's WAL records strictly up to maxLSN via
// shard.Runtime.RebuildFromWAL.
func (e *Engine) RebuildFromWAL(maxLSN uint64) error {
	if e.closed.Load() || e.rt == nil {
		return ErrEngineClosed
	}
	err := e.rt.RebuildFromWAL(context.Background(), maxLSN, func(recs []wal.Record, targetLSN uint64) error {
		return e.replayRebuildRecords(recs, targetLSN, true, maxLSN)
	})
	return mapRunShardErr(err)
}

// RebuildFromWALAll clears in-memory hot state, reloads cold blocks from disk,
// and replays all retained WAL records for this shard without an upper LSN cap.
func (e *Engine) RebuildFromWALAll() error {
	if e.closed.Load() || e.rt == nil {
		return ErrEngineClosed
	}
	err := e.rt.RebuildFromWALAll(context.Background(), func(recs []wal.Record, targetLSN uint64) error {
		return e.replayRebuildRecords(recs, targetLSN, false, 0)
	})
	return mapRunShardErr(err)
}

func (e *Engine) replayRebuildRecords(recs []wal.Record, targetLSN uint64, bounded bool, maxLSN uint64) error {
	e.lifecycleMu.LockAll()
	defer e.lifecycleMu.UnlockAll()
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if err := e.resetInMemoryStateAllLocked(); err != nil {
		return fmt.Errorf("engine: reset in-memory state: %w", err)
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
				e.log().Error("statestore: local data ahead of the WAL is deleted at the next restart or catchup",
					"cause", "truncate", "fork", true,
					"shard_id", e.shardID, "snapshot_lsn", coldRecoveredMaxLSN, "wal_durable_lsn", e.shardDurableLSN())
				return fmt.Errorf("%w: recovered cold lsn %d exceeds rollback lsn %d", shard.ErrNeedsCatchup, coldRecoveredMaxLSN, maxLSN)
			}
		}
	}

	e.replayActive.Add(1)
	defer e.replayActive.Add(-1)
	e.inWALRecovery.Store(true)
	defer e.inWALRecovery.Store(false)

	ctx := context.Background()
	for i := range recs {
		if err := e.applyWALRecord(ctx, recs[i], coldFlushedLSN, true, true); err != nil {
			return fmt.Errorf("engine: replay wal during rebuild: %w", err)
		}
	}
	e.retainCatchupColdDedup(targetLSN, coldFlushedLSN)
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
	if err := e.UnhealthyError(); err != nil {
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
		if err := e.UnhealthyError(); err != nil {
			return err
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
	if e.hasWAL() {
		if err := e.rt.FlushWAL(); err != nil {
			return 0, mapRunShardErr(err)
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
	if err := e.checkReadEntry(); err != nil {
		return record.RecordSections{}, err
	}
	sim.BuggifyYield("record.read.before_lifecycle_rlock")
	hint := uint32(e.index.SprigFor(id))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if err := e.checkReadEntry(); err != nil {
		return record.RecordSections{}, err
	}

	for {
		if err := e.checkReadEntry(); err != nil {
			return record.RecordSections{}, err
		}
		sp, bi, ok := e.index.tryRLockSprig(id)
		if !ok {
			return record.RecordSections{}, ErrEngineClosed
		}
		slot, ent, found := sp.findLocked(bi, id)
		if waited, err := e.waitSlotCommitted(ctx, hint, sp, slot, found, id); err != nil {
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
	e.resetApplyOOM()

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

	e.applyBatchBaseLSN.Store(e.AppliedLSN())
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
	for e.snapshotPauseWrites.Load() > 0 && !e.closed.Load() && !e.isFenced() && (ctx == nil || ctx.Err() == nil) {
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
	if e.isFenced() {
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
	if err != nil {
		e.recordReadError(err)
	}
	return run, err
}

func (e *Engine) coldReadMetadata(loc cold.ColdLoc) (*cold.ColdMeta, error) {
	start := e.clock.MonoNow()
	meta, err := e.cold.ReadMetadata(loc)
	e.recordDurationUS(&e.coldReadLatency, start)
	if err != nil {
		e.recordReadError(err)
	}
	return meta, err
}

func (e *Engine) coldReadStepsWithIDs(loc cold.ColdLoc, stepIDs []string) ([]cold.ColdStep, error) {
	start := e.clock.MonoNow()
	steps, err := e.cold.ReadStepsWithIDs(loc, stepIDs)
	e.recordDurationUS(&e.coldReadLatency, start)
	if err != nil {
		e.recordReadError(err)
	}
	return steps, err
}

func (e *Engine) coldReadStack(loc cold.ColdLoc) ([]string, error) {
	start := e.clock.MonoNow()
	stack, err := e.cold.ReadStack(loc)
	e.recordDurationUS(&e.coldReadLatency, start)
	if err != nil {
		e.recordReadError(err)
	}
	return stack, err
}

func (e *Engine) coldReadStepInputs(loc cold.ColdLoc) ([]byte, error) {
	start := e.clock.MonoNow()
	raw, err := e.cold.ReadStepInputs(loc)
	e.recordDurationUS(&e.coldReadLatency, start)
	if err != nil {
		e.recordReadError(err)
	}
	return raw, err
}

func (e *Engine) coldReadDefers(loc cold.ColdLoc) ([]byte, error) {
	start := e.clock.MonoNow()
	raw, err := e.cold.ReadDefers(loc)
	e.recordDurationUS(&e.coldReadLatency, start)
	if err != nil {
		e.recordReadError(err)
	}
	return raw, err
}
