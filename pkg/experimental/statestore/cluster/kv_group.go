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
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblesnap"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storemetrics"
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
	CommitTracking       bool
	StartFenced          bool
	DeferEngineApply     bool
	OnOverlayPressure    func()
	Logger               *slog.Logger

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

type kvPartReadToken struct {
	epoch    partition.OwnershipEpoch
	stateGen uint64
}

type kvGroupPartition struct {
	partID       partition.PartitionID
	group        *KVGroup
	pebbleHandle *pebblepool.PartitionHandle
	memHandle    *pebblepool.MemPartitionHandle
	rawEng       *kvpool.Engine
	tbl          *kvengine.Table
	log          *kvGroupPartitionLog

	// mu guards partition lifecycle, fencing, epoch, and migration state.
	// Lock hierarchy:
	//   KVGroup.mu -> kvGroupPartition.mu
	// Never held across WAL I/O, Pebble I/O, or kvengine.Table calls.
	mu sync.RWMutex

	localEpoch       partition.OwnershipEpoch
	active           bool
	cpActivatedEpoch partition.OwnershipEpoch
	reclaimed        bool

	freezeFencing    bool
	freezeInProgress bool
	frozen           bool
	frozenEpoch      partition.OwnershipEpoch
	frozenAtSeq      partition.PartitionSeq

	snapInstalled    bool
	snapEpoch        partition.OwnershipEpoch
	snapSeq          partition.PartitionSeq
	stagingTargetGen uint64
	snapDigest       uint64
	committedSeq     partition.PartitionSeq

	inFlightWrites int
	writeDrainCh   chan struct{}

	sweepCursor []byte
	sweepInit   bool

	// stateGen increments on every freeze, unfreeze, activate, reclaim, or
	// epoch change so CheckReadStillValid detects races and ABA across reads.
	stateGen atomic.Uint64
}

func (p *kvGroupPartition) beginWrite(reqEpoch partition.OwnershipEpoch) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.reclaimed {
		return ErrPartReclaimed
	}
	if p.freezeFencing || p.frozen {
		return ErrPartFrozen
	}
	if !p.active || !p.localEpoch.Valid() {
		return ErrPartFutureEpoch
	}
	if err := mapPartEpochErr(partition.ValidateOwner(reqEpoch, p.localEpoch)); err != nil {
		return err
	}
	if p.cpActivatedEpoch < p.localEpoch {
		return ErrPartFutureEpoch
	}
	p.inFlightWrites++
	return nil
}

func (p *kvGroupPartition) endWrite() {
	p.mu.Lock()
	p.inFlightWrites--
	if p.inFlightWrites <= 0 {
		p.inFlightWrites = 0
		if p.writeDrainCh != nil {
			close(p.writeDrainCh)
			p.writeDrainCh = nil
		}
	}
	p.mu.Unlock()
}

// CheckReadStillValid verifies that this partition was not frozen, reclaimed,
// deactivated, or epoch-bumped while a linearizable read was executing.
func (p *kvGroupPartition) CheckReadStillValid(tok kvPartReadToken) error {
	if p == nil {
		return ErrPartNotFound
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.reclaimed {
		return ErrPartReclaimed
	}
	if p.freezeFencing || p.frozen {
		return ErrPartFrozen
	}
	if !p.active || !p.localEpoch.Valid() || p.cpActivatedEpoch < p.localEpoch {
		return ErrPartFutureEpoch
	}
	if p.localEpoch != tok.epoch || p.stateGen.Load() != tok.stateGen {
		return ErrPartStaleEpoch
	}
	return nil
}

func (p *kvGroupPartition) ownershipEpoch() partition.OwnershipEpoch {
	p.mu.RLock()
	ep := p.localEpoch
	p.mu.RUnlock()
	return ep
}

func (p *kvGroupPartition) isActiveForSweep() bool {
	p.mu.RLock()
	ok := p.active && p.localEpoch.Valid() && p.cpActivatedEpoch >= p.localEpoch && !p.frozen && !p.freezeFencing && !p.reclaimed
	p.mu.RUnlock()
	return ok && p.tbl != nil
}

func (p *kvGroupPartition) isSweepable() bool {
	return p.isActiveForSweep() && p.tbl.HasSweepableData()
}

func (p *kvGroupPartition) getSweepCursor(seed uint64, externalCursor []byte, useExternal bool) []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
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
	p.mu.Lock()
	p.sweepCursor = next
	p.sweepInit = true
	p.mu.Unlock()
}

func (p *kvGroupPartition) resetSweepCursor() {
	p.mu.Lock()
	p.sweepCursor = nil
	p.sweepInit = false
	p.mu.Unlock()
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
	ctrl         kvPartControlOp
	lastPartSeq  partition.PartitionSeq
	payloadBytes int32
	memCommitted bool
	ready        chan struct{}
}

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
	markerMgr            *pebblesnap.Manager
	metaFS               sys.FileStore
	overlayBytes         int64
	overlayBytesOverride atomic.Int64
	applyBatchBytes      int
	deferEngineApply     bool

	rt         *shard.Runtime
	engAdapter *kvGroupEngine
	staging    *kvGroupStaging

	// snapImportMu serializes group catchup snapshot exports (RLock in
	// PinSnapshotWithHandle) against live partition snapshot imports (Lock in
	// InstallPartitionSnapshotChunk / StagePartitionSnapshotChunk) strictly
	// above KVCommit and RuntimeApplyState.
	snapImportMu lockrank.RWMutex[lockrank.KVGroupSnapImport]

	// mu guards partitions, reclaimedBelow, cpActivatedEpochs, cpKnownEpochs, and partOpLocks.
	// Never held across kvengine.Table.qmu or Pebble/WAL I/O.
	mu                sync.RWMutex
	partitions        map[partition.PartitionID]*kvGroupPartition
	reclaimedBelow    map[partition.PartitionID]partition.OwnershipEpoch
	cpActivatedEpochs map[partition.PartitionID]partition.OwnershipEpoch
	cpKnownEpochs     map[partition.PartitionID]partition.OwnershipEpoch
	partOpLocks       map[partition.PartitionID]*sync.Mutex

	// stageOrderMu serializes primary rt.Stage + enqueueApplyEntry across
	// sibling partitions so applyQueue stays in strict ascending GroupLSN order.
	// Lock order: Table.rmu (4) / Table.qmu (7) -> KVGroupStageOrder (8) -> RuntimeStage (21).
	stageOrderMu lockrank.Mutex[lockrank.KVGroupStageOrder]

	// controlApplyMu serializes applyCommittedControlUpTo so concurrent
	// AdvanceCommit (under RuntimeStage) and Apply (under RuntimeApply) callers
	// execute in-memory control transitions in strict ascending GroupLSN order.
	// Lock order: RuntimeApply (3) / RuntimeStage (21) -> KVGroupControlApply (22) -> applyQMu -> mu -> p.mu.
	controlApplyMu lockrank.Mutex[lockrank.KVGroupControlApply]

	// applyQMu guards applyQueue and lastStagedLSN.
	applyQMu      sync.Mutex
	applyQueue    []kvGroupApplyEntry
	lastStagedLSN uint64

	appliedGroupLSN    atomic.Uint64
	committedLSN       atomic.Uint64
	persistedCommitLSN atomic.Uint64
	maxOverlayBytes    atomic.Int64
	nextSweepPartID    atomic.Uint64

	// Group-level catchup snapshot state.
	snap kvGroupSnapState

	// Per-partition live migration session state.
	partMigMu         sync.Mutex
	snapIDSalt        uint64
	nextPartSnapID    uint64
	partSnapReads     map[uint64]*partSnapReadSession
	partSnapInstalls  map[partSnapInstallKey]*partSnapInstallBuffer
	partSnapCompleted map[partSnapInstallKey]partSnapCompletedRecord
	partStagingGen    map[partition.PartitionID]uint64

	// Hook accessors preserved for existing white-box tests.
	hookMu             sync.Mutex
	repHook            engine.ReplicationHook
	readCommitWaiter   engine.ReadCommitWaiter
	beforeApplyHook    atomic.Pointer[func()]
	afterApplyHook     atomic.Pointer[func()]
	afterTailStageHook atomic.Pointer[func(int)]

	statsMu      sync.Mutex
	lastApplyErr error
	applyErrors  atomic.Uint64
	flushErrors  atomic.Uint64
	lastApplyMsg atomic.Pointer[string]
	lastFlushMsg atomic.Pointer[string]
	applyErrWarn storemetrics.WarnLimiter
	flushErrWarn storemetrics.WarnLimiter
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

	g := &KVGroup{
		groupID:           cfg.GroupID,
		nodeID:            cfg.NodeID,
		traceSink:         cfg.TraceSink,
		clock:             clk,
		logger:            cfg.Logger,
		walCoord:          cfg.WALCoord,
		wal:               w,
		pebbleDB:          cfg.PebbleDB,
		memDB:             cfg.MemDB,
		wrapEngine:        cfg.wrapEngine,
		healthStatsFn:     cfg.healthStatsFn,
		markerMgr:         markerMgr,
		metaFS:            normalizeFileStore(cfg.MetaFS),
		overlayBytes:      overlayLimit,
		applyBatchBytes:   cfg.ApplyBatchBytes,
		deferEngineApply:  cfg.DeferEngineApply,
		partitions:        make(map[partition.PartitionID]*kvGroupPartition),
		reclaimedBelow:    make(map[partition.PartitionID]partition.OwnershipEpoch),
		cpActivatedEpochs: make(map[partition.PartitionID]partition.OwnershipEpoch),
		cpKnownEpochs:     make(map[partition.PartitionID]partition.OwnershipEpoch),
		partOpLocks:       make(map[partition.PartitionID]*sync.Mutex),
		snapIDSalt:        nextKVGroupSnapIDSalt(),
	}
	if cfg.DeferEngineApply {
		g.maxOverlayBytes.Store(overlayLimit)
	} else {
		g.maxOverlayBytes.Store(-1)
	}
	g.staging = &kvGroupStaging{group: g}
	g.engAdapter = &kvGroupEngine{group: g}

	var pressureFn func()
	var pressureThreshold int64
	if cfg.DeferEngineApply && cfg.OnOverlayPressure != nil {
		pressureFn = cfg.OnOverlayPressure
		pressureThreshold = pressureBytes
	}

	var rtTraceSink shard.TraceSink
	if cfg.TraceSink != nil {
		rtTraceSink = g.bridgeRuntimeTrace
	}

	localCommit := shard.LocalCommitPersist
	applyMode := shard.ApplyModeManual
	if cfg.DeferEngineApply {
		localCommit = shard.LocalCommitDeferred
		if w != nil {
			applyMode = shard.ApplyModeExternalPersist
		} else {
			applyMode = shard.ApplyModeBackground
		}
	}

	rt, err := shard.OpenRuntime(context.Background(), shard.RuntimeConfig{
		ShardID:                   cfg.GroupID,
		RecordType:                wal.RecPartitionBatch,
		VisibilityMode:            shard.VisibilityCommitOverlay,
		ApplyNeedsPersistedCommit: true,
		ApplyMode:                 applyMode,
		Engine:                    g.engAdapter,
		WAL:                       w,
		WALCoord:                  cfg.WALCoord,
		Clock:                     clk,
		Logger:                    cfg.Logger,
		DirtySet:                  cfg.DirtySet,
		StartFenced:               cfg.StartFenced,
		CommitTracking:            cfg.CommitTracking,
		LocalCommitPolicy:         localCommit,
		OnStagingPressure:         pressureFn,
		StagingPressureBytes:      pressureThreshold,
		ReplayDrainBytes:          max(overlayLimit/2, 1),
		NodeID:                    cfg.NodeID,
		TraceSink:                 rtTraceSink,
		OnRuntimeCreated: func(r *shard.Runtime) {
			r.SetBackgroundApplyProbes(
				func() {
					if hookPtr := g.beforeApplyHook.Load(); hookPtr != nil && *hookPtr != nil {
						(*hookPtr)()
					}
				},
				func() {
					if hookPtr := g.afterApplyHook.Load(); hookPtr != nil && *hookPtr != nil {
						(*hookPtr)()
					}
				},
			)
		},
	})
	if err != nil {
		_ = g.engAdapter.Close()
		return nil, err
	}
	g.rt = rt
	if w == nil {
		rt.SetTerm(0)
	} else if st, ok := w.ShardState(cfg.GroupID); !ok || st.LastTerm == 0 {
		rt.SetTerm(0)
	}
	g.emitKVTrace("KV.Open", nil, nil)
	return g, nil
}

func (g *KVGroup) log() *slog.Logger { return defaultLogger(g.logger) }

// Runtime returns the underlying shard.Runtime.
func (g *KVGroup) Runtime() *shard.Runtime { return g.rt }

// Watermarks reports the group's replication/WAL watermarks.
func (g *KVGroup) Watermarks() shard.Watermarks { return g.rt.Watermarks() }

// ShardID returns the physical replication group ID.
func (g *KVGroup) ShardID() uint32 { return g.groupID }

// GroupID returns the physical replication group ID.
func (g *KVGroup) GroupID() uint32 { return g.groupID }

// EngineAppliedLSN returns the highest GroupLSN applied to pebblepool.
func (g *KVGroup) EngineAppliedLSN() uint64 { return g.appliedGroupLSN.Load() }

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
	g.mu.RLock()
	for _, p := range g.partitions {
		if p.tbl != nil {
			p.tbl.SetOverlayBudget(maxBytes)
		}
	}
	g.mu.RUnlock()
}

// OverlayBytes returns the total overlay memory usage across all hosted partitions.
func (g *KVGroup) OverlayBytes() int64 {
	if g == nil {
		return 0
	}
	g.mu.RLock()
	var total int64
	for _, p := range g.partitions {
		if p.tbl != nil {
			total += p.tbl.OverlayBytes()
		}
	}
	g.mu.RUnlock()
	return total
}

// ValueReads returns total Pebble value-blob reads across all hosted partitions.
func (g *KVGroup) ValueReads() int64 {
	g.mu.RLock()
	var total int64
	for _, p := range g.partitions {
		if p.rawEng != nil {
			total += p.rawEng.ValueReads()
		}
	}
	g.mu.RUnlock()
	return total
}

// -----------------------------------------------------------------------------
// Partition Management & Access Control
// -----------------------------------------------------------------------------

func (g *KVGroup) migMuFor(partID partition.PartitionID) *sync.Mutex {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.partOpLocks == nil {
		g.partOpLocks = make(map[partition.PartitionID]*sync.Mutex)
	}
	m := g.partOpLocks[partID]
	if m == nil {
		m = &sync.Mutex{}
		g.partOpLocks[partID] = m
	}
	return m
}

func (g *KVGroup) reclaimedBelowFor(partID partition.PartitionID) partition.OwnershipEpoch {
	g.mu.RLock()
	ep := g.reclaimedBelow[partID]
	g.mu.RUnlock()
	return ep
}

func (g *KVGroup) recordReclaimedBelow(partID partition.PartitionID, epoch partition.OwnershipEpoch) {
	if !partID.Valid() || !epoch.Valid() {
		return
	}
	g.mu.Lock()
	if g.reclaimedBelow == nil {
		g.reclaimedBelow = make(map[partition.PartitionID]partition.OwnershipEpoch)
	}
	if epoch > g.reclaimedBelow[partID] {
		g.reclaimedBelow[partID] = epoch
	}
	g.mu.Unlock()
}

func (g *KVGroup) cpActivatedEpochFor(partID partition.PartitionID) partition.OwnershipEpoch {
	g.mu.RLock()
	ep := g.cpActivatedEpochs[partID]
	g.mu.RUnlock()
	return ep
}

func (g *KVGroup) recordCPActivatedEpoch(partID partition.PartitionID, epoch partition.OwnershipEpoch) {
	if !partID.Valid() || !epoch.Valid() {
		return
	}
	g.mu.Lock()
	if g.cpActivatedEpochs == nil {
		g.cpActivatedEpochs = make(map[partition.PartitionID]partition.OwnershipEpoch)
	}
	if epoch > g.cpActivatedEpochs[partID] {
		g.cpActivatedEpochs[partID] = epoch
	}
	g.mu.Unlock()
}

func (g *KVGroup) clearCPActivatedEpoch(partID partition.PartitionID) {
	g.mu.Lock()
	delete(g.cpActivatedEpochs, partID)
	g.mu.Unlock()
}

func (g *KVGroup) cpKnownEpochFor(partID partition.PartitionID) partition.OwnershipEpoch {
	g.mu.RLock()
	ep := g.cpKnownEpochs[partID]
	g.mu.RUnlock()
	return ep
}

func (g *KVGroup) recordCPKnownEpoch(partID partition.PartitionID, epoch partition.OwnershipEpoch) {
	if !partID.Valid() || !epoch.Valid() {
		return
	}
	g.mu.Lock()
	if g.cpKnownEpochs == nil {
		g.cpKnownEpochs = make(map[partition.PartitionID]partition.OwnershipEpoch)
	}
	if epoch > g.cpKnownEpochs[partID] {
		g.cpKnownEpochs[partID] = epoch
	}
	g.mu.Unlock()
}

// isStaleDataRecord reports whether a WAL data record for (partID, envEpoch,
// lastSeq) is already superseded by durable engine state (e.g. after a G1->G2->G1
// bounce-back, including an empty partition bounce-back, or a flushed higher
// epoch). Never uses speculative in-memory epoch.
func (g *KVGroup) isStaleDataRecord(partID partition.PartitionID, envEpoch partition.OwnershipEpoch, lastSeq partition.PartitionSeq) bool {
	if envEpoch < g.reclaimedBelowFor(partID) {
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
func (g *KVGroup) isStaleControlRecord(partID partition.PartitionID, ctrl kvPartControlOp) bool {
	rb := g.reclaimedBelowFor(partID)
	var (
		engEpoch     partition.OwnershipEpoch
		engState     pebblepool.PartitionState
		engSeq       partition.PartitionSeq
		engTargetGen uint64
	)
	if p := g.partition(partID); p != nil && p.rawEng != nil {
		m := p.rawEng.Meta()
		if m.ReclaimedBelowEpoch > 0 && partition.OwnershipEpoch(m.ReclaimedBelowEpoch) > rb {
			rb = partition.OwnershipEpoch(m.ReclaimedBelowEpoch)
		}
		if m.State != pebblepool.StateDeleted {
			engEpoch = partition.OwnershipEpoch(m.OwnershipEpoch)
			engState = m.State
			engSeq = partition.PartitionSeq(m.AppliedPartitionSeq)
			engTargetGen = m.StagingTargetGen
		}
	}
	switch ctrl.op {
	case kvPartOpInit:
		return ctrl.epoch < rb || engEpoch > ctrl.epoch
	case kvPartOpSnapInstall:
		return ctrl.snapEpoch < rb || engEpoch > ctrl.snapEpoch ||
			(engEpoch == ctrl.snapEpoch && (engSeq > ctrl.snapSeq || (ctrl.targetGen > 0 && engTargetGen > ctrl.targetGen)))
	case kvPartOpFreeze:
		return ctrl.frozenEpoch < rb || engEpoch > ctrl.frozenEpoch
	case kvPartOpUnfreeze:
		return ctrl.newEpoch <= rb || (engEpoch >= ctrl.newEpoch && engState != pebblepool.StateFrozen)
	case kvPartOpActivate:
		return ctrl.epoch < rb || engEpoch > ctrl.epoch
	case kvPartOpReclaim:
		return ctrl.reclaimBelowEpoch <= rb || (engEpoch > 0 && engEpoch >= ctrl.reclaimBelowEpoch)
	default:
		return false
	}
}

// validateSnapInstallLocalData checks whether this replica holds the required
// local snapshot data for kvPartOpSnapInstall (or, for snapSeq==0, does not
// hold stale non-empty/earlier-epoch keys that would silently survive).
// Failing closed with shard.ErrNeedsCatchup ensures followers catch up the
// full partition snapshot before accepting the WAL record.
func (g *KVGroup) validateSnapInstallLocalData(partID partition.PartitionID, ctrl kvPartControlOp) error {
	p := g.partition(partID)
	if ctrl.snapSeq > 0 {
		if p == nil || p.rawEng == nil {
			return fmt.Errorf("%w: follower missing imported snapshot for partition %d seq %d",
				shard.ErrNeedsCatchup, partID, ctrl.snapSeq)
		}
		curMeta := p.rawEng.Meta()
		if curMeta.State == pebblepool.StateDeleted ||
			curMeta.OwnershipEpoch < uint64(ctrl.snapEpoch) ||
			curMeta.AppliedPartitionSeq < uint64(ctrl.snapSeq) {
			return fmt.Errorf("%w: follower snapshot incomplete for partition %d (have epoch=%d seq=%d, need epoch=%d seq=%d)",
				shard.ErrNeedsCatchup, partID, curMeta.OwnershipEpoch, curMeta.AppliedPartitionSeq, ctrl.snapEpoch, ctrl.snapSeq)
		}
		if ctrl.snapDigest != 0 && curMeta.SnapDigest != ctrl.snapDigest {
			return fmt.Errorf("%w: follower snapshot digest mismatch for partition %d (have 0x%x, need 0x%x)",
				shard.ErrNeedsCatchup, partID, curMeta.SnapDigest, ctrl.snapDigest)
		}
		return nil
	}
	// snapSeq == 0 (empty snapshot): fail closed if local partition holds stale
	// non-empty keys, earlier-epoch data, or a mismatched snapshot digest so we
	// never overwrite OwnershipEpoch in place over stale keys.
	if p != nil && p.rawEng != nil {
		curMeta := p.rawEng.Meta()
		if curMeta.State != pebblepool.StateDeleted &&
			(curMeta.AppliedPartitionSeq > 0 ||
				(curMeta.OwnershipEpoch > 0 && curMeta.OwnershipEpoch < uint64(ctrl.snapEpoch)) ||
				(ctrl.snapDigest != 0 && curMeta.SnapDigest != 0 && curMeta.SnapDigest != ctrl.snapDigest)) {
			return fmt.Errorf("%w: follower holds stale local data for empty snap install on partition %d (have epoch=%d seq=%d digest=0x%x, snap epoch=%d digest=0x%x)",
				shard.ErrNeedsCatchup, partID, curMeta.OwnershipEpoch, curMeta.AppliedPartitionSeq, curMeta.SnapDigest, ctrl.snapEpoch, ctrl.snapDigest)
		}
	}
	return nil
}

func (g *KVGroup) partition(partID partition.PartitionID) *kvGroupPartition {
	g.mu.RLock()
	p := g.partitions[partID]
	g.mu.RUnlock()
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
		p.mu.RLock()
		rec := p.reclaimed
		p.mu.RUnlock()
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
		p.mu.RLock()
		ok := !p.reclaimed && p.tbl != nil
		p.mu.RUnlock()
		if ok {
			return p.tbl
		}
	}
	var tbl *kvengine.Table
	_ = g.rt.WithEnginePinned(false, func(_ shard.Engine) error {
		defaultID := defaultKVPartitionIDForGroup(g.groupID)
		if g.reclaimedBelowFor(defaultID) > 1 {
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
		if part.log != nil && part.log.retired.Load() {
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
	if err := part.beginWrite(reqEpoch); err != nil {
		return err
	}
	defer part.endWrite()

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
	part.mu.RLock()
	defer part.mu.RUnlock()

	if part.reclaimed {
		return nil, kvPartReadToken{}, ErrPartReclaimed
	}
	if part.freezeFencing || part.frozen {
		return nil, kvPartReadToken{}, ErrPartFrozen
	}
	if !part.active || !part.localEpoch.Valid() {
		return nil, kvPartReadToken{}, ErrPartFutureEpoch
	}
	if err := mapPartEpochErr(partition.ValidateOwner(reqEpoch, part.localEpoch)); err != nil {
		return nil, kvPartReadToken{}, err
	}
	if part.cpActivatedEpoch < part.localEpoch {
		return nil, kvPartReadToken{}, ErrPartFutureEpoch
	}
	tok := kvPartReadToken{
		epoch:    part.localEpoch,
		stateGen: part.stateGen.Load(),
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
		if p.partID >= startID {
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
	rows := tbl.PartitionsForGroup(g.groupID)
	if len(tbl.Partitions) == 0 {
		// Legacy manual test tables without Partitions: ensure default partition
		// exists if this shard is listed in tbl.Shards as ShardKindKV.
		if sr, ok := tbl.Shard(g.groupID); ok && sr.Kind == ShardKindKV {
			defaultID := defaultKVPartitionIDForGroup(g.groupID)
			if g.reclaimedBelowFor(defaultID) > 1 {
				return nil
			}
			g.recordCPActivatedEpoch(defaultID, 1)
			_, err := g.ensurePartition(context.Background(), defaultID, 1, true, 1)
			return err
		}
		return nil
	}

	// Record monotonic cpKnownEpochs across ALL KV partitions in tbl (never
	// resetting to 0 when ownership leaves this group, e.g. on RecoverDeadDest)
	// so delayed older-epoch SnapInstall/TailInstall RPCs always fail closed.
	for _, row := range tbl.Partitions {
		if row.Kind == ShardKindKV && row.OwnershipEpoch.Valid() {
			g.recordCPKnownEpoch(row.PartitionID, row.OwnershipEpoch)
		}
	}

	ownedKV := make(map[partition.PartitionID]PartitionRow, len(rows))
	for _, row := range rows {
		if row.Kind != ShardKindKV {
			continue
		}
		if row.OwnershipEpoch < g.reclaimedBelowFor(row.PartitionID) {
			// Stale table version referencing a partition reclaimed at a higher
			// epoch must never resurrect it.
			continue
		}
		ownedKV[row.PartitionID] = row

		if row.OwnerActivated {
			g.recordCPActivatedEpoch(row.PartitionID, row.OwnershipEpoch)
		}

		existing := g.partition(row.PartitionID)
		if existing == nil {
			// Initial partitions created by CmdInit have OwnerActivated == true
			// and OwnershipEpoch == 1; migration destinations before Step 6
			// have OwnerActivated == false.
			if row.OwnershipEpoch > 1 && (g.rt.Fenced() || g.rt.ReplicaOnly()) {
				// each epoch after the first has control records in the group
				// WAL.  an empty partition at the table epoch makes this
				// follower skip those records as stale, and it then joins the
				// in-sync set without the imported keys.
				continue
			}
			var cpEp partition.OwnershipEpoch
			if row.OwnerActivated {
				cpEp = row.OwnershipEpoch
			}
			_, err := g.ensurePartition(context.Background(), row.PartitionID, row.OwnershipEpoch, row.OwnerActivated, cpEp)
			if errors.Is(err, ErrPartReclaimed) {
				continue
			}
			if err != nil {
				return err
			}
			continue
		}
		existing.mu.Lock()
		clearCachedCP := false
		if !existing.reclaimed {
			if row.OwnerActivated {
				if row.OwnershipEpoch > existing.cpActivatedEpoch {
					existing.cpActivatedEpoch = row.OwnershipEpoch
					existing.stateGen.Add(1)
				}
				if !existing.active && !existing.frozen && row.OwnershipEpoch == existing.localEpoch {
					// Initial follower partition lazily created by data replay
					// before SyncPartitionsFromTable ran.
					existing.active = true
					existing.stateGen.Add(1)
				}
			} else if row.OwnershipEpoch >= existing.localEpoch {
				clearCachedCP = true
				if existing.cpActivatedEpoch != 0 {
					existing.cpActivatedEpoch = 0
					existing.stateGen.Add(1)
				}
			}
		}
		existing.mu.Unlock()
		if clearCachedCP {
			g.clearCPActivatedEpoch(row.PartitionID)
		}
	}

	// Deactivate CP-activation on any hosted partition no longer owned by this
	// group in tbl (e.g., staging destination copy before Step 6 cutover or old
	// source copy after cutover) so TTL sweeps never touch non-owned copies and
	// stale cpActivatedEpochs entries do not carry over on bounce-back.
	for _, p := range g.sortedPartitionsSnapshot() {
		if _, isOwned := ownedKV[p.partID]; isOwned {
			continue
		}
		g.clearCPActivatedEpoch(p.partID)
		p.mu.Lock()
		if p.cpActivatedEpoch != 0 {
			p.cpActivatedEpoch = 0
			p.stateGen.Add(1)
		}
		p.mu.Unlock()
	}
	return nil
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
		OwnershipEpochFn:     part.ownershipEpoch,
		UsePartitionEnvelope: true,
	})
	if err != nil {
		return nil, nil, err
	}
	if c := g.committedLSN.Load(); c > 0 {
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

	g.mu.Lock()
	if existing, ok := g.partitions[partID]; ok {
		g.mu.Unlock()
		return existing, nil
	}
	if epoch < g.reclaimedBelow[partID] {
		g.mu.Unlock()
		return nil, ErrPartReclaimed
	}
	savedCP := g.cpActivatedEpochs[partID]
	g.mu.Unlock()

	ph, mh, rawEng, err := g.openPoolPartitionHandle(ctx, partID, epoch, true)
	if err != nil {
		return nil, err
	}
	meta := rawEng.Meta()
	if meta.ReclaimedBelowEpoch > 0 {
		g.recordReclaimedBelow(partID, partition.OwnershipEpoch(meta.ReclaimedBelowEpoch))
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
		partID:           partID,
		group:            g,
		pebbleHandle:     ph,
		memHandle:        mh,
		rawEng:           rawEng,
		localEpoch:       effEpoch,
		active:           active,
		cpActivatedEpoch: cpEp,
		frozen:           frozen,
		freezeFencing:    frozen,
		frozenEpoch:      partition.OwnershipEpoch(meta.FrozenEpoch),
		frozenAtSeq:      partition.PartitionSeq(meta.FrozenAtSeq),
		committedSeq:     partition.PartitionSeq(meta.AppliedPartitionSeq),
	}
	tbl, pLog, err := g.buildPartitionTable(partID, rawEng, part)
	if err != nil {
		_ = rawEng.Close()
		return nil, err
	}
	part.tbl = tbl
	part.log = pLog

	g.mu.Lock()
	if existing, ok := g.partitions[partID]; ok {
		g.mu.Unlock()
		part.closeHandles()
		return existing, nil
	}
	if epoch < g.reclaimedBelow[partID] {
		g.mu.Unlock()
		part.closeHandles()
		return nil, ErrPartReclaimed
	}
	g.partitions[partID] = part
	g.mu.Unlock()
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
		partID:           partID,
		group:            g,
		pebbleHandle:     ph,
		memHandle:        mh,
		rawEng:           rawEng,
		localEpoch:       epoch,
		active:           active,
		cpActivatedEpoch: g.cpActivatedEpochFor(partID),
		snapInstalled:    false,
		snapEpoch:        epoch,
		snapSeq:          snapSeq,
		stagingTargetGen: stagingTargetGen,
		snapDigest:       snapDigest,
		committedSeq:     0,
	}
	tbl, pLog, err := g.buildPartitionTable(partID, rawEng, part)
	if err != nil {
		_ = rawEng.Close()
		return nil, err
	}
	part.tbl = tbl
	part.log = pLog

	g.mu.Lock()
	old := g.partitions[partID]
	g.partitions[partID] = part
	g.mu.Unlock()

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
			g.recordReclaimedBelow(ent.PartitionID, partition.OwnershipEpoch(ent.Meta.ReclaimedBelowEpoch))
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
			partID:           ent.PartitionID,
			group:            g,
			pebbleHandle:     ph,
			memHandle:        mh,
			rawEng:           rawEng,
			localEpoch:       effEpoch,
			active:           active,
			cpActivatedEpoch: g.cpActivatedEpochFor(ent.PartitionID),
			frozen:           frozen,
			freezeFencing:    frozen,
			frozenEpoch:      partition.OwnershipEpoch(ent.Meta.FrozenEpoch),
			frozenAtSeq:      partition.PartitionSeq(ent.Meta.FrozenAtSeq),
			snapInstalled:    snapInstalled,
			snapEpoch:        snapEpoch,
			snapSeq:          snapSeq,
			stagingTargetGen: stagingTargetGen,
			snapDigest:       snapDigest,
			committedSeq:     committedSeq,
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

	g.mu.Lock()
	oldParts := g.partitions
	g.partitions = nextParts
	g.mu.Unlock()

	for _, old := range oldParts {
		old.closeHandles()
	}

	g.applyQMu.Lock()
	g.applyQueue = nil
	g.lastStagedLSN = groupLSN
	g.applyQMu.Unlock()

	g.appliedGroupLSN.Store(groupLSN)
	return nil
}

func (g *KVGroup) closeAllPartitions() {
	g.mu.Lock()
	old := g.partitions
	g.partitions = make(map[partition.PartitionID]*kvGroupPartition)
	g.mu.Unlock()
	for _, p := range old {
		p.closeHandles()
	}
}

func (g *KVGroup) closeAllMigrationSessions() {
	g.partMigMu.Lock()
	reads := g.partSnapReads
	installs := g.partSnapInstalls
	g.partSnapReads = nil
	g.partSnapInstalls = nil
	g.partSnapCompleted = nil
	g.partStagingGen = nil
	g.partMigMu.Unlock()
	for _, s := range reads {
		s.closeLocked()
	}
	for _, b := range installs {
		b.abort()
	}
}

func (g *KVGroup) hideAndResetGroupInDB(ctx context.Context) error {
	g.closeAllMigrationSessions()
	g.closeAllPartitions()

	if g.pebbleDB != nil {
		entries, err := g.pebbleDB.ListPartitions(g.groupID)
		if err != nil {
			return err
		}
		for _, ent := range entries {
			h, err := g.pebbleDB.OpenPartition(g.groupID, ent.PartitionID)
			if errors.Is(err, pebblepool.ErrPartitionNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			hideErr := h.HideAndScheduleReclaim(ctx)
			_ = h.Close()
			if hideErr != nil && !errors.Is(hideErr, pebblepool.ErrPartitionDeleted) {
				return hideErr
			}
		}
		if err := g.pebbleDB.ClearGroupTombstones(ctx, g.groupID); err != nil {
			return err
		}
		if err := g.pebbleDB.SetGroupAppliedLSN(g.groupID, 0); err != nil {
			return err
		}
		if err := g.pebbleDB.FlushContext(ctx); err != nil {
			return err
		}
	} else if g.memDB != nil {
		entries, err := g.memDB.ListPartitions(g.groupID)
		if err != nil {
			return err
		}
		for _, ent := range entries {
			h, err := g.memDB.OpenPartition(g.groupID, ent.PartitionID)
			if errors.Is(err, pebblepool.ErrPartitionNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			hideErr := h.HideAndScheduleReclaim(ctx)
			_ = h.Close()
			if hideErr != nil && !errors.Is(hideErr, pebblepool.ErrPartitionDeleted) {
				return hideErr
			}
		}
		if err := g.memDB.ClearGroupTombstones(ctx, g.groupID); err != nil {
			return err
		}
		if err := g.memDB.SetGroupAppliedLSN(g.groupID, 0); err != nil {
			return err
		}
		if err := g.memDB.FlushContext(ctx); err != nil {
			return err
		}
		if err := g.removeMemGroupSnap(); err != nil {
			return err
		}
	}

	g.resetGroupMemory()
	return nil
}

func (g *KVGroup) resetGroupMemory() {
	g.mu.Lock()
	clear(g.reclaimedBelow)
	clear(g.cpActivatedEpochs)
	clear(g.cpKnownEpochs)
	g.mu.Unlock()

	g.applyQMu.Lock()
	g.applyQueue = nil
	g.lastStagedLSN = 0
	g.applyQMu.Unlock()
	g.appliedGroupLSN.Store(0)
	g.committedLSN.Store(0)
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
	lsn := g.appliedGroupLSN.Load()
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

func (g *KVGroup) advanceAppliedGroupLSN(lsn uint64) {
	for {
		cur := g.appliedGroupLSN.Load()
		if lsn <= cur || g.appliedGroupLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func (g *KVGroup) enqueueApplyEntry(ent kvGroupApplyEntry) {
	g.applyQMu.Lock()
	g.applyQueue = append(g.applyQueue, ent)
	if ent.lsn > g.lastStagedLSN {
		g.lastStagedLSN = ent.lsn
	}
	g.applyQMu.Unlock()
}

// applyCommittedControlUpTo applies in-memory state transitions for committed
// entries <= upTo so control ops (Freeze, Unfreeze, Activate, Reclaim, Init,
// SnapInstall) and committedSeq become visible immediately on AdvanceCommit
// before deferred Pebble apply completes.
func (g *KVGroup) applyCommittedControlUpTo(upTo uint64) {
	g.controlApplyMu.Lock()
	defer g.controlApplyMu.Unlock()

	var toApply []kvGroupApplyEntry
	g.applyQMu.Lock()
	for i := range g.applyQueue {
		if g.applyQueue[i].lsn > upTo {
			break
		}
		if !g.applyQueue[i].memCommitted {
			g.applyQueue[i].memCommitted = true
			toApply = append(toApply, g.applyQueue[i])
		}
	}
	g.applyQMu.Unlock()

	for _, ent := range toApply {
		if ent.skip {
			continue
		}
		if !ent.isControl {
			if p := g.partition(ent.partID); p != nil && ent.lastPartSeq > 0 {
				p.mu.Lock()
				if ent.lastPartSeq > p.committedSeq {
					p.committedSeq = ent.lastPartSeq
				}
				p.mu.Unlock()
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
	if c.op == kvPartOpReclaim {
		// Record reclaimedBelow before taking p.mu (g.mu -> p.mu order).
		g.recordReclaimedBelow(ent.partID, c.reclaimBelowEpoch)
	}
	p := g.partition(ent.partID)
	if p == nil {
		return
	}
	switch c.op {
	case kvPartOpInit:
		g.recordCPActivatedEpoch(ent.partID, c.epoch)
		p.mu.Lock()
		if p.localEpoch < c.epoch {
			p.localEpoch = c.epoch
		}
		p.active = true
		if p.cpActivatedEpoch < c.epoch {
			p.cpActivatedEpoch = c.epoch
		}
		p.reclaimed = false
		p.stateGen.Add(1)
		p.mu.Unlock()
		if p.tbl != nil {
			p.tbl.SetOwnershipEpoch(c.epoch)
		}

	case kvPartOpSnapInstall:
		p.mu.Lock()
		if c.snapEpoch > p.localEpoch {
			p.localEpoch = c.snapEpoch
			p.active = false
			p.reclaimed = false
			p.frozen = false
			p.freezeFencing = false
			p.frozenEpoch = 0
			p.frozenAtSeq = 0
		}
		if c.snapEpoch >= p.localEpoch {
			p.snapInstalled = true
			p.snapEpoch = c.snapEpoch
			p.snapSeq = c.snapSeq
			if c.targetGen > p.stagingTargetGen {
				p.stagingTargetGen = c.targetGen
			}
			if c.snapDigest != 0 {
				p.snapDigest = c.snapDigest
			}
			if c.snapSeq > p.committedSeq {
				p.committedSeq = c.snapSeq
			}
			p.stateGen.Add(1)
		}
		p.mu.Unlock()
		if p.tbl != nil {
			p.tbl.SetOwnershipEpoch(c.snapEpoch)
		}

	case kvPartOpFreeze:
		p.mu.Lock()
		if p.localEpoch == c.frozenEpoch && !p.reclaimed {
			p.frozen = true
			p.freezeFencing = true
			p.frozenEpoch = c.frozenEpoch
			p.frozenAtSeq = c.frozenAtSeq
			if c.frozenAtSeq > p.committedSeq {
				p.committedSeq = c.frozenAtSeq
			}
			p.stateGen.Add(1)
		}
		p.mu.Unlock()

	case kvPartOpUnfreeze:
		wasCPActivated := g.cpActivatedEpochFor(ent.partID) >= c.expectedEpoch
		if wasCPActivated {
			g.recordCPActivatedEpoch(ent.partID, c.newEpoch)
		}
		p.mu.Lock()
		if p.localEpoch <= c.newEpoch && !p.reclaimed {
			p.frozen = false
			p.freezeFencing = false
			p.frozenEpoch = 0
			p.frozenAtSeq = 0
			p.localEpoch = c.newEpoch
			p.active = true
			if (wasCPActivated || p.cpActivatedEpoch >= c.expectedEpoch) && p.cpActivatedEpoch < c.newEpoch {
				p.cpActivatedEpoch = c.newEpoch
			}
			p.stateGen.Add(1)
		}
		p.mu.Unlock()
		if p.tbl != nil {
			p.tbl.SetOwnershipEpoch(c.newEpoch)
		}

	case kvPartOpActivate:
		cpEp := g.cpActivatedEpochFor(ent.partID)
		p.mu.Lock()
		if p.localEpoch <= c.epoch {
			p.localEpoch = c.epoch
			p.active = true
			p.frozen = false
			p.freezeFencing = false
			p.frozenEpoch = 0
			p.frozenAtSeq = 0
			p.reclaimed = false
			if cpEp > p.cpActivatedEpoch {
				p.cpActivatedEpoch = cpEp
			}
			if c.expectedSeq > p.committedSeq {
				p.committedSeq = c.expectedSeq
			}
			p.stateGen.Add(1)
		}
		p.mu.Unlock()
		if p.tbl != nil {
			p.tbl.SetOwnershipEpoch(c.epoch)
		}

	case kvPartOpReclaim:
		p.mu.Lock()
		if p.localEpoch < c.reclaimBelowEpoch {
			p.reclaimed = true
			p.active = false
			p.frozen = false
			p.frozenEpoch = 0
			p.frozenAtSeq = 0
			p.snapInstalled = false
			p.snapSeq = 0
			p.snapEpoch = 0
			p.cpActivatedEpoch = 0
			p.freezeFencing = true
			p.stateGen.Add(1)
		}
		p.mu.Unlock()
	}
}

func (g *KVGroup) applyControlEntryToEngine(ent kvGroupApplyEntry) error {
	c := ent.ctrl
	// Ensure in-memory state has observed this control op first.
	if !ent.memCommitted {
		g.controlApplyMu.Lock()
		g.applyControlToMemory(ent)
		g.controlApplyMu.Unlock()
	}

	switch c.op {
	case kvPartOpInit:
		p, err := g.ensurePartition(context.Background(), ent.partID, c.epoch, true, c.epoch)
		if errors.Is(err, ErrPartReclaimed) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		if err != nil {
			return err
		}
		meta := p.rawEng.Meta()
		if meta.OwnershipEpoch > uint64(c.epoch) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		meta.State = pebblepool.StateActive
		if uint64(c.epoch) > meta.OwnershipEpoch {
			meta.OwnershipEpoch = uint64(c.epoch)
		}
		meta.AppliedGroupLSN = ent.lsn
		if err := p.rawEng.ApplyControlMeta(meta, ent.lsn); err != nil {
			return err
		}
		p.tbl.SetLastLSN(ent.lsn)
		return nil

	case kvPartOpSnapInstall:
		if err := g.validateSnapInstallLocalData(ent.partID, c); err != nil {
			return err
		}
		var (
			p   *kvGroupPartition
			err error
		)
		if c.snapSeq > 0 {
			p = g.partition(ent.partID)
		} else {
			p, err = g.ensurePartition(context.Background(), ent.partID, c.snapEpoch, false, 0)
			if errors.Is(err, ErrPartReclaimed) {
				return g.setDBGroupAppliedLSN(ent.lsn)
			}
			if err != nil {
				return err
			}
		}
		meta := p.rawEng.Meta()
		if meta.OwnershipEpoch > uint64(c.snapEpoch) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		meta.State = pebblepool.StateStaging
		if uint64(c.snapEpoch) > meta.OwnershipEpoch {
			meta.OwnershipEpoch = uint64(c.snapEpoch)
		}
		if uint64(c.snapSeq) > meta.AppliedPartitionSeq {
			meta.AppliedPartitionSeq = uint64(c.snapSeq)
		}
		if c.targetGen > meta.StagingTargetGen {
			meta.StagingTargetGen = c.targetGen
		}
		if c.snapDigest != 0 {
			meta.SnapDigest = c.snapDigest
		}
		meta.AppliedGroupLSN = ent.lsn
		if err := p.rawEng.ApplyControlMeta(meta, ent.lsn); err != nil {
			return err
		}
		p.tbl.SetLastLSN(ent.lsn)
		p.tbl.AdvancePartitionSeqFloor(c.snapSeq)
		return nil

	case kvPartOpFreeze:
		p := g.partition(ent.partID)
		if p == nil || p.rawEng == nil {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		meta := p.rawEng.Meta()
		if meta.State == pebblepool.StateDeleted || meta.OwnershipEpoch != uint64(c.frozenEpoch) {
			// Stale freeze from an earlier epoch (e.g. bounce-back); do not
			// clobber a newer epoch's active/staging partition.
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		meta.State = pebblepool.StateFrozen
		meta.FrozenEpoch = uint64(c.frozenEpoch)
		meta.FrozenAtSeq = uint64(c.frozenAtSeq)
		meta.AppliedGroupLSN = ent.lsn
		if err := p.rawEng.ApplyControlMeta(meta, ent.lsn); err != nil {
			return err
		}
		p.tbl.SetLastLSN(ent.lsn)
		return nil

	case kvPartOpUnfreeze:
		p := g.partition(ent.partID)
		if p == nil || p.rawEng == nil {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		meta := p.rawEng.Meta()
		if meta.State == pebblepool.StateDeleted || meta.OwnershipEpoch > uint64(c.newEpoch) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		meta.State = pebblepool.StateActive
		meta.FrozenEpoch = 0
		meta.FrozenAtSeq = 0
		if uint64(c.newEpoch) > meta.OwnershipEpoch {
			meta.OwnershipEpoch = uint64(c.newEpoch)
		}
		meta.AppliedGroupLSN = ent.lsn
		if err := p.rawEng.ApplyControlMeta(meta, ent.lsn); err != nil {
			return err
		}
		p.tbl.SetLastLSN(ent.lsn)
		return nil

	case kvPartOpActivate:
		var (
			p   *kvGroupPartition
			err error
		)
		if c.expectedSeq > 0 {
			p = g.partition(ent.partID)
			if p == nil || p.rawEng == nil {
				return fmt.Errorf("%w: missing partition %d engine for activate expectedSeq=%d",
					shard.ErrNeedsCatchup, ent.partID, c.expectedSeq)
			}
		} else {
			p, err = g.ensurePartition(context.Background(), ent.partID, c.epoch, true, 0)
			if errors.Is(err, ErrPartReclaimed) {
				return g.setDBGroupAppliedLSN(ent.lsn)
			}
			if err != nil {
				return err
			}
		}
		meta := p.rawEng.Meta()
		if meta.OwnershipEpoch > uint64(c.epoch) {
			return g.setDBGroupAppliedLSN(ent.lsn)
		}
		if c.expectedSeq > 0 && meta.AppliedPartitionSeq < uint64(c.expectedSeq) {
			return fmt.Errorf("%w: partition %d applied seq %d < activate expected seq %d",
				shard.ErrNeedsCatchup, ent.partID, meta.AppliedPartitionSeq, c.expectedSeq)
		}
		meta.State = pebblepool.StateActive
		meta.FrozenEpoch = 0
		meta.FrozenAtSeq = 0
		if uint64(c.epoch) > meta.OwnershipEpoch {
			meta.OwnershipEpoch = uint64(c.epoch)
		}
		meta.AppliedGroupLSN = ent.lsn
		if err := p.rawEng.ApplyControlMeta(meta, ent.lsn); err != nil {
			return err
		}
		p.tbl.SetLastLSN(ent.lsn)
		p.tbl.AdvancePartitionSeqFloor(c.expectedSeq)
		return nil

	case kvPartOpReclaim:
		g.recordReclaimedBelow(ent.partID, c.reclaimBelowEpoch)
		p := g.partition(ent.partID)
		hid := false
		if p != nil && p.rawEng != nil {
			engEpoch := partition.OwnershipEpoch(p.rawEng.Meta().OwnershipEpoch)
			p.mu.RLock()
			memEpoch := p.localEpoch
			p.mu.RUnlock()
			if engEpoch < c.reclaimBelowEpoch && memEpoch < c.reclaimBelowEpoch {
				var hideErr error
				if p.pebbleHandle != nil {
					hideErr = p.pebbleHandle.HideAndScheduleReclaimWithMeta(context.Background(), uint64(c.reclaimBelowEpoch), ent.lsn)
				} else if p.memHandle != nil {
					hideErr = p.memHandle.HideAndScheduleReclaimWithMeta(context.Background(), uint64(c.reclaimBelowEpoch), ent.lsn)
				} else {
					hideErr = p.rawEng.HideAndScheduleReclaim(context.Background())
				}
				if hideErr != nil && !errors.Is(hideErr, pebblepool.ErrPartitionDeleted) {
					return hideErr
				}
				g.mu.Lock()
				if g.partitions[ent.partID] == p {
					delete(g.partitions, ent.partID)
				}
				g.mu.Unlock()
				p.closeHandles()
				hid = hideErr == nil && (p.pebbleHandle != nil || p.memHandle != nil)
			}
		}
		// Detach & abort stale staging buffers and read sessions < reclaimBelowEpoch
		// on all replicas (including RF3 followers) outside g.mu using leaf partMigMu.
		g.partMigMu.Lock()
		aborted := g.clearPartSnapInstallsBelowEpochLocked(ent.partID, c.reclaimBelowEpoch)
		detachedReads := g.detachPartSnapReadsBelowEpochLocked(ent.partID, c.reclaimBelowEpoch)
		g.partMigMu.Unlock()
		abortPartSnapInstallBuffers(aborted)
		for _, rs := range detachedReads {
			rs.closeLocked()
		}
		if hid {
			return nil
		}
		// Persist the durable partition tombstone before advancing the group
		// applied LSN even when the partition is already absent or not hidden.
		if g.pebbleDB != nil {
			if err := g.pebbleDB.RecordPartitionTombstone(context.Background(), g.groupID, ent.partID, uint64(c.reclaimBelowEpoch)); err != nil {
				return err
			}
		}
		if g.memDB != nil {
			if err := g.memDB.RecordPartitionTombstone(context.Background(), g.groupID, ent.partID, uint64(c.reclaimBelowEpoch)); err != nil {
				return err
			}
		}
		return g.setDBGroupAppliedLSN(ent.lsn)

	default:
		return fmt.Errorf("%w: unknown kv partition control op %d", ErrInvalidMessage, c.op)
	}
}

// -----------------------------------------------------------------------------
// shardStore / followerStore / deferredApplyShard / Lifecycle methods
// -----------------------------------------------------------------------------

func (g *KVGroup) SetReplicationHook(hook engine.ReplicationHook) {
	g.hookMu.Lock()
	g.repHook = hook
	g.hookMu.Unlock()
	if hook == nil {
		g.rt.SetReplicationHook(nil)
		return
	}
	if lsh, ok := hook.(localSyncReplicationHook); ok {
		g.rt.SetReplicationHook(&kvLocalSyncHookAdapter{base: hook, inner: lsh})
		return
	}
	g.rt.SetReplicationHook(&kvRepHookAdapter{inner: hook})
}

func (g *KVGroup) getReplicationHook() engine.ReplicationHook {
	g.hookMu.Lock()
	h := g.repHook
	g.hookMu.Unlock()
	return h
}

func (g *KVGroup) SetTail(tail *Tail) {
	if tail == nil {
		g.rt.SetTail(nil)
		return
	}
	g.rt.SetTail(kvTailAdapter{tail: tail})
}

func (g *KVGroup) EnableCommitTracking(enabled bool) {
	g.rt.SetCommitTracking(enabled)
}

func (g *KVGroup) SetReadCommitWaiter(fn engine.ReadCommitWaiter) {
	g.hookMu.Lock()
	g.readCommitWaiter = fn
	g.hookMu.Unlock()
	if fn == nil {
		g.rt.SetReadCommitWaiter(nil)
		return
	}
	g.rt.SetReadCommitWaiter(&kvReadWaiterAdapter{inner: fn})
}

func (g *KVGroup) getReadCommitWaiter() engine.ReadCommitWaiter {
	g.hookMu.Lock()
	w := g.readCommitWaiter
	g.hookMu.Unlock()
	return w
}

func (g *KVGroup) CommittedLSN() uint64 {
	if g.rt == nil {
		return 0
	}
	return g.rt.CommittedLSN()
}

func (g *KVGroup) AppliedLSN() uint64 {
	if g.rt == nil {
		return g.appliedGroupLSN.Load()
	}
	return g.rt.AppliedLSN()
}

func (g *KVGroup) SetCommittedLSN(lsn uint64) {
	if g.rt.Closed() || lsn == 0 {
		return
	}
	if lsn <= g.rt.CommittedLSN() {
		if g.rt.AppliedLSN() < lsn {
			g.rt.SetCommittedLSN(lsn)
			if !g.deferEngineApply {
				_ = g.PersistAndApplyCommitted()
			}
		}
		return
	}
	g.rt.SetCommittedLSN(lsn)
	if !g.deferEngineApply {
		_ = g.PersistAndApplyCommitted()
	}
}

func (g *KVGroup) LastApplyError() error {
	g.statsMu.Lock()
	err := g.lastApplyErr
	g.statsMu.Unlock()
	if err != nil {
		return err
	}
	return g.rt.UnhealthyError()
}

func (g *KVGroup) UnhealthyError() error {
	return g.rt.UnhealthyError()
}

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
	out := KVHealthStats{
		ApplyErrors: g.applyErrors.Load(),
		FlushErrors: g.flushErrors.Load(),
	}
	if msg := g.lastApplyMsg.Load(); msg != nil {
		out.LastApplyErr = *msg
	}
	if msg := g.lastFlushMsg.Load(); msg != nil {
		out.LastFlushErr = *msg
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
	g.mu.RLock()
	defer g.mu.RUnlock()
	for _, p := range g.partitions {
		if p.isSweepable() {
			return true
		}
	}
	return false
}

func (g *KVGroup) HasPendingReclaim() bool {
	return g.rt.HasPendingReclaim()
}

func (g *KVGroup) HasPendingApply() bool {
	if g.rt.Closed() || g.rt.Installing() || g.rt.NeedsCatchup() {
		return false
	}
	if g.rt.UnhealthyError() != nil {
		return false
	}
	g.statsMu.Lock()
	lastErr := g.lastApplyErr
	g.statsMu.Unlock()
	if lastErr != nil {
		return true
	}
	target := g.rt.CommittedLSN()
	if g.wal != nil {
		if persisted := g.wal.PersistedCommittedLSN(g.groupID); persisted < target {
			target = persisted
		}
	}
	return g.appliedGroupLSN.Load() < target
}

func (g *KVGroup) NotifyPersistedCommit() {
	if !g.deferEngineApply {
		return
	}
	g.rt.NotifyPersistedCommit()
}

func (g *KVGroup) HasUnpersistedCommit() bool { return g.rt.HasUnpersistedCommit() }

func (g *KVGroup) SyncDurableCommitToWAL() { g.rt.SyncDurableCommitToWAL() }

func (g *KVGroup) NeedsCommitPersistToUnblock(walCommitted, walPersisted uint64) bool {
	return walCommitted > walPersisted && !g.HasPendingApply()
}

func (g *KVGroup) NeedsPersistedNotify(_ uint64) bool { return g.HasPendingApply() }

func (g *KVGroup) TracesCommitPersist() bool { return g.traceSink != nil }

func (g *KVGroup) OnCommitPersisted(persistedLSN uint64) {
	if persistedLSN > 0 && g.traceSink != nil {
		g.emitKVTrace("KV.PersistCommit", []any{persistedLSN}, map[string]any{"lsn": persistedLSN})
	}
	if g.HasPendingApply() {
		g.NotifyPersistedCommit()
	}
}

func (g *KVGroup) ApplyPersisted(persistedLSN uint64) error {
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	gen := g.rt.ResetGen()
	if hookPtr := g.beforeApplyHook.Load(); hookPtr != nil && *hookPtr != nil {
		(*hookPtr)()
	}
	err := g.applyPersistedWithGen(persistedLSN, gen)
	if hookPtr := g.afterApplyHook.Load(); hookPtr != nil && *hookPtr != nil {
		(*hookPtr)()
	}
	return mapKVShardErr(err)
}

func (g *KVGroup) applyPersistedWithGen(persistedLSN, gen uint64) error {
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return err
	}
	if persistedLSN == 0 {
		return nil
	}
	for {
		progressed, needRetry, err := g.rt.StepApplyUpToWithGen(context.Background(), persistedLSN, gen)
		if err != nil {
			return err
		}
		if needRetry || !progressed || g.rt.ResetGen() != gen {
			return nil
		}
		target := min(persistedLSN, g.rt.CommittedLSN())
		if g.wal != nil {
			if p := g.wal.PersistedCommittedLSN(g.groupID); p < target {
				target = p
			}
		}
		if g.rt.AppliedLSN() >= target {
			return nil
		}
	}
}

func (g *KVGroup) PersistAndApplyCommitted() error {
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return err
	}
	target := g.rt.CommittedLSN()
	if target == 0 {
		return nil
	}
	if g.wal != nil && g.rt.DurableLSN() < target {
		if err := g.rt.FlushWAL(); err != nil {
			return mapKVShardErr(err)
		}
	}
	return mapKVShardErr(g.rt.PersistCommitAndApply(context.Background(), target))
}

func (g *KVGroup) ApplyWALRecords(recs []wal.Record) error {
	return mapKVShardErr(g.rt.ApplyLocalWALRecords(recs))
}

func (g *KVGroup) ApplyReplicated(recs []wal.Record) error {
	if len(recs) == 0 {
		return nil
	}
	return g.ApplyReplicatedWithCommit(recs, math.MaxUint64)
}

func (g *KVGroup) ApplyReplicatedWithCommit(recs []wal.Record, leaderCommittedLSN uint64) error {
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return err
	}
	if len(recs) > 0 {
		if err := g.rt.AppendReplicated(recs); err != nil {
			return mapKVShardErr(err)
		}
	}
	if leaderCommittedLSN > 0 {
		g.rt.AdvanceCommit(leaderCommittedLSN)
		if !g.deferEngineApply {
			if err := g.PersistAndApplyCommitted(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (g *KVGroup) StageReplicated(recs []wal.Record) (shard.ReplicatedStage, error) {
	if g.rt.Closed() {
		return shard.ReplicatedStage{}, engine.ErrEngineClosed
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return shard.ReplicatedStage{}, err
	}
	st, err := g.rt.StageReplicated(recs)
	if err != nil {
		return shard.ReplicatedStage{}, mapKVShardErr(err)
	}
	return st, nil
}

func (g *KVGroup) WaitReplicatedDurable(stage shard.ReplicatedStage) error {
	return mapKVShardErr(g.rt.WaitReplicatedDurable(stage))
}

func (g *KVGroup) CompleteReplicatedWithCommit(stage shard.ReplicatedStage, leaderCommittedLSN uint64) error {
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return err
	}
	if err := g.rt.CompleteReplicatedWithCommit(stage, leaderCommittedLSN); err != nil {
		return mapKVShardErr(err)
	}
	if leaderCommittedLSN > 0 && !g.deferEngineApply {
		if err := g.PersistAndApplyCommitted(); err != nil {
			return err
		}
	}
	return nil
}

func (g *KVGroup) FlushPendingReplicated() error {
	return g.PersistAndApplyCommitted()
}

func (g *KVGroup) FlushPendingReplicatedContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return contextCauseOrErr(ctx)
	}
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if err := g.rt.UnhealthyError(); err != nil {
		return err
	}
	if g.rt.Installing() || g.rt.NeedsCatchup() {
		return ErrNeedCatchup
	}

	target := g.rt.CommittedLSN()
	if target == 0 {
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return contextCauseOrErr(ctx)
		}
		if g.rt.Closed() {
			return engine.ErrEngineClosed
		}
		if err := g.rt.UnhealthyError(); err != nil {
			return err
		}
		if g.rt.Installing() || g.rt.NeedsCatchup() {
			return ErrNeedCatchup
		}
		needTarget := min(target, g.rt.CommittedLSN())
		if needTarget == 0 || g.rt.AppliedLSN() >= needTarget {
			return nil
		}

		done, getErr, _, ok := g.rt.StartOrJoinSharedFlush(g.FlushPendingReplicated)
		if !ok {
			return engine.ErrEngineClosed
		}

		select {
		case <-done:
			if err := getErr(); err != nil {
				return err
			}
			if g.rt.Closed() {
				return engine.ErrEngineClosed
			}
			if err := g.rt.UnhealthyError(); err != nil {
				return err
			}
			if g.rt.Installing() || g.rt.NeedsCatchup() {
				return ErrNeedCatchup
			}
			needTarget = min(target, g.rt.CommittedLSN())
			if needTarget == 0 || g.rt.AppliedLSN() >= needTarget {
				return nil
			}
			timer := time.NewTimer(time.Millisecond)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return contextCauseOrErr(ctx)
			}
		case <-ctx.Done():
			return contextCauseOrErr(ctx)
		}
	}
}

func (g *KVGroup) TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash uint64) error {
	if err := g.rt.Truncate(anchorTerm, anchorLSN, anchorHash); err != nil {
		return mapTruncateErr(err)
	}
	return nil
}

func (g *KVGroup) TruncateWAL(targetTerm, targetLSN, targetHash uint64) error {
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if !g.rt.Fenced() {
		return ErrNotFenced
	}
	if err := g.rt.Truncate(targetTerm, targetLSN, targetHash); err != nil {
		return mapTruncateErr(err)
	}
	return nil
}

func (g *KVGroup) AppendShardTruncate(targetTerm, targetLSN, targetHash uint64) error {
	return g.TruncateWAL(targetTerm, targetLSN, targetHash)
}

func (g *KVGroup) AppendShardReset(term, lsn, prefixHash uint64) error {
	return mapKVShardErr(g.rt.AppendShardReset(term, lsn, prefixHash))
}

func (g *KVGroup) RebuildFromWAL(maxLSN uint64) error {
	err := g.rt.RollbackOverlayOrCatchup(maxLSN)
	if err != nil {
		if errors.Is(err, shard.ErrNeedsCatchup) {
			return fmt.Errorf("%w: %w", ErrNeedCatchup, err)
		}
		return mapKVShardErr(err)
	}
	g.emitKVTrace("KV.TruncateOverlay", []any{maxLSN}, map[string]any{"target_lsn": maxLSN})
	return nil
}

func (g *KVGroup) Fence() (term, lastLSN, prefixHash uint64, err error) {
	term, lastLSN, prefixHash, err = g.rt.Fence()
	return term, lastLSN, prefixHash, mapKVShardErr(err)
}

func (g *KVGroup) SetFenced(fenced bool) {
	g.rt.SetFenced(fenced)
	if fenced {
		g.emitKVTrace("KV.Fence", nil, nil)
	} else if !g.rt.Fenced() {
		g.emitKVTrace("KV.Unfence", nil, nil)
	}
}

func (g *KVGroup) Unfence(newTerm uint64)         { _ = g.rt.Unfence(newTerm) }
func (g *KVGroup) UnfenceFollower(newTerm uint64) { _ = g.rt.UnfenceFollower(newTerm) }
func (g *KVGroup) IsFenced() bool {
	if g.rt == nil {
		return true
	}
	return g.rt.Fenced()
}

func (g *KVGroup) FlushWAL() error { return mapKVShardErr(g.rt.FlushWAL()) }

func (g *KVGroup) AppendTermBarrier(term uint64) (uint64, error) {
	lsn, err := g.rt.AppendTermBarrier(term)
	return lsn, mapKVShardErr(err)
}

func (g *KVGroup) SetTerm(term uint64) { g.rt.SetTerm(term) }
func (g *KVGroup) Term() uint64        { return g.rt.Term() }

func (g *KVGroup) DurableLSN() uint64 {
	if g.wal == nil {
		return g.rt.DurableLSN()
	}
	if g.wal.PerShardLSN() {
		return g.wal.ShardDurableLSN(g.groupID)
	}
	return g.wal.DurableLSN()
}

func (g *KVGroup) WALState() (term, durableLSN, stagedLSN, prefixHash uint64) {
	return g.rt.WALState()
}

func (g *KVGroup) NeedsCatchup() bool {
	if g.rt == nil {
		return false
	}
	return g.rt.NeedsCatchup()
}

func (g *KVGroup) EscalateStuckFenced() (bool, error) {
	escalated, err := g.rt.EscalateStuckFenced()
	return escalated, mapKVShardErr(err)
}

func (g *KVGroup) ReclaimWAL() error {
	ctx, cancel := withClockTimeout(context.Background(), g.clock, defaultKVReclaimFlushTimeout)
	defer cancel()
	return g.ReclaimWALContext(ctx)
}

func (g *KVGroup) ReclaimWALContext(ctx context.Context) error {
	if g.rt.Closed() {
		return engine.ErrEngineClosed
	}
	if g.wal == nil || g.walCoord == nil {
		return nil
	}
	return mapKVShardErr(g.rt.ReclaimWAL(ctx))
}

func (g *KVGroup) Close() error {
	return g.rt.Close()
}

func (g *KVGroup) recordFlushStats(err error) {
	if err == nil ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, engine.ErrEngineClosed) {
		return
	}
	g.flushErrors.Add(1)
	msg := err.Error()
	g.lastFlushMsg.Store(&msg)
	if shouldLog, consecutive, suppressed := g.flushErrWarn.Fail(g.clock.MonoNow(), g.clock.Now(), err); shouldLog {
		g.log().Warn("cluster: kvgroup flush failed",
			"group_id", g.groupID,
			"err", err,
			"consecutive", consecutive,
			"suppressed", suppressed,
		)
	}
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
		// Serialize rt.Stage + enqueueApplyEntry across sibling partitions so
		// applyQueue stays in strict ascending GroupLSN order. The caller
		// (kvengine.Table.appendLocked) holds its partition's qmu until after
		// enqueueLocked completes, so Apply(upTo) waiting on that partition's
		// qmu will always observe the record in the partition's overlay queue.
		g.stageOrderMu.Lock()
		defer g.stageOrderMu.Unlock()

		var stageErr error
		if bypassAdmission {
			st, stageErr = g.rt.StageBypassAdmission(payload)
		} else {
			st, stageErr = g.rt.Stage(payload)
		}
		if stageErr != nil {
			return stageErr
		}
		g.enqueueApplyEntry(kvGroupApplyEntry{
			lsn:          st.ID.LSN,
			partID:       l.partID,
			isControl:    false,
			lastPartSeq:  lastSeq,
			payloadBytes: int32(min(len(payload), math.MaxInt32)),
		})
		return nil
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
	flushedLSN, err := e.group.flushDBContext(ctx)
	if err != nil {
		e.group.recordFlushStats(err)
		return shard.CheckpointResult{Err: err}
	}
	e.group.flushErrWarn.Succeed()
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
	g.mu.RLock()
	for _, p := range g.partitions {
		if lsn := p.rawEng.AppliedLSN(); lsn > recoveredLSN {
			recoveredLSN = lsn
		}
	}
	g.mu.RUnlock()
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
	g.appliedGroupLSN.Store(recoveredLSN)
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
	g := e.group
	var (
		ckpt    uint64
		entries []pebblepool.PartitionEntry
	)
	if g.pebbleDB != nil {
		if gm, ok, err := g.pebbleDB.ReadGroupMeta(g.groupID); err == nil && ok {
			ckpt = gm.AppliedGroupLSN
		}
		entries, _ = g.pebbleDB.ListPartitions(g.groupID)
	} else if g.memDB != nil {
		if gm, ok, err := g.memDB.ReadGroupMeta(g.groupID); err == nil && ok {
			ckpt = gm.AppliedGroupLSN
		}
		entries, _ = g.memDB.ListPartitions(g.groupID)
	}
	lsns := make(map[string]uint64, len(entries))
	for _, ent := range entries {
		lsns[strconv.FormatUint(uint64(ent.PartitionID), 10)] = ent.Meta.AppliedGroupLSN
	}
	return ckpt, lsns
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
	if e.group.pebbleDB != nil {
		return e.group.pebbleDB.BackgroundError()
	}
	return nil
}

func (e *kvGroupEngine) ClassifyError(err error) (shard.ErrorClass, bool) {
	if err == nil {
		return shard.ClassNone, false
	}
	if c, ok := kvengine.ClassifyError(err); ok {
		return c, true
	}
	if pebble.IsCorruptionError(err) ||
		errors.Is(err, pebble.ErrCorruption) ||
		errors.Is(err, pebble.ErrReadOnly) ||
		errors.Is(err, pebblepool.ErrCorruptMeta) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, engine.ErrInstallMarkerIndeterminate) ||
		errors.Is(err, ErrIncompatibleFormat) {
		return shard.ClassFatalStorage, true
	}
	if errors.Is(err, engine.ErrEngineClosed) ||
		errors.Is(err, pebble.ErrClosed) ||
		errors.Is(err, pebblepool.ErrClosed) ||
		errors.Is(err, engine.ErrFenced) ||
		errors.Is(err, engine.ErrMutationOutcomeUnknown) ||
		errors.Is(err, engine.ErrNeedCatchup) ||
		errors.Is(err, ErrNeedCatchup) ||
		errors.Is(err, ErrNotPrimary) ||
		errors.Is(err, ErrCatchupAborted) {
		return shard.ClassRuntimeControl, true
	}
	if errors.Is(err, ErrNotFenced) ||
		errors.Is(err, ErrInvalidMessage) ||
		errors.Is(err, engine.ErrSuffixAlreadyApplied) ||
		errors.Is(err, ErrPartFrozen) ||
		errors.Is(err, ErrPartStaleEpoch) ||
		errors.Is(err, ErrPartFutureEpoch) ||
		errors.Is(err, ErrPartNotFound) ||
		errors.Is(err, ErrPartReclaimed) {
		return shard.ClassCallerValidation, true
	}
	return shard.ClassNone, false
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
	if e.group.markerMgr != nil {
		return e.group.markerMgr.Close()
	}
	return nil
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
				if _, has := prevSeqByP[p.partID]; !has && p.tbl != nil {
					prevSeqByP[p.partID] = p.tbl.AppliedPartitionSeq()
				}
			}
		} else {
			for _, p := range parts {
				if _, has := prevSeqByP[p.partID]; !has && p.tbl != nil {
					prevSeqByP[p.partID] = p.tbl.PartSeqAtLSN(anchorLSN)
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
			if isKVPartControlPayload(env.Payload) {
				ctrl, err := decodeKVPartControlPayload(env.Payload)
				if err != nil {
					return false, err
				}
				if g.isStaleControlRecord(env.PartitionID, ctrl) {
					continue
				}
				// P1-C: Check local snapshot presence BEFORE follower WAL append
				// so missing-snapshot or stale-local-key followers fail closed
				// without polluting their WAL.
				if ctrl.op == kvPartOpSnapInstall {
					if err := g.validateSnapInstallLocalData(env.PartitionID, ctrl); err != nil {
						return false, err
					}
					if cur := getPrevSeq(env.PartitionID); ctrl.snapSeq > cur {
						prevSeqByP[env.PartitionID] = ctrl.snapSeq
					}
				} else if ctrl.op == kvPartOpActivate {
					curSeq := getPrevSeq(env.PartitionID)
					if ctrl.expectedSeq > 0 && curSeq < ctrl.expectedSeq {
						return false, fmt.Errorf("%w: follower missing partition %d data for activate (have seq=%d, expected=%d)",
							shard.ErrNeedsCatchup, env.PartitionID, curSeq, ctrl.expectedSeq)
					}
					if ctrl.expectedSeq > curSeq {
						prevSeqByP[env.PartitionID] = ctrl.expectedSeq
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

	if isKVPartControlPayload(env.Payload) {
		ctrl, err := decodeKVPartControlPayload(env.Payload)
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
		switch ctrl.op {
		case kvPartOpInit:
			if _, err := g.ensurePartition(context.Background(), env.PartitionID, ctrl.epoch, false, 0); err != nil {
				return err
			}
		case kvPartOpSnapInstall:
			if err := g.validateSnapInstallLocalData(env.PartitionID, ctrl); err != nil {
				return err
			}
			if ctrl.snapSeq > 0 {
				if p := g.partition(env.PartitionID); p != nil && p.tbl != nil {
					p.tbl.AdvanceStagedPartitionSeqFloor(ctrl.snapSeq)
				}
			} else {
				p, err := g.ensurePartition(context.Background(), env.PartitionID, ctrl.snapEpoch, false, 0)
				if err != nil {
					return err
				}
				if p != nil && p.tbl != nil {
					p.tbl.AdvanceStagedPartitionSeqFloor(ctrl.snapSeq)
				}
			}
		case kvPartOpFreeze:
			if _, err := g.ensurePartition(context.Background(), env.PartitionID, ctrl.frozenEpoch, false, 0); err != nil {
				return err
			}
		case kvPartOpActivate:
			p := g.partition(env.PartitionID)
			if ctrl.expectedSeq > 0 {
				var have partition.PartitionSeq
				if p != nil && p.tbl != nil {
					have = p.tbl.LastPartitionSeq()
				}
				if p == nil || p.tbl == nil || have < ctrl.expectedSeq {
					return fmt.Errorf("%w: follower missing partition %d data for activate in Add (have seq=%d, expected=%d)",
						shard.ErrNeedsCatchup, env.PartitionID, have, ctrl.expectedSeq)
				}
			} else {
				var err error
				p, err = g.ensurePartition(context.Background(), env.PartitionID, ctrl.epoch, false, 0)
				if err != nil {
					return err
				}
			}
			if p != nil && p.tbl != nil {
				p.tbl.AdvanceStagedPartitionSeqFloor(ctrl.expectedSeq)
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
	g.applyQMu.Lock()
	if lsn > g.lastStagedLSN {
		g.lastStagedLSN = lsn
	}
	g.applyQMu.Unlock()

	g.mu.RLock()
	for _, p := range g.partitions {
		if p.tbl != nil {
			p.tbl.SetLastLSN(lsn)
		}
	}
	g.mu.RUnlock()
}

func (s *kvGroupStaging) SetPersistedCommitLSN(lsn uint64) {
	for {
		cur := s.group.persistedCommitLSN.Load()
		if lsn <= cur || s.group.persistedCommitLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func (s *kvGroupStaging) MinNonTruncatableLSN() uint64 {
	return max(s.group.appliedGroupLSN.Load(), s.group.persistedCommitLSN.Load())
}

func (s *kvGroupStaging) AdvanceCommit(lsn uint64) {
	g := s.group
	for {
		cur := g.committedLSN.Load()
		if lsn <= cur || g.committedLSN.CompareAndSwap(cur, lsn) {
			break
		}
	}
	g.mu.RLock()
	for _, p := range g.partitions {
		if p.tbl != nil {
			p.tbl.AdvanceCommit(lsn)
		}
	}
	g.mu.RUnlock()
	g.applyCommittedControlUpTo(lsn)
}

func (s *kvGroupStaging) Apply(upTo uint64) shard.ApplyResult {
	g := s.group
	if g.rt != nil {
		g.emitKVTrace("KV.StartApply", []any{upTo}, map[string]any{"target_lsn": upTo})
	}
	err := g.applyUpTo(upTo)
	if err == nil {
		g.statsMu.Lock()
		g.lastApplyErr = nil
		g.statsMu.Unlock()
		g.applyErrWarn.Succeed()
	} else if !errors.Is(err, engine.ErrEngineClosed) &&
		!errors.Is(err, context.Canceled) &&
		!errors.Is(err, context.DeadlineExceeded) {
		g.statsMu.Lock()
		g.lastApplyErr = err
		g.statsMu.Unlock()
		g.applyErrors.Add(1)
		msg := err.Error()
		g.lastApplyMsg.Store(&msg)
		if shouldLog, consecutive, suppressed := g.applyErrWarn.Fail(g.clock.MonoNow(), g.clock.Now(), err); shouldLog {
			g.log().Warn("cluster: kvgroup apply persisted failed",
				"group_id", g.groupID,
				"target_lsn", upTo,
				"err", err,
				"consecutive", consecutive,
				"suppressed", suppressed,
			)
		}
	}
	return shard.ApplyResult{
		AppliedThrough: g.appliedGroupLSN.Load(),
		Err:            err,
	}
}

func (g *KVGroup) applyUpTo(upTo uint64) error {
	if upTo == 0 {
		return nil
	}
	// Ensure committed control transitions <= upTo are applied in memory.
	g.applyCommittedControlUpTo(upTo)

	for {
		g.applyQMu.Lock()
		if len(g.applyQueue) == 0 || g.applyQueue[0].lsn > upTo {
			g.applyQMu.Unlock()
			break
		}
		head := g.applyQueue[0]
		if head.skip {
			g.applyQMu.Unlock()
			if err := g.setDBGroupAppliedLSN(head.lsn); err != nil {
				return err
			}
			g.advanceAppliedGroupLSN(head.lsn)
			g.applyQMu.Lock()
			if len(g.applyQueue) >= 1 {
				g.applyQueue = g.applyQueue[1:]
				if len(g.applyQueue) == 0 {
					g.applyQueue = nil
				}
			}
			g.applyQMu.Unlock()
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
			for spanLen < len(g.applyQueue) && (singlePartOnly || spanLen < maxGroupApplyEntries) {
				next := g.applyQueue[spanLen]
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
			g.applyQMu.Unlock()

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
						return err
					}
				} else {
					if err := g.setDBGroupAppliedLSN(spanEndLSN); err != nil {
						return err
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
						return err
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
							return err
						}
					} else {
						if err := g.setDBGroupAppliedLSN(firstRunEndLSN); err != nil {
							return err
						}
					}
				}
			}
			g.advanceAppliedGroupLSN(appliedLSN)

			g.applyQMu.Lock()
			if len(g.applyQueue) >= popLen {
				g.applyQueue = g.applyQueue[popLen:]
				if len(g.applyQueue) == 0 {
					g.applyQueue = nil
				}
			}
			g.applyQMu.Unlock()
			continue
		}

		// Control op entry: apply atomically in strict GroupLSN order.
		g.applyQMu.Unlock()
		if err := g.applyControlEntryToEngine(head); err != nil {
			return err
		}
		g.advanceAppliedGroupLSN(head.lsn)

		g.applyQMu.Lock()
		if len(g.applyQueue) >= 1 {
			g.applyQueue = g.applyQueue[1:]
			if len(g.applyQueue) == 0 {
				g.applyQueue = nil
			}
		}
		g.applyQMu.Unlock()
	}

	// Advance [0x00][groupID] for trailing control-only WAL records
	// (RecTermBarrier / RecShardReset) so WAL recovery & reclaim never lag.
	if g.appliedGroupLSN.Load() < upTo {
		if err := g.setDBGroupAppliedLSN(upTo); err != nil {
			return err
		}
		g.advanceAppliedGroupLSN(upTo)
		g.mu.RLock()
		for _, p := range g.partitions {
			if p.tbl != nil {
				p.tbl.SetLastLSN(upTo)
			}
		}
		g.mu.RUnlock()
	}
	return nil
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
	if g.appliedGroupLSN.Load() < spanEndLSN {
		return g.setDBGroupAppliedLSN(spanEndLSN)
	}
	return nil
}

func (s *kvGroupStaging) Truncate(lsn uint64) {
	g := s.group
	g.applyQMu.Lock()
	kept := g.applyQueue[:0]
	var pendingFreeze map[partition.PartitionID]bool
	for _, ent := range g.applyQueue {
		if ent.lsn <= lsn {
			kept = append(kept, ent)
			if ent.isControl && !ent.skip && ent.ctrl.op == kvPartOpFreeze {
				if pendingFreeze == nil {
					pendingFreeze = make(map[partition.PartitionID]bool)
				}
				pendingFreeze[ent.partID] = true
			}
		}
	}
	if len(kept) == 0 {
		g.applyQueue = nil
	} else {
		g.applyQueue = kept
	}
	if g.lastStagedLSN > lsn {
		g.lastStagedLSN = max(lsn, g.appliedGroupLSN.Load())
	}
	g.applyQMu.Unlock()

	for {
		c := g.committedLSN.Load()
		if c <= lsn || g.committedLSN.CompareAndSwap(c, lsn) {
			break
		}
	}

	g.mu.RLock()
	parts := make([]*kvGroupPartition, 0, len(g.partitions))
	for _, p := range g.partitions {
		parts = append(parts, p)
	}
	g.mu.RUnlock()

	for _, p := range parts {
		if p.tbl != nil {
			p.tbl.Truncate(lsn)
		}
		// P1-4: Clear stuck freezeFencing when an uncommitted PartOpFreeze was
		// rolled back and no FreezePartition call or earlier PartOpFreeze is active.
		p.mu.Lock()
		if p.freezeFencing && !p.frozen && !p.freezeInProgress && !p.reclaimed && !pendingFreeze[p.partID] {
			p.freezeFencing = false
			p.stateGen.Add(1)
		}
		p.mu.Unlock()
	}
}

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
