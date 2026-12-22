// Package engine stores execution records for one shard.  it keeps active run
// state in off-heap memory and, when cold storage is configured, moves older
// records to disk so new runs can use that memory.  on restart it uses the cold
// records and replays the WAL to recover changes after the last durable state.
package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// ErrEngineClosed is returned when operating on a closed Engine. It aliases
// ErrArenaClosed so callers checking either sentinel match.
var ErrEngineClosed = ErrArenaClosed

// Option configures an Engine instance.
type Option func(*engineConfig)

const (
	// DefaultFlushAge is the default hot-tier retention age (5 minutes) after
	// which live runs become eligible for FlushAgedRuns. Tuned against prod
	// run_state_residence_duration (p50=7.2s, p75=2.7m, p90=54m; avg 1.21
	// steps/run) so ~78-80% of runs complete in DRAM and never touch cold.
	DefaultFlushAge = 300 * time.Second

	// DefaultHighWaterMark is the default slab arena DRAM utilization ratio
	// above which FlushForPressure evicts oldest hot runs to cold.
	DefaultHighWaterMark = 0.75

	// DefaultWALCheckpointBudget is the default total WAL byte budget above
	// which FlushForWALBudget flushes hot runs pinning old WAL segments.
	DefaultWALCheckpointBudget int64 = 128 << 20

	// defaultDataDirDefragMaxBytesPerSec is the default defrag copy throttle
	// applied when opening an Engine with a cold store on real disk / clock.
	defaultDataDirDefragMaxBytesPerSec int64 = 100 << 20

	// defaultPressureMaintKickCooldown rate-limits async maintenance wakeups
	// triggered when hot slab usage crosses highWaterMark.
	defaultPressureMaintKickCooldown = 100 * time.Millisecond

	// defaultWALBudgetKickCooldown rate-limits async maintenance wakeups
	// triggered when the shared WAL crosses the soft byte watermark.
	defaultWALBudgetKickCooldown = 250 * time.Millisecond

	// walBudgetSliceRuns caps how many runs FlushForWALBudget flushes while
	// holding lifecycleMu.RLock(0) before releasing the lock (and advancing the
	// WAL checkpoint in incremental maintenance passes) so failover LockAll
	// and segment reclamation never stall behind large backlogs.
	walBudgetSliceRuns = 256

	// walBudgetTickTimeBudget caps monotonic time spent inside one background
	// maintenance WAL-budget flush pass so FlushTombstones, DefragStep, and
	// idle slab release are never starved; remaining work re-kicks walBudgetKick.
	walBudgetTickTimeBudget = 2 * time.Second
)

type engineConfig struct {
	clock                     sys.Clock
	logger                    *slog.Logger
	arenaBytes                int
	maxRuns                   int
	maxRunsSet                bool
	initialMaxRuns            int
	runIndexBudget            *RunIndexBudget
	allowInitialOverdraft     bool
	preReservedRunIndexBytes  int64
	disarmPreReservedRunIndex func()
	numSprigs                 int
	tombstoneTTLSec           uint32
	poisonOnFree              bool
	reclaimHook               ReclaimFunc
	canReclaimTombstone       func(slotIdx uint32, ent *RunIndexEntry) bool
	maxOverflowBytes          int64
	preFault                  bool

	// Cold tier and LZ4 segmented WAL options.
	shardID                 uint32
	dataDir                 string
	walDir                  string
	coldFS                  sys.FileStore
	keepFS                  sys.FileStore
	coldOpts                []cold.Option
	defragMaxBytesPerSec    int64
	defragMaxBytesPerSecSet bool
	walFS                   sys.FileStore
	walOpts                 []wal.Option
	keyTTL                  time.Duration
	walDelay                time.Duration
	walDelaySet             bool
	walStripes              int
	walStripesSet           bool
	lz4WAL                  bool
	lz4WALSet               bool
	flushAgeSec             uint32
	highWaterMark           float64
	walCheckpointBudget     int64
	walCheckpointBudgetSet  bool
	onWALCheckpointAdvance  func()
	maintInterval           time.Duration
	maintErrHandler         func(error)
	keepReplayBytes         int64

	// Replication, shared per-node WAL, and commit-visibility hooks.
	walCoord           *wal.NodeWALCoordinator
	dirtySet           *shard.DirtySet
	repHook            ReplicationHook
	mutObserver        MutationObserver
	readCommitWaiter   ReadCommitWaiter
	reclaimHookWithLSN ReclaimWithLSNFunc
	commitTracking     bool
	startFenced        bool
	diskFullFlag       *atomic.Bool
	maxWALPendingBytes int64
}

// WithClock injects a deterministic or real Clock (defaults to sys.NewRealClock()).
func WithClock(clock sys.Clock) Option {
	return func(c *engineConfig) { c.clock = clock }
}

// WithLogger injects a *slog.Logger (defaults to slog.Default() when nil).
func WithLogger(l *slog.Logger) Option {
	return func(c *engineConfig) { c.logger = l }
}

func defaultLogger(l *slog.Logger) *slog.Logger {
	if l != nil {
		return l
	}
	return slog.Default()
}

// WithArenaBytes sets the contiguous anonymous mmap slab arena size (rounded up
// to a multiple of 4 MB; defaults to DefaultArenaBytes = 512 MiB).
func WithArenaBytes(bytes int) Option {
	return func(c *engineConfig) { c.arenaBytes = bytes }
}

// WithMaxRuns sets the off-heap RunIndex capacity (defaults to DefaultMaxRuns
// for standalone engines; 0 with WithRunIndexBudget means uncapped per shard
// and governed by the shared RunIndexBudget).
func WithMaxRuns(n int) Option {
	return func(c *engineConfig) {
		c.maxRuns = n
		c.maxRunsSet = true
	}
}

// WithInitialMaxRuns sets an optional initial logical run sizing hint for a
// growable RunIndex. When positive (or when WithRunIndexBudget is set), each
// sprig starts small and doubles on demand up to its cap and budget.
func WithInitialMaxRuns(n int) Option {
	return func(c *engineConfig) { c.initialMaxRuns = n }
}

// WithRunIndexBudget attaches a node-wide shared atomic RunIndexBudget across
// multiple Engine instances on a node, enabling per-sprig off-heap growth,
// post-burst shrink, and 85% soft watermark admission shedding on client
// CreateRecord calls.
func WithRunIndexBudget(b *RunIndexBudget) Option {
	return func(c *engineConfig) { c.runIndexBudget = b }
}

// WithPreReservedRunIndexBytes hands off bytes already reserved against the
// configured RunIndexBudget directly into Engine's initial RunIndex allocation
// without releasing them back to the shared pool during startup disk I/O.
// disarm (if non-nil) is invoked once NewRunIndexWithConfig adopts ownership
// of the pre-reserved bytes so the caller's deferred rollback release becomes
// a no-op; if Engine construction fails before ownership transfer, disarm is
// not invoked and the caller remains responsible for releasing bytes.
func WithPreReservedRunIndexBytes(bytes int64, disarm func()) Option {
	return func(c *engineConfig) {
		if bytes > 0 {
			c.preReservedRunIndexBytes = bytes
			c.disarmPreReservedRunIndex = disarm
		} else {
			c.preReservedRunIndexBytes = 0
			c.disarmPreReservedRunIndex = nil
		}
	}
}

// WithNumSprigs sets the number of lock-striped RunIndex sprigs (rounded up to
// a power of 2; 0 (default) auto-scales up to DefaultIndexSprigs = 128 based on
// maxRuns).
func WithNumSprigs(n int) Option {
	return func(c *engineConfig) { c.numSprigs = n }
}

// WithTombstoneTTL sets the RunIndex tombstone retention window before a
// tombstone slot may be recycled.
func WithTombstoneTTL(d time.Duration) Option {
	return func(c *engineConfig) {
		if d > 0 {
			sec := uint64(d / time.Second)
			if sec == 0 {
				sec = 1
			}
			if sec > math.MaxUint32 {
				sec = math.MaxUint32
			}
			c.tombstoneTTLSec = uint32(sec)
		}
	}
}

// WithPoisonOnFree enables 0xDEADBEEF poison-filling of freed off-heap slab
// chunks and write-after-free validation on re-allocation.
func WithPoisonOnFree(enabled bool) Option {
	return func(c *engineConfig) { c.poisonOnFree = enabled }
}

// WithReclaimHook installs a deferred-reclamation callback for detached hot
// slab chunks (used by replication to defer free until Delete.LSN <= committedLSN).
func WithReclaimHook(fn ReclaimFunc) Option {
	return func(c *engineConfig) { c.reclaimHook = fn }
}

// WithCanReclaimTombstone installs an optional hook consulted before
// recycling a tombstoned RunIndex slot.
func WithCanReclaimTombstone(fn func(slotIdx uint32, ent *RunIndexEntry) bool) Option {
	return func(c *engineConfig) { c.canReclaimTombstone = fn }
}

// WithMaxOverflowBytes bounds total slab bytes assignable to overflow size
// classes (Class 4: 1 MB, Class 5: 4 MB). Zero disables the cap.
func WithMaxOverflowBytes(n int64) Option {
	return func(c *engineConfig) { c.maxOverflowBytes = n }
}

// WithPreFault touches one byte per OS page of the off-heap RunIndex
// anonymous mmap regions during New so first-write page faults occur at startup
// rather than on the hot request path (default false).
func WithPreFault(enabled bool) Option {
	return func(c *engineConfig) { c.preFault = enabled }
}

// WithShardID sets the virtual shard ID stamped into WAL records and used for
// per-shard WAL replay and reclamation (default 0).
func WithShardID(shardID uint32) Option {
	return func(c *engineConfig) { c.shardID = shardID }
}

// WithDataDir opens an OSFileStore at dir for the cold store. If neither
// WithWALDir nor WithWALStore is configured, the WAL also defaults to dir.
func WithDataDir(dir string) Option {
	return func(c *engineConfig) { c.dataDir = dir }
}

// WithWALDir configures an independent OS filesystem directory/drive for the
// segmented WAL to isolate WAL I/O from cold block storage.
func WithWALDir(dir string) Option {
	return func(c *engineConfig) { c.walDir = dir }
}

// WithColdStore injects a custom sys.FileStore (e.g. sim.SimFS for DST) and
// optional cold.Options for the cold tier.
func WithColdStore(fs sys.FileStore, opts ...cold.Option) Option {
	return func(c *engineConfig) {
		c.coldFS = fs
		c.coldOpts = append(c.coldOpts, opts...)
	}
}

// WithKeepFS configures the buffered FileStore used for kept.json,
// wipe.started, and private WAL copies when recovery preserves local data.
// Keeping this separate from coldFS avoids unaligned WAL I/O against
// O_DIRECT / aligned-I/O cold stores. Defaults to coldFS when unset.
func WithKeepFS(fs sys.FileStore) Option {
	return func(c *engineConfig) {
		c.keepFS = fs
	}
}

// WithDefragMaxBytesPerSec configures background cold defragmentation copy
// pacing in bytes per second. Values <= 0 disable pacing. When unset, engines
// backed by real disk or real clock default to 100 MiB/s.
func WithDefragMaxBytesPerSec(bps int64) Option {
	return func(c *engineConfig) {
		c.defragMaxBytesPerSec = bps
		c.defragMaxBytesPerSecSet = true
	}
}

// WithWALStore injects a custom sys.FileStore (e.g. sim.SimFS for DST) and
// optional wal.Options for the segmented WAL.
func WithWALStore(fs sys.FileStore, opts ...wal.Option) Option {
	return func(c *engineConfig) {
		c.walFS = fs
		c.walOpts = append(c.walOpts, opts...)
	}
}

// WithWALDelay configures the initial T_wal group-commit delay (default 0,
// immediate Fdatasync per mutation). Can be updated live via SetWALDelay.
func WithWALDelay(d time.Duration) Option {
	return func(c *engineConfig) {
		if d < 0 {
			d = 0
		}
		c.walDelay = d
		c.walDelaySet = true
	}
}

// WithWALStripes configures the number of independent WAL stripes for parallel
// staging, off-lock LZ4+CRC32C compression, and Pwrite+Fdatasync (default 1).
func WithWALStripes(n int) Option {
	return func(c *engineConfig) {
		if n <= 1 {
			c.walStripes = 1
		} else {
			c.walStripes = n
		}
		c.walStripesSet = true
	}
}

// WithLZ4WAL enables or disables LZ4 block compression on WAL group-commit
// batches (default true).
func WithLZ4WAL(enabled bool) Option {
	return func(c *engineConfig) {
		c.lz4WAL = enabled
		c.lz4WALSet = true
	}
}

// WithFlushAge configures the hot-tier aging threshold after which
// FlushAgedRuns flushes live runs to cold (default 300s).
func WithFlushAge(d time.Duration) Option {
	return func(c *engineConfig) {
		if d > 0 {
			sec := uint64(d / time.Second)
			if sec == 0 {
				sec = 1
			}
			if sec > math.MaxUint32 {
				sec = math.MaxUint32
			}
			c.flushAgeSec = uint32(sec)
		}
	}
}

// WithHighWaterMark configures the slab arena DRAM utilization ratio (0..1)
// above which FlushForPressure evicts oldest hot runs to cold (default 0.75).
func WithHighWaterMark(ratio float64) Option {
	return func(c *engineConfig) {
		if ratio > 0 && ratio <= 1 {
			c.highWaterMark = ratio
		}
	}
}

// WithBackgroundMaintenance enables an automatic background maintenance
// goroutine that ticks every interval and runs a bounded pass of
// FlushForPressure, FlushAgedRuns, FlushTombstones, ReclaimWAL, and DefragStep.
// Default 0 disables background maintenance.
func WithBackgroundMaintenance(interval time.Duration) Option {
	return func(c *engineConfig) {
		if interval <= 0 {
			c.maintInterval = 0
		} else {
			c.maintInterval = interval
		}
	}
}

// WithWALKeepReplayBytes configures the minimum sealed WAL replay bytes
// retained by background maintenance's ReclaimWAL pass (default 0).
func WithWALKeepReplayBytes(n int64) Option {
	return func(c *engineConfig) {
		if n >= 0 {
			c.keepReplayBytes = n
		}
	}
}

// WithKeyTTL configures the retention TTL stamped onto global key tombstones
// emitted on DeleteRecord. Required; must be > 0.
func WithKeyTTL(d time.Duration) Option {
	return func(c *engineConfig) {
		c.keyTTL = d
	}
}

// WithWALCheckpointBudget configures the total WAL byte threshold above which
// FlushForWALBudget flushes hot runs pinning old WAL segments (default 128 MiB).
func WithWALCheckpointBudget(bytes int64) Option {
	return func(c *engineConfig) {
		if bytes > 0 {
			c.walCheckpointBudget = bytes
			c.walCheckpointBudgetSet = true
		}
	}
}

// WithOnWALCheckpointAdvance registers a non-blocking callback invoked when
// WAL checkpoint advancement raises this shard's durable CheckpointLSN.
func WithOnWALCheckpointAdvance(fn func()) Option {
	return func(c *engineConfig) {
		c.onWALCheckpointAdvance = fn
	}
}

// WithMaintenanceErrorHandler registers a callback invoked when background
// maintenance encounters an operational error instead of silently discarding it.
func WithMaintenanceErrorHandler(fn func(error)) Option {
	return func(c *engineConfig) { c.maintErrHandler = fn }
}

// WithDirtySet attaches the node-level dirty-shard tracker so Run shards
// participate in O(dirty) shared WAL reclamation.
func WithDirtySet(ds *shard.DirtySet) Option {
	return func(c *engineConfig) { c.dirtySet = ds }
}

// WithDiskFullFlag attaches an external disk-full flag forwarded to the shard
// runtime's write admission check.
func WithDiskFullFlag(flag *atomic.Bool) Option {
	return func(c *engineConfig) { c.diskFullFlag = flag }
}

// WithMaxWALPendingBytes configures the pending WAL byte threshold forwarded
// to the shard runtime's write admission check.
func WithMaxWALPendingBytes(maxBytes int64) Option {
	return func(c *engineConfig) { c.maxWALPendingBytes = maxBytes }
}

// Engine is the single-shard off-heap tiered storage engine.
// It stores its 32-byte RunIndex entries and hot record payload chunks in
// anonymous mmap arenas with zero Go GC pointers per record, optionally
// integrates an LZ4-compressed segmented WAL and 4 MiB O_DIRECT cold block
// store, and exposes record-oriented CRUD, section loads, sub-records,
// mailboxes, and conservation reporting.
//
// Lock ordering (strictly acyclic; enforced under -tags lockrank):
//
//	Runtime Band 1 (RuntimeReclaim < RuntimeApply) ->
//	  lifecycleMu (RunLifecycle [18]) -> indexSprig.mu (RunSprig [19]) ->
//	  RuntimeStage [20] -> SlabAllocator (RunSlab [28]) ->
//	  cold (RunColdWrite [29] < RunColdMeta [30] < RunColdIO [31]) ->
//	  tombMu (RunTombLeaf [32]) -> Runtime Band 3 leaves
type Engine struct {
	lifecycleMu lifecycleStripedRWMutex
	rt          *shard.Runtime
	adapter     *runShardAdapter
	clock       sys.Clock
	logger      *slog.Logger
	initCfg     engineConfig
	alloc       *SlabAllocator
	index       *RunIndex
	reclaimHook ReclaimFunc
	closing     atomic.Bool
	closed      atomic.Bool
	closeCtx    context.Context
	closeCancel context.CancelFunc

	// Cold tier and WAL configuration (WAL lifecycle is owned by rt).
	shardID                   uint32
	walFS                     sys.FileStore
	coldFS                    sys.FileStore
	keepFS                    sys.FileStore
	cold                      *cold.Store
	keyTTL                    time.Duration
	flushAgeSec               uint32
	highWaterMark             float64
	walCheckpointBudget       atomic.Int64
	walCheckpointBudgetCustom bool
	onWALCheckpointAdvance    func()
	walDelayNS                atomic.Int64

	// Replication hooks, cold persistence watermark, and recent deletes.
	coldMaxFlushedLSN atomic.Uint64
	// coldFlushIntentLSN is raised to the flushed LSN of a run before the run
	// is written to cold.  a snapshot pin records it in run.cut.  if it is too
	// low, the follower rejects the snapshot and catchup never completes.
	coldFlushIntentLSN                atomic.Uint64
	commitWaitEnabled                 atomic.Bool
	commitWaiters                     atomic.Int32
	hookMu                            sync.RWMutex
	repHook                           ReplicationHook
	mutObserver                       MutationObserver
	readCommitWaiter                  ReadCommitWaiter
	reclaimHookWithLSN                ReclaimWithLSNFunc
	applyHookMu                       sync.RWMutex
	applyHook                         func(wal.Record) error
	beforeWaitStagedTailCommitForTest atomic.Pointer[func()]
	applyOOMLSN                       atomic.Uint64
	applyOOMCount                     atomic.Int32
	applyOOMStartNS                   atomic.Int64
	applyOOMNeedSpill                 atomic.Bool
	applyOOMSpillEmpty                atomic.Bool
	inFlightColdFlushes               atomic.Int32
	replayActive                      atomic.Int32
	inWALRecovery                     atomic.Bool
	recentDelMu                       sync.Mutex
	recentDeletes                     recentDeleteRing

	// Catchup cold-dedup state preserved across ResetFromColdSnapshot -> ApplyReplicated
	// (serialized by Runtime Band 1 applyMu).
	catchupColdFlushedLSN    map[ulid.ULID]uint64
	catchupColdMaxFlushedLSN uint64

	// Run age at Delete histogram buckets for canary FlushAge tuning, striped
	// across 64 cache lines ([8]atomic.Uint64 == 64B per stripe) to eliminate
	// cache-line bouncing on parallel Deletes:
	// [0]<=1s, [1]<=10s, [2]<=60s, [3]<=5m, [4]<=15m, [5]<=1h, [6]<=24h, [7]>24h.
	runAgeAtDelete [telemetryStripes][8]atomic.Uint64
	flushBytes     flushByteCounters
	liveRunCensus  atomic.Pointer[LiveRunCensus]

	recovery recoveryStats

	// Background maintenance worker (optional, enabled via WithBackgroundMaintenance).
	maintInterval          time.Duration
	maintErrHandler        func(error)
	maintErrMu             sync.Mutex
	maintErrors            uint64
	maintErrorsByStage     map[string]uint64
	lastMaintErr           string
	lastMaintStage         string
	lastMaintErrAt         int64
	keepReplayBytes        int64
	maintStop              chan struct{}
	maintStopOnce          sync.Once
	maintWG                sync.WaitGroup
	maintKick              chan struct{}
	walBudgetKick          chan struct{}
	defragKick             chan struct{}
	defragPressure         atomic.Uint32
	pressureThresholdBytes atomic.Int64
	maxActiveArenaBytes    atomic.Int64
	hasMaxActiveArenaBytes atomic.Bool
	pressureKickCooldown   time.Duration
	lastPressureKickNS     atomic.Int64
	walBudgetKickCooldown  time.Duration
	lastWALBudgetKickNS    atomic.Int64
	coldActiveMu           sync.Mutex
	coldActiveBlockID      uint32
	coldActiveFirstSeenSec uint32

	// the cold tombstone flusher runs whenever a cold store exists.
	// tombPassDone is closed when the next flusher pass ends.
	tombKick     chan struct{}
	tombPassMu   sync.Mutex
	tombPassDone chan struct{}

	// TierFlushing waiter coordination (touched only when a mutator hits TierFlushing).
	flushMu    sync.Mutex
	flushCond  *sync.Cond
	flushEpoch atomic.Uint64

	// Follower ApplyReplicated batch-in-progress coordination so cold flushes
	// skip only runs touched by an in-flight batch and checkpoints never advance
	// past unapplied WAL records.
	applyingBatch     atomic.Int32
	applyBatchBaseLSN atomic.Uint64
	applyBatchMu      sync.Mutex
	applyBatchCond    *sync.Cond
	applyingRunsMu    sync.RWMutex
	applyingRuns      map[ulid.ULID]struct{}
	applyingAllRuns   bool

	// Active pinned catchup snapshots keyed by monotonic pinID so overlapping
	// catchup sessions read only from their own pinned cold block files.
	snapPinMu   sync.Mutex
	nextSnapPin uint64
	snapPins    map[uint64]*runSnapshotPin
	// coldCloseMu is a leaf lock protecting the cold store pointer between
	// signalColdClosing (before stopMaintenance) and AbandonAfterCrash's detach.
	coldCloseMu sync.Mutex

	// Brief write-pause coordination used only when FlushDirtyForSnapshot sees
	// repeated concurrent uncommitted mutations on a run it must flush.
	snapshotPauseWrites atomic.Int32
	snapshotPauseMu     sync.Mutex
	snapshotPauseCond   *sync.Cond

	// In-flight cold-delete registration coordination so FlushDirtyForSnapshot
	// waits for all committed cold deletes <= snapLSN to register with cold
	// before flushing tombstones and sealing.
	inFlightColdDeletes atomic.Int32
	coldDelMu           sync.Mutex
	coldDelCond         *sync.Cond
	coldDelEpoch        atomic.Uint64

	// Slow-primary telemetry: 64 cache-line-padded stripes combining in-flight
	// primary mutation counts and apply latency samples so parallel mutations
	// touch disjoint cache lines, plus cold disk read latency ring.
	telemetry       [telemetryStripes]telemetryStripe
	coldReadLatency latencyRing

	// Per-block Tombstone GC and unpersisted cold-delete tracking (leaf lock).
	userCanReclaimTomb     func(slotIdx uint32, ent *RunIndexEntry) bool
	tombMu                 lockrank.Mutex[lockrank.RunTombLeaf]
	unpersistedColdDeletes map[ulid.ULID][]unpersistedColdDelete
	// coldDeletesAwaitingCommit contains the cold deletes of Delete and Migrate
	// records above the commit point, from calls that returned before the
	// commit and from a restart or rebuild replay.  tombMu guards it.  a
	// rebuild clears it, and each record that the rebuild replays does its
	// own cold delete.
	coldDeletesAwaitingCommit map[ulid.ULID][]coldDeleteAwaitingCommit
}

var (
	_ sys.ConservationReporter = (*Engine)(nil)
)

func (e *Engine) log() *slog.Logger {
	return defaultLogger(e.logger)
}

// recoveryStats counts the work that New did to recover.  New writes it, and
// nothing changes it later.
type recoveryStats struct {
	// walRecords counts the WAL records that replay applied.
	walRecords int64
	// peakHotBytes is the largest slab arena use that replay saw.
	peakHotBytes int64
	// coldMetaReads counts the cold runs whose metadata recovery read from
	// disk because their footer summary did not have all fields.
	coldMetaReads int
}

// ResolveRunSizing applies opts onto the default engine sizing configuration
// and returns the effective (maxRuns, numSprigs, arenaBytes) values. A returned
// numSprigs of 0 means RunIndex auto-scales sprigs based on maxRuns (matching
// EstimateRunIndexBytes(maxRuns, 0)).
func ResolveRunSizing(opts ...Option) (maxRuns, numSprigs, arenaBytes int) {
	maxRuns, _, numSprigs, arenaBytes = ResolveRunIndexSizing(opts...)
	return maxRuns, numSprigs, arenaBytes
}

// ResolveRunIndexSizing applies opts onto the default engine sizing
// configuration and returns the effective (maxRuns, initialRuns, numSprigs,
// arenaBytes) values.
func ResolveRunIndexSizing(opts ...Option) (maxRuns, initialRuns, numSprigs, arenaBytes int) {
	cfg := engineConfig{
		arenaBytes: DefaultArenaBytes,
		maxRuns:    DefaultMaxRuns,
		numSprigs:  0,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.runIndexBudget != nil && !cfg.maxRunsSet {
		cfg.maxRuns = 0
	}
	return cfg.maxRuns, cfg.initialMaxRuns, cfg.numSprigs, cfg.arenaBytes
}

func newRunIndexForConfig(cfg engineConfig) (*RunIndex, error) {
	return NewRunIndexWithConfig(RunIndexConfig{
		MaxRuns:               cfg.maxRuns,
		InitialRuns:           cfg.initialMaxRuns,
		NumSprigs:             cfg.numSprigs,
		TombstoneTTLSec:       cfg.tombstoneTTLSec,
		Budget:                cfg.runIndexBudget,
		AllowInitialOverdraft: cfg.allowInitialOverdraft,
		PreReservedBytes:      cfg.preReservedRunIndexBytes,
		DisarmPreReserved:     cfg.disarmPreReservedRunIndex,
	})
}

func hasPersistedShardState(shardID uint32, walStore *wal.WAL, coldFS sys.FileStore) bool {
	if walStore != nil {
		if st, ok := walStore.ShardState(shardID); ok && (st.DurableLSN > 0 || st.LastTerm > 0) {
			return true
		}
		if (shardID == 0 && !walStore.PerShardLSN() && walStore.DurableLSN() > 0) ||
			walStore.Checkpoint(shardID) > 0 ||
			walStore.CommittedLSN(shardID) > 0 {
			return true
		}
	}
	if coldFS != nil {
		names, err := coldFS.List()
		if err == nil {
			for _, name := range names {
				if (strings.HasPrefix(name, "blk-") && strings.HasSuffix(name, ".dat")) ||
					name == "install.inprogress" ||
					name == runCkptFileName {
					return true
				}
			}
		}
	}
	return false
}

// New constructs an off-heap tiered Engine with the provided options.
// When a cold store and/or WAL is configured, New automatically recovers cold
// blocks and replays WAL records before returning.
func New(opts ...Option) (*Engine, error) {
	cfg := engineConfig{
		arenaBytes:          DefaultArenaBytes,
		maxRuns:             DefaultMaxRuns,
		numSprigs:           0,
		tombstoneTTLSec:     DefaultTombstoneTTLSec,
		walStripes:          1,
		lz4WAL:              true,
		flushAgeSec:         uint32(DefaultFlushAge / time.Second),
		highWaterMark:       DefaultHighWaterMark,
		walCheckpointBudget: DefaultWALCheckpointBudget,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.runIndexBudget != nil && !cfg.maxRunsSet {
		cfg.maxRuns = 0
	}
	if cfg.keyTTL <= 0 || cfg.keyTTL.Milliseconds() <= 0 {
		return nil, fmt.Errorf("engine: KeyTTL must be > 0 (got %v): %w", cfg.keyTTL, record.ErrInvalidArg)
	}
	if cfg.clock == nil {
		cfg.clock = sys.NewRealClock()
	}

	// Resolve Cold and WAL FileStores.
	coldFS := cfg.coldFS
	usedDataDir := false
	var sharedDataFS sys.FileStore
	if coldFS == nil && cfg.dataDir != "" {
		var err error
		sharedDataFS, err = sys.NewOSFileStore(cfg.dataDir)
		if err != nil {
			return nil, fmt.Errorf("engine: open data dir %q: %w", cfg.dataDir, err)
		}
		coldFS = sharedDataFS
		usedDataDir = true
	}

	walFS := cfg.walFS
	if walFS == nil {
		if cfg.walDir != "" {
			var err error
			walFS, err = sys.NewOSFileStore(cfg.walDir)
			if err != nil {
				return nil, fmt.Errorf("engine: open wal dir %q: %w", cfg.walDir, err)
			}
		} else if sharedDataFS != nil {
			walFS = sharedDataFS
		} else if cfg.dataDir != "" {
			var err error
			walFS, err = sys.NewOSFileStore(cfg.dataDir)
			if err != nil {
				return nil, fmt.Errorf("engine: open wal dir %q: %w", cfg.dataDir, err)
			}
		}
	}

	var (
		coldStore  *cold.Store
		defragKick chan struct{}
		engRef     atomic.Pointer[Engine]
	)
	if coldFS != nil {
		cOpts := make([]cold.Option, 0, 6+len(cfg.coldOpts))
		if cfg.maintInterval > 0 {
			defragKick = make(chan struct{}, 1)
			cOpts = append(cOpts, cold.WithDefragKick(defragKick))
		}
		// A cold tombstone persisted before its WAL record is durable (and
		// committed when replication is active) could delete a run whose
		// Delete was lost on crash or primary deposition. Lock-free read of
		// Runtime watermarks avoids any Band 1/2 lock inversion from cold I/O.
		cOpts = append(cOpts, cold.WithClock(cfg.clock), cold.WithLogger(cfg.logger), cold.WithDurableLSN(func() uint64 {
			if eng := engRef.Load(); eng != nil {
				return eng.coldTombstoneDurableLSN()
			}
			return 0
		}), cold.OnTombstonesFlushed(func(flushed []cold.TombstoneEntry) {
			if eng := engRef.Load(); eng != nil {
				if maxTombLSN := eng.clearFlushedColdDeletes(flushed); maxTombLSN > 0 {
					advanceAtomicMax(&eng.coldMaxFlushedLSN, maxTombLSN)
				}
				eng.kickDefrag()
			}
		}))
		_, isOSFS := coldFS.(*sys.OSFileStore)
		_, isRealClock := cfg.clock.(*sys.RealClock)
		if !cfg.defragMaxBytesPerSecSet && (usedDataDir || isOSFS || isRealClock) {
			cOpts = append(cOpts, cold.WithDefragMaxBytesPerSec(defaultDataDirDefragMaxBytesPerSec))
		}
		cOpts = append(cOpts, cfg.coldOpts...)
		if cfg.defragMaxBytesPerSecSet {
			cOpts = append(cOpts, cold.WithDefragMaxBytesPerSec(cfg.defragMaxBytesPerSec))
		}
		var err error
		coldStore, err = cold.Open(coldFS, cOpts...)
		if err != nil {
			return nil, fmt.Errorf("engine: open cold store: %w", err)
		}
	}

	var (
		standaloneWALFS   sys.FileStore
		standaloneWALOpts []wal.Option
	)
	if cfg.walCoord == nil && walFS != nil {
		standaloneWALFS = walFS
		standaloneWALOpts = make([]wal.Option, 0, 7+len(cfg.walOpts))
		standaloneWALOpts = append(standaloneWALOpts, wal.WithClock(cfg.clock), wal.WithLogger(cfg.logger), wal.WithLZ4(cfg.lz4WAL), wal.WithWALDelay(cfg.walDelay))
		standaloneWALOpts = append(standaloneWALOpts, cfg.walOpts...)
		if cfg.lz4WALSet {
			standaloneWALOpts = append(standaloneWALOpts, wal.WithLZ4(cfg.lz4WAL))
		}
		if cfg.walDelaySet {
			standaloneWALOpts = append(standaloneWALOpts, wal.WithWALDelay(cfg.walDelay))
		}
		if cfg.walStripesSet {
			standaloneWALOpts = append(standaloneWALOpts, wal.WithStripes(cfg.walStripes))
		}
	}

	alloc, err := NewSlabAllocatorWithConfig(SlabConfig{
		ArenaBytes:       cfg.arenaBytes,
		PoisonOnFree:     cfg.poisonOnFree,
		MaxOverflowBytes: cfg.maxOverflowBytes,
	})
	if err != nil {
		if coldStore != nil {
			_ = coldStore.Close()
		}
		return nil, err
	}

	keepFS := cfg.keepFS
	if keepFS == nil {
		keepFS = coldFS
	}

	closeCtx, closeCancel := context.WithCancel(context.Background())
	e := &Engine{
		clock:                     cfg.clock,
		logger:                    cfg.logger,
		initCfg:                   cfg,
		alloc:                     alloc,
		closeCtx:                  closeCtx,
		closeCancel:               closeCancel,
		reclaimHook:               cfg.reclaimHook,
		reclaimHookWithLSN:        cfg.reclaimHookWithLSN,
		repHook:                   cfg.repHook,
		mutObserver:               cfg.mutObserver,
		readCommitWaiter:          cfg.readCommitWaiter,
		shardID:                   cfg.shardID,
		walFS:                     walFS,
		coldFS:                    coldFS,
		keepFS:                    keepFS,
		cold:                      coldStore,
		defragKick:                defragKick,
		keyTTL:                    cfg.keyTTL,
		flushAgeSec:               cfg.flushAgeSec,
		highWaterMark:             cfg.highWaterMark,
		walCheckpointBudgetCustom: cfg.walCheckpointBudgetSet,
		onWALCheckpointAdvance:    cfg.onWALCheckpointAdvance,
		maintInterval:             cfg.maintInterval,
		maintErrHandler:           cfg.maintErrHandler,
		keepReplayBytes:           cfg.keepReplayBytes,
		userCanReclaimTomb:        cfg.canReclaimTombstone,
		unpersistedColdDeletes:    make(map[ulid.ULID][]unpersistedColdDelete),
	}
	e.flushCond = sync.NewCond(&e.flushMu)
	e.applyBatchCond = sync.NewCond(&e.applyBatchMu)
	e.coldDelCond = sync.NewCond(&e.coldDelMu)
	e.snapshotPauseCond = sync.NewCond(&e.snapshotPauseMu)
	e.walCheckpointBudget.Store(cfg.walCheckpointBudget)
	e.walDelayNS.Store(int64(cfg.walDelay))
	e.lastPressureKickNS.Store(-1)
	e.lastWALBudgetKickNS.Store(-1)
	if cfg.highWaterMark > 0 {
		e.pressureThresholdBytes.Store(int64(float64(alloc.MaxActiveBytes()) * cfg.highWaterMark))
	}
	if cfg.maintInterval > 0 {
		e.pressureKickCooldown = min(defaultPressureMaintKickCooldown, max(cfg.maintInterval/4, time.Millisecond))
		e.walBudgetKickCooldown = min(defaultWALBudgetKickCooldown, max(cfg.maintInterval/4, time.Millisecond))
	}
	commitWait := cfg.repHook != nil || cfg.mutObserver != nil || cfg.readCommitWaiter != nil
	e.commitWaitEnabled.Store(commitWait)
	// a MutationObserver does not replicate, so it does not turn on commit
	// tracking.
	commitTracking := cfg.commitTracking || cfg.repHook != nil || cfg.readCommitWaiter != nil

	adapter := newRunShardAdapter(e)
	e.adapter = adapter
	engRef.Store(e)

	e.inWALRecovery.Store(true)
	rt, err := shard.OpenRuntime(context.Background(), shard.RuntimeConfig{
		ShardID:                       cfg.shardID,
		RecordType:                    wal.RecRunOp,
		VisibilityMode:                shard.VisibilityPrimaryPreCommit,
		AllowPrimaryApplyBeforeCommit: true,
		ApplyNeedsPersistedCommit:     false,
		Engine:                        adapter.asShardEngine(),
		WALCoord:                      cfg.walCoord,
		WALFS:                         standaloneWALFS,
		WALOpts:                       standaloneWALOpts,
		OnWALOpened: func(w *wal.WAL) error {
			adapter.hasWALInit = w != nil
			if w != nil {
				st, _ := w.ShardState(cfg.shardID)
				dur := st.DurableLSN
				if !w.PerShardLSN() {
					dur = w.DurableLSN()
				}
				adapter.walDurInit = dur
				adapter.walMinInit = w.ShardMinRetainedLSN(cfg.shardID)
				adapter.walCkptInit = w.Checkpoint(cfg.shardID)
				if resetAnc, hasReset := w.ShardResetAnchor(cfg.shardID); hasReset {
					adapter.walResetInit = resetAnc.LSN
				}
			}
			// A shard with WAL or cold state on disk reopens above the budget
			// instead of failing startup with ErrIndexFull; a brand-new shard
			// must fit the budget.
			cfg.allowInitialOverdraft = hasPersistedShardState(cfg.shardID, w, coldFS)
			idx, idxErr := newRunIndexForConfig(cfg)
			if idxErr != nil {
				return idxErr
			}
			// Pre-reserved bytes are one-shot for initial New() construction; clear
			// them before saving initCfg so any later resetInMemoryStateAllLocked does
			// not re-adopt already-transferred bytes.
			cfg.preReservedRunIndexBytes = 0
			cfg.disarmPreReservedRunIndex = nil
			e.initCfg = cfg
			if cfg.runIndexBudget != nil && idx.initOverdraftBytes > 0 {
				cfg.runIndexBudget.warnReplayOverdraft(cfg.logger, cfg.clock.MonoNow(), "initial_reopen", cfg.shardID, idx.initDeltaBytes, idx.initOverdraftBytes)
			}
			if cfg.preFault {
				idx.PreFault()
			}
			if coldStore != nil || w != nil {
				idx.CanReclaimTombstone = e.canReclaimTombstone
			} else {
				idx.CanReclaimTombstone = cfg.canReclaimTombstone
			}
			e.index = idx
			return nil
		},
		OnRuntimeCreated: func(r *shard.Runtime) {
			e.rt = r
		},
		Clock:                cfg.clock,
		Logger:               cfg.logger,
		DirtySet:             cfg.dirtySet,
		AllowZeroInitialTerm: true,
		StartFenced:          cfg.startFenced,
		CommitTracking:       commitTracking,
		LocalCommitPolicy:    shard.LocalCommitDeferred,
		DiskFull:             cfg.diskFullFlag,
		MaxWALPendingBytes:   cfg.maxWALPendingBytes,
	})
	e.inWALRecovery.Store(false)
	if err != nil {
		e.rt = nil
		if e.index != nil {
			_ = e.index.Close()
		}
		_ = alloc.Close()
		if coldStore != nil {
			_ = coldStore.Close()
		}
		return nil, fmt.Errorf("engine: open shard runtime: %w", err)
	}
	e.rt = rt
	e.syncRuntimeHooks()

	// Retain only cold-flushed dedup LSNs above the shard's current durable WAL
	// tip for post-snapshot catchup replay, discarding historical replay entries.
	e.retainCatchupColdDedup(e.rt.DurableLSN(), e.catchupColdFlushedLSN)

	// Reclaim transient replay bloat once recovery finishes if the shared
	// RunIndexBudget is under soft pressure or in overdraft.
	if (coldStore != nil || e.rt.HasWAL()) && e.index != nil && e.index.budget != nil && e.index.budget.SoftPressure() {
		nowSec := e.nowSec()
		for {
			shrunk, _ := e.index.ShrinkIdleSprigsAt(nowSec)
			if shrunk == 0 {
				break
			}
		}
	}

	runMaint := e.maintInterval > 0 && (coldStore != nil || e.rt.HasWAL())
	if coldStore != nil || runMaint {
		e.maintStop = make(chan struct{})
	}
	if coldStore != nil {
		e.tombKick = make(chan struct{}, 1)
		e.tombPassDone = make(chan struct{})
		e.maintWG.Add(1)
		go e.tombFlushLoop()
	}
	if runMaint {
		e.maintKick = make(chan struct{}, 1)
		e.walBudgetKick = make(chan struct{}, 1)
		e.maintWG.Add(1)
		go e.maintenanceLoop()
	}

	return e, nil
}

// stopMaintenance stops the maintenance loop and the cold tombstone flusher
// and waits for them.  Close and AbandonAfterCrash call it before LockAll,
// because a flusher pass locks lifecycleMu.
func (e *Engine) stopMaintenance() {
	if e.maintStop == nil {
		return
	}
	e.maintStopOnce.Do(func() {
		close(e.maintStop)
	})
	e.maintWG.Wait()
}

// persistencePaused reports whether cold/aux persistence, background
// maintenance, and WAL reclamation must remain paused because a snapshot
// install is in progress or local cold/aux state requires catchup.
func (e *Engine) persistencePaused() bool {
	return e.rt != nil && (e.rt.Installing() || e.rt.NeedsCatchup())
}

// coldLocRetryErr returns nil when an operation that got
// cold.ErrInvalidColdLoc can look up the run again and find a new location.
// a wipe for a snapshot install deletes the cold block files and the index
// keeps their locations until an install completes.  a retry then loops
// forever under lifecycleMu and the next install cannot get LockAll.
func (e *Engine) coldLocRetryErr() error {
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if e.isWipingOrInstalling() || e.persistencePaused() {
		return ErrFenced
	}
	return nil
}

// Runtime returns the underlying shard.Runtime that owns WAL lifecycle,
// fencing, follower ListStaging, reclamation, and health latching.
func (e *Engine) Runtime() *shard.Runtime {
	return e.rt
}

// StagedBytes returns the total payload bytes currently staged in follower
// ListStaging awaiting commit or apply.
func (e *Engine) StagedBytes() int64 {
	if e.adapter == nil || e.adapter.staging == nil {
		return 0
	}
	return e.adapter.staging.Bytes()
}

// UnhealthyError returns the latched fatal storage error for this shard (or
// nil when healthy). A latched error stops primary writes, apply, checkpoint,
// and reclaim until a completed snapshot install clears it (shared-WAL halts
// never clear on install).
func (e *Engine) UnhealthyError() error {
	if e.rt == nil {
		return nil
	}
	return e.rt.UnhealthyError()
}

func (e *Engine) hasWAL() bool {
	return e.rt != nil && e.rt.HasWAL()
}

func (e *Engine) isFenced() bool {
	return e.rt != nil && e.rt.Fenced()
}

// walFlushFenced reports a fenced shard that must not flush runs for the WAL
// budget.  a fenced follower in catchup flushes, else its WAL floor does not
// move and the byte trigger forgets the shard.  a fenced former primary with
// applied records above the commit point does not, because a truncate can
// remove those records.
func (e *Engine) walFlushFenced() bool {
	return e.isFenced() && e.rt.AppliedLSN() > e.rt.CommittedLSN()
}

func (e *Engine) isWipingOrInstalling() bool {
	return e.rt != nil && (e.rt.Wiping() || e.rt.Installing())
}

func (e *Engine) isCommitTracking() bool {
	return e.rt != nil && e.rt.CommitTracking()
}

func (e *Engine) checkPrimaryWriteEntry(rc *replayCtx, checkAdmission bool) error {
	if rc != nil {
		return nil
	}
	if e.rt != nil {
		if e.rt.Fenced() || e.rt.ReplicaOnly() {
			return ErrFenced
		}
		if err := e.rt.UnhealthyError(); err != nil {
			return err
		}
		if checkAdmission {
			if err := e.rt.CheckWriteAdmission(); err != nil {
				return err
			}
		}
	}
	return nil
}

// SetMaxActiveArenaBytes dynamically updates the active slab cap for this
// shard's off-heap arena without remapping virtual address space and triggers
// background pressure maintenance when live usage exceeds the new limit.
func (e *Engine) SetMaxActiveArenaBytes(maxBytes int64) {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() || e.alloc == nil {
		return
	}
	e.maxActiveArenaBytes.Store(maxBytes)
	e.hasMaxActiveArenaBytes.Store(true)
	e.alloc.SetMaxActiveBytes(maxBytes)
	if e.highWaterMark > 0 {
		e.pressureThresholdBytes.Store(int64(float64(e.alloc.MaxActiveBytes()) * e.highWaterMark))
	}
	e.maybeKickPressureMaint()
}

// ArenaUsage reads the current cap and live bytes from the same allocator.
// a snapshot install replaces the allocator and invalidates the old counters.
func (e *Engine) ArenaUsage() (limit, allocated int64) {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() || e.isWipingOrInstalling() || e.alloc == nil {
		return 0, 0
	}
	return e.alloc.MaxActiveBytes(), e.alloc.AllocatedBytes()
}

// MaxActiveArenaBytes returns the current active slab arena cap in bytes
// (0 when the engine is closed).
func (e *Engine) MaxActiveArenaBytes() int64 {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() || e.alloc == nil {
		return 0
	}
	return e.alloc.MaxActiveBytes()
}

// ArenaOverLimitBytes returns the active slab bytes currently above the soft
// MaxActiveArenaBytes cap (0 when within cap or closed).
func (e *Engine) ArenaOverLimitBytes() int64 {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() || e.alloc == nil {
		return 0
	}
	return e.alloc.OverLimitBytes()
}

// SetMaxFollowerStagingBytes dynamically updates the byte cap enforced by
// follower ListStaging.Admit. Values <= 0 disable the byte cap (clamped to 0).
func (e *Engine) SetMaxFollowerStagingBytes(maxBytes int64) {
	if e == nil || e.adapter == nil || e.adapter.staging == nil {
		return
	}
	e.adapter.staging.SetMaxBytes(maxBytes)
}

// MaxFollowerStagingBytes returns the current follower ListStaging byte cap
// (0 = unbounded).
func (e *Engine) MaxFollowerStagingBytes() int64 {
	if e == nil || e.adapter == nil || e.adapter.staging == nil {
		return 0
	}
	return e.adapter.staging.MaxBytes()
}

// applyRetryWait is the wait after an apply pass that made no progress.  an
// apply pause or a transient apply failure ends without a signal to the
// caller, so the caller checks again after this wait.
const applyRetryWait = time.Millisecond

// waitApplyRetry waits applyRetryWait or until ctx or engine shutdown ends.
// without it a caller that waits for apply spins on the CPU for the full apply
// pause.
func (e *Engine) waitApplyRetry(ctx context.Context) error {
	timer := time.NewTimer(applyRetryWait)
	defer timer.Stop()
	var closeDone <-chan struct{}
	if e != nil && e.closeCtx != nil {
		closeDone = e.closeCtx.Done()
	}
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-closeDone:
		return ErrEngineClosed
	}
}

// isClosing reports whether Close or AbandonAfterCrash has started or finished.
func (e *Engine) isClosing() bool {
	return e.closed.Load() || e.closing.Load()
}

// signalClosing marks the engine as shutting down and cancels closeCtx + cond
// waiters BEFORE stopMaintenance so background maintenance (e.g. FlushTombstones
// -> DrainApply) aborts immediately instead of blocking Engine.Close.
func (e *Engine) signalClosing() {
	e.closing.Store(true)
	if e.closeCancel != nil {
		e.closeCancel()
	}
	e.notifySnapshotPauseChanged()
	e.notifyFlushDone()
	e.notifyColdDeleteDone()
	e.notifyApplyBatchDone()
}

// waitStagedTailLSNApplied blocks until target (if still unapplied in
// ListStaging on a primary) commits and finishes applying to DRAM.  resetGen
// is the shard.Runtime ResetGen read before target was chosen.  a truncate or
// reset after that read returns ErrFenced, because target can then name a
// record that only a later write commits.
// the caller must not own lifecycleMu or any sprig lock.
func (e *Engine) waitStagedTailLSNApplied(ctx context.Context, target, resetGen uint64) error {
	idle := false
	for e.adapter != nil && e.rt != nil && !e.rt.ReplicaOnly() &&
		e.adapter.staging.Bytes() > 0 {
		entries := e.adapter.staging.PendingEntries()
		if len(entries) == 0 || entries[0].LSN > target {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.isClosing() {
			return ErrEngineClosed
		}
		if e.isWipingOrInstalling() {
			return ErrFenced
		}
		if e.isCommitTracking() && e.isFenced() {
			return ErrFenced
		}
		if err := e.rt.UnhealthyError(); err != nil {
			return err
		}
		if e.rt.ResetGen() != resetGen {
			return ErrFenced
		}
		if idle {
			if err := e.waitApplyRetry(ctx); err != nil {
				return err
			}
			idle = false
			continue
		}
		if target > e.rt.CommittedLSN() {
			if err := e.waitSlotLSNCommitted(ctx, target, resetGen); err != nil {
				return err
			}
		}
		stepTarget := min(target, e.rt.CommittedLSN())
		progressed := false
		if stepTarget >= entries[0].LSN {
			var err error
			if progressed, _, err = e.rt.StepApplyUpToWithGen(ctx, stepTarget, resetGen); err != nil {
				return mapRunShardErr(err)
			}
		}
		if e.rt.ResetGen() != resetGen {
			return ErrFenced
		}
		if e.rt.StagedLSN() < target {
			// Tail was truncated below target while waiting.
			return nil
		}
		if e.rt.AppliedLSN() >= target {
			idle = false
			continue
		}
		idle = !progressed
	}
	return nil
}

// stagedTailLSNForRun returns the highest unapplied staged WAL LSN touching
// runID on a primary (e.g. post-restart or post-promotion tail held in
// ListStaging), or 0 if no pending staged record references runID.
func (e *Engine) stagedTailLSNForRun(runID ulid.ULID) uint64 {
	if e.adapter == nil || e.rt == nil || e.rt.ReplicaOnly() {
		return 0
	}
	if e.adapter.staging.Bytes() == 0 {
		return 0
	}
	var maxLSN uint64
	for _, entry := range e.adapter.staging.PendingEntries() {
		d, err := decodeWALRecord(wal.Record{
			Type:    wal.RecRunOp,
			ShardID: e.shardID,
			LSN:     entry.LSN,
			Payload: entry.Payload,
		})
		if err != nil {
			if entry.LSN > maxLSN {
				maxLSN = entry.LSN
			}
			continue
		}
		if d.hasRun && d.runID == runID && entry.LSN > maxLSN {
			maxLSN = entry.LSN
		}
	}
	return maxLSN
}

// waitStagedTailApplied blocks until any unapplied records sitting in
// ListStaging (from startup recovery or pre-promotion follower replication)
// commit and finish applying to DRAM.
// Fast-paths in O(1) when no staged tail remains.
// the caller must not own lifecycleMu or any sprig lock.
func (e *Engine) waitStagedTailApplied(ctx context.Context) error {
	idle := false
	for e.adapter != nil && e.rt != nil && !e.rt.ReplicaOnly() &&
		e.adapter.staging.Bytes() > 0 {
		resetGen := e.rt.ResetGen()
		entries := e.adapter.staging.PendingEntries()
		if len(entries) == 0 {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if e.isClosing() {
			return ErrEngineClosed
		}
		if e.isWipingOrInstalling() {
			return ErrFenced
		}
		if e.isCommitTracking() && e.isFenced() {
			return ErrFenced
		}
		if err := e.rt.UnhealthyError(); err != nil {
			return err
		}
		if e.rt.ResetGen() != resetGen {
			return ErrFenced
		}
		if idle {
			if err := e.waitApplyRetry(ctx); err != nil {
				return err
			}
			idle = false
			continue
		}
		target := entries[len(entries)-1].LSN
		if fn := e.beforeWaitStagedTailCommitForTest.Load(); fn != nil && *fn != nil {
			(*fn)()
		}
		if target > e.rt.CommittedLSN() {
			if err := e.waitSlotLSNCommitted(ctx, target, resetGen); err != nil {
				return err
			}
		}
		stepTarget := min(target, e.rt.CommittedLSN())
		progressed := false
		if stepTarget >= entries[0].LSN {
			var err error
			if progressed, _, err = e.rt.StepApplyUpToWithGen(ctx, stepTarget, resetGen); err != nil {
				return mapRunShardErr(err)
			}
		}
		if e.rt.ResetGen() != resetGen {
			return ErrFenced
		}
		if e.rt.AppliedLSN() >= target {
			idle = false
			continue
		}
		idle = !progressed
	}
	return nil
}

// checkPrimaryWriteReady validates write permission/health and drains any
// staged post-restart or post-promotion WAL tail before mutating DRAM.
// the caller read-locks e.lifecycleMu at hint (when rc == nil || !rc.lifecycleLocked).
func (e *Engine) checkPrimaryWriteReady(ctx context.Context, rc *replayCtx, hint uint32, checkAdmission bool) error {
	if err := e.checkPrimaryWriteEntry(rc, checkAdmission); err != nil {
		return err
	}
	if rc != nil || e.adapter == nil || e.rt == nil || e.adapter.staging.Bytes() == 0 {
		return nil
	}
	e.lifecycleMu.RUnlock(hint)
	err := e.waitStagedTailApplied(ctx)
	e.lifecycleMu.RLock(hint)
	if err != nil {
		return err
	}
	if e.closed.Load() {
		return ErrEngineClosed
	}
	return e.checkPrimaryWriteEntry(rc, checkAdmission)
}

func (e *Engine) checkReadEntry() error {
	if e.closed.Load() {
		return ErrEngineClosed
	}
	// after a wipe the index can name cold block files that the wipe
	// removed.  reads fail until an install loads new block files.
	if e.isWipingOrInstalling() || (e.cold != nil && e.cold.Wiped()) {
		return ErrFenced
	}
	return nil
}

func (e *Engine) signalColdClosing() {
	e.coldCloseMu.Lock()
	c := e.cold
	e.coldCloseMu.Unlock()
	if c != nil {
		c.SignalClosing()
	}
}

const (
	MaintStageFlushPressure   = "flush_pressure"
	MaintStageFlushAged       = "flush_aged"
	MaintStageFlushWALBudget  = "flush_wal_budget"
	MaintStageFlushTombstones = "flush_tombstones"
	MaintStageSealIdle        = "seal_idle"
	MaintStageReclaimWAL      = "reclaim_wal"
	MaintStageDefrag          = "defrag"
)

// MaintenanceError tags a background maintenance error with the stage that
// produced it. It implements error and Unwrap so callers using errors.Is or
// errors.As match both *MaintenanceError (to inspect Stage) and the wrapped Err.
type MaintenanceError struct {
	Stage string
	Err   error
}

func (e *MaintenanceError) Error() string {
	if e == nil {
		return ""
	}
	if e.Stage == "" {
		if e.Err == nil {
			return ""
		}
		return e.Err.Error()
	}
	return fmt.Sprintf("maintenance stage %s: %v", e.Stage, e.Err)
}

func (e *MaintenanceError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Stats reports engine-level maintenance and cold-tier error diagnostics.
type Stats struct {
	MaintErrors        uint64
	MaintErrorsByStage map[string]uint64
	LastMaintErr       string
	LastMaintStage     string
	LastMaintErrAt     int64
	ColdHalted         bool
	ColdHaltErr        string
	ColdReadErrors     uint64
	ColdWriteErrors    uint64
	ColdDefragErrors   uint64
}

// Stats returns a point-in-time snapshot of engine maintenance errors and
// cold-tier health counters.
func (e *Engine) Stats() Stats {
	st, _ := e.StatsWithCold()
	return st
}

// StatsWithCold reads the cold block table once so both reports use the same counters.
func (e *Engine) StatsWithCold() (Stats, cold.StoreStats) {
	var st Stats
	e.maintErrMu.Lock()
	st.MaintErrors = e.maintErrors
	if len(e.maintErrorsByStage) > 0 {
		st.MaintErrorsByStage = make(map[string]uint64, len(e.maintErrorsByStage))
		for k, v := range e.maintErrorsByStage {
			st.MaintErrorsByStage[k] = v
		}
	}
	st.LastMaintErr = e.lastMaintErr
	st.LastMaintStage = e.lastMaintStage
	st.LastMaintErrAt = e.lastMaintErrAt
	e.maintErrMu.Unlock()

	cs := e.ColdStats()
	st.ColdHalted = cs.Halted
	st.ColdHaltErr = cs.HaltErr
	st.ColdReadErrors = cs.ReadErrors
	st.ColdWriteErrors = cs.WriteErrors
	st.ColdDefragErrors = cs.DefragErrors
	return st, cs
}

func (e *Engine) reportMaintErr(stage string, err error) {
	if err == nil {
		return
	}
	if errors.Is(err, ErrEngineClosed) || errors.Is(err, ErrFenced) || errors.Is(err, cold.ErrNoEligibleBlock) || errors.Is(err, cold.ErrStoreClosed) {
		return
	}
	e.recordEngineOpError(err)
	nowMS := e.clock.NowMS()
	e.maintErrMu.Lock()
	e.maintErrors++
	if e.maintErrorsByStage == nil {
		e.maintErrorsByStage = make(map[string]uint64, 7)
	}
	e.maintErrorsByStage[stage]++
	e.lastMaintErr = err.Error()
	e.lastMaintStage = stage
	e.lastMaintErrAt = nowMS
	e.maintErrMu.Unlock()

	if e.maintErrHandler != nil {
		e.maintErrHandler(&MaintenanceError{Stage: stage, Err: err})
	}
}

func (e *Engine) maybeKickPressureMaint() {
	if e.maintKick == nil || e.cold == nil {
		return
	}
	threshold := e.pressureThresholdBytes.Load()
	overBytes := threshold > 0 && e.alloc.AllocatedBytes() > threshold
	overSlabs := e.alloc.activeSlabs() > e.alloc.maxActiveSlabs.Load()
	if !overBytes && !overSlabs && !e.alloc.HasExhaustedClass() {
		return
	}
	if e.isFenced() || e.persistencePaused() || e.isClosing() {
		return
	}
	now := int64(e.clock.MonoNow())
	cooldown := int64(e.pressureKickCooldown)
	for {
		last := e.lastPressureKickNS.Load()
		if last >= 0 && now-last < cooldown {
			return
		}
		if e.lastPressureKickNS.CompareAndSwap(last, now) {
			break
		}
	}
	select {
	case e.maintKick <- struct{}{}:
	default:
	}
}

// SetWALCheckpointBudget dynamically updates the WAL byte budget above which
// FlushForWALBudget flushes hot/delta runs pinning old WAL segments. Zero (or
// negative) disables WAL-budget flushing.
func (e *Engine) SetWALCheckpointBudget(bytes int64) {
	if bytes < 0 {
		bytes = 0
	}
	e.walCheckpointBudget.Store(bytes)
}

// WALCheckpointBudget returns the current WAL byte budget used by
// FlushForWALBudget.
func (e *Engine) WALCheckpointBudget() int64 {
	return e.walCheckpointBudget.Load()
}

// HasCustomWALCheckpointBudget reports whether WithWALCheckpointBudget was
// explicitly configured at engine creation time.
func (e *Engine) HasCustomWALCheckpointBudget() bool {
	return e.walCheckpointBudgetCustom
}

// KickWALBudgetFlush wakes the background maintenance worker to run an
// incremental WAL-budget flush and checkpoint pass without waiting for the
// periodic maintenance interval. Rate-limited and non-blocking.
func (e *Engine) KickWALBudgetFlush() {
	if e.walBudgetKick == nil || e.cold == nil || !e.hasWAL() {
		return
	}
	if e.walFlushFenced() || e.persistencePaused() || e.isClosing() || e.UnhealthyError() != nil {
		return
	}
	now := int64(e.clock.MonoNow())
	cooldown := int64(e.walBudgetKickCooldown)
	for {
		last := e.lastWALBudgetKickNS.Load()
		if last >= 0 && now-last < cooldown {
			return
		}
		if e.lastWALBudgetKickNS.CompareAndSwap(last, now) {
			break
		}
	}
	select {
	case e.walBudgetKick <- struct{}{}:
	default:
	}
}

func (e *Engine) maintenanceLoop() {
	defer e.maintWG.Done()
	tickCh := make(chan struct{}, 1)
	var defrag defragWorker
	var census liveRunScan
	defragCh := e.defragKick
	resume := make(chan struct{}, 1)
	var delay sys.Timer
	defer func() {
		if delay != nil {
			delay.Stop()
		}
	}()
	for {
		timer := e.clock.AfterFunc(e.maintInterval, func() {
			select {
			case tickCh <- struct{}{}:
			default:
			}
		})
		for {
			// Prioritize full periodic ticks over repeated async kicks so
			// FlushTombstones, DefragStep, and slab release are never starved.
			select {
			case <-e.maintStop:
				timer.Stop()
				return
			case <-tickCh:
				goto runFull
			default:
			}
			select {
			case <-e.maintStop:
				timer.Stop()
				return
			case <-tickCh:
				goto runFull
			case <-resume:
				defragCh = e.defragKick
			case <-defragCh:
				// keep one hint in the channel during the pause so the
				// worker can flush the WAL and hot slabs without delay.
				wait := defrag.run(e)
				defragCh = nil
				if delay == nil {
					delay = e.clock.AfterFunc(wait, func() { resume <- struct{}{} })
				} else {
					delay.Reset(wait)
				}
			case <-e.maintKick:
				if e.closed.Load() {
					timer.Stop()
					return
				}
				if e.cold != nil && !e.isFenced() && !e.persistencePaused() {
					_, err := e.FlushForPressure()
					e.reportMaintErr(MaintStageFlushPressure, err)
				}
			case <-e.walBudgetKick:
				if e.closed.Load() {
					timer.Stop()
					return
				}
				if e.cold != nil && e.hasWAL() && !e.walFlushFenced() && !e.persistencePaused() && e.UnhealthyError() == nil {
					prevCkpt := e.rt.CheckpointLSN()
					flushed, err := e.flushForWALBudget(walBudgetTickTimeBudget, true)
					e.reportMaintErr(MaintStageFlushWALBudget, err)
					// In shared-WAL mode (walCoord != nil), flushForWALBudget
					// already published updated checkpoints and notified the
					// coordinator; only standalone engines owning their WAL
					// need a trailing ReclaimWAL to unlink sealed segments.
					if err == nil && e.initCfg.walCoord == nil && (flushed > 0 || e.rt.CheckpointLSN() > prevCkpt) &&
						!e.isClosing() && !e.walFlushFenced() && !e.persistencePaused() && e.UnhealthyError() == nil {
						_, rErr := e.ReclaimWAL(e.keepReplayBytes)
						e.reportMaintErr(MaintStageReclaimWAL, rErr)
					}
				}
			}
		}
	runFull:
		if e.closed.Load() {
			return
		}
		e.runMaintenanceOnce()
		census.step(e)
	}
}

func (e *Engine) releaseIdleSlabs() {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() || e.alloc == nil {
		return
	}
	st := e.alloc.Stats()
	maxSlabs := int(e.alloc.maxActiveSlabs.Load())
	keepFree := max(st.TotalSlabs/4, 4)
	if maxSlabs < st.TotalSlabs {
		keepFree = max(maxSlabs/4, 1)
	}
	e.alloc.ReleaseIdleSlabs(keepFree)
}

func (e *Engine) runMaintenanceOnce() {
	maintStopped := func() bool {
		if e.isClosing() || e.persistencePaused() {
			return true
		}
		if e.maintStop == nil {
			return false
		}
		select {
		case <-e.maintStop:
			return true
		default:
			return false
		}
	}
	stopped := func() bool {
		return maintStopped() || e.isFenced()
	}
	if e.NeedsCatchup() {
		if e.rt != nil && e.rt.HasWAL() {
			_ = e.rt.ReclaimWAL(e.closeCtx)
		}
		if !e.isClosing() {
			e.releaseIdleSlabs()
			_, _ = e.ShrinkIdleSprigs()
		}
		return
	}
	if maintStopped() {
		return
	}
	if e.isFenced() {
		// Periodic maintenance skips aged/pressure cold flushes, tombstones,
		// defrag, and WAL reclaim while fenced (WAL-budget kicks still flush
		// committed runs when applied <= committed), but still advises excess
		// free hot slabs back to the OS and shrinks idle index sprigs so idle
		// follower shards release unused RSS cleanly.
		e.releaseIdleSlabs()
		_, _ = e.ShrinkIdleSprigs()
		return
	}
	if e.UnhealthyError() != nil {
		return
	}
	if e.cold != nil {
		if stopped() {
			return
		}
		_, err := e.FlushForPressure()
		e.reportMaintErr(MaintStageFlushPressure, err)
		if stopped() {
			return
		}
		_, err = e.FlushAgedRuns()
		e.reportMaintErr(MaintStageFlushAged, err)
		if stopped() {
			return
		}
		_, err = e.flushForWALBudget(walBudgetTickTimeBudget, true)
		e.reportMaintErr(MaintStageFlushWALBudget, err)
	}
	if e.cold != nil {
		if stopped() {
			return
		}
		e.reportMaintErr(MaintStageFlushTombstones, e.FlushTombstones())
		if stopped() {
			return
		}
		e.reportMaintErr(MaintStageFlushTombstones, e.recycleFreedColdBlocks())
		if stopped() {
			return
		}
		e.reportMaintErr(MaintStageSealIdle, e.maybeSealIdleColdBlock())
	}
	if e.hasWAL() && !e.isFenced() {
		if stopped() {
			return
		}
		if budget := e.walCheckpointBudget.Load(); budget > 0 {
			wst := e.WALStats()
			if e.walRetainedBytes(wst) > budget && wst.SealedSegments == 0 {
				if !e.closed.Load() && !e.isFenced() && !e.persistencePaused() && e.hasWAL() {
					e.reportMaintErr(MaintStageReclaimWAL, e.rt.WALSealActiveSegment())
				}
			}
		}
		if stopped() || e.isFenced() {
			return
		}
		_, err := e.ReclaimWAL(e.keepReplayBytes)
		e.reportMaintErr(MaintStageReclaimWAL, err)
	}
	if e.cold != nil && !stopped() {
		if e.defragKick != nil {
			// a snapshot can release pins without a write to the cold store.
			e.kickDefrag()
		} else {
			var defrag defragWorker
			defrag.run(e)
		}
	}
	if !maintStopped() {
		e.releaseIdleSlabs()
		_, _ = e.ShrinkIdleSprigs()
	}
}

// Close flushes/closes the WAL, cold store, and off-heap mmap arenas after
// stopping background maintenance and draining in-flight operations through
// shard.Runtime. Stopping maintenance before rt.Close prevents any Band 1 vs
// RunLifecycle deadlock with maintenanceLoop calling ReclaimWAL.
func (e *Engine) Close() error {
	e.signalClosing()
	e.signalColdClosing()
	e.stopMaintenance()
	e.notifySnapshotPauseChanged()
	if e.rt != nil {
		return mapRunShardErr(e.rt.Close())
	}
	return e.adapter.Close()
}

// AbandonAfterCrash simulates abrupt process death (power loss / SIGKILL)
// without flushing, syncing, or writing anything to the WAL or cold FileStores.
// It marks the Engine closed and releases its off-heap anonymous mmap regions
// so crash-recovery tests do not leak virtual memory mappings while preserving
// true post-crash disk state.
func (e *Engine) AbandonAfterCrash() {
	e.signalClosing()
	e.signalColdClosing()
	e.stopMaintenance()
	e.notifySnapshotPauseChanged()
	if e.rt != nil {
		e.rt.AbandonWALAfterCrash()
	}
	e.lifecycleMu.LockAll()
	defer e.lifecycleMu.UnlockAll()

	if e.closed.Swap(true) {
		return
	}
	e.notifySnapshotPauseChanged()
	e.coldCloseMu.Lock()
	coldStore := e.cold
	e.cold = nil
	e.coldCloseMu.Unlock()
	if coldStore != nil {
		coldStore.AbandonAfterCrash()
	}
	if e.index != nil {
		_ = e.index.Close()
	}
	if e.alloc != nil {
		_ = e.alloc.Close()
	}
}

// ResourceStats implements sys.ConservationReporter for exact leak detection.
func (e *Engine) ResourceStats() sys.ResourceStats {
	if e.closed.Load() || e.isWipingOrInstalling() {
		return sys.ResourceStats{}
	}
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() || e.isWipingOrInstalling() {
		return sys.ResourceStats{}
	}
	st := sys.ResourceStats{
		LiveRuns:           e.index.LiveRuns(),
		AllocatedHotChunks: e.alloc.AllocatedChunks(),
	}
	if e.cold != nil {
		cst := e.cold.Stats()
		st.AllocatedColdBlocks = cst.AllocatedColdBlocks
		st.AllocatedJumboBlocks = cst.AllocatedJumboBlocks
	}
	if e.hasWAL() {
		st.PinnedWALSegments = int64(e.rt.WALPinnedSegments())
	}
	return st
}

// SlabStats returns detailed slab arena statistics.
func (e *Engine) SlabStats() SlabStats {
	if e.closed.Load() || e.isWipingOrInstalling() {
		return SlabStats{}
	}
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() || e.isWipingOrInstalling() {
		return SlabStats{}
	}
	return e.alloc.Stats()
}

// IndexStats returns a lock-free operational snapshot of the off-heap RunIndex.
func (e *Engine) IndexStats() RunIndexStats {
	if e.closed.Load() || e.isWipingOrInstalling() {
		return RunIndexStats{}
	}
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() || e.isWipingOrInstalling() || e.index == nil {
		return RunIndexStats{}
	}
	return e.index.Stats()
}

// RunIndexBudget returns the shared node-wide RunIndexBudget attached to this
// Engine's RunIndex, or nil if standalone/unbudgeted.
func (e *Engine) RunIndexBudget() *RunIndexBudget {
	if e == nil || e.index == nil {
		return nil
	}
	return e.index.Budget()
}

// ShrinkIdleSprigs compacts and halves idle RunIndex sprigs whose occupancy
// (live + tombstones) has dropped strictly below 25% of current capacity (down
// to each sprig's initial floor), releasing freed off-heap mmap bytes back to
// the OS and any shared RunIndexBudget.
func (e *Engine) ShrinkIdleSprigs() (shrunkSprigs int, freedBytes int64) {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() || e.index == nil {
		return 0, 0
	}
	nowSec := uint32(max(e.clock.Now().Unix(), 0))
	return e.index.ShrinkIdleSprigsAt(nowSec)
}

func (e *Engine) walRetainedBytes(wst wal.Stats) int64 {
	if !e.hasWAL() {
		return 0
	}
	return wst.CurrentDiskBytes
}

// RunAgeAtDeleteHistogram returns the 8-bucket run lifetime distribution at
// Delete time for canary FlushAge tuning:
// [0]<=1s, [1]<=10s, [2]<=60s, [3]<=5m, [4]<=15m, [5]<=1h, [6]<=24h, [7]>24h.
func (e *Engine) RunAgeAtDeleteHistogram() [8]uint64 {
	var out [8]uint64
	for s := range e.runAgeAtDelete {
		for b := range out {
			out[b] += e.runAgeAtDelete[s][b].Load()
		}
	}
	return out
}

func (e *Engine) recordRunAgeAtDelete(runID ulid.ULID, nowMS int64) {
	createdMS := int64(runID.Time())
	ageMS := nowMS - createdMS
	if ageMS < 0 {
		ageMS = 0
	}
	var bucket int
	switch {
	case ageMS <= 1_000:
		bucket = 0
	case ageMS <= 10_000:
		bucket = 1
	case ageMS <= 60_000:
		bucket = 2
	case ageMS <= 300_000:
		bucket = 3
	case ageMS <= 900_000:
		bucket = 4
	case ageMS <= 3_600_000:
		bucket = 5
	case ageMS <= 86_400_000:
		bucket = 6
	default:
		bucket = 7
	}
	e.runAgeAtDelete[telemetryStripeFor(runID)][bucket].Add(1)
}

// ReleaseIdleMemory drains allocator local caches and advises excess free
// 4 MB slabs beyond keepFreeSlabs back to the OS, returning the number of
// slabs newly advised.
func (e *Engine) ReleaseIdleMemory(keepFreeSlabs int) int {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return 0
	}
	return e.alloc.ReleaseIdleSlabs(keepFreeSlabs)
}

// IndexLookup returns a copy of the off-heap RunIndexEntry for runID (for
// inspection and testing).
func (e *Engine) IndexLookup(runID ulid.ULID) (RunIndexEntry, bool) {
	if e.closed.Load() || e.isWipingOrInstalling() {
		return RunIndexEntry{}, false
	}
	stripe := uint32(e.index.SprigFor(runID))
	e.lifecycleMu.RLock(stripe)
	defer e.lifecycleMu.RUnlock(stripe)
	if e.closed.Load() || e.isWipingOrInstalling() {
		return RunIndexEntry{}, false
	}
	return e.index.Lookup(runID)
}

// VisitStepChunks invokes fn for each raw off-heap step chunk belonging to id
// while using lifecycleMu.RLock and the run's sprig RLock.  For small runs
// whose framed steps reside inline inside HeadChunk, VisitStepChunks synthesizes
// a single framed chunk buffer with the standard 16-byte chunk header so callers
// observe uniform step-chunk framing regardless of inline vs external layout.
func (e *Engine) VisitStepChunks(id ulid.ULID, fn func(chunk []byte, used int) error) error {
	if err := e.checkReadEntry(); err != nil {
		return err
	}
	hint := uint32(e.index.SprigFor(id))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if err := e.checkReadEntry(); err != nil {
		return err
	}
	sp, bi, ok := e.index.tryRLockSprig(id)
	if !ok {
		return ErrEngineClosed
	}
	defer sp.mu.RUnlock()

	_, ent, found := sp.findLocked(bi, id)
	if !found || !ent.IsLive() {
		return record.ErrNotFound
	}
	_, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return err
	}
	if hdr.StepHeadHandle == InvalidHandle {
		if hdr.InlineStepsLen == 0 {
			return nil
		}
		var synthetic [4 << 10]byte
		used := chunkHeaderSize + int(hdr.InlineStepsLen)
		binary.LittleEndian.PutUint64(synthetic[0:8], 0)
		binary.LittleEndian.PutUint32(synthetic[8:12], uint32(used))
		binary.LittleEndian.PutUint32(synthetic[12:16], stepChunkNormal)
		copy(synthetic[chunkHeaderSize:used], inlineStepsSlice(headChunk, &hdr))
		return fn(synthetic[:used], used)
	}
	cur := hdr.StepHeadHandle
	for hops := 0; cur != InvalidHandle; hops++ {
		if hops >= maxChainHops {
			return ErrCorruptFrame
		}
		chunk, err := e.alloc.SliceHint(cur, hint)
		if err != nil {
			return err
		}
		if len(chunk) < chunkHeaderSize {
			return ErrCorruptFrame
		}
		next := SlabHandle(binary.LittleEndian.Uint64(chunk[0:8]))
		used := int(binary.LittleEndian.Uint32(chunk[8:12]))
		if used < chunkHeaderSize || used > len(chunk) {
			return ErrCorruptFrame
		}
		if err := fn(chunk, used); err != nil {
			return err
		}
		cur = next
	}
	return nil
}

func (e *Engine) nowMS() int64 {
	return e.clock.NowMS()
}

func (e *Engine) nowSec() uint32 {
	ms := e.nowMS()
	if ms <= 0 {
		return 0
	}
	return uint32(ms / 1000)
}

func (e *Engine) hasReclaimHook() bool {
	return e.reclaimHook != nil || e.reclaimHookWithLSN != nil
}

// invokeReclaimHook runs an installed deferred reclaim callback OUTSIDE
// lifecycleMu. The returned release() closure MUST NOT acquire e.lifecycleMu:
// Replicator.OnMutationWithLocalSync can invoke release() inline from finishWAL
// while a mutation owns a stripe of e.lifecycleMu.RLock, which would deadlock
// against a concurrent e.lifecycleMu.LockAll() in Close(), RebuildFromWAL(), or
// ResetFromColdSnapshot(). Instead, freeRunChunks pins origAlloc.lifecycleMu
// directly; Close() and resetInMemoryStateAllLocked() close origAlloc so stale
// release() calls safely observe ErrArenaClosed / closed and return.
func (e *Engine) invokeReclaimHook(origAlloc *SlabAllocator, hint uint32, runID ulid.ULID, gen uint32, walLSN uint64, head SlabHandle) {
	if head == InvalidHandle || !e.hasReclaimHook() {
		return
	}
	var done atomic.Bool
	release := func() {
		if !done.CompareAndSwap(false, true) {
			return
		}
		freeRunChunks(origAlloc, head, hint)
	}
	if e.reclaimHookWithLSN != nil {
		e.reclaimHookWithLSN(runID, gen, walLSN, release)
		return
	}
	e.reclaimHook(runID, gen, release)
}

// hotHeadLocked resolves the hot slab HeadChunk for an index entry while its
// sprig lock is held, providing a single tier-dispatch seam for hot,
// flushing, cold-with-hot-delta, and cold-only runs.
func (e *Engine) hotHeadLocked(ent *RunIndexEntry, hint uint32) (SlabHandle, []byte, error) {
	switch ent.TierState() {
	case TierHot, TierColdWithHotDelta, TierFlushing:
		h := SlabHandle(ent.HotHandle())
		if h == InvalidHandle {
			return InvalidHandle, nil, ErrInvalidHandle
		}
		chunk, err := e.alloc.SliceHint(h, hint)
		if err != nil {
			return InvalidHandle, nil, err
		}
		return h, chunk, nil
	case TierCold:
		// Cold-only run has no hot HeadChunk resident in DRAM.
		return InvalidHandle, nil, ErrInvalidHandle
	case TierEmpty, TierTombstone:
		return InvalidHandle, nil, record.ErrNotFound
	default:
		return InvalidHandle, nil, ErrInvalidHandle
	}
}

// --- Shared per-slot accessors (all require sp.mu RLock or Lock) ---

func (e *Engine) slotHeadChunkLocked(ent *RunIndexEntry, hint uint32) []byte {
	switch ent.TierState() {
	case TierHot, TierColdWithHotDelta, TierFlushing:
		h := SlabHandle(ent.HotHandle())
		if h == InvalidHandle {
			return nil
		}
		chunk, err := e.alloc.SliceHint(h, hint)
		if err != nil {
			return nil
		}
		return chunk
	default:
		return nil
	}
}

func (e *Engine) slotColdLocLocked(ent *RunIndexEntry, hint uint32) cold.ColdLoc {
	switch ent.TierState() {
	case TierCold:
		return cold.ColdLoc(ent.ColdLoc())
	case TierColdWithHotDelta, TierFlushing:
		if c := e.slotHeadChunkLocked(ent, hint); c != nil {
			return cold.ColdLoc(hotHeadColdLoc(c))
		}
		return 0
	default:
		return 0
	}
}

func (e *Engine) setSlotColdLocLocked(ent *RunIndexEntry, loc cold.ColdLoc, hint uint32) {
	switch ent.TierState() {
	case TierCold:
		ent.SetColdLoc(uint64(loc))
	case TierColdWithHotDelta:
		if c := e.slotHeadChunkLocked(ent, hint); c != nil {
			setHotHeadColdLoc(c, uint64(loc))
		}
	}
}

func (e *Engine) slotFirstUnflushedLSNLocked(sp *indexSprig, slot uint32, ent *RunIndexEntry, hint uint32) uint64 {
	switch ent.TierState() {
	case TierHot, TierColdWithHotDelta, TierFlushing:
		if c := e.slotHeadChunkLocked(ent, hint); c != nil {
			return hotHeadFirstUnflushedLSN(c)
		}
		return 0
	case TierTombstone:
		return sp.tombMetaLocked(slot).FirstUnflushedLSN
	default:
		return 0
	}
}

func (e *Engine) setSlotFirstUnflushedLSNLocked(sp *indexSprig, slot uint32, ent *RunIndexEntry, lsn uint64, hint uint32) {
	switch ent.TierState() {
	case TierHot, TierColdWithHotDelta, TierFlushing:
		if c := e.slotHeadChunkLocked(ent, hint); c != nil {
			setHotHeadFirstUnflushedLSN(c, lsn)
		}
	case TierTombstone:
		m := sp.tombMetaLocked(slot)
		m.FirstUnflushedLSN = lsn
		sp.setTombMetaLocked(slot, m)
	}
}

func (e *Engine) slotLastMutLSNLocked(sp *indexSprig, slot uint32, ent *RunIndexEntry, hint uint32) uint64 {
	switch ent.TierState() {
	case TierHot, TierColdWithHotDelta, TierFlushing:
		if c := e.slotHeadChunkLocked(ent, hint); c != nil {
			return hotHeadLastMutLSN(c)
		}
		return 0
	case TierTombstone:
		return sp.tombMetaLocked(slot).LastMutLSN
	default:
		return 0
	}
}

func (e *Engine) slotInFlightLSNLocked(sp *indexSprig, slot uint32, ent *RunIndexEntry, hint uint32) uint64 {
	switch ent.TierState() {
	case TierHot, TierColdWithHotDelta, TierFlushing:
		if c := e.slotHeadChunkLocked(ent, hint); c != nil {
			return hotHeadInFlightLSN(c)
		}
		return 0
	case TierTombstone:
		return sp.tombMetaLocked(slot).InFlightLSN
	default:
		return 0
	}
}

func (e *Engine) slotLastTouchSecLocked(sp *indexSprig, slot uint32, ent *RunIndexEntry, hint uint32) uint32 {
	switch ent.TierState() {
	case TierHot, TierColdWithHotDelta, TierFlushing:
		if c := e.slotHeadChunkLocked(ent, hint); c != nil {
			return hotHeadLastTouchSec(c)
		}
		return 0
	case TierTombstone:
		return sp.tombLastTouchSecLocked(slot)
	default:
		return 0
	}
}

func (e *Engine) slotStateSizeLocked(ent *RunIndexEntry, hint uint32) uint32 {
	if c := e.slotHeadChunkLocked(ent, hint); c != nil {
		return hotHeadStateSize(c)
	}
	return 0
}

func (e *Engine) slotColdBlockVerLocked(sp *indexSprig, slot uint32, ent *RunIndexEntry, hint uint32) uint32 {
	switch ent.TierState() {
	case TierHot, TierColdWithHotDelta, TierFlushing:
		if c := e.slotHeadChunkLocked(ent, hint); c != nil {
			return hotHeadColdBlockVer(c)
		}
		return 0
	case TierCold:
		return sp.coldVerOverrideLocked(slot, ent)
	case TierTombstone:
		return sp.tombMetaLocked(slot).ColdBlockVer
	default:
		return 0
	}
}

func (e *Engine) setSlotColdBlockVerLocked(sp *indexSprig, slot uint32, ent *RunIndexEntry, ver uint32, hint uint32) {
	switch ent.TierState() {
	case TierHot, TierColdWithHotDelta, TierFlushing:
		if c := e.slotHeadChunkLocked(ent, hint); c != nil {
			setHotHeadColdBlockVer(c, ver)
		}
	case TierCold:
		sp.setColdVerOverrideLocked(slot, ent, ver)
	case TierTombstone:
		m := sp.tombMetaLocked(slot)
		m.ColdBlockVer = ver
		sp.setTombMetaLocked(slot, m)
	}
}

// --- Record lifecycle: Create / Delete / Exists / LookupLocalKey ---

func dedupLocalKeys(dst []record.Key128, src []record.Key128) []record.Key128 {
	out := dst[:0]
	for _, k := range src {
		dup := false
		for _, prev := range out {
			if prev == k {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, k)
		}
	}
	return out
}

// CreateRecord atomically creates a new record (ReplaceIfExists == false), or
// replaces an existing record snapshot in place (ReplaceIfExists == true).
func (e *Engine) CreateRecord(ctx context.Context, req record.CreateRecordReq) (record.RecordSections, error) {
	if req.ReplaceIfExists {
		return record.RecordSections{}, e.migrateInternal(ctx, req, migrateIdem{})
	}
	id := req.ID
	if id == (ulid.ULID{}) {
		id = req.Meta.ID
	}
	rc := e.getReplayCtx(ctx)
	var mut mutationTelemetry
	if rc == nil {
		mut = e.enterMutation(telemetryStripeFor(id))
		defer e.leaveMutation(&mut)
	}
	lockStripe := uint32(e.index.SprigFor(id))
	if rc == nil || !rc.lifecycleLocked {
		e.lifecycleMu.RLock(lockStripe)
		defer e.lifecycleMu.RUnlock(lockStripe)
	}
	if e.closed.Load() {
		return record.RecordSections{}, ErrEngineClosed
	}
	if err := e.checkPrimaryWriteReady(ctx, rc, lockStripe, true); err != nil {
		return record.RecordSections{}, err
	}

	evts := req.Events
	if evts == nil {
		evts = [][]byte{}
	}
	eventSize := req.EventSize
	if eventSize <= 0 {
		for _, raw := range evts {
			eventSize += len(raw)
		}
	}
	if uint64(eventSize) > math.MaxUint32 {
		return record.RecordSections{}, ErrChunkTooLarge
	}
	encodedEventsLen, err := encodedEventsSize(evts)
	if err != nil {
		return record.RecordSections{}, err
	}

	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))
	idemExpiresAtMS := nowMS + e.keyTTL.Milliseconds()
	if rc != nil && rc.idemExpMS > 0 {
		idemExpiresAtMS = rc.idemExpMS
	}

	var localKeyBuf [4]record.Key128
	localKeys := dedupLocalKeys(localKeyBuf[:0], req.Keys.LocalKeys)

	var metaAuxScratch [256]byte
	metaAux, err := encodeMetaAuxInto(metaAuxScratch[:0], req.Meta.Body, metaAuxKeys{
		LocalKeys:       localKeys,
		GlobalKey:       req.Keys.GlobalKey,
		IdemExpiresAtMS: idemExpiresAtMS,
	})
	if err != nil {
		return record.RecordSections{}, err
	}

	// Pre-encode events into a contiguous buffer only when they will spill out
	// of HeadChunk's inline region; inline events encode directly into HeadChunk
	// with zero Go heap allocations.
	inlineMetaLen := 0
	if len(metaAux) <= headChunkInlineCap {
		inlineMetaLen = len(metaAux)
	}
	var spilledEvents []byte
	if encodedEventsLen > headChunkInlineCap-inlineMetaLen {
		spilledEvents, err = encodeEvents(evts)
		if err != nil {
			return record.RecordSections{}, err
		}
	}

	var itemInputs map[string][]byte
	stateSize := int64(eventSize)
	if len(req.ItemInputs) > 0 {
		itemInputs = make(map[string][]byte, len(req.ItemInputs))
		for _, it := range req.ItemInputs {
			if prev, dup := itemInputs[it.ID]; dup {
				stateSize -= int64(len(prev))
			}
			itemInputs[it.ID] = it.Data
			stateSize += int64(len(it.Data))
		}
	}

	var encodedStepInputs []byte
	if len(itemInputs) > 0 {
		encodedStepInputs, err = encodeStepInputs(itemInputs)
		if err != nil {
			return record.RecordSections{}, err
		}
	}

	var items []record.KeyedBlob
	if len(req.Items) > 0 {
		items = make([]record.KeyedBlob, 0, len(req.Items))
		seenItems := make(map[string]int, len(req.Items))
		for _, it := range req.Items {
			if len(it.ID) > math.MaxUint16 {
				return record.RecordSections{}, fmt.Errorf("engine: itemID length %d exceeds uint16", len(it.ID))
			}
			if prevIdx, dup := seenItems[it.ID]; dup {
				stateSize -= int64(len(items[prevIdx].Data))
				items[prevIdx].Data = it.Data
				items[prevIdx].Tag = it.Tag
				stateSize += int64(len(it.Data))
				continue
			}
			if prevIn, hadIn := itemInputs[it.ID]; hadIn {
				stateSize -= int64(len(prevIn))
			}
			seenItems[it.ID] = len(items)
			items = append(items, it)
			stateSize += int64(len(it.Data))
		}
	}
	if stateSize < 0 || stateSize > math.MaxUint32 {
		return record.RecordSections{}, fmt.Errorf("engine: invalid StateSize %d", stateSize)
	}

	hint := lockStripe

	var (
		sp        *indexSprig
		bi        uint32
		reuseSlot uint32
		curSec    uint32
	)
	for {
		var ok bool
		sp, bi, ok = e.index.tryLockSprig(id)
		if !ok {
			return record.RecordSections{}, ErrEngineClosed
		}
		curSec = nowSec
		if rc == nil {
			curSec = uint32(max(e.nowMSFor(nil)/1000, 0))
		}

		reuseSlot = NilSlot
		if existingSlot, existingEnt, found := sp.findLocked(bi, id); found {
			if waited, wErr := e.waitMutSlotCommitted(ctx, rc, lockStripe, sp, existingSlot); wErr != nil {
				return record.RecordSections{}, wErr
			} else if waited {
				continue
			}
			if existingEnt.IsLive() {
				if existingEnt.TierState() == TierHot || (existingEnt.TierState() == TierFlushing && e.slotColdLocLocked(existingEnt, hint) == 0) {
					sec, err := e.buildStateSectionsForEntryLocked(existingEnt, hint)
					sp.mu.Unlock()
					if err != nil {
						return record.RecordSections{}, err
					}
					return sec, record.ErrAlreadyExists
				}
				sp.mu.Unlock()
				sec, err := e.loadStateSectionsUnlocked(ctx, rc, id, hint)
				if err != nil {
					if errors.Is(err, record.ErrNotFound) {
						continue
					}
					return record.RecordSections{}, err
				}
				return sec, record.ErrAlreadyExists
			}
			if existingEnt.TierState() == TierTombstone {
				if rc == nil {
					lastTouch := sp.tombLastTouchSecLocked(existingSlot)
					expired := curSec >= lastTouch && curSec-lastTouch >= e.index.tombstoneTTLSec
					if !expired || (e.userCanReclaimTomb != nil && !e.userCanReclaimTomb(existingSlot, existingEnt)) {
						sp.mu.Unlock()
						return record.RecordSections{TombstoneID: id}, record.ErrTombstoned
					}
				}
				reuseSlot = existingSlot
			}
		}
		break
	}

	// Enforce 85% soft watermark admission shedding on client-initiated new run
	// creation only when the target sprig has no already-allocated free slot and
	// would need to grow (consuming additional RunIndexBudget bytes). Never shed
	// on WAL replay, recovery, or ApplyReplicated, never before checking
	// ErrAlreadyExists / ErrTombstoned above, never when reusing an existing
	// expired tombstone slot, and never when the sprig already has a free slot
	// (either on freeHead, below bumpSlot, or reclaimed from expired tombstones)
	// which costs zero new budget bytes.
	if rc == nil && reuseSlot == NilSlot && e.index.SoftPressure() {
		if !sp.canAllocWithoutGrowLocked() && sp.tombHead != NilSlot {
			sp.reclaimExpiredLocked(curSec, e.index.tombstoneTTLSec, maxTombReclaimPerAlloc, true)
		}
		if e.index.SoftPressure() && !sp.canAllocWithoutGrowLocked() {
			// a growth inside the sprig's current 4 KiB pages reserves 0 budget
			// bytes, so the create is admitted.  a sprig at its maximum size is
			// rejected, so tombstones inside their TTL are not evicted.
			if _, needBytes, ok := sp.growTargetLocked(); !ok || needBytes > 0 {
				e.index.budget.RecordSoftReject()
				sp.mu.Unlock()
				return record.RecordSections{}, ErrIndexBudgetSoftLimit
			}
		}
	}

	slot := NilSlot
	var overdraftDelta, overdraftBytes int64
	if reuseSlot == NilSlot {
		allowOverdraft := rc != nil
		slot, overdraftDelta, overdraftBytes, err = sp.allocSlotLockedWithOverdraft(curSec, e.index.tombstoneTTLSec, allowOverdraft)
		if err != nil {
			sp.mu.Unlock()
			return record.RecordSections{}, err
		}
	}
	warnOverdraft := func() {
		e.warnRunIndexOverdraft(overdraftDelta, overdraftBytes)
	}

	// Build off-heap HeadChunk and any needed linked chunks.
	forceAlloc := rc != nil
	headH, headChunk, err := allocClassHint(e.alloc, 0, hint, forceAlloc)
	if err != nil {
		if reuseSlot == NilSlot {
			sp.pushFreeSlotLocked(slot)
		}
		sp.mu.Unlock()
		warnOverdraft()
		return record.RecordSections{}, err
	}

	hdr := hotRunHeader{
		UserFlags:    req.Meta.UserFlags,
		RunID:        id,
		AuxVersion:   req.Meta.AuxVersion,
		MetadataSize: req.Meta.MetaSize,
		EventSize:    uint32(eventSize),
		StateSize:    uint32(stateSize),
		StepCount:    uint32(len(items)),
	}
	if req.Meta.StartedAtSet {
		hdr.StartedAtMS = req.Meta.StartedAtMS
		hdr.Flags |= hdrFlagStartedAtSet
	}

	cleanupOnErr := func() {
		hdr.encode(headChunk)
		freeRunChunks(e.alloc, headH, hint)
		if reuseSlot == NilSlot {
			sp.pushFreeSlotLocked(slot)
		}
		sp.mu.Unlock()
		warnOverdraft()
	}

	// Store MetaAux and Events inline inside HeadChunk when they fit.
	inlineOff := hotRunHeaderSize
	if len(metaAux) > 0 {
		if len(metaAux) <= headChunkInlineCap {
			copy(headChunk[inlineOff:inlineOff+len(metaAux)], metaAux)
			hdr.InlineMetaAuxLen = uint16(len(metaAux))
			inlineOff += len(metaAux)
		} else {
			mh, err := writeBlobChain(e.alloc, metaAux, hint, forceAlloc)
			if err != nil {
				cleanupOnErr()
				return record.RecordSections{}, err
			}
			hdr.MetaAuxHandle = mh
		}
	}
	if encodedEventsLen > 0 {
		remInline := (4 << 10) - inlineOff
		if encodedEventsLen <= remInline {
			encodeEventsInto(headChunk[inlineOff:inlineOff+encodedEventsLen], evts)
			hdr.InlineEventsLen = uint16(encodedEventsLen)
		} else {
			eh, err := writeBlobChain(e.alloc, spilledEvents, hint, forceAlloc)
			if err != nil {
				cleanupOnErr()
				return record.RecordSections{}, err
			}
			hdr.EventsHandle = eh
		}
	}

	if len(encodedStepInputs) > 0 {
		sih, err := writeBlobChain(e.alloc, encodedStepInputs, hint, forceAlloc)
		if err != nil {
			cleanupOnErr()
			return record.RecordSections{}, err
		}
		hdr.StepInputsHandle = sih
	}

	// Store initial items inline inside HeadChunk when they fit, promoting
	// seamlessly to external StepHead/StepDir/Stack chunks if they exceed inline bounds.
	var createItemTags map[string]string
	for _, it := range items {
		if err := e.appendStepAndStackLocked(headChunk, &hdr, it.ID, it.Data, hint, forceAlloc); err != nil {
			cleanupOnErr()
			return record.RecordSections{}, err
		}
		if it.Tag != "" {
			if createItemTags == nil {
				createItemTags = make(map[string]string)
			}
			createItemTags[it.ID] = it.Tag
		}
	}
	if len(createItemTags) > 0 {
		ist := newStoredMailboxState()
		ist.ItemTags = createItemTags
		ih, err := e.stageMailboxLocked(ist, hint, forceAlloc)
		if err != nil {
			cleanupOnErr()
			return record.RecordSections{}, err
		}
		hdr.InboxHandle = ih
	}

	hdr.encode(headChunk)

	var prevGen uint32
	if reuseSlot != NilSlot {
		prevGen = sp.entries[reuseSlot].Generation
	}
	newGen := e.nextGenAboveColdTombstones(rc, id, prevGen)

	var (
		walLSN uint64
		walSA  stagedWAL
	)
	if e.hasWAL() || rc != nil {
		if rc != nil {
			walLSN = rc.lsn
		} else {
			walEvents := spilledEvents
			if walEvents == nil && encodedEventsLen > 0 {
				walEvents, err = encodeEvents(evts)
				if err != nil {
					cleanupOnErr()
					return record.RecordSections{}, err
				}
			}
			payload, encErr := encodeWALCreateRun(nowMS, id, &hdr, metaAux, walEvents, encodedStepInputs, items, newGen)
			if encErr != nil {
				cleanupOnErr()
				return record.RecordSections{}, encErr
			}
			walSA, err = e.stageWAL(rc, id, payload)
			if err != nil {
				cleanupOnErr()
				return record.RecordSections{}, err
			}
			walLSN = walSA.LSN()
		}
	} else if err := e.checkPrimaryWriteEntry(rc, true); err != nil {
		cleanupOnErr()
		return record.RecordSections{}, err
	}

	entry := makeRunIndexEntry(id, uint64(headH), newGen, TierHot, hdr.InboxHandle != InvalidHandle)
	firstLSN := walLSN
	if reuseSlot != NilSlot {
		prevTM := sp.tombMetaLocked(reuseSlot)
		if prev := prevTM.FirstUnflushedLSN; prev > 0 && prev < walLSN &&
			e.isCommitTracking() &&
			prevTM.DeleteLSN > e.CommittedLSN() &&
			(rc == nil || (rc.skipTombFlush && walLSN > e.CommittedLSN())) {
			firstLSN = prev
		}
		sp.unlinkTombstoneLocked(reuseSlot)
		sp.clearTombMetaLocked(reuseSlot)
		sp.clearColdVerOverrideLocked(reuseSlot, &sp.entries[reuseSlot])
		ent := &sp.entries[reuseSlot]
		nextSlot := ent.NextSlot()
		entry.SetNextSlot(nextSlot)
		*ent = entry
		sp.markHotLocked(reuseSlot)
	} else {
		sp.insertNewLocked(bi, slot, entry)
	}
	setHotHeadLastTouchSec(headChunk, nowSec)
	setHotHeadFirstUnflushedLSN(headChunk, firstLSN)
	setHotHeadLastMutLSN(headChunk, walLSN)
	setHotHeadInFlightLSN(headChunk, walLSN)
	sp.liveCount.Store(sp.liveCount.Load() + 1)

	// Release sprig.mu BEFORE emitting any overdraft warning, waiting on WAL
	// Fdatasync, and constructing the returned RecordSections.
	sp.mu.Unlock()
	warnOverdraft()

	if err := e.finishWAL(ctx, rc, walSA, &mut); err != nil {
		return record.RecordSections{}, err
	}

	var bodyCopy []byte
	if len(req.Meta.Body) > 0 {
		bodyCopy = append([]byte(nil), req.Meta.Body...)
	}
	rm := record.RecordMeta{
		ID:           id,
		Body:         bodyCopy,
		MetaSize:     hdr.MetadataSize,
		AuxVersion:   hdr.AuxVersion,
		UserFlags:    hdr.UserFlags,
		StartedAtSet: hdr.Flags&hdrFlagStartedAtSet != 0,
		StartedAtMS:  hdr.StartedAtMS,
		EventSize:    int(hdr.EventSize),
		StateSize:    int(hdr.StateSize),
		StepCount:    int(hdr.StepCount),
	}
	var order []string
	if len(items) == 0 {
		order = []string{}
	} else {
		order = make([]string, len(items))
		for i, it := range items {
			order[i] = it.ID
		}
	}

	var mergedItems map[string][]byte
	if len(itemInputs) == 0 && len(items) == 0 {
		mergedItems = map[string][]byte{}
	} else {
		mergedItems = make(map[string][]byte, len(itemInputs)+len(items))
		for k, rawIn := range itemInputs {
			inBytes := rawIn
			if len(inBytes) == 0 {
				inBytes = []byte("null")
			}
			wrapped := make([]byte, 0, len(inBytes)+10)
			wrapped = append(wrapped, `{"input":`...)
			wrapped = append(wrapped, inBytes...)
			wrapped = append(wrapped, '}')
			mergedItems[k] = wrapped
		}
		for _, it := range items {
			mergedItems[it.ID] = it.Data
		}
	}

	return record.RecordSections{
		Meta:   rm,
		Events: evts,
		Items:  mergedItems,
		Order:  order,
	}, nil
}

// DeleteRecord removes a live record, tombstones its RunIndex slot and locally
// owned TTL keys, and reclaims all off-heap chunks.
func (e *Engine) DeleteRecord(ctx context.Context, req record.DeleteRecordReq) error {
	return e.deleteInternal(ctx, req.ID, req.SkipOutbox, nil)
}

// DeleteRecordWithInfo behaves identically to DeleteRecord while returning the
// deleted record's global key tombstone metadata in O(1) for cross-shard
// outbox propagation.
func (e *Engine) DeleteRecordWithInfo(ctx context.Context, req record.DeleteRecordReq) ([]DeletedTombstoneInfo, error) {
	var out []DeletedTombstoneInfo
	err := e.DeleteRecordWithAdmission(ctx, req, func(info DeletedTombstoneInfo) error {
		out = append(out, info)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// DeleteRecordWithAdmission calls reserve before staging a delete or when
// a retry finds a committed delete.  reserve must not block because the
// engine can hold the record lock.  publish only on success and release
// reservations on error.
func (e *Engine) DeleteRecordWithAdmission(ctx context.Context, req record.DeleteRecordReq, reserve func(DeletedTombstoneInfo) error) error {
	return e.deleteInternal(ctx, req.ID, req.SkipOutbox, reserve)
}

func (e *Engine) deleteInternal(ctx context.Context, id ulid.ULID, skipOutbox bool, reserve func(DeletedTombstoneInfo) error) error {
	rc := e.getReplayCtx(ctx)
	var mut mutationTelemetry
	if rc == nil {
		mut = e.enterMutation(telemetryStripeFor(id))
		defer e.leaveMutation(&mut)
	}

	var (
		oldHandle             SlabHandle
		oldColdLoc            cold.ColdLoc
		gen                   uint32
		coldDelVer            uint32
		delLSN                uint64
		walSA                 stagedWAL
		wasLive               bool
		hasHook               bool
		inFlightColdDel       bool
		delInfo               DeletedTombstoneInfo
		deletedGlobalKey      record.GlobalKeyRef
		deletedPrevGlobalKeys []record.GlobalKeyRef
		deletedIdemExp        int64
	)

	hint := uint32(e.index.SprigFor(id))
	lifecycleLocked := rc != nil && rc.lifecycleLocked
	unlockLifecycle := func() {
		if !lifecycleLocked {
			e.lifecycleMu.RUnlock(hint)
		}
	}
	if !lifecycleLocked {
		e.lifecycleMu.RLock(hint)
	}
	if e.closed.Load() {
		unlockLifecycle()
		return ErrEngineClosed
	}
	if err := e.checkPrimaryWriteReady(ctx, rc, hint, false); err != nil {
		unlockLifecycle()
		return err
	}
	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))
	// Only invoke deferred reclaim hooks on live primary mutations; during WAL
	// replay/rebuild (rc != nil, where lifecycleMu.LockAll may be held), free
	// detached hot handles directly to prevent re-entrant RLock self-deadlock.
	hasHook = rc == nil && e.hasReclaimHook()

	var repeatDelete bool
	for {
		sp, bi, ok := e.index.tryLockSprig(id)
		if !ok {
			unlockLifecycle()
			return ErrEngineClosed
		}
		slot, ent, found := sp.findLocked(bi, id)
		if found && !ent.IsLive() {
			// a failover truncates a Delete record that is not committed, and the
			// run is then live again.  a retried Delete must not report success
			// before the first Delete commits.
			waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot)
			if wErr != nil {
				unlockLifecycle()
				return wErr
			}
			if waited {
				continue
			}
			repeatDelete = rc == nil
		}
		if !found || !ent.IsLive() {
			sp.mu.Unlock()
			break
		}
		if ent.TierState() == TierFlushing {
			epoch := e.flushEpoch.Load()
			sp.mu.Unlock()
			e.waitFlushEpoch(epoch)
			continue
		}

		var (
			curInfo runIdemInfo
			err     error
		)
		// On WAL replay and follower ApplyReplicated (rc != nil), global key
		// metadata is already decoded from RecDeleteRun and recorded by
		// applyDecodedWALRecord before calling DeleteRecord; skip reading cold
		// (or hot) metadata on replay/follower apply.
		if rc == nil {
			if ent.TierState() == TierCold {
				peekColdLoc := e.slotColdLocLocked(ent, hint)
				sp.mu.Unlock()
				peekInfo, pErr := e.extractIdemInfoFromCold(peekColdLoc)
				if pErr != nil {
					if errors.Is(pErr, cold.ErrInvalidColdLoc) {
						if pErr = e.coldLocRetryErr(); pErr == nil {
							continue
						}
					}
					unlockLifecycle()
					return pErr
				}
				sp, bi, ok = e.index.tryLockSprig(id)
				if !ok {
					unlockLifecycle()
					return ErrEngineClosed
				}
				slot, ent, found = sp.findLocked(bi, id)
				if !found || !ent.IsLive() {
					// a Delete can write its tombstone during the cold read.  the
					// check at the top of the loop waits until that Delete commits.
					sp.mu.Unlock()
					continue
				}
				if ent.TierState() == TierFlushing {
					epoch := e.flushEpoch.Load()
					sp.mu.Unlock()
					e.waitFlushEpoch(epoch)
					continue
				}
				if ent.TierState() != TierCold || e.slotColdLocLocked(ent, hint) != peekColdLoc {
					sp.mu.Unlock()
					continue
				}
				curInfo = peekInfo
			} else {
				curInfo, err = e.extractIdemInfoForEntryLocked(ent, hint)
				if err != nil {
					sp.mu.Unlock()
					unlockLifecycle()
					return err
				}
			}
		}

		deletedPrevGlobalKeys = nil
		if rc == nil {
			prevExpMS := curInfo.idemExpiresAtMS
			if prevExpMS <= 0 {
				prevExpMS = nowMS + e.keyTTL.Milliseconds()
			}
			if nowMS < prevExpMS {
				for _, pk := range curInfo.prevKeys {
					if pk.Global != nil && pk.Global.Key != "" && !containsGlobalKey(deletedPrevGlobalKeys, *pk.Global) {
						deletedPrevGlobalKeys = append(deletedPrevGlobalKeys, *pk.Global)
					}
				}
			}
		}

		var nextGen uint32
		if rc == nil {
			nextGen = ent.Generation + 1
			if nextGen == 0 {
				nextGen = 1
			}
		} else {
			nextGen = rc.gen
			if nextGen == 0 {
				nextGen = 1
			}
		}

		deletedGlobalKey = record.GlobalKeyRef{}
		if curInfo.globalKey != nil {
			deletedGlobalKey = *curInfo.globalKey
		}
		deletedIdemExp = curInfo.idemExpiresAtMS
		if deletedIdemExp <= 0 {
			deletedIdemExp = nowMS + e.keyTTL.Milliseconds()
		}

		if rc == nil && !skipOutbox {
			delInfo = DeletedTombstoneInfo{
				RunID:          id,
				GlobalKey:      deletedGlobalKey,
				PrevGlobalKeys: deletedPrevGlobalKeys,
				ExpiresAtMS:    deletedIdemExp,
				DeletedAtMS:    nowMS,
			}
			if reserve != nil {
				if err := reserve(delInfo); err != nil {
					sp.mu.Unlock()
					unlockLifecycle()
					return err
				}
			}
		}

		if e.hasWAL() || rc != nil {
			if rc != nil {
				delLSN = rc.lsn
			} else {
				payload := encodeWALDeleteRun(nowMS, id, skipOutbox, nextGen, nil, deletedGlobalKey, deletedIdemExp, deletedPrevGlobalKeys)
				walSA, err = e.stageWALBypassAdmission(rc, id, payload)
				if err != nil {
					sp.mu.Unlock()
					unlockLifecycle()
					return err
				}
				delLSN = walSA.LSN()
			}
		} else if err := e.checkPrimaryWriteEntry(rc, false); err != nil {
			sp.mu.Unlock()
			unlockLifecycle()
			return err
		}

		oldColdLoc = e.slotColdLocLocked(ent, hint)
		prevFirstUnflushed := e.slotFirstUnflushedLSNLocked(sp, slot, ent, hint)
		prevLastMut := e.slotLastMutLSNLocked(sp, slot, ent, hint)
		prevInFlight := e.slotInFlightLSNLocked(sp, slot, ent, hint)
		coldDelVer = max(nextGen, e.slotColdBlockVerLocked(sp, slot, ent, hint), ent.Generation)
		oldHandle = sp.markTombstoneWithGenLocked(slot, nowSec, nextGen)
		gen = nextGen
		// FirstUnflushedLSN stays on the tombstone.  until DeleteLSN commits,
		// the WAL from FirstUnflushedLSN is the only durable copy of the run's
		// committed hot state, and a truncate of the Delete record needs it.
		sp.setTombMetaLocked(slot, tombSlotMeta{
			LastTouchSec:      nowSec,
			ColdBlockVer:      coldDelVer,
			DeleteLSN:         delLSN,
			FirstUnflushedLSN: prevFirstUnflushed,
			LastMutLSN:        max(prevLastMut, delLSN),
			InFlightLSN:       max(prevInFlight, delLSN),
		})
		if !oldColdLoc.IsZero() && e.cold != nil {
			ent.SetColdTombState(coldTombPending)
			e.recordUnpersistedColdDelete(id, delLSN, coldDelVer)
			inFlightColdDel = true
			e.inFlightColdDeletes.Add(1)
		}

		if rc == nil {
			e.recordRunAgeAtDelete(id, nowMS)
		}
		wasLive = true
		sp.mu.Unlock()
		break
	}

	if wasLive && rc == nil && !skipOutbox {
		e.recordRecentDeletedTombstone(delInfo)
	}

	// Wait for WAL durability and replication completely off sprig, lifecycle, and checkpoint locks.
	preFinishAlloc := e.alloc
	waitErr := e.finishWAL(ctx, rc, walSA, &mut)

	sameGeneration := !e.closed.Load() && e.alloc == preFinishAlloc

	// Free immediately under lifecycleMu.RLock when no deferred reclaim hook is installed.
	if wasLive && oldHandle != InvalidHandle && !hasHook && sameGeneration {
		freeRunChunks(e.alloc, oldHandle, hint)
	}

	var (
		coldDelErr error
		waitTombs  bool
	)
	if wasLive && !oldColdLoc.IsZero() && e.cold != nil && sameGeneration {
		ambiguousWaitErr := waitErr != nil && !e.closed.Load() &&
			(errors.Is(waitErr, ErrMutationOutcomeUnknown) ||
				errors.Is(waitErr, context.Canceled) ||
				errors.Is(waitErr, context.DeadlineExceeded))
		deferUntilCommit := (waitErr == nil && e.isCommitTracking() && delLSN > e.CommittedLSN()) ||
			(ambiguousWaitErr && (e.isFenced() || (e.isCommitTracking() && delLSN > e.CommittedLSN()) || delLSN > e.shardDurableLSN()))
		switch {
		case deferUntilCommit:
			e.deferColdDeleteUntilCommit(id, coldDelVer, oldColdLoc, delLSN)
		case waitErr == nil || ambiguousWaitErr:
			var flushed []cold.TombstoneEntry
			_, flushed, coldDelErr = e.cold.DeleteRunWithLSN(id, coldDelVer, oldColdLoc, delLSN)
			if len(flushed) > 0 {
				if maxTombLSN := e.clearFlushedColdDeletes(flushed); maxTombLSN > 0 {
					advanceAtomicMax(&e.coldMaxFlushedLSN, maxTombLSN)
				}
			}
			if coldDelErr != nil {
				e.recordEngineOpError(coldDelErr)
				e.deferColdDeleteUntilCommit(id, coldDelVer, oldColdLoc, delLSN)
			} else {
				e.markQueuedColdDelete(id, coldDelVer)
				if sp, bi, ok := e.index.tryLockSprig(id); ok {
					if slot, ent, found := sp.findLocked(bi, id); found && ent.TierState() == TierTombstone &&
						(sp.tombMetaLocked(slot).DeleteLSN == delLSN || ent.Generation == gen) {
						ent.SetColdTombState(coldTombRecorded)
					}
					sp.mu.Unlock()
				}
				if waitErr == nil {
					waitTombs, coldDelErr = e.queuedColdTombstone(rc)
				}
			}
		default:
			e.clearUnpersistedColdDelete(id, coldDelVer, delLSN)
			if sp, bi, ok := e.index.tryLockSprig(id); ok {
				if slot, ent, found := sp.findLocked(bi, id); found && ent.TierState() == TierTombstone &&
					(sp.tombMetaLocked(slot).DeleteLSN == delLSN || ent.Generation == gen) {
					ent.SetColdTombState(0)
				}
				sp.mu.Unlock()
			}
		}
	}
	if inFlightColdDel {
		e.inFlightColdDeletes.Add(-1)
		e.notifyColdDeleteDone()
	}
	unlockLifecycle()
	if waitTombs {
		e.waitTombFlushPass()
	}

	if wasLive && oldHandle != InvalidHandle && hasHook && sameGeneration {
		e.invokeReclaimHook(preFinishAlloc, hint, id, gen, delLSN, oldHandle)
	}
	if waitErr != nil {
		return waitErr
	}
	if coldDelErr != nil {
		return coldDelErr
	}
	if reserve != nil && repeatDelete && !skipOutbox {
		// the first Delete can fail after its WAL record is staged, and then it
		// returns no tombstone info.  without this, the Idem shard never gets
		// the global key tombstone for the run.
		if info, ok := e.recentDeletedTombstone(id); ok {
			return reserve(info)
		}
	}
	return nil
}

func (e *Engine) RecordExists(ctx context.Context, id ulid.ULID) (bool, error) {
	if err := e.checkReadEntry(); err != nil {
		return false, err
	}
	stripe := uint32(e.index.SprigFor(id))
	e.lifecycleMu.RLock(stripe)
	defer e.lifecycleMu.RUnlock(stripe)
	if err := e.checkReadEntry(); err != nil {
		return false, err
	}
	for {
		sp, bi, ok := e.index.tryRLockSprig(id)
		if !ok {
			return false, ErrEngineClosed
		}
		slot, ent, found := sp.findLocked(bi, id)
		if waited, err := e.waitSlotCommitted(ctx, stripe, sp, slot, found, id); err != nil {
			return false, err
		} else if waited {
			continue
		}
		live := found && ent.IsLive()
		sp.mu.RUnlock()
		return live, nil
	}
}

// --- Metadata mutations ---

func (e *Engine) UpdateRecordMeta(ctx context.Context, id ulid.ULID, patch record.MetaPatch) error {
	rc := e.getReplayCtx(ctx)
	var mut mutationTelemetry
	if rc == nil {
		mut = e.enterMutation(telemetryStripeFor(id))
		defer e.leaveMutation(&mut)
	}
	hint := uint32(e.index.SprigFor(id))
	if rc == nil || !rc.lifecycleLocked {
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
	}
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if err := e.checkPrimaryWriteReady(ctx, rc, hint, true); err != nil {
		return err
	}
	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))
	sp, slot, ent, _, headChunk, _, foundLive, err := e.lockForMutation(ctx, rc, id, hint)
	if err != nil {
		return err
	}
	if !foundLive {
		return record.ErrNotFound
	}

	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		sp.mu.Unlock()
		return err
	}

	var (
		newMetaAuxH      SlabHandle
		oldMetaAuxH      SlabHandle
		inlineMeta       []byte
		clearInlineEmpty bool
	)
	if patch.ReplaceBody {
		var curAux []byte
		if hdr.MetaAuxHandle != InvalidHandle {
			curAux, err = readBlobChain(e.alloc, hdr.MetaAuxHandle, hint)
			if err != nil {
				sp.mu.Unlock()
				return err
			}
		} else if hdr.InlineMetaAuxLen > 0 {
			curAux = headChunk[hotRunHeaderSize : hotRunHeaderSize+int(hdr.InlineMetaAuxLen)]
		}
		var auxKeys metaAuxKeys
		if len(curAux) > 0 {
			auxKeys, err = extractMetaAuxKeys(curAux)
			if err != nil {
				sp.mu.Unlock()
				return err
			}
		}
		newAux, encErr := encodeMetaAux(patch.Body, auxKeys)
		if encErr != nil {
			sp.mu.Unlock()
			return encErr
		}
		if hdr.MetaAuxHandle == InvalidHandle && len(newAux) == int(hdr.InlineMetaAuxLen) {
			inlineMeta = newAux
		} else if len(newAux) > 0 {
			newMetaAuxH, err = writeBlobChain(e.alloc, newAux, hint, rc != nil)
			if err != nil {
				sp.mu.Unlock()
				return err
			}
			oldMetaAuxH = hdr.MetaAuxHandle
		} else {
			oldMetaAuxH = hdr.MetaAuxHandle
			if hdr.MetaAuxHandle == InvalidHandle && hdr.InlineMetaAuxLen >= metaAuxHeaderSize {
				clearInlineEmpty = true
			}
		}
	}

	var (
		walLSN uint64
		walSA  stagedWAL
	)
	if e.hasWAL() || rc != nil {
		if rc != nil {
			walLSN = rc.lsn
		} else {
			payload, encErr := encodeWALUpdateMeta(nowMS, id, patch)
			if encErr != nil {
				freeChunkChain(e.alloc, newMetaAuxH, hint)
				sp.mu.Unlock()
				return encErr
			}
			walSA, err = e.stageWAL(rc, id, payload)
			if err != nil {
				freeChunkChain(e.alloc, newMetaAuxH, hint)
				sp.mu.Unlock()
				return err
			}
			walLSN = walSA.LSN()
		}
	} else if err := e.checkPrimaryWriteEntry(rc, true); err != nil {
		freeChunkChain(e.alloc, newMetaAuxH, hint)
		sp.mu.Unlock()
		return err
	}

	if patch.AuxVersion != nil {
		hdr.AuxVersion = *patch.AuxVersion
	}
	if patch.UserFlagsMask != 0 {
		hdr.UserFlags = (hdr.UserFlags &^ patch.UserFlagsMask) | (patch.UserFlagsVal & patch.UserFlagsMask)
	}
	if patch.StartedAtMS != nil && hdr.Flags&hdrFlagStartedAtSet == 0 {
		hdr.StartedAtMS = *patch.StartedAtMS
		hdr.Flags |= hdrFlagStartedAtSet
	}
	if patch.ReplaceBody {
		if inlineMeta != nil {
			copy(headChunk[hotRunHeaderSize:hotRunHeaderSize+len(inlineMeta)], inlineMeta)
		} else if clearInlineEmpty {
			headChunk[hotRunHeaderSize] = metaAuxVersion
			clear(headChunk[hotRunHeaderSize+1 : hotRunHeaderSize+metaAuxHeaderSize])
		} else {
			freeChunkChain(e.alloc, oldMetaAuxH, hint)
			hdr.MetaAuxHandle = newMetaAuxH
		}
	}
	hdr.LastTouchSec = nowSec
	hdr.encode(headChunk)

	bumpGeneration(ent)
	if walLSN > 0 {
		e.recordFirstUnflushedLSNLocked(sp, slot, ent, walLSN, hint)
		e.recordInFlightLSNLocked(rc, sp, slot, ent, walLSN, hint)
	}
	sp.mu.Unlock()
	return e.finishWAL(ctx, rc, walSA, &mut)
}

// IncrementMetaSize adjusts a live record's MetaSize by delta (signed).
// Missing or deleted records return record.ErrNotFound.
func (e *Engine) IncrementMetaSize(ctx context.Context, id ulid.ULID, delta int64) error {
	rc := e.getReplayCtx(ctx)
	var mut mutationTelemetry
	if rc == nil {
		mut = e.enterMutation(telemetryStripeFor(id))
		defer e.leaveMutation(&mut)
	}
	hint := uint32(e.index.SprigFor(id))
	if rc == nil || !rc.lifecycleLocked {
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
	}
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if err := e.checkPrimaryWriteReady(ctx, rc, hint, true); err != nil {
		return err
	}
	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))
	sp, slot, ent, _, headChunk, _, foundLive, err := e.lockForMutation(ctx, rc, id, hint)
	if err != nil {
		return err
	}
	if !foundLive {
		return record.ErrNotFound
	}

	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		sp.mu.Unlock()
		return err
	}

	var (
		walLSN uint64
		walSA  stagedWAL
	)
	if e.hasWAL() || rc != nil {
		if rc != nil {
			walLSN = rc.lsn
		} else {
			walSA, err = e.stageWAL(rc, id, encodeWALIncrementMetaSize(nowMS, id, delta))
			if err != nil {
				sp.mu.Unlock()
				return err
			}
			walLSN = walSA.LSN()
		}
	} else if err := e.checkPrimaryWriteEntry(rc, true); err != nil {
		sp.mu.Unlock()
		return err
	}

	hdr.MetadataSize += delta
	hdr.LastTouchSec = nowSec
	hdr.encode(headChunk)

	bumpGeneration(ent)
	if walLSN > 0 {
		e.recordFirstUnflushedLSNLocked(sp, slot, ent, walLSN, hint)
		e.recordInFlightLSNLocked(rc, sp, slot, ent, walLSN, hint)
	}
	sp.mu.Unlock()
	return e.finishWAL(ctx, rc, walSA, &mut)
}

// --- Items & Pending ---

func (e *Engine) AppendItem(ctx context.Context, req record.AppendItemReq) (record.AppendItemResult, error) {
	rc := e.getReplayCtx(ctx)
	var mut mutationTelemetry
	if rc == nil {
		mut = e.enterMutation(telemetryStripeFor(req.ID))
		defer e.leaveMutation(&mut)
	}
	hint := uint32(e.index.SprigFor(req.ID))
	if rc == nil || !rc.lifecycleLocked {
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
	}
	if e.closed.Load() {
		return record.AppendItemResult{}, ErrEngineClosed
	}
	if err := e.checkPrimaryWriteReady(ctx, rc, hint, true); err != nil {
		return record.AppendItemResult{}, err
	}
	hasPending, err := e.saveStepLocked(ctx, req.ID, req.ItemID, req.Data, req.MetaSizeDelta, req.Tag, hint, &mut)
	return record.AppendItemResult{HasPending: hasPending}, err
}

func (e *Engine) saveStepLocked(ctx context.Context, id ulid.ULID, stepID string, data []byte, metaSizeDelta int64, itemTag string, hint uint32, mut *mutationTelemetry) (bool, error) {
	rc := e.getReplayCtx(ctx)
	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))

	var (
		checkedColdLoc cold.ColdLoc
		coldStepFound  bool
		coldStepData   []byte
		coldInputFound bool
		coldInputLen   int
	)

	for {
		sp, slot, ent, _, headChunk, coldLoc, foundLive, err := e.lockForMutation(ctx, rc, id, hint)
		if err != nil {
			return false, err
		}
		if !foundLive {
			return false, record.ErrNotFound
		}

		hdr, err := decodeHotRunHeader(headChunk)
		if err != nil {
			sp.mu.Unlock()
			return false, err
		}

		// Check DRAM (hot or delta) first. Compare bytes BEFORE unlocking sp.mu
		// because existingData points directly into off-heap slab memory that a
		// concurrent Delete or FlushRun could immediately free/poison/reuse.
		if existingData, exists, err := e.lookupStepDataLocked(headChunk, &hdr, stepID, hint); err != nil {
			sp.mu.Unlock()
			return false, err
		} else if exists {
			if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
				return false, wErr
			} else if waited {
				continue
			}
			hasPending := hdr.PendingCount > 0
			equal := bytes.Equal(existingData, data)
			sp.mu.Unlock()
			if equal {
				return hasPending, record.ErrIdempotentItem
			}
			return false, record.ErrDuplicateItem
		}

		// For TierColdWithHotDelta, verify stepID against immutable cold base
		// OUTSIDE sp.mu so sprig locks are never held across cold Preads.
		if coldLoc.IsZero() {
			coldStepFound = false
			coldStepData = nil
			coldInputFound = false
			coldInputLen = 0
		} else if coldLoc != checkedColdLoc {
			hasColdStepInputs := hdr.Flags&hdrFlagColdHasStepInputs != 0
			sp.mu.Unlock()

			coldSteps, rErr := e.coldReadStepsWithIDs(coldLoc, []string{stepID})
			if rErr != nil {
				if errors.Is(rErr, cold.ErrInvalidColdLoc) {
					if rErr = e.coldLocRetryErr(); rErr == nil {
						continue
					}
				}
				return false, rErr
			}
			coldStepFound = false
			coldStepData = nil
			for _, cs := range coldSteps {
				if cs.ID == stepID {
					coldStepFound = true
					coldStepData = cs.Data
					break
				}
			}
			coldInputFound = false
			coldInputLen = 0
			if !coldStepFound && hasColdStepInputs {
				inLen, hasIn, inErr := e.loadColdStepInputLen(coldLoc, stepID)
				if inErr != nil {
					if errors.Is(inErr, cold.ErrInvalidColdLoc) {
						if inErr = e.coldLocRetryErr(); inErr == nil {
							continue
						}
					}
					return false, inErr
				}
				coldInputFound = hasIn
				coldInputLen = inLen
			}
			checkedColdLoc = coldLoc
			continue
		}

		if !coldLoc.IsZero() && coldStepFound {
			if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
				return false, wErr
			} else if waited {
				continue
			}
			hasPending := hdr.PendingCount > 0
			sp.mu.Unlock()
			if bytes.Equal(coldStepData, data) {
				return hasPending, record.ErrIdempotentItem
			}
			return false, record.ErrDuplicateItem
		}

		// Read step input length BEFORE mutating so any corruption error leaves the run untouched.
		deltaSize := int64(len(data))
		if !coldLoc.IsZero() {
			if coldInputFound {
				deltaSize -= int64(coldInputLen)
			}
		} else if hdr.StepInputsHandle != InvalidHandle {
			prevInLen, hadInput, err := lookupStepInputLen(e.alloc, hdr.StepInputsHandle, stepID, hint)
			if err != nil {
				sp.mu.Unlock()
				return false, err
			}
			if hadInput {
				deltaSize -= int64(prevInLen)
			}
		}
		nextStateSize := int64(hdr.StateSize) + deltaSize
		if nextStateSize < 0 {
			nextStateSize = 0
		} else if nextStateSize > math.MaxUint32 {
			if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
				return false, wErr
			} else if waited {
				continue
			}
			sp.mu.Unlock()
			return false, ErrChunkTooLarge
		}

		prepPend, err := e.preparePendingRemovalLocked(headChunk, &hdr, hint, stepID)
		if err != nil {
			sp.mu.Unlock()
			return false, err
		}

		var (
			newInboxH  SlabHandle
			updateTags bool
		)
		if itemTag != "" {
			ist, tagErr := e.loadMailboxLocked(&hdr, hint)
			if tagErr != nil {
				sp.mu.Unlock()
				return false, tagErr
			}
			ist.ItemTags[stepID] = itemTag
			newInboxH, tagErr = e.stageMailboxLocked(ist, hint, rc != nil)
			if tagErr != nil {
				sp.mu.Unlock()
				return false, tagErr
			}
			updateTags = true
		}

		var (
			walLSN uint64
			walSA  stagedWAL
		)
		if e.hasWAL() && rc == nil {
			staged, err := e.stageStepAndStackLocked(headChunk, &hdr, stepID, data, hint, false)
			if err != nil {
				if updateTags {
					freeChunkChain(e.alloc, newInboxH, hint)
				}
				sp.mu.Unlock()
				return false, err
			}
			payload, encErr := encodeWALSaveStep(nowMS, id, stepID, data, metaSizeDelta, itemTag)
			if encErr != nil {
				staged.rollback(e.alloc, &hdr, hint)
				if updateTags {
					freeChunkChain(e.alloc, newInboxH, hint)
				}
				sp.mu.Unlock()
				return false, encErr
			}
			walSA, err = e.stageWAL(rc, id, payload)
			if err != nil {
				staged.rollback(e.alloc, &hdr, hint)
				if updateTags {
					freeChunkChain(e.alloc, newInboxH, hint)
				}
				sp.mu.Unlock()
				return false, err
			}
			walLSN = walSA.LSN()
			staged.commit(e.alloc, hint)
		} else {
			if err := e.checkPrimaryWriteEntry(rc, true); err != nil {
				if updateTags {
					freeChunkChain(e.alloc, newInboxH, hint)
				}
				sp.mu.Unlock()
				return false, err
			}
			if err := e.appendStepAndStackLocked(headChunk, &hdr, stepID, data, hint, rc != nil); err != nil {
				if updateTags {
					freeChunkChain(e.alloc, newInboxH, hint)
				}
				sp.mu.Unlock()
				return false, err
			}
			if rc != nil {
				walLSN = rc.lsn
			}
		}

		if updateTags {
			freeChunkChain(e.alloc, hdr.InboxHandle, hint)
			hdr.InboxHandle = newInboxH
		}
		prepPend.commit(e.alloc, headChunk, &hdr, hint)

		hdr.StateSize = uint32(nextStateSize)
		hdr.StepCount++
		if metaSizeDelta > 0 {
			hdr.MetadataSize += metaSizeDelta
		}
		hdr.LastTouchSec = nowSec
		hdr.encode(headChunk)

		if updateTags {
			ent.SetHasInbox(hdr.InboxHandle != InvalidHandle)
		}
		bumpGeneration(ent)
		if walLSN > 0 {
			e.recordFirstUnflushedLSNLocked(sp, slot, ent, walLSN, hint)
			e.recordInFlightLSNLocked(rc, sp, slot, ent, walLSN, hint)
		}
		hasPending := hdr.PendingCount > 0
		sp.mu.Unlock()
		if err := e.finishWAL(ctx, rc, walSA, mut); err != nil {
			return false, err
		}
		return hasPending, nil
	}
}

func (e *Engine) SetPending(ctx context.Context, id ulid.ULID, pending []string) error {
	rc := e.getReplayCtx(ctx)
	var mut mutationTelemetry
	if rc == nil {
		mut = e.enterMutation(telemetryStripeFor(id))
		defer e.leaveMutation(&mut)
	}
	hint := uint32(e.index.SprigFor(id))
	if rc == nil || !rc.lifecycleLocked {
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
	}
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if err := e.checkPrimaryWriteReady(ctx, rc, hint, true); err != nil {
		return err
	}
	encoded, count, err := encodePendingSet(pending)
	if err != nil {
		return err
	}

	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))
	sp, slot, ent, _, headChunk, _, foundLive, err := e.lockForMutation(ctx, rc, id, hint)
	if err != nil {
		return err
	}
	if !foundLive {
		return nil
	}

	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		sp.mu.Unlock()
		return err
	}

	// Pre-allocate external pending chain if needed BEFORE staging WAL so
	// OOM never writes a phantom WAL record and WAL failure frees newH cleanly.
	var newPendingH SlabHandle
	needExternal := count > 0 && len(encoded) > len(headChunk)-hdr.inlineStepsEnd()
	if needExternal {
		newPendingH, err = writeBlobChain(e.alloc, encoded, hint, rc != nil)
		if err != nil {
			sp.mu.Unlock()
			return err
		}
	}

	var (
		walLSN uint64
		walSA  stagedWAL
	)
	if e.hasWAL() || rc != nil {
		if rc != nil {
			walLSN = rc.lsn
		} else {
			payload, encErr := encodeWALSavePending(nowMS, id, pending)
			if encErr != nil {
				freeChunkChain(e.alloc, newPendingH, hint)
				sp.mu.Unlock()
				return encErr
			}
			walSA, err = e.stageWAL(rc, id, payload)
			if err != nil {
				freeChunkChain(e.alloc, newPendingH, hint)
				sp.mu.Unlock()
				return err
			}
			walLSN = walSA.LSN()
		}
	} else if err := e.checkPrimaryWriteEntry(rc, true); err != nil {
		freeChunkChain(e.alloc, newPendingH, hint)
		sp.mu.Unlock()
		return err
	}

	if count == 0 {
		freeChunkChain(e.alloc, hdr.PendingHandle, hint)
		hdr.PendingHandle = InvalidHandle
		hdr.InlinePendingLen = 0
		hdr.PendingCount = 0
	} else if !needExternal {
		copy(headChunk[len(headChunk)-len(encoded):], encoded)
		freeChunkChain(e.alloc, hdr.PendingHandle, hint)
		hdr.PendingHandle = InvalidHandle
		hdr.InlinePendingLen = uint16(len(encoded))
		hdr.PendingCount = uint16(count)
	} else {
		freeChunkChain(e.alloc, hdr.PendingHandle, hint)
		hdr.PendingHandle = newPendingH
		hdr.InlinePendingLen = 0
		hdr.PendingCount = uint16(count)
	}
	hdr.LastTouchSec = nowSec
	hdr.encode(headChunk)

	bumpGeneration(ent)
	if walLSN > 0 {
		e.recordFirstUnflushedLSNLocked(sp, slot, ent, walLSN, hint)
		e.recordInFlightLSNLocked(rc, sp, slot, ent, walLSN, hint)
	}
	sp.mu.Unlock()
	return e.finishWAL(ctx, rc, walSA, &mut)
}

// migrateIdem lists the opaque keys that the local TTL key table maps to a
// record as live entries when ReplaceIfExists replaces the record.
type migrateIdem struct {
	prevKeys    []prevKeyPair
	hasLive     bool
	expiresAtMS int64
}

func (m migrateIdem) hdrFlags() uint16 {
	var f uint16
	if m.hasLive {
		f |= hdrFlagHasLiveIdem
	}
	return f
}

func sameGlobalKey(a, b *record.GlobalKeyRef) bool {
	aEmpty := a == nil || a.Key == ""
	bEmpty := b == nil || b.Key == ""
	if aEmpty && bEmpty {
		return true
	}
	if aEmpty || bEmpty {
		return false
	}
	return a.Namespace == b.Namespace && a.Key == b.Key
}

func containsGlobalKey(keys []record.GlobalKeyRef, target record.GlobalKeyRef) bool {
	for _, k := range keys {
		if k.Namespace == target.Namespace && k.Key == target.Key {
			return true
		}
	}
	return false
}

// buildMigrateIdem carries forward outgoing global keys and IdemExpiresAtMS
// across ReplaceIfExists migrations so deleting a migrated run still emits
// global key tombstones for all previous global keys to ShardKindIdem.
func buildMigrateIdem(info runIdemInfo, newGlobalKey *record.GlobalKeyRef, nowMS int64, keyTTL time.Duration) migrateIdem {
	var out migrateIdem
	if info.idemExpiresAtMS > nowMS {
		out.expiresAtMS = info.idemExpiresAtMS
		var seenGlobals []record.GlobalKeyRef
		addPrevGlobal := func(gk *record.GlobalKeyRef) {
			if gk == nil || gk.Key == "" || sameGlobalKey(gk, newGlobalKey) || containsGlobalKey(seenGlobals, *gk) {
				return
			}
			cp := *gk
			seenGlobals = append(seenGlobals, cp)
			out.prevKeys = append(out.prevKeys, prevKeyPair{Global: &cp})
		}
		addPrevGlobal(info.globalKey)
		for _, pk := range info.prevKeys {
			addPrevGlobal(pk.Global)
		}
	}
	if newGlobalKey != nil && newGlobalKey.Key != "" {
		if freshExp := nowMS + keyTTL.Milliseconds(); freshExp > out.expiresAtMS {
			out.expiresAtMS = freshExp
		}
	}
	return out
}

// migrateInternal replaces a record's full snapshot. During WAL replay, idem
// comes from RecMigrateRun; otherwise it is derived from the existing record's
// global key metadata.
func (e *Engine) migrateInternal(
	ctx context.Context,
	req record.CreateRecordReq,
	idem migrateIdem,
) error {
	id := req.ID
	if id == (ulid.ULID{}) {
		id = req.Meta.ID
	}
	req.ID = id
	req.Meta.ID = id

	rc := e.getReplayCtx(ctx)
	var mut mutationTelemetry
	if rc == nil {
		mut = e.enterMutation(telemetryStripeFor(id))
		defer e.leaveMutation(&mut)
	}
	var (
		oldHandle       SlabHandle
		oldColdLoc      cold.ColdLoc
		oldColdGen      uint32
		oldGen          uint32
		walSA           stagedWAL
		walLSN          uint64
		hasHook         bool
		inFlightColdDel bool
	)

	hint := uint32(e.index.SprigFor(id))
	lifecycleLocked := rc != nil && rc.lifecycleLocked
	if !lifecycleLocked {
		e.lifecycleMu.RLock(hint)
	}
	if e.closed.Load() {
		if !lifecycleLocked {
			e.lifecycleMu.RUnlock(hint)
		}
		return ErrEngineClosed
	}
	if err := e.checkPrimaryWriteReady(ctx, rc, hint, true); err != nil {
		if !lifecycleLocked {
			e.lifecycleMu.RUnlock(hint)
		}
		return err
	}
	unlockMigrate := func() {
		if !lifecycleLocked {
			e.lifecycleMu.RUnlock(hint)
		}
	}
	hasHook = rc == nil && e.hasReclaimHook()
	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))

	evts := req.Events
	if evts == nil {
		evts = [][]byte{}
	}
	normEventSize := req.EventSize
	if normEventSize <= 0 {
		for _, raw := range evts {
			normEventSize += len(raw)
		}
	}
	if uint64(normEventSize) > math.MaxUint32 {
		unlockMigrate()
		return ErrChunkTooLarge
	}
	encodedEvents, err := encodeEvents(evts)
	if err != nil {
		unlockMigrate()
		return err
	}

	var itemInputs map[string][]byte
	if len(req.ItemInputs) > 0 {
		itemInputs = make(map[string][]byte, len(req.ItemInputs))
		for _, it := range req.ItemInputs {
			itemInputs[it.ID] = it.Data
		}
	}
	var encodedStepInputs []byte
	if len(itemInputs) > 0 {
		encodedStepInputs, err = encodeStepInputs(itemInputs)
		if err != nil {
			unlockMigrate()
			return err
		}
	}
	var encodedPending []byte
	var pendingCount int
	if len(req.Pending) > 0 {
		encodedPending, pendingCount, err = encodePendingSet(req.Pending)
		if err != nil {
			unlockMigrate()
			return err
		}
	}

	itemsMap := make(map[string][]byte, len(req.Items))
	var itemTags map[string]string
	for _, it := range req.Items {
		itemsMap[it.ID] = it.Data
		if it.Tag != "" {
			if itemTags == nil {
				itemTags = make(map[string]string)
			}
			itemTags[it.ID] = it.Tag
		}
	}

	// Preserve non-zero migrated metrics, falling back to computed values only
	// when zero and data is non-empty.
	computedStateSize := int64(normEventSize)
	for k, v := range itemInputs {
		if _, hasOut := itemsMap[k]; !hasOut {
			computedStateSize += int64(len(v))
		}
	}
	for _, v := range itemsMap {
		computedStateSize += int64(len(v))
	}

	eventSize := int64(req.Meta.EventSize)
	if eventSize == 0 && len(evts) > 0 {
		eventSize = int64(normEventSize)
	}
	stepCount := int64(req.Meta.StepCount)
	if stepCount == 0 && len(itemsMap) > 0 {
		stepCount = int64(len(itemsMap))
	}
	stateSize := int64(req.Meta.StateSize)
	if stateSize == 0 && (len(evts) > 0 || len(itemsMap) > 0 || len(itemInputs) > 0) {
		stateSize = computedStateSize
	}
	if eventSize < 0 || eventSize > math.MaxUint32 ||
		stepCount < 0 || stepCount > math.MaxUint32 ||
		stateSize < 0 || stateSize > math.MaxUint32 {
		unlockMigrate()
		return fmt.Errorf("engine: migrate metrics out of uint32 bounds")
	}

	var newLocalKeyBuf [4]record.Key128
	newLocalKeys := dedupLocalKeys(newLocalKeyBuf[:0], req.Keys.LocalKeys)
	var (
		info          runIdemInfo
		isLive        bool
		peekedColdLoc cold.ColdLoc
	)
	peekRun := func() error {
		info, isLive, peekedColdLoc = runIdemInfo{}, false, 0
		sp, bi, ok := e.index.tryRLockSprig(id)
		if !ok {
			return ErrEngineClosed
		}
		_, ent, found := sp.findLocked(bi, id)
		if !found || !ent.IsLive() {
			sp.mu.RUnlock()
			return nil
		}
		isLive = true
		if ent.TierState() != TierCold {
			if cur, err := e.extractIdemInfoForEntryLocked(ent, hint); err == nil {
				info = cur
			}
			sp.mu.RUnlock()
			return nil
		}
		loc := e.slotColdLocLocked(ent, hint)
		sp.mu.RUnlock()
		cur, err := e.extractIdemInfoFromCold(loc)
		if err != nil && !errors.Is(err, cold.ErrInvalidColdLoc) {
			return err
		}
		info, peekedColdLoc = cur, loc
		return nil
	}
	if rc == nil {
		if err := peekRun(); err != nil {
			unlockMigrate()
			return err
		}
	}

	for {
		if rc == nil {
			idem = buildMigrateIdem(info, req.Keys.GlobalKey, nowMS, e.keyTTL)
		}

		metaAux, err := encodeMetaAux(req.Meta.Body, metaAuxKeys{
			LocalKeys:       newLocalKeys,
			GlobalKey:       req.Keys.GlobalKey,
			PrevKeys:        idem.prevKeys,
			IdemExpiresAtMS: idem.expiresAtMS,
		})
		if err != nil {
			unlockMigrate()
			return err
		}

		forceAlloc := rc != nil
		headH, headChunk, err := allocClassHint(e.alloc, 0, hint, forceAlloc)
		if err != nil {
			unlockMigrate()
			return err
		}
		hdr := hotRunHeader{
			Flags:        hdrFlagMigrated | idem.hdrFlags(),
			UserFlags:    req.Meta.UserFlags,
			RunID:        id,
			AuxVersion:   req.Meta.AuxVersion,
			MetadataSize: req.Meta.MetaSize,
			EventSize:    uint32(eventSize),
			StateSize:    uint32(stateSize),
			StepCount:    uint32(stepCount),
		}
		if req.Meta.StartedAtSet {
			hdr.StartedAtMS = req.Meta.StartedAtMS
			hdr.Flags |= hdrFlagStartedAtSet
		}

		abortBuild := func(err error) error {
			hdr.encode(headChunk)
			freeRunChunks(e.alloc, headH, hint)
			unlockMigrate()
			return err
		}

		inlineOff := hotRunHeaderSize
		if len(metaAux) > 0 {
			if len(metaAux) <= headChunkInlineCap {
				copy(headChunk[inlineOff:inlineOff+len(metaAux)], metaAux)
				hdr.InlineMetaAuxLen = uint16(len(metaAux))
				inlineOff += len(metaAux)
			} else {
				mh, err := writeBlobChain(e.alloc, metaAux, hint, forceAlloc)
				if err != nil {
					return abortBuild(err)
				}
				hdr.MetaAuxHandle = mh
			}
		}
		if len(encodedEvents) > 0 {
			remInline := (4 << 10) - inlineOff
			if len(encodedEvents) <= remInline {
				copy(headChunk[inlineOff:inlineOff+len(encodedEvents)], encodedEvents)
				hdr.InlineEventsLen = uint16(len(encodedEvents))
			} else {
				eh, err := writeBlobChain(e.alloc, encodedEvents, hint, forceAlloc)
				if err != nil {
					return abortBuild(err)
				}
				hdr.EventsHandle = eh
			}
		}

		if len(encodedStepInputs) > 0 {
			sih, err := writeBlobChain(e.alloc, encodedStepInputs, hint, forceAlloc)
			if err != nil {
				return abortBuild(err)
			}
			hdr.StepInputsHandle = sih
		}

		canInlineSteps := len(itemsMap) > 0 && len(itemsMap) == len(req.Order) && len(itemsMap) <= inlineMaxSteps
		if canInlineSteps {
			seen := make(map[string]struct{}, len(req.Order))
			totalFrames := 0
			avail := len(headChunk) - hdr.inlineStepsEnd()
			for _, sid := range req.Order {
				raw, ok := itemsMap[sid]
				if !ok || len(sid) > math.MaxUint16 {
					canInlineSteps = false
					break
				}
				if _, dup := seen[sid]; dup {
					canInlineSteps = false
					break
				}
				seen[sid] = struct{}{}
				fLen := stepFrameSize(sid, raw)
				if totalFrames+fLen > avail {
					canInlineSteps = false
					break
				}
				totalFrames += fLen
			}
		}

		if canInlineSteps {
			for _, sid := range req.Order {
				fitted, err := appendInlineStep(headChunk, &hdr, sid, itemsMap[sid])
				if err != nil {
					return abortBuild(err)
				}
				if !fitted {
					return abortBuild(ErrCorruptFrame)
				}
			}
		} else {
			if len(itemsMap) > 0 {
				dirH, dirCap, _, _, err := prepareStepDirCapacity(e.alloc, &hdr, len(itemsMap), hint, forceAlloc)
				if err != nil {
					return abortBuild(err)
				}
				hdr.StepDirHandle = dirH
				hdr.StepDirCap = dirCap

				written := make(map[string]struct{}, len(itemsMap))
				for stackIdx, sid := range req.Order {
					raw, ok := itemsMap[sid]
					if !ok {
						continue
					}
					if _, dup := written[sid]; dup {
						continue
					}
					written[sid] = struct{}{}
					sh, off, fLen, err := appendFramedStep(e.alloc, &hdr, sid, raw, hint, forceAlloc)
					if err != nil {
						return abortBuild(err)
					}
					if _, err := stepDirInsertInto(e.alloc, hdr.StepDirHandle, hdr.StepDirCap, stepDirEntry{
						Hash:       stepIDHash(sid),
						Handle:     sh,
						Offset:     off,
						FrameLen:   fLen,
						StackIndex: uint32(stackIdx),
					}, hint); err != nil {
						return abortBuild(err)
					}
					hdr.StepDirCount++
				}
				if len(written) < len(itemsMap) {
					extra := make([]string, 0, len(itemsMap)-len(written))
					for sid := range itemsMap {
						if _, ok := written[sid]; !ok {
							extra = append(extra, sid)
						}
					}
					sort.Strings(extra)
					for _, sid := range extra {
						raw := itemsMap[sid]
						sh, off, fLen, err := appendFramedStep(e.alloc, &hdr, sid, raw, hint, forceAlloc)
						if err != nil {
							return abortBuild(err)
						}
						if _, err := stepDirInsertInto(e.alloc, hdr.StepDirHandle, hdr.StepDirCap, stepDirEntry{
							Hash:       stepIDHash(sid),
							Handle:     sh,
							Offset:     off,
							FrameLen:   fLen,
							StackIndex: math.MaxUint32,
						}, hint); err != nil {
							return abortBuild(err)
						}
						hdr.StepDirCount++
					}
				}
			}
			for _, sid := range req.Order {
				if err := appendStackID(e.alloc, &hdr, sid, hint, forceAlloc); err != nil {
					return abortBuild(err)
				}
			}
		}

		if len(encodedPending) > 0 {
			if avail := len(headChunk) - hdr.inlineStepsEnd(); len(encodedPending) <= avail {
				copy(headChunk[len(headChunk)-len(encodedPending):], encodedPending)
				hdr.InlinePendingLen = uint16(len(encodedPending))
				hdr.PendingCount = uint16(pendingCount)
			} else {
				ph, err := writeBlobChain(e.alloc, encodedPending, hint, forceAlloc)
				if err != nil {
					return abortBuild(err)
				}
				hdr.PendingHandle = ph
				hdr.PendingCount = uint16(pendingCount)
			}
		}

		if len(req.SubRecords) > 0 {
			sortedSubs := make([]record.SubRecord, len(req.SubRecords))
			copy(sortedSubs, req.SubRecords)
			sort.Slice(sortedSubs, func(i, j int) bool { return sortedSubs[i].Key < sortedSubs[j].Key })
			stored := make([]storedSubRecord, 0, len(sortedSubs))
			var agg uint64
			for _, sr := range sortedSubs {
				var pH SlabHandle
				if len(sr.Payload) > 0 {
					var err error
					pH, err = writeBlobChain(e.alloc, sr.Payload, hint, forceAlloc)
					if err != nil {
						for _, prev := range stored {
							freeChunkChain(e.alloc, prev.PayloadHandle, hint)
						}
						return abortBuild(err)
					}
				}
				agg += uint64(len(sr.Payload))
				if agg > math.MaxUint32 {
					freeChunkChain(e.alloc, pH, hint)
					for _, prev := range stored {
						freeChunkChain(e.alloc, prev.PayloadHandle, hint)
					}
					return abortBuild(ErrChunkTooLarge)
				}
				var metaCopy []byte
				hasMeta := len(sr.Meta) > 0
				if hasMeta {
					metaCopy = append([]byte(nil), sr.Meta...)
				}
				stored = append(stored, storedSubRecord{
					Label:         sr.Label,
					Key:           sr.Key,
					Status:        sr.Status,
					PayloadLen:    uint32(len(sr.Payload)),
					PayloadHandle: pH,
					HasMeta:       hasMeta,
					Meta:          metaCopy,
				})
			}
			encSubs, err := encodeStoredSubRecords(stored)
			if err != nil {
				for _, prev := range stored {
					freeChunkChain(e.alloc, prev.PayloadHandle, hint)
				}
				return abortBuild(err)
			}
			dh, err := writeBlobChain(e.alloc, encSubs, hint, forceAlloc)
			if err != nil {
				for _, prev := range stored {
					freeChunkChain(e.alloc, prev.PayloadHandle, hint)
				}
				return abortBuild(err)
			}
			hdr.DefersHandle = dh
			hdr.DeferCount = uint16(len(stored))
			hdr.DeferAggBytes = uint32(agg)
		}

		if len(req.MailboxWaits.Waits) > 0 || len(req.MailboxWaits.Closed) > 0 || len(req.MailboxWaits.Answered) > 0 || len(itemTags) > 0 {
			ist := newStoredMailboxState()
			for _, w := range req.MailboxWaits.Waits {
				ist.Waits[w.Mailbox] = cloneMailboxWait(w)
			}
			for _, mb := range req.MailboxWaits.Closed {
				ist.Closed[mb] = "1"
			}
			for _, a := range req.MailboxWaits.Answered {
				ist.Answered[mailboxAnswerKey(a.Mailbox, a.WaitID)] = a
			}
			for k, v := range itemTags {
				if v != "" {
					ist.ItemTags[k] = v
				}
			}
			encMailbox, err := encodeMailboxState(ist)
			if err != nil {
				return abortBuild(err)
			}
			ih, err := writeBlobChain(e.alloc, encMailbox, hint, forceAlloc)
			if err != nil {
				return abortBuild(err)
			}
			hdr.InboxHandle = ih
		}

		hdr.encode(headChunk)

		sp, bi, ok := e.index.tryLockSprig(id)
		if !ok {
			return abortBuild(ErrEngineClosed)
		}
		slot, ent, found := sp.findLocked(bi, id)
		if found && ent.TierState() == TierFlushing {
			epoch := e.flushEpoch.Load()
			sp.mu.Unlock()
			freeRunChunks(e.alloc, headH, hint)
			e.waitFlushEpoch(epoch)
			continue
		}
		if rc == nil {
			changed := (found && ent.IsLive()) != isLive
			if !changed && isLive {
				if ent.TierState() == TierCold {
					changed = e.slotColdLocLocked(ent, hint) != peekedColdLoc
				} else if cur, err := e.extractIdemInfoForEntryLocked(ent, hint); err == nil {
					changed = !runIdemInfoKeysEqual(cur, info)
				}
			}
			if changed {
				sp.mu.Unlock()
				freeRunChunks(e.alloc, headH, hint)
				if err := peekRun(); err != nil {
					unlockMigrate()
					return err
				}
				continue
			}
		}
		if found {
			nextGen := e.nextGenAboveColdTombstones(rc, id, ent.Generation)

			walLSN = 0
			if e.hasWAL() || rc != nil {
				if rc != nil {
					walLSN = rc.lsn
				} else {
					payload, encErr := encodeWALMigrateRun(nowMS, req, metaAux, encodedEvents, encodedStepInputs, idem.hdrFlags(), nextGen)
					if encErr != nil {
						sp.mu.Unlock()
						return abortBuild(encErr)
					}
					walSA, err = e.stageWAL(rc, id, payload)
					if err != nil {
						sp.mu.Unlock()
						return abortBuild(err)
					}
					walLSN = walSA.LSN()
				}
			} else if err := e.checkPrimaryWriteEntry(rc, true); err != nil {
				sp.mu.Unlock()
				return abortBuild(err)
			}

			wasLive := ent.IsLive()
			prevFirstUnflushed := e.slotFirstUnflushedLSNLocked(sp, slot, ent, hint)
			prevDeleteLSN := sp.tombMetaLocked(slot).DeleteLSN
			if wasLive {
				oldHandle = SlabHandle(ent.HotHandle())
				oldColdLoc = e.slotColdLocLocked(ent, hint)
				oldColdGen = e.slotColdBlockVerLocked(sp, slot, ent, hint)
				if oldColdGen == 0 {
					oldColdGen = ent.Generation
				}
				if !oldColdLoc.IsZero() && e.cold != nil {
					e.recordUnpersistedColdDelete(id, walLSN, oldColdGen)
					inFlightColdDel = true
					e.inFlightColdDeletes.Add(1)
				}
			} else if ent.TierState() == TierTombstone {
				sp.unlinkTombstoneLocked(slot)
				sp.liveCount.Store(sp.liveCount.Load() + 1)
			}
			firstLSN := walLSN
			if prevFirstUnflushed > 0 && prevFirstUnflushed < walLSN &&
				(wasLive || prevDeleteLSN > e.CommittedLSN()) &&
				(rc == nil || rc.skipTombFlush && e.isCommitTracking() && walLSN > e.CommittedLSN()) {
				firstLSN = prevFirstUnflushed
			}
			sp.clearTombMetaLocked(slot)
			sp.clearColdVerOverrideLocked(slot, ent)
			ent.SetHotHandle(uint64(headH))
			ent.Generation = nextGen
			oldGen = ent.Generation
			ent.SetTierState(TierHot)
			ent.SetHasInbox(hdr.InboxHandle != InvalidHandle)
			ent.SetColdTombState(0)
			sp.markHotLocked(slot)
			setHotHeadLastTouchSec(headChunk, nowSec)
			setHotHeadFirstUnflushedLSN(headChunk, firstLSN)
			setHotHeadLastMutLSN(headChunk, walLSN)
			setHotHeadInFlightLSN(headChunk, walLSN)
		} else {
			allowOverdraft := rc != nil
			newSlot, deltaBytes, overdraftBytes, err := sp.allocSlotLockedWithOverdraft(nowSec, e.index.tombstoneTTLSec, allowOverdraft)
			if err != nil {
				sp.mu.Unlock()
				return abortBuild(err)
			}

			nextGen := e.nextGenAboveColdTombstones(rc, id, 0)
			abortNew := func(err error) error {
				sp.pushFreeSlotLocked(newSlot)
				sp.mu.Unlock()
				e.warnRunIndexOverdraft(deltaBytes, overdraftBytes)
				return abortBuild(err)
			}

			walLSN = 0
			if e.hasWAL() || rc != nil {
				if rc != nil {
					walLSN = rc.lsn
				} else {
					payload, encErr := encodeWALMigrateRun(nowMS, req, metaAux, encodedEvents, encodedStepInputs, idem.hdrFlags(), nextGen)
					if encErr != nil {
						return abortNew(encErr)
					}
					walSA, err = e.stageWAL(rc, id, payload)
					if err != nil {
						return abortNew(err)
					}
					walLSN = walSA.LSN()
				}
			} else if err := e.checkPrimaryWriteEntry(rc, true); err != nil {
				return abortNew(err)
			}

			sp.insertNewLocked(bi, newSlot, makeRunIndexEntry(id, uint64(headH), nextGen, TierHot, hdr.InboxHandle != InvalidHandle))
			setHotHeadLastTouchSec(headChunk, nowSec)
			setHotHeadFirstUnflushedLSN(headChunk, walLSN)
			setHotHeadLastMutLSN(headChunk, walLSN)
			setHotHeadInFlightLSN(headChunk, walLSN)
			sp.liveCount.Store(sp.liveCount.Load() + 1)
			sp.mu.Unlock()
			e.warnRunIndexOverdraft(deltaBytes, overdraftBytes)
			break
		}
		sp.mu.Unlock()
		break
	}

	preFinishAlloc := e.alloc
	waitErr := e.finishWAL(ctx, rc, walSA, &mut)
	sameGeneration := !e.closed.Load() && e.alloc == preFinishAlloc
	if waitErr == nil && rc == nil && walLSN > 0 && sameGeneration {
		if sp, bi, ok := e.index.tryLockSprig(id); ok {
			if slot, ent, found := sp.findLocked(bi, id); found && ent.IsLive() {
				if flsn := e.slotFirstUnflushedLSNLocked(sp, slot, ent, hint); flsn > 0 && flsn < walLSN {
					e.setSlotFirstUnflushedLSNLocked(sp, slot, ent, walLSN, hint)
				}
			}
			sp.mu.Unlock()
		}
	}

	if oldHandle != InvalidHandle && !hasHook && sameGeneration {
		freeRunChunks(e.alloc, oldHandle, hint)
	}
	var (
		coldDelErr error
		waitTombs  bool
	)
	if !oldColdLoc.IsZero() && e.cold != nil && sameGeneration {
		ambiguousWaitErr := waitErr != nil && !e.closed.Load() &&
			(errors.Is(waitErr, ErrMutationOutcomeUnknown) ||
				errors.Is(waitErr, context.Canceled) ||
				errors.Is(waitErr, context.DeadlineExceeded))
		deferUntilCommit := (waitErr == nil && e.isCommitTracking() && walLSN > e.CommittedLSN()) ||
			(ambiguousWaitErr && (e.isFenced() || (e.isCommitTracking() && walLSN > e.CommittedLSN()) || walLSN > e.shardDurableLSN()))
		switch {
		case deferUntilCommit:
			e.deferColdDeleteUntilCommit(id, oldColdGen, oldColdLoc, walLSN)
		case waitErr == nil || ambiguousWaitErr:
			_, flushed, cErr := e.cold.DeleteRunWithLSN(id, oldColdGen, oldColdLoc, walLSN)
			if len(flushed) > 0 {
				if maxTombLSN := e.clearFlushedColdDeletes(flushed); maxTombLSN > 0 {
					advanceAtomicMax(&e.coldMaxFlushedLSN, maxTombLSN)
				}
			}
			if cErr != nil {
				e.recordEngineOpError(cErr)
				e.deferColdDeleteUntilCommit(id, oldColdGen, oldColdLoc, walLSN)
				if waitErr == nil {
					coldDelErr = cErr
				}
			} else {
				e.markQueuedColdDelete(id, oldColdGen)
				if waitErr == nil {
					waitTombs, coldDelErr = e.queuedColdTombstone(rc)
				}
			}
		default:
			e.clearUnpersistedColdDelete(id, oldColdGen, walLSN)
		}
	}
	if inFlightColdDel {
		e.inFlightColdDeletes.Add(-1)
		e.notifyColdDeleteDone()
	}
	unlockMigrate()
	if waitTombs {
		e.waitTombFlushPass()
	}

	if oldHandle != InvalidHandle && hasHook && sameGeneration {
		e.invokeReclaimHook(preFinishAlloc, hint, id, oldGen, walLSN, oldHandle)
	}
	if waitErr != nil {
		return waitErr
	}
	return coldDelErr
}

// --- Selective item reads & collision snapshot helpers ---

func (e *Engine) LoadItemsByID(ctx context.Context, id ulid.ULID, itemIDs []string) (map[string][]byte, error) {
	if err := e.checkReadEntry(); err != nil {
		return nil, err
	}
	hint := uint32(e.index.SprigFor(id))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if err := e.checkReadEntry(); err != nil {
		return nil, err
	}
	out := make(map[string][]byte)
	if len(itemIDs) == 0 {
		return out, nil
	}
	for {
		clear(out)
		sp, bi, ok := e.index.tryRLockSprig(id)
		if !ok {
			return nil, ErrEngineClosed
		}
		slot, ent, found := sp.findLocked(bi, id)
		if waited, err := e.waitSlotCommitted(ctx, hint, sp, slot, found, id); err != nil {
			return nil, err
		} else if waited {
			continue
		}
		if !found || !ent.IsLive() {
			sp.mu.RUnlock()
			return out, nil
		}
		tier := ent.TierState()
		coldLoc := e.slotColdLocLocked(ent, hint)
		if tier == TierHot || (tier == TierFlushing && coldLoc.IsZero()) {
			_, headChunk, err := e.hotHeadLocked(ent, hint)
			if err != nil {
				sp.mu.RUnlock()
				return nil, err
			}
			hdr, err := decodeHotRunHeader(headChunk)
			if err != nil {
				sp.mu.RUnlock()
				return nil, err
			}
			for _, sid := range itemIDs {
				data, exists, err := e.lookupStepDataLocked(headChunk, &hdr, sid, hint)
				if err != nil {
					sp.mu.RUnlock()
					return nil, err
				}
				if !exists {
					continue
				}
				cp := make([]byte, len(data))
				copy(cp, data)
				out[sid] = cp
			}
			sp.mu.RUnlock()
			return out, nil
		}
		if tier == TierCold {
			sp.mu.RUnlock()
			res, err := e.loadColdStepsWithIDs(coldLoc, itemIDs)
			if errors.Is(err, cold.ErrInvalidColdLoc) {
				if err = e.coldLocRetryErr(); err == nil {
					continue
				}
			}
			return res, err
		}
		// TierColdWithHotDelta: check DRAM delta first, then query cold for any missing IDs.
		_, headChunk, err := e.hotHeadLocked(ent, hint)
		if err != nil {
			sp.mu.RUnlock()
			return nil, err
		}
		hdr, err := decodeHotRunHeader(headChunk)
		if err != nil {
			sp.mu.RUnlock()
			return nil, err
		}
		var missing []string
		for _, sid := range itemIDs {
			data, exists, err := e.lookupStepDataLocked(headChunk, &hdr, sid, hint)
			if err != nil {
				sp.mu.RUnlock()
				return nil, err
			}
			if exists {
				cp := make([]byte, len(data))
				copy(cp, data)
				out[sid] = cp
			} else {
				missing = append(missing, sid)
			}
		}
		sp.mu.RUnlock()
		if len(missing) == 0 {
			return out, nil
		}
		coldRes, err := e.loadColdStepsWithIDs(coldLoc, missing)
		if errors.Is(err, cold.ErrInvalidColdLoc) {
			if err = e.coldLocRetryErr(); err == nil {
				continue
			}
		}
		if err != nil {
			return nil, err
		}
		for k, v := range coldRes {
			out[k] = v
		}
		return out, nil
	}
}

func (e *Engine) loadStateSectionsUnlocked(ctx context.Context, rc *replayCtx, runID ulid.ULID, hint uint32) (record.RecordSections, error) {
	const stateMask = record.SectionMeta | record.SectionOrder | record.SectionEvents | record.SectionItems
	for {
		sp, bi, ok := e.index.tryRLockSprig(runID)
		if !ok {
			return record.RecordSections{}, ErrEngineClosed
		}
		slot, ent, found := sp.findLocked(bi, runID)
		if rc == nil {
			if waited, err := e.waitSlotCommitted(ctx, hint, sp, slot, found, runID); err != nil {
				return record.RecordSections{}, err
			} else if waited {
				if e.isFenced() {
					return record.RecordSections{}, ErrFenced
				}
				continue
			}
		}
		if !found || !ent.IsLive() {
			sp.mu.RUnlock()
			return record.RecordSections{}, record.ErrNotFound
		}
		tier := ent.TierState()
		coldLoc := e.slotColdLocLocked(ent, hint)
		if tier == TierHot || (tier == TierFlushing && coldLoc.IsZero()) {
			sec, err := e.buildStateSectionsForEntryLocked(ent, hint)
			sp.mu.RUnlock()
			return sec, err
		}
		if tier == TierCold {
			sp.mu.RUnlock()
			sec, err := e.loadColdSections(coldLoc, stateMask, 0)
			if errors.Is(err, cold.ErrInvalidColdLoc) {
				if err = e.coldLocRetryErr(); err == nil {
					continue
				}
			}
			return sec, err
		}
		hotSnap, hasColdStepInputs, err := e.loadHotDeltaSectionsLocked(ent, stateMask, 0, hint)
		sp.mu.RUnlock()
		if err != nil {
			return record.RecordSections{}, err
		}
		coldRun, err := e.coldReadRun(coldLoc)
		if errors.Is(err, cold.ErrInvalidColdLoc) {
			if err = e.coldLocRetryErr(); err == nil {
				continue
			}
		}
		if err != nil {
			return record.RecordSections{}, err
		}
		if err := mergeColdBaseIntoSections(&hotSnap, coldRun, stateMask, hasColdStepInputs); err != nil {
			return record.RecordSections{}, err
		}
		return hotSnap, nil
	}
}

// --- Sub-records ---
// PutSubRecord and SetSubRecordStatus intentionally return
// record.ErrNotFound on missing/deleted runs rather than materializing
// orphan keys.

func (e *Engine) PutSubRecord(ctx context.Context, id ulid.ULID, req record.PutSubRecordReq) error {
	rc := e.getReplayCtx(ctx)
	var mut mutationTelemetry
	if rc == nil {
		mut = e.enterMutation(telemetryStripeFor(id))
		defer e.leaveMutation(&mut)
	}
	hint := uint32(e.index.SprigFor(id))
	if rc == nil || !rc.lifecycleLocked {
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
	}
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if err := e.checkPrimaryWriteReady(ctx, rc, hint, true); err != nil {
		return err
	}
	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))
	rec := req.Record
	var (
		sp        *indexSprig
		slot      uint32
		ent       *RunIndexEntry
		headChunk []byte
		hdr       hotRunHeader
		subs      []storedSubRecord
	)
	for {
		var (
			foundLive bool
			err       error
		)
		sp, slot, ent, _, headChunk, _, foundLive, err = e.lockForMutation(ctx, rc, id, hint)
		if err != nil {
			return err
		}
		if !foundLive {
			return record.ErrNotFound
		}

		hdr, err = decodeHotRunHeader(headChunk)
		if err != nil {
			sp.mu.Unlock()
			return err
		}

		subs = nil
		if hdr.DefersHandle != InvalidHandle {
			buf, err := readBlobChain(e.alloc, hdr.DefersHandle, hint)
			if err != nil {
				sp.mu.Unlock()
				return err
			}
			subs, err = decodeStoredSubRecords(buf)
			if err != nil {
				sp.mu.Unlock()
				return err
			}
		}

		// Dup check FIRST (before count or aggregate caps). Wait for any
		// uncommitted mutation on this slot so retries cannot observe or
		// return success for an uncommitted or fenced sub-record/sentinel.
		dupFound := false
		for i := range subs {
			if subs[i].Key == rec.Key {
				dupFound = true
				break
			}
		}
		if dupFound {
			if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
				return wErr
			} else if waited {
				continue
			}
			sp.mu.Unlock()
			return nil
		}
		if req.MaxCount > 0 && len(subs) >= req.MaxCount {
			if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
				return wErr
			} else if waited {
				continue
			}
			sp.mu.Unlock()
			return record.ErrLimitExceeded
		}
		if len(rec.Payload) > 0 && req.MaxAggPayload > 0 && int64(hdr.DeferAggBytes)+int64(len(rec.Payload)) > req.MaxAggPayload && !req.RejectOnOverflow {
			if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
				return wErr
			} else if waited {
				continue
			}
			sp.mu.Unlock()
			return record.ErrAggregateExceeded
		}
		if len(subs) >= math.MaxUint16 {
			if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
				return wErr
			} else if waited {
				continue
			}
			sp.mu.Unlock()
			return fmt.Errorf("engine: sub-record count %d exceeds uint16", len(subs)+1)
		}
		break
	}
	var err error

	if len(rec.Payload) > 0 && req.MaxAggPayload > 0 && int64(hdr.DeferAggBytes)+int64(len(rec.Payload)) > req.MaxAggPayload {
		// Persist an overflow sentinel consuming 1 count slot, 0 payload bytes, nil Meta.
		subs = append(subs, storedSubRecord{
			Label:  rec.Label,
			Key:    rec.Key,
			Status: req.OverflowStatus,
		})
		enc, err := encodeStoredSubRecords(subs)
		if err != nil {
			sp.mu.Unlock()
			return err
		}
		newH, err := writeBlobChain(e.alloc, enc, hint, rc != nil)
		if err != nil {
			sp.mu.Unlock()
			return err
		}
		var (
			walLSN uint64
			walSA  stagedWAL
		)
		if e.hasWAL() || rc != nil {
			if rc != nil {
				walLSN = rc.lsn
			} else {
				payload, encErr := encodeWALPutSubRecord(nowMS, id, req)
				if encErr != nil {
					freeChunkChain(e.alloc, newH, hint)
					sp.mu.Unlock()
					return encErr
				}
				walSA, err = e.stageWAL(rc, id, payload)
				if err != nil {
					freeChunkChain(e.alloc, newH, hint)
					sp.mu.Unlock()
					return err
				}
				walLSN = walSA.LSN()
			}
		} else if err := e.checkPrimaryWriteEntry(rc, true); err != nil {
			freeChunkChain(e.alloc, newH, hint)
			sp.mu.Unlock()
			return err
		}
		freeChunkChain(e.alloc, hdr.DefersHandle, hint)
		hdr.DefersHandle = newH
		hdr.DeferCount = uint16(len(subs))
		hdr.LastTouchSec = nowSec
		hdr.encode(headChunk)
		bumpGeneration(ent)
		if walLSN > 0 {
			e.recordFirstUnflushedLSNLocked(sp, slot, ent, walLSN, hint)
			e.recordInFlightLSNLocked(rc, sp, slot, ent, walLSN, hint)
		}
		sp.mu.Unlock()
		if err := e.finishWAL(ctx, rc, walSA, &mut); err != nil {
			return err
		}
		return record.ErrAggregateExceeded
	}

	var pH SlabHandle
	if len(rec.Payload) > 0 {
		pH, err = writeBlobChain(e.alloc, rec.Payload, hint, rc != nil)
		if err != nil {
			sp.mu.Unlock()
			return err
		}
	}
	var metaCopy []byte
	hasMeta := len(rec.Meta) > 0
	if hasMeta {
		metaCopy = append([]byte(nil), rec.Meta...)
	}
	subs = append(subs, storedSubRecord{
		Label:         rec.Label,
		Key:           rec.Key,
		Status:        rec.Status,
		PayloadLen:    uint32(len(rec.Payload)),
		PayloadHandle: pH,
		HasMeta:       hasMeta,
		Meta:          metaCopy,
	})
	enc, err := encodeStoredSubRecords(subs)
	if err != nil {
		freeChunkChain(e.alloc, pH, hint)
		sp.mu.Unlock()
		return err
	}
	newH, err := writeBlobChain(e.alloc, enc, hint, rc != nil)
	if err != nil {
		freeChunkChain(e.alloc, pH, hint)
		sp.mu.Unlock()
		return err
	}

	var (
		walLSN uint64
		walSA  stagedWAL
	)
	if e.hasWAL() || rc != nil {
		if rc != nil {
			walLSN = rc.lsn
		} else {
			payload, encErr := encodeWALPutSubRecord(nowMS, id, req)
			if encErr != nil {
				freeChunkChain(e.alloc, newH, hint)
				freeChunkChain(e.alloc, pH, hint)
				sp.mu.Unlock()
				return encErr
			}
			walSA, err = e.stageWAL(rc, id, payload)
			if err != nil {
				freeChunkChain(e.alloc, newH, hint)
				freeChunkChain(e.alloc, pH, hint)
				sp.mu.Unlock()
				return err
			}
			walLSN = walSA.LSN()
		}
	} else if err := e.checkPrimaryWriteEntry(rc, true); err != nil {
		freeChunkChain(e.alloc, newH, hint)
		freeChunkChain(e.alloc, pH, hint)
		sp.mu.Unlock()
		return err
	}

	freeChunkChain(e.alloc, hdr.DefersHandle, hint)
	hdr.DefersHandle = newH
	hdr.DeferCount = uint16(len(subs))
	if len(rec.Payload) > 0 {
		hdr.DeferAggBytes += uint32(len(rec.Payload))
	}
	hdr.LastTouchSec = nowSec
	hdr.encode(headChunk)

	bumpGeneration(ent)
	if walLSN > 0 {
		e.recordFirstUnflushedLSNLocked(sp, slot, ent, walLSN, hint)
		e.recordInFlightLSNLocked(rc, sp, slot, ent, walLSN, hint)
	}
	sp.mu.Unlock()
	return e.finishWAL(ctx, rc, walSA, &mut)
}

func (e *Engine) SetSubRecordStatus(ctx context.Context, id ulid.ULID, key string, status uint8, dropPayload bool) error {
	rc := e.getReplayCtx(ctx)
	var mut mutationTelemetry
	if rc == nil {
		mut = e.enterMutation(telemetryStripeFor(id))
		defer e.leaveMutation(&mut)
	}
	hint := uint32(e.index.SprigFor(id))
	if rc == nil || !rc.lifecycleLocked {
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
	}
	if e.closed.Load() {
		return ErrEngineClosed
	}
	checkAdmission := !dropPayload
	if err := e.checkPrimaryWriteReady(ctx, rc, hint, checkAdmission); err != nil {
		return err
	}
	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))
	var (
		sp        *indexSprig
		slot      uint32
		ent       *RunIndexEntry
		headChunk []byte
		hdr       hotRunHeader
		subs      []storedSubRecord
		foundIdx  int
	)
	for {
		var (
			foundLive bool
			err       error
		)
		sp, slot, ent, _, headChunk, _, foundLive, err = e.lockForMutation(ctx, rc, id, hint)
		if err != nil {
			return err
		}
		if !foundLive {
			return record.ErrNotFound
		}

		hdr, err = decodeHotRunHeader(headChunk)
		if err != nil {
			sp.mu.Unlock()
			return err
		}

		subs = nil
		if hdr.DefersHandle != InvalidHandle {
			buf, err := readBlobChain(e.alloc, hdr.DefersHandle, hint)
			if err != nil {
				sp.mu.Unlock()
				return err
			}
			subs, err = decodeStoredSubRecords(buf)
			if err != nil {
				sp.mu.Unlock()
				return err
			}
		}

		foundIdx = -1
		for i := range subs {
			if subs[i].Key == key {
				foundIdx = i
				break
			}
		}
		if foundIdx < 0 {
			if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
				return wErr
			} else if waited {
				continue
			}
			sp.mu.Unlock()
			return fmt.Errorf("%w for key %q", record.ErrSubRecordNotFound, key)
		}
		break
	}

	sr := &subs[foundIdx]
	sr.Status = status

	var freedPayload SlabHandle
	var freedPayloadLen uint32
	if dropPayload {
		freedPayloadLen = sr.PayloadLen
		freedPayload = sr.PayloadHandle
		sr.PayloadHandle = InvalidHandle
		sr.PayloadLen = 0
	}

	enc, err := encodeStoredSubRecords(subs)
	if err != nil {
		sp.mu.Unlock()
		return err
	}
	newH, err := writeBlobChain(e.alloc, enc, hint, rc != nil)
	if err != nil {
		sp.mu.Unlock()
		return err
	}

	var (
		walLSN uint64
		walSA  stagedWAL
	)
	if e.hasWAL() || rc != nil {
		if rc != nil {
			walLSN = rc.lsn
		} else {
			payload, encErr := encodeWALSetSubRecordStatus(nowMS, id, key, status, dropPayload)
			if encErr != nil {
				freeChunkChain(e.alloc, newH, hint)
				sp.mu.Unlock()
				return encErr
			}
			walSA, err = e.stageWALOpt(rc, id, payload, dropPayload)
			if err != nil {
				freeChunkChain(e.alloc, newH, hint)
				sp.mu.Unlock()
				return err
			}
			walLSN = walSA.LSN()
		}
	} else if err := e.checkPrimaryWriteEntry(rc, checkAdmission); err != nil {
		freeChunkChain(e.alloc, newH, hint)
		sp.mu.Unlock()
		return err
	}

	freeChunkChain(e.alloc, hdr.DefersHandle, hint)
	freeChunkChain(e.alloc, freedPayload, hint)
	if freedPayloadLen > 0 {
		if hdr.DeferAggBytes >= freedPayloadLen {
			hdr.DeferAggBytes -= freedPayloadLen
		} else {
			hdr.DeferAggBytes = 0
		}
	}
	hdr.DefersHandle = newH
	hdr.LastTouchSec = nowSec
	hdr.encode(headChunk)

	bumpGeneration(ent)
	if walLSN > 0 {
		e.recordFirstUnflushedLSNLocked(sp, slot, ent, walLSN, hint)
		e.recordInFlightLSNLocked(rc, sp, slot, ent, walLSN, hint)
	}
	sp.mu.Unlock()
	return e.finishWAL(ctx, rc, walSA, &mut)
}

// --- Mailbox ---
// SaveMailboxItem, RecordMailboxWait, and CloseMailbox intentionally return
// record.ErrNotFound on missing/deleted records rather than materializing
// orphan keys.

func coldBaseLookupStep(coldBase *cold.ColdRunData, stepID string) ([]byte, bool) {
	if coldBase == nil {
		return nil, false
	}
	for _, cs := range coldBase.Steps {
		if cs.ID == stepID {
			return cs.Data, true
		}
	}
	return nil, false
}

func (e *Engine) SaveMailboxItem(ctx context.Context, id ulid.ULID, req record.MailboxAppendReq) (*record.MailboxWake, error) {
	rc := e.getReplayCtx(ctx)
	var mut mutationTelemetry
	if rc == nil {
		mut = e.enterMutation(telemetryStripeFor(id))
		defer e.leaveMutation(&mut)
	}
	hint := uint32(e.index.SprigFor(id))
	if rc == nil || !rc.lifecycleLocked {
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
	}
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	if err := e.checkPrimaryWriteReady(ctx, rc, hint, true); err != nil {
		return nil, err
	}
	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))

	var (
		loadedColdLoc cold.ColdLoc
		coldBase      *cold.ColdRunData
	)

	for {
		sp, slot, ent, _, headChunk, coldLoc, foundLive, err := e.lockForMutation(ctx, rc, id, hint)
		if err != nil {
			return nil, err
		}
		if !foundLive {
			return nil, record.ErrNotFound
		}
		if coldLoc.IsZero() {
			coldBase = nil
		} else if coldLoc != loadedColdLoc {
			sp.mu.Unlock()
			cb, rErr := e.coldReadRun(coldLoc)
			if rErr != nil {
				if errors.Is(rErr, cold.ErrInvalidColdLoc) {
					if rErr = e.coldLocRetryErr(); rErr == nil {
						continue
					}
				}
				return nil, rErr
			}
			coldBase = cb
			loadedColdLoc = coldLoc
			continue
		}

		hdr, err := decodeHotRunHeader(headChunk)
		if err != nil {
			sp.mu.Unlock()
			return nil, err
		}

		ist, err := e.loadMailboxLocked(&hdr, hint)
		if err != nil {
			sp.mu.Unlock()
			return nil, err
		}
		if _, isClosed := ist.Closed[req.Mailbox]; isClosed {
			if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
				return nil, wErr
			} else if waited {
				continue
			}
			sp.mu.Unlock()
			return nil, record.ErrMailboxClosed
		}

		var (
			stagedMsg   *stagedStepAppend
			stagedCut   *stagedStepAppend
			newInboxH   SlabHandle
			updateInbox bool
			addedMsg    bool
			msgLen      uint32
			cutLen      uint32
			addedCut    bool
		)
		existingData, exists, err := e.lookupStepDataLocked(headChunk, &hdr, req.ItemID, hint)
		if err != nil {
			sp.mu.Unlock()
			return nil, err
		}
		if !exists && coldBase != nil {
			existingData, exists = coldBaseLookupStep(coldBase, req.ItemID)
		}
		if exists {
			if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
				return nil, wErr
			} else if waited {
				continue
			}
			if !bytes.Equal(existingData, req.Value) {
				sp.mu.Unlock()
				return nil, record.ErrDuplicateItem
			}
			// Idempotent: write nothing, still evaluate wait below.
		} else {
			if req.MaxItems > 0 && int(hdr.StepCount) >= req.MaxItems {
				if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
					return nil, wErr
				} else if waited {
					continue
				}
				sp.mu.Unlock()
				return nil, record.ErrLimitExceeded
			}
			if req.MaxStateSize > 0 && int(hdr.StateSize)+len(req.Value) > req.MaxStateSize {
				if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
					return nil, wErr
				} else if waited {
					continue
				}
				sp.mu.Unlock()
				return nil, record.ErrAggregateExceeded
			}
			if uint64(hdr.StateSize)+uint64(len(req.Value)) > math.MaxUint32 {
				if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
					return nil, wErr
				} else if waited {
					continue
				}
				sp.mu.Unlock()
				return nil, ErrChunkTooLarge
			}
			if req.ItemTag != "" {
				ist.ItemTags[req.ItemID] = req.ItemTag
				newInboxH, err = e.stageMailboxLocked(ist, hint, rc != nil)
				if err != nil {
					sp.mu.Unlock()
					return nil, err
				}
				updateInbox = true
			}
			stagedMsg, err = e.stageStepAndStackLocked(headChunk, &hdr, req.ItemID, req.Value, hint, rc != nil)
			if err != nil {
				if updateInbox {
					freeChunkChain(e.alloc, newInboxH, hint)
				}
				sp.mu.Unlock()
				return nil, err
			}
			addedMsg = true
			msgLen = uint32(len(req.Value))
			hdr.StepCount++
			hdr.StateSize += msgLen
		}

		rollbackAll := func() {
			if stagedCut != nil {
				stagedCut.rollback(e.alloc, &hdr, hint)
			}
			if addedCut {
				hdr.StepCount--
				hdr.StateSize -= cutLen
			}
			if stagedMsg != nil {
				stagedMsg.rollback(e.alloc, &hdr, hint)
			}
			if addedMsg {
				hdr.StepCount--
				hdr.StateSize -= msgLen
			}
			if updateInbox {
				freeChunkChain(e.alloc, newInboxH, hint)
				newInboxH = InvalidHandle
				updateInbox = false
			}
		}
		commitAll := func() {
			if stagedMsg != nil {
				stagedMsg.commit(e.alloc, hint)
				stagedMsg = nil
			}
			if stagedCut != nil {
				stagedCut.commit(e.alloc, hint)
				stagedCut = nil
			}
			if updateInbox {
				freeChunkChain(e.alloc, hdr.InboxHandle, hint)
				hdr.InboxHandle = newInboxH
				newInboxH = InvalidHandle
				updateInbox = false
			}
		}
		logMailboxWAL := func() (stagedWAL, error) {
			if rc != nil {
				return stagedWAL{st: shard.Staged{ID: shard.RecordID{LSN: rc.lsn}}}, nil
			}
			if !e.hasWAL() {
				if err := e.checkPrimaryWriteEntry(rc, true); err != nil {
					return stagedWAL{}, err
				}
				return stagedWAL{}, nil
			}
			payload, encErr := encodeWALSaveMailboxItem(nowMS, id, req)
			if encErr != nil {
				return stagedWAL{}, encErr
			}
			return e.stageWAL(rc, id, payload)
		}

		wait, hasWait := ist.Waits[req.Mailbox]
		if !hasWait {
			var walSA stagedWAL
			if addedMsg {
				var wErr error
				walSA, wErr = logMailboxWAL()
				if wErr != nil {
					rollbackAll()
					sp.mu.Unlock()
					return nil, wErr
				}
				commitAll()
				hdr.encode(headChunk)
				e.syncIndexEntry(&hdr, ent, headChunk, nowSec)
				if walSA.LSN() > 0 {
					e.recordFirstUnflushedLSNLocked(sp, slot, ent, walSA.LSN(), hint)
					e.recordInFlightLSNLocked(rc, sp, slot, ent, walSA.LSN(), hint)
				}
			}
			sp.mu.Unlock()
			if err := e.finishWAL(ctx, rc, walSA, &mut); err != nil {
				return nil, err
			}
			return nil, nil
		}

		if wait.Batch != nil {
			cut, err := e.mailboxCutWithColdBase(headChunk, &hdr, coldBase, ist, req.Mailbox, wait.SeenItemID, wait.Batch.Max, hint)
			if err != nil {
				rollbackAll()
				sp.mu.Unlock()
				return nil, err
			}
			if cut == "" {
				var walSA stagedWAL
				if addedMsg {
					var wErr error
					walSA, wErr = logMailboxWAL()
					if wErr != nil {
						rollbackAll()
						sp.mu.Unlock()
						return nil, wErr
					}
					commitAll()
					hdr.encode(headChunk)
					e.syncIndexEntry(&hdr, ent, headChunk, nowSec)
					if walSA.LSN() > 0 {
						e.recordFirstUnflushedLSNLocked(sp, slot, ent, walSA.LSN(), hint)
						e.recordInFlightLSNLocked(rc, sp, slot, ent, walSA.LSN(), hint)
					}
				}
				sp.mu.Unlock()
				if err := e.finishWAL(ctx, rc, walSA, &mut); err != nil {
					return nil, err
				}
				return nil, nil
			}
			cutExists, err := e.stepExistsLocked(headChunk, &hdr, wait.WaitID, hint)
			if err != nil {
				rollbackAll()
				sp.mu.Unlock()
				return nil, err
			}
			if !cutExists && coldBase != nil {
				_, cutExists = coldBaseLookupStep(coldBase, wait.WaitID)
			}
			if !cutExists {
				val := encodeMailboxCutValue(cut)
				if uint64(hdr.StateSize)+uint64(len(val)) > math.MaxUint32 {
					rollbackAll()
					if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
						return nil, wErr
					} else if waited {
						continue
					}
					sp.mu.Unlock()
					return nil, ErrChunkTooLarge
				}
				stagedCut, err = e.stageStepAndStackLocked(headChunk, &hdr, wait.WaitID, val, hint, rc != nil)
				if err != nil {
					rollbackAll()
					sp.mu.Unlock()
					return nil, err
				}
				addedCut = true
				cutLen = uint32(len(val))
				hdr.StepCount++
				hdr.StateSize += cutLen
			}
		} else {
			one := 1
			cut, err := e.mailboxCutWithColdBase(headChunk, &hdr, coldBase, ist, req.Mailbox, wait.SeenItemID, &one, hint)
			if err != nil {
				rollbackAll()
				sp.mu.Unlock()
				return nil, err
			}
			if cut == "" {
				var walSA stagedWAL
				if addedMsg {
					var wErr error
					walSA, wErr = logMailboxWAL()
					if wErr != nil {
						rollbackAll()
						sp.mu.Unlock()
						return nil, wErr
					}
					commitAll()
					hdr.encode(headChunk)
					e.syncIndexEntry(&hdr, ent, headChunk, nowSec)
					if walSA.LSN() > 0 {
						e.recordFirstUnflushedLSNLocked(sp, slot, ent, walSA.LSN(), hint)
						e.recordInFlightLSNLocked(rc, sp, slot, ent, walSA.LSN(), hint)
					}
				}
				sp.mu.Unlock()
				if err := e.finishWAL(ctx, rc, walSA, &mut); err != nil {
					return nil, err
				}
				return nil, nil
			}
		}

		prepPend, err := e.preparePendingRemovalLocked(headChunk, &hdr, hint, wait.WaitID)
		if err != nil {
			rollbackAll()
			sp.mu.Unlock()
			return nil, err
		}
		walSA, wErr := logMailboxWAL()
		if wErr != nil {
			rollbackAll()
			sp.mu.Unlock()
			return nil, wErr
		}
		commitAll()
		prepPend.commit(e.alloc, headChunk, &hdr, hint)
		hdr.encode(headChunk)
		e.syncIndexEntry(&hdr, ent, headChunk, nowSec)
		if walSA.LSN() > 0 {
			e.recordFirstUnflushedLSNLocked(sp, slot, ent, walSA.LSN(), hint)
			e.recordInFlightLSNLocked(rc, sp, slot, ent, walSA.LSN(), hint)
		}
		hasPend := hdr.PendingCount > 0
		sp.mu.Unlock()
		if err := e.finishWAL(ctx, rc, walSA, &mut); err != nil {
			return nil, err
		}
		return &record.MailboxWake{
			Wait:       cloneMailboxWait(wait),
			ItemID:     req.ItemID,
			HasPending: hasPend,
		}, nil
	}
}

func (e *Engine) RecordMailboxWait(ctx context.Context, id ulid.ULID, wait record.MailboxWait) (*record.MailboxWake, error) {
	rc := e.getReplayCtx(ctx)
	var mut mutationTelemetry
	if rc == nil {
		mut = e.enterMutation(telemetryStripeFor(id))
		defer e.leaveMutation(&mut)
	}
	hint := uint32(e.index.SprigFor(id))
	if rc == nil || !rc.lifecycleLocked {
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
	}
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	if err := e.checkPrimaryWriteReady(ctx, rc, hint, true); err != nil {
		return nil, err
	}
	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))

	var (
		loadedColdLoc cold.ColdLoc
		coldBase      *cold.ColdRunData
	)

	for {
		sp, slot, ent, _, headChunk, coldLoc, foundLive, err := e.lockForMutation(ctx, rc, id, hint)
		if err != nil {
			return nil, err
		}
		if !foundLive {
			return nil, record.ErrNotFound
		}
		if coldLoc.IsZero() {
			coldBase = nil
		} else if coldLoc != loadedColdLoc {
			sp.mu.Unlock()
			cb, rErr := e.coldReadRun(coldLoc)
			if rErr != nil {
				if errors.Is(rErr, cold.ErrInvalidColdLoc) {
					if rErr = e.coldLocRetryErr(); rErr == nil {
						continue
					}
				}
				return nil, rErr
			}
			coldBase = cb
			loadedColdLoc = coldLoc
			continue
		}

		hdr, err := decodeHotRunHeader(headChunk)
		if err != nil {
			sp.mu.Unlock()
			return nil, err
		}

		ist, err := e.loadMailboxLocked(&hdr, hint)
		if err != nil {
			sp.mu.Unlock()
			return nil, err
		}

		logWaitWAL := func() (stagedWAL, error) {
			if rc != nil {
				return stagedWAL{st: shard.Staged{ID: shard.RecordID{LSN: rc.lsn}}}, nil
			}
			if !e.hasWAL() {
				if err := e.checkPrimaryWriteEntry(rc, true); err != nil {
					return stagedWAL{}, err
				}
				return stagedWAL{}, nil
			}
			payload, encErr := encodeWALRecordMailboxWait(nowMS, id, wait)
			if encErr != nil {
				return stagedWAL{}, encErr
			}
			return e.stageWAL(rc, id, payload)
		}

		if _, isClosed := ist.Closed[wait.Mailbox]; isClosed {
			prepPend, pErr := e.preparePendingRemovalLocked(headChunk, &hdr, hint, wait.WaitID)
			if pErr != nil {
				sp.mu.Unlock()
				return nil, pErr
			}
			walSA, wErr := logWaitWAL()
			if wErr != nil {
				sp.mu.Unlock()
				return nil, wErr
			}
			prepPend.commit(e.alloc, headChunk, &hdr, hint)
			hdr.encode(headChunk)
			e.syncIndexEntry(&hdr, ent, headChunk, nowSec)
			if walSA.LSN() > 0 {
				e.recordFirstUnflushedLSNLocked(sp, slot, ent, walSA.LSN(), hint)
				e.recordInFlightLSNLocked(rc, sp, slot, ent, walSA.LSN(), hint)
			}
			hasPend := hdr.PendingCount > 0
			sp.mu.Unlock()
			if err := e.finishWAL(ctx, rc, walSA, &mut); err != nil {
				return nil, err
			}
			return &record.MailboxWake{
				Wait:       cloneMailboxWait(wait),
				Closed:     true,
				HasPending: hasPend,
			}, nil
		}

		if wait.RequirePending {
			inPend, err := e.isPendingLocked(headChunk, &hdr, wait.WaitID, hint)
			if err != nil {
				sp.mu.Unlock()
				return nil, err
			}
			if !inPend {
				if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
					return nil, wErr
				} else if waited {
					continue
				}
				if wait.Batch != nil {
					saved, err := e.stepExistsLocked(headChunk, &hdr, wait.WaitID, hint)
					if err != nil {
						sp.mu.Unlock()
						return nil, err
					}
					if !saved && coldBase != nil {
						_, saved = coldBaseLookupStep(coldBase, wait.WaitID)
					}
					if saved {
						hasPend := hdr.PendingCount > 0
						sp.mu.Unlock()
						return &record.MailboxWake{
							Wait:       cloneMailboxWait(wait),
							HasPending: hasPend,
						}, nil
					}
				} else if ans, ok := ist.Answered[mailboxAnswerKey(wait.Mailbox, wait.WaitID)]; ok {
					hasPend := hdr.PendingCount > 0
					sp.mu.Unlock()
					return &record.MailboxWake{
						Wait:       cloneMailboxWait(wait),
						ItemID:     ans.ItemID,
						HasPending: hasPend,
					}, nil
				}
				sp.mu.Unlock()
				return &record.MailboxWake{
					Wait:  cloneMailboxWait(wait),
					Ended: true,
				}, nil
			}
		}

		ist.Waits[wait.Mailbox] = cloneMailboxWait(wait)
		if wait.Batch != nil {
			cut, err := e.mailboxCutWithColdBase(headChunk, &hdr, coldBase, ist, wait.Mailbox, wait.SeenItemID, wait.Batch.Max, hint)
			if err != nil {
				sp.mu.Unlock()
				return nil, err
			}
			if cut == "" && wait.Batch.Unread {
				cut, err = e.mailboxCutWithColdBase(headChunk, &hdr, coldBase, ist, wait.Mailbox, "", nil, hint)
				if err != nil {
					sp.mu.Unlock()
					return nil, err
				}
			}
			// Stage updated mailbox blob BEFORE appending the batch cut item so OOM on
			// either allocation leaves hdr, headChunk, and existing slabs untouched.
			newInboxH, err := e.stageMailboxLocked(ist, hint, rc != nil)
			if err != nil {
				sp.mu.Unlock()
				return nil, err
			}
			if wait.Batch.Drain || wait.Batch.Unread || cut != "" {
				var stagedCut *stagedStepAppend
				var cutLen uint32
				cutExists, err := e.stepExistsLocked(headChunk, &hdr, wait.WaitID, hint)
				if err != nil {
					freeChunkChain(e.alloc, newInboxH, hint)
					sp.mu.Unlock()
					return nil, err
				}
				if !cutExists && coldBase != nil {
					_, cutExists = coldBaseLookupStep(coldBase, wait.WaitID)
				}
				if !cutExists {
					val := encodeMailboxCutValue(cut)
					if uint64(hdr.StateSize)+uint64(len(val)) > math.MaxUint32 {
						freeChunkChain(e.alloc, newInboxH, hint)
						if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
							return nil, wErr
						} else if waited {
							continue
						}
						sp.mu.Unlock()
						return nil, ErrChunkTooLarge
					}
					stagedCut, err = e.stageStepAndStackLocked(headChunk, &hdr, wait.WaitID, val, hint, rc != nil)
					if err != nil {
						freeChunkChain(e.alloc, newInboxH, hint)
						sp.mu.Unlock()
						return nil, err
					}
					cutLen = uint32(len(val))
				}
				prepPend, pErr := e.preparePendingRemovalLocked(headChunk, &hdr, hint, wait.WaitID)
				if pErr != nil {
					if stagedCut != nil {
						stagedCut.rollback(e.alloc, &hdr, hint)
					}
					freeChunkChain(e.alloc, newInboxH, hint)
					sp.mu.Unlock()
					return nil, pErr
				}
				walSA, wErr := logWaitWAL()
				if wErr != nil {
					if stagedCut != nil {
						stagedCut.rollback(e.alloc, &hdr, hint)
					}
					freeChunkChain(e.alloc, newInboxH, hint)
					sp.mu.Unlock()
					return nil, wErr
				}
				if stagedCut != nil {
					stagedCut.commit(e.alloc, hint)
					hdr.StepCount++
					hdr.StateSize += cutLen
				}
				freeChunkChain(e.alloc, hdr.InboxHandle, hint)
				hdr.InboxHandle = newInboxH
				prepPend.commit(e.alloc, headChunk, &hdr, hint)
				hdr.encode(headChunk)
				e.syncIndexEntry(&hdr, ent, headChunk, nowSec)
				if walSA.LSN() > 0 {
					e.recordFirstUnflushedLSNLocked(sp, slot, ent, walSA.LSN(), hint)
					e.recordInFlightLSNLocked(rc, sp, slot, ent, walSA.LSN(), hint)
				}
				hasPend := hdr.PendingCount > 0
				sp.mu.Unlock()
				if err := e.finishWAL(ctx, rc, walSA, &mut); err != nil {
					return nil, err
				}
				return &record.MailboxWake{
					Wait:       cloneMailboxWait(wait),
					HasPending: hasPend,
				}, nil
			}
			walSA, wErr := logWaitWAL()
			if wErr != nil {
				freeChunkChain(e.alloc, newInboxH, hint)
				sp.mu.Unlock()
				return nil, wErr
			}
			freeChunkChain(e.alloc, hdr.InboxHandle, hint)
			hdr.InboxHandle = newInboxH
			hdr.encode(headChunk)
			e.syncIndexEntry(&hdr, ent, headChunk, nowSec)
			if walSA.LSN() > 0 {
				e.recordFirstUnflushedLSNLocked(sp, slot, ent, walSA.LSN(), hint)
				e.recordInFlightLSNLocked(rc, sp, slot, ent, walSA.LSN(), hint)
			}
			sp.mu.Unlock()
			if err := e.finishWAL(ctx, rc, walSA, &mut); err != nil {
				return nil, err
			}
			return nil, nil
		}

		one := 1
		first, err := e.mailboxCutWithColdBase(headChunk, &hdr, coldBase, ist, wait.Mailbox, wait.SeenItemID, &one, hint)
		if err != nil {
			sp.mu.Unlock()
			return nil, err
		}
		if first != "" {
			ist.Answered[mailboxAnswerKey(wait.Mailbox, wait.WaitID)] = record.MailboxAnswer{
				Mailbox: wait.Mailbox,
				WaitID:  wait.WaitID,
				ItemID:  first,
			}
			newInboxH, err := e.stageMailboxLocked(ist, hint, rc != nil)
			if err != nil {
				sp.mu.Unlock()
				return nil, err
			}
			prepPend, pErr := e.preparePendingRemovalLocked(headChunk, &hdr, hint, wait.WaitID)
			if pErr != nil {
				freeChunkChain(e.alloc, newInboxH, hint)
				sp.mu.Unlock()
				return nil, pErr
			}
			walSA, wErr := logWaitWAL()
			if wErr != nil {
				freeChunkChain(e.alloc, newInboxH, hint)
				sp.mu.Unlock()
				return nil, wErr
			}
			freeChunkChain(e.alloc, hdr.InboxHandle, hint)
			hdr.InboxHandle = newInboxH
			prepPend.commit(e.alloc, headChunk, &hdr, hint)
			hdr.encode(headChunk)
			e.syncIndexEntry(&hdr, ent, headChunk, nowSec)
			if walSA.LSN() > 0 {
				e.recordFirstUnflushedLSNLocked(sp, slot, ent, walSA.LSN(), hint)
				e.recordInFlightLSNLocked(rc, sp, slot, ent, walSA.LSN(), hint)
			}
			hasPend := hdr.PendingCount > 0
			sp.mu.Unlock()
			if err := e.finishWAL(ctx, rc, walSA, &mut); err != nil {
				return nil, err
			}
			return &record.MailboxWake{
				Wait:       cloneMailboxWait(wait),
				ItemID:     first,
				HasPending: hasPend,
			}, nil
		}

		newInboxH, err := e.stageMailboxLocked(ist, hint, rc != nil)
		if err != nil {
			sp.mu.Unlock()
			return nil, err
		}
		walSA, wErr := logWaitWAL()
		if wErr != nil {
			freeChunkChain(e.alloc, newInboxH, hint)
			sp.mu.Unlock()
			return nil, wErr
		}
		freeChunkChain(e.alloc, hdr.InboxHandle, hint)
		hdr.InboxHandle = newInboxH
		hdr.encode(headChunk)
		e.syncIndexEntry(&hdr, ent, headChunk, nowSec)
		if walSA.LSN() > 0 {
			e.recordFirstUnflushedLSNLocked(sp, slot, ent, walSA.LSN(), hint)
			e.recordInFlightLSNLocked(rc, sp, slot, ent, walSA.LSN(), hint)
		}
		sp.mu.Unlock()
		if err := e.finishWAL(ctx, rc, walSA, &mut); err != nil {
			return nil, err
		}
		return nil, nil
	}
}

func (e *Engine) TimeoutMailboxWait(ctx context.Context, id ulid.ULID, mailbox string, waitID string, data []byte) (*record.MailboxWake, error) {
	rc := e.getReplayCtx(ctx)
	var mut mutationTelemetry
	if rc == nil {
		mut = e.enterMutation(telemetryStripeFor(id))
		defer e.leaveMutation(&mut)
	}
	hint := uint32(e.index.SprigFor(id))
	if rc == nil || !rc.lifecycleLocked {
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
	}
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	if err := e.checkPrimaryWriteReady(ctx, rc, hint, true); err != nil {
		return nil, err
	}
	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))

	var (
		checkedColdLoc cold.ColdLoc
		coldStepSaved  bool
	)

	for {
		sp, slot, ent, _, headChunk, coldLoc, foundLive, err := e.lockForMutation(ctx, rc, id, hint)
		if err != nil {
			return nil, err
		}
		if !foundLive {
			return nil, nil
		}

		hdr, err := decodeHotRunHeader(headChunk)
		if err != nil {
			sp.mu.Unlock()
			return nil, err
		}
		ist, err := e.loadMailboxLocked(&hdr, hint)
		if err != nil {
			sp.mu.Unlock()
			return nil, err
		}
		wait, exists := ist.Waits[mailbox]
		if !exists || wait.WaitID != waitID {
			if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
				return nil, wErr
			} else if waited {
				continue
			}
			sp.mu.Unlock()
			return nil, nil
		}

		saved, err := e.stepExistsLocked(headChunk, &hdr, waitID, hint)
		if err != nil {
			sp.mu.Unlock()
			return nil, err
		}
		if !saved && !coldLoc.IsZero() && coldLoc != checkedColdLoc {
			sp.mu.Unlock()
			cs, rErr := e.coldReadStepsWithIDs(coldLoc, []string{waitID})
			if rErr != nil {
				if errors.Is(rErr, cold.ErrInvalidColdLoc) {
					if rErr = e.coldLocRetryErr(); rErr == nil {
						continue
					}
				}
				return nil, rErr
			}
			coldStepSaved = len(cs) > 0
			checkedColdLoc = coldLoc
			continue
		}
		if !saved && !coldLoc.IsZero() && coldStepSaved {
			saved = true
		}

		var staged *stagedStepAppend
		if !saved {
			if uint64(hdr.StateSize)+uint64(len(data)) > math.MaxUint32 {
				if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
					return nil, wErr
				} else if waited {
					continue
				}
				sp.mu.Unlock()
				return nil, ErrChunkTooLarge
			}
			staged, err = e.stageStepAndStackLocked(headChunk, &hdr, waitID, data, hint, rc != nil)
			if err != nil {
				sp.mu.Unlock()
				return nil, err
			}
		}

		prepPend, pErr := e.preparePendingRemovalLocked(headChunk, &hdr, hint, waitID)
		if pErr != nil {
			if staged != nil {
				staged.rollback(e.alloc, &hdr, hint)
			}
			sp.mu.Unlock()
			return nil, pErr
		}

		var (
			walLSN uint64
			walSA  stagedWAL
		)
		if e.hasWAL() || rc != nil {
			if rc != nil {
				walLSN = rc.lsn
			} else {
				payload, encErr := encodeWALTimeoutMailboxWait(nowMS, id, mailbox, waitID, data)
				if encErr != nil {
					if staged != nil {
						staged.rollback(e.alloc, &hdr, hint)
					}
					sp.mu.Unlock()
					return nil, encErr
				}
				walSA, err = e.stageWAL(rc, id, payload)
				if err != nil {
					if staged != nil {
						staged.rollback(e.alloc, &hdr, hint)
					}
					sp.mu.Unlock()
					return nil, err
				}
				walLSN = walSA.LSN()
			}
		} else if err := e.checkPrimaryWriteEntry(rc, true); err != nil {
			if staged != nil {
				staged.rollback(e.alloc, &hdr, hint)
			}
			sp.mu.Unlock()
			return nil, err
		}

		if staged != nil {
			staged.commit(e.alloc, hint)
			hdr.StepCount++
			hdr.StateSize += uint32(len(data))
		}
		prepPend.commit(e.alloc, headChunk, &hdr, hint)
		hdr.encode(headChunk)
		e.syncIndexEntry(&hdr, ent, headChunk, nowSec)
		if walLSN > 0 {
			e.recordFirstUnflushedLSNLocked(sp, slot, ent, walLSN, hint)
			e.recordInFlightLSNLocked(rc, sp, slot, ent, walLSN, hint)
		}
		hasPend := hdr.PendingCount > 0
		sp.mu.Unlock()
		if err := e.finishWAL(ctx, rc, walSA, &mut); err != nil {
			return nil, err
		}
		return &record.MailboxWake{
			Wait:       cloneMailboxWait(wait),
			TimedOut:   true,
			HasPending: hasPend,
		}, nil
	}
}

func (e *Engine) CloseMailbox(ctx context.Context, id ulid.ULID, closing record.MailboxClose) (*record.MailboxWake, bool, error) {
	rc := e.getReplayCtx(ctx)
	var mut mutationTelemetry
	if rc == nil {
		mut = e.enterMutation(telemetryStripeFor(id))
		defer e.leaveMutation(&mut)
	}
	hint := uint32(e.index.SprigFor(id))
	if rc == nil || !rc.lifecycleLocked {
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
	}
	if e.closed.Load() {
		return nil, false, ErrEngineClosed
	}
	if err := e.checkPrimaryWriteReady(ctx, rc, hint, true); err != nil {
		return nil, false, err
	}
	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))

	var (
		loadedColdLoc cold.ColdLoc
		coldBase      *cold.ColdRunData
	)

	for {
		sp, slot, ent, _, headChunk, coldLoc, foundLive, err := e.lockForMutation(ctx, rc, id, hint)
		if err != nil {
			return nil, false, err
		}
		if !foundLive {
			return nil, false, record.ErrNotFound
		}
		if coldLoc.IsZero() {
			coldBase = nil
		} else if coldLoc != loadedColdLoc {
			sp.mu.Unlock()
			cb, rErr := e.coldReadRun(coldLoc)
			if rErr != nil {
				if errors.Is(rErr, cold.ErrInvalidColdLoc) {
					if rErr = e.coldLocRetryErr(); rErr == nil {
						continue
					}
				}
				return nil, false, rErr
			}
			coldBase = cb
			loadedColdLoc = coldLoc
			continue
		}

		hdr, err := decodeHotRunHeader(headChunk)
		if err != nil {
			sp.mu.Unlock()
			return nil, false, err
		}
		ist, err := e.loadMailboxLocked(&hdr, hint)
		if err != nil {
			sp.mu.Unlock()
			return nil, false, err
		}

		saved, err := e.stepExistsLocked(headChunk, &hdr, closing.ItemID, hint)
		if err != nil {
			sp.mu.Unlock()
			return nil, false, err
		}
		if !saved && coldBase != nil {
			_, saved = coldBaseLookupStep(coldBase, closing.ItemID)
		}
		var cut string
		if !saved {
			cut, err = e.mailboxCutWithColdBase(headChunk, &hdr, coldBase, ist, closing.Mailbox, "", nil, hint)
			if err != nil {
				sp.mu.Unlock()
				return nil, false, err
			}
		}

		// Stage updated mailbox blob BEFORE appending the close item so OOM on either
		// allocation leaves hdr, headChunk, and RunIndexEntry untouched.
		ist.Closed[closing.Mailbox] = closing.ItemID
		newInboxH, err := e.stageMailboxLocked(ist, hint, rc != nil)
		if err != nil {
			sp.mu.Unlock()
			return nil, false, err
		}
		var stagedCut *stagedStepAppend
		var cutLen uint32
		if !saved {
			val := encodeMailboxCutValue(cut)
			if uint64(hdr.StateSize)+uint64(len(val)) > math.MaxUint32 {
				freeChunkChain(e.alloc, newInboxH, hint)
				if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
					return nil, false, wErr
				} else if waited {
					continue
				}
				sp.mu.Unlock()
				return nil, false, ErrChunkTooLarge
			}
			stagedCut, err = e.stageStepAndStackLocked(headChunk, &hdr, closing.ItemID, val, hint, rc != nil)
			if err != nil {
				freeChunkChain(e.alloc, newInboxH, hint)
				sp.mu.Unlock()
				return nil, false, err
			}
			cutLen = uint32(len(val))
		}

		wait, hasWait := ist.Waits[closing.Mailbox]
		var prepPend preparedPendingRemoval
		if hasWait {
			prepPend, err = e.preparePendingRemovalLocked(headChunk, &hdr, hint, closing.ItemID, wait.WaitID)
		} else {
			prepPend, err = e.preparePendingRemovalLocked(headChunk, &hdr, hint, closing.ItemID)
		}
		if err != nil {
			if stagedCut != nil {
				stagedCut.rollback(e.alloc, &hdr, hint)
			}
			freeChunkChain(e.alloc, newInboxH, hint)
			sp.mu.Unlock()
			return nil, false, err
		}

		var (
			walLSN uint64
			walSA  stagedWAL
		)
		if e.hasWAL() || rc != nil {
			if rc != nil {
				walLSN = rc.lsn
			} else {
				payload, encErr := encodeWALCloseMailbox(nowMS, id, closing)
				if encErr != nil {
					if stagedCut != nil {
						stagedCut.rollback(e.alloc, &hdr, hint)
					}
					freeChunkChain(e.alloc, newInboxH, hint)
					sp.mu.Unlock()
					return nil, false, encErr
				}
				walSA, err = e.stageWAL(rc, id, payload)
				if err != nil {
					if stagedCut != nil {
						stagedCut.rollback(e.alloc, &hdr, hint)
					}
					freeChunkChain(e.alloc, newInboxH, hint)
					sp.mu.Unlock()
					return nil, false, err
				}
				walLSN = walSA.LSN()
			}
		} else if err := e.checkPrimaryWriteEntry(rc, true); err != nil {
			if stagedCut != nil {
				stagedCut.rollback(e.alloc, &hdr, hint)
			}
			freeChunkChain(e.alloc, newInboxH, hint)
			sp.mu.Unlock()
			return nil, false, err
		}

		if stagedCut != nil {
			stagedCut.commit(e.alloc, hint)
			hdr.StepCount++
			hdr.StateSize += cutLen
		}
		freeChunkChain(e.alloc, hdr.InboxHandle, hint)
		hdr.InboxHandle = newInboxH
		prepPend.commit(e.alloc, headChunk, &hdr, hint)

		if hasWait {
			hdr.encode(headChunk)
			e.syncIndexEntry(&hdr, ent, headChunk, nowSec)
			if walLSN > 0 {
				e.recordFirstUnflushedLSNLocked(sp, slot, ent, walLSN, hint)
				e.recordInFlightLSNLocked(rc, sp, slot, ent, walLSN, hint)
			}
			hp := hdr.PendingCount > 0
			sp.mu.Unlock()
			if err := e.finishWAL(ctx, rc, walSA, &mut); err != nil {
				return nil, false, err
			}
			return &record.MailboxWake{
				Wait:       cloneMailboxWait(wait),
				Closed:     true,
				HasPending: hp,
			}, hp, nil
		}

		hdr.encode(headChunk)
		e.syncIndexEntry(&hdr, ent, headChunk, nowSec)
		if walLSN > 0 {
			e.recordFirstUnflushedLSNLocked(sp, slot, ent, walLSN, hint)
			e.recordInFlightLSNLocked(rc, sp, slot, ent, walLSN, hint)
		}
		hp := hdr.PendingCount > 0
		sp.mu.Unlock()
		if err := e.finishWAL(ctx, rc, walSA, &mut); err != nil {
			return nil, false, err
		}
		return nil, hp, nil
	}
}

func (e *Engine) DeleteMailboxWait(ctx context.Context, id ulid.ULID, mailbox string, waitID string) error {
	rc := e.getReplayCtx(ctx)
	var mut mutationTelemetry
	if rc == nil {
		mut = e.enterMutation(telemetryStripeFor(id))
		defer e.leaveMutation(&mut)
	}
	hint := uint32(e.index.SprigFor(id))
	if rc == nil || !rc.lifecycleLocked {
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
	}
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if err := e.checkPrimaryWriteReady(ctx, rc, hint, false); err != nil {
		return err
	}
	// Fast-path under RLock so no-op DeleteMailboxWait on a missing record or a
	// TierCold record with no mailbox state never wakes it into DRAM delta chunks.
	for {
		spCheck, biCheck, okCheck := e.index.tryRLockSprig(id)
		if !okCheck {
			return ErrEngineClosed
		}
		slotCheck, entCheck, foundCheck := spCheck.findLocked(biCheck, id)
		noOp := !foundCheck || !entCheck.IsLive() || (entCheck.TierState() != TierFlushing && !entCheck.HasInbox())
		if !noOp {
			spCheck.mu.RUnlock()
			break
		}
		if rc == nil {
			if waited, wErr := e.waitSlotCommitted(ctx, hint, spCheck, slotCheck, foundCheck, id); wErr != nil {
				return wErr
			} else if waited {
				if e.isFenced() {
					return ErrFenced
				}
				continue
			}
		}
		spCheck.mu.RUnlock()
		return nil
	}

	nowMS := e.nowMSFor(rc)
	nowSec := uint32(max(nowMS/1000, 0))
	var (
		sp        *indexSprig
		slot      uint32
		ent       *RunIndexEntry
		headChunk []byte
		hdr       hotRunHeader
	)
	for {
		var (
			foundLive bool
			err       error
		)
		sp, slot, ent, _, headChunk, _, foundLive, err = e.lockForMutation(ctx, rc, id, hint)
		if err != nil {
			return err
		}
		if !foundLive {
			return nil
		}

		hdr, err = decodeHotRunHeader(headChunk)
		if err != nil {
			sp.mu.Unlock()
			return err
		}
		if hdr.InboxHandle == InvalidHandle {
			if waited, wErr := e.waitMutSlotCommitted(ctx, rc, hint, sp, slot); wErr != nil {
				return wErr
			} else if waited {
				continue
			}
			sp.mu.Unlock()
			return nil
		}
		break
	}
	ist, err := e.loadMailboxLocked(&hdr, hint)
	if err != nil {
		sp.mu.Unlock()
		return err
	}
	delete(ist.Answered, mailboxAnswerKey(mailbox, waitID))
	if wait, exists := ist.Waits[mailbox]; exists && wait.WaitID == waitID {
		delete(ist.Waits, mailbox)
	}
	newInboxH, err := e.stageMailboxLocked(ist, hint, rc != nil)
	if err != nil {
		sp.mu.Unlock()
		return err
	}
	var (
		walLSN uint64
		walSA  stagedWAL
	)
	if e.hasWAL() || rc != nil {
		if rc != nil {
			walLSN = rc.lsn
		} else {
			payload, encErr := encodeWALDeleteMailboxWait(nowMS, id, mailbox, waitID)
			if encErr != nil {
				freeChunkChain(e.alloc, newInboxH, hint)
				sp.mu.Unlock()
				return encErr
			}
			walSA, err = e.stageWALBypassAdmission(rc, id, payload)
			if err != nil {
				freeChunkChain(e.alloc, newInboxH, hint)
				sp.mu.Unlock()
				return err
			}
			walLSN = walSA.LSN()
		}
	} else if err := e.checkPrimaryWriteEntry(rc, false); err != nil {
		freeChunkChain(e.alloc, newInboxH, hint)
		sp.mu.Unlock()
		return err
	}
	freeChunkChain(e.alloc, hdr.InboxHandle, hint)
	hdr.InboxHandle = newInboxH
	hdr.encode(headChunk)
	e.syncIndexEntry(&hdr, ent, headChunk, nowSec)
	if walLSN > 0 {
		e.recordFirstUnflushedLSNLocked(sp, slot, ent, walLSN, hint)
		e.recordInFlightLSNLocked(rc, sp, slot, ent, walLSN, hint)
	}
	sp.mu.Unlock()
	return e.finishWAL(ctx, rc, walSA, &mut)
}

// --- Internal helpers ---

// stagedStepAppend captures every slab/header delta made by appending a single
// step + stack entry + StepDir slot (or inline append / inline->external
// promotion) so callers can either commit (freeing any replaced StepDir chunk)
// or roll back cleanly with zero leaked chunks and zero dangling handles on OOM.
type stagedStepAppend struct {
	inlineAppended     bool
	promotedFromInline bool
	prevInlineStepsLen uint16

	prevStepHead  SlabHandle
	prevStepTail  SlabHandle
	prevStepOff   uint32
	newStepHandle SlabHandle
	stepAppended  bool

	prevStackHead SlabHandle
	prevStackTail SlabHandle
	prevStackOff  uint32
	prevStackCnt  uint32
	stackAppended bool

	dirAllocated bool
	dirInserted  bool
	oldDirH      SlabHandle
	oldDirCap    uint32
	oldDirCount  uint32
	newDirH      SlabHandle
	dirSlotPos   uint32
}

func (s *stagedStepAppend) commit(alloc *SlabAllocator, hint uint32) {
	if s.dirAllocated && s.oldDirH != InvalidHandle {
		_ = alloc.FreeHint(s.oldDirH, hint)
		s.oldDirH = InvalidHandle
	}
}

func (s *stagedStepAppend) rollback(alloc *SlabAllocator, hdr *hotRunHeader, hint uint32) {
	if s.inlineAppended {
		hdr.InlineStepsLen = s.prevInlineStepsLen
		hdr.StackCount = s.prevStackCnt
		return
	}
	if s.promotedFromInline {
		freeChunkChain(alloc, hdr.StepHeadHandle, hint)
		if hdr.StepDirHandle != InvalidHandle {
			_ = alloc.FreeHint(hdr.StepDirHandle, hint)
		}
		freeChunkChain(alloc, hdr.StackHeadHandle, hint)
		hdr.StepHeadHandle = InvalidHandle
		hdr.StepTailHandle = InvalidHandle
		hdr.StepTailOffset = 0
		hdr.StepDirHandle = InvalidHandle
		hdr.StepDirCap = 0
		hdr.StepDirCount = 0
		hdr.StackHeadHandle = InvalidHandle
		hdr.StackTailHandle = InvalidHandle
		hdr.InlineStepsLen = s.prevInlineStepsLen
		hdr.StackCount = s.prevStackCnt
		return
	}

	// 1. Roll back StepDir (guard live-dir wipe with s.dirInserted so an error
	// inside stepDirInsertInto never clobbers slot 0 of a live StepDir).
	if s.dirAllocated {
		if s.newDirH != InvalidHandle {
			_ = alloc.FreeHint(s.newDirH, hint)
		}
		hdr.StepDirHandle = s.oldDirH
		hdr.StepDirCap = s.oldDirCap
		hdr.StepDirCount = s.oldDirCount
	} else if s.dirInserted && hdr.StepDirHandle != InvalidHandle {
		// Safe in open-addressed linear probing because no entry was inserted after dirSlotPos.
		if dirBuf, err := alloc.SliceHint(hdr.StepDirHandle, hint); err == nil {
			writeStepDirSlot(dirBuf, s.dirSlotPos, stepDirEntry{})
		}
		hdr.StepDirCount = s.oldDirCount
	}

	// 2. Roll back Stack append.
	if s.stackAppended {
		if hdr.StackTailHandle != s.prevStackTail {
			newStackH := hdr.StackTailHandle
			if s.prevStackTail != InvalidHandle {
				if prevChunk, err := alloc.SliceHint(s.prevStackTail, hint); err == nil {
					binary.LittleEndian.PutUint64(prevChunk[0:8], 0)
				}
			}
			if newStackH != InvalidHandle {
				_ = alloc.FreeHint(newStackH, hint)
			}
		} else if s.prevStackTail != InvalidHandle {
			if tailChunk, err := alloc.SliceHint(s.prevStackTail, hint); err == nil {
				binary.LittleEndian.PutUint32(tailChunk[8:12], s.prevStackOff)
				cnt := binary.LittleEndian.Uint32(tailChunk[12:16])
				if cnt > 0 {
					binary.LittleEndian.PutUint32(tailChunk[12:16], cnt-1)
				}
			}
		}
		hdr.StackHeadHandle = s.prevStackHead
		hdr.StackTailHandle = s.prevStackTail
		hdr.StackCount = s.prevStackCnt
	}

	// 3. Roll back Step frame append.
	if s.stepAppended {
		if hdr.StepTailHandle != s.prevStepTail {
			if s.prevStepTail != InvalidHandle {
				if prevChunk, err := alloc.SliceHint(s.prevStepTail, hint); err == nil {
					binary.LittleEndian.PutUint64(prevChunk[0:8], 0)
				}
			}
			freeChunkChain(alloc, s.newStepHandle, hint)
		} else if s.prevStepTail != InvalidHandle {
			if tailChunk, err := alloc.SliceHint(s.prevStepTail, hint); err == nil {
				binary.LittleEndian.PutUint32(tailChunk[8:12], s.prevStepOff)
			}
		}
		hdr.StepHeadHandle = s.prevStepHead
		hdr.StepTailHandle = s.prevStepTail
		hdr.StepTailOffset = s.prevStepOff
	}
}

// stageStepAndStackLocked appends stepID/data + stack entry + StepDir slot
// (inline inside HeadChunk when in inline mode and space allows, promoting
// seamlessly on overflow) without freeing any replaced StepDir chunk until
// commit() is called. On any error (including OOM), all newly allocated chunks
// are freed and hdr is restored identically to its pre-call state.
func (e *Engine) stageStepAndStackLocked(headChunk []byte, hdr *hotRunHeader, stepID string, data []byte, hint uint32, force bool) (*stagedStepAppend, error) {
	if len(stepID) > math.MaxUint16 {
		return nil, fmt.Errorf("engine: stepID length %d exceeds uint16", len(stepID))
	}

	if hdr.isStepsInline() {
		prevInlineLen := hdr.InlineStepsLen
		prevStackCnt := hdr.StackCount
		fitted, err := appendInlineStep(headChunk, hdr, stepID, data)
		if err != nil {
			return nil, err
		}
		if fitted {
			return &stagedStepAppend{
				inlineAppended:     true,
				prevInlineStepsLen: prevInlineLen,
				prevStackCnt:       prevStackCnt,
			}, nil
		}

		// Promote inline steps to external StepHead/StepDir/Stack + append new step atomically.
		tmp, err := promoteInlineSteps(e.alloc, headChunk, hdr, 1, hint, force)
		if err != nil {
			return nil, err
		}
		cleanupTmp := func() {
			freeChunkChain(e.alloc, tmp.StepHeadHandle, hint)
			if tmp.StepDirHandle != InvalidHandle {
				_ = e.alloc.FreeHint(tmp.StepDirHandle, hint)
			}
			freeChunkChain(e.alloc, tmp.StackHeadHandle, hint)
		}

		sh, off, fLen, err := appendFramedStep(e.alloc, &tmp, stepID, data, hint, force)
		if err != nil {
			cleanupTmp()
			return nil, err
		}
		if err := appendStackID(e.alloc, &tmp, stepID, hint, force); err != nil {
			cleanupTmp()
			return nil, err
		}
		if _, err := stepDirInsertInto(e.alloc, tmp.StepDirHandle, tmp.StepDirCap, stepDirEntry{
			Hash:       stepIDHash(stepID),
			Handle:     sh,
			Offset:     off,
			FrameLen:   fLen,
			StackIndex: tmp.StackCount - 1,
		}, hint); err != nil {
			cleanupTmp()
			return nil, err
		}
		tmp.StepDirCount++
		*hdr = tmp
		return &stagedStepAppend{
			promotedFromInline: true,
			prevInlineStepsLen: prevInlineLen,
			prevStackCnt:       prevStackCnt,
		}, nil
	}

	var prevStackOff uint32
	if hdr.StackTailHandle != InvalidHandle {
		tc, err := e.alloc.SliceHint(hdr.StackTailHandle, hint)
		if err != nil {
			return nil, err
		}
		if len(tc) < chunkHeaderSize {
			return nil, ErrCorruptFrame
		}
		prevStackOff = binary.LittleEndian.Uint32(tc[8:12])
	}

	dirH, dirCap, oldDirH, dirAllocated, err := prepareStepDirCapacity(e.alloc, hdr, 1, hint, force)
	if err != nil {
		return nil, err
	}

	s := &stagedStepAppend{
		prevStepHead:  hdr.StepHeadHandle,
		prevStepTail:  hdr.StepTailHandle,
		prevStepOff:   hdr.StepTailOffset,
		prevStackHead: hdr.StackHeadHandle,
		prevStackTail: hdr.StackTailHandle,
		prevStackOff:  prevStackOff,
		prevStackCnt:  hdr.StackCount,
		dirAllocated:  dirAllocated,
		oldDirH:       oldDirH,
		oldDirCap:     hdr.StepDirCap,
		oldDirCount:   hdr.StepDirCount,
		newDirH:       dirH,
	}

	sh, off, fLen, err := appendFramedStep(e.alloc, hdr, stepID, data, hint, force)
	if err != nil {
		s.rollback(e.alloc, hdr, hint)
		return nil, err
	}
	s.newStepHandle = sh
	s.stepAppended = true

	if err := appendStackID(e.alloc, hdr, stepID, hint, force); err != nil {
		s.rollback(e.alloc, hdr, hint)
		return nil, err
	}
	s.stackAppended = true

	pos, err := stepDirInsertInto(e.alloc, dirH, dirCap, stepDirEntry{
		Hash:       stepIDHash(stepID),
		Handle:     sh,
		Offset:     off,
		FrameLen:   fLen,
		StackIndex: hdr.StackCount - 1,
	}, hint)
	if err != nil {
		s.rollback(e.alloc, hdr, hint)
		return nil, err
	}
	s.dirInserted = true
	s.dirSlotPos = pos

	if dirAllocated {
		hdr.StepDirHandle = dirH
		hdr.StepDirCap = dirCap
	}
	hdr.StepDirCount++
	return s, nil
}

func (e *Engine) appendStepAndStackLocked(headChunk []byte, hdr *hotRunHeader, stepID string, data []byte, hint uint32, force bool) error {
	staged, err := e.stageStepAndStackLocked(headChunk, hdr, stepID, data, hint, force)
	if err != nil {
		return err
	}
	staged.commit(e.alloc, hint)
	return nil
}

func (e *Engine) lookupStepDataLocked(headChunk []byte, hdr *hotRunHeader, stepID string, hint uint32) ([]byte, bool, error) {
	if hdr.isStepsInline() {
		if hdr.InlineStepsLen == 0 {
			return nil, false, nil
		}
		return inlineStepLookup(headChunk, hdr, stepID)
	}
	slot, exists, err := stepDirLookup(e.alloc, hdr, stepID, hint)
	if err != nil || !exists {
		return nil, false, err
	}
	_, data, err := readStepFrame(e.alloc, slot.Handle, slot.Offset, slot.FrameLen, hint)
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

func (e *Engine) stepExistsLocked(headChunk []byte, hdr *hotRunHeader, stepID string, hint uint32) (bool, error) {
	if hdr.isStepsInline() {
		if hdr.InlineStepsLen == 0 {
			return false, nil
		}
		_, found, err := inlineStepLookup(headChunk, hdr, stepID)
		return found, err
	}
	_, exists, err := stepDirLookup(e.alloc, hdr, stepID, hint)
	return exists, err
}

func (e *Engine) readStackFromHeadLocked(headChunk []byte, hdr *hotRunHeader, hint uint32) ([]string, error) {
	if hdr.StackHeadHandle != InvalidHandle {
		return readStack(e.alloc, hdr, hint)
	}
	if hdr.InlineStepsLen > 0 {
		return readInlineStack(headChunk, hdr)
	}
	return []string{}, nil
}

func (e *Engine) loadRecordMetaLocked(headChunk []byte, hdr *hotRunHeader, hint uint32) (record.RecordMeta, error) {
	var body []byte
	if hdr.MetaAuxHandle != InvalidHandle {
		auxBytes, err := readBlobChain(e.alloc, hdr.MetaAuxHandle, hint)
		if err != nil {
			return record.RecordMeta{}, err
		}
		body, err = decodeMetaAuxBody(auxBytes)
		if err != nil {
			return record.RecordMeta{}, err
		}
	} else if hdr.InlineMetaAuxLen > 0 {
		auxBytes := headChunk[hotRunHeaderSize : hotRunHeaderSize+int(hdr.InlineMetaAuxLen)]
		var err error
		body, err = decodeMetaAuxBody(auxBytes)
		if err != nil {
			return record.RecordMeta{}, err
		}
	}
	return record.RecordMeta{
		ID:           hdr.RunID,
		Body:         body,
		MetaSize:     hdr.MetadataSize,
		AuxVersion:   int64(hdr.AuxVersion),
		UserFlags:    hdr.UserFlags,
		StartedAtSet: hdr.Flags&hdrFlagStartedAtSet != 0,
		StartedAtMS:  hdr.StartedAtMS,
		EventSize:    int(hdr.EventSize),
		StateSize:    int(hdr.StateSize),
		StepCount:    int(hdr.StepCount),
	}, nil
}

func (e *Engine) loadEventsLocked(headHandle SlabHandle, hint uint32) ([][]byte, error) {
	headChunk, err := e.alloc.SliceHint(headHandle, hint)
	if err != nil {
		return nil, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return nil, err
	}
	if hdr.EventsHandle != InvalidHandle {
		buf, err := readBlobChain(e.alloc, hdr.EventsHandle, hint)
		if err != nil {
			return nil, err
		}
		return decodeEvents(buf)
	}
	if hdr.InlineEventsLen > 0 {
		off := hotRunHeaderSize + int(hdr.InlineMetaAuxLen)
		return decodeEvents(headChunk[off : off+int(hdr.InlineEventsLen)])
	}
	return decodeEvents(nil)
}

func (e *Engine) loadMergedStepsLocked(headHandle SlabHandle, hint uint32) (map[string][]byte, error) {
	headChunk, err := e.alloc.SliceHint(headHandle, hint)
	if err != nil {
		return nil, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return nil, err
	}
	initCap := int(hdr.StepCount)
	if initCap > 1024 {
		initCap = 1024
	}
	out := make(map[string][]byte, initCap)
	if hdr.StepInputsHandle != InvalidHandle {
		buf, err := readBlobChain(e.alloc, hdr.StepInputsHandle, hint)
		if err != nil {
			return nil, err
		}
		inputs, err := decodeStepInputs(buf)
		if err != nil {
			return nil, err
		}
		for k, rawIn := range inputs {
			inBytes := rawIn
			if len(inBytes) == 0 {
				inBytes = []byte("null")
			}
			wrapped := make([]byte, 0, len(inBytes)+10)
			wrapped = append(wrapped, `{"input":`...)
			wrapped = append(wrapped, inBytes...)
			wrapped = append(wrapped, '}')
			out[k] = wrapped
		}
	}
	if hdr.InlineStepsLen > 0 {
		if err := loadAllInlineSteps(headChunk, &hdr, out); err != nil {
			return nil, err
		}
	} else if hdr.StepHeadHandle != InvalidHandle {
		if err := loadAllStepsFromChain(e.alloc, hdr.StepHeadHandle, out, hint); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (e *Engine) buildStateSectionsLocked(headHandle SlabHandle, hint uint32) (record.RecordSections, error) {
	headChunk, err := e.alloc.SliceHint(headHandle, hint)
	if err != nil {
		return record.RecordSections{}, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return record.RecordSections{}, err
	}
	rm, err := e.loadRecordMetaLocked(headChunk, &hdr, hint)
	if err != nil {
		return record.RecordSections{}, err
	}
	order, err := e.readStackFromHeadLocked(headChunk, &hdr, hint)
	if err != nil {
		return record.RecordSections{}, err
	}
	evts, err := e.loadEventsLocked(headHandle, hint)
	if err != nil {
		return record.RecordSections{}, err
	}
	items, err := e.loadMergedStepsLocked(headHandle, hint)
	if err != nil {
		return record.RecordSections{}, err
	}
	return record.RecordSections{
		Meta:   rm,
		Events: evts,
		Items:  items,
		Order:  order,
	}, nil
}

func (e *Engine) buildStateSectionsForEntryLocked(ent *RunIndexEntry, hint uint32) (record.RecordSections, error) {
	headH, _, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return record.RecordSections{}, err
	}
	return e.buildStateSectionsLocked(headH, hint)
}

func (e *Engine) extractIdemInfoForEntryLocked(ent *RunIndexEntry, hint uint32) (runIdemInfo, error) {
	headH := SlabHandle(ent.HotHandle())
	if headH == InvalidHandle {
		return runIdemInfo{}, nil
	}
	return e.extractIdemInfoLocked(headH, hint)
}

// extractIdemInfoLocked reads opaque local/global TTL key metadata and
// isMigrated from a record's HeadChunk without decoding the opaque Body.
// Because MetaAux stores its key section BEFORE Body with a leading length
// prefix, overflow MetaAux blobs whose key section fits in chunk 0 are parsed
// directly from chunk 0 without traversing trailing Body chunks.
func (e *Engine) extractIdemInfoLocked(headHandle SlabHandle, hint uint32) (runIdemInfo, error) {
	headChunk, err := e.alloc.SliceHint(headHandle, hint)
	if err != nil {
		return runIdemInfo{}, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return runIdemInfo{}, err
	}
	info := runIdemInfo{
		isMigrated: hdr.Flags&hdrFlagMigrated != 0,
	}
	var auxBytes []byte
	if hdr.MetaAuxHandle != InvalidHandle {
		first, err := e.alloc.SliceHint(hdr.MetaAuxHandle, hint)
		if err != nil {
			return runIdemInfo{}, err
		}
		if len(first) < chunkHeaderSize {
			return runIdemInfo{}, ErrCorruptFrame
		}
		firstUsed := uint64(binary.LittleEndian.Uint32(first[8:12]))
		if firstUsed > uint64(len(first)-chunkHeaderSize) {
			return runIdemInfo{}, ErrCorruptFrame
		}
		payload0 := first[chunkHeaderSize : chunkHeaderSize+int(firstUsed)]
		if len(payload0) >= metaAuxHeaderSize && payload0[0] == metaAuxVersion {
			keySectionLen := uint64(binary.LittleEndian.Uint32(payload0[2:6]))
			if uint64(metaAuxHeaderSize)+keySectionLen <= uint64(len(payload0)) {
				auxBytes = payload0[:metaAuxHeaderSize+int(keySectionLen)]
			}
		}
		if auxBytes == nil {
			auxBytes, err = readBlobChain(e.alloc, hdr.MetaAuxHandle, hint)
			if err != nil {
				return runIdemInfo{}, err
			}
		}
	} else if hdr.InlineMetaAuxLen > 0 {
		auxBytes = headChunk[hotRunHeaderSize : hotRunHeaderSize+int(hdr.InlineMetaAuxLen)]
	}
	if len(auxBytes) > 0 {
		auxKeys, err := extractMetaAuxKeys(auxBytes)
		if err != nil {
			return runIdemInfo{}, err
		}
		info.localKeys = auxKeys.LocalKeys
		info.globalKey = auxKeys.GlobalKey
		info.prevKeys = auxKeys.PrevKeys
		info.idemExpiresAtMS = auxKeys.IdemExpiresAtMS
	}
	return info, nil
}

func key128SlicesEqual(a, b []record.Key128) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func prevKeyPairsEqual(a, b []prevKeyPair) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Local != b[i].Local || !sameGlobalKey(a[i].Global, b[i].Global) {
			return false
		}
	}
	return true
}

func runIdemInfoKeysEqual(a, b runIdemInfo) bool {
	return key128SlicesEqual(a.localKeys, b.localKeys) &&
		sameGlobalKey(a.globalKey, b.globalKey) &&
		prevKeyPairsEqual(a.prevKeys, b.prevKeys)
}

func (e *Engine) readPendingLocked(headChunk []byte, hdr *hotRunHeader, hint uint32) ([]string, error) {
	if hdr.PendingCount == 0 {
		return []string{}, nil
	}
	if hdr.PendingHandle != InvalidHandle {
		buf, err := readBlobChain(e.alloc, hdr.PendingHandle, hint)
		if err != nil {
			return nil, err
		}
		return decodePendingSet(buf)
	}
	if hdr.InlinePendingLen > 0 {
		return decodePendingSet(headChunk[len(headChunk)-int(hdr.InlinePendingLen):])
	}
	return nil, ErrCorruptFrame
}

// preparedPendingRemoval pre-decodes, filters, encodes, and pre-validates any
// external slab chunk chain BEFORE stageWAL so committing the removal after
// stageWAL is 100% infallible (zero slab allocations, zero error returns
// between stageWAL and waitWAL).
type preparedPendingRemoval struct {
	changed  bool
	encoded  []byte
	count    int
	chunks   [][]byte
	nextFree SlabHandle
}

func (e *Engine) preparePendingRemovalLocked(headChunk []byte, hdr *hotRunHeader, hint uint32, removeIDs ...string) (preparedPendingRemoval, error) {
	if hdr.PendingCount == 0 || len(removeIDs) == 0 {
		return preparedPendingRemoval{}, nil
	}
	ids, err := e.readPendingLocked(headChunk, hdr, hint)
	if err != nil {
		return preparedPendingRemoval{}, err
	}
	next := ids[:0]
	removed := false
	for _, p := range ids {
		drop := false
		for _, rid := range removeIDs {
			if rid != "" && p == rid {
				drop = true
				break
			}
		}
		if drop {
			removed = true
			continue
		}
		next = append(next, p)
	}
	if !removed {
		return preparedPendingRemoval{}, nil
	}
	if len(next) == 0 {
		return preparedPendingRemoval{changed: true, count: 0}, nil
	}
	encoded, cnt, err := encodePendingSet(next)
	if err != nil {
		return preparedPendingRemoval{}, err
	}
	if hdr.PendingHandle == InvalidHandle {
		if len(encoded) > int(hdr.InlinePendingLen) || len(encoded) > len(headChunk) {
			return preparedPendingRemoval{}, ErrCorruptFrame
		}
		return preparedPendingRemoval{changed: true, encoded: encoded, count: cnt}, nil
	}
	if uint64(len(encoded)) > math.MaxUint32 {
		return preparedPendingRemoval{}, ErrChunkTooLarge
	}
	var chunks [][]byte
	var nextFree SlabHandle
	rem := len(encoded)
	cur := hdr.PendingHandle
	for hops := 0; rem > 0; hops++ {
		if cur == InvalidHandle || hops >= maxChainHops {
			return preparedPendingRemoval{}, ErrCorruptFrame
		}
		chunk, err := e.alloc.SliceHint(cur, hint)
		if err != nil {
			return preparedPendingRemoval{}, err
		}
		if len(chunk) < chunkHeaderSize {
			return preparedPendingRemoval{}, ErrCorruptFrame
		}
		nextH := SlabHandle(binary.LittleEndian.Uint64(chunk[0:8]))
		avail := len(chunk) - chunkHeaderSize
		chunks = append(chunks, chunk)
		if rem <= avail {
			nextFree = nextH
			break
		}
		rem -= avail
		cur = nextH
	}
	return preparedPendingRemoval{
		changed:  true,
		encoded:  encoded,
		count:    cnt,
		chunks:   chunks,
		nextFree: nextFree,
	}, nil
}

func (p *preparedPendingRemoval) commit(alloc *SlabAllocator, headChunk []byte, hdr *hotRunHeader, hint uint32) {
	if !p.changed {
		return
	}
	if p.count == 0 || len(p.encoded) == 0 {
		freeChunkChain(alloc, hdr.PendingHandle, hint)
		hdr.PendingHandle = InvalidHandle
		hdr.InlinePendingLen = 0
		hdr.PendingCount = 0
		return
	}
	if hdr.PendingHandle == InvalidHandle {
		copy(headChunk[len(headChunk)-len(p.encoded):], p.encoded)
		hdr.InlinePendingLen = uint16(len(p.encoded))
		hdr.PendingCount = uint16(p.count)
		return
	}
	totalLen := uint32(len(p.encoded))
	rem := p.encoded
	for i, chunk := range p.chunks {
		avail := len(chunk) - chunkHeaderSize
		n := len(rem)
		if n > avail {
			n = avail
		}
		copy(chunk[chunkHeaderSize:chunkHeaderSize+n], rem[:n])
		binary.LittleEndian.PutUint32(chunk[8:12], uint32(n))
		if i == 0 {
			binary.LittleEndian.PutUint32(chunk[12:16], totalLen)
		} else {
			binary.LittleEndian.PutUint32(chunk[12:16], 0)
		}
		rem = rem[n:]
		if i == len(p.chunks)-1 {
			binary.LittleEndian.PutUint64(chunk[0:8], 0)
		}
	}
	if p.nextFree != InvalidHandle {
		freeChunkChain(alloc, p.nextFree, hint)
	}
	hdr.PendingCount = uint16(p.count)
}

func (e *Engine) isPendingLocked(headChunk []byte, hdr *hotRunHeader, stepID string, hint uint32) (bool, error) {
	if hdr.PendingCount == 0 {
		return false, nil
	}
	ids, err := e.readPendingLocked(headChunk, hdr, hint)
	if err != nil {
		return false, err
	}
	for _, p := range ids {
		if p == stepID {
			return true, nil
		}
	}
	return false, nil
}

func (e *Engine) loadMailboxLocked(hdr *hotRunHeader, hint uint32) (*storedMailboxState, error) {
	if hdr.InboxHandle == InvalidHandle {
		return newStoredMailboxState(), nil
	}
	buf, err := readBlobChain(e.alloc, hdr.InboxHandle, hint)
	if err != nil {
		return nil, err
	}
	return decodeMailboxState(buf)
}

func (e *Engine) stageMailboxLocked(ist *storedMailboxState, hint uint32, force bool) (SlabHandle, error) {
	encoded, err := encodeMailboxState(ist)
	if err != nil {
		return InvalidHandle, err
	}
	return writeBlobChain(e.alloc, encoded, hint, force)
}

func encodeMailboxCutValue(cut string) []byte {
	if cut == "" {
		return []byte(`{"cut":null}`)
	}
	val, _ := json.Marshal(struct {
		Cut string `json:"cut"`
	}{Cut: cut})
	return val
}

func (e *Engine) syncIndexEntry(hdr *hotRunHeader, ent *RunIndexEntry, headChunk []byte, nowSec uint32) {
	ent.SetHasInbox(hdr.InboxHandle != InvalidHandle)
	bumpGeneration(ent)
	setHotHeadLastTouchSec(headChunk, nowSec)
}

func bumpGeneration(ent *RunIndexEntry) {
	ent.Generation++
	if ent.Generation == 0 {
		ent.Generation = 1
	}
}

// nextGenAboveColdTombstones returns the next strictly monotonic generation for
// runID that dominates both prevGen and any pending or live on-disk cold
// tombstone generation for runID on the primary; on replay it uses the
// generation carried by the WAL record. Safe to call under sp.mu (canonical
// order indexSprig.mu -> cold.mu); zero overhead on hot-only engines.
func (e *Engine) nextGenAboveColdTombstones(rc *replayCtx, runID ulid.ULID, prevGen uint32) uint32 {
	if rc != nil {
		if rc.gen > 0 {
			return rc.gen
		}
		return 1
	}
	gen := prevGen + 1
	if gen == 0 {
		gen = 1
	}
	if e.cold != nil {
		if tg := e.cold.MaxTombstoneGen(runID); tg >= gen {
			gen = tg + 1
			if gen == 0 {
				gen = 1
			}
		}
	}
	return gen
}

// warnRunIndexOverdraft reports run index bytes that a replayed or replicated
// record took above the budget.  WAL replay logs a warning.  a follower
// replicated apply logs an error and counts in the replicated apply overdraft
// metrics, because nothing stops its growth.
func (e *Engine) warnRunIndexOverdraft(deltaBytes, overdraftBytes int64) {
	if overdraftBytes <= 0 {
		return
	}
	now := e.clock.MonoNow()
	if e.inWALRecovery.Load() {
		e.index.budget.warnReplayOverdraft(e.logger, now, "wal_replay", e.shardID, deltaBytes, overdraftBytes)
		return
	}
	e.index.budget.reportReplicatedApplyOverdraft(e.logger, now, e.shardID, deltaBytes, overdraftBytes)
}

func cloneMailboxWait(w record.MailboxWait) record.MailboxWait {
	out := w
	if w.Batch != nil {
		b := *w.Batch
		if b.Max != nil {
			m := *b.Max
			b.Max = &m
		}
		out.Batch = &b
	}
	if len(w.Meta) > 0 {
		out.Meta = append([]byte(nil), w.Meta...)
	}
	return out
}
