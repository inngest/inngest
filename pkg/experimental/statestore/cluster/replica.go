package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storemetrics"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
	"github.com/oklog/ulid/v2"
)

// ReplicaMode represents the current lifecycle state of one shard replica.
type ReplicaMode uint8

const (
	ModeInit       ReplicaMode = 0
	ModePrimary    ReplicaMode = 1
	ModeFollower   ReplicaMode = 2
	ModeCatchup    ReplicaMode = 3
	ModeStopped    ReplicaMode = 5
	ModeRecovering ReplicaMode = 6
)

// String returns a human-readable role string matching ShardReport.Role.
func (m ReplicaMode) String() string {
	switch m {
	case ModeInit:
		return "init"
	case ModePrimary:
		return "primary"
	case ModeFollower:
		return "follower"
	case ModeCatchup:
		return "catchup"
	case ModeStopped:
		return "stopped"
	case ModeRecovering:
		return "recovering"
	default:
		return fmt.Sprintf("mode(%d)", m)
	}
}

// TraceEvent captures a structured protocol lifecycle transition emitted from
// a Replica's control event loop when ReplicaConfig.TraceSink is configured.
type TraceEvent struct {
	Action string         `json:"action"`
	Params []any          `json:"params,omitempty"`
	State  map[string]any `json:"state,omitempty"`
}

// commitTrackedStore is implemented by shard stores that gate read visibility
// behind the shard's committed LSN and wait for replication commit on reads of
// uncommitted records.
type commitTrackedStore interface {
	EnableCommitTracking(enabled bool)
	SetReadCommitWaiter(fn engine.ReadCommitWaiter)
}

// contextFlushPendingStore is optionally implemented by shard stores whose
// pending-replicated drain respects a bounded promotion context.
type contextFlushPendingStore interface {
	FlushPendingReplicatedContext(ctx context.Context) error
}

// healthCheckStore is optionally implemented by shard stores that track a
// latched storage health error (such as a permanently failing background apply
// engine).
type healthCheckStore interface {
	UnhealthyError() error
}

// runtimeProviderStore is optionally implemented by shard stores backed by
// *shard.Runtime.
type runtimeProviderStore interface {
	Runtime() *shard.Runtime
}

// rebuildAllStore is optionally implemented by shard stores that support an
// unbounded WAL rebuild without truncating the WAL.
type rebuildAllStore interface {
	RebuildFromWALAll() error
}

const defaultPromoteFlushTimeout = 10 * time.Second

// shardStore is the unified storage backend interface satisfied by run shards
// (*engine.Engine), idempotency shards (*IdemStore), and KV shards (*KVShard).
type shardStore interface {
	followerStore
	commitTrackedStore
	Fence() (term, lastLSN, prefixHash uint64, err error)
	Unfence(newTerm uint64)
	UnfenceFollower(newTerm uint64)
	IsFenced() bool
	FlushWAL() error
	AppendTermBarrier(term uint64) (uint64, error)
	TruncateWAL(targetTerm, targetLSN, targetHash uint64) error
	SetTerm(term uint64)
	Term() uint64
	CommittedLSN() uint64
	SetCommittedLSN(lsn uint64)
	SetReplicationHook(hook engine.ReplicationHook)
	RebuildFromWAL(maxLSN uint64) error
}

// pendingApplyChecker is optionally implemented by deferred-apply stores so
// promotion drain checks pending engine apply work (including latched apply
// errors at AppliedLSN == CommittedLSN) without switching on concrete types.
type pendingApplyChecker interface {
	HasPendingApply() bool
}

// shardKindProvider is optionally implemented by shard stores so ReplicaConfig
// and Follower infer ShardKind without hardcoded concrete store type switches.
type shardKindProvider interface {
	ShardKind() ShardKind
}

// DeferredReclaimer routes Engine's Delete/Migrate slab-reclaim callbacks
// (passed to engine.WithReclaimHookWithLSN) through the currently active
// Replicator so freed off-heap chunks are not recycled until committedLSN >=
// walLSN.
type DeferredReclaimer struct {
	mu  sync.RWMutex
	rep *Replicator
}

// NewDeferredReclaimer constructs a DeferredReclaimer to wire into
// engine.WithReclaimHookWithLSN(dr.Hook) and ReplicaConfig.DeferredReclaimer.
func NewDeferredReclaimer() *DeferredReclaimer {
	return &DeferredReclaimer{}
}

// SetReplicator binds (or clears when nil) the active primary Replicator.
func (d *DeferredReclaimer) SetReplicator(rep *Replicator) {
	d.mu.Lock()
	d.rep = rep
	d.mu.Unlock()
}

// Hook implements engine.ReclaimWithLSNFunc.
func (d *DeferredReclaimer) Hook(_ ulid.ULID, _ uint32, walLSN uint64, release func()) {
	if release == nil {
		return
	}
	d.mu.RLock()
	rep := d.rep
	d.mu.RUnlock()
	if rep == nil {
		release()
		return
	}
	rep.DeferReclaim(walLSN, release)
}

// IdemTombstoneEmitter is invoked asynchronously on primary promotion to
// re-emit recently deleted run idempotency tombstones to their authoritative
// IdemShards.
type IdemTombstoneEmitter func(ctx context.Context, info engine.DeletedTombstoneInfo)

// ReplicaConfig configures one shard Replica state machine.
type ReplicaConfig struct {
	ShardID          uint32
	Kind             ShardKind
	NodeID           string
	BootID           string
	SelfAddr         string
	Clock            sys.Clock
	WALCoord         *wal.NodeWALCoordinator
	Coordinator      Coordinator
	ProposeFunc      func(ctx context.Context, cmd Command) (*Table, error)
	LeaderShrinkFunc func(ctx context.Context, shardID uint32, followerID, proposerNodeID, proposerBootID string, expectedTerm, expectedEpoch uint64) error
	Controller       *Controller
	Transport        RPCTransport
	ResolveAddr      func(nodeID string) string
	WakeReport       func()
	// ClosedTerm is the highest term at which this process closed the shard
	// before reopening it in-process. The replica refuses primary promotion
	// and lease renewal at or below ClosedTerm until a new term is elected.
	ClosedTerm uint64
	// OnPrimaryOpen is invoked (non-blockingly on the replica control actor)
	// whenever the replica transitions into an open primary state with a valid
	// lease (on promotion or lease renewal), so node-level dirty sets never
	// starve shards promoted before lease grant or after a transient lease lapse.
	OnPrimaryOpen func()
	// OnCatchupUnpin is invoked (non-blockingly) whenever a primary catchup
	// session releases its pinned snapshot and WAL retention floor so the node
	// can reclaim newly eligible shared WAL segments without waiting for the
	// periodic 30s reclaim timer.
	OnCatchupUnpin func()
	// OnUnfence is invoked (non-blockingly on the replica control actor)
	// whenever the replica successfully unfences its backing shard store as
	// primary or follower, so node-level fenced tracking is cleared immediately.
	OnUnfence func()

	// Backing store: provide Engine for ShardKindRun or IdemStore for ShardKindIdem.
	Engine            *engine.Engine
	IdemStore         *IdemStore
	DeferredReclaimer *DeferredReclaimer

	// Store is a backing store that is not a run engine and not an IdemStore
	// (for example, *KVShard). The replica reads it only when Engine and
	// IdemStore are nil. A full catchup fails with ErrSnapshotUnsupported unless
	// Store is also a FileSnapshotStore.
	Store shardStore

	// Replication tuning.
	TailMaxBytes                 int
	TailMaxRecords               int
	MaxBatchBytes                int
	MaxBatchRecords              int
	MaxInFlightBatches           int
	MaxInFlightBulkBatches       int
	MaxInFlightBytes             int
	MaxBulkBatchBytes            int
	BulkCoalesceRecordBytes      int
	PipelineMinControlBatchBytes int
	ReplNodeByteBudget           *ReplByteBudget
	SlowFollowerFloorBytesPerSec uint64
	AckTimeout                   time.Duration
	TimeoutEvictAfter            time.Duration
	SlowFollowerThresholdUS      uint64
	SlowFollowerDuration         time.Duration
	CatchupReadyLag              uint64
	RetryBackoff                 time.Duration

	// Catchup tuning.
	CatchupConcurrency      int
	CatchupChunkBytes       int
	CatchupLiveBufSize      int
	CatchupStallTimeout     time.Duration
	CatchupFlushBytesPerSec int64
	CatchupLimiter          *wal.DrainLimiter
	// CatchupSem limits concurrent catchups for replicas that share this channel.
	// a nil channel leaves catchups unlimited.
	CatchupSem       chan struct{}
	CatchupFSFactory func() (sys.FileStore, error)

	// Re-emission of recent deleted idempotency tombstones on promotion.
	TombstoneRescanWindow time.Duration
	OnReemitIdemTombstone IdemTombstoneEmitter

	// Optional hooks for observability/testing.
	OnSlowFollower    func(peerID string, isHardTimeout bool, p99US uint64)
	OnPeerNeedCatchup func(peerID string, ack ReplAckMsg)
	TraceSink         func(TraceEvent)
	Logger            *slog.Logger

	metrics *nodeMetrics
}

func (c ReplicaConfig) withDefaults() ReplicaConfig {
	if c.Clock == nil {
		c.Clock = sys.NewRealClock()
	}
	if c.Kind == 0 {
		switch {
		case c.Engine != nil:
			c.Kind = ShardKindRun
		case c.IdemStore != nil:
			c.Kind = ShardKindIdem
		case c.Store != nil:
			if kp, ok := c.Store.(shardKindProvider); ok {
				c.Kind = kp.ShardKind()
			}
		}
	}
	if c.Kind == ShardKindQueue {
		if c.SlowFollowerThresholdUS == 0 {
			c.SlowFollowerThresholdUS = DefaultKVSlowFollowerThresholdUS
		}
		if c.SlowFollowerDuration <= 0 {
			c.SlowFollowerDuration = DefaultKVSlowFollowerDuration
		}
	}
	if c.CatchupConcurrency <= 0 {
		c.CatchupConcurrency = defaultCatchupConcurrency
	}
	if c.CatchupChunkBytes <= 0 {
		c.CatchupChunkBytes = DefaultCatchupChunkBytes
	}
	if c.CatchupLiveBufSize <= 0 {
		c.CatchupLiveBufSize = defaultCatchupLiveBufSize
	}
	if c.CatchupStallTimeout <= 0 {
		c.CatchupStallTimeout = defaultCatchupStallTimeout
	}
	if c.TombstoneRescanWindow <= 0 {
		c.TombstoneRescanWindow = 5 * time.Minute
	}
	return c
}

// replicaPrimarySnap is an immutable point-in-time snapshot of event-loop
// owned lifecycle metadata published atomically on every state transition so
// hot-path data-plane checks and BuildReport never acquire control mutexes.
type replicaPrimarySnap struct {
	mode               ReplicaMode
	promoting          bool
	plannedTransfer    bool
	termBarrierDurable bool
	catchupStarting    bool
	catchupDoneWaitCh  chan struct{}
	deposeWaitCh       chan struct{}
	batchAbortGen      uint64
	epoch              uint64
	term               uint64
	primaryNode        string
	primaryAddr        string
	tableVersion       uint64
	table              *Table
	replicas           []string
	inSync             []string
	replicator         *Replicator
}

// replicaEvent is the closed sum type of control events processed strictly
// sequentially by Replica.eventLoop().
type replicaEvent interface {
	isReplicaEvent()
}

type applyTableReply struct {
	err          error
	needStop     bool
	stopRep      *Replicator
	abortCatchup bool
}

type evApplyTable struct {
	ctx     context.Context
	tbl     *Table
	replyCh chan applyTableReply
}

func (evApplyTable) isReplicaEvent() {}

type evReportAck struct {
	term            uint64
	epoch           uint64
	reqStartMono    time.Duration
	leaseTTL        time.Duration
	raftLeaderNowMS int64
	doneCh          chan struct{}
}

func (evReportAck) isReplicaEvent() {}

type revokeDeposedReply struct {
	deposed      bool
	stopRep      *Replicator
	abortCatchup bool
}

type evRevokeIfDeposed struct {
	tbl    *Table
	doneCh chan revokeDeposedReply
}

func (evRevokeIfDeposed) isReplicaEvent() {}

type higherTermDeposeReply struct {
	epoch        uint64
	term         uint64
	stopRep      *Replicator
	abortCatchup bool
}

type evHigherTermDepose struct {
	newTerm uint64
	doneCh  chan higherTermDeposeReply
}

func (evHigherTermDepose) isReplicaEvent() {}

type evTransferPrimary struct {
	ctx          context.Context
	toNodeID     string
	expectedTerm uint64
	replyCh      chan error
}

func (evTransferPrimary) isReplicaEvent() {}

type evTransferPreFenceAbort struct {
	opID    uint64
	term    uint64
	err     error
	replyCh chan error
}

func (evTransferPreFenceAbort) isReplicaEvent() {}

type transferEnterFollowerReply struct {
	ok     bool
	oldRep *Replicator
}

type evTransferEnterFollower struct {
	opID         uint64
	term         uint64
	committedLSN uint64
	ackCh        chan transferEnterFollowerReply
}

func (evTransferEnterFollower) isReplicaEvent() {}

type evTransferCommitted struct {
	opID    uint64
	term    uint64
	nextTbl *Table
	replyCh chan error
}

func (evTransferCommitted) isReplicaEvent() {}

type transferRejectedReply struct {
	restore         bool
	restoreOpID     uint64
	restoreOpCtx    context.Context
	restoreOpCancel context.CancelFunc
	tbl             *Table
	shard           ShardRow
}

type evTransferRejected struct {
	opID  uint64
	term  uint64
	err   error
	tbl   *Table
	ackCh chan transferRejectedReply
}

func (evTransferRejected) isReplicaEvent() {}

type evTransferDone struct {
	opID uint64
}

func (evTransferDone) isReplicaEvent() {}

type evTruncateApplied struct {
	ctx        context.Context
	anchorLSN  uint64
	anchorTerm uint64
	anchorHash uint64
	replyCh    chan error
}

func (evTruncateApplied) isReplicaEvent() {}

type evTruncateDone struct {
	opID       uint64
	anchorLSN  uint64
	anchorTerm uint64
	anchorHash uint64
	err        error
	replyCh    chan error
}

func (evTruncateDone) isReplicaEvent() {}

type evPromoteReplicatorReady struct {
	opID  uint64
	term  uint64
	rep   *Replicator
	ackCh chan bool
}

func (evPromoteReplicatorReady) isReplicaEvent() {}

type evPromoteHandoff struct {
	opID         uint64
	term         uint64
	err          error
	confirmRetry bool
}

func (evPromoteHandoff) isReplicaEvent() {}

type evPromoteComplete struct {
	opID           uint64
	term           uint64
	rep            *Replicator
	tbl            *Table
	shard          ShardRow
	effectiveEpoch uint64
	replyCh        chan error
}

func (evPromoteComplete) isReplicaEvent() {}

type evPromoteFailed struct {
	opID uint64
	term uint64
	err  error
}

func (evPromoteFailed) isReplicaEvent() {}

type evAdoptCommittedTable struct {
	expectedTerm uint64
	updatedTbl   *Table
}

func (evAdoptCommittedTable) isReplicaEvent() {}

type catchupBeginReply struct {
	epoch uint64
	term  uint64
	err   error
}

type evCatchupBegin struct {
	cancel  context.CancelFunc
	doneCh  chan struct{}
	replyCh chan catchupBeginReply
}

func (evCatchupBegin) isReplicaEvent() {}

type evCatchupEnterMode struct {
	doneCh  chan struct{}
	replyCh chan error
}

func (evCatchupEnterMode) isReplicaEvent() {}

type evCatchupSetDoneWait struct {
	doneCh  chan struct{}
	waitCh  chan struct{}
	replyCh chan error
}

func (evCatchupSetDoneWait) isReplicaEvent() {}

type evCatchupFinish struct {
	doneCh  chan struct{}
	waitCh  chan struct{}
	success bool
	epoch   uint64
	term    uint64
	replyCh chan error
}

func (evCatchupFinish) isReplicaEvent() {}

type deposeStepDownReply struct {
	err error
}

type evDeposeStepDown struct {
	replyCh chan deposeStepDownReply
}

func (evDeposeStepDown) isReplicaEvent() {}

type stopReply struct {
	oldRep          *Replicator
	waitCatchupDone chan struct{}
}

type evStop struct {
	doneCh chan stopReply
}

func (evStop) isReplicaEvent() {}

// Replica coordinates one shard's full lifecycle across engine/idem store,
// bounded replication Tail, primary Replicator, Follower receiver,
// catchup, monotonic lease enforcement, primary-owned planned transfers, and
// pure-PacificA deposition transitions.
//
// All lifecycle and mode transitions are serialized by a single dedicated
// control event loop goroutine (r.eventLoop), while hot data-plane checks and
// BuildReport read immutable atomic snapshots without acquiring control locks.
type Replica struct {
	shardID uint32
	kind    ShardKind
	nodeID  string
	cfg     ReplicaConfig
	logger  *slog.Logger

	eng   *engine.Engine
	idem  *IdemStore
	store shardStore
	// snap moves the full snapshot as files for all four shard kinds
	// (run, idem, kv, queue).
	snap          FileSnapshotStore
	ctxFlushStore contextFlushPendingStore
	healthStore   healthCheckStore
	runtimeStore  runtimeProviderStore

	tail     *Tail
	follower *Follower
	lease    *LeaseTracker

	open            atomic.Bool
	transferFencing atomic.Bool
	// completedTerm is the last term for which this process completed primary
	// promotion (committed and applied its inherited WAL and unfenced).
	// Later records in that same term were staged by this process, so a
	// restore after a rejected planned transfer can reopen without waiting on
	// its own uncommitted suffix, while a retried promotion before completion
	// must commit and apply all inherited WAL records before opening.
	completedTerm        atomic.Uint64
	raftLeaderNowMS      atomic.Int64
	nextCatchupSessionID atomic.Uint64
	nextCatchupStart     atomic.Uint64

	// only the follower catchup task accesses this state.  a retry can
	// distinguish a stalled WAL range from a new primary or prefix.
	deltaStall deltaStall

	primarySnap atomic.Pointer[replicaPrimarySnap]

	// primaryContactTerm and primaryContactMono are the term and the monotonic
	// time of the last batch or heartbeat from a primary of the current term or
	// a newer term.  the node does not escalate a stuck fenced follower when
	// the primary has gone quiet.
	primaryContactTerm atomic.Uint64
	primaryContactMono atomic.Int64

	// Event-loop owned state (ONLY read/mutated inside eventLoop).
	mode                  ReplicaMode
	promoting             bool
	promoteConfirmRetry   bool
	activeOpID            uint64
	opCancel              context.CancelFunc
	taskRunning           bool
	taskOpID              uint64
	catchupOpID           uint64
	deposeWaitCh          chan struct{}
	pendingApplyCtx       context.Context
	pendingApplyTable     *Table
	pendingApplyReplies   []chan applyTableReply
	pendingTruncate       *evTruncateApplied
	promoteWaiters        []chan applyTableReply
	followerCatchupCancel context.CancelFunc
	followerCatchupDone   chan struct{}
	catchupDoneWaitCh     chan struct{}
	pendingCloseWaitChs   []chan struct{}
	catchupStarting       bool
	table                 *Table
	epoch                 uint64
	term                  uint64
	primaryNode           string
	replicas              []string
	inSync                []string
	termBarrierDurable    bool
	plannedTransfer       bool
	plannedTransferLSN    uint64
	minLeaseReqStartMono  time.Duration
	leaseFloorSet         bool
	replicator            *Replicator
	walAutoSyncInit       bool
	walAutoSyncVal        bool

	evCh     chan replicaEvent
	evStopCh chan struct{}
	evDoneCh chan struct{}

	stopCtx    context.Context
	stopCancel context.CancelFunc
	stopOnce   sync.Once
	batchGate  sync.RWMutex

	catchupMu             sync.Mutex
	catchupSessions       map[uint64]*primaryCatchupSession
	finishingCatchups     map[string]*primaryCatchupSession
	catchupFailureOrder   []uint64
	recentCatchupFailures map[uint64]error

	catchupRecvMu sync.Mutex
	catchupRecv   *followerCatchupReceiver

	bgMu     sync.Mutex
	bgClosed bool
	bgWG     sync.WaitGroup

	slowShrinkMu       sync.Mutex
	slowShrinkInFlight map[slowShrinkKey]struct{}

	proposalWarn storemetrics.WarnLimiter
}

type slowShrinkKey struct {
	peerID string
	hard   bool
}

// NewReplica constructs a Replica around cfg.Engine (ShardKindRun),
// cfg.IdemStore (ShardKindIdem) or cfg.Store and starts its dedicated control
// event loop.
func NewReplica(cfg ReplicaConfig) (*Replica, error) {
	cfg = cfg.withDefaults()
	switch cfg.Kind {
	case ShardKindRun, ShardKindIdem, ShardKindKV, ShardKindQueue:
	default:
		return nil, fmt.Errorf("%w: invalid shard kind %d", ErrInvalidCommand, cfg.Kind)
	}
	var store shardStore
	var snap FileSnapshotStore
	if cfg.Engine != nil {
		store = cfg.Engine
		snap = runEngineSnapshot{Engine: cfg.Engine}
	} else if cfg.IdemStore != nil {
		store = cfg.IdemStore
		snap = cfg.IdemStore.FileSnapshotStore()
	} else if cfg.Store != nil {
		store = cfg.Store
		snap, _ = cfg.Store.(FileSnapshotStore)
	} else {
		return nil, fmt.Errorf("cluster: NewReplica requires Engine, IdemStore or Store")
	}
	store.EnableCommitTracking(true)

	tail := NewTail(cfg.TailMaxBytes, cfg.TailMaxRecords)
	tail.SetLogger(cfg.Logger)
	stTerm, stDur, _, stHash := store.WALState()
	if stDur > 0 {
		tail.ResetWithState(stTerm, stDur, stHash)
	}

	ctxFlushStore, _ := store.(contextFlushPendingStore)
	healthStore, _ := store.(healthCheckStore)
	runtimeStore, _ := store.(runtimeProviderStore)

	stopCtx, stopCancel := context.WithCancel(context.Background())
	r := &Replica{
		shardID:         cfg.ShardID,
		kind:            cfg.Kind,
		nodeID:          cfg.NodeID,
		cfg:             cfg,
		logger:          cfg.Logger,
		eng:             cfg.Engine,
		idem:            cfg.IdemStore,
		store:           store,
		snap:            snap,
		ctxFlushStore:   ctxFlushStore,
		healthStore:     healthStore,
		runtimeStore:    runtimeStore,
		tail:            tail,
		follower:        NewFollower(cfg.ShardID, store, cfg.Clock),
		lease:           NewLeaseTracker(),
		mode:            ModeInit,
		evCh:            make(chan replicaEvent, 64),
		evStopCh:        make(chan struct{}),
		evDoneCh:        make(chan struct{}),
		stopCtx:         stopCtx,
		stopCancel:      stopCancel,
		catchupSessions: make(map[uint64]*primaryCatchupSession),
	}
	r.follower.SetShardKind(cfg.Kind)
	r.follower.SetLogger(cfg.Logger)
	if cfg.WALCoord != nil && cfg.WALCoord.WAL() != nil {
		r.follower.SetWAL(cfg.WALCoord.WAL())
	}
	r.follower.SetTruncateAppliedFallback(r.truncateAppliedSuffix)
	r.publishSnapshots()
	go r.eventLoop()
	return r, nil
}

func (r *Replica) log() *slog.Logger {
	return defaultLogger(r.logger)
}

func (r *Replica) addBG() bool {
	r.bgMu.Lock()
	defer r.bgMu.Unlock()
	if r.bgClosed {
		return false
	}
	r.bgWG.Add(1)
	return true
}

func (r *Replica) postEvent(ev replicaEvent) bool {
	select {
	case r.evCh <- ev:
		return true
	case <-r.evStopCh:
		return false
	}
}

func (r *Replica) sendEvent(ctx context.Context, ev replicaEvent) bool {
	select {
	case r.evCh <- ev:
		return true
	case <-r.evStopCh:
		return false
	case <-ctx.Done():
		return false
	}
}

func (r *Replica) emitTrace(action string, params []any, extra map[string]any) {
	if r.cfg.TraceSink == nil {
		return
	}
	st := map[string]any{
		"node_id":              r.nodeID,
		"shard_id":             r.shardID,
		"mode":                 r.mode.String(),
		"term":                 r.term,
		"epoch":                r.epoch,
		"open":                 r.open.Load(),
		"promoting":            r.promoting,
		"planned_transfer":     r.plannedTransfer,
		"term_barrier_durable": r.termBarrierDurable,
		"boot_id":              r.cfg.BootID,
		"lease_valid":          r.lease.Valid(r.cfg.Clock.MonoNow()),
		"committed_lsn":        r.store.CommittedLSN(),
		"planned_transfer_lsn": r.plannedTransferLSN,
	}
	if r.replicator != nil {
		st["repl_committed_lsn"] = r.replicator.CommittedLSN()
	}
	for k, v := range extra {
		st[k] = v
	}
	r.cfg.TraceSink(TraceEvent{
		Action: action,
		Params: params,
		State:  st,
	})
}

func (r *Replica) emitTraceOffLoop(action string, params []any, extra map[string]any) {
	if r.cfg.TraceSink == nil {
		return
	}
	ps := r.primarySnap.Load()
	st := map[string]any{
		"node_id":       r.nodeID,
		"shard_id":      r.shardID,
		"open":          r.open.Load(),
		"boot_id":       r.cfg.BootID,
		"lease_valid":   r.lease.Valid(r.cfg.Clock.MonoNow()),
		"committed_lsn": r.store.CommittedLSN(),
	}
	if ps != nil {
		st["mode"] = ps.mode.String()
		st["term"] = ps.term
		st["epoch"] = ps.epoch
		st["promoting"] = ps.promoting
		st["planned_transfer"] = ps.plannedTransfer
		st["term_barrier_durable"] = ps.termBarrierDurable
		if ps.replicator != nil {
			st["repl_committed_lsn"] = ps.replicator.CommittedLSN()
		}
	}
	for k, v := range extra {
		st[k] = v
	}
	r.cfg.TraceSink(TraceEvent{
		Action: action,
		Params: params,
		State:  st,
	})
}

func (r *Replica) publishSnapshots() {
	var tableVer uint64
	var primaryAddr string
	if r.table != nil {
		tableVer = r.table.Version
		if r.primaryNode != "" {
			if n, ok := r.table.Node(r.primaryNode); ok {
				primaryAddr = n.Addr
			}
		}
	}
	transitioning := r.promoting || r.deposeWaitCh != nil || r.catchupStarting || (r.mode != ModeFollower && r.mode != ModeInit)
	var batchAbortGen uint64
	if r.follower != nil && !transitioning {
		batchAbortGen = r.follower.AbortGen()
	}
	r.syncWALAutoSyncLocked()
	r.primarySnap.Store(&replicaPrimarySnap{
		mode:               r.mode,
		promoting:          r.promoting,
		plannedTransfer:    r.plannedTransfer,
		termBarrierDurable: r.termBarrierDurable,
		catchupStarting:    r.catchupStarting,
		catchupDoneWaitCh:  r.catchupDoneWaitCh,
		deposeWaitCh:       r.deposeWaitCh,
		batchAbortGen:      batchAbortGen,
		epoch:              r.epoch,
		term:               r.term,
		primaryNode:        r.primaryNode,
		primaryAddr:        primaryAddr,
		tableVersion:       tableVer,
		table:              r.table,
		replicas:           slices.Clone(r.replicas),
		inSync:             slices.Clone(r.inSync),
		replicator:         r.replicator,
	})
	if r.follower != nil && transitioning {
		r.follower.AbortOrderWaiters()
	}
	// Close any retired catchupDoneWaitCh strictly after publishing the new
	// primarySnap so waiters waking on <-catchupDoneWait always observe the
	// post-transition mode on their subsequent primarySnap.Load().
	if len(r.pendingCloseWaitChs) > 0 {
		for _, ch := range r.pendingCloseWaitChs {
			close(ch)
		}
		r.pendingCloseWaitChs = nil
	}
}

func (r *Replica) syncWALAutoSyncLocked() {
	if r.cfg.WALCoord == nil {
		return
	}
	isPrimary := r.mode == ModePrimary || r.promoting
	autoSync := !isPrimary || len(r.inSync) <= 1
	if r.walAutoSyncInit && r.walAutoSyncVal == autoSync {
		return
	}
	// When leaving buffered-primary mode (false -> true), flush primary WAL if
	// committedLSN is ahead of DurableLSN so CheckLSNOrder (C <= D) passes.
	if autoSync && !r.cfg.WALCoord.IsAutoSync(r.shardID) {
		if w := r.cfg.WALCoord.WAL(); w != nil && r.store != nil && r.store.CommittedLSN() > w.ShardDurableLSN(r.shardID) {
			_ = w.Flush()
		}
	}
	r.cfg.WALCoord.SetShardAutoSync(r.shardID, autoSync)
	r.walAutoSyncInit = true
	r.walAutoSyncVal = autoSync
}

func (r *Replica) nextOpID() uint64 {
	r.activeOpID++
	return r.activeOpID
}

func (r *Replica) cancelActiveOp(waiterErr error) {
	r.activeOpID++
	if r.opCancel != nil {
		r.opCancel()
		r.opCancel = nil
	}
	r.resolvePromoteWaiters(waiterErr)
}

func (r *Replica) resolvePromoteWaiters(err error) {
	if len(r.promoteWaiters) == 0 {
		return
	}
	for _, ch := range r.promoteWaiters {
		ch <- applyTableReply{err: err}
	}
	r.promoteWaiters = nil
}

func (r *Replica) resolvePendingApplyReplies(err error) {
	if len(r.pendingApplyReplies) > 0 {
		for _, ch := range r.pendingApplyReplies {
			ch <- applyTableReply{err: err}
		}
		r.pendingApplyReplies = nil
	}
	r.pendingApplyTable = nil
	r.pendingApplyCtx = nil
}

func (r *Replica) resolvePendingTruncate(err error) {
	if r.pendingTruncate == nil {
		return
	}
	pt := r.pendingTruncate
	r.pendingTruncate = nil
	pt.replyCh <- err
}

func (r *Replica) queuePendingApplyTableLocked(ctx context.Context, tbl *Table, replies []chan applyTableReply) {
	if r.pendingApplyTable == nil || tbl.Version >= r.pendingApplyTable.Version {
		r.pendingApplyTable = tbl
		r.pendingApplyCtx = ctx
	}
	r.pendingApplyReplies = append(r.pendingApplyReplies, replies...)
}

func sendApplyReplies(replies []chan applyTableReply, rep applyTableReply) {
	for i, ch := range replies {
		if i == 0 {
			ch <- rep
		} else {
			ch <- applyTableReply{
				err:      rep.err,
				needStop: rep.needStop,
			}
		}
	}
}

func (r *Replica) finishTaskLocked(opID uint64) {
	if !r.taskRunning || r.taskOpID != opID {
		return
	}
	r.taskRunning = false
	r.taskOpID = 0
	if r.deposeWaitCh != nil {
		// the cancelled task can have appended to the WAL or applied records
		// before it stopped.  the follower takes batches from that state.  a
		// failed truncate latched needs catchup, and the sync must not clear it.
		latched := r.follower.NeedsCatchup()
		r.follower.SyncFromStore()
		if latched {
			r.follower.SetNeedsCatchup(true)
		}
		r.pendingCloseWaitChs = append(r.pendingCloseWaitChs, r.deposeWaitCh)
		r.deposeWaitCh = nil
		r.publishSnapshots()
	}
	r.drainPendingTasksLocked()
}

// waitTaskAfterDepositionLocked runs in a deposition.  when a task still runs,
// it sets deposeWaitCh, and MsgReplBatch waits on it until the task posts its
// completion.  the task can write to the store until then.
func (r *Replica) waitTaskAfterDepositionLocked() {
	if r.taskRunning && r.deposeWaitCh == nil {
		r.deposeWaitCh = make(chan struct{})
	}
}

func (r *Replica) drainPendingTasksLocked() {
	if r.mode == ModeStopped || r.taskRunning {
		return
	}
	if r.pendingApplyTable != nil {
		tbl := r.pendingApplyTable
		ctx := r.pendingApplyCtx
		replies := r.pendingApplyReplies
		r.pendingApplyTable = nil
		r.pendingApplyCtx = nil
		r.pendingApplyReplies = nil
		r.applyTableLocked(ctx, tbl, replies)
		if r.taskRunning || r.mode == ModePrimary || r.promoting {
			r.resolvePendingTruncate(ErrTermStale)
			return
		}
	}
	if r.pendingTruncate != nil {
		pt := r.pendingTruncate
		r.pendingTruncate = nil
		r.handleTruncateApplied(*pt)
	}
}

func (r *Replica) detachFollowerCatchupLocked() chan struct{} {
	if r.followerCatchupCancel != nil {
		r.followerCatchupCancel()
		r.followerCatchupCancel = nil
	}
	done := r.followerCatchupDone
	r.followerCatchupDone = nil
	r.catchupOpID = 0
	r.catchupStarting = false
	if r.catchupDoneWaitCh != nil {
		r.pendingCloseWaitChs = append(r.pendingCloseWaitChs, r.catchupDoneWaitCh)
		r.catchupDoneWaitCh = nil
	}
	return done
}

func (r *Replica) detachReplicatorHooks() {
	r.store.SetReplicationHook(nil)
	r.store.SetReadCommitWaiter(nil)
	if r.cfg.DeferredReclaimer != nil {
		r.cfg.DeferredReclaimer.SetReplicator(nil)
	}
}

func (r *Replica) eventLoop() {
	defer close(r.evDoneCh)
	defer close(r.evStopCh)

	for ev := range r.evCh {
		trace := r.actorTracePre(ev)
		switch e := ev.(type) {
		case evApplyTable:
			r.handleApplyTable(e)
		case evReportAck:
			r.handleReportAck(e)
		case evRevokeIfDeposed:
			r.handleRevokeIfDeposed(e)
		case evHigherTermDepose:
			r.handleHigherTermDepose(e)
		case evTransferPrimary:
			r.handleTransferPrimary(e)
		case evTransferPreFenceAbort:
			r.handleTransferPreFenceAbort(e)
		case evTransferEnterFollower:
			r.handleTransferEnterFollower(e)
		case evTransferCommitted:
			r.handleTransferCommitted(e)
		case evTransferRejected:
			r.handleTransferRejected(e)
		case evTransferDone:
			r.handleTransferDone(e)
		case evTruncateApplied:
			r.handleTruncateApplied(e)
		case evTruncateDone:
			r.handleTruncateDone(e)
		case evPromoteReplicatorReady:
			r.handlePromoteReplicatorReady(e)
		case evPromoteHandoff:
			r.handlePromoteHandoff(e)
		case evPromoteComplete:
			r.handlePromoteComplete(e)
		case evPromoteFailed:
			r.handlePromoteFailed(e)
		case evAdoptCommittedTable:
			r.handleAdoptCommittedTable(e)
		case evCatchupBegin:
			r.handleCatchupBegin(e)
		case evCatchupEnterMode:
			r.handleCatchupEnterMode(e)
		case evCatchupSetDoneWait:
			r.handleCatchupSetDoneWait(e)
		case evCatchupFinish:
			r.handleCatchupFinish(e)
		case evDeposeStepDown:
			r.handleDeposeStepDown(e)
		case evStop:
			r.handleStop(e)
			r.emitActorDispatch(trace)
			return
		}
		r.emitActorDispatch(trace)
	}
}

// ShardID returns the shard identifier managed by this replica.
func (r *Replica) ShardID() uint32 { return r.shardID }

// Kind returns whether this replica backs a run shard or an idempotency shard.
func (r *Replica) Kind() ShardKind { return r.kind }

// Engine returns the backing *engine.Engine for run shards, or nil for idem shards.
func (r *Replica) Engine() *engine.Engine { return r.eng }

// IdemStore returns the backing *IdemStore for idem shards, or nil for run shards.
func (r *Replica) IdemStore() *IdemStore { return r.idem }

// Tail returns the shard's bounded DRAM replication tail.
func (r *Replica) Tail() *Tail { return r.tail }

// SetTailMaxBytes dynamically updates the replication tail ring's byte cap.
func (r *Replica) SetTailMaxBytes(maxBytes int64) {
	if r == nil || r.tail == nil {
		return
	}
	r.tail.SetMaxBytes(maxBytes)
}

// Follower returns the shard's follower receiver.
func (r *Replica) Follower() *Follower { return r.follower }

// Lease returns the shard's monotonic LeaseTracker.
func (r *Replica) Lease() *LeaseTracker { return r.lease }

// LastProposalErr returns the most recent membership proposal error recorded by
// this replica, or an empty string if none has occurred.
func (r *Replica) LastProposalErr() string {
	if r == nil {
		return ""
	}
	_, lastErr, _ := r.proposalWarn.Snapshot()
	return lastErr
}

func (r *Replica) recordProposalResult(ctx context.Context, action, peerID string, err error) {
	expandGateBlocked := (action == "begin_expand" || action == "expand_in_sync") && errors.Is(err, ErrCircuitBreakerOpen)
	result := "ok"
	if expandGateBlocked {
		result = "blocked"
	} else if err != nil {
		result = "err"
	}
	if ctx == nil {
		ctx = context.Background()
	}
	kind := shardKindNames[shardKindIndex(r.kind)]
	metrics.IncrStatestoreReplicaProposalsCounter(ctx, 1, metrics.CounterOpt{
		PkgName: storemetrics.PkgName,
		Tags: map[string]any{
			"shard_kind": kind,
			"action":     action,
			"result":     result,
		},
	})
	if err == nil {
		if recovered, prevConsec, suppressed := r.proposalWarn.Succeed(); recovered {
			r.log().Info("replica: membership proposal recovered",
				"node_id", r.nodeID,
				"shard_id", r.shardID,
				"shard_kind", kind,
				"action", action,
				"peer_id", peerID,
				"prev_consecutive_errs", prevConsec,
				"suppressed_warns", suppressed,
			)
		}
		return
	}
	if r.stopCtx.Err() != nil || errors.Is(err, ErrAlreadyExists) || expandGateBlocked {
		return
	}
	if shouldLog, consec, suppressed := r.proposalWarn.Fail(r.cfg.Clock.MonoNow(), r.cfg.Clock.Now(), err); shouldLog {
		r.log().Warn("replica: membership proposal failed",
			"node_id", r.nodeID,
			"shard_id", r.shardID,
			"shard_kind", kind,
			"action", action,
			"peer_id", peerID,
			"err", err,
			"consecutive_errs", consec,
			"suppressed_warns", suppressed,
		)
	}
}

// Replicator returns the active primary Replicator, or nil if not primary.
func (r *Replica) Replicator() *Replicator {
	if ps := r.primarySnap.Load(); ps != nil {
		return ps.replicator
	}
	return nil
}

// CatchupPacingStats returns a snapshot of this primary shard's catchup write
// pacing telemetry.
func (r *Replica) CatchupPacingStats() CatchupPacingStats {
	if rep := r.Replicator(); rep != nil {
		return rep.CatchupPacingStats()
	}
	return CatchupPacingStats{}
}

// Mode returns the replica's current lifecycle state.
func (r *Replica) Mode() ReplicaMode {
	if ps := r.primarySnap.Load(); ps != nil {
		return ps.mode
	}
	return ModeInit
}

// IsPromoting reports whether the replica is currently executing primary
// promotion (ModeInit with promoting == true).
func (r *Replica) IsPromoting() bool {
	if r == nil {
		return false
	}
	if ps := r.primarySnap.Load(); ps != nil {
		return ps.promoting
	}
	return false
}

// CurrentTerm returns the replica's last reconciled routing-table term.
func (r *Replica) CurrentTerm() uint64 {
	if ps := r.primarySnap.Load(); ps != nil {
		return ps.term
	}
	return 0
}

// IsOpen reports whether the primary replica is currently open for reads and
// writes.
func (r *Replica) IsOpen() bool {
	if !r.open.Load() {
		return false
	}
	if r.storeUnhealthy() != nil {
		return false
	}
	if r.cfg.Coordinator != nil && !r.lease.Valid(r.cfg.Clock.MonoNow()) {
		return false
	}
	return true
}

// HasPlannedTransfer reports whether this replica has voluntarily relinquished
// primary ownership for term (or any term when term == 0) via an active
// ExecuteTransferPrimary and has not yet been rejected or superseded by a
// higher term.
func (r *Replica) HasPlannedTransfer(term uint64) bool {
	ps := r.primarySnap.Load()
	if ps == nil {
		return false
	}
	return ps.plannedTransfer && (term == 0 || ps.term == term)
}

// notePrimaryContact records a batch or a heartbeat from the primary of term.
// a batch with a term below the current term of the replica comes from a
// deposed primary and does not count.
func (r *Replica) notePrimaryContact(term uint64) {
	if term == 0 || term < r.primaryContactTerm.Load() {
		return
	}
	if ps := r.primarySnap.Load(); ps != nil && term < ps.term {
		return
	}
	r.primaryContactMono.Store(int64(r.cfg.Clock.MonoNow()))
	r.primaryContactTerm.Store(term)
}

// heardFromPrimary reports whether the primary of term, or of a newer term,
// sent a batch or a heartbeat in the last maxAge.  a replica that never heard
// from that primary returns false.
func (r *Replica) heardFromPrimary(term uint64, nowMono, maxAge time.Duration) bool {
	contactTerm := r.primaryContactTerm.Load()
	if contactTerm == 0 || contactTerm < term {
		return false
	}
	return nowMono-time.Duration(r.primaryContactMono.Load()) <= maxAge
}

// storeNeedsCatchup reports whether the backing store itself requires full
// snapshot catchup (distinct from the follower receiver's transient gap/catchup
// latch held during an in-flight snapshot install).
func (r *Replica) storeNeedsCatchup() bool {
	if r.storeUnhealthy() != nil {
		return true
	}
	if (r.snap != nil && r.snap.NeedsCatchup()) || (r.idem != nil && r.idem.NeedsCatchup()) {
		return true
	}
	if esc, ok := r.store.(stuckFencedEscalatableStore); ok && esc.NeedsCatchup() {
		return true
	}
	return false
}

// NeedsCatchup reports whether either the backing engine or the follower
// receiver requires catchup before participating in elections or replication.
func (r *Replica) NeedsCatchup() bool {
	if r.storeNeedsCatchup() {
		return true
	}
	return r.follower.NeedsCatchup()
}

// canClearEmptyDiskCatchupForPromotion reports whether a forced election with
// data loss can clear the divergence latch of this replica.  a latch for any
// other divergence stays, because the store can contain records that the WAL
// does not.
func (r *Replica) canClearEmptyDiskCatchupForPromotion(shard ShardRow) bool {
	if r.walHalted() || shard.MinCommittedTerm != 0 || !r.follower.EmptyDiskNeedsCatchup() {
		return false
	}
	walTerm, walLSN, _ := r.durableWALState()
	return walTerm == 0 && walLSN == 0
}

// emptySnapshotResetStager is optionally implemented by FileSnapshotStores that
// support staging an empty LSN-0 snapshot cut during sole-replica AllowDataLoss
// kept-data recovery (RB-13 / P2-B).
type emptySnapshotResetStager interface {
	stageEmptySnapshotForReset() error
}

func hasOtherNonRemovedReplica(tbl *Table, shard ShardRow, selfID string) bool {
	for _, id := range shard.Replicas {
		if id == selfID {
			continue
		}
		if tbl != nil {
			if row, exists := tbl.Node(id); exists && row.Removed {
				continue
			}
		}
		return true
	}
	return false
}

// canResetKeptDataForForceElect reports whether an explicit ForceElect with
// AllowDataLoss (MinCommittedTerm == 0) on the sole remaining non-removed
// replica may wipe and reset a kept-data / install-marker store to empty at
// LSN 0 so an all-kept shard can recover without deleting the node.
func (r *Replica) canResetKeptDataForForceElect(tbl *Table, shard ShardRow) bool {
	if r.walHalted() || r.storeUnhealthy() != nil || shard.MinCommittedTerm != 0 {
		return false
	}
	if len(shard.InSync) != 1 || shard.InSync[0] != r.nodeID {
		return false
	}
	if hasOtherNonRemovedReplica(tbl, shard, r.nodeID) {
		return false
	}
	rt := r.storeRuntime()
	if rt == nil || r.snap == nil {
		return false
	}
	if _, ok := r.snap.(emptySnapshotResetStager); !ok {
		return false
	}
	return rt.KeptData() != nil || rt.NeedsCatchup()
}

func (r *Replica) resetKeptDataToEmptyForForceElect() error {
	if err := r.snap.WipeForInstall(); err != nil {
		return fmt.Errorf("cluster: wipe kept data for force-elect: %w", err)
	}
	if stager, ok := r.snap.(emptySnapshotResetStager); ok {
		if err := stager.stageEmptySnapshotForReset(); err != nil {
			r.snap.AbortSnapshotInstall()
			return fmt.Errorf("cluster: stage empty snapshot for force-elect: %w", err)
		}
	}
	if err := r.snap.ResetFromSnapshot(0, 0, 0); err != nil {
		r.snap.AbortSnapshotInstall()
		return fmt.Errorf("cluster: reset empty snapshot for force-elect: %w", err)
	}
	r.follower.SetNeedsCatchup(false)
	r.setLocalDataWiped(false)
	return nil
}

// NeedsPromotionRetry reports whether this replica is designated as primary in
// shard but is currently idle in ModeInit (neither promoted nor actively
// promoting, not transferring, and not blocked by storage errors or catchup),
// so re-applying the current routing table can retry a transiently failed
// promotion (such as a bounded promotion drain timeout).
func (r *Replica) NeedsPromotionRetry(shard ShardRow) bool {
	if r.walHalted() || r.storeUnhealthy() != nil || r.closedAtTerm(shard.Term) {
		return false
	}
	ps := r.primarySnap.Load()
	if ps == nil {
		return false
	}
	if !r.canResetKeptDataForForceElect(ps.table, shard) {
		if (r.snap != nil && r.snap.NeedsCatchup()) || (r.idem != nil && r.idem.NeedsCatchup()) {
			return false
		}
		if r.follower.NeedsCatchup() {
			soleInSync := len(shard.InSync) == 1 && shard.InSync[0] == r.nodeID
			if !soleInSync || (r.follower.HasFatalDivergence() && !r.canClearEmptyDiskCatchupForPromotion(shard)) {
				return false
			}
		}
	}
	return ps.mode == ModeInit &&
		!ps.promoting &&
		!ps.plannedTransfer &&
		!ps.catchupStarting &&
		ps.term <= shard.Term
}

// closedAtTerm reports whether this process closed the shard at term or later
// and reopened it in the same process incarnation.
func (r *Replica) closedAtTerm(term uint64) bool {
	return r.cfg.ClosedTerm > 0 && term <= r.cfg.ClosedTerm
}

// storeUnhealthy returns the backing store's latched health error when the
// store implements healthCheckStore and has entered an unhealthy state.
func (r *Replica) storeUnhealthy() error {
	if r.healthStore == nil {
		return nil
	}
	return r.healthStore.UnhealthyError()
}

// UnhealthyError returns the backing store's latched health error when the
// replica's storage backend has entered an unhealthy state, or nil otherwise.
func (r *Replica) UnhealthyError() error {
	if r == nil {
		return nil
	}
	return r.storeUnhealthy()
}

// ApplyStalled reports whether the replica's shard runtime apply loop is
// currently stalled.
func (r *Replica) ApplyStalled() bool {
	if r == nil || r.runtimeStore == nil {
		return false
	}
	rt := r.runtimeStore.Runtime()
	return rt != nil && rt.ApplyStalled()
}

// walHalted reports whether the node WAL stopped after a durability error.
// run shards and idempotency shards on this node write to that WAL.
func (r *Replica) walHalted() bool {
	return r.cfg.WALCoord != nil && r.cfg.WALCoord.WAL() != nil && r.cfg.WALCoord.WAL().Halted()
}

// RaftLeaderNowMS returns the most recent coordinator leader wall-clock
// timestamp received via OnReportAck / OnReportAckTagged.
func (r *Replica) RaftLeaderNowMS() int64 {
	return r.raftLeaderNowMS.Load()
}

// OnReportSent records the local monotonic start timestamp before sending a
// coordinator heartbeat report (paired with OnReportAck / OnReportAckTagged).
func (r *Replica) OnReportSent() time.Duration {
	return r.cfg.Clock.MonoNow()
}

func (r *Replica) advanceLeaderNowMS(raftLeaderNowMS int64) {
	if raftLeaderNowMS <= 0 {
		return
	}
	for {
		cur := r.raftLeaderNowMS.Load()
		if raftLeaderNowMS <= cur {
			return
		}
		if r.raftLeaderNowMS.CompareAndSwap(cur, raftLeaderNowMS) {
			return
		}
	}
}

// OnReportAck renews the monotonic lease anchored at reqStartMono for the
// replica's current term and updates the latest coordinator leader wall-clock
// timestamp.
func (r *Replica) OnReportAck(reqStartMono time.Duration, leaseTTL time.Duration, raftLeaderNowMS int64) {
	r.OnReportAckTagged(r.CurrentTerm(), 0, reqStartMono, leaseTTL, raftLeaderNowMS)
}

// OnReportAckTagged routes a term- and epoch-tagged lease renewal through the
// replica's control event loop so stale or cross-term leases can never renew or
// re-open a deposed or transferring primary.
func (r *Replica) OnReportAckTagged(term, epoch uint64, reqStartMono time.Duration, leaseTTL time.Duration, raftLeaderNowMS int64) {
	r.advanceLeaderNowMS(raftLeaderNowMS)
	doneCh := make(chan struct{})
	if !r.postEvent(evReportAck{
		term:            term,
		epoch:           epoch,
		reqStartMono:    reqStartMono,
		leaseTTL:        leaseTTL,
		raftLeaderNowMS: raftLeaderNowMS,
		doneCh:          doneCh,
	}) {
		return
	}
	select {
	case <-doneCh:
	case <-r.evStopCh:
	}
}

func (r *Replica) handleReportAck(ev evReportAck) {
	defer close(ev.doneCh)
	if r.mode == ModeStopped {
		return
	}
	// a halted node WAL or unhealthy backing store refuses every write until
	// repaired or restarted.  the replica closes and takes no new lease, so
	// its reports show open=false and the controller elects a primary on
	// another node.
	if r.walHalted() || r.storeUnhealthy() != nil {
		r.open.Store(false)
		r.lease.Revoke()
		return
	}
	if ev.leaseTTL <= 0 || r.plannedTransfer || r.closedAtTerm(ev.term) {
		return
	}
	if ev.term != r.term {
		return
	}
	// a report sent at the same clock reading as the revoke can be older than
	// the revoke, so it renews nothing.
	if r.leaseFloorSet && ev.reqStartMono <= r.minLeaseReqStartMono {
		return
	}
	if r.mode == ModePrimary {
		nowMono := r.cfg.Clock.MonoNow()
		wasOpen := r.open.Load() && r.lease.Valid(nowMono)
		r.lease.RecordRenewal(ev.reqStartMono, ev.leaseTTL)
		if r.termBarrierDurable && !r.plannedTransfer && r.lease.Valid(nowMono) && !r.store.IsFenced() {
			r.open.Store(true)
			r.publishSnapshots()
			if !wasOpen && r.cfg.OnPrimaryOpen != nil {
				r.cfg.OnPrimaryOpen()
			}
		}
	} else if r.mode == ModeInit && r.promoting {
		// Renew lease while promoting so completePromotion can open once the
		// barrier and openNotBefore wait complete, without opening early.
		r.lease.RecordRenewal(ev.reqStartMono, ev.leaseTTL)
	}
}

// RevokeIfDeposedBy synchronously checks via the replica's control event loop
// whether tbl deposes this replica (missing shard, different primary, boot
// mismatch, or higher term than r.term) and, if so, immediately cancels any
// active promotion or transfer, revokes the monotonic lease, closes, stops the
// active replicator, and transitions deposed followers directly to ModeFollower
// without local rollback.
func (r *Replica) RevokeIfDeposedBy(tbl *Table) bool {
	if tbl == nil {
		return false
	}
	doneCh := make(chan revokeDeposedReply, 1)
	if !r.postEvent(evRevokeIfDeposed{tbl: tbl, doneCh: doneCh}) {
		return false
	}
	rep, err := awaitLoopReply(r, context.Background(), doneCh, nil)
	if err != nil {
		return false
	}
	r.stopAfterDeposition(rep.stopRep, rep.abortCatchup)
	return rep.deposed
}

// stopAfterDeposition stops the replicator and the catchup sessions that a
// deposition took from the event loop.
func (r *Replica) stopAfterDeposition(stopRep *Replicator, abortCatchup bool) {
	if r.addBG() {
		defer r.bgWG.Done()
	}
	if stopRep != nil {
		stopRep.Stop()
	}
	if abortCatchup {
		r.abortAllCatchupSessions(ErrCatchupAborted)
	}
}

// awaitLoopReply waits for the event loop's reply on ch.  when ctx ends
// first, a goroutine waits for the reply and gives it to finish.  without it
// a replicator or a stop that the reply names never runs.
func awaitLoopReply[T any](r *Replica, ctx context.Context, ch <-chan T, finish func(T)) (T, error) {
	loopStopped := r.evStopCh
	var zero T
	select {
	case v := <-ch:
		return v, nil
	case <-loopStopped:
		select {
		case v := <-ch:
			return v, nil
		default:
			return zero, ErrReplicaClosed
		}
	case <-ctx.Done():
		// Stop waits for this goroutine, so the replicator that a late reply
		// names stops before Stop returns.
		tracked := r.addBG()
		go func() {
			if tracked {
				defer r.bgWG.Done()
			}
			var v T
			select {
			case v = <-ch:
			case <-loopStopped:
				select {
				case v = <-ch:
				default:
					return
				}
			}
			if finish != nil {
				finish(v)
			}
		}()
		return zero, ctx.Err()
	}
}

func (r *Replica) recordFence(reason string) {
	if r.cfg.metrics != nil {
		r.cfg.metrics.recordFence(r.kind, reason)
	}
}

func (r *Replica) handleRevokeIfDeposed(ev evRevokeIfDeposed) {
	if r.mode == ModeStopped {
		ev.doneCh <- revokeDeposedReply{}
		return
	}
	// a table older than the table that the loop applied, or than the table
	// that waits in the task slot, carries no news.  a report reply can carry
	// such a table, and it must not depose the primary of a newer table.
	if ev.tbl.Version > 0 && ((r.table != nil && ev.tbl.Version < r.table.Version) ||
		(r.pendingApplyTable != nil && ev.tbl.Version < r.pendingApplyTable.Version)) {
		ev.doneCh <- revokeDeposedReply{}
		return
	}
	sr, ok := ev.tbl.Shard(r.shardID)
	bootMismatch := sr.PrimaryBootID != "" && r.cfg.BootID != "" && sr.PrimaryBootID != r.cfg.BootID
	closedReopen := r.closedAtTerm(sr.Term)
	deposed := !ok ||
		sr.Primary != r.nodeID ||
		sr.Term > r.term ||
		bootMismatch ||
		closedReopen
	if !deposed {
		ev.doneCh <- revokeDeposedReply{}
		return
	}

	r.open.Store(false)
	r.lease.Revoke()
	// only a primary role has a lease to end.  a table that elects this node
	// at a later term ends the lease of the older term only, and every
	// renewal names its term.  without these limits each report moves the
	// floor of every follower to the report time, and a follower that the
	// next table elects can not take a lease at that time.
	heldPrimaryRole := r.mode == ModePrimary || r.promoting || r.plannedTransfer
	if heldPrimaryRole && (!ok || sr.Primary != r.nodeID || bootMismatch || closedReopen) {
		r.minLeaseReqStartMono = r.cfg.Clock.MonoNow()
		r.leaseFloorSet = true
	}
	if r.pendingApplyTable != nil {
		// only a newer table replaces the table that waits in the task slot.
		// the same table, which elects this node at a later term, still runs
		// when the slot is free.  tbl only ends the lease of the older term.
		drop := ev.tbl.Version > r.pendingApplyTable.Version
		if ev.tbl.Version == 0 {
			psr, hasPending := r.pendingApplyTable.Shard(r.shardID)
			drop = !hasPending || !ok || sr.Term > psr.Term || sr.Primary != r.nodeID || bootMismatch || closedReopen
		}
		if drop && ev.tbl.Version > 0 && ok && sr.Primary == r.nodeID && !bootMismatch && !closedReopen {
			// a newer table that still elects this node replaces it.
			r.queuePendingApplyTableLocked(r.pendingApplyCtx, ev.tbl, nil)
		} else if drop {
			r.resolvePendingApplyReplies(ErrTermStale)
		}
	}

	var stopRep *Replicator
	abortCatchup := false
	if heldPrimaryRole {
		r.cancelActiveOp(ErrTermStale)
		r.promoting = false
		r.promoteConfirmRetry = false
		r.plannedTransfer = false
		r.plannedTransferLSN = 0
		r.transferFencing.Store(false)
		r.termBarrierDurable = false
		r.completedTerm.Store(0)
		r.detachReplicatorHooks()
		stopRep = r.replicator
		r.replicator = nil
		abortCatchup = true
		_, _, _, _ = r.store.Fence()
		r.recordFence("deposed")

		// Pure PacificA deposition: keep WAL & memory intact (never roll back
		// locally to a stale committedLSN). Transition directly to ModeFollower
		// when another node is primary; keep fenced in ModeInit if removed or
		// boot-mismatched primary awaiting new term election.
		if ok && slices.Contains(sr.Replicas, r.nodeID) && sr.Primary != r.nodeID {
			if sr.Term > r.term {
				r.term = sr.Term
			}
			r.mode = ModeFollower
			r.keepCommitTrackingEnabled()
			r.follower.SyncFromStore()
			r.follower.UpdateMembership(sr.Epoch, sr.Term)
			r.emitTrace("DeposeToFollower", []any{"revoke_if_deposed", sr.Term}, nil)
		} else {
			r.mode = ModeInit
		}
		r.waitTaskAfterDepositionLocked()
		r.publishSnapshots()
	}

	ev.doneCh <- revokeDeposedReply{
		deposed:      true,
		stopRep:      stopRep,
		abortCatchup: abortCatchup,
	}
}

func (r *Replica) handleHigherTermDepose(ev evHigherTermDepose) {
	if r.mode == ModeStopped {
		ev.doneCh <- higherTermDeposeReply{epoch: r.epoch, term: r.term}
		return
	}
	var stopRep *Replicator
	abortCatchup := false
	if ev.newTerm > r.term && r.pendingApplyTable != nil {
		if psr, hasPending := r.pendingApplyTable.Shard(r.shardID); !hasPending || ev.newTerm > psr.Term {
			r.resolvePendingApplyReplies(ErrTermStale)
		}
	}
	if ev.newTerm > r.term && (r.mode == ModePrimary || r.promoting || r.plannedTransfer) {
		r.open.Store(false)
		r.lease.Revoke()
		r.minLeaseReqStartMono = r.cfg.Clock.MonoNow()
		r.leaseFloorSet = true
		r.cancelActiveOp(ErrTermStale)
		r.promoting = false
		r.promoteConfirmRetry = false
		r.plannedTransfer = false
		r.plannedTransferLSN = 0
		r.transferFencing.Store(false)
		r.termBarrierDurable = false
		r.completedTerm.Store(0)
		r.detachReplicatorHooks()
		stopRep = r.replicator
		r.replicator = nil
		abortCatchup = true
		_, _, _, _ = r.store.Fence()
		r.recordFence("higher_term")

		r.term = ev.newTerm
		r.mode = ModeFollower
		r.keepCommitTrackingEnabled()
		r.follower.SyncFromStore()
		r.follower.UpdateMembership(r.epoch, r.term)
		r.waitTaskAfterDepositionLocked()
		r.publishSnapshots()
		r.emitTrace("DeposeToFollower", []any{"higher_term_batch", ev.newTerm}, nil)
	}
	ev.doneCh <- higherTermDeposeReply{
		epoch:        r.epoch,
		term:         r.term,
		stopRep:      stopRep,
		abortCatchup: abortCatchup,
	}
}

func (r *Replica) keepCommitTrackingEnabled() {
	r.store.EnableCommitTracking(true)
}

// CheckPrimaryRead verifies that this replica is currently an open primary with
// a valid monotonic lease. Lock-free on the hot data plane.
func (r *Replica) CheckPrimaryRead() error {
	_, err := r.checkPrimaryTerm("read")
	return err
}

// CheckPrimaryReadTerm verifies that this replica is currently an open primary
// with a valid monotonic lease and returns the primary's term from the same
// lock-free check. Callers pass the returned term into recheckRead to detect
// cross-term ABA transitions (Term 1 -> Term 2 -> Term 3) across a read.
func (r *Replica) CheckPrimaryReadTerm() (uint64, error) {
	return r.checkPrimaryTerm("read")
}

// CheckPrimaryWrite verifies that this replica is currently an open primary
// with a valid monotonic lease. Lock-free on the hot data plane.
func (r *Replica) CheckPrimaryWrite() error {
	_, err := r.checkPrimaryTerm("write")
	return err
}

func (r *Replica) notPrimaryErr(ps *replicaPrimarySnap, reason string) *NotPrimaryError {
	npe := &NotPrimaryError{
		ShardID: r.shardID,
		Reason:  reason,
	}
	if ps != nil {
		npe.PrimaryNode = ps.primaryNode
		npe.PrimaryAddr = ps.primaryAddr
		npe.Epoch = ps.epoch
		npe.Term = ps.term
		npe.TableVersion = ps.tableVersion
	}
	return npe
}

func (r *Replica) checkPrimaryTerm(op string) (uint64, error) {
	// Read-only check: never mutate r.open from a snapshot that a concurrent
	// promotion or lease renewal on the event loop may have already superseded.
	//
	// Check lease and open before loading primarySnap so a goroutine preempted
	// inside recheckRead across Term 1 -> Term 2 -> Term 3 cannot pair a stale
	// Term-1 primarySnap with a fresh Term-3 lease/open flag. Any Term-3 lease
	// renewal happens-after startPromotionLocked publishes the non-Term-1
	// primarySnap, so the snapshot loaded below is guaranteed to reflect at
	// least the term of the lease that passed.
	if !r.lease.Valid(r.cfg.Clock.MonoNow()) {
		ps := r.primarySnap.Load()
		if ps == nil || ps.mode != ModePrimary {
			mode := ModeInit
			if ps != nil {
				mode = ps.mode
			}
			return 0, r.notPrimaryErr(ps, fmt.Sprintf("%s rejected in mode %s", op, mode))
		}
		return 0, r.notPrimaryErr(ps, fmt.Sprintf("%s rejected: monotonic lease expired", op))
	}
	if err := r.storeUnhealthy(); err != nil {
		return 0, r.notPrimaryErr(r.primarySnap.Load(), fmt.Sprintf("%s rejected: store unhealthy: %v", op, err))
	}
	if !r.open.Load() {
		ps := r.primarySnap.Load()
		if ps == nil || ps.mode != ModePrimary {
			mode := ModeInit
			if ps != nil {
				mode = ps.mode
			}
			return 0, r.notPrimaryErr(ps, fmt.Sprintf("%s rejected in mode %s", op, mode))
		}
		return 0, r.notPrimaryErr(ps, fmt.Sprintf("%s rejected: replica not open", op))
	}
	ps := r.primarySnap.Load()
	if ps == nil || ps.mode != ModePrimary {
		mode := ModeInit
		if ps != nil {
			mode = ps.mode
		}
		return 0, r.notPrimaryErr(ps, fmt.Sprintf("%s rejected in mode %s", op, mode))
	}
	return ps.term, nil
}

// ApplyTable reconciles this replica's role, replication membership, term
// barrier durability, and deposition transitions against tbl sequentially via
// the replica's control event loop.
func (r *Replica) ApplyTable(ctx context.Context, tbl *Table) error {
	if tbl == nil {
		return nil
	}
	replyCh := make(chan applyTableReply, 1)
	if !r.sendEvent(ctx, evApplyTable{ctx: ctx, tbl: tbl, replyCh: replyCh}) {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrReplicaClosed
	}

	rep, err := awaitLoopReply(r, ctx, replyCh, func(rep applyTableReply) {
		r.stopAfterDeposition(rep.stopRep, rep.abortCatchup)
		if rep.needStop {
			// Stop waits for this goroutine, so Stop runs in its own.
			go r.Stop()
		}
	})
	if err != nil {
		return err
	}
	return r.finishApplyTable(rep)
}

func (r *Replica) finishApplyTable(rep applyTableReply) error {
	r.stopAfterDeposition(rep.stopRep, rep.abortCatchup)
	if rep.needStop {
		r.Stop()
		return nil
	}
	return rep.err
}

func (r *Replica) handleApplyTable(ev evApplyTable) {
	r.applyTableLocked(ev.ctx, ev.tbl, []chan applyTableReply{ev.replyCh})
}

func (r *Replica) applyTableLocked(ctx context.Context, tbl *Table, replies []chan applyTableReply) {
	if r.mode == ModeStopped {
		sendApplyReplies(replies, applyTableReply{err: ErrReplicaClosed})
		return
	}
	// a table older than the table that waits in the task slot is stale too.
	// applying it would drop the queued table.
	if tbl.Version > 0 && ((r.table != nil && tbl.Version < r.table.Version) ||
		(r.pendingApplyTable != nil && tbl.Version < r.pendingApplyTable.Version)) {
		sendApplyReplies(replies, applyTableReply{})
		return
	}
	shard, ok := tbl.Shard(r.shardID)
	if !ok || !slices.Contains(shard.Replicas, r.nodeID) {
		// the table removed this node.  it stops serving now, not when the
		// caller gets to Stop, and no running promotion can open it again.
		r.open.Store(false)
		r.lease.Revoke()
		r.cancelActiveOp(ErrReplicaClosed)
		r.completedTerm.Store(0)
		_, _, _, _ = r.store.Fence()
		r.recordFence("removed")
		r.resolvePendingApplyReplies(ErrReplicaClosed)
		r.resolvePendingTruncate(ErrReplicaClosed)
		sendApplyReplies(replies, applyTableReply{needStop: true})
		return
	}
	if shard.Term < r.term || (shard.Term == r.term && shard.Epoch < r.epoch) {
		sendApplyReplies(replies, applyTableReply{})
		return
	}

	// If currently promoting at the same term and not retrying confirmation,
	// apply same-term membership updates in place without restarting promotion.
	// a promotion that retries its confirm also stays when a newer table keeps
	// the shard epoch.  otherwise each table change of any shard restarts it
	// and revokes its lease, and the shard does not open.  the same table
	// applied again still restarts it, and the caller waits for that result.
	if r.promoting && shard.Primary == r.nodeID && shard.Term == r.term && (!r.promoteConfirmRetry || (shard.Epoch == r.epoch && r.table != nil && tbl.Version > r.table.Version)) {
		r.table = tbl
		r.epoch = shard.Epoch
		r.primaryNode = shard.Primary
		r.replicas = slices.Clone(shard.Replicas)
		r.inSync = slices.Clone(shard.InSync)
		rep := r.replicator
		r.publishSnapshots()
		if rep != nil {
			rep.UpdateMembers(shard.Epoch, shard.Term, shard.Replicas, shard.InSync, shard.Expanding)
		}
		sendApplyReplies(replies, applyTableReply{})
		return
	}

	prevMode := r.mode
	prevTerm := r.term
	wasPromoting := r.promoting
	wasPlannedTransfer := r.plannedTransfer

	// Case 1: This node is the shard Primary in tbl.
	if shard.Primary == r.nodeID {
		bootMismatch := shard.PrimaryBootID != "" && r.cfg.BootID != "" && shard.PrimaryBootID != r.cfg.BootID
		if prevMode != ModePrimary && (bootMismatch || r.closedAtTerm(shard.Term)) {
			// Node rebooted with a new BootID while still listed as primary from
			// a previous boot, or reopened the shard in the same boot; stay
			// closed and fenced until a new term is elected.
			r.table = tbl
			r.epoch = shard.Epoch
			r.primaryNode = shard.Primary
			r.replicas = slices.Clone(shard.Replicas)
			r.inSync = slices.Clone(shard.InSync)
			r.emitTrace("DeliverTable", []any{tbl.Version, shard.Term, shard.Epoch, shard.Primary}, nil)
			r.open.Store(false)
			r.follower.UpdateMembership(shard.Epoch, shard.Term)
			r.publishSnapshots()
			sendApplyReplies(replies, applyTableReply{})
			return
		}
		if wasPlannedTransfer && prevTerm == shard.Term {
			// Voluntarily relinquished at prevTerm: stay fenced across unrelated
			// same-term Table.Version bumps until Term+1 arrives or transfer is
			// definitively rejected.
			r.table = tbl
			r.epoch = shard.Epoch
			r.primaryNode = shard.Primary
			r.replicas = slices.Clone(shard.Replicas)
			r.inSync = slices.Clone(shard.InSync)
			r.emitTrace("DeliverTable", []any{tbl.Version, shard.Term, shard.Epoch, shard.Primary}, nil)
			r.open.Store(false)
			r.follower.UpdateMembership(shard.Epoch, shard.Term)
			rep := r.replicator
			r.publishSnapshots()
			// before the fence the transfer still flushes through this
			// replicator.  without the new members it waits for a replica
			// that the table removed, and after an abort every write waits.
			if rep != nil {
				rep.UpdateMembers(shard.Epoch, shard.Term, shard.Replicas, shard.InSync, shard.Expanding)
			}
			sendApplyReplies(replies, applyTableReply{})
			return
		}
		if prevMode == ModePrimary && prevTerm == shard.Term && !wasPlannedTransfer && !wasPromoting {
			r.table = tbl
			r.epoch = shard.Epoch
			r.primaryNode = shard.Primary
			r.replicas = slices.Clone(shard.Replicas)
			r.inSync = slices.Clone(shard.InSync)
			r.emitTrace("DeliverTable", []any{tbl.Version, shard.Term, shard.Epoch, shard.Primary}, nil)
			rep := r.replicator
			r.publishSnapshots()
			if rep != nil {
				rep.UpdateMembers(shard.Epoch, shard.Term, shard.Replicas, shard.InSync, shard.Expanding)
			}
			sendApplyReplies(replies, applyTableReply{})
			return
		}

		// Single task slot: if another lifecycle task (truncate, transfer, or
		// prior promotion) is still running, cancel its context and queue this
		// promotion table until the exiting task posts its completion event.
		if r.taskRunning {
			if prevMode == ModePrimary || wasPromoting || wasPlannedTransfer {
				r.open.Store(false)
				r.lease.Revoke()
			}
			r.cancelActiveOp(ErrTermStale)
			r.resolvePendingTruncate(ErrTermStale)
			r.queuePendingApplyTableLocked(ctx, tbl, replies)
			return
		}

		r.table = tbl
		r.epoch = shard.Epoch
		r.primaryNode = shard.Primary
		r.replicas = slices.Clone(shard.Replicas)
		r.inSync = slices.Clone(shard.InSync)
		r.emitTrace("DeliverTable", []any{tbl.Version, shard.Term, shard.Epoch, shard.Primary}, nil)

		// Start promotion to shard.Term!
		r.startPromotionLocked(ctx, tbl, shard, replies)
		return
	}

	// Case 2: This node is NOT the shard Primary.
	r.resolvePendingApplyReplies(ErrTermStale)
	r.table = tbl
	r.epoch = shard.Epoch
	r.primaryNode = shard.Primary
	r.replicas = slices.Clone(shard.Replicas)
	r.inSync = slices.Clone(shard.InSync)
	r.emitTrace("DeliverTable", []any{tbl.Version, shard.Term, shard.Epoch, shard.Primary}, nil)

	if prevMode == ModePrimary || wasPromoting || wasPlannedTransfer {
		r.open.Store(false)
		r.lease.Revoke()
		r.minLeaseReqStartMono = r.cfg.Clock.MonoNow()
		r.leaseFloorSet = true
		r.cancelActiveOp(ErrTermStale)
		r.promoting = false
		r.promoteConfirmRetry = false
		r.plannedTransfer = false
		r.plannedTransferLSN = 0
		r.transferFencing.Store(false)
		r.termBarrierDurable = false
		r.completedTerm.Store(0)
		if shard.Term > r.term {
			r.term = shard.Term
		}
		r.detachReplicatorHooks()
		oldRep := r.replicator
		r.replicator = nil
		_, _, _, _ = r.store.Fence()
		r.recordFence("deposed")

		// Pure PacificA deposition: preserve durable WAL and memory intact,
		// keep commit tracking enabled, keep the store fenced against any
		// in-flight primary write goroutine, and transition directly to
		// ModeFollower so the new primary reconciles any diverged suffix
		// in-band via NeedTruncate + Anchors (and follower replication unfences
		// once a higher-term batch applies cleanly).
		r.mode = ModeFollower
		r.keepCommitTrackingEnabled()
		r.follower.SyncFromStore()
		r.follower.UpdateMembership(shard.Epoch, shard.Term)
		r.waitTaskAfterDepositionLocked()
		r.publishSnapshots()
		r.emitTrace("DeposeToFollower", []any{"apply_table", shard.Term, wasPlannedTransfer}, nil)
		sendApplyReplies(replies, applyTableReply{
			stopRep:      oldRep,
			abortCatchup: true,
		})
		return
	}

	if shard.Term > r.term {
		r.term = shard.Term
	}
	r.plannedTransfer = false
	if r.mode == ModeInit {
		r.mode = ModeFollower
		// a replica that starts on an empty disk has none of the records that
		// the shard committed.  the latch keeps it out of transfers and
		// elections until a full catchup.  a restart on the same disk keeps
		// its WAL and does not set the latch.
		if walTerm, walLSN, _ := r.durableWALState(); walTerm == 0 && walLSN == 0 && shard.MinCommittedTerm > 0 {
			r.follower.SetEmptyDiskNeedsCatchup()
		}
	}
	if r.mode == ModeFollower && !r.NeedsCatchup() && r.store.IsFenced() && !r.taskRunning {
		walTerm, _, _ := r.durableWALState()
		r.unfenceFollowerLocked(walTerm)
	}
	r.follower.UpdateMembership(shard.Epoch, shard.Term)
	r.publishSnapshots()
	sendApplyReplies(replies, applyTableReply{})
}

func (r *Replica) startPromotionLocked(ctx context.Context, tbl *Table, shard ShardRow, replies []chan applyTableReply) {
	waitCatchupDone := r.detachFollowerCatchupLocked()
	if waitCatchupDone == nil && r.NeedsCatchup() && !r.canResetKeptDataForForceElect(tbl, shard) {
		engNeedsCatchup := (r.snap != nil && r.snap.NeedsCatchup()) || (r.idem != nil && r.idem.NeedsCatchup()) || r.storeUnhealthy() != nil
		soleInSync := len(shard.InSync) == 1 && shard.InSync[0] == r.nodeID
		if soleInSync && !engNeedsCatchup {
			if !r.follower.HasFatalDivergence() {
				r.follower.ClearGapNeedsCatchup()
			} else if r.canClearEmptyDiskCatchupForPromotion(shard) {
				r.follower.SetNeedsCatchup(false)
			}
		}
		if r.NeedsCatchup() {
			r.publishSnapshots()
			sendApplyReplies(replies, applyTableReply{err: ErrCatchupAborted})
			return
		}
	}

	r.cancelActiveOp(ErrTermStale)
	oldRep := r.replicator
	r.replicator = nil
	r.detachReplicatorHooks()

	r.mode = ModeInit
	r.promoting = true
	r.promoteConfirmRetry = false
	r.plannedTransfer = false
	r.plannedTransferLSN = 0
	r.transferFencing.Store(false)
	r.termBarrierDurable = false
	if shard.Term > r.term {
		r.term = shard.Term
	}
	r.open.Store(false)

	nowMono := r.cfg.Clock.MonoNow()
	var openNotBefore time.Duration
	if shard.WaitLeaseBeforeOpen {
		openNotBefore = nowMono + tbl.LeaseTTL() + tbl.MaxDrift()
	}
	if r.cfg.Coordinator != nil {
		if graceUntil := r.cfg.Coordinator.LeaderGraceUntil(); graceUntil > openNotBefore {
			openNotBefore = graceUntil
		}
	}

	opID := r.activeOpID
	opCtx, opCancel := context.WithCancel(r.stopCtx)
	r.opCancel = opCancel
	r.publishSnapshots()

	asyncMode := openNotBefore > nowMono
	if asyncMode {
		// Unplanned failover with LeaseTTL+MaxDrift wait: return immediately so
		// Node.ReconcileTable never blocks other shards hosted on this node.
		sendApplyReplies(replies, applyTableReply{})
	} else {
		r.promoteWaiters = append(r.promoteWaiters, replies...)
	}

	if !r.addBG() {
		opCancel()
		r.promoting = false
		r.publishSnapshots()
		if !asyncMode {
			r.resolvePromoteWaiters(ErrReplicaClosed)
		}
		return
	}

	r.taskRunning = true
	r.taskOpID = opID

	var callerCtx context.Context
	if !asyncMode {
		callerCtx = ctx
	}
	go func() {
		defer r.bgWG.Done()
		defer opCancel()
		r.emitActorTask("Actor.TaskStart", "promote", opID)
		defer r.emitActorTask("Actor.TaskEnd", "promote", opID)
		r.runPromotionTask(opID, opCtx, callerCtx, oldRep, waitCatchupDone, tbl, shard, openNotBefore, asyncMode)
	}()
}

func (r *Replica) propose(ctx context.Context, cmd Command) (*Table, error) {
	if r.cfg.ProposeFunc != nil {
		return r.cfg.ProposeFunc(ctx, cmd)
	}
	if r.cfg.Coordinator != nil {
		return r.cfg.Coordinator.Propose(ctx, cmd)
	}
	return nil, ErrNotLeader
}

func (r *Replica) runPromotionTask(
	opID uint64,
	opCtx context.Context,
	callerCtx context.Context,
	oldRep *Replicator,
	waitCatchupDone chan struct{},
	tbl *Table,
	shard ShardRow,
	openNotBefore time.Duration,
	asyncMode bool,
) {
	promotedTerm := shard.Term
	r.waitBatchesOutside()
	if oldRep != nil {
		oldRep.Stop()
	}
	r.abortAllCatchupSessions(ErrCatchupAborted)

	if waitCatchupDone != nil {
		select {
		case <-waitCatchupDone:
		case <-opCtx.Done():
			r.postPromoteFailed(opID, promotedTerm, ErrTermStale)
			return
		}
		if r.NeedsCatchup() && !r.canResetKeptDataForForceElect(tbl, shard) {
			engNeedsCatchup := (r.snap != nil && r.snap.NeedsCatchup()) || (r.idem != nil && r.idem.NeedsCatchup()) || r.storeUnhealthy() != nil
			soleInSync := len(shard.InSync) == 1 && shard.InSync[0] == r.nodeID
			if soleInSync && !engNeedsCatchup {
				if !r.follower.HasFatalDivergence() {
					r.follower.ClearGapNeedsCatchup()
				} else if r.canClearEmptyDiskCatchupForPromotion(shard) {
					r.follower.SetNeedsCatchup(false)
				}
			}
			if r.NeedsCatchup() {
				r.postPromoteFailed(opID, promotedTerm, ErrCatchupAborted)
				return
			}
		}
	}

	if opCtx.Err() != nil {
		r.postPromoteFailed(opID, promotedTerm, ErrTermStale)
		return
	}

	if r.NeedsCatchup() && r.canResetKeptDataForForceElect(tbl, shard) {
		if err := r.resetKeptDataToEmptyForForceElect(); err != nil {
			r.postPromoteFailed(opID, promotedTerm, err)
			return
		}
	}

	r.follower.UpdateMembership(shard.Epoch, shard.Term)
	r.follower.DrainInFlightDurable()
	r.open.Store(false)

	sim.BuggifyYield("replica.promote.before_fence")
	r.recordFence("promote")
	if _, _, _, err := r.store.Fence(); err != nil {
		r.postPromoteFailed(opID, promotedTerm, fmt.Errorf("cluster: fence before promotion: %w", err))
		return
	}

	if asyncMode {
		r.runAsyncPromotion(opID, opCtx, tbl, shard, promotedTerm, openNotBefore)
		return
	}

	syncCtx := opCtx
	var cancelSync context.CancelFunc
	var stopSyncLink func() bool
	if callerCtx != nil {
		syncCtx, cancelSync = context.WithCancel(callerCtx)
		stopSyncLink = context.AfterFunc(opCtx, cancelSync)
		defer func() {
			stopSyncLink()
			cancelSync()
		}()
	}

	rep, curLSN, barrierTargetLSN, needBarrierReplication, enableCommitForward, err := r.setupPromotionReplicator(syncCtx, opCtx, opID, shard, promotedTerm)
	if err != nil {
		r.postPromoteFailed(opID, promotedTerm, err)
		return
	}

	if needBarrierReplication {
		rep.SetHeadLSN(barrierTargetLSN)
		sim.BuggifyYield("replica.promote.before_wait_barrier")
		committed, err := rep.WaitCommittedOrPeerFailure(syncCtx, barrierTargetLSN)
		if err != nil {
			r.stopSupersededReplicator(rep)
			r.postPromoteFailed(opID, promotedTerm, err)
			return
		}
		if !committed {
			// At least one InSync peer is not yet ready; hand off barrier
			// completion to continue asynchronously on this goroutine so
			// ApplyTable never deadlocks waiting on peers.
			r.postEvent(evPromoteHandoff{opID: opID, term: promotedTerm})
			latestTbl, latestShard, waitErr := r.waitBarrierCommitted(opCtx, rep, barrierTargetLSN, tbl, shard, promotedTerm)
			if waitErr != nil {
				r.stopSupersededReplicator(rep)
				r.postPromoteFailed(opID, promotedTerm, waitErr)
				return
			}
			if latestTbl != nil {
				tbl = latestTbl
				shard = latestShard
			}
			if err := r.completePromotion(opCtx, opCtx, opID, rep, tbl, shard, promotedTerm, curLSN, enableCommitForward, true); err != nil {
				r.stopSupersededReplicator(rep)
				r.postPromoteFailed(opID, promotedTerm, err)
			}
			return
		}
	}

	err = r.completePromotion(syncCtx, opCtx, opID, rep, tbl, shard, promotedTerm, curLSN, enableCommitForward, false)
	if err != nil {
		if !isDefinitivePromotionErr(err) && !errors.Is(err, context.DeadlineExceeded) && r.storeUnhealthy() == nil && syncCtx.Err() == nil && opCtx.Err() == nil {
			// Keep the active replicator and retry CmdConfirmTermBarrier in the
			// background so a transient Raft/RPC hiccup does not permanently
			// strand the shard in ModeInit.
			r.postEvent(evPromoteHandoff{
				opID:         opID,
				term:         promotedTerm,
				err:          err,
				confirmRetry: true,
			})
			if sleepErr := sleepClock(opCtx, r.cfg.Clock, 50*time.Millisecond); sleepErr != nil {
				r.stopSupersededReplicator(rep)
				r.postPromoteFailed(opID, promotedTerm, sleepErr)
				return
			}
			if retryErr := r.completePromotion(opCtx, opCtx, opID, rep, tbl, shard, promotedTerm, curLSN, enableCommitForward, true); retryErr != nil {
				r.stopSupersededReplicator(rep)
				r.postPromoteFailed(opID, promotedTerm, retryErr)
			}
			return
		}
		r.stopSupersededReplicator(rep)
		r.postPromoteFailed(opID, promotedTerm, err)
	}
}

func (r *Replica) stopSupersededReplicator(rep *Replicator) {
	if rep == nil {
		return
	}
	if r.Replicator() == rep {
		r.detachReplicatorHooks()
	}
	rep.Stop()
}

func (r *Replica) postPromoteFailed(opID, term uint64, err error) {
	r.postEvent(evPromoteFailed{opID: opID, term: term, err: err})
}

func (r *Replica) handlePromoteReplicatorReady(ev evPromoteReplicatorReady) {
	if ev.opID != r.activeOpID || r.mode != ModeInit || !r.promoting || r.term != ev.term {
		ev.ackCh <- false
		return
	}
	r.replicator = ev.rep
	if r.table != nil {
		if row, ok := r.table.Shard(r.shardID); ok && row.Term == ev.term && row.Primary == r.nodeID {
			ev.rep.UpdateMembers(row.Epoch, row.Term, row.Replicas, row.InSync, row.Expanding)
		}
	}
	r.publishSnapshots()
	ev.ackCh <- true
}

func (r *Replica) handlePromoteHandoff(ev evPromoteHandoff) {
	if ev.opID != r.activeOpID || !r.promoting {
		return
	}
	if ev.confirmRetry {
		r.promoteConfirmRetry = true
	}
	r.resolvePromoteWaiters(ev.err)
}

func (r *Replica) handlePromoteComplete(ev evPromoteComplete) {
	if ev.opID != r.activeOpID || r.mode != ModeInit || !r.promoting || r.term != ev.term {
		ev.replyCh <- ErrTermStale
		return
	}

	tbl := ev.tbl
	shard := ev.shard
	effectiveEpoch := ev.effectiveEpoch
	if r.table != nil && (tbl == nil || r.table.Version > tbl.Version) {
		if row, ok := r.table.Shard(r.shardID); ok {
			if row.Term != ev.term || row.Primary != r.nodeID {
				r.promoting = false
				r.promoteConfirmRetry = false
				r.replicator = nil
				r.publishSnapshots()
				r.resolvePromoteWaiters(ErrTermStale)
				ev.replyCh <- ErrTermStale
				return
			}
			tbl = r.table
			shard = row
			effectiveEpoch = row.Epoch
			ev.rep.UpdateMembers(row.Epoch, row.Term, row.Replicas, row.InSync, row.Expanding)
		}
	}

	if r.NeedsCatchup() {
		r.promoting = false
		r.promoteConfirmRetry = false
		r.replicator = nil
		r.publishSnapshots()
		r.resolvePromoteWaiters(ErrNeedCatchup)
		ev.replyCh <- ErrNeedCatchup
		return
	}

	// the hooks go in after the op check, so a deposed promotion never leaves
	// its replicator in the store.  they go in before the unfence, so no write
	// can stage without the replicator.
	r.store.SetReplicationHook(ev.rep)
	r.store.SetReadCommitWaiter(ev.rep.WaitCommitted)
	if r.cfg.DeferredReclaimer != nil {
		r.cfg.DeferredReclaimer.SetReplicator(ev.rep)
	}
	r.store.Unfence(ev.term)
	if r.NeedsCatchup() || r.store.IsFenced() {
		// Unfence kept the fence because the store needs catchup, for example
		// after a stuck fenced escalation.  stop the promotion, so a shard
		// that the WAL forgot does not become primary.
		r.detachReplicatorHooks()
		r.promoting = false
		r.promoteConfirmRetry = false
		r.replicator = nil
		r.publishSnapshots()
		r.resolvePromoteWaiters(ErrNeedCatchup)
		ev.replyCh <- ErrNeedCatchup
		return
	}
	if r.cfg.OnUnfence != nil {
		r.cfg.OnUnfence()
	}
	// the promotion task cancels its own context when it returns.  the next
	// task must not cancel it, because completePromotion can still be waiting
	// for this reply, and on a cancel it stops the replicator installed here.
	r.opCancel = nil
	r.table = tbl
	r.epoch = effectiveEpoch
	r.term = ev.term
	r.replicas = slices.Clone(shard.Replicas)
	r.inSync = slices.Clone(shard.InSync)
	r.mode = ModePrimary
	r.completedTerm.Store(ev.term)
	r.promoting = false
	r.promoteConfirmRetry = false
	r.termBarrierDurable = true
	r.plannedTransfer = false
	r.plannedTransferLSN = 0
	r.transferFencing.Store(false)
	r.replicator = ev.rep
	// In lease-enforced cluster mode (Coordinator != nil), only open once a
	// valid monotonic lease covers this term; otherwise remain closed in
	// ModePrimary until the next OnReportAckTagged grants a lease.
	canOpen := r.cfg.Coordinator == nil || r.lease.Valid(r.cfg.Clock.MonoNow())
	prevOpen := r.open.Swap(canOpen)
	r.publishSnapshots()
	if canOpen && !prevOpen && r.cfg.OnPrimaryOpen != nil {
		r.cfg.OnPrimaryOpen()
	}
	r.resolvePromoteWaiters(nil)
	ev.replyCh <- nil
	r.finishTaskLocked(ev.opID)
}

func (r *Replica) handlePromoteFailed(ev evPromoteFailed) {
	if ev.opID != r.activeOpID {
		r.finishTaskLocked(ev.opID)
		return
	}
	r.promoting = false
	r.promoteConfirmRetry = false
	if r.replicator != nil {
		r.detachReplicatorHooks()
		oldRep := r.replicator
		r.replicator = nil
		if r.addBG() {
			go func() {
				defer r.bgWG.Done()
				oldRep.Stop()
			}()
		}
	}
	r.publishSnapshots()
	r.resolvePromoteWaiters(ev.err)
	r.finishTaskLocked(ev.opID)
}

func (r *Replica) handleAdoptCommittedTable(ev evAdoptCommittedTable) {
	if r.mode != ModePrimary || r.term != ev.expectedTerm || ev.updatedTbl == nil {
		return
	}
	if r.table != nil && ev.updatedTbl.Version <= r.table.Version {
		return
	}
	row, has := ev.updatedTbl.Shard(r.shardID)
	if !has || row.Term != ev.expectedTerm || row.Primary != r.nodeID {
		return
	}
	r.table = ev.updatedTbl
	r.epoch = row.Epoch
	r.replicas = slices.Clone(row.Replicas)
	r.inSync = slices.Clone(row.InSync)
	r.publishSnapshots()
}

func isDefinitivePromotionErr(err error) bool {
	return errors.Is(err, ErrInvalidCommand) ||
		errors.Is(err, ErrEpochMismatch) ||
		errors.Is(err, ErrTermStale) ||
		errors.Is(err, ErrNotPrimary) ||
		errors.Is(err, ErrShardNotFound) ||
		errors.Is(err, ErrNodeNotFound) ||
		errors.Is(err, ErrReplicaClosed) ||
		errors.Is(err, ErrNeedCatchup)
}

func (r *Replica) runAsyncPromotion(
	opID uint64,
	promoteCtx context.Context,
	tbl *Table,
	shard ShardRow,
	promotedTerm uint64,
	openNotBefore time.Duration,
) {
	rep, curLSN, barrierTargetLSN, needBarrierReplication, enableCommitForward, err := r.setupPromotionReplicator(promoteCtx, promoteCtx, opID, shard, promotedTerm)
	if err != nil {
		r.postPromoteFailed(opID, promotedTerm, err)
		return
	}

	// Overlap RecTermBarrier replication with the local LeaseTTL + MaxDrift wait
	// so total unplanned failover latency stays bounded by ~LeaseTTL + MaxDrift
	// while never advancing MinCommittedTerm before both complete.
	if needBarrierReplication {
		rep.SetHeadLSN(barrierTargetLSN)
		latestTbl, latestShard, waitErr := r.waitBarrierCommitted(promoteCtx, rep, barrierTargetLSN, tbl, shard, promotedTerm)
		if waitErr != nil {
			r.stopSupersededReplicator(rep)
			r.postPromoteFailed(opID, promotedTerm, waitErr)
			return
		}
		if latestTbl != nil {
			tbl = latestTbl
			shard = latestShard
		}
	}

	sim.BuggifyYield("replica.promote.before_lease_wait")
	if rem := openNotBefore - r.cfg.Clock.MonoNow(); rem > 0 {
		if err := sleepClock(promoteCtx, r.cfg.Clock, rem); err != nil {
			r.stopSupersededReplicator(rep)
			r.postPromoteFailed(opID, promotedTerm, err)
			return
		}
	}

	if promoteCtx.Err() != nil {
		r.stopSupersededReplicator(rep)
		r.postPromoteFailed(opID, promotedTerm, ErrTermStale)
		return
	}
	if r.cfg.Coordinator != nil {
		if curTbl := r.cfg.Coordinator.Table(); curTbl != nil && curTbl.Version >= tbl.Version {
			row, ok := curTbl.Shard(r.shardID)
			if !ok || row.Primary != r.nodeID || row.Term != promotedTerm {
				r.stopSupersededReplicator(rep)
				r.postPromoteFailed(opID, promotedTerm, ErrTermStale)
				return
			}
			if curTbl.Version > tbl.Version {
				tbl = curTbl
				shard = row
				rep.UpdateMembers(row.Epoch, row.Term, row.Replicas, row.InSync, row.Expanding)
			}
		}
	}

	if err := r.completePromotion(promoteCtx, promoteCtx, opID, rep, tbl, shard, promotedTerm, curLSN, enableCommitForward, true); err != nil {
		r.stopSupersededReplicator(rep)
		r.postPromoteFailed(opID, promotedTerm, err)
	}
}

func (r *Replica) setupPromotionReplicator(
	ctx context.Context,
	promoteCtx context.Context,
	opID uint64,
	shard ShardRow,
	promotedTerm uint64,
) (*Replicator, uint64, uint64, bool, func(), error) {
	ps := r.primarySnap.Load()
	if promoteCtx.Err() != nil || ps == nil || ps.mode != ModeInit || !ps.promoting || ps.term != promotedTerm {
		return nil, 0, 0, false, nil, ErrTermStale
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, 0, false, nil, err
	}

	// Sync follower watermarks from durable WAL state without draining
	// uncommitted pendingReplicated records yet; pending records are drained
	// only after RecTermBarrier commits and CmdConfirmTermBarrier succeeds in
	// completePromotion so an aborted promotion never marks unconfirmed entries
	// applied or committed.
	r.follower.SyncFromStore()

	walPrevTerm, walPrevLSN, walPrevHash := r.durableWALState()
	// a WAL without a record of the last confirmed term, or that ends below
	// the local commit point, misses committed records.  as primary it would
	// make the other replicas drop those records.
	if walPrevTerm < shard.MinCommittedTerm || walPrevLSN < r.store.CommittedLSN() {
		return nil, 0, 0, false, nil, fmt.Errorf("%w: wal at term %d lsn %d, shard min committed term %d, local committed lsn %d",
			ErrNeedCatchup, walPrevTerm, walPrevLSN, shard.MinCommittedTerm, r.store.CommittedLSN())
	}

	var barrierTargetLSN uint64
	if walPrevTerm < shard.Term {
		sim.BuggifyYield("replica.promote.before_append_barrier")
		barrierLSN, err := r.store.AppendTermBarrier(shard.Term)
		if err != nil {
			return nil, 0, 0, false, nil, fmt.Errorf("cluster: append term barrier term=%d: %w", shard.Term, err)
		}
		_, afterLSN, afterHash := r.durableWALState()
		if afterLSN == 0 {
			afterLSN = barrierLSN
		}
		barrierTargetLSN = afterLSN
		r.emitTraceOffLoop("PromoteAppendBarrier", []any{shard.Term, afterLSN}, nil)
		if afterLSN > 0 {
			barrierRec := wal.Record{
				Type:       wal.RecTermBarrier,
				ShardID:    r.shardID,
				Term:       shard.Term,
				LSN:        afterLSN,
				PrefixHash: afterHash,
				Payload: wal.EncodeTermBarrier(wal.TermBarrierPayload{
					Term:     shard.Term,
					PrevTerm: walPrevTerm,
					PrevLSN:  walPrevLSN,
				}),
			}
			if r.tail.MaxLSN() != walPrevLSN || (walPrevLSN > 0 && r.tail.MinLSN() == 0) {
				r.seedTailFromWAL(walPrevTerm, walPrevLSN, walPrevHash)
			}
			r.tail.Append(barrierRec)
		}
	} else {
		if r.tail.MaxLSN() != walPrevLSN || (walPrevLSN > 0 && r.tail.MinLSN() == 0) {
			r.seedTailFromWAL(walPrevTerm, walPrevLSN, walPrevHash)
		}
		// A promotion at this term can fail after CmdConfirmTermBarrier has
		// already confirmed shard.MinCommittedTerm == shard.Term (for example,
		// when the pending-replicated drain times out). The WAL then still ends
		// with inherited records and the term barrier above CommittedLSN that
		// have not been committed or applied on this replica yet. Wait for them
		// to commit and apply before opening, while still allowing a primary
		// restored after a rejected planned transfer at a term it already
		// completed to reopen without waiting on its own staged suffix.
		inheritedUncommitted := r.completedTerm.Load() != shard.Term && walPrevLSN > r.store.CommittedLSN()
		if inheritedUncommitted || (walPrevLSN > 0 && shard.MinCommittedTerm < shard.Term) {
			barrierTargetLSN = walPrevLSN
		}
	}

	_, curLSN, _ := r.durableWALState()
	r.keepCommitTrackingEnabled()
	needBarrierReplication := barrierTargetLSN > 0 && r.cfg.Transport != nil

	// the replicator starts committed at the store's committed LSN and its
	// head at the WAL tip.  a WAL record above that point commits only after
	// InSync and Expanding ack it, so a record that only this node has is
	// never declared committed to followers or to a client retry.
	commitBase := min(r.store.CommittedLSN(), curLSN)
	var repBarrierLSN uint64
	if needBarrierReplication {
		repBarrierLSN = barrierTargetLSN
	}
	var repWAL *wal.WAL
	if r.cfg.WALCoord != nil {
		repWAL = r.cfg.WALCoord.WAL()
	}
	// lastCommitted is written before the forwarding check, so a commit that
	// OnCommitted skips while forwarding is off still reaches the store when
	// enableCommitForward runs.  the same switch lets followers learn commit
	// points above commitBase.
	var commitForwardEnabled atomic.Bool
	var lastCommitted atomic.Uint64
	enableCommitForward := func() {
		commitForwardEnabled.Store(true)
		r.store.SetCommittedLSN(lastCommitted.Load())
	}
	rep := NewReplicator(ReplicatorConfig{
		ShardID:       r.shardID,
		NodeID:        r.nodeID,
		Epoch:         shard.Epoch,
		Term:          promotedTerm,
		BaseLSN:       commitBase,
		BarrierLSN:    repBarrierLSN,
		TermConfirmed: commitForwardEnabled.Load,
		Logger:        r.logger,
		shardKind:     r.kind,
		metrics:       r.cfg.metrics,
		Replicas:      shard.Replicas,
		InSync:        shard.InSync,
		Expanding:     shard.Expanding,
		Clock:         r.cfg.Clock,
		Transport:     r.cfg.Transport,
		Tail:          r.tail,
		WAL:           repWAL,
		SetAutoSync: func(enabled bool) {
			if r.cfg.WALCoord != nil {
				r.cfg.WALCoord.SetShardAutoSync(r.shardID, enabled)
			}
		},
		MaxBatchBytes:                r.cfg.MaxBatchBytes,
		MaxBatchRecords:              r.cfg.MaxBatchRecords,
		MaxInFlightBatches:           r.cfg.MaxInFlightBatches,
		MaxInFlightBulkBatches:       r.cfg.MaxInFlightBulkBatches,
		MaxInFlightBytes:             r.cfg.MaxInFlightBytes,
		MaxBulkBatchBytes:            r.cfg.MaxBulkBatchBytes,
		BulkCoalesceRecordBytes:      r.cfg.BulkCoalesceRecordBytes,
		PipelineMinControlBatchBytes: r.cfg.PipelineMinControlBatchBytes,
		NodeByteBudget:               r.cfg.ReplNodeByteBudget,
		SlowFollowerFloorBytesPerSec: r.cfg.SlowFollowerFloorBytesPerSec,
		AckTimeout:                   r.cfg.AckTimeout,
		TimeoutEvictAfter:            r.cfg.TimeoutEvictAfter,
		SlowFollowerThresholdUS:      r.cfg.SlowFollowerThresholdUS,
		SlowFollowerDuration:         r.cfg.SlowFollowerDuration,
		CatchupReadyLag:              r.cfg.CatchupReadyLag,
		RetryBackoff:                 r.cfg.RetryBackoff,
		ResolveAddr:                  r.resolveNodeAddr,
		PeerBootID: func(nodeID string) string {
			n, _ := r.currentTableForPropose().Node(nodeID)
			return n.BootID
		},
		OnCommitted: func(lsn uint64) {
			lastCommitted.Store(lsn)
			if commitForwardEnabled.Load() {
				r.store.SetCommittedLSN(lsn)
			}
		},
		OnSlowFollower: r.handleSlowFollower,
		OnBeginExpand: func(peerID string, peerBootID string) {
			r.handleBeginExpand(promotedTerm, peerID, peerBootID)
		},
		OnExpandingReady: func(peerID string, peerBootID string) {
			r.handleExpandingReady(promotedTerm, peerID, peerBootID)
		},
		OnPeerNeedCatchup: r.handlePeerNeedCatchup,
		FlushPrimaryWAL: func() (uint64, error) {
			if err := r.flushStoreWAL(); err != nil {
				return 0, err
			}
			_, dur, _ := r.durableWALState()
			return dur, nil
		},
		VerifyPrimaryLease: func() error {
			if r.transferFencing.Load() {
				return ErrNotPrimary
			}
			snap := r.primarySnap.Load()
			if snap == nil {
				return ErrNotPrimary
			}
			if snap.promoting && snap.mode == ModeInit && snap.term == promotedTerm {
				return nil
			}
			if snap.plannedTransfer && snap.mode == ModePrimary && snap.term == promotedTerm && !r.store.IsFenced() {
				if r.cfg.Coordinator == nil || r.lease.Valid(r.cfg.Clock.MonoNow()) {
					return nil
				}
				return ErrNotPrimary
			}
			if r.cfg.Coordinator != nil {
				return r.CheckPrimaryWrite()
			}
			if snap.mode != ModePrimary || !r.open.Load() || r.store.IsFenced() {
				return ErrNotPrimary
			}
			return nil
		},
	})
	rep.SetHeadLSN(curLSN)

	ackCh := make(chan bool, 1)
	if !r.sendEvent(promoteCtx, evPromoteReplicatorReady{
		opID:  opID,
		term:  promotedTerm,
		rep:   rep,
		ackCh: ackCh,
	}) {
		rep.Stop()
		return nil, 0, 0, false, nil, ErrTermStale
	}
	var accepted bool
	select {
	case accepted = <-ackCh:
	case <-promoteCtx.Done():
		rep.Stop()
		return nil, 0, 0, false, nil, ErrTermStale
	case <-r.evStopCh:
		rep.Stop()
		return nil, 0, 0, false, nil, ErrReplicaClosed
	}
	if !accepted {
		rep.Stop()
		return nil, 0, 0, false, nil, ErrTermStale
	}

	// completePromotion raises the store's committed LSN to this value, so it
	// is the commit base and not the WAL tip.
	return rep, commitBase, barrierTargetLSN, needBarrierReplication, enableCommitForward, nil
}

func (r *Replica) completePromotion(
	ctx context.Context,
	promoteCtx context.Context,
	opID uint64,
	rep *Replicator,
	tbl *Table,
	shard ShardRow,
	promotedTerm uint64,
	curLSN uint64,
	enableCommitForward func(),
	retryTransientConfirm bool,
) error {
	effectiveEpoch := shard.Epoch

	// Propose CmdConfirmTermBarrier ONLY after RecTermBarrier(term) is durable
	// on local NVMe disk, durably replicated to every member of InSync, and
	// any required local LeaseTTL + MaxDrift wait has elapsed so a crash
	// mid-wait never advances MinCommittedTerm prematurely.
	if (r.cfg.ProposeFunc != nil || r.cfg.Coordinator != nil) && shard.MinCommittedTerm < shard.Term {
		backoff := 50 * time.Millisecond
		for {
			var curTbl *Table
			if r.cfg.Coordinator != nil {
				if ct := r.cfg.Coordinator.Table(); ct != nil && ct.Version >= tbl.Version {
					curTbl = ct
				}
			}
			if ps := r.primarySnap.Load(); ps != nil && ps.table != nil && ps.table.Version >= tbl.Version && (curTbl == nil || ps.table.Version > curTbl.Version) {
				curTbl = ps.table
			}
			if curTbl != nil {
				row, ok := curTbl.Shard(r.shardID)
				if !ok || row.Primary != r.nodeID || row.Term != promotedTerm {
					return ErrTermStale
				}
				if row.MinCommittedTerm >= promotedTerm {
					shard = row
					effectiveEpoch = row.Epoch
					tbl = curTbl
					rep.UpdateMembers(row.Epoch, row.Term, row.Replicas, row.InSync, row.Expanding)
					break
				}
				if row.Epoch > effectiveEpoch {
					shard = row
					effectiveEpoch = row.Epoch
					tbl = curTbl
					rep.UpdateMembers(row.Epoch, row.Term, row.Replicas, row.InSync, row.Expanding)
				}
			}

			sim.BuggifyYield("replica.promote.before_confirm_barrier")
			updatedTbl, err := r.propose(ctx, Command{
				Type:           CmdConfirmTermBarrier,
				ShardID:        r.shardID,
				ExpectedEpoch:  effectiveEpoch,
				ExpectedTerm:   promotedTerm,
				NodeID:         r.nodeID,
				ProposerNodeID: r.nodeID,
				ProposerBootID: r.cfg.BootID,
				Term:           promotedTerm,
			})
			if err == nil {
				if updatedTbl != nil {
					if row, ok := updatedTbl.Shard(r.shardID); ok {
						shard = row
						effectiveEpoch = row.Epoch
						rep.UpdateMembers(row.Epoch, row.Term, row.Replicas, row.InSync, row.Expanding)
					}
					tbl = updatedTbl
				}
				r.emitTraceOffLoop("ConfirmTermBarrier", []any{promotedTerm, effectiveEpoch}, nil)
				break
			}
			if errors.Is(err, ErrEpochMismatch) && r.cfg.Coordinator != nil {
				latestTbl := r.cfg.Coordinator.Table()
				if row, ok := latestTbl.Shard(r.shardID); ok && row.Epoch <= effectiveEpoch && row.MinCommittedTerm < promotedTerm {
					// the cache of a RemoteCoordinator can lag the table that
					// rejected the confirm.  read a newer table version.
					watchCtx, cancel := withClockTimeout(ctx, r.cfg.Clock, latestTbl.LeaseTTL())
					if next, werr := r.cfg.Coordinator.Watch(watchCtx, latestTbl.Version); werr == nil && next != nil {
						latestTbl = next
					}
					cancel()
				}
				if latestTbl != nil {
					if row, ok := latestTbl.Shard(r.shardID); ok && row.Primary == r.nodeID && row.Term == promotedTerm {
						if row.MinCommittedTerm >= promotedTerm {
							shard = row
							effectiveEpoch = row.Epoch
							tbl = latestTbl
							rep.UpdateMembers(row.Epoch, row.Term, row.Replicas, row.InSync, row.Expanding)
							break
						}
						if row.Epoch > effectiveEpoch {
							shard = row
							effectiveEpoch = row.Epoch
							tbl = latestTbl
							rep.UpdateMembers(row.Epoch, row.Term, row.Replicas, row.InSync, row.Expanding)
							continue
						}
					}
				}
			}
			definitive := isDefinitivePromotionErr(err)
			if !retryTransientConfirm || definitive || ctx.Err() != nil || promoteCtx.Err() != nil {
				return fmt.Errorf("cluster: confirm term barrier term=%d: %w", shard.Term, err)
			}
			if r.cfg.Coordinator != nil {
				if latestTbl := r.cfg.Coordinator.Table(); latestTbl != nil && latestTbl.Version >= tbl.Version {
					if row, ok := latestTbl.Shard(r.shardID); !ok || row.Primary != r.nodeID || row.Term != promotedTerm {
						return ErrTermStale
					}
				}
			}
			if sleepErr := sleepClock(ctx, r.cfg.Clock, backoff); sleepErr != nil {
				return sleepErr
			}
			backoff = min(backoff*2, 250*time.Millisecond)
		}
	}

	// Drain any buffered replicated records into in-memory state before
	// enabling live OnCommitted forwarding, advancing CommittedLSN, and
	// unfencing. On asynchronous promotions (retryTransientConfirm=true), keep
	// retrying bounded drain timeouts until the drain completes or this replica
	// is deposed, so a slow drain never permanently fences the sole in-sync
	// replica in ModeInit.
	drainPendingReplicated := func() error {
		flushBackoff := 50 * time.Millisecond
		for {
			err := r.flushPendingReplicatedOnPromote(ctx, promoteCtx)
			if err == nil {
				return nil
			}
			if !retryTransientConfirm ||
				!errors.Is(err, context.DeadlineExceeded) ||
				r.storeUnhealthy() != nil ||
				ctx.Err() != nil ||
				promoteCtx.Err() != nil {
				return fmt.Errorf("cluster: flush pending replicated on promotion: %w", err)
			}
			if r.cfg.Coordinator != nil {
				if latestTbl := r.cfg.Coordinator.Table(); latestTbl != nil && latestTbl.Version >= tbl.Version {
					if row, ok := latestTbl.Shard(r.shardID); !ok || row.Primary != r.nodeID || row.Term != promotedTerm {
						return ErrTermStale
					}
				}
			}
			if sleepErr := sleepClock(ctx, r.cfg.Clock, flushBackoff); sleepErr != nil {
				return sleepErr
			}
			flushBackoff = min(flushBackoff*2, 250*time.Millisecond)
		}
	}

	sim.BuggifyYield("replica.promote.before_flush_pending")
	if err := drainPendingReplicated(); err != nil {
		return err
	}
	if enableCommitForward != nil {
		enableCommitForward()
	}
	syncCommitted := max(curLSN, rep.CommittedLSN())
	advancedCommit := false
	if syncCommitted > r.store.CommittedLSN() {
		r.store.SetCommittedLSN(syncCommitted)
		advancedCommit = true
	}
	// After SetCommittedLSN advances commit across the newly-committed
	// uncommitted suffix and term barrier, drain again before posting
	// evPromoteComplete / calling Unfence so PrimaryAppliedCoversCommitted
	// (AppliedLSN >= CommittedLSN && LastApplyError == nil) is true prior to
	// unfencing.
	needPostCommitDrain := advancedCommit || r.store.AppliedLSN() < r.store.CommittedLSN()
	if !needPostCommitDrain {
		if checker, ok := r.store.(pendingApplyChecker); ok && checker.HasPendingApply() {
			needPostCommitDrain = true
		}
	}
	if needPostCommitDrain {
		if err := drainPendingReplicated(); err != nil {
			return err
		}
	}

	sim.BuggifyYield("replica.promote.before_complete_event")
	if r.NeedsCatchup() {
		r.open.Store(false)
		r.stopSupersededReplicator(rep)
		return ErrNeedCatchup
	}
	replyCh := make(chan error, 1)
	if !r.sendEvent(promoteCtx, evPromoteComplete{
		opID:           opID,
		term:           promotedTerm,
		rep:            rep,
		tbl:            tbl,
		shard:          shard,
		effectiveEpoch: effectiveEpoch,
		replyCh:        replyCh,
	}) {
		r.open.Store(false)
		r.stopSupersededReplicator(rep)
		return ErrTermStale
	}
	var completeErr error
	select {
	case completeErr = <-replyCh:
	case <-promoteCtx.Done():
		r.open.Store(false)
		r.stopSupersededReplicator(rep)
		return ErrTermStale
	case <-r.evStopCh:
		r.open.Store(false)
		r.stopSupersededReplicator(rep)
		return ErrReplicaClosed
	}
	if completeErr != nil {
		r.open.Store(false)
		r.stopSupersededReplicator(rep)
		return completeErr
	}

	// Re-emit recently deleted run idempotency tombstones asynchronously so
	// idempotency shards never miss tombstones lost during a primary failover.
	if r.eng != nil {
		r.spawnRecentTombstoneReemit()
	}
	return nil
}

func (r *Replica) flushPendingReplicatedOnPromote(ctx, promoteCtx context.Context) error {
	if unhealthyErr := r.storeUnhealthy(); unhealthyErr != nil {
		return unhealthyErr
	}
	if r.ctxFlushStore == nil {
		return r.store.FlushPendingReplicated()
	}
	parent := ctx
	if parent == nil {
		parent = promoteCtx
	}
	if parent == nil {
		parent = context.Background()
	}
	flushCtx, cancel := withClockTimeout(parent, r.cfg.Clock, defaultPromoteFlushTimeout)
	var stopLink func() bool
	if promoteCtx != nil && promoteCtx != parent {
		stopLink = context.AfterFunc(promoteCtx, cancel)
	}
	err := r.ctxFlushStore.FlushPendingReplicatedContext(flushCtx)
	if stopLink != nil {
		stopLink()
	}
	cause := context.Cause(flushCtx)
	cancel()
	if errors.Is(err, context.Canceled) && errors.Is(cause, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %v", context.DeadlineExceeded, err)
	}
	return err
}

// waitBarrierCommitted waits until rep commits barrierLSN across all current
// InSync peers while watching the coordinator for membership shrinks or
// leadership changes so a dead follower shrunk out of InSync unblocks
// promotion without waiting for Node.watchLoop to re-enter ReconcileTable.
func (r *Replica) waitBarrierCommitted(
	ctx context.Context,
	rep *Replicator,
	barrierLSN uint64,
	tbl *Table,
	shard ShardRow,
	promotedTerm uint64,
) (*Table, ShardRow, error) {
	if rep.CommittedLSN() >= barrierLSN {
		return tbl, shard, nil
	}

	waitCtx, cancelWait := context.WithCancel(ctx)
	defer cancelWait()

	var (
		latestMu    sync.Mutex
		latestTbl   = tbl
		latestShard = shard
		superseded  bool
		watchDone   chan struct{}
	)

	if r.cfg.Coordinator != nil {
		watchDone = make(chan struct{})
		startVer := uint64(0)
		if tbl != nil {
			startVer = tbl.Version
		}
		go func() {
			defer close(watchDone)
			applyUpdate := func(nextTbl *Table) bool {
				if nextTbl == nil {
					return false
				}
				row, ok := nextTbl.Shard(r.shardID)
				if !ok || row.Primary != r.nodeID || row.Term != promotedTerm {
					latestMu.Lock()
					superseded = true
					latestMu.Unlock()
					cancelWait()
					return true
				}
				latestMu.Lock()
				latestTbl = nextTbl
				latestShard = row
				latestMu.Unlock()
				rep.UpdateMembers(row.Epoch, row.Term, row.Replicas, row.InSync, row.Expanding)
				return false
			}
			curVer := startVer
			if cur := r.cfg.Coordinator.Table(); cur != nil && cur.Version > curVer {
				curVer = cur.Version
				if applyUpdate(cur) {
					return
				}
			}
			for {
				nextTbl, err := r.cfg.Coordinator.Watch(waitCtx, curVer)
				if err != nil {
					return
				}
				if nextTbl == nil {
					continue
				}
				if nextTbl.Version > curVer {
					curVer = nextTbl.Version
				}
				if applyUpdate(nextTbl) {
					return
				}
			}
		}()
	}

	err := rep.WaitCommitted(waitCtx, barrierLSN)
	cancelWait()
	if watchDone != nil {
		<-watchDone
	}

	latestMu.Lock()
	outTbl := latestTbl
	outShard := latestShard
	wasSuperseded := superseded
	latestMu.Unlock()

	if wasSuperseded {
		return outTbl, outShard, ErrTermStale
	}
	return outTbl, outShard, err
}

func (r *Replica) durableWALState() (term, durableLSN, prefixHash uint64) {
	if r.cfg.WALCoord != nil && r.cfg.WALCoord.WAL() != nil {
		st, _ := r.cfg.WALCoord.WAL().ShardState(r.shardID)
		return st.LastTerm, st.DurableLSN, st.PrefixHash
	}
	t, d, _, ph := r.store.WALState()
	if d == 0 {
		return 0, 0, ph
	}
	return t, d, ph
}

// seedTailFromWAL populates the replication Tail with a bounded suffix of
// durable WAL records ending at walPrevLSN during promotion so a recently
// deposed primary whose committedLSN lagged by in-flight batches can stream
// the missing suffix directly from Tail without requiring a full cold catchup.
//
// Memory during WAL replay is strictly bounded by the tail's byte and record
// budgets so shards with large KV payloads cannot buffer gigabytes of records
// before Tail eviction runs.
func (r *Replica) seedTailFromWAL(walPrevTerm, walPrevLSN, walPrevHash uint64) {
	_ = r.seedTailFromWALWithStats(walPrevTerm, walPrevLSN, walPrevHash)
}

func (r *Replica) seedTailFromWALWithStats(walPrevTerm, walPrevLSN, walPrevHash uint64) (peakBufferedBytes int) {
	if walPrevLSN == 0 || r.cfg.WALCoord == nil || r.cfg.WALCoord.WAL() == nil {
		r.tail.ResetWithState(walPrevTerm, walPrevLSN, walPrevHash)
		return 0
	}
	const maxSeedRecords = 1024
	w := r.cfg.WALCoord.WAL()
	maxBytes := r.tail.MaxBytes()
	if maxBytes <= 0 {
		maxBytes = defaultTailMaxBytes
	}
	maxRecords := r.tail.MaxRecords()
	if maxRecords <= 0 || maxRecords > maxSeedRecords {
		maxRecords = maxSeedRecords
	}

	var seedFrom uint64 = 1
	if walPrevLSN > uint64(maxRecords) {
		seedFrom = walPrevLSN - uint64(maxRecords) + 1
	}
	anchorFrom := seedFrom
	if anchorFrom > 1 {
		anchorFrom--
	}

	// Bounded FIFO ring keeping only the maximum suffix that fits within
	// (maxBytes, maxRecords). Evicted entries immediately advance the anchor
	// and release their payload references.
	var (
		queue         []wal.Record
		head          int
		count         int
		bufferedBytes int
		hasAnchor     bool
		anchorTerm    uint64
		anchorLSN     uint64
		anchorHash    uint64
		lastLSN       uint64
	)
	clearQueue := func() {
		for i := range count {
			queue[(head+i)%len(queue)] = wal.Record{}
		}
		head = 0
		count = 0
		bufferedBytes = 0
	}
	popFront := func() {
		ev := queue[head]
		queue[head] = wal.Record{}
		head = (head + 1) % len(queue)
		count--
		bufferedBytes -= tailRecordSize(ev)
		anchorTerm = ev.Term
		anchorLSN = ev.LSN
		anchorHash = ev.PrefixHash
		hasAnchor = true
	}
	pushBack := func(rec wal.Record) {
		recSz := tailRecordSize(rec)
		for count > 0 && (bufferedBytes+recSz > maxBytes || count >= maxRecords) {
			popFront()
		}
		if count == len(queue) {
			newCap := len(queue) * 2
			if newCap == 0 {
				newCap = min(64, maxRecords)
				if newCap < 1 {
					newCap = 1
				}
			}
			if newCap > maxRecords {
				newCap = maxRecords
			}
			grown := make([]wal.Record, newCap)
			for i := range count {
				grown[i] = queue[(head+i)%len(queue)]
			}
			queue = grown
			head = 0
		}
		queue[(head+count)%len(queue)] = cloneWALRecord(rec)
		count++
		bufferedBytes += recSz
		if bufferedBytes > peakBufferedBytes {
			peakBufferedBytes = bufferedBytes
		}
	}

	err := w.ReplayShardRange(r.shardID, anchorFrom, walPrevLSN, func(rec wal.Record) error {
		if rec.Type == wal.RecShardReset {
			clearQueue()
			hasAnchor = true
			anchorTerm = rec.Term
			anchorLSN = rec.LSN
			anchorHash = rec.PrefixHash
			lastLSN = rec.LSN
			return nil
		}
		if !hasAnchor && count == 0 {
			if rec.LSN == 1 {
				hasAnchor = true
				anchorTerm, anchorLSN, anchorHash = 0, 0, 0
				pushBack(rec)
				lastLSN = rec.LSN
				return nil
			}
			if anchor, ok := walShardResetAnchor(w, r.shardID); ok && anchor.LSN+1 == rec.LSN {
				hasAnchor = true
				anchorTerm, anchorLSN, anchorHash = anchor.Term, anchor.LSN, anchor.PrefixHash
				pushBack(rec)
				lastLSN = rec.LSN
				return nil
			}
			// First record above LSN 1 serves solely as the prefix anchor;
			// drop its payload immediately.
			hasAnchor = true
			anchorTerm = rec.Term
			anchorLSN = rec.LSN
			anchorHash = rec.PrefixHash
			lastLSN = rec.LSN
			return nil
		}
		pushBack(rec)
		lastLSN = rec.LSN
		return nil
	})
	if err != nil || !hasAnchor || lastLSN != walPrevLSN {
		clearQueue()
		r.tail.ResetWithState(walPrevTerm, walPrevLSN, walPrevHash)
		return peakBufferedBytes
	}

	r.tail.ResetWithState(anchorTerm, anchorLSN, anchorHash)
	for i := range count {
		idx := (head + i) % len(queue)
		rec := queue[idx]
		queue[idx] = wal.Record{}
		r.tail.Append(rec)
	}
	if r.tail.MaxLSN() != walPrevLSN {
		r.tail.ResetWithState(walPrevTerm, walPrevLSN, walPrevHash)
	}
	return peakBufferedBytes
}

func (r *Replica) flushStoreWAL() error {
	if r.store != nil {
		return r.store.FlushWAL()
	}
	if r.cfg.WALCoord != nil && r.cfg.WALCoord.WAL() != nil {
		return r.cfg.WALCoord.WAL().Flush()
	}
	return nil
}

// WaitCommitted blocks until this replica's committed LSN reaches at least lsn,
// ctx is cancelled, or the active replicator stops.
func (r *Replica) WaitCommitted(ctx context.Context, lsn uint64) error {
	if lsn == 0 || r.store.CommittedLSN() >= lsn {
		return nil
	}
	rep := r.Replicator()
	if rep == nil {
		return ErrNotPrimary
	}
	return rep.WaitCommitted(ctx, lsn)
}

// ExecuteTransferPrimary executes a single primary-owned planned leadership
// transfer from this primary to toNodeID at expectedTerm (or current term when
// expectedTerm == 0). Concurrent transfer initiations on the same shard are
// serialized on the replica's control event loop and rejected immediately with
// ErrTransferInProgress.
func (r *Replica) ExecuteTransferPrimary(ctx context.Context, toNodeID string, expectedTerm uint64) error {
	if toNodeID == "" || toNodeID == r.nodeID {
		return fmt.Errorf("%w: invalid transfer target %q", ErrInvalidCommand, toNodeID)
	}
	replyCh := make(chan error, 1)
	if !r.sendEvent(ctx, evTransferPrimary{
		ctx:          ctx,
		toNodeID:     toNodeID,
		expectedTerm: expectedTerm,
		replyCh:      replyCh,
	}) {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrReplicaClosed
	}
	// Wait for the control event loop to deliver the transfer outcome. When the
	// caller cancels ctx, allow a brief grace for fast in-process pre-fence
	// unwind so pre-fence callers observe the restored primary state without
	// blocking on post-fence restore retries or slow RPCs.
	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}
	select {
	case err := <-replyCh:
		return err
	case <-r.evStopCh:
		return ErrReplicaClosed
	case <-ctxDone:
		graceCh := make(chan struct{})
		timer := r.cfg.Clock.AfterFunc(10*time.Millisecond, func() {
			close(graceCh)
		})
		defer timer.Stop()
		select {
		case err := <-replyCh:
			return err
		case <-r.evStopCh:
			return ErrReplicaClosed
		case <-graceCh:
			return ctx.Err()
		}
	}
}

func (r *Replica) handleTransferPrimary(ev evTransferPrimary) {
	if r.mode == ModeStopped {
		ev.replyCh <- ErrReplicaClosed
		return
	}
	if r.plannedTransfer || r.taskRunning {
		ev.replyCh <- ErrTransferInProgress
		return
	}
	if r.mode != ModePrimary {
		ev.replyCh <- ErrNotPrimary
		return
	}
	if ev.expectedTerm != 0 && r.term != ev.expectedTerm {
		ev.replyCh <- fmt.Errorf("%w: expected term %d, current term %d", ErrTermStale, ev.expectedTerm, r.term)
		return
	}
	if !slices.Contains(r.inSync, ev.toNodeID) {
		if curTbl := r.currentTableForPropose(); curTbl != nil {
			if sr, ok := curTbl.Shard(r.shardID); ok && sr.Primary == r.nodeID && sr.Term == r.term && slices.Contains(sr.InSync, ev.toNodeID) {
				if r.table == nil || curTbl.Version >= r.table.Version {
					r.table = curTbl
					r.epoch = sr.Epoch
					r.replicas = slices.Clone(sr.Replicas)
					r.inSync = slices.Clone(sr.InSync)
				}
			}
		}
	}
	if !slices.Contains(r.inSync, ev.toNodeID) {
		ev.replyCh <- fmt.Errorf("%w: target %q is not in sync on shard %d", ErrInvalidCommand, ev.toNodeID, r.shardID)
		return
	}

	curTerm := r.term
	curEpoch := r.epoch
	rep := r.replicator

	r.plannedTransfer = true
	r.open.Store(false)
	r.transferFencing.Store(false)
	opID := r.nextOpID()
	if r.opCancel != nil {
		r.opCancel()
	}
	opCtx, opCancel := context.WithCancel(r.stopCtx)
	r.opCancel = opCancel
	r.publishSnapshots()
	r.emitTrace("PrepareTransfer", []any{ev.toNodeID, curTerm}, nil)

	if !r.addBG() {
		opCancel()
		r.plannedTransfer = false
		r.publishSnapshots()
		ev.replyCh <- ErrReplicaClosed
		return
	}
	r.taskRunning = true
	r.taskOpID = opID
	go func() {
		defer r.bgWG.Done()
		r.emitActorTask("Actor.TaskStart", "transfer", opID)
		defer r.emitActorTask("Actor.TaskEnd", "transfer", opID)
		r.runTransferTask(opID, opCtx, ev.ctx, rep, ev.toNodeID, curTerm, curEpoch, ev.replyCh)
	}()
}

func (r *Replica) runTransferTask(
	opID uint64,
	opCtx context.Context,
	callerCtx context.Context,
	rep *Replicator,
	toNodeID string,
	curTerm uint64,
	_ uint64,
	replyCh chan error,
) {
	taskReleased := false
	releaseTransferTask := func() {
		if !taskReleased {
			taskReleased = true
			r.postEvent(evTransferDone{opID: opID})
		}
	}
	defer releaseTransferTask()

	var replyOnce sync.Once
	replyCaller := func(err error) {
		replyOnce.Do(func() {
			replyCh <- err
		})
	}
	restoreAbort := func(maxTransferEpoch uint64, abortErr error) {
		if callerCtx != nil {
			if callerCtx.Err() != nil {
				replyCaller(abortErr)
			} else {
				stopWatch := context.AfterFunc(callerCtx, func() {
					replyCaller(callerCtx.Err())
				})
				defer stopWatch()
			}
		}
		if r.restoreAfterTransferAbort(opID, opCtx, curTerm, maxTransferEpoch, abortErr, func() { replyCaller(abortErr) }) {
			taskReleased = true
		}
	}

	taskCtx := opCtx
	var cancelTask context.CancelFunc
	var stopLink func() bool
	if callerCtx != nil {
		taskCtx, cancelTask = context.WithCancel(callerCtx)
		stopLink = context.AfterFunc(opCtx, cancelTask)
		defer func() {
			stopLink()
			cancelTask()
		}()
	}
	// the primary is closed until the transfer commits or aborts.  a follower
	// that never acks must not keep it closed, so the flushes stop after
	// LeaseTTL and the transfer aborts.  a transfer RPC from another node has
	// no deadline of its own.
	flushCtx, cancelFlush := withClockTimeout(taskCtx, r.cfg.Clock, r.currentTableForPropose().LeaseTTL())
	defer cancelFlush()

	sim.BuggifyYield("replica.transfer.before_wait_tail")
	// Wait briefly for staged in-flight writes to reach Tail before FlushPeers.
	for rep != nil {
		_, _, stagedLSN, _ := r.store.WALState()
		if stagedLSN <= r.tail.MaxLSN() {
			break
		}
		if err := sleepClock(flushCtx, r.cfg.Clock, time.Millisecond); err != nil {
			taskReleased = true
			r.postEvent(evTransferPreFenceAbort{opID: opID, term: curTerm, err: err, replyCh: replyCh})
			return
		}
	}

	sim.BuggifyYield("replica.transfer.before_flush_peers")
	// FlushPeers counts only acks from the target process with this BootID,
	// and the transfer command names it.  the table refuses the transfer when
	// the target restarts after that ack.
	var flushBootID string
	if n, ok := r.currentTableForPropose().Node(toNodeID); ok {
		flushBootID = n.BootID
	}
	var flushedLSN uint64
	if rep != nil {
		var err error
		flushedLSN, err = rep.FlushPeers(flushCtx)
		if err != nil {
			taskReleased = true
			r.postEvent(evTransferPreFenceAbort{opID: opID, term: curTerm, err: err, replyCh: replyCh})
			return
		}
	}

	// Stop VerifyPrimaryLease from approving any new commits, then fence the
	// backing store. Never roll back <= rep.CommittedLSN(); if committed
	// advanced past flushedLSN right before transferFencing took effect, flush
	// followers up to committed without approving any newer commits. Any
	// strictly uncommitted suffix above committed stays intact in WAL.
	sim.BuggifyYield("replica.transfer.before_fence")
	r.transferFencing.Store(true)
	r.recordFence("transfer")
	_, fencedLSN, _, err := r.store.Fence()
	if err != nil {
		if !r.store.IsFenced() {
			taskReleased = true
			r.postEvent(evTransferPreFenceAbort{opID: opID, term: curTerm, err: err, replyCh: replyCh})
			return
		}
		committedLSN := fencedLSN
		if rep != nil {
			committedLSN = rep.CommittedLSN()
		}
		// Fence marks the store fenced before flushing the WAL; route a flush
		// failure through the fenced abort/restore path so the primary never
		// remains stuck in ModePrimary with a fenced store.
		if r.enterFencedTransferFollower(opID, curTerm, committedLSN) {
			restoreAbort(0, err)
		}
		releaseTransferTask()
		replyCaller(err)
		return
	}

	committedLSN := fencedLSN
	if rep != nil {
		committedLSN = rep.CommittedLSN()
		if committedLSN > flushedLSN {
			if flushErr := rep.FlushPeersUpTo(flushCtx, committedLSN); flushErr != nil {
				// the store is fenced.  revoke the lease and step down, then
				// restore only if the table confirms this primary.
				if r.enterFencedTransferFollower(opID, curTerm, committedLSN) {
					restoreAbort(0, flushErr)
				}
				releaseTransferTask()
				replyCaller(flushErr)
				return
			}
		} else if flushedLSN > committedLSN {
			committedLSN = flushedLSN
		}
	}

	sim.BuggifyYield("replica.transfer.before_enter_follower")
	if !r.enterFencedTransferFollower(opID, curTerm, committedLSN) {
		releaseTransferTask()
		replyCaller(ErrTermStale)
		return
	}

	// From this point on, lease is revoked, store is fenced, old replicator is
	// stopped, and mode is ModeFollower(plannedTransfer=true). Now propose
	// CmdTransferPrimary directly from this primary with up to 3
	// ErrEpochMismatch retries while toNodeID remains in InSync.
	sim.BuggifyYield("replica.transfer.before_propose")
	var (
		lastErr          error
		maxTransferEpoch uint64
	)
	for attempt := range 4 {
		if err := taskCtx.Err(); err != nil {
			lastErr = err
			break
		}
		if r.cfg.ProposeFunc == nil && r.cfg.Coordinator == nil {
			lastErr = ErrNotLeader
			break
		}
		tbl := r.currentTableForPropose()
		if tbl == nil {
			lastErr = ErrShardNotFound
			break
		}
		sr, ok := tbl.Shard(r.shardID)
		if !ok {
			lastErr = fmt.Errorf("%w: shard %d", ErrShardNotFound, r.shardID)
			break
		}
		if sr.Primary == toNodeID && sr.Term > curTerm {
			taskReleased = true
			r.postEvent(evTransferCommitted{opID: opID, term: curTerm, nextTbl: tbl, replyCh: replyCh})
			return
		}
		if sr.Primary != r.nodeID || sr.Term != curTerm {
			releaseTransferTask()
			replyCaller(ErrTermStale)
			return
		}
		if !slices.Contains(sr.InSync, toNodeID) {
			lastErr = fmt.Errorf("%w: target %q is not in sync on shard %d", ErrInvalidCommand, toNodeID, r.shardID)
			break
		}
		if _, nodeOK := tbl.Node(toNodeID); !nodeOK {
			lastErr = fmt.Errorf("%w: node %q", ErrNodeNotFound, toNodeID)
			break
		}

		if sr.Epoch > maxTransferEpoch {
			maxTransferEpoch = sr.Epoch
		}
		nextTbl, propErr := r.propose(taskCtx, Command{
			Type:            CmdTransferPrimary,
			ShardID:         r.shardID,
			ExpectedEpoch:   sr.Epoch,
			ExpectedTerm:    curTerm,
			FromNode:        r.nodeID,
			ToNode:          toNodeID,
			ProposerNodeID:  r.nodeID,
			ProposerBootID:  r.cfg.BootID,
			CandidateBootID: flushBootID,
		})
		if propErr == nil {
			r.emitTraceOffLoop("CommitTransferPrimary", []any{toNodeID, curTerm}, nil)
			taskReleased = true
			r.postEvent(evTransferCommitted{opID: opID, term: curTerm, nextTbl: nextTbl, replyCh: replyCh})
			return
		}
		lastErr = propErr
		if errors.Is(propErr, ErrEpochMismatch) {
			curTbl := r.currentTableForPropose()
			if curTbl != nil {
				if curSR, has := curTbl.Shard(r.shardID); !has || curSR.Term != curTerm || curSR.Primary != r.nodeID {
					releaseTransferTask()
					replyCaller(ErrTermStale)
					return
				} else if attempt < 3 && slices.Contains(curSR.InSync, toNodeID) {
					if sleepErr := sleepClock(taskCtx, r.cfg.Clock, 10*time.Millisecond); sleepErr != nil {
						lastErr = sleepErr
						break
					}
					continue
				}
			}
			break
		}
		break
	}

	// the transfer did not commit, or its outcome is not known.  a rejection,
	// an ambiguous error and a cancelled caller all go to the table, which
	// decides if this node restores itself.
	restoreAbort(maxTransferEpoch, lastErr)
	releaseTransferTask()
	replyCaller(lastErr)
}

// restoreAfterTransferAbort restores this node as primary at curTerm after a
// fenced transfer that did not commit.  it restores only after the table
// accepts confirmTransferAbort.  it returns true when it ran the restore
// promotion, which then owns the task slot.  when confirmTransferAbort needs to
// enter retry backoff after a transient error, onRetryWait unblocks the RPC
// caller while this task keeps retrying in the background until confirmed,
// deposed, or stopped.
func (r *Replica) restoreAfterTransferAbort(opID uint64, opCtx context.Context, curTerm, maxTransferEpoch uint64, cause error, onRetryWait func()) bool {
	tbl, confirmed := r.confirmTransferAbort(opCtx, curTerm, maxTransferEpoch, onRetryWait)
	if !confirmed {
		return false
	}
	ackCh := make(chan transferRejectedReply, 1)
	if !r.postEvent(evTransferRejected{opID: opID, term: curTerm, err: cause, tbl: tbl, ackCh: ackCh}) {
		return false
	}
	var res transferRejectedReply
	select {
	case res = <-ackCh:
	case <-r.evStopCh:
		return false
	}
	if !res.restore {
		return false
	}
	// handleTransferRejected gave the task slot to res.restoreOpID.
	// runPromotionTask posts evPromoteComplete or evPromoteFailed for it.
	defer res.restoreOpCancel()
	r.emitActorTask("Actor.TaskStart", "promote", res.restoreOpID)
	defer r.emitActorTask("Actor.TaskEnd", "promote", res.restoreOpID)
	r.runPromotionTask(res.restoreOpID, res.restoreOpCtx, nil, nil, nil, res.tbl, res.shard, 0, false)
	if r.cfg.WakeReport != nil {
		r.cfg.WakeReport()
	}
	return true
}

func isDefinitiveTransferAbortErr(err error) bool {
	return errors.Is(err, ErrTermStale) ||
		errors.Is(err, ErrNotPrimary) ||
		errors.Is(err, ErrInvalidCommand) ||
		errors.Is(err, ErrShardNotFound) ||
		errors.Is(err, ErrNodeNotFound) ||
		errors.Is(err, ErrReplicaClosed)
}

func (r *Replica) isTransferAbortDeposed(tbl *Table, curTerm uint64) (ShardRow, bool) {
	sr, ok := tbl.Shard(r.shardID)
	if !ok || sr.Primary != r.nodeID || sr.Term != curTerm {
		return ShardRow{}, true
	}
	if (sr.PrimaryBootID != "" && r.cfg.BootID != "" && sr.PrimaryBootID != r.cfg.BootID) || r.closedAtTerm(sr.Term) {
		return ShardRow{}, true
	}
	if len(tbl.Nodes) > 0 {
		n, nodeOK := tbl.Node(r.nodeID)
		if !nodeOK || n.Removed || (n.BootID != "" && r.cfg.BootID != "" && n.BootID != r.cfg.BootID) {
			return ShardRow{}, true
		}
	}
	return sr, false
}

func (r *Replica) refreshTableForConfirmAbort(ctx context.Context, cur *Table, allowRemote bool) *Table {
	best := cur
	adopt := func(cand *Table) {
		if cand != nil && (best == nil || cand.Version > best.Version) {
			best = cand
		}
	}
	adopt(r.currentTableForPropose())
	if ps := r.primarySnap.Load(); ps != nil {
		adopt(ps.table)
	}
	if allowRemote && r.cfg.Coordinator != nil {
		if refresher, ok := r.cfg.Coordinator.(interface {
			RefreshTable(context.Context) (*Table, error)
		}); ok {
			refCtx, cancel := withClockTimeout(ctx, r.cfg.Clock, 500*time.Millisecond)
			refreshed, err := refresher.RefreshTable(refCtx)
			cancel()
			if err == nil {
				adopt(refreshed)
			}
		}
	}
	return best
}

// confirmTransferAbort proposes CmdConfirmTermBarrier at curTerm, which applies
// only while the shard row names this node as primary at curTerm and which
// increments the shard epoch so any delayed or resent CmdTransferPrimary with
// an older epoch cannot apply. Transient or ambiguous errors are retried with
// bounded clock backoff until confirmed, deposed by the table, or ctx ends.
// If the first attempt cannot complete immediately and enters retry wait,
// onRetryWait is invoked once so the RPC caller can return while the transfer
// task continues retrying in the background.
func (r *Replica) confirmTransferAbort(ctx context.Context, curTerm, maxTransferEpoch uint64, onRetryWait func()) (*Table, bool) {
	if r.cfg.ProposeFunc == nil && r.cfg.Coordinator == nil {
		return nil, false
	}
	notifyRetryWait := func() {
		if onRetryWait != nil {
			onRetryWait()
			onRetryWait = nil
		}
	}
	tbl := r.refreshTableForConfirmAbort(ctx, nil, false)
	backoff := 50 * time.Millisecond
	const maxBackoff = 500 * time.Millisecond
	var (
		proposedConfirm      bool
		proposedConfirmEpoch uint64
	)
	for ctx.Err() == nil {
		if tbl == nil {
			tbl = r.refreshTableForConfirmAbort(ctx, nil, true)
			if tbl == nil {
				notifyRetryWait()
				if sleepClock(ctx, r.cfg.Clock, backoff) != nil {
					return nil, false
				}
				backoff = min(backoff*2, maxBackoff)
				continue
			}
		}
		sr, deposed := r.isTransferAbortDeposed(tbl, curTerm)
		if deposed {
			return nil, false
		}
		if proposedConfirm && sr.Epoch > proposedConfirmEpoch && sr.Epoch > maxTransferEpoch && sr.MinCommittedTerm >= curTerm {
			return tbl, true
		}

		attemptEpoch := sr.Epoch
		proposedConfirm = true
		if attemptEpoch > proposedConfirmEpoch {
			proposedConfirmEpoch = attemptEpoch
		}

		// one attempt ends after LeaseTTL, and the loop then tries again.  a
		// Raft leader that does not answer must not stop the retries.
		attemptCtx, cancelAttempt := withClockTimeout(ctx, r.cfg.Clock, tbl.LeaseTTL())
		next, err := r.propose(attemptCtx, Command{
			Type:           CmdConfirmTermBarrier,
			ShardID:        r.shardID,
			ExpectedEpoch:  attemptEpoch,
			ExpectedTerm:   curTerm,
			NodeID:         r.nodeID,
			ProposerNodeID: r.nodeID,
			ProposerBootID: r.cfg.BootID,
			Term:           curTerm,
		})
		cancelAttempt()
		if err == nil {
			return next, true
		}
		if isDefinitiveTransferAbortErr(err) || ctx.Err() != nil {
			return nil, false
		}

		prevVer := tbl.Version
		tbl = r.refreshTableForConfirmAbort(ctx, tbl, true)
		if tbl != nil {
			sr2, deposed2 := r.isTransferAbortDeposed(tbl, curTerm)
			if deposed2 {
				return nil, false
			}
			if sr2.Epoch > proposedConfirmEpoch && sr2.Epoch > maxTransferEpoch && sr2.MinCommittedTerm >= curTerm {
				return tbl, true
			}
			if errors.Is(err, ErrEpochMismatch) && sr2.Epoch > attemptEpoch {
				continue
			}
		}

		notifyRetryWait()
		waitedBackoff := false
		if r.cfg.Coordinator != nil && tbl != nil {
			watchCtx, cancel := withClockTimeout(ctx, r.cfg.Clock, backoff)
			watched, werr := r.cfg.Coordinator.Watch(watchCtx, prevVer)
			timedOut := watchCtx.Err() != nil && ctx.Err() == nil
			cancel()
			if werr == nil && watched != nil && watched.Version > tbl.Version {
				tbl = watched
				sr3, deposed3 := r.isTransferAbortDeposed(tbl, curTerm)
				if deposed3 {
					return nil, false
				}
				if sr3.Epoch > proposedConfirmEpoch && sr3.Epoch > maxTransferEpoch && sr3.MinCommittedTerm >= curTerm {
					return tbl, true
				}
				if errors.Is(err, ErrEpochMismatch) && sr3.Epoch > attemptEpoch {
					continue
				}
			}
			waitedBackoff = timedOut
		}
		if !waitedBackoff {
			if sleepClock(ctx, r.cfg.Clock, backoff) != nil {
				return nil, false
			}
		}
		backoff = min(backoff*2, maxBackoff)
		tbl = r.refreshTableForConfirmAbort(ctx, tbl, true)
	}
	return nil, false
}

func (r *Replica) enterFencedTransferFollower(opID, curTerm, committedLSN uint64) bool {
	ackCh := make(chan transferEnterFollowerReply, 1)
	if !r.postEvent(evTransferEnterFollower{
		opID:         opID,
		term:         curTerm,
		committedLSN: committedLSN,
		ackCh:        ackCh,
	}) {
		return false
	}
	var res transferEnterFollowerReply
	select {
	case res = <-ackCh:
	case <-r.evStopCh:
		return false
	}
	if !res.ok {
		return false
	}
	if res.oldRep != nil {
		res.oldRep.Stop()
	}
	r.abortAllCatchupSessions(ErrCatchupAborted)
	return true
}

func (r *Replica) handleTransferPreFenceAbort(ev evTransferPreFenceAbort) {
	if ev.opID != r.activeOpID || r.mode != ModePrimary || r.term != ev.term || !r.plannedTransfer {
		ev.replyCh <- ev.err
		r.finishTaskLocked(ev.opID)
		return
	}
	r.plannedTransfer = false
	r.transferFencing.Store(false)
	// Pre-fence abort: only re-open immediately if store was never fenced and
	// the monotonic lease was never revoked/expired.
	if !r.store.IsFenced() && (r.cfg.Coordinator == nil || r.lease.Valid(r.cfg.Clock.MonoNow())) {
		if !r.open.Swap(true) && r.cfg.OnPrimaryOpen != nil {
			r.cfg.OnPrimaryOpen()
		}
	} else if r.cfg.WakeReport != nil {
		r.cfg.WakeReport()
	}
	r.publishSnapshots()
	r.emitTrace("AbortTransfer", []any{"pre_fence", ev.term}, nil)
	ev.replyCh <- ev.err
	r.finishTaskLocked(ev.opID)
}

func (r *Replica) handleTransferEnterFollower(ev evTransferEnterFollower) {
	if ev.opID != r.activeOpID || r.mode != ModePrimary || r.term != ev.term || !r.plannedTransfer {
		ev.ackCh <- transferEnterFollowerReply{ok: false}
		return
	}
	r.open.Store(false)
	r.lease.Revoke()
	r.minLeaseReqStartMono = r.cfg.Clock.MonoNow()
	r.leaseFloorSet = true
	r.plannedTransferLSN = ev.committedLSN
	r.mode = ModeFollower
	oldRep := r.replicator
	r.replicator = nil
	r.detachReplicatorHooks()
	r.keepCommitTrackingEnabled()
	r.follower.SyncFromStore()
	r.publishSnapshots()
	ev.ackCh <- transferEnterFollowerReply{ok: true, oldRep: oldRep}
}

func (r *Replica) handleTransferCommitted(ev evTransferCommitted) {
	if ev.opID == r.activeOpID && ev.nextTbl != nil {
		if sr, ok := ev.nextTbl.Shard(r.shardID); ok && sr.Term > r.term && sr.Primary != r.nodeID {
			if r.table == nil || ev.nextTbl.Version >= r.table.Version {
				r.table = ev.nextTbl
				r.epoch = sr.Epoch
				r.primaryNode = sr.Primary
				r.replicas = slices.Clone(sr.Replicas)
				r.inSync = slices.Clone(sr.InSync)
			}
			r.term = sr.Term
			r.completedTerm.Store(0)
			r.plannedTransfer = false
			r.plannedTransferLSN = 0
			r.transferFencing.Store(false)
			r.mode = ModeFollower
			r.follower.UpdateMembership(sr.Epoch, sr.Term)
			if !r.NeedsCatchup() && r.store.IsFenced() {
				walTerm, _, _ := r.durableWALState()
				r.unfenceFollowerLocked(walTerm)
			}
			r.publishSnapshots()
		}
	}
	ev.replyCh <- nil
	r.finishTaskLocked(ev.opID)
}

func (r *Replica) handleTransferRejected(ev evTransferRejected) {
	if ev.opID != r.activeOpID || r.term != ev.term || !r.plannedTransfer {
		ev.ackCh <- transferRejectedReply{restore: false}
		return
	}

	tbl := r.table
	if ev.tbl != nil && (tbl == nil || ev.tbl.Version >= tbl.Version) {
		tbl = ev.tbl
	}
	if r.cfg.Coordinator != nil {
		if cur := r.cfg.Coordinator.Table(); cur != nil && (tbl == nil || cur.Version >= tbl.Version) {
			tbl = cur
		}
	}
	if tbl == nil {
		ev.ackCh <- transferRejectedReply{restore: false}
		return
	}
	sr, ok := tbl.Shard(r.shardID)
	if !ok || sr.Primary != r.nodeID || sr.Term != r.term {
		ev.ackCh <- transferRejectedReply{restore: false}
		return
	}

	// the restored replicator starts committed at the commit point that the
	// transfer fenced.  a record staged after FlushPeers stays uncommitted
	// until the followers ack it.
	r.store.SetCommittedLSN(r.plannedTransferLSN)

	// Clear plannedTransfer, keep lease REVOKED (open=false), and re-attach
	// primary replicator in closed ModePrimary so the replica ONLY re-opens
	// after its next Coordinator.Report() grants GrantedShards[shardID]==term.
	r.plannedTransfer = false
	r.plannedTransferLSN = 0
	r.transferFencing.Store(false)
	r.open.Store(false)
	r.lease.Revoke()
	r.minLeaseReqStartMono = r.cfg.Clock.MonoNow()
	r.leaseFloorSet = true

	opID := r.nextOpID()
	if r.opCancel != nil {
		r.opCancel()
	}
	opCtx, opCancel := context.WithCancel(r.stopCtx)
	r.opCancel = opCancel
	r.taskRunning = true
	r.taskOpID = opID
	r.table = tbl
	r.epoch = sr.Epoch
	r.primaryNode = sr.Primary
	r.replicas = slices.Clone(sr.Replicas)
	r.inSync = slices.Clone(sr.InSync)
	r.mode = ModeInit
	r.promoting = true
	r.promoteConfirmRetry = false
	r.termBarrierDurable = false
	r.publishSnapshots()
	r.emitTrace("AbortTransfer", []any{"definitive_rejection", r.term}, nil)

	ev.ackCh <- transferRejectedReply{
		restore:         true,
		restoreOpID:     opID,
		restoreOpCtx:    opCtx,
		restoreOpCancel: opCancel,
		tbl:             tbl,
		shard:           sr,
	}
}

func (r *Replica) handleTransferDone(ev evTransferDone) {
	r.finishTaskLocked(ev.opID)
}

// truncateAppliedSuffix handles in-band follower suffix truncation when the
// diverged suffix was already applied to in-memory state. It routes through
// the replica's control event loop, enters explicit ModeRecovering, truncates
// the WAL FIRST (AppendShardTruncate) and rebuilds memory SECOND
// (RebuildFromWAL), and returns cleanly to ModeFollower.
func (r *Replica) truncateAppliedSuffix(anchorLSN, anchorTerm, anchorHash uint64) error {
	if anchorLSN > 0 && (anchorTerm == 0 || anchorHash == 0) {
		return fmt.Errorf("%w: invalid truncation anchor (%d, %d, 0x%x)", ErrNeedCatchup, anchorLSN, anchorTerm, anchorHash)
	}
	if r.cfg.WALCoord != nil && r.cfg.WALCoord.WAL() != nil {
		if ckpt := r.cfg.WALCoord.WAL().Checkpoint(r.shardID); ckpt > anchorLSN+1 {
			return fmt.Errorf("%w: truncation anchor lsn %d below wal checkpoint %d", ErrNeedCatchup, anchorLSN, ckpt)
		}
	}

	replyCh := make(chan error, 1)
	if !r.sendEvent(r.stopCtx, evTruncateApplied{
		ctx:        r.stopCtx,
		anchorLSN:  anchorLSN,
		anchorTerm: anchorTerm,
		anchorHash: anchorHash,
		replyCh:    replyCh,
	}) {
		return ErrReplicaClosed
	}

	select {
	case err := <-replyCh:
		return err
	case <-r.evStopCh:
		return ErrReplicaClosed
	}
}

func (r *Replica) handleTruncateApplied(ev evTruncateApplied) {
	if r.mode == ModeStopped {
		ev.replyCh <- ErrReplicaClosed
		return
	}
	if r.mode == ModePrimary || r.promoting || r.pendingApplyTable != nil {
		ev.replyCh <- ErrTermStale
		return
	}
	// a running catchup wipes and replaces the store.  a truncate task in
	// parallel would rebuild memory from a WAL that the catchup replaces.
	if r.followerCatchupDone != nil {
		ev.replyCh <- ErrNeedCatchup
		return
	}
	if r.taskRunning {
		r.cancelActiveOp(ErrTermStale)
		r.resolvePendingTruncate(ErrTermStale)
		evCopy := ev
		r.pendingTruncate = &evCopy
		return
	}

	r.cancelActiveOp(ErrTermStale)
	r.mode = ModeRecovering
	r.open.Store(false)
	opID := r.activeOpID
	opCtx, opCancel := context.WithCancel(r.stopCtx)
	r.opCancel = opCancel
	r.publishSnapshots()
	r.emitTrace("EnterRecovering", []any{ev.anchorLSN, ev.anchorTerm}, nil)

	if !r.addBG() {
		opCancel()
		r.mode = ModeFollower
		r.publishSnapshots()
		ev.replyCh <- ErrReplicaClosed
		return
	}

	r.taskRunning = true
	r.taskOpID = opID

	go func() {
		defer r.bgWG.Done()
		r.emitActorTask("Actor.TaskStart", "truncate", opID)
		defer r.emitActorTask("Actor.TaskEnd", "truncate", opID)
		err := r.runTruncateTask(opCtx, ev.anchorLSN, ev.anchorTerm, ev.anchorHash)
		if !r.postEvent(evTruncateDone{
			opID:       opID,
			anchorLSN:  ev.anchorLSN,
			anchorTerm: ev.anchorTerm,
			anchorHash: ev.anchorHash,
			err:        err,
			replyCh:    ev.replyCh,
		}) {
			ev.replyCh <- ErrReplicaClosed
		}
	}()
}

func (r *Replica) runTruncateTask(opCtx context.Context, anchorLSN, anchorTerm, anchorHash uint64) error {
	if opCtx.Err() != nil {
		return ErrTermStale
	}
	sim.BuggifyYield("replica.truncate.before_fence")
	r.recordFence("truncate")
	if _, _, _, err := r.store.Fence(); err != nil {
		return err
	}
	if opCtx.Err() != nil {
		return ErrTermStale
	}

	// Step 1 (WAL-first): durably append RecShardTruncate BEFORE rebuilding
	// memory so any crash or cancellation between the two recovers cleanly to
	// anchorLSN on restart.
	sim.BuggifyYield("replica.truncate.before_wal")
	if err := r.store.TruncateWAL(anchorTerm, anchorLSN, anchorHash); err != nil {
		return err
	}

	// Step 2: once WAL truncation is durable, always rebuild in-memory state up
	// to anchorLSN before releasing the single task slot so any queued
	// transition observes consistent WAL and memory state.  On a pre-commit store,
	// rebuild in follower mode so DRAM stops at C and (C..anchorLSN] is
	// re-staged into Staging, guaranteeing A <= C before UnfenceFollower.
	sim.BuggifyYield("replica.truncate.before_rebuild")
	if rt := r.storeRuntime(); rt != nil && rt.AllowPrimaryApplyBeforeCommit() {
		end := rt.BeginFollowerDemotionRebuild()
		defer end()
	}
	if err := r.store.RebuildFromWAL(anchorLSN); err != nil {
		return err
	}

	r.keepCommitTrackingEnabled()
	r.store.SetTerm(anchorTerm)
	r.follower.SyncFromStore()
	return nil
}

func (r *Replica) handleTruncateDone(ev evTruncateDone) {
	// a failed truncate task can leave the WAL truncated while memory still
	// contains the discarded suffix.  the follower then refuses every batch until
	// a full catchup replaces both, whatever the current mode or task is.
	if ev.err != nil && !errors.Is(ev.err, ErrTermStale) {
		r.follower.SetNeedsCatchup(true)
	}
	if ev.opID != r.activeOpID {
		if r.mode == ModeRecovering {
			r.mode = ModeFollower
			r.publishSnapshots()
		}
		ev.replyCh <- ErrTermStale
		r.finishTaskLocked(ev.opID)
		return
	}
	if r.mode == ModeRecovering {
		if ev.err == nil {
			r.mode = ModeFollower
			if !r.NeedsCatchup() {
				r.unfenceFollowerLocked(ev.anchorTerm)
			}
			r.emitTrace("TruncateFollowerSuffix", []any{ev.anchorLSN, ev.anchorTerm}, nil)
		} else {
			r.follower.SetNeedsCatchup(true)
			r.mode = ModeFollower
		}
		r.publishSnapshots()
		r.emitTrace("FinishRecovering", []any{ev.anchorLSN, ev.err == nil}, nil)
	}
	ev.replyCh <- ev.err
	r.finishTaskLocked(ev.opID)
}

// waitDeposedTask waits until the task that a deposition cancelled posts its
// completion.  it returns false when ctx ends first and the task still runs.
func (r *Replica) waitDeposedTask(ctx context.Context) bool {
	ps := r.primarySnap.Load()
	if ps == nil || ps.deposeWaitCh == nil {
		return true
	}
	select {
	case <-ps.deposeWaitCh:
		return true
	case <-ctx.Done():
	case <-r.stopCtx.Done():
	}
	return false
}

// waitBatchesOutside returns when every MsgReplBatch that passed its snapshot
// check before the caller's task started has left Follower.HandleBatch.
func (r *Replica) waitBatchesOutside() {
	r.batchGate.Lock()
	r.batchGate.Unlock() //nolint:staticcheck // barrier draining in-flight HandleRPC batches
}

// unfenceFollowerOnLoop asks the event loop to unfence a follower whose batch
// applied.  the loop does not unfence while a task can still write to the
// store.
func (r *Replica) unfenceFollowerOnLoop(ctx context.Context) {
	replyCh := make(chan deposeStepDownReply, 1)
	if !r.sendEvent(ctx, evDeposeStepDown{replyCh: replyCh}) {
		return
	}
	_, _ = awaitLoopReply(r, ctx, replyCh, func(deposeStepDownReply) {})
}

func (r *Replica) handleDeposeStepDown(ev evDeposeStepDown) {
	if r.mode == ModeStopped {
		ev.replyCh <- deposeStepDownReply{err: ErrReplicaClosed}
		return
	}
	if r.mode == ModePrimary || r.promoting {
		ev.replyCh <- deposeStepDownReply{}
		return
	}

	if r.mode == ModeFollower && !r.NeedsCatchup() && r.store.IsFenced() && !r.plannedTransfer && !r.taskRunning {
		// a running task can still write to the store, so the store stays
		// fenced until the task posts its completion.
		walTerm, _, _ := r.durableWALState()
		r.unfenceFollowerLocked(walTerm)
	}
	ev.replyCh <- deposeStepDownReply{}
}

func (r *Replica) storeRuntime() *shard.Runtime {
	if r == nil || r.runtimeStore == nil {
		return nil
	}
	return r.runtimeStore.Runtime()
}

// unfenceFollowerLocked reconciles a demoted run primary whose DRAM contains
// uncommitted pre-applied writes (A > C) back to C (re-staging (C..D] into
// Staging without truncating the WAL) before calling UnfenceFollower.
func (r *Replica) unfenceFollowerLocked(term uint64) {
	if rt := r.storeRuntime(); rt != nil && rt.AllowPrimaryApplyBeforeCommit() && rt.AppliedLSN() > rt.CommittedLSN() {
		var rebuildErr error
		r.follower.RunExclusive(func() {
			end := rt.BeginFollowerDemotionRebuild()
			if ras, ok := r.store.(rebuildAllStore); ok {
				rebuildErr = ras.RebuildFromWALAll()
			} else {
				_, durLSN, _ := r.durableWALState()
				rebuildErr = r.store.RebuildFromWAL(durLSN)
			}
			end()
			if rebuildErr == nil {
				r.follower.SyncFromStore()
			}
		})
		if rebuildErr != nil {
			r.follower.SetNeedsCatchup(true)
			return
		}
	}
	r.store.UnfenceFollower(term)
	if !r.store.IsFenced() && r.cfg.OnUnfence != nil {
		r.cfg.OnUnfence()
	}
}

// ProposeShrinkMember verifies that this replica is currently the open primary
// with a valid monotonic lease for expectedTerm and proposes CmdShrinkInSync
// for targetNodeID using this primary's own identity and BootID.
func (r *Replica) ProposeShrinkMember(ctx context.Context, targetNodeID string, expectedTerm, expectedEpoch uint64) error {
	if targetNodeID == "" || targetNodeID == r.nodeID {
		return fmt.Errorf("%w: invalid shrink target %q", ErrInvalidCommand, targetNodeID)
	}
	if r.cfg.Coordinator != nil {
		if err := r.CheckPrimaryWrite(); err != nil {
			return err
		}
	}
	ps := r.primarySnap.Load()
	if ps == nil || ps.mode != ModePrimary || !r.open.Load() || r.store.IsFenced() {
		return ErrNotPrimary
	}
	curTerm := ps.term
	curEpoch := ps.epoch
	rep := ps.replicator
	if expectedTerm != 0 && curTerm != expectedTerm {
		return fmt.Errorf("%w: expected term %d, current term %d", ErrTermStale, expectedTerm, curTerm)
	}
	if rep != nil && !rep.CanShrinkPeer(targetNodeID) {
		return fmt.Errorf("%w: remaining replicas do not cover committed LSN", ErrInvalidCommand)
	}
	useEpoch := expectedEpoch
	if useEpoch == 0 {
		useEpoch = curEpoch
	}
	_, err := r.propose(ctx, Command{
		Type:           CmdShrinkInSync,
		ShardID:        r.shardID,
		ExpectedEpoch:  useEpoch,
		ExpectedTerm:   curTerm,
		ProposerNodeID: r.nodeID,
		ProposerBootID: r.cfg.BootID,
		NodeID:         targetNodeID,
	})
	r.recordProposalResult(ctx, "shrink_in_sync", targetNodeID, err)
	return err
}

func (r *Replica) handlePeerNeedCatchup(peerID string, ack ReplAckMsg) {
	if r.cfg.OnPeerNeedCatchup != nil {
		r.cfg.OnPeerNeedCatchup(peerID, ack)
	}
}

func (r *Replica) currentTableForPropose() *Table {
	if r.cfg.Coordinator != nil {
		if curTbl := r.cfg.Coordinator.Table(); curTbl != nil {
			return curTbl
		}
	}
	if ps := r.primarySnap.Load(); ps != nil {
		return ps.table
	}
	return nil
}

func (r *Replica) adoptCommittedPrimaryTable(rep *Replicator, expectedTerm uint64, updatedTbl *Table) {
	if updatedTbl == nil {
		return
	}
	row, has := updatedTbl.Shard(r.shardID)
	if !has || row.Term != expectedTerm || row.Primary != r.nodeID {
		return
	}
	if r.cfg.Coordinator == nil {
		r.postEvent(evAdoptCommittedTable{expectedTerm: expectedTerm, updatedTbl: updatedTbl})
	}
	if rep != nil {
		rep.UpdateMembers(row.Epoch, row.Term, row.Replicas, row.InSync, row.Expanding)
	}
}

func (r *Replica) handleSlowFollower(peerID string, isHardTimeout bool, p99US uint64) {
	if r.cfg.metrics != nil {
		if isHardTimeout {
			r.cfg.metrics.recordSlowFollower("hard_timeout")
		} else {
			r.cfg.metrics.recordSlowFollower("latency_sla")
		}
	}
	if r.cfg.OnSlowFollower != nil {
		r.cfg.OnSlowFollower(peerID, isHardTimeout, p99US)
	}
	if r.cfg.ProposeFunc == nil && r.cfg.Coordinator == nil {
		return
	}
	localLeaderCtrl := r.cfg.Controller != nil && (r.cfg.Coordinator == nil || r.cfg.Coordinator.IsLeader())
	if !isHardTimeout && !localLeaderCtrl {
		return
	}
	if r.Mode() == ModeStopped {
		return
	}
	shrinkKey := slowShrinkKey{peerID: peerID, hard: isHardTimeout}
	r.slowShrinkMu.Lock()
	if r.slowShrinkInFlight == nil {
		r.slowShrinkInFlight = make(map[slowShrinkKey]struct{})
	}
	if _, active := r.slowShrinkInFlight[shrinkKey]; active {
		r.slowShrinkMu.Unlock()
		return
	}
	r.slowShrinkInFlight[shrinkKey] = struct{}{}
	r.slowShrinkMu.Unlock()
	if !r.addBG() {
		r.slowShrinkMu.Lock()
		delete(r.slowShrinkInFlight, shrinkKey)
		r.slowShrinkMu.Unlock()
		return
	}
	go func() {
		defer r.bgWG.Done()
		defer func() {
			r.slowShrinkMu.Lock()
			delete(r.slowShrinkInFlight, shrinkKey)
			r.slowShrinkMu.Unlock()
		}()
		ctx, cancel := withClockTimeout(r.stopCtx, r.cfg.Clock, 2*time.Second)
		defer cancel()
		ps := r.primarySnap.Load()
		if ps == nil {
			return
		}
		mode := ps.mode
		promoting := ps.promoting
		curTerm := ps.term
		curEpoch := ps.epoch
		rep := ps.replicator
		if mode == ModePrimary {
			if r.cfg.Coordinator != nil && !r.lease.Valid(r.cfg.Clock.MonoNow()) {
				return
			}
		} else if mode != ModeInit || !promoting {
			return
		}

		if t := r.currentTableForPropose(); t != nil {
			if shard, ok := t.Shard(r.shardID); ok && shard.Term == curTerm && shard.Primary == r.nodeID && slices.Contains(shard.Expanding, peerID) {
				if isHardTimeout && mode == ModePrimary {
					updatedTbl, err := r.propose(ctx, Command{
						Type:           CmdAbortExpand,
						ShardID:        r.shardID,
						ExpectedEpoch:  shard.Epoch,
						ExpectedTerm:   curTerm,
						ProposerNodeID: r.nodeID,
						ProposerBootID: r.cfg.BootID,
						NodeID:         peerID,
					})
					r.recordProposalResult(ctx, "abort_expand", peerID, err)
					if err == nil {
						r.adoptCommittedPrimaryTable(rep, curTerm, updatedTbl)
					} else {
						r.adoptCommittedPrimaryTable(rep, curTerm, r.currentTableForPropose())
					}
				}
				return
			}
		}

		if rep != nil && !rep.CanShrinkPeer(peerID) {
			return
		}
		// the event loop can apply a table later than the coordinator commits
		// it.  a shrink with the epoch of the loop then fails with an epoch
		// mismatch, and the slow follower stays in the commit quorum.
		useEpoch := curEpoch
		if t := r.currentTableForPropose(); t != nil {
			if shard, ok := t.Shard(r.shardID); ok && shard.Term == curTerm && shard.Primary == r.nodeID {
				if len(shard.InSync) <= 1 || !slices.Contains(shard.InSync, peerID) || shard.Primary == peerID {
					return
				}
				// Latency SLA soft-shrinks must never reduce a shard's ISR down
				// to single-copy RF=1; only hard AckTimeout shrinks may drop
				// InSync to 1 to preserve availability when a follower dies.
				if !isHardTimeout && len(shard.InSync) <= 2 {
					return
				}
				useEpoch = shard.Epoch
			}
		}
		localLeaderCtrl := r.cfg.Controller != nil && (r.cfg.Coordinator == nil || r.cfg.Coordinator.IsLeader())
		if !isHardTimeout {
			if mode != ModePrimary {
				return
			}
			if localLeaderCtrl {
				err := r.cfg.Controller.ProposeLatencyShrink(ctx, r.shardID, peerID, r.nodeID, r.cfg.BootID, curTerm, useEpoch)
				r.recordProposalResult(ctx, "latency_shrink", peerID, err)
			}
			return
		}
		if localLeaderCtrl {
			err := r.cfg.Controller.ProposeTimeoutShrink(ctx, r.shardID, peerID, r.nodeID, r.cfg.BootID, curTerm, useEpoch)
			r.recordProposalResult(ctx, "timeout_shrink", peerID, err)
			return
		}
		if r.cfg.LeaderShrinkFunc != nil {
			err := r.cfg.LeaderShrinkFunc(ctx, r.shardID, peerID, r.nodeID, r.cfg.BootID, curTerm, useEpoch)
			r.recordProposalResult(ctx, "timeout_shrink", peerID, err)
			return
		}
		t := r.currentTableForPropose()
		if t == nil {
			return
		}
		shard, ok := t.Shard(r.shardID)
		if !ok || shard.Term != curTerm || shard.Primary != r.nodeID || len(shard.InSync) <= 1 || !slices.Contains(shard.InSync, peerID) || shard.Primary == peerID {
			return
		}
		_, err := r.propose(ctx, Command{
			Type:           CmdShrinkInSync,
			ShardID:        r.shardID,
			ExpectedEpoch:  shard.Epoch,
			ExpectedTerm:   curTerm,
			ProposerNodeID: r.nodeID,
			ProposerBootID: r.cfg.BootID,
			NodeID:         peerID,
		})
		r.recordProposalResult(ctx, "shrink_in_sync", peerID, err)
	}()
}

func (r *Replica) handleBeginExpand(expectedTerm uint64, peerID string, peerBootID string) {
	if r.cfg.ProposeFunc == nil && r.cfg.Coordinator == nil {
		return
	}
	if peerBootID == "" {
		return
	}
	if r.cfg.Controller != nil && (r.cfg.Coordinator == nil || r.cfg.Coordinator.IsLeader()) && !r.cfg.Controller.CanExpandInSync(peerID, r.shardID, r.cfg.Clock.MonoNow()) {
		return
	}
	ps := r.primarySnap.Load()
	if ps == nil || ps.mode != ModePrimary || ps.term != expectedTerm || ps.replicator == nil {
		return
	}
	rep := ps.replicator
	if !r.addBG() {
		return
	}
	go func() {
		defer r.bgWG.Done()
		t := r.currentTableForPropose()
		if t == nil {
			return
		}
		shard, ok := t.Shard(r.shardID)
		if !ok || shard.Term != expectedTerm || shard.Primary != r.nodeID || !slices.Contains(shard.Replicas, peerID) {
			return
		}
		if peerRow, ok := t.Nodes[peerID]; !ok || peerRow.Degraded || peerRow.Drain || peerRow.Removed {
			return
		}
		if slices.Contains(shard.InSync, peerID) || slices.Contains(shard.Expanding, peerID) {
			r.adoptCommittedPrimaryTable(rep, expectedTerm, t)
			return
		}
		ctx, cancel := withClockTimeout(r.stopCtx, r.cfg.Clock, 2*time.Second)
		updatedTbl, err := r.propose(ctx, Command{
			Type:            CmdBeginExpand,
			ShardID:         r.shardID,
			ExpectedEpoch:   shard.Epoch,
			ExpectedTerm:    expectedTerm,
			ProposerNodeID:  r.nodeID,
			ProposerBootID:  r.cfg.BootID,
			CandidateBootID: peerBootID,
			NodeID:          peerID,
		})
		cancel()
		r.recordProposalResult(r.stopCtx, "begin_expand", peerID, err)
		if err == nil {
			r.adoptCommittedPrimaryTable(rep, expectedTerm, updatedTbl)
			return
		}
		if errors.Is(err, ErrAlreadyExists) {
			r.adoptCommittedPrimaryTable(rep, expectedTerm, r.currentTableForPropose())
		}
	}()
}

func (r *Replica) handleExpandingReady(expectedTerm uint64, peerID string, peerBootID string) {
	if r.cfg.ProposeFunc == nil && r.cfg.Coordinator == nil {
		return
	}
	if peerBootID == "" {
		return
	}
	canExpand := r.cfg.Controller == nil ||
		(r.cfg.Coordinator != nil && !r.cfg.Coordinator.IsLeader()) ||
		r.cfg.Controller.CanExpandInSync(peerID, r.shardID, r.cfg.Clock.MonoNow())
	ps := r.primarySnap.Load()
	if ps == nil || ps.mode != ModePrimary || ps.term != expectedTerm || ps.replicator == nil {
		return
	}
	rep := ps.replicator
	if !r.addBG() {
		return
	}
	go func() {
		defer r.bgWG.Done()
		sim.BuggifyYield("replica.expand.before_propose")
		t := r.currentTableForPropose()
		if t == nil {
			return
		}
		shard, ok := t.Shard(r.shardID)
		if !ok || shard.Term != expectedTerm || shard.Primary != r.nodeID || !slices.Contains(shard.Replicas, peerID) {
			return
		}
		if slices.Contains(shard.InSync, peerID) || !slices.Contains(shard.Expanding, peerID) {
			r.adoptCommittedPrimaryTable(rep, expectedTerm, t)
			return
		}
		if !canExpand {
			// a member in Expanding counts toward commit.  a node that the
			// controller will not let into InSync leaves Expanding, or
			// every write waits on it.
			r.abortIneligibleExpand(rep, expectedTerm, peerID, peerBootID, true)
			return
		}
		ctx, cancel := withClockTimeout(r.stopCtx, r.cfg.Clock, 2*time.Second)
		updatedTbl, err := r.propose(ctx, Command{
			Type:            CmdExpandInSync,
			ShardID:         r.shardID,
			ExpectedEpoch:   shard.Epoch,
			ExpectedTerm:    expectedTerm,
			ProposerNodeID:  r.nodeID,
			ProposerBootID:  r.cfg.BootID,
			CandidateBootID: peerBootID,
			NodeID:          peerID,
		})
		cancel()
		r.recordProposalResult(r.stopCtx, "expand_in_sync", peerID, err)
		if err == nil {
			r.adoptCommittedPrimaryTable(rep, expectedTerm, updatedTbl)
			return
		}
		if errors.Is(err, ErrAlreadyExists) {
			r.adoptCommittedPrimaryTable(rep, expectedTerm, r.currentTableForPropose())
			return
		}
		if errors.Is(err, ErrInvalidCommand) || errors.Is(err, ErrCircuitBreakerOpen) {
			sim.BuggifyYield("replica.expand.before_abort")
			r.abortIneligibleExpand(rep, expectedTerm, peerID, peerBootID, errors.Is(err, ErrCircuitBreakerOpen))
		}
	}()
}

// abortIneligibleExpand proposes CmdAbortExpand for peerID when the table
// shows that the node can not join InSync (gone, removed, degraded, draining,
// or rebooted), or when forceAbort is true because the leader controller
// rejected expansion (e.g. anti-flap cooldown or latency hysteresis).
func (r *Replica) abortIneligibleExpand(rep *Replicator, expectedTerm uint64, peerID, peerBootID string, forceAbort bool) {
	curTbl := r.currentTableForPropose()
	if curTbl == nil {
		return
	}
	curShard, has := curTbl.Shard(r.shardID)
	if !has || curShard.Term != expectedTerm || curShard.Primary != r.nodeID || !slices.Contains(curShard.Expanding, peerID) {
		return
	}
	if !forceAbort {
		node, nodeOK := curTbl.Node(peerID)
		if nodeOK && !node.Removed && !node.Degraded && !node.Drain && (node.BootID == "" || node.BootID == peerBootID) {
			return
		}
	}
	abortCtx, abortCancel := withClockTimeout(r.stopCtx, r.cfg.Clock, 2*time.Second)
	abortedTbl, abortErr := r.propose(abortCtx, Command{
		Type:           CmdAbortExpand,
		ShardID:        r.shardID,
		ExpectedEpoch:  curShard.Epoch,
		ExpectedTerm:   expectedTerm,
		ProposerNodeID: r.nodeID,
		ProposerBootID: r.cfg.BootID,
		NodeID:         peerID,
	})
	abortCancel()
	r.recordProposalResult(r.stopCtx, "abort_expand", peerID, abortErr)
	if abortErr == nil {
		r.adoptCommittedPrimaryTable(rep, expectedTerm, abortedTbl)
	}
}

func (r *Replica) spawnRecentTombstoneReemit() {
	since := r.cfg.Clock.Now().Add(-r.cfg.TombstoneRescanWindow)
	infos := r.eng.ScanRecentDeletedTombstones(since)
	if len(infos) == 0 {
		return
	}

	if !r.addBG() {
		return
	}
	go func() {
		defer r.bgWG.Done()
		for _, info := range infos {
			if r.stopCtx.Err() != nil || r.Mode() != ModePrimary {
				return
			}
			if info.GlobalKey.Key == "" && len(info.PrevGlobalKeys) == 0 {
				continue
			}
			if r.cfg.OnReemitIdemTombstone != nil {
				itemCtx, cancel := withClockTimeout(r.stopCtx, r.cfg.Clock, 2*time.Second)
				r.cfg.OnReemitIdemTombstone(itemCtx, info)
				cancel()
				continue
			}
			keys := make([]record.GlobalKeyRef, 0, 1+len(info.PrevGlobalKeys))
			if info.GlobalKey.Key != "" {
				keys = append(keys, info.GlobalKey)
			}
			keys = append(keys, info.PrevGlobalKeys...)
			for _, k := range keys {
				if r.stopCtx.Err() != nil || r.Mode() != ModePrimary {
					return
				}
				if k.Key == "" {
					continue
				}
				itemCtx, cancel := withClockTimeout(r.stopCtx, r.cfg.Clock, 2*time.Second)
				item := info
				item.GlobalKey = k
				item.PrevGlobalKeys = nil
				r.sendIdemTombstoneRPC(itemCtx, item)
				cancel()
			}
		}
	}()
}

func (r *Replica) sendIdemTombstoneRPC(ctx context.Context, info engine.DeletedTombstoneInfo) {
	if r.cfg.Transport == nil || info.GlobalKey.Key == "" {
		return
	}
	ps := r.primarySnap.Load()
	if ps == nil || ps.table == nil {
		return
	}
	idemRow, ok := ps.table.RouteIdem(info.GlobalKey.Namespace, info.GlobalKey.Key)
	if !ok || idemRow.Primary == "" {
		return
	}
	addr := r.resolveNodeAddr(idemRow.Primary)
	payload := EncodeIdemTombstoneReq(IdemTombstoneReqMsg{
		ShardID:       idemRow.ShardID,
		AccountID:     info.GlobalKey.Namespace,
		IdemKey:       info.GlobalKey.Key,
		RunID:         info.RunID,
		OrigExpiresMS: info.ExpiresAtMS,
	})
	_, _, _ = r.cfg.Transport.Call(ctx, addr, MsgIdemTombstoneReq, payload)
}

func (r *Replica) resolveNodeAddr(nodeID string) string {
	if r.cfg.ResolveAddr != nil {
		if addr := r.cfg.ResolveAddr(nodeID); addr != "" {
			return addr
		}
	}
	if ps := r.primarySnap.Load(); ps != nil {
		if addr := ps.table.nodeAddr(nodeID); addr != "" {
			return addr
		}
	}
	return nodeID
}

// BuildReport constructs a ShardReport reflecting this replica's live WAL
// watermarks, role, openness, term barrier durability, and follower latencies.
// It reads immutable atomic snapshots without acquiring replica, follower, or
// engine lifecycle mutexes so heartbeats never stall behind truncation or
// catchup disk I/O.
func (r *Replica) BuildReport() ShardReport {
	// role, term and epoch come from one primarySnap.  two separate loads
	// can mix two transitions, for example the role of a primary with the
	// watermarks of a follower.
	base := ShardReport{
		ShardID: r.shardID,
		Role:    ModeInit.String(),
	}
	ps := r.primarySnap.Load()
	mode := ModeInit
	var rep *Replicator
	if ps != nil {
		mode = ps.mode
		rep = ps.replicator
		base.Epoch = ps.epoch
		base.Term = ps.term
		base.Role = ps.mode.String()
		base.TermBarrierDurable = ps.termBarrierDurable
	}

	fLastTerm, fDur, fApplied, fHash, fApplyP99US, fNeedsCatchup := r.follower.ReportStats()
	var walTerm, durableLSN, stagedLSN, prefixHash uint64
	if r.cfg.WALCoord != nil && r.cfg.WALCoord.WAL() != nil {
		w := r.cfg.WALCoord.WAL()
		st, _ := w.ShardState(r.shardID)
		walTerm = max(st.LastTerm, r.store.Term())
		durableLSN = st.DurableLSN
		stagedLSN = w.ShardStagedLSN(r.shardID)
		prefixHash = st.PrefixHash
	} else if mode == ModeRecovering {
		walTerm = max(fLastTerm, r.store.Term())
		durableLSN = fDur
		stagedLSN = fDur
		prefixHash = fHash
	} else {
		walTerm, durableLSN, stagedLSN, prefixHash = r.store.WALState()
	}
	committedLSN := r.store.CommittedLSN()
	needsCatchup := fNeedsCatchup ||
		(r.snap != nil && r.snap.NeedsCatchup()) ||
		(r.idem != nil && r.idem.NeedsCatchup()) ||
		r.storeUnhealthy() != nil

	lastTerm := walTerm
	var appliedLSN uint64
	if mode == ModePrimary {
		appliedLSN = max(durableLSN, stagedLSN)
	} else {
		if fLastTerm > lastTerm {
			lastTerm = fLastTerm
		}
		appliedLSN = r.store.AppliedLSN()
		if needsCatchup && fApplied < appliedLSN {
			appliedLSN = fApplied
		}
	}

	var followerP99 map[string]uint64
	if rep != nil {
		followerP99 = rep.FollowerAckP99US()
		// Never advertise a commit point from an unconfirmed promoting
		// replicator before CmdConfirmTermBarrier commits.
		if ps != nil && ps.mode == ModePrimary && ps.termBarrierDurable && !ps.promoting {
			if repCommitted := rep.CommittedLSN(); repCommitted > committedLSN {
				committedLSN = repCommitted
			}
		}
	}

	var localApplyP99US, diskReadP99US uint64
	var queueDepth uint32
	if mode == ModePrimary {
		if r.eng != nil {
			tel := r.eng.Telemetry()
			localApplyP99US = tel.LocalApplyP99US
			diskReadP99US = tel.DiskReadP99US
			queueDepth = tel.QueueDepth
		}
	} else {
		localApplyP99US = fApplyP99US
	}

	base.LastTerm = lastTerm
	base.DurableLSN = durableLSN
	base.AppliedLSN = appliedLSN
	base.CommittedLSN = committedLSN
	base.PrefixHash = prefixHash
	base.Open = r.IsOpen()
	base.NeedsCatchup = needsCatchup
	if rt := r.storeRuntime(); rt != nil {
		base.KeptData = rt.KeptData() != nil
	}
	base.LocalApplyP99US = localApplyP99US
	base.DiskReadP99US = diskReadP99US
	base.QueueDepth = queueDepth
	base.FollowerAckP99US = followerP99
	return base
}

// HandleRPC dispatches an inbound replication, catchup, transfer, shrink, or
// idempotency tombstone wire frame for this shard.
func (r *Replica) HandleRPC(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
	respID, respBytes, _, err := r.handleRPCPooled(ctx, msgID, payload, false)
	return respID, respBytes, err
}

func (r *Replica) handleRPCPooled(ctx context.Context, msgID uint8, payload []byte, poolResp bool) (uint8, []byte, *[]byte, error) {
	switch msgID {
	case MsgReplBatch:
		req, err := DecodeReplBatch(payload)
		if err != nil {
			return 0, nil, nil, err
		}
		r.notePrimaryContact(req.Term)
		if !r.waitDeposedTask(ctx) {
			var curTerm, curEpoch uint64
			if ps := r.primarySnap.Load(); ps != nil {
				curTerm = ps.term
				curEpoch = ps.epoch
			}
			b, bp := encodeReplAckMaybePooled(poolResp, ReplAckMsg{
				ShardID: r.shardID,
				Epoch:   curEpoch,
				Term:    curTerm,
				OK:      false,
				ErrMsg:  "replica deposition waits for its cancelled task",
			})
			return MsgReplAck, b, bp, nil
		}
		ps := r.primarySnap.Load()
		var (
			mode            ReplicaMode
			promoting       bool
			catchupStarting bool
			catchupDoneWait chan struct{}
			curTerm         uint64
			curEpoch        uint64
		)
		if ps != nil {
			mode = ps.mode
			promoting = ps.promoting
			catchupStarting = ps.catchupStarting
			catchupDoneWait = ps.catchupDoneWaitCh
			curTerm = ps.term
			curEpoch = ps.epoch
		}
		if req.Term > curTerm && (mode == ModePrimary || promoting || (ps != nil && ps.plannedTransfer)) {
			doneCh := make(chan higherTermDeposeReply, 1)
			if r.sendEvent(ctx, evHigherTermDepose{newTerm: req.Term, doneCh: doneCh}) {
				dep, depErr := awaitLoopReply(r, ctx, doneCh, func(dep higherTermDeposeReply) {
					r.stopAfterDeposition(dep.stopRep, dep.abortCatchup)
				})
				if depErr == nil {
					r.stopAfterDeposition(dep.stopRep, dep.abortCatchup)
					curEpoch = dep.epoch
					curTerm = dep.term
					// the ack reports the WAL after the cancelled promotion
					// stopped writing to it.
					r.waitDeposedTask(ctx)
				}
			}
			walTerm, durLSN, ph := r.durableWALState()
			b, bp := encodeReplAckMaybePooled(poolResp, ReplAckMsg{
				ShardID:    r.shardID,
				Epoch:      curEpoch,
				Term:       curTerm,
				OK:         false,
				LastTerm:   walTerm,
				DurableLSN: durLSN,
				AppliedLSN: r.store.AppliedLSN(),
				PrefixHash: ph,
				BootID:     r.cfg.BootID,
				ErrMsg:     "stale primary deposed by higher term batch",
			})
			return MsgReplAck, b, bp, nil
		}
		if mode == ModeCatchup && catchupDoneWait != nil {
			select {
			case <-catchupDoneWait:
				if ps2 := r.primarySnap.Load(); ps2 != nil {
					mode = ps2.mode
					promoting = ps2.promoting
					catchupStarting = ps2.catchupStarting
					curTerm = ps2.term
					curEpoch = ps2.epoch
				}
			case <-ctx.Done():
			case <-r.stopCtx.Done():
			}
		}
		if promoting {
			b, bp := encodeReplAckMaybePooled(poolResp, ReplAckMsg{
				ShardID:  r.shardID,
				Epoch:    curEpoch,
				Term:     curTerm,
				OK:       false,
				LastTerm: curTerm,
				ErrMsg:   "replica promotion in progress",
			})
			return MsgReplAck, b, bp, nil
		}
		if catchupStarting {
			b, bp := encodeReplAckMaybePooled(poolResp, ReplAckMsg{
				ShardID: r.shardID,
				Epoch:   curEpoch,
				Term:    curTerm,
				OK:      false,
				ErrMsg:  "replica catchup in progress",
			})
			return MsgReplAck, b, bp, nil
		}
		switch mode {
		case ModeCatchup, ModeStopped, ModeRecovering:
			b, bp := encodeReplAckMaybePooled(poolResp, ReplAckMsg{
				ShardID: r.shardID,
				Epoch:   curEpoch,
				Term:    curTerm,
				OK:      false,
				ErrMsg:  fmt.Sprintf("replica in mode %s", mode),
			})
			return MsgReplAck, b, bp, nil
		case ModePrimary:
			b, bp := encodeReplAckMaybePooled(poolResp, ReplAckMsg{
				ShardID:  r.shardID,
				Epoch:    curEpoch,
				Term:     curTerm,
				OK:       false,
				LastTerm: curTerm,
				ErrMsg:   "replica is active primary",
			})
			return MsgReplAck, b, bp, nil
		}
		// the checks above read older snapshots.  a deposition, promotion or
		// catchup that began since then refuses the batch here, and a task
		// that begins later waits in waitBatchesOutside until it returns.
		r.batchGate.RLock()
		ps2 := r.primarySnap.Load()
		if ps2 == nil || ps2.deposeWaitCh != nil || ps2.promoting || ps2.catchupStarting || ps2.mode != mode {
			r.batchGate.RUnlock()
			errMsg := "replica promotion in progress"
			if ps2 != nil && ps2.deposeWaitCh != nil {
				errMsg = "replica deposition waits for its cancelled task"
			} else if ps2 != nil && !ps2.promoting {
				errMsg = fmt.Sprintf("replica in mode %s", ps2.mode)
			}
			b, bp := encodeReplAckMaybePooled(poolResp, ReplAckMsg{
				ShardID: r.shardID,
				Epoch:   curEpoch,
				Term:    curTerm,
				OK:      false,
				ErrMsg:  errMsg,
			})
			return MsgReplAck, b, bp, nil
		}
		abortToken := ps2.batchAbortGen
		if unhealthyErr := r.storeUnhealthy(); unhealthyErr != nil {
			r.batchGate.RUnlock()
			walTerm, durLSN, ph := r.durableWALState()
			b, bp := encodeReplAckMaybePooled(poolResp, ReplAckMsg{
				ShardID:     r.shardID,
				Epoch:       curEpoch,
				Term:        curTerm,
				OK:          false,
				NeedCatchup: true,
				LastTerm:    walTerm,
				DurableLSN:  durLSN,
				AppliedLSN:  r.store.AppliedLSN(),
				PrefixHash:  ph,
				BootID:      r.cfg.BootID,
				ErrMsg:      fmt.Sprintf("store unhealthy: %v", unhealthyErr),
			})
			return MsgReplAck, b, bp, nil
		}
		ack := r.follower.HandleBatchWithToken(ctx, req, abortToken)
		r.batchGate.RUnlock()
		if ack.OK && r.store.IsFenced() && !r.NeedsCatchup() && !r.HasPlannedTransfer(0) && r.Mode() == ModeFollower {
			r.unfenceFollowerOnLoop(ctx)
		}
		ack.BootID = r.cfg.BootID
		b, bp := encodeReplAckMaybePooled(poolResp, ack)
		return MsgReplAck, b, bp, nil

	case MsgCatchupStartReq:
		req, err := DecodeCatchupStartReq(payload)
		if err != nil {
			return 0, nil, nil, err
		}
		resp := r.HandleCatchupStart(ctx, req)
		return MsgCatchupStartResp, EncodeCatchupStartResp(resp), nil, nil

	case MsgCatchupLiveBatch:
		req, err := DecodeCatchupLiveBatch(payload)
		if err != nil {
			return 0, nil, nil, err
		}
		ack := r.HandleCatchupLiveBatch(req)
		return MsgCatchupLiveAck, EncodeCatchupLiveAck(ack), nil, nil

	case MsgCatchupDeltaChunkReq:
		req, err := DecodeCatchupDeltaChunkReq(payload)
		if err != nil {
			return 0, nil, nil, err
		}
		resp := r.HandleCatchupDeltaChunk(ctx, req)
		return MsgCatchupDeltaChunkResp, EncodeCatchupDeltaChunkResp(resp), nil, nil

	case MsgCatchupBlockChunkReq:
		req, err := DecodeCatchupChunkReq(payload)
		if err != nil {
			return 0, nil, nil, err
		}
		resp := r.HandleCatchupBlockChunk(req)
		return MsgCatchupBlockChunkResp, EncodeCatchupChunkResp(resp), nil, nil

	case MsgCatchupAuxChunkReq:
		req, err := DecodeCatchupChunkReq(payload)
		if err != nil {
			return 0, nil, nil, err
		}
		resp := r.HandleCatchupAuxChunk(req)
		return MsgCatchupAuxChunkResp, EncodeCatchupChunkResp(resp), nil, nil

	case MsgCatchupDoneReq:
		req, err := DecodeCatchupDoneReq(payload)
		if err != nil {
			return 0, nil, nil, err
		}
		resp := r.HandleCatchupDone(req)
		return MsgCatchupDoneResp, EncodeCatchupDoneResp(resp), nil, nil

	case MsgTransferPrimaryReq:
		req, err := DecodeTransferPrimaryReq(payload)
		if err != nil {
			return 0, nil, nil, err
		}
		transferErr := r.ExecuteTransferPrimary(ctx, req.TargetNodeID, req.ExpectedTerm)
		resp := TransferPrimaryRespMsg{
			ShardID: r.shardID,
			OK:      transferErr == nil,
			Err:     EncodeWireError(transferErr),
		}
		return MsgTransferPrimaryResp, EncodeTransferPrimaryResp(resp), nil, nil

	case MsgPrimaryShrinkReq:
		req, err := DecodePrimaryShrinkReq(payload)
		if err != nil {
			return 0, nil, nil, err
		}
		shrinkErr := r.ProposeShrinkMember(ctx, req.TargetNodeID, req.ExpectedTerm, req.ExpectedEpoch)
		resp := PrimaryShrinkRespMsg{
			ShardID: r.shardID,
			OK:      shrinkErr == nil,
			Err:     EncodeWireError(shrinkErr),
		}
		return MsgPrimaryShrinkResp, EncodePrimaryShrinkResp(resp), nil, nil

	case MsgIdemTombstoneReq:
		req, err := DecodeIdemTombstoneReq(payload)
		if err != nil {
			return 0, nil, nil, err
		}
		if r.idem == nil {
			return MsgIdemTombstoneResp, EncodeIdemTombstoneResp(IdemTombstoneRespMsg{
				ShardID: r.shardID,
				OK:      false,
				ErrMsg:  "not an idempotency shard",
			}), nil, nil
		}
		if err := r.CheckPrimaryWrite(); err != nil {
			return MsgIdemTombstoneResp, EncodeIdemTombstoneResp(IdemTombstoneRespMsg{
				ShardID: r.shardID,
				OK:      false,
				ErrMsg:  err.Error(),
			}), nil, nil
		}
		tombErr := r.idem.TombstoneWithRunID(ctx, req.AccountID, req.IdemKey, req.RunID, req.OrigExpiresMS)
		resp := IdemTombstoneRespMsg{
			ShardID: r.shardID,
			OK:      tombErr == nil,
		}
		if tombErr != nil {
			resp.ErrMsg = tombErr.Error()
		}
		return MsgIdemTombstoneResp, EncodeIdemTombstoneResp(resp), nil, nil

	default:
		return 0, nil, nil, fmt.Errorf("%w: unsupported msgID %d", ErrInvalidMessage, msgID)
	}
}

func (r *Replica) handleCatchupBegin(ev evCatchupBegin) {
	if r.mode == ModeStopped {
		ev.replyCh <- catchupBeginReply{err: ErrReplicaClosed}
		return
	}
	// a catchup replaces the store, so it runs in the task slot.  it starts
	// only when no task and no queued truncate can write to the same store,
	// and a promotion that arrives later cancels it and waits in the slot.
	if r.promoting || r.mode == ModePrimary || r.mode == ModeRecovering || r.followerCatchupDone != nil || r.taskRunning || r.pendingTruncate != nil {
		ev.replyCh <- catchupBeginReply{err: ErrCatchupAborted}
		return
	}
	if r.opCancel != nil {
		r.opCancel()
	}
	opID := r.nextOpID()
	r.opCancel = ev.cancel
	r.taskRunning = true
	r.taskOpID = opID
	r.catchupOpID = opID
	r.followerCatchupCancel = ev.cancel
	r.followerCatchupDone = ev.doneCh
	r.catchupStarting = true
	r.publishSnapshots()
	ev.replyCh <- catchupBeginReply{epoch: r.epoch, term: r.term}
}

// finishCatchupTaskLocked frees the task slot that the ending catchup took.
func (r *Replica) finishCatchupTaskLocked() {
	opID := r.catchupOpID
	r.catchupOpID = 0
	if opID == 0 {
		return
	}
	if r.activeOpID == opID {
		r.opCancel = nil
	}
	r.finishTaskLocked(opID)
}

func (r *Replica) handleCatchupEnterMode(ev evCatchupEnterMode) {
	if r.followerCatchupDone != ev.doneCh || r.mode == ModeStopped || r.mode == ModePrimary || r.mode == ModeRecovering || r.promoting {
		if r.followerCatchupDone == ev.doneCh {
			r.catchupStarting = false
			r.publishSnapshots()
		}
		ev.replyCh <- ErrCatchupAborted
		return
	}
	r.catchupStarting = false
	r.mode = ModeCatchup
	r.publishSnapshots()
	ev.replyCh <- nil
}

func (r *Replica) handleCatchupSetDoneWait(ev evCatchupSetDoneWait) {
	if r.followerCatchupDone != ev.doneCh || r.mode != ModeCatchup {
		ev.replyCh <- ErrCatchupAborted
		return
	}
	r.catchupDoneWaitCh = ev.waitCh
	r.publishSnapshots()
	ev.replyCh <- nil
}

func (r *Replica) handleCatchupFinish(ev evCatchupFinish) {
	if ev.success {
		if r.followerCatchupDone != ev.doneCh || r.mode != ModeCatchup {
			ev.replyCh <- ErrCatchupAborted
			return
		}
		r.unfenceFollowerLocked(ev.term)
		if r.storeNeedsCatchup() || r.store.IsFenced() {
			// Store was concurrently escalated into NeedsCatchup (or remains
			// fenced); reject catchup completion and stay in catchup state
			// instead of transitioning to ModeFollower.
			r.follower.SetNeedsCatchup(true)
			if r.catchupDoneWaitCh == ev.waitCh && ev.waitCh != nil {
				r.pendingCloseWaitChs = append(r.pendingCloseWaitChs, r.catchupDoneWaitCh)
				r.catchupDoneWaitCh = nil
			}
			r.followerCatchupCancel = nil
			r.followerCatchupDone = nil
			r.catchupStarting = false
			r.publishSnapshots()
			ev.replyCh <- ErrCatchupAborted
			r.finishCatchupTaskLocked()
			return
		}
		r.keepCommitTrackingEnabled()
		r.follower.SyncFromStore()
		r.follower.UpdateMembership(ev.epoch, ev.term)
		r.mode = ModeFollower
		if ev.term > r.term {
			r.term = ev.term
		}
		if r.catchupDoneWaitCh == ev.waitCh && ev.waitCh != nil {
			r.pendingCloseWaitChs = append(r.pendingCloseWaitChs, r.catchupDoneWaitCh)
			r.catchupDoneWaitCh = nil
		}
		r.followerCatchupCancel = nil
		r.followerCatchupDone = nil
		r.catchupStarting = false
		r.publishSnapshots()
		ev.replyCh <- nil
		r.finishCatchupTaskLocked()
		return
	}

	if ev.waitCh != nil && r.catchupDoneWaitCh == ev.waitCh {
		r.pendingCloseWaitChs = append(r.pendingCloseWaitChs, r.catchupDoneWaitCh)
		r.catchupDoneWaitCh = nil
	}
	ended := r.followerCatchupDone == ev.doneCh
	if ended {
		r.followerCatchupCancel = nil
		r.followerCatchupDone = nil
		r.catchupStarting = false
		if r.mode == ModeCatchup && !r.NeedsCatchup() {
			r.mode = ModeFollower
		}
		r.publishSnapshots()
	} else if len(r.pendingCloseWaitChs) > 0 {
		r.publishSnapshots()
	}
	if ev.replyCh != nil {
		ev.replyCh <- nil
	}
	if ended {
		r.finishCatchupTaskLocked()
	}
}

func (r *Replica) handleStop(ev evStop) {
	r.open.Store(false)
	r.lease.Revoke()
	r.mode = ModeStopped
	r.promoting = false
	r.promoteConfirmRetry = false
	r.plannedTransfer = false
	r.plannedTransferLSN = 0
	r.transferFencing.Store(false)
	r.taskRunning = false
	r.taskOpID = 0
	r.cancelActiveOp(ErrReplicaClosed)
	r.resolvePendingApplyReplies(ErrReplicaClosed)
	r.resolvePendingTruncate(ErrReplicaClosed)
	waitCatchupDone := r.detachFollowerCatchupLocked()
	if r.deposeWaitCh != nil {
		r.pendingCloseWaitChs = append(r.pendingCloseWaitChs, r.deposeWaitCh)
		r.deposeWaitCh = nil
	}
	oldRep := r.replicator
	r.replicator = nil
	r.publishSnapshots()
	ev.doneCh <- stopReply{
		oldRep:          oldRep,
		waitCatchupDone: waitCatchupDone,
	}
}

// Stop halts the control event loop, cancels all active background tasks and
// catchup sessions, fences the store, and transitions cleanly to ModeStopped.
// a second caller returns only after the first caller finishes.  the caller
// can then close or wipe the store.
func (r *Replica) Stop() {
	r.stopOnce.Do(r.stop)
}

func (r *Replica) stop() {
	r.open.Store(false)
	r.lease.Revoke()
	if r.stopCancel != nil {
		r.stopCancel()
	}

	var res stopReply
	doneCh := make(chan stopReply, 1)
	if r.postEvent(evStop{doneCh: doneCh}) {
		select {
		case res = <-doneCh:
		case <-r.evDoneCh:
			select {
			case res = <-doneCh:
			default:
			}
		}
	}
	<-r.evDoneCh

	r.bgMu.Lock()
	r.bgClosed = true
	r.bgMu.Unlock()

	if res.waitCatchupDone != nil {
		<-res.waitCatchupDone
	}

	_, _, _, _ = r.store.Fence()
	r.recordFence("stop")
	r.detachReplicatorHooks()
	if res.oldRep != nil {
		res.oldRep.Stop()
	}
	r.abortAllCatchupSessions(ErrReplicaClosed)
	r.bgWG.Wait()
}
