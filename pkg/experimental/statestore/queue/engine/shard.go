package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// DefaultQueueRecordType is the default WAL RecordType used by queue.Shard
// when ShardOptions.RecordType is zero.
const DefaultQueueRecordType wal.RecordType = wal.RecQueueOp

// SnapshotFileFamily selects the file family within a 2-family catchup snapshot
// (matching cluster.SnapshotFileFamily).
type SnapshotFileFamily uint8

const (
	// SnapshotFamilyBlock files belong to ColdQueueStore (0x10/0x11/0x12/0x13 blocks).
	SnapshotFamilyBlock SnapshotFileFamily = iota
	// SnapshotFamilyAux files belong to ColdIndex (e.g. PebbleColdIndex SSTs/MANIFEST).
	SnapshotFamilyAux
)

// SnapshotFile describes one pinned file in a queue.Shard catchup snapshot.
type SnapshotFile struct {
	Family     SnapshotFileFamily
	Name       string
	Size       int64
	BlockID    uint32
	BlockType  coldqueue.BlockType
	BlockEpoch uint64
}

const (
	// SnapshotEngineTagColdIndex is the snapshot engine tag returned when a
	// Shard is backed by ODirectFIFOWheelStore and PebbleColdIndex.
	SnapshotEngineTagColdIndex = "coldqueue-odirect+pebbleidx/v1"
	// SnapshotEngineTagODirectMemIdx is returned when a Shard is backed by
	// ODirectFIFOWheelStore and MemColdIndex.
	SnapshotEngineTagODirectMemIdx = "coldqueue-odirect+memidx/v1"
	// SnapshotEngineTagMemMemIdx is returned when a Shard is backed by an
	// in-memory cold store and MemColdIndex (test stores).
	SnapshotEngineTagMemMemIdx = "coldqueue-mem+memidx/v1"
)

type shardSnapPin struct {
	coldPinID uint64
	idxPinID  uint64
	hasIdxPin bool
	snapLSN   uint64
	unpin     func()
}

// ShardOptions configures a queue.Shard lifecycle owner connecting a *wal.WAL,
// optional *wal.NodeWALCoordinator, *queue.Table, and coldqueue.ColdQueueStore.
type ShardOptions struct {
	ShardID    uint32
	VShard     coldqueue.VShardID
	WAL        *wal.WAL
	WALCoord   *wal.NodeWALCoordinator
	Cold       coldqueue.ColdQueueStore
	ColdIndex  ColdIndex
	Clock      sys.Clock
	Observer   queue.ReadyObserver
	RecordType wal.RecordType
	Term       uint64

	StartFenced bool
	// CommitTracking makes Log.Finish wait for external AdvanceCommit calls
	// (replicated quorum commit mode) instead of auto-committing on local WAL
	// durability.
	CommitTracking bool
	// StageOnly makes Log.Finish return after local WAL durability without
	// advancing commit (useful for deterministic pipeline/truncation tests).
	StageOnly bool
	// AutoPersist makes single-node auto-commit also call PersistCommit during
	// Log.Finish. When false (default), Finish promotes volatile DRAM via
	// AdvanceCommit with zero wal.ckpt I/O.
	AutoPersist bool
	// AutoPersistInWAL commits standalone mutations with their WAL batch.
	// it also enables AutoPersist so recovery can persist older WAL records.
	AutoPersistInWAL bool

	// DeferApply enables off-ack-path follower apply: ApplyReplicatedWithCommit
	// checks CanAdmitReplicatedBatch before WAL append, never fails on
	// transient ErrArenaFull, and delegates arena-full persist+spill recovery
	// to a per-shard background applier goroutine.
	DeferApply bool
	// OnOverlayPressure is called (non-blocking) when overlay usage reaches
	// OverlayPressureBytes or CanAdmitReplicatedBatch rejects a batch.
	OnOverlayPressure func()
	// OverlayPressureBytes sets the threshold for OnOverlayPressure. Defaults
	// to half of OverlayBytes (or DefaultOverlayBytes/2).
	OverlayPressureBytes int64
	// LeaseTokenPrefix overrides the upper 20-bit ShardID prefix embedded in
	// lease tokens. When 0 and ShardID > 0, defaults to
	// LeaseTokenPrefixForShard(ShardID).
	LeaseTokenPrefix uint64

	// Table tuning options forwarded to NewTable.
	OverlayBytes               int64
	MaxHotDRAMBytes            int64
	ArenaMaxBytes              int64
	// FinalizePoolMaxBytes caps the dedicated 64-byte off-heap finalize slab
	// pool (0 = DefaultFinalizePoolMaxBytes (16 MiB), < 0 = unlimited).
	FinalizePoolMaxBytes       int64
	MaxKHot                    int
	MinKHot                    int
	AllowZeroMinKHot           bool
	L0SlotMaxBytes             int64
	MaxParkTTLMS            int64
	DefaultProvisionalTTLMS    int64
	DefaultLeaseTTLMS          int64
	PoisonOnFree               bool
	DisableColdPointerEviction bool
	DisableColdRunEviction     bool
	ColdRunEvictBatchSize      int
	ShallowColdMaxBytes        int64
	DisableShallowColdFIFO     bool
}

// Shard is the single lifecycle owner for one queue shard, owning its *wal.WAL
// binding, optional *wal.NodeWALCoordinator registration, *Table, and
// coldqueue.ColdQueueStore.
//
// Locking follows pkg/statestore/internal/lockrank/ranks.go strictly:
//
//	QueueReclaim (reclaimMu) < QueueApply (applyMu) < Table.coldGateMu (QueueColdGate)
//	< Table.cmu (QueueCommit) < Table stripes/inProg/tracker/l0/qmu < QueueStage (stageMu)
//	< QueueCold < ... < QueueApplyState (30) .. QueueSnapPins (35).
type Shard struct {
	shardID              uint32
	vshard               coldqueue.VShardID
	clock                sys.Clock
	wal                  *wal.WAL
	walCoord             *wal.NodeWALCoordinator
	cold                 coldqueue.ColdQueueStore
	coldIdx              ColdIndex
	recordType           wal.RecordType
	baseOpts             TableOptions
	deferApply           bool
	onOverlayPressure    func()
	overlayPressureBytes int64

	reclaimMu lockrank.Mutex[lockrank.QueueReclaim]
	applyMu   lockrank.Mutex[lockrank.QueueApply]
	stageMu   lockrank.RWMutex[lockrank.QueueStage]

	// Leaf locks (ranks 30..35): never held while calling into Table or lower ranks.
	applyStateMu    lockrank.Mutex[lockrank.QueueApplyState]
	applyCond       *sync.Cond
	opPauseCount    int
	opActive        int
	applyPauseCount int
	applyInFlight   int
	fatalErr        error
	flushErr        error
	flushPending    *flushPendingWait

	commitWaitMu lockrank.Mutex[lockrank.QueueCommitWait]
	commitWaitCh chan struct{}

	unfenceMu     lockrank.Mutex[lockrank.QueueUnfence]
	fenceCh       chan struct{}
	fenceChClosed bool
	escalating    bool          // true while EscalateStuckFenced writes the install marker off unfenceMu
	escalateDone  chan struct{} // closed when an in-flight EscalateStuckFenced completes

	hookMu  lockrank.RWMutex[lockrank.QueueHook]
	repHook ReplicationHook

	waiterMu   lockrank.RWMutex[lockrank.QueueWaiter]
	readWaiter ReadCommitWaiter

	snapPinsMu    lockrank.Mutex[lockrank.QueueSnapPins]
	nextSnapPinID uint64
	snapPins      map[uint64]shardSnapPin

	applyWakeCh   chan struct{}
	applyStopCh   chan struct{}
	applyDoneCh   chan struct{}
	applyStopOnce sync.Once
	applyPaused   atomic.Int32
	flushWG       sync.WaitGroup

	table    atomic.Pointer[Table]
	tableGen atomic.Uint64

	term                atomic.Uint64
	stageGen            atomic.Uint64
	resetGen            atomic.Uint64
	committedLSN        atomic.Uint64
	lastCheckpointLSN   atomic.Uint64
	walLastLSN          atomic.Uint64
	unfenceAppliedFloor atomic.Uint64

	commitTracking   atomic.Bool
	stageOnly        atomic.Bool
	autoPersist      atomic.Bool
	autoPersistInWAL bool
	fenced           atomic.Bool
	replicaOnly      atomic.Bool
	needsCatchup     atomic.Bool
	walForgotten     atomic.Bool
	installing       atomic.Bool
	closing          atomic.Bool
	closed           atomic.Bool
	// applyStalled is true while the background applier is stalled on
	// transient cold index read errors.  runApplier clears it on exit.
	applyStalled atomic.Bool
}

var _ Log = (*Shard)(nil)

// OpenShard opens a queue.Shard, checks for leftover install markers or WAL
// external loss (persisting the install marker BEFORE wiping/quarantining cold
// blocks), recovers cold storage, restores the latest 0x13 checkpoint into the
// Table, and replays durable WAL records strictly above ckptLSN.
func OpenShard(ctx context.Context, opts ShardOptions) (*Shard, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.OverlayPressureBytes < 0 {
		return nil, fmt.Errorf("statestore/queue: negative OverlayPressureBytes: %w", queue.ErrInvalidArg)
	}
	var leaseTokenPrefix uint64
	if opts.LeaseTokenPrefix != 0 {
		if opts.LeaseTokenPrefix&queue.LeaseTokenSeqMask != 0 {
			return nil, fmt.Errorf("statestore/queue: LeaseTokenPrefix %#x has non-zero sequence bits: %w", opts.LeaseTokenPrefix, queue.ErrInvalidArg)
		}
		leaseTokenPrefix = opts.LeaseTokenPrefix
	} else if opts.ShardID > 0 {
		if uint64(opts.ShardID) > queue.MaxLeaseTokenShardID {
			return nil, fmt.Errorf("statestore/queue: shardID %d exceeds MaxLeaseTokenShardID (%d): %w", opts.ShardID, queue.MaxLeaseTokenShardID, queue.ErrInvalidArg)
		}
		leaseTokenPrefix = queue.LeaseTokenPrefixForShard(opts.ShardID)
	}

	overlayLimit := opts.OverlayBytes
	if overlayLimit == 0 {
		overlayLimit = DefaultOverlayBytes
	}
	pressureBytes := opts.OverlayPressureBytes
	if pressureBytes == 0 {
		pressureBytes = overlayLimit / 2
	}

	clk := opts.Clock
	if clk == nil {
		clk = sys.NewRealClock()
	}
	w := opts.WAL
	if w == nil && opts.WALCoord != nil {
		w = opts.WALCoord.WAL()
	}
	recType := opts.RecordType
	if recType == 0 {
		recType = DefaultQueueRecordType
	}

	fenceCh := make(chan struct{})
	fenceChClosed := false
	if opts.StartFenced {
		close(fenceCh)
		fenceChClosed = true
	}

	s := &Shard{
		shardID:              opts.ShardID,
		vshard:               opts.VShard,
		clock:                clk,
		wal:                  w,
		walCoord:             opts.WALCoord,
		cold:                 opts.Cold,
		coldIdx:              opts.ColdIndex,
		recordType:           recType,
		deferApply:           opts.DeferApply,
		onOverlayPressure:    opts.OnOverlayPressure,
		overlayPressureBytes: pressureBytes,
		autoPersistInWAL:     opts.AutoPersistInWAL,
		commitWaitCh:         make(chan struct{}),
		fenceCh:              fenceCh,
		fenceChClosed:        fenceChClosed,
		snapPins:             make(map[uint64]shardSnapPin),
		baseOpts: TableOptions{
			VShard:                  opts.VShard,
			Clock:                   clk,
			Cold:                    opts.Cold,
			ColdIndex:               opts.ColdIndex,
			Observer:                opts.Observer,
			OverlayBytes:               opts.OverlayBytes,
			MaxHotDRAMBytes:            opts.MaxHotDRAMBytes,
			ArenaMaxBytes:              opts.ArenaMaxBytes,
			FinalizePoolMaxBytes:       opts.FinalizePoolMaxBytes,
			MaxKHot:                    opts.MaxKHot,
			MinKHot:                    opts.MinKHot,
			AllowZeroMinKHot:           opts.AllowZeroMinKHot,
			L0SlotMaxBytes:             opts.L0SlotMaxBytes,
			MaxParkTTLMS:            opts.MaxParkTTLMS,
			DefaultProvisionalTTLMS: opts.DefaultProvisionalTTLMS,
			DefaultLeaseTTLMS:       opts.DefaultLeaseTTLMS,
			LeaseTokenPrefix:           leaseTokenPrefix,
			PoisonOnFree:               opts.PoisonOnFree,
			DisableColdPointerEviction: opts.DisableColdPointerEviction,
			DisableColdRunEviction:     opts.DisableColdRunEviction,
			ColdRunEvictBatchSize:      opts.ColdRunEvictBatchSize,
			ShallowColdMaxBytes:        opts.ShallowColdMaxBytes,
			DisableShallowColdFIFO:     opts.DisableShallowColdFIFO,
		},
	}
	s.applyCond = sync.NewCond(&s.applyStateMu)
	s.commitTracking.Store(opts.CommitTracking)
	s.stageOnly.Store(opts.StageOnly)
	s.autoPersist.Store(opts.AutoPersist || opts.AutoPersistInWAL)
	s.fenced.Store(opts.StartFenced)
	if opts.Term > 0 {
		s.term.Store(opts.Term)
	} else {
		s.term.Store(1)
	}

	if s.walCoord != nil {
		s.walCoord.RegisterShard(s.shardID)
	}
	if err := s.openAndRecover(ctx); err != nil {
		if tbl := s.table.Swap(nil); tbl != nil {
			_ = tbl.Close()
		}
		if s.walCoord != nil {
			s.walCoord.UnregisterShard(s.shardID)
		}
		return nil, err
	}
	if s.deferApply {
		s.applyWakeCh = make(chan struct{}, 1)
		s.applyStopCh = make(chan struct{})
		s.applyDoneCh = make(chan struct{})
		go s.runApplier()
	}
	return s, nil
}

type shardTableObserver struct {
	s   *Shard
	gen uint64
	obs queue.ReadyObserver
}

func (o *shardTableObserver) active() bool {
	return o.s.tableGen.Load() == o.gen && !o.s.replicaOnly.Load() && !o.s.closed.Load()
}

func (o *shardTableObserver) OnPointerReady(ptr queue.PointerKey, minAtMS int64, count int64) {
	if o.active() {
		o.obs.OnPointerReady(ptr, minAtMS, count)
	}
}

func (o *shardTableObserver) OnPointerEmpty(ptr queue.PointerKey) {
	if o.active() {
		o.obs.OnPointerEmpty(ptr)
	}
}

func (o *shardTableObserver) OnPointerParked(ptr queue.PointerKey, wakeAtMS int64) {
	if o.active() {
		o.obs.OnPointerParked(ptr, wakeAtMS)
	}
}

func (o *shardTableObserver) NotifyExternalReady() {
	if o.active() {
		if n, ok := o.obs.(readyExternalNotifier); ok {
			n.NotifyExternalReady()
		}
	}
}

type shardTableEventObserver struct {
	shardTableObserver
	ev queue.ReadyEventObserver
}

func (o *shardTableEventObserver) OnReadyEvent(ev queue.ReadyEvent) {
	if o.active() {
		o.ev.OnReadyEvent(ev)
	}
}

func wrapShardTableObserver(s *Shard, gen uint64, obs queue.ReadyObserver) queue.ReadyObserver {
	base := shardTableObserver{s: s, gen: gen, obs: obs}
	if evo, ok := obs.(queue.ReadyEventObserver); ok {
		return &shardTableEventObserver{
			shardTableObserver: base,
			ev:                 evo,
		}
	}
	return &base
}

func (s *Shard) newTable() (*Table, error) {
	opts := s.baseOpts
	opts.Log = s
	if opts.Observer != nil {
		gen := s.tableGen.Add(1)
		opts.Observer = wrapShardTableObserver(s, gen, opts.Observer)
	}
	return NewTable(opts)
}

func (s *Shard) enterCatchupEmptyLocked() error {
	s.needsCatchup.Store(true)
	s.fenced.Store(true)
	s.closeFenceCh()
	s.resetGen.Add(1)
	s.stageGen.Add(1)
	s.clearHealthErrors()

	if s.cold != nil {
		// WipeForInstall writes/preserves the durable install marker FIRST
		// before removing local block files.
		if err := s.cold.WipeForInstall(); err != nil {
			return err
		}
	}
	if s.coldIdx != nil {
		_ = s.coldIdx.WipeForInstall()
		_ = s.coldIdx.AbortSnapshotInstall()
	}
	if s.wal != nil {
		if err := s.wal.AppendShardReset(s.shardID, 0, 0, 0); err != nil {
			return err
		}
	}
	if s.walCoord != nil {
		s.walCoord.ResetShardCheckpoint(s.shardID, 0)
	}

	tbl, err := s.newTable()
	if err != nil {
		return err
	}
	if old := s.table.Swap(tbl); old != nil {
		_ = old.Close()
	}
	s.committedLSN.Store(0)
	s.lastCheckpointLSN.Store(0)
	s.walLastLSN.Store(0)
	s.unfenceAppliedFloor.Store(0)
	s.broadcastCommitWaiters()
	return nil
}

func (s *Shard) openAndRecover(ctx context.Context) error {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()

	// 1. Marker check: distinguish a crash mid-quarantine (quarantine marker
	// present) from a crash mid-snapshot-install (only install marker present).
	hasQuarMarker := false
	if qm, ok := s.cold.(coldQuarantineMarker); ok {
		hasQuarMarker = qm.HasQuarantineMarker()
	}
	if hasQuarMarker || (s.cold != nil && s.cold.HasInstallMarker()) {
		return s.handleMarkedStartupLocked(ctx, hasQuarMarker)
	}

	// 2. Recover ColdQueueStore if present.
	var (
		ckptData    coldqueue.CheckpointData
		hasCkpt     bool
		ckptLSN     uint64
		coldHighLSN uint64
	)
	if s.cold != nil {
		if err := s.cold.Recover(ctx); err != nil {
			return err
		}
		if s.cold.NeedsCatchup() || s.cold.HasInstallMarker() {
			hasQM := false
			if qm, ok := s.cold.(coldQuarantineMarker); ok {
				hasQM = qm.HasQuarantineMarker()
			}
			return s.handleMarkedStartupLocked(ctx, hasQM)
		}
		coldMax := s.cold.MaxPersistedLSN()
		ckptData, hasCkpt = s.cold.LatestCheckpoint(s.vshard)
		if hasCkpt {
			ckptLSN = ckptData.CheckpointLSN
		}
		coldHighLSN = max(coldMax, ckptLSN)
	}
	idxEpoch := uint64(0)
	if s.coldIdx != nil {
		idxEpoch = s.coldIdx.MaxWrittenEpoch()
	}

	// 3. Flush WAL and check for WAL external loss or missing WAL prefix.
	var (
		walSt    wal.ShardState
		walCkpt  uint64
		hasReset bool
		rstAnc   wal.Record
	)
	if s.wal != nil {
		if err := s.wal.Flush(); err != nil {
			return err
		}
		walSt, _ = s.wal.ShardState(s.shardID)
		walCkpt = s.wal.Checkpoint(s.shardID)
		rstAnc, hasReset = s.wal.ShardResetAnchor(s.shardID)

		// Local data ahead of the WAL (WAL external loss): cold storage has
		// persisted records above walSt.DurableLSN, or the WAL was wiped
		// (DurableLSN == 0) while a non-empty ColdIndex exists on disk.
		// Write BOTH the durable install marker AND quarantine marker FIRST,
		// quarantine both cold and coldIdx, remove the quarantine marker, then
		// enter catchup empty so a crash mid-quarantine unconditionally
		// completes quarantine on reopen even when walSt.DurableLSN > 0.
		if (s.cold != nil && coldHighLSN > walSt.DurableLSN) || (walSt.DurableLSN == 0 && idxEpoch > 0) {
			if s.cold != nil {
				if err := s.cold.WriteInstallMarker(); err != nil {
					return err
				}
				if qm, ok := s.cold.(coldQuarantineMarker); ok {
					if err := qm.WriteQuarantineMarker(); err != nil {
						return err
					}
				}
			}
			if err := s.quarantineLocalLocked(coldHighLSN, walSt.DurableLSN); err != nil {
				return err
			}
			if qm, ok := s.cold.(coldQuarantineMarker); ok {
				if err := qm.RemoveQuarantineMarker(); err != nil {
					return err
				}
			}
			return s.enterCatchupEmptyLocked()
		}

		// Missing WAL prefix (local data behind the WAL): wipe without
		// quarantine and enter catchup.
		wantFrom := ckptLSN + 1
		if walCkpt > wantFrom || (hasReset && rstAnc.LSN > ckptLSN) {
			if s.cold != nil {
				if err := s.cold.WriteInstallMarker(); err != nil {
					return err
				}
			}
			return s.enterCatchupEmptyLocked()
		}
	}

	// 4. Prune any post-checkpoint cold writes (blocks, 0x11 shared slots, or
	//    trailing 0x10/0x12 pages flushed after the winning checkpoint — or all
	//    data blocks when no checkpoint exists yet) so ColdQueueStore matches
	//    the exact checkpoint cut restored below before WAL replay runs.
	if pruner, ok := s.cold.(coldqueue.CheckpointCutPruner); ok {
		if err := pruner.PruneToCheckpoint(ctx, s.vshard); err != nil {
			return err
		}
	}

	// 5. Build Table and restore latest 0x13 checkpoint.
	tbl, err := s.newTable()
	if err != nil {
		return err
	}
	if hasCkpt {
		if err := tbl.restoreFromCheckpointUnlocked(ckptData); err != nil {
			_ = tbl.Close()
			return err
		}
		s.lastCheckpointLSN.Store(ckptLSN)
		s.committedLSN.Store(ckptLSN)
		s.walLastLSN.Store(ckptLSN)
	} else if s.coldIdx != nil {
		// Abort any pre-crash uncommitted ColdIndex spill epochs before WAL replay.
		tbl.reconcileColdIndexOnOpenLocked(0, nil)
	}

	// 6. Bounded WAL replay strictly > ckptLSN, incrementally committing,
	//    persisting, and spilling for headroom every overlayBudget/2 or
	//    arenaMax*3/4 bytes so large WALs never exhaust DRAM during startup.
	if s.wal != nil {
		if walSt.LastTerm > s.term.Load() {
			s.term.Store(walSt.LastTerm)
		}
		fromLSN := ckptLSN + 1
		maxSeen := max(walSt.DurableLSN, ckptLSN)

		initPersisted := max(s.wal.PersistedCommittedLSN(s.shardID), ckptLSN)
		if initPersisted > maxSeen {
			initPersisted = maxSeen
		}
		tbl.SetPersistedCommitLSN(initPersisted)

		var replayCommitCap uint64
		if !s.commitTracking.Load() && !s.stageOnly.Load() {
			replayCommitCap = math.MaxUint64
		} else {
			c := max(s.wal.CommittedLSN(s.shardID), initPersisted)
			if walCkpt > 0 && walCkpt-1 > c {
				c = walCkpt - 1
			}
			replayCommitCap = c
		}

		overlayFlushThreshold := tbl.OverlayBudget() / 2
		if overlayFlushThreshold <= 0 {
			overlayFlushThreshold = DefaultOverlayBytes / 2
		}
		arenaFlushThreshold := tbl.ArenaMaxBytes() * 3 / 4

		drainReplayUpTo := func(limit uint64) error {
			if limit == 0 || limit <= tbl.AppliedLSN() {
				return nil
			}
			for {
				prevApplied := tbl.AppliedLSN()
				err := tbl.Commit(limit)
				if err == nil {
					if arenaFlushThreshold > 0 && tbl.replaySpillPressureBytes() >= arenaFlushThreshold && s.cold != nil {
						persistTarget := min(limit, maxSeen)
						if persistTarget > 0 {
							if pErr := s.wal.PersistCommittedLSN(s.shardID, persistTarget); pErr != nil {
								return pErr
							}
							tbl.SetPersistedCommitLSN(s.wal.PersistedCommittedLSN(s.shardID))
						}
						if sErr := tbl.spillForArenaHeadroom(); sErr != nil && isFatalShardError(sErr) {
							return sErr
						}
					}
					return nil
				}
				if !errors.Is(err, queue.ErrArenaFull) || s.cold == nil {
					return err
				}
				persistTarget := min(limit, maxSeen)
				if persistTarget > 0 {
					if pErr := s.wal.PersistCommittedLSN(s.shardID, persistTarget); pErr != nil {
						return pErr
					}
					tbl.SetPersistedCommitLSN(s.wal.PersistedCommittedLSN(s.shardID))
				}
				if sErr := tbl.spillForArenaHeadroomForApply(); sErr != nil && isFatalShardError(sErr) {
					return sErr
				}
				if err2 := tbl.Apply(limit); err2 == nil {
					return nil
				} else if !errors.Is(err2, queue.ErrArenaFull) {
					return err2
				}
				if tbl.AppliedLSN() <= prevApplied {
					return queue.ErrArenaFull
				}
			}
		}

		if err := s.wal.ReplayShard(s.shardID, fromLSN, func(rec wal.Record) error {
			if rec.Term > s.term.Load() {
				s.term.Store(rec.Term)
			}
			if rec.LSN > maxSeen {
				maxSeen = rec.LSN
			}
			switch rec.Type {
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
				tbl.SetLastLSN(rec.LSN)
			case s.recordType:
				if err := tbl.AddReplicated(rec.LSN, rec.Payload); err != nil {
					return err
				}
			default:
				tbl.SetLastLSN(rec.LSN)
			}

			if rec.LSN <= replayCommitCap {
				overOverlay := overlayFlushThreshold > 0 && tbl.OverlayBytes() >= overlayFlushThreshold
				overArena := arenaFlushThreshold > 0 && tbl.replaySpillPressureBytes() >= arenaFlushThreshold
				if overOverlay || overArena {
					if err := drainReplayUpTo(rec.LSN); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			_ = tbl.Close()
			return err
		}

		s.walLastLSN.Store(maxSeen)

		persisted := max(s.wal.PersistedCommittedLSN(s.shardID), ckptLSN)
		if persisted > maxSeen {
			persisted = maxSeen
		}
		tbl.SetPersistedCommitLSN(persisted)

		var initCommit uint64
		if !s.commitTracking.Load() && !s.stageOnly.Load() {
			initCommit = maxSeen
		} else {
			c := s.wal.CommittedLSN(s.shardID)
			if walCkpt > 0 && walCkpt-1 > c {
				c = walCkpt - 1
			}
			if persisted > c {
				c = persisted
			}
			if c > maxSeen {
				c = maxSeen
			}
			initCommit = c
		}

		if initCommit > 0 {
			if err := drainReplayUpTo(initCommit); err != nil {
				_ = tbl.Close()
				return err
			}
			s.committedLSN.Store(initCommit)
			s.wal.RecordCommittedLSN(s.shardID, initCommit)
			if !s.commitTracking.Load() && !s.stageOnly.Load() && s.autoPersist.Load() && initCommit > s.wal.PersistedCommittedLSN(s.shardID) {
				if err := s.wal.PersistCommittedLSN(s.shardID, initCommit); err != nil {
					_ = tbl.Close()
					return err
				}
				tbl.SetPersistedCommitLSN(initCommit)
			}
		}

		if s.walCoord != nil && ckptLSN > 0 {
			s.walCoord.UpdateCheckpoint(s.shardID, clampQueueCheckpointLSN(ckptLSN))
		}
	}

	s.table.Store(tbl)
	return nil
}

// Table returns the shard's active *Table.
func (s *Shard) Table() *Table {
	return s.table.Load()
}

// HasMaterializablePendingFinalizes reports whether the active Table has
// pending finalize jobs ready to materialize while pinning the Table against
// concurrent snapshot installs and Close without blocking on paused ops.
func (s *Shard) HasMaterializablePendingFinalizes() bool {
	if s.closed.Load() || s.closing.Load() {
		return false
	}
	var ready bool
	_ = s.withTablePinned(false, func(tbl *Table) error {
		ready = tbl.HasMaterializablePendingFinalizes()
		return nil
	})
	return ready
}

// ListPointers delegates active pointer enumeration to the shard's active Table
// while pinning the Table against concurrent snapshot installs and Close.
func (s *Shard) ListPointers(scope queue.ScopePath, level uint8) []queue.PointerSummary {
	out, _ := s.ListPointersErr(scope, level)
	return out
}

// ListPointersErr delegates active pointer enumeration to the shard's active
// Table and surfaces ColdIndex read errors instead of returning partial results.
func (s *Shard) ListPointersErr(scope queue.ScopePath, level uint8) ([]queue.PointerSummary, error) {
	var out []queue.PointerSummary
	err := s.WithTable(func(tbl *Table) error {
		var lErr error
		out, lErr = tbl.ListPointersErr(scope, level)
		return lErr
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ScopeStatsErr delegates scope stats aggregation to the shard's active Table
// and surfaces ColdIndex read errors instead of returning partial counts.
func (s *Shard) ScopeStatsErr(scope queue.ScopePath, level uint8) (queue.ScopeStatsResp, error) {
	var out queue.ScopeStatsResp
	err := s.WithTable(func(tbl *Table) error {
		var sErr error
		out, sErr = tbl.ScopeStatsErr(scope, level)
		return sErr
	})
	if err != nil {
		return queue.ScopeStatsResp{}, err
	}
	return out, nil
}

// InspectBucket delegates point bucket inspection to the shard's active Table
// while pinning the Table against concurrent snapshot installs and Close.
func (s *Shard) InspectBucket(ptr queue.PointerKey) (queue.BucketInspection, bool) {
	var (
		insp  queue.BucketInspection
		found bool
	)
	if err := s.WithTable(func(tbl *Table) error {
		insp, found = tbl.InspectBucket(ptr)
		return nil
	}); err != nil {
		return queue.BucketInspection{}, false
	}
	return insp, found
}

// GetItem delegates point item lookup to the shard's active Table.
func (s *Shard) GetItem(ctx context.Context, itemIDHash queue.ItemKey) (queue.StoredItem, error) {
	return s.GetItemByReq(ctx, queue.GetItemReq{ItemIDHash: itemIDHash})
}

// GetItemByReq delegates point item lookup to the shard's active Table while
// pinning the Table against concurrent snapshot installs and Close.
func (s *Shard) GetItemByReq(ctx context.Context, req queue.GetItemReq) (queue.StoredItem, error) {
	var item queue.StoredItem
	err := s.WithTable(func(tbl *Table) error {
		var gErr error
		item, gErr = tbl.GetItemByReq(ctx, req)
		return gErr
	})
	return item, err
}

// InspectItem delegates point item position & ETA inspection to the shard's active Table.
func (s *Shard) InspectItem(ctx context.Context, itemIDHash queue.ItemKey) (queue.ItemInspection, error) {
	return s.InspectItemByReq(ctx, queue.InspectItemReq{ItemIDHash: itemIDHash})
}

// InspectItemByReq delegates point item position & ETA inspection to the
// shard's active Table while pinning the Table against concurrent snapshot
// installs and Close.
func (s *Shard) InspectItemByReq(ctx context.Context, req queue.InspectItemReq) (queue.ItemInspection, error) {
	var insp queue.ItemInspection
	err := s.WithTable(func(tbl *Table) error {
		var iErr error
		insp, iErr = tbl.InspectItemByReq(ctx, req)
		return iErr
	})
	return insp, err
}

// SetStageOnly toggles whether Log.Finish skips automatic commit promotion.
func (s *Shard) SetStageOnly(v bool) {
	s.stageOnly.Store(v)
}

func (s *Shard) isStageOnly() bool {
	return s.stageOnly.Load()
}

// Term returns the shard's current WAL term.
func (s *Shard) Term() uint64 {
	return s.term.Load()
}

// CommittedLSN returns the highest committed LSN recorded on this shard.
func (s *Shard) CommittedLSN() uint64 {
	return s.committedLSN.Load()
}

// LastCheckpointLSN returns the highest durably published 0x13 checkpoint LSN.
func (s *Shard) LastCheckpointLSN() uint64 {
	return s.lastCheckpointLSN.Load()
}

// DurableLSN returns the shard's durable WAL LSN.
func (s *Shard) DurableLSN() uint64 {
	if s.wal == nil {
		return s.walLastLSN.Load()
	}
	return s.wal.ShardDurableLSN(s.shardID)
}

// PersistedCommittedLSN returns the shard's commit watermark from a synced WAL
// batch or wal.ckpt.
func (s *Shard) PersistedCommittedLSN() uint64 {
	if s.wal == nil {
		return s.committedLSN.Load()
	}
	return s.wal.PersistedCommittedLSN(s.shardID)
}

// ============================================================================
// queue.Log implementation (Stage, Finish, WaitCommitted)
// ============================================================================

// Stage appends payload to the shard's WAL under QueueStage and returns its
// staged handle. Rejects writes when closed, fenced, replica-only, awaiting
// catchup, or before pre-unfence committed records have applied to DRAM.
func (s *Shard) Stage(payload []byte) (Staged, error) {
	if s.closed.Load() || s.closing.Load() {
		return Staged{}, queue.ErrClosed
	}
	s.stageMu.RLock()
	if s.closed.Load() || s.closing.Load() {
		s.stageMu.RUnlock()
		return Staged{}, queue.ErrClosed
	}
	if s.clientWritesBlocked() || s.needsCatchup.Load() || s.installing.Load() {
		s.stageMu.RUnlock()
		return Staged{}, queue.ErrFenced
	}
	if tbl := s.table.Load(); tbl == nil || tbl.AppliedLSN() < s.unfenceAppliedFloor.Load() || tbl.LastApplyError() != nil {
		s.stageMu.RUnlock()
		return Staged{}, queue.ErrFenced
	}
	gen := s.stageGen.Load()
	term := s.term.Load()

	if s.wal == nil {
		lsn := s.walLastLSN.Add(1)
		s.stageMu.RUnlock()
		rec := wal.Record{
			Type:    s.recordType,
			ShardID: s.shardID,
			Term:    term,
			LSN:     lsn,
			Payload: bytes.Clone(payload),
		}
		return Staged{
			LSN:    lsn,
			Seq:    gen,
			Record: rec,
		}, nil
	}

	s.ensureWALRegistered()
	forceSync := s.walCoord == nil || s.walCoord.IsAutoSync(s.shardID)
	rec := wal.Record{
		Type:    s.recordType,
		ShardID: s.shardID,
		Term:    term,
		Payload: bytes.Clone(payload),
	}
	var sa wal.StagedAppend
	var err error
	if s.autoPersistInWAL && !s.stageOnly.Load() && !s.commitTracking.Load() {
		sa, err = s.wal.AppendStagedAutoCommit(rec, forceSync)
	} else {
		sa, err = s.wal.AppendStagedSync(rec, forceSync)
	}
	s.stageMu.RUnlock()
	if err != nil {
		return Staged{}, err
	}
	rec.LSN = sa.LSN
	rec.Term = sa.Term
	rec.PrefixHash = sa.PrefixHash
	s.advanceWALLastLSN(sa.LSN)
	return Staged{
		LSN:    sa.LSN,
		Seq:    gen,
		Append: sa,
		Record: rec,
	}, nil
}

// Finish waits for local WAL durability (WaitDurable), invokes any installed
// ReplicationHook / LocalSyncReplicationHook (cloning Payload before handoff),
// and either promotes volatile DRAM via AdvanceCommit or waits for external
// commit confirmation via ReadCommitWaiter / WaitCommitted. Every error after
// staging is wrapped in ErrMutationOutcomeUnknown.
func (s *Shard) Finish(ctx context.Context, st Staged) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if st.LSN == 0 {
		return nil
	}
	wrapUnknown := func(err error) error {
		if err == nil {
			return nil
		}
		if errors.Is(err, queue.ErrMutationOutcomeUnknown) {
			return err
		}
		return fmt.Errorf("%w: %w", queue.ErrMutationOutcomeUnknown, err)
	}
	stale := func() bool {
		return s.stageGen.Load() != st.Seq || s.term.Load() != st.Record.Term
	}
	startResetGen := s.resetGen.Load()
	startTbl := s.table.Load()
	// outcomeKnown reports whether st.LSN has ALREADY been committed and applied
	// into the same Table instance within the same term and reset generation.
	// When true, the mutation's outcome is already deterministically recorded in
	// its overlay record even if the shard fenced concurrently, so Finish returns
	// nil instead of a spurious ErrMutationOutcomeUnknown.
	outcomeKnown := func() bool {
		return startTbl != nil &&
			!s.closed.Load() &&
			!s.closing.Load() &&
			!s.needsCatchup.Load() &&
			!s.installing.Load() &&
			s.resetGen.Load() == startResetGen &&
			s.term.Load() == st.Record.Term &&
			s.table.Load() == startTbl &&
			s.committedLSN.Load() >= st.LSN &&
			startTbl.AppliedLSN() >= st.LSN
	}
	if s.closed.Load() || s.closing.Load() {
		return wrapUnknown(queue.ErrClosed)
	}
	if s.fenced.Load() || stale() {
		if outcomeKnown() {
			return nil
		}
		return wrapUnknown(queue.ErrFenced)
	}
	if err := ctx.Err(); err != nil {
		return wrapUnknown(err)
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
		if lsh, ok := hook.(LocalSyncReplicationHook); ok {
			if err := lsh.OnMutationWithLocalSync(ctx, rec, waitLocal); err != nil {
				if outcomeKnown() {
					return nil
				}
				return wrapUnknown(err)
			}
		} else {
			if err := waitLocal(); err != nil {
				return wrapUnknown(err)
			}
			if err := hook.OnMutation(ctx, rec); err != nil {
				if outcomeKnown() {
					return nil
				}
				return wrapUnknown(err)
			}
		}
		if s.closed.Load() || s.closing.Load() {
			return wrapUnknown(queue.ErrClosed)
		}
		if stale() {
			if outcomeKnown() {
				return nil
			}
			return wrapUnknown(queue.ErrFenced)
		}
		if s.stageOnly.Load() {
			return nil
		}
		if !s.commitTracking.Load() {
			if err := s.finishCommitPrimary(st); err != nil {
				if outcomeKnown() {
					return nil
				}
				return wrapUnknown(err)
			}
		} else {
			if fn := s.getReadCommitWaiter(); fn != nil && s.committedLSN.Load() < st.LSN {
				if err := s.waitCommittedWithGen(ctx, st.LSN, true, st.Seq, st.Record.Term); err != nil {
					if outcomeKnown() {
						return nil
					}
					return wrapUnknown(err)
				}
			} else if s.committedLSN.Load() < st.LSN {
				if err := s.waitCommittedWithGen(ctx, st.LSN, true, st.Seq, st.Record.Term); err != nil {
					if outcomeKnown() {
						return nil
					}
					return wrapUnknown(err)
				}
			}
			if stale() {
				if outcomeKnown() {
					return nil
				}
				return wrapUnknown(queue.ErrFenced)
			}
			if err := s.ensureCommittedApplied(st.LSN); err != nil {
				if outcomeKnown() {
					return nil
				}
				return wrapUnknown(err)
			}
		}
		if stale() {
			if outcomeKnown() {
				return nil
			}
			return wrapUnknown(queue.ErrFenced)
		}
		s.maybeNotifyOverlayPressure()
		return nil
	}

	if err := waitLocal(); err != nil {
		return wrapUnknown(err)
	}
	if s.closed.Load() || s.closing.Load() {
		return wrapUnknown(queue.ErrClosed)
	}
	if s.fenced.Load() || stale() {
		if outcomeKnown() {
			return nil
		}
		return wrapUnknown(queue.ErrFenced)
	}
	if s.stageOnly.Load() {
		return nil
	}
	if s.commitTracking.Load() {
		if err := s.waitCommittedWithGen(ctx, st.LSN, true, st.Seq, st.Record.Term); err != nil {
			if outcomeKnown() {
				return nil
			}
			return wrapUnknown(err)
		}
		if stale() {
			if outcomeKnown() {
				return nil
			}
			return wrapUnknown(queue.ErrFenced)
		}
		if err := s.ensureCommittedApplied(st.LSN); err != nil {
			if outcomeKnown() {
				return nil
			}
			return wrapUnknown(err)
		}
		s.maybeNotifyOverlayPressure()
		return nil
	}

	if err := s.finishCommitPrimary(st); err != nil {
		if outcomeKnown() {
			return nil
		}
		return wrapUnknown(err)
	}
	s.maybeNotifyOverlayPressure()
	return nil
}

func (s *Shard) finishCommitPrimary(st Staged) error {
	sim.BuggifyYield("queue.finish.before_commit")

	// Serialize the fence/stageGen/term check and WAL/shard commit watermark
	// raise against Fence() and TruncateWAL() (which acquire stageMu.Lock()).
	// Because no Table locks are taken under stageMu, concurrent writers do not
	// contend and lockrank order (QueueCommit < QueueStage) is preserved.
	s.stageMu.RLock()
	if s.closed.Load() || s.closing.Load() {
		s.stageMu.RUnlock()
		return queue.ErrClosed
	}
	if s.fenced.Load() || s.stageGen.Load() != st.Seq || s.term.Load() != st.Record.Term {
		s.stageMu.RUnlock()
		return queue.ErrFenced
	}
	if s.needsCatchup.Load() || s.installing.Load() {
		s.stageMu.RUnlock()
		return coldqueue.ErrNeedsCatchup
	}
	var persistedLSN uint64
	if s.autoPersist.Load() {
		// Raise the WAL's durable commit watermark before promoting DRAM so
		// concurrent writes cannot starve checkpoints or race with TruncateWAL.
		// PersistCommittedLSN skips wal.ckpt I/O when the WAL batch already
		// carried the watermark.
		if s.wal != nil {
			if err := s.wal.PersistCommittedLSN(s.shardID, st.LSN); err != nil {
				s.stageMu.RUnlock()
				return err
			}
			persistedLSN = s.wal.PersistedCommittedLSN(s.shardID)
		} else {
			persistedLSN = st.LSN
		}
	}
	if s.wal != nil {
		s.wal.RecordCommittedLSN(s.shardID, st.LSN)
	}
	tbl := s.table.Load()
	s.stageMu.RUnlock()

	var applyErr error
	if tbl != nil {
		if persistedLSN > 0 {
			tbl.SetPersistedCommitLSN(persistedLSN)
		}
		tbl.AdvanceCommit(st.LSN)
		if tbl.AppliedLSN() < st.LSN {
			applyErr = tbl.Apply(st.LSN)
		}
	}
	s.advanceCommittedLSN(st.LSN)
	s.broadcastCommitWaiters()
	if tbl != nil && (applyErr != nil || tbl.LastApplyError() != nil || tbl.AppliedLSN() < s.committedLSN.Load()) {
		s.NotifyPersistedCommit()
	}
	return applyErr
}

// ensureCommittedApplied guarantees the Table has advanced commit and applied
// through lsn before Finish returns nil to a caller that will inspect
// waitOverlayOutcome.
func (s *Shard) ensureCommittedApplied(lsn uint64) error {
	if lsn == 0 {
		return nil
	}
	tbl := s.table.Load()
	if tbl == nil {
		return queue.ErrClosed
	}
	if tbl.committed.Load() < lsn {
		tbl.AdvanceCommit(lsn)
	}
	if tbl.AppliedLSN() < lsn {
		if err := tbl.Apply(lsn); err != nil {
			s.NotifyPersistedCommit()
			return err
		}
	}
	return nil
}

// WaitCommitted blocks until lsn is committed on this shard, the shard is
// fenced/closed, or ctx is canceled.
func (s *Shard) WaitCommitted(ctx context.Context, lsn uint64) error {
	return s.waitCommittedWithGen(ctx, lsn, false, 0, 0)
}

func (s *Shard) waitCommittedWithGen(ctx context.Context, lsn uint64, checkGen bool, expectedGen, expectedTerm uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	stale := func() bool {
		return checkGen && (s.stageGen.Load() != expectedGen || s.term.Load() != expectedTerm)
	}
	if s.closed.Load() || s.closing.Load() {
		return queue.ErrClosed
	}
	if stale() {
		return queue.ErrFenced
	}
	if lsn == 0 || s.committedLSN.Load() >= lsn {
		if stale() {
			return queue.ErrFenced
		}
		return nil
	}
	if s.fenced.Load() {
		return queue.ErrFenced
	}
	if fn := s.getReadCommitWaiter(); fn != nil {
		if err := fn(ctx, lsn); err != nil {
			if !stale() && s.committedLSN.Load() >= lsn {
				return nil
			}
			if stale() {
				return queue.ErrFenced
			}
			return err
		}
		if stale() {
			return queue.ErrFenced
		}
		if s.committedLSN.Load() < lsn {
			s.SetCommittedLSN(lsn)
		}
		return nil
	}

	for {
		s.commitWaitMu.Lock()
		if s.closed.Load() || s.closing.Load() {
			s.commitWaitMu.Unlock()
			return queue.ErrClosed
		}
		if stale() || s.fenced.Load() {
			s.commitWaitMu.Unlock()
			return queue.ErrFenced
		}
		if s.committedLSN.Load() >= lsn {
			s.commitWaitMu.Unlock()
			return nil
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

func (s *Shard) broadcastCommitWaiters() {
	s.commitWaitMu.Lock()
	close(s.commitWaitCh)
	s.commitWaitCh = make(chan struct{})
	s.commitWaitMu.Unlock()
}

// ============================================================================
// Single-Authority Commit, Checkpoint, WAL Reclaim & Snapshot Lifecycle
// ============================================================================

// AdvanceCommit monotonically advances the shard's commit point, records the
// commit watermark in memory on the WAL (zero disk I/O), and immediately
// promotes committed overlay records into volatile DRAM via Table.AdvanceCommit.
func (s *Shard) AdvanceCommit(lsn uint64) {
	if lsn == 0 {
		return
	}
	s.applyMu.Lock()
	if s.closed.Load() || s.closing.Load() || s.needsCatchup.Load() || s.installing.Load() {
		s.applyMu.Unlock()
		return
	}
	// Advance and best-effort apply Table BEFORE publishing s.committedLSN and
	// waking commit waiters so a concurrent Finish can never observe
	// s.committedLSN >= st.LSN before Table.committed >= st.LSN.
	tbl := s.table.Load()
	if tbl != nil {
		tbl.AdvanceCommit(lsn)
		if tbl.LastApplyError() == nil {
			_ = tbl.Apply(lsn)
		}
	}
	if s.wal != nil {
		s.wal.RecordCommittedLSN(s.shardID, lsn)
	}
	s.advanceCommittedLSN(lsn)
	s.applyMu.Unlock()
	s.broadcastCommitWaiters()
	if tbl != nil && (tbl.LastApplyError() != nil || tbl.AppliedLSN() < s.committedLSN.Load()) {
		s.NotifyPersistedCommit()
	}
	s.maybeNotifyOverlayPressure()
}

// PersistCommit ensures the WAL has a durable commit watermark at or above lsn.
// it raises the table's limit so cold spills and checkpoints can use the records.
func (s *Shard) PersistCommit(lsn uint64) error {
	if s.closed.Load() {
		return queue.ErrClosed
	}
	if s.needsCatchup.Load() || s.installing.Load() {
		return coldqueue.ErrNeedsCatchup
	}
	if lsn == 0 {
		return nil
	}
	if s.wal != nil {
		if err := s.wal.PersistCommittedLSN(s.shardID, lsn); err != nil {
			return err
		}
		lsn = s.wal.PersistedCommittedLSN(s.shardID)
	}
	if err := s.withTablePinned(true, func(tbl *Table) error {
		tbl.SetPersistedCommitLSN(lsn)
		return nil
	}); err != nil {
		return err
	}
	return nil
}

// FlushAndCheckpoint captures a consistent persisted-commit cut under applyMu,
// releases applyMu, spills cold segments & writes a durable 0x13 checkpoint off
// applyMu, yields at "queue.checkpoint.before_publish", re-acquires applyMu to
// re-validate shard liveness and reset generations, and publishes
// lastCheckpointLSN.
func (s *Shard) FlushAndCheckpoint(ctx context.Context) (uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if s.closed.Load() {
		return 0, queue.ErrClosed
	}
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	return s.flushAndCheckpointLocked(ctx)
}

// currentDurablePersistedBound computes the live upper bound on checkpointable
// LSNs for this shard: min(wal.PersistedCommittedLSN, committedLSN, wal.ShardDurableLSN).
// Returns 0 if the shard is closed, fenced, awaiting catchup, or installing.
func (s *Shard) currentDurablePersistedBound() uint64 {
	if s.closed.Load() || s.fenced.Load() || s.needsCatchup.Load() || s.installing.Load() {
		return 0
	}
	var persistedLSN uint64
	if s.wal != nil {
		persistedLSN = s.wal.PersistedCommittedLSN(s.shardID)
	} else {
		persistedLSN = s.committedLSN.Load()
	}
	bound := min(persistedLSN, s.committedLSN.Load())
	if s.wal != nil {
		if dur := s.wal.ShardDurableLSN(s.shardID); dur < bound {
			bound = dur
		}
	}
	return bound
}

// flushAndCheckpointLocked implements FlushAndCheckpoint. Caller locks reclaimMu.
func (s *Shard) flushAndCheckpointLocked(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	s.applyMu.Lock()
	if s.closed.Load() {
		s.applyMu.Unlock()
		return 0, queue.ErrClosed
	}
	if s.fenced.Load() || s.needsCatchup.Load() || s.installing.Load() {
		s.applyMu.Unlock()
		return 0, nil
	}
	tbl := s.table.Load()
	if tbl == nil || s.cold == nil {
		s.applyMu.Unlock()
		return 0, nil
	}
	var walResetGen uint64
	if s.wal != nil {
		walResetGen = s.wal.ShardResetGen(s.shardID)
	}
	resetGen := s.resetGen.Load()
	cutLSN := s.currentDurablePersistedBound()
	s.applyMu.Unlock()

	if cutLSN == 0 {
		return s.lastCheckpointLSN.Load(), nil
	}

	// Perform cold flush & 0x13 checkpoint strictly OFF applyMu so concurrent
	// follower applies and truncations are never blocked on cold disk I/O.
	// Re-read the shard's live durable/persisted upper bound so FlushAndCheckpoint
	// NEVER checkpoints above ShardDurableLSN or committedLSN while still
	// advancing smoothly under continuous load.
	ckpt, wrote, err := tbl.spillAndCheckpointUnlocked(ctx, cutLSN, s.currentDurablePersistedBound)
	if err != nil {
		s.recordFlushErr(resetGen, err)
		return 0, err
	}
	s.clearFlushErr(resetGen)

	sim.BuggifyYield("queue.checkpoint.before_publish")

	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return 0, queue.ErrClosed
	}
	if s.fenced.Load() || s.needsCatchup.Load() || s.installing.Load() || s.resetGen.Load() != resetGen {
		return 0, nil
	}
	if s.wal != nil && s.wal.ShardResetGen(s.shardID) != walResetGen {
		return 0, nil
	}

	if wrote && ckpt.CheckpointLSN > 0 {
		s.advanceLastCheckpointLSN(ckpt.CheckpointLSN)
		return ckpt.CheckpointLSN, nil
	}
	return s.lastCheckpointLSN.Load(), nil
}

// ReclaimWAL flushes cold segments and writes a durable 0x13 checkpoint, yields
// at "queue.reclaim.after_flush", re-validates fencing, catchup, and WAL /
// coordinator reset generations, persists the committed LSN watermark, and
// advances the WAL checkpoint guarded by reset generation (exact
// KVShard.ReclaimWALContext pattern).
func (s *Shard) ReclaimWAL(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.closed.Load() {
		return queue.ErrClosed
	}
	if s.wal == nil {
		return nil
	}
	if s.needsCatchup.Load() {
		s.releaseWALForNeedsCatchup()
		return nil
	}
	if s.fenced.Load() {
		return nil
	}

	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()

	s.applyMu.Lock()
	if s.closed.Load() {
		s.applyMu.Unlock()
		return queue.ErrClosed
	}
	if s.needsCatchup.Load() {
		s.releaseWALForNeedsCatchupLocked()
		s.applyMu.Unlock()
		return nil
	}
	if s.fenced.Load() || s.installing.Load() {
		s.applyMu.Unlock()
		return nil
	}
	s.ensureWALRegistered()
	walResetGen := s.wal.ShardResetGen(s.shardID)
	var coordResetGen uint64
	if s.walCoord != nil {
		coordResetGen = s.walCoord.ShardResetGen(s.shardID)
	}
	resetGen := s.resetGen.Load()
	s.applyMu.Unlock()

	flushedLSN, err := s.flushAndCheckpointLocked(ctx)
	if err != nil {
		return err
	}

	sim.BuggifyYield("queue.reclaim.after_flush")

	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() {
		return queue.ErrClosed
	}
	if s.fenced.Load() || s.needsCatchup.Load() || s.installing.Load() ||
		s.resetGen.Load() != resetGen ||
		s.wal.ShardResetGen(s.shardID) != walResetGen ||
		(s.walCoord != nil && s.walCoord.ShardResetGen(s.shardID) != coordResetGen) {
		return nil
	}

	durableLSN := s.wal.ShardDurableLSN(s.shardID)
	commitToPersist := min(durableLSN, s.committedLSN.Load())
	if commitToPersist > 0 {
		if err := s.wal.PersistCommittedLSN(s.shardID, commitToPersist); err != nil {
			return err
		}
		if tbl := s.table.Load(); tbl != nil {
			tbl.SetPersistedCommitLSN(commitToPersist)
		}
	}

	if flushedLSN > durableLSN {
		flushedLSN = durableLSN
	}
	if persisted := s.wal.PersistedCommittedLSN(s.shardID); flushedLSN > persisted {
		flushedLSN = persisted
	}
	if flushedLSN > 0 {
		ckpt := clampQueueCheckpointLSN(flushedLSN)
		if s.walCoord != nil {
			s.walCoord.UpdateCheckpointGuarded(s.shardID, ckpt, coordResetGen)
		} else {
			if err := s.wal.WriteCheckpointsGuarded(
				map[uint32]uint64{s.shardID: ckpt},
				map[uint32]uint64{s.shardID: walResetGen},
				func(_ uint32, lsn uint64) (uint64, bool) {
					if s.closed.Load() || s.fenced.Load() || s.needsCatchup.Load() || s.resetGen.Load() != resetGen {
						return 0, false
					}
					return lsn, true
				},
			); err != nil {
				return err
			}
		}
	}
	return nil
}

// SnapshotEngineTag returns the catchup snapshot format tag for this shard,
// distinguishing ODirect vs in-memory cold storage and Pebble vs in-memory cold
// index:
//   - "coldqueue-odirect+pebbleidx/v1"
//   - "coldqueue-odirect+memidx/v1"
//   - "coldqueue-mem+memidx/v1"
//   - "coldqueue-odirect/v1" (or cold.SnapshotEngineTag()) when ColdIndex == nil.
func (s *Shard) SnapshotEngineTag() string {
	coldTag := ""
	if s.cold != nil {
		coldTag = s.cold.SnapshotEngineTag()
	}
	if s.coldIdx == nil {
		return coldTag
	}
	idxTag := "pebbleidx"
	if tagger, ok := s.coldIdx.(snapshotIndexTagger); ok {
		idxTag = tagger.snapshotIndexTag()
	}
	base := "coldqueue-odirect"
	const version = "v1"
	if coldTag != "" {
		if b, _, ok := strings.Cut(coldTag, "/"); ok {
			base = b
		} else {
			base = coldTag
		}
	} else if idxTag == "memidx" {
		base = "coldqueue-mem"
	}
	return base + "+" + idxTag + "/" + version
}

// AcceptsSnapshotEngineTag reports whether this shard can safely install a
// catchup snapshot advertised with remoteTag. Requires an exact tag match,
// rejecting mismatched backends and unknown versions before WipeForInstall.
func (s *Shard) AcceptsSnapshotEngineTag(remoteTag string) bool {
	return remoteTag == s.SnapshotEngineTag()
}

// BackgroundError returns the most recent asynchronous storage or commit-apply
// error surfaced by the shard's ColdIndex or active Table, or nil if none is
// active.
func (s *Shard) BackgroundError() error {
	if s.coldIdx != nil {
		if err := s.coldIdx.BackgroundError(); err != nil {
			return err
		}
	}
	if tbl := s.table.Load(); tbl != nil {
		if err := tbl.LastColdError(); err != nil {
			return err
		}
		if err := tbl.LastApplyError(); err != nil {
			return err
		}
		if err := tbl.LastColdIdxError(); err != nil {
			return err
		}
	}
	return nil
}

// MaintainCold runs one bounded step of cold storage maintenance on the shard's
// active Table while pinning the Table against concurrent snapshot installs
// and Close, deriving walOldestRetainedLSN from the shard's WAL checkpoint.
func (s *Shard) MaintainCold(ctx context.Context, nowMS int64, minCatchupSnapLSN uint64) (ColdMaintStats, error) {
	var stats ColdMaintStats
	err := s.withTablePinned(true, func(tbl *Table) error {
		var walOldestRetainedLSN uint64
		if s.wal != nil {
			walOldestRetainedLSN = s.wal.Checkpoint(s.shardID)
		}
		if pinMin := s.MinActiveSnapLSN(); pinMin > 0 && (minCatchupSnapLSN == 0 || pinMin < minCatchupSnapLSN) {
			minCatchupSnapLSN = pinMin
		}
		var mErr error
		stats, mErr = tbl.MaintainCold(ctx, nowMS, walOldestRetainedLSN, minCatchupSnapLSN)
		return mErr
	})
	if errors.Is(err, coldqueue.ErrNeedsCatchup) {
		return ColdMaintStats{}, nil
	}
	return stats, err
}

// PinSnapshotWithHandle validates committed, persisted-commit, and durable cold
// LSN bounds (matching KVShard.pinSnapshot) before pinning a point-in-time
// snapshot of ColdQueueStore (and ColdIndex when configured). Rejects
// needsCatchup with coldqueue.ErrNeedsCatchup and rejects minSnapLSN exceeding
// committed, persisted-commit, or durable cold LSN with
// coldqueue.ErrSnapshotTooNew.
func (s *Shard) PinSnapshotWithHandle(minSnapLSN uint64) (pinID uint64, actualSnapLSN uint64, files []SnapshotFile, unpin func(), err error) {
	// Hold reclaimMu [15] -> tbl.coldGateMu [17] WITHOUT holding applyMu [16]
	// so cold fsync, Pebble checkpointing, and fallback checkpoint cuts never
	// stall follower ApplyReplicatedWithCommit or primary AdvanceCommit/Finish.
	// Every lifecycle operation that replaces or closes table/cold/coldIdx
	// (WipeForInstall, ResetFromSnapshot, AbortSnapshotInstall, ReclaimWAL,
	// Close) already acquires reclaimMu [15] first.
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()

	if s.closed.Load() || s.closing.Load() {
		return 0, 0, nil, nil, queue.ErrClosed
	}
	if s.needsCatchup.Load() || s.installing.Load() {
		return 0, 0, nil, nil, coldqueue.ErrNeedsCatchup
	}
	if s.cold == nil {
		return 0, 0, nil, nil, fmt.Errorf("statestore/queue: no cold store configured: %w", queue.ErrInvalidArg)
	}
	gen := s.resetGen.Load()

	// Hold Table.coldGateMu (rank 17, strictly after reclaimMu 15) so
	// concurrent cold spills, refills, or ColdIndex updates cannot interleave
	// between MaxPersistedLSN validation, ColdQueueStore pin, and ColdIndex pin.
	tbl := s.table.Load()
	if tbl != nil {
		tbl.coldGateMu.Lock()
		defer tbl.coldGateMu.Unlock()
	}

	committed := s.committedLSN.Load()
	persisted := committed
	if s.wal != nil {
		persisted = s.wal.PersistedCommittedLSN(s.shardID)
	}
	if minSnapLSN > committed {
		return 0, 0, nil, nil, fmt.Errorf("%w: min snap lsn %d > committed lsn %d", coldqueue.ErrSnapshotTooNew, minSnapLSN, committed)
	}
	if minSnapLSN > persisted {
		return 0, 0, nil, nil, fmt.Errorf("%w: min snap lsn %d > persisted committed lsn %d", coldqueue.ErrSnapshotTooNew, minSnapLSN, persisted)
	}

	// A shard snapshot is only complete up to the latest durable hot+cold 0x13
	// checkpoint cut (hotCkptLSN). Reject requests ahead of hotCkptLSN.
	hotCkptLSN := s.lastCheckpointLSN.Load()
	if ck, ok := s.cold.LatestCheckpoint(s.vshard); ok && ck.CheckpointLSN > hotCkptLSN {
		hotCkptLSN = ck.CheckpointLSN
	}
	if minSnapLSN > hotCkptLSN {
		return 0, 0, nil, nil, fmt.Errorf("%w: min snap lsn %d > hot checkpoint lsn %d", coldqueue.ErrSnapshotTooNew, minSnapLSN, hotCkptLSN)
	}
	// If a concurrent primary spill advanced cold.MaxPersistedLSN() past
	// hotCkptLSN between FlushForSnapshot and PinSnapshotWithHandle (and within
	// durable+committed), run ONE locked checkpoint cut under the already-held
	// reclaimMu -> coldGateMu locks instead of flaking with ErrSnapshotTooNew.
	coldMax := s.cold.MaxPersistedLSN()
	if coldMax > hotCkptLSN && tbl != nil && coldMax <= committed && (s.wal == nil || coldMax <= s.wal.ShardDurableLSN(s.shardID)) {
		ckpt, wrote, ckErr := tbl.checkpointCutUnderColdGateLocked(context.Background(), s.persistForCheckpointCut)
		if ckErr != nil {
			return 0, 0, nil, nil, ckErr
		}
		if s.resetGen.Load() != gen {
			if s.needsCatchup.Load() || s.installing.Load() {
				return 0, 0, nil, nil, coldqueue.ErrNeedsCatchup
			}
			return 0, 0, nil, nil, fmt.Errorf("statestore/queue: shard reset during snapshot pin: %w", queue.ErrFenced)
		}
		if wrote && ckpt.CheckpointLSN > 0 {
			s.advanceLastCheckpointLSN(ckpt.CheckpointLSN)
		}
		committed = s.committedLSN.Load()
		if s.wal != nil {
			persisted = s.wal.PersistedCommittedLSN(s.shardID)
		} else {
			persisted = committed
		}
		hotCkptLSN = s.lastCheckpointLSN.Load()
		if ck, ok := s.cold.LatestCheckpoint(s.vshard); ok && ck.CheckpointLSN > hotCkptLSN {
			hotCkptLSN = ck.CheckpointLSN
		}
		coldMax = s.cold.MaxPersistedLSN()
	}
	if s.resetGen.Load() != gen {
		if s.needsCatchup.Load() || s.installing.Load() {
			return 0, 0, nil, nil, coldqueue.ErrNeedsCatchup
		}
		return 0, 0, nil, nil, fmt.Errorf("statestore/queue: shard reset during snapshot pin: %w", queue.ErrFenced)
	}
	if hotCkptLSN > persisted {
		return 0, 0, nil, nil, fmt.Errorf("%w: hot checkpoint lsn %d > persisted committed lsn %d", coldqueue.ErrSnapshotTooNew, hotCkptLSN, persisted)
	}
	if hotCkptLSN > committed {
		return 0, 0, nil, nil, fmt.Errorf("%w: hot checkpoint lsn %d > committed lsn %d", coldqueue.ErrSnapshotTooNew, hotCkptLSN, committed)
	}
	if coldMax > hotCkptLSN {
		return 0, 0, nil, nil, fmt.Errorf("%w: cold persisted lsn %d > hot checkpoint lsn %d", coldqueue.ErrSnapshotTooNew, coldMax, hotCkptLSN)
	}

	coldPinID, actualSnapLSN, coldFiles, coldUnpin, err := s.cold.PinSnapshotWithHandle(minSnapLSN)
	if err != nil {
		return 0, 0, nil, nil, err
	}
	if actualSnapLSN < minSnapLSN {
		coldUnpin()
		return 0, 0, nil, nil, fmt.Errorf("%w: pinned snap lsn %d < min snap lsn %d", coldqueue.ErrSnapshotTooNew, actualSnapLSN, minSnapLSN)
	}
	if actualSnapLSN > hotCkptLSN {
		coldUnpin()
		return 0, 0, nil, nil, fmt.Errorf("%w: pinned snap lsn %d > hot checkpoint lsn %d", coldqueue.ErrSnapshotTooNew, actualSnapLSN, hotCkptLSN)
	}
	if actualSnapLSN > committed {
		coldUnpin()
		return 0, 0, nil, nil, fmt.Errorf("%w: pinned snap lsn %d > committed lsn %d", coldqueue.ErrSnapshotTooNew, actualSnapLSN, committed)
	}
	if actualSnapLSN > persisted {
		coldUnpin()
		return 0, 0, nil, nil, fmt.Errorf("%w: pinned snap lsn %d > persisted committed lsn %d", coldqueue.ErrSnapshotTooNew, actualSnapLSN, persisted)
	}

	outFiles := make([]SnapshotFile, 0, len(coldFiles))
	for _, f := range coldFiles {
		outFiles = append(outFiles, SnapshotFile{
			Family:     SnapshotFamilyBlock,
			Name:       f.Name,
			Size:       f.Size,
			BlockID:    f.BlockID,
			BlockType:  f.BlockType,
			BlockEpoch: f.BlockEpoch,
		})
	}

	var (
		idxPinID uint64
		idxUnpin func()
	)
	if s.coldIdx != nil {
		var idxFiles []ColdIndexSnapshotFile
		var idxErr error
		idxPinID, idxFiles, idxUnpin, idxErr = s.coldIdx.PinSnapshotWithHandle()
		if idxErr != nil {
			coldUnpin()
			return 0, 0, nil, nil, idxErr
		}
		for _, f := range idxFiles {
			outFiles = append(outFiles, SnapshotFile{
				Family: SnapshotFamilyAux,
				Name:   f.Name,
				Size:   f.Size,
			})
		}
	}

	var once sync.Once
	releasePins := func() {
		once.Do(func() {
			coldUnpin()
			if idxUnpin != nil {
				idxUnpin()
			}
		})
	}

	s.snapPinsMu.Lock()
	s.nextSnapPinID++
	shardPinID := s.nextSnapPinID
	if s.snapPins == nil {
		s.snapPins = make(map[uint64]shardSnapPin)
	}
	s.snapPins[shardPinID] = shardSnapPin{
		coldPinID: coldPinID,
		idxPinID:  idxPinID,
		hasIdxPin: s.coldIdx != nil,
		snapLSN:   actualSnapLSN,
		unpin:     releasePins,
	}
	s.snapPinsMu.Unlock()

	unpin = func() {
		s.snapPinsMu.Lock()
		delete(s.snapPins, shardPinID)
		s.snapPinsMu.Unlock()
		releasePins()
	}
	return shardPinID, actualSnapLSN, outFiles, unpin, nil
}

// ReadSnapshotChunkForPin reads a chunk from a file belonging to pinID in the
// given snapshot file family.
func (s *Shard) ReadSnapshotChunkForPin(pinID uint64, family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	if s.closed.Load() {
		return 0, queue.ErrClosed
	}
	s.snapPinsMu.Lock()
	pin, ok := s.snapPins[pinID]
	s.snapPinsMu.Unlock()
	if !ok {
		return 0, coldqueue.ErrSnapshotNotFound
	}
	switch family {
	case SnapshotFamilyBlock:
		if s.cold == nil {
			return 0, queue.ErrInvalidArg
		}
		return s.cold.ReadSnapshotChunkForPin(pin.coldPinID, name, off, buf)
	case SnapshotFamilyAux:
		if !pin.hasIdxPin || s.coldIdx == nil {
			return 0, queue.ErrInvalidArg
		}
		return s.coldIdx.ReadSnapshotChunkForPin(pin.idxPinID, name, off, buf)
	default:
		return 0, queue.ErrInvalidArg
	}
}

// WriteSnapshotChunk writes one chunk of a snapshot file in the given family
// during install.
func (s *Shard) WriteSnapshotChunk(family SnapshotFileFamily, name string, off int64, data []byte) error {
	if s.closed.Load() {
		return queue.ErrClosed
	}
	if !s.installing.Load() {
		return fmt.Errorf("statestore/queue: snapshot install not active: %w", queue.ErrInvalidArg)
	}
	switch family {
	case SnapshotFamilyBlock:
		if s.cold == nil {
			return queue.ErrInvalidArg
		}
		return s.cold.WriteSnapshotChunk(name, off, data)
	case SnapshotFamilyAux:
		if s.coldIdx == nil {
			return queue.ErrInvalidArg
		}
		return s.coldIdx.WriteSnapshotChunk(name, off, data)
	default:
		return queue.ErrInvalidArg
	}
}

// FinalizeSnapshotFile durably finalizes one snapshot file in the given family
// during install.
func (s *Shard) FinalizeSnapshotFile(family SnapshotFileFamily, name string) error {
	if s.closed.Load() {
		return queue.ErrClosed
	}
	if !s.installing.Load() {
		return fmt.Errorf("statestore/queue: snapshot install not active: %w", queue.ErrInvalidArg)
	}
	switch family {
	case SnapshotFamilyBlock:
		if s.cold == nil {
			return queue.ErrInvalidArg
		}
		return s.cold.FinalizeSnapshotFile(name)
	case SnapshotFamilyAux:
		if s.coldIdx == nil {
			return queue.ErrInvalidArg
		}
		return s.coldIdx.FinalizeSnapshotFile(name)
	default:
		return queue.ErrInvalidArg
	}
}

// TruncateWAL durably appends a RecShardTruncate discarding uncommitted WAL
// records > targetLSN and truncates the Table's uncommitted overlay tail.
// Requires the shard to be fenced and refuses targetLSN < max(persistedCommitted, committedLSN)
// with wal.ErrTruncateBelowCommitted.
func (s *Shard) TruncateWAL(targetLSN uint64) error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() || s.closing.Load() {
		return queue.ErrClosed
	}
	s.pauseAndDrainApply()
	defer s.resumeApply()

	s.stageMu.Lock()
	if s.closed.Load() || s.closing.Load() {
		s.stageMu.Unlock()
		return queue.ErrClosed
	}
	if !s.fenced.Load() {
		s.stageMu.Unlock()
		return queue.ErrNotFenced
	}

	if minAllowed := s.minNonTruncatableLSNLocked(); targetLSN < minAllowed {
		s.stageMu.Unlock()
		return fmt.Errorf("%w: shard %d truncate lsn %d < committed %d", wal.ErrTruncateBelowCommitted, s.shardID, targetLSN, minAllowed)
	}

	s.stageGen.Add(1)
	s.resetGen.Add(1)

	if s.wal != nil {
		targetTerm, targetHash, err := s.resolveWALAnchorLocked(targetLSN)
		if err != nil {
			s.stageMu.Unlock()
			s.broadcastCommitWaiters()
			return err
		}
		if s.walCoord != nil {
			s.walCoord.ClampShardCheckpoint(s.shardID, clampQueueCheckpointLSN(targetLSN))
		}
		if err := s.wal.AppendShardTruncate(s.shardID, targetTerm, targetLSN, targetHash); err != nil {
			s.stageMu.Unlock()
			s.broadcastCommitWaiters()
			return err
		}
		if targetTerm > 0 {
			s.term.Store(targetTerm)
		}
	}
	s.stageMu.Unlock()
	s.broadcastCommitWaiters()

	if tbl := s.table.Load(); tbl != nil {
		tbl.Truncate(targetLSN)
	}
	if s.committedLSN.Load() > targetLSN {
		s.committedLSN.Store(targetLSN)
	}
	if s.walLastLSN.Load() > targetLSN {
		s.walLastLSN.Store(targetLSN)
	}
	if s.unfenceAppliedFloor.Load() > targetLSN {
		s.unfenceAppliedFloor.Store(targetLSN)
	}
	return nil
}

func (s *Shard) resolveWALAnchorLocked(targetLSN uint64) (term uint64, hash uint64, err error) {
	if targetLSN == 0 || s.wal == nil {
		return 0, 0, nil
	}
	if st, ok := s.wal.ShardState(s.shardID); ok && st.DurableLSN == targetLSN {
		return st.LastTerm, st.PrefixHash, nil
	}
	if anc, ok := s.wal.ShardResetAnchor(s.shardID); ok && anc.LSN == targetLSN {
		return anc.Term, anc.PrefixHash, nil
	}
	found := false
	err = s.wal.ReplayShardRange(s.shardID, targetLSN, targetLSN, func(rec wal.Record) error {
		if rec.LSN == targetLSN {
			term = rec.Term
			hash = rec.PrefixHash
			found = true
		}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	if !found {
		term = s.term.Load()
	}
	return term, hash, nil
}

// RebuildFromWAL drops uncommitted overlay records above maxLSN via
// Table.Truncate(maxLSN) without touching committed DRAM or cold storage.
// Refuses maxLSN < max(persistedCommitted, committedLSN, coldMaxPersistedLSN,
// lastCheckpointLSN) wrapping both ErrNeedCatchup and wal.ErrTruncateBelowCommitted.
func (s *Shard) RebuildFromWAL(maxLSN uint64) error {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() || s.closing.Load() {
		return queue.ErrClosed
	}
	s.pauseAndDrainApply()
	defer s.resumeApply()

	if minAllowed := s.minNonTruncatableLSNLocked(); maxLSN < minAllowed {
		return fmt.Errorf("%w: %w: shard %d rebuild maxLSN %d < committed/cold %d", queue.ErrNeedCatchup, wal.ErrTruncateBelowCommitted, s.shardID, maxLSN, minAllowed)
	}

	s.stageGen.Add(1)
	if tbl := s.table.Load(); tbl != nil {
		tbl.Truncate(maxLSN)
	}
	if s.walLastLSN.Load() > maxLSN {
		s.walLastLSN.Store(maxLSN)
	}
	if s.unfenceAppliedFloor.Load() > maxLSN {
		s.unfenceAppliedFloor.Store(maxLSN)
	}
	s.broadcastCommitWaiters()
	return nil
}

// IsFenced reports whether primary writes are currently fenced.
func (s *Shard) IsFenced() bool {
	return s.fenced.Load()
}

// NeedsCatchup reports whether this shard requires a full snapshot catchup
// install before serving reads or writes.
func (s *Shard) NeedsCatchup() bool {
	return s.needsCatchup.Load()
}

// WipeForInstall fences the shard, durably writes the install marker FIRST,
// marks NeedsCatchup, wipes local cold storage blocks, and clears volatile
// Table DRAM state to prepare for snapshot chunk transfer.
func (s *Shard) WipeForInstall() error {
	if s.closed.Load() || s.closing.Load() {
		return queue.ErrClosed
	}
	s.unfenceMu.Lock()
	s.fenced.Store(true)
	s.stageGen.Add(1)
	if !s.fenceChClosed {
		close(s.fenceCh)
		s.fenceChClosed = true
	}
	s.unfenceMu.Unlock()
	s.broadcastCommitWaiters()

	s.stageMu.Lock()
	s.stageMu.Unlock() //nolint:staticcheck // intentional barrier draining in-flight WAL staging

	// Drain in-flight WithTable ops BEFORE locking reclaimMu/applyMu.
	s.pauseAndDrainOps()
	defer s.resumeOps()

	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	if s.closed.Load() || s.closing.Load() {
		return queue.ErrClosed
	}
	s.pauseAndDrainApply()
	defer s.resumeApply()

	var markerErr error
	if s.cold != nil {
		markerErr = s.cold.WriteInstallMarker()
		if markerErr != nil && !errors.Is(markerErr, coldqueue.ErrInstallMarkerIndeterminate) {
			return markerErr
		}
	}
	// Unfence can run while the cold store writes the marker.  keep the
	// shard fenced if the next process can find the marker and wipe the table.
	s.unfenceMu.Lock()
	s.needsCatchup.Store(true)
	s.fenced.Store(true)
	if !s.fenceChClosed {
		close(s.fenceCh)
		s.fenceChClosed = true
	}
	s.unfenceMu.Unlock()
	if markerErr != nil {
		return markerErr
	}
	s.resetGen.Add(1)
	s.clearHealthErrors()
	s.installing.Store(true)

	if s.cold != nil {
		if err := s.cold.WipeForInstall(); err != nil {
			s.installing.Store(false)
			return err
		}
	}
	if s.coldIdx != nil {
		if err := s.coldIdx.WipeForInstall(); err != nil {
			s.installing.Store(false)
			return err
		}
	}
	newTbl, err := s.newTable()
	if err != nil {
		s.installing.Store(false)
		return err
	}
	if oldTbl := s.table.Swap(newTbl); oldTbl != nil {
		_ = oldTbl.Close()
	}
	s.committedLSN.Store(0)
	s.lastCheckpointLSN.Store(0)
	s.walLastLSN.Store(0)
	s.unfenceAppliedFloor.Store(0)
	return nil
}

// ResetFromSnapshot atomically recovers installed cold snapshot files,
// validates the installed checkpoint LSN against snapLSN, restores a fresh
// Table from the snapshot's 0x13 checkpoint, resets the shard's WAL anchor to
// (term, snapLSN, prefixHash) and persists snapLSN as committed BEFORE
// removing coldqueue.install.inprogress, and only then removes the install
// marker and clears NeedsCatchup.
func (s *Shard) ResetFromSnapshot(ctx context.Context, term, snapLSN, prefixHash uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.stageGen.Add(1)
	s.broadcastCommitWaiters()

	// Drain in-flight WithTable ops BEFORE locking reclaimMu/applyMu.
	s.pauseAndDrainOps()
	defer s.resumeOps()

	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()

	if s.closed.Load() || s.closing.Load() {
		return queue.ErrClosed
	}
	if !s.installing.Load() {
		return fmt.Errorf("statestore/queue: reset from snapshot without active install: %w", queue.ErrInvalidArg)
	}
	s.pauseAndDrainApply()
	defer s.resumeApply()

	// Reload installed cold files WITHOUT removing coldqueue.install.inprogress
	// so any validation, restore, or WAL reset failure keeps the durable crash
	// marker on disk and NeedsCatchup() == true across reopens.
	var phased coldqueue.InstallPhasedColdStore
	if s.cold != nil {
		if p, ok := s.cold.(coldqueue.InstallPhasedColdStore); ok {
			phased = p
			if err := phased.ReloadSnapshotFiles(ctx); err != nil {
				return err
			}
		} else {
			if err := s.cold.ResetFromSnapshot(ctx); err != nil {
				return err
			}
		}
	}

	// Validate checkpoint LSN and prune cold blocks to the checkpoint cut BEFORE
	// committing the staged ColdIndex install so any validation or prune error
	// leaves ColdIndex uncommitted and AbortSnapshotInstall cleanly recoverable.
	var ckpt coldqueue.CheckpointData
	if snapLSN > 0 {
		if s.cold == nil {
			return fmt.Errorf("statestore/queue: reset to snap lsn %d requires cold store: %w", snapLSN, queue.ErrInvalidArg)
		}
		c, ok := s.cold.LatestCheckpoint(s.vshard)
		if !ok || c.CheckpointLSN != snapLSN {
			return fmt.Errorf("statestore/queue: installed snapshot checkpoint lsn %d (present=%v) does not match snap lsn %d", c.CheckpointLSN, ok, snapLSN)
		}
		ckpt = c
	} else if s.cold != nil {
		if c, ok := s.cold.LatestCheckpoint(s.vshard); ok && c.CheckpointLSN != 0 {
			return fmt.Errorf("statestore/queue: installed snapshot checkpoint lsn %d does not match snap lsn 0", c.CheckpointLSN)
		}
	}

	if pruner, ok := s.cold.(coldqueue.CheckpointCutPruner); ok {
		if err := pruner.PruneToCheckpoint(ctx, s.vshard); err != nil {
			return err
		}
	}

	if s.coldIdx != nil {
		if err := s.coldIdx.CommitSnapshotInstall(); err != nil {
			return err
		}
	}

	newTbl, err := s.newTable()
	if err != nil {
		return err
	}
	if err := newTbl.restoreFromCheckpointUnlocked(ckpt); err != nil {
		_ = newTbl.Close()
		return err
	}

	s.stageMu.Lock()
	s.stageGen.Add(1)
	if s.wal != nil {
		if err := s.wal.AppendShardReset(s.shardID, term, snapLSN, prefixHash); err != nil {
			s.stageMu.Unlock()
			s.broadcastCommitWaiters()
			_ = newTbl.Close()
			return err
		}
		if snapLSN > 0 {
			if err := s.wal.PersistCommittedLSN(s.shardID, snapLSN); err != nil {
				s.stageMu.Unlock()
				s.broadcastCommitWaiters()
				// AppendShardReset already cleared the forgotten bit in wal.ckpt;
				// re-release the WAL floor so the shard does not pin shared WAL
				// segments while still in NeedsCatchup.
				s.walForgotten.Store(false)
				s.releaseWALForNeedsCatchupLocked()
				_ = newTbl.Close()
				return err
			}
		}
	}
	s.ensureWALRegistered()
	if s.walCoord != nil {
		var resetCkpt uint64
		if snapLSN > 0 {
			resetCkpt = clampQueueCheckpointLSN(snapLSN)
		}
		s.walCoord.ResetShardCheckpoint(s.shardID, resetCkpt)
	}
	s.stageMu.Unlock()

	// Only after Table restore AND durable WAL reset succeed, remove
	// coldqueue.install.inprogress (+ SyncDir) and publish the restored Table.
	if phased != nil {
		if err := phased.CompleteSnapshotInstall(); err != nil {
			s.releaseWALForNeedsCatchupLocked()
			_ = newTbl.Close()
			return err
		}
	}

	s.resetGen.Add(1)
	s.stageGen.Add(1)
	s.clearHealthErrors()
	if oldTbl := s.table.Swap(newTbl); oldTbl != nil {
		_ = oldTbl.Close()
	}
	if term > 0 {
		s.term.Store(term)
	}
	s.committedLSN.Store(snapLSN)
	s.lastCheckpointLSN.Store(snapLSN)
	s.walLastLSN.Store(snapLSN)
	s.unfenceAppliedFloor.Store(snapLSN)
	s.installing.Store(false)
	s.needsCatchup.Store(false)
	s.broadcastCommitWaiters()
	return nil
}

// AbortSnapshotInstall aborts an in-progress snapshot install while keeping the
// durable install marker and NeedsCatchup latched.
func (s *Shard) AbortSnapshotInstall() error {
	s.stageGen.Add(1)
	s.broadcastCommitWaiters()

	// Drain in-flight WithTable ops BEFORE locking reclaimMu/applyMu.
	s.pauseAndDrainOps()
	defer s.resumeOps()

	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	s.pauseAndDrainApply()
	defer s.resumeApply()

	s.resetGen.Add(1)
	s.needsCatchup.Store(true)
	var err error
	if s.cold != nil {
		err = s.cold.AbortSnapshotInstall()
	}
	if s.coldIdx != nil {
		if idxErr := s.coldIdx.AbortSnapshotInstall(); idxErr != nil && err == nil {
			err = idxErr
		}
	}
	s.installing.Store(false)
	return err
}

// Close fences the shard, stops the background applier, drains in-flight
// WithTable ops, WAL staging, and reclaim/apply paths, closes the Table, then
// the ColdQueueStore, then the ColdIndex, and unregisters the shard from
// WALCoord without closing the externally provided WAL.
func (s *Shard) Close() error {
	s.closing.Store(true)
	// Synchronize with FlushPendingReplicatedContext (which checks closing and
	// calls flushWG.Add(1) under applyStateMu) and wake any withTablePinned
	// waiters before draining background goroutines.
	s.applyStateMu.Lock()
	s.applyCond.Broadcast()
	s.applyStateMu.Unlock()

	s.unfenceMu.Lock()
	s.fenced.Store(true)
	s.stageGen.Add(1)
	if !s.fenceChClosed {
		close(s.fenceCh)
		s.fenceChClosed = true
	}
	s.unfenceMu.Unlock()
	s.broadcastCommitWaiters()

	if s.applyStopCh != nil {
		s.applyStopOnce.Do(func() {
			close(s.applyStopCh)
		})
		<-s.applyDoneCh
	}
	s.flushWG.Wait()

	// Drain in-flight WithTable ops BEFORE locking reclaimMu/applyMu.
	s.pauseAndDrainOps()
	defer s.resumeOps()

	s.stageMu.Lock()
	s.stageMu.Unlock() //nolint:staticcheck // intentional barrier draining in-flight WAL staging

	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	s.applyMu.Lock()
	defer s.applyMu.Unlock()

	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	s.pauseAndDrainApply()
	defer s.resumeApply()

	s.snapPinsMu.Lock()
	remainingUnpins := make([]func(), 0, len(s.snapPins))
	for _, pin := range s.snapPins {
		if pin.unpin != nil {
			remainingUnpins = append(remainingUnpins, pin.unpin)
		}
	}
	clear(s.snapPins)
	s.snapPinsMu.Unlock()
	for _, unpinFn := range remainingUnpins {
		unpinFn()
	}

	var firstErr error
	if tbl := s.table.Swap(nil); tbl != nil {
		if err := tbl.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.cold != nil {
		if err := s.cold.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.coldIdx != nil {
		if err := s.coldIdx.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.walCoord != nil {
		s.walCoord.UnregisterShard(s.shardID)
	}
	return firstErr
}

func (s *Shard) advanceWALLastLSN(lsn uint64) {
	for {
		cur := s.walLastLSN.Load()
		if lsn <= cur || s.walLastLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func (s *Shard) advanceLastCheckpointLSN(lsn uint64) {
	for {
		cur := s.lastCheckpointLSN.Load()
		if lsn <= cur || s.lastCheckpointLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func clampQueueCheckpointLSN(targetLSN uint64) uint64 {
	if targetLSN == 0 {
		return 0
	}
	if targetLSN == math.MaxUint64 {
		return math.MaxUint64
	}
	return targetLSN + 1
}
