package cluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// ReplicaMode represents the current lifecycle state of one shard replica.
type ReplicaMode uint8

const (
	ModeInit     ReplicaMode = 0
	ModePrimary  ReplicaMode = 1
	ModeFollower ReplicaMode = 2
	ModeCatchup  ReplicaMode = 3
	ModeDeposed  ReplicaMode = 4
	ModeStopped  ReplicaMode = 5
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
	case ModeDeposed:
		return "deposed"
	case ModeStopped:
		return "stopped"
	default:
		return fmt.Sprintf("mode(%d)", m)
	}
}

// shardStore is the unified storage backend interface satisfied by both
// *engine.Engine (run shards) and *IdemStore (idempotency shards).
type shardStore interface {
	followerStore
	Fence() (term, lastLSN, prefixHash uint64, err error)
	Unfence(newTerm uint64)
	IsFenced() bool
	FlushWAL() error
	AppendTermBarrier(term uint64) (uint64, error)
	SetTerm(term uint64)
	Term() uint64
	CommittedLSN() uint64
	SetCommittedLSN(lsn uint64)
	SetReplicationHook(hook engine.ReplicationHook)
	RebuildFromWAL(maxLSN uint64) error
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
	ShardID     uint32
	Kind        ShardKind
	NodeID      string
	BootID      string
	SelfAddr    string
	Clock       sys.Clock
	WALCoord    *wal.NodeWALCoordinator
	Coordinator Coordinator
	ProposeFunc func(ctx context.Context, cmd Command) (*Table, error)
	Controller  *Controller
	Transport   RPCTransport
	ResolveAddr func(nodeID string) string

	// Backing store: provide Engine for ShardKindRun or IdemStore for ShardKindIdem.
	Engine            *engine.Engine
	IdemStore         *IdemStore
	DeferredReclaimer *DeferredReclaimer

	// Replication tuning.
	CommitLevel             CommitLevel
	TailMaxBytes            int
	TailMaxRecords          int
	MaxBatchBytes           int
	MaxBatchRecords         int
	AckTimeout              time.Duration
	SlowFollowerThresholdUS uint64
	SlowFollowerDuration    time.Duration
	CatchupReadyLag         uint64
	RetryBackoff            time.Duration

	// Catchup tuning.
	CatchupConcurrency      int
	CatchupChunkBytes       int
	CatchupLiveBufSize      int
	CatchupStallTimeout     time.Duration
	CatchupFlushBytesPerSec int64
	CatchupLimiter          *wal.DrainLimiter
	CatchupFSFactory        func() (sys.FileStore, error)

	// Re-emission of recent deleted idempotency tombstones on promotion.
	TombstoneRescanWindow time.Duration
	OnReemitIdemTombstone IdemTombstoneEmitter

	// Optional hooks for observability/testing.
	OnSlowFollower    func(peerID string, isHardTimeout bool, p99US uint64)
	OnPeerNeedCatchup func(peerID string, ack ReplAckMsg)
}

func (c ReplicaConfig) withDefaults() ReplicaConfig {
	if c.Clock == nil {
		c.Clock = sys.NewRealClock()
	}
	if c.Kind == 0 {
		if c.IdemStore != nil && c.Engine == nil {
			c.Kind = ShardKindIdem
		} else {
			c.Kind = ShardKindRun
		}
	}
	if c.CommitLevel == 0 {
		c.CommitLevel = CommitLevelAll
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

// Replica coordinates one shard's full lifecycle across engine/idem store,
// bounded replication Tail, primary Replicator, Follower receiver, 3-phase
// catchup, monotonic lease enforcement, planned transfers, and safe deposition
// recovery.
type Replica struct {
	shardID uint32
	kind    ShardKind
	nodeID  string
	cfg     ReplicaConfig

	eng   *engine.Engine
	idem  *IdemStore
	store shardStore

	tail     *Tail
	follower *Follower
	lease    *LeaseTracker

	open                 atomic.Bool
	raftLeaderNowMS      atomic.Int64
	nextCatchupSessionID atomic.Uint64

	mu                    sync.Mutex
	mode                  ReplicaMode
	promoting             bool
	promoteConfirmRetry   bool
	promoteCancel         context.CancelFunc
	promoteDoneCh         chan struct{}
	followerCatchupCancel context.CancelFunc
	followerCatchupDone   chan struct{}
	depRecoverCancel      context.CancelFunc
	depRecoverDone        chan struct{}
	catchupDoneWaitCh     chan struct{}
	catchupStarting       bool
	table                 *Table
	epoch                 uint64
	term                  uint64
	primaryNode           string
	replicas              []string
	inSync                []string
	termBarrierDurable bool
	plannedTransfer    bool
	plannedTransferLSN uint64
	replicator         *Replicator

	stopCtx    context.Context
	stopCancel context.CancelFunc

	catchupMu       sync.Mutex
	catchupSessions map[uint64]*primaryCatchupSession

	catchupRecvMu sync.Mutex
	catchupRecv   *followerCatchupReceiver

	bgWG sync.WaitGroup
}

// NewReplica constructs a Replica around either cfg.Engine (ShardKindRun) or
// cfg.IdemStore (ShardKindIdem).
func NewReplica(cfg ReplicaConfig) (*Replica, error) {
	switch cfg.CommitLevel {
	case 0, CommitLevelAll:
	case CommitLevelPrimary, CommitLevelTwo:
		return nil, fmt.Errorf("%w: commit level %d is unsupported; use CommitLevelAll", ErrInvalidCommand, cfg.CommitLevel)
	default:
		return nil, fmt.Errorf("%w: unsupported commit level %d; use CommitLevelAll", ErrInvalidCommand, cfg.CommitLevel)
	}
	cfg = cfg.withDefaults()
	var store shardStore
	if cfg.Engine != nil {
		cfg.Engine.EnableCommitTracking(true)
		store = cfg.Engine
	} else if cfg.IdemStore != nil {
		cfg.IdemStore.EnableCommitTracking(true)
		store = cfg.IdemStore
	} else {
		return nil, fmt.Errorf("cluster: NewReplica requires either Engine or IdemStore")
	}

	tail := NewTail(cfg.TailMaxBytes, cfg.TailMaxRecords)
	stTerm, stDur, _, stHash := store.WALState()
	if stDur > 0 {
		tail.ResetWithState(stTerm, stDur, stHash)
	}

	stopCtx, stopCancel := context.WithCancel(context.Background())
	r := &Replica{
		shardID:         cfg.ShardID,
		kind:            cfg.Kind,
		nodeID:          cfg.NodeID,
		cfg:             cfg,
		eng:             cfg.Engine,
		idem:            cfg.IdemStore,
		store:           store,
		tail:            tail,
		follower:        NewFollower(cfg.ShardID, store, cfg.Clock),
		lease:           NewLeaseTracker(),
		mode:            ModeInit,
		stopCtx:         stopCtx,
		stopCancel:      stopCancel,
		catchupSessions: make(map[uint64]*primaryCatchupSession),
	}
	if cfg.WALCoord != nil && cfg.WALCoord.WAL() != nil {
		r.follower.SetWAL(cfg.WALCoord.WAL())
	}
	r.follower.SetTruncateAppliedFallback(r.truncateAppliedSuffix)
	return r, nil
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

// Follower returns the shard's follower receiver.
func (r *Replica) Follower() *Follower { return r.follower }

// Lease returns the shard's monotonic LeaseTracker.
func (r *Replica) Lease() *LeaseTracker { return r.lease }

// Replicator returns the active primary Replicator, or nil if not primary.
func (r *Replica) Replicator() *Replicator {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.replicator
}

// Mode returns the replica's current lifecycle state.
func (r *Replica) Mode() ReplicaMode {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.mode
}

// CurrentTerm returns the replica's last reconciled routing-table term.
func (r *Replica) CurrentTerm() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.term
}

// IsOpen reports whether the primary replica is currently open for reads and
// writes.
func (r *Replica) IsOpen() bool {
	return r.open.Load()
}

// HasPlannedTransfer reports whether this replica has voluntarily relinquished
// primary ownership for term (or any term when term == 0) via PrepareTransfer
// and has not yet been aborted or superseded by a higher term.
func (r *Replica) HasPlannedTransfer(term uint64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.plannedTransfer && (term == 0 || r.term == term)
}

// NeedsCatchup reports whether either the backing engine or the follower
// receiver requires catchup before participating in elections or replication.
func (r *Replica) NeedsCatchup() bool {
	if r.eng != nil && r.eng.NeedsCatchup() {
		return true
	}
	return r.follower.NeedsCatchup()
}

// RaftLeaderNowMS returns the most recent coordinator leader wall-clock
// timestamp received via OnReportAck.
func (r *Replica) RaftLeaderNowMS() int64 {
	return r.raftLeaderNowMS.Load()
}

// OnReportSent records the local monotonic start timestamp before sending a
// coordinator heartbeat report (paired with OnReportAck).
func (r *Replica) OnReportSent() time.Duration {
	return r.cfg.Clock.MonoNow()
}

// OnReportAck renews the monotonic lease anchored at reqStartMono (only when
// the replica is primary or actively promoting to primary) and updates the
// latest coordinator leader wall-clock timestamp.
func (r *Replica) OnReportAck(reqStartMono time.Duration, leaseTTL time.Duration, raftLeaderNowMS int64) {
	if raftLeaderNowMS > 0 {
		for {
			cur := r.raftLeaderNowMS.Load()
			if raftLeaderNowMS <= cur {
				break
			}
			if r.raftLeaderNowMS.CompareAndSwap(cur, raftLeaderNowMS) {
				break
			}
		}
	}
	nowMono := r.cfg.Clock.MonoNow()
	r.mu.Lock()
	if leaseTTL > 0 && (r.mode == ModePrimary || (r.mode == ModeInit && r.promoting)) {
		r.lease.RecordRenewal(reqStartMono, leaseTTL)
	}
	if r.mode == ModePrimary && r.termBarrierDurable && !r.plannedTransfer && r.lease.Valid(nowMono) && !r.store.IsFenced() {
		r.open.Store(true)
	}
	r.mu.Unlock()
}

// RevokeIfDeposedBy atomically checks under r.mu whether tbl deposes this
// replica (missing shard, different primary, boot mismatch, or higher term
// than r.term) and, if so, immediately closes, revokes the monotonic lease,
// cancels any in-flight promotion, and fences the backing store. Checking
// r.term under r.mu prevents a concurrent report from cancelling a promotion
// that has already advanced to tbl's term.
func (r *Replica) RevokeIfDeposedBy(tbl *Table) bool {
	if tbl == nil {
		return false
	}
	sr, ok := tbl.Shard(r.shardID)
	r.mu.Lock()
	deposed := !ok ||
		sr.Primary != r.nodeID ||
		sr.Term > r.term ||
		(sr.PrimaryBootID != "" && r.cfg.BootID != "" && sr.PrimaryBootID != r.cfg.BootID)
	if deposed {
		r.open.Store(false)
		r.lease.Revoke()
		if r.mode == ModePrimary || r.promoting {
			if r.promoteCancel != nil {
				r.promoteCancel()
			}
			_, _, _, _ = r.store.Fence()
		}
	}
	r.mu.Unlock()
	return deposed
}

// CheckPrimaryRead verifies that this replica is currently an open primary with
// a valid monotonic lease. If the lease has expired, open is immediately
// flipped to false and NotPrimaryError is returned.
func (r *Replica) CheckPrimaryRead() error {
	return r.checkPrimary("read")
}

// CheckPrimaryWrite verifies that this replica is currently an open primary
// with a valid monotonic lease. If the lease has expired, open is immediately
// flipped to false and NotPrimaryError is returned.
func (r *Replica) CheckPrimaryWrite() error {
	return r.checkPrimary("write")
}

func (r *Replica) checkPrimary(op string) error {
	r.mu.Lock()
	mode := r.mode
	primaryNode := r.primaryNode
	epoch := r.epoch
	term := r.term
	var tableVer uint64
	var primaryAddr string
	if r.table != nil {
		tableVer = r.table.Version
		if primaryNode != "" {
			if n, ok := r.table.Node(primaryNode); ok {
				primaryAddr = n.Addr
			}
		}
	}
	r.mu.Unlock()

	if mode != ModePrimary {
		r.open.Store(false)
		return &NotPrimaryError{
			ShardID:      r.shardID,
			PrimaryNode:  primaryNode,
			PrimaryAddr:  primaryAddr,
			Epoch:        epoch,
			Term:         term,
			TableVersion: tableVer,
			Reason:       fmt.Sprintf("%s rejected in mode %s", op, mode),
		}
	}
	if !r.lease.Valid(r.cfg.Clock.MonoNow()) {
		r.open.Store(false)
		return &NotPrimaryError{
			ShardID:      r.shardID,
			PrimaryNode:  primaryNode,
			PrimaryAddr:  primaryAddr,
			Epoch:        epoch,
			Term:         term,
			TableVersion: tableVer,
			Reason:       fmt.Sprintf("%s rejected: monotonic lease expired", op),
		}
	}
	if !r.open.Load() {
		return &NotPrimaryError{
			ShardID:      r.shardID,
			PrimaryNode:  primaryNode,
			PrimaryAddr:  primaryAddr,
			Epoch:        epoch,
			Term:         term,
			TableVersion: tableVer,
			Reason:       fmt.Sprintf("%s rejected: replica not open", op),
		}
	}
	return nil
}

// ApplyTable reconciles this replica's role, replication membership, term
// barrier durability, RF=1 Auto-Sync-WAL state, and deposition transitions
// against tbl.
func (r *Replica) ApplyTable(ctx context.Context, tbl *Table) error {
	if tbl == nil {
		return nil
	}

	shard, ok := tbl.Shard(r.shardID)

	r.mu.Lock()
	if r.mode == ModeStopped {
		r.mu.Unlock()
		return ErrReplicaClosed
	}
	if tbl.Version > 0 && r.table != nil && tbl.Version < r.table.Version {
		r.mu.Unlock()
		return nil
	}
	if !ok || !slices.Contains(shard.Replicas, r.nodeID) {
		r.mu.Unlock()
		r.Stop()
		return nil
	}
	if shard.Term < r.term || (shard.Term == r.term && shard.Epoch < r.epoch) {
		r.mu.Unlock()
		return nil
	}
	if r.promoting {
		if shard.Primary == r.nodeID && shard.Term == r.term && !r.promoteConfirmRetry {
			r.table = tbl
			r.epoch = shard.Epoch
			r.primaryNode = shard.Primary
			r.replicas = slices.Clone(shard.Replicas)
			r.inSync = slices.Clone(shard.InSync)
			rep := r.replicator
			r.mu.Unlock()
			if rep != nil {
				rep.UpdateMembers(shard.Epoch, shard.Term, shard.Replicas, shard.InSync)
			}
			return nil
		}
		if r.promoteCancel != nil {
			r.promoteCancel()
		}
		doneCh := r.promoteDoneCh
		r.mu.Unlock()
		if doneCh != nil {
			<-doneCh
		}
		return r.ApplyTable(ctx, tbl)
	}
	prevMode := r.mode
	prevTerm := r.term
	wasPlannedTransfer := r.plannedTransfer
	r.table = tbl
	r.epoch = shard.Epoch
	r.primaryNode = shard.Primary
	r.replicas = slices.Clone(shard.Replicas)
	r.inSync = slices.Clone(shard.InSync)
	r.mu.Unlock()

	// Case 1: This node is the shard Primary in tbl.
	if shard.Primary == r.nodeID {
		if prevMode != ModePrimary && shard.PrimaryBootID != "" && r.cfg.BootID != "" && shard.PrimaryBootID != r.cfg.BootID {
			// This node rebooted with a new BootID while still listed as
			// primary from a previous boot; refuse to open at the stale term
			// until the controller elects a new term.
			r.open.Store(false)
			r.follower.UpdateMembership(shard.Epoch, shard.Term)
			return nil
		}
		if wasPlannedTransfer && prevTerm == shard.Term {
			// A replica that voluntarily relinquished via PrepareTransfer at
			// prevTerm must remain fenced in ModeFollower across unrelated
			// same-term Table.Version bumps until either a higher term arrives
			// or AbortTransfer explicitly clears plannedTransfer.
			r.open.Store(false)
			r.follower.UpdateMembership(shard.Epoch, shard.Term)
			return nil
		}
		if prevMode == ModePrimary && prevTerm == shard.Term && !wasPlannedTransfer {
			r.mu.Lock()
			rep := r.replicator
			r.mu.Unlock()
			if rep != nil {
				rep.UpdateMembers(shard.Epoch, shard.Term, shard.Replicas, shard.InSync)
			}
			return nil
		}
		return r.promoteToPrimary(ctx, tbl, shard)
	}

	// Case 2: This node is NOT the shard Primary.
	if prevMode == ModePrimary {
		r.demoteFromPrimary(shard, wasPlannedTransfer)
		return nil
	}

	r.mu.Lock()
	if shard.Term > r.term {
		r.term = shard.Term
	}
	r.plannedTransfer = false
	if r.mode == ModeInit {
		r.mode = ModeFollower
	}
	shouldUnfence := r.mode == ModeFollower && !r.NeedsCatchup()
	r.mu.Unlock()

	if shouldUnfence && r.store.IsFenced() {
		walTerm, _, _ := r.durableWALState()
		r.store.Unfence(walTerm)
	}

	r.follower.UpdateMembership(shard.Epoch, shard.Term)
	return nil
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

func (r *Replica) promoteToPrimary(ctx context.Context, tbl *Table, shard ShardRow) error {
	promoteCtx, promoteCancel := context.WithCancel(context.Background())
	promoteDoneCh := make(chan struct{})
	handedOff := false

	// Cancel and wait for any active follower catchup or deposition recovery
	// before checking NeedsCatchup, fencing, and promoting so background
	// recovery cannot concurrently mutate store state or unfence a stale term.
	var openNotBefore time.Duration
	for {
		r.mu.Lock()
		catchupCancel := r.followerCatchupCancel
		catchupDone := r.followerCatchupDone
		depCancel := r.depRecoverCancel
		depDone := r.depRecoverDone
		if catchupDone == nil && depDone == nil {
			if r.NeedsCatchup() {
				engNeedsCatchup := r.eng != nil && r.eng.NeedsCatchup()
				soleInSync := len(shard.InSync) == 1 && shard.InSync[0] == r.nodeID
				if soleInSync && !engNeedsCatchup && !r.follower.HasFatalDivergence() {
					r.follower.ClearGapNeedsCatchup()
				}
			}
			if r.NeedsCatchup() {
				r.mu.Unlock()
				promoteCancel()
				close(promoteDoneCh)
				return ErrCatchupAborted
			}
			if r.mode == ModeStopped || shard.Term < r.term {
				r.mu.Unlock()
				promoteCancel()
				close(promoteDoneCh)
				return ErrTermStale
			}
			// Fence inbound replication batches before reading durableWALState and
			// appending the term barrier so stale-primary batches cannot race in.
			r.mode = ModeInit
			r.promoting = true
			r.promoteCancel = promoteCancel
			r.promoteDoneCh = promoteDoneCh
			if shard.Term > r.term {
				r.term = shard.Term
			}
			nowMono := r.cfg.Clock.MonoNow()
			if shard.WaitLeaseBeforeOpen {
				openNotBefore = nowMono + tbl.LeaseTTL() + tbl.MaxDrift()
			}
			if r.cfg.Coordinator != nil {
				if graceUntil := r.cfg.Coordinator.LeaderGraceUntil(); graceUntil > openNotBefore {
					openNotBefore = graceUntil
				}
			}
			r.mu.Unlock()
			break
		}
		r.mu.Unlock()
		if catchupCancel != nil {
			catchupCancel()
		}
		if depCancel != nil {
			depCancel()
		}
		if catchupDone != nil {
			<-catchupDone
		}
		if depDone != nil {
			<-depDone
		}
	}
	finishPromotion := func() {
		promoteCancel()
		r.mu.Lock()
		r.promoting = false
		r.promoteConfirmRetry = false
		if r.promoteDoneCh == promoteDoneCh {
			r.promoteCancel = nil
			r.promoteDoneCh = nil
		}
		r.mu.Unlock()
		close(promoteDoneCh)
	}
	defer func() {
		if !handedOff {
			finishPromotion()
		}
	}()
	r.follower.UpdateMembership(shard.Epoch, shard.Term)

	r.open.Store(false)
	if _, _, _, err := r.store.Fence(); err != nil {
		return fmt.Errorf("cluster: fence before promotion: %w", err)
	}
	r.stopActiveReplicator()
	r.abortAllCatchupSessions(ErrCatchupAborted)

	promotedTerm := shard.Term

	// When an unplanned failover requires waiting out the prior primary's
	// LeaseTTL + MaxDrift window (or a coordinator leadership grace window),
	// run barrier append, replication, local lease wait, barrier confirmation,
	// and opening asynchronously so ApplyTable / Node.ReconcileTable never
	// blocks other shards hosted on this node.
	if openNotBefore > r.cfg.Clock.MonoNow() {
		handedOff = true
		r.bgWG.Add(1)
		go func() {
			defer r.bgWG.Done()
			defer finishPromotion()
			r.runAsyncPromotion(promoteCtx, tbl, shard, promotedTerm, openNotBefore)
		}()
		return nil
	}

	// Link caller ctx cancellation for the synchronous fast path (CmdInit,
	// CmdAddShards, or voluntary CmdTransferPrimary with WaitLeaseBeforeOpen=false).
	syncCtx, cancelSync := context.WithCancel(ctx)
	stopSyncLink := context.AfterFunc(promoteCtx, cancelSync)
	defer func() {
		stopSyncLink()
		cancelSync()
	}()

	rep, curLSN, barrierTargetLSN, needBarrierReplication, err := r.setupPromotionReplicator(syncCtx, promoteCtx, shard, promotedTerm)
	if err != nil {
		return err
	}

	if needBarrierReplication {
		rep.SetHeadLSN(barrierTargetLSN)
		committed, err := rep.WaitCommittedOrPeerFailure(syncCtx, barrierTargetLSN)
		if err != nil {
			r.stopActiveReplicator()
			return err
		}
		if !committed {
			// At least one InSync peer is not yet ready (e.g., still booting
			// during cluster startup or dead awaiting controller shrink). Hand
			// off barrier completion to a background goroutine so ApplyTable
			// and Node.ReconcileTable never deadlock waiting on peers.
			handedOff = true
			r.bgWG.Add(1)
			go func() {
				defer r.bgWG.Done()
				defer finishPromotion()
				latestTbl, latestShard, waitErr := r.waitBarrierCommitted(promoteCtx, rep, barrierTargetLSN, tbl, shard, promotedTerm)
				if waitErr != nil {
					r.stopActiveReplicator()
					return
				}
				if latestTbl != nil {
					tbl = latestTbl
					shard = latestShard
				}
				_ = r.completePromotion(promoteCtx, promoteCtx, rep, tbl, shard, promotedTerm, curLSN, true)
			}()
			return nil
		}
	}

	err = r.completePromotion(syncCtx, promoteCtx, rep, tbl, shard, promotedTerm, curLSN, false)
	if err != nil {
		if !isDefinitivePromotionErr(err) && syncCtx.Err() == nil && promoteCtx.Err() == nil {
			// Keep the active replicator and retry CmdConfirmTermBarrier in the
			// background so a transient Raft/RPC hiccup does not permanently
			// strand the shard in ModeInit.
			r.mu.Lock()
			r.promoteConfirmRetry = true
			r.mu.Unlock()
			handedOff = true
			r.bgWG.Add(1)
			go func() {
				defer r.bgWG.Done()
				defer finishPromotion()
				if sleepErr := sleepClock(promoteCtx, r.cfg.Clock, 50*time.Millisecond); sleepErr != nil {
					r.stopActiveReplicator()
					return
				}
				_ = r.completePromotion(promoteCtx, promoteCtx, rep, tbl, shard, promotedTerm, curLSN, true)
			}()
			return err
		}
		r.stopActiveReplicator()
		return err
	}
	return nil
}

func isDefinitivePromotionErr(err error) bool {
	return errors.Is(err, ErrInvalidCommand) ||
		errors.Is(err, ErrEpochMismatch) ||
		errors.Is(err, ErrTermStale) ||
		errors.Is(err, ErrNotPrimary) ||
		errors.Is(err, ErrShardNotFound) ||
		errors.Is(err, ErrNodeNotFound) ||
		errors.Is(err, ErrReplicaClosed)
}

func (r *Replica) runAsyncPromotion(
	promoteCtx context.Context,
	tbl *Table,
	shard ShardRow,
	promotedTerm uint64,
	openNotBefore time.Duration,
) {
	rep, curLSN, barrierTargetLSN, needBarrierReplication, err := r.setupPromotionReplicator(promoteCtx, promoteCtx, shard, promotedTerm)
	if err != nil {
		return
	}

	// Overlap RecTermBarrier replication with the local LeaseTTL + MaxDrift wait
	// so total unplanned failover latency stays bounded by ~LeaseTTL + MaxDrift
	// while never advancing MinCommittedTerm before both complete.
	if needBarrierReplication {
		rep.SetHeadLSN(barrierTargetLSN)
		latestTbl, latestShard, waitErr := r.waitBarrierCommitted(promoteCtx, rep, barrierTargetLSN, tbl, shard, promotedTerm)
		if waitErr != nil {
			r.stopActiveReplicator()
			return
		}
		if latestTbl != nil {
			tbl = latestTbl
			shard = latestShard
		}
	}

	if rem := openNotBefore - r.cfg.Clock.MonoNow(); rem > 0 {
		if err := sleepClock(promoteCtx, r.cfg.Clock, rem); err != nil {
			r.stopActiveReplicator()
			return
		}
	}

	if promoteCtx.Err() != nil {
		r.stopActiveReplicator()
		return
	}
	if r.cfg.Coordinator != nil {
		if curTbl := r.cfg.Coordinator.Table(); curTbl != nil && curTbl.Version >= tbl.Version {
			row, ok := curTbl.Shard(r.shardID)
			if !ok || row.Primary != r.nodeID || row.Term != promotedTerm {
				r.stopActiveReplicator()
				return
			}
			if curTbl.Version > tbl.Version {
				tbl = curTbl
				shard = row
				rep.UpdateMembers(row.Epoch, row.Term, row.Replicas, row.InSync)
			}
		}
	}

	_ = r.completePromotion(promoteCtx, promoteCtx, rep, tbl, shard, promotedTerm, curLSN, true)
}

func (r *Replica) setupPromotionReplicator(
	ctx context.Context,
	promoteCtx context.Context,
	shard ShardRow,
	promotedTerm uint64,
) (*Replicator, uint64, uint64, bool, error) {
	r.mu.Lock()
	invalid := r.mode != ModeInit || !r.promoting || r.term != promotedTerm
	r.mu.Unlock()
	if promoteCtx.Err() != nil || invalid {
		return nil, 0, 0, false, ErrTermStale
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, 0, false, err
	}

	// Sync follower watermarks from durable WAL state without draining
	// uncommitted pendingReplicated records yet; pending records are drained
	// only after RecTermBarrier commits and CmdConfirmTermBarrier succeeds in
	// completePromotion so an aborted promotion never marks unconfirmed entries
	// applied or committed.
	r.follower.SyncFromStore()

	// Read exact durable WAL state before writing the barrier so we can build
	// the identical RecTermBarrier record for the DRAM replication tail.
	walPrevTerm, walPrevLSN, walPrevHash := r.durableWALState()

	baseLSN := walPrevLSN
	var barrierTargetLSN uint64
	if walPrevTerm < shard.Term {
		barrierLSN, err := r.store.AppendTermBarrier(shard.Term)
		if err != nil {
			return nil, 0, 0, false, fmt.Errorf("cluster: append term barrier term=%d: %w", shard.Term, err)
		}
		_, afterLSN, afterHash := r.durableWALState()
		if afterLSN == 0 {
			afterLSN = barrierLSN
		}
		barrierTargetLSN = afterLSN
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
		if walPrevLSN > 0 && shard.MinCommittedTerm < shard.Term {
			// A prior promotion attempt already persisted RecTermBarrier(term)
			// locally before failing confirm; ensure all InSync peers receive
			// and fsync up to walPrevLSN before confirming MinCommittedTerm.
			baseLSN = walPrevLSN - 1
			barrierTargetLSN = walPrevLSN
		}
	}

	_, curLSN, _ := r.durableWALState()
	if r.eng != nil {
		r.eng.EnableCommitTracking(true)
	}
	if r.idem != nil {
		r.idem.EnableCommitTracking(true)
	}
	// Do not advance r.store.SetCommittedLSN before RecTermBarrier commits;
	// OnCommitted and completePromotion advance the store's committed watermark
	// only after durability across InSync and barrier confirmation succeed.
	needBarrierReplication := barrierTargetLSN > 0 && shard.MinCommittedTerm < shard.Term && r.cfg.Transport != nil

	repBaseLSN := curLSN
	if needBarrierReplication {
		repBaseLSN = baseLSN
	}
	var repWAL *wal.WAL
	if r.cfg.WALCoord != nil {
		repWAL = r.cfg.WALCoord.WAL()
	}
	rep := NewReplicator(ReplicatorConfig{
		ShardID:                 r.shardID,
		NodeID:                  r.nodeID,
		Epoch:                   shard.Epoch,
		Term:                    promotedTerm,
		BaseLSN:                 repBaseLSN,
		Replicas:                shard.Replicas,
		InSync:                  shard.InSync,
		Clock:                   r.cfg.Clock,
		Transport:               r.cfg.Transport,
		Tail:                    r.tail,
		WAL:                     repWAL,
		CommitLevel:             r.cfg.CommitLevel,
		MaxBatchBytes:           r.cfg.MaxBatchBytes,
		MaxBatchRecords:         r.cfg.MaxBatchRecords,
		AckTimeout:              r.cfg.AckTimeout,
		SlowFollowerThresholdUS: r.cfg.SlowFollowerThresholdUS,
		SlowFollowerDuration:    r.cfg.SlowFollowerDuration,
		CatchupReadyLag:         r.cfg.CatchupReadyLag,
		RetryBackoff:            r.cfg.RetryBackoff,
		ResolveAddr:             r.resolveNodeAddr,
		OnCommitted:             r.store.SetCommittedLSN,
		OnSlowFollower:          r.handleSlowFollower,
		OnExpandingReady: func(peerID string, peerBootID string, ackedLSN uint64) bool {
			return r.handleExpandingReady(promotedTerm, peerID, peerBootID, ackedLSN)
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
			r.mu.Lock()
			mode := r.mode
			promoting := r.promoting
			planned := r.plannedTransfer
			curTerm := r.term
			r.mu.Unlock()
			if promoting && mode == ModeInit && curTerm == promotedTerm {
				return nil
			}
			if planned && mode == ModePrimary && curTerm == promotedTerm && !r.store.IsFenced() {
				if r.cfg.Coordinator == nil || r.lease.Valid(r.cfg.Clock.MonoNow()) {
					return nil
				}
				return ErrNotPrimary
			}
			if r.cfg.Coordinator != nil {
				return r.CheckPrimaryWrite()
			}
			if mode != ModePrimary || !r.open.Load() || r.store.IsFenced() {
				return ErrNotPrimary
			}
			return nil
		},
	})

	r.mu.Lock()
	if promoteCtx.Err() != nil || r.mode != ModeInit || !r.promoting || r.term != promotedTerm {
		r.mu.Unlock()
		rep.Stop()
		return nil, 0, 0, false, ErrTermStale
	}
	r.replicator = rep
	r.mu.Unlock()

	return rep, curLSN, barrierTargetLSN, needBarrierReplication, nil
}

func (r *Replica) completePromotion(
	ctx context.Context,
	promoteCtx context.Context,
	rep *Replicator,
	tbl *Table,
	shard ShardRow,
	promotedTerm uint64,
	curLSN uint64,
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
			// Refresh effectiveEpoch if a same-term membership change (such as
			// shrinking a dead peer during promotion) bumped Epoch while we waited.
			var curTbl *Table
			if r.cfg.Coordinator != nil {
				if ct := r.cfg.Coordinator.Table(); ct != nil && ct.Version >= tbl.Version {
					curTbl = ct
				}
			}
			r.mu.Lock()
			if r.table != nil && r.table.Version >= tbl.Version && (curTbl == nil || r.table.Version > curTbl.Version) {
				curTbl = r.table
			}
			r.mu.Unlock()
			if curTbl != nil {
				row, ok := curTbl.Shard(r.shardID)
				if !ok || row.Primary != r.nodeID || row.Term != promotedTerm {
					r.stopActiveReplicator()
					return ErrTermStale
				}
				if row.MinCommittedTerm >= promotedTerm {
					shard = row
					effectiveEpoch = row.Epoch
					tbl = curTbl
					rep.UpdateMembers(row.Epoch, row.Term, row.Replicas, row.InSync)
					break
				}
				if row.Epoch > effectiveEpoch {
					shard = row
					effectiveEpoch = row.Epoch
					tbl = curTbl
					rep.UpdateMembers(row.Epoch, row.Term, row.Replicas, row.InSync)
				}
			}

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
						rep.UpdateMembers(row.Epoch, row.Term, row.Replicas, row.InSync)
					}
					tbl = updatedTbl
				}
				break
			}
			if errors.Is(err, ErrEpochMismatch) && r.cfg.Coordinator != nil {
				if latestTbl := r.cfg.Coordinator.Table(); latestTbl != nil {
					if row, ok := latestTbl.Shard(r.shardID); ok && row.Primary == r.nodeID && row.Term == promotedTerm {
						if row.MinCommittedTerm >= promotedTerm {
							shard = row
							effectiveEpoch = row.Epoch
							tbl = latestTbl
							rep.UpdateMembers(row.Epoch, row.Term, row.Replicas, row.InSync)
							break
						}
						if row.Epoch > effectiveEpoch {
							shard = row
							effectiveEpoch = row.Epoch
							tbl = latestTbl
							rep.UpdateMembers(row.Epoch, row.Term, row.Replicas, row.InSync)
							continue
						}
					}
				}
			}
			definitive := isDefinitivePromotionErr(err)
			if !retryTransientConfirm || definitive || ctx.Err() != nil || promoteCtx.Err() != nil {
				if retryTransientConfirm || definitive || ctx.Err() != nil || promoteCtx.Err() != nil {
					r.stopActiveReplicator()
				}
				return fmt.Errorf("cluster: confirm term barrier term=%d: %w", shard.Term, err)
			}
			if r.cfg.Coordinator != nil {
				if latestTbl := r.cfg.Coordinator.Table(); latestTbl != nil && latestTbl.Version >= tbl.Version {
					if row, ok := latestTbl.Shard(r.shardID); !ok || row.Primary != r.nodeID || row.Term != promotedTerm {
						r.stopActiveReplicator()
						return ErrTermStale
					}
				}
			}
			if sleepErr := sleepClock(ctx, r.cfg.Clock, backoff); sleepErr != nil {
				r.stopActiveReplicator()
				return sleepErr
			}
			backoff = min(backoff*2, 250*time.Millisecond)
		}
	}
	// Now that RecTermBarrier has committed across InSync and
	// CmdConfirmTermBarrier succeeded, drain any buffered replicated records
	// into in-memory state before advancing CommittedLSN and unfencing.
	if err := r.store.FlushPendingReplicated(); err != nil {
		r.stopActiveReplicator()
		return fmt.Errorf("cluster: flush pending replicated on promotion: %w", err)
	}
	if curLSN > r.store.CommittedLSN() {
		r.store.SetCommittedLSN(curLSN)
	}

	// Install the replication hook and read commit waiter strictly BEFORE
	// unfencing the store so no write can ever stage and bypass Tail.
	r.store.SetReplicationHook(rep)
	if r.eng != nil {
		r.eng.SetReadCommitWaiter(rep.WaitCommitted)
	}
	if r.idem != nil {
		r.idem.SetReadCommitWaiter(rep.WaitCommitted)
	}
	if r.cfg.DeferredReclaimer != nil {
		r.cfg.DeferredReclaimer.SetReplicator(rep)
	}

	for {
		r.mu.Lock()
		invalid := r.mode != ModeInit || !r.promoting || r.term != promotedTerm
		if ctx.Err() != nil || promoteCtx.Err() != nil || invalid {
			r.mu.Unlock()
			r.open.Store(false)
			r.stopActiveReplicator()
			if ctx.Err() != nil && promoteCtx.Err() == nil && !invalid {
				return ctx.Err()
			}
			return ErrTermStale
		}
		// Adopt any newer same-term routing table delivered via ApplyTable while
		// promotion was in flight so newer membership updates (such as a shrink
		// to RF=1) are never overwritten by stale metadata.
		var adoptedRow *ShardRow
		if r.table != nil && (tbl == nil || r.table.Version > tbl.Version) {
			if row, ok := r.table.Shard(r.shardID); ok {
				if row.Term != promotedTerm || row.Primary != r.nodeID {
					r.mu.Unlock()
					r.open.Store(false)
					r.stopActiveReplicator()
					return ErrTermStale
				}
				tbl = r.table
				shard = row
				effectiveEpoch = row.Epoch
				rowCopy := row
				adoptedRow = &rowCopy
			}
		}
		if adoptedRow != nil {
			r.mu.Unlock()
			rep.UpdateMembers(adoptedRow.Epoch, adoptedRow.Term, adoptedRow.Replicas, adoptedRow.InSync)
			continue
		}

		r.store.Unfence(promotedTerm)
		r.table = tbl
		r.epoch = effectiveEpoch
		r.term = promotedTerm
		r.replicas = slices.Clone(shard.Replicas)
		r.inSync = slices.Clone(shard.InSync)
		r.mode = ModePrimary
		r.termBarrierDurable = true
		r.plannedTransfer = false
		r.replicator = rep
		// In lease-enforced cluster mode (Coordinator != nil), only open once a
		// valid monotonic lease covers this term; otherwise remain closed in
		// ModePrimary until the next OnReportAck grants a lease.
		canOpen := r.cfg.Coordinator == nil || r.lease.Valid(r.cfg.Clock.MonoNow())
		r.open.Store(canOpen)
		r.mu.Unlock()
		break
	}

	// Re-emit recently deleted run idempotency tombstones asynchronously so
	// idempotency shards never miss tombstones lost during a primary failover.
	if r.eng != nil {
		r.spawnRecentTombstoneReemit()
	}

	return nil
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
				r.mu.Lock()
				if r.promoting && r.term == promotedTerm && (r.table == nil || nextTbl.Version >= r.table.Version) {
					r.table = nextTbl
					r.epoch = row.Epoch
					r.replicas = slices.Clone(row.Replicas)
					r.inSync = slices.Clone(row.InSync)
				}
				r.mu.Unlock()
				rep.UpdateMembers(row.Epoch, row.Term, row.Replicas, row.InSync)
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
func (r *Replica) seedTailFromWAL(walPrevTerm, walPrevLSN, walPrevHash uint64) {
	if walPrevLSN == 0 || r.cfg.WALCoord == nil || r.cfg.WALCoord.WAL() == nil {
		r.tail.ResetWithState(walPrevTerm, walPrevLSN, walPrevHash)
		return
	}
	const maxSeedRecords = 1024
	w := r.cfg.WALCoord.WAL()
	var seedFrom uint64 = 1
	if walPrevLSN > maxSeedRecords {
		seedFrom = walPrevLSN - maxSeedRecords + 1
	}
	if ckpt := w.Checkpoint(r.shardID); ckpt > seedFrom {
		seedFrom = ckpt
	}
	if seedFrom > walPrevLSN {
		r.tail.ResetWithState(walPrevTerm, walPrevLSN, walPrevHash)
		return
	}
	anchorFrom := seedFrom
	if anchorFrom > 1 {
		anchorFrom--
	}
	var recs []wal.Record
	err := w.ReplayShardRange(r.shardID, anchorFrom, walPrevLSN, func(rec wal.Record) error {
		if rec.Type == wal.RecShardReset {
			recs = append(recs[:0], rec)
			return nil
		}
		recs = append(recs, rec)
		return nil
	})
	if err != nil || len(recs) == 0 || recs[len(recs)-1].LSN != walPrevLSN {
		r.tail.ResetWithState(walPrevTerm, walPrevLSN, walPrevHash)
		return
	}

	startIdx := 0
	if recs[0].Type == wal.RecShardReset {
		r.tail.ResetWithState(recs[0].Term, recs[0].LSN, recs[0].PrefixHash)
		startIdx = 1
	} else if recs[0].LSN == 1 {
		r.tail.ResetWithState(0, 0, 0)
	} else if anchor, ok := walShardResetAnchor(w, r.shardID); ok && anchor.LSN+1 == recs[0].LSN {
		r.tail.ResetWithState(anchor.Term, anchor.LSN, anchor.PrefixHash)
		startIdx = 0
	} else {
		r.tail.ResetWithState(recs[0].Term, recs[0].LSN, recs[0].PrefixHash)
		startIdx = 1
	}
	for i := startIdx; i < len(recs); i++ {
		r.tail.Append(recs[i])
	}
	if r.tail.MaxLSN() != walPrevLSN {
		r.tail.ResetWithState(walPrevTerm, walPrevLSN, walPrevHash)
	}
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
	r.mu.Lock()
	rep := r.replicator
	r.mu.Unlock()
	if rep == nil {
		return ErrNotPrimary
	}
	return rep.WaitCommitted(ctx, lsn)
}

func (r *Replica) demoteFromPrimary(shard ShardRow, planned bool) {
	// Perform mode transition, lease revocation, close, and store fencing
	// atomically under r.mu so a concurrent OnReportAck can never re-open a
	// deposed replica.
	r.mu.Lock()
	r.open.Store(false)
	r.lease.Revoke()
	r.term = max(r.term, shard.Term)
	r.plannedTransfer = false
	if planned {
		r.mode = ModeFollower
	} else {
		r.mode = ModeDeposed
	}
	_, _, _, _ = r.store.Fence()
	r.mu.Unlock()

	r.stopActiveReplicator()
	r.abortAllCatchupSessions(ErrCatchupAborted)

	r.follower.SyncFromStore()
	r.follower.UpdateMembership(shard.Epoch, shard.Term)
}

func (r *Replica) stopActiveReplicator() {
	r.store.SetReplicationHook(nil)
	if r.eng != nil {
		r.eng.SetReadCommitWaiter(nil)
	}
	if r.idem != nil {
		r.idem.SetReadCommitWaiter(nil)
	}
	if r.cfg.DeferredReclaimer != nil {
		r.cfg.DeferredReclaimer.SetReplicator(nil)
	}

	r.mu.Lock()
	rep := r.replicator
	r.replicator = nil
	r.mu.Unlock()

	if rep != nil {
		rep.Stop()
	}
}

// PrepareTransfer self-fences a primary replica, flushes all committed writes
// to in-sync followers, and transitions cleanly to ModeFollower while staying
// in InSync for a zero-RF-dip planned primary handoff. It returns the primary's
// attested BootID, Term, Epoch, and flushed CommittedLSN. If flushing peers
// fails before self-fencing completes, the replica cleanly unwinds back to
// serving primary instead of stranding itself closed. Calling PrepareTransfer
// repeatedly at the same expectedTerm after it has already prepared is
// idempotent so epoch-mismatch retries succeed cleanly.
func (r *Replica) PrepareTransfer(ctx context.Context, expectedTerm uint64) (TransferPrepareResult, error) {
	r.mu.Lock()
	if r.plannedTransfer && r.mode == ModeFollower && (expectedTerm == 0 || r.term == expectedTerm) {
		res := TransferPrepareResult{
			BootID:       r.cfg.BootID,
			Term:         r.term,
			Epoch:        r.epoch,
			CommittedLSN: r.plannedTransferLSN,
		}
		r.mu.Unlock()
		return res, nil
	}
	if r.mode != ModePrimary {
		r.mu.Unlock()
		return TransferPrepareResult{}, ErrNotPrimary
	}
	if expectedTerm != 0 && r.term != expectedTerm {
		curTerm := r.term
		r.mu.Unlock()
		return TransferPrepareResult{}, fmt.Errorf("%w: expected term %d, current term %d", ErrTermStale, expectedTerm, curTerm)
	}
	curTerm := r.term
	curEpoch := r.epoch
	rep := r.replicator
	// Stop admitting new client writes/reads FIRST without fencing r.store so
	// already-admitted in-flight writes can finish entering Tail and flush to
	// followers; if FlushPeers fails and we unwind, no write is ever stranded
	// between WAL staging and Tail.
	r.plannedTransfer = true
	r.open.Store(false)
	r.mu.Unlock()

	unwind := func() {
		r.mu.Lock()
		if r.mode == ModePrimary && r.term == curTerm && r.replicator == rep {
			r.plannedTransfer = false
			if !r.store.IsFenced() && (r.cfg.Coordinator == nil || r.lease.Valid(r.cfg.Clock.MonoNow())) {
				r.open.Store(true)
			}
		}
		r.mu.Unlock()
	}

	// Wait briefly for any already-staged in-flight writes to enter Tail before
	// flushing peers so Tail catches up to stagedLSN prior to fencing.
	for rep != nil {
		_, _, stagedLSN, _ := r.store.WALState()
		if stagedLSN <= r.tail.MaxLSN() {
			break
		}
		if err := sleepClock(ctx, r.cfg.Clock, time.Millisecond); err != nil {
			unwind()
			return TransferPrepareResult{BootID: r.cfg.BootID, Term: curTerm, Epoch: curEpoch, CommittedLSN: rep.CommittedLSN()}, err
		}
	}

	// Flush primary WAL and all in-sync followers BEFORE fencing r.store,
	// revoking the lease, or transitioning to ModeFollower so a transient
	// FlushPeers failure cleanly unwinds back to normal primary serving with
	// zero Tail gap.
	var flushedLSN uint64
	if rep != nil {
		var err error
		flushedLSN, err = rep.FlushPeers(ctx)
		if err != nil {
			unwind()
			return TransferPrepareResult{BootID: r.cfg.BootID, Term: curTerm, Epoch: curEpoch, CommittedLSN: flushedLSN}, err
		}
	}

	r.mu.Lock()
	if r.mode != ModePrimary || r.term != curTerm || !r.plannedTransfer {
		r.mu.Unlock()
		return TransferPrepareResult{}, ErrTermStale
	}
	_, fencedLSN, _, err := r.store.Fence()
	if err != nil {
		r.plannedTransfer = false
		if !r.store.IsFenced() && (r.cfg.Coordinator == nil || r.lease.Valid(r.cfg.Clock.MonoNow())) {
			r.open.Store(true)
		}
		r.mu.Unlock()
		return TransferPrepareResult{}, err
	}
	r.mu.Unlock()

	committedLSN := fencedLSN
	if rep != nil {
		if fencedLSN > flushedLSN {
			failDepose := func() {
				r.mu.Lock()
				if r.mode == ModePrimary && r.term == curTerm {
					r.open.Store(false)
					r.lease.Revoke()
					r.plannedTransfer = false
					r.plannedTransferLSN = 0
					r.mode = ModeDeposed
				}
				r.mu.Unlock()
				r.follower.SetNeedsCatchup(true)
				r.stopActiveReplicator()
				r.abortAllCatchupSessions(ErrCatchupAborted)
			}
			// A concurrent direct-store write bypassed CheckPrimaryWrite and
			// staged a WAL record just before Fence() without entering Tail.
			// Roll back the uncommitted suffix above flushedLSN before stopping
			// the replicator so readers never observe uncommitted DRAM and
			// P_old matches P_new.
			if err := r.store.RebuildFromWAL(flushedLSN); err != nil {
				failDepose()
				return TransferPrepareResult{BootID: r.cfg.BootID, Term: curTerm, Epoch: curEpoch, CommittedLSN: flushedLSN}, fmt.Errorf("cluster: rebuild from wal during transfer at lsn %d: %w", flushedLSN, err)
			}
			if err := r.resetWALTo(ctx, flushedLSN); err != nil {
				failDepose()
				return TransferPrepareResult{BootID: r.cfg.BootID, Term: curTerm, Epoch: curEpoch, CommittedLSN: flushedLSN}, err
			}
			committedLSN = flushedLSN
		} else if flushedLSN > committedLSN {
			committedLSN = flushedLSN
		}
	}

	// Permanently revoke the lease and transition to ModeFollower atomically
	// under r.mu so OnReportAck cannot re-open this primary.
	r.mu.Lock()
	if r.mode != ModePrimary || r.term != curTerm {
		r.mu.Unlock()
		return TransferPrepareResult{}, ErrTermStale
	}
	curEpoch = r.epoch
	r.open.Store(false)
	r.lease.Revoke()
	r.plannedTransferLSN = committedLSN
	r.mode = ModeFollower
	r.mu.Unlock()

	r.stopActiveReplicator()
	// Keep commit tracking enabled on Replica-managed followers so WAL
	// reclamation never writes unreplicated RecCheckpoint records into WAL.
	if r.eng != nil {
		r.eng.EnableCommitTracking(true)
	}
	if r.idem != nil {
		r.idem.EnableCommitTracking(true)
	}
	r.abortAllCatchupSessions(ErrCatchupAborted)

	r.follower.SyncFromStore()
	return TransferPrepareResult{
		BootID:       r.cfg.BootID,
		Term:         curTerm,
		Epoch:        curEpoch,
		CommittedLSN: committedLSN,
	}, nil
}

// AbortTransfer unwinds a prepared planned transfer when CmdTransferPrimary is
// deterministically rejected prior to commit, restoring primary serving without
// waiting for a controller unhealthy-primary failover.
func (r *Replica) AbortTransfer(ctx context.Context, expectedTerm uint64) error {
	r.mu.Lock()
	if !r.plannedTransfer || r.mode != ModeFollower || (expectedTerm != 0 && r.term != expectedTerm) {
		r.mu.Unlock()
		return nil
	}
	tbl := r.table
	if r.cfg.Coordinator != nil {
		if cur := r.cfg.Coordinator.Table(); cur != nil && (tbl == nil || cur.Version >= tbl.Version) {
			tbl = cur
		}
	}
	if tbl == nil {
		r.mu.Unlock()
		return nil
	}
	sr, ok := tbl.Shard(r.shardID)
	if !ok || sr.Primary != r.nodeID || sr.Term != r.term {
		r.mu.Unlock()
		return nil
	}
	r.plannedTransfer = false
	r.plannedTransferLSN = 0
	r.mu.Unlock()
	return r.ApplyTable(ctx, tbl)
}

func (r *Replica) resetWALTo(ctx context.Context, targetLSN uint64) error {
	if r.cfg.WALCoord == nil || r.cfg.WALCoord.WAL() == nil {
		return nil
	}
	w := r.cfg.WALCoord.WAL()
	st, _ := w.ShardState(r.shardID)
	if st.DurableLSN <= targetLSN {
		return nil
	}
	var targetTerm, targetHash uint64
	found := false
	if targetLSN > 0 {
		_ = w.ReplayShardRange(r.shardID, 0, targetLSN, func(rec wal.Record) error {
			if rec.LSN == targetLSN {
				targetTerm = rec.Term
				targetHash = rec.PrefixHash
				found = true
			}
			return nil
		})
		if !found {
			if anchor, ok := walShardResetAnchor(w, r.shardID); ok && anchor.LSN == targetLSN {
				targetTerm = anchor.Term
				targetHash = anchor.PrefixHash
				found = true
			}
		}
		if !found {
			if recs, inTail := r.tail.Range(targetLSN, 1); inTail && len(recs) > 0 && recs[0].LSN == targetLSN {
				targetTerm = recs[0].Term
				targetHash = recs[0].PrefixHash
				found = true
			}
		}
		if !found {
			st, _ = w.ShardState(r.shardID)
			if st.DurableLSN == targetLSN {
				targetTerm = st.LastTerm
				targetHash = st.PrefixHash
				found = true
			}
		}
		if !found {
			// Target LSN is below the retained WAL checkpoint and not in the
			// in-memory tail; refuse to append a ShardReset with zeroed (Term,
			// PrefixHash), which would violate monotonic term invariants.
			r.follower.SetNeedsCatchup(true)
			return fmt.Errorf("%w: cannot reset wal to lsn %d: record no longer retained", ErrNeedCatchup, targetLSN)
		}

		// AppendShardReset advances WAL.shardResetPos so subsequent replays
		// skip all WAL records preceding the reset marker. Flush all state up
		// to targetLSN into durable cold/aux/snapshot storage first so a later
		// restart or second deposition rebuild never loses hot runs <= targetLSN.
		if r.eng != nil {
			if err := r.eng.FlushDirtyForSnapshot(ctx, targetLSN, 0); err != nil && !errors.Is(err, engine.ErrColdNotConfigured) {
				r.follower.SetNeedsCatchup(true)
				return fmt.Errorf("cluster: flush dirty state before wal reset to lsn %d: %w", targetLSN, err)
			}
		} else if r.idem != nil {
			if err := r.idem.ReclaimWAL(); err != nil {
				r.follower.SetNeedsCatchup(true)
				return fmt.Errorf("cluster: snapshot idem store before wal reset to lsn %d: %w", targetLSN, err)
			}
		}
	}
	if err := w.AppendShardReset(r.shardID, targetTerm, targetLSN, targetHash); err != nil {
		return fmt.Errorf("cluster: reset wal to lsn %d: %w", targetLSN, err)
	}
	var ckpt uint64
	if targetLSN > 0 {
		ckpt = targetLSN + 1
	}
	r.cfg.WALCoord.ResetShardCheckpoint(r.shardID, ckpt)
	return nil
}

// truncateAppliedSuffix handles in-band follower suffix truncation when the
// diverged suffix was already applied to in-memory state (for example after a
// crash/restart replayed an uncommitted WAL tail). It rebuilds memory up to
// anchorLSN and resets the WAL tip preserving the exact (anchorTerm, anchorHash).
func (r *Replica) truncateAppliedSuffix(anchorLSN, anchorTerm, anchorHash uint64) error {
	if anchorLSN > 0 && (anchorTerm == 0 || anchorHash == 0) {
		return fmt.Errorf("%w: invalid truncation anchor (%d, %d, 0x%x)", ErrNeedCatchup, anchorLSN, anchorTerm, anchorHash)
	}
	if r.cfg.WALCoord != nil && r.cfg.WALCoord.WAL() != nil {
		if ckpt := r.cfg.WALCoord.WAL().Checkpoint(r.shardID); ckpt > anchorLSN+1 {
			return fmt.Errorf("%w: truncation anchor lsn %d below wal checkpoint %d", ErrNeedCatchup, anchorLSN, ckpt)
		}
	}

	wasFenced := r.store.IsFenced()
	if _, _, _, err := r.store.Fence(); err != nil {
		return err
	}
	if err := r.store.RebuildFromWAL(anchorLSN); err != nil {
		return err
	}
	if err := r.resetWALToWithAnchor(r.stopCtx, anchorLSN, anchorTerm, anchorHash); err != nil {
		return err
	}
	if !wasFenced {
		r.store.Unfence(anchorTerm)
	} else {
		r.store.SetTerm(anchorTerm)
	}
	return nil
}

func (r *Replica) resetWALToWithAnchor(ctx context.Context, targetLSN, targetTerm, targetHash uint64) error {
	if r.cfg.WALCoord == nil || r.cfg.WALCoord.WAL() == nil {
		return nil
	}
	w := r.cfg.WALCoord.WAL()
	st, _ := w.ShardState(r.shardID)
	if st.DurableLSN <= targetLSN && (targetLSN == 0 || (st.LastTerm == targetTerm && st.PrefixHash == targetHash)) {
		return nil
	}
	if targetLSN > 0 {
		if targetTerm == 0 || targetHash == 0 {
			return fmt.Errorf("%w: missing anchor metadata for wal reset to lsn %d", ErrNeedCatchup, targetLSN)
		}
		// Persist all committed state up to targetLSN into durable cold/aux or
		// idem.snap before AppendShardReset advances WAL.shardResetPos.
		if r.eng != nil {
			if err := r.eng.FlushDirtyForSnapshot(ctx, targetLSN, 0); err != nil && !errors.Is(err, engine.ErrColdNotConfigured) {
				return fmt.Errorf("cluster: flush dirty state before wal reset to lsn %d: %w", targetLSN, err)
			}
		} else if r.idem != nil {
			if err := r.idem.ReclaimWAL(); err != nil {
				return fmt.Errorf("cluster: snapshot idem store before wal reset to lsn %d: %w", targetLSN, err)
			}
		}
	}
	if err := w.AppendShardReset(r.shardID, targetTerm, targetLSN, targetHash); err != nil {
		return fmt.Errorf("cluster: reset wal to lsn %d: %w", targetLSN, err)
	}
	var ckpt uint64
	if targetLSN > 0 {
		ckpt = targetLSN + 1
	}
	r.cfg.WALCoord.ResetShardCheckpoint(r.shardID, ckpt)
	return nil
}

// RecoverFromDeposition safely recovers a deposed primary without ever rolling
// back mutations in place: it rebuilds in-memory state from durable WAL up to
// committedLSN (discarding any uncommitted tail above committedLSN), resets the
// WAL to committedLSN, and falls back to full 3-phase catchup from primaryAddr
// whenever local rollback is unavailable or the node is no longer in InSync.
func (r *Replica) RecoverFromDeposition(
	ctx context.Context,
	primaryAddr string,
	catchupFS sys.FileStore,
) error {
	depCtx, depCancel := context.WithCancel(ctx)
	depDone := make(chan struct{})

	r.mu.Lock()
	if r.mode != ModeDeposed || r.promoting || r.depRecoverDone != nil {
		r.mu.Unlock()
		depCancel()
		close(depDone)
		return nil
	}
	depTerm := r.term
	r.depRecoverCancel = depCancel
	r.depRecoverDone = depDone
	r.open.Store(false)
	r.mu.Unlock()

	defer func() {
		depCancel()
		r.mu.Lock()
		if r.depRecoverDone == depDone {
			r.depRecoverCancel = nil
			r.depRecoverDone = nil
		}
		r.mu.Unlock()
		close(depDone)
	}()

	stillDeposed := func() bool {
		r.mu.Lock()
		ok := r.mode == ModeDeposed && r.term == depTerm && !r.promoting
		r.mu.Unlock()
		return ok && depCtx.Err() == nil
	}

	committedLSN := r.store.CommittedLSN()

	if !stillDeposed() {
		return ErrTermStale
	}
	if _, _, _, err := r.store.Fence(); err != nil {
		return fmt.Errorf("cluster: fence during deposition recovery: %w", err)
	}
	r.stopActiveReplicator()
	r.abortAllCatchupSessions(ErrCatchupAborted)

	fallbackCatchup := func(cause error) error {
		if !stillDeposed() {
			return ErrTermStale
		}
		r.follower.SetNeedsCatchup(true)
		if primaryAddr != "" {
			fs := catchupFS
			if fs == nil && r.cfg.CatchupFSFactory != nil {
				var err error
				fs, err = r.cfg.CatchupFSFactory()
				if err != nil {
					return fmt.Errorf("cluster: create catchup fs: %w", err)
				}
			}
			if fs != nil {
				return r.RunFullCatchup(depCtx, primaryAddr, fs)
			}
		}
		return cause
	}

	if !stillDeposed() {
		return ErrTermStale
	}
	if err := r.store.RebuildFromWAL(committedLSN); err != nil {
		return fallbackCatchup(fmt.Errorf("cluster: rebuild from wal at lsn %d: %w", committedLSN, err))
	}
	if !stillDeposed() {
		return ErrTermStale
	}
	if err := r.resetWALTo(depCtx, committedLSN); err != nil {
		return fallbackCatchup(err)
	}

	// Keep commit tracking enabled on Replica-managed followers so WAL
	// reclamation never writes unreplicated RecCheckpoint records into WAL.
	if r.eng != nil {
		r.eng.EnableCommitTracking(true)
	}
	if r.idem != nil {
		r.idem.EnableCommitTracking(true)
	}

	r.follower.SyncFromStore()
	r.mu.Lock()
	if r.mode != ModeDeposed || r.term != depTerm || r.promoting || depCtx.Err() != nil {
		r.mu.Unlock()
		return ErrTermStale
	}
	r.mode = ModeFollower
	inSync := slices.Contains(r.inSync, r.nodeID)
	r.mu.Unlock()

	walTerm, _, _ := r.durableWALState()
	r.store.Unfence(walTerm)

	if !inSync && primaryAddr != "" {
		fs := catchupFS
		if fs == nil && r.cfg.CatchupFSFactory != nil {
			var err error
			fs, err = r.cfg.CatchupFSFactory()
			if err != nil {
				return fmt.Errorf("cluster: create catchup fs: %w", err)
			}
		}
		if fs != nil {
			return r.RunCatchup(depCtx, primaryAddr, fs)
		}
	}
	return nil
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
	r.mu.Lock()
	mode := r.mode
	curTerm := r.term
	curEpoch := r.epoch
	rep := r.replicator
	r.mu.Unlock()
	if mode != ModePrimary || !r.open.Load() || r.store.IsFenced() {
		return ErrNotPrimary
	}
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
	return err
}

func (r *Replica) handlePeerNeedCatchup(peerID string, ack ReplAckMsg) {
	if r.cfg.OnPeerNeedCatchup != nil {
		r.cfg.OnPeerNeedCatchup(peerID, ack)
	}
}

func (r *Replica) handleSlowFollower(peerID string, isHardTimeout bool, p99US uint64) {
	if r.cfg.OnSlowFollower != nil {
		r.cfg.OnSlowFollower(peerID, isHardTimeout, p99US)
	}
	if r.cfg.ProposeFunc == nil && r.cfg.Coordinator == nil {
		return
	}
	r.mu.Lock()
	if r.mode == ModeStopped {
		r.mu.Unlock()
		return
	}
	r.bgWG.Add(1)
	r.mu.Unlock()
	go func() {
		defer r.bgWG.Done()
		ctx, cancel := withClockTimeout(r.stopCtx, r.cfg.Clock, 2*time.Second)
		defer cancel()
		r.mu.Lock()
		mode := r.mode
		promoting := r.promoting
		curTerm := r.term
		curEpoch := r.epoch
		rep := r.replicator
		r.mu.Unlock()
		if mode == ModePrimary {
			if r.cfg.Coordinator != nil && !r.lease.Valid(r.cfg.Clock.MonoNow()) {
				return
			}
		} else if mode != ModeInit || !promoting {
			return
		}
		if rep != nil && !rep.CanShrinkPeer(peerID) {
			return
		}
		localLeaderCtrl := r.cfg.Controller != nil && (r.cfg.Coordinator == nil || r.cfg.Coordinator.IsLeader())
		if !isHardTimeout {
			if mode != ModePrimary {
				return
			}
			if localLeaderCtrl {
				// Latency-triggered shrinks are gated by the RF=1 circuit breaker.
				_ = r.cfg.Controller.ProposeLatencyShrink(ctx, r.shardID, peerID, r.nodeID, r.cfg.BootID, curTerm, curEpoch)
			}
			return
		}
		if localLeaderCtrl {
			// Route hard AckTimeout shrinks through the active leader controller so
			// live peers experiencing a cross-AZ brownout remain gated by the RF=1
			// circuit breaker while genuinely dead peers still shrink immediately.
			// On non-leader voter nodes, fall through to r.propose to forward to the
			// active coordinator leader instead of hitting an empty standby controller.
			_ = r.cfg.Controller.ProposeTimeoutShrink(ctx, r.shardID, peerID, r.nodeID, r.cfg.BootID, curTerm, curEpoch)
			return
		}
		var t *Table
		if r.cfg.Coordinator != nil {
			t = r.cfg.Coordinator.Table()
		}
		if t == nil {
			r.mu.Lock()
			t = r.table
			r.mu.Unlock()
		}
		if t == nil {
			return
		}
		shard, ok := t.Shard(r.shardID)
		if !ok || shard.Term != curTerm || shard.Primary != r.nodeID || len(shard.InSync) <= 1 || !slices.Contains(shard.InSync, peerID) || shard.Primary == peerID {
			return
		}
		_, _ = r.propose(ctx, Command{
			Type:           CmdShrinkInSync,
			ShardID:        r.shardID,
			ExpectedEpoch:  shard.Epoch,
			ExpectedTerm:   curTerm,
			ProposerNodeID: r.nodeID,
			ProposerBootID: r.cfg.BootID,
			NodeID:         peerID,
		})
	}()
}

func (r *Replica) handleExpandingReady(expectedTerm uint64, peerID string, peerBootID string, _ uint64) bool {
	if r.cfg.ProposeFunc == nil && r.cfg.Coordinator == nil {
		return false
	}
	if peerBootID == "" {
		return false
	}
	if r.cfg.Controller != nil && (r.cfg.Coordinator == nil || r.cfg.Coordinator.IsLeader()) && !r.cfg.Controller.CanExpandInSync(peerID, r.shardID, r.cfg.Clock.MonoNow()) {
		return false
	}
	r.mu.Lock()
	mode := r.mode
	curTerm := r.term
	rep := r.replicator
	if mode != ModePrimary || curTerm != expectedTerm || rep == nil {
		r.mu.Unlock()
		return false
	}
	r.bgWG.Add(1)
	r.mu.Unlock()
	go func() {
		defer r.bgWG.Done()
		currentTable := func() *Table {
			if r.cfg.Coordinator != nil {
				if curTbl := r.cfg.Coordinator.Table(); curTbl != nil {
					return curTbl
				}
			}
			r.mu.Lock()
			curTbl := r.table
			r.mu.Unlock()
			return curTbl
		}
		t := currentTable()
		if t == nil {
			return
		}
		shard, ok := t.Shard(r.shardID)
		if !ok || shard.Term != expectedTerm || shard.Primary != r.nodeID || !slices.Contains(shard.Replicas, peerID) {
			rep.ClearExpandProposed(peerID)
			return
		}
		if slices.Contains(shard.InSync, peerID) {
			// Peer is already in InSync in the committed table; update the
			// replicator immediately instead of clearing expandProposed so no
			// write can commit without this peer before ApplyTable arrives.
			rep.UpdateMembers(shard.Epoch, shard.Term, shard.Replicas, shard.InSync)
			return
		}
		attemptEpoch := shard.Epoch
		rep.SetExpandProposedEpoch(peerID, attemptEpoch)

		// Only pre-commit validation errors that cannot have committed this
		// CmdExpandInSync are definitively safe to treat as rejected without
		// consulting a fresh committed Table. ErrNotLeader, ErrEpochMismatch,
		// leadership loss, and deadline/context errors are ambiguous: the
		// proposal may have committed on Raft before the error was returned.
		isDefinitiveReject := func(err error) bool {
			return errors.Is(err, ErrTermStale) ||
				errors.Is(err, ErrNotPrimary) ||
				errors.Is(err, ErrInvalidCommand) ||
				errors.Is(err, ErrShardNotFound) ||
				errors.Is(err, ErrNodeNotFound)
		}

		// freshTable returns the coordinator's latest committed Table when
		// available, falling back to r.table only when running without a
		// Coordinator (unit tests with ProposeFunc only).
		freshTable := func() *Table {
			if r.cfg.Coordinator != nil {
				return r.cfg.Coordinator.Table()
			}
			r.mu.Lock()
			curTbl := r.table
			r.mu.Unlock()
			return curTbl
		}

		for {
			ctx, cancel := withClockTimeout(r.stopCtx, r.cfg.Clock, 2*time.Second)
			updatedTbl, err := r.propose(ctx, Command{
				Type:            CmdExpandInSync,
				ShardID:         r.shardID,
				ExpectedEpoch:   attemptEpoch,
				ExpectedTerm:    expectedTerm,
				ProposerNodeID:  r.nodeID,
				ProposerBootID:  r.cfg.BootID,
				CandidateBootID: peerBootID,
				NodeID:          peerID,
			})
			cancel()

			if err == nil {
				if updatedTbl != nil {
					if updatedShard, has := updatedTbl.Shard(r.shardID); has && updatedShard.Term == expectedTerm && updatedShard.Primary == r.nodeID {
						rep.UpdateMembers(updatedShard.Epoch, updatedShard.Term, updatedShard.Replicas, updatedShard.InSync)
					}
				}
				return
			}
			if errors.Is(err, ErrAlreadyExists) {
				if curTbl := freshTable(); curTbl != nil {
					if curShard, has := curTbl.Shard(r.shardID); has && curShard.Term == expectedTerm && curShard.Primary == r.nodeID {
						rep.UpdateMembers(curShard.Epoch, curShard.Term, curShard.Replicas, curShard.InSync)
					}
				}
				return
			}

			// Never release the expand commit hold on ErrNotLeader,
			// ErrEpochMismatch, leadership loss, or context/timeout errors
			// unless a fresh committed Table proves the shard's Epoch moved
			// strictly past attemptEpoch (or peerID left Replicas) with peerID
			// NOT in InSync. Otherwise leave the hold active until ApplyTable
			// or a retry resolves the outcome.
			definitiveReject := isDefinitiveReject(err)
			if curTbl := freshTable(); curTbl != nil {
				if curShard, has := curTbl.Shard(r.shardID); has {
					if curShard.Term != expectedTerm || curShard.Primary != r.nodeID {
						return
					}
					if slices.Contains(curShard.InSync, peerID) {
						rep.UpdateMembers(curShard.Epoch, curShard.Term, curShard.Replicas, curShard.InSync)
						return
					}
					if !slices.Contains(curShard.Replicas, peerID) || curShard.Epoch > attemptEpoch {
						definitiveReject = true
					}
				}
			}
			if definitiveReject {
				rep.ClearExpandProposed(peerID)
				return
			}

			r.mu.Lock()
			stillPrimary := r.mode == ModePrimary && r.term == expectedTerm && r.replicator == rep
			r.mu.Unlock()
			if !stillPrimary {
				return
			}

			sleepCtx, cancelSleep := context.WithCancel(r.stopCtx)
			go func() {
				select {
				case <-rep.stopCh:
					cancelSleep()
				case <-sleepCtx.Done():
				}
			}()
			sleepErr := sleepClock(sleepCtx, r.cfg.Clock, 100*time.Millisecond)
			cancelSleep()
			if sleepErr != nil {
				return
			}

			r.mu.Lock()
			stillPrimary = r.mode == ModePrimary && r.term == expectedTerm && r.replicator == rep
			r.mu.Unlock()
			if !stillPrimary {
				return
			}
			if curTbl := freshTable(); curTbl != nil {
				if curShard, has := curTbl.Shard(r.shardID); has {
					if curShard.Term != expectedTerm || curShard.Primary != r.nodeID {
						return
					}
					if slices.Contains(curShard.InSync, peerID) {
						rep.UpdateMembers(curShard.Epoch, curShard.Term, curShard.Replicas, curShard.InSync)
						return
					}
					if !slices.Contains(curShard.Replicas, peerID) || curShard.Epoch > attemptEpoch {
						rep.ClearExpandProposed(peerID)
						return
					}
				}
			}
		}
	}()
	return true
}

func (r *Replica) spawnRecentTombstoneReemit() {
	since := r.cfg.Clock.Now().Add(-r.cfg.TombstoneRescanWindow)
	infos := r.eng.ScanRecentDeletedTombstones(since)
	if len(infos) == 0 {
		return
	}

	r.bgWG.Add(1)
	go func() {
		defer r.bgWG.Done()
		for _, info := range infos {
			if r.stopCtx.Err() != nil || r.Mode() != ModePrimary {
				return
			}
			if info.IdemKey == "" && len(info.PrevIdemKeys) == 0 {
				continue
			}
			if r.cfg.OnReemitIdemTombstone != nil {
				itemCtx, cancel := withClockTimeout(r.stopCtx, r.cfg.Clock, 2*time.Second)
				r.cfg.OnReemitIdemTombstone(itemCtx, info)
				cancel()
				continue
			}
			keys := make([]string, 0, 1+len(info.PrevIdemKeys))
			if info.IdemKey != "" {
				keys = append(keys, info.IdemKey)
			}
			keys = append(keys, info.PrevIdemKeys...)
			for _, k := range keys {
				if r.stopCtx.Err() != nil || r.Mode() != ModePrimary {
					return
				}
				if k == "" {
					continue
				}
				itemCtx, cancel := withClockTimeout(r.stopCtx, r.cfg.Clock, 2*time.Second)
				item := info
				item.IdemKey = k
				r.sendIdemTombstoneRPC(itemCtx, item)
				cancel()
			}
		}
	}()
}

func (r *Replica) sendIdemTombstoneRPC(ctx context.Context, info engine.DeletedTombstoneInfo) {
	if r.cfg.Transport == nil {
		return
	}
	r.mu.Lock()
	tbl := r.table
	r.mu.Unlock()
	if tbl == nil {
		return
	}
	acctStr := info.AccountID.String()
	idemRow, ok := tbl.RouteIdem(acctStr, info.IdemKey)
	if !ok || idemRow.Primary == "" {
		return
	}
	addr := r.resolveNodeAddr(idemRow.Primary)
	payload := EncodeIdemTombstoneReq(IdemTombstoneReqMsg{
		ShardID:       idemRow.ShardID,
		AccountID:     acctStr,
		IdemKey:       info.IdemKey,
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
	r.mu.Lock()
	tbl := r.table
	r.mu.Unlock()
	if tbl != nil {
		if n, ok := tbl.Node(nodeID); ok && n.Addr != "" {
			return n.Addr
		}
	}
	return nodeID
}

// BuildReport constructs a ShardReport reflecting this replica's live WAL
// watermarks, role, openness, term barrier durability, and follower latencies.
func (r *Replica) BuildReport() ShardReport {
	r.mu.Lock()
	epoch := r.epoch
	term := r.term
	mode := r.mode
	barrierDurable := r.termBarrierDurable
	rep := r.replicator
	r.mu.Unlock()

	walTerm, durableLSN, stagedLSN, prefixHash := r.store.WALState()
	committedLSN := r.store.CommittedLSN()

	lastTerm := walTerm
	var appliedLSN uint64
	if mode == ModePrimary {
		appliedLSN = max(durableLSN, stagedLSN)
	} else {
		fLastTerm, _, fApplied, _ := r.follower.State()
		if fLastTerm > lastTerm {
			lastTerm = fLastTerm
		}
		appliedLSN = r.store.AppliedLSN()
		if r.NeedsCatchup() && fApplied < appliedLSN {
			appliedLSN = fApplied
		}
	}

	var followerP99 map[string]uint64
	if rep != nil {
		followerP99 = rep.FollowerAckP99US()
		if repCommitted := rep.CommittedLSN(); repCommitted > committedLSN {
			committedLSN = repCommitted
		}
	}

	var localApplyP99US, diskReadP99US uint64
	var queueDepth uint32
	if r.eng != nil {
		tel := r.eng.Telemetry()
		localApplyP99US = tel.LocalApplyP99US
		diskReadP99US = tel.DiskReadP99US
		queueDepth = tel.QueueDepth
	}
	if mode != ModePrimary {
		if fApply := r.follower.ApplyP99US(); fApply > localApplyP99US {
			localApplyP99US = fApply
		}
	}

	return ShardReport{
		ShardID:            r.shardID,
		Epoch:              epoch,
		Term:               term,
		LastTerm:           lastTerm,
		DurableLSN:         durableLSN,
		AppliedLSN:         appliedLSN,
		CommittedLSN:       committedLSN,
		PrefixHash:         prefixHash,
		Role:               mode.String(),
		Open:               r.open.Load(),
		TermBarrierDurable: barrierDurable,
		NeedsCatchup:       r.NeedsCatchup(),
		LocalApplyP99US:    localApplyP99US,
		DiskReadP99US:      diskReadP99US,
		QueueDepth:         queueDepth,
		FollowerAckP99US:   followerP99,
	}
}

// HandleRPC dispatches an inbound replication, catchup, transfer, or
// idempotency tombstone wire frame for this shard.
func (r *Replica) HandleRPC(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
	switch msgID {
	case MsgReplBatch:
		req, err := DecodeReplBatch(payload)
		if err != nil {
			return 0, nil, err
		}
		r.mu.Lock()
		mode := r.mode
		promoting := r.promoting
		catchupStarting := r.catchupStarting
		catchupDoneWait := r.catchupDoneWaitCh
		curTerm := r.term
		curEpoch := r.epoch
		if req.Term > curTerm && (mode == ModePrimary || promoting) {
			// A higher-term primary is actively replicating; immediately cancel
			// any in-flight promotion, revoke the lease, fence, and depose.
			r.open.Store(false)
			r.lease.Revoke()
			if r.promoteCancel != nil {
				r.promoteCancel()
			}
			promoteDone := r.promoteDoneCh
			if mode != ModeStopped {
				r.mode = ModeDeposed
			}
			r.term = req.Term
			curTerm = r.term
			curEpoch = r.epoch
			r.mu.Unlock()

			if promoteDone != nil {
				<-promoteDone
			}
			_, _, _, _ = r.store.Fence()
			r.stopActiveReplicator()
			r.abortAllCatchupSessions(ErrCatchupAborted)
			return MsgReplAck, EncodeReplAck(ReplAckMsg{
				ShardID:     r.shardID,
				Epoch:       curEpoch,
				Term:        curTerm,
				OK:          false,
				NeedCatchup: true,
				LastTerm:    curTerm,
				ErrMsg:      "stale primary deposed by higher term batch",
			}), nil
		}
		r.mu.Unlock()
		if mode == ModeCatchup && catchupDoneWait != nil {
			// A CatchupDoneReq is in flight on this follower; wait for its
			// transition to ModeFollower (or failure) so the primary's first
			// post-catchup probe does not race the mode switch.
			select {
			case <-catchupDoneWait:
				r.mu.Lock()
				mode = r.mode
				promoting = r.promoting
				catchupStarting = r.catchupStarting
				curTerm = r.term
				curEpoch = r.epoch
				r.mu.Unlock()
			case <-ctx.Done():
			case <-r.stopCtx.Done():
			}
		}
		if promoting {
			return MsgReplAck, EncodeReplAck(ReplAckMsg{
				ShardID:  r.shardID,
				Epoch:    curEpoch,
				Term:     curTerm,
				OK:       false,
				LastTerm: curTerm,
				ErrMsg:   "replica promotion in progress",
			}), nil
		}
		if catchupStarting {
			return MsgReplAck, EncodeReplAck(ReplAckMsg{
				ShardID: r.shardID,
				Epoch:   curEpoch,
				Term:    curTerm,
				OK:      false,
				ErrMsg:  "replica catchup in progress",
			}), nil
		}
		switch mode {
		case ModeCatchup, ModeStopped:
			return MsgReplAck, EncodeReplAck(ReplAckMsg{
				ShardID: r.shardID,
				Epoch:   curEpoch,
				Term:    curTerm,
				OK:      false,
				ErrMsg:  fmt.Sprintf("replica in mode %s", mode),
			}), nil
		case ModeDeposed:
			return MsgReplAck, EncodeReplAck(ReplAckMsg{
				ShardID:     r.shardID,
				Epoch:       curEpoch,
				Term:        curTerm,
				OK:          false,
				NeedCatchup: true,
				ErrMsg:      "replica deposed",
			}), nil
		case ModePrimary:
			return MsgReplAck, EncodeReplAck(ReplAckMsg{
				ShardID:  r.shardID,
				Epoch:    curEpoch,
				Term:     curTerm,
				OK:       false,
				LastTerm: curTerm,
				ErrMsg:   "replica is active primary",
			}), nil
		}
		ack := r.follower.HandleBatch(req)
		ack.BootID = r.cfg.BootID
		return MsgReplAck, EncodeReplAck(ack), nil

	case MsgCatchupStartReq:
		req, err := DecodeCatchupStartReq(payload)
		if err != nil {
			return 0, nil, err
		}
		resp := r.HandleCatchupStart(ctx, req)
		return MsgCatchupStartResp, EncodeCatchupStartResp(resp), nil

	case MsgCatchupLiveBatch:
		req, err := DecodeCatchupLiveBatch(payload)
		if err != nil {
			return 0, nil, err
		}
		ack := r.HandleCatchupLiveBatch(req)
		return MsgCatchupLiveAck, EncodeCatchupLiveAck(ack), nil

	case MsgCatchupBlockChunkReq:
		req, err := DecodeCatchupChunkReq(payload)
		if err != nil {
			return 0, nil, err
		}
		resp := r.HandleCatchupBlockChunk(req)
		return MsgCatchupBlockChunkResp, EncodeCatchupChunkResp(resp), nil

	case MsgCatchupAuxChunkReq:
		req, err := DecodeCatchupChunkReq(payload)
		if err != nil {
			return 0, nil, err
		}
		resp := r.HandleCatchupAuxChunk(req)
		return MsgCatchupAuxChunkResp, EncodeCatchupChunkResp(resp), nil

	case MsgCatchupDoneReq:
		req, err := DecodeCatchupDoneReq(payload)
		if err != nil {
			return 0, nil, err
		}
		resp := r.HandleCatchupDone(req)
		return MsgCatchupDoneResp, EncodeCatchupDoneResp(resp), nil

	case MsgTransferPrepareReq:
		req, err := DecodeTransferPrepareReq(payload)
		if err != nil {
			return 0, nil, err
		}
		if req.Abort {
			abortErr := r.AbortTransfer(ctx, req.ExpectedTerm)
			term, dur, _, ph := r.store.WALState()
			resp := TransferPrepareRespMsg{
				ShardID:      r.shardID,
				OK:           abortErr == nil,
				Term:         term,
				CommittedLSN: dur,
				PrefixHash:   ph,
			}
			if abortErr != nil {
				resp.ErrMsg = abortErr.Error()
			}
			return MsgTransferPrepareResp, EncodeTransferPrepareResp(resp), nil
		}
		prepRes, prepErr := r.PrepareTransfer(ctx, req.ExpectedTerm)
		_, _, _, ph := r.store.WALState()
		resp := TransferPrepareRespMsg{
			ShardID:      r.shardID,
			OK:           prepErr == nil,
			Term:         prepRes.Term,
			Epoch:        prepRes.Epoch,
			BootID:       prepRes.BootID,
			CommittedLSN: prepRes.CommittedLSN,
			PrefixHash:   ph,
		}
		if prepErr != nil {
			resp.ErrMsg = prepErr.Error()
		}
		return MsgTransferPrepareResp, EncodeTransferPrepareResp(resp), nil

	case MsgPrimaryShrinkReq:
		req, err := DecodePrimaryShrinkReq(payload)
		if err != nil {
			return 0, nil, err
		}
		shrinkErr := r.ProposeShrinkMember(ctx, req.TargetNodeID, req.ExpectedTerm, req.ExpectedEpoch)
		resp := PrimaryShrinkRespMsg{
			ShardID: r.shardID,
			OK:      shrinkErr == nil,
			Err:     EncodeWireError(shrinkErr),
		}
		return MsgPrimaryShrinkResp, EncodePrimaryShrinkResp(resp), nil

	case MsgIdemTombstoneReq:
		req, err := DecodeIdemTombstoneReq(payload)
		if err != nil {
			return 0, nil, err
		}
		if r.idem == nil {
			return MsgIdemTombstoneResp, EncodeIdemTombstoneResp(IdemTombstoneRespMsg{
				ShardID: r.shardID,
				OK:      false,
				ErrMsg:  "not an idempotency shard",
			}), nil
		}
		if err := r.CheckPrimaryWrite(); err != nil {
			return MsgIdemTombstoneResp, EncodeIdemTombstoneResp(IdemTombstoneRespMsg{
				ShardID: r.shardID,
				OK:      false,
				ErrMsg:  err.Error(),
			}), nil
		}
		tombErr := r.idem.TombstoneWithRunID(ctx, req.AccountID, req.IdemKey, req.RunID, req.OrigExpiresMS)
		resp := IdemTombstoneRespMsg{
			ShardID: r.shardID,
			OK:      tombErr == nil,
		}
		if tombErr != nil {
			resp.ErrMsg = tombErr.Error()
		}
		return MsgIdemTombstoneResp, EncodeIdemTombstoneResp(resp), nil

	default:
		return 0, nil, fmt.Errorf("%w: unsupported msgID %d", ErrInvalidMessage, msgID)
	}
}

// Stop halts replication, cancels any active catchup sessions, fences the
// store, and transitions the replica to ModeStopped.
func (r *Replica) Stop() {
	r.open.Store(false)
	r.lease.Revoke()
	if r.stopCancel != nil {
		r.stopCancel()
	}

	r.mu.Lock()
	r.mode = ModeStopped
	if r.promoteCancel != nil {
		r.promoteCancel()
	}
	promoteDone := r.promoteDoneCh
	if r.followerCatchupCancel != nil {
		r.followerCatchupCancel()
	}
	catchupDone := r.followerCatchupDone
	if r.depRecoverCancel != nil {
		r.depRecoverCancel()
	}
	depDone := r.depRecoverDone
	r.mu.Unlock()

	if promoteDone != nil {
		<-promoteDone
	}
	if catchupDone != nil {
		<-catchupDone
	}
	if depDone != nil {
		<-depDone
	}

	_, _, _, _ = r.store.Fence()
	r.stopActiveReplicator()
	r.abortAllCatchupSessions(ErrReplicaClosed)
	r.bgWG.Wait()
}
