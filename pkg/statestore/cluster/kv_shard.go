package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/kvstore"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
)

// KVShardConfig configures a KVShard lifecycle shell backing one KV shard.
type KVShardConfig struct {
	ShardID         uint32
	Clock           sys.Clock
	WALCoord        *wal.NodeWALCoordinator
	WAL             *wal.WAL
	Backend         KVSnapshotEngine
	OverlayBytes    int64
	ApplyBatchBytes int
	CommitTracking  bool
	StartFenced     bool

	// DeferEngineApply keeps SetCommittedLSN and ApplyReplicatedWithCommit
	// zero-I/O on the replication hot path by recording the commit watermark in
	// memory (via WAL.RecordCommittedLSN) without writing wal.ckpt or calling
	// Engine.Apply. A node-wide commit-persist loop later persists wal.ckpt and
	// invokes ApplyPersisted(persistedLSN) to drain committed overlay records
	// into the engine while preserving the invariant that the engine never
	// receives records above wal.PersistedCommittedLSN.
	//
	// When false (standalone mode), SetCommittedLSN, ApplyReplicatedWithCommit,
	// and single-node Finish persist the commit watermark via
	// WAL.PersistCommittedLSN before calling Table.Commit.
	DeferEngineApply bool

	// OnOverlayPressure is invoked when DeferEngineApply is true and the
	// table's overlay byte usage reaches OverlayPressureBytes, waking the
	// node-wide commit-persist loop early.
	OnOverlayPressure func()

	// OverlayPressureBytes is the overlay byte threshold that triggers
	// OnOverlayPressure. Zero defaults to half of OverlayBytes (or half of
	// kvstore.DefaultOverlayBytes when OverlayBytes is zero).
	OverlayPressureBytes int64
}

// KVShard connects a kvstore.Table and kvstore.Engine (kvpebble.Engine or
// kvstore.MemEngine) to the shared node WAL, fencing, replication, WAL
// reclamation, quarantine, and FileSnapshotStore catchup lifecycle.
type KVShard struct {
	shardID              uint32
	clock                sys.Clock
	walCoord             *wal.NodeWALCoordinator
	wal                  *wal.WAL
	backend              KVSnapshotEngine
	overlayBytes         int64
	applyBatchBytes      int
	deferEngineApply     bool
	onOverlayPressure    func()
	overlayPressureBytes int64

	log *kvShardLog

	// Lock hierarchy (strict DAG):
	//   reclaimMu -> applyMu -> Table locks / stageMu.RLock()
	//   stageMu.Lock() is never held together with reclaimMu or applyMu.
	reclaimMu sync.Mutex
	applyMu   sync.Mutex
	stageMu   sync.RWMutex
	unfenceMu sync.Mutex

	eng   kvstore.Engine
	table atomic.Pointer[kvstore.Table]

	hookMu     sync.RWMutex
	repHook    engine.ReplicationHook
	waiterMu   sync.RWMutex
	readWaiter engine.ReadCommitWaiter
	tailMu     sync.RWMutex
	tail       *Tail

	commitWaitMu sync.Mutex
	commitWaitCh chan struct{}

	term           atomic.Uint64
	fenced         atomic.Bool
	replicaOnly    atomic.Bool
	appliedLSN     atomic.Uint64
	committedLSN   atomic.Uint64
	walLastLSN     atomic.Uint64
	noWALLSN       atomic.Uint64
	commitTracking atomic.Bool
	installing     atomic.Bool
	needsCatchup   atomic.Bool
	closed         atomic.Bool
}

var (
	_ shardStore        = (*KVShard)(nil)
	_ followerStore     = (*KVShard)(nil)
	_ FileSnapshotStore = (*KVShard)(nil)
	_ kvstore.Log       = (*kvShardLog)(nil)
)

// OpenKVShard opens a KVShard, checks for leftover install markers or an engine
// ahead of the WAL (quarantining when needed), and replays durable WAL records
// above the engine's applied LSN into the table overlay.
func OpenKVShard(cfg KVShardConfig) (*KVShard, error) {
	if cfg.Backend == nil {
		return nil, fmt.Errorf("cluster: KVShardConfig.Backend is required: %w", statestore.ErrInvalidArg)
	}
	if cfg.OverlayBytes < 0 || cfg.ApplyBatchBytes < 0 || cfg.OverlayPressureBytes < 0 {
		return nil, fmt.Errorf("cluster: KVShardConfig sizes must be non-negative: %w", statestore.ErrInvalidArg)
	}
	clk := cfg.Clock
	if clk == nil {
		clk = sys.NewRealClock()
	}
	w := cfg.WAL
	if w == nil && cfg.WALCoord != nil {
		w = cfg.WALCoord.WAL()
	}
	overlayLimit := cfg.OverlayBytes
	if overlayLimit == 0 {
		overlayLimit = kvstore.DefaultOverlayBytes
	}
	pressureBytes := cfg.OverlayPressureBytes
	if pressureBytes == 0 {
		pressureBytes = overlayLimit / 2
	}

	s := &KVShard{
		shardID:              cfg.ShardID,
		clock:                clk,
		walCoord:             cfg.WALCoord,
		wal:                  w,
		backend:              cfg.Backend,
		overlayBytes:         cfg.OverlayBytes,
		applyBatchBytes:      cfg.ApplyBatchBytes,
		deferEngineApply:     cfg.DeferEngineApply,
		onOverlayPressure:    cfg.OnOverlayPressure,
		overlayPressureBytes: pressureBytes,
		commitWaitCh:         make(chan struct{}),
	}
	s.log = &kvShardLog{shard: s}
	s.commitTracking.Store(cfg.CommitTracking)
	s.fenced.Store(cfg.StartFenced)

	if s.walCoord != nil {
		s.walCoord.RegisterShard(s.shardID)
	}
	if err := s.openAndRecover(); err != nil {
		if s.eng != nil {
			_ = s.eng.Close()
			s.eng = nil
		}
		if s.walCoord != nil {
			s.walCoord.UnregisterShard(s.shardID)
		}
		return nil, err
	}
	return s, nil
}

func (s *KVShard) newTable(eng kvstore.Engine) (*kvstore.Table, error) {
	return kvstore.NewTable(kvstore.TableOptions{
		Engine:          eng,
		Log:             s.log,
		Clock:           s.clock,
		OverlayBytes:    s.overlayBytes,
		ApplyBatchBytes: s.applyBatchBytes,
	})
}

func (s *KVShard) openAndRecover() error {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()

	marked, err := s.backend.HasInstallMarker()
	if err != nil {
		return err
	}
	if marked {
		// An install or quarantine was in progress before a crash. Keep the
		// marker intact until a future ResetFromSnapshot completes, wipe or
		// finish quarantining any leftover engine data, and reset the shard WAL
		// anchor to 0.
		s.needsCatchup.Store(true)
		s.fenced.Store(true)

		if err := s.handleMarkedStartupLocked(); err != nil {
			return err
		}
		return s.resetToEmptyLocked()
	}

	eng, err := s.backend.Open()
	if err != nil {
		return err
	}
	markerLSN := eng.AppliedLSN()

	if s.wal == nil {
		tbl, err := s.newTable(eng)
		if err != nil {
			_ = eng.Close()
			return err
		}
		if markerLSN > 0 {
			if err := tbl.Commit(markerLSN); err != nil {
				_ = eng.Close()
				return err
			}
		}
		s.eng = eng
		s.table.Store(tbl)
		s.appliedLSN.Store(markerLSN)
		s.committedLSN.Store(markerLSN)
		s.walLastLSN.Store(markerLSN)
		return nil
	}

	if err := s.wal.Flush(); err != nil {
		_ = eng.Close()
		return err
	}
	walSt, _ := s.wal.ShardState(s.shardID)
	if markerLSN > walSt.DurableLSN {
		// The engine contains durable records that the WAL no longer has.
		// Persist install.inprogress FIRST before moving the engine directory
		// to quarantine so any crash during quarantine leaves NeedsCatchup set.
		if err := s.backend.WriteInstallMarker(); err != nil {
			_ = eng.Close()
			return err
		}
		s.needsCatchup.Store(true)
		s.fenced.Store(true)
		if err := eng.Close(); err != nil {
			return err
		}
		if err := s.quarantineLocalLocked(markerLSN, walSt.DurableLSN, false); err != nil {
			return err
		}
		return s.resetToEmptyLocked()
	}

	tbl, err := s.newTable(eng)
	if err != nil {
		_ = eng.Close()
		return err
	}

	if walSt.LastTerm > s.term.Load() {
		s.term.Store(walSt.LastTerm)
	}
	lastSeenLSN := max(markerLSN, walSt.DurableLSN)

	if walSt.DurableLSN > markerLSN {
		fromLSN := max(s.wal.Checkpoint(s.shardID), markerLSN+1)
		err := s.wal.ReplayShardRange(s.shardID, fromLSN, 0, func(rec wal.Record) error {
			if rec.Term > s.term.Load() {
				s.term.Store(rec.Term)
			}
			if rec.LSN > lastSeenLSN {
				lastSeenLSN = rec.LSN
			}
			if rec.Type == wal.RecTermBarrier {
				tb, decErr := wal.DecodeTermBarrier(rec.Payload)
				if decErr != nil {
					return decErr
				}
				if tb.Term > s.term.Load() {
					s.term.Store(tb.Term)
				}
				return nil
			}
			if rec.Type != wal.RecKVOp {
				return nil
			}
			return tbl.AddReplicated(rec.LSN, rec.Payload)
		})
		if err != nil {
			_ = eng.Close()
			return err
		}
	}

	var initCommit uint64
	if s.commitTracking.Load() {
		initCommit = s.wal.CommittedLSN(s.shardID)
		if ckpt := s.wal.Checkpoint(s.shardID); ckpt > 0 && ckpt-1 > initCommit {
			initCommit = ckpt - 1
		}
		if markerLSN > initCommit {
			initCommit = markerLSN
		}
		if initCommit > lastSeenLSN {
			initCommit = lastSeenLSN
		}
	} else {
		initCommit = lastSeenLSN
	}

	if initCommit > 0 {
		if err := s.wal.PersistCommittedLSN(s.shardID, initCommit); err != nil {
			_ = eng.Close()
			return err
		}
		if err := tbl.Commit(initCommit); err != nil {
			_ = eng.Close()
			return err
		}
	}

	s.eng = eng
	s.table.Store(tbl)
	s.committedLSN.Store(initCommit)
	s.appliedLSN.Store(max(initCommit, eng.AppliedLSN()))
	s.walLastLSN.Store(lastSeenLSN)
	if s.walCoord != nil && markerLSN > 0 {
		s.walCoord.UpdateCheckpoint(s.shardID, markerLSN+1)
	}
	return nil
}

// handleMarkedStartupLocked finishes quarantining an engine that was ahead of
// the WAL if a previous crash happened between WriteInstallMarker and
// Quarantine; otherwise it wipes any partial snapshot install directory.
func (s *KVShard) handleMarkedStartupLocked() error {
	hasData, err := s.backend.HasLocalData()
	if err != nil {
		return err
	}
	if hasData && s.wal != nil {
		if err := s.wal.Flush(); err != nil {
			return err
		}
		walSt, _ := s.wal.ShardState(s.shardID)
		if eng, openErr := s.backend.Open(); openErr == nil {
			markerLSN := eng.AppliedLSN()
			_ = eng.Close()
			if markerLSN > walSt.DurableLSN {
				if err := s.quarantineLocalLocked(markerLSN, walSt.DurableLSN, false); err != nil {
					return err
				}
				return s.backend.WipeLocal()
			}
		}
	}
	return s.backend.WipeLocal()
}

func (s *KVShard) quarantineLocalLocked(markerLSN, walLSN uint64, bounded bool) error {
	level, cause := slog.LevelError, "wal_lost_or_damaged"
	if bounded {
		cause = "truncate"
	} else if s.wal != nil {
		if rst, ok := s.wal.ShardResetAnchor(s.shardID); ok && rst.LSN == walLSN {
			level, cause = slog.LevelInfo, "reset"
		}
	}
	return s.backend.Quarantine(markerLSN, s.clock.Now(), level,
		"cause", cause, "fork", bounded, "shard_id", s.shardID, "snapshot_lsn", markerLSN, "wal_durable_lsn", walLSN)
}

func (s *KVShard) resetToEmptyLocked() error {
	if s.wal != nil {
		if err := s.wal.AppendShardReset(s.shardID, 0, 0, 0); err != nil {
			return err
		}
	}
	if s.walCoord != nil {
		s.walCoord.ResetShardCheckpoint(s.shardID, 0)
	}
	eng, err := s.backend.Open()
	if err != nil {
		return err
	}
	tbl, err := s.newTable(eng)
	if err != nil {
		_ = eng.Close()
		return err
	}
	s.eng = eng
	s.table.Store(tbl)
	s.term.Store(0)
	s.appliedLSN.Store(0)
	s.committedLSN.Store(0)
	s.walLastLSN.Store(0)
	return nil
}

// ShardID returns this shard's identifier.
func (s *KVShard) ShardID() uint32 {
	return s.shardID
}

// Table returns the active kvstore.Table backed by this shard's engine and WAL.
func (s *KVShard) Table() *kvstore.Table {
	return s.table.Load()
}

// EngineAppliedLSN returns the underlying kvstore.Engine's AppliedLSN (the
// highest LSN applied to the engine, which is always <= persistedCommitted).
func (s *KVShard) EngineAppliedLSN() uint64 {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	return s.engineAppliedLSNLocked()
}

func (s *KVShard) engineAppliedLSNLocked() uint64 {
	if s.eng == nil {
		return 0
	}
	return s.eng.AppliedLSN()
}

// SetReplicationHook installs or clears the replication hook invoked after
// staging a primary KV mutation into the WAL.
func (s *KVShard) SetReplicationHook(hook engine.ReplicationHook) {
	s.hookMu.Lock()
	s.repHook = hook
	s.hookMu.Unlock()
}

func (s *KVShard) getReplicationHook() engine.ReplicationHook {
	s.hookMu.RLock()
	h := s.repHook
	s.hookMu.RUnlock()
	return h
}

// SetTail wires an optional live replication Tail notified on primary Finish
// when no ReplicationHook is installed.
func (s *KVShard) SetTail(tail *Tail) {
	s.tailMu.Lock()
	s.tail = tail
	s.tailMu.Unlock()
}

func (s *KVShard) getTail() *Tail {
	s.tailMu.RLock()
	t := s.tail
	s.tailMu.RUnlock()
	return t
}

// EnableCommitTracking explicitly enables or disables committed-only visibility
// tracking.
func (s *KVShard) EnableCommitTracking(enabled bool) {
	s.commitTracking.Store(enabled)
}

// SetReadCommitWaiter installs or clears the waiter invoked when a reader or
// writer encounters an uncommitted overlay record.
func (s *KVShard) SetReadCommitWaiter(fn engine.ReadCommitWaiter) {
	s.waiterMu.Lock()
	s.readWaiter = fn
	s.waiterMu.Unlock()
	if fn != nil {
		s.commitTracking.Store(true)
	}
}

func (s *KVShard) getReadCommitWaiter() engine.ReadCommitWaiter {
	s.waiterMu.RLock()
	fn := s.readWaiter
	s.waiterMu.RUnlock()
	return fn
}

func (s *KVShard) broadcastCommitWaiters() {
	s.commitWaitMu.Lock()
	close(s.commitWaitCh)
	s.commitWaitCh = make(chan struct{})
	s.commitWaitMu.Unlock()
}

func (s *KVShard) maybeNotifyOverlayPressure() {
	if !s.deferEngineApply || s.onOverlayPressure == nil {
		return
	}
	tbl := s.table.Load()
	if tbl == nil {
		return
	}
	if tbl.OverlayBytes() >= s.overlayPressureBytes {
		s.onOverlayPressure()
	}
}

// clientWritesBlocked reads fenced before replicaOnly so UnfenceFollower
// (which sets replicaOnly before clearing fenced) never opens a window for
// client writes on a follower.
func (s *KVShard) clientWritesBlocked() bool {
	return s.fenced.Load() || s.replicaOnly.Load()
}

// -----------------------------------------------------------------------------
// kvstore.Log adapter
// -----------------------------------------------------------------------------

type kvShardLog struct {
	shard *KVShard
}

func (l *kvShardLog) Stage(payload []byte) (kvstore.Staged, error) {
	s := l.shard
	if s.closed.Load() {
		return kvstore.Staged{}, engine.ErrEngineClosed
	}
	s.stageMu.RLock()
	if s.closed.Load() {
		s.stageMu.RUnlock()
		return kvstore.Staged{}, engine.ErrEngineClosed
	}
	if s.clientWritesBlocked() {
		s.stageMu.RUnlock()
		return kvstore.Staged{}, engine.ErrFenced
	}
	if s.wal == nil {
		lsn := s.noWALLSN.Add(1)
		term := s.term.Load()
		s.stageMu.RUnlock()
		s.advanceWALLastLSN(lsn)
		return kvstore.Staged{
			LSN: lsn,
			Record: wal.Record{
				Type:    wal.RecKVOp,
				ShardID: s.shardID,
				Term:    term,
				LSN:     lsn,
				Payload: payload,
			},
		}, nil
	}

	forceSync := s.walCoord == nil || s.walCoord.IsAutoSync(s.shardID)
	rec := wal.Record{
		Type:    wal.RecKVOp,
		ShardID: s.shardID,
		Term:    s.term.Load(),
		Payload: payload,
	}
	sa, err := s.wal.AppendStagedSync(rec, forceSync)
	s.stageMu.RUnlock()
	if err != nil {
		return kvstore.Staged{}, err
	}
	rec.LSN = sa.LSN
	rec.Term = sa.Term
	rec.PrefixHash = sa.PrefixHash
	s.advanceWALLastLSN(sa.LSN)
	return kvstore.Staged{
		LSN:    sa.LSN,
		Append: sa,
		Record: rec,
	}, nil
}

func (l *kvShardLog) Finish(ctx context.Context, st kvstore.Staged) error {
	s := l.shard
	if st.LSN == 0 {
		return nil
	}
	wrapUnknown := func(err error) error {
		if err == nil {
			return nil
		}
		if errors.Is(err, engine.ErrMutationOutcomeUnknown) {
			return err
		}
		return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, err)
	}
	if s.closed.Load() {
		return wrapUnknown(engine.ErrEngineClosed)
	}
	if s.fenced.Load() {
		return wrapUnknown(engine.ErrFenced)
	}

	waitLocal := func() error {
		if s.wal == nil {
			return nil
		}
		return s.wal.WaitDurable(st.Append)
	}

	if hook := s.getReplicationHook(); hook != nil {
		// Clone Payload before passing rec to the hook because Table releases
		// its pooled overlay buffer as soon as Finish returns, while Tail or
		// Replicator may retain rec.Payload afterwards.
		rec := st.Record
		rec.Payload = bytes.Clone(rec.Payload)
		if lsh, ok := hook.(localSyncReplicationHook); ok {
			if err := lsh.OnMutationWithLocalSync(ctx, rec, waitLocal); err != nil {
				return wrapUnknown(err)
			}
		} else {
			if err := waitLocal(); err != nil {
				return wrapUnknown(err)
			}
			if err := hook.OnMutation(ctx, rec); err != nil {
				return wrapUnknown(err)
			}
		}
		if !s.commitTracking.Load() {
			if err := s.commitOnPrimaryFinish(st.LSN); err != nil {
				return wrapUnknown(err)
			}
		} else if fn := s.getReadCommitWaiter(); fn != nil && s.committedLSN.Load() < st.LSN {
			if err := s.waitCommitted(ctx, st.LSN); err != nil {
				return wrapUnknown(err)
			}
		}
		s.maybeNotifyOverlayPressure()
		return nil
	}

	if err := waitLocal(); err != nil {
		return wrapUnknown(err)
	}
	if tail := s.getTail(); tail != nil {
		rec := st.Record
		rec.Payload = bytes.Clone(rec.Payload)
		tail.Append(rec)
	}
	if s.fenced.Load() {
		return wrapUnknown(engine.ErrFenced)
	}
	if !s.commitTracking.Load() {
		if err := s.commitOnPrimaryFinish(st.LSN); err != nil {
			return wrapUnknown(err)
		}
		s.maybeNotifyOverlayPressure()
		return nil
	}
	if err := s.waitCommitted(ctx, st.LSN); err != nil {
		return wrapUnknown(err)
	}
	s.maybeNotifyOverlayPressure()
	return nil
}

func (l *kvShardLog) WaitCommitted(ctx context.Context, lsn uint64) error {
	return l.shard.waitCommitted(ctx, lsn)
}

func (s *KVShard) commitOnPrimaryFinish(lsn uint64) error {
	if s.deferEngineApply {
		s.advanceCommittedWatermarkOnly(lsn)
		return nil
	}
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	return s.persistAndCommitLocked(lsn)
}

func (s *KVShard) waitCommitted(ctx context.Context, lsn uint64) error {
	if lsn == 0 || s.committedLSN.Load() >= lsn {
		return nil
	}
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if s.fenced.Load() {
		return engine.ErrFenced
	}
	if fn := s.getReadCommitWaiter(); fn != nil {
		if err := fn(ctx, lsn); err != nil {
			if s.committedLSN.Load() >= lsn {
				return nil
			}
			if errors.Is(err, ErrNotPrimary) {
				return engine.ErrFenced
			}
			return err
		}
		if s.committedLSN.Load() < lsn {
			s.SetCommittedLSN(lsn)
		}
		return nil
	}
	if !s.commitTracking.Load() {
		return nil
	}
	for {
		s.commitWaitMu.Lock()
		if s.committedLSN.Load() >= lsn {
			s.commitWaitMu.Unlock()
			return nil
		}
		if s.closed.Load() {
			s.commitWaitMu.Unlock()
			return engine.ErrEngineClosed
		}
		if s.fenced.Load() {
			s.commitWaitMu.Unlock()
			return engine.ErrFenced
		}
		ch := s.commitWaitCh
		s.commitWaitMu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// -----------------------------------------------------------------------------
// Commit, apply, and overlay drain
// -----------------------------------------------------------------------------

func (s *KVShard) advanceAppliedLSN(lsn uint64) {
	for {
		cur := s.appliedLSN.Load()
		if lsn <= cur {
			return
		}
		if s.appliedLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func (s *KVShard) advanceWALLastLSN(lsn uint64) {
	for {
		cur := s.walLastLSN.Load()
		if lsn <= cur {
			return
		}
		if s.walLastLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func (s *KVShard) advanceCommittedWatermarkOnly(lsn uint64) bool {
	for {
		cur := s.committedLSN.Load()
		if lsn <= cur {
			return false
		}
		if s.committedLSN.CompareAndSwap(cur, lsn) {
			if s.wal != nil && lsn > 0 {
				s.wal.RecordCommittedLSN(s.shardID, lsn)
			}
			s.broadcastCommitWaiters()
			return true
		}
	}
}

// persistAndCommitLocked durably persists lsn in wal.ckpt BEFORE applying any
// overlay records up to lsn to the engine, preserving the invariant that the
// engine never receives a record above wal.PersistedCommittedLSN.
func (s *KVShard) persistAndCommitLocked(lsn uint64) error {
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if s.installing.Load() || s.needsCatchup.Load() {
		return nil
	}
	if lsn == 0 {
		return nil
	}
	if s.wal != nil {
		if err := s.wal.PersistCommittedLSN(s.shardID, lsn); err != nil {
			return err
		}
	}
	tbl := s.table.Load()
	if tbl != nil {
		if err := tbl.Commit(lsn); err != nil {
			return err
		}
	}
	s.advanceCommittedWatermarkOnly(lsn)
	s.advanceAppliedLSN(max(lsn, s.engineAppliedLSNLocked()))
	return nil
}

// CommittedLSN returns the highest WAL LSN confirmed committed on this shard.
func (s *KVShard) CommittedLSN() uint64 {
	return s.committedLSN.Load()
}

// SetCommittedLSN monotonically advances the shard's committed LSN watermark.
// When DeferEngineApply is true, this performs zero disk I/O and wakes commit
// waiters (recording the watermark in memory via WAL.RecordCommittedLSN); the
// node-wide commit-persist loop subsequently invokes ApplyPersisted to drain
// committed overlay records into the engine. When DeferEngineApply is false,
// this persists the commit point before applying committed overlay records to
// the engine.
func (s *KVShard) SetCommittedLSN(lsn uint64) {
	if s.closed.Load() || lsn <= s.committedLSN.Load() {
		return
	}
	if s.deferEngineApply {
		if s.advanceCommittedWatermarkOnly(lsn) {
			s.maybeNotifyOverlayPressure()
		}
		return
	}
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() || lsn <= s.committedLSN.Load() {
		return
	}
	_ = s.persistAndCommitLocked(lsn)
}

// ApplyPersisted applies committed overlay records up to
// min(CommittedLSN(), persistedLSN, wal.PersistedCommittedLSN(shardID)) into
// the underlying kvstore.Engine. Intended to be driven by a single node-wide
// commit-persist loop after wal.ckpt durability advances.
func (s *KVShard) ApplyPersisted(persistedLSN uint64) error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if s.installing.Load() || s.needsCatchup.Load() {
		return nil
	}
	target := min(persistedLSN, s.committedLSN.Load())
	if s.wal != nil {
		if walPersisted := s.wal.PersistedCommittedLSN(s.shardID); walPersisted < target {
			target = walPersisted
		}
	}
	if target == 0 {
		return nil
	}
	tbl := s.table.Load()
	if tbl == nil {
		return nil
	}
	if err := tbl.Commit(target); err != nil {
		return err
	}
	s.advanceAppliedLSN(max(target, s.engineAppliedLSNLocked()))
	return nil
}

// PersistAndApplyCommitted explicitly persists the current CommittedLSN in
// wal.ckpt and drains all committed overlay records up to that LSN into the
// engine.
func (s *KVShard) PersistAndApplyCommitted() error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	target := s.committedLSN.Load()
	if target == 0 {
		return nil
	}
	return s.persistAndCommitLocked(target)
}

// -----------------------------------------------------------------------------
// followerStore & shardStore implementation
// -----------------------------------------------------------------------------

// ApplyWALRecords adds decoded WAL records into the table overlay and updates
// shard watermarks without writing to the WAL and without applying uncommitted
// records to the engine.
func (s *KVShard) ApplyWALRecords(recs []wal.Record) error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	return s.applyWALRecordsLocked(recs)
}

func (s *KVShard) applyWALRecordsLocked(recs []wal.Record) error {
	tbl := s.table.Load()
	for _, rec := range recs {
		if rec.ShardID != s.shardID {
			continue
		}
		if rec.Term > s.term.Load() {
			s.term.Store(rec.Term)
		}
		switch rec.Type {
		case wal.RecShardReset:
			s.term.Store(rec.Term)
			if tbl != nil {
				tbl.Truncate(rec.LSN)
			}
			s.appliedLSN.Store(rec.LSN)
			s.committedLSN.Store(rec.LSN)
			s.walLastLSN.Store(rec.LSN)
		case wal.RecShardTruncate:
			if tbl != nil {
				tbl.Truncate(rec.LSN)
			}
			if s.walLastLSN.Load() > rec.LSN {
				s.walLastLSN.Store(rec.LSN)
			}
		case wal.RecTermBarrier:
			if len(rec.Payload) > 0 {
				tb, err := wal.DecodeTermBarrier(rec.Payload)
				if err != nil {
					return err
				}
				if tb.Term > s.term.Load() {
					s.term.Store(tb.Term)
				}
			}
			s.advanceWALLastLSN(rec.LSN)
		case wal.RecKVOp:
			if tbl == nil {
				return engine.ErrEngineClosed
			}
			if err := tbl.AddReplicated(rec.LSN, rec.Payload); err != nil {
				return err
			}
			s.advanceWALLastLSN(rec.LSN)
		default:
			s.advanceWALLastLSN(rec.LSN)
		}
	}
	return nil
}

// ApplyReplicated durably appends replicated WAL records for this shard and
// commits them.
func (s *KVShard) ApplyReplicated(recs []wal.Record) error {
	if len(recs) == 0 {
		return nil
	}
	return s.ApplyReplicatedWithCommit(recs, math.MaxUint64)
}

// ApplyReplicatedWithCommit durably appends recs into the local WAL, adds
// RecKVOp records to the table overlay (never directly to the engine), and
// advances the commit watermark up to min(leaderCommittedLSN, durableLSN).
func (s *KVShard) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}

	if len(recs) > 0 {
		s.stageMu.RLock()
		if s.closed.Load() {
			s.stageMu.RUnlock()
			return engine.ErrEngineClosed
		}
		var walErr error
		if s.wal != nil {
			var lastSA wal.StagedAppend
			hasStaged := false
			for _, rec := range recs {
				if rec.ShardID != s.shardID {
					continue
				}
				if rec.Type == wal.RecShardReset {
					if hasStaged {
						if err := s.wal.WaitDurable(lastSA); err != nil {
							walErr = err
							break
						}
						hasStaged = false
					}
					if err := s.wal.AppendShardReset(rec.ShardID, rec.Term, rec.LSN, rec.PrefixHash); err != nil {
						walErr = err
						break
					}
					if s.walCoord != nil {
						var resetCkpt uint64
						if rec.LSN > 0 {
							resetCkpt = rec.LSN + 1
						}
						s.walCoord.ResetShardCheckpoint(s.shardID, resetCkpt)
					}
					continue
				}
				sa, err := s.wal.AppendStagedSync(rec, true)
				if err != nil {
					walErr = err
					break
				}
				lastSA = sa
				hasStaged = true
			}
			if walErr == nil && hasStaged {
				if err := s.wal.WaitDurable(lastSA); err != nil {
					walErr = err
				}
			}
		}
		s.stageMu.RUnlock()
		if walErr != nil {
			return walErr
		}

		if err := s.applyWALRecordsLocked(recs); err != nil {
			return err
		}
	}

	maxLSN := s.walLastLSN.Load()
	if s.wal != nil {
		if dur := s.DurableLSN(); dur > maxLSN {
			maxLSN = dur
		}
	}
	commitTarget := min(leaderCommittedLSN, maxLSN)
	if commitTarget > s.committedLSN.Load() {
		if s.deferEngineApply {
			s.advanceCommittedWatermarkOnly(commitTarget)
			s.maybeNotifyOverlayPressure()
			return nil
		}
		if err := s.persistAndCommitLocked(commitTarget); err != nil {
			return err
		}
	} else if !s.deferEngineApply && commitTarget > s.appliedLSN.Load() {
		if err := s.persistAndCommitLocked(commitTarget); err != nil {
			return err
		}
	}
	s.maybeNotifyOverlayPressure()
	return nil
}

// FlushPendingReplicated drains any already-committed overlay records into the
// underlying engine without applying uncommitted records above CommittedLSN.
func (s *KVShard) FlushPendingReplicated() error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	c := s.committedLSN.Load()
	if c == 0 {
		return nil
	}
	return s.persistAndCommitLocked(c)
}

func clampCheckpointLSN(targetLSN uint64) uint64 {
	if targetLSN == 0 {
		return 0
	}
	if targetLSN == math.MaxUint64 {
		return math.MaxUint64
	}
	return targetLSN + 1
}

// TruncateUnappliedSuffix clamps the WAL checkpoint, appends a durable
// RecShardTruncate at anchorLSN, and drops overlay records above anchorLSN.
// It returns engine.ErrSuffixAlreadyApplied when anchorLSN is below the
// engine's applied LSN.
func (s *KVShard) TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash uint64) error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if anchorLSN < s.appliedLSN.Load() || anchorLSN < s.engineAppliedLSNLocked() {
		return engine.ErrSuffixAlreadyApplied
	}

	s.stageMu.RLock()
	if s.closed.Load() {
		s.stageMu.RUnlock()
		return engine.ErrEngineClosed
	}
	if s.wal != nil {
		if s.walCoord != nil {
			s.walCoord.ClampShardCheckpoint(s.shardID, clampCheckpointLSN(anchorLSN))
		}
		if err := s.wal.AppendShardTruncate(s.shardID, anchorTerm, anchorLSN, anchorHash); err != nil {
			s.stageMu.RUnlock()
			return err
		}
	}
	s.term.Store(anchorTerm)
	s.stageMu.RUnlock()

	if tbl := s.table.Load(); tbl != nil {
		tbl.Truncate(anchorLSN)
	}
	if s.walLastLSN.Load() > anchorLSN {
		s.walLastLSN.Store(anchorLSN)
	}
	return nil
}

// TruncateWAL durably appends a RecShardTruncate record discarding WAL records
// above targetLSN and drops overlay records above targetLSN without touching
// the engine.
func (s *KVShard) TruncateWAL(targetTerm, targetLSN, targetHash uint64) error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	s.stageMu.RLock()
	if s.closed.Load() {
		s.stageMu.RUnlock()
		return engine.ErrEngineClosed
	}
	if s.wal != nil {
		if s.walCoord != nil {
			s.walCoord.ClampShardCheckpoint(s.shardID, clampCheckpointLSN(targetLSN))
		}
		if err := s.wal.AppendShardTruncate(s.shardID, targetTerm, targetLSN, targetHash); err != nil {
			s.stageMu.RUnlock()
			return err
		}
	}
	s.term.Store(targetTerm)
	s.stageMu.RUnlock()

	if tbl := s.table.Load(); tbl != nil {
		tbl.Truncate(targetLSN)
	}
	if s.walLastLSN.Load() > targetLSN {
		s.walLastLSN.Store(targetLSN)
	}
	return nil
}

// AppendShardTruncate is an explicit alias for TruncateWAL.
func (s *KVShard) AppendShardTruncate(targetTerm, targetLSN, targetHash uint64) error {
	return s.TruncateWAL(targetTerm, targetLSN, targetHash)
}

// AppendShardReset durably appends a RecShardReset anchor for this shard and
// updates the WAL coordinator checkpoint.
func (s *KVShard) AppendShardReset(term, lsn, prefixHash uint64) error {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if s.wal != nil {
		if err := s.wal.AppendShardReset(s.shardID, term, lsn, prefixHash); err != nil {
			return err
		}
	}
	if s.walCoord != nil {
		var resetCkpt uint64
		if lsn > 0 {
			resetCkpt = lsn + 1
		}
		s.walCoord.ResetShardCheckpoint(s.shardID, resetCkpt)
	}
	s.term.Store(term)
	return nil
}

// RebuildFromWAL drops uncommitted overlay records above maxLSN without
// touching the engine. If the engine has already applied records above maxLSN,
// it cannot roll back: RebuildFromWAL persists install.inprogress, latches
// NeedsCatchup, and returns ErrNeedCatchup.
func (s *KVShard) RebuildFromWAL(maxLSN uint64) error {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}

	engApplied := s.engineAppliedLSNLocked()
	if engApplied > maxLSN {
		s.needsCatchup.Store(true)
		s.fenced.Store(true)
		s.broadcastCommitWaiters()
		slog.Error("statestore: local data ahead of the WAL cannot roll back and requires catchup",
			"cause", "truncate", "fork", true, "shard_id", s.shardID, "snapshot_lsn", engApplied, "wal_durable_lsn", maxLSN)
		if mErr := s.backend.WriteInstallMarker(); mErr != nil {
			return errors.Join(fmt.Errorf("%w: kv engine applied lsn %d exceeds rollback lsn %d", ErrNeedCatchup, engApplied, maxLSN), mErr)
		}
		return fmt.Errorf("%w: kv engine applied lsn %d exceeds rollback lsn %d", ErrNeedCatchup, engApplied, maxLSN)
	}

	if tbl := s.table.Load(); tbl != nil {
		tbl.Truncate(maxLSN)
	}
	if c := s.committedLSN.Load(); c > maxLSN {
		s.committedLSN.Store(maxLSN)
	}
	if a := s.appliedLSN.Load(); a > maxLSN {
		s.appliedLSN.Store(max(engApplied, maxLSN))
	}
	if l := s.walLastLSN.Load(); l > maxLSN {
		s.walLastLSN.Store(maxLSN)
	}
	return nil
}

// Fence blocks new primary writes, wakes commit waiters, drains in-flight WAL
// staging calls, flushes the WAL, and returns the durable (term, lastLSN,
// prefixHash).
func (s *KVShard) Fence() (term, lastLSN, prefixHash uint64, err error) {
	if s.closed.Load() {
		return 0, 0, 0, engine.ErrEngineClosed
	}
	s.fenced.Store(true)
	s.broadcastCommitWaiters()
	s.stageMu.Lock()
	s.stageMu.Unlock() //nolint:staticcheck // intentional barrier draining in-flight WAL staging
	if s.wal != nil {
		if err := s.wal.Flush(); err != nil {
			t, d, _, ph := s.WALState()
			return t, d, ph, err
		}
	}
	t, d, _, ph := s.WALState()
	return t, d, ph, nil
}

// SetFenced explicitly sets or clears the fenced flag.
func (s *KVShard) SetFenced(fenced bool) {
	if fenced {
		s.fenced.Store(true)
		s.broadcastCommitWaiters()
		return
	}
	s.unfenceMu.Lock()
	s.replicaOnly.Store(false)
	s.fenced.Store(false)
	s.unfenceMu.Unlock()
}

// Unfence sets the replication term and re-enables primary writes.
func (s *KVShard) Unfence(newTerm uint64) {
	s.unfenceMu.Lock()
	defer s.unfenceMu.Unlock()
	s.replicaOnly.Store(false)
	s.term.Store(newTerm)
	s.fenced.Store(false)
}

// UnfenceFollower clears the fenced flag for a follower while keeping client
// primary writes blocked until the next Unfence.
func (s *KVShard) UnfenceFollower(newTerm uint64) {
	s.unfenceMu.Lock()
	defer s.unfenceMu.Unlock()
	if !s.fenced.Load() {
		return
	}
	s.replicaOnly.Store(true)
	s.term.Store(newTerm)
	s.fenced.Store(false)
}

// IsFenced reports whether writes are currently fenced.
func (s *KVShard) IsFenced() bool {
	return s.fenced.Load()
}

// FlushWAL forces an immediate Fdatasync of any buffered WAL records.
func (s *KVShard) FlushWAL() error {
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if s.wal == nil {
		return nil
	}
	return s.wal.Flush()
}

// AppendTermBarrier durably appends a RecTermBarrier starting term on this
// shard's WAL stream.
func (s *KVShard) AppendTermBarrier(term uint64) (uint64, error) {
	s.stageMu.Lock()
	defer s.stageMu.Unlock()
	if s.closed.Load() {
		return 0, engine.ErrEngineClosed
	}
	if s.wal == nil {
		s.term.Store(term)
		return 0, nil
	}
	if err := s.wal.Flush(); err != nil {
		return 0, err
	}
	prev, _ := s.wal.ShardState(s.shardID)
	lsn, err := s.wal.AppendTermBarrier(s.shardID, term, prev.LastTerm, prev.DurableLSN)
	if err != nil {
		return 0, err
	}
	s.term.Store(term)
	s.advanceWALLastLSN(lsn)
	return lsn, nil
}

// SetTerm updates the shard's current replication term.
func (s *KVShard) SetTerm(term uint64) {
	s.term.Store(term)
}

// Term returns the shard's current replication term.
func (s *KVShard) Term() uint64 {
	return s.term.Load()
}

// AppliedLSN returns the highest WAL LSN applied on this shard.
func (s *KVShard) AppliedLSN() uint64 {
	return s.appliedLSN.Load()
}

// DurableLSN returns the highest WAL LSN durably persisted for this shard.
func (s *KVShard) DurableLSN() uint64 {
	if s.wal == nil {
		return s.walLastLSN.Load()
	}
	if s.wal.PerShardLSN() {
		return s.wal.ShardDurableLSN(s.shardID)
	}
	return s.wal.DurableLSN()
}

// WALState returns the shard's current (term, durableLSN, stagedLSN,
// prefixHash).
func (s *KVShard) WALState() (term, durableLSN, stagedLSN, prefixHash uint64) {
	term = s.term.Load()
	if s.wal == nil {
		last := s.walLastLSN.Load()
		return term, last, last, 0
	}
	st, ok := s.wal.ShardState(s.shardID)
	if ok && st.LastTerm > term {
		term = st.LastTerm
	}
	stagedLSN = s.wal.ShardStagedLSN(s.shardID)
	return term, st.DurableLSN, stagedLSN, st.PrefixHash
}

// ReclaimWAL flushes the underlying kvstore.Engine to disk, persists the
// committed LSN watermark, and advances the shard's WAL coordinator checkpoint
// to at most flushedLSN+1. It enforces fenced, NeedsCatchup, and WAL/coordinator
// reset-generation guards before and after flushing so a stale reclaim pass can
// never advance past a reset, truncation, or unflushed memtable state.
func (s *KVShard) ReclaimWAL() error {
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if s.wal == nil || s.walCoord == nil || s.fenced.Load() || s.needsCatchup.Load() {
		return nil
	}

	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()

	s.applyMu.Lock()
	if s.closed.Load() {
		s.applyMu.Unlock()
		return engine.ErrEngineClosed
	}
	if s.fenced.Load() || s.needsCatchup.Load() || s.installing.Load() || s.eng == nil {
		s.applyMu.Unlock()
		return nil
	}
	walResetGen := s.wal.ShardResetGen(s.shardID)
	coordResetGen := s.walCoord.ShardResetGen(s.shardID)
	eng := s.eng
	s.applyMu.Unlock()

	// Flush outside applyMu so concurrent follower applies do not wait on disk I/O.
	flushedLSN, err := eng.Flush()
	if err != nil {
		return err
	}

	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if s.fenced.Load() || s.needsCatchup.Load() || s.installing.Load() ||
		s.wal.ShardResetGen(s.shardID) != walResetGen ||
		s.walCoord.ShardResetGen(s.shardID) != coordResetGen {
		return nil
	}

	_, durableLSN, _, _ := s.WALState()
	commitToPersist := min(durableLSN, s.committedLSN.Load())
	if commitToPersist > 0 {
		if err := s.wal.PersistCommittedLSN(s.shardID, commitToPersist); err != nil {
			return err
		}
	}
	if flushedLSN > 0 {
		if flushedLSN > durableLSN {
			flushedLSN = durableLSN
		}
		if flushedLSN > 0 {
			ckpt := clampCheckpointLSN(flushedLSN)
			s.walCoord.UpdateCheckpointGuarded(s.shardID, ckpt, coordResetGen)
		}
	}
	return nil
}

// -----------------------------------------------------------------------------
// FileSnapshotStore implementation
// -----------------------------------------------------------------------------

// SnapshotEngineTag returns the snapshot file format tag of the backing engine.
func (s *KVShard) SnapshotEngineTag() string {
	return s.backend.EngineTag()
}

// NeedsCatchup reports whether the local engine requires a full snapshot
// catchup before serving or participating in primary elections.
func (s *KVShard) NeedsCatchup() bool {
	return s.needsCatchup.Load()
}

// FlushForSnapshot ensures every committed record up to snapLSN is persisted in
// wal.ckpt, applied to the engine, and flushed to disk.
func (s *KVShard) FlushForSnapshot(ctx context.Context, snapLSN uint64, _ int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}

	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()

	s.applyMu.Lock()
	if s.closed.Load() {
		s.applyMu.Unlock()
		return engine.ErrEngineClosed
	}
	if snapLSN > 0 {
		if s.wal != nil && snapLSN > s.DurableLSN() {
			s.applyMu.Unlock()
			return fmt.Errorf("%w: kv snap lsn %d exceeds durable wal lsn %d", ErrCatchupAborted, snapLSN, s.DurableLSN())
		}
		if err := s.persistAndCommitLocked(snapLSN); err != nil {
			s.applyMu.Unlock()
			return err
		}
	}
	eng := s.eng
	s.applyMu.Unlock()

	if eng == nil {
		return engine.ErrEngineClosed
	}
	if _, err := eng.Flush(); err != nil {
		return err
	}
	return ctx.Err()
}

// PinSnapshot creates and pins a point-in-time snapshot of the engine up to
// snapLSN and returns its files and idempotent unpin function.
func (s *KVShard) PinSnapshot(snapLSN uint64) ([]SnapshotFile, func(), error) {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()

	if s.closed.Load() {
		return nil, nil, engine.ErrEngineClosed
	}
	if s.eng == nil {
		return nil, nil, engine.ErrEngineClosed
	}
	if snapLSN > 0 && s.commitTracking.Load() && s.committedLSN.Load() < snapLSN {
		return nil, nil, fmt.Errorf("%w: kv committed lsn %d < snap lsn %d", ErrCatchupAborted, s.committedLSN.Load(), snapLSN)
	}
	if snapLSN > 0 {
		if err := s.persistAndCommitLocked(snapLSN); err != nil {
			return nil, nil, err
		}
	}
	if engLSN := s.eng.AppliedLSN(); engLSN > snapLSN {
		return nil, nil, fmt.Errorf("%w: kv engine applied lsn %d exceeds snap lsn %d", ErrCatchupAborted, engLSN, snapLSN)
	}
	return s.backend.PinSnapshot(s.eng, snapLSN)
}

// ReadSnapshotChunk reads a chunk from a pinned snapshot file.
func (s *KVShard) ReadSnapshotChunk(family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	if s.closed.Load() {
		return 0, engine.ErrEngineClosed
	}
	return s.backend.ReadSnapshotChunk(family, name, off, buf)
}

// WipeForInstall durably writes install.inprogress, marks NeedsCatchup, closes
// the local engine, and wipes local engine files to prepare for chunk transfer.
func (s *KVShard) WipeForInstall() error {
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	s.fenced.Store(true)
	s.broadcastCommitWaiters()
	s.stageMu.Lock()
	s.stageMu.Unlock() //nolint:staticcheck // intentional barrier draining in-flight WAL staging

	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}

	if err := s.backend.WriteInstallMarker(); err != nil {
		return err
	}
	s.needsCatchup.Store(true)
	s.installing.Store(true)

	if s.eng != nil {
		if err := s.eng.Close(); err != nil {
			s.installing.Store(false)
			return err
		}
		s.eng = nil
	}
	if err := s.backend.WipeForInstall(); err != nil {
		s.installing.Store(false)
		return err
	}
	s.appliedLSN.Store(0)
	s.committedLSN.Store(0)
	s.walLastLSN.Store(0)
	return nil
}

// WriteSnapshotChunk writes one chunk of a snapshot file during install. Safe
// for concurrent calls on different files.
func (s *KVShard) WriteSnapshotChunk(family SnapshotFileFamily, name string, off int64, data []byte) error {
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if !s.installing.Load() {
		return errors.New("cluster: kv snapshot install is not active")
	}
	return s.backend.WriteSnapshotChunk(family, name, off, data)
}

// FinalizeSnapshotFile durably finalizes one snapshot file during install
// (including zero-byte marker and log files).
func (s *KVShard) FinalizeSnapshotFile(family SnapshotFileFamily, name string) error {
	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if !s.installing.Load() {
		return errors.New("cluster: kv snapshot install is not active")
	}
	return s.backend.FinalizeSnapshotFile(family, name)
}

// ResetFromSnapshot atomically installs the downloaded snapshot, resets the
// shard's WAL anchor to (term, snapLSN, prefixHash), rebuilds the kvstore.Table
// on the newly opened engine, and removes install.inprogress.
func (s *KVShard) ResetFromSnapshot(term, snapLSN, prefixHash uint64) error {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()

	if s.closed.Load() {
		return engine.ErrEngineClosed
	}
	if !s.installing.Load() {
		return errors.New("cluster: kv reset from snapshot without active install")
	}

	newEng, err := s.backend.CommitInstall(snapLSN)
	if err != nil {
		return err
	}
	if engLSN := newEng.AppliedLSN(); engLSN > snapLSN {
		_ = newEng.Close()
		return fmt.Errorf("cluster: installed kv snapshot applied lsn %d exceeds snap lsn %d", engLSN, snapLSN)
	}

	if s.wal != nil {
		if err := s.wal.AppendShardReset(s.shardID, term, snapLSN, prefixHash); err != nil {
			_ = newEng.Close()
			return err
		}
		if snapLSN > 0 {
			if err := s.wal.PersistCommittedLSN(s.shardID, snapLSN); err != nil {
				_ = newEng.Close()
				return err
			}
		}
	}
	if s.walCoord != nil {
		var resetCkpt uint64
		if snapLSN > 0 {
			resetCkpt = clampCheckpointLSN(snapLSN)
		}
		s.walCoord.ResetShardCheckpoint(s.shardID, resetCkpt)
	}

	newTbl, err := s.newTable(newEng)
	if err != nil {
		_ = newEng.Close()
		return err
	}
	if snapLSN > 0 {
		if err := newTbl.Commit(snapLSN); err != nil {
			_ = newEng.Close()
			return err
		}
	}

	if err := s.backend.RemoveInstallMarker(); err != nil {
		_ = newEng.Close()
		return err
	}

	s.eng = newEng
	s.table.Store(newTbl)
	s.term.Store(term)
	s.appliedLSN.Store(snapLSN)
	s.committedLSN.Store(snapLSN)
	s.walLastLSN.Store(snapLSN)
	s.installing.Store(false)
	s.needsCatchup.Store(false)
	s.broadcastCommitWaiters()
	return nil
}

// AbortSnapshotInstall cleans up an aborted snapshot install while keeping
// install.inprogress and NeedsCatchup latched.
func (s *KVShard) AbortSnapshotInstall() {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()

	if !s.installing.Load() {
		return
	}
	s.backend.AbortInstall()
	s.installing.Store(false)
	s.needsCatchup.Store(true)

	if !s.closed.Load() && s.eng == nil {
		if eng, err := s.backend.Open(); err == nil {
			if tbl, tErr := s.newTable(eng); tErr == nil {
				s.eng = eng
				s.table.Store(tbl)
			} else {
				_ = eng.Close()
			}
		}
	}
}

// Close fences the shard, drains in-flight staging and reclaim passes, closes
// the backing engine and snapshotter, and unregisters the shard from the WAL
// coordinator without closing the shared WAL.
func (s *KVShard) Close() error {
	s.fenced.Store(true)
	s.broadcastCommitWaiters()
	s.stageMu.Lock()
	s.stageMu.Unlock() //nolint:staticcheck // intentional barrier draining in-flight WAL staging

	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()

	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}

	var firstErr error
	if s.eng != nil {
		if err := s.eng.Close(); err != nil {
			firstErr = err
		}
		s.eng = nil
	}
	if err := s.backend.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	if s.walCoord != nil {
		s.walCoord.UnregisterShard(s.shardID)
	}
	return firstErr
}
