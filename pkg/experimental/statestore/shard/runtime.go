package shard

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

const (
	defaultApplierMinBackoff = 5 * time.Millisecond
	defaultApplierMaxBackoff = 100 * time.Millisecond
)

// QuarantineMarkerStore is an optional Engine capability for engines that
// persist a dedicated quarantine marker alongside the install marker and move
// conflicting local files aside before wiping during recovery.
type QuarantineMarkerStore interface {
	HasQuarantineMarker() (bool, error)
	WriteQuarantineMarker() error
	RemoveQuarantineMarker() error
	QuarantineLocal(markerLSN, walLSN uint64) error
}

// SnapshotInstallVerifier is an optional Engine capability invoked by
// ResetFromSnapshot before appending RecShardReset or removing the durable
// install marker. Implementations verify multi-family cut consistency and
// confirm that the installed snapshot covers expectedLSN.
type SnapshotInstallVerifier interface {
	VerifyInstalledSnapshot(ctx context.Context, expectedLSN uint64) (coveredLSN uint64, err error)
}

// SnapshotInstallAborter is an optional Engine capability invoked by
// AbortSnapshotInstall under RuntimeReclaim and RuntimeApply to clean up
// staged snapshot install state while preserving the durable install marker.
type SnapshotInstallAborter interface {
	AbortSnapshotInstall() error
}

// OutcomeProvider is an optional Staging capability reporting definitive
// per-RecordID apply outcomes so Log.Finish matches outcomes by full
// (Term, LSN, StageGen) identity rather than LSN alone.
type OutcomeProvider interface {
	OutcomeFor(id RecordID) (delivered bool, err error)
}

// TailPublisher is an optional replication tail sink attached to a Runtime
// under RuntimeTail.
type TailPublisher interface {
	Publish(rec wal.Record)
}

// RuntimeConfig configures a shard.Runtime instance owning the shared WAL,
// commit, fencing, apply, reclaim, recovery, and snapshot install lifecycle
// for one replicated storage shard.
type RuntimeConfig struct {
	ShardID                   uint32
	RecordType                wal.RecordType
	VisibilityMode            VisibilityMode
	ApplyNeedsPersistedCommit bool
	// ExternalCommitPersist, when true alongside ApplyNeedsPersistedCommit,
	// means the runtime never calls wal.PersistCommittedLSN on its own inside
	// primary Finish or the background applier; instead, an external node-wide
	// commit-persist loop (or explicit PersistCommit calls) persists P and
	// wakes the applier via NotifyPersistedCommit.
	ExternalCommitPersist bool

	Engine   Engine
	WAL      *wal.WAL
	WALCoord *wal.NodeWALCoordinator
	Clock    sys.Clock
	DirtySet *DirtySet
	Observer LifecycleObserver

	Term        uint64
	StartFenced bool
	// CommitTracking makes Log.Finish wait for external AdvanceCommit calls
	// instead of auto-committing on local WAL durability.
	CommitTracking bool
	// AutoPersist persists the commit watermark during standalone primary
	// commits when CommitTracking is false.
	AutoPersist bool
	// AutoPersistInWAL commits standalone mutations directly inside their
	// synced WAL batch (needed by clients/queue/local.go).
	AutoPersistInWAL bool
	// DisableBackgroundApplier disables the background applier goroutine so
	// deterministic tests can drive apply explicitly via StepApply/DrainApply.
	DisableBackgroundApplier bool

	// OnStagingPressure is invoked non-blockingly when staged bytes reach
	// StagingPressureBytes or when Staging.Admit rejects a replicated batch.
	OnStagingPressure    func()
	StagingPressureBytes int64
	// ReplayDrainBytes, when > 0, drains committed records incrementally during
	// startup WAL replay whenever Staging.Bytes() reaches ReplayDrainBytes so
	// recovery stays within memory budget.
	ReplayDrainBytes int64

	// ApplierMinBackoff and ApplierMaxBackoff bound the clock-driven retry
	// backoff on transient apply errors.
	ApplierMinBackoff time.Duration
	ApplierMaxBackoff time.Duration
	// StalledThreshold is the consecutive transient apply retry count after
	// which ApplyStalled reports true. Values <= 1 report stalled on the first
	// transient retry.
	StalledThreshold int

	// NodeID and TraceSink optionally record structured TraceEvent transitions
	// directly from runtime lifecycle steps for everystate conform.
	NodeID    string
	TraceSink TraceSink

	// BeforeBackgroundApply and AfterBackgroundApply are optional test hooks
	// invoked by the background applier goroutine right before and after each
	// apply pass (outside applyInFlight).
	BeforeBackgroundApply func()
	AfterBackgroundApply  func()
}

type walPinEntry struct {
	fromLSN uint64
	unpin   func()
}

// Runtime is the shared shard runtime unifying primary/follower WAL lifecycle,
// fencing, commit publication, bounded background apply, WAL reclamation,
// startup recovery, and phased snapshot installation for all storage engines.
//
// Mutex acquisition strictly follows internal/lockrank/ranks.go:
//   - Band 1 (above engine): reclaimMu (RuntimeReclaim) < applyMu (RuntimeApply)
//   - Band 2 (inside engine Log.Stage): stageMu (RuntimeStage)
//   - Band 3 (strict leaves): applyStateMu < commitWaitMu < unfenceMu < hookMu
//     < waiterMu < tailMu < snapPinsMu
type Runtime struct {
	shardID                   uint32
	recordType                wal.RecordType
	visibilityMode            VisibilityMode
	applyNeedsPersistedCommit bool
	externalCommitPersist     bool
	engine                    Engine
	wal                       *wal.WAL
	walCoord                  *wal.NodeWALCoordinator
	clock                     sys.Clock
	dirtySet                  *DirtySet
	onStagingPressure         func()
	stagingPressureBytes      int64
	replayDrainBytes          int64
	applierMinBackoff         time.Duration
	applierMaxBackoff         time.Duration
	stalledThreshold          int
	autoPersistInWAL          bool
	disableBackgroundApplier  bool
	nodeID                    string
	beforeBackgroundApply     func()
	afterBackgroundApply      func()

	// Band 1: above engine locks.
	reclaimMu lockrank.Mutex[lockrank.RuntimeReclaim]
	applyMu   lockrank.Mutex[lockrank.RuntimeApply]

	// Band 2: inside engine Log.Stage calls; never acquires engine locks.
	stageMu lockrank.RWMutex[lockrank.RuntimeStage]

	// Band 3: strict leaves; never held across engine/WAL/cold locks or disk fsync.
	applyStateMu    lockrank.Mutex[lockrank.RuntimeApplyState]
	applyCond       *sync.Cond
	opPauseCount    int
	opActive        int
	applyPauseCount int
	applyInFlight    int
	applyRunning                bool
	applyNeedRetry              bool
	applyLastStalled            bool
	applyLastIsValidation       bool
	applyLastErr                error
	applyValidationCommittedLSN uint64
	applyValidationAppliedLSN   uint64
	applyValidationResetGen     uint64
	healthErr                   error

	commitWaitMu lockrank.Mutex[lockrank.RuntimeCommitWait]
	commitWaitCh chan struct{}
	applyWaitCh  chan struct{}

	unfenceMu     lockrank.Mutex[lockrank.RuntimeUnfence]
	fenceCh       chan struct{}
	fenceChClosed bool
	escalating    bool
	escalateDone  chan struct{}

	hookMu   lockrank.RWMutex[lockrank.RuntimeHook]
	repHook  ReplicationHook
	observer LifecycleObserver

	waiterMu   lockrank.RWMutex[lockrank.RuntimeWaiter]
	readWaiter ReadCommitWaiter

	tailMu    lockrank.RWMutex[lockrank.RuntimeTail]
	tail      TailPublisher
	traceSink TraceSink

	snapPinsMu  lockrank.Mutex[lockrank.RuntimeSnapPins]
	nextPinID   uint64
	snapPins    map[uint64]walPinEntry
	minPinLSN   atomic.Uint64

	applyWakeCh   chan struct{}
	applyStopCh   chan struct{}
	applyDoneCh   chan struct{}
	applyStopOnce sync.Once
	applyPaused   atomic.Int32
	flushWG       sync.WaitGroup

	// Watermarks & generations.
	term          atomic.Uint64
	stageGen      atomic.Uint64
	resetGen      atomic.Uint64
	committedLSN  atomic.Uint64
	appliedLSN    atomic.Uint64
	persistedLSN  atomic.Uint64
	checkpointLSN atomic.Uint64
	replayStart   atomic.Uint64
	reclaimFloor  atomic.Uint64
	walLastLSN    atomic.Uint64
	unfenceFloor  atomic.Uint64

	commitTracking atomic.Bool
	autoPersist    atomic.Bool
	fenced         atomic.Bool
	replicaOnly    atomic.Bool
	needsCatchup   atomic.Bool
	walRegistered   atomic.Bool
	installing      atomic.Bool
	wiping          atomic.Bool
	wipedForInstall atomic.Bool
	closing         atomic.Bool
	closed          atomic.Bool
	applyStalled    atomic.Bool
	hasHealthErr    atomic.Bool
	hasHook         atomic.Bool
	hookDetaching   atomic.Bool
	hasTraceSink    atomic.Bool
	hasTail         atomic.Bool
}

var _ Log = (*Runtime)(nil)

// OpenRuntime constructs and recovers a shard.Runtime, registers it with the
// shared WAL coordinator at its recovered reclaim floor F, and starts its
// background applier goroutine unless DisableBackgroundApplier is set.
func OpenRuntime(ctx context.Context, cfg RuntimeConfig) (*Runtime, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cfg.Engine == nil {
		return nil, fmt.Errorf("statestore/shard: RuntimeConfig.Engine is required")
	}
	if cfg.StagingPressureBytes < 0 {
		return nil, fmt.Errorf("statestore/shard: negative StagingPressureBytes")
	}

	clk := cfg.Clock
	if clk == nil {
		clk = sys.NewRealClock()
	}
	w := cfg.WAL
	if w == nil && cfg.WALCoord != nil {
		w = cfg.WALCoord.WAL()
	}
	recType := cfg.RecordType
	if recType == 0 {
		recType = wal.RecKVOp
	}
	minBackoff := cfg.ApplierMinBackoff
	if minBackoff <= 0 {
		minBackoff = defaultApplierMinBackoff
	}
	maxBackoff := cfg.ApplierMaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = defaultApplierMaxBackoff
	}
	if maxBackoff < minBackoff {
		maxBackoff = minBackoff
	}
	stalledThreshold := cfg.StalledThreshold
	if stalledThreshold <= 0 {
		stalledThreshold = 1
	}

	fenceCh := make(chan struct{})
	fenceChClosed := false
	if cfg.StartFenced {
		close(fenceCh)
		fenceChClosed = true
	}

	r := &Runtime{
		shardID:                   cfg.ShardID,
		recordType:                recType,
		visibilityMode:            cfg.VisibilityMode,
		applyNeedsPersistedCommit: cfg.ApplyNeedsPersistedCommit,
		externalCommitPersist:     cfg.ExternalCommitPersist,
		engine:                    cfg.Engine,
		wal:                       w,
		walCoord:                  cfg.WALCoord,
		clock:                     clk,
		dirtySet:                  cfg.DirtySet,
		observer:                  cfg.Observer,
		onStagingPressure:         cfg.OnStagingPressure,
		stagingPressureBytes:      cfg.StagingPressureBytes,
		replayDrainBytes:          cfg.ReplayDrainBytes,
		applierMinBackoff:         minBackoff,
		applierMaxBackoff:         maxBackoff,
		stalledThreshold:          stalledThreshold,
		autoPersistInWAL:          cfg.AutoPersistInWAL,
		disableBackgroundApplier:  cfg.DisableBackgroundApplier,
		nodeID:                    cfg.NodeID,
		beforeBackgroundApply:     cfg.BeforeBackgroundApply,
		afterBackgroundApply:      cfg.AfterBackgroundApply,
		traceSink:                 cfg.TraceSink,
		commitWaitCh:              make(chan struct{}),
		applyWaitCh:               make(chan struct{}),
		fenceCh:                   fenceCh,
		fenceChClosed:             fenceChClosed,
		snapPins:                  make(map[uint64]walPinEntry),
	}
	r.applyCond = sync.NewCond(&r.applyStateMu)
	r.hasTraceSink.Store(cfg.TraceSink != nil)
	r.commitTracking.Store(cfg.CommitTracking)
	r.autoPersist.Store(cfg.AutoPersist || cfg.AutoPersistInWAL)
	r.fenced.Store(cfg.StartFenced)
	if cfg.Term > 0 {
		r.term.Store(cfg.Term)
	} else {
		r.term.Store(1)
	}

	if err := r.recoverOnOpen(ctx); err != nil {
		if r.walCoord != nil && r.walRegistered.Load() {
			r.walCoord.UnregisterShard(r.shardID)
			r.walRegistered.Store(false)
			r.reclaimFloor.Store(0)
		}
		return nil, err
	}

	if !r.disableBackgroundApplier {
		r.applyWakeCh = make(chan struct{}, 1)
		r.applyStopCh = make(chan struct{})
		r.applyDoneCh = make(chan struct{})
		go r.runApplier()
	}

	return r, nil
}

// ResolveWAL returns w when non-nil, otherwise coord.WAL() when coord is
// non-nil, keeping all *wal.NodeWALCoordinator access inside package shard.
func ResolveWAL(w *wal.WAL, coord *wal.NodeWALCoordinator) *wal.WAL {
	if w != nil {
		return w
	}
	if coord != nil {
		return coord.WAL()
	}
	return nil
}

// WAL returns the resolved *wal.WAL attached to this runtime (may be nil).
func (r *Runtime) WAL() *wal.WAL { return r.wal }

// ShardID returns this runtime's shard identifier.
func (r *Runtime) ShardID() uint32 { return r.shardID }

// Engine returns the underlying Engine handle.
func (r *Runtime) Engine() Engine { return r.engine }

// VisibilityMode returns the configured VisibilityMode.
func (r *Runtime) VisibilityMode() VisibilityMode { return r.visibilityMode }

// Term returns the current replication term.
func (r *Runtime) Term() uint64 { return r.term.Load() }

// SetTerm updates the shard's current replication term.
func (r *Runtime) SetTerm(term uint64) { r.term.Store(term) }

// StageGen returns the current in-memory stage generation.
func (r *Runtime) StageGen() uint64 { return r.stageGen.Load() }

// ResetGen returns the current in-memory reset generation (bumped on both
// Truncate and ResetFromSnapshot).
func (r *Runtime) ResetGen() uint64 { return r.resetGen.Load() }

// CommittedLSN returns C.
func (r *Runtime) CommittedLSN() uint64 { return r.committedLSN.Load() }

// AppliedLSN returns A.
func (r *Runtime) AppliedLSN() uint64 { return r.appliedLSN.Load() }

// CheckpointLSN returns K.
func (r *Runtime) CheckpointLSN() uint64 { return r.checkpointLSN.Load() }

// HasPendingReclaim reports whether the shard still has WAL records,
// uncheckpointed applies, active snapshot pins, a pending catchup WAL release,
// or a fenced state that requires future ReclaimSharedWAL attention.
func (r *Runtime) HasPendingReclaim() bool {
	if r.closed.Load() {
		return false
	}
	if r.needsCatchup.Load() {
		return r.walRegistered.Load()
	}
	if r.fenced.Load() {
		return true
	}
	if r.minPinLSN.Load() > 0 {
		return true
	}
	k := r.checkpointLSN.Load()
	if k < r.DurableLSN() || k < r.AppliedLSN() || k < r.CommittedLSN() {
		return true
	}
	if r.walRegistered.Load() && r.reclaimFloor.Load() < nextFloorLSN(k) {
		return true
	}
	return false
}

// ReclaimFloor returns F (0 when unregistered).
func (r *Runtime) ReclaimFloor() uint64 {
	if !r.walRegistered.Load() {
		return 0
	}
	return r.reclaimFloor.Load()
}

// DurableLSN returns D from the WAL (or walLastLSN when no WAL is attached).
func (r *Runtime) DurableLSN() uint64 {
	if r.wal == nil {
		return r.walLastLSN.Load()
	}
	return r.wal.ShardDurableLSN(r.shardID)
}

// StagedLSN returns S from the WAL (or walLastLSN when no WAL is attached).
func (r *Runtime) StagedLSN() uint64 {
	if r.wal == nil {
		return r.walLastLSN.Load()
	}
	return r.wal.ShardStagedLSN(r.shardID)
}

// PersistedCommittedLSN returns P from the WAL (preserved in reported
// watermarks even after ForgetShard) or in-memory persistedLSN when no WAL is
// attached or local state has been wiped for a snapshot install.
func (r *Runtime) PersistedCommittedLSN() uint64 {
	mem := r.persistedLSN.Load()
	if r.wal == nil || r.installing.Load() || r.wipedForInstall.Load() {
		return mem
	}
	walP := r.wal.PersistedCommittedLSN(r.shardID)
	if r.autoPersistInWAL && !r.commitTracking.Load() {
		walP = min(walP, r.committedLSN.Load())
	}
	return max(walP, mem)
}

// ReplayStartLSN returns R from wal.ckpt (preserved in reported watermarks
// even after ForgetShard) or in-memory replayStart when no WAL is attached or
// local state has been wiped for a snapshot install.
func (r *Runtime) ReplayStartLSN() uint64 {
	mem := r.replayStart.Load()
	if r.wal == nil || r.installing.Load() || r.wipedForInstall.Load() {
		return mem
	}
	return max(r.wal.Checkpoint(r.shardID), mem)
}

// WALState returns the shard's current (term, durableLSN, stagedLSN, prefixHash).
func (r *Runtime) WALState() (term, durableLSN, stagedLSN, prefixHash uint64) {
	term = r.term.Load()
	if r.wal == nil {
		last := r.walLastLSN.Load()
		return term, last, last, 0
	}
	st, ok := r.wal.ShardState(r.shardID)
	if ok && st.LastTerm > term {
		term = st.LastTerm
	}
	stagedLSN = r.wal.ShardStagedLSN(r.shardID)
	return term, st.DurableLSN, stagedLSN, st.PrefixHash
}

// Fenced reports whether the shard is fenced against primary writes.
func (r *Runtime) Fenced() bool { return r.fenced.Load() }

// ReplicaOnly reports whether the shard is acting as a follower.
func (r *Runtime) ReplicaOnly() bool { return r.replicaOnly.Load() }

// NeedsCatchup reports whether local state requires a full snapshot catchup.
func (r *Runtime) NeedsCatchup() bool { return r.needsCatchup.Load() }

// Installing reports whether a snapshot install is currently in progress.
func (r *Runtime) Installing() bool { return r.installing.Load() }

// WALRegistered reports whether the shard is currently registered with the
// shared WAL coordinator.
func (r *Runtime) WALRegistered() bool { return r.walRegistered.Load() }

// Closed reports whether Close has completed.
func (r *Runtime) Closed() bool { return r.closed.Load() }

// ApplyStalled reports whether the applier is currently stalled on transient
// errors (distinct from UnhealthyError; cleared once apply succeeds).
func (r *Runtime) ApplyStalled() bool { return r.applyStalled.Load() }

// SetCommitTracking toggles external commit tracking mode.
func (r *Runtime) SetCommitTracking(enabled bool) {
	r.commitTracking.Store(enabled)
}

// CommitTracking reports whether external commit tracking mode is enabled.
func (r *Runtime) CommitTracking() bool {
	return r.commitTracking.Load()
}

// isBufferedPrimaryWAL reports whether this primary uses buffered group-commit
// WAL (T_wal > 0, RF >= 2, !IsAutoSync), matching wal.NodeWALCoordinator's
// EffectiveWALDelay > 0 mode. Followers always return false.
func (r *Runtime) isBufferedPrimaryWAL() bool {
	return !r.replicaOnly.Load() &&
		r.hasHook.Load() &&
		r.wal != nil &&
		r.wal.WALDelay() > 0 &&
		r.walCoord != nil &&
		!r.walCoord.IsAutoSync(r.shardID)
}

// Watermarks captures a consistent point-in-time snapshot of all LSN watermarks
// and role flags. Reads slowest-moving watermarks first so concurrent forward
// progress preserves ordering invariants without blocking on Band 1/2 locks.
func (r *Runtime) Watermarks() Watermarks {
	return r.watermarksWithReplayStart(r.ReplayStartLSN())
}

func (r *Runtime) watermarksWithReplayStart(rLSN uint64) Watermarks {
	registered := r.walRegistered.Load()
	var f uint64
	if registered {
		f = r.reclaimFloor.Load()
	}
	k := r.checkpointLSN.Load()
	a := r.appliedLSN.Load()
	p := r.PersistedCommittedLSN()
	c := r.committedLSN.Load()
	d := r.DurableLSN()
	s := r.StagedLSN()
	if r.wal == nil && s < d {
		s = d
	}
	return Watermarks{
		S:                         s,
		D:                         d,
		C:                         c,
		A:                         a,
		P:                         p,
		K:                         k,
		R:                         rLSN,
		F:                         f,
		Primary:                   !r.replicaOnly.Load(),
		ApplyNeedsPersistedCommit: r.applyNeedsPersistedCommit,
		WALRegistered:             registered,
		BufferedPrimaryWAL:        r.isBufferedPrimaryWAL(),
	}
}

// assertLSNOrder verifies LSN ordering invariants under -tags invariants
// without evaluating Watermarks in non-invariant builds or acquiring WAL.ckptMu
// during hot-path commit/apply transitions.
func (r *Runtime) assertLSNOrder() {
	if !InvariantsEnabled {
		return
	}
	AssertLSNOrder(r.watermarksWithReplayStart(r.replayStart.Load()))
}

// visibleLSN returns the watermark gating mutation acknowledgment and primary
// unfence readiness according to the engine's VisibilityMode.
func (r *Runtime) visibleLSN() uint64 {
	if r.visibilityMode == VisibilityCommitOverlay {
		return r.committedLSN.Load()
	}
	return r.appliedLSN.Load()
}

// clientWritesBlocked reads fenced before replicaOnly so UnfenceFollower
// (which sets replicaOnly before clearing fenced) never opens a window for
// primary writes on a follower.
func (r *Runtime) clientWritesBlocked() bool {
	return r.fenced.Load() || r.replicaOnly.Load()
}

// SetReplicationHook installs or clears the primary ReplicationHook.
// When clearing the hook on a buffered primary whose committed LSN exceeds its
// locally durable WAL LSN (C > D), it flushes the WAL off-lock before clearing
// hasHook so leaving BufferedPrimaryWAL never violates C <= D.
func (r *Runtime) SetReplicationHook(hook ReplicationHook) {
	if hook != nil {
		r.hookMu.Lock()
		r.repHook = hook
		r.hookDetaching.Store(false)
		r.hasHook.Store(true)
		r.hookMu.Unlock()
		return
	}

	r.hookMu.Lock()
	r.repHook = nil
	r.hookDetaching.Store(true)
	r.hookMu.Unlock()

	for range 2 {
		if r.wal == nil || r.closed.Load() || r.committedLSN.Load() <= r.DurableLSN() {
			break
		}
		if err := r.wal.Flush(); err != nil {
			if Classify(err) == ClassFatalStorage {
				r.latchHealthErr(err)
			}
			break
		}
		r.recordDurableCommitInWAL()
	}

	r.hookMu.Lock()
	if r.repHook == nil {
		r.hasHook.Store(false)
		r.hookDetaching.Store(false)
	}
	r.hookMu.Unlock()
}

func (r *Runtime) recordDurableCommitInWAL() {
	if r.wal == nil || r.closed.Load() || r.installing.Load() || r.wipedForInstall.Load() {
		return
	}
	if target := min(r.committedLSN.Load(), r.DurableLSN()); target > 0 {
		r.wal.RecordCommittedLSN(r.shardID, target)
	}
}

func (r *Runtime) getReplicationHook() ReplicationHook {
	r.hookMu.RLock()
	h := r.repHook
	r.hookMu.RUnlock()
	return h
}

// SetLifecycleObserver installs or clears the LifecycleObserver.
func (r *Runtime) SetLifecycleObserver(obs LifecycleObserver) {
	r.hookMu.Lock()
	r.observer = obs
	r.hookMu.Unlock()
}

func (r *Runtime) getLifecycleObserver() LifecycleObserver {
	r.hookMu.RLock()
	obs := r.observer
	r.hookMu.RUnlock()
	return obs
}

// SetReadCommitWaiter installs or clears the ReadCommitWaiter. Installing a
// non-nil waiter automatically enables CommitTracking.
func (r *Runtime) SetReadCommitWaiter(w ReadCommitWaiter) {
	r.waiterMu.Lock()
	r.readWaiter = w
	r.waiterMu.Unlock()
	if w != nil {
		r.commitTracking.Store(true)
	}
}

func (r *Runtime) getReadCommitWaiter() ReadCommitWaiter {
	r.waiterMu.RLock()
	w := r.readWaiter
	r.waiterMu.RUnlock()
	return w
}

// SetTail attaches or clears an optional replication TailPublisher.
func (r *Runtime) SetTail(tail TailPublisher) {
	r.tailMu.Lock()
	r.tail = tail
	r.hasTail.Store(tail != nil)
	r.tailMu.Unlock()
}

func (r *Runtime) getTail() TailPublisher {
	if !r.hasTail.Load() {
		return nil
	}
	r.tailMu.RLock()
	t := r.tail
	r.tailMu.RUnlock()
	return t
}

// SetTraceSink installs or clears the structured TraceSink.
func (r *Runtime) SetTraceSink(sink TraceSink) {
	r.tailMu.Lock()
	r.traceSink = sink
	r.hasTraceSink.Store(sink != nil)
	r.tailMu.Unlock()
}

func (r *Runtime) getTraceSink() TraceSink {
	if !r.hasTraceSink.Load() {
		return nil
	}
	r.tailMu.RLock()
	s := r.traceSink
	r.tailMu.RUnlock()
	return s
}

// emitTrace fires a deterministic BuggifyYield point before emitting a
// TraceEvent to the installed TraceSink (if any). Never called while holding
// Band 3 leaf locks.
func (r *Runtime) emitTrace(buggifyPoint, action string, recID RecordID, extra map[string]any) {
	if buggifyPoint != "" {
		sim.BuggifyYield(buggifyPoint)
	}
	sink := r.getTraceSink()
	if sink == nil {
		return
	}
	w := r.Watermarks()
	sink(TraceEvent{
		Action:     action,
		RecordID:   recID,
		Watermarks: w,
		Extra:      extra,
	})
}

// UnhealthyError returns the latched fatal storage error or active WAL/engine
// background fatal error, or nil when healthy.
func (r *Runtime) UnhealthyError() error {
	if r.hasHealthErr.Load() {
		r.applyStateMu.Lock()
		hErr := r.healthErr
		r.applyStateMu.Unlock()
		if hErr != nil {
			return hErr
		}
	}
	if r.wal != nil && r.wal.Halted() {
		if err := r.wal.HaltErr(); err != nil {
			return fmt.Errorf("%w: %w", ErrWALHalted, err)
		}
		return ErrWALHalted
	}
	if checker, ok := r.engine.(BackgroundErrorChecker); ok {
		if bgErr := checker.BackgroundError(); bgErr != nil {
			if ClassifyEngineOp(r.engine, bgErr) == ClassFatalStorage {
				r.latchHealthErr(bgErr)
				return bgErr
			}
		}
	}
	return nil
}

// RecordReadError classifies a read-path error using ClassifyRead. Per
// shard/doc.go, reads only latch health when the error is explicitly
// ClassFatalStorage; unrecognized errors default to ClassCallerValidation.
func (r *Runtime) RecordReadError(err error) ErrorClass {
	if err == nil {
		return ClassNone
	}
	sim.BuggifyYield("shard.read.before_record")
	class := ClassifyRead(r.engine, err)
	if class == ClassFatalStorage {
		r.latchHealthErr(err)
		r.emitTrace("shard.read.fatal", "ReadFatalError", RecordID{}, map[string]any{"err": err.Error()})
		return class
	}
	if class == ClassCallerValidation {
		r.emitTrace("shard.read.validation", "ReadValidationError", RecordID{}, map[string]any{"err": err.Error()})
	}
	return class
}

// RecordEngineOpError classifies an error from Apply, Checkpoint, or Recover
// using ClassifyEngineOp and latches health ONLY on ClassFatalStorage.
func (r *Runtime) RecordEngineOpError(err error) ErrorClass {
	if err == nil {
		return ClassNone
	}
	class := ClassifyEngineOp(r.engine, err)
	if class == ClassFatalStorage {
		r.latchHealthErr(err)
	}
	return class
}

func (r *Runtime) latchHealthErr(err error) {
	if err == nil {
		return
	}
	r.applyStateMu.Lock()
	if r.healthErr == nil {
		r.healthErr = err
		r.hasHealthErr.Store(true)
	}
	r.applyStateMu.Unlock()
	r.broadcastCommitWaiters()
	r.broadcastApplyWaiters()
}

// clearHealthErrOnInstallComplete clears ONLY the shard-local latched health
// error at the very end of a completed snapshot install (strictly after cut
// verification and install marker removal). Shared-WAL halt (wal.Halted()) is
// checked live in UnhealthyError and is NEVER cleared by one shard's install.
func (r *Runtime) clearHealthErrOnInstallComplete() {
	r.applyStateMu.Lock()
	r.healthErr = nil
	r.hasHealthErr.Store(false)
	r.applyStateMu.Unlock()
}

// WithEngine runs fn while pinning the engine open against concurrent
// WipeForInstall, ResetFromSnapshot, and Close.
func (r *Runtime) WithEngine(fn func(Engine) error) error {
	r.applyStateMu.Lock()
	if r.closed.Load() || r.closing.Load() {
		r.applyStateMu.Unlock()
		return ErrClosed
	}
	if r.needsCatchup.Load() || r.installing.Load() {
		r.applyStateMu.Unlock()
		return ErrNeedsCatchup
	}
	if r.opPauseCount > 0 || r.wiping.Load() {
		r.applyStateMu.Unlock()
		return ErrFenced
	}
	if !r.fenced.Load() && !r.replicaOnly.Load() {
		if r.visibleLSN() < r.unfenceFloor.Load() {
			r.applyStateMu.Unlock()
			return ErrFenced
		}
	}
	r.opActive++
	r.applyStateMu.Unlock()

	defer func() {
		r.applyStateMu.Lock()
		r.opActive--
		if r.opActive == 0 {
			r.applyCond.Broadcast()
		}
		r.applyStateMu.Unlock()
	}()

	return fn(r.engine)
}

// WithEnginePinned runs fn while pinning the engine open against concurrent
// WipeForInstall, ResetFromSnapshot, and Close without rejecting fenced or
// follower-only shards. When wait is true, it waits out any active
// PauseAndDrainOps; when wait is false, it returns ErrFenced immediately if ops
// are paused.
func (r *Runtime) WithEnginePinned(wait bool, fn func(Engine) error) error {
	r.applyStateMu.Lock()
	if wait {
		for r.opPauseCount > 0 && !r.closed.Load() && !r.closing.Load() {
			r.applyCond.Wait()
		}
	} else if r.opPauseCount > 0 {
		r.applyStateMu.Unlock()
		return ErrFenced
	}
	if r.closed.Load() || r.closing.Load() {
		r.applyStateMu.Unlock()
		return ErrClosed
	}
	if r.needsCatchup.Load() || r.installing.Load() {
		r.applyStateMu.Unlock()
		return ErrNeedsCatchup
	}
	r.opActive++
	r.applyStateMu.Unlock()

	defer func() {
		r.applyStateMu.Lock()
		r.opActive--
		if r.opActive == 0 {
			r.applyCond.Broadcast()
		}
		r.applyStateMu.Unlock()
	}()

	return fn(r.engine)
}

// WithReclaim runs fn while holding RuntimeReclaim so engine-specific snapshot
// pin/cut helpers serialize cleanly against ReclaimWAL, WipeForInstall,
// ResetFromSnapshot, AbortSnapshotInstall, and Close.
func (r *Runtime) WithReclaim(fn func() error) error {
	r.reclaimMu.Lock()
	defer r.reclaimMu.Unlock()
	return fn()
}

// AdvanceCheckpointLSN monotonically raises the runtime's published checkpoint
// watermark K (used when a snapshot pin performs a fallback checkpoint cut
// under WithReclaim).
func (r *Runtime) AdvanceCheckpointLSN(lsn uint64) {
	r.advanceCheckpointLSN(lsn)
}

// PauseAndDrainOps blocks new WithEngine calls and waits for in-flight calls
// to finish. Callers MUST invoke PauseAndDrainOps BEFORE acquiring reclaimMu
// or applyMu so in-flight engine ops never deadlock on Band 1 locks.
func (r *Runtime) PauseAndDrainOps() {
	r.applyStateMu.Lock()
	r.opPauseCount++
	for r.opActive > 0 {
		r.applyCond.Wait()
	}
	r.applyStateMu.Unlock()
}

// ResumeOps releases one PauseAndDrainOps hold.
func (r *Runtime) ResumeOps() {
	r.applyStateMu.Lock()
	if r.opPauseCount > 0 {
		r.opPauseCount--
	}
	if r.opPauseCount == 0 {
		r.applyCond.Broadcast()
	}
	r.applyStateMu.Unlock()
}

// PinWAL pins WAL retention at fromLSN (lowering the effective reclaim floor F
// to at most fromLSN) until the returned idempotent unpin function is called.
func (r *Runtime) PinWAL(fromLSN uint64) func() {
	var coordUnpin func()
	if r.walCoord != nil {
		coordUnpin = r.walCoord.PinShard(r.shardID, fromLSN)
	}
	r.snapPinsMu.Lock()
	r.nextPinID++
	id := r.nextPinID
	r.snapPins[id] = walPinEntry{
		fromLSN: fromLSN,
		unpin:   coordUnpin,
	}
	r.recomputeMinPinLocked()
	// Lower in-memory F under snapPinsMu so concurrent ReclaimWAL floor stores
	// serialize with live pins and never overwrite a lower pin floor.
	if fromLSN > 0 {
		for {
			cur := r.reclaimFloor.Load()
			if cur == 0 || cur <= fromLSN {
				break
			}
			if r.reclaimFloor.CompareAndSwap(cur, fromLSN) {
				break
			}
		}
	}
	r.snapPinsMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			r.snapPinsMu.Lock()
			entry, ok := r.snapPins[id]
			if ok {
				delete(r.snapPins, id)
				r.recomputeMinPinLocked()
			}
			r.snapPinsMu.Unlock()
			if ok && entry.unpin != nil {
				entry.unpin()
			}
			if ok {
				r.markDirty()
			}
		})
	}
}

// MinActivePinLSN returns the lowest active non-zero WAL pin LSN, or 0 if none.
func (r *Runtime) MinActivePinLSN() uint64 {
	return r.minPinLSN.Load()
}

func (r *Runtime) recomputeMinPinLocked() {
	var minLSN uint64
	for _, e := range r.snapPins {
		if e.fromLSN == 0 {
			continue
		}
		if minLSN == 0 || e.fromLSN < minLSN {
			minLSN = e.fromLSN
		}
	}
	r.minPinLSN.Store(minLSN)
}

func (r *Runtime) broadcastCommitWaiters() {
	r.commitWaitMu.Lock()
	close(r.commitWaitCh)
	r.commitWaitCh = make(chan struct{})
	r.commitWaitMu.Unlock()
}

func (r *Runtime) broadcastApplyWaiters() {
	r.commitWaitMu.Lock()
	close(r.applyWaitCh)
	r.applyWaitCh = make(chan struct{})
	r.commitWaitMu.Unlock()
}

func (r *Runtime) markDirty() {
	if r.dirtySet != nil {
		r.dirtySet.MarkDirty(r.shardID)
	}
}

func (r *Runtime) maybeNotifyStagingPressure() {
	if r.onStagingPressure == nil || r.stagingPressureBytes <= 0 {
		return
	}
	if r.engine.Staging().Bytes() >= r.stagingPressureBytes {
		r.onStagingPressure()
	}
}

func (r *Runtime) advanceWALLastLSN(lsn uint64) {
	for {
		cur := r.walLastLSN.Load()
		if lsn <= cur || r.walLastLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func (r *Runtime) advanceCommittedLSN(lsn uint64) bool {
	for {
		cur := r.committedLSN.Load()
		if lsn <= cur {
			return false
		}
		if r.committedLSN.CompareAndSwap(cur, lsn) {
			return true
		}
	}
}

func (r *Runtime) advanceAppliedLSN(lsn uint64) bool {
	for {
		cur := r.appliedLSN.Load()
		if lsn <= cur {
			return false
		}
		if r.appliedLSN.CompareAndSwap(cur, lsn) {
			return true
		}
	}
}

func (r *Runtime) advancePersistedLSN(lsn uint64) {
	for {
		cur := r.persistedLSN.Load()
		if lsn <= cur || r.persistedLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func (r *Runtime) advanceCheckpointLSN(lsn uint64) {
	bound := min(r.appliedLSN.Load(), r.PersistedCommittedLSN())
	if r.wal != nil {
		bound = min(bound, r.DurableLSN())
	}
	if lsn > bound {
		lsn = bound
	}
	for {
		cur := r.checkpointLSN.Load()
		if lsn <= cur || r.checkpointLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func (r *Runtime) advanceReplayStartLSN(lsn uint64) {
	for {
		cur := r.replayStart.Load()
		if lsn <= cur || r.replayStart.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func nextFloorLSN(k uint64) uint64 {
	if k == math.MaxUint64 {
		return math.MaxUint64
	}
	return k + 1
}

// TrackFlush spawns fn in a background goroutine tracked by Runtime.Close's
// flushWG quiesce barrier. Returns false without spawning fn if Close has
// already started.
func (r *Runtime) TrackFlush(fn func()) bool {
	r.applyStateMu.Lock()
	if r.closing.Load() || r.closed.Load() {
		r.applyStateMu.Unlock()
		return false
	}
	r.flushWG.Add(1)
	r.applyStateMu.Unlock()
	go func() {
		defer r.flushWG.Done()
		fn()
	}()
	return true
}

// Close stops background workers BEFORE acquiring reclaimMu/applyMu (Queue's
// deadlock-free order), fences the shard, drains in-flight ops, stages, and
// apply calls, unpins active WAL pins, closes the engine, unregisters from
// WALCoord (without closing the shared WAL), and invokes Observer.OnClosed.
func (r *Runtime) Close() error {
	notifyClosed := false
	defer func() {
		if notifyClosed {
			if obs := r.getLifecycleObserver(); obs != nil {
				obs.OnClosed()
			}
		}
	}()

	r.closing.Store(true)

	r.applyStateMu.Lock()
	r.applyCond.Broadcast()
	r.applyStateMu.Unlock()

	r.unfenceMu.Lock()
	r.fenced.Store(true)
	r.stageGen.Add(1)
	if !r.fenceChClosed {
		close(r.fenceCh)
		r.fenceChClosed = true
	}
	r.unfenceMu.Unlock()

	r.broadcastCommitWaiters()
	r.broadcastApplyWaiters()

	// Stop background applier and any in-flight flush workers BEFORE acquiring
	// reclaimMu/applyMu so a worker waiting on locks can never deadlock Close.
	sim.BuggifyYield("shard.close.before_stop")
	r.emitTrace("shard.close.stop_workers", "QuiesceStart", RecordID{}, nil)
	if r.applyStopCh != nil {
		r.applyStopOnce.Do(func() {
			close(r.applyStopCh)
		})
		<-r.applyDoneCh
	}
	r.flushWG.Wait()

	// Drain in-flight WithEngine ops BEFORE acquiring reclaimMu/applyMu.
	r.PauseAndDrainOps()
	defer r.ResumeOps()

	// Drain in-flight WAL stagers before closing engine.
	r.stageMu.Lock()
	r.stageMu.Unlock() //nolint:staticcheck // intentional barrier draining in-flight WAL staging

	// Pause and drain any direct StepApply/DrainApply caller BEFORE locking
	// reclaimMu/applyMu so Close never holds applyMu while waiting on apply.
	r.PauseAndDrainApply()
	defer r.ResumeApply()

	sim.BuggifyYield("shard.close.before_quiesced")
	r.emitTrace("shard.close.quiesced", "QuiesceDrainDone", RecordID{}, nil)

	r.reclaimMu.Lock()
	defer r.reclaimMu.Unlock()
	r.applyMu.Lock()
	defer r.applyMu.Unlock()

	if !r.closed.CompareAndSwap(false, true) {
		return nil
	}

	r.snapPinsMu.Lock()
	remainingUnpins := make([]func(), 0, len(r.snapPins))
	for _, entry := range r.snapPins {
		if entry.unpin != nil {
			remainingUnpins = append(remainingUnpins, entry.unpin)
		}
	}
	clear(r.snapPins)
	r.minPinLSN.Store(0)
	r.snapPinsMu.Unlock()
	for _, unpin := range remainingUnpins {
		unpin()
	}

	sim.BuggifyYield("shard.close.before_engine_close")
	closeErr := r.engine.Close()
	r.emitTrace("shard.close.engine_closed", "CloseEngine", RecordID{}, nil)

	if r.walCoord != nil && r.walRegistered.Swap(false) {
		r.reclaimFloor.Store(0)
		r.walCoord.UnregisterShard(r.shardID)
	}
	if r.dirtySet != nil {
		r.dirtySet.Remove(r.shardID)
	}
	notifyClosed = true

	return closeErr
}

func contextCauseOrErr(ctx context.Context) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return ctx.Err()
}

func wrapOutcomeUnknown(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrMutationOutcomeUnknown) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrMutationOutcomeUnknown, err)
}
