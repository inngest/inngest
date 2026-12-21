package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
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
	DirtySet   *shard.DirtySet
	ColdStore  coldqueue.ColdQueueStore
	ColdIndex  queueengine.ColdIndex
	Observer   stqueue.ReadyObserver
	RecordType wal.RecordType
	Term       uint64

	StartFenced      bool
	CommitTracking   bool
	AutoPersist      bool
	AutoPersistInWAL bool

	// DeferApply enables off-ack-path follower apply via shard.Runtime's
	// background applier goroutine.
	DeferApply bool
	// OnOverlayPressure is invoked (non-blocking) when overlay usage reaches
	// OverlayPressureBytes or Staging.Admit rejects a batch.
	OnOverlayPressure    func()
	OverlayPressureBytes int64
	// LeaseTokenPrefix overrides the upper 20-bit ShardID prefix embedded in
	// lease tokens. When 0 and ShardID > 0, defaults to
	// stqueue.LeaseTokenPrefixForShard(ShardID).
	LeaseTokenPrefix uint64

	// Table tuning options forwarded to queueengine.ShardOptions.
	OverlayBytes    int64
	MaxHotDRAMBytes int64
	ArenaMaxBytes   int64
	// FinalizePoolMaxBytes caps the dedicated 64-byte off-heap finalize slab
	// pool (0 = DefaultFinalizePoolMaxBytes (16 MiB), < 0 = unlimited).
	FinalizePoolMaxBytes             int64
	MaxKHot                          int
	MinKHot                          int
	AllowZeroMinKHot                 bool
	L0SlotMaxBytes                   int64
	MaxParkTTLMS                     int64
	DefaultProvisionalTTLMS          int64
	DefaultLeaseTTLMS                int64
	PoisonOnFree                     bool
	DisableColdRunEviction           bool
	ColdRunEvictBatchSize            int
	ReadyHubMaxEntries               int
	ReadyHubMaxEntriesPerScope       int
	ReadyHubMaxEntriesPerL1          int
	ReadyHubOverflowProbeInterval    uint64
	ReadyHubRotationDispatchInterval uint64
	// ReadyHubBudget optionally attaches the shard's ReadyHub to a node-wide
	// elastic budget BEFORE OpenShard / initial ReadyHub sync populates it.
	ReadyHubBudget queueengine.ReadyHubBudget
	// OnLifecycleChange is invoked (with no QueueShard locks held) when the
	// shard fences, loses primaryship, or closes.
	OnLifecycleChange func()
	Logger            *slog.Logger
}

const (
	queueResyncBaseBackoff = 2 * time.Millisecond
	queueResyncMaxBackoff  = 50 * time.Millisecond
)

var errQueueResyncAborted = errors.New("cluster: queue ReadyHub resync aborted")

// QueueShard is a thin cluster wrapper over *queueengine.Shard (backed by
// *shard.Runtime) owning ONLY Queue-specific cluster state: ReadyHub,
// ClaimWorkReplayCache, and off-actor ReadyHub resync via shard.LifecycleObserver.
type QueueShard struct {
	shard             *queueengine.Shard
	clock             sys.Clock
	hub               *queueengine.ReadyHub
	claimReplay       *queueengine.ClaimWorkReplayCache
	onLifecycleChange func()

	ctx    context.Context
	cancel context.CancelFunc

	// Off-actor ReadyHub resync coordination driven by shard.LifecycleObserver.
	// resyncMu is never held while calling into queueengine.Shard, Table, or resyncWG.
	resyncGen     atomic.Uint64
	resyncMu      sync.Mutex
	resyncClosed  bool
	resyncRunning bool
	resyncWake    chan struct{}
	resyncWG      sync.WaitGroup
}

var (
	_ followerStore               = (*QueueShard)(nil)
	_ commitTrackedStore          = (*QueueShard)(nil)
	_ contextFlushPendingStore    = (*QueueShard)(nil)
	_ healthCheckStore            = (*QueueShard)(nil)
	_ shardStore                  = (*QueueShard)(nil)
	_ reclaimableStore            = (*QueueShard)(nil)
	_ contextReclaimableStore     = (*QueueShard)(nil)
	_ stuckFencedEscalatableStore = (*QueueShard)(nil)
	_ FileSnapshotStore           = (*QueueShard)(nil)
	_ SnapshotEngineTagAcceptor   = (*QueueShard)(nil)
	_ shard.LifecycleObserver     = (*QueueShard)(nil)
	_ io.Closer                   = (*QueueShard)(nil)
)

// OpenQueueShard opens the underlying *queueengine.Shard (backed by
// *shard.Runtime) and wraps it in a QueueShard ready to mount on a Replica/Node.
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
		if cfg.ReadyHubBudget != nil {
			cfg.ReadyHubBudget.Register(hub)
		}
	} else {
		hub = queueengine.NewReadyHubWithOptions(queueengine.ReadyHubOptions{
			Clock:                    clk,
			MaxEntries:               cfg.ReadyHubMaxEntries,
			MaxEntriesPerScope:       cfg.ReadyHubMaxEntriesPerScope,
			MaxEntriesPerL1:          cfg.ReadyHubMaxEntriesPerL1,
			OverflowProbeInterval:    cfg.ReadyHubOverflowProbeInterval,
			RotationDispatchInterval: cfg.ReadyHubRotationDispatchInterval,
			Budget:                   cfg.ReadyHubBudget,
		})
	}
	obs := cfg.Observer
	if obs == nil {
		obs = hub
	}

	ctx, cancel := context.WithCancel(context.Background())
	qs := &QueueShard{
		clock:             clk,
		hub:               hub,
		claimReplay:       queueengine.NewClaimWorkReplayCache(0),
		onLifecycleChange: cfg.OnLifecycleChange,
		ctx:               ctx,
		cancel:            cancel,
		resyncWake:        make(chan struct{}, 1),
	}
	if cfg.DirtySet != nil {
		dirtySet := cfg.DirtySet
		shardID := cfg.ShardID
		qs.claimReplay.SetOnNonEmpty(func() {
			dirtySet.MarkDirty(shardID)
		})
	}

	sh, err := queueengine.OpenShard(ctx, queueengine.ShardOptions{
		ShardID:                 cfg.ShardID,
		VShard:                  vshard,
		WAL:                     cfg.WAL,
		WALCoord:                cfg.WALCoord,
		Cold:                    cfg.ColdStore,
		ColdIndex:               cfg.ColdIndex,
		Clock:                   clk,
		DirtySet:                cfg.DirtySet,
		Observer:                obs,
		LifecycleObserver:       qs,
		RecordType:              cfg.RecordType,
		Term:                    cfg.Term,
		StartFenced:             cfg.StartFenced,
		CommitTracking:          cfg.CommitTracking,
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
		Logger:                  cfg.Logger,
	})
	if err != nil {
		cancel()
		hub.Close()
		return nil, mapQueueError(err)
	}
	qs.shard = sh
	// recovery fences the shard if it finds install.inprogress.  the ready
	// hub must wait for OnUnfenced because the table needs a new snapshot.
	if !sh.IsFenced() && hub != nil {
		if syncErr := sh.WithTable(func(tbl *queueengine.Table) error {
			return tbl.SyncReadyHubErr(hub)
		}); syncErr != nil {
			_ = sh.Close()
			cancel()
			hub.Close()
			return nil, mapQueueError(syncErr)
		}
	}
	return qs, nil
}

// mapQueueError translates stqueue/coldqueue/shard lifecycle sentinels into the
// cluster/engine sentinels expected by Replica, Follower, and Node while
// preserving the original error chain via %w wrapping.
func mapQueueError(err error) error {
	if err == nil {
		return nil
	}
	mapped := err
	if _, ok := shard.IsOverload(mapped); !ok {
		switch {
		case errors.Is(err, stqueue.ErrOverlayFull):
			mapped = &shard.OverloadError{Reason: shard.OverloadOverlayBudget, Err: mapped}
		case errors.Is(err, stqueue.ErrArenaFull):
			mapped = &shard.OverloadError{Reason: shard.OverloadArenaMemory, Err: mapped}
		}
	}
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

// ============================================================================
// shard.LifecycleObserver — ReadyHub, ClaimWorkReplayCache & Resync Loop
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

func (s *QueueShard) clearReadyAndReplay(wakeHub bool) {
	s.resyncMu.Lock()
	s.resyncGen.Add(1)
	if s.hub != nil {
		s.hub.SetResyncing(false)
		s.hub.SyncReady(nil)
		s.hub.ClearPriorityResolvers()
		if wakeHub {
			s.hub.WakeAll()
		}
	}
	s.signalResyncWakeLocked()
	s.resyncMu.Unlock()

	if s.claimReplay != nil {
		s.claimReplay.Clear()
	}
}

// OnFenced implements shard.LifecycleObserver.
func (s *QueueShard) OnFenced() {
	s.clearReadyAndReplay(true)
	if s.onLifecycleChange != nil {
		s.onLifecycleChange()
	}
}

// OnUnfenced implements shard.LifecycleObserver.
func (s *QueueShard) OnUnfenced(_ uint64, primary bool) {
	if !primary {
		s.clearReadyAndReplay(true)
		if s.onLifecycleChange != nil {
			s.onLifecycleChange()
		}
		return
	}
	if s.claimReplay != nil {
		s.claimReplay.Clear()
	}
	s.resyncMu.Lock()
	if s.resyncClosed || s.ctx.Err() != nil {
		if s.hub != nil {
			s.hub.SetResyncing(false)
		}
		s.resyncMu.Unlock()
		return
	}
	if s.hub != nil {
		s.hub.SetResyncing(true)
	}
	s.resyncGen.Add(1)
	if s.hub == nil || (s.shard != nil && s.shard.IsFenced()) {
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

// OnWipeForInstall implements shard.LifecycleObserver.
func (s *QueueShard) OnWipeForInstall() {
	s.clearReadyAndReplay(false)
}

// OnResetFromSnapshot implements shard.LifecycleObserver.
func (s *QueueShard) OnResetFromSnapshot(_ uint64) {
	s.clearReadyAndReplay(false)
}

// OnClosed implements shard.LifecycleObserver.
func (s *QueueShard) OnClosed() {
	s.resyncMu.Lock()
	s.resyncGen.Add(1)
	s.resyncClosed = true
	if s.hub != nil {
		s.hub.SetResyncing(false)
		s.hub.ClearPriorityResolvers()
	}
	s.signalResyncWakeLocked()
	s.resyncMu.Unlock()
	s.cancel()
	if s.hub != nil {
		s.hub.Close()
	}
	if s.claimReplay != nil {
		s.claimReplay.Clear()
	}
	if s.onLifecycleChange != nil {
		s.onLifecycleChange()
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
					s.hub.ClearPriorityResolvers()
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

// ============================================================================
// QueueShard accessors and thin delegations onto *queueengine.Shard
// ============================================================================

// Runtime returns the underlying shared *shard.Runtime.
func (s *QueueShard) Runtime() *shard.Runtime { return s.shard.Runtime() }

// Watermarks returns a consistent point-in-time snapshot of the shard's LSN watermarks.
func (s *QueueShard) Watermarks() shard.Watermarks { return s.shard.Watermarks() }

// ShardID returns this shard's identifier.
func (s *QueueShard) ShardID() uint32 { return s.shard.ShardID() }

// Shard returns the underlying *queueengine.Shard.
func (s *QueueShard) Shard() *queueengine.Shard { return s.shard }

// Table returns the underlying shard's active *queueengine.Table.
func (s *QueueShard) Table() *queueengine.Table { return s.shard.Table() }

// ArenaMaxBytes returns the shard's current off-heap user-data arena cap in
// bytes (0 = unbounded).
func (s *QueueShard) ArenaMaxBytes() int64 {
	if s == nil || s.shard == nil {
		return 0
	}
	return s.shard.ArenaMaxBytes()
}

// SetArenaMaxBytes dynamically updates the shard's off-heap user-data arena cap.
func (s *QueueShard) SetArenaMaxBytes(maxBytes int64) {
	if s == nil || s.shard == nil {
		return
	}
	s.shard.SetArenaMaxBytes(maxBytes)
}

// ArenaOverLimitBytes returns the shard's off-heap user-data arena bytes
// currently allocated above ArenaMaxBytes (0 when unbounded or within cap).
func (s *QueueShard) ArenaOverLimitBytes() int64 {
	if s == nil || s.shard == nil {
		return 0
	}
	return s.shard.ArenaOverLimitBytes()
}

// FinalizePoolMaxBytes returns the shard's configured cap in bytes for the
// dedicated 64-byte finalize slab pool (0 = unlimited).
func (s *QueueShard) FinalizePoolMaxBytes() int64 {
	if s == nil || s.shard == nil {
		return 0
	}
	return s.shard.FinalizePoolMaxBytes()
}

// SetFinalizePoolMaxBytes dynamically updates the shard's cap in bytes for the
// dedicated 64-byte finalize slab pool.
func (s *QueueShard) SetFinalizePoolMaxBytes(maxBytes int64) {
	if s == nil || s.shard == nil {
		return
	}
	s.shard.SetFinalizePoolMaxBytes(maxBytes)
}

// MaxOverlayBytes returns the shard's effective overlay memory budget in bytes.
func (s *QueueShard) MaxOverlayBytes() int64 {
	if s == nil || s.shard == nil {
		return 0
	}
	return s.shard.MaxOverlayBytes()
}

// SetMaxOverlayBytes dynamically updates the shard's overlay memory budget in
// bytes across both primary staging and follower batch admission.
func (s *QueueShard) SetMaxOverlayBytes(maxBytes int64) {
	if s == nil || s.shard == nil {
		return
	}
	s.shard.SetMaxOverlayBytes(maxBytes)
}

// HasMaterializablePendingFinalizes reports whether the active Table has
// pending finalize jobs ready to materialize.
func (s *QueueShard) HasMaterializablePendingFinalizes() bool {
	return s.shard.HasMaterializablePendingFinalizes()
}

// ReadyHub returns the *queueengine.ReadyHub attached to this queue shard.
func (s *QueueShard) ReadyHub() *queueengine.ReadyHub { return s.hub }

// ClaimWorkReplay returns the primary-local (OwnerID, Seq) replay cache used
// to deduplicate retried ClaimWork RPCs.
func (s *QueueShard) ClaimWorkReplay() *queueengine.ClaimWorkReplayCache { return s.claimReplay }

// AcquireTable pins the shard's active *queueengine.Table open against
// concurrent snapshot installs or Close without allocating a callback closure.
// On nil error, callers MUST call ReleaseTable(opErr) when done.
func (s *QueueShard) AcquireTable() (*queueengine.Table, error) {
	tbl, err := s.shard.AcquireTable()
	if err != nil {
		return nil, mapQueueError(err)
	}
	return tbl, nil
}

// ReleaseTable records any read error, unpins the Table acquired by
// AcquireTable, and maps queue errors to cluster sentinels.
func (s *QueueShard) ReleaseTable(opErr error) error {
	return mapQueueError(s.shard.ReleaseTable(opErr))
}

// WithTable runs fn against the shard's active *queueengine.Table while pinning
// it open against concurrent snapshot installs or Close.
func (s *QueueShard) WithTable(fn func(*queueengine.Table) error) error {
	return mapQueueError(s.shard.WithTable(fn))
}

// HasPendingApply reports whether this shard has committed records not yet
// applied to DRAM or a retryable Table apply error awaiting retry.
func (s *QueueShard) HasPendingApply() bool { return s.shard.HasPendingApply() }

func (s *QueueShard) HasPendingReclaim() bool { return s.shard.Runtime().HasPendingReclaim() }

// NotifyPersistedCommit pushes any WAL-persisted commit watermark into Staging
// and wakes the background applier goroutine.
func (s *QueueShard) NotifyPersistedCommit() { s.shard.NotifyPersistedCommit() }

// HasUnpersistedCommit reports whether committed work on this shard is still
// ahead of its durably persisted WAL commit watermark (including buffered
// quorum commits waiting for local WAL durability).
func (s *QueueShard) HasUnpersistedCommit() bool { return s.shard.HasUnpersistedCommit() }

// SyncDurableCommitToWAL advances the WAL's in-memory commit watermark up to
// min(C, D) without performing disk I/O.
func (s *QueueShard) SyncDurableCommitToWAL() { s.shard.SyncDurableCommitToWAL() }

// HasLeaderWork reports whether this queue shard has pending table/apply work,
// ReadyHub deferrals, or unexpired claim replay cache entries requiring
// periodic leader passes.
func (s *QueueShard) HasLeaderWork() bool {
	if s == nil || s.shard == nil {
		return false
	}
	rt := s.shard.Runtime()
	if rt == nil || rt.Closed() || rt.NeedsCatchup() || rt.Installing() || rt.UnhealthyError() != nil {
		return false
	}
	if s.shard.HasLeaderWork() {
		return true
	}
	if s.hub != nil && s.hub.HasDeferrals() {
		return true
	}
	return s.claimReplay != nil && s.claimReplay.Len() > 0
}

// HasMaintenanceWork reports whether this queue shard has active snapshot pins
// or cold/index maintenance work requiring periodic maintenance passes.
func (s *QueueShard) HasMaintenanceWork() bool {
	if s == nil || s.shard == nil {
		return false
	}
	return s.shard.HasMaintenanceWork()
}

// NeedsCommitPersistToUnblock reports whether persisting wal.ckpt now will
// unblock queue cold spills or apply.  Queue cold spills are gated on
// persistedCommitLSN even when HasPendingApply() is true (e.g., full arena).
func (s *QueueShard) NeedsCommitPersistToUnblock(walCommitted, walPersisted uint64) bool {
	return walCommitted > walPersisted
}

// NeedsPersistedNotify reports whether the queue table's persistedCommitLSN
// lags the WAL's persisted commit watermark available to this shard.
func (s *QueueShard) NeedsPersistedNotify(walPersisted uint64) bool {
	if s == nil || s.shard == nil {
		return false
	}
	return s.shard.NeedsPersistedNotify(walPersisted)
}

// TracesCommitPersist reports false (queue does not emit KV.PersistCommit traces).
func (s *QueueShard) TracesCommitPersist() bool { return false }

// OnCommitPersisted propagates any WAL-persisted commit watermark into the
// queue shard so cold spills and deferred apply can proceed.
func (s *QueueShard) OnCommitPersisted(_ uint64) {
	s.NotifyPersistedCommit()
}

// MaintainCold runs one bounded step of cold storage maintenance using the
// shard's store-side active snapshot pin watermark.
func (s *QueueShard) MaintainCold(ctx context.Context, nowMS int64) (queueengine.ColdMaintStats, error) {
	stats, err := s.shard.MaintainCold(ctx, nowMS, s.shard.MinActiveSnapLSN())
	return stats, mapQueueError(err)
}

// MinActiveSnapLSN returns the lowest non-zero snapshot LSN currently pinned on
// this shard, or 0 if no snapshots are pinned.
func (s *QueueShard) MinActiveSnapLSN() uint64 { return s.shard.MinActiveSnapLSN() }

// FenceCh returns a channel that is closed while the shard is fenced and
// replaced with a fresh open channel on Unfence.
func (s *QueueShard) FenceCh() <-chan struct{} { return s.shard.FenceCh() }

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
// FinalizeOnEmpty runs.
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
func (s *QueueShard) PersistedCommitLSN() uint64 { return s.shard.PersistedCommittedLSN() }

// DurableLSN returns the shard's durable WAL LSN.
func (s *QueueShard) DurableLSN() uint64 { return s.shard.DurableLSN() }

// LastCheckpointLSN returns the highest durably published 0x13 checkpoint LSN.
func (s *QueueShard) LastCheckpointLSN() uint64 { return s.shard.LastCheckpointLSN() }

// EffectiveNowMS returns rawNowMS clamped monotonically at or above the active
// Table's highest applied WAL timestamp when available.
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

func (s *QueueShard) ApplyReplicated(recs []wal.Record) error {
	return mapQueueError(s.shard.ApplyReplicated(recs))
}

func (s *QueueShard) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {
	return mapQueueError(s.shard.ApplyReplicatedWithCommit(recs, leaderCommittedLSN))
}

func (s *QueueShard) StageReplicated(recs []wal.Record) (shard.ReplicatedStage, error) {
	st, err := s.shard.StageReplicated(recs)
	return st, mapQueueError(err)
}

func (s *QueueShard) WaitReplicatedDurable(stage shard.ReplicatedStage) error {
	return mapQueueError(s.shard.WaitReplicatedDurable(stage))
}

func (s *QueueShard) CompleteReplicatedWithCommit(stage shard.ReplicatedStage, leaderCommittedLSN uint64) error {
	return mapQueueError(s.shard.CompleteReplicatedWithCommit(stage, leaderCommittedLSN))
}

func (s *QueueShard) FlushPendingReplicated() error {
	return mapQueueError(s.shard.FlushPendingReplicated())
}

func (s *QueueShard) FlushPendingReplicatedContext(ctx context.Context) error {
	return mapQueueError(s.shard.FlushPendingReplicatedContext(ctx))
}

func (s *QueueShard) TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash uint64) error {
	return mapQueueError(s.shard.TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash))
}

func (s *QueueShard) WALState() (term, durableLSN, stagedLSN, prefixHash uint64) {
	return s.shard.WALState()
}

func (s *QueueShard) AppliedLSN() uint64 { return s.shard.AppliedLSN() }

func (s *QueueShard) CommittedLSN() uint64 { return s.shard.CommittedLSN() }

func (s *QueueShard) SetCommittedLSN(lsn uint64) { s.shard.SetCommittedLSN(lsn) }

func (s *QueueShard) EnableCommitTracking(enabled bool) { s.shard.EnableCommitTracking(enabled) }

func (s *QueueShard) SetReadCommitWaiter(fn engine.ReadCommitWaiter) {
	if fn == nil {
		s.shard.SetReadCommitWaiter(nil)
		return
	}
	s.shard.SetReadCommitWaiter(shard.ReadCommitWaiterFunc(func(ctx context.Context, lsn uint64) error {
		err := fn(ctx, lsn)
		if errors.Is(err, ErrNotPrimary) || errors.Is(err, engine.ErrFenced) {
			return fmt.Errorf("%w: %w", shard.ErrFenced, err)
		}
		return err
	}))
}

func (s *QueueShard) UnhealthyError() error {
	return mapQueueError(s.shard.UnhealthyError())
}

// ============================================================================
// shardStore & WAL reclamation
// ============================================================================

// Fence blocks primary writes via shard.Runtime and clears ReadyHub/ClaimWorkReplay
// via shard.LifecycleObserver.OnFenced.
func (s *QueueShard) Fence() (term, lastLSN, prefixHash uint64, err error) {
	if s.claimReplay != nil {
		s.claimReplay.Clear()
	}
	term, lastLSN, prefixHash, err = s.shard.Fence()
	return term, lastLSN, prefixHash, mapQueueError(err)
}

// Unfence sets ReadyHub resyncing before unfencing the shard so no ClaimWork
// observes stale ready state, then delegates to shard.Runtime.Unfence (which
// starts the off-actor resync loop via OnUnfenced).
func (s *QueueShard) Unfence(newTerm uint64) {
	s.resyncMu.Lock()
	if s.resyncClosed || s.ctx.Err() != nil {
		if s.hub != nil {
			s.hub.SetResyncing(false)
		}
		s.resyncMu.Unlock()
		return
	}
	if s.hub != nil {
		s.hub.SetResyncing(true)
	}
	s.resyncMu.Unlock()

	if s.claimReplay != nil {
		s.claimReplay.Clear()
	}
	s.shard.Unfence(newTerm)
	if s.shard.IsFenced() {
		s.resyncMu.Lock()
		if s.hub != nil && s.shard.IsFenced() {
			s.hub.SetResyncing(false)
		}
		s.resyncMu.Unlock()
	}
}

// UnfenceFollower clears the fenced flag for a follower; OnUnfenced cancels any
// pending resync and clears ReadyHub/ClaimWorkReplay.
func (s *QueueShard) UnfenceFollower(newTerm uint64) {
	s.shard.UnfenceFollower(newTerm)
}

func (s *QueueShard) IsFenced() bool { return s.shard.IsFenced() }

func (s *QueueShard) FlushWAL() error { return mapQueueError(s.shard.FlushWAL()) }

func (s *QueueShard) AppendTermBarrier(term uint64) (uint64, error) {
	lsn, err := s.shard.AppendTermBarrier(term)
	return lsn, mapQueueError(err)
}

func (s *QueueShard) TruncateWAL(targetTerm, targetLSN, targetHash uint64) error {
	return mapQueueError(s.shard.TruncateWALAnchor(targetTerm, targetLSN, targetHash))
}

func (s *QueueShard) SetTerm(term uint64) { s.shard.SetTerm(term) }

func (s *QueueShard) Term() uint64 { return s.shard.Term() }

// SetReplicationHook installs or clears the replication hook directly onto
// shard.Runtime (engine.ReplicationHook satisfies shard.ReplicationHook and
// engine.LocalSyncReplicationHook satisfies shard.LocalSyncReplicationHook).
func (s *QueueShard) SetReplicationHook(hook engine.ReplicationHook) {
	s.shard.SetReplicationHook(hook)
}

func (s *QueueShard) RebuildFromWAL(maxLSN uint64) error {
	return mapQueueError(s.shard.RebuildFromWAL(maxLSN))
}

func (s *QueueShard) ReclaimWAL() error {
	ctx, cancel := withClockTimeout(context.Background(), s.clock, defaultQueueReclaimTimeout)
	defer cancel()
	return s.ReclaimWALContext(ctx)
}

func (s *QueueShard) ReclaimWALContext(ctx context.Context) error {
	return mapQueueError(s.shard.ReclaimWAL(ctx))
}

// ============================================================================
// FileSnapshotStore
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
			Family:   fam,
			Name:     f.Name,
			Size:     f.Size,
			Checksum: f.Checksum,
		})
	}
	return out, nil
}

func (s *QueueShard) SnapshotEngineTag() string { return s.shard.SnapshotEngineTag() }

func (s *QueueShard) AcceptsSnapshotEngineTag(remoteTag string) bool {
	return s.shard.AcceptsSnapshotEngineTag(remoteTag)
}

func (s *QueueShard) NeedsCatchup() bool { return s.shard.NeedsCatchup() }

func (s *QueueShard) EscalateStuckFenced() (bool, error) {
	escalated, err := s.shard.EscalateStuckFenced()
	return escalated, mapQueueError(err)
}

func (s *QueueShard) FlushForSnapshot(ctx context.Context, snapLSN uint64, maxBytesPerSec int64) error {
	return mapQueueError(s.shard.FlushForSnapshot(ctx, snapLSN, maxBytesPerSec))
}

func (s *QueueShard) PinSnapshotWithHandle(minSnapLSN uint64) (pinID uint64, actualSnapLSN uint64, files []SnapshotFile, unpin func(), err error) {
	return s.PinSnapshotWithHandleContext(context.Background(), minSnapLSN)
}

// PinSnapshotWithHandleContext releases the WAL pin if catchup stops during
// the scan of the queue snapshot files.
func (s *QueueShard) PinSnapshotWithHandleContext(ctx context.Context, minSnapLSN uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	pinID, actualSnapLSN, qFiles, unpin, err := s.shard.PinSnapshotWithHandleContext(ctx, minSnapLSN)
	if err != nil {
		return 0, 0, nil, nil, mapQueueError(err)
	}
	files, convErr := fromQueueSnapshotFiles(qFiles)
	if convErr != nil {
		if unpin != nil {
			unpin()
			convErr = &shard.WALPinReleasedError{Err: convErr}
		}
		return 0, 0, nil, nil, convErr
	}
	return pinID, actualSnapLSN, files, unpin, nil
}

func (s *QueueShard) ReadSnapshotChunkForPin(pinID uint64, family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	qFam, err := toQueueSnapshotFamily(family)
	if err != nil {
		return 0, err
	}
	n, err := s.shard.ReadSnapshotChunkForPin(pinID, qFam, name, off, buf)
	return n, mapQueueError(err)
}

func (s *QueueShard) WipeForInstall() error {
	return mapQueueError(s.shard.WipeForInstall())
}

func (s *QueueShard) WriteSnapshotChunk(family SnapshotFileFamily, name string, off int64, data []byte) error {
	qFam, err := toQueueSnapshotFamily(family)
	if err != nil {
		return err
	}
	return mapQueueError(s.shard.WriteSnapshotChunk(qFam, name, off, data))
}

func (s *QueueShard) FinalizeSnapshotFile(family SnapshotFileFamily, name string, expectedChecksum uint32) error {
	qFam, err := toQueueSnapshotFamily(family)
	if err != nil {
		return err
	}
	return mapQueueError(s.shard.FinalizeSnapshotFile(qFam, name, expectedChecksum))
}

func (s *QueueShard) ResetFromSnapshot(term, snapLSN, prefixHash uint64) error {
	return mapQueueError(s.shard.ResetFromSnapshot(s.ctx, term, snapLSN, prefixHash))
}

func (s *QueueShard) AbortSnapshotInstall() {
	_ = s.shard.AbortSnapshotInstall()
}

// Close stops the off-actor ReadyHub resync loop, clears ClaimWorkReplayCache,
// and closes the underlying *queueengine.Shard.
func (s *QueueShard) Close() error {
	s.OnClosed()
	s.resyncWG.Wait()
	if s.hub != nil {
		s.hub.ClearPriorityResolvers()
	}

	return mapQueueError(s.shard.Close())
}
