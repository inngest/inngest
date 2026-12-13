package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

const defaultQueueReclaimTimeout = 10 * time.Second

// QueueShardConfig configures a QueueShard adapter over a *queueengine.Shard.
type QueueShardConfig struct {
	ShardID    uint32
	VShard     coldqueue.VShardID
	Clock      sys.Clock
	WALCoord   *wal.NodeWALCoordinator
	WAL        *wal.WAL
	ColdStore  coldqueue.ColdQueueStore
	ColdIndex  queueengine.ColdIndex
	Observer   stqueue.ReadyObserver
	RecordType wal.RecordType
	Term       uint64

	StartFenced      bool
	CommitTracking   bool
	StageOnly        bool
	AutoPersist      bool
	AutoPersistInWAL bool

	// DeferApply enables off-ack-path follower apply via queueengine.Shard's
	// background applier goroutine.
	DeferApply bool
	// OnOverlayPressure is invoked (non-blocking) when overlay usage reaches
	// OverlayPressureBytes or CanAdmitReplicatedBatch rejects a batch.
	OnOverlayPressure    func()
	OverlayPressureBytes int64
	// LeaseTokenPrefix overrides the upper 20-bit ShardID prefix embedded in
	// lease tokens. When 0 and ShardID > 0, defaults to
	// stqueue.LeaseTokenPrefixForShard(ShardID).
	LeaseTokenPrefix uint64

	// Table tuning options forwarded to queueengine.ShardOptions.
	OverlayBytes            int64
	MaxHotDRAMBytes         int64
	ArenaMaxBytes           int64
	// FinalizePoolMaxBytes caps the dedicated 64-byte off-heap finalize slab
	// pool (0 = DefaultFinalizePoolMaxBytes (16 MiB), < 0 = unlimited).
	FinalizePoolMaxBytes    int64
	MaxKHot                 int
	MinKHot                 int
	AllowZeroMinKHot        bool
	L0SlotMaxBytes          int64
	MaxParkTTLMS            int64
	DefaultProvisionalTTLMS          int64
	DefaultLeaseTTLMS                int64
	PoisonOnFree                     bool
	DisableColdRunEviction           bool
	ColdRunEvictBatchSize            int
	ReadyHubMaxEntries               int
	ReadyHubMaxEntriesPerScope       int
	ReadyHubOverflowProbeInterval    uint64
	ReadyHubRotationDispatchInterval uint64
}

type queueLegacyPinKey struct {
	family SnapshotFileFamily
	name   string
}

type queueLegacyPin struct {
	pinID uint64
	files map[queueLegacyPinKey]struct{}
	unpin func()
}

const (
	queueResyncBaseBackoff = 2 * time.Millisecond
	queueResyncMaxBackoff  = 50 * time.Millisecond
)

var errQueueResyncAborted = errors.New("cluster: queue ReadyHub resync aborted")

// QueueShard is a thin cluster adapter over *queueengine.Shard that exposes queue
// shards through the cluster Replica, Follower, WAL reclamation, and 2-family
// file snapshot catchup interfaces without reaching into queueengine.Table locks.
type QueueShard struct {
	shard       *queueengine.Shard
	clock       sys.Clock
	hub         *queueengine.ReadyHub
	claimReplay *queueengine.ClaimWorkReplayCache

	ctx    context.Context
	cancel context.CancelFunc

	// off-actor ReadyHub resync coordination. resyncMu serializes lifecycle
	// updates to resyncGen, resyncClosed, resyncRunning, and hub.SetResyncing /
	// hub.SetPriorityResolver without ever being held while calling into
	// queueengine.Shard, queueengine.Table, or waiting on resyncWG.
	resyncGen     atomic.Uint64
	resyncMu      sync.Mutex
	resyncClosed  bool
	resyncRunning bool
	resyncWake    chan struct{}
	resyncWG      sync.WaitGroup

	// legacyPinMu tracks pins opened via the handle-free PinSnapshot API so
	// ReadSnapshotChunk can route to ReadSnapshotChunkForPin. Never held while
	// calling into queueengine.Shard.
	legacyPinMu sync.Mutex
	legacyPins  []queueLegacyPin
}

var (
	_ followerStore            = (*QueueShard)(nil)
	_ commitTrackedStore       = (*QueueShard)(nil)
	_ contextFlushPendingStore = (*QueueShard)(nil)
	_ healthCheckStore         = (*QueueShard)(nil)
	_ shardStore               = (*QueueShard)(nil)
	_ reclaimableStore            = (*QueueShard)(nil)
	_ contextReclaimableStore     = (*QueueShard)(nil)
	_ stuckFencedEscalatableStore = (*QueueShard)(nil)
	_ FileSnapshotStore           = (*QueueShard)(nil)
	_ SnapshotEngineTagAcceptor = (*QueueShard)(nil)
	_ PinnedSnapshotStore       = (*QueueShard)(nil)
	_ io.Closer                = (*QueueShard)(nil)
)

// OpenQueueShard opens the underlying *queueengine.Shard and wraps it in a
// QueueShard adapter ready to mount on a cluster Replica or Node.
func OpenQueueShard(cfg QueueShardConfig) (*QueueShard, error) {
	clk := cfg.Clock
	if clk == nil {
		clk = sys.NewRealClock()
	}
	vshard := cfg.VShard
	if vshard == 0 {
		vshard = coldqueue.VShardID(cfg.ShardID)
	}

	var hub *queueengine.ReadyHub
	if h, ok := cfg.Observer.(*queueengine.ReadyHub); ok {
		hub = h
	} else {
		hub = queueengine.NewReadyHubWithOptions(queueengine.ReadyHubOptions{
			Clock:                    clk,
			MaxEntries:               cfg.ReadyHubMaxEntries,
			MaxEntriesPerScope:       cfg.ReadyHubMaxEntriesPerScope,
			OverflowProbeInterval:    cfg.ReadyHubOverflowProbeInterval,
			RotationDispatchInterval: cfg.ReadyHubRotationDispatchInterval,
		})
	}
	obs := cfg.Observer
	if obs == nil {
		obs = hub
	}

	ctx, cancel := context.WithCancel(context.Background())
	sh, err := queueengine.OpenShard(ctx, queueengine.ShardOptions{
		ShardID:                 cfg.ShardID,
		VShard:                  vshard,
		WAL:                     cfg.WAL,
		WALCoord:                cfg.WALCoord,
		Cold:                    cfg.ColdStore,
		ColdIndex:               cfg.ColdIndex,
		Clock:                   clk,
		Observer:                obs,
		RecordType:              cfg.RecordType,
		Term:                    cfg.Term,
		StartFenced:             cfg.StartFenced,
		CommitTracking:          cfg.CommitTracking,
		StageOnly:               cfg.StageOnly,
		AutoPersist:             cfg.AutoPersist,
		AutoPersistInWAL:        cfg.AutoPersistInWAL,
		DeferApply:              cfg.DeferApply,
		OnOverlayPressure:       cfg.OnOverlayPressure,
		OverlayPressureBytes:    cfg.OverlayPressureBytes,
		LeaseTokenPrefix:        cfg.LeaseTokenPrefix,
		OverlayBytes:            cfg.OverlayBytes,
		MaxHotDRAMBytes:         cfg.MaxHotDRAMBytes,
		ArenaMaxBytes:           cfg.ArenaMaxBytes,
		FinalizePoolMaxBytes:    cfg.FinalizePoolMaxBytes,
		MaxKHot:                 cfg.MaxKHot,
		MinKHot:                 cfg.MinKHot,
		AllowZeroMinKHot:        cfg.AllowZeroMinKHot,
		L0SlotMaxBytes:          cfg.L0SlotMaxBytes,
		MaxParkTTLMS:            cfg.MaxParkTTLMS,
		DefaultProvisionalTTLMS: cfg.DefaultProvisionalTTLMS,
		DefaultLeaseTTLMS:       cfg.DefaultLeaseTTLMS,
		PoisonOnFree:            cfg.PoisonOnFree,
		DisableColdRunEviction:  cfg.DisableColdRunEviction,
		ColdRunEvictBatchSize:   cfg.ColdRunEvictBatchSize,
	})
	if err != nil {
		cancel()
		hub.Close()
		return nil, mapQueueError(err)
	}
	return &QueueShard{
		shard:       sh,
		clock:       clk,
		hub:         hub,
		claimReplay: queueengine.NewClaimWorkReplayCache(0),
		ctx:         ctx,
		cancel:      cancel,
		resyncWake:  make(chan struct{}, 1),
	}, nil
}

// mapQueueError translates stqueue/coldqueue lifecycle sentinels into the
// cluster/engine sentinels expected by Replica, Follower, and Node while
// preserving the original error chain via %w wrapping.
func mapQueueError(err error) error {
	if err == nil {
		return nil
	}
	mapped := err
	if errors.Is(err, stqueue.ErrFenced) && !errors.Is(mapped, engine.ErrFenced) {
		mapped = fmt.Errorf("%w: %w", engine.ErrFenced, mapped)
	}
	if errors.Is(err, stqueue.ErrClosed) && !errors.Is(mapped, engine.ErrEngineClosed) {
		mapped = fmt.Errorf("%w: %w", engine.ErrEngineClosed, mapped)
	}
	if errors.Is(err, stqueue.ErrSuffixAlreadyApplied) && !errors.Is(mapped, engine.ErrSuffixAlreadyApplied) {
		mapped = fmt.Errorf("%w: %w", engine.ErrSuffixAlreadyApplied, mapped)
	}
	if (errors.Is(err, stqueue.ErrNeedCatchup) || errors.Is(err, coldqueue.ErrNeedsCatchup)) && !errors.Is(mapped, ErrNeedCatchup) {
		mapped = fmt.Errorf("%w: %w", ErrNeedCatchup, mapped)
	}
	if errors.Is(err, stqueue.ErrNotFenced) && !errors.Is(mapped, ErrNotFenced) {
		mapped = fmt.Errorf("%w: %w", ErrNotFenced, mapped)
	}
	// Wrap ErrMutationOutcomeUnknown outermost so post-stage ambiguity always
	// takes precedence over pre-stage fencing in Node.mapFencedError.
	if errors.Is(err, stqueue.ErrMutationOutcomeUnknown) && !errors.Is(mapped, engine.ErrMutationOutcomeUnknown) {
		mapped = fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, mapped)
	}
	return mapped
}

func mapEngineHookError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, engine.ErrMutationOutcomeUnknown) && !errors.Is(err, stqueue.ErrMutationOutcomeUnknown) {
		return fmt.Errorf("%w: %w", stqueue.ErrMutationOutcomeUnknown, err)
	}
	return err
}

type queueRepHookAdapter struct {
	hook engine.ReplicationHook
}

func (a queueRepHookAdapter) OnMutation(ctx context.Context, rec wal.Record) error {
	return mapEngineHookError(a.hook.OnMutation(ctx, rec))
}

type queueLocalSyncRepHookAdapter struct {
	hook engine.LocalSyncReplicationHook
}

func (a queueLocalSyncRepHookAdapter) OnMutation(ctx context.Context, rec wal.Record) error {
	return mapEngineHookError(a.hook.OnMutation(ctx, rec))
}

func (a queueLocalSyncRepHookAdapter) OnMutationWithLocalSync(ctx context.Context, rec wal.Record, waitLocal func() error) error {
	return mapEngineHookError(a.hook.OnMutationWithLocalSync(ctx, rec, waitLocal))
}

var (
	_ queueengine.ReplicationHook          = queueRepHookAdapter{}
	_ queueengine.LocalSyncReplicationHook = queueLocalSyncRepHookAdapter{}
)

// ============================================================================
// QueueShard accessors and Node helpers
// ============================================================================

// ShardID returns this shard's identifier.
func (s *QueueShard) ShardID() uint32 {
	return s.shard.ShardID()
}

// Shard returns the underlying *queueengine.Shard.
func (s *QueueShard) Shard() *queueengine.Shard {
	return s.shard
}

// Table returns the underlying shard's active *queueengine.Table.
func (s *QueueShard) Table() *queueengine.Table {
	return s.shard.Table()
}

// HasMaterializablePendingFinalizes reports without acquiring shard locks
// whether the active Table has pending finalize jobs ready to materialize.
func (s *QueueShard) HasMaterializablePendingFinalizes() bool {
	return s.shard.HasMaterializablePendingFinalizes()
}

// ReadyHub returns the *queueengine.ReadyHub attached to this queue shard.
func (s *QueueShard) ReadyHub() *queueengine.ReadyHub {
	return s.hub
}

// ClaimWorkReplay returns the primary-local (OwnerID, Seq) replay cache used
// to deduplicate retried ClaimWork RPCs.
func (s *QueueShard) ClaimWorkReplay() *queueengine.ClaimWorkReplayCache {
	return s.claimReplay
}

// WithTable runs fn against the shard's active *queueengine.Table while pinning it
// open against concurrent snapshot installs or Close, mapping lifecycle errors
// to cluster/engine sentinels.
func (s *QueueShard) WithTable(fn func(*queueengine.Table) error) error {
	return mapQueueError(s.shard.WithTable(fn))
}

// HasPendingApply reports whether this shard has committed records not yet
// applied to DRAM or a recorded Table apply error awaiting retry.
func (s *QueueShard) HasPendingApply() bool {
	return s.shard.HasPendingApply()
}

// NotifyPersistedCommit pushes any WAL-persisted commit watermark into the
// Table and wakes the per-shard background applier goroutine.
func (s *QueueShard) NotifyPersistedCommit() {
	s.shard.NotifyPersistedCommit()
}

// MaintainCold runs one bounded step of cold storage maintenance using the
// shard's store-side active snapshot pin watermark.
func (s *QueueShard) MaintainCold(ctx context.Context, nowMS int64) (queueengine.ColdMaintStats, error) {
	stats, err := s.shard.MaintainCold(ctx, nowMS, s.shard.MinActiveSnapLSN())
	return stats, mapQueueError(err)
}

// MinActiveSnapLSN returns the lowest non-zero snapshot LSN currently pinned on
// this shard, or 0 if no snapshots are pinned.
func (s *QueueShard) MinActiveSnapLSN() uint64 {
	return s.shard.MinActiveSnapLSN()
}

// FenceCh returns a channel that is closed while the shard is fenced and
// replaced with a fresh open channel on Unfence.
func (s *QueueShard) FenceCh() <-chan struct{} {
	return s.shard.FenceCh()
}

// OverlayBytes returns the overlay memory currently used in bytes.
func (s *QueueShard) OverlayBytes() int64 {
	if tbl := s.shard.Table(); tbl != nil {
		return tbl.OverlayBytes()
	}
	return 0
}

// OverlayBudget returns the configured overlay memory budget in bytes.
func (s *QueueShard) OverlayBudget() int64 {
	if tbl := s.shard.Table(); tbl != nil {
		return tbl.OverlayBudget()
	}
	return 0
}

// FinalizeRearmCount returns the number of times a finalize job F was acked
// while NormalJobs > 0, re-arming F for the next 0 transition.
func (s *QueueShard) FinalizeRearmCount() uint64 {
	if s == nil || s.shard == nil {
		return 0
	}
	if tbl := s.shard.Table(); tbl != nil {
		return tbl.FinalizeRearmCount()
	}
	return 0
}

// ReservedFinalizeBytes returns the user-data arena bytes reserved for armed
// FinalizeOnEmpty runs (0 under the decoupled 64-byte finalize slab pool).
func (s *QueueShard) ReservedFinalizeBytes() int64 {
	if s == nil || s.shard == nil {
		return 0
	}
	if tbl := s.shard.Table(); tbl != nil {
		return tbl.ReservedFinalizeBytes()
	}
	return 0
}

// FinalizePoolAllocatedBytes returns the exact off-heap bytes currently
// allocated in this shard's dedicated 64-byte finalize slab pool.
func (s *QueueShard) FinalizePoolAllocatedBytes() int64 {
	if s == nil || s.shard == nil {
		return 0
	}
	if tbl := s.shard.Table(); tbl != nil {
		return tbl.FinalizePoolAllocatedBytes()
	}
	return 0
}

// PendingFinalizeCount returns the number of finalized runs whose F job is
// staged in the durable DRAM pending-finalize queue awaiting a free pool slot.
func (s *QueueShard) PendingFinalizeCount() int {
	if s == nil || s.shard == nil {
		return 0
	}
	if tbl := s.shard.Table(); tbl != nil {
		return tbl.PendingFinalizeCount()
	}
	return 0
}

// LastApplyError returns the most recent Table apply error, or nil if clear.
func (s *QueueShard) LastApplyError() error {
	if tbl := s.shard.Table(); tbl != nil {
		return mapQueueError(tbl.LastApplyError())
	}
	return nil
}

// PersistedCommitLSN returns the shard's commit watermark durably persisted in
// a synced WAL batch or wal.ckpt.
func (s *QueueShard) PersistedCommitLSN() uint64 {
	return s.shard.PersistedCommittedLSN()
}

// DurableLSN returns the shard's durable WAL LSN.
func (s *QueueShard) DurableLSN() uint64 {
	return s.shard.DurableLSN()
}

// LastCheckpointLSN returns the highest durably published 0x13 checkpoint LSN.
func (s *QueueShard) LastCheckpointLSN() uint64 {
	return s.shard.LastCheckpointLSN()
}

// EffectiveNowMS returns rawNowMS clamped monotonically at or above the active
// Table's highest applied WAL timestamp when available, ensuring leader passes
// and maintenance ticks never regress timestamps after failover onto a lagging
// host clock.
func (s *QueueShard) EffectiveNowMS(rawNowMS int64) int64 {
	if s == nil || s.shard == nil {
		return rawNowMS
	}
	if tbl := s.shard.Table(); tbl != nil {
		if provider, ok := any(tbl).(interface{ LastAppliedNowMS() int64 }); ok {
			if appliedNow := provider.LastAppliedNowMS(); appliedNow > rawNowMS {
				return appliedNow
			}
		}
	}
	return rawNowMS
}

// ============================================================================
// followerStore, commitTrackedStore, contextFlushPendingStore, healthCheckStore
// ============================================================================

// ApplyReplicated durably appends replicated WAL records for this shard and
// advances the commit watermark.
func (s *QueueShard) ApplyReplicated(recs []wal.Record) error {
	return mapQueueError(s.shard.ApplyReplicated(recs))
}

// ApplyReplicatedWithCommit durably appends recs into the local WAL, admits
// queue records into the Table overlay, and advances the commit watermark up
// to min(leaderCommittedLSN, max(walLastLSN, durableLSN)).
func (s *QueueShard) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {
	return mapQueueError(s.shard.ApplyReplicatedWithCommit(recs, leaderCommittedLSN))
}

// FlushPendingReplicated drains all committed overlay records up to
// CommittedLSN into DRAM.
func (s *QueueShard) FlushPendingReplicated() error {
	return mapQueueError(s.shard.FlushPendingReplicated())
}

// FlushPendingReplicatedContext drains committed overlay records into DRAM
// while respecting ctx cancellation.
func (s *QueueShard) FlushPendingReplicatedContext(ctx context.Context) error {
	return mapQueueError(s.shard.FlushPendingReplicatedContext(ctx))
}

// TruncateUnappliedSuffix durably appends a RecShardTruncate at
// (anchorTerm, anchorLSN, anchorHash) and drops uncommitted overlay records
// above anchorLSN.
func (s *QueueShard) TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash uint64) error {
	return mapQueueError(s.shard.TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash))
}

// WALState returns the shard's current (term, durableLSN, stagedLSN,
// prefixHash).
func (s *QueueShard) WALState() (term, durableLSN, stagedLSN, prefixHash uint64) {
	return s.shard.WALState()
}

// AppliedLSN returns the latest WAL LSN applied to the active Table's DRAM.
func (s *QueueShard) AppliedLSN() uint64 {
	return s.shard.AppliedLSN()
}

// CommittedLSN returns the highest committed LSN recorded on this shard.
func (s *QueueShard) CommittedLSN() uint64 {
	return s.shard.CommittedLSN()
}

// SetCommittedLSN monotonically advances the shard's commit watermark.
func (s *QueueShard) SetCommittedLSN(lsn uint64) {
	s.shard.SetCommittedLSN(lsn)
}

// EnableCommitTracking explicitly enables or disables committed-only visibility
// tracking.
func (s *QueueShard) EnableCommitTracking(enabled bool) {
	s.shard.EnableCommitTracking(enabled)
}

// SetReadCommitWaiter installs or clears the waiter invoked when a reader or
// writer waits for an uncommitted overlay record to commit.
func (s *QueueShard) SetReadCommitWaiter(fn engine.ReadCommitWaiter) {
	if fn == nil {
		s.shard.SetReadCommitWaiter(nil)
		return
	}
	s.shard.SetReadCommitWaiter(func(ctx context.Context, lsn uint64) error {
		err := fn(ctx, lsn)
		if err == nil {
			return nil
		}
		if (errors.Is(err, ErrNotPrimary) || errors.Is(err, engine.ErrFenced)) && !errors.Is(err, stqueue.ErrFenced) {
			return fmt.Errorf("%w: %w", stqueue.ErrFenced, err)
		}
		return err
	})
}

// UnhealthyError returns a non-nil error only for fatal WAL, cold store, cold
// index, or checkpoint flush failures (never transient ErrArenaFull).
func (s *QueueShard) UnhealthyError() error {
	return mapQueueError(s.shard.UnhealthyError())
}

// ============================================================================
// shardStore & WAL reclamation
// ============================================================================

func (s *QueueShard) signalResyncWakeLocked() {
	if s.resyncWake == nil {
		return
	}
	select {
	case s.resyncWake <- struct{}{}:
	default:
	}
}

func (s *QueueShard) sleepResyncBackoff(d time.Duration) error {
	if s.ctx.Err() != nil {
		return s.ctx.Err()
	}
	if d <= 0 {
		return nil
	}
	fired := make(chan struct{})
	timer := s.clock.AfterFunc(d, func() {
		close(fired)
	})
	defer timer.Stop()
	select {
	case <-fired:
		return nil
	case <-s.resyncWake:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

// Fence blocks new primary WAL staging, closes FenceCh, wakes commit waiters,
// drains in-flight WAL staging, flushes the WAL, clears ReadyHub resyncing and
// priority resolver, wakes parked ReadyHub waiters, and returns the durable
// (term, lastLSN, prefixHash).
func (s *QueueShard) Fence() (term, lastLSN, prefixHash uint64, err error) {
	s.resyncMu.Lock()
	gen := s.resyncGen.Add(1)
	if s.hub != nil {
		s.hub.SetResyncing(false)
		s.hub.SetPriorityResolver(nil)
	}
	s.signalResyncWakeLocked()
	s.resyncMu.Unlock()

	if s.claimReplay != nil {
		s.claimReplay.Clear()
	}
	term, lastLSN, prefixHash, err = s.shard.Fence()
	if s.claimReplay != nil {
		s.claimReplay.Clear()
	}

	s.resyncMu.Lock()
	if s.hub != nil && (s.resyncGen.Load() == gen || s.shard.IsFenced()) {
		s.hub.SetResyncing(false)
		s.hub.SetPriorityResolver(nil)
		s.hub.WakeAll()
	}
	s.resyncMu.Unlock()
	return term, lastLSN, prefixHash, mapQueueError(err)
}

// Unfence sets the replication term, re-enables primary writes, and starts an
// off-actor atomic ReadyHub resync without blocking the replica actor.
func (s *QueueShard) Unfence(newTerm uint64) {
	s.resyncMu.Lock()
	if s.resyncClosed || s.ctx.Err() != nil {
		if s.hub != nil {
			s.hub.SetResyncing(false)
		}
		s.resyncMu.Unlock()
		return
	}
	// Mark ReadyHub resyncing BEFORE unfencing the shard so no ClaimWork can
	// observe stale ready state, and bump resyncGen AFTER s.shard.Unfence
	// completes (still under resyncMu) so the resync loop can never observe
	// IsFenced() == true for this generation before Unfence has finished.
	if s.hub != nil {
		s.hub.SetResyncing(true)
	}
	if s.claimReplay != nil {
		s.claimReplay.Clear()
	}
	s.shard.Unfence(newTerm)
	s.resyncGen.Add(1)
	if s.hub == nil || s.shard.IsFenced() {
		if s.hub != nil {
			s.hub.SetResyncing(false)
		}
		s.resyncMu.Unlock()
		return
	}
	if !s.resyncRunning {
		s.resyncRunning = true
		s.resyncWG.Add(1)
		go s.runReadyHubResyncLoop()
	}
	s.signalResyncWakeLocked()
	s.resyncMu.Unlock()
}

func (s *QueueShard) runReadyHubResyncLoop() {
	defer s.resyncWG.Done()

	var handledGen uint64
	for {
		s.resyncMu.Lock()
		curGen := s.resyncGen.Load()
		if s.resyncClosed || s.ctx.Err() != nil || curGen == handledGen {
			if s.hub != nil && (s.resyncClosed || s.shard.IsFenced()) {
				s.hub.SetResyncing(false)
			}
			s.resyncRunning = false
			s.resyncMu.Unlock()
			return
		}
		handledGen = curGen
		s.resyncMu.Unlock()

		s.runReadyHubResync(curGen)
	}
}

func (s *QueueShard) runReadyHubResync(gen uint64) {
	backoff := queueResyncBaseBackoff
	attempt := 0
	for {
		if s.ctx.Err() != nil || s.resyncGen.Load() != gen {
			return
		}
		if s.shard.IsFenced() {
			s.resyncMu.Lock()
			if s.hub != nil && s.resyncGen.Load() == gen && s.shard.IsFenced() {
				s.hub.SetResyncing(false)
			}
			s.resyncMu.Unlock()
			return
		}
		if s.shard.UnhealthyError() != nil {
			s.resyncMu.Lock()
			if s.hub != nil && s.resyncGen.Load() == gen {
				s.hub.SetResyncing(false)
			}
			s.resyncMu.Unlock()
			return
		}

		synced := false
		err := s.shard.WithTable(func(tbl *queueengine.Table) error {
			if s.ctx.Err() != nil || s.resyncGen.Load() != gen || s.shard.IsFenced() {
				return errQueueResyncAborted
			}
			if syncErr := tbl.SyncReadyHubErr(s.hub); syncErr != nil {
				return syncErr
			}
			synced = true
			return nil
		})
		if err == nil && synced {
			s.resyncMu.Lock()
			if s.hub != nil {
				if s.resyncGen.Load() == gen && !s.resyncClosed && !s.shard.IsFenced() {
					s.hub.SetResyncing(false)
				} else if s.resyncClosed || s.shard.IsFenced() {
					// Clear any priority resolver rebound if Fence/Close raced
					// concurrently with tbl.SyncReadyHub.
					s.hub.SetPriorityResolver(nil)
					s.hub.SetResyncing(false)
				}
			}
			s.resyncMu.Unlock()
			return
		}
		if errors.Is(err, errQueueResyncAborted) || s.ctx.Err() != nil || s.resyncGen.Load() != gen {
			if s.shard.IsFenced() {
				s.resyncMu.Lock()
				if s.hub != nil && s.resyncGen.Load() == gen && s.shard.IsFenced() {
					s.hub.SetResyncing(false)
				}
				s.resyncMu.Unlock()
			}
			return
		}
		if s.shard.IsFenced() {
			s.resyncMu.Lock()
			if s.hub != nil && s.resyncGen.Load() == gen && s.shard.IsFenced() {
				s.hub.SetResyncing(false)
			}
			s.resyncMu.Unlock()
			return
		}
		if errors.Is(err, stqueue.ErrClosed) || s.shard.UnhealthyError() != nil {
			s.resyncMu.Lock()
			if s.hub != nil && s.resyncGen.Load() == gen {
				s.hub.SetResyncing(false)
			}
			s.resyncMu.Unlock()
			return
		}

		// Keep retrying with capped backoff (2ms -> 50ms) until SyncReadyHub
		// succeeds, the generation changes, the shard fences, closes, or
		// becomes fatally unhealthy. Never clear SetResyncing(false) on a
		// healthy unfenced active generation unless SyncReadyHub succeeded.
		s.shard.NotifyPersistedCommit()
		attempt++
		if attempt <= 8 {
			runtime.Gosched()
			continue
		}
		if sleepErr := s.sleepResyncBackoff(backoff); sleepErr != nil {
			return
		}
		backoff = min(backoff*2, queueResyncMaxBackoff)
	}
}

// UnfenceFollower clears the fenced flag for a follower while keeping primary
// client writes blocked until the next Unfence, cancelling any pending resync,
// clearing the ReadyHub priority resolver, and waking ReadyHub waiters.
func (s *QueueShard) UnfenceFollower(newTerm uint64) {
	s.resyncMu.Lock()
	gen := s.resyncGen.Add(1)
	if s.hub != nil {
		s.hub.SetResyncing(false)
		s.hub.SetPriorityResolver(nil)
	}
	s.signalResyncWakeLocked()
	s.resyncMu.Unlock()

	s.shard.UnfenceFollower(newTerm)
	if s.claimReplay != nil {
		s.claimReplay.Clear()
	}

	s.resyncMu.Lock()
	if s.hub != nil && s.resyncGen.Load() == gen {
		s.hub.SetResyncing(false)
		s.hub.SetPriorityResolver(nil)
		s.hub.WakeAll()
	}
	s.resyncMu.Unlock()
}

// IsFenced reports whether primary writes are currently fenced.
func (s *QueueShard) IsFenced() bool {
	return s.shard.IsFenced()
}

// FlushWAL forces an immediate Fdatasync of any buffered WAL records.
func (s *QueueShard) FlushWAL() error {
	return mapQueueError(s.shard.FlushWAL())
}

// AppendTermBarrier durably appends a RecTermBarrier starting term on this
// shard's WAL stream.
func (s *QueueShard) AppendTermBarrier(term uint64) (uint64, error) {
	lsn, err := s.shard.AppendTermBarrier(term)
	return lsn, mapQueueError(err)
}

// TruncateWAL durably appends a RecShardTruncate at (targetTerm, targetLSN,
// targetHash) and truncates uncommitted overlay records above targetLSN.
func (s *QueueShard) TruncateWAL(targetTerm, targetLSN, targetHash uint64) error {
	return mapQueueError(s.shard.TruncateWALAnchor(targetTerm, targetLSN, targetHash))
}

// SetTerm updates the shard's current replication term.
func (s *QueueShard) SetTerm(term uint64) {
	s.shard.SetTerm(term)
}

// Term returns the shard's current replication term.
func (s *QueueShard) Term() uint64 {
	return s.shard.Term()
}

// SetReplicationHook installs or clears the replication hook invoked after
// staging a primary queue mutation into the WAL.
func (s *QueueShard) SetReplicationHook(hook engine.ReplicationHook) {
	if hook == nil {
		s.shard.SetReplicationHook(nil)
		return
	}
	if lsh, ok := hook.(engine.LocalSyncReplicationHook); ok {
		s.shard.SetReplicationHook(queueLocalSyncRepHookAdapter{hook: lsh})
		return
	}
	s.shard.SetReplicationHook(queueRepHookAdapter{hook: hook})
}

// RebuildFromWAL drops uncommitted overlay records above maxLSN without
// touching committed DRAM or cold storage. Returns ErrNeedCatchup if committed
// or cold state already exceeds maxLSN.
func (s *QueueShard) RebuildFromWAL(maxLSN uint64) error {
	return mapQueueError(s.shard.RebuildFromWAL(maxLSN))
}

// ReclaimWAL flushes cold segments, writes a 0x13 checkpoint, persists the
// committed LSN watermark, and advances the shard's WAL checkpoint with a
// bounded clock timeout.
func (s *QueueShard) ReclaimWAL() error {
	ctx, cancel := withClockTimeout(context.Background(), s.clock, defaultQueueReclaimTimeout)
	defer cancel()
	return s.ReclaimWALContext(ctx)
}

// ReclaimWALContext flushes cold segments, writes a 0x13 checkpoint, persists
// the committed LSN watermark, and advances the shard's WAL checkpoint while
// honoring ctx cancellation.
func (s *QueueShard) ReclaimWALContext(ctx context.Context) error {
	return mapQueueError(s.shard.ReclaimWAL(ctx))
}

// ============================================================================
// FileSnapshotStore & PinnedSnapshotStore
// ============================================================================

func toQueueSnapshotFamily(f SnapshotFileFamily) (queueengine.SnapshotFileFamily, error) {
	switch f {
	case SnapshotFamilyBlock:
		return queueengine.SnapshotFamilyBlock, nil
	case SnapshotFamilyAux:
		return queueengine.SnapshotFamilyAux, nil
	default:
		return 0, fmt.Errorf("cluster: unknown queue snapshot file family %d", f)
	}
}

func fromQueueSnapshotFamily(f queueengine.SnapshotFileFamily) (SnapshotFileFamily, error) {
	switch f {
	case queueengine.SnapshotFamilyBlock:
		return SnapshotFamilyBlock, nil
	case queueengine.SnapshotFamilyAux:
		return SnapshotFamilyAux, nil
	default:
		return 0, fmt.Errorf("cluster: unknown queue snapshot file family %d", f)
	}
}

func fromQueueSnapshotFiles(in []queueengine.SnapshotFile) ([]SnapshotFile, error) {
	out := make([]SnapshotFile, 0, len(in))
	for _, f := range in {
		fam, err := fromQueueSnapshotFamily(f.Family)
		if err != nil {
			return nil, err
		}
		out = append(out, SnapshotFile{
			Family: fam,
			Name:   f.Name,
			Size:   f.Size,
		})
	}
	return out, nil
}

// SnapshotEngineTag returns the snapshot format tag for this queue shard.
func (s *QueueShard) SnapshotEngineTag() string {
	return s.shard.SnapshotEngineTag()
}

// AcceptsSnapshotEngineTag reports whether this queue shard can safely install
// a catchup snapshot advertised with remoteTag.
func (s *QueueShard) AcceptsSnapshotEngineTag(remoteTag string) bool {
	return s.shard.AcceptsSnapshotEngineTag(remoteTag)
}

// NeedsCatchup reports whether local files require a full snapshot catchup
// before serving or participating in primary elections.
func (s *QueueShard) NeedsCatchup() bool {
	return s.shard.NeedsCatchup()
}

// EscalateStuckFenced transitions a fenced QueueShard that is pinning the
// shared WAL into NeedsCatchup so obsolete WAL segments can be reclaimed for
// healthy shards. It durably persists coldqueue.install.inprogress BEFORE
// latching needsCatchup or calling ForgetShard so a crash always reopens in
// NeedsCatchup. It returns (true, nil) only on the actual false -> true
// transition into NeedsCatchup.
func (s *QueueShard) EscalateStuckFenced() (bool, error) {
	escalated, err := s.shard.EscalateStuckFenced()
	return escalated, mapQueueError(err)
}

// FlushForSnapshot ensures every committed record up to snapLSN is persisted
// in wal.ckpt, applied to DRAM, and captured in a durable 0x13 checkpoint.
func (s *QueueShard) FlushForSnapshot(ctx context.Context, snapLSN uint64, maxBytesPerSec int64) error {
	return mapQueueError(s.shard.FlushForSnapshot(ctx, snapLSN, maxBytesPerSec))
}

// PinSnapshotWithHandle pins a committed 2-family snapshot at actualSnapLSN >=
// minSnapLSN and returns an opaque pinID bound to that snapshot.
func (s *QueueShard) PinSnapshotWithHandle(minSnapLSN uint64) (pinID uint64, actualSnapLSN uint64, files []SnapshotFile, unpin func(), err error) {
	pinID, actualSnapLSN, qFiles, unpin, err := s.shard.PinSnapshotWithHandle(minSnapLSN)
	if err != nil {
		return 0, 0, nil, nil, mapQueueError(err)
	}
	files, convErr := fromQueueSnapshotFiles(qFiles)
	if convErr != nil {
		if unpin != nil {
			unpin()
		}
		return 0, 0, nil, nil, convErr
	}
	return pinID, actualSnapLSN, files, unpin, nil
}

// ReadSnapshotChunkForPin reads a chunk from a file belonging to pinID in the
// specified snapshot file family.
func (s *QueueShard) ReadSnapshotChunkForPin(pinID uint64, family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	qFam, err := toQueueSnapshotFamily(family)
	if err != nil {
		return 0, err
	}
	n, err := s.shard.ReadSnapshotChunkForPin(pinID, qFam, name, off, buf)
	return n, mapQueueError(err)
}

// PinSnapshot pins a committed 2-family snapshot using the legacy handle-free
// FileSnapshotStore interface, delegating to PinSnapshotWithHandle and tracking
// the pin handle for ReadSnapshotChunk.
func (s *QueueShard) PinSnapshot(minSnapLSN uint64) (actualSnapLSN uint64, files []SnapshotFile, unpin func(), err error) {
	pinID, actualSnapLSN, files, rawUnpin, err := s.PinSnapshotWithHandle(minSnapLSN)
	if err != nil {
		return 0, nil, nil, err
	}
	fileSet := make(map[queueLegacyPinKey]struct{}, len(files))
	for _, f := range files {
		fileSet[queueLegacyPinKey{family: f.Family, name: f.Name}] = struct{}{}
	}
	var once sync.Once
	unpin = func() {
		once.Do(func() {
			s.legacyPinMu.Lock()
			for i, p := range s.legacyPins {
				if p.pinID == pinID {
					s.legacyPins = append(s.legacyPins[:i], s.legacyPins[i+1:]...)
					break
				}
			}
			s.legacyPinMu.Unlock()
			if rawUnpin != nil {
				rawUnpin()
			}
		})
	}

	s.legacyPinMu.Lock()
	s.legacyPins = append(s.legacyPins, queueLegacyPin{
		pinID: pinID,
		files: fileSet,
		unpin: unpin,
	})
	s.legacyPinMu.Unlock()

	return actualSnapLSN, files, unpin, nil
}

// ReadSnapshotChunk reads a chunk from a file pinned via the legacy PinSnapshot
// interface by looking up the newest active legacy pin containing (family, name).
func (s *QueueShard) ReadSnapshotChunk(family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	key := queueLegacyPinKey{family: family, name: name}
	var (
		pinID uint64
		found bool
	)
	s.legacyPinMu.Lock()
	for i := len(s.legacyPins) - 1; i >= 0; i-- {
		if _, ok := s.legacyPins[i].files[key]; ok {
			pinID = s.legacyPins[i].pinID
			found = true
			break
		}
	}
	s.legacyPinMu.Unlock()
	if !found {
		return 0, fmt.Errorf("cluster: queue snapshot file %q (family %d) is not pinned", name, family)
	}
	return s.ReadSnapshotChunkForPin(pinID, family, name, off, buf)
}

// WipeForInstall fences the shard, persists the durable install marker, marks
// NeedsCatchup, and wipes local cold storage and ColdIndex to prepare for
// snapshot chunk transfer.
func (s *QueueShard) WipeForInstall() error {
	s.resyncMu.Lock()
	gen := s.resyncGen.Add(1)
	if s.hub != nil {
		s.hub.SetResyncing(false)
		s.hub.SetPriorityResolver(nil)
	}
	s.signalResyncWakeLocked()
	s.resyncMu.Unlock()

	if s.claimReplay != nil {
		s.claimReplay.Clear()
	}
	err := s.shard.WipeForInstall()

	s.resyncMu.Lock()
	if s.hub != nil && s.resyncGen.Load() == gen {
		s.hub.SetResyncing(false)
		s.hub.SetPriorityResolver(nil)
	}
	s.resyncMu.Unlock()
	return mapQueueError(err)
}

// WriteSnapshotChunk writes one chunk of a snapshot file in the specified
// family during catchup install.
func (s *QueueShard) WriteSnapshotChunk(family SnapshotFileFamily, name string, off int64, data []byte) error {
	qFam, err := toQueueSnapshotFamily(family)
	if err != nil {
		return err
	}
	return mapQueueError(s.shard.WriteSnapshotChunk(qFam, name, off, data))
}

// FinalizeSnapshotFile durably finalizes one snapshot file in the specified
// family during catchup install.
func (s *QueueShard) FinalizeSnapshotFile(family SnapshotFileFamily, name string) error {
	qFam, err := toQueueSnapshotFamily(family)
	if err != nil {
		return err
	}
	return mapQueueError(s.shard.FinalizeSnapshotFile(qFam, name))
}

// ResetFromSnapshot atomically recovers installed cold + aux snapshot files,
// resets the shard's WAL anchor to (term, snapLSN, prefixHash), restores a
// fresh Table from the installed 0x13 checkpoint, and removes the install
// marker.
func (s *QueueShard) ResetFromSnapshot(term, snapLSN, prefixHash uint64) error {
	s.resyncMu.Lock()
	gen := s.resyncGen.Add(1)
	if s.hub != nil {
		s.hub.SetResyncing(false)
		s.hub.SetPriorityResolver(nil)
	}
	s.signalResyncWakeLocked()
	s.resyncMu.Unlock()

	if s.claimReplay != nil {
		s.claimReplay.Clear()
	}
	err := s.shard.ResetFromSnapshot(s.ctx, term, snapLSN, prefixHash)

	s.resyncMu.Lock()
	if s.hub != nil && s.resyncGen.Load() == gen {
		s.hub.SetResyncing(false)
		s.hub.SetPriorityResolver(nil)
	}
	s.resyncMu.Unlock()
	return mapQueueError(err)
}

// AbortSnapshotInstall aborts an in-progress snapshot install while keeping
// the durable install marker and NeedsCatchup latched.
func (s *QueueShard) AbortSnapshotInstall() {
	_ = s.shard.AbortSnapshotInstall()
}

// Close cancels the shard lifecycle context and closes the underlying
// *queueengine.Shard (closing Table, ColdQueueStore, and ColdIndex, and
// unregistering from WALCoord without closing the shared WAL).
func (s *QueueShard) Close() error {
	s.resyncMu.Lock()
	s.resyncGen.Add(1)
	s.resyncClosed = true
	if s.hub != nil {
		s.hub.SetResyncing(false)
		s.hub.SetPriorityResolver(nil)
	}
	s.signalResyncWakeLocked()
	s.resyncMu.Unlock()

	s.cancel()
	if s.hub != nil {
		s.hub.Close()
	}
	s.resyncWG.Wait()
	if s.hub != nil {
		s.hub.SetPriorityResolver(nil)
	}
	if s.claimReplay != nil {
		s.claimReplay.Clear()
	}

	// Invoke all remaining legacy snapshot unpin callbacks before closing the
	// underlying shard so active snapshot pins are cleanly released.
	s.legacyPinMu.Lock()
	pins := s.legacyPins
	s.legacyPins = nil
	s.legacyPinMu.Unlock()
	for _, p := range pins {
		if p.unpin != nil {
			p.unpin()
		}
	}

	err := s.shard.Close()
	return mapQueueError(err)
}
