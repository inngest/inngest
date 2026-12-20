package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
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
	Checksum   uint32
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

// ShardOptions supplies the WAL, cold storage and memory limits for a queue
// shard.
type ShardOptions struct {
	ShardID           uint32
	VShard            coldqueue.VShardID
	WAL               *wal.WAL
	WALCoord          *wal.NodeWALCoordinator
	Cold              coldqueue.ColdQueueStore
	ColdIndex         ColdIndex
	Clock             sys.Clock
	Logger            *slog.Logger
	DirtySet          *shard.DirtySet
	Observer          queue.ReadyObserver
	LifecycleObserver shard.LifecycleObserver
	RecordType        wal.RecordType
	Term              uint64

	StartFenced bool
	// CommitTracking waits for the replicator to commit a write.  a local WAL
	// sync alone cannot confirm a replicated write.
	CommitTracking bool
	// AutoPersist saves the local commit point during Finish so it survives a
	// restart.
	AutoPersist bool
	// AutoPersistInWAL includes the local commit in its WAL batch so one sync
	// covers both.  it also enables AutoPersist during recovery.
	AutoPersistInWAL bool

	// DeferApply lets a follower acknowledge durable records while the worker
	// applies them.  a primary still waits for a visible result.
	DeferApply bool
	// OnOverlayPressure signals the node when the overlay reaches its limit
	// for early cleanup or a batch exceeds the budget.
	OnOverlayPressure func()
	// OverlayPressureBytes defaults to half the overlay budget.
	OverlayPressureBytes int64
	// DiskFull optionally signals node-level disk headroom exhaustion for
	// primary growth-write admission gating.
	DiskFull *atomic.Bool
	// LeaseTokenPrefix reserves the upper 20 bits for routing.  zero selects
	// the prefix derived from ShardID.
	LeaseTokenPrefix uint64

	OverlayBytes    int64
	MaxHotDRAMBytes int64
	ArenaMaxBytes   int64
	// FinalizePoolMaxBytes caps the dedicated 64-byte off-heap finalize slab
	// pool (0 = DefaultFinalizePoolMaxBytes (16 MiB), < 0 = unlimited).
	FinalizePoolMaxBytes       int64
	MaxKHot                    int
	MinKHot                    int
	AllowZeroMinKHot           bool
	L0SlotMaxBytes             int64
	MaxParkTTLMS               int64
	DefaultProvisionalTTLMS    int64
	DefaultLeaseTTLMS          int64
	PoisonOnFree               bool
	DisableColdPointerEviction bool
	DisableColdRunEviction     bool
	ColdRunEvictBatchSize      int
	ShallowColdMaxBytes        int64
	DisableShallowColdFIFO     bool
}

// Shard keeps the queue table, cold blocks and index together so a snapshot
// can restore them at the same LSN.
type Shard struct {
	shardID    uint32
	vshard     coldqueue.VShardID
	clock      sys.Clock
	wal        *wal.WAL
	walCoord   *wal.NodeWALCoordinator
	cold       coldqueue.ColdQueueStore
	coldIdx    ColdIndex
	deferApply bool

	adapter *ShardEngineAdapter
	rt      *shard.Runtime
	rtPtr   atomic.Pointer[shard.Runtime]

	// release snapPinsMu before waiting for a flush.  the worker needs it to
	// publish the result.
	snapPinsMu    lockrank.Mutex[lockrank.QueueSnapPins]
	nextSnapPinID uint64
	snapPins      map[uint64]shardSnapPin
}

var _ Log = (*Shard)(nil)

// OpenShard restores the queue checkpoint and replays the WAL before accepting
// writes.  a missing prefix requires a snapshot.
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
		if opts.LeaseTokenPrefix&(queue.LeaseTokenSeqMask|queue.LocalLeaseTokenKindMask) != 0 {
			return nil, fmt.Errorf("statestore/queue: LeaseTokenPrefix %#x has non-zero sequence or v2 tag bits: %w", opts.LeaseTokenPrefix, queue.ErrInvalidArg)
		}
		leaseTokenPrefix = opts.LeaseTokenPrefix
	} else if opts.ShardID > 0 {
		if uint64(opts.ShardID) > queue.MaxLegacyLeaseShardID {
			return nil, fmt.Errorf("statestore/queue: shardID %d exceeds MaxLegacyLeaseShardID (%d): %w", opts.ShardID, queue.MaxLegacyLeaseShardID, queue.ErrInvalidArg)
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
	w := shard.ResolveWAL(opts.WAL, opts.WALCoord)
	recType := opts.RecordType
	if recType == 0 {
		recType = DefaultQueueRecordType
	}

	s := &Shard{
		shardID:    opts.ShardID,
		vshard:     opts.VShard,
		clock:      clk,
		wal:        w,
		walCoord:   opts.WALCoord,
		cold:       opts.Cold,
		coldIdx:    opts.ColdIndex,
		deferApply: opts.DeferApply,
		snapPins:   make(map[uint64]shardSnapPin),
	}

	adapter := NewShardEngineAdapter(ShardEngineAdapterConfig{
		ShardID:         opts.ShardID,
		VShard:          opts.VShard,
		Clock:           clk,
		Logger:          opts.Logger,
		Cold:            opts.Cold,
		ColdIndex:       opts.ColdIndex,
		MaxOverlayBytes: opts.OverlayBytes,
		IsPrimaryActive: func() bool {
			rt := s.rtPtr.Load()
			return rt == nil || (!rt.ReplicaOnly() && !rt.Closed())
		},
		TableOptions: TableOptions{
			VShard:                     opts.VShard,
			Clock:                      clk,
			Logger:                     opts.Logger,
			Cold:                       opts.Cold,
			ColdIndex:                  opts.ColdIndex,
			Observer:                   opts.Observer,
			OverlayBytes:               opts.OverlayBytes,
			MaxHotDRAMBytes:            opts.MaxHotDRAMBytes,
			ArenaMaxBytes:              opts.ArenaMaxBytes,
			FinalizePoolMaxBytes:       opts.FinalizePoolMaxBytes,
			MaxKHot:                    opts.MaxKHot,
			MinKHot:                    opts.MinKHot,
			AllowZeroMinKHot:           opts.AllowZeroMinKHot,
			L0SlotMaxBytes:             opts.L0SlotMaxBytes,
			MaxParkTTLMS:               opts.MaxParkTTLMS,
			DefaultProvisionalTTLMS:    opts.DefaultProvisionalTTLMS,
			DefaultLeaseTTLMS:          opts.DefaultLeaseTTLMS,
			LeaseTokenPrefix:           leaseTokenPrefix,
			InitTerm:                   opts.Term,
			PoisonOnFree:               opts.PoisonOnFree,
			DisableColdPointerEviction: opts.DisableColdPointerEviction,
			DisableColdRunEviction:     opts.DisableColdRunEviction,
			ColdRunEvictBatchSize:      opts.ColdRunEvictBatchSize,
			ShallowColdMaxBytes:        opts.ShallowColdMaxBytes,
			DisableShallowColdFIFO:     opts.DisableShallowColdFIFO,
		},
	})
	s.adapter = adapter
	adapter.logBridge.syncApply = !opts.DeferApply

	var pressureFn func()
	var pressureThreshold int64
	if opts.DeferApply && opts.OnOverlayPressure != nil {
		pressureFn = opts.OnOverlayPressure
		pressureThreshold = pressureBytes
	}

	replayDrainBytes := max(overlayLimit/2, 1)
	if opts.ArenaMaxBytes > 0 {
		arenaDrain := max(opts.ArenaMaxBytes*3/4, 1)
		if arenaDrain < replayDrainBytes {
			replayDrainBytes = arenaDrain
		}
	}

	lifecycleObs := &provLifecycleObserver{
		adapter: adapter,
		inner:   opts.LifecycleObserver,
	}

	localCommit := shard.LocalCommitDeferred
	if opts.AutoPersistInWAL {
		localCommit = shard.LocalCommitInWAL
	} else if opts.AutoPersist {
		localCommit = shard.LocalCommitPersist
	}
	applyMode := shard.ApplyModeBackground
	if !opts.DeferApply {
		applyMode = shard.ApplyModeManual
	}

	rt, err := shard.OpenRuntime(ctx, shard.RuntimeConfig{
		ShardID:                   opts.ShardID,
		RecordType:                recType,
		VisibilityMode:            shard.VisibilityApplied,
		ApplyNeedsPersistedCommit: false,
		Engine:                    adapter,
		WAL:                       w,
		WALCoord:                  opts.WALCoord,
		Clock:                     clk,
		Logger:                    opts.Logger,
		DirtySet:                  opts.DirtySet,
		Observer:                  lifecycleObs,
		Term:                      opts.Term,
		StartFenced:               opts.StartFenced,
		CommitTracking:            opts.CommitTracking,
		LocalCommitPolicy:         localCommit,
		ApplyMode:                 applyMode,
		OnStagingPressure:         pressureFn,
		StagingPressureBytes:      pressureThreshold,
		DiskFull:                  opts.DiskFull,
		ReplayDrainBytes:          replayDrainBytes,
		StalledThreshold:          maxApplierTransientColdIdxRetries,
	})
	if err != nil {
		if tbl := adapter.table.Swap(nil); tbl != nil {
			_ = tbl.Close()
		}
		return nil, mapShardErr(err)
	}
	s.rt = rt
	s.rtPtr.Store(rt)
	adapter.AttachLog(rt)
	return s, nil
}

// Runtime returns the underlying shared *shard.Runtime.
func (s *Shard) Runtime() *shard.Runtime { return s.rt }

// Watermarks reports the shard's progress without stopping writes.
func (s *Shard) Watermarks() shard.Watermarks { return s.rt.Watermarks() }

// Table returns the shard's active *Table.
func (s *Shard) Table() *Table { return s.adapter.Table() }

// readBudget uses the configured limit while a snapshot install or close
// prevents a table pin.  the caller must accept a nil table in that case.
func (s *Shard) readBudget(read func(*Table) int64) int64 {
	var value int64
	if err := s.withTablePinned(false, func(tbl *Table) error {
		value = read(tbl)
		return nil
	}); err != nil {
		return read(nil)
	}
	return value
}

// ArenaMaxBytes returns the shard's current off-heap user-data arena cap in
// bytes (0 = unbounded).
func (s *Shard) ArenaMaxBytes() int64 {
	if s == nil || s.adapter == nil || s.rt == nil {
		return 0
	}
	return s.readBudget(s.adapter.arenaMaxBytes)
}

// SetArenaMaxBytes dynamically updates the active Table's off-heap user-data
// arena cap (and adaptive hot DRAM budget when maxBytes > 0), persisting the
// override across any subsequent Table replacement (such as snapshot restore).
func (s *Shard) SetArenaMaxBytes(maxBytes int64) {
	if s == nil || s.adapter == nil || s.rt == nil {
		return
	}
	if maxBytes < 0 {
		maxBytes = 0
	}
	s.adapter.budgetMu.Lock()
	s.adapter.arenaMaxOverride.Store(maxBytes)
	s.adapter.hasArenaMaxOverride.Store(true)
	s.adapter.budgetMu.Unlock()
	_ = s.withTablePinnedForBudget(func(tbl *Table) error {
		s.adapter.budgetMu.Lock()
		shrank := tbl.SetArenaMaxBytes(s.adapter.arenaMaxOverride.Load())
		s.adapter.budgetMu.Unlock()
		// a record with a WAL LSN that is not in the overlay yet reserved its
		// arena bytes under the old cap.  without this, it can fail with
		// ErrArenaFull when it applies.
		if shrank {
			tbl.raiseArenaShrinkBarrierLSN(s.rt.StagedLSN())
			tbl.maybeScheduleAsyncArenaHeadroomSpill()
		}
		return nil
	})
}

// ArenaOverLimitBytes returns the active Table's off-heap user-data arena
// bytes currently allocated above ArenaMaxBytes (0 when unbounded or within
// cap).
func (s *Shard) ArenaOverLimitBytes() int64 {
	if s == nil || s.adapter == nil || s.rt == nil {
		return 0
	}
	return s.readBudget(func(tbl *Table) int64 {
		if tbl == nil {
			return 0
		}
		return tbl.ArenaOverLimitBytes()
	})
}

// FinalizePoolMaxBytes returns the shard's configured cap in bytes for the
// dedicated 64-byte finalize slab pool (0 = unlimited).
func (s *Shard) FinalizePoolMaxBytes() int64 {
	if s == nil || s.adapter == nil || s.rt == nil {
		return 0
	}
	return s.readBudget(s.adapter.finalizePoolMaxBytes)
}

// SetFinalizePoolMaxBytes dynamically updates the shard's cap in bytes for the
// dedicated 64-byte finalize slab pool (<= 0 disables the cap; positive values
// below arenaFinalizeChunkSize clamp to arenaFinalizeChunkSize), persisting
// across any subsequent Table replacement.
func (s *Shard) SetFinalizePoolMaxBytes(maxBytes int64) {
	if s == nil || s.adapter == nil || s.rt == nil {
		return
	}
	if maxBytes <= 0 {
		maxBytes = 0
	} else if maxBytes < arenaFinalizeChunkSize {
		maxBytes = arenaFinalizeChunkSize
	}
	s.adapter.budgetMu.Lock()
	s.adapter.finalizeMaxOverride.Store(maxBytes)
	s.adapter.hasFinalizeMaxOverride.Store(true)
	s.adapter.budgetMu.Unlock()
	_ = s.withTablePinnedForBudget(func(tbl *Table) error {
		s.adapter.budgetMu.Lock()
		tbl.SetFinalizePoolMaxBytes(s.adapter.finalizeMaxOverride.Load())
		s.adapter.budgetMu.Unlock()
		return nil
	})
}

// MaxOverlayBytes returns the shard's effective overlay memory budget in bytes.
func (s *Shard) MaxOverlayBytes() int64 {
	if s == nil || s.adapter == nil || s.rt == nil {
		return 0
	}
	return s.readBudget(s.adapter.maxOverlayBytes)
}

// SetMaxOverlayBytes dynamically updates the shard's overlay memory budget in
// bytes (<= 0 resets to DefaultOverlayBytes), race-freely across both primary
// staging and follower batch admission, and persisting across Table swaps.
func (s *Shard) SetMaxOverlayBytes(maxBytes int64) {
	if s == nil || s.adapter == nil || s.rt == nil {
		return
	}
	if maxBytes <= 0 {
		maxBytes = DefaultOverlayBytes
	}
	s.adapter.budgetMu.Lock()
	s.adapter.maxOverlayOverride.Store(maxBytes)
	s.adapter.hasMaxOverlayOverride.Store(true)
	if s.adapter.staging != nil {
		s.adapter.staging.maxOverlayBytes.Store(maxBytes)
	}
	s.adapter.budgetMu.Unlock()
	_ = s.withTablePinnedForBudget(func(tbl *Table) error {
		s.adapter.budgetMu.Lock()
		tbl.SetOverlayBudget(s.adapter.maxOverlayOverride.Load())
		s.adapter.budgetMu.Unlock()
		return nil
	})
}

// ColdIndexCompactionStats returns Pebble LSM compaction backlog and L0 table
// pressure metrics from the shard's ColdIndex when it implements
// CompactionStatsProvider.
func (s *Shard) ColdIndexCompactionStats() (ColdIndexCompactionStats, bool) {
	if s == nil || s.coldIdx == nil {
		return ColdIndexCompactionStats{}, false
	}
	provider, ok := s.coldIdx.(CompactionStatsProvider)
	if !ok {
		return ColdIndexCompactionStats{}, false
	}
	return provider.CompactionStats(), true
}

// HasMaterializablePendingFinalizes reports whether the active Table has
// pending finalize jobs ready to materialize while pinning the Table against
// concurrent snapshot installs and Close without blocking on paused ops.
func (s *Shard) HasMaterializablePendingFinalizes() bool {
	if s.rt.Closed() {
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

// Term returns the shard's current WAL term.
func (s *Shard) Term() uint64 { return s.rt.Term() }

// CommittedLSN returns the highest committed LSN recorded on this shard.
func (s *Shard) CommittedLSN() uint64 { return s.rt.CommittedLSN() }

// LastCheckpointLSN returns the highest durably published 0x13 checkpoint LSN.
func (s *Shard) LastCheckpointLSN() uint64 { return s.rt.CheckpointLSN() }

// DurableLSN returns the shard's durable WAL LSN.
func (s *Shard) DurableLSN() uint64 { return s.rt.DurableLSN() }

// PersistedCommittedLSN returns the shard's commit watermark from a synced WAL
// batch or wal.ckpt.
func (s *Shard) PersistedCommittedLSN() uint64 { return s.rt.PersistedCommittedLSN() }

// Stage delegates primary WAL staging to shard.Runtime via ShardLogAdapter.
func (s *Shard) Stage(payload []byte) (Staged, error) {
	return s.adapter.logBridge.Stage(payload)
}

// StageBypassAdmission delegates admission-bypassing primary WAL staging to
// shard.Runtime via ShardLogAdapter.
func (s *Shard) StageBypassAdmission(payload []byte) (Staged, error) {
	return s.adapter.logBridge.StageBypassAdmission(payload)
}

// Finish delegates primary WAL finish/commit/visibility wait to shard.Runtime
// via ShardLogAdapter.
func (s *Shard) Finish(ctx context.Context, st Staged) error {
	return s.adapter.logBridge.Finish(ctx, st)
}

// WaitCommitted delegates commit wait to shard.Runtime via ShardLogAdapter.
func (s *Shard) WaitCommitted(ctx context.Context, lsn uint64) error {
	return s.adapter.logBridge.WaitCommitted(ctx, lsn)
}

// AdvanceCommit monotonically advances C with zero synchronous Apply and zero
// disk I/O via shard.Runtime.
func (s *Shard) AdvanceCommit(lsn uint64) {
	s.rt.AdvanceCommit(lsn)
}

// PersistCommit durably persists the WAL commit watermark up to min(lsn, C, D)
// and updates the active Table's persisted-commit watermark.
func (s *Shard) PersistCommit(lsn uint64) error {
	return mapShardErr(s.rt.PersistCommit(lsn))
}

// FlushAndCheckpoint captures a consistent persisted-commit checkpoint cut
// without advancing the WAL reclaim floor F. Never checkpoints unpersisted
// commits and stops immediately when UnhealthyError is latched.
func (s *Shard) FlushAndCheckpoint(ctx context.Context) (uint64, error) {
	lsn, err := s.rt.Checkpoint(ctx, false)
	return lsn, mapShardErr(err)
}

// ReclaimWAL runs one bounded checkpoint-and-reclaim pass via shard.Runtime.
func (s *Shard) ReclaimWAL(ctx context.Context) error {
	return mapShardErr(s.rt.ReclaimWAL(ctx))
}

// SnapshotEngineTag returns the catchup snapshot format tag for this shard,
// distinguishing ODirect vs in-memory cold storage and Pebble vs in-memory cold
// index.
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
// catchup snapshot advertised with remoteTag.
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
	if tbl := s.adapter.Table(); tbl != nil {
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
	// Defense-in-depth: if a shared WAL batch piggybacked this shard's committed
	// LSN before the node commit-persist pass notified Table, push the persisted
	// watermark forward so cold maintenance can trim covered tombstones.
	if s.wal != nil && !s.rt.Closed() && !s.rt.NeedsCatchup() && !s.rt.Installing() && s.rt.UnhealthyError() == nil {
		if tbl := s.Table(); tbl != nil {
			avail := min(s.rt.PersistedCommittedLSN(), s.rt.CommittedLSN(), s.rt.DurableLSN())
			if tbl.Stats().PersistedCommitLSN < avail {
				s.rt.NotifyPersistedCommit()
			}
		}
	}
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
// LSN bounds before pinning a point-in-time 2-family snapshot of ColdQueueStore
// and ColdIndex, and pins the shared WAL via shard.Runtime.PinWAL(actualSnapLSN+1).
// Block/SST CRC32C checksumming runs completely off-lock after releasing
// coldGateMu and RuntimeReclaim.
func (s *Shard) PinSnapshotWithHandle(minSnapLSN uint64) (pinID uint64, actualSnapLSN uint64, files []SnapshotFile, unpin func(), err error) {
	return s.PinSnapshotWithHandleContext(context.Background(), minSnapLSN)
}

// PinSnapshotWithHandleContext keeps the WAL pin until both sets of files
// are ready or the canceled scan has released the files.
func (s *Shard) PinSnapshotWithHandleContext(ctx context.Context, minSnapLSN uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		coldPinID   uint64
		pinnedLSN   uint64
		coldFiles   []coldqueue.SnapshotFile
		coldUnpin   func()
		tpCold      coldqueue.TwoPhaseSnapshotStore
		coldPending bool

		idxPinID   uint64
		idxFiles   []ColdIndexSnapshotFile
		idxUnpin   func()
		tpIdx      twoPhaseColdIndex
		idxPending bool

		hasIdx   bool
		walUnpin func()
		pinErr   error
	)
	lockErr := s.rt.WithReclaimContext(ctx, func() error {
		if pinErr = ctx.Err(); pinErr != nil {
			return nil
		}
		if s.rt.Closed() {
			pinErr = queue.ErrClosed
			return nil
		}
		if s.rt.NeedsCatchup() || s.rt.Installing() {
			pinErr = coldqueue.ErrNeedsCatchup
			return nil
		}
		if s.cold == nil {
			pinErr = fmt.Errorf("statestore/queue: no cold store configured: %w", queue.ErrInvalidArg)
			return nil
		}
		gen := s.rt.ResetGen()

		tbl := s.adapter.Table()
		if tbl != nil {
			if err := tbl.coldGateMu.LockContext(ctx); err != nil {
				return err
			}
			defer tbl.coldGateMu.Unlock()
		}

		committed := s.rt.CommittedLSN()
		persisted := s.rt.PersistedCommittedLSN()
		if minSnapLSN > committed {
			pinErr = fmt.Errorf("%w: min snap lsn %d > committed lsn %d", coldqueue.ErrSnapshotTooNew, minSnapLSN, committed)
			return nil
		}
		if minSnapLSN > persisted {
			pinErr = fmt.Errorf("%w: min snap lsn %d > persisted committed lsn %d", coldqueue.ErrSnapshotTooNew, minSnapLSN, persisted)
			return nil
		}

		hotCkptLSN := s.rt.CheckpointLSN()
		if ck, ok := s.cold.LatestCheckpoint(s.vshard); ok && ck.CheckpointLSN > hotCkptLSN {
			hotCkptLSN = ck.CheckpointLSN
		}
		if minSnapLSN > hotCkptLSN {
			pinErr = fmt.Errorf("%w: min snap lsn %d > hot checkpoint lsn %d", coldqueue.ErrSnapshotTooNew, minSnapLSN, hotCkptLSN)
			return nil
		}

		// If a concurrent primary spill advanced cold.MaxPersistedLSN() past
		// hotCkptLSN between FlushForSnapshot and PinSnapshotWithHandle (and
		// within durable+committed), run ONE locked checkpoint cut under the
		// already-held RuntimeReclaim -> coldGateMu locks.
		coldMax := s.cold.MaxPersistedLSN()
		if coldMax > hotCkptLSN && tbl != nil && coldMax <= committed && (s.wal == nil || coldMax <= s.rt.DurableLSN()) {
			ckpt, wrote, ckErr := tbl.checkpointCutUnderColdGateLocked(ctx, s.persistForCheckpointCut)
			if ckErr != nil {
				pinErr = ckErr
				return nil
			}
			if s.rt.ResetGen() != gen {
				if s.rt.NeedsCatchup() || s.rt.Installing() {
					pinErr = coldqueue.ErrNeedsCatchup
				} else {
					pinErr = fmt.Errorf("statestore/queue: shard reset during snapshot pin: %w", queue.ErrFenced)
				}
				return nil
			}
			if wrote && ckpt.CheckpointLSN > 0 {
				s.rt.AdvanceCheckpointLSN(ckpt.CheckpointLSN)
			}
			committed = s.rt.CommittedLSN()
			persisted = s.rt.PersistedCommittedLSN()
			hotCkptLSN = s.rt.CheckpointLSN()
			if ck, ok := s.cold.LatestCheckpoint(s.vshard); ok && ck.CheckpointLSN > hotCkptLSN {
				hotCkptLSN = ck.CheckpointLSN
			}
			coldMax = s.cold.MaxPersistedLSN()
		}
		if s.rt.ResetGen() != gen {
			if s.rt.NeedsCatchup() || s.rt.Installing() {
				pinErr = coldqueue.ErrNeedsCatchup
			} else {
				pinErr = fmt.Errorf("statestore/queue: shard reset during snapshot pin: %w", queue.ErrFenced)
			}
			return nil
		}
		if hotCkptLSN > persisted {
			pinErr = fmt.Errorf("%w: hot checkpoint lsn %d > persisted committed lsn %d", coldqueue.ErrSnapshotTooNew, hotCkptLSN, persisted)
			return nil
		}
		if hotCkptLSN > committed {
			pinErr = fmt.Errorf("%w: hot checkpoint lsn %d > committed lsn %d", coldqueue.ErrSnapshotTooNew, hotCkptLSN, committed)
			return nil
		}
		if coldMax > hotCkptLSN {
			pinErr = fmt.Errorf("%w: cold persisted lsn %d > hot checkpoint lsn %d", coldqueue.ErrSnapshotTooNew, coldMax, hotCkptLSN)
			return nil
		}

		if err := ctx.Err(); err != nil {
			return err
		}
		// pin immutable cold block handles and hard-linked
		// ColdIndex checkpoint without reading or checksumming any files.
		if tp, ok := s.cold.(coldqueue.TwoPhaseSnapshotStore); ok {
			var bErr error
			if contextual, ok := tp.(interface {
				BeginPinSnapshotContext(context.Context, uint64) (uint64, uint64, error)
			}); ok {
				coldPinID, pinnedLSN, bErr = contextual.BeginPinSnapshotContext(ctx, minSnapLSN)
			} else {
				coldPinID, pinnedLSN, bErr = tp.BeginPinSnapshot(minSnapLSN)
			}
			if bErr != nil {
				pinErr = bErr
				return nil
			}
			tpCold = tp
			coldPending = true
		} else {
			var pErr error
			coldPinID, pinnedLSN, coldFiles, coldUnpin, pErr = s.cold.PinSnapshotWithHandle(minSnapLSN)
			if pErr != nil {
				pinErr = pErr
				return nil
			}
		}

		abortColdLocked := func() {
			if coldPending {
				tpCold.AbortPendingPin(coldPinID)
				coldPending = false
			} else if coldUnpin != nil {
				coldUnpin()
				coldUnpin = nil
			}
		}

		if err := ctx.Err(); err != nil {
			abortColdLocked()
			return err
		}
		if pinnedLSN < minSnapLSN {
			abortColdLocked()
			pinErr = fmt.Errorf("%w: pinned snap lsn %d < min snap lsn %d", coldqueue.ErrSnapshotTooNew, pinnedLSN, minSnapLSN)
			return nil
		}
		if pinnedLSN > hotCkptLSN {
			abortColdLocked()
			pinErr = fmt.Errorf("%w: pinned snap lsn %d > hot checkpoint lsn %d", coldqueue.ErrSnapshotTooNew, pinnedLSN, hotCkptLSN)
			return nil
		}
		if pinnedLSN > committed {
			abortColdLocked()
			pinErr = fmt.Errorf("%w: pinned snap lsn %d > committed lsn %d", coldqueue.ErrSnapshotTooNew, pinnedLSN, committed)
			return nil
		}
		if pinnedLSN > persisted {
			abortColdLocked()
			pinErr = fmt.Errorf("%w: pinned snap lsn %d > persisted committed lsn %d", coldqueue.ErrSnapshotTooNew, pinnedLSN, persisted)
			return nil
		}

		if s.coldIdx != nil {
			hasIdx = true
			if tp, ok := s.coldIdx.(twoPhaseColdIndex); ok {
				var idxErr error
				if contextual, ok := tp.(interface {
					BeginPinSnapshotContext(context.Context) (uint64, error)
				}); ok {
					idxPinID, idxErr = contextual.BeginPinSnapshotContext(ctx)
				} else {
					idxPinID, idxErr = tp.BeginPinSnapshot()
				}
				if idxErr != nil {
					abortColdLocked()
					pinErr = idxErr
					return nil
				}
				tpIdx = tp
				idxPending = true
			} else {
				var idxErr error
				idxPinID, idxFiles, idxUnpin, idxErr = s.coldIdx.PinSnapshotWithHandle()
				if idxErr != nil {
					abortColdLocked()
					pinErr = idxErr
					return nil
				}
			}
		}

		// Pin the WAL at pinnedLSN+1 (even when pinnedLSN == 0, pinning LSN 1)
		// so concurrent WAL reclamation cannot drop tail records needed by the
		// follower after snapshot restore.
		walPinLSN := pinnedLSN + 1
		if pinnedLSN == math.MaxUint64 {
			walPinLSN = math.MaxUint64
		}
		walUnpin = s.rt.PinWAL(walPinLSN)
		return nil
	})
	if lockErr != nil {
		return 0, 0, nil, nil, lockErr
	}
	if pinErr != nil {
		return 0, 0, nil, nil, pinErr
	}

	releaseAll := func(err error) error {
		if coldPending {
			tpCold.AbortPendingPin(coldPinID)
			coldPending = false
		} else if coldUnpin != nil {
			coldUnpin()
			coldUnpin = nil
		}
		if idxPending {
			tpIdx.AbortPendingPin(idxPinID)
			idxPending = false
		} else if idxUnpin != nil {
			idxUnpin()
			idxUnpin = nil
		}
		if walUnpin != nil {
			walUnpin()
			walUnpin = nil
			return &shard.WALPinReleasedError{Err: err}
		}
		return err
	}

	// stat and compute CRC32C checksums of both
	// pinned cold blocks and hard-linked ColdIndex files after coldGateMu and
	// RuntimeReclaim have been released.
	if coldPending {
		var fErr error
		coldFiles, coldUnpin, fErr = finishPinSnapshot(ctx, tpCold, coldPinID)
		coldPending = false
		if fErr != nil {
			return 0, 0, nil, nil, releaseAll(fErr)
		}
	}
	if idxPending {
		var fErr error
		idxFiles, idxUnpin, fErr = finishPinSnapshot(ctx, tpIdx, idxPinID)
		idxPending = false
		if fErr != nil {
			return 0, 0, nil, nil, releaseAll(fErr)
		}
	}

	if err := ctx.Err(); err != nil {
		return 0, 0, nil, nil, releaseAll(err)
	}
	if s.rt.Closed() {
		return 0, 0, nil, nil, releaseAll(queue.ErrClosed)
	}

	sf := make([]SnapshotFile, 0, len(coldFiles)+len(idxFiles))
	for _, f := range coldFiles {
		sf = append(sf, SnapshotFile{
			Family:     SnapshotFamilyBlock,
			Name:       f.Name,
			Size:       f.Size,
			Checksum:   f.Checksum,
			BlockID:    f.BlockID,
			BlockType:  f.BlockType,
			BlockEpoch: f.BlockEpoch,
		})
	}
	for _, f := range idxFiles {
		sf = append(sf, SnapshotFile{
			Family:   SnapshotFamilyAux,
			Name:     f.Name,
			Size:     f.Size,
			Checksum: f.Checksum,
		})
	}

	var once sync.Once
	finalColdUnpin := coldUnpin
	finalIdxUnpin := idxUnpin
	finalWalUnpin := walUnpin
	releasePins := func() {
		once.Do(func() {
			if finalColdUnpin != nil {
				finalColdUnpin()
			}
			if finalIdxUnpin != nil {
				finalIdxUnpin()
			}
			if finalWalUnpin != nil {
				finalWalUnpin()
			}
		})
	}

	s.snapPinsMu.Lock()
	if s.rt.Closed() {
		s.snapPinsMu.Unlock()
		releasePins()
		return 0, 0, nil, nil, &shard.WALPinReleasedError{Err: queue.ErrClosed}
	}
	s.nextSnapPinID++
	shardPinID := s.nextSnapPinID
	if s.snapPins == nil {
		s.snapPins = make(map[uint64]shardSnapPin)
	}
	s.snapPins[shardPinID] = shardSnapPin{
		coldPinID: coldPinID,
		idxPinID:  idxPinID,
		hasIdxPin: hasIdx,
		snapLSN:   pinnedLSN,
		unpin:     releasePins,
	}
	s.snapPinsMu.Unlock()

	outUnpin := func() {
		s.snapPinsMu.Lock()
		delete(s.snapPins, shardPinID)
		s.snapPinsMu.Unlock()
		releasePins()
	}
	return shardPinID, pinnedLSN, sf, outUnpin, nil
}

func finishPinSnapshot[T any](ctx context.Context, store interface {
	FinishPinSnapshot(uint64) ([]T, func(), error)
	AbortPendingPin(uint64)
}, id uint64) ([]T, func(), error) {
	if err := ctx.Err(); err != nil {
		store.AbortPendingPin(id)
		return nil, nil, err
	}
	if s, ok := store.(interface {
		FinishPinSnapshotContext(context.Context, uint64) ([]T, func(), error)
	}); ok {
		return s.FinishPinSnapshotContext(ctx, id)
	}
	return store.FinishPinSnapshot(id)
}

// ReadSnapshotChunkForPin reads a chunk from a file belonging to pinID in the
// given snapshot file family.
func (s *Shard) ReadSnapshotChunkForPin(pinID uint64, family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	if s.rt.Closed() {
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
	if s.rt.Closed() {
		return queue.ErrClosed
	}
	if !s.rt.Installing() {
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

// FinalizeSnapshotFile unconditionally verifies the Castagnoli CRC32C against
// expectedChecksum (removing corrupt files; 0 matches only empty files) and
// durably finalizes one snapshot file in the given family during install.
func (s *Shard) FinalizeSnapshotFile(family SnapshotFileFamily, name string, expectedChecksum uint32) error {
	if s.rt.Closed() {
		return queue.ErrClosed
	}
	if !s.rt.Installing() {
		return fmt.Errorf("statestore/queue: snapshot install not active: %w", queue.ErrInvalidArg)
	}
	switch family {
	case SnapshotFamilyBlock:
		if s.cold == nil {
			return queue.ErrInvalidArg
		}
		return s.cold.FinalizeSnapshotFile(name, expectedChecksum)
	case SnapshotFamilyAux:
		if s.coldIdx == nil {
			return queue.ErrInvalidArg
		}
		return s.coldIdx.FinalizeSnapshotFile(name, expectedChecksum)
	default:
		return queue.ErrInvalidArg
	}
}

// IsFenced reports whether primary writes are currently fenced.
func (s *Shard) IsFenced() bool { return s.rt.Fenced() }

// NeedsCatchup reports whether this shard requires a full snapshot catchup
// install before serving reads or writes.
func (s *Shard) NeedsCatchup() bool { return s.rt.NeedsCatchup() }

// WipeForInstall delegates crash-safe install marker write and local state wipe
// to shard.Runtime.
func (s *Shard) WipeForInstall() error {
	return mapShardErr(s.rt.WipeForInstall())
}

// ResetFromSnapshot delegates cut verification, WAL reset, marker removal, and
// health clearing to shard.Runtime.
func (s *Shard) ResetFromSnapshot(ctx context.Context, term, snapLSN, prefixHash uint64) error {
	return mapShardErr(s.rt.ResetFromSnapshot(ctx, term, snapLSN, prefixHash))
}

// AbortSnapshotInstall delegates install abort to shard.Runtime while keeping
// the durable install marker and NeedsCatchup latched.
func (s *Shard) AbortSnapshotInstall() error {
	return mapShardErr(s.rt.AbortSnapshotInstall())
}

// Close releases active snapshot pins, waits for any in-flight single-flight
// flush goroutine, and closes the underlying shard.Runtime (which stops the
// background applier BEFORE acquiring reclaim/apply locks, drains in-flight
// ops/stagers, closes Table/Cold/ColdIndex, and unregisters from WALCoord).
func (s *Shard) Close() error {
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

	err := s.rt.Close()
	return mapShardErr(err)
}

// provLifecycleObserver wraps shard.LifecycleObserver so every fence,
// promotion/unfence, snapshot wipe/reset, and close drops primary-local
// volatile provisional reservations and rotates the volatile term tag.
type provLifecycleObserver struct {
	adapter *ShardEngineAdapter
	inner   shard.LifecycleObserver
}

func (o *provLifecycleObserver) clear(term uint64) {
	if tbl := o.adapter.Table(); tbl != nil {
		tbl.ClearVolatileProvisionals(term)
	}
}

func (o *provLifecycleObserver) OnFenced() {
	o.clear(0)
	if o.inner != nil {
		o.inner.OnFenced()
	}
}

func (o *provLifecycleObserver) OnUnfenced(term uint64, primary bool) {
	o.clear(term)
	if o.inner != nil {
		o.inner.OnUnfenced(term, primary)
	}
}

func (o *provLifecycleObserver) OnWipeForInstall() {
	o.clear(0)
	if o.inner != nil {
		o.inner.OnWipeForInstall()
	}
}

func (o *provLifecycleObserver) OnResetFromSnapshot(lsn uint64) {
	o.clear(0)
	if o.inner != nil {
		o.inner.OnResetFromSnapshot(lsn)
	}
}

func (o *provLifecycleObserver) OnClosed() {
	o.clear(0)
	if o.inner != nil {
		o.inner.OnClosed()
	}
}
