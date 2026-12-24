package shard

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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

// QuarantineMarkerStore preserves local files when the WAL cannot account for
// their contents.  its marker lets the next process finish moving the files
// after a crash.
type QuarantineMarkerStore interface {
	HasQuarantineMarker() (bool, error)
	WriteQuarantineMarker() error
	RemoveQuarantineMarker() error
	QuarantineLocal(markerLSN, walLSN uint64) error
}

// SnapshotInstallVerifier checks the installed snapshot against expectedLSN.
// a mismatch must stop the install before the WAL reset.
type SnapshotInstallVerifier interface {
	VerifyInstalledSnapshot(ctx context.Context, expectedLSN uint64) (coveredLSN uint64, err error)
}

// SnapshotInstallAborter discards incomplete files but keeps the install
// marker so the next process rejects them.
type SnapshotInstallAborter interface {
	AbortSnapshotInstall() error
}

// OutcomeProvider reports the result for a specific record.  truncation can
// assign its LSN to another write.
type OutcomeProvider interface {
	OutcomeFor(id RecordID) (delivered bool, err error)
}

// TailPublisher receives primary records for live replication.
type TailPublisher interface {
	Publish(rec wal.Record)
}

// walAdmissionSource is optionally implemented by *wal.NodeWALCoordinator to
// expose lock-free node disk-full and WAL-pending admission state without
// allocating or type-asserting on the write hot path.
type walAdmissionSource interface {
	DiskFull() bool
	MaxWALPendingBytes() int64
	WALPendingBytes() int64
}

// walPendingBytesSource is optionally implemented by *wal.WAL to expose
// lock-free pending WAL bytes for standalone shards without WALCoord.
type walPendingBytesSource interface {
	PendingBytes() int64
}

// LocalCommitPolicy controls how standalone (non-commit-tracked) writes persist
// their local commit watermark to the WAL.
type LocalCommitPolicy uint8

const (
	// LocalCommitDeferred leaves commit persistence to periodic syncs or
	// checkpoints (the default for replicated/deferred-apply shards).
	// When ApplyNeedsPersistedCommit is enabled without ApplyModeExternalPersist,
	// Finish still persists the local commit per write so apply can proceed.
	LocalCommitDeferred LocalCommitPolicy = iota
	// LocalCommitPersist explicitly persists the commit watermark when Finish
	// commits a local write (and during recovery when commit tracking is off).
	LocalCommitPersist
	// LocalCommitInWAL piggybacks the local commit watermark into the record's
	// WAL batch so one sync covers both (also enables recovery persistence when
	// commit tracking is off).
	LocalCommitInWAL
)

// String returns the human-readable name of p.
func (p LocalCommitPolicy) String() string {
	switch p {
	case LocalCommitDeferred:
		return "Deferred"
	case LocalCommitPersist:
		return "Persist"
	case LocalCommitInWAL:
		return "InWAL"
	default:
		return fmt.Sprintf("LocalCommitPolicy(%d)", uint8(p))
	}
}

// ApplyMode selects who drives Staging.Apply for committed records.
type ApplyMode uint8

const (
	// ApplyModeBackground runs a background applier goroutine triggered on
	// commit (the default).
	ApplyModeBackground ApplyMode = iota
	// ApplyModeManual disables the background applier; the caller drives
	// StepApply / DrainApply directly.
	ApplyModeManual
	// ApplyModeExternalPersist runs a background applier goroutine that waits
	// for an external owner (e.g. cluster.Node) to persist WAL commits and call
	// NotifyPersistedCommit before applying records.
	ApplyModeExternalPersist
)

// String returns the human-readable name of m.
func (m ApplyMode) String() string {
	switch m {
	case ApplyModeBackground:
		return "Background"
	case ApplyModeManual:
		return "Manual"
	case ApplyModeExternalPersist:
		return "ExternalPersist"
	default:
		return fmt.Sprintf("ApplyMode(%d)", uint8(m))
	}
}

// RuntimeConfig supplies the engine, WAL and commit rules for one shard.
type RuntimeConfig struct {
	ShardID                   uint32
	RecordType                wal.RecordType
	VisibilityMode            VisibilityMode
	ApplyNeedsPersistedCommit bool
	// AllowPrimaryApplyBeforeCommit lets the run primary change hot slabs before WAL commit.
	// when ReplicaOnly == false, AdvancePrimaryAppliedLSN can advance the applied LSN
	// past the committed LSN up to the staged LSN (A <= S).  followers (ReplicaOnly == true)
	// must keep A <= C so they never apply an uncommitted record.
	AllowPrimaryApplyBeforeCommit bool
	// ApplyMode selects background apply, caller-driven manual apply, or
	// externally persisted commit apply.
	ApplyMode ApplyMode

	Engine   Engine
	WAL      *wal.WAL
	WALCoord *wal.NodeWALCoordinator
	// WALFS and WALOpts allow OpenRuntime to open and own a standalone private
	// *wal.WAL when WAL and WALCoord are both nil. Runtime.Close closes an owned
	// WAL (unless AbandonWALAfterCrash was called).
	WALFS   sys.FileStore
	WALOpts []wal.Option
	// OnWALOpened is invoked after the WAL is resolved or opened and strictly
	// before recoverOnOpen runs (allowing engines to inspect persisted WAL state
	// before initializing off-heap indexes).
	OnWALOpened func(w *wal.WAL) error
	// OnRuntimeCreated is invoked once after *Runtime is constructed and before
	// recoverOnOpen runs so engine callbacks invoked during recovery can inspect
	// runtime state safely.
	OnRuntimeCreated func(r *Runtime)
	Clock            sys.Clock
	Logger           *slog.Logger
	DirtySet         *DirtySet
	Observer         LifecycleObserver

	Term uint64
	// AllowZeroInitialTerm keeps Term at 0 on a brand-new shard when cfg.Term == 0
	// instead of defaulting to 1.
	AllowZeroInitialTerm bool
	StartFenced          bool
	// CommitTracking makes Finish wait for the replicator.  a local WAL sync
	// alone cannot confirm a replicated write.
	CommitTracking bool
	// LocalCommitPolicy selects how standalone local commits are persisted.
	LocalCommitPolicy LocalCommitPolicy

	// OnStagingPressure signals the node to free overlay space early.  it
	// must return without waiting for a WAL sync.
	OnStagingPressure    func()
	StagingPressureBytes int64
	// ReplayDrainBytes limits how many committed bytes accumulate during
	// replay.  zero disables incremental apply.
	ReplayDrainBytes int64

	// ApplierMinBackoff and ApplierMaxBackoff bound the delay between
	// retries.
	ApplierMinBackoff time.Duration
	ApplierMaxBackoff time.Duration
	// StalledThreshold sets how many consecutive retries trigger
	// ApplyStalled.  zero reports the first retry.
	StalledThreshold int

	// NodeID identifies the source of events sent to TraceSink.
	NodeID    string
	TraceSink TraceSink

	// DiskFull optionally signals node-level disk headroom exhaustion for
	// standalone shards without a WALCoord.
	DiskFull *atomic.Bool
	// MaxWALPendingBytes optionally caps pending WAL bytes before primary
	// writes are rejected with OverloadWALPending. Zero falls back to
	// WALCoord.MaxWALPendingBytes() when available.
	MaxWALPendingBytes int64
	// AdmissionWALPendingFn optionally supplies pending WAL bytes for
	// standalone shards or tests when WALCoord is nil.
	AdmissionWALPendingFn func() int64
}

type walPinEntry struct {
	fromLSN uint64
	unpin   func()
}

// Runtime owns the WAL and the commit point for one
// shard.  internal/lockrank/ranks.go defines the lock order shared with the
// engines.
type Runtime struct {
	shardID                       uint32
	recordType                    wal.RecordType
	visibilityMode                VisibilityMode
	applyNeedsPersistedCommit     bool
	allowPrimaryApplyBeforeCommit bool
	externalCommitPersist         bool
	engine                        Engine
	bgErrChecker                  BackgroundErrorChecker
	wal                           *wal.WAL
	walCoord                      *wal.NodeWALCoordinator
	ownWAL                        bool
	abandonedWAL                  atomic.Bool
	clock                         sys.Clock
	logger                        *slog.Logger
	dirtySet                      *DirtySet
	onStagingPressure             func()
	stagingPressureBytes          int64
	replayDrainBytes              int64
	applierMinBackoff             time.Duration
	applierMaxBackoff             time.Duration
	stalledThreshold              int
	autoPersist                   bool
	autoPersistInWAL              bool
	disableBackgroundApplier      bool
	nodeID                        string
	beforeBackgroundApply         atomic.Pointer[func()]
	afterBackgroundApply          atomic.Pointer[func()]

	// Lock-free write admission controls and counters.
	diskFull                    *atomic.Bool
	maxWALPendingBytes          int64
	admissionWALPendingFn       func() int64
	admissionSrc                walAdmissionSource
	walPendingSrc               walPendingBytesSource
	admissionRejectedDiskFull   atomic.Uint64
	admissionRejectedWALPending atomic.Uint64

	// take these locks before engine locks to keep checkpoint and install in
	// the same order.
	reclaimMu lockrank.ContextMutex[lockrank.RuntimeReclaim]
	applyMu   lockrank.Mutex[lockrank.RuntimeApply]

	// Stage runs under the engine ordering lock.  taking that lock again
	// under stageMu would deadlock.
	stageMu lockrank.RWMutex[lockrank.RuntimeStage]

	// release the locks below before calling the engine or waiting for disk
	// I/O.
	applyStateMu                lockrank.Mutex[lockrank.RuntimeApplyState]
	applyCond                   *sync.Cond
	opPauseCount                atomic.Int32
	applyPauseCount             int
	applyPauseSeq               uint64
	applyInFlight               int
	applyRunning                bool
	applyRunningAtomic          atomic.Bool
	applyNeedRetry              bool
	applyLastStalled            bool
	applyWaitingOnStage         bool
	applyLastIsValidation       bool
	applyLastErr                error
	applyValidationCommittedLSN uint64
	applyValidationAppliedLSN   uint64
	applyValidationResetGen     uint64
	healthErr                   error
	sharedFlush                 *sharedFlushWait
	// followerStageActive is true between StageReplicated/AppendReplicated's
	// WAL append and staging.Add completing; followerStageBarrierWaiters blocks
	// new StageReplicated/AppendReplicated entrants while Fence, Unfence, or
	// AppendTermBarrier drains active follower staging; inFlightWaitDurable
	// counts goroutines currently blocked inside WaitReplicatedDurable;
	// stagedDrainWaiters blocks new StageReplicated/AppendReplicated calls
	// while Truncate/RebuildFromWAL drains active WaitReplicatedDurable and
	// inFlightStagingOp callers. Guarded by applyStateMu and signaled via
	// applyCond.
	followerStageActive          bool
	followerStageActiveAtomic    atomic.Bool
	followerStageBarrierWaiters  int
	followerStageBarrierActive   atomic.Int32
	followerStageFloorLSN        atomic.Uint64
	lastTracedFollowerDurableLSN atomic.Uint64
	inFlightWaitDurable          int
	inFlightStagingOp            atomic.Int64
	stagedDrainWaiters           int
	stagedDrainActive            atomic.Int32

	// Isolate opActive on its own cache line so atomic engine pins in
	// BeginEngineOp/EndEngineOp do not false-share with applyStateMu.
	_        [56]byte
	opActive atomic.Int64
	_        [56]byte

	commitWaitMu lockrank.Mutex[lockrank.RuntimeCommitWait]
	commitWaitCh chan struct{}
	// commitWaitTaken is true when a commit waiter has read commitWaitCh since
	// the last broadcast.  an atomic fast-path check skips commitWaitMu on
	// primary commits that have no commit waiters.
	commitWaitTaken atomic.Bool

	// applyWaitMu guards the LSN-targeted min-heap of waitVisible callers.
	// applyWaiterCount allows notifyApplyWaiters/broadcastApplyWaiters to skip
	// the lock completely when no waiter is parked.
	// applyWaiterPool is per-Runtime so pooled channels never cross
	// testing/synctest bubbles or shard lifecycles.
	applyWaitMu      lockrank.Mutex[lockrank.RuntimeApplyWait]
	applyWaiterCount atomic.Int32
	applyWaiters     []*applyWaiter
	applyWaiterPool  sync.Pool

	unfenceMu     lockrank.Mutex[lockrank.RuntimeUnfence]
	fenceCh       chan struct{}
	fenceChClosed bool
	escalating    bool
	escalateDone  chan struct{}
	rebuilding    bool
	rebuildDone   chan struct{}

	// healthMu is a strict leaf lock guarding healthCh/healthChClosed; never
	// acquire any other lock while using healthMu.
	healthMu       lockrank.Mutex[lockrank.RuntimeHealth]
	healthCh       chan struct{}
	healthChClosed bool

	hookMu   lockrank.RWMutex[lockrank.RuntimeHook]
	repHook  ReplicationHook
	observer LifecycleObserver

	waiterMu   lockrank.RWMutex[lockrank.RuntimeWaiter]
	readWaiter ReadCommitWaiter

	tailMu    lockrank.RWMutex[lockrank.RuntimeTail]
	tail      TailPublisher
	traceSink TraceSink

	snapPinsMu lockrank.Mutex[lockrank.RuntimeSnapPins]
	nextPinID  uint64
	snapPins   map[uint64]walPinEntry
	minPinLSN  atomic.Uint64

	applyWakeCh   chan struct{}
	applyStopCh   chan struct{}
	applyDoneCh   chan struct{}
	applyStopOnce sync.Once
	applyPaused   atomic.Int32
	flushWG       sync.WaitGroup

	term            atomic.Uint64
	stageGen        atomic.Uint64
	resetGen        atomic.Uint64
	historyResetGen atomic.Uint64
	resetting       atomic.Bool
	quorumLSN       atomic.Uint64
	committedLSN    atomic.Uint64
	appliedLSN      atomic.Uint64
	persistedLSN    atomic.Uint64
	checkpointLSN   atomic.Uint64
	replayStart     atomic.Uint64
	reclaimFloor    atomic.Uint64
	stagedLSN       atomic.Uint64
	walLastLSN      atomic.Uint64
	unfenceFloor    atomic.Uint64

	commitTracking       atomic.Bool
	hasQuorumLSN         atomic.Bool
	fenced               atomic.Bool
	replicaOnly          atomic.Bool
	needsCatchup         atomic.Bool
	kept                 atomic.Pointer[KeptData]
	walRegistered        atomic.Bool
	installing           atomic.Bool
	wiping               atomic.Bool
	wipedForInstall      atomic.Bool
	closing              atomic.Bool
	closed               atomic.Bool
	applyStalled         atomic.Bool
	hasHealthErr         atomic.Bool
	hasHook              atomic.Bool
	hookDetaching        atomic.Bool
	walDelayDropping     atomic.Bool
	hasTraceSink         atomic.Bool
	hasTail              atomic.Bool
	rebuildingFlag       atomic.Bool
	followerRebuildDepth atomic.Int32
}

var _ Log = (*Runtime)(nil)

func defaultLogger(l *slog.Logger) *slog.Logger {
	if l != nil {
		return l
	}
	return slog.Default()
}

func (r *Runtime) log() *slog.Logger {
	return defaultLogger(r.logger)
}

// OpenRuntime recovers the shard before starting the apply worker so live
// writes cannot overtake replay.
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
	if cfg.VisibilityMode > VisibilityPrimaryPreCommit {
		return nil, fmt.Errorf("statestore/shard: invalid VisibilityMode %d", cfg.VisibilityMode)
	}
	if cfg.VisibilityMode == VisibilityPrimaryPreCommit {
		cfg.AllowPrimaryApplyBeforeCommit = true
	}
	if cfg.LocalCommitPolicy > LocalCommitInWAL {
		return nil, fmt.Errorf("statestore/shard: invalid LocalCommitPolicy %d", cfg.LocalCommitPolicy)
	}
	if cfg.ApplyMode > ApplyModeExternalPersist {
		return nil, fmt.Errorf("statestore/shard: invalid ApplyMode %d", cfg.ApplyMode)
	}
	if cfg.AllowPrimaryApplyBeforeCommit && (cfg.ApplyNeedsPersistedCommit || cfg.ApplyMode == ApplyModeExternalPersist) {
		return nil, fmt.Errorf("statestore/shard: AllowPrimaryApplyBeforeCommit cannot be combined with ApplyNeedsPersistedCommit or ApplyModeExternalPersist")
	}
	if cfg.WAL != nil && cfg.WALCoord != nil && cfg.WAL != cfg.WALCoord.WAL() {
		return nil, fmt.Errorf("statestore/shard: RuntimeConfig.WAL does not match WALCoord.WAL()")
	}
	if cfg.WALFS != nil && (cfg.WAL != nil || cfg.WALCoord != nil) {
		return nil, fmt.Errorf("statestore/shard: RuntimeConfig.WALFS cannot be combined with WAL or WALCoord")
	}

	clk := cfg.Clock
	if clk == nil {
		clk = sys.NewRealClock()
	}
	w := ResolveWAL(cfg.WAL, cfg.WALCoord)
	if cfg.ApplyMode == ApplyModeExternalPersist {
		if !cfg.ApplyNeedsPersistedCommit {
			return nil, fmt.Errorf("statestore/shard: ApplyModeExternalPersist requires ApplyNeedsPersistedCommit")
		}
		if w == nil && cfg.WALFS == nil {
			return nil, fmt.Errorf("statestore/shard: ApplyModeExternalPersist requires a WAL")
		}
		if cfg.LocalCommitPolicy != LocalCommitDeferred {
			return nil, fmt.Errorf("statestore/shard: ApplyModeExternalPersist conflicts with LocalCommitPolicy %s", cfg.LocalCommitPolicy)
		}
	}
	ownWAL := false
	if w == nil && cfg.WALCoord == nil && cfg.WALFS != nil {
		walOpts := cfg.WALOpts
		if cfg.Logger != nil {
			walOpts = make([]wal.Option, 0, 1+len(cfg.WALOpts))
			walOpts = append(walOpts, wal.WithLogger(cfg.Logger))
			walOpts = append(walOpts, cfg.WALOpts...)
		}
		var err error
		w, err = wal.Open(cfg.WALFS, walOpts...)
		if err != nil {
			return nil, err
		}
		ownWAL = true
	}
	if cfg.OnWALOpened != nil {
		if err := cfg.OnWALOpened(w); err != nil {
			if ownWAL && w != nil {
				_ = w.Close()
			}
			return nil, err
		}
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

	bgErrChecker, _ := cfg.Engine.(BackgroundErrorChecker)
	r := &Runtime{
		shardID:                       cfg.ShardID,
		recordType:                    recType,
		visibilityMode:                cfg.VisibilityMode,
		applyNeedsPersistedCommit:     cfg.ApplyNeedsPersistedCommit,
		allowPrimaryApplyBeforeCommit: cfg.AllowPrimaryApplyBeforeCommit,
		externalCommitPersist:         cfg.ApplyMode == ApplyModeExternalPersist,
		engine:                        cfg.Engine,
		bgErrChecker:                  bgErrChecker,
		wal:                           w,
		walCoord:                      cfg.WALCoord,
		ownWAL:                        ownWAL,
		clock:                         clk,
		logger:                        cfg.Logger,
		dirtySet:                      cfg.DirtySet,
		observer:                      cfg.Observer,
		onStagingPressure:             cfg.OnStagingPressure,
		stagingPressureBytes:          cfg.StagingPressureBytes,
		replayDrainBytes:              cfg.ReplayDrainBytes,
		applierMinBackoff:             minBackoff,
		applierMaxBackoff:             maxBackoff,
		stalledThreshold:              stalledThreshold,
		autoPersist:                   cfg.LocalCommitPolicy == LocalCommitPersist || cfg.LocalCommitPolicy == LocalCommitInWAL,
		autoPersistInWAL:              cfg.LocalCommitPolicy == LocalCommitInWAL,
		disableBackgroundApplier:      cfg.ApplyMode == ApplyModeManual,
		nodeID:                        cfg.NodeID,
		diskFull:                      cfg.DiskFull,
		maxWALPendingBytes:            cfg.MaxWALPendingBytes,
		admissionWALPendingFn:         cfg.AdmissionWALPendingFn,
		traceSink:                     cfg.TraceSink,
		commitWaitCh:                  make(chan struct{}),
		fenceCh:                       fenceCh,
		fenceChClosed:                 fenceChClosed,
		healthCh:                      make(chan struct{}),
		snapPins:                      make(map[uint64]walPinEntry),
	}
	r.applyCond = sync.NewCond(&r.applyStateMu)
	r.followerStageFloorLSN.Store(math.MaxUint64)
	r.applyWaiterPool.New = func() any {
		return &applyWaiter{
			ch:  make(chan struct{}, 1),
			idx: -1,
		}
	}
	if cfg.WALCoord != nil {
		if src, ok := any(cfg.WALCoord).(walAdmissionSource); ok {
			r.admissionSrc = src
		}
	}
	if w != nil {
		if src, ok := any(w).(walPendingBytesSource); ok {
			r.walPendingSrc = src
		}
	}
	r.hasTraceSink.Store(cfg.TraceSink != nil)
	r.commitTracking.Store(cfg.CommitTracking)
	r.fenced.Store(cfg.StartFenced)
	if cfg.Term > 0 {
		r.term.Store(cfg.Term)
	} else if !cfg.AllowZeroInitialTerm {
		r.term.Store(1)
	}

	if cfg.OnRuntimeCreated != nil {
		cfg.OnRuntimeCreated(r)
	}

	if err := r.recoverOnOpen(ctx); err != nil {
		if r.walCoord != nil && r.walRegistered.Load() {
			r.walCoord.UnregisterShard(r.shardID)
			r.walRegistered.Store(false)
			r.reclaimFloor.Store(0)
		}
		if r.ownWAL && r.wal != nil {
			_ = r.wal.Close()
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

// ResolveWAL uses the coordinator's WAL when the caller supplies no WAL.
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

// HasWAL reports whether a WAL is attached to this runtime.
func (r *Runtime) HasWAL() bool { return r.wal != nil }

// AdmissionRejectCounts returns cumulative primary-write admission rejections
// caused by node disk-full and WAL-pending backpressure, respectively.
func (r *Runtime) AdmissionRejectCounts() (diskFull, walPending uint64) {
	return r.admissionRejectedDiskFull.Load(), r.admissionRejectedWALPending.Load()
}

// WALPerShardLSN reports whether the attached WAL uses per-shard monotonic LSNs.
func (r *Runtime) WALPerShardLSN() bool {
	if r.wal == nil {
		return false
	}
	return r.wal.PerShardLSN()
}

// WALStats returns a point-in-time snapshot of WAL metrics (zero value if no WAL).
func (r *Runtime) WALStats() wal.Stats {
	if r.wal == nil {
		return wal.Stats{}
	}
	return r.wal.Stats()
}

// WALExcessSealedMaxLSN returns the highest non-superseded LSN for this shard
// in excess sealed WAL segments pushing total WAL bytes above keepBytes.
func (r *Runtime) WALExcessSealedMaxLSN(keepBytes int64) uint64 {
	if r.wal == nil {
		return 0
	}
	return r.wal.ShardExcessSealedMaxLSN(r.shardID, keepBytes)
}

// WALRetainedBytes returns total on-disk WAL bytes currently attributed to this shard.
func (r *Runtime) WALRetainedBytes() int64 {
	if r.wal == nil {
		return 0
	}
	return r.wal.ShardRetainedBytes(r.shardID)
}

// WALSealActiveSegment seals the active WAL segment so subsequent reclaim passes
// can reclaim it once checkpoints advance.
func (r *Runtime) WALSealActiveSegment() error {
	if r.closed.Load() || r.closing.Load() {
		return ErrClosed
	}
	if r.wal == nil {
		return nil
	}
	err := r.wal.SealActiveSegment()
	if err != nil && Classify(err) == ClassFatalStorage {
		r.latchHealthErr(err)
	}
	return err
}

// WALPinnedSegments returns the number of sealed WAL segments pinned at the last reclaim.
func (r *Runtime) WALPinnedSegments() int {
	if r.wal == nil {
		return 0
	}
	return int(r.wal.PinnedSegments())
}

// WALHalted reports whether the attached WAL has permanently halted on an I/O error.
func (r *Runtime) WALHalted() bool {
	return r.wal != nil && r.wal.Halted()
}

// WALHaltErr returns the underlying halt error of the attached WAL, if any.
func (r *Runtime) WALHaltErr() error {
	if r.wal == nil {
		return nil
	}
	return r.wal.HaltErr()
}

// WALMinRetainedLSN returns the lowest WAL LSN retained on disk for this shard.
func (r *Runtime) WALMinRetainedLSN() uint64 {
	if r.wal == nil {
		return 0
	}
	return r.wal.ShardMinRetainedLSN(r.shardID)
}

// WALCheckpoint returns the raw wal.ckpt replay start LSN for this shard.
func (r *Runtime) WALCheckpoint() uint64 {
	if r.wal == nil {
		return 0
	}
	return r.wal.Checkpoint(r.shardID)
}

// SetWALDelay live-updates the WAL group-commit delay and flushes when d == 0.
func (r *Runtime) SetWALDelay(d time.Duration) {
	if d < 0 {
		d = 0
	}
	if r.closed.Load() || r.closing.Load() || r.wal == nil {
		return
	}
	if d > 0 {
		r.wal.SetWALDelay(d)
		r.walDelayDropping.Store(false)
		return
	}
	// Dropping WALDelay to 0 transitions out of buffered primary WAL mode.
	// Keep isBufferedPrimaryWAL() true (via walDelayDropping) while blocking
	// new buffered AdvanceCommit calls until WAL Flush catches DurableLSN up
	// to CommittedLSN, so CheckLSNOrder never sees C > D with
	// BufferedPrimaryWAL=false.
	wasBuffered := r.wal.WALDelay() > 0 || r.walDelayDropping.Load()
	if wasBuffered {
		r.walDelayDropping.Store(true)
	}
	r.wal.SetWALDelay(0)
	for range 2 {
		if err := r.wal.Flush(); err != nil {
			if Classify(err) == ClassFatalStorage {
				r.latchHealthErr(err)
			}
			break
		}
		if r.committedLSN.Load() <= r.DurableLSN() {
			break
		}
	}
	if wasBuffered && (r.closed.Load() || r.committedLSN.Load() <= r.DurableLSN()) {
		r.walDelayDropping.Store(false)
	}
}

// WALDelay returns the attached WAL's configured group-commit delay.
func (r *Runtime) WALDelay() time.Duration {
	if r.wal == nil {
		return 0
	}
	return r.wal.WALDelay()
}

// AbandonWALAfterCrash marks the runtime closed and detaches its WAL handle
// without flushing, syncing, or closing the WAL (for crash-simulation tests).
func (r *Runtime) AbandonWALAfterCrash() {
	r.abandonedWAL.Store(true)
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
	r.closeHealthCh()
	r.broadcastCommitWaiters()
	r.broadcastApplyWaiters()
	stopCh := r.applyStopCh
	if stopCh != nil {
		r.applyStopOnce.Do(func() { close(stopCh) })
		<-r.applyDoneCh
	}
	r.flushWG.Wait()
	r.closed.Store(true)
	if r.dirtySet != nil {
		r.dirtySet.Remove(r.shardID)
	}
}

// AllowPrimaryApplyBeforeCommit reports whether the primary can apply writes before commit.
func (r *Runtime) AllowPrimaryApplyBeforeCommit() bool { return r.allowPrimaryApplyBeforeCommit }

// ShardID returns this runtime's shard identifier.
func (r *Runtime) ShardID() uint32 { return r.shardID }

// Engine returns the underlying Engine handle.
func (r *Runtime) Engine() Engine { return r.engine }

// VisibilityMode returns the configured VisibilityMode.
func (r *Runtime) VisibilityMode() VisibilityMode { return r.visibilityMode }

// Term returns the current replication term.
func (r *Runtime) Term() uint64 { return r.term.Load() }

// SetTerm updates the shard's current replication term and wakes commit and
// apply waiters so term-bound waits observe the transition promptly.
func (r *Runtime) SetTerm(term uint64) {
	if r.term.Swap(term) != term {
		r.broadcastCommitWaiters()
		r.broadcastApplyWaiters()
	}
}

// StageGen identifies writes that began before a fence, truncation or reset.
func (r *Runtime) StageGen() uint64 { return r.stageGen.Load() }

// ResetGen changes on truncation and reset.  a fence alone leaves the staged
// records intact.
func (r *Runtime) ResetGen() uint64 { return r.resetGen.Load() }

// CommittedLSN returns C.
func (r *Runtime) CommittedLSN() uint64 { return r.committedLSN.Load() }

// AppliedLSN returns A.
func (r *Runtime) AppliedLSN() uint64 { return r.appliedLSN.Load() }

// CheckpointLSN returns K.
func (r *Runtime) CheckpointLSN() uint64 { return r.checkpointLSN.Load() }

// HasPendingReclaim keeps a shard in the reclaim pass while it still needs WAL
// records or a fence check.  a fenced shard can prevent reclamation of segments used by other
// shards.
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

// StagedLSN returns S, with r.stagedLSN as the lower bound even without a WAL.
// on a permanent halt, wal.haltLocked resets w.stagedShards to durableShards.
// the lower bound preserves A <= S for writes already applied to hot slabs.
func (r *Runtime) StagedLSN() uint64 {
	if r.wal == nil {
		return r.stagedLSN.Load()
	}
	s := r.wal.ShardStagedLSN(r.shardID)
	if r.wal.Halted() {
		s = max(s, r.stagedLSN.Load())
	}
	return s
}

// QuorumLSN returns Q, the replicator's decided quorum commit LSN.
func (r *Runtime) QuorumLSN() uint64 { return r.quorumLSN.Load() }

// SetQuorumLSN records the replicator's decided quorum commit LSN Q so
// Watermarks and CheckLSNOrder verify C <= Q <= D (or S on buffered primary).
func (r *Runtime) SetQuorumLSN(lsn uint64) {
	r.hasQuorumLSN.Store(true)
	r.advanceQuorumLSN(lsn)
}

// PersistedCommittedLSN returns the saved commit point.  during an install the
// old WAL describes the previous files, so only the in-memory value applies.
func (r *Runtime) PersistedCommittedLSN() uint64 {
	mem := r.persistedLSN.Load()
	if r.wal == nil || r.installing.Load() || r.wipedForInstall.Load() {
		return mem
	}
	walP := r.wal.PersistedCommittedLSN(r.shardID)
	if r.autoPersistInWAL {
		walP = min(walP, r.committedLSN.Load())
	}
	return max(walP, mem)
}

// ReplayStartLSN returns the replay position from wal.ckpt or the local value
// during installation.  a snapshot pin can lower the reclaim floor without
// moving this position.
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
		return term, r.walLastLSN.Load(), r.stagedLSN.Load(), 0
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

// LatchNeedsCatchup marks the shard as needing snapshot catchup and fences it
// immediately so no further primary writes proceed until a snapshot restores
// consistent state.
func (r *Runtime) LatchNeedsCatchup() {
	if r == nil || r.closed.Load() || r.closing.Load() {
		return
	}
	r.unfenceMu.Lock()
	r.latchNeedsCatchupAndFenceLocked()
	r.unfenceMu.Unlock()
	r.broadcastCommitWaiters()
	r.broadcastApplyWaiters()
	if r.fenced.Load() {
		if obs := r.getLifecycleObserver(); obs != nil {
			obs.OnFenced()
		}
	}
}

// Installing reports whether a snapshot install is currently in progress.
func (r *Runtime) Installing() bool { return r.installing.Load() }

// WALRegistered reports whether the shard is currently registered with the
// shared WAL coordinator.
func (r *Runtime) WALRegistered() bool { return r.walRegistered.Load() }

// Closed reports whether Close has completed.
func (r *Runtime) Closed() bool { return r.closed.Load() }

// ApplyStalled reports repeated transient failures.  the worker keeps retrying
// because storage can still make progress.
func (r *Runtime) ApplyStalled() bool { return r.applyStalled.Load() }

// SetCommitTracking toggles external commit tracking mode.
func (r *Runtime) SetCommitTracking(enabled bool) {
	if !enabled {
		r.commitTracking.Store(false)
		return
	}
	r.stageMu.Lock()
	stageLocked := true
	defer func() {
		if stageLocked {
			r.stageMu.Unlock()
		}
	}()
	var (
		wakeApplier      bool
		broadcastWaiters bool
	)
	if r.wal != nil && !r.closed.Load() && !r.closing.Load() &&
		!r.installing.Load() && !r.wipedForInstall.Load() &&
		!r.needsCatchup.Load() && !r.resetting.Load() {
		durable := r.DurableLSN()
		walP := min(r.wal.PersistedCommittedLSN(r.shardID), durable)
		if floor := r.followerStageFloorLSN.Load(); walP > floor {
			walP = floor
		}
		if walP > r.committedLSN.Load() {
			r.engine.Staging().AdvanceCommit(walP)
			r.advanceQuorumLSN(walP)
			if r.advanceCommittedLSN(walP) {
				broadcastWaiters = true
				r.markDirty()
			}
			r.advancePersistedLSN(walP)
			wakeApplier = r.canBackgroundApply()
		} else {
			r.advanceQuorumLSN(r.committedLSN.Load())
		}
		if c := min(r.committedLSN.Load(), durable); c > 0 {
			r.wal.RecordCommittedLSN(r.shardID, c)
		}
	} else {
		r.advanceQuorumLSN(r.committedLSN.Load())
	}
	r.commitTracking.Store(true)
	stageLocked = false
	r.stageMu.Unlock()
	if wakeApplier {
		r.WakeApplier()
	}
	if broadcastWaiters {
		r.broadcastCommitWaiters()
	}
}

// CommitTracking reports whether external commit tracking mode is enabled.
func (r *Runtime) CommitTracking() bool {
	return r.commitTracking.Load()
}

// isBufferedPrimaryWAL reports when follower syncs (or standalone pre-commit
// group-commit buffering) can advance primary commit ahead of local WAL fsync.
func (r *Runtime) isBufferedPrimaryWAL() bool {
	if r.replicaOnly.Load() || r.wal == nil || (r.wal.WALDelay() <= 0 && !r.walDelayDropping.Load()) {
		return false
	}
	if r.walCoord != nil {
		return r.hasHook.Load() && !r.walCoord.IsAutoSync(r.shardID)
	}
	return (!r.autoPersist || r.allowPrimaryApplyBeforeCommit) && !r.commitTracking.Load()
}

// Watermarks reads the shard's progress without stopping writes.  the values
// can advance during the read.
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
	hasQ := r.commitTracking.Load() || r.hasQuorumLSN.Load()
	q := r.quorumLSN.Load()
	d := r.DurableLSN()
	s := r.StagedLSN()
	primary := !r.replicaOnly.Load()
	return Watermarks{
		S:                         s,
		D:                         d,
		Q:                         q,
		C:                         c,
		A:                         a,
		P:                         p,
		K:                         k,
		R:                         rLSN,
		F:                         f,
		HasQ:                      hasQ,
		Primary:                   primary,
		ApplyNeedsPersistedCommit: r.applyNeedsPersistedCommit,
		WALRegistered:             registered,
		BufferedPrimaryWAL:        r.isBufferedPrimaryWAL(),
		PrimaryPreCommit:          r.allowPrimaryApplyBeforeCommit && primary,
	}
}

// assertLSNOrder uses the cached replay position so a commit never waits for
// wal.ckpt to be written.
func (r *Runtime) assertLSNOrder() {
	if !InvariantsEnabled {
		return
	}
	AssertLSNOrder(r.watermarksWithReplayStart(r.replayStart.Load()))
}

// visibleLSN limits which writes the primary can acknowledge.  queue reads
// need the applied record while KV reads can use the committed overlay.
func (r *Runtime) visibleLSN() uint64 {
	if r.visibilityMode == VisibilityCommitOverlay {
		return r.committedLSN.Load()
	}
	return r.appliedLSN.Load()
}

// Rebuilding reports whether RebuildFromWAL / RebuildFromWALAll is currently
// active on this runtime.
func (r *Runtime) Rebuilding() bool {
	return r.rebuildingFlag.Load()
}

// clientWritesBlocked checks the fence, follower, and rebuild flags.
// UnfenceFollower sets replicaOnly before clearing the fence so both checks
// cannot pass during that transition.
func (r *Runtime) clientWritesBlocked() bool {
	return r.fenced.Load() || r.replicaOnly.Load() || r.rebuildingFlag.Load()
}

// BeginFollowerDemotionRebuild makes RebuildFromWAL and RebuildFromWALAll
// replay only records through C into memory and stage the suffix (C, D].
// this restores A == C before ReplicaOnly changes because a follower cannot
// serve with A > C.  call the returned function when the rebuild ends.
func (r *Runtime) BeginFollowerDemotionRebuild() func() {
	r.followerRebuildDepth.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			r.followerRebuildDepth.Add(-1)
		})
	}
}

// SetReplicationHook connects the primary to the replicator.  before
// detaching, a buffered primary must sync the records that only followers have
// saved.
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
		r.stageMu.RLock()
		r.recordDurableCommitInWAL()
		r.stageMu.RUnlock()
	}

	r.hookMu.Lock()
	if r.repHook == nil {
		// If WAL flush failed while buffered commits still exceed local
		// durability (C > D), keep hasHook=true and hookDetaching=true so
		// isBufferedPrimaryWAL() stays true (preserving CheckLSNOrder) while
		// new writes and AdvanceCommit stay conservative (forceSync=true,
		// buffered=false in AdvanceCommit).
		stillBufferedUnflushed := r.wal != nil && !r.closed.Load() && r.committedLSN.Load() > r.DurableLSN()
		if !stillBufferedUnflushed {
			r.hasHook.Store(false)
			r.hookDetaching.Store(false)
		}
	}
	r.hookMu.Unlock()
}

func (r *Runtime) recordDurableCommitInWAL() {
	if r.wal == nil || r.closed.Load() || r.installing.Load() || r.wipedForInstall.Load() || r.resetting.Load() {
		return
	}
	if (!r.autoPersist || r.allowPrimaryApplyBeforeCommit) && !r.commitTracking.Load() {
		return
	}
	if target := min(r.committedLSN.Load(), r.DurableLSN()); target > 0 {
		r.wal.RecordCommittedLSN(r.shardID, target)
	}
}

// SyncDurableCommitToWAL pushes min(C, D) into the WAL's in-memory commit map
// once local WAL durability catches up to a buffered quorum commit.  it does
// no disk I/O.
func (r *Runtime) SyncDurableCommitToWAL() {
	if r.wal == nil || r.closed.Load() || r.closing.Load() ||
		r.needsCatchup.Load() || r.installing.Load() || r.resetting.Load() ||
		r.UnhealthyError() != nil {
		return
	}
	r.stageMu.RLock()
	if !r.closed.Load() && !r.closing.Load() && !r.needsCatchup.Load() &&
		!r.installing.Load() && !r.wipedForInstall.Load() && !r.resetting.Load() && r.UnhealthyError() == nil {
		r.recordDurableCommitInWAL()
	}
	r.stageMu.RUnlock()
}

// HasUnpersistedCommit reports whether committed work on this shard is still
// ahead of the durably persisted WAL commit watermark.  unlike checking the
// WAL's capped commit watermark alone, this stays true while a buffered
// primary commit waits for local WAL durability (C > D >= P).
func (r *Runtime) HasUnpersistedCommit() bool {
	if r.wal == nil || r.closed.Load() || r.closing.Load() ||
		r.needsCatchup.Load() || r.installing.Load() ||
		r.UnhealthyError() != nil {
		return false
	}
	persisted := r.wal.PersistedCommittedLSN(r.shardID)
	return r.committedLSN.Load() > persisted || r.wal.CommittedLSN(r.shardID) > persisted
}

// ReplicationHook returns the currently installed ReplicationHook, or nil.
func (r *Runtime) ReplicationHook() ReplicationHook {
	return r.getReplicationHook()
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

// SetReadCommitWaiter enables commit tracking when a waiter is
// installed.  removing the waiter leaves tracking enabled.
func (r *Runtime) SetReadCommitWaiter(w ReadCommitWaiter) {
	r.waiterMu.Lock()
	r.readWaiter = w
	r.waiterMu.Unlock()
	if w != nil {
		r.SetCommitTracking(true)
	}
}

// ReadCommitWaiter returns the currently installed ReadCommitWaiter, or nil.
func (r *Runtime) ReadCommitWaiter() ReadCommitWaiter {
	return r.getReadCommitWaiter()
}

func (r *Runtime) getReadCommitWaiter() ReadCommitWaiter {
	r.waiterMu.RLock()
	w := r.readWaiter
	r.waiterMu.RUnlock()
	return w
}

// SetBackgroundApplyProbes installs optional before/after hooks executed by
// the background applier goroutine strictly outside PauseAndDrainApply.
func (r *Runtime) SetBackgroundApplyProbes(before, after func()) {
	if before != nil {
		r.beforeBackgroundApply.Store(&before)
	} else {
		r.beforeBackgroundApply.Store(nil)
	}
	if after != nil {
		r.afterBackgroundApply.Store(&after)
	} else {
		r.afterBackgroundApply.Store(nil)
	}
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

// emitTrace calls the trace sink without taking the lock that protects
// it.  the sink can read the shard's watermarks.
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

// emitTraceWithAppliedLSN emits a trace event with Watermarks.A raised to at
// least appliedLSN so shard.apply.complete can be emitted strictly before
// advanceAppliedLSN wakes Finish waiters. Callers must invoke
// sim.BuggifyYield("<point>") with a string literal immediately beforehand.
func (r *Runtime) emitTraceWithAppliedLSN(action string, recID RecordID, appliedLSN uint64, extra map[string]any) {
	sink := r.getTraceSink()
	if sink == nil {
		return
	}
	w := r.Watermarks()
	if appliedLSN > w.A {
		w.A = appliedLSN
	}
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
		r.closeHealthCh()
		if err := r.wal.HaltErr(); err != nil {
			return fmt.Errorf("%w: %w", ErrWALHalted, err)
		}
		return ErrWALHalted
	}
	if r.bgErrChecker != nil {
		if bgErr := r.bgErrChecker.BackgroundError(); bgErr != nil {
			if ClassifyEngineOp(r.engine, bgErr) == ClassFatalStorage {
				r.latchHealthErr(bgErr)
				return bgErr
			}
		}
	}
	return nil
}

// RecordReadError stops the shard only for a known storage failure.  an
// invalid read must leave other requests available.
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

// RecordEngineOpError saves fatal engine errors so later calls cannot skip a
// failed record.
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

// HealthCh returns a channel that closes when a fatal storage error is latched
// on this shard or when Close begins. A fresh open channel is installed only
// when a completed snapshot install clears the health error.
func (r *Runtime) HealthCh() <-chan struct{} {
	r.healthMu.Lock()
	ch := r.healthCh
	r.healthMu.Unlock()
	return ch
}

func (r *Runtime) closeHealthCh() {
	r.healthMu.Lock()
	if !r.healthChClosed {
		close(r.healthCh)
		r.healthChClosed = true
	}
	r.healthMu.Unlock()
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
	r.closeHealthCh()
	r.broadcastCommitWaiters()
	r.broadcastApplyWaiters()
}

// clearHealthErrOnInstallComplete clears the shard error after marker
// removal.  UnhealthyError still checks the shared WAL because a snapshot
// cannot repair it.
func (r *Runtime) clearHealthErrOnInstallComplete() {
	if h, ok := r.engine.(InstallCompleteHook); ok {
		h.OnInstallComplete()
	}
	r.applyStateMu.Lock()
	r.healthErr = nil
	r.hasHealthErr.Store(false)
	r.applyStateMu.Unlock()

	r.healthMu.Lock()
	if r.healthChClosed && !r.closed.Load() && !r.closing.Load() {
		r.healthCh = make(chan struct{})
		r.healthChClosed = false
	}
	r.healthMu.Unlock()
}

// WithEngine runs fn while pinning the engine open against concurrent
// WipeForInstall, ResetFromSnapshot, and Close.
func (r *Runtime) WithEngine(fn func(Engine) error) error {
	if err := r.BeginEngineOp(); err != nil {
		return err
	}
	defer r.EndEngineOp()
	return fn(r.engine)
}

// WithEnginePinned keeps the engine open for work on a fenced shard or
// follower.  when wait is false, a pause returns ErrFenced so the caller can
// retry without blocking installation.
func (r *Runtime) WithEnginePinned(wait bool, fn func(Engine) error) error {
	r.applyStateMu.Lock()
	if wait {
		for r.opPauseCount.Load() > 0 && !r.closed.Load() && !r.closing.Load() {
			r.applyCond.Wait()
		}
	} else if r.closed.Load() || r.closing.Load() {
		r.applyStateMu.Unlock()
		return ErrClosed
	} else if r.opPauseCount.Load() > 0 || r.wiping.Load() {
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
	r.opActive.Add(1)
	r.applyStateMu.Unlock()

	defer r.EndEngineOp()
	return fn(r.engine)
}

// WithReclaim protects a snapshot while the engine selects its files and pins
// the WAL records needed for replay.
func (r *Runtime) WithReclaim(fn func() error) error {
	return r.WithReclaimContext(context.Background(), fn)
}

// WithReclaimContext stops waiting for the checkpoint when the snapshot
// request ends.
func (r *Runtime) WithReclaimContext(ctx context.Context, fn func() error) error {
	if err := r.reclaimMu.LockContext(ctx); err != nil {
		return err
	}
	defer r.reclaimMu.Unlock()
	return fn()
}

// AdvanceCheckpointLSN records the checkpoint saved while pinning a snapshot
// under WithReclaim.
func (r *Runtime) AdvanceCheckpointLSN(lsn uint64) {
	r.advanceCheckpointLSN(lsn)
}

// AdvancePrimaryAppliedLSN advances the applied watermark A on a run primary
// (AllowPrimaryApplyBeforeCommit == true and ReplicaOnly == false) after hot
// slabs have been mutated and staged at lsn.
func (r *Runtime) AdvancePrimaryAppliedLSN(lsn uint64) {
	if !r.allowPrimaryApplyBeforeCommit || r.replicaOnly.Load() {
		if InvariantsEnabled {
			panic(fmt.Sprintf("shard: AdvancePrimaryAppliedLSN(%d) invalid (allowPrimaryApplyBeforeCommit=%v replicaOnly=%v)",
				lsn, r.allowPrimaryApplyBeforeCommit, r.replicaOnly.Load()))
		}
		return
	}
	if r.advanceAppliedLSN(lsn) {
		r.broadcastApplyWaiters()
		r.markDirty()
		r.assertLSNOrder()
	}
}

// SetPrimaryAppliedLSN resets the applied watermark A during a pre-commit
// RebuildFromWAL rollback.  Callers must execute under reclaimMu and applyMu
// (for example, inside Runtime.RebuildFromWAL's replay callback).
func (r *Runtime) SetPrimaryAppliedLSN(lsn uint64) {
	if !r.allowPrimaryApplyBeforeCommit {
		if InvariantsEnabled {
			panic(fmt.Sprintf("shard: SetPrimaryAppliedLSN(%d) requires AllowPrimaryApplyBeforeCommit", lsn))
		}
		return
	}
	r.appliedLSN.Store(lsn)
	r.broadcastApplyWaiters()
}

// PauseAndDrainOps waits for callers to release the engine.  call it before
// taking reclaimMu or applyMu because an active operation can need either lock
// to finish.
func (r *Runtime) PauseAndDrainOps() {
	r.applyStateMu.Lock()
	r.opPauseCount.Add(1)
	for r.opActive.Load() > 0 {
		r.applyCond.Wait()
	}
	r.applyStateMu.Unlock()
}

// ResumeOps releases one pause requested by PauseAndDrainOps.
func (r *Runtime) ResumeOps() {
	r.applyStateMu.Lock()
	if r.opPauseCount.Load() > 0 {
		r.opPauseCount.Add(-1)
	}
	if r.opPauseCount.Load() == 0 {
		r.applyCond.Broadcast()
	}
	r.applyStateMu.Unlock()
}

// PinWAL retains WAL records starting at fromLSN until the snapshot releases
// its pin.  the caller can safely release the pin more than once.
func (r *Runtime) PinWAL(fromLSN uint64) func() {
	if r.closed.Load() || r.closing.Load() {
		return func() {}
	}
	var coordUnpin func()
	if r.walCoord != nil {
		coordUnpin = r.walCoord.PinShard(r.shardID, fromLSN)
	}
	r.snapPinsMu.Lock()
	if r.closed.Load() {
		r.snapPinsMu.Unlock()
		if coordUnpin != nil {
			coordUnpin()
		}
		return func() {}
	}
	r.nextPinID++
	id := r.nextPinID
	r.snapPins[id] = walPinEntry{
		fromLSN: fromLSN,
		unpin:   coordUnpin,
	}
	r.recomputeMinPinLocked()
	// ReclaimWAL uses the same lock so it cannot publish a floor above this
	// pin.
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

// storeReclaimFloorPinned updates reclaimFloor while clamping it against any
// active WAL snapshot pin under snapPinsMu (same lock as PinWAL) so resets,
// registrations, and installs never publish a floor above an active PinWAL.
func (r *Runtime) storeReclaimFloorPinned(floor uint64) {
	r.snapPinsMu.Lock()
	if minPin := r.minPinLSN.Load(); minPin > 0 && floor > minPin {
		floor = minPin
	}
	r.reclaimFloor.Store(floor)
	r.snapPinsMu.Unlock()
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

type applyWaiter struct {
	lsn uint64
	ch  chan struct{} // buffered size 1
	idx int           // index in Runtime.applyWaiters heap, or -1 when unlinked
}

func (r *Runtime) pushApplyWaiterLocked(w *applyWaiter) {
	i := len(r.applyWaiters)
	w.idx = i
	r.applyWaiters = append(r.applyWaiters, w)
	r.siftUpApplyWaiterLocked(i)
}

func (r *Runtime) popApplyWaiterLocked() *applyWaiter {
	n := len(r.applyWaiters) - 1
	w := r.applyWaiters[0]
	w.idx = -1
	if n > 0 {
		last := r.applyWaiters[n]
		r.applyWaiters[0] = last
		last.idx = 0
	}
	r.applyWaiters[n] = nil
	r.applyWaiters = r.applyWaiters[:n]
	if n > 0 {
		r.siftDownApplyWaiterLocked(0)
	} else {
		r.shrinkApplyWaitersLocked()
	}
	return w
}

func (r *Runtime) shrinkApplyWaitersLocked() {
	if len(r.applyWaiters) == 0 && cap(r.applyWaiters) > 64 {
		r.applyWaiters = nil
	}
}

func (r *Runtime) removeApplyWaiterLocked(i int) {
	n := len(r.applyWaiters) - 1
	r.applyWaiters[i].idx = -1
	if i == n {
		r.applyWaiters[n] = nil
		r.applyWaiters = r.applyWaiters[:n]
		r.shrinkApplyWaitersLocked()
		return
	}
	last := r.applyWaiters[n]
	r.applyWaiters[i] = last
	last.idx = i
	r.applyWaiters[n] = nil
	r.applyWaiters = r.applyWaiters[:n]
	if !r.siftUpApplyWaiterLocked(i) {
		r.siftDownApplyWaiterLocked(i)
	}
}

func (r *Runtime) siftUpApplyWaiterLocked(i int) bool {
	moved := false
	for i > 0 {
		p := (i - 1) / 2
		if r.applyWaiters[p].lsn <= r.applyWaiters[i].lsn {
			break
		}
		r.applyWaiters[p], r.applyWaiters[i] = r.applyWaiters[i], r.applyWaiters[p]
		r.applyWaiters[p].idx = p
		r.applyWaiters[i].idx = i
		i = p
		moved = true
	}
	return moved
}

func (r *Runtime) siftDownApplyWaiterLocked(i int) {
	n := len(r.applyWaiters)
	for {
		l := 2*i + 1
		if l >= n {
			break
		}
		smallest := l
		if rIdx := l + 1; rIdx < n && r.applyWaiters[rIdx].lsn < r.applyWaiters[l].lsn {
			smallest = rIdx
		}
		if r.applyWaiters[i].lsn <= r.applyWaiters[smallest].lsn {
			break
		}
		r.applyWaiters[i], r.applyWaiters[smallest] = r.applyWaiters[smallest], r.applyWaiters[i]
		r.applyWaiters[i].idx = i
		r.applyWaiters[smallest].idx = smallest
		i = smallest
	}
}

func (r *Runtime) registerApplyWaiter(lsn uint64) *applyWaiter {
	w := r.applyWaiterPool.Get().(*applyWaiter)
	select {
	case <-w.ch:
	default:
	}
	w.lsn = lsn
	r.applyWaitMu.Lock()
	r.pushApplyWaiterLocked(w)
	r.applyWaiterCount.Add(1)
	r.applyWaitMu.Unlock()
	return w
}

func (r *Runtime) unregisterApplyWaiter(w *applyWaiter, received bool) {
	if received {
		// Notifier already popped w (w.idx == -1) and completed sending on w.ch.
		r.applyWaiterPool.Put(w)
		return
	}
	r.applyWaitMu.Lock()
	removedByUs := w.idx >= 0
	if removedByUs {
		r.removeApplyWaiterLocked(w.idx)
		r.applyWaiterCount.Add(-1)
	}
	r.applyWaitMu.Unlock()
	if removedByUs {
		r.applyWaiterPool.Put(w)
	}
	// If !removedByUs, a notifier popped w and may still be about to send on
	// w.ch off-lock; let GC collect w instead of recycling it.
}

func (r *Runtime) hasCommitWaiters() bool {
	return r.commitWaitTaken.Load()
}

func (r *Runtime) hasApplyWaiters() bool {
	return r.applyWaiterCount.Load() > 0
}

func (r *Runtime) broadcastCommitWaiters() {
	if !r.commitWaitTaken.Load() {
		return
	}
	var oldCh chan struct{}
	r.commitWaitMu.Lock()
	if r.commitWaitTaken.Load() {
		oldCh = r.commitWaitCh
		r.commitWaitCh = make(chan struct{})
		r.commitWaitTaken.Store(false)
	}
	r.commitWaitMu.Unlock()
	if oldCh != nil {
		close(oldCh)
	}
}

func (r *Runtime) notifyApplyWaiters(appliedLSN uint64) {
	if r.applyWaiterCount.Load() == 0 {
		return
	}
	var stackBuf [32]*applyWaiter
	toWake := stackBuf[:0]
	r.applyWaitMu.Lock()
	for len(r.applyWaiters) > 0 && r.applyWaiters[0].lsn <= appliedLSN {
		toWake = append(toWake, r.popApplyWaiterLocked())
	}
	if len(toWake) > 0 {
		r.applyWaiterCount.Add(-int32(len(toWake)))
	}
	r.applyWaitMu.Unlock()
	for _, w := range toWake {
		select {
		case w.ch <- struct{}{}:
		default:
		}
	}
}

func (r *Runtime) broadcastApplyWaiters() {
	if r.applyWaiterCount.Load() == 0 {
		return
	}
	var stackBuf [32]*applyWaiter
	toWake := stackBuf[:0]
	r.applyWaitMu.Lock()
	if len(r.applyWaiters) > 0 {
		toWake = append(toWake, r.applyWaiters...)
		for i, w := range r.applyWaiters {
			w.idx = -1
			r.applyWaiters[i] = nil
		}
		r.applyWaiters = r.applyWaiters[:0]
		r.shrinkApplyWaitersLocked()
		r.applyWaiterCount.Add(-int32(len(toWake)))
	}
	r.applyWaitMu.Unlock()
	for _, w := range toWake {
		select {
		case w.ch <- struct{}{}:
		default:
		}
	}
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

func (r *Runtime) advanceStagedLSN(lsn uint64) {
	for {
		cur := r.stagedLSN.Load()
		if lsn <= cur || r.stagedLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func (r *Runtime) advanceWALLastLSN(lsn uint64) {
	r.advanceStagedLSN(lsn)
	for {
		cur := r.walLastLSN.Load()
		if lsn <= cur || r.walLastLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func (r *Runtime) advanceQuorumLSN(lsn uint64) {
	for {
		cur := r.quorumLSN.Load()
		if lsn <= cur || r.quorumLSN.CompareAndSwap(cur, lsn) {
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
	raised := false
	for {
		cur := r.persistedLSN.Load()
		if lsn <= cur {
			break
		}
		if r.persistedLSN.CompareAndSwap(cur, lsn) {
			raised = true
			break
		}
	}
	if raised {
		r.assertLSNOrder()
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
	raised := false
	for {
		cur := r.checkpointLSN.Load()
		if lsn <= cur {
			break
		}
		if r.checkpointLSN.CompareAndSwap(cur, lsn) {
			raised = true
			break
		}
	}
	if raised {
		r.assertLSNOrder()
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

type sharedFlushWait struct {
	done chan struct{}
	err  error
}

// StartOrJoinSharedFlush attaches the caller to an in-flight shared flush or
// launches runOnce in a Close-tracked goroutine.  runOnce must be non-nil, and
// callers must only invoke getErr after <-done closes.  A canceled caller may
// stop waiting on done while leaving the shared flush running for other
// callers.  Returns (done, getErr, joined, ok); ok is false iff Close has
// started.
func (r *Runtime) StartOrJoinSharedFlush(runOnce func() error) (done <-chan struct{}, getErr func() error, joined bool, ok bool) {
	r.applyStateMu.Lock()
	if r.closing.Load() || r.closed.Load() {
		r.applyStateMu.Unlock()
		return nil, nil, false, false
	}
	w := r.sharedFlush
	if w != nil {
		r.applyStateMu.Unlock()
		return w.done, func() error { return w.err }, true, true
	}
	w = &sharedFlushWait{done: make(chan struct{})}
	r.sharedFlush = w
	r.flushWG.Add(1)
	r.applyStateMu.Unlock()

	go func() {
		defer r.flushWG.Done()
		var err error
		completed := false
		defer func() {
			if !completed && err == nil {
				err = errors.New("statestore/shard: shared flush panicked")
			}
			r.applyStateMu.Lock()
			w.err = err
			if r.sharedFlush == w {
				r.sharedFlush = nil
			}
			r.applyStateMu.Unlock()
			close(w.done)
		}()
		err = runOnce()
		completed = true
	}()
	return w.done, func() error { return w.err }, false, true
}

// TrackFlush starts a flush that Close must wait for.  it returns false once
// shutdown starts.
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

// Close drains this shard before closing its engine.  the WAL stays open
// because other shards share it.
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

	r.closeHealthCh()
	r.broadcastCommitWaiters()
	r.broadcastApplyWaiters()

	// wait for workers before taking reclaimMu or applyMu.  a flush can need
	// either lock to finish.
	sim.BuggifyYield("shard.close.before_stop")
	r.emitTrace("shard.close.stop_workers", "QuiesceStart", RecordID{}, nil)
	if r.applyStopCh != nil {
		r.applyStopOnce.Do(func() {
			close(r.applyStopCh)
		})
		<-r.applyDoneCh
	}
	r.flushWG.Wait()

	r.PauseAndDrainOps()
	defer r.ResumeOps()

	r.stageMu.Lock()
	r.stageMu.Unlock() //nolint:staticcheck // intentional barrier draining in-flight WAL staging

	// stopping the worker still leaves callers that run apply directly.  let
	// them finish before closing the engine.
	r.PauseAndDrainApply()
	defer r.ResumeApply()

	sim.BuggifyYield("shard.close.before_quiesced")
	r.emitTrace("shard.close.quiesced", "QuiesceDrainDone", RecordID{}, nil)

	r.reclaimMu.Lock()
	defer r.reclaimMu.Unlock()
	releaseDrain := r.beginStagedDrain()
	defer releaseDrain()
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

	if r.ownWAL && r.wal != nil && !r.abandonedWAL.Load() {
		if err := r.wal.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	} else if r.walCoord != nil {
		if r.wal != nil && !r.wal.Halted() && !r.abandonedWAL.Load() {
			if err := r.wal.Flush(); err != nil && !errors.Is(err, wal.ErrWALClosed) && closeErr == nil {
				closeErr = err
			}
		}
		if r.walRegistered.Swap(false) {
			r.reclaimFloor.Store(0)
			r.walCoord.UnregisterShard(r.shardID)
		}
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
