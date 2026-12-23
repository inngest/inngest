package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"reflect"
	"slices"
	"sync/atomic"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/partgroup"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblesnap"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpebble"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpool"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// KVGroupConfig configures a multi-partition KVGroup backed by a shared
// pebblepool.DB (or pebblepool.MemDB) and ONE shard.Runtime writing
// wal.RecPartitionBatch records.
type KVGroupConfig struct {
	GroupID              uint32
	NodeID               string
	TraceSink            func(TraceEvent)
	Clock                sys.Clock
	WALCoord             *wal.NodeWALCoordinator
	WAL                  *wal.WAL
	DirtySet             *shard.DirtySet
	PebbleDB             *pebblepool.DB
	MemDB                *pebblepool.MemDB
	PebbleFS             vfs.FS
	SnapshotDir          string
	MetaFS               sys.FileStore
	OverlayBytes         int64
	OverlayPressureBytes int64
	ApplyBatchBytes      int
	CommitTracking             bool
	StartFenced                bool
	DeferEngineApply           bool
	OnOverlayPressure          func()
	OnMigrationSessionActivity func()
	Logger                     *slog.Logger

	// Optional package-local test hooks for fault/metrics injection.
	wrapEngine    func(kvengine.Engine) kvengine.Engine
	healthStatsFn func() kvpebble.PebbleHealthStats
}

func defaultKVPartitionIDForGroup(groupID uint32) partition.PartitionID {
	if groupID == 0 {
		return 1
	}
	return partition.PartitionID(groupID)
}

type kvGroupPartition struct {
	partgroup.LifecycleState

	group        *KVGroup
	pebbleHandle *pebblepool.PartitionHandle
	memHandle    *pebblepool.MemPartitionHandle
	rawEng       *kvpool.Engine
	tbl          *kvengine.Table
	log          *kvGroupPartitionLog

	sweepCursor []byte
	sweepInit   bool
}

func (p *kvGroupPartition) lifecycleState() *partgroup.LifecycleState {
	return &p.LifecycleState
}

func (p *kvGroupPartition) isActiveForSweep() bool {
	p.Mu.RLock()
	ok := p.Active && p.LocalEpoch.Valid() && p.CPActivatedEpoch >= p.LocalEpoch && !p.Frozen && !p.FreezeFencing && !p.Reclaimed && !p.ReclaimFencing
	p.Mu.RUnlock()
	return ok && p.tbl != nil
}

func (p *kvGroupPartition) isSweepable() bool {
	return p.isActiveForSweep() && p.tbl.HasSweepableData()
}

func (p *kvGroupPartition) getSweepCursor(seed uint64, externalCursor []byte, useExternal bool) []byte {
	p.Mu.Lock()
	defer p.Mu.Unlock()
	if useExternal {
		p.sweepInit = true
		p.sweepCursor = externalCursor
		return externalCursor
	}
	if !p.sweepInit {
		p.sweepCursor = kvengine.SweepStartCursor(seed)
		p.sweepInit = true
	}
	return p.sweepCursor
}

func (p *kvGroupPartition) setSweepCursor(next []byte) {
	p.Mu.Lock()
	p.sweepCursor = next
	p.sweepInit = true
	p.Mu.Unlock()
}

func (p *kvGroupPartition) resetSweepCursor() {
	p.Mu.Lock()
	p.sweepCursor = nil
	p.sweepInit = false
	p.Mu.Unlock()
}

// ResetSweepCursors clears per-partition TTL sweep cursors and resets the
// round-robin partition cursor across all hosted partitions (called when a
// primary demotes, fences, or closes).
func (g *KVGroup) ResetSweepCursors() {
	g.nextSweepPartID.Store(0)
	for _, p := range g.sortedPartitionsSnapshot() {
		p.resetSweepCursor()
	}
}

// NextSweepPartitionID returns the current round-robin TTL sweep start PartitionID.
func (g *KVGroup) NextSweepPartitionID() partition.PartitionID {
	return partition.PartitionID(g.nextSweepPartID.Load())
}

// SetNextSweepPartitionID updates the round-robin TTL sweep start PartitionID.
func (g *KVGroup) SetNextSweepPartitionID(id partition.PartitionID) {
	g.nextSweepPartID.Store(uint64(id))
}

func (p *kvGroupPartition) closeHandles() {
	p.Retired.Store(true)
	if p.log != nil {
		p.log.retired.Store(true)
	}
	if p.rawEng != nil {
		_ = p.rawEng.Close()
	}
}

type kvGroupApplyEntry struct {
	lsn          uint64
	partID       partition.PartitionID
	isControl    bool
	skip         bool
	ctrl         partgroup.ControlOp
	lastPartSeq  partition.PartitionSeq
	payloadBytes int32
	memCommitted bool
	ready        chan struct{}
}

func (e *kvGroupApplyEntry) EntryLSN() uint64                   { return e.lsn }
func (e *kvGroupApplyEntry) EntryPartID() partition.PartitionID { return e.partID }
func (e *kvGroupApplyEntry) EntryPayloadBytes() int32           { return e.payloadBytes }
func (e *kvGroupApplyEntry) EntrySkip() bool                    { return e.skip }
func (e *kvGroupApplyEntry) SetEntrySkip(v bool)                { e.skip = v }
func (e *kvGroupApplyEntry) EntryControlOp() (byte, bool)       { return e.ctrl.Op, e.isControl }
func (e *kvGroupApplyEntry) EntryMemCommitted() bool            { return e.memCommitted }
func (e *kvGroupApplyEntry) SetEntryMemCommitted(v bool)        { e.memCommitted = v }

// KVGroup hosts 0..N logical KV partitions owned by (or staging on) one
// physical PacificA replication group (GroupID == ShardID) backed by a
// node-wide pebblepool.DB or pebblepool.MemDB and ONE shard.Runtime.
type KVGroup struct {
	groupID              uint32
	nodeID               string
	traceSink            func(TraceEvent)
	clock                sys.Clock
	logger               *slog.Logger
	walCoord             *wal.NodeWALCoordinator
	wal                  *wal.WAL
	pebbleDB             *pebblepool.DB
	memDB                *pebblepool.MemDB
	wrapEngine           func(kvengine.Engine) kvengine.Engine
	healthStatsFn        func() kvpebble.PebbleHealthStats
	installMarker        partgroup.InstallMarkerHelper
	memSnap              partgroup.MemGroupSnapStore
	metaFS               sys.FileStore
	overlayBytes         int64
	overlayBytesOverride atomic.Int64
	applyBatchBytes      int
	deferEngineApply     bool

	engAdapter *kvGroupEngine
	staging    *kvGroupStaging

	partGroupRuntime
	rt   *shard.Runtime
	meta partgroup.Meta[*kvGroupPartition]

	applyQ     partgroup.ApplyQueue[kvGroupApplyEntry, *kvGroupApplyEntry]
	stageCoord partgroup.StageCoord

	maxOverlayBytes atomic.Int64
	nextSweepPartID atomic.Uint64

	// Group-level catchup snapshot state.
	snap kvGroupSnapState

	// Per-partition live migration session state.
	partMig partgroup.SnapSessionTable[*partSnapReadSession, *partSnapInstallBuffer]

	// White-box test hooks specific to KVGroup.
	afterTailStageHook        atomic.Pointer[func(int)]
	beforeControlRollbackHook atomic.Pointer[func()]
}

var (
	_ shardStore                  = (*KVGroup)(nil)
	_ followerStore               = (*KVGroup)(nil)
	_ stagedFollowerStore         = (*KVGroup)(nil)
	_ commitTrackedStore          = (*KVGroup)(nil)
	_ contextFlushPendingStore    = (*KVGroup)(nil)
	_ healthCheckStore            = (*KVGroup)(nil)
	_ reclaimableStore            = (*KVGroup)(nil)
	_ contextReclaimableStore     = (*KVGroup)(nil)
	_ stuckFencedEscalatableStore = (*KVGroup)(nil)
	_ deferredApplyShard          = (*KVGroup)(nil)
	_ io.Closer                   = (*KVGroup)(nil)
	_ FileSnapshotStore           = (*KVGroup)(nil)
)

// OpenKVGroup opens a multi-partition KVGroup backed by cfg.PebbleDB or cfg.MemDB.
func OpenKVGroup(cfg KVGroupConfig) (*KVGroup, error) {
	if cfg.PebbleDB == nil && cfg.MemDB == nil {
		return nil, fmt.Errorf("cluster: KVGroupConfig requires PebbleDB or MemDB: %w", statestore.ErrInvalidArg)
	}
	if cfg.OverlayBytes < 0 || cfg.ApplyBatchBytes < 0 || cfg.OverlayPressureBytes < 0 {
		return nil, fmt.Errorf("cluster: KVGroupConfig sizes must be non-negative: %w", statestore.ErrInvalidArg)
	}
	clk := cfg.Clock
	if clk == nil {
		clk = sys.NewRealClock()
	}
	w := shard.ResolveWAL(cfg.WAL, cfg.WALCoord)
	overlayLimit := cfg.OverlayBytes
	if overlayLimit == 0 {
		overlayLimit = kvengine.DefaultOverlayBytes
	}
	pressureBytes := cfg.OverlayPressureBytes
	if pressureBytes == 0 {
		pressureBytes = overlayLimit / 2
	}

	var markerMgr *pebblesnap.Manager
	if cfg.PebbleDB != nil && cfg.SnapshotDir != "" {
		pfs := cfg.PebbleFS
		if pfs == nil {
			pfs = vfs.Default
		}
		var err error
		markerMgr, err = pebblesnap.NewManagerWithLogger(cfg.SnapshotDir, pfs, cfg.Logger)
		if err != nil {
			return nil, fmt.Errorf("cluster: KVGroup marker manager: %w", err)
		}
	}

	metaFS := normalizeFileStore(cfg.MetaFS)
	g := &KVGroup{
		groupID:       cfg.GroupID,
		nodeID:        cfg.NodeID,
		traceSink:     cfg.TraceSink,
		clock:         clk,
		logger:        cfg.Logger,
		walCoord:      cfg.WALCoord,
		wal:           w,
		pebbleDB:      cfg.PebbleDB,
		memDB:         cfg.MemDB,
		wrapEngine:    cfg.wrapEngine,
		healthStatsFn: cfg.healthStatsFn,
		installMarker: partgroup.InstallMarkerHelper{
			MarkerMgr: markerMgr,
			MetaFS:    metaFS,
		},
		memSnap: partgroup.MemGroupSnapStore{
			GroupID: cfg.GroupID,
			MemDB:   cfg.MemDB,
			MetaFS:  metaFS,
			Name:    kvGroupMemSnapName,
			TmpName: kvGroupMemSnapTmpName,
		},
		metaFS:           metaFS,
		overlayBytes:     overlayLimit,
		applyBatchBytes:  cfg.ApplyBatchBytes,
		deferEngineApply: cfg.DeferEngineApply,
		meta:             partgroup.NewMeta[*kvGroupPartition](),
		partMig:          partgroup.NewSnapSessionTable[*partSnapReadSession, *partSnapInstallBuffer](partgroup.NextSnapIDSalt(), cfg.OnMigrationSessionActivity),
	}
	if cfg.DeferEngineApply {
		g.maxOverlayBytes.Store(overlayLimit)
	} else {
		g.maxOverlayBytes.Store(-1)
	}
	g.staging = &kvGroupStaging{group: g}
	g.engAdapter = &kvGroupEngine{group: g}

	var rtTraceSink shard.TraceSink
	var onCommitPersisted func(uint64)
	if cfg.TraceSink != nil {
		rtTraceSink = g.bridgeRuntimeTrace
		onCommitPersisted = func(persistedLSN uint64) {
			if persistedLSN > 0 {
				g.emitKVTrace("KV.PersistCommit", []any{persistedLSN}, map[string]any{"lsn": persistedLSN})
			}
		}
	}

	if err := partgroup.OpenRuntime(&g.partGroupRuntime, context.Background(), partgroup.RuntimeOpenConfig{
		GroupID:                       cfg.GroupID,
		Kind:                          ShardKindKV,
		LogLabel:                      "kvgroup",
		NodeID:                        cfg.NodeID,
		Engine:                        g.engAdapter,
		WAL:                           w,
		WALCoord:                      cfg.WALCoord,
		Clock:                         clk,
		Logger:                        cfg.Logger,
		DirtySet:                      cfg.DirtySet,
		StartFenced:                   cfg.StartFenced,
		CommitTracking:                cfg.CommitTracking,
		DeferEngineApply:              cfg.DeferEngineApply,
		AlwaysCommitOverlayVisibility: true,
		OverlayLimitBytes:             overlayLimit,
		OverlayPressureBytes:          pressureBytes,
		OnOverlayPressure:             cfg.OnOverlayPressure,
		ReclaimTimeout:                defaultKVReclaimFlushTimeout,
		TraceSink:                     rtTraceSink,
		Hooks: partgroup.RuntimeHooks{
			MapErr: mapKVShardErr,
			OnFence: func() {
				g.partMig.CloseAllReads()
			},
			OnSetFenced: func(requestedFenced, nowFenced bool) {
				if requestedFenced {
					g.partMig.CloseAllReads()
					g.emitKVTrace("KV.Fence", nil, nil)
				} else if !nowFenced {
					g.emitKVTrace("KV.Unfence", nil, nil)
				}
			},
			OnAfterUnfenceFollower: func(uint64) {
				g.partMig.CloseAllReads()
			},
			OnRebuild: func(maxLSN uint64) {
				g.emitKVTrace("KV.TruncateOverlay", []any{maxLSN}, map[string]any{"target_lsn": maxLSN})
			},
			OnReclaimPreflight: func() {
				g.EvictExpiredMigrationSessions()
			},
			OnCommitPersisted: onCommitPersisted,
		},
	}); err != nil {
		_ = g.engAdapter.Close()
		return nil, err
	}
	g.rt = g.Runtime()
	g.emitKVTrace("KV.Open", nil, nil)
	return g, nil
}

// SetTail wires an optional live replication Tail notified on primary Finish.
func (g *KVGroup) SetTail(tail *Tail) {
	if tail == nil {
		g.SetTailPublisher(nil)
		return
	}
	g.SetTailPublisher(kvTailAdapter{tail: tail})
}

func (g *KVGroup) log() *slog.Logger { return defaultLogger(g.logger) }

// HasInstallMarker reports whether an incomplete install marker is present.
func (g *KVGroup) HasInstallMarker() (bool, error) { return g.hasInstallMarker() }

func (g *KVGroup) effectiveOverlayBudget() int64 {
	if v := g.overlayBytesOverride.Load(); v > 0 {
		return v
	}
	if g.overlayBytes > 0 {
		return g.overlayBytes
	}
	return kvengine.DefaultOverlayBytes
}

// OverlayBudget returns the group's overlay memory budget in bytes.
func (g *KVGroup) OverlayBudget() int64 { return g.effectiveOverlayBudget() }

// MaxOverlayBytes returns the group's effective overlay memory budget in bytes.
func (g *KVGroup) MaxOverlayBytes() int64 {
	if g == nil {
		return 0
	}
	if capBytes := g.maxOverlayBytes.Load(); capBytes > 0 {
		return capBytes
	}
	return g.effectiveOverlayBudget()
}

// SetMaxOverlayBytes dynamically updates the group-wide overlay memory budget
// and propagates it to all hosted partition tables.
func (g *KVGroup) SetMaxOverlayBytes(maxBytes int64) {
	if g == nil {
		return
	}
	if maxBytes <= 0 {
		maxBytes = kvengine.DefaultOverlayBytes
	}
	g.overlayBytesOverride.Store(maxBytes)
	if g.deferEngineApply {
		g.maxOverlayBytes.Store(maxBytes)
	}
	g.meta.Mu.RLock()
	for _, p := range g.meta.Partitions {
		if p.tbl != nil {
			p.tbl.SetOverlayBudget(maxBytes)
		}
	}
	g.meta.Mu.RUnlock()
}

// OverlayBytes returns the total overlay memory usage across all hosted partitions.
func (g *KVGroup) OverlayBytes() int64 {
	if g == nil {
		return 0
	}
	g.meta.Mu.RLock()
	var total int64
	for _, p := range g.meta.Partitions {
		if p.tbl != nil {
			total += p.tbl.OverlayBytes()
		}
	}
	g.meta.Mu.RUnlock()
	return total
}

// ValueReads returns total Pebble value-blob reads across all hosted partitions.
func (g *KVGroup) ValueReads() int64 {
	g.meta.Mu.RLock()
	var total int64
	for _, p := range g.meta.Partitions {
		if p.rawEng != nil {
			total += p.rawEng.ValueReads()
		}
	}
	g.meta.Mu.RUnlock()
	return total
}

// -----------------------------------------------------------------------------
// Partition Management & Access Control
// -----------------------------------------------------------------------------

// MarkCPActivated records that the control plane has durably committed
// OwnerActivated == true for (partID, epoch) on this group.
func (g *KVGroup) MarkCPActivated(partID partition.PartitionID, epoch partition.OwnershipEpoch) {
	_, _, _ = g.meta.MarkCPActivated(partID, epoch, (*kvGroupPartition).lifecycleState)
}

// isStaleDataRecord reports whether a WAL data record for (partID, envEpoch,
// lastSeq) is already superseded by durable engine state (e.g. after a G1->G2->G1
// bounce-back, including an empty partition bounce-back, or a flushed higher
// epoch). Never uses speculative in-memory epoch.
func (g *KVGroup) isStaleDataRecord(partID partition.PartitionID, envEpoch partition.OwnershipEpoch, lastSeq partition.PartitionSeq) bool {
	if envEpoch < g.meta.ReclaimedBelowFor(partID) {
		return true
	}
	p := g.partition(partID)
	if p == nil || p.rawEng == nil {
		return false
	}
	m := p.rawEng.Meta()
	if m.State == pebblepool.StateDeleted {
		return envEpoch < partition.OwnershipEpoch(m.ReclaimedBelowEpoch)
	}
	engEpoch := partition.OwnershipEpoch(m.OwnershipEpoch)
	if envEpoch < engEpoch {
		return true
	}
	if envEpoch == engEpoch && lastSeq > 0 && lastSeq <= partition.PartitionSeq(m.AppliedPartitionSeq) {
		return true
	}
	return false
}

// isStaleControlRecord reports whether a WAL control record is already superseded
// by durable reclaim tombstones or a newer durable partition epoch in pebblepool.
func (g *KVGroup) isStaleControlRecord(partID partition.PartitionID, ctrl partControlOp) bool {
	var meta pebblepool.PartitionMeta
	if p := g.partition(partID); p != nil && p.rawEng != nil {
		meta = p.rawEng.Meta()
	}
	return partgroup.IsControlStale(ctrl, g.meta.ReclaimedBelowFor(partID), meta)
}

// validateSnapInstallLocalData checks whether this replica holds the required
// local snapshot data for partOpSnapInstall (or, for snapSeq==0, does not
// hold stale non-empty/earlier-epoch keys that would silently survive).
func (g *KVGroup) validateSnapInstallLocalData(partID partition.PartitionID, ctrl partControlOp) error {
	p := g.partition(partID)
	var meta pebblepool.PartitionMeta
	hasPart := p != nil && p.rawEng != nil
	if hasPart {
		meta = p.rawEng.Meta()
	}
	return partgroup.ValidateSnapInstallLocalData(partID, ctrl, hasPart, meta, nil)
}

func (g *KVGroup) partition(partID partition.PartitionID) *kvGroupPartition {
	p, _ := g.meta.Get(partID)
	return p
}

// TableForPartition returns the kvengine.Table for partID, or nil if not hosted.
func (g *KVGroup) TableForPartition(partID partition.PartitionID) *kvengine.Table {
	if p := g.partition(partID); p != nil {
		return p.tbl
	}
	return nil
}

// TableForKey resolves k through tbl (or default partition when tbl has no
// Partitions) and returns the owning partition's *kvengine.Table.
func (g *KVGroup) TableForKey(tbl *Table, k kvstore.Key) *kvengine.Table {
	if tbl != nil {
		if pr, _, ok := tbl.RouteKVKeyPartition(k); ok {
			return g.TableForPartition(pr.PartitionID)
		}
	}
	return g.Table()
}

// AllPartitionTables returns all non-reclaimed partition tables sorted by PartitionID.
func (g *KVGroup) AllPartitionTables() []*kvengine.Table {
	parts := g.sortedPartitionsSnapshot()
	out := make([]*kvengine.Table, 0, len(parts))
	for _, p := range parts {
		p.Mu.RLock()
		rec := p.Reclaimed
		p.Mu.RUnlock()
		if !rec && p.tbl != nil {
			out = append(out, p.tbl)
		}
	}
	return out
}

// Table returns the first active hosted partition's *kvengine.Table (sorted by
// PartitionID). If no partitions have been synced yet, it lazily opens the
// group's default partition so single-partition unit tests continue to work.
func (g *KVGroup) Table() *kvengine.Table {
	if g.rt.NeedsCatchup() || g.rt.Installing() || g.rt.Wiping() {
		return nil
	}
	parts := g.sortedPartitionsSnapshot()
	for _, p := range parts {
		p.Mu.RLock()
		ok := !p.Reclaimed && p.tbl != nil
		p.Mu.RUnlock()
		if ok {
			return p.tbl
		}
	}
	var tbl *kvengine.Table
	_ = g.rt.WithEnginePinned(false, func(_ shard.Engine) error {
		defaultID := defaultKVPartitionIDForGroup(g.groupID)
		if g.meta.ReclaimedBelowFor(defaultID) > 1 {
			return nil
		}
		p, err := g.ensurePartition(context.Background(), defaultID, 1, true, 1)
		if err != nil || p == nil {
			return nil
		}
		tbl = p.tbl
		return nil
	})
	return tbl
}

// WithTable runs fn against the group's primary/default Table while pinning the
// runtime engine open.
func (g *KVGroup) WithTable(fn func(tbl *kvengine.Table) error) error {
	if g.rt.Wiping() {
		return fmt.Errorf("%w: %w", engine.ErrFenced, shard.ErrFenced)
	}
	err := g.rt.WithEngine(func(shard.Engine) error {
		tbl := g.Table()
		if tbl == nil {
			return engine.ErrFenced
		}
		return fn(tbl)
	})
	return mapKVGroupWithTableErr(err)
}

// WithPartitionTable runs fn against part's kvengine.Table while pinning the
// runtime engine open so concurrent WipeForInstall or Close waits for fn.
func (g *KVGroup) WithPartitionTable(part *kvGroupPartition, fn func(tbl *kvengine.Table) error) error {
	if part == nil || part.tbl == nil {
		return ErrPartNotFound
	}
	if g.rt.Wiping() {
		return fmt.Errorf("%w: %w", engine.ErrFenced, shard.ErrFenced)
	}
	err := g.rt.WithEngine(func(shard.Engine) error {
		if part.Retired.Load() || (part.log != nil && part.log.retired.Load()) {
			return engine.ErrFenced
		}
		return fn(part.tbl)
	})
	return mapKVGroupWithTableErr(err)
}

func mapKVGroupWithTableErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, shard.ErrClosed) {
		return fmt.Errorf("%w: %w", engine.ErrEngineClosed, err)
	}
	if errors.Is(err, shard.ErrNeedsCatchup) || errors.Is(err, shard.ErrFenced) {
		return fmt.Errorf("%w: %w", engine.ErrFenced, err)
	}
	return err
}

func (g *KVGroup) withPartitionMutation(
	ctx context.Context,
	part *kvGroupPartition,
	reqEpoch partition.OwnershipEpoch,
	fn func(context.Context, *kvengine.Table) error,
) error {
	if part == nil {
		return ErrPartNotFound
	}
	if err := part.BeginWrite(reqEpoch); err != nil {
		return err
	}
	defer part.EndWrite()

	ctx, finish := engine.WithDeferredPostCommitWait(ctx)
	defer finish()
	return g.WithPartitionTable(part, func(tbl *kvengine.Table) error {
		return fn(ctx, tbl)
	})
}

// PartitionForAccess validates partition hosting, active/activated status,
// freeze fencing, and OwnershipEpoch for a client read or write.
func (g *KVGroup) PartitionForAccess(
	partID partition.PartitionID,
	reqEpoch partition.OwnershipEpoch,
	isWrite bool,
) (*kvGroupPartition, kvPartReadToken, error) {
	if !partID.Valid() {
		return nil, kvPartReadToken{}, ErrPartNotFound
	}
	part := g.partition(partID)
	if part == nil {
		return nil, kvPartReadToken{}, ErrPartNotFound
	}
	tok, err := part.CheckAccess(reqEpoch)
	if err != nil {
		return nil, kvPartReadToken{}, err
	}
	_ = isWrite
	return part, tok, nil
}

// ActiveSweepPartitions returns all hosted partitions eligible for primary TTL
// sweep (owned, active, CP-activated, unfrozen, non-reclaimed), rotated to
// start at the first partition with PartitionID >= nextSweepPartID (wrapping to
// index 0) for round-robin fairness across hosted partitions. When
// requireSweepableData is true, partitions without TTL keys are skipped.
func (g *KVGroup) ActiveSweepPartitions(requireSweepableData bool) []*kvGroupPartition {
	parts := g.sortedPartitionsSnapshot()
	out := make([]*kvGroupPartition, 0, len(parts))
	for _, p := range parts {
		if requireSweepableData {
			if p.isSweepable() {
				out = append(out, p)
			}
		} else if p.isActiveForSweep() {
			out = append(out, p)
		}
	}
	if len(out) <= 1 {
		return out
	}
	startID := g.NextSweepPartitionID()
	if startID == 0 {
		return out
	}
	startIdx := 0
	for i, p := range out {
		if p.PartID >= startID {
			startIdx = i
			break
		}
	}
	if startIdx == 0 {
		return out
	}
	rotated := make([]*kvGroupPartition, len(out))
	n := copy(rotated, out[startIdx:])
	copy(rotated[n:], out[:startIdx])
	return rotated
}

// SyncPartitionsFromTable ensures all KV partitions assigned to this group in
// tbl are opened in pebblepool and updates their monotonic cpActivatedEpoch so
// Step 6 write-fencing lifts immediately when CP commits OwnerActivated == true
// (even if SyncPartitionsFromTable arrives before ActivatePartition!).
func (g *KVGroup) SyncPartitionsFromTable(tbl *Table) error {
	if tbl == nil {
		return nil
	}
	err := g.rt.WithEnginePinned(false, func(_ shard.Engine) error {
		return g.syncPartitionsFromTablePinned(tbl)
	})
	if errors.Is(err, shard.ErrClosed) || errors.Is(err, shard.ErrFenced) || errors.Is(err, shard.ErrNeedsCatchup) {
		return nil
	}
	return err
}

func (g *KVGroup) syncPartitionsFromTablePinned(tbl *Table) error {
	if tbl == nil || g.rt.Closed() || g.rt.Installing() || g.rt.Wiping() || g.rt.NeedsCatchup() {
		return nil
	}
	return partgroup.SyncPartitionsFromTable(&g.meta, tbl, partgroup.SyncTableHooks[*kvGroupPartition]{
		GroupID:            g.groupID,
		Kind:               ShardKindKV,
		DefaultPartID:      defaultKVPartitionIDForGroup,
		StateOf:            (*kvGroupPartition).lifecycleState,
		SkipCreateEpochGT1: func() bool { return g.rt.Fenced() || g.rt.ReplicaOnly() },
		EnsurePartition: func(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, defaultActive bool, defaultCPActivatedEpoch partition.OwnershipEpoch) (*kvGroupPartition, bool, error) {
			p, err := g.ensurePartition(ctx, partID, epoch, defaultActive, defaultCPActivatedEpoch)
			return p, p != nil, err
		},
	})
}

func (g *KVGroup) buildPartitionTable(
	partID partition.PartitionID,
	rawEng *kvpool.Engine,
	part *kvGroupPartition,
) (*kvengine.Table, *kvGroupPartitionLog, error) {
	pLog := &kvGroupPartitionLog{
		group:  g,
		partID: partID,
	}
	var eng kvengine.Engine = &kvGroupReadObservingEngine{
		inner: rawEng,
		group: g,
	}
	if g.wrapEngine != nil {
		eng = g.wrapEngine(eng)
	}
	tbl, err := kvengine.NewTable(kvengine.TableOptions{
		Engine:               eng,
		Log:                  pLog,
		Clock:                g.clock,
		OverlayBytes:         g.effectiveOverlayBudget(),
		ApplyBatchBytes:      g.applyBatchBytes,
		PartitionID:          partID,
		OwnershipEpochFn:     part.OwnershipEpoch,
		UsePartitionEnvelope: true,
	})
	if err != nil {
		return nil, nil, err
	}
	if c := g.TrackedCommittedLSN(); c > 0 {
		tbl.AdvanceCommit(c)
	}
	pLog.table.Store(tbl)
	return tbl, pLog, nil
}

func (g *KVGroup) openPoolPartitionHandle(
	ctx context.Context,
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	createIfMissing bool,
) (*pebblepool.PartitionHandle, *pebblepool.MemPartitionHandle, *kvpool.Engine, error) {
	if g.pebbleDB != nil {
		var (
			h   *pebblepool.PartitionHandle
			err error
		)
		if createIfMissing {
			h, err = g.pebbleDB.OpenOrCreatePartition(ctx, g.groupID, partID, uint64(epoch))
		} else {
			h, err = g.pebbleDB.OpenPartition(g.groupID, partID)
		}
		if err != nil {
			return nil, nil, nil, err
		}
		eng, err := kvpool.New(h)
		if err != nil {
			_ = h.Close()
			return nil, nil, nil, err
		}
		return h, nil, eng, nil
	}
	if g.memDB != nil {
		var (
			h   *pebblepool.MemPartitionHandle
			err error
		)
		if createIfMissing {
			h, err = g.memDB.OpenOrCreatePartition(ctx, g.groupID, partID, uint64(epoch))
		} else {
			h, err = g.memDB.OpenPartition(g.groupID, partID)
		}
		if err != nil {
			return nil, nil, nil, err
		}
		eng, err := kvpool.NewMem(h)
		if err != nil {
			_ = h.Close()
			return nil, nil, nil, err
		}
		return nil, h, eng, nil
	}
	return nil, nil, nil, engine.ErrEngineClosed
}

func (g *KVGroup) ensurePartition(
	ctx context.Context,
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	defaultActive bool,
	defaultCPActivatedEpoch partition.OwnershipEpoch,
) (*kvGroupPartition, error) {
	if !partID.Valid() {
		return nil, partition.ErrInvalidPartitionID
	}
	if !epoch.Valid() {
		epoch = 1
	}

	g.meta.Mu.Lock()
	if existing, ok := g.meta.Partitions[partID]; ok {
		g.meta.Mu.Unlock()
		return existing, nil
	}
	if epoch < g.meta.ReclaimedBelow[partID] {
		g.meta.Mu.Unlock()
		return nil, ErrPartReclaimed
	}
	savedCP := g.meta.CPActivatedEpochs[partID]
	g.meta.Mu.Unlock()

	ph, mh, rawEng, err := g.openPoolPartitionHandle(ctx, partID, epoch, true)
	if err != nil {
		return nil, err
	}
	meta := rawEng.Meta()
	if meta.ReclaimedBelowEpoch > 0 {
		g.meta.RecordReclaimedBelow(partID, partition.OwnershipEpoch(meta.ReclaimedBelowEpoch))
		if epoch < partition.OwnershipEpoch(meta.ReclaimedBelowEpoch) {
			_ = rawEng.Close()
			return nil, ErrPartReclaimed
		}
	}
	if !defaultActive && meta.State == pebblepool.StateActive && meta.AppliedPartitionSeq == 0 && meta.AppliedGroupLSN == 0 {
		// Newly created staging partition: persist StateStaging so a crash or
		// catchup snapshot never promotes a staging copy to active.
		meta.State = pebblepool.StateStaging
		if err := rawEng.ApplyControlMeta(meta, 0); err != nil {
			_ = rawEng.Close()
			return nil, err
		}
	}
	effEpoch := partition.OwnershipEpoch(meta.OwnershipEpoch)
	if !effEpoch.Valid() {
		effEpoch = epoch
	}
	frozen := meta.State == pebblepool.StateFrozen
	active := frozen || (meta.State == pebblepool.StateActive && defaultActive)
	cpEp := max(defaultCPActivatedEpoch, savedCP)
	part := &kvGroupPartition{
		LifecycleState: partLifecycleState{
			PartID:           partID,
			LocalEpoch:       effEpoch,
			Active:           active,
			CPActivatedEpoch: cpEp,
			Frozen:           frozen,
			FreezeFencing:    frozen,
			FrozenEpoch:      partition.OwnershipEpoch(meta.FrozenEpoch),
			FrozenAtSeq:      partition.PartitionSeq(meta.FrozenAtSeq),
			CommittedSeq:     partition.PartitionSeq(meta.AppliedPartitionSeq),
		},
		group:        g,
		pebbleHandle: ph,
		memHandle:    mh,
		rawEng:       rawEng,
	}
	tbl, pLog, err := g.buildPartitionTable(partID, rawEng, part)
	if err != nil {
		_ = rawEng.Close()
		return nil, err
	}
	part.tbl = tbl
	part.log = pLog

	g.meta.Mu.Lock()
	if existing, ok := g.meta.Partitions[partID]; ok {
		g.meta.Mu.Unlock()
		part.closeHandles()
		return existing, nil
	}
	if epoch < g.meta.ReclaimedBelow[partID] {
		g.meta.Mu.Unlock()
		part.closeHandles()
		return nil, ErrPartReclaimed
	}
	g.meta.Partitions[partID] = part
	g.meta.Mu.Unlock()
	return part, nil
}

func (g *KVGroup) reopenPartitionAfterImport(
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	snapSeq partition.PartitionSeq,
	stagingTargetGen uint64,
	snapDigest uint64,
	active bool,
) (*kvGroupPartition, error) {
	ph, mh, rawEng, err := g.openPoolPartitionHandle(context.Background(), partID, epoch, false)
	if err != nil {
		return nil, err
	}
	// Do NOT mark snapInstalled = true or expose committedSeq = snapSeq until
	// PartOpSnapInstall commits via applyControlToMemory; otherwise an
	// uncommitted import advertises SnapInstalled/DurableSeq via PartitionStatus.
	part := &kvGroupPartition{
		LifecycleState: partLifecycleState{
			PartID:           partID,
			LocalEpoch:       epoch,
			Active:           active,
			CPActivatedEpoch: g.meta.CPActivatedEpochFor(partID),
			SnapInstalled:    false,
			SnapEpoch:        epoch,
			SnapSeq:          snapSeq,
			StagingTargetGen: stagingTargetGen,
			SnapDigest:       snapDigest,
			CommittedSeq:     0,
		},
		group:        g,
		pebbleHandle: ph,
		memHandle:    mh,
		rawEng:       rawEng,
	}
	tbl, pLog, err := g.buildPartitionTable(partID, rawEng, part)
	if err != nil {
		_ = rawEng.Close()
		return nil, err
	}
	part.tbl = tbl
	part.log = pLog

	g.meta.Mu.Lock()
	old := g.meta.Partitions[partID]
	g.meta.Partitions[partID] = part
	g.meta.Mu.Unlock()

	if old != nil {
		old.closeHandles()
	}
	return part, nil
}

func (g *KVGroup) reopenAllPartitionsFromDB(
	snapRecords map[partition.PartitionID]kvGroupSnapPartRecord,
	groupLSN uint64,
) error {
	var (
		entries []pebblepool.PartitionEntry
		err     error
	)
	if g.pebbleDB != nil {
		entries, err = g.pebbleDB.ListAllPartitions(g.groupID)
	} else if g.memDB != nil {
		entries, err = g.memDB.ListAllPartitions(g.groupID)
	} else {
		return engine.ErrEngineClosed
	}
	if err != nil {
		return err
	}

	nextParts := make(map[partition.PartitionID]*kvGroupPartition, len(entries))
	cleanupNext := func() {
		for _, p := range nextParts {
			p.closeHandles()
		}
	}

	for _, ent := range entries {
		if ent.Meta.ReclaimedBelowEpoch > 0 {
			g.meta.RecordReclaimedBelow(ent.PartitionID, partition.OwnershipEpoch(ent.Meta.ReclaimedBelowEpoch))
		}
		if ent.Meta.State == pebblepool.StateDeleted {
			continue
		}
		effEpoch := partition.OwnershipEpoch(ent.Meta.OwnershipEpoch)
		if !effEpoch.Valid() {
			effEpoch = 1
		}
		ph, mh, rawEng, err := g.openPoolPartitionHandle(context.Background(), ent.PartitionID, effEpoch, false)
		if err != nil {
			cleanupNext()
			return err
		}
		frozen := ent.Meta.State == pebblepool.StateFrozen
		active := ent.Meta.State == pebblepool.StateActive || frozen
		var (
			snapInstalled    bool
			snapEpoch        partition.OwnershipEpoch
			snapSeq          partition.PartitionSeq
			stagingTargetGen = ent.Meta.StagingTargetGen
			snapDigest       = ent.Meta.SnapDigest
		)
		if sr, ok := snapRecords[ent.PartitionID]; ok {
			active = sr.Meta.State == pebblepool.StateActive || sr.Meta.State == pebblepool.StateFrozen
			snapInstalled = sr.SnapInstalled
			snapEpoch = sr.SnapEpoch
			snapSeq = sr.SnapSeq
			if sr.Meta.StagingTargetGen > stagingTargetGen {
				stagingTargetGen = sr.Meta.StagingTargetGen
			}
			if sr.Meta.SnapDigest != 0 {
				snapDigest = sr.Meta.SnapDigest
			}
		} else if ent.Meta.State == pebblepool.StateStaging && ent.Meta.AppliedGroupLSN > 0 {
			snapInstalled = true
			snapEpoch = effEpoch
			snapSeq = partition.PartitionSeq(ent.Meta.AppliedPartitionSeq)
		}
		if stagingTargetGen > 0 {
			g.advanceStagingGen(ent.PartitionID, nil, stagingTargetGen, false)
		}
		var committedSeq partition.PartitionSeq
		if active || snapInstalled {
			committedSeq = partition.PartitionSeq(ent.Meta.AppliedPartitionSeq)
		}
		// Never pre-authorize CP activation from disk/snapshot state; wait for
		// SyncPartitionsFromTable (or preserve already-known cpActivatedEpoch).
		part := &kvGroupPartition{
			LifecycleState: partLifecycleState{
				PartID:           ent.PartitionID,
				LocalEpoch:       effEpoch,
				Active:           active,
				CPActivatedEpoch: g.meta.CPActivatedEpochFor(ent.PartitionID),
				Frozen:           frozen,
				FreezeFencing:    frozen,
				FrozenEpoch:      partition.OwnershipEpoch(ent.Meta.FrozenEpoch),
				FrozenAtSeq:      partition.PartitionSeq(ent.Meta.FrozenAtSeq),
				SnapInstalled:    snapInstalled,
				SnapEpoch:        snapEpoch,
				SnapSeq:          snapSeq,
				StagingTargetGen: stagingTargetGen,
				SnapDigest:       snapDigest,
				CommittedSeq:     committedSeq,
			},
			group:        g,
			pebbleHandle: ph,
			memHandle:    mh,
			rawEng:       rawEng,
		}
		tbl, pLog, err := g.buildPartitionTable(ent.PartitionID, rawEng, part)
		if err != nil {
			_ = rawEng.Close()
			cleanupNext()
			return err
		}
		if groupLSN > 0 {
			tbl.SetLastLSN(groupLSN)
		}
		part.tbl = tbl
		part.log = pLog
		nextParts[ent.PartitionID] = part
	}

	g.meta.Mu.Lock()
	oldParts := g.meta.Partitions
	g.meta.Partitions = nextParts
	g.meta.Mu.Unlock()

	for _, old := range oldParts {
		old.closeHandles()
	}

	g.applyQ.Reset(groupLSN)
	g.stageCoord.ResetStageCoord()

	g.AppliedGroupLSN.Store(groupLSN)
	return nil
}

func (g *KVGroup) closeAllPartitions() {
	g.meta.Mu.Lock()
	old := g.meta.Partitions
	g.meta.Partitions = make(map[partition.PartitionID]*kvGroupPartition)
	g.meta.Mu.Unlock()
	for _, p := range old {
		p.closeHandles()
	}
}

func (g *KVGroup) closeAllMigrationSessions() {
	g.partMig.CloseAll()
}

// EvictExpiredMigrationSessions closes any expired live-move read sessions and
// aborts any expired idle staging install buffers strictly off partMigMu.
func (g *KVGroup) EvictExpiredMigrationSessions() {
	g.partMig.EvictExpired(g.clock.MonoNow())
}

// HasActiveMigrationSessions reports in O(1) without locking whether any
// live-move read session, in-flight install buffer, or completed-install
// record is currently tracked on this KVGroup.
func (g *KVGroup) HasActiveMigrationSessions() bool {
	return g.partMig.HasActive()
}

// HasExpiredMigrationSessions reports whether any tracked live-move session on
// this KVGroup has exceeded its idle TTL.
func (g *KVGroup) HasExpiredMigrationSessions() bool {
	return g.partMig.HasExpired(g.clock.MonoNow())
}

func (g *KVGroup) hideAndResetGroupInDB(ctx context.Context) error {
	g.closeAllMigrationSessions()
	g.closeAllPartitions()

	if _, err := partgroup.HideAllPoolPartitions(ctx, g.pebbleDB, g.memDB, g.groupID); err != nil {
		return err
	}
	if g.pebbleDB == nil && g.memDB != nil {
		if err := g.removeMemGroupSnap(); err != nil {
			return err
		}
	}

	g.resetGroupMemory()
	return nil
}

func (g *KVGroup) resetGroupMemory() {
	g.meta.ResetMaps()
	g.applyQ.Reset(0)
	g.stageCoord.ResetStageCoord()
	g.ResetAllWatermarks()
}

func (g *KVGroup) setDBGroupAppliedLSN(lsn uint64) error {
	if g.pebbleDB != nil {
		return g.pebbleDB.SetGroupAppliedLSN(g.groupID, lsn)
	}
	if g.memDB != nil {
		return g.memDB.SetGroupAppliedLSN(g.groupID, lsn)
	}
	return engine.ErrEngineClosed
}

func (g *KVGroup) flushDBContext(ctx context.Context) (uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Snapshot appliedGroupLSN BEFORE FlushContext so every batch applied up to
	// lsn is guaranteed covered by this flush.
	lsn := g.AppliedGroupLSN.Load()
	if g.pebbleDB != nil {
		if err := g.pebbleDB.FlushContext(ctx); err != nil {
			return 0, err
		}
		return lsn, nil
	}
	if g.memDB != nil {
		if err := g.memDB.FlushContext(ctx); err != nil {
			return 0, err
		}
		if err := g.persistMemGroupSnap(ctx, lsn); err != nil {
			return 0, err
		}
		return lsn, nil
	}
	return 0, engine.ErrEngineClosed
}

func (g *KVGroup) enqueueApplyEntry(ent kvGroupApplyEntry) {
	g.applyQ.Enqueue(ent)
}

// applyCommittedControlUpTo applies in-memory state transitions for committed
// entries <= upTo so control ops (Freeze, Unfreeze, Activate, Reclaim, Init,
// SnapInstall) and committedSeq become visible immediately on AdvanceCommit
// before deferred Pebble apply completes.
func (g *KVGroup) applyCommittedControlUpTo(upTo uint64) {
	g.meta.ControlApplyMu.Lock()
	defer g.meta.ControlApplyMu.Unlock()

	toApply := g.applyQ.TakeUncommittedEntries(upTo, nil)

	for _, ent := range toApply {
		if ent.skip {
			continue
		}
		if !ent.isControl {
			if p := g.partition(ent.partID); p != nil && ent.lastPartSeq > 0 {
				p.Mu.Lock()
				if ent.lastPartSeq > p.CommittedSeq {
					p.CommittedSeq = ent.lastPartSeq
				}
				p.Mu.Unlock()
			}
			continue
		}
		g.applyControlToMemory(ent)
	}
}

func (g *KVGroup) applyControlToMemory(ent kvGroupApplyEntry) {
	// NOTE: Called from kvGroupStaging.AdvanceCommit while shard.Runtime.stageMu
	// is held! Must NEVER acquire kvengine.Table.qmu (lock-order inversion:
	// qmu -> stageMu) or perform Pebble/WAL I/O. Only pure in-memory lookups,
	// leaf p.mu, and atomic updates are permitted here.
	c := ent.ctrl
	if c.Op == partOpReclaim {
		// Record reclaimedBelow before taking p.mu (PartGroupMu -> PartGroupPartMu order).
		g.meta.RecordReclaimedBelow(ent.partID, c.ReclaimBelowEpoch)
	}
	p := g.partition(ent.partID)
	if p == nil {
		return
	}
	rb := g.meta.ReclaimedBelowFor(ent.partID)
	cpEp := g.meta.CPActivatedEpochFor(ent.partID)
	changed, _ := p.ApplyControlToMemory(c, ent.lsn, rb, cpEp)
	if !changed {
		return
	}
	switch c.Op {
	case partOpInit:
		g.meta.RecordCPActivatedEpoch(ent.partID, c.Epoch)
		if p.tbl != nil {
			p.tbl.SetOwnershipEpoch(c.Epoch)
		}
	case partOpSnapInstall:
		if p.tbl != nil {
			p.tbl.SetOwnershipEpoch(c.SnapEpoch)
		}
	case partOpUnfreeze:
		if cpEp >= c.ExpectedEpoch {
			g.meta.RecordCPActivatedEpoch(ent.partID, c.NewEpoch)
		}
		if p.tbl != nil {
			p.tbl.SetOwnershipEpoch(c.NewEpoch)
		}
	case partOpActivate:
		if p.tbl != nil {
			p.tbl.SetOwnershipEpoch(c.Epoch)
		}
	}
}

func (g *KVGroup) applyControlEntryToEngine(ent kvGroupApplyEntry) error {
	c := ent.ctrl
	// Ensure in-memory state has observed this control op first.
	if !ent.memCommitted {
		g.meta.ControlApplyMu.Lock()
		g.applyControlToMemory(ent)
		g.meta.ControlApplyMu.Unlock()
	}

	switch c.Op {
	case partOpInit:
		p, err := g.ensurePartition(context.Background(), ent.partID, c.Epoch, true, c.Epoch)
		if errors.Is(err, ErrPartReclaimed) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		if err != nil {
			return err
		}
		meta := p.rawEng.Meta()
		if meta.State == pebblepool.StateDeleted ||
			meta.OwnershipEpoch > uint64(c.Epoch) ||
			(meta.OwnershipEpoch == uint64(c.Epoch) && meta.State == pebblepool.StateFrozen) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		meta.State = pebblepool.StateActive
		meta.FrozenEpoch = 0
		meta.FrozenAtSeq = 0
		if uint64(c.Epoch) > meta.OwnershipEpoch {
			meta.OwnershipEpoch = uint64(c.Epoch)
		}
		meta.AppliedGroupLSN = ent.lsn
		if err := p.rawEng.ApplyControlMeta(meta, ent.lsn); err != nil {
			return err
		}
		p.tbl.SetLastLSN(ent.lsn)
		return nil

	case partOpSnapInstall:
		if g.isStaleControlRecord(ent.partID, c) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		if err := g.validateSnapInstallLocalData(ent.partID, c); err != nil {
			return err
		}
		var (
			p   *kvGroupPartition
			err error
		)
		if c.SnapSeq > 0 {
			p = g.partition(ent.partID)
		} else {
			p, err = g.ensurePartition(context.Background(), ent.partID, c.SnapEpoch, false, 0)
			if errors.Is(err, ErrPartReclaimed) {
				return g.setDBGroupAppliedLSN(ent.lsn)
			}
			if err != nil {
				return err
			}
		}
		meta := p.rawEng.Meta()
		if partgroup.IsControlStale(c, g.meta.ReclaimedBelowFor(ent.partID), meta) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		meta.State = pebblepool.StateStaging
		if uint64(c.SnapEpoch) > meta.OwnershipEpoch {
			meta.OwnershipEpoch = uint64(c.SnapEpoch)
		}
		if uint64(c.SnapSeq) > meta.AppliedPartitionSeq {
			meta.AppliedPartitionSeq = uint64(c.SnapSeq)
		}
		if c.TargetGen > meta.StagingTargetGen {
			meta.StagingTargetGen = c.TargetGen
		}
		if c.SnapDigest != 0 {
			meta.SnapDigest = c.SnapDigest
		}
		meta.AppliedGroupLSN = ent.lsn
		if err := p.rawEng.ApplyControlMeta(meta, ent.lsn); err != nil {
			return err
		}
		p.tbl.SetLastLSN(ent.lsn)
		p.tbl.AdvancePartitionSeqFloor(c.SnapSeq)
		return nil

	case partOpFreeze:
		p := g.partition(ent.partID)
		if p == nil || p.rawEng == nil {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		meta := p.rawEng.Meta()
		if meta.State == pebblepool.StateDeleted || meta.OwnershipEpoch != uint64(c.FrozenEpoch) {
			// Stale freeze from an earlier epoch (e.g. bounce-back); do not
			// clobber a newer epoch's active/staging partition.
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		meta.State = pebblepool.StateFrozen
		meta.FrozenEpoch = uint64(c.FrozenEpoch)
		meta.FrozenAtSeq = uint64(c.FrozenAtSeq)
		meta.AppliedGroupLSN = ent.lsn
		if err := p.rawEng.ApplyControlMeta(meta, ent.lsn); err != nil {
			return err
		}
		p.tbl.SetLastLSN(ent.lsn)
		return nil

	case partOpUnfreeze:
		p := g.partition(ent.partID)
		if p == nil || p.rawEng == nil {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		meta := p.rawEng.Meta()
		if meta.State == pebblepool.StateDeleted || meta.OwnershipEpoch >= uint64(c.NewEpoch) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		meta.State = pebblepool.StateActive
		meta.FrozenEpoch = 0
		meta.FrozenAtSeq = 0
		if uint64(c.NewEpoch) > meta.OwnershipEpoch {
			meta.OwnershipEpoch = uint64(c.NewEpoch)
		}
		meta.AppliedGroupLSN = ent.lsn
		if err := p.rawEng.ApplyControlMeta(meta, ent.lsn); err != nil {
			return err
		}
		p.tbl.SetLastLSN(ent.lsn)
		return nil

	case partOpActivate:
		if g.isStaleControlRecord(ent.partID, c) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		var (
			p   *kvGroupPartition
			err error
		)
		if c.ExpectedSeq > 0 {
			p = g.partition(ent.partID)
			if p == nil || p.rawEng == nil {
				return fmt.Errorf("%w: missing partition %d engine for activate expectedSeq=%d",
					shard.ErrNeedsCatchup, ent.partID, c.ExpectedSeq)
			}
		} else {
			p, err = g.ensurePartition(context.Background(), ent.partID, c.Epoch, true, 0)
			if errors.Is(err, ErrPartReclaimed) {
				return g.setDBGroupAppliedLSN(ent.lsn)
			}
			if err != nil {
				return err
			}
		}
		meta := p.rawEng.Meta()
		if meta.State == pebblepool.StateDeleted ||
			meta.OwnershipEpoch > uint64(c.Epoch) ||
			(meta.OwnershipEpoch == uint64(c.Epoch) && meta.State == pebblepool.StateFrozen) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		if c.ExpectedSeq > 0 && meta.AppliedPartitionSeq < uint64(c.ExpectedSeq) {
			return fmt.Errorf("%w: partition %d applied seq %d < activate expected seq %d",
				shard.ErrNeedsCatchup, ent.partID, meta.AppliedPartitionSeq, c.ExpectedSeq)
		}
		meta.State = pebblepool.StateActive
		meta.FrozenEpoch = 0
		meta.FrozenAtSeq = 0
		if uint64(c.Epoch) > meta.OwnershipEpoch {
			meta.OwnershipEpoch = uint64(c.Epoch)
		}
		meta.AppliedGroupLSN = ent.lsn
		if err := p.rawEng.ApplyControlMeta(meta, ent.lsn); err != nil {
			return err
		}
		p.tbl.SetLastLSN(ent.lsn)
		p.tbl.AdvancePartitionSeqFloor(c.ExpectedSeq)
		return nil

	case partOpReclaim:
		g.meta.RecordReclaimedBelow(ent.partID, c.ReclaimBelowEpoch)
		p := g.partition(ent.partID)
		hid := false
		if p != nil && p.rawEng != nil {
			engEpoch := partition.OwnershipEpoch(p.rawEng.Meta().OwnershipEpoch)
			p.Mu.RLock()
			memEpoch := p.LocalEpoch
			p.Mu.RUnlock()
			if engEpoch < c.ReclaimBelowEpoch && memEpoch < c.ReclaimBelowEpoch {
				var hideErr error
				if p.pebbleHandle != nil {
					hideErr = p.pebbleHandle.HideAndScheduleReclaimWithMeta(context.Background(), uint64(c.ReclaimBelowEpoch), ent.lsn)
				} else if p.memHandle != nil {
					hideErr = p.memHandle.HideAndScheduleReclaimWithMeta(context.Background(), uint64(c.ReclaimBelowEpoch), ent.lsn)
				} else {
					hideErr = p.rawEng.HideAndScheduleReclaim(context.Background())
				}
				if hideErr != nil && !errors.Is(hideErr, pebblepool.ErrPartitionDeleted) {
					return hideErr
				}
				g.meta.Mu.Lock()
				if g.meta.Partitions[ent.partID] == p {
					delete(g.meta.Partitions, ent.partID)
				}
				g.meta.Mu.Unlock()
				p.closeHandles()
				hid = hideErr == nil && (p.pebbleHandle != nil || p.memHandle != nil)
			}
		}
		// Detach & abort stale staging buffers and read sessions < reclaimBelowEpoch
		// on all replicas (including RF3 followers) outside g.mu using leaf partMigMu.
		g.partMig.ClearInstallsBelowEpoch(ent.partID, c.ReclaimBelowEpoch)
		g.partMig.CloseReadsBelowEpoch(ent.partID, c.ReclaimBelowEpoch)
		if hid {
			return nil
		}
		// Persist the durable partition tombstone before advancing the group
		// applied LSN even when the partition is already absent or not hidden.
		if g.pebbleDB != nil {
			if err := g.pebbleDB.RecordPartitionTombstone(context.Background(), g.groupID, ent.partID, uint64(c.ReclaimBelowEpoch)); err != nil {
				return err
			}
		}
		if g.memDB != nil {
			if err := g.memDB.RecordPartitionTombstone(context.Background(), g.groupID, ent.partID, uint64(c.ReclaimBelowEpoch)); err != nil {
				return err
			}
		}
		return g.setDBGroupAppliedLSN(ent.lsn)

	default:
		return fmt.Errorf("%w: unknown kv partition control op %d", ErrInvalidMessage, c.Op)
	}
}

// -----------------------------------------------------------------------------
// KVGroup health stats, purity-checked entry forwarders, and Close
// -----------------------------------------------------------------------------

func pebblePoolHealthStats(ps pebblepool.HealthStats) kvpebble.PebbleHealthStats {
	return kvpebble.PebbleHealthStats{
		CompactionErrors:       ps.CompactionErrors,
		FlushErrors:            ps.FlushErrors,
		OtherBgErrors:          ps.OtherBgErrors,
		WriteStallCount:        ps.WriteStallCount,
		WriteStallsActive:      ps.WriteStallActive,
		MemTableStalledBatches: ps.MemTableStallCount,
		MemTableStallUS:        ps.MemTableStallUS,
		L0StalledBatches:       ps.L0StallCount,
		L0StallUS:              ps.L0StallUS,
		LastBgErr:              ps.LastBgErr,
	}
}

func (g *KVGroup) HealthStats() KVHealthStats {
	es := g.ErrorStats()
	out := KVHealthStats{
		ApplyErrors:  es.ApplyErrors,
		FlushErrors:  es.FlushErrors,
		LastApplyErr: es.LastApplyErr,
		LastFlushErr: es.LastFlushErr,
	}
	if g.healthStatsFn != nil {
		out.Pebble = g.healthStatsFn()
	} else if g.pebbleDB != nil {
		out.Pebble = pebblePoolHealthStats(g.pebbleDB.HealthStats())
	}
	return out
}

// PebbleDB returns the shared pebblepool.DB backing this KVGroup, or nil for
// MemDB-backed groups.
func (g *KVGroup) PebbleDB() *pebblepool.DB {
	if g == nil {
		return nil
	}
	return g.pebbleDB
}

func (g *KVGroup) hasHealthStatsHook() bool {
	return g != nil && g.healthStatsFn != nil
}

// IsMemBacked reports whether this KVGroup is backed by an in-memory MemDB.
func (g *KVGroup) IsMemBacked() bool {
	return g != nil && g.memDB != nil
}

func (g *KVGroup) CompactionStats() (pebblepool.CompactionStats, bool) {
	if g == nil || g.pebbleDB == nil {
		return pebblepool.CompactionStats{}, false
	}
	return g.pebbleDB.CompactionStats(), true
}

func (g *KVGroup) HasSweepableData() bool {
	if g == nil {
		return false
	}
	g.meta.Mu.RLock()
	defer g.meta.Mu.RUnlock()
	for _, p := range g.meta.Partitions {
		if p.isSweepable() {
			return true
		}
	}
	return false
}

// Explicit 1-line delegates preserve AST FuncDecl entry points for
// TestApplyPurityKVGroup while sharing partGroupRuntime logic.
func (g *KVGroup) ApplyReplicated(recs []wal.Record) error {
	return g.partGroupRuntime.ApplyReplicated(recs)
}

func (g *KVGroup) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {
	return g.partGroupRuntime.ApplyReplicatedWithCommit(recs, leaderCommittedLSN)
}

func (g *KVGroup) RebuildFromWAL(maxLSN uint64) error {
	return g.partGroupRuntime.RebuildFromWAL(maxLSN)
}

func (g *KVGroup) Close() error {
	return g.rt.Close()
}

// -----------------------------------------------------------------------------
// KV.* trace bridge (KVPipeline conformance)
// -----------------------------------------------------------------------------

func (g *KVGroup) emitKVTrace(action string, params []any, extra map[string]any) {
	if g.traceSink == nil {
		return
	}
	var (
		fenced, needsCatchup, installing     bool
		committedLSN, appliedLSN, walLastLSN uint64
		term                                 uint64
	)
	if g.rt != nil {
		fenced = g.rt.Fenced()
		needsCatchup = g.rt.NeedsCatchup()
		installing = g.rt.Installing()
		committedLSN = g.rt.CommittedLSN()
		appliedLSN = g.rt.AppliedLSN()
		walLastLSN = g.rt.StagedLSN()
		term = g.rt.Term()
	}
	st := map[string]any{
		"node_id":       g.nodeID,
		"shard_id":      g.groupID,
		"kv_group":      g,
		"fenced":        fenced,
		"needs_catchup": needsCatchup,
		"installing":    installing,
		"committed_lsn": committedLSN,
		"applied_lsn":   appliedLSN,
		"wal_last_lsn":  walLastLSN,
		"term":          term,
	}
	for k, v := range extra {
		st[k] = v
	}
	g.traceSink(TraceEvent{
		Action: action,
		Params: params,
		State:  st,
	})
}

func (g *KVGroup) bridgeRuntimeTrace(ev shard.TraceEvent) {
	switch ev.Action {
	case "PrimaryLocalFsync":
		g.emitKVTrace("KV.Stage", []any{ev.RecordID.LSN}, map[string]any{"lsn": ev.RecordID.LSN})
	case "PrimaryFinishStage":
		if g.wal == nil {
			g.emitKVTrace("KV.Stage", []any{ev.RecordID.LSN}, map[string]any{"lsn": ev.RecordID.LSN})
		}
	case "FollowerAppendReplicated":
		g.emitKVTrace("KV.Stage", []any{ev.RecordID.LSN}, map[string]any{"replicated": true})
	case "AppendTermBarrier":
		g.emitKVTrace("KV.Stage", []any{ev.RecordID.LSN}, map[string]any{"lsn": ev.RecordID.LSN, "barrier": true})
	case "PrimaryPublishStoreCommit", "FollowerAdvanceCommit":
		g.emitKVTrace("KV.AdvanceCommit", []any{ev.RecordID.LSN}, map[string]any{"lsn": ev.RecordID.LSN})
	case "PersistCommit":
		g.emitKVTrace("KV.PersistCommit", []any{ev.RecordID.LSN}, map[string]any{"lsn": ev.RecordID.LSN})
	case "ApplyCompleteHead":
		g.emitKVTrace("KV.FinishApply", []any{ev.RecordID.LSN, ev.RecordID.LSN}, map[string]any{
			"target_lsn":      ev.RecordID.LSN,
			"eng_applied_lsn": ev.RecordID.LSN,
		})
	case "CompleteFence":
		g.emitKVTrace("KV.Fence", []any{ev.RecordID.Term, ev.RecordID.LSN}, nil)
	case "UnfencePrimary":
		g.emitKVTrace("KV.Unfence", []any{ev.RecordID.Term}, nil)
	case "CompleteUnfenceFollower":
		g.emitKVTrace("KV.Unfence", []any{ev.RecordID.Term}, map[string]any{"follower": true})
	case "FinishTruncate":
		g.emitKVTrace("KV.TruncateWAL", []any{ev.RecordID.LSN}, map[string]any{"target_lsn": ev.RecordID.LSN})
		g.emitKVTrace("KV.TruncateOverlay", []any{ev.RecordID.LSN}, map[string]any{"target_lsn": ev.RecordID.LSN})
	case "ReclaimCheckpointComplete":
		g.emitKVTrace("KV.StartReclaim", []any{ev.RecordID.LSN}, map[string]any{"flushed_lsn": ev.RecordID.LSN})
	case "ReclaimPublishFloor":
		g.emitKVTrace("KV.FinishReclaim", []any{ev.Watermarks.K, ev.RecordID.LSN}, map[string]any{"flushed_lsn": ev.Watermarks.K, "ckpt": ev.RecordID.LSN})
	case "ReclaimAbortStale":
		g.emitKVTrace("KV.FinishReclaim", []any{ev.Watermarks.K, uint64(0)}, map[string]any{"flushed_lsn": ev.Watermarks.K, "skipped": true})
	case "InstallStart":
		g.emitKVTrace("KV.BeginInstall", nil, nil)
	case "InstallComplete":
		g.emitKVTrace("KV.CompleteCatchupRestore", []any{ev.RecordID.Term, ev.RecordID.LSN}, map[string]any{"snap_lsn": ev.RecordID.LSN})
	}
}

// -----------------------------------------------------------------------------
// kvGroupPartitionLog: per-partition kvengine.Log delegating to KVGroup.rt
// -----------------------------------------------------------------------------

type kvGroupPartitionLog struct {
	group   *KVGroup
	partID  partition.PartitionID
	table   atomic.Pointer[kvengine.Table]
	retired atomic.Bool
}

var (
	_ kvengine.Log                = (*kvGroupPartitionLog)(nil)
	_ kvengine.BypassAdmissionLog = (*kvGroupPartitionLog)(nil)
)

func (l *kvGroupPartitionLog) isCurrentTable() bool {
	if l.retired.Load() {
		return false
	}
	tbl := l.table.Load()
	if tbl == nil {
		return false
	}
	p := l.group.partition(l.partID)
	return p != nil && p.tbl == tbl
}

func (l *kvGroupPartitionLog) Stage(payload []byte) (kvengine.Staged, error) {
	return l.stage(payload, false)
}

func (l *kvGroupPartitionLog) StageBypassAdmission(payload []byte) (kvengine.Staged, error) {
	return l.stage(payload, true)
}

func (l *kvGroupPartitionLog) stage(payload []byte, bypassAdmission bool) (kvengine.Staged, error) {
	g := l.group
	if g.rt.Closed() {
		return kvengine.Staged{}, engine.ErrEngineClosed
	}
	if !l.isCurrentTable() {
		return kvengine.Staged{}, engine.ErrFenced
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return kvengine.Staged{}, err
	}
	// Enforce group-wide overlay budget across sibling partitions.
	if !bypassAdmission {
		if budget := g.effectiveOverlayBudget(); budget > 0 && g.OverlayBytes() > budget {
			return kvengine.Staged{}, mapKVShardErr(kvstore.ErrOverlayFull)
		}
	}

	var lastSeq partition.PartitionSeq
	if env, err := partition.DecodeEnvelopeHeader(payload); err == nil {
		lastSeq, _ = env.LastSeq()
	}

	var st shard.Staged
	err := g.rt.WithEngine(func(shard.Engine) error {
		if !l.isCurrentTable() {
			return engine.ErrFenced
		}
		// Serialize rt.StageWithLSNHook + enqueueApplyEntry across sibling
		// partitions so applyQueue stays in strict ascending GroupLSN order and
		// stagingInFlightLSN pins concurrent appliers until the entry is
		// registered. The caller (kvengine.Table.appendLocked) holds its
		// partition's qmu until after enqueueLocked completes, so Apply(upTo)
		// waiting on that partition's qmu always observes the record in the
		// partition's overlay queue.
		//
		// Pooled-slice lifetime safety: StageWithLSNHook copies payload into
		// the WAL buffer inside AppendStagedWithLSNHook, and
		// kvGroupPartitionLog.Finish reconstructs shard.Staged{Record: st.Record}
		// with ownsPayload: false so Runtime.Finish clones Record.Payload before
		// replication/tail publication while Table still owns the pooled buffer.
		g.meta.StageOrderMu.Lock()
		defer g.meta.StageOrderMu.Unlock()

		var stageErr error
		st, stageErr = g.stageCoord.StageWithApplyHook(g.rt, payload, bypassAdmission, func(id shard.RecordID, _ uint64) error {
			g.enqueueApplyEntry(kvGroupApplyEntry{
				lsn:          id.LSN,
				partID:       l.partID,
				isControl:    false,
				lastPartSeq:  lastSeq,
				payloadBytes: int32(min(len(payload), math.MaxInt32)),
			})
			return nil
		})
		return stageErr
	})
	if err != nil {
		return kvengine.Staged{}, mapKVShardErr(err)
	}
	return kvengine.Staged{
		LSN:    st.ID.LSN,
		Gen:    (st.ID.StageGen << 32) | (st.ResetGen & 0xffffffff),
		Append: st.Append,
		Record: st.Record,
	}, nil
}

func (l *kvGroupPartitionLog) Finish(ctx context.Context, st kvengine.Staged) error {
	if st.LSN == 0 {
		return nil
	}
	g := l.group
	if g.rt.Closed() {
		return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, engine.ErrEngineClosed)
	}
	if !l.isCurrentTable() {
		return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, engine.ErrFenced)
	}
	shardStaged := shard.Staged{
		ID: shard.RecordID{
			Term:     st.Record.Term,
			LSN:      st.LSN,
			StageGen: st.Gen >> 32,
		},
		ResetGen: st.Gen & 0xffffffff,
		Append:   st.Append,
		Record:   st.Record,
	}
	if err := g.rt.Finish(ctx, shardStaged); err != nil {
		return mapKVShardErr(err)
	}
	if !l.isCurrentTable() {
		return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, engine.ErrFenced)
	}
	if !g.deferEngineApply && !g.rt.CommitTracking() {
		if err := g.PersistAndApplyCommitted(); err != nil {
			return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, err)
		}
	}
	return nil
}

func (l *kvGroupPartitionLog) WaitCommitted(ctx context.Context, lsn uint64) error {
	if l.group.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if !l.isCurrentTable() {
		return engine.ErrFenced
	}
	return mapKVShardErr(l.group.rt.WaitCommitted(ctx, lsn))
}

// -----------------------------------------------------------------------------
// kvGroupEngine: implements shard.Engine + optional capabilities
// -----------------------------------------------------------------------------

type kvGroupEngine struct {
	group *KVGroup
}

var (
	_ shard.Engine                  = (*kvGroupEngine)(nil)
	_ shard.InstallMarkerStore      = (*kvGroupEngine)(nil)
	_ shard.QuarantineMarkerStore   = (*kvGroupEngine)(nil)
	_ shard.BackgroundErrorChecker  = (*kvGroupEngine)(nil)
	_ shard.SnapshotInstallVerifier = (*kvGroupEngine)(nil)
	_ shard.SnapshotCutVerifier     = (*kvGroupEngine)(nil)
	_ shard.SnapshotInstallAborter  = (*kvGroupEngine)(nil)
	_ shard.LocalDataKeeper         = (*kvGroupEngine)(nil)
)

func (e *kvGroupEngine) Staging() shard.Staging { return e.group.staging }

func (e *kvGroupEngine) SpillForHeadroom(_ context.Context, _ uint64) error { return nil }

func (e *kvGroupEngine) Checkpoint(ctx context.Context, _ uint64, _ func(uint64) (uint64, error)) shard.CheckpointResult {
	e.group.EvictExpiredMigrationSessions()
	flushedLSN, err := e.group.flushDBContext(ctx)
	if err != nil {
		e.group.RecordFlushStats(err)
		return shard.CheckpointResult{Err: err}
	}
	e.group.RecordFlushSuccess()
	return shard.CheckpointResult{CoveredLSN: flushedLSN}
}

func (e *kvGroupEngine) Recover(ctx context.Context) (uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	g := e.group
	var (
		gm  pebblepool.GroupMeta
		ok  bool
		err error
	)
	if g.pebbleDB != nil {
		// without an entry in wal.ckpt, recovery sets the WAL floor to the LSN read
		// here plus one.  a reopen in the same process can read writes that are not
		// on disk.  if that floor is saved first, a power loss leaves a gap in the
		// WAL and the next open deletes the state of the group.
		if g.wal != nil && g.wal.Checkpoint(g.groupID) == 0 {
			if err := g.pebbleDB.FlushContext(ctx); err != nil {
				return 0, err
			}
		}
		gm, ok, err = g.pebbleDB.ReadGroupMeta(g.groupID)
	} else if g.memDB != nil {
		if err := g.loadMemGroupSnap(ctx); err != nil {
			return 0, err
		}
		gm, ok, err = g.memDB.ReadGroupMeta(g.groupID)
	} else {
		return 0, engine.ErrEngineClosed
	}
	if err != nil {
		return 0, err
	}
	var recoveredLSN uint64
	if ok {
		recoveredLSN = gm.AppliedGroupLSN
	}
	if err := g.reopenAllPartitionsFromDB(nil, recoveredLSN); err != nil {
		return 0, err
	}
	g.meta.Mu.RLock()
	for _, p := range g.meta.Partitions {
		if lsn := p.rawEng.AppliedLSN(); lsn > recoveredLSN {
			recoveredLSN = lsn
		}
	}
	g.meta.Mu.RUnlock()
	if g.memDB != nil && g.wal != nil && g.wal.Checkpoint(g.groupID) == 0 && recoveredLSN > 0 {
		if recoveredLSN > gm.AppliedGroupLSN {
			if err := g.memDB.SetGroupAppliedLSN(g.groupID, recoveredLSN); err != nil {
				return 0, err
			}
		}
		if err := g.memDB.FlushContext(ctx); err != nil {
			return 0, err
		}
		if g.metaFS != nil {
			if err := g.persistMemGroupSnap(ctx, recoveredLSN); err != nil {
				return 0, err
			}
		}
	}
	g.AppliedGroupLSN.Store(recoveredLSN)
	return recoveredLSN, nil
}

func (e *kvGroupEngine) OpenInstalledSnapshot(_ context.Context, _ shard.SnapshotCutManifest) (any, error) {
	if e.group.rt != nil && !e.group.rt.Installing() {
		return nil, errors.New("cluster: kvgroup snapshot install is not active")
	}
	return e.group.openStagedGroupSnapshot()
}

func (e *kvGroupEngine) VerifyCut(ctx context.Context, manifest shard.SnapshotCutManifest, opened any) (uint64, error) {
	snap, ok := opened.(*openedGroupSnapshot)
	if !ok || snap == nil {
		return 0, fmt.Errorf("cluster: unexpected opened kvgroup snapshot type %T", opened)
	}
	return e.group.commitGroupSnapshotInstall(ctx, manifest.SnapLSN, snap)
}

func (e *kvGroupEngine) VerifyInstalledSnapshot(ctx context.Context, expectedLSN uint64) (uint64, error) {
	manifest := shard.SnapshotCutManifest{SnapLSN: expectedLSN}
	opened, err := e.OpenInstalledSnapshot(ctx, manifest)
	if err != nil {
		return 0, err
	}
	return e.VerifyCut(ctx, manifest, opened)
}

func (e *kvGroupEngine) HasInstallMarker() (bool, error) { return e.group.hasInstallMarker() }
func (e *kvGroupEngine) WriteInstallMarker() error       { return e.group.writeInstallMarker() }
func (e *kvGroupEngine) RemoveInstallMarker() error      { return e.group.removeInstallMarker() }

func (e *kvGroupEngine) HasQuarantineMarker() (bool, error) { return false, nil }
func (e *kvGroupEngine) WriteQuarantineMarker() error       { return nil }
func (e *kvGroupEngine) RemoveQuarantineMarker() error      { return nil }

func (e *kvGroupEngine) QuarantineLocal(markerLSN, walLSN uint64) error {
	e.group.emitKVTrace("KV.QuarantineStep1", []any{markerLSN, walLSN}, nil)
	if err := e.group.hideAndResetGroupInDB(context.Background()); err != nil {
		return err
	}
	e.group.emitKVTrace("KV.QuarantineStep2", []any{markerLSN, walLSN}, nil)
	return nil
}

func (e *kvGroupEngine) WipeLocal() error {
	if err := e.group.hideAndResetGroupInDB(context.Background()); err != nil {
		return err
	}
	if e.group.rt != nil && e.group.rt.Installing() {
		e.group.prepareInstallStaging()
		return nil
	}
	e.group.emitKVTrace("KV.BeginInstall", nil, nil)
	return nil
}

func normalizeFileStore(fs sys.FileStore) sys.FileStore {
	if fs == nil {
		return nil
	}
	v := reflect.ValueOf(fs)
	if v.Kind() == reflect.Ptr && v.IsNil() {
		return nil
	}
	return fs
}

func (e *kvGroupEngine) KeepFS() sys.FileStore { return normalizeFileStore(e.group.metaFS) }

func (e *kvGroupEngine) KeepLocal() error {
	e.group.closeAllMigrationSessions()
	e.group.closeAllPartitions()
	e.group.resetGroupMemory()
	e.group.emitKVTrace("KV.BeginInstall", nil, nil)
	return nil
}

// KeptSummary reads group and partition checkpoint LSNs strictly read-only
// without opening partitions or mutating files on disk.
func (e *kvGroupEngine) KeptSummary() (uint64, map[string]uint64) {
	return partgroup.PoolKeptSummary(e.group.pebbleDB, e.group.memDB, e.group.groupID)
}

func (e *kvGroupEngine) OnInstallRollback() {
	e.group.clearInstallStaging()
}

func (e *kvGroupEngine) AbortSnapshotInstall() error {
	e.group.clearInstallStaging()
	if err := e.group.hideAndResetGroupInDB(context.Background()); err != nil {
		e.group.log().Error("statestore: failed to wipe local kvgroup during aborted snapshot install",
			"group_id", e.group.groupID, "err", err)
		return err
	}
	return nil
}

func (e *kvGroupEngine) BackgroundError() error {
	return partgroup.PoolBackgroundError(e.group.pebbleDB)
}

func (e *kvGroupEngine) ClassifyError(err error) (shard.ErrorClass, bool) {
	if err == nil {
		return shard.ClassNone, false
	}
	if kvengine.IsStorageCorruptionError(err) {
		return shard.ClassFatalStorage, true
	}
	if c, ok := partgroup.ClassifyError(err); ok {
		if c == shard.ClassCallerValidation && errors.Is(err, kvengine.ErrClosed) {
			return shard.ClassRuntimeControl, true
		}
		return c, true
	}
	return kvengine.ClassifyError(err)
}

func (e *kvGroupEngine) Close() error {
	e.group.closeAllMigrationSessions()
	e.group.closeAllPartitions()
	e.group.snap.mu.Lock()
	e.group.snap.pinsByID = nil
	e.group.snap.installing = false
	e.group.snap.incoming = nil
	e.group.snap.finalized = nil
	e.group.snap.mu.Unlock()
	return e.group.installMarker.Close()
}

// -----------------------------------------------------------------------------
// kvGroupStaging: implements shard.Staging for multi-partition RecPartitionBatch
// -----------------------------------------------------------------------------

type kvGroupStaging struct {
	group *KVGroup
}

var _ shard.Staging = (*kvGroupStaging)(nil)

func (s *kvGroupStaging) Admit(items []shard.AdmitItem) (bool, error) {
	if len(items) == 0 {
		return true, nil
	}
	g := s.group
	budget := g.maxOverlayBytes.Load()
	baseUsed := g.OverlayBytes()

	type batchOverlayItem struct {
		lsn     uint64
		partID  partition.PartitionID
		cost    int64
		lastSeq partition.PartitionSeq
	}
	var (
		inBatch     []batchOverlayItem
		inBatchCost int64
		prevSeqByP  = make(map[partition.PartitionID]partition.PartitionSeq)
	)

	getPrevSeq := func(pid partition.PartitionID) partition.PartitionSeq {
		if seq, ok := prevSeqByP[pid]; ok {
			return seq
		}
		if p := g.partition(pid); p != nil && p.tbl != nil {
			seq := p.tbl.LastPartitionSeq()
			prevSeqByP[pid] = seq
			return seq
		}
		prevSeqByP[pid] = 0
		return 0
	}

	truncateTracked := func(anchorLSN uint64) {
		kept := inBatch[:0]
		var keptCost int64
		clear(prevSeqByP)
		for _, item := range inBatch {
			if item.lsn <= anchorLSN {
				kept = append(kept, item)
				keptCost += item.cost
				prevSeqByP[item.partID] = item.lastSeq
			}
		}
		inBatch = kept
		inBatchCost = keptCost
		// Snapshot partitions under g.mu.RLock and release BEFORE querying
		// Table.qmu so we never hold g.mu across Table.qmu (P1-1 deadlock).
		parts := g.sortedPartitionsSnapshot()
		if anchorLSN == 0 {
			baseUsed = 0
			for _, p := range parts {
				if _, has := prevSeqByP[p.PartID]; !has && p.tbl != nil {
					prevSeqByP[p.PartID] = p.tbl.AppliedPartitionSeq()
				}
			}
		} else {
			for _, p := range parts {
				if _, has := prevSeqByP[p.PartID]; !has && p.tbl != nil {
					prevSeqByP[p.PartID] = p.tbl.PartSeqAtLSN(anchorLSN)
				}
			}
		}
	}

	for i := range items {
		it := &items[i]
		switch it.Kind {
		case shard.AdmitShardReset, shard.AdmitShardTruncate:
			truncateTracked(it.AnchorLSN)
		case shard.AdmitTermBarrier:
			if len(it.Payload) > 0 {
				if _, err := wal.DecodeTermBarrier(it.Payload); err != nil {
					return false, err
				}
			}
		case shard.AdmitEngineRecord:
			env, err := partition.DecodeEnvelope(it.Payload, true)
			if err != nil {
				return false, err
			}
			if partgroup.IsControlPayload(env.Payload) {
				ctrl, err := partgroup.DecodeControlPayload(env.Payload)
				if err != nil {
					return false, err
				}
				if g.isStaleControlRecord(env.PartitionID, ctrl) {
					continue
				}
				// P1-C: Check local snapshot presence BEFORE follower WAL append
				// so missing-snapshot or stale-local-key followers fail closed
				// without polluting their WAL.
				if ctrl.Op == partOpSnapInstall {
					if err := g.validateSnapInstallLocalData(env.PartitionID, ctrl); err != nil {
						return false, err
					}
					if cur := getPrevSeq(env.PartitionID); ctrl.SnapSeq > cur {
						prevSeqByP[env.PartitionID] = ctrl.SnapSeq
					}
				} else if ctrl.Op == partOpActivate {
					curSeq := getPrevSeq(env.PartitionID)
					if ctrl.ExpectedSeq > 0 && curSeq < ctrl.ExpectedSeq {
						return false, fmt.Errorf("%w: follower missing partition %d data for activate (have seq=%d, expected=%d)",
							shard.ErrNeedsCatchup, env.PartitionID, curSeq, ctrl.ExpectedSeq)
					}
					if ctrl.ExpectedSeq > curSeq {
						prevSeqByP[env.PartitionID] = ctrl.ExpectedSeq
					}
				}
				continue
			}

			lastSeq, err := env.LastSeq()
			if err != nil {
				return false, err
			}
			if g.isStaleDataRecord(env.PartitionID, env.OwnershipEpoch, lastSeq) {
				continue
			}
			prevSeq := getPrevSeq(env.PartitionID)
			if err := partition.ValidateContiguousNextSeq(prevSeq, env.FirstSeq); err != nil {
				return false, fmt.Errorf("cluster: kvgroup admit PartitionSeq %d after %d for part %d at LSN %d: %w",
					env.FirstSeq, prevSeq, env.PartitionID, it.LSN, err)
			}
			cost, err := kvengine.PayloadOverlayCost(env.Payload)
			if err != nil {
				return false, err
			}
			prevSeqByP[env.PartitionID] = lastSeq
			if budget >= 0 {
				if cost > budget || baseUsed > budget-cost || inBatchCost > budget-cost-baseUsed {
					return false, nil
				}
				inBatchCost += cost
			}
			inBatch = append(inBatch, batchOverlayItem{
				lsn:     it.LSN,
				partID:  env.PartitionID,
				cost:    cost,
				lastSeq: lastSeq,
			})
		}
	}
	return true, nil
}

func (s *kvGroupStaging) Add(lsn uint64, payload []byte) error {
	g := s.group
	env, err := partition.DecodeEnvelope(payload, true)
	if err != nil {
		return err
	}

	if partgroup.IsControlPayload(env.Payload) {
		ctrl, err := partgroup.DecodeControlPayload(env.Payload)
		if err != nil {
			return err
		}
		if g.isStaleControlRecord(env.PartitionID, ctrl) {
			if p := g.partition(env.PartitionID); p != nil && p.tbl != nil {
				p.tbl.SetLastLSN(lsn)
			}
			g.enqueueApplyEntry(kvGroupApplyEntry{
				lsn:    lsn,
				partID: env.PartitionID,
				skip:   true,
			})
			return nil
		}
		switch ctrl.Op {
		case partOpInit:
			if _, err := g.ensurePartition(context.Background(), env.PartitionID, ctrl.Epoch, false, 0); err != nil {
				return err
			}
		case partOpSnapInstall:
			if err := g.validateSnapInstallLocalData(env.PartitionID, ctrl); err != nil {
				return err
			}
			if ctrl.SnapSeq > 0 {
				if p := g.partition(env.PartitionID); p != nil && p.tbl != nil {
					p.tbl.AdvanceStagedPartitionSeqFloor(ctrl.SnapSeq)
				}
			} else {
				p, err := g.ensurePartition(context.Background(), env.PartitionID, ctrl.SnapEpoch, false, 0)
				if err != nil {
					return err
				}
				if p != nil && p.tbl != nil {
					p.tbl.AdvanceStagedPartitionSeqFloor(ctrl.SnapSeq)
				}
			}
		case partOpFreeze:
			if _, err := g.ensurePartition(context.Background(), env.PartitionID, ctrl.FrozenEpoch, false, 0); err != nil {
				return err
			}
		case partOpActivate:
			p := g.partition(env.PartitionID)
			if ctrl.ExpectedSeq > 0 {
				var have partition.PartitionSeq
				if p != nil && p.tbl != nil {
					have = p.tbl.LastPartitionSeq()
				}
				if p == nil || p.tbl == nil || have < ctrl.ExpectedSeq {
					return fmt.Errorf("%w: follower missing partition %d data for activate in Add (have seq=%d, expected=%d)",
						shard.ErrNeedsCatchup, env.PartitionID, have, ctrl.ExpectedSeq)
				}
			} else {
				var err error
				p, err = g.ensurePartition(context.Background(), env.PartitionID, ctrl.Epoch, false, 0)
				if err != nil {
					return err
				}
			}
			if p != nil && p.tbl != nil {
				p.tbl.AdvanceStagedPartitionSeqFloor(ctrl.ExpectedSeq)
			}
		}
		if p := g.partition(env.PartitionID); p != nil && p.tbl != nil {
			p.tbl.SetLastLSN(lsn)
		}
		g.enqueueApplyEntry(kvGroupApplyEntry{
			lsn:       lsn,
			partID:    env.PartitionID,
			isControl: true,
			ctrl:      ctrl,
		})
		return nil
	}

	lastSeq, err := env.LastSeq()
	if err != nil {
		return err
	}
	if g.isStaleDataRecord(env.PartitionID, env.OwnershipEpoch, lastSeq) {
		if p := g.partition(env.PartitionID); p != nil && p.tbl != nil {
			p.tbl.SetLastLSN(lsn)
		}
		g.enqueueApplyEntry(kvGroupApplyEntry{
			lsn:    lsn,
			partID: env.PartitionID,
			skip:   true,
		})
		return nil
	}

	// Data op: lazily create staging partition if needed during follower replay
	// (active=false, cpActivatedEpoch=0 so staging copies are never mistakenly
	// treated as active/sweepable until SyncPartitionsFromTable or PartOpActivate).
	part, err := g.ensurePartition(context.Background(), env.PartitionID, env.OwnershipEpoch, false, 0)
	if err != nil {
		return err
	}
	if err := part.tbl.AddReplicated(lsn, payload); err != nil {
		return err
	}
	g.enqueueApplyEntry(kvGroupApplyEntry{
		lsn:          lsn,
		partID:       env.PartitionID,
		isControl:    false,
		lastPartSeq:  lastSeq,
		payloadBytes: int32(min(len(payload), math.MaxInt32)),
	})
	return nil
}

func (s *kvGroupStaging) SetLastLSN(lsn uint64) {
	g := s.group
	g.applyQ.SetLastLSN(lsn)

	g.meta.Mu.RLock()
	for _, p := range g.meta.Partitions {
		if p.tbl != nil {
			p.tbl.SetLastLSN(lsn)
		}
	}
	g.meta.Mu.RUnlock()
}

func (s *kvGroupStaging) SetPersistedCommitLSN(lsn uint64) {
	s.group.SetPersistedCommitLSN(lsn)
}

func (s *kvGroupStaging) MinNonTruncatableLSN() uint64 {
	return s.group.MinNonTruncatableLSN()
}

func (s *kvGroupStaging) AdvanceCommit(lsn uint64) {
	g := s.group
	g.AdvanceCommittedLSN(lsn)
	g.meta.Mu.RLock()
	for _, p := range g.meta.Partitions {
		if p.tbl != nil {
			p.tbl.AdvanceCommit(lsn)
		}
	}
	g.meta.Mu.RUnlock()
	g.applyCommittedControlUpTo(lsn)
}

func (s *kvGroupStaging) Apply(upTo uint64) shard.ApplyResult {
	g := s.group
	clampedUpTo, clamped := g.stageCoord.ClampUpToByInFlight(upTo)
	if clamped && clampedUpTo <= g.AppliedGroupLSN.Load() && g.AppliedGroupLSN.Load() < upTo {
		return shard.ApplyResult{
			AppliedThrough: g.AppliedGroupLSN.Load(),
			WaitingOnStage: true,
		}
	}
	if g.rt != nil {
		g.emitKVTrace("KV.StartApply", []any{clampedUpTo}, map[string]any{"target_lsn": clampedUpTo})
	}
	waitingOnStage, err := g.applyUpToTracked(clampedUpTo)
	waitingOnStage = waitingOnStage || (clamped && g.AppliedGroupLSN.Load() < upTo)
	g.RecordApplyStats(upTo, err)
	return shard.ApplyResult{
		AppliedThrough: g.AppliedGroupLSN.Load(),
		WaitingOnStage: waitingOnStage,
		Err:            err,
	}
}

func (g *KVGroup) applyUpTo(upTo uint64) error {
	for {
		prev := g.AppliedGroupLSN.Load()
		waiting, err := g.applyUpToTracked(upTo)
		if err != nil || waiting || g.AppliedGroupLSN.Load() >= upTo || g.AppliedGroupLSN.Load() <= prev {
			return err
		}
	}
}

func (g *KVGroup) applyUpToTracked(upTo uint64) (waitingOnStage bool, err error) {
	if upTo == 0 {
		return false, nil
	}
	reqUpTo := upTo
	upTo, waitingOnStage = g.stageCoord.ClampUpToByInFlight(upTo)
	if upTo <= g.AppliedGroupLSN.Load() {
		return waitingOnStage && g.AppliedGroupLSN.Load() < reqUpTo, nil
	}
	// Ensure committed control transitions <= upTo are applied in memory.
	g.applyCommittedControlUpTo(upTo)

	for {
		g.applyQ.Lock()
		if clamped, w := g.stageCoord.ClampUpToByInFlight(upTo); w {
			upTo = clamped
			waitingOnStage = true
		}
		entries := g.applyQ.EntriesLocked()
		if len(entries) == 0 || entries[0].lsn > upTo {
			g.applyQ.Unlock()
			break
		}
		head := entries[0]
		if head.skip {
			g.applyQ.Unlock()
			if err := g.setDBGroupAppliedLSN(head.lsn); err != nil {
				return waitingOnStage && g.AppliedGroupLSN.Load() < reqUpTo, err
			}
			g.AdvanceAppliedGroupLSN(head.lsn)
			g.applyQ.PopHeads(1)
			continue
		}
		if !head.isControl {
			const (
				maxGroupApplyEntries = 512
				minApplyEntryBytes   = 384
			)
			maxBytes := g.applyBatchBytes
			if maxBytes <= 0 {
				maxBytes = kvengine.DefaultApplyBatchBytes
			}
			singlePartOnly := g.wrapEngine != nil

			var touchedBuf [8]kvGroupTouchedPart
			touched := touchedBuf[:0]
			addTouched := func(pid partition.PartitionID, lsn uint64) {
				for i := range touched {
					if touched[i].partID == pid {
						if lsn > touched[i].maxLSN {
							touched[i].maxLSN = lsn
						}
						return
					}
				}
				touched = append(touched, kvGroupTouchedPart{partID: pid, maxLSN: lsn})
			}

			var readyBuf [4]chan struct{}
			readyChs := readyBuf[:0]
			if head.ready != nil {
				readyChs = append(readyChs, head.ready)
			}

			spanLen := 1
			spanEndLSN := head.lsn
			spanBytes := max(int(head.payloadBytes), minApplyEntryBytes)
			firstRunLen := 1
			firstRunEndLSN := head.lsn
			inFirstRun := true
			addTouched(head.partID, head.lsn)

			// Collect a contiguous span of non-control, non-skip data entries
			// <= upTo across sibling partitions so interleaved writes commit in
			// ONE atomic Pebble batch. Stop strictly before any control or skip
			// boundary, and preserve single-partition runs when wrapEngine hooks
			// are installed.
			for spanLen < len(entries) && (singlePartOnly || spanLen < maxGroupApplyEntries) {
				next := entries[spanLen]
				if next.lsn > upTo || next.isControl || next.skip {
					break
				}
				if singlePartOnly && next.partID != head.partID {
					break
				}
				if !singlePartOnly {
					entryBytes := max(int(next.payloadBytes), minApplyEntryBytes)
					if spanBytes+entryBytes > maxBytes {
						break
					}
					spanBytes += entryBytes
				}
				if next.ready != nil {
					readyChs = append(readyChs, next.ready)
				}
				spanEndLSN = next.lsn
				addTouched(next.partID, next.lsn)
				if inFirstRun && next.partID == head.partID {
					firstRunLen++
					firstRunEndLSN = next.lsn
				} else {
					inFirstRun = false
				}
				spanLen++
			}
			g.applyQ.Unlock()

			// Wait for any StageReplicatedEnvelope enqueueLocked to finish
			// before reading any touched partition's overlay queue.
			for _, ch := range readyChs {
				<-ch
			}

			popLen := spanLen
			appliedLSN := spanEndLSN
			if len(touched) == 1 {
				part := g.partition(head.partID)
				if part != nil && part.tbl != nil {
					part.tbl.AdvanceCommit(spanEndLSN)
					if err := part.tbl.Apply(spanEndLSN); err != nil {
						return waitingOnStage && g.AppliedGroupLSN.Load() < reqUpTo, err
					}
				} else {
					if err := g.setDBGroupAppliedLSN(spanEndLSN); err != nil {
						return waitingOnStage && g.AppliedGroupLSN.Load() < reqUpTo, err
					}
				}
			} else {
				allValid := true
				for i := range touched {
					p := g.partition(touched[i].partID)
					if p == nil || p.tbl == nil || p.rawEng == nil {
						allValid = false
						break
					}
					touched[i].part = p
				}
				if allValid {
					if err := g.applyMultiPartitionSpan(touched, spanEndLSN); err != nil {
						return waitingOnStage && g.AppliedGroupLSN.Load() < reqUpTo, err
					}
				} else {
					// Fallback when any partition in the span is missing/reclaimed:
					// apply the first consecutive same-partition run and continue.
					popLen = firstRunLen
					appliedLSN = firstRunEndLSN
					part := g.partition(head.partID)
					if part != nil && part.tbl != nil {
						part.tbl.AdvanceCommit(firstRunEndLSN)
						if err := part.tbl.Apply(firstRunEndLSN); err != nil {
							return waitingOnStage && g.AppliedGroupLSN.Load() < reqUpTo, err
						}
					} else {
						if err := g.setDBGroupAppliedLSN(firstRunEndLSN); err != nil {
							return waitingOnStage && g.AppliedGroupLSN.Load() < reqUpTo, err
						}
					}
				}
			}
			g.AdvanceAppliedGroupLSN(appliedLSN)
			g.applyQ.PopHeads(popLen)
			continue
		}

		// Control op entry: apply atomically in strict GroupLSN order.
		g.applyQ.Unlock()
		if err := g.applyControlEntryToEngine(head); err != nil {
			return waitingOnStage && g.AppliedGroupLSN.Load() < reqUpTo, err
		}
		g.AdvanceAppliedGroupLSN(head.lsn)
		g.applyQ.PopHeads(1)
	}

	if clamped, w := g.stageCoord.ClampUpToByInFlight(upTo); w {
		upTo = clamped
		waitingOnStage = true
	}

	// Advance [0x00][groupID] for trailing control-only WAL records
	// (RecTermBarrier / RecShardReset) so WAL recovery & reclaim never lag.
	if g.AppliedGroupLSN.Load() < upTo {
		if err := g.setDBGroupAppliedLSN(upTo); err != nil {
			return waitingOnStage && g.AppliedGroupLSN.Load() < reqUpTo, err
		}
		g.AdvanceAppliedGroupLSN(upTo)
		g.meta.Mu.RLock()
		for _, p := range g.meta.Partitions {
			if p.tbl != nil {
				p.tbl.SetLastLSN(upTo)
			}
		}
		g.meta.Mu.RUnlock()
	}
	return waitingOnStage && g.AppliedGroupLSN.Load() < reqUpTo, nil
}

type kvGroupTouchedPart struct {
	partID partition.PartitionID
	maxLSN uint64
	part   *kvGroupPartition
}

// applyMultiPartitionSpan atomically commits committed overlay mutations across
// all touched partitions in ONE pebblepool batch (and updates [0x00][groupID]
// to spanEndLSN). On any error or panic before completion, every collected
// partition's overlay batch is aborted so no sibling loses overlay records.
func (g *KVGroup) applyMultiPartitionSpan(touched []kvGroupTouchedPart, spanEndLSN uint64) error {
	for i := range touched {
		touched[i].part.tbl.AdvanceCommit(touched[i].maxLSN)
	}

	type collectedPart struct {
		part *kvGroupPartition
		cb   kvengine.CollectedApplyBatch
	}
	var collectedBuf [8]collectedPart
	collected := collectedBuf[:0]
	var itemsBuf [8]kvpool.GroupBatchItem
	items := itemsBuf[:0]

	finished := false
	defer func() {
		if !finished {
			for i := range collected {
				collected[i].part.tbl.AbortApplyBatch(collected[i].cb)
			}
		}
	}()

	for i := range touched {
		p := touched[i].part
		cb, ok := p.tbl.CollectApplyBatch(touched[i].maxLSN)
		if !ok {
			continue
		}
		collected = append(collected, collectedPart{part: p, cb: cb})
		items = append(items, kvpool.GroupBatchItem{
			Engine:   p.rawEng,
			Muts:     cb.Muts,
			GroupLSN: cb.LastLSN,
			PartSeq:  cb.LastPartSeq,
		})
	}

	if len(items) > 0 {
		if err := kvpool.ApplyGroupBatch(g.groupID, spanEndLSN, items); err != nil {
			return err
		}
		for i := range collected {
			cb := collected[i].cb
			collected[i].cb = kvengine.CollectedApplyBatch{}
			collected[i].part.tbl.FinishApplyBatch(cb)
		}
		finished = true
		return nil
	}

	finished = true
	if g.AppliedGroupLSN.Load() < spanEndLSN {
		return g.setDBGroupAppliedLSN(spanEndLSN)
	}
	return nil
}

func (s *kvGroupStaging) Truncate(lsn uint64) {
	g := s.group
	pendingFreeze, pendingReclaim := g.applyQ.Truncate(lsn, g.AppliedGroupLSN.Load())
	g.TruncateCommittedLSN(lsn)

	parts := g.sortedPartitionsSnapshot()
	for _, p := range parts {
		if p.tbl != nil {
			p.tbl.Truncate(lsn)
		}
		// P1-4: Clear stuck freezeFencing/reclaimFencing when an uncommitted
		// control op was rolled back and no in-progress RPC or earlier queued op remains.
		p.ClearStuckFreezeFencing(pendingFreeze[p.PartID])
		p.ClearStuckReclaimFencing(pendingReclaim[p.PartID])
	}
	g.NotifyApplied()
}

// Reset implements shard.StagingResetter, clearing all staged overlay state
// and resetting group staging watermarks to baseLSN after snapshot install,
// RecShardReset to a lower LSN, or demotion rebuild.
func (s *kvGroupStaging) Reset(baseLSN uint64) {
	g := s.group
	g.applyQ.Reset(baseLSN)
	g.stageCoord.ResetStageCoord()
	g.ResetAppliedAndWatermarks(baseLSN)

	parts := g.sortedPartitionsSnapshot()
	for _, p := range parts {
		if p.tbl != nil {
			p.tbl.Truncate(baseLSN)
		}
		p.ClearStuckFreezeFencing(false)
		p.ClearStuckReclaimFencing(false)
	}
	g.NotifyApplied()
}

var _ shard.StagingResetter = (*kvGroupStaging)(nil)

func (s *kvGroupStaging) Bytes() int64 { return s.group.OverlayBytes() }

// -----------------------------------------------------------------------------
// kvGroupReadObservingEngine: routes all Table read errors to rt.RecordReadError
// while preserving all kvpool.Engine optional interfaces (PartitionSeqEngine,
// ValueGetterWithMaxBytes, ListSnapshotter, ListMetaScanner, RangeSnapshotter).
// -----------------------------------------------------------------------------

type kvGroupReadObservingEngine struct {
	inner *kvpool.Engine
	group *KVGroup
}

var (
	_ kvengine.Engine                  = (*kvGroupReadObservingEngine)(nil)
	_ kvengine.PartitionSeqEngine      = (*kvGroupReadObservingEngine)(nil)
	_ kvengine.ValueGetterWithMaxBytes = (*kvGroupReadObservingEngine)(nil)
	_ kvengine.ListSnapshotter         = (*kvGroupReadObservingEngine)(nil)
	_ kvengine.ListMetaScanner         = (*kvGroupReadObservingEngine)(nil)
	_ kvengine.RangeSnapshotter        = (*kvGroupReadObservingEngine)(nil)
)

func (e *kvGroupReadObservingEngine) observeReadErr(err error) {
	if err != nil && e.group != nil && e.group.rt != nil {
		e.group.rt.RecordReadError(err)
	}
}

func (e *kvGroupReadObservingEngine) Apply(muts []kvengine.Mutation, lsn uint64) error {
	return e.inner.Apply(muts, lsn)
}

func (e *kvGroupReadObservingEngine) ApplyWithPartitionSeq(muts []kvengine.Mutation, groupLSN uint64, partSeq partition.PartitionSeq) error {
	return e.inner.ApplyWithPartitionSeq(muts, groupLSN, partSeq)
}

func (e *kvGroupReadObservingEngine) AppliedLSN() uint64 { return e.inner.AppliedLSN() }

func (e *kvGroupReadObservingEngine) AppliedPartitionSeq() partition.PartitionSeq {
	return e.inner.AppliedPartitionSeq()
}

func (e *kvGroupReadObservingEngine) Get(k kvstore.Key) (kvstore.Meta, kvengine.Pinned, bool, error) {
	m, p, ok, err := e.inner.Get(k)
	e.observeReadErr(err)
	return m, p, ok, err
}

func (e *kvGroupReadObservingEngine) GetWithMaxBytes(k kvstore.Key, maxValBytes int) (kvstore.Meta, kvengine.Pinned, bool, error) {
	m, p, ok, err := e.inner.GetWithMaxBytes(k, maxValBytes)
	e.observeReadErr(err)
	return m, p, ok, err
}

func (e *kvGroupReadObservingEngine) GetMeta(k kvstore.Key) (kvstore.Meta, bool, error) {
	m, ok, err := e.inner.GetMeta(k)
	e.observeReadErr(err)
	return m, ok, err
}

func (e *kvGroupReadObservingEngine) GetListItemSeq(k kvstore.Key, itemID string) (uint64, uint32, bool, error) {
	seq, vlen, ok, err := e.inner.GetListItemSeq(k, itemID)
	e.observeReadErr(err)
	return seq, vlen, ok, err
}

func (e *kvGroupReadObservingEngine) ScanListItems(k kvstore.Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) error {
	err := e.inner.ScanListItems(k, minSeq, maxSeq, fn)
	e.observeReadErr(err)
	return err
}

func (e *kvGroupReadObservingEngine) ScanMeta(cursor []byte, limit int, fn func(k kvstore.Key, meta kvstore.Meta) bool) ([]byte, error) {
	next, err := e.inner.ScanMeta(cursor, limit, fn)
	e.observeReadErr(err)
	return next, err
}

func (e *kvGroupReadObservingEngine) ScanListWithMeta(
	k kvstore.Key,
	minSeq, maxSeq uint64,
	checkMeta func(kvstore.Meta) bool,
	fn func(seq uint64, itemID string, val []byte) bool,
) (kvstore.Meta, bool, error) {
	meta, found, err := e.inner.ScanListWithMeta(k, minSeq, maxSeq, checkMeta, fn)
	e.observeReadErr(err)
	return meta, found, err
}

func (e *kvGroupReadObservingEngine) NewListSnapshot(k kvstore.Key) (kvengine.ListSnapshot, error) {
	snap, err := e.inner.NewListSnapshot(k)
	if err != nil {
		e.observeReadErr(err)
		return nil, err
	}
	return &kvGroupReadObservingListSnap{inner: snap, group: e.group}, nil
}

func (e *kvGroupReadObservingEngine) NewRangeSnapshot() (kvengine.RangeSnapshot, error) {
	snap, err := e.inner.NewRangeSnapshot()
	if err != nil {
		e.observeReadErr(err)
		return nil, err
	}
	return &kvGroupReadObservingRangeSnap{inner: snap, group: e.group}, nil
}

func (e *kvGroupReadObservingEngine) Flush() (uint64, error) { return e.inner.Flush() }
func (e *kvGroupReadObservingEngine) Close() error           { return e.inner.Close() }

type kvGroupReadObservingListSnap struct {
	inner kvengine.ListSnapshot
	group *KVGroup
}

func (s *kvGroupReadObservingListSnap) ScanListItems(k kvstore.Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) error {
	err := s.inner.ScanListItems(k, minSeq, maxSeq, fn)
	if err != nil && s.group != nil && s.group.rt != nil {
		s.group.rt.RecordReadError(err)
	}
	return err
}

func (s *kvGroupReadObservingListSnap) Close() error { return s.inner.Close() }

type kvGroupReadObservingRangeSnap struct {
	inner kvengine.RangeSnapshot
	group *KVGroup
}

func (s *kvGroupReadObservingRangeSnap) ScanRange(
	dirKey kvstore.Key,
	lower, upper string,
	lowerExclusive, keysOnly, reverse bool,
	wantValue func(name string, meta kvstore.Meta) bool,
	fn func(name string, meta kvstore.Meta, val []byte) bool,
) error {
	err := s.inner.ScanRange(dirKey, lower, upper, lowerExclusive, keysOnly, reverse, wantValue, fn)
	if err != nil && s.group != nil && s.group.rt != nil {
		s.group.rt.RecordReadError(err)
	}
	return err
}

func (s *kvGroupReadObservingRangeSnap) Close() error { return s.inner.Close() }

// Ensure slices import is used.
var _ = slices.SortFunc[[]int]
