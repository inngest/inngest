package partgroup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/topology"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/wire"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storemetrics"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// RuntimeHooks supplies store-specific callbacks invoked by Runtime lifecycle
// methods. Every hook is invoked strictly with zero Runtime locks held.
type RuntimeHooks struct {
	MapErr                  func(error) error
	OnFence                 func()
	OnSetFenced             func(requestedFenced, nowFenced bool)
	OnUnfencePrimary        func(newTerm uint64)
	OnBeforeUnfenceFollower func(newTerm uint64)
	OnAfterUnfenceFollower  func(newTerm uint64)
	OnSetTerm               func(term uint64)
	OnRebuild               func(maxLSN uint64)
	OnReclaimPreflight      func()
	OnCommitPersisted       func(persistedLSN uint64)
}

// RuntimeOpenConfig configures OpenRuntime for a partitioned shard group
// (KVGroup, QueueGroup, or future RunGroup).
type RuntimeOpenConfig struct {
	GroupID                       uint32
	Kind                          topology.ShardKind
	LogLabel                      string
	NodeID                        string
	Engine                        shard.Engine
	WAL                           *wal.WAL
	WALCoord                      *wal.NodeWALCoordinator
	Clock                         sys.Clock
	Logger                        *slog.Logger
	DirtySet                      *shard.DirtySet
	StartFenced                   bool
	CommitTracking                bool
	DeferEngineApply              bool
	AlwaysCommitOverlayVisibility bool
	OverlayLimitBytes             int64
	OverlayPressureBytes          int64
	OnOverlayPressure             func()
	ReclaimTimeout                time.Duration
	TraceSink                     shard.TraceSink
	Hooks                         RuntimeHooks
}

// ErrorStats summarizes cumulative apply and flush error counters and last
// error messages tracked by Runtime.
type ErrorStats struct {
	ApplyErrors  uint64
	FlushErrors  uint64
	LastApplyErr string
	LastFlushErr string
}

// Runtime is embedded by multi-partition shard groups (KVGroup, QueueGroup,
// and future RunGroup) to share the shard.Runtime bridge, deferredApplyShard
// implementation, apply/flush error stats, and lifecycle forwarders.
//
// Lock discipline: hookMu and statsMu are strict leaf mutexes and are never
// held across shard.Runtime calls, I/O, or lifecycle hook invocations.
type Runtime struct {
	ApplyNotify

	rt               *shard.Runtime
	rtGroupID        uint32
	rtKind           topology.ShardKind
	rtLogLabel       string
	rtClock          sys.Clock
	rtLogger         *slog.Logger
	rtWAL            *wal.WAL
	hasWALCoord      bool
	rtDeferApply     bool
	rtReclaimTimeout time.Duration
	hooks            RuntimeHooks

	hookMu           sync.Mutex
	repHook          engine.ReplicationHook
	readCommitWaiter engine.ReadCommitWaiter
	beforeApplyHook  atomic.Pointer[func()]
	afterApplyHook   atomic.Pointer[func()]

	statsMu      sync.Mutex
	lastApplyErr error
	applyErrGen  uint64
	applyErrors  atomic.Uint64
	flushErrors  atomic.Uint64
	lastApplyMsg atomic.Pointer[string]
	lastFlushMsg atomic.Pointer[string]
	applyErrWarn storemetrics.WarnLimiter
	flushErrWarn storemetrics.WarnLimiter
}

// OpenRuntime initializes dst and opens its underlying shard.Runtime using the
// standardized multi-partition RecPartitionBatch configuration.
//
// dst.rt is assigned strictly after shard.OpenRuntime returns so recovery
// callbacks observe the exact pre-open nil state expected by group trace hooks.
func OpenRuntime(dst *Runtime, ctx context.Context, cfg RuntimeOpenConfig) error {
	if dst == nil {
		return errors.New("partgroup: OpenRuntime requires non-nil dst")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	clk := cfg.Clock
	if clk == nil {
		clk = sys.NewRealClock()
	}
	w := shard.ResolveWAL(cfg.WAL, cfg.WALCoord)
	logLabel := cfg.LogLabel
	if logLabel == "" {
		logLabel = "partgroup"
	}
	reclaimTimeout := cfg.ReclaimTimeout
	if reclaimTimeout <= 0 {
		reclaimTimeout = DefaultReclaimFlushTimeout
	}

	dst.rtGroupID = cfg.GroupID
	dst.rtKind = cfg.Kind
	dst.rtLogLabel = logLabel
	dst.rtClock = clk
	dst.rtLogger = cfg.Logger
	dst.rtWAL = w
	dst.hasWALCoord = cfg.WALCoord != nil
	dst.rtDeferApply = cfg.DeferEngineApply
	dst.rtReclaimTimeout = reclaimTimeout
	dst.hooks = cfg.Hooks

	var pressureFn func()
	var pressureThreshold int64
	if cfg.DeferEngineApply && cfg.OnOverlayPressure != nil {
		pressureFn = cfg.OnOverlayPressure
		pressureThreshold = cfg.OverlayPressureBytes
	}

	localCommit := shard.LocalCommitPersist
	applyMode := shard.ApplyModeManual
	visMode := shard.VisibilityApplied
	if cfg.AlwaysCommitOverlayVisibility || cfg.DeferEngineApply {
		visMode = shard.VisibilityCommitOverlay
	}
	if cfg.DeferEngineApply {
		localCommit = shard.LocalCommitDeferred
		if w != nil {
			applyMode = shard.ApplyModeExternalPersist
		} else {
			applyMode = shard.ApplyModeBackground
		}
	}

	rt, err := shard.OpenRuntime(ctx, shard.RuntimeConfig{
		ShardID:                   cfg.GroupID,
		RecordType:                wal.RecPartitionBatch,
		VisibilityMode:            visMode,
		ApplyNeedsPersistedCommit: true,
		ApplyMode:                 applyMode,
		Engine:                    cfg.Engine,
		WAL:                       w,
		WALCoord:                  cfg.WALCoord,
		Clock:                     clk,
		Logger:                    cfg.Logger,
		DirtySet:                  cfg.DirtySet,
		StartFenced:               cfg.StartFenced,
		AllowZeroInitialTerm:      true,
		CommitTracking:            cfg.CommitTracking,
		LocalCommitPolicy:         localCommit,
		OnStagingPressure:         pressureFn,
		StagingPressureBytes:      pressureThreshold,
		ReplayDrainBytes:          max(cfg.OverlayLimitBytes/2, 1),
		NodeID:                    cfg.NodeID,
		TraceSink:                 cfg.TraceSink,
		OnRuntimeCreated: func(r *shard.Runtime) {
			r.SetBackgroundApplyProbes(
				func() {
					if hookPtr := dst.beforeApplyHook.Load(); hookPtr != nil && *hookPtr != nil {
						(*hookPtr)()
					}
				},
				func() {
					if hookPtr := dst.afterApplyHook.Load(); hookPtr != nil && *hookPtr != nil {
						(*hookPtr)()
					}
				},
			)
		},
	})
	if err != nil {
		return err
	}
	dst.rt = rt
	if w == nil {
		rt.SetTerm(0)
	} else if st, ok := w.ShardState(cfg.GroupID); !ok || st.LastTerm == 0 {
		rt.SetTerm(0)
	}
	return nil
}

func (r *Runtime) rtLog() *slog.Logger { return defaultLogger(r.rtLogger) }

func (r *Runtime) mapErr(err error) error {
	if err == nil || r.hooks.MapErr == nil {
		return err
	}
	return r.hooks.MapErr(err)
}

func (r *Runtime) mapTruncateErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, shard.ErrFenced) {
		return fmt.Errorf("%w: %w", wire.ErrNotFenced, err)
	}
	if errors.Is(err, wal.ErrTruncateBelowCommitted) {
		return fmt.Errorf("%w: %w", engine.ErrSuffixAlreadyApplied, err)
	}
	return r.mapErr(err)
}

// -----------------------------------------------------------------------------
// Promoted shard.Runtime accessors and lifecycle forwarders
// -----------------------------------------------------------------------------

// Runtime returns the underlying shard.Runtime.
func (r *Runtime) Runtime() *shard.Runtime { return r.rt }

// Watermarks reports the group's replication and WAL watermarks.
func (r *Runtime) Watermarks() shard.Watermarks { return r.rt.Watermarks() }

// ShardID returns the physical replication group ID.
func (r *Runtime) ShardID() uint32 { return r.rtGroupID }

// GroupID returns the physical replication group ID.
func (r *Runtime) GroupID() uint32 { return r.rtGroupID }

// ShardKind returns the ShardKind hosted by this partition group.
func (r *Runtime) ShardKind() topology.ShardKind { return r.rtKind }

// EngineAppliedLSN returns the highest GroupLSN applied to the group engine.
func (r *Runtime) EngineAppliedLSN() uint64 { return r.AppliedGroupLSN.Load() }

// CommittedLSN returns the group's current committed GroupLSN.
func (r *Runtime) CommittedLSN() uint64 {
	if r.rt == nil {
		return 0
	}
	return r.rt.CommittedLSN()
}

// AppliedLSN returns the highest GroupLSN applied by shard.Runtime.
func (r *Runtime) AppliedLSN() uint64 {
	if r.rt == nil {
		return r.AppliedGroupLSN.Load()
	}
	return r.rt.AppliedLSN()
}

// PersistedCommitLSN returns the highest GroupLSN durably persisted to the WAL
// commit metadata for this group.
func (r *Runtime) PersistedCommitLSN() uint64 {
	if r == nil {
		return 0
	}
	return r.persistedCommitLSN.Load()
}

// UnhealthyError returns the fatal latched health error, if any.
func (r *Runtime) UnhealthyError() error { return r.rt.UnhealthyError() }

// LastApplyError returns the latest latched apply error or fatal health error.
func (r *Runtime) LastApplyError() error {
	r.statsMu.Lock()
	err := r.lastApplyErr
	r.statsMu.Unlock()
	if err != nil {
		return err
	}
	return r.rt.UnhealthyError()
}

// HasPendingReclaim reports whether shard.Runtime has a pending WAL reclaim.
func (r *Runtime) HasPendingReclaim() bool { return r.rt.HasPendingReclaim() }

// NeedsCatchup reports whether this replica requires snapshot catchup.
func (r *Runtime) NeedsCatchup() bool {
	if r.rt == nil {
		return false
	}
	return r.rt.NeedsCatchup()
}

// IsFenced reports whether writes are currently fenced on this group.
func (r *Runtime) IsFenced() bool {
	if r.rt == nil {
		return true
	}
	return r.rt.Fenced()
}

// Term returns the current PacificA term.
func (r *Runtime) Term() uint64 { return r.rt.Term() }

// DurableLSN returns the highest WAL-durable GroupLSN for this group.
func (r *Runtime) DurableLSN() uint64 {
	if r.rtWAL == nil {
		return r.rt.DurableLSN()
	}
	if r.rtWAL.PerShardLSN() {
		return r.rtWAL.ShardDurableLSN(r.rtGroupID)
	}
	return r.rtWAL.DurableLSN()
}

// WALState returns the current (term, durableLSN, stagedLSN, prefixHash) tuple.
func (r *Runtime) WALState() (term, durableLSN, stagedLSN, prefixHash uint64) {
	return r.rt.WALState()
}

// EscalateStuckFenced escalates a fenced shard that cannot safely resume without
// catchup.
func (r *Runtime) EscalateStuckFenced() (bool, error) {
	escalated, err := r.rt.EscalateStuckFenced()
	return escalated, r.mapErr(err)
}

func (r *Runtime) SetReplicationHook(hook engine.ReplicationHook) {
	r.hookMu.Lock()
	r.repHook = hook
	r.hookMu.Unlock()
	if hook == nil {
		r.rt.SetReplicationHook(nil)
		return
	}
	if lsh, ok := hook.(LocalSyncReplicationHook); ok {
		r.rt.SetReplicationHook(&LocalSyncHookAdapter{Base: hook, Inner: lsh})
		return
	}
	r.rt.SetReplicationHook(&RepHookAdapter{Inner: hook})
}

func (r *Runtime) GetReplicationHook() engine.ReplicationHook {
	r.hookMu.Lock()
	h := r.repHook
	r.hookMu.Unlock()
	return h
}

// SetTailPublisher installs or clears the live replication tail publisher on
// the underlying shard.Runtime. Callers must pass an untyped nil interface
// when clearing to avoid typed-nil interface values.
func (r *Runtime) SetTailPublisher(pub shard.TailPublisher) {
	r.rt.SetTail(pub)
}

func (r *Runtime) EnableCommitTracking(enabled bool) {
	r.rt.SetCommitTracking(enabled)
}

func (r *Runtime) SetReadCommitWaiter(fn engine.ReadCommitWaiter) {
	r.hookMu.Lock()
	r.readCommitWaiter = fn
	r.hookMu.Unlock()
	if fn == nil {
		r.rt.SetReadCommitWaiter(nil)
		return
	}
	r.rt.SetReadCommitWaiter(&ReadWaiterAdapter{Inner: fn})
}

func (r *Runtime) GetReadCommitWaiter() engine.ReadCommitWaiter {
	r.hookMu.Lock()
	w := r.readCommitWaiter
	r.hookMu.Unlock()
	return w
}

// SetBeforeApplyHook installs or clears an optional test probe invoked before
// background or external persisted apply steps.
func (r *Runtime) SetBeforeApplyHook(fn func()) {
	if fn == nil {
		r.beforeApplyHook.Store(nil)
		return
	}
	r.beforeApplyHook.Store(&fn)
}

// SetAfterApplyHook installs or clears an optional test probe invoked after
// background or external persisted apply steps.
func (r *Runtime) SetAfterApplyHook(fn func()) {
	if fn == nil {
		r.afterApplyHook.Store(nil)
		return
	}
	r.afterApplyHook.Store(&fn)
}

func (r *Runtime) SetCommittedLSN(lsn uint64) {
	if r.rt.Closed() || lsn == 0 {
		return
	}
	if lsn <= r.rt.CommittedLSN() {
		if r.rt.AppliedLSN() < lsn {
			r.rt.SetCommittedLSN(lsn)
			if !r.rtDeferApply {
				_ = r.PersistAndApplyCommitted()
			}
		}
		return
	}
	r.rt.SetCommittedLSN(lsn)
	if !r.rtDeferApply {
		_ = r.PersistAndApplyCommitted()
	}
}

func (r *Runtime) ApplyWALRecords(recs []wal.Record) error {
	return r.mapErr(r.rt.ApplyLocalWALRecords(recs))
}

func (r *Runtime) ApplyReplicated(recs []wal.Record) error {
	if len(recs) == 0 {
		return nil
	}
	return r.ApplyReplicatedWithCommit(recs, math.MaxUint64)
}

func (r *Runtime) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {
	if r.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := r.rt.UnhealthyError(); err != nil {
		return err
	}
	if len(recs) > 0 {
		if err := r.rt.AppendReplicated(recs); err != nil {
			return r.mapErr(err)
		}
	}
	if leaderCommittedLSN > 0 {
		r.rt.AdvanceCommit(leaderCommittedLSN)
		if !r.rtDeferApply {
			if err := r.PersistAndApplyCommitted(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *Runtime) StageReplicated(recs []wal.Record) (shard.ReplicatedStage, error) {
	if r.rt.Closed() {
		return shard.ReplicatedStage{}, engine.ErrEngineClosed
	}
	if err := r.rt.UnhealthyError(); err != nil {
		return shard.ReplicatedStage{}, err
	}
	st, err := r.rt.StageReplicated(recs)
	if err != nil {
		return shard.ReplicatedStage{}, r.mapErr(err)
	}
	return st, nil
}

func (r *Runtime) WaitReplicatedDurable(stage shard.ReplicatedStage) error {
	return r.mapErr(r.rt.WaitReplicatedDurable(stage))
}

func (r *Runtime) CompleteReplicatedWithCommit(stage shard.ReplicatedStage, leaderCommittedLSN uint64) error {
	if r.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := r.rt.UnhealthyError(); err != nil {
		return err
	}
	if err := r.rt.CompleteReplicatedWithCommit(stage, leaderCommittedLSN); err != nil {
		return r.mapErr(err)
	}
	if leaderCommittedLSN > 0 && !r.rtDeferApply {
		if err := r.PersistAndApplyCommitted(); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runtime) FlushPendingReplicated() error {
	return r.PersistAndApplyCommitted()
}

func (r *Runtime) FlushPendingReplicatedContext(ctx context.Context) error {
	return r.FlushReplicated(ctx, r.rt, r.FlushPendingReplicated, r.HasLastApplyErr)
}

func (r *Runtime) FlushPendingUpToContext(ctx context.Context, targetLSN uint64) error {
	return r.FlushUpTo(ctx, r.rt, r.rtWAL != nil, r.rtDeferApply, targetLSN, r.NonTransientApplyErr, r.mapErr)
}

func (r *Runtime) TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash uint64) error {
	if err := r.rt.Truncate(anchorTerm, anchorLSN, anchorHash); err != nil {
		return r.mapTruncateErr(err)
	}
	return nil
}

func (r *Runtime) TruncateWAL(targetTerm, targetLSN, targetHash uint64) error {
	if r.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if !r.rt.Fenced() {
		return wire.ErrNotFenced
	}
	if err := r.rt.Truncate(targetTerm, targetLSN, targetHash); err != nil {
		return r.mapTruncateErr(err)
	}
	return nil
}

func (r *Runtime) AppendShardTruncate(targetTerm, targetLSN, targetHash uint64) error {
	return r.TruncateWAL(targetTerm, targetLSN, targetHash)
}

func (r *Runtime) AppendShardReset(term, lsn, prefixHash uint64) error {
	return r.mapErr(r.rt.AppendShardReset(term, lsn, prefixHash))
}

func (r *Runtime) RebuildFromWAL(maxLSN uint64) error {
	err := r.rt.RollbackOverlayOrCatchup(maxLSN)
	if err != nil {
		if errors.Is(err, shard.ErrNeedsCatchup) {
			return fmt.Errorf("%w: %w", wire.ErrNeedCatchup, err)
		}
		return r.mapErr(err)
	}
	if r.hooks.OnRebuild != nil {
		r.hooks.OnRebuild(maxLSN)
	}
	return nil
}

func (r *Runtime) Fence() (term, lastLSN, prefixHash uint64, err error) {
	term, lastLSN, prefixHash, err = r.rt.Fence()
	if r.hooks.OnFence != nil {
		r.hooks.OnFence()
	}
	return term, lastLSN, prefixHash, r.mapErr(err)
}

func (r *Runtime) SetFenced(fenced bool) {
	r.rt.SetFenced(fenced)
	if r.hooks.OnSetFenced != nil {
		r.hooks.OnSetFenced(fenced, r.rt.Fenced())
	}
}

func (r *Runtime) Unfence(newTerm uint64) {
	if err := r.rt.Unfence(newTerm); err == nil && r.hooks.OnUnfencePrimary != nil {
		r.hooks.OnUnfencePrimary(newTerm)
	}
}

func (r *Runtime) UnfenceFollower(newTerm uint64) {
	if r.hooks.OnBeforeUnfenceFollower != nil {
		r.hooks.OnBeforeUnfenceFollower(newTerm)
	}
	_ = r.rt.UnfenceFollower(newTerm)
	if r.hooks.OnAfterUnfenceFollower != nil {
		r.hooks.OnAfterUnfenceFollower(newTerm)
	}
}

func (r *Runtime) SetTerm(term uint64) {
	r.rt.SetTerm(term)
	if r.hooks.OnSetTerm != nil {
		r.hooks.OnSetTerm(term)
	}
}

func (r *Runtime) FlushWAL() error { return r.mapErr(r.rt.FlushWAL()) }

func (r *Runtime) AppendTermBarrier(term uint64) (uint64, error) {
	lsn, err := r.rt.AppendTermBarrier(term)
	return lsn, r.mapErr(err)
}

func (r *Runtime) ReclaimWAL() error {
	timeout := r.rtReclaimTimeout
	if timeout <= 0 {
		timeout = DefaultReclaimFlushTimeout
	}
	ctx, cancel := withClockTimeout(context.Background(), r.rtClock, timeout)
	defer cancel()
	return r.ReclaimWALContext(ctx)
}

func (r *Runtime) ReclaimWALContext(ctx context.Context) error {
	if r.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if r.hooks.OnReclaimPreflight != nil {
		r.hooks.OnReclaimPreflight()
	}
	if r.rtWAL == nil || !r.hasWALCoord {
		return nil
	}
	return r.mapErr(r.rt.ReclaimWAL(ctx))
}

func (r *Runtime) ResetFromSnapshot(term, snapLSN, prefixHash uint64) error {
	if err := r.rt.ResetFromSnapshot(context.Background(), term, snapLSN, prefixHash); err != nil {
		return r.mapErr(err)
	}
	r.ClearLastApplyErr()
	r.applyErrWarn.Succeed()
	return nil
}

func (r *Runtime) AbortSnapshotInstall() {
	if !r.rt.Installing() {
		return
	}
	_ = r.rt.AbortSnapshotInstall()
}

// -----------------------------------------------------------------------------
// deferredApplyShard implementation
// -----------------------------------------------------------------------------

func (r *Runtime) HasPendingApply() bool {
	if r.rt.Closed() || r.rt.Installing() || r.rt.NeedsCatchup() {
		return false
	}
	if r.rt.UnhealthyError() != nil {
		return false
	}
	if r.HasLastApplyErr() {
		return true
	}
	target := r.rt.CommittedLSN()
	if r.rtWAL != nil {
		if persisted := r.rtWAL.PersistedCommittedLSN(r.rtGroupID); persisted < target {
			target = persisted
		}
	}
	return r.AppliedGroupLSN.Load() < target
}

func (r *Runtime) NotifyPersistedCommit() {
	if !r.rtDeferApply {
		return
	}
	r.rt.NotifyPersistedCommit()
}

func (r *Runtime) HasUnpersistedCommit() bool { return r.rt.HasUnpersistedCommit() }

func (r *Runtime) SyncDurableCommitToWAL() { r.rt.SyncDurableCommitToWAL() }

func (r *Runtime) NeedsCommitPersistToUnblock(walCommitted, walPersisted uint64) bool {
	return walCommitted > walPersisted && !r.HasPendingApply()
}

func (r *Runtime) NeedsPersistedNotify(_ uint64) bool { return r.HasPendingApply() }

func (r *Runtime) TracesCommitPersist() bool { return r.hooks.OnCommitPersisted != nil }

func (r *Runtime) OnCommitPersisted(persistedLSN uint64) {
	if r.hooks.OnCommitPersisted != nil {
		r.hooks.OnCommitPersisted(persistedLSN)
	}
	if r.HasPendingApply() {
		r.NotifyPersistedCommit()
	}
}

func (r *Runtime) ApplyPersisted(persistedLSN uint64) error {
	if r.rt.Closed() {
		return engine.ErrEngineClosed
	}
	gen := r.rt.ResetGen()
	if hookPtr := r.beforeApplyHook.Load(); hookPtr != nil && *hookPtr != nil {
		(*hookPtr)()
	}
	err := r.applyPersistedWithGen(persistedLSN, gen)
	if hookPtr := r.afterApplyHook.Load(); hookPtr != nil && *hookPtr != nil {
		(*hookPtr)()
	}
	return r.mapErr(err)
}

func (r *Runtime) applyPersistedWithGen(persistedLSN, gen uint64) error {
	if r.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := r.rt.UnhealthyError(); err != nil {
		return err
	}
	if persistedLSN == 0 {
		return nil
	}
	for {
		progressed, needRetry, err := r.rt.StepApplyUpToWithGen(context.Background(), persistedLSN, gen)
		if err != nil {
			return err
		}
		if needRetry || !progressed || r.rt.ResetGen() != gen {
			return nil
		}
		target := min(persistedLSN, r.rt.CommittedLSN())
		if r.rtWAL != nil {
			if p := r.rtWAL.PersistedCommittedLSN(r.rtGroupID); p < target {
				target = p
			}
		}
		if r.rt.AppliedLSN() >= target {
			return nil
		}
	}
}

func (r *Runtime) PersistAndApplyCommitted() error {
	if r.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := r.rt.UnhealthyError(); err != nil {
		return err
	}
	r.statsMu.Lock()
	errGenBefore := r.applyErrGen
	r.statsMu.Unlock()

	target := r.rt.CommittedLSN()
	if target == 0 {
		r.maybeClearStaleApplyErr(0, errGenBefore)
		return nil
	}
	if r.rtWAL != nil && r.rt.DurableLSN() < target {
		if err := r.rt.FlushWAL(); err != nil {
			return r.mapErr(err)
		}
	}
	if err := r.rt.PersistCommitAndApply(context.Background(), target); err != nil {
		return r.mapErr(err)
	}
	r.maybeClearStaleApplyErr(target, errGenBefore)
	return nil
}

// maybeClearStaleApplyErr clears a latched lastApplyErr that predates
// PersistAndApplyCommitted once every committed record up to at least target
// is applied in both group and runtime watermarks and the shard is healthy.
// Never clears if a newer apply error arrived concurrently (applyErrGen changed)
// or if either watermark still lags CommittedLSN or UnhealthyError() != nil.
func (r *Runtime) maybeClearStaleApplyErr(target, errGenBefore uint64) {
	if r.rt.UnhealthyError() != nil {
		return
	}
	appliedGroup := r.AppliedGroupLSN.Load()
	appliedRT := r.rt.AppliedLSN()
	committed := r.rt.CommittedLSN()
	if appliedGroup < target || appliedRT < target || appliedGroup < committed || appliedRT < committed {
		return
	}
	if r.rt.UnhealthyError() != nil {
		return
	}
	r.statsMu.Lock()
	cleared := false
	if r.lastApplyErr != nil && r.applyErrGen == errGenBefore {
		r.lastApplyErr = nil
		cleared = true
	}
	r.statsMu.Unlock()
	if cleared {
		r.applyErrWarn.Succeed()
	}
}

// -----------------------------------------------------------------------------
// Error stats, logging, and classification helpers
// -----------------------------------------------------------------------------

func (r *Runtime) RecordApplyStats(targetLSN uint64, err error) {
	if err == nil {
		r.ClearLastApplyErr()
		r.applyErrWarn.Succeed()
		return
	}
	if !errors.Is(err, engine.ErrEngineClosed) &&
		!errors.Is(err, context.Canceled) &&
		!errors.Is(err, context.DeadlineExceeded) {
		r.statsMu.Lock()
		r.lastApplyErr = err
		r.applyErrGen++
		r.statsMu.Unlock()
		r.applyErrors.Add(1)
		msg := err.Error()
		r.lastApplyMsg.Store(&msg)
		if shouldLog, consecutive, suppressed := r.applyErrWarn.Fail(r.rtClock.MonoNow(), r.rtClock.Now(), err); shouldLog {
			r.rtLog().Warn("cluster: "+r.rtLogLabel+" apply persisted failed",
				"group_id", r.rtGroupID,
				"target_lsn", targetLSN,
				"err", err,
				"consecutive", consecutive,
				"suppressed", suppressed,
			)
		}
	}
	r.NotifyApplied()
}

func (r *Runtime) RecordFlushStats(err error) {
	if err == nil ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, engine.ErrEngineClosed) {
		return
	}
	r.flushErrors.Add(1)
	msg := err.Error()
	r.lastFlushMsg.Store(&msg)
	if shouldLog, consecutive, suppressed := r.flushErrWarn.Fail(r.rtClock.MonoNow(), r.rtClock.Now(), err); shouldLog {
		r.rtLog().Warn("cluster: "+r.rtLogLabel+" flush failed",
			"group_id", r.rtGroupID,
			"err", err,
			"consecutive", consecutive,
			"suppressed", suppressed,
		)
	}
}

func (r *Runtime) RecordFlushSuccess() {
	r.flushErrWarn.Succeed()
}

func (r *Runtime) ClearLastApplyErr() {
	r.statsMu.Lock()
	r.lastApplyErr = nil
	r.statsMu.Unlock()
}

func (r *Runtime) HasLastApplyErr() bool {
	r.statsMu.Lock()
	has := r.lastApplyErr != nil
	r.statsMu.Unlock()
	return has
}

func (r *Runtime) NonTransientApplyErr() error {
	r.statsMu.Lock()
	err := r.lastApplyErr
	r.statsMu.Unlock()
	if err == nil {
		return nil
	}
	if shard.Classify(err) == shard.ClassTransient {
		return nil
	}
	return err
}

func (r *Runtime) ErrorStats() ErrorStats {
	out := ErrorStats{
		ApplyErrors: r.applyErrors.Load(),
		FlushErrors: r.flushErrors.Load(),
	}
	if msg := r.lastApplyMsg.Load(); msg != nil {
		out.LastApplyErr = *msg
	}
	if msg := r.lastFlushMsg.Load(); msg != nil {
		out.LastFlushErr = *msg
	}
	return out
}

// ClassifyError classifies shared storage, control-flow, and
// partition-envelope validation errors across all partitioned shard groups with
// strict FatalStorage > RuntimeControl > CallerValidation precedence.
func ClassifyError(err error) (shard.ErrorClass, bool) {
	if err == nil {
		return shard.ClassNone, false
	}
	if pebble.IsCorruptionError(err) ||
		errors.Is(err, pebble.ErrCorruption) ||
		errors.Is(err, pebble.ErrReadOnly) ||
		errors.Is(err, pebblepool.ErrCorruptMeta) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, engine.ErrInstallMarkerIndeterminate) ||
		errors.Is(err, topology.ErrIncompatibleFormat) {
		return shard.ClassFatalStorage, true
	}
	if errors.Is(err, engine.ErrEngineClosed) ||
		errors.Is(err, pebble.ErrClosed) ||
		errors.Is(err, pebblepool.ErrClosed) ||
		errors.Is(err, engine.ErrFenced) ||
		errors.Is(err, engine.ErrMutationOutcomeUnknown) ||
		errors.Is(err, engine.ErrNeedCatchup) ||
		errors.Is(err, wire.ErrNeedCatchup) ||
		errors.Is(err, topology.ErrNotPrimary) ||
		errors.Is(err, wire.ErrCatchupAborted) {
		return shard.ClassRuntimeControl, true
	}
	if errors.Is(err, wire.ErrNotFenced) ||
		errors.Is(err, wire.ErrInvalidMessage) ||
		errors.Is(err, engine.ErrSuffixAlreadyApplied) ||
		errors.Is(err, wire.ErrPartFrozen) ||
		errors.Is(err, wire.ErrPartStaleEpoch) ||
		errors.Is(err, wire.ErrPartFutureEpoch) ||
		errors.Is(err, wire.ErrPartNotFound) ||
		errors.Is(err, wire.ErrPartReclaimed) ||
		errors.Is(err, wire.ErrPartSeqGap) ||
		errors.Is(err, wire.ErrPartitionMoved) ||
		errors.Is(err, topology.ErrPartitionNotFound) ||
		errors.Is(err, partition.ErrInvalidPartitionID) ||
		errors.Is(err, partition.ErrInvalidOwnershipEpoch) ||
		errors.Is(err, partition.ErrInvalidPartitionSeq) ||
		errors.Is(err, partition.ErrInvalidBatchCount) ||
		errors.Is(err, partition.ErrPartitionSeqOverflow) ||
		errors.Is(err, partition.ErrBatchIndexOutOfRange) ||
		errors.Is(err, partition.ErrOwnershipEpochMismatch) ||
		errors.Is(err, partition.ErrStaleOwnershipEpoch) ||
		errors.Is(err, partition.ErrFutureOwnershipEpoch) ||
		errors.Is(err, partition.ErrWrongPartition) ||
		errors.Is(err, partition.ErrNonMonotonicSeq) ||
		errors.Is(err, partition.ErrNonContiguousSeq) ||
		errors.Is(err, partition.ErrShortBuffer) ||
		errors.Is(err, partition.ErrInvalidEnvelope) ||
		errors.Is(err, partition.ErrUnsupportedEnvelopeVersion) ||
		errors.Is(err, partition.ErrPayloadTooLarge) {
		return shard.ClassCallerValidation, true
	}
	return shard.ClassNone, false
}

// -----------------------------------------------------------------------------
// Shared pebblepool read-only summary, wipe, and background-error helpers
// -----------------------------------------------------------------------------

// PoolKeptSummary reads the group checkpoint LSN and per-partition applied
// GroupLSNs from pebbleDB or memDB strictly read-only without opening
// partitions or mutating files on disk.
func PoolKeptSummary(pebbleDB *pebblepool.DB, memDB *pebblepool.MemDB, groupID uint32) (uint64, map[string]uint64) {
	var (
		ckpt    uint64
		entries []pebblepool.PartitionEntry
	)
	if pebbleDB != nil {
		if gm, ok, err := pebbleDB.ReadGroupMeta(groupID); err == nil && ok {
			ckpt = gm.AppliedGroupLSN
		}
		entries, _ = pebbleDB.ListPartitions(groupID)
	} else if memDB != nil {
		if gm, ok, err := memDB.ReadGroupMeta(groupID); err == nil && ok {
			ckpt = gm.AppliedGroupLSN
		}
		entries, _ = memDB.ListPartitions(groupID)
	}
	lsns := make(map[string]uint64, len(entries))
	for _, ent := range entries {
		lsns[strconv.FormatUint(uint64(ent.PartitionID), 10)] = ent.Meta.AppliedGroupLSN
	}
	return ckpt, lsns
}

// HideAllPoolPartitions hides every partition belonging to groupID in pebbleDB
// or memDB, clears group tombstones, resets the group's applied GroupLSN to 0,
// and flushes the underlying pool DB. Returns the partition IDs discovered in
// the pool for caller-side auxiliary cleanup (e.g. coldlog directories).
func HideAllPoolPartitions(
	ctx context.Context,
	pebbleDB *pebblepool.DB,
	memDB *pebblepool.MemDB,
	groupID uint32,
) ([]partition.PartitionID, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if pebbleDB != nil {
		entries, err := pebbleDB.ListPartitions(groupID)
		if err != nil {
			return nil, err
		}
		hidden := make([]partition.PartitionID, 0, len(entries))
		for _, ent := range entries {
			hidden = append(hidden, ent.PartitionID)
			h, err := pebbleDB.OpenPartition(groupID, ent.PartitionID)
			if errors.Is(err, pebblepool.ErrPartitionNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			hideErr := func() error {
				defer func() { _ = h.Close() }()
				return h.HideAndScheduleReclaim(ctx)
			}()
			if hideErr != nil && !errors.Is(hideErr, pebblepool.ErrPartitionDeleted) {
				return nil, hideErr
			}
		}
		if err := pebbleDB.ClearGroupTombstones(ctx, groupID); err != nil {
			return nil, err
		}
		if err := pebbleDB.SetGroupAppliedLSN(groupID, 0); err != nil {
			return nil, err
		}
		if err := pebbleDB.FlushContext(ctx); err != nil {
			return nil, err
		}
		return hidden, nil
	}
	if memDB != nil {
		entries, err := memDB.ListPartitions(groupID)
		if err != nil {
			return nil, err
		}
		hidden := make([]partition.PartitionID, 0, len(entries))
		for _, ent := range entries {
			hidden = append(hidden, ent.PartitionID)
			h, err := memDB.OpenPartition(groupID, ent.PartitionID)
			if errors.Is(err, pebblepool.ErrPartitionNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			hideErr := func() error {
				defer func() { _ = h.Close() }()
				return h.HideAndScheduleReclaim(ctx)
			}()
			if hideErr != nil && !errors.Is(hideErr, pebblepool.ErrPartitionDeleted) {
				return nil, hideErr
			}
		}
		if err := memDB.ClearGroupTombstones(ctx, groupID); err != nil {
			return nil, err
		}
		if err := memDB.SetGroupAppliedLSN(groupID, 0); err != nil {
			return nil, err
		}
		if err := memDB.FlushContext(ctx); err != nil {
			return nil, err
		}
		return hidden, nil
	}
	return nil, nil
}

// PoolBackgroundError returns the underlying pebblepool.DB background error, or
// nil when pebbleDB is nil (e.g. MemDB-backed groups).
func PoolBackgroundError(pebbleDB *pebblepool.DB) error {
	if pebbleDB != nil {
		return pebbleDB.BackgroundError()
	}
	return nil
}
