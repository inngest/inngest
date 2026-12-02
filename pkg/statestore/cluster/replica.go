package cluster

import (
	"context"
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
	OnAutoSyncDrainDone func(flushed int, err error)
	OnSlowFollower      func(peerID string, isHardTimeout bool, p99US uint64)
	OnPeerNeedCatchup   func(peerID string, ack ReplAckMsg)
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
		c.CommitLevel = CommitLevelTwo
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
// catchup, monotonic lease enforcement, RF=1 Auto-Sync-WAL fallback, planned
// transfers, and safe deposition recovery.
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

	open               atomic.Bool
	raftLeaderNowMS    atomic.Int64
	nextCatchupSessionID atomic.Uint64

	mu                 sync.Mutex
	mode               ReplicaMode
	table              *Table
	epoch              uint64
	term               uint64
	primaryNode        string
	replicas           []string
	inSync             []string
	termBarrierDurable bool
	plannedTransfer    bool
	plannedTransferLSN uint64
	autoSyncActive     bool
	drainCancel        context.CancelFunc
	drainWG            sync.WaitGroup
	replicator         *Replicator

	catchupMu       sync.Mutex
	catchupSessions map[uint64]*primaryCatchupSession

	catchupRecvMu sync.Mutex
	catchupRecv   *followerCatchupReceiver

	bgWG sync.WaitGroup
}

// NewReplica constructs a Replica around either cfg.Engine (ShardKindRun) or
// cfg.IdemStore (ShardKindIdem).
func NewReplica(cfg ReplicaConfig) (*Replica, error) {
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
		catchupSessions: make(map[uint64]*primaryCatchupSession),
	}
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

// OnReportAck renews the monotonic lease anchored at reqStartMono and updates
// the latest coordinator leader wall-clock timestamp.
func (r *Replica) OnReportAck(reqStartMono time.Duration, leaseTTL time.Duration, raftLeaderNowMS int64) {
	r.lease.RecordRenewal(reqStartMono, leaseTTL)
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
	r.mu.Lock()
	canReopen := r.mode == ModePrimary && r.termBarrierDurable && !r.plannedTransfer
	r.mu.Unlock()
	if canReopen && r.lease.Valid(r.cfg.Clock.MonoNow()) {
		r.open.Store(true)
	}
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
	if !ok || !slices.Contains(shard.Replicas, r.nodeID) {
		r.Stop()
		return nil
	}

	r.mu.Lock()
	if r.mode == ModeStopped {
		r.mu.Unlock()
		return ErrReplicaClosed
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
		if prevMode == ModePrimary && prevTerm == shard.Term && !wasPlannedTransfer {
			// Same primary term: update membership and RF=1 auto-sync state.
			r.mu.Lock()
			rep := r.replicator
			r.mu.Unlock()
			if rep != nil {
				rep.UpdateMembers(shard.Epoch, shard.Term, shard.Replicas, shard.InSync)
			}
			r.reconcileAutoSync(tbl, shard)
			return nil
		}
		return r.promoteToPrimary(ctx, tbl, shard)
	}

	// Case 2: This node is NOT the shard Primary.
	r.clearAutoSync()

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
	r.mu.Unlock()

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
	// Wait out coordinator leadership grace window if needed before promoting.
	if r.cfg.Coordinator != nil {
		graceUntil := r.cfg.Coordinator.LeaderGraceUntil()
		nowMono := r.cfg.Clock.MonoNow()
		if graceUntil > nowMono {
			if err := sleepClock(ctx, r.cfg.Clock, graceUntil-nowMono); err != nil {
				return err
			}
		}
	}

	// Clear any prior RF=1 auto-sync drain before fencing and writing the
	// mandatory RecTermBarrier so term bumps do not block behind drains.
	r.open.Store(false)
	r.clearAutoSync()
	if _, _, _, err := r.store.Fence(); err != nil {
		return fmt.Errorf("cluster: fence before promotion: %w", err)
	}
	r.stopActiveReplicator()
	r.abortAllCatchupSessions(ErrCatchupAborted)

	// Read exact durable WAL state before writing the barrier so we can build
	// the identical RecTermBarrier record for the DRAM replication tail.
	walPrevTerm, walPrevLSN, walPrevHash := r.durableWALState()

	if walPrevTerm < shard.Term {
		barrierLSN, err := r.store.AppendTermBarrier(shard.Term)
		if err != nil {
			return fmt.Errorf("cluster: append term barrier term=%d: %w", shard.Term, err)
		}
		_, afterLSN, afterHash := r.durableWALState()
		if afterLSN == 0 {
			afterLSN = barrierLSN
		}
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
			if r.tail.MaxLSN() != walPrevLSN {
				r.seedTailFromWAL(walPrevTerm, walPrevLSN, walPrevHash)
			}
			r.tail.Append(barrierRec)
		}
	} else {
		if r.tail.MaxLSN() != walPrevLSN {
			r.seedTailFromWAL(walPrevTerm, walPrevLSN, walPrevHash)
		}
	}

	// Propose CmdConfirmTermBarrier ONLY after the RecTermBarrier is durable on
	// local NVMe disk, advancing ShardRow.MinCommittedTerm in the routing table.
	effectiveEpoch := shard.Epoch
	if (r.cfg.ProposeFunc != nil || r.cfg.Coordinator != nil) && shard.MinCommittedTerm < shard.Term {
		updatedTbl, err := r.propose(ctx, Command{
			Type:    CmdConfirmTermBarrier,
			ShardID: r.shardID,
			NodeID:  r.nodeID,
			Term:    shard.Term,
		})
		if err != nil {
			return fmt.Errorf("cluster: confirm term barrier term=%d: %w", shard.Term, err)
		}
		if updatedTbl != nil {
			if row, ok := updatedTbl.Shard(r.shardID); ok {
				shard = row
				effectiveEpoch = row.Epoch
			}
			tbl = updatedTbl
		}
	}

	_, curLSN, _ := r.durableWALState()
	if r.eng != nil {
		r.eng.EnableCommitTracking(true)
	}
	if r.idem != nil {
		r.idem.EnableCommitTracking(true)
	}
	r.store.Unfence(shard.Term)
	r.store.SetCommittedLSN(curLSN)

	rep := NewReplicator(ReplicatorConfig{
		ShardID:                 r.shardID,
		NodeID:                  r.nodeID,
		Epoch:                   effectiveEpoch,
		Term:                    shard.Term,
		BaseLSN:                 curLSN,
		Replicas:                shard.Replicas,
		InSync:                  shard.InSync,
		Clock:                   r.cfg.Clock,
		Transport:               r.cfg.Transport,
		Tail:                    r.tail,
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
		OnExpandingReady:        r.handleExpandingReady,
		OnPeerNeedCatchup:       r.handlePeerNeedCatchup,
	})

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

	r.mu.Lock()
	r.table = tbl
	r.epoch = effectiveEpoch
	r.term = shard.Term
	r.replicas = slices.Clone(shard.Replicas)
	r.inSync = slices.Clone(shard.InSync)
	r.mode = ModePrimary
	r.termBarrierDurable = true
	r.plannedTransfer = false
	r.replicator = rep
	r.mu.Unlock()

	r.open.Store(true)
	r.reconcileAutoSync(tbl, shard)

	// Re-emit recently deleted run idempotency tombstones asynchronously so
	// idempotency shards never miss tombstones lost during a primary failover.
	if r.eng != nil {
		r.spawnRecentTombstoneReemit()
	}

	return nil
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

func (r *Replica) demoteFromPrimary(shard ShardRow, planned bool) {
	r.open.Store(false)
	_, _, _, _ = r.store.Fence()
	r.stopActiveReplicator()
	r.abortAllCatchupSessions(ErrCatchupAborted)

	r.mu.Lock()
	r.term = max(r.term, shard.Term)
	r.plannedTransfer = false
	if planned {
		r.mode = ModeFollower
	} else {
		r.mode = ModeDeposed
	}
	r.mu.Unlock()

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
// in InSync for a zero-RF-dip planned primary handoff. Calling PrepareTransfer
// repeatedly at the same expectedTerm after it has already prepared is
// idempotent so epoch-mismatch retries succeed cleanly.
func (r *Replica) PrepareTransfer(ctx context.Context, expectedTerm uint64) (uint64, error) {
	r.mu.Lock()
	if r.plannedTransfer && r.mode == ModeFollower && (expectedTerm == 0 || r.term == expectedTerm) {
		lsn := r.plannedTransferLSN
		r.mu.Unlock()
		return lsn, nil
	}
	if r.mode != ModePrimary {
		r.mu.Unlock()
		return 0, ErrNotPrimary
	}
	if expectedTerm != 0 && r.term != expectedTerm {
		curTerm := r.term
		r.mu.Unlock()
		return 0, fmt.Errorf("%w: expected term %d, current term %d", ErrTermStale, expectedTerm, curTerm)
	}
	rep := r.replicator
	r.plannedTransfer = true
	r.mu.Unlock()

	// Stop admitting new client operations and fence the local store.
	r.open.Store(false)
	_, fencedLSN, _, err := r.store.Fence()
	if err != nil {
		return 0, err
	}

	// Flush all in-sync followers up to the fenced LSN before stopping the
	// replicator so the target primary has every committed record.
	committedLSN := fencedLSN
	if rep != nil {
		flushedLSN, err := rep.FlushPeers(ctx)
		if err != nil {
			return flushedLSN, err
		}
		if flushedLSN > committedLSN {
			committedLSN = flushedLSN
		}
	}

	r.stopActiveReplicator()
	// FlushPeers confirmed every mutation up to committedLSN is replicated to
	// all in-sync followers, so this clean follower holds no uncommitted DRAM.
	if r.eng != nil {
		r.eng.EnableCommitTracking(false)
	}
	if r.idem != nil {
		r.idem.EnableCommitTracking(false)
	}
	r.abortAllCatchupSessions(ErrCatchupAborted)
	r.clearAutoSync()

	r.mu.Lock()
	r.plannedTransferLSN = committedLSN
	r.mode = ModeFollower
	r.mu.Unlock()

	r.follower.SyncFromStore()
	return committedLSN, nil
}

// HandleFence immediately closes and fences this replica, stopping replication
// and returning the shard's durable (Term, LastLSN, PrefixHash).
func (r *Replica) HandleFence(req FenceReqMsg) FenceRespMsg {
	if req.ShardID != r.shardID {
		return FenceRespMsg{
			ShardID: r.shardID,
			OK:      false,
			ErrMsg:  fmt.Sprintf("wrong shard %d, expected %d", req.ShardID, r.shardID),
		}
	}

	r.open.Store(false)
	r.lease.Revoke()
	r.clearAutoSync()

	term, lastLSN, prefixHash, err := r.store.Fence()
	r.stopActiveReplicator()
	r.abortAllCatchupSessions(ErrCatchupAborted)

	r.mu.Lock()
	if r.mode == ModePrimary {
		r.mode = ModeDeposed
	}
	if req.Term > r.term {
		r.term = req.Term
	}
	r.mu.Unlock()

	if err != nil {
		return FenceRespMsg{
			ShardID:    r.shardID,
			OK:         false,
			Term:       term,
			LastLSN:    lastLSN,
			PrefixHash: prefixHash,
			ErrMsg:     err.Error(),
		}
	}
	return FenceRespMsg{
		ShardID:    r.shardID,
		OK:         true,
		Term:       term,
		LastLSN:    lastLSN,
		PrefixHash: prefixHash,
	}
}

// RecoverFromDeposition safely recovers a deposed primary without ever rolling
// back mutations in place:
//   - When walDelay == 0: rebuilds in-memory state from durable WAL up to
//     committedLSN (discarding any uncommitted tail above committedLSN) and
//     rejoins as ModeFollower.
//   - When walDelay > 0: discards hot DRAM state, reloads durable state clamped
//     strictly to min(durableLSN, committedLSN), and executes 3-phase catchup
//     from primaryAddr (using catchupFS) when primaryAddr is non-empty.
func (r *Replica) RecoverFromDeposition(
	ctx context.Context,
	walDelay time.Duration,
	primaryAddr string,
	catchupFS sys.FileStore,
) error {
	r.open.Store(false)
	r.clearAutoSync()

	// Capture committed and durable watermarks before Fence flushes any staged
	// uncommitted records under T_wal > 0.
	committedLSN := r.store.CommittedLSN()
	_, durableBeforeFence, _, _ := r.store.WALState()

	if _, _, _, err := r.store.Fence(); err != nil {
		return fmt.Errorf("cluster: fence during deposition recovery: %w", err)
	}
	r.stopActiveReplicator()
	r.abortAllCatchupSessions(ErrCatchupAborted)

	resetWALTo := func(targetLSN uint64) error {
		if r.cfg.WALCoord == nil || r.cfg.WALCoord.WAL() == nil {
			return nil
		}
		w := r.cfg.WALCoord.WAL()
		st, _ := w.ShardState(r.shardID)
		if st.DurableLSN <= targetLSN {
			return nil
		}
		var targetTerm, targetHash uint64
		if targetLSN > 0 {
			_ = w.ReplayShardRange(r.shardID, 0, targetLSN, func(rec wal.Record) error {
				if rec.LSN == targetLSN {
					targetTerm = rec.Term
					targetHash = rec.PrefixHash
				}
				return nil
			})
		}
		if err := w.AppendShardReset(r.shardID, targetTerm, targetLSN, targetHash); err != nil {
			return fmt.Errorf("cluster: reset wal to lsn %d: %w", targetLSN, err)
		}
		return nil
	}

	if walDelay == 0 {
		if err := r.store.RebuildFromWAL(committedLSN); err != nil {
			return fmt.Errorf("cluster: rebuild from wal at lsn %d: %w", committedLSN, err)
		}
		if err := resetWALTo(committedLSN); err != nil {
			return err
		}

		r.follower.SyncFromStore()
		r.mu.Lock()
		if r.mode != ModeStopped {
			r.mode = ModeFollower
		}
		r.mu.Unlock()
		return nil
	}

	// Under T_wal > 0, never raise committedLSN or replay staged uncommitted
	// records: rebuild strictly to min(durableBeforeFence, committedLSN), reset
	// the WAL above that boundary, and catch up cleanly from the new primary.
	rebuildLSN := min(durableBeforeFence, committedLSN)
	if err := r.store.RebuildFromWAL(rebuildLSN); err != nil {
		return fmt.Errorf("cluster: reload durable state at lsn %d before catchup: %w", rebuildLSN, err)
	}
	if err := resetWALTo(rebuildLSN); err != nil {
		return err
	}
	r.follower.SyncFromStore()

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
			return r.RunCatchup(ctx, primaryAddr, fs)
		}
	}

	r.mu.Lock()
	if r.mode != ModeStopped {
		r.mode = ModeFollower
	}
	r.mu.Unlock()
	return nil
}

// reconcileAutoSync switches the shard into RF=1 auto-sync WAL mode (with
// node-wide rate-limited drain of buffered hot runs) whenever a multi-RF shard
// drops to a single in-sync replica on the primary, and clears auto-sync once
// >= 2 replicas are back in sync.
func (r *Replica) reconcileAutoSync(tbl *Table, shard ShardRow) {
	if r.cfg.WALCoord == nil {
		return
	}
	wantAutoSync := len(shard.InSync) == 1 && tbl.RF > 1

	r.mu.Lock()
	wasAutoSync := r.autoSyncActive
	if wantAutoSync == wasAutoSync {
		r.mu.Unlock()
		return
	}
	r.autoSyncActive = wantAutoSync
	if !wantAutoSync {
		cancel := r.drainCancel
		r.drainCancel = nil
		r.mu.Unlock()
		r.cfg.WALCoord.SetShardAutoSync(r.shardID, false)
		if cancel != nil {
			cancel()
		}
		return
	}

	// Entering RF=1 Auto-Sync-WAL mode: immediately force synchronous WAL
	// commits for all new writes and spawn a rate-limited background drain for
	// any previously buffered hot runs.
	r.cfg.WALCoord.SetShardAutoSync(r.shardID, true)
	drainCtx, cancel := context.WithCancel(context.Background())
	r.drainCancel = cancel
	if r.eng != nil {
		r.drainWG.Add(1)
		r.mu.Unlock()
		go func() {
			defer r.drainWG.Done()
			flushed, err := r.eng.DrainBufferedHotRuns(drainCtx, r.cfg.WALCoord.DrainLimiter())
			if r.cfg.OnAutoSyncDrainDone != nil {
				r.cfg.OnAutoSyncDrainDone(flushed, err)
			}
		}()
		return
	}
	r.mu.Unlock()
}

func (r *Replica) clearAutoSync() {
	r.mu.Lock()
	was := r.autoSyncActive
	r.autoSyncActive = false
	cancel := r.drainCancel
	r.drainCancel = nil
	r.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if was && r.cfg.WALCoord != nil {
		r.cfg.WALCoord.SetShardAutoSync(r.shardID, false)
	}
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
	r.bgWG.Add(1)
	go func() {
		defer r.bgWG.Done()
		ctx, cancel := withClockTimeout(context.Background(), r.cfg.Clock, 2*time.Second)
		defer cancel()
		if !isHardTimeout && r.cfg.Controller != nil {
			// Latency-triggered shrinks are gated by the RF=1 circuit breaker.
			_ = r.cfg.Controller.ProposeLatencyShrink(ctx, r.shardID, peerID)
			return
		}
		if !isHardTimeout {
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
		if !ok || len(shard.InSync) <= 1 || !slices.Contains(shard.InSync, peerID) || shard.Primary == peerID {
			return
		}
		_, _ = r.propose(ctx, Command{
			Type:          CmdShrinkInSync,
			ShardID:       r.shardID,
			ExpectedEpoch: shard.Epoch,
			NodeID:        peerID,
		})
	}()
}

func (r *Replica) handleExpandingReady(peerID string, _ uint64) bool {
	if r.cfg.ProposeFunc == nil && r.cfg.Coordinator == nil {
		return false
	}
	if r.cfg.Controller != nil && !r.cfg.Controller.CanExpandInSync(peerID, r.shardID, r.cfg.Clock.MonoNow()) {
		return false
	}
	r.bgWG.Add(1)
	go func() {
		defer r.bgWG.Done()
		ctx, cancel := withClockTimeout(context.Background(), r.cfg.Clock, 2*time.Second)
		defer cancel()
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
		if !ok || slices.Contains(shard.InSync, peerID) || !slices.Contains(shard.Replicas, peerID) {
			return
		}
		_, _ = r.propose(ctx, Command{
			Type:          CmdExpandInSync,
			ShardID:       r.shardID,
			ExpectedEpoch: shard.Epoch,
			NodeID:        peerID,
		})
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
			if r.Mode() != ModePrimary {
				return
			}
			if info.IdemKey == "" && len(info.PrevIdemKeys) == 0 {
				continue
			}
			if r.cfg.OnReemitIdemTombstone != nil {
				itemCtx, cancel := withClockTimeout(context.Background(), r.cfg.Clock, 2*time.Second)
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
				if k == "" {
					continue
				}
				itemCtx, cancel := withClockTimeout(context.Background(), r.cfg.Clock, 2*time.Second)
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

	walTerm, durableLSN, _, prefixHash := r.store.WALState()
	committedLSN := r.store.CommittedLSN()

	var followerP99 map[string]uint64
	if rep != nil {
		followerP99 = rep.FollowerAckP99US()
		if repCommitted := rep.CommittedLSN(); repCommitted > committedLSN {
			committedLSN = repCommitted
		}
	}

	return ShardReport{
		ShardID:            r.shardID,
		Epoch:              epoch,
		Term:               term,
		LastTerm:           walTerm,
		DurableLSN:         durableLSN,
		CommittedLSN:       committedLSN,
		PrefixHash:         prefixHash,
		Role:               mode.String(),
		Open:               r.open.Load(),
		TermBarrierDurable: barrierDurable,
		LocalApplyP99US:    r.follower.ApplyP99US(),
		FollowerAckP99US:   followerP99,
	}
}

// HandleRPC dispatches an inbound replication, fencing, catchup, transfer, or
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
		curTerm := r.term
		curEpoch := r.epoch
		r.mu.Unlock()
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
			if req.Term <= curTerm {
				return MsgReplAck, EncodeReplAck(ReplAckMsg{
					ShardID:  r.shardID,
					Epoch:    curEpoch,
					Term:     curTerm,
					OK:       false,
					LastTerm: curTerm,
					ErrMsg:   "replica is active primary",
				}), nil
			}
		}
		ack := r.follower.HandleBatch(req)
		return MsgReplAck, EncodeReplAck(ack), nil

	case MsgFenceReq:
		req, err := DecodeFenceReq(payload)
		if err != nil {
			return 0, nil, err
		}
		resp := r.HandleFence(req)
		return MsgFenceResp, EncodeFenceResp(resp), nil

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
		committedLSN, prepErr := r.PrepareTransfer(ctx, req.ExpectedTerm)
		term, _, _, ph := r.store.WALState()
		resp := TransferPrepareRespMsg{
			ShardID:      r.shardID,
			OK:           prepErr == nil,
			Term:         term,
			CommittedLSN: committedLSN,
			PrefixHash:   ph,
		}
		if prepErr != nil {
			resp.ErrMsg = prepErr.Error()
		}
		return MsgTransferPrepareResp, EncodeTransferPrepareResp(resp), nil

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

// Stop halts replication, cancels any active catchup sessions or auto-sync
// drains, fences the store, and transitions the replica to ModeStopped.
func (r *Replica) Stop() {
	r.open.Store(false)
	r.lease.Revoke()

	r.mu.Lock()
	r.mode = ModeStopped
	r.mu.Unlock()

	r.clearAutoSync()
	_, _, _, _ = r.store.Fence()
	r.stopActiveReplicator()
	r.abortAllCatchupSessions(ErrReplicaClosed)
	r.drainWG.Wait()
	r.bgWG.Wait()
}
